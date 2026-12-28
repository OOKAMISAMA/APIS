package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// Compile-time checks: *client.Client directly satisfies executor.Reporter, and
// Executor's callback methods wire directly into client.Config without adapters.
var (
	_ Reporter = (*client.Client)(nil)
	_          = func(e *Executor) client.Config {
		return client.Config{
			OnExecReq:            e.HandleExecReq,
			OnExecCancel:         e.HandleExecCancel,
			RunningTasksProvider: e.RunningTasks,
		}
	}
)

const helperEnvFlag = "APIS_EXECUTOR_HELPER"

// TestHelperProcess is not a real test; it acts as a cross-platform subprocess
// harness invoked by Executor tests via os.Args[0].
func TestHelperProcess(t *testing.T) {
	if os.Getenv(helperEnvFlag) != "1" {
		return
	}

	sep := -1
	for i, arg := range os.Args {
		if arg == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(os.Args) {
		os.Exit(2)
	}

	directive := os.Args[sep+1]
	parts := strings.SplitN(directive, ":", 2)
	mode := parts[0]
	arg := ""
	if len(parts) == 2 {
		arg = parts[1]
	}

	switch mode {
	case "echo":
		_, _ = io.WriteString(os.Stdout, "hello stdout\n")
		_, _ = io.WriteString(os.Stderr, "hello stderr\n")
		os.Exit(0)

	case "empty":
		os.Exit(0)

	case "exit":
		code, _ := strconv.Atoi(arg)
		os.Exit(code)

	case "stdin-eof":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "stdin err: %v\n", err)
			os.Exit(3)
		}
		_, _ = fmt.Fprintf(os.Stdout, "EOF:%d\n", len(data))
		os.Exit(0)

	case "env":
		envMap := make(map[string]string)
		for _, kv := range os.Environ() {
			if idx := strings.IndexByte(kv, '='); idx > 0 {
				envMap[kv[:idx]] = kv[idx+1:]
			}
		}
		enc, _ := json.Marshal(envMap)
		_, _ = os.Stdout.Write(enc)
		os.Exit(0)

	case "sleep":
		ms, _ := strconv.Atoi(arg)
		if ms <= 0 {
			ms = 30000
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		os.Exit(0)

	case "grandchild-sleep":
		// Record grandchild PID and sleep indefinitely until killed.
		if arg != "" {
			_ = os.WriteFile(arg, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		time.Sleep(60 * time.Second)
		os.Exit(0)

	case "spawn-grandchild":
		// Spawn a grandchild in the same process group / Job Object.
		pidFile := arg
		gc := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "grandchild-sleep:"+pidFile)
		gc.Env = os.Environ()
		gc.Stdin = nil
		if err := gc.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "spawn grandchild failed: %v\n", err)
			os.Exit(4)
		}
		// Wait until grandchild writes its PID file so we know it is running.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = fmt.Fprintf(os.Stdout, "READY:%d:%d\n", os.Getpid(), gc.Process.Pid)
		_ = os.Stdout.Sync()
		_ = gc.Wait()
		os.Exit(0)

	case "spawn-orphan-pipe":
		// Parent spawns a grandchild that inherits stdout and sleeps, then parent
		// exits immediately without waiting, testing the alreadyReaped=true path.
		pidFile := arg
		gc := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "grandchild-sleep:"+pidFile)
		gc.Env = os.Environ()
		gc.Stdin = nil
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "spawn orphan failed: %v\n", err)
			os.Exit(4)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = fmt.Fprintf(os.Stdout, "READY:%d:%d\n", os.Getpid(), gc.Process.Pid)
		_ = os.Stdout.Sync()
		os.Exit(0)

	case "flood":
		totalBytes, _ := strconv.Atoi(arg)
		if totalBytes <= 0 {
			totalBytes = 32 * 1024 * 1024
		}
		block := bytes.Repeat([]byte("A"), 64*1024)
		written := 0
		for written < totalBytes {
			n := len(block)
			if totalBytes-written < n {
				n = totalBytes - written
			}
			_, err := os.Stdout.Write(block[:n])
			if err != nil {
				os.Exit(5)
			}
			written += n
		}
		os.Exit(0)

	case "flood-both":
		// Interleave stdout and stderr flooding.
		totalPerStream, _ := strconv.Atoi(arg)
		if totalPerStream <= 0 {
			totalPerStream = 8 * 1024 * 1024
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			block := bytes.Repeat([]byte("O"), 16*1024)
			for rem := totalPerStream; rem > 0; {
				n := len(block)
				if rem < n {
					n = rem
				}
				_, _ = os.Stdout.Write(block[:n])
				rem -= n
			}
		}()
		go func() {
			defer wg.Done()
			block := bytes.Repeat([]byte("E"), 16*1024)
			for rem := totalPerStream; rem > 0; {
				n := len(block)
				if rem < n {
					n = rem
				}
				_, _ = os.Stderr.Write(block[:n])
				rem -= n
			}
		}()
		wg.Wait()
		os.Exit(0)

	case "exact-bytes":
		n, _ := strconv.Atoi(arg)
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("X"), n))
		os.Exit(0)

	case "utf8-4kb-boundary":
		// 4095 ASCII bytes + 3-byte Chinese char '中' + 4-byte emoji '🚀' + trailing text.
		// '中' straddles the 4096-byte boundary!
		var buf bytes.Buffer
		buf.Write(bytes.Repeat([]byte("a"), 4095))
		buf.WriteString("中🚀运维排障正常")
		buf.Write(bytes.Repeat([]byte("b"), 4094))
		buf.WriteString("🔥é")
		_, _ = os.Stdout.Write(buf.Bytes())
		os.Exit(0)

	case "utf8-timer-split":
		// Emit the first byte of '中' (0xE4), sleep past flushInterval, then emit 0xB8, 0xAD.
		runeBytes := []byte("中")
		_, _ = os.Stdout.Write([]byte("prefix-"))
		_, _ = os.Stdout.Write(runeBytes[:1])
		time.Sleep(180 * time.Millisecond)
		_, _ = os.Stdout.Write(runeBytes[1:])
		_, _ = os.Stdout.Write([]byte("-suffix"))
		os.Exit(0)

	case "utf8-cap-boundary":
		// 9 ASCII bytes + 3-byte '中' + extra bytes -> with max_output_bytes=10,
		// must emit only 9 ASCII bytes (valid UTF-8) and set truncated=true.
		_, _ = os.Stdout.Write([]byte("123456789中extra"))
		os.Exit(0)

	case "slow-chunks":
		// Emit small chunks separated by > 100ms to verify timer-based flushing.
		for i := 1; i <= 3; i++ {
			_, _ = fmt.Fprintf(os.Stdout, "tick-%d\n", i)
			if i < 3 {
				time.Sleep(160 * time.Millisecond)
			}
		}
		os.Exit(0)

	case "burst-4kb":
		// Emit 12 KiB then sleep 600ms; verifies 4 KiB threshold flushes BEFORE
		// waiting for the slow timer.
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("Z"), 12*1024))
		time.Sleep(600 * time.Millisecond)
		os.Exit(0)

	default:
		os.Exit(9)
	}
}

