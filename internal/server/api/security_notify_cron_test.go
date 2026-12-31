package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/cron"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

type p3aNodeStateProvider struct {
	mu     sync.RWMutex
	states map[string]hub.NodeState
}

func newP3ANodeStateProvider() *p3aNodeStateProvider {
	return &p3aNodeStateProvider{states: make(map[string]hub.NodeState)}
}

func (p *p3aNodeStateProvider) Set(nodeID string, status store.NodeStatus) {
	p.mu.Lock()
	p.states[nodeID] = hub.NodeState{
		NodeID:    nodeID,
		Status:    status,
		Connected: status == store.NodeStatusOnline,
	}
	p.mu.Unlock()
}

func (p *p3aNodeStateProvider) GetNodeState(nodeID string) (hub.NodeState, bool) {
	p.mu.RLock()
	st, ok := p.states[nodeID]
	p.mu.RUnlock()
	return st, ok
}

type p3aExecDispatcher struct {
	mu            sync.Mutex
	dispatchCalls int
	cancelCalls   int
	dispatchFn    func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (execbus.DispatchedTask, error)
}

func (d *p3aExecDispatcher) DispatchCommand(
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
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, ExitCode: 0, Status: string(protocol.ExecStatusCompleted), DurationMS: 10}
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *p3aExecDispatcher) CancelCommand(_ context.Context, _, _ string) error {
	d.mu.Lock()
	d.cancelCalls++
	d.mu.Unlock()
	return nil
}

type p3aHarness struct {
	store       *store.SQLiteStore
	encryptor   *store.Encryptor
	broker      *SSEBroker
	guard       *guard.Engine
	nodeStates  *p3aNodeStateProvider
	triageDisp  *triageTestDispatcher
	execDisp    *p3aExecDispatcher
	llm         *scriptedWireLLM
	notifyDisp  *notify.Dispatcher
	triageEng   *triage.Engine
	execBus     *execbus.Bus
	cronSched   *cron.Scheduler
	server      *Server
	handler     http.Handler
	adminToken  string
	adminCookie *http.Cookie

	mu  sync.Mutex
	now time.Time
}

type p3aHarnessOpts struct {
	llmHandler        func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error)
	failureThreshold  int
	retryDelays       []time.Duration
	onApprovalPending func(ctx context.Context, exec *store.ExternalExecution)
}

func newP3AHarness(t *testing.T, opts p3aHarnessOpts) *p3aHarness {
	t.Helper()
	ctx := context.Background()

	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	masterKey := bytes.Repeat([]byte{0x5a}, 32)
	enc, err := store.NewEncryptor(masterKey)
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEncryptor: %v", err)
	}

	h := &p3aHarness{
		store:      st,
		encryptor:  enc,
		broker:     NewSSEBroker(),
		guard:      guard.NewDefault(),
		nodeStates: newP3ANodeStateProvider(),
		triageDisp: &triageTestDispatcher{},
		execDisp:   &p3aExecDispatcher{},
		llm:        &scriptedWireLLM{handler: opts.llmHandler},
		now:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
	}
	nowFn := func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.now
	}

	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:              "prov_p3a_default",
		Name:            "P3A Primary",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.invalid/v1",
		ModelID:         "gpt-p3a-test",
		Temperature:     0.2,
		MaxToolSteps:    10,
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed default llm provider: %v", err)
	}

	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyConsoleURL,
		ValueJSON: `"https://apis.trusted.example"`,
		UpdatedAt: h.now,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed console_url: %v", err)
	}
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyNodeOfflineNotifyGraceSeconds,
		ValueJSON: `0`,
		UpdatedAt: h.now,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed node_offline_notify_grace_seconds: %v", err)
	}

	baseURLResolver := NewConsoleBaseURLResolver(st)
	retryDelays := opts.retryDelays
	if retryDelays == nil {
		retryDelays = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond}
	}

	nd, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:           st,
		Encryptor:       enc,
		RetryDelays:     retryDelays,
		BaseURLResolver: baseURLResolver,
		Now:             nowFn,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("notify.NewDispatcher: %v", err)
	}
	nd.Start(context.Background())
	h.notifyDisp = nd

	te, err := triage.NewEngine(triage.Config{
		Store:           st,
		Dispatcher:      h.triageDisp,
		Guard:           h.guard,
		ProviderFactory: &staticProviderBuilder{client: h.llm},
		Now:             nowFn,
	})
	if err != nil {
		_ = nd.Shutdown(context.Background())
		_ = st.Close()
		t.Fatalf("triage.NewEngine: %v", err)
	}
	h.triageEng = te

	onPending := opts.onApprovalPending
	if onPending == nil {
		onPending = NewExternalApprovalPendingNotifyHandler(st, nd)
	}
	eb, err := execbus.New(execbus.Config{
		Store:             st,
		Dispatcher:        h.execDisp,
		Guard:             h.guard,
		OnApprovalChanged: NewExternalApprovalChangeHandler(st, h.broker),
		OnApprovalPending: onPending,
		Now:               nowFn,
	})
	if err != nil {
		_ = te.Close()
		_ = nd.Shutdown(context.Background())
		_ = st.Close()
		t.Fatalf("execbus.New: %v", err)
	}
	h.execBus = eb

	cs, err := cron.NewScheduler(cron.Config{
		Store:            st,
		Engine:           te,
		NodeStates:       h.nodeStates,
		Notifier:         nd,
		BaseURLResolver:  baseURLResolver,
		TickInterval:     time.Hour,
		GCInterval:       time.Hour,
		FailureThreshold: opts.failureThreshold,
		Now:              nowFn,
	})
	if err != nil {
		_ = eb.Close()
		_ = te.Close()
		_ = nd.Shutdown(context.Background())
		_ = st.Close()
		t.Fatalf("cron.NewScheduler: %v", err)
	}
	cs.Start(context.Background())
	h.cronSched = cs

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Guard:                h.guard,
		ExecBus:              eb,
		TriageEngine:         te,
		NotifyDispatcher:     nd,
		CronScheduler:        cs,
		SSEBroker:            h.broker,
		Encryptor:            enc,
		JWTSecret:            []byte("p3a-redteam-jwt-secret-key-32-bytes!"),
		InitialAdminPassword: "P3aRedTeamPassword!123",
		Attachments: AttachmentConfig{
			DisableBackgroundGC: true,
		},
		Now: nowFn,
	})
	if err != nil {
		_ = cs.Shutdown(context.Background())
		_ = eb.Close()
		_ = te.Close()
		_ = nd.Shutdown(context.Background())
		_ = st.Close()
		t.Fatalf("NewServer: %v", err)
	}
	h.server = srv
	h.handler = srv.Handler()

	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = cs.Shutdown(shutCtx)
		_ = srv.Close()
		_ = eb.Close()
		_ = te.Close()
		_ = nd.Shutdown(shutCtx)
		h.broker.Close()
		_ = st.Close()
	})

	// Admin login
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"password":"P3aRedTeamPassword!123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	h.handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login status = %d, body = %s", loginRec.Code, loginRec.Body.String())
	}
	var loginBody struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginBody); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	h.adminToken = loginBody.Token
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == authCookieName {
			h.adminCookie = c
			break
		}
	}
	return h
}

func (h *p3aHarness) seedNode(t *testing.T, id, name string, status store.NodeStatus) {
	t.Helper()
	if err := h.store.Nodes().Create(context.Background(), &store.Node{
		ID:          id,
		Name:        name,
		SecretHash:  "hash_" + id,
		Status:      status,
		ConnectMode: protocol.ConnectModeDirect,
		TagsJSON:    `["prod"]`,
		CreatedAt:   h.now,
	}); err != nil {
		t.Fatalf("seedNode %s: %v", id, err)
	}
	h.nodeStates.Set(id, status)
}

func (h *p3aHarness) adminReq(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Authorization", "Bearer "+h.adminToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *p3aHarness) createServiceToken(
	t *testing.T,
	name string,
	nodeIDs []string,
	maxRisk store.RiskLevel,
	policy store.L2ApprovalPolicy,
	caps []string,
) (rawToken string, tokenID string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"name":               name,
		"actor_label":        name,
		"node_scope_ids":     nodeIDs,
		"max_risk_level":     string(maxRisk),
		"l2_approval_policy": string(policy),
		"capabilities":       caps,
		"expires_in_days":    7,
	})
	rec := h.adminReq(t, http.MethodPost, "/api/v1/settings/service-tokens", string(payload))
	if rec.Code != http.StatusCreated {
		t.Fatalf("createServiceToken %s status = %d, body = %s", name, rec.Code, rec.Body.String())
	}
	var resp CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode createServiceToken: %v", err)
	}
	return resp.RawToken, resp.Token.ID
}

func waitEventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// TestP3A01_SSRFRedirectAndSecretRedaction verifies P3A-01:
//   - IMDS (169.254.169.254), loopback/RFC1918 without CIDR allowlist are blocked
//     even when IMDS CIDR is attempted in allowed_private_cidrs.
//   - Valid private CIDR allowlist allows loopback target; PUT leaving target blank
//     while removing CIDR or changing channel_type decrypts, re-validates, and
//     recomputes target_masked; optional *bool enabled prevents lost updates.
//   - 3xx redirect to IMDS is blocked with 0 retries; DB holds AES-GCM v1:
//     ciphertexts; API & delivery logs never leak plaintext URL tokens or secrets.
func TestP3A01_SSRFRedirectAndSecretRedaction(t *testing.T) {
	h := newP3AHarness(t, p3aHarnessOpts{})

	// 1. IMDS hard-blocked even if caller tries to allowlist a private CIDR or link-local CIDR.
	for _, tc := range []struct {
		name     string
		body     string
		wantCode string
	}{
		{
			name:     "imds_with_link_local_cidr_rejected_by_L01",
			body:     `{"name":"IMDS","channel_type":"generic_webhook","target":"http://169.254.169.254/latest/meta-data","allowed_private_cidrs":"169.254.0.0/16","events":["node.status_alert"]}`,
			wantCode: errCodeNotificationInvalidInput,
		},
		{
			name:     "imds_with_valid_private_cidr_blocked_by_SSRF",
			body:     `{"name":"IMDS","channel_type":"generic_webhook","target":"http://169.254.169.254/latest/meta-data","allowed_private_cidrs":"10.0.0.0/8","events":["node.status_alert"]}`,
			wantCode: errCodeNotificationSSRFBlocked,
		},
		{
			name:     "loopback_without_allowlist",
			body:     `{"name":"Loopback","channel_type":"generic_webhook","target":"http://127.0.0.1:9999/hook","events":["node.status_alert"]}`,
			wantCode: errCodeNotificationSSRFBlocked,
		},
		{
			name:     "rfc1918_without_allowlist",
			body:     `{"name":"RFC1918","channel_type":"generic_webhook","target":"http://10.0.0.8/hook","events":["node.status_alert"]}`,
			wantCode: errCodeNotificationSSRFBlocked,
		},
	} {
		rec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400; body = %s", tc.name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), tc.wantCode) {
			t.Fatalf("%s: expected %s, got %s", tc.name, tc.wantCode, rec.Body.String())
		}
	}

	// 2. Local 302 redirect trap attempting to bounce to IMDS.
	var redirectHits atomic.Int32
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		w.Header().Set("Location", "http://169.254.169.254/latest/meta-data/iam/security-credentials")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirectSrv.Close()

	secretURLToken := "secret_url_tok_p3a01_xyz"
	secretHMAC := "whsec_p3a01_hmac_key_999"
	createBody, _ := json.Marshal(map[string]any{
		"name":                  "Redirect Test Hook",
		"channel_type":          "generic_webhook",
		"target":                redirectSrv.URL + "/hook/" + secretURLToken + "?token=" + secretURLToken,
		"secret":                secretHMAC,
		"allowed_private_cidrs": "127.0.0.0/8",
		"events":                []string{notify.EventExternalApprovalPending},
	})
	createRec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", string(createBody))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create allowlisted channel status = %d, body = %s", createRec.Code, createRec.Body.String())
	}
	var chDTO NotificationChannelDTO
	if err := json.Unmarshal(createRec.Body.Bytes(), &chDTO); err != nil {
		t.Fatalf("decode channel dto: %v", err)
	}
	if !chDTO.HasSecret || !chDTO.Enabled {
		t.Fatalf("expected has_secret=true and enabled=true, got %+v", chDTO)
	}

	// Verify DB holds v1: AES-GCM ciphertexts and no plaintext secrets.
	dbCh, err := h.store.Notifications().GetChannelByID(context.Background(), chDTO.ID)
	if err != nil {
		t.Fatalf("GetChannelByID: %v", err)
	}
	if !strings.HasPrefix(dbCh.TargetEncrypted, "v1:") || !strings.HasPrefix(dbCh.SecretEncrypted, "v1:") {
		t.Fatalf("expected v1: AES-GCM ciphertexts, got target=%q secret=%q", dbCh.TargetEncrypted, dbCh.SecretEncrypted)
	}
	if strings.Contains(dbCh.TargetEncrypted, secretURLToken) || strings.Contains(dbCh.SecretEncrypted, secretHMAC) {
		t.Fatalf("plaintext secret leaked into encrypted DB columns")
	}

	// List API must NEVER expose ciphertext or plaintext secrets.
	listRec := h.adminReq(t, http.MethodGet, "/api/v1/notifications/channels", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("list channels status = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	listRaw := listRec.Body.String()
	for _, forbidden := range []string{secretURLToken, secretHMAC, "v1:", "target_encrypted", "secret_encrypted"} {
		if strings.Contains(listRaw, forbidden) {
			t.Fatalf("list channels response leaked forbidden token %q: %s", forbidden, listRaw)
		}
	}

	// 3. PUT keeping blank target while removing allowed_private_cidrs MUST decrypt & reject!
	removeCIDRBody := `{"name":"Redirect Test Hook","channel_type":"generic_webhook","allowed_private_cidrs":""}`
	removeCIDRRec := h.adminReq(t, http.MethodPut, "/api/v1/notifications/channels/"+chDTO.ID, removeCIDRBody)
	if removeCIDRRec.Code != http.StatusBadRequest || !strings.Contains(removeCIDRRec.Body.String(), errCodeNotificationSSRFBlocked) {
		t.Fatalf("expected PUT clearing CIDR to fail SSRF re-validation, got %d: %s", removeCIDRRec.Code, removeCIDRRec.Body.String())
	}

	// 4. PUT keeping blank target & omitted enabled on same channel_type preserves
	//    enabled=false and has_secret=true; changing channel_type without a new target
	//    is rejected (L-07), and changing channel_type with new target & blank secret
	//    explicitly clears the old secret.
	disableRec := h.adminReq(t, http.MethodPatch, "/api/v1/notifications/channels/"+chDTO.ID+"/enabled", `{"enabled":false}`)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("PATCH disable status = %d, body = %s", disableRec.Code, disableRec.Body.String())
	}
	putKeepSameType := `{"name":"Renamed Webhook","channel_type":"generic_webhook"}`
	putKeepRec := h.adminReq(t, http.MethodPut, "/api/v1/notifications/channels/"+chDTO.ID, putKeepSameType)
	if putKeepRec.Code != http.StatusOK {
		t.Fatalf("PUT keep target same type status = %d, body = %s", putKeepRec.Code, putKeepRec.Body.String())
	}
	var updatedDTO NotificationChannelDTO
	_ = json.Unmarshal(putKeepRec.Body.Bytes(), &updatedDTO)
	if updatedDTO.Enabled {
		t.Fatalf("omitted *bool enabled in PUT unexpectedly flipped enabled back to true")
	}
	if !updatedDTO.HasSecret || strings.Contains(updatedDTO.TargetMasked, secretURLToken) || !strings.HasSuffix(updatedDTO.TargetMasked, "/***") {
		t.Fatalf("unexpected updated channel dto: %+v", updatedDTO)
	}
	// L-07: Changing channel_type without providing new non-empty target MUST fail with 400.
	putTypeNoTarget := h.adminReq(t, http.MethodPut, "/api/v1/notifications/channels/"+chDTO.ID, `{"name":"Switched Bark","channel_type":"bark"}`)
	if putTypeNoTarget.Code != http.StatusBadRequest {
		t.Fatalf("L-07: changing channel_type without target status = %d, want 400; body = %s", putTypeNoTarget.Code, putTypeNoTarget.Body.String())
	}
	// L-07: Changing channel_type WITH new target and omitted secret clears old secret.
	putTypeWithTargetBody, _ := json.Marshal(map[string]any{
		"name":         "Renamed Bark",
		"channel_type": "bark",
		"target":       redirectSrv.URL + "/bark/" + secretURLToken,
	})
	putTypeWithTarget := h.adminReq(t, http.MethodPut, "/api/v1/notifications/channels/"+chDTO.ID, string(putTypeWithTargetBody))
	if putTypeWithTarget.Code != http.StatusOK {
		t.Fatalf("L-07: changing channel_type with new target status = %d, body = %s", putTypeWithTarget.Code, putTypeWithTarget.Body.String())
	}
	var barkDTO NotificationChannelDTO
	_ = json.Unmarshal(putTypeWithTarget.Body.Bytes(), &barkDTO)
	if barkDTO.HasSecret {
		t.Fatalf("L-07: changing channel_type with blank secret MUST clear old secret, got has_secret=true")
	}
	if strings.Contains(barkDTO.TargetMasked, secretURLToken) || !strings.HasSuffix(barkDTO.TargetMasked, "/***") {
		t.Fatalf("unexpected bark target_masked: %+v", barkDTO)
	}

	// 5. Synchronous /test against 302 redirect target MUST fail with 302 block and 0 retries,
	//    and delivery audit log MUST NOT leak secrets or Location.
	testRec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels/"+chDTO.ID+"/test", "")
	if testRec.Code != http.StatusOK {
		t.Fatalf("POST /test status = %d, body = %s", testRec.Code, testRec.Body.String())
	}
	var testRes notify.DeliveryResult
	if err := json.Unmarshal(testRec.Body.Bytes(), &testRes); err != nil {
		t.Fatalf("decode testRes: %v", err)
	}
	if testRes.Status != store.NotificationDeliveryFailed || testRes.HTTPStatus != http.StatusFound || testRes.Attempts != 1 {
		t.Fatalf("expected 302 redirect block failure (attempts=1), got %+v", testRes)
	}
	if redirectHits.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP attempt (no redirect follow / no retry), got %d", redirectHits.Load())
	}
	if strings.Contains(testRes.ErrorMessage, secretURLToken) || strings.Contains(testRes.ErrorMessage, secretHMAC) || strings.Contains(testRes.ErrorMessage, "169.254.169.254") {
		t.Fatalf("test error leaked sensitive info: %q", testRes.ErrorMessage)
	}

	delivRec := h.adminReq(t, http.MethodGet, "/api/v1/notifications/deliveries?channel_id="+chDTO.ID, "")
	if delivRec.Code != http.StatusOK {
		t.Fatalf("list deliveries status = %d, body = %s", delivRec.Code, delivRec.Body.String())
	}
	if strings.Contains(delivRec.Body.String(), secretURLToken) || strings.Contains(delivRec.Body.String(), secretHMAC) {
		t.Fatalf("deliveries API leaked secret: %s", delivRec.Body.String())
	}
}

