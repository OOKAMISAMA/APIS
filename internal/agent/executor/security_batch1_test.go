package executor

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func TestBatch1_SEC01_ExecutorBlocksRelativeProtectedTargetsBeforeSpawn(t *testing.T) {
	t.Parallel()

	var spawned atomic.Int32
	exec := New(Config{WorkDir: "/"})
	exec.startFn = func(shell string, shellArgs []string, command string, env []string, stdout, stderr io.Writer) (managedProcess, error) {
		spawned.Add(1)
		t.Errorf("SECURITY FAILURE: subprocess spawned for blocked command %q", command)
		return nil, context.Canceled
	}

	cases := []string{
		`rm -rf etc`,
		`find . -delete`,
		`chmod -R 777 etc`,
		`if true; then cd /; fi; rm -rf *`,
		`false || cd /; rm -rf *`,
		`rm -rf /proc/self/root/etc`,
		`mke2fs -F /dev/sda1`,
		`env -S 'rm\_-rf\_/etc'`,
		`printf cm0gLXJmIC8gLS1uby1wcmVzZXJ2ZS1yb290 | base64 -d | sh`,
	}

	for i, cmd := range cases {
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "sec01-task-" + string(rune('a'+i)),
			Command: cmd,
		}, nil)
		if done.Status != protocol.ExecStatusError {
			t.Fatalf("Execute(%q) status=%s, want ERROR (blocked by local L3 guard)", cmd, done.Status)
		}
		if !strings.Contains(done.ErrorMsg, "blocked by local L3 AST guard") && !strings.Contains(done.ErrorMsg, "blocked") {
			t.Fatalf("Execute(%q) err=%q, expected local L3 block message", cmd, done.ErrorMsg)
		}
	}

	if got := spawned.Load(); got != 0 {
		t.Fatalf("expected 0 subprocess spawns for blocked payloads, got %d", got)
	}
}

func TestBatch1_SEC01_ExecutorExplicitWorkDirPropagatedToL3AndProcess(t *testing.T) {
	t.Parallel()

	// 1. Explicit root WorkDir "/" blocks relative `rm -rf etc` and `find . -delete`.
	execRoot := New(Config{WorkDir: "/"})
	execRoot.startDirFn = func(_ string, _ []string, command string, _ string, _ []string, _, _ io.Writer) (managedProcess, error) {
		t.Errorf("SECURITY FAILURE: subprocess spawned with WorkDir=/ for %q", command)
		return nil, context.Canceled
	}
	for _, cmd := range []string{`rm -rf etc`, `find . -delete`} {
		done := execRoot.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "sec01-root-" + cmd,
			Command: cmd,
		}, nil)
		if done.Status != protocol.ExecStatusError || !strings.Contains(done.ErrorMsg, "blocked by local L3 AST guard") {
			t.Fatalf("WorkDir=/ Execute(%q) = %+v, want local L3 block", cmd, done)
		}
	}

	// 2. Explicit safe WorkDir "/var/lib/apis-agent" passes identical workDir to startDirFn.
	var capturedDir string
	execSafe := New(Config{WorkDir: "/var/lib/apis-agent"})
	execSafe.startDirFn = func(_ string, _ []string, _ string, workDir string, _ []string, _, _ io.Writer) (managedProcess, error) {
		capturedDir = workDir
		return nil, context.Canceled
	}
	_ = execSafe.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "sec01-safe-dir",
		Command: `echo ok`,
	}, nil)
	if capturedDir != "/var/lib/apis-agent" {
		t.Fatalf("startDirFn received workDir=%q, want /var/lib/apis-agent", capturedDir)
	}
}
