// Package proxy is the heart of GoEdge.
// It routes incoming requests through the WAF, rate limiter, cache, and
// finally forwards them to an origin server using Go's ReverseProxy.
//
// REQUEST FLOW (every request passes through this pipeline):
//
//  [client]
//     ↓
//  [Rate Limiter middleware]   → 429 if over limit
//     ↓
//  [WAF middleware]            → 403 if attack pattern matched
//     ↓
//  [Route Matcher]             → finds the matching route from config
//     ↓
//  [Cache Lookup]              → if HIT, return cached response immediately
//     ↓
//  [Load Balancer]             → picks a healthy origin
//     ↓
//  [httputil.ReverseProxy]     → forwards request to origin, gets response
//     ↓
//  [Cache Store]               → stores response if cacheable
//     ↓
//  [Metrics Middleware]        → records latency, status, cache status
//     ↓
//  [client receives response]
//
// ─── httputil.ReverseProxy ────────────────────────────────────────────────────
// Go's standard library ReverseProxy does the heavy lifting:
//   - Copies request headers (with hop-by-hop headers removed)
//   - Makes the request to the origin
//   - Copies the response back to the client
//   - Handles streaming responses, chunked transfer encoding, etc.
//
// We configure it with two callbacks:
//   - Director: modifies the request before forwarding (sets target URL)
//   - ModifyResponse: intercepts the response (for caching, metric labels)
// ─────────────────────────────────────────────────────────────────────────────
package proxy

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	"goedge/internal/cache"
	"goedge/internal/config"
	"goedge/internal/loadbalancer"
	"goedge/internal/metrics"
	"goedge/internal/ratelimit"
	"goedge/internal/waf"
)

// ─────────────────────────────────────────────────────────────────────────────
// Router
// ─────────────────────────────────────────────────────────────────────────────

// Router is the top-level HTTP handler. It matches requests to routes and
// delegates to route-specific handlers.
type Router struct {
	routes  []*Route
	logger  *slog.Logger
	limiter *ratelimit.Limiter
	wafEng  *waf.Engine
}

// Route holds everything needed to handle one configured route.
type Route struct {
	cfg        config.RouteConfig
	balancer   loadbalancer.Balancer
	cache      cache.Cache
	defaultTTL time.Duration
	logger     *slog.Logger
}

