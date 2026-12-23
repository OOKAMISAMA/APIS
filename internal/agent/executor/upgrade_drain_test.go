package executor

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type fakeManagedProc struct {
	releaseCh chan struct{}
	killed    bool
	mu        sync.Mutex
}

func newFakeManagedProc() *fakeManagedProc {
	return &fakeManagedProc{releaseCh: make(chan struct{})}
}

func (p *fakeManagedProc) WaitExit() error {
	<-p.releaseCh
	return nil
}

func (p *fakeManagedProc) Reap() error { return nil }

func (p *fakeManagedProc) ExtractExitCode(error) (int, bool) { return 0, true }

func (p *fakeManagedProc) SignalGraceful() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.finish()
	return nil
}

func (p *fakeManagedProc) SignalForce() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.finish()
	return nil
}

func (p *fakeManagedProc) CleanupDescendants() {}

func (p *fakeManagedProc) Cleanup() {}

func (p *fakeManagedProc) GroupAlive() bool { return false }

func (p *fakeManagedProc) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.releaseCh:
	default:
		close(p.releaseCh)
	}
}

type drainTestReporter struct {
	mu    sync.Mutex
	dones []protocol.ExecDonePayload
}

func (r *drainTestReporter) SendExecStream(context.Context, protocol.ExecStreamPayload) error {
	return nil
}

func (r *drainTestReporter) SendExecDone(_ context.Context, payload protocol.ExecDonePayload) error {
	r.mu.Lock()
	r.dones = append(r.dones, payload)
	r.mu.Unlock()
	return nil
}

func (r *drainTestReporter) doneCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.dones)
}

func TestBeginUpgradeDrain_RejectPolicy(t *testing.T) {
	proc := newFakeManagedProc()
	startedCh := make(chan struct{}, 1)
	rep := &drainTestReporter{}

	ex := New(Config{Reporter: rep})
	ex.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
		startedCh <- struct{}{}
		return proc, nil
	}

	// Start an in-flight task.
	taskDone := make(chan protocol.ExecDonePayload, 1)
	go func() {
		taskDone <- ex.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task_busy",
			Command: "echo hi",
		}, rep)
	}()
	<-startedCh

	// reject policy must fail with ErrExecutorBusy and MUST NOT freeze executor.
	err := ex.BeginUpgradeDrain(context.Background(), protocol.UpgradeBusyPolicyReject, time.Second)
	if !errors.Is(err, ErrExecutorBusy) {
		t.Fatalf("BeginUpgradeDrain(reject) = %v, want ErrExecutorBusy", err)
	}

	// Because executor was not frozen, another command can still execute.
	proc2 := newFakeManagedProc()
	proc2.finish()
	ex.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
		return proc2, nil
	}
	res2 := ex.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task_after_reject",
		Command: "echo ok",
	}, rep)
	if res2.Status != protocol.ExecStatusCompleted {
		t.Fatalf("task after rejected drain status = %s, want completed", res2.Status)
	}

	// Finish first task; now reject policy succeeds and freezes executor.
	proc.finish()
	<-taskDone

	if err := ex.BeginUpgradeDrain(context.Background(), "", time.Second); err != nil {
		t.Fatalf("BeginUpgradeDrain(idle) = %v, want nil", err)
	}

	// New EXEC_REQ while frozen must be rejected immediately without spawning.
	rejected := ex.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task_blocked",
		Command: "echo blocked",
	}, rep)
	if rejected.Status != protocol.ExecStatusError || !strings.Contains(rejected.ErrorMsg, "draining for upgrade") {
		t.Fatalf("unexpected rejected payload: %+v", rejected)
	}

	// Second concurrent BeginUpgradeDrain fails with ErrUpgradeDrainActive.
	if err := ex.BeginUpgradeDrain(context.Background(), protocol.UpgradeBusyPolicyDrain, time.Second); !errors.Is(err, ErrUpgradeDrainActive) {
		t.Fatalf("second BeginUpgradeDrain = %v, want ErrUpgradeDrainActive", err)
	}

	// AbortUpgradeDrain unfreezes executor.
	ex.AbortUpgradeDrain()
	res3 := ex.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task_resumed",
		Command: "echo resumed",
	}, rep)
	if res3.Status != protocol.ExecStatusCompleted {
		t.Fatalf("task after AbortUpgradeDrain status = %s, want completed", res3.Status)
	}
}

