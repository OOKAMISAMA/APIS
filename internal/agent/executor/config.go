package executor

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// Default executor timing and output limits aligned with Tech Spec Section 3.3
// and PRD Section 3.6.
const (
	DefaultKillGracePeriod       = 5 * time.Second
	DefaultStreamFlushInterval   = time.Duration(protocol.StreamFlushIntervalMs) * time.Millisecond
	DefaultStreamFlushBytes      = protocol.StreamFlushBufferBytes
	DefaultTimeout               = time.Duration(protocol.DefaultExecTimeoutSec) * time.Second
	MaxTimeout                   = time.Duration(protocol.MaxExecTimeoutSec) * time.Second
	MaxOutputBytesCap            = protocol.DefaultMaxOutputBytes
	DefaultReportTimeout         = 5 * time.Second
	DefaultEmitDoneTimeout       = time.Duration(protocol.ExecDisconnectGraceSec) * time.Second
	DefaultEmitDoneRetryInterval = 200 * time.Millisecond
	DefaultEmitDoneRetryMax      = 1 * time.Second
	defaultPostKillPipeDrain     = 500 * time.Millisecond
	defaultShutdownReportTimeout = 300 * time.Millisecond
)

// Reporter receives streaming command output chunks and the terminal completion
// payload for a task. *client.Client satisfies this interface directly.
type Reporter interface {
	SendExecStream(ctx context.Context, payload protocol.ExecStreamPayload) error
	SendExecDone(ctx context.Context, payload protocol.ExecDonePayload) error
}

// ReporterFuncs adapts plain functions to the Reporter interface.
type ReporterFuncs struct {
	OnStream func(ctx context.Context, payload protocol.ExecStreamPayload) error
	OnDone   func(ctx context.Context, payload protocol.ExecDonePayload) error
}

// SendExecStream delegates to OnStream when non-nil.
func (r ReporterFuncs) SendExecStream(ctx context.Context, payload protocol.ExecStreamPayload) error {
	if r.OnStream != nil {
		return r.OnStream(ctx, payload)
	}
	return nil
}

// SendExecDone delegates to OnDone when non-nil.
func (r ReporterFuncs) SendExecDone(ctx context.Context, payload protocol.ExecDonePayload) error {
	if r.OnDone != nil {
		return r.OnDone(ctx, payload)
	}
	return nil
}

