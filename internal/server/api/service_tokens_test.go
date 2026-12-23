package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type serviceTokenTestHarness struct {
	server     *Server
	store      *store.SQLiteStore
	handler    http.Handler
	adminToken string
	mu         sync.Mutex
	now        time.Time
}

func newServiceTokenTestHarness(t *testing.T, opts ...func(*ServerConfig)) *serviceTokenTestHarness {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	h := &serviceTokenTestHarness{
		store: st,
		now:   time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
	}

	cfg := ServerConfig{
		Store:     st,
		JWTSecret: []byte("test-jwt-secret-32-bytes-minimum!!"),
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
		Attachments: AttachmentConfig{
			DisableBackgroundGC: true,
		},
	}
	for _, fn := range opts {
		fn(&cfg)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewServer: %v", err)
	}

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	// Mount dummy External Agent Domain endpoints to test auth middleware and route isolation.
	echoExt := func(w http.ResponseWriter, r *http.Request) {
		tok, ok := ServiceTokenFromContext(r.Context())
		if !ok {
			writeAPIError(w, http.StatusInternalServerError, "missing service token in context")
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"token_id":    tok.ID,
			"actor_label": tok.ActorLabel,
			"client_ip":   ServiceTokenClientIPFromContext(r.Context()),
			"path":        r.URL.Path,
		})
	}
	mux.HandleFunc("POST /api/v1/mcp", echoExt)
	mux.HandleFunc("GET /api/v1/external/nodes", echoExt)
	mux.HandleFunc("POST /api/v1/external/executions/readonly", echoExt)
	// Dummy Web Admin external-approvals route to verify hyphenated path stays in Web Admin Domain.
	mux.HandleFunc("GET /api/v1/external-approvals", func(w http.ResponseWriter, r *http.Request) {
		writeAPIJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	h.server = srv
	h.handler = srv.AuthMiddleware(mux)

	tok, _, err := srv.auth.issueToken()
	if err != nil {
		_ = srv.Close()
		_ = st.Close()
		t.Fatalf("issue admin token: %v", err)
	}
	h.adminToken = tok

	t.Cleanup(func() {
		_ = srv.Close()
		_ = st.Close()
	})
	return h
}

func (h *serviceTokenTestHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func (h *serviceTokenTestHarness) currentNow() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *serviceTokenTestHarness) seedNode(t *testing.T, id, name string) {
	t.Helper()
	if err := h.store.Nodes().Create(context.Background(), &store.Node{
		ID:         id,
		Name:       name,
		SecretHash: store.HashNodeSecret("secret-" + id),
		Status:     store.NodeStatusOnline,
		CreatedAt:  h.currentNow(),
	}); err != nil {
		t.Fatalf("seed node %s: %v", id, err)
	}
}

func (h *serviceTokenTestHarness) doJSON(method, target string, body any, headers map[string]string, remoteAddr string) *httptest.ResponseRecorder {
	var rBody *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rBody = bytes.NewReader(raw)
	} else {
		rBody = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, rBody)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	} else {
		req.RemoteAddr = "127.0.0.1:40000"
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *serviceTokenTestHarness) createTokenViaAPI(t *testing.T, payload map[string]any) CreateServiceTokenResponse {
	t.Helper()
	rec := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens", payload, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/settings/service-tokens status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode create service token resp: %v", err)
	}
	return resp
}

