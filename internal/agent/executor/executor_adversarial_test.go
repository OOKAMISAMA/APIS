package executor

import (
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// TestAdversarialBlockedReporterBurstThenCancelNoDeadlock verifies that a slow
// or stalled Reporter.SendExecStream during high-volume output (> maxPending)
// never deadlocks Pump backpressure against Execute's post-kill pipe drain when
// EXEC_CANCEL arrives.
func TestAdversarialBlockedReporterBurstThenCancelNoDeadlock(t *testing.T) {
	exec := newHelperExecutor(Config{
		KillGracePeriod:          150 * time.Millisecond,
		PostKillPipeDrainTimeout: 100 * time.Millisecond,
		StreamFlushInterval:      20 * time.Millisecond,
		StreamFlushBytes:         4096,
	})

	streamBlockedCh := make(chan struct{}, 1)
	var doneReceived atomic.Bool
	rep := ReporterFuncs{
		OnStream: func(callCtx context.Context, _ protocol.ExecStreamPayload) error {
			select {
			case streamBlockedCh <- struct{}{}:
			default:
			}
			// Simulate a stalled transport that only unblocks when callCtx expires/cancels.
			<-callCtx.Done()
			return callCtx.Err()
		},
		OnDone: func(callCtx context.Context, p protocol.ExecDonePayload) error {
			if callCtx.Err() != nil {
				return callCtx.Err()
			}
			if p.Status == protocol.ExecStatusCanceled {
				doneReceived.Store(true)
			}
			return nil
		},
	}

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		// Emit 256 KiB (> 32 KiB maxPending) so Pump hits backpressure while
		// SendExecStream is stalled.
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-stalled-reporter-cancel",
			Command:    "flood:262144",
			TimeoutSec: 30,
		}, rep)
	}()

	select {
	case <-streamBlockedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SendExecStream to enter blocked state")
	}

	// Give Pump a moment to fill maxPending and block on backpressure.
	time.Sleep(50 * time.Millisecond)

	if !exec.Cancel("task-stalled-reporter-cancel") {
		t.Fatal("Cancel returned false for active task")
	}

	select {
	case done := <-doneCh:
		if done.Status != protocol.ExecStatusCanceled || done.ExitCode != -1 {
			t.Fatalf("done = %+v, want status=canceled exit_code=-1", done)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("DEADLOCK: Execute hung after EXEC_CANCEL with stalled SendExecStream and full backpressure buffer")
	}

	if !doneReceived.Load() {
		t.Fatal("expected EXEC_DONE to be delivered after cancel")
	}
	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks = %v, want empty", running)
	}
}

// TestAdversarialEarlyCancelBeforeExecuteStart simulates client.dispatchInbound
// running HandleExecCancel slightly before Execute registers the task_id.
func TestAdversarialEarlyCancelBeforeExecuteStart(t *testing.T) {
	exec := newHelperExecutor(Config{})
	rep := &recordingReporter{}

	// EXEC_CANCEL arrives slightly before Execute registers "task-early-cancel".
	exec.HandleExecCancel(context.Background(), protocol.ExecCancelPayload{
		TaskID: "task-early-cancel",
	})

	start := time.Now()
	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:     "task-early-cancel",
		Command:    "sleep:10000",
		TimeoutSec: 30,
	}, rep)
	elapsed := time.Since(start)

	if done.Status != protocol.ExecStatusCanceled || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want status=canceled (early EXEC_CANCEL was lost)", done)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("elapsed = %v, expected immediate pre-start cancellation", elapsed)
	}
	_, dones, _ := rep.snapshot()
	if len(dones) != 1 || dones[0].Status != protocol.ExecStatusCanceled {
		t.Fatalf("dones = %+v, want 1 canceled EXEC_DONE", dones)
	}
}

