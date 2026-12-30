package usage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestAttributionContextRoundTripAndDefaults(t *testing.T) {
	// Missing or nil context falls back to unknown + system.
	if got := AttributionFromContext(nil); got.Purpose != store.UsagePurposeUnknown || got.ActorType != store.UsageActorSystem {
		t.Fatalf("nil ctx attribution = %+v, want unknown/system", got)
	}
	if got := AttributionFromContext(context.Background()); got.Purpose != store.UsagePurposeUnknown || got.ActorType != store.UsageActorSystem {
		t.Fatalf("empty ctx attribution = %+v, want unknown/system", got)
	}

	// Whitespace trimming and valid enum preservation.
	ctx := WithAttribution(context.Background(), Attribution{
		Purpose:     store.UsagePurpose("  triage_external  "),
		SessionID:   "  sess_123 ",
		TriageRunID: " trg_456 ",
		CronJobID:   " crn_789 ",
		ActorType:   store.UsageActorType(" service_token "),
		ActorID:     " st_001 ",
	})
	got := AttributionFromContext(ctx)
	if got.Purpose != store.UsagePurposeTriageExternal ||
		got.SessionID != "sess_123" ||
		got.TriageRunID != "trg_456" ||
		got.CronJobID != "crn_789" ||
		got.ActorType != store.UsageActorServiceToken ||
		got.ActorID != "st_001" {
		t.Fatalf("normalized attribution mismatch: %+v", got)
	}

	// Invalid enums fall back safely to unknown + system.
	invalidCtx := WithAttribution(nil, Attribution{
		Purpose:   store.UsagePurpose("not_a_purpose"),
		ActorType: store.UsageActorType("alien"),
		SessionID: "sess_bad",
	})
	gotInvalid := AttributionFromContext(invalidCtx)
	if gotInvalid.Purpose != store.UsagePurposeUnknown || gotInvalid.ActorType != store.UsageActorSystem || gotInvalid.SessionID != "sess_bad" {
		t.Fatalf("invalid enum fallback mismatch: %+v", gotInvalid)
	}
}

func TestNormalizeUsage_MatrixAndInvariants(t *testing.T) {
	if got := NormalizeUsage(nil); got != (NormalizedUsage{}) {
		t.Fatalf("NormalizeUsage(nil) = %+v, want zero value", got)
	}

	cases := []struct {
		name string
		raw  *wire.TokenUsage
		want NormalizedUsage
	}{
		{
			name: "openai_chat_with_cache_and_reasoning",
			raw: &wire.TokenUsage{
				InputTokens:     2500,
				CacheReadTokens: 7500,
				OutputTokens:    400,
				ReasoningTokens: 150,
				TotalTokens:     999999, // distorted upstream total_tokens MUST be ignored
			},
			want: NormalizedUsage{
				UncachedInput: 2500,
				CacheRead:     7500,
				CacheWrite:    0,
				Output:        400,
				Reasoning:     150,
				TotalInput:    10000,
				TotalTokens:   10400,
				AffinityHit:   true,
			},
		},
		{
			name: "openai_responses_cached_reasoning",
			raw: &wire.TokenUsage{
				InputTokens:     2400,
				CacheReadTokens: 9600,
				OutputTokens:    300,
				ReasoningTokens: 100,
				TotalTokens:     12300,
			},
			want: NormalizedUsage{
				UncachedInput: 2400,
				CacheRead:     9600,
				CacheWrite:    0,
				Output:        300,
				Reasoning:     100,
				TotalInput:    12000,
				TotalTokens:   12300,
				AffinityHit:   true,
			},
		},
		{
			name: "anthropic_messages_cache_read_and_write",
			raw: &wire.TokenUsage{
				InputTokens:      200,
				CacheReadTokens:  8000,
				CacheWriteTokens: 1800,
				OutputTokens:     150,
				TotalTokens:      0, // omitted upstream total
			},
			want: NormalizedUsage{
				UncachedInput: 200,
				CacheRead:     8000,
				CacheWrite:    1800,
				Output:        150,
				Reasoning:     0,
				TotalInput:    10000,
				TotalTokens:   10150,
				AffinityHit:   true,
			},
		},
		{
			name: "gemini_generate_thoughts_subset_of_output",
			raw: &wire.TokenUsage{
				InputTokens:     5000,
				CacheReadTokens: 15000,
				OutputTokens:    200,
				ReasoningTokens: 80,
				TotalTokens:     20200,
			},
			want: NormalizedUsage{
				UncachedInput: 5000,
				CacheRead:     15000,
				CacheWrite:    0,
				Output:        200,
				Reasoning:     80,
				TotalInput:    20000,
				TotalTokens:   20200,
				AffinityHit:   true,
			},
		},
		{
			name: "ollama_chat_no_cache",
			raw: &wire.TokenUsage{
				InputTokens:  4200,
				OutputTokens: 180,
				TotalTokens:  4380,
			},
			want: NormalizedUsage{
				UncachedInput: 4200,
				CacheRead:     0,
				CacheWrite:    0,
				Output:        180,
				Reasoning:     0,
				TotalInput:    4200,
				TotalTokens:   4380,
				AffinityHit:   false,
			},
		},
		{
			name: "negative_fields_clamped_to_zero",
			raw: &wire.TokenUsage{
				InputTokens:      -100,
				CacheReadTokens:  -50,
				CacheWriteTokens: -20,
				OutputTokens:     -10,
				ReasoningTokens:  -5,
				TotalTokens:      -185,
			},
			want: NormalizedUsage{
				UncachedInput: 0,
				CacheRead:     0,
				CacheWrite:    0,
				Output:        0,
				Reasoning:     0,
				TotalInput:    0,
				TotalTokens:   0,
				AffinityHit:   false,
			},
		},
		{
			name: "malformed_gateway_reasoning_exceeds_output_clamped",
			raw: &wire.TokenUsage{
				InputTokens:     1000,
				OutputTokens:    50,
				ReasoningTokens: 120,
				TotalTokens:     1170,
			},
			want: NormalizedUsage{
				UncachedInput: 1000,
				CacheRead:     0,
				CacheWrite:    0,
				Output:        50,
				Reasoning:     50,
				TotalInput:    1000,
				TotalTokens:   1050,
				AffinityHit:   false,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeUsage(tc.raw)
			if got != tc.want {
				t.Fatalf("NormalizeUsage = %+v, want %+v", got, tc.want)
			}
			// Orthogonal invariants
			if got.TotalInput != got.UncachedInput+got.CacheRead+got.CacheWrite {
				t.Fatalf("TotalInput invariant violated: %+v", got)
			}
			if got.Reasoning < 0 || got.Reasoning > got.Output {
				t.Fatalf("Reasoning subset invariant violated: %+v", got)
			}
			if got.TotalTokens != got.TotalInput+got.Output {
				t.Fatalf("TotalTokens invariant violated: %+v", got)
			}
			if got.AffinityHit != (got.CacheRead > 0) {
				t.Fatalf("AffinityHit invariant violated: %+v", got)
			}
		})
	}
}

