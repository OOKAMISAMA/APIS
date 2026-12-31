package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

// Operational defaults for the scheduled read-only triage scheduler.
const (
	DefaultTickInterval            = 15 * time.Second
	DefaultGCInterval              = 1 * time.Hour
	DefaultHealthyRetention        = 7 * 24 * time.Hour
	DefaultHealthyMaxKeepPerJob    = 50
	DefaultCircuitBreakerThreshold = 5

	// Run status strings persisted to cron_triage_jobs.last_run_status.
	RunStatusCompleted       = "completed"
	RunStatusPartial         = "partial"
	RunStatusFailed          = "failed"
	RunStatusCanceled        = "canceled"
	RunStatusSkippedOverlap  = "skipped_overlap"
	RunStatusSkippedBusy     = "skipped_busy"
	RunStatusDisabledNoNodes = "disabled_no_nodes"

	// RunStatusQueued is returned in TriggerAsync 202 responses when a manual
	// trigger has been accepted by the scheduler but triage_id creation has not
	// finished within the initial wait window (L-08).
	RunStatusQueued store.TriageRunStatus = "queued"

	// Standardized last_error codes.
	LastErrorCircuitBreakerPaused = "circuit_breaker_paused"
	LastErrorAllNodesDeleted      = "all_nodes_deleted"
	LastErrorInvalidSchedule      = "invalid_schedule"

	cancelRunTimeout = 5 * time.Second
	persistTimeout   = 5 * time.Second
	// Must exceed SQLite PRAGMA busy_timeout (5000ms) + CancelRun unwind so a
	// WAL-locked write finishes cleanly after persistCancel() before returning.
	defaultShutdownForceWait = 12 * time.Second
)

// Exported sentinel errors returned by Scheduler operations.
var (
	ErrInvalidConfig      = errors.New("cron: invalid scheduler configuration")
	ErrSchedulerClosed    = errors.New("cron: scheduler closed")
	ErrJobNotFound        = errors.New("cron: cron triage job not found")
	ErrJobNoValidNodes    = errors.New("cron: job has no valid target nodes")
	ErrShutdownIncomplete = errors.New("cron: shutdown incomplete; background goroutines still active")
)

// Notifier consumes cron_triage.alert events non-blockingly.
// *notify.Dispatcher directly satisfies this interface.
type Notifier interface {
	EmitCronTriageAlert(ctx context.Context, payload notify.CronTriageAlertPayload) bool
}

// NodeStateProvider queries live node connectivity states from Hub.
// Both *hub.Hub and triage.CommandDispatcher satisfy this interface.
type NodeStateProvider interface {
	GetNodeState(nodeID string) (hub.NodeState, bool)
}

// AutoHandoffFunc creates or reuses a read-only Workbench handoff session for a
// critical triage run (0 AI inference) and returns the resulting session ID.
type AutoHandoffFunc func(ctx context.Context, triageRunID string) (sessionID string, err error)

// Config configures a read-only Cron Triage Scheduler.
type Config struct {
	Store                store.Store
	Engine               *triage.Engine
	NodeStates           NodeStateProvider
	Notifier             Notifier
	BaseURLResolver      func(ctx context.Context) string
	AutoHandoff          AutoHandoffFunc
	TickInterval         time.Duration
	GCInterval           time.Duration
	HealthyRetention     time.Duration
	HealthyMaxKeepPerJob int
	FailureThreshold     int
	Now                  func() time.Time
	Logger               *slog.Logger
}

// TriggerResult summarizes the outcome of a manual TriggerNow or TriggerAsync call.
type TriggerResult struct {
	TriageID         string                `json:"triage_id,omitempty"`
	Status           store.TriageRunStatus `json:"status,omitempty"`
	Severity         store.TriageSeverity  `json:"severity,omitempty"`
	Skipped          bool                  `json:"skipped"`
	SkipReason       string                `json:"skip_reason,omitempty"`
	HandoffSessionID string                `json:"handoff_session_id,omitempty"`
	HandoffURL       string                `json:"handoff_url,omitempty"`
}

// StatusSnapshot reports live scheduler observability metrics.
type StatusSnapshot struct {
	Running       bool     `json:"running"`
	InFlightCount int      `json:"in_flight_count"`
	InFlightJobs  []string `json:"in_flight_jobs"`
}

type runningJob struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu          sync.Mutex
	triageRunID string
	startedCh   chan struct{}
	startedOnce sync.Once
}

func newRunningJob(cancel context.CancelFunc) *runningJob {
	return &runningJob{
		cancel:    cancel,
		done:      make(chan struct{}),
		startedCh: make(chan struct{}),
	}
}

func (r *runningJob) setTriageRunID(id string) {
	r.mu.Lock()
	r.triageRunID = strings.TrimSpace(id)
	r.mu.Unlock()
	r.startedOnce.Do(func() { close(r.startedCh) })
}

func (r *runningJob) getTriageRunID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.triageRunID
}

// Scheduler polls due enabled cron_triage_jobs, enforces single-flight
// anti-reentrancy, all-offline 0-LLM short-circuiting, low-priority slot
// deferral via triage.Engine, consecutive-failure circuit breaking, optional
// critical-only read-only Handoff, notifications, and hourly healthy-run GC.
type Scheduler struct {
	store                store.Store
	engine               *triage.Engine
	nodeStates           NodeStateProvider
	notifier             Notifier
	baseURLResolver      func(ctx context.Context) string
	autoHandoff          AutoHandoffFunc
	tickInterval         time.Duration
	gcInterval           time.Duration
	healthyRetention     time.Duration
	healthyMaxKeepPerJob int
	failureThreshold     int
	nowFn                func() time.Time
	logger               *slog.Logger

	baseCtx       context.Context
	baseCancel    context.CancelFunc
	persistCtx    context.Context
	persistCancel context.CancelFunc

	shutdownForceWait time.Duration

	stateMu    sync.Mutex
	started    bool
	stopped    bool
	loopCancel context.CancelFunc

	mu         sync.Mutex
	inFlight   map[string]*runningJob
	fencedJobs map[string]int

	wg sync.WaitGroup
}