// TestAdversarialContextCancelStillDeliversExecDone verifies that when the
// caller's Execute context is canceled, EXEC_DONE is still delivered using a
// non-canceled bounded context (mirroring *client.Client's ctx.Err() check).
func TestAdversarialContextCancelStillDeliversExecDone(t *testing.T) {
	exec := newHelperExecutor(Config{
		KillGracePeriod:     200 * time.Millisecond,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	var (
		mu       sync.Mutex
		gotDones []protocol.ExecDonePayload
	)
	rep := ReporterFuncs{
		OnStream: func(callCtx context.Context, _ protocol.ExecStreamPayload) error {
			return callCtx.Err()
		},
		OnDone: func(callCtx context.Context, p protocol.ExecDonePayload) error {
			// Real *client.Client rejects already-canceled contexts immediately.
			if err := callCtx.Err(); err != nil {
				return err
			}
			mu.Lock()
			gotDones = append(gotDones, p)
			mu.Unlock()
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(ctx, protocol.ExecReqPayload{
			TaskID:     "task-ctx-done-delivery",
			Command:    "sleep:10000",
			TimeoutSec: 30,
		}, rep)
	}()

	waitUntil(t, 2*time.Second, "task running", func() bool {
		for _, id := range exec.RunningTasks(context.Background()) {
			if id == "task-ctx-done-delivery" {
				return true
			}
		}
		return false
	})

	cancel()
	done := <-doneCh
	if done.Status != protocol.ExecStatusCanceled {
		t.Fatalf("done = %+v, want canceled", done)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotDones) != 1 || gotDones[0].Status != protocol.ExecStatusCanceled {
		t.Fatalf("SendExecDone failed to deliver EXEC_DONE under canceled parent ctx: gotDones = %+v", gotDones)
	}
}

// TestAdversarialTimeoutSecOverflowClamped verifies huge TimeoutSec values do
// not overflow int64 time.Duration into negative or wrapped durations.
func TestAdversarialTimeoutSecOverflowClamped(t *testing.T) {
	cfg := (Config{}).withDefaults()

	for _, sec := range []int{10_000_000_000, math.MaxInt / 2, math.MaxInt} {
		got := cfg.effectiveTimeout(protocol.ExecReqPayload{TimeoutSec: sec})
		if got != MaxTimeout {
			t.Fatalf("effectiveTimeout(%d) = %v, want %v (int64 duration overflow!)", sec, got, MaxTimeout)
		}
	}
}

// TestAdversarialOversizedStreamFlushBytesClamped ensures StreamFlushBytes
// cannot exceed MaxOutputBytesCap (and thus never threatens MaxFrameBytes).
func TestAdversarialOversizedStreamFlushBytesClamped(t *testing.T) {
	cfg := (Config{
		StreamFlushBytes: 5 * 1024 * 1024,
	}).withDefaults()
	if cfg.StreamFlushBytes > MaxOutputBytesCap {
		t.Fatalf("StreamFlushBytes = %d > MaxOutputBytesCap (%d)", cfg.StreamFlushBytes, MaxOutputBytesCap)
	}
}

// TestAdversarialBinaryOutputStreamingAndTruncation verifies non-UTF-8 binary
// byte streams do not stall UTF-8 chunking or violate max_output_bytes.
func TestAdversarialBinaryOutputStreamingAndTruncation(t *testing.T) {
	rep := &recordingReporter{}
	collector := newStreamCollector(
		context.Background(),
		"task-binary",
		200, // hard cap 200 bytes
		32,  // small 32-byte chunks
		20*time.Millisecond,
		DefaultReportTimeout,
		rep,
		(Config{}).withDefaults().Logger,
		nil,
	)

	// Mix invalid UTF-8 bytes (0xFF, 0xFE, 0x80, 0xC0, 0xE0 0x80) and valid multi-byte UTF-8.
	binaryBlock := []byte{
		0xFF, 0xFE, 0x80, 0x81, 0xC0, 0xAF, 0x00, 0x01,
		0xE4, 0xB8, 0xAD, // valid '中'
		0xF0, 0x9F, 0x9A, 0x80, // valid '🚀'
		0xE0, 0x80, 0x80, // overlong invalid 3-byte
		0xF5, 0x90, 0x80, 0x80, // out-of-range invalid 4-byte
	}
	var payload []byte
	for len(payload) < 500 {
		payload = append(payload, binaryBlock...)
	}

	collector.Pump(protocol.StreamStdout, strings.NewReader(string(payload)))
	collector.CloseAndFlush()

	if !collector.Truncated() {
		t.Fatal("expected Truncated() == true for 500-byte binary stream with 200-byte cap")
	}
	streams, _, _ := rep.snapshot()
	if len(streams) == 0 {
		t.Fatal("expected non-empty stream chunks for binary output")
	}
	totalLen := 0
	for i, s := range streams {
		if len(s.Chunk) > 32 {
			t.Fatalf("chunk[%d] len = %d > 32", i, len(s.Chunk))
		}
		totalLen += len(s.Chunk)
	}
	if totalLen > 200 || totalLen == 0 {
		t.Fatalf("totalLen = %d, want in (0, 200]", totalLen)
	}
}

// TestAdversarialStalledReporterSmallOutputCloseBounded verifies that even when
// output is smaller than maxPending (so pipes drain before CloseAndFlush), a
// permanently stalled SendExecStream is bounded by ReportTimeout and still
// allows EXEC_DONE to be emitted.
func TestAdversarialStalledReporterSmallOutputCloseBounded(t *testing.T) {
	exec := newHelperExecutor(Config{
		StreamFlushInterval: 20 * time.Millisecond,
		ReportTimeout:       150 * time.Millisecond,
	})

	var doneSeen atomic.Bool
	rep := ReporterFuncs{
		OnStream: func(callCtx context.Context, _ protocol.ExecStreamPayload) error {
			<-callCtx.Done()
			return callCtx.Err()
		},
		OnDone: func(callCtx context.Context, p protocol.ExecDonePayload) error {
			if callCtx.Err() != nil {
				return callCtx.Err()
			}
			if p.Status == protocol.ExecStatusCompleted {
				doneSeen.Store(true)
			}
			return nil
		},
	}

	start := time.Now()
	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-stalled-small-output",
		Command: "echo",
	}, rep)
	elapsed := time.Since(start)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("done = %+v, want completed exit 0", done)
	}
	if !doneSeen.Load() {
		t.Fatal("expected EXEC_DONE to be delivered after stalled SendExecStream timed out")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("elapsed = %v, expected CloseAndFlush to be bounded by ReportTimeout", elapsed)
	}
}

