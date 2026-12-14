package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type toolGrant struct {
	ID        string          `json:"id"`
	UserID    string          `json:"-"`
	TokenHash string          `json:"-"`
	Devices   json.RawMessage `json:"devices"`
	Writable  bool            `json:"writable"`
	Approvals bool            `json:"approvals"`
	Workspace bool            `json:"workspace"`
	ExpiresAt time.Time       `json:"expiresAt"`
}

func (s *Server) registerTools(api, teams *gin.RouterGroup) {
	teams.POST("/grants", throttle(1, 5), func(c *gin.Context) {
		var in struct {
			Devices                        []string
			Writable, Approvals, Workspace bool
		}
		if !jsonBody(c, &in) {
			return
		}
		db, owner := s.db.WithContext(c.Request.Context()), caller(c).ID
		var count int64
		if len(in.Devices) == 0 || len(in.Devices) > 64 || db.Model(&device{}).Where("user_id = ? AND id IN ? AND deleted_at IS NULL", owner, in.Devices).Count(&count).Error != nil || int(count) != len(in.Devices) {
			fail(c, 422, "请选择自己的设备")
			return
		}
		tok := randomToken("rwm_", 32)
		data, _ := json.Marshal(in.Devices)
		grant := toolGrant{ID: randomToken("grant_", 14), UserID: owner, TokenHash: digest(tok), Devices: data, Writable: in.Writable, Approvals: in.Approvals, Workspace: in.Workspace, ExpiresAt: clock().Add(30 * 24 * time.Hour)}
		if err := db.Create(&grant).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		noCache(c)
		c.JSON(201, gin.H{"grant": grant, "token": tok})
	})
	teams.GET("/grants", func(c *gin.Context) {
		var rows []toolGrant
		if err := s.db.WithContext(c.Request.Context()).Where("user_id = ? AND expires_at > ?", caller(c).ID, clock()).Order("expires_at DESC").Find(&rows).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, rows)
	})
	teams.DELETE("/grants/:grant", func(c *gin.Context) {
		if err := s.db.WithContext(c.Request.Context()).Where("id = ? AND user_id = ?", c.Param("grant"), caller(c).ID).Delete(&toolGrant{}).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, gin.H{"revoked": true})
	})
	api.POST("/mcp", throttle(20, 60), s.mcp)
}

type toolSpec struct{ Name, Scope, Description, Required, Optional string }

var toolSpecs = []toolSpec{
	{"list_devices", "read", "List authorized devices", "", ""},
	{"list_agents", "read", "List enabled agent instances, use id for agent", "device_id", ""},
	{"list_projects", "read", "List registered project directories", "device_id", ""},
	{"list_sessions", "read", "Recent sessions on this device", "device_id", ""},
	{"read_session", "read", "Read session, recent transcript and pending approvals", "session_id", "device_id"},
	{"wait_session", "read", "Wait for a newer completed turn or a blocking condition", "session_id", "device_id after_turn_seq timeout_seconds timeout_ms"},
	{"create_session", "write", "Start a new session in a registered project. Reuse request_id on retries.", "device_id agent cwd prompt", "request_id title model selections"},
	{"send_message", "write", "Send text to a controlled session. Modes auto, queue, steer.", "session_id text", "device_id delivery request_id expected_turn_id"},
	{"stop_session", "write", "Interrupt a controlled turn. Supply expected_turn_id for Codex.", "session_id", "device_id expected_turn_id"},
	{"answer_approval", "approval", "Respond to a current approval", "session_id approval_id action_id", "device_id input answers"},
	{"list_files", "workspace", "List a directory", "device_id cwd", "path"},
	{"search_files", "workspace", "Search filenames under a directory", "device_id cwd query", "max_results"},
	{"read_file", "workspace", "Read a text file", "device_id cwd path", ""},
	{"write_file", "workspace", "Write a UTF-8 file", "device_id cwd path content", "if_match"},
	{"run_shell", "workspace", "Run a command in a directory", "device_id cwd command", ""},
	{"list_terminals", "workspace", "List terminals", "device_id cwd", ""},
	{"open_terminal", "workspace", "Start a terminal", "device_id cwd", ""},
	{"terminal_read", "workspace", "Read a terminal snapshot", "device_id cwd terminal_id", ""},
	{"terminal_write", "workspace", "Send text to a terminal", "device_id cwd terminal_id content", ""},
	{"close_terminal", "workspace", "Close a terminal", "device_id cwd terminal_id", ""},
	{"start_team", "write", "Start a DAG. nodes use id, name, connectorId, projectId, runtimeId, instructions, depends (array of node IDs), optional model.", "request_id goal nodes", "parallel"},
	{"read_team", "read", "Read a DAG and its outputs", "run_id", ""},
	{"stop_team", "write", "Stop all unfinished steps of a DAG", "run_id", ""},
}

