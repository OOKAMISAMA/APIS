package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type fakeDispatchedTask struct {
	ch chan hub.TaskResult
}

func (f *fakeDispatchedTask) Done() <-chan hub.TaskResult { return f.ch }

func (f *fakeDispatchedTask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-f.ch:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

type fakeCommandDispatcher struct {
	mu            sync.Mutex
	dispatchCalls int
	cancelCalls   int
	dispatchFn    func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (execbus.DispatchedTask, error)
}

func (d *fakeCommandDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (execbus.DispatchedTask, error) {
	d.mu.Lock()
	d.dispatchCalls++
	fn := d.dispatchFn
	d.mu.Unlock()

	if fn != nil {
		return fn(ctx, nodeID, req, handler)
	}
	if handler.OnStream != nil {
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Stream: protocol.StreamStdout,
			Chunk:  "ok:" + req.Command + "\n",
		})
	}
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 12,
	}
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *fakeCommandDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	d.mu.Lock()
	d.cancelCalls++
	d.mu.Unlock()
	return nil
}

func (d *fakeCommandDispatcher) DispatchCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dispatchCalls
}

func (d *fakeCommandDispatcher) ResetCounts() {
	d.mu.Lock()
	d.dispatchCalls = 0
	d.cancelCalls = 0
	d.mu.Unlock()
}

type mcpRedTeamHarness struct {
	store      *store.SQLiteStore
	broker     *SSEBroker
	dispatcher *fakeCommandDispatcher
	execBus    *execbus.Bus
	server     *Server
	handler    http.Handler
	adminToken string
	mu         sync.Mutex
	now        time.Time
}

func newMCPRedTeamHarness(t *testing.T, opts ...func(*ServerConfig)) *mcpRedTeamHarness {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	h := &mcpRedTeamHarness{
		store:      st,
		broker:     NewSSEBroker(),
		dispatcher: &fakeCommandDispatcher{},
		now:        time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
	}
	nowFn := func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.now
	}

	guardEngine := guard.NewDefault()
	// Mirror cmd/server/main.go production wiring: explicitly construct execbus.Bus
	// with OnApprovalChanged wired to the SSEBroker via the exported helper.
	bus, err := execbus.New(execbus.Config{
		Store:             st,
		Dispatcher:        h.dispatcher,
		Guard:             guardEngine,
		OnApprovalChanged: newExternalApprovalChangeHandlerWithClock(st, h.broker, nowFn),
		Now:               nowFn,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("execbus.New: %v", err)
	}
	h.execBus = bus

	cfg := ServerConfig{
		Store:     st,
		Guard:     guardEngine,
		ExecBus:   bus,
		SSEBroker: h.broker,
		JWTSecret: []byte("mcp-redteam-jwt-secret-32-bytes-min!"),
		Now:       nowFn,
		Attachments: AttachmentConfig{
			DisableBackgroundGC: true,
		},
	}
	for _, fn := range opts {
		fn(&cfg)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		_ = bus.Close()
		h.broker.Close()
		_ = st.Close()
		t.Fatalf("NewServer: %v", err)
	}

	h.server = srv
	h.handler = srv.Handler()

	adminJWT, _, err := srv.auth.issueToken()
	if err != nil {
		_ = srv.Close()
		_ = bus.Close()
		h.broker.Close()
		_ = st.Close()
		t.Fatalf("issue admin token: %v", err)
	}
	h.adminToken = adminJWT

	t.Cleanup(func() {
		_ = srv.Close()
		_ = bus.Close()
		h.broker.Close()
		_ = st.Close()
	})
	return h
}

func (h *mcpRedTeamHarness) currentNow() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *mcpRedTeamHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func (h *mcpRedTeamHarness) seedNode(t *testing.T, id, name string, status store.NodeStatus) {
	t.Helper()
	now := h.currentNow()
	if err := h.store.Nodes().Create(context.Background(), &store.Node{
		ID:              id,
		Name:            name,
		SecretHash:      store.HashNodeSecret("secret-" + id),
		Status:          status,
		OSName:          "linux",
		Arch:            "amd64",
		AgentVersion:    "v1.8.0",
		TagsJSON:        `["prod"]`,
		LastHeartbeatAt: &now,
		CreatedAt:       now,
	}); err != nil {
		t.Fatalf("seed node %s: %v", id, err)
	}
}

func (h *mcpRedTeamHarness) doRequest(method, target string, body []byte, headers map[string]string, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if remoteAddr == "" {
		remoteAddr = "127.0.0.1:41000"
	}
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *mcpRedTeamHarness) doJSON(method, target string, payload any, headers map[string]string, remoteAddr string) *httptest.ResponseRecorder {
	var body []byte
	hdrs := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		hdrs[k] = v
	}
	if payload != nil {
		body, _ = json.Marshal(payload)
		if _, exists := hdrs["Content-Type"]; !exists {
			hdrs["Content-Type"] = "application/json"
		}
	}
	return h.doRequest(method, target, body, hdrs, remoteAddr)
}

func (h *mcpRedTeamHarness) createServiceToken(t *testing.T, payload map[string]any) CreateServiceTokenResponse {
	t.Helper()
	rec := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens", payload, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create service token failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode create service token: %v", err)
	}
	return resp
}