func newHelperExecutor(cfg Config) *Executor {
	cfg.Shell = os.Args[0]
	cfg.ShellArgs = []string{"-test.run=^TestHelperProcess$", "--"}
	base := cfg.BaseEnv
	if base == nil {
		base = os.Environ()
	}
	cfg.BaseEnv = append(append([]string(nil), base...), helperEnvFlag+"=1")
	return New(cfg)
}

type recordingReporter struct {
	mu      sync.Mutex
	streams []protocol.ExecStreamPayload
	dones   []protocol.ExecDonePayload
	times   []time.Time
	onChunk func(protocol.ExecStreamPayload)
}

func (r *recordingReporter) SendExecStream(_ context.Context, p protocol.ExecStreamPayload) error {
	r.mu.Lock()
	r.streams = append(r.streams, p)
	r.times = append(r.times, time.Now())
	cb := r.onChunk
	r.mu.Unlock()
	if cb != nil {
		cb(p)
	}
	return nil
}

func (r *recordingReporter) SendExecDone(_ context.Context, p protocol.ExecDonePayload) error {
	r.mu.Lock()
	r.dones = append(r.dones, p)
	r.mu.Unlock()
	return nil
}

func (r *recordingReporter) snapshot() ([]protocol.ExecStreamPayload, []protocol.ExecDonePayload, []time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := append([]protocol.ExecStreamPayload(nil), r.streams...)
	d := append([]protocol.ExecDonePayload(nil), r.dones...)
	tm := append([]time.Time(nil), r.times...)
	return s, d, tm
}

func (r *recordingReporter) combined(stream protocol.StreamType) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, s := range r.streams {
		if s.Stream == stream {
			b.WriteString(s.Chunk)
		}
	}
	return b.String()
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func TestConfigDefaultsAndClamping(t *testing.T) {
	cfg := (Config{}).withDefaults()
	if cfg.KillGracePeriod != 5*time.Second {
		t.Fatalf("KillGracePeriod = %v, want 5s", cfg.KillGracePeriod)
	}
	if cfg.StreamFlushInterval != 100*time.Millisecond {
		t.Fatalf("StreamFlushInterval = %v, want 100ms", cfg.StreamFlushInterval)
	}
	if cfg.StreamFlushBytes != 4096 {
		t.Fatalf("StreamFlushBytes = %d, want 4096", cfg.StreamFlushBytes)
	}
	if cfg.MaxOutputBytesCap != 1048576 {
		t.Fatalf("MaxOutputBytesCap = %d, want 1048576", cfg.MaxOutputBytesCap)
	}
	if cfg.DefaultTimeout != 60*time.Second {
		t.Fatalf("DefaultTimeout = %v, want 60s", cfg.DefaultTimeout)
	}
	if cfg.MaxTimeout != 300*time.Second {
		t.Fatalf("MaxTimeout = %v, want 300s", cfg.MaxTimeout)
	}
	if cfg.EmitDoneTimeout != 15*time.Second {
		t.Fatalf("EmitDoneTimeout = %v, want 15s", cfg.EmitDoneTimeout)
	}
	if cfg.EmitDoneRetryInterval != 200*time.Millisecond {
		t.Fatalf("EmitDoneRetryInterval = %v, want 200ms", cfg.EmitDoneRetryInterval)
	}

	// Oversized caps must be clamped down to protocol hard ceilings.
	over := (Config{
		MaxOutputBytesCap: 50 * 1024 * 1024,
		MaxTimeout:        999 * time.Second,
		DefaultTimeout:    999 * time.Second,
	}).withDefaults()
	if over.MaxOutputBytesCap != 1048576 {
		t.Fatalf("clamped MaxOutputBytesCap = %d, want 1048576", over.MaxOutputBytesCap)
	}
	if over.MaxTimeout != 300*time.Second {
		t.Fatalf("clamped MaxTimeout = %v, want 300s", over.MaxTimeout)
	}
	if over.DefaultTimeout != 300*time.Second {
		t.Fatalf("clamped DefaultTimeout = %v, want 300s", over.DefaultTimeout)
	}

	if got := cfg.effectiveTimeout(protocol.ExecReqPayload{TimeoutSec: 0}); got != 60*time.Second {
		t.Fatalf("effectiveTimeout(0) = %v, want 60s", got)
	}
	if got := cfg.effectiveTimeout(protocol.ExecReqPayload{TimeoutSec: -5}); got != 60*time.Second {
		t.Fatalf("effectiveTimeout(-5) = %v, want 60s", got)
	}
	if got := cfg.effectiveTimeout(protocol.ExecReqPayload{TimeoutSec: 500}); got != 300*time.Second {
		t.Fatalf("effectiveTimeout(500) = %v, want 300s", got)
	}
	if got := cfg.effectiveMaxOutputBytes(protocol.ExecReqPayload{MaxOutputBytes: -100}); got != 1048576 {
		t.Fatalf("effectiveMaxOutputBytes(-100) = %d, want 1048576", got)
	}
	if got := cfg.effectiveMaxOutputBytes(protocol.ExecReqPayload{MaxOutputBytes: 10 * 1024 * 1024}); got != 1048576 {
		t.Fatalf("effectiveMaxOutputBytes(10MiB) = %d, want 1048576", got)
	}
}

func TestDefaultShellRealCommand(t *testing.T) {
	exec := New(Config{})
	rep := &recordingReporter{}
	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-real-shell",
		Command: "echo apis-shell-ok",
	}, rep)
	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("unexpected done: %+v", done)
	}
	if !strings.Contains(rep.combined(protocol.StreamStdout), "apis-shell-ok") {
		t.Fatalf("stdout = %q, want substring apis-shell-ok", rep.combined(protocol.StreamStdout))
	}
}

func TestNonInteractiveStdinEOF(t *testing.T) {
	exec := newHelperExecutor(Config{})
	rep := &recordingReporter{}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:     "task-stdin-eof",
		Command:    "stdin-eof",
		TimeoutSec: 5,
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("unexpected done: %+v", done)
	}
	if got := strings.TrimSpace(rep.combined(protocol.StreamStdout)); got != "EOF:0" {
		t.Fatalf("stdout = %q, want EOF:0", got)
	}
}

func TestNonInteractiveEnvAndOverrides(t *testing.T) {
	baseEnv := append(os.Environ(),
		"TERM=xterm-256color",
		"PAGER=less",
		"KEEP_BASE_VAR=from-host",
	)
	exec := newHelperExecutor(Config{BaseEnv: baseEnv})
	rep := &recordingReporter{}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-env",
		Command: "env",
		Env: map[string]string{
			"CUSTOM_REQ_VAR": "from-req",
			"PAGER":          "custom-pager",
			"BAD=KEY":        "should-be-ignored",
			"":               "empty-key-ignored",
		},
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("unexpected done: %+v", done)
	}

	var gotEnv map[string]string
	if err := json.Unmarshal([]byte(rep.combined(protocol.StreamStdout)), &gotEnv); err != nil {
		t.Fatalf("unmarshal env JSON: %v (raw=%q)", err, rep.combined(protocol.StreamStdout))
	}

	getCI := func(k string) string {
		if v, ok := gotEnv[k]; ok {
			return v
		}
		for ek, ev := range gotEnv {
			if strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	}

	checks := map[string]string{
		"DEBIAN_FRONTEND":          "noninteractive",
		"APT_LISTCHANGES_FRONTEND": "none",
		"TERM":                     "dumb",
		"GIT_TERMINAL_PROMPT":      "0",
		"GIT_PAGER":                "cat",
		"SYSTEMD_PAGER":            "cat",
		"PIP_NO_INPUT":             "1",
		"PAGER":                    "custom-pager", // EXEC_REQ.env overrides default
		"CUSTOM_REQ_VAR":           "from-req",
		"KEEP_BASE_VAR":            "from-host",
	}
	for k, want := range checks {
		if got := getCI(k); got != want {
			t.Errorf("env %s = %q, want %q", k, got, want)
		}
	}
}

