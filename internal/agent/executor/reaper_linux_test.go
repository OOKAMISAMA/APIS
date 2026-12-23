//go:build linux

package executor

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestStatIsOrphanZombie(t *testing.T) {
	cases := []struct {
		name string
		stat string
		want bool
	}{
		{
			name: "orphan zombie with ppid 1",
			stat: "93 (sleep) Z 1 92 92 0 -1 4194304",
			want: true,
		},
		{
			name: "orphan zombie with spaces and nested parens in comm",
			stat: "94 (my (weird) proc) Z 1 92 92 0 -1 4194304",
			want: true,
		},
		{
			name: "live sleeping process with ppid 1",
			stat: "95 (sleep) S 1 92 92 0 -1 4194304",
			want: false,
		},
		{
			name: "zombie with non-1 ppid",
			stat: "96 (sleep) Z 42 42 42 0 -1 4194304",
			want: false,
		},
		{
			name: "dead X state",
			stat: "97 (sleep) X 1 92 92 0 -1 4194304",
			want: false,
		},
		{
			name: "malformed stat without closing paren",
			stat: "98 (broken Z 1 92",
			want: false,
		},
		{
			name: "truncated fields after closing paren",
			stat: "99 (sleep) Z",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := statIsOrphanZombie([]byte(tc.stat), 1); got != tc.want {
				t.Fatalf("statIsOrphanZombie(%q, 1) = %v, want %v", tc.stat, got, tc.want)
			}
		})
	}
}

func TestOrphanReaperTargetedReapingAndManagedProtection(t *testing.T) {
	procDir := t.TempDir()
	writeStat := func(pid, line string) {
		t.Helper()
		dir := filepath.Join(procDir, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o600); err != nil {
			t.Fatalf("write stat %s: %v", pid, err)
		}
	}

	writeStat("1", "1 (apis-agent) S 0 1 1 0 -1 4194304")
	// Managed direct child pinned in zombie state by waitid(WNOWAIT): must NOT be reaped.
	writeStat("92", "92 (sh) Z 1 92 92 0 -1 4194304")
	// Unmanaged orphan zombies reparented to PID 1: MUST be reaped.
	writeStat("93", "93 (sleep) Z 1 92 92 0 -1 4194304")
	writeStat("94", "94 (weird (name)) Z 1 92 92 0 -1 4194304")
	// Live process under PID 1: must NOT be reaped.
	writeStat("95", "95 (tail) S 1 92 92 0 -1 4194304")
	// Zombie under another parent: must NOT be reaped.
	writeStat("96", "96 (other) Z 50 50 50 0 -1 4194304")

	var (
		mu          sync.Mutex
		reapedPIDs  []int
		eintrOnce   = true
		sawBadFlags bool
	)
	fakeWait4 := func(pid int, _ *syscall.WaitStatus, options int, _ *syscall.Rusage) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if options != syscall.WNOHANG {
			sawBadFlags = true
		}
		if pid == 93 && eintrOnce {
			eintrOnce = false
			return 0, syscall.EINTR
		}
		reapedPIDs = append(reapedPIDs, pid)
		return pid, nil
	}

	r := newOrphanReaper(procDir, func() int { return 1 }, fakeWait4)
	r.mu.Lock()
	r.managedPIDs[92] = 1
	r.mu.Unlock()

	gotCount := r.ReapOnce()
	if gotCount != 2 {
		t.Fatalf("ReapOnce() count = %d, want 2", gotCount)
	}
	if sawBadFlags {
		t.Fatal("wait4 called without syscall.WNOHANG")
	}

	sort.Ints(reapedPIDs)
	want := []int{93, 94}
	if !reflect.DeepEqual(reapedPIDs, want) {
		t.Fatalf("reaped PIDs = %v, want %v", reapedPIDs, want)
	}
}