// NewScheduler constructs a Scheduler after validating required dependencies.
func NewScheduler(cfg Config) (*Scheduler, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new cron scheduler: nil store: %w", ErrInvalidConfig)
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("new cron scheduler: nil triage engine: %w", ErrInvalidConfig)
	}

	tickInterval := cfg.TickInterval
	if tickInterval <= 0 {
		tickInterval = DefaultTickInterval
	}
	gcInterval := cfg.GCInterval
	if gcInterval <= 0 {
		gcInterval = DefaultGCInterval
	}
	healthyRetention := cfg.HealthyRetention
	if healthyRetention <= 0 {
		healthyRetention = DefaultHealthyRetention
	}
	healthyMaxKeep := cfg.HealthyMaxKeepPerJob
	if healthyMaxKeep <= 0 {
		healthyMaxKeep = DefaultHealthyMaxKeepPerJob
	}
	failureThreshold := cfg.FailureThreshold
	if failureThreshold <= 0 {
		failureThreshold = DefaultCircuitBreakerThreshold
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	persistCtx, persistCancel := context.WithCancel(context.Background())

	s := &Scheduler{
		store:                cfg.Store,
		engine:               cfg.Engine,
		nodeStates:           cfg.NodeStates,
		notifier:             cfg.Notifier,
		baseURLResolver:      cfg.BaseURLResolver,
		autoHandoff:          cfg.AutoHandoff,
		tickInterval:         tickInterval,
		gcInterval:           gcInterval,
		healthyRetention:     healthyRetention,
		healthyMaxKeepPerJob: healthyMaxKeep,
		failureThreshold:     failureThreshold,
		nowFn:                nowFn,
		logger:               logger,
		baseCtx:              baseCtx,
		baseCancel:           baseCancel,
		persistCtx:           persistCtx,
		persistCancel:        persistCancel,
		shutdownForceWait:    defaultShutdownForceWait,
		inFlight:             make(map[string]*runningJob),
		fencedJobs:           make(map[string]int),
	}
	if s.autoHandoff == nil {
		s.autoHandoff = s.defaultAutoHandoff
	}
	return s, nil
}

func (s *Scheduler) now() time.Time {
	return s.nowFn().UTC()
}

func (s *Scheduler) isStopped() bool {
	s.stateMu.Lock()
	stopped := s.stopped
	s.stateMu.Unlock()
	return stopped
}

// Start launches the background 15s polling tick and 1h healthy-run GC loop.
// Calling Start more than once is a safe no-op.
func (s *Scheduler) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.stateMu.Lock()
	if s.started || s.stopped {
		s.stateMu.Unlock()
		return
	}
	loopCtx, loopCancel := context.WithCancel(ctx)
	s.loopCancel = loopCancel
	s.started = true
	s.wg.Add(1)
	s.stateMu.Unlock()

	go s.runLoop(loopCtx)
}

// FenceJob prevents any new Tick or TriggerAsync/TriggerNow execution of jobID
// from starting until the returned unfence function is invoked (M-06).
// Callers deleting a job MUST call FenceJob -> CancelJob -> store.Delete -> unfence.
func (s *Scheduler) FenceJob(jobID string) func() {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return func() {}
	}
	s.mu.Lock()
	s.fencedJobs[jobID]++
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.fencedJobs[jobID] <= 1 {
				delete(s.fencedJobs, jobID)
			} else {
				s.fencedJobs[jobID]--
			}
			s.mu.Unlock()
		})
	}
}

func (s *Scheduler) newPersistContext() (context.Context, context.CancelFunc) {
	base := s.persistCtx
	if base == nil {
		base = context.Background()
	}
	return context.WithTimeout(base, persistTimeout)
}

