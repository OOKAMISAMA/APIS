package hub_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func signHubGET(t *testing.T, nodeID, secret, urlPath string, now time.Time) http.Header {
	t.Helper()
	key, err := protocol.DeriveAuthKey(secret)
	if err != nil {
		t.Fatalf("DeriveAuthKey: %v", err)
	}
	nonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("GenerateNonceHex: %v", err)
	}
	tsStr := strconv.FormatInt(now.UnixMilli(), 10)
	sig := protocol.ComputeHTTPRequestSignature(key, http.MethodGet, urlPath, nodeID, tsStr, nonce, nil)
	h := make(http.Header)
	h.Set(protocol.HeaderNodeID, nodeID)
	h.Set(protocol.HeaderTimestamp, tsStr)
	h.Set(protocol.HeaderNonce, nonce)
	h.Set(protocol.HeaderSignature, sig)
	return h
}

func writeSignedBundleForHub(t *testing.T, dir, version string, payload []byte) (string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	binPath := filepath.Join(dir, "apis-agent-linux-amd64")
	if err := os.WriteFile(binPath, payload, 0o644); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	sum := sha256.Sum256(payload)
	binSHA := hex.EncodeToString(sum[:])

	manifest := releases.AgentManifest{
		SchemaVersion: 1,
		Version:       version,
		Assets: []releases.ManifestAsset{
			{OS: "linux", Arch: "amd64", Filename: "apis-agent-linux-amd64", SizeBytes: int64(len(payload)), SHA256: binSHA},
		},
	}
	manifestRaw, _ := json.Marshal(manifest)
	_ = os.WriteFile(filepath.Join(dir, releases.ManifestFilename), manifestRaw, 0o644)
	mSum := sha256.Sum256(manifestRaw)
	sums := fmt.Sprintf("%s  apis-agent-linux-amd64\n%s  %s\n", binSHA, hex.EncodeToString(mSum[:]), releases.ManifestFilename)
	_ = os.WriteFile(filepath.Join(dir, releases.SumsFilename), []byte(sums), 0o644)
	sig := ed25519.Sign(priv, []byte(sums))
	_ = os.WriteFile(filepath.Join(dir, releases.SumsSigFilename), []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644)

	return base64.StdEncoding.EncodeToString(pub), binSHA
}

