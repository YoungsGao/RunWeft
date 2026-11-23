package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const tokensCallbackPath = apiPrefix + "/integrations/tokens/callback"

type tokensChallenge struct {
	TicketHash   string `gorm:"primaryKey"`
	UserID       string
	Issuer       string
	RedirectURI  string
	StateHash    *string
	BrowserHash  *string
	Verifier     []byte
	PreviousLink *time.Time
	ConsumedAt   *time.Time
	ExpiresAt    time.Time
}

type tokensLink struct {
	UserID       string `gorm:"primaryKey"`
	Issuer       string
	Account      []byte
	KeyID        string
	Status       string
	SealedTokens []byte
	AccessExpiry time.Time
	LinkedAt     time.Time
}

type tokensPair struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	ExpiresIn int64  `json:"expires_in"`
}

type modelPreferences struct {
	Disabled []string          `json:"disabled"`
	Names    map[string]string `json:"names"`
}

func (p modelProfile) effectiveOffers() []modelOffer {
	offers := p.decodedOffers()
	if len(p.Preferences) == 0 {
		return offers
	}
	var preferences modelPreferences
	if json.Unmarshal(p.Preferences, &preferences) != nil {
		return offers
	}
	disabled := map[string]bool{}
	for _, id := range preferences.Disabled {
		disabled[id] = true
	}
	result := make([]modelOffer, 0, len(offers))
	for _, offer := range offers {
		if len(offer.Models) > 0 {
			items := make([]modelSpec, 0, len(offer.Models))
			for _, model := range offer.Models {
				if disabled[model.ID] {
					continue
				}
				if name := preferences.Names[model.ID]; name != "" {
					model.Name = &name
				}
				items = append(items, model)
			}
			if len(items) == 0 {
				continue
			}
			offer.Models = items
		}
		result = append(result, offer)
	}
	return result
}

func tokensProfileID(owner string) string { return "mp_tokens_" + digest(owner)[:28] }

func (s *Server) registerTokensRoutes(api *gin.RouterGroup) {
	root := "/integrations/tokens"
	api.GET(root+"/start", s.tokensStart)
	api.GET(root+"/callback", s.tokensCallback)
	link := api.Group(root, s.requireUser)
	link.GET("", s.readTokens)
	link.POST("/link", throttle(2, 8), s.tokensBegin)
	link.DELETE("/link", s.tokensUnlink)
	link.GET("/account", s.tokensInfo("account"))
	link.GET("/usage", s.tokensInfo("usage"))
	link.POST("/embed-ticket", s.tokensInfo("embed"))
	link.POST("/sync", throttle(2, 8), s.tokensSync)
	link.PUT("/models", s.tokensModels)
	api.POST("/model-profiles/:profile/rotate-key", s.requireUser, throttle(2, 8), s.tokensRotate)
	admin := api.Group("/admin/integrations/tokens", s.requireUser, requireAdmin)
	admin.GET("", s.tokensSettings(false))
	admin.PUT("", s.tokensSettings(true))
}

func (s *Server) tokensIssuer(db *gorm.DB) (string, string, error) {
	var stored *string
	if err := readInstance(db, "tokens_url", &stored); err != nil {
		return "", "", err
	}
	if stored != nil {
		return *stored, "setting", nil
	}
	if s.config.TokensURL != "" {
		return s.config.TokensURL, "environment", nil
	}
	return "", "", nil
}

func loadTokensLink(db *gorm.DB, owner string) (tokensLink, error) {
	var link tokensLink
	err := db.Take(&link, "user_id = ?", owner).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return link, err
}

func (s *Server) tokensStatus(db *gorm.DB, owner string) (gin.H, error) {
	issuer, _, err := s.tokensIssuer(db)
	if err != nil {
		return nil, err
	}
	link, err := loadTokensLink(db, owner)
	if err != nil {
		return nil, err
	}
	var current, source any
	if issuer != "" {
		source = issuer
	}
	if link.UserID != "" {
		current = gin.H{"status": link.Status, "issuer": link.Issuer, "account": json.RawMessage(link.Account), "linkedAt": iso(link.LinkedAt),
			"relinkSoon": clock().Sub(link.LinkedAt) > 335*24*time.Hour}
	}
	return gin.H{"available": issuer != "", "tokensUrl": source, "secretConfigured": true, "link": current}, nil
}

