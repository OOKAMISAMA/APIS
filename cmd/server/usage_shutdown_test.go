package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestH03_UsageShutdown_IncompleteSkipsStoreClose(t *testing.T) {
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var storeClosed atomic.Bool
	err := executeOrderedShutdown(discardLogger, shutdownHooks{
		OrchestratorClose:  func() error { return nil },
		TriageEngineClose:  func() error { return nil },
		TransportPoolClose: func() error { return nil },
		UsageShutdown: func(ctx context.Context) error {
			return fmt.Errorf("slow ledger writer: %w", usage.ErrShutdownIncomplete)
		},
		StoreClose: func() error {
			storeClosed.Store(true)
			return nil
		},
	}, shutdownBudgets{HTTP: time.Second, Cron: time.Second, Usage: time.Second, Notify: time.Second})

	if !errors.Is(err, usage.ErrShutdownIncomplete) {
		t.Fatalf("expected usage.ErrShutdownIncomplete, got %v", err)
	}
	if storeClosed.Load() {
		t.Fatal("H-03 VIOLATION: StoreClose MUST be skipped when UsageShutdown returns ErrShutdownIncomplete")
	}
}

type mainGatedUsageRepo struct {
	store.TokenUsageRepository
	entered     chan struct{}
	enteredOnce sync.Once
	release     <-chan struct{}
	mu          sync.Mutex
	errs        []error
}

func (r *mainGatedUsageRepo) RecordBatch(ctx context.Context, events []*store.LLMUsageEvent) error {
	r.enteredOnce.Do(func() { close(r.entered) })
	<-r.release
	err := r.TokenUsageRepository.RecordBatch(context.Background(), events)
	if err != nil {
		r.mu.Lock()
		r.errs = append(r.errs, err)
		r.mu.Unlock()
	}
	return err
}

func TestH03_UsageShutdown_RealRecorderCleanDrainAndGatedGuard(t *testing.T) {
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("clean_drain_flushes_all_events_before_sqlite_close", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() { _ = st.Close() }()

		rec := usage.NewAsyncRecorder(st.TokenUsage(), usage.RecorderConfig{
			QueueCapacity: 256,
			MaxBatchSize:  16,
			FlushInterval: 5 * time.Second, // long interval ensures Shutdown drives final flush
			WriteTimeout:  5 * time.Second,
			RetentionDays: 0,
		})

		now := time.Now().UTC()
		for i := 0; i < 50; i++ {
			rec.Enqueue(&store.LLMUsageEvent{
				CreatedAt:           now,
				Purpose:             store.UsagePurposeChat,
				SessionID:           "sess_shutdown_drain",
				ActorType:           store.UsageActorUser,
				ProviderID:          "prov_1",
				ModelID:             "gpt-4o",
				UncachedInputTokens: 100,
				OutputTokens:        20,
				TotalTokens:         120,
				UsageStatus:         store.UsageStatusExact,
				Outcome:             store.UsageOutcomeCompleted,
			})
		}

		var persistedBeforeClose int
		var storeClosed atomic.Bool
		err = executeOrderedShutdown(discardLogger, shutdownHooks{
			UsageShutdown: rec.Shutdown,
			StoreClose: func() error {
				page, lerr := st.TokenUsage().ListEvents(context.Background(), store.TokenUsageEventFilter{Limit: 10})
				if lerr != nil {
					return lerr
				}
				persistedBeforeClose = page.Total
				storeClosed.Store(true)
				return st.Close()
			},
		}, shutdownBudgets{HTTP: time.Second, Cron: time.Second, Usage: 3 * time.Second, Notify: time.Second})
		if err != nil {
			t.Fatalf("executeOrderedShutdown unexpected err: %v", err)
		}
		if !storeClosed.Load() {
			t.Fatal("expected StoreClose to run after clean UsageShutdown")
		}
		if persistedBeforeClose != 50 {
			t.Fatalf("persisted events before StoreClose = %d, want 50", persistedBeforeClose)
		}
	})

	t.Run("gated_recorder_skips_store_close_preventing_database_is_closed", func(t *testing.T) {
		ctx := context.Background()
		st, err := store.OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer func() { _ = st.Close() }()

		release := make(chan struct{})
		gatedRepo := &mainGatedUsageRepo{
			TokenUsageRepository: st.TokenUsage(),
			entered:              make(chan struct{}),
			release:              release,
		}

		rec := usage.NewAsyncRecorder(gatedRepo, usage.RecorderConfig{
			QueueCapacity: 16,
			MaxBatchSize:  1,
			FlushInterval: 10 * time.Millisecond,
			WriteTimeout:  5 * time.Second,
			RetentionDays: 0,
		})

		rec.Enqueue(&store.LLMUsageEvent{
			CreatedAt:           time.Now().UTC(),
			Purpose:             store.UsagePurposeChat,
			ActorType:           store.UsageActorUser,
			UncachedInputTokens: 10,
			OutputTokens:        5,
			TotalTokens:         15,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
		})

		select {
		case <-gatedRepo.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for recorder writer to enter gated RecordBatch")
		}

		var storeClosed atomic.Bool
		shutErr := executeOrderedShutdown(discardLogger, shutdownHooks{
			UsageShutdown: rec.Shutdown,
			StoreClose: func() error {
				storeClosed.Store(true)
				return st.Close()
			},
		}, shutdownBudgets{HTTP: 100 * time.Millisecond, Cron: 100 * time.Millisecond, Usage: 80 * time.Millisecond, Notify: 100 * time.Millisecond})

		if !errors.Is(shutErr, usage.ErrShutdownIncomplete) {
			t.Fatalf("expected usage.ErrShutdownIncomplete, got %v", shutErr)
		}
		if storeClosed.Load() {
			t.Fatal("H-03 VIOLATION: StoreClose called while usage writer still blocked")
		}

		close(release)
		finalCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rec.Shutdown(finalCtx); err != nil {
			t.Fatalf("final drain after releasing gate: %v", err)
		}

		gatedRepo.mu.Lock()
		defer gatedRepo.mu.Unlock()
		for _, we := range gatedRepo.errs {
			if strings.Contains(strings.ToLower(we.Error()), "database is closed") {
				t.Fatalf("H-03 VIOLATION: observed database is closed error: %v", we)
			}
		}
	})
}

func TestResolveTokenUsageRetentionDays(t *testing.T) {
	cases := []struct {
		name    string
		envVal  string
		want    int
		wantErr bool
	}{
		{name: "unset_defaults_to_90", envVal: "", want: usage.DefaultRetentionDays},
		{name: "zero_disables_gc", envVal: "0", want: 0},
		{name: "min_valid_7", envVal: "7", want: 7},
		{name: "mid_valid_90", envVal: "90", want: 90},
		{name: "max_valid_365", envVal: "365", want: 365},
		{name: "negative_rejected", envVal: "-1", wantErr: true},
		{name: "below_min_6_rejected", envVal: "6", wantErr: true},
		{name: "above_max_366_rejected", envVal: "366", wantErr: true},
		{name: "non_integer_rejected", envVal: "ninety", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envTokenUsageRetentionDays, tc.envVal)
			got, err := resolveTokenUsageRetentionDays()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %d", tc.envVal, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.envVal, err)
			}
			if got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}
