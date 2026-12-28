//go:build linux

package executor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestLinuxWaitidSiginfoSizeAndConstants(t *testing.T) {
	var siginfo [16]uint64
	if got := unsafe.Sizeof(siginfo); got != 128 {
		t.Fatalf("siginfo buffer size = %d, want 128", got)
	}
	if linuxWaitidWEXITED != 0x00000004 {
		t.Fatalf("linuxWaitidWEXITED = %#x, want 0x4", linuxWaitidWEXITED)
	}
	if linuxWaitidWNOWAIT != 0x01000000 {
		t.Fatalf("linuxWaitidWNOWAIT = %#x, want 0x01000000", linuxWaitidWNOWAIT)
	}
}

func TestStatMatchesLivePGID(t *testing.T) {
	cases := []struct {
		name string
		stat string
		pgid int
		want bool
	}{
		{
			name: "live sleeping process in matching pgid",
			stat: "4210 (sleep) S 1 4200 4200 0 -1 4194304",
			pgid: 4200,
			want: true,
		},
		{
			name: "comm containing spaces and parentheses",
			stat: "4211 (my (weird) proc) R 1 4200 4200 0 -1 4194304",
			pgid: 4200,
			want: true,
		},
		{
			name: "zombie process in matching pgid ignored",
			stat: "4200 (sh) Z 100 4200 4200 0 -1 4194304",
			pgid: 4200,
			want: false,
		},
		{
			name: "dead process X in matching pgid ignored",
			stat: "4212 (sleep) X 1 4200 4200 0 -1 4194304",
			pgid: 4200,
			want: false,
		},
		{
			name: "dead process lowercase x in matching pgid ignored",
			stat: "4214 (sleep) x 1 4200 4200 0 -1 4194304",
			pgid: 4200,
			want: false,
		},
		{
			name: "live process in different pgid",
			stat: "4213 (sleep) S 1 9999 9999 0 -1 4194304",
			pgid: 4200,
			want: false,
		},
		{
			name: "malformed stat line",
			stat: "broken",
			pgid: 4200,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := statMatchesLivePGID([]byte(tc.stat), tc.pgid); got != tc.want {
				t.Fatalf("statMatchesLivePGID(%q, %d) = %v, want %v", tc.stat, tc.pgid, got, tc.want)
			}
		})
	}
}

func TestLinuxProcGroupHasOtherLiveMember(t *testing.T) {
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

	// Only zombie leader present -> false.
	writeStat("4200", "4200 (sh) Z 100 4200 4200 0 -1 4194304")
	s := &platformProcessState{pgid: 4200}
	if s.linuxProcGroupHasOtherLiveMember(procDir) {
		t.Fatal("expected false when only pinned zombie leader is in pgid")
	}

	// Add a live grandchild in pgid 4200 -> true and cached in lastLivePID.
	writeStat("4210", "4210 (sleep) S 1 4200 4200 0 -1 4194304")
	if !s.linuxProcGroupHasOtherLiveMember(procDir) {
		t.Fatal("expected true when live grandchild is in pgid")
	}
	if got := s.lastLivePID.Load(); got != 4210 {
		t.Fatalf("lastLivePID = %d, want 4210", got)
	}

	// Second check hits cached fast-path and stays true.
	if !s.linuxProcGroupHasOtherLiveMember(procDir) {
		t.Fatal("expected true on cached fast-path")
	}

	// Grandchild turns zombie -> cache invalidated -> false.
	writeStat("4210", "4210 (sleep) Z 1 4200 4200 0 -1 4194304")
	if s.linuxProcGroupHasOtherLiveMember(procDir) {
		t.Fatal("expected false after grandchild turned zombie")
	}
	if got := s.lastLivePID.Load(); got != 0 {
		t.Fatalf("lastLivePID = %d, want 0 after invalidation", got)
	}

	// Missing /proc directory -> conservative true fallback.
	if !s.linuxProcGroupHasOtherLiveMember(filepath.Join(procDir, "nonexistent")) {
		t.Fatal("expected conservative true when proc root is unavailable")
	}
}

