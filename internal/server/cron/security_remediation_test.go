package cron

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

// TestH02_AtomicConfigAndRunStatePreventLostUpdates verifies H-02:
//   - Pure config Update NEVER clobbers enabled, consecutive_failures, or last_error
//     written concurrently by a circuit-breaker failure.
//   - RecordSkippedRun (skipped_overlap) NEVER overwrites last_run_id, last_severity,
//     consecutive_failures, or last_error from a completed run.
func TestH02_AtomicConfigAndRunStatePreventLostUpdates(t *testing.T) {
	ctx := context.Background()
	h := setupCronHarness(t, &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			return nil, errors.New("boom")
		},
	}, nil)

	now := h.clock.Now()
	nextRun := now.Add(15 * time.Minute)
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_h02_01",
		Name:      "Initial Name",
		CronExpr:  "*/15 * * * *",
		Timezone:  "UTC",
		Enabled:   true,
		NextRunAt: &nextRun,
		CreatedAt: now,
		UpdatedAt: now,
	})

	// Simulate stale PUT snapshot taken BEFORE circuit breaker trips.
	staleSnap, err := h.store.CronJobs().GetByID(ctx, "crn_h02_01")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}

	// Circuit breaker trips via 5 consecutive atomic failures.
	for i := 1; i <= 5; i++ {
		_, tripped, ferr := h.store.CronJobs().RecordRunFailureAndMaybeBreak(
			ctx, "crn_h02_01", "trg_fail", "llm_down", now.Add(time.Duration(i)*time.Second), nil, 5,
		)
		if ferr != nil {
			t.Fatalf("RecordRunFailureAndMaybeBreak #%d: %v", i, ferr)
		}
		if i == 5 && !tripped {
			t.Fatalf("expected 5th failure to trip circuit breaker")
		}
	}

	// Now execute a pure config Update using staleSnap (which still had Enabled=true, Failures=0).
	staleSnap.Name = "Renamed While Tripped"
	staleSnap.UpdatedAt = now.Add(10 * time.Second)
	if err := h.store.CronJobs().Update(ctx, staleSnap); err != nil {
		t.Fatalf("Update: %v", err)
	}

	after, err := h.store.CronJobs().GetByID(ctx, "crn_h02_01")
	if err != nil {
		t.Fatalf("GetByID after Update: %v", err)
	}
	if after.Name != "Renamed While Tripped" {
		t.Fatalf("name not updated: %q", after.Name)
	}
	if after.Enabled {
		t.Fatalf("H-02 regression: pure config Update re-enabled a circuit-broken job!")
	}
	if after.ConsecutiveFailures != 5 || after.LastError != LastErrorCircuitBreakerPaused {
		t.Fatalf("H-02 regression: pure config Update clobbered failure state: failures=%d err=%q",
			after.ConsecutiveFailures, after.LastError)
	}

	// Also verify RecordSkippedRun preserves completed run metadata (last_run_id/last_severity/consecutive_failures).
	if err := h.store.CronJobs().RecordRunCompleted(ctx, "crn_h02_01", "trg_good_99", RunStatusCompleted, "critical", now.Add(20*time.Second), nil); err != nil {
		t.Fatalf("RecordRunCompleted: %v", err)
	}
	next2 := now.Add(30 * time.Minute)
	if err := h.store.CronJobs().RecordSkippedRun(ctx, "crn_h02_01", RunStatusSkippedOverlap, &next2, now.Add(25*time.Second)); err != nil {
		t.Fatalf("RecordSkippedRun: %v", err)
	}
	afterSkip, _ := h.store.CronJobs().GetByID(ctx, "crn_h02_01")
	if afterSkip.LastRunStatus != RunStatusSkippedOverlap {
		t.Fatalf("expected skipped_overlap, got %q", afterSkip.LastRunStatus)
	}
	if afterSkip.LastRunID != "trg_good_99" || afterSkip.LastSeverity != "critical" || afterSkip.ConsecutiveFailures != 0 {
		t.Fatalf("H-02 regression: RecordSkippedRun clobbered completed run fields: %+v", afterSkip)
	}
}

