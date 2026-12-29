package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type tuSecMockDriver struct {
	wireAPI store.WireAPI
	mu      sync.Mutex
	handler func(ctx context.Context, cfg wire.DriverConfig, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (d *tuSecMockDriver) WireAPI() store.WireAPI {
	if d.wireAPI != "" {
		return d.wireAPI
	}
	return store.WireAPIOpenAIChat
}

func (d *tuSecMockDriver) StreamChat(
	ctx context.Context,
	cfg wire.DriverConfig,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	d.mu.Lock()
	h := d.handler
	d.mu.Unlock()
	if h != nil {
		return h(ctx, cfg, req, onEvent)
	}
	return &wire.ChatResponse{
		Model:      cfg.ModelID,
		StopReason: wire.StopReasonStop,
		Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
		Usage: &wire.TokenUsage{
			InputTokens:  100,
			OutputTokens: 20,
			TotalTokens:  120,
		},
	}, nil
}

func (d *tuSecMockDriver) TestConnection(_ context.Context, cfg wire.DriverConfig) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{
		OK:                   true,
		LatencyMS:            5,
		Model:                cfg.ModelID,
		ToolCallingSupported: true,
		Message:              "ok",
	}, nil
}

type tuSecEnv struct {
	t         *testing.T
	dbPath    string
	store     *store.SQLiteStore
	encryptor *store.Encryptor
	recorder  *usage.AsyncRecorder
	factory   *providers.ClientFactory
	driver    *tuSecMockDriver
	broker    *SSEBroker
	orch      *ai.Orchestrator
	srv       *Server
	handler   http.Handler
	token     string
	provider  *store.LLMProvider
}

type tuSecEnvOpts struct {
	apiKey        string
	flushInterval time.Duration
	maxBatchSize  int
	retentionDays int
	driverHandler func(ctx context.Context, cfg wire.DriverConfig, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func newTUSecEnv(t *testing.T, opts tuSecEnvOpts) *tuSecEnv {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "token_usage_sec.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite(%s): %v", dbPath, err)
	}

	masterKey := bytes.Repeat([]byte{0x42}, 32)
	enc, err := store.NewEncryptor(masterKey)
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewEncryptor: %v", err)
	}

	// Seed admin password hash directly to avoid 64 MiB Argon2id cost per test.
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAdminPasswordHash,
		ValueJSON: `"$argon2id$v=19$m=65536,t=3,p=2$dHVzZWN0ZXN0c2FsdDEyMzQ1$dHVzZWN0ZXN0aGFzaDEyMzQ1Njc4OTAxMjM0NTY3ODkw"`,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("seed admin password hash: %v", err)
	}

	apiKey := opts.apiKey
	if apiKey == "" {
		apiKey = "sk-test-token-usage-provider-key"
	}
	encryptedKey, err := enc.Encrypt(apiKey)
	if err != nil {
		_ = st.Close()
		t.Fatalf("encrypt api key: %v", err)
	}

	baseURL := "https://api.openai.com/v1"
	prov := &store.LLMProvider{
		ID:                "prov_tu_sec_default",
		Name:              "OpenAI Ledger Test",
		ProviderType:      store.ProviderTypeOpenAI,
		WireAPI:           store.WireAPIOpenAIChat,
		AuthType:          store.AuthTypeAPIKey,
		BaseURL:           baseURL,
		APIKeyEncrypted:   encryptedKey,
		APIKeyBoundOrigin: store.NormalizeBaseURLOrigin(baseURL),
		ModelID:           "gpt-4o",
		Temperature:       0.1,
		MaxToolSteps:      10,
		IsDefault:         true,
	}
	if err := st.LLMProviders().Create(ctx, prov); err != nil {
		_ = st.Close()
		t.Fatalf("create provider: %v", err)
	}

	recCfg := usage.DefaultRecorderConfig()
	if opts.flushInterval > 0 {
		recCfg.FlushInterval = opts.flushInterval
	} else {
		recCfg.FlushInterval = 25 * time.Millisecond
	}
	if opts.maxBatchSize > 0 {
		recCfg.MaxBatchSize = opts.maxBatchSize
	}
	if opts.retentionDays > 0 {
		recCfg.RetentionDays = opts.retentionDays
	}
	recorder := usage.NewAsyncRecorder(st.TokenUsage(), recCfg)

	driver := &tuSecMockDriver{
		wireAPI: store.WireAPIOpenAIChat,
		handler: opts.driverHandler,
	}

	factory, err := providers.NewClientFactory(
		netguard.Config{Policy: netguard.PolicyBalanced},
		enc,
		nil,
		providers.WithUsageRecorder(recorder),
		providers.WithDriver(store.WireAPIOpenAIChat, driver),
		providers.WithHTTPClientBuilder(func(store.ProviderType) (*http.Client, error) {
			return &http.Client{}, nil
		}),
	)
	if err != nil {
		_ = recorder.Shutdown(ctx)
		_ = st.Close()
		t.Fatalf("NewClientFactory: %v", err)
	}

	broker := NewSSEBroker()

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:           st,
		Dispatcher:      &logTestNoopDispatcher{},
		Guard:           guard.NewDefault(),
		ProviderFactory: factory,
		MasterKey:       masterKey,
		EventSink:       broker.PublishAIEvent,
	})
	if err != nil {
		factory.Close()
		broker.Close()
		_ = recorder.Shutdown(ctx)
		_ = st.Close()
		t.Fatalf("NewOrchestrator: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store:               st,
		Orchestrator:        orch,
		LLMClientFactory:    factory,
		UsageHealthProvider: recorder,
		MasterKey:           masterKey,
		SSEBroker:           broker,
		JWTSecret:           []byte("token-usage-sec-regression-jwt-32b!"),
		Attachments: AttachmentConfig{
			DisableBackgroundGC: true,
		},
	})
	if err != nil {
		_ = orch.Close()
		factory.Close()
		broker.Close()
		_ = recorder.Shutdown(ctx)
		_ = st.Close()
		t.Fatalf("NewServer: %v", err)
	}

	tok, _, err := srv.auth.issueToken()
	if err != nil {
		_ = srv.Close()
		_ = orch.Close()
		factory.Close()
		broker.Close()
		_ = recorder.Shutdown(ctx)
		_ = st.Close()
		t.Fatalf("issue admin token: %v", err)
	}

	// Enforce H-03 ordered cleanup: HTTP/Server -> Orchestrator -> UsageRecorder -> StoreClose.
	t.Cleanup(func() {
		_ = srv.Close()
		_ = orch.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = recorder.Shutdown(shutCtx)
		factory.Close()
		broker.Close()
		_ = st.Close()
	})

	return &tuSecEnv{
		t:         t,
		dbPath:    dbPath,
		store:     st,
		encryptor: enc,
		recorder:  recorder,
		factory:   factory,
		driver:    driver,
		broker:    broker,
		orch:      orch,
		srv:       srv,
		handler:   srv.Handler(),
		token:     tok,
		provider:  prov,
	}
}

