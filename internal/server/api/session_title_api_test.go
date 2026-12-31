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

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type apiTitleMockLLM struct {
	mu           sync.Mutex
	autoTitle    string
	autoErr      error
	autoDelay    time.Duration
	autoStarted  chan struct{}
	autoRelease  chan struct{}
	sidecarCalls int
}

func (m *apiTitleMockLLM) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	isSidecar := len(req.Tools) == 0 && strings.Contains(req.SystemPrompt, "concise title")
	if isSidecar {
		m.mu.Lock()
		m.sidecarCalls++
		started := m.autoStarted
		release := m.autoRelease
		delay := m.autoDelay
		title := m.autoTitle
		autoErr := m.autoErr
		m.mu.Unlock()

		if started != nil {
			select {
			case <-started:
			default:
				close(started)
			}
		}
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if autoErr != nil {
			return nil, autoErr
		}
		return &wire.ChatResponse{
			Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: title}},
			StopReason: wire.StopReasonStop,
		}, nil
	}

	text := "正在为您分析该节点的负载和日志异常。"
	if onEvent != nil {
		onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: text})
	}
	return &wire.ChatResponse{
		Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: text}},
		StopReason: wire.StopReasonStop,
	}, nil
}

func (m *apiTitleMockLLM) TestConnection(context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

func TestSessionAutoTitleAPIEndToEndAndGlobalSSE(t *testing.T) {
	ctx := context.Background()
	st := openAPITestStore(t)
	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	mockLLM := &apiTitleMockLLM{
		autoTitle: "生产节点高负载与慢查询排查",
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Dispatcher:       &fakeAPIDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: mockLLM,
		AutoTitleTimeout: 5 * time.Second,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		SSEBroker:            broker,
		InitialAdminPassword: "AdminPassword123!",
		JWTSecret:            []byte("test-secret-key-at-least-32-bytes-long"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	token := loginTestAdmin(t, ts.URL, "AdminPassword123!")

	// 1. Create session with default placeholder title -> title_source must be "default".
	createResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
		"title": DefaultSessionTitle,
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create default session status = %d", createResp.StatusCode)
	}
	var sessDefault SessionResponse
	if err := json.NewDecoder(createResp.Body).Decode(&sessDefault); err != nil {
		t.Fatalf("decode default session: %v", err)
	}
	_ = createResp.Body.Close()
	if sessDefault.Title != DefaultSessionTitle || sessDefault.TitleSource != store.SessionTitleSourceDefault {
		t.Fatalf("unexpected default session: title=%q source=%q", sessDefault.Title, sessDefault.TitleSource)
	}

	// 2. Create session with explicit custom title -> title_source must be "manual".
	customResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
		"title": "自定义告警排查",
	})
	if customResp.StatusCode != http.StatusCreated {
		t.Fatalf("create custom session status = %d", customResp.StatusCode)
	}
	var sessCustom SessionResponse
	if err := json.NewDecoder(customResp.Body).Decode(&sessCustom); err != nil {
		t.Fatalf("decode custom session: %v", err)
	}
	_ = customResp.Body.Close()
	if sessCustom.Title != "自定义告警排查" || sessCustom.TitleSource != store.SessionTitleSourceManual {
		t.Fatalf("unexpected custom session: title=%q source=%q", sessCustom.Title, sessCustom.TitleSource)
	}

	// 3. Subscribe to SSE filtered to the OTHER session (sessCustom.ID) to verify
	//    session_title_updated broadcasts globally to update sidebar lists!
	sub, ok := broker.subscribe(sessCustom.ID)
	if !ok {
		t.Fatalf("broker.subscribe failed")
	}
	t.Cleanup(func() { broker.unsubscribe(sub) })

	// 4. Send 1st user message to sessDefault.
	msgResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sessDefault.ID+"/messages", token, map[string]any{
		"content": "web-01 CPU 飙高且数据库慢查询堆积，帮我排查一下",
	})
	if msgResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post message status = %d", msgResp.StatusCode)
	}
	_ = msgResp.Body.Close()

	// 5. Expect session_title_updated SSE event on the subscriber even though subscriber filters sessCustom.ID.
	deadline := time.After(5 * time.Second)
	var gotTitleEv ai.Event
	for {
		select {
		case msg := <-sub.ch:
			if msg.event == string(ai.EventSessionTitleUpdated) {
				if err := json.Unmarshal(msg.data, &gotTitleEv); err != nil {
					t.Fatalf("unmarshal session_title_updated: %v", err)
				}
				goto gotEvent
			}
		case <-deadline:
			t.Fatalf("timed out waiting for global session_title_updated SSE frame")
		}
	}

