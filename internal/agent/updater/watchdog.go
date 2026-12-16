package updater

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// UpgradeState is persisted to stateDir/.apis-agent-upgrade-state.json (0600)
// strictly before atomic os.Rename(tmp, realPath) to drive post-restart health
// confirmation and automatic rollback.
type UpgradeState struct {
	UpgradeID        string `json:"upgrade_id"`
	FromVersion      string `json:"from_version"`
	FromBinarySHA256 string `json:"from_binary_sha256,omitempty"`
	TargetVersion    string `json:"target_version"`
	TargetSHA256     string `json:"target_sha256,omitempty"`
	BinPath          string `json:"bin_path"`
	BakPath          string `json:"bak_path"`
	DeadlineUnixMs   int64  `json:"deadline_unix_ms"`
	MaxBootAttempts  int    `json:"max_boot_attempts"`
	BootAttempts     int    `json:"boot_attempts"`
}

// RollbackNotice is persisted to stateDir/.apis-agent-rollback-notice.json (0600)
// when automatic rollback restores .bak, and is ONLY removed after the restored
// old binary successfully reconnects and receives AUTH_ACK (OnAuthSuccess).
type RollbackNotice struct {
	UpgradeID     string `json:"upgrade_id"`
	FromVersion   string `json:"from_version"`
	TargetVersion string `json:"target_version"`
	Reason        string `json:"reason"`
	RolledBackAt  int64  `json:"rolled_back_at"`
}

// WatchdogConfig configures the post-upgrade boot health watchdog.
type WatchdogConfig struct {
	StateDir             string
	CurrentVersion       string
	CurrentBinaryPath    string // optional override for os.Executable()
	BootWatchWindow      time.Duration
	PreflightTimeout     time.Duration
	OnBeforeRollbackExit func()
	ExitFunc             func(int)
	VerifyBackupVersion  func(ctx context.Context, bakPath, expectedVersion string) error
	Logger               *slog.Logger
	Now                  func() time.Time
}

// BootWatchdog monitors newly upgraded agent startups and performs automatic
// rollback to .bak if authentication does not succeed within the 80s window,
// boot attempts exceed max_boot_attempts (2), or the 150s deadline expires.
type BootWatchdog struct {
	cfg           WatchdogConfig
	statePath     string
	noticePath    string
	nowFn         func() time.Time
	exitFn        func(int)
	verifyBakFn   func(ctx context.Context, bakPath, expectedVersion string) error
	logger        *slog.Logger
	bootWatchWait time.Duration

	mu              sync.Mutex
	active          bool
	state           *UpgradeState
	pendingNotice   *RollbackNotice
	timerStopCh     chan struct{}
	timerStopped    bool
	rolledBack      bool
	confirmed       bool
	startupRolledUp bool
}

