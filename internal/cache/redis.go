// Package cache — Redis-backed implementation.
//
// WHY REDIS AS A CACHE BACKEND?
// The in-memory cache (memory.go) is local to one GoEdge process.
// If you run two GoEdge instances behind a hardware load balancer, each has
// its own cache — request 1 caches on instance A, request 2 (to instance B)
// misses and hits the origin again. Wasteful.
//
// Redis is a shared, external store. Both GoEdge instances point to the same
// Redis server → shared cache state → much higher hit ratio at scale.
//
// TRADEOFF:
//   Memory cache: 0 network latency, lost on restart, single-process only
//   Redis cache:  ~1ms network RTT, survives restarts, shared across instances
//
// For a single-instance deploy (like this portfolio project), memory is faster.
// For production multi-instance, Redis is essential.
package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisCache implements the Cache interface using Redis as the backing store.
//
// HOW WE SERIALIZE:
// Redis stores bytes. We encode the Entry struct as JSON before storing,
// and decode it on retrieval. For a production cache you'd use a more compact
// binary format (like protobuf or msgpack), but JSON is readable and debuggable.
type RedisCache struct {
	client *redis.Client
	prefix string // key prefix to namespace GoEdge keys in a shared Redis
}

// redisEntry is the JSON-serializable form of an Entry.
// We can't directly JSON-encode http.Header (it's a map[string][]string — fine
// for JSON, actually) or []byte (needs base64). We handle it carefully below.
type redisEntry struct {
	StatusCode int                 `json:"status_code"`
	Headers    map[string][]string `json:"headers"`
	Body       []byte              `json:"body"` // base64-encoded automatically by encoding/json
	StoredAt   time.Time           `json:"stored_at"`
	TTL        time.Duration       `json:"ttl"`
}

// NewRedisCache creates a RedisCache connected to the given Redis address.
// addr format: "localhost:6379"
func NewRedisCache(addr, password string, db int) (*RedisCache, error) {
	client := redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: password, // "" means no password
		DB:       db,       // 0 is the default database
	})

	// Test the connection
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("redis: cannot connect to %q: %w", addr, err)
	}

	return &RedisCache{
		client: client,
		prefix: "goedge:cache:",
	}, nil
}

// key adds the namespace prefix to avoid collisions with other apps using Redis.
func (rc *RedisCache) key(k string) string {
	return rc.prefix + k
}

// Get retrieves an entry from Redis.
// Redis GET returns the raw bytes; we JSON-decode them back into an Entry.
func (rc *RedisCache) Get(key string) (*Entry, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	data, err := rc.client.Get(ctx, rc.key(key)).Bytes()
	if err != nil {
		// redis.Nil means key not found (cache miss) — not a real error
		return nil, false
	}

	var re redisEntry
	if err := json.Unmarshal(data, &re); err != nil {
		return nil, false
	}

	entry := &Entry{
		StatusCode: re.StatusCode,
		Headers:    http.Header(re.Headers),
		Body:       re.Body,
		StoredAt:   re.StoredAt,
		TTL:        re.TTL,
	}

	// Double-check expiry (Redis should handle this, but be safe)
	if entry.IsExpired() {
		return nil, false
	}

	return entry, true
}

// Set stores an entry in Redis with a TTL.
// Redis natively supports key expiry via SETEX / SET EX — we don't need to
// manage expiration ourselves like we do in the in-memory cache.
func (rc *RedisCache) Set(key string, entry *Entry, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	entry.StoredAt = time.Now()
	entry.TTL = ttl

	re := redisEntry{
		StatusCode: entry.StatusCode,
		Headers:    map[string][]string(entry.Headers),
		Body:       entry.Body,
		StoredAt:   entry.StoredAt,
		TTL:        entry.TTL,
	}

	data, err := json.Marshal(re)
	if err != nil {
		return // silently skip — cache is best-effort
	}

	// SET key value EX seconds — Redis atomically sets value and expiry
	rc.client.Set(ctx, rc.key(key), data, ttl)
}

// Delete removes a specific key from Redis.
func (rc *RedisCache) Delete(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	rc.client.Del(ctx, rc.key(key))
}

// Len returns the number of GoEdge cache keys in Redis.
// Uses SCAN with our prefix pattern — KEYS is forbidden in production (blocks Redis).
func (rc *RedisCache) Len() int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	var count int
	iter := rc.client.Scan(ctx, 0, rc.prefix+"*", 0).Iterator()
	for iter.Next(ctx) {
		count++
	}
	return count
}
