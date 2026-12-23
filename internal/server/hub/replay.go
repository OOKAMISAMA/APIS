package hub

import (
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

const (
	defaultMaxReplayEntries        = 500000
	defaultMaxReplayEntriesPerNode = 20000
	replayMinSweepInterval         = 5 * time.Second
)

// nonceReplayCache provides a concurrency-safe, bounded-memory Nonce anti-replay
// window for signed LongPoll HTTP requests with per-node fair-share isolation
// and a global capacity cap. Its mutex is independent of Hub.mu and
// Hub.statusPersistMu so lock ordering is never nested.
type nonceReplayCache struct {
	mu           sync.Mutex
	byNode       map[string]map[string]time.Time
	totalEntries int
	window       time.Duration
	maxEntries   int
	maxPerNode   int
	lastSweep    time.Time
}

func newNonceReplayCache(window time.Duration, maxEntries int) *nonceReplayCache {
	return newNonceReplayCacheWithPerNode(window, maxEntries, 0)
}

func newNonceReplayCacheWithPerNode(window time.Duration, maxEntries, maxPerNode int) *nonceReplayCache {
	if window <= 0 {
		window = time.Duration(protocol.AuthReplayWindowSec) * time.Second
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxReplayEntries
	}
	if maxPerNode <= 0 {
		maxPerNode = defaultMaxReplayEntriesPerNode
		// Scale per-node budget proportionally if a caller configures a larger
		// replay window so sustained 20+ req/s LongPoll streaming never self-401s.
		if scaled := int(window.Seconds()) * 32; scaled > maxPerNode {
			maxPerNode = scaled
		}
	}
	if maxPerNode > maxEntries {
		maxPerNode = maxEntries
	}
	return &nonceReplayCache{
		byNode:     make(map[string]map[string]time.Time),
		window:     window,
		maxEntries: maxEntries,
		maxPerNode: maxPerNode,
	}
}

// CheckAndRecord checks whether (nodeID, nonce) has already been observed
// within the replay window. It MUST only be called after HMAC signature
// verification (and basic envelope validation for report payloads) succeeds so
// unauthenticated or malformed traffic cannot fill the cache.
// Returns true if the nonce is fresh and recorded; false if replayed or if
// the node's fair-share quota or global hard capacity is reached.
func (c *nonceReplayCache) CheckAndRecord(nodeID, nonce string, now time.Time) bool {
	normNonce := strings.ToLower(nonce)

	c.mu.Lock()
	defer c.mu.Unlock()

	nodeMap := c.byNode[nodeID]
	if nodeMap != nil {
		if exp, exists := nodeMap[normNonce]; exists {
			if now.Before(exp) {
				return false
			}
			delete(nodeMap, normNonce)
			c.totalEntries--
		}
		if len(nodeMap) >= c.maxPerNode {
			c.sweepNodeLocked(nodeID, now)
			nodeMap = c.byNode[nodeID]
			if len(nodeMap) >= c.maxPerNode {
				// Fail closed for this node only; other nodes keep their own fair share.
				return false
			}
		}
	}

	if c.totalEntries >= c.maxEntries/2 && (c.lastSweep.IsZero() || now.Sub(c.lastSweep) >= replayMinSweepInterval) {
		c.sweepLocked(now)
		c.lastSweep = now
		nodeMap = c.byNode[nodeID]
	}

	if c.totalEntries >= c.maxEntries {
		c.sweepLocked(now)
		c.lastSweep = now
		if c.totalEntries >= c.maxEntries {
			// Fail closed rather than evicting unexpired nonces or growing unbounded.
			return false
		}
		nodeMap = c.byNode[nodeID]
	}

	if nodeMap == nil {
		nodeMap = make(map[string]time.Time)
		c.byNode[nodeID] = nodeMap
	}
	nodeMap[normNonce] = now.Add(c.window)
	c.totalEntries++
	return true
}

// Sweep removes all expired nonce entries from the cache.
func (c *nonceReplayCache) Sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(now)
}

func (c *nonceReplayCache) sweepNodeLocked(nodeID string, now time.Time) {
	nodeMap := c.byNode[nodeID]
	if nodeMap == nil {
		return
	}
	for nonce, exp := range nodeMap {
		if !now.Before(exp) {
			delete(nodeMap, nonce)
			c.totalEntries--
		}
	}
	if len(nodeMap) == 0 {
		delete(c.byNode, nodeID)
	}
}

func (c *nonceReplayCache) sweepLocked(now time.Time) {
	for nodeID := range c.byNode {
		c.sweepNodeLocked(nodeID, now)
	}
}
