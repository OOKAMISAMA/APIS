//go:build linux

package executor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func TestBatch5_B4_NormalExitKillsEnvWipedSetsidOrphanAndProtectsExternalSubprocess(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid binary not available")
	}
	if _, err := exec.LookPath("env"); err != nil {
		t.Skip("env binary not available")
	}
	ensurePID1ReaperStarted()

	// Start an external protected subprocess (e.g. updater preflight check) that MUST
	// survive completely untouched while executor cleans up escaped task orphans.
	protectedCmd := exec.Command("/bin/sh", "-c", "sleep 15")
	releaseProtected, err := StartProtectedSubprocess(protectedCmd)
	if err != nil {
		t.Fatalf("StartProtectedSubprocess: %v", err)
	}
	protectedPID := protectedCmd.Process.Pid
	defer func() {
		_ = protectedCmd.Process.Kill()
		_ = protectedCmd.Wait()
		releaseProtected()
	}()

	ex := New(Config{
		WorkDir:        t.TempDir(),
		DefaultTimeout: 5 * time.Second,
	})
	defer ex.Shutdown(context.Background())

	for round := 0; round < 3; round++ {
		pidFile := filepath.Join(t.TempDir(), "escaped.pid")
		cmdStr := "sleep 0.08; env -i setsid /bin/sh -c 'echo $$ > " + pidFile + "; exec sleep 5' </dev/null >/dev/null 2>&1 & sleep 0.03; exit 0"
		done := ex.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "b4-normal-exit-" + strconv.Itoa(round),
			Command: cmdStr,
		}, nil)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
			t.Fatalf("round %d: Execute status=%s exit=%d err=%q, want completed/0",
				round, done.Status, done.ExitCode, done.ErrorMsg)
		}

		// Wait briefly for kernel process teardown after cleanup.
		time.Sleep(150 * time.Millisecond)

		raw, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			if escapedPID, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && escapedPID > 0 {
				if kerr := syscall.Kill(escapedPID, 0); !errors.Is(kerr, syscall.ESRCH) {
					_ = syscall.Kill(escapedPID, syscall.SIGKILL)
					t.Fatalf("B-4 FAILURE (round %d): env-wiped setsid orphan pid=%d survived normal exit", round, escapedPID)
				}
			}
		}

		// Protected external subprocess MUST still be alive!
		if kerr := syscall.Kill(protectedPID, 0); kerr != nil {
			t.Fatalf("B-4 FAILURE (round %d): StartProtectedSubprocess pid=%d was killed (err=%v)", round, protectedPID, kerr)
		}
	}
}

func TestBatch5_B4_SafeSignalPIDRejectsZeroExpectedStartTime(t *testing.T) {
	// Spawn a harmless sleeping child so we have a valid live PID to test against.
	cmd := exec.Command("/bin/sh", "-c", "sleep 5")
	release, err := StartProtectedSubprocess(cmd)
	if err != nil {
		t.Fatalf("StartProtectedSubprocess: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		release()
	}()

	if err := safeSignalPID(cmd.Process.Pid, 0, syscall.SIGTERM); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("B-4 FAILURE: safeSignalPID with expectedStartTime=0 returned %v, want ESRCH", err)
	}
}