func TestServiceTokenManagementAPICreateListRevoke(t *testing.T) {
	h := newServiceTokenTestHarness(t)
	h.seedNode(t, "node_1", "Web-1")
	h.seedNode(t, "node_2", "DB-1")

	// Persist agent_server_url to verify safe mcp_endpoint derivation.
	encodedURL, _ := json.Marshal("https://apis.example.com:8443")
	if err := h.store.Settings().Set(context.Background(), &store.Setting{
		Key:       store.SettingKeyAgentServerURL,
		ValueJSON: string(encodedURL),
		UpdatedAt: h.currentNow(),
	}); err != nil {
		t.Fatalf("set agent_server_url: %v", err)
	}

	created := h.createTokenViaAPI(t, map[string]any{
		"name":               "DSH Prod Agent",
		"actor_label":        "dsh:prod/ops_1.0",
		"node_scope_ids":     []string{"node_2", "node_1", "node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose", "audit:read"},
		"allowed_cidrs":      "10.0.0.5/8, ::ffff:127.0.0.1/128",
		"expires_in_days":    45,
	})

	if !strings.HasPrefix(created.Token.ID, store.ServiceTokenIDPrefix) {
		t.Fatalf("token ID %q missing st_ prefix", created.Token.ID)
	}
	if !strings.HasPrefix(created.RawToken, "apis_st_") || len(created.RawToken) != 51 {
		t.Fatalf("raw_token = %q (len=%d), want apis_st_ + 43 chars (51 total)", created.RawToken, len(created.RawToken))
	}
	if created.Token.TokenPrefix != created.RawToken[:14] {
		t.Fatalf("token_prefix = %q, want %q", created.Token.TokenPrefix, created.RawToken[:14])
	}
	if created.MCPEndpoint != "https://apis.example.com:8443/api/v1/mcp" {
		t.Fatalf("mcp_endpoint = %q, want https://apis.example.com:8443/api/v1/mcp", created.MCPEndpoint)
	}
	if len(created.Token.NodeScopeIDs) != 2 || created.Token.NodeScopeIDs[0] != "node_1" || created.Token.NodeScopeIDs[1] != "node_2" {
		t.Fatalf("node_scope_ids = %v, want [node_1 node_2]", created.Token.NodeScopeIDs)
	}
	if len(created.Token.AllowedCIDRs) != 2 || created.Token.AllowedCIDRs[0] != "10.0.0.0/8" || created.Token.AllowedCIDRs[1] != "127.0.0.1/32" {
		t.Fatalf("allowed_cidrs = %v, want [10.0.0.0/8 127.0.0.1/32]", created.Token.AllowedCIDRs)
	}
	if created.Token.CreatedBy != "admin" || created.Token.Status != "active" {
		t.Fatalf("created_by=%q status=%q", created.Token.CreatedBy, created.Token.Status)
	}

	// List must return complete display DTO and NEVER leak raw token or SHA-256 hash.
	listRec := h.doJSON(http.MethodGet, "/api/v1/settings/service-tokens", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET list status = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	rawBody := listRec.Body.String()
	if strings.Contains(rawBody, created.RawToken) {
		t.Fatalf("list response leaked raw_token!")
	}
	if strings.Contains(rawBody, store.HashServiceToken(created.RawToken)) {
		t.Fatalf("list response leaked token_hash!")
	}
	var listResp ServiceTokenListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list resp: %v", err)
	}
	if len(listResp.Tokens) != 1 {
		t.Fatalf("expected 1 token in list, got %d", len(listResp.Tokens))
	}
	dto := listResp.Tokens[0]
	if dto.TokenPrefix != created.RawToken[:14] || len(dto.NodeScopeIDs) != 2 || len(dto.Capabilities) != 3 || len(dto.AllowedCIDRs) != 2 || dto.CreatedBy != "admin" {
		t.Fatalf("incomplete list DTO: %+v", dto)
	}

	// Seed a pending external execution for this token, then revoke via API.
	exp := h.currentNow().Add(10 * time.Minute)
	if err := h.store.ExternalExecutions().Create(context.Background(), &store.ExternalExecution{
		ID:                "ext_pending_revoke",
		OriginKind:        store.ExternalOriginMCP,
		ServiceTokenID:    created.Token.ID,
		ActorLabel:        created.Token.ActorLabel,
		ToolName:          store.ExternalToolExecMutate,
		NodeID:            "node_1",
		Command:           "systemctl restart nginx",
		CommandSHA256:     "sha",
		RiskLevel:         store.RiskLevelL2,
		ApprovalMode:      store.ExternalApprovalModeAPISOOB,
		Status:            store.ExternalExecStatusPendingApproval,
		ApprovalExpiresAt: &exp,
		CreatedAt:         h.currentNow(),
	}); err != nil {
		t.Fatalf("seed pending external execution: %v", err)
	}

	revRec := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens/"+created.Token.ID+"/revoke", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, body = %s", revRec.Code, revRec.Body.String())
	}
	var revResp RevokeServiceTokenResponse
	_ = json.Unmarshal(revRec.Body.Bytes(), &revResp)
	if !revResp.Revoked || revResp.CanceledPendingApprovals != 1 {
		t.Fatalf("revoke resp = %+v, want canceled=1", revResp)
	}

	// Idempotent second revoke returns 200 with canceled=0.
	revRec2 := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens/"+created.Token.ID+"/revoke", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if revRec2.Code != http.StatusOK {
		t.Fatalf("second revoke status = %d", revRec2.Code)
	}
	var revResp2 RevokeServiceTokenResponse
	_ = json.Unmarshal(revRec2.Body.Bytes(), &revResp2)
	if revResp2.CanceledPendingApprovals != 0 {
		t.Fatalf("second revoke canceled = %d, want 0", revResp2.CanceledPendingApprovals)
	}

	// Revoking non-existent token returns 404.
	missRec := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens/st_does_not_exist/revoke", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("revoke missing status = %d, want 404", missRec.Code)
	}

	// No DELETE endpoint exists for service tokens (405 or 404).
	delRec := h.doJSON(http.MethodDelete, "/api/v1/settings/service-tokens/"+created.Token.ID, nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if delRec.Code != http.StatusNotFound && delRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE service token status = %d, want 404/405", delRec.Code)
	}
}

