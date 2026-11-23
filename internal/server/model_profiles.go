package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type modelProfile struct {
	ID          string
	UserID      string
	Name        string
	Source      string
	Preferences []byte
	Revision    int64
	Offers      []byte
	SealedKey   []byte
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type modelSpec struct {
	ID              string   `json:"id"`
	Name            *string  `json:"name"`
	Efforts         []string `json:"efforts"`
	Input           []string `json:"input"`
	Vendor          *string  `json:"vendor"`
	ContextWindow   *int64   `json:"contextWindow"`
	MaxOutputTokens *int64   `json:"maxOutputTokens"`
}

type modelOffer struct {
	Format  string      `json:"format"`
	BaseURL string      `json:"baseUrl"`
	Models  []modelSpec `json:"models"`
}

type profileInput struct {
	Name    *string       `json:"name"`
	APIKey  *string       `json:"apiKey"`
	BaseURL *string       `json:"baseUrl"`
	Offers  *[]modelOffer `json:"offers"`
}

func (s *Server) registerModelRoutes(api *gin.RouterGroup) {
	profiles := api.Group("/model-profiles", s.requireUser)
	profiles.GET("", s.listProfiles)
	profiles.POST("", throttle(2, 8), s.editProfile(false))
	profiles.PATCH("/:profile", throttle(2, 8), s.editProfile(true))
	profiles.DELETE("/:profile", s.deleteProfile)
	channel := api.Group("/model-config/channel", s.requireUser)
	channel.GET("", s.readChannel)
	channel.PUT("", s.changeChannel(false))
	channel.PUT("/runtimes/:id/:runtime", s.changeChannel(true))
	channel.POST("/retry", s.retryChannel)
}

func (p modelProfile) decodedOffers() []modelOffer {
	var result []modelOffer
	_ = json.Unmarshal(p.Offers, &result)
	return result
}

func (p modelProfile) view() gin.H {
	offers := p.decodedOffers()
	preferences := modelPreferences{Disabled: []string{}, Names: map[string]string{}}
	if len(p.Preferences) > 0 {
		_ = json.Unmarshal(p.Preferences, &preferences)
	}
	host := ""
	if len(offers) > 0 {
		if address, err := url.Parse(offers[0].BaseURL); err == nil {
			host = address.Host
		}
	}
	return gin.H{"id": p.ID, "source": p.Source, "name": p.Name, "originHost": host, "offers": offers, "state": "active",
		"preferences": preferences, "keyHint": "••••", "strategyName": nil,
		"etag": strconv.FormatInt(p.Revision, 10), "updatedAt": iso(p.UpdatedAt)}
}

func (s *Server) modelOverview(db *gorm.DB, owner string) (gin.H, error) {
	var profiles []modelProfile
	if err := db.Where("user_id = ?", owner).Order("created_at, id").Find(&profiles).Error; err != nil {
		return nil, err
	}
	views := make([]gin.H, 0, len(profiles))
	for _, profile := range profiles {
		views = append(views, profile.view())
	}
	var assignments []modelAssignment
	if err := db.Where("user_id = ? AND actual <> 'native'", owner).Order("connector_id, runtime_id").Find(&assignments).Error; err != nil {
		return nil, err
	}
	bindings := make([]gin.H, 0, len(assignments))
	for _, row := range assignments {
		profileID := row.Actual
		if profileID == "tokens" {
			profileID = tokensProfileID(owner)
		}
		bindings = append(bindings, gin.H{"connectorId": row.ConnectorID, "runtimeId": row.RuntimeID, "profileId": profileID,
			"offerFormat": row.OfferFormat, "createdRuntime": row.TargetRuntimeID != "" && row.RuntimeID != row.TargetRuntimeID,
			"status": row.State, "appliedAt": iso(row.UpdatedAt)})
	}
	channel, err := s.channelView(db, owner)
	if err != nil {
		return nil, err
	}
	tokens, err := s.tokensStatus(db, owner)
	if err != nil {
		return nil, err
	}
	return gin.H{"secretConfigured": true, "profiles": views, "assignments": bindings, "tokens": tokens, "channel": channel}, nil
}

func (s *Server) listProfiles(c *gin.Context) {
	noCache(c)
	result, err := s.modelOverview(s.db.WithContext(c.Request.Context()), caller(c).ID)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, result)
}

func lockModelUser(tx *gorm.DB, owner string) error {
	var current user
	return tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Take(&current, "id = ? AND disabled = FALSE", owner).Error
}

