package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/YoungsGao/agents-anywhere-go/internal/runtimes"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxQueue = 20

type attachmentRef struct {
	FileID string `json:"fileId"`
}
type turnInput struct {
	Content        string          `json:"content"`
	Attachments    []attachmentRef `json:"attachments"`
	ClientID       string          `json:"clientMessageId"`
	ExpectedTurnID string          `json:"expectedTurnId"`
	Queue          string          `json:"queue"`
}

type queueState struct {
	SessionID string `gorm:"primaryKey"`
	Revision  int64
	Paused    bool
}

type queuedMessage struct {
	ID                 string
	SessionID          string
	ClientID           string
	Position           int
	Status             string
	Content            string
	Attachments        []byte
	InterruptRequested bool
	ErrorCode          *string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type runClaim struct {
	SessionID string `gorm:"primaryKey"`
	ClientID  string
	Status    string
	TurnID    *string
	StartedAt time.Time
	StartSeq  int64
	UpdatedAt time.Time
}

func (s *Server) registerQueueRoutes(g *gin.RouterGroup) {
	g.POST("/:session/runtime/messages", s.sendMessage)
	g.POST("/:session/runtime/interrupt", s.interruptSession)
	g.POST("/:session/runtime/open-owner", s.openCodexOwner)
	g.POST("/:session/runtime/steer", s.steerSession)
	g.GET("/:session/runtime/queue", s.getQueue)
	g.DELETE("/:session/runtime/queue", s.changeQueue("clear"))
	g.POST("/:session/runtime/queue/resume", s.changeQueue("resume"))
	g.POST("/:session/runtime/queue/pause", s.changeQueue("pause"))
	g.PUT("/:session/runtime/queue/order", s.changeQueue("reorder"))
	g.DELETE("/:session/runtime/queue/:message", s.changeQueue("delete"))
	g.PATCH("/:session/runtime/queue/:message", s.changeQueue("edit"))
	g.POST("/:session/runtime/queue/:message/retry", s.changeQueue("retry"))
	g.POST("/:session/runtime/queue/:message/send-now", s.changeQueue("now"))
}

func queueRows(db *gorm.DB, id string) (queueState, []queuedMessage, error) {
	qs := queueState{SessionID: id}
	err := db.Where("session_id = ?", id).Take(&qs).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return qs, nil, err
	}
	var rows []queuedMessage
	err = db.Where("session_id = ?", id).Order("position, created_at, id").Find(&rows).Error
	return qs, rows, err
}

func queuedBody(row session, item queuedMessage, position int) gin.H {
	var failure any
	if item.ErrorCode != nil {
		msg := "Runtime did not accept the queued message."
		if *item.ErrorCode == "queue_dispatch_unknown" {
			msg = "Delivery is unknown. Check the session before retrying."
		}
		failure = gin.H{"code": item.ErrorCode, "message": msg}
	}
	return gin.H{"messageId": item.ID, "sessionId": row.ID, "clientMessageId": item.ClientID, "content": item.Content, "attachments": json.RawMessage(item.Attachments),
		"status": item.Status, "position": position, "interruptRequested": item.InterruptRequested, "createdBy": row.UserID,
		"createdAt": iso(item.CreatedAt), "updatedAt": iso(item.UpdatedAt), "error": failure}
}

func queueBody(row session, qs queueState, items []queuedMessage) gin.H {
	views := make([]gin.H, 0, len(items))
	for i, msg := range items {
		views = append(views, queuedBody(row, msg, i+1))
	}
	return gin.H{"sessionId": row.ID, "revision": qs.Revision, "items": views, "paused": qs.Paused}
}

func (s *Server) queueView(db *gorm.DB, row session) (gin.H, error) {
	qs, msgs, err := queueRows(db, row.ID)
	if err != nil {
		return nil, err
	}
	view := queueBody(row, qs, msgs)
	return view, includeDeliveries(db, row, view)
}