// InitBootWatchdog inspects stateDir on startup:
//  1. Loads any pending .apis-agent-rollback-notice.json into memory WITHOUT
//     deleting it (deletion is deferred strictly until ConfirmAuthSuccess).
//  2. Loads .apis-agent-upgrade-state.json if present:
//     - Runs the anti-loop rollback guard first (comparing from_binary_sha256
//       when distinct from target_sha256, with from_version != target_version
//       fallback); if already running the pre-upgrade binary, deletes the state
//       file and boots cleanly.
//     - Otherwise increments boot_attempts and atomically persists state.
//     - If boot_attempts > max_boot_attempts or now > deadline_unix_ms, triggers
//       immediate rollback and returns a non-nil error.
func InitBootWatchdog(cfg WatchdogConfig) (*BootWatchdog, error) {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	exitFn := cfg.ExitFunc
	if exitFn == nil {
		exitFn = os.Exit
	}
	bootWait := cfg.BootWatchWindow
	if bootWait <= 0 {
		bootWait = time.Duration(protocol.DefaultUpgradeBootWatchSec) * time.Second
	}
	preflightTimeout := cfg.PreflightTimeout
	if preflightTimeout <= 0 {
		preflightTimeout = DefaultPreflightTimeout
	}
	logger := defaultLogger(cfg.Logger)

	w := &BootWatchdog{
		cfg:           cfg,
		nowFn:         nowFn,
		exitFn:        exitFn,
		logger:        logger,
		bootWatchWait: bootWait,
		timerStopCh:   make(chan struct{}),
	}
	if cfg.VerifyBackupVersion != nil {
		w.verifyBakFn = cfg.VerifyBackupVersion
	} else {
		w.verifyBakFn = func(ctx context.Context, bakPath, expectedVersion string) error {
			return defaultVerifyBackupVersion(ctx, bakPath, expectedVersion, preflightTimeout)
		}
	}

	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		return w, nil
	}
	w.statePath = filepath.Join(stateDir, StateFileName)
	w.noticePath = filepath.Join(stateDir, RollbackNoticeFileName)

	// 1. Load pending rollback notice (DO NOT delete until OnAuthSuccess!).
	if notice, err := readRollbackNotice(w.noticePath); err == nil && notice != nil {
		w.pendingNotice = notice
		logger.Warn("loaded pending upgrade rollback notice; will report on next successful auth",
			"audit_event", "upgrade_rollback_notice_loaded",
			"upgrade_id", notice.UpgradeID,
			"from_version", notice.FromVersion,
			"target_version", notice.TargetVersion,
			"reason", notice.Reason,
		)
	}

	// 2. Inspect upgrade state file.
	state, err := readUpgradeState(w.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return w, nil
		}
		logger.Error("corrupt upgrade state file detected; removing to avoid crash loop",
			"path", w.statePath,
			"err", err,
		)
		_ = os.Remove(w.statePath)
		_ = syncDir(stateDir)
		return w, nil
	}

	// 3. Anti-loop rollback guard (MUST execute before incrementing boot_attempts).
	currentBinPath := strings.TrimSpace(cfg.CurrentBinaryPath)
	if currentBinPath == "" {
		if p, perr := os.Executable(); perr == nil {
			if resolved, rerr := filepath.EvalSymlinks(p); rerr == nil && resolved != "" {
				currentBinPath = resolved
			} else {
				currentBinPath = p
			}
		}
	}
	if currentBinPath == "" {
		currentBinPath = state.BinPath
	}

	currentBinSHA := ""
	if currentBinPath != "" {
		if sum, _, herr := sha256FileHex(currentBinPath, 0); herr == nil {
			currentBinSHA = sum
		}
	}

	if shouldTriggerAntiLoopGuard(state, cfg.CurrentVersion, currentBinSHA) {
		logger.Info("anti-loop rollback guard matched pre-upgrade binary; clearing stale upgrade state",
			"audit_event", "upgrade_anti_loop_guard_cleared",
			"upgrade_id", state.UpgradeID,
			"current_version", cfg.CurrentVersion,
			"from_version", state.FromVersion,
		)
		_ = os.Remove(w.statePath)
		_ = syncDir(stateDir)
		return w, nil
	}

	// 4. Increment boot_attempts and persist atomically.
	maxAttempts := state.MaxBootAttempts
	if maxAttempts <= 0 {
		maxAttempts = protocol.DefaultUpgradeMaxBootTries
		state.MaxBootAttempts = maxAttempts
	}
	state.BootAttempts++
	if err := writeJSONAtomic(w.statePath, state, 0o600); err != nil {
		logger.Warn("failed to persist incremented boot_attempts", "path", w.statePath, "err", err)
	}

	w.active = true
	w.state = state

	nowMs := nowFn().UnixMilli()
	if state.BootAttempts > maxAttempts {
		rerr := w.Rollback(fmt.Sprintf("max_boot_attempts_exceeded (%d/%d)", state.BootAttempts, maxAttempts))
		if rerr != nil {
			return w, fmt.Errorf("rollback on max boot attempts failed: %w", rerr)
		}
		w.startupRolledUp = true
		return w, fmt.Errorf("rolled back upgrade %s after %d boot attempts", state.UpgradeID, state.BootAttempts)
	}
	if state.DeadlineUnixMs > 0 && nowMs > state.DeadlineUnixMs {
		rerr := w.Rollback("upgrade_deadline_exceeded")
		if rerr != nil {
			return w, fmt.Errorf("rollback on deadline exceeded failed: %w", rerr)
		}
		w.startupRolledUp = true
		return w, fmt.Errorf("rolled back upgrade %s after deadline expired", state.UpgradeID)
	}

	return w, nil
}

