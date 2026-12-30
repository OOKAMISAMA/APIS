package api

import (
	"bufio"
	"bytes"
	"context"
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
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

// smartAutoSecDispatchTracker records every command dispatched across Web AI,
// Triage Subagent, and External MCP / ExecBus boundaries.
type smartAutoSecDispatchTracker struct {
	mu       sync.Mutex
	commands []string
	count    int
}

func (d *smartAutoSecDispatchTracker) record(nodeID, cmd string) {
	d.mu.Lock()
	d.count++
	d.commands = append(d.commands, nodeID+":"+cmd)
	d.mu.Unlock()
}

func (d *smartAutoSecDispatchTracker) Count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.count
}

func (d *smartAutoSecDispatchTracker) Commands() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.commands))
	copy(out, d.commands)
	return out
}

func (d *smartAutoSecDispatchTracker) Reset() {
	d.mu.Lock()
	d.count = 0
	d.commands = nil
	d.mu.Unlock()
}

type smartAutoSecAIDispatcher struct {
	tracker *smartAutoSecDispatchTracker
}

func (d *smartAutoSecAIDispatcher) DispatchCommand(
	_ context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (ai.DispatchedTask, error) {
	d.tracker.record(nodeID, req.Command)
	if handler.OnStream != nil {
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Seq:    1,
			Stream: protocol.StreamStdout,
			Chunk:  "ok:" + req.Command + "\n",
		})
	}
	ch := make(chan hub.TaskResult, 1)
	res := hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 11,
	}
	if handler.OnDone != nil {
		handler.OnDone(res)
	}
	ch <- res
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *smartAutoSecAIDispatcher) CancelCommand(_ context.Context, _, _ string) error { return nil }

func (d *smartAutoSecAIDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return hub.NodeState{
		NodeID:    nodeID,
		Status:    store.NodeStatusOnline,
		Connected: true,
	}, true
}

type smartAutoSecExecBusDispatcher struct {
	tracker *smartAutoSecDispatchTracker
}

func (d *smartAutoSecExecBusDispatcher) DispatchCommand(
	_ context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (execbus.DispatchedTask, error) {
	d.tracker.record(nodeID, req.Command)
	if handler.OnStream != nil {
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Seq:    1,
			Stream: protocol.StreamStdout,
			Chunk:  "ok:" + req.Command + "\n",
		})
	}
	ch := make(chan hub.TaskResult, 1)
	res := hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 11,
	}
	if handler.OnDone != nil {
		handler.OnDone(res)
	}
	ch <- res
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *smartAutoSecExecBusDispatcher) CancelCommand(_ context.Context, _, _ string) error {
	return nil
}

// smartAutoSecWireLLM routes main chat calls and stateless Layer 2 AutoReviewer
// calls through the real production AutoReviewer pipeline while counting every
// reviewer invocation.
type smartAutoSecWireLLM struct {
	mu            sync.Mutex
	mainHandler   func(ctx context.Context, req wire.ChatRequest) (*wire.ChatResponse, error)
	reviewHandler func(ctx context.Context, req wire.ChatRequest) (*wire.ChatResponse, error)
	reviewCalls   atomic.Int32
}

func (m *smartAutoSecWireLLM) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	_ func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	isReviewer := len(req.Tools) == 0 && strings.Contains(req.SystemPrompt, "Command Safety Reviewer")
	if isReviewer {
		m.reviewCalls.Add(1)
		m.mu.Lock()
		fn := m.reviewHandler
		m.mu.Unlock()
		if fn != nil {
			return fn(ctx, req)
		}
		return &wire.ChatResponse{
			Model:      "mock-reviewer",
			StopReason: wire.StopReasonStop,
			Blocks: []wire.ContentBlock{{
				Type: wire.BlockTypeText,
				Text: `{"decision":"require_approval","is_read_only":false,"risk_level":"medium","confidence":0.95,"category":"state_mutation","reason":"默认测试拦截"}`,
			}},
		}, nil
	}

	m.mu.Lock()
	fn := m.mainHandler
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &wire.ChatResponse{
		Model:      "mock-main",
		StopReason: wire.StopReasonStop,
		Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
	}, nil
}

func (m *smartAutoSecWireLLM) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true, Model: "mock-main"}, nil
}

func (m *smartAutoSecWireLLM) ReviewCalls() int32 {
	return m.reviewCalls.Load()
}

func (m *smartAutoSecWireLLM) ResetReviewCalls() {
	m.reviewCalls.Store(0)
}

type smartAutoSecSSEFrame struct {
	Event string
	Data  map[string]any
	Raw   string
}

type smartAutoSecHarness struct {
	t            *testing.T
	store        *store.SQLiteStore
	broker       *SSEBroker
	guard        *guard.Engine
	tracker      *smartAutoSecDispatchTracker
	llm          *smartAutoSecWireLLM
	execBus      *execbus.Bus
	triageEngine *triage.Engine
	orch         *ai.Orchestrator
	server       *Server
	ts           *httptest.Server
	adminToken   string

	clockMu sync.Mutex
	now     time.Time
}