func (s *Server) getQueue(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	view, err := s.queueView(s.db.WithContext(c.Request.Context()), row)
	if s.resourceResult(c, err, "session") {
		c.JSON(200, view)
	}
}

func (s *Server) publishQueue(ctx context.Context, row session) {
	view, err := s.queueView(s.db.WithContext(ctx), row)
	if err == nil {
		s.streams.liveChanged(row, "runtime.queue.updated", gin.H{"queue": view})
	}
}

func lockSession(tx *gorm.DB, row session) (session, error) {
	var actual session
	err := ownedSessions(tx, row.UserID).Where("sessions.id = ?", row.ID).Clauses(clause.Locking{Strength: "UPDATE"}).Take(&actual).Error
	return actual, err
}

func queueRevision(tx *gorm.DB, qs queueState, paused bool) error {
	if qs.Revision >= maxSequence {
		return errSequence
	}
	qs.Revision++
	qs.Paused = paused
	return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"revision", "paused"})}).Create(&qs).Error
}

func queuePolicy(row session) error {
	if !row.Takeover {
		return problem(409, "", "session is read-only until takeover is enabled")
	}
	if row.ArchivedAt != nil || row.SourceAvailability != "available" {
		return problem(409, "session_source_unavailable", "session is archived or its source is unavailable")
	}
	return nil
}

func validTurn(input turnInput) bool {
	return len(input.Content) <= 1_000_000 && len(input.Attachments) <= 10 &&
		(strings.TrimSpace(input.Content) != "" || len(input.Attachments) > 0) && (input.ClientID == "" || operationID(input.ClientID))
}

func (s *Server) freshRuntimeStatus(ctx context.Context, row session, peer *devicechannel.Peer) (string, error) {
	result, err := s.sessionRPC(ctx, row, peer, "session.state", sessionParams(row))
	if err != nil {
		return "", err
	}
	if result["state"] == nil {
		return "idle", nil
	}
	state := objectValue(result["state"])
	if state == nil || !bindingOK(row, state) {
		return "", errRuntimeReply
	}
	switch status := jsonText(state["status"]); status {
	case "idle", "pending", "running", "waiting_approval", "waiting", "blocked", "stopping", "error":
		s.storeState(row, peer, state)
		if status == "idle" {
			s.reconcileTurnClaim(ctx, row)
		}
		return status, nil
	default:
		return "", errRuntimeReply
	}
}

func (s *Server) supportedToQueue(c *gin.Context, row session, peer *devicechannel.Peer) bool {
	raw, err := s.fetchCapabilities(c.Request.Context(), row, peer)
	if err != nil {
		rpcFailure(c, err, "capabilities")
		return false
	}
	for _, entry := range s.effectiveCapabilities(row, raw)["capabilities"].([]map[string]any) {
		if entry["capabilityId"] == "session.queue" && flag(entry, "supported") && flag(entry, "available") && flag(entry, "allowed") {
			return true
		}
	}
	fail(c, 409, "session capability is unavailable: session.queue")
	return false
}

func acceptsDirectMessage(runtimeType, status string) bool {
	if status == "idle" || status == "error" {
		return true
	}
	// Agent Platform accepts text to resume a paused workflow. For other
	// runtimes, an approval still has to be answered through its own notice.
	_, platform := runtimes.APDisplayName(runtimeType)
	return platform && status == "waiting_approval"
}

