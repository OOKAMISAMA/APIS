package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/executor"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

func genReleaseKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func buildSignedUpgradeReq(t *testing.T, priv ed25519.PrivateKey, upgradeID, version, arch string, payload []byte) protocol.UpgradeReqPayload {
	t.Helper()
	binName := "apis-agent-linux-" + arch
	binSHA := sha256HexBytes(payload)
	manifest := agentManifest{
		SchemaVersion: 1,
		Version:       version,
		GitCommit:     "abc1234",
		BuildTime:     "2026-12-16T00:00:00Z",
		Assets: []manifestAsset{
			{
				OS:        "linux",
				Arch:      arch,
				Filename:  binName,
				SizeBytes: int64(len(payload)),
				SHA256:    binSHA,
			},
		},
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	sums := fmt.Sprintf("%s  %s\n%s *%s\n", binSHA, binName, sha256HexBytes(manifestRaw), manifestFilename)
	var sigB64 string
	if priv != nil {
		sig := ed25519.Sign(priv, []byte(sums))
		sigB64 = base64.StdEncoding.EncodeToString(sig)
	}
	now := time.Now().UnixMilli()
	return protocol.UpgradeReqPayload{
		UpgradeID:           upgradeID,
		TargetVersion:       version,
		TargetOS:            "linux",
		TargetArch:          arch,
		SHA256:              binSHA,
		FileSize:            int64(len(payload)),
		DownloadPath:        protocol.ExpectedUpgradeDownloadPath(upgradeID),
		BusyPolicy:          protocol.UpgradeBusyPolicyReject,
		DrainTimeoutSec:     120,
		ReleaseManifestText: string(manifestRaw),
		ReleaseSumsText:     sums,
		ReleaseSumsSigB64:   sigB64,
		IssuedAt:            now,
		ExpiresAt:           now + int64(protocol.DefaultUpgradeExpireSec)*1000,
		Nonce:               strings.Repeat("a", protocol.AuthNonceHexLen),
	}
}

func TestParseSHA256SUMS_StrictRules(t *testing.T) {
	h1 := strings.Repeat("a", 64)
	h2 := strings.Repeat("B", 64)

	valid := fmt.Sprintf("# comment\n\n%s  apis-agent-linux-amd64\n%s *agent-manifest.json\r\n", h1, h2)
	got, err := ParseSHA256SUMS([]byte(valid))
	if err != nil {
		t.Fatalf("ParseSHA256SUMS(valid): %v", err)
	}
	if got["apis-agent-linux-amd64"] != h1 || got["agent-manifest.json"] != strings.ToLower(h2) {
		t.Fatalf("unexpected parsed map: %+v", got)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"only_comments", "# just a comment\n"},
		{"single_space_sep", h1 + " apis-agent-linux-amd64\n"},
		{"tab_sep", h1 + "\tapis-agent-linux-amd64\n"},
		{"duplicate_same_hash", h1 + "  foo\n" + h1 + "  foo\n"},
		{"duplicate_diff_hash", h1 + "  foo\n" + strings.Repeat("c", 64) + "  foo\n"},
		{"dot_slash_path", h1 + "  ./apis-agent-linux-amd64\n"},
		{"slash_path", h1 + "  sub/apis-agent-linux-amd64\n"},
		{"backslash_path", h1 + "  sub\\apis-agent-linux-amd64\n"},
		{"traversal_dotdot", h1 + "  ..\n"},
		{"nul_byte", h1 + "  foo\x00bar\n"},
		{"trailing_space_name", h1 + "  foo \n"},
		{"too_short_hex", "abcd  foo\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSHA256SUMS([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestEvaluateLinuxProbe_AllSevenSteps(t *testing.T) {
	base := linuxProbeFacts{
		RuntimeOS:        "linux",
		HasSystemd:       true,
		BinDirWritable:   true,
		StateDirWritable: true,
		VerifyReleaseSig: protocol.SelfUpdateVerifyStrict,
	}

	if cap := evaluateLinuxProbe(base); !cap.Supported || cap.Reason != "" || cap.RuntimeMode != RuntimeModeSystemd {
		t.Fatalf("expected supported systemd, got %+v", cap)
	}

	f := base
	f.DisabledByConfig = true
	if cap := evaluateLinuxProbe(f); cap.Supported || cap.Reason != ProbeReasonDisabledByConfig {
		t.Fatalf("expected disabled_by_config, got %+v", cap)
	}

	f = base
	f.RuntimeOS = "windows"
	if cap := evaluateLinuxProbe(f); cap.Supported || cap.Reason != ProbeReasonUnsupportedOS {
		t.Fatalf("expected unsupported_os, got %+v", cap)
	}

	f = base
	f.IsContainer = true
	if cap := evaluateLinuxProbe(f); cap.Supported || cap.Reason != ProbeReasonContainerEnvironment || cap.RuntimeMode != RuntimeModeContainer {
		t.Fatalf("expected container_environment, got %+v", cap)
	}

	f = base
	f.HasSystemd = false
	if cap := evaluateLinuxProbe(f); cap.Supported || cap.Reason != ProbeReasonNoServiceManager || cap.RuntimeMode != RuntimeModeStandalone {
		t.Fatalf("expected no_service_manager, got %+v", cap)
	}

	f = base
	f.BinDirWritable = false
	if cap := evaluateLinuxProbe(f); cap.Supported || cap.Reason != ProbeReasonBinaryDirNotWritable {
		t.Fatalf("expected binary_dir_not_writable, got %+v", cap)
	}

	f = base
	f.StateDirWritable = false
	if cap := evaluateLinuxProbe(f); cap.Supported || cap.Reason != ProbeReasonStateDirNotWritable {
		t.Fatalf("expected state_dir_not_writable, got %+v", cap)
	}
}

func TestIsSystemdServiceCgroupContent(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "centos7_cgroup_v1_apis_agent_service",
			raw: "11:perf_event:/\n" +
				"10:pids:/system.slice/apis-agent.service\n" +
				"1:name=systemd:/system.slice/apis-agent.service\n",
			want: true,
		},
		{
			name: "modern_cgroup_v2_apis_agent_service",
			raw:  "0::/system.slice/apis-agent.service\n",
			want: true,
		},
		{
			name: "custom_slice_template_service",
			raw:  "1:name=systemd:/ops.slice/apis-agent@prod.service\n",
			want: true,
		},
		{
			name: "interactive_ssh_or_nohup_user_scope_rejected",
			raw:  "1:name=systemd:/user.slice/user-0.slice/session-42.scope\n",
			want: false,
		},
		{
			name: "user_slice_user_service_rejected",
			raw:  "0::/user.slice/user-1000.slice/user@1000.service/apis-agent.service\n",
			want: false,
		},
		{
			name: "sshd_service_rejected",
			raw:  "1:name=systemd:/system.slice/sshd.service\n",
			want: false,
		},
		{
			name: "crond_service_rejected",
			raw:  "1:name=systemd:/system.slice/crond.service\n",
			want: false,
		},
		{
			name: "getty_service_rejected",
			raw:  "1:name=systemd:/system.slice/getty@tty1.service\n",
			want: false,
		},
		{
			name: "docker_service_rejected",
			raw:  "0::/system.slice/docker.service\n",
			want: false,
		},
		{
			name: "non_systemd_controller_only_rejected",
			raw:  "2:cpu:/system.slice/apis-agent.service\n",
			want: false,
		},
		{
			name: "root_cgroup_rejected",
			raw:  "1:name=systemd:/\n",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSystemdServiceCgroupContent(tc.raw); got != tc.want {
				t.Fatalf("isSystemdServiceCgroupContent(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

type fakeDownloader struct {
	mu       sync.Mutex
	calls    int
	handler  func(attempt int, relPath string) (*http.Response, error)
}

func (d *fakeDownloader) DoSignedAgentGET(_ context.Context, relPath string) (*http.Response, error) {
	d.mu.Lock()
	d.calls++
	n := d.calls
	d.mu.Unlock()
	return d.handler(n, relPath)
}

func (d *fakeDownloader) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

type recordingReporter struct {
	mu       sync.Mutex
	statuses []protocol.UpgradeStatusPayload
	failFn   func(protocol.UpgradeStatusPayload) error
}

func (r *recordingReporter) SendUpgradeStatus(_ context.Context, payload protocol.UpgradeStatusPayload) error {
	r.mu.Lock()
	r.statuses = append(r.statuses, payload)
	fn := r.failFn
	r.mu.Unlock()
	if fn != nil {
		return fn(payload)
	}
	return nil
}

func (r *recordingReporter) snapshot() []protocol.UpgradeStatusPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.UpgradeStatusPayload(nil), r.statuses...)
}

type errReadCloser struct {
	data []byte
	read bool
	err  error
}

func (e *errReadCloser) Read(p []byte) (int, error) {
	if !e.read && len(e.data) > 0 {
		e.read = true
		n := copy(p, e.data)
		return n, nil
	}
	return 0, e.err
}

func (e *errReadCloser) Close() error { return nil }

func TestDownloadBinary_RetryTransientAndAbort409AssetChanged(t *testing.T) {
	pubB64, priv := genReleaseKey(t)
	_ = pubB64
	binBytes := bytes.Repeat([]byte("ELF-PAYLOAD-"), 512)
	req := buildSignedUpgradeReq(t, priv, "upg_dl1", "1.2.0", "amd64", binBytes)

	t.Run("transient_503_and_stream_cut_succeed_on_3rd_attempt", func(t *testing.T) {
		dl := &fakeDownloader{
			handler: func(attempt int, _ string) (*http.Response, error) {
				switch attempt {
				case 1:
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Body:       io.NopCloser(strings.NewReader("busy")),
					}, nil
				case 2:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       &errReadCloser{data: binBytes[:64], err: io.ErrUnexpectedEOF},
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(binBytes)),
					}, nil
				}
			},
		}
		dest := filepath.Join(t.TempDir(), "candidate.tmp")
		sha, n, cerr := DownloadBinary(
			context.Background(),
			dl,
			req,
			dest,
			5*time.Second,
			[]time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
			time.Now,
			nil,
		)
		if cerr != nil {
			t.Fatalf("DownloadBinary failed: %v", cerr)
		}
		if dl.callCount() != 3 || n != int64(len(binBytes)) || sha != req.SHA256 {
			t.Fatalf("unexpected download result: calls=%d n=%d sha=%s", dl.callCount(), n, sha)
		}
	})

	t.Run("409_asset_changed_aborts_immediately_without_retry", func(t *testing.T) {
		dl := &fakeDownloader{
			handler: func(_ int, _ string) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusConflict,
					Body:       io.NopCloser(strings.NewReader(`{"error":"changed","code":"asset_changed"}`)),
				}, nil
			},
		}
		dest := filepath.Join(t.TempDir(), "candidate.tmp")
		_, _, cerr := DownloadBinary(
			context.Background(),
			dl,
			req,
			dest,
			5*time.Second,
			[]time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
			time.Now,
			nil,
		)
		if cerr == nil || cerr.Code != ErrCodeAssetChanged || !errors.Is(cerr, ErrAssetChanged) {
			t.Fatalf("expected ErrCodeAssetChanged, got %v", cerr)
		}
		if dl.callCount() != 1 {
			t.Fatalf("409 asset_changed must NOT retry: got %d calls, want 1", dl.callCount())
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("temp file should be cleaned up after 409")
		}
	})

	t.Run("oversized_stream_aborts_immediately", func(t *testing.T) {
		dl := &fakeDownloader{
			handler: func(_ int, _ string) (*http.Response, error) {
				oversized := append(append([]byte(nil), binBytes...), 'X')
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(oversized)),
				}, nil
			},
		}
		dest := filepath.Join(t.TempDir(), "candidate.tmp")
		_, _, cerr := DownloadBinary(context.Background(), dl, req, dest, 5*time.Second, []time.Duration{time.Millisecond}, time.Now, nil)
		if cerr == nil || cerr.Code != ErrCodeSizeMismatch || dl.callCount() != 1 {
			t.Fatalf("expected immediate size_mismatch (1 call), got err=%v calls=%d", cerr, dl.callCount())
		}
	})
}

