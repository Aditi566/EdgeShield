// Package loadbalancer provides load-balancing strategies and origin health checking.
//
// DESIGN: Strategy Pattern
// We define a Balancer interface. Each strategy (round-robin, least-connections)
// implements it. The proxy picks a strategy from config and calls Next().
// Adding a new strategy (weighted random, IP-hash) only requires a new file
// implementing the same interface — no changes to existing code.
package loadbalancer

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// Origin — represents one backend server
// ─────────────────────────────────────────────────────────────────────────────

// Origin represents a single backend server.
type Origin struct {
	URL               *url.URL   // parsed URL (scheme + host + path)
	ActiveConnections int64      // current in-flight requests (used by least-conn)
	Healthy           bool       // is this origin passing health checks?
	ConsecSuccesses   int        // consecutive successful health checks
	ConsecFailures    int        // consecutive failed health checks
	mu                sync.Mutex // protects Healthy and consec counters
}

// NewOrigin parses the raw URL string and returns an Origin.
func NewOrigin(rawURL string) (*Origin, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid origin URL %q: %w", rawURL, err)
	}
	return &Origin{URL: u, Healthy: true}, nil
}

// IncrementConnections atomically increments the active connection count.
// atomic operations are lock-free — faster than a mutex for simple counters.
func (o *Origin) IncrementConnections() {
	atomic.AddInt64(&o.ActiveConnections, 1)
}

// DecrementConnections atomically decrements the active connection count.
func (o *Origin) DecrementConnections() {
	atomic.AddInt64(&o.ActiveConnections, -1)
}

// Connections returns the current connection count.
func (o *Origin) Connections() int64 {
	return atomic.LoadInt64(&o.ActiveConnections)
}

// ─────────────────────────────────────────────────────────────────────────────
// Balancer interface
// ─────────────────────────────────────────────────────────────────────────────

// Balancer is the interface all load-balancing strategies implement.
type Balancer interface {
	// Next returns the next origin to use. Returns an error if no healthy
	// origins are available.
	Next() (*Origin, error)

	// Origins returns all registered origins (healthy and unhealthy).
	Origins() []*Origin
}

// ─────────────────────────────────────────────────────────────────────────────
// Round-Robin
// ─────────────────────────────────────────────────────────────────────────────

// RoundRobin distributes requests evenly across healthy origins in order.
//
// HOW IT WORKS:
// We keep a counter (index) and increment it for every request.
// index % len(healthy_origins) gives us the position to use.
// We use atomic.AddUint64 so the increment is thread-safe without a mutex.
type RoundRobin struct {
	origins []*Origin
	index   uint64    // atomic counter — safe for concurrent increment
	mu      sync.RWMutex // protects origins slice
}

// NewRoundRobin creates a RoundRobin balancer with the given origins.
func NewRoundRobin(origins []*Origin) *RoundRobin {
	return &RoundRobin{origins: origins}
}

// Next returns the next healthy origin in round-robin order.
func (rr *RoundRobin) Next() (*Origin, error) {
	rr.mu.RLock()
	defer rr.mu.RUnlock()

	// Collect only healthy origins
	healthy := healthyOrigins(rr.origins)
	if len(healthy) == 0 {
		return nil, fmt.Errorf("no healthy origins available")
	}

	// Atomically increment and wrap around the healthy list
	idx := atomic.AddUint64(&rr.index, 1)
	return healthy[idx%uint64(len(healthy))], nil
}

func (rr *RoundRobin) Origins() []*Origin {
	rr.mu.RLock()
	defer rr.mu.RUnlock()
	return rr.origins
}

// ─────────────────────────────────────────────────────────────────────────────
// Least Connections
// ─────────────────────────────────────────────────────────────────────────────

// LeastConn always picks the healthy origin with the fewest active requests.
//
// WHEN THIS IS BETTER THAN ROUND-ROBIN:
// If one origin is slow (long-running requests), it accumulates connections.
// Least-conn automatically routes new requests away from it.
// Round-robin would keep sending requests to it regardless.
type LeastConn struct {
	origins []*Origin
	mu      sync.RWMutex
}

func NewLeastConn(origins []*Origin) *LeastConn {
	return &LeastConn{origins: origins}
}

