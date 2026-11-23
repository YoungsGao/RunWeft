package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type workflowRecord struct {
	ID          string `gorm:"primaryKey"`
	UserID      string `gorm:"primaryKey"`
	Kind        string `gorm:"primaryKey"`
	ConnectorID string
	ProjectID   string
	RuntimeID   string
	RuntimeType string
	SessionID   *string
	ParentID    *string
	ConsumedBy  *string
	ClientID    string
	Fingerprint string
	Revision    int64
	Phase       string
	State       []byte
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (s *Server) registerWorkflowRoutes(api *gin.RouterGroup) {
	api.POST("/sessions", s.requireUser, s.legacyCreateSession(false))
	api.POST("/sessions/create-and-start", s.requireUser, s.legacyCreateSession(true))
	r := api.Group("/runtime-workflows", s.requireUser)
	r.POST("/preparations", s.prepareWorkspace)
	r.POST("/creations", s.beginCreation)
	r.GET("/:kind/:workflow", s.readWorkflow)
	r.POST("/:kind/:workflow/responses", s.workflowResponse(false))
	r.POST("/:kind/:workflow/cancel", s.workflowResponse(true))
	r.GET("/sessions/:session/configuration", s.sessionWorkflow("session.configuration.get", "session.configuration.read", 200, true))
	r.POST("/sessions/:session/configuration", s.sessionWorkflow("session.configuration.update", "session.configuration.update", 200, false))
	r.GET("/sessions/:session/tree", s.sessionWorkflow("session.tree", "session.execution_position.read", 200, true))
	r.POST("/sessions/:session/position", s.sessionWorkflow("session.position.select", "session.execution_position.select", 200, false))
	r.POST("/sessions/:session/close", s.sessionWorkflow("session.close", "session.close", 200, false))
	r.POST("/sessions/:session/operations", s.sessionWorkflow("session.agent.operate", "", 202, false))
	r.POST("/sessions/:session/recover", s.sessionWorkflow("session.recover", "session.recover", 202, false))
}

func (s *Server) workflowRuntime(db *gorm.DB, owner, connector, instance string) (runtimeInstance, error) {
	var row runtimeInstance
	var d device
	err := ownedDevice(db, connector, owner).Select("id").Take(&d).Error
	if err != nil {
		return row, err
	}
	err = db.Where("connector_id = ? AND runtime_id = ?", connector, instance).Take(&row).Error
	if err != nil {
		return row, err
	}
	if !row.Active || row.Status != "running" {
		return row, problem(409, "runtime_not_running", "Runtime is not running")
	}
	return row, nil
}

func workflowView(row workflowRecord) gin.H {
	body, _ := decodeObject(row.State)
	v := "1.1"
	if body["configuration"] != nil || body["planningIntent"] != nil {
		v = "1.2"
	}
	var sid any = row.SessionID
	if body["platformSessionCreated"] == false {
		sid = nil
	}
	return gin.H{"id": row.ID, "kind": row.Kind, "protocolVersion": v, "connectorId": row.ConnectorID,
		"runtimeId": row.RuntimeID, "projectId": row.ProjectID, "sessionId": sid, "state": body}
}

func (s *Server) loadWorkflow(c *gin.Context, id, kind string) (workflowRecord, bool) {
	var row workflowRecord
	if kind != "preparation" && kind != "creation" {
		fail(c, 404, "workflow not found")
		return row, false
	}
	err := s.db.WithContext(c.Request.Context()).Where("user_id = ? AND id = ? AND kind = ?", caller(c).ID, id, kind).Take(&row).Error
	return row, s.resourceResult(c, err, "workflow")
}

func workflowFailure(c *gin.Context, err error) {
	var remote *devicechannel.RPCError
	code := "outcome_unknown"
	if errors.As(err, &remote) && operationID(remote.Code) {
		code = remote.Code
	}
	fail(c, 503, gin.H{"code": code, "message": "Query the workflow before trying again.", "queryBeforeRetry": true})
}

func (s *Server) workflowRPC(ctx context.Context, row workflowRecord, method string, params map[string]any) (map[string]any, error) {
	runtime, err := s.workflowRuntime(s.db.WithContext(ctx), row.UserID, row.ConnectorID, row.RuntimeID)
	if err != nil {
		return nil, err
	}
	params["runtime"], params["runtimeId"] = row.RuntimeType, row.RuntimeID
	peer := s.hub.OnlinePeer(row.ConnectorID)
	return s.runtimeRPC(ctx, runtime, peer, method, params)
}

func (s *Server) saveWorkflow(parent context.Context, row *workflowRecord, result map[string]any) error {
	ctx, cancel := writeDetached(parent)
	defer cancel()
	value := result
	if nested := objectValue(result["state"]); nested != nil {
		value = nested
	}
	revision, validRevision := safeRevision(value["revision"])
	phase := jsonText(value["phase"])
	if !validRevision || phase == "" || len(phase) > 32 {
		return errRuntimeReply
	}
	for key, want := range map[string]string{"runtimeId": row.RuntimeID, "sessionId": ptrText(row.SessionID),
		"preparationId": row.ID, "createOperationId": row.ID} {
		if row.Kind == "creation" && key == "preparationId" {
			want = ptrText(row.ParentID)
		}
		if seen := jsonText(value[key]); want != "" && seen != "" && seen != want {
			return errRuntimeReply
		}
	}
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(row, "user_id = ? AND id = ? AND kind = ?", row.UserID, row.ID, row.Kind).Error; err != nil {
			return err
		}
		if revision < row.Revision || (revision == row.Revision && row.Phase != "pending") {
			return nil
		}
		at := clock()
		if err := tx.Model(row).UpdateColumns(map[string]any{"revision": revision, "phase": phase, "state": body, "updated_at": at}).Error; err != nil {
			return err
		}
		row.State, row.Phase, row.Revision, row.UpdatedAt = body, phase, revision, at
		return nil
	})
}

