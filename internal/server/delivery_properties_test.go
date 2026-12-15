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

func TestDirectMessageRequiresFinishedTurn(t *testing.T) {
	for _, status := range []string{"idle", "running", "waiting_approval", "blocked", "error", "stopping", "waiting", "pending", "disconnected"} {
		if acceptsDirectMessage(status) != (status == "idle" || status == "error") {
			t.Fatalf("unexpected send capability in %s", status)
		}
	}
}
