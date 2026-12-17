package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// countingStore wraps store.Store to assert O(1) batched queries on GET /api/v1/sessions (T-07).
type countingStore struct {
	store.Store
	sessions  *countingSessionRepo
	nodes     *countingNodeRepo
	providers *countingProviderRepo
}

type countingSessionRepo struct {
	store.SessionRepository
	listNodesCalls      atomic.Int64
	listNodesBatchCalls atomic.Int64
	listFilteredCalls   atomic.Int64
}

func (r *countingSessionRepo) ListNodes(ctx context.Context, sessionID string) ([]*store.SessionNode, error) {
	r.listNodesCalls.Add(1)
	return r.SessionRepository.ListNodes(ctx, sessionID)
}

func (r *countingSessionRepo) ListNodesBySessionIDs(ctx context.Context, sessionIDs []string) (map[string][]*store.SessionNode, error) {
	r.listNodesBatchCalls.Add(1)
	return r.SessionRepository.ListNodesBySessionIDs(ctx, sessionIDs)
}

func (r *countingSessionRepo) ListFiltered(ctx context.Context, filter store.SessionFilter) ([]*store.SessionListRow, int, error) {
	r.listFilteredCalls.Add(1)
	return r.SessionRepository.ListFiltered(ctx, filter)
}

type countingNodeRepo struct {
	store.NodeRepository
	getByIDCalls   atomic.Int64
	listByIDsCalls atomic.Int64
}

func (r *countingNodeRepo) GetByID(ctx context.Context, id string) (*store.Node, error) {
	r.getByIDCalls.Add(1)
	return r.NodeRepository.GetByID(ctx, id)
}

func (r *countingNodeRepo) ListByIDs(ctx context.Context, ids []string) ([]*store.Node, error) {
	r.listByIDsCalls.Add(1)
	return r.NodeRepository.ListByIDs(ctx, ids)
}

type countingProviderRepo struct {
	store.LLMProviderRepository
	getByIDCalls    atomic.Int64
	getDefaultCalls atomic.Int64
	listCalls       atomic.Int64
}

func (r *countingProviderRepo) GetByID(ctx context.Context, id string) (*store.LLMProvider, error) {
	r.getByIDCalls.Add(1)
	return r.LLMProviderRepository.GetByID(ctx, id)
}

func (r *countingProviderRepo) GetDefault(ctx context.Context) (*store.LLMProvider, error) {
	r.getDefaultCalls.Add(1)
	return r.LLMProviderRepository.GetDefault(ctx)
}

func (r *countingProviderRepo) List(ctx context.Context) ([]*store.LLMProvider, error) {
	r.listCalls.Add(1)
	return r.LLMProviderRepository.List(ctx)
}

func (c *countingStore) Sessions() store.SessionRepository         { return c.sessions }
func (c *countingStore) Nodes() store.NodeRepository               { return c.nodes }
func (c *countingStore) LLMProviders() store.LLMProviderRepository { return c.providers }

func (c *countingStore) resetCounts() {
	c.sessions.listNodesCalls.Store(0)
	c.sessions.listNodesBatchCalls.Store(0)
	c.sessions.listFilteredCalls.Store(0)
	c.nodes.getByIDCalls.Store(0)
	c.nodes.listByIDsCalls.Store(0)
	c.providers.getByIDCalls.Store(0)
	c.providers.getDefaultCalls.Store(0)
	c.providers.listCalls.Store(0)
}