func (s *Server) readTokens(c *gin.Context) {
	noCache(c)
	view, err := s.tokensStatus(s.db.WithContext(c.Request.Context()), caller(c).ID)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, view)
}

func (s *Server) tokensSettings(update bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		db := s.db.WithContext(c.Request.Context())
		if update {
			var input struct {
				URL *string `json:"tokensUrl"`
			}
			if !jsonBody(c, &input) {
				return
			}
			next := strings.TrimRight(strings.TrimSpace(ptrText(input.URL)), "/")
			if next != "" && (!validOrigin(next) || len(next) > 255) {
				fail(c, 422, "Tokens Anywhere requires an HTTP(S) origin")
				return
			}
			err := db.Transaction(func(tx *gorm.DB) error {
				if err := lockAdmin(tx, caller(c).ID); err != nil {
					return err
				}
				issuer, _, err := s.tokensIssuer(tx)
				if err != nil || issuer == next {
					return err
				}
				var count int64
				if err := tx.Model(&tokensLink{}).Count(&count).Error; err != nil {
					return err
				}
				if count > 0 {
					return problem(409, "tokens_links_exist", "unlink accounts before changing the Tokens Anywhere origin")
				}
				return putInstance(tx, "tokens_url", next)
			})
			if err != nil {
				s.operationError(c, err, "settings")
				return
			}
		}
		issuer, source, err := s.tokensIssuer(db)
		if err != nil {
			s.databaseError(c, err)
			return
		}
		var count int64
		if err := db.Model(&tokensLink{}).Count(&count).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, gin.H{"tokensUrl": optionalText(issuer), "source": optionalText(source), "linkedAccounts": count, "secretConfigured": true})
	}
}

func optionalText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Server) tokensBegin(c *gin.Context) {
	owner := caller(c).ID
	db := s.db.WithContext(c.Request.Context())
	issuer, _, err := s.tokensIssuer(db)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	if issuer == "" {
		fail(c, 409, gin.H{"code": "tokens_disabled", "message": "Tokens Anywhere is disabled"})
		return
	}
	origin := s.origin(c)
	if !validOrigin(origin) || len(origin) > 400 {
		fail(c, 400, "invalid public origin")
		return
	}
	ticket := randomToken("tst_", 32)
	row := tokensChallenge{TicketHash: digest(ticket), UserID: owner, Issuer: issuer, RedirectURI: origin + tokensCallbackPath, ExpiresAt: clock().Add(time.Minute)}
	link, err := loadTokensLink(db, owner)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	if link.UserID != "" {
		row.PreviousLink = &link.LinkedAt
	}
	if err := db.Create(&row).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	noCache(c)
	c.JSON(200, gin.H{"startUrl": origin + apiPrefix + "/integrations/tokens/start?ticket=" + url.QueryEscape(ticket)})
}

func (s *Server) tokensCookie(c *gin.Context) (string, bool) {
	secure := strings.HasPrefix(s.origin(c), "https://")
	if secure {
		return "__Host-aa_tokens_link", true
	}
	return "aa_tokens_link", false
}

func (s *Server) tokensRedirect(c *gin.Context, status string, clear bool) {
	if clear {
		name, secure := s.tokensCookie(c)
		c.SetSameSite(http.SameSiteLaxMode)
		c.SetCookie(name, "", -1, "/", "", secure, true)
	}
	c.Header("Referrer-Policy", "no-referrer")
	noCache(c)
	c.Redirect(302, "/?tokensLink="+url.QueryEscape(status)+"#/settings/model-configs")
}

