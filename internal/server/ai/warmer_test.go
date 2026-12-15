package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func setWarmingEnabledSetting(t *testing.T, st store.Store, enabled bool) {
	t.Helper()
	val := "false"
	if enabled {
		val = "true"
	}
	if err := st.Settings().Set(context.Background(), &store.Setting{
		Key:       store.SettingKeyApprovalCacheWarmingEnabled,
		ValueJSON: val,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set warming toggle=%v: %v", enabled, err)
	}
}

func TestApprovalWarmerGuardrailsAndInstantCancel(t *testing.T) {
	// 1. Replayability gate matrix (Guardrail #1).
	t.Run("replayability_gate_matrix", func(t *testing.T) {
		mockClient := &affinityMockClient{}
		cases := []struct {
			name    string
			prov    *store.LLMProvider
			req     wire.ChatRequest
			wantOK  bool
		}{
			{
				name: "claude_5m_no_thinking_allowed",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages,
					ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m","prompt_caching":true}`,
				},
				req:    wire.ChatRequest{Model: "claude-sonnet-4-6"},
				wantOK: true,
			},
			{
				name: "claude_46_adaptive_thinking_allowed",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages,
					ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m","thinking_level":"medium"}`,
				},
				req:    wire.ChatRequest{Model: "claude-sonnet-4-6", ThinkingLevel: wire.ThinkingLevelMedium},
				wantOK: true,
			},
			{
				name: "claude_1h_ttl_skipped",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages,
					ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"1h","prompt_caching":true}`,
				},
				req:    wire.ChatRequest{Model: "claude-sonnet-4-6"},
				wantOK: false,
			},
			{
				name: "claude_37_budget_thinking_skipped",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages,
					ModelID: "claude-3-7-sonnet-latest", ExtraConfigJSON: `{"cache_ttl":"5m","thinking_level":"high"}`,
				},
				req:    wire.ChatRequest{Model: "claude-3-7-sonnet-latest", ThinkingLevel: wire.ThinkingLevelHigh},
				wantOK: false,
			},
			{
				name: "claude_46_explicit_budget_tokens_skipped",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages,
					ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m","thinking_budget":4096}`,
				},
				req:    wire.ChatRequest{Model: "claude-sonnet-4-6", ThinkingBudget: 4096},
				wantOK: false,
			},
			{
				name: "ollama_pro_skipped",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeOllamaPro, WireAPI: store.WireAPIOllamaChat,
					ModelID: "qwen3-coder", ExtraConfigJSON: `{}`,
				},
				req:    wire.ChatRequest{Model: "qwen3-coder"},
				wantOK: false,
			},
			{
				name: "prompt_caching_disabled_skipped",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages,
					ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"prompt_caching":false}`,
				},
				req:    wire.ChatRequest{Model: "claude-sonnet-4-6"},
				wantOK: false,
			},
			{
				name: "openai_gpt4o_allowed",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat,
					ModelID: "gpt-4o", ExtraConfigJSON: `{}`,
				},
				req:    wire.ChatRequest{Model: "gpt-4o"},
				wantOK: true,
			},
			{
				name: "deepseek_reasoner_conservatively_skipped",
				prov: &store.LLMProvider{
					ProviderType: store.ProviderTypeDeepSeek, WireAPI: store.WireAPIOpenAIChat,
					ModelID: "deepseek-reasoner", ExtraConfigJSON: `{}`,
				},
				req:    wire.ChatRequest{Model: "deepseek-reasoner"},
				wantOK: false,
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				ok, reason := isCacheWarmingReplayable(resolvedLLM{client: mockClient, provider: tc.prov, modelID: tc.req.Model}, tc.req)
				if ok != tc.wantOK {
					t.Fatalf("isCacheWarmingReplayable(%s) = %v (reason=%q), want %v", tc.name, ok, reason, tc.wantOK)
				}
			})
		}
	})

	// Helper to spin up a session with an L2 approval or L1 auto command.
	setupEnv := func(t *testing.T, prov *store.LLMProvider, warmingEnabled bool) (*store.SQLiteStore, *mockDispatcher, string) {
		t.Helper()
		ctx := context.Background()
		st := openRollupTestStore(t)
		disp := newMockDispatcher()
		disp.SetNodeOnline("node-1", "")
		_ = st.Nodes().Create(ctx, &store.Node{
			ID: "node-1", Name: "web-01", SecretHash: store.HashNodeSecret("s"),
			Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
		})
		if prov != nil {
			if prov.BaseURL == "" {
				prov.BaseURL = "https://api.anthropic.com"
			}
			if err := st.LLMProviders().Create(ctx, prov); err != nil {
				t.Fatalf("create provider: %v", err)
			}
		}
		var provID *string
		if prov != nil {
			provID = &prov.ID
		}
		sess := &store.Session{ID: "sess_warm", Title: "Warmer Test", LLMProviderID: provID}
		if err := st.Sessions().Create(ctx, sess); err != nil {
			t.Fatalf("create session: %v", err)
		}
		if err := st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-1", ColorToken: "blue", AddedAt: time.Now().UTC()}); err != nil {
			t.Fatalf("add node: %v", err)
		}
		if warmingEnabled {
			setWarmingEnabledSetting(t, st, true)
		}
		return st, disp, sess.ID
	}

	// 2. Disabled by default (global toggle OFF) -> 0 warming calls even with >= 16K context during L2 approval.
	t.Run("disabled_by_default_never_triggers", func(t *testing.T) {
		st, disp, sessID := setupEnv(t, &store.LLMProvider{
			ID: "prov-claude", Name: "Claude", ProviderType: store.ProviderTypeClaude,
			WireAPI: store.WireAPIAnthropicMessages, AuthType: store.AuthTypeAPIKey,
			ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m"}`, IsDefault: true,
		}, false)

		var warmCalls atomic.Int32
		var mainCalls atomic.Int32
		approvalCh := make(chan PendingApproval, 1)

		mockLLM := &affinityMockClient{
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.MaxTokens == 1 {
					warmCalls.Add(1)
					return &wire.ChatResponse{Model: req.Model, StopReason: wire.StopReasonStop}, nil
				}
				if mainCalls.Add(1) == 1 {
					return &wire.ChatResponse{
						Model: req.Model, StopReason: wire.StopReasonToolUse,
						Blocks: []wire.ContentBlock{{
							Type: wire.BlockTypeToolCall, ToolCallID: "tc_l2", ToolName: ExecuteCommandToolName,
							Arguments: `{"node_id":"node-1","command":"systemctl restart nginx","reason":"restart"}`,
						}},
						Usage: &wire.TokenUsage{InputTokens: 2000, CacheReadTokens: 18000, OutputTokens: 30, TotalTokens: 20030},
					}, nil
				}
				return &wire.ChatResponse{
					Model: req.Model, StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "restarted"}},
				}, nil
			},
		}

		orch, _ := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
			CacheWarmingInterval: 20 * time.Millisecond,
			EventSink: func(ev Event) {
				if ev.Type == EventApprovalRequired && ev.Approval != nil {
					approvalCh <- *ev.Approval
				}
			},
		})
		defer orch.Close()

		doneCh := make(chan error, 1)
		go func() {
			_, err := orch.RunTurn(context.Background(), sessID, "重启 nginx", RunOptions{})
			doneCh <- err
		}()

		var pending PendingApproval
		select {
		case pending = <-approvalCh:
		case err := <-doneCh:
			t.Fatalf("RunTurn exited before approval: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for approval")
		}
		time.Sleep(80 * time.Millisecond) // 4x interval while waiting for approval
		_ = orch.SubmitApproval(context.Background(), ApprovalDecision{TaskID: pending.TaskID, Action: ApprovalActionApprove})
		if err := <-doneCh; err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if warmCalls.Load() != 0 {
			t.Fatalf("expected 0 warming calls when global setting is false, got %d", warmCalls.Load())
		}
	})

	// 3. L1 auto-execute and idle session NEVER trigger warming even when toggle is ON and context >= 16K.
	t.Run("l1_auto_and_idle_never_trigger", func(t *testing.T) {
		st, disp, sessID := setupEnv(t, &store.LLMProvider{
			ID: "prov-claude-l1", Name: "Claude", ProviderType: store.ProviderTypeClaude,
			WireAPI: store.WireAPIAnthropicMessages, AuthType: store.AuthTypeAPIKey,
			ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m"}`, IsDefault: true,
		}, true)

		// Slow down L1 execution past 3x warming interval to prove L1 never activates warming.
		disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
			return execBehavior{delay: 70 * time.Millisecond, result: hub.TaskResult{Status: "completed", ExitCode: 0}}
		}

		var warmCalls atomic.Int32
		var mainCalls atomic.Int32
		mockLLM := &affinityMockClient{
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.MaxTokens == 1 {
					warmCalls.Add(1)
					return &wire.ChatResponse{Model: req.Model, StopReason: wire.StopReasonStop}, nil
				}
				if mainCalls.Add(1) == 1 {
					return &wire.ChatResponse{
						Model: req.Model, StopReason: wire.StopReasonToolUse,
						Blocks: []wire.ContentBlock{{
							Type: wire.BlockTypeToolCall, ToolCallID: "tc_l1", ToolName: ExecuteCommandToolName,
							Arguments: `{"node_id":"node-1","command":"uptime","reason":"check load"}`,
						}},
						Usage: &wire.TokenUsage{InputTokens: 2000, CacheReadTokens: 20000, OutputTokens: 30, TotalTokens: 22030},
					}, nil
				}
				return &wire.ChatResponse{
					Model: req.Model, StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "load normal"}},
					Usage:  &wire.TokenUsage{InputTokens: 1000, CacheReadTokens: 22000, OutputTokens: 20, TotalTokens: 23020},
				}, nil
			},
		}

		orch, _ := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
			CacheWarmingInterval: 20 * time.Millisecond,
		})
		defer orch.Close()

		if _, err := orch.RunTurn(context.Background(), sessID, "看看负载", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		// Keep session idle for 4x interval to verify zero idle polling!
		time.Sleep(80 * time.Millisecond)
		if warmCalls.Load() != 0 {
			t.Fatalf("L1 auto-exec and idle session MUST trigger 0 warming calls, got %d", warmCalls.Load())
		}
	})

	// 4. Small context (< 16K) NEVER triggers warming even during L2 approval with toggle ON.
	t.Run("small_context_below_16k_never_triggers", func(t *testing.T) {
		st, disp, sessID := setupEnv(t, &store.LLMProvider{
			ID: "prov-claude-small", Name: "Claude", ProviderType: store.ProviderTypeClaude,
			WireAPI: store.WireAPIAnthropicMessages, AuthType: store.AuthTypeAPIKey,
			ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m"}`, IsDefault: true,
		}, true)

		var warmCalls atomic.Int32
		var mainCalls atomic.Int32
		approvalCh := make(chan PendingApproval, 1)
		mockLLM := &affinityMockClient{
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.MaxTokens == 1 {
					warmCalls.Add(1)
					return &wire.ChatResponse{Model: req.Model, StopReason: wire.StopReasonStop}, nil
				}
				if mainCalls.Add(1) == 1 {
					return &wire.ChatResponse{
						Model: req.Model, StopReason: wire.StopReasonToolUse,
						Blocks: []wire.ContentBlock{{
							Type: wire.BlockTypeToolCall, ToolCallID: "tc_small", ToolName: ExecuteCommandToolName,
							Arguments: `{"node_id":"node-1","command":"systemctl restart nginx","reason":"restart"}`,
						}},
						Usage: &wire.TokenUsage{InputTokens: 5000, CacheReadTokens: 10999, OutputTokens: 20, TotalTokens: 16019}, // TotalInputTokens = 15999 < 16000
					}, nil
				}
				return &wire.ChatResponse{Model: req.Model, StopReason: wire.StopReasonStop, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}}}, nil
			},
		}

		orch, _ := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
			CacheWarmingInterval: 20 * time.Millisecond,
			EventSink: func(ev Event) {
				if ev.Type == EventApprovalRequired && ev.Approval != nil {
					approvalCh <- *ev.Approval
				}
			},
		})
		defer orch.Close()

		doneCh := make(chan error, 1)
		go func() {
			_, err := orch.RunTurn(context.Background(), sessID, "重启", RunOptions{})
			doneCh <- err
		}()
		var pending PendingApproval
		select {
		case pending = <-approvalCh:
		case err := <-doneCh:
			t.Fatalf("RunTurn exited before approval: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for approval")
		}
		time.Sleep(80 * time.Millisecond)
		_ = orch.SubmitApproval(context.Background(), ApprovalDecision{TaskID: pending.TaskID, Action: ApprovalActionApprove})
		if err := <-doneCh; err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if warmCalls.Load() != 0 {
			t.Fatalf("context < 16000 MUST NOT trigger warming, got %d", warmCalls.Load())
		}
	})

	// 5. High-fidelity replay, zero pollution, max_refreshes=3 cap, and error tolerance.
	t.Run("fidelity_replay_zero_pollution_and_max_3_cap", func(t *testing.T) {
		st, disp, sessID := setupEnv(t, &store.LLMProvider{
			ID: "prov-claude-warm", Name: "Claude", ProviderType: store.ProviderTypeClaude,
			WireAPI: store.WireAPIAnthropicMessages, AuthType: store.AuthTypeAPIKey,
			ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m","max_tokens":4096}`, IsDefault: true,
		}, true)

		var mu sync.Mutex
		var firstMainReq wire.ChatRequest
		var warmReqs []wire.ChatRequest
		var mainCalls int
		var emittedDeltas []Event
		approvalCh := make(chan PendingApproval, 1)

		mockLLM := &affinityMockClient{
			handler: func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.MaxTokens == 1 {
					mu.Lock()
					warmReqs = append(warmReqs, req)
					callNum := len(warmReqs)
					mu.Unlock()
					// Even if the stream driver emits text deltas, warmer passes no-op callback so ChatStream sees nothing.
					if onEvent != nil {
						onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: "WARMING_NOISE"})
					}
					// Simulate transient failure on refresh #2 to verify warming errors never disrupt approval.
					if callNum == 2 {
						return nil, errors.New("transient warming error")
					}
					return &wire.ChatResponse{
						Model: req.Model, StopReason: wire.StopReasonLength,
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "W"}},
						Usage:  &wire.TokenUsage{InputTokens: 10, CacheReadTokens: 20000, OutputTokens: 1, TotalTokens: 20011},
					}, nil
				}
				mu.Lock()
				mainCalls++
				mc := mainCalls
				if mc == 1 {
					firstMainReq = req
				}
				mu.Unlock()

				if mc == 1 {
					return &wire.ChatResponse{
						Model: req.Model, StopReason: wire.StopReasonToolUse,
						Blocks: []wire.ContentBlock{{
							Type: wire.BlockTypeToolCall, ToolCallID: "tc_warm_l2", ToolName: ExecuteCommandToolName,
							Arguments: `{"node_id":"node-1","command":"systemctl reload nginx","reason":"reload config"}`,
						}},
						Usage: &wire.TokenUsage{InputTokens: 2000, CacheReadTokens: 18000, OutputTokens: 40, TotalTokens: 20040},
					}, nil
				}
				return &wire.ChatResponse{
					Model: req.Model, StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "nginx reloaded"}},
					Usage:  &wire.TokenUsage{InputTokens: 500, CacheReadTokens: 20000, OutputTokens: 15, TotalTokens: 20515},
				}, nil
			},
		}

		orch, _ := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
			CacheWarmingInterval: 20 * time.Millisecond,
			EventSink: func(ev Event) {
				if ev.Type == EventApprovalRequired && ev.Approval != nil {
					approvalCh <- *ev.Approval
				}
				if ev.Type == EventAssistantDelta || ev.Type == EventAssistantMessage {
					mu.Lock()
					emittedDeltas = append(emittedDeltas, ev)
					mu.Unlock()
				}
			},
		})
		defer orch.Close()

		doneCh := make(chan error, 1)
		go func() {
			_, err := orch.RunTurn(context.Background(), sessID, "重载 nginx", RunOptions{})
			doneCh <- err
		}()

		var pending PendingApproval
		select {
		case pending = <-approvalCh:
		case err := <-doneCh:
			t.Fatalf("RunTurn exited before approval: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for approval")
		}
		// Wait ~150ms (> 7 intervals) so cap of max_refreshes=3 is proven.
		time.Sleep(150 * time.Millisecond)

		mu.Lock()
		gotWarmCount := len(warmReqs)
		mu.Unlock()
		if gotWarmCount != DefaultCacheWarmingMaxRefreshes {
			t.Fatalf("expected exactly %d warming refreshes (hard cap), got %d", DefaultCacheWarmingMaxRefreshes, gotWarmCount)
		}

		// Verify high-fidelity replay equality for every warming request.
		mu.Lock()
		for i, wr := range warmReqs {
			if wr.MaxTokens != 1 {
				t.Fatalf("warmReq[%d].MaxTokens = %d, want 1", i, wr.MaxTokens)
			}
			if wr.SystemPrompt != firstMainReq.SystemPrompt {
				t.Fatalf("warmReq[%d].SystemPrompt diverged from preceding request", i)
			}
			if wr.Model != firstMainReq.Model || wr.AffinityKey != firstMainReq.AffinityKey {
				t.Fatalf("warmReq[%d] model/affinity diverged: got (%q,%q) want (%q,%q)", i, wr.Model, wr.AffinityKey, firstMainReq.Model, firstMainReq.AffinityKey)
			}
			if !reflect.DeepEqual(wr.Tools, firstMainReq.Tools) {
				t.Fatalf("warmReq[%d].Tools diverged from preceding request", i)
			}
			gotMsgsJSON, _ := json.Marshal(wr.Messages)
			wantMsgsJSON, _ := json.Marshal(firstMainReq.Messages)
			if string(gotMsgsJSON) != string(wantMsgsJSON) {
				t.Fatalf("warmReq[%d].Messages diverged:\ngot:  %s\nwant: %s", i, gotMsgsJSON, wantMsgsJSON)
			}
		}
		mu.Unlock()

		// Approve L2 command and complete the turn.
		if err := orch.SubmitApproval(context.Background(), ApprovalDecision{TaskID: pending.TaskID, Action: ApprovalActionApprove}); err != nil {
			t.Fatalf("SubmitApproval: %v", err)
		}
		if err := <-doneCh; err != nil {
			t.Fatalf("RunTurn: %v", err)
		}

		// Verify zero ChatStream pollution and zero messages table pollution.
		mu.Lock()
		for _, ev := range emittedDeltas {
			if ev.Delta != nil && ev.Delta.Content == "WARMING_NOISE" {
				t.Fatalf("warming response leaked into EventAssistantDelta")
			}
		}
		mu.Unlock()

		msgs, _ := st.Messages().ListBySession(context.Background(), sessID)
		// Expected messages: 1 user + 1 assistant(tool_call) + 1 tool_result + 1 final assistant = 4.
		if len(msgs) != 4 {
			t.Fatalf("expected exactly 4 persisted messages (zero warming rows), got %d", len(msgs))
		}

		dbSess, _ := st.Sessions().GetByID(context.Background(), sessID)
		stats := store.ParseSessionCacheStats(dbSess.CacheStatsJSON)
		// Refresh #1 and #3 succeeded (#2 returned simulated error) -> WarmingCount == 2.
		if stats.WarmingCount != 2 {
			t.Fatalf("expected WarmingCount=2 (2 successful refreshes), got %d", stats.WarmingCount)
		}
		if stats.TotalCacheReadTokens < 40000 {
			t.Fatalf("expected warming cache_read_tokens accumulated into stats, got %+v", stats)
		}
	})

	// 6. Instant cancellation of in-flight warming HTTP request on approve / reject / AbortSession.
	for _, cancelMode := range []string{"approve", "reject", "abort"} {
		cancelMode := cancelMode
		t.Run("instant_cancel_inflight_on_"+cancelMode, func(t *testing.T) {
			st, disp, sessID := setupEnv(t, &store.LLMProvider{
				ID: "prov-cancel-" + cancelMode, Name: "Claude", ProviderType: store.ProviderTypeClaude,
				WireAPI: store.WireAPIAnthropicMessages, AuthType: store.AuthTypeAPIKey,
				ModelID: "claude-sonnet-4-6", ExtraConfigJSON: `{"cache_ttl":"5m"}`, IsDefault: true,
			}, true)

			approvalCh := make(chan PendingApproval, 1)
			warmInFlight := make(chan struct{})
			warmCanceled := make(chan struct{})
			var mainCalls atomic.Int32
			var concurrentNextMain atomic.Bool

			mockLLM := &affinityMockClient{
				handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
					if req.MaxTokens == 1 {
						close(warmInFlight)
						<-ctx.Done()
						close(warmCanceled)
						return nil, ctx.Err()
					}
					n := mainCalls.Add(1)
					if n == 1 {
						return &wire.ChatResponse{
							Model: req.Model, StopReason: wire.StopReasonToolUse,
							Blocks: []wire.ContentBlock{{
								Type: wire.BlockTypeToolCall, ToolCallID: "tc_cancel", ToolName: ExecuteCommandToolName,
								Arguments: `{"node_id":"node-1","command":"systemctl restart nginx","reason":"restart"}`,
							}},
							Usage: &wire.TokenUsage{InputTokens: 2000, CacheReadTokens: 18000, OutputTokens: 30, TotalTokens: 20030},
						}, nil
					}
					// By the time step 2 main LLM call arrives, warmer MUST already have exited!
					select {
					case <-warmCanceled:
					default:
						concurrentNextMain.Store(true)
					}
					return &wire.ChatResponse{
						Model: req.Model, StopReason: wire.StopReasonStop,
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "finished"}},
					}, nil
				},
			}

			orch, _ := NewOrchestrator(OrchestratorConfig{
				Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
				CacheWarmingInterval: 15 * time.Millisecond,
				EventSink: func(ev Event) {
					if ev.Type == EventApprovalRequired && ev.Approval != nil {
						approvalCh <- *ev.Approval
					}
				},
			})
			defer orch.Close()

			doneCh := make(chan error, 1)
			go func() {
				_, err := orch.RunTurn(context.Background(), sessID, "重启服务", RunOptions{})
				doneCh <- err
			}()

			var pending PendingApproval
		select {
		case pending = <-approvalCh:
		case err := <-doneCh:
			t.Fatalf("RunTurn exited before approval: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for approval")
		}
			// Wait until the warming request is actively in-flight.
			select {
			case <-warmInFlight:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for warming request to enter in-flight state")
			}

			switch cancelMode {
			case "approve":
				if err := orch.SubmitApproval(context.Background(), ApprovalDecision{TaskID: pending.TaskID, Action: ApprovalActionApprove}); err != nil {
					t.Fatalf("SubmitApproval(approve): %v", err)
				}
			case "reject":
				if err := orch.SubmitApproval(context.Background(), ApprovalDecision{TaskID: pending.TaskID, Action: ApprovalActionReject, RejectReason: "no"}); err != nil {
					t.Fatalf("SubmitApproval(reject): %v", err)
				}
			case "abort":
				if err := orch.AbortSession(context.Background(), sessID); err != nil {
					t.Fatalf("AbortSession: %v", err)
				}
			}

			// In-flight warming request MUST cancel immediately.
			select {
			case <-warmCanceled:
			case <-time.After(1 * time.Second):
				t.Fatalf("in-flight warming request was NOT canceled immediately on %s", cancelMode)
			}

			err := <-doneCh
			if cancelMode == "abort" {
				if !errors.Is(err, ErrAborted) {
					t.Fatalf("expected ErrAborted, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("RunTurn(%s): %v", cancelMode, err)
			}
			if concurrentNextMain.Load() {
				t.Fatalf("next main LLM call raced with in-flight warming goroutine")
			}
		})
	}
}