func TestStdoutStderrStreamingExitCodeAndEmptyOutput(t *testing.T) {
	exec := newHelperExecutor(Config{})

	t.Run("stdout and stderr with monotonic seq", func(t *testing.T) {
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-echo",
			Command: "echo",
		}, rep)

		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 || done.Truncated {
			t.Fatalf("unexpected done: %+v", done)
		}
		streams, dones, _ := rep.snapshot()
		if len(dones) != 1 || dones[0] != done {
			t.Fatalf("dones = %+v, want [%+v]", dones, done)
		}
		for i, s := range streams {
			if s.TaskID != "task-echo" {
				t.Fatalf("chunk[%d].TaskID = %q", i, s.TaskID)
			}
			if s.Seq != int64(i+1) {
				t.Fatalf("chunk[%d].Seq = %d, want %d", i, s.Seq, i+1)
			}
		}
		if got := rep.combined(protocol.StreamStdout); got != "hello stdout\n" {
			t.Fatalf("stdout = %q, want %q", got, "hello stdout\n")
		}
		if got := rep.combined(protocol.StreamStderr); got != "hello stderr\n" {
			t.Fatalf("stderr = %q, want %q", got, "hello stderr\n")
		}
	})

	t.Run("empty output emits zero stream chunks", func(t *testing.T) {
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-empty",
			Command: "empty",
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
			t.Fatalf("unexpected done: %+v", done)
		}
		streams, dones, _ := rep.snapshot()
		if len(streams) != 0 {
			t.Fatalf("got %d stream chunks for empty output, want 0: %+v", len(streams), streams)
		}
		if len(dones) != 1 {
			t.Fatalf("got %d EXEC_DONE, want 1", len(dones))
		}
	})

	t.Run("non-zero exit code reports completed with exit code", func(t *testing.T) {
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-exit-42",
			Command: "exit:42",
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 42 {
			t.Fatalf("done = %+v, want completed exit_code=42", done)
		}
	})
}

func TestFlushBy100msIntervalAnd4KBThreshold(t *testing.T) {
	t.Run("100ms interval flushes small chunks incrementally", func(t *testing.T) {
		exec := newHelperExecutor(Config{
			StreamFlushInterval: 100 * time.Millisecond,
			StreamFlushBytes:    4096,
		})
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-slow-chunks",
			Command: "slow-chunks",
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
			t.Fatalf("unexpected done: %+v", done)
		}
		streams, _, _ := rep.snapshot()
		if len(streams) < 3 {
			t.Fatalf("expected >= 3 incremental chunks flushed on 100ms timer, got %d: %+v", len(streams), streams)
		}
		if got := rep.combined(protocol.StreamStdout); got != "tick-1\ntick-2\ntick-3\n" {
			t.Fatalf("combined stdout = %q", got)
		}
	})

	t.Run("4KB buffer threshold flushes immediately without waiting for timer", func(t *testing.T) {
		// Use a long flush interval (5s) so any immediate flush MUST come from the 4KB threshold.
		exec := newHelperExecutor(Config{
			StreamFlushInterval: 5 * time.Second,
			StreamFlushBytes:    4096,
		})
		firstChunkCh := make(chan time.Time, 1)
		rep := &recordingReporter{
			onChunk: func(p protocol.ExecStreamPayload) {
				select {
				case firstChunkCh <- time.Now():
				default:
				}
			},
		}
		doneCh := make(chan struct {
			done protocol.ExecDonePayload
			at   time.Time
		}, 1)
		go func() {
			d := exec.Execute(context.Background(), protocol.ExecReqPayload{
				TaskID:  "task-burst-4kb",
				Command: "burst-4kb",
			}, rep)
			doneCh <- struct {
				done protocol.ExecDonePayload
				at   time.Time
			}{done: d, at: time.Now()}
		}()

		var firstAt time.Time
		select {
		case firstAt = <-firstChunkCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for immediate 4KB threshold flush")
		}

		res := <-doneCh
		done := res.done
		// Command sleeps 600ms after writing 12 KiB while StreamFlushInterval is 5s.
		// Measuring doneAt - firstAt proves the first 4 KiB chunk flushed immediately
		// before the sleep finished, without being skewed by Windows -race subprocess startup.
		if lead := res.at.Sub(firstAt); lead < 200*time.Millisecond {
			t.Fatalf("first 4KB chunk arrived only %v before process exit; expected immediate flush before 600ms sleep finished", lead)
		}
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
			t.Fatalf("unexpected done: %+v", done)
		}
		streams, _, _ := rep.snapshot()
		if len(streams) < 3 {
			t.Fatalf("expected >= 3 chunks of <= 4096 bytes for 12KiB output, got %d", len(streams))
		}
		for i, s := range streams {
			if len(s.Chunk) > 4096 {
				t.Fatalf("chunk[%d] len = %d > 4096", i, len(s.Chunk))
			}
		}
	})
}