func TestListSessionsFilteringPaginationAndNoNPlusOne(t *testing.T) {
	var cs *countingStore
	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		cs = &countingStore{
			Store:     cfg.Store,
			sessions:  &countingSessionRepo{SessionRepository: cfg.Store.Sessions()},
			nodes:     &countingNodeRepo{NodeRepository: cfg.Store.Nodes()},
			providers: &countingProviderRepo{LLMProviderRepository: cfg.Store.LLMProviders()},
		}
		cfg.Store = cs
	})
	token, _ := env.setupAndLogin("Str0ngPass!23")
	ctx := context.Background()

	// Seed 3 nodes (create default LLM provider after triggering the scripted-LLM pending approval below
	// so Orchestrator uses env.llm instead of dialing the mock provider URL).
	base := env.clock.Now()
	for i := 1; i <= 3; i++ {
		if err := env.store.Nodes().Create(ctx, &store.Node{
			ID:         fmt.Sprintf("node_%d", i),
			Name:       fmt.Sprintf("srv-%02d", i),
			SecretHash: fmt.Sprintf("hash_%d", i),
			Status:     store.NodeStatusOnline,
			CreatedAt:  base,
		}); err != nil {
			t.Fatalf("create node_%d: %v", i, err)
		}
	}

	// Seed 40 sessions each bound to 3 nodes (120 bindings total).
	for i := 0; i < 40; i++ {
		sid := fmt.Sprintf("sess_bulk_%02d", i)
		ts := base.Add(time.Duration(i) * time.Minute)
		title := fmt.Sprintf("Bulk Incident %02d", i)
		if i == 39 {
			title = "CPU 100% failed_check 排查"
		}
		if err := env.store.Sessions().Create(ctx, &store.Session{
			ID:                   sid,
			Title:                title,
			TitleSource:          store.SessionTitleSourceManual,
			SystemPromptSnapshot: "frozen_prompt_snapshot",
			CreatedAt:            ts,
			UpdatedAt:            ts,
		}); err != nil {
			t.Fatalf("create %s: %v", sid, err)
		}
		bindings := []*store.SessionNode{
			{SessionID: sid, NodeID: "node_1", ColorToken: "blue", AddedAt: ts},
			{SessionID: sid, NodeID: "node_2", ColorToken: "purple", AddedAt: ts},
			{SessionID: sid, NodeID: "node_3", ColorToken: "cyan", AddedAt: ts},
		}
		if i == 0 {
			// Leave sess_bulk_00 with only node_1 so node_id=node_3 filters it out.
			bindings = bindings[:1]
		}
		if err := env.store.Sessions().ReplaceNodes(ctx, sid, bindings); err != nil {
			t.Fatalf("bind nodes %s: %v", sid, err)
		}
	}

	// Trigger one real in-memory pending approval on sess_bulk_38 to test has_pending_approvals.
	env.llm.mu.Lock()
	env.llm.handler = func(_ context.Context, _ ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		return &ai.ChatResponse{
			Content: "need reload",
			ToolCalls: []ai.ToolCall{{
				ID:   "call_l2_1",
				Type: "function",
				Function: ai.FunctionCall{
					Name:      ai.ExecuteCommandToolName,
					Arguments: `{"node_id":"node_1","command":"systemctl reload nginx","reason":"reload"}`,
				},
			}},
			FinishReason: "tool_calls",
		}, nil
	}
	env.llm.mu.Unlock()
	env.dispatcher.SetOnline("node_1")
	postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/sess_bulk_38/messages", token, map[string]any{
		"content": "please reload nginx",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post message status=%d body=%s", postResp.StatusCode, postRaw)
	}
	// Wait briefly until the L2 pending approval appears in orchestrator.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(env.orch.ListPendingApprovals("sess_bulk_38")) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(env.orch.ListPendingApprovals("sess_bulk_38")) == 0 {
		t.Fatalf("expected pending approval on sess_bulk_38")
	}

	// Now seed a default LLM provider so list hydration exercises batched provider resolution.
	if err := env.store.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:              "prov_default",
		Name:            "Default LLM",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.com/v1",
		ModelID:         "gpt-4o",
		IsDefault:       true,
		ExtraConfigJSON: "{}",
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}

	// T-07: Reset counters and list 40 sessions -> assert O(1) batched queries (0 per-session N+1 calls!).
	cs.resetCounts()
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/sessions?limit=40&offset=0", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions status=%d body=%s", resp.StatusCode, raw)
	}
	var listRes api.SessionListResponse
	if err := json.Unmarshal(raw, &listRes); err != nil {
		t.Fatalf("unmarshal list response: %v", err)
	}
	if listRes.Total != 40 || len(listRes.Sessions) != 40 || listRes.HasMore {
		t.Fatalf("unexpected pagination: total=%d len=%d has_more=%v", listRes.Total, len(listRes.Sessions), listRes.HasMore)
	}
	if cs.sessions.listNodesCalls.Load() != 0 || cs.nodes.getByIDCalls.Load() != 0 || cs.providers.getByIDCalls.Load() != 0 || cs.providers.getDefaultCalls.Load() != 0 {
		t.Fatalf("N+1 regression detected: listNodes=%d nodeGetByID=%d provGetByID=%d provDefault=%d",
			cs.sessions.listNodesCalls.Load(), cs.nodes.getByIDCalls.Load(), cs.providers.getByIDCalls.Load(), cs.providers.getDefaultCalls.Load())
	}
	if cs.sessions.listFilteredCalls.Load() != 1 || cs.sessions.listNodesBatchCalls.Load() != 1 || cs.nodes.listByIDsCalls.Load() != 1 || cs.providers.listCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 call per batch repo, got filtered=%d nodesBatch=%d nodesByIDs=%d provList=%d",
			cs.sessions.listFilteredCalls.Load(), cs.sessions.listNodesBatchCalls.Load(), cs.nodes.listByIDsCalls.Load(), cs.providers.listCalls.Load())
	}

	// Verify single-session GET /sessions/{id} matches list item fields.
	detailResp, detailRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/sess_bulk_39", token, nil)
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions/sess_bulk_39 status=%d", detailResp.StatusCode)
	}
	var detail api.SessionDetailResponse
	_ = json.Unmarshal(detailRaw, &detail)
	var listed39 *api.SessionResponse
	for i := range listRes.Sessions {
		if listRes.Sessions[i].ID == "sess_bulk_39" {
			listed39 = &listRes.Sessions[i]
			break
		}
	}
	if listed39 == nil || listed39.PromptFrozen != detail.Session.PromptFrozen || len(listed39.Nodes) != len(detail.Session.Nodes) {
		t.Fatalf("listed session diverges from detail: listed=%+v detail=%+v", listed39, detail.Session)
	}

	// T-06: Filters (title escaping, node_id, from/to, has_pending_approvals, pagination).
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions?q="+url.QueryEscape("100% failed_check"), token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("title filter status=%d body=%s", resp.StatusCode, raw)
	}
	var qRes api.SessionListResponse
	_ = json.Unmarshal(raw, &qRes)
	if qRes.Total != 1 || len(qRes.Sessions) != 1 || qRes.Sessions[0].ID != "sess_bulk_39" {
		t.Fatalf("title filter got %+v", qRes)
	}

	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions?node_id=node_3&limit=10&offset=0", token, nil)
	_ = json.Unmarshal(raw, &qRes)
	if qRes.Total != 39 || len(qRes.Sessions) != 10 || !qRes.HasMore {
		t.Fatalf("node_id pagination got total=%d len=%d has_more=%v", qRes.Total, len(qRes.Sessions), qRes.HasMore)
	}

	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions?has_pending_approvals=true", token, nil)
	_ = json.Unmarshal(raw, &qRes)
	if qRes.Total != 1 || len(qRes.Sessions) != 1 || qRes.Sessions[0].ID != "sess_bulk_38" || qRes.Sessions[0].PendingApprovalsCount != 1 {
		t.Fatalf("has_pending_approvals=true got %+v", qRes)
	}

	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions?has_pending_approvals=false", token, nil)
	_ = json.Unmarshal(raw, &qRes)
	if qRes.Total != 39 {
		t.Fatalf("has_pending_approvals=false total=%d, want 39", qRes.Total)
	}

	// Time range via Unix ms & RFC3339
	fromMS := base.Add(35 * time.Minute).UnixMilli()
	toRFC := base.Add(37 * time.Minute).Format(time.RFC3339)
	resp, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/sessions?from=%d&to=%s", fromMS, url.QueryEscape(toRFC)), token, nil)
	_ = json.Unmarshal(raw, &qRes)
	if qRes.Total != 3 {
		t.Fatalf("time range total=%d, want 3 (35,36,37)", qRes.Total)
	}

	// Abort pending run cleanly before test teardown.
	_ = env.orch.AbortSession(ctx, "sess_bulk_38")
}