func (s *Server) sendMessage(c *gin.Context) {
	var input turnInput
	if !jsonBody(c, &input) {
		return
	}
	if !validTurn(input) || (input.Queue != "" && input.Queue != "auto" && input.Queue != "never" && input.Queue != "interrupt") {
		fail(c, 422, "invalid message, attachment references, or queue mode")
		return
	}
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	if err := queuePolicy(row); err != nil {
		s.operationError(c, err, "session")
		return
	}
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	if input.ClientID == "" {
		input.ClientID = randomToken("msg_", 16)
	}
	var old operationReceipt
	err := db.Where("scope_key = ? AND operation_id = ?", digest("turn:"+row.ID), input.ClientID).Take(&old).Error
	if err == nil {
		if !sameTurn(c, old, input) {
			return
		}
		if old.Status != "complete" && s.sentInTimeline(db, row.ID, input.ClientID) {
			body := sentTurn(input.ClientID)
			if err := saveOperation(db, &old, 200, body); err != nil {
				s.databaseError(c, err)
				return
			}
			c.JSON(200, body)
		} else {
			sendOperationReply(c, old)
		}
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		s.databaseError(c, err)
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	status, err := s.freshRuntimeStatus(ctx, row, peer)
	if err != nil {
		rpcFailure(c, err, "state")
		return
	}
	_, items, err := queueRows(db, row.ID)
	if !s.resourceResult(c, err, "session") {
		return
	}
	if row.RuntimeType == "codex" && len(input.Attachments) > 0 && objectValue(s.currentLive(row).state["metadata"])["externalTextOnly"] == true {
		fail(c, 409, gin.H{"code": "external_writer", "message": "原窗口控制中，仅支持纯文本。"})
		return
	}
	busy := !acceptsDirectMessage(row.RuntimeType, status)
	if row.RuntimeType == "codex" && input.Queue == "interrupt" && busy && !s.requireTurnCapability(c, row, peer, "session.interrupt", &input.ExpectedTurnID) {
		return
	}
	if busy || len(items) > 0 {
		if input.Queue != "auto" && input.Queue != "interrupt" {
			err := problem(409, "", "session is "+status)
			if input.Queue == "never" {
				err.Code = "session_busy"
			}
			s.operationError(c, err, "session")
			return
		}
		if !s.supportedToQueue(c, row, peer) {
			return
		}
		s.enqueueMessage(c, row, peer, input, busy)
		return
	}
	if !s.requireCapability(c, row, peer, "session.send_message") {
		return
	}
	s.dispatchTurnHTTP(c, row, peer, input)
}

func sameTurn(c *gin.Context, old operationReceipt, input turnInput) bool {
	raw, _ := json.Marshal(turnFingerprint(input))
	if old.Fingerprint == digest(string(raw)) {
		return true
	}
	fail(c, 409, gin.H{"code": "operation_conflict", "message": "clientMessageId is bound to a different message"})
	return false
}

func turnFingerprint(input turnInput) any {
	refs := input.Attachments
	if refs == nil {
		refs = []attachmentRef{}
	}
	return gin.H{"content": input.Content, "attachments": refs}
}

func (s *Server) sentInTimeline(db *gorm.DB, id, messageID string) bool {
	var count int64
	err := db.Model(&timelineItem{}).Where("session_id = ? AND deleted = FALSE AND JSON_UNQUOTE(JSON_EXTRACT(body, '$.source.clientMessageId')) = ?", id, messageID).Count(&count).Error
	return err == nil && count > 0
}

func (s *Server) startTurnClaim(tx *gorm.DB, row session, input turnInput, fromQueue bool) (operationReceipt, bool, error) {
	actual, err := lockSession(tx, row)
	if err != nil {
		return operationReceipt{}, false, err
	}
	if err := queuePolicy(actual); err != nil {
		return operationReceipt{}, false, err
	}
	var instance runtimeInstance
	err = tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("runtime_id").Take(&instance, "connector_id = ? AND runtime_id = ?", row.ConnectorID, row.RuntimeID).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return operationReceipt{}, false, err
	}
	if err := s.runtimeSwitchOpen(tx, row.ConnectorID, row.RuntimeID); err != nil {
		return operationReceipt{}, false, err
	}
	receipt, prior, err := takeOperation(tx, "turn:"+row.ID, input.ClientID, turnFingerprint(input))
	if err != nil || prior {
		return receipt, prior, err
	}
	if !fromQueue {
		var queued int64
		if err := tx.Model(&queuedMessage{}).Where("session_id = ?", row.ID).Count(&queued).Error; err != nil {
			return receipt, false, err
		}
		if queued > 0 {
			return receipt, false, problem(409, "session_busy", "existing queued messages have priority")
		}
	}
	now := clock()
	claim := runClaim{SessionID: row.ID, ClientID: input.ClientID, Status: "pending", StartedAt: now, StartSeq: actual.Sequence, UpdatedAt: now}
	if err := tx.Create(&claim).Error; duplicate(err) {
		return receipt, false, problem(409, "session_busy", "a turn is still running or its outcome is unknown")
	} else if err != nil {
		return receipt, false, err
	}
	return receipt, false, beginDelivery(tx, row, input)
}

