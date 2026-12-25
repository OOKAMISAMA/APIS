package triage

import (
	"fmt"
	"strings"
	"sync"
)

// SlotKey identifies the local concurrency quota buckets charged for a triage run.
type SlotKey struct {
	SessionID      string
	ServiceTokenID string
}

// LimiterSnapshot reports an atomic point-in-time view of active triage slots.
type LimiterSnapshot struct {
	Global     int
	Cron       int
	PerSession map[string]int
	PerToken   map[string]int
}

// ConcurrencyLimiter enforces non-blocking atomic concurrency quotas across
// parent sessions (default 3), service tokens (default 2), scheduled cron runs
// (default 1, reserving at least 1 global slot for interactive/DSH triage), and
// the entire server (default 4). Every acquired slot returns an idempotent release func.
type ConcurrencyLimiter struct {
	mu                      sync.Mutex
	maxPerSession           int
	maxPerToken             int
	maxGlobal               int
	maxCron                 int
	cronReserveGlobalMargin int

	global     int
	cron       int
	perSession map[string]int
	perToken   map[string]int
}

// NewConcurrencyLimiter constructs a ConcurrencyLimiter with the supplied
// limits; any non-positive bound falls back to Phase 2B defaults (3 / 2 / 4).
func NewConcurrencyLimiter(maxPerSession, maxPerToken, maxGlobal int) *ConcurrencyLimiter {
	if maxPerSession <= 0 {
		maxPerSession = MaxConcurrentPerSession
	}
	if maxPerToken <= 0 {
		maxPerToken = MaxConcurrentPerToken
	}
	if maxGlobal <= 0 {
		maxGlobal = MaxConcurrentGlobal
	}
	return &ConcurrencyLimiter{
		maxPerSession:           maxPerSession,
		maxPerToken:             maxPerToken,
		maxGlobal:               maxGlobal,
		maxCron:                 DefaultMaxCronRuns,
		cronReserveGlobalMargin: CronReserveGlobalMargin,
		perSession:              make(map[string]int),
		perToken:                make(map[string]int),
	}
}

// TryAcquire atomically verifies and reserves both the global slot and any
// applicable local quota (parent session and/or service token) inside a single
// short critical section. When any quota is exhausted, it immediately fails
// with ErrConcurrencyLimitExceeded without blocking.
//
// The returned release function is strictly idempotent and safe to invoke
// multiple times (e.g. from defer + explicit cleanup).
func (l *ConcurrencyLimiter) TryAcquire(key SlotKey) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	sessionID := strings.TrimSpace(key.SessionID)
	tokenID := strings.TrimSpace(key.ServiceTokenID)

	l.mu.Lock()
	if l.global >= l.maxGlobal {
		cur := l.global
		maxG := l.maxGlobal
		l.mu.Unlock()
		return nil, fmt.Errorf("global concurrency %d/%d reached: %w", cur, maxG, ErrConcurrencyLimitExceeded)
	}
	if sessionID != "" && l.perSession[sessionID] >= l.maxPerSession {
		cur := l.perSession[sessionID]
		maxS := l.maxPerSession
		l.mu.Unlock()
		return nil, fmt.Errorf("session %q concurrency %d/%d reached: %w", sessionID, cur, maxS, ErrConcurrencyLimitExceeded)
	}
	if tokenID != "" && l.perToken[tokenID] >= l.maxPerToken {
		cur := l.perToken[tokenID]
		maxT := l.maxPerToken
		l.mu.Unlock()
		return nil, fmt.Errorf("service token %q concurrency %d/%d reached: %w", tokenID, cur, maxT, ErrConcurrencyLimitExceeded)
	}

	l.global++
	if sessionID != "" {
		l.perSession[sessionID]++
	}
	if tokenID != "" {
		l.perToken[tokenID]++
	}
	l.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			if l.global > 0 {
				l.global--
			}
			if sessionID != "" {
				if cur := l.perSession[sessionID]; cur <= 1 {
					delete(l.perSession, sessionID)
				} else {
					l.perSession[sessionID] = cur - 1
				}
			}
			if tokenID != "" {
				if cur := l.perToken[tokenID]; cur <= 1 {
					delete(l.perToken, tokenID)
				} else {
					l.perToken[tokenID] = cur - 1
				}
			}
			l.mu.Unlock()
		})
	}
	return release, nil
}

// TryAcquireCron atomically reserves a low-priority slot for a scheduled cron
// triage run. It succeeds ONLY when globalUsed < (maxGlobal - cronReserveGlobalMargin)
// (default < 3 out of 4) AND cronUsed < maxCron (default < 1), guaranteeing that
// scheduled background inspections never starve interactive Workbench or DSH runs.
// When busy, it returns ErrCronConcurrencyDeferred immediately without blocking.
// The returned release function is strictly idempotent.
func (l *ConcurrencyLimiter) TryAcquireCron() (func(), error) {
	if l == nil {
		return func() {}, nil
	}

	l.mu.Lock()
	allowedGlobal := l.maxGlobal - l.cronReserveGlobalMargin
	if allowedGlobal <= 0 || l.global >= allowedGlobal || l.cron >= l.maxCron {
		curGlobal := l.global
		maxG := l.maxGlobal
		curCron := l.cron
		maxC := l.maxCron
		l.mu.Unlock()
		return nil, fmt.Errorf(
			"cron slot deferred (global=%d/%d allowed<%d cron=%d/%d): %w",
			curGlobal, maxG, allowedGlobal, curCron, maxC, ErrCronConcurrencyDeferred,
		)
	}
	l.global++
	l.cron++
	l.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			if l.global > 0 {
				l.global--
			}
			if l.cron > 0 {
				l.cron--
			}
			l.mu.Unlock()
		})
	}
	return release, nil
}

// Snapshot returns a copy of current active slot counts for observability and testing.
func (l *ConcurrencyLimiter) Snapshot() LimiterSnapshot {
	if l == nil {
		return LimiterSnapshot{
			PerSession: map[string]int{},
			PerToken:   map[string]int{},
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	sessCopy := make(map[string]int, len(l.perSession))
	for k, v := range l.perSession {
		sessCopy[k] = v
	}
	tokCopy := make(map[string]int, len(l.perToken))
	for k, v := range l.perToken {
		tokCopy[k] = v
	}
	return LimiterSnapshot{
		Global:     l.global,
		Cron:       l.cron,
		PerSession: sessCopy,
		PerToken:   tokCopy,
	}
}
