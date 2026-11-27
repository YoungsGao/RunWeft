package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The demo uses the production HTTP and WebSocket routes with a controlled
// Connector. Its only simulated component is the execution device.
func TestMySQLRecoveryDemo(t *testing.T) {
	t.Run("LostReply", demoLostReply)
	t.Run("Reconnect", demoReconnect)
}

func demoLostReply(t *testing.T) {
	const sessionID, messageID = "demo-lost-reply", "demo-report-request"
	const path = "/sessions/" + sessionID + "/runtime/messages"
	app := newTestApp(t, false)
	owner := app.signup(t, "demo-owner@example.test").AccessToken
	device := app.enroll(t, owner)
	app.ingest(t, device, inputNotice("session.meta.upsert", sessionInput(sessionID, "codex", "codex", "/demo")))
	app.json("POST", "/sessions/"+sessionID+"/takeover", owner, nil).expect(t, http.StatusOK, nil)

	var starts atomic.Int32
	startWorkflowConnector(t, app, device, func(req connectorRequest) any {
		switch req.Method {
		case "session.state":
			status := "idle"
			if starts.Load() > 0 {
				status = "running"
			}
			return map[string]any{"state": map[string]any{"status": status}}
		case "session.capabilities":
			return workflowCapabilities("session.send_message")
		case "session.send_message":
			starts.Add(1)
			return nil // The Connector accepted the request. Suppress its response.
		default:
			return map[string]any{}
		}
	})

	message := map[string]any{"content": "Create the sample project report.", "clientMessageId": messageID}
	var unknown struct {
		Detail struct {
			Code             string
			QueryBeforeRetry bool
		}
	}
	first := app.json("POST", path, owner, message)
	first.expect(t, http.StatusServiceUnavailable, &unknown)
	if starts.Load() != 1 || unknown.Detail.Code != "outcome_unknown" || !unknown.Detail.QueryBeforeRetry {
		t.Fatalf("expected one dispatch with unknown outcome, got %d dispatches, detail %+v", starts.Load(), unknown.Detail)
	}
	withoutEvidence := app.json("POST", path, owner, message)
	withoutEvidence.expect(t, http.StatusConflict, &unknown)
	if starts.Load() != 1 || unknown.Detail.Code != "outcome_unknown" || !unknown.Detail.QueryBeforeRetry {
		t.Fatal("retry without evidence changed the unknown outcome or dispatched again")
	}

	// The execution device now reports the user message with its original ID.
	// This Timeline entry is the evidence that the same request reached it.
	item := itemInput(sessionID, "accepted-message", "report-request", 1, 1)
	item["role"] = "user"
	item["source"].(map[string]any)["clientMessageId"] = messageID
	app.ingest(t, device, withItem(sessionID, item))
	var confirmed struct {
		OK     bool
		Result struct{ Delivery, ClientMessageID string }
	}
	afterEvidence := app.json("POST", path, owner, message)
	afterEvidence.expect(t, http.StatusOK, &confirmed)
	if !confirmed.OK || confirmed.Result.Delivery != "sent" || confirmed.Result.ClientMessageID != messageID || starts.Load() != 1 {
		t.Fatalf("same message was not reconciled to its original dispatch: %+v, starts=%d", confirmed, starts.Load())
	}
	t.Logf("RECOVERY_DEMO %s", jsonBytes(map[string]any{
		"scenario": "lost_reply", "first_http_status": first.status, "before_evidence_http_status": withoutEvidence.status,
		"after_evidence_http_status": afterEvidence.status, "execution_starts": starts.Load(), "duplicate_starts": starts.Load() - 1,
	}))
}

type demoTimelineItem struct {
	ID, Status string
	Revision   int64
	OrderSeq   int
	Content    struct{ Text string }
}

func readDemoItem(t *testing.T, frame map[string]any) demoTimelineItem {
	t.Helper()
	var item demoTimelineItem
	if err := json.Unmarshal(jsonBytes(objectValue(frame["payload"])["item"]), &item); err != nil {
		t.Fatal(err)
	}
	if item.ID == "" || item.Content.Text == "" {
		t.Fatalf("timeline event is missing its item: %+v", frame)
	}
	return item
}

