package ai

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
)

const (
	// Sticky Affinity Breaker parameters (docs/designs/design-session-cache-affinity.md Section 6.3).
	AffinityRetryDelaySameEpoch = 500 * time.Millisecond
	AffinityRetryDelayRotated   = 1000 * time.Millisecond
	AffinityCooldownWindow      = 5 * time.Minute
	AffinityMaxRotationsWindow  = 3
	AffinityMaxRotationsPerTurn = 1
	AffinityMaxKeyRunes         = 64

	EpochBumpReasonUpstream5xx  = "upstream_5xx"
	EpochBumpReasonManualRotate = "manual_rotate"
	EpochBumpReasonRollupReset  = "rollup_reset"
)

type affinityBreakerKey struct {
	sessionID  string
	providerID string
}

type affinityBreakerEntry struct {
	consecutive5xx int
	rotations      []time.Time
}

// AffinityBreaker tracks per-(session_id, provider_id) upstream 5xx sticky fault streaks
// and enforces a 5-minute sliding cooldown window (max 3 auto-rotations) to prevent
// epoch rotation storms during global upstream outages.
type AffinityBreaker struct {
	nowFn func() time.Time

	mu      sync.Mutex
	entries map[affinityBreakerKey]*affinityBreakerEntry
}

// NewAffinityBreaker constructs an AffinityBreaker with an injectable clock.
func NewAffinityBreaker(nowFn func() time.Time) *AffinityBreaker {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &AffinityBreaker{
		nowFn:   nowFn,
		entries: make(map[affinityBreakerKey]*affinityBreakerEntry),
	}
}

// ResetSession clears in-memory fault streaks and rotation cooldown history for sessionID
// (called on manual rotation or provider switch).
func (b *AffinityBreaker) ResetSession(sessionID string) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	for k := range b.entries {
		if k.sessionID == sessionID {
			delete(b.entries, k)
		}
	}
	b.mu.Unlock()
}

// RecordSuccess clears consecutive 5xx failure counts for (sessionID, providerID).
func (b *AffinityBreaker) RecordSuccess(sessionID, providerID string) {
	if b == nil || sessionID == "" {
		return
	}
	key := affinityBreakerKey{sessionID: sessionID, providerID: providerID}
	b.mu.Lock()
	if entry, ok := b.entries[key]; ok {
		entry.consecutive5xx = 0
	}
	b.mu.Unlock()
}

// RecordStickyFailure increments the consecutive 5xx streak for (sessionID, providerID).
func (b *AffinityBreaker) RecordStickyFailure(sessionID, providerID string) int {
	if b == nil || sessionID == "" {
		return 0
	}
	key := affinityBreakerKey{sessionID: sessionID, providerID: providerID}
	b.mu.Lock()
	defer b.mu.Unlock()
	entry := b.entries[key]
	if entry == nil {
		entry = &affinityBreakerEntry{}
		b.entries[key] = entry
	}
	entry.consecutive5xx++
	return entry.consecutive5xx
}

// CanRotate reports whether an automatic affinity epoch rotation is allowed under both
// the per-turn budget (max 1) and the 5-minute sliding window (max 3).
func (b *AffinityBreaker) CanRotate(sessionID, providerID string, turnRotations int) bool {
	if b == nil || sessionID == "" {
		return false
	}
	if turnRotations >= AffinityMaxRotationsPerTurn {
		return false
	}
	now := b.nowFn().UTC()
	cutoff := now.Add(-AffinityCooldownWindow)
	key := affinityBreakerKey{sessionID: sessionID, providerID: providerID}

	b.mu.Lock()
	defer b.mu.Unlock()
	entry := b.entries[key]
	if entry == nil {
		return true
	}
	entry.rotations = pruneOldTimestamps(entry.rotations, cutoff)
	return len(entry.rotations) < AffinityMaxRotationsWindow
}

// RecordRotation records an automatic rotation timestamp and resets consecutive5xx.
func (b *AffinityBreaker) RecordRotation(sessionID, providerID string) {
	if b == nil || sessionID == "" {
		return
	}
	now := b.nowFn().UTC()
	cutoff := now.Add(-AffinityCooldownWindow)
	key := affinityBreakerKey{sessionID: sessionID, providerID: providerID}

	b.mu.Lock()
	defer b.mu.Unlock()
	entry := b.entries[key]
	if entry == nil {
		entry = &affinityBreakerEntry{}
		b.entries[key] = entry
	}
	entry.rotations = append(pruneOldTimestamps(entry.rotations, cutoff), now)
	entry.consecutive5xx = 0
}

func pruneOldTimestamps(ts []time.Time, cutoff time.Time) []time.Time {
	if len(ts) == 0 {
		return ts
	}
	kept := ts[:0]
	for _, t := range ts {
		if !t.Before(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

// IsStickyUpstreamFault classifies whether err represents a retryable sticky upstream
// server/connection fault (HTTP 500/502/503/504/520-529/408 or pre-stream network disconnect).
// Auth (401/403), invalid request (400/404/422), context length (413), rate limit (429),
// SSRF policy errors, and user cancellation strictly return false.
func IsStickyUpstreamFault(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrAborted) {
		return false
	}
	if errors.Is(err, wire.ErrAuth) ||
		errors.Is(err, wire.ErrInvalidRequest) ||
		errors.Is(err, wire.ErrContextLength) ||
		errors.Is(err, wire.ErrRateLimit) {
		return false
	}
	if isNetguardPolicyBlock(err) {
		return false
	}

	var apiErr *wire.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.StatusCode
		return code == http.StatusRequestTimeout || (code >= 500 && code <= 599)
	}

	if errors.Is(err, wire.ErrUpstream) {
		return true
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "unexpected eof") {
		return true
	}
	return false
}

func isNetguardPolicyBlock(err error) bool {
	return errors.Is(err, netguard.ErrBlockedIP) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrBlockedScheme) ||
		errors.Is(err, netguard.ErrUserinfoNotAllowed) ||
		errors.Is(err, netguard.ErrPrivateNetworkNotAllowed) ||
		errors.Is(err, netguard.ErrHTTPSRequired) ||
		errors.Is(err, netguard.ErrBlockedProxy)
}

// jitteredSleep sleeps for base +/- 20% jitter while respecting context cancellation.
func jitteredSleep(ctx context.Context, base time.Duration) error {
	if base <= 0 {
		return ctx.Err()
	}
	// +/- 20% jitter: multiplier in [0.8, 1.2)
	mult := 0.8 + rand.Float64()*0.4
	d := time.Duration(float64(base) * mult)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