func (e *tuSecEnv) do(method, target string, payload any, authHeader string) *httptest.ResponseRecorder {
	e.t.Helper()
	var body bytes.Buffer
	if payload != nil {
		if err := json.NewEncoder(&body).Encode(payload); err != nil {
			e.t.Fatalf("encode payload: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *tuSecEnv) doAdmin(method, target string, payload any) *httptest.ResponseRecorder {
	return e.do(method, target, payload, "Bearer "+e.token)
}

func (e *tuSecEnv) createSession(id, title string) {
	e.t.Helper()
	now := time.Now().UTC()
	provID := e.provider.ID
	if err := e.store.Sessions().Create(context.Background(), &store.Session{
		ID:            id,
		Title:         title,
		TitleSource:   store.SessionTitleSourceManual,
		LLMProviderID: &provID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		e.t.Fatalf("create session %s: %v", id, err)
	}
}

func (e *tuSecEnv) waitSessionIdle(sessionID string) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !e.orch.IsSessionRunning(sessionID) && !e.srv.isAsyncSessionRunning(sessionID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("session %s still running after timeout", sessionID)
}

func (e *tuSecEnv) waitForEventCount(wantTotal int) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		page, err := e.store.TokenUsage().ListEvents(context.Background(), store.TokenUsageEventFilter{Limit: 1})
		if err == nil && page.Total >= wantTotal {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	page, _ := e.store.TokenUsage().ListEvents(context.Background(), store.TokenUsageEventFilter{Limit: 1})
	got := 0
	if page != nil {
		got = page.Total
	}
	e.t.Fatalf("timed out waiting for %d usage events to flush (got %d, health=%+v)", wantTotal, got, e.recorder.Health())
}

func (e *tuSecEnv) createServiceToken() string {
	e.t.Helper()
	if err := e.store.Nodes().Create(context.Background(), &store.Node{
		ID:         "node_tu_sec_authz",
		Name:       "TU AuthZ Node",
		SecretHash: store.HashNodeSecret("tu-sec-node-secret"),
		Status:     store.NodeStatusOnline,
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		e.t.Fatalf("seed node for service token: %v", err)
	}
	rec := e.doAdmin(http.MethodPost, "/api/v1/settings/service-tokens", map[string]any{
		"name":               "TU Sec Service Token",
		"actor_label":        "agent:tu-sec",
		"node_scope_ids":     []string{"node_tu_sec_authz"},
		"max_risk_level":     "L1",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read"},
	})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		e.t.Fatalf("create service token got %d %s", rec.Code, rec.Body.String())
	}
	var resp CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		e.t.Fatalf("decode service token response: %v", err)
	}
	if !strings.HasPrefix(resp.RawToken, "apis_st_") {
		e.t.Fatalf("expected raw service token with prefix apis_st_, got %q", resp.RawToken)
	}
	return resp.RawToken
}

func assertOrthogonalEventInvariants(t *testing.T, ev TokenUsageEventDTO) {
	t.Helper()
	if ev.UncachedInputTokens < 0 ||
		ev.CacheReadTokens < 0 ||
		ev.CacheWriteTokens < 0 ||
		ev.OutputTokens < 0 ||
		ev.ReasoningTokens < 0 ||
		ev.TotalInputTokens < 0 ||
		ev.TotalTokens < 0 {
		t.Fatalf("negative token field in event %s: %+v", ev.ID, ev)
	}
	wantInput := ev.UncachedInputTokens + ev.CacheReadTokens + ev.CacheWriteTokens
	if ev.TotalInputTokens != wantInput {
		t.Fatalf("event %s violates total_input invariant: got %d, want %d (uncached=%d cache_read=%d cache_write=%d)",
			ev.ID, ev.TotalInputTokens, wantInput, ev.UncachedInputTokens, ev.CacheReadTokens, ev.CacheWriteTokens)
	}
	wantTotal := ev.TotalInputTokens + ev.OutputTokens
	if ev.TotalTokens != wantTotal {
		t.Fatalf("event %s violates total_tokens invariant: got %d, want %d (total_input=%d output=%d)",
			ev.ID, ev.TotalTokens, wantTotal, ev.TotalInputTokens, ev.OutputTokens)
	}
	if ev.ReasoningTokens > ev.OutputTokens {
		t.Fatalf("event %s violates reasoning <= output invariant: reasoning=%d output=%d",
			ev.ID, ev.ReasoningTokens, ev.OutputTokens)
	}
	wantAffinity := ev.CacheReadTokens > 0
	if ev.AffinityHit != wantAffinity {
		t.Fatalf("event %s affinity_hit=%v, want %v (cache_read=%d)", ev.ID, ev.AffinityHit, wantAffinity, ev.CacheReadTokens)
	}
}

// SEC-TU01: Full end-to-end Orchestrator + ClientFactory + RecordingClient + AsyncRecorder
// verification of parent/child Fork isolation (zero double-counting) and Delete immunity.
func TestSecurityRegression_TokenUsage_SECTU01_EndToEndForkNoDoubleCountAndDeleteImmunity(t *testing.T) {
	turnUsages := []wire.TokenUsage{
		// Parent turn 1: total_input=450, output=120 -> total=570
		{InputTokens: 300, CacheReadTokens: 100, CacheWriteTokens: 50, OutputTokens: 120, ReasoningTokens: 40, TotalTokens: 570},
		// Parent turn 2: total_input=680, output=150 -> total=830
		{InputTokens: 250, CacheReadTokens: 400, CacheWriteTokens: 30, OutputTokens: 150, ReasoningTokens: 50, TotalTokens: 830},
		// Parent turn 3: total_input=920, output=180 -> total=1100
		{InputTokens: 200, CacheReadTokens: 700, CacheWriteTokens: 20, OutputTokens: 180, ReasoningTokens: 60, TotalTokens: 1100},
		// Child turn 1: total_input=1060, output=140 -> total=1200
		{InputTokens: 150, CacheReadTokens: 900, CacheWriteTokens: 10, OutputTokens: 140, ReasoningTokens: 30, TotalTokens: 1200},
	}
	var turnIdx atomic.Int32

	env := newTUSecEnv(t, tuSecEnvOpts{
		driverHandler: func(_ context.Context, cfg wire.DriverConfig, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			idx := int(turnIdx.Add(1)) - 1
			if idx >= len(turnUsages) {
				t.Errorf("unexpected extra LLM call #%d", idx+1)
				return nil, fmt.Errorf("unexpected LLM call #%d", idx+1)
			}
			u := turnUsages[idx]
			return &wire.ChatResponse{
				Model:      cfg.ModelID,
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: fmt.Sprintf("reply turn %d", idx+1)}},
				Usage:      &u,
			}, nil
		},
	})

	parentID := "sess_sectu01_parent"
	env.createSession(parentID, "SEC-TU01 Parent Session")

	// Execute 3 turns on the parent session through the real HTTP -> Orchestrator -> ClientFactory -> RecordingClient -> AsyncRecorder pipeline.
	for i := 1; i <= 3; i++ {
		rec := env.doAdmin(http.MethodPost, "/api/v1/sessions/"+parentID+"/messages", map[string]any{
			"content": fmt.Sprintf("parent troubleshooting turn %d", i),
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("parent turn %d POST message = %d %s, want 202", i, rec.Code, rec.Body.String())
		}
		env.waitSessionIdle(parentID)
	}

	// Pick the latest parent message as the fork boundary.
	msgs, err := env.store.Messages().ListBySession(context.Background(), parentID)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("list parent messages: err=%v len=%d", err, len(msgs))
	}
	upToMsgID := msgs[len(msgs)-1].ID

	// Fork parent into child via HTTP API.
	forkRec := env.doAdmin(http.MethodPost, "/api/v1/sessions/"+parentID+"/fork", map[string]any{
		"up_to_message_id": upToMsgID,
		"title":            "SEC-TU01 Child Session",
	})
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("POST fork = %d %s, want 201", forkRec.Code, forkRec.Body.String())
	}
	var forkResp ForkSessionResponse
	if err := json.Unmarshal(forkRec.Body.Bytes(), &forkResp); err != nil {
		t.Fatalf("decode fork response: %v", err)
	}
	childID := forkResp.Session.ID
	if childID == "" || childID == parentID {
		t.Fatalf("invalid child session id %q", childID)
	}

	// Execute 1 turn on the child session.
	childMsgRec := env.doAdmin(http.MethodPost, "/api/v1/sessions/"+childID+"/messages", map[string]any{
		"content": "child branch follow-up turn 1",
	})
	if childMsgRec.Code != http.StatusAccepted {
		t.Fatalf("child turn POST message = %d %s, want 202", childMsgRec.Code, childMsgRec.Body.String())
	}
	env.waitSessionIdle(childID)

	// Wait for all 4 usage events to flush into SQLite.
	env.waitForEventCount(4)

	// 1. Verify parent diagnostics: ledger_backed=true, by_purpose[chat].requests == 3, total == 2500.
	parentDiagRec := env.doAdmin(http.MethodGet, "/api/v1/sessions/"+parentID+"/diagnostics", nil)
	if parentDiagRec.Code != http.StatusOK {
		t.Fatalf("GET parent diagnostics = %d %s", parentDiagRec.Code, parentDiagRec.Body.String())
	}
	var parentDiag SessionDiagnosticsResponse
	if err := json.Unmarshal(parentDiagRec.Body.Bytes(), &parentDiag); err != nil {
		t.Fatalf("decode parent diagnostics: %v", err)
	}
	if !parentDiag.TokenUsage.LedgerBacked {
		t.Fatalf("expected parent token_usage.ledger_backed == true")
	}
	var parentChatReqs, parentChatTokens int64
	for _, bp := range parentDiag.TokenUsage.ByPurpose {
		if bp.Purpose == store.UsagePurposeChat {
			parentChatReqs = bp.Requests
			parentChatTokens = bp.TotalTokens
		}
	}
	const wantParentTotal int64 = 570 + 830 + 1100 // 2500
	if parentChatReqs != 3 || parentChatTokens != wantParentTotal {
		t.Fatalf("parent by_purpose[chat] = (requests=%d, total_tokens=%d), want (3, %d); full=%+v",
			parentChatReqs, parentChatTokens, wantParentTotal, parentDiag.TokenUsage)
	}
	if parentDiag.TokenUsage.UncachedInputTokens != 750 ||
		parentDiag.TokenUsage.CacheReadTokens != 1200 ||
		parentDiag.TokenUsage.CacheWriteTokens != 100 ||
		parentDiag.TokenUsage.OutputTokens != 450 ||
		parentDiag.TokenUsage.ReasoningTokens != 150 ||
		parentDiag.TokenUsage.TotalTokens != wantParentTotal {
		t.Fatalf("parent token_usage breakdown mismatch: %+v", parentDiag.TokenUsage)
	}

	// 2. Verify child diagnostics: ledger_backed=true, lineage.has_parent=true, by_purpose[chat].requests == 1 (never inherits parent).
	childDiagRec := env.doAdmin(http.MethodGet, "/api/v1/sessions/"+childID+"/diagnostics", nil)
	if childDiagRec.Code != http.StatusOK {
		t.Fatalf("GET child diagnostics = %d %s", childDiagRec.Code, childDiagRec.Body.String())
	}
	var childDiag SessionDiagnosticsResponse
	if err := json.Unmarshal(childDiagRec.Body.Bytes(), &childDiag); err != nil {
		t.Fatalf("decode child diagnostics: %v", err)
	}
	if !childDiag.TokenUsage.LedgerBacked {
		t.Fatalf("expected child token_usage.ledger_backed == true")
	}
	if !childDiag.Lineage.HasParent || childDiag.Lineage.ParentSessionID != parentID {
		t.Fatalf("expected child lineage.has_parent=true & parent=%s, got %+v", parentID, childDiag.Lineage)
	}
	var childChatReqs, childChatTokens int64
	for _, bp := range childDiag.TokenUsage.ByPurpose {
		if bp.Purpose == store.UsagePurposeChat {
			childChatReqs = bp.Requests
			childChatTokens = bp.TotalTokens
		}
	}
	const wantChildTotal int64 = 1200
	if childChatReqs != 1 || childChatTokens != wantChildTotal {
		t.Fatalf("child by_purpose[chat] = (requests=%d, total_tokens=%d), want (1, %d); full=%+v",
			childChatReqs, childChatTokens, wantChildTotal, childDiag.TokenUsage)
	}

	// 3. Verify global summary (24h, purpose=chat): requests == 4, total_tokens == 3700 (zero double-count).
	const wantGlobalTotal = wantParentTotal + wantChildTotal // 3700
	sumBeforeRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h&purpose=chat", nil)
	if sumBeforeRec.Code != http.StatusOK {
		t.Fatalf("GET summary before delete = %d %s", sumBeforeRec.Code, sumBeforeRec.Body.String())
	}
	var sumBefore TokenUsageSummaryResponse
	if err := json.Unmarshal(sumBeforeRec.Body.Bytes(), &sumBefore); err != nil {
		t.Fatalf("decode summary before delete: %v", err)
	}
	if sumBefore.Totals.Requests != 4 || sumBefore.Totals.TotalTokens != wantGlobalTotal {
		t.Fatalf("global summary before delete = (requests=%d, total_tokens=%d), want (4, %d)",
			sumBefore.Totals.Requests, sumBefore.Totals.TotalTokens, wantGlobalTotal)
	}

	// 4. Delete parent session and verify global ledger immunity + session_deleted=true in top_sessions.
	delRec := env.doAdmin(http.MethodDelete, "/api/v1/sessions/"+parentID, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE parent session = %d %s, want 200", delRec.Code, delRec.Body.String())
	}

	sumAfterRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h&purpose=chat", nil)
	if sumAfterRec.Code != http.StatusOK {
		t.Fatalf("GET summary after delete = %d %s", sumAfterRec.Code, sumAfterRec.Body.String())
	}
	var sumAfter TokenUsageSummaryResponse
	if err := json.Unmarshal(sumAfterRec.Body.Bytes(), &sumAfter); err != nil {
		t.Fatalf("decode summary after delete: %v", err)
	}
	if sumAfter.Totals.Requests != 4 || sumAfter.Totals.TotalTokens != wantGlobalTotal {
		t.Fatalf("delete immunity violated: after DELETE parent got (requests=%d, total_tokens=%d), want (4, %d)",
			sumAfter.Totals.Requests, sumAfter.Totals.TotalTokens, wantGlobalTotal)
	}

	foundDeletedParent := false
	for _, ts := range sumAfter.TopSessions {
		if ts.SessionID == parentID {
			foundDeletedParent = true
			if !ts.SessionDeleted {
				t.Fatalf("expected deleted parent session in top_sessions to have session_deleted=true, got %+v", ts)
			}
			if ts.Requests != 3 || ts.TotalTokens != wantParentTotal {
				t.Fatalf("deleted parent top_sessions metrics drifted: %+v", ts)
			}
		}
	}
	if !foundDeletedParent {
		t.Fatalf("deleted parent session %s missing from top_sessions: %+v", parentID, sumAfter.TopSessions)
	}
}

