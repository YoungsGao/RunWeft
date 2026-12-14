package server

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/idna"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	userTTL    = 7 * 24 * time.Hour
	refreshTTL = 30 * 24 * time.Hour
)

var (
	localPart    = regexp.MustCompile("^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+$")
	domainLabel  = regexp.MustCompile("^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$")
	verifierText = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")
)

type user struct {
	ID           string
	Email        string
	DisplayName  string
	Role         string
	Disabled     bool
	PasswordSalt string
	PasswordHash string
}

type accountView struct {
	UserID        string `json:"userId"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"emailVerified"`
	DisplayName   string `json:"displayName"`
	Role          string `json:"role"`
	ServerTime    string `json:"serverTime"`
}

type authResponse struct {
	accountView
	AccessToken string `json:"accessToken"`
	TokenType   string `json:"tokenType"`
}

type userToken struct {
	TokenHash string `gorm:"primaryKey"`
	UserID    string
	Kind      string
	ExpiresAt time.Time
}

type credentials struct {
	Email       *string `json:"email"`
	DisplayName string  `json:"displayName"`
	Password    *string `json:"password"`
	Verifier    *string `json:"passwordVerifier"`
	Salt        string  `json:"passwordSalt"`
	SetupToken  string  `json:"setupToken"`
}

func randomToken(prefix string, n int) string {
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	return prefix + base64.RawURLEncoding.EncodeToString(raw)
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func challenge(text string) string {
	sum := sha256.Sum256([]byte(text))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func emailAddress(value string) (string, bool) {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(value)), "@")
	if !ok || len(value) > 320 || len(local) > 64 || !localPart.MatchString(local) ||
		strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return "", false
	}
	domain, err := idna.Lookup.ToASCII(domain)
	if err != nil || len(local)+len(domain)+1 > 254 || !strings.Contains(domain, ".") {
		return "", false
	}
	for _, label := range strings.Split(domain, ".") {
		if !domainLabel.MatchString(label) {
			return "", false
		}
	}
	return local + "@" + domain, true
}

func (s *Server) accountHash(salt, verifier string) string {
	return hex.EncodeToString(s.mac("password\x00" + salt + "\x00" + verifier))
}

func passwordVerifier(password, salt string) string {
	key, err := pbkdf2.Key(sha256.New, password, []byte(salt), 120_000, 32)
	if err != nil {
		panic(err) // Iteration count, hash, and result length are fixed.
	}
	return base64.RawURLEncoding.EncodeToString(key)
}

func (s *Server) makePassword(input credentials) (string, string, error) {
	if input.Verifier != nil {
		if input.Salt == "" {
			return "", "", errors.New("password salt is required")
		}
		if len(input.Salt) > 128 || strings.ContainsRune(input.Salt, 0) || !verifierText.MatchString(*input.Verifier) {
			return "", "", errors.New("invalid password verifier or salt")
		}
		return input.Salt, s.accountHash(input.Salt, *input.Verifier), nil
	}
	if input.Password == nil || len(*input.Password) > 4096 || utf8.RuneCountInString(*input.Password) < 8 {
		return "", "", errors.New("password must contain at least 8 characters and at most 4096 bytes")
	}
	salt := randomToken("", 16)
	return salt, s.accountHash(salt, passwordVerifier(*input.Password, salt)), nil
}

func account(u user) accountView {
	return accountView{u.ID, u.Email, true, u.DisplayName, u.Role, nowISO()}
}

func issueUserToken(db *gorm.DB, userID, kind string, ttl time.Duration) (string, time.Time, error) {
	prefix := "uat_"
	if kind == "refresh" {
		prefix = "mrt_"
	}
	token := randomToken(prefix, 32)
	expires := clock().Add(ttl)
	err := db.Create(&userToken{digest(token), userID, kind, expires}).Error
	return token, expires, err
}

func createAuth(db *gorm.DB, u user) (authResponse, error) {
	token, _, err := issueUserToken(db, u.ID, "access", userTTL)
	return authResponse{account(u), token, "bearer"}, err
}

func bearer(c *gin.Context) (string, bool) {
	raw, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	return raw, ok
}

func lookupUserToken(db *gorm.DB, token, kind string) (user, error) {
	var u user
	err := db.Table("users").Select("users.*").
		Joins("JOIN user_tokens ON user_tokens.user_id = users.id").
		Where("user_tokens.token_hash = ? AND user_tokens.kind = ? AND user_tokens.expires_at > ?", digest(token), kind, clock()).
		Take(&u).Error
	return u, err
}

