package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/runtimes"
	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type agentPlatformRuntimeConfig struct {
	ConnectorID string `gorm:"primaryKey"`
	ConfigYAML  string `gorm:"column:config_yaml"`
	UpdatedAt   time.Time
}

func (agentPlatformRuntimeConfig) TableName() string { return "agent_platform_runtimes" }

func (s *Server) registerAPRoutes(group *gin.RouterGroup) {
	ap := group.Group("/:id/agent-platform")
	ap.POST("/config/import", s.importAPConfig)
	ap.GET("/config/export", s.exportAPConfig)
	ap.GET("/health", s.agentPlatformHealth)
}

func (s *Server) importAPConfig(c *gin.Context) {
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
	config, err := runtimes.DecodeAPConfig(c.Request.Body)
	if err != nil {
		fail(c, 422, err.Error())
		return
	}
	body, err := yaml.Marshal(config)
	if err != nil {
		fail(c, 500, "could not serialize Agent Platform configuration")
		return
	}
	unlock := keyLock(&s.runtimeLocks, d.ID)
	defer unlock()
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	err = db.Transaction(func(tx *gorm.DB) error {
		var locked device
		if err := ownedDevice(tx, d.ID, d.UserID).Select("id").
			Clauses(clause.Locking{Strength: "UPDATE"}).Take(&locked).Error; err != nil {
			return err
		}
		var previous agentPlatformRuntimeConfig
		err := tx.Take(&previous, "connector_id = ?", d.ID).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		included := make(map[string]bool, len(config.AgentPlatform.Instances))
		for _, instance := range config.AgentPlatform.Instances {
			included[instance.Type] = true
			if err := s.configureAPRuntime(tx, d.ID, config.AgentPlatform, instance); err != nil {
				return err
			}
		}
		if previous.ConfigYAML != "" {
			old, err := runtimes.DecodeAPConfig(strings.NewReader(previous.ConfigYAML))
			if err != nil {
				return err
			}
			for _, instance := range old.AgentPlatform.Instances {
				if included[instance.Type] {
					continue
				}
				instance.Enabled = false
				if err := s.configureAPRuntime(tx, d.ID, old.AgentPlatform, instance); err != nil {
					return err
				}
			}
		}
		return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"config_yaml", "updated_at"})}).
			Create(&agentPlatformRuntimeConfig{d.ID, string(body), clock()}).Error
	})
	if err != nil {
		s.operationError(c, err, "Agent Platform runtime configuration")
		return
	}
	s.streams.signal("dashboard:" + d.UserID)
	peer := s.hub.OnlinePeer(d.ID)
	if peer != nil {
		// The desired configuration is already committed. Repeating the import
		// or reconnecting can finish provisioning after a failed RPC.
		s.applyAPConfig(ctx, d)
	}
	rows, err := loadAPInstances(db, d.ID)
	if !s.resourceResult(c, err, "Agent Platform runtimes") {
		return
	}
	c.JSON(200, gin.H{"status": "saved", "connectorOnline": peer != nil, "runtimeInstances": apRuntimeViews(rows)})
}

func (s *Server) configureAPRuntime(tx *gorm.DB, connector string, settings runtimes.APSettings, instance runtimes.APInstance) error {
	var rows []runtimeInstance
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("connector_id = ? AND runtime_type = ?", connector, instance.Type).
		Limit(2).Find(&rows).Error; err != nil {
		return err
	}
	if len(rows) > 1 {
		return problem(409, "ambiguous_runtime", "more than one runtime exists for "+instance.Type)
	}
	values := settings.ConnectorConfig(instance)
	now := clock()
	if len(rows) == 0 {
		name, _ := runtimes.APDisplayName(instance.Type)
		row := runtimeInstance{
			ConnectorID: connector, RuntimeID: randomToken("rti_", 12), RuntimeType: instance.Type,
			Name: name, ConfigRevision: 1, Active: instance.Enabled, Status: "stopped",
			CreatedAt: now, UpdatedAt: now,
		}
		var err error
		row.SealedConfig, err = s.sealRuntimeConfig(row, values)
		if err != nil {
			return err
		}
		return tx.Create(&row).Error
	}
	row := rows[0]
	prior, err := s.runtimeConfig(row)
	if err != nil {
		return err
	}
	before, err := json.Marshal(prior)
	if err != nil {
		return err
	}
	next, err := json.Marshal(values)
	if err != nil {
		return err
	}
	changed := !bytes.Equal(before, next)
	if row.Active == instance.Enabled && !changed {
		return nil
	}
	if err := s.runtimeSwitchOpen(tx, connector, row.RuntimeID); err != nil {
		return err
	}
	fields := map[string]any{
		"active": instance.Enabled, "status": "unknown", "status_error": nil,
		"phase": nil, "updated_at": now,
	}
	if changed {
		if row.ConfigRevision >= maxSequence {
			return errSequence
		}
		sealed, err := s.sealRuntimeConfig(row, values)
		if err != nil {
			return err
		}
		fields["sealed_config"], fields["config_revision"] = sealed, row.ConfigRevision+1
	}
	return tx.Model(&row).UpdateColumns(fields).Error
}