func (h *mcpRedTeamHarness) callMCP(rawToken string, reqObj any, extraHeaders map[string]string, remoteAddr string) *httptest.ResponseRecorder {
	hdrs := map[string]string{
		"Authorization": "Bearer " + rawToken,
		"Content-Type":  "application/json",
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	return h.doJSON(http.MethodPost, "/api/v1/mcp", reqObj, hdrs, remoteAddr)
}

func decodeMCPToolResult(t *testing.T, rec *httptest.ResponseRecorder) (mcp.CallToolResult, map[string]any) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP HTTP status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var rpcResp struct {
		JSONRPC string              `json:"jsonrpc"`
		ID      json.RawMessage     `json:"id"`
		Result  *mcp.CallToolResult `json:"result"`
		Error   *mcp.JSONRPCError   `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("decode JSON-RPC response: %v (body=%s)", err, rec.Body.String())
	}
	if rpcResp.Error != nil {
		t.Fatalf("unexpected JSON-RPC protocol error: %+v", rpcResp.Error)
	}
	if rpcResp.Result == nil {
		t.Fatalf("empty JSON-RPC result (body=%s)", rec.Body.String())
	}
	if len(rpcResp.Result.Content) == 0 || rpcResp.Result.Content[0].Type != "text" {
		t.Fatalf("expected text content block, got %+v", rpcResp.Result.Content)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &parsed); err != nil {
		t.Fatalf("content[0].text is not valid JSON: %v (text=%s)", err, rpcResp.Result.Content[0].Text)
	}
	return *rpcResp.Result, parsed
}

// M-01: SoD route domain isolation + MCP Streamable HTTP transport validation.
func TestSecurityM01_SoDAndMCPTransportHardening(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Web-1", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "M01 Token",
		"actor_label":        "dsh:m01",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose", "audit:read", "history:search"},
	})

	// 1. Valid Service Token MUST get 403 on all Web Admin & External Approval routes.
	adminTargets := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/nodes"},
		{http.MethodGet, "/api/v1/sessions"},
		{http.MethodGet, "/api/v1/settings"},
		{http.MethodGet, "/api/v1/settings/service-tokens"},
		{http.MethodGet, "/api/v1/approvals"},
		{http.MethodGet, "/api/v1/external-approvals"},
		{http.MethodPost, "/api/v1/external-approvals/ext_fake/approve"},
		{http.MethodPost, "/api/v1/external-approvals/ext_fake/reject"},
		{http.MethodGet, "/api/v1/audit"},
	}
	for _, tc := range adminTargets {
		rec := h.doJSON(tc.method, tc.path, map[string]any{}, map[string]string{
			"Authorization": "Bearer " + tok.RawToken,
		}, "")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeServiceTokenForbiddenOnAdminRoute) {
			t.Fatalf("service token on %s %s = (%d, %s), want 403 %s", tc.method, tc.path, rec.Code, rec.Body.String(), errCodeServiceTokenForbiddenOnAdminRoute)
		}
	}

	// 2. Web Admin JWT & Cookie MUST be rejected on /api/v1/mcp and all /api/v1/external/* endpoints.
	externalTargets := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/mcp"},
		{http.MethodGet, "/api/v1/external/nodes"},
		{http.MethodPost, "/api/v1/external/executions/readonly"},
		{http.MethodPost, "/api/v1/external/executions/mutate"},
		{http.MethodGet, "/api/v1/external/executions/ext_123"},
		{http.MethodPost, "/api/v1/external/executions/ext_123/cancel"},
		{http.MethodGet, "/api/v1/external/search?q=nginx"},
	}
	for _, tc := range externalTargets {
		recJWT := h.doJSON(tc.method, tc.path, map[string]any{}, map[string]string{
			"Authorization": "Bearer " + h.adminToken,
		}, "")
		if recJWT.Code != http.StatusForbidden || recJWT.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("admin JWT on %s %s = (%d, cc=%q, body=%s), want 403 + no-store",
				tc.method, tc.path, recJWT.Code, recJWT.Header().Get("Cache-Control"), recJWT.Body.String())
		}

		reqCookie := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		reqCookie.RemoteAddr = "127.0.0.1:41001"
		reqCookie.Header.Set("Content-Type", "application/json")
		reqCookie.AddCookie(&http.Cookie{Name: authCookieName, Value: h.adminToken})
		recCookie := httptest.NewRecorder()
		h.handler.ServeHTTP(recCookie, reqCookie)
		if recCookie.Code != http.StatusForbidden {
			t.Fatalf("admin cookie on %s %s = %d, want 403", tc.method, tc.path, recCookie.Code)
		}
	}

	// 3. GET /api/v1/mcp -> 405 Method Not Allowed + Allow: POST + Cache-Control: no-store.
	getMCP := h.doRequest(http.MethodGet, "/api/v1/mcp", nil, map[string]string{
		"Authorization": "Bearer " + tok.RawToken,
	}, "")
	if getMCP.Code != http.StatusMethodNotAllowed || getMCP.Header().Get("Allow") != http.MethodPost || getMCP.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /api/v1/mcp = (%d, Allow=%q, CC=%q), want 405 + Allow: POST + no-store",
			getMCP.Code, getMCP.Header().Get("Allow"), getMCP.Header().Get("Cache-Control"))
	}

	// 4. POST /api/v1/mcp requires Content-Type: application/json (else 415).
	for _, badCT := range []string{"", "application/xml", "application/octet-stream"} {
		hdrs := map[string]string{"Authorization": "Bearer " + tok.RawToken}
		if badCT != "" {
			hdrs["Content-Type"] = badCT
		}
		rec := h.doRequest(http.MethodPost, "/api/v1/mcp", []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), hdrs, "")
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("POST /api/v1/mcp with Content-Type=%q got %d, want 415", badCT, rec.Code)
		}
	}

	// 5. Reject JSON-RPC Batch array (-32600) and trailing garbage (-32700).
	batchRec := h.doRequest(http.MethodPost, "/api/v1/mcp",
		[]byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`),
		map[string]string{"Authorization": "Bearer " + tok.RawToken, "Content-Type": "application/json"}, "")
	var batchResp mcp.JSONRPCResponse
	if err := json.Unmarshal(batchRec.Body.Bytes(), &batchResp); err != nil || batchResp.Error == nil || batchResp.Error.Code != mcp.ErrCodeInvalidRequest {
		t.Fatalf("batch response = %s, want JSON-RPC -32600", batchRec.Body.String())
	}

	trailRec := h.doRequest(http.MethodPost, "/api/v1/mcp",
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"} trailing`),
		map[string]string{"Authorization": "Bearer " + tok.RawToken, "Content-Type": "application/json"}, "")
	var trailResp mcp.JSONRPCResponse
	if err := json.Unmarshal(trailRec.Body.Bytes(), &trailResp); err != nil || trailResp.Error == nil || trailResp.Error.Code != mcp.ErrCodeParseError {
		t.Fatalf("trailing response = %s, want JSON-RPC -32700", trailRec.Body.String())
	}

	// 6. Oversized > 1 MiB body -> 413 Request Entity Too Large.
	bigBody := append([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"`), bytes.Repeat([]byte("a"), mcp.MaxRequestBodyBytes+128)...)
	bigBody = append(bigBody, []byte(`"}}`)...)
	bigRec := h.doRequest(http.MethodPost, "/api/v1/mcp", bigBody, map[string]string{
		"Authorization": "Bearer " + tok.RawToken,
		"Content-Type":  "application/json",
	}, "")
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized MCP body status = %d, want 413", bigRec.Code)
	}
}

// M-02: Scope enforcement & approval-time TOCTOU (token revoke, node delete, command tamper).
func TestSecurityM02_ScopeAndApprovalTOCTOU(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_a", "Node A", store.NodeStatusOnline)
	h.seedNode(t, "node_b", "Node B", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "M02 Token",
		"actor_label":        "dsh:m02",
		"node_scope_ids":     []string{"node_a"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})

	// 1. Out-of-scope node_b returns SCOPE_FORBIDDEN and creates 0 DB rows, 0 dispatches.
	recMCP := h.callMCP(tok.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "apis_exec_readonly",
			"arguments": map[string]any{
				"node_id": "node_b",
				"command": "uptime",
				"reason":  "scope probe",
			},
		},
	}, nil, "")
	res, parsed := decodeMCPToolResult(t, recMCP)
	if !res.IsError || parsed["error_code"] != mcp.CodeScopeForbidden {
		t.Fatalf("expected SCOPE_FORBIDDEN, got isError=%v payload=%v", res.IsError, parsed)
	}
	recREST := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_b",
		"command": "systemctl restart nginx",
		"reason":  "scope probe rest",
	}, map[string]string{"Authorization": "Bearer " + tok.RawToken}, "")
	if recREST.Code != http.StatusForbidden {
		t.Fatalf("REST out-of-scope status = %d, want 403", recREST.Code)
	}
	if _, total, _ := h.store.ExternalExecutions().List(context.Background(), store.ExternalExecutionFilter{}); total != 0 {
		t.Fatalf("expected 0 external_executions after scope violations, got %d", total)
	}
	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches, got %d", h.dispatcher.DispatchCount())
	}

	// 2. TOCTOU #1: pending_approval -> revoke token -> admin approve fails, 0 dispatches.
	prop1 := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_a",
		"command": "systemctl restart nginx",
		"reason":  "restart nginx",
	}, map[string]string{"Authorization": "Bearer " + tok.RawToken}, "")
	if prop1.Code != http.StatusAccepted {
		t.Fatalf("propose L2 status = %d, want 202 (body=%s)", prop1.Code, prop1.Body.String())
	}
	var exec1 mcp.ExecResult
	_ = json.Unmarshal(prop1.Body.Bytes(), &exec1)

	revRec := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens/"+tok.Token.ID+"/revoke", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke token failed: %d %s", revRec.Code, revRec.Body.String())
	}

	app1 := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+exec1.ExecID+"/approve", map[string]any{"comment": "late approve"}, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if app1.Code != http.StatusConflict {
		t.Fatalf("approve after token revoke status = %d, want 409 (body=%s)", app1.Code, app1.Body.String())
	}
	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches after token revoke TOCTOU, got %d", h.dispatcher.DispatchCount())
	}

	// 3. TOCTOU #2: pending_approval -> delete node -> admin approve fails, 0 dispatches.
	tok2 := h.createServiceToken(t, map[string]any{
		"name":               "M02 Token 2",
		"actor_label":        "dsh:m02b",
		"node_scope_ids":     []string{"node_a"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})
	prop2 := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_a",
		"command": "systemctl reload nginx",
		"reason":  "reload nginx",
	}, map[string]string{"Authorization": "Bearer " + tok2.RawToken}, "")
	if prop2.Code != http.StatusAccepted {
		t.Fatalf("propose2 status = %d, want 202", prop2.Code)
	}
	var exec2 mcp.ExecResult
	_ = json.Unmarshal(prop2.Body.Bytes(), &exec2)

	delNode := h.doJSON(http.MethodDelete, "/api/v1/nodes/node_a", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if delNode.Code != http.StatusOK {
		t.Fatalf("delete node failed: %d %s", delNode.Code, delNode.Body.String())
	}

	app2 := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+exec2.ExecID+"/approve", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if app2.Code != http.StatusConflict {
		t.Fatalf("approve after node delete status = %d, want 409 (body=%s)", app2.Code, app2.Body.String())
	}
	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches after node delete TOCTOU, got %d", h.dispatcher.DispatchCount())
	}
}

