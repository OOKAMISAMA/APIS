package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type fakeRevoker struct {
	mu      sync.Mutex
	revoked []string
}

func (f *fakeRevoker) RevokeNode(_ context.Context, nodeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, nodeID)
	return nil
}

func (f *fakeRevoker) RevokedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

func newTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestOnlineRegistration_SingleUse_Expired_Unknown_Missing(t *testing.T) {
	st := newTestStore(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		TokenTTL: 15 * time.Minute,
		Now:      clock,
	})
	if err != nil {
		t.Fatalf("new registration service: %v", err)
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Issue a one-time register token via HTTP.
	resp, err := http.Post(ts.URL+"/api/v1/register-tokens", "application/json", nil)
	if err != nil {
		t.Fatalf("post register-tokens: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	var tokResp api.RegisterTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokResp); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if len(tokResp.RegisterToken) != 64 {
		t.Fatalf("expected 64-char hex token (32 bytes), got len=%d", len(tokResp.RegisterToken))
	}
	if tokResp.TTLSeconds != 900 {
		t.Fatalf("expected 900s ttl, got %d", tokResp.TTLSeconds)
	}

	// 2. Register online with valid token.
	regBody, _ := json.Marshal(api.OnlineRegisterRequest{
		RegisterToken: tokResp.RegisterToken,
		Name:          "app-01",
		OSInfo:        "Ubuntu 24.04",
		Arch:          "amd64",
		InternalIP:    "10.0.0.10",
	})
	regResp, err := http.Post(ts.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("post register: %v", err)
	}
	defer regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 on register, got %d", regResp.StatusCode)
	}
	var out api.OnlineRegisterResponse
	if err := json.NewDecoder(regResp.Body).Decode(&out); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if out.NodeID == "" || out.NodeSecret == "" {
		t.Fatalf("expected non-empty node_id and node_secret, got %+v", out)
	}
	if !strings.HasPrefix(out.NodeSecret, "sec_") || len(strings.TrimPrefix(out.NodeSecret, "sec_")) != 64 {
		t.Fatalf("expected 32-byte random node_secret, got %q", out.NodeSecret)
	}

	// Verify DB stores ONLY SHA-256 hash, never plaintext secret.
	node, err := st.Nodes().GetByID(context.Background(), out.NodeID)
	if err != nil {
		t.Fatalf("get node from db: %v", err)
	}
	if node.SecretHash == out.NodeSecret {
		t.Fatalf("plaintext secret stored in database!")
	}
	if !store.VerifyNodeSecret(out.NodeSecret, node.SecretHash) {
		t.Fatalf("stored secret_hash failed VerifyNodeSecret")
	}
	if node.Name != "app-01" || node.InternalIP != "10.0.0.10" {
		t.Fatalf("unexpected node metadata: %+v", node)
	}

	// 3. Reusing the same token must fail with 401.
	dupResp, err := http.Post(ts.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("post duplicate register: %v", err)
	}
	dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on duplicate token, got %d", dupResp.StatusCode)
	}

	// 4. Unknown token must fail with 401.
	unknownBody, _ := json.Marshal(api.OnlineRegisterRequest{
		RegisterToken: "deadbeef",
		Name:          "bad-node",
	})
	unkResp, err := http.Post(ts.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(unknownBody))
	if err != nil {
		t.Fatalf("post unknown token: %v", err)
	}
	unkResp.Body.Close()
	if unkResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unknown token, got %d", unkResp.StatusCode)
	}

	// 5. Missing token must fail with 400.
	missingBody, _ := json.Marshal(api.OnlineRegisterRequest{Name: "no-token"})
	missResp, err := http.Post(ts.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(missingBody))
	if err != nil {
		t.Fatalf("post missing token: %v", err)
	}
	missResp.Body.Close()
	if missResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing token, got %d", missResp.StatusCode)
	}

	// 6. Expired token must fail with 401.
	tok2, err := svc.IssueRegisterToken(context.Background())
	if err != nil {
		t.Fatalf("issue second token: %v", err)
	}
	advance(15*time.Minute + time.Second)
	expBody, _ := json.Marshal(api.OnlineRegisterRequest{
		RegisterToken: tok2.RegisterToken,
		Name:          "expired-node",
	})
	expResp, err := http.Post(ts.URL+"/api/v1/agent/register", "application/json", bytes.NewReader(expBody))
	if err != nil {
		t.Fatalf("post expired token: %v", err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on expired token, got %d", expResp.StatusCode)
	}
}