gotEvent:
	if gotTitleEv.SessionID != sessDefault.ID || gotTitleEv.Title != "生产节点高负载与慢查询排查" || gotTitleEv.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("unexpected SSE title event: %+v", gotTitleEv)
	}

	// 6. GET session detail must reflect persisted auto title.
	getResp := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sessDefault.ID, token, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("get session status = %d", getResp.StatusCode)
	}
	var detail SessionDetailResponse
	if err := json.NewDecoder(getResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	_ = getResp.Body.Close()
	if detail.Session.Title != "生产节点高负载与慢查询排查" || detail.Session.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("persisted session detail mismatch: %+v", detail.Session)
	}

	// 7. Manual rename via PATCH locks title_source = "manual" and broadcasts SSE event.
	patchResp := doAuthedJSON(t, http.MethodPatch, ts.URL+"/api/v1/sessions/"+sessDefault.ID, token, map[string]any{
		"title": "人工最终命名",
	})
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("patch session status = %d", patchResp.StatusCode)
	}
	var patched SessionResponse
	if err := json.NewDecoder(patchResp.Body).Decode(&patched); err != nil {
		t.Fatalf("decode patched session: %v", err)
	}
	_ = patchResp.Body.Close()
	if patched.Title != "人工最终命名" || patched.TitleSource != store.SessionTitleSourceManual {
		t.Fatalf("patched session mismatch: %+v", patched)
	}

	_ = ctx
}

type fakeAPIDispatcher struct{}

func (d *fakeAPIDispatcher) DispatchCommand(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (ai.DispatchedTask, error) {
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: "completed", ExitCode: 0}
	return &immediateAPITask{ch: ch}, nil
}

func (d *fakeAPIDispatcher) CancelCommand(context.Context, string, string) error { return nil }

func (d *fakeAPIDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return hub.NodeState{NodeID: nodeID, Status: store.NodeStatusOnline}, true
}

type immediateAPITask struct {
	ch chan hub.TaskResult
}

func (t *immediateAPITask) Done() <-chan hub.TaskResult { return t.ch }
func (t *immediateAPITask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-t.ch:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}
func openAPITestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func loginTestAdmin(t *testing.T, baseURL, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": password})
	resp, err := http.Post(baseURL+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("login post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", resp.StatusCode)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	return out.Token
}

func doAuthedJSON(t *testing.T, method, url, token string, payload any) *http.Response {
	t.Helper()
	var bodyReader *bytes.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, url, err)
	}
	return resp
}