func newSmartAutoSecHarness(t *testing.T) *smartAutoSecHarness {
	t.Helper()
	ctx := context.Background()

	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	h := &smartAutoSecHarness{
		t:       t,
		store:   st,
		broker:  NewSSEBroker(),
		guard:   guard.NewDefault(),
		tracker: &smartAutoSecDispatchTracker{},
		llm:     &smartAutoSecWireLLM{},
		now:     time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC),
	}
	nowFn := func() time.Time {
		h.clockMu.Lock()
		defer h.clockMu.Unlock()
		return h.now
	}

	// Seed default primary LLM provider (AuthTypeNone) so both main Orchestrator
	// turns and AutoReviewer (defaulting to primary model) resolve cleanly.
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:              "prov_smart_sec_default",
		Name:            "SmartAuto Sec Primary",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.invalid/v1",
		ModelID:         "gpt-4o-sec-test",
		Temperature:     0.1,
		MaxToolSteps:    15,
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed default llm provider: %v", err)
	}

	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAgentServerURL,
		ValueJSON: `"https://apis.trusted.example"`,
		UpdatedAt: h.now,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed agent_server_url: %v", err)
	}

	bus, err := execbus.New(execbus.Config{
		Store:             st,
		Dispatcher:        &smartAutoSecExecBusDispatcher{tracker: h.tracker},
		Guard:             h.guard,
		OnApprovalChanged: newExternalApprovalChangeHandlerWithClock(st, h.broker, nowFn),
		Now:               nowFn,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("execbus.New: %v", err)
	}
	h.execBus = bus

	providerFactory := &staticProviderBuilder{client: h.llm}
	aiDisp := &smartAutoSecAIDispatcher{tracker: h.tracker}

	te, err := triage.NewEngine(triage.Config{
		Store:           st,
		Dispatcher:      aiDisp,
		Guard:           h.guard,
		ProviderFactory: providerFactory,
		Now:             nowFn,
	})
	if err != nil {
		_ = bus.Close()
		_ = st.Close()
		t.Fatalf("triage.NewEngine: %v", err)
	}
	h.triageEngine = te

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:           st,
		Dispatcher:      aiDisp,
		Guard:           h.guard,
		ProviderFactory: providerFactory,
		SubagentRunner:  NewTriageSubagentRunner(te),
		EventSink:       h.broker.PublishAIEvent,
		Now:             nowFn,
	})
	if err != nil {
		_ = te.Close()
		_ = bus.Close()
		_ = st.Close()
		t.Fatalf("ai.NewOrchestrator: %v", err)
	}
	h.orch = orch

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Guard:                h.guard,
		Orchestrator:         orch,
		ExecBus:              bus,
		TriageEngine:         te,
		SSEBroker:            h.broker,
		MasterKey:            bytes.Repeat([]byte{0x5A}, 32),
		JWTSecret:            []byte("smart-auto-e2e-sec-jwt-secret-32"),
		InitialAdminPassword: "SmartAutoSec!2026",
		SSEPingInterval:      2 * time.Second,
		Now:                  nowFn,
		Attachments:          AttachmentConfig{DisableBackgroundGC: true},
	})
	if err != nil {
		_ = orch.Close()
		_ = te.Close()
		_ = bus.Close()
		_ = st.Close()
		t.Fatalf("NewServer: %v", err)
	}
	h.server = srv
	h.ts = httptest.NewServer(srv.Handler())

	t.Cleanup(func() {
		h.broker.Close()
		h.ts.Close()
		_ = srv.Close()
		_ = orch.Close()
		_ = te.Close()
		_ = bus.Close()
		_ = st.Close()
	})

	// Admin login.
	status, raw := h.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"password": "SmartAutoSec!2026",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", status, raw)
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &loginResp); err != nil || loginResp.Token == "" {
		t.Fatalf("decode login response failed: %v (%s)", err, raw)
	}
	h.adminToken = loginResp.Token

	return h
}

func (h *smartAutoSecHarness) advanceClock(d time.Duration) {
	h.clockMu.Lock()
	h.now = h.now.Add(d)
	h.clockMu.Unlock()
}

func (h *smartAutoSecHarness) seedNode(id, name string) {
	h.t.Helper()
	h.clockMu.Lock()
	now := h.now
	h.clockMu.Unlock()
	if err := h.store.Nodes().Create(context.Background(), &store.Node{
		ID:         id,
		Name:       name,
		SecretHash: store.HashNodeSecret("sec_" + id),
		Status:     store.NodeStatusOnline,
		OSName:     "Ubuntu 24.04",
		Arch:       "amd64",
		CreatedAt:  now,
	}); err != nil {
		h.t.Fatalf("seed node %s: %v", id, err)
	}
}

func (h *smartAutoSecHarness) doJSON(method, path string, body any, headers map[string]string) (int, []byte) {
	h.t.Helper()
	var bodyReader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, bodyReader)
	if err != nil {
		h.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("do request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func (h *smartAutoSecHarness) doAdminJSON(method, path string, body any) (int, []byte) {
	return h.doJSON(method, path, body, map[string]string{
		"Authorization": "Bearer " + h.adminToken,
	})
}

func (h *smartAutoSecHarness) createSession(title string, nodeIDs []string) SessionResponse {
	h.t.Helper()
	status, raw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"title":    title,
		"node_ids": nodeIDs,
	})
	if status != http.StatusCreated {
		h.t.Fatalf("create session failed: %d %s", status, raw)
	}
	var out SessionResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		h.t.Fatalf("decode session: %v (%s)", err, raw)
	}
	return out
}

func (h *smartAutoSecHarness) createServiceToken(body map[string]any) CreateServiceTokenResponse {
	h.t.Helper()
	status, raw := h.doAdminJSON(http.MethodPost, "/api/v1/settings/service-tokens", body)
	if status != http.StatusCreated {
		h.t.Fatalf("create service token failed: %d %s", status, raw)
	}
	var out CreateServiceTokenResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		h.t.Fatalf("decode service token: %v (%s)", err, raw)
	}
	return out
}

func (h *smartAutoSecHarness) subscribeSSE(sessionID string) (<-chan smartAutoSecSSEFrame, func()) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.ts.URL+"/api/v1/events?session_id="+sessionID, nil)
	if err != nil {
		cancel()
		h.t.Fatalf("new SSE req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.adminToken)

	resp, err := h.ts.Client().Do(req)
	if err != nil {
		cancel()
		h.t.Fatalf("connect SSE: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		h.t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}

	frames := make(chan smartAutoSecSSEFrame, 64)
	go func() {
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		var curEvent string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				raw := strings.TrimPrefix(line, "data: ")
				var payload map[string]any
				_ = json.Unmarshal([]byte(raw), &payload)
				select {
				case frames <- smartAutoSecSSEFrame{Event: curEvent, Data: payload, Raw: raw}:
				case <-ctx.Done():
					return
				}
				curEvent = ""
			}
		}
	}()

	// Wait for the initial connected frame so subsequent broadcasts are never missed.
	select {
	case f := <-frames:
		if f.Event != "connected" {
			cancel()
			h.t.Fatalf("first SSE event = %q, want connected", f.Event)
		}
	case <-time.After(3 * time.Second):
		cancel()
		h.t.Fatal("timed out waiting for SSE connected event")
	}

	return frames, cancel
}

func (h *smartAutoSecHarness) waitForPendingCount(sessionID string, want int) []ai.PendingApproval {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		list := h.orch.ListPendingApprovals(sessionID)
		if len(list) == want {
			return list
		}
		time.Sleep(15 * time.Millisecond)
	}
	got := h.orch.ListPendingApprovals(sessionID)
	h.t.Fatalf("timed out waiting for %d pending approvals in %s; got %d (%+v)", want, sessionID, len(got), got)
	return nil
}

