package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ticketTTL     = 60 * time.Second
	recoveryLimit = 250
)

type eventEnvelope struct {
	Version   string `json:"protocolVersion"`
	EventID   string `json:"eventId"`
	Sequence  int64  `json:"sequence"`
	Cursor    string `json:"cursor"`
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	EmittedAt string `json:"emittedAt"`
	Payload   gin.H  `json:"payload"`
}

func cursorText(seq int64) string { return "seq:" + strconv.FormatInt(seq, 10) }

func parseEventCursor(value string) (int64, error) {
	raw, ok := strings.CutPrefix(value, "seq:")
	if !ok || raw == "" || len(raw) > 1 && raw[0] == '0' {
		return 0, errors.New("invalid event cursor")
	}
	for _, digit := range raw {
		if digit < '0' || digit > '9' {
			return 0, errors.New("invalid event cursor")
		}
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seq > maxSequence {
		return 0, errors.New("event cursor exceeds the protocol limit")
	}
	return seq, nil
}

func sessionEvent(id string, seq int64, kind string, payload gin.H) eventEnvelope {
	identity, _ := json.Marshal([]any{kind, payload})
	return eventEnvelope{"1.0", fmt.Sprintf("evt_%d_%s", seq, digest(string(identity))[:12]), seq, cursorText(seq), kind, id, nowISO(), payload}
}

type streamHub struct {
	mu          sync.Mutex
	topics      map[string]map[*subscription]struct{}
	done        chan struct{}
	broadcast   func([]byte)
	onOverflow  func()
	subscribers int
}

type streamSignal struct {
	Topic   string
	Reset   int64
	Event   *eventEnvelope
	Refetch bool
}

type subscription struct {
	wake      chan struct{}
	fullReset int64
	live      []eventEnvelope
	overflow  bool
	buffered  int
}

func newStreamHub() *streamHub {
	return &streamHub{topics: make(map[string]map[*subscription]struct{}), done: make(chan struct{})}
}

func (h *streamHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.done:
	default:
		close(h.done)
	}
}

func (h *streamHub) subscribe(topic string) (*subscription, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.done:
		return nil, func() {}
	default:
	}
	if h.subscribers >= 1024 || len(h.topics[topic]) >= 128 {
		return nil, func() {}
	}
	if h.topics[topic] == nil {
		h.topics[topic] = make(map[*subscription]struct{})
	}
	sub := &subscription{wake: make(chan struct{}, 1)}
	h.topics[topic][sub] = struct{}{}
	h.subscribers++
	return sub, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, exists := h.topics[topic][sub]; exists {
			delete(h.topics[topic], sub)
			h.subscribers--
		}
		if len(h.topics[topic]) == 0 {
			delete(h.topics, topic)
		}
	}
}

func (h *streamHub) subscriptionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.subscribers
}

func (h *streamHub) notify(topic string, reset int64, event *eventEnvelope) {
	size, refetch := liveSignalSize(event)
	if refetch {
		event = nil
	}
	h.notifyLocal(topic, reset, event, size, refetch)
	if h.broadcast != nil {
		if raw, err := json.Marshal(streamSignal{Topic: topic, Reset: reset, Event: event, Refetch: refetch}); err == nil {
			h.broadcast(raw)
		}
	}
}

func (h *streamHub) remoteSignal(raw []byte) {
	var data streamSignal
	if json.Unmarshal(raw, &data) == nil && (strings.HasPrefix(data.Topic, "session:") || strings.HasPrefix(data.Topic, "team:") || strings.HasPrefix(data.Topic, "dashboard:")) {
		h.notifyLocal(data.Topic, data.Reset, data.Event, len(raw), data.Refetch)
	}
}

const liveBufferBytes = 1 << 20

func liveSignalSize(event *eventEnvelope) (int, bool) {
	if event == nil {
		return 0, false
	}
	raw, err := json.Marshal(event)
	return len(raw), err != nil || len(raw) > liveBufferBytes
}

