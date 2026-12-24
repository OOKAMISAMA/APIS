package updater

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// File naming, limits, and environment variable constants.
const (
	StateFileName          = ".apis-agent-upgrade-state.json"
	RollbackNoticeFileName = ".apis-agent-rollback-notice.json"
	TempFilePrefix         = ".apis-agent.upgrade."
	TempFileSuffix         = ".tmp"
	BackupSuffix           = ".bak"
	StaleTempMaxAge        = 1 * time.Hour

	EnvDisableSelfUpdate = "APIS_DISABLE_SELF_UPDATE"

	DefaultDownloadAttemptTimeout = 120 * time.Second
	DefaultPreflightTimeout       = 5 * time.Second
	DefaultRestartReportTimeout   = 5 * time.Second
	DiskReserveBytes              = 16 * 1024 * 1024 // 16 MiB safety margin

	MaxPreflightStdoutBytes = 64 * 1024 // 64 KiB cap for --version-json
	MaxPreflightStderrBytes = 16 * 1024 // 16 KiB cap for preflight stderr
	MaxErrorBodyBytes       = 8 * 1024  // 8 KiB cap for download HTTP error JSON
)

// Machine-readable error codes reported in UPGRADE_STATUS(stage="failed").
const (
	ErrCodeSelfUpdateDisabled     = "self_update_disabled"
	ErrCodeMissingReleaseSig      = "missing_release_signature"
	ErrCodeInvalidReleaseSig      = "invalid_release_signature"
	ErrCodeManifestMismatch       = "manifest_mismatch"
	ErrCodeDowngradeForbidden     = "downgrade_forbidden"
	ErrCodeInvalidRequest         = "invalid_upgrade_request"
	ErrCodeInsufficientDisk       = "insufficient_disk_space"
	ErrCodeAssetChanged           = "asset_changed"
	ErrCodeDownloadFailed         = "download_failed"
	ErrCodeRedirectBlocked        = "redirect_blocked"
	ErrCodeSizeMismatch           = "size_mismatch"
	ErrCodeChecksumMismatch       = "checksum_mismatch"
	ErrCodeInvalidELF             = "invalid_elf"
	ErrCodePreflightVersionFailed = "preflight_version_failed"
	ErrCodePreflightConfigFailed  = "preflight_config_failed"
	ErrCodeNodeBusy               = "node_busy"
	ErrCodeDrainTimeout           = "drain_timeout"
	ErrCodeApplyFailed            = "apply_failed"
	ErrCodeUpgradeExpired         = "upgrade_expired"
	ErrCodeUpgradeInProgress      = "upgrade_in_progress"
	ErrCodeUnsupportedOS          = "unsupported_os"
)

// Self-update capability probe reasons (aligned with protocol.SelfUpdateCapability.Reason).
const (
	ProbeReasonDisabledByConfig     = "disabled_by_config"
	ProbeReasonUnsupportedOS        = "unsupported_os"
	ProbeReasonContainerEnvironment = "container_environment"
	ProbeReasonNoServiceManager     = "no_service_manager"
	ProbeReasonBinaryDirNotWritable = "binary_dir_not_writable"
	ProbeReasonStateDirNotWritable  = "state_dir_not_writable"

	RuntimeModeSystemd    = "systemd"
	RuntimeModeContainer  = "container"
	RuntimeModeStandalone = "standalone"
)

// Sentinel errors returned by updater components.
var (
	ErrAssetChanged          = errors.New("updater: release asset changed on disk")
	ErrUnsupportedOS         = errors.New("updater: self-update is only supported on Linux")
	ErrInsufficientDiskSpace = errors.New("updater: insufficient disk space in binary directory")
	ErrUpgradeInProgress     = errors.New("updater: another upgrade is already in progress")
)

// CodedError carries a machine-readable protocol error_code alongside a
// human-readable message and optional wrapped cause.
type CodedError struct {
	Code    string
	Message string
	Err     error
}

