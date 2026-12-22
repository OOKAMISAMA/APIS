package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/executor"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// Updater orchestrates the Agent-side self-update lifecycle from pre-download
// offline verification through download, ELF & dual subprocess preflight,
// executor drain gating, atomic replacement, restarting report, and clean exit.
type Updater struct {
	cfg    Config
	logger *slog.Logger
	nowFn  func() time.Time

	mu           sync.Mutex
	activeID     string
	activeCancel context.CancelFunc
	committing   bool // true once binary swap starts (point of no cancel)
}

// New constructs a new Updater from cfg.
func New(cfg Config) *Updater {
	if cfg.RuntimeOS == "" {
		cfg.RuntimeOS = runtime.GOOS
	}
	if cfg.RuntimeArch == "" {
		cfg.RuntimeArch = runtime.GOARCH
	}
	if cfg.DownloadAttemptTimeout <= 0 {
		cfg.DownloadAttemptTimeout = DefaultDownloadAttemptTimeout
	}
	if cfg.PreflightTimeout <= 0 {
		cfg.PreflightTimeout = DefaultPreflightTimeout
	}
	if cfg.RestartReportTimeout <= 0 {
		cfg.RestartReportTimeout = DefaultRestartReportTimeout
	}
	if cfg.CheckDiskSpaceFn == nil {
		cfg.CheckDiskSpaceFn = CheckDiskSpace
	}
	if cfg.VerifyELFFn == nil {
		cfg.VerifyELFFn = VerifyELFHeader
	}
	if cfg.PreflightFn == nil {
		preflightTimeout := cfg.PreflightTimeout
		cfg.PreflightFn = func(ctx context.Context, binPath string, req protocol.UpgradeReqPayload, configPath string, allowInsecure bool) *CodedError {
			return RunPreflight(ctx, binPath, req, configPath, allowInsecure, preflightTimeout)
		}
	}
	if cfg.AtomicReplaceFn == nil {
		cfg.AtomicReplaceFn = AtomicReplace
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Updater{
		cfg:    cfg,
		logger: defaultLogger(cfg.Logger),
		nowFn:  nowFn,
	}
}

// HandleUpgradeCancel cancels an in-flight upgrade matching cancel.UpgradeID
// provided atomic binary replacement has not yet started committing.
func (u *Updater) HandleUpgradeCancel(_ context.Context, cancelReq protocol.UpgradeCancelPayload) {
	u.mu.Lock()
	if u.activeID != "" && u.activeID == cancelReq.UpgradeID && !u.committing && u.activeCancel != nil {
		u.logger.Info("canceling in-flight agent upgrade",
			"audit_event", "agent_upgrade_cancel_accepted",
			"upgrade_id", cancelReq.UpgradeID,
		)
		u.activeCancel()
	} else {
		u.logger.Info("ignoring UPGRADE_CANCEL (no matching cancelable upgrade)",
			"audit_event", "agent_upgrade_cancel_ignored",
			"upgrade_id", cancelReq.UpgradeID,
			"active_id", u.activeID,
			"committing", u.committing,
		)
	}
	u.mu.Unlock()
}

// HandleUpgradeReq processes a verified UPGRADE_REQ end-to-end.
// Its signature matches client.Config.OnUpgradeReq directly.
func (u *Updater) HandleUpgradeReq(ctx context.Context, req protocol.UpgradeReqPayload) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Step 1: Reject immediately (0 bytes downloaded) if locally disabled or unsupported.
	if u.cfg.Policy.IsLocallyDisabled(nil) {
		u.reportFailed(ctx, req.UpgradeID, ProbeReasonDisabledByConfig, "self-update is disabled by local configuration or environment")
		return
	}
	if !u.cfg.Probe.Capability.Supported {
		code := u.cfg.Probe.Capability.Reason
		if code == "" {
			code = ErrCodeSelfUpdateDisabled
		}
		u.reportFailed(ctx, req.UpgradeID, code, fmt.Sprintf("node does not support remote self-update (%s)", code))
		return
	}

	// Step 2: Pre-download offline trust-chain closure & anti-downgrade (0 bytes downloaded).
	if cerr := VerifyPreDownload(req, u.cfg.Policy, u.cfg.CurrentVersion, u.cfg.RuntimeOS, u.cfg.RuntimeArch); cerr != nil {
		u.logger.Error("rejected UPGRADE_REQ during pre-download verification",
			"audit_event", "agent_upgrade_predownload_rejected",
			"upgrade_id", req.UpgradeID,
			"error_code", cerr.Code,
			"err", cerr.Error(),
		)
		u.reportFailed(ctx, req.UpgradeID, cerr.Code, cerr.Error())
		return
	}

	// Step 3: Check ticket expiration and disk space before starting.
	if u.nowFn().UnixMilli() > req.ExpiresAt {
		u.reportFailed(ctx, req.UpgradeID, ErrCodeUpgradeExpired, "upgrade ticket already expired")
		return
	}
	requiredDisk := 3*req.FileSize + DiskReserveBytes
	if err := u.cfg.CheckDiskSpaceFn(u.cfg.Probe.BinDir, requiredDisk); err != nil {
		code := ErrCodeInsufficientDisk
		if errors.Is(err, ErrUnsupportedOS) {
			code = ErrCodeUnsupportedOS
		}
		u.reportFailed(ctx, req.UpgradeID, code, err.Error())
		return
	}

	// Step 4: Claim single active upgrade slot.
	upgradeCtx, upgradeCancel := context.WithCancel(ctx)
	u.mu.Lock()
	if u.activeID != "" {
		existing := u.activeID
		u.mu.Unlock()
		upgradeCancel()
		u.reportFailed(ctx, req.UpgradeID, ErrCodeUpgradeInProgress, fmt.Sprintf("another upgrade %q is already in progress", existing))
		return
	}
	u.activeID = req.UpgradeID
	u.activeCancel = upgradeCancel
	u.committing = false
	u.mu.Unlock()

	defer func() {
		upgradeCancel()
		u.mu.Lock()
		if u.activeID == req.UpgradeID {
			u.activeID = ""
			u.activeCancel = nil
			u.committing = false
		}
		u.mu.Unlock()
	}()

	tmpPath := filepath.Join(u.cfg.Probe.BinDir, TempFilePrefix+req.UpgradeID+TempFileSuffix)
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	// Step 5: Downloading stage.
	u.reportStatus(ctx, protocol.UpgradeStatusPayload{
		UpgradeID:      req.UpgradeID,
		Stage:          protocol.UpgradeStageDownloading,
		ProgressPct:    0,
		TotalBytes:     req.FileSize,
		CurrentVersion: u.cfg.CurrentVersion,
	})

	_, _, dlErr := DownloadBinary(
		upgradeCtx,
		u.cfg.Downloader,
		req,
		tmpPath,
		u.cfg.DownloadAttemptTimeout,
		u.cfg.DownloadBackoffs,
		u.nowFn,
		func(written, total int64, pct int) {
			u.reportStatus(ctx, protocol.UpgradeStatusPayload{
				UpgradeID:       req.UpgradeID,
				Stage:           protocol.UpgradeStageDownloading,
				ProgressPct:     pct,
				BytesDownloaded: written,
				TotalBytes:      total,
				CurrentVersion:  u.cfg.CurrentVersion,
			})
		},
	)
	if dlErr != nil {
		if upgradeCtx.Err() != nil && ctx.Err() == nil {
			u.reportCanceled(ctx, req.UpgradeID)
			return
		}
		u.reportFailed(ctx, req.UpgradeID, dlErr.Code, dlErr.Error())
		return
	}

	if upgradeCtx.Err() != nil && ctx.Err() == nil {
		u.reportCanceled(ctx, req.UpgradeID)
		return
	}

	// Step 6: Verifying stage (ELF header + --version-json + --check-config).
	u.reportStatus(ctx, protocol.UpgradeStatusPayload{
		UpgradeID:      req.UpgradeID,
		Stage:          protocol.UpgradeStageVerifying,
		ProgressPct:    100,
		TotalBytes:     req.FileSize,
		CurrentVersion: u.cfg.CurrentVersion,
	})

	if err := u.cfg.VerifyELFFn(tmpPath, req.TargetArch); err != nil {
		u.reportFailed(ctx, req.UpgradeID, ErrCodeInvalidELF, fmt.Sprintf("ELF verification failed: %v", err))
		return
	}
	if perr := u.cfg.PreflightFn(upgradeCtx, tmpPath, req, u.cfg.EffectiveConfigPath, u.cfg.AllowInsecureTransport); perr != nil {
		if upgradeCtx.Err() != nil && ctx.Err() == nil {
			u.reportCanceled(ctx, req.UpgradeID)
			return
		}
		u.reportFailed(ctx, req.UpgradeID, perr.Code, perr.Error())
		return
	}

	if upgradeCtx.Err() != nil && ctx.Err() == nil {
		u.reportCanceled(ctx, req.UpgradeID)
		return
	}

	// Step 7: Applying stage — executor drain gate (still cancelable during drain wait!).
	u.reportStatus(ctx, protocol.UpgradeStatusPayload{
		UpgradeID:      req.UpgradeID,
		Stage:          protocol.UpgradeStageApplying,
		ProgressPct:    100,
		TotalBytes:     req.FileSize,
		CurrentVersion: u.cfg.CurrentVersion,
	})

	if u.cfg.Executor != nil {
		busyPolicy, drainSec, verr := protocol.ValidateUpgradeReqDrainFields(req)
		if verr != nil {
			u.reportFailed(ctx, req.UpgradeID, ErrCodeApplyFailed, fmt.Sprintf("invalid upgrade drain parameters: %v", verr))
			return
		}
		drainTimeout := time.Duration(drainSec) * time.Second
		if derr := u.cfg.Executor.BeginUpgradeDrain(upgradeCtx, busyPolicy, drainTimeout); derr != nil {
			switch {
			case errors.Is(derr, executor.ErrExecutorBusy):
				u.reportFailed(ctx, req.UpgradeID, ErrCodeNodeBusy, derr.Error())
			case errors.Is(derr, executor.ErrDrainTimeout):
				u.reportFailed(ctx, req.UpgradeID, ErrCodeDrainTimeout, derr.Error())
			case upgradeCtx.Err() != nil && ctx.Err() == nil:
				u.reportCanceled(ctx, req.UpgradeID)
			default:
				u.reportFailed(ctx, req.UpgradeID, ErrCodeApplyFailed, derr.Error())
			}
			return
		}
	}

	// Point of no return: re-check cancel under lock before touching live binary.
	u.mu.Lock()
	if upgradeCtx.Err() != nil && ctx.Err() == nil {
		u.mu.Unlock()
		if u.cfg.Executor != nil {
			u.cfg.Executor.AbortUpgradeDrain()
		}
		u.reportCanceled(ctx, req.UpgradeID)
		return
	}
	u.committing = true
	u.mu.Unlock()

	// Step 8: Atomic backup + stateDir/.apis-agent-upgrade-state.json + os.Rename(tmp, bin).
	replaceParams := ReplaceParams{
		UpgradeID:       req.UpgradeID,
		FromVersion:     u.cfg.CurrentVersion,
		TargetVersion:   req.TargetVersion,
		TargetSHA256:    req.SHA256,
		BinPath:         u.cfg.Probe.BinaryPath,
		TmpPath:         tmpPath,
		StateDir:        u.cfg.Probe.StateDir,
		DeadlineUnixMs:  u.nowFn().Add(time.Duration(protocol.DefaultUpgradeStateDeadSec) * time.Second).UnixMilli(),
		MaxBootAttempts: protocol.DefaultUpgradeMaxBootTries,
		Logger:          u.logger,
	}
	if err := u.cfg.AtomicReplaceFn(replaceParams); err != nil {
		if u.cfg.Executor != nil {
			u.cfg.Executor.AbortUpgradeDrain()
		}
		code := ErrCodeApplyFailed
		if errors.Is(err, ErrUnsupportedOS) {
			code = ErrCodeUnsupportedOS
		}
		u.reportFailed(ctx, req.UpgradeID, code, fmt.Sprintf("atomic binary replace failed: %v", err))
		return
	}
	// Rename consumed tmpPath; do not attempt removal in defer.
	keepTmp = true

	// Step 9: Post-rename finalization — MUST restart even if reporting fails!
	u.reportRestartingBestEffort(req.UpgradeID, req.FileSize)

	u.logger.Info("binary atomically replaced; triggering graceful shutdown for systemd restart",
		"audit_event", "agent_upgrade_restarting",
		"upgrade_id", req.UpgradeID,
		"from_version", u.cfg.CurrentVersion,
		"target_version", req.TargetVersion,
	)

	if u.cfg.OnRequestRestart != nil {
		u.cfg.OnRequestRestart()
	}
}

