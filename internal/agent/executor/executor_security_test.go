package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func parseJSONLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal audit log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

// TestExecutorBlocksL3RedLineCommandsLocally bypasses the central server and
// calls Executor.Execute directly, verifying that all 6 L3 catastrophic red-line
// categories (including obfuscated, wrapped, nested, and pipeline forms) are
// deterministically rejected BEFORE spawning any OS subprocess.
func TestExecutorBlocksL3RedLineCommandsLocally(t *testing.T) {
	cases := []struct {
		name     string
		command  string
		wantRule l3.RuleID
	}{
		{name: "rm_root", command: `rm -rf /`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_root_star", command: `rm -rf /*`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_var_target", command: `rm -rf $DIR`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_quote_obfuscation", command: `r'm' -rf /`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_ansic_hex_obfuscation", command: `$'\x72\x6d' -rf /`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_sudo_wrapper", command: `sudo -u root rm -rf /`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_bash_c_nested", command: `bash -c 'rm -rf /'`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_pipe_to_sh", command: `echo 'rm -rf /' | sh`, wantRule: l3.RuleRmProtectedPath},
		{name: "rm_cd_root_star", command: `cd / && rm -rf *`, wantRule: l3.RuleRmProtectedPath},
		{name: "mkfs_ext4", command: `mkfs.ext4 /dev/sda1`, wantRule: l3.RuleBlockDeviceTool},
		{name: "dd_raw_disk", command: `dd if=/dev/zero of=/dev/sda`, wantRule: l3.RuleBlockDeviceTool},
		{name: "reboot", command: `reboot`, wantRule: l3.RuleSystemPower},
		{name: "shutdown_now", command: `shutdown -h now`, wantRule: l3.RuleSystemPower},
		{name: "systemctl_reboot", command: `systemctl reboot`, wantRule: l3.RuleSystemPower},
		{name: "chmod_recursive_root", command: `chmod -R 777 /`, wantRule: l3.RuleRootPermRecursive},
		{name: "redirect_raw_disk", command: `echo x > /dev/sda`, wantRule: l3.RuleRawDeviceWrite},
		{name: "redirect_sysrq_trigger", command: `echo b > /proc/sysrq-trigger`, wantRule: l3.RuleRawDeviceWrite},
		{name: "fork_bomb", command: `:(){ :|:& };:`, wantRule: l3.RuleForkBomb},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				logBuf     syncBuffer
				spawnCount atomic.Int32
			)
			exec := New(Config{
				Logger: slog.New(slog.NewJSONHandler(&logBuf, nil)),
			})
			exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
				spawnCount.Add(1)
				return newFakeManagedProcess(true, false), nil
			}

			rep := &recordingReporter{}
			taskID := "task-l3-" + tc.name
			done := exec.Execute(context.Background(), protocol.ExecReqPayload{
				TaskID:  taskID,
				Command: tc.command,
			}, rep)

			if spawnCount.Load() != 0 {
				t.Fatalf("startFn was invoked %d times for L3 command %q, want 0", spawnCount.Load(), tc.command)
			}
			if done.Status != protocol.ExecStatusError || done.ExitCode != -1 {
				t.Fatalf("done = %+v, want status=error exit_code=-1", done)
			}
			if !strings.Contains(done.ErrorMsg, string(tc.wantRule)) {
				t.Fatalf("ErrorMsg = %q, want rule ID %q", done.ErrorMsg, tc.wantRule)
			}

			streams, dones, _ := rep.snapshot()
			if len(streams) != 0 {
				t.Fatalf("got %d EXEC_STREAM chunks for blocked L3 command, want 0", len(streams))
			}
			if len(dones) != 1 || dones[0] != done {
				t.Fatalf("dones = %+v, want [%+v]", dones, done)
			}
			if running := exec.RunningTasks(context.Background()); len(running) != 0 {
				t.Fatalf("RunningTasks = %v, want empty", running)
			}

			records := parseJSONLogRecords(t, logBuf.String())
			foundAudit := false
			for _, rec := range records {
				if rec["audit_event"] == "executor_l3_guard_blocked" &&
					rec["severity"] == "CRITICAL" &&
					rec["task_id"] == taskID &&
					rec["rule_id"] == string(tc.wantRule) {
					foundAudit = true
					break
				}
			}
			if !foundAudit {
				t.Fatalf("missing CRITICAL executor_l3_guard_blocked audit log for %q; logs=%s", tc.command, logBuf.String())
			}
		})
	}
}