func TestOnlineRegistration_ConcurrentTokenRace(t *testing.T) {
	st := newTestStore(t)
	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{})
	if err != nil {
		t.Fatalf("new registration service: %v", err)
	}

	tok, err := svc.IssueRegisterToken(context.Background())
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	const workers = 25
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		usedErrs  atomic.Int32
		startCh   = make(chan struct{})
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			_, regErr := svc.RegisterAgent(context.Background(), api.OnlineRegisterRequest{
				RegisterToken: tok.RegisterToken,
				Name:          "race-node",
			})
			if regErr == nil {
				succeeded.Add(1)
			} else if errors.Is(regErr, api.ErrRegisterTokenUsed) {
				usedErrs.Add(1)
			} else {
				t.Errorf("unexpected error: %v", regErr)
			}
		}()
	}

	close(startCh)
	wg.Wait()

	if succeeded.Load() != 1 {
		t.Fatalf("expected strictly 1 registration to succeed, got %d", succeeded.Load())
	}
	if usedErrs.Load() != workers-1 {
		t.Fatalf("expected %d ErrRegisterTokenUsed errors, got %d", workers-1, usedErrs.Load())
	}
}

func TestOfflineNodeCreation_ConfigYAMLAndRelaySecurity(t *testing.T) {
	st := newTestStore(t)
	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		DefaultServerAddr: "apis.yourdomain.com:443",
		DefaultServerURL:  "wss://apis.yourdomain.com/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("new registration service: %v", err)
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Reject wildcard relay listen_addr (0.0.0.0:9443).
	badRelayBody, _ := json.Marshal(api.OfflineNodeRequest{
		Name:            "bad-gw",
		RelayEnabled:    true,
		RelayListenAddr: "0.0.0.0:9443",
	})
	badResp, err := http.Post(ts.URL+"/api/v1/nodes/offline", "application/json", bytes.NewReader(badRelayBody))
	if err != nil {
		t.Fatalf("post bad relay: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for wildcard relay listen_addr, got %d", badResp.StatusCode)
	}

	// 2. Create a valid relay gateway node (gw-01).
	gwBody, _ := json.Marshal(api.OfflineNodeRequest{
		Name:            "gw-01",
		RelayEnabled:    true,
		RelayListenAddr: "10.0.0.5:9443",
		RelayMaxConns:   64,
		ProxyURL:        "http://10.0.0.2:3128",
	})
	gwResp, err := http.Post(ts.URL+"/api/v1/nodes/offline", "application/json", bytes.NewReader(gwBody))
	if err != nil {
		t.Fatalf("post gw-01: %v", err)
	}
	defer gwResp.Body.Close()
	if gwResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for gw-01, got %d", gwResp.StatusCode)
	}
	var gwOut api.OfflineNodeResponse
	if err := json.NewDecoder(gwResp.Body).Decode(&gwOut); err != nil {
		t.Fatalf("decode gw-01: %v", err)
	}

	for _, want := range []string{
		`addr: "apis.yourdomain.com:443"`,
		`url: "wss://apis.yourdomain.com/api/v1/agent/ws"`,
		`node_id: "` + gwOut.NodeID + `"`,
		`node_secret: "` + gwOut.NodeSecret + `"`,
		`proxy_url: "http://10.0.0.2:3128"`,
		`enabled: true`,
		`listen_addr: "10.0.0.5:9443"`,
		`max_connections: 64`,
	} {
		if !strings.Contains(gwOut.ConfigYAML, want) {
			t.Errorf("gw-01 config.yaml missing %q:\n%s", want, gwOut.ConfigYAML)
		}
	}

	// Verify DB stores hash only.
	gwDB, err := st.Nodes().GetByID(context.Background(), gwOut.NodeID)
	if err != nil {
		t.Fatalf("get gw-01: %v", err)
	}
	if gwDB.SecretHash == gwOut.NodeSecret || !store.VerifyNodeSecret(gwOut.NodeSecret, gwDB.SecretHash) {
		t.Fatalf("gw-01 secret hash invalid")
	}

	// 3. Create an isolated downstream node (db-01) referencing gw-01 (auto-fills relay_via.addr).
	dbOut, err := svc.CreateOfflineNode(context.Background(), api.OfflineNodeRequest{
		Name:           "db-01",
		ViaRelayNodeID: gwOut.NodeID,
	})
	if err != nil {
		t.Fatalf("create db-01: %v", err)
	}
	for _, want := range []string{
		"relay_via:",
		`node_id: "` + gwOut.NodeID + `"`,
		`addr: "10.0.0.5:9443"`,
	} {
		if !strings.Contains(dbOut.ConfigYAML, want) {
			t.Errorf("db-01 config.yaml missing %q:\n%s", want, dbOut.ConfigYAML)
		}
	}
	dbNode, err := st.Nodes().GetByID(context.Background(), dbOut.NodeID)
	if err != nil {
		t.Fatalf("get db-01: %v", err)
	}
	if dbNode.ConnectMode != protocol.ConnectModeRelay || dbNode.ViaRelayNodeID == nil || *dbNode.ViaRelayNodeID != gwOut.NodeID {
		t.Fatalf("unexpected db-01 relay metadata: %+v", dbNode)
	}
}