func TestBeginUpgradeDrain_DrainWaitsAndRejectsNewWithoutKillingInFlight(t *testing.T) {
	proc := newFakeManagedProc()
	startedCh := make(chan struct{}, 1)
	rep := &drainTestReporter{}

	ex := New(Config{Reporter: rep})
	ex.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
		startedCh <- struct{}{}
		return proc, nil
	}

	taskDone := make(chan protocol.ExecDonePayload, 1)
	go func() {
		taskDone <- ex.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task_inflight",
			Command: "sleep 1",
		}, rep)
	}()
	<-startedCh

	drainErrCh := make(chan error, 1)
	go func() {
		drainErrCh <- ex.BeginUpgradeDrain(context.Background(), protocol.UpgradeBusyPolicyDrain, 5*time.Second)
	}()

	// Wait until upgradeDraining is set.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ex.mu.RLock()
		draining := ex.upgradeDraining
		ex.mu.RUnlock()
		if draining {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Duplicate task_id must NOT emit a conflicting EXEC_DONE frame.
	beforeDones := rep.doneCount()
	dupRes := ex.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task_inflight",
		Command: "echo dup",
	}, rep)
	if dupRes.Status != protocol.ExecStatusError || !strings.Contains(dupRes.ErrorMsg, "already running") {
		t.Fatalf("unexpected duplicate task response: %+v", dupRes)
	}
	if rep.doneCount() != beforeDones {
		t.Fatalf("duplicate task during drain must not emit EXEC_DONE")
	}

	// Distinct new EXEC_REQ during drain wait is rejected immediately and reports EXEC_DONE.
	blockedRes := ex.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task_new_during_drain",
		Command: "echo nope",
	}, rep)
	if blockedRes.Status != protocol.ExecStatusError || !strings.Contains(blockedRes.ErrorMsg, "draining for upgrade") {
		t.Fatalf("expected draining rejection, got %+v", blockedRes)
	}
	if rep.doneCount() != beforeDones+1 {
		t.Fatalf("expected draining rejection to emit EXEC_DONE")
	}

	// Release the in-flight task naturally; BeginUpgradeDrain must complete cleanly without killing it.
	proc.finish()
	res := <-taskDone
	if res.Status != protocol.ExecStatusCompleted {
		t.Fatalf("in-flight task status = %s, want completed", res.Status)
	}
	if err := <-drainErrCh; err != nil {
		t.Fatalf("BeginUpgradeDrain(drain) = %v, want nil", err)
	}
	if proc.killed {
		t.Fatal("BeginUpgradeDrain must never kill in-flight task")
	}
	ex.AbortUpgradeDrain()
}

func TestBeginUpgradeDrain_TimeoutCancelAbortAndShutdown(t *testing.T) {
	t.Run("timeout_recovers_executor", func(t *testing.T) {
		proc := newFakeManagedProc()
		startedCh := make(chan struct{}, 1)
		ex := New(Config{})
		ex.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
			startedCh <- struct{}{}
			return proc, nil
		}

		doneCh := make(chan protocol.ExecDonePayload, 1)
		go func() {
			doneCh <- ex.Execute(context.Background(), protocol.ExecReqPayload{TaskID: "t1", Command: "echo a"}, nil)
		}()
		<-startedCh

		err := ex.BeginUpgradeDrain(context.Background(), protocol.UpgradeBusyPolicyDrain, 40*time.Millisecond)
		if !errors.Is(err, ErrDrainTimeout) {
			t.Fatalf("got %v, want ErrDrainTimeout", err)
		}
		if proc.killed {
			t.Fatal("drain timeout must not kill running task")
		}

		// Executor must be unfrozen after timeout.
		ex.mu.RLock()
		stillDraining := ex.upgradeDraining
		ex.mu.RUnlock()
		if stillDraining {
			t.Fatal("upgradeDraining must be cleared after timeout")
		}

		proc.finish()
		<-doneCh
	})

	t.Run("ctx_cancel_wakes_and_recovers", func(t *testing.T) {
		proc := newFakeManagedProc()
		startedCh := make(chan struct{}, 1)
		ex := New(Config{})
		ex.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
			startedCh <- struct{}{}
			return proc, nil
		}

		doneCh := make(chan protocol.ExecDonePayload, 1)
		go func() {
			doneCh <- ex.Execute(context.Background(), protocol.ExecReqPayload{TaskID: "t2", Command: "echo b"}, nil)
		}()
		<-startedCh

		drainCtx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- ex.BeginUpgradeDrain(drainCtx, protocol.UpgradeBusyPolicyDrain, 5*time.Second)
		}()
		time.Sleep(25 * time.Millisecond)
		cancel()

		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		ex.AbortUpgradeDrain() // idempotent, no double-close panic
		proc.finish()
		<-doneCh
	})

	t.Run("abort_and_shutdown_wake_without_double_close", func(t *testing.T) {
		proc := newFakeManagedProc()
		startedCh := make(chan struct{}, 1)
		ex := New(Config{})
		ex.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
			startedCh <- struct{}{}
			return proc, nil
		}

		doneCh := make(chan protocol.ExecDonePayload, 1)
		go func() {
			doneCh <- ex.Execute(context.Background(), protocol.ExecReqPayload{TaskID: "t3", Command: "echo c"}, nil)
		}()
		<-startedCh

		errCh := make(chan error, 1)
		go func() {
			errCh <- ex.BeginUpgradeDrain(context.Background(), protocol.UpgradeBusyPolicyDrain, 5*time.Second)
		}()
		time.Sleep(25 * time.Millisecond)
		ex.AbortUpgradeDrain()
		ex.AbortUpgradeDrain() // second call must be safe

		if err := <-errCh; !errors.Is(err, ErrDrainAborted) {
			t.Fatalf("got %v, want ErrDrainAborted", err)
		}

		// Now test Shutdown waking BeginUpgradeDrain cleanly.
		errCh2 := make(chan error, 1)
		go func() {
			errCh2 <- ex.BeginUpgradeDrain(context.Background(), protocol.UpgradeBusyPolicyDrain, 5*time.Second)
		}()
		time.Sleep(25 * time.Millisecond)

		if err := ex.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if err := <-errCh2; !errors.Is(err, ErrExecutorShuttingDown) {
			t.Fatalf("got %v, want ErrExecutorShuttingDown", err)
		}
		<-doneCh
	})
}
