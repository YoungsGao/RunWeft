package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type sessionProjection struct {
	SessionID string `gorm:"primaryKey"`
	Kind      string `gorm:"primaryKey"`
	Revision  int64
	Body      []byte
}

type planRevision struct {
	SessionID string `gorm:"primaryKey"`
	PlanID    string `gorm:"primaryKey"`
	Revision  int64  `gorm:"primaryKey"`
	Body      []byte
}

func (s *Server) registerPlanRoutes(sessions *gin.RouterGroup) {
	for _, kind := range []string{"planning", "goal"} {
		group := sessions.Group("/:session/" + kind)
		group.GET("", s.readProjection(kind))
		group.POST("", s.executeProjection(kind))
		group.GET("/operations/:operation", s.projectionOperation(kind))
	}
	sessions.GET("/:session/plans", s.planDocuments)
	sessions.GET("/:session/plans/:plan/:revision", s.planDocument(false))
	sessions.GET("/:session/plans/:plan/:revision/markdown", s.planDocument(true))
}

func projectionScope(row session) map[string]any {
	params := sessionParams(row)
	params["externalSessionId"] = row.ExternalSessionID
	params["controlAllowed"] = row.Takeover && row.ArchivedAt == nil
	return params
}

func (s *Server) projectionView(db *gorm.DB, row session, kind string) (gin.H, error) {
	var saved sessionProjection
	err := db.Where("session_id = ? AND kind = ?", row.ID, kind).Take(&saved).Error
	if err == nil {
		var view gin.H
		if err := json.Unmarshal(saved.Body, &view); err != nil {
			return nil, err
		}
		return view, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	view := gin.H{"sessionId": row.ID, "runtime": row.RuntimeType, "runtimeId": row.RuntimeID, "revision": 0, "freshness": "unknown",
		"capabilities": gin.H{"supported": false, "actions": []string{}, "reason": "runtime_state_unavailable"}}
	if kind == "goal" {
		view["externalSessionId"], view["bindingGeneration"], view["sourceEpoch"], view["sourceRevision"] = row.ExternalSessionID, 0, "", 0
		view["pendingOperationId"], view["goal"], view["lastOutcome"] = nil, nil, nil
	} else {
		view["effectiveMode"], view["epoch"], view["proposals"] = "unknown", "", []any{}
	}
	return view, nil
}

func (s *Server) saveProjection(ctx context.Context, row session, kind string, state map[string]any, authoritative bool) (bool, error) {
	revision, ok := safeRevision(state["revision"])
	if !ok || !bindingOK(row, state) {
		return false, errRuntimeReply
	}
	state["sessionId"], state["runtime"], state["runtimeId"] = row.ID, row.RuntimeType, row.RuntimeID
	var documents []planRevision
	if kind == "planning" {
		values, _ := state["proposals"].([]any)
		if proposal, ok := state["proposal"].(map[string]any); ok {
			values = append(values, proposal)
		}
		for _, value := range values {
			doc, ok := value.(map[string]any)
			if !ok {
				return false, errRuntimeReply
			}
			id, markdown := jsonText(doc["planId"]), jsonText(doc["markdown"])
			number, valid := safeRevision(doc["revision"])
			if !operationID(id) || !valid || number < 1 || len(markdown) == 0 || len(markdown) > 2<<20 || jsonText(doc["contentHash"]) != "sha256:"+digest(markdown) {
				return false, errRuntimeReply
			}
			wire, err := json.Marshal(doc)
			if err != nil {
				return false, err
			}
			documents = append(documents, planRevision{SessionID: row.ID, PlanID: id, Revision: number, Body: wire})
		}
		delete(state, "proposals")
	}
	var changed bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked session
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND connector_id = ? AND runtime_id = ?", row.ID, row.ConnectorID, row.RuntimeID).Take(&locked).Error; err != nil {
			return err
		}
		if ptrText(locked.ExternalSessionID) != ptrText(row.ExternalSessionID) {
			return gorm.ErrRecordNotFound
		}
		var previous sessionProjection
		err := tx.Where("session_id = ? AND kind = ?", row.ID, kind).Take(&previous).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil {
			old, _ := decodeObject(previous.Body)
			epoch := "epoch"
			if kind == "goal" {
				epoch = "sourceEpoch"
			}
			if jsonText(old[epoch]) != jsonText(state[epoch]) && jsonText(old[epoch]) != "" && !authoritative {
				return nil
			}
			if kind == "goal" {
				generation, oldGeneration := valueNumber(state["bindingGeneration"]), valueNumber(old["bindingGeneration"])
				source, oldSource := valueNumber(state["sourceRevision"]), valueNumber(old["sourceRevision"])
				if generation < oldGeneration || generation == oldGeneration && jsonText(old[epoch]) == jsonText(state[epoch]) && source < oldSource {
					return nil
				}
				compare := maps.Clone(state)
				compare["revision"] = old["revision"]
				if encodedFingerprint(compare) == encodedFingerprint(old) {
					return nil
				}
				if previous.Revision >= maxSequence {
					return errSequence
				}
				revision = max(revision, previous.Revision+1)
				state["revision"] = revision
			} else if jsonText(old[epoch]) == jsonText(state[epoch]) && revision < previous.Revision {
				return nil
			}
			if kind == "planning" && revision == previous.Revision {
				oldDraft, _ := old["draft"].(map[string]any)
				newDraft, _ := state["draft"].(map[string]any)
				if oldDraft != nil && newDraft != nil && valueNumber(newDraft["seq"]) < valueNumber(oldDraft["seq"]) {
					return nil
				}
				if oldDraft == nil && old["proposal"] != nil && newDraft != nil {
					return nil
				}
			}
		}
		for _, doc := range documents {
			if err := tx.Create(&doc).Error; err != nil {
				if !duplicate(err) {
					return err
				}
				var existing planRevision
				if err := tx.Where("session_id = ? AND plan_id = ? AND revision = ?", doc.SessionID, doc.PlanID, doc.Revision).Take(&existing).Error; err != nil {
					return err
				}
				incoming, _ := decodeObject(doc.Body)
				saved, _ := decodeObject(existing.Body)
				if saved["contentHash"] != incoming["contentHash"] {
					return problem(409, "plan_revision_conflict", "plan revision is immutable")
				}
			}
		}
		wire, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&sessionProjection{row.ID, kind, revision, wire}).Error; err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