// SEC-TU02: Concurrent multi-purpose fan-out (6+ purposes, 72 calls) alongside concurrent
// read queries on real WAL SQLite must experience zero SQLITE_BUSY/write errors/drops
// and maintain exact parity between hot events table (24h) and cold daily_rollup table (30d).
func TestSecurityRegression_TokenUsage_SECTU02_ConcurrentFanOutAndHotColdParity(t *testing.T) {
	type purposeSpec struct {
		purpose store.UsagePurpose
		actor   store.UsageActorType
		usage   wire.TokenUsage
	}
	specs := []purposeSpec{
		{
			purpose: store.UsagePurposeChat,
			actor:   store.UsageActorUser,
			usage:   wire.TokenUsage{InputTokens: 200, CacheReadTokens: 300, CacheWriteTokens: 20, OutputTokens: 100, ReasoningTokens: 25},
		},
		{
			purpose: store.UsagePurposeTriageSubagent,
			actor:   store.UsageActorUser,
			usage:   wire.TokenUsage{InputTokens: 150, CacheReadTokens: 250, CacheWriteTokens: 10, OutputTokens: 80, ReasoningTokens: 20},
		},
		{
			purpose: store.UsagePurposeCron,
			actor:   store.UsageActorCron,
			usage:   wire.TokenUsage{InputTokens: 180, CacheReadTokens: 120, CacheWriteTokens: 0, OutputTokens: 60, ReasoningTokens: 10},
		},
		{
			purpose: store.UsagePurposeRollup,
			actor:   store.UsageActorSystem,
			usage:   wire.TokenUsage{InputTokens: 400, CacheReadTokens: 0, CacheWriteTokens: 50, OutputTokens: 90, ReasoningTokens: 0},
		},
		{
			purpose: store.UsagePurposeWarmer,
			actor:   store.UsageActorSystem,
			usage:   wire.TokenUsage{InputTokens: 20, CacheReadTokens: 500, CacheWriteTokens: 0, OutputTokens: 10, ReasoningTokens: 0},
		},
		{
			purpose: store.UsagePurposeTitle,
			actor:   store.UsageActorSystem,
			usage:   wire.TokenUsage{InputTokens: 60, CacheReadTokens: 0, CacheWriteTokens: 0, OutputTokens: 15, ReasoningTokens: 0},
		},
	}

	usageByPurpose := make(map[store.UsagePurpose]wire.TokenUsage, len(specs))
	for _, sp := range specs {
		usageByPurpose[sp.purpose] = sp.usage
	}

	env := newTUSecEnv(t, tuSecEnvOpts{
		flushInterval: 20 * time.Millisecond,
		maxBatchSize:  16,
		driverHandler: func(ctx context.Context, cfg wire.DriverConfig, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			attr := usage.AttributionFromContext(ctx)
			u, ok := usageByPurpose[attr.Purpose]
			if !ok {
				return nil, fmt.Errorf("unexpected purpose %q in fan-out", attr.Purpose)
			}
			uCopy := u
			return &wire.ChatResponse{
				Model:      cfg.ModelID,
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
				Usage:      &uCopy,
			}, nil
		},
	})

	client, err := env.factory.BuildFromProvider(env.provider)
	if err != nil {
		t.Fatalf("BuildFromProvider: %v", err)
	}

	const callsPerPurpose = 12
	totalCalls := len(specs) * callsPerPurpose // 72 concurrent calls

	startCh := make(chan struct{})
	stopReaders := make(chan struct{})
	var writeErrs atomic.Int64
	var readErrs atomic.Int64

	var readerWG sync.WaitGroup
	for r := 0; r < 4; r++ {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			<-startCh
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				var target string
				switch id % 3 {
				case 0:
					target = "/api/v1/usage/summary?range=24h"
				case 1:
					target = "/api/v1/usage/summary?range=30d"
				default:
					target = "/api/v1/usage/events?limit=50"
				}
				rec := env.doAdmin(http.MethodGet, target, nil)
				if rec.Code != http.StatusOK {
					readErrs.Add(1)
					t.Errorf("concurrent GET %s returned %d: %s", target, rec.Code, rec.Body.String())
					return
				}
			}
		}(r)
	}

	var writerWG sync.WaitGroup
	for _, sp := range specs {
		for i := 0; i < callsPerPurpose; i++ {
			writerWG.Add(1)
			go func(spec purposeSpec, idx int) {
				defer writerWG.Done()
				<-startCh
				attr := usage.Attribution{
					Purpose:   spec.purpose,
					ActorType: spec.actor,
				}
				switch spec.purpose {
				case store.UsagePurposeChat, store.UsagePurposeRollup, store.UsagePurposeWarmer, store.UsagePurposeTitle:
					attr.SessionID = fmt.Sprintf("sess_fanout_%d", idx%4)
				case store.UsagePurposeTriageSubagent:
					attr.SessionID = fmt.Sprintf("sess_fanout_%d", idx%4)
					attr.TriageRunID = fmt.Sprintf("trg_fanout_%d", idx)
				case store.UsagePurposeCron:
					attr.CronJobID = fmt.Sprintf("cron_fanout_%d", idx%2)
					attr.TriageRunID = fmt.Sprintf("trg_cron_%d", idx)
				}
				callCtx := usage.WithAttribution(context.Background(), attr)
				_, callErr := client.StreamChat(callCtx, wire.ChatRequest{
					Model: env.provider.ModelID,
					Messages: []wire.UnifiedMessage{
						{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ping"}}},
					},
				}, nil)
				if callErr != nil {
					writeErrs.Add(1)
					t.Errorf("StreamChat(%s #%d) failed: %v", spec.purpose, idx, callErr)
				}
			}(sp, i)
		}
	}

	close(startCh)
	writerWG.Wait()
	close(stopReaders)
	readerWG.Wait()

	if writeErrs.Load() != 0 || readErrs.Load() != 0 {
		t.Fatalf("concurrent fan-out saw errors: writeErrs=%d readErrs=%d", writeErrs.Load(), readErrs.Load())
	}

	env.waitForEventCount(totalCalls)

	recHot := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h", nil)
	if recHot.Code != http.StatusOK {
		t.Fatalf("GET summary 24h = %d %s", recHot.Code, recHot.Body.String())
	}
	var sumHot TokenUsageSummaryResponse
	if err := json.Unmarshal(recHot.Body.Bytes(), &sumHot); err != nil {
		t.Fatalf("decode 24h summary: %v", err)
	}

	recCold := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=30d", nil)
	if recCold.Code != http.StatusOK {
		t.Fatalf("GET summary 30d = %d %s", recCold.Code, recCold.Body.String())
	}
	var sumCold TokenUsageSummaryResponse
	if err := json.Unmarshal(recCold.Body.Bytes(), &sumCold); err != nil {
		t.Fatalf("decode 30d summary: %v", err)
	}

	if sumHot.Range.Source != "events" {
		t.Fatalf("expected 24h range.source == events, got %q", sumHot.Range.Source)
	}
	if sumCold.Range.Source != "daily_rollup" {
		t.Fatalf("expected 30d range.source == daily_rollup, got %q", sumCold.Range.Source)
	}

	if sumHot.RecorderHealth.WriteErrors != 0 || sumHot.RecorderHealth.DroppedEvents != 0 {
		t.Fatalf("expected zero write_errors and dropped_events, got %+v", sumHot.RecorderHealth)
	}

	if sumHot.Totals.Requests != int64(totalCalls) || sumHot.Totals.ExactUsageRequests != int64(totalCalls) {
		t.Fatalf("expected %d exact requests, got %+v", totalCalls, sumHot.Totals)
	}

	// Verify all 6 purposes are 100% present and exact in by_purpose.
	if len(sumHot.ByPurpose) != len(specs) {
		t.Fatalf("expected %d purpose buckets, got %d: %+v", len(specs), len(sumHot.ByPurpose), sumHot.ByPurpose)
	}
	hotByPurpose := make(map[store.UsagePurpose]TokenUsagePurposeBreakdownDTO, len(sumHot.ByPurpose))
	for _, bp := range sumHot.ByPurpose {
		hotByPurpose[bp.Purpose] = bp
	}
	for _, sp := range specs {
		got, ok := hotByPurpose[sp.purpose]
		if !ok {
			t.Fatalf("missing purpose %q in by_purpose", sp.purpose)
		}
		wantPerCallTotal := int64(sp.usage.InputTokens + sp.usage.CacheReadTokens + sp.usage.CacheWriteTokens + sp.usage.OutputTokens)
		if got.Requests != callsPerPurpose || got.TotalTokens != wantPerCallTotal*callsPerPurpose {
			t.Fatalf("purpose %s got (requests=%d, total_tokens=%d), want (%d, %d)",
				sp.purpose, got.Requests, got.TotalTokens, callsPerPurpose, wantPerCallTotal*callsPerPurpose)
		}
	}

	// Hot (events) vs Cold (daily_rollup) strict parity across all KPI fields.
	if sumHot.Totals.Requests != sumCold.Totals.Requests ||
		sumHot.Totals.ExactUsageRequests != sumCold.Totals.ExactUsageRequests ||
		sumHot.Totals.PartialUsageRequests != sumCold.Totals.PartialUsageRequests ||
		sumHot.Totals.UnavailableRequests != sumCold.Totals.UnavailableRequests ||
		sumHot.Totals.CacheHitRequests != sumCold.Totals.CacheHitRequests ||
		sumHot.Totals.ErrorRequests != sumCold.Totals.ErrorRequests ||
		sumHot.Totals.UncachedInputTokens != sumCold.Totals.UncachedInputTokens ||
		sumHot.Totals.CacheReadTokens != sumCold.Totals.CacheReadTokens ||
		sumHot.Totals.CacheWriteTokens != sumCold.Totals.CacheWriteTokens ||
		sumHot.Totals.TotalInputTokens != sumCold.Totals.TotalInputTokens ||
		sumHot.Totals.OutputTokens != sumCold.Totals.OutputTokens ||
		sumHot.Totals.ReasoningTokens != sumCold.Totals.ReasoningTokens ||
		sumHot.Totals.TotalTokens != sumCold.Totals.TotalTokens {
		t.Fatalf("hot/cold totals parity mismatch:\n hot:  %+v\n cold: %+v", sumHot.Totals, sumCold.Totals)
	}
	assertRateClose(t, sumHot.Totals.CacheHitRate, sumCold.Totals.CacheHitRate, "hot/cold cache_hit_rate parity")
}

