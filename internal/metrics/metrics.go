// Package metrics defines all Prometheus metrics for GoEdge and provides a
// middleware that records them for every request.
//
// WHY PROMETHEUS?
// Prometheus is a pull-based monitoring system. Your app exposes a /metrics
// HTTP endpoint. Prometheus server scrapes it every N seconds and stores the
// time-series data. You can then visualise it in Grafana.
//
// METRIC TYPES:
//   - Counter:   monotonically increasing number (total requests, total errors)
//   - Gauge:     can go up and down (active connections, cache size)
//   - Histogram: samples observations and counts them in buckets
//                (request latency: how many took <10ms, <100ms, <1s, etc.)
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ─────────────────────────────────────────────────────────────────────────────
// Metric definitions
// ─────────────────────────────────────────────────────────────────────────────

// All metrics are registered in a custom Registry so we don't pollute the
// default global registry (good practice for libraries and testability).
var (
	registry = prometheus.NewRegistry()

	// RequestsTotal counts every HTTP request handled by GoEdge.
	// Labels (method, status, route, cache) let you slice the counter:
	//   goedge_requests_total{method="GET", status="200", route="api-route", cache="HIT"} 42
	RequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "goedge_requests_total",
			Help: "Total number of HTTP requests processed by GoEdge",
		},
		[]string{"method", "status", "route", "cache_status"},
	)

	// RequestDuration measures how long each request takes (in seconds).
	// A Histogram divides observations into buckets:
	//   ≤5ms, ≤10ms, ≤25ms, ≤50ms, ≤100ms, ≤250ms, ≤500ms, ≤1s, ≤2.5s, ≤5s
	// This lets you answer "what % of requests complete under 100ms?"
	RequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "goedge_request_duration_seconds",
			Help:    "Request latency in seconds",
			Buckets: prometheus.DefBuckets, // 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10
		},
		[]string{"method", "route"},
	)

	// CacheHitsTotal counts requests served from cache (no origin contact).
	CacheHitsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "goedge_cache_hits_total",
		Help: "Total cache hits (responses served from cache)",
	})

	// CacheMissesTotal counts requests that had to go to the origin.
	CacheMissesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "goedge_cache_misses_total",
		Help: "Total cache misses (responses fetched from origin)",
	})

	// BlockedRequestsTotal counts requests rejected by WAF or rate limiter.
	BlockedRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "goedge_blocked_requests_total",
			Help: "Total requests blocked, labeled by reason (waf|rate_limit)",
		},
		[]string{"reason"}, // "waf" or "rate_limit"
	)

	// ActiveOrigins tracks how many origin servers are currently healthy.
	// This is a Gauge because it goes up (recovery) and down (failure).
	ActiveOrigins = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "goedge_active_origins",
			Help: "Number of healthy origins currently in rotation per route",
		},
		[]string{"route"},
	)
)

// init registers all metrics with our custom registry.
// init() is called automatically when the package is first imported.
func init() {
	registry.MustRegister(
		RequestsTotal,
		RequestDuration,
		CacheHitsTotal,
		CacheMissesTotal,
		BlockedRequestsTotal,
		ActiveOrigins,
		// Include Go runtime metrics (memory, GC, goroutines)
		prometheus.NewGoCollector(),
		prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}),
	)
}

// Handler returns the HTTP handler that serves the /metrics endpoint.
// Prometheus server will GET this endpoint to scrape your metrics.
func Handler() http.Handler {
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// ─────────────────────────────────────────────────────────────────────────────
// Response Writer Wrapper
// ─────────────────────────────────────────────────────────────────────────────

// ResponseWriter wraps http.ResponseWriter to capture the status code.
// Problem: http.ResponseWriter doesn't expose the status code after you've
// written it. We wrap it to intercept the WriteHeader call and save the code.
type ResponseWriter struct {
	http.ResponseWriter            // embed the original (all methods are promoted)
	StatusCode          int        // captured status code
	BytesWritten        int        // captured response size
	Written             bool       // whether WriteHeader was called
}

// NewResponseWriter creates a wrapped ResponseWriter with a default 200 status.
func NewResponseWriter(w http.ResponseWriter) *ResponseWriter {
	return &ResponseWriter{ResponseWriter: w, StatusCode: http.StatusOK}
}

// WriteHeader intercepts the status code before passing it along.
func (rw *ResponseWriter) WriteHeader(code int) {
	rw.StatusCode = code
	rw.Written = true
	rw.ResponseWriter.WriteHeader(code)
}

// Write counts bytes written.
func (rw *ResponseWriter) Write(b []byte) (int, error) {
	n, err := rw.ResponseWriter.Write(b)
	rw.BytesWritten += n
	return n, err
}

// ─────────────────────────────────────────────────────────────────────────────
// Middleware
// ─────────────────────────────────────────────────────────────────────────────

// Middleware wraps an http.Handler and records Prometheus metrics for every request.
//
// HOW MIDDLEWARE WORKS IN GO:
// Go HTTP middleware is just a function that takes a handler and returns a handler.
// It wraps the inner handler, runs code before/after, then calls next.ServeHTTP().
//
//	[client] → [Middleware A] → [Middleware B] → [Handler] → [Middleware B] → [Middleware A] → [client]
func Middleware(routeName string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wrap the ResponseWriter so we can capture the status code later
		wrapped := NewResponseWriter(w)

		// Record the start time BEFORE calling the inner handler
		start := time.Now()

		// Call the actual handler (proxy, WAF, etc.)
		// After this returns, the response has been sent.
		next.ServeHTTP(wrapped, r)

		// Record how long the request took
		duration := time.Since(start).Seconds()

		// Get the cache status from a response header we set in the cache layer
		cacheStatus := wrapped.Header().Get("X-Cache")
		if cacheStatus == "" {
			cacheStatus = "BYPASS" // not cacheable or cache disabled
		}

		// Increment the request counter with labels
		RequestsTotal.WithLabelValues(
			r.Method,
			strconv.Itoa(wrapped.StatusCode),
			routeName,
			cacheStatus,
		).Inc()

		// Record the latency histogram observation
		RequestDuration.WithLabelValues(r.Method, routeName).Observe(duration)
	})
}