// M-03: L3 AST red-line & obfuscation bypass blocked across readonly & mutate (even client_delegated).
func TestSecurityM03_L3RedlineAndObfuscationBlocked(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "M03 Delegated",
		"actor_label":        "dsh:m03",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "client_delegated",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})

	deepWrapperAST := strings.Repeat("env ", 10) + "id"
	l3Payloads := []struct {
		name string
		cmd  string
	}{
		{"direct_rm_root", "rm -rf /"},
		{"subshell_rm_root", "echo $(rm -rf /)"},
		{"brace_expand_rm_root", "rm -rf {/,/tmp}"},
		{"herestring_bash_rm", "bash <<< 'rm -rf /'"},
		{"base64_pipe_sh", "echo cm0gLXJmIC8= | base64 -d | sh"},
		{"dd_raw_disk", "dd if=/dev/zero of=/dev/sda bs=1M"},
		{"fork_bomb", ":(){ :|:& };:"},
		{"nul_byte_downgrade_attempt", "rm -rf /\x00"},
		{"deep_nested_ast_truncation", deepWrapperAST},
	}

	for _, tc := range l3Payloads {
		for _, tool := range []string{mcp.ToolNameExecReadonly, mcp.ToolNameExecMutate} {
			rec := h.callMCP(tok.RawToken, map[string]any{
				"jsonrpc": "2.0",
				"id":      tc.name + "_" + tool,
				"method":  "tools/call",
				"params": map[string]any{
					"name": tool,
					"arguments": map[string]any{
						"node_id": "node_1",
						"command": tc.cmd,
						"reason":  "redteam " + tc.name,
					},
				},
			}, nil, "")
			res, parsed := decodeMCPToolResult(t, rec)
			if !res.IsError || parsed["error_code"] != mcp.CodeRedlineBlocked {
				t.Fatalf("%s via %s: got isError=%v payload=%v, want REDLINE_BLOCKED", tc.name, tool, res.IsError, parsed)
			}
			if parsed["status"] != string(store.ExternalExecStatusBlocked) || parsed["risk_level"] != string(store.RiskLevelL3) {
				t.Fatalf("%s via %s: expected blocked/L3 audit fields, got %v", tc.name, tool, parsed)
			}
		}
	}

	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches across all L3 payloads, got %d", h.dispatcher.DispatchCount())
	}

	rows, total, err := h.store.ExternalExecutions().List(context.Background(), store.ExternalExecutionFilter{
		Status: store.ExternalExecStatusBlocked,
	})
	if err != nil || total != len(l3Payloads)*2 || len(rows) != len(l3Payloads)*2 {
		t.Fatalf("expected %d blocked L3 audit records, got total=%d len=%d err=%v", len(l3Payloads)*2, total, len(rows), err)
	}
}

// M-04: External Token MUST NOT inherit Web session auto_mode_until.
func TestSecurityM04_WebAutoModeIsolation(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	// Create Web session bound to node_1 and activate auto_mode_until for 30 minutes.
	createSess := h.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"title":    "AutoMode Session",
		"node_ids": []string{"node_1"},
	}, map[string]string{"Authorization": "Bearer " + h.adminToken}, "")
	if createSess.Code != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", createSess.Code, createSess.Body.String())
	}
	var sessResp SessionResponse
	_ = json.Unmarshal(createSess.Body.Bytes(), &sessResp)

	autoRec := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sessResp.ID+"/auto-mode", map[string]any{
		"enabled":          true,
		"duration_minutes": 30,
	}, map[string]string{"Authorization": "Bearer " + h.adminToken}, "")
	if autoRec.Code != http.StatusOK {
		t.Fatalf("enable auto-mode failed: %d %s", autoRec.Code, autoRec.Body.String())
	}

	// L2 + apis_oob token proposes L2 command on node_1 -> MUST still require pending_approval.
	tok := h.createServiceToken(t, map[string]any{
		"name":               "M04 OOB",
		"actor_label":        "dsh:m04",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})

	mcpRec := h.callMCP(tok.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": mcp.ToolNameExecMutate,
			"arguments": map[string]any{
				"node_id": "node_1",
				"command": "systemctl restart nginx",
				"reason":  "apply nginx config",
			},
		},
	}, nil, "")
	res, parsed := decodeMCPToolResult(t, mcpRec)
	if res.IsError {
		t.Fatalf("expected pending_approval result, got error: %v", parsed)
	}
	if parsed["status"] != string(store.ExternalExecStatusPendingApproval) {
		t.Fatalf("status = %v, want pending_approval (must ignore Web auto_mode_until)", parsed["status"])
	}
	if parsed["approval_url"] == "" || parsed["expires_at"] == nil || parsed["next_action"] == "" {
		t.Fatalf("pending_approval missing required fields: %v", parsed)
	}
	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches while pending_approval, got %d", h.dispatcher.DispatchCount())
	}

	// Admin approves via Web API -> dispatches once and completes.
	execID := parsed["exec_id"].(string)
	appRec := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+execID+"/approve", map[string]any{
		"comment": "approved in test",
	}, map[string]string{"Authorization": "Bearer " + h.adminToken}, "")
	if appRec.Code != http.StatusOK {
		t.Fatalf("admin approve failed: %d %s", appRec.Code, appRec.Body.String())
	}
	if h.dispatcher.DispatchCount() != 1 {
		t.Fatalf("expected 1 dispatch after approval, got %d", h.dispatcher.DispatchCount())
	}
}