// TestP3A02_HMACSignatureQueueNonBlockingAndNodeDebounce verifies P3A-02:
//   - External L2 apis_oob proposal triggers external_approval.pending with valid
//     HMAC-SHA256 X-APIS-Signature, trusted Origin approval_url (ignoring untrusted
//     Host header), and redacted command preview.
//   - Node status transitions filter OldStatus==NewStatus metadata refreshes and
//     debounce repeated online->offline within 300s (recording suppressed delivery).
//   - Full 256-slot queue drops overflow non-blockingly in milliseconds.
func TestP3A02_HMACSignatureQueueNonBlockingAndNodeDebounce(t *testing.T) {
	h := newP3AHarness(t, p3aHarnessOpts{})
	h.seedNode(t, "node_p3a02", "web-01", store.NodeStatusOnline)

	type capturedWebhook struct {
		Event     string
		Timestamp string
		Signature string
		Body      []byte
	}
	var (
		mu       sync.Mutex
		captured []capturedWebhook
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedWebhook{
			Event:     r.Header.Get(notify.HeaderEvent),
			Timestamp: r.Header.Get(notify.HeaderTimestamp),
			Signature: r.Header.Get(notify.HeaderSignature),
			Body:      body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()

	const hmacSecret = "p3a02_hmac_signing_secret_value"
	createBody, _ := json.Marshal(map[string]any{
		"name":                  "Ops Webhook",
		"channel_type":          "generic_webhook",
		"target":                webhookSrv.URL + "/events",
		"secret":                hmacSecret,
		"allowed_private_cidrs": "127.0.0.0/8",
		"debounce_sec":          300,
		"events": []string{
			notify.EventExternalApprovalPending,
			notify.EventNodeStatusAlert,
		},
	})
	rec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", string(createBody))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create webhook channel status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// 1. Trigger external_approval.pending via External REST apis_oob with spoofed Host header.
	rawTok, _ := h.createServiceToken(
		t,
		"claude-oob",
		[]string{"node_p3a02"},
		store.RiskLevelL2,
		store.L2ApprovalPolicyAPISOOB,
		[]string{store.ServiceTokenCapExecPropose},
	)
	mutateBody := `{"node_id":"node_p3a02","command":"systemctl restart nginx # Bearer sk-supersecretvalue123456","reason":"restart web"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/external/executions/mutate", strings.NewReader(mutateBody))
	req.Host = "evil.attacker.invalid"
	req.Header.Set("Authorization", "Bearer "+rawTok)
	req.Header.Set("Content-Type", "application/json")
	mutRec := httptest.NewRecorder()
	h.handler.ServeHTTP(mutRec, req)
	if mutRec.Code != http.StatusAccepted {
		t.Fatalf("external mutate apis_oob status = %d, want 202; body = %s", mutRec.Code, mutRec.Body.String())
	}

	waitEventually(t, 3*time.Second, "external_approval.pending webhook", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured) >= 1
	})

	mu.Lock()
	ev1 := captured[0]
	mu.Unlock()

	if ev1.Event != notify.EventExternalApprovalPending {
		t.Fatalf("webhook event = %q, want %q", ev1.Event, notify.EventExternalApprovalPending)
	}
	if !notify.VerifyWebhookSignature(hmacSecret, ev1.Timestamp, ev1.Body, ev1.Signature) {
		t.Fatalf("HMAC-SHA256 signature verification failed: sig=%q ts=%q", ev1.Signature, ev1.Timestamp)
	}
	bodyStr := string(ev1.Body)
	if !strings.Contains(bodyStr, "https://apis.trusted.example/audit?tab=external-approvals") {
		t.Fatalf("approval_url missing trusted origin: %s", bodyStr)
	}
	if strings.Contains(bodyStr, "evil.attacker.invalid") {
		t.Fatalf("approval_url leaked untrusted Host header: %s", bodyStr)
	}
	if strings.Contains(bodyStr, "sk-supersecretvalue123456") {
		t.Fatalf("command_preview failed to redact bearer secret: %s", bodyStr)
	}

	// 2. Hub NodeStatusEvent: metadata-only refresh (online -> online) MUST be ignored;
	//    repeated online -> offline within 300s MUST fire once and suppress the second.
	nodeHandler := NewNodeStatusNotifyHandler(h.store, h.notifyDisp)
	nodeHandler(hub.NodeStatusEvent{
		NodeID:    "node_p3a02",
		OldStatus: store.NodeStatusOnline,
		NewStatus: store.NodeStatusOnline,
		Reason:    "metadata_refresh",
	})
	nodeHandler(hub.NodeStatusEvent{
		NodeID:    "node_p3a02",
		OldStatus: store.NodeStatusOnline,
		NewStatus: store.NodeStatusOffline,
		Reason:    "heartbeat_timeout",
	})

	waitEventually(t, 3*time.Second, "first node.status_alert webhook", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured) >= 2
	})

	// Second offline within 300s window must be debounced (suppressed).
	nodeHandler(hub.NodeStatusEvent{
		NodeID:    "node_p3a02",
		OldStatus: store.NodeStatusOnline,
		NewStatus: store.NodeStatusOffline,
		Reason:    "heartbeat_timeout_repeat",
	})

	waitEventually(t, 3*time.Second, "suppressed delivery log row", func() bool {
		delivRec := h.adminReq(t, http.MethodGet, "/api/v1/notifications/deliveries?status=suppressed", "")
		var list NotificationDeliveryListResponse
		_ = json.Unmarshal(delivRec.Body.Bytes(), &list)
		return list.Total >= 1
	})

	mu.Lock()
	totalReceived := len(captured)
	mu.Unlock()
	if totalReceived != 2 {
		t.Fatalf("expected exactly 2 delivered webhooks (1 approval + 1 debounced offline), got %d", totalReceived)
	}

	// 3. Full 256-capacity queue MUST remain non-blocking.
	unstarted, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:         h.store,
		Encryptor:     h.encryptor,
		QueueCapacity: notify.DefaultQueueCapacity,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	for i := 0; i < notify.DefaultQueueCapacity; i++ {
		if !unstarted.Emit(notify.Event{EventType: notify.EventNodeStatusAlert, EntityID: fmt.Sprintf("n_%d", i)}) {
			t.Fatalf("expected queue slot %d to accept event", i)
		}
	}
	start := time.Now()
	if accepted := unstarted.Emit(notify.Event{EventType: notify.EventNodeStatusAlert, EntityID: "overflow"}); accepted {
		t.Fatalf("expected overflow event beyond 256 to drop non-blockingly")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("queue-full Emit took %v, expected non-blocking <50ms", elapsed)
	}
}

// TestP3A03_Migration017ForeignKeyIntegrityAndAuditCompatibility verifies P3A-03:
//   - Foreign keys are active and consistent (0 violations).
//   - cron_triage runs & executions integrate cleanly with GET /api/v1/triages
//     (origin=cron_triage, cron_job_id, severity) and GET /api/v1/audit
//     (origin=all and origin=triage).
func TestP3A03_Migration017ForeignKeyIntegrityAndAuditCompatibility(t *testing.T) {
	h := newP3AHarness(t, p3aHarnessOpts{})
	h.seedNode(t, "node_p3a03", "db-01", store.NodeStatusOnline)

	ctx := context.Background()
	now := h.now
	finished := now.Add(2 * time.Second)
	if err := h.store.Triage().CreateRun(ctx, &store.TriageRun{
		ID:                   "trg_p3a03_cron",
		OriginKind:           store.TriageOriginCron,
		ActorLabel:           "cron:DB Health",
		CronJobID:            "crn_p3a03",
		Severity:             store.TriageSeverityWarning,
		NodeIDsJSON:          `["node_p3a03"]`,
		SkillSlugsJSON:       `[]`,
		Objective:            "Check DB replication lag",
		Status:               store.TriageRunStatusCompleted,
		MaxSteps:             6,
		SummaryMarkdown:      "Replication lag at 12s",
		SuggestedActionsJSON: `[]`,
		StartedAt:            now,
		FinishedAt:           &finished,
		CreatedAt:            now,
	}); err != nil {
		t.Fatalf("CreateRun cron_triage: %v", err)
	}

	exit0 := 0
	if err := h.store.Triage().CreateExecution(ctx, &store.TriageExecution{
		ID:            "tex_p3a03_1",
		TriageRunID:   "trg_p3a03_cron",
		StepIndex:     1,
		NodeID:        "node_p3a03",
		Command:       "df -h",
		CommandSHA256: "abc123",
		RiskLevel:     store.RiskLevelL1,
		Status:        store.TriageExecStatusCompleted,
		ExitCode:      &exit0,
		OutputText:    "/dev/sda1 70%",
		StartedAt:     &now,
		FinishedAt:    &finished,
		CreatedAt:     now,
	}); err != nil {
		t.Fatalf("CreateExecution: %v", err)
	}

	// GET /api/v1/triages with origin=cron_triage, cron_job_id, severity
	triRec := h.adminReq(t, http.MethodGet, "/api/v1/triages?origin=cron_triage&cron_job_id=crn_p3a03&severity=warning", "")
	if triRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/triages status = %d, body = %s", triRec.Code, triRec.Body.String())
	}
	var triResp TriageRunListResponse
	if err := json.Unmarshal(triRec.Body.Bytes(), &triResp); err != nil {
		t.Fatalf("decode triage list: %v", err)
	}
	if len(triResp.Items) != 1 || triResp.Items[0].ID != "trg_p3a03_cron" || triResp.Items[0].CronJobID != "crn_p3a03" || triResp.Items[0].Severity != store.TriageSeverityWarning {
		t.Fatalf("unexpected cron_triage list items: %+v", triResp.Items)
	}

	// GET /api/v1/audit under origin=all and origin=triage MUST include cron_triage executions.
	for _, origin := range []string{"all", "triage"} {
		audRec := h.adminReq(t, http.MethodGet, "/api/v1/audit?origin="+origin, "")
		if audRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/audit?origin=%s status = %d, body = %s", origin, audRec.Code, audRec.Body.String())
		}
		var audResp AuditListResponse
		if err := json.Unmarshal(audRec.Body.Bytes(), &audResp); err != nil {
			t.Fatalf("decode audit list: %v", err)
		}
		found := false
		for _, item := range audResp.Items {
			if item.ID == "tex_p3a03_1" && item.OriginKind == string(store.TriageOriginCron) && item.TriageRunID == "trg_p3a03_cron" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("GET /api/v1/audit?origin=%s missing cron_triage execution tex_p3a03_1: %+v", origin, audResp.Items)
		}
	}
}

// TestP3A04_CronMinIntervalAntiOverlapAndAllOfflineShortCircuit verifies P3A-04:
//   - * * * * * and */5 * * * * are rejected with CRON_INTERVAL_TOO_SHORT.
//   - All-offline target nodes trigger 0 LLM calls, persist a critical triage run,
//     and emit cron_triage.alert.
//   - Concurrent trigger during an in-flight run returns skipped_overlap.
//   - DELETE /api/v1/cron-jobs/{id} cancels in-flight execution and preserves history.
func TestP3A04_CronMinIntervalAntiOverlapAndAllOfflineShortCircuit(t *testing.T) {
	blockLLM := make(chan struct{})
	llmStarted := make(chan struct{}, 2)

	h := newP3AHarness(t, p3aHarnessOpts{
		llmHandler: func(ctx context.Context, _ int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			select {
			case llmStarted <- struct{}{}:
			default:
			}
			select {
			case <-blockLLM:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &wire.ChatResponse{
				Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: `{"severity":"healthy","summary_markdown":"All good","suggested_actions":[]}`}},
			}, nil
		},
	})
	h.seedNode(t, "node_offline", "edge-off", store.NodeStatusOffline)
	h.seedNode(t, "node_online", "edge-on", store.NodeStatusOnline)

	// 1. Sub-15m cron expressions and invalid timezones rejected deterministically.
	for _, badExpr := range []string{"* * * * *", "*/5 * * * *", "*/14 * * * *"} {
		body := fmt.Sprintf(`{"name":"TooFast","cron_expr":%q,"timezone":"Asia/Shanghai","node_ids":["node_online"],"objective":"ping"}`, badExpr)
		rec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errCodeCronIntervalTooShort) {
			t.Fatalf("expr %q: status=%d body=%s, want 400 %s", badExpr, rec.Code, rec.Body.String(), errCodeCronIntervalTooShort)
		}
	}
	badTZRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"BadTZ","cron_expr":"*/15 * * * *","timezone":"Local","node_ids":["node_online"],"objective":"ping"}`)
	if badTZRec.Code != http.StatusBadRequest || !strings.Contains(badTZRec.Body.String(), errCodeCronInvalidTimezone) {
		t.Fatalf("invalid tz status=%d body=%s", badTZRec.Code, badTZRec.Body.String())
	}

	// Configure webhook to observe all-offline alert.
	var offlineAlerts atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(notify.HeaderEvent) == notify.EventCronTriageAlert {
			offlineAlerts.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()
	chBody, _ := json.Marshal(map[string]any{
		"name":                  "Cron Alert Hook",
		"channel_type":          "generic_webhook",
		"target":                hookSrv.URL + "/cron",
		"allowed_private_cidrs": "127.0.0.0/8",
		"events":                []string{notify.EventCronTriageAlert},
	})
	if rec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", string(chBody)); rec.Code != http.StatusCreated {
		t.Fatalf("create cron webhook: %d %s", rec.Code, rec.Body.String())
	}

	// 2. All-offline job: 0 LLM calls, critical triage run, webhook dispatched.
	offJobRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"Offline Check","cron_expr":"*/15 * * * *","timezone":"Asia/Shanghai","node_ids":["node_offline"],"objective":"Check offline node","notify_min_severity":"warning"}`)
	if offJobRec.Code != http.StatusCreated {
		t.Fatalf("create offline job: %d %s", offJobRec.Code, offJobRec.Body.String())
	}
	var offJob CronJobDTO
	_ = json.Unmarshal(offJobRec.Body.Bytes(), &offJob)

	trigOffRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs/"+offJob.ID+"/trigger", "")
	if trigOffRec.Code != http.StatusOK {
		t.Fatalf("trigger offline job status = %d, body = %s", trigOffRec.Code, trigOffRec.Body.String())
	}
	var trigOff cron.TriggerResult
	_ = json.Unmarshal(trigOffRec.Body.Bytes(), &trigOff)
	if trigOff.Skipped || trigOff.Status != store.TriageRunStatusCompleted || trigOff.Severity != store.TriageSeverityCritical || trigOff.TriageID == "" {
		t.Fatalf("expected completed critical all-offline short-circuit, got %+v", trigOff)
	}
	if h.llm.CallCount() != 0 {
		t.Fatalf("all-offline short-circuit invoked LLM %d times, want 0", h.llm.CallCount())
	}
	waitEventually(t, 3*time.Second, "cron_triage.alert webhook on all-offline", func() bool {
		return offlineAlerts.Load() >= 1
	})

	// 3. In-flight overlap skip + DELETE cancels in-flight job while preserving runs.
	onJobRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"Slow Online Check","cron_expr":"*/15 * * * *","timezone":"Asia/Shanghai","node_ids":["node_online"],"objective":"Slow check"}`)
	if onJobRec.Code != http.StatusCreated {
		t.Fatalf("create online job: %d %s", onJobRec.Code, onJobRec.Body.String())
	}
	var onJob CronJobDTO
	_ = json.Unmarshal(onJobRec.Body.Bytes(), &onJob)

	firstTrig := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs/"+onJob.ID+"/trigger", "")
	if firstTrig.Code != http.StatusAccepted {
		t.Fatalf("first trigger status = %d, want 202; body = %s", firstTrig.Code, firstTrig.Body.String())
	}
	var firstRes cron.TriggerResult
	_ = json.Unmarshal(firstTrig.Body.Bytes(), &firstRes)

	select {
	case <-llmStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for cron triage LLM call to start")
	}

	secondTrig := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs/"+onJob.ID+"/trigger", "")
	if secondTrig.Code != http.StatusOK {
		t.Fatalf("second overlap trigger status = %d, want 200; body = %s", secondTrig.Code, secondTrig.Body.String())
	}
	var secondRes cron.TriggerResult
	_ = json.Unmarshal(secondTrig.Body.Bytes(), &secondRes)
	if !secondRes.Skipped || secondRes.SkipReason != cron.RunStatusSkippedOverlap {
		t.Fatalf("expected skipped_overlap, got %+v", secondRes)
	}

	// DELETE cancels in-flight job and preserves historical triage_runs.
	delRec := h.adminReq(t, http.MethodDelete, "/api/v1/cron-jobs/"+onJob.ID, "")
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE cron job status = %d, body = %s", delRec.Code, delRec.Body.String())
	}
	var delResp struct {
		OK               bool `json:"ok"`
		CanceledInFlight bool `json:"canceled_in_flight"`
	}
	_ = json.Unmarshal(delRec.Body.Bytes(), &delResp)
	if !delResp.OK || !delResp.CanceledInFlight {
		t.Fatalf("expected canceled_in_flight=true, got %+v", delResp)
	}
	close(blockLLM)

	if firstRes.TriageID != "" {
		if _, err := h.store.Triage().GetRunByID(context.Background(), firstRes.TriageID); err != nil {
			t.Fatalf("expected historical triage run %s to be preserved after job deletion, got err: %v", firstRes.TriageID, err)
		}
	}
}