// SEC-TU03: Enqueueing a burst of 200 events concurrently into a real SQLite-backed
// AsyncRecorder followed immediately by Shutdown(ctx) and Store.Close() must flush
// all 200 events to llm_usage_events and llm_usage_daily with zero drops, zero write
// errors, and zero database-is-closed races.
func TestSecurityRegression_TokenUsage_SECTU03_OrderedShutdownBurstFlushIntegrity(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "burst_shutdown.db")

	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	cfg := usage.DefaultRecorderConfig()
	cfg.QueueCapacity = 1024
	cfg.MaxBatchSize = 32
	cfg.FlushInterval = 500 * time.Millisecond // keep slow so Shutdown must actively drain buffered items
	cfg.RetentionDays = 90
	rec := usage.NewAsyncRecorder(st.TokenUsage(), cfg)

	const (
		goroutines    = 20
		perGoroutine  = 10
		totalExpected = goroutines * perGoroutine // 200
	)
	now := time.Now().UTC()
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < perGoroutine; i++ {
				rec.Enqueue(&store.LLMUsageEvent{
					CreatedAt:           now,
					UsageDate:           now.Format("2006-01-02"),
					Purpose:             store.UsagePurposeChat,
					SessionID:           fmt.Sprintf("sess_burst_%d", gid),
					ActorType:           store.UsageActorUser,
					ProviderID:          "prov_burst",
					ProviderName:        "Burst Provider",
					ProviderType:        "openai",
					WireAPI:             "openai_chat",
					ModelID:             "gpt-4o",
					UncachedInputTokens: 100,
					CacheReadTokens:     50,
					CacheWriteTokens:    10,
					OutputTokens:        40,
					ReasoningTokens:     10,
					TotalTokens:         200,
					UsageStatus:         store.UsageStatusExact,
					Outcome:             store.UsageOutcomeCompleted,
					AffinityHit:         true,
					LatencyMS:           15,
				})
			}
		}(g)
	}
	close(startCh)
	wg.Wait()

	// Immediately follow the burst with H-03 ordered shutdown: UsageRecorder.Shutdown -> Store.Close.
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rec.Shutdown(shutCtx); err != nil {
		_ = st.Close()
		t.Fatalf("AsyncRecorder.Shutdown failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("SQLiteStore.Close failed: %v", err)
	}

	health := rec.Health()
	if health.DroppedEvents != 0 || health.WriteErrors != 0 {
		t.Fatalf("expected DroppedEvents==0 & WriteErrors==0 after burst shutdown, got %+v", health)
	}

	// Re-open the same SQLite database file and verify 200/200 durable persistence in both tables.
	reopened, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open SQLiteStore: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	page, err := reopened.TokenUsage().ListEvents(ctx, store.TokenUsageEventFilter{Limit: 1})
	if err != nil {
		t.Fatalf("ListEvents on reopened db: %v", err)
	}
	if page.Total != totalExpected {
		t.Fatalf("llm_usage_events count = %d, want %d", page.Total, totalExpected)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	var rawEventsCount, rawDailyReqCount, rawDailyTotalTokens int64
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM llm_usage_events`).Scan(&rawEventsCount); err != nil {
		t.Fatalf("query raw events count: %v", err)
	}
	if err := rawDB.QueryRowContext(ctx, `SELECT COALESCE(SUM(request_count), 0), COALESCE(SUM(total_tokens), 0) FROM llm_usage_daily`).Scan(&rawDailyReqCount, &rawDailyTotalTokens); err != nil {
		t.Fatalf("query raw daily sums: %v", err)
	}
	if rawEventsCount != totalExpected {
		t.Fatalf("raw llm_usage_events rows = %d, want %d", rawEventsCount, totalExpected)
	}
	if rawDailyReqCount != totalExpected {
		t.Fatalf("raw llm_usage_daily request_count sum = %d, want %d", rawDailyReqCount, totalExpected)
	}
	if rawDailyTotalTokens != totalExpected*200 {
		t.Fatalf("raw llm_usage_daily total_tokens sum = %d, want %d", rawDailyTotalTokens, totalExpected*200)
	}
}

// SEC-TU04: Zero-trust privacy invariant — prompt bodies, API keys, model replies, and
// upstream error secrets must NEVER leak into usage APIs, session diagnostics token_usage,
// or any column of llm_usage_events / llm_usage_daily.
func TestSecurityRegression_TokenUsage_SECTU04_ZeroTrustPrivacyNoPromptOrSecretLeak(t *testing.T) {
	canaries := []string{
		"sk-proj-CANARY-USAGE-KEY-998877",
		"CANARY_PROMPT_BODY_SECRET",
		"CANARY_ASSISTANT_REPLY_SECRET",
		"CANARY_UPSTREAM_ERR_TOKEN_XYZ",
	}

	var callCount atomic.Int32
	env := newTUSecEnv(t, tuSecEnvOpts{
		apiKey: canaries[0],
		driverHandler: func(_ context.Context, cfg wire.DriverConfig, _ wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			n := callCount.Add(1)
			if n == 1 {
				return &wire.ChatResponse{
					Model:      cfg.ModelID,
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Diagnosis complete: " + canaries[2]}},
					Usage: &wire.TokenUsage{
						InputTokens:     320,
						CacheReadTokens: 180,
						OutputTokens:    90,
						ReasoningTokens: 20,
						TotalTokens:     590,
					},
				}, nil
			}
			if onEvent != nil {
				onEvent(wire.StreamEvent{
					Type:         wire.StreamEventError,
					ErrorMessage: "upstream auth rejected bearer " + canaries[3],
				})
			}
			return nil, fmt.Errorf("upstream 502 error carrying secret %s", canaries[3])
		},
	})

	sessID := "sess_sectu04_privacy"
	env.createSession(sessID, "Privacy Canary Audit Session")

	// Turn 1: Normal call containing prompt secrets + assistant reply secret.
	rec1 := env.doAdmin(http.MethodPost, "/api/v1/sessions/"+sessID+"/messages", map[string]any{
		"content": fmt.Sprintf("Inspect key %s with payload %s", canaries[0], canaries[1]),
	})
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("turn 1 POST message = %d %s", rec1.Code, rec1.Body.String())
	}
	env.waitSessionIdle(sessID)

	// Turn 2: Failing upstream call returning error secret.
	rec2 := env.doAdmin(http.MethodPost, "/api/v1/sessions/"+sessID+"/messages", map[string]any{
		"content": fmt.Sprintf("Retry key %s payload %s", canaries[0], canaries[1]),
	})
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("turn 2 POST message = %d %s", rec2.Code, rec2.Body.String())
	}
	env.waitSessionIdle(sessID)

	// Wait for both events (1 completed + 1 error) to flush.
	env.waitForEventCount(2)

	// Surface 1: GET /api/v1/usage/summary?range=24h raw JSON
	sumRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h", nil)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET summary = %d %s", sumRec.Code, sumRec.Body.String())
	}

	// Surface 2: GET /api/v1/usage/events?limit=100 raw JSON
	evRec := env.doAdmin(http.MethodGet, "/api/v1/usage/events?limit=100", nil)
	if evRec.Code != http.StatusOK {
		t.Fatalf("GET events = %d %s", evRec.Code, evRec.Body.String())
	}
	var evResp TokenUsageEventsResponse
	if err := json.Unmarshal(evRec.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if evResp.Total != 2 {
		t.Fatalf("expected 2 flushed usage events (1 completed + 1 error), got %d", evResp.Total)
	}

	// Surface 3: GET /api/v1/sessions/{id}/diagnostics token_usage JSON
	diagRec := env.doAdmin(http.MethodGet, "/api/v1/sessions/"+sessID+"/diagnostics", nil)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("GET diagnostics = %d %s", diagRec.Code, diagRec.Body.String())
	}
	var diagResp SessionDiagnosticsResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diagResp); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	diagTokenUsageJSON, err := json.Marshal(diagResp.TokenUsage)
	if err != nil {
		t.Fatalf("marshal diagnostics.token_usage: %v", err)
	}

	// Surface 4: Direct SQLite dump of every column of llm_usage_events and llm_usage_daily.
	rawDB, err := sql.Open("sqlite", env.dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	dumpAllColumns := func(table string) string {
		t.Helper()
		rows, qerr := rawDB.QueryContext(context.Background(), "SELECT * FROM "+table)
		if qerr != nil {
			t.Fatalf("SELECT * FROM %s: %v", table, qerr)
		}
		defer func() { _ = rows.Close() }()
		cols, cerr := rows.Columns()
		if cerr != nil {
			t.Fatalf("Columns(%s): %v", table, cerr)
		}
		var b strings.Builder
		rowCount := 0
		for rows.Next() {
			rowCount++
			rawVals := make([]sql.RawBytes, len(cols))
			dest := make([]any, len(cols))
			for i := range rawVals {
				dest[i] = &rawVals[i]
			}
			if serr := rows.Scan(dest...); serr != nil {
				t.Fatalf("Scan(%s): %v", table, serr)
			}
			for i, col := range cols {
				fmt.Fprintf(&b, "%s=%s|", col, string(rawVals[i]))
			}
			b.WriteByte('\n')
		}
		if rerr := rows.Err(); rerr != nil {
			t.Fatalf("rows.Err(%s): %v", table, rerr)
		}
		if rowCount == 0 {
			t.Fatalf("expected non-empty rows in %s", table)
		}
		return b.String()
	}

	surfaces := map[string]string{
		"GET /api/v1/usage/summary":       sumRec.Body.String(),
		"GET /api/v1/usage/events":        evRec.Body.String(),
		"diagnostics.token_usage":         string(diagTokenUsageJSON),
		"sqlite:llm_usage_events(all)":    dumpAllColumns("llm_usage_events"),
		"sqlite:llm_usage_daily(all)":     dumpAllColumns("llm_usage_daily"),
	}

	for surfaceName, body := range surfaces {
		for _, canary := range canaries {
			if strings.Contains(body, canary) {
				t.Errorf("SEC-TU04 PRIVACY VIOLATION: canary %q leaked in surface %s", canary, surfaceName)
			}
		}
	}
}

// SEC-TU05: Strict AuthZ boundary (unauthenticated 401, external Service Token denied)
// and DoS / SQL injection input hardening across usage and diagnostics endpoints.
func TestSecurityRegression_TokenUsage_SECTU05_AuthZBoundaryAndDoSInputHardening(t *testing.T) {
	env := newTUSecEnv(t, tuSecEnvOpts{})
	sessID := "sess_sectu05_authz"
	env.createSession(sessID, "AuthZ Boundary Session")

	// Seed baseline usage events so SQLi checks can verify zero data loss or table damage.
	if err := env.store.TokenUsage().RecordBatch(context.Background(), []*store.LLMUsageEvent{
		{
			ID:                  "usg_sectu05_seed_1",
			CreatedAt:           time.Now().UTC().Add(-10 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           sessID,
			ActorType:           store.UsageActorUser,
			ProviderID:          env.provider.ID,
			ProviderName:        env.provider.Name,
			ProviderType:        string(env.provider.ProviderType),
			WireAPI:             string(env.provider.WireAPI),
			ModelID:             env.provider.ModelID,
			UncachedInputTokens: 200,
			CacheReadTokens:     100,
			OutputTokens:        50,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           120,
		},
	}); err != nil {
		t.Fatalf("seed usage event: %v", err)
	}

	// 1. Unauthenticated requests -> 401.
	for _, ep := range []string{"/api/v1/usage/summary", "/api/v1/usage/events"} {
		rec := env.do(http.MethodGet, ep, nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401 (body=%s)", ep, rec.Code, rec.Body.String())
		}
	}

	// 2. Valid external Service Token (apis_st_...) -> denied (non-200) on usage & diagnostics routes.
	svcToken := env.createServiceToken()
	deniedEndpoints := []string{
		"/api/v1/usage/summary",
		"/api/v1/usage/events",
		"/api/v1/sessions/" + sessID + "/diagnostics",
	}
	for _, ep := range deniedEndpoints {
		rec := env.do(http.MethodGet, ep, nil, "Bearer "+svcToken)
		if rec.Code == http.StatusOK || (rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized) {
			t.Fatalf("service token GET %s = %d, want 403/401 denial (body=%s)", ep, rec.Code, rec.Body.String())
		}
	}

	// 3. DoS hardening: custom span 367 days -> 400.
	rec367 := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=custom&from=2025-12-26T00:00:00Z&to=2026-12-28T00:00:00Z", nil)
	if rec367.Code != http.StatusBadRequest {
		t.Fatalf("367-day custom summary got %d %s, want 400", rec367.Code, rec367.Body.String())
	}

	// 4. DoS hardening: offset=10001 -> 400.
	recOffset := env.doAdmin(http.MethodGet, "/api/v1/usage/events?offset=10001", nil)
	if recOffset.Code != http.StatusBadRequest {
		t.Fatalf("offset=10001 events got %d %s, want 400", recOffset.Code, recOffset.Body.String())
	}

	// 5. DoS hardening: limit=99999 -> 200 with limit clamped to 100.
	recLimit := env.doAdmin(http.MethodGet, "/api/v1/usage/events?limit=99999", nil)
	if recLimit.Code != http.StatusOK {
		t.Fatalf("limit=99999 events got %d %s, want 200", recLimit.Code, recLimit.Body.String())
	}
	var limitResp TokenUsageEventsResponse
	if err := json.Unmarshal(recLimit.Body.Bytes(), &limitResp); err != nil {
		t.Fatalf("decode limit=99999 response: %v", err)
	}
	if limitResp.Limit != 100 {
		t.Fatalf("limit=99999 clamped to %d, want 100", limitResp.Limit)
	}

	// 6. SQL injection probes -> safe 200 empty results, zero 500s, table & baseline row intact.
	sqliQueries := []string{
		"/api/v1/usage/summary?range=24h&provider_id=" + url.QueryEscape("' OR 1=1 --"),
		"/api/v1/usage/summary?range=24h&session_id=" + url.QueryEscape("'; DROP TABLE llm_usage_events; --"),
		"/api/v1/usage/events?provider_id=" + url.QueryEscape("' OR 1=1 --"),
		"/api/v1/usage/events?session_id=" + url.QueryEscape("'; DROP TABLE llm_usage_events; --"),
		"/api/v1/usage/events?model_id=" + url.QueryEscape("' UNION SELECT * FROM llm_providers --"),
	}
	for _, q := range sqliQueries {
		rec := env.doAdmin(http.MethodGet, q, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("SQLi probe %s got %d %s, want safe 200", q, rec.Code, rec.Body.String())
		}
		if strings.Contains(q, "/usage/summary") {
			var sResp TokenUsageSummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &sResp); err != nil {
				t.Fatalf("decode SQLi summary %s: %v", q, err)
			}
			if sResp.Totals.Requests != 0 {
				t.Fatalf("SQLi probe %s returned %d requests, want 0", q, sResp.Totals.Requests)
			}
		} else {
			var eResp TokenUsageEventsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &eResp); err != nil {
				t.Fatalf("decode SQLi events %s: %v", q, err)
			}
			if eResp.Total != 0 || len(eResp.Items) != 0 {
				t.Fatalf("SQLi probe %s returned total=%d items=%d, want 0", q, eResp.Total, len(eResp.Items))
			}
		}
	}

	// Verify baseline record and table schema remain completely intact after all SQLi probes.
	verifyRec := env.doAdmin(http.MethodGet, "/api/v1/usage/events?limit=20", nil)
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("post-SQLi events verification got %d %s", verifyRec.Code, verifyRec.Body.String())
	}
	var verifyResp TokenUsageEventsResponse
	if err := json.Unmarshal(verifyRec.Body.Bytes(), &verifyResp); err != nil {
		t.Fatalf("decode post-SQLi events: %v", err)
	}
	if verifyResp.Total != 1 || len(verifyResp.Items) != 1 || verifyResp.Items[0].ID != "usg_sectu05_seed_1" {
		t.Fatalf("baseline data damaged after SQLi probes: %+v", verifyResp)
	}
}

// SEC-TU06: Extreme and malformed upstream provider responses must always satisfy
// orthogonal accounting invariants, never trust inflated total_tokens, accurately
// track exact/partial/unavailable coverage, and keep cache_hit_rate <= 1.0.
func TestSecurityRegression_TokenUsage_SECTU06_MalformedUpstreamOrthogonalInvariants(t *testing.T) {
	var scenario atomic.Int32
	env := newTUSecEnv(t, tuSecEnvOpts{
		driverHandler: func(ctx context.Context, cfg wire.DriverConfig, _ wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			switch scenario.Add(1) {
			case 1:
				// Scenario 1: Malformed relay — negative input/cache_write, reasoning > output, inflated total_tokens.
				return &wire.ChatResponse{
					Model:      cfg.ModelID,
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "malformed relay"}},
					Usage: &wire.TokenUsage{
						InputTokens:      -50,
						CacheReadTokens:  120,
						CacheWriteTokens: -10,
						OutputTokens:     80,
						ReasoningTokens:  200,
						TotalTokens:      999999,
					},
				}, nil
			case 2:
				// Scenario 2: Mid-stream context.Canceled after StreamEventUsage was emitted -> partial + cancelled.
				if onEvent != nil {
					onEvent(wire.StreamEvent{
						Type: wire.StreamEventUsage,
						Usage: &wire.TokenUsage{
							InputTokens:      300,
							CacheReadTokens:  100,
							CacheWriteTokens: 50,
							OutputTokens:     40,
							ReasoningTokens:  15,
							TotalTokens:      490,
						},
					})
				}
				return nil, context.Canceled
			case 3:
				// Scenario 3: Success with zero/nil Usage -> unavailable + all-zero (no fake estimates).
				return &wire.ChatResponse{
					Model:      cfg.ModelID,
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "no usage header"}},
					Usage:      nil,
				}, nil
			case 4:
				// Scenario 4: Full cache hit -> affinity_hit=true, cache_hit_rate == 1.0 (<= 1.0).
				return &wire.ChatResponse{
					Model:      cfg.ModelID,
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "full cache hit"}},
					Usage: &wire.TokenUsage{
						InputTokens:      0,
						CacheReadTokens:  1000,
						CacheWriteTokens: 0,
						OutputTokens:     150,
						ReasoningTokens:  50,
						TotalTokens:      1150,
					},
				}, nil
			default:
				return nil, errors.New("unexpected scenario invocation")
			}
		},
	})

	client, err := env.factory.BuildFromProvider(env.provider)
	if err != nil {
		t.Fatalf("BuildFromProvider: %v", err)
	}

	req := wire.ChatRequest{
		Model: env.provider.ModelID,
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "probe"}}},
		},
	}

	// Execute all 4 scenarios with distinct session IDs so we can inspect each recorded event cleanly.
	sessionTags := []string{"sectu06_malformed", "sectu06_cancelled_partial", "sectu06_unavailable", "sectu06_full_cache"}
	for i, sid := range sessionTags {
		callCtx := usage.WithAttribution(context.Background(), usage.Attribution{
			Purpose:   store.UsagePurposeChat,
			SessionID: sid,
			ActorType: store.UsageActorUser,
		})
		_, callErr := client.StreamChat(callCtx, req, nil)
		if i == 1 {
			if !errors.Is(callErr, context.Canceled) {
				t.Fatalf("scenario 2 expected context.Canceled, got %v", callErr)
			}
		} else if callErr != nil {
			t.Fatalf("scenario %d unexpected error: %v", i+1, callErr)
		}
	}

	env.waitForEventCount(4)

	evRec := env.doAdmin(http.MethodGet, "/api/v1/usage/events?limit=100", nil)
	if evRec.Code != http.StatusOK {
		t.Fatalf("GET events = %d %s", evRec.Code, evRec.Body.String())
	}
	var evResp TokenUsageEventsResponse
	if err := json.Unmarshal(evRec.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if evResp.Total != 4 || len(evResp.Items) != 4 {
		t.Fatalf("expected 4 events, got total=%d len=%d", evResp.Total, len(evResp.Items))
	}

	bySession := make(map[string]TokenUsageEventDTO, 4)
	for _, ev := range evResp.Items {
		assertOrthogonalEventInvariants(t, ev)
		bySession[ev.SessionID] = ev
	}

	// Case 1: Malformed relay clamped cleanly.
	ev1 := bySession["sectu06_malformed"]
	if ev1.UsageStatus != store.UsageStatusExact ||
		ev1.Outcome != store.UsageOutcomeCompleted ||
		ev1.UncachedInputTokens != 0 ||
		ev1.CacheReadTokens != 120 ||
		ev1.CacheWriteTokens != 0 ||
		ev1.TotalInputTokens != 120 ||
		ev1.OutputTokens != 80 ||
		ev1.ReasoningTokens != 80 ||
		ev1.TotalTokens != 200 ||
		!ev1.AffinityHit {
		t.Fatalf("scenario 1 malformed normalization mismatch: %+v", ev1)
	}

	// Case 2: Mid-stream cancel after StreamEventUsage -> partial + cancelled.
	ev2 := bySession["sectu06_cancelled_partial"]
	if ev2.UsageStatus != store.UsageStatusPartial ||
		ev2.Outcome != store.UsageOutcomeCancelled ||
		ev2.UncachedInputTokens != 300 ||
		ev2.CacheReadTokens != 100 ||
		ev2.CacheWriteTokens != 50 ||
		ev2.TotalInputTokens != 450 ||
		ev2.OutputTokens != 40 ||
		ev2.ReasoningTokens != 15 ||
		ev2.TotalTokens != 490 ||
		!ev2.AffinityHit {
		t.Fatalf("scenario 2 partial cancelled mismatch: %+v", ev2)
	}

	// Case 3: Nil usage -> unavailable + all-zero.
	ev3 := bySession["sectu06_unavailable"]
	if ev3.UsageStatus != store.UsageStatusUnavailable ||
		ev3.Outcome != store.UsageOutcomeCompleted ||
		ev3.UncachedInputTokens != 0 ||
		ev3.CacheReadTokens != 0 ||
		ev3.CacheWriteTokens != 0 ||
		ev3.TotalInputTokens != 0 ||
		ev3.OutputTokens != 0 ||
		ev3.ReasoningTokens != 0 ||
		ev3.TotalTokens != 0 ||
		ev3.AffinityHit {
		t.Fatalf("scenario 3 unavailable mismatch: %+v", ev3)
	}

	// Case 4: Full cache hit -> affinity_hit=true, cache_hit_rate <= 1.0.
	ev4 := bySession["sectu06_full_cache"]
	if ev4.UsageStatus != store.UsageStatusExact ||
		ev4.Outcome != store.UsageOutcomeCompleted ||
		ev4.UncachedInputTokens != 0 ||
		ev4.CacheReadTokens != 1000 ||
		ev4.CacheWriteTokens != 0 ||
		ev4.TotalInputTokens != 1000 ||
		ev4.OutputTokens != 150 ||
		ev4.ReasoningTokens != 50 ||
		ev4.TotalTokens != 1150 ||
		!ev4.AffinityHit {
		t.Fatalf("scenario 4 full cache hit mismatch: %+v", ev4)
	}

	// Verify single-session summary for full cache hit has cache_hit_rate == 1.0 (<= 1.0).
	fullCacheSumRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h&session_id=sectu06_full_cache", nil)
	if fullCacheSumRec.Code != http.StatusOK {
		t.Fatalf("GET full-cache summary = %d %s", fullCacheSumRec.Code, fullCacheSumRec.Body.String())
	}
	var fullCacheSum TokenUsageSummaryResponse
	if err := json.Unmarshal(fullCacheSumRec.Body.Bytes(), &fullCacheSum); err != nil {
		t.Fatalf("decode full-cache summary: %v", err)
	}
	if fullCacheSum.Totals.CacheHitRate > 1.0 {
		t.Fatalf("full-cache cache_hit_rate %.6f exceeds 1.0", fullCacheSum.Totals.CacheHitRate)
	}
	assertRateClose(t, fullCacheSum.Totals.CacheHitRate, 1.0, "full-cache cache_hit_rate")

	// Verify aggregate summary coverage distribution (2 exact, 1 partial, 1 unavailable) and orthogonal totals.
	sumRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h", nil)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET aggregate summary = %d %s", sumRec.Code, sumRec.Body.String())
	}
	var sumResp TokenUsageSummaryResponse
	if err := json.Unmarshal(sumRec.Body.Bytes(), &sumResp); err != nil {
		t.Fatalf("decode aggregate summary: %v", err)
	}
	if sumResp.Totals.Requests != 4 ||
		sumResp.Totals.ExactUsageRequests != 2 ||
		sumResp.Totals.PartialUsageRequests != 1 ||
		sumResp.Totals.UnavailableRequests != 1 ||
		sumResp.Totals.CacheHitRequests != 3 ||
		sumResp.Totals.UncachedInputTokens != 300 ||
		sumResp.Totals.CacheReadTokens != 1220 ||
		sumResp.Totals.CacheWriteTokens != 50 ||
		sumResp.Totals.TotalInputTokens != 1570 ||
		sumResp.Totals.OutputTokens != 270 ||
		sumResp.Totals.ReasoningTokens != 145 ||
		sumResp.Totals.TotalTokens != 1840 {
		t.Fatalf("aggregate summary totals mismatch: %+v", sumResp.Totals)
	}
	if sumResp.Totals.CacheHitRate > 1.0 {
		t.Fatalf("aggregate cache_hit_rate %.6f exceeds 1.0", sumResp.Totals.CacheHitRate)
	}
	assertRateClose(t, sumResp.Totals.CacheHitRate, 1220.0/1570.0, "aggregate cache_hit_rate")
}

// TestSecurityRegression_TokenUsage_R2M03_MaxInt64PoisonEventIsolatedHotAndColdSummary200
// verifies end-to-end that a MaxInt64 poison event batched alongside a healthy event is
// isolated (write_failed_events == 1) and both hot (24h) and cold (30d) HTTP summary
// endpoints return 200 with exact healthy totals.
func TestSecurityRegression_TokenUsage_R2M03_MaxInt64PoisonEventIsolatedHotAndColdSummary200(t *testing.T) {
	var call atomic.Int32
	env := newTUSecEnv(t, tuSecEnvOpts{
		flushInterval: 40 * time.Millisecond,
		maxBatchSize:  32,
		driverHandler: func(_ context.Context, cfg wire.DriverConfig, _ wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if call.Add(1) == 1 {
				// Poison upstream response with math.MaxInt input tokens.
				return &wire.ChatResponse{
					Model:      cfg.ModelID,
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "poison"}},
					Usage: &wire.TokenUsage{
						InputTokens:     math.MaxInt,
						CacheReadTokens: 100,
						OutputTokens:    50,
						TotalTokens:     math.MaxInt,
					},
				}, nil
			}
			// Healthy upstream response.
			return &wire.ChatResponse{
				Model:      cfg.ModelID,
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "healthy"}},
				Usage: &wire.TokenUsage{
					InputTokens:     300,
					CacheReadTokens: 100,
					OutputTokens:    80,
					TotalTokens:     480,
				},
			}, nil
		},
	})

	client, err := env.factory.BuildFromProvider(env.provider)
	if err != nil {
		t.Fatalf("BuildFromProvider: %v", err)
	}
	req := wire.ChatRequest{
		Model: env.provider.ModelID,
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "probe"}}},
		},
	}

	for _, sid := range []string{"sess_r2m03_poison", "sess_r2m03_healthy"} {
		callCtx := usage.WithAttribution(context.Background(), usage.Attribution{
			Purpose:   store.UsagePurposeChat,
			SessionID: sid,
			ActorType: store.UsageActorUser,
		})
		if _, err := client.StreamChat(callCtx, req, nil); err != nil {
			t.Fatalf("StreamChat(%s): %v", sid, err)
		}
	}

	env.waitForEventCount(1)

	// Wait briefly to ensure recorder batch flush & health counters have updated.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if env.recorder.Health().WriteFailedEvents >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	health := env.recorder.Health()
	if health.WriteFailedEvents != 1 || health.WriteErrors != 1 {
		t.Fatalf("R2-M-03 health = %+v, want WriteErrors=1 WriteFailedEvents=1", health)
	}

	// Hot table (24h) summary -> HTTP 200 and exact healthy totals.
	hotRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h", nil)
	if hotRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/usage/summary?range=24h got %d %s, want 200", hotRec.Code, hotRec.Body.String())
	}
	var hotResp TokenUsageSummaryResponse
	if err := json.Unmarshal(hotRec.Body.Bytes(), &hotResp); err != nil {
		t.Fatalf("decode 24h summary: %v", err)
	}
	if hotResp.Range.Source != "events" || hotResp.Totals.Requests != 1 ||
		hotResp.Totals.UncachedInputTokens != 300 || hotResp.Totals.CacheReadTokens != 100 ||
		hotResp.Totals.OutputTokens != 80 || hotResp.Totals.TotalTokens != 480 {
		t.Fatalf("R2-M-03 24h hot summary mismatch: source=%s totals=%+v", hotResp.Range.Source, hotResp.Totals)
	}

	// Cold table (30d) summary -> HTTP 200 and exact healthy totals.
	coldRec := env.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=30d", nil)
	if coldRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/usage/summary?range=30d got %d %s, want 200", coldRec.Code, coldRec.Body.String())
	}
	var coldResp TokenUsageSummaryResponse
	if err := json.Unmarshal(coldRec.Body.Bytes(), &coldResp); err != nil {
		t.Fatalf("decode 30d summary: %v", err)
	}
	if coldResp.Range.Source != "daily_rollup" || coldResp.Totals.Requests != 1 ||
		coldResp.Totals.UncachedInputTokens != 300 || coldResp.Totals.CacheReadTokens != 100 ||
		coldResp.Totals.OutputTokens != 80 || coldResp.Totals.TotalTokens != 480 {
		t.Fatalf("R2-M-03 30d cold summary mismatch: source=%s totals=%+v", coldResp.Range.Source, coldResp.Totals)
	}
}

// TestSecurityRegression_TokenUsage_R3M03_DirtyNearMaxInt64APIDTONoWraparound
// verifies R3-M-03: when legacy dirty rows in llm_usage_events and llm_usage_daily
// contain multiple columns near math.MaxInt64, all API endpoints (24h/30d summary,
// events list, and session diagnostics) return HTTP 200 with all total_input_tokens
// strictly saturated to math.MaxInt64 (never wrapping to -1 / -101) and zero NaN/Inf.
func TestSecurityRegression_TokenUsage_R3M03_DirtyNearMaxInt64APIDTONoWraparound(t *testing.T) {
	ctx := context.Background()
	env := newTUSecEnv(t, tuSecEnvOpts{})

	sessID := "sess_r3m03_dirty_maxint64"
	env.createSession(sessID, "R3-M-03 Dirty Near-MaxInt64 Session")

	rawDB, err := sql.Open("sqlite", env.dbPath)
	if err != nil {
		t.Fatalf("raw sql.Open: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	const nearMax int64 = math.MaxInt64 - 50
	now := time.Now().UTC()
	nowMS := now.UnixMilli()
	today := now.Format("2006-01-02")

	// Insert dirty near-MaxInt64 row directly into llm_usage_events.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO llm_usage_events (
			id, created_at, usage_date,
			purpose, session_id, triage_run_id, cron_job_id, actor_type, actor_id,
			provider_id, provider_name, provider_type, wire_api, model_id,
			uncached_input_tokens, cache_read_tokens, cache_write_tokens,
			output_tokens, reasoning_tokens, total_tokens,
			usage_status, outcome, stop_reason, affinity_hit, latency_ms
		) VALUES (?, ?, ?, ?, ?, '', '', ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 1, ?)`,
		"usg_r3m03_dirty_1",
		nowMS,
		today,
		string(store.UsagePurposeChat),
		sessID,
		string(store.UsageActorUser),
		env.provider.ID,
		env.provider.Name,
		string(env.provider.ProviderType),
		string(env.provider.WireAPI),
		env.provider.ModelID,
		nearMax,
		nearMax,
		int64(1),
		nearMax,
		int64(10),
		nearMax,
		string(store.UsageStatusExact),
		string(store.UsageOutcomeCompleted),
		nearMax,
	); err != nil {
		t.Fatalf("insert dirty llm_usage_events row: %v", err)
	}

	// Insert dirty near-MaxInt64 row directly into llm_usage_daily.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO llm_usage_daily (
			usage_date, provider_id, provider_name, provider_type, model_id, purpose,
			request_count, exact_usage_count, partial_usage_count, unavailable_count,
			cache_hit_requests, error_count,
			uncached_input_tokens, cache_read_tokens, cache_write_tokens,
			output_tokens, reasoning_tokens, total_tokens, total_latency_ms,
			updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?)`,
		today,
		env.provider.ID,
		env.provider.Name,
		string(env.provider.ProviderType),
		env.provider.ModelID,
		string(store.UsagePurposeChat),
		nearMax,
		nearMax,
		nearMax,
		nearMax,
		nearMax,
		int64(1),
		nearMax,
		int64(10),
		nearMax,
		nearMax,
		nowMS,
	); err != nil {
		t.Fatalf("insert dirty llm_usage_daily row: %v", err)
	}

	assertNoNaNOrInf := func(label, rawBody string) {
		t.Helper()
		lower := strings.ToLower(rawBody)
		for _, bad := range []string{"nan", "infinity", "+inf", "-inf"} {
			if strings.Contains(lower, bad) {
				t.Fatalf("%s response contains forbidden float token %q: %s", label, bad, rawBody)
			}
		}
	}

	const wantSat int64 = math.MaxInt64 // 9223372036854775807

	// 1 & 2. GET /api/v1/usage/summary?range=24h (hot) and ?range=30d (cold).
	for _, tc := range []struct {
		name       string
		path       string
		wantSource string
	}{
		{name: "hot_24h", path: "/api/v1/usage/summary?range=24h", wantSource: "events"},
		{name: "cold_30d", path: "/api/v1/usage/summary?range=30d", wantSource: "daily_rollup"},
	} {
		rec := env.doAdmin(http.MethodGet, tc.path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s GET %s = %d %s, want 200", tc.name, tc.path, rec.Code, rec.Body.String())
		}
		assertNoNaNOrInf(tc.name, rec.Body.String())

		var resp TokenUsageSummaryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s decode summary: %v", tc.name, err)
		}
		if resp.Range.Source != tc.wantSource {
			t.Fatalf("%s source = %q, want %q", tc.name, resp.Range.Source, tc.wantSource)
		}
		if resp.Totals.TotalInputTokens != wantSat {
			t.Fatalf("%s totals.total_input_tokens = %d, want %d", tc.name, resp.Totals.TotalInputTokens, wantSat)
		}
		if len(resp.Series) == 0 || resp.Series[0].TotalInputTokens != wantSat {
			t.Fatalf("%s series[0].total_input_tokens mismatch: %+v", tc.name, resp.Series)
		}
		if len(resp.ByPurpose) == 0 || resp.ByPurpose[0].TotalInputTokens != wantSat {
			t.Fatalf("%s by_purpose[0].total_input_tokens mismatch: %+v", tc.name, resp.ByPurpose)
		}
		if len(resp.ByProviderModel) == 0 || resp.ByProviderModel[0].TotalInputTokens != wantSat {
			t.Fatalf("%s by_provider_model[0].total_input_tokens mismatch: %+v", tc.name, resp.ByProviderModel)
		}
		if len(resp.TopSessions) == 0 || resp.TopSessions[0].TotalInputTokens != wantSat {
			t.Fatalf("%s top_sessions[0].total_input_tokens mismatch: %+v", tc.name, resp.TopSessions)
		}
	}

	// 3. GET /api/v1/usage/events?limit=20
	evRec := env.doAdmin(http.MethodGet, "/api/v1/usage/events?limit=20", nil)
	if evRec.Code != http.StatusOK {
		t.Fatalf("events GET = %d %s, want 200", evRec.Code, evRec.Body.String())
	}
	assertNoNaNOrInf("events", evRec.Body.String())
	var evResp TokenUsageEventsResponse
	if err := json.Unmarshal(evRec.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if len(evResp.Items) != 1 || evResp.Items[0].TotalInputTokens != wantSat {
		t.Fatalf("events items[0].total_input_tokens mismatch: %+v", evResp.Items)
	}

	// 4. GET /api/v1/sessions/{id}/diagnostics
	diagRec := env.doAdmin(http.MethodGet, "/api/v1/sessions/"+sessID+"/diagnostics", nil)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("diagnostics GET = %d %s, want 200", diagRec.Code, diagRec.Body.String())
	}
	assertNoNaNOrInf("diagnostics", diagRec.Body.String())
	var diagResp SessionDiagnosticsResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diagResp); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	if diagResp.TokenUsage.TotalInputTokens != wantSat {
		t.Fatalf("diagnostics token_usage.total_input_tokens = %d, want %d", diagResp.TokenUsage.TotalInputTokens, wantSat)
	}
	if len(diagResp.TokenUsage.ByPurpose) == 0 || diagResp.TokenUsage.ByPurpose[0].TotalInputTokens != wantSat {
		t.Fatalf("diagnostics token_usage.by_purpose[0].total_input_tokens mismatch: %+v", diagResp.TokenUsage.ByPurpose)
	}
	if len(diagResp.TokenUsage.ByModel) == 0 || diagResp.TokenUsage.ByModel[0].TotalInputTokens != wantSat {
		t.Fatalf("diagnostics token_usage.by_model[0].total_input_tokens mismatch: %+v", diagResp.TokenUsage.ByModel)
	}
}
