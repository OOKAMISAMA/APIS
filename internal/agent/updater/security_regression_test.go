package updater

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/agent/client"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// TestSecurityRegression_F09_UpgradeArbitraryURLAndRedirectBlocked verifies that
// arbitrary external URLs, path traversal, query smuggling, and HTTP 302/307
// redirects during upgrade download are strictly blocked with 0 requests sent
// to any attacker/redirect target.
func TestSecurityRegression_F09_UpgradeArbitraryURLAndRedirectBlocked(t *testing.T) {
	pubB64, priv := genReleaseKey(t)
	binBytes := []byte("signed-payload")

	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(binBytes)
	}))
	defer evilSrv.Close()

	// 1. Arbitrary external URL, path traversal, and query string injected into download_path.
	badPaths := []string{
		evilSrv.URL + "/bin",
		"/api/v1/agent/upgrades/../../etc/passwd",
		"/api/v1/agent/upgrades/upg_bad/binary?token=leak",
		"/downloads/apis-agent-linux-amd64",
	}
	for _, bp := range badPaths {
		req := buildSignedUpgradeReq(t, priv, "upg_bad", "1.2.0", "amd64", binBytes)
		req.DownloadPath = bp
		dl := &fakeDownloader{handler: func(_ int, _ string) (*http.Response, error) {
			t.Fatalf("downloader MUST NOT be invoked for disallowed download_path %q", bp)
			return nil, nil
		}}
		rep := &recordingReporter{}
		upd := New(Config{
			Policy: Policy{Enabled: true, VerifyReleaseSignature: protocol.SelfUpdateVerifyStrict, ReleasePublicKey: pubB64},
			Probe: ProbeResult{
				Capability: protocol.SelfUpdateCapability{Supported: true},
				BinaryPath: filepath.Join(t.TempDir(), "apis-agent"),
				BinDir:     t.TempDir(),
				StateDir:   t.TempDir(),
			},
			CurrentVersion:   "1.1.0",
			RuntimeOS:        "linux",
			RuntimeArch:      "amd64",
			Downloader:       dl,
			Reporter:         rep,
			CheckDiskSpaceFn: func(string, int64) error { return nil },
		})
		upd.HandleUpgradeReq(context.Background(), req)
		if dl.callCount() != 0 {
			t.Fatalf("expected 0 downloads for %q, got %d", bp, dl.callCount())
		}
		snaps := rep.snapshot()
		if len(snaps) == 0 || snaps[len(snaps)-1].Stage != protocol.UpgradeStageFailed {
			t.Fatalf("expected failed status for %q, got %+v", bp, snaps)
		}
	}

	// 2. HTTP 302 redirect returned by server MUST be blocked with 0 retries and 0 evilHits.
	req := buildSignedUpgradeReq(t, priv, "upg_redir", "1.2.0", "amd64", binBytes)
	dlRedir := &fakeDownloader{handler: func(_ int, _ string) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{evilSrv.URL + "/steal"}},
			Body:       http.NoBody,
		}, nil
	}}
	_, _, cerr := DownloadBinary(context.Background(), dlRedir, req, filepath.Join(t.TempDir(), "cand.tmp"), 5*time.Second, []time.Duration{time.Millisecond}, time.Now, nil)
	if cerr == nil || cerr.Code != ErrCodeRedirectBlocked {
		t.Fatalf("expected redirect_blocked error, got %v", cerr)
	}
	if dlRedir.callCount() != 1 {
		t.Fatalf("302 redirect must abort immediately without retry, got %d calls", dlRedir.callCount())
	}
	if evilHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0", evilHits.Load())
	}

	// 3. Also verify ErrRedirectBlocked returned directly by client.DoSignedAgentGET aborts immediately.
	dlErr := &fakeDownloader{handler: func(_ int, _ string) (*http.Response, error) {
		return nil, client.ErrRedirectBlocked
	}}
	_, _, cerr2 := DownloadBinary(context.Background(), dlErr, req, filepath.Join(t.TempDir(), "cand2.tmp"), 5*time.Second, []time.Duration{time.Millisecond}, time.Now, nil)
	if cerr2 == nil || cerr2.Code != ErrCodeRedirectBlocked || dlErr.callCount() != 1 {
		t.Fatalf("expected immediate redirect_blocked, got err=%v calls=%d", cerr2, dlErr.callCount())
	}
}

