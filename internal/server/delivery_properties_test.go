package server

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"testing/quick"
)

// Neither an unrelated Runtime nor an error may be mistaken for a native queue ACK.
func TestDeliveryReceiptProperties(t *testing.T) {
	if code, _ := messageResult("codex", "missing", nil, nil); code != 503 {
		t.Fatalf("missing receipt acknowledged with %d", code)
	}
	check := func(codex, accepted, lost bool, id uint64, receipt string) bool {
		runtime := "claude"
		if codex {
			runtime = "codex"
		}
		var failure error
		if lost {
			failure = errors.New("lost response")
		}
		clientID := fmt.Sprintf("m-%x", id)
		result := map[string]any{"ok": accepted, "nativeQueueId": receipt}
		code, _ := messageResult(runtime, clientID, result, failure)
		if lost {
			return code == 503 && result["delivery"] == nil
		}
		if !accepted {
			return code == 409 && result["delivery"] == nil
		}
		expected := "sent"
		if codex && receipt != "" {
			expected = "native_queued"
		}
		return code == 200 && result["delivery"] == expected && result["clientMessageId"] == clientID
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 512}); err != nil {
		t.Fatal(err)
	}
}

func TestMySQLNativeQueueReplayProperties(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "queue-replay@example.org").AccessToken
	dev := a.enroll(t, owner)
	const sid = "ss-native-replay"
	const base = "/sessions/" + sid
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput(sid, "codex", "codex", "/workspace")))
	var sends atomic.Int64
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		switch req.Method {
		case "session.state":
			return map[string]any{"state": map[string]any{"status": "idle"}}
		case "session.capabilities":
			return workflowCapabilities("session.send_message")
		case "session.send_message":
			sends.Add(1)
			return map[string]any{"ok": true, "nativeQueueId": "native-" + jsonText(req.Params["clientMessageId"])}
		}
		return map[string]any{}
	})
	send := func(id, content string) testResponse {
		return a.json("POST", base+"/runtime/messages", owner, map[string]any{"clientMessageId": id, "content": content})
	}
	send("readonly", "before").expect(t, 409, nil)
	a.json("POST", base+"/takeover", owner, nil).expect(t, 200, nil)
	rng := rand.New(rand.NewPCG(42, 91))
	seen := map[string]string{}
	for i := 0; i < 48; i++ {
		id := fmt.Sprintf("m-%d", rng.IntN(13))
		content, exists := seen[id]
		if exists && rng.IntN(2) == 0 {
			send(id, content+"!").expect(t, 409, nil)
		} else {
			if !exists {
				content = fmt.Sprintf("消息 %x", rng.Uint64())
				seen[id] = content
			}
			response := send(id, content)
			response.expect(t, 200, nil)
			if !bytes.Contains(response.body, []byte("\"delivery\":\"native_queued\"")) ||
				!bytes.Contains(response.body, []byte("\"nativeQueueId\":\"native-"+id+"\"")) {
				t.Fatalf("step %d: missing native receipt %s", i, response.body)
			}
		}
		if sends.Load() != int64(len(seen)) {
			t.Fatalf("step %d: %d sends for %d distinct messages", i, sends.Load(), len(seen))
		}
		var claims int64
		if err := a.db.Model(&runClaim{}).Where("session_id = ?", sid).Count(&claims).Error; err != nil || claims != 0 {
			t.Fatalf("step %d: native receipt retained %d claims, err=%v", i, claims, err)
		}
	}
}

func TestMySQLPlatformProjectionProperties(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "stage-replay@example.org").AccessToken
	dev := a.enroll(t, owner)
	const sid = "ss-stage"
	a.ingest(t, dev, inputNotice("session.meta.upsert", sessionInput(sid, "codex", "codex", "/workspace")))
	rid, kind := "run1", "transition"
	row := session{ID: sid, RuntimeType: "ap-architect", ExternalSessionID: &rid}
	stages := []string{"RESEARCHING", "ARCHITECTING", "DEVELOPING", "GATING", "REVIEWING", "AWAITING_HUMAN", "ACCEPTING", "DONE"}
	item := func(seq int) incomingItem {
		return incomingItem{Source: timelineSource{Runtime: row.RuntimeType, SessionID: &rid, Event: &kind},
			Content: jsonBytes(map[string]any{"agentPlatform": map[string]any{
				"seq": seq, "target": stages[seq%len(stages)], "run_id": rid, "kind": kind,
			}})}
	}
	rng := rand.New(rand.NewPCG(31, 41))
	highest := -1
	for step := 1; step <= 32; step++ {
		batch := make([]incomingItem, 1+rng.IntN(7))
		for i := range batch {
			seq := rng.IntN(step + 1)
			highest = max(seq, highest)
			batch[i] = item(seq)
		}
		if err := projectAPState(a.db, row, batch); err != nil {
			t.Fatal(err)
		}
		wrong := item(step + 1)
		other := "other"
		wrong.Source.SessionID = &other
		if err := projectAPState(a.db, row, []incomingItem{item(step + 1), wrong}); !errors.Is(err, errSessionBinding) {
			t.Fatalf("cross-run batch: %v", err)
		}
		var state agentPlatformSessionState
		if err := a.db.Take(&state, "session_id = ?", sid).Error; err != nil {
			t.Fatal(err)
		}
		if state.SourceVersion != int64(highest) || state.Stage != stages[highest%len(stages)] {
			t.Fatalf("step %d: %+v expected latest version %d", step, state, highest)
		}
	}
}

func TestApprovalMessageProperties(t *testing.T) {
	roles := []string{"ap-architect", "ap-developer", "ap-researcher", "ap-reviewer", "ap-acceptor"}
	for _, role := range roles {
		for _, status := range []string{"idle", "running", "waiting_approval", "blocked", "error", "stopping", "waiting"} {
			normal := status == "idle" || status == "error"
			for _, other := range []string{"claude", "codex", "ap-unknown", role + "-copy"} {
				if acceptsDirectMessage(other, status) != normal {
					t.Fatalf("unexpected send capability for %s in %s", other, status)
				}
			}
			if acceptsDirectMessage(role, status) != (normal || status == "waiting_approval") {
				t.Fatalf("unexpected workflow capability for %s in %s", role, status)
			}
		}
	}
}
