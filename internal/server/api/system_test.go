package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeReleaseBundleForAPI(t *testing.T, dir, version string, priv ed25519.PrivateKey) {
	t.Helper()
	amd64 := []byte("apis-agent-amd64-" + version)
	arm64 := []byte("apis-agent-arm64-" + version)
	if err := os.WriteFile(filepath.Join(dir, "apis-agent-linux-amd64"), amd64, 0o644); err != nil {
		t.Fatalf("write amd64: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apis-agent-linux-arm64"), arm64, 0o644); err != nil {
		t.Fatalf("write arm64: %v", err)
	}
	manifest := releases.AgentManifest{
		SchemaVersion: 1,
		Version:       version,
		GitCommit:     "cafe123",
		BuildTime:     "2026-12-16T00:00:00Z",
		Assets: []releases.ManifestAsset{
			{OS: "linux", Arch: "amd64", Filename: "apis-agent-linux-amd64", SizeBytes: int64(len(amd64)), SHA256: sha256Hex(amd64)},
			{OS: "linux", Arch: "arm64", Filename: "apis-agent-linux-arm64", SizeBytes: int64(len(arm64)), SHA256: sha256Hex(arm64)},
		},
	}
	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, releases.ManifestFilename), rawManifest, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	sums := fmt.Sprintf("%s  apis-agent-linux-amd64\n%s  apis-agent-linux-arm64\n%s  %s\n",
		sha256Hex(amd64), sha256Hex(arm64), sha256Hex(rawManifest), releases.ManifestFilename)
	if err := os.WriteFile(filepath.Join(dir, releases.SumsFilename), []byte(sums), 0o644); err != nil {
		t.Fatalf("write SHA256SUMS: %v", err)
	}
	if priv != nil {
		sig := ed25519.Sign(priv, []byte(sums))
		if err := os.WriteFile(filepath.Join(dir, releases.SumsSigFilename), []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
			t.Fatalf("write SHA256SUMS.sig: %v", err)
		}
	}
}