func (e *CodedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *CodedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newCodedError(code, msg string, err error) *CodedError {
	return &CodedError{Code: code, Message: msg, Err: err}
}

// Policy represents local-only self-update configuration loaded from config.yaml
// and CLI flags. Central servers can never remotely relax these controls.
type Policy struct {
	Enabled                bool
	DisabledByCLI          bool
	VerifyReleaseSignature string // "strict" (default) | "server_only"
	ReleasePublicKey       string // optional Base64 Ed25519 override
	AllowDowngrade         bool
	StateDir               string
}

// EffectiveVerifyPolicy returns the normalized signature verification policy
// ("strict" by default; only "server_only" disables mandatory offline sigs).
func (p Policy) EffectiveVerifyPolicy() string {
	if strings.EqualFold(strings.TrimSpace(p.VerifyReleaseSignature), protocol.SelfUpdateVerifyServerOnly) {
		return protocol.SelfUpdateVerifyServerOnly
	}
	return protocol.SelfUpdateVerifyStrict
}

// IsLocallyDisabled reports whether self-update is disabled via config, CLI
// flag, or the one-way tightening APIS_DISABLE_SELF_UPDATE environment variable.
func (p Policy) IsLocallyDisabled(getenv func(string) string) bool {
	if p.DisabledByCLI || !p.Enabled {
		return true
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return isDisableEnvSet(getenv(EnvDisableSelfUpdate))
}

// isDisableEnvSet parses APIS_DISABLE_SELF_UPDATE strictly as a one-way
// tightening toggle ("true" / "1" disables; any other value does not enable).
func isDisableEnvSet(raw string) bool {
	v := strings.TrimSpace(raw)
	return strings.EqualFold(v, "true") || v == "1"
}

// ResolveStateDir determines the directory for upgrade state and rollback
// notice JSON files (explicit upgrade.state_dir, falling back to config.yaml dir).
func ResolveStateDir(configPath, overrideStateDir string) string {
	if dir := strings.TrimSpace(overrideStateDir); dir != "" {
		return filepath.Clean(dir)
	}
	cfg := strings.TrimSpace(configPath)
	if cfg == "" {
		return ""
	}
	return filepath.Dir(filepath.Clean(cfg))
}

// ProbeConfig configures startup environment and dual-directory writability probing.
type ProbeConfig struct {
	Policy     Policy
	ConfigPath string
	ExecPath   string // optional override for os.Executable()
	Getenv     func(string) string
}

// ProbeResult captures both the protocol capability reported to the central
// server and resolved filesystem paths used by the updater and watchdog.
type ProbeResult struct {
	Capability protocol.SelfUpdateCapability
	BinaryPath string
	BinDir     string
	StateDir   string
}

// ExecutorDrainer is implemented by *executor.Executor.
type ExecutorDrainer interface {
	BeginUpgradeDrain(ctx context.Context, policy string, timeout time.Duration) error
	AbortUpgradeDrain()
}

// Downloader is implemented by *client.Client via DoSignedAgentGET.
type Downloader interface {
	DoSignedAgentGET(ctx context.Context, relPath string) (*http.Response, error)
}

// StatusReporter is implemented by *client.Client via SendUpgradeStatus.
type StatusReporter interface {
	SendUpgradeStatus(ctx context.Context, payload protocol.UpgradeStatusPayload) error
}

// Config configures an Updater instance.
type Config struct {
	Policy                 Policy
	Probe                  ProbeResult
	CurrentVersion         string
	RuntimeOS              string
	RuntimeArch            string
	EffectiveConfigPath    string
	AllowInsecureTransport bool

	Executor         ExecutorDrainer
	Downloader       Downloader
	Reporter         StatusReporter
	OnRequestRestart func()

	// Optional hooks for deterministic unit testing.
	DownloadBackoffs       []time.Duration
	DownloadAttemptTimeout time.Duration
	PreflightTimeout       time.Duration
	RestartReportTimeout   time.Duration
	CheckDiskSpaceFn       func(dir string, requiredBytes int64) error
	VerifyELFFn            func(filePath, targetArch string) error
	PreflightFn            func(ctx context.Context, binPath string, req protocol.UpgradeReqPayload, configPath string, allowInsecure bool) *CodedError
	AtomicReplaceFn        func(params ReplaceParams) error
	Logger                 *slog.Logger
	Now                    func() time.Time
}

// ReplaceParams holds all inputs for atomic binary replacement.
type ReplaceParams struct {
	UpgradeID       string
	FromVersion     string
	TargetVersion   string
	TargetSHA256    string
	BinPath         string
	TmpPath         string
	StateDir        string
	DeadlineUnixMs  int64
	MaxBootAttempts int
	Logger          *slog.Logger
}

// linuxProbeFacts holds OS-probed environment facts so Linux probe decision
// ordering can be exhaustively unit-tested across all platforms.
type linuxProbeFacts struct {
	DisabledByConfig bool
	RuntimeOS        string
	IsContainer      bool
	HasSystemd       bool
	BinDirWritable   bool
	StateDirWritable bool
	VerifyReleaseSig string
	AllowDowngrade   bool
}

func evaluateLinuxProbe(f linuxProbeFacts) protocol.SelfUpdateCapability {
	mode := RuntimeModeStandalone
	if f.IsContainer {
		mode = RuntimeModeContainer
	} else if f.HasSystemd {
		mode = RuntimeModeSystemd
	}

	cap := protocol.SelfUpdateCapability{
		Supported:        false,
		RuntimeMode:      mode,
		VerifyReleaseSig: f.VerifyReleaseSig,
		AllowDowngrade:   f.AllowDowngrade,
	}

	switch {
	case f.DisabledByConfig:
		cap.Reason = ProbeReasonDisabledByConfig
	case f.RuntimeOS != "linux":
		cap.Reason = ProbeReasonUnsupportedOS
	case f.IsContainer:
		cap.Reason = ProbeReasonContainerEnvironment
	case !f.HasSystemd:
		cap.Reason = ProbeReasonNoServiceManager
	case !f.BinDirWritable:
		cap.Reason = ProbeReasonBinaryDirNotWritable
	case !f.StateDirWritable:
		cap.Reason = ProbeReasonStateDirNotWritable
	default:
		cap.Supported = true
		cap.Reason = ""
	}
	return cap
}

// isSystemdServiceCgroupContent reports whether /proc/self/cgroup content places
// the current process directly inside a dedicated systemd system .service cgroup
// (supporting both cgroup v1 name=systemd on legacy systemd < v232 such as
// CentOS/RHEL 7 systemd v219 and cgroup v2 unified hierarchy 0::).
// Interactive user sessions (user.slice / *.scope) and host login/cron/runtime
// services (sshd, cron, getty, docker, containerd) are excluded to avoid false
// positives for manually backgrounded (nohup) processes reparented to PID 1.
func isSystemdServiceCgroupContent(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		parts := strings.SplitN(trimmed, ":", 3)
		if len(parts) != 3 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		controllers := strings.TrimSpace(parts[1])
		cgPath := strings.TrimSpace(parts[2])

		isUnified := id == "0" && controllers == ""
		isSystemdV1 := false
		if !isUnified && controllers != "" {
			for _, ctrl := range strings.Split(controllers, ",") {
				if strings.TrimSpace(ctrl) == "name=systemd" {
					isSystemdV1 = true
					break
				}
			}
		}
		if !isUnified && !isSystemdV1 {
			continue
		}

		var segments []string
		for _, seg := range strings.Split(cgPath, "/") {
			if seg != "" {
				segments = append(segments, seg)
			}
		}
		if len(segments) == 0 {
			continue
		}

		inUserSlice := false
		for _, seg := range segments {
			if strings.EqualFold(seg, "user.slice") {
				inUserSlice = true
				break
			}
		}
		if inUserSlice {
			continue
		}

		unit := segments[len(segments)-1]
		unitLower := strings.ToLower(unit)
		if !strings.HasSuffix(unitLower, ".service") || len(unitLower) <= len(".service") {
			continue
		}
		if isExcludedHostSessionService(unitLower) {
			continue
		}
		return true
	}
	return false
}

func isExcludedHostSessionService(unitLower string) bool {
	switch unitLower {
	case "sshd.service", "ssh.service", "dropbear.service",
		"cron.service", "crond.service", "anacron.service", "atd.service",
		"docker.service", "containerd.service", "podman.service", "crio.service":
		return true
	}
	for _, prefix := range []string{"getty@", "serial-getty@", "console-getty@", "container-getty@", "autovt@"} {
		if strings.HasPrefix(unitLower, prefix) {
			return true
		}
	}
	return false
}

// probeDirWritable tests whether dir exists and allows atomic file creation
// and deletion by creating and immediately removing a hidden 0600 probe file.
func probeDirWritable(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return false
	}
	probePath := filepath.Join(dir, ".apis-agent-write-probe."+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(probePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	if err := os.Remove(probePath); err != nil {
		return false
	}
	return true
}

// CleanupStaleTemps removes leftover temporary upgrade files older than maxAge
// from binDir on normal agent startup. It never removes .bak files.
func CleanupStaleTemps(binDir string, maxAge time.Duration, now time.Time) int {
	if strings.TrimSpace(binDir) == "" {
		return 0
	}
	if maxAge <= 0 {
		maxAge = StaleTempMaxAge
	}
	if now.IsZero() {
		now = time.Now()
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		isUpgradeTmp := strings.HasPrefix(name, TempFilePrefix) && strings.HasSuffix(name, TempFileSuffix)
		isBakTmp := strings.Contains(name, ".bak.tmp.")
		if !isUpgradeTmp && !isBakTmp {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) >= maxAge {
			if os.Remove(filepath.Join(binDir, name)) == nil {
				removed++
			}
		}
	}
	return removed
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

func randomHex8() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate random suffix: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