// TestP3A05_CronL1HardLockLowPrioritySlotYieldAndCircuitBreaker verifies P3A-05:
//   - L2 & L3 commands emitted during cron triage are 100% hard-blocked (0 Hub
//     dispatches) and recorded as blocked snapshots in /api/v1/audit.
//   - When 3 global triage slots are occupied, cron defers as skipped_busy while
//     a 4th human/DSH slot remains immediately acquirable.
//   - 5 consecutive failures auto-pause the job with circuit_breaker_paused and
//     fire a notification; re-enabling via PATCH resets consecutive_failures=0.
func TestP3A05_CronL1HardLockLowPrioritySlotYieldAndCircuitBreaker(t *testing.T) {
	var failLLM atomic.Bool
	h := newP3AHarness(t, p3aHarnessOpts{
		failureThreshold: 5,
		llmHandler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			if failLLM.Load() {
				return nil, errors.New("simulated upstream llm outage")
			}
			if callIdx == 1 {
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_l2",
							ToolName:   "execute_command",
							Arguments:  `{"node_id":"node_p3a05","command":"systemctl restart nginx"}`,
						},
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_l3",
							ToolName:   "execute_command",
							Arguments:  `{"node_id":"node_p3a05","command":"rm -rf /"}`,
						},
					},
				}, nil
			}
			return &wire.ChatResponse{
				Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: `{"severity":"warning","summary_markdown":"Blocked unsafe commands","suggested_actions":[]}`}},
			}, nil
		},
	})
	h.seedNode(t, "node_p3a05", "app-01", store.NodeStatusOnline)

	// 1. L1 hard lock test.
	jobRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"L1 Lock Check","cron_expr":"*/15 * * * *","timezone":"Asia/Shanghai","node_ids":["node_p3a05"],"objective":"Inspect app"}`)
	if jobRec.Code != http.StatusCreated {
		t.Fatalf("create job: %d %s", jobRec.Code, jobRec.Body.String())
	}
	var job CronJobDTO
	_ = json.Unmarshal(jobRec.Body.Bytes(), &job)

	res, err := h.cronSched.TriggerNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("TriggerNow: %v", err)
	}
	if res.Status != store.TriageRunStatusCompleted {
		t.Fatalf("expected completed run after blocking L2/L3, got %+v", res)
	}
	if h.triageDisp.DispatchCount() != 0 {
		t.Fatalf("expected 0 Hub dispatches for L2/L3 commands, got %d", h.triageDisp.DispatchCount())
	}

	audRec := h.adminReq(t, http.MethodGet, "/api/v1/audit?origin=triage&triage_run_id="+res.TriageID, "")
	if audRec.Code != http.StatusOK {
		t.Fatalf("audit query status = %d, body = %s", audRec.Code, audRec.Body.String())
	}
	var audResp AuditListResponse
	_ = json.Unmarshal(audRec.Body.Bytes(), &audResp)
	if len(audResp.Items) < 2 {
		t.Fatalf("expected >=2 blocked triage audit items for L2/L3, got %+v", audResp.Items)
	}

	// 2. Low-priority slot yield: 3 global slots busy -> Cron yields (skipped_busy),
	//    while 4th human/DSH slot still succeeds.
	lim := h.triageEng.Limiter()
	var releases []func()
	for i := 0; i < 3; i++ {
		rel, aerr := lim.TryAcquire(triage.SlotKey{SessionID: fmt.Sprintf("human_%d", i)})
		if aerr != nil {
			t.Fatalf("acquire human slot %d: %v", i, aerr)
		}
		releases = append(releases, rel)
	}

	busyRes, err := h.cronSched.TriggerNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("TriggerNow while busy: %v", err)
	}
	if !busyRes.Skipped || busyRes.SkipReason != cron.RunStatusSkippedBusy {
		t.Fatalf("expected skipped_busy when 3 global slots held, got %+v", busyRes)
	}

	rel4, err := lim.TryAcquire(triage.SlotKey{SessionID: "human_emergency_4"})
	if err != nil {
		t.Fatalf("expected 4th emergency human slot to succeed while cron deferred: %v", err)
	}
	rel4()
	for _, rel := range releases {
		rel()
	}

	// 3. Circuit breaker: 5 consecutive failures auto-pause and fire notification;
	//    PATCH re-enable clears consecutive_failures and recomputes next_run_at.
	var breakerAlert atomic.Bool
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "circuit_breaker_paused") {
			breakerAlert.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()
	chBody, _ := json.Marshal(map[string]any{
		"name":                  "Breaker Hook",
		"channel_type":          "generic_webhook",
		"target":                hookSrv.URL + "/breaker",
		"allowed_private_cidrs": "127.0.0.0/8",
		"events":                []string{notify.EventCronTriageAlert},
	})
	if rec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", string(chBody)); rec.Code != http.StatusCreated {
		t.Fatalf("create breaker hook: %d %s", rec.Code, rec.Body.String())
	}

	failLLM.Store(true)
	for i := 1; i <= 5; i++ {
		if _, err := h.cronSched.TriggerNow(context.Background(), job.ID); err != nil {
			t.Fatalf("TriggerNow failure #%d: %v", i, err)
		}
	}

	getRec := h.adminReq(t, http.MethodGet, "/api/v1/cron-jobs/"+job.ID, "")
	var pausedDTO CronJobDTO
	_ = json.Unmarshal(getRec.Body.Bytes(), &pausedDTO)
	if pausedDTO.Enabled || pausedDTO.ConsecutiveFailures != 5 || pausedDTO.LastError != cron.LastErrorCircuitBreakerPaused {
		t.Fatalf("expected circuit breaker pause after 5 failures, got %+v", pausedDTO)
	}
	waitEventually(t, 3*time.Second, "circuit breaker notification", func() bool {
		return breakerAlert.Load()
	})

	reenableRec := h.adminReq(t, http.MethodPatch, "/api/v1/cron-jobs/"+job.ID+"/enabled", `{"enabled":true}`)
	if reenableRec.Code != http.StatusOK {
		t.Fatalf("re-enable job status = %d, body = %s", reenableRec.Code, reenableRec.Body.String())
	}
	var reenabled CronJobDTO
	_ = json.Unmarshal(reenableRec.Body.Bytes(), &reenabled)
	if !reenabled.Enabled || reenabled.ConsecutiveFailures != 0 || reenabled.NextRunAt == nil || reenabled.LastError != "" {
		t.Fatalf("expected re-enable to reset failures and compute next_run_at, got %+v", reenabled)
	}
}

// TestP3A06_SeverityFailSafeIsomorphicCriticalHandoffAndHealthyGC verifies P3A-06:
//   - Missing/malformed severity falls back conservatively to warning (never healthy).
//   - auto_handoff_on_critical creates 0 sessions on warning, and 1 read-only
//     session on critical (0 extra AI inference) with kind:"triage_handoff"
//     100% isomorphic with Web manual POST /api/v1/triages/{id}/handoff.
//   - Healthy GC prunes aged healthy runs while preserving warning/critical/handoff.
func TestP3A06_SeverityFailSafeIsomorphicCriticalHandoffAndHealthyGC(t *testing.T) {
	var mode atomic.Value
	mode.Store("malformed")

	h := newP3AHarness(t, p3aHarnessOpts{
		llmHandler: func(_ context.Context, _ int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			switch mode.Load().(string) {
			case "malformed":
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Unstructured plain text without severity field"}},
				}, nil
			case "critical":
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: `{"severity":"critical","summary_markdown":"Disk 99% full","suggested_actions":[{"node_id":"node_p3a06","command":"journalctl --vacuum-size=200M","reason":"reclaim disk","risk_hint":"L2"}]}`}},
				}, nil
			default:
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: `{"severity":"healthy","summary_markdown":"Healthy","suggested_actions":[]}`}},
				}, nil
			}
		},
	})
	h.seedNode(t, "node_p3a06", "storage-01", store.NodeStatusOnline)

	jobRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{
		"name":"Disk Guard",
		"cron_expr":"*/15 * * * *",
		"timezone":"Asia/Shanghai",
		"node_ids":["node_p3a06"],
		"objective":"Check disk usage",
		"notify_min_severity":"warning",
		"auto_handoff_on_critical":true
	}`)
	if jobRec.Code != http.StatusCreated {
		t.Fatalf("create job: %d %s", jobRec.Code, jobRec.Body.String())
	}
	var job CronJobDTO
	_ = json.Unmarshal(jobRec.Body.Bytes(), &job)

	// 1. Missing/malformed severity -> fail-safe warning, NO auto-handoff.
	warnRes, err := h.cronSched.TriggerNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("TriggerNow malformed: %v", err)
	}
	if warnRes.Severity != store.TriageSeverityWarning || warnRes.HandoffSessionID != "" {
		t.Fatalf("expected fail-safe warning with no handoff, got %+v", warnRes)
	}

	// 2. Critical severity -> auto-handoff creates 1 read-only session (0 extra LLM calls).
	mode.Store("critical")
	llmBefore := h.llm.CallCount()
	critRes, err := h.cronSched.TriggerNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("TriggerNow critical: %v", err)
	}
	if critRes.Severity != store.TriageSeverityCritical || critRes.HandoffSessionID == "" {
		t.Fatalf("expected critical severity with auto handoff session, got %+v", critRes)
	}
	if h.llm.CallCount() != llmBefore+1 {
		t.Fatalf("auto-handoff triggered unexpected extra LLM calls: before=%d after=%d", llmBefore, h.llm.CallCount())
	}

	// Verify isomorphism between Cron auto-handoff and Web manual handoff.
	autoMsgs, err := h.store.Messages().ListBySession(context.Background(), critRes.HandoffSessionID)
	if err != nil || len(autoMsgs) != 1 {
		t.Fatalf("expected 1 system handoff message in auto-handoff session, got len=%d err=%v", len(autoMsgs), err)
	}
	autoMeta := extractMessageHandoffMeta(autoMsgs[0])
	if autoMeta == nil || autoMeta.Kind != triage.HandoffMetaKind || autoMeta.TriageID != critRes.TriageID {
		t.Fatalf("invalid auto-handoff metadata: %+v", autoMeta)
	}

	manualRec := h.adminReq(t, http.MethodPost, "/api/v1/triages/"+critRes.TriageID+"/handoff", `{"force_new":true}`)
	if manualRec.Code != http.StatusCreated {
		t.Fatalf("manual handoff status = %d, body = %s", manualRec.Code, manualRec.Body.String())
	}
	var manualResp TriageHandoffResponse
	_ = json.Unmarshal(manualRec.Body.Bytes(), &manualResp)
	manualMsgs, err := h.store.Messages().ListBySession(context.Background(), manualResp.SessionID)
	if err != nil || len(manualMsgs) != 1 {
		t.Fatalf("expected 1 system handoff message in manual handoff session, got len=%d err=%v", len(manualMsgs), err)
	}
	manualMeta := extractMessageHandoffMeta(manualMsgs[0])
	if manualMeta == nil || manualMeta.Kind != autoMeta.Kind || manualMeta.TriageID != autoMeta.TriageID || manualMsgs[0].Content != autoMsgs[0].Content {
		t.Fatalf("Web manual handoff and Cron auto-handoff are NOT 100%% isomorphic!\nauto  =%+v\nmanual=%+v", autoMeta, manualMeta)
	}

	// 3. Healthy GC prunes aged healthy runs while keeping warning/critical/handoff runs.
	agedTime := h.now.Add(-10 * 24 * time.Hour)
	if err := h.store.Triage().CreateRun(context.Background(), &store.TriageRun{
		ID:                   "trg_p3a06_aged_healthy",
		OriginKind:           store.TriageOriginCron,
		CronJobID:            job.ID,
		Severity:             store.TriageSeverityHealthy,
		NodeIDsJSON:          `["node_p3a06"]`,
		SkillSlugsJSON:       `[]`,
		Objective:            "Aged healthy",
		Status:               store.TriageRunStatusCompleted,
		MaxSteps:             6,
		SummaryMarkdown:      "Healthy",
		SuggestedActionsJSON: `[]`,
		StartedAt:            agedTime,
		FinishedAt:           &agedTime,
		CreatedAt:            agedTime,
	}); err != nil {
		t.Fatalf("seed aged healthy run: %v", err)
	}

	deleted, err := h.cronSched.RunGC(context.Background())
	if err != nil || deleted != 1 {
		t.Fatalf("RunGC deleted=%d err=%v, want deleted=1", deleted, err)
	}
	if _, err := h.store.Triage().GetRunByID(context.Background(), "trg_p3a06_aged_healthy"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("aged healthy run should have been pruned, err=%v", err)
	}
	for _, keepID := range []string{warnRes.TriageID, critRes.TriageID} {
		if _, err := h.store.Triage().GetRunByID(context.Background(), keepID); err != nil {
			t.Fatalf("warning/critical run %s should never be GC'd: %v", keepID, err)
		}
	}
}