func TestRevokeNode_HTTPAndHubKick(t *testing.T) {
	st := newTestStore(t)
	revoker := &fakeRevoker{}
	svc, err := api.NewRegistrationService(st, revoker, api.RegisterConfig{
		DefaultServerURL: "wss://apis.example.com/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("new registration service: %v", err)
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	created, err := svc.CreateOfflineNode(context.Background(), api.OfflineNodeRequest{Name: "revoke-me"})
	if err != nil {
		t.Fatalf("create offline node: %v", err)
	}

	// Revoke via HTTP POST /api/v1/nodes/{id}/revoke.
	resp, err := http.Post(ts.URL+"/api/v1/nodes/"+created.NodeID+"/revoke", "application/json", nil)
	if err != nil {
		t.Fatalf("post revoke: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on revoke, got %d", resp.StatusCode)
	}

	node, err := st.Nodes().GetByID(context.Background(), created.NodeID)
	if err != nil {
		t.Fatalf("get revoked node: %v", err)
	}
	if node.SecretHash != hub.RevokedSecretHash {
		t.Fatalf("expected secret_hash=%q, got %q", hub.RevokedSecretHash, node.SecretHash)
	}
	if store.VerifyNodeSecret(created.NodeSecret, node.SecretHash) {
		t.Fatalf("revoked secret must not verify")
	}
	revoked := revoker.RevokedIDs()
	if len(revoked) != 1 || revoked[0] != created.NodeID {
		t.Fatalf("expected hub revoker called with %q, got %v", created.NodeID, revoked)
	}

	// Revoking non-existent node returns 404.
	notFoundResp, err := http.Post(ts.URL+"/api/v1/nodes/node_does_not_exist/revoke", "application/json", nil)
	if err != nil {
		t.Fatalf("post revoke missing: %v", err)
	}
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown node revoke, got %d", notFoundResp.StatusCode)
	}
}

func TestOfflineNodeCreation_TransportSchemePolicy(t *testing.T) {
	st := newTestStore(t)
	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{})
	if err != nil {
		t.Fatalf("new registration service: %v", err)
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Default policy must reject plaintext ws:// and http:// server URLs.
	for _, badURL := range []string{
		"ws://127.0.0.1:8080/api/v1/agent/ws",
		"http://127.0.0.1:8080/api/v1/agent/ws",
	} {
		if _, err := svc.CreateOfflineNode(context.Background(), api.OfflineNodeRequest{
			Name:      "insecure-node",
			ServerURL: badURL,
		}); !errors.Is(err, api.ErrInsecureServerURL) {
			t.Fatalf("CreateOfflineNode(%q) err = %v, want api.ErrInsecureServerURL", badURL, err)
		}

		body, _ := json.Marshal(api.OfflineNodeRequest{
			Name:      "insecure-http-node",
			ServerURL: badURL,
		})
		resp, err := http.Post(ts.URL+"/api/v1/nodes/offline", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST /api/v1/nodes/offline(%q): %v", badURL, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /api/v1/nodes/offline(%q) status = %d, want 400", badURL, resp.StatusCode)
		}
	}

	// Secure wss:// and https:// derive port 443 by default.
	for _, secureURL := range []string{
		"wss://apis.example.com/api/v1/agent/ws",
		"https://apis.example.com/api/v1/agent/ws",
	} {
		out, err := svc.CreateOfflineNode(context.Background(), api.OfflineNodeRequest{
			Name:      "secure-node",
			ServerURL: secureURL,
		})
		if err != nil {
			t.Fatalf("CreateOfflineNode(%q): %v", secureURL, err)
		}
		if !strings.Contains(out.ConfigYAML, `addr: "apis.example.com:443"`) {
			t.Fatalf("expected derived addr apis.example.com:443 for %q, got:\n%s", secureURL, out.ConfigYAML)
		}
	}

	// Explicit opt-in allows plaintext ws:// and derives port 80 when unspecified.
	insecureSvc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		AllowInsecureTransport: true,
	})
	if err != nil {
		t.Fatalf("new insecure registration service: %v", err)
	}
	out, err := insecureSvc.CreateOfflineNode(context.Background(), api.OfflineNodeRequest{
		Name:      "dev-ws-node",
		ServerURL: "ws://127.0.0.1/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("CreateOfflineNode with AllowInsecureTransport=true: %v", err)
	}
	if !strings.Contains(out.ConfigYAML, `addr: "127.0.0.1:80"`) {
		t.Fatalf("expected derived addr 127.0.0.1:80, got:\n%s", out.ConfigYAML)
	}
}