func (s *Server) ingestProjection(ctx context.Context, id string, item notification, kind string) *rejection {
	state, err := decodeObject(item.Params)
	if err != nil {
		return rejected(item.Method, "invalid_projection", "invalid state")
	}
	var row session
	if jsonText(state["runtimeId"]) == "" || s.db.WithContext(ctx).Where("id = ? AND connector_id = ? AND runtime_id = ?",
		jsonText(state["sessionId"]), id, jsonText(state["runtimeId"])).Take(&row).Error != nil {
		return rejected(item.Method, "invalid_projection_binding", "state does not belong to this connector")
	}
	changed, err := s.saveProjection(ctx, row, kind, state, false)
	if err != nil {
		return rejected(item.Method, "invalid_projection", "could not store state")
	}
	if changed {
		s.streams.liveChanged(row, kind+".state.updated", gin.H{"state": state})
	}
	return nil
}

func (s *Server) readProjection(kind string) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		result, err := s.sessionRPC(ctx, row, s.hub.OnlinePeer(row.ConnectorID), "session."+kind+".get", projectionScope(row))
		if err == nil {
			_, err = s.saveProjection(ctx, row, kind, result, true)
		}
		view, readErr := s.projectionView(s.db.WithContext(ctx), row, kind)
		if !s.resourceResult(c, readErr, kind) {
			return
		}
		if err != nil || !row.Takeover || row.ArchivedAt != nil {
			cap := gin.H{"supported": false, "actions": []string{}, "reason": "runtime_state_unavailable"}
			if kind == "planning" {
				cap["contentStreaming"] = "final_only"
			}
			view["capabilities"] = cap
			if err != nil && view["freshness"] != "unknown" {
				view["freshness"] = "stale"
			}
		}
		if kind == "planning" {
			docs, err := s.readPlanDocuments(s.db.WithContext(ctx), row.ID)
			if !s.resourceResult(c, err, "plans") {
				return
			}
			view["proposals"] = docs
		}
		c.JSON(200, view)
	}
}

