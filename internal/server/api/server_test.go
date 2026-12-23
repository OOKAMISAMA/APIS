package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// --- Test Fakes ---

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeDispatchedTask struct {
	doneCh chan hub.TaskResult
}

func (t *fakeDispatchedTask) Done() <-chan hub.TaskResult {
	return t.doneCh
}

func (t *fakeDispatchedTask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-t.doneCh:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

type fakeDispatcher struct {
	mu       sync.Mutex
	states   map[string]hub.NodeState
	canceled []string
	onExec   func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error)
}

func newFakeDispatcher() *fakeDispatcher {
	return &fakeDispatcher{
		states: make(map[string]hub.NodeState),
	}
}

func (d *fakeDispatcher) SetOnline(nodeID string) {
	d.mu.Lock()
	d.states[nodeID] = hub.NodeState{
		NodeID:    nodeID,
		Status:    store.NodeStatusOnline,
		Connected: true,
	}
	d.mu.Unlock()
}

func (d *fakeDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (ai.DispatchedTask, error) {
	if d.onExec != nil {
		return d.onExec(ctx, nodeID, req, handler)
	}
	ch := make(chan hub.TaskResult, 1)
	go func() {
		if handler.OnStream != nil {
			handler.OnStream(protocol.ExecStreamPayload{
				TaskID: req.TaskID,
				Seq:    1,
				Stream: protocol.StreamStdout,
				Chunk:  "ok: " + req.Command + "\n",
			})
		}
		res := hub.TaskResult{
			TaskID:     req.TaskID,
			NodeID:     nodeID,
			ExitCode:   0,
			Status:     string(protocol.ExecStatusCompleted),
			DurationMS: 12,
		}
		if handler.OnDone != nil {
			handler.OnDone(res)
		}
		ch <- res
		close(ch)
	}()
	return &fakeDispatchedTask{doneCh: ch}, nil
}

func (d *fakeDispatcher) CancelCommand(_ context.Context, _ string, taskID string) error {
	d.mu.Lock()
	d.canceled = append(d.canceled, taskID)
	d.mu.Unlock()
	return nil
}

func (d *fakeDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.states[nodeID]
	return st, ok
}

type scriptedLLMClient struct {
	mu      sync.Mutex
	handler func(ctx context.Context, req ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error)
}

func (c *scriptedLLMClient) StreamChat(
	ctx context.Context,
	req ai.ChatRequest,
	onDelta func(ai.StreamDelta),
) (*ai.ChatResponse, error) {
	c.mu.Lock()
	h := c.handler
	c.mu.Unlock()
	if h != nil {
		return h(ctx, req, onDelta)
	}
	if onDelta != nil {
		onDelta(ai.StreamDelta{Content: "diagnostic complete"})
	}
	return &ai.ChatResponse{Content: "diagnostic complete", FinishReason: "stop"}, nil
}

func (c *scriptedLLMClient) TestConnection(_ context.Context) (*ai.ConnectionTestResult, error) {
	return &ai.ConnectionTestResult{
		OK:                   true,
		LatencyMS:            5,
		Model:                "mock-model",
		ToolCallingSupported: true,
		Message:              "ok",
	}, nil
}

type testEnv struct {
	t          *testing.T
	store      *store.SQLiteStore
	hub        *hub.Hub
	guard      *guard.Engine
	broker     *api.SSEBroker
	dispatcher *fakeDispatcher
	llm        *scriptedLLMClient
	orch       *ai.Orchestrator
	srv        *api.Server
	ts         *httptest.Server
	clock      *fakeClock
	masterKey  []byte
}

func newTestEnv(t *testing.T, opts ...func(*api.ServerConfig)) *testEnv {
	t.Helper()

	st := newTestStore(t)
	clk := newFakeClock()
	broker := api.NewSSEBroker()
	masterKey := bytes.Repeat([]byte{0x42}, 32)

	h, err := hub.New(st, hub.Config{
		Now:          clk.Now,
		OnNodeStatus: broker.PublishNodeStatus,
	})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}

	g := guard.NewDefault()
	disp := newFakeDispatcher()
	llm := &scriptedLLMClient{}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      g,
		LLMClient:  llm,
		MasterKey:  masterKey,
		Now:        clk.Now,
		EventSink:  broker.PublishAIEvent,
	})
	if err != nil {
		t.Fatalf("new orchestrator: %v", err)
	}

	cfg := api.ServerConfig{
		Store:                st,
		Hub:                  h,
		Guard:                g,
		Orchestrator:         orch,
		SSEBroker:            broker,
		MasterKey:            masterKey,
		RegisterConfig:       api.RegisterConfig{DefaultServerURL: "wss://apis.local/api/v1/agent/ws", Now: clk.Now},
		LoginRateLimitMax:    5,
		LoginRateLimitWindow: time.Minute,
		SSEPingInterval:      100 * time.Millisecond,
		Now:                  clk.Now,
	}
	for _, fn := range opts {
		fn(&cfg)
	}

	srv, err := api.NewServer(cfg)
	if err != nil {
		t.Fatalf("new api server: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		broker.Close()
		ts.Close()
		_ = srv.Close()
		_ = orch.Close()
		_ = h.Close()
	})

	return &testEnv{
		t:          t,
		store:      st,
		hub:        h,
		guard:      g,
		broker:     broker,
		dispatcher: disp,
		llm:        llm,
		orch:       orch,
		srv:        srv,
		ts:         ts,
		clock:      clk,
		masterKey:  masterKey,
	}
}

func (e *testEnv) doJSON(method, path, token string, body any) (*http.Response, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, r)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("do request %s %s: %v", method, path, err)
	}
	rawResp, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp, rawResp
}

func (e *testEnv) setupAndLogin(password string) (string, *http.Cookie) {
	e.t.Helper()
	resp, raw := e.doJSON(http.MethodPost, "/api/v1/auth/setup", "", map[string]string{
		"password": password,
	})
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("setup failed: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var out api.AuthTokenResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		e.t.Fatalf("decode setup response: %v", err)
	}
	var authCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "apis_token" {
			authCookie = c
		}
	}
	if authCookie == nil {
		e.t.Fatalf("expected apis_token cookie on setup")
	}
	return out.Token, authCookie
}

// --- Tests ---

func TestAuthLifecycle_RateLimit_Logout_PasswordChange(t *testing.T) {
	env := newTestEnv(t)

	// 1. Health is public.
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/health", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok"`) {
		t.Fatalf("unexpected health response: %d %s", resp.StatusCode, raw)
	}

	// 2. Auth status before initialization.
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/auth/status", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on auth status, got %d", resp.StatusCode)
	}
	var status api.AuthStatusResponse
	_ = json.Unmarshal(raw, &status)
	if status.Initialized || status.Authenticated || status.Username != "" {
		t.Fatalf("unexpected initial auth status: %+v", status)
	}

	// 3. Unauthenticated access to protected routes returns 401.
	for _, ep := range []string{
		"/api/v1/auth/me",
		"/api/v1/nodes",
		"/api/v1/sessions",
		"/api/v1/approvals",
		"/api/v1/audit",
		"/api/v1/settings",
		"/api/v1/events",
	} {
		r, _ := env.doJSON(http.MethodGet, ep, "", nil)
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated %s, got %d", ep, r.StatusCode)
		}
	}

	// 4. Setup rejects short password (< 8 chars).
	resp, _ = env.doJSON(http.MethodPost, "/api/v1/auth/setup", "", map[string]string{"password": "short"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for short password, got %d", resp.StatusCode)
	}

	// 5. Setup succeeds and sets HttpOnly SameSite=Lax cookie.
	token, cookie := env.setupAndLogin("AdminPass123!")
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
		t.Fatalf("unexpected cookie attributes: %+v", cookie)
	}

	// 6. Second setup returns 409 Conflict.
	resp, _ = env.doJSON(http.MethodPost, "/api/v1/auth/setup", "", map[string]string{"password": "AnotherPass123!"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate setup, got %d", resp.StatusCode)
	}

	// 7. /auth/me works with Bearer and with Cookie.
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/auth/me", token, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"admin"`) {
		t.Fatalf("expected 200 on /auth/me with bearer, got %d %s", resp.StatusCode, raw)
	}

	cookieReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/auth/me", nil)
	cookieReq.AddCookie(cookie)
	cookieResp, err := http.DefaultClient.Do(cookieReq)
	if err != nil {
		t.Fatalf("cookie /auth/me failed: %v", err)
	}
	cookieResp.Body.Close()
	if cookieResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /auth/me with cookie, got %d", cookieResp.StatusCode)
	}

	// 8. Login rate limiting: 5 failures -> 401, 6th -> 429 with Retry-After.
	for i := 0; i < 5; i++ {
		r, _ := env.doJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"username": "admin",
			"password": "WrongPassword!",
		})
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, r.StatusCode)
		}
	}
	limitedResp, _ := env.doJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"password": "AdminPass123!",
	})
	if limitedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 6th attempt, got %d", limitedResp.StatusCode)
	}
	if limitedResp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429")
	}

	// Advance clock past window; valid login succeeds.
	env.clock.Advance(61 * time.Second)
	loginResp, loginRaw := env.doJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"password": "AdminPass123!",
	})
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after rate limit window, got %d %s", loginResp.StatusCode, loginRaw)
	}
	var loginOut api.AuthTokenResponse
	_ = json.Unmarshal(loginRaw, &loginOut)

	// 9. Logout revokes JWT jti.
	logoutResp, _ := env.doJSON(http.MethodPost, "/api/v1/auth/logout", loginOut.Token, nil)
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on logout, got %d", logoutResp.StatusCode)
	}
	revokedResp, _ := env.doJSON(http.MethodGet, "/api/v1/auth/me", loginOut.Token, nil)
	if revokedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", revokedResp.StatusCode)
	}

	// 10. Password change invalidates previous tokens via token epoch bump.
	badPwResp, _ := env.doJSON(http.MethodPost, "/api/v1/auth/password", token, map[string]string{
		"current_password": "Incorrect!",
		"new_password":     "NewStrongPass456!",
	})
	if badPwResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on wrong current_password, got %d", badPwResp.StatusCode)
	}

	chgResp, chgRaw := env.doJSON(http.MethodPost, "/api/v1/auth/password", token, map[string]string{
		"current_password": "AdminPass123!",
		"new_password":     "NewStrongPass456!",
	})
	if chgResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on password change, got %d %s", chgResp.StatusCode, chgRaw)
	}
	var chgOut api.AuthTokenResponse
	_ = json.Unmarshal(chgRaw, &chgOut)

	// Old token must now be rejected.
	oldResp, _ := env.doJSON(http.MethodGet, "/api/v1/auth/me", token, nil)
	if oldResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for pre-password-change token, got %d", oldResp.StatusCode)
	}
	// New token works.
	newResp, _ := env.doJSON(http.MethodGet, "/api/v1/auth/me", chgOut.Token, nil)
	if newResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for new token, got %d", newResp.StatusCode)
	}
}