func TestUTF8BoundarySafeStreamingAndTruncation(t *testing.T) {
	t.Run("multi-byte UTF-8 straddling 4KB chunk boundaries", func(t *testing.T) {
		exec := newHelperExecutor(Config{
			StreamFlushBytes:    4096,
			StreamFlushInterval: 50 * time.Millisecond,
		})
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-utf8-4kb",
			Command: "utf8-4kb-boundary",
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 || done.Truncated {
			t.Fatalf("unexpected done: %+v", done)
		}
		streams, _, _ := rep.snapshot()
		if len(streams) < 2 {
			t.Fatalf("expected >= 2 chunks, got %d", len(streams))
		}
		for i, s := range streams {
			if !utf8.ValidString(s.Chunk) {
				t.Fatalf("chunk[%d] is not valid UTF-8: %x", i, []byte(s.Chunk))
			}
			if len(s.Chunk) > 4096 {
				t.Fatalf("chunk[%d] len = %d > 4096", i, len(s.Chunk))
			}
		}
		want := strings.Repeat("a", 4095) + "中🚀运维排障正常" + strings.Repeat("b", 4094) + "🔥é"
		if got := rep.combined(protocol.StreamStdout); got != want {
			t.Fatalf("reconstructed UTF-8 mismatch: len=%d want=%d", len(got), len(want))
		}
	})

	t.Run("multi-byte UTF-8 split across 100ms timer flush", func(t *testing.T) {
		exec := newHelperExecutor(Config{
			StreamFlushInterval: 60 * time.Millisecond,
			StreamFlushBytes:    4096,
		})
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-utf8-timer",
			Command: "utf8-timer-split",
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
			t.Fatalf("unexpected done: %+v", done)
		}
		streams, _, _ := rep.snapshot()
		for i, s := range streams {
			if !utf8.ValidString(s.Chunk) {
				t.Fatalf("chunk[%d] broke UTF-8 across timer flush: %x", i, []byte(s.Chunk))
			}
		}
		if got := rep.combined(protocol.StreamStdout); got != "prefix-中-suffix" {
			t.Fatalf("combined = %q, want %q", got, "prefix-中-suffix")
		}
	})

	t.Run("multi-byte UTF-8 straddling hard max_output_bytes truncation cap", func(t *testing.T) {
		exec := newHelperExecutor(Config{})
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:         "task-utf8-cap",
			Command:        "utf8-cap-boundary",
			MaxOutputBytes: 10, // falls right after 1st byte of '中'
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 || !done.Truncated {
			t.Fatalf("unexpected done: %+v (want truncated=true)", done)
		}
		streams, _, _ := rep.snapshot()
		for i, s := range streams {
			if !utf8.ValidString(s.Chunk) {
				t.Fatalf("chunk[%d] is not valid UTF-8 after truncation: %x", i, []byte(s.Chunk))
			}
		}
		if got := rep.combined(protocol.StreamStdout); got != "123456789" {
			t.Fatalf("truncated stdout = %q, want %q", got, "123456789")
		}
	})

	t.Run("tiny cap smaller than single UTF-8 rune does not deadlock or corrupt", func(t *testing.T) {
		exec := newHelperExecutor(Config{})
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:         "task-utf8-tiny",
			Command:        "utf8-cap-boundary",
			MaxOutputBytes: 2,
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || !done.Truncated {
			t.Fatalf("unexpected done: %+v", done)
		}
		if got := rep.combined(protocol.StreamStdout); got != "12" {
			t.Fatalf("got %q, want %q", got, "12")
		}
	})
}

func TestExactMaxOutputBytesNotTruncated(t *testing.T) {
	exec := newHelperExecutor(Config{})
	rep := &recordingReporter{}

	const exact = 8192
	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:         "task-exact",
		Command:        fmt.Sprintf("exact-bytes:%d", exact),
		MaxOutputBytes: exact,
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("unexpected done: %+v", done)
	}
	if done.Truncated {
		t.Fatalf("expected Truncated=false when output == MaxOutputBytes (%d)", exact)
	}
	if got := len(rep.combined(protocol.StreamStdout)); got != exact {
		t.Fatalf("emitted len = %d, want %d", got, exact)
	}
}

func TestHugeOutput1MBHardCapAndBoundedMemory(t *testing.T) {
	isolateProcRootForMemoryTest(t)
	exec := newHelperExecutor(Config{})

	var (
		totalEmitted atomic.Int64
		chunkCount   atomic.Int64
		lastSeq      atomic.Int64
		badOrder     atomic.Bool
		oversized    atomic.Bool
	)

	rep := ReporterFuncs{
		OnStream: func(_ context.Context, p protocol.ExecStreamPayload) error {
			prev := lastSeq.Swap(p.Seq)
			if p.Seq != prev+1 {
				badOrder.Store(true)
			}
			if len(p.Chunk) > protocol.StreamFlushBufferBytes {
				oversized.Store(true)
			}
			totalEmitted.Add(int64(len(p.Chunk)))
			chunkCount.Add(1)
			return nil
		},
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	// Child writes 40 MiB of continuous stdout; executor must cap at 1 MiB and
	// discard the remaining 39 MiB in O(1) memory without blocking or OOMing.
	const floodBytes = 40 * 1024 * 1024
	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:     "task-huge-output",
		Command:    fmt.Sprintf("flood:%d", floodBytes),
		TimeoutSec: 30,
	}, rep)

	runtime.GC()
	runtime.ReadMemStats(&after)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("unexpected done: %+v", done)
	}
	if !done.Truncated {
		t.Fatalf("expected Truncated=true for %d-byte output", floodBytes)
	}
	if badOrder.Load() {
		t.Fatal("EXEC_STREAM seq numbers were not strictly monotonic")
	}
	if oversized.Load() {
		t.Fatal("an EXEC_STREAM chunk exceeded 4096 bytes")
	}
	if got := totalEmitted.Load(); got != protocol.DefaultMaxOutputBytes {
		t.Fatalf("total emitted bytes = %d, want %d (1 MiB)", got, protocol.DefaultMaxOutputBytes)
	}
	if chunkCount.Load() < 256 {
		t.Fatalf("chunkCount = %d, expected >= 256 (1 MiB / 4 KiB)", chunkCount.Load())
	}

	// Verify live heap AND cumulative allocations stayed far below the 40 MiB output,
	// proving excess bytes past 1 MiB are discarded in O(1) memory without heap growth.
	var heapGrowth uint64
	if after.HeapAlloc > before.HeapAlloc {
		heapGrowth = after.HeapAlloc - before.HeapAlloc
	}
	const maxAllowedHeapGrowth = 8 * 1024 * 1024
	if heapGrowth > maxAllowedHeapGrowth {
		t.Fatalf("live heap grew by %d bytes after 40 MiB output (limit %d bytes)", heapGrowth, maxAllowedHeapGrowth)
	}
	totalAllocDelta := after.TotalAlloc - before.TotalAlloc
	const maxAllowedTotalAlloc = 16 * 1024 * 1024
	if totalAllocDelta > maxAllowedTotalAlloc {
		t.Fatalf("cumulative TotalAlloc grew by %d bytes for 40 MiB flood (limit %d bytes)", totalAllocDelta, maxAllowedTotalAlloc)
	}
}

func TestCombinedStdoutStderr1MBHardCap(t *testing.T) {
	exec := newHelperExecutor(Config{})

	var (
		totalBytes atomic.Int64
		stdoutSeen atomic.Int64
		stderrSeen atomic.Int64
	)
	rep := ReporterFuncs{
		OnStream: func(_ context.Context, p protocol.ExecStreamPayload) error {
			totalBytes.Add(int64(len(p.Chunk)))
			if p.Stream == protocol.StreamStdout {
				stdoutSeen.Add(int64(len(p.Chunk)))
			} else if p.Stream == protocol.StreamStderr {
				stderrSeen.Add(int64(len(p.Chunk)))
			}
			return nil
		},
	}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:         "task-combined-cap",
		Command:        fmt.Sprintf("flood-both:%d", 4*1024*1024),
		MaxOutputBytes: 256 * 1024,
		TimeoutSec:     30,
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("unexpected done: %+v", done)
	}
	if !done.Truncated {
		t.Fatal("expected Truncated=true for combined stdout+stderr exceeding cap")
	}
	if got := totalBytes.Load(); got > 256*1024 || got == 0 {
		t.Fatalf("combined emitted bytes = %d, want in (0, %d]", got, 256*1024)
	}
}

