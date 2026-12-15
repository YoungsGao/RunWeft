package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"golang.org/x/text/unicode/norm"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	runtimeTypePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*$`)
	runtimeIDPattern   = regexp.MustCompile(`^rti_[A-Za-z0-9_-]{1,124}$`)
	errRuntimeLimit    = errors.New("runtime type has reached its instance limit")
	errConfigSecret    = errors.New("enter the API key again for the new gateway address")
)

func validRuntimeType(typ string) bool {
	return len(typ) <= 64 && !strings.HasPrefix(typ, "rti_") && runtimeTypePattern.MatchString(typ) && !retiredRuntimeType(typ)
}

// Older connectors still advertise these workflows during a rolling upgrade.
// Keep their bindings for history, but never offer them for new work.
func retiredRuntimeType(typ string) bool {
	switch typ {
	case "ap-researcher", "ap-architect", "ap-developer", "ap-reviewer", "ap-acceptor":
		return true
	}
	return false
}

func validRuntimeIdentity(typ, id string) bool {
	return validRuntimeType(typ) && (typ == id || runtimeIDPattern.MatchString(id))
}

func runtimeName(value string) (string, bool) {
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", false
	}
	value = strings.Join(strings.Fields(norm.NFKC.String(value)), " ")
	return value, value != "" && utf8.RuneCountInString(value) <= 128
}

type runtimeTypeRecord struct {
	ConnectorID string `gorm:"primaryKey"`
	RuntimeType string `gorm:"primaryKey"`
	Descriptor  []byte
	Present     bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (runtimeTypeRecord) TableName() string { return "runtime_types" }

type runtimeInstance struct {
	ConnectorID    string `gorm:"primaryKey"`
	RuntimeID      string `gorm:"primaryKey"`
	RuntimeType    string
	Name           string
	SealedConfig   []byte
	ConfigRevision int64
	Active         bool
	Status         string
	StatusError    []byte
	Phase          []byte
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (s *Server) registerRuntimeRoutes(group *gin.RouterGroup) {
	group.GET("/:id/runtime-types", s.runtimeInventory(true, false))
	group.POST("/:id/runtime-types/discover", s.runtimeInventory(true, true))
	group.GET("/:id/runtimes", s.runtimeInventory(false, false))
	group.POST("/:id/runtimes/discover", s.runtimeInventory(false, true))
	group.POST("/:id/runtimes", s.createRuntime)
	group.GET("/:id/runtimes/:runtime", s.getRuntime)
	group.PATCH("/:id/runtimes/:runtime", s.renameRuntime)
	group.PUT("/:id/runtimes/:runtime/config", s.putRuntimeConfig)
	group.DELETE("/:id/runtimes/:runtime/config", s.removeRuntimeConfig)
	group.PUT("/:id/runtimes/:runtime/active", s.setRuntimeActive)
	group.GET("/:id/runtimes/:runtime/capabilities", s.runtimeCatalog("runtime.capabilities", "capabilitySet"))
	group.GET("/:id/runtimes/:runtime/catalogs/model", s.runtimeCatalog("runtime.modelCatalog", "catalog"))
	group.GET("/:id/runtimes/:runtime/catalogs/permission", s.runtimeCatalog("runtime.permissionCatalog", "catalog"))
	group.GET("/:id/runtimes/:runtime/commands", s.runtimeCatalog("runtime.commands", "commands"))
}

func runtimeIndex(db *gorm.DB, id string) (map[string]runtimeTypeRecord, error) {
	var rows []runtimeTypeRecord
	err := db.Where("connector_id = ?", id).Find(&rows).Error
	index := make(map[string]runtimeTypeRecord, len(rows))
	for _, row := range rows {
		index[row.RuntimeType] = row
	}
	return index, err
}

func (s *Server) runtimeTypeView(row runtimeTypeRecord) gin.H {
	d, _ := decodeObject(row.Descriptor)
	schema := objectValue(d["configSchema"])
	available := row.Present && s.hub.Online(row.ConnectorID) && d["available"] == true
	reason := d["reason"]
	if !row.Present {
		reason = "runtime_not_present"
	} else if !s.hub.Online(row.ConnectorID) {
		reason = "connector_offline"
	}
	return gin.H{"connectorId": row.ConnectorID, "runtimeType": row.RuntimeType, "implementationType": d["implementationType"],
		"displayName": d["displayName"], "description": d["description"], "present": row.Present, "available": available, "reason": reason,
		"recommended": d["recommended"] == true, "recommendationRank": d["recommendationRank"], "discovery": d,
		"configSchema": d["configSchema"], "schema": schema["schema"], "uiSchema": nonNilObject(schema["uiSchema"]),
		"defaults": nonNilObject(schema["defaults"]), "capabilities": nonNilObject(d["capabilities"]), "metadata": nonNilObject(d["metadata"]),
		"instancePolicy": d["instancePolicy"], "maxInstances": d["maxInstances"], "maturity": d["maturity"], "modelConnection": d["modelConnection"],
		"lastDiscoveredAt": iso(row.UpdatedAt), "createdAt": iso(row.CreatedAt), "updatedAt": iso(row.UpdatedAt)}
}

func configAAD(row runtimeInstance) []byte { return []byte(row.ConnectorID + ":" + row.RuntimeID) }

func (s *Server) sealRuntimeConfig(row runtimeInstance, config map[string]any) ([]byte, error) {
	box, err := s.secretBox("runtime-config-key")
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	return box.Seal(nil, nil, raw, configAAD(row)), nil
}

func (s *Server) runtimeConfig(row runtimeInstance) (map[string]any, error) {
	if len(row.SealedConfig) == 0 {
		return nil, nil
	}
	box, err := s.secretBox("runtime-config-key")
	if err != nil {
		return nil, err
	}
	raw, err := box.Open(nil, nil, row.SealedConfig, configAAD(row))
	if err != nil {
		return nil, err
	}
	return decodeObject(raw)
}

func secretField(name string, spec map[string]any) bool {
	lower := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(name))
	return spec["writeOnly"] == true || spec["format"] == "password" || lower == "apikey" ||
		strings.HasSuffix(lower, "token") || strings.HasSuffix(lower, "password") || strings.HasSuffix(lower, "secret")
}

func publicConfig(config, schema map[string]any, prefix string, fields map[string]any) map[string]any {
	if config == nil {
		return nil
	}
	result := make(map[string]any, len(config))
	properties := objectValue(schema["properties"])
	for key, value := range config {
		spec := objectValue(properties[key])
		if secretField(key, spec) {
			if value != nil && value != "" {
				fields[prefix+key] = gin.H{"set": true}
			}
			continue
		}
		result[key] = publicConfigValue(value, spec, prefix+key, fields)
	}
	return result
}

func publicConfigValue(value any, spec map[string]any, path string, fields map[string]any) any {
	switch v := value.(type) {
	case map[string]any:
		return publicConfig(v, spec, path+".", fields)
	case []any:
		result := make([]any, len(v))
		for i, entry := range v {
			result[i] = publicConfigValue(entry, objectValue(spec["items"]), path+"[]", fields)
		}
		return result
	default:
		return value
	}
}

func publicConfigSchema(value any, secret bool) (any, bool) {
	switch node := value.(type) {
	case map[string]any:
		if ref, present := node["$ref"]; present && !strings.HasPrefix(jsonText(ref), "#") {
			return nil, false
		}
		result := make(map[string]any, len(node))
		for key, child := range node {
			if secret && (key == "default" || key == "examples" || key == "const" || key == "enum") {
				continue
			}
			if props := objectValue(child); key == "properties" && props != nil {
				fields := make(map[string]any, len(props))
				for name, field := range props {
					clean, ok := publicConfigSchema(field, secretField(name, objectValue(field)))
					if !ok {
						return nil, false
					}
					fields[name] = clean
				}
				result[key] = fields
				continue
			}
			clean, ok := publicConfigSchema(child, false)
			if !ok {
				return nil, false
			}
			result[key] = clean
		}
		return result, true
	case []any:
		result := make([]any, len(node))
		for i, child := range node {
			clean, ok := publicConfigSchema(child, false)
			if !ok {
				return nil, false
			}
			result[i] = clean
		}
		return result, true
	default:
		return node, true
	}
}

func mergeRuntimeSecrets(next, prior, schema map[string]any) error {
	props := objectValue(schema["properties"])
	for key, priorValue := range prior {
		spec := objectValue(props[key])
		if secretField(key, spec) {
			value, found := next[key]
			if !found || value == "***" {
				next[key] = priorValue
			}
			continue
		}
		nested, old := objectValue(next[key]), objectValue(priorValue)
		if nested == nil || old == nil {
			continue
		}
		if old["apiKey"] != nil && jsonText(nested["baseUrl"]) != jsonText(old["baseUrl"]) &&
			(jsonText(nested["apiKey"]) == "" || nested["apiKey"] == "***") {
			return errConfigSecret
		}
		if err := mergeRuntimeSecrets(nested, old, spec); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) runtimeView(row runtimeInstance, t runtimeTypeRecord) gin.H {
	typeView := s.runtimeTypeView(t)
	status := row.Status
	if row.Active && !s.hub.Online(row.ConnectorID) {
		status = "unknown"
	}
	displayName := typeView["displayName"]
	if displayName == nil {
		displayName = row.RuntimeType
	}
	config, _ := s.runtimeConfig(row)
	fields := map[string]any{}
	return gin.H{"connectorId": row.ConnectorID, "runtimeId": row.RuntimeID, "runtimeType": row.RuntimeType, "name": row.Name,
		"displayName": row.Name, "typeDisplayName": displayName, "present": t.Present, "available": typeView["available"],
		"reason": typeView["reason"], "configured": len(row.SealedConfig) > 0, "active": row.Active, "status": status,
		"discovery": typeView["discovery"], "metadata": typeView["metadata"], "schema": typeView["schema"], "uiSchema": typeView["uiSchema"],
		"defaults": typeView["defaults"], "capabilities": typeView["capabilities"],
		"config": publicConfig(config, objectValue(typeView["schema"]), "", fields), "secretFields": fields,
		"maturity": typeView["maturity"], "modelConnection": typeView["modelConnection"], "modelConnectionReport": nil, "modelConnectionStatus": nil,
		"managedBy": nil, "error": rawNullable(row.StatusError), "phase": rawNullable(row.Phase),
		"lastDiscoveredAt": typeView["lastDiscoveredAt"], "createdAt": iso(row.CreatedAt), "updatedAt": iso(row.UpdatedAt)}
}

func rawNullable(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return json.RawMessage(raw)
}

func (s *Server) runtimeRows(db *gorm.DB, id string) ([]gin.H, error) {
	types, err := runtimeIndex(db, id)
	if err != nil {
		return nil, err
	}
	var rows []runtimeInstance
	if err := db.Where("connector_id = ?", id).Order("created_at, runtime_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	views := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		if retiredRuntimeType(row.RuntimeType) {
			continue
		}
		views = append(views, s.runtimeView(row, types[row.RuntimeType]))
	}
	return views, nil
}

func (s *Server) dashboardRuntimes(db *gorm.DB, owner string) ([]gin.H, error) {
	query := db.Where("connector_id IN (SELECT id FROM devices WHERE user_id = ? AND deleted_at IS NULL)", owner)
	var rows []runtimeInstance
	if err := query.Order("connector_id, created_at, runtime_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	var descriptors []runtimeTypeRecord
	if err := db.Where("connector_id IN (SELECT id FROM devices WHERE user_id = ? AND deleted_at IS NULL)", owner).Find(&descriptors).Error; err != nil {
		return nil, err
	}
	types := map[[2]string]runtimeTypeRecord{}
	for _, row := range descriptors {
		types[[2]string{row.ConnectorID, row.RuntimeType}] = row
	}
	views := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		if retiredRuntimeType(row.RuntimeType) {
			continue
		}
		views = append(views, s.runtimeView(row, types[[2]string{row.ConnectorID, row.RuntimeType}]))
	}
	return views, nil
}

func (s *Server) requestDiscovery(ctx context.Context, d device, peer *devicechannel.Peer) error {
	result, err := callPeer(ctx, peer, "runtime.discover", map[string]any{})
	if err != nil {
		return err
	}
	raw, ok := result["runtimeTypes"].([]any)
	if !ok || len(raw) > 64 {
		return errRuntimeReply
	}
	types := make([]runtimeTypeRecord, 0, len(raw))
	seen := map[string]bool{}
	now := clock()
	for _, value := range raw {
		entry := objectValue(value)
		kind := jsonText(entry["runtimeType"])
		if retiredRuntimeType(kind) {
			continue
		}
		_, available := entry["available"].(bool)
		if !validRuntimeType(kind) || seen[kind] || jsonText(entry["displayName"]) == "" || !available {
			return errRuntimeReply
		}
		seen[kind] = true
		entry = maps.Clone(entry)
		if descriptor := objectValue(entry["configSchema"]); descriptor != nil {
			descriptor = maps.Clone(descriptor)
			clean, ok := publicConfigSchema(descriptor["schema"], false)
			if !ok || objectValue(clean) == nil {
				return errRuntimeReply
			}
			descriptor["schema"] = clean
			descriptor["defaults"] = publicConfig(nonNilObject(descriptor["defaults"]), objectValue(descriptor["schema"]), "", map[string]any{})
			entry["configSchema"] = descriptor
		}
		body, err := json.Marshal(entry)
		if err != nil || len(body) > 256<<10 {
			return errRuntimeReply
		}
		types = append(types, runtimeTypeRecord{d.ID, kind, body, true, now, now})
	}
	unlock := s.deviceLock(d.ID)
	defer unlock()
	if !s.hub.Current(d.ID, peer) {
		return errRuntimeReplaced
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&runtimeTypeRecord{}).Where("connector_id = ?", d.ID).UpdateColumn("present", false).Error; err != nil {
			return err
		}
		for _, row := range types {
			if err := tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"descriptor", "present", "updated_at"})}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.streams.signal("dashboard:" + d.UserID)
	}
	return err
}

func (s *Server) runtimeInventory(types, discover bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		d, ok := s.getOwned(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		db := s.db.WithContext(ctx)
		if discover {
			unlock := keyLock(&s.runtimeLocks, d.ID)
			err := s.requestDiscovery(ctx, d, s.hub.OnlinePeer(d.ID))
			unlock()
			if err != nil {
				rpcFailure(c, err, "discovery")
				return
			}
		}
		if types {
			var rows []runtimeTypeRecord
			if !s.resourceResult(c, db.Where("connector_id = ?", d.ID).Order("runtime_type").Find(&rows).Error, "runtime") {
				return
			}
			views := make([]gin.H, 0, len(rows))
			for _, row := range rows {
				views = append(views, s.runtimeTypeView(row))
			}
			c.JSON(200, gin.H{"connectorId": d.ID, "runtimeTypes": views, "serverTime": nowISO()})
			return
		}
		rows, err := s.runtimeRows(db, d.ID)
		if s.resourceResult(c, err, "runtime") {
			c.JSON(200, gin.H{"connectorId": d.ID, "runtimes": rows, "serverTime": nowISO()})
		}
	}
}

func (s *Server) loadRuntime(c *gin.Context, d device) (runtimeInstance, runtimeTypeRecord, bool) {
	var row runtimeInstance
	var t runtimeTypeRecord
	db := s.db.WithContext(c.Request.Context())
	err := db.Where("connector_id = ? AND runtime_id = ?", d.ID, c.Param("runtime")).Take(&row).Error
	if err == nil {
		err = db.Where("connector_id = ? AND runtime_type = ?", d.ID, row.RuntimeType).Take(&t).Error
	}
	return row, t, s.resourceResult(c, err, "runtime")
}

func (s *Server) getRuntime(c *gin.Context) {
	if d, ok := s.getOwned(c); ok {
		if row, t, ok := s.loadRuntime(c, d); ok {
			c.JSON(200, s.runtimeView(row, t))
		}
	}
}

func runtimeParams(row runtimeInstance) map[string]any {
	return map[string]any{"runtime": row.RuntimeType, "runtimeId": row.RuntimeID}
}

func (s *Server) runtimeRPC(ctx context.Context, row runtimeInstance, peer *devicechannel.Peer, method string, params map[string]any) (map[string]any, error) {
	data, err := callPeer(ctx, peer, method, params)
	if err != nil {
		return nil, err
	}
	if !s.hub.Current(row.ConnectorID, peer) {
		return nil, errRuntimeReplaced
	}
	for name, want := range map[string]string{"runtime": row.RuntimeType, "runtimeType": row.RuntimeType, "runtimeId": row.RuntimeID} {
		if got := jsonText(data[name]); got != "" && got != want {
			return nil, errRuntimeReply
		}
	}
	return data, nil
}

func runtimeConfigParams(row runtimeInstance, config map[string]any) map[string]any {
	params := runtimeParams(row)
	params["name"], params["config"], params["configRevision"] = row.Name, config, row.ConfigRevision
	return params
}

func (s *Server) validateRuntimeConfig(c *gin.Context, row runtimeInstance, peer *devicechannel.Peer, config map[string]any) bool {
	result, err := s.runtimeRPC(c.Request.Context(), row, peer, "runtime.validateConfig", runtimeConfigParams(row, config))
	var remote *devicechannel.RPCError
	if errors.As(err, &remote) {
		switch remote.Code {
		case "invalid_config", "runtime_config_invalid", "model_connection_unsupported", "invalid_params":
			fail(c, 422, gin.H{"code": "runtime_config_invalid", "message": "the runtime rejected the configuration"})
		default:
			fail(c, 502, gin.H{"code": "runtime_validation_failed", "message": "runtime configuration could not be validated"})
		}
		return false
	}
	if err != nil {
		rpcFailure(c, err, "validation")
		return false
	}
	if result["valid"] != true {
		fail(c, 422, gin.H{"code": "runtime_config_invalid", "message": "the runtime rejected the configuration"})
		return false
	}
	return true
}