func (s *Server) dispatchTurnHTTP(c *gin.Context, row session, peer *devicechannel.Peer, input turnInput) {
	ctx := c.Request.Context()
	params, err := s.turnParams(ctx, row, input)
	if err != nil {
		s.operationError(c, err, "attachment")
		return
	}
	var receipt operationReceipt
	var prior bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		receipt, prior, err = s.startTurnClaim(tx, row, input, false)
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
	result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
	status, body := messageResult(row.RuntimeType, input.ClientID, result, rpcErr)
	if err := s.finishTurn(ctx, row, input.ClientID, receipt, status, body); err != nil {
		fail(c, 503, gin.H{"code": "outcome_unknown", "message": "Delivery receipt unavailable. Check the session before retrying."})
		return
	}
	if row.RuntimeType == "codex" {
		s.publishQueue(ctx, row)
	}
	c.JSON(status, body)
}

// Both synchronous sends and queue workers persist the same delivery receipt.
func messageResult(runtimeType, clientID string, result map[string]any, rpcErr error) (int, gin.H) {
	if result == nil && rpcErr == nil {
		rpcErr = errors.New("missing message receipt")
	}
	if rpcErr == nil && result["ok"] != false {
		result["delivery"], result["clientMessageId"] = "sent", clientID
		if runtimeType == "codex" && jsonText(result["nativeQueueId"]) != "" {
			result["delivery"] = "native_queued"
		}
	}
	if runtimeType == "codex" && result != nil && result["ok"] == false {
		switch jsonText(result["code"]) {
		case "native_queue_unconfirmed", "outcome_unknown":
			return runResult(nil, errors.New("delivery unconfirmed"))
		}
	}
	return runResult(result, rpcErr)
}

func runResult(result map[string]any, rpcErr error) (int, gin.H) {
	var remote *devicechannel.RPCError
	switch {
	case errors.As(rpcErr, &remote) && remote.Code != "rpc_forward_failed":
		return 502, gin.H{"detail": gin.H{"code": remote.Code, "message": remote.Message}}
	case rpcErr != nil:
		return 503, gin.H{"detail": gin.H{"code": "outcome_unknown", "message": "Check the Runtime and Timeline before retrying.", "queryBeforeRetry": true}}
	case result["ok"] == false:
		code := jsonText(result["code"])
		if code == "" {
			code = "runtime_operation_failed"
		}
		return 409, gin.H{"detail": gin.H{"code": code, "message": result["message"]}}
	default:
		return 200, gin.H{"ok": true, "result": result, "error": nil}
	}
}

func sentTurn(id string) gin.H {
	return gin.H{"ok": true, "result": gin.H{"delivery": "sent", "clientMessageId": id}, "error": nil}
}

func (s *Server) reconcileTurnClaim(parent context.Context, row session) {
	ctx, cancel := writeDetached(parent)
	defer cancel()
	_ = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockSession(tx, row); err != nil {
			return err
		}
		var claim runClaim
		err := tx.Take(&claim, "session_id = ?", row.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var latest session
		if err := tx.Select("latest_turn_end_seq").Take(&latest, "id = ?", row.ID).Error; err != nil {
			return err
		}
		if claim.Status == "accepted" && latest.LatestTurnEndSeq > claim.StartSeq {
			return tx.Delete(&claim).Error
		}
		if claim.Status == "pending" && claim.UpdatedAt.After(clock().Add(-120*time.Second)) {
			return nil
		}
		if claim.Status == "accepted" || !s.sentInTimeline(tx, row.ID, claim.ClientID) {
			return nil
		}
		var receipt operationReceipt
		if err := tx.Take(&receipt, "scope_key = ? AND operation_id = ?", digest("turn:"+row.ID), claim.ClientID).Error; err != nil {
			return err
		}
		if err := saveOperation(tx, &receipt, 200, sentTurn(claim.ClientID)); err != nil {
			return err
		}
		if err := s.recordUsage(tx, row, "message_sent", claim.ClientID, ""); err != nil {
			return err
		}
		return tx.Delete(&claim).Error
	})
}

