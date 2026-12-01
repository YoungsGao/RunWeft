package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type enrolledDevice struct{ id, token string }

func (a testApp) enroll(t *testing.T, owner string) enrolledDevice {
	t.Helper()
	var device struct {
		Connector      deviceView
		ConnectorToken string
	}
	a.json("POST", "/connectors", owner, map[string]string{"name": "Test device"}).expect(t, 200, &device)
	var access struct{ AccessToken string }
	a.send("POST", "/connector/auth", "Connector "+device.Connector.ID+":"+device.ConnectorToken, "", nil).expect(t, 200, &access)
	return enrolledDevice{device.Connector.ID, access.AccessToken}
}

func inputNotice(method string, params any) map[string]any {
	return map[string]any{"method": method, "params": params}
}

func (a testApp) ingest(t *testing.T, dev enrolledDevice, items ...map[string]any) {
	t.Helper()
	var reply struct {
		Accepted int
		Rejected []rejection
	}
	a.json("POST", "/connector/ingest", dev.token, map[string]any{"notifications": items}).expect(t, 200, &reply)
	if reply.Accepted != len(items) || len(reply.Rejected) > 0 {
		t.Fatalf("ingest rejected items: %+v", reply.Rejected)
	}
}

func sessionInput(id, runtime, instance, workspace string) map[string]any {
	return map[string]any{"sessionId": id, "runtime": runtime, "runtimeId": instance, "externalSessionId": "native-" + id, "cwd": workspace, "title": "Imported"}
}

func itemInput(sessionID, id, hash string, order, revision int) map[string]any {
	return map[string]any{"id": id, "sessionId": sessionID, "type": "message", "status": "done", "role": "assistant",
		"content": map[string]any{"value": json.Number("9007199254740993"), "text": hash}, "source": map[string]any{"runtime": "codex", "itemId": id},
		"orderSeq": order, "revision": revision, "contentHash": hash}
}

func withItem(sessionID string, item map[string]any) map[string]any {
	return inputNotice("timeline.itemUpsert", map[string]any{"sessionId": sessionID, "item": item})
}

func (a testApp) issueTicket(t *testing.T, owner string, scope map[string]any) string {
	t.Helper()
	var r struct{ Ticket string }
	a.json("POST", "/ws-ticket", owner, map[string]any{"clientId": "local-tests", "scope": scope}).expect(t, 200, &r)
	return r.Ticket
}

func (a testApp) dial(path, ticket, access string) (*websocket.Conn, *http.Response, error) {
	wsURL := "ws" + strings.TrimPrefix(a.http.URL, "http") + apiPrefix + path
	if ticket != "" {
		wsURL += "?ticket=" + url.QueryEscape(ticket)
	}
	headers := http.Header{}
	if access != "" {
		headers.Set("Authorization", "Bearer "+access)
	}
	return websocket.DefaultDialer.Dial(wsURL, headers)
}

func receiveKind(t *testing.T, ws *websocket.Conn, kind string) map[string]any {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(6 * time.Second))
	for range 30 {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for %s: %v", kind, err)
		}
		value, err := decodeObject(raw)
		if err != nil {
			t.Fatal(err)
		}
		if jsonText(value["type"]) == kind {
			return value
		}
	}
	t.Fatalf("did not receive %s", kind)
	return nil
}