func TestTimeoutTerminatesChildAndGrandchildNoResidue(t *testing.T) {
	exec := newHelperExecutor(Config{
		KillGracePeriod:     150 * time.Millisecond,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	readyCh := make(chan [2]int, 1)

	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "READY:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						cPID, _ := strconv.Atoi(parts[1])
						gPID, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{cPID, gPID}:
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
			TaskID:     "task-timeout-tree",
			Command:    "spawn-grandchild:" + pidFile,
			TimeoutSec: 4,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for child + grandchild to start")
	}

	childPID, grandPID := pids[0], pids[1]
	if !pidAlive(childPID) || !pidAlive(grandPID) {
		t.Fatalf("expected both child(%d) and grandchild(%d) alive before timeout", childPID, grandPID)
	}

	var done protocol.ExecDonePayload
	select {
	case done = <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Execute to return after timeout")
	}

	if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want status=timeout exit_code=-1", done)
	}

	waitUntil(t, 2*time.Second, "child process dead", func() bool { return !pidAlive(childPID) })
	waitUntil(t, 2*time.Second, "grandchild process dead", func() bool { return !pidAlive(grandPID) })

	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks = %v, want empty", running)
	}
}

func TestCancelTerminatesImmediatelyIncludingGrandchild(t *testing.T) {
	exec := newHelperExecutor(Config{
		KillGracePeriod:     5 * time.Second,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	pidFile := filepath.Join(t.TempDir(), "grandchild-cancel.pid")
	readyCh := make(chan [2]int, 1)

	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "READY:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						cPID, _ := strconv.Atoi(parts[1])
						gPID, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{cPID, gPID}:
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
			TaskID:     "task-cancel-tree",
			Command:    "spawn-grandchild:" + pidFile,
			TimeoutSec: 60,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child + grandchild to start")
	}
	childPID, grandPID := pids[0], pids[1]

	// Verify RunningTasks reports the active task before cancellation.
	running := exec.RunningTasks(context.Background())
	if len(running) != 1 || running[0] != "task-cancel-tree" {
		t.Fatalf("RunningTasks = %v, want [task-cancel-tree]", running)
	}

	cancelAt := time.Now()
	exec.HandleExecCancel(context.Background(), protocol.ExecCancelPayload{TaskID: "task-cancel-tree"})
	// Duplicate cancel must be idempotent and safe.
	_ = exec.Cancel("task-cancel-tree")

	var done protocol.ExecDonePayload
	select {
	case done = <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled Execute to return")
	}

	cancelLatency := time.Since(cancelAt)
	if cancelLatency > 2*time.Second {
		t.Fatalf("cancel took %v, expected immediate termination (<< 5s grace period)", cancelLatency)
	}
	if done.Status != protocol.ExecStatusCanceled || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want status=canceled exit_code=-1", done)
	}

	waitUntil(t, 2*time.Second, "child dead after cancel", func() bool { return !pidAlive(childPID) })
	waitUntil(t, 2*time.Second, "grandchild dead after cancel", func() bool { return !pidAlive(grandPID) })

	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks after cancel = %v, want empty", running)
	}
}

// fakeManagedProcess deterministically simulates SIGTERM / KillGracePeriod /
// SIGKILL, waitid(WNOWAIT) PGID pinning, and surviving-grandchild scenarios
// across all OSes.
type fakeManagedProcess struct {
	gracefulCalls        atomic.Int32
	forceCalls           atomic.Int32
	reapCalls            atomic.Int32
	reapedBeforeGraceful atomic.Bool
	reapedBeforeForce    atomic.Bool
	cleanupCalls         atomic.Int32

	waitCh           chan error
	exitOnGraceful   bool
	groupStaysAlive  bool
	groupAliveAtomic atomic.Bool

	reapMu  sync.Mutex
	waitErr error
}

func newFakeManagedProcess(exitOnGraceful, groupStaysAliveAfterParent bool) *fakeManagedProcess {
	p := &fakeManagedProcess{
		waitCh:          make(chan error, 1),
		exitOnGraceful:  exitOnGraceful,
		groupStaysAlive: groupStaysAliveAfterParent,
	}
	p.groupAliveAtomic.Store(true)
	return p
}

func (f *fakeManagedProcess) WaitExit() error {
	err := <-f.waitCh
	f.reapMu.Lock()
	f.waitErr = err
	f.reapMu.Unlock()
	return nil
}

func (f *fakeManagedProcess) Reap() error {
	f.reapCalls.Add(1)
	f.reapMu.Lock()
	err := f.waitErr
	f.reapMu.Unlock()
	return err
}

func (f *fakeManagedProcess) SignalGraceful() error {
	if f.reapCalls.Load() > 0 {
		f.reapedBeforeGraceful.Store(true)
	}
	f.gracefulCalls.Add(1)
	if f.exitOnGraceful {
		if !f.groupStaysAlive {
			f.groupAliveAtomic.Store(false)
		}
		select {
		case f.waitCh <- errors.New("terminated by SIGTERM"):
		default:
		}
	}
	return nil
}

func (f *fakeManagedProcess) SignalForce() error {
	if f.reapCalls.Load() > 0 {
		f.reapedBeforeForce.Store(true)
	}
	f.forceCalls.Add(1)
	f.groupAliveAtomic.Store(false)
	select {
	case f.waitCh <- errors.New("killed by SIGKILL"):
	default:
	}
	return nil
}

func (f *fakeManagedProcess) GroupAlive() bool {
	return f.groupAliveAtomic.Load()
}

func (f *fakeManagedProcess) CleanupDescendants() {}

func (f *fakeManagedProcess) ExtractExitCode(waitErr error) (int, bool) {
	if waitErr == nil {
		return 0, true
	}
	return -1, false
}

func (f *fakeManagedProcess) Cleanup() {
	f.cleanupCalls.Add(1)
}