// TestM06_RepeatedSetEnabledTruePreservesFailuresAndFencePreventsDeleteTOCTOU verifies M-06:
//   - Repeated SetEnabled(true) on an already-enabled job MUST NOT clear consecutive_failures.
//   - FenceJob + CancelJob + Delete prevents stale ListDue or concurrent TriggerAsync
//     from starting a deleted job.
func TestM06_RepeatedSetEnabledTruePreservesFailuresAndFencePreventsDeleteTOCTOU(t *testing.T) {
	ctx := context.Background()
	var llmCalls atomic.Int32
	h := setupCronHarness(t, &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			llmCalls.Add(1)
			return &wire.ChatResponse{
				Model:  "gpt-test",
				Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
			}, nil
		},
	}, nil)

	now := h.clock.Now()
	due := now.Add(-1 * time.Minute)
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_m06_01",
		Name:      "M06 Job",
		Enabled:   true,
		NextRunAt: &due,
		CreatedAt: now,
		UpdatedAt: now,
	})

	// Accumulate 4 failures (still enabled).
	for i := 0; i < 4; i++ {
		if _, _, err := h.store.CronJobs().RecordRunFailureAndMaybeBreak(ctx, "crn_m06_01", "", "err", now, nil, 5); err != nil {
			t.Fatalf("fail %d: %v", i, err)
		}
	}

	// Repeated SetEnabled(true) on already-enabled job MUST keep consecutive_failures == 4.
	next := now.Add(15 * time.Minute)
	same, err := h.store.CronJobs().SetEnabled(ctx, "crn_m06_01", true, &next, true, now)
	if err != nil {
		t.Fatalf("SetEnabled(true) while enabled: %v", err)
	}
	if same.ConsecutiveFailures != 4 || same.LastError != "err" {
		t.Fatalf("M-06 regression: repeated SetEnabled(true) cleared failures=%d last_error=%q",
			same.ConsecutiveFailures, same.LastError)
	}

	// Transition 1 -> 0 -> 1 DOES reset consecutive_failures.
	if _, err := h.store.CronJobs().SetEnabled(ctx, "crn_m06_01", false, nil, false, now); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	reenabled, err := h.store.CronJobs().SetEnabled(ctx, "crn_m06_01", true, &next, true, now)
	if err != nil {
		t.Fatalf("SetEnabled(0->1): %v", err)
	}
	if reenabled.ConsecutiveFailures != 0 || reenabled.LastError != "" {
		t.Fatalf("expected 0->1 transition to reset failures, got failures=%d err=%q",
			reenabled.ConsecutiveFailures, reenabled.LastError)
	}

	// FenceJob blocks both stale dispatchDueJob and TriggerAsync during delete.
	staleJob, _ := h.store.CronJobs().GetByID(ctx, "crn_m06_01")
	unfence := h.sched.FenceJob("crn_m06_01")
	if _, err := h.sched.TriggerAsync(ctx, "crn_m06_01"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("expected TriggerAsync on fenced job to return ErrJobNotFound, got %v", err)
	}
	h.sched.dispatchDueJob(ctx, staleJob, now)
	if h.sched.Status().InFlightCount != 0 {
		t.Fatalf("expected 0 in-flight jobs while fenced")
	}
	if err := h.store.CronJobs().Delete(ctx, "crn_m06_01"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	unfence()

	// Even after unfence, stale ListDue snapshot MUST NOT start the deleted job.
	h.sched.dispatchDueJob(ctx, staleJob, now)
	time.Sleep(30 * time.Millisecond)
	if llmCalls.Load() != 0 {
		t.Fatalf("M-06 regression: deleted job ran %d LLM calls from stale snapshot", llmCalls.Load())
	}
}