func TestMySQLSessionTimelineRecovery(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "session-owner@example.org").AccessToken
	other := a.signup(t, "session-other@example.org").AccessToken
	dev := a.enroll(t, owner)
	foreign := a.enroll(t, other)
	var created struct{ Project struct{ ID string } }
	a.json("POST", "/projects", owner, map[string]any{"name": "Workspace", "workspacePath": "/lab/example", "connectorId": dev.id}).expect(t, 200, &created)
	projectURL := "/projects/" + created.Project.ID
	dash := a.issueTicket(t, owner, map[string]any{"dashboard": true})
	dashboard, _, err := a.dial("/dashboard/ws", dash, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dashboard.Close() })
	if payload := receiveKind(t, dashboard, "dashboard.snapshot"); len(payload["sessions"].([]any)) != 0 {
		t.Fatal("unexpected initial dashboard entries")
	}
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput("ss-main", "codex", "codex", "/lab/example")),
		inputNotice("session.meta.upsert", sessionInput("ss-second", "codex", "codex", "/lab/example")))
	receiveKind(t, dashboard, "dashboard.snapshot")
	a.json("GET", "/sessions/ss-main/meta", other, nil).expect(t, 404, nil)
	a.json("POST", "/ws-ticket", other, map[string]any{"clientId": "wrong", "scope": map[string]string{"sessionId": "ss-main"}}).expect(t, 404, nil)
	var pages struct {
		Sessions   []json.RawMessage
		HasMore    bool
		NextCursor string
	}
	a.json("GET", projectURL+"/sessions?limit=1", owner, nil).expect(t, 200, &pages)
	if !pages.HasMore || len(pages.Sessions) != 1 || pages.NextCursor == "" {
		t.Fatalf("invalid page: %+v", pages)
	}
	first := string(pages.Sessions[0])
	a.json("GET", projectURL+"/sessions?limit=1&cursor="+url.QueryEscape(pages.NextCursor), owner, nil).expect(t, 200, &pages)
	if pages.HasMore || len(pages.Sessions) != 1 || first == string(pages.Sessions[0]) {
		t.Fatal("keyset paging repeated a session")
	}
	a.json("PATCH", "/sessions/ss-main/meta", owner, map[string]any{"title": "My title", "pinned": true}).expect(t, 200, nil)
	// A native alias with the same native ID is routed to the first session.
	alias := sessionInput("ss-alias", "codex", "codex", "/lab/example")
	alias["externalSessionId"] = "native-ss-main"
	a.ingest(t, dev, inputNotice("session.meta.upsert", alias))
	a.json("GET", "/sessions/ss-alias/meta", owner, nil).expect(t, 404, nil)
	if r := a.json("GET", "/sessions/ss-main/meta", owner, nil); !bytes.Contains(r.body, []byte("My title")) {
		t.Fatal("import replaced a local title")
	}

	a.json("POST", "/sessions/archive", owner, []string{"ss-main", "ss-unknown"}).expect(t, 200, nil)
	a.json("POST", "/sessions/unarchive", owner, []string{"ss-main"}).expect(t, 200, nil)
	a.ingest(t, dev, inputNotice("session.turnEnded", map[string]string{"sessionId": "ss-main", "turnId": "turn-one", "outcome": "completed"}))
	var metadata struct{ Session struct{ Unread bool } }
	a.json("GET", "/sessions/ss-main/meta", owner, nil).expect(t, 200, &metadata)
	if !metadata.Session.Unread {
		t.Fatal("turn did not mark session unread")
	}
	a.json("POST", "/sessions/read", owner, []string{"ss-main"}).expect(t, 200, nil)
	a.json("GET", "/sessions/ss-main/meta", owner, nil).expect(t, 200, &metadata)
	if metadata.Session.Unread {
		t.Fatal("mark read did not advance read position")
	}
	a.ingest(t, dev,
		inputNotice("session.inventory.begin", map[string]any{"runtime": "codex", "scanToken": "inventory-old-token"}),
		inputNotice("session.inventory.begin", map[string]any{"runtime": "codex", "scanToken": "inventory-new-token"}),
		inputNotice("session.inventory.complete", map[string]any{"runtime": "codex", "scanToken": "inventory-old-token", "complete": true, "sessions": []any{}}),
		inputNotice("session.inventory.complete", map[string]any{"runtime": "codex", "scanToken": "inventory-new-token", "complete": true,
			"sessions": []any{map[string]any{"sessionId": "ss-main", "sourceState": "available"}}}),
	)
	var source struct {
		Session struct{ SourceAvailability string }
	}
	a.json("GET", "/sessions/ss-second/meta", owner, nil).expect(t, 200, &source)
	if source.Session.SourceAvailability != "missing" {
		t.Fatal("complete scan did not mark a missing source")
	}
	a.json("GET", "/sessions/ss-main/meta", owner, nil).expect(t, 200, &source)
	if source.Session.SourceAvailability != "available" {
		t.Fatal("obsolete scan overwrote a currently observed session")
	}

	const path = "/sessions/ss-main"
	var initial struct{ EventCursor string }
	a.json("GET", path+"/snapshot", owner, nil).expect(t, 200, &initial)
	scope := map[string]any{"sessionId": "ss-main"}
	ticket := a.issueTicket(t, owner, scope)
	ws, _, err := a.dial(path+"/ws", ticket, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	receiveKind(t, ws, "session.subscribed")
	if retry, response, err := a.dial(path+"/ws", ticket, ""); err == nil || response == nil || response.StatusCode != 403 {
		if retry != nil {
			retry.Close()
		}
		t.Fatal("WebSocket ticket could be reused")
	} else {
		response.Body.Close()
	}
	a.ingest(t, dev, withItem("ss-main", itemInput("ss-main", "one", "sha-one", 1, 1)))
	firstEvent := receiveKind(t, ws, "timeline.item_created")
	if firstEvent["cursor"] == initial.EventCursor {
		t.Fatal("timeline did not advance the cursor")
	}

	foreignWrite := a.json("POST", "/connector/ingest", foreign.token, map[string]any{"notifications": []any{withItem("ss-main", itemInput("ss-main", "bad", "foreign", 3, 1))}})
	var failure struct {
		Accepted int
		Rejected []rejection
	}
	foreignWrite.expect(t, 200, &failure)
	if failure.Accepted != 0 || failure.Rejected[0].Code != "session_identity_conflict" {
		t.Fatal("foreign connector write was not refused")
	}

	old := withItem("ss-main", itemInput("ss-main", "one", "sha-one", 1, 1))
	newer := withItem("ss-main", itemInput("ss-main", "one", "sha-two", 1, 2))
	payload := map[string]any{"notifications": []any{newer, withItem("ss-main", itemInput("ss-main", "two", "sha-three", 2, 1))}}
	req, err := http.NewRequest("POST", a.http.URL+apiPrefix+"/connector/ingest", bytes.NewReader(jsonBytes(payload)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+dev.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 7 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close() // The connector lost the JSON ACK after MySQL committed.
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var before struct{ EventCursor string }
	a.json("GET", path+"/snapshot", owner, nil).expect(t, 200, &before)
	a.Close()
	restarted, err := New(context.Background(), a.db, a.config, a.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	web := httptest.NewServer(restarted.Handler())
	t.Cleanup(web.Close)
	b := testApp{restarted, web}
	b.json("POST", "/connector/ingest", dev.token, payload).expect(t, 200, nil)
	b.ingest(t, dev, old)
	var recovery recoveryResponse
	b.json("GET", path+"/events?after="+url.QueryEscape(initial.EventCursor), owner, nil).expect(t, 200, &recovery)
	if recovery.SnapshotRequired || recovery.NextCursor != before.EventCursor || len(recovery.Events) < 3 {
		t.Fatalf("unexpected recovery after restart: %+v", recovery)
	}
	var prior int64
	for _, event := range recovery.Events {
		if event.Sequence < prior {
			t.Fatal("recovery out of order")
		}
		prior = event.Sequence
	}
	timeline := b.json("GET", path+"/timeline", owner, nil)
	timeline.expect(t, 200, nil)
	if !bytes.Contains(timeline.body, []byte("9007199254740993")) || bytes.Contains(timeline.body, []byte("sha-one")) {
		t.Fatal("timeline replay lost precision or accepted an old revision")
	}
	b.ingest(t, dev, inputNotice("timeline.sync", map[string]any{"sessionId": "ss-main", "items": []any{},
		"snapshotRange": map[string]any{"afterOrderSeq": 1, "throughOrderSeq": 2}}))
	b.json("GET", path+"/events?after="+url.QueryEscape(before.EventCursor), owner, nil).expect(t, 200, &recovery)
	if !recovery.SnapshotRequired {
		t.Fatal("a deleted timeline range must fence old cursors")
	}
	write := func(id string, order int) testResponse {
		return b.json("POST", "/connector/ingest", dev.token, map[string]any{"notifications": []any{withItem("ss-main", itemInput("ss-main", id, id, order, 1))}})
	}
	done := make(chan testResponse, 2)
	go func() { done <- write("three", 3) }()
	go func() { done <- write("four", 4) }()
	(<-done).expect(t, 200, nil)
	(<-done).expect(t, 200, nil)
	var result struct {
		Items []struct {
			ID         string
			UpdatedSeq int64
		}
	}
	b.json("GET", path+"/timeline", owner, nil).expect(t, 200, &result)
	if len(result.Items) != 3 || result.Items[1].ID != "three" || result.Items[2].ID != "four" ||
		result.Items[1].UpdatedSeq == result.Items[2].UpdatedSeq {
		t.Fatal("concurrent writes lost history, display order, or sequence uniqueness")
	}
	b.json("GET", path+"/events?after=seq:01", owner, nil).expect(t, 422, nil)
	b.json("DELETE", projectURL, owner, nil).expect(t, 200, nil)
}

func TestMySQLDesktopSessionSelectionCatalogs(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "desktop-catalog-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	ws, _, err := a.dial("/connector/ws", "", dev.token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	input := sessionInput("desktop-catalog", "claude", "claude", "/lab/desktop")
	a.ingest(t, dev, inputNotice("session.meta.upsert", input))
	input["status"] = "idle"
	input["selections"] = map[string]string{"model": "desktop-model", "permission": "desktop-permission"}
	input["metadata"] = map[string]any{"source": "claude.desktop", "selectionCatalogs": map[string]any{
		"model":      map[string]any{"models": []map[string]string{{"selectionId": "desktop-model"}}},
		"permission": map[string]any{"permissions": []map[string]string{{"selectionId": "desktop-permission"}}},
	}}
	a.ingest(t, dev, inputNotice("session.state.updated", input))
	a.ingest(t, dev, inputNotice("runtime.catalog.updated", map[string]any{
		"runtime": "claude", "runtimeId": "claude", "catalogType": "model",
		"catalog": map[string]any{"models": []map[string]string{{"selectionId": "cli-model"}}},
	}))
	for _, kind := range []string{"model", "permission"} {
		var reply struct {
			Catalog map[string]any
		}
		a.json("GET", "/sessions/desktop-catalog/runtime/catalogs/"+kind, owner, nil).expect(t, 200, &reply)
		items, _ := reply.Catalog[kind+"s"].([]any)
		if len(items) != 1 || objectValue(items[0])["selectionId"] != "desktop-"+kind || reply.Catalog["runtimeId"] != "claude" {
			t.Fatalf("%s catalog does not match the desktop selection: %v", kind, reply.Catalog)
		}
	}
}

func TestMySQLRuntimeManagementAndApproval(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "runtime-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	deviceWS, _, err := a.dial("/connector/ws", "", dev.token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deviceWS.Close() })
	var dispatched atomic.Int32
	var expired atomic.Bool
	var runtimeStateOverride atomic.Value
	runtimeStateOverride.Store("waiting_approval")
	savedAnswer := make(chan map[string]any, 1)
	go func() {
		for {
			var req struct {
				ID, Method string
				Params     map[string]any
			}
			if err := deviceWS.ReadJSON(&req); err != nil {
				return
			}
			result := map[string]any{}
			ok := true
			var failure any
			capability := map[string]any{"revision": 12, "capabilities": []any{map[string]any{"capabilityId": approvalCapability},
				map[string]any{"capabilityId": "session.commands"},
				map[string]any{"capabilityId": "fixture.explicit", "version": "2", "scope": "session",
					"supported": false, "available": false, "allowed": false, "parameters": map[string]any{"name": "example"}}}}
			switch req.Method {
			case "connector.deviceSettings.apply":
				result["applied"] = true
			case "runtime.discover":
				result["runtimeTypes"] = []any{map[string]any{"runtimeType": "codex", "displayName": "Codex", "available": true,
					"instancePolicy": "multiple", "configSchema": map[string]any{"revision": 1, "schema": map[string]any{
						"type": "object", "properties": map[string]any{"apiKey": map[string]any{"type": "string", "writeOnly": true}}},
						"defaults": map[string]any{}, "uiSchema": nil, "metadata": map[string]any{}}}}
			case "runtime.validateConfig":
				result["valid"] = req.Params["config"] != nil
			case "runtime.start":
				result["status"] = "running"
			case "runtime.stop":
				result["status"] = "stopped"
			case "runtime.modelCatalog", "runtime.permissionCatalog":
				result["catalog"] = map[string]any{"items": []any{}}
			case "session.commands", "runtime.commands":
				result["commands"] = []any{map[string]any{"id": "help", "title": "Help"}}
			case "session.capabilities", "runtime.capabilities":
				result["capabilitySet"] = capability
			case "session.state":
				result["state"] = map[string]any{"status": runtimeStateOverride.Load(), "selections": map[string]string{"model": "chosen"}}
			case "session.notices":
				expiry := nowISO()
				if !expired.Load() {
					expiry = iso(clock().Add(time.Minute))
				}
				result["notices"] = []any{map[string]any{"noticeId": "approval", "sessionId": "ss-live", "type": "interaction", "title": "Choose",
					"status": "open", "expiresAt": expiry, "revision": 1, "responseRequired": true, "actions": []any{
						map[string]any{"actionId": "approve"}, map[string]any{"actionId": "reject"}, map[string]any{"actionId": "submit", "input": map[string]bool{"required": true}}},
					"context": map[string]any{"approvalSource": map[string]string{"approvalId": "runtime-provided"}}}}
			case "session.selections.update":
				result["ok"] = true
			case "interaction.respond":
				dispatched.Add(1)
				select {
				case savedAnswer <- objectValue(req.Params["inputData"]):
				default:
				}
				result["ok"] = true
			default:
				ok = false
				failure = map[string]string{"code": "unsupported", "message": "unsupported"}
			}
			if err := deviceWS.WriteJSON(map[string]any{"id": req.ID, "type": "response", "ok": ok, "result": result, "error": failure}); err != nil {
				return
			}
		}
	}()
	base := "/connectors/" + dev.id
	a.json("POST", base+"/runtime-types/discover", owner, nil).expect(t, 200, nil)
	var runtime struct {
		RuntimeID string
		Status    string
	}
	const fixtureSecret = "example-fake-test-secret"
	created := a.json("POST", base+"/runtimes", owner, map[string]any{"runtimeType": "codex", "name": "Personal",
		"config": map[string]string{"apiKey": fixtureSecret, "model": "demo"}})
	created.expect(t, 201, &runtime)
	if bytes.Contains(created.body, []byte(fixtureSecret)) || !bytes.Contains(created.body, []byte("secretFields")) {
		t.Fatal("runtime view leaked its write-only config")
	}
	path := base + "/runtimes/" + runtime.RuntimeID
	a.json("GET", path+"/commands", owner, nil).expect(t, 409, nil)
	a.json("PUT", path+"/active", owner, map[string]bool{"active": true}).expect(t, 200, &runtime)
	if runtime.Status != "running" {
		t.Fatal(runtime.Status)
	}
	a.json("GET", path+"/catalogs/model", owner, nil).expect(t, 200, nil)
	checkCapabilities := func(path, field string) {
		t.Helper()
		var body map[string]any
		a.json("GET", path, owner, nil).expect(t, 200, &body)
		entries, _ := objectValue(body[field])["capabilities"].([]any)
		if len(entries) != 3 {
			t.Fatalf("%s: expected three %s entries, got %d", path, field, len(entries))
		}
		defaults := objectValue(entries[0])
		if parameters := objectValue(defaults["parameters"]); parameters == nil || len(parameters) != 0 {
			t.Fatalf("%s: %s must include an empty parameters object for a capability without parameters", path, field)
		}
		if defaults["version"] != "1" || defaults["scope"] != "runtime" ||
			defaults["supported"] != true || defaults["available"] != true || defaults["allowed"] != true {
			t.Fatalf("%s: missing capability defaults: %v", path, defaults)
		}
		explicit := objectValue(entries[2])
		if explicit["version"] != "2" || explicit["scope"] != "session" ||
			explicit["supported"] != false || explicit["available"] != false || explicit["allowed"] != false ||
			objectValue(explicit["parameters"])["name"] != "example" {
			t.Fatalf("%s: explicit capability fields changed: %v", path, explicit)
		}
	}
	checkCapabilities(path+"/capabilities", "capabilitySet")

	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput("ss-live", "codex", runtime.RuntimeID, "/lab/live")))
	scanned := sessionInput("ss-live-scanner", "codex", runtime.RuntimeID, "/lab/live")
	scanned["externalSessionId"] = "native-ss-live"
	scanned["status"] = "running"
	a.ingest(t, dev, inputNotice("session.state.updated", scanned))
	var liveRow session
	if err := a.db.Where("id = ?", "ss-live").Take(&liveRow).Error; err != nil {
		t.Fatal(err)
	}
	if state := a.currentLive(liveRow).state; state["sessionId"] != "ss-live" || state["status"] != "running" {
		t.Fatalf("scanner state did not update the existing session: %v", state)
	}
	const session = "/sessions/ss-live"
	checkCapabilities(session+"/snapshot", "runtimeCapabilities")
	responseURL := session + "/runtime/notices/approval/respond"
	a.json("POST", responseURL, owner, map[string]string{"actionId": "approve"}).expect(t, 409, nil)
	a.json("POST", session+"/takeover", owner, nil).expect(t, 200, nil)
	a.json("GET", session+"/runtime/state", owner, nil).expect(t, 200, nil)
	for _, status := range []string{"blocked", "disconnected", "running", "waiting_approval"} {
		runtimeStateOverride.Store(status)
		var view struct{ State struct{ Status string } }
		a.json("GET", session+"/runtime/state", owner, nil).expect(t, 200, &view)
		if view.State.Status != status {
			t.Fatalf("runtime status: got %q, want %q", view.State.Status, status)
		}
	}
	a.json("GET", session+"/runtime/notices", owner, nil).expect(t, 200, nil)
	a.json("GET", session+"/runtime/commands", owner, nil).expect(t, 200, nil)
	a.json("PATCH", session+"/runtime/selections", owner, map[string]any{"selections": map[string]string{"model": "new"}}).expect(t, 200, nil)
	expired.Store(true)
	var result struct {
		OK    bool
		Error struct{ Code string }
	}
	a.json("POST", responseURL, owner, map[string]string{"actionId": "reject"}).expect(t, 200, &result)
	if result.OK || result.Error.Code != "notice_not_found" {
		t.Fatal(result)
	}
	expired.Store(false)
	a.json("POST", responseURL, owner, map[string]string{"actionId": "submit"}).expect(t, 422, nil)
	first, second := concurrentResults(func() testResponse {
		return a.json("POST", responseURL, owner, map[string]any{"actionId": "submit", "input": map[string]any{
			"answer": "blue", "approvalSource": map[string]string{"approvalId": "wrong"}}})
	})
	expectOneSuccess(t, first, second, 409, &result)
	if !result.OK || dispatched.Load() != 1 {
		t.Fatal("duplicate approval dispatched")
	}
	answer := <-savedAnswer
	if answer["answer"] != "blue" || objectValue(answer["approvalSource"])["approvalId"] != "runtime-provided" {
		t.Fatal("input did not preserve runtime context")
	}
	a.json("PUT", path+"/active", owner, map[string]bool{"active": false}).expect(t, 200, &runtime)
	if runtime.Status != "stopped" {
		t.Fatal(runtime.Status)
	}
	_ = deviceWS.Close()
	a.json("GET", session+"/runtime/capabilities", owner, nil).expect(t, 409, nil)
}
