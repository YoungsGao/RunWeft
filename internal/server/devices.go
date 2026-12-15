package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	defaultDeviceName = "Codex Connector"
	settingsMethod    = "connector.deviceSettings.apply"
)

type device struct {
	ID                    string
	UserID                string
	InstallationID        *string
	Name                  string
	Kind                  string
	DeviceOS              *string
	TokenHash             string
	DeletedAt             *time.Time
	LastSeenAt            *time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
	Preferences           []byte
	ConfirmQuitOnShutdown bool
}

type deviceView struct {
	ID         string  `json:"id"`
	UserID     string  `json:"userId"`
	Name       string  `json:"name"`
	Kind       string  `json:"connectorKind"`
	DeviceOS   *string `json:"deviceOs"`
	Status     string  `json:"status"`
	LastSeenAt *string `json:"lastSeenAt"`
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
}

func newDevice(userID, id, name, kind string, installation *string) (device, string) {
	token := randomToken("cxt_", 32)
	now := clock()
	return device{ID: id, UserID: userID, Name: name, Kind: kind, InstallationID: installation,
		CreatedAt: now, UpdatedAt: now, TokenHash: digest(token), Preferences: []byte("{}")}, token
}

func (s *Server) present(d device) deviceView {
	status := "offline"
	if s.hub.Online(d.ID) {
		status = "online"
	}
	return deviceView{d.ID, d.UserID, d.Name, d.Kind, d.DeviceOS, status, optionalISO(d.LastSeenAt), iso(d.CreatedAt), iso(d.UpdatedAt)}
}

func activeDevice(db *gorm.DB, id string) *gorm.DB {
	return db.Where("id = ? AND deleted_at IS NULL", id)
}

func ownedDevice(db *gorm.DB, id, owner string) *gorm.DB {
	return activeDevice(db, id).Where("user_id = ?", owner)
}

func (s *Server) getOwned(c *gin.Context) (device, bool) {
	var d device
	err := ownedDevice(s.db.WithContext(c.Request.Context()), c.Param("id"), caller(c).ID).Take(&d).Error
	return d, s.deviceResult(c, err)
}

func (s *Server) deviceResult(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, "connector not found")
	case err != nil:
		s.databaseError(c, err)
	default:
		return true
	}
	return false
}

func validateDeviceName(c *gin.Context, value string) bool {
	if utf8.RuneCountInString(value) <= 255 {
		return true
	}
	fail(c, 422, "connector name must not exceed 255 characters")
	return false
}

func (s *Server) listDevices(c *gin.Context) {
	var devices []device
	err := s.db.WithContext(c.Request.Context()).Where("user_id = ? AND deleted_at IS NULL", caller(c).ID).
		Omit("token_hash", "preferences", "confirm_quit_on_shutdown").
		Order("created_at ASC, id ASC").Find(&devices).Error
	if !s.deviceResult(c, err) {
		return
	}
	items := make([]deviceView, 0, len(devices))
	for _, d := range devices {
		items = append(items, s.present(d))
	}
	c.JSON(200, gin.H{"connectors": items, "serverTime": nowISO()})
}

func (s *Server) registerDevice(c *gin.Context) {
	noCache(c)
	var input struct {
		Name         string  `json:"name"`
		Kind         string  `json:"connectorKind"`
		Installation *string `json:"installationId"`
	}
	input.Name, input.Kind = defaultDeviceName, "cli"
	if !jsonBody(c, &input) || !validateDeviceName(c, input.Name) {
		return
	}
	if input.Kind != "desktop" && input.Kind != "cli" {
		fail(c, 422, "connectorKind must be desktop or cli")
		return
	}
	owner := caller(c).ID
	id := randomToken("conn_", 12)
	if input.Installation != nil {
		value, err := uuid.Parse(*input.Installation)
		if err != nil {
			fail(c, 422, "installationId must be a UUID")
			return
		}
		canonical := value.String()
		input.Installation = &canonical
		id = "conn_" + digest(owner + ":" + canonical)[:24]
	}
	d, token := newDevice(owner, id, input.Name, input.Kind, input.Installation)
	unlock := s.deviceLock(id)
	defer unlock()
	db := s.db.WithContext(c.Request.Context())
	err := db.Create(&d).Error
	if duplicate(err) && input.Installation != nil {
		// A retry after a lost response reuses the row and reissues its token.
		d, token, err = s.changeDeviceCredential(db, id, owner, false)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			fail(c, 409, "installation was deleted; use a new installationId")
			return
		}
	}
	if s.deviceResult(c, err) {
		s.streams.signal("dashboard:" + owner)
		c.JSON(200, gin.H{"connector": s.present(d), "connectorToken": token, "tokenPrefix": token[:12]})
	}
}

