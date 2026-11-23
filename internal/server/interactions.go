package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type interactionReceipt struct {
	SessionID string `gorm:"primaryKey"`
	NoticeID  string `gorm:"primaryKey"`
	Revision  int64  `gorm:"primaryKey"`
	Status    string
	CreatedAt time.Time
}

var errNoticePolicy = errors.New("session is not available for interaction")

func rpcResult(c *gin.Context, ok bool, result any, code, message string) {
	var failure any
	if !ok {
		failure = gin.H{"code": code, "message": message}
	}
	c.JSON(200, gin.H{"ok": ok, "result": result, "error": failure})
}

func noticeGone(c *gin.Context) {
	rpcResult(c, false, nil, "notice_not_found", "runtime notice is no longer open")
}

func (s *Server) respondNotice(c *gin.Context) {
	var input struct {
		ActionID string          `json:"actionId"`
		Input    json.RawMessage `json:"input"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.ActionID == "" || len(input.ActionID) > 190 {
		fail(c, 422, "actionId is required")
		return
	}
	userInput := map[string]any{}
	if len(input.Input) > 0 && string(input.Input) != "null" {
		var err error
		userInput, err = decodeObject(input.Input)
		if err != nil {
			fail(c, 422, "input must be an object")
			return
		}
	}
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if !s.requireCapability(c, row, peer, approvalCapability) {
		return
	}
	notices, err := s.fetchNotices(ctx, row, peer)
	if err != nil {
		rpcFailure(c, err, "notices")
		return
	}
	id := c.Param("notice")
	var notice map[string]any
	for _, entry := range notices {
		if jsonText(entry["noticeId"]) == id {
			notice = entry
			break
		}
	}
	if jsonText(notice["status"]) != "open" {
		noticeGone(c)
		return
	}
	if expires := jsonText(notice["expiresAt"]); expires != "" {
		at, err := parseTimestamp(expires)
		if err != nil || !at.After(clock()) {
			noticeGone(c)
			return
		}
	}
	actions, _ := notice["actions"].([]any)
	var action map[string]any
	for _, entry := range actions {
		candidate := objectValue(entry)
		if jsonText(candidate["actionId"]) == input.ActionID {
			action = candidate
			break
		}
	}
	if action == nil {
		fail(c, 422, "actionId is not offered by this notice")
		return
	}
	if objectValue(action["input"])["required"] == true && len(userInput) == 0 {
		fail(c, 422, "this action requires input")
		return
	}
	contextFields := objectValue(notice["context"])
	merged := maps.Clone(userInput)
	maps.Copy(merged, contextFields)
	// The Runtime supplies the target of an approval. Answers may extend
	// the context, while the authenticated notice controls the routing IDs.
	for key, value := range userInput {
		switch key {
		case "approvalSource", "approvalId", "requestId", "interactionId", "noticeId", "sessionId", "runtimeId":
			if _, provided := contextFields[key]; !provided {
				delete(merged, key)
			}
		default:
			merged[key] = value
		}
	}
	revision := valueNumber(notice["revision"])
	if revision < 1 || revision > maxSequence {
		rpcFailure(c, errRuntimeReply, "notices")
		return
	}
	receipt := interactionReceipt{row.ID, id, revision, "pending", clock()}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var latest session
		err := ownedSessions(tx, row.UserID).Where("sessions.id = ?", row.ID).
			Clauses(clause.Locking{Strength: "UPDATE"}).Take(&latest).Error
		if err != nil {
			return err
		}
		if !latest.Takeover || latest.ArchivedAt != nil || latest.SourceAvailability != "available" {
			return errNoticePolicy
		}
		return tx.Create(&receipt).Error
	})
	if duplicate(err) {
		fail(c, 409, gin.H{"code": "conflict", "message": "this notice revision already has a reply or an outstanding attempt"})
		return
	}
	if errors.Is(err, errNoticePolicy) {
		fail(c, 409, err.Error())
		return
	}
	if !s.resourceResult(c, err, "session") {
		return
	}

	params := sessionParams(row)
	params["noticeId"], params["actionId"], params["inputData"] = id, input.ActionID, merged
	result, rpcErr := s.sessionRPC(ctx, row, peer, "interaction.respond", params)
	status := "resolved"
	if rpcErr != nil {
		status = "unknown"
	}
	if result["ok"] == false {
		status = "rejected"
	}
	// Keep an attempt after ambiguous delivery. A reconnect or retry must
	// read a new notice revision before issuing another side effect.
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var remote *devicechannel.RPCError
	code := ""
	if errors.As(rpcErr, &remote) {
		code = remote.Code
	} else if result["ok"] == false {
		code = jsonText(result["code"])
	}
	var persistErr error
	db := s.db.WithContext(persist)
	switch code {
	case "invalid_input", "invalid_params", "invalid_action":
		persistErr = db.Delete(&receipt).Error
	default:
		persistErr = db.Model(&receipt).UpdateColumn("status", status).Error
	}
	if persistErr != nil {
		s.log.Warn("interaction receipt status update failed", "sessionId", row.ID)
	}
	if errors.As(rpcErr, &remote) {
		switch remote.Code {
		case "not_found", "notice_not_found", "interaction_not_found", "request_not_found", "approval_not_found":
			rpcResult(c, false, nil, remote.Code, remote.Message)
			return
		case "conflict":
			fail(c, 409, gin.H{"code": remote.Code, "message": remote.Message})
			return
		}
	}
	if rpcErr != nil {
		rpcFailure(c, rpcErr, "interaction")
		return
	}
	if result["ok"] == false {
		code, message := jsonText(result["code"]), jsonText(result["message"])
		if code == "" {
			code = "runtime_operation_failed"
		}
		if message == "" {
			message = "Runtime 未接受该回答。"
		}
		rpcResult(c, false, result, code, message)
		return
	}
	if objectValue(contextFields["approvalSource"]) != nil {
		s.recordApprovalNotice(persist, row, notice)
		var duration *int64
		if at, err := parseTimestamp(jsonText(notice["createdAt"])); err == nil && at != nil && at.Before(clock()) {
			elapsed := clock().Sub(*at).Milliseconds()
			duration = &elapsed
		}
		s.usageObservation(persist, row, "approval_resolved", id, "resolved", duration)
	}
	s.updateLive(row, peer, func(p *liveParts) bool {
		p.notices = maps.Clone(p.notices)
		if valueNumber(p.notices[id]["revision"]) <= revision {
			delete(p.notices, id)
		}
		return true
	})
	s.streams.liveChanged(row, "runtime.notice.snapshot", gin.H{"notices": s.currentLive(row).noticeList()})
	rpcResult(c, true, result, "", "")
}