func TestSearchSessionsEndpointValidationAndResponses(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("Str0ngPass!23")
	ctx := context.Background()
	now := env.clock.Now()

	// Unauthenticated request -> 401
	unauthResp, _ := env.doJSON(http.MethodGet, "/api/v1/sessions/search?q=test", "", nil)
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d, want 401", unauthResp.StatusCode)
	}

	// Validation error matrix (T-08)
	badCases := []struct {
		query    string
		wantCode string
	}{
		{"", "empty_query"},
		{"q=" + url.QueryEscape("   "), "empty_query"},
		{"q=" + url.QueryEscape(strings.Repeat("a", 201)), "query_too_long"},
		{"q=" + url.QueryEscape("t1 t2 t3 t4 t5 t6 t7 t8 t9"), "too_many_terms"},
		{"q=ok&limit=0", "invalid_limit"},
		{"q=ok&offset=-1", "invalid_offset"},
		{"q=ok&hits_per_session=0", "invalid_hits_per_session"},
		{"q=ok&sort=invalid", "invalid_sort"},
		{"q=ok&include_output=yes", "invalid_boolean"},
		{"q=ok&include_commands=1", "invalid_boolean"},
		{"q=ok&from=not-a-time", "invalid_from"},
		{"q=ok&to=not-a-time", "invalid_to"},
		{"q=ok&from=2026-12-20T00:00:00Z&to=2026-12-10T00:00:00Z", "invalid_time_range"},
	}
	for _, tc := range badCases {
		resp, raw := env.doJSON(http.MethodGet, "/api/v1/sessions/search?"+tc.query, token, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("query %q status=%d, want 400 (body=%s)", tc.query, resp.StatusCode, raw)
		}
		var errBody struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		_ = json.Unmarshal(raw, &errBody)
		if errBody.Code != tc.wantCode {
			t.Fatalf("query %q code=%q, want %q (body=%s)", tc.query, errBody.Code, tc.wantCode, raw)
		}
	}

	// Invalid boolean on /sessions list as well
	badListResp, badListRaw := env.doJSON(http.MethodGet, "/api/v1/sessions?has_pending_approvals=1", token, nil)
	if badListResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(badListRaw), "invalid_boolean") {
		t.Fatalf("expected 400 invalid_boolean on /sessions, got %d %s", badListResp.StatusCode, badListRaw)
	}

	// Seed rich searchable data
	_ = env.store.Nodes().Create(ctx, &store.Node{ID: "node_db", Name: "db-primary", SecretHash: "h", Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect, CreatedAt: now})
	_ = env.store.Sessions().Create(ctx, &store.Session{ID: "sess_s1", Title: "数据库 5432 故障", TitleSource: store.SessionTitleSourceManual, CreatedAt: now, UpdatedAt: now})
	_ = env.store.Sessions().ReplaceNodes(ctx, "sess_s1", []*store.SessionNode{{SessionID: "sess_s1", NodeID: "node_db", ColorToken: "purple", AddedAt: now}})
	_ = env.store.Messages().Create(ctx, &store.Message{ID: "msg_u1", SessionID: "sess_s1", Role: store.RoleUser, Content: "排查 pg_hba.conf 拒绝连接 <script>alert(1)</script>", CreatedAt: now})
	_ = env.store.Messages().Create(ctx, &store.Message{ID: "msg_sys", SessionID: "sess_s1", Role: store.RoleSystem, Content: "— pg_hba.conf 系统分割线 —", CreatedAt: now})
	_ = env.store.CommandExecutions().Create(ctx, &store.CommandExecution{
		ID:              "exec_pg",
		SessionID:       "sess_s1",
		NodeID:          "node_db",
		OriginalCommand: "cat /etc/postgresql/pg_hba.conf",
		FinalCommand:    "grep hostssl /etc/postgresql/pg_hba.conf",
		RiskLevel:       store.RiskLevelL1,
		TriggerType:     store.TriggerModified,
		Status:          "completed",
		OutputText:      "\x1b[31mFATAL\x1b[0m: no pg_hba.conf entry for 10.0.0.10",
		CreatedAt:       now,
	})

	// 1. Default search (commands=false, output=false): hits only user message (excludes system, command, output).
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/sessions/search?q=pg_hba.conf&limit=999", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search status=%d body=%s", resp.StatusCode, raw)
	}
	var res api.SessionSearchResponse
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal search response: %v", err)
	}
	if res.Limit != 50 {
		t.Fatalf("limit=%d, want clamped 50", res.Limit)
	}
	if res.TotalSessions != 1 || res.TotalHits != 1 || len(res.Items) != 1 || len(res.Items[0].Matches) != 1 {
		t.Fatalf("default search expected 1 user hit, got %+v", res)
	}
	hit0 := res.Items[0].Matches[0]
	if hit0.MatchType != store.SearchMatchUser || hit0.MessageID == nil || *hit0.MessageID != "msg_u1" || hit0.ExecutionID != nil {
		t.Fatalf("unexpected hit0: %+v", hit0)
	}
	if !strings.Contains(hit0.Snippet, "<script>alert(1)</script>") {
		t.Fatalf("expected literal text in snippet segments, got %q", hit0.Snippet)
	}

	// 2. With include_commands=true & include_output=true: returns user + command + output (3 hits), node_name resolved, ANSI stripped.
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/search?q=pg_hba.conf&include_commands=true&include_output=true&hits_per_session=10", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("full search status=%d body=%s", resp.StatusCode, raw)
	}
	_ = json.Unmarshal(raw, &res)
	if res.TotalHits != 3 || len(res.Items[0].Matches) != 3 {
		t.Fatalf("full search expected 3 hits (user+command+output), got %d (%+v)", res.TotalHits, res.Items)
	}
	var sawCmd, sawOut bool
	for _, h := range res.Items[0].Matches {
		if h.MatchType == store.SearchMatchCommand {
			sawCmd = true
			if h.ExecutionID == nil || *h.ExecutionID != "exec_pg" || h.NodeName != "db-primary" || h.CommandField != "both" {
				t.Fatalf("unexpected command hit: %+v", h)
			}
		}
		if h.MatchType == store.SearchMatchOutput {
			sawOut = true
			if h.ExecutionID == nil || *h.ExecutionID != "exec_pg" || strings.Contains(h.Snippet, "\x1b") {
				t.Fatalf("unexpected output hit: %+v", h)
			}
		}
	}
	if !sawCmd || !sawOut {
		t.Fatalf("expected both command and output hits, sawCmd=%v sawOut=%v", sawCmd, sawOut)
	}

	// 3. 2-char CJK query ("数据") works via LIKE fallback.
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/search?q="+url.QueryEscape("数据"), token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("2-char CJK status=%d body=%s", resp.StatusCode, raw)
	}
	_ = json.Unmarshal(raw, &res)
	if res.TotalHits != 1 || res.Items[0].Matches[0].MatchType != store.SearchMatchTitle {
		t.Fatalf("2-char CJK hit = %+v", res)
	}
}