func (s *Server) editProfile(update bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input profileInput
		if !jsonBody(c, &input) {
			return
		}
		if (!update && (input.Name == nil || input.APIKey == nil || (input.BaseURL == nil) == (input.Offers == nil))) ||
			(update && input.BaseURL != nil) {
			fail(c, 422, "profile requires name, key and either baseUrl or offers")
			return
		}
		if input.Name != nil {
			name := strings.TrimSpace(*input.Name)
			if name == "" || utf8.RuneCountInString(name) > 64 {
				fail(c, 422, "invalid profile name")
				return
			}
			input.Name = &name
		}
		if key := input.APIKey; key != nil && (*key == "" || len(*key) > 8192 || strings.ContainsAny(*key, "\r\n\x00")) {
			fail(c, 422, "invalid API key")
			return
		}
		ctx := c.Request.Context()
		if input.BaseURL != nil {
			offers, err := probeModelOffers(ctx, *input.BaseURL, *input.APIKey)
			if err != nil {
				s.operationError(c, err, "gateway")
				return
			}
			input.Offers = &offers
		}
		var wire []byte
		if input.Offers != nil {
			if !validOffers(*input.Offers) {
				fail(c, 422, "invalid model offers")
				return
			}
			wire, _ = json.Marshal(input.Offers)
		}
		expected := -int64(1)
		if match := strings.Trim(c.GetHeader("If-Match"), "\" "); match != "" {
			var err error
			expected, err = strconv.ParseInt(match, 10, 64)
			if err != nil || expected < 1 {
				fail(c, 400, "invalid profile etag")
				return
			}
		}
		owner := caller(c).ID
		now := clock()
		row := modelProfile{ID: randomToken("mp_", 20), UserID: owner, Revision: 1, Source: "manual", CreatedAt: now, UpdatedAt: now}
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := lockModelUser(tx, owner); err != nil {
				return err
			}
			if update {
				if err := tx.Take(&row, "id = ? AND user_id = ?", c.Param("profile"), owner).Error; err != nil {
					return err
				}
				if row.Source != "manual" {
					return problem(409, "profile_read_only", "linked profiles are managed by Tokens Anywhere")
				}
				if expected != -1 && row.Revision != expected {
					return problem(409, "profile_revision_conflict", "profile changed. Reload it and try again")
				}
				row.Revision++
				row.UpdatedAt = now
			}
			if input.Name != nil {
				row.Name = *input.Name
			}
			if wire != nil {
				row.Offers = wire
			}
			if input.APIKey != nil {
				box, err := s.secretBox("model-profile-key")
				if err != nil {
					return err
				}
				row.SealedKey = box.Seal(nil, nil, []byte(*input.APIKey), []byte(owner+":"+row.ID))
			}
			if update {
				if _, err := s.markProfilesPending(tx, owner, row.ID); err != nil {
					return err
				}
				return tx.Save(&row).Error
			}
			return tx.Create(&row).Error
		})
		if err != nil {
			s.operationError(c, err, "profile")
			return
		}
		s.streams.signal("dashboard:" + owner)
		s.kickModelChannels(owner)
		noCache(c)
		c.Header("ETag", `"`+strconv.FormatInt(row.Revision, 10)+`"`)
		status := 201
		if update {
			status = 200
		}
		c.JSON(status, row.view())
	}
}

func (s *Server) deleteProfile(c *gin.Context) {
	owner, id := caller(c).ID, c.Param("profile")
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, owner); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&modelAssignment{}).Where("user_id = ? AND (channel_override = ? OR actual = ? OR desired = ?)", owner, id, id, id).Count(&count).Error; err != nil {
			return err
		}
		var channel modelChannel
		if err := tx.Find(&channel, "user_id = ?", owner).Error; err != nil {
			return err
		}
		if count > 0 || channel.Channel == id {
			return problem(409, "profile_in_use", "switch away from this profile before deleting it")
		}
		result := tx.Where("user_id = ? AND id = ? AND source = 'manual'", owner, id).Delete(&modelProfile{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err != nil {
		s.operationError(c, err, "profile")
		return
	}
	s.streams.signal("dashboard:" + owner)
	c.Status(204)
}

func gatewayAddress(raw string) (*url.URL, bool) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	value, err := url.Parse(raw)
	return value, err == nil && len(raw) <= 2048 && (value.Scheme == "http" || value.Scheme == "https") && value.Hostname() != "" &&
		value.User == nil && value.RawQuery == "" && !value.ForceQuery && value.Fragment == "" && value.Opaque == ""
}