func (s *Server) tokensStart(c *gin.Context) {
	db := s.db.WithContext(c.Request.Context())
	var row tokensChallenge
	raw := digest(c.Query("ticket"))
	state, browser, verifier := randomToken("", 32), randomToken("", 32), randomToken("", 48)
	hash, browserHash := digest(state), digest(browser)
	box, err := s.secretBox("tokens-link-verifier")
	if err != nil {
		s.tokensRedirect(c, "link_expired", false)
		return
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, "ticket_hash = ? AND state_hash IS NULL AND expires_at > ?", raw, clock()).Error
		if err != nil {
			return err
		}
		issuer, _, err := s.tokensIssuer(tx)
		if err != nil {
			return err
		}
		if issuer != row.Issuer || row.RedirectURI != s.origin(c)+tokensCallbackPath {
			return gorm.ErrRecordNotFound
		}
		return tx.Model(&row).UpdateColumns(map[string]any{"state_hash": hash, "browser_hash": browserHash,
			"verifier": box.Seal(nil, nil, []byte(verifier), []byte(hash)), "expires_at": clock().Add(10 * time.Minute)}).Error
	})
	if err != nil {
		s.tokensRedirect(c, "link_expired", false)
		return
	}
	name, secure := s.tokensCookie(c)
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(name, browser, 600, "/", "", secure, true)
	query := url.Values{"response_type": {"code"}, "client_id": {"agents-anywhere"}, "redirect_uri": {row.RedirectURI},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"}, "state": {state}}
	noCache(c)
	c.Header("Referrer-Policy", "no-referrer")
	c.Redirect(302, row.Issuer+"/oauth/authorize/?"+query.Encode())
}

func (s *Server) tokensCallback(c *gin.Context) {
	name, _ := s.tokensCookie(c)
	browser, err := c.Cookie(name)
	state := c.Query("state")
	if err != nil || browser == "" || state == "" {
		s.tokensRedirect(c, "invalid_state", true)
		return
	}
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	hash := digest(state)
	var row tokensChallenge
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row,
			"state_hash = ? AND browser_hash = ? AND consumed_at IS NULL AND expires_at > ?", hash, digest(browser), clock()).Error; err != nil {
			return err
		}
		return tx.Model(&row).UpdateColumn("consumed_at", clock()).Error
	})
	if err != nil {
		s.tokensRedirect(c, "invalid_state", true)
		return
	}
	if c.Query("iss") != row.Issuer || row.RedirectURI != s.origin(c)+tokensCallbackPath {
		s.tokensRedirect(c, "invalid_issuer", true)
		return
	}
	if c.Query("error") != "" || c.Query("code") == "" {
		code := "authorization_failed"
		if c.Query("error") == "access_denied" {
			code = "access_denied"
		}
		s.tokensRedirect(c, code, true)
		return
	}
	box, err := s.secretBox("tokens-link-verifier")
	if err != nil {
		s.tokensRedirect(c, "link_expired", true)
		return
	}
	verifier, err := box.Open(nil, nil, row.Verifier, []byte(hash))
	if err != nil {
		s.tokensRedirect(c, "link_expired", true)
		return
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {"agents-anywhere"}, "code": {c.Query("code")},
		"code_verifier": {string(verifier)}, "redirect_uri": {row.RedirectURI}}
	pair, err := requestTokensPair(ctx, row.Issuer, form)
	if err != nil {
		s.tokensRedirect(c, "exchange_failed", true)
		return
	}
	me, _ := tokensRequest(ctx, row.Issuer, http.MethodGet, "/api/v1/me", pair.Access, nil)
	account, _ := json.Marshal(keepFields(me, "id", "displayName", "email"))
	link := tokensLink{UserID: row.UserID, Issuer: row.Issuer, Account: account, Status: "linked", LinkedAt: clock()}
	if err = s.sealTokensPair(&link, pair); err != nil {
		s.tokensRedirect(c, "exchange_failed", true)
		return
	}
	// A replacement fetches its own managed key and catalog before the previous link is removed.
	var prepared *modelProfile
	if row.PreviousLink != nil {
		profile, keyID, prepareErr := s.prepareTokensProfile(ctx, link, pair.Access)
		if prepareErr != nil {
			s.tokensRedirect(c, "catalog_unavailable", true)
			return
		}
		prepared = &profile
		link.KeyID = keyID
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var gate int
		if err := tx.Raw("SELECT id FROM bootstrap_lock WHERE id=1 FOR UPDATE").Row().Scan(&gate); err != nil {
			return err
		}
		if err := lockModelUser(tx, row.UserID); err != nil {
			return err
		}
		issuer, _, err := s.tokensIssuer(tx)
		if err != nil {
			return err
		}
		if issuer != row.Issuer {
			return gorm.ErrRecordNotFound
		}
		current, err := loadTokensLink(tx, row.UserID)
		if err != nil {
			return err
		}
		if (row.PreviousLink == nil) != (current.UserID == "") || row.PreviousLink != nil && !row.PreviousLink.Equal(current.LinkedAt) {
			return gorm.ErrRecordNotFound
		}
		if prepared != nil {
			if err := s.persistTokensProfile(tx, row.UserID, *prepared); err != nil {
				return err
			}
		}
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&link).Error
	})
	if err != nil {
		s.tokensRedirect(c, "link_expired", true)
		return
	}
	profileReady := prepared != nil
	if !profileReady {
		_, syncErr := s.syncTokensProfile(ctx, row.UserID)
		profileReady = syncErr == nil
	}
	if profileReady {
		_ = db.Transaction(func(tx *gorm.DB) error {
			if err := lockModelUser(tx, row.UserID); err != nil {
				return err
			}
			current, err := loadTokensLink(tx, row.UserID)
			if err != nil || current.UserID == "" || !current.LinkedAt.Equal(link.LinkedAt) {
				return err
			}
			selection, err := loadModelChannel(tx, row.UserID)
			if err != nil || selection.Channel == "tokens" {
				return err
			}
			selection.Channel = "tokens"
			selection.Revision++
			now := clock()
			selection.StartedAt = &now
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&selection).Error; err != nil {
				return err
			}
			return s.syncModelAssignments(tx, row.UserID, "tokens", "", "", nil, false)
		})
	}
	s.streams.signal("dashboard:" + row.UserID)
	s.kickModelChannels(row.UserID)
	name, secure := s.tokensCookie(c)
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(name, "", -1, "/", "", secure, true)
	noCache(c)
	c.Header("Referrer-Policy", "no-referrer")
	c.Redirect(302, row.Issuer+"/oauth/done/")
}