// Shutdown stops the scheduler loop, concurrently cancels all in-flight cron
// triage runs bounded by ctx without holding any lock across I/O, and waits for
// all goroutines to exit cleanly. If ctx expires while any goroutine is still
// blocked in final DB state persistence (e.g., SQLite WAL write lock), Shutdown
// cancels persistCtx to interrupt the blocked DB write and confirms all
// goroutines have exited. Only if a goroutine still refuses to exit (e.g., a
// store ignoring context cancellation) does Shutdown return ErrShutdownIncomplete.
// Safe to call multiple times.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.stateMu.Lock()
	s.stopped = true
	loopCancel := s.loopCancel
	s.stateMu.Unlock()

	if loopCancel != nil {
		loopCancel()
	}
	s.baseCancel()

	// Snapshot in-flight jobs and release s.mu BEFORE canceling remote runs.
	s.mu.Lock()
	active := make([]*runningJob, 0, len(s.inFlight))
	for _, rj := range s.inFlight {
		active = append(active, rj)
	}
	s.mu.Unlock()

	// H-03: Cancel all in-flight runs concurrently under the caller's ctx budget
	// instead of serially waiting up to 5s per job.
	var cancelWG sync.WaitGroup
	for _, rj := range active {
		rj.cancel()
		if runID := rj.getTriageRunID(); runID != "" {
			cancelWG.Add(1)
			go func(id string) {
				defer cancelWG.Done()
				cancelCtx, cancel := context.WithTimeout(ctx, cancelRunTimeout)
				defer cancel()
				_, _ = s.engine.CancelRun(cancelCtx, id)
			}(runID)
		}
	}

	done := make(chan struct{})
	go func() {
		cancelWG.Wait()
		s.wg.Wait()
		close(done)
	}()

	// Phase 1: Wait for natural completion within caller's ctx budget.
	select {
	case <-done:
		if s.persistCancel != nil {
			s.persistCancel()
		}
		return nil
	case <-ctx.Done():
	}

	// Phase 2: Force-cancel persistCtx to interrupt any goroutine blocked on
	// SQLite WAL write lock during final state write-back and confirm exit.
	drainErr := ctx.Err()
	if s.persistCancel != nil {
		s.persistCancel()
	}

	s.mu.Lock()
	for _, rj := range s.inFlight {
		rj.cancel()
	}
	s.mu.Unlock()

	select {
	case <-done:
		return fmt.Errorf("cron scheduler shutdown timed out (blocked persistence interrupted cleanly): %w", drainErr)
	default:
	}

	forceWait := s.shutdownForceWait
	if forceWait <= 0 {
		forceWait = defaultShutdownForceWait
	}
	forceTimer := time.NewTimer(forceWait)
	defer forceTimer.Stop()

	select {
	case <-done:
		return fmt.Errorf("cron scheduler shutdown timed out (blocked persistence interrupted cleanly): %w", drainErr)
	case <-forceTimer.C:
		return fmt.Errorf("cron scheduler goroutines still active after force cancel (%s): %w: %w", forceWait, ErrShutdownIncomplete, drainErr)
	}
}