// Next returns the healthy origin with the fewest active connections.
func (lc *LeastConn) Next() (*Origin, error) {
	lc.mu.RLock()
	defer lc.mu.RUnlock()

	healthy := healthyOrigins(lc.origins)
	if len(healthy) == 0 {
		return nil, fmt.Errorf("no healthy origins available")
	}

	// Linear scan to find the minimum — O(n) but n is typically tiny (2-10 origins).
	best := healthy[0]
	for _, o := range healthy[1:] {
		if o.Connections() < best.Connections() {
			best = o
		}
	}
	return best, nil
}

func (lc *LeastConn) Origins() []*Origin {
	lc.mu.RLock()
	defer lc.mu.RUnlock()
	return lc.origins
}

// ─────────────────────────────────────────────────────────────────────────────
// Health Checker
// ─────────────────────────────────────────────────────────────────────────────

// HealthChecker periodically pings each origin's health endpoint.
// It marks origins healthy or unhealthy based on consecutive results.
//
// WHY CONSECUTIVE THRESHOLDS?
// A single failure shouldn't immediately remove an origin (transient network blip).
// A single success after recovery shouldn't immediately add it back (flapping).
// Using thresholds prevents oscillation: 2 consecutive failures → unhealthy;
// 2 consecutive successes → healthy.
type HealthChecker struct {
	balancer           Balancer
	path               string
	interval           time.Duration
	timeout            time.Duration
	healthyThreshold   int
	unhealthyThreshold int
	client             *http.Client
	logger             *slog.Logger
}

// NewHealthChecker creates a HealthChecker. Call Start() to begin checking.
func NewHealthChecker(b Balancer, path string, interval, timeout time.Duration,
	healthyThreshold, unhealthyThreshold int, logger *slog.Logger) *HealthChecker {
	return &HealthChecker{
		balancer:           b,
		path:               path,
		interval:           interval,
		timeout:            timeout,
		healthyThreshold:   healthyThreshold,
		unhealthyThreshold: unhealthyThreshold,
		client:             &http.Client{Timeout: timeout},
		logger:             logger,
	}
}

// Start launches the health check goroutine. It runs until the program exits.
func (hc *HealthChecker) Start() {
	go hc.loop()
}

func (hc *HealthChecker) loop() {
	ticker := time.NewTicker(hc.interval)
	defer ticker.Stop()

	for range ticker.C {
		for _, origin := range hc.balancer.Origins() {
			go hc.check(origin) // check each origin concurrently
		}
	}
}

// check pings one origin's health endpoint and updates its health status.
func (hc *HealthChecker) check(o *Origin) {
	healthURL := o.URL.String() + hc.path

	resp, err := hc.client.Get(healthURL)
	if err == nil && resp.StatusCode < 500 {
		resp.Body.Close()
		// Success
		o.mu.Lock()
		o.ConsecSuccesses++
		o.ConsecFailures = 0
		if !o.Healthy && o.ConsecSuccesses >= hc.healthyThreshold {
			o.Healthy = true
			hc.logger.Info("origin recovered", "url", o.URL.String())
		}
		o.mu.Unlock()
	} else {
		// Failure
		o.mu.Lock()
		o.ConsecFailures++
		o.ConsecSuccesses = 0
		if o.Healthy && o.ConsecFailures >= hc.unhealthyThreshold {
			o.Healthy = false
			hc.logger.Warn("origin unhealthy", "url", o.URL.String())
		}
		o.mu.Unlock()
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// healthyOrigins filters the slice to only include healthy origins.
func healthyOrigins(origins []*Origin) []*Origin {
	healthy := make([]*Origin, 0, len(origins))
	for _, o := range origins {
		o.mu.Lock()
		isHealthy := o.Healthy
		o.mu.Unlock()
		if isHealthy {
			healthy = append(healthy, o)
		}
	}
	return healthy
}

// NewBalancer creates the appropriate Balancer based on the strategy string.
func NewBalancer(strategy string, origins []*Origin) (Balancer, error) {
	switch strategy {
	case "round-robin", "":
		return NewRoundRobin(origins), nil
	case "least-connections":
		return NewLeastConn(origins), nil
	default:
		return nil, fmt.Errorf("unknown load balancer strategy: %q", strategy)
	}
}