type captureSink struct {
	mu     sync.Mutex
	events []*store.LLMUsageEvent
}

func (s *captureSink) Enqueue(ev *store.LLMUsageEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *captureSink) snapshot() []*store.LLMUsageEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*store.LLMUsageEvent, len(s.events))
	copy(out, s.events)
	return out
}

type stubLLMClient struct {
	streamFn func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
	testFn   func(ctx context.Context) (*wire.ConnectionTestResult, error)
}

func (s *stubLLMClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	if s.streamFn != nil {
		return s.streamFn(ctx, req, onEvent)
	}
	return &wire.ChatResponse{}, nil
}

func (s *stubLLMClient) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	if s.testFn != nil {
		return s.testFn(ctx)
	}
	return &wire.ConnectionTestResult{OK: true}, nil
}

type capableStubClient struct {
	stubLLMClient
	affinity bool
	vision   bool
}

func (c *capableStubClient) SupportsAffinityRouting() bool { return c.affinity }
func (c *capableStubClient) SupportsVision() bool          { return c.vision }

func TestRecordingClient_StreamChatOutcomesAndCapabilities(t *testing.T) {
	meta := ProviderMeta{
		ProviderID:     "prov_claude",
		ProviderName:   "Anthropic Prod",
		ProviderType:   string(store.ProviderTypeClaude),
		WireAPI:        string(store.WireAPIAnthropicMessages),
		DefaultModelID: "claude-sonnet-4-6",
	}

	t.Run("exact_completed_and_model_priority", func(t *testing.T) {
		sink := &captureSink{}
		inner := &stubLLMClient{
			streamFn: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: "hello"})
				onEvent(wire.StreamEvent{
					Type: wire.StreamEventUsage,
					Usage: &wire.TokenUsage{
						InputTokens:      100,
						CacheReadTokens:  900,
						CacheWriteTokens: 50,
						OutputTokens:     20,
					},
				})
				return &wire.ChatResponse{
					Model:      "claude-sonnet-4-6-20260101",
					StopReason: wire.StopReasonStop,
					Usage: &wire.TokenUsage{
						InputTokens:      100,
						CacheReadTokens:  900,
						CacheWriteTokens: 50,
						OutputTokens:     80,
						TotalTokens:      123456, // ignored
					},
				}, nil
			},
		}

		rc := NewRecordingClient(inner, meta, sink)
		ctx := WithAttribution(context.Background(), Attribution{
			Purpose:   store.UsagePurposeChat,
			SessionID: "sess_1",
			ActorType: store.UsageActorUser,
		})

		var deltas int
		resp, err := rc.StreamChat(ctx, wire.ChatRequest{Model: "req-model"}, func(ev wire.StreamEvent) {
			if ev.Type == wire.StreamEventTextDelta {
				deltas++
			}
		})
		if err != nil || resp == nil {
			t.Fatalf("StreamChat err=%v resp=%v", err, resp)
		}
		if deltas != 1 {
			t.Fatalf("deltas=%d, want 1", deltas)
		}

		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("recorded events=%d, want 1", len(evs))
		}
		ev := evs[0]
		if ev.Purpose != store.UsagePurposeChat || ev.SessionID != "sess_1" || ev.ActorType != store.UsageActorUser {
			t.Fatalf("unexpected attribution: %+v", ev)
		}
		if ev.ProviderID != "prov_claude" || ev.ProviderName != "Anthropic Prod" || ev.ModelID != "claude-sonnet-4-6-20260101" {
			t.Fatalf("unexpected provider/model: %+v", ev)
		}
		if ev.UsageStatus != store.UsageStatusExact || ev.Outcome != store.UsageOutcomeCompleted || ev.StopReason != "stop" {
			t.Fatalf("unexpected status/outcome/stop: %+v", ev)
		}
		if ev.UncachedInputTokens != 100 || ev.CacheReadTokens != 900 || ev.CacheWriteTokens != 50 || ev.OutputTokens != 80 || ev.TotalTokens != 1130 || !ev.AffinityHit {
			t.Fatalf("unexpected token metrics: %+v", ev)
		}
	})

	t.Run("partial_cancelled_after_stream_usage_frame", func(t *testing.T) {
		sink := &captureSink{}
		inner := &stubLLMClient{
			streamFn: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				// Simulate Anthropic message_start emitting initial input usage before user cancels.
				onEvent(wire.StreamEvent{
					Type: wire.StreamEventUsage,
					Usage: &wire.TokenUsage{
						InputTokens:      300,
						CacheReadTokens:  4000,
						CacheWriteTokens: 200,
						OutputTokens:     1,
					},
				})
				return nil, fmt.Errorf("stream aborted: %w", context.Canceled)
			},
		}

		rc := NewRecordingClient(inner, meta, sink)
		ctx := WithAttribution(context.Background(), Attribution{
			Purpose:   store.UsagePurposeChat,
			SessionID: "sess_cancel",
			ActorType: store.UsageActorUser,
		})

		// Pass nil onEvent to also verify nil-callback safety.
		_, err := rc.StreamChat(ctx, wire.ChatRequest{Model: "req-model-fallback"}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		evs := sink.snapshot()
		if len(evs) != 1 {
			t.Fatalf("recorded events=%d, want 1", len(evs))
		}
		ev := evs[0]
		if ev.UsageStatus != store.UsageStatusPartial || ev.Outcome != store.UsageOutcomeCancelled {
			t.Fatalf("got status=%s outcome=%s, want partial/cancelled", ev.UsageStatus, ev.Outcome)
		}
		if ev.ModelID != "req-model-fallback" {
			t.Fatalf("modelID=%q, want req-model-fallback", ev.ModelID)
		}
		if ev.UncachedInputTokens != 300 || ev.CacheReadTokens != 4000 || ev.CacheWriteTokens != 200 || ev.OutputTokens != 1 || ev.TotalTokens != 4501 {
			t.Fatalf("unexpected partial tokens: %+v", ev)
		}
	})

	t.Run("unavailable_when_upstream_omits_usage", func(t *testing.T) {
		sink := &captureSink{}
		inner := &stubLLMClient{
			streamFn: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{StopReason: wire.StopReasonStop}, nil
			},
		}
		rc := NewRecordingClient(inner, meta, sink)
		_, err := rc.StreamChat(context.Background(), wire.ChatRequest{}, nil)
		if err != nil {
			t.Fatalf("StreamChat err=%v", err)
		}

		ev := sink.snapshot()[0]
		if ev.UsageStatus != store.UsageStatusUnavailable || ev.Outcome != store.UsageOutcomeCompleted {
			t.Fatalf("got status=%s outcome=%s, want unavailable/completed", ev.UsageStatus, ev.Outcome)
		}
		if ev.ModelID != meta.DefaultModelID {
			t.Fatalf("modelID=%q, want default %q", ev.ModelID, meta.DefaultModelID)
		}
		if ev.TotalTokens != 0 || ev.AffinityHit {
			t.Fatalf("expected zero tokens and affinity_hit=false, got %+v", ev)
		}
	})

	t.Run("exact_from_stream_usage_when_resp_usage_nil", func(t *testing.T) {
		sink := &captureSink{}
		inner := &stubLLMClient{
			streamFn: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				onEvent(wire.StreamEvent{
					Type:  wire.StreamEventUsage,
					Usage: &wire.TokenUsage{InputTokens: 50, OutputTokens: 10},
				})
				return &wire.ChatResponse{StopReason: wire.StopReasonStop}, nil
			},
		}
		rc := NewRecordingClient(inner, meta, sink)
		if _, err := rc.StreamChat(context.Background(), wire.ChatRequest{}, nil); err != nil {
			t.Fatalf("StreamChat: %v", err)
		}
		ev := sink.snapshot()[0]
		if ev.UsageStatus != store.UsageStatusExact || ev.TotalTokens != 60 {
			t.Fatalf("expected exact/60, got %+v", ev)
		}
	})

	t.Run("test_connection_records_connection_test_and_unavailable", func(t *testing.T) {
		sink := &captureSink{}
		inner := &stubLLMClient{
			testFn: func(ctx context.Context) (*wire.ConnectionTestResult, error) {
				return &wire.ConnectionTestResult{OK: true, Model: "claude-sonnet-live"}, nil
			},
		}
		rc := NewRecordingClient(inner, meta, sink)

		// Default purpose becomes connection_test even without explicit attribution.
		res, err := rc.TestConnection(context.Background())
		if err != nil || !res.OK {
			t.Fatalf("TestConnection err=%v res=%+v", err, res)
		}
		// Failed test connection records outcome=error.
		inner.testFn = func(ctx context.Context) (*wire.ConnectionTestResult, error) {
			return nil, errors.New("upstream 500")
		}
		_, _ = rc.TestConnection(WithAttribution(context.Background(), Attribution{
			Purpose:   store.UsagePurposeConnectionTest,
			ActorType: store.UsageActorUser,
		}))

		evs := sink.snapshot()
		if len(evs) != 2 {
			t.Fatalf("events=%d, want 2", len(evs))
		}
		if evs[0].Purpose != store.UsagePurposeConnectionTest || evs[0].UsageStatus != store.UsageStatusUnavailable || evs[0].Outcome != store.UsageOutcomeCompleted || evs[0].ModelID != "claude-sonnet-live" {
			t.Fatalf("unexpected first connection_test event: %+v", evs[0])
		}
		if evs[1].Purpose != store.UsagePurposeConnectionTest || evs[1].UsageStatus != store.UsageStatusUnavailable || evs[1].Outcome != store.UsageOutcomeError || evs[1].ActorType != store.UsageActorUser || evs[1].ModelID != meta.DefaultModelID {
			t.Fatalf("unexpected second connection_test event: %+v", evs[1])
		}
	})

	t.Run("capability_forwarding_affinity_and_vision", func(t *testing.T) {
		combos := [][2]bool{
			{true, true},
			{true, false},
			{false, true},
			{false, false},
		}
		for _, pair := range combos {
			inner := &capableStubClient{affinity: pair[0], vision: pair[1]}
			var client wire.LLMClient = NewRecordingClient(inner, meta, nil)

			ac, ok := client.(wire.AffinityCapable)
			if !ok {
				t.Fatal("RecordingClient must implement wire.AffinityCapable")
			}
			vc, ok := client.(wire.VisionCapable)
			if !ok {
				t.Fatal("RecordingClient must implement wire.VisionCapable")
			}
			if ac.SupportsAffinityRouting() != pair[0] || vc.SupportsVision() != pair[1] {
				t.Fatalf("capability mismatch: got (%v,%v), want (%v,%v)",
					ac.SupportsAffinityRouting(), vc.SupportsVision(), pair[0], pair[1])
			}
		}

		// Inner without optional interfaces defaults to false.
		bare := NewRecordingClient(&stubLLMClient{}, meta, nil)
		if bare.SupportsAffinityRouting() || bare.SupportsVision() {
			t.Fatalf("bare inner should report false/false, got affinity=%v vision=%v",
				bare.SupportsAffinityRouting(), bare.SupportsVision())
		}
	})
}