func (u *Updater) reportRestartingBestEffort(upgradeID string, totalBytes int64) {
	if u.cfg.Reporter == nil {
		return
	}
	reportCtx, cancel := context.WithTimeout(context.Background(), u.cfg.RestartReportTimeout)
	defer cancel()
	if err := u.cfg.Reporter.SendUpgradeStatus(reportCtx, protocol.UpgradeStatusPayload{
		UpgradeID:      upgradeID,
		Stage:          protocol.UpgradeStageRestarting,
		ProgressPct:    100,
		TotalBytes:     totalBytes,
		CurrentVersion: u.cfg.CurrentVersion,
	}); err != nil {
		u.logger.Warn("failed to send UPGRADE_STATUS(restarting); proceeding with restart anyway",
			"upgrade_id", upgradeID,
			"err", err,
		)
	}
}

func (u *Updater) reportStatus(ctx context.Context, payload protocol.UpgradeStatusPayload) {
	if u.cfg.Reporter == nil {
		return
	}
	base := ctx
	if base == nil || base.Err() != nil {
		base = context.Background()
	}
	reportCtx, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	if err := u.cfg.Reporter.SendUpgradeStatus(reportCtx, payload); err != nil {
		u.logger.Warn("failed to send UPGRADE_STATUS",
			"upgrade_id", payload.UpgradeID,
			"stage", payload.Stage,
			"err", err,
		)
	}
}

func (u *Updater) reportFailed(ctx context.Context, upgradeID, code, msg string) {
	u.reportStatus(ctx, protocol.UpgradeStatusPayload{
		UpgradeID:      upgradeID,
		Stage:          protocol.UpgradeStageFailed,
		CurrentVersion: u.cfg.CurrentVersion,
		ErrorCode:      code,
		ErrorMsg:       msg,
	})
}

func (u *Updater) reportCanceled(ctx context.Context, upgradeID string) {
	u.reportStatus(ctx, protocol.UpgradeStatusPayload{
		UpgradeID:      upgradeID,
		Stage:          protocol.UpgradeStageCanceled,
		CurrentVersion: u.cfg.CurrentVersion,
	})
}