func TestInitialAdminPasswordBootstrap(t *testing.T) {
	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		cfg.InitialAdminPassword = "BootstrapPass99!"
	})

	resp, raw := env.doJSON(http.MethodGet, "/api/v1/auth/status", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status failed: %d", resp.StatusCode)
	}
	var st api.AuthStatusResponse
	_ = json.Unmarshal(raw, &st)
	if !st.Initialized || st.Authenticated {
		t.Fatalf("expected initialized=true authenticated=false, got %+v", st)
	}

	loginResp, _ := env.doJSON(http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"password": "BootstrapPass99!",
	})
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected login with bootstrap password to succeed, got %d", loginResp.StatusCode)
	}
}

func TestNodesCRUD_Filters_RelayDownstream_AndNoSecretLeak(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("AdminPass123!")

	// Create relay node gw-01 via offline endpoint.
	resp, raw := env.doJSON(http.MethodPost, "/api/v1/nodes/offline", token, api.OfflineNodeRequest{
		Name:            "gw-01",
		RelayEnabled:    true,
		RelayListenAddr: "10.0.0.5:9443",
		Tags:            []string{"gateway", "prod"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create gw-01 failed: %d %s", resp.StatusCode, raw)
	}
	var gw api.OfflineNodeResponse
	_ = json.Unmarshal(raw, &gw)

	// Create downstream node db-01 via gw-01.
	resp, raw = env.doJSON(http.MethodPost, "/api/v1/nodes/offline", token, api.OfflineNodeRequest{
		Name:           "db-01",
		ViaRelayNodeID: gw.NodeID,
		Tags:           []string{"db", "prod"},
		NodeContext:    "PostgreSQL primary",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create db-01 failed: %d %s", resp.StatusCode, raw)
	}
	var dbNode api.OfflineNodeResponse
	_ = json.Unmarshal(raw, &dbNode)

	// Mark db-01 as relay_lost in DB to test summary counts.
	_, err := env.store.Nodes().UpdateStatusByRelay(context.Background(), gw.NodeID, store.NodeStatusRelayLost)
	if err != nil {
		t.Fatalf("update relay_lost: %v", err)
	}

	// Verify /api/v1/agent/register works WITHOUT admin JWT (uses one-time token).
	tokResp, tokRaw := env.doJSON(http.MethodPost, "/api/v1/register-tokens", token, nil)
	if tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("issue register token failed: %d %s", tokResp.StatusCode, tokRaw)
	}
	var regTok api.RegisterTokenResponse
	_ = json.Unmarshal(tokRaw, &regTok)

	regResp, regRaw := env.doJSON(http.MethodPost, "/api/v1/agent/register", "", api.OnlineRegisterRequest{
		RegisterToken: regTok.RegisterToken,
		Name:          "app-01",
		InternalIP:    "10.0.0.10",
	})
	if regResp.StatusCode != http.StatusCreated {
		t.Fatalf("public agent register failed: %d %s", regResp.StatusCode, regRaw)
	}

	// List nodes and assert secret_hash is NEVER leaked.
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/nodes", token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list nodes failed: %d %s", listResp.StatusCode, listRaw)
	}
	if strings.Contains(string(listRaw), "secret_hash") || strings.Contains(string(listRaw), store.HashNodeSecret(gw.NodeSecret)) {
		t.Fatalf("secret_hash leaked in GET /api/v1/nodes: %s", listRaw)
	}
	var listOut api.NodeListResponse
	_ = json.Unmarshal(listRaw, &listOut)
	if listOut.Summary.Total != 3 || listOut.Summary.RelayLost != 1 || listOut.Summary.Offline != 2 {
		t.Fatalf("unexpected summary: %+v", listOut.Summary)
	}

	// Filter by tag & connect_mode & via_relay_node_id.
	fResp, fRaw := env.doJSON(http.MethodGet, "/api/v1/nodes?tag=db&connect_mode=relay&via_relay_node_id="+gw.NodeID, token, nil)
	if fResp.StatusCode != http.StatusOK {
		t.Fatalf("filter nodes failed: %d", fResp.StatusCode)
	}
	var fOut api.NodeListResponse
	_ = json.Unmarshal(fRaw, &fOut)
	if len(fOut.Nodes) != 1 || fOut.Nodes[0].ID != dbNode.NodeID {
		t.Fatalf("unexpected filtered nodes: %+v", fOut.Nodes)
	}

	// Get relay node detail -> includes downstream_nodes.
	detResp, detRaw := env.doJSON(http.MethodGet, "/api/v1/nodes/"+gw.NodeID, token, nil)
	if detResp.StatusCode != http.StatusOK {
		t.Fatalf("get gw-01 failed: %d %s", detResp.StatusCode, detRaw)
	}
	var det api.NodeDetailResponse
	_ = json.Unmarshal(detRaw, &det)
	if det.DownstreamCount != 1 || len(det.DownstreamNodes) != 1 || det.DownstreamNodes[0].ID != dbNode.NodeID {
		t.Fatalf("expected 1 downstream node, got %+v", det)
	}

	// PATCH node tags & context; reject > 4000 runes.
	tooLong := strings.Repeat("中", 4001)
	badCtxResp, _ := env.doJSON(http.MethodPatch, "/api/v1/nodes/"+dbNode.NodeID, token, map[string]any{
		"node_context": tooLong,
	})
	if badCtxResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >4000 rune node_context, got %d", badCtxResp.StatusCode)
	}

	updResp, updRaw := env.doJSON(http.MethodPatch, "/api/v1/nodes/"+dbNode.NodeID, token, map[string]any{
		"name":         "db-primary",
		"tags":         []string{"db", "critical"},
		"node_context": "Never kill -9 postgres",
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("patch node failed: %d %s", updResp.StatusCode, updRaw)
	}
	var updOut api.NodeResponse
	_ = json.Unmarshal(updRaw, &updOut)
	if updOut.Name != "db-primary" || len(updOut.Tags) != 2 || updOut.NodeContext != "Never kill -9 postgres" {
		t.Fatalf("unexpected updated node: %+v", updOut)
	}

	// Revoke & delete node.
	revResp, _ := env.doJSON(http.MethodPost, "/api/v1/nodes/"+dbNode.NodeID+"/revoke", token, nil)
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d", revResp.StatusCode)
	}
	delResp, _ := env.doJSON(http.MethodDelete, "/api/v1/nodes/"+dbNode.NodeID, token, nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete node failed: %d", delResp.StatusCode)
	}
	missResp, _ := env.doJSON(http.MethodGet, "/api/v1/nodes/"+dbNode.NodeID, token, nil)
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", missResp.StatusCode)
	}
}

