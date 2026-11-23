package server

import (
	"context"
	"errors"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type modelChannel struct {
	UserID    string `gorm:"primaryKey"`
	Channel   string
	Revision  int64
	StartedAt *time.Time
}

type modelAssignment struct {
	ConnectorID     string `gorm:"primaryKey"`
	RuntimeID       string `gorm:"primaryKey"`
	UserID          string
	ChannelOverride *string
	Desired         string
	Actual          string
	Revision        int64
	State           string
	ConfirmedGlobal bool
	Reason          string
	TargetRuntimeID string
	OfferFormat     string
	SavedNative     []byte
	RollbackConfig  []byte
	PlanConfig      []byte
	BeforeRevision  int64
	BeforeActive    bool
	TargetActive    bool
	OperationID     string
	UpdatedAt       time.Time
}

type channelRuntime struct {
	Instance   runtimeInstance `gorm:"embedded"`
	Descriptor []byte
}

func channelRuntimes(db *gorm.DB, owner string) *gorm.DB {
	return db.Table("runtime_instances").Select("runtime_instances.*, runtime_types.descriptor").
		Joins("JOIN devices ON devices.id = runtime_instances.connector_id").
		Joins("JOIN runtime_types ON runtime_types.connector_id = runtime_instances.connector_id AND runtime_types.runtime_type = runtime_instances.runtime_type").
		Where("devices.user_id = ? AND devices.deleted_at IS NULL AND runtime_types.present = TRUE AND runtime_instances.runtime_id NOT LIKE 'rti_channel_%'", owner)
}

func channelCapability(row channelRuntime) map[string]any {
	descriptor, _ := decodeObject(row.Descriptor)
	return objectValue(descriptor["modelConnection"])
}

func loadModelChannel(db *gorm.DB, owner string) (modelChannel, error) {
	row := modelChannel{UserID: owner, Channel: "native"}
	err := db.Take(&row, "user_id = ?", owner).Error
	if missingModelChannel(err) {
		err = nil
	}
	return row, err
}

func (s *Server) channelView(db *gorm.DB, owner string) (gin.H, error) {
	selection, err := loadModelChannel(db, owner)
	if err != nil {
		return nil, err
	}
	var pairs []modelAssignment
	if err := db.Where("user_id = ?", owner).Find(&pairs).Error; err != nil {
		return nil, err
	}
	index := map[string]modelAssignment{}
	for _, row := range pairs {
		index[row.ConnectorID+"|"+row.RuntimeID] = row
	}
	var runtimes []channelRuntime
	if err := channelRuntimes(db, owner).Order("runtime_instances.connector_id, runtime_instances.runtime_id").Find(&runtimes).Error; err != nil {
		return nil, err
	}
	views := make([]gin.H, 0, len(runtimes))
	state := "done"
	var last time.Time
	for _, runtime := range runtimes {
		if channelCapability(runtime) == nil {
			continue
		}
		instance := runtime.Instance
		row, ok := index[instance.ConnectorID+"|"+instance.RuntimeID]
		if !ok {
			row = modelAssignment{Desired: selection.Channel, Actual: "native", State: "applied"}
			if row.Desired != "native" {
				row.State = "pending"
			}
		}
		var reason, step, updated any
		if row.Reason != "" {
			reason = row.Reason
		}
		if !row.UpdatedAt.IsZero() {
			updated = iso(row.UpdatedAt)
		}
		if row.UpdatedAt.After(last) {
			last = row.UpdatedAt
		}
		switch row.State {
		case "pending", "waiting_online", "switching", "restoring":
			state = "running"
			if row.State == "switching" {
				step = "verifying"
			}
		case "failed", "restored", "unsupported":
			if state != "running" {
				state = "attention"
			}
		}
		views = append(views, gin.H{"connectorId": instance.ConnectorID, "runtimeId": instance.RuntimeID, "override": row.ChannelOverride,
			"desired": row.Desired, "actual": row.Actual, "state": row.State, "step": step, "reason": reason, "message": nil, "updatedAt": updated})
	}
	var switching any
	if selection.Revision > 0 || len(pairs) > 0 {
		var finished any
		if state != "running" && !last.IsZero() {
			finished = iso(last)
		}
		switching = gin.H{"revision": selection.Revision, "state": state, "startedAt": optionalISO(selection.StartedAt), "finishedAt": finished}
	}
	return gin.H{"channel": selection.Channel, "revision": selection.Revision, "switch": switching, "runtimes": views}, nil
}

func (s *Server) checkChannel(db *gorm.DB, owner, name string) error {
	if name == "native" {
		return nil
	}
	var row modelProfile
	source := "manual"
	if name == "tokens" {
		name = tokensProfileID(owner)
		source = "tokens"
	}
	err := db.Select("id").Take(&row, "id = ? AND user_id = ? AND source = ?", name, owner, source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return problem(422, "profile_unavailable", "model channel does not exist")
	}
	return err
}

func (s *Server) readChannel(c *gin.Context) {
	owner := caller(c).ID
	s.kickModelChannels(owner)
	s.replyChannel(c, owner)
}

func (s *Server) replyChannel(c *gin.Context, owner string) {
	view, err := s.channelView(s.db.WithContext(c.Request.Context()), owner)
	if err != nil {
		s.operationError(c, err, "channel")
		return
	}
	noCache(c)
	c.JSON(200, view)
}

func (s *Server) changeChannel(override bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input struct {
			Channel             *string `json:"channel"`
			ConfirmNativeGlobal bool    `json:"confirmNativeGlobal"`
		}
		if !jsonBody(c, &input) {
			return
		}
		name := ptrText(input.Channel)
		if (!override && input.Channel == nil) || (input.Channel != nil && (name == "" || len(name) > 128)) {
			fail(c, 422, "invalid model channel")
			return
		}
		owner := caller(c).ID
		err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
			if err := lockModelUser(tx, owner); err != nil {
				return err
			}
			if input.Channel != nil {
				if err := s.checkChannel(tx, owner, name); err != nil {
					return err
				}
			}
			current, err := loadModelChannel(tx, owner)
			if err != nil {
				return err
			}
			targetID, targetRuntime := "", ""
			if override {
				targetID, targetRuntime = c.Param("id"), c.Param("runtime")
				var target channelRuntime
				err := channelRuntimes(tx, owner).Take(&target, "runtime_instances.connector_id = ? AND runtime_instances.runtime_id = ?", targetID, targetRuntime).Error
				if err != nil {
					return err
				}
				cap := channelCapability(target)
				if cap == nil {
					return problem(409, "model_connection_unsupported", "runtime does not accept a model channel")
				}
				if name != "" && name != "native" && cap["scope"] == "native_global" && !input.ConfirmNativeGlobal {
					return problem(409, "confirmation_required", "confirm the runtime-wide change before setting this channel")
				}
			} else {
				if current.Channel != name {
					current.Channel = name
					current.Revision++
					now := clock()
					current.StartedAt = &now
					if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&current).Error; err != nil {
						return err
					}
				}
			}
			return s.syncModelAssignments(tx, owner, current.Channel, targetID, targetRuntime, input.Channel, input.ConfirmNativeGlobal)
		})
		if err != nil {
			s.operationError(c, err, "runtime")
			return
		}
		s.streams.signal("dashboard:" + owner)
		s.kickModelChannels(owner)
		s.replyChannel(c, owner)
	}
}

