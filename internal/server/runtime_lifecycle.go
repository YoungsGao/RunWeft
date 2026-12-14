package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Server) createRuntime(c *gin.Context) {
	var input struct {
		RuntimeType string          `json:"runtimeType"`
		Name        string          `json:"name"`
		Config      json.RawMessage `json:"config"`
		Active      bool            `json:"active"`
	}
	if !jsonBody(c, &input) {
		return
	}
	name, nameOK := runtimeName(input.Name)
	config, configErr := decodeObject(input.Config)
	if !validRuntimeType(input.RuntimeType) || !nameOK || configErr != nil || len(input.Config) > 256<<10 {
		fail(c, 422, "runtimeType, name and an object config are required")
		return
	}
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	unlock := keyLock(&s.runtimeLocks, d.ID)
	defer unlock()
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	var t runtimeTypeRecord
	err := db.Where("connector_id = ? AND runtime_type = ?", d.ID, input.RuntimeType).Take(&t).Error
	if !s.resourceResult(c, err, "runtime type") {
		return
	}
	if !t.Present {
		fail(c, 409, "runtime type is not currently present on the connector")
		return
	}
	descriptor, _ := decodeObject(t.Descriptor)
	if objectValue(descriptor["configSchema"]) == nil {
		fail(c, 409, "runtime config schema is unavailable")
		return
	}
	peer := s.hub.OnlinePeer(d.ID)
	now := clock()
	row := runtimeInstance{ConnectorID: d.ID, RuntimeID: randomToken("rti_", 12), RuntimeType: input.RuntimeType, Name: name,
		ConfigRevision: 1, Active: input.Active, Status: "stopped", CreatedAt: now, UpdatedAt: now}
	if !s.validateRuntimeConfig(c, row, peer, config) {
		return
	}
	row.SealedConfig, err = s.sealRuntimeConfig(row, config)
	if !s.resourceResult(c, err, "runtime") {
		return
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var d2 device
		if err := ownedDevice(tx, d.ID, d.UserID).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d2).Error; err != nil {
			return err
		}
		limit := valueNumber(descriptor["maxInstances"])
		if descriptor["instancePolicy"] == "single" {
			limit = 1
		}
		if limit > 0 {
			var count int64
			if err := tx.Model(&runtimeInstance{}).Where("connector_id = ? AND runtime_type = ?", d.ID, row.RuntimeType).Count(&count).Error; err != nil {
				return err
			}
			if count >= limit {
				return errRuntimeLimit
			}
		}
		return tx.Create(&row).Error
	})
	if errors.Is(err, errRuntimeLimit) {
		fail(c, 409, err.Error())
		return
	}
	if !s.resourceResult(c, err, "runtime") {
		return
	}
	s.streams.signal("dashboard:" + d.UserID)
	if row.Active && !s.finishRuntimeRequest(c, d, &row, peer, config, true) {
		return
	}
	c.JSON(201, s.runtimeView(row, t))
}

func (s *Server) renameRuntime(c *gin.Context) {
	var input struct {
		Name string `json:"name"`
	}
	if !jsonBody(c, &input) {
		return
	}
	name, ok := runtimeName(input.Name)
	if !ok {
		fail(c, 422, "invalid runtime name")
		return
	}
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	unlock := keyLock(&s.runtimeLocks, d.ID)
	defer unlock()
	row, t, ok := s.loadRuntime(c, d)
	if !ok {
		return
	}
	db := s.db.WithContext(c.Request.Context())
	if !s.resourceResult(c, db.Model(&row).UpdateColumns(map[string]any{"name": name, "updated_at": clock()}).Error, "runtime") {
		return
	}
	s.streams.signal("dashboard:" + d.UserID)
	c.JSON(200, s.runtimeView(row, t))
}