// Config configures a controlled non-interactive command Executor.
// Zero values fall back to protocol defaults and safety ceilings.
type Config struct {
	// Shell and ShellArgs specify the command interpreter used to execute
	// ExecReqPayload.Command. Defaults to "/bin/sh" ["-c"] on Unix and
	// "cmd.exe" ["/C"] on Windows.
	Shell     string
	ShellArgs []string

	// WorkDir sets the explicit working directory for both local L3 AST
	// inspection (l3.InspectWithCWD) and subprocess execution (cmd.Dir).
	// When empty, Execute snapshots os.Getwd() once per task and passes the
	// identical path to both L3 inspection and cmd.Dir (failing closed when
	// cwd cannot be determined).
	WorkDir string

	// KillGracePeriod is the wait duration between graceful termination
	// (SIGTERM to -pgid on Unix) and forced termination (SIGKILL to -pgid).
	// Defaults to DefaultKillGracePeriod (5s).
	KillGracePeriod time.Duration

	// StreamFlushInterval is the maximum interval before buffered stdout/stderr
	// bytes are flushed as an EXEC_STREAM chunk. Defaults to 100ms.
	StreamFlushInterval time.Duration

	// StreamFlushBytes is the buffer threshold that triggers an immediate
	// EXEC_STREAM flush. Defaults to 4096 bytes (4 KiB).
	StreamFlushBytes int

	// MaxOutputBytesCap is the hard ceiling for combined stdout+stderr bytes per
	// task. Defaults to 1 MiB (1048576) and is clamped not to exceed 1 MiB.
	MaxOutputBytesCap int

	// DefaultTimeout is used when ExecReqPayload.TimeoutSec <= 0.
	// Defaults to 60s and is clamped not to exceed MaxTimeout.
	DefaultTimeout time.Duration

	// MaxTimeout is the hard upper bound for ExecReqPayload.TimeoutSec.
	// Defaults to 300s and is clamped not to exceed 300s.
	MaxTimeout time.Duration

	// PostKillPipeDrainTimeout bounds how long the executor waits for stdout/stderr
	// pipes to reach EOF after the process group has been terminated (protects
	// against escaped setsid descendants holding pipe FDs open). Defaults to 500ms.
	PostKillPipeDrainTimeout time.Duration

	// ReportTimeout bounds individual SendExecStream/SendExecDone calls and the
	// final CloseAndFlush drain so a stalled transport can never hang Execute or
	// EXEC_CANCEL indefinitely. Defaults to 5s.
	ReportTimeout time.Duration

	// EmitDoneTimeout bounds the total retry window for delivering EXEC_DONE
	// when SendExecDone returns transient transport errors (e.g. during a
	// reconnect window). Defaults to 15s (protocol.ExecDisconnectGraceSec).
	EmitDoneTimeout time.Duration

	// EmitDoneRetryInterval is the initial exponential backoff delay between
	// EXEC_DONE retry attempts (backing off up to DefaultEmitDoneRetryMax / 1s).
	// Defaults to 200ms.
	EmitDoneRetryInterval time.Duration

	// Reporter is the default Reporter used by HandleExecReq (and by Execute
	// when the per-call reporter argument is nil). It may also be set after
	// construction via Executor.SetReporter.
	Reporter Reporter

	// BaseEnv overrides os.Environ() when non-nil (useful for deterministic tests).
	BaseEnv []string

	// Logger receives structured internal diagnostics. Defaults to discard.
	Logger *slog.Logger

	// Now provides the current time for duration calculation. Defaults to time.Now.
	Now func() time.Time
}

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.Shell) == "" {
		c.Shell, c.ShellArgs = defaultShell()
	} else {
		argsCopy := make([]string, len(c.ShellArgs))
		copy(argsCopy, c.ShellArgs)
		c.ShellArgs = argsCopy
	}

	if c.KillGracePeriod <= 0 {
		c.KillGracePeriod = DefaultKillGracePeriod
	}
	if c.StreamFlushInterval <= 0 {
		c.StreamFlushInterval = DefaultStreamFlushInterval
	}
	if c.MaxOutputBytesCap <= 0 || c.MaxOutputBytesCap > MaxOutputBytesCap {
		c.MaxOutputBytesCap = MaxOutputBytesCap
	}
	if c.StreamFlushBytes <= 0 {
		c.StreamFlushBytes = DefaultStreamFlushBytes
	}
	if c.StreamFlushBytes > c.MaxOutputBytesCap {
		c.StreamFlushBytes = c.MaxOutputBytesCap
	}
	if c.MaxTimeout <= 0 || c.MaxTimeout > MaxTimeout {
		c.MaxTimeout = MaxTimeout
	}
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = DefaultTimeout
	}
	if c.DefaultTimeout > c.MaxTimeout {
		c.DefaultTimeout = c.MaxTimeout
	}
	if c.PostKillPipeDrainTimeout <= 0 {
		c.PostKillPipeDrainTimeout = defaultPostKillPipeDrain
	}
	if c.ReportTimeout <= 0 {
		c.ReportTimeout = DefaultReportTimeout
	}
	if c.EmitDoneTimeout <= 0 {
		c.EmitDoneTimeout = DefaultEmitDoneTimeout
	}
	if c.EmitDoneRetryInterval <= 0 {
		c.EmitDoneRetryInterval = DefaultEmitDoneRetryInterval
	}
	if c.BaseEnv != nil {
		envCopy := make([]string, len(c.BaseEnv))
		copy(envCopy, c.BaseEnv)
		c.BaseEnv = envCopy
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

func (c Config) effectiveTimeout(req protocol.ExecReqPayload) time.Duration {
	if req.TimeoutSec <= 0 {
		return c.DefaultTimeout
	}
	if req.TimeoutSec >= protocol.MaxExecTimeoutSec {
		return c.MaxTimeout
	}
	d := time.Duration(req.TimeoutSec) * time.Second
	if d > c.MaxTimeout {
		return c.MaxTimeout
	}
	return d
}

func (c Config) effectiveMaxOutputBytes(req protocol.ExecReqPayload) int {
	limit := req.EffectiveMaxOutputBytes()
	if limit > c.MaxOutputBytesCap {
		return c.MaxOutputBytesCap
	}
	return limit
}

// defaultNonInteractiveEnv contains standard environment variables injected into
// every command execution to prevent interactive CLI prompts or pagers from hanging.
var defaultNonInteractiveEnv = map[string]string{
	"DEBIAN_FRONTEND":          "noninteractive",
	"APT_LISTCHANGES_FRONTEND": "none",
	"NEEDRESTART_MODE":         "a",
	"UCF_FORCE_CONFFOLD":       "1",
	"TERM":                     "dumb",
	"GIT_TERMINAL_PROMPT":      "0",
	"GIT_PAGER":                "cat",
	"PAGER":                    "cat",
	"SYSTEMD_PAGER":            "cat",
	"MANPAGER":                 "cat",
	"PIP_NO_INPUT":             "1",
	"CI":                       "true",
	"NONINTERACTIVE":           "1",
}

// blockedExtraEnvKeys lists the 15 explicit high-risk dynamic-linker, command
// search, shell hook, and runtime-injection environment variables that EXEC_REQ.env
// is strictly forbidden from setting or overriding (matched case-insensitively
// after key normalization, in addition to LD_* and BASH_FUNC_* prefixes).
var blockedExtraEnvKeys = map[string]struct{}{
	"LD_PRELOAD":      {},
	"LD_LIBRARY_PATH": {},
	"LD_AUDIT":        {},
	"LD_DEBUG_OUTPUT": {},
	"PATH":            {},
	"IFS":             {},
	"ENV":             {},
	"BASH_ENV":        {},
	"SHELLOPTS":       {},
	"PS4":             {},
	"PROMPT_COMMAND":  {},
	"GCONV_PATH":      {},
	"LOCPATH":         {},
	"PYTHONPATH":      {},
	"NODE_OPTIONS":    {},
}

func normalizeBlockedEnvKey(k string) string {
	trimmed := strings.TrimFunc(k, func(r rune) bool {
		return r == 0 || unicode.IsSpace(r)
	})
	return strings.ToUpper(trimmed)
}

// isBlockedExtraEnvKey reports whether an EXEC_REQ.env key targets any of the
// 15 explicitly forbidden variables, any LD_* dynamic-linker variable, or any
// BASH_FUNC_* exported function variable (case-insensitive after normalization).
func isBlockedExtraEnvKey(k string) (string, bool) {
	norm := normalizeBlockedEnvKey(k)
	if norm == "" {
		return "", false
	}
	if _, blocked := blockedExtraEnvKeys[norm]; blocked {
		return norm, true
	}
	if strings.HasPrefix(norm, "LD_") {
		return norm, true
	}
	if strings.HasPrefix(norm, "BASH_FUNC_") {
		return norm, true
	}
	return "", false
}

// buildEnv merges base environment variables, mandatory non-interactive defaults,
// and validated caller-supplied EXEC_REQ.env overrides. Host baseEnv entries
// (such as system PATH) are preserved, while EXEC_REQ.env is prevented from
// setting or overriding blacklisted high-risk variables and non-POSIX keys.
func buildEnv(baseEnv []string, extra map[string]string, logger *slog.Logger, taskID string) []string {
	if baseEnv == nil {
		baseEnv = os.Environ()
	}

	caseInsensitive := runtime.GOOS == "windows"
	normalizeKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}

	type entry struct {
		key string
		val string
	}

	merged := make(map[string]entry, len(baseEnv)+len(defaultNonInteractiveEnv)+len(extra))
	order := make([]string, 0, len(baseEnv)+len(defaultNonInteractiveEnv)+len(extra))

	setKV := func(k, v string) {
		if !isValidEnvKey(k) || strings.ContainsRune(v, '\x00') {
			return
		}
		norm := normalizeKey(k)
		if _, exists := merged[norm]; !exists {
			order = append(order, norm)
		}
		merged[norm] = entry{key: k, val: v}
	}

	for _, kv := range baseEnv {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		setKV(kv[:idx], kv[idx+1:])
	}

	// Apply built-in non-interactive defaults in deterministic order.
	defaultKeys := make([]string, 0, len(defaultNonInteractiveEnv))
	for k := range defaultNonInteractiveEnv {
		defaultKeys = append(defaultKeys, k)
	}
	sort.Strings(defaultKeys)
	for _, k := range defaultKeys {
		setKV(k, defaultNonInteractiveEnv[k])
	}

	// Apply validated EXEC_REQ.env overrides in deterministic order, enforcing
	// the high-risk deny list and strict POSIX key format.
	if len(extra) > 0 {
		extraKeys := make([]string, 0, len(extra))
		for k := range extra {
			extraKeys = append(extraKeys, k)
		}
		sort.Strings(extraKeys)

		blockedCanonicalSet := make(map[string]struct{})
		var blockedRaw []string
		for _, k := range extraKeys {
			if canonical, blocked := isBlockedExtraEnvKey(k); blocked {
				blockedCanonicalSet[canonical] = struct{}{}
				blockedRaw = append(blockedRaw, k)
				continue
			}
			if !isStrictExtraEnvKey(k) {
				continue
			}
			setKV(k, extra[k])
		}

		if len(blockedRaw) > 0 && logger != nil {
			blockedCanonical := make([]string, 0, len(blockedCanonicalSet))
			for ck := range blockedCanonicalSet {
				blockedCanonical = append(blockedCanonical, ck)
			}
			sort.Strings(blockedCanonical)
			logger.Warn("SECURITY AUDIT: blocked dangerous EXEC_REQ.env override",
				"severity", "WARN",
				"audit_event", "executor_blocked_env_override",
				"task_id", taskID,
				"blocked_keys", strings.Join(blockedCanonical, ","),
				"raw_keys", strings.Join(blockedRaw, ","),
				"count", len(blockedRaw),
			)
		}
	}

	out := make([]string, 0, len(order))
	for _, norm := range order {
		e := merged[norm]
		out = append(out, e.key+"="+e.val)
	}
	return out
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	if strings.ContainsAny(k, "=\x00") {
		return false
	}
	return true
}

// isStrictExtraEnvKey enforces strict POSIX identifier naming ([A-Za-z_][A-Za-z0-9_]*)
// for untrusted caller-supplied EXEC_REQ.env keys, blocking whitespace padding,
// control characters, and shell function injection forms.
func isStrictExtraEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}