func loadAPInstances(db *gorm.DB, connector string) ([]runtimeInstance, error) {
	var rows []runtimeInstance
	err := db.Where("connector_id = ? AND runtime_type IN ?", connector, []string{
		runtimes.APResearcher, runtimes.APArchitect, runtimes.APDeveloper, runtimes.APReviewer, runtimes.APAcceptor,
	}).Order("runtime_type, runtime_id").Find(&rows).Error
	return rows, err
}

func apRuntimeViews(rows []runtimeInstance) []gin.H {
	out := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		out = append(out, gin.H{
			"type": row.RuntimeType, "runtimeId": row.RuntimeID, "enabled": row.Active,
			"status": row.Status, "configRevision": row.ConfigRevision, "error": rawNullable(row.StatusError),
		})
	}
	return out
}

func (s *Server) applyAPConfig(ctx context.Context, d device) {
	peer := s.hub.OnlinePeer(d.ID)
	if peer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	db := s.db.WithContext(ctx)
	rows, err := loadAPInstances(db, d.ID)
	if err != nil {
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil || !s.hub.Current(d.ID, peer) {
			return
		}
		if row.Active && row.Status == "running" || !row.Active && row.Status == "stopped" {
			continue
		}
		if err := s.runtimeSwitchOpen(db, d.ID, row.RuntimeID); err != nil {
			continue
		}
		config, err := s.runtimeConfig(row)
		if err == nil {
			_ = s.changeRuntimeStatus(ctx, d, &row, peer, config, row.Active)
		}
	}
}

func (s *Server) exportAPConfig(c *gin.Context) {
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	var row agentPlatformRuntimeConfig
	err := s.db.WithContext(c.Request.Context()).Take(&row, "connector_id = ?", d.ID).Error
	if s.resourceResult(c, err, "Agent Platform configuration") {
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Disposition", `attachment; filename="agent-platform.yaml"`)
		c.Data(200, "application/yaml", []byte(row.ConfigYAML))
	}
}

func apReadiness(rows []runtimeInstance) (active, ready int) {
	for _, row := range rows {
		if row.Active {
			active++
			if row.Status == "running" {
				ready++
			}
		}
	}
	return active, ready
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
	rows, err := loadAPInstances(db, d.ID)
	if !s.resourceResult(c, err, "Agent Platform runtimes") {
		return
	}
	active, ready := apReadiness(rows)
	var codex runtimeInstance
	err = db.Select("status").Where("connector_id = ? AND runtime_type = ? AND active = TRUE", d.ID, "codex").
		Order("status = 'running' DESC, runtime_id").Limit(1).Find(&codex).Error
	if !s.resourceResult(c, err, "Codex runtime") {
		return
	}
	c.JSON(200, gin.H{"connectorOnline": s.hub.Online(d.ID), "enabledRuntimes": active,
		"readyRuntimes": ready, "codex": codex.Status})
}

func (s *Server) agentPlatformHealth(c *gin.Context) {
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	db := s.db.WithContext(c.Request.Context())
	rows, err := loadAPInstances(db, d.ID)
	if !s.resourceResult(c, err, "Agent Platform runtimes") {
		return
	}
	online := s.hub.Online(d.ID)
	active, ready := apReadiness(rows)
	code, status := 503, "not_ready"
	if online && active > 0 && active == ready {
		code, status = 200, "ready"
	}
	var stages []struct {
		Stage string
		Count int64
	}
	err = db.Model(&agentPlatformSessionState{}).
		Select("agent_platform_session_states.stage, COUNT(*) AS count").
		Joins("JOIN sessions ON sessions.id = agent_platform_session_states.session_id").
		Where("sessions.connector_id = ?", d.ID).Group("agent_platform_session_states.stage").
		Scan(&stages).Error
	if !s.resourceResult(c, err, "Agent Platform run counts") {
		return
	}
	counts := make(map[string]int64, len(stages))
	for _, stage := range stages {
		counts[stage.Stage] = stage.Count
	}
	c.JSON(code, gin.H{
		"status": status, "connectorOnline": online, "enabledRuntimes": active,
		"readyRuntimes": ready, "runtimeInstances": apRuntimeViews(rows), "runsByStage": counts,
	})
}