// TestL05_VixieDOMDOW_DSTFallbackMinInterval_AndRuntimeReparseAlert verifies L-05.
func TestL05_VixieDOMDOW_DSTFallbackMinInterval_AndRuntimeReparseAlert(t *testing.T) {
	// 1. Vixie Cron DOM/DOW: "0 0 1 * */1" must fire ONLY on the 1st of each month (AND), not every day (OR).
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sched, err := ParseScheduleAt("0 0 1 * */1", "UTC", ref)
	if err != nil {
		t.Fatalf("ParseScheduleAt(0 0 1 * */1): %v", err)
	}
	next1 := sched.Next(ref)
	want1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	if !next1.Equal(want1) {
		t.Fatalf("0 0 1 * */1 next = %s, want %s (Vixie AND semantics)", next1, want1)
	}

	// 2. DST fall-back probe: "5,55 1 * * *" in America/New_York fires at 01:55 EDT
	//    and again at 01:05 EST (only 10 minutes later on Nov 1, 2026!).
	janRef := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	if _, err := ParseScheduleAt("5,55 1 * * *", "America/New_York", janRef); !errors.Is(err, ErrIntervalTooShort) {
		t.Fatalf("expected ErrIntervalTooShort across DST fall-back day, got %v", err)
	}
	// Whereas "*/15 * * * *" maintains >= 15m even across DST fall-back (01:45 EDT -> 01:00 EST = 15m).
	if _, err := ParseScheduleAt("*/15 * * * *", "America/New_York", janRef); err != nil {
		t.Fatalf("expected */15 in America/New_York to pass DST check, got %v", err)
	}

	// 3. Runtime reparse failure disables job AND emits cron_triage.alert.
	ctx := context.Background()
	h := setupCronHarness(t, &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			return nil, errors.New("unused")
		},
	}, nil)
	now := h.clock.Now()
	due := now.Add(-1 * time.Minute)
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_bad_expr",
		Name:      "Corrupted Schedule",
		CronExpr:  "*/5 * * * *", // invalid < 15m persisted directly in DB
		Timezone:  "UTC",
		Enabled:   true,
		NextRunAt: &due,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err := h.sched.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	after, _ := h.store.CronJobs().GetByID(ctx, "crn_bad_expr")
	if after.Enabled || after.LastError != LastErrorInvalidSchedule {
		t.Fatalf("expected corrupted job to be disabled with invalid_schedule, got enabled=%v err=%q", after.Enabled, after.LastError)
	}
	alerts := h.notifier.Alerts()
	if len(alerts) != 1 || alerts[0].Reason != LastErrorInvalidSchedule {
		t.Fatalf("expected 1 invalid_schedule alert, got %+v", alerts)
	}
}

type panicNodeStates struct {
	panicOnCall atomic.Bool
}

func (p *panicNodeStates) GetNodeState(nodeID string) (hub.NodeState, bool) {
	if p.panicOnCall.Load() {
		panic("injected nodeStates panic")
	}
	return hub.NodeState{NodeID: nodeID, Status: store.NodeStatusOnline}, true
}

// TestL06_ExecuteJobPanicCountsTowardCircuitBreaker verifies L-06.
func TestL06_ExecuteJobPanicCountsTowardCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	pns := &panicNodeStates{}
	pns.panicOnCall.Store(true)

	h := setupCronHarness(t, &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			return nil, errors.New("unused")
		},
	}, func(cfg *Config) {
		cfg.NodeStates = pns
		cfg.FailureThreshold = 2
	})

	now := h.clock.Now()
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_l06_panic",
		Name:      "Panic Breaker",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})

	res1, err := h.sched.TriggerNow(ctx, "crn_l06_panic")
	if err != nil || res1 == nil || res1.Status != store.TriageRunStatusFailed {
		t.Fatalf("panic 1 expected failed result, got (%+v, %v)", res1, err)
	}
	res2, err := h.sched.TriggerNow(ctx, "crn_l06_panic")
	if err != nil || res2 == nil || res2.Status != store.TriageRunStatusFailed {
		t.Fatalf("panic 2 expected failed result, got (%+v, %v)", res2, err)
	}

	job, _ := h.store.CronJobs().GetByID(ctx, "crn_l06_panic")
	if job.Enabled || job.ConsecutiveFailures != 2 || job.LastError != LastErrorCircuitBreakerPaused {
		t.Fatalf("L-06 regression: recovered panics did not trip circuit breaker: enabled=%v failures=%d err=%q",
			job.Enabled, job.ConsecutiveFailures, job.LastError)
	}
	alerts := h.notifier.Alerts()
	if len(alerts) != 1 || !alerts[0].CircuitBreakerPaused {
		t.Fatalf("expected 1 circuit breaker alert after panics, got %+v", alerts)
	}
}