var tokensHTTP = &http.Client{Timeout: 8 * time.Second,
	Transport:     &http.Transport{MaxResponseHeaderBytes: 32 << 10, IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func tokensRequest(ctx context.Context, issuer, method, endpoint, access string, payload any) (map[string]any, error) {
	var data io.Reader
	contentType := ""
	switch value := payload.(type) {
	case nil:
	case url.Values:
		data, contentType = strings.NewReader(value.Encode()), "application/x-www-form-urlencoded"
	default:
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		data, contentType = bytes.NewReader(body), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, issuer+endpoint, data)
	if err != nil {
		return nil, problem(502, "tokens_unavailable", "Tokens Anywhere is unavailable")
	}
	req.Header.Set("Accept", "application/json")
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	response, err := tokensHTTP.Do(req)
	if err != nil {
		return nil, problem(502, "tokens_unavailable", "Tokens Anywhere is unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode == 204 {
		return map[string]any{}, nil
	}
	var raw json.RawMessage
	if json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&raw) != nil {
		return nil, problem(502, "tokens_unavailable", "Tokens Anywhere returned an invalid response")
	}
	result, err := decodeObject(raw)
	if err != nil {
		return nil, problem(502, "tokens_unavailable", "Tokens Anywhere returned an invalid response")
	}
	if response.StatusCode/100 != 2 {
		if result["error"] == "invalid_grant" {
			return nil, problem(409, "tokens_reauth_required", "link Tokens Anywhere again")
		}
		return nil, problem(502, "tokens_unavailable", "Tokens Anywhere rejected the request")
	}
	return result, nil
}

func requestTokensPair(ctx context.Context, issuer string, form url.Values) (tokensPair, error) {
	result, err := tokensRequest(ctx, issuer, http.MethodPost, "/api/v1/oauth/token", "", form)
	if err != nil {
		return tokensPair{}, err
	}
	pair := tokensPair{Access: jsonText(result["access_token"]), Refresh: jsonText(result["refresh_token"]), ExpiresIn: valueNumber(result["expires_in"])}
	if pair.Access == "" || pair.Refresh == "" || len(pair.Access) > 32000 || len(pair.Refresh) > 32000 {
		return pair, problem(502, "tokens_unavailable", "Tokens Anywhere returned invalid credentials")
	}
	if pair.ExpiresIn <= 0 {
		pair.ExpiresIn = 3600
	}
	pair.ExpiresIn = min(pair.ExpiresIn, 86400)
	return pair, nil
}

func (s *Server) sealTokensPair(link *tokensLink, pair tokensPair) error {
	box, err := s.secretBox("tokens-link-key")
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(pair)
	link.SealedTokens = box.Seal(nil, nil, raw, []byte(link.UserID+":"+link.Issuer))
	link.AccessExpiry = clock().Add(time.Duration(pair.ExpiresIn) * time.Second)
	return nil
}

func (s *Server) openTokensPair(link tokensLink) (tokensPair, error) {
	box, err := s.secretBox("tokens-link-key")
	if err != nil {
		return tokensPair{}, err
	}
	raw, err := box.Open(nil, nil, link.SealedTokens, []byte(link.UserID+":"+link.Issuer))
	if err != nil {
		return tokensPair{}, err
	}
	var pair tokensPair
	err = json.Unmarshal(raw, &pair)
	return pair, err
}

func (s *Server) tokensAccess(ctx context.Context, owner string) (tokensLink, string, error) {
	var link tokensLink
	var pair tokensPair
	var refreshError error
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&link, "user_id = ?", owner).Error
		if err != nil {
			return err
		}
		if link.Status == "reauth_required" {
			return problem(409, "tokens_reauth_required", "link Tokens Anywhere again")
		}
		pair, err = s.openTokensPair(link)
		if err != nil || link.AccessExpiry.After(clock().Add(60*time.Second)) {
			return err
		}
		pair, err = requestTokensPair(ctx, link.Issuer, url.Values{"grant_type": {"refresh_token"}, "client_id": {"agents-anywhere"}, "refresh_token": {pair.Refresh}})
		if err != nil {
			var known *apiProblem
			if errors.As(err, &known) && known.Code == "tokens_reauth_required" {
				refreshError = err
				return tx.Model(&link).UpdateColumn("status", "reauth_required").Error
			}
			return err
		}
		if err := s.sealTokensPair(&link, pair); err != nil {
			return err
		}
		return tx.Model(&link).UpdateColumns(map[string]any{"sealed_tokens": link.SealedTokens, "access_expiry": link.AccessExpiry}).Error
	})
	if err == nil {
		err = refreshError
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = problem(404, "tokens_not_linked", "Tokens Anywhere is not linked")
	}
	return link, pair.Access, err
}

