package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

type terminalBinding struct {
	ID          string
	ConnectorID string
	SessionID   string
	Root        string
	Cwd         string
}

type terminalScope struct {
	connector string
	session   string
	root      string
}

type relaySocket struct {
	ws *websocket.Conn
	mu sync.Mutex
}

func (s *relaySocket) send(message any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeWS(s.ws, message)
}

type terminalRelay struct {
	binding   terminalBinding
	mu        sync.Mutex
	token     string
	peer      *devicechannel.Peer
	ready     chan struct{}
	done      chan struct{}
	socket    *relaySocket
	connected bool
	closed    bool
	pending   map[string]chan map[string]any
	listeners map[chan json.RawMessage]struct{}
}

func (s *Server) registerTerminalRoutes(api, devices *gin.RouterGroup) {
	devices.POST("/:id/shell/exec", s.shellRun(false))
	devices.POST("/:id/shell/tasks", s.shellRun(true))
	devices.GET("/:id/shell/tasks/:task/wait", s.shellWait)
	devices.POST("/:id/shell/tasks/:task/cancel", s.shellCancel)
	for _, shape := range []struct {
		base            string
		session, modern bool
	}{
		{"/connectors/:id/terminals-v2", false, true},
		{"/connectors/:id/terminals", false, false},
		{"/sessions/:session/terminals", true, false},
	} {
		api.POST(shape.base, s.requireUser, s.terminalAction(shape.session, shape.modern, "create"))
		api.GET(shape.base, s.requireUser, s.terminalAction(shape.session, shape.modern, "list"))
		api.PATCH(shape.base+"/:terminal", s.requireUser, s.terminalAction(shape.session, shape.modern, "rename"))
		api.DELETE(shape.base+"/:terminal", s.requireUser, s.terminalAction(shape.session, shape.modern, "close"))
		api.PATCH(shape.base+"/:terminal/persistence", s.requireUser, s.terminalAction(shape.session, shape.modern, "setPersistent"))
		api.POST(shape.base+"/:terminal/resize", s.requireUser, s.terminalAction(shape.session, shape.modern, "resize"))
		api.POST(shape.base+"/:terminal/write", s.requireUser, s.terminalAction(shape.session, shape.modern, "input"))
		api.GET(shape.base+"/:terminal/snapshot", s.requireUser, s.terminalAction(shape.session, shape.modern, "snapshot"))
		api.GET(shape.base+"/:terminal/stream", s.terminalStream(shape.session, shape.modern))
	}
	api.GET("/connector/terminals/:terminal/relay", s.connectorTerminalRelay)
}

func (s *Server) terminalScope(c *gin.Context, u user, bySession bool) (terminalScope, bool) {
	if !bySession {
		var d device
		err := ownedDevice(s.db.WithContext(c.Request.Context()), c.Param("id"), u.ID).Take(&d).Error
		return terminalScope{connector: d.ID, session: "browse_" + d.ID, root: c.Query("root")}, s.deviceResult(c, err)
	}
	var row session
	err := ownedSessions(s.db.WithContext(c.Request.Context()), u.ID).Take(&row, "sessions.id = ?", c.Param("session")).Error
	return terminalScope{connector: row.ConnectorID, session: row.ID, root: ptrText(row.Cwd)}, s.resourceResult(c, err, "session")
}

func terminalParams(binding terminalBinding) map[string]any {
	return map[string]any{"terminalId": binding.ID, "sessionId": binding.SessionID}
}

func terminalView(value map[string]any, binding terminalBinding) map[string]any {
	if value == nil {
		value = map[string]any{}
	}
	if binding.ID != "" {
		value["terminalId"] = binding.ID
	}
	value["sessionId"] = binding.SessionID
	if binding.Root != "" {
		value["root"] = binding.Root
	}
	if binding.Cwd != "" {
		value["cwd"] = binding.Cwd
	}
	if jsonText(value["status"]) == "" {
		value["status"] = "running"
		if value["closed"] == true {
			value["status"] = "closed"
		}
	}
	return value
}

