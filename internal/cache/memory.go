// Package cache — in-memory implementation.
//
// This file implements the Cache interface using a plain Go map protected by
// a sync.RWMutex.
//
// WHY NOT sync.Map?
// sync.Map is optimised for cases where keys are written once and read many
// times (good for caches), but it makes expiration harder to implement cleanly.
// A RWMutex + regular map gives us full control and is easy to understand.
//
// HOW sync.RWMutex WORKS:
// - Multiple goroutines can hold a Read lock simultaneously (concurrent reads OK)
// - Only one goroutine can hold the Write lock (exclusive write access)
// - A writer blocks until all readers release, and vice-versa
// This is important because GoEdge handles many requests concurrently (one
// goroutine per request), so we must protect shared data structures.
package cache

import (
	"sync"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// MemoryCache
// ─────────────────────────────────────────────────────────────────────────────

// MemoryCache is a thread-safe, TTL-aware in-memory cache.
type MemoryCache struct {
	mu         sync.RWMutex      // protects the entries map
	entries    map[string]*Entry // key → cached entry
	maxEntries int               // cap to avoid unbounded memory growth
}

// NewMemoryCache creates a MemoryCache and starts the background eviction goroutine.
//
// GOROUTINE & EVICTION:
// Instead of checking expiration on every Get call (and doing a full scan),
// we run a periodic cleanup in the background. Every 30 seconds it removes
// all expired entries. This is called "lazy expiration + periodic sweep".
func NewMemoryCache(maxEntries int) *MemoryCache {
	mc := &MemoryCache{
		entries:    make(map[string]*Entry, maxEntries),
		maxEntries: maxEntries,
	}
	// Start background eviction goroutine.
	// The go keyword launches a goroutine — a lightweight concurrent function.
	go mc.evictionLoop()
	return mc
}

// Get retrieves an entry by key. Returns nil, false if not found or expired.
// Uses a read lock (RLock) because reading doesn't modify the map.
func (mc *MemoryCache) Get(key string) (*Entry, bool) {
	mc.mu.RLock()         // acquire shared read lock
	defer mc.mu.RUnlock() // release it when this function returns

	entry, ok := mc.entries[key]
	if !ok {
		return nil, false // cache miss
	}
	if entry.IsExpired() {
		return nil, false // entry exists but TTL has elapsed → treat as miss
	}
	return entry, true // cache hit!
}

// Set stores an entry with a TTL. Uses a write lock (Lock) for exclusive access.
// If the cache is full, we evict one random entry (simple eviction policy).
func (mc *MemoryCache) Set(key string, entry *Entry, ttl time.Duration) {
	mc.mu.Lock()         // acquire exclusive write lock
	defer mc.mu.Unlock() // release when done

	// Simple capacity enforcement: if full, evict a random entry.
	// Production caches use LRU (Least Recently Used) here, but a random
	// eviction is simpler and often good enough for a CDN edge cache where
	// TTL-based expiry handles most of the work.
	if len(mc.entries) >= mc.maxEntries {
		for k := range mc.entries {
			delete(mc.entries, k)
			break // delete just one and move on
		}
	}

	entry.StoredAt = time.Now()
	entry.TTL = ttl
	mc.entries[key] = entry
}

// Delete removes a single entry (cache invalidation).
func (mc *MemoryCache) Delete(key string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	delete(mc.entries, key)
}

// Len returns the number of stored entries. Uses a read lock.
func (mc *MemoryCache) Len() int {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return len(mc.entries)
}

// ─────────────────────────────────────────────────────────────────────────────
// Background eviction
// ─────────────────────────────────────────────────────────────────────────────

// evictionLoop runs forever in the background, sweeping expired entries every 30s.
//
// time.NewTicker creates a channel that sends a value at each interval.
// The for range loop blocks on the channel until the next tick fires.
// This is a clean, idiomatic Go pattern for background periodic tasks.
func (mc *MemoryCache) evictionLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop() // clean up the ticker when this function exits

	for range ticker.C { // block until next tick
		mc.sweep()
	}
}

// sweep deletes all expired entries in one pass.
func (mc *MemoryCache) sweep() {
	mc.mu.Lock()
	defer mc.mu.Unlock()

	for key, entry := range mc.entries {
		if entry.IsExpired() {
			delete(mc.entries, key)
		}
	}
}