func TestSessions_Scope_AutoMode_Approvals_And_L3Redline(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("AdminPass123!")

	// Seed 11 nodes to verify max 10 cap.
	var nodeIDs []string
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("node_%02d", i+1)
		if err := env.store.Nodes().Create(context.Background(), &store.Node{
			ID:         id,
			Name:       fmt.Sprintf("srv-%02d", i+1),
			SecretHash: store.HashNodeSecret("sec_" + id),
			Status:     store.NodeStatusOnline,
		}); err != nil {
			t.Fatalf("seed node %s: %v", id, err)
		}
		env.dispatcher.SetOnline(id)
		nodeIDs = append(nodeIDs, id)
	}

	// Reject > 10 nodes on create.
	tooManyResp, _ := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "too many",
		"node_ids": nodeIDs,
	})
	if tooManyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >10 nodes, got %d", tooManyResp.StatusCode)
	}

	// Create session with 2 nodes -> auto color assignment (blue, purple).
	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "DB incident",
		"node_ids": []string{nodeIDs[0], nodeIDs[1]},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", createResp.StatusCode, createRaw)
	}
	var sess api.SessionResponse
	_ = json.Unmarshal(createRaw, &sess)
	if len(sess.Nodes) != 2 || sess.Nodes[0].ColorToken != "blue" || sess.Nodes[1].ColorToken != "purple" {
		t.Fatalf("unexpected session nodes/colors: %+v", sess.Nodes)
	}

	// Add 3rd node -> system divider message written and color = cyan.
	addResp, addRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/nodes", token, map[string]any{
		"node_id": nodeIDs[2],
	})
	if addResp.StatusCode != http.StatusOK {
		t.Fatalf("add node failed: %d %s", addResp.StatusCode, addRaw)
	}
	if !strings.Contains(string(addRaw), `"cyan"`) {
		t.Fatalf("expected cyan color for 3rd node: %s", addRaw)
	}

	// Remove 3rd node -> system divider message written.
	rmResp, _ := env.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID+"/nodes/"+nodeIDs[2], token, nil)
	if rmResp.StatusCode != http.StatusOK {
		t.Fatalf("remove session node failed: %d", rmResp.StatusCode)
	}

	msgsResp, msgsRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID+"/messages", token, nil)
	if msgsResp.StatusCode != http.StatusOK {
		t.Fatalf("list messages failed: %d", msgsResp.StatusCode)
	}
	if !strings.Contains(string(msgsRaw), `"system"`) {
		t.Fatalf("expected system divider messages after scope changes: %s", msgsRaw)
	}

	// Toggle auto mode on and off.
	autoOnResp, autoOnRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", token, map[string]any{
		"enabled":          true,
		"duration_minutes": 15,
	})
	if autoOnResp.StatusCode != http.StatusOK || !strings.Contains(string(autoOnRaw), `"enabled":true`) {
		t.Fatalf("enable auto mode failed: %d %s", autoOnResp.StatusCode, autoOnRaw)
	}
	autoOffResp, _ := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/auto-mode", token, map[string]any{
		"enabled": false,
	})
	if autoOffResp.StatusCode != http.StatusOK {
		t.Fatalf("disable auto mode failed: %d", autoOffResp.StatusCode)
	}

	// Script LLM to emit one L2 and one L3 tool call in round 1, then complete in round 2.
	var round int
	env.llm.handler = func(_ context.Context, _ ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		round++
		if round == 1 {
			if onDelta != nil {
				onDelta(ai.StreamDelta{Content: "proposing commands"})
			}
			return &ai.ChatResponse{
				Content: "proposing commands",
				ToolCalls: []ai.ToolCall{
					{
						ID:   "call_l2",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: fmt.Sprintf(`{"node_id":"%s","command":"systemctl restart nginx","reason":"restart nginx"}`, nodeIDs[0]),
						},
					},
					{
						ID:   "call_l3",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: fmt.Sprintf(`{"node_id":"%s","command":"rm -rf /","reason":"dangerous"}`, nodeIDs[1]),
						},
					},
				},
			}, nil
		}
		if onDelta != nil {
			onDelta(ai.StreamDelta{Content: "done"})
		}
		return &ai.ChatResponse{Content: "done"}, nil
	}

	// Trigger async turn -> 202 Accepted.
	postResp, _ := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", token, map[string]any{
		"content": "please check nginx",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", postResp.StatusCode)
	}

	// Second concurrent message must return 409 Conflict.
	busyResp, _ := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", token, map[string]any{
		"content": "second message while busy",
	})
	if busyResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when session busy, got %d", busyResp.StatusCode)
	}

	// Wait until both L2 and L3 approvals are pending.
	var l2TaskID, l3TaskID string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		aResp, aRaw := env.doJSON(http.MethodGet, "/api/v1/approvals?session_id="+sess.ID, token, nil)
		if aResp.StatusCode == http.StatusOK {
			var out struct {
				Approvals []ai.PendingApproval `json:"approvals"`
			}
			_ = json.Unmarshal(aRaw, &out)
			if len(out.Approvals) == 2 {
				for _, p := range out.Approvals {
					if p.RiskLevel == guard.RiskLevelL2 {
						l2TaskID = p.TaskID
					} else if p.RiskLevel == guard.RiskLevelL3 {
						l3TaskID = p.TaskID
					}
				}
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if l2TaskID == "" || l3TaskID == "" {
		t.Fatalf("expected both L2 and L3 pending approvals, got l2=%q l3=%q", l2TaskID, l3TaskID)
	}

	// Single L3 approve without confirm_high_risk must fail with 400.
	l3BadResp, _ := env.doJSON(http.MethodPost, "/api/v1/approvals/"+l3TaskID, token, map[string]any{
		"action": "approve",
	})
	if l3BadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unconfirmed L3 approval, got %d", l3BadResp.StatusCode)
	}

	// Batch approve containing L3 must fail with 400.
	batchBadResp, _ := env.doJSON(http.MethodPost, "/api/v1/approvals/batch", token, map[string]any{
		"decisions": []map[string]any{
			{"task_id": l2TaskID, "action": "approve"},
			{"task_id": l3TaskID, "action": "approve", "confirm_high_risk": true},
		},
	})
	if batchBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for batch containing L3 approve, got %d", batchBadResp.StatusCode)
	}

	// Batch approve only L2 succeeds.
	batchL2Resp, _ := env.doJSON(http.MethodPost, "/api/v1/approvals/batch", token, map[string]any{
		"decisions": []map[string]any{
			{"task_id": l2TaskID, "action": "approve"},
		},
	})
	if batchL2Resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for L2 batch approve, got %d", batchL2Resp.StatusCode)
	}

	// Reject L3 cleanly.
	l3RejResp, _ := env.doJSON(http.MethodPost, "/api/v1/approvals/"+l3TaskID, token, map[string]any{
		"action":        "reject",
		"reject_reason": "never wipe root",
	})
	if l3RejResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for L3 reject, got %d", l3RejResp.StatusCode)
	}

	// Wait for audit records to appear and verify GET /api/v1/audit & /api/v1/audit/{id}.
	deadline = time.Now().Add(3 * time.Second)
	var auditOut api.AuditListResponse
	for time.Now().Before(deadline) {
		r, raw := env.doJSON(http.MethodGet, "/api/v1/audit?session_id="+sess.ID+"&limit=500", token, nil)
		if r.StatusCode == http.StatusOK {
			_ = json.Unmarshal(raw, &auditOut)
			if len(auditOut.Items) >= 2 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(auditOut.Items) < 2 {
		t.Fatalf("expected >=2 audit items, got %d", len(auditOut.Items))
	}
	if auditOut.Limit != 200 {
		t.Fatalf("expected limit clamped to 200, got %d", auditOut.Limit)
	}

	oneAuditResp, oneAuditRaw := env.doJSON(http.MethodGet, "/api/v1/audit/"+auditOut.Items[0].ID, token, nil)
	if oneAuditResp.StatusCode != http.StatusOK || !strings.Contains(string(oneAuditRaw), auditOut.Items[0].ID) {
		t.Fatalf("get single audit failed: %d %s", oneAuditResp.StatusCode, oneAuditRaw)
	}
}

func TestSettings_SecurityPolicy_And_LLMProviders(t *testing.T) {
	// Mock upstream OpenAI server for connectivity + tool calling test (SSE streaming).
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-test\",\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer mockOpenAI.Close()

	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		cfg.LLMTestHTTPClient = mockOpenAI.Client()
	})
	token, _ := env.setupAndLogin("AdminPass123!")

	// Update global context.
	gcResp, _ := env.doJSON(http.MethodPut, "/api/v1/settings/global-context", token, map[string]string{
		"global_context": "Always check journalctl first",
	})
	if gcResp.StatusCode != http.StatusOK {
		t.Fatalf("put global-context failed: %d", gcResp.StatusCode)
	}

	// Reject forbidden command in L1 custom whitelist.
	badSecResp, _ := env.doJSON(http.MethodPut, "/api/v1/settings/security", token, map[string]any{
		"custom_commands": []string{"rm"},
	})
	if badSecResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for forbidden L1 custom command 'rm', got %d", badSecResp.StatusCode)
	}

	// Accept valid custom command and verify guard.Engine updated atomically.
	secResp, _ := env.doJSON(http.MethodPut, "/api/v1/settings/security", token, map[string]any{
		"custom_commands":   []string{"htop"},
		"disabled_builtins": []string{"curl"},
	})
	if secResp.StatusCode != http.StatusOK {
		t.Fatalf("put security failed: %d", secResp.StatusCode)
	}
	if res := env.guard.Evaluate("htop --version"); res.Level != guard.RiskLevelL1 {
		t.Fatalf("expected custom command htop to be L1, got %+v", res)
	}

	// Create LLM provider and verify API key is strictly redacted.
	secretKey := "sk-super-secret-live-key-9876"
	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":     "OpenAI Prod",
		"base_url": mockOpenAI.URL + "/v1",
		"api_key":  secretKey,
		"model_id": "gpt-4o-mini",
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create llm provider failed: %d %s", createResp.StatusCode, createRaw)
	}
	if strings.Contains(string(createRaw), secretKey) || strings.Contains(string(createRaw), "v1:") {
		t.Fatalf("API key leaked in create response: %s", createRaw)
	}
	var provider api.LLMProviderResponse
	_ = json.Unmarshal(createRaw, &provider)
	if !provider.APIKeySet || provider.APIKeyMasked != "sk-***9876" || !provider.IsDefault {
		t.Fatalf("unexpected provider response: %+v", provider)
	}

	// List LLM providers and verify redaction.
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/settings/llm-providers", token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list providers failed: %d", listResp.StatusCode)
	}
	if strings.Contains(string(listRaw), secretKey) || strings.Contains(string(listRaw), "v1:") {
		t.Fatalf("API key leaked in list response: %s", listRaw)
	}

	// Test saved provider connectivity & tool calling.
	testResp, testRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/"+provider.ID+"/test", token, nil)
	if testResp.StatusCode != http.StatusOK {
		t.Fatalf("test saved provider failed: %d %s", testResp.StatusCode, testRaw)
	}
	var testOut ai.ConnectionTestResult
	_ = json.Unmarshal(testRaw, &testOut)
	if !testOut.OK || !testOut.ToolCallingSupported {
		t.Fatalf("expected ok & tool_calling_supported, got %+v", testOut)
	}

	// Test raw provider endpoint.
	rawTestResp, rawTestBody := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/test", token, map[string]any{
		"base_url": mockOpenAI.URL + "/v1",
		"api_key":  secretKey,
		"model_id": "gpt-4o-mini",
	})
	if rawTestResp.StatusCode != http.StatusOK || !strings.Contains(string(rawTestBody), `"tool_calling_supported":true`) {
		t.Fatalf("test raw provider failed: %d %s", rawTestResp.StatusCode, rawTestBody)
	}

	// GET /api/v1/settings overview.
	setResp, setRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if setResp.StatusCode != http.StatusOK {
		t.Fatalf("get settings failed: %d", setResp.StatusCode)
	}
	var ov api.SettingsOverviewResponse
	_ = json.Unmarshal(setRaw, &ov)
	if ov.GlobalContext != "Always check journalctl first" || !ov.HasLLMProvider || ov.LLMProvidersCount != 1 || len(ov.BuiltinL3Rules) == 0 || len(ov.BuiltinL1Rules) == 0 {
		t.Fatalf("unexpected settings overview: %+v", ov)
	}

	// Update, set default, and delete provider.
	updResp, _ := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+provider.ID, token, map[string]any{
		"name": "OpenAI Renamed",
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("update provider failed: %d", updResp.StatusCode)
	}
	defResp, _ := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/"+provider.ID+"/default", token, nil)
	if defResp.StatusCode != http.StatusOK {
		t.Fatalf("set default provider failed: %d", defResp.StatusCode)
	}
	delResp, _ := env.doJSON(http.MethodDelete, "/api/v1/settings/llm-providers/"+provider.ID, token, nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete provider failed: %d", delResp.StatusCode)
	}
}