func validOffers(offers []modelOffer) bool {
	if len(offers) < 1 || len(offers) > 3 {
		return false
	}
	formats := map[string]bool{}
	for i := range offers {
		offer := &offers[i]
		addr, ok := gatewayAddress(offer.BaseURL)
		if !ok || formats[offer.Format] || len(offer.Models) > 1024 {
			return false
		}
		if offer.Format != "openai_responses" && offer.Format != "openai_chat" && offer.Format != "anthropic" {
			return false
		}
		formats[offer.Format] = true
		offer.BaseURL = addr.String()
		if offer.Models == nil {
			offer.Models = []modelSpec{}
		}
		seen := map[string]bool{}
		for _, model := range offer.Models {
			if model.ID == "" || len(model.ID) > 256 || seen[model.ID] || strings.ContainsAny(model.ID, "\r\n\x00") || len(model.Efforts) > 16 || len(model.Input) > 2 {
				return false
			}
			for _, modality := range model.Input {
				if modality != "text" && modality != "image" {
					return false
				}
			}
			seen[model.ID] = true
		}
	}
	return true
}

var forbiddenGatewayAddresses = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("2002::/16"),
}

func publicGatewayIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range forbiddenGatewayAddresses {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func probeModelOffers(parent context.Context, rawURL, key string) ([]modelOffer, error) {
	base, ok := gatewayAddress(rawURL)
	if !ok {
		return nil, problem(422, "invalid_gateway_address", "baseUrl must be an absolute HTTP or HTTPS URL")
	}
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", base.Hostname())
	if err != nil || len(ips) == 0 {
		return nil, problem(422, "gateway_unreachable", "the model service could not be reached")
	}
	for _, ip := range ips {
		if !publicGatewayIP(ip) {
			return nil, problem(422, "gateway_address_not_allowed", "automatic discovery requires a public address")
		}
	}
	port := base.Port()
	if port == "" {
		port = "80"
		if base.Scheme == "https" {
			port = "443"
		}
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var err error
		for _, ip := range ips {
			var conn net.Conn
			conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, err
	}, MaxResponseHeaderBytes: 32 << 10}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	root := strings.TrimSuffix(base.String(), "/v1")
	bases := []string{root + "/v1"}
	if !strings.HasSuffix(base.Path, "/v1") && base.Path != "" {
		bases = []string{base.String(), root + "/v1"}
	}
	type catalog struct {
		Data []modelSpec `json:"data"`
	}
	rejected := false
	reached := false
	requestJSON := func(method, address string, anthropic bool) (int, json.RawMessage) {
		request, err := http.NewRequestWithContext(ctx, method, address, nil)
		if err != nil {
			return 0, nil
		}
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Accept", "application/json")
		if method == http.MethodPost {
			request.Header.Set("Content-Type", "application/json")
		}
		if anthropic {
			request.Header.Set("x-api-key", key)
			request.Header.Set("anthropic-version", "2023-06-01")
		}
		response, err := client.Do(request)
		if err != nil {
			return 0, nil
		}
		defer response.Body.Close()
		reached = true
		if response.StatusCode == 401 || response.StatusCode == 403 {
			rejected = true
		}
		var body json.RawMessage
		_ = json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&body)
		return response.StatusCode, body
	}
	supported := func(address string, anthropic bool) bool {
		status, body := requestJSON(http.MethodPost, address, anthropic)
		return len(body) > 0 && (status/100 == 2 || status == 400 || status == 422 || status == 429)
	}
	models := func(address string, anthropic bool) []modelSpec {
		status, body := requestJSON(http.MethodGet, address, anthropic)
		var values catalog
		if status != 200 || json.Unmarshal(body, &values) != nil {
			return []modelSpec{}
		}
		return values.Data
	}
	var offers []modelOffer
	var common []modelSpec
	for _, candidate := range bases {
		responses := supported(candidate+"/responses", false)
		chat := supported(candidate+"/chat/completions", false)
		if !responses && !chat {
			continue
		}
		common = models(candidate+"/models", false)
		if responses {
			offers = append(offers, modelOffer{Format: "openai_responses", BaseURL: candidate, Models: common})
		}
		if chat {
			offers = append(offers, modelOffer{Format: "openai_chat", BaseURL: candidate, Models: common})
		}
		break
	}
	if supported(root+"/v1/messages", true) {
		items := models(root+"/v1/models", true)
		if len(items) == 0 {
			items = common
		}
		offers = append(offers, modelOffer{Format: "anthropic", BaseURL: root, Models: items})
	}
	if len(offers) > 0 {
		return offers, nil
	}
	if rejected {
		return nil, problem(422, "gateway_key_rejected", "the model service refused the key")
	}
	if !reached {
		return nil, problem(422, "gateway_unreachable", "the model service could not be reached")
	}
	return nil, problem(422, "gateway_protocols_unknown", "the model service returned no recognized catalog")
}

func missingModelChannel(err error) bool { return errors.Is(err, gorm.ErrRecordNotFound) }