func TestRegistration_PinsServerPublicKeysOnlineAndOffline(t *testing.T) {
	st := newTestStore(t)

	genPub := func() string {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		b64, err := protocol.EncodeServerPublicKey(pub)
		if err != nil {
			t.Fatalf("EncodeServerPublicKey: %v", err)
		}
		return b64
	}
	pub1 := genPub()
	pub2 := genPub()
	pub3 := genPub()

	// More than 2 public keys must fail closed.
	if _, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		ServerPublicKeys: []string{pub1, pub2, pub3},
	}); !errors.Is(err, protocol.ErrTooManyPublicKeys) {
		t.Fatalf("expected ErrTooManyPublicKeys for 3 keys, got %v", err)
	}

	// Malformed public key must fail closed.
	if _, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		ServerPublicKeys: []string{"invalid-key"},
	}); !errors.Is(err, protocol.ErrInvalidPublicKey) {
		t.Fatalf("expected ErrInvalidPublicKey for malformed key, got %v", err)
	}

	// Dual public key rotation pinning on online register & offline config.yaml.
	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		ServerPublicKeys: []string{pub1, pub2},
	})
	if err != nil {
		t.Fatalf("NewRegistrationService(2 keys): %v", err)
	}

	tok, err := svc.IssueRegisterToken(context.Background())
	if err != nil {
		t.Fatalf("IssueRegisterToken: %v", err)
	}
	onlineOut, err := svc.RegisterAgent(context.Background(), api.OnlineRegisterRequest{
		RegisterToken: tok.RegisterToken,
		Name:          "pinned-online-01",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	if onlineOut.ServerPublicKey != pub1 {
		t.Fatalf("online ServerPublicKey = %q, want %q", onlineOut.ServerPublicKey, pub1)
	}
	if len(onlineOut.ServerPublicKeys) != 2 || onlineOut.ServerPublicKeys[0] != pub1 || onlineOut.ServerPublicKeys[1] != pub2 {
		t.Fatalf("online ServerPublicKeys = %v, want [%s, %s]", onlineOut.ServerPublicKeys, pub1, pub2)
	}

	offlineOut, err := svc.CreateOfflineNode(context.Background(), api.OfflineNodeRequest{
		Name:      "pinned-offline-01",
		ServerURL: "wss://apis.example.com/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("CreateOfflineNode: %v", err)
	}
	wantBlock := "  server_public_key:\n    - \"" + pub1 + "\"\n    - \"" + pub2 + "\"\n"
	if !strings.Contains(offlineOut.ConfigYAML, wantBlock) {
		t.Fatalf("offline config_yaml missing expected auth.server_public_key block:\n%s", offlineOut.ConfigYAML)
	}
}

func TestOfflineNodeCreation_AgentServerURLFallbackPriority(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		DefaultServerAddr: "env.example.com:443",
		DefaultServerURL:  "wss://env.example.com/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("NewRegistrationService: %v", err)
	}

	// 1. Without persisted agent_server_url, falls back to RegisterConfig env defaults.
	outEnv, err := svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{Name: "env-fallback"})
	if err != nil {
		t.Fatalf("CreateOfflineNode(env fallback): %v", err)
	}
	if !strings.Contains(outEnv.ConfigYAML, `addr: "env.example.com:443"`) ||
		!strings.Contains(outEnv.ConfigYAML, `url: "wss://env.example.com/api/v1/agent/ws"`) {
		t.Fatalf("expected env fallback endpoints, got:\n%s", outEnv.ConfigYAML)
	}

	// 2. Persisted agent_server_url takes precedence over RegisterConfig env defaults.
	encoded, _ := json.Marshal("https://agent.custom.example:8443")
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAgentServerURL,
		ValueJSON: string(encoded),
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("persist agent_server_url: %v", err)
	}
	outSaved, err := svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{Name: "saved-default"})
	if err != nil {
		t.Fatalf("CreateOfflineNode(saved default): %v", err)
	}
	if !strings.Contains(outSaved.ConfigYAML, `addr: "agent.custom.example:8443"`) ||
		!strings.Contains(outSaved.ConfigYAML, `url: "wss://agent.custom.example:8443/api/v1/agent/ws"`) {
		t.Fatalf("expected persisted agent_server_url endpoints, got:\n%s", outSaved.ConfigYAML)
	}

	// 3. Explicit request ServerURL/ServerAddr still overrides persisted agent_server_url.
	outExplicit, err := svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{
		Name:       "explicit-override",
		ServerAddr: "override.example.com:9443",
		ServerURL:  "wss://override.example.com:9443/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("CreateOfflineNode(explicit): %v", err)
	}
	if !strings.Contains(outExplicit.ConfigYAML, `addr: "override.example.com:9443"`) ||
		!strings.Contains(outExplicit.ConfigYAML, `url: "wss://override.example.com:9443/api/v1/agent/ws"`) {
		t.Fatalf("expected explicit endpoints, got:\n%s", outExplicit.ConfigYAML)
	}

	// 4. Clearing persisted agent_server_url reverts back to env defaults.
	emptyEncoded, _ := json.Marshal("")
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAgentServerURL,
		ValueJSON: string(emptyEncoded),
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("clear agent_server_url: %v", err)
	}
	outReverted, err := svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{Name: "reverted-env"})
	if err != nil {
		t.Fatalf("CreateOfflineNode(reverted): %v", err)
	}
	if !strings.Contains(outReverted.ConfigYAML, `addr: "env.example.com:443"`) ||
		!strings.Contains(outReverted.ConfigYAML, `url: "wss://env.example.com/api/v1/agent/ws"`) {
		t.Fatalf("expected reverted env defaults, got:\n%s", outReverted.ConfigYAML)
	}
}