func TestServiceTokenCreateValidationMatrix(t *testing.T) {
	h := newServiceTokenTestHarness(t)
	h.seedNode(t, "node_1", "Node 1")

	badCases := []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "empty name",
			payload: map[string]any{"name": "   ", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}},
		},
		{
			name:    "name exceeds 64 runes",
			payload: map[string]any{"name": strings.Repeat("a", 65), "actor_label": "dsh", "node_scope_ids": []string{"node_1"}},
		},
		{
			name:    "invalid actor_label with space",
			payload: map[string]any{"name": "ok", "actor_label": "dsh bad", "node_scope_ids": []string{"node_1"}},
		},
		{
			name:    "invalid actor_label with script chars",
			payload: map[string]any{"name": "ok", "actor_label": "dsh<script>", "node_scope_ids": []string{"node_1"}},
		},
		{
			name:    "empty node_scope_ids",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{}},
		},
		{
			name:    "nonexistent node in node_scope_ids",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1", "node_missing"}},
		},
		{
			name:    "L3 risk level rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "max_risk_level": "L3"},
		},
		{
			name:    "L1 with client_delegated rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "max_risk_level": "L1", "l2_approval_policy": "client_delegated"},
		},
		{
			name:    "empty capabilities rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "capabilities": []string{}},
		},
		{
			name:    "privileged exec:approve capability rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "capabilities": []string{"nodes:read", "exec:approve"}},
		},
		{
			name:    "privileged settings:write capability rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "capabilities": []string{"settings:write"}},
		},
		{
			name:    "bare IP without CIDR prefix rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "allowed_cidrs": []string{"127.0.0.1"}},
		},
		{
			name:    "invalid CIDR rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "allowed_cidrs": "10.0.0.0/33"},
		},
		{
			name:    "apis_oob expires_in_days 0 rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "expires_in_days": 0},
		},
		{
			name:    "apis_oob expires_in_days 366 rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "expires_in_days": 366},
		},
		{
			name:    "client_delegated expires_in_days 31 rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "max_risk_level": "L2", "l2_approval_policy": "client_delegated", "expires_in_days": 31},
		},
		{
			name:    "unknown field rejected",
			payload: map[string]any{"name": "ok", "actor_label": "dsh", "node_scope_ids": []string{"node_1"}, "is_admin": true},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens", tc.payload, map[string]string{
				"Authorization": "Bearer " + h.adminToken,
			}, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("case %q status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Verify defaults: apis_oob defaults to L1, 30 days; client_delegated defaults to 7 days.
	defOOB := h.createTokenViaAPI(t, map[string]any{
		"name":           "Default OOB",
		"actor_label":    "dsh",
		"node_scope_ids": []string{"node_1"},
	})
	if defOOB.Token.MaxRiskLevel != store.RiskLevelL1 || defOOB.Token.L2ApprovalPolicy != store.L2ApprovalPolicyAPISOOB {
		t.Fatalf("unexpected defaults: %+v", defOOB.Token)
	}
	if diff := defOOB.Token.ExpiresAt.Sub(defOOB.Token.CreatedAt); diff != 30*24*time.Hour {
		t.Fatalf("default apis_oob TTL = %v, want 30d", diff)
	}

	defDel := h.createTokenViaAPI(t, map[string]any{
		"name":               "Default Delegated",
		"actor_label":        "dsh",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "client_delegated",
	})
	if diff := defDel.Token.ExpiresAt.Sub(defDel.Token.CreatedAt); diff != 7*24*time.Hour {
		t.Fatalf("default client_delegated TTL = %v, want 7d", diff)
	}
}