// NewRouter builds a Router from configuration, wiring up all components.
func NewRouter(cfg *config.Config, logger *slog.Logger) (*Router, error) {
	// 1. Build rate limiter (shared across all routes)
	var limiter *ratelimit.Limiter
	if cfg.RateLimit.Enabled {
		limiter = ratelimit.New(
			float64(cfg.RateLimit.RequestsPerSecond),
			float64(cfg.RateLimit.BurstSize),
			cfg.RateLimit.BlockThreshold,
			cfg.RateLimit.BlockDurationDuration(),
		)
	}

	// 2. Build WAF engine (shared across all routes)
	var wafEngine *waf.Engine
	if cfg.WAF.Enabled {
		rawRules := make([]waf.RuleConfig, len(cfg.WAF.Rules))
		for i, r := range cfg.WAF.Rules {
			rawRules[i] = waf.RuleConfig{ID: r.ID, Name: r.Name, Pattern: r.Pattern}
		}
		var err error
		wafEngine, err = waf.NewEngine(rawRules)
		if err != nil {
			return nil, fmt.Errorf("proxy: WAF init failed: %w", err)
		}
	}

	// 3. Build one Route per route config entry
	routes := make([]*Route, 0, len(cfg.Routes))
	for _, rc := range cfg.Routes {
		// Parse origins
		origins := make([]*loadbalancer.Origin, 0, len(rc.Origins))
		for _, oc := range rc.Origins {
			o, err := loadbalancer.NewOrigin(oc.URL)
			if err != nil {
				return nil, fmt.Errorf("proxy: route %q: %w", rc.Name, err)
			}
			origins = append(origins, o)
		}

		// Create balancer
		b, err := loadbalancer.NewBalancer(rc.LoadBalancer, origins)
		if err != nil {
			return nil, fmt.Errorf("proxy: route %q: %w", rc.Name, err)
		}

		// Start health checker
		if cfg.HealthCheck.Enabled {
			hc := loadbalancer.NewHealthChecker(
				b,
				cfg.HealthCheck.Path,
				cfg.HealthCheck.IntervalDuration(),
				cfg.HealthCheck.TimeoutDuration(),
				cfg.HealthCheck.HealthyThreshold,
				cfg.HealthCheck.UnhealthyThreshold,
				logger,
			)
			hc.Start()
		}

		// Create cache — backend chosen from config
		var c cache.Cache
		if cfg.Cache.Enabled {
			switch cfg.Cache.Backend {
			case "redis":
				var err error
				c, err = cache.NewRedisCache(cfg.Cache.RedisAddr, "", 0)
				if err != nil {
					logger.Warn("Redis cache unavailable, falling back to memory", "error", err)
					c = cache.NewMemoryCache(cfg.Cache.MaxEntries)
				}
			default: // "memory" or empty
				c = cache.NewMemoryCache(cfg.Cache.MaxEntries)
			}
		}

		routes = append(routes, &Route{
			cfg:        rc,
			balancer:   b,
			cache:      c,
			defaultTTL: cfg.Cache.DefaultTTLDuration(),
			logger:     logger,
		})
	}

	return &Router{
		routes:  routes,
		logger:  logger,
		limiter: limiter,
		wafEng:  wafEngine,
	}, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// ServeHTTP — implements http.Handler
// ─────────────────────────────────────────────────────────────────────────────

// ServeHTTP is called for every incoming HTTP request.
// Go's net/http server spawns a goroutine for each connection, so this method
// runs concurrently — all shared state must be thread-safe.
func (router *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Step 1: Rate limiting
	if router.limiter != nil {
		ip := extractIP(r)
		if !router.limiter.Allow(ip) {
			metrics.BlockedRequestsTotal.WithLabelValues("rate_limit").Inc()
			w.Header().Set("Retry-After", "1")
			http.Error(w, "429 Too Many Requests", http.StatusTooManyRequests)
			return
		}
	}

	// Step 2: WAF inspection
	if router.wafEng != nil {
		if rule := router.wafEng.Inspect(r); rule != nil {
			metrics.BlockedRequestsTotal.WithLabelValues("waf").Inc()
			router.logger.Warn("WAF block",
				"rule_id", rule.ID,
				"rule_name", rule.Name,
				"method", r.Method,
				"path", r.URL.Path,
				"remote", r.RemoteAddr,
			)
			http.Error(w, "403 Forbidden", http.StatusForbidden)
			return
		}
	}

	// Step 3: Route matching — find the first matching route
	route := router.matchRoute(r)
	if route == nil {
		http.Error(w, "404 No matching route", http.StatusNotFound)
		return
	}

	// Step 4: Wrap in metrics middleware and serve
	handler := metrics.Middleware(route.cfg.Name, http.HandlerFunc(route.serve))
	handler.ServeHTTP(w, r)
}

// matchRoute finds the first route whose match_type/match_value matches the request.
// Routes are checked in config order (first match wins — put specific routes first).
func (router *Router) matchRoute(r *http.Request) *Route {
	for _, route := range router.routes {
		switch route.cfg.MatchType {
		case "path":
			if strings.HasPrefix(r.URL.Path, route.cfg.MatchValue) {
				return route
			}
		case "host":
			if r.Host == route.cfg.MatchValue {
				return route
			}
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Route.serve — proxies one request
// ─────────────────────────────────────────────────────────────────────────────

// serve handles a request for this specific route: cache check → proxy → cache store.
func (route *Route) serve(w http.ResponseWriter, r *http.Request) {
	// Step 1: Check cache
	if route.cache != nil {
		if key, ok := cache.Key(r); ok {
			if entry, hit := route.cache.Get(key); hit {
				// Cache HIT — serve from cache, no origin contact needed!
				metrics.CacheHitsTotal.Inc()
				serveFromCache(w, entry)
				return
			}
		}
	}

	// Cache MISS — must go to origin
	metrics.CacheMissesTotal.Inc()

	// Step 2: Pick an origin via load balancer
	origin, err := route.balancer.Next()
	if err != nil {
		route.logger.Error("no healthy origins", "route", route.cfg.Name, "error", err)
		http.Error(w, "502 Bad Gateway: no healthy origins", http.StatusBadGateway)
		return
	}

	// Track active connections for least-connections strategy
	origin.IncrementConnections()
	defer origin.DecrementConnections()

	// Step 3: Build and run the reverse proxy for this request
	// We intercept the response via a buffered writer so we can cache it.
	buf := &responseBuffer{header: make(http.Header)}
	rp := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			// Rewrite the request URL to point at the selected origin.
			// The Director is called just before the request is forwarded.
			req.URL.Scheme = origin.URL.Scheme // "http" or "https"
			req.URL.Host = origin.URL.Host     // "localhost:9001"

			// Strip the route prefix if configured
			if route.cfg.StripPrefix {
				req.URL.Path = strings.TrimPrefix(req.URL.Path, route.cfg.MatchValue)
				if req.URL.Path == "" {
					req.URL.Path = "/"
				}
			}

			// Set standard proxy headers so the origin knows about the real client
			req.Header.Set("X-Forwarded-For", r.RemoteAddr)
			req.Header.Set("X-Forwarded-Host", r.Host)
			req.Header.Set("X-Real-IP", extractIP(r))

			// Remove the Host header so the origin uses its own hostname
			req.Host = origin.URL.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			// ModifyResponse is called after we get the response from origin,
			// before we forward it to the client.
			// We save the response into our buffer for caching.
			return buf.captureResponse(resp)
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			route.logger.Error("proxy error",
				"origin", origin.URL.String(),
				"error", err,
			)
			http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		},
	}

	rp.ServeHTTP(w, r)

	// Step 4: Store response in cache if cacheable
	if route.cache != nil && buf.statusCode > 0 {
		if key, ok := cache.Key(r); ok {
			ttl, cacheable := cache.TTLFromResponse(
				&http.Response{Header: buf.header, StatusCode: buf.statusCode},
				route.defaultTTL,
			)
			if cacheable && ttl > 0 && buf.statusCode < 400 {
				route.cache.Set(key, &cache.Entry{
					StatusCode: buf.statusCode,
					Headers:    buf.header,
					Body:       buf.body,
				}, ttl)
			}
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Response buffering for caching
// ─────────────────────────────────────────────────────────────────────────────

// responseBuffer captures the origin's response so we can cache it.
// We write to both the real ResponseWriter AND our buffer simultaneously.
type responseBuffer struct {
	statusCode int
	header     http.Header
	body       []byte
}

// captureResponse reads the response body and saves status + headers + body.
// It must put the body back into resp.Body so ReverseProxy can forward it.
func (rb *responseBuffer) captureResponse(resp *http.Response) error {
	rb.statusCode = resp.StatusCode

	// Copy headers
	for k, vv := range resp.Header {
		rb.header[k] = vv
	}

	// Read body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	resp.Body.Close()

	rb.body = body

	// Put body back so ReverseProxy can forward it to the client
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Serve from cache
// ─────────────────────────────────────────────────────────────────────────────

// serveFromCache writes a cached entry directly to the client.
func serveFromCache(w http.ResponseWriter, entry *cache.Entry) {
	// Copy original response headers
	for k, vv := range entry.Headers {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	// Add cache indicator headers
	w.Header().Set("X-Cache", "HIT")
	w.Header().Set("Age", fmt.Sprintf("%.0f", entry.Age().Seconds()))
	w.WriteHeader(entry.StatusCode)
	w.Write(entry.Body)
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

func extractIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	ip := r.RemoteAddr
	if i := strings.LastIndexByte(ip, ':'); i >= 0 {
		return ip[:i]
	}
	return ip
}