func (s *Server) executeProjection(kind string) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		input, ok := rawBody(c)
		if !ok {
			return
		}
		id := jsonText(input["operationId"])
		command := jsonText(input["command"])
		if kind == "goal" {
			command = jsonText(input["action"])
		}
		if !operationID(id) || command == "" || hasCredentialFields(input) {
			fail(c, 422, "invalid operation")
			return
		}
		ctx := c.Request.Context()
		var refs []attachmentRef
		if raw := input["attachments"]; raw != nil {
			wire, _ := json.Marshal(raw)
			if json.Unmarshal(wire, &refs) != nil || len(refs) > 10 {
				fail(c, 422, "invalid attachments")
				return
			}
		}
		files, err := s.messageAttachments(ctx, row, refs)
		if err != nil {
			s.operationError(c, err, "attachment")
			return
		}
		scope := kind + "|" + row.ID
		var receipt operationReceipt
		var prior bool
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			receipt, prior, err = takeOperation(tx, scope, id, input)
			return err
		})
		if err != nil {
			s.operationError(c, err, kind)
			return
		}
		if prior && receipt.Status == "complete" {
			sendOperationReply(c, receipt)
			return
		}
		if prior {
			c.JSON(200, unknownProjection(kind, id))
			return
		}
		params := projectionScope(row)
		view, err := s.projectionView(s.db.WithContext(ctx), row, kind)
		if err == nil && kind == "goal" && view["freshness"] == "unknown" {
			if current, readErr := s.sessionRPC(ctx, row, s.hub.OnlinePeer(row.ConnectorID), "session.goal.get", params); readErr == nil {
				if _, saveErr := s.saveProjection(ctx, row, kind, current, true); saveErr == nil {
					view, err = s.projectionView(s.db.WithContext(ctx), row, kind)
				}
			}
		}
		out := unknownProjection(kind, id)
		switch {
		case !row.Takeover || row.ArchivedAt != nil:
			out["outcome"], out["code"] = "rejected", "takeover_required"
		case err != nil:
			s.databaseError(c, err)
			return
		case input["expectedRevision"] != nil && !matchingRevision(input["expectedRevision"], view["revision"]):
			out["outcome"], out["code"] = "rejected", "stale_revision"
		case kind == "planning" && !validPlanningCommand(command, input, view, len(files)):
			out["outcome"], out["code"] = "rejected", "invalid_plan_intent"
		case kind == "goal" && !validGoalAction(command, input, len(files)):
			out["outcome"], out["code"] = "rejected", "invalid_goal_intent"
		default:
			input["attachments"] = files
			if kind == "goal" {
				input["sourceEpoch"], input["sourceRevision"] = view["sourceEpoch"], view["sourceRevision"]
			}
			params["request"] = input
			result, err := s.sessionRPC(ctx, row, s.hub.OnlinePeer(row.ConnectorID), "session."+kind+".execute", params)
			if err == nil && jsonText(result["operationId"]) == id && validOperationOutcome(result["outcome"]) {
				out = result
			}
		}
		work, cancel := writeDetached(ctx)
		defer cancel()
		if err := s.persistProjectionOperation(work, row, kind, &receipt, out); err != nil {
			s.operationError(c, err, kind)
			return
		}
		c.JSON(200, out)
	}
}

func validGoalAction(action string, input map[string]any, count int) bool {
	if _, ok := safeRevision(input["expectedRevision"]); !ok {
		return false
	}
	value := strings.TrimSpace(jsonText(input["objective"]))
	switch action {
	case "set", "edit":
		if value == "" || len(value) > 2<<20 {
			return false
		}
		input["objective"] = value
		return true
	case "pause", "resume", "clear":
		return input["objective"] == nil && count == 0
	}
	return false
}

func matchingRevision(a, b any) bool {
	left, ok := safeRevision(a)
	right, valid := safeRevision(b)
	return ok && valid && left == right
}