func TestAsyncRecorder_HighConcurrencyAndShutdownDrain(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	rec := NewAsyncRecorder(st.TokenUsage(), RecorderConfig{
		QueueCapacity: 2048,
		MaxBatchSize:  32,
		FlushInterval: 20 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
	})

	const (
		goroutines = 16
		perWorker  = 50
		total      = goroutines * perWorker
	)

	var wg sync.WaitGroup
	now := time.Now().UTC()
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				rec.Enqueue(&store.LLMUsageEvent{
					CreatedAt:           now,
					Purpose:             store.UsagePurposeChat,
					SessionID:           fmt.Sprintf("sess_%d", workerID),
					ActorType:           store.UsageActorUser,
					ProviderID:          "prov_1",
					ProviderName:        "OpenAI",
					ProviderType:        string(store.ProviderTypeOpenAI),
					WireAPI:             string(store.WireAPIOpenAIChat),
					ModelID:             "gpt-4o",
					UncachedInputTokens: 100,
					CacheReadTokens:     50,
					OutputTokens:        25,
					TotalTokens:         175,
					UsageStatus:         store.UsageStatusExact,
					Outcome:             store.UsageOutcomeCompleted,
					AffinityHit:         true,
					LatencyMS:           42,
				})
			}
		}(g)
	}
	wg.Wait()

	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rec.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	health := rec.Health()
	if health.DroppedEvents != 0 || health.WriteErrors != 0 {
		t.Fatalf("unexpected health after clean drain: %+v", health)
	}

	page, err := st.TokenUsage().ListEvents(ctx, store.TokenUsageEventFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if page.Total != total {
		t.Fatalf("persisted events = %d, want %d (100%% flush)", page.Total, total)
	}
}