// TestSecurityRegression_F10_UpgradeOfflineManifestBindingAndAntiDowngrade
// simulates a compromised central server holding a valid Server Ed25519 key:
//  1. Pushing an unsigned/forged binary in strict mode -> blocked before 0 bytes downloaded;
//  2. Lying about target_version on a legitimately signed old bundle -> blocked before 0 bytes downloaded;
//  3. Downgrading 1.2.0 -> 1.1.0 without dual consent -> blocked before 0 bytes downloaded.
func TestSecurityRegression_F10_UpgradeOfflineManifestBindingAndAntiDowngrade(t *testing.T) {
	pubB64, officialPriv := genReleaseKey(t)
	_, roguePriv := genReleaseKey(t)

	binBytes := []byte("official-v1.1.0-binary")
	policy := Policy{
		Enabled:                true,
		VerifyReleaseSignature: protocol.SelfUpdateVerifyStrict,
		ReleasePublicKey:       pubB64,
		AllowDowngrade:         false,
	}

	// Case 1: Compromised server signs UPGRADE_REQ but lacks offline release signature (or signs with rogue key).
	t.Run("missing_and_forged_offline_signature_rejected_before_download", func(t *testing.T) {
		unsignedReq := buildSignedUpgradeReq(t, nil, "upg_unsig", "1.2.0", "amd64", binBytes)
		if cerr := VerifyPreDownload(unsignedReq, policy, "1.1.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeMissingReleaseSig {
			t.Fatalf("expected missing_release_signature, got %v", cerr)
		}

		rogueReq := buildSignedUpgradeReq(t, roguePriv, "upg_rogue", "1.2.0", "amd64", binBytes)
		if cerr := VerifyPreDownload(rogueReq, policy, "1.1.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeInvalidReleaseSig {
			t.Fatalf("expected invalid_release_signature, got %v", cerr)
		}
	})

	// Case 2: Old official signed bundle (v1.0.5) lied about as target_version="1.9.9".
	t.Run("version_lie_on_signed_old_bundle_rejected_before_download", func(t *testing.T) {
		oldOfficialReq := buildSignedUpgradeReq(t, officialPriv, "upg_lie", "1.0.5", "amd64", binBytes)
		oldOfficialReq.TargetVersion = "1.9.9" // compromised server lies about version!
		if cerr := VerifyPreDownload(oldOfficialReq, policy, "1.1.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeManifestMismatch {
			t.Fatalf("expected manifest_mismatch on version lie, got %v", cerr)
		}
	})

	// Case 3: Tampered manifest text breaks SHA256SUMS binding.
	t.Run("tampered_manifest_rejected", func(t *testing.T) {
		req := buildSignedUpgradeReq(t, officialPriv, "upg_tm", "1.2.0", "amd64", binBytes)
		req.ReleaseManifestText = strings.Replace(req.ReleaseManifestText, "1.2.0", "1.2.1", 1)
		req.TargetVersion = "1.2.1"
		if cerr := VerifyPreDownload(req, policy, "1.1.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeManifestMismatch {
			t.Fatalf("expected manifest_mismatch on tampered manifest, got %v", cerr)
		}
	})

	// Case 4: Anti-downgrade requires BOTH local policy.AllowDowngrade AND req.AllowDowngrade.
	t.Run("anti_downgrade_dual_consent", func(t *testing.T) {
		downReq := buildSignedUpgradeReq(t, officialPriv, "upg_down", "1.1.0", "amd64", binBytes)
		// Neither enabled -> forbidden.
		if cerr := VerifyPreDownload(downReq, policy, "1.2.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeDowngradeForbidden {
			t.Fatalf("expected downgrade_forbidden (neither), got %v", cerr)
		}
		// Only server sets AllowDowngrade -> still forbidden!
		downReq.AllowDowngrade = true
		if cerr := VerifyPreDownload(downReq, policy, "1.2.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeDowngradeForbidden {
			t.Fatalf("expected downgrade_forbidden (server only), got %v", cerr)
		}
		// Only local sets AllowDowngrade -> still forbidden!
		localAllowPolicy := policy
		localAllowPolicy.AllowDowngrade = true
		downReq.AllowDowngrade = false
		if cerr := VerifyPreDownload(downReq, localAllowPolicy, "1.2.0", "linux", "amd64"); cerr == nil || cerr.Code != ErrCodeDowngradeForbidden {
			t.Fatalf("expected downgrade_forbidden (local only), got %v", cerr)
		}
		// Both explicitly allow -> permitted.
		downReq.AllowDowngrade = true
		if cerr := VerifyPreDownload(downReq, localAllowPolicy, "1.2.0", "linux", "amd64"); cerr != nil {
			t.Fatalf("expected dual-consent downgrade permitted, got %v", cerr)
		}
	})
}

