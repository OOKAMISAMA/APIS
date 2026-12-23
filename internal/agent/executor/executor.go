package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// Sentinel errors returned by upgrade drain gating operations.
var (
	ErrExecutorBusy         = errors.New("executor: active tasks running")
	ErrDrainTimeout         = errors.New("executor: upgrade drain timed out")
	ErrDrainAborted         = errors.New("executor: upgrade drain aborted")
	ErrExecutorShuttingDown = errors.New("executor: shutting down")
	ErrUpgradeDrainActive   = errors.New("executor: upgrade drain already active")
	ErrInvalidDrainPolicy   = errors.New("executor: invalid upgrade drain policy")
)

const (
	earlyCancelTTL         = 30 * time.Second
	maxTrackedCancelWindow = 1024
)

type runningTask struct {
	taskID     string
	cancelOnce sync.Once
	cancelCh   chan struct{}
	doneCh     chan struct{}
	procDone   atomic.Bool
}

func newRunningTask(taskID string) *runningTask {
	return &runningTask{
		taskID:   taskID,
		cancelCh: make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

func (t *runningTask) cancel() {
	t.cancelOnce.Do(func() {
		close(t.cancelCh)
	})
}

func (t *runningTask) isCanceled() bool {
	select {
	case <-t.cancelCh:
		return true
	default:
		return false
	}
}

func (t *runningTask) markProcDone() {
	t.procDone.Store(true)
}

func (t *runningTask) isProcDone() bool {
	return t.procDone.Load()
}

type startProcessFunc func(shell string, shellArgs []string, command string, env []string, stdout, stderr io.Writer) (managedProcess, error)
type startProcessWithDirFunc func(shell string, shellArgs []string, command string, workDir string, env []string, stdout, stderr io.Writer) (managedProcess, error)

// Executor runs non-interactive shell commands in isolated process groups with
// timeout/cancel escalation (SIGTERM -> grace -> SIGKILL), UTF-8-safe streaming
// chunking (100ms / 4 KiB), and a 1 MiB hard output cap.
type Executor struct {
	cfg             Config
	startFn         startProcessFunc
	startDirFn      startProcessWithDirFunc
	mu              sync.RWMutex
	defaultReporter Reporter
	tasks           map[string]*runningTask
	pendingCancels  map[string]time.Time
	completedTasks  map[string]time.Time
	shutdown        bool
	shutdownOnce    sync.Once
	shutdownCh      chan struct{}
	upgradeDraining bool
	drainAbortCh    chan struct{}
}

// New constructs an Executor with validated defaults and safety limits.
func New(cfg Config) *Executor {
	ensurePID1ReaperStarted()
	resolved := cfg.withDefaults()
	return &Executor{
		cfg:             resolved,
		startDirFn:      startOSProcessWithDir,
		defaultReporter: resolved.Reporter,
		tasks:           make(map[string]*runningTask),
		pendingCancels:  make(map[string]time.Time),
		completedTasks:  make(map[string]time.Time),
		shutdownCh:      make(chan struct{}),
	}
}

// SetReporter updates the default Reporter used by HandleExecReq (and by
// Execute when its reporter argument is nil). Safe for concurrent use and
// convenient for breaking Executor <-> client.Client initialization cycles.
func (e *Executor) SetReporter(r Reporter) {
	e.mu.Lock()
	e.defaultReporter = r
	e.mu.Unlock()
}

func (e *Executor) getReporter() Reporter {
	e.mu.RLock()
	r := e.defaultReporter
	e.mu.RUnlock()
	return r
}

func (e *Executor) isShutdown() bool {
	select {
	case <-e.shutdownCh:
		return true
	default:
		return false
	}
}

// RunningTasks returns a sorted snapshot of currently tracked task IDs
// (including tasks whose OS process has already been reaped while EXEC_DONE
// delivery is retrying within the disconnect grace window).
// Its signature matches client.Config.RunningTasksProvider directly.
func (e *Executor) RunningTasks(_ context.Context) []string {
	e.mu.RLock()
	ids := make([]string, 0, len(e.tasks))
	for id := range e.tasks {
		ids = append(ids, id)
	}
	e.mu.RUnlock()
	sort.Strings(ids)
	return ids
}

// HandleExecReq executes req using the executor's configured default Reporter.
// Its signature matches client.Config.OnExecReq directly.
func (e *Executor) HandleExecReq(ctx context.Context, req protocol.ExecReqPayload) {
	_ = e.Execute(ctx, req, e.getReporter())
}

// HandleExecCancel requests immediate termination of the task identified by
// cancel.TaskID. Its signature matches client.Config.OnExecCancel directly.
func (e *Executor) HandleExecCancel(_ context.Context, cancel protocol.ExecCancelPayload) {
	_ = e.Cancel(cancel.TaskID)
}

// Cancel requests immediate termination of an active task's process group.
// It is idempotent and returns true if the task's process is still active.
// Once the task's process has been reaped (even if EXEC_DONE is still retrying),
// Cancel returns false without recording a pending cancel tombstone.
//
// If taskID is not yet active (and has not recently completed), Cancel records
// a short-lived pending cancellation tombstone so an EXEC_CANCEL racing ahead
// of EXEC_REQ startup (e.g. from concurrent inbound goroutines) is never lost.
func (e *Executor) Cancel(taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false
	}
	now := e.cfg.Now()

	e.mu.Lock()
	if task, ok := e.tasks[taskID]; ok {
		if task.isProcDone() {
			e.mu.Unlock()
			return false
		}
		e.mu.Unlock()
		task.cancel()
		return true
	}
	if !e.shutdown {
		e.pruneExpiredLocked(now)
		// Only buffer an early cancel if this task_id hasn't already completed
		// recently, so late cancels for finished tasks don't poison reuse.
		if _, alreadyDone := e.completedTasks[taskID]; !alreadyDone {
			if len(e.pendingCancels) >= maxTrackedCancelWindow {
				evictOldest(e.pendingCancels)
			}
			e.pendingCancels[taskID] = now.Add(earlyCancelTTL)
		}
	}
	e.mu.Unlock()
	return false
}

// Shutdown cancels all running tasks, aborts pending EXEC_DONE retries, and
// waits until all process groups have been terminated and reaped or ctx expires.
func (e *Executor) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	e.shutdown = true
	e.upgradeDraining = false
	e.shutdownOnce.Do(func() {
		close(e.shutdownCh)
	})
	if e.drainAbortCh != nil {
		close(e.drainAbortCh)
		e.drainAbortCh = nil
	}
	clear(e.pendingCancels)
	active := make([]*runningTask, 0, len(e.tasks))
	for _, t := range e.tasks {
		active = append(active, t)
	}
	e.mu.Unlock()

	for _, t := range active {
		t.cancel()
	}
	for _, t := range active {
		select {
		case <-t.doneCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// BeginUpgradeDrain gates new EXEC_REQ submissions and either rejects immediately
// when active tasks exist (policy="reject") or waits up to timeout for in-flight
// tasks to finish naturally without killing them (policy="drain").
//
// On nil return, e.upgradeDraining remains true until process exit or
// AbortUpgradeDrain() is called. e.mu is never held across waits or I/O.
func (e *Executor) BeginUpgradeDrain(ctx context.Context, policy string, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	normPolicy := strings.ToLower(strings.TrimSpace(policy))
	if normPolicy == "" {
		normPolicy = protocol.UpgradeBusyPolicyReject
	}
	if normPolicy != protocol.UpgradeBusyPolicyReject && normPolicy != protocol.UpgradeBusyPolicyDrain {
		return fmt.Errorf("%w: %q", ErrInvalidDrainPolicy, policy)
	}

	e.mu.Lock()
	if e.shutdown {
		e.mu.Unlock()
		return ErrExecutorShuttingDown
	}
	if e.upgradeDraining {
		e.mu.Unlock()
		return ErrUpgradeDrainActive
	}

	if normPolicy == protocol.UpgradeBusyPolicyReject {
		if len(e.tasks) > 0 {
			activeCount := len(e.tasks)
			e.mu.Unlock()
			return fmt.Errorf("%w (%d active task(s))", ErrExecutorBusy, activeCount)
		}
		e.upgradeDraining = true
		e.mu.Unlock()
		return nil
	}

	// policy == "drain"
	if len(e.tasks) == 0 {
		e.upgradeDraining = true
		e.mu.Unlock()
		return nil
	}

	abortCh := make(chan struct{})
	e.upgradeDraining = true
	e.drainAbortCh = abortCh
	active := make([]*runningTask, 0, len(e.tasks))
	for _, t := range e.tasks {
		active = append(active, t)
	}
	e.mu.Unlock()

	if timeout <= 0 {
		timeout = time.Duration(protocol.DefaultUpgradeDrainSec) * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for i, t := range active {
		select {
		case <-t.doneCh:
		case <-timer.C:
			e.abortUpgradeDrainIfMatches(abortCh)
			return fmt.Errorf("%w: %d task(s) still running after %s", ErrDrainTimeout, len(active)-i, timeout)
		case <-ctx.Done():
			e.abortUpgradeDrainIfMatches(abortCh)
			return ctx.Err()
		case <-abortCh:
			if e.isShutdown() {
				return ErrExecutorShuttingDown
			}
			return ErrDrainAborted
		case <-e.shutdownCh:
			e.abortUpgradeDrainIfMatches(abortCh)
			return ErrExecutorShuttingDown
		}
	}

	e.mu.Lock()
	if e.shutdown {
		if e.drainAbortCh == abortCh {
			e.upgradeDraining = false
			close(abortCh)
			e.drainAbortCh = nil
		}
		e.mu.Unlock()
		return ErrExecutorShuttingDown
	}
	if !e.upgradeDraining || e.drainAbortCh != abortCh {
		e.mu.Unlock()
		return ErrDrainAborted
	}
	if err := ctx.Err(); err != nil {
		e.upgradeDraining = false
		close(abortCh)
		e.drainAbortCh = nil
		e.mu.Unlock()
		return err
	}
	e.drainAbortCh = nil
	e.mu.Unlock()
	return nil
}

// AbortUpgradeDrain clears the upgrade drain gate so new EXEC_REQ commands can
// be accepted again and wakes any goroutine currently waiting in BeginUpgradeDrain.
func (e *Executor) AbortUpgradeDrain() {
	e.mu.Lock()
	e.upgradeDraining = false
	if e.drainAbortCh != nil {
		close(e.drainAbortCh)
		e.drainAbortCh = nil
	}
	e.mu.Unlock()
}

func (e *Executor) abortUpgradeDrainIfMatches(ch chan struct{}) {
	e.mu.Lock()
	if e.drainAbortCh == ch {
		e.upgradeDraining = false
		close(ch)
		e.drainAbortCh = nil
	}
	e.mu.Unlock()
}

func (e *Executor) pruneExpiredLocked(now time.Time) {
	for id, exp := range e.pendingCancels {
		if !now.Before(exp) {
			delete(e.pendingCancels, id)
		}
	}
	for id, exp := range e.completedTasks {
		if !now.Before(exp) {
			delete(e.completedTasks, id)
		}
	}
}

func evictOldest(m map[string]time.Time) {
	var oldestID string
	var oldestTime time.Time
	first := true
	for id, ts := range m {
		if first || ts.Before(oldestTime) {
			oldestID = id
			oldestTime = ts
			first = false
		}
	}
	if !first {
		delete(m, oldestID)
	}
}

// Execute runs req as a non-interactive subprocess, streams stdout/stderr via
// reporter.SendExecStream, and emits the terminal ExecDonePayload via
// reporter.SendExecDone before returning.
//
// If req.TaskID is already actively executing, Execute returns an ExecDonePayload
// with ExecStatusError without disturbing the active task or emitting a
// conflicting EXEC_DONE frame for it.
func (e *Executor) Execute(ctx context.Context, req protocol.ExecReqPayload, reporter Reporter) protocol.ExecDonePayload {
	startedAt := e.cfg.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if reporter == nil {
		reporter = e.getReporter()
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		return protocol.ExecDonePayload{
			TaskID:     req.TaskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   "executor: task_id is required",
		}
	}
	if strings.TrimSpace(req.Command) == "" {
		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   "executor: command is required",
		}
		e.emitDone(ctx, reporter, done)
		return done
	}

	task := newRunningTask(taskID)
	e.mu.Lock()
	if e.shutdown {
		e.mu.Unlock()
		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusCanceled,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   "executor: shutting down",
		}
		e.emitDone(ctx, reporter, done)
		return done
	}
	if _, exists := e.tasks[taskID]; exists {
		e.mu.Unlock()
		return protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   fmt.Sprintf("executor: task %q is already running", taskID),
		}
	}
	if e.upgradeDraining {
		e.mu.Unlock()
		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   "executor: node is draining for upgrade",
		}
		e.emitDone(ctx, reporter, done)
		return done
	}
	e.pruneExpiredLocked(startedAt)
	earlyCanceled := false
	if exp, ok := e.pendingCancels[taskID]; ok && startedAt.Before(exp) {
		delete(e.pendingCancels, taskID)
		earlyCanceled = true
	}
	delete(e.completedTasks, taskID)
	if earlyCanceled {
		task.cancel()
		task.markProcDone()
	}
	e.tasks[taskID] = task
	e.mu.Unlock()

	defer func() {
		finishedAt := e.cfg.Now()
		e.mu.Lock()
		if cur, ok := e.tasks[taskID]; ok && cur == task {
			delete(e.tasks, taskID)
		}
		if len(e.completedTasks) >= maxTrackedCancelWindow {
			evictOldest(e.completedTasks)
		}
		e.completedTasks[taskID] = finishedAt.Add(earlyCancelTTL)
		e.mu.Unlock()
		close(task.doneCh)
	}()

	// Fast-path cancellation before spawning any OS process.
	if ctx.Err() != nil || task.isCanceled() {
		task.markProcDone()
		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusCanceled,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   "command canceled",
		}
		e.emitDone(ctx, reporter, done)
		return done
	}

	// Snapshot a single explicit working directory for both local L3 AST
	// inspection and subprocess cmd.Dir so neither end guesses independently.
	effectiveCWD := strings.TrimSpace(e.cfg.WorkDir)
	if effectiveCWD == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			effectiveCWD = strings.TrimSpace(wd)
		}
	}

	// Local defense-in-depth AST guardrail (F-03 / P2-1 / SEC-01/02/03):
	// unconditionally reject L3 catastrophic red-line commands, analysis-limit
	// truncations, shell AST parse failures, and NUL bytes strictly before
	// creating OS pipes or spawning any subprocess.
	if guardRes := l3.InspectWithCWD(req.Command, effectiveCWD); guardRes.Blocked() {
		task.markProcDone()
		var errMsg string
		switch guardRes.Status {
		case l3.StatusBlockedL3, l3.StatusAnalysisTruncated:
			errMsg = fmt.Sprintf("executor: blocked by local L3 AST guard [%s]: %s",
				guardRes.Match.RuleID, guardRes.Match.Reason)
			e.cfg.Logger.Error("CRITICAL: blocked command by local L3 AST guard",
				"severity", "CRITICAL",
				"audit_event", "executor_l3_guard_blocked",
				"task_id", taskID,
				"rule_id", string(guardRes.Match.RuleID),
				"reason", guardRes.Match.Reason,
				"matched_command", guardRes.Match.MatchedCommand,
				"cwd", effectiveCWD,
			)
		case l3.StatusParseError:
			errMsg = fmt.Sprintf("executor: blocked command due to shell AST parse failure: %v",
				guardRes.ParseErr)
			e.cfg.Logger.Error("CRITICAL: blocked command due to shell AST parse failure",
				"severity", "CRITICAL",
				"audit_event", "executor_ast_parse_failed",
				"task_id", taskID,
				"err", guardRes.ParseErr,
			)
		default:
			errMsg = "executor: blocked command containing illegal NUL byte or invalid AST status"
			e.cfg.Logger.Error("CRITICAL: blocked invalid command before subprocess start",
				"severity", "CRITICAL",
				"audit_event", "executor_invalid_command_blocked",
				"task_id", taskID,
				"guard_status", string(guardRes.Status),
			)
		}

		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   errMsg,
		}
		e.emitDone(ctx, reporter, done)
		return done
	}

	outR, outW, errR, errW, err := createPipes()
	if err != nil {
		task.markProcDone()
		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   fmt.Sprintf("executor: create pipes: %v", err),
		}
		e.emitDone(ctx, reporter, done)
		return done
	}

	env := buildEnv(e.cfg.BaseEnv, req.Env, e.cfg.Logger, taskID)
	var proc managedProcess
	if e.startFn != nil {
		proc, err = e.startFn(e.cfg.Shell, e.cfg.ShellArgs, req.Command, env, outW, errW)
	} else {
		proc, err = e.startDirFn(e.cfg.Shell, e.cfg.ShellArgs, req.Command, effectiveCWD, env, outW, errW)
	}
	// Always close the parent's copies of pipe write ends right after Start
	// so pipe readers receive EOF once the subprocess tree exits.
	_ = outW.Close()
	_ = errW.Close()

	if err != nil {
		_ = outR.Close()
		_ = errR.Close()
		task.markProcDone()
		done := protocol.ExecDonePayload{
			TaskID:     taskID,
			ExitCode:   -1,
			Status:     protocol.ExecStatusError,
			DurationMS: e.elapsedMS(startedAt),
			ErrorMsg:   fmt.Sprintf("executor: start command: %v", err),
		}
		e.emitDone(ctx, reporter, done)
		return done
	}
	defer proc.Cleanup()

	maxOutputBytes := e.cfg.effectiveMaxOutputBytes(req)
	timeout := e.cfg.effectiveTimeout(req)

	collector := newStreamCollector(
		ctx,
		taskID,
		maxOutputBytes,
		e.cfg.StreamFlushBytes,
		e.cfg.StreamFlushInterval,
		e.cfg.ReportTimeout,
		reporter,
		e.cfg.Logger,
		e.shutdownCh,
	)

	var pipesWG sync.WaitGroup
	pipesWG.Add(2)
	go func() {
		defer pipesWG.Done()
		collector.Pump(protocol.StreamStdout, outR)
	}()
	go func() {
		defer pipesWG.Done()
		collector.Pump(protocol.StreamStderr, errR)
	}()

	pipesDone := make(chan struct{})
	go func() {
		pipesWG.Wait()
		close(pipesDone)
	}()

	// Wait for the direct child to exit without reaping on Linux
	// (waitid(P_PID, pid, &siginfo, WEXITED|WNOWAIT)) so its PID/PGID stays
	// pinned until all -pgid signals finish and proc.Reap() is invoked once.
	exitDone := make(chan struct{})
	go func() {
		_ = proc.WaitExit()
		close(exitDone)
	}()

	timeoutTimer := time.NewTimer(timeout)
	defer timeoutTimer.Stop()

	var (
		status     protocol.ExecStatus
		exitCode   int
		errorMsg   string
		waitErr    error
		terminated bool
	)

	select {
	case <-exitDone:
		// Direct child exited before timeout/cancel. On Linux its PID/PGID
		// remains pinned until proc.Reap() runs below. Wait for stdout/stderr
		// pipes to drain (normally instantaneous unless a background grandchild
		// inherited the pipe FDs).
		select {
		case <-pipesDone:
			// Clean up any escaped background descendants (e.g. `setsid ... &`)
			// before unpinning/reaping the direct child leader (R-11).
			proc.CleanupDescendants()
			waitErr = proc.Reap()
			task.markProcDone()
			code, exited := proc.ExtractExitCode(waitErr)
			if exited {
				status = protocol.ExecStatusCompleted
				exitCode = code
			} else {
				status = protocol.ExecStatusError
				exitCode = -1
				if waitErr != nil {
					errorMsg = waitErr.Error()
				}
			}
		case <-timeoutTimer.C:
			terminated = true
			status = protocol.ExecStatusTimeout
			exitCode = -1
			errorMsg = fmt.Sprintf("command timed out after %s", timeout)
			_, _ = terminateProcessGroup(proc, exitDone, true, e.cfg.KillGracePeriod)
			task.markProcDone()
		case <-task.cancelCh:
			terminated = true
			status = protocol.ExecStatusCanceled
			exitCode = -1
			errorMsg = "command canceled"
			_, _ = terminateProcessGroup(proc, exitDone, true, e.cfg.KillGracePeriod)
			task.markProcDone()
		case <-ctx.Done():
			terminated = true
			status = protocol.ExecStatusCanceled
			exitCode = -1
			errorMsg = "command canceled"
			_, _ = terminateProcessGroup(proc, exitDone, true, e.cfg.KillGracePeriod)
			task.markProcDone()
		}

	case <-timeoutTimer.C:
		terminated = true
		status = protocol.ExecStatusTimeout
		exitCode = -1
		errorMsg = fmt.Sprintf("command timed out after %s", timeout)
		_, _ = terminateProcessGroup(proc, exitDone, false, e.cfg.KillGracePeriod)
		task.markProcDone()

	case <-task.cancelCh:
		terminated = true
		status = protocol.ExecStatusCanceled
		exitCode = -1
		errorMsg = "command canceled"
		_, _ = terminateProcessGroup(proc, exitDone, false, e.cfg.KillGracePeriod)
		task.markProcDone()

	case <-ctx.Done():
		terminated = true
		status = protocol.ExecStatusCanceled
		exitCode = -1
		errorMsg = "command canceled"
		_, _ = terminateProcessGroup(proc, exitDone, false, e.cfg.KillGracePeriod)
		task.markProcDone()
	}

	// Wait for pipe readers to finish draining buffered output. If the process
	// group was killed and either an escaped descendant (e.g. setsid) holds a
	// pipe write FD open OR a stalled reporter blocked Pump backpressure, abort
	// collector input/streaming and close pipe read ends after
	// PostKillPipeDrainTimeout so Execute never hangs or leaks goroutines.
	if terminated {
		drainTimer := time.NewTimer(e.cfg.PostKillPipeDrainTimeout)
		select {
		case <-pipesDone:
			drainTimer.Stop()
		case <-drainTimer.C:
			collector.Abort()
			_ = outR.Close()
			_ = errR.Close()
			<-pipesDone
		}
	} else {
		<-pipesDone
	}

	_ = outR.Close()
	_ = errR.Close()

	// Ensure every buffered EXEC_STREAM chunk is flushed strictly before EXEC_DONE.
	collector.CloseAndFlush()

	done := protocol.ExecDonePayload{
		TaskID:     taskID,
		ExitCode:   exitCode,
		Status:     status,
		Truncated:  collector.Truncated(),
		DurationMS: e.elapsedMS(startedAt),
		ErrorMsg:   errorMsg,
	}
	e.emitDone(ctx, reporter, done)
	return done
}