func keepFields(data map[string]any, keys ...string) gin.H {
	result := make(gin.H, len(keys))
	for _, key := range keys {
		switch value := data[key].(type) {
		case string, json.Number, bool, nil:
			result[key] = value
		}
	}
	return result
}

func (s *Server) tokensInfo(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		link, access, err := s.tokensAccess(ctx, caller(c).ID)
		if err != nil {
			s.operationError(c, err, "link")
			return
		}
		noCache(c)
		switch action {
		case "account":
			me, err := tokensRequest(ctx, link.Issuer, http.MethodGet, "/api/v1/me", access, nil)
			if err != nil {
				s.operationError(c, err, "link")
				return
			}
			balance, err := tokensRequest(ctx, link.Issuer, http.MethodGet, "/api/v1/balance", access, nil)
			if err != nil {
				s.operationError(c, err, "link")
				return
			}
			c.JSON(200, gin.H{"account": keepFields(me, "id", "displayName", "email"), "balance": keepFields(balance, "balance", "available", "held", "bonus"),
				"links": gin.H{"console": link.Issuer + "/console/", "billing": link.Issuer + "/console/settings/billing/", "usage": link.Issuer + "/console/usage/"}})
		case "usage":
			days, ok := intParam(c, "days", 30, 1, 92)
			if !ok {
				return
			}
			now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*60*60))
			from, to := now.AddDate(0, 0, 1-int(days)).Format(time.DateOnly), now.Format(time.DateOnly)
			query := url.Values{"from": {from}, "to": {to}, "groupBy": {"model"}}
			result, err := tokensRequest(ctx, link.Issuer, http.MethodGet, "/api/v1/usage/daily?"+query.Encode(), access, nil)
			if err != nil {
				s.operationError(c, err, "usage")
				return
			}
			items := []gin.H{}
			if list, ok := result["items"].([]any); ok {
				for _, item := range list {
					items = append(items, keepFields(objectValue(item), "date", "model", "requests", "inputTokens", "outputTokens", "cacheReadTokens", "cacheWrite5mTokens", "cacheWrite1hTokens", "amountCharged"))
				}
			}
			c.JSON(200, gin.H{"from": from, "to": to, "items": items})
		case "embed":
			input := struct {
				Next string `json:"next"`
			}{Next: "/console/"}
			if !jsonBody(c, &input) {
				return
			}
			next, err := url.Parse(input.Next)
			if err != nil || len(input.Next) > 512 || next.IsAbs() || next.Host != "" || !strings.HasPrefix(next.Path, "/console/") || strings.Contains(next.Path, "..") || strings.Contains(next.Path, "\\") {
				fail(c, 422, "invalid console path")
				return
			}
			result, err := tokensRequest(ctx, link.Issuer, http.MethodPost, "/api/v1/oauth/embed-tickets", access, input)
			if err != nil {
				s.operationError(c, err, "link")
				return
			}
			address := jsonText(result["url"])
			if !strings.HasPrefix(address, link.Issuer+"/embed/start/") {
				fail(c, 502, "invalid Tokens Anywhere embed URL")
				return
			}
			c.JSON(200, gin.H{"url": address, "origin": link.Issuer, "expiresAt": jsonText(result["expiresAt"])})
		}
	}
}

