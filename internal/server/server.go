package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
)

const (
	apiPrefix = "/api/v2"
	version   = "0.1.0"
	maxBody   = 8 << 20
)

type Config struct {
	Secret           string
	SetupToken       string
	PublicOrigin     string
	RegistrationOpen bool
	FilesDir         string
	RedisURL         string
	RabbitMQURL      string
	WebDir           string
	AllowedOrigins   []string
	TrustedProxies   []string
	TokensURL        string
}

type Server struct {
	db                *gorm.DB
	config            Config
	log               *slog.Logger
	hub               *devicechannel.Hub
	router            *gin.Engine
	instanceID        string
	startedAt         time.Time
	setupExpiry       time.Time
	deviceLocks       [64]sync.Mutex
	settingsLocks     [64]sync.Mutex
	runtimeLocks      [64]sync.Mutex
	teamWake          chan string
	streams           *streamHub
	live              *liveCache
	runtimeReconciled sync.Map
	workerCtx         context.Context
	stopWorkers       context.CancelFunc
	queueWorking      sync.Map
	queueSlots        chan struct{}
	files             *os.Root
	temporaryFiles    string
	terminalRelays    sync.Map
	redis             *devicechannel.Redis
	modelWorking      sync.Map
	modelSlots        chan struct{}
	web               *os.Root
	allowedOrigins    map[string]bool
	proxyNetworks     []netip.Prefix
	closeOnce         sync.Once
	draining          atomic.Bool
	drainOnce         sync.Once
	drainDone         chan struct{}
	workMu            sync.Mutex
	work              sync.WaitGroup
	diagnostics       *diagnostics
	notificationBytes atomic.Int64
	ingestSlots       chan struct{}
	apCreateSlots     chan struct{}
}

func New(ctx context.Context, db *gorm.DB, config Config, log *slog.Logger) (*Server, error) {
	if len(config.Secret) < 32 {
		return nil, errors.New("AA_SECRET must contain at least 32 bytes")
	}
	if config.PublicOrigin != "" && !validOrigin(config.PublicOrigin) {
		return nil, errors.New("AA_PUBLIC_ORIGIN must be an HTTP(S) origin without a path")
	}
	if config.SetupToken != "" && len(config.SetupToken) < 24 {
		return nil, errors.New("AA_SETUP_TOKEN must contain at least 24 bytes")
	}
	if err := validateRabbitMQURL(config.RabbitMQURL); err != nil {
		return nil, err
	}
	config.TokensURL = strings.TrimRight(strings.TrimSpace(config.TokensURL), "/")
	if config.TokensURL != "" && !validOrigin(config.TokensURL) {
		return nil, errors.New("AA_TOKENS_URL must be an HTTP(S) origin")
	}
	s := &Server{
		db: db, config: config, log: log, hub: devicechannel.New(),
		instanceID:    randomToken("go_", 12),
		startedAt:     clock(),
		setupExpiry:   clock().Add(30 * time.Minute),
		teamWake:      make(chan string, 256),
		streams:       newStreamHub(),
		live:          newLiveCache(),
		drainDone:     make(chan struct{}),
		ingestSlots:   make(chan struct{}, 8),
		apCreateSlots: make(chan struct{}, 16),
	}
	var count int64
	if err := db.WithContext(ctx).Model(&user{}).Count(&count).Error; err != nil {
		return nil, err
	}
	if count == 0 && s.config.SetupToken == "" {
		return nil, errors.New("AA_SETUP_TOKEN or AA_SETUP_TOKEN_FILE is required to initialize an empty database")
	}
	if err := s.openWeb(); err != nil {
		return nil, err
	}
	if err := s.openFileStore(); err != nil {
		if s.web != nil {
			_ = s.web.Close()
		}
		return nil, err
	}
	s.workerCtx, s.stopWorkers = context.WithCancel(context.Background())
	if config.RedisURL != "" {
		coord, err := devicechannel.NewRedis(ctx, config.RedisURL, digest(config.Secret)[:24], s.instanceID)
		if err != nil {
			s.Close()
			return nil, err
		}
		s.redis = coord
		s.hub = devicechannel.NewDistributed(coord)
		if err := coord.Start(ctx, s.hub, s.streams.remoteSignal); err != nil {
			s.Close()
			return nil, errors.New("Redis Pub/Sub is unavailable")
		}
		s.streams.broadcast = coord.Broadcast
	}
	s.diagnostics = newDiagnostics(s)
	s.hub.Observe = s.observeRPC
	s.streams.onOverflow = func() { s.diagnostics.dropped.WithLabelValues("websocket_live").Inc() }
	s.router = s.routes()
	s.queueSlots = make(chan struct{}, 16)
	s.modelSlots = make(chan struct{}, 4)
	s.startWorker(s.sweepTeams)
	s.startWorker(s.sweepQueues)
	s.startWorker(s.sweepFiles)
	s.startWorker(s.sweepModelChannels)
	s.startWorker(s.queueMetrics)
	if s.config.RabbitMQURL != "" {
		s.startWorker(s.runAsyncJobs)
	}
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.router }

func (s *Server) Close() {
	s.closeOnce.Do(s.close)
}

