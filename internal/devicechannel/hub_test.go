package devicechannel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func socketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	ready := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		ready <- conn
	}))
	t.Cleanup(server.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := <-ready
	t.Cleanup(func() { client.Close(); conn.Close() })
	if err := client.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn, client
}

type outcome struct {
	body json.RawMessage
	err  error
}

func callInBackground(ctx context.Context, h *Hub, id, method string) <-chan outcome {
	done := make(chan outcome, 1)
	go func() {
		body, err := h.Call(ctx, id, method, struct{}{})
		done <- outcome{body, err}
	}()
	return done
}

func readRequest(t *testing.T, c *websocket.Conn) request {
	t.Helper()
	var r request
	if err := c.ReadJSON(&r); err != nil {
		t.Fatal(err)
	}
	if r.Type != "request" || r.ID == "" {
		t.Fatalf("unexpected request: %+v", r)
	}
	return r
}

func TestPendingRPCLimitReleasesWaiters(t *testing.T) {
	h := New()
	t.Cleanup(h.Close)
	conn, client := socketPair(t)
	if _, err := h.Attach("device", conn); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var outstanding []<-chan outcome
	for range maxPending {
		outstanding = append(outstanding, callInBackground(ctx, h, "device", "accept"))
		readRequest(t, client)
	}
	_, err := h.Call(ctx, "device", "over-capacity", nil)
	if !errors.Is(err, ErrBusy) || h.Stats().PendingLocal != maxPending {
		t.Fatalf("capacity result: %v", err)
	}
	h.Disconnect("device", "test fault")
	for _, waiter := range outstanding {
		select {
		case value := <-waiter:
			if !errors.Is(value.err, ErrOffline) {
				t.Fatalf("waiter result: %v", value.err)
			}
		case <-ctx.Done():
			t.Fatal("pending requests leaked past disconnect")
		}
	}
	if h.Stats().PendingLocal != 0 {
		t.Fatal("pending RPCs remain after disconnect")
	}
}

func TestIndependentRPCAndReplacement(t *testing.T) {
	h := New()
	defer h.Close()
	conn, client := socketPair(t)
	p, err := h.Attach("device", conn)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			msg, err := p.Read()
			if err != nil {
				return
			}
			p.Resolve(msg)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	timed, cancelOne := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelOne()
	slow := callInBackground(timed, h, "device", "slow")
	first := readRequest(t, client)
	other := callInBackground(ctx, h, "device", "other")
	second := readRequest(t, client)
	if first.ID == second.ID {
		t.Fatal("calls share the same ID")
	}
	if result := <-slow; !errors.Is(result.err, context.DeadlineExceeded) {
		t.Fatalf("slow call should time out: %v", result.err)
	}
	ok := true
	for _, reply := range []Message{
		{ID: first.ID, Type: "response", OK: &ok, Result: json.RawMessage(`"late"`)},
		{ID: second.ID, Type: "response", OK: &ok, Result: json.RawMessage(`9007199254740993`)},
	} {
		if err := client.WriteJSON(reply); err != nil {
			t.Fatal(err)
		}
	}
	if result := <-other; result.err != nil || string(result.body) != "9007199254740993" {
		t.Fatalf("unrelated call failed or lost integer precision: %+v", result)
	}

	failed := callInBackground(ctx, h, "device", "failed")
	r := readRequest(t, client)
	no := false
	if err := client.WriteJSON(Message{ID: r.ID, Type: "response", OK: &no, Error: &RPCError{Code: "unsupported", Message: "test"}}); err != nil {
		t.Fatal(err)
	}
	var upstream *RPCError
	if result := <-failed; !errors.As(result.err, &upstream) || upstream.Code != "unsupported" || !h.Online("device") {
		t.Fatalf("request error affected connection: %+v", result)
	}

	malformed := callInBackground(ctx, h, "device", "malformed")
	r = readRequest(t, client)
	if err := client.WriteJSON(map[string]any{"id": r.ID, "type": "response", "ok": "yes"}); err != nil {
		t.Fatal(err)
	}
	if result := <-malformed; !errors.Is(result.err, ErrProtocol) || !h.Online("device") {
		t.Fatalf("malformed reply affected connection: %+v", result)
	}

	pending := callInBackground(ctx, h, "device", "waiting")
	_ = readRequest(t, client)
	replacement, replacementClient := socketPair(t)
	if _, err := h.Attach("device", replacement); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("active connection should reject duplicates: %v", err)
	}
	p.mu.Lock()
	p.lastSeen = time.Now().Add(-2 * IdleTimeout)
	p.mu.Unlock()
	p2, err := h.Attach("device", replacement)
	if err != nil {
		t.Fatal(err)
	}
	if result := <-pending; !errors.Is(result.err, ErrOffline) {
		t.Fatalf("pending call should fail when stale socket is replaced: %v", result.err)
	}
	h.Detach("device", p)
	if !h.Current("device", p2) {
		t.Fatal("old socket removed the replacement")
	}
	wait := callInBackground(ctx, h, "device", "waiting")
	_ = readRequest(t, replacementClient)
	h.Disconnect("device", "revoked")
	if result := <-wait; !errors.Is(result.err, ErrOffline) {
		t.Fatalf("disconnect left call pending: %v", result.err)
	}
}