// Status returns an atomic snapshot of scheduler state and in-flight job IDs.
func (s *Scheduler) Status() StatusSnapshot {
	s.stateMu.Lock()
	running := s.started && !s.stopped
	s.stateMu.Unlock()

	s.mu.Lock()
	ids := make([]string, 0, len(s.inFlight))
	for id := range s.inFlight {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	slices.Sort(ids)
	return StatusSnapshot{
		Running:       running,
		InFlightCount: len(ids),
		InFlightJobs:  ids,
	}
}

func (s *Scheduler) runLoop(loopCtx context.Context) {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("panic recovered in cron scheduler loop",
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()

	tickTicker := time.NewTicker(s.tickInterval)
	defer tickTicker.Stop()
	gcTicker := time.NewTicker(s.gcInterval)
	defer gcTicker.Stop()

	for {
		select {
		case <-loopCtx.Done():
			return
		case <-s.baseCtx.Done():
			return
		case <-tickTicker.C:
			s.safeRunTick(loopCtx)
		case <-gcTicker.C:
			s.safeRunGC(loopCtx)
		}
	}
}

func (s *Scheduler) safeRunTick(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("panic recovered in cron tick",
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	if err := s.Tick(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrSchedulerClosed) {
		s.logger.Warn("cron scheduler tick failed", "err", err)
	}
}

func (s *Scheduler) safeRunGC(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("panic recovered in cron healthy-run GC",
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	deleted, err := s.RunGC(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		s.logger.Warn("cron healthy-run GC failed", "err", err)
		return
	}
	if deleted > 0 {
		s.logger.Info("cron healthy-run GC pruned aged/excess healthy records", "deleted", deleted)
	}
}

// RunGC deletes aged (> 7d) and over-quota (> 50 per job) healthy cron_triage
// runs while strictly preserving all warning, critical, running, and
// handoff-linked runs.
func (s *Scheduler) RunGC(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	olderThan := s.now().Add(-s.healthyRetention)
	return s.store.Triage().PruneHealthyCronRuns(ctx, olderThan, s.healthyMaxKeepPerJob)
}

// Tick executes one polling pass scanning enabled cron_triage_jobs whose
// next_run_at <= now. Next run times are always advanced from Next(now) so
// server downtime never triggers catch-up storms.
func (s *Scheduler) Tick(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.isStopped() || s.baseCtx.Err() != nil {
		return ErrSchedulerClosed
	}

	now := s.now()
	dueJobs, err := s.store.CronJobs().ListDue(ctx, now)
	if err != nil {
		return fmt.Errorf("list due cron jobs: %w", err)
	}

	for _, job := range dueJobs {
		if job == nil || !job.Enabled {
			continue
		}
		if ctx.Err() != nil || s.isStopped() {
			return ctx.Err()
		}
		s.dispatchDueJob(ctx, job, now)
	}
	return nil
}

type startJobOutcome int

const (
	startJobStarted startJobOutcome = iota
	startJobOverlap
	startJobFenced
	startJobNotFound
	startJobDisabled
	startJobClosed
)

// tryStartJob atomically checks stop/fence/single-flight state, claims an
// in-flight slot, and re-verifies live DB presence (and enabled status when
// requireEnabled is true) before allowing any execution to begin (M-06).
// On startJobStarted, the caller owns s.wg.Done() and s.finishRunningJob(jobID, rj).
func (s *Scheduler) tryStartJob(
	ctx context.Context,
	jobID string,
	requireEnabled bool,
	parentCtx context.Context,
) (freshJob *store.CronTriageJob, rj *runningJob, jobCtx context.Context, outcome startJobOutcome, err error) {
	s.mu.Lock()
	if s.isStopped() || s.baseCtx.Err() != nil {
		s.mu.Unlock()
		return nil, nil, nil, startJobClosed, ErrSchedulerClosed
	}
	if s.fencedJobs[jobID] > 0 {
		s.mu.Unlock()
		return nil, nil, nil, startJobFenced, ErrJobNotFound
	}
	if _, active := s.inFlight[jobID]; active {
		s.mu.Unlock()
		return nil, nil, nil, startJobOverlap, nil
	}
	jCtx, jCancel := context.WithCancel(parentCtx)
	rj = newRunningJob(jCancel)
	s.inFlight[jobID] = rj
	s.wg.Add(1)
	s.mu.Unlock()

	// Re-verify live DB row after registering inFlight so concurrent DELETE +
	// FenceJob -> CancelJob -> Delete cannot race past us.
	dbJob, dbErr := s.store.CronJobs().GetByID(ctx, jobID)
	if dbErr != nil {
		s.finishRunningJob(jobID, rj)
		s.wg.Done()
		if errors.Is(dbErr, store.ErrNotFound) {
			return nil, nil, nil, startJobNotFound, ErrJobNotFound
		}
		return nil, nil, nil, startJobNotFound, fmt.Errorf("load cron job %q: %w", jobID, dbErr)
	}
	if jCtx.Err() != nil {
		s.finishRunningJob(jobID, rj)
		s.wg.Done()
		return nil, nil, nil, startJobFenced, ErrJobNotFound
	}
	if requireEnabled && !dbJob.Enabled {
		s.finishRunningJob(jobID, rj)
		s.wg.Done()
		return nil, nil, nil, startJobDisabled, nil
	}

	// Re-check fence after DB read before launching work.
	s.mu.Lock()
	fenced := s.fencedJobs[jobID] > 0 || s.isStopped()
	s.mu.Unlock()
	if fenced {
		s.finishRunningJob(jobID, rj)
		s.wg.Done()
		if s.isStopped() {
			return nil, nil, nil, startJobClosed, ErrSchedulerClosed
		}
		return nil, nil, nil, startJobFenced, ErrJobNotFound
	}

	return dbJob, rj, jCtx, startJobStarted, nil
}

func (s *Scheduler) dispatchDueJob(ctx context.Context, job *store.CronTriageJob, now time.Time) {
	sched, err := ParseScheduleAt(job.CronExpr, job.Timezone, now)
	if err != nil {
		if derr := s.store.CronJobs().DisableJobWithError(ctx, job.ID, RunStatusFailed, LastErrorInvalidSchedule, now); derr != nil && !errors.Is(derr, store.ErrNotFound) {
			s.logger.Warn("failed to disable cron job with invalid schedule", "job_id", job.ID, "err", derr)
		}
		s.logger.Warn("disabled cron job with invalid schedule", "job_id", job.ID, "err", err)
		// L-05: Emit critical alert instead of silently disabling on runtime reparse failure.
		s.safeEmitAlert(ctx, notify.CronTriageAlertPayload{
			CronJobID:      job.ID,
			CronJobName:    job.Name,
			Severity:       string(store.TriageSeverityCritical),
			SummaryPreview: fmt.Sprintf("定时巡检任务「%s」的 Cron 调度配置运行时校验失败（%v），已自动暂停，请检查表达式或时区后重新启用。", job.Name, err),
			Reason:         LastErrorInvalidSchedule,
		})
		return
	}

	// Always advance next_run_at from current `now` (never catch up missed historical slots).
	nextRun := sched.Next(now).UTC()

	freshJob, rj, jobCtx, outcome, startErr := s.tryStartJob(ctx, job.ID, true, s.baseCtx)
	switch outcome {
	case startJobOverlap:
		// H-02: Field-level atomic skip update — NEVER clobbers consecutive_failures/last_run_id/last_severity/last_error.
		if updateErr := s.store.CronJobs().RecordSkippedRun(ctx, job.ID, RunStatusSkippedOverlap, &nextRun, now); updateErr != nil && !errors.Is(updateErr, store.ErrNotFound) {
			s.logger.Warn("failed to persist skipped_overlap state", "job_id", job.ID, "err", updateErr)
		}
		return
	case startJobStarted:
	default:
		if startErr != nil && !errors.Is(startErr, ErrJobNotFound) && !errors.Is(startErr, ErrSchedulerClosed) {
			s.logger.Warn("failed to start due cron job", "job_id", job.ID, "err", startErr)
		}
		return
	}

	// H-02: Persist advanced next_run_at via field-level atomic AdvanceNextRun
	// so concurrent completion/failure/edit writes are never overwritten.
	if advErr := s.store.CronJobs().AdvanceNextRun(ctx, freshJob.ID, nextRun, now); advErr != nil {
		s.finishRunningJob(freshJob.ID, rj)
		s.wg.Done()
		if !errors.Is(advErr, store.ErrNotFound) && !errors.Is(advErr, store.ErrConflict) {
			s.logger.Warn("failed to advance cron next_run_at", "job_id", freshJob.ID, "err", advErr)
		}
		return
	}

	jobCopy := *freshJob
	jobCopy.NextRunAt = &nextRun

	go func() {
		defer s.wg.Done()
		_, _ = s.executeJob(jobCtx, &jobCopy, rj)
	}()
}

// TriggerNow executes a single read-only cron triage run synchronously for jobID,
// honoring single-flight anti-reentrancy, all-offline 0-LLM short-circuiting,
// L1 hard lock, and low-priority slot deferral without mutating next_run_at.
func (s *Scheduler) TriggerNow(ctx context.Context, jobID string) (*TriggerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.isStopped() || s.baseCtx.Err() != nil {
		return nil, ErrSchedulerClosed
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, ErrJobNotFound
	}

	freshJob, rj, jobCtx, outcome, err := s.tryStartJob(ctx, jobID, false, ctx)
	switch outcome {
	case startJobOverlap:
		return &TriggerResult{
			Skipped:    true,
			SkipReason: RunStatusSkippedOverlap,
		}, nil
	case startJobStarted:
	default:
		return nil, err
	}

	stopBaseWatch := context.AfterFunc(s.baseCtx, rj.cancel)
	defer func() {
		stopBaseWatch()
		s.wg.Done()
	}()

	return s.executeJob(jobCtx, freshJob, rj)
}

// TriggerAsync launches a single manual read-only cron triage run asynchronously
// and waits briefly until either a triage_id is created, the run finishes early
// (e.g., all-offline short-circuit / skipped_busy), or ctx expires.
func (s *Scheduler) TriggerAsync(ctx context.Context, jobID string) (*TriggerResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.isStopped() || s.baseCtx.Err() != nil {
		return nil, ErrSchedulerClosed
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, ErrJobNotFound
	}

	freshJob, rj, jobCtx, outcome, err := s.tryStartJob(ctx, jobID, false, s.baseCtx)
	switch outcome {
	case startJobOverlap:
		return &TriggerResult{
			Skipped:    true,
			SkipReason: RunStatusSkippedOverlap,
		}, nil
	case startJobStarted:
	default:
		return nil, err
	}

	type asyncOutcome struct {
		res *TriggerResult
		err error
	}
	outcomeCh := make(chan asyncOutcome, 1)
	jobCopy := *freshJob

	go func() {
		defer s.wg.Done()
		res, runErr := s.executeJob(jobCtx, &jobCopy, rj)
		outcomeCh <- asyncOutcome{res: res, err: runErr}
	}()

	select {
	case out := <-outcomeCh:
		return out.res, out.err
	case <-rj.startedCh:
		return &TriggerResult{
			TriageID: rj.getTriageRunID(),
			Status:   store.TriageRunStatusRunning,
		}, nil
	case <-ctx.Done():
		// L-08: If triage_id was already bound before wait expiry, return running
		// with deterministic triage_id; otherwise explicitly report status="queued".
		if tid := rj.getTriageRunID(); tid != "" {
			return &TriggerResult{
				TriageID: tid,
				Status:   store.TriageRunStatusRunning,
			}, nil
		}
		return &TriggerResult{
			Status: RunStatusQueued,
		}, nil
	}
}

// CancelJob terminates any in-flight cron triage run for jobID (used when
// deleting or disabling a job). Strictly performs all Engine/Hub/DB I/O outside
// internal mutexes. Returns true if an in-flight job was found and signaled.
func (s *Scheduler) CancelJob(jobID string) bool {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}

	s.mu.Lock()
	rj := s.inFlight[jobID]
	s.mu.Unlock()
	if rj == nil {
		return false
	}

	rj.cancel()
	if runID := rj.getTriageRunID(); runID != "" {
		cancelCtx, cancel := context.WithTimeout(context.Background(), cancelRunTimeout)
		_, _ = s.engine.CancelRun(cancelCtx, runID)
		cancel()
	}

	waitTimer := time.NewTimer(cancelRunTimeout)
	defer waitTimer.Stop()
	select {
	case <-rj.done:
	case <-waitTimer.C:
	}
	return true
}

func (s *Scheduler) finishRunningJob(jobID string, rj *runningJob) {
	if rj == nil {
		return
	}
	rj.cancel()
	s.mu.Lock()
	if s.inFlight[jobID] == rj {
		delete(s.inFlight, jobID)
	}
	s.mu.Unlock()
	close(rj.done)
}

func (s *Scheduler) executeJob(ctx context.Context, job *store.CronTriageJob, rj *runningJob) (res *TriggerResult, retErr error) {
	defer s.finishRunningJob(job.ID, rj)
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("panic recovered while executing cron triage job",
				"job_id", job.ID,
				"panic", r,
				"stack", string(debug.Stack()),
			)
			// L-06: Route recovered panics through handleJobFailure so consecutive
			// failures increment and circuit breaker protection triggers.
			errMsg := fmt.Sprintf("cron job %q internal panic recovered: %v", job.ID, r)
			res = s.handleJobFailure(job, rj.getTriageRunID(), nil, errMsg)
			retErr = nil
		}
	}()

	// 1. Validate live target nodes from DB (filter out deleted nodes).
	validNodes, validNodeIDs, validNodeNames, err := s.resolveValidNodes(ctx, job.NodeIDs())
	if err != nil {
		if ctx.Err() != nil {
			s.recordCanceled(job, "", s.now())
			return &TriggerResult{Status: store.TriageRunStatusCanceled}, nil
		}
		return s.handleJobFailure(job, "", validNodeNames, fmt.Sprintf("resolve target nodes: %v", err)), nil
	}
	if len(validNodes) == 0 {
		now := s.now()
		pCtx, pCancel := s.newPersistContext()
		_ = s.store.CronJobs().DisableJobWithError(pCtx, job.ID, RunStatusDisabledNoNodes, LastErrorAllNodesDeleted, now)
		pCancel()
		return &TriggerResult{
			Skipped:    true,
			SkipReason: LastErrorAllNodesDeleted,
		}, ErrJobNoValidNodes
	}

	// 2. All-Offline Short-Circuit: if every valid node is offline or relay_lost,
	// perform 0 LLM calls, persist a complete critical cron_triage run, reset
	// consecutive_failures, optionally perform critical auto-handoff, and notify.
	onlineCount, offlineLines := s.inspectNodeAvailability(validNodes)
	if onlineCount == 0 {
		return s.handleAllOfflineShortCircuit(ctx, job, validNodeIDs, validNodeNames, offlineLines)
	}

	// 3. Keep only currently enabled Ops Skills so disabling a skill later does
	// not trip the cron failure circuit breaker.
	skillSlugs := s.filterEnabledSkillSlugs(ctx, job.SkillSlugs())

	// 4. Delegate execution to triage.Engine (Single Source of Truth for
	// TryAcquireCron low-priority slot reservation and L1-only AST hard lock).
	runRes, runErr := s.engine.Run(ctx, triage.RunRequest{
		Origin:     triage.OriginCronTriage,
		CronJobID:  job.ID,
		ActorLabel: "cron:" + job.Name,
		NodeIDs:    validNodeIDs,
		SkillSlugs: skillSlugs,
		Objective:  job.Objective,
		MaxSteps:   job.MaxSteps,
		TimeoutSec: job.TimeoutSec,
		OnRunStarted: func(triageID string) {
			rj.setTriageRunID(triageID)
		},
	})

	if runErr != nil {
		if errors.Is(runErr, triage.ErrCronConcurrencyDeferred) {
			s.recordSkippedBusy(job, s.now())
			return &TriggerResult{
				Skipped:    true,
				SkipReason: RunStatusSkippedBusy,
			}, nil
		}
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, triage.ErrEngineClosed) || ctx.Err() != nil {
			s.recordCanceled(job, rj.getTriageRunID(), s.now())
			return &TriggerResult{
				TriageID: rj.getTriageRunID(),
				Status:   store.TriageRunStatusCanceled,
			}, nil
		}
		return s.handleJobFailure(job, rj.getTriageRunID(), validNodeNames, runErr.Error()), nil
	}

	if runRes == nil {
		return s.handleJobFailure(job, rj.getTriageRunID(), validNodeNames, "empty triage result"), nil
	}

	switch runRes.Status {
	case store.TriageRunStatusCompleted, store.TriageRunStatusPartial:
		sev := runRes.Severity
		if !sev.IsNonEmptyValid() {
			sev = store.TriageSeverityWarning
		}
		now := s.now()
		pCtx, pCancel := s.newPersistContext()
		updateErr := s.store.CronJobs().RecordRunCompleted(pCtx, job.ID, runRes.TriageID, string(runRes.Status), string(sev), now, nil)
		pCancel()
		if updateErr != nil && !errors.Is(updateErr, store.ErrNotFound) {
			s.logger.Warn("failed to update cron job state after completion", "job_id", job.ID, "err", updateErr)
		}

		handoffSessionID, handoffURL := s.maybeAutoHandoff(ctx, job, runRes.TriageID, sev)
		if shouldNotify(job.NotifyMinSeverity, sev) {
			s.safeEmitAlert(ctx, notify.CronTriageAlertPayload{
				TriageID:       runRes.TriageID,
				CronJobID:      job.ID,
				CronJobName:    job.Name,
				Severity:       string(sev),
				NodeNames:      validNodeNames,
				SummaryPreview: runRes.SummaryMarkdown,
				HandoffURL:     handoffURL,
				TriageURL:      s.buildTriageURL(ctx, runRes.TriageID),
			})
		}

		return &TriggerResult{
			TriageID:         runRes.TriageID,
			Status:           runRes.Status,
			Severity:         sev,
			HandoffSessionID: handoffSessionID,
			HandoffURL:       handoffURL,
		}, nil

	case store.TriageRunStatusCanceled:
		s.recordCanceled(job, runRes.TriageID, s.now())
		return &TriggerResult{
			TriageID: runRes.TriageID,
			Status:   store.TriageRunStatusCanceled,
		}, nil

	default:
		errMsg := strings.TrimSpace(runRes.ErrorMessage)
		if errMsg == "" {
			errMsg = "triage_run_failed"
		}
		return s.handleJobFailure(job, runRes.TriageID, validNodeNames, errMsg), nil
	}
}