// TestAdversarialLateCancelAfterCompletionDoesNotPoisonReuse ensures a late
// EXEC_CANCEL arriving after a task already completed does not insert a stale
// pending cancel that would break a hypothetical subsequent run of that ID.
func TestAdversarialLateCancelAfterCompletionDoesNotPoisonReuse(t *testing.T) {
	exec := newHelperExecutor(Config{})

	done1 := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-completed-late-cancel",
		Command: "echo",
	}, nil)
	if done1.Status != protocol.ExecStatusCompleted || done1.ExitCode != 0 {
		t.Fatalf("done1 = %+v, want completed", done1)
	}

	// Late EXEC_CANCEL arrives after completion.
	if exec.Cancel("task-completed-late-cancel") {
		t.Fatal("Cancel on already-completed task returned true, want false")
	}

	// Re-executing the same task ID must succeed normally.
	done2 := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-completed-late-cancel",
		Command: "echo",
	}, nil)
	if done2.Status != protocol.ExecStatusCompleted || done2.ExitCode != 0 {
		t.Fatalf("done2 = %+v, want completed (late cancel poisoned task_id!)", done2)
	}
}

// TestAdversarialConcurrentExecuteAndCancelRace fires Execute and HandleCancel
// simultaneously across multiple goroutines (mirroring client.dispatchInbound)
// and verifies cancellation is never lost regardless of scheduling order.
func TestAdversarialConcurrentExecuteAndCancelRace(t *testing.T) {
	exec := New(Config{
		KillGracePeriod: 100 * time.Millisecond,
	})
	exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
		return newFakeManagedProcess(true, false), nil
	}

	const iterations = 40
	for i := 0; i < iterations; i++ {
		taskID := fmt.Sprintf("task-race-%d", i)
		startGate := make(chan struct{})
		doneCh := make(chan protocol.ExecDonePayload, 1)

		go func() {
			<-startGate
			doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
				TaskID:     taskID,
				Command:    "mock-long-command",
				TimeoutSec: 60,
			}, nil)
		}()
		go func() {
			<-startGate
			exec.HandleExecCancel(context.Background(), protocol.ExecCancelPayload{
				TaskID: taskID,
			})
		}()

		close(startGate)

		select {
		case done := <-doneCh:
			if done.Status != protocol.ExecStatusCanceled {
				t.Fatalf("iteration %d: done = %+v, want status=canceled", i, done)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: EXEC_CANCEL was lost in concurrent Execute/HandleCancel race", i)
		}
	}
}