func TestServiceTokenAuthAndCIDRIncludingIPv4MappedIPv6(t *testing.T) {
	h := newServiceTokenTestHarness(t, func(cfg *ServerConfig) {
		cfg.TrustProxyHeaders = true
		cfg.TrustedProxyCIDRs = []string{"127.0.0.1/32"}
	})
	h.seedNode(t, "node_1", "Node 1")

	created := h.createTokenViaAPI(t, map[string]any{
		"name":           "CIDR Token",
		"actor_label":    "dsh:cidr",
		"node_scope_ids": []string{"node_1"},
		"allowed_cidrs":  []string{"127.0.0.1/32", "10.20.0.0/16", "2001:db8::/32"},
	})

	// 1. IPv4-mapped IPv6 remote address ::ffff:127.0.0.1 MUST match 127.0.0.1/32 via Unmap().
	rec := h.doJSON(http.MethodPost, "/api/v1/mcp", map[string]any{"jsonrpc": "2.0"}, map[string]string{
		"Authorization": "  bearer   " + created.RawToken + "  ",
	}, "[::ffff:127.0.0.1]:54321")
	if rec.Code != http.StatusOK {
		t.Fatalf("IPv4-mapped IPv6 against 127.0.0.1/32 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}

	// 2. Trusted proxy X-Forwarded-For inside 10.20.0.0/16 is allowed.
	recProxy := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization":   "Bearer " + created.RawToken,
		"X-Forwarded-For": "10.20.4.5",
	}, "127.0.0.1:41000")
	if recProxy.Code != http.StatusOK {
		t.Fatalf("trusted proxy XFF status = %d, body = %s", recProxy.Code, recProxy.Body.String())
	}

	// 3. Untrusted proxy spoofing X-Forwarded-For is ignored -> 403 SERVICE_TOKEN_CIDR_DENIED.
	recSpoof := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization":   "Bearer " + created.RawToken,
		"X-Forwarded-For": "10.20.4.5",
	}, "198.51.100.9:41000")
	if recSpoof.Code != http.StatusForbidden || !strings.Contains(recSpoof.Body.String(), errCodeServiceTokenCIDRDenied) {
		t.Fatalf("untrusted proxy spoof status = %d, body = %s", recSpoof.Code, recSpoof.Body.String())
	}

	// 4. Native IPv6 CIDR match and deny.
	recV6OK := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "[2001:db8::42]:50000")
	if recV6OK.Code != http.StatusOK {
		t.Fatalf("IPv6 allowed status = %d, body = %s", recV6OK.Code, recV6OK.Body.String())
	}
	recV6Deny := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "[2001:db9::1]:50000")
	if recV6Deny.Code != http.StatusForbidden {
		t.Fatalf("IPv6 denied status = %d, want 403", recV6Deny.Code)
	}

	// 5. Expired token -> 401 SERVICE_TOKEN_EXPIRED.
	h.advance(31 * 24 * time.Hour)
	recExp := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "127.0.0.1:42000")
	if recExp.Code != http.StatusUnauthorized || !strings.Contains(recExp.Body.String(), errCodeServiceTokenExpired) {
		t.Fatalf("expired token status = %d, body = %s", recExp.Code, recExp.Body.String())
	}

	// 6. Revoked token -> 401 SERVICE_TOKEN_REVOKED.
	h.advance(-31 * 24 * time.Hour)
	if _, err := h.store.ServiceTokens().Revoke(context.Background(), created.Token.ID, h.currentNow()); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	recRev := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "127.0.0.1:42000")
	if recRev.Code != http.StatusUnauthorized || !strings.Contains(recRev.Body.String(), errCodeServiceTokenRevoked) {
		t.Fatalf("revoked token status = %d, body = %s", recRev.Code, recRev.Body.String())
	}
}