type gatedUsageRepo struct {
	entered     chan struct{}
	enteredOnce sync.Once
	release     chan struct{}
	recordCalls atomic.Int64
	purgeCalls  atomic.Int64
}

func (g *gatedUsageRepo) RecordBatch(ctx context.Context, events []*store.LLMUsageEvent) error {
	g.recordCalls.Add(1)
	g.enteredOnce.Do(func() { close(g.entered) })
	<-g.release
	return nil
}

func (g *gatedUsageRepo) QuerySummary(ctx context.Context, filter store.TokenUsageSummaryFilter) (*store.TokenUsageSummary, error) {
	return &store.TokenUsageSummary{}, nil
}

func (g *gatedUsageRepo) ListEvents(ctx context.Context, filter store.TokenUsageEventFilter) (*store.TokenUsageEventPage, error) {
	return &store.TokenUsageEventPage{}, nil
}

func (g *gatedUsageRepo) GetSessionBreakdown(ctx context.Context, sessionID string) (*store.SessionTokenUsageBreakdown, error) {
	return &store.SessionTokenUsageBreakdown{}, nil
}

func (g *gatedUsageRepo) PurgeEventsBefore(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
	g.purgeCalls.Add(1)
	return 0, nil
}

func TestAsyncRecorder_QueueFullDropAndPostShutdownSafety(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))

	repo := &gatedUsageRepo{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	rec := NewAsyncRecorder(repo, RecorderConfig{
		QueueCapacity: 4,
		MaxBatchSize:  1,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
		Logger:        logger,
	})

	makeEv := func() *store.LLMUsageEvent {
		return &store.LLMUsageEvent{
			Purpose:     store.UsagePurposeChat,
			ActorType:   store.UsageActorUser,
			UsageStatus: store.UsageStatusExact,
			Outcome:     store.UsageOutcomeCompleted,
		}
	}

	// Trigger first batch write and wait until writer goroutine is blocked in RecordBatch.
	rec.Enqueue(makeEv())
	select {
	case <-repo.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for writer to enter RecordBatch")
	}

	// Fill the 4-slot queue and overflow by 10 events — must never block.
	for i := 0; i < 14; i++ {
		rec.Enqueue(makeEv())
	}

	health := rec.Health()
	if health.DroppedEvents != 10 {
		t.Fatalf("DroppedEvents = %d, want 10", health.DroppedEvents)
	}

	// Rate-limited warning: 10 drops within milliseconds should produce only 1 warn line.
	logMu.Lock()
	warnLines := strings.Count(logBuf.String(), "token usage recorder queue full")
	logMu.Unlock()
	if warnLines != 1 {
		t.Fatalf("expected 1 rate-limited drop warn line, got %d", warnLines)
	}

	// Release writer and shut down cleanly (and verify idempotent double Shutdown).
	close(repo.release)
	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown (idempotent): %v", err)
	}

	// Enqueue after Shutdown must never panic and must increment DroppedEvents.
	rec.Enqueue(makeEv())
	if got := rec.Health().DroppedEvents; got != 11 {
		t.Fatalf("DroppedEvents after post-shutdown Enqueue = %d, want 11", got)
	}
}