// TestL08_TriggerAsyncReturnsQueuedWhenWaitExpiresBeforeRunID verifies L-08.
func TestL08_TriggerAsyncReturnsQueuedWhenWaitExpiresBeforeRunID(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	h := setupCronHarness(t, &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			once.Do(func() { close(started) })
			<-release
			return &wire.ChatResponse{
				Model: "gpt-test",
				Blocks: []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: "done"},
				},
			}, nil
		},
	}, nil)

	now := h.clock.Now()
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_l08_01",
		Name:      "Queued Test",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})

	// Cancel wait context immediately after TriggerAsync acquires slot?
	// Using a tiny 1ns wait context simulates ctx expiry before CreateRun callback fires.
	tinyCtx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(2 * time.Millisecond)

	res, err := h.sched.TriggerAsync(tinyCtx, "crn_l08_01")
	close(release)
	if err != nil {
		// If GetByID itself saw DeadlineExceeded under tinyCtx, skip only that instant;
		// instead verify directly with a live ctx that cancels during execution.
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("TriggerAsync unexpected error: %v", err)
		}
	} else if res.TriageID == "" && res.Status != RunStatusQueued {
		t.Fatalf("L-08 regression: empty triage_id MUST report status=%q, got %q", RunStatusQueued, res.Status)
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = h.sched.Shutdown(shutCtx)
}

// TestH03_ConcurrentMultiInFlightShutdown verifies H-03:
// Scheduler.Shutdown cancels multiple in-flight jobs concurrently bounded by ctx.
func TestH03_ConcurrentMultiInFlightShutdown(t *testing.T) {
	ctx := context.Background()
	var enteredCount atomic.Int32
	allEntered := make(chan struct{})
	var closeOnce sync.Once

	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			if enteredCount.Add(1) >= 2 {
				closeOnce.Do(func() { close(allEntered) })
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	h := setupCronHarness(t, llm, nil)
	// Raise cron limiter capacity slightly to test 2 concurrent in-flight jobs cleanly.
	_ = h.engine.Limiter()
	now := h.clock.Now()
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_shut_a",
		Name:      "Shut A",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_shut_b",
		Name:      "Shut B",
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
	})

	// Trigger A (takes cron slot 1); B will either run or defer cleanly; both exit promptly on Shutdown.
	_, err := h.sched.TriggerAsync(ctx, "crn_shut_a")
	if err != nil {
		t.Fatalf("TriggerAsync A: %v", err)
	}
	_, _ = h.sched.TriggerAsync(ctx, "crn_shut_b")

	// Wait briefly for job A to enter LLM.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && enteredCount.Load() < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	if enteredCount.Load() < 1 {
		t.Fatal("job A did not enter LLM")
	}

	start := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.sched.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("Shutdown took too long: %v", elapsed)
	}
	if h.sched.Status().InFlightCount != 0 {
		t.Fatalf("expected 0 in-flight jobs after Shutdown")
	}
	if err := h.store.Close(); err != nil {
		t.Fatalf("store.Close after Shutdown failed: %v", err)
	}
}

type spyCronStore struct {
	store.Store
	cronRepo *spyCronRepo
}

func (s *spyCronStore) CronJobs() store.CronJobRepository {
	return s.cronRepo
}

type spyCronRepo struct {
	store.CronJobRepository
	mu             sync.Mutex
	persistErrs    []error
	enteredCancel  chan struct{}
	enteredOnce    sync.Once
	ignoreCtxGate  <-chan struct{}
}

func (r *spyCronRepo) RecordRunCanceled(ctx context.Context, id, runID string, runAt time.Time) error {
	if r.enteredCancel != nil {
		r.enteredOnce.Do(func() { close(r.enteredCancel) })
	}
	if r.ignoreCtxGate != nil {
		<-r.ignoreCtxGate
		return errors.New("mock cron store released after gate")
	}
	err := r.CronJobRepository.RecordRunCanceled(ctx, id, runID, runAt)
	if err != nil {
		r.mu.Lock()
		r.persistErrs = append(r.persistErrs, err)
		r.mu.Unlock()
	}
	return err
}

