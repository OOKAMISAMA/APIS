package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch2_SEC07_ProviderEditUsesColumnUpdateAndPreservesOAuth(t *testing.T) {
	handler, st, bearerToken, _ := newBatch1APIServer(t, 0x51)
	ctx := context.Background()

	exp := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	prov := &store.LLMProvider{
		ID:                   "llm_batch2_codex",
		Name:                 "Codex Original",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api/codex",
		OAuthTokensEncrypted: "v1:tok-initial",
		OAuthAccountID:       "acct_1234567890",
		OAuthExpiresAt:       &exp,
		ModelID:              "gpt-5-codex",
		Temperature:          0.1,
		MaxToolSteps:         15,
		ExtraConfigJSON:      "{}",
		IsDefault:            true,
	}
	if err := st.LLMProviders().Create(ctx, prov); err != nil {
		t.Fatalf("Create provider: %v", err)
	}

	// Revoke OAuth first, then edit provider name; name updates while OAuth stays disconnected.
	revokeReq := httptest.NewRequest(http.MethodDelete, "/api/v1/settings/llm-providers/llm_batch2_codex/oauth", nil)
	revokeReq.Header.Set("Authorization", "Bearer "+bearerToken)
	revokeRec := httptest.NewRecorder()
	handler.ServeHTTP(revokeRec, revokeReq)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("DELETE oauth status = %d, body=%s", revokeRec.Code, revokeRec.Body.String())
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/llm-providers/llm_batch2_codex", strings.NewReader(`{"name":"Codex Renamed","max_tool_steps":20}`))
	putReq.Header.Set("Authorization", "Bearer "+bearerToken)
	putReq.Header.Set("Content-Type", "application/json")
	putRec := httptest.NewRecorder()
	handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT provider status = %d, body=%s", putRec.Code, putRec.Body.String())
	}

	got, err := st.LLMProviders().GetByID(ctx, prov.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Name != "Codex Renamed" || got.MaxToolSteps != 20 {
		t.Fatalf("unexpected updated metadata: %+v", got)
	}
	if got.OAuthTokensEncrypted != "" || got.OAuthAccountID != "" || got.OAuthExpiresAt != nil {
		t.Fatalf("OAuth tokens unexpectedly present after revoke+edit: %+v", got)
	}
}