func (s *Server) finishTurn(parent context.Context, row session, clientID string, receipt operationReceipt, code int, body gin.H) error {
	ctx, cancel := writeDetached(parent)
	defer cancel()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockSession(tx, row); err != nil {
			return err
		}
		if code != 503 {
			if err := saveOperation(tx, &receipt, code, body); err != nil {
				return err
			}
		}
		if err := finishDelivery(tx, row, clientID, code, body); err != nil {
			return err
		}
		claim := tx.Model(&runClaim{}).Where("session_id = ? AND client_id = ?", row.ID, clientID)
		if code != 200 && code != 503 {
			return claim.Delete(&runClaim{}).Error
		}
		status := "accepted"
		if code == 503 {
			status = "unknown"
		}
		var turnID any
		result, _ := body["result"].(map[string]any)
		// A native queue receipt only transfers delivery to the desktop owner.
		// There may be no turn/end event until that owner opens the submission.
		if code == 200 && result["delivery"] == "native_queued" {
			if err := s.recordUsage(tx, row, "message_sent", clientID, ""); err != nil {
				return err
			}
			return claim.Delete(&runClaim{}).Error
		}
		if id := jsonText(result["turnId"]); id != "" && len(id) <= 190 {
			turnID = id
		}
		if err := claim.UpdateColumns(map[string]any{"status": status, "turn_id": turnID, "updated_at": clock()}).Error; err != nil {
			return err
		}
		if code == 200 {
			return s.recordUsage(tx, row, "message_sent", clientID, "")
		}
		return nil
	})
	return err
}

func (s *Server) turnParams(ctx context.Context, row session, input turnInput) (map[string]any, error) {
	params := sessionParams(row)
	params["content"], params["clientMessageId"] = input.Content, input.ClientID
	if row.Cwd != nil {
		params["cwd"] = *row.Cwd
	}
	files, err := s.messageAttachments(ctx, row, input.Attachments)
	if err != nil {
		return nil, err
	}
	if len(files) > 0 {
		params["attachments"], params["timelineAttachments"] = files, files
	}
	return params, nil
}