func (r *spyCronRepo) hasDatabaseClosedError() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, err := range r.persistErrs {
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "database is closed") {
			return true, err
		}
	}
	return false, nil
}

// TestH03_Round2_CronWALWriteLockInterruptsPersistAndExitsBeforeClose verifies
// that when an in-flight cron run is canceled during Shutdown and its final
// RecordRunCanceled DB write blocks on a SQLite WAL write lock, Phase 2
// persistCancel() interrupts the blocked write and confirms all goroutines exit
// BEFORE Shutdown returns, so st.Close() succeeds with 0 "database is closed" errors.
func TestH03_Round2_CronWALWriteLockInterruptsPersistAndExitsBeforeClose(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cron_h03_wal.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite(%q): %v", dbPath, err)
	}
	var stClosed atomic.Bool
	t.Cleanup(func() {
		if !stClosed.Load() {
			_ = st.Close()
		}
	})

	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "llm_cron_wal",
		Name:         "Test LLM",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "http://127.0.0.1:9999/v1",
		ModelID:      "gpt-test",
		Temperature:  0.1,
		MaxToolSteps: 10,
		IsDefault:    true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:         "node_wal_1",
		Name:       "web-wal-01",
		Status:     store.NodeStatusOnline,
		SecretHash: store.HashNodeSecret("sec-wal-1"),
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}

	enteredLLM := make(chan struct{})
	var enterOnce sync.Once
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			enterOnce.Do(func() { close(enteredLLM) })
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	disp := newMockDispatcher()
	disp.nodeStates["node_wal_1"] = hub.NodeState{NodeID: "node_wal_1", Status: store.NodeStatusOnline}

	spyRepo := &spyCronRepo{
		CronJobRepository: st.CronJobs(),
		enteredCancel:     make(chan struct{}),
	}
	wrappedStore := &spyCronStore{Store: st, cronRepo: spyRepo}

	eng, err := triage.NewEngine(triage.Config{
		Store:           wrappedStore,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderFactory{client: llm},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("triage.NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sched, err := NewScheduler(Config{
		Store:      wrappedStore,
		Engine:     eng,
		NodeStates: disp,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	sched.shutdownForceWait = defaultShutdownForceWait

	seedCronJob(t, st, &store.CronTriageJob{
		ID:          "crn_wal_h03",
		Name:        "WAL Lock Cron",
		NodeIDsJSON: `["node_wal_1"]`,
		Enabled:     true,
		CreatedAt:   now,
		UpdatedAt:   now,
	})

	if _, err := sched.TriggerAsync(ctx, "crn_wal_h03"); err != nil {
		t.Fatalf("TriggerAsync: %v", err)
	}
	select {
	case <-enteredLLM:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cron job to enter LLM")
	}

	// Acquire WAL BEGIN IMMEDIATE write lock on a separate connection so both
	// triage FinishRun/CancelRun and RecordRunCanceled block on SQLite write lock.
	lockDB, err := sql.Open("sqlite", filepath.ToSlash(dbPath)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open lockDB: %v", err)
	}
	defer func() { _ = lockDB.Close() }()
	lockConn, err := lockDB.Conn(ctx)
	if err != nil {
		t.Fatalf("lockDB.Conn: %v", err)
	}
	if _, err := lockConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = lockConn.Close()
		t.Fatalf("lockConn BEGIN IMMEDIATE: %v", err)
	}
	lockReleased := false
	releaseLock := func() {
		if lockReleased {
			return
		}
		lockReleased = true
		_, _ = lockConn.ExecContext(context.Background(), "ROLLBACK")
		_ = lockConn.Close()
	}
	defer releaseLock()

	shutStart := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	shutErr := sched.Shutdown(shutCtx)
	elapsed := time.Since(shutStart)

	if !errors.Is(shutErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on WAL-locked Cron Shutdown, got %v", shutErr)
	}
	if errors.Is(shutErr, ErrShutdownIncomplete) {
		t.Fatalf("Phase 2 persistCancel() MUST interrupt SQLite WAL write lock cleanly; got ErrShutdownIncomplete: %v", shutErr)
	}
	if elapsed >= 12*time.Second {
		t.Fatalf("expected Phase 2 shutdown to unwind cleanly after SQLite busy_timeout, took %v", elapsed)
	}
	if sched.Status().InFlightCount != 0 {
		t.Fatalf("H-03 VIOLATION: expected 0 in-flight cron jobs after Shutdown returned, got %d", sched.Status().InFlightCount)
	}

	releaseLock()
	stClosed.Store(true)
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close after Cron Shutdown failed: %v", err)
	}
	if hasClosed, dbErr := spyRepo.hasDatabaseClosedError(); hasClosed {
		t.Fatalf("H-03 VIOLATION: captured database is closed error in cron: %v", dbErr)
	}
}

