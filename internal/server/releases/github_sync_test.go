package releases

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type staticResolver struct {
	addrs []netip.Addr
}

func (r staticResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return r.addrs, nil
}

type fakeSignedRelease struct {
	tag          string
	version      string
	amd64        []byte
	arm64        []byte
	installSH    []byte
	manifestRaw  []byte
	sumsRaw      []byte
	sigRaw       []byte
	pubKeyB64    string
	privKey      ed25519.PrivateKey
}

func buildFakeSignedRelease(t *testing.T, tag string, priv ed25519.PrivateKey, pub ed25519.PublicKey, includeInstallScript bool) fakeSignedRelease {
	t.Helper()
	if priv == nil || pub == nil {
		var err error
		pub, priv, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
	}
	ver := strings.TrimPrefix(tag, "v")
	amd64 := []byte("ELF-amd64-binary-payload-" + ver)
	arm64 := []byte("ELF-arm64-binary-payload-" + ver)
	var installSH []byte
	if includeInstallScript {
		installSH = []byte("#!/bin/sh\necho APIS " + ver + "\n")
	}

	manifest := AgentManifest{
		SchemaVersion: 1,
		Version:       ver,
		GitCommit:     "deadbee",
		BuildTime:     "2026-12-16T08:00:00Z",
		Assets: []ManifestAsset{
			{OS: "linux", Arch: "amd64", Filename: "apis-agent-linux-amd64", SizeBytes: int64(len(amd64)), SHA256: sha256HexBytes(amd64)},
			{OS: "linux", Arch: "arm64", Filename: "apis-agent-linux-arm64", SizeBytes: int64(len(arm64)), SHA256: sha256HexBytes(arm64)},
		},
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	var sumsBuf strings.Builder
	fmt.Fprintf(&sumsBuf, "%s  apis-agent-linux-amd64\n", sha256HexBytes(amd64))
	fmt.Fprintf(&sumsBuf, "%s  apis-agent-linux-arm64\n", sha256HexBytes(arm64))
	fmt.Fprintf(&sumsBuf, "%s  %s\n", sha256HexBytes(manifestRaw), ManifestFilename)
	if includeInstallScript {
		fmt.Fprintf(&sumsBuf, "%s  %s\n", sha256HexBytes(installSH), InstallScriptFilename)
	}
	sumsRaw := []byte(sumsBuf.String())
	sig := ed25519.Sign(priv, sumsRaw)
	sigRaw := []byte(base64.StdEncoding.EncodeToString(sig) + "\n")

	return fakeSignedRelease{
		tag:         tag,
		version:     ver,
		amd64:       amd64,
		arm64:       arm64,
		installSH:   installSH,
		manifestRaw: manifestRaw,
		sumsRaw:     sumsRaw,
		sigRaw:      sigRaw,
		pubKeyB64:   base64.StdEncoding.EncodeToString(pub),
		privKey:     priv,
	}
}

func writeFakeReleaseToDir(t *testing.T, dir string, rel fakeSignedRelease) {
	t.Helper()
	files := map[string][]byte{
		"apis-agent-linux-amd64": rel.amd64,
		"apis-agent-linux-arm64": rel.arm64,
		ManifestFilename:         rel.manifestRaw,
		SumsFilename:             rel.sumsRaw,
		SumsSigFilename:          rel.sigRaw,
	}
	if len(rel.installSH) > 0 {
		files[InstallScriptFilename] = rel.installSH
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func makeHTTPResponse(status int, header http.Header, body []byte) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func buildReleaseJSON(repo string, rel fakeSignedRelease) []byte {
	assets := []githubReleaseAssetDTO{
		{
			Name:               SumsFilename,
			Size:               int64(len(rel.sumsRaw)),
			URL:                fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/1", repo),
			BrowserDownloadURL: fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, rel.tag, SumsFilename),
		},
		{
			Name:               SumsSigFilename,
			Size:               int64(len(rel.sigRaw)),
			URL:                fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/2", repo),
			BrowserDownloadURL: fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, rel.tag, SumsSigFilename),
		},
		{
			Name:               ManifestFilename,
			Size:               int64(len(rel.manifestRaw)),
			URL:                fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/3", repo),
			BrowserDownloadURL: fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, rel.tag, ManifestFilename),
		},
		{
			Name:               "apis-agent-linux-amd64",
			Size:               int64(len(rel.amd64)),
			URL:                fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/4", repo),
			BrowserDownloadURL: fmt.Sprintf("https://github.com/%s/releases/download/%s/apis-agent-linux-amd64", repo, rel.tag),
		},
		{
			Name:               "apis-agent-linux-arm64",
			Size:               int64(len(rel.arm64)),
			URL:                fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/5", repo),
			BrowserDownloadURL: fmt.Sprintf("https://github.com/%s/releases/download/%s/apis-agent-linux-arm64", repo, rel.tag),
		},
	}
	if len(rel.installSH) > 0 {
		assets = append(assets, githubReleaseAssetDTO{
			Name:               InstallScriptFilename,
			Size:               int64(len(rel.installSH)),
			URL:                fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/6", repo),
			BrowserDownloadURL: fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, rel.tag, InstallScriptFilename),
		})
	}
	raw, _ := json.Marshal(githubReleaseDTO{
		TagName: rel.tag,
		Assets:  assets,
	})
	return raw
}