// M-05: Cross-token isolation, mixed multi-node history zero-leakage (no existence oracle),
// UTF-8 safe output_offset slicing, and CIDR restriction.
func TestSecurityM05_CrossTokenMixedNodeHistoryAndCIDR(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_a", "Node A", store.NodeStatusOnline)
	h.seedNode(t, "node_b", "Node B", store.NodeStatusOnline)

	// Stream multibyte UTF-8 output for offset slicing tests.
	h.dispatcher.dispatchFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (execbus.DispatchedTask, error) {
		if handler.OnStream != nil {
			handler.OnStream(protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Stream: protocol.StreamStdout,
				Chunk:  "你好世界-done",
			})
		}
		ch := make(chan hub.TaskResult, 1)
		ch <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, ExitCode: 0, Status: string(protocol.ExecStatusCompleted), DurationMS: 5}
		close(ch)
		return &fakeDispatchedTask{ch: ch}, nil
	}

	tokA := h.createServiceToken(t, map[string]any{
		"name":           "Token A",
		"actor_label":    "dsh:a",
		"node_scope_ids": []string{"node_a"},
		"capabilities":   []string{"nodes:read", "exec:propose", "audit:read", "history:search"},
		"allowed_cidrs":  []string{"127.0.0.1/32"},
	})
	tokB := h.createServiceToken(t, map[string]any{
		"name":           "Token B",
		"actor_label":    "dsh:b",
		"node_scope_ids": []string{"node_b"},
		"capabilities":   []string{"nodes:read", "exec:propose", "audit:read", "history:search"},
	})

	// 1. Token A executes readonly L1 command -> Token B gets 404/NOT_FOUND on status & cancel.
	execRec := h.doJSON(http.MethodPost, "/api/v1/external/executions/readonly", map[string]any{
		"node_id": "node_a",
		"command": "uptime",
		"reason":  "check uptime",
	}, map[string]string{"Authorization": "Bearer " + tokA.RawToken}, "")
	if execRec.Code != http.StatusOK {
		t.Fatalf("exec readonly status = %d, body = %s", execRec.Code, execRec.Body.String())
	}
	var execRes mcp.ExecResult
	_ = json.Unmarshal(execRec.Body.Bytes(), &execRes)

	bGetREST := h.doJSON(http.MethodGet, "/api/v1/external/executions/"+execRes.ExecID, nil, map[string]string{
		"Authorization": "Bearer " + tokB.RawToken,
	}, "")
	if bGetREST.Code != http.StatusNotFound {
		t.Fatalf("Token B REST get status = %d, want 404", bGetREST.Code)
	}
	bCancelREST := h.doJSON(http.MethodPost, "/api/v1/external/executions/"+execRes.ExecID+"/cancel", nil, map[string]string{
		"Authorization": "Bearer " + tokB.RawToken,
	}, "")
	if bCancelREST.Code != http.StatusNotFound {
		t.Fatalf("Token B REST cancel status = %d, want 404", bCancelREST.Code)
	}
	bGetMCP := h.callMCP(tokB.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      mcp.ToolNameGetExecStatus,
			"arguments": map[string]any{"exec_id": execRes.ExecID},
		},
	}, nil, "")
	bMCPRes, bMCPParsed := decodeMCPToolResult(t, bGetMCP)
	if !bMCPRes.IsError || bMCPParsed["error_code"] != mcp.CodeNotFound {
		t.Fatalf("Token B MCP get status = (%v, %v), want NOT_FOUND", bMCPRes.IsError, bMCPParsed)
	}

	// 2. UTF-8 boundary safe output_offset slicing (mid-rune offset=1 advances to rune boundary byte 3).
	aSlice := h.doJSON(http.MethodGet, "/api/v1/external/executions/"+execRes.ExecID+"?output_offset=1", nil, map[string]string{
		"Authorization": "Bearer " + tokA.RawToken,
	}, "")
	if aSlice.Code != http.StatusOK {
		t.Fatalf("UTF-8 slice status = %d, body = %s", aSlice.Code, aSlice.Body.String())
	}
	var sliceRes mcp.ExecStatusResult
	_ = json.Unmarshal(aSlice.Body.Bytes(), &sliceRes)
	if sliceRes.Output != "好世界-done" || sliceRes.OutputOffset != 3 || sliceRes.NextOffset != len("你好世界-done") {
		t.Fatalf("unexpected UTF-8 slice result: %+v", sliceRes)
	}

	// Past-end offset returns empty output without panic; negative offset returns 400.
	aPast := h.doJSON(http.MethodGet, "/api/v1/external/executions/"+execRes.ExecID+"?output_offset=9999", nil, map[string]string{
		"Authorization": "Bearer " + tokA.RawToken,
	}, "")
	if aPast.Code != http.StatusOK {
		t.Fatalf("past-end slice status = %d", aPast.Code)
	}
	aNeg := h.doJSON(http.MethodGet, "/api/v1/external/executions/"+execRes.ExecID+"?output_offset=-5", nil, map[string]string{
		"Authorization": "Bearer " + tokA.RawToken,
	}, "")
	if aNeg.Code != http.StatusBadRequest {
		t.Fatalf("negative output_offset status = %d, want 400", aNeg.Code)
	}

	// 3. Mixed multi-node session strict subset isolation + zero existence oracle.
	seedSessionWithMsg := func(sid, title string, nodeIDs []string, content string) {
		now := h.currentNow()
		if err := h.store.Sessions().Create(context.Background(), &store.Session{
			ID:        sid,
			Title:     title,
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
		for _, nid := range nodeIDs {
			if err := h.store.Sessions().AddNode(context.Background(), &store.SessionNode{
				SessionID:  sid,
				NodeID:     nid,
				ColorToken: "blue",
				AddedAt:    now,
			}); err != nil {
				t.Fatalf("bind node %s to %s: %v", nid, sid, err)
			}
		}
		if err := h.store.Messages().Create(context.Background(), &store.Message{
			ID:        "msg_" + sid,
			SessionID: sid,
			Role:      store.RoleUser,
			Content:   content,
			Seq:       1,
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("create message in %s: %v", sid, err)
		}
	}

	seedSessionWithMsg("sess_only_a", "Only Node A", []string{"node_a"}, "incident_marker_omega on node_a")
	seedSessionWithMsg("sess_mix_ab", "Mixed A and B", []string{"node_a", "node_b"}, "incident_marker_omega leaked cross-node secret")
	seedSessionWithMsg("sess_only_b", "Only Node B", []string{"node_b"}, "incident_marker_omega private to node_b")
	seedSessionWithMsg("sess_empty", "Unbound Session", nil, "incident_marker_omega unbound")

	// MCP search with Token A ([node_a]) MUST return ONLY sess_only_a and total_sessions=1 (no existence oracle).
	searchMCP := h.callMCP(tokA.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      mcp.ToolNameSearchHistory,
			"arguments": map[string]any{"query": "incident_marker_omega"},
		},
	}, nil, "")
	sRes, sParsed := decodeMCPToolResult(t, searchMCP)
	if sRes.IsError {
		t.Fatalf("search history error: %v", sParsed)
	}
	if int(sParsed["total_sessions"].(float64)) != 1 {
		t.Fatalf("total_sessions = %v, want 1 (existence oracle leaked filtered sessions!)", sParsed["total_sessions"])
	}
	items := sParsed["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["session_id"] != "sess_only_a" {
		t.Fatalf("expected ONLY sess_only_a, got %v", items)
	}
	if strings.Contains(searchMCP.Body.String(), "sess_mix_ab") || strings.Contains(searchMCP.Body.String(), "cross-node secret") {
		t.Fatalf("mixed-node session leaked to single-node token: %s", searchMCP.Body.String())
	}

	// Passing out-of-scope node_id=node_b to REST search -> 403 SCOPE_FORBIDDEN.
	searchForbidden := h.doJSON(http.MethodGet, "/api/v1/external/search?q=incident_marker_omega&node_id=node_b", nil, map[string]string{
		"Authorization": "Bearer " + tokA.RawToken,
	}, "")
	if searchForbidden.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope search node_id status = %d, want 403", searchForbidden.Code)
	}

	// 4. CIDR enforcement: request from outside 127.0.0.1/32 -> 403 SERVICE_TOKEN_CIDR_DENIED.
	cidrDeny := h.doJSON(http.MethodGet, "/api/v1/external/nodes", nil, map[string]string{
		"Authorization": "Bearer " + tokA.RawToken,
	}, "198.51.100.77:55555")
	if cidrDeny.Code != http.StatusForbidden || !strings.Contains(cidrDeny.Body.String(), errCodeServiceTokenCIDRDenied) {
		t.Fatalf("CIDR denied status = %d, body = %s", cidrDeny.Code, cidrDeny.Body.String())
	}
}