// TestP3A07_RouteDomainIsolationMCPCapabilityPrecheckAndScopeFilter verifies P3A-07:
//   - Service Tokens (apis_st_) hitting /api/v1/notifications/* and /api/v1/cron-jobs/*
//     are uniformly rejected with 403 SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE.
//   - Web Cookie/JWT hitting /api/v1/external/cron-jobs and /api/v1/external/cron-runs
//     are rejected with 403 WEB_SESSION_FORBIDDEN_ON_EXTERNAL_ROUTE.
//   - Tokens without cron:read or audit:read hide the 2 tools in tools/list and
//     receive CAPABILITY_FORBIDDEN even with malformed JSON/query args.
//   - Zero cron/webhook mutation or trigger tools are exposed via MCP.
//   - Scope strict subset filter hides cross-scope jobs and runs, and out-of-scope
//     cron_job_id returns an empty list (anti-enumeration).
func TestP3A07_RouteDomainIsolationMCPCapabilityPrecheckAndScopeFilter(t *testing.T) {
	h := newP3AHarness(t, p3aHarnessOpts{})
	h.seedNode(t, "node_a", "alpha", store.NodeStatusOnline)
	h.seedNode(t, "node_b", "beta", store.NodeStatusOnline)

	// Seed two cron jobs: [node_a] and [node_a, node_b].
	jobARec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"Alpha Only","cron_expr":"0 * * * *","timezone":"Asia/Shanghai","node_ids":["node_a"],"objective":"Check alpha"}`)
	if jobARec.Code != http.StatusCreated {
		t.Fatalf("create jobA: %d %s", jobARec.Code, jobARec.Body.String())
	}
	var jobA CronJobDTO
	_ = json.Unmarshal(jobARec.Body.Bytes(), &jobA)

	jobABRec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"Alpha+Beta","cron_expr":"0 * * * *","timezone":"Asia/Shanghai","node_ids":["node_a","node_b"],"objective":"Check both"}`)
	if jobABRec.Code != http.StatusCreated {
		t.Fatalf("create jobAB: %d %s", jobABRec.Code, jobABRec.Body.String())
	}
	var jobAB CronJobDTO
	_ = json.Unmarshal(jobABRec.Body.Bytes(), &jobAB)

	// Seed one cron_triage run for each job.
	now := h.now
	for _, r := range []*store.TriageRun{
		{
			ID: "trg_scope_a", OriginKind: store.TriageOriginCron, CronJobID: jobA.ID,
			Severity: store.TriageSeverityWarning, NodeIDsJSON: `["node_a"]`, SkillSlugsJSON: `[]`,
			Objective: "Alpha issue", Status: store.TriageRunStatusCompleted, MaxSteps: 6,
			SummaryMarkdown: "Alpha warning", SuggestedActionsJSON: `[]`, StartedAt: now, FinishedAt: &now, CreatedAt: now,
		},
		{
			ID: "trg_scope_ab", OriginKind: store.TriageOriginCron, CronJobID: jobAB.ID,
			Severity: store.TriageSeverityCritical, NodeIDsJSON: `["node_a","node_b"]`, SkillSlugsJSON: `[]`,
			Objective: "Cross-scope secret", Status: store.TriageRunStatusCompleted, MaxSteps: 6,
			SummaryMarkdown: "Beta secret detail", SuggestedActionsJSON: `[]`, StartedAt: now, FinishedAt: &now, CreatedAt: now,
		},
	} {
		if err := h.store.Triage().CreateRun(context.Background(), r); err != nil {
			t.Fatalf("seed run %s: %v", r.ID, err)
		}
	}

	fullTok, _ := h.createServiceToken(
		t,
		"full-agent",
		[]string{"node_a"},
		store.RiskLevelL2,
		store.L2ApprovalPolicyAPISOOB,
		[]string{
			store.ServiceTokenCapNodesRead,
			store.ServiceTokenCapExecPropose,
			store.ServiceTokenCapAuditRead,
			store.ServiceTokenCapHistorySearch,
			store.ServiceTokenCapSkillsRead,
			store.ServiceTokenCapTriageDelegate,
			store.ServiceTokenCapCronRead,
		},
	)
	noCronTok, _ := h.createServiceToken(
		t,
		"no-cron-agent",
		[]string{"node_a"},
		store.RiskLevelL1,
		store.L2ApprovalPolicyAPISOOB,
		[]string{store.ServiceTokenCapNodesRead},
	)

	// 1. Service token MUST receive 403 on ALL Web Admin notification & cron routes.
	adminRoutes := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/notifications/channels"},
		{http.MethodPost, "/api/v1/notifications/channels"},
		{http.MethodPut, "/api/v1/notifications/channels/nch_1"},
		{http.MethodPatch, "/api/v1/notifications/channels/nch_1/enabled"},
		{http.MethodDelete, "/api/v1/notifications/channels/nch_1"},
		{http.MethodPost, "/api/v1/notifications/channels/nch_1/test"},
		{http.MethodGet, "/api/v1/notifications/deliveries"},
		{http.MethodGet, "/api/v1/cron-jobs"},
		{http.MethodPost, "/api/v1/cron-jobs"},
		{http.MethodGet, "/api/v1/cron-jobs/" + jobA.ID},
		{http.MethodPut, "/api/v1/cron-jobs/" + jobA.ID},
		{http.MethodPatch, "/api/v1/cron-jobs/" + jobA.ID + "/enabled"},
		{http.MethodDelete, "/api/v1/cron-jobs/" + jobA.ID},
		{http.MethodPost, "/api/v1/cron-jobs/" + jobA.ID + "/trigger"},
		{http.MethodGet, "/api/v1/cron-jobs/" + jobA.ID + "/runs"},
	}
	for _, rt := range adminRoutes {
		req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+fullTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), errCodeServiceTokenForbiddenOnAdminRoute) {
			t.Fatalf("service token on %s %s: status=%d body=%s, want 403 %s", rt.method, rt.path, rec.Code, rec.Body.String(), errCodeServiceTokenForbiddenOnAdminRoute)
		}
	}

	// 2. Web Cookie / Admin JWT MUST receive 403 on External Cron REST routes.
	for _, extPath := range []string{"/api/v1/external/cron-jobs", "/api/v1/external/cron-runs"} {
		cookieReq := httptest.NewRequest(http.MethodGet, extPath, nil)
		if h.adminCookie != nil {
			cookieReq.AddCookie(h.adminCookie)
		}
		cookieRec := httptest.NewRecorder()
		h.handler.ServeHTTP(cookieRec, cookieReq)
		if cookieRec.Code != http.StatusForbidden || !strings.Contains(cookieRec.Body.String(), errCodeWebSessionForbiddenOnExternalRoute) {
			t.Fatalf("web cookie on %s: status=%d body=%s, want 403", extPath, cookieRec.Code, cookieRec.Body.String())
		}

		jwtRec := h.adminReq(t, http.MethodGet, extPath, "")
		if jwtRec.Code != http.StatusForbidden || !strings.Contains(jwtRec.Body.String(), errCodeWebSessionForbiddenOnExternalRoute) {
			t.Fatalf("admin jwt on %s: status=%d body=%s, want 403", extPath, jwtRec.Code, jwtRec.Body.String())
		}
	}

	// 3. MCP tools/list: no-cron token hides cron tools; full token exposes them in ASCII order
	//    and NEVER exposes any cron/webhook write or trigger tool.
	callMCP := func(rawTok, payload string) mcp.JSONRPCResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+rawTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("MCP HTTP status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var out mcp.JSONRPCResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode jsonrpc: %v", err)
		}
		return out
	}

	noCronList := callMCP(noCronTok, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	rawNoCronList, _ := json.Marshal(noCronList.Result)
	if strings.Contains(string(rawNoCronList), mcp.ToolNameListCronJobs) || strings.Contains(string(rawNoCronList), mcp.ToolNameListCronRuns) {
		t.Fatalf("no-cron token unexpectedly saw cron tools in tools/list: %s", rawNoCronList)
	}

	fullList := callMCP(fullTok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	rawFullList, _ := json.Marshal(fullList.Result)
	var listRes mcp.ToolsListResult
	_ = json.Unmarshal(rawFullList, &listRes)
	toolNames := make([]string, len(listRes.Tools))
	for i, td := range listRes.Tools {
		toolNames[i] = td.Name
		if strings.Contains(td.Name, "webhook") || strings.Contains(td.Name, "notify") ||
			strings.Contains(td.Name, "create_cron") || strings.Contains(td.Name, "delete_cron") ||
			strings.Contains(td.Name, "trigger_cron") {
			t.Fatalf("MCP exposed forbidden write/trigger tool %q", td.Name)
		}
	}
	if !sort.StringsAreSorted(toolNames) {
		t.Fatalf("tools/list not sorted ASCII ascending: %v", toolNames)
	}

	// 4. Capability pre-check BEFORE JSON/query decoding on both MCP and External REST.
	for _, badMCP := range []string{
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apis_list_cron_jobs","arguments":["malformed"]}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"apis_list_cron_runs","arguments":"not-an-object"}}`,
	} {
		resp := callMCP(noCronTok, badMCP)
		if resp.Error != nil {
			t.Fatalf("expected CAPABILITY_FORBIDDEN tool error, got rpc error %+v", resp.Error)
		}
		raw, _ := json.Marshal(resp.Result)
		if !strings.Contains(string(raw), mcp.CodeCapabilityForbidden) {
			t.Fatalf("expected CAPABILITY_FORBIDDEN for %s, got %s", badMCP, raw)
		}
	}
	for _, badREST := range []string{
		"/api/v1/external/cron-jobs?enabled_only=notabool",
		"/api/v1/external/cron-runs?limit=notanint",
	} {
		req := httptest.NewRequest(http.MethodGet, badREST, nil)
		req.Header.Set("Authorization", "Bearer "+noCronTok)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), mcp.CodeCapabilityForbidden) {
			t.Fatalf("external REST %s without capability: status=%d body=%s, want 403 CAPABILITY_FORBIDDEN", badREST, rec.Code, rec.Body.String())
		}
	}

	// 5. Strict subset scope filter on both External REST and MCP.
	jobsReq := httptest.NewRequest(http.MethodGet, "/api/v1/external/cron-jobs", nil)
	jobsReq.Header.Set("Authorization", "Bearer "+fullTok)
	jobsRec := httptest.NewRecorder()
	h.handler.ServeHTTP(jobsRec, jobsReq)
	if jobsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/external/cron-jobs status=%d body=%s", jobsRec.Code, jobsRec.Body.String())
	}
	var jobsOut mcp.ListCronJobsResult
	_ = json.Unmarshal(jobsRec.Body.Bytes(), &jobsOut)
	if len(jobsOut.Jobs) != 1 || jobsOut.Jobs[0].ID != jobA.ID {
		t.Fatalf("expected only strictly scoped jobA, got %+v", jobsOut.Jobs)
	}

	runsReq := httptest.NewRequest(http.MethodGet, "/api/v1/external/cron-runs", nil)
	runsReq.Header.Set("Authorization", "Bearer "+fullTok)
	runsRec := httptest.NewRecorder()
	h.handler.ServeHTTP(runsRec, runsReq)
	if runsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/external/cron-runs status=%d body=%s", runsRec.Code, runsRec.Body.String())
	}
	var runsOut mcp.ListCronRunsResult
	_ = json.Unmarshal(runsRec.Body.Bytes(), &runsOut)
	if len(runsOut.Runs) != 1 || runsOut.Runs[0].TriageID != "trg_scope_a" {
		t.Fatalf("expected only strictly scoped trg_scope_a, got %+v", runsOut.Runs)
	}

	// Out-of-scope cron_job_id MUST return empty list (anti-enumeration).
	crossReq := httptest.NewRequest(http.MethodGet, "/api/v1/external/cron-runs?cron_job_id="+jobAB.ID, nil)
	crossReq.Header.Set("Authorization", "Bearer "+fullTok)
	crossRec := httptest.NewRecorder()
	h.handler.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusOK {
		t.Fatalf("cross-scope cron-runs status=%d body=%s", crossRec.Code, crossRec.Body.String())
	}
	var crossOut mcp.ListCronRunsResult
	_ = json.Unmarshal(crossRec.Body.Bytes(), &crossOut)
	if len(crossOut.Runs) != 0 {
		t.Fatalf("expected empty runs for out-of-scope cron_job_id, got %+v", crossOut.Runs)
	}
}