func TestUpdater_RestartProceedsEvenWhenRestartingReportFails(t *testing.T) {
	pubB64, priv := genReleaseKey(t)
	binDir := t.TempDir()
	stateDir := t.TempDir()
	binBytes := []byte("fake-elf-v1.2.0")
	req := buildSignedUpgradeReq(t, priv, "upg_restart_ok", "1.2.0", "amd64", binBytes)

	dl := &fakeDownloader{
		handler: func(_ int, _ string) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(binBytes))}, nil
		},
	}
	rep := &recordingReporter{
		failFn: func(p protocol.UpgradeStatusPayload) error {
			if p.Stage == protocol.UpgradeStageRestarting {
				return errors.New("connection lost while reporting restarting")
			}
			return nil
		},
	}

	var restartCalled atomic.Bool
	var replaced atomic.Bool
	ex := executor.New(executor.Config{})

	upd := New(Config{
		Policy: Policy{
			Enabled:                true,
			VerifyReleaseSignature: protocol.SelfUpdateVerifyStrict,
			ReleasePublicKey:       pubB64,
		},
		Probe: ProbeResult{
			Capability: protocol.SelfUpdateCapability{
				Supported:        true,
				RuntimeMode:      RuntimeModeSystemd,
				VerifyReleaseSig: protocol.SelfUpdateVerifyStrict,
			},
			BinaryPath: filepath.Join(binDir, "apis-agent"),
			BinDir:     binDir,
			StateDir:   stateDir,
		},
		CurrentVersion:       "1.1.0",
		RuntimeOS:            "linux",
		RuntimeArch:          "amd64",
		Executor:             ex,
		Downloader:           dl,
		Reporter:             rep,
		RestartReportTimeout: 100 * time.Millisecond,
		CheckDiskSpaceFn:     func(string, int64) error { return nil },
		VerifyELFFn:          func(string, string) error { return nil },
		PreflightFn:          func(context.Context, string, protocol.UpgradeReqPayload, string, bool) *CodedError { return nil },
		AtomicReplaceFn: func(p ReplaceParams) error {
			replaced.Store(true)
			return os.Remove(p.TmpPath)
		},
		OnRequestRestart: func() {
			restartCalled.Store(true)
		},
	})

	upd.HandleUpgradeReq(context.Background(), req)

	if !replaced.Load() {
		t.Fatal("expected AtomicReplaceFn to be called")
	}
	if !restartCalled.Load() {
		t.Fatal("OnRequestRestart MUST be called even when UPGRADE_STATUS(restarting) fails")
	}
}