func TestSessionAutoTitleEndpointExplicitOverwriteEmptyGuardConcurrencyAndErrors(t *testing.T) {
	ctx := context.Background()
	st := openAPITestStore(t)
	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	mockLLM := &apiTitleMockLLM{
		autoTitle: "数据库连接池耗尽定位分析",
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Dispatcher:       &fakeAPIDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: mockLLM,
		AutoTitleTimeout: 5 * time.Second,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		SSEBroker:            broker,
		InitialAdminPassword: "AdminPassword123!",
		JWTSecret:            []byte("test-secret-key-at-least-32-bytes-long"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	token := loginTestAdmin(t, ts.URL, "AdminPassword123!")

	// 1. Unauthenticated call -> 401 Unauthorized.
	unauthReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/sessions/sess_any/auto-title", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	// 2. Nonexistent session -> 404 Not Found.
	missingResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/sess_does_not_exist/auto-title", token, nil)
	_ = missingResp.Body.Close()
	if missingResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing session status = %d, want 404", missingResp.StatusCode)
	}

	// 3. Empty session -> 400 Bad Request, zero LLM calls.
	emptyCreate := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
		"title": "手动标题保留",
	})
	if emptyCreate.StatusCode != http.StatusCreated {
		t.Fatalf("create empty session status = %d", emptyCreate.StatusCode)
	}
	var emptySess SessionResponse
	if err := json.NewDecoder(emptyCreate.Body).Decode(&emptySess); err != nil {
		t.Fatalf("decode empty session: %v", err)
	}
	_ = emptyCreate.Body.Close()

	emptyAutoResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+emptySess.ID+"/auto-title", token, nil)
	var emptyErrBody map[string]any
	_ = json.NewDecoder(emptyAutoResp.Body).Decode(&emptyErrBody)
	_ = emptyAutoResp.Body.Close()
	if emptyAutoResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty session auto-title status = %d, want 400 (body=%v)", emptyAutoResp.StatusCode, emptyErrBody)
	}
	mockLLM.mu.Lock()
	callsAfterEmpty := mockLLM.sidecarCalls
	mockLLM.mu.Unlock()
	if callsAfterEmpty != 0 {
		t.Fatalf("empty session triggered %d LLM calls, want 0", callsAfterEmpty)
	}

	// 4. Session with existing manual title + conversation -> explicit AI rename overwrites manual title.
	now := time.Now().UTC()
	if err := st.Messages().Create(ctx, &store.Message{
		ID:            "msg_api_u1",
		SessionID:     emptySess.ID,
		Role:          store.RoleUser,
		Content:       "生产 Postgres 连接池耗尽，应用大量报错 timeout",
		ToolCallsJSON: "[]",
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("seed user message: %v", err)
	}

	sub, ok := broker.subscribe("")
	if !ok {
		t.Fatalf("broker.subscribe failed")
	}
	t.Cleanup(func() { broker.unsubscribe(sub) })

	// 5. Concurrent requests on the same session: gate first LLM call so second hits 409 Conflict.
	started := make(chan struct{})
	release := make(chan struct{})
	mockLLM.mu.Lock()
	mockLLM.autoStarted = started
	mockLLM.autoRelease = release
	mockLLM.mu.Unlock()

	type httpRes struct {
		status int
		body   SessionResponse
	}
	firstCh := make(chan httpRes, 1)
	go func() {
		resp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+emptySess.ID+"/auto-title", token, nil)
		defer resp.Body.Close()
		var out SessionResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		firstCh <- httpRes{status: resp.StatusCode, body: out}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first auto-title LLM request")
	}

	secondResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+emptySess.ID+"/auto-title", token, nil)
	_ = secondResp.Body.Close()
	if secondResp.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent auto-title status = %d, want 409", secondResp.StatusCode)
	}

	close(release)
	first := <-firstCh
	if first.status != http.StatusOK {
		t.Fatalf("first auto-title status = %d, want 200", first.status)
	}
	if first.body.Title != "数据库连接池耗尽定位分析" || first.body.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("unexpected auto-title response: title=%q source=%q", first.body.Title, first.body.TitleSource)
	}

	mockLLM.mu.Lock()
	callsAfterConcurrent := mockLLM.sidecarCalls
	mockLLM.autoStarted = nil
	mockLLM.autoRelease = nil
	mockLLM.mu.Unlock()
	if callsAfterConcurrent != 1 {
		t.Fatalf("expected exactly 1 LLM call across concurrent requests, got %d", callsAfterConcurrent)
	}

	// Verify persisted title in store and global SSE broadcast with force=true.
	persisted, err := st.Sessions().GetByID(ctx, emptySess.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if persisted.Title != "数据库连接池耗尽定位分析" || persisted.TitleSource != store.SessionTitleSourceAuto {
		t.Fatalf("persisted title mismatch: title=%q source=%q", persisted.Title, persisted.TitleSource)
	}

	deadline := time.After(3 * time.Second)
	var sseEv ai.Event
	for {
		select {
		case msg := <-sub.ch:
			if msg.event == string(ai.EventSessionTitleUpdated) {
				if err := json.Unmarshal(msg.data, &sseEv); err != nil {
					t.Fatalf("unmarshal sse event: %v", err)
				}
				if sseEv.SessionID == emptySess.ID {
					goto gotSSE
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for session_title_updated SSE event")
		}
	}
gotSSE:
	if sseEv.Title != "数据库连接池耗尽定位分析" || !sseEv.Force {
		t.Fatalf("unexpected SSE title event: %+v", sseEv)
	}

	// 6. LLM failure must return error status and preserve the existing title untouched.
	mockLLM.mu.Lock()
	mockLLM.autoErr = wire.ErrAuth
	mockLLM.mu.Unlock()

	failResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+emptySess.ID+"/auto-title", token, nil)
	_ = failResp.Body.Close()
	if failResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("llm auth error status = %d, want 502", failResp.StatusCode)
	}

	afterFail, err := st.Sessions().GetByID(ctx, emptySess.ID)
	if err != nil {
		t.Fatalf("GetByID after failure: %v", err)
	}
	if afterFail.Title != "数据库连接池耗尽定位分析" {
		t.Fatalf("title mutated after failure: got %q, want %q", afterFail.Title, "数据库连接池耗尽定位分析")
	}
}