func newWorkflow(id, kind, owner string, runtime runtimeInstance, projectID, clientID, fingerprint string) workflowRecord {
	now := clock()
	state := []byte(`{"phase":"pending","revision":0}`)
	if kind == "creation" {
		state = []byte(`{"phase":"pending","revision":0,"platformSessionCreated":false}`)
	}
	return workflowRecord{ID: id, Kind: kind, UserID: owner, ConnectorID: runtime.ConnectorID, RuntimeID: runtime.RuntimeID,
		RuntimeType: runtime.RuntimeType, ProjectID: projectID, ClientID: clientID, Fingerprint: fingerprint, Phase: "pending",
		State: state, CreatedAt: now, UpdatedAt: now}
}

func rawBody(c *gin.Context) (map[string]any, bool) {
	var raw json.RawMessage
	if !jsonBody(c, &raw) {
		return nil, false
	}
	value, err := decodeObject(raw)
	if err != nil {
		fail(c, 422, "expected a JSON object")
		return nil, false
	}
	return value, true
}

func encodedFingerprint(value any) string {
	raw, _ := json.Marshal(value)
	return digest(string(raw))
}

func (s *Server) prepareWorkspace(c *gin.Context) {
	var input struct{ ConnectorID, RuntimeID, ProjectID, ClientPreparationID string }
	if !jsonBody(c, &input) {
		return
	}
	if !operationID(input.ClientPreparationID) || input.ConnectorID == "" || input.ProjectID == "" || input.RuntimeID == "" {
		fail(c, 422, "connectorId, runtimeId, projectId and clientPreparationId are required")
		return
	}
	ctx, owner := c.Request.Context(), caller(c).ID
	db := s.db.WithContext(ctx)
	id := "prep_" + encodedFingerprint([]string{owner, input.ClientPreparationID})[:40]
	var prior workflowRecord
	err := db.Where("user_id = ? AND id = ? AND kind = 'preparation'", owner, id).Take(&prior).Error
	fp := encodedFingerprint(input)
	if err == nil {
		if prior.Fingerprint != fp {
			fail(c, 409, "preparation ID is bound to another request")
			return
		}
		c.JSON(202, workflowView(prior))
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		s.databaseError(c, err)
		return
	}
	instance, err := s.sessionRuntimeForChannel(db, owner, input.ConnectorID, input.RuntimeID)
	if err != nil {
		s.operationError(c, err, "runtime")
		return
	}
	runtime, err := s.workflowRuntime(db, owner, input.ConnectorID, instance)
	if err != nil {
		s.operationError(c, err, "runtime")
		return
	}
	var p project
	err = ownedProjects(db, owner).Where("projects.id = ? AND connector_id = ?", input.ProjectID, input.ConnectorID).Take(&p).Error
	if !s.resourceResult(c, err, "project") {
		return
	}
	row := newWorkflow(id, "preparation", owner, runtime, p.ID, input.ClientPreparationID, fp)
	caps, err := s.workflowRPC(ctx, row, "runtime.capabilities", map[string]any{})
	if err != nil {
		workflowFailure(c, err)
		return
	}
	if !hasRawCapability(caps, "runtime.workspace.prepare", false) {
		fail(c, 422, gin.H{"code": "workflow_unsupported", "message": "Runtime does not support preparation"})
		return
	}
	if err := db.Create(&row).Error; err != nil {
		if duplicate(err) {
			if db.Take(&prior, "user_id = ? AND kind = 'preparation' AND id = ?", owner, id).Error == nil && prior.Fingerprint == fp {
				c.JSON(202, workflowView(prior))
			} else {
				fail(c, 409, "preparation ID is already used")
			}
		} else {
			s.databaseError(c, err)
		}
		return
	}
	result, err := s.workflowRPC(ctx, row, "workspace.prepare", map[string]any{"preparationId": id, "clientPreparationId": input.ClientPreparationID, "cwd": p.WorkspacePath, "projectId": p.ID})
	if err == nil {
		err = s.saveWorkflow(ctx, &row, result)
	}
	if err != nil {
		workflowFailure(c, err)
		return
	}
	c.JSON(202, workflowView(row))
}