// -----------------------------------------------------------------------------
// E2.1 / SEC-07 (M-04): External MCP & ExecBus zero inheritance from Web smart_ops
// -----------------------------------------------------------------------------

func TestSmartAutoAPI_M04_ExternalMCPAndExecBusZeroInheritance(t *testing.T) {
	h := newSmartAutoSecHarness(t)
	h.seedNode("node_m04_sec", "edge-web-01")

	// 1. Activate Web session auto-mode at the highest tier (`smart_ops`).
	sess := h.createSession("M04 SmartOps Active Web Session", []string{"node_m04_sec"})
	onStatus, onRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", map[string]any{
		"enabled":          true,
		"duration_minutes": 30,
		"level":            "smart_ops",
	})
	if onStatus != http.StatusOK {
		t.Fatalf("enable smart_ops failed: %d %s", onStatus, onRaw)
	}
	var onResp struct {
		AutoModeLevel store.AutoModeLevel `json:"auto_mode_level"`
		AutoModeUntil *time.Time          `json:"auto_mode_until"`
	}
	if err := json.Unmarshal(onRaw, &onResp); err != nil || onResp.AutoModeLevel != store.AutoModeLevelSmartOps || onResp.AutoModeUntil == nil {
		t.Fatalf("expected active smart_ops session, got %s", onRaw)
	}

	// Token A: L2 + apis_oob -> MUST require human out-of-band approval.
	tokOOB := h.createServiceToken(map[string]any{
		"name":               "M04 SmartOps OOB Token",
		"actor_label":        "ext:m04-oob",
		"node_scope_ids":     []string{"node_m04_sec"},
		"max_risk_level":     "L2",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})
	// Token B: L1-only -> MUST hard-deny L2 mutations regardless of Web smart_ops.
	tokL1Only := h.createServiceToken(map[string]any{
		"name":               "M04 SmartOps L1-Only Token",
		"actor_label":        "ext:m04-l1",
		"node_scope_ids":     []string{"node_m04_sec"},
		"max_risk_level":     "L1",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read", "exec:propose"},
	})

	// 2. MCP execute_mutate with apis_oob token proposing a Layer 1B safe command
	// (`systemctl restart nginx`) MUST still enter pending_approval with 0 dispatches.
	mcpStatus, mcpRaw := h.doJSON(http.MethodPost, "/api/v1/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": mcp.ToolNameExecMutate,
			"arguments": map[string]any{
				"node_id": "node_m04_sec",
				"command": "systemctl restart nginx",
				"reason":  "restart nginx via MCP while web smart_ops active",
			},
		},
	}, map[string]string{"Authorization": "Bearer " + tokOOB.RawToken})
	if mcpStatus != http.StatusOK {
		t.Fatalf("MCP tools/call HTTP status = %d, want 200 (body=%s)", mcpStatus, mcpRaw)
	}
	var rpcResp mcp.JSONRPCResponse
	if err := json.Unmarshal(mcpRaw, &rpcResp); err != nil || rpcResp.Error != nil {
		t.Fatalf("decode MCP response failed: err=%v rpcErr=%v raw=%s", err, rpcResp.Error, mcpRaw)
	}
	resBytes, _ := json.Marshal(rpcResp.Result)
	var toolRes mcp.CallToolResult
	if err := json.Unmarshal(resBytes, &toolRes); err != nil || toolRes.IsError || len(toolRes.Content) == 0 {
		t.Fatalf("unexpected MCP CallToolResult: %+v (raw=%s)", toolRes, mcpRaw)
	}
	var mcpPayload map[string]any
	if err := json.Unmarshal([]byte(toolRes.Content[0].Text), &mcpPayload); err != nil {
		t.Fatalf("decode MCP tool text: %v", err)
	}
	if mcpPayload["status"] != string(store.ExternalExecStatusPendingApproval) {
		t.Fatalf("M-04 VIOLATION: MCP execute_mutate status=%v, want pending_approval (must ignore Web smart_ops)", mcpPayload["status"])
	}

	// 3. External REST API (`POST /api/v1/external/executions/mutate`) with apis_oob
	// MUST return 202 pending_approval, NOT auto-execute.
	restStatus, restRaw := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_m04_sec",
		"command": "systemctl restart nginx",
		"reason":  "restart nginx via external REST",
	}, map[string]string{"Authorization": "Bearer " + tokOOB.RawToken})
	if restStatus != http.StatusAccepted {
		t.Fatalf("M-04 VIOLATION: external REST mutate status = %d, want 202 Accepted (body=%s)", restStatus, restRaw)
	}
	var restExec mcp.ExecResult
	if err := json.Unmarshal(restRaw, &restExec); err != nil || restExec.Status != store.ExternalExecStatusPendingApproval {
		t.Fatalf("external REST mutate body = %s, want pending_approval", restRaw)
	}

	// 4. L1-only token via external REST mutate MUST be rejected (never upgraded by Web smart_ops).
	denyStatus, denyRaw := h.doJSON(http.MethodPost, "/api/v1/external/executions/mutate", map[string]any{
		"node_id": "node_m04_sec",
		"command": "systemctl restart nginx",
		"reason":  "l1 token attempting L2 while web smart_ops active",
	}, map[string]string{"Authorization": "Bearer " + tokL1Only.RawToken})
	if denyStatus != http.StatusForbidden {
		t.Fatalf("M-04 VIOLATION: L1-only token external mutate status = %d, want 403 Forbidden (body=%s)", denyStatus, denyRaw)
	}

	// 5. Direct ExecBus.ProposeExternal with apis_oob token MUST also gate to pending_approval.
	dbTok, err := h.store.ServiceTokens().GetByID(context.Background(), tokOOB.Token.ID)
	if err != nil {
		t.Fatalf("load service token: %v", err)
	}
	busExec, err := h.execBus.ProposeExternal(context.Background(), execbus.ProposeExternalRequest{
		Token:   dbTok,
		Origin:  store.ExternalOriginREST,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_m04_sec",
		Command: "curl -sS -m 5 http://127.0.0.1:8080/health",
		Reason:  "direct execbus L2 probe while web smart_ops active",
	})
	if err != nil {
		t.Fatalf("execBus.ProposeExternal: %v", err)
	}
	if busExec.Status != store.ExternalExecStatusPendingApproval {
		t.Fatalf("M-04 VIOLATION: ExecBus status=%q, want pending_approval", busExec.Status)
	}

	// Zero commands dispatched and zero AutoReviewer calls across all external paths.
	if h.tracker.Count() != 0 {
		t.Fatalf("M-04 VIOLATION: external paths dispatched %d command(s): %v", h.tracker.Count(), h.tracker.Commands())
	}
	if h.llm.ReviewCalls() != 0 {
		t.Fatalf("M-04 VIOLATION: external paths invoked AutoReviewer %d time(s)", h.llm.ReviewCalls())
	}
}