func TestZeroNodeSessionCreationAndExplicitNodeBindingCompatibility(t *testing.T) {
	ctx := context.Background()
	st := openAPITestStore(t)
	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	now := time.Now().UTC()
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          "node_web_01",
		Name:        "web-01",
		SecretHash:  "hash_web_01",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create test node: %v", err)
	}

	mockLLM := &apiTitleMockLLM{autoTitle: "纯对话模式排障咨询"}
	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Dispatcher:       &fakeAPIDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: mockLLM,
		AutoTitleTimeout: 5 * time.Second,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		SSEBroker:            broker,
		InitialAdminPassword: "AdminPassword123!",
		JWTSecret:            []byte("test-secret-key-at-least-32-bytes-long"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	token := loginTestAdmin(t, ts.URL, "AdminPassword123!")

	// 1. Explicit empty node_ids: [] succeeds and binds zero nodes.
	emptyArrResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
		"title":    DefaultSessionTitle,
		"node_ids": []string{},
	})
	if emptyArrResp.StatusCode != http.StatusCreated {
		t.Fatalf("create empty node_ids session status = %d, want 201", emptyArrResp.StatusCode)
	}
	var zeroSess SessionResponse
	if err := json.NewDecoder(emptyArrResp.Body).Decode(&zeroSess); err != nil {
		t.Fatalf("decode zero-node session: %v", err)
	}
	_ = emptyArrResp.Body.Close()
	if len(zeroSess.Nodes) != 0 {
		t.Fatalf("expected 0 nodes for empty node_ids, got %d", len(zeroSess.Nodes))
	}

	// 2. Omitted node_ids also creates zero-node session.
	omittedResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{})
	if omittedResp.StatusCode != http.StatusCreated {
		t.Fatalf("create omitted node_ids session status = %d, want 201", omittedResp.StatusCode)
	}
	var omittedSess SessionResponse
	if err := json.NewDecoder(omittedResp.Body).Decode(&omittedSess); err != nil {
		t.Fatalf("decode omitted session: %v", err)
	}
	_ = omittedResp.Body.Close()
	if len(omittedSess.Nodes) != 0 {
		t.Fatalf("expected 0 nodes when node_ids omitted, got %d", len(omittedSess.Nodes))
	}

	// 3. GET, PATCH, and pure-chat POST /messages work seamlessly on zero-node sessions.
	getResp := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+zeroSess.ID, token, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET zero-node session status = %d, want 200", getResp.StatusCode)
	}
	_ = getResp.Body.Close()

	patchResp := doAuthedJSON(t, http.MethodPatch, ts.URL+"/api/v1/sessions/"+zeroSess.ID, token, map[string]any{
		"title": "纯对话测试会话",
	})
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH zero-node session status = %d, want 200", patchResp.StatusCode)
	}
	_ = patchResp.Body.Close()

	sub, ok := broker.subscribe(zeroSess.ID)
	if !ok {
		t.Fatalf("broker.subscribe failed")
	}
	t.Cleanup(func() { broker.unsubscribe(sub) })

	msgResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+zeroSess.ID+"/messages", token, map[string]any{
		"content": "请解释一下 Linux 中 OOM Killer 的触发机制",
	})
	if msgResp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST message on zero-node session status = %d, want 202", msgResp.StatusCode)
	}
	_ = msgResp.Body.Close()

	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-sub.ch:
			if msg.event == string(ai.EventRunCompleted) {
				goto zeroRunDone
			}
			if msg.event == string(ai.EventRunError) {
				t.Fatalf("zero-node pure chat emitted run_error: %s", string(msg.data))
			}
		case <-deadline:
			t.Fatalf("timed out waiting for zero-node run_completed")
		}
	}
