package server

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func (s *Server) openWeb() error {
	for _, raw := range s.config.TrustedProxies {
		network, err := netip.ParsePrefix(raw)
		if err != nil {
			ip, ipErr := netip.ParseAddr(raw)
			if ipErr != nil {
				return errors.New("AA_TRUSTED_PROXIES must contain IP addresses or CIDR networks")
			}
			network = netip.PrefixFrom(ip, ip.BitLen())
		}
		s.proxyNetworks = append(s.proxyNetworks, network.Masked())
	}
	s.allowedOrigins = make(map[string]bool, len(s.config.AllowedOrigins))
	for _, origin := range s.config.AllowedOrigins {
		if !validOrigin(origin) {
			return errors.New("AA_ALLOWED_ORIGINS must contain HTTP(S) origins")
		}
		s.allowedOrigins[strings.ToLower(origin)] = true
	}
	if s.config.WebDir == "" {
		return nil
	}
	root, err := os.OpenRoot(s.config.WebDir)
	if err != nil {
		return errors.New("AA_WEB_DIR is not an accessible directory")
	}
	file, err := root.Stat("index.html")
	if err != nil || !file.Mode().IsRegular() {
		_ = root.Close()
		return errors.New("AA_WEB_DIR must point to the root of the Next static export")
	}
	s.web = root
	return nil
}

func (s *Server) trustedProxy(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, network := range s.proxyNetworks {
		if network.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

func (s *Server) originAllowed(c *gin.Context, value string) bool {
	return validOrigin(value) && (strings.EqualFold(value, s.origin(c)) || s.allowedOrigins[strings.ToLower(value)])
}

func (s *Server) cors(c *gin.Context) {
	if !strings.HasPrefix(c.Request.URL.Path, apiPrefix+"/") {
		c.Next()
		return
	}
	origin := c.GetHeader("Origin")
	preflight := c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != ""
	if origin == "" {
		c.Next()
		return
	}
	c.Writer.Header().Add("Vary", "Origin")
	if !s.originAllowed(c, origin) {
		if preflight {
			fail(c, 403, "origin is not permitted")
			return
		}
		c.Next()
		return
	}
	c.Header("Access-Control-Allow-Origin", origin)
	c.Header("Access-Control-Expose-Headers", "ETag, Content-Disposition, X-File-Name, X-File-Sha256, X-File-Size, X-Request-ID")
	if preflight {
		c.Writer.Header().Add("Vary", "Access-Control-Request-Method, Access-Control-Request-Headers")
		c.Header("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match, If-None-Match, Range, X-Device-OS, X-Connector-Token")
		c.Header("Access-Control-Max-Age", "600")
		c.AbortWithStatus(204)
		return
	}
	c.Next()
}

const desktopWorkbenchOrigin = "aa-workbench://web"

func (s *Server) upgrade(c *gin.Context, allowDesktopWorkbench bool) (*websocket.Conn, error) {
	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second, CheckOrigin: func(r *http.Request) bool {
		values := r.Header.Values("Origin")
		return len(values) == 0 || len(values) == 1 &&
			(s.originAllowed(c, values[0]) || allowDesktopWorkbench && values[0] == desktopWorkbenchOrigin)
	}}
	headers := http.Header{}
	if id := c.Writer.Header().Get("X-Request-ID"); id != "" {
		headers.Set("X-Request-ID", id)
	}
	return upgrader.Upgrade(c.Writer, c.Request, headers)
}

func (s *Server) fallback(c *gin.Context) {
	raw := c.Request.URL.Path
	if s.web == nil || (c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead) ||
		raw == apiPrefix || strings.HasPrefix(raw, apiPrefix+"/") || strings.ContainsAny(raw, "\\\x00") {
		fail(c, 404, "Not Found")
		return
	}
	relative := strings.Trim(raw, "/")
	for _, part := range strings.Split(relative, "/") {
		if part == ".." || part == "." || strings.HasPrefix(part, ".") {
			fail(c, 404, "Not Found")
			return
		}
	}
	if relative != "" {
		for _, candidate := range []string{relative, path.Join(relative, "index.html"), relative + ".html"} {
			if s.serveWeb(c, candidate) {
				return
			}
		}
		if path.Ext(relative) != "" || strings.HasPrefix(relative, "_next/") || strings.HasPrefix(relative, "assets/") || strings.HasPrefix(relative, "brand/") {
			fail(c, 404, "Not Found")
			return
		}
		if strings.HasPrefix(relative, "share/") && s.serveWeb(c, "share/index.html") {
			return
		}
	}
	if !s.serveWeb(c, "index.html") {
		fail(c, 404, "Not Found")
	}
}

func (s *Server) serveWeb(c *gin.Context, name string) bool {
	f, err := s.web.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
	if strings.HasPrefix(name, "_next/static/") {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	} else if path.Ext(name) == ".html" {
		c.Header("Cache-Control", "no-cache")
	}
	http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), f)
	return true
}