func (s *Server) terminalAction(bySession, modern bool, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := s.terminalScope(c, caller(c), bySession)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		binding := terminalBinding{ID: c.Param("terminal"), ConnectorID: scope.connector, SessionID: scope.session, Root: scope.root}
		params := terminalParams(binding)
		method := "terminal." + action
		var input map[string]any
		if action != "list" && action != "close" && action != "snapshot" {
			input, ok = rawBody(c)
			if !ok {
				return
			}
		}
		if action != "create" && action != "list" {
			err := s.db.WithContext(ctx).Take(&binding, "id = ? AND connector_id = ? AND session_id = ?", binding.ID, scope.connector, scope.session).Error
			if !s.resourceResult(c, err, "terminal") {
				return
			}
		}
		switch action {
		case "create":
			binding.ID = randomToken("trm_", 18)
			binding.Cwd, ok = remotePath(scope.root, jsonText(input["cwd"]))
			if !ok {
				fail(c, 422, "terminal root is required")
				return
			}
			params = terminalParams(binding)
			params["root"], params["cwd"], params["outputTransport"] = binding.Root, binding.Cwd, "relay"
			params["cols"], params["rows"] = 80, 24
			params["args"], params["env"] = []any{}, gin.H{}
			params["persistent"] = false
			for _, key := range []string{"shell", "command", "args", "profile", "cols", "rows", "env", "label", "persistent"} {
				if input[key] != nil {
					params[key] = input[key]
				}
			}
			if !validTerminalSize(params) {
				fail(c, 422, "invalid terminal dimensions")
				return
			}
			if err := s.db.WithContext(ctx).Create(&binding).Error; err != nil {
				s.databaseError(c, err)
				return
			}
		case "list":
			delete(params, "terminalId")
		case "rename":
			label := strings.TrimSpace(jsonText(input["label"]))
			if label == "" || len(label) > 128 {
				fail(c, 422, "invalid terminal label")
				return
			}
			params["label"] = label
		case "setPersistent":
			persistent, ok := input["persistent"].(bool)
			if !ok {
				fail(c, 422, "persistent must be a boolean")
				return
			}
			params["persistent"] = persistent
		case "snapshot", "resize", "input":
			frame := map[string]any{"type": action}
			switch action {
			case "snapshot":
				seq, ok := intParam(c, "fromSeq", 0, 0, maxSequence)
				if !ok {
					return
				}
				frame["fromSeq"] = seq
			case "resize":
				if !validTerminalSize(input) {
					fail(c, 422, "invalid terminal dimensions")
					return
				}
				frame["cols"], frame["rows"] = input["cols"], input["rows"]
			case "input":
				value := jsonText(input["dataBase64"])
				if !validTerminalInput(value) {
					fail(c, 422, "invalid terminal input")
					return
				}
				frame["data"] = value
			}
			relay, err := s.ensureTerminalRelay(ctx, binding)
			if err != nil {
				s.terminalFailure(c, err)
				return
			}
			result, err := relay.request(ctx, frame)
			if err != nil {
				s.terminalFailure(c, err)
				return
			}
			if data, ok := result.(map[string]any); ok {
				if term, ok := data["terminal"].(map[string]any); ok {
					data["terminal"] = terminalView(term, binding)
				}
				if !modern && action == "resize" {
					result = terminalView(data, binding)
				}
			}
			s.terminalReply(c, modern, result)
			return
		}
		result, err := s.deviceRPC(ctx, scope.connector, method, params, 15*time.Second)
		if err != nil {
			s.terminalFailure(c, err)
			return
		}
		switch action {
		case "list":
			var bindings []terminalBinding
			err := s.db.WithContext(ctx).Where("connector_id = ? AND session_id = ?", scope.connector, scope.session).Find(&bindings).Error
			if err != nil {
				s.databaseError(c, err)
				return
			}
			saved := make(map[string]terminalBinding, len(bindings))
			for _, item := range bindings {
				saved[item.ID] = item
			}
			views := make([]any, 0)
			items, _ := result["terminals"].([]any)
			for _, item := range items {
				term, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if row, ok := saved[jsonText(term["terminalId"])]; ok {
					views = append(views, terminalView(term, row))
				}
			}
			result["terminals"] = views
		case "close":
			if err := s.db.WithContext(ctx).Delete(&binding).Error; err != nil {
				s.databaseError(c, err)
				return
			}
			if relay, ok := s.terminalRelays.Load(binding.ID); ok {
				s.dropTerminalRelay(relay.(*terminalRelay))
			}
			if !modern {
				c.Status(200)
				return
			}
		default:
			result = terminalView(result, binding)
		}
		s.terminalReply(c, modern, result)
	}
}

func validTerminalSize(value map[string]any) bool {
	cols, ok := safeRevision(value["cols"])
	rows, valid := safeRevision(value["rows"])
	return ok && valid && cols >= 1 && cols <= 500 && rows >= 1 && rows <= 200
}