func hasRawCapability(result map[string]any, id string, allowUnavailable bool) bool {
	list, _ := objectValue(result["capabilitySet"])["capabilities"].([]any)
	for _, raw := range list {
		item := objectValue(raw)
		if jsonText(item["capabilityId"]) == id && flag(item, "supported") && flag(item, "allowed") &&
			(allowUnavailable || flag(item, "available")) {
			return true
		}
	}
	return false
}

func (s *Server) beginCreation(c *gin.Context) {
	var input map[string]any
	var raw json.RawMessage
	if !jsonInputLimit(c, &raw, '{', 48<<20) {
		return
	}
	input, _ = decodeObject(raw)
	prepID, opID, clientID := jsonText(input["preparationId"]), jsonText(input["createOperationId"]), jsonText(input["clientMessageId"])
	content := jsonText(input["content"])
	expected, okRevision := safeRevision(input["expectedRevision"])
	catalog, okCatalog := safeRevision(input["catalogRevision"])
	selections := objectValue(input["selections"])
	if !operationID(prepID) || !operationID(opID) || !operationID(clientID) || !okRevision || !okCatalog || selections == nil ||
		len(content) > 1_000_000 || len(jsonText(input["title"])) > 4096 {
		fail(c, 422, "invalid creation request")
		return
	}
	for key, v := range selections {
		if key != "model" && key != "permission" || v != nil && jsonText(v) == "" {
			fail(c, 422, "invalid creation selections")
			return
		}
	}
	files, err := decodeInlineAttachments(input["attachments"])
	if err != nil {
		s.operationError(c, err, "attachment")
		return
	}
	if strings.TrimSpace(content) == "" && len(files) == 0 {
		fail(c, 422, "message or attachment required")
		return
	}
	if !configurationValues(input["configuration"], true) || !validCreationIntent(input["planningIntent"], "plan") ||
		(input["planningIntent"] != nil && strings.TrimSpace(content) == "") {
		fail(c, 422, "invalid creation configuration or planning intent")
		return
	}
	prep, ok := s.loadWorkflow(c, prepID, "preparation")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	fp := encodedFingerprint(input)
	sid := randomToken("sess_", 16)
	row := newWorkflow(opID, "creation", prep.UserID, runtimeInstance{ConnectorID: prep.ConnectorID, RuntimeID: prep.RuntimeID, RuntimeType: prep.RuntimeType}, prep.ProjectID, opID, fp)
	row.SessionID, row.ParentID = &sid, &prep.ID
	replayed := false
	err = db.Transaction(func(tx *gorm.DB) error {
		var current workflowRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current, "id = ? AND user_id = ? AND kind = 'preparation'", prep.ID, prep.UserID).Error; err != nil {
			return err
		}
		var old workflowRecord
		err := tx.Where("id = ? AND user_id = ? AND kind = 'creation'", opID, prep.UserID).Take(&old).Error
		if err == nil {
			if old.Fingerprint != fp {
				return problem(409, "operation_conflict", "creation operation ID is already used")
			}
			row, replayed = old, true
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := s.runtimeSwitchOpen(tx, prep.ConnectorID, prep.RuntimeID); err != nil {
			return err
		}
		if current.ConsumedBy != nil || current.Revision != expected {
			return problem(409, "preparation_stale", "refresh workspace preparation before creating")
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		return tx.Model(&current).UpdateColumn("consumed_by", opID).Error
	})
	if err != nil {
		s.operationError(c, err, "workflow")
		return
	}
	if replayed {
		c.JSON(202, workflowView(row))
		return
	}
	reservation := map[string]any{"preparationId": prep.ID, "createOperationId": opID, "platformSessionId": sid, "expectedRevision": expected,
		"catalogRevision": catalog, "selections": selections}
	for _, key := range []string{"configuration", "planningIntent"} {
		if input[key] != nil {
			reservation[key] = input[key]
		}
	}
	result, err := s.workflowRPC(ctx, row, "workspace.preparation.reserve", reservation)
	if err != nil {
		workflowFailure(c, err)
		return
	}
	if result["reserved"] == false {
		failure := objectValue(result["failure"])
		if failure == nil {
			workflowFailure(c, errRuntimeReply)
			return
		}
		state := map[string]any{"phase": "rejected", "revision": 1, "failureStage": "reservation", "platformSessionCreated": false,
			"created": false, "messageAccepted": false, "interactions": []any{}, "canRespond": false, "canCancelInitialization": false, "failure": failure}
		if err := s.saveWorkflow(ctx, &row, state); err != nil {
			s.databaseError(c, err)
			return
		}
		_ = db.Model(&prep).Where("consumed_by = ?", opID).UpdateColumn("consumed_by", nil).Error
		c.JSON(202, workflowView(row))
		return
	}
	if result["reserved"] != true {
		workflowFailure(c, errRuntimeReply)
		return
	}
	sessionRow, err := s.createPlatformSession(db, row.ConnectorID, row.RuntimeType, row.RuntimeID, row.UserID, row.ProjectID, sid, jsonText(input["title"]), "")
	if !s.resourceResult(c, err, "project") {
		return
	}
	admitted := []byte(`{"phase":"pending","revision":0,"platformSessionCreated":true}`)
	if err := db.Model(&row).Where("phase = 'pending'").UpdateColumn("state", admitted).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	params := map[string]any{"preparationId": prep.ID, "createOperationId": opID, "content": content, "selections": selections, "clientMessageId": clientID}
	for _, key := range []string{"configuration", "planningIntent", "title"} {
		if input[key] != nil {
			params[key] = input[key]
		}
	}
	params["sessionId"] = sessionRow.ID
	if len(files) > 0 {
		refs, err := s.storeInlineFiles(ctx, sessionRow, opID, files)
		if err != nil {
			s.operationError(c, err, "attachment")
			return
		}
		params["attachments"], params["timelineAttachments"] = refs, refs
	}
	result, err = s.workflowRPC(ctx, row, "session.creation.begin", params)
	if err == nil {
		err = s.saveWorkflow(ctx, &row, result)
	}
	if err != nil {
		workflowFailure(c, err)
		return
	}
	s.bindCreatedSession(ctx, sessionRow, result)
	c.JSON(202, workflowView(row))
}

func safeRevision(raw any) (int64, bool) {
	var revision int64
	switch value := raw.(type) {
	case json.Number:
		var err error
		revision, err = value.Int64()
		if err != nil {
			return 0, false
		}
	case int:
		revision = int64(value)
	case int64:
		revision = value
	case float64:
		if value < 0 || value > float64(maxSequence) || value != float64(int64(value)) {
			return 0, false
		}
		revision = int64(value)
	default:
		return 0, false
	}
	return revision, revision >= 0 && revision <= maxSequence
}

func (s *Server) createPlatformSession(db *gorm.DB, connector, runtime, instance, owner, projectID, id, title, external string) (session, error) {
	var p project
	err := ownedProjects(db, owner).Take(&p, "projects.id = ? AND connector_id = ?", projectID, connector).Error
	if err != nil {
		return session{}, err
	}
	now := clock()
	row := session{ID: id, ConnectorID: connector, UserID: owner, ProjectID: &p.ID, RuntimeType: runtime, RuntimeID: instance,
		Cwd: &p.WorkspacePath, Takeover: external == "", SourceAvailability: "available", Sequence: 1, MetaSeq: 1, CreatedAt: now, UpdatedAt: now}
	if title != "" {
		clean := []rune(title)
		title = string(clean[:min(len(clean), 255)])
		row.Title = &title
		row.TitleLocked = true
	}
	if external != "" {
		row.ExternalSessionID = &external
		key := digest(external)
		row.ExternalKey = &key
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		return s.recordUsage(tx, row, "session_created", row.ID, "")
	})
	if err != nil {
		return row, err
	}
	s.streams.sessionChanged(row)
	return row, nil
}