func (g toolGrant) permits(scope string) bool {
	switch scope {
	case "read":
		return true
	case "write":
		return g.Writable
	case "approval":
		return g.Approvals
	case "workspace":
		return g.Workspace
	}
	return false
}
func (t toolSpec) view() gin.H {
	properties := gin.H{}
	for _, field := range strings.Fields(t.Required + " " + t.Optional) {
		kind := "string"
		switch field {
		case "after_turn_seq", "timeout_ms", "timeout_seconds", "parallel", "max_results":
			kind = "integer"
		case "input", "selections", "answers":
			kind = "object"
		case "nodes":
			properties[field] = gin.H{"type": "array", "items": gin.H{"type": "object"}}
			continue
		}
		properties[field] = gin.H{"type": kind}
	}
	return gin.H{"name": t.Name, "description": t.Description, "inputSchema": gin.H{"type": "object", "required": strings.Fields(t.Required), "properties": properties, "additionalProperties": false}}
}

type toolRequest struct {
	ID      json.RawMessage `json:"id"`
	JSONRPC string          `json:"jsonrpc"`
	Method  string
	Params  struct {
		Name, ProtocolVersion string
		Arguments             map[string]any
	}
}

func (s *Server) mcp(c *gin.Context) {
	noCache(c)
	if origin := c.GetHeader("Origin"); origin != "" && !s.originAllowed(c, origin) {
		fail(c, 403, "invalid origin")
		return
	}
	token, ok := bearer(c)
	db := s.db.WithContext(c.Request.Context())
	var g toolGrant
	var owner user
	var devices []string
	if !ok || !strings.HasPrefix(token, "rwm_") || db.Take(&g, "token_hash = ? AND expires_at > ?", digest(token), clock()).Error != nil || db.Select("id, role").Take(&owner, "id = ? AND disabled = FALSE", g.UserID).Error != nil || json.Unmarshal(g.Devices, &devices) != nil || len(devices) == 0 {
		fail(c, 401, "invalid MCP grant")
		return
	}
	var req toolRequest
	if !jsonInputLimit(c, &req, '{', 1<<20) {
		return
	}
	invalid := func(code int, message string) {
		c.JSON(200, gin.H{"jsonrpc": "2.0", "id": req.ID, "error": gin.H{"code": code, "message": message}})
	}
	reply := func(value any) { c.JSON(200, gin.H{"jsonrpc": "2.0", "id": req.ID, "result": value}) }
	if req.JSONRPC != "2.0" {
		invalid(-32600, "Invalid Request")
		return
	}
	if len(req.ID) == 0 {
		c.Status(202)
		return
	}
	switch req.Method {
	case "initialize":
		version := req.Params.ProtocolVersion
		if !slices.Contains([]string{"2025-03-26", "2025-06-18", "2025-11-25"}, version) {
			version = "2025-06-18"
		}
		reply(gin.H{"protocolVersion": version, "capabilities": gin.H{"tools": gin.H{}}, "serverInfo": gin.H{"name": "RunWeft", "version": "1.0.0"}})
	case "ping":
		reply(gin.H{})
	case "tools/list":
		list := []gin.H{}
		for _, t := range toolSpecs {
			if g.permits(t.Scope) {
				list = append(list, t.view())
			}
		}
		reply(gin.H{"tools": list})
	case "tools/call":
		for _, t := range toolSpecs {
			if t.Name != req.Params.Name || !g.permits(t.Scope) {
				continue
			}
			args := req.Params.Arguments
			if args == nil {
				args = map[string]any{}
			}
			if t.Name == "create_session" || t.Name == "send_message" {
				if args["request_id"] == nil {
					args["request_id"] = randomToken("mcp_", 18)
				}
			}
			for _, key := range strings.Fields(t.Required) {
				if args[key] == nil || args[key] == "" {
					invalid(-32602, "Missing "+key)
					return
				}
			}
			c.Set("user", owner)
			value, err := s.callTool(c, g, devices, t, args)
			s.log.Info("MCP tool", "grant", g.ID, "tool", t.Name, "success", err == nil)
			if err != nil {
				value = gin.H{"error": err.Error()}
			}
			data, _ := json.Marshal(value)
			reply(gin.H{"content": []gin.H{{"type": "text", "text": string(data)}}, "isError": err != nil})
			return
		}
		invalid(-32602, "Unknown or unauthorized tool")
	default:
		invalid(-32601, "Method not found")
	}
}