// Opening the original desktop window is navigation, never an interrupt.
// The client cannot supply an arbitrary command, URL or destination thread.
func (s *Server) openCodexOwner(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	if row.RuntimeType != "codex" || !row.Takeover || row.ArchivedAt != nil || ptrText(row.ExternalSessionID) == "" {
		fail(c, 409, "Codex desktop handoff unavailable")
		return
	}
	var input struct {
		Expected string `json:"expectedTurnId"`
	}
	if !jsonBody(c, &input) {
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	caps, err := s.fetchCapabilities(c.Request.Context(), row, peer)
	if err != nil {
		rpcFailure(c, err, "capabilities")
		return
	}
	control := objectValue(objectValue(caps["metadata"])["control"])
	if input.Expected == "" || controlTurn(caps) != input.Expected || jsonText(control["owner"]) != "external" ||
		jsonText(control["threadId"]) != ptrText(row.ExternalSessionID) || control["interrupt"] != false {
		fail(c, 409, gin.H{"code": "turn_changed", "message": "回合或控制窗口已变化，请刷新后再操作。"})
		return
	}
	params := sessionParams(row)
	params["command"] = "open-in-codex-app"
	result, err := s.sessionRPC(c.Request.Context(), row, peer, "session.command.execute", params)
	if err != nil || result["ok"] == false {
		status, body := runResult(result, err)
		c.JSON(status, body)
		return
	}
	if result["ok"] != true || jsonText(result["command"]) != "open-in-codex-app" {
		fail(c, 502, "Codex desktop did not confirm navigation")
		return
	}
	c.Status(204)
}

func (s *Server) interruptSession(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	var input turnInput
	if c.Request.ContentLength != 0 && !jsonBody(c, &input) {
		return
	}
	if !s.requireTurnCapability(c, row, peer, "session.interrupt", &input.ExpectedTurnID) {
		return
	}
	params := sessionParams(row)
	if row.RuntimeType == "codex" && input.ExpectedTurnID != "" {
		params["expectedTurnId"] = input.ExpectedTurnID
	}
	result, err := s.sessionRPC(c.Request.Context(), row, peer, "session.interrupt", params)
	status, body := runResult(result, err)
	c.JSON(status, body)
}

func (s *Server) steerSession(c *gin.Context) {
	var input turnInput
	if !jsonBody(c, &input) {
		return
	}
	if !validTurn(input) {
		fail(c, 422, "invalid message")
		return
	}
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if !s.requireTurnCapability(c, row, peer, "session.steer", &input.ExpectedTurnID) {
		return
	}
	params, err := s.turnParams(c.Request.Context(), row, input)
	if err != nil {
		s.operationError(c, err, "attachment")
		return
	}
	if row.RuntimeType == "codex" && input.ExpectedTurnID != "" {
		params["expectedTurnId"] = input.ExpectedTurnID
	}
	delete(params, "cwd")
	result, err := s.sessionRPC(c.Request.Context(), row, peer, "session.steer", params)
	status, body := runResult(result, err)
	c.JSON(status, body)
}

func (s *Server) enqueueMessage(c *gin.Context, row session, peer *devicechannel.Peer, input turnInput, busy bool) {
	ctx := c.Request.Context()
	files, err := s.queueAttachments(ctx, row, input.Attachments)
	if err != nil {
		s.operationError(c, err, "attachment")
		return
	}
	wire, _ := json.Marshal(files)
	var item queuedMessage
	var queue gin.H
	var where gin.H
	created := false
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := lockSession(tx, row)
		if err != nil {
			return err
		}
		if err := queuePolicy(current); err != nil {
			return err
		}
		qs, items, err := queueRows(tx, row.ID)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(items, func(msg queuedMessage) bool { return msg.ClientID == input.ClientID })
		if index >= 0 {
			item = items[index]
			oldFiles, _ := decodeQueueRefs(item.Attachments)
			if item.Content != input.Content || !slices.Equal(oldFiles, input.Attachments) {
				return problem(409, "operation_conflict", "clientMessageId is bound to a different queued message")
			}
			where = queuedBody(row, item, index+1)
			queue = queueBody(row, qs, items)
			return includeDeliveries(tx, row, queue)
		}
		if len(items) >= maxQueue {
			return problem(409, "queue_full", "session queue is full")
		}
		position := len(items)
		if input.Queue == "interrupt" {
			position = 0
			if len(items) > 0 && items[0].Status == "sending" {
				position = 1
			}
		}
		now := clock()
		item = queuedMessage{ID: randomToken("qmsg_", 12), SessionID: row.ID, ClientID: input.ClientID, Position: position + 1,
			Status: "queued", Content: input.Content, Attachments: wire, InterruptRequested: input.Queue == "interrupt", CreatedAt: now, UpdatedAt: now}
		if err := tx.Create(&item).Error; err != nil {
			return err
		}
		items = slices.Insert(items, position, item)
		if err := writeQueueOrder(tx, items); err != nil {
			return err
		}
		if err := queueRevision(tx, qs, qs.Paused); err != nil {
			return err
		}
		qs.Revision++
		where = queuedBody(row, item, position+1)
		queue = queueBody(row, qs, items)
		created = true
		return includeDeliveries(tx, row, queue)
	})
	if err != nil {
		s.operationError(c, err, "session")
		return
	}
	if created {
		s.streams.liveChanged(row, "runtime.queue.updated", gin.H{"queue": queue})
		if busy && input.Queue == "interrupt" {
			s.interruptForQueue(row, peer, input.ExpectedTurnID)
		}
		s.wakeQueue(row.ID)
	}
	rpcResult(c, true, gin.H{"delivery": "queued", "item": where, "queuePosition": where["position"], "queue": queue}, "", "")
}