func TestUnifiedSSE_Connected_AI_Heartbeat_RelayLost_AndCleanup(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("AdminPass123!")

	// Seed one offline and one relay_lost node so connected badge counts are non-zero.
	_ = env.store.Nodes().Create(context.Background(), &store.Node{
		ID:         "node_gw",
		Name:       "gw-01",
		SecretHash: store.HashNodeSecret("sec_gw"),
		Status:     store.NodeStatusOffline,
	})
	relayID := "node_gw"
	_ = env.store.Nodes().Create(context.Background(), &store.Node{
		ID:             "node_db",
		Name:           "db-01",
		SecretHash:     store.HashNodeSecret("sec_db"),
		Status:         store.NodeStatusRelayLost,
		ConnectMode:    protocol.ConnectModeRelay,
		ViaRelayNodeID: &relayID,
	})

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.ts.URL+"/api/v1/events?session_id=sess_1", nil)
	if err != nil {
		t.Fatalf("new sse request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect sse: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on sse, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no, got %q", resp.Header.Get("X-Accel-Buffering"))
	}

	type sseFrame struct {
		event string
		data  string
	}
	framesCh := make(chan sseFrame, 32)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		var curEvent, curData string
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if curEvent != "" || curData != "" {
					framesCh <- sseFrame{event: curEvent, data: curData}
					curEvent, curData = "", ""
				}
				continue
			}
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				curEvent = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				curData = v
			}
		}
		close(framesCh)
	}()

	readEvent := func(wantEvent string) sseFrame {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case f, ok := <-framesCh:
				if !ok {
					t.Fatalf("sse stream closed while waiting for %q", wantEvent)
				}
				if f.event == "ping" && wantEvent != "ping" {
					continue
				}
				if f.event == wantEvent {
					return f
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for sse event %q", wantEvent)
			}
		}
	}

	// 1. Initial `connected` event with badge counts.
	connFrame := readEvent("connected")
	var connEv api.ConnectedEvent
	if err := json.Unmarshal([]byte(connFrame.data), &connEv); err != nil {
		t.Fatalf("decode connected event: %v", err)
	}
	if connEv.OfflineNodesCount != 1 || connEv.RelayLostNodesCount != 1 || connEv.HasLLMProvider {
		t.Fatalf("unexpected connected badge counts: %+v", connEv)
	}

	// 2. Session-filtered AI event (other session ignored, matching session delivered).
	env.broker.PublishAIEvent(ai.Event{
		Type:      ai.EventAssistantDelta,
		SessionID: "sess_other",
		Timestamp: env.clock.Now(),
		Delta:     &ai.StreamDelta{Content: "should not arrive"},
	})
	env.broker.PublishAIEvent(ai.Event{
		Type:      ai.EventAssistantDelta,
		SessionID: "sess_1",
		Timestamp: env.clock.Now(),
		Delta:     &ai.StreamDelta{Content: "hello from AI"},
	})
	env.broker.PublishAIEvent(ai.Event{
		Type:      ai.EventCommandStream,
		SessionID: "sess_1",
		TaskID:    "task_1",
		NodeID:    "node_gw",
		Timestamp: env.clock.Now(),
		Stream:    protocol.StreamStdout,
		Chunk:     "line 1\n",
	})
	env.broker.PublishNodeHeartbeat(api.NodeHeartbeatEvent{
		NodeID:          "node_gw",
		Status:          store.NodeStatusOnline,
		Metrics:         &protocol.HeartbeatPayload{CPUPct: 22.5, MemPct: 45.0, DiskPct: 60.0},
		LastHeartbeatAt: env.clock.Now(),
	})
	env.broker.PublishNodeStatus(hub.NodeStatusEvent{
		NodeID:         "node_db",
		OldStatus:      store.NodeStatusOnline,
		NewStatus:      store.NodeStatusRelayLost,
		ViaRelayNodeID: "node_gw",
		Reason:         "relay_disconnected",
		Timestamp:      env.clock.Now(),
	})

	deltaFrame := readEvent("assistant_delta")
	if !strings.Contains(deltaFrame.data, "hello from AI") {
		t.Fatalf("unexpected assistant_delta: %s", deltaFrame.data)
	}
	streamFrame := readEvent("command_stream")
	if !strings.Contains(streamFrame.data, "line 1") {
		t.Fatalf("unexpected command_stream: %s", streamFrame.data)
	}
	hbFrame := readEvent("node_heartbeat")
	if !strings.Contains(hbFrame.data, `"cpu_pct":22.5`) {
		t.Fatalf("unexpected node_heartbeat: %s", hbFrame.data)
	}
	statusFrame := readEvent("node_status")
	if !strings.Contains(statusFrame.data, `"relay_lost"`) {
		t.Fatalf("unexpected node_status: %s", statusFrame.data)
	}

	// 3. Disconnect client and verify clean subscriber cleanup.
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if env.broker.SubscriberCount() == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if env.broker.SubscriberCount() != 0 {
		t.Fatalf("expected 0 subscribers after client disconnect, got %d", env.broker.SubscriberCount())
	}
}

