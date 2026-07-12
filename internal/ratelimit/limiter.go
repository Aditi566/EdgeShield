// Package ratelimit implements a per-IP token-bucket rate limiter.
//
// ─── TOKEN BUCKET ALGORITHM (visualised) ─────────────────────────────────────
//
//  Bucket capacity = burst_size (e.g. 20 tokens)
//  Refill rate     = requests_per_second (e.g. 10 tokens/sec)
//
//  Timeline for one IP:
//
//  t=0s  bucket=20  → request arrives, costs 1 token → bucket=19  ✅ ALLOW
//  t=0s  bucket=19  → 10 more requests arrive quickly → bucket=9   ✅ ALLOW
//  t=0s  bucket=9   → 9 more requests arrive         → bucket=0   ✅ ALLOW
//  t=0s  bucket=0   → request arrives, no tokens     → bucket=0   ❌ DENY (429)
//  t=1s  bucket=10  → 1 second passed, 10 tokens refilled
//  t=1s  bucket=10  → request arrives                → bucket=9   ✅ ALLOW
//
// The key property: short bursts (up to burst_size) are allowed, but the
// long-term average rate is capped at requests_per_second.
//
// ─── WHY TOKEN BUCKET OVER SLIDING WINDOW? ───────────────────────────────────
//
// Sliding window: counts requests in a rolling N-second window. Very precise
// but uses more memory (must store timestamps for each request).
//
// Token bucket: O(1) memory per IP (just tokens + last_refill_time), allows
// natural bursting, and is extremely fast. Used by NGINX, AWS API Gateway.
//
// ─────────────────────────────────────────────────────────────────────────────
package ratelimit

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// Bucket — per-IP state
// ─────────────────────────────────────────────────────────────────────────────

// bucket holds the token-bucket state for a single IP address.
type bucket struct {
	tokens         float64   // current token count (float64 for fractional refill)
	lastRefill     time.Time // when we last added tokens
	overLimitCount int       // consecutive over-limit hits (for block detection)
}

// ─────────────────────────────────────────────────────────────────────────────
// Limiter
// ─────────────────────────────────────────────────────────────────────────────

// Limiter manages rate limiting for all IPs.
type Limiter struct {
	ratePerSec     float64       // tokens added per second
	burst          float64       // max token capacity
	blockThreshold int           // how many over-limit hits triggers a block
	blockDuration  time.Duration // how long to block an abusive IP

	mu      sync.Mutex            // protects buckets and blocked maps
	buckets map[string]*bucket    // IP → bucket state
	blocked map[string]time.Time  // IP → when the block expires
}

// New creates a Limiter with the given parameters.
func New(ratePerSec, burstSize float64, blockThreshold int, blockDuration time.Duration) *Limiter {
	l := &Limiter{
		ratePerSec:     ratePerSec,
		burst:          burstSize,
		blockThreshold: blockThreshold,
		blockDuration:  blockDuration,
		buckets:        make(map[string]*bucket),
		blocked:        make(map[string]time.Time),
	}
	// Start background cleanup to remove stale IP state (prevents memory leaks)
	go l.cleanupLoop()
	return l
}

// ─────────────────────────────────────────────────────────────────────────────
// Allow — the core decision
// ─────────────────────────────────────────────────────────────────────────────

// Allow checks if a request from the given IP should be allowed.
// Returns true if allowed, false if rate-limited or blocked.
func (l *Limiter) Allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	// 1. Check if IP is temporarily blocked
	if unblockAt, isBlocked := l.blocked[ip]; isBlocked {
		if time.Now().Before(unblockAt) {
			return false // still blocked
		}
		// Block has expired — remove it
		delete(l.blocked, ip)
	}

	// 2. Get or create the bucket for this IP
	b, exists := l.buckets[ip]
	if !exists {
		// First request from this IP — start with a full bucket
		b = &bucket{
			tokens:     l.burst,
			lastRefill: time.Now(),
		}
		l.buckets[ip] = b
	}

	// 3. Refill tokens based on elapsed time
	// Formula: tokens_to_add = elapsed_seconds × rate_per_second
	// This is the "leaky bucket" refill formula.
	elapsed := time.Since(b.lastRefill).Seconds()
	b.tokens += elapsed * l.ratePerSec
	if b.tokens > l.burst {
		b.tokens = l.burst // clamp to max capacity
	}
	b.lastRefill = time.Now()

	// 4. Try to consume one token
	if b.tokens < 1 {
		// Not enough tokens — rate limit this request
		b.overLimitCount++

		// 5. Check if this IP should be temporarily blocked
		if b.overLimitCount >= l.blockThreshold {
			l.blocked[ip] = time.Now().Add(l.blockDuration)
			b.overLimitCount = 0
		}
		return false
	}

	b.tokens -= 1 // consume one token
	b.overLimitCount = 0 // successful request resets the abuse counter
	return true
}

// ─────────────────────────────────────────────────────────────────────────────
// Middleware
// ─────────────────────────────────────────────────────────────────────────────

// Middleware returns an http.Handler that rate-limits requests by client IP.
func (l *Limiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Extract the real client IP.
		// net.SplitHostPort splits "1.2.3.4:12345" into "1.2.3.4" and "12345".
		// We also check X-Forwarded-For for clients behind another proxy.
		ip := realIP(r)

		if !l.Allow(ip) {
			// 429 Too Many Requests is the standard status for rate limiting.
			// Retry-After tells the client how long to wait.
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-RateLimit-Reason", "rate-limit")
			http.Error(w, "429 Too Many Requests", http.StatusTooManyRequests)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// realIP extracts the client IP from the request, checking X-Forwarded-For first.
func realIP(r *http.Request) string {
	// Check standard proxy header
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// X-Forwarded-For can be a comma-separated list: "client, proxy1, proxy2"
		// The leftmost IP is the original client.
		if ip := firstIP(xff); ip != "" {
			return ip
		}
	}
	// Fall back to RemoteAddr (includes port, so we split it)
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// firstIP extracts the first IP from a comma-separated X-Forwarded-For value.
func firstIP(xff string) string {
	for i := 0; i < len(xff); i++ {
		if xff[i] == ',' {
			return trimSpace(xff[:i])
		}
	}
	return trimSpace(xff)
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// ─────────────────────────────────────────────────────────────────────────────
// Cleanup goroutine — prevents memory leak
// ─────────────────────────────────────────────────────────────────────────────

// cleanupLoop runs every 5 minutes and removes state for IPs that haven't
// made requests recently. Without this, every IP that ever connected would
// stay in memory forever.
func (l *Limiter) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for range ticker.C {
		l.cleanup()
	}
}

func (l *Limiter) cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()

	// Remove expired blocks
	for ip, unblockAt := range l.blocked {
		if now.After(unblockAt) {
			delete(l.blocked, ip)
		}
	}

	// Remove stale buckets (IPs that haven't sent a request in >5 minutes)
	for ip, b := range l.buckets {
		if now.Sub(b.lastRefill) > 5*time.Minute {
			delete(l.buckets, ip)
		}
	}
}