func TestValidateGitHubRepoAndReleaseTag(t *testing.T) {
	if got, err := ValidateGitHubRepo(""); err != nil || got != DefaultGitHubRepo {
		t.Fatalf("empty repo: got (%q, %v), want (%q, nil)", got, err, DefaultGitHubRepo)
	}
	if got, err := ValidateGitHubRepo("OOKAMISAMA/APIS"); err != nil || got != "OOKAMISAMA/APIS" {
		t.Fatalf("valid repo failed: (%q, %v)", got, err)
	}
	for _, bad := range []string{
		"../evil",
		"owner/..",
		"owner/repo/extra",
		"owner/repo?x=1",
		" owner/repo",
		"owner/repo ",
		"owner/a..b",
		"onlyowner",
	} {
		if _, err := ValidateGitHubRepo(bad); err == nil {
			t.Fatalf("expected invalid repo %q to be rejected", bad)
		}
	}

	for _, good := range []string{"v1.4.0", "v1.4.0-rc.1", "1.4.0", "release_2026.12"} {
		if err := ValidateReleaseTag(good); err != nil {
			t.Fatalf("expected tag %q to pass, got %v", good, err)
		}
	}
	for _, bad := range []string{
		"",
		" ",
		"v1.4.0 ",
		"v1.4.0 beta",
		"../v1.4.0",
		"v1.4.0/../../etc",
		"v1.4.0?token=1",
		"v1.4.0#frag",
		"v1.4..0",
		".v1.4.0",
		"v1.4.0\nfoo",
	} {
		if err := ValidateReleaseTag(bad); err == nil {
			t.Fatalf("expected invalid tag %q to be rejected", bad)
		}
	}
}

