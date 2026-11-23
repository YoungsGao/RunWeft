package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	driver "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func TestRequestDiagnosticsKeepMetadataOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var logs bytes.Buffer
	app := &Server{
		db: &gorm.DB{}, hub: devicechannel.New(), streams: newStreamHub(),
		log: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	app.diagnostics = newDiagnostics(app)
	router := gin.New()
	router.Use(app.observeHTTP)
	router.POST("/fixture/:id", func(c *gin.Context) {
		app.observeRPC(devicechannel.RPCObservation{
			ConnectorID: "conn_fixture", RuntimeID: "runtime_fixture", SessionID: "session_fixture",
			RequestID: devicechannel.RequestID(c.Request.Context()), RPCID: "rpc_fixture",
			Method: "session.snapshot", Result: "ok", Transport: "websocket",
		})
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/fixture/path-private?ticket=query-private", bytes.NewBufferString("body-private"))
	req.Header.Set("Authorization", "Bearer credential-private")
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	requestID := res.Header().Get("X-Request-ID")
	if res.Code != http.StatusNoContent || requestID == "" || bytes.Count(logs.Bytes(), []byte(requestID)) != 2 {
		t.Fatal("request ID did not correlate the HTTP and RPC records")
	}
	for _, field := range []string{"conn_fixture", "runtime_fixture", "session_fixture", "rpc_fixture", "/fixture/:id"} {
		if !bytes.Contains(logs.Bytes(), []byte(field)) {
			t.Fatalf("missing diagnostic field %q", field)
		}
	}
	if bytes.Contains(logs.Bytes(), []byte("-private")) {
		t.Fatal("request data leaked into diagnostics")
	}
}

type faultLink struct {
	listener net.Listener
	upstream string
	mu       sync.Mutex
	cut      bool
	streams  map[net.Conn]net.Conn
}

func newFaultLink(t *testing.T, upstream string) *faultLink {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &faultLink{listener: listener, upstream: upstream, streams: make(map[net.Conn]net.Conn)}
	t.Cleanup(func() { _ = listener.Close(); f.disconnect(true) })
	go func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			go f.relay(in)
		}
	}()
	return f
}

func (f *faultLink) relay(in net.Conn) {
	defer in.Close()
	out, err := net.DialTimeout("tcp", f.upstream, time.Second)
	if err != nil {
		return
	}
	defer out.Close()
	f.mu.Lock()
	if f.cut {
		f.mu.Unlock()
		return
	}
	f.streams[in] = out
	f.mu.Unlock()
	defer func() { f.mu.Lock(); delete(f.streams, in); f.mu.Unlock() }()
	go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
	_, _ = io.Copy(out, in)
}

func (f *faultLink) disconnect(cut bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cut = cut
	if cut {
		for in, out := range f.streams {
			_ = in.Close()
			_ = out.Close()
		}
	}
}