func (s *Server) prepareTokensProfile(ctx context.Context, link tokensLink, access string) (modelProfile, string, error) {
	result, err := tokensRequest(ctx, link.Issuer, http.MethodPost, "/api/v1/keys/managed", access, gin.H{"app": "agents-anywhere"})
	if err != nil {
		return modelProfile{}, "", err
	}
	key, id := jsonText(result["secret"]), jsonText(objectValue(result["key"])["id"])
	if key == "" || len(key) > 8192 || !operationID(id) {
		return modelProfile{}, "", problem(502, "tokens_unavailable", "Tokens Anywhere returned no managed key")
	}
	gateway := link.Issuer
	if state, err := tokensRequest(ctx, link.Issuer, http.MethodGet, "/api/v1/status", "", nil); err == nil {
		value := strings.TrimRight(jsonText(state["apiBaseUrl"]), "/")
		if value != "" && validOrigin(value) {
			gateway = value
		}
	}
	catalog, err := tokensRequest(ctx, gateway, http.MethodGet, "/v1/models", key, nil)
	if err != nil {
		return modelProfile{}, "", err
	}
	models := []modelSpec{}
	anthropic := []modelSpec{}
	seen := map[string]bool{}
	items, _ := catalog["data"].([]any)
	for _, value := range items {
		item := objectValue(value)
		id := strings.TrimSpace(jsonText(item["id"]))
		if id == "" || len(id) > 256 || strings.ContainsAny(id, "\r\n\x00") || seen[id] {
			continue
		}
		seen[id] = true
		model := modelSpec{ID: id, Efforts: []string{}, Input: []string{"text"}}
		if vendor := jsonText(item["owned_by"]); vendor == "anthropic" {
			anthropic = append(anthropic, model)
		}
		models = append(models, model)
		if len(models) >= 1024 {
			break
		}
	}
	if len(models) == 0 {
		return modelProfile{}, "", problem(409, "catalog_empty", "the managed key reaches no models")
	}
	offers := []modelOffer{{Format: "openai_responses", BaseURL: gateway + "/v1", Models: models},
		{Format: "openai_chat", BaseURL: gateway + "/v1", Models: models}}
	if len(anthropic) > 0 {
		offers = append(offers, modelOffer{Format: "anthropic", BaseURL: gateway, Models: anthropic})
	}
	raw, _ := json.Marshal(offers)
	profile := modelProfile{ID: tokensProfileID(link.UserID), UserID: link.UserID, Name: "Tokens Anywhere", Source: "tokens", Offers: raw, CreatedAt: clock(), UpdatedAt: clock(), Revision: 1}
	box, err := s.secretBox("model-profile-key")
	if err != nil {
		return modelProfile{}, "", err
	}
	profile.SealedKey = box.Seal(nil, nil, []byte(key), []byte(profile.UserID+":"+profile.ID))
	return profile, id, nil
}