// TestSecurityRegression_F13_UpgradeDownloadIDORAndTOCTOU verifies F-13 on the
// Hub binary download endpoint:
//  1. Unauthenticated / query-string smuggling requests are rejected;
//  2. Node B attempting to download Node A's upgradeId receives 404 (anti-IDOR);
//  3. Node A downloads verified binary cleanly with exact Content-Length & headers;
//  4. If the on-disk asset is replaced mid-flight (TOCTOU), Hub returns 409 {"code":"asset_changed"}.
func TestSecurityRegression_F13_UpgradeDownloadIDORAndTOCTOU(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	for _, n := range []*store.Node{
		{ID: "node_a", Name: "A", SecretHash: store.HashNodeSecret("secret-a"), Status: store.NodeStatusOnline},
		{ID: "node_b", Name: "B", SecretHash: store.HashNodeSecret("secret-b"), Status: store.NodeStatusOnline},
	} {
		if err := st.Nodes().Create(ctx, n); err != nil {
			t.Fatalf("create node %s: %v", n.ID, err)
		}
	}

	dlDir := t.TempDir()
	binPayload := bytes.Repeat([]byte("APIS-BINARY-1.2.0-"), 256)
	pubB64, binSHA := writeSignedBundleForHub(t, dlDir, "1.2.0", binPayload)
	cat := releases.NewCatalog(releases.Config{
		PrimaryDir:       dlDir,
		ReleasePublicKey: pubB64,
	})
	if !cat.Current().Ready {
		t.Fatalf("catalog not ready: %+v", cat.Current().Warnings)
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	h, err := hub.New(st, hub.Config{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer h.Close()

	h.SetUpgradeCallbacks(hub.UpgradeCallbacks{
		ReleaseCatalog: cat,
		DownloadAuthorizer: func(_ context.Context, nodeID, upgradeID string) (*hub.UpgradeDownloadAuthorization, error) {
			if upgradeID != "upg_for_a" || nodeID != "node_a" {
				return nil, hub.ErrUpgradeNotFound
			}
			return &hub.UpgradeDownloadAuthorization{
				UpgradeID:    upgradeID,
				NodeID:       "node_a",
				TargetOS:     "linux",
				TargetArch:   "amd64",
				TargetSHA256: binSHA,
				FileSize:     int64(len(binPayload)),
			}, nil
		},
	})

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dlPath := "/api/v1/agent/upgrades/upg_for_a/binary"

	// 1. Unauthenticated request -> 401.
	resp, err := http.Get(srv.URL + dlPath)
	if err != nil {
		t.Fatalf("unauth GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET status = %d, want 401", resp.StatusCode)
	}

	// 2. Query string smuggling -> 400.
	reqQ, _ := http.NewRequest(http.MethodGet, srv.URL+dlPath+"?x=1", nil)
	reqQ.Header = signHubGET(t, "node_a", "secret-a", dlPath, now)
	respQ, err := http.DefaultClient.Do(reqQ)
	if err != nil {
		t.Fatalf("query GET: %v", err)
	}
	_ = respQ.Body.Close()
	if respQ.StatusCode != http.StatusBadRequest {
		t.Fatalf("query GET status = %d, want 400", respQ.StatusCode)
	}

	// 3. Anti-IDOR: Node B with valid HMAC tries to download Node A's upgradeId -> 404.
	reqIDOR, _ := http.NewRequest(http.MethodGet, srv.URL+dlPath, nil)
	reqIDOR.Header = signHubGET(t, "node_b", "secret-b", dlPath, now)
	respIDOR, err := http.DefaultClient.Do(reqIDOR)
	if err != nil {
		t.Fatalf("IDOR GET: %v", err)
	}
	_ = respIDOR.Body.Close()
	if respIDOR.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-node IDOR status = %d, want 404", respIDOR.StatusCode)
	}

	// 4. Legitimate download by Node A -> 200 with exact bytes & headers.
	reqOK, _ := http.NewRequest(http.MethodGet, srv.URL+dlPath, nil)
	reqOK.Header = signHubGET(t, "node_a", "secret-a", dlPath, now)
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatalf("valid GET: %v", err)
	}
	gotBody, _ := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("valid GET status = %d, want 200", respOK.StatusCode)
	}
	if !bytes.Equal(gotBody, binPayload) {
		t.Fatalf("downloaded payload mismatch: got %d bytes, want %d", len(gotBody), len(binPayload))
	}
	if respOK.Header.Get("X-Content-Type-Options") != "nosniff" || respOK.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing security headers: %+v", respOK.Header)
	}

	// 5. TOCTOU: replace binary on disk after dispatch -> 409 {"code":"asset_changed"}.
	mutated := append([]byte(nil), binPayload...)
	mutated[0] ^= 0xff
	if err := os.WriteFile(filepath.Join(dlDir, "apis-agent-linux-amd64"), mutated, 0o644); err != nil {
		t.Fatalf("mutate binary on disk: %v", err)
	}
	reqTOCTOU, _ := http.NewRequest(http.MethodGet, srv.URL+dlPath, nil)
	reqTOCTOU.Header = signHubGET(t, "node_a", "secret-a", dlPath, now)
	respTOCTOU, err := http.DefaultClient.Do(reqTOCTOU)
	if err != nil {
		t.Fatalf("TOCTOU GET: %v", err)
	}
	bodyTOCTOU, _ := io.ReadAll(respTOCTOU.Body)
	_ = respTOCTOU.Body.Close()
	if respTOCTOU.StatusCode != http.StatusConflict {
		t.Fatalf("TOCTOU status = %d body=%s, want 409", respTOCTOU.StatusCode, string(bodyTOCTOU))
	}
	var errJSON struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(bodyTOCTOU, &errJSON); err != nil || errJSON.Code != "asset_changed" {
		t.Fatalf("TOCTOU response body = %s, want code=asset_changed", string(bodyTOCTOU))
	}
}
