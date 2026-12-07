package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestSessionCacheAffinityAPIAndRotate(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("TestPass!2026")
	ctx := context.Background()

	// Seed two providers:
	// 1. Direct Claude (supports_affinity_routing = false)
	// 2. Official OpenAI (supports_affinity_routing = true)
	claudeProv := &store.LLMProvider{
		ID:              "prov-claude-direct",
		Name:            "Claude Direct",
		ProviderType:    store.ProviderTypeClaude,
		WireAPI:         store.WireAPIAnthropicMessages,
		AuthType:        store.AuthTypeAPIKey,
		BaseURL:         "https://api.anthropic.com",
		ModelID:         "claude-sonnet-4-5",
		ExtraConfigJSON: `{"cache_ttl":"1h"}`,
		IsDefault:       false,
	}
	openaiProv := &store.LLMProvider{
		ID:              "prov-openai-official",
		Name:            "OpenAI Official",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeAPIKey,
		BaseURL:         "https://api.openai.com/v1",
		ModelID:         "gpt-4o",
		ExtraConfigJSON: `{}`,
		IsDefault:       true,
	}
	if err := env.store.LLMProviders().Create(ctx, claudeProv); err != nil {
		t.Fatalf("create claude provider: %v", err)
	}
	if err := env.store.LLMProviders().Create(ctx, openaiProv); err != nil {
		t.Fatalf("create openai provider: %v", err)
	}

	// Create session bound to direct Claude first.
	resp, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":           "Cache Affinity Test",
		"llm_provider_id": claudeProv.ID,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sess api.SessionResponse
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode created session: %v", err)
	}
	if sess.SupportsAffinityRouting {
		t.Fatalf("expected direct Claude supports_affinity_routing=false, got true")
	}
	if sess.AffinityEpoch != 0 {
		t.Fatalf("expected initial affinity_epoch=0, got %d", sess.AffinityEpoch)
	}
	if !strings.HasSuffix(sess.AffinityKey, "-e0") {
		t.Fatalf("expected affinity_key ending with -e0, got %q", sess.AffinityKey)
	}
	if sess.ContextBudget == nil || sess.ContextBudget.ContextWindow <= 0 {
		t.Fatalf("expected positive context_budget, got %+v", sess.ContextBudget)
	}

	// Rotate on direct Claude must return 400 Bad Request.
	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/affinity/rotate", token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on direct Claude rotate, got %d body=%s", resp.StatusCode, string(raw))
	}

	// Switch session provider to OpenAI Official.
	resp, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID, token, map[string]any{
		"llm_provider_id": openaiProv.ID,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update session provider failed: %d body=%s", resp.StatusCode, string(raw))
	}
	var updated api.SessionResponse
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatalf("decode updated session: %v", err)
	}
	if !updated.SupportsAffinityRouting {
		t.Fatalf("expected official OpenAI supports_affinity_routing=true, got false")
	}

	// Rotate on OpenAI Official must return 200 OK and bump epoch to 1.
	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/affinity/rotate", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on OpenAI rotate, got %d body=%s", resp.StatusCode, string(raw))
	}
	var rotated struct {
		SessionID     string `json:"session_id"`
		AffinityEpoch int    `json:"affinity_epoch"`
		AffinityKey   string `json:"affinity_key"`
		Reason        string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &rotated); err != nil {
		t.Fatalf("decode rotate response: %v", err)
	}
	if rotated.SessionID != sess.ID {
		t.Fatalf("expected session_id=%s, got %q", sess.ID, rotated.SessionID)
	}
	if rotated.AffinityEpoch != 1 {
		t.Fatalf("expected affinity_epoch=1, got %d", rotated.AffinityEpoch)
	}
	if !strings.HasSuffix(rotated.AffinityKey, "-e1") {
		t.Fatalf("expected affinity_key ending with -e1, got %q", rotated.AffinityKey)
	}
	if rotated.Reason != "manual_rotate" {
		t.Fatalf("expected reason=manual_rotate, got %q", rotated.Reason)
	}

	// Verify GET /api/v1/sessions/{id} reflects updated epoch and cache_stats.
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID, token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get session after rotate failed: %d body=%s", resp.StatusCode, string(raw))
	}
	var detail api.SessionDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	if detail.Session.AffinityEpoch != 1 {
		t.Fatalf("expected persisted affinity_epoch=1, got %d", detail.Session.AffinityEpoch)
	}
	if detail.Session.CacheStats.LastEpochBumpReason != "manual_rotate" {
		t.Fatalf("expected cache_stats.last_epoch_bump_reason=manual_rotate, got %+v", detail.Session.CacheStats)
	}

	// While session is running, rotate must return 409 Conflict.
	t.Run("running_session_returns_409", func(t *testing.T) {
		runEnv := newTestEnv(t)
		runToken, _ := runEnv.setupAndLogin("TestPass!2026")

		rResp, rRaw := runEnv.doJSON(http.MethodPost, "/api/v1/sessions", runToken, map[string]any{
			"title": "Running Session",
		})
		if rResp.StatusCode != http.StatusCreated {
			t.Fatalf("create running session failed: %d body=%s", rResp.StatusCode, string(rRaw))
		}
		var runSess api.SessionResponse
		if err := json.Unmarshal(rRaw, &runSess); err != nil {
			t.Fatalf("decode running session: %v", err)
		}

		started := make(chan struct{})
		release := make(chan struct{})
		runEnv.llm.mu.Lock()
		runEnv.llm.handler = func(ctx context.Context, _ ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &ai.ChatResponse{Content: "done", FinishReason: "stop"}, nil
		}
		runEnv.llm.mu.Unlock()

		rResp, rRaw = runEnv.doJSON(http.MethodPost, "/api/v1/sessions/"+runSess.ID+"/messages", runToken, map[string]any{
			"content": "check server load",
		})
		if rResp.StatusCode != http.StatusAccepted {
			t.Fatalf("expected 202 on send message, got %d body=%s", rResp.StatusCode, string(rRaw))
		}

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for orchestrator turn to start")
		}

		rResp, rRaw = runEnv.doJSON(http.MethodPost, "/api/v1/sessions/"+runSess.ID+"/affinity/rotate", runToken, nil)
		close(release)
		if rResp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 while session running, got %d body=%s", rResp.StatusCode, string(rRaw))
		}
	})
}