func (s *Server) syncModelAssignments(tx *gorm.DB, owner, desired, connector, id string, override *string, confirm bool) error {
	query := channelRuntimes(tx, owner)
	if connector != "" {
		query = query.Where("runtime_instances.connector_id = ? AND runtime_instances.runtime_id = ?", connector, id)
	}
	var runtimes []channelRuntime
	if err := query.Find(&runtimes).Error; err != nil {
		return err
	}
	for _, runtime := range runtimes {
		if channelCapability(runtime) == nil {
			continue
		}
		instance := runtime.Instance
		row := modelAssignment{ConnectorID: instance.ConnectorID, RuntimeID: instance.RuntimeID, UserID: owner, Actual: "native", Desired: "native", State: "applied"}
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, "connector_id = ? AND runtime_id = ?", instance.ConnectorID, instance.RuntimeID).Error
		fresh := missingModelChannel(err)
		if err != nil && !fresh {
			return err
		}
		nextOverride, nextConfirm := row.ChannelOverride, row.ConfirmedGlobal
		if connector != "" {
			nextOverride, nextConfirm = override, confirm
		}
		next := desired
		if nextOverride != nil {
			next = *nextOverride
		}
		if next == row.Desired && ptrText(nextOverride) == ptrText(row.ChannelOverride) && nextConfirm == row.ConfirmedGlobal {
			continue
		}
		if row.State == "switching" || row.State == "restoring" {
			return problem(409, "channel_switch_in_progress", "query the running switch before starting another")
		}
		row.Desired, row.ChannelOverride, row.ConfirmedGlobal, row.Reason = next, nextOverride, nextConfirm, ""
		row.State = "pending"
		row.Revision++
		row.UpdatedAt = clock()
		if fresh {
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		} else if err := tx.Save(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) markProfilesPending(tx *gorm.DB, owner, id string) (int64, error) {
	var active int64
	query := tx.Model(&modelAssignment{}).Where("user_id = ? AND desired = ?", owner, id)
	if err := tx.Model(&modelAssignment{}).Where("user_id = ? AND desired = ? AND state IN ('switching','restoring')", owner, id).Count(&active).Error; err != nil {
		return 0, err
	}
	if active > 0 {
		return 0, problem(409, "channel_switch_in_progress", "query the running switch before editing its profile")
	}
	result := query.UpdateColumns(map[string]any{"state": "pending", "revision": gorm.Expr("revision + 1"), "updated_at": clock(), "reason": nil})
	return result.RowsAffected, result.Error
}

func (s *Server) retryChannel(c *gin.Context) {
	var input struct {
		ConnectorID string `json:"connectorId"`
		RuntimeID   string `json:"runtimeId"`
	}
	if c.Request.ContentLength != 0 && !jsonBody(c, &input) {
		return
	}
	if (input.ConnectorID == "") != (input.RuntimeID == "") {
		fail(c, 422, "connectorId and runtimeId go together")
		return
	}
	owner := caller(c).ID
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, owner); err != nil {
			return err
		}
		query := tx.Model(&modelAssignment{}).Where("user_id = ? AND state IN ('failed','restored','unsupported')", owner)
		if input.ConnectorID != "" {
			query = query.Where("connector_id = ? AND runtime_id = ?", input.ConnectorID, input.RuntimeID)
		}
		return query.UpdateColumns(map[string]any{"state": "pending", "revision": gorm.Expr("revision + 1"), "updated_at": clock(), "reason": nil}).Error
	})
	if err != nil {
		s.operationError(c, err, "channel")
		return
	}
	s.kickModelChannels(owner)
	s.replyChannel(c, owner)
}