func (s *Scheduler) resolveValidNodes(ctx context.Context, rawNodeIDs []string) ([]*store.Node, []string, []string, error) {
	if len(rawNodeIDs) == 0 {
		return nil, nil, nil, nil
	}
	nodes, err := s.store.Nodes().ListByIDs(ctx, rawNodeIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	byID := make(map[string]*store.Node, len(nodes))
	for _, n := range nodes {
		if n != nil {
			byID[n.ID] = n
		}
	}

	seen := make(map[string]struct{}, len(rawNodeIDs))
	validNodes := make([]*store.Node, 0, len(rawNodeIDs))
	validIDs := make([]string, 0, len(rawNodeIDs))
	validNames := make([]string, 0, len(rawNodeIDs))
	for _, raw := range rawNodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		n, ok := byID[id]
		if !ok {
			continue
		}
		validNodes = append(validNodes, n)
		validIDs = append(validIDs, n.ID)
		name := strings.TrimSpace(n.Name)
		if name == "" {
			name = n.ID
		}
		validNames = append(validNames, name)
	}
	return validNodes, validIDs, validNames, nil
}

func (s *Scheduler) inspectNodeAvailability(nodes []*store.Node) (onlineCount int, offlineDetails []string) {
	for _, n := range nodes {
		status := n.Status
		viaRelay := ""
		if n.ViaRelayNodeID != nil {
			viaRelay = strings.TrimSpace(*n.ViaRelayNodeID)
		}
		if s.nodeStates != nil {
			if live, ok := s.nodeStates.GetNodeState(n.ID); ok {
				status = live.Status
				if live.ViaRelayNodeID != "" {
					viaRelay = live.ViaRelayNodeID
				}
			}
		}
		if status == store.NodeStatusOnline {
			onlineCount++
			continue
		}
		name := strings.TrimSpace(n.Name)
		if name == "" {
			name = n.ID
		}
		line := fmt.Sprintf("- 节点 `%s`（%s）：当前状态 `%s`", n.ID, name, status)
		if viaRelay != "" {
			line += fmt.Sprintf("（中继节点 `%s`）", viaRelay)
		}
		offlineDetails = append(offlineDetails, line)
	}
	return onlineCount, offlineDetails
}