func (s *Server) getDevice(c *gin.Context) {
	if d, ok := s.getOwned(c); ok {
		c.JSON(200, gin.H{"connector": s.present(d), "serverTime": nowISO()})
	}
}

func (s *Server) patchDevice(c *gin.Context) {
	var input struct {
		Name *string `json:"name"`
	}
	if !jsonBody(c, &input) || (input.Name != nil && !validateDeviceName(c, *input.Name)) {
		return
	}
	if input.Name != nil {
		db := ownedDevice(s.db.WithContext(c.Request.Context()), c.Param("id"), caller(c).ID)
		if err := db.Model(&device{}).UpdateColumns(map[string]any{"name": *input.Name, "updated_at": clock()}).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		s.streams.signal("dashboard:" + caller(c).ID)
	}
	s.getDevice(c)
}

func (s *Server) changeDeviceCredential(db *gorm.DB, id, owner string, remove bool) (device, string, error) {
	token := randomToken("cxt_", 32)
	now := clock()
	columns := map[string]any{"token_hash": digest(token), "updated_at": now}
	reason := "connector token revoked"
	if remove {
		columns["deleted_at"] = now
		reason = "connector deleted"
	}
	var d device
	err := db.Transaction(func(tx *gorm.DB) error {
		result := ownedDevice(tx, id, owner).Model(&device{}).UpdateColumns(columns)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if remove {
			return nil
		}
		return ownedDevice(tx, id, owner).Take(&d).Error
	})
	if err == nil {
		s.hub.Disconnect(id, reason)
	}
	return d, token, err
}

func (s *Server) rotateDevice(c *gin.Context) {
	noCache(c)
	id := c.Param("id")
	unlock := s.deviceLock(id)
	defer unlock()
	d, token, err := s.changeDeviceCredential(s.db.WithContext(c.Request.Context()), id, caller(c).ID, false)
	if s.deviceResult(c, err) {
		s.streams.signal("dashboard:" + caller(c).ID)
		c.JSON(200, gin.H{"connector": s.present(d), "connectorToken": token, "tokenPrefix": token[:12], "serverTime": nowISO()})
	}
}

func (s *Server) deleteDevice(c *gin.Context) {
	id := c.Param("id")
	unlock := s.deviceLock(id)
	defer unlock()
	_, _, err := s.changeDeviceCredential(s.db.WithContext(c.Request.Context()), id, caller(c).ID, true)
	if s.deviceResult(c, err) {
		s.streams.signal("dashboard:" + caller(c).ID)
		c.Status(204)
	}
}

func (s *Server) devicePreferences(c *gin.Context) {
	if d, ok := s.getOwned(c); ok {
		c.JSON(200, gin.H{"connectorId": d.ID, "preferences": json.RawMessage(d.Preferences), "serverTime": nowISO()})
	}
}

type settings struct {
	ConfirmQuitOnShutdown bool `json:"confirmQuitOnShutdown"`
}

func settingsEnvelope(d device, delivered *bool) gin.H {
	return gin.H{"connectorId": d.ID, "settings": settings{d.ConfirmQuitOnShutdown}, "delivered": delivered, "serverTime": nowISO()}
}

func (s *Server) getDeviceSettings(c *gin.Context) {
	if d, ok := s.getOwned(c); ok {
		c.JSON(200, settingsEnvelope(d, nil))
	}
}