func (s *Server) requireUser(c *gin.Context) {
	token, ok := bearer(c)
	if !ok {
		fail(c, 401, "missing user access token")
		return
	}
	u, err := lookupUserToken(s.db.WithContext(c.Request.Context()), token, "access")
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 401, "invalid user access token")
	case err != nil:
		s.databaseError(c, err)
	case u.Disabled:
		fail(c, 403, "account disabled")
	default:
		c.Set("user", u)
		c.Next()
	}
}

func caller(c *gin.Context) user { return c.MustGet("user").(user) }

func (s *Server) authConfig(c *gin.Context) {
	var count int64
	if err := s.db.WithContext(c.Request.Context()).Model(&user{}).Count(&count).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	var expiry *string
	if count == 0 {
		expiry = optionalISO(&s.setupExpiry)
	}
	open, err := s.registrationOpen(s.db.WithContext(c.Request.Context()))
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, gin.H{"needsBootstrap": count == 0, "registrationOpen": open,
		"emailVerificationRequired": false, "oauthRegistrationOpen": false, "oauthEnabled": false,
		"oauthProviderLabel": nil, "passwordResetEnabled": false, "setupTokenExpiresAt": expiry, "serverTime": nowISO()})
}

func readEmail(c *gin.Context, raw *string) (string, bool) {
	if raw == nil {
		missing(c, "body", "email")
		return "", false
	}
	address, ok := emailAddress(*raw)
	if !ok {
		fail(c, 422, "a valid email address is required")
	}
	return address, ok
}

func (s *Server) passwordSalt(c *gin.Context) {
	noCache(c)
	var input credentials
	if !jsonBody(c, &input) {
		return
	}
	email, ok := readEmail(c, input.Email)
	if !ok {
		return
	}
	var u user
	err := s.db.WithContext(c.Request.Context()).Where("email = ? AND disabled = FALSE", email).Take(&u).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		u.PasswordSalt = base64.RawURLEncoding.EncodeToString(s.mac("unknown-email-salt\x00" + email)[:16])
	case err != nil:
		s.databaseError(c, err)
		return
	}
	c.JSON(200, gin.H{"salt": u.PasswordSalt, "serverTime": nowISO()})
}

var (
	errSetup              = errors.New("invalid or expired setup token — find the current token in the server log")
	errRegistrationClosed = errors.New("registration is closed")
)

func (s *Server) register(c *gin.Context) {
	noCache(c)
	var input credentials
	if !jsonBody(c, &input) {
		return
	}
	email, ok := readEmail(c, input.Email)
	if !ok {
		return
	}
	name := strings.TrimSpace(input.DisplayName)
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.IndexFunc(name, func(r rune) bool { return r < 32 }) >= 0 {
		fail(c, 422, "display name must be 1-64 characters")
		return
	}
	salt, hash, err := s.makePassword(input)
	if err != nil {
		fail(c, 422, err.Error())
		return
	}
	u := user{ID: randomToken("usr_", 12), Email: email, DisplayName: name, Role: "member", PasswordSalt: salt, PasswordHash: hash}
	var response authResponse
	err = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var lock int
		if err := tx.Raw("SELECT id FROM bootstrap_lock WHERE id=1 FOR UPDATE").Row().Scan(&lock); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&user{}).Count(&count).Error; err != nil {
			return err
		}
		open, err := s.registrationOpen(tx)
		if err != nil {
			return err
		}
		switch {
		case count == 0:
			if s.config.SetupToken == "" || !s.setupExpiry.After(clock()) || !equal(input.SetupToken, s.config.SetupToken) {
				return errSetup
			}
			u.Role = "admin"
		case !open:
			return errRegistrationClosed
		}
		if err := tx.Create(&u).Error; err != nil {
			return err
		}
		if err := s.recordUsage(tx, session{UserID: u.ID}, "user_created", u.ID, ""); err != nil {
			return err
		}
		response, err = createAuth(tx, u)
		return err
	})
	switch {
	case errors.Is(err, errSetup):
		fail(c, 401, err.Error())
	case errors.Is(err, errRegistrationClosed):
		fail(c, 403, err.Error())
	case duplicate(err):
		fail(c, 409, "email is already in use")
	case err != nil:
		s.databaseError(c, err)
	default:
		c.JSON(200, response)
	}
}

