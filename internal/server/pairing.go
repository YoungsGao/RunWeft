package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type pairing struct {
	ID          string
	Code        *string
	Status      string
	ServerURL   *string
	ConnectorID *string
	SealedToken []byte
	ExpiresAt   time.Time
}

var (
	errPairingState      = errors.New("pairing code is not claimable")
	errPairingCredential = errors.New("invalid connector credential")
	errPairingBoth       = errors.New("connector id and token must be provided together")
)

func (s *Server) pairingCipher() (cipher.AEAD, error) {
	return s.secretBox("pairing-key")
}

func (s *Server) secretBox(label string) (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.mac(label))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *Server) pairingStart(c *gin.Context) {
	noCache(c)
	input := struct {
		ServerURL *string `json:"serverUrl"`
		TTL       int     `json:"ttlSeconds"`
	}{TTL: 600}
	if !jsonBody(c, &input) {
		return
	}
	if input.TTL < 1 || input.TTL > 600 {
		fail(c, 422, "ttlSeconds must be between 1 and 600")
		return
	}
	if input.ServerURL != nil && !validOrigin(*input.ServerURL) {
		fail(c, 422, "serverUrl must be an HTTP(S) origin")
		return
	}
	db := s.db.WithContext(c.Request.Context())
	for range 8 {
		number, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			s.databaseError(c, err)
			return
		}
		code := fmt.Sprintf("%06d", number.Int64())
		p := pairing{ID: randomToken("pair_", 24), Code: &code, Status: "pending", ServerURL: input.ServerURL,
			ExpiresAt: clock().Add(time.Duration(input.TTL) * time.Second)}
		// Release this number if its older ticket is already invalid.
		err = db.Model(&pairing{}).Where("code = ? AND expires_at <= ?", code, clock()).Update("code", nil).Error
		if err == nil {
			err = db.Create(&p).Error
			if duplicate(err) {
				continue
			}
		}
		if err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, gin.H{"pairingId": p.ID, "code": code, "expiresAt": iso(p.ExpiresAt), "serverTime": nowISO()})
		return
	}
	fail(c, 503, "could not allocate a pairing code")
}

func (s *Server) pairingClaim(c *gin.Context) {
	noCache(c)
	input := struct {
		Code        string  `json:"code"`
		Name        string  `json:"name"`
		ServerURL   *string `json:"serverUrl"`
		ConnectorID string  `json:"connectorId"`
		Token       string  `json:"connectorToken"`
	}{Name: defaultDeviceName}
	if !jsonBody(c, &input) || !validateDeviceName(c, input.Name) {
		return
	}
	if input.Code == "" {
		missing(c, "body", "code")
		return
	}
	if input.ServerURL != nil && !validOrigin(*input.ServerURL) {
		fail(c, 422, "serverUrl must be an HTTP(S) origin")
		return
	}
	if (input.ConnectorID == "") != (input.Token == "") {
		fail(c, 409, errPairingBoth.Error())
		return
	}
	var d device
	owner := caller(c).ID
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var p pairing
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p, "code = ?", input.Code).Error; err != nil {
			return err
		}
		if p.Status != "pending" || !p.ExpiresAt.After(clock()) {
			return errPairingState
		}
		token := input.Token
		if input.ConnectorID == "" {
			d, token = newDevice(owner, randomToken("conn_", 12), input.Name, "cli", nil)
			if err := tx.Create(&d).Error; err != nil {
				return err
			}
		} else {
			err := ownedDevice(tx, input.ConnectorID, owner).Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errPairingCredential
			}
			if err != nil {
				return err
			}
			if !equal(d.TokenHash, digest(token)) {
				return errPairingCredential
			}
		}
		box, err := s.pairingCipher()
		if err != nil {
			return err
		}
		if input.ServerURL != nil {
			p.ServerURL = input.ServerURL
		}
		// The ID and device bind the encrypted value to these exact rows.
		sealed := box.Seal(nil, nil, []byte(token), []byte(p.ID+":"+d.ID))
		return tx.Model(&p).Updates(map[string]any{"status": "claimed", "server_url": p.ServerURL,
			"connector_id": d.ID, "sealed_token": sealed}).Error
	})
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, "pairing code not found")
	case errors.Is(err, errPairingState) || errors.Is(err, errPairingCredential):
		fail(c, 409, err.Error())
	case err != nil:
		s.databaseError(c, err)
	default:
		view := s.present(d)
		view.Status = "offline" // Pairing returns the stored enrollment view.
		s.streams.signal("dashboard:" + owner)
		c.JSON(200, gin.H{"status": "claimed", "connector": view})
	}
}

func (s *Server) pairingPoll(c *gin.Context) {
	noCache(c)
	var input struct {
		ID string `json:"pairingId"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.ID == "" {
		missing(c, "body", "pairingId")
		return
	}
	var p pairing
	var config gin.H
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p, "id = ?", input.ID).Error; err != nil {
			return err
		}
		if p.Status != "consumed" && !p.ExpiresAt.After(clock()) {
			p.Status = "expired"
			return tx.Model(&p).Updates(map[string]any{"status": "expired", "sealed_token": nil}).Error
		}
		if p.Status != "claimed" {
			return nil
		}
		if p.ConnectorID == nil || p.ServerURL == nil || len(p.SealedToken) == 0 {
			return errPairingState
		}
		box, err := s.pairingCipher()
		if err != nil {
			return err
		}
		token, err := box.Open(nil, nil, p.SealedToken, []byte(p.ID+":"+*p.ConnectorID))
		if err != nil {
			return errPairingCredential
		}
		var d device
		err = activeDevice(tx, *p.ConnectorID).Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !equal(d.TokenHash, digest(string(token)))) {
			return errPairingCredential
		}
		if err != nil {
			return err
		}
		config = gin.H{"serverUrl": *p.ServerURL, "connectorId": *p.ConnectorID, "connectorToken": string(token)}
		return tx.Model(&p).Updates(map[string]any{"status": "consumed", "sealed_token": nil}).Error
	})
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, "pairing id not found")
	case errors.Is(err, errPairingState):
		fail(c, 409, "claimed pairing is missing connector config")
	case errors.Is(err, errPairingCredential):
		fail(c, 409, err.Error())
	case err != nil:
		s.databaseError(c, err)
	default:
		status := p.Status
		if config != nil {
			status = "claimed"
		}
		c.JSON(200, gin.H{"status": status, "config": config, "expiresAt": iso(p.ExpiresAt)})
	}
}