func (s *Server) patchDeviceSettings(c *gin.Context) {
	var patch map[string]json.RawMessage
	if !jsonBody(c, &patch) {
		return
	}
	var newValue *bool
	for key, raw := range patch {
		if key != "confirmQuitOnShutdown" {
			fail(c, 422, []gin.H{{"type": "extra_forbidden", "loc": []string{"body", key},
				"msg": "Extra inputs are not permitted", "input": raw}})
			return
		}
		if json.Unmarshal(raw, &newValue) != nil {
			fail(c, 422, "confirmQuitOnShutdown must be a boolean")
			return
		}
	}
	// The same gate covers initial delivery and changes, preserving write order.
	unlock := keyLock(&s.settingsLocks, c.Param("id"))
	defer unlock()
	if newValue != nil {
		query := ownedDevice(s.db.WithContext(c.Request.Context()), c.Param("id"), caller(c).ID)
		if err := query.Model(&device{}).UpdateColumns(map[string]any{
			"confirm_quit_on_shutdown": *newValue, "updated_at": clock()}).Error; err != nil {
			s.databaseError(c, err)
			return
		}
	}
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	result, err := s.callOwnedDevice(c.Request.Context(), d.ID, caller(c).ID, settingsMethod,
		gin.H{"settings": settings{d.ConfirmQuitOnShutdown}}, 5*time.Second)
	delivered := settingsApplied(result, err)
	c.JSON(200, settingsEnvelope(d, &delivered))
}

func settingsApplied(result json.RawMessage, err error) bool {
	var reply struct {
		Applied bool `json:"applied"`
	}
	return err == nil && json.Unmarshal(result, &reply) == nil && reply.Applied
}

func (s *Server) callOwnedDevice(ctx context.Context, id, owner, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	// Only server-side handlers select the RPC method and construct params.
	// The owner's check applies even when a handler already loaded the device.
	var d device
	if err := ownedDevice(s.db.WithContext(ctx), id, owner).Select("id").Take(&d).Error; err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.hub.Call(ctx, id, method, params)
}

func (s *Server) pushInitialSettings(ctx context.Context, id string, peer *devicechannel.Peer) {
	unlock := keyLock(&s.settingsLocks, id)
	defer unlock()
	if ctx.Err() != nil || !s.hub.Current(id, peer) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var d device
	if err := activeDevice(s.db.WithContext(ctx), id).Select("confirm_quit_on_shutdown").Take(&d).Error; err != nil {
		return
	}
	_, _ = peer.Call(ctx, settingsMethod, gin.H{"settings": settings{d.ConfirmQuitOnShutdown}})
}

func (s *Server) removedCapabilities(c *gin.Context) {
	if d, ok := s.getOwned(c); ok {
		fail(c, 410, gin.H{"code": "connector_protocol_capabilities_route_removed",
			"message": "Connector protocol capability reads were removed from the v2 target API.",
			"use":     "/connectors/" + d.ID + "/runtimes/{runtimeId}/capabilities"})
	}
}

func deviceOS(value string) *string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "linux", "macos", "windows":
		return &value
	default:
		return nil
	}
}

// Local diagnostics use the enrolled connector, never the owner's password.
// Return only its own runtime status, without user data or workflow details.
func (s *Server) connectorHealth(c *gin.Context) {
	noCache(c)
	ctx := c.Request.Context()
	d, err := s.authenticateConnector(ctx, parseConnectorToken(c))
	if errors.Is(err, errAccess) {
		fail(c, 401, "connector authentication failed")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	db := s.db.WithContext(ctx)
	var rows []runtimeInstance
	err = db.Select("runtime_type, status").
		Where("connector_id = ? AND active = TRUE", d.ID).Order("runtime_id").Find(&rows).Error
	if !s.resourceResult(c, err, "runtimes") {
		return
	}
	ready, codex := 0, ""
	for _, row := range rows {
		if row.Status == "running" {
			ready++
		}
		if row.RuntimeType == "codex" && (codex == "" || row.Status == "running") {
			codex = row.Status
		}
	}
	c.JSON(200, gin.H{"connectorOnline": s.hub.Online(d.ID), "enabledRuntimes": len(rows),
		"readyRuntimes": ready, "codex": codex})
}
