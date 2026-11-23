package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func TestDesktopWorkbenchWebSocketOrigin(t *testing.T) {
	s := &Server{}
	r := gin.New()
	for _, route := range []struct {
		path           string
		allowWorkbench bool
	}{
		{"/client", true},
		{"/connector", false},
	} {
		r.GET(route.path, func(c *gin.Context) {
			ws, err := s.upgrade(c, route.allowWorkbench)
			if err == nil {
				ws.Close()
			}
		})
	}
	server := httptest.NewServer(r)
	defer server.Close()
	for _, test := range []struct {
		name, path string
		origins    []string
		wantStatus int
	}{
		{"desktop", "/client", []string{"aa-workbench://web"}, http.StatusSwitchingProtocols},
		{"same origin", "/client", []string{server.URL}, http.StatusSwitchingProtocols},
		{"native connector", "/connector", nil, http.StatusSwitchingProtocols},
		{"different desktop host", "/client", []string{"aa-workbench://another"}, http.StatusForbidden},
		{"untrusted web", "/client", []string{"https://other.example.org"}, http.StatusForbidden},
		{"multiple origins", "/client", []string{desktopWorkbenchOrigin, server.URL}, http.StatusForbidden},
		{"connector rejects desktop origin", "/connector", []string{desktopWorkbenchOrigin}, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			url := "ws" + strings.TrimPrefix(server.URL, "http") + test.path
			conn, response, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": test.origins})
			if conn != nil {
				defer conn.Close()
			}
			if response == nil {
				t.Fatalf("no handshake response: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.wantStatus {
				t.Fatalf("handshake status = %d, want %d: %v", response.StatusCode, test.wantStatus, err)
			}
		})
	}
}

func TestStaticWebAndProxyOrigins(t *testing.T) {
	previousMode := gin.Mode()
	defer gin.SetMode(previousMode)
	gin.SetMode(gin.TestMode)
	dist := t.TempDir()
	if err := os.Mkdir(filepath.Join(dist, "share"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "dashboard", "share/index.html": "share shell"} {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{config: Config{WebDir: dist, TrustedProxies: []string{"192.0.2.0/24"},
		AllowedOrigins: []string{"https://other.example.org"}}}
	if err := s.openWeb(); err != nil {
		t.Fatal(err)
	}
	defer s.web.Close()
	r := gin.New()
	r.Use(s.cors)
	r.NoRoute(s.fallback)
	r.GET("/api/v2/origin", func(c *gin.Context) { c.String(200, s.origin(c)) })
	check := func(method, path, remote, origin string, proxy bool) (int, string, string) {
		t.Helper()
		req := httptest.NewRequest(method, "http://inside:8080"+path, nil)
		req.RemoteAddr = remote
		req.Header.Set("Origin", origin)
		if method == "OPTIONS" {
			req.Header.Set("Access-Control-Request-Method", "GET")
		}
		if proxy {
			req.Header.Set("X-Forwarded-Host", "public.example.org")
			req.Header.Set("X-Forwarded-Proto", "https")
		}
		out := httptest.NewRecorder()
		r.ServeHTTP(out, req)
		result := out.Result()
		defer result.Body.Close()
		raw, _ := io.ReadAll(result.Body)
		return result.StatusCode, string(raw), result.Header.Get("Access-Control-Allow-Origin")
	}
	if code, body, _ := check("GET", "/share/example", "192.0.2.1:4250", "", false); code != 200 || body != "share shell" {
		t.Fatal(code, body)
	}
	if code, body, _ := check("GET", "/api/v2/missing", "192.0.2.1:4250", "", false); code != 404 || strings.Contains(body, "dashboard") {
		t.Fatal(code, body)
	}
	if code, _, _ := check("GET", "/_next/static/missing.js", "192.0.2.1:4250", "", false); code != 404 {
		t.Fatal(code)
	}
	if code, body, allow := check("GET", "/api/v2/origin", "192.0.2.1:4250", "https://public.example.org", true); code != 200 || body != "https://public.example.org" || allow != body {
		t.Fatal(code, body, allow)
	}
	if _, body, allow := check("GET", "/api/v2/origin", "198.51.100.1:4250", "https://public.example.org", true); body != "http://inside:8080" || allow != "" {
		t.Fatal(body, allow)
	}
	if code, _, allow := check("OPTIONS", "/api/v2/origin", "192.0.2.1:4250", "https://other.example.org", true); code != 204 || allow != "https://other.example.org" {
		t.Fatal(code, allow)
	}
	if code, _, allow := check("OPTIONS", "/api/v2/origin", "192.0.2.1:4250", "https://elsewhere.example.org", true); code != 403 || allow != "" {
		t.Fatal(code, allow)
	}
}