func (s *Server) kickModelChannels(owner string) {
	if _, loaded := s.modelWorking.LoadOrStore(owner, true); loaded {
		return
	}
	select {
	case s.modelSlots <- struct{}{}:
	default:
		s.modelWorking.Delete(owner)
		return
	}
	if !s.startWorker(func() {
		defer func() { <-s.modelSlots; s.modelWorking.Delete(owner) }()
		ctx, cancel := context.WithTimeout(s.workerCtx, 75*time.Second)
		defer cancel()
		db := s.db.WithContext(ctx)
		if owner != "" {
			_ = db.Transaction(func(tx *gorm.DB) error {
				if err := lockModelUser(tx, owner); err != nil {
					return err
				}
				selection, err := loadModelChannel(tx, owner)
				if err != nil {
					return err
				}
				return s.syncModelAssignments(tx, owner, selection.Channel, "", "", nil, false)
			})
		}
		query := db.Where("(state IN ('pending','waiting_online') OR (state IN ('switching','restoring') AND updated_at < ?))", clock().Add(-45*time.Second))
		if owner != "" {
			query = query.Where("user_id = ?", owner)
		}
		var rows []modelAssignment
		if query.Order("updated_at").Limit(20).Find(&rows).Error != nil {
			return
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			s.advanceModelChannel(ctx, row)
		}
	}) {
		<-s.modelSlots
		s.modelWorking.Delete(owner)
	}
}

func (s *Server) sweepModelChannels() {
	ticker := time.NewTicker(6 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.workerCtx.Done():
			return
		case <-ticker.C:
			s.kickModelChannels("")
		}
	}
}

func assignmentQuery(db *gorm.DB, row modelAssignment) *gorm.DB {
	return db.Model(&modelAssignment{}).Where("connector_id = ? AND runtime_id = ? AND revision = ? AND state = ?",
		row.ConnectorID, row.RuntimeID, row.Revision, row.State)
}