zeroRunDone:

	// 4. Explicit node_ids (e.g. NodesPage shortcut / Cron / Triage / MCP) continues binding the node.
	boundResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
		"title":    "web-01 排障",
		"node_ids": []string{"node_web_01"},
	})
	if boundResp.StatusCode != http.StatusCreated {
		t.Fatalf("create explicit node_ids session status = %d, want 201", boundResp.StatusCode)
	}
	var boundSess SessionResponse
	if err := json.NewDecoder(boundResp.Body).Decode(&boundSess); err != nil {
		t.Fatalf("decode bound session: %v", err)
	}
	_ = boundResp.Body.Close()
	if len(boundSess.Nodes) != 1 || boundSess.Nodes[0].NodeID != "node_web_01" {
		t.Fatalf("expected explicit node_web_01 bound, got %+v", boundSess.Nodes)
	}
}

func TestSessionAutoTitleOptimisticLockConcurrentManualRenameAndUpdatedAtRefresh(t *testing.T) {
	ctx := context.Background()
	st := openAPITestStore(t)
	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	mockLLM := &apiTitleMockLLM{
		autoTitle: "AI 延迟返回的旧标题",
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Dispatcher:       &fakeAPIDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: mockLLM,
		AutoTitleTimeout: 5 * time.Second,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		SSEBroker:            broker,
		InitialAdminPassword: "AdminPassword123!",
		JWTSecret:            []byte("test-secret-key-at-least-32-bytes-long"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	token := loginTestAdmin(t, ts.URL, "AdminPassword123!")

	// Subtest 1 (F-02 conflict): PATCH manual rename while auto-title LLM is blocked ->
	// auto-title returns 409 Conflict, preserves manual title, and broadcasts NO stale SSE event.
	t.Run("concurrent_manual_rename_returns_409_and_preserves_manual_title", func(t *testing.T) {
		createResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
			"title": "初始手动标题",
		})
		if createResp.StatusCode != http.StatusCreated {
			t.Fatalf("create session status = %d", createResp.StatusCode)
		}
		var sess SessionResponse
		if err := json.NewDecoder(createResp.Body).Decode(&sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		_ = createResp.Body.Close()

		if err := st.Messages().Create(ctx, &store.Message{
			ID:            "msg_f02_api_c1",
			SessionID:     sess.ID,
			Role:          store.RoleUser,
			Content:       "生产 Redis 节点内存告警，请协助排查大 key",
			ToolCallsJSON: "[]",
			CreatedAt:     time.Now().UTC(),
		}); err != nil {
			t.Fatalf("seed message: %v", err)
		}

		sub, ok := broker.subscribe("")
		if !ok {
			t.Fatalf("broker.subscribe failed")
		}
		t.Cleanup(func() { broker.unsubscribe(sub) })

		started := make(chan struct{})
		release := make(chan struct{})
		mockLLM.mu.Lock()
		mockLLM.autoTitle = "AI 不应覆盖的标题"
		mockLLM.autoStarted = started
		mockLLM.autoRelease = release
		mockLLM.mu.Unlock()

		statusCh := make(chan int, 1)
		go func() {
			resp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/auto-title", token, nil)
			_ = resp.Body.Close()
			statusCh <- resp.StatusCode
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for auto-title LLM call")
		}

		// User manually renames via PATCH while LLM is blocked.
		patchResp := doAuthedJSON(t, http.MethodPatch, ts.URL+"/api/v1/sessions/"+sess.ID, token, map[string]any{
			"title": "并发人工最终标题",
		})
		_ = patchResp.Body.Close()
		if patchResp.StatusCode != http.StatusOK {
			t.Fatalf("concurrent PATCH status = %d, want 200", patchResp.StatusCode)
		}

		// Drain the manual rename SSE event before unblocking LLM.
		select {
		case msg := <-sub.ch:
			if msg.event != string(ai.EventSessionTitleUpdated) {
				t.Fatalf("unexpected SSE event from PATCH: %q", msg.event)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for PATCH SSE event")
		}

		close(release)
		gotStatus := <-statusCh
		if gotStatus != http.StatusConflict {
			t.Fatalf("auto-title status after concurrent manual rename = %d, want 409", gotStatus)
		}

		mockLLM.mu.Lock()
		mockLLM.autoStarted = nil
		mockLLM.autoRelease = nil
		mockLLM.mu.Unlock()

		// Verify DB and GET API preserve the manual title.
		persisted, err := st.Sessions().GetByID(ctx, sess.ID)
		if err != nil {
			t.Fatalf("GetByID: %v", err)
		}
		if persisted.Title != "并发人工最终标题" || persisted.TitleSource != store.SessionTitleSourceManual {
			t.Fatalf("persisted title = (%q, %q), want (并发人工最终标题, manual)", persisted.Title, persisted.TitleSource)
		}

		getResp := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/sessions/"+sess.ID, token, nil)
		var detail SessionDetailResponse
		if err := json.NewDecoder(getResp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}
		_ = getResp.Body.Close()
		if detail.Session.Title != "并发人工最终标题" || detail.Session.TitleSource != store.SessionTitleSourceManual {
			t.Fatalf("GET detail title = (%q, %q), want (并发人工最终标题, manual)", detail.Session.Title, detail.Session.TitleSource)
		}

		// Ensure no stale SSE title event was emitted by the conflicted auto-title call.
		select {
		case msg := <-sub.ch:
			if msg.event == string(ai.EventSessionTitleUpdated) {
				t.Fatalf("unexpected stale session_title_updated SSE event after 409 conflict: %s", string(msg.data))
			}
		case <-time.After(100 * time.Millisecond):
		}
	})

	// Subtest 2 (F-02 positive): refreshing updated_at via message activity during LLM call
	// (without changing title/title_source) MUST still allow auto-title to succeed with 200.
	t.Run("updated_at_refresh_without_title_change_succeeds_200", func(t *testing.T) {
		createResp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions", token, map[string]any{
			"title": "待 AI 重命名会话",
		})
		if createResp.StatusCode != http.StatusCreated {
			t.Fatalf("create session status = %d", createResp.StatusCode)
		}
		var sess SessionResponse
		if err := json.NewDecoder(createResp.Body).Decode(&sess); err != nil {
			t.Fatalf("decode session: %v", err)
		}
		_ = createResp.Body.Close()

		now := time.Now().UTC()
		if err := st.Messages().Create(ctx, &store.Message{
			ID:            "msg_f02_api_p1",
			SessionID:     sess.ID,
			Role:          store.RoleUser,
			Content:       "Nginx 上游连接超时 504 排查",
			ToolCallsJSON: "[]",
			CreatedAt:     now,
		}); err != nil {
			t.Fatalf("seed message: %v", err)
		}

		started := make(chan struct{})
		release := make(chan struct{})
		mockLLM.mu.Lock()
		mockLLM.autoTitle = "Nginx 504 上游超时排查"
		mockLLM.autoStarted = started
		mockLLM.autoRelease = release
		mockLLM.mu.Unlock()

		type resPair struct {
			status int
			body   SessionResponse
		}
		resCh := make(chan resPair, 1)
		go func() {
			resp := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/sessions/"+sess.ID+"/auto-title", token, nil)
			defer resp.Body.Close()
			var out SessionResponse
			_ = json.NewDecoder(resp.Body).Decode(&out)
			resCh <- resPair{status: resp.StatusCode, body: out}
		}()

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for auto-title LLM call")
		}

		// Append another message and bump sessions.updated_at while LLM is blocked (title unchanged).
		if err := st.Messages().Create(ctx, &store.Message{
			ID:            "msg_f02_api_p2",
			SessionID:     sess.ID,
			Role:          store.RoleUser,
			Content:       "补充：upstream keepalive 配置为 32",
			ToolCallsJSON: "[]",
			CreatedAt:     now.Add(2 * time.Second),
		}); err != nil {
			t.Fatalf("append second message: %v", err)
		}
		if err := st.Sessions().TouchUpdatedAt(ctx, sess.ID, now.Add(3*time.Second)); err != nil {
			t.Fatalf("TouchUpdatedAt: %v", err)
		}

		close(release)
		got := <-resCh

		mockLLM.mu.Lock()
		mockLLM.autoStarted = nil
		mockLLM.autoRelease = nil
		mockLLM.mu.Unlock()

		if got.status != http.StatusOK {
			t.Fatalf("auto-title status after updated_at refresh = %d, want 200", got.status)
		}
		if got.body.Title != "Nginx 504 上游超时排查" || got.body.TitleSource != store.SessionTitleSourceAuto {
			t.Fatalf("unexpected response body: title=%q source=%q", got.body.Title, got.body.TitleSource)
		}
	})
}

