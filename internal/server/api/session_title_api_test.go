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