func (s *Server) markChannel(ctx context.Context, row modelAssignment, state, reason string) {
	if row.State == state && row.Reason == reason {
		return
	}
	result := assignmentQuery(s.db.WithContext(ctx), row).UpdateColumns(map[string]any{"state": state, "reason": reason, "updated_at": clock()})
	if result.Error == nil && result.RowsAffected == 1 {
		s.streams.signal("dashboard:" + row.UserID)
	}
}

func (s *Server) advanceModelChannel(ctx context.Context, row modelAssignment) {
	unlock := keyLock(&s.runtimeLocks, row.ConnectorID)
	defer unlock()
	db := s.db.WithContext(ctx)
	var runtime channelRuntime
	if channelRuntimes(db, row.UserID).Take(&runtime, "runtime_instances.connector_id = ? AND runtime_instances.runtime_id = ?", row.ConnectorID, row.RuntimeID).Error != nil {
		return
	}
	cap := channelCapability(runtime)
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if peer == nil {
		if row.State == "pending" {
			s.markChannel(ctx, row, "waiting_online", "connector_offline")
		}
		return
	}
	if row.State == "switching" || row.State == "restoring" {
		s.recoverModelSwitch(ctx, row, peer)
		return
	}
	if row.Desired == "native" && row.Actual == "native" {
		s.markChannel(ctx, row, "applied", "")
		return
	}
	if cap == nil || jsonText(cap["configField"]) == "" || cap["scope"] == "native_global" && row.Desired != "native" && !row.ConfirmedGlobal {
		s.markChannel(ctx, row, "unsupported", "confirmation_required")
		return
	}
	actualTarget, plan, format, activate, err := s.modelSwitchPlan(db, row, runtime, cap)
	if err != nil {
		var known *apiProblem
		if errors.As(err, &known) {
			s.markChannel(ctx, row, "unsupported", known.Code)
		} else {
			s.markChannel(ctx, row, "failed", "configuration_unavailable")
		}
		return
	}
	validated, err := s.runtimeRPC(ctx, actualTarget, peer, "runtime.validateConfig", runtimeConfigParams(actualTarget, plan))
	if err != nil || validated["valid"] != true {
		s.markChannel(ctx, row, "restored", "validate_failed")
		return
	}
	sealed, err := s.sealRuntimeConfig(actualTarget, plan)
	if err != nil {
		return
	}
	var activeClaims int64
	nextOp := randomToken("chs_", 18)
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, row.UserID); err != nil {
			return err
		}
		var current runtimeInstance
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current, "connector_id = ? AND runtime_id = ?", actualTarget.ConnectorID, actualTarget.RuntimeID).Error; err != nil {
			return err
		}
		if current.ConfigRevision != actualTarget.ConfigRevision || current.Active != actualTarget.Active {
			return errRuntimeReplaced
		}
		if err := tx.Table("run_claims").Joins("JOIN sessions ON sessions.id = run_claims.session_id").
			Where("sessions.connector_id = ? AND sessions.runtime_id IN ? AND run_claims.status IN ('pending','accepted','unknown')",
				row.ConnectorID, []string{row.RuntimeID, actualTarget.RuntimeID}).Count(&activeClaims).Error; err != nil {
			return err
		}
		if activeClaims > 0 {
			return problem(409, "runtime_busy", "runtime has an active turn")
		}
		saved := row.SavedNative
		if row.Actual == "native" && actualTarget.RuntimeID == row.RuntimeID {
			saved = actualTarget.SealedConfig
		}
		result := assignmentQuery(tx, row).UpdateColumns(map[string]any{"state": "switching", "target_runtime_id": actualTarget.RuntimeID, "reason": nil,
			"rollback_config": actualTarget.SealedConfig, "saved_native": saved, "plan_config": sealed, "before_revision": actualTarget.ConfigRevision,
			"before_active": actualTarget.Active, "target_active": activate, "offer_format": format, "operation_id": nextOp, "updated_at": clock()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errRuntimeReplaced
		}
		return nil
	})
	if err != nil {
		return
	}
	row.State, row.OperationID, row.TargetRuntimeID, row.OfferFormat = "switching", nextOp, actualTarget.RuntimeID, format
	row.BeforeRevision, row.BeforeActive, row.TargetActive = actualTarget.ConfigRevision, actualTarget.Active, activate
	row.PlanConfig, row.RollbackConfig = sealed, actualTarget.SealedConfig
	s.streams.signal("dashboard:" + row.UserID)
	s.dispatchModelSwitch(ctx, row, actualTarget, peer, plan)
}