func writeQueueOrder(tx *gorm.DB, items []queuedMessage) error {
	for i := range items {
		if items[i].Position == i+1 {
			continue
		}
		if err := tx.Model(&items[i]).UpdateColumn("position", i+1).Error; err != nil {
			return err
		}
	}
	return nil
}

func decodeQueueRefs(raw []byte) ([]attachmentRef, error) {
	var refs []attachmentRef
	err := json.Unmarshal(raw, &refs)
	return refs, err
}

func (s *Server) changeQueue(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		if !row.Takeover {
			fail(c, 409, "session is read-only until takeover is enabled")
			return
		}
		var order struct {
			MessageIDs []string `json:"messageIds"`
		}
		var edit struct {
			Content     *string          `json:"content"`
			Attachments *[]attachmentRef `json:"attachments"`
		}
		ctx := c.Request.Context()
		var editFiles []byte
		var target turnInput
		switch action {
		case "now":
			if c.Request.ContentLength != 0 && !jsonBody(c, &target) {
				return
			}
			if row.RuntimeType == "codex" && target.ExpectedTurnID != "" && !s.requireTurnCapability(c, row, s.hub.OnlinePeer(row.ConnectorID), "session.interrupt", &target.ExpectedTurnID) {
				return
			}
		case "reorder":
			if !jsonBody(c, &order) {
				return
			}
		case "edit":
			if !jsonBody(c, &edit) {
				return
			}
			if edit.Attachments != nil {
				files, err := s.queueAttachments(ctx, row, *edit.Attachments)
				if err != nil {
					s.operationError(c, err, "attachment")
					return
				}
				editFiles, _ = json.Marshal(files)
			}
		}
		id := c.Param("message")
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			current, err := lockSession(tx, row)
			if err != nil {
				return err
			}
			if !current.Takeover {
				return problem(409, "", "takeover is required")
			}
			qs, items, err := queueRows(tx, row.ID)
			if err != nil {
				return err
			}
			paused := qs.Paused
			if id == "" {
				switch action {
				case "resume":
					paused = false
				case "pause":
					paused = true
				case "clear":
					if err := tx.Where("session_id = ? AND status <> 'sending'", row.ID).Delete(&queuedMessage{}).Error; err != nil {
						return err
					}
				case "reorder":
					reordered, err := reorderQueue(items, order.MessageIDs)
					if err != nil {
						return err
					}
					if err := writeQueueOrder(tx, reordered); err != nil {
						return err
					}
				}
				return queueRevision(tx, qs, paused)
			}
			index := slices.IndexFunc(items, func(item queuedMessage) bool { return item.ID == id })
			if index < 0 {
				return problem(404, "queue_item_not_found", "queue item not found")
			}
			item := &items[index]
			if item.Status == "sending" {
				return problem(409, "queue_item_sending", "queue item is currently being sent")
			}
			switch action {
			case "delete":
				if err := tx.Delete(item).Error; err != nil {
					return err
				}
				items = slices.Delete(items, index, index+1)
				if err := writeQueueOrder(tx, items); err != nil {
					return err
				}
			case "edit":
				content, files := item.Content, item.Attachments
				if edit.Content != nil {
					content = *edit.Content
				}
				if edit.Attachments != nil {
					files = editFiles
				}
				refs, _ := decodeQueueRefs(files)
				if !validTurn(turnInput{Content: content, Attachments: refs}) {
					return problem(422, "invalid_message", "invalid queued message")
				}
				if err := tx.Model(item).UpdateColumns(map[string]any{"content": content, "attachments": files, "updated_at": clock()}).Error; err != nil {
					return err
				}
			case "retry", "now":
				if deliveryConfirmed(tx, row.ID, item.ClientID) || s.sentInTimeline(tx, row.ID, item.ClientID) {
					return problem(409, "message_already_delivered", "message already appears on the Timeline")
				}
				if ptrText(item.ErrorCode) == "queue_dispatch_unknown" {
					return problem(409, "queue_dispatch_unknown", "delivery is still unconfirmed. Check the Timeline before proceeding")
				}
				if err := tx.Where("session_id=? AND client_id=? AND status='failed'", row.ID, item.ClientID).Delete(&messageDelivery{}).Error; err != nil {
					return err
				}
				if err := tx.Where("scope_key = ? AND operation_id = ?", digest("turn:"+row.ID), item.ClientID).Delete(&operationReceipt{}).Error; err != nil {
					return err
				}
				if err := tx.Where("session_id = ? AND client_id = ?", row.ID, item.ClientID).Delete(&runClaim{}).Error; err != nil {
					return err
				}
				paused = false
				if err := tx.Model(item).UpdateColumns(map[string]any{"status": "queued", "error_code": nil, "interrupt_requested": action == "now", "updated_at": clock()}).Error; err != nil {
					return err
				}
				if action == "now" {
					next := 0
					if items[0].Status == "sending" {
						next = 1
					}
					selected := *item
					items = slices.Delete(items, index, index+1)
					items = slices.Insert(items, next, selected)
					if err := writeQueueOrder(tx, items); err != nil {
						return err
					}
				}
			}
			return queueRevision(tx, qs, paused)
		})
		if err != nil {
			s.operationError(c, err, "session")
			return
		}
		view, err := s.queueView(s.db.WithContext(ctx), row)
		if !s.resourceResult(c, err, "session") {
			return
		}
		s.streams.liveChanged(row, "runtime.queue.updated", gin.H{"queue": view})
		if action == "now" {
			s.interruptForQueue(row, s.hub.OnlinePeer(row.ConnectorID), target.ExpectedTurnID)
		}
		s.wakeQueue(row.ID)
		c.JSON(200, view)
	}
}