func TestServiceTokenRateLimitingCIDRLockoutAndSweep(t *testing.T) {
	h := newServiceTokenTestHarness(t, func(cfg *ServerConfig) {
		cfg.ServiceTokenRateLimitMax = 3
		cfg.ServiceTokenRateLimitWindow = time.Minute
		cfg.ServiceTokenRateLimitLockout = 5 * time.Minute
	})
	h.seedNode(t, "node_1", "Node 1")

	created := h.createTokenViaAPI(t, map[string]any{
		"name":           "CIDR RL Token",
		"actor_label":    "dsh",
		"node_scope_ids": []string{"node_1"},
		"allowed_cidrs":  []string{"10.0.0.0/8"},
	})

	attackerIP := "203.0.113.55:12345"

	// 2 invalid tokens + 1 CIDR denied = 3 failures -> trips lockout!
	for i := 0; i < 2; i++ {
		rec := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
			"Authorization": "Bearer apis_st_invalid_token_12345678901234567890123",
		}, attackerIP)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("invalid attempt %d status = %d, want 401", i, rec.Code)
		}
	}

	// 3rd failure is SERVICE_TOKEN_CIDR_DENIED (must count toward IP token bucket!)
	recCIDR := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, attackerIP)
	if recCIDR.Code != http.StatusForbidden || !strings.Contains(recCIDR.Body.String(), errCodeServiceTokenCIDRDenied) {
		t.Fatalf("CIDR denied status = %d, body = %s", recCIDR.Code, recCIDR.Body.String())
	}

	// 4th request from same IP must now be locked out with 429 + Retry-After!
	recLocked := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, attackerIP)
	if recLocked.Code != http.StatusTooManyRequests || !strings.Contains(recLocked.Body.String(), errCodeServiceTokenRateLimited) {
		t.Fatalf("locked request status = %d, body = %s", recLocked.Code, recLocked.Body.String())
	}
	if recLocked.Header().Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429")
	}

	// Another IP is unaffected.
	recOther := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "10.0.0.2:12345")
	if recOther.Code != http.StatusOK {
		t.Fatalf("other IP status = %d, want 200", recOther.Code)
	}

	// Advance past 5m lockout -> attacker IP unlocks (back to 403 CIDR check instead of 429).
	h.advance(5*time.Minute + time.Second)
	recAfterLockout := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, attackerIP)
	if recAfterLockout.Code != http.StatusForbidden {
		t.Fatalf("after lockout status = %d, want 403", recAfterLockout.Code)
	}

	// Advance past idleTTL and run sweep -> bucket evicted cleanly.
	h.advance(15 * time.Minute)
	h.server.serviceTokenAuth.sweep(h.currentNow())
	if cnt := h.server.serviceTokenAuth.limiter.bucketCount(); cnt != 0 {
		t.Fatalf("bucketCount after idle sweep = %d, want 0", cnt)
	}
}

