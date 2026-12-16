//go:build !linux

package updater

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ProbeEnvironment reports unsupported_os (or disabled_by_config when locally
// disabled) on non-Linux hosts while preserving accurate local policy metadata.
func ProbeEnvironment(cfg ProbeConfig) ProbeResult {
	execPath := strings.TrimSpace(cfg.ExecPath)
	if execPath == "" {
		if p, err := os.Executable(); err == nil {
			execPath = p
		}
	}
	if execPath != "" {
		if resolved, err := filepath.EvalSymlinks(execPath); err == nil && resolved != "" {
			execPath = resolved
		}
	}
	binDir := ""
	if execPath != "" {
		binDir = filepath.Dir(execPath)
	}
	stateDir := ResolveStateDir(cfg.ConfigPath, cfg.Policy.StateDir)

	cap := evaluateLinuxProbe(linuxProbeFacts{
		DisabledByConfig: cfg.Policy.IsLocallyDisabled(cfg.Getenv),
		RuntimeOS:        runtime.GOOS,
		IsContainer:      false,
		HasSystemd:       false,
		BinDirWritable:   false,
		StateDirWritable: false,
		VerifyReleaseSig: cfg.Policy.EffectiveVerifyPolicy(),
		AllowDowngrade:   cfg.Policy.AllowDowngrade,
	})

	return ProbeResult{
		Capability: cap,
		BinaryPath: execPath,
		BinDir:     binDir,
		StateDir:   stateDir,
	}
}