func (s *Server) putRuntimeConfig(c *gin.Context) {
	var input struct {
		Config json.RawMessage `json:"config"`
	}
	input.Config = json.RawMessage("{}")
	if !jsonBody(c, &input) {
		return
	}
	config, err := decodeObject(input.Config)
	if err != nil || len(input.Config) > 256<<10 {
		fail(c, 422, "an object config is required")
		return
	}
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	unlock := keyLock(&s.runtimeLocks, d.ID)
	defer unlock()
	row, t, ok := s.loadRuntime(c, d)
	if !ok {
		return
	}
	prior, err := s.runtimeConfig(row)
	if !s.resourceResult(c, err, "runtime") {
		return
	}
	descriptor, _ := decodeObject(t.Descriptor)
	schema := objectValue(objectValue(descriptor["configSchema"])["schema"])
	if schema == nil {
		fail(c, 409, "runtime config schema is unavailable")
		return
	}
	if err := mergeRuntimeSecrets(config, prior, schema); err != nil {
		fail(c, 422, gin.H{"code": "secret_required", "message": err.Error()})
		return
	}
	if row.ConfigRevision >= maxSequence {
		fail(c, 409, "runtime configuration revision limit reached")
		return
	}
	next := row
	next.ConfigRevision++
	peer := s.hub.OnlinePeer(d.ID)
	if !s.validateRuntimeConfig(c, next, peer, config) {
		return
	}
	sealed, err := s.sealRuntimeConfig(row, config)
	if !s.resourceResult(c, err, "runtime") {
		return
	}
	update := map[string]any{"sealed_config": sealed, "config_revision": next.ConfigRevision,
		"status": "stopped", "status_error": nil, "phase": nil, "updated_at": clock()}
	if row.Active {
		update["status"] = "starting"
	}
	db := s.db.WithContext(c.Request.Context())
	if err := s.editRuntimeConfig(db, &row, update); err != nil {
		s.operationError(c, err, "runtime")
		return
	}
	s.streams.signal("dashboard:" + d.UserID)
	if row.Active && !s.finishRuntimeRequest(c, d, &row, peer, config, true) {
		return
	}
	c.JSON(200, s.runtimeView(row, t))
}