// TestAdversarialShutdownAbortsStalledEmitDoneAttempt1 verifies that Shutdown
// promptly cancels an already-in-flight stalled Attempt 1 of SendExecDone
// instead of hanging for the full ReportTimeout (default 5s).
func TestAdversarialShutdownAbortsStalledEmitDoneAttempt1(t *testing.T) {
	exec := New(Config{
		ReportTimeout:   5 * time.Second,
		EmitDoneTimeout: 15 * time.Second,
	})
	exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
		fp := newFakeManagedProcess(true, false)
		fp.waitCh <- nil
		return fp, nil
	}

	inDoneCh := make(chan struct{}, 1)
	rep := ReporterFuncs{
		OnDone: func(callCtx context.Context, _ protocol.ExecDonePayload) error {
			select {
			case inDoneCh <- struct{}{}:
			default:
			}
			// Simulate a half-open/stalled transport blocking Attempt 1.
			<-callCtx.Done()
			return callCtx.Err()
		},
	}

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-stalled-done-attempt1",
			Command: "mock-fast",
		}, rep)
	}()

	select {
	case <-inDoneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendExecDone Attempt 1 to start")
	}

	sdStart := time.Now()
	sdCtx, sdCancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer sdCancel()
	if err := exec.Shutdown(sdCtx); err != nil {
		t.Fatalf("Shutdown stalled on hanging SendExecDone Attempt 1: %v (elapsed=%v)", err, time.Since(sdStart))
	}
	if elapsed := time.Since(sdStart); elapsed > 500*time.Millisecond {
		t.Fatalf("Shutdown took %v, expected immediate abort of stalled Attempt 1", elapsed)
	}
	<-doneCh
}

// TestAdversarialShutdownAbortsStalledSmallStreamFlush verifies that when a
// running task emits small output (< maxPending) and SendExecStream hangs on a
// stalled transport, Shutdown bounds CloseAndFlush and returns promptly instead
// of blocking for the full 5s ReportTimeout.
func TestAdversarialShutdownAbortsStalledSmallStreamFlush(t *testing.T) {
	exec := New(Config{
		KillGracePeriod:     150 * time.Millisecond,
		StreamFlushInterval: 20 * time.Millisecond,
		ReportTimeout:       5 * time.Second,
		EmitDoneTimeout:     15 * time.Second,
	})
	exec.startFn = func(_ string, _ []string, _ string, _ []string, stdout, _ io.Writer) (managedProcess, error) {
		_, _ = io.WriteString(stdout, "small-output\n")
		return newFakeManagedProcess(true, false), nil
	}

	inStreamCh := make(chan struct{}, 1)
	rep := ReporterFuncs{
		OnStream: func(callCtx context.Context, _ protocol.ExecStreamPayload) error {
			select {
			case inStreamCh <- struct{}{}:
			default:
			}
			<-callCtx.Done()
			return callCtx.Err()
		},
		OnDone: func(callCtx context.Context, _ protocol.ExecDonePayload) error {
			<-callCtx.Done()
			return callCtx.Err()
		},
	}

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-stalled-small-stream-shutdown",
			Command:    "mock-small-stream",
			TimeoutSec: 60,
		}, rep)
	}()

	select {
	case <-inStreamCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendExecStream to enter blocked state")
	}

	sdStart := time.Now()
	sdCtx, sdCancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer sdCancel()
	if err := exec.Shutdown(sdCtx); err != nil {
		t.Fatalf("Shutdown hung on stalled small-output stream/done flush: %v (elapsed=%v)", err, time.Since(sdStart))
	}
	if elapsed := time.Since(sdStart); elapsed > 1*time.Second {
		t.Fatalf("Shutdown took %v, expected bounded abort << 5s ReportTimeout", elapsed)
	}
	<-doneCh
}