func (s *Scheduler) handleAllOfflineShortCircuit(
	ctx context.Context,
	job *store.CronTriageJob,
	validNodeIDs []string,
	validNodeNames []string,
	offlineLines []string,
) (*TriggerResult, error) {
	now := s.now()
	triageID, err := newTriageRunID()
	if err != nil {
		return nil, fmt.Errorf("generate offline triage run id: %w", err)
	}
	nodeIDsRaw, err := json.Marshal(validNodeIDs)
	if err != nil {
		return nil, fmt.Errorf("marshal offline node_ids: %w", err)
	}

	var b strings.Builder
	b.WriteString("### 定时巡检短路告警：全部目标节点离线\n\n")
	b.WriteString("本轮巡检触发前检测到所有目标节点均处于离线或中继失联状态，已触发 **全离线短路保护（0 次 LLM 调用）**，未发起模型推理：\n\n")
	for _, line := range offlineLines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString("\n请优先检查节点网络连通性、Agent 进程状态及中继链路健康度。")
	summary := b.String()

	finishedAt := now
	runRec := &store.TriageRun{
		ID:                   triageID,
		OriginKind:           store.TriageOriginCron,
		ActorLabel:           "cron:" + job.Name,
		CronJobID:            job.ID,
		Severity:             store.TriageSeverityCritical,
		NodeIDsJSON:          string(nodeIDsRaw),
		SkillSlugsJSON:       job.SkillSlugsJSON,
		Objective:            job.Objective,
		Status:               store.TriageRunStatusCompleted,
		StepsUsed:            0,
		MaxSteps:             job.MaxSteps,
		SummaryMarkdown:      summary,
		SuggestedActionsJSON: "[]",
		DurationMS:           0,
		StartedAt:            now,
		FinishedAt:           &finishedAt,
		CreatedAt:            now,
	}

	pCtx, pCancel := s.newPersistContext()
	createErr := s.store.Triage().CreateRun(pCtx, runRec)
	pCancel()
	if createErr != nil {
		return nil, fmt.Errorf("persist all-offline cron triage run: %w", createErr)
	}

	// All-offline short-circuit is a valid completed critical finding, NOT a model
	// failure: atomically reset consecutive_failures to 0 via RecordRunCompleted.
	uCtx, uCancel := s.newPersistContext()
	updateErr := s.store.CronJobs().RecordRunCompleted(uCtx, job.ID, triageID, RunStatusCompleted, string(store.TriageSeverityCritical), finishedAt, nil)
	uCancel()
	if updateErr != nil && !errors.Is(updateErr, store.ErrNotFound) {
		s.logger.Warn("failed to update cron job state after all-offline short-circuit", "job_id", job.ID, "err", updateErr)
	}

	handoffSessionID, handoffURL := s.maybeAutoHandoff(ctx, job, triageID, store.TriageSeverityCritical)

	if shouldNotify(job.NotifyMinSeverity, store.TriageSeverityCritical) {
		s.safeEmitAlert(ctx, notify.CronTriageAlertPayload{
			TriageID:       triageID,
			CronJobID:      job.ID,
			CronJobName:    job.Name,
			Severity:       string(store.TriageSeverityCritical),
			NodeNames:      validNodeNames,
			SummaryPreview: summary,
			HandoffURL:     handoffURL,
			TriageURL:      s.buildTriageURL(ctx, triageID),
			Reason:         "all_target_nodes_offline",
		})
	}

	return &TriggerResult{
		TriageID:         triageID,
		Status:           store.TriageRunStatusCompleted,
		Severity:         store.TriageSeverityCritical,
		HandoffSessionID: handoffSessionID,
		HandoffURL:       handoffURL,
	}, nil
}