func newSystemTestServer(t *testing.T, cfgMutator func(*api.ServerConfig)) (*api.Server, http.Handler, *store.SQLiteStore, *fakeClock, string, *http.Cookie) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newFakeClock()
	cfg := api.ServerConfig{
		Store:                st,
		InitialAdminPassword: "SystemTestPassword#2026",
		CookieSecure:         false,
		TrustProxyHeaders:    true,
		Now:                  clk.Now,
		StartedAt:            clk.Now(),
	}
	if cfgMutator != nil {
		cfgMutator(&cfg)
	}
	srv, err := api.NewServer(cfg)
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// Login to obtain both Bearer token and HttpOnly auth cookie.
	loginBody := []byte(`{"username":"admin","password":"SystemTestPassword#2026"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(loginBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	var loginResp api.AuthTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	var authCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "apis_token" {
			authCookie = c
			break
		}
	}
	if authCookie == nil {
		t.Fatal("expected apis_token cookie from login")
	}
	return srv, handler, st, clk, loginResp.Token, authCookie
}

// TestSecurityRegression_F12_UnauthVersionFingerprintAndOriginCSRF verifies:
// 1. /api/v1/health and /api/v1/auth/status expose zero version/commit/Go/release metadata;
// 2. /api/v1/system/version and /api/v1/system/agent-releases/rescan enforce admin auth (401);
// 3. Cookie-authenticated mutating calls enforce reverse-proxy-aware same-origin CSRF checks
//    while rejecting spoofed X-Forwarded-* from untrusted peers and cross-site origins (403).
func TestSecurityRegression_F12_UnauthVersionFingerprintAndOriginCSRF(t *testing.T) {
	origVer, origCommit := buildinfo.Version, buildinfo.GitCommit
	t.Cleanup(func() {
		buildinfo.Version = origVer
		buildinfo.GitCommit = origCommit
	})
	buildinfo.Version = "9.8.7-canary"
	buildinfo.GitCommit = "f12beef"

	_, handler, _, _, token, authCookie := newSystemTestServer(t, func(cfg *api.ServerConfig) {
		cfg.TrustProxyHeaders = true
		cfg.CookieSecure = false
	})

	// 1. Unauthenticated /api/v1/health and /api/v1/auth/status must leak ZERO version info.
	for _, path := range []string{"/api/v1/health", "/api/v1/auth/status"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", path, rec.Code)
		}
		body := rec.Body.String()
		for _, forbidden := range []string{"9.8.7-canary", "f12beef", "go_version", "git_commit", "agent_releases", "fleet_summary", "release_pubkey"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("SECURITY FAILURE: %s leaked %q in body %s", path, forbidden, body)
			}
		}
	}

	// 2. /api/v1/system/version, rescan & sync require authentication.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/system/version"},
		{http.MethodPost, "/api/v1/system/agent-releases/rescan"},
		{http.MethodPost, "/api/v1/system/agent-releases/sync"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s: got %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// 3. Cross-site Origin & spoofed X-Forwarded-* from untrusted peer MUST return 403.
	t.Run("cookie cross-origin rejected 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.attacker.test")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-origin cookie mutation, got %d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "cross_origin_forbidden") {
			t.Fatalf("expected cross_origin_forbidden code, got %s", rec.Body.String())
		}
	})

	t.Run("untrusted peer spoofing X-Forwarded-Proto and X-Forwarded-Host rejected 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://internal-apis:8080/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "203.0.113.55:54321" // Public untrusted IP
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "evil.spoofed.test")
		req.Header.Set("Origin", "https://evil.spoofed.test")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SECURITY FAILURE: untrusted peer X-Forwarded-* spoofing got %d, want 403", rec.Code)
		}
	})

	t.Run("untrusted peer spoofing CF-Visitor rejected 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "198.51.100.77:54321" // Untrusted peer
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("CF-Visitor", `{"scheme":"https"}`)
		req.Header.Set("Origin", "https://apis.example.com")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SECURITY FAILURE: untrusted peer CF-Visitor spoofing got %d, want 403", rec.Code)
		}
	})

	t.Run("Sec-Fetch-Site cross-site rejected 403 even with matching Origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for Sec-Fetch-Site: cross-site, got %d", rec.Code)
		}
	})

	t.Run("non-JSON form content-type rejected 415", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/system/agent-releases/rescan", strings.NewReader("a=1"))
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("expected 415 for form Content-Type, got %d", rec.Code)
		}
	})

	t.Run("Bearer token passes without Origin for JSON or empty body, rejected if text/plain", func(t *testing.T) {
		reqOK := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
		reqOK.Header.Set("Authorization", "Bearer "+token)
		reqOK.Header.Set("Content-Type", "application/json; charset=utf-8")
		recOK := httptest.NewRecorder()
		handler.ServeHTTP(recOK, reqOK)
		if recOK.Code != http.StatusOK {
			t.Fatalf("Bearer JSON rescan got %d, want 200: %s", recOK.Code, recOK.Body.String())
		}

		// R-17: Empty-body Bearer POST without Content-Type MUST succeed (no false 415).
		reqEmptyOK := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/system/agent-releases/rescan", nil)
		reqEmptyOK.Header.Set("Authorization", "Bearer "+token)
		recEmptyOK := httptest.NewRecorder()
		handler.ServeHTTP(recEmptyOK, reqEmptyOK)
		if recEmptyOK.Code != http.StatusOK {
			t.Fatalf("Bearer empty-body rescan without Content-Type got %d, want 200: %s", recEmptyOK.Code, recEmptyOK.Body.String())
		}

		// Explicit text/plain simple MIME type is rejected with 415.
		reqBadCT := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/system/agent-releases/rescan", strings.NewReader(`{}`))
		reqBadCT.Header.Set("Authorization", "Bearer "+token)
		reqBadCT.Header.Set("Content-Type", "text/plain")
		recBadCT := httptest.NewRecorder()
		handler.ServeHTTP(recBadCT, reqBadCT)
		if recBadCT.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("Bearer text/plain got %d, want 415", recBadCT.Code)
		}
	})
}

func TestVerifySameOriginMutation_ReverseProxyMatrix(t *testing.T) {
	cases := []struct {
		name           string
		trustProxy     bool
		trustedCIDRs   []string
		allowedOrigins []string
		cookieSecure   bool
		useTLS         bool
		remoteAddr     string
		host           string
		headers        map[string]string
		wantCode       int
	}{
		{
			name:         "direct HTTP localhost same-origin",
			trustProxy:   false,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:43210",
			host:         "127.0.0.1:8080",
			headers:      map[string]string{"Origin": "http://127.0.0.1:8080", "Sec-Fetch-Site": "same-origin"},
			wantCode:     http.StatusOK,
		},
		{
			name:         "direct HTTPS same-origin",
			trustProxy:   false,
			cookieSecure: true,
			useTLS:       true,
			remoteAddr:   "203.0.113.10:43210",
			host:         "apis.example.com",
			headers:      map[string]string{"Origin": "https://apis.example.com"},
			wantCode:     http.StatusOK,
		},
		{
			name:         "Nginx reverse proxy HTTPS with cookieSecure=false",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"Origin":            "https://apis.example.com",
				"Sec-Fetch-Site":    "same-origin",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "Nginx reverse proxy HTTPS with cookieSecure=true and missing X-Forwarded-Proto",
			trustProxy:   true,
			cookieSecure: true,
			remoteAddr:   "172.18.0.2:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"Origin": "https://apis.example.com",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "Nginx reverse proxy non-standard port via X-Forwarded-Port",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "10.0.0.5:50000",
			host:         "home.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"X-Forwarded-Port":  "8443",
				"Origin":            "https://home.example.com:8443",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "Cloudflare Tunnel with CF-Visitor scheme and cookieSecure=false",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "172.19.0.4:50000",
			host:         "cf.example.com",
			headers: map[string]string{
				"CF-Visitor": `{"scheme":"https"}`,
				"Origin":     "https://cf.example.com",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "Chained proxies X-Forwarded-Proto and X-Forwarded-Host",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "127.0.0.1:8080",
			headers: map[string]string{
				"X-Forwarded-Proto": "https, http",
				"X-Forwarded-Host":  "ops.example.com, 127.0.0.1:8080",
				"Origin":            "https://ops.example.com",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "RFC 7239 Forwarded header behind Caddy",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "127.0.0.1:8080",
			headers: map[string]string{
				"Forwarded": `for=198.51.100.1;proto=https;host="caddy.example.com"`,
				"Origin":    "https://caddy.example.com",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "Referer fallback when Origin absent",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"Referer":           "https://apis.example.com/settings?tab=system",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "Missing both Origin and Referer without Sec-Fetch-Site rejected",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:         "Sec-Fetch-Site same-origin allowed when Origin and Referer stripped",
			trustProxy:   true,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"Sec-Fetch-Site":    "same-origin",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "trustProxy enabled without CIDRs fails closed and ignores X-Forwarded-Proto",
			trustProxy:   true,
			trustedCIDRs: nil,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"Origin":            "https://apis.example.com",
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:         "trustProxy disabled ignores X-Forwarded-Proto",
			trustProxy:   false,
			cookieSecure: false,
			remoteAddr:   "127.0.0.1:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Proto": "https",
				"Origin":            "https://apis.example.com",
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:         "cookieSecure=true without trustProxy allows HTTPS same-origin behind reverse proxy",
			trustProxy:   false,
			cookieSecure: true,
			remoteAddr:   "172.20.0.2:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"Origin":         "https://apis.example.com",
				"Sec-Fetch-Site": "same-origin",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "cookieSecure=true with trustProxy enabled but empty CIDRs still allows HTTPS same-origin r.Host",
			trustProxy:   true,
			trustedCIDRs: []string{},
			cookieSecure: true,
			remoteAddr:   "172.20.0.2:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"Origin":         "https://apis.example.com",
				"Sec-Fetch-Site": "same-origin",
			},
			wantCode: http.StatusOK,
		},
		{
			name:         "cookieSecure=true without trustProxy blocks HTTP downgrade on non-loopback host",
			trustProxy:   false,
			cookieSecure: true,
			remoteAddr:   "172.20.0.2:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"Origin": "http://apis.example.com",
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:         "cookieSecure=true without trustProxy blocks cross-origin HTTPS",
			trustProxy:   false,
			cookieSecure: true,
			remoteAddr:   "172.20.0.2:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"Origin": "https://evil.example",
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:         "cookieSecure=true without trustProxy still ignores untrusted X-Forwarded-Host",
			trustProxy:   false,
			cookieSecure: true,
			remoteAddr:   "172.20.0.2:50000",
			host:         "apis.example.com",
			headers: map[string]string{
				"X-Forwarded-Host": "spoofed.example.com",
				"Origin":           "https://spoofed.example.com",
			},
			wantCode: http.StatusForbidden,
		},
		{
			name:         "cookieSecure=true without trustProxy allows HTTP loopback localhost",
			trustProxy:   false,
			cookieSecure: true,
			remoteAddr:   "127.0.0.1:50000",
			host:         "localhost:8080",
			headers: map[string]string{
				"Origin":         "http://localhost:8080",
				"Sec-Fetch-Site": "same-origin",
			},
			wantCode: http.StatusOK,
		},
		{
			name:           "explicit AllowedOrigins allows non-standard port behind proxy stripping port",
			trustProxy:     false,
			cookieSecure:   true,
			allowedOrigins: []string{"https://apis.example.com:8443"},
			remoteAddr:     "172.20.0.2:50000",
			host:           "apis.example.com",
			headers: map[string]string{
				"Origin":         "https://apis.example.com:8443",
				"Sec-Fetch-Site": "same-origin",
			},
			wantCode: http.StatusOK,
		},
		{
			name:           "explicit AllowedOrigins still rejects unlisted origin",
			trustProxy:     false,
			cookieSecure:   true,
			allowedOrigins: []string{"https://apis.example.com:8443"},
			remoteAddr:     "172.20.0.2:50000",
			host:           "apis.example.com",
			headers: map[string]string{
				"Origin": "https://other.example.com:8443",
			},
			wantCode: http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, handler, _, _, _, authCookie := newSystemTestServer(t, func(cfg *api.ServerConfig) {
				cfg.TrustProxyHeaders = tc.trustProxy
				if tc.trustedCIDRs != nil {
					cfg.TrustedProxyCIDRs = tc.trustedCIDRs
				} else if tc.trustProxy && tc.name != "trustProxy enabled without CIDRs fails closed and ignores X-Forwarded-Proto" {
					cfg.TrustedProxyCIDRs = []string{"127.0.0.1/32", "172.18.0.2/32", "10.0.0.5/32", "172.19.0.4/32"}
				}
				cfg.AllowedOrigins = tc.allowedOrigins
				cfg.CookieSecure = tc.cookieSecure
			})

			req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
			req.Host = tc.host
			req.RemoteAddr = tc.remoteAddr
			if tc.useTLS {
				req.TLS = &tls.ConnectionState{}
			}
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			req.AddCookie(authCookie)

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("%s: got HTTP %d, want %d (body=%s)", tc.name, rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestSystemVersion_RescanAndNodesVersionMetadata(t *testing.T) {
	origVer, origCommit := buildinfo.Version, buildinfo.GitCommit
	t.Cleanup(func() {
		buildinfo.Version = origVer
		buildinfo.GitCommit = origCommit
	})
	buildinfo.Version = "1.2.0"
	buildinfo.GitCommit = "abc1234"

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	downloadsDir := t.TempDir()
	cat := releases.NewCatalog(releases.Config{
		PrimaryDir:       downloadsDir,
		ReleasePublicKey: base64.StdEncoding.EncodeToString(pub),
	})

	_, handler, st, clk, token, _ := newSystemTestServer(t, func(cfg *api.ServerConfig) {
		cfg.ReleaseCatalog = cat
	})
	clk.Advance(45 * time.Second)

	// Seed diverse nodes covering all fleet_summary categories.
	ctx := context.Background()
	nodesToSeed := []*store.Node{
		{
			ID: "n-uptodate", Name: "up-to-date", SecretHash: store.HashNodeSecret("s1"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
			AgentVersion: "1.2.0", AgentCommit: "abc1234", OSName: "linux", Arch: "amd64",
			CapabilitiesJSON: `["self_update_v1"]`,
			SelfUpdateJSON:   `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict"}`,
		},
		{
			ID: "n-upgradable", Name: "upgradable-strict", SecretHash: store.HashNodeSecret("s2"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
			AgentVersion: "1.1.0", AgentCommit: "1111111", OSName: "linux", Arch: "amd64",
			CapabilitiesJSON: `["self_update_v1"]`,
			SelfUpdateJSON:   `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict"}`,
		},
		{
			ID: "n-legacy", Name: "legacy-manual", SecretHash: store.HashNodeSecret("s3"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
			AgentVersion: "1.0.0", OSName: "linux", Arch: "amd64",
			CapabilitiesJSON: `[]`, SelfUpdateJSON: `{}`,
		},
		{
			ID: "n-readonly", Name: "non-root-readonly", SecretHash: store.HashNodeSecret("s4"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
			AgentVersion: "1.1.0", OSName: "linux", Arch: "arm64",
			CapabilitiesJSON: `["self_update_v1"]`,
			SelfUpdateJSON:   `{"supported":false,"reason":"binary_dir_not_writable","runtime_mode":"systemd","verify_release_sig":"strict"}`,
		},
		{
			ID: "n-ahead", Name: "ahead-canary", SecretHash: store.HashNodeSecret("s5"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
			AgentVersion: "1.3.0", OSName: "linux", Arch: "amd64",
			CapabilitiesJSON: `["self_update_v1"]`,
			SelfUpdateJSON:   `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict"}`,
		},
		{
			ID: "n-dev", Name: "dev-node", SecretHash: store.HashNodeSecret("s6"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
			AgentVersion: "dev", OSName: "linux", Arch: "amd64",
		},
	}
	for _, n := range nodesToSeed {
		if err := st.Nodes().Create(ctx, n); err != nil {
			t.Fatalf("seed node %s: %v", n.ID, err)
		}
	}

	// 1. Before placing assets, GET /api/v1/system/version reports ready=false and n-upgradable as unsupported (asset_missing).
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/version", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system/version: got %d %s", rec.Code, rec.Body.String())
	}
	var before api.SystemVersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &before); err != nil {
		t.Fatalf("decode system version: %v", err)
	}
	if before.Server.Version != "1.2.0" || before.Server.UptimeSec != 45 {
		t.Fatalf("unexpected server info: %+v", before.Server)
	}
	if before.AgentReleases.Ready {
		t.Fatalf("expected agent_releases.ready=false before assets exist")
	}
	if before.FleetSummary.Total != 6 || before.FleetSummary.UpToDate != 1 || before.FleetSummary.Upgradable != 0 || before.FleetSummary.Unsupported != 2 {
		t.Fatalf("unexpected fleet summary before assets: %+v", before.FleetSummary)
	}

	// 2. Drop a signed v1.2.0 release bundle into downloadsDir and call POST /rescan.
	writeReleaseBundleForAPI(t, downloadsDir, "1.2.0", priv)
	rescanReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/agent-releases/rescan", bytes.NewReader([]byte(`{}`)))
	rescanReq.Header.Set("Authorization", "Bearer "+token)
	rescanReq.Header.Set("Content-Type", "application/json")
	rescanRec := httptest.NewRecorder()
	handler.ServeHTTP(rescanRec, rescanReq)
	if rescanRec.Code != http.StatusOK {
		t.Fatalf("POST /rescan: got %d %s", rescanRec.Code, rescanRec.Body.String())
	}
	var rescanned releases.Snapshot
	if err := json.Unmarshal(rescanRec.Body.Bytes(), &rescanned); err != nil {
		t.Fatalf("decode rescan response: %v", err)
	}
	if !rescanned.Ready || !rescanned.Signed || rescanned.TargetVersion != "1.2.0" || len(rescanned.Assets) != 2 {
		t.Fatalf("unexpected rescan snapshot: %+v", rescanned)
	}

	// 3. Re-query GET /api/v1/system/version -> n-upgradable is now counted as upgradable!
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/system/version", nil)
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	var after api.SystemVersionResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &after); err != nil {
		t.Fatalf("decode system version after rescan: %v", err)
	}
	if after.FleetSummary.Upgradable != 1 || after.FleetSummary.UpToDate != 1 || after.FleetSummary.LegacyManual != 1 || after.FleetSummary.Unsupported != 1 || after.FleetSummary.Ahead != 1 || after.FleetSummary.Unknown != 1 {
		t.Fatalf("unexpected fleet summary after rescan: %+v", after.FleetSummary)
	}

	// 4. Verify GET /api/v1/nodes returns new version/arch/capabilities/self_update fields.
	nodesReq := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	nodesReq.Header.Set("Authorization", "Bearer "+token)
	nodesRec := httptest.NewRecorder()
	handler.ServeHTTP(nodesRec, nodesReq)
	if nodesRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes: got %d", nodesRec.Code)
	}
	var listResp api.NodeListResponse
	if err := json.Unmarshal(nodesRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode nodes list: %v", err)
	}
	found := false
	for _, n := range listResp.Nodes {
		if n.ID == "n-readonly" {
			found = true
			if n.AgentVersion != "1.1.0" || n.OSName != "linux" || n.Arch != "arm64" {
				t.Fatalf("n-readonly version/os/arch mismatch: %+v", n)
			}
			if len(n.Capabilities) != 1 || n.Capabilities[0] != protocol.CapSelfUpdateV1 {
				t.Fatalf("n-readonly capabilities mismatch: %+v", n.Capabilities)
			}
			if n.SelfUpdate == nil || n.SelfUpdate.Supported || n.SelfUpdate.Reason != "binary_dir_not_writable" {
				t.Fatalf("n-readonly self_update mismatch: %+v", n.SelfUpdate)
			}
		}
	}
	if !found {
		t.Fatal("n-readonly not found in /api/v1/nodes response")
	}
}

