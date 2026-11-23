package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

const connectorTTL = 15 * time.Minute

var (
	errAccess = errors.New("invalid connector access token")
)

func (s *Server) connectorAuth(c *gin.Context) {
	noCache(c)
	raw := c.GetHeader("Authorization")
	if raw == "" {
		missing(c, "header", "Authorization")
		return
	}
	credential, ok := strings.CutPrefix(raw, "Connector ")
	if !ok {
		fail(c, 401, "expected Connector authorization")
		return
	}
	id, token, ok := strings.Cut(credential, ":")
	if !ok {
		fail(c, 401, "invalid connector credential format")
		return
	}
	var d device
	err := activeDevice(s.db.WithContext(c.Request.Context()), id).Select("id", "token_hash").Take(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && !equal(d.TokenHash, digest(token))) {
		fail(c, 401, "invalid connector credential")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	expires := strconv.FormatInt(clock().Add(connectorTTL).Unix(), 10)
	token = id + "." + expires + "." + s.connectorSignature(id, expires, d.TokenHash)
	c.JSON(200, gin.H{"accessToken": token, "expiresIn": int(connectorTTL.Seconds())})
}

func (s *Server) connectorSignature(id, expires, credentialHash string) string {
	return base64.RawURLEncoding.EncodeToString(s.mac("connector\x00" + id + ":" + expires + ":" + credentialHash))
}

type connectorToken struct{ id, expires, signature string }

func parseConnectorToken(c *gin.Context) connectorToken {
	raw, _ := bearer(c)
	parts := strings.SplitN(raw, ".", 3)
	if len(parts) != 3 || len(parts[0]) > 48 || !strings.HasPrefix(parts[0], "conn_") {
		return connectorToken{}
	}
	return connectorToken{parts[0], parts[1], parts[2]}
}

func (s *Server) authenticateConnector(ctx context.Context, token connectorToken) (device, error) {
	var d device
	expiration, err := strconv.ParseInt(token.expires, 10, 64)
	if token.id == "" || err != nil || expiration <= clock().Unix() {
		return d, errAccess
	}
	err = s.db.WithContext(ctx).Table("devices").Select("devices.id", "devices.token_hash").
		Joins("JOIN users ON users.id = devices.user_id").
		Where("devices.id = ? AND devices.deleted_at IS NULL AND users.disabled = FALSE", token.id).Take(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return d, errAccess
	}
	if err != nil {
		return d, err
	}
	if !equal(token.signature, s.connectorSignature(d.ID, token.expires, d.TokenHash)) {
		return d, errAccess
	}
	return d, nil
}

type notification struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rejection struct {
	Index     int     `json:"index"`
	Method    string  `json:"method"`
	Code      string  `json:"code"`
	Message   string  `json:"message"`
	ErrorType *string `json:"errorType"`
	Retryable bool    `json:"retryable"`
}

func rejected(method, code, message string) *rejection {
	return &rejection{Method: method, Code: code, Message: message}
}

func (s *Server) connectorIngest(c *gin.Context) {
	if c.GetHeader("Authorization") == "" {
		missing(c, "header", "Authorization")
		return
	}
	select {
	case s.ingestSlots <- struct{}{}:
		defer func() { <-s.ingestSlots }()
	default:
		s.diagnostics.dropped.WithLabelValues("http_ingest").Inc()
		fail(c, 503, "connector ingest is busy")
		return
	}
	token := parseConnectorToken(c)
	// Reject invalid credentials before admitting an expensive request body.
	auth, cancelAuth := context.WithTimeout(c.Request.Context(), 3*time.Second)
	_, authErr := s.authenticateConnector(auth, token)
	cancelAuth()
	if errors.Is(authErr, errAccess) {
		fail(c, 401, errAccess.Error())
		return
	}
	if authErr != nil {
		s.databaseError(c, authErr)
		return
	}
	var input struct {
		Notifications []notification `json:"notifications"`
	}
	if !jsonInputLimit(c, &input, '{', 48<<20) {
		return
	}
	if len(input.Notifications) == 0 || len(input.Notifications) > 512 {
		fail(c, 422, "notifications must contain between 1 and 512 entries")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	unlock := s.deviceLock(token.id)
	defer unlock()
	d, err := s.authenticateConnector(ctx, token)
	if errors.Is(err, errAccess) {
		fail(c, 401, errAccess.Error())
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	failures := make([]rejection, 0)
	for index, item := range input.Notifications {
		if failure := s.applyNotification(ctx, d.ID, item); failure != nil {
			s.diagnostics.rejected.Inc()
			if len(input.Notifications) == 1 && (failure.Code == "invalid_order_seq" ||
				failure.Code == "invalid_snapshot_range" || failure.Code == "unsupported_timeline_marker") {
				fail(c, 400, gin.H{"code": failure.Code, "message": failure.Message})
				return
			}
			failure.Index = index
			failures = append(failures, *failure)
		}
	}
	c.JSON(200, gin.H{"accepted": len(input.Notifications) - len(failures), "rejected": failures, "serverTime": nowISO()})
}

func (s *Server) applyNotification(ctx context.Context, id string, item notification) *rejection {
	if item.Params == nil {
		item.Params = json.RawMessage("{}")
	}
	if len(item.Params) == 0 || item.Params[0] != '{' {
		return rejected(item.Method, "invalid_notification", "notification params must be a JSON object")
	}
	query := activeDevice(s.db.WithContext(ctx), id).Model(&device{})
	var err error
	switch item.Method {
	case "connector.heartbeat":
		err = query.UpdateColumn("last_seen_at", clock()).Error
	case "connector.preferencesUpdated":
		err = query.UpdateColumn("preferences", []byte(item.Params)).Error
	case "protocol.capabilitiesUpdated":
		var payload struct {
			Revision     *int64            `json:"revision"`
			Capabilities []json.RawMessage `json:"capabilities"`
		}
		if json.Unmarshal(item.Params, &payload) != nil || payload.Revision == nil || *payload.Revision < 0 ||
			*payload.Revision > 9_007_199_254_740_991 {
			return rejected(item.Method, "invalid_protocol_capabilities", "invalid capability revision or list")
		}
		err = query.Where("capability_revision IS NULL OR capability_revision < ?", *payload.Revision).
			UpdateColumns(map[string]any{"capability_revision": *payload.Revision, "capabilities": []byte(item.Params)}).Error
		if peer := s.hub.OnlinePeer(id); err == nil && peer != nil {
			if _, loaded := s.runtimeReconciled.LoadOrStore(peer, true); !loaded {
				s.startWorker(func() {
					s.reconcileRuntimes(devicechannel.WithRequestID(s.workerCtx, devicechannel.RequestID(ctx)), id, peer)
				})
			}
		}
	case "session.meta.upsert", "session.updated", "session.source.updated":
		return s.ingestSessionMeta(ctx, id, item)
	case "session.turnEnded":
		return s.ingestTurnEnd(ctx, id, item)
	case "session.planning.updated":
		return s.ingestProjection(ctx, id, item, "planning")
	case "session.goal.updated":
		return s.ingestProjection(ctx, id, item, "goal")
	case "shell.task.started", "shell.task.completed":
		return s.completeShell(ctx, id, item)
	case "session.inventory.begin", "session.inventory.complete":
		return s.ingestInventory(ctx, id, item)
	case "timeline.itemUpsert", "timeline.sync":
		return s.ingestTimeline(ctx, id, item)
	case "runtime.statusChanged":
		return s.ingestRuntimeStatus(ctx, id, item)
	case "runtime.state.updated", "session.state.updated", "runtime.notice.updated", "runtime.notice.snapshot", "notice.upsert",
		"runtime.capability.updated", "runtime.catalog.updated", "runtime.error":
		return s.ingestLive(ctx, id, item)
	default:
		return rejected(item.Method, "unsupported_notification", "notification method is not supported")
	}
	if err != nil {
		s.log.Warn("connector notification write failed", "connectorId", id, "type", "database")
		return &rejection{Method: item.Method, Code: "notification_failed", Message: "could not write connector state", Retryable: retryableDB(err)}
	}
	return nil
}

func (s *Server) connectorWS(c *gin.Context) {
	token := parseConnectorToken(c)
	unlock := s.deviceLock(token.id)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	d, err := s.authenticateConnector(ctx, token)
	if err != nil {
		cancel()
		unlock()
		if errors.Is(err, errAccess) {
			fail(c, 403, errAccess.Error())
		} else {
			s.databaseError(c, err)
		}
		return
	}
	if !websocket.IsWebSocketUpgrade(c.Request) {
		cancel()
		unlock()
		fail(c, 426, "expected websocket upgrade")
		return
	}
	cancel()
	socket, err := s.upgrade(c, false)
	if err != nil {
		unlock()
		return
	}
	peer, err := s.hub.Attach(d.ID, socket)
	if err != nil {
		unlock()
		s.diagnostics.connections.WithLabelValues("attach_rejected").Inc()
		_ = socket.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4409, err.Error()), time.Now().Add(time.Second))
		_ = socket.Close()
		return
	}
	ctx, cancel = context.WithTimeout(c.Request.Context(), 5*time.Second)
	_, err = s.authenticateConnector(ctx, token)
	if err == nil {
		values := map[string]any{"last_seen_at": clock()}
		if os := deviceOS(c.GetHeader("X-Device-OS")); os != nil {
			values["device_os"] = *os
		}
		err = activeDevice(s.db.WithContext(ctx), d.ID).Model(&device{}).UpdateColumns(values).Error
	}
	if err == nil {
		err = s.db.WithContext(ctx).Model(&runtimeInstance{}).Where("connector_id = ? AND active = TRUE", d.ID).
			UpdateColumns(map[string]any{"status": "unknown", "phase": nil, "status_error": nil, "updated_at": clock()}).Error
	}
	cancel()
	unlock()
	if err != nil {
		s.hub.Detach(d.ID, peer)
		return
	}
	s.serveConnector(c.Request.Context(), d.ID, peer)
}

func (s *Server) serveConnector(parent context.Context, id string, peer *devicechannel.Peer) {
	ctx, cancel := context.WithCancel(parent)
	requestID := devicechannel.RequestID(ctx)
	defer func() {
		cancel()
		s.hub.Detach(id, peer)
		s.clearLive(peer)
		s.runtimeReconciled.Delete(peer)
		s.connectorPresenceChanged(context.WithoutCancel(parent), id)
		s.diagnostics.connections.WithLabelValues("disconnected").Inc()
		s.log.Info("connector disconnected", "connectorId", id, "requestId", requestID)
	}()
	s.diagnostics.connections.WithLabelValues("connected").Inc()
	s.log.Info("connector connected", "connectorId", id, "requestId", requestID)
	s.connectorPresenceChanged(parent, id)
	s.wakeDeviceQueues(parent, id)
	s.startWorker(func() { s.pushInitialSettings(ctx, id, peer) })
	queue := make(chan notification, 64)
	done := make(chan struct{})
	var bytes atomic.Int64
	if !s.startWorker(func() {
		defer close(done)
		s.consumeNotifications(ctx, id, peer, queue, &bytes)
	}) {
		return
	}
	defer func() {
		cancel()
		close(queue)
		<-done
		for item := range queue {
			s.releaseNotification(&bytes, item)
		}
	}()
	for {
		message, err := peer.Read()
		if err != nil {
			return
		}
		switch message.Type {
		case "response":
			peer.Resolve(message)
		case "notification":
			item := notification{message.Method, message.Params}
			size := int64(len(item.Params) + len(item.Method))
			local := bytes.Add(size)
			total := s.notificationBytes.Add(size)
			s.diagnostics.notifications.Inc()
			if local > 16<<20 || total > 64<<20 {
				s.releaseNotification(&bytes, item)
				s.notificationOverflow(id, requestID)
				return
			}
			select {
			case queue <- item:
			default:
				s.releaseNotification(&bytes, item)
				s.notificationOverflow(id, requestID)
				return
			}
		}
	}
}

func (s *Server) releaseNotification(bytes *atomic.Int64, item notification) {
	size := int64(len(item.Params) + len(item.Method))
	bytes.Add(-size)
	s.notificationBytes.Add(-size)
	s.diagnostics.notifications.Dec()
}

func (s *Server) notificationOverflow(id, requestID string) {
	s.diagnostics.dropped.WithLabelValues("connector_notifications").Inc()
	s.log.Warn("connector notification buffer full", "connectorId", id, "requestId", requestID)
}

func (s *Server) signalDeviceDashboard(parent context.Context, id string) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	var d device
	if activeDevice(s.db.WithContext(ctx), id).Select("id", "user_id").Take(&d).Error == nil {
		s.streams.signal("dashboard:" + d.UserID)
	}
}

func (s *Server) consumeNotifications(ctx context.Context, id string, peer *devicechannel.Peer, queue <-chan notification, bytes *atomic.Int64) {
	for {
		select {
		case <-ctx.Done():
			return
		case item, ok := <-queue:
			if !ok {
				return
			}
			s.releaseNotification(bytes, item)
			unlock := s.deviceLock(id)
			if ctx.Err() != nil || !s.hub.Current(id, peer) {
				unlock()
				return
			}
			work, cancel := context.WithTimeout(ctx, 3*time.Second)
			failure := s.applyNotification(work, id, item)
			cancel()
			unlock()
			if failure != nil {
				s.diagnostics.rejected.Inc()
				s.log.Warn("connector notification rejected", "connectorId", id, "code", failure.Code,
					"requestId", devicechannel.RequestID(ctx), "notification", safeLogID(item.Method))
			}
		}
	}
}
