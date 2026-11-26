//go:build linux

package executor

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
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
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		state := attachProcessGroup(cmd)

		if err := state.waitExit(cmd); err != nil {
			t.Fatalf("waitExit fallback on %v returned error: %v", waitidErr, err)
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