func TestGitHubSync_SuccessAndCrossHostAuthStripping(t *testing.T) {
	rel := buildFakeSignedRelease(t, "v1.4.0", nil, nil, true)
	downloadsDir := filepath.Join(t.TempDir(), "downloads") // intentionally non-existent to test MkdirAll

	const secretToken = "ghp_super_secret_token_for_unit_test_12345"
	var (
		mu              sync.Mutex
		apiAuthSeen     int
		cdnAuthSeen     int
		cdnRequestsSeen int
		requestedPaths  []string
	)

	assetBodies := map[string][]byte{
		"/dl/sums":     rel.sumsRaw,
		"/dl/sig":      rel.sigRaw,
		"/dl/manifest": rel.manifestRaw,
		"/dl/amd64":    rel.amd64,
		"/dl/arm64":    rel.arm64,
		"/dl/install":  rel.installSH,
	}
	assetRedirects := map[string]string{
		"/repos/OOKAMISAMA/APIS/releases/assets/1": "https://objects.githubusercontent.com/dl/sums",
		"/repos/OOKAMISAMA/APIS/releases/assets/2": "https://release-assets.githubusercontent.com/dl/sig",
		"/repos/OOKAMISAMA/APIS/releases/assets/3": "https://objects.githubusercontent.com/dl/manifest",
		"/repos/OOKAMISAMA/APIS/releases/assets/4": "https://objects.githubusercontent.com/dl/amd64",
		"/repos/OOKAMISAMA/APIS/releases/assets/5": "https://release-assets.githubusercontent.com/dl/arm64",
		"/repos/OOKAMISAMA/APIS/releases/assets/6": "https://objects.githubusercontent.com/dl/install",
	}

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requestedPaths = append(requestedPaths, req.URL.Hostname()+req.URL.Path)
		mu.Unlock()

		switch req.URL.Hostname() {
		case "api.github.com":
			if req.Header.Get("Authorization") == "Bearer "+secretToken {
				mu.Lock()
				apiAuthSeen++
				mu.Unlock()
			}
			if req.URL.Path == "/repos/OOKAMISAMA/APIS/releases/tags/v1.4.0" {
				return makeHTTPResponse(http.StatusOK, nil, buildReleaseJSON(DefaultGitHubRepo, rel)), nil
			}
			if target, ok := assetRedirects[req.URL.Path]; ok {
				h := make(http.Header)
				h.Set("Location", target)
				return makeHTTPResponse(http.StatusFound, h, nil), nil
			}
			return makeHTTPResponse(http.StatusNotFound, nil, []byte(`{"message":"Not Found"}`)), nil

		case "objects.githubusercontent.com", "release-assets.githubusercontent.com":
			mu.Lock()
			cdnRequestsSeen++
			if req.Header.Get("Authorization") != "" {
				cdnAuthSeen++
			}
			mu.Unlock()
			if body, ok := assetBodies[req.URL.Path]; ok {
				return makeHTTPResponse(http.StatusOK, nil, body), nil
			}
			return makeHTTPResponse(http.StatusNotFound, nil, nil), nil

		default:
			t.Errorf("unexpected outbound host: %s", req.URL.Hostname())
			return makeHTTPResponse(http.StatusBadGateway, nil, nil), nil
		}
	})

	cat := NewCatalog(Config{
		PrimaryDir:        downloadsDir,
		ReleasePublicKey:  rel.pubKeyB64,
		OnlineSyncEnabled: true,
		GitHubRepo:        DefaultGitHubRepo,
	})
	syncer, err := NewGitHubSyncer(GitHubSyncConfig{
		Enabled:          true,
		Catalog:          cat,
		TargetDir:        downloadsDir,
		GitHubRepo:       DefaultGitHubRepo,
		GitHubToken:      secretToken,
		ReleasePublicKey: rel.pubKeyB64,
		ServerVersionFn:  func() string { return "1.4.0" },
		testTransport:    transport,
	})
	if err != nil {
		t.Fatalf("NewGitHubSyncer: %v", err)
	}

	res, err := syncer.Sync(context.Background(), "")
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if res.SyncedTag != "v1.4.0" || res.GitHubRepo != DefaultGitHubRepo {
		t.Fatalf("unexpected sync metadata: %+v", res)
	}
	if !res.AgentReleases.Ready || !res.AgentReleases.Signed || res.AgentReleases.TargetVersion != "1.4.0" || len(res.AgentReleases.Assets) != 2 {
		t.Fatalf("unexpected rescanned snapshot: %+v", res.AgentReleases)
	}

	if apiAuthSeen == 0 {
		t.Fatal("expected Authorization header on api.github.com requests")
	}
	if cdnRequestsSeen != 6 {
		t.Fatalf("expected 6 redirected CDN requests, got %d", cdnRequestsSeen)
	}
	if cdnAuthSeen != 0 {
		t.Fatalf("SECURITY FAILURE: Authorization header leaked to cross-host CDN %d times", cdnAuthSeen)
	}

	// Verify install-agent.sh synced and no temporary .sync-tmp-* directory left behind.
	entries, err := os.ReadDir(downloadsDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	foundInstall := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".sync-tmp-") {
			t.Fatalf("leftover temporary sync directory: %s", e.Name())
		}
		if e.Name() == InstallScriptFilename {
			foundInstall = true
		}
	}
	if !foundInstall {
		t.Fatal("expected optional install-agent.sh to be synced")
	}
}

