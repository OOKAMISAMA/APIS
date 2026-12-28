package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/scripts"
)

func TestSPAHandler_StaticAssetsFallbackAndAPINotFound(t *testing.T) {
	memFS := fstest.MapFS{
		"index.html":          {Data: []byte("<!doctype html><html><body>APIS SPA</body></html>")},
		"assets/app-12345.js": {Data: []byte("console.log('apis');")},
	}

	handler := newSPAHandler(memFS)

	// 1. Root serves index.html with no-cache.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "APIS SPA") {
		t.Fatalf("GET /: unexpected body %q", rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("GET /: expected Cache-Control=no-cache, got %q", cc)
	}

	// 2. Hashed asset served with immutable cache header.
	req = httptest.NewRequest(http.MethodGet, "/assets/app-12345.js", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets/app-12345.js: expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("GET /assets/app-12345.js: expected immutable cache header, got %q", rec.Header().Get("Cache-Control"))
	}

	// 3. Client-side SPA route falls back to index.html.
	req = httptest.NewRequest(http.MethodGet, "/workbench/sess_123", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "APIS SPA") {
		t.Fatalf("GET /workbench/sess_123: expected SPA fallback, got %d %q", rec.Code, rec.Body.String())
	}

	// 4. Unknown /api/ path returns JSON 404, never index.html.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/does-not-exist", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/does-not-exist: expected 404, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("expected application/json 404 for /api/, got %q", ct)
	}

	// 5. /downloads/ never falls back to index.html.
	req = httptest.NewRequest(http.MethodGet, "/downloads/unknown", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /downloads/unknown: expected 404, got %d", rec.Code)
	}
}