func demoReconnect(t *testing.T) {
	const sessionID = "demo-reconnect"
	const path = "/sessions/" + sessionID
	app := newTestApp(t, false)
	owner := app.signup(t, "demo-owner@example.test").AccessToken
	device := app.enroll(t, owner)
	app.ingest(t, device, inputNotice("session.meta.upsert", sessionInput(sessionID, "codex", "codex", "/demo")))

	subscribe := func() *websocket.Conn {
		t.Helper()
		ticket := app.issueTicket(t, owner, map[string]any{"sessionId": sessionID})
		ws, _, err := app.dial(path+"/ws", ticket, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		receiveKind(t, ws, "session.subscribed")
		return ws
	}
	continuous, interrupted := subscribe(), subscribe()
	partial := itemInput(sessionID, "report", "Reading README.", 1, 1)
	partial["status"] = "running"
	app.ingest(t, device, withItem(sessionID, partial))
	first := receiveKind(t, interrupted, "timeline.item_created")
	initial := readDemoItem(t, first)
	if initial != readDemoItem(t, receiveKind(t, continuous, "timeline.item_created")) || initial.Revision != 1 || initial.Status != "running" {
		t.Fatal("clients did not start from the same partial output")
	}
	cursor := jsonText(first["cursor"])
	if cursor == "" {
		t.Fatal("partial output did not include a recovery cursor")
	}
	disconnectedAt := time.Now()
	if err := interrupted.Close(); err != nil {
		t.Fatal(err)
	}

	app.ingest(t, device, withItem(sessionID, itemInput(sessionID, "report", "Read README and wrote report.md.", 1, 2)))
	updated := readDemoItem(t, receiveKind(t, continuous, "timeline.item_updated"))
	app.ingest(t, device, withItem(sessionID, itemInput(sessionID, "verification", "Report verified.", 2, 1)))
	verified := readDemoItem(t, receiveKind(t, continuous, "timeline.item_created"))
	onlineItems := map[string]demoTimelineItem{updated.ID: updated, verified.ID: verified}

	reconnectAt := time.Now()
	resumed := subscribe() // A new ticket opens a new live stream.
	var recovery struct {
		Events           []map[string]any
		NextCursor       string
		SnapshotRequired bool
	}
	app.json("GET", path+"/events?after="+url.QueryEscape(cursor), owner, nil).expect(t, http.StatusOK, &recovery)
	if recovery.SnapshotRequired || recovery.NextCursor == "" || recovery.NextCursor == cursor {
		t.Fatalf("expected incremental recovery after %s: %+v", cursor, recovery)
	}
	caughtUpItems := map[string]demoTimelineItem{initial.ID: initial}
	recoveredEvents := 0
	for _, event := range recovery.Events {
		if event["type"] == "timeline.item_created" || event["type"] == "timeline.item_updated" {
			item := readDemoItem(t, event)
			caughtUpItems[item.ID] = item
			recoveredEvents++
		}
	}
	recoveredAt := time.Now()
	if recoveredEvents != 2 || !maps.Equal(onlineItems, caughtUpItems) {
		t.Fatalf("recovered %d events, interrupted=%+v, continuous=%+v", recoveredEvents, caughtUpItems, onlineItems)
	}
	if updated.ID != initial.ID || updated.Revision != 2 || updated.Status != "done" ||
		updated.Content.Text != "Read README and wrote report.md." || verified.ID != "verification" || verified.OrderSeq != 2 ||
		verified.Content.Text != "Report verified." {
		t.Fatalf("clients converged to the wrong fixture state: %+v", onlineItems)
	}

	// Recovery covers the gap. A later item must also arrive on the new socket.
	app.ingest(t, device, withItem(sessionID, itemInput(sessionID, "live-again", "Live stream resumed.", 3, 1)))
	after := readDemoItem(t, receiveKind(t, resumed, "timeline.item_created"))
	if after.ID != "live-again" || after != readDemoItem(t, receiveKind(t, continuous, "timeline.item_created")) {
		t.Fatal("the replacement socket missed a post-recovery item")
	}
	t.Logf("RECOVERY_DEMO %s", jsonBytes(map[string]any{
		"scenario": "reconnect", "recovered_timeline_events": recoveredEvents, "matches_continuous_client": true,
		"live_stream_resumed": true, "disconnected_to_restored_us": recoveredAt.Sub(disconnectedAt).Microseconds(),
		"reconnect_to_restored_us": recoveredAt.Sub(reconnectAt).Microseconds(),
	}))
}