func (s *Server) bindCreatedSession(ctx context.Context, row session, result map[string]any) {
	value := result
	if state := objectValue(value["state"]); state != nil {
		value = state
	}
	external := jsonText(value["externalSessionId"])
	if external == "" || len(external) > 384 {
		return
	}
	_, _ = s.mutateSession(ctx, row.UserID, row.ID, func(_ *gorm.DB, current *session) (map[string]any, error) {
		if current.ExternalSessionID != nil {
			return nil, nil
		}
		return map[string]any{"external_session_id": external, "external_key": digest(external)}, nil
	})
}

func (s *Server) readWorkflow(c *gin.Context) {
	row, ok := s.loadWorkflow(c, c.Param("workflow"), c.Param("kind"))
	if !ok {
		return
	}
	if row.Phase == "rejected" && ptrText(row.SessionID) != "" {
		if state, _ := decodeObject(row.State); state["platformSessionCreated"] == false {
			c.JSON(200, workflowView(row))
			return
		}
	}
	method, params := "workspace.preparation.get", map[string]any{"preparationId": row.ID}
	if row.Kind == "creation" {
		method, params = "session.creation.get", map[string]any{"createOperationId": row.ID}
	}
	result, err := s.workflowRPC(c.Request.Context(), row, method, params)
	if err == nil {
		err = s.saveWorkflow(c.Request.Context(), &row, result)
	}
	if err != nil {
		if row.Revision > 0 || row.Phase == "pending" {
			c.JSON(200, workflowView(row))
			return
		}
		workflowFailure(c, err)
		return
	}
	if row.SessionID != nil {
		s.bindCreatedSession(c.Request.Context(), session{ID: *row.SessionID, UserID: row.UserID}, result)
	}
	c.JSON(200, workflowView(row))
}