func TestReleaseAssetRoutes_LocalRedirectAndAllowlist(t *testing.T) {
	tmpDir := t.TempDir()
	amd64Content := []byte("fake-elf-amd64-binary")
	sumsContent := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  apis-agent-linux-amd64\n")
	if err := os.WriteFile(filepath.Join(tmpDir, "apis-agent-linux-amd64"), amd64Content, 0o644); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "SHA256SUMS"), sumsContent, 0o644); err != nil {
		t.Fatalf("write SHA256SUMS: %v", err)
	}

	mux := http.NewServeMux()
	registerReleaseAssetRoutes(mux, []string{tmpDir}, "https://releases.example.com/apis/v1.0.0")

	// 1. Embedded install script served at /install.sh, /install-agent.sh, and /downloads/install-agent.sh with LF endings.
	for _, p := range []string{"/install.sh", "/install-agent.sh", "/downloads/install-agent.sh"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", p, rec.Code)
		}
		body := rec.Body.String()
		if !strings.HasPrefix(body, "#!/bin/sh\n") {
			t.Fatalf("GET %s: expected LF shebang, got prefix %q", p, body[:min(20, len(body))])
		}
		if strings.Contains(body, "\r\n") {
			t.Fatalf("GET %s: script contains CRLF line endings", p)
		}
	}

	// 2. Locally hosted binary and SHA256SUMS served directly.
	req := httptest.NewRequest(http.MethodGet, "/downloads/apis-agent-linux-amd64", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(amd64Content) {
		t.Fatalf("GET /downloads/apis-agent-linux-amd64: got %d %q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/downloads/SHA256SUMS", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(sumsContent) {
		t.Fatalf("GET /downloads/SHA256SUMS: got %d %q", rec.Code, rec.Body.String())
	}

	// 2b. Missing local SHA256SUMS.sig redirects (302) to configured upstream base URL.
	req = httptest.NewRequest(http.MethodGet, "/downloads/SHA256SUMS.sig", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://releases.example.com/apis/v1.0.0/SHA256SUMS.sig" {
		t.Fatalf("GET /downloads/SHA256SUMS.sig: got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// 3. Missing local arm64 binary redirects (302) to configured upstream base URL.
	req = httptest.NewRequest(http.MethodGet, "/downloads/apis-agent-linux-arm64", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /downloads/apis-agent-linux-arm64: expected 302 redirect, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://releases.example.com/apis/v1.0.0/apis-agent-linux-arm64" {
		t.Fatalf("unexpected redirect location: %q", loc)
	}

	// 4. Non-allowlisted files and traversal attempts return 404.
	for _, p := range []string{"/downloads/apis.db", "/downloads/.master.key", "/downloads/.server-signing.key", "/downloads/..%2F..%2Fetc%2Fpasswd"} {
		req = httptest.NewRequest(http.MethodGet, p, nil)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404, got %d", p, rec.Code)
		}
	}

	// 5. Without local file or upstream URL, returns 404 with guidance.
	muxNoUpstream := http.NewServeMux()
	registerReleaseAssetRoutes(muxNoUpstream, []string{t.TempDir()}, "")
	req = httptest.NewRequest(http.MethodGet, "/downloads/apis-agent-linux-arm64", nil)
	rec = httptest.NewRecorder()
	muxNoUpstream.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "APIS_DOWNLOADS_DIR") {
		t.Fatalf("expected informative 404 without upstream, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestRunHealthcheck(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer okSrv.Close()

	if err := runHealthcheck(okSrv.URL); err != nil {
		t.Fatalf("expected healthy probe to succeed, got %v", err)
	}

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badSrv.Close()

	if err := runHealthcheck(badSrv.URL); err == nil {
		t.Fatalf("expected unhealthy probe to fail")
	}

	if got := healthcheckURL(":8080"); got != "http://127.0.0.1:8080/api/v1/health" {
		t.Fatalf("healthcheckURL(:8080) = %q", got)
	}
	if got := healthcheckURL("0.0.0.0:9090"); got != "http://127.0.0.1:9090/api/v1/health" {
		t.Fatalf("healthcheckURL(0.0.0.0:9090) = %q", got)
	}
}

func TestResolveServerSigningKey_PersistenceRotationAndFailClosed(t *testing.T) {
	// 1. First boot in a non-existent nested directory creates parent dir (0700) + .server-signing.key (0600).
	nestedDBPath := filepath.Join(t.TempDir(), "fresh-data", "sub", "apis.db")
	keyFile := filepath.Join(filepath.Dir(nestedDBPath), ".server-signing.key")

	priv1, pubs1, err := resolveServerSigningKey(nestedDBPath, "", "")
	if err != nil {
		t.Fatalf("resolveServerSigningKey(first boot): %v", err)
	}
	if len(priv1) != ed25519.PrivateKeySize {
		t.Fatalf("priv1 len = %d, want %d", len(priv1), ed25519.PrivateKeySize)
	}
	if len(pubs1) != 1 {
		t.Fatalf("pubs1 len = %d, want 1", len(pubs1))
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatalf("stat persisted key file: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("key file perm = %04o, want 0600", info.Mode().Perm())
	}

	// 2. Second boot reloads exact same keypair (stable public key across restarts).
	priv2, pubs2, err := resolveServerSigningKey(nestedDBPath, "", "")
	if err != nil {
		t.Fatalf("resolveServerSigningKey(second boot): %v", err)
	}
	if !priv2.Equal(priv1) || len(pubs2) != 1 || pubs2[0] != pubs1[0] {
		t.Fatalf("reloaded key mismatch: pubs1=%v pubs2=%v", pubs1, pubs2)
	}

	// 3. Optional extra public key enables dual-key seamless rotation list.
	extraPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(extra): %v", err)
	}
	extraPubB64, err := protocol.EncodeServerPublicKey(extraPub)
	if err != nil {
		t.Fatalf("EncodeServerPublicKey(extra): %v", err)
	}
	_, rotPubs, err := resolveServerSigningKey(nestedDBPath, "", extraPubB64)
	if err != nil {
		t.Fatalf("resolveServerSigningKey(rotation): %v", err)
	}
	if len(rotPubs) != 2 || rotPubs[0] != pubs1[0] || rotPubs[1] != extraPubB64 {
		t.Fatalf("rotPubs = %v, want [%s, %s]", rotPubs, pubs1[0], extraPubB64)
	}

	// Invalid extra public key fails closed.
	if _, _, err := resolveServerSigningKey(nestedDBPath, "", "not-a-valid-key"); err == nil {
		t.Fatal("expected error for invalid extra public key")
	}

	// 4. Corrupted key file fails closed and is NEVER silently overwritten.
	corruptPath := filepath.Join(t.TempDir(), ".server-signing.key")
	corruptContent := "corrupted-not-hex\n"
	if err := os.WriteFile(corruptPath, []byte(corruptContent), 0o600); err != nil {
		t.Fatalf("write corrupt key: %v", err)
	}
	if _, _, err := resolveServerSigningKey(":memory:", corruptPath, ""); err == nil {
		t.Fatal("expected error for corrupted signing key file")
	}
	afterRaw, err := os.ReadFile(corruptPath)
	if err != nil || string(afterRaw) != corruptContent {
		t.Fatalf("corrupted key file must not be overwritten, got %q err=%v", string(afterRaw), err)
	}

	// 5. Overly permissive permissions rejected on Unix.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(keyFile, 0o644); err != nil {
			t.Fatalf("chmod 0644: %v", err)
		}
		if _, _, err := resolveServerSigningKey(nestedDBPath, "", ""); err == nil {
			t.Fatal("expected error for 0644 signing key permissions on Unix")
		}
	}
}

func TestResolveLLMNetGuardConfig(t *testing.T) {
	// 1. Unset env defaults to balanced with empty allowlist.
	t.Setenv(netguard.EnvSSRFPolicy, "")
	t.Setenv(netguard.EnvAllowedPrivateHosts, "")
	cfg, err := resolveLLMNetGuardConfig()
	if err != nil {
		t.Fatalf("default resolveLLMNetGuardConfig: %v", err)
	}
	if cfg.Policy != netguard.PolicyBalanced || len(cfg.AllowedPrivateHosts) != 0 {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	// 2. Valid strict policy with allowlist.
	t.Setenv(netguard.EnvSSRFPolicy, "strict")
	t.Setenv(netguard.EnvAllowedPrivateHosts, "10.0.0.0/8, ollama.internal:11434")
	cfg, err = resolveLLMNetGuardConfig()
	if err != nil {
		t.Fatalf("strict resolveLLMNetGuardConfig: %v", err)
	}
	if cfg.Policy != netguard.PolicyStrict || len(cfg.AllowedPrivateHosts) != 2 {
		t.Fatalf("unexpected strict config: %+v", cfg)
	}

	// 3. Valid allow_private policy.
	t.Setenv(netguard.EnvSSRFPolicy, "allow_private")
	t.Setenv(netguard.EnvAllowedPrivateHosts, "")
	cfg, err = resolveLLMNetGuardConfig()
	if err != nil {
		t.Fatalf("allow_private resolveLLMNetGuardConfig: %v", err)
	}
	if cfg.Policy != netguard.PolicyAllowPrivate {
		t.Fatalf("expected allow_private, got %q", cfg.Policy)
	}

	// 4. Invalid SSRF policy returns clear error listing valid enum values.
	t.Setenv(netguard.EnvSSRFPolicy, "totally_invalid")
	t.Setenv(netguard.EnvAllowedPrivateHosts, "")
	_, err = resolveLLMNetGuardConfig()
	if err == nil {
		t.Fatal("expected error for invalid APIS_LLM_SSRF_POLICY")
	}
	for _, want := range []string{"APIS_LLM_SSRF_POLICY", "balanced", "strict", "allow_private"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error %q to contain %q", err.Error(), want)
		}
	}

	// 5. Invalid allowlist entry fails fast.
	t.Setenv(netguard.EnvSSRFPolicy, "balanced")
	t.Setenv(netguard.EnvAllowedPrivateHosts, "http://10.0.0.1")
	_, err = resolveLLMNetGuardConfig()
	if err == nil || !strings.Contains(err.Error(), "APIS_LLM_ALLOWED_PRIVATE_HOSTS") {
		t.Fatalf("expected error mentioning APIS_LLM_ALLOWED_PRIVATE_HOSTS, got %v", err)
	}
}

func TestAgentManifestAllowlistAndReleaseSigningKeyParity(t *testing.T) {
	tmpDir := t.TempDir()
	manifest := `{"schema_version":1,"version":"1.2.0","assets":[]}`
	if err := os.WriteFile(filepath.Join(tmpDir, "agent-manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write agent-manifest.json: %v", err)
	}
	mux := http.NewServeMux()
	registerReleaseAssetRoutes(mux, []string{tmpDir}, "")

	req := httptest.NewRequest(http.MethodGet, "/downloads/agent-manifest.json", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /downloads/agent-manifest.json: got %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache", cc)
	}

	// Ensure buildinfo.ReleaseSigningPublicKey stays strictly identical to scripts/install-agent.sh.
	wantSnippet := `RELEASE_SIGNING_PUBLIC_KEY="` + buildinfo.ReleaseSigningPublicKey + `"`
	if !strings.Contains(string(scripts.InstallAgentScript), wantSnippet) {
		t.Fatalf("buildinfo.ReleaseSigningPublicKey (%q) does not match scripts/install-agent.sh", buildinfo.ReleaseSigningPublicKey)
	}

	var buf bytes.Buffer
	if err := writeVersionJSON(&buf, buildinfo.Current()); err != nil {
		t.Fatalf("writeVersionJSON failed: %v", err)
	}
	var decoded buildinfo.Info
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode server version json: %v", err)
	}
	if decoded.Version == "" || decoded.GoVersion == "" {
		t.Fatalf("incomplete server version json: %+v", decoded)
	}
}

func TestResolveApprovalWaitTimeout(t *testing.T) {
	t.Run("default_empty_disables_timeout", func(t *testing.T) {
		t.Setenv(envApprovalWaitTimeout, "")
		d, err := resolveApprovalWaitTimeout()
		if err != nil || d != 0 {
			t.Fatalf("resolveApprovalWaitTimeout('') = (%v, %v), want (0, nil)", d, err)
		}
	})

	t.Run("explicit_zero_disables_timeout", func(t *testing.T) {
		for _, raw := range []string{"0", "0s", "  0m  "} {
			t.Setenv(envApprovalWaitTimeout, raw)
			d, err := resolveApprovalWaitTimeout()
			if err != nil || d != 0 {
				t.Fatalf("resolveApprovalWaitTimeout(%q) = (%v, %v), want (0, nil)", raw, d, err)
			}
		}
	})

	t.Run("valid_positive_durations", func(t *testing.T) {
		cases := []struct {
			raw  string
			want time.Duration
		}{
			{raw: "15m", want: 15 * time.Minute},
			{raw: " 5m30s ", want: 5*time.Minute + 30*time.Second},
			{raw: "300s", want: 300 * time.Second},
		}
		for _, tc := range cases {
			t.Setenv(envApprovalWaitTimeout, tc.raw)
			d, err := resolveApprovalWaitTimeout()
			if err != nil || d != tc.want {
				t.Fatalf("resolveApprovalWaitTimeout(%q) = (%v, %v), want (%v, nil)", tc.raw, d, err, tc.want)
			}
		}
	})

	t.Run("invalid_format_rejected", func(t *testing.T) {
		for _, raw := range []string{"abc", "15", "10min", "1d"} {
			t.Setenv(envApprovalWaitTimeout, raw)
			_, err := resolveApprovalWaitTimeout()
			if err == nil || !strings.Contains(err.Error(), envApprovalWaitTimeout) {
				t.Fatalf("resolveApprovalWaitTimeout(%q) err = %v, want error mentioning %s", raw, err, envApprovalWaitTimeout)
			}
		}
	})

	t.Run("negative_duration_rejected", func(t *testing.T) {
		for _, raw := range []string{"-1s", "-15m"} {
			t.Setenv(envApprovalWaitTimeout, raw)
			_, err := resolveApprovalWaitTimeout()
			if err == nil || !strings.Contains(err.Error(), envApprovalWaitTimeout) {
				t.Fatalf("resolveApprovalWaitTimeout(%q) err = %v, want error mentioning %s", raw, err, envApprovalWaitTimeout)
			}
		}
	})
}