// Adapt only explicitly mapped actions to the existing HTTP handlers. The
// grant cannot choose a URL, user, HTTP headers, or arbitrary request body.
type toolReply struct {
	gin.ResponseWriter
	body    bytes.Buffer
	code    int
	headers http.Header
}

func (w *toolReply) Header() http.Header               { return w.headers }
func (w *toolReply) WriteHeader(code int)              { w.code = code }
func (w *toolReply) WriteHeaderNow()                   {}
func (w *toolReply) Write(p []byte) (int, error)       { return w.body.Write(p) }
func (w *toolReply) WriteString(p string) (int, error) { return w.body.WriteString(p) }
func (w *toolReply) Status() int                       { return w.code }
func (w *toolReply) Written() bool                     { return w.body.Len() > 0 }
func (w *toolReply) Size() int                         { return w.body.Len() }
func toolAction(c *gin.Context, fn gin.HandlerFunc, params gin.Params, root string, body gin.H) (any, error) {
	sub := c.Copy()
	w := &toolReply{ResponseWriter: c.Writer, code: 200, headers: http.Header{}}
	sub.Writer = w
	sub.Params = params
	data, _ := json.Marshal(body)
	sub.Request = c.Request.Clone(c.Request.Context())
	sub.Request.URL.RawQuery = url.Values{"root": {root}}.Encode()
	sub.Request.Body = io.NopCloser(bytes.NewReader(data))
	sub.Request.ContentLength = int64(len(data))
	fn(sub)
	if w.code >= 400 {
		return nil, errors.New(w.body.String())
	}
	if !json.Valid(w.body.Bytes()) {
		return nil, errors.New("missing operation response")
	}
	return json.RawMessage(w.body.Bytes()), nil
}

var deniedTool = errors.New("resource unavailable or outside the authorized devices")

