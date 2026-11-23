package server

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMySQLShellTerminalAndFileTransfer(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "terminal-owner@example.org").AccessToken
	other := a.signup(t, "terminal-other@example.org").AccessToken
	dev := a.enroll(t, owner)
	root := "/workspace"
	const file = "binary\x00payload"
	head := "/connectors/" + dev.id
	receivedFrames := make(chan map[string]any, 4)
	callbackErrors := make(chan error, 2)
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		switch req.Method {
		case "shell.exec":
			return map[string]any{"stdout": "done", "stderr": "", "exitCode": 0}
		case "shell.task.start":
			return map[string]any{"accepted": true}
		case "terminal.create":
			return map[string]any{"terminalId": req.Params["terminalId"], "status": "running", "cols": 80, "rows": 24}
		case "terminal.relay.connect":
			go func() {
				address := "ws" + strings.TrimPrefix(a.http.URL, "http") + apiPrefix + "/connector/terminals/" + jsonText(req.Params["terminalId"]) +
					"/relay?token=" + url.QueryEscape(jsonText(req.Params["token"]))
				relay, _, err := websocket.DefaultDialer.Dial(address, nil)
				if err != nil {
					callbackErrors <- err
					return
				}
				defer relay.Close()
				var start map[string]any
				if err := relay.ReadJSON(&start); err != nil || start["mode"] != "attach" {
					callbackErrors <- fmt.Errorf("relay start: %v, %v", start, err)
					return
				}
				for {
					var frame map[string]any
					if err := relay.ReadJSON(&frame); err != nil {
						return
					}
					switch frame["type"] {
					case "snapshot":
						snapshot := map[string]any{"seq": 4, "dataBase64": base64.StdEncoding.EncodeToString([]byte("first\x1b[0m")),
							"terminal": map[string]any{"status": "running"}}
						if err := relay.WriteJSON(map[string]any{"type": "response", "requestId": frame["requestId"], "ok": true, "result": snapshot}); err != nil {
							return
						}
						_ = relay.WriteJSON(map[string]any{"type": "output", "seq": 5, "data": base64.StdEncoding.EncodeToString([]byte{0, 255, 10})})
					case "input", "resize":
						receivedFrames <- frame
						if frame["type"] == "resize" {
							_ = relay.WriteJSON(map[string]any{"type": "exit", "exitCode": 7, "reason": "exit"})
						}
					}
				}
			}()
			return map[string]any{"connected": true}
		case "terminal.close":
			return map[string]any{"closed": true}
		case "fs.prepareDownload":
			return map[string]any{"path": "/workspace/data.bin", "name": "data.bin", "size": len(file), "sha256": digest(file)}
		case "fs.readText":
			return map[string]any{"path": req.Params["path"], "content": "fenced preview"}
		case "fs.uploadPreparedDownload":
			go func() {
				path := strings.TrimPrefix(jsonText(req.Params["uploadUrl"]), apiPrefix)
				reply := a.send("PUT", path+"?token="+url.QueryEscape(jsonText(req.Params["token"])), "Bearer "+dev.token, "application/octet-stream", []byte(file))
				if reply.err != nil || reply.status != 200 {
					callbackErrors <- fmt.Errorf("upload callback: %v, %d, %s", reply.err, reply.status, reply.body)
				}
			}()
			return map[string]any{"accepted": true}
		default:
			return map[string]any{}
		}
	})
	commands := map[string]any{"command": "echo done", "timeoutMs": 5000}
	a.json("POST", head+"/shell/exec?root="+url.QueryEscape(root), owner, commands).expect(t, 200, nil)
	var task struct{ TaskID string }
	a.json("POST", head+"/shell/tasks?root="+url.QueryEscape(root), owner, commands).expect(t, 200, &task)
	a.ingest(t, dev, inputNotice("shell.task.completed", map[string]any{"taskId": task.TaskID, "sessionId": "browse_" + dev.id,
		"status": "completed", "result": map[string]any{"exitCode": 0, "stdout": "done"}}))
	a.json("GET", head+"/shell/tasks/"+task.TaskID+"/wait", other, nil).expect(t, 404, nil)
	a.json("GET", head+"/shell/tasks/"+task.TaskID+"/wait", owner, nil).expect(t, 200, nil)
	var preview struct{ PreviewToken string }
	a.json("POST", head+"/fs/preview-token?root="+url.QueryEscape(root), owner, map[string]any{"path": "one.txt"}).expect(t, 200, &preview)
	var access struct{ PreviewAccessToken string }
	a.json("POST", "/connectors/fs/preview-session", "", map[string]any{"previewToken": preview.PreviewToken}).expect(t, 200, &access)
	text := a.json("POST", "/connectors/fs/preview/readText", "", map[string]any{"previewAccessToken": access.PreviewAccessToken, "path": "/ignored"})
	text.expect(t, 200, nil)
	if !bytes.Contains(text.body, []byte("/workspace/one.txt")) || bytes.Contains(text.body, []byte("/ignored")) {
		t.Fatalf("preview path escaped its grant: %s", text.body)
	}
	var download struct{ Result struct{ DownloadURL string } }
	a.json("POST", head+"/fs/read?root="+url.QueryEscape(root), owner, map[string]any{"path": "data.bin"}).expect(t, 200, &download)
	fileReply := a.json("GET", strings.TrimPrefix(download.Result.DownloadURL, apiPrefix), owner, nil)
	fileReply.expect(t, 200, nil)
	if string(fileReply.body) != file {
		t.Fatalf("transfer content = %q", fileReply.body)
	}
	var term struct{ Result struct{ TerminalID string } }
	a.json("POST", head+"/terminals-v2?root="+url.QueryEscape(root), owner, map[string]any{"cols": 80, "rows": 24}).expect(t, 200, &term)
	terminal := head + "/terminals-v2/" + term.Result.TerminalID
	a.json("GET", terminal+"/snapshot", other, nil).expect(t, 404, nil)
	ws, _, err := a.dial(terminal+"/stream", "", owner)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	replay := receiveKind(t, ws, "replay")
	if replay["data"] != base64.StdEncoding.EncodeToString([]byte("first\x1b[0m")) {
		t.Fatalf("replay: %+v", replay)
	}
	output := receiveKind(t, ws, "output")
	if output["data"] != base64.StdEncoding.EncodeToString([]byte{0, 255, 10}) {
		t.Fatalf("output: %+v", output)
	}
	if err := ws.WriteJSON(map[string]any{"type": "input", "data": "YQo="}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteJSON(map[string]any{"type": "resize", "cols": 110, "rows": 32}); err != nil {
		t.Fatal(err)
	}
	exit := receiveKind(t, ws, "exit")
	if valueNumber(exit["exitCode"]) != 7 {
		t.Fatalf("exit: %+v", exit)
	}
	for _, kind := range []string{"input", "resize"} {
		select {
		case frame := <-receivedFrames:
			if frame["type"] != kind {
				t.Fatalf("frame: %+v", frame)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("missing %s", kind)
		}
	}
	a.json("DELETE", terminal, owner, nil).expect(t, 200, nil)
	select {
	case err := <-callbackErrors:
		t.Fatal(err)
	default:
	}
}

func TestMySQLModelSwitchAndRollback(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "model-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	// Freeze the initial adapter descriptor and its saved native credentials.
	now := clock()
	initial := runtimeInstance{ConnectorID: dev.id, RuntimeID: "codex", RuntimeType: "codex", Name: "Codex", Status: "stopped",
		ConfigRevision: 1, CreatedAt: now, UpdatedAt: now}
	native := map[string]any{"gateway": map[string]any{"apiKey": "native-private", "baseUrl": "https://native.invalid/v1"}}
	var err error
	initial.SealedConfig, err = a.sealRuntimeConfig(initial, native)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := map[string]any{"available": true, "displayName": "Codex", "instancePolicy": "single", "configSchema": map[string]any{"defaults": map[string]any{}},
		"modelConnection": map[string]any{"scope": "native_global", "configField": "gateway", "protocols": []string{"openai_responses"}}}
	if err := a.db.Create(&runtimeTypeRecord{ConnectorID: dev.id, RuntimeType: "codex", Descriptor: jsonBytes(descriptor), Present: true, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := a.db.Create(&initial).Error; err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 1)
	fences := make(chan int64, 8)
	var lock sync.Mutex
	current := native
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		switch req.Method {
		case "connector.deviceSettings.apply":
			ready <- struct{}{}
		case "runtime.validateConfig":
			return map[string]any{"valid": true}
		case "runtime.start":
			revision, _ := safeRevision(req.Params["switchRevision"])
			fences <- revision
			next := objectValue(req.Params["config"])
			if objectValue(next["gateway"])["apiKey"] != "failed-private" {
				lock.Lock()
				current = next
				lock.Unlock()
			}
			return map[string]any{"status": "running"}
		case "runtime.config":
			lock.Lock()
			defer lock.Unlock()
			return map[string]any{"running": true, "config": map[string]any{"values": current}}
		}
		return map[string]any{}
	})
	select {
	case <-ready:
	case <-time.After(4 * time.Second):
		t.Fatal("runtime peer did not attach")
	}
	if err := a.db.Model(&initial).UpdateColumns(map[string]any{"active": true, "status": "running"}).Error; err != nil {
		t.Fatal(err)
	}
	profileInput := func(key string) map[string]any {
		return map[string]any{"name": "Gateway", "apiKey": key, "offers": []any{map[string]any{"format": "openai_responses", "baseUrl": "https://gateway.invalid/v1",
			"models": []map[string]any{{"id": "small-model"}}}}}
	}
	type profileView struct {
		ID   string
		ETag string
	}
	var profile, broken profileView
	first := a.json("POST", "/model-profiles", owner, profileInput("managed-private"))
	first.expect(t, 201, &profile)
	if bytes.Contains(first.body, []byte("managed-private")) {
		t.Fatal("private profile key leaked")
	}
	a.json("POST", "/model-profiles", owner, profileInput("failed-private")).expect(t, 201, &broken)
	path := "/model-config/channel/runtimes/" + dev.id + "/codex"
	a.json("PUT", path, owner, map[string]any{"channel": profile.ID}).expect(t, 409, nil)
	a.json("PUT", path, owner, map[string]any{"channel": profile.ID, "confirmNativeGlobal": true}).expect(t, 200, nil)
	currentAssignment := func() modelAssignment {
		var value modelAssignment
		_ = a.db.Take(&value, "connector_id = ? AND runtime_id = ?", dev.id, "codex").Error
		return value
	}
	waitWorkflow(t, func() bool { r := currentAssignment(); return r.State == "applied" && r.Actual == profile.ID })
	a.json("PUT", path, owner, map[string]any{"channel": broken.ID, "confirmNativeGlobal": true}).expect(t, 200, nil)
	waitWorkflow(t, func() bool { return currentAssignment().State == "switching" })
	waitWorkflow(t, func() bool { return len(fences) >= 2 })
	if err := a.db.Model(&modelAssignment{}).Where("connector_id = ?", dev.id).UpdateColumn("updated_at", clock().Add(-2*time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	waitWorkflow(t, func() bool {
		a.json("GET", "/model-config/channel", owner, nil).expect(t, 200, nil)
		r := currentAssignment()
		return r.State == "restored" && r.Actual == profile.ID
	})
	a.json("PUT", path, owner, map[string]any{"channel": "native"}).expect(t, 200, nil)
	waitWorkflow(t, func() bool { r := currentAssignment(); return r.State == "applied" && r.Actual == "native" })
	if len(fences) != 4 {
		t.Fatalf("expected four fenced dispatches, got %d", len(fences))
	}
	var previous int64
	for range 4 {
		revision := <-fences
		if revision <= previous {
			t.Fatalf("switch fence %d after %d", revision, previous)
		}
		previous = revision
	}
	lock.Lock()
	defer lock.Unlock()
	if objectValue(current["gateway"])["apiKey"] != "native-private" {
		t.Fatal("native configuration did not return")
	}
}

func TestMySQLTokensCallbackBindsBrowserAndIssuer(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "tokens-owner@example.org").AccessToken
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := ""
		switch r.URL.Path {
		case "/api/v1/oauth/token":
			if r.ParseForm() != nil || r.Form.Get("code") != "fixture-code" || len(r.Form.Get("code_verifier")) < 43 {
				http.Error(w, "invalid request", 400)
				return
			}
			body = `{"access_token":"private-access","refresh_token":"private-refresh","expires_in":3600}`
		case "/api/v1/me":
			body = `{"id":"account-1","displayName":"Fixture","email":"fixture@example.org","secret":"private-account-data"}`
		case "/api/v1/keys/managed":
			body = `{"key":{"id":"managed-key"},"secret":"private-managed-key"}`
		case "/v1/models":
			body = `{"data":[{"id":"example"}]}`
		case "/api/v1/oauth/revoke":
			body = `{}`
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer issuer.Close()
	a.json("PUT", "/admin/integrations/tokens", owner, map[string]any{"tokensUrl": issuer.URL}).expect(t, 200, nil)
	var start struct{ StartURL string }
	a.json("POST", "/integrations/tokens/link", owner, nil).expect(t, 200, &start)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	started, err := client.Get(start.StartURL)
	if err != nil {
		t.Fatal(err)
	}
	defer started.Body.Close()
	if started.StatusCode != 302 || len(started.Cookies()) != 1 {
		t.Fatal("no browser-bound authorization")
	}
	location, err := started.Location()
	if err != nil || location.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("missing PKCE challenge: %v", err)
	}
	state := location.Query().Get("state")
	callback := a.http.URL + tokensCallbackPath + "?" + url.Values{"state": {state}, "iss": {issuer.URL}, "code": {"fixture-code"}}.Encode()
	unbound, err := client.Get(callback)
	if err != nil {
		t.Fatal(err)
	}
	defer unbound.Body.Close()
	if !strings.Contains(unbound.Header.Get("Location"), "invalid_state") {
		t.Fatal("callback accepted the wrong browser")
	}
	req, err := http.NewRequest("GET", callback, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(started.Cookies()[0])
	linked, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer linked.Body.Close()
	if linked.Header.Get("Location") != issuer.URL+"/oauth/done/" {
		t.Fatalf("callback: %s", linked.Header.Get("Location"))
	}
	overview := a.json("GET", "/model-profiles", owner, nil)
	overview.expect(t, 200, nil)
	if !bytes.Contains(overview.body, []byte("example")) || bytes.Contains(overview.body, []byte("private-")) {
		t.Fatalf("bad profile: %s", overview.body)
	}
	a.json("DELETE", "/integrations/tokens/link", owner, nil).expect(t, 409, nil)
	a.json("PUT", "/model-config/channel", owner, map[string]any{"channel": "native"}).expect(t, 200, nil)
	a.json("DELETE", "/integrations/tokens/link", owner, nil).expect(t, 200, nil)
}
