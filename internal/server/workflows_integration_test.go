package server

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type connectorRequest struct {
	ID     string
	Method string
	Params map[string]any
}

func startWorkflowConnector(t *testing.T, a testApp, dev enrolledDevice, handle func(connectorRequest) any) *websocket.Conn {
	t.Helper()
	ws, _, err := a.dial("/connector/ws", "", dev.token)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { _ = ws.Close(); <-done })
	go func() {
		defer close(done)
		for {
			var req connectorRequest
			if err := ws.ReadJSON(&req); err != nil {
				return
			}
			if req.ID == "" {
				continue
			}
			result := handle(req)
			if req.Method == "connector.deviceSettings.apply" {
				result = map[string]any{"applied": true}
			}
			if result == nil {
				continue
			}
			if err := ws.WriteJSON(map[string]any{"id": req.ID, "type": "response", "ok": true, "result": result}); err != nil {
				return
			}
		}
	}()
	return ws
}

func workflowCapabilities(ids ...string) map[string]any {
	caps := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		caps = append(caps, map[string]any{"capabilityId": id, "version": "1", "scope": "runtime", "supported": true, "available": true, "allowed": true})
	}
	return map[string]any{"capabilitySet": map[string]any{"revision": 1, "capabilities": caps}}
}

func waitWorkflow(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func TestMySQLTakeoverUpdatesQueueCapabilityOnOpenSession(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "takeover-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	const id = "ss-takeover-queue"
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput(id, "codex", "codex", "/workspace")))
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		switch req.Method {
		case "session.state":
			return map[string]any{"state": map[string]any{"status": "running"}}
		case "session.capabilities":
			return workflowCapabilities("session.send_message")
		default:
			return map[string]any{}
		}
	})
	base := "/sessions/" + id
	a.json("GET", base+"/snapshot", owner, nil).expect(t, 200, nil)
	ticket := a.issueTicket(t, owner, map[string]any{"sessionId": id})
	stream, _, err := a.dial(base+"/ws", ticket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	readQueueCapability := func(allowed bool) {
		t.Helper()
		for {
			var event eventEnvelope
			if err := stream.ReadJSON(&event); err != nil {
				t.Fatal(err)
			}
			if event.Type != "runtime.capability.updated" {
				continue
			}
			set := objectValue(event.Payload["capabilitySet"])
			for _, entry := range set["capabilities"].([]any) {
				capability := objectValue(entry)
				if capability["capabilityId"] == "session.queue" {
					if capability["allowed"] != allowed || capability["available"] != true {
						t.Fatalf("queue capability: %+v", capability)
					}
					return
				}
			}
			t.Fatal("session.queue missing from update")
		}
	}
	a.json("POST", base+"/takeover", owner, nil).expect(t, 200, nil)
	readQueueCapability(true)
	message := map[string]any{"content": "send after the active turn", "clientMessageId": "after-takeover", "queue": "auto"}
	if res := a.json("POST", base+"/runtime/messages", owner, message); res.status != 200 || !bytes.Contains(res.body, []byte(`"delivery":"queued"`)) {
		t.Fatalf("message was not queued: %d %s", res.status, res.body)
	}
	a.json("DELETE", base+"/takeover", owner, nil).expect(t, 200, nil)
	readQueueCapability(false)
}