func TestBatch2_BUG03_ConcurrentPatchAndDisableAutoMode(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	clk := newFakeClock()
	disp := &noopDispatcher{}
	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	srv, err := api.NewServer(api.ServerConfig{
		Store:        st,
		Orchestrator: orch,
		MasterKey:    bytes.Repeat([]byte{0x52}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	handler := srv.Handler()

	// Setup auth
	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"password":"Batch2Password#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	var tok api.AuthTokenResponse
	_ = json.Unmarshal(setupRec.Body.Bytes(), &tok)

	// Create session and enable auto mode
	now := clk.Now()
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        "sess_bug03_api",
		Title:     "Initial",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	if _, err := orch.EnableAutoMode(ctx, "sess_bug03_api", 30*time.Minute); err != nil {
		t.Fatalf("EnableAutoMode: %v", err)
	}

	// Run concurrent PATCH title requests alongside DisableAutoMode.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/sessions/sess_bug03_api", strings.NewReader(fmt.Sprintf(`{"title":"Title %d"}`, idx)))
			req.Header.Set("Authorization", "Bearer "+tok.Token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
		}()
	}
	disableReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/sess_bug03_api/auto-mode", strings.NewReader(`{"enabled":false}`))
	disableReq.Header.Set("Authorization", "Bearer "+tok.Token)
	disableReq.Header.Set("Content-Type", "application/json")
	disableRec := httptest.NewRecorder()
	handler.ServeHTTP(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("Disable auto-mode status = %d, body=%s", disableRec.Code, disableRec.Body.String())
	}
	wg.Wait()

	finalSess, err := st.Sessions().GetByID(ctx, "sess_bug03_api")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if finalSess.AutoModeUntil != nil {
		t.Fatalf("BUG-03 reproduced via API: disabled auto_mode_until was resurrected to %v", *finalSess.AutoModeUntil)
	}
}

func TestBatch2_BUG04_RemoveNodeRevokesPendingApproval_And_SubmitReturns409(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	clk := newFakeClock()
	now := clk.Now()
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          "node_b4",
		Name:        "app-b4",
		SecretHash:  "hash",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        "sess_b4",
		Title:     "BUG-04 Session",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  "sess_b4",
		NodeID:     "node_b4",
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("add node: %v", err)
	}

	disp := &onlineStubDispatcher{onlineNodes: map[string]bool{"node_b4": true}}
	stepIdx := 0
	stubLLM := &funcLLMClient{
		streamFn: func(ctx context.Context, req ai.ChatRequest) (*ai.ChatResponse, error) {
			stepIdx++
			if stepIdx == 1 {
				return &ai.ChatResponse{
					ToolCalls: []ai.ToolCall{{
						ID:   "tc_b4_1",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"node_b4","command":"systemctl restart nginx","reason":"restart"}`,
						},
					}},
				}, nil
			}
			return &ai.ChatResponse{Content: "finished"}, nil
		},
	}

	approvalCh := make(chan ai.PendingApproval, 4)
	resolvedCh := make(chan ai.Event, 4)
	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  stubLLM,
		Now:        clk.Now,
		EventSink: func(ev ai.Event) {
			if ev.Type == ai.EventApprovalRequired && ev.Approval != nil {
				approvalCh <- *ev.Approval
			}
			if ev.Type == ai.EventApprovalResolved {
				resolvedCh <- ev
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	srv, err := api.NewServer(api.ServerConfig{
		Store:        st,
		Orchestrator: orch,
		MasterKey:    bytes.Repeat([]byte{0x53}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	handler := srv.Handler()

	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"password":"Batch2Password#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	var tok api.AuthTokenResponse
	_ = json.Unmarshal(setupRec.Body.Bytes(), &tok)

	// Part A: DELETE /sessions/{id}/nodes/{nodeId} actively revokes pending approval and emits approval_resolved.
	runDone := make(chan error, 1)
	go func() {
		_, err := orch.RunTurn(ctx, "sess_b4", "restart nginx", ai.RunOptions{})
		runDone <- err
	}()

	var pending ai.PendingApproval
	select {
	case pending = <-approvalCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pending approval")
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/sessions/sess_b4/nodes/node_b4", nil)
	delReq.Header.Set("Authorization", "Bearer "+tok.Token)
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE session node status = %d, body=%s", delRec.Code, delRec.Body.String())
	}

	select {
	case ev := <-resolvedCh:
		if ev.TaskID != pending.TaskID || ev.Action != ai.ApprovalActionReject {
			t.Fatalf("unexpected approval_resolved event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected approval_resolved SSE event when removing node with pending approval")
	}
	if err := <-runDone; err != nil {
		t.Fatalf("RunTurn after node removal failed: %v", err)
	}
	if disp.dispatchCount != 0 {
		t.Fatalf("expected 0 dispatches after node removal, got %d", disp.dispatchCount)
	}

	// Part B: Race case where node is removed directly from DB before SubmitApproval -> API MUST return 409 Conflict!
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  "sess_b4",
		NodeID:     "node_b4",
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("re-add node: %v", err)
	}
	stepIdx = 0
	go func() {
		_, err := orch.RunTurn(ctx, "sess_b4", "restart nginx again", ai.RunOptions{})
		runDone <- err
	}()
	select {
	case pending = <-approvalCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second pending approval")
	}
	if err := st.Sessions().RemoveNode(ctx, "sess_b4", "node_b4"); err != nil {
		t.Fatalf("direct RemoveNode: %v", err)
	}

	appReq := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/"+pending.TaskID, strings.NewReader(`{"action":"approve"}`))
	appReq.Header.Set("Authorization", "Bearer "+tok.Token)
	appReq.Header.Set("Content-Type", "application/json")
	appRec := httptest.NewRecorder()
	handler.ServeHTTP(appRec, appReq)
	if appRec.Code != http.StatusConflict {
		t.Fatalf("POST /approvals/{taskId} for removed node status = %d, want 409 Conflict; body=%s", appRec.Code, appRec.Body.String())
	}
	if err := <-runDone; err != nil {
		t.Fatalf("second RunTurn failed: %v", err)
	}
	if disp.dispatchCount != 0 {
		t.Fatalf("expected 0 dispatches after 409 rejection, got %d", disp.dispatchCount)
	}
}

func TestBatch2_BUG05_LargeMaxStepsAndUnpausedContinueRejected(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	clk := newFakeClock()
	now := clk.Now()
	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:              "llm_b5",
		Name:            "Limited Provider",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.com/v1",
		ModelID:         "gpt-4o",
		Temperature:     0.1,
		MaxToolSteps:    5,
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        "sess_b5",
		Title:     "BUG-05 Session",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      st,
		Dispatcher: &noopDispatcher{},
		Guard:      guard.NewDefault(),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	srv, err := api.NewServer(api.ServerConfig{
		Store:        st,
		Orchestrator: orch,
		MasterKey:    bytes.Repeat([]byte{0x54}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	handler := srv.Handler()

	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"password":"Batch2Password#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	var tok api.AuthTokenResponse
	_ = json.Unmarshal(setupRec.Body.Bytes(), &tok)

	// 1) max_steps exceeding global cap (1000 > 100) -> 400
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/sess_b5/messages", strings.NewReader(`{"content":"hi","max_steps":1000}`))
	req1.Header.Set("Authorization", "Bearer "+tok.Token)
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusBadRequest {
		t.Fatalf("max_steps=1000 status = %d, want 400; body=%s", rec1.Code, rec1.Body.String())
	}

	// 2) max_steps exceeding provider cap (10 > 5) -> 400
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/sess_b5/messages", strings.NewReader(`{"content":"hi","max_steps":10}`))
	req2.Header.Set("Authorization", "Bearer "+tok.Token)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("max_steps=10 (> provider 5) status = %d, want 400; body=%s", rec2.Code, rec2.Body.String())
	}

	// 3) continue with extra_steps exceeding cap -> 400
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/sess_b5/continue", strings.NewReader(`{"extra_steps":500}`))
	req3.Header.Set("Authorization", "Bearer "+tok.Token)
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("extra_steps=500 status = %d, want 400; body=%s", rec3.Code, rec3.Body.String())
	}

	// 4) continue when session is NOT paused_step_limit -> 409 Conflict
	req4 := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/sess_b5/continue", strings.NewReader(`{"extra_steps":3}`))
	req4.Header.Set("Authorization", "Bearer "+tok.Token)
	req4.Header.Set("Content-Type", "application/json")
	rec4 := httptest.NewRecorder()
	handler.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusConflict {
		t.Fatalf("unpaused continue status = %d, want 409 Conflict; body=%s", rec4.Code, rec4.Body.String())
	}
}

func TestBatch2_BUG02_SSE_LastEventIDReplay_And_ResyncRequiredOnOverflowOrGap(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	clk := newFakeClock()
	broker := api.NewSSEBroker()
	srv, err := api.NewServer(api.ServerConfig{
		Store:     st,
		SSEBroker: broker,
		MasterKey: bytes.Repeat([]byte{0x55}, 32),
		Now:       clk.Now,
		StartedAt: clk.Now(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Setup auth
	setupResp, err := http.Post(ts.URL+"/api/v1/auth/setup", "application/json", strings.NewReader(`{"password":"Batch2Password#2026"}`))
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	var tok api.AuthTokenResponse
	_ = json.NewDecoder(setupResp.Body).Decode(&tok)
	_ = setupResp.Body.Close()

	// Publish 3 events before client connects with last_event_id=1 -> should replay events 2 and 3!
	broker.Publish("run_started", "sess_r", map[string]any{"session_id": "sess_r", "seq": 1})
	broker.Publish("assistant_message", "sess_r", map[string]any{"session_id": "sess_r", "seq": 2})
	broker.Publish("run_completed", "sess_r", map[string]any{"session_id": "sess_r", "seq": 3})

	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/events?session_id=sess_r&last_event_id=1", nil)
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /events replay: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	var seenEvents []string
	for len(seenEvents) < 3 && scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			seenEvents = append(seenEvents, strings.TrimPrefix(line, "event: "))
		}
	}
	if len(seenEvents) < 3 || seenEvents[0] != "connected" || seenEvents[1] != "assistant_message" || seenEvents[2] != "run_completed" {
		t.Fatalf("expected [connected, assistant_message, run_completed] via Last-Event-ID replay, got %v", seenEvents)
	}

	// Now overflow the 256-event replay buffer and connect with stale last_event_id=1 -> must receive resync_required!
	for i := 0; i < 300; i++ {
		broker.Publish("assistant_delta", "sess_r", map[string]any{"session_id": "sess_r", "i": i})
	}
	gapCtx, gapCancel := context.WithTimeout(ctx, 3*time.Second)
	defer gapCancel()
	gapReq, _ := http.NewRequestWithContext(gapCtx, http.MethodGet, ts.URL+"/api/v1/events?session_id=sess_r&last_event_id=1", nil)
	gapReq.Header.Set("Authorization", "Bearer "+tok.Token)
	gapResp, err := http.DefaultClient.Do(gapReq)
	if err != nil {
		t.Fatalf("GET /events gap: %v", err)
	}
	defer gapResp.Body.Close()

	gapScanner := bufio.NewScanner(gapResp.Body)
	var gapEvents []string
	var gapData string
	for gapScanner.Scan() {
		line := gapScanner.Text()
		if strings.HasPrefix(line, "event: ") {
			gapEvents = append(gapEvents, strings.TrimPrefix(line, "event: "))
			continue
		}
		if len(gapEvents) == 2 && strings.HasPrefix(line, "data: ") {
			gapData = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if len(gapEvents) < 2 || gapEvents[1] != "resync_required" || !strings.Contains(gapData, "history_gap") {
		t.Fatalf("expected resync_required(history_gap), got events=%v data=%q", gapEvents, gapData)
	}
}

type noopDispatcher struct{}

func (d *noopDispatcher) DispatchCommand(context.Context, string, protocol.ExecReqPayload, hub.TaskHandler) (ai.DispatchedTask, error) {
	return nil, fmt.Errorf("unexpected dispatch")
}
func (d *noopDispatcher) CancelCommand(context.Context, string, string) error { return nil }
func (d *noopDispatcher) GetNodeState(string) (hub.NodeState, bool)           { return hub.NodeState{}, false }

type onlineStubDispatcher struct {
	onlineNodes   map[string]bool
	dispatchCount int
}

func (d *onlineStubDispatcher) DispatchCommand(context.Context, string, protocol.ExecReqPayload, hub.TaskHandler) (ai.DispatchedTask, error) {
	d.dispatchCount++
	return nil, fmt.Errorf("unexpected dispatch")
}
func (d *onlineStubDispatcher) CancelCommand(context.Context, string, string) error { return nil }
func (d *onlineStubDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	if d.onlineNodes[nodeID] {
		return hub.NodeState{NodeID: nodeID, Status: store.NodeStatusOnline, Connected: true}, true
	}
	return hub.NodeState{}, false
}

type funcLLMClient struct {
	streamFn func(ctx context.Context, req ai.ChatRequest) (*ai.ChatResponse, error)
}

func (f *funcLLMClient) StreamChat(ctx context.Context, req ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
	return f.streamFn(ctx, req)
}
func (f *funcLLMClient) TestConnection(context.Context) (*ai.ConnectionTestResult, error) {
	return &ai.ConnectionTestResult{OK: true}, nil
}