func TestSessionAutoTitleAuthServiceToken403AndCookieCSRF(t *testing.T) {
	ctx := context.Background()
	st := openAPITestStore(t)
	broker := NewSSEBroker()
	t.Cleanup(broker.Close)

	mockLLM := &apiTitleMockLLM{
		autoTitle: "不应被未授权请求触发",
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:            st,
		Dispatcher:       &fakeAPIDispatcher{},
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: mockLLM,
		AutoTitleTimeout: 5 * time.Second,
		EventSink:        broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Orchestrator:         orch,
		SSEBroker:            broker,
		InitialAdminPassword: "AdminPassword123!",
		JWTSecret:            []byte("test-secret-key-at-least-32-bytes-long"),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	handler := srv.Handler()

	// Login to obtain both Bearer JWT and apis_token Cookie.
	loginReq := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/auth/login", strings.NewReader(`{"password":"AdminPassword123!"}`))
	loginReq.Host = "apis.example.com"
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var loginOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginOut); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	var authCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == authCookieName {
			authCookie = c
			break
		}
	}
	if authCookie == nil {
		t.Fatalf("expected %s cookie from login", authCookieName)
	}

	// Seed a node for ServiceToken scope and a session with a real user message
	// so any auth/CSRF bypass would reach the LLM.
	now := time.Now().UTC()
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          "node_f06_scope",
		Name:        "f06-node",
		SecretHash:  "hash_f06_node",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	sessID := "sess_f06_auth"
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:          sessID,
		Title:       "F06 鉴权测试会话",
		TitleSource: store.SessionTitleSourceManual,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Messages().Create(ctx, &store.Message{
		ID:            "msg_f06_1",
		SessionID:     sessID,
		Role:          store.RoleUser,
		Content:       "检查集群 CPU 负载异常",
		ToolCallsJSON: "[]",
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	// Create a valid active apis_st_ Service Token via Admin API.
	stReq := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/settings/service-tokens",
		strings.NewReader(`{"name":"f06-token","actor_label":"f06-agent","node_scope_ids":["node_f06_scope"]}`))
	stReq.Host = "apis.example.com"
	stReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	stReq.Header.Set("Content-Type", "application/json")
	stRec := httptest.NewRecorder()
	handler.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusCreated {
		t.Fatalf("create service token failed: status=%d body=%s", stRec.Code, stRec.Body.String())
	}
	var stResp CreateServiceTokenResponse
	if err := json.Unmarshal(stRec.Body.Bytes(), &stResp); err != nil || !strings.HasPrefix(stResp.RawToken, "apis_st_") {
		t.Fatalf("unexpected service token response: %s", stRec.Body.String())
	}

	// 1. Valid apis_st_ ServiceToken calling POST /api/v1/sessions/{id}/auto-title MUST return 403 and 0 LLM calls.
	t.Run("service_token_forbidden_403_zero_llm_calls", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/sessions/"+sessID+"/auto-title", nil)
		req.Host = "apis.example.com"
		req.Header.Set("Authorization", "Bearer "+stResp.RawToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("service token auto-title status = %d, want 403; body=%s", rec.Code, rec.Body.String())
		}
		var errBody map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err == nil {
			if code, _ := errBody["code"].(string); code != "" && code != errCodeServiceTokenForbiddenOnAdminRoute {
				t.Fatalf("unexpected error code %q, want %q", code, errCodeServiceTokenForbiddenOnAdminRoute)
			}
		}

		mockLLM.mu.Lock()
		calls := mockLLM.sidecarCalls
		mockLLM.mu.Unlock()
		if calls != 0 {
			t.Fatalf("service token call triggered %d LLM calls, want 0", calls)
		}
	})

	// 2. Web Admin Cookie POST with cross-origin Origin MUST be rejected by CSRF guard with 403 and 0 LLM calls.
	t.Run("cookie_cross_origin_csrf_rejected_403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/sessions/"+sessID+"/auto-title", nil)
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Origin", "https://evil.example")
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-origin cookie auto-title status = %d, want 403; body=%s", rec.Code, rec.Body.String())
		}

		mockLLM.mu.Lock()
		calls := mockLLM.sidecarCalls
		mockLLM.mu.Unlock()
		if calls != 0 {
			t.Fatalf("cross-origin cookie CSRF call triggered %d LLM calls, want 0", calls)
		}
	})

	// 3. Web Admin Cookie POST missing Origin/Referer/Sec-Fetch-Site MUST also be rejected with 403 and 0 LLM calls.
	t.Run("cookie_missing_origin_csrf_rejected_403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/sessions/"+sessID+"/auto-title", nil)
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("missing-origin cookie auto-title status = %d, want 403; body=%s", rec.Code, rec.Body.String())
		}

		mockLLM.mu.Lock()
		calls := mockLLM.sidecarCalls
		mockLLM.mu.Unlock()
		if calls != 0 {
			t.Fatalf("missing-origin cookie CSRF call triggered %d LLM calls, want 0", calls)
		}
	})
}