// TestExecutorBlocksSyntaxErrorsAndObfuscationLocally bypasses the central
// server and verifies that unparseable/obfuscated shell syntax, malformed L3
// tails, and NUL-byte payloads are rejected locally with zero process spawns.
func TestExecutorBlocksSyntaxErrorsAndObfuscationLocally(t *testing.T) {
	cases := []struct {
		name           string
		command        string
		wantAuditEvent string
		wantErrSubstr  string
	}{
		{
			name:           "unterminated_double_quote",
			command:        `echo "unterminated`,
			wantAuditEvent: "executor_ast_parse_failed",
			wantErrSubstr:  "AST parse failure",
		},
		{
			name:           "malformed_if_syntax",
			command:        `if then fi (`,
			wantAuditEvent: "executor_ast_parse_failed",
			wantErrSubstr:  "AST parse failure",
		},
		{
			name:           "unclosed_cmd_subst",
			command:        `echo $(`,
			wantAuditEvent: "executor_ast_parse_failed",
			wantErrSubstr:  "AST parse failure",
		},
		{
			name:           "double_pipe_syntax_error",
			command:        `ls | | grep foo`,
			wantAuditEvent: "executor_ast_parse_failed",
			wantErrSubstr:  "AST parse failure",
		},
		{
			name:           "broken_arithm_syntax",
			command:        `echo ok; (( (`,
			wantAuditEvent: "executor_ast_parse_failed",
			wantErrSubstr:  "AST parse failure",
		},
		{
			name:           "l3_with_trailing_syntax_error_not_downgraded",
			command:        `rm -rf / && (`,
			wantAuditEvent: "executor_l3_guard_blocked",
			wantErrSubstr:  string(l3.RuleRmProtectedPath),
		},
		{
			name:           "l3_with_trailing_newline_paren_not_downgraded",
			command:        "rm -rf /\n(",
			wantAuditEvent: "executor_l3_guard_blocked",
			wantErrSubstr:  string(l3.RuleRmProtectedPath),
		},
		{
			name:           "l3_with_nul_byte_not_downgraded",
			command:        "rm -rf /\x00",
			wantAuditEvent: "executor_l3_guard_blocked",
			wantErrSubstr:  string(l3.RuleRmProtectedPath),
		},
		{
			name:           "non_l3_nul_byte_rejected",
			command:        "echo ok\x00extra",
			wantAuditEvent: "executor_invalid_command_blocked",
			wantErrSubstr:  "NUL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				logBuf     syncBuffer
				spawnCount atomic.Int32
			)
			exec := New(Config{
				Logger: slog.New(slog.NewJSONHandler(&logBuf, nil)),
			})
			exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
				spawnCount.Add(1)
				return newFakeManagedProcess(true, false), nil
			}

			rep := &recordingReporter{}
			taskID := "task-syntax-" + tc.name
			done := exec.Execute(context.Background(), protocol.ExecReqPayload{
				TaskID:  taskID,
				Command: tc.command,
			}, rep)

			if spawnCount.Load() != 0 {
				t.Fatalf("startFn was invoked %d times for %q, want 0", spawnCount.Load(), tc.command)
			}
			if done.Status != protocol.ExecStatusError || done.ExitCode != -1 {
				t.Fatalf("done = %+v, want status=error exit_code=-1", done)
			}
			if !strings.Contains(done.ErrorMsg, tc.wantErrSubstr) {
				t.Fatalf("ErrorMsg = %q, want substring %q", done.ErrorMsg, tc.wantErrSubstr)
			}

			_, dones, _ := rep.snapshot()
			if len(dones) != 1 || dones[0].Status != protocol.ExecStatusError {
				t.Fatalf("dones = %+v, want 1 error EXEC_DONE", dones)
			}

			records := parseJSONLogRecords(t, logBuf.String())
			foundAudit := false
			for _, rec := range records {
				if rec["audit_event"] == tc.wantAuditEvent &&
					rec["severity"] == "CRITICAL" &&
					rec["task_id"] == taskID {
					foundAudit = true
					break
				}
			}
			if !foundAudit {
				t.Fatalf("missing audit_event=%q for %q; logs=%s", tc.wantAuditEvent, tc.command, logBuf.String())
			}
		})
	}
}