func (e *Executor) elapsedMS(startedAt time.Time) int64 {
	ms := e.cfg.Now().Sub(startedAt).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

// emitDone delivers EXEC_DONE to reporter, retrying transient transport errors
// with exponential backoff (EmitDoneRetryInterval -> DefaultEmitDoneRetryMax)
// up to EmitDoneTimeout (15s by default, matching protocol.ExecDisconnectGraceSec).
// While retrying, the task remains in RunningTasks so a reconnected HEARTBEAT
// does not lose track of it, while Cancel returns false because procDone is true.
// Shutdown aborts retries promptly so Shutdown is never blocked on a dead link.
func (e *Executor) emitDone(ctx context.Context, reporter Reporter, done protocol.ExecDonePayload) {
	if reporter == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Detach from caller cancellation so EXEC_DONE is still transmitted over a
	// live or reconnecting transport when a per-task context is canceled.
	baseCtx := context.WithoutCancel(ctx)
	startedDuringShutdown := e.isShutdown()
	deadline := time.Now().Add(e.cfg.EmitDoneTimeout)

	delay := e.cfg.EmitDoneRetryInterval
	maxDelay := DefaultEmitDoneRetryMax
	if delay > maxDelay {
		maxDelay = delay
	}

	var lastErr error
	attempt := 0
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr != nil {
				e.cfg.Logger.Warn("exhausted EXEC_DONE retry window",
					"task_id", done.TaskID,
					"status", done.Status,
					"attempts", attempt,
					"err", lastErr,
				)
			}
			return
		}

		attempt++
		attemptTimeout := e.cfg.ReportTimeout
		if attemptTimeout > remaining {
			attemptTimeout = remaining
		}
		if startedDuringShutdown && attemptTimeout > defaultShutdownReportTimeout {
			attemptTimeout = defaultShutdownReportTimeout
		}

		attemptParent := baseCtx
		var stopWatch func()
		if !startedDuringShutdown {
			// Watch shutdownCh on every attempt (including Attempt 1) so
			// Shutdown immediately cancels a stalled SendExecDone call.
			var cancelShutdown context.CancelFunc
			attemptParent, cancelShutdown = context.WithCancel(baseCtx)
			doneWatch := make(chan struct{})
			go func() {
				select {
				case <-e.shutdownCh:
					cancelShutdown()
				case <-doneWatch:
				}
			}()
			stopWatch = func() {
				close(doneWatch)
				cancelShutdown()
			}
		}

		reportCtx, cancel := context.WithTimeout(attemptParent, attemptTimeout)
		err := reporter.SendExecDone(reportCtx, done)
		cancel()
		if stopWatch != nil {
			stopWatch()
		}
		if err == nil {
			return
		}
		lastErr = err

		// During executor shutdown, attempt delivery at most once so Shutdown
		// never stalls for EmitDoneTimeout on a disconnected transport.
		if e.isShutdown() {
			e.cfg.Logger.Warn("failed to send EXEC_DONE during shutdown",
				"task_id", done.TaskID,
				"status", done.Status,
				"attempt", attempt,
				"err", err,
			)
			return
		}

		remaining = time.Until(deadline)
		if remaining <= 0 || delay >= remaining {
			e.cfg.Logger.Warn("exhausted EXEC_DONE retry window",
				"task_id", done.TaskID,
				"status", done.Status,
				"attempts", attempt,
				"err", err,
			)
			return
		}

		timer := time.NewTimer(delay)
		select {
		case <-e.shutdownCh:
			timer.Stop()
			e.cfg.Logger.Warn("aborted EXEC_DONE retries due to shutdown",
				"task_id", done.TaskID,
				"status", done.Status,
				"attempts", attempt,
				"err", err,
			)
			return
		case <-timer.C:
		}

		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}