func (s *Scheduler) filterEnabledSkillSlugs(ctx context.Context, slugs []string) []string {
	if len(slugs) == 0 || s.store.Skills() == nil {
		return nil
	}
	out := make([]string, 0, len(slugs))
	for _, slug := range slugs {
		sk, err := s.store.Skills().GetBySlug(ctx, slug)
		if err != nil || sk == nil || !sk.Enabled {
			s.logger.Warn("cron job references unavailable/disabled skill; skipping", "slug", slug)
			continue
		}
		out = append(out, sk.Slug)
	}
	return out
}

func (s *Scheduler) recordSkippedBusy(job *store.CronTriageJob, now time.Time) {
	pCtx, pCancel := s.newPersistContext()
	defer pCancel()
	// H-02: Field-level atomic skip update — never touches consecutive_failures/last_run_id/last_severity/last_error.
	_ = s.store.CronJobs().RecordSkippedRun(pCtx, job.ID, RunStatusSkippedBusy, nil, now)
}

func (s *Scheduler) recordCanceled(job *store.CronTriageJob, triageID string, now time.Time) {
	pCtx, pCancel := s.newPersistContext()
	defer pCancel()
	// H-02: Field-level atomic cancel update — never touches consecutive_failures or enabled.
	_ = s.store.CronJobs().RecordRunCanceled(pCtx, job.ID, triageID, now)
}