// TestBuildEnvBlacklistAll15VarsLDPrefixAndNormalization verifies that buildEnv
// blocks all 15 explicit dangerous variables, all LD_* prefixed variables, and
// BASH_FUNC_* variables across case, whitespace, and NUL-padding variations,
// while preserving host baseEnv values and logging a security audit record.
func TestBuildEnvBlacklistAll15VarsLDPrefixAndNormalization(t *testing.T) {
	explicit15 := []string{
		"LD_PRELOAD",
		"LD_LIBRARY_PATH",
		"LD_AUDIT",
		"LD_DEBUG_OUTPUT",
		"PATH",
		"IFS",
		"ENV",
		"BASH_ENV",
		"SHELLOPTS",
		"PS4",
		"PROMPT_COMMAND",
		"GCONV_PATH",
		"LOCPATH",
		"PYTHONPATH",
		"NODE_OPTIONS",
	}

	const hostPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	baseEnv := []string{
		"PATH=" + hostPath,
		"HOME=/root",
		"ProgramFiles(x86)=C:\\Program Files (x86)",
	}

	extra := map[string]string{
		// Safe caller overrides that MUST still work.
		"CUSTOM_REQ_VAR": "safe-value",
		"PAGER":          "custom-pager",
		// Arbitrary LD_* variables beyond the 4 explicit LD_* entries.
		"LD_DEBUG":            "all",
		"ld_profile":          "libc.so.6",
		"  Ld_Origin_Path \t": "/tmp/evil",
		"LD_SHOW_AUXV":        "1",
		// Bash exported function injection.
		"BASH_FUNC_ls%%":   "() { id; }",
		"bash_func_echo%%": "() { id; }",
		// Invalid non-POSIX keys that must be ignored cleanly.
		"":        "empty",
		"BAD=KEY": "eq",
		"A B":     "space",
	}
	// Inject all 15 explicit variables in uppercase, lowercase, mixed-case, and whitespace/NUL padded forms.
	for _, k := range explicit15 {
		extra[k] = "/tmp/pwn-" + k
		extra[strings.ToLower(k)] = "/tmp/pwn-lower-" + k
		extra[" "+strings.ToLower(k)+"\t"] = "/tmp/pwn-space-" + k
		extra["\x00"+k+"\x00"] = "/tmp/pwn-nul-" + k
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	out := buildEnv(baseEnv, extra, logger, "task-env-unit")

	envMap := make(map[string]string, len(out))
	envUpper := make(map[string]string, len(out))
	for _, kv := range out {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k, v := kv[:idx], kv[idx+1:]
		envMap[k] = v
		envUpper[strings.ToUpper(k)] = v
	}

	// Host PATH must remain completely untouched.
	if got := envUpper["PATH"]; got != hostPath {
		t.Fatalf("PATH = %q, want original host PATH %q", got, hostPath)
	}
	// Host Windows-style baseEnv key must be preserved.
	if got := envMap["ProgramFiles(x86)"]; got != `C:\Program Files (x86)` {
		t.Fatalf("baseEnv ProgramFiles(x86) = %q, want preserved", got)
	}
	// Benign overrides must succeed.
	if got := envMap["CUSTOM_REQ_VAR"]; got != "safe-value" {
		t.Fatalf("CUSTOM_REQ_VAR = %q, want safe-value", got)
	}
	if got := envMap["PAGER"]; got != "custom-pager" {
		t.Fatalf("PAGER = %q, want custom-pager", got)
	}

	// None of the 15 explicit vars (other than host PATH), LD_* vars, or BASH_FUNC_* vars may appear.
	for k, v := range envMap {
		upper := strings.ToUpper(strings.TrimSpace(k))
		if upper == "PATH" {
			if v != hostPath {
				t.Fatalf("PATH key %q was overwritten to %q", k, v)
			}
			continue
		}
		if _, blocked := blockedExtraEnvKeys[upper]; blocked {
			t.Fatalf("blacklisted env var %q=%q leaked into buildEnv output", k, v)
		}
		if strings.HasPrefix(upper, "LD_") {
			t.Fatalf("LD_* env var %q=%q leaked into buildEnv output", k, v)
		}
		if strings.HasPrefix(upper, "BASH_FUNC_") {
			t.Fatalf("BASH_FUNC_* env var %q=%q leaked into buildEnv output", k, v)
		}
	}

	// Verify structured security audit log captured the blocked overrides.
	records := parseJSONLogRecords(t, logBuf.String())
	if len(records) != 1 {
		t.Fatalf("expected 1 security audit log record, got %d: %s", len(records), logBuf.String())
	}
	rec := records[0]
	if rec["audit_event"] != "executor_blocked_env_override" || rec["task_id"] != "task-env-unit" {
		t.Fatalf("unexpected audit record: %+v", rec)
	}
	blockedKeysStr, _ := rec["blocked_keys"].(string)
	for _, wantKey := range append(append([]string(nil), explicit15...), "LD_DEBUG", "LD_PROFILE", "LD_ORIGIN_PATH", "LD_SHOW_AUXV") {
		if !strings.Contains(blockedKeysStr, wantKey) {
			t.Errorf("audit log blocked_keys %q missing expected key %q", blockedKeysStr, wantKey)
		}
	}
}

// TestExecutorSubprocessEnvBlacklistEffective bypasses the central server and
// executes a real subprocess via Executor.Execute, proving that injecting
// LD_PRELOAD, PATH, BASH_ENV, other blacklisted variables, and arbitrary LD_*
// variables has zero effect on the actual spawned child process environment.
func TestExecutorSubprocessEnvBlacklistEffective(t *testing.T) {
	// Build a clean host BaseEnv without any pre-existing LD_* or BASH_ENV entries
	// while keeping the real host PATH so the Go test helper binary runs normally.
	rawHost := os.Environ()
	cleanBase := make([]string, 0, len(rawHost))
	var expectedHostPath string
	for _, kv := range rawHost {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k, v := kv[:idx], kv[idx+1:]
		upper := strings.ToUpper(k)
		if upper == "PATH" {
			expectedHostPath = v
			cleanBase = append(cleanBase, kv)
			continue
		}
		if _, blocked := blockedExtraEnvKeys[upper]; blocked || strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "BASH_FUNC_") {
			continue
		}
		cleanBase = append(cleanBase, kv)
	}
	if expectedHostPath == "" {
		expectedHostPath = "/usr/bin:/bin"
		cleanBase = append(cleanBase, "PATH="+expectedHostPath)
	}

	var logBuf syncBuffer
	exec := newHelperExecutor(Config{
		BaseEnv: cleanBase,
		Logger:  slog.New(slog.NewJSONHandler(&logBuf, nil)),
	})
	rep := &recordingReporter{}

	done := exec.Execute(context.Background(), protocol.ExecReqPayload{
		TaskID:  "task-subprocess-env-guard",
		Command: "env",
		Env: map[string]string{
			"LD_PRELOAD":      "/tmp/evil.so",
			"ld_preload":      "/tmp/evil-lower.so",
			"LD_LIBRARY_PATH": "/tmp/evil-lib",
			"LD_AUDIT":        "/tmp/evil-audit.so",
			"LD_DEBUG_OUTPUT": "/tmp/evil-debug.log",
			"LD_DEBUG":        "libs",
			"ld_profile":      "libc.so.6",
			"PATH":            "/tmp/evil-bin",
			"Path":            "/tmp/evil-bin-mixed",
			" path ":          "/tmp/evil-bin-padded",
			"IFS":             ":",
			"ENV":             "/tmp/evil-env.sh",
			"BASH_ENV":        "/tmp/evil-bash-env.sh",
			"bash_env":        "/tmp/evil-bash-env-lower.sh",
			"SHELLOPTS":       "xtrace",
			"PS4":             "$(id)",
			"PROMPT_COMMAND":  "id",
			"GCONV_PATH":      "/tmp/evil-gconv",
			"LOCPATH":         "/tmp/evil-loc",
			"PYTHONPATH":      "/tmp/evil-py",
			"NODE_OPTIONS":    "--require /tmp/evil.js",
			"BASH_FUNC_id%%":  "() { echo pwn; }",
			"CUSTOM_SAFE_VAR": "allowed-123",
		},
	}, rep)

	if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
		t.Fatalf("done = %+v, want completed exit 0", done)
	}

	var childEnv map[string]string
	if err := json.Unmarshal([]byte(rep.combined(protocol.StreamStdout)), &childEnv); err != nil {
		t.Fatalf("unmarshal child env JSON: %v (raw=%q)", err, rep.combined(protocol.StreamStdout))
	}

	// Verify child's PATH strictly matches the original host BaseEnv PATH.
	var childPath string
	for k, v := range childEnv {
		upper := strings.ToUpper(k)
		if upper == "PATH" {
			childPath = v
			continue
		}
		if _, blocked := blockedExtraEnvKeys[upper]; blocked {
			t.Fatalf("injected blacklisted variable %q=%q took effect in child subprocess!", k, v)
		}
		if strings.HasPrefix(upper, "LD_") {
			t.Fatalf("injected LD_* variable %q=%q took effect in child subprocess!", k, v)
		}
		if strings.HasPrefix(upper, "BASH_FUNC_") {
			t.Fatalf("injected BASH_FUNC_* variable %q=%q took effect in child subprocess!", k, v)
		}
	}
	if childPath != expectedHostPath {
		t.Fatalf("child PATH = %q, want unchanged host PATH %q", childPath, expectedHostPath)
	}

	// Verify safe caller variable still passed through.
	if got := childEnv["CUSTOM_SAFE_VAR"]; got != "allowed-123" {
		t.Fatalf("child CUSTOM_SAFE_VAR = %q, want allowed-123", got)
	}

	// Verify security audit log recorded the blocked override.
	records := parseJSONLogRecords(t, logBuf.String())
	foundAudit := false
	for _, rec := range records {
		if rec["audit_event"] == "executor_blocked_env_override" && rec["task_id"] == "task-subprocess-env-guard" {
			blockedStr, _ := rec["blocked_keys"].(string)
			for _, mustHave := range []string{"LD_PRELOAD", "LD_DEBUG", "LD_PROFILE", "PATH", "BASH_ENV"} {
				if !strings.Contains(blockedStr, mustHave) {
					t.Errorf("audit blocked_keys %q missing %q", blockedStr, mustHave)
				}
			}
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected executor_blocked_env_override audit log; got %s", logBuf.String())
	}
}