func TestTerminationEscalationSIGTERMToSIGKILL(t *testing.T) {
	t.Run("exits cleanly on SIGTERM without escalating to SIGKILL", func(t *testing.T) {
		fp := newFakeManagedProcess(true, false)
		exec := New(Config{
			DefaultTimeout:  60 * time.Millisecond,
			KillGracePeriod: 500 * time.Millisecond,
		})
		exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
			return fp, nil
		}

		start := time.Now()
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-sigterm-ok",
			Command: "mock",
		}, nil)

		if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
			t.Fatalf("done = %+v, want timeout", done)
		}
		if fp.gracefulCalls.Load() != 1 {
			t.Fatalf("gracefulCalls = %d, want 1", fp.gracefulCalls.Load())
		}
		if fp.forceCalls.Load() != 0 {
			t.Fatalf("forceCalls = %d, want 0 (should not SIGKILL after graceful exit)", fp.forceCalls.Load())
		}
		if fp.reapCalls.Load() != 1 {
			t.Fatalf("reapCalls = %d, want 1", fp.reapCalls.Load())
		}
		if fp.reapedBeforeGraceful.Load() {
			t.Fatal("Reap was called before SignalGraceful (PGID reuse race)")
		}
		if fp.cleanupCalls.Load() != 1 {
			t.Fatalf("cleanupCalls = %d, want 1", fp.cleanupCalls.Load())
		}
		if elapsed := time.Since(start); elapsed >= 400*time.Millisecond {
			t.Fatalf("elapsed = %v, should not have waited full grace period", elapsed)
		}
	})

	t.Run("ignores SIGTERM -> waits KillGracePeriod -> escalates to SIGKILL", func(t *testing.T) {
		fp := newFakeManagedProcess(false, false)
		const grace = 140 * time.Millisecond
		exec := New(Config{
			DefaultTimeout:  40 * time.Millisecond,
			KillGracePeriod: grace,
		})
		exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
			return fp, nil
		}

		start := time.Now()
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-sigkill-escalate",
			Command: "mock",
		}, nil)
		elapsed := time.Since(start)

		if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
			t.Fatalf("done = %+v, want timeout", done)
		}
		if fp.gracefulCalls.Load() != 1 {
			t.Fatalf("gracefulCalls = %d, want 1", fp.gracefulCalls.Load())
		}
		if fp.forceCalls.Load() < 1 {
			t.Fatalf("forceCalls = %d, want >= 1", fp.forceCalls.Load())
		}
		if fp.reapCalls.Load() != 1 {
			t.Fatalf("reapCalls = %d, want 1", fp.reapCalls.Load())
		}
		if fp.reapedBeforeGraceful.Load() || fp.reapedBeforeForce.Load() {
			t.Fatal("Reap was called before signal sequence completed (PGID reuse race)")
		}
		if elapsed < grace {
			t.Fatalf("elapsed = %v < grace %v (must wait grace period before SIGKILL)", elapsed, grace)
		}
	})

	t.Run("parent exits on SIGTERM while grandchild ignores SIGTERM -> keeps PGID pinned until SIGKILL then reaps once", func(t *testing.T) {
		fp := newFakeManagedProcess(true, true)
		const grace = 140 * time.Millisecond
		exec := New(Config{
			DefaultTimeout:  40 * time.Millisecond,
			KillGracePeriod: grace,
		})
		exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
			return fp, nil
		}

		start := time.Now()
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-grandchild-trapped",
			Command: "mock",
		}, nil)
		elapsed := time.Since(start)

		if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
			t.Fatalf("done = %+v, want timeout", done)
		}
		if fp.gracefulCalls.Load() != 1 {
			t.Fatalf("gracefulCalls = %d, want 1", fp.gracefulCalls.Load())
		}
		if fp.forceCalls.Load() < 1 {
			t.Fatalf("forceCalls = %d, want >= 1 to kill surviving grandchild in group", fp.forceCalls.Load())
		}
		if fp.reapCalls.Load() != 1 {
			t.Fatalf("reapCalls = %d, want 1", fp.reapCalls.Load())
		}
		if fp.reapedBeforeGraceful.Load() || fp.reapedBeforeForce.Load() {
			t.Fatal("Reap was called before SIGKILL finished (PGID reuse race when parent exited early)")
		}
		if fp.GroupAlive() {
			t.Fatal("expected process group to be dead after SIGKILL")
		}
		if elapsed < grace {
			t.Fatalf("elapsed = %v < grace %v", elapsed, grace)
		}
	})
}

func TestValidationDuplicateTaskAndShutdown(t *testing.T) {
	exec := newHelperExecutor(Config{})

	t.Run("empty task_id returns error", func(t *testing.T) {
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "   ",
			Command: "echo",
		}, nil)
		if done.Status != protocol.ExecStatusError || done.ExitCode != -1 {
			t.Fatalf("done = %+v, want error", done)
		}
	})

	t.Run("empty command emits EXEC_DONE error", func(t *testing.T) {
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-empty-cmd",
			Command: "   ",
		}, rep)
		if done.Status != protocol.ExecStatusError || done.ExitCode != -1 {
			t.Fatalf("done = %+v, want error", done)
		}
		_, dones, _ := rep.snapshot()
		if len(dones) != 1 || dones[0].Status != protocol.ExecStatusError {
			t.Fatalf("dones = %+v, want 1 error EXEC_DONE", dones)
		}
	})

	t.Run("cancel unknown task returns false", func(t *testing.T) {
		if exec.Cancel("does-not-exist") {
			t.Fatal("Cancel(unknown) = true, want false")
		}
		if exec.Cancel("") {
			t.Fatal("Cancel(empty) = true, want false")
		}
	})

	t.Run("duplicate active task_id is rejected without disturbing original", func(t *testing.T) {
		rep1 := &recordingReporter{}
		done1Ch := make(chan protocol.ExecDonePayload, 1)
		go func() {
			done1Ch <- exec.Execute(context.Background(), protocol.ExecReqPayload{
				TaskID:     "task-dup",
				Command:    "sleep:5000",
				TimeoutSec: 30,
			}, rep1)
		}()

		waitUntil(t, 2*time.Second, "task-dup registered", func() bool {
			for _, id := range exec.RunningTasks(context.Background()) {
				if id == "task-dup" {
					return true
				}
			}
			return false
		})

		rep2 := &recordingReporter{}
		done2 := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-dup",
			Command: "echo",
		}, rep2)
		if done2.Status != protocol.ExecStatusError || !strings.Contains(done2.ErrorMsg, "already running") {
			t.Fatalf("duplicate done2 = %+v, want already running error", done2)
		}
		// Must not emit a conflicting EXEC_DONE on the wire for the active task.
		_, dones2, _ := rep2.snapshot()
		if len(dones2) != 0 {
			t.Fatalf("duplicate task emitted %d EXEC_DONE frames, want 0", len(dones2))
		}

		// Original task must still be running and cancelable.
		if !exec.Cancel("task-dup") {
			t.Fatal("original task-dup was unexpectedly removed")
		}
		done1 := <-done1Ch
		if done1.Status != protocol.ExecStatusCanceled {
			t.Fatalf("done1 = %+v, want canceled", done1)
		}
	})

	t.Run("Shutdown cancels all concurrent tasks and waits for cleanup", func(t *testing.T) {
		e2 := newHelperExecutor(Config{})
		var wg sync.WaitGroup
		const n = 3
		statuses := make([]protocol.ExecStatus, n)
		for i := 0; i < n; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				done := e2.Execute(context.Background(), protocol.ExecReqPayload{
					TaskID:     fmt.Sprintf("task-sd-%d", i),
					Command:    "sleep:15000",
					TimeoutSec: 60,
				}, nil)
				statuses[i] = done.Status
			}()
		}

		waitUntil(t, 3*time.Second, "all 3 tasks running", func() bool {
			return len(e2.RunningTasks(context.Background())) == n
		})

		sdCtx, sdCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sdCancel()
		if err := e2.Shutdown(sdCtx); err != nil {
			t.Fatalf("Shutdown err: %v", err)
		}
		wg.Wait()

		for i, st := range statuses {
			if st != protocol.ExecStatusCanceled {
				t.Fatalf("task %d status = %q, want canceled", i, st)
			}
		}
		if len(e2.RunningTasks(context.Background())) != 0 {
			t.Fatalf("RunningTasks after Shutdown = %v, want empty", e2.RunningTasks(context.Background()))
		}
	})
}

func TestStartFailureReturnsError(t *testing.T) {
	exec := New(Config{
		Shell: "/nonexistent-apis-shell-binary-xyz",
	})
	rep := &recordingReporter{}
	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-bad-shell",
		Command: "echo hi",
	}, rep)
	if done.Status != protocol.ExecStatusError || done.ExitCode != -1 || done.ErrorMsg == "" {
		t.Fatalf("done = %+v, want error status with message", done)
	}
	_, dones, _ := rep.snapshot()
	if len(dones) != 1 || dones[0].Status != protocol.ExecStatusError {
		t.Fatalf("dones = %+v, want 1 error EXEC_DONE", dones)
	}
}