func TestOrphanReaperPIDReuseTokenGuard(t *testing.T) {
	procDir := t.TempDir()
	orphanDir := filepath.Join(procDir, "301")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphanDir, "stat"), []byte("301 (sleep) Z 1 200 200 0 -1 4194304"), 0o600); err != nil {
		t.Fatalf("write stat: %v", err)
	}

	var reaped []int
	r := newOrphanReaper(procDir, func() int { return 1 }, func(pid int, _ *syscall.WaitStatus, _ int, _ *syscall.Rusage) (int, error) {
		reaped = append(reaped, pid)
		return pid, nil
	})

	// Simulate PID 200 registered under token 1, then reused and re-registered under token 2.
	r.mu.Lock()
	r.managedPIDs[200] = 2
	r.mu.Unlock()

	// Stale Unregister with token 1 must NOT delete token 2's entry,
	// while still triggering orphan reap of PID 301.
	r.Unregister(200, 1)

	r.mu.Lock()
	tok, exists := r.managedPIDs[200]
	r.mu.Unlock()
	if !exists || tok != 2 {
		t.Fatalf("stale Unregister deleted reused PID 200: exists=%v tok=%d", exists, tok)
	}
	if len(reaped) != 1 || reaped[0] != 301 {
		t.Fatalf("Unregister did not reap orphan 301: reaped=%v", reaped)
	}

	// Matching Unregister with token 2 removes PID 200 cleanly.
	r.Unregister(200, 2)
	r.mu.Lock()
	_, stillExists := r.managedPIDs[200]
	r.mu.Unlock()
	if stillExists {
		t.Fatal("matching Unregister did not remove PID 200")
	}
}

func TestOrphanReaperNonPID1FastPath(t *testing.T) {
	var wait4Calls atomic.Int32
	r := newOrphanReaper("/proc", func() int { return 12345 }, func(pid int, _ *syscall.WaitStatus, _ int, _ *syscall.Rusage) (int, error) {
		wait4Calls.Add(1)
		return pid, nil
	})

	r.EnsureStarted()
	r.startMu.Lock()
	started := r.started
	r.startMu.Unlock()
	if started {
		t.Fatal("reaper started despite getpid() != 1")
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	pid, token, err := r.StartAndRegister(cmd)
	if err != nil {
		t.Fatalf("StartAndRegister fast path failed: %v", err)
	}
	if pid != 0 || token != 0 {
		t.Fatalf("non-PID-1 fast path returned pid=%d token=%d, want 0, 0", pid, token)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd.Wait failed: %v", err)
	}
	r.Unregister(cmd.Process.Pid, token)

	if n := r.ReapOnce(); n != 0 {
		t.Fatalf("non-PID-1 ReapOnce() = %d, want 0", n)
	}
	if wait4Calls.Load() != 0 {
		t.Fatalf("non-PID-1 invoked wait4 %d times, want 0", wait4Calls.Load())
	}
}

func TestOrphanReaperConcurrentShortLivedRace(t *testing.T) {
	var (
		mu             sync.Mutex
		activeManaged  = make(map[int]bool)
		stolenManaged  atomic.Int32
		reapCallErrors atomic.Int32
	)

	// Guard wait4 so if the reaper ever targets any currently-managed PID, fail immediately.
	guardedWait4 := func(pid int, wstatus *syscall.WaitStatus, options int, rusage *syscall.Rusage) (int, error) {
		mu.Lock()
		isManaged := activeManaged[pid]
		mu.Unlock()
		if isManaged {
			stolenManaged.Add(1)
			return 0, syscall.ECHILD
		}
		return syscall.Wait4(pid, wstatus, options, rusage)
	}

	r := newOrphanReaper("/proc", func() int { return 1 }, guardedWait4)
	r.EnsureStarted()
	defer r.Stop()

	stopSpam := make(chan struct{})
	var spamWG sync.WaitGroup
	spamWG.Add(1)
	go func() {
		defer spamWG.Done()
		for {
			select {
			case <-stopSpam:
				return
			default:
				r.Trigger()
				r.ReapOnce()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	const workers = 6
	const iters = 8
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				script := "exit 0"
				expectNonZero := (i%2 == 1)
				if expectNonZero {
					script = "exit 7"
				}
				cmd := exec.Command("/bin/sh", "-c", script)
				configureProcessGroup(cmd)

				pid, token, err := r.StartAndRegister(cmd)
				if err != nil {
					t.Errorf("worker %d iter %d StartAndRegister: %v", workerID, i, err)
					return
				}
				if pid <= 0 || token == 0 {
					t.Errorf("worker %d iter %d expected positive pid/token, got pid=%d token=%d", workerID, i, pid, token)
					return
				}

				mu.Lock()
				activeManaged[pid] = true
				mu.Unlock()

				waitErr := cmd.Wait()

				mu.Lock()
				delete(activeManaged, pid)
				mu.Unlock()

				r.Unregister(pid, token)

				if !expectNonZero && waitErr != nil {
					reapCallErrors.Add(1)
					t.Errorf("worker %d iter %d unexpected cmd.Wait error (possible ECHILD steal): %v", workerID, i, waitErr)
				}
				if expectNonZero {
					var exitErr *exec.ExitError
					if waitErr == nil {
						reapCallErrors.Add(1)
						t.Errorf("worker %d iter %d expected exit 7 error, got nil", workerID, i)
					} else if !isExitCode(waitErr, 7) {
						reapCallErrors.Add(1)
						t.Errorf("worker %d iter %d expected exit 7, got %v (%T)", workerID, i, waitErr, exitErr)
					}
				}
			}
		}(w)
	}

	wg.Wait()
	close(stopSpam)
	spamWG.Wait()

	if stolen := stolenManaged.Load(); stolen != 0 {
		t.Fatalf("orphan reaper attempted to reap %d managed PID(s)", stolen)
	}
	if errs := reapCallErrors.Load(); errs != 0 {
		t.Fatalf("observed %d cmd.Wait errors under concurrent reaping", errs)
	}

	r.mu.Lock()
	leaked := len(r.managedPIDs)
	r.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("managedPIDs leaked %d entries after all children exited", leaked)
	}

	// Verify Stop() is idempotent and cleanly terminates the reaper goroutine.
	r.Stop()
	r.Stop()
}