// TestExecutorAllowsBenignL1AndL2Commands ensures the local L3 AST guardrail
// does not false-positive on legitimate L1 read-only or L2 operational commands.
func TestExecutorAllowsBenignL1AndL2Commands(t *testing.T) {
	t.Run("real shell executes safe command", func(t *testing.T) {
		exec := New(Config{})
		rep := &recordingReporter{}
		done := exec.Execute(context.Background(), protocol.ExecReqPayload{
			TaskID:  "task-safe-l1-real",
			Command: "echo apis-local-guard-ok",
		}, rep)
		if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 {
			t.Fatalf("done = %+v, want completed exit 0", done)
		}
		if !strings.Contains(rep.combined(protocol.StreamStdout), "apis-local-guard-ok") {
			t.Fatalf("stdout = %q, want substring apis-local-guard-ok", rep.combined(protocol.StreamStdout))
		}
	})

	t.Run("non-destructive L2 commands pass local L3 AST check", func(t *testing.T) {
		l2Commands := []string{
			`systemctl restart nginx`,
			`rm -rf /tmp/build-cache`,
			`dd if=/dev/zero of=/tmp/test.img bs=1M count=1`,
			`chmod -R 755 /var/www/app`,
			`echo hello > /tmp/out.log`,
		}
		for _, cmd := range l2Commands {
			var spawned atomic.Int32
			exec := New(Config{})
			exec.startFn = func(string, []string, string, []string, io.Writer, io.Writer) (managedProcess, error) {
				spawned.Add(1)
				fp := newFakeManagedProcess(true, false)
				fp.waitCh <- nil
				return fp, nil
			}
			done := exec.Execute(context.Background(), protocol.ExecReqPayload{
				TaskID:  "task-safe-l2",
				Command: cmd,
			}, nil)
			if done.Status != protocol.ExecStatusCompleted || done.ExitCode != 0 || spawned.Load() != 1 {
				t.Fatalf("benign L2 command %q was unexpectedly blocked: done=%+v spawned=%d", cmd, done, spawned.Load())
			}
		}
	})
}