func TestSplitUTF8Safe(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{"empty", nil, 0},
		{"ascii", []byte("hello"), 5},
		{"complete 2-byte", []byte("aé"), len("aé")},
		{"complete 3-byte", []byte("a中"), len("a中")},
		{"complete 4-byte", []byte("a🚀"), len("a🚀")},
		{"incomplete 2-byte", []byte{'a', 0xC3}, 1},
		{"incomplete 3-byte (1 of 3)", []byte{'a', 'b', 0xE4}, 2},
		{"incomplete 3-byte (2 of 3)", []byte{'a', 'b', 0xE4, 0xB8}, 2},
		{"incomplete 4-byte (1 of 4)", []byte{'a', 0xF0}, 1},
		{"incomplete 4-byte (2 of 4)", []byte{'a', 0xF0, 0x9F}, 1},
		{"incomplete 4-byte (3 of 4)", []byte{'a', 0xF0, 0x9F, 0x9A}, 1},
		{"invalid leading byte 0xFF", []byte{0xFF}, 1},
		{"stray continuation byte", []byte{0x80}, 1},
		{"four stray continuation bytes", []byte{0x80, 0x80, 0x80, 0x80}, 4},
		{"broken sequence followed by ASCII", []byte{0xE4, ' '}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := splitUTF8Safe(tc.in); got != tc.want {
				t.Fatalf("splitUTF8Safe(%x) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestReporterErrorsAndStreamBeforeDoneOrdering(t *testing.T) {
	exec := newHelperExecutor(Config{})

	var (
		doneSeen        atomic.Bool
		streamAfterDone atomic.Bool
		streamCalls     atomic.Int32
		doneCalls       atomic.Int32
	)
	rep := ReporterFuncs{
		OnStream: func(_ context.Context, _ protocol.ExecStreamPayload) error {
			streamCalls.Add(1)
			if doneSeen.Load() {
				streamAfterDone.Store(true)
			}
			// Simulate transient transport disconnect during streaming.
			return errors.New("simulated transient disconnect")
		},
		OnDone: func(_ context.Context, _ protocol.ExecDonePayload) error {
			doneSeen.Store(true)
			doneCalls.Add(1)
			return nil
		},
	}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-reporter-err",
		Command: "echo",
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("done = %+v, want completed exit 0", done)
	}
	if streamCalls.Load() == 0 {
		t.Fatal("expected at least 1 SendExecStream call")
	}
	if doneCalls.Load() != 1 {
		t.Fatalf("doneCalls = %d, want 1", doneCalls.Load())
	}
	if streamAfterDone.Load() {
		t.Fatal("SendExecStream was invoked AFTER SendExecDone")
	}
}

func TestContextCancelTerminatesChildAndGrandchild(t *testing.T) {
	exec := newHelperExecutor(Config{
		KillGracePeriod:     2 * time.Second,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	pidFile := filepath.Join(t.TempDir(), "grandchild-ctx.pid")
	readyCh := make(chan [2]int, 1)
	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "READY:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						cPID, _ := strconv.Atoi(parts[1])
						gPID, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{cPID, gPID}:
						default:
						}
					}
				}
			}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(ctx, protocol.ExecReqPayload{
			TaskID:     "task-ctx-cancel",
			Command:    "spawn-grandchild:" + pidFile,
			TimeoutSec: 60,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child + grandchild")
	}

	cancel()
	done := <-doneCh
	if done.Status != protocol.ExecStatusCanceled || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want canceled", done)
	}
	waitUntil(t, 2*time.Second, "child dead", func() bool { return !pidAlive(pids[0]) })
	waitUntil(t, 2*time.Second, "grandchild dead", func() bool { return !pidAlive(pids[1]) })
}