func TestServiceTokenAsyncLastUsedThrottle(t *testing.T) {
	h := newServiceTokenTestHarness(t)
	h.seedNode(t, "node_1", "Node 1")

	created := h.createTokenViaAPI(t, map[string]any{
		"name":           "Touch Token",
		"actor_label":    "dsh",
		"node_scope_ids": []string{"node_1"},
	})

	// First request triggers async TouchLastUsed.
	t0 := h.currentNow()
	rec1 := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "192.0.2.10:40001")
	if rec1.Code != http.StatusOK {
		t.Fatalf("req1 status = %d", rec1.Code)
	}
	h.server.serviceTokenAuth.wg.Wait()

	tok1, err := h.store.ServiceTokens().GetByID(context.Background(), created.Token.ID)
	if err != nil || tok1.LastUsedAt == nil || !tok1.LastUsedAt.Equal(t0) || tok1.LastUsedIP != "192.0.2.10" {
		t.Fatalf("after req1 tok = (%v, %q), want (%v, 192.0.2.10)", tok1.LastUsedAt, tok1.LastUsedIP, t0)
	}

	// Request 30s later (<= 60s) must be throttled and NOT write to DB.
	h.advance(30 * time.Second)
	rec2 := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + created.RawToken,
	}, "192.0.2.20:40002")
	if rec2.Code != http.StatusOK {
		t.Fatalf("req2 status = %d", rec2.Code)
	}
	h.server.serviceTokenAuth.wg.Wait()

	tok2, _ := h.store.ServiceTokens().GetByID(context.Background(), created.Token.ID)
	if tok2.LastUsedIP != "192.0.2.10" || !tok2.LastUsedAt.Equal(t0) {
		t.Fatalf("expected throttled touch within 60s, got (%v, %q)", tok2.LastUsedAt, tok2.LastUsedIP)
	}

	// Request >60s after t0 updates DB.
	h.advance(31 * time.Second)
	t2 := h.currentNow()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
				"Authorization": "Bearer " + created.RawToken,
			}, "192.0.2.30:40003")
			if r.Code != http.StatusOK {
				t.Errorf("concurrent req status = %d", r.Code)
			}
		}()
	}
	wg.Wait()
	h.server.serviceTokenAuth.wg.Wait()

	tok3, _ := h.store.ServiceTokens().GetByID(context.Background(), created.Token.ID)
	if tok3.LastUsedIP != "192.0.2.30" || !tok3.LastUsedAt.Equal(t2) {
		t.Fatalf("after >60s touch got (%v, %q), want (%v, 192.0.2.30)", tok3.LastUsedAt, tok3.LastUsedIP, t2)
	}
}

