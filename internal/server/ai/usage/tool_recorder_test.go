package usage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type gatedToolUsageRepo struct {
	entered     chan struct{}
	enteredOnce sync.Once
	release     chan struct{}
	recordCalls atomic.Int64
	pruneCalls  atomic.Int64
	writeErr    error
	mu          sync.Mutex
	batches     [][]store.ToolUsageEvent
}

func (g *gatedToolUsageRepo) RecordToolUsageBatch(ctx context.Context, events []store.ToolUsageEvent) error {
	g.recordCalls.Add(1)
	g.mu.Lock()
	cp := make([]store.ToolUsageEvent, len(events))
	copy(cp, events)
	g.batches = append(g.batches, cp)
	err := g.writeErr
	g.mu.Unlock()

	if g.entered != nil {
		g.enteredOnce.Do(func() { close(g.entered) })
	}
	if g.release != nil {
		<-g.release
	}
	return err
}

func (g *gatedToolUsageRepo) PruneToolUsageEvents(ctx context.Context, cutoffUnixMs int64, batchLimit int) (int64, error) {
	g.pruneCalls.Add(1)
	return 0, nil
}

func (g *gatedToolUsageRepo) GetToolUsageSummary(ctx context.Context, filter store.ToolUsageFilter) (*store.ToolUsageSummary, error) {
	return &store.ToolUsageSummary{}, nil
}

func (g *gatedToolUsageRepo) GetToolUsageDaily(ctx context.Context, filter store.ToolUsageFilter) ([]store.ToolUsageDailyPoint, error) {
	return nil, nil
}

func (g *gatedToolUsageRepo) GetToolGuardFunnel(ctx context.Context, filter store.ToolUsageFilter) (*store.ToolGuardFunnel, error) {
	return &store.ToolGuardFunnel{}, nil
}

func (g *gatedToolUsageRepo) GetToolTopCommands(ctx context.Context, filter store.ToolUsageFilter, limit int) ([]store.ToolTopCommand, error) {
	return nil, nil
}

func (g *gatedToolUsageRepo) GetToolTopErrors(ctx context.Context, filter store.ToolUsageFilter, limit int) ([]store.ToolTopError, error) {
	return nil, nil
}

func (g *gatedToolUsageRepo) GetToolTopNodes(ctx context.Context, filter store.ToolUsageFilter, limit int) ([]store.ToolTopNode, error) {
	return nil, nil
}

func TestToolUsageRecorder_NilAndNilRepoSafety(t *testing.T) {
	var nilRec *ToolUsageRecorder
	nilRec.Record(store.ToolUsageEvent{ToolCategory: store.ToolCategoryExec, ToolName: "execute_command", Status: store.ToolStatusOK})
	if nilRec.DroppedCount() != 0 {
		t.Fatalf("nil recorder DroppedCount = %d, want 0", nilRec.DroppedCount())
	}
	if err := nilRec.Shutdown(context.Background()); err != nil {
		t.Fatalf("nil recorder Shutdown err = %v", err)
	}

	noRepo := NewToolUsageRecorder(nil, DefaultToolRecorderConfig())
	noRepo.Record(store.ToolUsageEvent{ToolCategory: store.ToolCategoryOther, ToolName: "noop", Status: store.ToolStatusOK})
	if noRepo.DroppedCount() != 1 {
		t.Fatalf("nil-repo recorder DroppedCount = %d, want 1", noRepo.DroppedCount())
	}
	if err := noRepo.Shutdown(context.Background()); err != nil {
		t.Fatalf("nil-repo recorder Shutdown err = %v", err)
	}
}