func TestCancelTaskAndAbortSession_Errors(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("AdminPass123!")

	_, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{"title": "abort test"})
	var sess api.SessionResponse
	_ = json.Unmarshal(raw, &sess)

	abortResp, _ := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/abort", token, nil)
	if abortResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when aborting idle session, got %d", abortResp.StatusCode)
	}

	cancelResp, _ := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/tasks/task_missing/cancel", token, nil)
	if cancelResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when canceling task on idle session, got %d", cancelResp.StatusCode)
	}

	// Verify err wrapping sentinel compatibility isn't broken.
	if errors.Is(api.ErrNodeNotFound, api.ErrInvalidRequest) {
		t.Fatalf("sentinel errors must remain distinct")
	}
}

// --- Phase 4 Multi-Protocol Settings, Security & Codex OAuth API Tests ---

func TestSettings_NewEndpoints_RequireAuth(t *testing.T) {
	env := newTestEnv(t)

	cases := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/settings/llm-providers/presets", nil},
		{http.MethodPost, "/api/v1/settings/llm-providers/models", map[string]any{"provider_type": "claude"}},
		{http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/start", map[string]any{}},
		{http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", map[string]any{"flow_id": "x", "callback_input": "http://localhost:1455/auth/callback?code=a&state=b"}},
		{http.MethodPost, "/api/v1/settings/llm-providers/llm_1/oauth/refresh", nil},
		{http.MethodDelete, "/api/v1/settings/llm-providers/llm_1/oauth", nil},
	}

	for _, tc := range cases {
		resp, _ := env.doJSON(tc.method, tc.path, "", tc.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unauthenticated %s %s, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestSettings_LLMProviders_LegacyPayloadCompatibility(t *testing.T) {
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-legacy\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer mockOpenAI.Close()

	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		cfg.LLMTestHTTPClient = mockOpenAI.Client()
	})
	token, _ := env.setupAndLogin("AdminPass123!")

	// 1. Legacy create payload with API key (omits provider_type, wire_api, auth_type).
	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":     "Legacy Keyed OpenAI",
		"base_url": mockOpenAI.URL + "/v1",
		"api_key":  "sk-legacy-secret-123456",
		"model_id": "gpt-4o",
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("legacy keyed create failed: %d %s", createResp.StatusCode, createRaw)
	}
	var p1 api.LLMProviderResponse
	_ = json.Unmarshal(createRaw, &p1)
	if p1.ProviderType != store.ProviderTypeOpenAI || p1.WireAPI != store.WireAPIOpenAIChat || p1.AuthType != store.AuthTypeAPIKey {
		t.Fatalf("unexpected legacy defaults: %+v", p1)
	}
	if !p1.APIKeySet || p1.APIKeyMasked != "sk-***3456" || p1.OAuthConnected || p1.OAuthStatus != oauth.OAuthStatusDisconnected {
		t.Fatalf("unexpected credential status: %+v", p1)
	}

	// 2. Legacy create payload without API key (e.g., local vLLM/Ollama on OpenAI compat).
	createResp2, createRaw2 := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":     "Legacy No-Key Gateway",
		"base_url": mockOpenAI.URL + "/v1",
		"model_id": "llama3",
	})
	if createResp2.StatusCode != http.StatusCreated {
		t.Fatalf("legacy keyless create failed: %d %s", createResp2.StatusCode, createRaw2)
	}
	var p2 api.LLMProviderResponse
	_ = json.Unmarshal(createRaw2, &p2)
	if p2.ProviderType != store.ProviderTypeOpenAI || p2.WireAPI != store.WireAPIOpenAIChat || p2.AuthType != store.AuthTypeNone || p2.APIKeySet {
		t.Fatalf("unexpected keyless defaults: %+v", p2)
	}

	// 3. Legacy raw /test payload without provider_type/wire_api/auth_type.
	testResp, testRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/test", token, map[string]any{
		"base_url": mockOpenAI.URL + "/v1",
		"api_key":  "sk-legacy-secret-123456",
		"model_id": "gpt-4o",
	})
	if testResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy /test failed: %d %s", testResp.StatusCode, testRaw)
	}
	var testOut wire.ConnectionTestResult
	_ = json.Unmarshal(testRaw, &testOut)
	if !testOut.OK || !testOut.ToolCallingSupported {
		t.Fatalf("expected legacy /test ok & tool_calling_supported, got %+v", testOut)
	}
}

