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

	// Standardized last_error codes.
	LastErrorCircuitBreakerPaused = "circuit_breaker_paused"
	LastErrorAllNodesDeleted      = "all_nodes_deleted"
	LastErrorInvalidSchedule      = "invalid_schedule"

	cancelRunTimeout = 5 * time.Second
	persistTimeout   = 5 * time.Second
)

// Exported sentinel errors returned by Scheduler operations.
var (
	ErrInvalidConfig   = errors.New("cron: invalid scheduler configuration")
	ErrSchedulerClosed = errors.New("cron: scheduler closed")
	ErrJobNotFound     = errors.New("cron: cron triage job not found")
	ErrJobNoValidNodes = errors.New("cron: job has no valid target nodes")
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

	baseCtx    context.Context
	baseCancel context.CancelFunc

	stateMu    sync.Mutex
	started    bool
	stopped    bool
	loopCancel context.CancelFunc

	mu       sync.Mutex
	inFlight map[string]*runningJob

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
		inFlight:             make(map[string]*runningJob),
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

// Shutdown stops the scheduler loop, cancels all in-flight cron triage runs
// without holding any lock across I/O, and waits for all goroutines to exit
// cleanly or until ctx expires. Safe to call multiple times.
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

	for _, rj := range active {
		rj.cancel()
		if runID := rj.getTriageRunID(); runID != "" {
			cancelCtx, cancel := context.WithTimeout(context.Background(), cancelRunTimeout)
			_, _ = s.engine.CancelRun(cancelCtx, runID)
			cancel()
		}
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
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

func (s *Scheduler) dispatchDueJob(ctx context.Context, job *store.CronTriageJob, now time.Time) {
	sched, err := ParseScheduleAt(job.CronExpr, job.Timezone, now)
	if err != nil {
		disabled := false
		_, _ = s.store.CronJobs().UpdateRunState(ctx, job.ID, store.CronJobRunStateUpdate{
			Enabled:             &disabled,
			ConsecutiveFailures: job.ConsecutiveFailures,
			LastRunID:           job.LastRunID,
			LastRunStatus:       RunStatusFailed,
			LastSeverity:        job.LastSeverity,
			LastError:           LastErrorInvalidSchedule,
			NextRunAt:           nil,
			UpdateNextRunAt:     true,
			UpdatedAt:           now,
		})
		s.logger.Warn("disabled cron job with invalid schedule", "job_id", job.ID, "err", err)
		return
	}

	// Always advance next_run_at from current `now` (never catch up missed historical slots).
	nextRun := sched.Next(now).UTC()

	// Single-flight anti-reentrancy check under short mutex.
	s.mu.Lock()
	if s.isStopped() {
		s.mu.Unlock()
		return
	}
	if _, active := s.inFlight[job.ID]; active {
		s.mu.Unlock()
		_, updateErr := s.store.CronJobs().UpdateRunState(ctx, job.ID, store.CronJobRunStateUpdate{
			ConsecutiveFailures: job.ConsecutiveFailures,
			LastRunID:           job.LastRunID,
			LastRunStatus:       RunStatusSkippedOverlap,
			LastSeverity:        job.LastSeverity,
			LastError:           job.LastError,
			NextRunAt:           &nextRun,
			UpdateNextRunAt:     true,
			UpdatedAt:           now,
		})
		if updateErr != nil && !errors.Is(updateErr, store.ErrNotFound) {
			s.logger.Warn("failed to persist skipped_overlap state", "job_id", job.ID, "err", updateErr)
		}
		return
	}

	jobCtx, jobCancel := context.WithCancel(s.baseCtx)
	rj := newRunningJob(jobCancel)
	s.inFlight[job.ID] = rj
	s.wg.Add(1)
	s.mu.Unlock()

	// Persist advanced next_run_at immediately before launching background execution
	// so subsequent 15s ticks within the same period do not re-trigger this job.
	if _, updateErr := s.store.CronJobs().UpdateRunState(ctx, job.ID, store.CronJobRunStateUpdate{
		ConsecutiveFailures: job.ConsecutiveFailures,
		LastRunID:           job.LastRunID,
		LastRunStatus:       job.LastRunStatus,
		LastSeverity:        job.LastSeverity,
		LastError:           job.LastError,
		NextRunAt:           &nextRun,
		UpdateNextRunAt:     true,
		UpdatedAt:           now,
	}); updateErr != nil {
		s.finishRunningJob(job.ID, rj)
		s.wg.Done()
		if !errors.Is(updateErr, store.ErrNotFound) {
			s.logger.Warn("failed to advance cron next_run_at", "job_id", job.ID, "err", updateErr)
		}
		return
	}

	jobCopy := *job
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

	job, err := s.store.CronJobs().GetByID(ctx, jobID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrJobNotFound
		}
		return nil, fmt.Errorf("load cron job %q: %w", jobID, err)
	}

	s.mu.Lock()
	if s.isStopped() {
		s.mu.Unlock()
		return nil, ErrSchedulerClosed
	}
	if _, active := s.inFlight[job.ID]; active {
		s.mu.Unlock()
		return &TriggerResult{
			Skipped:    true,
			SkipReason: RunStatusSkippedOverlap,
		}, nil
	}
	jobCtx, jobCancel := context.WithCancel(ctx)
	stopBaseWatch := context.AfterFunc(s.baseCtx, jobCancel)
	rj := newRunningJob(jobCancel)
	s.inFlight[job.ID] = rj
	s.wg.Add(1)
	s.mu.Unlock()

	defer func() {
		stopBaseWatch()
		s.wg.Done()
	}()

	return s.executeJob(jobCtx, job, rj)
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

	job, err := s.store.CronJobs().GetByID(ctx, jobID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrJobNotFound
		}
		return nil, fmt.Errorf("load cron job %q: %w", jobID, err)
	}

	s.mu.Lock()
	if s.isStopped() {
		s.mu.Unlock()
		return nil, ErrSchedulerClosed
	}
	if _, active := s.inFlight[job.ID]; active {
		s.mu.Unlock()
		return &TriggerResult{
			Skipped:    true,
			SkipReason: RunStatusSkippedOverlap,
		}, nil
	}
	jobCtx, jobCancel := context.WithCancel(s.baseCtx)
	rj := newRunningJob(jobCancel)
	s.inFlight[job.ID] = rj
	s.wg.Add(1)
	s.mu.Unlock()

	type asyncOutcome struct {
		res *TriggerResult
		err error
	}
	outcomeCh := make(chan asyncOutcome, 1)
	jobCopy := *job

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
		return &TriggerResult{
			TriageID: rj.getTriageRunID(),
			Status:   store.TriageRunStatusRunning,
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
			retErr = fmt.Errorf("cron job %q internal panic recovered: %v", job.ID, r)
			res = nil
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
		disabled := false
		pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
		_, _ = s.store.CronJobs().UpdateRunState(pCtx, job.ID, store.CronJobRunStateUpdate{
			Enabled:             &disabled,
			ConsecutiveFailures: job.ConsecutiveFailures,
			LastRunID:           job.LastRunID,
			LastRunStatus:       RunStatusDisabledNoNodes,
			LastSeverity:        job.LastSeverity,
			LastError:           LastErrorAllNodesDeleted,
			UpdatedAt:           now,
		})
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
		pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
		_, updateErr := s.store.CronJobs().UpdateRunState(pCtx, job.ID, store.CronJobRunStateUpdate{
			ConsecutiveFailures: 0,
			LastRunID:           runRes.TriageID,
			LastRunStatus:       string(runRes.Status),
			LastSeverity:        string(sev),
			LastError:           "",
			LastRunAt:           &now,
			UpdatedAt:           now,
		})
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

	pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	createErr := s.store.Triage().CreateRun(pCtx, runRec)
	pCancel()
	if createErr != nil {
		return nil, fmt.Errorf("persist all-offline cron triage run: %w", createErr)
	}

	// All-offline short-circuit is a valid completed critical finding, NOT a model
	// failure: reset consecutive_failures to 0.
	uCtx, uCancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	_, updateErr := s.store.CronJobs().UpdateRunState(uCtx, job.ID, store.CronJobRunStateUpdate{
		ConsecutiveFailures: 0,
		LastRunID:           triageID,
		LastRunStatus:       RunStatusCompleted,
		LastSeverity:        string(store.TriageSeverityCritical),
		LastError:           "",
		LastRunAt:           &finishedAt,
		UpdatedAt:           finishedAt,
	})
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
	pCtx, pCancel := context.WithTimeout(context.Background(), persistTimeout)
	defer pCancel()

	cur, err := s.store.CronJobs().GetByID(pCtx, job.ID)
	if err != nil {
		return
	}
	_, _ = s.store.CronJobs().UpdateRunState(pCtx, job.ID, store.CronJobRunStateUpdate{
		ConsecutiveFailures: cur.ConsecutiveFailures, // Do NOT increment consecutive failures on busy yield.
		LastRunID:           cur.LastRunID,
		LastRunStatus:       RunStatusSkippedBusy,
		LastSeverity:        cur.LastSeverity,
		LastError:           cur.LastError,
		UpdatedAt:           now,
	})
}

func (s *Scheduler) recordCanceled(job *store.CronTriageJob, triageID string, now time.Time) {
	pCtx, pCancel := context.WithTimeout(context.Background(), persistTimeout)
	defer pCancel()

	cur, err := s.store.CronJobs().GetByID(pCtx, job.ID)
	if err != nil {
		return
	}
	lastRunID := cur.LastRunID
	if triageID != "" {
		lastRunID = triageID
	}
	_, _ = s.store.CronJobs().UpdateRunState(pCtx, job.ID, store.CronJobRunStateUpdate{
		ConsecutiveFailures: cur.ConsecutiveFailures, // Explicit cancel/shutdown does not trip circuit breaker.
		LastRunID:           lastRunID,
		LastRunStatus:       RunStatusCanceled,
		LastSeverity:        cur.LastSeverity,
		LastError:           cur.LastError,
		LastRunAt:           &now,
		UpdatedAt:           now,
	})
}

func (s *Scheduler) handleJobFailure(job *store.CronTriageJob, triageID string, nodeNames []string, errMsg string) *TriggerResult {
	now := s.now()
	pCtx, pCancel := context.WithTimeout(context.Background(), persistTimeout)
	defer pCancel()

	cur, err := s.store.CronJobs().GetByID(pCtx, job.ID)
	if err != nil {
		// Job may have been deleted concurrently.
		return &TriggerResult{
			TriageID: triageID,
			Status:   store.TriageRunStatusFailed,
		}
	}

	failures := cur.ConsecutiveFailures + 1
	tripped := cur.Enabled && failures >= s.failureThreshold

	lastRunID := cur.LastRunID
	if triageID != "" {
		lastRunID = triageID
	}
	persistedErr := strings.TrimSpace(errMsg)
	if len(persistedErr) > 512 {
		persistedErr = persistedErr[:512]
	}

	var enabledPtr *bool
	if tripped {
		disabled := false
		enabledPtr = &disabled
		persistedErr = LastErrorCircuitBreakerPaused
	}

	_, updateErr := s.store.CronJobs().UpdateRunState(pCtx, job.ID, store.CronJobRunStateUpdate{
		Enabled:             enabledPtr,
		ConsecutiveFailures: failures,
		LastRunID:           lastRunID,
		LastRunStatus:       RunStatusFailed,
		LastSeverity:        "",
		LastError:           persistedErr,
		LastRunAt:           &now,
		UpdatedAt:           now,
	})
	if updateErr != nil && !errors.Is(updateErr, store.ErrNotFound) {
		s.logger.Warn("failed to persist cron job failure state", "job_id", job.ID, "err", updateErr)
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
		hCtx, hCancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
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
	path := "/audit?tab=triage&run=" + url.QueryEscape(triageID)
	if base := s.resolveBaseURL(ctx); base != "" {
		return base + path
	}
	return path
}

func (s *Scheduler) buildHandoffURL(ctx context.Context, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	path := "/workbench?session=" + url.QueryEscape(sessionID)
	if base := s.resolveBaseURL(ctx); base != "" {
		return base + path
	}
	return path
}

func (s *Scheduler) resolveBaseURL(ctx context.Context) string {
	if s.baseURLResolver == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(s.baseURLResolver(ctx)), "/")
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