func (s *Server) modelSwitchPlan(db *gorm.DB, row modelAssignment, runtime channelRuntime, cap map[string]any) (runtimeInstance, map[string]any, string, bool, error) {
	target := runtime.Instance
	var profile modelProfile
	if row.Desired != "native" {
		profileID := row.Desired
		if profileID == "tokens" {
			profileID = tokensProfileID(row.UserID)
		}
		if err := db.Take(&profile, "id = ? AND user_id = ?", profileID, row.UserID).Error; err != nil {
			return target, nil, "", false, err
		}
	}
	descriptor, _ := decodeObject(runtime.Descriptor)
	config, err := s.runtimeConfig(target)
	if err != nil {
		return target, nil, "", false, err
	}
	if config == nil {
		config = nonNilObject(objectValue(descriptor["configSchema"])["defaults"])
	}
	if row.Desired == "native" {
		if row.TargetRuntimeID != "" && row.TargetRuntimeID != row.RuntimeID {
			if err := db.Take(&target, "connector_id = ? AND runtime_id = ?", row.ConnectorID, row.TargetRuntimeID).Error; err != nil {
				return target, nil, "", false, err
			}
			config, err = s.runtimeConfig(target)
			return target, config, "", false, err
		}
		if len(row.SavedNative) > 0 {
			before := target
			before.SealedConfig = row.SavedNative
			config, err = s.runtimeConfig(before)
		}
		return target, config, "", target.Active, err
	}
	offer := matchModelOffer(profile.effectiveOffers(), cap)
	if offer == nil {
		return target, nil, "", false, problem(409, "format_unsupported", "model profile protocols do not match this runtime")
	}
	box, err := s.secretBox("model-profile-key")
	if err != nil {
		return target, nil, "", false, err
	}
	rawKey, err := box.Open(nil, nil, profile.SealedKey, []byte(row.UserID+":"+profile.ID))
	if err != nil {
		return target, nil, "", false, err
	}
	activate := target.Active
	maxInstances := valueNumber(descriptor["maxInstances"])
	if cap["scope"] == "instance" && descriptor["instancePolicy"] != "single" && (maxInstances != 1) {
		target, err = s.ensureManagedRuntime(db, runtime.Instance, row.UserID, maxInstances)
		if err != nil {
			return target, nil, "", false, err
		}
		config = nonNilObject(objectValue(descriptor["configSchema"])["defaults"])
		activate = true
	} else if len(row.SavedNative) > 0 && row.Actual != "native" {
		base := target
		base.SealedConfig = row.SavedNative
		config, err = s.runtimeConfig(base)
		if err != nil {
			return target, nil, "", false, err
		}
	}
	config = nonNilObject(config)
	protocols, _ := cap["protocols"].([]any)
	gateway := map[string]any{"baseUrl": offer.BaseURL, "apiKey": string(rawKey)}
	if len(protocols) > 1 {
		gateway["protocol"] = offer.Format
	}
	config[jsonText(cap["configField"])] = gateway
	models := map[string]bool{}
	if field := jsonText(cap["modelsField"]); field != "" {
		current, _ := config[field].([]any)
		for _, model := range current {
			models[jsonText(objectValue(model)["modelId"])] = true
		}
		for _, model := range offer.Models {
			if models[model.ID] || len(current) >= 128 {
				continue
			}
			name := ptrText(model.Name)
			if name == "" {
				name = model.ID
			}
			item := map[string]any{"modelId": model.ID, "displayName": name}
			efforts := make([]map[string]any, 0, len(model.Efforts))
			for _, effort := range model.Efforts {
				efforts = append(efforts, map[string]any{"effortId": effort, "displayName": effort})
			}
			if len(efforts) > 0 {
				item["efforts"] = efforts
			}
			if len(model.Input) > 0 {
				item["input"] = model.Input
			}
			current = append(current, item)
			models[model.ID] = true
		}
		if objectValue(cap["catalog"])["required"] == true && len(current) == 0 {
			return target, nil, "", false, problem(409, "models_required", "runtime requires a model catalog")
		}
		config[field] = current
	} else {
		for _, model := range offer.Models {
			models[model.ID] = true
		}
	}
	if field := jsonText(cap["modelField"]); field != "" && len(models) > 0 {
		if id := jsonText(objectValue(config[field])["modelId"]); id != "" && !models[id] {
			delete(config, field)
		}
	}
	if field := jsonText(cap["modeField"]); field != "" {
		modes, _ := cap["modes"].([]any)
		candidate := ""
		for _, mode := range modes {
			spec := objectValue(mode)
			id := jsonText(spec["id"])
			if spec["supported"] != true {
				continue
			}
			if candidate == "" {
				candidate = id
			}
			if id == jsonText(config[field]) {
				candidate = id
				break
			}
		}
		if candidate == "" {
			return target, nil, "", false, problem(409, "mode_unsupported", "no supported connection mode")
		}
		config[field] = candidate
	}
	return target, config, offer.Format, activate, nil
}