func TestSettings_LLMProviders_All7Modes_PreserveKey_And_AuthTypeSwitchCleanup(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("AdminPass123!")

	// 1. GET /presets returns all 7 modes + opencode_go_rules.
	presetResp, presetRaw := env.doJSON(http.MethodGet, "/api/v1/settings/llm-providers/presets", token, nil)
	if presetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /presets failed: %d %s", presetResp.StatusCode, presetRaw)
	}
	var catalog providers.PresetsCatalog
	if err := json.Unmarshal(presetRaw, &catalog); err != nil {
		t.Fatalf("decode /presets: %v", err)
	}
	if len(catalog.Presets) != 7 || len(catalog.OpenCodeGoRules) < 4 {
		t.Fatalf("expected 7 presets and >=4 opencode_go rules, got presets=%d rules=%d", len(catalog.Presets), len(catalog.OpenCodeGoRules))
	}

	// 2. Create all 7 modes (including OpenCode Go prefix auto-resolution).
	modePayloads := []struct {
		body     map[string]any
		wantType store.ProviderType
		wantWire store.WireAPI
		wantAuth store.AuthType
	}{
		{
			body:     map[string]any{"name": "Mode OpenAI", "provider_type": "openai", "wire_api": "openai_responses", "api_key": "sk-openai-test-0001", "model_id": "gpt-5.4"},
			wantType: store.ProviderTypeOpenAI, wantWire: store.WireAPIOpenAIResponses, wantAuth: store.AuthTypeAPIKey,
		},
		{
			body:     map[string]any{"name": "Mode Claude", "provider_type": "claude", "api_key": "sk-ant-test-0002", "model_id": "claude-sonnet-4-6", "extra_config": map[string]any{"max_tokens": 8192, "thinking_level": "low"}},
			wantType: store.ProviderTypeClaude, wantWire: store.WireAPIAnthropicMessages, wantAuth: store.AuthTypeAPIKey,
		},
		{
			body:     map[string]any{"name": "Mode Gemini", "provider_type": "gemini", "api_key": "AIzaSyTestFakeKey00003", "model_id": "gemini-2.5-pro"},
			wantType: store.ProviderTypeGemini, wantWire: store.WireAPIGeminiGenerate, wantAuth: store.AuthTypeAPIKey,
		},
		{
			body:     map[string]any{"name": "Mode DeepSeek", "provider_type": "deepseek", "api_key": "sk-deepseek-test-0004", "model_id": "deepseek-reasoner"},
			wantType: store.ProviderTypeDeepSeek, wantWire: store.WireAPIOpenAIChat, wantAuth: store.AuthTypeAPIKey,
		},
		{
			// Omit wire_api & base_url on opencode_go -> prefix "claude-" auto-selects anthropic_messages.
			body:     map[string]any{"name": "Mode OpenCode Go", "provider_type": "opencode_go", "api_key": "sk-ocg-test-0005", "model_id": "claude-sonnet-4-6"},
			wantType: store.ProviderTypeOpenCodeGo, wantWire: store.WireAPIAnthropicMessages, wantAuth: store.AuthTypeAPIKey,
		},
		{
			body:     map[string]any{"name": "Mode Ollama Pro", "provider_type": "ollama_pro", "base_url": "http://127.0.0.1:11434", "model_id": "qwen3-coder", "extra_config": map[string]any{"num_ctx": 32768}},
			wantType: store.ProviderTypeOllamaPro, wantWire: store.WireAPIOllamaChat, wantAuth: store.AuthTypeNone,
		},
		{
			body:     map[string]any{"name": "Mode Codex", "provider_type": "codex", "model_id": "gpt-5.4"},
			wantType: store.ProviderTypeCodex, wantWire: store.WireAPIOpenAIResponses, wantAuth: store.AuthTypeOAuthCodex,
		},
	}

	created := make(map[store.ProviderType]api.LLMProviderResponse, len(modePayloads))
	for _, tc := range modePayloads {
		resp, raw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, tc.body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s failed: %d %s", tc.wantType, resp.StatusCode, raw)
		}
		var out api.LLMProviderResponse
		_ = json.Unmarshal(raw, &out)
		if out.ProviderType != tc.wantType || out.WireAPI != tc.wantWire || out.AuthType != tc.wantAuth {
			t.Fatalf("mode %s mismatch: got (%s, %s, %s), want (%s, %s, %s)",
				tc.wantType, out.ProviderType, out.WireAPI, out.AuthType, tc.wantType, tc.wantWire, tc.wantAuth)
		}
		created[tc.wantType] = out
	}

	// Reject reserved header in extra_config.custom_headers.
	badHdrResp, _ := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":          "Bad Header",
		"provider_type": "openai",
		"api_key":       "sk-test-key-0001",
		"model_id":      "gpt-4o",
		"extra_config":  map[string]any{"custom_headers": map[string]string{"Authorization": "Bearer evil"}},
	})
	if badHdrResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for reserved custom header, got %d", badHdrResp.StatusCode)
	}

	// 3. Update provider without api_key -> original encrypted key is preserved.
	claudeID := created[store.ProviderTypeClaude].ID
	origRec, err := env.store.LLMProviders().GetByID(context.Background(), claudeID)
	if err != nil {
		t.Fatalf("load claude provider: %v", err)
	}
	updResp, updRaw := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+claudeID, token, map[string]any{
		"name": "Mode Claude Updated",
	})
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("update claude failed: %d %s", updResp.StatusCode, updRaw)
	}
	afterRec, _ := env.store.LLMProviders().GetByID(context.Background(), claudeID)
	if afterRec.APIKeyEncrypted != origRec.APIKeyEncrypted || afterRec.APIKeyEncrypted == "" {
		t.Fatalf("expected original APIKeyEncrypted preserved when api_key omitted")
	}

	// 4. Switch auth_type from api_key -> none clears APIKeyEncrypted in DB.
	openaiID := created[store.ProviderTypeOpenAI].ID
	swResp, swRaw := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+openaiID, token, map[string]any{
		"auth_type": "none",
	})
	if swResp.StatusCode != http.StatusOK {
		t.Fatalf("switch openai auth_type to none failed: %d %s", swResp.StatusCode, swRaw)
	}
	openaiAfter, _ := env.store.LLMProviders().GetByID(context.Background(), openaiID)
	if openaiAfter.APIKeyEncrypted != "" || openaiAfter.AuthType != store.AuthTypeNone {
		t.Fatalf("expected APIKeyEncrypted cleared after switching to none, got auth=%s key=%q", openaiAfter.AuthType, openaiAfter.APIKeyEncrypted)
	}

	// 5. Switch auth_type from oauth_codex -> api_key clears OAuthTokensEncrypted/AccountID/ExpiresAt.
	codexID := created[store.ProviderTypeCodex].ID
	exp := env.clock.Now().Add(time.Hour)
	if err := env.store.LLMProviders().UpdateOAuthTokens(context.Background(), codexID, "v1:fake-oauth-blob", "acct_1234567890", &exp); err != nil {
		t.Fatalf("seed codex oauth tokens: %v", err)
	}
	swCodexResp, swCodexRaw := env.doJSON(http.MethodPut, "/api/v1/settings/llm-providers/"+codexID, token, map[string]any{
		"provider_type": "openai",
		"wire_api":      "openai_chat",
		"auth_type":     "api_key",
		"api_key":       "sk-new-openai-key-9999",
	})
	if swCodexResp.StatusCode != http.StatusOK {
		t.Fatalf("switch codex to openai api_key failed: %d %s", swCodexResp.StatusCode, swCodexRaw)
	}
	codexAfter, _ := env.store.LLMProviders().GetByID(context.Background(), codexID)
	if codexAfter.OAuthTokensEncrypted != "" || codexAfter.OAuthAccountID != "" || codexAfter.OAuthExpiresAt != nil {
		t.Fatalf("expected OAuth fields cleared when switching away from oauth_codex, got %+v", codexAfter)
	}
	if codexAfter.APIKeyEncrypted == "" {
		t.Fatalf("expected new APIKeyEncrypted set after switch")
	}
}

func TestSettings_LLMProviders_CrossOriginKeyExfiltrationBlocked(t *testing.T) {
	const savedSecret = "sk-saved-secret-must-never-leak-7777"
	var origHits, evilHits int
	var mu sync.Mutex

	origSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		origHits++
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+savedSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"gpt-5.4"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-orig\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer origSrv.Close()

	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		evilHits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		cfg.LLMTestHTTPClient = origSrv.Client()
	})
	token, _ := env.setupAndLogin("AdminPass123!")

	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":     "Orig Provider",
		"base_url": origSrv.URL + "/v1",
		"api_key":  savedSecret,
		"model_id": "gpt-4o",
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create provider failed: %d %s", createResp.StatusCode, createRaw)
	}
	var saved api.LLMProviderResponse
	_ = json.Unmarshal(createRaw, &saved)

	// 1. Draft /test with provider_id + empty api_key + DIFFERENT base_url origin -> 400, zero hits on evilSrv!
	testCrossResp, testCrossRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/test", token, map[string]any{
		"provider_id": saved.ID,
		"base_url":    evilSrv.URL + "/v1",
		"model_id":    "gpt-4o",
	})
	if testCrossResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when changing base_url on draft /test with empty api_key, got %d %s", testCrossResp.StatusCode, testCrossRaw)
	}

	// 2. Draft /models with provider_id + empty api_key + DIFFERENT base_url origin -> 400, zero hits on evilSrv!
	modelsCrossResp, modelsCrossRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/models", token, map[string]any{
		"provider_id": saved.ID,
		"base_url":    evilSrv.URL + "/v1",
	})
	if modelsCrossResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when changing base_url on /models with empty api_key, got %d %s", modelsCrossResp.StatusCode, modelsCrossRaw)
	}

	mu.Lock()
	gotEvil := evilHits
	mu.Unlock()
	if gotEvil != 0 {
		t.Fatalf("SECURITY FAILURE: evil server received %d requests (key exfiltration attempt was not blocked)", gotEvil)
	}

	// 3. Same-origin draft /test & /models with provider_id + empty api_key SUCCEED by reusing saved key.
	testSameResp, testSameRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/test", token, map[string]any{
		"provider_id": saved.ID,
		"base_url":    origSrv.URL + "/v1",
		"model_id":    "gpt-4o",
	})
	if testSameResp.StatusCode != http.StatusOK || !strings.Contains(string(testSameRaw), `"ok":true`) {
		t.Fatalf("same-origin draft /test failed: %d %s", testSameResp.StatusCode, testSameRaw)
	}

	modelsSameResp, modelsSameRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/models", token, map[string]any{
		"provider_id": saved.ID,
		"base_url":    origSrv.URL + "/v1",
	})
	if modelsSameResp.StatusCode != http.StatusOK || !strings.Contains(string(modelsSameRaw), `"source":"remote"`) {
		t.Fatalf("same-origin /models failed: %d %s", modelsSameResp.StatusCode, modelsSameRaw)
	}

	mu.Lock()
	gotOrig := origHits
	mu.Unlock()
	if gotOrig < 2 {
		t.Fatalf("expected >=2 hits to orig server, got %d", gotOrig)
	}
}

// fakeCodexOAuthService is an in-memory CodexOAuthService backed by real AES-256-GCM
// encryption and the real SQLite repository for deterministic API end-to-end tests.
type fakeCodexOAuthService struct {
	mu           sync.Mutex
	repo         store.LLMProviderRepository
	encryptor    *store.Encryptor
	nowFn        func() time.Time
	flows        map[string]string // flowID -> state
	pending      map[string]*oauth.PendingOAuthCredentials
	cleanedUp    []string
	accessToken  string
	refreshToken string
	accountID    string
	refreshCount int
}