func TestMySQLQueueAndUnknownDelivery(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "queue-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput("ss-queue", "codex", "codex", "/workspace")))
	if err := a.db.Model(&session{}).Where("id = ?", "ss-queue").UpdateColumn("takeover", true).Error; err != nil {
		t.Fatal(err)
	}
	var running atomic.Bool
	running.Store(true)
	sent := make(chan string, 8)
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		switch req.Method {
		case "session.state":
			status := "idle"
			if running.Load() {
				status = "running"
			}
			return map[string]any{"state": map[string]any{"status": status}}
		case "session.capabilities":
			return workflowCapabilities("session.send_message", "session.interrupt", "session.steer")
		case "session.send_message":
			id := jsonText(req.Params["clientMessageId"])
			sent <- id
			running.Store(true)
			if id == "lost-ack" {
				return nil
			}
			return map[string]any{"ok": true, "delivery": "sent", "clientMessageId": id}
		case "session.interrupt":
			running.Store(false)
			return map[string]any{"ok": true}
		default:
			return map[string]any{}
		}
	})
	base := "/sessions/ss-queue/runtime"
	a.json("POST", base+"/queue/pause", owner, nil).expect(t, 200, nil)
	input := map[string]any{"content": "queued one", "clientMessageId": "one", "queue": "auto"}
	a.json("POST", base+"/messages", owner, input).expect(t, 200, nil)
	input = map[string]any{"content": "queued two", "clientMessageId": "two", "queue": "auto"}
	a.json("POST", base+"/messages", owner, input).expect(t, 200, nil)
	var state struct {
		Paused bool
		Items  []struct {
			MessageID       string
			ClientMessageID string
		}
	}
	a.json("GET", base+"/queue", owner, nil).expect(t, 200, &state)
	if !state.Paused || len(state.Items) != 2 {
		t.Fatalf("queue: %+v", state)
	}
	one, two := state.Items[0].MessageID, state.Items[1].MessageID
	a.json("PATCH", base+"/queue/"+two, owner, map[string]any{"content": "edited two"}).expect(t, 200, nil)
	a.json("PUT", base+"/queue/order", owner, map[string]any{"messageIds": []string{two, one}}).expect(t, 200, nil)
	a.json("DELETE", base+"/queue/"+one, owner, nil).expect(t, 200, nil)
	a.json("POST", base+"/interrupt", owner, nil).expect(t, 200, nil)
	select {
	case id := <-sent:
		t.Fatalf("paused queue dispatched %s", id)
	default:
	}
	a.json("POST", base+"/queue/resume", owner, nil).expect(t, 200, nil)
	select {
	case id := <-sent:
		if id != "two" {
			t.Fatalf("unexpected message %s", id)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("queue did not send")
	}
	waitWorkflow(t, func() bool {
		a.json("GET", base+"/queue", owner, nil).expect(t, 200, &state)
		return len(state.Items) == 0
	})
	running.Store(false)
	a.ingest(t, dev, inputNotice("session.turnEnded", map[string]any{"sessionId": "ss-queue", "turnId": "two-turn", "outcome": "completed"}))
	lost := map[string]any{"content": "delivered but reply lost", "clientMessageId": "lost-ack"}
	a.json("POST", base+"/messages", owner, lost).expect(t, 503, nil)
	if id := <-sent; id != "lost-ack" {
		t.Fatalf("unexpected message %s", id)
	}
	a.json("POST", base+"/messages", owner, lost).expect(t, 409, nil)
	item := itemInput("ss-queue", "user-message", strings.Repeat("a", 64), 2, 1)
	item["role"] = "user"
	item["source"].(map[string]any)["clientMessageId"] = "lost-ack"
	a.ingest(t, dev, withItem("ss-queue", item))
	reply := a.json("POST", base+"/messages", owner, lost)
	reply.expect(t, 200, nil)
	if !bytes.Contains(reply.body, []byte(`"delivery":"sent"`)) {
		t.Fatalf("wrong reconciliation: %s", reply.body)
	}
	ticket := a.issueTicket(t, owner, map[string]any{"sessionId": "ss-queue"})
	stream, _, err := a.dial("/sessions/ss-queue/ws", ticket, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	receiveKind(t, stream, "session.subscribed")
	partial := itemInput("ss-queue", "assistant-stream", "partial", 3, 1)
	partial["status"] = "running"
	a.ingest(t, dev, withItem("ss-queue", partial))
	if frame := receiveKind(t, stream, "timeline.item_created"); !strings.Contains(fmt.Sprint(frame["payload"]), "assistant-stream") {
		t.Fatalf("wrong partial stream frame: %+v", frame)
	}
	a.json("POST", base+"/interrupt", owner, nil).expect(t, 200, nil)
	a.ingest(t, dev, withItem("ss-queue", itemInput("ss-queue", "assistant-stream", "final", 3, 2)),
		inputNotice("session.turnEnded", map[string]any{"sessionId": "ss-queue", "turnId": "lost-turn", "outcome": "interrupted"}))
	if frame := receiveKind(t, stream, "timeline.item_updated"); !strings.Contains(fmt.Sprint(frame["payload"]), "assistant-stream") {
		t.Fatalf("wrong final stream frame: %+v", frame)
	}
	select {
	case id := <-sent:
		t.Fatalf("duplicate dispatch %s", id)
	default:
	}
}

func TestMySQLPreparedCreationAndPlanRevisions(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "workflow-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	var projectResult struct{ Project struct{ ID string } }
	a.json("POST", "/projects", owner, map[string]any{"name": "Workspace", "workspacePath": "/workspace", "connectorId": dev.id}).expect(t, 200, &projectResult)
	now := clock()
	if err := a.db.Create(&runtimeInstance{ConnectorID: dev.id, RuntimeID: "codex", RuntimeType: "codex", Name: "Codex", Status: "stopped", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	var creations atomic.Int32
	var goals atomic.Int32
	ready := make(chan struct{}, 1)
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		switch req.Method {
		case "connector.deviceSettings.apply":
			ready <- struct{}{}
			return nil
		case "runtime.capabilities":
			return workflowCapabilities("runtime.workspace.prepare")
		case "workspace.prepare", "workspace.preparation.get":
			return map[string]any{"phase": "ready", "revision": 2, "preparationId": req.Params["preparationId"]}
		case "workspace.preparation.reserve":
			if req.Params["platformSessionId"] == nil || req.Params["expectedRevision"] != float64(2) {
				return map[string]any{"reserved": false, "failure": map[string]any{"code": "invalid", "message": "bad fence"}}
			}
			return map[string]any{"reserved": true}
		case "session.creation.begin":
			creations.Add(1)
			return map[string]any{"phase": "complete", "revision": 3, "created": true, "messageAccepted": true,
				"sessionId": req.Params["sessionId"], "externalSessionId": "native-created"}
		case "session.goal.execute":
			goals.Add(1)
			value := objectValue(req.Params["request"])
			return map[string]any{"operationId": value["operationId"], "outcome": "applied", "ok": true}
		default:
			return map[string]any{}
		}
	})
	select {
	case <-ready:
	case <-time.After(4 * time.Second):
		t.Fatal("connector did not complete attachment")
	}
	if err := a.db.Model(&runtimeInstance{}).Where("connector_id = ?", dev.id).UpdateColumns(map[string]any{"active": true, "status": "running"}).Error; err != nil {
		t.Fatal(err)
	}
	var prepared struct {
		ID    string
		State map[string]any
	}
	a.json("POST", "/runtime-workflows/preparations", owner, map[string]any{"connectorId": dev.id, "runtimeId": "codex", "projectId": projectResult.Project.ID,
		"clientPreparationId": "prep-one"}).expect(t, 202, &prepared)
	if prepared.ID == "" || prepared.State["phase"] != "ready" {
		t.Fatalf("preparation: %+v", prepared)
	}
	creation := map[string]any{"preparationId": prepared.ID, "createOperationId": "creation-one", "expectedRevision": 1, "catalogRevision": 1,
		"selections": map[string]any{}, "clientMessageId": "first-message", "content": "hello"}
	a.json("POST", "/runtime-workflows/creations", owner, creation).expect(t, 409, nil)
	creation["expectedRevision"] = 2
	var created struct {
		SessionID string
		State     map[string]any
	}
	a.json("POST", "/runtime-workflows/creations", owner, creation).expect(t, 202, &created)
	if created.SessionID == "" || created.State["messageAccepted"] != true {
		t.Fatalf("creation: %+v", created)
	}
	a.json("POST", "/runtime-workflows/creations", owner, creation).expect(t, 202, nil)
	if creations.Load() != 1 {
		t.Fatal("duplicated session creation")
	}
	plan := func(revision int, text string) map[string]any {
		return map[string]any{"sessionId": created.SessionID, "runtime": "codex", "runtimeId": "codex", "revision": revision, "epoch": "epoch-one",
			"effectiveMode": "plan", "freshness": "fresh", "proposal": map[string]any{"planId": "lesson", "revision": 1, "markdown": text,
				"title": "Lesson", "contentState": "ready", "contentHash": "sha256:" + digest(text)}}
	}
	a.ingest(t, dev, inputNotice("session.planning.updated", plan(3, "# First draft")))
	a.ingest(t, dev, inputNotice("session.planning.updated", plan(2, "# Old event")))
	resp := a.json("GET", "/sessions/"+created.SessionID+"/plans/lesson/1/markdown", owner, nil)
	resp.expect(t, 200, nil)
	if string(resp.body) != "# First draft" {
		t.Fatalf("changed plan: %s", resp.body)
	}
	conflict := a.json("POST", "/connector/ingest", dev.token, map[string]any{"notifications": []any{inputNotice("session.planning.updated", plan(4, "# Collision"))}})
	conflict.expect(t, 200, nil)
	if !bytes.Contains(conflict.body, []byte(`"accepted":0`)) {
		t.Fatalf("mutable plan: %s", conflict.body)
	}
	goalState := func(sourceRevision, revision int, objective string) map[string]any {
		return map[string]any{"sessionId": created.SessionID, "runtime": "codex", "runtimeId": "codex", "revision": revision,
			"bindingGeneration": 1, "sourceEpoch": "source-one", "sourceRevision": sourceRevision, "freshness": "fresh",
			"goal": map[string]any{"id": "goal", "objective": objective, "status": "active"}}
	}
	a.ingest(t, dev, inputNotice("session.goal.updated", goalState(4, 2, "keep newer goal")))
	a.ingest(t, dev, inputNotice("session.goal.updated", goalState(3, 99, "older source value")))
	goalAPI := "/sessions/" + created.SessionID + "/goal"
	state := a.json("GET", goalAPI, owner, nil)
	state.expect(t, 200, nil)
	if !bytes.Contains(state.body, []byte("keep newer goal")) {
		t.Fatalf("goal reverted: %s", state.body)
	}
	request := map[string]any{"operationId": "goal-pause", "action": "pause", "expectedRevision": 2}
	a.json("POST", goalAPI, owner, request).expect(t, 200, nil)
	a.json("POST", goalAPI, owner, request).expect(t, 200, nil)
	if goals.Load() != 1 {
		t.Fatal("goal operation was repeated")
	}
}

func TestMySQLAttachmentPreviewShareAndAdministration(t *testing.T) {
	a := newTestApp(t, true)
	admin := a.signup(t, "work-admin@example.org").AccessToken
	member := a.signup(t, "work-member@example.org").AccessToken
	dev := a.enroll(t, admin)
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput("ss-share", "codex", "codex", "/private")), withItem("ss-share", itemInput("ss-share", "reply", "first", 1, 1)))
	var multipartBody bytes.Buffer
	form := multipart.NewWriter(&multipartBody)
	upload, err := form.CreateFormFile("files", "example.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = upload.Write([]byte("file-body"))
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	var files struct {
		Attachments []struct {
			FileID  string
			OpenURL string
		}
	}
	a.send("POST", "/sessions/ss-share/attachments", "Bearer "+admin, form.FormDataContentType(), multipartBody.Bytes()).expect(t, 200, &files)
	if len(files.Attachments) != 1 {
		t.Fatal("missing attachment")
	}
	file := files.Attachments[0]
	fileURL := strings.TrimPrefix(file.OpenURL, apiPrefix)
	a.json("GET", fileURL, member, nil).expect(t, 404, nil)
	resp := a.json("GET", "/connector/sessions/ss-share/attachments/"+file.FileID+"/content", dev.token, nil)
	resp.expect(t, 200, nil)
	if string(resp.body) != "file-body" {
		t.Fatalf("attachment: %s", resp.body)
	}
	var grant struct{ PreviewToken string }
	a.json("POST", "/connectors/"+dev.id+"/fs/preview-token?root=%2Fprivate", admin, map[string]any{"path": "lesson.md"}).expect(t, 200, &grant)
	// The HTTP key is previewToken. Two concurrent exchanges can claim one grant.
	consume := func() testResponse {
		return a.json("POST", "/connectors/fs/preview-session", "", map[string]any{"previewToken": grant.PreviewToken})
	}
	first, second := concurrentResults(consume)
	expectOneSuccess(t, first, second, 400, nil)
	var share struct{ ShareID string }
	a.json("POST", "/sessions/ss-share/shares", admin, map[string]any{"scope": "message", "itemIds": []string{"reply"}}).expect(t, 201, &share)
	a.ingest(t, dev, withItem("ss-share", itemInput("ss-share", "reply", "edited", 1, 2)))
	public := a.json("GET", "/public/shares/"+share.ShareID, "", nil)
	public.expect(t, 200, nil)
	if !bytes.Contains(public.body, []byte("first")) || bytes.Contains(public.body, []byte("edited")) || bytes.Contains(public.body, []byte("/private")) {
		t.Fatalf("invalid public share: %s", public.body)
	}
	a.json("GET", "/public/shares/"+share.ShareID+"/attachments/"+file.FileID, "", nil).expect(t, 404, nil)
	a.json("POST", "/admin/announcement", member, map[string]any{}).expect(t, 405, nil)
	a.json("PUT", "/admin/announcement", member, map[string]any{"enabled": true, "markdown": "# Notice"}).expect(t, 403, nil)
	a.json("PUT", "/admin/announcement", admin, map[string]any{"enabled": true, "markdown": "# Notice"}).expect(t, 200, nil)
	a.json("GET", "/announcement", "", nil).expect(t, 200, nil)
	a.json("PATCH", "/admin/settings", admin, map[string]any{"registrationOpen": false}).expect(t, 200, nil)
	a.json("POST", "/auth/register", "", map[string]any{"email": "denied@example.org", "displayName": "No", "password": "local-test-password"}).expect(t, 403, nil)
	var createdAccount struct{ UserID string }
	a.json("POST", "/admin/users", admin, map[string]any{"email": "admin-created@example.org", "displayName": "Created", "password": "local-test-password", "role": "member"}).expect(t, 201, &createdAccount)
	accountURL := "/admin/users/" + createdAccount.UserID
	a.json("PATCH", accountURL, admin, map[string]any{"disabled": true}).expect(t, 200, nil)
	a.json("DELETE", accountURL, admin, nil).expect(t, 204, nil)
	a.json("GET", "/admin/usage/report?tz=Asia%2FShanghai", admin, nil).expect(t, 200, nil)
}