type apiTestStaticResolver struct {
	addrs []netip.Addr
}

func (r apiTestStaticResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	return r.addrs, nil
}

// TestSecurityRegression_F14_ReleaseSyncAPIGates verifies API-level security boundaries for
// POST /api/v1/system/agent-releases/sync and GET /api/v1/system/version:
// 1. Disabled online sync reports online_sync_enabled=false, exposes github_repo without leaking token,
//    and returns 403 online_release_sync_disabled on sync attempts;
// 2. Cookie cross-origin CSRF returns 403 cross_origin_forbidden;
// 3. Invalid tag traversal/query returns 400 invalid_release_tag;
// 4. SSRF resolution to IMDS/private IP returns 502 release_ssrf_blocked via real netguard.
func TestSecurityRegression_F14_ReleaseSyncAPIGates(t *testing.T) {
	const secretToken = "ghp_api_test_secret_token_do_not_expose_98765"

	t.Run("disabled online sync hard-locks API with 403 and hides token", func(t *testing.T) {
		dir := t.TempDir()
		cat := releases.NewCatalog(releases.Config{
			PrimaryDir:        dir,
			OnlineSyncEnabled: false,
			GitHubRepo:        "OOKAMISAMA/APIS",
		})
		syncer, err := releases.NewGitHubSyncer(releases.GitHubSyncConfig{
			Enabled:     false,
			Catalog:     cat,
			TargetDir:   dir,
			GitHubRepo:  "OOKAMISAMA/APIS",
			GitHubToken: secretToken,
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}
		defer syncer.Close()

		_, handler, _, _, token, _ := newSystemTestServer(t, func(cfg *api.ServerConfig) {
			cfg.ReleaseCatalog = cat
			cfg.ReleaseSyncer = syncer
		})

		verReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/version", nil)
		verReq.Header.Set("Authorization", "Bearer "+token)
		verRec := httptest.NewRecorder()
		handler.ServeHTTP(verRec, verReq)
		if verRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/system/version: got %d %s", verRec.Code, verRec.Body.String())
		}
		if strings.Contains(verRec.Body.String(), secretToken) {
			t.Fatal("SECURITY FAILURE: APIS_GITHUB_TOKEN leaked in /api/v1/system/version")
		}
		var verResp api.SystemVersionResponse
		if err := json.Unmarshal(verRec.Body.Bytes(), &verResp); err != nil {
			t.Fatalf("decode version response: %v", err)
		}
		if verResp.AgentReleases.OnlineSyncEnabled {
			t.Fatal("expected online_sync_enabled=false when disabled")
		}
		if verResp.AgentReleases.GitHubRepo != "OOKAMISAMA/APIS" {
			t.Fatalf("expected github_repo=OOKAMISAMA/APIS, got %q", verResp.AgentReleases.GitHubRepo)
		}

		syncReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/agent-releases/sync", bytes.NewReader([]byte(`{"tag":"v1.4.0"}`)))
		syncReq.Header.Set("Authorization", "Bearer "+token)
		syncReq.Header.Set("Content-Type", "application/json")
		syncRec := httptest.NewRecorder()
		handler.ServeHTTP(syncRec, syncReq)
		if syncRec.Code != http.StatusForbidden {
			t.Fatalf("POST /sync when disabled: got %d %s, want 403", syncRec.Code, syncRec.Body.String())
		}
		if !strings.Contains(syncRec.Body.String(), "online_release_sync_disabled") {
			t.Fatalf("expected online_release_sync_disabled code, got %s", syncRec.Body.String())
		}
	})

	t.Run("enabled sync enforces CSRF, tag validation, and netguard SSRF blocking", func(t *testing.T) {
		dir := t.TempDir()
		cat := releases.NewCatalog(releases.Config{
			PrimaryDir:        dir,
			OnlineSyncEnabled: true,
			GitHubRepo:        "OOKAMISAMA/APIS",
		})
		syncer, err := releases.NewGitHubSyncer(releases.GitHubSyncConfig{
			Enabled:     true,
			Catalog:     cat,
			TargetDir:   dir,
			GitHubRepo:  "OOKAMISAMA/APIS",
			GitHubToken: secretToken,
			Resolver:    apiTestStaticResolver{addrs: []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
			ProxyFunc:   func(*http.Request) (*url.URL, error) { return nil, nil },
		})
		if err != nil {
			t.Fatalf("NewGitHubSyncer: %v", err)
		}
		defer syncer.Close()

		_, handler, _, _, token, authCookie := newSystemTestServer(t, func(cfg *api.ServerConfig) {
			cfg.ReleaseCatalog = cat
			cfg.ReleaseSyncer = syncer
		})

		// 1. Version endpoint reports online_sync_enabled=true and never exposes token.
		verReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/version", nil)
		verReq.Header.Set("Authorization", "Bearer "+token)
		verRec := httptest.NewRecorder()
		handler.ServeHTTP(verRec, verReq)
		if verRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/system/version: got %d", verRec.Code)
		}
		if strings.Contains(verRec.Body.String(), secretToken) {
			t.Fatal("SECURITY FAILURE: APIS_GITHUB_TOKEN leaked in /api/v1/system/version")
		}
		var verResp api.SystemVersionResponse
		if err := json.Unmarshal(verRec.Body.Bytes(), &verResp); err != nil {
			t.Fatalf("decode version response: %v", err)
		}
		if !verResp.AgentReleases.OnlineSyncEnabled || verResp.AgentReleases.GitHubRepo != "OOKAMISAMA/APIS" {
			t.Fatalf("unexpected online sync metadata: %+v", verResp.AgentReleases)
		}

		// 2. Cross-origin cookie request rejected 403 CSRF.
		csrfReq := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/system/agent-releases/sync", bytes.NewReader([]byte(`{}`)))
		csrfReq.RemoteAddr = "127.0.0.1:45678"
		csrfReq.Header.Set("Content-Type", "application/json")
		csrfReq.Header.Set("Origin", "https://evil.attacker.test")
		csrfReq.AddCookie(authCookie)
		csrfRec := httptest.NewRecorder()
		handler.ServeHTTP(csrfRec, csrfReq)
		if csrfRec.Code != http.StatusForbidden || !strings.Contains(csrfRec.Body.String(), "cross_origin_forbidden") {
			t.Fatalf("expected 403 cross_origin_forbidden, got %d %s", csrfRec.Code, csrfRec.Body.String())
		}

		// 3. Invalid traversal tag rejected 400 invalid_release_tag.
		badTagReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/agent-releases/sync", bytes.NewReader([]byte(`{"tag":"../etc/passwd"}`)))
		badTagReq.Header.Set("Authorization", "Bearer "+token)
		badTagReq.Header.Set("Content-Type", "application/json")
		badTagRec := httptest.NewRecorder()
		handler.ServeHTTP(badTagRec, badTagReq)
		if badTagRec.Code != http.StatusBadRequest || !strings.Contains(badTagRec.Body.String(), "invalid_release_tag") {
			t.Fatalf("expected 400 invalid_release_tag, got %d %s", badTagRec.Code, badTagRec.Body.String())
		}

		// 4. IMDS IP resolution blocked by real netguard SafeRoundTripper -> 502 release_ssrf_blocked.
		ssrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/system/agent-releases/sync", bytes.NewReader([]byte(`{"tag":"v1.4.0"}`)))
		ssrfReq.Header.Set("Authorization", "Bearer "+token)
		ssrfReq.Header.Set("Content-Type", "application/json")
		ssrfRec := httptest.NewRecorder()
		handler.ServeHTTP(ssrfRec, ssrfReq)
		if ssrfRec.Code != http.StatusBadGateway || !strings.Contains(ssrfRec.Body.String(), "release_ssrf_blocked") {
			t.Fatalf("expected 502 release_ssrf_blocked, got %d %s", ssrfRec.Code, ssrfRec.Body.String())
		}
		if strings.Contains(ssrfRec.Body.String(), secretToken) {
			t.Fatal("SECURITY FAILURE: APIS_GITHUB_TOKEN leaked in error response")
		}
	})
}