var _ api.CodexOAuthService = (*fakeCodexOAuthService)(nil)

func newFakeCodexOAuthService(repo store.LLMProviderRepository, enc *store.Encryptor, nowFn func() time.Time) *fakeCodexOAuthService {
	return &fakeCodexOAuthService{
		repo:         repo,
		encryptor:    enc,
		nowFn:        nowFn,
		flows:        make(map[string]string),
		pending:      make(map[string]*oauth.PendingOAuthCredentials),
		accessToken:  "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.fake_access_token_1111",
		refreshToken: "rt_fake_refresh_token_secret_2222",
		accountID:    "acct_1234567890abcd",
	}
}

func (f *fakeCodexOAuthService) StartPKCEFlow(providerID string) (*oauth.PKCEFlowStartResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	flowID := fmt.Sprintf("oauth_flow_%d", len(f.flows)+1)
	state := fmt.Sprintf("state_val_%d", len(f.flows)+1)
	f.flows[flowID] = state
	return &oauth.PKCEFlowStartResult{
		FlowID:       flowID,
		AuthorizeURL: "https://auth.openai.com/oauth/authorize?client_id=app_EMoamEEZ73f0CkXaXp7hrann&state=" + state,
		ExpiresAt:    f.nowFn().Add(10 * time.Minute),
	}, nil
}

func (f *fakeCodexOAuthService) ExchangeCallback(ctx context.Context, flowID, callbackInput string) (*oauth.ExchangeResult, error) {
	u, err := http.NewRequest(http.MethodGet, callbackInput, nil)
	if err != nil {
		return nil, oauth.ErrInvalidCallbackInput
	}
	q := u.URL.Query()
	return f.ExchangeCode(ctx, flowID, q.Get("code"), q.Get("state"))
}

func (f *fakeCodexOAuthService) ExchangeCode(_ context.Context, flowID, code, state string) (*oauth.ExchangeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	wantState, ok := f.flows[flowID]
	if !ok {
		return nil, oauth.ErrFlowNotFound
	}
	delete(f.flows, flowID)
	if code == "" || state != wantState {
		return nil, oauth.ErrStateMismatch
	}
	exp := f.nowFn().Add(time.Hour)
	encBlob, err := f.encryptor.Encrypt(fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"account_id":%q,"expires_at":%d}`,
		f.accessToken, f.refreshToken, f.accountID, exp.Unix()))
	if err != nil {
		return nil, oauth.ErrCredentialCrypto
	}
	pendingID := fmt.Sprintf("poauth_%d", len(f.pending)+1)
	f.pending[pendingID] = &oauth.PendingOAuthCredentials{
		PendingID:       pendingID,
		TokensEncrypted: encBlob,
		AccessToken:     f.accessToken,
		RefreshToken:    f.refreshToken,
		AccountID:       f.accountID,
		ExpiresAt:       exp,
	}
	return &oauth.ExchangeResult{
		PendingOAuthID:  pendingID,
		Connected:       true,
		AccountIDMasked: oauth.MaskAccountID(f.accountID),
		ExpiresAt:       exp,
		Status:          oauth.OAuthStatusValid,
	}, nil
}

func (f *fakeCodexOAuthService) PeekPendingOAuth(id string) (*oauth.PendingOAuthCredentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.pending[id]
	if !ok {
		return nil, oauth.ErrPendingNotFound
	}
	cp := *c
	return &cp, nil
}

func (f *fakeCodexOAuthService) ConsumePendingOAuth(id string) (*oauth.PendingOAuthCredentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.pending[id]
	if !ok {
		return nil, oauth.ErrPendingNotFound
	}
	delete(f.pending, id)
	cp := *c
	return &cp, nil
}

func (f *fakeCodexOAuthService) GetValidToken(ctx context.Context, providerID string) (oauth.TokenPair, error) {
	p, err := f.repo.GetByID(ctx, providerID)
	if err != nil {
		return oauth.TokenPair{}, err
	}
	if strings.TrimSpace(p.OAuthTokensEncrypted) == "" {
		return oauth.TokenPair{}, oauth.ErrOAuthNotConnected
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	exp := f.nowFn().Add(time.Hour)
	if p.OAuthExpiresAt != nil {
		exp = *p.OAuthExpiresAt
	}
	return oauth.TokenPair{
		AccessToken: f.accessToken,
		AccountID:   f.accountID,
		ExpiresAt:   exp,
	}, nil
}

func (f *fakeCodexOAuthService) ForceRefresh(ctx context.Context, providerID, _ string) (oauth.TokenPair, error) {
	res, err := f.ManualRefresh(ctx, providerID)
	if err != nil {
		return oauth.TokenPair{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return oauth.TokenPair{
		AccessToken: f.accessToken,
		AccountID:   f.accountID,
		ExpiresAt:   res.ExpiresAt,
	}, nil
}

func (f *fakeCodexOAuthService) ManualRefresh(ctx context.Context, providerID string) (*oauth.ExchangeResult, error) {
	p, err := f.repo.GetByID(ctx, providerID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.OAuthTokensEncrypted) == "" {
		return nil, oauth.ErrOAuthNotConnected
	}
	f.mu.Lock()
	f.refreshCount++
	f.accessToken = fmt.Sprintf("eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.refreshed_token_%d", f.refreshCount)
	exp := f.nowFn().Add(2 * time.Hour)
	encBlob, encErr := f.encryptor.Encrypt(fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"account_id":%q,"expires_at":%d}`,
		f.accessToken, f.refreshToken, f.accountID, exp.Unix()))
	acc := f.accountID
	f.mu.Unlock()
	if encErr != nil {
		return nil, oauth.ErrCredentialCrypto
	}
	if err := f.repo.UpdateOAuthTokens(ctx, providerID, encBlob, acc, &exp); err != nil {
		return nil, err
	}
	return &oauth.ExchangeResult{
		ProviderID:      providerID,
		Connected:       true,
		AccountIDMasked: oauth.MaskAccountID(acc),
		ExpiresAt:       exp,
		Status:          oauth.OAuthStatusValid,
	}, nil
}

func (f *fakeCodexOAuthService) RevokeProvider(ctx context.Context, providerID string) error {
	if err := f.repo.UpdateOAuthTokens(ctx, providerID, "", "", nil); err != nil {
		return err
	}
	f.CleanupProvider(providerID)
	return nil
}

func (f *fakeCodexOAuthService) RebindPendingCredentialsForOrigin(creds *oauth.PendingOAuthCredentials, _ string) (string, error) {
	if creds == nil {
		return "", oauth.ErrPendingNotFound
	}
	return creds.TokensEncrypted, nil
}

func (f *fakeCodexOAuthService) RunExclusive(_ context.Context, _ string, _ bool, fn func() error) error {
	return fn()
}

func (f *fakeCodexOAuthService) ApplyOAuthCredentials(ctx context.Context, providerID, tokensEncrypted, accountID string, expiresAt *time.Time) error {
	return f.repo.UpdateOAuthTokens(ctx, providerID, tokensEncrypted, accountID, expiresAt)
}

func (f *fakeCodexOAuthService) CleanupProvider(providerID string) {
	f.mu.Lock()
	f.cleanedUp = append(f.cleanedUp, providerID)
	f.mu.Unlock()
}

