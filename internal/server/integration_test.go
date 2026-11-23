package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/gorilla/websocket"
)

const setupForTests = "this-is-a-test-setup-token-123"

type testApp struct {
	*Server
	http *httptest.Server
}

func newTestApp(t *testing.T, registrationOpen bool) testApp {
	return newTestAppConfigured(t, registrationOpen, nil)
}

func newTestAppConfigured(t *testing.T, registrationOpen bool, configure func(*Config)) testApp {
	t.Helper()
	dsn := os.Getenv("AA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set AA_TEST_MYSQL_DSN to run against MySQL")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	name := "aa_test_" + digest(randomToken("", 16))[:16]
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = name
	db, err := OpenDatabase(ctx, cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := db.DB()
	t.Cleanup(func() { pool.Close() })
	config := Config{Secret: randomToken("", 32), SetupToken: setupForTests, RegistrationOpen: registrationOpen}
	if configure != nil {
		configure(&config)
	}
	s, err := New(ctx, db, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(s.Handler())
	t.Cleanup(func() { s.Close(); web.Close() })
	return testApp{s, web}
}

type testResponse struct {
	status int
	body   json.RawMessage
	err    error
}

func (a testApp) send(method, path, authorization, contentType string, payload []byte) testResponse {
	req, err := http.NewRequest(method, a.http.URL+apiPrefix+path, bytes.NewReader(payload))
	if err != nil {
		return testResponse{err: err}
	}
	req.Header.Set("Content-Type", contentType)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	client := http.Client{Timeout: 8 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		return testResponse{err: err}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return testResponse{status: response.StatusCode, body: body, err: err}
}

func jsonBytes(value any) []byte {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func (r testResponse) expect(t *testing.T, status int, dst any) {
	t.Helper()
	if r.err != nil || r.status != status {
		t.Fatalf("wanted HTTP %d, got %d (%s), error %v", status, r.status, r.body, r.err)
	}
	if dst != nil {
		if err := json.Unmarshal(r.body, dst); err != nil {
			t.Fatal(err)
		}
	}
}

func (a testApp) json(method, path, token string, payload any) testResponse {
	header := ""
	if token != "" {
		header = "Bearer " + token
	}
	return a.send(method, path, header, "application/json", jsonBytes(payload))
}

func (a testApp) signup(t *testing.T, email string) authResponse {
	t.Helper()
	var auth authResponse
	a.json("POST", "/auth/register", "", map[string]string{"email": email, "displayName": "测试用户", "password": "long-test-password",
		"setupToken": setupForTests}).expect(t, 200, &auth)
	return auth
}

func concurrentResults(fn func() testResponse) (testResponse, testResponse) {
	results := make(chan testResponse, 2)
	start := make(chan struct{})
	for range 2 {
		go func() { <-start; results <- fn() }()
	}
	close(start)
	return <-results, <-results
}

func expectOneSuccess(t *testing.T, first, second testResponse, other int, dst any) {
	t.Helper()
	if first.status != 200 {
		first, second = second, first
	}
	first.expect(t, 200, dst)
	second.expect(t, other, nil)
}

func TestMySQLAuthOAuthAndMobile(t *testing.T) {
	a := newTestApp(t, false)
	a.json("GET", "/health", "", nil).expect(t, 200, nil)
	a.json("GET", "/health/live", "", nil).expect(t, 200, nil)
	a.json("GET", "/health/ready", "", nil).expect(t, 200, nil)
	a.json("POST", "/health", "", nil).expect(t, 405, nil)
	a.json("GET", "/unimplemented", "", nil).expect(t, 404, nil)
	a.json("GET", "/auth/me", "", nil).expect(t, 401, nil)
	a.json("POST", "/auth/register", "", map[string]string{"email": "test@example.org", "displayName": "Test", "password": "long-test-password"}).expect(t, 401, nil)

	var auth authResponse
	first, second := concurrentResults(func() testResponse {
		return a.json("POST", "/auth/register", "", map[string]string{"email": "test@example.org", "displayName": "Test",
			"password": "long-test-password", "setupToken": setupForTests})
	})
	expectOneSuccess(t, first, second, 403, &auth)
	if auth.Role != "admin" {
		t.Fatal("first account must be administrator")
	}
	var salt struct{ Salt string }
	a.json("POST", "/auth/password-salt", "", map[string]string{"email": "TEST@example.org"}).expect(t, 200, &salt)
	a.json("POST", "/auth/login", "", map[string]string{"email": "TEST@example.org", "password": "wrong"}).expect(t, 401, nil)
	var verified authResponse
	a.json("POST", "/auth/login", "", map[string]string{"email": "TEST@example.org", "passwordVerifier": passwordVerifier("long-test-password", salt.Salt)}).expect(t, 200, &verified)
	a.json("POST", "/auth/logout", verified.AccessToken, nil).expect(t, 204, nil)
	a.json("GET", "/auth/me", verified.AccessToken, nil).expect(t, 401, nil)
	a.json("GET", "/auth/me", auth.AccessToken, nil).expect(t, 200, nil)

	const clientID = "agents-anywhere-dsh-plugin"
	const callback = "http://127.0.0.1:34567/oauth/callback"
	const verifier = "012345678901234567890123456789012345678901234567890123"
	payload := map[string]any{"client_id": clientID, "response_type": "code", "redirect_uri": callback,
		"state": "state contains &", "code_challenge": challenge(verifier)}
	var authRedirect struct{ RedirectURL string }
	payload["redirect_uri"] = "http://localhost:34567/oauth/callback"
	a.json("POST", "/oauth/authorize", auth.AccessToken, payload).expect(t, 422, nil)
	payload["redirect_uri"] = callback
	payload["approved"] = false
	a.json("POST", "/oauth/authorize", auth.AccessToken, payload).expect(t, 200, &authRedirect)
	back, _ := url.Parse(authRedirect.RedirectURL)
	if back.Query().Get("error") != "access_denied" || back.Query().Get("state") != "state contains &" || back.Query().Has("code") {
		t.Fatal("unexpected denial callback")
	}
	payload["approved"] = true
	a.json("POST", "/oauth/authorize", auth.AccessToken, payload).expect(t, 200, &authRedirect)
	back, _ = url.Parse(authRedirect.RedirectURL)
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID},
		"redirect_uri": {callback}, "code": {back.Query().Get("code")}, "code_verifier": {verifier + "X"}}
	trade := func() testResponse {
		return a.send("POST", "/oauth/token", "", "application/x-www-form-urlencoded", []byte(form.Encode()))
	}
	trade().expect(t, 400, nil)
	form.Set("code_verifier", verifier)
	first, second = concurrentResults(trade)
	var obtained struct {
		Access string `json:"access_token"`
	}
	expectOneSuccess(t, first, second, 400, &obtained)
	a.json("GET", "/auth/me", obtained.Access, nil).expect(t, 200, nil)
	a.json("POST", "/oauth/authorize", auth.AccessToken, payload).expect(t, 200, &authRedirect)
	back, _ = url.Parse(authRedirect.RedirectURL)
	form.Set("code", back.Query().Get("code"))
	if err := a.db.Model(&oauthCode{}).Where("code_hash = ?", digest(form.Get("code"))).Update("expires_at", clock().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	trade().expect(t, 400, nil)

	var qr struct {
		LoginToken string
		UserID     string
	}
	a.json("POST", "/auth/mobile-login/qr", auth.AccessToken, nil).expect(t, 200, &qr)
	scan := map[string]string{"loginToken": qr.LoginToken, "userId": qr.UserID, "deviceName": "测试手机"}
	a.json("POST", "/auth/mobile-login/exchange", "", scan).expect(t, 401, nil)
	var status struct{ Status string }
	a.json("POST", "/auth/mobile-login/request", "", scan).expect(t, 200, &status)
	if status.Status != "pending_web_confirm" {
		t.Fatal(status.Status)
	}
	a.json("POST", "/auth/mobile-login/confirm", auth.AccessToken, scan).expect(t, 200, &status)
	if status.Status != "approved" {
		t.Fatal(status.Status)
	}
	first, second = concurrentResults(func() testResponse { return a.json("POST", "/auth/mobile-login/exchange", "", scan) })
	var mobile struct {
		Auth         authResponse
		RefreshToken string
	}
	expectOneSuccess(t, first, second, 401, &mobile)
	a.json("POST", "/auth/mobile-login/status", "", scan).expect(t, 200, &status)
	if status.Status != "consumed" {
		t.Fatal(status.Status)
	}
	refresh := map[string]string{"refreshToken": mobile.RefreshToken}
	a.json("POST", "/auth/mobile-login/refresh", "", refresh).expect(t, 200, nil)
	a.json("POST", "/auth/logout", mobile.Auth.AccessToken, refresh).expect(t, 204, nil)
	a.json("POST", "/auth/mobile-login/refresh", "", refresh).expect(t, 401, nil)

	a.json("POST", "/auth/mobile-login/qr", auth.AccessToken, nil).expect(t, 200, &qr)
	scan["loginToken"] = qr.LoginToken
	if err := a.db.Model(&mobileLogin{}).Where("token_hash = ?", digest(qr.LoginToken)).Update("expires_at", clock().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	a.json("POST", "/auth/mobile-login/status", "", scan).expect(t, 200, &status)
	if status.Status != "expired" {
		t.Fatal(status.Status)
	}
	a.json("POST", "/auth/mobile-login/request", "", scan).expect(t, 401, nil)

	a.json("POST", "/auth/mobile-login/qr", auth.AccessToken, nil).expect(t, 200, &qr)
	scan["loginToken"] = qr.LoginToken
	a.json("POST", "/auth/mobile-login/request", "", scan).expect(t, 200, nil)
	a.json("POST", "/auth/mobile-login/confirm", auth.AccessToken,
		map[string]any{"loginToken": qr.LoginToken, "approved": false}).expect(t, 200, &status)
	if status.Status != "rejected" {
		t.Fatal(status.Status)
	}
	a.json("POST", "/auth/mobile-login/exchange", "", scan).expect(t, 401, nil)

	a.Close()
	a.json("GET", "/health/ready", "", nil).expect(t, 503, nil)
	a.json("GET", "/health/live", "", nil).expect(t, 200, nil)
}

func TestMySQLDevicesPairingAndChannel(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "owner@example.org")
	other := a.signup(t, "other@example.org")
	if owner.Role != "admin" || other.Role != "member" {
		t.Fatal("unexpected roles")
	}
	type registration struct {
		Connector      deviceView
		ConnectorToken string
	}
	installation := map[string]string{"name": "Lab", "connectorKind": "desktop", "installationId": "4fe3d540-1ca2-416a-9512-030f42f08c04"}
	var registered, renewed registration
	a.json("POST", "/connectors", owner.AccessToken, installation).expect(t, 200, &registered)
	a.json("POST", "/connectors", owner.AccessToken, installation).expect(t, 200, &renewed)
	id := registered.Connector.ID
	if renewed.Connector.ID != id || renewed.ConnectorToken == registered.ConnectorToken {
		t.Fatal("installation retry lost device identity or failed to reissue its token")
	}
	path := "/connectors/" + id
	a.json("GET", path, other.AccessToken, nil).expect(t, 404, nil)
	a.json("PATCH", path+"/device-settings", other.AccessToken, map[string]bool{"confirmQuitOnShutdown": true}).expect(t, 404, nil)
	a.json("POST", path+"/revoke", other.AccessToken, nil).expect(t, 404, nil)
	a.json("DELETE", path, other.AccessToken, nil).expect(t, 404, nil)
	makeAccess := func(token string) testResponse {
		return a.send("POST", "/connector/auth", "Connector "+id+":"+token, "", nil)
	}
	makeAccess(registered.ConnectorToken).expect(t, 401, nil)
	var access struct{ AccessToken string }
	makeAccess(renewed.ConnectorToken).expect(t, 200, &access)

	var paired struct{ PairingID, Code string }
	a.json("POST", "/pairing/start", "", map[string]string{"serverUrl": a.http.URL}).expect(t, 200, &paired)
	claim := map[string]string{"code": paired.Code, "connectorId": id, "connectorToken": renewed.ConnectorToken}
	a.json("POST", "/pairing/claim", other.AccessToken, claim).expect(t, 409, nil)
	var claimed registration
	first, second := concurrentResults(func() testResponse { return a.json("POST", "/pairing/claim", owner.AccessToken, claim) })
	expectOneSuccess(t, first, second, 409, &claimed)
	if claimed.Connector.ID != id {
		t.Fatal("claim must reuse the existing device")
	}
	poll := func() testResponse {
		return a.json("POST", "/pairing/poll", "", map[string]string{"pairingId": paired.PairingID})
	}
	first, second = concurrentResults(poll)
	type pollReply struct {
		Status string
		Config *struct{ ConnectorID, ConnectorToken string }
	}
	var one, two pollReply
	first.expect(t, 200, &one)
	second.expect(t, 200, &two)
	if one.Status != "claimed" {
		one, two = two, one
	}
	if one.Config == nil || one.Config.ConnectorID != id || one.Config.ConnectorToken != renewed.ConnectorToken ||
		two.Status != "consumed" || two.Config != nil {
		t.Fatalf("pairing credentials were not delivered exactly once: states %q/%q, config present %t/%t",
			one.Status, two.Status, one.Config != nil, two.Config != nil)
	}
	a.json("POST", "/pairing/start", "", map[string]string{"serverUrl": a.http.URL}).expect(t, 200, &paired)
	if err := a.db.Model(&pairing{}).Where("id = ?", paired.PairingID).Update("expires_at", clock().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	poll().expect(t, 200, &two)
	if two.Status != "expired" || two.Config != nil {
		t.Fatal("expired pairing returned credentials")
	}

	a.json("POST", "/pairing/start", "", map[string]string{"serverUrl": a.http.URL}).expect(t, 200, &paired)
	a.json("POST", "/pairing/claim", owner.AccessToken, map[string]string{"code": paired.Code, "name": "New device"}).
		expect(t, 200, &claimed)
	poll().expect(t, 200, &one)
	if one.Status != "claimed" || one.Config == nil || one.Config.ConnectorID != claimed.Connector.ID || claimed.Connector.ID == id {
		t.Fatal("new pairing did not issue a new device configuration")
	}

	ingest := map[string]any{"notifications": []any{
		map[string]any{"method": "connector.preferencesUpdated", "params": map[string]any{"example": json.Number("9007199254740993")}},
		map[string]string{"method": "timeline.sync"},
		map[string]string{"method": "connector.heartbeat"},
	}}
	var batch struct {
		Accepted int
		Rejected []rejection
	}
	a.json("POST", "/connector/ingest", access.AccessToken, ingest).expect(t, 200, &batch)
	if batch.Accepted != 2 || len(batch.Rejected) != 1 || batch.Rejected[0].Index != 1 {
		t.Fatal("batch did not isolate rejection")
	}
	response := a.json("GET", path+"/preferences", owner.AccessToken, nil)
	response.expect(t, 200, nil)
	if !bytes.Contains(response.body, []byte("9007199254740993")) {
		t.Fatal("preference integer was rounded")
	}
	var state struct{ Delivered *bool }
	a.json("PATCH", path+"/device-settings", owner.AccessToken, map[string]bool{"confirmQuitOnShutdown": true}).expect(t, 200, &state)
	if state.Delivered == nil || *state.Delivered {
		t.Fatal("offline save must report undelivered")
	}
	wsURL := "ws" + strings.TrimPrefix(a.http.URL, "http") + apiPrefix + "/connector/ws"
	open := func() (*websocket.Conn, *http.Response, error) {
		return websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + access.AccessToken}, "X-Device-OS": {"windows"}})
	}
	ws, _, err := open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(8 * time.Second))
	var request struct {
		ID, Type, Method string
		Params           struct{ Settings settings }
	}
	if err := ws.ReadJSON(&request); err != nil {
		t.Fatal(err)
	}
	if request.Type != "request" || request.Method != settingsMethod || !request.Params.Settings.ConfirmQuitOnShutdown {
		t.Fatalf("initial settings RPC is incorrect: %+v", request)
	}
	reply := func() {
		if err := ws.WriteJSON(map[string]any{"id": request.ID, "type": "response", "ok": true, "result": map[string]bool{"applied": true}}); err != nil {
			t.Fatal(err)
		}
	}
	reply()
	duplicateSocket, _, err := open()
	if err != nil {
		t.Fatal(err)
	}
	_ = duplicateSocket.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err = duplicateSocket.ReadMessage()
	_ = duplicateSocket.Close()
	if !websocket.IsCloseError(err, 4409) {
		t.Fatalf("duplicate connection result: %v", err)
	}
	patch := make(chan testResponse, 1)
	go func() {
		patch <- a.json("PATCH", path+"/device-settings", owner.AccessToken, map[string]bool{"confirmQuitOnShutdown": false})
	}()
	if err := ws.ReadJSON(&request); err != nil {
		t.Fatal(err)
	}
	if request.Params.Settings.ConfirmQuitOnShutdown {
		t.Fatal("RPC must preserve false values")
	}
	reply()
	(<-patch).expect(t, 200, &state)
	if state.Delivered == nil || !*state.Delivered {
		t.Fatal("successful acknowledgement should report delivered")
	}
	a.json("POST", path+"/revoke", owner.AccessToken, nil).expect(t, 200, &renewed)
	a.json("POST", "/connector/ingest", access.AccessToken, ingest).expect(t, 401, nil)
	_, _, err = ws.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
		t.Fatalf("revocation did not close old websocket: %v", err)
	}
	makeAccess(renewed.ConnectorToken).expect(t, 200, nil)
	a.json("DELETE", path, owner.AccessToken, nil).expect(t, 204, nil)
	makeAccess(renewed.ConnectorToken).expect(t, 401, nil)
	a.json("POST", "/connectors", owner.AccessToken, installation).expect(t, 409, nil)

	if err := a.PruneExpired(context.Background()); err != nil {
		t.Fatal(err)
	}
	pool, _ := a.db.DB()
	if err := migrate(context.Background(), pool); err != nil {
		t.Fatal(fmt.Errorf("migration must be safe to rerun: %w", err))
	}

	restarted, err := New(context.Background(), a.db, a.config, a.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	web := httptest.NewServer(restarted.Handler())
	t.Cleanup(web.Close)
	b := testApp{restarted, web}
	b.json("GET", "/auth/me", owner.AccessToken, nil).expect(t, 200, nil)
	var list struct{ Connectors []deviceView }
	b.json("GET", "/connectors", owner.AccessToken, nil).expect(t, 200, &list)
	if len(list.Connectors) != 1 || list.Connectors[0].ID != claimed.Connector.ID || list.Connectors[0].Status != "offline" {
		t.Fatal("recreated server did not recover persisted device data")
	}
}