// TestAdversarialEmitDoneNoDeadSleepWhenBackoffExceedsRemaining verifies that
// emitDone does not waste the tail of EmitDoneTimeout sleeping when the next
// backoff delay exceeds remaining time and no further retry can occur.
func TestAdversarialEmitDoneNoDeadSleepWhenBackoffExceedsRemaining(t *testing.T) {
	exec := New(Config{
		EmitDoneTimeout:       200 * time.Millisecond,
		EmitDoneRetryInterval: 500 * time.Millisecond,
	})
	exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
		fp := newFakeManagedProcess(true, false)
		fp.waitCh <- nil
		return fp, nil
	}

	var attempts atomic.Int32
	rep := ReporterFuncs{
		OnDone: func(_ context.Context, _ protocol.ExecDonePayload) error {
			attempts.Add(1)
			return client.ErrNotConnected
		},
	}

	start := time.Now()
	_ = exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-no-dead-sleep",
		Command: "mock-fast",
	}, rep)
	elapsed := time.Since(start)

	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	if elapsed > 120*time.Millisecond {
		t.Fatalf("elapsed = %v, emitDone performed a useless dead sleep even though delay(500ms) >= remaining(200ms)", elapsed)
	}
}

// TestAdversarialEarlyCancelTracksRunningTasksDuringDoneRetry verifies that an
// early-canceled task still stays in RunningTasks (with Cancel returning false)
// while its EXEC_DONE(canceled) retries across a transient disconnect.
func TestAdversarialEarlyCancelTracksRunningTasksDuringDoneRetry(t *testing.T) {
	exec := New(Config{
		EmitDoneTimeout:       2 * time.Second,
		EmitDoneRetryInterval: 20 * time.Millisecond,
	})

	exec.HandleExecCancel(context.Background(), protocol.ExecCancelPayload{
		TaskID: "task-early-cancel-retry",
	})

	var (
		attempts       atomic.Int32
		seenInRunning  atomic.Bool
		cancelReturned atomic.Bool
	)
	rep := ReporterFuncs{
		OnDone: func(_ context.Context, p protocol.ExecDonePayload) error {
			if attempts.Add(1) == 1 {
				for _, id := range exec.RunningTasks(context.Background()) {
					if id == p.TaskID {
						seenInRunning.Store(true)
					}
				}
				if exec.Cancel(p.TaskID) {
					cancelReturned.Store(true)
				}
				return client.ErrNotConnected
			}
			return nil
		},
	}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-early-cancel-retry",
		Command: "should-not-run",
	}, rep)

	if done.Status != protocol.ExecStatusCanceled {
		t.Fatalf("done = %+v, want canceled", done)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if !seenInRunning.Load() {
		t.Fatal("expected early-canceled task_id to remain in RunningTasks during EXEC_DONE retry")
	}
	if cancelReturned.Load() {
		t.Fatal("expected Cancel(task_id) to return false during early-cancel EXEC_DONE retry")
	}
	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks after completion = %v, want empty", running)
	}
}
