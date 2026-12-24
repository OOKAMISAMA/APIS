//go:build linux

package updater

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type linuxProbeDeps struct {
	runtimeOS     string
	getenv        func(string) string
	getpid        func() int
	getppid       func() int
	executable    func() (string, error)
	evalSymlinks  func(string) (string, error)
	stat          func(string) (os.FileInfo, error)
	readFile      func(string) ([]byte, error)
	checkWritable func(string) bool
}

func defaultLinuxProbeDeps(getenv func(string) string) linuxProbeDeps {
	if getenv == nil {
		getenv = os.Getenv
	}
	return linuxProbeDeps{
		runtimeOS:     runtime.GOOS,
		getenv:        getenv,
		getpid:        os.Getpid,
		getppid:       os.Getppid,
		executable:    os.Executable,
		evalSymlinks:  filepath.EvalSymlinks,
		stat:          os.Stat,
		readFile:      os.ReadFile,
		checkWritable: probeDirWritable,
	}
}

// ProbeEnvironment inspects local policy, Linux container/systemd runtime mode,
// and real write access on both binDir and stateDir without weakening sandboxes.
func ProbeEnvironment(cfg ProbeConfig) ProbeResult {
	return probeLinuxWithDeps(cfg, defaultLinuxProbeDeps(cfg.Getenv))
}

func probeLinuxWithDeps(cfg ProbeConfig, deps linuxProbeDeps) ProbeResult {
	execPath := strings.TrimSpace(cfg.ExecPath)
	if execPath == "" && deps.executable != nil {
		if p, err := deps.executable(); err == nil {
			execPath = p
		}
	}
	if execPath != "" && deps.evalSymlinks != nil {
		if resolved, err := deps.evalSymlinks(execPath); err == nil && resolved != "" {
			execPath = resolved
		}
	}
	binDir := ""
	if execPath != "" {
		binDir = filepath.Dir(execPath)
	}
	stateDir := ResolveStateDir(cfg.ConfigPath, cfg.Policy.StateDir)

	hasSystemdDir := dirExistsWithStat(deps.stat, "/run/systemd/system")
	isContainer := detectLinuxContainer(deps, hasSystemdDir)
	hasSystemd := detectSystemdManaged(deps, hasSystemdDir)

	disabled := cfg.Policy.IsLocallyDisabled(deps.getenv)
	binWritable := false
	stateWritable := false
	if !disabled && deps.runtimeOS == "linux" && !isContainer && hasSystemd {
		binWritable = deps.checkWritable(binDir)
		if binWritable {
			stateWritable = deps.checkWritable(stateDir)
		}
	}

	cap := evaluateLinuxProbe(linuxProbeFacts{
		DisabledByConfig: disabled,
		RuntimeOS:        deps.runtimeOS,
		IsContainer:      isContainer,
		HasSystemd:       hasSystemd,
		BinDirWritable:   binWritable,
		StateDirWritable: stateWritable,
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

func detectSystemdManaged(deps linuxProbeDeps, hasSystemdDir bool) bool {
	if !hasSystemdDir {
		return false
	}
	if deps.getenv != nil && strings.TrimSpace(deps.getenv("INVOCATION_ID")) != "" {
		return true
	}
	// Legacy systemd (< v232, e.g. CentOS/RHEL 7 systemd v219) does not inject
	// INVOCATION_ID. Fall back to verifying that the process is directly spawned
	// by PID 1 inside a dedicated systemd system .service cgroup.
	if deps.getppid != nil && deps.getppid() == 1 && deps.readFile != nil {
		if raw, err := deps.readFile("/proc/self/cgroup"); err == nil {
			return isSystemdServiceCgroupContent(string(raw))
		}
	}
	return false
}

func detectLinuxContainer(deps linuxProbeDeps, hasSystemdDir bool) bool {
	if fileOrDirExists(deps.stat, "/.dockerenv") || fileOrDirExists(deps.stat, "/run/.containerenv") {
		return true
	}
	if deps.readFile != nil {
		if raw, err := deps.readFile("/proc/1/cgroup"); err == nil {
			lower := strings.ToLower(string(raw))
			for _, marker := range []string{"docker", "kubepods", "containerd", "lxc", "podman", "crio"} {
				if strings.Contains(lower, marker) {
					return true
				}
			}
		}
	}
	if deps.getpid != nil && deps.getpid() == 1 && !hasSystemdDir {
		return true
	}
	return false
}

func fileOrDirExists(statFn func(string) (os.FileInfo, error), p string) bool {
	if statFn == nil {
		return false
	}
	_, err := statFn(p)
	return err == nil
}

func dirExistsWithStat(statFn func(string) (os.FileInfo, error), p string) bool {
	if statFn == nil {
		return false
	}
	info, err := statFn(p)
	return err == nil && info != nil && info.IsDir()
}
