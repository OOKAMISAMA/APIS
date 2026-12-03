package hub

import (
	"strings"
	"sync"
	"time"
)

type nonceCacheKey struct {
	nodeID string
	nonce  string
}

// nonceReplayCache provides a concurrency-safe, bounded-memory Nonce anti-replay
// window for signed LongPoll HTTP requests. Its mutex is independent of Hub.mu
// and Hub.statusPersistMu so lock ordering is never nested.
type nonceReplayCache struct {
	mu         sync.Mutex
	entries    map[nonceCacheKey]time.Time
	window     time.Duration
	maxEntries int
}

func newNonceReplayCache(window time.Duration, maxEntries int) *nonceReplayCache {
	if window <= 0 {
		window = 10 * time.Minute
	}
	if maxEntries <= 0 {
		maxEntries = 100000
	}
	return &nonceReplayCache{
		entries:    make(map[nonceCacheKey]time.Time),
		window:     window,
		maxEntries: maxEntries,
	}
}

// CheckAndRecord checks whether (nodeID, nonce) has already been observed
// within the replay window. It MUST only be called after HMAC signature
// verification succeeds so unauthenticated traffic cannot fill the cache.
// Returns true if the nonce is fresh and recorded; false if replayed or if
// the cache has reached its hard capacity even after sweeping expired entries.
func (c *nonceReplayCache) CheckAndRecord(nodeID, nonce string, now time.Time) bool {
	key := nonceCacheKey{
		nodeID: nodeID,
		nonce:  strings.ToLower(nonce),
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if exp, exists := c.entries[key]; exists {
		if now.Before(exp) {
			return false
		}
		delete(c.entries, key)
	}

	if len(c.entries) >= c.maxEntries {
		c.sweepLocked(now)
		if len(c.entries) >= c.maxEntries {
			// Fail closed rather than evicting unexpired nonces or growing unbounded.
			return false
		}
	}

	c.entries[key] = now.Add(c.window)
	return true
}

// Sweep removes all expired nonce entries from the cache.
func (c *nonceReplayCache) Sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(now)
}

func (c *nonceReplayCache) sweepLocked(now time.Time) {
	for k, exp := range c.entries {
		if !now.Before(exp) {
			delete(c.entries, k)
		}
	}
}