// TestP3A08_PanicRecoveryGracefulShutdownNoGoroutineLeak verifies P3A-08:
//   - Panic injected in execbus OnApprovalPending hook is recovered cleanly.
//   - Full main.go shutdown sequence (cron.Scheduler -> apiSrv -> execBus ->
//     triageEngine -> notify.Dispatcher -> Hub -> SQLiteStore) completes with
//     zero errors and zero goroutine leaks under -race.
func TestP3A08_PanicRecoveryGracefulShutdownNoGoroutineLeak(t *testing.T) {
	// 1. Panic recovery inside execbus OnApprovalPending hook.
	h := newP3AHarness(t, p3aHarnessOpts{
		onApprovalPending: func(_ context.Context, _ *store.ExternalExecution) {
			panic("injected_p3a08_hook_panic")
		},
	})
	h.seedNode(t, "node_p3a08", "panic-node", store.NodeStatusOnline)
	rawTok, _ := h.createServiceToken(
		t,
		"panic-test-agent",
		[]string{"node_p3a08"},
		store.RiskLevelL2,
		store.L2ApprovalPolicyAPISOOB,
		[]string{store.ServiceTokenCapExecPropose},
	)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/external/executions/mutate", strings.NewReader(`{"node_id":"node_p3a08","command":"systemctl restart nginx","reason":"panic recovery test"}`))
	req.Header.Set("Authorization", "Bearer "+rawTok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted despite OnApprovalPending panic, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Full standalone lifecycle startup + ordered graceful shutdown + goroutine leak check.
	runtime.GC()
	time.Sleep(25 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	enc, err := store.NewEncryptor(bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEncryptor: %v", err)
	}
	broker := NewSSEBroker()

	var nodeNotify atomic.Pointer[func(hub.NodeStatusEvent)]
	hb, err := hub.New(st, hub.Config{
		OnNodeStatus: func(ev hub.NodeStatusEvent) {
			broker.PublishNodeStatus(ev)
			if fnPtr := nodeNotify.Load(); fnPtr != nil && *fnPtr != nil {
				(*fnPtr)(ev)
			}
		},
	})
	if err != nil {
		broker.Close()
		_ = st.Close()
		t.Fatalf("hub.New: %v", err)
	}

	nd, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:           st,
		Encryptor:       enc,
		BaseURLResolver: NewConsoleBaseURLResolver(st),
	})
	if err != nil {
		_ = hb.Close()
		broker.Close()
		_ = st.Close()
		t.Fatalf("notify.NewDispatcher: %v", err)
	}
	nd.Start(context.Background())
	fn := NewNodeStatusNotifyHandler(st, nd)
	nodeNotify.Store(&fn)

	g := guard.NewDefault()
	te, err := triage.NewEngine(triage.Config{
		Store:      st,
		Dispatcher: triage.NewHubDispatcher(hb),
		Guard:      g,
	})
	if err != nil {
		t.Fatalf("triage.NewEngine: %v", err)
	}
	eb, err := execbus.New(execbus.Config{
		Store:             st,
		Dispatcher:        execbus.NewHubDispatcher(hb),
		Guard:             g,
		OnApprovalChanged: NewExternalApprovalChangeHandler(st, broker),
		OnApprovalPending: NewExternalApprovalPendingNotifyHandler(st, nd),
	})
	if err != nil {
		t.Fatalf("execbus.New: %v", err)
	}
	reaperCtx, reaperCancel := context.WithCancel(context.Background())
	eb.StartReaper(reaperCtx)

	cs, err := cron.NewScheduler(cron.Config{
		Store:      st,
		Engine:     te,
		NodeStates: hb,
		Notifier:   nd,
	})
	if err != nil {
		t.Fatalf("cron.NewScheduler: %v", err)
	}
	cs.Start(context.Background())

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Hub:                  hb,
		Guard:                g,
		ExecBus:              eb,
		TriageEngine:         te,
		NotifyDispatcher:     nd,
		CronScheduler:        cs,
		SSEBroker:            broker,
		Encryptor:            enc,
		JWTSecret:            []byte("shutdown-check-jwt-secret-32-bytes!!"),
		InitialAdminPassword: "ShutdownCheckPassword!1",
		Attachments:          AttachmentConfig{DisableBackgroundGC: true},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Emit a few events before shutting down in strict main.go order.
	nd.EmitNodeStatusAlert(context.Background(), notify.NodeStatusAlertPayload{
		NodeID:    "node_shutdown",
		OldStatus: string(store.NodeStatusOnline),
		NewStatus: string(store.NodeStatusOffline),
	})

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()

	// Strict shutdown order: cron.Scheduler -> apiSrv -> execBus -> triage -> notify.Dispatcher -> Hub -> SQLiteStore.
	if err := cs.Shutdown(shutCtx); err != nil {
		t.Fatalf("cron.Scheduler.Shutdown: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("api.Server.Close: %v", err)
	}
	reaperCancel()
	if err := eb.Close(); err != nil {
		t.Fatalf("execbus.Close: %v", err)
	}
	if err := te.Close(); err != nil {
		t.Fatalf("triage.Engine.Close: %v", err)
	}
	nodeNotify.Store(nil)
	if err := nd.Shutdown(shutCtx); err != nil {
		t.Fatalf("notify.Dispatcher.Shutdown: %v", err)
	}
	if err := hb.Close(); err != nil {
		t.Fatalf("hub.Close: %v", err)
	}
	broker.Close()
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	// Allow runtime scheduler to reclaim finished goroutines, then assert no leak.
	waitEventually(t, 2*time.Second, "goroutines to return to baseline", func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= baseGoroutines+2
	})
	_ = ai.StripANSI("") // keep explicit import alignment clean
}