func (s *Server) workflowResponse(cancelWorkflow bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadWorkflow(c, c.Param("workflow"), c.Param("kind"))
		if !ok {
			return
		}
		input, ok := rawBody(c)
		if !ok {
			return
		}
		idKey, method := "preparationId", "workspace.preparation.respond"
		if row.Kind == "creation" {
			idKey, method = "createOperationId", "session.creation.respond"
		}
		params := map[string]any{idKey: row.ID}
		op := jsonText(input["responseOperationId"])
		if cancelWorkflow {
			op = jsonText(input["operationId"])
			if row.Kind == "creation" {
				params["cancelOperationId"] = op
				method = "session.creation.cancel"
			} else {
				method = "workspace.preparation.cancel"
			}
		} else {
			for _, key := range []string{"interactionId", "ownerGeneration", "actionId"} {
				if !operationID(jsonText(input[key])) {
					fail(c, 422, "invalid workflow response")
					return
				}
			}
			if _, ok := safeRevision(input["requestRevision"]); !ok {
				fail(c, 422, "invalid requestRevision")
				return
			}
			for _, key := range []string{"interactionId", "requestRevision", "ownerGeneration", "responseOperationId", "actionId", "input"} {
				if input[key] != nil {
					params[key] = input[key]
				}
			}
		}
		s.receiptedAction(c, "workflow:"+row.UserID+":"+row.ID+":"+method, op, input, 200, func(ctx context.Context) (any, error) {
			result, err := s.workflowRPC(ctx, row, method, params)
			if err != nil {
				return nil, err
			}
			if cancelWorkflow {
				if err := s.saveWorkflow(ctx, &row, result); err != nil {
					return nil, err
				}
				return workflowView(row), nil
			}
			return result, nil
		})
	}
}

func (s *Server) receiptedAction(c *gin.Context, scope, id string, payload any, status int, action func(context.Context) (any, error)) {
	if !operationID(id) {
		fail(c, 422, "operationId is required")
		return
	}
	ctx := c.Request.Context()
	var receipt operationReceipt
	var prior bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		receipt, prior, err = takeOperation(tx, scope, id, payload)
		return err
	})
	if err != nil {
		s.operationError(c, err, "operation")
		return
	}
	if prior {
		sendOperationReply(c, receipt)
		return
	}
	body, err := action(ctx)
	if err != nil {
		workflowFailure(c, err)
		return
	}
	work, cancel := writeDetached(ctx)
	defer cancel()
	if err := saveOperation(s.db.WithContext(work), &receipt, status, body); err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(status, body)
}