func (s *Server) setRuntimeActive(c *gin.Context) {
	var input struct {
		Active *bool `json:"active"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.Active == nil {
		missing(c, "body", "active")
		return
	}
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	unlock := keyLock(&s.runtimeLocks, d.ID)
	defer unlock()
	row, t, ok := s.loadRuntime(c, d)
	if !ok {
		return
	}
	var config map[string]any
	peer := s.hub.OnlinePeer(d.ID)
	if *input.Active {
		if len(row.SealedConfig) == 0 {
			fail(c, 409, "runtime must be configured before activation")
			return
		}
		if peer == nil {
			rpcFailure(c, devicechannel.ErrOffline, "start")
			return
		}
		var err error
		config, err = s.runtimeConfig(row)
		if !s.resourceResult(c, err, "runtime") {
			return
		}
		if row.Active && (row.Status == "running" || row.Status == "starting") {
			c.JSON(200, s.runtimeView(row, t))
			return
		}
	} else if !row.Active && row.Status == "stopped" {
		c.JSON(200, s.runtimeView(row, t))
		return
	}
	db := s.db.WithContext(c.Request.Context())
	if err := s.editRuntimeConfig(db, &row, map[string]any{"active": *input.Active}); err != nil {
		s.operationError(c, err, "runtime")
		return
	}
	if !s.finishRuntimeRequest(c, d, &row, peer, config, *input.Active) {
		return
	}
	c.JSON(200, s.runtimeView(row, t))
}

func (s *Server) removeRuntimeConfig(c *gin.Context) {
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	unlock := keyLock(&s.runtimeLocks, d.ID)
	defer unlock()
	row, t, ok := s.loadRuntime(c, d)
	if !ok {
		return
	}
	db := s.db.WithContext(c.Request.Context())
	if row.Active || row.Status != "stopped" {
		if err := s.editRuntimeConfig(db, &row, map[string]any{"active": false}); err != nil {
			s.operationError(c, err, "runtime")
			return
		}
		if !s.finishRuntimeRequest(c, d, &row, s.hub.OnlinePeer(d.ID), nil, false) {
			return
		}
	}
	if err := s.editRuntimeConfig(db, &row, map[string]any{"sealed_config": nil, "status": "stopped", "config_revision": row.ConfigRevision + 1,
		"status_error": nil, "phase": nil, "updated_at": clock()}); err != nil {
		s.operationError(c, err, "runtime")
		return
	}
	s.streams.signal("dashboard:" + d.UserID)
	c.JSON(200, s.runtimeView(row, t))
}

func (s *Server) editRuntimeConfig(db *gorm.DB, row *runtimeInstance, updates map[string]any) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var current runtimeInstance
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current, "connector_id = ? AND runtime_id = ?", row.ConnectorID, row.RuntimeID).Error; err != nil {
			return err
		}
		if current.ConfigRevision != row.ConfigRevision || current.Active != row.Active {
			return problem(409, "runtime_revision_conflict", "runtime changed. Reload it and try again")
		}
		if err := s.runtimeSwitchOpen(tx, row.ConnectorID, row.RuntimeID); err != nil {
			return err
		}
		return tx.Model(row).UpdateColumns(updates).Error
	})
}

func validRuntimeStatus(status string) bool {
	switch status {
	case "stopped", "discovering", "available", "unavailable", "validating", "starting", "running", "stopping", "error", "unknown":
		return true
	default:
		return false
	}
}

func publicRuntimePhase(result map[string]any) any {
	if phase := objectValue(result["phase"]); phase != nil {
		raw, _ := json.Marshal(gin.H{"code": jsonText(phase["code"]), "retryable": phase["retryable"]})
		return raw
	}
	return nil
}

func (s *Server) changeRuntimeStatus(ctx context.Context, d device, row *runtimeInstance, peer *devicechannel.Peer, config map[string]any, active bool) error {
	db := s.db.WithContext(ctx)
	status, method := "stopping", "runtime.stop"
	params := runtimeParams(*row)
	if active {
		status, method, params = "starting", "runtime.start", runtimeConfigParams(*row, config)
	}
	if err := db.Model(row).UpdateColumns(map[string]any{"status": status, "phase": nil, "status_error": nil, "updated_at": clock()}).Error; err != nil {
		return err
	}
	s.clearRuntimeLive(d.ID, row.RuntimeID)
	s.streams.signal("dashboard:" + d.UserID)
	var result map[string]any
	var rpcErr error
	if peer != nil || active {
		result, rpcErr = s.runtimeRPC(ctx, *row, peer, method, params)
	}
	next := jsonText(result["status"])
	if !active && rpcErr == nil {
		next = "stopped"
	}
	var report any
	if rpcErr != nil || !validRuntimeStatus(next) {
		if rpcErr == nil {
			rpcErr = errRuntimeReply
		}
		next = "error"
		if errors.Is(rpcErr, devicechannel.ErrOffline) || errors.Is(rpcErr, errRuntimeReplaced) || errors.Is(rpcErr, context.DeadlineExceeded) {
			next = "unknown"
		}
		report = []byte(`{"code":"runtime_lifecycle_failed","message":"runtime did not confirm the requested state"}`)
	} else if next == "error" {
		report = []byte(`{"code":"runtime_lifecycle_failed","message":"runtime reported an error"}`)
	}
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	unlock := s.deviceLock(d.ID)
	defer unlock()
	if peer != nil && !s.hub.Current(d.ID, peer) {
		return errRuntimeReplaced
	}
	persist := s.db.WithContext(save)
	if err := persist.Model(row).Where("status = ?", status).UpdateColumns(map[string]any{"status": next,
		"phase": publicRuntimePhase(result), "status_error": report, "updated_at": clock()}).Error; err != nil {
		return err
	}
	if err := persist.Where("connector_id = ? AND runtime_id = ?", row.ConnectorID, row.RuntimeID).Take(row).Error; err != nil {
		return err
	}
	s.streams.signal("dashboard:" + d.UserID)
	return rpcErr
}

func (s *Server) finishRuntimeRequest(c *gin.Context, d device, row *runtimeInstance, peer *devicechannel.Peer, config map[string]any, active bool) bool {
	err := s.changeRuntimeStatus(c.Request.Context(), d, row, peer, config, active)
	if err == nil {
		return true
	}
	var remote *devicechannel.RPCError
	if errors.As(err, &remote) {
		fail(c, 502, gin.H{"code": "runtime_lifecycle_failed", "message": "connector did not accept the runtime transition"})
	} else {
		rpcFailure(c, err, "lifecycle")
	}
	return false
}

func (s *Server) runtimeCatalog(method, field string) gin.HandlerFunc {
	return func(c *gin.Context) {
		d, ok := s.getOwned(c)
		if !ok {
			return
		}
		row, _, ok := s.loadRuntime(c, d)
		if !ok {
			return
		}
		peer := s.hub.OnlinePeer(d.ID)
		if peer == nil {
			rpcFailure(c, devicechannel.ErrOffline, field)
			return
		}
		if !row.Active || row.Status != "running" {
			code := "runtime_not_started"
			if row.Status == "starting" {
				code = "runtime_starting"
			}
			fail(c, 409, gin.H{"code": code, "message": "runtime is not ready", "retryable": row.Status == "starting"})
			return
		}
		if field == "catalog" && row.RuntimeType == "codex" {
			kind := "model"
			if method == "runtime.permissionCatalog" {
				kind = "permission"
			}
			s.live.mu.Lock()
			cached := s.live.shared(session{ConnectorID: d.ID, RuntimeID: row.RuntimeID, RuntimeType: row.RuntimeType}, peer, kind)
			s.live.mu.Unlock()
			if cached != nil {
				c.JSON(200, gin.H{field: cached, "serverTime": nowISO()})
				return
			}
		}
		params := runtimeParams(row)
		if field == "commands" {
			params["limit"] = 100
		} else if field == "catalog" {
			params["limit"] = 200
		}
		result, err := s.runtimeRPC(c.Request.Context(), row, peer, method, params)
		if err != nil {
			rpcFailure(c, err, field)
			return
		}
		value := result[field]
		if field == "capabilitySet" {
			value = normalizeCapabilitySet(value)
		}
		if !validCatalogField(field, value) {
			rpcFailure(c, errRuntimeReply, field)
			return
		}
		body := gin.H{field: value, "serverTime": nowISO()}
		if field == "capabilitySet" {
			body["connectorId"] = d.ID
		}
		c.JSON(200, body)
	}
}

func (s *Server) ingestRuntimeStatus(ctx context.Context, connector string, item notification) *rejection {
	data, err := decodeObject(item.Params)
	runtime, instance := identityValues(jsonText(data["runtime"]), jsonText(data["runtimeType"]), jsonText(data["runtimeId"]))
	status := jsonText(data["status"])
	if err != nil || !validRuntimeIdentity(runtime, instance) || !validRuntimeStatus(status) {
		return rejected(item.Method, "invalid_runtime_status", "invalid runtime identity or status")
	}
	db := s.db.WithContext(ctx)
	query := db.Model(&runtimeInstance{}).Where("connector_id = ? AND runtime_type = ? AND runtime_id = ?", connector, runtime, instance)
	if status == "running" || status == "starting" {
		query = query.Where("active = TRUE AND sealed_config IS NOT NULL")
	}
	var report any
	if status == "error" {
		report = []byte(`{"code":"runtime_lifecycle_failed","message":"runtime reported an error"}`)
	}
	result := query.UpdateColumns(map[string]any{"status": status, "status_error": report, "phase": publicRuntimePhase(data), "updated_at": clock()})
	if result.Error != nil {
		return sessionIngestError(item.Method, result.Error)
	}
	if result.RowsAffected > 0 {
		switch status {
		case "stopped", "stopping", "error", "unavailable":
			s.clearRuntimeLive(connector, instance)
		}
		s.signalDeviceDashboard(ctx, connector)
	}
	return nil
}

func (s *Server) reconcileRuntimes(ctx context.Context, connector string, peer *devicechannel.Peer) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	unlock := keyLock(&s.runtimeLocks, connector)
	defer unlock()
	var d device
	db := s.db.WithContext(ctx)
	if !s.hub.Current(connector, peer) || activeDevice(db, connector).Select("id", "user_id").Take(&d).Error != nil {
		return
	}
	if err := s.requestDiscovery(ctx, d, peer); err != nil {
		return
	}
	types, err := runtimeIndex(db, connector)
	if err != nil {
		return
	}
	var rows []runtimeInstance
	err = db.Where("connector_id = ? AND active = TRUE AND sealed_config IS NOT NULL", connector).Order("runtime_id").Find(&rows).Error
	if err != nil {
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil || !s.hub.Current(connector, peer) {
			return
		}
		if !types[row.RuntimeType].Present || row.Status == "running" {
			continue
		}
		if err := s.runtimeSwitchOpen(db, row.ConnectorID, row.RuntimeID); err != nil {
			continue
		}
		config, err := s.runtimeConfig(row)
		if err == nil {
			_ = s.changeRuntimeStatus(ctx, d, &row, peer, config, true)
		}
	}
}