func validPlanningCommand(command string, input map[string]any, state gin.H, files int) bool {
	switch command {
	case "enter_plan", "exit_plan":
		return files == 0
	case "submit_task":
		return strings.TrimSpace(jsonText(input["content"])) != "" || files > 0
	case "approve_and_execute", "request_revision", "dismiss_review":
		review, _ := state["review"].(map[string]any)
		return files == 0 && jsonText(input["reviewId"]) != "" && jsonText(input["reviewId"]) == jsonText(review["reviewId"]) &&
			jsonText(input["planId"]) == jsonText(review["planId"]) && matchingRevision(input["planRevision"], review["planRevision"]) &&
			jsonText(input["contentHash"]) == jsonText(review["contentHash"]) && jsonText(input["epoch"]) != "" && jsonText(input["epoch"]) == jsonText(state["epoch"]) &&
			jsonText(review["status"]) == "open" && (command != "request_revision" || strings.TrimSpace(jsonText(input["feedback"])) != "")
	}
	return false
}

func unknownProjection(kind, id string) map[string]any {
	body := map[string]any{"operationId": id, "outcome": "unknown", "ok": false, "code": "command_outcome_unknown", "message": nil, "retryable": false, "state": nil}
	if kind == "planning" {
		body["execution"], body["details"] = "unknown", gin.H{}
	} else {
		body["code"] = "goal_outcome_unknown"
	}
	return body
}

func validOperationOutcome(value any) bool {
	switch jsonText(value) {
	case "unknown", "pending", "applied", "rejected":
		return true
	}
	return false
}

func (s *Server) persistProjectionOperation(ctx context.Context, row session, kind string, receipt *operationReceipt, out map[string]any) error {
	if state, ok := out["state"].(map[string]any); ok {
		changed, err := s.saveProjection(ctx, row, kind, state, true)
		if err != nil {
			return err
		}
		if changed {
			s.streams.liveChanged(row, kind+".state.updated", gin.H{"state": state})
		}
	}
	return saveOperation(s.db.WithContext(ctx), receipt, 200, out)
}

func (s *Server) projectionOperation(kind string) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		id := c.Param("operation")
		ctx := c.Request.Context()
		var receipt operationReceipt
		err := s.db.WithContext(ctx).Where("scope_key = ? AND operation_id = ?", digest(kind+"|"+row.ID), id).Take(&receipt).Error
		if !s.resourceResult(c, err, "operation") {
			return
		}
		var saved struct{ Body map[string]any }
		if len(receipt.Reply) > 0 {
			_ = json.Unmarshal(receipt.Reply, &saved)
		}
		if saved.Body == nil {
			saved.Body = unknownProjection(kind, id)
		}
		if outcome := jsonText(saved.Body["outcome"]); outcome == "pending" || outcome == "unknown" {
			params := projectionScope(row)
			params["operationId"] = id
			result, err := s.sessionRPC(ctx, row, s.hub.OnlinePeer(row.ConnectorID), "session."+kind+".operation", params)
			if current, ok := result["operation"].(map[string]any); err == nil && ok && jsonText(current["operationId"]) == id && validOperationOutcome(current["outcome"]) {
				if err := s.persistProjectionOperation(ctx, row, kind, &receipt, current); err == nil {
					saved.Body = current
				}
			}
		}
		c.JSON(200, saved.Body)
	}
}

func (s *Server) readPlanDocuments(db *gorm.DB, id string) ([]json.RawMessage, error) {
	var rows []planRevision
	err := db.Where("session_id = ?", id).Order("plan_id, revision").Find(&rows).Error
	docs := make([]json.RawMessage, 0, len(rows))
	for _, doc := range rows {
		docs = append(docs, doc.Body)
	}
	return docs, err
}

func (s *Server) planDocuments(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	docs, err := s.readPlanDocuments(s.db.WithContext(c.Request.Context()), row.ID)
	if s.resourceResult(c, err, "plans") {
		c.JSON(200, docs)
	}
}

func (s *Server) planDocument(markdown bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		revision, ok := safeRevision(json.Number(c.Param("revision")))
		if !ok || revision < 1 {
			fail(c, 422, "invalid revision")
			return
		}
		var doc planRevision
		err := s.db.WithContext(c.Request.Context()).Where("session_id = ? AND plan_id = ? AND revision = ?", row.ID, c.Param("plan"), revision).Take(&doc).Error
		if !s.resourceResult(c, err, "plan") {
			return
		}
		if markdown {
			view, _ := decodeObject(doc.Body)
			c.Data(200, "text/markdown; charset=utf-8", []byte(jsonText(view["markdown"])))
			return
		}
		c.Data(200, "application/json", doc.Body)
	}
}