func (s *Server) close() {
	s.BeginDrain()
	<-s.drainDone
	s.work.Wait()
	if s.redis != nil {
		s.redis.Close()
	}
	if s.web != nil {
		_ = s.web.Close()
	}
	if s.temporaryFiles != "" {
		if dir, err := s.files.Open("."); err == nil {
			if names, err := dir.Readdirnames(-1); err == nil {
				for _, name := range names {
					_ = s.files.Remove(name)
				}
			}
			_ = dir.Close()
		}
	}
	_ = s.files.Close()
	if s.temporaryFiles != "" {
		_ = os.Remove(s.temporaryFiles)
	}
}

// BeginDrain rejects new work but leaves database and file handles available
// until HTTP shutdown and the background tasks have finished using them.
func (s *Server) BeginDrain() {
	s.drainOnce.Do(func() {
		s.workMu.Lock()
		s.draining.Store(true)
		s.stopWorkers()
		s.workMu.Unlock()
		s.streams.close()
		go func() { defer close(s.drainDone); s.hub.Close() }()
	})
}

func (s *Server) startWorker(fn func()) bool {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.draining.Load() {
		return false
	}
	s.work.Go(fn)
	return true
}

func (s *Server) coordinationMode() string {
	if s.redis != nil {
		return "redis"
	}
	return "memory"
}

func (s *Server) routes() *gin.Engine {
	r := gin.New()
	r.Use(s.observeHTTP)
	r.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		s.log.Error("unexpected request failure", "route", c.FullPath(), "requestId", devicechannel.RequestID(c.Request.Context()))
		fail(c, http.StatusInternalServerError, "internal server error")
	}))
	_ = r.SetTrustedProxies(nil)
	r.RedirectTrailingSlash = false
	r.HandleMethodNotAllowed = true
	r.Use(s.cors)
	r.Use(s.observeDrain)
	r.NoRoute(s.fallback)
	r.NoMethod(func(c *gin.Context) { fail(c, 405, "Method Not Allowed") })
	if s.web == nil {
		r.GET("/", s.loginPage)
		r.GET("/assets/login.js", s.loginScript)
	}

	v := r.Group(apiPrefix)
	v.GET("/health", s.health)
	v.GET("/health/live", s.health)
	v.GET("/health/ready", s.ready)

	// Deployment-wide bounds also apply when the server sees proxy addresses.
	loginRate := throttle(10, 25)
	pairingRate := throttle(3, 12)
	issuanceRate := throttle(20, 40)

	v.GET("/auth/config", s.authConfig)
	v.POST("/auth/password-salt", loginRate, s.passwordSalt)
	v.POST("/auth/register", loginRate, s.register)
	v.POST("/auth/login", loginRate, s.login)
	v.POST("/auth/change-password", s.requireUser, loginRate, s.changePassword)
	v.POST("/auth/logout", s.requireUser, s.logout)
	v.GET("/auth/me", s.requireUser, s.me)

	v.GET("/.well-known/oauth-authorization-server", s.oauthMetadata)
	v.GET("/oauth/authorize", s.oauthAuthorizeGET)
	v.POST("/oauth/authorize", issuanceRate, s.requireUser, s.oauthAuthorizePOST)
	v.POST("/oauth/token", issuanceRate, s.oauthToken)

	mobile := v.Group("/auth/mobile-login")
	mobile.POST("/qr", issuanceRate, s.requireUser, s.mobileQR)
	mobile.POST("/request", s.mobileRequest)
	mobile.POST("/status", s.mobileStatus)
	mobile.POST("/confirm", s.requireUser, s.mobileConfirm)
	mobile.POST("/exchange", issuanceRate, s.mobileExchange)
	mobile.POST("/refresh", issuanceRate, s.mobileRefresh)

	v.POST("/pairing/start", issuanceRate, s.pairingStart)
	v.POST("/pairing/claim", s.requireUser, pairingRate, s.pairingClaim)
	v.POST("/pairing/poll", s.pairingPoll)

	devices := v.Group("/connectors", s.requireUser)
	devices.GET("", s.listDevices)
	devices.POST("", s.registerDevice)
	devices.GET("/:id", s.getDevice)
	devices.PATCH("/:id", s.patchDevice)
	devices.DELETE("/:id", s.deleteDevice)
	devices.POST("/:id/revoke", s.rotateDevice)
	devices.GET("/:id/preferences", s.devicePreferences)
	devices.GET("/:id/device-settings", s.getDeviceSettings)
	devices.PATCH("/:id/device-settings", s.patchDeviceSettings)
	devices.GET("/:id/protocol/capabilities", s.removedCapabilities)
	v.POST("/connector/auth", issuanceRate, s.connectorAuth)
	v.GET("/connector/health", s.connectorHealth)
	v.POST("/connector/ingest", s.connectorIngest)
	v.GET("/connector/ws", s.connectorWS)
	s.registerSessionRoutes(v, devices)
	s.registerRuntimeRoutes(devices)
	s.registerWorkflowRoutes(v)
	s.registerTeams(v)
	s.registerAdminRoutes(v)
	v.GET("/admin/metrics", s.requireUser, requireAdmin, func(c *gin.Context) {
		s.diagnostics.handler.ServeHTTP(c.Writer, c.Request)
	})
	s.registerModelRoutes(v)
	s.registerTokensRoutes(v)
	s.registerFileRoutes(v, devices)
	s.registerTerminalRoutes(v, devices)
	v.POST("/ws-ticket", issuanceRate, s.requireUser, s.wsTicket)
	v.GET("/dashboard/ws", s.dashboardWS)
	return r
}