func (h *streamHub) notifyLocal(topic string, reset int64, event *eventEnvelope, size int, refetch bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.topics[topic] {
		if reset > sub.fullReset {
			sub.fullReset = reset
		}
		if !sub.overflow {
			if refetch || event != nil && (len(sub.live) >= 32 || sub.buffered+size > liveBufferBytes) {
				sub.live = nil
				sub.buffered = 0
				sub.overflow = true
				if h.onOverflow != nil {
					h.onOverflow()
				}
			} else if event != nil {
				sub.live = append(sub.live, *event)
				sub.buffered += size
			}
		}
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

func (h *streamHub) pending(sub *subscription) (int64, []eventEnvelope, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reset, events, overflow := sub.fullReset, sub.live, sub.overflow
	sub.fullReset, sub.live, sub.overflow = 0, nil, false
	sub.buffered = 0
	return reset, events, overflow
}

func (h *streamHub) signal(topic string) { h.notify(topic, 0, nil) }

func (h *streamHub) subscribedSessions() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0)
	for topic := range h.topics {
		if id, ok := strings.CutPrefix(topic, "session:"); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// Tool waiters need turn and state boundaries, not every token in the timeline.
func (h *streamHub) wakeWaiters(id string) {
	h.notifyLocal("wait:"+id, 0, nil, 0, false)
}

func (h *streamHub) sessionChanged(row session) {
	h.wakeWaiters(row.ID)
	h.signal("session:" + row.ID)
	h.signal("dashboard:" + row.UserID)
}

func (h *streamHub) timelineChanged(row session, whole bool) {
	var reset int64
	if whole {
		reset = row.ResetSeq
	}
	h.notify("session:"+row.ID, reset, nil)
	h.signal("dashboard:" + row.UserID)
}

func (h *streamHub) liveChanged(row session, kind string, payload gin.H) {
	event := sessionEvent(row.ID, row.Sequence, kind, payload)
	h.notify("session:"+row.ID, 0, &event)
	if kind == "runtime.state.updated" {
		h.wakeWaiters(row.ID)
		h.signal("dashboard:" + row.UserID)
	}
}

type wsTicket struct {
	TokenHash string `gorm:"primaryKey"`
	UserID    string
	ClientID  string
	Scope     string
	ExpiresAt time.Time
}

func (s *Server) wsTicket(c *gin.Context) {
	noCache(c)
	var input struct {
		ClientID string `json:"clientId"`
		Scope    struct {
			SessionID *string `json:"sessionId"`
			Dashboard bool    `json:"dashboard"`
		} `json:"scope"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.ClientID == "" || len(input.ClientID) > 190 || (input.Scope.SessionID != nil) == input.Scope.Dashboard {
		fail(c, 422, "clientId and exactly one WebSocket ticket scope are required")
		return
	}
	owner := caller(c).ID
	scope := "dashboard"
	db := s.db.WithContext(c.Request.Context())
	if input.Scope.SessionID != nil {
		var row session
		err := ownedSessions(db, owner).Where("sessions.id = ?", *input.Scope.SessionID).Select("sessions.id").Take(&row).Error
		if !s.resourceResult(c, err, "session") {
			return
		}
		scope = "session:" + row.ID
	}
	token := randomToken("wst_", 32)
	ticket := wsTicket{digest(token), owner, input.ClientID, scope, clock().Add(ticketTTL)}
	var err error
	if s.redis != nil {
		wire, _ := json.Marshal(ticket)
		err = s.redis.PutTicket(c.Request.Context(), ticket.TokenHash, wire, ticketTTL)
	} else {
		err = db.Create(&ticket).Error
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, gin.H{"ticket": token, "expiresAt": iso(ticket.ExpiresAt), "serverTime": nowISO()})
}

var errTicket = errors.New("invalid websocket ticket")

func (s *Server) consumeTicket(ctx context.Context, token, scope string) (wsTicket, error) {
	var row wsTicket
	if token == "" {
		return row, errTicket
	}
	if s.redis != nil {
		wire, err := s.redis.PopTicket(ctx, digest(token))
		if err != nil {
			return row, err
		}
		if len(wire) == 0 || json.Unmarshal(wire, &row) != nil || row.Scope != scope || !row.ExpiresAt.After(clock()) {
			return row, errTicket
		}
		var u user
		err = s.db.WithContext(ctx).Where("id = ? AND disabled = FALSE", row.UserID).Select("id").Take(&u).Error
		return row, err
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("token_hash = ? AND expires_at > ?", digest(token), clock()).Take(&row).Error
		if err != nil {
			return err
		}
		var u user
		if err := tx.Where("id = ? AND disabled = FALSE", row.UserID).Select("id").Take(&u).Error; err != nil {
			return err
		}
		return tx.Delete(&row).Error
	})
	if err == nil && row.Scope != scope {
		return row, errTicket
	}
	return row, err
}

type recoveryResponse struct {
	Events           []eventEnvelope `json:"events"`
	NextCursor       string          `json:"nextCursor"`
	SnapshotRequired bool            `json:"snapshotRequired"`
	ServerTime       string          `json:"serverTime"`
}

func (s *Server) recoverSession(ctx context.Context, owner, id string, after int64, alwaysMeta bool) (session, recoveryResponse, error) {
	var row session
	result := recoveryResponse{Events: make([]eventEnvelope, 0), ServerTime: nowISO()}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := ownedSessions(tx, owner).Where("sessions.id = ?", id).Take(&row).Error; err != nil {
			return err
		}
		result.NextCursor = cursorText(row.Sequence)
		if after > row.Sequence || after < row.ResetSeq {
			result.SnapshotRequired = true
			return nil
		}
		items, more, err := timelinePage(tx, id, "changes", after, 0, recoveryLimit)
		if err != nil {
			return err
		}
		if more {
			result.SnapshotRequired = true
			return nil
		}
		size := 0
		for _, item := range items {
			size += len(item.Body)
			if size > maxBody {
				result.Events = nil
				result.SnapshotRequired = true
				break
			}
			kind := "timeline.item_created"
			if item.Revision > 1 {
				kind = "timeline.item_updated"
			}
			result.Events = append(result.Events, sessionEvent(id, item.UpdatedSeq, kind, gin.H{"item": timelineBody(item)}))
		}
		if result.SnapshotRequired {
			result.Events = make([]eventEnvelope, 0)
			return nil
		}
		if row.MetaSeq > after || alwaysMeta {
			seq := row.MetaSeq
			if seq < after {
				seq = after
			}
			result.Events = append(result.Events, sessionEvent(id, seq, "session.meta.updated", gin.H{"session": s.presentSession(row)}))
			result.Events = append(result.Events, sessionEvent(id, seq, "runtime.capability.updated",
				gin.H{"capabilitySet": s.effectiveCapabilities(row, s.currentLive(row).capabilities)}))
		}
		if alwaysMeta {
			result.Events, err = appendQueueEvent(s, tx, row, result.Events)
			if err != nil {
				return err
			}
			for _, kind := range []string{"goal", "planning"} {
				view, err := s.projectionView(tx, row, kind)
				if err != nil {
					return err
				}
				if view["freshness"] != "unknown" {
					result.Events = append(result.Events, sessionEvent(id, row.Sequence, kind+".state.updated", gin.H{"state": view}))
				}
			}
		}
		return nil
	}, readSnapshot)
	return row, result, err
}

func (s *Server) sessionEvents(c *gin.Context) {
	if strings.Contains(c.GetHeader("Accept"), "text/event-stream") {
		s.sessionSSE(c)
		return
	}
	after, err := parseEventCursor(c.DefaultQuery("after", "seq:0"))
	if err != nil {
		fail(c, 422, err.Error())
		return
	}
	_, result, err := s.recoverSession(c.Request.Context(), caller(c).ID, c.Param("session"), after, true)
	if s.resourceResult(c, err, "session") {
		c.JSON(200, result)
	}
}

func (s *Server) snapshotRows(ctx context.Context, owner, id string, limit int64) (session, []timelineItem, bool, error) {
	var row session
	var items []timelineItem
	var more bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := ownedSessions(tx, owner).Where("sessions.id = ?", id).Take(&row).Error
		if err != nil {
			return err
		}
		items, more, err = timelinePage(tx, id, "latest", 0, 0, limit)
		return err
	}, readSnapshot)
	return row, items, more, err
}

func (s *Server) sessionSnapshot(c *gin.Context) {
	limit, ok := intParam(c, "limit", 100, 1, 500)
	if !ok {
		return
	}
	row, items, more, err := s.snapshotRows(c.Request.Context(), caller(c).ID, c.Param("session"), limit)
	if !s.resourceResult(c, err, "session") {
		return
	}
	live := s.snapshotLive(c.Request.Context(), row)
	queue, err := s.queueView(s.db.WithContext(c.Request.Context()), row)
	if !s.resourceResult(c, err, "session") {
		return
	}
	goal, err := s.projectionView(s.db.WithContext(c.Request.Context()), row, "goal")
	if !s.resourceResult(c, err, "session") {
		return
	}
	s.recordSessionView(c.Request.Context(), row)
	c.JSON(200, gin.H{"session": s.presentSession(row), "state": live.state, "timeline": gin.H{
		"items": timelineViews(items), "nextSeq": row.Sequence, "hasMore": more},
		"notices": live.noticeList(), "approvals": []any{}, "runtimeCapabilities": emptyCapabilities(live.capabilities),
		"effectiveCapabilities": s.effectiveCapabilities(row, live.capabilities), "catalogs": live.catalogViews(),
		"goalState": goal, "queue": queue, "eventCursor": cursorText(row.Sequence), "serverTime": nowISO()})
}

func writeWS(ws *websocket.Conn, message any) error {
	if err := ws.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	return ws.WriteJSON(message)
}

func (s *Server) runClientSocket(ctx context.Context, ws *websocket.Conn, sub *subscription, update func() error) {
	defer ws.Close()
	ws.SetReadLimit(4096)
	_ = ws.SetReadDeadline(time.Now().Add(45 * time.Second))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(45 * time.Second)) })
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-closed:
			return
		case <-s.streams.done:
			return
		case <-sub.wake:
			if err := update(); err != nil {
				return
			}
		case <-heartbeat.C:
			if s.redis != nil && update() != nil {
				return
			}
			if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)) != nil ||
				writeWS(ws, gin.H{"type": "keepalive", "serverTime": nowISO()}) != nil {
				return
			}
		}
	}
}

func (s *Server) sessionWS(c *gin.Context) {
	ctx, id := c.Request.Context(), c.Param("session")
	ticket, err := s.consumeTicket(ctx, c.Query("ticket"), "session:"+id)
	if err != nil {
		fail(c, 403, "invalid websocket ticket")
		return
	}
	sub, cancel := s.streams.subscribe("session:" + id)
	defer cancel()
	if sub == nil {
		fail(c, 503, "too many websocket subscriptions")
		return
	}
	var row session
	err = ownedSessions(s.db.WithContext(ctx), ticket.UserID).Where("sessions.id = ?", id).Take(&row).Error
	if !s.resourceResult(c, err, "session") {
		return
	}
	ws, err := s.upgrade(c, true)
	if err != nil {
		return
	}
	seq := row.Sequence
	err = writeWS(ws, sessionEvent(id, seq, "session.subscribed", gin.H{"clientId": ticket.ClientID, "eventCursor": cursorText(seq)}))
	if err != nil {
		ws.Close()
		return
	}
	s.runClientSocket(ctx, ws, sub, func() error {
		reset, live, overflow := s.streams.pending(sub)
		row, recovery, err := s.recoverSession(ctx, ticket.UserID, id, seq, false)
		if err != nil {
			return err
		}
		if recovery.SnapshotRequired {
			kind, payload := "session.refetch_required", gin.H{"reason": "timeline_reset_or_recovery_limit"}
			if reset == row.ResetSeq && reset > seq {
				latest, items, more, err := s.snapshotRows(ctx, ticket.UserID, id, 100)
				if err != nil {
					return err
				}
				if !more && latest.Sequence == row.Sequence {
					kind, payload = "timeline.snapshot", gin.H{"items": timelineViews(items)}
				}
			}
			recovery.Events = []eventEnvelope{sessionEvent(id, row.Sequence, kind, payload)}
		}
		for _, event := range recovery.Events {
			if err := writeWS(ws, event); err != nil {
				return err
			}
		}
		seq = row.Sequence
		if overflow {
			return writeWS(ws, sessionEvent(id, seq, "runtime.refetch_required", gin.H{"reason": "subscriber_lag"}))
		}
		for _, event := range live {
			switch event.Type {
			case "session.meta.updated":
				event = sessionEvent(id, seq, event.Type, gin.H{"session": s.presentSession(row)})
			case "runtime.capability.updated":
				event = sessionEvent(id, seq, event.Type,
					gin.H{"capabilitySet": s.effectiveCapabilities(row, s.currentLive(row).capabilities)})
			}
			if event.Sequence < seq {
				event = sessionEvent(id, seq, event.Type, event.Payload)
			}
			if err := writeWS(ws, event); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Server) dashboardSnapshot(ctx context.Context, owner string) (gin.H, error) {
	body := gin.H{"type": "dashboard.snapshot", "serverTime": nowISO(),
		"sessionPages": gin.H{"active": gin.H{"hasMore": false, "nextCursor": nil}, "archived": gin.H{"hasMore": false, "nextCursor": nil}}}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var devices []device
		err := tx.Where("user_id = ? AND deleted_at IS NULL", owner).Omit("token_hash", "preferences").
			Order("created_at, id").Find(&devices).Error
		if err != nil {
			return err
		}
		connectors := make([]deviceView, 0, len(devices))
		for _, d := range devices {
			connectors = append(connectors, s.present(d))
		}
		body["connectors"] = connectors
		projects, err := projectRows(tx, owner)
		if err != nil {
			return err
		}
		body["projects"], err = projectViews(tx, owner, projects)
		if err != nil {
			return err
		}
		var sessions []session
		if err := sessionSort(ownedSessions(tx, owner)).Find(&sessions).Error; err != nil {
			return err
		}
		body["sessions"] = s.sessionViews(sessions)
		body["runtimes"], err = s.dashboardRuntimes(tx, owner)
		if err != nil {
			return err
		}
		body["modelConfig"], err = s.modelOverview(tx, owner)
		return err
	}, readSnapshot)
	return body, err
}

func (s *Server) dashboardWS(c *gin.Context) {
	ctx := c.Request.Context()
	ticket, err := s.consumeTicket(ctx, c.Query("ticket"), "dashboard")
	if err != nil {
		fail(c, 403, "invalid websocket ticket")
		return
	}
	sub, cancel := s.streams.subscribe("dashboard:" + ticket.UserID)
	defer cancel()
	if sub == nil {
		fail(c, 503, "too many websocket subscriptions")
		return
	}
	ws, err := s.upgrade(c, true)
	if err != nil {
		return
	}
	send := func() error {
		body, err := s.dashboardSnapshot(ctx, ticket.UserID)
		if err != nil {
			return err
		}
		return writeWS(ws, body)
	}
	if send() != nil {
		ws.Close()
		return
	}
	s.runClientSocket(ctx, ws, sub, send)
}

func (s *Server) connectorPresenceChanged(parent context.Context, connector string) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	s.signalDeviceDashboard(ctx, connector)
	ids := s.streams.subscribedSessions()
	if len(ids) == 0 {
		return
	}
	var sessions []session
	if s.db.WithContext(ctx).Where("connector_id = ? AND id IN ?", connector, ids).Find(&sessions).Error != nil {
		return
	}
	for _, row := range sessions {
		s.streams.liveChanged(row, "session.meta.updated", gin.H{"session": s.presentSession(row)})
		s.streams.liveChanged(row, "runtime.capability.updated",
			gin.H{"capabilitySet": s.effectiveCapabilities(row, s.currentLive(row).capabilities)})
		s.streams.liveChanged(row, "runtime.refetch_required", gin.H{"reason": "connector_presence_changed"})
	}
}
