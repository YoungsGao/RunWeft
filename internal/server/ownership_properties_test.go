package server

import (
	"fmt"
	"github.com/gin-gonic/gin"
	"math/rand/v2"
	"sync/atomic"
	"testing"
)

func TestMySQLDeliveryEvidenceProperties(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "delivery-ledger@example.org").AccessToken
	dev := a.enroll(t, owner)
	const sid = "ss-evidence"
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput(sid, "codex", "codex", "/work")))
	row := session{ID: sid, RuntimeType: "codex"}
	rng := rand.New(rand.NewPCG(174, 177))
	read := func() map[string]messageDelivery {
		var view struct{ Deliveries []messageDelivery }
		a.json("GET", "/sessions/"+sid+"/runtime/queue", owner, nil).expect(t, 200, &view)
		entries := map[string]messageDelivery{}
		for _, e := range view.Deliveries {
			entries[e.ClientID] = e
		}
		return entries
	}
	for n := range 24 {
		id := fmt.Sprintf("client-%d", n)
		tid := "turn-" + id
		ack := gin.H{"result": map[string]any{"nativeQueueId": "q-" + id}}
		if err := beginDelivery(a.db, row, turnInput{ClientID: id, Content: "same text"}); err != nil {
			t.Fatal(err)
		}
		early := rng.IntN(2) == 0
		if early {
			if err := finishDelivery(a.db, row, id, 200, ack); err != nil {
				t.Fatal(err)
			}
		}
		emit := func(step int, role, client, turn string) {
			i := itemInput(sid, fmt.Sprintf("item-%d-%d", n, step), id, n*10+step, 1)
			i["turnId"], i["role"] = turn, role
			i["source"].(map[string]any)["clientMessageId"] = client
			a.ingest(t, dev, withItem(sid, i))
		}
		emit(1, "assistant", id, tid)
		emit(2, "user", "other", tid)
		emit(3, "user", id, "")
		if e := read()[id]; e.Status == "started" || early && e.Status != "native_queued" {
			t.Fatalf("false evidence: %+v", e)
		}
		emit(4, "user", id, tid)
		if err := finishDelivery(a.db, row, id, 200, ack); err != nil {
			t.Fatal(err)
		}
		if err := finishDelivery(a.db, row, id, 503, nil); err != nil {
			t.Fatal(err)
		}
		emit(5, "user", id, "later")
		if e := read()[id]; e.Status != "started" || ptrText(e.NativeQueueID) != "q-"+id || ptrText(e.TurnID) != tid {
			t.Fatalf("lost delivery proof: %+v", e)
		}
	}
	for _, code := range []string{"outcome_unknown", "native_queue_unconfirmed"} {
		status, _ := messageResult("codex", "ambiguous", map[string]any{"ok": false, "code": code}, nil)
		if status != 503 || deliveryResult(status, nil) != "unknown" {
			t.Fatal("ambiguous receipt must not be replayed")
		}
	}
}

func TestMySQLRuntimeCatalogIsolationAndTurnGuards(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "control-guards@example.org").AccessToken
	dev := a.enroll(t, owner)
	const sid = "ss-control"
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput(sid, "codex", "codex", "/work")))
	var stops atomic.Int64
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		if req.Method == "session.capabilities" {
			caps := workflowCapabilities("session.interrupt", "session.steer")
			objectValue(caps["capabilitySet"])["metadata"] = map[string]any{"control": map[string]any{"turnId": "live"}}
			return caps
		}
		if req.Method == "session.interrupt" || req.Method == "session.steer" {
			if req.Params["expectedTurnId"] != "live" {
				t.Errorf("missing guard: %v", req.Params)
			}
			stops.Add(1)
		}
		return map[string]any{"ok": true}
	})
	a.json("POST", "/sessions/"+sid+"/takeover", owner, nil).expect(t, 200, nil)
	for _, action := range []string{"interrupt", "steer"} {
		for n := range 10 {
			expected, code := "old", 409
			if n%3 == 0 {
				expected, code = "live", 200
			}
			a.json("POST", "/sessions/"+sid+"/runtime/"+action, owner, map[string]any{"expectedTurnId": expected, "content": "test"}).expect(t, code, nil)
		}
	}
	if stops.Load() != 8 {
		t.Fatal("a stale action reached the connector")
	}
	sub, stop := a.streams.subscribe("session:" + sid)
	defer stop()
	a.streams.pending(sub)
	row := session{ID: sid, ConnectorID: dev.id, RuntimeType: "codex", RuntimeID: "codex"}
	push := func(model string) {
		a.ingest(t, dev, inputNotice("runtime.catalog.updated", map[string]any{"runtime": "codex", "runtimeId": "codex", "catalogType": "model", "catalog": map[string]any{"models": []any{model}}}))
	}
	for i := range 12 {
		push(fmt.Sprint(i / 4))
	}
	_, events, _ := a.streams.pending(sub)
	if len(events) != 3 {
		t.Fatalf("expected one event per distinct catalog, got %d", len(events))
	}
	other := row
	other.RuntimeID = "other"
	other.ID = "unseen"
	if a.currentLive(other).catalogs["model"] != nil {
		t.Fatal("catalog escaped runtime scope")
	}
	cold := row
	cold.ID = "cold"
	if a.currentLive(cold).catalogs["model"] == nil {
		t.Fatal("cold session lost shared catalog")
	}
	a.storeCatalog(row, a.hub.OnlinePeer(dev.id), map[string]any{"catalogType": "model", "catalog": map[string]any{"override": true}})
	push("new")
	if objectValue(a.currentLive(row).catalogs["model"])["override"] != true {
		t.Fatal("lost session override")
	}
	a.clearRuntimeLive(dev.id, "codex")
	if a.currentLive(row).catalogs["model"] != nil {
		t.Fatal("retained catalog after runtime invalidation")
	}
}

func TestMySQLOriginalWindowNavigation(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "window@example.org").AccessToken
	dev := a.enroll(t, owner)
	const sid = "ss-window"
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput(sid, "codex", "codex", "/work")))
	var opens atomic.Int64
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		if req.Method == "session.capabilities" {
			caps := workflowCapabilities("session.commands")
			objectValue(caps["capabilitySet"])["metadata"] = map[string]any{"control": map[string]any{"turnId": "live", "owner": "external", "threadId": "native-" + sid, "interrupt": false}}
			return caps
		}
		if req.Method == "session.command.execute" {
			if req.Params["command"] != "open-in-codex-app" || req.Params["externalSessionId"] != "native-"+sid || req.Params["args"] != nil {
				t.Error("unexpected navigation")
			}
			opens.Add(1)
			return map[string]any{"ok": true, "command": "open-in-codex-app"}
		}
		if req.Method == "session.interrupt" {
			t.Error("navigation must not interrupt")
		}
		return map[string]any{"ok": true}
	})
	path := "/sessions/" + sid + "/runtime/open-owner"
	a.json("POST", path, owner, map[string]string{"expectedTurnId": "live"}).expect(t, 409, nil)
	a.json("POST", "/sessions/"+sid+"/takeover", owner, nil).expect(t, 200, nil)
	for _, turn := range []string{"", "old", "live", "new", "live"} {
		status := 409
		if turn == "live" {
			status = 204
		}
		a.json("POST", path, owner, map[string]string{"expectedTurnId": turn, "command": "other", "externalSessionId": "other"}).expect(t, status, nil)
	}
	if opens.Load() != 2 {
		t.Fatal("wrong number of window requests")
	}
}
