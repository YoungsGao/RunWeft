package server

import (
	_ "embed"

	"github.com/gin-gonic/gin"
)

//go:embed pages/login.html
var loginHTML []byte

//go:embed pages/login.js
var loginJS []byte

func (s *Server) loginPage(c *gin.Context) {
	noCache(c)
	c.Header("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(200, "text/html; charset=utf-8", loginHTML)
}

func (s *Server) loginScript(c *gin.Context) {
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(200, "text/javascript; charset=utf-8", loginJS)
}