func TestSessionNodeAddRemoveSingleDeltaAndMetaSync(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("TestPass!2026")
	ctx := context.Background()

	// Seed two nodes.
	n1 := &store.Node{
		ID:          "node-alpha",
		Name:        "alpha-01",
		SecretHash:  "hash-alpha",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		InternalIP:  "10.0.0.1",
		OSInfo:      "Ubuntu 24.04",
		TagsJSON:    `["web"]`,
	}
	n2 := &store.Node{
		ID:          "node-beta",
		Name:        "beta-02",
		SecretHash:  "hash-beta",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		InternalIP:  "10.0.0.2",
		OSInfo:      "Debian 12",
		TagsJSON:    `["db"]`,
		NodeContext: "Postgres primary",
	}
	if err := env.store.Nodes().Create(ctx, n1); err != nil {
		t.Fatalf("create n1: %v", err)
	}
	if err := env.store.Nodes().Create(ctx, n2); err != nil {
		t.Fatalf("create n2: %v", err)
	}

	// Create session bound to n1.
	resp, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "Node Delta Test",
		"node_ids": []string{n1.ID},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d body=%s", resp.StatusCode, string(raw))
	}
	var created api.SessionResponse
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode created session: %v", err)
	}
	sid := created.ID

	// Freeze initial snapshot meta as if first turn already happened.
	initialMeta := ai.PromptSnapshotMeta{
		Version: 1,
		KnownNodes: map[string]string{
			n1.ID: "initial-hash-alpha",
		},
	}
	metaJSON := ai.MarshalPromptSnapshotMeta(initialMeta)
	if err := env.store.Sessions().FreezePromptSnapshot(ctx, sid, "frozen-prefix", metaJSON, env.clock.Now()); err != nil {
		t.Fatalf("freeze snapshot: %v", err)
	}

	// Add n2 via API -> should write exactly ONE system message with structured blocks_json and update snapshot meta.
	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/nodes", token, map[string]any{
		"node_ids": []string{n2.ID},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add node failed: %d body=%s", resp.StatusCode, string(raw))
	}

	msgs, err := env.store.Messages().ListBySession(ctx, sid)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 system message after add node, got %d", len(msgs))
	}
	if msgs[0].Role != store.RoleSystem {
		t.Fatalf("expected system role, got %q", msgs[0].Role)
	}
	if !strings.Contains(msgs[0].BlocksJSON, "beta-02") || !strings.Contains(msgs[0].BlocksJSON, "Postgres primary") {
		t.Fatalf("expected blocks_json to contain structured node delta card, got %s", msgs[0].BlocksJSON)
	}

	dbSess, err := env.store.Sessions().GetByID(ctx, sid)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if dbSess.SystemPromptSnapshot != "frozen-prefix" {
		t.Fatalf("frozen system_prompt_snapshot must not be mutated on node add")
	}
	parsedMeta := ai.ParsePromptSnapshotMeta(dbSess.PromptSnapshotMetaJSON)
	if len(parsedMeta.KnownNodes) != 2 || parsedMeta.KnownNodes[n2.ID] == "" {
		t.Fatalf("expected snapshot meta synced with n2, got %+v", parsedMeta)
	}

	// Remove n2 via API -> should append one more system message and sync meta back to [n1].
	resp, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+sid+"/nodes/"+n2.ID, token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("remove node failed: %d body=%s", resp.StatusCode, string(raw))
	}
	msgs, err = env.store.Messages().ListBySession(ctx, sid)
	if err != nil {
		t.Fatalf("list messages after remove: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 system messages after add+remove, got %d", len(msgs))
	}
	if !strings.Contains(msgs[1].BlocksJSON, "beta-02") {
		t.Fatalf("expected remove delta in blocks_json, got %s", msgs[1].BlocksJSON)
	}
	dbSess, _ = env.store.Sessions().GetByID(ctx, sid)
	parsedMeta = ai.ParsePromptSnapshotMeta(dbSess.PromptSnapshotMetaJSON)
	if len(parsedMeta.KnownNodes) != 1 || parsedMeta.KnownNodes[n1.ID] == "" {
		t.Fatalf("expected snapshot meta synced back to [n1], got %+v", parsedMeta)
	}
}