func TestToolUsageRecorder_AutoFillOccurredAtAndDayUTC(t *testing.T) {
	fixedNow := time.Date(2026, 12, 29, 8, 15, 30, 0, time.UTC)
	repo := &gatedToolUsageRepo{}
	rec := NewToolUsageRecorder(repo, ToolRecorderConfig{
		QueueCapacity: 16,
		MaxBatchSize:  4,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  2 * time.Second,
		RetentionDays: 0,
		Now:           func() time.Time { return fixedNow },
	})

	// Event 1: both OccurredAt and DayUTC empty -> filled from Now().
	rec.Record(store.ToolUsageEvent{
		Origin:       store.ToolUsageOriginWeb,
		ToolCategory: store.ToolCategorySkill,
		ToolName:     "load_skill",
		Status:       store.ToolStatusOK,
	})

	// Event 2: OccurredAt explicitly provided, DayUTC empty -> DayUTC derived from OccurredAt.
	customTS := time.Date(2026, 11, 5, 23, 59, 0, 0, time.UTC).UnixMilli()
	rec.Record(store.ToolUsageEvent{
		OccurredAt:   customTS,
		Origin:       store.ToolUsageOriginMCP,
		ToolCategory: store.ToolCategoryMCP,
		ToolName:     "apis_list_nodes",
		Status:       store.ToolStatusOK,
	})

	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	repo.mu.Lock()
	defer repo.mu.Unlock()
	var got []store.ToolUsageEvent
	for _, b := range repo.batches {
		got = append(got, b...)
	}
	if len(got) != 2 {
		t.Fatalf("recorded events = %d, want 2", len(got))
	}
	if got[0].OccurredAt != fixedNow.UnixMilli() || got[0].DayUTC != "2026-12-29" {
		t.Fatalf("ev[0] occurred_at=%d day_utc=%q, want %d / 2026-12-29", got[0].OccurredAt, got[0].DayUTC, fixedNow.UnixMilli())
	}
	if got[1].OccurredAt != customTS || got[1].DayUTC != "2026-11-05" {
		t.Fatalf("ev[1] occurred_at=%d day_utc=%q, want %d / 2026-11-05", got[1].OccurredAt, got[1].DayUTC, customTS)
	}
}

func TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	fixedNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	rec := NewToolUsageRecorder(st.ToolUsage(), ToolRecorderConfig{
		QueueCapacity: 2048,
		MaxBatchSize:  64,
		FlushInterval: 20 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
		Now:           func() time.Time { return fixedNow },
	})

	const (
		goroutines = 16
		perWorker  = 50
		total      = goroutines * perWorker
	)

	var wg sync.WaitGroup
	exitZero := 0
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				rec.Record(store.ToolUsageEvent{
					SessionID:    fmt.Sprintf("sess_%d", workerID),
					NodeID:       fmt.Sprintf("node_%d", workerID%4),
					Origin:       store.ToolUsageOriginWeb,
					ToolCategory: store.ToolCategoryExec,
					ToolName:     "execute_command",
					CommandKey:   "docker logs",
					GuardTier:    store.ToolGuardTierL1,
					Decision:     store.ToolDecisionAutoAllow,
					Status:       store.ToolStatusOK,
					ExitCode:     &exitZero,
					DurationMS:   15,
				})
			}
		}(g)
	}
	wg.Wait()

	shutCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := rec.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	if rec.DroppedCount() != 0 {
		t.Fatalf("DroppedCount = %d, want 0", rec.DroppedCount())
	}
	if health := rec.Health(); health.WriteErrors != 0 || health.WriteFailedEvents != 0 {
		t.Fatalf("unexpected write errors: %+v", health)
	}

	summary, err := st.ToolUsage().GetToolUsageSummary(ctx, store.ToolUsageFilter{
		FromDay: "2026-12-29",
		ToDay:   "2026-12-29",
	})
	if err != nil {
		t.Fatalf("GetToolUsageSummary: %v", err)
	}
	if summary.TotalCalls != total || summary.OKCalls != total {
		t.Fatalf("persisted calls = %d (ok=%d), want %d (100%% zero-loss flush)", summary.TotalCalls, summary.OKCalls, total)
	}
}