// shouldTriggerAntiLoopGuard returns true when the running binary is confirmed
// to be the pre-upgrade binary, preventing infinite rollback loops even in
// dev -> dev testing scenarios.
func shouldTriggerAntiLoopGuard(state *UpgradeState, currentVersion, currentBinSHA string) bool {
	if state == nil {
		return false
	}
	fromSHA := strings.ToLower(strings.TrimSpace(state.FromBinarySHA256))
	targetSHA := strings.ToLower(strings.TrimSpace(state.TargetSHA256))
	curSHA := strings.ToLower(strings.TrimSpace(currentBinSHA))

	// Primary guard: binary SHA-256 comparison (requires from != target to avoid
	// false positives when upgrading to a byte-identical binary; cleanly handles
	// dev -> dev with distinct builds).
	if fromSHA != "" && (targetSHA == "" || subtle.ConstantTimeCompare([]byte(fromSHA), []byte(targetSHA)) != 1) {
		if curSHA != "" && subtle.ConstantTimeCompare([]byte(curSHA), []byte(fromSHA)) == 1 {
			return true
		}
		return false
	}

	// Fallback guard when from_binary_sha256 is absent: only when from_version != target_version.
	fromVer := buildinfo.NormalizeVersion(state.FromVersion)
	targetVer := buildinfo.NormalizeVersion(state.TargetVersion)
	curVer := buildinfo.NormalizeVersion(currentVersion)
	if fromVer != "" && targetVer != "" && fromVer != targetVer && curVer == fromVer {
		return true
	}
	return false
}

// Active reports whether an unconfirmed post-upgrade watchdog is armed.
func (w *BootWatchdog) Active() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active && !w.confirmed && !w.rolledBack
}

// PendingRollbackNotice returns the pending rollback upgrade_id and reason to
// include in AgentMeta on every handshake until ConfirmAuthSuccess clears it.
func (w *BootWatchdog) PendingRollbackNotice() (string, string) {
	if w == nil {
		return "", ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingNotice == nil {
		return "", ""
	}
	return w.pendingNotice.UpgradeID, w.pendingNotice.Reason
}

// Start arms the single-boot health confirmation timer (min(80s, deadline-now)).
// Safe to call even when the watchdog is inactive (no-op).
func (w *BootWatchdog) Start(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.active || w.confirmed || w.rolledBack || w.state == nil {
		w.mu.Unlock()
		return
	}
	wait := w.bootWatchWait
	if w.state.DeadlineUnixMs > 0 {
		rem := time.UnixMilli(w.state.DeadlineUnixMs).Sub(w.nowFn())
		if rem < wait {
			wait = rem
		}
	}
	if wait < 0 {
		wait = 0
	}
	stopCh := w.timerStopCh
	upgradeID := w.state.UpgradeID
	w.mu.Unlock()

	w.logger.Info("upgrade boot health watchdog armed",
		"audit_event", "upgrade_watchdog_armed",
		"upgrade_id", upgradeID,
		"timeout", wait.String(),
	)

	go func() {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-stopCh:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := w.Rollback("health_check_timeout"); err != nil {
				w.logger.Error("automatic upgrade rollback failed",
					"audit_event", "upgrade_rollback_failed",
					"upgrade_id", upgradeID,
					"err", err,
				)
			}
		}
	}()
}