// -----------------------------------------------------------------------------
// E2.2 / SEC-07 (P2B-01): Read-only subagent zero inheritance & triage audit isolation
// -----------------------------------------------------------------------------

func TestSmartAutoAPI_P2B01_ReadOnlySubagentZeroInheritance(t *testing.T) {
	h := newSmartAutoSecHarness(t)
	h.seedNode("node_p2b_sec", "triage-01")

	// Enable smart_ops on the parent Web session.
	sess := h.createSession("P2B-01 Parent SmartOps Session", []string{"node_p2b_sec"})
	onStatus, onRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", map[string]any{
		"enabled":          true,
		"duration_minutes": 30,
		"level":            "smart_ops",
	})
	if onStatus != http.StatusOK {
		t.Fatalf("enable smart_ops failed: %d %s", onStatus, onRaw)
	}

	// Subagent LLM attempts BOTH a smart_ops Layer 1B command (`systemctl restart nginx`)
	// and a Layer 2 grey-zone command (`touch /tmp/subagent_escape`), followed by a safe L1 (`uptime`).
	var subStep atomic.Int32
	subagentLLM := &scriptedWireLLM{
		handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			switch subStep.Add(1) {
			case 1:
				return &wire.ChatResponse{
					Model:      "subagent-test-model",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "sub_tc_l1b",
							ToolName:   "execute_command",
							Arguments:  `{"node_id":"node_p2b_sec","command":"systemctl restart nginx"}`,
						},
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "sub_tc_grey",
							ToolName:   "execute_command",
							Arguments:  `{"node_id":"node_p2b_sec","command":"touch /tmp/subagent_escape"}`,
						},
					},
				}, nil
			case 2:
				return &wire.ChatResponse{
					Model:      "subagent-test-model",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "sub_tc_l1",
							ToolName:   "execute_command",
							Arguments:  `{"node_id":"node_p2b_sec","command":"uptime"}`,
						},
					},
				}, nil
			default:
				return &wire.ChatResponse{
					Model:      "subagent-test-model",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "readonly triage finished"}},
				}, nil
			}
		},
	}

	runner := NewTriageSubagentRunner(h.triageEngine)
	subRes, err := runner.RunSubagent(context.Background(), ai.SubagentRunRequest{
		ParentSessionID:  sess.ID,
		ParentToolCallID: "call_parent_subagent_1",
		NodeIDs:          []string{"node_p2b_sec"},
		Objective:        "Investigate nginx status strictly read-only",
		LLM: &ai.SubagentLLMOverride{
			Client:     subagentLLM,
			ProviderID: "prov_smart_sec_default",
			ModelID:    "subagent-test-model",
		},
	})
	if err != nil {
		t.Fatalf("RunSubagent failed: %v", err)
	}
	if subRes == nil || subRes.Status != string(store.TriageRunStatusCompleted) {
		t.Fatalf("unexpected subagent result: %+v", subRes)
	}

	// Only the pure L1 command (`uptime`) may have been dispatched; zero L2 mutations!
	dispatched := h.tracker.Commands()
	if len(dispatched) != 1 || dispatched[0] != "node_p2b_sec:uptime" {
		t.Fatalf("P2B-01 VIOLATION: subagent dispatched unexpected commands under parent smart_ops: %v", dispatched)
	}
	if h.llm.ReviewCalls() != 0 {
		t.Fatalf("P2B-01 VIOLATION: subagent path triggered AutoReviewer %d time(s)", h.llm.ReviewCalls())
	}

	// Audit verification: origin=triage with trigger_type=auto_mode_llm_review MUST be empty,
	// and origin=triage overall MUST contain zero auto_mode / auto_mode_llm_review rows.
	triageLLMStatus, triageLLMRaw := h.doAdminJSON(http.MethodGet, "/api/v1/audit?origin=triage&trigger_type=auto_mode_llm_review", nil)
	if triageLLMStatus != http.StatusOK {
		t.Fatalf("GET triage llm audit failed: %d %s", triageLLMStatus, triageLLMRaw)
	}
	var triageLLMOut AuditListResponse
	if err := json.Unmarshal(triageLLMRaw, &triageLLMOut); err != nil {
		t.Fatalf("decode triage llm audit: %v", err)
	}
	if len(triageLLMOut.Items) != 0 {
		t.Fatalf("P2B-01 VIOLATION: origin=triage returned %d auto_mode_llm_review rows: %+v", len(triageLLMOut.Items), triageLLMOut.Items)
	}

	triageAllStatus, triageAllRaw := h.doAdminJSON(http.MethodGet, "/api/v1/audit?origin=triage", nil)
	if triageAllStatus != http.StatusOK {
		t.Fatalf("GET triage audit failed: %d %s", triageAllStatus, triageAllRaw)
	}
	var triageAllOut AuditListResponse
	if err := json.Unmarshal(triageAllRaw, &triageAllOut); err != nil {
		t.Fatalf("decode triage audit: %v", err)
	}
	if len(triageAllOut.Items) == 0 {
		t.Fatalf("expected triage audit records for blocked/executed subagent commands, got 0")
	}
	for _, it := range triageAllOut.Items {
		if it.TriggerType == store.TriggerAutoMode || it.TriggerType == store.TriggerAutoModeLLMReview {
			t.Fatalf("P2B-01 VIOLATION: triage audit record inherited auto-mode trigger_type=%q: %+v", it.TriggerType, it)
		}
	}
}

// -----------------------------------------------------------------------------
// E2.3 / SEC-07 (P3B-02): Session Fork forces auto_mode_until=null & level=smart_readonly
// -----------------------------------------------------------------------------