// TestSecurityRegression_F11_UpgradeDisabledAndEnvLockdown verifies that
// --disable-self-update, upgrade.enabled=false, and APIS_DISABLE_SELF_UPDATE=true
// cannot be bypassed remotely, and APIS_DISABLE_SELF_UPDATE=false can never
// re-enable a locally disabled agent.
func TestSecurityRegression_F11_UpgradeDisabledAndEnvLockdown(t *testing.T) {
	pubB64, priv := genReleaseKey(t)
	binBytes := []byte("v1.2.0")
	req := buildSignedUpgradeReq(t, priv, "upg_lock", "1.2.0", "amd64", binBytes)

	// One-way env lockdown: APIS_DISABLE_SELF_UPDATE=false cannot override Enabled=false or DisabledByCLI=true.
	envFalse := func(k string) string {
		if k == EnvDisableSelfUpdate {
			return "false"
		}
		return ""
	}
	envTrue := func(k string) string {
		if k == EnvDisableSelfUpdate {
			return "true"
		}
		return ""
	}

	if !(Policy{Enabled: false}).IsLocallyDisabled(envFalse) {
		t.Fatal("APIS_DISABLE_SELF_UPDATE=false must NEVER re-enable upgrade.enabled=false")
	}
	if !(Policy{Enabled: true, DisabledByCLI: true}).IsLocallyDisabled(envFalse) {
		t.Fatal("APIS_DISABLE_SELF_UPDATE=false must NEVER re-enable --disable-self-update")
	}
	if !(Policy{Enabled: true}).IsLocallyDisabled(envTrue) {
		t.Fatal("APIS_DISABLE_SELF_UPDATE=true must force disable self-update")
	}

	// End-to-end Updater rejection under APIS_DISABLE_SELF_UPDATE=true: 0 downloads!
	t.Setenv(EnvDisableSelfUpdate, "true")
	dl := &fakeDownloader{handler: func(_ int, _ string) (*http.Response, error) {
		t.Fatal("downloader must not be called when APIS_DISABLE_SELF_UPDATE=true")
		return nil, nil
	}}
	rep := &recordingReporter{}
	upd := New(Config{
		Policy: Policy{Enabled: true, VerifyReleaseSignature: protocol.SelfUpdateVerifyStrict, ReleasePublicKey: pubB64},
		Probe: ProbeResult{
			Capability: protocol.SelfUpdateCapability{Supported: true},
			BinDir:     t.TempDir(),
			StateDir:   t.TempDir(),
		},
		CurrentVersion: "1.1.0",
		RuntimeOS:      "linux",
		RuntimeArch:    "amd64",
		Downloader:     dl,
		Reporter:       rep,
	})
	upd.HandleUpgradeReq(context.Background(), req)
	if dl.callCount() != 0 {
		t.Fatalf("expected 0 download calls, got %d", dl.callCount())
	}
	snaps := rep.snapshot()
	if len(snaps) != 1 || snaps[0].Stage != protocol.UpgradeStageFailed || snaps[0].ErrorCode != ProbeReasonDisabledByConfig {
		t.Fatalf("unexpected status report when disabled by env: %+v", snaps)
	}
}