func validTerminalInput(value string) bool {
	if value == "" || len(value) > 256<<10 {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(value)
	return err == nil
}

func (s *Server) terminalReply(c *gin.Context, modern bool, result any) {
	noCache(c)
	if modern {
		c.JSON(200, gin.H{"ok": true, "result": result})
		return
	}
	c.JSON(200, result)
}

func (s *Server) terminalFailure(c *gin.Context, err error) {
	var known *apiProblem
	if errors.As(err, &known) {
		s.operationError(c, known, "terminal")
		return
	}
	rpcFailure(c, err, "terminal")
}

func (s *Server) ensureTerminalRelay(ctx context.Context, binding terminalBinding) (*terminalRelay, error) {
	peer := s.hub.OnlinePeer(binding.ConnectorID)
	if peer == nil {
		return nil, devicechannel.ErrOffline
	}
	candidate := &terminalRelay{binding: binding, token: randomToken("relay_", 32), peer: peer, ready: make(chan struct{}),
		done: make(chan struct{}), pending: make(map[string]chan map[string]any), listeners: make(map[chan json.RawMessage]struct{})}
	actual, loaded := s.terminalRelays.LoadOrStore(binding.ID, candidate)
	relay := actual.(*terminalRelay)
	if loaded && relay.peer != peer {
		s.dropTerminalRelay(relay)
		actual, loaded = s.terminalRelays.LoadOrStore(binding.ID, candidate)
		relay = actual.(*terminalRelay)
		if relay.peer != peer {
			return nil, errRuntimeReplaced
		}
	}
	if !loaded {
		params := terminalParams(binding)
		params["mode"], params["token"] = "attach", relay.token
		_, err := s.deviceRPC(ctx, binding.ConnectorID, "terminal.relay.connect", params, 15*time.Second)
		if err != nil {
			s.dropTerminalRelay(relay)
			return nil, err
		}
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case <-relay.ready:
		return relay, nil
	case <-relay.done:
		return nil, devicechannel.ErrOffline
	case <-wait.Done():
		if !loaded {
			s.dropTerminalRelay(relay)
		}
		return nil, wait.Err()
	}
}

func (s *Server) dropTerminalRelay(relay *terminalRelay) {
	relay.mu.Lock()
	if !relay.closed {
		relay.closed = true
		close(relay.done)
		if relay.socket != nil {
			_ = relay.socket.ws.Close()
		}
	}
	relay.mu.Unlock()
	s.terminalRelays.CompareAndDelete(relay.binding.ID, relay)
}

func (relay *terminalRelay) send(frame map[string]any) error {
	relay.mu.Lock()
	sink, closed := relay.socket, relay.closed
	relay.mu.Unlock()
	if sink == nil || closed {
		return devicechannel.ErrOffline
	}
	return sink.send(frame)
}

func (relay *terminalRelay) request(ctx context.Context, frame map[string]any) (any, error) {
	id := randomToken("r_", 18)
	ch := make(chan map[string]any, 1)
	relay.mu.Lock()
	relay.pending[id] = ch
	relay.mu.Unlock()
	defer func() { relay.mu.Lock(); delete(relay.pending, id); relay.mu.Unlock() }()
	frame["requestId"] = id
	if err := relay.send(frame); err != nil {
		return nil, err
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case msg := <-ch:
		if msg["ok"] == true {
			return msg["result"], nil
		}
		return nil, problem(502, "terminal_request_failed", "connector rejected the terminal frame")
	case <-relay.done:
		return nil, devicechannel.ErrOffline
	case <-wait.Done():
		return nil, wait.Err()
	}
}

func (s *Server) connectorTerminalRelay(c *gin.Context) {
	actual, ok := s.terminalRelays.Load(c.Param("terminal"))
	if !ok {
		fail(c, 404, "terminal relay not found")
		return
	}
	relay := actual.(*terminalRelay)
	binding := relay.binding
	if !equal(c.Query("token"), relay.token) || !s.hub.Current(binding.ConnectorID, relay.peer) {
		fail(c, 403, "invalid relay token")
		return
	}
	relay.mu.Lock()
	if relay.connected || relay.closed {
		relay.mu.Unlock()
		fail(c, 409, "relay token already used")
		return
	}
	relay.connected = true
	relay.mu.Unlock()
	defer s.dropTerminalRelay(relay)
	ws, err := s.upgrade(c, false)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(2 << 20)
	sink := &relaySocket{ws: ws}
	if sink.send(gin.H{"type": "start", "mode": "attach", "terminalId": binding.ID, "sessionId": binding.SessionID,
		"root": binding.Root, "cwd": binding.Cwd, "cols": 80, "rows": 24}) != nil {
		return
	}
	relay.mu.Lock()
	if relay.closed {
		relay.mu.Unlock()
		return
	}
	relay.socket = sink
	close(relay.ready)
	relay.mu.Unlock()
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-relay.done:
				return
			case <-s.workerCtx.Done():
				s.dropTerminalRelay(relay)
				return
			case <-tick.C:
				if !s.hub.Current(binding.ConnectorID, relay.peer) {
					s.dropTerminalRelay(relay)
					return
				}
			}
		}
	}()
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		data, err := decodeObject(raw)
		if err != nil {
			continue
		}
		switch jsonText(data["type"]) {
		case "response":
			relay.mu.Lock()
			if ch := relay.pending[jsonText(data["requestId"])]; ch != nil {
				select {
				case ch <- data:
				default:
				}
			}
			relay.mu.Unlock()
		case "output", "replay", "exit", "error":
			relay.mu.Lock()
			for ch := range relay.listeners {
				select {
				case ch <- raw:
				default:
					delete(relay.listeners, ch)
					close(ch)
				}
			}
			relay.mu.Unlock()
			if data["type"] == "exit" && data["reason"] == "closed" {
				return
			}
		}
	}
}