func (s *Server) callTool(c *gin.Context, g toolGrant, devices []string, t toolSpec, a map[string]any) (any, error) {
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	str := func(key string) string { return jsonText(a[key]) }
	deviceID, sid, root := str("device_id"), str("session_id"), str("cwd")
	if deviceID != "" {
		if !slices.Contains(devices, deviceID) {
			return nil, deniedTool
		}
		devices = []string{deviceID}
	}
	if strings.Contains(t.Required, "device_id") && deviceID == "" {
		return nil, deniedTool
	}
	params := gin.Params{{Key: "id", Value: deviceID}, {Key: "session", Value: sid}, {Key: "notice", Value: str("approval_id")}, {Key: "terminal", Value: str("terminal_id")}}
	action := func(fn gin.HandlerFunc, body gin.H) (any, error) { return toolAction(c, fn, params, root, body) }
	if t.Scope == "workspace" {
		if root == "" || ownedDevice(db, deviceID, g.UserID).Take(&device{}).Error != nil {
			return nil, deniedTool
		}
		switch t.Name {
		case "search_files":
			limit := int64(50)
			if a["max_results"] != nil {
				limit, _ = safeRevision(a["max_results"])
			}
			if limit < 1 || limit > 200 || strings.TrimSpace(str("query")) == "" {
				return nil, errors.New("invalid query or limit")
			}
			result, err := s.deviceRPC(ctx, deviceID, "fs.search", map[string]any{"root": root, "query": str("query"), "maxResults": limit, "sessionId": "browse_" + deviceID}, 10*time.Second)
			if err != nil {
				return nil, errors.New("search unavailable")
			}
			return result, nil
		case "list_files", "read_file", "write_file":
			kind := map[string]string{"list_files": "list", "read_file": "readText", "write_file": "write"}[t.Name]
			return action(s.deviceFileAction(kind), gin.H{"path": a["path"], "content": a["content"], "ifMatch": a["if_match"]})
		case "run_shell":
			return action(s.shellRun(false), gin.H{"command": str("command"), "timeoutMs": 30000})
		default:
			kind := map[string]string{"list_terminals": "list", "open_terminal": "create", "terminal_read": "snapshot", "terminal_write": "input", "close_terminal": "close"}[t.Name]
			if kind == "" || kind != "list" && kind != "create" && str("terminal_id") == "" {
				return nil, deniedTool
			}
			return action(s.terminalAction(false, true, kind), gin.H{"dataBase64": base64.StdEncoding.EncodeToString([]byte(str("content")))})
		}
	}
	switch t.Name {
	case "list_devices", "list_agents", "list_projects":
		inv, err := s.teamInventory(ctx, g.UserID, devices)
		if err != nil {
			return nil, deniedTool
		}
		return inv[strings.TrimPrefix(t.Name, "list_")], nil
	case "list_sessions":
		var rows []session
		if sessionSort(ownedSessions(db, g.UserID).Where("connector_id = ?", deviceID)).Limit(100).Find(&rows).Error != nil {
			return nil, deniedTool
		}
		return s.sessionViews(rows), nil
	case "start_team", "read_team", "stop_team":
		var plan teamPlan
		var run teamRun
		if t.Name == "start_team" {
			plan.Name = "MCP"
			plan.Parallel = 3
			data, _ := json.Marshal(a["nodes"])
			if json.Unmarshal(data, &plan.Nodes) != nil {
				return nil, deniedTool
			}
			if a["parallel"] != nil {
				parallel, _ := safeRevision(a["parallel"])
				plan.Parallel = int(parallel)
			}
		} else {
			var err error
			run, err = s.getTeam(ctx, g.UserID, str("run_id"))
			if err != nil || json.Unmarshal(run.Plan, &plan) != nil {
				return nil, deniedTool
			}
		}
		for _, node := range plan.Nodes {
			// MCP execution grants do not authorize overriding the device permission profile.
			if !slices.Contains(devices, node.Connector) || (t.Name == "start_team" && node.Permission != "") {
				return nil, deniedTool
			}
		}
		switch t.Name {
		case "start_team":
			result, err := s.submitTeam(ctx, g.UserID, teamRequest{plan, str("goal"), str("request_id")})
			if err != nil {
				return nil, errors.New("invalid team request or inaccessible target")
			}
			return result, nil
		case "stop_team":
			result, err := s.stopTeam(ctx, g.UserID, run.ID)
			if err != nil {
				return nil, deniedTool
			}
			return result, nil
		default:
			return run, nil
		}
	case "create_session":
		var p project
		var r runtimeInstance
		if !operationID(str("request_id")) || ownedProjects(db, g.UserID).Take(&p, "connector_id = ? AND workspace_path = ?", deviceID, root).Error != nil || db.Take(&r, "connector_id = ? AND runtime_id = ?", deviceID, str("agent")).Error != nil {
			return nil, deniedTool
		}
		body := gin.H{"connectorId": deviceID, "projectId": p.ID, "runtimeId": r.RuntimeID, "runtime": r.RuntimeType, "content": str("prompt"), "title": str("title"), "clientMessageId": str("request_id")}
		if selection := objectValue(a["selections"]); selection != nil {
			values := gin.H{}
			for key, v := range selection {
				if key != "model" && key != "effort" || jsonText(v) == "" || len(jsonText(v)) > 256 {
					return nil, errors.New("invalid selection")
				}
				values[key] = v
			}
			body["selections"] = values
		}
		if str("model") != "" {
			body["selections"] = gin.H{"model": str("model")}
		}
		result, err := action(s.legacyCreateSession(true), body)
		if err != nil {
			return nil, err
		}
		obj, err := decodeObject(result.(json.RawMessage))
		if err != nil {
			return nil, errors.New("invalid create result")
		}
		if reply := objectValue(obj["connectorResult"]); reply["ok"] == false {
			return nil, errors.New("agent rejected creation: " + jsonText(reply["code"]))
		}
		return gin.H{"session": obj["session"]}, nil
	}
	var row session
	if ownedSessions(db, g.UserID).Take(&row, "sessions.id = ? AND connector_id IN ?", sid, devices).Error != nil {
		return nil, deniedTool
	}
	switch t.Name {
	case "send_message":
		if !operationID(str("request_id")) {
			return nil, deniedTool
		}
		body := gin.H{"clientMessageId": str("request_id"), "content": str("text"), "queue": "auto", "expectedTurnId": str("expected_turn_id")}
		switch str("delivery") {
		case "steer":
			return action(s.steerSession, body)
		case "auto", "queue", "":
			return action(s.sendMessage, body)
		default:
			return nil, errors.New("invalid mode")
		}
	case "stop_session":
		if row.RuntimeType == "codex" && str("expected_turn_id") == "" {
			return nil, errors.New("read_session and supply expected_turn_id")
		}
		return action(s.interruptSession, gin.H{"expectedTurnId": str("expected_turn_id")})
	case "answer_approval":
		input := a["input"]
		if input == nil {
			input = a["answers"]
		}
		return action(s.respondNotice, gin.H{"actionId": str("action_id"), "input": input})
	case "read_session", "wait_session":
		return s.toolSession(c, g, row, t.Name == "wait_session", a)
	}
	return nil, deniedTool
}

