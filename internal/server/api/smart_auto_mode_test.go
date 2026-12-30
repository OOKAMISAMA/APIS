package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func seedOnlineNode(t *testing.T, env *testEnv, nodeID, name string) {
	t.Helper()
	if err := env.store.Nodes().Create(context.Background(), &store.Node{
		ID:         nodeID,
		Name:       name,
		SecretHash: store.HashNodeSecret("secret_" + nodeID),
		Status:     store.NodeStatusOnline,
		OSName:     "Ubuntu 24.04",
		Arch:       "amd64",
	}); err != nil {
		t.Fatalf("seed node %s: %v", nodeID, err)
	}
	env.dispatcher.SetOnline(nodeID)
}

func waitForPendingCount(t *testing.T, orch *ai.Orchestrator, sessionID string, want int) []ai.PendingApproval {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		list := orch.ListPendingApprovals(sessionID)
		if len(list) == want {
			return list
		}
		time.Sleep(15 * time.Millisecond)
	}
	got := orch.ListPendingApprovals(sessionID)
	t.Fatalf("timed out waiting for %d pending approvals in session %s; got %d (%+v)", want, sessionID, len(got), got)
	return nil
}

func TestSmartAutoMode_ToggleEndpoint_LevelsServerTimeAndReconcile(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SmartAutoPass!2026")
	seedOnlineNode(t, env, "node_auto_1", "web-01")
	seedOnlineNode(t, env, "node_auto_2", "web-02")

	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "Smart Auto Toggle Test",
		"node_ids": []string{"node_auto_1", "node_auto_2"},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", createResp.StatusCode, createRaw)
	}
	var created api.SessionResponse
	if err := json.Unmarshal(createRaw, &created); err != nil {
		t.Fatalf("decode created session: %v", err)
	}
	if created.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("initial session auto_mode_level = %q, want %q", created.AutoModeLevel, store.AutoModeLevelSmartReadonly)
	}

	// 1. Omitting level defaults to smart_readonly (backward compatibility).
	resp, raw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/auto-mode", token, map[string]any{
		"enabled":          true,
		"duration_minutes": 15,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable auto mode (default level) failed: %d %s", resp.StatusCode, raw)
	}
	var onDefault struct {
		SessionID              string              `json:"session_id"`
		Enabled                bool                `json:"enabled"`
		AutoModeUntil          *time.Time          `json:"auto_mode_until"`
		AutoModeLevel          store.AutoModeLevel `json:"auto_mode_level"`
		ServerTime             string              `json:"server_time"`
		ReconciledPendingCount int                 `json:"reconciled_pending_count"`
	}
	if err := json.Unmarshal(raw, &onDefault); err != nil {
		t.Fatalf("decode auto-mode on response: %v (%s)", err, raw)
	}
	if onDefault.SessionID != created.ID || !onDefault.Enabled || onDefault.AutoModeUntil == nil {
		t.Fatalf("unexpected onDefault response: %+v", onDefault)
	}
	if onDefault.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("default auto_mode_level = %q, want %q", onDefault.AutoModeLevel, store.AutoModeLevelSmartReadonly)
	}
	if onDefault.ReconciledPendingCount != 0 {
		t.Fatalf("reconciled_pending_count = %d, want 0", onDefault.ReconciledPendingCount)
	}
	parsedServerTime, err := time.Parse(time.RFC3339Nano, onDefault.ServerTime)
	if err != nil || parsedServerTime.Location() != time.UTC && !strings.HasSuffix(onDefault.ServerTime, "Z") {
		t.Fatalf("invalid UTC RFC3339 server_time=%q err=%v", onDefault.ServerTime, err)
	}

	// 2. Explicit level=smart_ops persists and returns smart_ops.
	resp, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/auto-mode", token, map[string]any{
		"enabled":          true,
		"duration_minutes": 30,
		"level":            "smart_ops",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable smart_ops failed: %d %s", resp.StatusCode, raw)
	}
	var onOps map[string]any
	_ = json.Unmarshal(raw, &onOps)
	if onOps["auto_mode_level"] != string(store.AutoModeLevelSmartOps) {
		t.Fatalf("smart_ops response level = %v, want smart_ops (%s)", onOps["auto_mode_level"], raw)
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(onOps["server_time"])); err != nil {
		t.Fatalf("invalid server_time on smart_ops: %v", onOps["server_time"])
	}

	// 3. Invalid level -> 400 Bad Request; duration > 240 -> 400 Bad Request.
	for _, tc := range []map[string]any{
		{"enabled": true, "duration_minutes": 15, "level": "invalid_tier"},
		{"enabled": false, "level": "god_mode"},
		{"enabled": true, "duration_minutes": 241, "level": "smart_ops"},
	} {
		badResp, badRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/auto-mode", token, tc)
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload %+v status = %d, want 400 (body: %s)", tc, badResp.StatusCode, badRaw)
		}
	}

	// 4. Disable auto mode explicitly preserves auto_mode_until=null, enabled=false,
	// auto_mode_level="smart_readonly", reconciled_pending_count=0, and valid UTC RFC3339 server_time.
	offResp, offRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/auto-mode", token, map[string]any{
		"enabled": false,
	})
	if offResp.StatusCode != http.StatusOK {
		t.Fatalf("disable auto mode failed: %d %s", offResp.StatusCode, offRaw)
	}
	var offRawMap map[string]json.RawMessage
	if err := json.Unmarshal(offRaw, &offRawMap); err != nil {
		t.Fatalf("decode disable raw map: %v", err)
	}
	for _, requiredKey := range []string{
		"session_id",
		"enabled",
		"auto_mode_until",
		"auto_mode_level",
		"server_time",
		"reconciled_pending_count",
	} {
		if _, ok := offRawMap[requiredKey]; !ok {
			t.Fatalf("disable response missing required key %q: %s", requiredKey, offRaw)
		}
	}
	if strings.TrimSpace(string(offRawMap["auto_mode_until"])) != "null" {
		t.Fatalf("disable auto_mode_until = %s, want null", offRawMap["auto_mode_until"])
	}
	if strings.TrimSpace(string(offRawMap["enabled"])) != "false" {
		t.Fatalf("disable enabled = %s, want false", offRawMap["enabled"])
	}
	if strings.TrimSpace(string(offRawMap["auto_mode_level"])) != `"smart_readonly"` {
		t.Fatalf("disable auto_mode_level = %s, want smart_readonly", offRawMap["auto_mode_level"])
	}
	if strings.TrimSpace(string(offRawMap["reconciled_pending_count"])) != "0" {
		t.Fatalf("disable reconciled_pending_count = %s, want 0", offRawMap["reconciled_pending_count"])
	}
	var offServerTime string
	if err := json.Unmarshal(offRawMap["server_time"], &offServerTime); err != nil {
		t.Fatalf("decode disable server_time: %v", err)
	}
	if _, err := time.Parse(time.RFC3339Nano, offServerTime); err != nil || !strings.HasSuffix(offServerTime, "Z") {
		t.Fatalf("invalid disable UTC RFC3339 server_time=%q err=%v", offServerTime, err)
	}

	// 5. Reconcile existing pending approvals when enabling smart_ops:
	// L2 safe command (systemctl restart nginx) is reconciled, L3 (rm -rf /) stays pending.
	var mu sync.Mutex
	round := 0
	env.llm.handler = func(_ context.Context, _ ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		mu.Lock()
		round++
		cur := round
		mu.Unlock()
		if cur == 1 {
			return &ai.ChatResponse{
				Content: "proposing commands",
				ToolCalls: []ai.ToolCall{
					{
						ID:   "call_reconcile_l2",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"node_auto_1","command":"systemctl restart nginx","reason":"restart nginx"}`,
						},
					},
					{
						ID:   "call_reconcile_l3",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"node_auto_2","command":"rm -rf /","reason":"destructive"}`,
						},
					},
				},
			}, nil
		}
		return &ai.ChatResponse{Content: "done", FinishReason: "stop"}, nil
	}

	postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/messages", token, map[string]any{
		"content": "please restart nginx",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post message failed: %d %s", postResp.StatusCode, postRaw)
	}
	waitForPendingCount(t, env.orch, created.ID, 2)

	reconcileResp, reconcileRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/auto-mode", token, map[string]any{
		"enabled":          true,
		"duration_minutes": 15,
		"level":            "smart_ops",
	})
	if reconcileResp.StatusCode != http.StatusOK {
		t.Fatalf("reconcile enable smart_ops failed: %d %s", reconcileResp.StatusCode, reconcileRaw)
	}
	var recOut struct {
		AutoModeLevel          store.AutoModeLevel `json:"auto_mode_level"`
		ReconciledPendingCount int                 `json:"reconciled_pending_count"`
		ServerTime             string              `json:"server_time"`
	}
	if err := json.Unmarshal(reconcileRaw, &recOut); err != nil {
		t.Fatalf("decode reconcile response: %v", err)
	}
	if recOut.AutoModeLevel != store.AutoModeLevelSmartOps || recOut.ReconciledPendingCount != 1 {
		t.Fatalf("reconcile response = %+v, want level=smart_ops reconciled_pending_count=1 (raw=%s)", recOut, reconcileRaw)
	}

	// Reject remaining L3 pending so background run completes cleanly.
	remaining := waitForPendingCount(t, env.orch, created.ID, 1)
	if remaining[0].RiskLevel != guard.RiskLevelL3 {
		t.Fatalf("expected remaining pending to be L3, got %+v", remaining[0])
	}
	rejResp, rejRaw := env.doJSON(http.MethodPost, "/api/v1/approvals/"+remaining[0].TaskID, token, map[string]any{
		"action":        "reject",
		"reject_reason": "blocked by test",
	})
	if rejResp.StatusCode != http.StatusOK {
		t.Fatalf("reject remaining L3 failed: %d %s", rejResp.StatusCode, rejRaw)
	}
}

