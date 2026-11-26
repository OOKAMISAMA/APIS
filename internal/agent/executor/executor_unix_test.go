//go:build unix

package executor

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func TestUnixSetpgidTimeoutKillsTrappedGrandchildNoZombie(t *testing.T) {
	const grace = 300 * time.Millisecond
	exec := New(Config{
		KillGracePeriod:     grace,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	readyCh := make(chan [2]int, 1)
	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "PIDS:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						p1, _ := strconv.Atoi(parts[1])
						p2, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{p1, p2}:
						default:
						}
					}
				}
			}
		},
	}

	// Both parent shell and grandchild trap SIGTERM so SIGTERM alone cannot kill
	// them; the executor MUST escalate to SIGKILL on -pgid after KillGracePeriod.
	cmd := `trap '' TERM; (trap '' TERM; sleep 30) & gc=$!; echo "PIDS:$$:$gc"; wait`

	start := time.Now()
	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-unix-trapped-pgid",
			Command:    cmd,
			TimeoutSec: 1,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shell & grandchild PIDs")
	}
	shellPID, grandPID := pids[0], pids[1]

	done := <-doneCh
	elapsed := time.Since(start)

	if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want timeout", done)
	}
	if elapsed < time.Second+grace-50*time.Millisecond {
		t.Fatalf("elapsed = %v, expected >= timeout(1s) + grace(%v)", elapsed, grace)
	}

	waitUntil(t, 2*time.Second, "shell PID reaped and gone", func() bool {
		return !pidAlive(shellPID) && !pidIsZombie(shellPID)
	})
	waitUntil(t, 2*time.Second, "grandchild PID killed and gone", func() bool {
		return !pidAlive(grandPID) && !pidIsZombie(grandPID)
	})
}

func TestUnixStdinDevNullDoesNotHang(t *testing.T) {
	exec := New(Config{})
	rep := &recordingReporter{}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:     "task-unix-stdin",
		Command:    `if read line; then echo "GOT:$line"; else echo "EOF"; fi`,
		TimeoutSec: 5,
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("done = %+v, want completed exit 0", done)
	}
	if got := strings.TrimSpace(rep.combined(protocol.StreamStdout)); got != "EOF" {
		t.Fatalf("stdout = %q, want EOF", got)
	}
}

func TestUnixCancelKillsProcessGroupImmediately(t *testing.T) {
	exec := New(Config{
		KillGracePeriod:     5 * time.Second,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	readyCh := make(chan [2]int, 1)
	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "PIDS:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						p1, _ := strconv.Atoi(parts[1])
						p2, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{p1, p2}:
						default:
						}
					}
				}
			}
		},
	}

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-unix-cancel",
			Command:    `sleep 30 & gc=$!; echo "PIDS:$$:$gc"; wait`,
			TimeoutSec: 60,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shell & grandchild PIDs")
	}

	cancelAt := time.Now()
	if !exec.Cancel("task-unix-cancel") {
		t.Fatal("Cancel returned false")
	}

	done := <-doneCh
	if done.Status != protocol.ExecStatusCanceled || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want canceled", done)
	}
	if elapsed := time.Since(cancelAt); elapsed > 2*time.Second {
		t.Fatalf("cancel latency = %v, expected immediate SIGTERM termination", elapsed)
	}
	waitUntil(t, 2*time.Second, "shell gone", func() bool { return !pidAlive(pids[0]) && !pidIsZombie(pids[0]) })
	waitUntil(t, 2*time.Second, "grandchild gone", func() bool { return !pidAlive(pids[1]) && !pidIsZombie(pids[1]) })
}

// Case C (approved plan §5.1): parent shell responds to SIGTERM and exits first,
// while a grandchild ignores SIGTERM (`trap ” TERM`). On Linux waitid(WNOWAIT)
// keeps the leader PID/PGID pinned until KillGracePeriod expires and SIGKILL to
// -pgid kills the grandchild, after which the leader is reaped with zero zombies
// or surviving orphans.
func TestUnixParentExitsOnSIGTERMTrappedGrandchildKilledBySIGKILL(t *testing.T) {
	const grace = 300 * time.Millisecond
	exec := New(Config{
		KillGracePeriod:     grace,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	readyCh := make(chan [2]int, 1)
	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "PIDS:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						p1, _ := strconv.Atoi(parts[1])
						p2, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{p1, p2}:
						default:
						}
					}
				}
			}
		},
	}

	// Parent shell does NOT trap SIGTERM and exits immediately when SIGTERM hits
	// -pgid; grandchild sets SIGTERM=SIG_IGN (inherited across exec) and sleeps.
	cmd := `(trap '' TERM; exec sleep 30) & gc=$!; echo "PIDS:$$:$gc"; wait`

	start := time.Now()
	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-unix-case-c",
			Command:    cmd,
			TimeoutSec: 1,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shell & grandchild PIDs")
	}
	shellPID, grandPID := pids[0], pids[1]

	done := <-doneCh
	elapsed := time.Since(start)

	if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want timeout", done)
	}
	if elapsed < time.Second+grace-50*time.Millisecond {
		t.Fatalf("elapsed = %v, expected >= timeout(1s) + grace(%v) while PGID pinned for surviving grandchild", elapsed, grace)
	}

	waitUntil(t, 2*time.Second, "parent shell reaped and gone", func() bool {
		return !pidAlive(shellPID) && !pidIsZombie(shellPID)
	})
	waitUntil(t, 2*time.Second, "trapped grandchild killed by SIGKILL and gone", func() bool {
		return !pidAlive(grandPID) && !pidIsZombie(grandPID)
	})
	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks = %v, want empty", running)
	}
}

// Case D (approved plan §5.1): main shell exits normally right after printing
// output, while a background grandchild (`echo ok; sleep 60 &`) continues to
// hold stdout/stderr pipes open. The executor must keep PGID pinned until
// timeout, then clean up -pgid and reap the shell with no zombie/orphan left.
func TestUnixShellExitsEarlyBackgroundGrandchildHoldingPipeTimedOutAndCleaned(t *testing.T) {
	exec := New(Config{
		KillGracePeriod:     300 * time.Millisecond,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	readyCh := make(chan [2]int, 1)
	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "PIDS:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						p1, _ := strconv.Atoi(parts[1])
						p2, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{p1, p2}:
						default:
						}
					}
				}
			}
		},
	}

	cmd := `echo ok; sleep 60 & gc=$!; echo "PIDS:$$:$gc"`

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-unix-case-d",
			Command:    cmd,
			TimeoutSec: 1,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shell & background grandchild PIDs")
	}
	shellPID, grandPID := pids[0], pids[1]

	done := <-doneCh
	if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want timeout", done)
	}
	if stdout := rep.combined(protocol.StreamStdout); !strings.Contains(stdout, "ok") {
		t.Fatalf("stdout = %q, want substring %q", stdout, "ok")
	}

	waitUntil(t, 2*time.Second, "main shell reaped and gone", func() bool {
		return !pidAlive(shellPID) && !pidIsZombie(shellPID)
	})
	waitUntil(t, 2*time.Second, "background grandchild cleaned via -pgid", func() bool {
		return !pidAlive(grandPID) && !pidIsZombie(grandPID)
	})
	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks = %v, want empty", running)
	}
}