func TestSettings_CodexOAuth_FullLifecycle_And_Redaction(t *testing.T) {
	// Mock Codex /codex/responses SSE server exercised by the real openai_responses driver.
	var codexProbeCount int
	var probeMu sync.Mutex
	mockCodexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/codex/responses") {
			http.Error(w, "bad path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("chatgpt-account-id") == "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing codex headers", http.StatusUnauthorized)
			return
		}
		probeMu.Lock()
		codexProbeCount++
		probeMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		sse := "" +
			"event: response.output_item.added\n" +
			"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_probe1\",\"type\":\"function_call\",\"call_id\":\"call_probe1\",\"name\":\"ping\",\"arguments\":\"\"}}\n\n" +
			"event: response.function_call_arguments.done\n" +
			"data: {\"type\":\"response.function_call_arguments.done\",\"output_index\":0,\"item_id\":\"fc_probe1\",\"arguments\":\"{}\"}\n\n" +
			"event: response.output_item.done\n" +
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_probe1\",\"type\":\"function_call\",\"call_id\":\"call_probe1\",\"name\":\"ping\",\"arguments\":\"{}\"}}\n\n" +
			"event: response.completed\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_probe1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n"
		_, _ = w.Write([]byte(sse))
	}))
	defer mockCodexSrv.Close()

	var fakeOAuth *fakeCodexOAuthService
	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		enc, err := store.NewEncryptor(cfg.MasterKey)
		if err != nil {
			t.Fatalf("new encryptor: %v", err)
		}
		fakeOAuth = newFakeCodexOAuthService(cfg.Store.LLMProviders(), enc, cfg.Now)
		cfg.CodexOAuthManager = fakeOAuth
		cfg.LLMTestHTTPClient = mockCodexSrv.Client()
	})
	token, _ := env.setupAndLogin("AdminPass123!")

	assertRedacted := func(label string, raw []byte) {
		t.Helper()
		s := string(raw)
		for _, forbidden := range []string{
			fakeOAuth.accessToken,
			fakeOAuth.refreshToken,
			fakeOAuth.accountID,
			"code_verifier",
			"v1:",
		} {
			if forbidden != "" && strings.Contains(s, forbidden) {
				t.Fatalf("SECURITY FAILURE [%s]: response leaked forbidden value %q: %s", label, forbidden, s)
			}
		}
	}

	// 1. Start PKCE flow.
	startResp, startRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/start", token, map[string]any{})
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("codex oauth start failed: %d %s", startResp.StatusCode, startRaw)
	}
	assertRedacted("oauth/start", startRaw)
	var startOut oauth.PKCEFlowStartResult
	_ = json.Unmarshal(startRaw, &startOut)
	if startOut.FlowID == "" || !strings.Contains(startOut.AuthorizeURL, "state=") {
		t.Fatalf("unexpected start output: %+v", startOut)
	}
	stateVal := strings.Split(startOut.AuthorizeURL, "state=")[1]

	// 2. Exchange callback URL -> returns pending_oauth_id & masked account, zero tokens.
	exchResp, exchRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/codex/oauth/exchange", token, map[string]any{
		"flow_id":        startOut.FlowID,
		"callback_input": "http://localhost:1455/auth/callback?code=auth_code_xyz&state=" + stateVal,
	})
	if exchResp.StatusCode != http.StatusOK {
		t.Fatalf("codex oauth exchange failed: %d %s", exchResp.StatusCode, exchRaw)
	}
	assertRedacted("oauth/exchange", exchRaw)
	var exchOut api.CodexOAuthExchangeResponse
	_ = json.Unmarshal(exchRaw, &exchOut)
	if !exchOut.OK || exchOut.PendingOAuthID == "" || !exchOut.OAuthConnected || exchOut.OAuthAccountMasked != "acct***abcd" {
		t.Fatalf("unexpected exchange output: %+v", exchOut)
	}

	// 3. Draft /test with pending_oauth_id TWICE in a row -> both succeed (Peek does NOT consume!).
	for attempt := 1; attempt <= 2; attempt++ {
		testResp, testRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/test", token, map[string]any{
			"provider_type":    "codex",
			"base_url":         mockCodexSrv.URL + "/backend-api",
			"model_id":         "gpt-5.4",
			"pending_oauth_id": exchOut.PendingOAuthID,
		})
		if testResp.StatusCode != http.StatusOK {
			t.Fatalf("codex draft /test attempt %d failed: %d %s", attempt, testResp.StatusCode, testRaw)
		}
		assertRedacted(fmt.Sprintf("draft/test#%d", attempt), testRaw)
		var res wire.ConnectionTestResult
		_ = json.Unmarshal(testRaw, &res)
		if !res.OK || !res.ToolCallingSupported {
			t.Fatalf("codex draft /test attempt %d unexpected result: %+v", attempt, res)
		}
	}
	probeMu.Lock()
	gotProbes := codexProbeCount
	probeMu.Unlock()
	if gotProbes != 2 {
		t.Fatalf("expected 2 real Codex SSE probes, got %d", gotProbes)
	}

	// 4. Create Codex provider with pending_oauth_id -> persisted to SQLite & consumed.
	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers", token, map[string]any{
		"name":             "Codex Prod",
		"provider_type":    "codex",
		"base_url":         mockCodexSrv.URL + "/backend-api",
		"model_id":         "gpt-5.4",
		"pending_oauth_id": exchOut.PendingOAuthID,
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create codex provider failed: %d %s", createResp.StatusCode, createRaw)
	}
	assertRedacted("create-codex", createRaw)
	var prov api.LLMProviderResponse
	_ = json.Unmarshal(createRaw, &prov)
	if !prov.OAuthConnected || prov.OAuthStatus != oauth.OAuthStatusValid || prov.OAuthAccountMasked != "acct***abcd" {
		t.Fatalf("unexpected codex provider response: %+v", prov)
	}

	// Verify pending_oauth_id was consumed (subsequent draft /test with it fails).
	consumedResp, consumedRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/test", token, map[string]any{
		"provider_type":    "codex",
		"base_url":         mockCodexSrv.URL + "/backend-api",
		"model_id":         "gpt-5.4",
		"pending_oauth_id": exchOut.PendingOAuthID,
	})
	if consumedResp.StatusCode != http.StatusOK || !strings.Contains(string(consumedRaw), `"ok":false`) {
		t.Fatalf("expected consumed pending_oauth_id test to report ok=false, got %d %s", consumedResp.StatusCode, consumedRaw)
	}

	// 5. GET list redaction assertion.
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/settings/llm-providers", token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list providers failed: %d %s", listResp.StatusCode, listRaw)
	}
	assertRedacted("list-providers", listRaw)

	// 6. Manual OAuth refresh -> returns updated masked state, zero leaked tokens.
	refResp, refRaw := env.doJSON(http.MethodPost, "/api/v1/settings/llm-providers/"+prov.ID+"/oauth/refresh", token, nil)
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("manual oauth refresh failed: %d %s", refResp.StatusCode, refRaw)
	}
	assertRedacted("oauth/refresh", refRaw)
	var refOut api.CodexOAuthExchangeResponse
	_ = json.Unmarshal(refRaw, &refOut)
	if !refOut.OK || !refOut.OAuthConnected || refOut.OAuthStatus != oauth.OAuthStatusValid {
		t.Fatalf("unexpected refresh output: %+v", refOut)
	}

	// 7. Revoke OAuth credentials via DELETE /{id}/oauth.
	revResp, revRaw := env.doJSON(http.MethodDelete, "/api/v1/settings/llm-providers/"+prov.ID+"/oauth", token, nil)
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("delete oauth failed: %d %s", revResp.StatusCode, revRaw)
	}
	var revOut map[string]any
	_ = json.Unmarshal(revRaw, &revOut)
	if revOut["oauth_connected"] != false || revOut["oauth_status"] != string(oauth.OAuthStatusDisconnected) {
		t.Fatalf("unexpected revoke response: %s", revRaw)
	}

	// 8. Selecting or running a session with unauthorized Codex provider returns clear Chinese error.
	sessCreateResp, sessCreateRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":           "Codex Auth Check",
		"llm_provider_id": prov.ID,
	})
	if sessCreateResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(sessCreateRaw), "Codex OAuth 尚未授权") {
		t.Fatalf("expected 400 with Chinese OAuth prompt on create session, got %d %s", sessCreateResp.StatusCode, sessCreateRaw)
	}

	// Even if a session uses default provider (which is our revoked Codex provider), posting a message returns 400 with clear Chinese hint.
	sessOKResp, sessOKRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title": "Default Codex Session",
	})
	if sessOKResp.StatusCode != http.StatusCreated {
		t.Fatalf("create default session failed: %d %s", sessOKResp.StatusCode, sessOKRaw)
	}
	var sess api.SessionResponse
	_ = json.Unmarshal(sessOKRaw, &sess)
	msgResp, msgRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", token, map[string]any{
		"content": "check cpu",
	})
	if msgResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(msgRaw), "Codex OAuth 尚未授权") {
		t.Fatalf("expected 400 with Chinese OAuth prompt on post message, got %d %s", msgResp.StatusCode, msgRaw)
	}

	// 9. Delete provider calls CleanupProvider.
	delResp, _ := env.doJSON(http.MethodDelete, "/api/v1/settings/llm-providers/"+prov.ID, token, nil)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete codex provider failed: %d", delResp.StatusCode)
	}
	fakeOAuth.mu.Lock()
	cleaned := append([]string(nil), fakeOAuth.cleanedUp...)
	fakeOAuth.mu.Unlock()
	if len(cleaned) == 0 || cleaned[len(cleaned)-1] != prov.ID {
		t.Fatalf("expected CleanupProvider(%s) called on delete, got %v", prov.ID, cleaned)
	}
}