func TestRelayValidation_StrictIPNoTokenBurnAndMaxConnsBounds(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	svc, err := api.NewRegistrationService(st, nil, api.RegisterConfig{
		DefaultServerAddr: "10.0.0.5:8443",
		DefaultServerURL:  "wss://10.0.0.5:8443/api/v1/agent/ws",
	})
	if err != nil {
		t.Fatalf("NewRegistrationService: %v", err)
	}

	// 1. Online registration rejects invalid/public/mapped-wildcard/port-0 relay_listen_addr
	//    STRICTLY BEFORE consuming the one-time register_token.
	tokResp, err := svc.IssueRegisterToken(ctx)
	if err != nil {
		t.Fatalf("IssueRegisterToken: %v", err)
	}

	invalidAddrs := []string{
		"0.0.0.0:9443",
		"[::]:9443",
		"[::ffff:0.0.0.0]:9443",
		"8.8.8.8:9443",
		"[::ffff:8.8.8.8]:9443",
		"gw.local:9443",
		"10.0.0.10:0",
		"10.0.0.10:09443",
		"224.0.0.1:9443",
		"10.0.0.10:9443\n",
	}
	for _, bad := range invalidAddrs {
		_, regErr := svc.RegisterAgent(ctx, api.OnlineRegisterRequest{
			RegisterToken:   tokResp.RegisterToken,
			Name:            "gw-bad",
			RelayListenAddr: bad,
		})
		if !errors.Is(regErr, api.ErrInvalidRelayListen) {
			t.Fatalf("RegisterAgent(%q) err = %v, want ErrInvalidRelayListen", bad, regErr)
		}
	}

	// Same token must still be unconsumed and succeed with a valid internal IP:port.
	okReg, err := svc.RegisterAgent(ctx, api.OnlineRegisterRequest{
		RegisterToken:   tokResp.RegisterToken,
		Name:            "gw-good",
		RelayListenAddr: "10.0.1.10:9443",
	})
	if err != nil {
		t.Fatalf("RegisterAgent with valid relay addr after rejected attempts failed (token burned?): %v", err)
	}
	gotNode, err := st.Nodes().GetByID(ctx, okReg.NodeID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if gotNode.RelayListenAddr != "10.0.1.10:9443" {
		t.Fatalf("persisted RelayListenAddr = %q, want 10.0.1.10:9443", gotNode.RelayListenAddr)
	}

	// 2. Offline node creation rejects self-loop and out-of-range relay_max_connections.
	_, err = svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{
		Name:            "gw-self-loop",
		RelayEnabled:    true,
		RelayListenAddr: "10.0.0.5:8443",
	})
	if !errors.Is(err, api.ErrInvalidRelayListen) {
		t.Fatalf("CreateOfflineNode(self-loop) err = %v, want ErrInvalidRelayListen", err)
	}

	for _, badMax := range []int{-1, 1025} {
		_, err = svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{
			Name:            "gw-bad-max",
			RelayEnabled:    true,
			RelayListenAddr: "10.0.1.11:9443",
			RelayMaxConns:   badMax,
		})
		if !errors.Is(err, api.ErrInvalidRequest) {
			t.Fatalf("CreateOfflineNode(max=%d) err = %v, want ErrInvalidRequest", badMax, err)
		}
	}

	// Valid boundary max_connections = 1024 and IPv6 link-local with %zone succeed.
	validOut, err := svc.CreateOfflineNode(ctx, api.OfflineNodeRequest{
		Name:            "gw-v6-zone",
		RelayEnabled:    true,
		RelayListenAddr: "[fe80::1%eth0]:9443",
		RelayMaxConns:   1024,
	})
	if err != nil {
		t.Fatalf("CreateOfflineNode(valid IPv6 zone, 1024): %v", err)
	}
	if !strings.Contains(validOut.ConfigYAML, `listen_addr: "[fe80::1%eth0]:9443"`) ||
		!strings.Contains(validOut.ConfigYAML, "max_connections: 1024") {
		t.Fatalf("unexpected offline config YAML:\n%s", validOut.ConfigYAML)
	}
}