func TestGitHubSync_DevServerFallsBackToLatest(t *testing.T) {
	rel := buildFakeSignedRelease(t, "v1.5.2", nil, nil, false)
	downloadsDir := t.TempDir()

	var latestCalled bool
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/OOKAMISAMA/APIS/releases/latest":
			latestCalled = true
			return makeHTTPResponse(http.StatusOK, nil, buildReleaseJSON(DefaultGitHubRepo, rel)), nil
		case "/repos/OOKAMISAMA/APIS/releases/assets/1":
			return makeHTTPResponse(http.StatusOK, nil, rel.sumsRaw), nil
		case "/repos/OOKAMISAMA/APIS/releases/assets/2":
			return makeHTTPResponse(http.StatusOK, nil, rel.sigRaw), nil
		case "/repos/OOKAMISAMA/APIS/releases/assets/3":
			return makeHTTPResponse(http.StatusOK, nil, rel.manifestRaw), nil
		case "/repos/OOKAMISAMA/APIS/releases/assets/4":
			return makeHTTPResponse(http.StatusOK, nil, rel.amd64), nil
		case "/repos/OOKAMISAMA/APIS/releases/assets/5":
			return makeHTTPResponse(http.StatusOK, nil, rel.arm64), nil
		default:
			return makeHTTPResponse(http.StatusNotFound, nil, nil), nil
		}
	})

	cat := NewCatalog(Config{
		PrimaryDir:        downloadsDir,
		ReleasePublicKey:  rel.pubKeyB64,
		OnlineSyncEnabled: true,
	})
	syncer, err := NewGitHubSyncer(GitHubSyncConfig{
		Enabled:          true,
		Catalog:          cat,
		TargetDir:        downloadsDir,
		ReleasePublicKey: rel.pubKeyB64,
		ServerVersionFn:  func() string { return "dev" },
		testTransport:    transport,
	})
	if err != nil {
		t.Fatalf("NewGitHubSyncer: %v", err)
	}

	res, err := syncer.Sync(context.Background(), "")
	if err != nil {
		t.Fatalf("Sync latest failed: %v", err)
	}
	if !latestCalled {
		t.Fatal("expected dev server to query /releases/latest")
	}
	if res.SyncedTag != "v1.5.2" || res.AgentReleases.TargetVersion != "1.5.2" {
		t.Fatalf("unexpected sync result: %+v", res)
	}
}