func (s *Scheduler) handleJobFailure(job *store.CronTriageJob, triageID string, nodeNames []string, errMsg string) *TriggerResult {
	now := s.now()
	pCtx, pCancel := s.newPersistContext()
	defer pCancel()

	// H-02: Single atomic SQL transaction increments consecutive_failures and trips
	// the circuit breaker (enabled=0, last_error='circuit_breaker_paused') when threshold is hit.
	failures, tripped, updateErr := s.store.CronJobs().RecordRunFailureAndMaybeBreak(
		pCtx,
		job.ID,
		triageID,
		errMsg,
		now,
		nil,
		s.failureThreshold,
	)
	if updateErr != nil {
		if !errors.Is(updateErr, store.ErrNotFound) {
			s.logger.Warn("failed to persist cron job failure state", "job_id", job.ID, "err", updateErr)
		}
		return &TriggerResult{
			TriageID: triageID,
			Status:   store.TriageRunStatusFailed,
		}
	}

	if tripped {
		s.safeEmitAlert(pCtx, notify.CronTriageAlertPayload{
			TriageID:             triageID,
			CronJobID:            job.ID,
			CronJobName:          job.Name,
			Severity:             string(store.TriageSeverityCritical),
			NodeNames:            nodeNames,
			SummaryPreview:       fmt.Sprintf("定时巡检任务「%s」已连续失败 %d 次（最近错误：%s），已触发熔断自动暂停，请排查模型或环境配置后手动重新启用。", job.Name, failures, strings.TrimSpace(errMsg)),
			TriageURL:            s.buildTriageURL(pCtx, triageID),
			CircuitBreakerPaused: true,
			Reason:               LastErrorCircuitBreakerPaused,
		})
	}

	return &TriggerResult{
		TriageID: triageID,
		Status:   store.TriageRunStatusFailed,
	}
}

func (s *Scheduler) maybeAutoHandoff(
	ctx context.Context,
	job *store.CronTriageJob,
	triageID string,
	sev store.TriageSeverity,
) (sessionID string, handoffURL string) {
	if !job.AutoHandoffOnCritical || sev != store.TriageSeverityCritical || strings.TrimSpace(triageID) == "" {
		return "", ""
	}
	if s.autoHandoff == nil {
		return "", ""
	}
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("auto handoff panic recovered: %v", r)
				s.logger.Error("panic recovered in cron auto handoff",
					"job_id", job.ID,
					"triage_id", triageID,
					"panic", r,
					"stack", string(debug.Stack()),
				)
			}
		}()
		hCtx, hCancel := s.newPersistContext()
		defer hCancel()
		sessionID, err = s.autoHandoff(hCtx, triageID)
	}()
	if err != nil {
		s.logger.Warn("critical auto-handoff failed", "job_id", job.ID, "triage_id", triageID, "err", err)
		return "", ""
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", ""
	}
	return sessionID, s.buildHandoffURL(ctx, sessionID)
}

// defaultAutoHandoff atomically pre-populates a read-only Workbench session via
// store.Triage().HandoffRun with an isomorphic kind:"triage_handoff" system
// message (strictly 0 AI inference).
func (s *Scheduler) defaultAutoHandoff(ctx context.Context, triageRunID string) (string, error) {
	res, err := s.store.Triage().HandoffRun(ctx, store.TriageHandoffParams{
		TriageRunID:     triageRunID,
		ForceNew:        false,
		MaxSessionNodes: triage.DefaultMaxHandoffSessionNodes,
		BuildPayload:    triage.NewHandoffPayloadBuilder(s.now()),
	})
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", nil
	}
	return res.SessionID, nil
}

func (s *Scheduler) safeEmitAlert(ctx context.Context, payload notify.CronTriageAlertPayload) {
	if s.notifier == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("panic recovered in cron alert notifier",
				"cron_job_id", payload.CronJobID,
				"triage_id", payload.TriageID,
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	_ = s.notifier.EmitCronTriageAlert(ctx, payload)
}

func (s *Scheduler) buildTriageURL(ctx context.Context, triageID string) string {
	triageID = strings.TrimSpace(triageID)
	if triageID == "" {
		return ""
	}
	base := s.resolveBaseURL(ctx)
	if base == "" {
		return ""
	}
	return base + "/audit?tab=triage&run=" + url.QueryEscape(triageID)
}

func (s *Scheduler) buildHandoffURL(ctx context.Context, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	base := s.resolveBaseURL(ctx)
	if base == "" {
		return ""
	}
	return base + "/workbench?session=" + url.QueryEscape(sessionID)
}

func (s *Scheduler) resolveBaseURL(ctx context.Context) string {
	if s.baseURLResolver == nil {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(s.baseURLResolver(ctx)), "/")
	return notify.SanitizeDeepLink(base)
}

func shouldNotify(minSev store.CronNotifyMinSeverity, actual store.TriageSeverity) bool {
	switch actual {
	case store.TriageSeverityCritical:
		return minSev == store.CronNotifyMinWarning || minSev == store.CronNotifyMinCritical
	case store.TriageSeverityWarning:
		return minSev == store.CronNotifyMinWarning
	default:
		// healthy and empty severities are always silent.
		return false
	}
}

func newTriageRunID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return store.TriageRunIDPrefix + hex.EncodeToString(buf[:]), nil
}