func TestLinuxWaitExitFallsBackToReapOnWaitidErrors(t *testing.T) {
	orig := waitIDNoReapFn
	t.Cleanup(func() { waitIDNoReapFn = orig })

	for _, waitidErr := range []error{syscall.ENOSYS, syscall.EPERM, syscall.EACCES, syscall.EINVAL} {
		waitIDNoReapFn = func(int) error { return waitidErr }

		cmd := exec.Command("/bin/sh", "-c", "exit 0")
		configureProcessGroup(cmd)
		// M-04: Start via startManagedCmd so the child PID is atomically
		// registered in defaultOrphanReaper.managedPIDs before exit, preventing
		// a prior test's SIGCHLD orphan reaper from stealing the exit status
		// (ECHILD) when attachProcessGroup registers the task PGID.
		pid, token, err := startManagedCmd(cmd)
		if err != nil {
			t.Fatalf("startManagedCmd failed: %v", err)
		}
		state := attachProcessGroup(cmd, "")
		state.setReaperRegistration(pid, token)

		waitErr := state.waitExit(cmd)
		state.cleanup()
		if !state.reaped.Load() && pid > 0 && token != 0 {
			finishManagedPID(pid, token)
		}

		if waitErr != nil {
			t.Fatalf("waitExit fallback on %v returned error: %v", waitidErr, waitErr)
		}
		if !state.reaped.Load() {
			t.Fatalf("waitExit fallback on %v did not reap child via cmd.Wait()", waitidErr)
		}
		if !state.leaderExited.Load() {
			t.Fatalf("waitExit fallback on %v did not mark leaderExited", waitidErr)
		}
	}

	// Nil receiver must not panic.
	var nilState *platformProcessState
	if err := nilState.waitExit(nil); err != nil {
		t.Fatalf("nilState.waitExit(nil) = %v, want nil", err)
	}
	if err := nilState.reap(nil); err != nil {
		t.Fatalf("nilState.reap(nil) = %v, want nil", err)
	}
}

func TestLinuxSetsidEscapedDescendantKilledOnTimeout(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid binary not available")
	}
	ensurePID1ReaperStarted()

	pidFile := filepath.Join(t.TempDir(), "escaped.pid")
	cmdStr := "setsid sh -c 'echo $$ > " + pidFile + "; trap \"\" TERM; sleep 30' & wait"
	proc, err := startOSProcess("/bin/sh", []string{"-c"}, cmdStr, os.Environ(), nil, nil)
	if err != nil {
		t.Fatalf("startOSProcess: %v", err)
	}
	defer proc.Cleanup()

	exitDone := make(chan struct{})
	go func() {
		_ = proc.WaitExit()
		close(exitDone)
	}()

	var escapedPID int
	for i := 0; i < 40; i++ {
		if raw, rerr := os.ReadFile(pidFile); rerr == nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && n > 0 {
				escapedPID = n
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if escapedPID <= 0 {
		t.Fatal("setsid grandchild did not start in time")
	}

	_, _ = terminateProcessGroup(proc, exitDone, false, 300*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if kerr := syscall.Kill(escapedPID, 0); errors.Is(kerr, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(escapedPID, syscall.SIGKILL)
	t.Fatalf("BUG-06 FAILURE: setsid escaped descendant pid=%d survived terminateProcessGroup", escapedPID)
}

// isolateProcRootForMemoryTest redirects linuxProcRoot to an empty temp dir
// during tests that measure process-wide runtime.MemStats.TotalAlloc on the
// output-streaming path. This prevents periodic host /proc scans (hundreds of
// unrelated PIDs on shared Linux CI runners) from skewing cumulative allocation
// checks while keeping real subprocess pipes and streamCollector fully active.
// Callers must not use t.Parallel() and must complete all Execute calls before
// test cleanup runs.
func isolateProcRootForMemoryTest(t *testing.T) {
	t.Helper()
	orig := linuxProcRoot
	linuxProcRoot = t.TempDir()
	t.Cleanup(func() {
		linuxProcRoot = orig
	})
}