func (s *Server) health(c *gin.Context) {
	c.JSON(200, gin.H{"status": "ok", "version": version, "serverTime": nowISO()})
}

func (s *Server) ready(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	var found string
	err := s.db.WithContext(ctx).Raw("SELECT version FROM schema_migrations WHERE version=?", schemaVersion).Row().Scan(&found)
	database := gin.H{"status": "ok", "schemaVersion": found}
	status, code := "ready", 200
	if err != nil {
		database = gin.H{"status": "error", "message": "database or schema unavailable"}
		status, code = "not_ready", 503
	}
	realtime := gin.H{"status": "ok"}
	redis := gin.H{"status": "not_configured"}
	if s.redis != nil {
		redis = gin.H{"status": "ok"}
		if err := s.redis.Ping(ctx); err != nil {
			redis = gin.H{"status": "error", "message": "Redis unavailable"}
			status, code = "not_ready", 503
		}
	}
	if s.draining.Load() || s.hub.Closed() {
		realtime = gin.H{"status": "error", "message": "connector channel is shutting down"}
		status, code = "not_ready", 503
	}
	c.JSON(code, gin.H{"status": status, "checks": gin.H{
		"database": database, "redis": redis, "realtime": realtime,
	}, "instanceId": s.instanceID, "serverTime": nowISO()})
}

func (s *Server) databaseError(c *gin.Context, err error) {
	// Database errors can contain user data. Log the type, never the SQL or arguments.
	s.log.Error("database request failed", "route", c.FullPath(), "type", fmt.Sprintf("%T", err),
		"requestId", devicechannel.RequestID(c.Request.Context()))
	fail(c, 500, "internal server error")
}

func (s *Server) deviceLock(id string) func() {
	return keyLock(&s.deviceLocks, id)
}

func keyLock(locks *[64]sync.Mutex, id string) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	lock := &locks[hash.Sum32()%uint32(len(locks))]
	lock.Lock()
	return lock.Unlock
}

func (s *Server) origin(c *gin.Context) string {
	if s.config.PublicOrigin != "" {
		return s.config.PublicOrigin
	}
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	if s.trustedProxy(c.Request.RemoteAddr) {
		candidate := c.GetHeader("X-Forwarded-Proto") + "://" + c.GetHeader("X-Forwarded-Host")
		if validOrigin(candidate) && !strings.Contains(c.GetHeader("X-Forwarded-Host"), ",") {
			return candidate
		}
	}
	return (&url.URL{Scheme: scheme, Host: c.Request.Host}).String()
}

func validOrigin(value string) bool {
	u, err := url.Parse(value)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		!strings.Contains(value, "#")
}

func clock() time.Time       { return time.Now().UTC().Truncate(time.Microsecond) }
func iso(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
func nowISO() string         { return iso(clock()) }

func optionalISO(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := iso(*t)
	return &v
}

func fail(c *gin.Context, status int, detail any) {
	c.AbortWithStatusJSON(status, gin.H{"detail": detail})
}

func missing(c *gin.Context, source, field string) {
	fail(c, 422, []gin.H{{"type": "missing", "loc": []string{source, field}, "msg": "Field required", "input": nil}})
}

func jsonBody(c *gin.Context, dst any) bool {
	return jsonInput(c, dst, '{')
}

func jsonInput(c *gin.Context, dst any, opening byte) bool {
	return jsonInputLimit(c, dst, opening, maxBody)
}

func jsonInputLimit(c *gin.Context, dst any, opening byte, limit int64) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	decoder := json.NewDecoder(c.Request.Body)
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			fail(c, 413, "request body too large")
		} else {
			fail(c, 422, "invalid JSON request")
		}
		return false
	}
	if len(raw) == 0 || raw[0] != opening || json.Unmarshal(raw, dst) != nil {
		fail(c, 422, "invalid JSON request")
		return false
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			fail(c, 413, "request body too large")
		} else {
			fail(c, 422, "invalid JSON request")
		}
		return false
	}
	return true
}

func noCache(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")
}

func equal(a, b string) bool { return hmac.Equal([]byte(a), []byte(b)) }

func (s *Server) mac(text string) []byte {
	mac := hmac.New(sha256.New, []byte(s.config.Secret))
	_, _ = mac.Write([]byte(text))
	return mac.Sum(nil)
}

func throttle(perSecond rate.Limit, burst int) gin.HandlerFunc {
	limiter := rate.NewLimiter(perSecond, burst)
	return func(c *gin.Context) {
		if !limiter.Allow() {
			c.Header("Retry-After", "1")
			fail(c, 429, "too many requests")
			return
		}
		c.Next()
	}
}