func TestRedisTwoServersShareLeaseRPCAndTickets(t *testing.T) {
	redisURL := os.Getenv("AA_TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("set AA_TEST_REDIS_URL to run against Redis")
	}
	base := newTestApp(t, false)
	config := base.config
	config.RedisURL = redisURL
	makeInstance := func() testApp {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		app, err := New(ctx, base.db, config, base.log)
		if err != nil {
			t.Fatal(err)
		}
		http := httptest.NewServer(app.Handler())
		t.Cleanup(func() { app.Close(); http.Close() })
		return testApp{app, http}
	}
	a, b := makeInstance(), makeInstance()
	owner := a.signup(t, "redis-owner@example.org").AccessToken
	dev := a.enroll(t, owner)
	settings := make(chan bool, 5)
	peer := startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		if req.Method == "connector.deviceSettings.apply" {
			value, _ := objectValue(req.Params["settings"])["confirmQuitOnShutdown"].(bool)
			settings <- value
		}
		return map[string]any{}
	})
	select {
	case <-settings:
	case <-time.After(4 * time.Second):
		t.Fatal("initial settings not delivered")
	}
	reply := b.json("PATCH", "/connectors/"+dev.id+"/device-settings", owner, map[string]any{"confirmQuitOnShutdown": true})
	reply.expect(t, 200, nil)
	if !bytes.Contains(reply.body, []byte(`"delivered":true`)) {
		t.Fatalf("cross-instance RPC: %s", reply.body)
	}
	select {
	case v := <-settings:
		if !v {
			t.Fatal("wrong setting")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("remote setting not sent")
	}
	ticket := a.issueTicket(t, owner, map[string]any{"dashboard": true})
	dash, _, err := b.dial("/dashboard/ws", ticket, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dash.Close() })
	receiveKind(t, dash, "dashboard.snapshot")
	if reused, resp, err := a.dial("/dashboard/ws", ticket, ""); err == nil || resp == nil || resp.StatusCode != 403 {
		if reused != nil {
			_ = reused.Close()
		}
		t.Fatalf("ticket reused: %v", err)
	}
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput("ss-redis", "codex", "codex", "/workspace")))
	if state := receiveKind(t, dash, "dashboard.snapshot"); !strings.Contains(fmt.Sprint(state["sessions"]), "ss-redis") {
		t.Fatalf("cross-instance dashboard missing session: %v", state)
	}
	duplicate, _, err := b.dial("/connector/ws", "", dev.token)
	if err != nil {
		t.Fatal(err)
	}
	defer duplicate.Close()
	_ = duplicate.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := duplicate.ReadMessage(); !websocket.IsCloseError(err, 4409) {
		t.Fatalf("second owner connected: %v", err)
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	waitWorkflow(t, func() bool { return !b.hub.Online(dev.id) })
}