func TestToolUsageRecorder_QueueFullNonBlockingDropAndPostShutdown(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelWarn}))

	repo := &gatedToolUsageRepo{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	rec := NewToolUsageRecorder(repo, ToolRecorderConfig{
		QueueCapacity: 4,
		MaxBatchSize:  1,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
		Logger:        logger,
	})

	ev := store.ToolUsageEvent{
		Origin:       store.ToolUsageOriginMCP,
		ToolCategory: store.ToolCategoryMCP,
		ToolName:     "apis_list_nodes",
		Status:       store.ToolStatusOK,
	}

	// Block background writer inside RecordToolUsageBatch.
	rec.Record(ev)
	select {
	case <-repo.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for writer to enter RecordToolUsageBatch")
	}

	// Fill the 4-slot buffer and overflow by 10 events — must never block.
	for i := 0; i < 14; i++ {
		rec.Record(ev)
	}

	if got := rec.DroppedCount(); got != 10 {
		t.Fatalf("DroppedCount = %d, want 10", got)
	}

	// Rate-limited warning: 10 drops within milliseconds produce only 1 warn line.
	logMu.Lock()
	warnLines := strings.Count(logBuf.String(), "tool usage recorder queue full")
	logMu.Unlock()
	if warnLines != 1 {
		t.Fatalf("expected 1 rate-limited drop warn line, got %d", warnLines)
	}

	close(repo.release)
	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	// Idempotent second Shutdown.
	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}

	// Post-shutdown Record must never panic and must increment DroppedCount.
	rec.Record(ev)
	if got := rec.DroppedCount(); got != 11 {
		t.Fatalf("DroppedCount after post-shutdown Record = %d, want 11", got)
	}
}

func TestToolUsageRecorder_WriteFailureDoesNotPanicOrBlock(t *testing.T) {
	repo := &gatedToolUsageRepo{
		writeErr: errors.New("simulated sqlite busy"),
	}
	rec := NewToolUsageRecorder(repo, ToolRecorderConfig{
		QueueCapacity: 16,
		MaxBatchSize:  2,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  2 * time.Second,
		RetentionDays: 0,
	})

	for i := 0; i < 4; i++ {
		rec.Record(store.ToolUsageEvent{
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategorySkill,
			ToolName:     "load_skill",
			Status:       store.ToolStatusOK,
		})
	}
	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	health := rec.Health()
	if health.WriteErrors == 0 || health.WriteFailedEvents != 4 {
		t.Fatalf("expected write error counters recorded, got %+v", health)
	}
}

