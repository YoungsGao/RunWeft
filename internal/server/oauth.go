package server

import (
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const oauthTTL = 5 * time.Minute

var (
	loopback      = regexp.MustCompile(`^http://127\.0\.0\.1:([1-9][0-9]{0,4})/oauth/callback$`)
	validVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	errGrant      = errors.New("invalid or expired authorization code")
	errDisabled   = errors.New("account disabled")
)

type oauthCode struct {
	CodeHash    string `gorm:"primaryKey"`
	UserID      string
	ClientID    string
	RedirectURI string
	Scope       string
	Challenge   string
	ExpiresAt   time.Time
	ConsumedAt  *time.Time
}

type oauthRequest struct {
	Approved        *bool   `json:"approved" form:"approved"`
	ResponseType    string  `json:"response_type" form:"response_type"`
	ClientID        string  `json:"client_id" form:"client_id"`
	RedirectURI     string  `json:"redirect_uri" form:"redirect_uri"`
	Challenge       string  `json:"code_challenge" form:"code_challenge"`
	ChallengeMethod string  `json:"code_challenge_method" form:"code_challenge_method"`
	Scope           string  `json:"scope" form:"scope"`
	State           *string `json:"state" form:"state"`
}

func allowedRedirect(id, redirect string) (known, allowed bool) {
	switch id {
	case "agents-anywhere-dsh-plugin":
		parts := loopback.FindStringSubmatch(redirect)
		if parts == nil {
			return true, false
		}
		port, _ := strconv.Atoi(parts[1])
		return true, port >= 1024 && port <= 65535
	case "agents-anywhere-mobile":
		return true, redirect == "agents-anywhere://oauth/callback"
	case "agents-anywhere-desktop":
		return true, redirect == "agents-anywhere-desktop://oauth/callback"
	default:
		return false, false
	}
}

func (s *Server) oauthMetadata(c *gin.Context) {
	origin := s.origin(c)
	c.JSON(200, gin.H{"issuer": origin, "authorization_endpoint": origin + apiPrefix + "/oauth/authorize",
		"token_endpoint": origin + apiPrefix + "/oauth/token", "response_types_supported": []string{"code"},
		"grant_types_supported": []string{"authorization_code"}, "code_challenge_methods_supported": []string{"S256"}})
}

func validateOAuth(c *gin.Context, input oauthRequest, source string) bool {
	for _, field := range []struct{ name, value string }{
		{"response_type", input.ResponseType}, {"client_id", input.ClientID},
		{"redirect_uri", input.RedirectURI}, {"code_challenge", input.Challenge},
	} {
		if field.value == "" {
			missing(c, source, field.name)
			return false
		}
	}
	if input.ResponseType != "code" {
		fail(c, 422, "response_type must be code")
		return false
	}
	known, allowed := allowedRedirect(input.ClientID, input.RedirectURI)
	switch {
	case !known:
		fail(c, 404, "oauth client not found")
	case !allowed:
		fail(c, 422, "redirect uri is not allowed")
	case input.ChallengeMethod != "S256" || !verifierText.MatchString(input.Challenge):
		fail(c, 422, "a valid S256 code challenge is required")
	case len(input.Scope) > 512 || (input.State != nil && len(*input.State) > 4096):
		fail(c, 422, "state or scope exceeds maximum length")
	default:
		return true
	}
	return false
}

func (s *Server) oauthAuthorizeGET(c *gin.Context) {
	noCache(c)
	input := oauthRequest{ChallengeMethod: "S256"}
	if c.ShouldBindQuery(&input) != nil {
		fail(c, 422, "invalid authorization request")
		return
	}
	input.Approved = nil
	if !validateOAuth(c, input, "query") {
		return
	}
	s.requireUser(c)
	if c.IsAborted() {
		return
	}
	location, err := s.authorize(c, input)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.Redirect(http.StatusTemporaryRedirect, location)
}

func (s *Server) oauthAuthorizePOST(c *gin.Context) {
	noCache(c)
	input := oauthRequest{ChallengeMethod: "S256"}
	if !jsonBody(c, &input) || !validateOAuth(c, input, "body") {
		return
	}
	location, err := s.authorize(c, input)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, gin.H{"redirectUrl": location, "serverTime": nowISO()})
}

func (s *Server) authorize(c *gin.Context, input oauthRequest) (string, error) {
	params := url.Values{}
	if input.State != nil {
		params.Set("state", *input.State)
	}
	if input.Approved != nil && !*input.Approved {
		params.Set("error", "access_denied")
	} else {
		code := randomToken("", 32)
		entry := oauthCode{CodeHash: digest(code), UserID: caller(c).ID, ClientID: input.ClientID, RedirectURI: input.RedirectURI,
			Scope: input.Scope, Challenge: input.Challenge, ExpiresAt: clock().Add(oauthTTL)}
		if err := s.db.WithContext(c.Request.Context()).Create(&entry).Error; err != nil {
			return "", err
		}
		params.Set("code", code)
	}
	return input.RedirectURI + "?" + params.Encode(), nil
}

func (s *Server) oauthToken(c *gin.Context) {
	noCache(c)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	mediaType, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if mediaType != "application/x-www-form-urlencoded" || c.Request.ParseForm() != nil {
		fail(c, 422, "expected URL-encoded form")
		return
	}
	form := c.Request.PostForm
	for _, field := range []string{"grant_type", "code", "client_id", "redirect_uri", "code_verifier"} {
		if !form.Has(field) {
			missing(c, "body", field)
			return
		}
	}
	if form.Get("grant_type") != "authorization_code" {
		fail(c, 422, "grant_type must be authorization_code")
		return
	}
	clientID, redirect := form.Get("client_id"), form.Get("redirect_uri")
	known, allowed := allowedRedirect(clientID, redirect)
	if !known {
		fail(c, 404, "oauth client not found")
		return
	}
	if !allowed {
		fail(c, 400, "redirect uri is not allowed")
		return
	}
	verifier := form.Get("code_verifier")
	if !validVerifier.MatchString(verifier) {
		fail(c, 400, errGrant.Error())
		return
	}
	var token, scope string
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var entry oauthCode
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&entry, "code_hash = ?", digest(form.Get("code"))).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errGrant
		}
		if err != nil {
			return err
		}
		now := clock()
		if entry.ConsumedAt != nil || !entry.ExpiresAt.After(now) || entry.ClientID != clientID ||
			entry.RedirectURI != redirect || !equal(entry.Challenge, challenge(verifier)) {
			return errGrant
		}
		var u user
		if err := tx.Take(&u, "id = ?", entry.UserID).Error; err != nil {
			return err
		}
		if u.Disabled {
			return errDisabled
		}
		if err := tx.Model(&entry).Update("consumed_at", now).Error; err != nil {
			return err
		}
		scope = entry.Scope
		token, _, err = issueUserToken(tx, u.ID, "access", userTTL)
		return err
	})
	switch {
	case errors.Is(err, errGrant):
		fail(c, 400, errGrant.Error())
	case errors.Is(err, errDisabled):
		fail(c, 403, errDisabled.Error())
	case err != nil:
		s.databaseError(c, err)
	default:
		c.JSON(200, gin.H{"access_token": token, "expires_in": int(userTTL.Seconds()), "token_type": "Bearer",
			"scope": scope, "refresh_token": nil})
	}
}