func (s *Server) toolSession(c *gin.Context, g toolGrant, row session, wait bool, a map[string]any) (any, error) {
	ctx := c.Request.Context()
	db := s.db.WithContext(ctx)
	after, ok := safeRevision(a["after_turn_seq"])
	if wait && a["after_turn_seq"] != nil && !ok {
		return nil, errors.New("invalid after_turn_seq")
	}
	ms, _ := safeRevision(a["timeout_ms"])
	if secs, _ := safeRevision(a["timeout_seconds"]); secs > 0 {
		ms = min(secs, 55) * 1000
	}
	if ms <= 0 {
		ms = 10000
	}
	deadline := time.Now().Add(time.Duration(min(ms, 55000)) * time.Millisecond)
	timedOut := false
	var wake <-chan struct{}
	if wait {
		sub, release := s.streams.subscribe("wait:" + row.ID)
		defer release()
		if sub != nil {
			wake = sub.wake
		}
	}
	for {
		if !s.hub.Online(row.ConnectorID) {
			break
		}
		state := s.currentLive(row).state
		if state == nil {
			_ = s.fetchState(ctx, row, s.hub.OnlinePeer(row.ConnectorID))
			state = s.currentLive(row).state
		}
		status := jsonText(state["status"])
		if !wait || !row.Takeover || status == "waiting_approval" || status == "waiting" || status == "blocked" || status == "error" || (a["after_turn_seq"] == nil || row.LatestTurnEndSeq > after) && status == "idle" {
			break
		}
		if time.Now().After(deadline) {
			timedOut = true
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.streams.done:
			return nil, context.Canceled
		case <-wake:
		case <-time.After(min(2*time.Second, time.Until(deadline))):
		}
		if db.Select("id").Take(&toolGrant{}, "id = ? AND expires_at > ?", g.ID, clock()).Error != nil || ownedSessions(db, g.UserID).Take(&row, "sessions.id = ?", row.ID).Error != nil {
			return nil, deniedTool
		}
	}
	items, more, err := timelinePage(db, row.ID, "", 0, 0, 30)
	if err != nil {
		return nil, deniedTool
	}
	live := s.currentLive(row)
	turn := controlTurn(live.state)
	notices := live.noticeList()
	if peer := s.hub.OnlinePeer(row.ConnectorID); peer != nil {
		if row.RuntimeType == "codex" {
			if caps, err := s.fetchCapabilities(ctx, row, peer); err == nil {
				turn = controlTurn(caps)
			}
		}
		if latest, err := s.fetchNotices(ctx, row, peer); err == nil {
			notices = latest
		}
	}
	// Expose only the conversation by default. Tool traces may contain sensitive payloads.
	messages := []gin.H{}
	for _, item := range items {
		view := timelineBody(item)
		if view["type"] == "message" && (view["role"] == "user" || view["role"] == "assistant") {
			messages = append(messages, gin.H{"role": view["role"], "text": objectValue(view["content"])["text"], "status": view["status"]})
		}
	}
	return gin.H{"session": s.presentSession(row), "turn_seq": row.LatestTurnEndSeq, "turn_id": turn, "timed_out": timedOut, "items": messages, "more": more, "pending_interactions": notices}, nil
}