func (s *Server) persistTokensProfile(tx *gorm.DB, owner string, profile modelProfile) error {
	var old modelProfile
	err := tx.Take(&old, "id = ? AND user_id = ?", profile.ID, owner).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err == nil {
		if _, err := s.markProfilesPending(tx, owner, "tokens"); err != nil {
			return err
		}
		profile.Revision, profile.CreatedAt, profile.Preferences = old.Revision+1, old.CreatedAt, old.Preferences
		return tx.Save(&profile).Error
	}
	return tx.Create(&profile).Error
}

func (s *Server) syncTokensProfile(ctx context.Context, owner string) (modelProfile, error) {
	link, access, err := s.tokensAccess(ctx, owner)
	if err != nil {
		return modelProfile{}, err
	}
	profile, keyID, err := s.prepareTokensProfile(ctx, link, access)
	if err != nil {
		return modelProfile{}, err
	}
	db := s.db.WithContext(ctx)
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, owner); err != nil {
			return err
		}
		current, err := loadTokensLink(tx, owner)
		if err != nil {
			return err
		}
		if current.UserID == "" || !current.LinkedAt.Equal(link.LinkedAt) {
			return problem(409, "tokens_link_changed", "link changed during catalog sync")
		}
		if err := s.persistTokensProfile(tx, owner, profile); err != nil {
			return err
		}
		return tx.Model(&current).UpdateColumn("key_id", keyID).Error
	})
	if err == nil {
		err = db.Take(&profile, "id = ? AND user_id = ?", profile.ID, owner).Error
	}
	if err == nil {
		s.streams.signal("dashboard:" + owner)
		s.kickModelChannels(owner)
	}
	return profile, err
}

func (s *Server) tokensSync(c *gin.Context) {
	profile, err := s.syncTokensProfile(c.Request.Context(), caller(c).ID)
	if err != nil {
		s.operationError(c, err, "profile")
		return
	}
	noCache(c)
	c.JSON(200, profile.view())
}

func (s *Server) tokensModels(c *gin.Context) {
	input := modelPreferences{Disabled: []string{}, Names: map[string]string{}}
	if !jsonBody(c, &input) {
		return
	}
	if len(input.Disabled) > 1024 || len(input.Names) > 1024 {
		fail(c, 422, "too many model preferences")
		return
	}
	for id, name := range input.Names {
		name = strings.TrimSpace(name)
		if id == "" || len(id) > 256 || name == "" || len(name) > 128 || strings.ContainsAny(name, "\r\n\x00") {
			fail(c, 422, "invalid model name")
			return
		}
		input.Names[id] = name
	}
	raw, _ := json.Marshal(input)
	owner := caller(c).ID
	var applying int64
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, owner); err != nil {
			return err
		}
		var profile modelProfile
		if err := tx.Take(&profile, "id = ? AND user_id = ?", tokensProfileID(owner), owner).Error; err != nil {
			return err
		}
		var err error
		applying, err = s.markProfilesPending(tx, owner, "tokens")
		if err != nil {
			return err
		}
		return tx.Model(&profile).UpdateColumns(map[string]any{"preferences": raw, "revision": gorm.Expr("revision + 1"), "updated_at": clock()}).Error
	})
	if err != nil {
		s.operationError(c, err, "profile")
		return
	}
	s.streams.signal("dashboard:" + owner)
	s.kickModelChannels(owner)
	c.JSON(200, gin.H{"applying": applying > 0})
}