var agentOperations = map[string]string{"authentication.status": "session.authentication.read", "resources.get": "session.resources.read",
	"resources.reload": "session.resources.update", "queue.get": "session.queue.read", "queue.clear": "session.queue.update",
	"message.follow_up": "session.follow_up", "session.rename": "session.rename", "session.fork": "session.fork",
	"directories.add": "session.directories.update", "tools.set": "session.tools.update"}

var prohibitedCredentialField = regexp.MustCompile(`(?i)(token|secret|api.?key|pass(word)?|authorization|credential)`)

func hasCredentialFields(value any) bool {
	switch data := value.(type) {
	case map[string]any:
		for key, child := range data {
			if prohibitedCredentialField.MatchString(key) || hasCredentialFields(child) {
				return true
			}
		}
	case []any:
		for _, child := range data {
			if hasCredentialFields(child) {
				return true
			}
		}
	}
	return false
}

func configurationValues(input any, allowNil bool) bool {
	if input == nil {
		return allowNil
	}
	values := objectValue(input)
	if values == nil || len(values) > 128 || hasCredentialFields(values) {
		return false
	}
	for _, value := range values {
		switch value.(type) {
		case string, bool:
		default:
			return false
		}
	}
	return true
}

func validCreationIntent(input any, mode string) bool {
	if input == nil {
		return true
	}
	value := objectValue(input)
	text := jsonText(value["mode"])
	return operationID(jsonText(value["operationId"])) && (text == mode || text == "" && mode == "goal") && len(value) <= 2
}

func (s *Server) sessionWorkflow(method, required string, status int, read bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		values := map[string]any{}
		if !read {
			values, ok = rawBody(c)
			if !ok {
				return
			}
		}
		capability := required
		readOnly := read
		if method == "session.agent.operate" {
			op := jsonText(values["operation"])
			capability = agentOperations[op]
			readOnly = op == "authentication.status" || op == "resources.get" || op == "queue.get"
			if capability == "" {
				fail(c, 422, "unsupported agent operation")
				return
			}
		}
		if !readOnly && queuePolicy(row) != nil {
			fail(c, 409, gin.H{"code": "takeover_required", "message": "session control is unavailable"})
			return
		}
		if hasCredentialFields(values["values"]) {
			fail(c, 422, "credential fields are not accepted here")
			return
		}
		switch method {
		case "session.configuration.update":
			_, valid := safeRevision(values["expectedRevision"])
			if !valid || !configurationValues(values["values"], false) {
				fail(c, 422, "invalid configuration or revision")
				return
			}
		case "session.close":
			if !operationID(jsonText(values["ownerGeneration"])) {
				fail(c, 422, "ownerGeneration is required")
				return
			}
		case "session.recover", "session.agent.operate":
			if !operationID(jsonText(values["expectedGeneration"])) {
				fail(c, 422, "expectedGeneration is required")
				return
			}
		case "session.position.select":
			_, valid := safeRevision(values["positionRevision"])
			if !valid || !operationID(jsonText(values["fileEntriesDigest"])) || !operationID(jsonText(values["sourceEpoch"])) {
				fail(c, 422, "invalid execution position")
				return
			}
		}
		peer := s.hub.OnlinePeer(row.ConnectorID)
		caps, err := s.sessionRPC(c.Request.Context(), row, peer, "session.capabilities", sessionParams(row))
		if err != nil {
			workflowFailure(c, err)
			return
		}
		if !hasRawCapability(caps, capability, method == "session.close" || method == "session.recover") {
			fail(c, 409, gin.H{"code": "capability_unavailable", "message": "Runtime does not allow this operation"})
			return
		}
		params := maps.Clone(values)
		for _, key := range []string{"sessionId", "externalSessionId", "runtime", "runtimeId", "connectorId"} {
			delete(params, key)
		}
		for key, value := range sessionParams(row) {
			params[key] = value
		}
		if method == "session.tree" {
			params["limit"] = 500
			if q := c.Query("cursor"); q != "" {
				params["cursor"] = q
			}
		}
		action := func(ctx context.Context) (any, error) {
			return s.sessionRPC(ctx, row, peer, method, params)
		}
		if read {
			result, err := action(c.Request.Context())
			if err != nil {
				workflowFailure(c, err)
				return
			}
			c.JSON(status, result)
			return
		}
		op := jsonText(values["operationId"])
		if method == "session.close" {
			op = jsonText(values["closeOperationId"])
		}
		if method == "session.position.select" {
			op = encodedFingerprint(values)
		}
		s.receiptedAction(c, "session:"+row.ID+":"+method, op, values, status, action)
	}
}