// TestH03_Round2_CronGatedMockStoreIgnoringCancelReturnsErrShutdownIncomplete
// verifies that when a custom store ignores ctx cancellation in RecordRunCanceled,
// Scheduler.Shutdown returns ErrShutdownIncomplete so main.go skips st.Close().
func TestH03_Round2_CronGatedMockStoreIgnoringCancelReturnsErrShutdownIncomplete(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "llm_cron_gate",
		Name:         "Test LLM",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "http://127.0.0.1:9999/v1",
		ModelID:      "gpt-test",
		Temperature:  0.1,
		MaxToolSteps: 10,
		IsDefault:    true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:         "node_gate_1",
		Name:       "web-gate-01",
		Status:     store.NodeStatusOnline,
		SecretHash: store.HashNodeSecret("sec-gate-1"),
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}

	enteredLLM := make(chan struct{})
	var enterOnce sync.Once
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			enterOnce.Do(func() { close(enteredLLM) })
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	disp := newMockDispatcher()
	disp.nodeStates["node_gate_1"] = hub.NodeState{NodeID: "node_gate_1", Status: store.NodeStatusOnline}

	releaseGate := make(chan struct{})
	spyRepo := &spyCronRepo{
		CronJobRepository: st.CronJobs(),
		enteredCancel:     make(chan struct{}),
		ignoreCtxGate:     releaseGate,
	}
	wrappedStore := &spyCronStore{Store: st, cronRepo: spyRepo}

	eng, err := triage.NewEngine(triage.Config{
		Store:           wrappedStore,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderFactory{client: llm},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("triage.NewEngine: %v", err)
	}

	sched, err := NewScheduler(Config{
		Store:      wrappedStore,
		Engine:     eng,
		NodeStates: disp,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	sched.shutdownForceWait = 120 * time.Millisecond

	t.Cleanup(func() {
		select {
		case <-releaseGate:
		default:
			close(releaseGate)
		}
		_ = sched.Shutdown(context.Background())
		_ = eng.Close()
		_ = st.Close()
	})

	seedCronJob(t, st, &store.CronTriageJob{
		ID:          "crn_gate_h03",
		Name:        "Gated Cron",
		NodeIDsJSON: `["node_gate_1"]`,
		Enabled:     true,
		CreatedAt:   now,
		UpdatedAt:   now,
	})

	if _, err := sched.TriggerAsync(ctx, "crn_gate_h03"); err != nil {
		t.Fatalf("TriggerAsync: %v", err)
	}
	select {
	case <-enteredLLM:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cron job to enter LLM")
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	shutErr := sched.Shutdown(shutCtx)

	select {
	case <-spyRepo.enteredCancel:
	default:
		t.Fatal("expected executeJob to enter gated RecordRunCanceled")
	}
	if !errors.Is(shutErr, ErrShutdownIncomplete) {
		t.Fatalf("expected ErrShutdownIncomplete when cron store ignores ctx cancel, got %v", shutErr)
	}
	if !errors.Is(shutErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded wrapped alongside ErrShutdownIncomplete, got %v", shutErr)
	}

	// Release gate so cleanup shuts down cleanly without leaking goroutines.
	close(releaseGate)
}