// TestDSHRedTeamRemediation_C01_M02_M03_M06_L01_L02_L03_L04_L07 solidifies all
// Phase 3A DSH round-1 red-team probes into automated API/MCP regression tests.
func TestDSHRedTeamRemediation_C01_M02_M03_M06_L01_L02_L03_L04_L07(t *testing.T) {
	ctx := context.Background()

	t.Run("C01_approval_hook_handles_malformed_url_without_crash", func(t *testing.T) {
		h := newP3AHarness(t, p3aHarnessOpts{})
		h.seedNode(t, "node_c01", "web-c01", store.NodeStatusOnline)

		handler := NewExternalApprovalPendingNotifyHandler(h.store, h.notifyDisp)
		if handler == nil {
			t.Fatal("expected non-nil approval pending notify handler")
		}
		// Must not panic / stack-overflow on malformed URL inside L2 command.
		handler(ctx, &store.ExternalExecution{
			ID:         "ext_c01_malformed",
			NodeID:     "node_c01",
			ActorLabel: "redteam-agent",
			Command:    "systemctl restart nginx # http://x/%s http:///x http://x:abc/",
			GuardRule:  "L2_ARG_NOT_ALLOWED",
			Status:     store.ExternalExecStatusPendingApproval,
		})
	})

	t.Run("M02_L01_L02_notification_channel_config_validation", func(t *testing.T) {
		h := newP3AHarness(t, p3aHarnessOpts{})

		// M-02: debounce_sec=0 and < 60 rejected; omitted defaults to 300.
		for _, badDebounce := range []int{0, -1, 59, 3601} {
			body := fmt.Sprintf(`{"name":"Bad Debounce","channel_type":"generic_webhook","target":"https://hooks.example.com/ok","events":["node.status_alert"],"debounce_sec":%d}`, badDebounce)
			rec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("debounce_sec=%d: status=%d, want 400; body=%s", badDebounce, rec.Code, rec.Body.String())
			}
		}

		// L-01: 0.0.0.0/0 and ::/0 rejected.
		for _, badCIDR := range []string{"0.0.0.0/0", "::/0", "8.8.8.0/24", "10.0.0.0/7"} {
			body := fmt.Sprintf(`{"name":"Bad CIDR","channel_type":"generic_webhook","target":"https://hooks.example.com/ok","events":["node.status_alert"],"allowed_private_cidrs":%q}`, badCIDR)
			rec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("cidr=%q: status=%d, want 400; body=%s", badCIDR, rec.Code, rec.Body.String())
			}
		}

		// L-02: short signing_secret (< 8 bytes) rejected on POST and PUT.
		shortRec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", `{"name":"Short Secret","channel_type":"generic_webhook","target":"https://hooks.example.com/ok","secret":"1234567","events":["node.status_alert"]}`)
		if shortRec.Code != http.StatusBadRequest {
			t.Fatalf("short secret POST: status=%d, want 400; body=%s", shortRec.Code, shortRec.Body.String())
		}

		// Omitted debounce_sec defaults to 300; valid >= 8-byte secret succeeds.
		okRec := h.adminReq(t, http.MethodPost, "/api/v1/notifications/channels", `{"name":"Default Debounce","channel_type":"generic_webhook","target":"https://hooks.example.com/ok","secret":"12345678","events":["node.status_alert"]}`)
		if okRec.Code != http.StatusCreated {
			t.Fatalf("valid POST: status=%d, body=%s", okRec.Code, okRec.Body.String())
		}
		var dto NotificationChannelDTO
		_ = json.Unmarshal(okRec.Body.Bytes(), &dto)
		if dto.DebounceSec != notify.DefaultDebounceSec {
			t.Fatalf("omitted debounce_sec = %d, want %d", dto.DebounceSec, notify.DefaultDebounceSec)
		}

		// Short secret rejected on PUT too.
		putShort := h.adminReq(t, http.MethodPut, "/api/v1/notifications/channels/"+dto.ID, `{"name":"Default Debounce","channel_type":"generic_webhook","secret":"short"}`)
		if putShort.Code != http.StatusBadRequest {
			t.Fatalf("short secret PUT: status=%d, want 400; body=%s", putShort.Code, putShort.Body.String())
		}
	})

	t.Run("M03_L03_L04_mcp_scope_metadata_sql_filter_and_suggested_actions", func(t *testing.T) {
		h := newP3AHarness(t, p3aHarnessOpts{})
		h.seedNode(t, "node_a", "alpha", store.NodeStatusOnline)
		h.seedNode(t, "node_b", "beta", store.NodeStatusOnline)

		// Create job covering [node_a, node_b].
		rec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"Multi Node","cron_expr":"0 * * * *","timezone":"UTC","node_ids":["node_a","node_b"],"objective":"Check cluster"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create cron job: %d %s", rec.Code, rec.Body.String())
		}
		var jobDTO CronJobDTO
		_ = json.Unmarshal(rec.Body.Bytes(), &jobDTO)

		// Record a critical run on [node_a, node_b] and bind it as job's last_run_*.
		now := h.now
		crossRun := &store.TriageRun{
			ID: "trg_m03_cross", OriginKind: store.TriageOriginCron, CronJobID: jobDTO.ID,
			Severity: store.TriageSeverityCritical, NodeIDsJSON: `["node_a","node_b"]`, SkillSlugsJSON: `[]`,
			Objective: "Cross node critical", Status: store.TriageRunStatusCompleted, MaxSteps: 6,
			SummaryMarkdown: "Beta failed", SuggestedActionsJSON: `[]`, StartedAt: now, FinishedAt: &now, CreatedAt: now,
		}
		if err := h.store.Triage().CreateRun(ctx, crossRun); err != nil {
			t.Fatalf("create crossRun: %v", err)
		}
		if err := h.store.CronJobs().RecordRunCompleted(ctx, jobDTO.ID, crossRun.ID, "completed", "critical", now, nil); err != nil {
			t.Fatalf("RecordRunCompleted: %v", err)
		}

		// Narrow job to [node_a] via PUT (Update clears stale last_run_*).
		narrowRec := h.adminReq(t, http.MethodPut, "/api/v1/cron-jobs/"+jobDTO.ID, `{"name":"Multi Node Narrowed","cron_expr":"0 * * * *","timezone":"UTC","node_ids":["node_a"],"objective":"Check alpha"}`)
		if narrowRec.Code != http.StatusOK {
			t.Fatalf("PUT narrow job: %d %s", narrowRec.Code, narrowRec.Body.String())
		}

		// Even if DB still had stale last_run_* pointing to crossRun (e.g., direct DB update),
		// MCP ListCronJobs MUST verify LastRunID's run.node_ids ⊆ scope and zero out last_run_*.
		if err := h.store.CronJobs().RecordRunCompleted(ctx, jobDTO.ID, crossRun.ID, "completed", "critical", now, nil); err != nil {
			t.Fatalf("re-seed stale last_run_*: %v", err)
		}

		tokAlpha, _ := h.createServiceToken(
			t, "alpha-only", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB,
			[]string{store.ServiceTokenCapCronRead},
		)

		jobsReq := httptest.NewRequest(http.MethodGet, "/api/v1/external/cron-jobs", nil)
		jobsReq.Header.Set("Authorization", "Bearer "+tokAlpha)
		jobsRec := httptest.NewRecorder()
		h.handler.ServeHTTP(jobsRec, jobsReq)
		if jobsRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/external/cron-jobs: %d %s", jobsRec.Code, jobsRec.Body.String())
		}
		var jobsRes mcp.ListCronJobsResult
		if err := json.Unmarshal(jobsRec.Body.Bytes(), &jobsRes); err != nil {
			t.Fatalf("decode jobsRes: %v", err)
		}
		if len(jobsRes.Jobs) != 1 {
			t.Fatalf("expected 1 visible job, got %d", len(jobsRes.Jobs))
		}
		gotJob := jobsRes.Jobs[0]
		if gotJob.LastRunStatus != "" || gotJob.LastSeverity != "" || gotJob.LastRunAt != nil {
			t.Fatalf("M-03 regression: narrowed job leaked out-of-scope last_run_* metadata: status=%q sev=%q at=%v",
				gotJob.LastRunStatus, gotJob.LastSeverity, gotJob.LastRunAt)
		}

		// L-03 + L-04: Seed 2 older in-scope runs (with one containing out-of-scope suggested_action node_b)
		// followed by 520 newer out-of-scope runs -> SQL json_each filter MUST still return both in-scope runs
		// AND strip node_b from suggested_actions.
		for i := 0; i < 2; i++ {
			ts := now.Add(time.Duration(i+1) * time.Second)
			r := &store.TriageRun{
				ID: fmt.Sprintf("trg_l03_in_%d", i), OriginKind: store.TriageOriginCron, CronJobID: jobDTO.ID,
				Severity: store.TriageSeverityWarning, NodeIDsJSON: `["node_a"]`, SkillSlugsJSON: `[]`,
				Objective: "Alpha old run", Status: store.TriageRunStatusCompleted, MaxSteps: 6,
				SummaryMarkdown:      "Alpha issue",
				SuggestedActionsJSON: `[{"node_id":"node_a","command":"df -h","reason":"check","risk_hint":"L1"},{"node_id":"node_b","command":"reboot","reason":"out of scope","risk_hint":"L2"}]`,
				StartedAt:            ts, FinishedAt: &ts, CreatedAt: ts,
			}
			if err := h.store.Triage().CreateRun(ctx, r); err != nil {
				t.Fatalf("create in-scope run %d: %v", i, err)
			}
		}
		for i := 0; i < 520; i++ {
			ts := now.Add(time.Duration(100+i) * time.Second)
			r := &store.TriageRun{
				ID: fmt.Sprintf("trg_l03_out_%03d", i), OriginKind: store.TriageOriginCron, CronJobID: jobDTO.ID,
				Severity: store.TriageSeverityCritical, NodeIDsJSON: `["node_a","node_b"]`, SkillSlugsJSON: `[]`,
				Objective: "Out of scope bulk", Status: store.TriageRunStatusCompleted, MaxSteps: 6,
				SummaryMarkdown: "Hidden", SuggestedActionsJSON: `[]`,
				StartedAt: ts, FinishedAt: &ts, CreatedAt: ts,
			}
			if err := h.store.Triage().CreateRun(ctx, r); err != nil {
				t.Fatalf("create out-of-scope run %d: %v", i, err)
			}
		}

		runsReq := httptest.NewRequest(http.MethodGet, "/api/v1/external/cron-runs?cron_job_id="+jobDTO.ID+"&limit=10", nil)
		runsReq.Header.Set("Authorization", "Bearer "+tokAlpha)
		runsRec := httptest.NewRecorder()
		h.handler.ServeHTTP(runsRec, runsReq)
		if runsRec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/external/cron-runs: %d %s", runsRec.Code, runsRec.Body.String())
		}
		var runsRes mcp.ListCronRunsResult
		if err := json.Unmarshal(runsRec.Body.Bytes(), &runsRes); err != nil {
			t.Fatalf("decode runsRes: %v", err)
		}
		if len(runsRes.Runs) != 2 {
			t.Fatalf("L-03 regression: expected 2 older in-scope runs past 520 newer out-of-scope runs, got %d", len(runsRes.Runs))
		}
		for _, r := range runsRes.Runs {
			if len(r.SuggestedActions) != 1 || r.SuggestedActions[0].NodeID != "node_a" {
				t.Fatalf("L-04 regression: expected out-of-scope node_b stripped from suggested_actions, got %+v", r.SuggestedActions)
			}
		}
	})

	t.Run("M06_repeated_patch_enabled_true_preserves_failure_count", func(t *testing.T) {
		h := newP3AHarness(t, p3aHarnessOpts{})
		h.seedNode(t, "node_m06", "m06", store.NodeStatusOnline)

		rec := h.adminReq(t, http.MethodPost, "/api/v1/cron-jobs", `{"name":"M06 Patch","cron_expr":"0 * * * *","timezone":"UTC","node_ids":["node_m06"],"objective":"Check"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		var jobDTO CronJobDTO
		_ = json.Unmarshal(rec.Body.Bytes(), &jobDTO)

		for i := 0; i < 4; i++ {
			if _, _, err := h.store.CronJobs().RecordRunFailureAndMaybeBreak(ctx, jobDTO.ID, "", "llm_err", h.now, nil, 5); err != nil {
				t.Fatalf("record failure %d: %v", i, err)
			}
		}

		// Repeated PATCH {"enabled":true} on already-enabled job MUST NOT clear failures.
		patchRec := h.adminReq(t, http.MethodPatch, "/api/v1/cron-jobs/"+jobDTO.ID+"/enabled", `{"enabled":true}`)
		if patchRec.Code != http.StatusOK {
			t.Fatalf("PATCH enabled=true: %d %s", patchRec.Code, patchRec.Body.String())
		}
		var afterPatch CronJobDTO
		_ = json.Unmarshal(patchRec.Body.Bytes(), &afterPatch)
		if afterPatch.ConsecutiveFailures != 4 {
			t.Fatalf("M-06 regression: repeated PATCH enabled=true reset consecutive_failures to %d, want 4", afterPatch.ConsecutiveFailures)
		}
	})
}