func TestDependenciesDisconnectAndRecover(t *testing.T) {
	redisAddress := os.Getenv("AA_TEST_REDIS_URL")
	if redisAddress == "" {
		t.Skip("set AA_TEST_REDIS_URL for dependency outage tests")
	}
	base := newTestApp(t, false)
	var name string
	if err := base.db.Raw("SELECT DATABASE()").Row().Scan(&name); err != nil {
		t.Fatal(err)
	}
	cfg, err := driver.ParseDSN(os.Getenv("AA_TEST_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	sqlLink := newFaultLink(t, cfg.Addr)
	cfg.Addr, cfg.DBName = sqlLink.listener.Addr().String(), name
	redisURL, err := url.Parse(redisAddress)
	if err != nil {
		t.Fatal(err)
	}
	redisLink := newFaultLink(t, redisURL.Host)
	redisURL.Host = redisLink.listener.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	db, err := OpenDatabase(ctx, cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := db.DB()
	defer pool.Close()
	config := base.config
	config.RedisURL = redisURL.String()
	app, err := New(ctx, db, config, base.log)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(app.Handler())
	defer h.Close()
	defer app.Close()
	a := testApp{app, h}
	owner := a.signup(t, "failure-test@example.org").AccessToken
	dev := a.enroll(t, owner)
	connected := make(chan struct{}, 1)
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		if req.Method == settingsMethod {
			connected <- struct{}{}
		}
		return map[string]any{}
	})
	select {
	case <-connected:
	case <-time.After(4 * time.Second):
		t.Fatal("device not connected")
	}
	a.json("GET", "/health/ready", "", nil).expect(t, 200, nil)
	sqlLink.disconnect(true)
	status := a.json("GET", "/health/ready", "", nil)
	status.expect(t, 503, nil)
	if !bytes.Contains(status.body, []byte("database or schema unavailable")) {
		t.Fatal(string(status.body))
	}
	a.json("GET", "/health/live", "", nil).expect(t, 200, nil)
	a.json("POST", "/ws-ticket", owner, gin.H{"clientId": "fault", "scope": gin.H{"dashboard": true}}).expect(t, 500, nil)
	sqlLink.disconnect(false)
	waitWorkflow(t, func() bool { return a.json("GET", "/health/ready", "", nil).status == 200 })
	redisLink.disconnect(true)
	status = a.json("GET", "/health/ready", "", nil)
	status.expect(t, 503, nil)
	if !bytes.Contains(status.body, []byte("Redis unavailable")) {
		t.Fatal(string(status.body))
	}
	a.json("GET", "/health/live", "", nil).expect(t, 200, nil)
	a.json("POST", "/ws-ticket", owner, gin.H{"clientId": "fault", "scope": gin.H{"dashboard": true}}).expect(t, 500, nil)
	waitWorkflow(t, func() bool { return app.hub.Stats().LocalConnections == 0 })
	redisLink.disconnect(false)
	waitWorkflow(t, func() bool { return a.json("GET", "/health/ready", "", nil).status == 200 })
	// The old lease may take its full TTL to expire when Redis was unreachable.
	opts, err := redis.ParseURL(redisAddress)
	if err != nil {
		t.Fatal(err)
	}
	opts.Protocol = 2
	opts.DisableIdentity = true
	backend := redis.NewClient(opts)
	defer backend.Close()
	deadline := time.Now().Add(13 * time.Second)
	leaseKey := "aa:v2:" + digest(config.Secret)[:24] + ":owner:" + dev.id
	for !errors.Is(backend.Get(context.Background(), leaseKey).Err(), redis.Nil) {
		if time.Now().After(deadline) {
			t.Fatal("old lease did not expire")
		}
		time.Sleep(40 * time.Millisecond)
	}
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		if req.Method == settingsMethod {
			connected <- struct{}{}
		}
		return map[string]any{}
	})
	select {
	case <-connected:
	case <-time.After(4 * time.Second):
		t.Fatal("device did not reconnect")
	}
	a.json("GET", "/api-not-found", owner, nil).expect(t, 404, nil)
	a.json("GET", "/admin/metrics", "", nil).expect(t, 401, nil)
	metrics := a.json("GET", "/admin/metrics", owner, nil)
	metrics.expect(t, 200, nil)
	for _, metric := range []string{"aa_connector_connections", "aa_rpc_duration_seconds", "aa_message_queue_sample_ok", "aa_http_requests_in_flight"} {
		if !bytes.Contains(metrics.body, []byte(metric)) {
			t.Fatalf("missing metric %s", metric)
		}
	}
	if bytes.Contains(metrics.body, []byte(dev.id)) || bytes.Contains(metrics.body, []byte(owner)) {
		t.Fatal("metrics contain tenant identifiers")
	}
}

func TestDrainUnblocksPendingRPC(t *testing.T) {
	a := newTestApp(t, false)
	owner := a.signup(t, "drain-test@example.org").AccessToken
	dev := a.enroll(t, owner)
	seen := make(chan struct{})
	startWorkflowConnector(t, a, dev, func(req connectorRequest) any {
		if req.Method == "shell.exec" {
			close(seen)
			return nil
		}
		return map[string]any{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.hub.Call(ctx, dev.id, "shell.exec", map[string]any{})
		done <- err
	}()
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal("RPC was not dispatched")
	}
	a.BeginDrain()
	a.json("GET", "/health/ready", "", nil).expect(t, 503, nil)
	a.json("GET", "/health/live", "", nil).expect(t, 200, nil)
	a.json("GET", "/auth/me", owner, nil).expect(t, http.StatusServiceUnavailable, nil)
	select {
	case err := <-done:
		if !errors.Is(err, devicechannel.ErrOffline) {
			t.Fatalf("pending RPC result: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("pending RPC was not released")
	}
}

func TestDatabaseRejectsNewerMigration(t *testing.T) {
	a := newTestApp(t, false)
	var name string
	if err := a.db.Raw("SELECT DATABASE()").Row().Scan(&name); err != nil {
		t.Fatal(err)
	}
	if err := a.db.Exec("INSERT INTO schema_migrations (version) VALUES (?)", "999_future.sql").Error; err != nil {
		t.Fatal(err)
	}
	cfg, err := driver.ParseDSN(os.Getenv("AA_TEST_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = name
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if _, err := OpenDatabase(ctx, cfg.FormatDSN()); !errors.Is(err, ErrSchemaMismatch) {
		t.Fatalf("older binary accepted future schema: %v", err)
	}
}

func TestSlowSubscriberFallsBackToRefetch(t *testing.T) {
	h := newStreamHub()
	count := 0
	h.onOverflow = func() { count++ }
	sub, unsubscribe := h.subscribe("session:test")
	defer unsubscribe()
	for seq := range 2000 {
		event := sessionEvent("test", int64(seq), "runtime.state.updated", gin.H{"state": "running"})
		h.notify("session:test", 0, &event)
	}
	_, events, overflow := h.pending(sub)
	if !overflow || len(events) != 0 || count != 1 {
		t.Fatalf("buffer after burst: %d, %v, %d", len(events), overflow, count)
	}
	next := sessionEvent("test", 2001, "runtime.state.updated", nil)
	h.notify("session:test", 0, &next)
	if _, events, overflow := h.pending(sub); len(events) != 1 || overflow {
		t.Fatal("subscription did not recover")
	}
}