func (s *Server) terminalStream(bySession, modern bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		u, ok := s.fileUser(c, c.Query("token"))
		if !ok {
			return
		}
		scope, ok := s.terminalScope(c, u, bySession)
		if !ok {
			return
		}
		from, ok := intParam(c, "fromSeq", 0, 0, maxSequence)
		if !ok {
			return
		}
		ctx := c.Request.Context()
		var binding terminalBinding
		err := s.db.WithContext(ctx).Take(&binding, "id = ? AND connector_id = ? AND session_id = ?", c.Param("terminal"), scope.connector, scope.session).Error
		if !s.resourceResult(c, err, "terminal") {
			return
		}
		relay, err := s.ensureTerminalRelay(ctx, binding)
		if err != nil {
			s.terminalFailure(c, err)
			return
		}
		client, err := s.upgrade(c, false)
		if err != nil {
			return
		}
		defer client.Close()
		client.SetReadLimit(256 << 10)
		sink := &relaySocket{ws: client}
		frames := make(chan json.RawMessage, 64)
		relay.mu.Lock()
		relay.listeners[frames] = struct{}{}
		relay.mu.Unlock()
		defer func() { relay.mu.Lock(); delete(relay.listeners, frames); relay.mu.Unlock() }()
		value, err := relay.request(ctx, map[string]any{"type": "snapshot", "fromSeq": from})
		if err != nil {
			_ = sink.send(gin.H{"type": "error", "message": "terminal snapshot unavailable"})
			return
		}
		snapshot, _ := value.(map[string]any)
		last := max(from, valueNumber(snapshot["seq"]))
		if data, ok := snapshot["dataBase64"].(string); ok {
			if sink.send(gin.H{"type": "replay", "seq": last, "data": data}) != nil {
				return
			}
		}
		if term, ok := snapshot["terminal"].(map[string]any); ok && term["status"] == "exited" {
			if sink.send(gin.H{"type": "exit", "exitCode": term["exitCode"], "reason": "exit"}) != nil {
				return
			}
		}
		disconnected := make(chan struct{})
		go func() {
			defer close(disconnected)
			for {
				var data map[string]any
				if err := client.ReadJSON(&data); err != nil {
					return
				}
				var frame map[string]any
				switch jsonText(data["type"]) {
				case "input":
					if value := jsonText(data["data"]); validTerminalInput(value) {
						frame = map[string]any{"type": "input", "data": value}
					}
				case "resize":
					if validTerminalSize(data) {
						frame = map[string]any{"type": "resize", "rows": data["rows"], "cols": data["cols"]}
					}
				case "ping":
					if sink.send(gin.H{"type": "pong"}) != nil {
						return
					}
				}
				if frame != nil && relay.send(frame) != nil {
					return
				}
			}
		}()
		for {
			select {
			case raw, ok := <-frames:
				if !ok {
					return
				}
				data, _ := decodeObject(raw)
				if seq, ok := safeRevision(data["seq"]); ok && (data["type"] == "output" || data["type"] == "replay") {
					if seq <= last {
						continue
					}
					last = seq
				}
				if sink.send(raw) != nil {
					return
				}
			case <-disconnected:
				return
			case <-relay.done:
				for len(frames) > 0 {
					if sink.send(<-frames) != nil {
						return
					}
				}
				return
			case <-s.workerCtx.Done():
				return
			}
		}
	}
}
