package ai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestStickyAffinityBreaker(t *testing.T) {
	ctx := context.Background()

	newEnv := func(t *testing.T, clock *time.Time) (*store.SQLiteStore, *Orchestrator, string, *[]Event, *[]time.Duration) {
		t.Helper()
		st := openPrefixTestStore(t)
		sessID, disp := seedPrefixSession(t, st)
		var (
			evMu   sync.Mutex
			events []Event
			sleeps []time.Duration
		)
		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:      st,
			Dispatcher: disp,
			Guard:      guard.NewDefault(),
			Now:        func() time.Time { return *clock },
			SleepFn: func(_ context.Context, d time.Duration) error {
				evMu.Lock()
				sleeps = append(sleeps, d)
				evMu.Unlock()
				return nil
			},
			EventSink: func(ev Event) {
				evMu.Lock()
				events = append(events, ev)
				evMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		t.Cleanup(func() { _ = orch.Close() })
		return st, orch, sessID, &events, &sleeps
	}

	countAffinityEvents := func(events []Event) int {
		n := 0
		for _, ev := range events {
			if ev.Type == EventSessionAffinityChanged {
				n++
			}
		}
		return n
	}

	// 1. First 5xx fails, same-epoch retry succeeds -> epoch MUST remain 0 (preserve warm cache).
	t.Run("first_5xx_same_epoch_retry_succeeds", func(t *testing.T) {
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		st, orch, sessID, events, sleeps := newEnv(t, &now)

		var keys []string
		client := &funcUnifiedClient{
			supportsAffinity: true,
			streamFn: func(_ context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				keys = append(keys, req.AffinityKey)
				if len(keys) == 1 {
					return nil, wire.NewAPIError(http.StatusBadGateway, "upstream_error", "", "502 bad gateway")
				}
				return &wire.ChatResponse{
					Model:      "gpt-5.4",
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "recovered on same epoch"}},
					StopReason: wire.StopReasonStop,
					Usage:      &wire.TokenUsage{InputTokens: 100, CacheReadTokens: 900, OutputTokens: 20, TotalTokens: 1020},
				}, nil
			},
		}

		res, err := orch.RunTurn(ctx, sessID, "hello", RunOptions{UnifiedLLMClient: client})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.FinalContent != "recovered on same epoch" {
			t.Fatalf("unexpected FinalContent: %q", res.FinalContent)
		}
		if len(keys) != 2 || keys[0] != sessID+"-e0" || keys[1] != sessID+"-e0" {
			t.Fatalf("expected 2 attempts on e0, got keys=%v", keys)
		}
		if len(*sleeps) != 1 || (*sleeps)[0] != AffinityRetryDelaySameEpoch {
			t.Fatalf("expected 1 sleep of %v, got %v", AffinityRetryDelaySameEpoch, *sleeps)
		}
		sess, _ := st.Sessions().GetByID(ctx, sessID)
		if sess.AffinityEpoch != 0 {
			t.Fatalf("AffinityEpoch = %d, want 0", sess.AffinityEpoch)
		}
		if countAffinityEvents(*events) != 0 {
			t.Fatalf("expected 0 session_affinity_changed events on same-epoch recovery")
		}
	})

	// 2. Two consecutive 5xx/529s trigger auto-rotation (e0 -> e1) and 3rd attempt succeeds.
	t.Run("two_consecutive_5xx_rotates_epoch_and_succeeds", func(t *testing.T) {
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		st, orch, sessID, events, sleeps := newEnv(t, &now)

		var keys []string
		client := &funcUnifiedClient{
			supportsAffinity: true,
			streamFn: func(_ context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				keys = append(keys, req.AffinityKey)
				if len(keys) <= 2 {
					return nil, wire.NewAPIError(529, "overloaded_error", "", "overloaded")
				}
				return &wire.ChatResponse{
					Model:      "gpt-5.4",
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "recovered on e1"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		res, err := orch.RunTurn(ctx, sessID, "hello", RunOptions{UnifiedLLMClient: client})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.FinalContent != "recovered on e1" {
			t.Fatalf("unexpected FinalContent: %q", res.FinalContent)
		}
		if len(keys) != 3 || keys[0] != sessID+"-e0" || keys[1] != sessID+"-e0" || keys[2] != sessID+"-e1" {
			t.Fatalf("expected [e0, e0, e1], got %v", keys)
		}
		if len(*sleeps) != 2 || (*sleeps)[0] != AffinityRetryDelaySameEpoch || (*sleeps)[1] != AffinityRetryDelayRotated {
			t.Fatalf("unexpected retry sleeps: %v", *sleeps)
		}
		sess, _ := st.Sessions().GetByID(ctx, sessID)
		if sess.AffinityEpoch != 1 {
			t.Fatalf("AffinityEpoch = %d, want 1", sess.AffinityEpoch)
		}
		stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
		if stats.LastEpochBumpReason != EpochBumpReasonUpstream5xx || stats.LastEpochBumpedAt == nil {
			t.Fatalf("unexpected bump stats: %+v", stats)
		}
		if countAffinityEvents(*events) != 1 {
			t.Fatalf("expected 1 session_affinity_changed event, got %d", countAffinityEvents(*events))
		}
	})

	// 3. emittedStreamData == true MUST forbid silent retry and epoch rotation.
	t.Run("no_silent_retry_after_emitted_stream_data", func(t *testing.T) {
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		st, orch, sessID, events, sleeps := newEnv(t, &now)

		calls := 0
		client := &funcUnifiedClient{
			supportsAffinity: true,
			streamFn: func(_ context.Context, _ wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				calls++
				if onEvent != nil {
					onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: "partial output..."})
				}
				return nil, wire.NewAPIError(http.StatusBadGateway, "upstream_error", "", "mid-stream reset")
			},
		}

		_, err := orch.RunTurn(ctx, sessID, "hello", RunOptions{UnifiedLLMClient: client})
		if err == nil {
			t.Fatalf("expected error after mid-stream failure")
		}
		if calls != 1 {
			t.Fatalf("expected exactly 1 call (no silent retry after stream output), got %d", calls)
		}
		if len(*sleeps) != 0 {
			t.Fatalf("expected 0 retry sleeps after partial stream emission, got %v", *sleeps)
		}
		sess, _ := st.Sessions().GetByID(ctx, sessID)
		if sess.AffinityEpoch != 0 || countAffinityEvents(*events) != 0 {
			t.Fatalf("must not rotate epoch after partial stream data: epoch=%d events=%d", sess.AffinityEpoch, countAffinityEvents(*events))
		}
	})

	// 4. 5-minute sliding window cooldown guard (max 3 auto-rotations) prevents rotation storm.
	t.Run("cooldown_guard_caps_3_rotations_per_5_minutes", func(t *testing.T) {
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		st, orch, sessID, _, _ := newEnv(t, &now)

		alwaysFail503 := &funcUnifiedClient{
			supportsAffinity: true,
			streamFn: func(_ context.Context, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return nil, wire.NewAPIError(http.StatusServiceUnavailable, "unavailable", "", "503")
			},
		}

		// 3 turns within 5 minutes -> each auto-rotates once (epochs 1, 2, 3).
		for i := 1; i <= 3; i++ {
			now = now.Add(30 * time.Second)
			_, err := orch.RunTurn(ctx, sessID, fmt.Sprintf("try %d", i), RunOptions{UnifiedLLMClient: alwaysFail503})
			if err == nil {
				t.Fatalf("turn %d expected failure", i)
			}
			sess, _ := st.Sessions().GetByID(ctx, sessID)
			if sess.AffinityEpoch != i {
				t.Fatalf("after turn %d: AffinityEpoch = %d, want %d", i, sess.AffinityEpoch, i)
			}
		}

		// 4th turn within 5 minutes -> suppressed by COOLDOWN_GUARD, epoch MUST stay 3!
		now = now.Add(30 * time.Second)
		if _, err := orch.RunTurn(ctx, sessID, "try 4 inside cooldown", RunOptions{UnifiedLLMClient: alwaysFail503}); err == nil {
			t.Fatalf("turn 4 expected failure")
		}
		sess, _ := st.Sessions().GetByID(ctx, sessID)
		if sess.AffinityEpoch != 3 {
			t.Fatalf("COOLDOWN_GUARD breached: AffinityEpoch = %d, want 3", sess.AffinityEpoch)
		}

		// Advance clock past 5-minute window -> rotation allowed again (epoch becomes 4).
		now = now.Add(6 * time.Minute)
		if _, err := orch.RunTurn(ctx, sessID, "try 5 after cooldown", RunOptions{UnifiedLLMClient: alwaysFail503}); err == nil {
			t.Fatalf("turn 5 expected failure")
		}
		sess, _ = st.Sessions().GetByID(ctx, sessID)
		if sess.AffinityEpoch != 4 {
			t.Fatalf("expected rotation to resume after 5m cooldown: AffinityEpoch = %d, want 4", sess.AffinityEpoch)
		}
	})

	// 5. SupportsAffinityRouting() == false MUST NEVER bump affinity_epoch or emit rotation SSE.
	t.Run("direct_provider_without_affinity_never_bumps_epoch", func(t *testing.T) {
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		st, orch, sessID, events, sleeps := newEnv(t, &now)

		calls := 0
		directClient := &funcUnifiedClient{
			supportsAffinity: false,
			streamFn: func(_ context.Context, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				calls++
				if calls <= 2 {
					return nil, wire.NewAPIError(529, "overloaded_error", "", "direct claude overloaded")
				}
				return &wire.ChatResponse{
					Model:      "claude-sonnet-4-6",
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "direct ok"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		res, err := orch.RunTurn(ctx, sessID, "hello direct claude", RunOptions{UnifiedLLMClient: directClient})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.FinalContent != "direct ok" || calls != 3 {
			t.Fatalf("expected 3 backoff attempts ending in success, got calls=%d content=%q", calls, res.FinalContent)
		}
		if len(*sleeps) != 2 {
			t.Fatalf("expected 2 backoff sleeps, got %v", *sleeps)
		}
		sess, _ := st.Sessions().GetByID(ctx, sessID)
		if sess.AffinityEpoch != 0 {
			t.Fatalf("direct provider MUST NEVER bump AffinityEpoch: got %d", sess.AffinityEpoch)
		}
		if countAffinityEvents(*events) != 0 {
			t.Fatalf("direct provider MUST NEVER emit session_affinity_changed: got %d", countAffinityEvents(*events))
		}
	})

	// 6. Non-affinity errors (401/400/413/429) must fail immediately with 0 retries and 0 rotations.
	t.Run("non_affinity_errors_do_not_retry_or_rotate", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"auth_401", wire.NewAPIError(http.StatusUnauthorized, "auth_error", "", "bad key")},
			{"invalid_400", wire.NewAPIError(http.StatusBadRequest, "invalid_request", "", "bad param")},
			{"context_413", wire.NewAPIError(http.StatusRequestEntityTooLarge, "request_too_large", "", "too large")},
			{"ratelimit_429", wire.NewAPIError(http.StatusTooManyRequests, "rate_limit_error", "", "slow down")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
				st, orch, sessID, events, sleeps := newEnv(t, &now)
				calls := 0
				client := &funcUnifiedClient{
					supportsAffinity: true,
					streamFn: func(_ context.Context, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
						calls++
						return nil, tc.err
					},
				}
				_, err := orch.RunTurn(ctx, sessID, "hello", RunOptions{UnifiedLLMClient: client})
				if err == nil || !errors.Is(err, tc.err) {
					t.Fatalf("expected %v, got %v", tc.err, err)
				}
				if calls != 1 || len(*sleeps) != 0 {
					t.Fatalf("%s must not retry: calls=%d sleeps=%v", tc.name, calls, *sleeps)
				}
				sess, _ := st.Sessions().GetByID(ctx, sessID)
				if sess.AffinityEpoch != 0 || countAffinityEvents(*events) != 0 {
					t.Fatalf("%s must not rotate epoch", tc.name)
				}
			})
		}
	})
}