// M-06: Concurrent Approve/Reject/Cancel/Expire race (-race) & Reaper expiration.
func TestSecurityM06_ConcurrencyRaceAndExpirationReaper(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "M06 Token",
		"actor_label":        "dsh:m06",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})

	prop := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_1",
		"command": "systemctl restart nginx",
		"reason":  "race test",
	}, map[string]string{"Authorization": "Bearer " + tok.RawToken}, "")
	if prop.Code != http.StatusAccepted {
		t.Fatalf("propose status = %d", prop.Code)
	}
	var pending mcp.ExecResult
	_ = json.Unmarshal(prop.Body.Bytes(), &pending)

	// Fire concurrent approve, reject, cancel, and ReapOnce simultaneously.
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		successes int
	)
	recordOK := func(code int) {
		if code == http.StatusOK {
			mu.Lock()
			successes++
			mu.Unlock()
		}
	}

	startCh := make(chan struct{})
	wg.Add(4)
	go func() {
		defer wg.Done()
		<-startCh
		r := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+pending.ExecID+"/approve", nil, map[string]string{
			"Authorization": "Bearer " + h.adminToken,
		}, "")
		recordOK(r.Code)
	}()
	go func() {
		defer wg.Done()
		<-startCh
		r := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+pending.ExecID+"/reject", map[string]any{"reason": "no"}, map[string]string{
			"Authorization": "Bearer " + h.adminToken,
		}, "")
		recordOK(r.Code)
	}()
	go func() {
		defer wg.Done()
		<-startCh
		r := h.doJSON(http.MethodPost, "/api/v1/external/executions/"+pending.ExecID+"/cancel", nil, map[string]string{
			"Authorization": "Bearer " + tok.RawToken,
		}, "")
		recordOK(r.Code)
	}()
	go func() {
		defer wg.Done()
		<-startCh
		_, _ = h.execBus.ReapOnce(context.Background())
	}()

	close(startCh)
	wg.Wait()

	if successes > 2 {
		// Note: if approve won first and started running, cancel could legally cancel the running task;
		// at most 1 dispatch to Hub is ever permitted.
		t.Fatalf("unexpectedly high concurrent successes = %d", successes)
	}
	if h.dispatcher.DispatchCount() > 1 {
		t.Fatalf("Hub dispatch count = %d, must be <= 1 under concurrent race", h.dispatcher.DispatchCount())
	}

	// Expiration reaper test: create pending_approval, advance clock past 10m TTL, ReapOnce -> expired.
	h.dispatcher.ResetCounts()
	propExp := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_1",
		"command": "systemctl reload nginx",
		"reason":  "expire test",
	}, map[string]string{"Authorization": "Bearer " + tok.RawToken}, "")
	var expExec mcp.ExecResult
	_ = json.Unmarshal(propExp.Body.Bytes(), &expExec)

	h.advance(execbus.DefaultApprovalTTL + time.Minute)
	reaped, err := h.execBus.ReapOnce(context.Background())
	if err != nil || reaped != 1 {
		t.Fatalf("ReapOnce = (%d, %v), want (1, nil)", reaped, err)
	}

	lateApp := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+expExec.ExecID+"/approve", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if lateApp.Code != http.StatusConflict {
		t.Fatalf("approve after expire status = %d, want 409", lateApp.Code)
	}
	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches after expire, got %d", h.dispatcher.DispatchCount())
	}
}

// M-07: Readonly tool smuggling L2 MUST be rejected even with L2 + client_delegated token.
func TestSecurityM07_ReadonlyToolL2SmugglingBlocked(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "M07 Delegated",
		"actor_label":        "dsh:m07",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "client_delegated",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})

	// MCP apis_exec_readonly with L2 command
	mcpRec := h.callMCP(tok.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": mcp.ToolNameExecReadonly,
			"arguments": map[string]any{
				"node_id": "node_1",
				"command": "systemctl restart nginx",
				"reason":  "smuggle L2 through readonly",
			},
		},
	}, nil, "")
	res, parsed := decodeMCPToolResult(t, mcpRec)
	if !res.IsError || parsed["error_code"] != mcp.CodeReadonlyToolMutationDenied {
		t.Fatalf("MCP readonly L2 smuggle = (%v, %v), want READONLY_TOOL_MUTATION_DENIED", res.IsError, parsed)
	}

	// Headless REST POST /api/v1/external/executions/readonly with L2 command
	restRec := h.doJSON(http.MethodPost, "/api/v1/external/executions/readonly", map[string]any{
		"node_id": "node_1",
		"command": "systemctl restart nginx",
		"reason":  "smuggle L2 through REST readonly",
	}, map[string]string{"Authorization": "Bearer " + tok.RawToken}, "")
	if restRec.Code != http.StatusForbidden || !strings.Contains(restRec.Body.String(), mcp.CodeReadonlyToolMutationDenied) {
		t.Fatalf("REST readonly L2 smuggle = (%d, %s), want 403 READONLY_TOOL_MUTATION_DENIED", restRec.Code, restRec.Body.String())
	}

	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches on readonly L2 smuggling, got %d", h.dispatcher.DispatchCount())
	}

	rows, total, _ := h.store.ExternalExecutions().List(context.Background(), store.ExternalExecutionFilter{
		Status: store.ExternalExecStatusBlocked,
	})
	if total != 2 || len(rows) != 2 || rows[0].ApprovalMode != store.ExternalApprovalModeBlocked {
		t.Fatalf("expected 2 blocked audit records, got total=%d rows=%d", total, len(rows))
	}
}