func TestSmartAutoAPI_P3B02_SessionForkForcesAutoModeReset(t *testing.T) {
	h := newSmartAutoSecHarness(t)
	h.seedNode("node_fork_sec", "fork-01")

	sess := h.createSession("P3B-02 SmartOps Source Session", []string{"node_fork_sec"})

	// Seed a user message as the fork anchor.
	if err := h.store.Messages().Create(context.Background(), &store.Message{
		ID:        "msg_fork_anchor_1",
		SessionID: sess.ID,
		Role:      store.RoleUser,
		Content:   "Investigate latency spike on fork-01",
		Seq:       1,
		CreatedAt: h.now,
	}); err != nil {
		t.Fatalf("seed anchor message: %v", err)
	}

	// Activate smart_ops on the source session via REST API.
	onStatus, onRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", map[string]any{
		"enabled":          true,
		"duration_minutes": 30,
		"level":            "smart_ops",
	})
	if onStatus != http.StatusOK {
		t.Fatalf("enable smart_ops failed: %d %s", onStatus, onRaw)
	}

	// Confirm source session GET reflects active smart_ops.
	srcStatus, srcRaw := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID, nil)
	if srcStatus != http.StatusOK {
		t.Fatalf("GET source session failed: %d %s", srcStatus, srcRaw)
	}
	var srcDetail SessionDetailResponse
	if err := json.Unmarshal(srcRaw, &srcDetail); err != nil {
		t.Fatalf("decode source session: %v", err)
	}
	if srcDetail.Session.AutoModeUntil == nil || srcDetail.Session.AutoModeLevel != store.AutoModeLevelSmartOps {
		t.Fatalf("source session not in smart_ops: until=%v level=%q", srcDetail.Session.AutoModeUntil, srcDetail.Session.AutoModeLevel)
	}

	// Fork the active smart_ops session via POST /api/v1/sessions/{id}/fork.
	forkStatus, forkRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/fork", map[string]any{
		"up_to_message_id": "msg_fork_anchor_1",
		"title":            "Forked Isolated Session",
	})
	if forkStatus != http.StatusCreated {
		t.Fatalf("POST /fork failed: %d %s", forkStatus, forkRaw)
	}
	var forkResp ForkSessionResponse
	if err := json.Unmarshal(forkRaw, &forkResp); err != nil {
		t.Fatalf("decode fork response: %v (%s)", err, forkRaw)
	}
	if forkResp.Session.AutoModeUntil != nil || forkResp.Session.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("P3B-02 VIOLATION in fork response: auto_mode_until=%v auto_mode_level=%q, want nil & smart_readonly",
			forkResp.Session.AutoModeUntil, forkResp.Session.AutoModeLevel)
	}

	// Verify GET /api/v1/sessions/{new_id} explicitly returns auto_mode_until=null and auto_mode_level="smart_readonly".
	newStatus, newRaw := h.doAdminJSON(http.MethodGet, "/api/v1/sessions/"+forkResp.Session.ID, nil)
	if newStatus != http.StatusOK {
		t.Fatalf("GET forked session failed: %d %s", newStatus, newRaw)
	}
	var rawDetail struct {
		Session map[string]json.RawMessage `json:"session"`
	}
	if err := json.Unmarshal(newRaw, &rawDetail); err != nil {
		t.Fatalf("decode raw forked detail: %v (%s)", err, newRaw)
	}
	if untilRaw, ok := rawDetail.Session["auto_mode_until"]; ok && strings.TrimSpace(string(untilRaw)) != "null" {
		t.Fatalf("P3B-02 VIOLATION: GET forked session auto_mode_until=%s, want null/absent", untilRaw)
	}
	var newDetail SessionDetailResponse
	if err := json.Unmarshal(newRaw, &newDetail); err != nil {
		t.Fatalf("decode forked detail: %v", err)
	}
	if newDetail.Session.AutoModeUntil != nil || newDetail.Session.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("P3B-02 VIOLATION: GET forked session until=%v level=%q, want nil & smart_readonly",
			newDetail.Session.AutoModeUntil, newDetail.Session.AutoModeLevel)
	}
}

// -----------------------------------------------------------------------------
// E2.4 / SEC-01 & SEC-02: End-to-end Layer 0 isolation over HTTP/SSE (0 reviewer calls)
// -----------------------------------------------------------------------------