func isExitCode(err error, want int) bool {
	code, ok := extractPlatformExitCode(err)
	return ok && code == want
}

func TestBatch4_R11_SubreaperDoesNotStealUnregisteredDirectChild(t *testing.T) {
	procDir := t.TempDir()
	writeStat := func(pid, line string) {
		t.Helper()
		dir := filepath.Join(procDir, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(line), 0o600); err != nil {
			t.Fatalf("write stat %s: %v", pid, err)
		}
	}

	// Simulate non-PID-1 agent (PID 500) running with PR_SET_CHILD_SUBREAPER enabled.
	const agentPID = 500
	// Unregistered external exec.Command child (e.g. updater preflight check) in zombie state:
	// MUST NEVER be reaped by ReapOnce!
	writeStat("601", "601 (apis-agent-new) Z 500 601 500 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 11111")
	// Tracked executor orphan descendant (registered in reapableOrphans with matching StartTime=22222):
	// MUST be reaped.
	writeStat("602", "602 (sleep) Z 500 602 602 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 22222")
	// Executor orphan sharing a known task PGID (700): MUST be reaped.
	writeStat("603", "603 (sub) Z 500 700 700 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 33333")
	// PID-reuse safety: PID 604 registered with StartTime=44444, but current proc has StartTime=99999:
	// MUST NOT be reaped.
	writeStat("604", "604 (other) Z 500 604 604 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 99999")

	var (
		mu         sync.Mutex
		reapedPIDs []int
	)
	r := newOrphanReaper(procDir, func() int { return agentPID }, func(pid int, _ *syscall.WaitStatus, _ int, _ *syscall.Rusage) (int, error) {
		mu.Lock()
		reapedPIDs = append(reapedPIDs, pid)
		mu.Unlock()
		return pid, nil
	})
	r.subreaper.Store(true)
	r.RegisterReapableOrphan(602, 22222)
	r.RegisterTaskPGID(700)
	r.RegisterReapableOrphan(604, 44444)

	got := r.ReapOnce()
	if got != 2 {
		t.Fatalf("ReapOnce() = %d, want 2 (reaped=%v)", got, reapedPIDs)
	}
	sort.Ints(reapedPIDs)
	want := []int{602, 603}
	if !reflect.DeepEqual(reapedPIDs, want) {
		t.Fatalf("R-11 FAILURE: reapedPIDs = %v, want %v (must never steal unregistered 601 or mismatched starttime 604)", reapedPIDs, want)
	}
}