func TestRouteDomainIsolationPathNormalizationMIMEAndMultiAuth(t *testing.T) {
	h := newServiceTokenTestHarness(t)
	h.seedNode(t, "node_1", "Node 1")

	created := h.createTokenViaAPI(t, map[string]any{
		"name":           "SoD Token",
		"actor_label":    "dsh:sod",
		"node_scope_ids": []string{"node_1"},
	})

	// 1. Web Admin Domain hard-rejects Service Tokens (403 SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE)
	// including case-insensitive Bearer / prefix + whitespace.
	adminRoutes := []struct {
		method string
		path   string
		auth   string
	}{
		{http.MethodGet, "/api/v1/nodes", "Bearer " + created.RawToken},
		{http.MethodGet, "/api/v1/sessions", "  bearer   " + created.RawToken + " "},
		{http.MethodGet, "/api/v1/settings", "BEARER " + strings.ToUpper("apis_st_") + created.RawToken[8:]},
		{http.MethodGet, "/api/v1/settings/service-tokens", "Bearer " + created.RawToken},
		{http.MethodPost, "/api/v1/settings/service-tokens/" + created.Token.ID + "/revoke", "Bearer " + created.RawToken},
		{http.MethodGet, "/api/v1/approvals", "Bearer " + created.RawToken},
		{http.MethodGet, "/api/v1/external-approvals", "Bearer " + created.RawToken},
		{http.MethodGet, "/api/v1/audit", "Bearer " + created.RawToken},
		{http.MethodGet, "/api/v1/auth/me", "Bearer " + created.RawToken},
	}
	for _, tc := range adminRoutes {
		rec := h.doJSON(tc.method, tc.path, nil, map[string]string{
			"Authorization": tc.auth,
		}, "")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeServiceTokenForbiddenOnAdminRoute) {
			t.Fatalf("service token on %s %s = (%d, %s), want 403 %s", tc.method, tc.path, rec.Code, rec.Body.String(), errCodeServiceTokenForbiddenOnAdminRoute)
		}
	}

	// 2. External Agent Domain rejects Web Admin Cookie, Web Admin Bearer JWT, and unauthenticated requests.
	for _, extPath := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/mcp"},
		{http.MethodGet, "/api/v1/external/nodes"},
	} {
		// Web Admin JWT -> 403
		recJWT := h.doJSON(extPath.method, extPath.path, nil, map[string]string{
			"Authorization": "Bearer " + h.adminToken,
		}, "")
		if recJWT.Code != http.StatusForbidden || !strings.Contains(recJWT.Body.String(), errCodeWebSessionForbiddenOnExternalRoute) {
			t.Fatalf("admin JWT on %s %s = (%d, %s), want 403 %s", extPath.method, extPath.path, recJWT.Code, recJWT.Body.String(), errCodeWebSessionForbiddenOnExternalRoute)
		}
		if recJWT.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("expected Cache-Control: no-store on %s", extPath.path)
		}

		// Web Admin Cookie -> 403
		reqCookie := httptest.NewRequest(extPath.method, extPath.path, nil)
		reqCookie.RemoteAddr = "127.0.0.1:43000"
		reqCookie.AddCookie(&http.Cookie{Name: authCookieName, Value: h.adminToken})
		recCookie := httptest.NewRecorder()
		h.handler.ServeHTTP(recCookie, reqCookie)
		if recCookie.Code != http.StatusForbidden || !strings.Contains(recCookie.Body.String(), errCodeWebSessionForbiddenOnExternalRoute) {
			t.Fatalf("admin cookie on %s %s = (%d, %s), want 403 %s", extPath.method, extPath.path, recCookie.Code, recCookie.Body.String(), errCodeWebSessionForbiddenOnExternalRoute)
		}

		// Unauthenticated -> 401
		recAnon := h.doJSON(extPath.method, extPath.path, nil, nil, "")
		if recAnon.Code != http.StatusUnauthorized || !strings.Contains(recAnon.Body.String(), errCodeServiceTokenRequired) {
			t.Fatalf("anon on %s %s = (%d, %s), want 401 %s", extPath.method, extPath.path, recAnon.Code, recAnon.Body.String(), errCodeServiceTokenRequired)
		}
	}

	// 3. Path confusion attacks (.. segments and repeated // slashes) -> 400 INVALID_REQUEST_PATH.
	malformedPaths := []string{
		"/api/v1/mcp/../nodes",
		"/api/v1/external/../settings/service-tokens",
		"/api/v1//nodes",
		"//api/v1/nodes",
		"/api/v1/external/%2e%2e/nodes",
	}
	for _, badPath := range malformedPaths {
		req := httptest.NewRequest(http.MethodGet, "http://example.local"+badPath, nil)
		req.RemoteAddr = "127.0.0.1:44000"
		req.Header.Set("Authorization", "Bearer "+created.RawToken)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errCodeInvalidRequestPath) {
			t.Fatalf("malformed path %q = (%d, %s), want 400 %s", badPath, rec.Code, rec.Body.String(), errCodeInvalidRequestPath)
		}
	}

	// 4. R-06 simple MIME check applies to External Agent Domain mutations too (415).
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0"}`))
		req.RemoteAddr = "127.0.0.1:45000"
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Authorization", "Bearer "+created.RawToken)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("simple MIME %q on /api/v1/mcp = (%d, %s), want 415", ct, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("expected Cache-Control: no-store on external 415")
		}
	}

	// 5. Multiple Authorization headers rejected with 400 MULTIPLE_AUTHORIZATION_HEADERS.
	for _, target := range []string{"/api/v1/nodes", "/api/v1/mcp"} {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{}`))
		req.RemoteAddr = "127.0.0.1:46000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Add("Authorization", "Bearer "+h.adminToken)
		req.Header.Add("Authorization", "Bearer "+created.RawToken)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errCodeMultipleAuthorizationHeaders) {
			t.Fatalf("multi Authorization on %s = (%d, %s), want 400 %s", target, rec.Code, rec.Body.String(), errCodeMultipleAuthorizationHeaders)
		}
	}
}