func matchModelOffer(offers []modelOffer, cap map[string]any) *modelOffer {
	protocols, _ := cap["protocols"].([]any)
	for _, protocol := range protocols {
		for _, offer := range offers {
			if offer.Format == jsonText(protocol) {
				return &offer
			}
		}
	}
	return nil
}

func (s *Server) ensureManagedRuntime(db *gorm.DB, runtime runtimeInstance, owner string, limit int64) (runtimeInstance, error) {
	id := "rti_channel_" + digest(runtime.ConnectorID + "\x00" + runtime.RuntimeID)[:32]
	var target runtimeInstance
	err := db.Transaction(func(tx *gorm.DB) error {
		var d device
		if err := ownedDevice(tx, runtime.ConnectorID, owner).Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d).Error; err != nil {
			return err
		}
		err := tx.Take(&target, "connector_id = ? AND runtime_id = ?", runtime.ConnectorID, id).Error
		if !missingModelChannel(err) {
			return err
		}
		if limit > 0 {
			var count int64
			if err := tx.Model(&runtimeInstance{}).Where("connector_id = ? AND runtime_type = ?", runtime.ConnectorID, runtime.RuntimeType).Count(&count).Error; err != nil {
				return err
			}
			if count >= limit {
				return problem(409, "runtime_limit", "runtime instance limit reached")
			}
		}
		now := clock()
		target = runtimeInstance{ConnectorID: runtime.ConnectorID, RuntimeID: id, RuntimeType: runtime.RuntimeType, Name: "Model channel " + runtime.Name,
			Status: "stopped", CreatedAt: now, UpdatedAt: now}
		return tx.Create(&target).Error
	})
	return target, err
}

func (s *Server) dispatchModelSwitch(ctx context.Context, row modelAssignment, target runtimeInstance, peer *devicechannel.Peer, config map[string]any) {
	method := "runtime.stop"
	params := runtimeParams(target)
	if row.TargetActive {
		method = "runtime.start"
		target.ConfigRevision = row.BeforeRevision + 1
		params = runtimeConfigParams(target, config)
	}
	params["operationId"], params["switchRevision"], params["logicalRuntimeId"], params["targetGeneration"] = row.OperationID, row.Revision, row.RuntimeID, row.Revision
	if !row.TargetActive && !row.BeforeActive {
		s.finishModelSwitch(ctx, row, target, false)
		return
	}
	result, err := s.runtimeRPC(ctx, target, peer, method, params)
	if err == nil && ((!row.TargetActive && result["status"] == "stopped") || (row.TargetActive && s.observeModelSwitch(ctx, row, target, peer, config))) {
		s.finishModelSwitch(ctx, row, target, row.TargetActive)
		return
	}
	var remote *devicechannel.RPCError
	if errors.As(err, &remote) && remote.Code == "switch_revision_stale" && row.State == "switching" {
		s.markChannel(ctx, row, "failed", "switch_revision_stale")
		return
	}
	// A timeout or a partial start keeps the encrypted plan for the next reconciliation.
}

func (s *Server) observeModelSwitch(ctx context.Context, row modelAssignment, target runtimeInstance, peer *devicechannel.Peer, expected map[string]any) bool {
	result, err := s.runtimeRPC(ctx, target, peer, "runtime.config", runtimeParams(target))
	if err != nil {
		return false
	}
	running, ok := result["running"].(bool)
	if !ok || running != row.TargetActive {
		return false
	}
	if !running {
		return true
	}
	actual := objectValue(objectValue(result["config"])["values"])
	if actual == nil {
		return false
	}
	for key, value := range expected {
		if encodedFingerprint(actual[key]) != encodedFingerprint(value) {
			return false
		}
	}
	return true
}