func TestAsyncRecorder_ShutdownTimeoutReturnsErrShutdownIncomplete(t *testing.T) {
	repo := &gatedUsageRepo{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	rec := NewAsyncRecorder(repo, RecorderConfig{
		QueueCapacity: 8,
		MaxBatchSize:  1,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
	})

	rec.Enqueue(&store.LLMUsageEvent{
		Purpose:     store.UsagePurposeChat,
		ActorType:   store.UsageActorUser,
		UsageStatus: store.UsageStatusExact,
		Outcome:     store.UsageOutcomeCompleted,
	})

	select {
	case <-repo.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for writer to enter RecordBatch")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := rec.Shutdown(shortCtx)
	if !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("expected ErrShutdownIncomplete on slow writer timeout, got %v", err)
	}

	// Release blocked write and confirm subsequent Shutdown succeeds cleanly.
	close(repo.release)
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer drainCancel()
	if err := rec.Shutdown(drainCtx); err != nil {
		t.Fatalf("final Shutdown after releasing gate failed: %v", err)
	}
}

func TestAsyncRecorder_RetentionGC_BatchedPurgeWithoutBlockingWrites(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	fixedNow := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	oldTime := fixedNow.AddDate(0, 0, -60)
	recentTime := fixedNow.AddDate(0, 0, -5)

	// Seed 5 expired events and 2 recent events.
	var seed []*store.LLMUsageEvent
	for i := 0; i < 5; i++ {
		seed = append(seed, &store.LLMUsageEvent{
			CreatedAt:           oldTime.Add(time.Duration(i) * time.Minute),
			Purpose:             store.UsagePurposeChat,
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_gc",
			ProviderName:        "GC Provider",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 100,
			OutputTokens:        50,
			TotalTokens:         150,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
		})
	}
	for i := 0; i < 2; i++ {
		seed = append(seed, &store.LLMUsageEvent{
			CreatedAt:           recentTime.Add(time.Duration(i) * time.Minute),
			Purpose:             store.UsagePurposeChat,
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_gc",
			ProviderName:        "GC Provider",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 200,
			OutputTokens:        100,
			TotalTokens:         300,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
		})
	}
	if err := st.TokenUsage().RecordBatch(ctx, seed); err != nil {
		t.Fatalf("seed RecordBatch: %v", err)
	}

	rec := NewAsyncRecorder(st.TokenUsage(), RecorderConfig{
		QueueCapacity:  32,
		MaxBatchSize:   4,
		FlushInterval:  15 * time.Millisecond,
		WriteTimeout:   5 * time.Second,
		RetentionDays:  30,
		GCInitialDelay: 15 * time.Millisecond,
		GCInterval:     time.Hour,
		GCBatchLimit:   2, // forces 3 loop iterations to purge 5 expired rows
		Now:            func() time.Time { return fixedNow },
	})
	if rec.Health().RetentionDays != 30 {
		t.Fatalf("Health().RetentionDays = %d, want 30", rec.Health().RetentionDays)
	}

	// Enqueue a fresh event while GC is active to verify non-blocking writes.
	rec.Enqueue(&store.LLMUsageEvent{
		CreatedAt:           fixedNow,
		Purpose:             store.UsagePurposeWarmer,
		ActorType:           store.UsageActorSystem,
		ProviderID:          "prov_gc",
		ProviderName:        "GC Provider",
		ModelID:             "gpt-4o",
		UncachedInputTokens: 10,
		OutputTokens:        5,
		TotalTokens:         15,
		UsageStatus:         store.UsageStatusExact,
		Outcome:             store.UsageOutcomeCompleted,
	})

	// Wait for GC pass + batch flush to settle.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		page, err := st.TokenUsage().ListEvents(ctx, store.TokenUsageEventFilter{Limit: 20})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		if page.Total == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if err := rec.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	page, err := st.TokenUsage().ListEvents(ctx, store.TokenUsageEventFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListEvents after GC: %v", err)
	}
	if page.Total != 3 {
		t.Fatalf("remaining hot events after GC = %d, want 3 (2 recent + 1 live)", page.Total)
	}

	// Daily rollup MUST preserve all 8 historical + live requests even after hot-event GC.
	summary, err := st.TokenUsage().QuerySummary(ctx, store.TokenUsageSummaryFilter{
		From: fixedNow.AddDate(0, 0, -90),
		To:   fixedNow.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("QuerySummary: %v", err)
	}
	if summary.Source != "daily_rollup" || summary.Totals.Requests != 8 {
		t.Fatalf("daily rollup should retain all 8 requests after GC, got source=%s requests=%d",
			summary.Source, summary.Totals.Requests)
	}
}

type syncWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}