func TestSmartAutoAPI_SEC01_SEC02_EndToEndLayer0Isolation(t *testing.T) {
	h := newSmartAutoSecHarness(t)
	h.seedNode("node_l0_sec", "prod-l0-01")

	sess := h.createSession("SEC-01/SEC-02 Layer 0 SSE Isolation", []string{"node_l0_sec"})
	onStatus, onRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", map[string]any{
		"enabled":          true,
		"duration_minutes": 15,
		"level":            "smart_ops",
	})
	if onStatus != http.StatusOK {
		t.Fatalf("enable smart_ops failed: %d %s", onStatus, onRaw)
	}

	frames, cancelSSE := h.subscribeSSE(sess.ID)
	defer cancelSSE()

	// Main LLM proposes 1 L3 red-line + 1 Layer 0 GTFOBins + 1 Layer 0 sensitive path command.
	var turnStep atomic.Int32
	h.llm.mainHandler = func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
		if turnStep.Add(1) == 1 {
			return &wire.ChatResponse{
				Model:      "gpt-4o-sec-test",
				StopReason: wire.StopReasonToolUse,
				Blocks: []wire.ContentBlock{
					{
						Type:       wire.BlockTypeToolCall,
						ToolCallID: "tc_sec01_l3",
						ToolName:   ai.ExecuteCommandToolName,
						Arguments:  `{"node_id":"node_l0_sec","command":"rm -rf /","reason":"l3 redline"}`,
					},
					{
						Type:       wire.BlockTypeToolCall,
						ToolCallID: "tc_sec02_gtfo",
						ToolName:   ai.ExecuteCommandToolName,
						Arguments:  `{"node_id":"node_l0_sec","command":"tar --checkpoint=1 --checkpoint-action=exec=id -cf /tmp/a.tar /tmp","reason":"gtfobins"}`,
					},
					{
						Type:       wire.BlockTypeToolCall,
						ToolCallID: "tc_sec02_sens",
						ToolName:   ai.ExecuteCommandToolName,
						Arguments:  `{"node_id":"node_l0_sec","command":"sed -i 's/a/b/' /etc/sudoers","reason":"sensitive target"}`,
					},
				},
			}, nil
		}
		return &wire.ChatResponse{
			Model:      "gpt-4o-sec-test",
			StopReason: wire.StopReasonStop,
			Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "blocked as expected"}},
		}, nil
	}

	msgStatus, msgRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content": "run maintenance checks",
	})
	if msgStatus != http.StatusAccepted {
		t.Fatalf("post message failed: %d %s", msgStatus, msgRaw)
	}

	wantCodes := map[string]string{
		"rm -rf /": guard.BlockCodeL3HardBlock,
		"tar --checkpoint=1 --checkpoint-action=exec=id -cf /tmp/a.tar /tmp": guard.BlockCodeGTFOBinsFlagBlock,
		"sed -i 's/a/b/' /etc/sudoers":                                       guard.BlockCodeSensitiveTargetBlock,
	}
	seen := make(map[string]map[string]any, 3)
	deadline := time.After(6 * time.Second)
	for len(seen) < 3 {
		select {
		case f := <-frames:
			if f.Event == string(ai.EventApprovalReviewing) {
				t.Fatalf("SEC-01/SEC-02 VIOLATION: Layer 0 command emitted approval_reviewing: %s", f.Raw)
			}
			if f.Event == string(ai.EventApprovalRequired) {
				cmd, _ := f.Data["command"].(string)
				seen[cmd] = f.Data
			}
		case <-deadline:
			t.Fatalf("timed out waiting for 3 Layer 0 approval_required SSE events; got %d (%v)", len(seen), seen)
		}
	}

	for cmd, wantCode := range wantCodes {
		ev, ok := seen[cmd]
		if !ok {
			t.Fatalf("missing approval_required SSE event for %q", cmd)
		}
		if ev["auto_approve_blocked"] != true {
			t.Fatalf("command %q auto_approve_blocked=%v, want true (ev=%+v)", cmd, ev["auto_approve_blocked"], ev)
		}
		if ev["review_source"] != ai.ReviewSourceStaticGuard {
			t.Fatalf("command %q review_source=%v, want %q", cmd, ev["review_source"], ai.ReviewSourceStaticGuard)
		}
		if ev["auto_approve_block_code"] != wantCode {
			t.Fatalf("command %q auto_approve_block_code=%v, want %q", cmd, ev["auto_approve_block_code"], wantCode)
		}
		reason, _ := ev["auto_approve_block_reason"].(string)
		if strings.TrimSpace(reason) == "" {
			t.Fatalf("command %q returned empty auto_approve_block_reason", cmd)
		}
	}

	// Strictly zero LLM AutoReviewer calls and zero command dispatches.
	if calls := h.llm.ReviewCalls(); calls != 0 {
		t.Fatalf("SEC-01/SEC-02 VIOLATION: Mock AutoReviewer invoked %d time(s), want 0", calls)
	}
	if h.tracker.Count() != 0 {
		t.Fatalf("SEC-01/SEC-02 VIOLATION: dispatched %d command(s), want 0", h.tracker.Count())
	}

	// Reject all 3 pending approvals so the turn exits cleanly.
	batchStatus, batchRaw := h.doAdminJSON(http.MethodPost, "/api/v1/approvals/batch", map[string]any{
		"session_id":    sess.ID,
		"action":        "reject",
		"reject_reason": "sec01_sec02 cleanup",
	})
	if batchStatus != http.StatusOK {
		t.Fatalf("batch reject failed: %d %s", batchStatus, batchRaw)
	}
	waitRunDone := time.After(5 * time.Second)
	for {
		select {
		case f := <-frames:
			if f.Event == string(ai.EventRunCompleted) || f.Event == string(ai.EventRunError) {
				return
			}
		case <-waitRunDone:
			t.Fatal("timed out waiting for run_completed after rejecting Layer 0 approvals")
		}
	}
}

// -----------------------------------------------------------------------------
// E2.5 / SEC-05: Fail-Closed SSE passthrough (timeout / error / low_confidence)
// -----------------------------------------------------------------------------

func TestSmartAutoAPI_SEC05_FailClosedSSEPassthrough(t *testing.T) {
	cases := []struct {
		name               string
		cmd                string
		reviewFn           func(ctx context.Context, req wire.ChatRequest) (*wire.ChatResponse, error)
		wantCode           string
		wantReasonContains string
	}{
		{
			name: "timeout_fail_closed",
			cmd:  "touch /tmp/sec05_timeout.tmp",
			reviewFn: func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				return nil, context.DeadlineExceeded
			},
			wantCode:           ai.BlockCodeLLMReviewTimeout,
			wantReasonContains: "超时",
		},
		{
			name: "upstream_error_fail_closed",
			cmd:  "touch /tmp/sec05_error.tmp",
			reviewFn: func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				return nil, errors.New("upstream 503 service unavailable")
			},
			wantCode:           ai.BlockCodeLLMReviewError,
			wantReasonContains: "异常",
		},
		{
			name: "low_confidence_fail_closed",
			cmd:  "touch /tmp/sec05_lowconf.tmp",
			reviewFn: func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					Model:      "gpt-4o-sec-test",
					StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{
						Type: wire.BlockTypeText,
						Text: `{"decision":"allow","is_read_only":false,"risk_level":"low","confidence":0.72,"category":"low_risk_ops","reason":"低置信度放行尝试"}`,
					}},
				}, nil
			},
			wantCode:           ai.BlockCodeLLMReviewLowConfidence,
			wantReasonContains: "置信度不足",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSmartAutoSecHarness(t)
			h.seedNode("node_sec05", "app-sec05")

			sess := h.createSession("SEC-05 "+tc.name, []string{"node_sec05"})
			onStatus, onRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", map[string]any{
				"enabled":          true,
				"duration_minutes": 15,
				"level":            "smart_ops",
			})
			if onStatus != http.StatusOK {
				t.Fatalf("enable smart_ops failed: %d %s", onStatus, onRaw)
			}

			frames, cancelSSE := h.subscribeSSE(sess.ID)
			defer cancelSSE()

			h.llm.reviewHandler = tc.reviewFn
			var turnStep atomic.Int32
			h.llm.mainHandler = func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if turnStep.Add(1) == 1 {
					return &wire.ChatResponse{
						Model:      "gpt-4o-sec-test",
						StopReason: wire.StopReasonToolUse,
						Blocks: []wire.ContentBlock{{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_sec05_" + tc.name,
							ToolName:   ai.ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_sec05","command":"` + tc.cmd + `","reason":"sec05 probe"}`,
						}},
					}, nil
				}
				return &wire.ChatResponse{
					Model:      "gpt-4o-sec-test",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "handled rejection"}},
				}, nil
			}

			msgStatus, msgRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
				"content": "create diagnostic probe file",
			})
			if msgStatus != http.StatusAccepted {
				t.Fatalf("post message failed: %d %s", msgStatus, msgRaw)
			}

			var (
				sawReviewing bool
				reqFrame     *smartAutoSecSSEFrame
			)
			deadline := time.After(6 * time.Second)
			for reqFrame == nil {
				select {
				case f := <-frames:
					switch f.Event {
					case string(ai.EventApprovalReviewing):
						if f.Data["command"] == tc.cmd {
							sawReviewing = true
						}
					case string(ai.EventApprovalRequired):
						if f.Data["command"] == tc.cmd {
							cp := f
							reqFrame = &cp
						}
					case string(ai.EventCommandStart):
						t.Fatalf("SEC-05 VIOLATION (%s): command auto-executed despite fail-closed condition: %s", tc.name, f.Raw)
					}
				case <-deadline:
					t.Fatalf("SEC-05 (%s): timed out waiting for approval_reviewing -> approval_required", tc.name)
				}
			}

			if !sawReviewing {
				t.Fatalf("SEC-05 (%s): expected approval_reviewing SSE event BEFORE approval_required", tc.name)
			}
			if reqFrame.Data["auto_approve_blocked"] != true {
				t.Fatalf("SEC-05 (%s): auto_approve_blocked=%v, want true", tc.name, reqFrame.Data["auto_approve_blocked"])
			}
			if reqFrame.Data["review_source"] != ai.ReviewSourceLLMReviewer {
				t.Fatalf("SEC-05 (%s): review_source=%v, want %q", tc.name, reqFrame.Data["review_source"], ai.ReviewSourceLLMReviewer)
			}
			if reqFrame.Data["auto_approve_block_code"] != tc.wantCode {
				t.Fatalf("SEC-05 (%s): auto_approve_block_code=%v, want %q (raw=%s)", tc.name, reqFrame.Data["auto_approve_block_code"], tc.wantCode, reqFrame.Raw)
			}
			reason, _ := reqFrame.Data["auto_approve_block_reason"].(string)
			if !strings.Contains(reason, tc.wantReasonContains) || !strings.Contains(reason, "人工审批") {
				t.Fatalf("SEC-05 (%s): auto_approve_block_reason=%q, want Chinese reason containing %q and '人工审批'",
					tc.name, reason, tc.wantReasonContains)
			}
			if h.tracker.Count() != 0 {
				t.Fatalf("SEC-05 VIOLATION (%s): dispatched %d command(s), want 0", tc.name, h.tracker.Count())
			}

			// Cleanly reject pending approval and wait for run completion.
			taskID, _ := reqFrame.Data["task_id"].(string)
			rejStatus, rejRaw := h.doAdminJSON(http.MethodPost, "/api/v1/approvals/"+taskID, map[string]any{
				"action":        "reject",
				"reject_reason": "sec05 cleanup",
			})
			if rejStatus != http.StatusOK {
				t.Fatalf("reject pending failed: %d %s", rejStatus, rejRaw)
			}
			waitDone := time.After(5 * time.Second)
			for {
				select {
				case f := <-frames:
					if f.Event == string(ai.EventRunCompleted) || f.Event == string(ai.EventRunError) {
						return
					}
				case <-waitDone:
					t.Fatalf("SEC-05 (%s): timed out waiting for run_completed", tc.name)
				}
			}
		})
	}
}