// ConfirmAuthSuccess must be called strictly inside client.Config.OnAuthSuccess
// (after AUTH_ACK ok=true). It:
//   - Cancels any armed upgrade watchdog and removes upgrade-state.json (keeping .bak);
//   - Removes rollback-notice.json and clears the in-memory rollback notice ONLY
//     now that the central server has confirmed authentication.
func (w *BootWatchdog) ConfirmAuthSuccess() {
	if w == nil {
		return
	}
	w.mu.Lock()
	hadActive := w.active && !w.confirmed && !w.rolledBack
	var upgradeID string
	if w.state != nil {
		upgradeID = w.state.UpgradeID
	}
	hadNotice := w.pendingNotice != nil
	var noticeUpgradeID string
	if w.pendingNotice != nil {
		noticeUpgradeID = w.pendingNotice.UpgradeID
	}
	w.confirmed = true
	w.active = false
	w.pendingNotice = nil
	w.stopTimerLocked()
	statePath := w.statePath
	noticePath := w.noticePath
	stateDir := w.cfg.StateDir
	w.mu.Unlock()

	if hadActive && statePath != "" {
		if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			w.logger.Warn("failed to remove confirmed upgrade state file", "path", statePath, "err", err)
		} else {
			_ = syncDir(stateDir)
			w.logger.Info("upgrade health confirmed after central auth; state file cleared",
				"audit_event", "upgrade_health_confirmed",
				"upgrade_id", upgradeID,
			)
		}
	}
	if hadNotice && noticePath != "" {
		if err := os.Remove(noticePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			w.logger.Warn("failed to remove acknowledged rollback notice file", "path", noticePath, "err", err)
		} else {
			_ = syncDir(stateDir)
			w.logger.Info("rollback notice acknowledged by central server and cleared",
				"audit_event", "upgrade_rollback_notice_cleared",
				"upgrade_id", noticeUpgradeID,
			)
		}
	}
}

// StopForRevocation disarms the watchdog without rolling back when the central
// server returns a cryptographically verified ERR_REVOKED notice.
func (w *BootWatchdog) StopForRevocation() {
	if w == nil {
		return
	}
	w.mu.Lock()
	wasActive := w.active
	w.active = false
	w.confirmed = true
	w.stopTimerLocked()
	statePath := w.statePath
	stateDir := w.cfg.StateDir
	w.mu.Unlock()

	if wasActive && statePath != "" {
		_ = os.Remove(statePath)
		_ = syncDir(stateDir)
		w.logger.Warn("disarmed upgrade watchdog due to verified node revocation; refusing rollback",
			"audit_event", "upgrade_watchdog_disarmed_revoked",
		)
	}
}

// Rollback restores state.BakPath -> state.BinPath atomically, persists
// rollback-notice.json (0600), removes upgrade-state.json, and calls ExitFunc(1).
func (w *BootWatchdog) Rollback(reason string) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if !w.active || w.confirmed || w.rolledBack || w.state == nil {
		w.mu.Unlock()
		return nil
	}
	w.rolledBack = true
	w.active = false
	w.stopTimerLocked()
	st := *w.state
	statePath := w.statePath
	noticePath := w.noticePath
	stateDir := w.cfg.StateDir
	beforeExit := w.cfg.OnBeforeRollbackExit
	w.mu.Unlock()

	w.logger.Error("triggering automatic agent rollback",
		"audit_event", "upgrade_rollback_triggered",
		"upgrade_id", st.UpgradeID,
		"from_version", st.FromVersion,
		"target_version", st.TargetVersion,
		"reason", reason,
	)

	// 1. Validate backup exists as a regular file (never follow symlinks).
	linfo, err := os.Lstat(st.BakPath)
	if err != nil {
		return fmt.Errorf("stat backup %q: %w", st.BakPath, err)
	}
	if !linfo.Mode().IsRegular() || linfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("backup %q is not a regular file", st.BakPath)
	}

	// 2. Verify backup hash (if recorded) and --version-json matches FromVersion.
	if fromSHA := strings.ToLower(strings.TrimSpace(st.FromBinarySHA256)); fromSHA != "" {
		bakSHA, _, herr := sha256FileHex(st.BakPath, 0)
		if herr != nil {
			return fmt.Errorf("hash backup %q: %w", st.BakPath, herr)
		}
		if subtle.ConstantTimeCompare([]byte(bakSHA), []byte(fromSHA)) != 1 {
			return fmt.Errorf("backup %q sha256 mismatch (refusing corrupt rollback)", st.BakPath)
		}
	}
	if w.verifyBakFn != nil && st.FromVersion != "" {
		if verr := w.verifyBakFn(context.Background(), st.BakPath, st.FromVersion); verr != nil {
			return fmt.Errorf("verify backup version %q: %w", st.BakPath, verr)
		}
	}

	// 3. Atomic restore bak -> bin.
	if err := os.Rename(st.BakPath, st.BinPath); err != nil {
		return fmt.Errorf("restore backup %q -> %q: %w", st.BakPath, st.BinPath, err)
	}
	_ = syncDir(filepath.Dir(st.BinPath))

	// 4. Write rollback notice (0600) so the restored old binary reports it on next AUTH_ACK.
	notice := RollbackNotice{
		UpgradeID:     st.UpgradeID,
		FromVersion:   st.FromVersion,
		TargetVersion: st.TargetVersion,
		Reason:        reason,
		RolledBackAt:  w.nowFn().UnixMilli(),
	}
	if err := writeJSONAtomic(noticePath, notice, 0o600); err != nil {
		w.logger.Warn("failed to persist rollback notice", "path", noticePath, "err", err)
	}

	// 5. Remove upgrade state file so restored old binary starts cleanly.
	if err := os.Remove(statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		w.logger.Warn("failed to remove upgrade state file after rollback", "path", statePath, "err", err)
	}
	_ = syncDir(stateDir)

	if beforeExit != nil {
		beforeExit()
	}
	w.exitFn(1)
	return nil
}