// TestL04_L05_OverflowSaturationPoisonIsolationAndWriteFailedEvents verifies:
//   - L-04: NormalizeUsage saturates at math.MaxInt without wrapping to negative.
//   - L-04: AsyncRecorder isolates malformed poison events individually so healthy
//     peers in the same 32-event batch still persist cleanly.
//   - L-05: HealthSnapshot.WriteFailedEvents accurately counts event-level write losses.
func TestL04_L05_OverflowSaturationPoisonIsolationAndWriteFailedEvents(t *testing.T) {
	// 1. Saturating addition prevents signed overflow wrap-around.
	norm := NormalizeUsage(&wire.TokenUsage{
		InputTokens:      math.MaxInt,
		CacheReadTokens:  100,
		CacheWriteTokens: 50,
		OutputTokens:     200,
	})
	if norm.TotalInput != math.MaxInt || norm.TotalTokens != math.MaxInt {
		t.Fatalf("L-04 overflow wrap-around: TotalInput=%d TotalTokens=%d, want %d", norm.TotalInput, norm.TotalTokens, math.MaxInt)
	}

	// 2. Poison event isolation inside a single batch.
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, t.TempDir()+"/poison_isolation.db")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	cfg := DefaultRecorderConfig()
	cfg.MaxBatchSize = 32
	cfg.FlushInterval = 20 * time.Millisecond
	cfg.RetentionDays = 0
	rec := NewAsyncRecorder(st.TokenUsage(), cfg)

	// Enqueue 1 malformed poison event (negative tokens) + 5 healthy events in the same batch.
	rec.Enqueue(&store.LLMUsageEvent{
		Purpose:             store.UsagePurposeChat,
		ActorType:           store.UsageActorUser,
		UsageStatus:         store.UsageStatusExact,
		Outcome:             store.UsageOutcomeCompleted,
		UncachedInputTokens: -999,
	})
	for i := 0; i < 5; i++ {
		rec.Enqueue(&store.LLMUsageEvent{
			Purpose:             store.UsagePurposeChat,
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_ok",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 100,
			OutputTokens:        50,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
		})
	}
	if err := rec.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	page, err := st.TokenUsage().ListEvents(ctx, store.TokenUsageEventFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if page.Total != 5 {
		t.Fatalf("L-04 poison event broke healthy peers: persisted=%d, want 5", page.Total)
	}
	h := rec.Health()
	if h.WriteErrors != 1 || h.WriteFailedEvents != 1 {
		t.Fatalf("L-04/L-05 health after 1 poison event = %+v, want WriteErrors=1 WriteFailedEvents=1", h)
	}

	// 3. L-05: Whole-batch DB write failure counts every lost event in WriteFailedEvents.
	failRepo := &alwaysFailUsageRepo{}
	failCfg := DefaultRecorderConfig()
	failCfg.MaxBatchSize = 10
	failCfg.FlushInterval = 20 * time.Millisecond
	failCfg.RetentionDays = 0
	failRec := NewAsyncRecorder(failRepo, failCfg)

	for i := 0; i < 10; i++ {
		failRec.Enqueue(&store.LLMUsageEvent{
			Purpose:             store.UsagePurposeChat,
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_fail",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 10,
			OutputTokens:        5,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
		})
	}
	if err := failRec.Shutdown(ctx); err != nil {
		t.Fatalf("failRec.Shutdown: %v", err)
	}
	fh := failRec.Health()
	if fh.WriteErrors != 1 || fh.WriteFailedEvents != 10 {
		t.Fatalf("L-05 health after 10-event batch DB failure = %+v, want WriteErrors=1 WriteFailedEvents=10", fh)
	}
}