func (s *Server) recoverModelSwitch(ctx context.Context, row modelAssignment, peer *devicechannel.Peer) {
	db := s.db.WithContext(ctx)
	var target runtimeInstance
	if db.Take(&target, "connector_id = ? AND runtime_id = ?", row.ConnectorID, row.TargetRuntimeID).Error != nil {
		return
	}
	planned := target
	planned.SealedConfig = row.PlanConfig
	config, err := s.runtimeConfig(planned)
	if err != nil {
		return
	}
	if s.observeModelSwitch(ctx, row, target, peer, config) {
		s.finishModelSwitch(ctx, row, target, row.TargetActive)
		return
	}
	if row.State == "restoring" {
		s.markChannel(ctx, row, "failed", "restore_unconfirmed")
		return
	}
	before := target
	before.SealedConfig = row.RollbackConfig
	config, err = s.runtimeConfig(before)
	if err != nil {
		return
	}
	id := randomToken("restore_", 18)
	result := assignmentQuery(db, row).UpdateColumns(map[string]any{"state": "restoring", "revision": gorm.Expr("revision + 1"),
		"plan_config": row.RollbackConfig, "target_active": row.BeforeActive, "operation_id": id, "updated_at": clock()})
	if result.Error != nil || result.RowsAffected != 1 {
		return
	}
	row.State, row.OperationID, row.Revision, row.PlanConfig, row.TargetActive = "restoring", id, row.Revision+1, row.RollbackConfig, row.BeforeActive
	row.BeforeActive = true // If a previous start did run, the compensating stop must reach the Connector.
	s.dispatchModelSwitch(ctx, row, target, peer, config)
}

func (s *Server) finishModelSwitch(ctx context.Context, row modelAssignment, target runtimeInstance, active bool) {
	work, cancel := writeDetached(ctx)
	defer cancel()
	err := s.db.WithContext(work).Transaction(func(tx *gorm.DB) error {
		if err := lockModelUser(tx, row.UserID); err != nil {
			return err
		}
		status := "stopped"
		if active {
			status = "running"
		}
		result := tx.Model(&target).Where("config_revision = ?", row.BeforeRevision).
			UpdateColumns(map[string]any{"sealed_config": row.PlanConfig, "active": active, "status": status, "config_revision": gorm.Expr("config_revision + 1"), "updated_at": clock()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		state, actual, reason := "applied", row.Desired, ""
		if row.State == "restoring" {
			state, actual, reason = "restored", row.Actual, "switch_not_confirmed"
		}
		result = assignmentQuery(tx, row).UpdateColumns(map[string]any{"state": state, "actual": actual, "reason": reason,
			"operation_id": "", "rollback_config": nil, "plan_config": nil, "updated_at": clock()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err == nil {
		s.clearRuntimeLive(row.ConnectorID, target.RuntimeID)
		s.streams.signal("dashboard:" + row.UserID)
	}
}

func (s *Server) runtimeSwitchOpen(db *gorm.DB, connector, runtime string) error {
	var rows int64
	err := db.Model(&modelAssignment{}).Where("connector_id = ? AND (runtime_id = ? OR target_runtime_id = ?) AND state IN ('switching','restoring')",
		connector, runtime, runtime).Count(&rows).Error
	if err == nil && rows > 0 {
		return problem(409, "runtime_channel_switching", "runtime is switching model channels")
	}
	return err
}

func (s *Server) sessionRuntimeForChannel(db *gorm.DB, owner, connector, runtime string) (string, error) {
	if err := s.runtimeSwitchOpen(db, connector, runtime); err != nil {
		return "", err
	}
	var assignment modelAssignment
	err := db.Take(&assignment, "user_id = ? AND connector_id = ? AND runtime_id = ?", owner, connector, runtime).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return runtime, nil
	}
	if err != nil {
		return "", err
	}
	if assignment.Actual != "native" && assignment.TargetRuntimeID != "" {
		return assignment.TargetRuntimeID, nil
	}
	return runtime, nil
}