func (s *Server) login(c *gin.Context) {
	noCache(c)
	var input credentials
	if !jsonBody(c, &input) {
		return
	}
	email, ok := readEmail(c, input.Email)
	if !ok {
		return
	}
	db := s.db.WithContext(c.Request.Context())
	var u user
	err := db.Where("email = ? AND disabled = FALSE", email).Take(&u).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		s.databaseError(c, err)
		return
	}
	salt := u.PasswordSalt
	if salt == "" {
		salt = base64.RawURLEncoding.EncodeToString(s.mac("unknown-email-salt\x00" + email)[:16])
	}
	verifier := ""
	if input.Verifier != nil {
		verifier = *input.Verifier
	} else if input.Password != nil && len(*input.Password) <= 4096 {
		verifier = passwordVerifier(*input.Password, salt)
	}
	if !equal(s.accountHash(salt, verifier), u.PasswordHash) || err != nil {
		fail(c, 401, "invalid credentials")
		return
	}
	// A concurrent password change must not issue a fresh session for the old hash.
	var response authResponse
	err = db.Transaction(func(tx *gorm.DB) error {
		var current user
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
			Take(&current, "id = ? AND disabled = FALSE AND password_hash = ?", u.ID, u.PasswordHash).Error; err != nil {
			return err
		}
		var err error
		response, err = createAuth(tx, current)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 401, "invalid credentials")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, response)
}

// Self-service only. The signed-in client derives the verifier locally and
// keeps its current access token. Email-based recovery is a separate flow.
func (s *Server) changePassword(c *gin.Context) {
	noCache(c)
	var input struct {
		Verifier *string `json:"newPasswordVerifier"`
		Salt     string  `json:"newPasswordSalt"`
	}
	if !jsonInputLimit(c, &input, '{', 4096) {
		return
	}
	if input.Verifier == nil {
		missing(c, "body", "newPasswordVerifier")
		return
	}
	salt, hash, err := s.makePassword(credentials{Verifier: input.Verifier, Salt: input.Salt})
	if err != nil {
		fail(c, 422, err.Error())
		return
	}
	token, _ := bearer(c)
	id := caller(c).ID
	err = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var u user
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
			Take(&u, "id = ? AND disabled = FALSE", id).Error; err != nil {
			return err
		}
		// Another session may have revoked this token while we waited for the lock.
		var current userToken
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Take(&current, "user_id = ? AND token_hash = ? AND kind = 'access' AND expires_at > ?", id, digest(token), clock()).Error; err != nil {
			return err
		}
		if err := tx.Model(&u).UpdateColumns(map[string]any{"password_salt": salt, "password_hash": hash}).Error; err != nil {
			return err
		}
		for _, model := range []any{&oauthCode{}, &mobileLogin{}, &wsTicket{}} {
			if err := tx.Where("user_id = ?", id).Delete(model).Error; err != nil {
				return err
			}
		}
		return tx.Where("user_id = ? AND token_hash <> ?", id, current.TokenHash).Delete(&userToken{}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, 401, "invalid user access token")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.Status(204)
}

func (s *Server) me(c *gin.Context) {
	noCache(c)
	u := caller(c)
	c.JSON(200, struct {
		accountView
		Disabled bool    `json:"disabled"`
		Avatar   *string `json:"avatar"`
	}{account(u), u.Disabled, nil})
}

func (s *Server) logout(c *gin.Context) {
	token, _ := bearer(c)
	refreshToken := ""
	if c.Request.ContentLength != 0 {
		var input struct {
			RefreshToken string `json:"refreshToken"`
		}
		if !jsonBody(c, &input) {
			return
		}
		refreshToken = input.RefreshToken
	}
	db := s.db.WithContext(c.Request.Context())
	hashes := []string{digest(token)}
	if refreshToken != "" {
		hashes = append(hashes, digest(refreshToken))
	}
	if err := db.Where("user_id = ? AND token_hash IN ?", caller(c).ID, hashes).Delete(&userToken{}).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	c.Status(204)
}

func (s *Server) PruneExpired(ctx context.Context) error {
	// Keep recently expired QR and pairing rows so polling clients can see
	// an explicit final state. The lifespan check still happens at read time.
	now := clock()
	db := s.db.WithContext(ctx)
	for _, table := range []string{"oauth_codes", "mobile_logins", "pairings", "user_tokens", "ws_tickets"} {
		if err := db.Table(table).Where("expires_at <= ?", now.Add(-24*time.Hour)).Delete(map[string]any{}).Error; err != nil {
			return err
		}
	}
	return nil
}