// TestSecurityRegression_F14_GitHubReleaseSyncHardening verifies all Phase 4 security invariants:
// 1. Strict 4-domain allowlist blocks non-allowlist hosts, non-HTTPS, IP literals, and 3xx pivots;
// 2. Real netguard SafeRoundTripper (PolicyStrict + RequireHTTPS) blocks loopback/private/IMDS IPs;
// 3. Cross-host redirect strips Authorization and never leaks APIS_GITHUB_TOKEN in errors;
// 4. Tampered SHA256SUMS.sig or binary hash fails closed and leaves existing directory assets intact;
// 5. Concurrent sync returns 409 release_sync_in_progress;
// 6. APIS_DISABLE_ONLINE_RELEASE_SYNC=true hard-locks sync with 403 and zero outbound calls.
func TestSecurityRegression_F14_GitHubReleaseSyncHardening(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	oldRel := buildFakeSignedRelease(t, "v1.2.0", priv, pub, false)
	newRel := buildFakeSignedRelease(t, "v1.4.0", priv, pub, false)

	t.Run("domain allowlist blocks evil redirect target and non-HTTPS downgrade", func(t *testing.T) {
		for _, badLocation := range []string{
			"https://evil.attacker.test/apis-agent-linux-amd64",
			"https://api.github.com.evil.test/payload",
			"http://objects.githubusercontent.com/downgraded",
			"https://169.254.169.254/latest/meta-data/",
			"https://127.0.0.1/secret",
			"https://objects.githubusercontent.com:8443/weird-port",
		} {
			var evilTouched atomic.Int32
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() == "api.github.com" {
					h := make(http.Header)
					h.Set("Location", badLocation)
					return makeHTTPResponse(http.StatusFound, h, nil), nil
				}
				evilTouched.Add(1)
				return makeHTTPResponse(http.StatusOK, nil, []byte("pwned")), nil
			})

			syncer, err := NewGitHubSyncer(GitHubSyncConfig{
				Enabled:          true,
				TargetDir:        t.TempDir(),
				ReleasePublicKey: newRel.pubKeyB64,
				testTransport:    transport,
			})
			if err != nil {
				t.Fatalf("NewGitHubSyncer: %v", err)
			}
			_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
			if syncErr == nil {
				t.Fatalf("expected redirect to %q to fail", badLocation)
			}
			if evilTouched.Load() != 0 {
				t.Fatalf("SECURITY FAILURE: disallowed target %q was contacted", badLocation)
			}
			se, ok := AsSyncError(syncErr)
			if !ok || (se.Code != "release_host_not_allowed" && se.Code != "release_https_required") {
				t.Fatalf("unexpected error for %q: %v", badLocation, syncErr)
			}
		}
	})

	t.Run("redirect chain exceeding 5 hops rejected", func(t *testing.T) {
		var hops atomic.Int32
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := hops.Add(1)
			h := make(http.Header)
			h.Set("Location", fmt.Sprintf("https://objects.githubusercontent.com/hop/%d", n))
			return makeHTTPResponse(http.StatusFound, h, nil), nil
		})
		syncer, err := NewGitHubSyncer(GitHubSyncConfig{
			Enabled:          true,
			TargetDir:        t.TempDir(),
			ReleasePublicKey: newRel.pubKeyB64,
			testTransport:    transport,
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}
		_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
		se, ok := AsSyncError(syncErr)
		if !ok || se.Code != "release_too_many_redirects" {
			t.Fatalf("expected release_too_many_redirects, got %v", syncErr)
		}
	})

	t.Run("real netguard SafeRoundTripper blocks private, loopback, and IMDS IPs", func(t *testing.T) {
		blockedIPs := []string{
			"127.0.0.1",
			"10.0.0.1",
			"192.168.1.10",
			"169.254.169.254",
			"::ffff:169.254.169.254",
			"fd00:ec2::254",
			"::1",
		}
		for _, ipStr := range blockedIPs {
			addr := netip.MustParseAddr(ipStr)
			syncer, err := NewGitHubSyncer(GitHubSyncConfig{
				Enabled:          true,
				TargetDir:        t.TempDir(),
				ReleasePublicKey: newRel.pubKeyB64,
				Resolver:         staticResolver{addrs: []netip.Addr{addr}},
				ProxyFunc:        func(*http.Request) (*url.URL, error) { return nil, nil },
			})
			if err != nil {
				t.Fatalf("NewGitHubSyncer(%s): %v", ipStr, err)
			}
			defer syncer.Close()

			_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
			se, ok := AsSyncError(syncErr)
			if !ok || se.Code != "release_ssrf_blocked" {
				t.Fatalf("SECURITY FAILURE: resolved IP %s got %v, want release_ssrf_blocked", ipStr, syncErr)
			}
		}
	})

	t.Run("tampered signature fails closed before downloading binaries and preserves existing assets", func(t *testing.T) {
		downloadsDir := t.TempDir()
		writeFakeReleaseToDir(t, downloadsDir, oldRel)
		cat := NewCatalog(Config{
			PrimaryDir:       downloadsDir,
			ReleasePublicKey: oldRel.pubKeyB64,
		})
		if !cat.Current().Ready || cat.Current().TargetVersion != "1.2.0" {
			t.Fatalf("precondition failed: %+v", cat.Current())
		}

		badSig := make([]byte, ed25519.SignatureSize)
		badSig[0] = 0xff
		badSigB64 := []byte(base64.StdEncoding.EncodeToString(badSig) + "\n")

		var binaryDownloads atomic.Int32
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/OOKAMISAMA/APIS/releases/tags/v1.4.0":
				return makeHTTPResponse(http.StatusOK, nil, buildReleaseJSON(DefaultGitHubRepo, newRel)), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/1":
				return makeHTTPResponse(http.StatusOK, nil, newRel.sumsRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/2":
				return makeHTTPResponse(http.StatusOK, nil, badSigB64), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/4", "/repos/OOKAMISAMA/APIS/releases/assets/5":
				binaryDownloads.Add(1)
				return makeHTTPResponse(http.StatusOK, nil, newRel.amd64), nil
			default:
				return makeHTTPResponse(http.StatusNotFound, nil, nil), nil
			}
		})

		syncer, err := NewGitHubSyncer(GitHubSyncConfig{
			Enabled:          true,
			Catalog:          cat,
			TargetDir:        downloadsDir,
			ReleasePublicKey: oldRel.pubKeyB64,
			testTransport:    transport,
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}

		_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
		se, ok := AsSyncError(syncErr)
		if !ok || se.Code != "release_signature_invalid" {
			t.Fatalf("expected release_signature_invalid, got %v", syncErr)
		}
		if binaryDownloads.Load() != 0 {
			t.Fatalf("expected 0 binary downloads after signature failure, got %d", binaryDownloads.Load())
		}

		// Confirm old v1.2.0 assets remain completely intact and no temp dirs remain.
		gotAmd64, _ := os.ReadFile(filepath.Join(downloadsDir, "apis-agent-linux-amd64"))
		if !bytes.Equal(gotAmd64, oldRel.amd64) {
			t.Fatal("existing v1.2.0 binary was modified after failed signature sync")
		}
		snap := cat.Rescan()
		if !snap.Ready || !snap.Signed || snap.TargetVersion != "1.2.0" {
			t.Fatalf("existing catalog damaged after failed sync: %+v", snap)
		}
	})

	t.Run("tampered binary hash fails closed and preserves existing assets", func(t *testing.T) {
		downloadsDir := t.TempDir()
		writeFakeReleaseToDir(t, downloadsDir, oldRel)
		cat := NewCatalog(Config{
			PrimaryDir:       downloadsDir,
			ReleasePublicKey: oldRel.pubKeyB64,
		})

		corruptedAmd64 := append([]byte(nil), newRel.amd64...)
		corruptedAmd64[0] ^= 0xff

		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/OOKAMISAMA/APIS/releases/tags/v1.4.0":
				return makeHTTPResponse(http.StatusOK, nil, buildReleaseJSON(DefaultGitHubRepo, newRel)), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/1":
				return makeHTTPResponse(http.StatusOK, nil, newRel.sumsRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/2":
				return makeHTTPResponse(http.StatusOK, nil, newRel.sigRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/3":
				return makeHTTPResponse(http.StatusOK, nil, newRel.manifestRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/4":
				return makeHTTPResponse(http.StatusOK, nil, corruptedAmd64), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/5":
				return makeHTTPResponse(http.StatusOK, nil, newRel.arm64), nil
			default:
				return makeHTTPResponse(http.StatusNotFound, nil, nil), nil
			}
		})

		syncer, err := NewGitHubSyncer(GitHubSyncConfig{
			Enabled:          true,
			Catalog:          cat,
			TargetDir:        downloadsDir,
			ReleasePublicKey: oldRel.pubKeyB64,
			testTransport:    transport,
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}

		_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
		se, ok := AsSyncError(syncErr)
		if !ok || se.Code != "release_checksum_mismatch" {
			t.Fatalf("expected release_checksum_mismatch, got %v", syncErr)
		}

		gotAmd64, _ := os.ReadFile(filepath.Join(downloadsDir, "apis-agent-linux-amd64"))
		if !bytes.Equal(gotAmd64, oldRel.amd64) {
			t.Fatal("existing v1.2.0 binary was corrupted after tampered binary sync")
		}
		entries, _ := os.ReadDir(downloadsDir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".sync-tmp-") {
				t.Fatalf("temp dir not cleaned on failure: %s", e.Name())
			}
		}
	})

	t.Run("concurrent sync rejected with 409 release_sync_in_progress", func(t *testing.T) {
		downloadsDir := t.TempDir()
		startedCh := make(chan struct{})
		releaseCh := make(chan struct{})

		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/repos/OOKAMISAMA/APIS/releases/tags/v1.4.0" {
				close(startedCh)
				<-releaseCh
				return makeHTTPResponse(http.StatusOK, nil, buildReleaseJSON(DefaultGitHubRepo, newRel)), nil
			}
			switch req.URL.Path {
			case "/repos/OOKAMISAMA/APIS/releases/assets/1":
				return makeHTTPResponse(http.StatusOK, nil, newRel.sumsRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/2":
				return makeHTTPResponse(http.StatusOK, nil, newRel.sigRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/3":
				return makeHTTPResponse(http.StatusOK, nil, newRel.manifestRaw), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/4":
				return makeHTTPResponse(http.StatusOK, nil, newRel.amd64), nil
			case "/repos/OOKAMISAMA/APIS/releases/assets/5":
				return makeHTTPResponse(http.StatusOK, nil, newRel.arm64), nil
			default:
				return makeHTTPResponse(http.StatusNotFound, nil, nil), nil
			}
		})

		cat := NewCatalog(Config{PrimaryDir: downloadsDir, ReleasePublicKey: newRel.pubKeyB64})
		syncer, err := NewGitHubSyncer(GitHubSyncConfig{
			Enabled:          true,
			Catalog:          cat,
			TargetDir:        downloadsDir,
			ReleasePublicKey: newRel.pubKeyB64,
			testTransport:    transport,
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, serr := syncer.Sync(context.Background(), "v1.4.0")
			errCh <- serr
		}()

		<-startedCh
		_, conflictErr := syncer.Sync(context.Background(), "v1.4.0")
		se, ok := AsSyncError(conflictErr)
		if !ok || se.HTTPStatus != http.StatusConflict || se.Code != "release_sync_in_progress" {
			t.Fatalf("expected 409 release_sync_in_progress, got %v", conflictErr)
		}

		close(releaseCh)
		if firstErr := <-errCh; firstErr != nil {
			t.Fatalf("first sync failed: %v", firstErr)
		}
	})

	t.Run("disabled online sync returns 403 and performs zero outbound requests", func(t *testing.T) {
		var calls atomic.Int32
		syncer, err := NewGitHubSyncer(GitHubSyncConfig{
			Enabled:          false,
			TargetDir:        t.TempDir(),
			ReleasePublicKey: newRel.pubKeyB64,
			testTransport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("must not dial")
			}),
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}
		_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
		se, ok := AsSyncError(syncErr)
		if !ok || se.HTTPStatus != http.StatusForbidden || se.Code != "online_release_sync_disabled" {
			t.Fatalf("expected 403 online_release_sync_disabled, got %v", syncErr)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 outbound calls when disabled, got %d", calls.Load())
		}
	})

	t.Run("github token is never leaked in transport errors", func(t *testing.T) {
		const secret = "github_pat_11ABCDEF_DO_NOT_LEAK_999999"
		syncer, err := NewGitHubSyncer(GitHubSyncConfig{
			Enabled:          true,
			TargetDir:        t.TempDir(),
			GitHubToken:      secret,
			ReleasePublicKey: newRel.pubKeyB64,
			testTransport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("dial failed with Bearer %s", secret)
			}),
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}
		_, syncErr := syncer.Sync(context.Background(), "v1.4.0")
		if syncErr == nil {
			t.Fatal("expected sync error")
		}
		se, ok := AsSyncError(syncErr)
		if !ok {
			t.Fatalf("expected *SyncError, got %T", syncErr)
		}
		if strings.Contains(se.Message, secret) {
			t.Fatalf("SECURITY FAILURE: GitHub token leaked in SyncError.Message: %s", se.Message)
		}
	})
}

// Keep unused import check happy when time is used for timeout assertions.
var _ = time.Second
