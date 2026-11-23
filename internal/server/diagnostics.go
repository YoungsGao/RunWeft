package server

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var logID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,190}$`)

func safeLogID(value string) string {
	if logID.MatchString(value) {
		return value
	}
	return ""
}

type diagnostics struct {
	handler       http.Handler
	http          *prometheus.HistogramVec
	rpc           *prometheus.HistogramVec
	connections   *prometheus.CounterVec
	dropped       *prometheus.CounterVec
	notifications prometheus.Gauge
	inflight      prometheus.Gauge
	queue         *prometheus.GaugeVec
	queueSampleOK prometheus.Gauge
	rejected      prometheus.Counter
}

func newDiagnostics(s *Server) *diagnostics {
	r := prometheus.NewRegistry()
	d := &diagnostics{
		http:          prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "aa_http_request_duration_seconds", Help: "Completed HTTP requests by route template and status class."}, []string{"route", "method", "status_class"}),
		rpc:           prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "aa_rpc_duration_seconds", Help: "Connector RPC calls by method, result and hop.", Buckets: []float64{.01, .05, .1, .25, .5, 1, 2, 5, 10, 30, 120, 300}}, []string{"method", "result", "transport"}),
		connections:   prometheus.NewCounterVec(prometheus.CounterOpts{Name: "aa_connector_connections_total", Help: "Connector socket lifecycle events."}, []string{"event"}),
		dropped:       prometheus.NewCounterVec(prometheus.CounterOpts{Name: "aa_backpressure_events_total", Help: "Requests or frames discarded at bounded buffers."}, []string{"buffer"}),
		notifications: prometheus.NewGauge(prometheus.GaugeOpts{Name: "aa_connector_notifications_queued", Help: "Notifications waiting in Server memory."}),
		inflight:      prometheus.NewGauge(prometheus.GaugeOpts{Name: "aa_http_requests_in_flight", Help: "HTTP requests currently being served."}),
		queue:         prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "aa_message_queue_entries", Help: "Stored message queue entries at the last successful sample."}, []string{"state"}),
		queueSampleOK: prometheus.NewGauge(prometheus.GaugeOpts{Name: "aa_message_queue_sample_ok", Help: "One when the last MySQL queue sample completed."}),
		rejected:      prometheus.NewCounter(prometheus.CounterOpts{Name: "aa_connector_notifications_rejected_total", Help: "Connector notifications rejected by validation or storage."}),
	}
	r.MustRegister(collectors.NewGoCollector(), d.http, d.rpc, d.connections, d.dropped, d.notifications, d.inflight, d.queue, d.queueSampleOK, d.rejected)
	r.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "aa_connector_connections", Help: "Connector sockets owned by this Server process."}, func() float64 { return float64(s.hub.Stats().LocalConnections) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "aa_connector_rpcs_pending", Help: "RPCs waiting for a local WebSocket response."}, func() float64 { return float64(s.hub.Stats().PendingLocal) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "aa_redis_rpcs_pending", Help: "RPCs waiting for a remote Server response."}, func() float64 { return float64(s.hub.Stats().PendingRedis) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "aa_websocket_subscriptions", Help: "Session and dashboard subscribers in this process."}, func() float64 { return float64(s.streams.subscriptionCount()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "aa_database_connections_in_use", Help: "MySQL pool connections currently borrowed."}, func() float64 {
			pool, err := s.db.DB()
			if err != nil {
				return 0
			}
			return float64(pool.Stats().InUse)
		}),
	)
	d.handler = promhttp.HandlerFor(r, promhttp.HandlerOpts{MaxRequestsInFlight: 2, Timeout: 3 * time.Second})
	for _, label := range []string{"queued", "sending", "failed"} {
		d.queue.WithLabelValues(label)
	}
	return d
}

func (s *Server) observeRPC(event devicechannel.RPCObservation) {
	method := safeLogID(event.Method)
	if method == "" {
		method = "other"
	}
	s.diagnostics.rpc.WithLabelValues(method, event.Result, event.Transport).Observe(event.Duration.Seconds())
	level := slog.LevelDebug
	if event.Result != "ok" {
		level = slog.LevelWarn
	}
	s.log.Log(context.Background(), level, "connector rpc",
		"connectorId", safeLogID(event.ConnectorID), "runtimeId", safeLogID(event.RuntimeID), "sessionId", safeLogID(event.SessionID),
		"requestId", safeLogID(event.RequestID), "rpcId", safeLogID(event.RPCID), "rpcMethod", method,
		"transport", event.Transport, "outcome", event.Result, "durationMs", event.Duration.Milliseconds())
}

func httpMethodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead, http.MethodOptions:
		return method
	default:
		return "OTHER"
	}
}

func (s *Server) observeHTTP(c *gin.Context) {
	id := randomToken("req_", 12)
	c.Header("X-Request-ID", id)
	c.Request = c.Request.WithContext(devicechannel.WithRequestID(c.Request.Context(), id))
	start := time.Now()
	s.diagnostics.inflight.Inc()
	defer func() {
		s.diagnostics.inflight.Dec()
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		status := c.Writer.Status()
		method := httpMethodLabel(c.Request.Method)
		duration := time.Since(start)
		s.diagnostics.http.WithLabelValues(route, method, strconv.Itoa(status/100)+"xx").Observe(duration.Seconds())
		level := slog.LevelDebug
		if status >= 500 {
			level = slog.LevelWarn
		}
		s.log.Log(c.Request.Context(), level, "http request",
			"requestId", id, "method", method, "route", route, "status", status, "durationMs", duration.Milliseconds())
	}()
	c.Next()
}

func (s *Server) queueMetrics() {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		s.sampleQueueMetrics()
		select {
		case <-s.workerCtx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) sampleQueueMetrics() {
	ctx, cancel := context.WithTimeout(s.workerCtx, 2*time.Second)
	defer cancel()
	var counts []struct {
		Status string
		Count  int64
	}
	err := s.db.WithContext(ctx).Model(&queuedMessage{}).Select("status, COUNT(*) AS count").Group("status").Scan(&counts).Error
	if err != nil {
		s.diagnostics.queueSampleOK.Set(0)
		return
	}
	for _, label := range []string{"queued", "sending", "failed"} {
		s.diagnostics.queue.WithLabelValues(label).Set(0)
	}
	for _, value := range counts {
		switch value.Status {
		case "queued", "sending", "failed":
			s.diagnostics.queue.WithLabelValues(value.Status).Set(float64(value.Count))
		}
	}
	s.diagnostics.queueSampleOK.Set(1)
}

func (s *Server) observeDrain(c *gin.Context) {
	if s.draining.Load() && !strings.HasPrefix(c.Request.URL.Path, apiPrefix+"/health") {
		fail(c, http.StatusServiceUnavailable, "server is shutting down")
		return
	}
	c.Next()
}
