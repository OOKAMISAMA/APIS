//go:build linux

package updater

import (
	"os"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

type fakeDirInfo struct{ name string }

func (f fakeDirInfo) Name() string       { return f.name }
func (f fakeDirInfo) Size() int64        { return 0 }
func (f fakeDirInfo) Mode() os.FileMode  { return os.ModeDir | 0o755 }
func (f fakeDirInfo) ModTime() time.Time { return time.Time{} }
func (f fakeDirInfo) IsDir() bool        { return true }
func (f fakeDirInfo) Sys() any           { return nil }

func TestProbeLinuxWithDeps_LegacySystemdV219Fallback(t *testing.T) {
	baseCfg := ProbeConfig{
		Policy: Policy{
			Enabled:                true,
			VerifyReleaseSignature: protocol.SelfUpdateVerifyStrict,
		},
		ConfigPath: "/etc/apis-agent/config.yaml",
		ExecPath:   "/usr/local/bin/apis-agent",
	}

	makeDeps := func(invID string, ppid int, selfCgroup string) linuxProbeDeps {
		return linuxProbeDeps{
			runtimeOS: "linux",
			getenv: func(k string) string {
				if k == "INVOCATION_ID" {
					return invID
				}
				return ""
			},
			getpid:  func() int { return 4321 },
			getppid: func() int { return ppid },
			stat: func(p string) (os.FileInfo, error) {
				if p == "/run/systemd/system" {
					return fakeDirInfo{name: "system"}, nil
				}
				return nil, os.ErrNotExist
			},
			readFile: func(p string) ([]byte, error) {
				switch p {
				case "/proc/1/cgroup":
					return []byte("1:name=systemd:/\n"), nil
				case "/proc/self/cgroup":
					return []byte(selfCgroup), nil
				default:
					return nil, os.ErrNotExist
				}
			},
			checkWritable: func(string) bool { return true },
		}
	}

	// 1. CentOS 7 systemd v219: no INVOCATION_ID, PPID=1, cgroup under system.slice/apis-agent.service -> supported!
	resLegacy := probeLinuxWithDeps(baseCfg, makeDeps("", 1, "1:name=systemd:/system.slice/apis-agent.service\n"))
	if !resLegacy.Capability.Supported || resLegacy.Capability.RuntimeMode != RuntimeModeSystemd || resLegacy.Capability.Reason != "" {
		t.Fatalf("expected legacy systemd v219 to be supported, got %+v", resLegacy.Capability)
	}

	// 2. Manual nohup process reparented to PID 1 under user.slice session.scope -> rejected as no_service_manager.
	resNohup := probeLinuxWithDeps(baseCfg, makeDeps("", 1, "1:name=systemd:/user.slice/user-0.slice/session-42.scope\n"))
	if resNohup.Capability.Supported || resNohup.Capability.Reason != ProbeReasonNoServiceManager {
		t.Fatalf("expected nohup user.slice process to fail with no_service_manager, got %+v", resNohup.Capability)
	}

	// 3. Foreground process started from shell (PPID != 1) even if cgroup looks like a service -> rejected.
	resShell := probeLinuxWithDeps(baseCfg, makeDeps("", 9999, "1:name=systemd:/system.slice/apis-agent.service\n"))
	if resShell.Capability.Supported || resShell.Capability.Reason != ProbeReasonNoServiceManager {
		t.Fatalf("expected non-PID1 parent without INVOCATION_ID to fail with no_service_manager, got %+v", resShell.Capability)
	}
}
