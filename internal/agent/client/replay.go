package client

import (
	"strings"
	"sync"
	"time"
)

const (
	defaultExecReplayMaxEntries = 4096
	execReplayLazySweepInterval = 256
)

type execReplayKey struct {
	taskID string
	nonce  string
}

// execReplayCache provides a concurrency-safe, bounded-memory (task_id, nonce)
// anti-replay cache for signed EXEC_REQ and EXEC_CANCEL envelopes.
//
// All timestamps are supplied by the caller via Client.cfg.Now() (never time.Now())
// so tests remain 100% deterministic. Its mutex is independent of Client.mu so
// lock ordering is never nested.
type execReplayCache struct {
	mu            sync.Mutex
	entries       map[execReplayKey]time.Time
	window        time.Duration
	maxEntries    int
	opsSinceSweep int
}

func newExecReplayCache(window time.Duration, maxEntries int) *execReplayCache {
	if window <= 0 {
		window = 240 * time.Second
	}
	if maxEntries <= 0 {
		maxEntries = defaultExecReplayMaxEntries
	}
	return &execReplayCache{
		entries:    make(map[execReplayKey]time.Time),
		window:     window,
		maxEntries: maxEntries,
	}
}

// CheckAndRecord checks whether (taskID, nonce) has already been seen within
// the anti-replay retention window at caller-supplied timestamp now.
//
// It MUST ONLY be called after Ed25519 signature verification and IssuedAt
// window validation succeed so unauthenticated traffic cannot pollute or fill
// the cache. Returns true if fresh and recorded; false if replayed or if the
// cache remains full after sweeping expired entries (fail-closed).
func (c *execReplayCache) CheckAndRecord(taskID, nonce string, now time.Time) bool {
	key := execReplayKey{
		taskID: taskID,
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

	c.opsSinceSweep++
	if c.opsSinceSweep >= execReplayLazySweepInterval {
		c.sweepLocked(now)
		c.opsSinceSweep = 0
	}

	if len(c.entries) >= c.maxEntries {
		c.sweepLocked(now)
		c.opsSinceSweep = 0
		if len(c.entries) >= c.maxEntries {
			// Fail closed rather than evicting unexpired entries or growing unbounded.
			return false
		}
	}

	c.entries[key] = now.Add(c.window)
	return true
}

// Len returns the current number of cached entries (for observability and tests).
func (c *execReplayCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *execReplayCache) sweepLocked(now time.Time) {
	for k, exp := range c.entries {
		if !now.Before(exp) {
			delete(c.entries, k)
		}
	}
}
