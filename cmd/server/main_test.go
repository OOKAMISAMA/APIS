package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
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
	for _, p := range []string{"/downloads/apis.db", "/downloads/.master.key", "/downloads/..%2F..%2Fetc%2Fpasswd"} {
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