func TestSmartAutoMode_GetSessionAndList_LevelAndPendingApprovalExtendedFields(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SmartSession!2026")
	seedOnlineNode(t, env, "node_sess_1", "app-01")

	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "Pending Review Fields Test",
		"node_ids": []string{"node_sess_1"},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", createResp.StatusCode, createRaw)
	}
	var created api.SessionResponse
	_ = json.Unmarshal(createRaw, &created)

	// Enable smart_readonly auto mode.
	onResp, onRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/auto-mode", token, map[string]any{
		"enabled":          true,
		"duration_minutes": 20,
		"level":            "smart_readonly",
	})
	if onResp.StatusCode != http.StatusOK {
		t.Fatalf("enable auto mode failed: %d %s", onResp.StatusCode, onRaw)
	}

	// Main LLM proposes a gray-zone command; AutoReviewer rejects it with explicit reason + latency.
	var mu sync.Mutex
	mainRound := 0
	env.llm.handler = func(_ context.Context, req ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		if len(req.Tools) == 0 && len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "Command Safety Reviewer") {
			env.clock.Advance(42 * time.Millisecond)
			return &ai.ChatResponse{
				Model: "gpt-4o-mini-reviewer",
				Content: `{
					"decision": "require_approval",
					"is_read_only": false,
					"risk_level": "medium",
					"confidence": 0.96,
					"category": "state_mutation",
					"reason": "会修改生产目录文件，只读档位需人工确认"
				}`,
				FinishReason: "stop",
			}, nil
		}
		mu.Lock()
		mainRound++
		cur := mainRound
		mu.Unlock()
		if cur == 1 {
			return &ai.ChatResponse{
				Content: "attempting gray-zone command",
				ToolCalls: []ai.ToolCall{
					{
						ID:   "call_gray_1",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"node_sess_1","command":"touch /var/log/app/probe.tmp","reason":"probe write"}`,
						},
					},
				},
			}, nil
		}
		return &ai.ChatResponse{Content: "finished", FinishReason: "stop"}, nil
	}

	postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/messages", token, map[string]any{
		"content": "check app log directory",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post message failed: %d %s", postResp.StatusCode, postRaw)
	}
	pendingList := waitForPendingCount(t, env.orch, created.ID, 1)

	// GET /api/v1/sessions/{id} must expose auto_mode_level and all 6 pending_approvals extended fields.
	detailResp, detailRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+created.ID, token, nil)
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET session detail failed: %d %s", detailResp.StatusCode, detailRaw)
	}
	var detail api.SessionDetailResponse
	if err := json.Unmarshal(detailRaw, &detail); err != nil {
		t.Fatalf("decode session detail: %v (%s)", err, detailRaw)
	}
	if detail.Session.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("detail.session.auto_mode_level = %q, want smart_readonly", detail.Session.AutoModeLevel)
	}
	if len(detail.PendingApprovals) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(detail.PendingApprovals))
	}
	pa := detail.PendingApprovals[0]
	if !pa.AutoApproveBlocked ||
		pa.AutoApproveBlockCode != ai.BlockCodeLLMReviewRejected ||
		!strings.Contains(pa.AutoApproveBlockReason, "修改生产目录文件") ||
		pa.ReviewSource != ai.ReviewSourceLLMReviewer ||
		pa.ReviewModel != "gpt-4o-mini-reviewer" ||
		pa.ReviewLatencyMS != 42 {
		t.Fatalf("pending approval 6 extended fields mismatch: %+v (raw=%s)", pa, detailRaw)
	}

	// Verify GET /api/v1/sessions list response also exposes auto_mode_level.
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/sessions", token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET sessions list failed: %d %s", listResp.StatusCode, listRaw)
	}
	var listOut api.SessionListResponse
	if err := json.Unmarshal(listRaw, &listOut); err != nil {
		t.Fatalf("decode sessions list: %v", err)
	}
	found := false
	for _, s := range listOut.Sessions {
		if s.ID == created.ID {
			found = true
			if s.AutoModeLevel != store.AutoModeLevelSmartReadonly {
				t.Fatalf("list session auto_mode_level = %q, want smart_readonly", s.AutoModeLevel)
			}
		}
	}
	if !found {
		t.Fatalf("session %s not found in GET /api/v1/sessions", created.ID)
	}

	// Clean up pending approval so background run terminates cleanly.
	_, _ = env.doJSON(http.MethodPost, "/api/v1/approvals/"+pendingList[0].TaskID, token, map[string]any{
		"action":        "reject",
		"reject_reason": "cleanup",
	})
}

func TestSmartAutoMode_SettingsAutoReview_CRUDValidationAndFallback(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SmartSettings!2026")
	ctx := context.Background()

	enc, err := store.NewEncryptor(env.masterKey)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	encKey, err := enc.Encrypt("sk-review-test-1234567890")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Seed 4 providers covering all validation branches:
	// 1) ready API key provider
	// 2) ready AuthTypeNone local Ollama provider
	// 3) unready Codex OAuth provider (not connected)
	// 4) unready API key provider (empty APIKeyEncrypted)
	seedProviders := []*store.LLMProvider{
		{
			ID:                "llm_ready_key",
			Name:              "OpenAI Ready",
			ProviderType:      store.ProviderTypeOpenAI,
			WireAPI:           store.WireAPIOpenAIChat,
			AuthType:          store.AuthTypeAPIKey,
			BaseURL:           "https://api.openai.com/v1",
			APIKeyEncrypted:   encKey,
			APIKeyBoundOrigin: "https://api.openai.com",
			ModelID:           "gpt-4o-mini",
			Temperature:       0.1,
			MaxToolSteps:      15,
			ExtraConfigJSON:   "{}",
		},
		{
			ID:              "llm_ready_none",
			Name:            "Local Ollama",
			ProviderType:    store.ProviderTypeOllamaPro,
			WireAPI:         store.WireAPIOllamaChat,
			AuthType:        store.AuthTypeNone,
			BaseURL:         "http://127.0.0.1:11434",
			ModelID:         "qwen2.5:7b",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: "{}",
		},
		{
			ID:              "llm_unready_oauth",
			Name:            "Codex Disconnected",
			ProviderType:    store.ProviderTypeCodex,
			WireAPI:         store.WireAPIOpenAIResponses,
			AuthType:        store.AuthTypeOAuthCodex,
			BaseURL:         "https://chatgpt.com/backend-api/codex",
			ModelID:         "gpt-5-codex",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: "{}",
		},
		{
			ID:              "llm_unready_nokey",
			Name:            "Claude Missing Key",
			ProviderType:    store.ProviderTypeClaude,
			WireAPI:         store.WireAPIAnthropicMessages,
			AuthType:        store.AuthTypeAPIKey,
			BaseURL:         "https://api.anthropic.com",
			APIKeyEncrypted: "",
			ModelID:         "claude-haiku-4-5",
			Temperature:     0.1,
			MaxToolSteps:    15,
			ExtraConfigJSON: "{}",
		},
	}
	for _, p := range seedProviders {
		if err := env.store.LLMProviders().Create(ctx, p); err != nil {
			t.Fatalf("seed provider %s: %v", p.ID, err)
		}
	}

	// 1. GET /api/v1/settings returns default auto_review config.
	getResp, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/settings failed: %d %s", getResp.StatusCode, getRaw)
	}
	var overview api.SettingsOverviewResponse
	if err := json.Unmarshal(getRaw, &overview); err != nil {
		t.Fatalf("decode settings overview: %v", err)
	}
	wantDef := ai.DefaultAutoReviewConfig()
	if overview.AutoReview != wantDef {
		t.Fatalf("default auto_review = %+v, want %+v", overview.AutoReview, wantDef)
	}

	// 2. Reject invalid ranges, paired mismatch, control chars, excessive length, and unknown fields.
	badPayloads := []struct {
		name string
		body map[string]any
	}{
		{"timeout_too_low", map[string]any{"auto_review": map[string]any{"timeout_sec": 2}}},
		{"timeout_zero", map[string]any{"auto_review": map[string]any{"timeout_sec": 0}}},
		{"timeout_too_high", map[string]any{"auto_review": map[string]any{"timeout_sec": 31}}},
		{"confidence_too_low", map[string]any{"auto_review": map[string]any{"min_confidence": 0.69}}},
		{"confidence_too_high", map[string]any{"auto_review": map[string]any{"min_confidence": 1.0}}},
		{"concurrency_too_low", map[string]any{"auto_review": map[string]any{"max_concurrency": 0}}},
		{"concurrency_too_high", map[string]any{"auto_review": map[string]any{"max_concurrency": 6}}},
		{"only_provider_id", map[string]any{"auto_review": map[string]any{"provider_id": "llm_ready_key", "model_id": ""}}},
		{"only_model_id", map[string]any{"auto_review": map[string]any{"provider_id": "", "model_id": "gpt-4o-mini"}}},
		{"provider_not_found", map[string]any{"auto_review": map[string]any{"provider_id": "llm_nonexistent", "model_id": "gpt-4o-mini"}}},
		{"provider_unready_oauth", map[string]any{"auto_review": map[string]any{"provider_id": "llm_unready_oauth", "model_id": "gpt-5-codex"}}},
		{"provider_unready_nokey", map[string]any{"auto_review": map[string]any{"provider_id": "llm_unready_nokey", "model_id": "claude-haiku-4-5"}}},
		{"model_id_newline", map[string]any{"auto_review": map[string]any{"provider_id": "llm_ready_key", "model_id": "gpt-4o\nmini"}}},
		{"model_id_nul", map[string]any{"auto_review": map[string]any{"provider_id": "llm_ready_key", "model_id": "gpt-4o\x00mini"}}},
		{"model_id_too_long", map[string]any{"auto_review": map[string]any{"provider_id": "llm_ready_key", "model_id": strings.Repeat("m", 257)}}},
		{"unknown_nested_field", map[string]any{"auto_review": map[string]any{"enabled": true, "extra_field": 1}}},
	}
	for _, tc := range badPayloads {
		badResp, badRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, tc.body)
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("case %s: status = %d, want 400 (body=%s)", tc.name, badResp.StatusCode, badRaw)
		}
	}

	// 3. Valid update with ready API-key provider succeeds and returns normalized auto_review.
	putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"auto_review": map[string]any{
			"enabled":         true,
			"provider_id":     "  llm_ready_key  ",
			"model_id":        "  gpt-4o-mini  ",
			"timeout_sec":     12,
			"min_confidence":  0.90,
			"max_concurrency": 4,
		},
	})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT ready API key provider failed: %d %s", putResp.StatusCode, putRaw)
	}
	var putOut struct {
		OK         bool                `json:"ok"`
		AutoReview ai.AutoReviewConfig `json:"auto_review"`
	}
	if err := json.Unmarshal(putRaw, &putOut); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if !putOut.OK ||
		!putOut.AutoReview.Enabled ||
		putOut.AutoReview.ProviderID != "llm_ready_key" ||
		putOut.AutoReview.ModelID != "gpt-4o-mini" ||
		putOut.AutoReview.TimeoutSec != 12 ||
		putOut.AutoReview.MinConfidence != 0.90 ||
		putOut.AutoReview.MaxConcurrency != 4 {
		t.Fatalf("unexpected PUT auto_review output: %+v", putOut)
	}

	// 4. Valid update with AuthTypeNone provider (local Ollama) succeeds.
	putNoneResp, putNoneRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"auto_review": map[string]any{
			"provider_id": "llm_ready_none",
			"model_id":    "qwen2.5:7b",
		},
	})
	if putNoneResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT ready auth_type=none provider failed: %d %s", putNoneResp.StatusCode, putNoneRaw)
	}

	// 5. Clearing ONLY provider_id while model_id remains persisted must be rejected (paired check).
	partialClearResp, partialClearRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"auto_review": map[string]any{
			"provider_id": "",
		},
	})
	if partialClearResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("clearing only provider_id status = %d, want 400 (body=%s)", partialClearResp.StatusCode, partialClearRaw)
	}

	// 6. Round-trip clear: submitting provider_id="" and model_id="" falls back to primary model cleanly.
	clearResp, clearRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"auto_review": map[string]any{
			"enabled":     false,
			"provider_id": "",
			"model_id":    "",
		},
	})
	if clearResp.StatusCode != http.StatusOK {
		t.Fatalf("round-trip clear independent model failed: %d %s", clearResp.StatusCode, clearRaw)
	}
	getResp, getRaw = env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings after clear failed: %d", getResp.StatusCode)
	}
	_ = json.Unmarshal(getRaw, &overview)
	if overview.AutoReview.Enabled != false ||
		overview.AutoReview.ProviderID != "" ||
		overview.AutoReview.ModelID != "" ||
		overview.AutoReview.TimeoutSec != 12 ||
		overview.AutoReview.MinConfidence != 0.90 ||
		overview.AutoReview.MaxConcurrency != 4 {
		t.Fatalf("persisted auto_review after round-trip clear = %+v", overview.AutoReview)
	}
}

func TestSmartAutoMode_Audit_FilterLLMReviewAndProvenanceFields(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SmartAudit!2026")
	ctx := context.Background()
	seedOnlineNode(t, env, "node_aud_1", "aud-01")

	now := env.clock.Now()
	if err := env.store.Sessions().Create(ctx, &store.Session{
		ID:            "sess_aud_1",
		Title:         "Audit Provenance Session",
		AutoModeLevel: store.AutoModeLevelSmartReadonly,
		CreatedAt:     now.Add(-5 * time.Minute),
		UpdatedAt:     now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	exitZero := 0
	records := []*store.CommandExecution{
		{
			ID:              "exec_llm_rev_1",
			SessionID:       "sess_aud_1",
			NodeID:          "node_aud_1",
			OriginalCommand: "curl -sS http://127.0.0.1:8080/health",
			FinalCommand:    "curl -sS http://127.0.0.1:8080/health",
			RiskLevel:       store.RiskLevelL2,
			TriggerType:     store.TriggerAutoModeLLMReview,
			Status:          "completed",
			ExitCode:        &exitZero,
			OutputText:      `{"status":"UP"}`,
			DurationMS:      35,
			CreatedAt:       now.Add(-2 * time.Minute),
			ReviewSource:    ai.ReviewSourceLLMReviewer,
			ReviewDecision:  "allow",
			ReviewModel:     "gpt-4o-mini",
			ReviewReason:    "本地健康检查 GET 请求，无副作用",
			ReviewLatencyMS: 128,
		},
		{
			ID:              "exec_manual_1",
			SessionID:       "sess_aud_1",
			NodeID:          "node_aud_1",
			OriginalCommand: "systemctl restart nginx",
			FinalCommand:    "systemctl restart nginx",
			RiskLevel:       store.RiskLevelL2,
			TriggerType:     store.TriggerApproved,
			Status:          "completed",
			ExitCode:        &exitZero,
			DurationMS:      80,
			CreatedAt:       now.Add(-1 * time.Minute),
		},
	}
	for _, rec := range records {
		if err := env.store.CommandExecutions().Create(ctx, rec); err != nil {
			t.Fatalf("create command execution %s: %v", rec.ID, err)
		}
	}

	// 1. Filter GET /api/v1/audit by trigger_type=auto_mode_llm_review across origin=all and origin=web.
	for _, path := range []string{
		"/api/v1/audit?trigger_type=auto_mode_llm_review",
		"/api/v1/audit?origin=web&trigger_type=auto_mode_llm_review",
	} {
		resp, raw := env.doJSON(http.MethodGet, path, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", path, resp.StatusCode, raw)
		}
		var out api.AuditListResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if len(out.Items) != 1 || out.Items[0].ID != "exec_llm_rev_1" {
			t.Fatalf("GET %s items = %+v, want only exec_llm_rev_1", path, out.Items)
		}
		item := out.Items[0]
		if item.TriggerType != store.TriggerAutoModeLLMReview ||
			item.ApprovalMode != "web_auto_mode_llm_review" ||
			item.ReviewSource != ai.ReviewSourceLLMReviewer ||
			item.ReviewDecision != "allow" ||
			item.ReviewModel != "gpt-4o-mini" ||
			item.ReviewReason != "本地健康检查 GET 请求，无副作用" ||
			item.ReviewLatencyMS != 128 {
			t.Fatalf("GET %s provenance fields mismatch: %+v", path, item)
		}
	}

	// 2. GET /api/v1/audit/{id} detail exposes all 5 review provenance fields.
	detailResp, detailRaw := env.doJSON(http.MethodGet, "/api/v1/audit/exec_llm_rev_1", token, nil)
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/audit/exec_llm_rev_1 failed: %d %s", detailResp.StatusCode, detailRaw)
	}
	var detail api.CommandExecutionResponse
	if err := json.Unmarshal(detailRaw, &detail); err != nil {
		t.Fatalf("decode audit detail: %v", err)
	}
	if detail.ReviewSource != ai.ReviewSourceLLMReviewer ||
		detail.ReviewDecision != "allow" ||
		detail.ReviewModel != "gpt-4o-mini" ||
		detail.ReviewReason != "本地健康检查 GET 请求，无副作用" ||
		detail.ReviewLatencyMS != 128 {
		t.Fatalf("audit detail provenance mismatch: %+v", detail)
	}

	// 3. origin=triage must NOT match auto_mode_llm_review (P2B-01 isolation).
	triageResp, triageRaw := env.doJSON(http.MethodGet, "/api/v1/audit?origin=triage&trigger_type=auto_mode_llm_review", token, nil)
	if triageResp.StatusCode != http.StatusOK {
		t.Fatalf("GET triage audit failed: %d %s", triageResp.StatusCode, triageRaw)
	}
	var triageOut api.AuditListResponse
	_ = json.Unmarshal(triageRaw, &triageOut)
	if len(triageOut.Items) != 0 {
		t.Fatalf("expected 0 triage items for auto_mode_llm_review, got %d", len(triageOut.Items))
	}
}

func TestSmartAutoMode_Usage_AutoReviewPurposeFilteringAndAggregation(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SmartUsage!2026")
	ctx := context.Background()

	now := env.clock.Now()
	if err := env.store.Sessions().Create(ctx, &store.Session{
		ID:        "sess_usg_review",
		Title:     "Auto Review Usage Session",
		CreatedAt: now.Add(-2 * time.Hour),
		UpdatedAt: now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	if err := env.store.TokenUsage().RecordBatch(ctx, []*store.LLMUsageEvent{
		{
			ID:                  "usg_ar_1",
			CreatedAt:           now.Add(-30 * time.Minute),
			Purpose:             store.UsagePurposeAutoReview,
			SessionID:           "sess_usg_review",
			ActorType:           store.UsageActorSystem,
			ProviderID:          "llm_rev",
			ProviderName:        "OpenAI Reviewer",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o-mini",
			UncachedInputTokens: 400,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        100,
			TotalTokens:         500,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           210,
		},
		{
			ID:                  "usg_chat_1",
			CreatedAt:           now.Add(-25 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_usg_review",
			ActorType:           store.UsageActorUser,
			ProviderID:          "llm_main",
			ProviderName:        "OpenAI Main",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 1000,
			OutputTokens:        200,
			TotalTokens:         1200,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           500,
		},
		{
			ID:                  "usg_cron_1",
			CreatedAt:           now.Add(-20 * time.Minute),
			Purpose:             store.UsagePurposeCron,
			CronJobID:           "crn_1",
			ActorType:           store.UsageActorCron,
			ProviderID:          "llm_main",
			ProviderName:        "OpenAI Main",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 300,
			OutputTokens:        50,
			TotalTokens:         350,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           300,
		},
	}); err != nil {
		t.Fatalf("RecordBatch: %v", err)
	}

	// 1. GET /api/v1/usage/summary?purpose=auto_review
	sumResp, sumRaw := env.doJSON(http.MethodGet, "/api/v1/usage/summary?range=24h&purpose=auto_review", token, nil)
	if sumResp.StatusCode != http.StatusOK {
		t.Fatalf("GET usage/summary?purpose=auto_review failed: %d %s", sumResp.StatusCode, sumRaw)
	}
	var sum api.TokenUsageSummaryResponse
	if err := json.Unmarshal(sumRaw, &sum); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if sum.Totals.Requests != 1 || sum.Totals.TotalTokens != 500 ||
		len(sum.ByPurpose) != 1 || sum.ByPurpose[0].Purpose != store.UsagePurposeAutoReview {
		t.Fatalf("filtered summary mismatch: %+v", sum)
	}

	// 2. GET /api/v1/usage/summary?range=24h&origin=web includes both chat (1200) + auto_review (500) = 1700.
	webSumResp, webSumRaw := env.doJSON(http.MethodGet, "/api/v1/usage/summary?range=24h&origin=web", token, nil)
	if webSumResp.StatusCode != http.StatusOK {
		t.Fatalf("GET usage/summary?origin=web failed: %d %s", webSumResp.StatusCode, webSumRaw)
	}
	var webSum api.TokenUsageSummaryResponse
	_ = json.Unmarshal(webSumRaw, &webSum)
	if webSum.Totals.Requests != 2 || webSum.Totals.TotalTokens != 1700 {
		t.Fatalf("web origin summary mismatch: requests=%d tokens=%d (want 2, 1700)", webSum.Totals.Requests, webSum.Totals.TotalTokens)
	}

	// 3. GET /api/v1/usage/events?purpose=auto_review
	evResp, evRaw := env.doJSON(http.MethodGet, "/api/v1/usage/events?purpose=auto_review", token, nil)
	if evResp.StatusCode != http.StatusOK {
		t.Fatalf("GET usage/events?purpose=auto_review failed: %d %s", evResp.StatusCode, evRaw)
	}
	var evOut api.TokenUsageEventsResponse
	_ = json.Unmarshal(evRaw, &evOut)
	if evOut.Total != 1 || len(evOut.Items) != 1 || evOut.Items[0].Purpose != store.UsagePurposeAutoReview {
		t.Fatalf("events?purpose=auto_review mismatch: %+v", evOut)
	}

	// 4. GET /api/v1/usage/daily?purpose=auto_review
	dayStr := now.UTC().Format("2006-01-02")
	dailyResp, dailyRaw := env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/usage/daily?from=%s&to=%s&purpose=auto_review", dayStr, dayStr), token, nil)
	if dailyResp.StatusCode != http.StatusOK {
		t.Fatalf("GET usage/daily?purpose=auto_review failed: %d %s", dailyResp.StatusCode, dailyRaw)
	}
	var dailyOut api.TokenUsageDailyResponse
	_ = json.Unmarshal(dailyRaw, &dailyOut)
	if len(dailyOut.Items) != 1 || dailyOut.Items[0].TotalTokens != 500 {
		t.Fatalf("daily?purpose=auto_review mismatch: %+v", dailyOut)
	}

	// 5. GET /api/v1/usage/breakdown?group_by=attribution&origin=web includes explicit auto_review bucket.
	bdResp, bdRaw := env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/usage/breakdown?from=%s&to=%s&group_by=attribution&origin=web", dayStr, dayStr), token, nil)
	if bdResp.StatusCode != http.StatusOK {
		t.Fatalf("GET usage/breakdown attribution failed: %d %s", bdResp.StatusCode, bdRaw)
	}
	var bdOut api.TokenUsageBreakdownResponse
	_ = json.Unmarshal(bdRaw, &bdOut)
	foundAutoReview := false
	for _, it := range bdOut.Items {
		if it.Attribution == "auto_review" && it.TotalTokens == 500 && it.CallCount == 1 {
			foundAutoReview = true
		}
	}
	if !foundAutoReview {
		t.Fatalf("expected auto_review bucket in attribution breakdown, got %+v", bdOut.Items)
	}

	// 6. GET /api/v1/usage/top-sessions?purpose=auto_review
	topResp, topRaw := env.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/usage/top-sessions?from=%s&to=%s&purpose=auto_review", dayStr, dayStr), token, nil)
	if topResp.StatusCode != http.StatusOK {
		t.Fatalf("GET usage/top-sessions?purpose=auto_review failed: %d %s", topResp.StatusCode, topRaw)
	}
	var topOut api.TokenUsageTopSessionsResponse
	_ = json.Unmarshal(topRaw, &topOut)
	if len(topOut.Items) != 1 || topOut.Items[0].SessionID != "sess_usg_review" || topOut.Items[0].Origin != store.ToolUsageOriginWeb {
		t.Fatalf("top-sessions?purpose=auto_review mismatch: %+v", topOut)
	}
}

func TestSmartAutoMode_SSE_LosslessEventPassthrough(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("SmartSSE!2026")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.ts.URL+"/api/v1/events?session_id=sess_sse_auto", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}

	type sseFrame struct {
		Event string
		Data  string
	}
	framesCh := make(chan sseFrame, 16)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		var curEvent string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				framesCh <- sseFrame{
					Event: curEvent,
					Data:  strings.TrimPrefix(line, "data: "),
				}
				curEvent = ""
			}
		}
	}()

	// Wait for initial `connected` event.
	select {
	case f := <-framesCh:
		if f.Event != "connected" {
			t.Fatalf("first SSE event = %q, want connected", f.Event)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for connected SSE frame")
	}

	now := env.clock.Now().UTC()
	until := now.Add(15 * time.Minute)
	enabledTrue := true

	// Publish all 5 Smart Auto Mode SSE events with extended fields.
	env.broker.PublishAIEvent(ai.Event{
		Type:          ai.EventAutoModeChanged,
		SessionID:     "sess_sse_auto",
		Timestamp:     now,
		Enabled:       &enabledTrue,
		AutoUntil:     &until,
		AutoModeLevel: store.AutoModeLevelSmartOps,
		ServerTime:    &now,
	})
	env.broker.PublishAIEvent(ai.Event{
		Type:          ai.EventApprovalReviewing,
		SessionID:     "sess_sse_auto",
		ToolCallID:    "call_rev_1",
		NodeID:        "node_1",
		Command:       "curl -sS http://127.0.0.1:8080/health",
		AutoModeLevel: store.AutoModeLevelSmartReadonly,
		ReviewModel:   "gpt-4o-mini",
		Timestamp:     now,
	})
	env.broker.PublishAIEvent(ai.Event{
		Type:                   ai.EventApprovalRequired,
		SessionID:              "sess_sse_auto",
		TaskID:                 "task_req_1",
		NodeID:                 "node_1",
		Command:                "rm -rf /tmp/x",
		AutoApproveBlocked:     true,
		AutoApproveBlockCode:   ai.BlockCodeLLMReviewTimeout,
		AutoApproveBlockReason: "AI 审查超时（10s），已自动降级为人工审批",
		ReviewSource:           ai.ReviewSourceLLMReviewer,
		ReviewModel:            "gpt-4o-mini",
		ReviewLatencyMS:        10002,
		Approval: &ai.PendingApproval{
			TaskID:                 "task_req_1",
			SessionID:              "sess_sse_auto",
			NodeID:                 "node_1",
			Command:                "rm -rf /tmp/x",
			RiskLevel:              guard.RiskLevelL2,
			AutoApproveBlocked:     true,
			AutoApproveBlockCode:   ai.BlockCodeLLMReviewTimeout,
			AutoApproveBlockReason: "AI 审查超时（10s），已自动降级为人工审批",
			ReviewSource:           ai.ReviewSourceLLMReviewer,
			ReviewModel:            "gpt-4o-mini",
			ReviewLatencyMS:        10002,
		},
		Timestamp: now,
	})
	env.broker.PublishAIEvent(ai.Event{
		Type:            ai.EventApprovalResolved,
		SessionID:       "sess_sse_auto",
		TaskID:          "task_res_1",
		Trigger:         store.TriggerAutoModeLLMReview,
		ReviewSource:    ai.ReviewSourceLLMReviewer,
		ReviewModel:     "gpt-4o-mini",
		ReviewReason:    "只读健康检查放行",
		ReviewLatencyMS: 95,
		Timestamp:       now,
	})
	env.broker.PublishAIEvent(ai.Event{
		Type:          ai.EventAutoModeExpired,
		SessionID:     "sess_sse_auto",
		AutoModeLevel: store.AutoModeLevelSmartReadonly,
		ServerTime:    &now,
		Timestamp:     now,
	})

	received := make(map[string]map[string]any, 5)
	for len(received) < 5 {
		select {
		case f := <-framesCh:
			if f.Event == "ping" {
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal([]byte(f.Data), &payload); err != nil {
				t.Fatalf("unmarshal SSE event %q: %v (%s)", f.Event, err, f.Data)
			}
			received[f.Event] = payload
		case <-ctx.Done():
			t.Fatalf("timed out waiting for 5 SSE events; received=%v", received)
		}
	}

	// Assert lossless passthrough on every event.
	changed := received["auto_mode_changed"]
	if changed["enabled"] != true || changed["auto_mode_level"] != "smart_ops" || changed["server_time"] == nil || changed["auto_mode_until"] == nil {
		t.Fatalf("auto_mode_changed payload incomplete: %+v", changed)
	}

	reviewing := received["approval_reviewing"]
	if reviewing["tool_call_id"] != "call_rev_1" ||
		reviewing["node_id"] != "node_1" ||
		reviewing["auto_mode_level"] != "smart_readonly" ||
		reviewing["review_model"] != "gpt-4o-mini" {
		t.Fatalf("approval_reviewing payload incomplete: %+v", reviewing)
	}

	required := received["approval_required"]
	approvalNested, _ := required["approval"].(map[string]any)
	if required["auto_approve_blocked"] != true ||
		required["auto_approve_block_code"] != ai.BlockCodeLLMReviewTimeout ||
		required["review_source"] != ai.ReviewSourceLLMReviewer ||
		required["review_model"] != "gpt-4o-mini" ||
		required["review_latency_ms"] != float64(10002) ||
		approvalNested == nil ||
		approvalNested["auto_approve_block_code"] != ai.BlockCodeLLMReviewTimeout {
		t.Fatalf("approval_required payload incomplete: %+v", required)
	}

	resolved := received["approval_resolved"]
	if resolved["trigger_type"] != string(store.TriggerAutoModeLLMReview) ||
		resolved["review_source"] != ai.ReviewSourceLLMReviewer ||
		resolved["review_model"] != "gpt-4o-mini" ||
		resolved["review_reason"] != "只读健康检查放行" ||
		resolved["review_latency_ms"] != float64(95) {
		t.Fatalf("approval_resolved payload incomplete: %+v", resolved)
	}

	expired := received["auto_mode_expired"]
	if expired["auto_mode_level"] != "smart_readonly" || expired["server_time"] == nil {
		t.Fatalf("auto_mode_expired payload incomplete: %+v", expired)
	}
}