func TestSessionCompactAPIAndSettingsWarmingToggle(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("TestPass!2026")
	ctx := context.Background()

	// 1. Settings warming toggle: default false, strict whitelist validation, persist true/false.
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/settings failed: %d %s", resp.StatusCode, string(raw))
	}
	var overview api.SettingsOverviewResponse
	if err := json.Unmarshal(raw, &overview); err != nil {
		t.Fatalf("decode settings overview: %v", err)
	}
	if overview.ApprovalCacheWarmingEnabled {
		t.Fatalf("expected approval_cache_warming_enabled default false, got true")
	}

	// Reject unknown fields (strict whitelist).
	resp, _ = env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"approval_cache_warming_enabled": true,
		"unknown_extra_field":            "blocked",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown settings field, got %d", resp.StatusCode)
	}

	// Reject empty/missing field.
	resp, _ = env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing approval_cache_warming_enabled, got %d", resp.StatusCode)
	}

	// Enable toggle -> 200 OK & persisted.
	resp, raw = env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"approval_cache_warming_enabled": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/settings enable failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	_ = json.Unmarshal(raw, &overview)
	if !overview.ApprovalCacheWarmingEnabled {
		t.Fatalf("expected persisted approval_cache_warming_enabled=true")
	}

	// Disable toggle -> 200 OK & persisted.
	resp, raw = env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"approval_cache_warming_enabled": false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/settings disable failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	_ = json.Unmarshal(raw, &overview)
	if overview.ApprovalCacheWarmingEnabled {
		t.Fatalf("expected persisted approval_cache_warming_enabled=false")
	}

	// 2. POST /api/v1/sessions/{id}/compact: insufficient history -> 400 Bad Request.
	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title": "Compact API Test",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", resp.StatusCode, string(raw))
	}
	var created api.SessionResponse
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	sid := created.ID

	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/compact", token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty session compact, got %d body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "上下文不足") && !strings.Contains(string(raw), "归档切点") {
		t.Fatalf("expected clear Chinese message on 400 compact, got %s", string(raw))
	}

	// 3. Seed sufficient conversation history -> compact returns 200 OK with rollup_state & preserves history.
	base := env.clock.Now()
	for i := 0; i < 6; i++ {
		role := store.RoleUser
		if i%2 == 1 {
			role = store.RoleAssistant
		}
		if err := env.store.Messages().Create(ctx, &store.Message{
			ID:        "msg_cmp_" + string(rune('a'+i)),
			SessionID: sid,
			Role:      role,
			Content:   "排障历史记录内容 " + strings.Repeat("x", 600),
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("seed message %d: %v", i, err)
		}
	}

	env.llm.mu.Lock()
	env.llm.handler = func(ctx context.Context, _ ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		return &ai.ChatResponse{
			Content:      "## 1. 排查目标与故障现象\nAPI 测试摘要\n## 2. 当前作用域节点与拓扑状态\n无\n## 3. 已确认事实与关键证据\n测试通过\n## 4. 已执行的变更操作（L2/L3）与结果\n无\n## 5. 已排除的假设\n无\n## 6. 待办排查/修复下一步\n继续观察",
			FinishReason: "stop",
		}, nil
	}
	env.llm.mu.Unlock()

	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/compact", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on manual compact, got %d body=%s", resp.StatusCode, string(raw))
	}
	var compactResp struct {
		SessionID       string              `json:"session_id"`
		AnchorMessageID string              `json:"anchor_message_id"`
		SummaryText     string              `json:"summary_text"`
		RollupCount     int                 `json:"rollup_count"`
		Session         api.SessionResponse `json:"session"`
	}
	if err := json.Unmarshal(raw, &compactResp); err != nil {
		t.Fatalf("decode compact response: %v", err)
	}
	if compactResp.SessionID != sid || compactResp.AnchorMessageID == "" || compactResp.RollupCount != 1 {
		t.Fatalf("unexpected compact response: %+v", compactResp)
	}
	if !strings.Contains(compactResp.SummaryText, "API 测试摘要") {
		t.Fatalf("unexpected summary text: %q", compactResp.SummaryText)
	}
	if compactResp.Session.RollupState == nil || compactResp.Session.RollupState.AnchorMessageID != compactResp.AnchorMessageID || compactResp.Session.RollupState.RollupCount != 1 {
		t.Fatalf("expected session.rollup_state synced, got %+v", compactResp.Session.RollupState)
	}
	if compactResp.Session.ContextBudget == nil || !compactResp.Session.ContextBudget.HasRollup {
		t.Fatalf("expected context_budget.has_rollup=true, got %+v", compactResp.Session.ContextBudget)
	}

	// Verify GET /api/v1/sessions/{id} returns rollup_state and preserves all 6 historical messages untouched.
	resp, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+sid, token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET session after compact failed: %d %s", resp.StatusCode, string(raw))
	}
	var detail api.SessionDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	if len(detail.Messages) != 6 {
		t.Fatalf("expected all 6 original messages preserved non-destructively, got %d", len(detail.Messages))
	}
	if detail.Session.RollupState == nil || detail.Session.RollupState.RollupCount != 1 {
		t.Fatalf("GET session missing rollup_state: %+v", detail.Session.RollupState)
	}

	// 4. Running session -> compact returns 409 Conflict.
	started := make(chan struct{})
	release := make(chan struct{})
	env.llm.mu.Lock()
	env.llm.handler = func(ctx context.Context, _ ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &ai.ChatResponse{Content: "done", FinishReason: "stop"}, nil
	}
	env.llm.mu.Unlock()

	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/messages", token, map[string]any{
		"content": "trigger running turn",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on send message, got %d %s", resp.StatusCode, string(raw))
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for running turn")
	}

	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sid+"/compact", token, nil)
	close(release)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict while session running, got %d body=%s", resp.StatusCode, string(raw))
	}
}