func TestApprovalWarmer_PayloadSizeCapAndSnapshotRelease(t *testing.T) {
	// 1. Verify estimateWarmingPayloadBytes accounts for ImageBase64 and default 8 MiB cap.
	// Reuse one 1 MiB chunk across 9 blocks so total estimated payload exceeds 8 MiB
	// without triggering a large contiguous allocation under Windows -race TSan.
	oneMiBChunk := strings.Repeat("A", 1024*1024)
	bigBlocks := make([]wire.ContentBlock, 9)
	for i := range bigBlocks {
		bigBlocks[i] = wire.ContentBlock{
			Type:        wire.BlockTypeImage,
			ImageBase64: oneMiBChunk,
		}
	}
	bigReq := wire.ChatRequest{
		Model:        "claude-sonnet-4-6",
		SystemPrompt: "sys",
		Messages: []wire.UnifiedMessage{{
			Role:   wire.RoleUser,
			Blocks: bigBlocks,
		}},
	}
	if est := estimateWarmingPayloadBytes(bigReq); est <= DefaultCacheWarmingMaxPayloadBytes {
		t.Fatalf("estimateWarmingPayloadBytes = %d, want > %d", est, DefaultCacheWarmingMaxPayloadBytes)
	}

	// 2. End-to-end: oversized warmingSnapshot (> threshold) skips warming and logs Debug;
	// and once approval finishes, activeSessionRun.warmingSnap is immediately released to nil.
	ctx := context.Background()
	st := openRollupTestStore(t)
	disp := newMockDispatcher()
	disp.SetNodeOnline("node-1", "")
	_ = st.Nodes().Create(ctx, &store.Node{
		ID: "node-1", Name: "web-01", SecretHash: store.HashNodeSecret("s"),
		Status: store.NodeStatusOnline, ConnectMode: protocol.ConnectModeDirect,
	})
	prov := &store.LLMProvider{
		ID: "prov-warm-cap", Name: "Claude", ProviderType: store.ProviderTypeClaude,
		WireAPI: store.WireAPIAnthropicMessages, AuthType: store.AuthTypeAPIKey,
		BaseURL: "https://api.anthropic.com", ModelID: "claude-sonnet-4-6",
		ExtraConfigJSON: `{"cache_ttl":"5m"}`, IsDefault: true,
	}
	_ = st.LLMProviders().Create(ctx, prov)
	sess := &store.Session{ID: "sess_warm_cap", Title: "Warm Cap", LLMProviderID: &prov.ID}
	_ = st.Sessions().Create(ctx, sess)
	_ = st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-1", ColorToken: "blue", AddedAt: time.Now().UTC()})
	setWarmingEnabledSetting(t, st, true)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var warmCalls atomic.Int32
	var mainCalls atomic.Int32
	approvalCh := make(chan PendingApproval, 1)
	cmdRunning := make(chan struct{})
	releaseCmd := make(chan struct{})

	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		close(cmdRunning)
		<-releaseCmd
		return execBehavior{
			result: hub.TaskResult{TaskID: req.TaskID, NodeID: "node-1", Status: "completed", ExitCode: 0},
		}
	}

	mockLLM := &affinityMockClient{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.MaxTokens == 1 {
				warmCalls.Add(1)
				return &wire.ChatResponse{Model: req.Model, StopReason: wire.StopReasonStop}, nil
			}
			if mainCalls.Add(1) == 1 {
				return &wire.ChatResponse{
					Model: req.Model, StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{{
						Type: wire.BlockTypeToolCall, ToolCallID: "tc_cap", ToolName: ExecuteCommandToolName,
						Arguments: `{"node_id":"node-1","command":"systemctl restart nginx","reason":"restart"}`,
					}},
					Usage: &wire.TokenUsage{InputTokens: 2000, CacheReadTokens: 18000, OutputTokens: 30, TotalTokens: 20030},
				}, nil
			}
			return &wire.ChatResponse{
				Model: req.Model, StopReason: wire.StopReasonStop,
				Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
			}, nil
		},
	}

	// Set a small max payload threshold (1024 bytes) so the request easily exceeds it without allocating 8 MiB in unit tests.
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:                       st,
		Dispatcher:                  disp,
		Guard:                       guard.NewDefault(),
		UnifiedLLMClient:            mockLLM,
		CacheWarmingInterval:        15 * time.Millisecond,
		CacheWarmingMaxPayloadBytes: 1024,
		Logger:                      logger,
		EventSink: func(ev Event) {
			if ev.Type == EventApprovalRequired && ev.Approval != nil {
				approvalCh <- *ev.Approval
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	doneCh := make(chan error, 1)
	go func() {
		_, rerr := orch.RunTurn(ctx, sess.ID, strings.Repeat("Z", 2048), RunOptions{})
		doneCh <- rerr
	}()

	var pending PendingApproval
	select {
	case pending = <-approvalCh:
	case rerr := <-doneCh:
		t.Fatalf("RunTurn exited before approval: %v", rerr)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for approval")
	}

	// Wait 4x warming interval: warming MUST be skipped because payload > 1024 bytes.
	time.Sleep(80 * time.Millisecond)
	if warmCalls.Load() != 0 {
		t.Fatalf("expected 0 warming calls when payload exceeds max threshold, got %d", warmCalls.Load())
	}

	// Approve command; once command begins executing, warmingSnap MUST already be nil (released immediately after approval ends).
	if err := orch.SubmitApproval(ctx, ApprovalDecision{TaskID: pending.TaskID, Action: ApprovalActionApprove}); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	select {
	case <-cmdRunning:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for approved command to start")
	}

	orch.mu.Lock()
	activeRun := orch.activeRuns[sess.ID]
	orch.mu.Unlock()
	if activeRun != nil {
		activeRun.mu.Lock()
		snapAfterApproval := activeRun.warmingSnap
		activeRun.mu.Unlock()
		if snapAfterApproval != nil {
			t.Fatalf("expected warmingSnap to be immediately cleared to nil after approval completed")
		}
	}

	close(releaseCmd)
	if err := <-doneCh; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "payload exceeds max threshold") {
		t.Fatalf("expected debug log about payload threshold skip, got: %s", logs)
	}
}

type syncWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}
