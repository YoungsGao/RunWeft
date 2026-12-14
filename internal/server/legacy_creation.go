package server

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/runtimes"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func (s *Server) legacyCreateSession(start bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var raw json.RawMessage
		if !jsonInputLimit(c, &raw, '{', 48<<20) {
			return
		}
		input, err := decodeObject(raw)
		if err != nil {
			fail(c, 422, "invalid session creation request")
			return
		}
		connector, projectID := jsonText(input["connectorId"]), jsonText(input["projectId"])
		runtimeType, id := jsonText(input["runtime"]), jsonText(input["runtimeId"])
		if runtimeType == "" {
			runtimeType = "codex"
		}
		if id == "" {
			id = runtimeType
		}
		_, isAP := runtimes.APDisplayName(runtimeType)
		external, title := jsonText(input["externalSessionId"]), jsonText(input["title"])
		if connector == "" || projectID == "" || !validRuntimeType(runtimeType) || len(external) > 384 || len(title) > 4096 {
			fail(c, 422, "connectorId, projectId and runtime are required")
			return
		}
		if !start && external == "" {
			fail(c, 422, "new sessions must use /sessions/create-and-start")
			return
		}
		ctx, owner := c.Request.Context(), caller(c).ID
		db := s.db.WithContext(ctx)
		var p project
		err = ownedProjects(db, owner).Take(&p, "projects.id = ? AND connector_id = ?", projectID, connector).Error
		if !s.resourceResult(c, err, "project") {
			return
		}
		if provided := jsonText(input["cwd"]); provided != "" && provided != p.WorkspacePath {
			fail(c, 422, "cwd must match the project")
			return
		}
		var runtime runtimeInstance
		if !start {
			err = db.Take(&runtime, "connector_id = ? AND runtime_id = ? AND runtime_type = ?", connector, id, runtimeType).Error
			if !s.resourceResult(c, err, "runtime") {
				return
			}
			var row session
			err = ownedSessions(db, owner).Take(&row, "sessions.connector_id = ? AND sessions.runtime_id = ? AND sessions.external_key = ?", connector, id, digest(external)).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				row, err = s.createPlatformSession(db, connector, runtimeType, id, owner, p.ID, randomToken("sess_", 16), title, external)
				if duplicate(err) {
					err = ownedSessions(db, owner).Take(&row, "sessions.connector_id = ? AND sessions.runtime_id = ? AND sessions.external_key = ?", connector, id, digest(external)).Error
				}
			}
			if s.resourceResult(c, err, "session") {
				c.JSON(200, gin.H{"session": s.presentSession(row), "connectorResult": nil})
			}
			return
		}
		clientID, content := jsonText(input["clientMessageId"]), jsonText(input["content"])
		planning, goal := input["planningIntent"], input["goalIntent"]
		if clientID == "" {
			clientID = jsonText(objectValue(planning)["operationId"])
		}
		if clientID == "" {
			clientID = jsonText(objectValue(goal)["operationId"])
		}
		if clientID == "" {
			clientID = randomToken("msg_", 16)
		}
		files, err := decodeInlineAttachments(input["attachments"])
		if err != nil {
			s.operationError(c, err, "attachment")
			return
		}
		if !operationID(clientID) || len(content) > 1_000_000 || strings.TrimSpace(content) == "" && len(files) == 0 ||
			planning != nil && goal != nil || !validCreationIntent(planning, "plan") || !validCreationIntent(goal, "goal") ||
			hasCredentialFields(input["runtimeOptions"]) {
			fail(c, 422, "invalid initial message or creation intent")
			return
		}
		if isAP {
			// Bound in-flight AP creation RPCs so bursts wait before allocating
			// sessions or consuming the Connector's pending request capacity.
			select {
			case s.apCreateSlots <- struct{}{}:
				defer func() { <-s.apCreateSlots }()
			case <-ctx.Done():
				return
			}
		}
		scope := "legacy-create|" + owner + "|" + connector + "|" + id
		var receipt operationReceipt
		var prior bool
		err = db.Transaction(func(tx *gorm.DB) error {
			var err error
			receipt, prior, err = takeOperation(tx, scope, clientID, input)
			return err
		})
		if err != nil {
			s.operationError(c, err, "session")
			return
		}
		if prior {
			sendOperationReply(c, receipt)
			return
		}
		instance, err := s.sessionRuntimeForChannel(db, owner, connector, id)
		if err == nil {
			runtime, err = s.workflowRuntime(db, owner, connector, instance)
		}
		if err == nil && runtime.RuntimeType != runtimeType {
			err = problem(422, "runtime_binding_invalid", "runtime type does not match")
		}
		if err != nil || !s.hub.Online(connector) {
			_ = db.Delete(&receipt).Error
			if err == nil {
				err = problem(409, "connector_offline", "connector is offline")
			}
			s.operationError(c, err, "runtime")
			return
		}
		row, err := s.createPlatformSession(db, connector, runtimeType, instance, owner, p.ID, randomToken("sess_", 16), title, "")
		if !s.resourceResult(c, err, "session") {
			return
		}
		refs, err := s.storeInlineFiles(ctx, row, clientID, files)
		if err != nil {
			s.operationError(c, err, "attachment")
			return
		}
		params := sessionParams(row)
		params["cwd"], params["content"], params["clientMessageId"] = p.WorkspacePath, content, clientID
		for _, key := range []string{"title", "selections", "runtimeOptions", "planningIntent", "goalIntent"} {
			if input[key] != nil {
				params[key] = input[key]
			}
		}
		if len(refs) > 0 {
			params["attachments"], params["timelineAttachments"] = refs, refs
		}
		result, err := s.deviceRPC(ctx, connector, "session.create", params, 60*time.Second)
		body := gin.H{"session": s.presentSession(row), "connectorResult": result, "attachments": refs}
		status := 200
		if err != nil || !bindingOK(row, result) ||
			isAP && (result["ok"] != false && jsonText(result["externalSessionId"]) == "" ||
				result["code"] == "agent_platform_unavailable") {
			status = 503
			body = gin.H{"detail": gin.H{"code": "outcome_unknown", "message": "Check the session before creating it again",
				"sessionId": row.ID, "platformSessionCreated": true, "resultUnknown": true, "retryable": false}}
		} else if isAP && result["ok"] == false {
			status = 422
			if result["code"] == "agent_platform_auth" || result["code"] == "agent_platform_http" {
				status = 502
			}
			body["detail"] = gin.H{"code": result["code"], "message": result["message"], "sessionId": row.ID}
		} else {
			s.bindCreatedSession(ctx, row, result)
			if db.Take(&row, "id = ?", row.ID).Error == nil {
				body["session"] = s.presentSession(row)
			}
		}
		work, cancel := writeDetached(ctx)
		defer cancel()
		if err := saveOperation(s.db.WithContext(work), &receipt, status, body); err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(status, body)
	}
}