func reorderQueue(items []queuedMessage, ids []string) ([]queuedMessage, error) {
	invalid := problem(422, "queue_order_mismatch", "messageIds must contain every queue item exactly once")
	if len(ids) != len(items) || len(ids) == 0 {
		return nil, invalid
	}
	result := make([]queuedMessage, 0, len(items))
	seen := map[string]bool{}
	for _, id := range ids {
		index := slices.IndexFunc(items, func(item queuedMessage) bool { return item.ID == id })
		if index < 0 || seen[id] || (items[index].Status == "sending" && len(result) != 0) {
			return nil, invalid
		}
		result = append(result, items[index])
		seen[id] = true
	}
	return result, nil
}

func (s *Server) interruptForQueue(row session, peer *devicechannel.Peer, expected string) {
	if peer == nil {
		return
	}
	s.startWorker(func() {
		ctx, cancel := context.WithTimeout(s.workerCtx, 5*time.Second)
		defer cancel()
		status, err := s.freshRuntimeStatus(ctx, row, peer)
		if err == nil && status != "idle" && status != "error" && status != "stopping" {
			caps, err := s.fetchCapabilities(ctx, row, peer)
			if err != nil {
				return
			}
			for _, cap := range s.effectiveCapabilities(row, caps)["capabilities"].([]map[string]any) {
				if cap["capabilityId"] == "session.interrupt" && flag(cap, "supported") && flag(cap, "available") && flag(cap, "allowed") {
					params := sessionParams(row)
					if row.RuntimeType == "codex" {
						if controlTurn(caps) != expected {
							return
						}
						if expected != "" {
							params["expectedTurnId"] = expected
						}
					}
					_, _ = s.sessionRPC(ctx, row, peer, "session.interrupt", params)
					return
				}
			}
		}
	})
}