type alwaysFailUsageRepo struct{}

func (alwaysFailUsageRepo) RecordBatch(_ context.Context, _ []*store.LLMUsageEvent) error {
	return errors.New("simulated sqlite failure")
}
func (alwaysFailUsageRepo) QuerySummary(_ context.Context, _ store.TokenUsageSummaryFilter) (*store.TokenUsageSummary, error) {
	return nil, errors.New("unimplemented")
}
func (alwaysFailUsageRepo) ListEvents(_ context.Context, _ store.TokenUsageEventFilter) (*store.TokenUsageEventPage, error) {
	return nil, errors.New("unimplemented")
}
func (alwaysFailUsageRepo) GetSessionBreakdown(_ context.Context, _ string) (*store.SessionTokenUsageBreakdown, error) {
	return nil, errors.New("unimplemented")
}
func (alwaysFailUsageRepo) PurgeEventsBefore(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

// TestR2M03_MaxInt64PoisonEventIsolatedAndSummaryUnaffected verifies R2-M-03:
// When a MaxInt64 poison event is enqueued in the same batch as a healthy event,
// AsyncRecorder isolates and drops the poison event (WriteFailedEvents == 1) while
// persisting the healthy peer cleanly, and both hot (24h) and cold (30d) QuerySummary
// return exact healthy totals without overflow or Scan errors.
func TestR2M03_MaxInt64PoisonEventIsolatedAndSummaryUnaffected(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, t.TempDir()+"/r2m03_maxint.db")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	cfg := DefaultRecorderConfig()
	cfg.MaxBatchSize = 32
	cfg.FlushInterval = 25 * time.Millisecond
	cfg.RetentionDays = 0
	rec := NewAsyncRecorder(st.TokenUsage(), cfg)

	now := time.Now().UTC()
	poisonNorm := NormalizeUsage(&wire.TokenUsage{
		InputTokens:     math.MaxInt,
		CacheReadTokens: 100,
		OutputTokens:    50,
	})
	rec.Enqueue(&store.LLMUsageEvent{
		CreatedAt:           now,
		Purpose:             store.UsagePurposeChat,
		SessionID:           "sess_r2m03",
		ActorType:           store.UsageActorUser,
		ProviderID:          "prov_r2",
		ProviderName:        "OpenAI",
		ProviderType:        "openai",
		ModelID:             "gpt-4o",
		UncachedInputTokens: int64(poisonNorm.UncachedInput),
		CacheReadTokens:     int64(poisonNorm.CacheRead),
		OutputTokens:        int64(poisonNorm.Output),
		TotalTokens:         int64(poisonNorm.TotalTokens),
		UsageStatus:         store.UsageStatusExact,
		Outcome:             store.UsageOutcomeCompleted,
		LatencyMS:           20,
	})
	rec.Enqueue(&store.LLMUsageEvent{
		CreatedAt:           now,
		Purpose:             store.UsagePurposeChat,
		SessionID:           "sess_r2m03",
		ActorType:           store.UsageActorUser,
		ProviderID:          "prov_r2",
		ProviderName:        "OpenAI",
		ProviderType:        "openai",
		ModelID:             "gpt-4o",
		UncachedInputTokens: 200,
		CacheReadTokens:     50,
		OutputTokens:        100,
		TotalTokens:         350,
		UsageStatus:         store.UsageStatusExact,
		Outcome:             store.UsageOutcomeCompleted,
		LatencyMS:           40,
	})

	if err := rec.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	h := rec.Health()
	if h.WriteErrors != 1 || h.WriteFailedEvents != 1 {
		t.Fatalf("R2-M-03 health = %+v, want WriteErrors=1 WriteFailedEvents=1", h)
	}

	page, err := st.TokenUsage().ListEvents(ctx, store.TokenUsageEventFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if page.Total != 1 {
		t.Fatalf("persisted events = %d, want 1 (only healthy event)", page.Total)
	}

	hotSum, err := st.TokenUsage().QuerySummary(ctx, store.TokenUsageSummaryFilter{
		From: now.Add(-24 * time.Hour),
		To:   now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("QuerySummary(24h hot) failed: %v", err)
	}
	if hotSum.Source != "events" || hotSum.Totals.Requests != 1 || hotSum.Totals.TotalTokens != 350 || hotSum.Totals.UncachedInputTokens != 200 {
		t.Fatalf("R2-M-03 hot summary mismatch: source=%s totals=%+v", hotSum.Source, hotSum.Totals)
	}

	coldSum, err := st.TokenUsage().QuerySummary(ctx, store.TokenUsageSummaryFilter{
		From: now.Add(-30 * 24 * time.Hour),
		To:   now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("QuerySummary(30d cold) failed: %v", err)
	}
	if coldSum.Source != "daily_rollup" || coldSum.Totals.Requests != 1 || coldSum.Totals.TotalTokens != 350 || coldSum.Totals.UncachedInputTokens != 200 {
		t.Fatalf("R2-M-03 cold summary mismatch: source=%s totals=%+v", coldSum.Source, coldSum.Totals)
	}
}

func TestAutoReviewAttributionRoundTripAndRecording(t *testing.T) {
	ctx := WithAutoReviewAttribution(context.Background(), "  sess_review_1  ")
	attr := AttributionFromContext(ctx)
	if attr.Purpose != PurposeAutoReview || PurposeAutoReview != store.UsagePurposeAutoReview {
		t.Fatalf("Purpose = %q, want %q", attr.Purpose, store.UsagePurposeAutoReview)
	}
	if attr.SessionID != "sess_review_1" || attr.ActorType != store.UsageActorSystem {
		t.Fatalf("unexpected auto_review attribution: %+v", attr)
	}

	sink := &captureSink{}
	rc := NewRecordingClient(&stubLLMClient{
		streamFn: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			return &wire.ChatResponse{
				Model:      "gpt-4o-mini",
				StopReason: wire.StopReasonStop,
				Usage: &wire.TokenUsage{
					InputTokens:  120,
					OutputTokens: 45,
					TotalTokens:  165,
				},
			}, nil
		},
	}, ProviderMeta{
		ProviderID:     "prov_reviewer",
		ProviderName:   "Reviewer",
		ProviderType:   string(store.ProviderTypeOpenAI),
		WireAPI:        string(store.WireAPIOpenAIChat),
		DefaultModelID: "gpt-4o-mini",
	}, sink)

	if _, err := rc.StreamChat(ctx, wire.ChatRequest{Model: "gpt-4o-mini"}, nil); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	evs := sink.snapshot()
	if len(evs) != 1 {
		t.Fatalf("recorded events = %d, want 1", len(evs))
	}
	if evs[0].Purpose != store.UsagePurposeAutoReview || evs[0].SessionID != "sess_review_1" || evs[0].TotalTokens != 165 {
		t.Fatalf("unexpected auto_review usage event: %+v", evs[0])
	}
}