func TestParentExitsWithLingeringGrandchildHoldingPipe(t *testing.T) {
	exec := newHelperExecutor(Config{
		KillGracePeriod:     150 * time.Millisecond,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	pidFile := filepath.Join(t.TempDir(), "orphan-pipe.pid")
	readyCh := make(chan [2]int, 1)
	rep := &recordingReporter{
		onChunk: func(p protocol.ExecStreamPayload) {
			for _, line := range strings.Split(p.Chunk, "\n") {
				if strings.HasPrefix(line, "READY:") {
					parts := strings.Split(strings.TrimSpace(line), ":")
					if len(parts) == 3 {
						cPID, _ := strconv.Atoi(parts[1])
						gPID, _ := strconv.Atoi(parts[2])
						select {
						case readyCh <- [2]int{cPID, gPID}:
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
			TaskID:     "task-orphan-pipe",
			Command:    "spawn-orphan-pipe:" + pidFile,
			TimeoutSec: 2,
		}, rep)
	}()

	var pids [2]int
	select {
	case pids = <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for orphan grandchild PID")
	}

	done := <-doneCh
	if done.Status != protocol.ExecStatusTimeout || done.ExitCode != -1 {
		t.Fatalf("done = %+v, want timeout", done)
	}
	waitUntil(t, 2*time.Second, "grandchild killed after parent exited", func() bool { return !pidAlive(pids[1]) })
}

func TestClientCallbackDirectWiring(t *testing.T) {
	rep := &recordingReporter{}
	exec := newHelperExecutor(Config{
		Reporter:            rep,
		StreamFlushInterval: 20 * time.Millisecond,
	})

	// Verify direct assignment to client.Config fields works at runtime too.
	clientCfg := client.Config{
		OnExecReq:            exec.HandleExecReq,
		OnExecCancel:         exec.HandleExecCancel,
		RunningTasksProvider: exec.RunningTasks,
	}

	// Run a quick command through OnExecReq using Config.Reporter.
	clientCfg.OnExecReq(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-wired-echo",
		Command: "echo",
	})
	_, dones, _ := rep.snapshot()
	if len(dones) != 1 || dones[0].TaskID != "task-wired-echo" || dones[0].Status != protocol.ExecStatusCompleted {
		t.Fatalf("dones = %+v, want 1 completed EXEC_DONE for task-wired-echo", dones)
	}
	if got := rep.combined(protocol.StreamStdout); got != "hello stdout\n" {
		t.Fatalf("stdout = %q, want %q", got, "hello stdout\n")
	}

	// Switch reporter via SetReporter and verify OnExecReq + RunningTasksProvider + OnExecCancel.
	rep2 := &recordingReporter{}
	exec.SetReporter(rep2)

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		clientCfg.OnExecReq(context.Background(), protocol.ExecReqPayload{
			TaskID:     "task-wired-cancel",
			Command:    "sleep:15000",
			TimeoutSec: 30,
		})
	}()

	waitUntil(t, 2*time.Second, "task-wired-cancel listed by RunningTasksProvider", func() bool {
		for _, id := range clientCfg.RunningTasksProvider(context.Background()) {
			if id == "task-wired-cancel" {
				return true
			}
		}
		return false
	})

	clientCfg.OnExecCancel(context.Background(), protocol.ExecCancelPayload{
		TaskID: "task-wired-cancel",
	})

	select {
	case <-reqDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HandleExecReq to finish after HandleExecCancel")
	}

	_, dones2, _ := rep2.snapshot()
	if len(dones2) != 1 || dones2[0].TaskID != "task-wired-cancel" || dones2[0].Status != protocol.ExecStatusCanceled {
		t.Fatalf("dones2 = %+v, want 1 canceled EXEC_DONE", dones2)
	}
	if running := clientCfg.RunningTasksProvider(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks after completion = %v, want empty", running)
	}
}

func TestEmitDoneRetrySucceedsAfterTransientDisconnect(t *testing.T) {
	exec := newHelperExecutor(Config{
		EmitDoneTimeout:       2 * time.Second,
		EmitDoneRetryInterval: 25 * time.Millisecond,
	})

	var (
		attempts             atomic.Int32
		mu                   sync.Mutex
		attemptTimes         []time.Time
		runningDuringRetry   bool
		cancelReturnedFalse  bool
		deliveredPayload     protocol.ExecDonePayload
		deliveredPayloadOnce bool
	)

	rep := ReporterFuncs{
		OnDone: func(_ context.Context, p protocol.ExecDonePayload) error {
			n := attempts.Add(1)
			mu.Lock()
			attemptTimes = append(attemptTimes, time.Now())
			mu.Unlock()

			if n <= 3 {
				// Process is already reaped by the time emitDone runs:
				// - task_id MUST remain in RunningTasks so a reconnected
				//   HEARTBEAT keeps tracking it;
				// - Cancel(task_id) MUST return false because procDone == true.
				running := exec.RunningTasks(context.Background())
				found := false
				for _, id := range running {
					if id == p.TaskID {
						found = true
						break
					}
				}
				cancelRes := exec.Cancel(p.TaskID)
				mu.Lock()
				if n == 1 {
					runningDuringRetry = found
					cancelReturnedFalse = !cancelRes
				} else {
					runningDuringRetry = runningDuringRetry && found
					cancelReturnedFalse = cancelReturnedFalse && !cancelRes
				}
				mu.Unlock()
				return client.ErrNotConnected
			}

			mu.Lock()
			deliveredPayload = p
			deliveredPayloadOnce = true
			mu.Unlock()
			return nil
		},
	}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-retry-done-ok",
		Command: "echo",
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("done = %+v, want completed exit 0", done)
	}
	if got := attempts.Load(); got != 4 {
		t.Fatalf("SendExecDone attempts = %d, want 4", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if !deliveredPayloadOnce || deliveredPayload != done {
		t.Fatalf("deliveredPayload = %+v (ok=%v), want %+v", deliveredPayload, deliveredPayloadOnce, done)
	}
	if !runningDuringRetry {
		t.Fatal("expected task_id to remain in RunningTasks throughout EXEC_DONE retries")
	}
	if !cancelReturnedFalse {
		t.Fatal("expected Cancel(task_id) to return false once process is reaped (procDone=true)")
	}
	// Verify exponential backoff increased retry spacing (25ms -> 50ms -> 100ms).
	if len(attemptTimes) == 4 {
		gap1 := attemptTimes[1].Sub(attemptTimes[0])
		gap3 := attemptTimes[3].Sub(attemptTimes[2])
		if gap3 <= gap1 {
			t.Fatalf("expected exponential backoff growth: gap1=%v, gap3=%v", gap1, gap3)
		}
	}
	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks after EXEC_DONE delivered = %v, want empty", running)
	}
}

func TestEmitDoneRetryExhaustedRemovesFromRunningTasks(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedLogWriter{mu: &logMu, buf: &logBuf}, nil))

	exec := newHelperExecutor(Config{
		EmitDoneTimeout:       180 * time.Millisecond,
		EmitDoneRetryInterval: 25 * time.Millisecond,
		Logger:                logger,
	})

	var (
		attempts       atomic.Int32
		cancelDuring   atomic.Bool
		runningDuring  atomic.Bool
		firstAttemptMu sync.Mutex
		firstAttemptAt time.Time
	)
	rep := ReporterFuncs{
		OnDone: func(_ context.Context, p protocol.ExecDonePayload) error {
			firstAttemptMu.Lock()
			if firstAttemptAt.IsZero() {
				firstAttemptAt = time.Now()
			}
			firstAttemptMu.Unlock()
			attempts.Add(1)
			for _, id := range exec.RunningTasks(context.Background()) {
				if id == p.TaskID {
					runningDuring.Store(true)
				}
			}
			if exec.Cancel(p.TaskID) {
				cancelDuring.Store(true)
			}
			return client.ErrNotConnected
		},
	}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-retry-exhausted",
		Command: "echo",
	}, rep)
	finishedAt := time.Now()
	firstAttemptMu.Lock()
	retryElapsed := finishedAt.Sub(firstAttemptAt)
	firstAttemptMu.Unlock()

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("done = %+v, want completed exit 0", done)
	}
	if got := attempts.Load(); got < 2 {
		t.Fatalf("attempts = %d, want >= 2 within retry window", got)
	}
	if !runningDuring.Load() {
		t.Fatal("expected task_id to remain in RunningTasks during retry window")
	}
	if cancelDuring.Load() {
		t.Fatal("Cancel(task_id) returned true after process reap")
	}
	// emitDone intentionally exits early when remaining < next exponential backoff
	// delay, so under -race/parallel scheduling total elapsed time can legitimately
	// be below EmitDoneTimeout; assert exhaustion via log + attempts + upper bound.
	if retryElapsed > 2*time.Second {
		t.Fatalf("retryElapsed = %v, exceeded anti-hang upper bound (2s)", retryElapsed)
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "exhausted EXEC_DONE retry window") || !strings.Contains(logs, client.ErrNotConnected.Error()) {
		t.Fatalf("expected exhaustion warning with %q in logs, got: %s", client.ErrNotConnected.Error(), logs)
	}
	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks after retry window exhausted = %v, want empty", running)
	}
}

type lockedLogWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestEmitDoneRetryAbortedPromptlyOnShutdown(t *testing.T) {
	exec := newHelperExecutor(Config{
		EmitDoneTimeout:       15 * time.Second,
		EmitDoneRetryInterval: 200 * time.Millisecond,
	})

	firstAttemptCh := make(chan struct{}, 1)
	rep := ReporterFuncs{
		OnDone: func(_ context.Context, _ protocol.ExecDonePayload) error {
			select {
			case firstAttemptCh <- struct{}{}:
			default:
			}
			return client.ErrNotConnected
		},
	}

	doneCh := make(chan protocol.ExecDonePayload, 1)
	go func() {
		doneCh <- exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-retry-shutdown",
			Command: "echo",
		}, rep)
	}()

	select {
	case <-firstAttemptCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first SendExecDone attempt")
	}

	sdStart := time.Now()
	sdCtx, sdCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sdCancel()
	if err := exec.Shutdown(sdCtx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	if elapsed := time.Since(sdStart); elapsed > 1*time.Second {
		t.Fatalf("Shutdown took %v, expected prompt abort of 15s EXEC_DONE retry window", elapsed)
	}

	select {
	case done := <-doneCh:
		if done.Status != protocol.ExecStatusCompleted {
			t.Fatalf("done = %+v, want completed", done)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Execute did not return promptly after Shutdown aborted EXEC_DONE retries")
	}

	if running := exec.RunningTasks(context.Background()); len(running) != 0 {
		t.Fatalf("RunningTasks after Shutdown = %v, want empty", running)
	}
}