func TestToolUsageRecorder_ShutdownTimeoutReturnsErrShutdownIncomplete(t *testing.T) {
	repo := &gatedToolUsageRepo{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	rec := NewToolUsageRecorder(repo, ToolRecorderConfig{
		QueueCapacity: 8,
		MaxBatchSize:  1,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
	})

	rec.Record(store.ToolUsageEvent{
		Origin:       store.ToolUsageOriginWeb,
		ToolCategory: store.ToolCategoryExec,
		ToolName:     "execute_command",
		CommandKey:   "uptime",
		Status:       store.ToolStatusOK,
	})

	select {
	case <-repo.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for writer to enter RecordToolUsageBatch")
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := rec.Shutdown(shortCtx)
	if !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("expected ErrShutdownIncomplete on slow writer timeout, got %v", err)
	}

	close(repo.release)
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer drainCancel()
	if err := rec.Shutdown(drainCtx); err != nil {
		t.Fatalf("final Shutdown after releasing gate failed: %v", err)
	}
}

func TestToolUsageRecorder_RetentionGC_BatchedPurgePreservesDailyRollup(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTime := fixedNow.AddDate(0, 0, -45)
	recentTime := fixedNow.AddDate(0, 0, -5)

	var seed []store.ToolUsageEvent
	for i := 0; i < 5; i++ {
		ts := oldTime.Add(time.Duration(i) * time.Minute)
		seed = append(seed, store.ToolUsageEvent{
			OccurredAt:   ts.UnixMilli(),
			DayUTC:       ts.Format("2006-01-02"),
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "execute_command",
			CommandKey:   "df",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusError,
			ErrorCode:    store.ToolErrorCodeExitNonZero,
			DurationMS:   50,
		})
	}
	for i := 0; i < 2; i++ {
		ts := recentTime.Add(time.Duration(i) * time.Minute)
		seed = append(seed, store.ToolUsageEvent{
			OccurredAt:   ts.UnixMilli(),
			DayUTC:       ts.Format("2006-01-02"),
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "execute_command",
			CommandKey:   "uptime",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusError,
			ErrorCode:    store.ToolErrorCodeExitNonZero,
			DurationMS:   25,
		})
	}
	if err := st.ToolUsage().RecordToolUsageBatch(ctx, seed); err != nil {
		t.Fatalf("seed RecordToolUsageBatch: %v", err)
	}

	rec := NewToolUsageRecorder(st.ToolUsage(), ToolRecorderConfig{
		QueueCapacity:  32,
		MaxBatchSize:   4,
		FlushInterval:  15 * time.Millisecond,
		WriteTimeout:   5 * time.Second,
		RetentionDays:  30,
		GCInitialDelay: 15 * time.Millisecond,
		GCInterval:     time.Hour,
		GCBatchLimit:   2, // forces 3 batched DELETE iterations for 5 expired rows
		Now:            func() time.Time { return fixedNow },
	})
	if rec.Health().RetentionDays != 30 {
		t.Fatalf("Health().RetentionDays = %d, want 30", rec.Health().RetentionDays)
	}

	// Enqueue a fresh event while GC is active to verify non-blocking writes.
	rec.Record(store.ToolUsageEvent{
		OccurredAt:   fixedNow.UnixMilli(),
		Origin:       store.ToolUsageOriginMCP,
		ToolCategory: store.ToolCategoryMCP,
		ToolName:     "apis_list_nodes",
		Status:       store.ToolStatusOK,
		DurationMS:   12,
	})

	// Wait until all 5 expired detail events have been pruned (GetToolTopErrors reads tool_usage_events).
	deadline := time.Now().Add(3 * time.Second)
	for {
		errs, qerr := st.ToolUsage().GetToolTopErrors(ctx, store.ToolUsageFilter{
			FromDay: oldTime.Format("2006-01-02"),
			ToDay:   oldTime.Format("2006-01-02"),
		}, 10)
		if qerr != nil {
			t.Fatalf("GetToolTopErrors: %v", qerr)
		}
		if len(errs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for retention GC to prune old tool_usage_events; remaining=%+v", errs)
		}
		time.Sleep(15 * time.Millisecond)
	}

	if err := rec.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Recent detail events must still exist in tool_usage_events.
	recentErrs, err := st.ToolUsage().GetToolTopErrors(ctx, store.ToolUsageFilter{
		FromDay: recentTime.Format("2006-01-02"),
		ToDay:   recentTime.Format("2006-01-02"),
	}, 10)
	if err != nil {
		t.Fatalf("GetToolTopErrors recent: %v", err)
	}
	if len(recentErrs) != 1 || recentErrs[0].Count != 2 {
		t.Fatalf("recent detail errors = %+v, want 1 group with count 2", recentErrs)
	}

	// Long-term daily rollup must remain intact (5 old + 2 recent + 1 fresh = 8 total calls).
	summary, err := st.ToolUsage().GetToolUsageSummary(ctx, store.ToolUsageFilter{
		FromDay: oldTime.Format("2006-01-02"),
		ToDay:   fixedNow.Format("2006-01-02"),
	})
	if err != nil {
		t.Fatalf("GetToolUsageSummary: %v", err)
	}
	if summary.TotalCalls != 8 {
		t.Fatalf("summary.TotalCalls = %d, want 8 (daily rollup preserved after detail GC)", summary.TotalCalls)
	}
	// Because old detail rows were pruned, P95DurationMS gracefully degrades to nil over the full window.
	if summary.P95DurationMS != nil {
		t.Fatalf("expected nil P95DurationMS after partial pruning, got %d", *summary.P95DurationMS)
	}
}