func TestBootWatchdog_AntiLoopGuardRollbackAndDeferredNoticeDelete(t *testing.T) {
	t.Run("anti_loop_guard_handles_dev_to_dev_via_from_binary_sha256", func(t *testing.T) {
		dir := t.TempDir()
		binPath := filepath.Join(dir, "apis-agent")
		oldBytes := []byte("old-dev-build-bytes")
		newBytes := []byte("new-dev-build-bytes")
		if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
			t.Fatal(err)
		}

		statePath := filepath.Join(dir, StateFileName)
		st := UpgradeState{
			UpgradeID:        "upg_dev",
			FromVersion:      "dev",
			FromBinarySHA256: sha256HexBytes(oldBytes),
			TargetVersion:    "dev",
			TargetSHA256:     sha256HexBytes(newBytes),
			BinPath:          binPath,
			BakPath:          binPath + BackupSuffix,
			DeadlineUnixMs:   time.Now().Add(2 * time.Minute).UnixMilli(),
			MaxBootAttempts:  2,
		}
		if err := writeJSONAtomic(statePath, st, 0o600); err != nil {
			t.Fatal(err)
		}

		// Running old binary with version="dev" MUST hit anti-loop guard and delete state file.
		w, err := InitBootWatchdog(WatchdogConfig{
			StateDir:          dir,
			CurrentVersion:    "dev",
			CurrentBinaryPath: binPath,
		})
		if err != nil {
			t.Fatalf("InitBootWatchdog: %v", err)
		}
		if w.Active() {
			t.Fatal("anti-loop guard should clear watchdog when running old dev binary")
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatal("state file must be removed by anti-loop guard")
		}

		// Now write new dev binary & state again: watchdog MUST stay armed!
		if err := os.WriteFile(binPath, newBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONAtomic(statePath, st, 0o600); err != nil {
			t.Fatal(err)
		}
		w2, err := InitBootWatchdog(WatchdogConfig{
			StateDir:          dir,
			CurrentVersion:    "dev",
			CurrentBinaryPath: binPath,
		})
		if err != nil {
			t.Fatalf("InitBootWatchdog(new dev): %v", err)
		}
		if !w2.Active() {
			t.Fatal("watchdog MUST stay armed on distinct new dev binary")
		}
		w2.ConfirmAuthSuccess()
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatal("ConfirmAuthSuccess must remove upgrade-state.json")
		}
	})

	t.Run("rollback_and_notice_persists_until_OnAuthSuccess", func(t *testing.T) {
		binDir := t.TempDir()
		stateDir := t.TempDir()
		binPath := filepath.Join(binDir, "apis-agent")
		bakPath := binPath + BackupSuffix
		oldBytes := []byte("old-binary-v1.1.0")
		newBytes := []byte("broken-binary-v1.2.0")
		if err := os.WriteFile(binPath, newBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bakPath, oldBytes, 0o755); err != nil {
			t.Fatal(err)
		}

		statePath := filepath.Join(stateDir, StateFileName)
		st := UpgradeState{
			UpgradeID:        "upg_rb1",
			FromVersion:      "1.1.0",
			FromBinarySHA256: sha256HexBytes(oldBytes),
			TargetVersion:    "1.2.0",
			TargetSHA256:     sha256HexBytes(newBytes),
			BinPath:          binPath,
			BakPath:          bakPath,
			DeadlineUnixMs:   time.Now().Add(2 * time.Minute).UnixMilli(),
			MaxBootAttempts:  2,
			BootAttempts:     2, // Next boot becomes 3 > 2 -> immediate rollback!
		}
		if err := writeJSONAtomic(statePath, st, 0o600); err != nil {
			t.Fatal(err)
		}

		var exitCode atomic.Int32
		_, err := InitBootWatchdog(WatchdogConfig{
			StateDir:          stateDir,
			CurrentVersion:    "1.2.0",
			CurrentBinaryPath: binPath,
			ExitFunc:          func(code int) { exitCode.Store(int32(code)) },
			VerifyBackupVersion: func(_ context.Context, _ string, expected string) error {
				if expected != "1.1.0" {
					return fmt.Errorf("unexpected expected version %q", expected)
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected rollback error on boot attempt 3 > max 2")
		}
		if exitCode.Load() != 1 {
			t.Fatalf("rollback exit code = %d, want 1", exitCode.Load())
		}

		// Binary must be restored to oldBytes and upgrade-state.json removed.
		restored, rerr := os.ReadFile(binPath)
		if rerr != nil || !bytes.Equal(restored, oldBytes) {
			t.Fatalf("binary not restored to oldBytes: err=%v content=%q", rerr, string(restored))
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatal("upgrade-state.json should be removed after rollback")
		}

		// Restored old binary boots up -> reads rollback notice WITHOUT deleting it!
		noticePath := filepath.Join(stateDir, RollbackNoticeFileName)
		oldW, err := InitBootWatchdog(WatchdogConfig{
			StateDir:          stateDir,
			CurrentVersion:    "1.1.0",
			CurrentBinaryPath: binPath,
		})
		if err != nil {
			t.Fatalf("old binary InitBootWatchdog: %v", err)
		}
		upgID, reason := oldW.PendingRollbackNotice()
		if upgID != "upg_rb1" || !strings.Contains(reason, "max_boot_attempts") {
			t.Fatalf("unexpected pending rollback notice: id=%q reason=%q", upgID, reason)
		}
		// Notice file MUST still exist on disk before ConfirmAuthSuccess!
		if _, err := os.Stat(noticePath); err != nil {
			t.Fatalf("rollback notice file must remain on disk before AUTH_ACK: %v", err)
		}

		// After AUTH_ACK -> ConfirmAuthSuccess removes notice file and clears memory.
		oldW.ConfirmAuthSuccess()
		if _, err := os.Stat(noticePath); !os.IsNotExist(err) {
			t.Fatal("rollback notice file must be deleted after ConfirmAuthSuccess")
		}
		if id2, _ := oldW.PendingRollbackNotice(); id2 != "" {
			t.Fatalf("in-memory rollback notice should be cleared, got %q", id2)
		}
	})

	t.Run("revocation_disarms_watchdog_without_rollback", func(t *testing.T) {
		dir := t.TempDir()
		binPath := filepath.Join(dir, "apis-agent")
		_ = os.WriteFile(binPath, []byte("new-bin"), 0o755)
		_ = os.WriteFile(binPath+BackupSuffix, []byte("old-bin"), 0o755)
		statePath := filepath.Join(dir, StateFileName)
		_ = writeJSONAtomic(statePath, UpgradeState{
			UpgradeID:        "upg_rev",
			FromVersion:      "1.1.0",
			FromBinarySHA256: sha256HexBytes([]byte("old-bin")),
			TargetVersion:    "1.2.0",
			TargetSHA256:     sha256HexBytes([]byte("new-bin")),
			BinPath:          binPath,
			BakPath:          binPath + BackupSuffix,
			DeadlineUnixMs:   time.Now().Add(time.Minute).UnixMilli(),
			MaxBootAttempts:  2,
		}, 0o600)

		var exited atomic.Bool
		w, err := InitBootWatchdog(WatchdogConfig{
			StateDir:          dir,
			CurrentVersion:    "1.2.0",
			CurrentBinaryPath: binPath,
			BootWatchWindow:   60 * time.Millisecond,
			ExitFunc:          func(int) { exited.Store(true) },
		})
		if err != nil || !w.Active() {
			t.Fatalf("expected active watchdog: err=%v active=%v", err, w.Active())
		}
		w.Start(context.Background())
		w.StopForRevocation()
		time.Sleep(100 * time.Millisecond)
		if exited.Load() {
			t.Fatal("revocation must disarm watchdog without rolling back")
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatal("state file should be cleaned on StopForRevocation")
		}
	})
}