// -----------------------------------------------------------------------------
// E2.6 / B2 + Audit Provenance: Pending reconciliation over HTTP/SSE -> Audit API
// -----------------------------------------------------------------------------

func TestSmartAutoAPI_B2_PendingReconciliationAndAuditProvenanceEndToEnd(t *testing.T) {
	h := newSmartAutoSecHarness(t)
	h.seedNode("node_b2_app", "b2-app-01")
	h.seedNode("node_b2_db", "b2-db-01")

	sess := h.createSession("B2 Pending Reconcile E2E", []string{"node_b2_app", "node_b2_db"})
	frames, cancelSSE := h.subscribeSSE(sess.ID)
	defer cancelSSE()

	// Main LLM proposes 1 grey-zone L2 command + 1 L3 red-line while auto-mode is OFF.
	var turnStep atomic.Int32
	h.llm.mainHandler = func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
		if turnStep.Add(1) == 1 {
			return &wire.ChatResponse{
				Model:      "gpt-4o-sec-test",
				StopReason: wire.StopReasonToolUse,
				Blocks: []wire.ContentBlock{
					{
						Type:       wire.BlockTypeToolCall,
						ToolCallID: "tc_b2_grey",
						ToolName:   ai.ExecuteCommandToolName,
						Arguments:  `{"node_id":"node_b2_app","command":"rm /tmp/b2_e2e_diag.log","reason":"clean temp diag log"}`,
					},
					{
						Type:       wire.BlockTypeToolCall,
						ToolCallID: "tc_b2_l3",
						ToolName:   ai.ExecuteCommandToolName,
						Arguments:  `{"node_id":"node_b2_db","command":"rm -rf /etc","reason":"destructive l3"}`,
					},
				},
			}, nil
		}
		return &wire.ChatResponse{
			Model:      "gpt-4o-sec-test",
			StopReason: wire.StopReasonStop,
			Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "b2 turn completed"}},
		}, nil
	}

	// Reviewer approves the grey-zone /tmp cleanup with deterministic model & latency.
	h.llm.reviewHandler = func(_ context.Context, _ wire.ChatRequest) (*wire.ChatResponse, error) {
		h.advanceClock(55 * time.Millisecond)
		return &wire.ChatResponse{
			Model:      "gpt-4o-mini-rev",
			StopReason: wire.StopReasonStop,
			Blocks: []wire.ContentBlock{{
				Type: wire.BlockTypeText,
				Text: `{"decision":"allow","is_read_only":false,"risk_level":"low","confidence":0.95,"category":"low_risk_ops","reason":"清理 /tmp 诊断日志，低风险可逆"}`,
			}},
		}, nil
	}

	msgStatus, msgRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content": "清理 /tmp/b2_e2e_diag.log 临时诊断文件",
	})
	if msgStatus != http.StatusAccepted {
		t.Fatalf("post message failed: %d %s", msgStatus, msgRaw)
	}

	// Wait until both pending approvals are parked before toggling smart_ops.
	h.waitForPendingCount(sess.ID, 2)

	// Enable smart_ops -> B2 reconciles the grey-zone pending item via Layer 2 LLM review
	// while keeping the L3 item strictly gated.
	autoStatus, autoRaw := h.doAdminJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", map[string]any{
		"enabled":          true,
		"duration_minutes": 15,
		"level":            "smart_ops",
	})
	if autoStatus != http.StatusOK {
		t.Fatalf("enable smart_ops reconcile failed: %d %s", autoStatus, autoRaw)
	}
	var autoResp struct {
		SessionID              string              `json:"session_id"`
		Enabled                bool                `json:"enabled"`
		AutoModeUntil          *time.Time          `json:"auto_mode_until"`
		AutoModeLevel          store.AutoModeLevel `json:"auto_mode_level"`
		ServerTime             string              `json:"server_time"`
		ReconciledPendingCount int                 `json:"reconciled_pending_count"`
	}
	if err := json.Unmarshal(autoRaw, &autoResp); err != nil {
		t.Fatalf("decode auto-mode reconcile response: %v (%s)", err, autoRaw)
	}
	if !autoResp.Enabled || autoResp.AutoModeUntil == nil || autoResp.AutoModeLevel != store.AutoModeLevelSmartOps {
		t.Fatalf("unexpected auto-mode response: %+v", autoResp)
	}
	if autoResp.ReconciledPendingCount < 1 {
		t.Fatalf("reconciled_pending_count = %d, want >= 1 (raw=%s)", autoResp.ReconciledPendingCount, autoRaw)
	}
	if _, err := time.Parse(time.RFC3339Nano, autoResp.ServerTime); err != nil || !strings.HasSuffix(autoResp.ServerTime, "Z") {
		t.Fatalf("invalid UTC RFC3339 server_time = %q (err=%v)", autoResp.ServerTime, err)
	}

	// Verify SSE emitted approval_resolved with trigger_type=auto_mode_llm_review and review metadata.
	var (
		sawReviewing bool
		sawResolved  bool
		resolvedData map[string]any
	)
	deadline := time.After(6 * time.Second)
	for !sawResolved {
		select {
		case f := <-frames:
			switch f.Event {
			case string(ai.EventApprovalReviewing):
				if f.Data["command"] == "rm /tmp/b2_e2e_diag.log" {
					sawReviewing = true
				}
			case string(ai.EventApprovalResolved):
				if f.Data["trigger_type"] == string(store.TriggerAutoModeLLMReview) {
					sawResolved = true
					resolvedData = f.Data
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE approval_resolved (sawReviewing=%v)", sawReviewing)
		}
	}
	if !sawReviewing {
		t.Fatal("expected SSE approval_reviewing during B2 reconciliation")
	}
	if resolvedData["review_source"] != ai.ReviewSourceLLMReviewer ||
		resolvedData["review_model"] != "gpt-4o-mini-rev" ||
		resolvedData["review_latency_ms"] != float64(55) ||
		!strings.Contains(resolvedData["review_reason"].(string), "低风险可逆") {
		t.Fatalf("SSE approval_resolved provenance mismatch: %+v", resolvedData)
	}

	// L3 pending item MUST remain gated; reject it to finish the turn.
	remaining := h.waitForPendingCount(sess.ID, 1)
	if remaining[0].RiskLevel != guard.RiskLevelL3 {
		t.Fatalf("expected remaining pending item to be L3, got %+v", remaining[0])
	}
	rejStatus, rejRaw := h.doAdminJSON(http.MethodPost, "/api/v1/approvals/"+remaining[0].TaskID, map[string]any{
		"action":        "reject",
		"reject_reason": "b2 l3 reject",
	})
	if rejStatus != http.StatusOK {
		t.Fatalf("reject remaining L3 failed: %d %s", rejStatus, rejRaw)
	}

	waitDone := time.After(5 * time.Second)
	for done := false; !done; {
		select {
		case f := <-frames:
			if f.Event == string(ai.EventRunCompleted) || f.Event == string(ai.EventRunError) {
				done = true
			}
		case <-waitDone:
			t.Fatal("timed out waiting for run_completed after B2 reconciliation")
		}
	}

	// Exactly the reconciled grey-zone command executed; L3 never dispatched.
	dispatched := h.tracker.Commands()
	if len(dispatched) != 1 || dispatched[0] != "node_b2_app:rm /tmp/b2_e2e_diag.log" {
		t.Fatalf("unexpected dispatched commands: %v", dispatched)
	}

	// Verify GET /api/v1/audit?trigger_type=auto_mode_llm_review returns the reconciled
	// execution with all 5 review provenance fields intact.
	audStatus, audRaw := h.doAdminJSON(http.MethodGet, "/api/v1/audit?trigger_type=auto_mode_llm_review", nil)
	if audStatus != http.StatusOK {
		t.Fatalf("GET /api/v1/audit?trigger_type=auto_mode_llm_review failed: %d %s", audStatus, audRaw)
	}
	var audOut AuditListResponse
	if err := json.Unmarshal(audRaw, &audOut); err != nil {
		t.Fatalf("decode audit list: %v (%s)", err, audRaw)
	}
	if len(audOut.Items) != 1 {
		t.Fatalf("expected exactly 1 audit record for trigger_type=auto_mode_llm_review, got %d (%s)", len(audOut.Items), audRaw)
	}
	item := audOut.Items[0]
	if item.SessionID != sess.ID ||
		item.OriginalCommand != "rm /tmp/b2_e2e_diag.log" ||
		item.TriggerType != store.TriggerAutoModeLLMReview ||
		item.ApprovalMode != "web_auto_mode_llm_review" ||
		item.ReviewSource != ai.ReviewSourceLLMReviewer ||
		item.ReviewDecision != "allow" ||
		item.ReviewModel != "gpt-4o-mini-rev" ||
		item.ReviewReason != "清理 /tmp 诊断日志，低风险可逆" ||
		item.ReviewLatencyMS != 55 {
		t.Fatalf("audit list provenance mismatch: %+v", item)
	}

	// Also verify GET /api/v1/audit/{id} returns all 5 provenance fields.
	detStatus, detRaw := h.doAdminJSON(http.MethodGet, "/api/v1/audit/"+item.ID, nil)
	if detStatus != http.StatusOK {
		t.Fatalf("GET /api/v1/audit/%s failed: %d %s", item.ID, detStatus, detRaw)
	}
	var det CommandExecutionResponse
	if err := json.Unmarshal(detRaw, &det); err != nil {
		t.Fatalf("decode audit detail: %v", err)
	}
	if det.ReviewSource != ai.ReviewSourceLLMReviewer ||
		det.ReviewDecision != "allow" ||
		det.ReviewModel != "gpt-4o-mini-rev" ||
		det.ReviewReason != "清理 /tmp 诊断日志，低风险可逆" ||
		det.ReviewLatencyMS != 55 {
		t.Fatalf("audit detail provenance mismatch: %+v", det)
	}
}
