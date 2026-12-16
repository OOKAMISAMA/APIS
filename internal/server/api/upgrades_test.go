package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TestSecurityRegression_F12_UpgradesAuthAndOriginCSRF verifies incremental F-12
// security checks for Phase 2 upgrade API endpoints:
//   - Unauthenticated GET /api/v1/upgrades & POST /api/v1/nodes/{id}/upgrade -> 401
//   - Cross-origin Cookie POST /api/v1/nodes/{id}/upgrade & /cancel -> 403
//   - Spoofed X-Forwarded-* from untrusted peer -> 403
//   - Same-origin Cookie or Bearer token reaches upgrade validation cleanly.
func TestSecurityRegression_F12_UpgradesAuthAndOriginCSRF(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	dlDir := t.TempDir()
	writeReleaseBundleForAPI(t, dlDir, "1.2.0", priv)
	cat := releases.NewCatalog(releases.Config{PrimaryDir: dlDir, ReleasePublicKey: pubB64})

	_, handler, st, _, bearerToken, authCookie := newSystemTestServer(t, func(cfg *api.ServerConfig) {
		h, herr := hub.New(cfg.Store, hub.Config{Now: cfg.Now})
		if herr != nil {
			t.Fatalf("hub.New: %v", herr)
		}
		t.Cleanup(func() { _ = h.Close() })
		cfg.Hub = h
		cfg.ReleaseCatalog = cat
	})

	_ = st.Nodes().Create(context.Background(), &store.Node{
		ID:               "node_api_u1",
		Name:             "api-u1",
		SecretHash:       store.HashNodeSecret("sec-u1"),
		Status:           store.NodeStatusOffline,
		ConnectMode:      protocol.ConnectModeDirect,
		AgentVersion:     "1.1.0",
		OSName:           "linux",
		Arch:             "amd64",
		CapabilitiesJSON: `["self_update_v1"]`,
		SelfUpdateJSON:   `{"supported":true,"runtime_mode":"systemd","verify_release_sig":"strict"}`,
	})

	// 1. Unauthenticated requests -> 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/upgrades"},
		{http.MethodGet, "/api/v1/upgrades/upg_1"},
		{http.MethodPost, "/api/v1/nodes/node_api_u1/upgrade"},
		{http.MethodPost, "/api/v1/upgrades/upg_1/cancel"},
		{http.MethodPost, "/api/v1/upgrades/batch"},
		{http.MethodGet, "/api/v1/upgrades/batches/bat_1"},
		{http.MethodPost, "/api/v1/upgrades/batches/bat_1/cancel"},
		{http.MethodPost, "/api/v1/upgrades/batches/bat_1/resume"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Cross-origin Cookie POST on single & batch mutation endpoints -> 403.
	for _, path := range []string{
		"/api/v1/nodes/node_api_u1/upgrade",
		"/api/v1/upgrades/batch",
		"/api/v1/upgrades/batches/bat_1/cancel",
		"/api/v1/upgrades/batches/bat_1/resume",
	} {
		reqEvil := httptest.NewRequest(http.MethodPost, "http://panel.example.com"+path, bytes.NewReader([]byte(`{"node_ids":["node_api_u1"]}`)))
		reqEvil.AddCookie(authCookie)
		reqEvil.Header.Set("Content-Type", "application/json")
		reqEvil.Header.Set("Origin", "https://attacker.example.net")
		reqEvil.RemoteAddr = "198.51.100.10:12345"
		recEvil := httptest.NewRecorder()
		handler.ServeHTTP(recEvil, reqEvil)
		if recEvil.Code != http.StatusForbidden {
			t.Fatalf("cross-origin cookie POST %s = %d, want 403", path, recEvil.Code)
		}
	}

	// 3. Untrusted peer spoofing X-Forwarded-Proto/Host -> 403.
	for _, path := range []string{
		"/api/v1/upgrades/upg_1/cancel",
		"/api/v1/upgrades/batch",
		"/api/v1/upgrades/batches/bat_1/cancel",
		"/api/v1/upgrades/batches/bat_1/resume",
	} {
		reqSpoof := httptest.NewRequest(http.MethodPost, "http://internal.local"+path, bytes.NewReader([]byte(`{"node_ids":["node_api_u1"]}`)))
		reqSpoof.AddCookie(authCookie)
		reqSpoof.Header.Set("Content-Type", "application/json")
		reqSpoof.Header.Set("Origin", "https://spoofed.example.com")
		reqSpoof.Header.Set("X-Forwarded-Proto", "https")
		reqSpoof.Header.Set("X-Forwarded-Host", "spoofed.example.com")
		reqSpoof.RemoteAddr = "203.0.113.9:54321"
		recSpoof := httptest.NewRecorder()
		handler.ServeHTTP(recSpoof, reqSpoof)
		if recSpoof.Code != http.StatusForbidden {
			t.Fatalf("untrusted X-Forwarded spoof %s = %d, want 403", path, recSpoof.Code)
		}
	}

	// 4. Bearer token passes CSRF and hits domain logic (node offline -> 409 node_offline).
	reqBearer := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/node_api_u1/upgrade", bytes.NewReader([]byte(`{}`)))
	reqBearer.Header.Set("Authorization", "Bearer "+bearerToken)
	reqBearer.Header.Set("Content-Type", "application/json")
	recBearer := httptest.NewRecorder()
	handler.ServeHTTP(recBearer, reqBearer)
	if recBearer.Code != http.StatusConflict {
		t.Fatalf("bearer upgrade offline node = %d body=%s, want 409", recBearer.Code, recBearer.Body.String())
	}
	var errBody map[string]any
	if err := json.Unmarshal(recBearer.Body.Bytes(), &errBody); err != nil || errBody["code"] != "node_offline" {
		t.Fatalf("unexpected error body: %s", recBearer.Body.String())
	}

	// 4b. Same-origin Cookie POST /api/v1/upgrades/batch reaches domain validation cleanly with structured node_errors.
	reqBatch := httptest.NewRequest(http.MethodPost, "http://panel.example.com/api/v1/upgrades/batch", bytes.NewReader([]byte(`{"node_ids":["node_api_u1"]}`)))
	reqBatch.AddCookie(authCookie)
	reqBatch.Header.Set("Content-Type", "application/json")
	reqBatch.Header.Set("Origin", "http://panel.example.com")
	reqBatch.RemoteAddr = "127.0.0.1:45678"
	recBatch := httptest.NewRecorder()
	handler.ServeHTTP(recBatch, reqBatch)
	if recBatch.Code != http.StatusConflict {
		t.Fatalf("same-origin batch offline node = %d body=%s, want 409", recBatch.Code, recBatch.Body.String())
	}
	var batchErrBody map[string]any
	if err := json.Unmarshal(recBatch.Body.Bytes(), &batchErrBody); err != nil || batchErrBody["code"] != "node_offline" {
		t.Fatalf("unexpected batch error body: %s", recBatch.Body.String())
	}
	if errs, ok := batchErrBody["node_errors"].([]any); !ok || len(errs) != 1 {
		t.Fatalf("expected structured node_errors in batch response: %s", recBatch.Body.String())
	}

	// 4c. GET /api/v1/upgrades/batches/{batchId} for unknown batch -> 404 batch_not_found.
	reqGetBatch := httptest.NewRequest(http.MethodGet, "/api/v1/upgrades/batches/bat_missing", nil)
	reqGetBatch.Header.Set("Authorization", "Bearer "+bearerToken)
	recGetBatch := httptest.NewRecorder()
	handler.ServeHTTP(recGetBatch, reqGetBatch)
	if recGetBatch.Code != http.StatusNotFound {
		t.Fatalf("GET missing batch = %d body=%s, want 404", recGetBatch.Code, recGetBatch.Body.String())
	}

	// 5. GET /api/v1/upgrades returns empty list cleanly with Bearer auth.
	reqList := httptest.NewRequest(http.MethodGet, "/api/v1/upgrades", nil)
	reqList.Header.Set("Authorization", "Bearer "+bearerToken)
	recList := httptest.NewRecorder()
	handler.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/upgrades = %d, want 200", recList.Code)
	}
}