func (s *Server) tokensUnlink(c *gin.Context) {
	owner := caller(c).ID
	ctx := c.Request.Context()
	var link tokensLink
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, owner); err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&link, "user_id = ?", owner).Error; err != nil {
			return err
		}
		selection, err := loadModelChannel(tx, owner)
		if err != nil {
			return err
		}
		var count int64
		err = tx.Model(&modelAssignment{}).Where("user_id = ? AND (desired = 'tokens' OR actual = 'tokens' OR channel_override = 'tokens')", owner).Count(&count).Error
		if err != nil {
			return err
		}
		if count > 0 || selection.Channel == "tokens" {
			return problem(409, "channel_in_use", "switch away from Tokens Anywhere before unlinking")
		}
		if err := tx.Where("id = ? AND user_id = ?", tokensProfileID(owner), owner).Delete(&modelProfile{}).Error; err != nil {
			return err
		}
		return tx.Delete(&link).Error
	})
	if err != nil {
		s.operationError(c, err, "link")
		return
	}
	revoked := false
	if pair, err := s.openTokensPair(link); err == nil && pair.Refresh != "" {
		_, err = tokensRequest(ctx, link.Issuer, http.MethodPost, "/api/v1/oauth/revoke", "", url.Values{"token": {pair.Refresh}})
		revoked = err == nil
	}
	s.streams.signal("dashboard:" + owner)
	c.JSON(200, gin.H{"revoked": revoked})
}

func (s *Server) tokensRotate(c *gin.Context) {
	var input struct {
		AllowInterrupt bool `json:"allowInterrupt"`
	}
	if !jsonBody(c, &input) {
		return
	}
	owner := caller(c).ID
	if c.Param("profile") != tokensProfileID(owner) {
		fail(c, 404, "managed profile not found")
		return
	}
	ctx := c.Request.Context()
	link, access, err := s.tokensAccess(ctx, owner)
	if err != nil {
		s.operationError(c, err, "link")
		return
	}
	if link.KeyID == "" {
		fail(c, 409, "sync the managed profile first")
		return
	}
	var count int64
	if err := s.db.WithContext(ctx).Table("run_claims").Joins("JOIN sessions ON sessions.id = run_claims.session_id").
		Where("sessions.user_id = ? AND run_claims.status IN ('pending','accepted','unknown')", owner).Count(&count).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	if count > 0 && !input.AllowInterrupt {
		fail(c, 409, "wait for the active turn before rotating the model key")
		return
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, owner); err != nil {
			return err
		}
		current, err := loadTokensLink(tx, owner)
		if err != nil {
			return err
		}
		if current.UserID == "" || !current.LinkedAt.Equal(link.LinkedAt) || current.KeyID != link.KeyID {
			return problem(409, "tokens_link_changed", "link changed before key rotation")
		}
		var profile modelProfile
		if err := tx.Take(&profile, "id = ? AND user_id = ?", tokensProfileID(owner), owner).Error; err != nil {
			return err
		}
		if _, err := s.markProfilesPending(tx, owner, "tokens"); err != nil {
			return err
		}
		result, err := tokensRequest(ctx, link.Issuer, http.MethodPost, "/api/v1/keys/"+url.PathEscape(link.KeyID)+"/rotate", access, nil)
		if err != nil {
			return err
		}
		key := jsonText(result["secret"])
		if key == "" || len(key) > 8192 {
			return problem(502, "tokens_unavailable", "key rotation outcome is unknown. Sync the profile")
		}
		box, err := s.secretBox("model-profile-key")
		if err != nil {
			return err
		}
		return tx.Model(&profile).UpdateColumns(map[string]any{"sealed_key": box.Seal(nil, nil, []byte(key), []byte(owner+":"+profile.ID)),
			"revision": gorm.Expr("revision + 1"), "updated_at": clock()}).Error
	})
	if err != nil {
		s.operationError(c, err, "profile")
		return
	}
	s.streams.signal("dashboard:" + owner)
	s.kickModelChannels(owner)
	s.replyChannel(c, owner)
}