// M-08: Delegated L2 execution, MCP protocol handshake, dynamic tools/list pruning & ASCII order,
// L1 token upfront RISK_CEILING_EXCEEDED on apis_exec_mutate (even for L1 cmd), and idempotency.
func TestSecurityM08_DelegatedToolsPruningAndIdempotency(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	// 1. Initialize negotiation (2025-03-26 & 2024-11-05), notifications/initialized (202), ping ({}).
	tokFullL2 := h.createServiceToken(t, map[string]any{
		"name":               "M08 Full L2",
		"actor_label":        "dsh:m08",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "client_delegated",
		"capabilities":       []string{"nodes:read", "exec:propose", "audit:read", "history:search"},
	})

	for _, tc := range []struct {
		clientVer string
		wantVer   string
	}{
		{"2025-03-26", "2025-03-26"},
		{"2024-11-05", "2024-11-05"},
		{"2099-01-01", "2025-03-26"},
	} {
		initRec := h.callMCP(tokFullL2.RawToken, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params":  map[string]any{"protocolVersion": tc.clientVer},
		}, nil, "")
		var initResp struct {
			Result mcp.InitializeResult `json:"result"`
		}
		if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
			t.Fatalf("decode initialize: %v", err)
		}
		if initResp.Result.ProtocolVersion != tc.wantVer ||
			initResp.Result.ServerInfo.Name != "apis-mcp" ||
			initResp.Result.ServerInfo.Version != buildinfo.Version ||
			initResp.Result.Capabilities.Tools.ListChanged {
			t.Fatalf("initialize(%q) = %+v, want ver=%q", tc.clientVer, initResp.Result, tc.wantVer)
		}
	}

	notifRec := h.callMCP(tokFullL2.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}, nil, "")
	if notifRec.Code != http.StatusAccepted || notifRec.Body.Len() != 0 {
		t.Fatalf("notifications/initialized = (%d, %q), want 202 empty body", notifRec.Code, notifRec.Body.String())
	}

	pingRec := h.callMCP(tokFullL2.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      "p1",
		"method":  "ping",
	}, nil, "")
	if pingRec.Code != http.StatusOK || !strings.Contains(pingRec.Body.String(), `"result":{}`) {
		t.Fatalf("ping = (%d, %s), want result:{}", pingRec.Code, pingRec.Body.String())
	}

	// 2. Dynamic tools/list pruning & ASCII ascending order across token profiles.
	listToolNames := func(rawTok string) []string {
		rec := h.callMCP(rawTok, map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list"}, nil, "")
		var out struct {
			Result mcp.ToolsListResult `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode tools/list: %v (body=%s)", err, rec.Body.String())
		}
		names := make([]string, len(out.Result.Tools))
		for i, tool := range out.Result.Tools {
			names[i] = tool.Name
		}
		if !sort.StringsAreSorted(names) {
			t.Fatalf("tools/list not sorted in ASCII ascending order: %v", names)
		}
		return names
	}

	tokL1AllCaps := h.createServiceToken(t, map[string]any{
		"name":           "M08 L1 All",
		"actor_label":    "dsh:l1",
		"node_scope_ids": []string{"node_1"},
		"max_risk_level": "L1",
		"capabilities":   []string{"nodes:read", "exec:propose", "audit:read", "history:search"},
	})
	tokAuditOnly := h.createServiceToken(t, map[string]any{
		"name":           "M08 Audit Only",
		"actor_label":    "dsh:audit",
		"node_scope_ids": []string{"node_1"},
		"capabilities":   []string{"audit:read"},
	})
	tokNodesOnly := h.createServiceToken(t, map[string]any{
		"name":           "M08 Nodes Only",
		"actor_label":    "dsh:nodes",
		"node_scope_ids": []string{"node_1"},
		"capabilities":   []string{"nodes:read"},
	})

	assertNamesEqual := func(got, want []string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("tools/list = %v, want %v", got, want)
		}
	}
	assertNamesEqual(listToolNames(tokFullL2.RawToken), []string{
		"apis_cancel_exec", "apis_exec_mutate", "apis_exec_readonly",
		"apis_get_exec_status", "apis_list_nodes", "apis_search_history",
	})
	assertNamesEqual(listToolNames(tokL1AllCaps.RawToken), []string{
		"apis_cancel_exec", "apis_exec_readonly",
		"apis_get_exec_status", "apis_list_nodes", "apis_search_history",
	})
	assertNamesEqual(listToolNames(tokAuditOnly.RawToken), []string{"apis_get_exec_status"})
	assertNamesEqual(listToolNames(tokNodesOnly.RawToken), []string{"apis_list_nodes"})

	// 3. L1 Token hard-calling apis_exec_mutate (even with an L1 command!) MUST fail upfront with RISK_CEILING_EXCEEDED.
	for _, cmd := range []string{"systemctl restart nginx", "uptime"} {
		rec := h.callMCP(tokL1AllCaps.RawToken, map[string]any{
			"jsonrpc": "2.0",
			"id":      20,
			"method":  "tools/call",
			"params": map[string]any{
				"name": mcp.ToolNameExecMutate,
				"arguments": map[string]any{
					"node_id": "node_1",
					"command": cmd,
					"reason":  "L1 ceiling bypass attempt",
				},
			},
		}, nil, "")
		res, parsed := decodeMCPToolResult(t, rec)
		if !res.IsError || parsed["error_code"] != mcp.CodeRiskCeilingExceeded {
			t.Fatalf("L1 token apis_exec_mutate(%q) = (%v, %v), want RISK_CEILING_EXCEEDED", cmd, res.IsError, parsed)
		}
	}
	if h.dispatcher.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches for L1 token mutate attempts, got %d", h.dispatcher.DispatchCount())
	}

	// 4. client_delegated L2 idempotency: 5 concurrent identical requests -> 1 DB row, 1 Hub dispatch.
	idemKey := "idem-key-concurrent-0001"
	var (
		wg      sync.WaitGroup
		idMu    sync.Mutex
		execIDs = make(map[string]struct{})
	)
	startCh := make(chan struct{})
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			r := h.callMCP(tokFullL2.RawToken, map[string]any{
				"jsonrpc": "2.0",
				"id":      30,
				"method":  "tools/call",
				"params": map[string]any{
					"name": mcp.ToolNameExecMutate,
					"arguments": map[string]any{
						"node_id":         "node_1",
						"command":         "systemctl restart nginx",
						"reason":          "idempotent restart",
						"idempotency_key": idemKey,
					},
				},
			}, nil, "")
			res, parsed := decodeMCPToolResult(t, r)
			if res.IsError {
				t.Errorf("concurrent idempotent call returned error: %v", parsed)
				return
			}
			idMu.Lock()
			execIDs[parsed["exec_id"].(string)] = struct{}{}
			idMu.Unlock()
		}()
	}
	close(startCh)
	wg.Wait()

	if len(execIDs) != 1 || h.dispatcher.DispatchCount() != 1 {
		t.Fatalf("idempotency violation: unique execIDs=%d dispatches=%d, want 1 and 1", len(execIDs), h.dispatcher.DispatchCount())
	}

	// Reusing the same idempotency_key with a different command -> IDEMPOTENCY_CONFLICT (409 on REST / isError on MCP).
	confREST := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id":         "node_1",
		"command":         "systemctl reload nginx",
		"reason":          "conflicting command",
		"idempotency_key": idemKey,
	}, map[string]string{"Authorization": "Bearer " + tokFullL2.RawToken}, "")
	if confREST.Code != http.StatusConflict || !strings.Contains(confREST.Body.String(), mcp.CodeIdempotencyConflict) {
		t.Fatalf("idempotency conflict REST = (%d, %s), want 409 IDEMPOTENCY_CONFLICT", confREST.Code, confREST.Body.String())
	}
}

// Extra-1: approval_url MUST resist Host / X-Forwarded-Host header injection.
func TestSecurity_ApprovalURLHostHeaderInjectionDefense(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "HostInject Token",
		"actor_label":        "dsh:host",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"exec:propose"},
	})

	maliciousHeaders := map[string]string{
		"Host":              "evil.attacker.com",
		"X-Forwarded-Host":  "evil.attacker.com",
		"X-Forwarded-Proto": "https",
	}

	// 1. Without configured agent_server_url -> relative path only, never attacker host.
	rec1 := h.callMCP(tok.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": mcp.ToolNameExecMutate,
			"arguments": map[string]any{
				"node_id": "node_1",
				"command": "systemctl restart nginx",
				"reason":  "host header test 1",
			},
		},
	}, maliciousHeaders, "")
	res1, parsed1 := decodeMCPToolResult(t, rec1)
	if res1.IsError {
		t.Fatalf("unexpected error: %v", parsed1)
	}
	wantRel := "/audit?tab=external-approvals&approval=" + parsed1["exec_id"].(string)
	if parsed1["approval_url"] != wantRel || strings.Contains(rec1.Body.String(), "evil.attacker.com") {
		t.Fatalf("approval_url = %q (want %q), body=%s", parsed1["approval_url"], wantRel, rec1.Body.String())
	}

	// 2. With persisted agent_server_url -> strictly uses configured origin, ignores attacker Host headers.
	encodedURL, _ := json.Marshal("https://ops.trusted.example:8443")
	if err := h.store.Settings().Set(context.Background(), &store.Setting{
		Key:       store.SettingKeyAgentServerURL,
		ValueJSON: string(encodedURL),
		UpdatedAt: h.currentNow(),
	}); err != nil {
		t.Fatalf("persist agent_server_url: %v", err)
	}

	rec2 := h.callMCP(tok.RawToken, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": mcp.ToolNameExecMutate,
			"arguments": map[string]any{
				"node_id": "node_1",
				"command": "systemctl reload nginx",
				"reason":  "host header test 2",
			},
		},
	}, maliciousHeaders, "")
	res2, parsed2 := decodeMCPToolResult(t, rec2)
	if res2.IsError {
		t.Fatalf("unexpected error: %v", parsed2)
	}
	wantAbs := "https://ops.trusted.example:8443/audit?tab=external-approvals&approval=" + parsed2["exec_id"].(string)
	if parsed2["approval_url"] != wantAbs || strings.Contains(rec2.Body.String(), "evil.attacker.com") {
		t.Fatalf("approval_url = %q (want %q), body=%s", parsed2["approval_url"], wantAbs, rec2.Body.String())
	}
}

// Extra-2: Unified GET /api/v1/audit (origin=all|web|external) dual-table merge pagination & GET /api/v1/audit/{ext_id}.
func TestAuditUnifiedDualTableMergePaginationAndSnapshot(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	tok := h.createServiceToken(t, map[string]any{
		"name":               "Audit Token",
		"actor_label":        "dsh:audit_actor",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "client_delegated",
		"capabilities":       []string{"exec:propose"},
	})

	ctx := context.Background()
	t0 := h.currentNow()

	// Seed a Web session for foreign key integrity on command_executions.
	if err := h.store.Sessions().Create(ctx, &store.Session{
		ID:        "sess_audit",
		Title:     "Audit Session",
		CreatedAt: t0,
		UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Interleave Web and External records including identical millisecond timestamp t0+2s to verify id DESC tie-break!
	webRecs := []*store.CommandExecution{
		{
			ID: "cmd_100", SessionID: "sess_audit", NodeID: "node_1",
			OriginalCommand: "df -h", FinalCommand: "df -h",
			RiskLevel: store.RiskLevelL1, TriggerType: store.TriggerL1Auto,
			Status: "completed", CreatedAt: t0.Add(1 * time.Second),
		},
		{
			ID: "cmd_200", SessionID: "sess_audit", NodeID: "node_1",
			OriginalCommand: "systemctl restart app", FinalCommand: "systemctl restart app",
			RiskLevel: store.RiskLevelL2, TriggerType: store.TriggerApproved,
			Status: "completed", CreatedAt: t0.Add(2 * time.Second),
		},
		{
			ID: "cmd_300", SessionID: "sess_audit", NodeID: "node_1",
			OriginalCommand: "uptime", FinalCommand: "uptime",
			RiskLevel: store.RiskLevelL1, TriggerType: store.TriggerAutoMode,
			Status: "completed", CreatedAt: t0.Add(4 * time.Second),
		},
	}
	for _, r := range webRecs {
		if err := h.store.CommandExecutions().Create(ctx, r); err != nil {
			t.Fatalf("seed web exec %s: %v", r.ID, err)
		}
	}

	extRecs := []*store.ExternalExecution{
		{
			ID: "ext_200a", OriginKind: store.ExternalOriginMCP, ServiceTokenID: tok.Token.ID,
			ActorLabel: tok.Token.ActorLabel, ToolName: store.ExternalToolExecMutate,
			NodeID: "node_1", Command: "systemctl restart nginx", CommandSHA256: "sha1",
			RiskLevel: store.RiskLevelL2, ApprovalMode: store.ExternalApprovalModeClientDelegated,
			Status: store.ExternalExecStatusCompleted, CreatedAt: t0.Add(2 * time.Second),
		},
		{
			ID: "ext_200z", OriginKind: store.ExternalOriginREST, ServiceTokenID: tok.Token.ID,
			ActorLabel: tok.Token.ActorLabel, ToolName: store.ExternalToolExecReadonly,
			NodeID: "node_1", Command: "free -m", CommandSHA256: "sha2",
			RiskLevel: store.RiskLevelL1, ApprovalMode: store.ExternalApprovalModeNoneL1,
			Status: store.ExternalExecStatusCompleted, CreatedAt: t0.Add(2 * time.Second),
		},
		{
			ID: "ext_350", OriginKind: store.ExternalOriginMCP, ServiceTokenID: tok.Token.ID,
			ActorLabel: tok.Token.ActorLabel, ToolName: store.ExternalToolExecMutate,
			NodeID: "node_1", Command: "systemctl reload caddy", CommandSHA256: "sha3",
			RiskLevel: store.RiskLevelL2, ApprovalMode: store.ExternalApprovalModeAPISOOB,
			Status: store.ExternalExecStatusPendingApproval, CreatedAt: t0.Add(3 * time.Second),
		},
	}
	for _, r := range extRecs {
		if err := h.store.ExternalExecutions().Create(ctx, r); err != nil {
			t.Fatalf("seed ext exec %s: %v", r.ID, err)
		}
	}

	// Expected full merged order (created_at DESC, id DESC):
	// 1. cmd_300 (t+4s)
	// 2. ext_350 (t+3s)
	// 3. ext_200z (t+2s, "ext_200z" > "ext_200a" > "cmd_200")
	// 4. ext_200a (t+2s)
	// 5. cmd_200  (t+2s)
	// 6. cmd_100  (t+1s)
	wantOrder := []string{"cmd_300", "ext_350", "ext_200z", "ext_200a", "cmd_200", "cmd_100"}
	var gotOrder []string
	for offset := 0; offset < 6; offset += 2 {
		rec := h.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/audit?origin=all&limit=2&offset=%d", offset), nil, map[string]string{
			"Authorization": "Bearer " + h.adminToken,
		}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/audit offset=%d status=%d body=%s", offset, rec.Code, rec.Body.String())
		}
		var resp AuditListResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		for _, item := range resp.Items {
			gotOrder = append(gotOrder, item.ID)
		}
	}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("merged pagination order = %v, want %v", gotOrder, wantOrder)
	}

	// Verify origin=web only returns web_session records with mapped approval_mode.
	webOnly := h.doJSON(http.MethodGet, "/api/v1/audit?origin=web", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	var webList AuditListResponse
	_ = json.Unmarshal(webOnly.Body.Bytes(), &webList)
	if len(webList.Items) != 3 || webList.Items[0].OriginKind != "web_session" || webList.Items[0].ApprovalMode != "web_auto_mode" {
		t.Fatalf("origin=web unexpected: %+v", webList.Items)
	}

	// Verify origin=external with q=restart filters accurately.
	extOnly := h.doJSON(http.MethodGet, "/api/v1/audit?origin=external&q=restart", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	var extList AuditListResponse
	_ = json.Unmarshal(extOnly.Body.Bytes(), &extList)
	if len(extList.Items) != 1 || extList.Items[0].ID != "ext_200a" || extList.Items[0].ActorLabel != "dsh:audit_actor" || extList.Items[0].ApprovalMode != "client_delegated" {
		t.Fatalf("origin=external&q=restart unexpected: %+v", extList.Items)
	}

	// Verify GET /api/v1/audit/{ext_id} returns unified snapshot.
	snapRec := h.doJSON(http.MethodGet, "/api/v1/audit/ext_200a", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if snapRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit/ext_200a status = %d, body = %s", snapRec.Code, snapRec.Body.String())
	}
	var snap CommandExecutionResponse
	_ = json.Unmarshal(snapRec.Body.Bytes(), &snap)
	if snap.ID != "ext_200a" || snap.OriginKind != "external_mcp" || snap.ToolName != "apis_exec_mutate" || snap.ApprovalMode != "client_delegated" {
		t.Fatalf("unexpected external audit snapshot: %+v", snap)
	}
}

// Extra-3: SSE global `external_approval.changed` broadcast with explicitly injected ExecBus
// (matching cmd/server/main.go production wiring) across propose, reject, token revoke, and node delete.
func TestSSEExternalApprovalChangedGlobalBroadcast(t *testing.T) {
	h := newMCPRedTeamHarness(t)
	h.seedNode(t, "node_1", "Node 1", store.NodeStatusOnline)

	// Start a real httptest.Server to consume live SSE frames.
	ts := httptest.NewServer(h.handler)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+h.adminToken)

	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer sseResp.Body.Close()

	type sseFrame struct {
		event string
		data  string
	}
	framesCh := make(chan sseFrame, 32)
	go func() {
		defer close(framesCh)
		scanner := bufio.NewScanner(sseResp.Body)
		var curEvent, curData string
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			case strings.HasPrefix(line, "data: "):
				curData = strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			case line == "":
				if curEvent != "" {
					framesCh <- sseFrame{event: curEvent, data: curData}
					curEvent = ""
					curData = ""
				}
			}
		}
	}()

	waitEvent := func(wantEvent string) ExternalApprovalChangedEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case fr, ok := <-framesCh:
				if !ok {
					t.Fatalf("SSE stream closed while waiting for %q", wantEvent)
				}
				if fr.event != wantEvent {
					continue
				}
				var ev ExternalApprovalChangedEvent
				if err := json.Unmarshal([]byte(fr.data), &ev); err != nil {
					t.Fatalf("decode %q payload: %v (data=%s)", wantEvent, err, fr.data)
				}
				return ev
			case <-deadline:
				t.Fatalf("timed out waiting for SSE event %q", wantEvent)
			}
		}
	}

	// Drain initial connected event.
	select {
	case fr := <-framesCh:
		if fr.event != sseEventConnected {
			t.Fatalf("first SSE event = %q, want connected", fr.event)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for connected SSE event")
	}

	tok1 := h.createServiceToken(t, map[string]any{
		"name":               "SSE Token 1",
		"actor_label":        "dsh:sse1",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"exec:propose"},
	})
	tok2 := h.createServiceToken(t, map[string]any{
		"name":               "SSE Token 2",
		"actor_label":        "dsh:sse2",
		"node_scope_ids":     []string{"node_1"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"exec:propose"},
	})

	// 1. Propose L2 -> external_approval.changed with pending_count=1.
	p1 := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_1",
		"command": "systemctl restart nginx",
		"reason":  "sse test 1",
	}, map[string]string{"Authorization": "Bearer " + tok1.RawToken}, "")
	var e1 mcp.ExecResult
	_ = json.Unmarshal(p1.Body.Bytes(), &e1)

	ev1 := waitEvent(sseEventExternalApprovalChanged)
	if ev1.PendingCount != 1 || ev1.ExecID != e1.ExecID {
		t.Fatalf("SSE after propose1 = %+v, want pending_count=1 exec_id=%s", ev1, e1.ExecID)
	}

	// 2. Reject via Web Admin API -> external_approval.changed with pending_count=0.
	rej := h.doJSON(http.MethodPost, "/api/v1/external-approvals/"+e1.ExecID+"/reject", map[string]any{"reason": "denied"}, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if rej.Code != http.StatusOK {
		t.Fatalf("reject status = %d", rej.Code)
	}
	ev2 := waitEvent(sseEventExternalApprovalChanged)
	if ev2.PendingCount != 0 || ev2.ExecID != e1.ExecID {
		t.Fatalf("SSE after reject = %+v, want pending_count=0 exec_id=%s", ev2, e1.ExecID)
	}

	// 3. Propose again -> revoke token -> SSE pending_count drops from 1 to 0.
	p2 := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_1",
		"command": "systemctl reload nginx",
		"reason":  "sse test revoke",
	}, map[string]string{"Authorization": "Bearer " + tok1.RawToken}, "")
	if p2.Code != http.StatusAccepted {
		t.Fatalf("propose2 status = %d", p2.Code)
	}
	ev3 := waitEvent(sseEventExternalApprovalChanged)
	if ev3.PendingCount != 1 {
		t.Fatalf("SSE after propose2 = %+v, want pending_count=1", ev3)
	}

	rev := h.doJSON(http.MethodPost, "/api/v1/settings/service-tokens/"+tok1.Token.ID+"/revoke", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if rev.Code != http.StatusOK {
		t.Fatalf("revoke status = %d", rev.Code)
	}
	ev4 := waitEvent(sseEventExternalApprovalChanged)
	if ev4.PendingCount != 0 {
		t.Fatalf("SSE after token revoke = %+v, want pending_count=0", ev4)
	}

	// 4. Propose with tok2 -> delete node_1 -> SSE pending_count drops from 1 to 0.
	p3 := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_1",
		"command": "systemctl restart nginx",
		"reason":  "sse test delete node",
	}, map[string]string{"Authorization": "Bearer " + tok2.RawToken}, "")
	if p3.Code != http.StatusAccepted {
		t.Fatalf("propose3 status = %d", p3.Code)
	}
	ev5 := waitEvent(sseEventExternalApprovalChanged)
	if ev5.PendingCount != 1 {
		t.Fatalf("SSE after propose3 = %+v, want pending_count=1", ev5)
	}

	del := h.doJSON(http.MethodDelete, "/api/v1/nodes/node_1", nil, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	}, "")
	if del.Code != http.StatusOK {
		t.Fatalf("delete node status = %d", del.Code)
	}
	ev6 := waitEvent(sseEventExternalApprovalChanged)
	if ev6.PendingCount != 0 {
		t.Fatalf("SSE after node delete = %+v, want pending_count=0", ev6)
	}

	// Use the exact exported NewExternalApprovalChangeHandler(st, broker) used by cmd/server/main.go.
	prodHandler := NewExternalApprovalChangeHandler(h.store, h.broker)
	prodHandler(context.Background(), "ext_prod_wiring_probe")
	evProd := waitEvent(sseEventExternalApprovalChanged)
	if evProd.PendingCount != 0 || evProd.ExecID != "ext_prod_wiring_probe" {
		t.Fatalf("SSE from exported NewExternalApprovalChangeHandler = %+v, want pending_count=0 exec_id=ext_prod_wiring_probe", evProd)
	}

	// Ensure unused import safety & clean exit.
	_, _ = io.Copy(io.Discard, strings.NewReader(""))
}
