// Package cache defines the caching interface and provides implementations.
//
// WHY AN INTERFACE?
// By defining a Cache interface, the rest of GoEdge doesn't care whether
// responses are stored in memory or Redis. You can swap the backend by
// changing one line in config.yaml. This is the "Dependency Inversion" principle.
//
// CACHE KEY DESIGN:
// A cache key uniquely identifies a cacheable request. We use:
//   "METHOD:scheme://host/path?query"
// Example: "GET:http://localhost:8080/api/users?page=1"
//
// Note: We deliberately exclude most headers from the key to maximize
// cache reuse. The Vary header (from origins) can expand this if needed.
package cache

import (
	"net/http"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// Cache interface
// ─────────────────────────────────────────────────────────────────────────────

// Cache is the interface every backend must implement.
// Any type that implements Get, Set, and Delete satisfies this interface.
type Cache interface {
	// Get retrieves a cached entry. Returns nil, false if not found or expired.
	Get(key string) (*Entry, bool)

	// Set stores an entry with the given TTL.
	// After ttl elapses the entry must not be returned by Get.
	Set(key string, entry *Entry, ttl time.Duration)

	// Delete removes a specific entry (used for cache invalidation).
	Delete(key string)

	// Len returns the number of entries currently stored.
	Len() int
}

// ─────────────────────────────────────────────────────────────────────────────
// Cache Entry
// ─────────────────────────────────────────────────────────────────────────────

// Entry holds a complete cached HTTP response.
// We store everything needed to replay the response to the client:
// status code, headers, and body.
type Entry struct {
	StatusCode int         // e.g. 200, 404
	Headers    http.Header // response headers from origin
	Body       []byte      // full response body
	StoredAt   time.Time   // when this entry was cached (for age calculation)
	TTL        time.Duration
}

// Age returns how long ago this entry was cached.
func (e *Entry) Age() time.Duration {
	return time.Since(e.StoredAt)
}

// IsExpired returns true if the entry's TTL has elapsed.
func (e *Entry) IsExpired() bool {
	return time.Since(e.StoredAt) > e.TTL
}

// ─────────────────────────────────────────────────────────────────────────────
// Cache Key
// ─────────────────────────────────────────────────────────────────────────────

// Key generates a cache key from an HTTP request.
// Only GET and HEAD requests are cached (POST/PUT/DELETE mutate state).
func Key(r *http.Request) (string, bool) {
	// Only cache safe, idempotent methods
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", false
	}
	// Build key: METHOD:full-URL
	key := r.Method + ":" + r.URL.String()
	return key, true
}

// ─────────────────────────────────────────────────────────────────────────────
// TTL extraction from HTTP headers
// ─────────────────────────────────────────────────────────────────────────────

// TTLFromResponse parses the origin's Cache-Control header to determine
// how long we should cache the response. Falls back to defaultTTL.
//
// Cache-Control directives we handle:
//   - "no-store":           don't cache at all → returns 0, false
//   - "no-cache":           must revalidate   → returns 0, false
//   - "max-age=N":          cache for N seconds
//   - "s-maxage=N":         shared cache max-age (takes priority over max-age)
//   - "private":            only browser can cache, not shared proxies → 0, false
func TTLFromResponse(resp *http.Response, defaultTTL time.Duration) (time.Duration, bool) {
	cc := resp.Header.Get("Cache-Control")
	if cc == "" {
		// No Cache-Control header — use our default
		return defaultTTL, true
	}

	// Parse directives
	directives := parseDirectives(cc)

	// Directives that prevent caching entirely
	if _, noCacheStore := directives["no-store"]; noCacheStore {
		return 0, false
	}
	if _, noCache := directives["no-cache"]; noCache {
		return 0, false
	}
	if _, private := directives["private"]; private {
		return 0, false
	}

	// s-maxage takes priority for shared caches (like us)
	if val, ok := directives["s-maxage"]; ok {
		if d, err := time.ParseDuration(val + "s"); err == nil {
			return d, true
		}
	}

	// max-age fallback
	if val, ok := directives["max-age"]; ok {
		if d, err := time.ParseDuration(val + "s"); err == nil {
			return d, true
		}
	}

	return defaultTTL, true
}

// parseDirectives parses "max-age=60, no-cache, public" into a map.
func parseDirectives(cc string) map[string]string {
	result := make(map[string]string)
	// Split by comma
	for _, part := range splitComma(cc) {
		part = trimSpace(part)
		if idx := indexOf(part, '='); idx >= 0 {
			result[part[:idx]] = part[idx+1:]
		} else {
			result[part] = ""
		}
	}
	return result
}

// splitComma splits "a, b, c" into ["a", " b", " c"] (stdlib-free).
func splitComma(s string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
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

func indexOf(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
