package server

import (
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const mobileTTL = 120 * time.Second

var errMobile = errors.New("invalid or expired mobile login token")

type mobileLogin struct {
	TokenHash   string `gorm:"primaryKey"`
	UserID      string
	DeviceName  *string
	ExpiresAt   time.Time
	RequestedAt *time.Time
	ApprovedAt  *time.Time
	RejectedAt  *time.Time
	ConsumedAt  *time.Time
}

type mobileInput struct {
	LoginToken string `json:"loginToken"`
	UserID     string `json:"userId"`
	DeviceName string `json:"deviceName"`
	Approved   *bool  `json:"approved"`
}

func (m mobileLogin) status() string {
	switch {
	case m.ConsumedAt != nil:
		return "consumed"
	case !m.ExpiresAt.After(clock()):
		return "expired"
	case m.RejectedAt != nil:
		return "rejected"
	case m.ApprovedAt != nil:
		return "approved"
	case m.RequestedAt != nil:
		return "pending_web_confirm"
	default:
		return "pending_scan"
	}
}

func (m mobileLogin) response() gin.H {
	return gin.H{"status": m.status(), "userId": m.UserID, "deviceName": m.DeviceName,
		"expiresAt": iso(m.ExpiresAt), "requestedAt": optionalISO(m.RequestedAt),
		"approvedAt": optionalISO(m.ApprovedAt), "serverTime": nowISO()}
}

func getMobileInput(c *gin.Context, requireUserID bool) (mobileInput, bool) {
	noCache(c)
	var input mobileInput
	if !jsonBody(c, &input) {
		return input, false
	}
	if input.LoginToken == "" {
		missing(c, "body", "loginToken")
		return input, false
	}
	if requireUserID && input.UserID == "" {
		missing(c, "body", "userId")
		return input, false
	}
	return input, true
}

func (s *Server) mobileQR(c *gin.Context) {
	noCache(c)
	token := randomToken("mlt_", 32)
	row := mobileLogin{TokenHash: digest(token), UserID: caller(c).ID, ExpiresAt: clock().Add(mobileTTL)}
	if err := s.db.WithContext(c.Request.Context()).Create(&row).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, gin.H{"userId": row.UserID, "loginToken": token, "expiresAt": iso(row.ExpiresAt), "serverTime": nowISO()})
}

func (s *Server) mobileStatus(c *gin.Context) {
	input, ok := getMobileInput(c, false)
	if !ok {
		return
	}
	var row mobileLogin
	err := s.db.WithContext(c.Request.Context()).Take(&row, "token_hash = ?", digest(input.LoginToken)).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, "mobile login token not found")
	case err != nil:
		s.databaseError(c, err)
	default:
		c.JSON(200, row.response())
	}
}

func (s *Server) changeMobile(c *gin.Context, token, userID string, change func(*gorm.DB, *mobileLogin) error) (mobileLogin, bool) {
	var row mobileLogin
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, "token_hash = ?", digest(token)).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errMobile
		}
		if err != nil {
			return err
		}
		if row.UserID != userID || row.ConsumedAt != nil || !row.ExpiresAt.After(clock()) {
			return errMobile
		}
		return change(tx, &row)
	})
	switch {
	case errors.Is(err, errMobile):
		fail(c, 401, errMobile.Error())
	case errors.Is(err, errDisabled):
		fail(c, 403, errDisabled.Error())
	case err != nil:
		s.databaseError(c, err)
	}
	return row, err == nil
}

func (s *Server) mobileRequest(c *gin.Context) {
	input, ok := getMobileInput(c, true)
	if !ok {
		return
	}
	row, ok := s.changeMobile(c, input.LoginToken, input.UserID, func(tx *gorm.DB, row *mobileLogin) error {
		if row.RequestedAt != nil {
			return nil
		}
		name := []rune(strings.TrimSpace(input.DeviceName))
		if len(name) > 80 {
			name = name[:80]
		}
		if len(name) != 0 {
			value := string(name)
			row.DeviceName = &value
		}
		now := clock()
		row.RequestedAt = &now
		return tx.Model(row).Updates(map[string]any{"device_name": row.DeviceName, "requested_at": now}).Error
	})
	if ok {
		c.JSON(200, row.response())
	}
}

func (s *Server) mobileConfirm(c *gin.Context) {
	input, ok := getMobileInput(c, false)
	if !ok {
		return
	}
	row, ok := s.changeMobile(c, input.LoginToken, caller(c).ID, func(tx *gorm.DB, row *mobileLogin) error {
		if row.RequestedAt == nil || row.ApprovedAt != nil || row.RejectedAt != nil {
			return nil
		}
		now := clock()
		if input.Approved == nil || *input.Approved {
			row.ApprovedAt = &now
			return tx.Model(row).Update("approved_at", now).Error
		}
		row.RejectedAt = &now
		return tx.Model(row).Update("rejected_at", now).Error
	})
	if ok {
		c.JSON(200, row.response())
	}
}

func (s *Server) mobileExchange(c *gin.Context) {
	input, ok := getMobileInput(c, true)
	if !ok {
		return
	}
	var response authResponse
	var refresh string
	var expires time.Time
	_, ok = s.changeMobile(c, input.LoginToken, input.UserID, func(tx *gorm.DB, row *mobileLogin) error {
		if row.ApprovedAt == nil || row.RejectedAt != nil {
			return errMobile
		}
		var u user
		if err := tx.Take(&u, "id = ?", row.UserID).Error; err != nil {
			return err
		}
		if u.Disabled {
			return errDisabled
		}
		if err := tx.Model(row).Update("consumed_at", clock()).Error; err != nil {
			return err
		}
		var err error
		if response, err = createAuth(tx, u); err != nil {
			return err
		}
		refresh, expires, err = issueUserToken(tx, u.ID, "refresh", refreshTTL)
		return err
	})
	if ok {
		c.JSON(200, gin.H{"auth": response, "refreshToken": refresh, "expiresAt": iso(expires), "serverTime": nowISO()})
	}
}

func (s *Server) mobileRefresh(c *gin.Context) {
	noCache(c)
	var input struct {
		RefreshToken string `json:"refreshToken"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.RefreshToken == "" {
		missing(c, "body", "refreshToken")
		return
	}
	db := s.db.WithContext(c.Request.Context())
	u, err := lookupUserToken(db, input.RefreshToken, "refresh")
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 401, "invalid or expired mobile refresh token")
	case err != nil:
		s.databaseError(c, err)
	case u.Disabled:
		fail(c, 403, errDisabled.Error())
	default:
		response, err := createAuth(db, u)
		if err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, response)
	}
}