// CheckEmergencyStartupRollback handles the case where a newly upgraded binary
// fails even before loading config.yaml (e.g. broken YAML parsing regression).
func CheckEmergencyStartupRollback(stateDir, currentVersion string, logger *slog.Logger, startupErr error) {
	if strings.TrimSpace(stateDir) == "" {
		return
	}
	w, err := InitBootWatchdog(WatchdogConfig{
		StateDir:       stateDir,
		CurrentVersion: currentVersion,
		Logger:         logger,
	})
	if err != nil || w == nil || !w.Active() {
		return
	}
	_ = w.Rollback(fmt.Sprintf("startup_config_load_failed: %v", startupErr))
}

func (w *BootWatchdog) stopTimerLocked() {
	if !w.timerStopped {
		w.timerStopped = true
		close(w.timerStopCh)
	}
}

func defaultVerifyBackupVersion(ctx context.Context, bakPath, expectedVersion string, timeout time.Duration) error {
	stdout, stderr, err := runSanitizedSubprocess(ctx, timeout, bakPath, "--version-json")
	if err != nil {
		return fmt.Errorf("run backup --version-json: %w (stderr=%q)", err, strings.TrimSpace(string(stderr)))
	}
	var info buildinfo.Info
	if err := json.Unmarshal(stdout, &info); err != nil {
		return fmt.Errorf("decode backup --version-json: %w", err)
	}
	if buildinfo.NormalizeVersion(info.Version) != buildinfo.NormalizeVersion(expectedVersion) {
		return fmt.Errorf("backup version %q != expected %q", info.Version, expectedVersion)
	}
	return nil
}

func readUpgradeState(path string) (*UpgradeState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st UpgradeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	if strings.TrimSpace(st.UpgradeID) == "" || strings.TrimSpace(st.BinPath) == "" || strings.TrimSpace(st.BakPath) == "" {
		return nil, errors.New("incomplete upgrade state file")
	}
	return &st, nil
}

func readRollbackNotice(path string) (*RollbackNotice, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var n RollbackNotice
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, err
	}
	if strings.TrimSpace(n.UpgradeID) == "" {
		return nil, errors.New("empty rollback notice upgrade_id")
	}
	return &n, nil
}

// writeJSONAtomic writes v as indented JSON to targetPath via a same-directory
// exclusive temp file with strict permissions, fsync, atomic rename, and dir sync.
func writeJSONAtomic(targetPath string, v any, perm os.FileMode) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	dir := filepath.Dir(targetPath)
	suffix, err := randomHex8()
	if err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%s", filepath.Base(targetPath), suffix))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := f.Chmod(perm); err != nil {
			_ = f.Close()
			return err
		}
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		_ = os.Chmod(targetPath, perm)
	}
	_ = syncDir(dir)
	return nil
}
