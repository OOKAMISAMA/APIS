package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type affinityMockClient struct {
	mu       sync.Mutex
	affinity bool
	vision   bool
	handler  func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
	reqs     []wire.ChatRequest
}

func (m *affinityMockClient) SupportsAffinityRouting() bool { return m.affinity }
func (m *affinityMockClient) SupportsVision() bool          { return m.vision }

func (m *affinityMockClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	m.mu.Lock()
	m.reqs = append(m.reqs, req)
	h := m.handler
	m.mu.Unlock()
	if h == nil {
		return &wire.ChatResponse{
			Model:      req.Model,
			StopReason: wire.StopReasonStop,
			Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
		}, nil
	}
	return h(ctx, req, onEvent)
}

func (m *affinityMockClient) TestConnection(context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true}, nil
}

func (m *affinityMockClient) Requests() []wire.ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]wire.ChatRequest, len(m.reqs))
	copy(cp, m.reqs)
	return cp
}

func makeToolCallAssistantMsg(id, sessID string, createdAt time.Time, calls []ToolCall, text string) *store.Message {
	blocks := make([]wire.ContentBlock, 0, 1+len(calls))
	if text != "" {
		blocks = append(blocks, wire.ContentBlock{Type: wire.BlockTypeText, Text: text})
	}
	for _, tc := range calls {
		blocks = append(blocks, wire.ContentBlock{
			Type:       wire.BlockTypeToolCall,
			ToolCallID: tc.ID,
			ToolName:   tc.Function.Name,
			Arguments:  tc.Function.Arguments,
		})
	}
	blocksJSON, _ := marshalMessageBlocks(blocks, nil)
	tcJSON, _ := json.Marshal(calls)
	return &store.Message{
		ID:            id,
		SessionID:     sessID,
		Role:          store.RoleAssistant,
		Content:       text,
		ToolCallsJSON: string(tcJSON),
		BlocksJSON:    blocksJSON,
		CreatedAt:     createdAt,
	}
}

func makeToolResultMsg(id, sessID, callID, output string, createdAt time.Time) *store.Message {
	blocksJSON, _ := marshalMessageBlocks([]wire.ContentBlock{
		{
			Type:           wire.BlockTypeToolResult,
			ToolCallID:     callID,
			ToolName:       ExecuteCommandToolName,
			ToolResultText: output,
		},
	}, nil)
	return &store.Message{
		ID:            id,
		SessionID:     sessID,
		Role:          store.RoleTool,
		Content:       output,
		ToolCallsJSON: marshalToolMessageMeta(callID, ExecuteCommandToolName),
		BlocksJSON:    blocksJSON,
		CreatedAt:     createdAt,
	}
}

func TestRollupSafeCutNeverSplitsToolCallGroup(t *testing.T) {
	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	pad := strings.Repeat("x", 1600) // ~400 tokens each

	// Build a long history with multiple concurrent parallel tool call groups.
	msgs := []*store.Message{
		{ID: "m0", SessionID: "s1", Role: store.RoleUser, Content: "排查集群负载 " + pad, CreatedAt: base},
		makeToolCallAssistantMsg("m1", "s1", base.Add(1*time.Second), []ToolCall{
			{ID: "tc_1a", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"uptime"}`}},
			{ID: "tc_1b", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n2","command":"uptime"}`}},
		}, "并发采集两台节点 "+pad),
		makeToolResultMsg("m2", "s1", "tc_1a", "load 8.1 "+pad, base.Add(2*time.Second)),
		makeToolResultMsg("m3", "s1", "tc_1b", "load 7.5 "+pad, base.Add(3*time.Second)),
		makeToolCallAssistantMsg("m4", "s1", base.Add(4*time.Second), []ToolCall{
			{ID: "tc_2a", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"df -h"}`}},
			{ID: "tc_2b", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n2","command":"df -h"}`}},
			{ID: "tc_2c", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"free -m"}`}},
		}, "检查磁盘与内存 "+pad),
		makeToolResultMsg("m5", "s1", "tc_2a", "disk 92% "+pad, base.Add(5*time.Second)),
		makeToolResultMsg("m6", "s1", "tc_2b", "disk 81% "+pad, base.Add(6*time.Second)),
		makeToolResultMsg("m7", "s1", "tc_2c", "mem 95% "+pad, base.Add(7*time.Second)),
		{ID: "m8", SessionID: "s1", Role: store.RoleAssistant, Content: "发现磁盘和内存偏高 " + pad, CreatedAt: base.Add(8 * time.Second)},
		{ID: "m9", SessionID: "s1", Role: store.RoleUser, Content: "继续检查进程 " + pad, CreatedAt: base.Add(9 * time.Second)},
		makeToolCallAssistantMsg("m10", "s1", base.Add(10*time.Second), []ToolCall{
			{ID: "tc_3a", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"ps aux --sort=-%mem | head -n 5"}`}},
		}, "查看高内存进程 "+pad),
		makeToolResultMsg("m11", "s1", "tc_3a", "java 90% "+pad, base.Add(11*time.Second)),
		{ID: "m12", SessionID: "s1", Role: store.RoleAssistant, Content: "定位到 Java 进程 " + pad, CreatedAt: base.Add(12 * time.Second)},
	}

	// Sweep keepRecentTokens across fine-grained values to test every possible boundary.
	for keep := 100; keep <= 4000; keep += 250 {
		cutIdx, err := selectSafeRollupCut(msgs, keep)
		if err != nil {
			t.Fatalf("keep=%d: unexpected error %v", keep, err)
		}
		if cutIdx < 2 || cutIdx >= len(msgs) {
			t.Fatalf("keep=%d: invalid cutIdx=%d", keep, cutIdx)
		}
		if msgs[cutIdx].Role == store.RoleTool {
			t.Fatalf("keep=%d: cut landed on RoleTool at idx=%d (%s)", keep, cutIdx, msgs[cutIdx].ID)
		}
		if msgs[cutIdx].Role != store.RoleUser && msgs[cutIdx].Role != store.RoleAssistant {
			t.Fatalf("keep=%d: cut landed on role=%s at idx=%d", keep, msgs[cutIdx].Role, cutIdx)
		}
		// Ensure NO tool_result in kept slice references a tool_call in archived slice.
		archivedCalls := map[string]bool{}
		for _, m := range msgs[:cutIdx] {
			for _, id := range extractStoreMessageToolCallIDs(m) {
				archivedCalls[id] = true
			}
		}
		for _, m := range msgs[cutIdx:] {
			for _, id := range extractStoreMessageToolResultCallIDs(m) {
				if archivedCalls[id] {
					t.Fatalf("keep=%d: cutIdx=%d orphaned tool_result %q in kept slice", keep, cutIdx, id)
				}
			}
		}
	}

	// Single giant atomic tool group must return ErrNoSafeRollupCut.
	singleGiantGroup := []*store.Message{
		{ID: "g0", SessionID: "s1", Role: store.RoleUser, Content: "go", CreatedAt: base},
		makeToolCallAssistantMsg("g1", "s1", base.Add(time.Second), []ToolCall{
			{ID: "g_tc1", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n1","command":"dmesg"}`}},
			{ID: "g_tc2", Type: "function", Function: FunctionCall{Name: ExecuteCommandToolName, Arguments: `{"node_id":"n2","command":"dmesg"}`}},
		}, "run"),
		makeToolResultMsg("g2", "s1", "g_tc1", strings.Repeat("a", 8000), base.Add(2*time.Second)),
		makeToolResultMsg("g3", "s1", "g_tc2", strings.Repeat("b", 8000), base.Add(3*time.Second)),
	}
	if _, err := selectSafeRollupCut(singleGiantGroup, 500); !errors.Is(err, ErrNoSafeRollupCut) {
		t.Fatalf("expected ErrNoSafeRollupCut for single atomic tool group, got %v", err)
	}

	// Verify ALL 5 Wire drivers serialize the rolled-up context (<session_rollup_checkpoint> + anchor..tail)
	// cleanly with zero orphaned tool_results, even when anchor is RoleAssistant(tool_call)!
	cutIdx, err := selectSafeRollupCut(msgs, 2200) // lands cleanly on m4 (RoleAssistant with tc_2a..2c) or m8/m9
	if err != nil {
		t.Fatalf("selectSafeRollupCut: %v", err)
	}
	// Force-test both a RoleAssistant(tool_call) anchor (idx=4) and RoleUser anchor (idx=9).
	for _, testCut := range []int{cutIdx, 4, 9} {
		unified := make([]wire.UnifiedMessage, 0, len(msgs[testCut:])+1)
		unified = append(unified, wire.UnifiedMessage{
			Role: wire.RoleUser,
			Blocks: []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: FormatRollupCheckpointMessage("## 1. 排查目标与故障现象\n集群高负载")},
			},
		})
		for _, m := range msgs[testCut:] {
			if u, ok := reconstructUnifiedMessageFromBlocks(m); ok {
				unified = append(unified, u)
			} else if l, ok := reconstructLegacyMessage(m); ok {
				unified = append(unified, l)
			}
		}

		verifyAll5DriversSerializeValid(t, fmt.Sprintf("cut_%d", testCut), unified)
	}
}

func verifyAll5DriversSerializeValid(t *testing.T, label string, msgs []wire.UnifiedMessage) {
	t.Helper()

	type driverCase struct {
		name     string
		provType store.ProviderType
		wireAPI  store.WireAPI
		model    string
		driver   wire.Driver
		sseBody  string
	}
	cases := []driverCase{
		{
			name:     "openai_chat",
			provType: store.ProviderTypeOpenAI,
			wireAPI:  store.WireAPIOpenAIChat,
			model:    "gpt-4o",
			driver:   wire.NewOpenAIChatDriver(),
			sseBody:  "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		},
		{
			name:     "openai_responses",
			provType: store.ProviderTypeOpenAI,
			wireAPI:  store.WireAPIOpenAIResponses,
			model:    "gpt-5.4",
			driver:   wire.NewOpenAIResponsesDriver(),
			sseBody:  "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n",
		},
		{
			name:     "anthropic_messages",
			provType: store.ProviderTypeClaude,
			wireAPI:  store.WireAPIAnthropicMessages,
			model:    "claude-sonnet-4-6",
			driver:   wire.NewAnthropicMessagesDriver(),
			sseBody:  "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
		{
			name:     "gemini_generate",
			provType: store.ProviderTypeGemini,
			wireAPI:  store.WireAPIGeminiGenerate,
			model:    "gemini-2.5-pro",
			driver:   wire.NewGeminiGenerateDriver(),
			sseBody:  "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2,\"totalTokenCount\":12}}\n\n",
		},
		{
			name:     "ollama_chat",
			provType: store.ProviderTypeOllamaPro,
			wireAPI:  store.WireAPIOllamaChat,
			model:    "qwen3-coder",
			driver:   wire.NewOllamaChatDriver(),
			sseBody:  "{\"model\":\"qwen3-coder\",\"message\":{\"role\":\"assistant\",\"content\":\"ok\"},\"done\":true,\"done_reason\":\"stop\",\"prompt_eval_count\":10,\"eval_count\":2}\n",
		},
	}

	for _, dc := range cases {
		dc := dc
		t.Run(label+"/"+dc.name, func(t *testing.T) {
			var capturedBody []byte
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedBody, _ = io.ReadAll(r.Body)
				if dc.wireAPI == store.WireAPIOllamaChat {
					w.Header().Set("Content-Type", "application/x-ndjson")
				} else {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				_, _ = io.WriteString(w, dc.sseBody)
			}))
			defer ts.Close()

			cfg := providers.BuildDriverConfig(dc.provType, dc.wireAPI, store.AuthTypeAPIKey, ts.URL, dc.model, nil, providers.ProviderExtraConfig{}, ts.Client())
			cfg.APIKey = "test-key"
			req := wire.ChatRequest{
				SessionID:    "sess_driver_check",
				AffinityKey:  "sess_driver_check-e1",
				Model:        dc.model,
				SystemPrompt: "STATIC SYSTEM PROMPT",
				Messages:     msgs,
				Tools:        []wire.ToolDefinition{ExecuteCommandToolUnified()},
				ToolChoice:   "auto",
			}
			if _, err := dc.driver.StreamChat(context.Background(), cfg, req, func(wire.StreamEvent) {}); err != nil {
				t.Fatalf("driver %s StreamChat failed: %v", dc.name, err)
			}
			if !json.Valid(capturedBody) {
				t.Fatalf("driver %s sent invalid JSON body: %s", dc.name, string(capturedBody))
			}
			bodyStr := string(capturedBody)
			if !strings.Contains(bodyStr, "session_rollup_checkpoint") {
				t.Fatalf("driver %s body missing rollup checkpoint tag: %s", dc.name, bodyStr)
			}
			// Must NOT contain archived tool call IDs tc_1a / tc_1b.
			if strings.Contains(bodyStr, "tc_1a") || strings.Contains(bodyStr, "tc_1b") {
				t.Fatalf("driver %s leaked archived tool call IDs: %s", dc.name, bodyStr)
			}
		})
	}
}

func openRollupTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "rollup-test.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRollupIncrementalFoldingAndAnchorReuse(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)
	disp := newMockDispatcher()
	disp.SetNodeOnline("node-1", "")

	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          "node-1",
		Name:        "app-01",
		SecretHash:  store.HashNodeSecret("sec_1"),
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	sess := &store.Session{ID: "sess_inc_fold", Title: "Incremental Folding"}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	_ = st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-1", ColorToken: "blue", AddedAt: time.Now().UTC()})

	// Seed a pre-freeze leading system divider + 6 messages + 1 command_execution record.
	base := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	preFreezeSys := &store.Message{
		ID: "msg_prefreeze_sys", SessionID: sess.ID, Role: store.RoleSystem,
		Content: "— 已将节点 app-01 加入本次排障 —", CreatedAt: base.Add(-1 * time.Second),
	}
	_ = st.Messages().Create(ctx, preFreezeSys)

	pad := strings.Repeat("A", 4000) // ~1000 tokens
	batch1 := []*store.Message{
		{ID: "m1", SessionID: sess.ID, Role: store.RoleUser, Content: "EARLIEST_UNIQUE_MARKER_1 " + pad, CreatedAt: base},
		{ID: "m2", SessionID: sess.ID, Role: store.RoleAssistant, Content: "分析阶段一 " + pad, CreatedAt: base.Add(1 * time.Second)},
		{ID: "m3", SessionID: sess.ID, Role: store.RoleUser, Content: "PHASE2_MARKER " + pad, CreatedAt: base.Add(2 * time.Second)},
		{ID: "m4", SessionID: sess.ID, Role: store.RoleAssistant, Content: "分析阶段二 " + pad, CreatedAt: base.Add(3 * time.Second)},
		{ID: "m5", SessionID: sess.ID, Role: store.RoleUser, Content: "PHASE3_MARKER " + pad, CreatedAt: base.Add(4 * time.Second)},
		{ID: "m6", SessionID: sess.ID, Role: store.RoleAssistant, Content: "分析阶段三 " + pad, CreatedAt: base.Add(5 * time.Second)},
	}
	for _, m := range batch1 {
		if err := st.Messages().Create(ctx, m); err != nil {
			t.Fatalf("seed %s: %v", m.ID, err)
		}
	}
	execMsgID := "m2"
	origExec := &store.CommandExecution{
		ID: "task_audit_1", SessionID: sess.ID, MessageID: &execMsgID, NodeID: "node-1",
		OriginalCommand: "df -h", FinalCommand: "df -h", RiskLevel: store.RiskLevelL1,
		TriggerType: store.TriggerL1Auto, Status: "completed", OutputText: "/dev/sda1 95%", CreatedAt: base.Add(1 * time.Second),
	}
	if err := st.CommandExecutions().Create(ctx, origExec); err != nil {
		t.Fatalf("seed command_execution: %v", err)
	}

	var summaryCalls []wire.ChatRequest
	mockLLM := &affinityMockClient{
		affinity: false,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			summaryCalls = append(summaryCalls, req)
			idx := len(summaryCalls)
			return &wire.ChatResponse{
				Model:      "gpt-4o",
				StopReason: wire.StopReasonStop,
				Blocks: []wire.ContentBlock{{
					Type: wire.BlockTypeText,
					Text: fmt.Sprintf("## 1. 排查目标与故障现象\nROLLUP_SUMMARY_V%d\n## 2. 当前作用域节点与拓扑状态\nnode-1\n## 3. 已确认事实与关键证据\n磁盘95%%\n## 4. 已执行的变更操作（L2/L3）与结果\n无\n## 5. 已排除的假设\n无\n## 6. 待办排查/修复下一步\n继续检查", idx),
				}},
			}, nil
		},
	}

	now := base.Add(10 * time.Second)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: mockLLM,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Rollup #1.
	res1, err := orch.CompactSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("CompactSession #1: %v", err)
	}
	if res1.RollupCount != 1 || res1.AnchorMessageID == "" {
		t.Fatalf("unexpected rollup #1 result: %+v", res1)
	}
	if len(summaryCalls) != 1 {
		t.Fatalf("expected 1 summarizer call, got %d", len(summaryCalls))
	}
	// Verify PromptCaching=false and Tools=nil on summarizer call.
	if summaryCalls[0].PromptCaching == nil || *summaryCalls[0].PromptCaching {
		t.Fatalf("summarizer request MUST set PromptCaching=false")
	}
	if len(summaryCalls[0].Tools) != 0 {
		t.Fatalf("summarizer request MUST set Tools=nil")
	}
	// First rollup input must include EARLIEST_UNIQUE_MARKER_1, and must NOT contain pre-freeze leading system divider.
	firstInput := summaryCalls[0].Messages[0].Blocks[0].Text
	if !strings.Contains(firstInput, "EARLIEST_UNIQUE_MARKER_1") {
		t.Fatalf("rollup #1 input missing earliest archived message: %s", firstInput)
	}
	if strings.Contains(firstInput, "msg_prefreeze_sys") {
		t.Fatalf("rollup #1 should skip pre-freeze leading system divider")
	}

	// Append newer messages after Anchor #1.
	batch2 := []*store.Message{
		{ID: "m7", SessionID: sess.ID, Role: store.RoleUser, Content: "PHASE4_MARKER " + pad, CreatedAt: base.Add(20 * time.Second)},
		{ID: "m8", SessionID: sess.ID, Role: store.RoleAssistant, Content: "分析阶段四 " + pad, CreatedAt: base.Add(21 * time.Second)},
		{ID: "m9", SessionID: sess.ID, Role: store.RoleUser, Content: "PHASE5_MARKER " + pad, CreatedAt: base.Add(22 * time.Second)},
		{ID: "m10", SessionID: sess.ID, Role: store.RoleAssistant, Content: "分析阶段五 " + pad, CreatedAt: base.Add(23 * time.Second)},
	}
	for _, m := range batch2 {
		if err := st.Messages().Create(ctx, m); err != nil {
			t.Fatalf("seed %s: %v", m.ID, err)
		}
	}

	// Rollup #2: MUST fold ONLY [prevSummary + messages after Anchor #1], NEVER re-reading m1 (EARLIEST_UNIQUE_MARKER_1)!
	now = base.Add(30 * time.Second)
	res2, err := orch.CompactSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("CompactSession #2: %v", err)
	}
	if res2.RollupCount != 2 {
		t.Fatalf("expected RollupCount=2, got %d", res2.RollupCount)
	}
	secondInput := summaryCalls[1].Messages[0].Blocks[0].Text
	if !strings.Contains(secondInput, "ROLLUP_SUMMARY_V1") {
		t.Fatalf("rollup #2 must include previous summary ROLLUP_SUMMARY_V1, got: %s", secondInput)
	}
	if strings.Contains(secondInput, "EARLIEST_UNIQUE_MARKER_1") {
		t.Fatalf("rollup #2 MUST NOT re-scan messages before Anchor #1; leaked EARLIEST_UNIQUE_MARKER_1")
	}

	// Verify messages & command_executions tables are 100% untouched (zero deletions, zero modifications).
	allMsgs, err := st.Messages().ListBySession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	wantTotalMsgs := 1 + len(batch1) + len(batch2) // preFreezeSys + batch1 + batch2 (NO divider rows inserted!)
	if len(allMsgs) != wantTotalMsgs {
		t.Fatalf("messages count = %d, want %d (must be non-destructive and insert no extra rows)", len(allMsgs), wantTotalMsgs)
	}
	allExecs, err := st.CommandExecutions().ListBySession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListBySession executions: %v", err)
	}
	if len(allExecs) != 1 || allExecs[0].ID != origExec.ID || allExecs[0].OutputText != origExec.OutputText {
		t.Fatalf("command_executions altered after rollup: %+v", allExecs)
	}
}

func TestRollupProactiveAndErrContextLengthAutoRecovery(t *testing.T) {
	t.Run("proactive_high_watermark_trigger", func(t *testing.T) {
		ctx := context.Background()
		st := openRollupTestStore(t)
		disp := newMockDispatcher()
		disp.SetNodeOnline("node-1", "")

		_ = st.Nodes().Create(ctx, &store.Node{ID: "node-1", Name: "web-01", SecretHash: store.HashNodeSecret("s"), Status: store.NodeStatusOnline})
		prov := &store.LLMProvider{
			ID: "prov-16k", Name: "Small 16K", ProviderType: store.ProviderTypeOpenAI,
			WireAPI: store.WireAPIOpenAIChat, AuthType: store.AuthTypeAPIKey,
			BaseURL: "https://api.openai.com/v1", ModelID: "gpt-4o",
			ExtraConfigJSON: `{"context_window":16384,"max_tokens":2048}`, IsDefault: true,
		}
		_ = st.LLMProviders().Create(ctx, prov)
		sess := &store.Session{ID: "sess_proactive", Title: "Proactive Rollup", LLMProviderID: &prov.ID}
		_ = st.Sessions().Create(ctx, sess)
		_ = st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-1", ColorToken: "blue", AddedAt: time.Now().UTC()})

		// Seed enough messages to exceed HighWatermark of 16384 (12288 tokens).
		base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		chunk := strings.Repeat("Z", 12000) // ~3000 tokens each
		for i := 0; i < 5; i++ {
			role := store.RoleUser
			if i%2 == 1 {
				role = store.RoleAssistant
			}
			_ = st.Messages().Create(ctx, &store.Message{
				ID: fmt.Sprintf("pm_%d", i), SessionID: sess.ID, Role: role,
				Content: fmt.Sprintf("STEP_%d %s", i, chunk), CreatedAt: base.Add(time.Duration(i) * time.Second),
			})
		}

		var events []Event
		var mu sync.Mutex
		mockLLM := &affinityMockClient{
			affinity: true,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					// Rollup summarizer call.
					return &wire.ChatResponse{
						Model:      "gpt-4o",
						StopReason: wire.StopReasonStop,
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "## 1. 排查目标与故障现象\n主动归档摘要"}},
					}, nil
				}
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已完成排障。"}},
					Usage:      &wire.TokenUsage{InputTokens: 4000, OutputTokens: 50, TotalTokens: 4050},
				}, nil
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:            st,
			Dispatcher:       disp,
			Guard:            guard.NewDefault(),
			UnifiedLLMClient: mockLLM,
			EventSink: func(ev Event) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		res, err := orch.RunTurn(ctx, sess.ID, "总结现状", RunOptions{})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Status != RunStatusCompleted {
			t.Fatalf("unexpected status: %+v", res)
		}

		reqs := mockLLM.Requests()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 LLM calls (1 summarizer + 1 main turn), got %d", len(reqs))
		}
		if reqs[0].PromptCaching == nil || *reqs[0].PromptCaching || len(reqs[0].Tools) != 0 {
			t.Fatalf("call[0] should be no-cache tool-free summarizer, got caching=%v tools=%d", reqs[0].PromptCaching, len(reqs[0].Tools))
		}
		if len(reqs[1].Messages) == 0 || !strings.Contains(reqs[1].Messages[0].Blocks[0].Text, "<session_rollup_checkpoint>") {
			t.Fatalf("call[1] should start with injected rollup checkpoint, got: %+v", reqs[1].Messages)
		}

		var sawRollupSSE bool
		for _, ev := range events {
			if ev.Type == EventSessionRollupCompleted && ev.RollupCount == 1 && ev.RollupAnchorMessageID != "" {
				sawRollupSSE = true
			}
		}
		if !sawRollupSSE {
			t.Fatalf("expected session_rollup_completed SSE event")
		}
	})

	t.Run("passive_err_context_length_recovery_and_max_once_guard", func(t *testing.T) {
		ctx := context.Background()
		st := openRollupTestStore(t)
		disp := newMockDispatcher()
		_ = st.Nodes().Create(ctx, &store.Node{ID: "node-1", Name: "web-01", SecretHash: store.HashNodeSecret("s"), Status: store.NodeStatusOnline})
		sess := &store.Session{ID: "sess_passive", Title: "Passive Recovery"}
		_ = st.Sessions().Create(ctx, sess)
		_ = st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-1", ColorToken: "blue", AddedAt: time.Now().UTC()})

		base := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
		for i := 0; i < 6; i++ {
			role := store.RoleUser
			if i%2 == 1 {
				role = store.RoleAssistant
			}
			_ = st.Messages().Create(ctx, &store.Message{
				ID: fmt.Sprintf("rec_%d", i), SessionID: sess.ID, Role: role,
				Content: fmt.Sprintf("msg %d %s", i, strings.Repeat("k", 800)), CreatedAt: base.Add(time.Duration(i) * time.Second),
			})
		}

		// Case 1: First main call returns ErrContextLength -> passive rollup runs -> retry succeeds!
		mainCalls := 0
		summaryCalls := 0
		mockLLM := &affinityMockClient{
			affinity: false,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					summaryCalls++
					return &wire.ChatResponse{
						Model:      "gpt-4o",
						StopReason: wire.StopReasonStop,
						Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "## 1. 排查目标与故障现象\n被动自愈摘要"}},
					}, nil
				}
				mainCalls++
				if mainCalls == 1 {
					return nil, fmt.Errorf("context window exceeded: %w", wire.ErrContextLength)
				}
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "自愈后回答成功"}},
				}, nil
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:            st,
			Dispatcher:       disp,
			Guard:            guard.NewDefault(),
			UnifiedLLMClient: mockLLM,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		res, err := orch.RunTurn(ctx, sess.ID, "继续分析", RunOptions{})
		if err != nil {
			t.Fatalf("RunTurn passive recovery failed: %v", err)
		}
		if res.FinalContent != "自愈后回答成功" || summaryCalls != 1 || mainCalls != 2 {
			t.Fatalf("unexpected recovery stats: content=%q summaryCalls=%d mainCalls=%d", res.FinalContent, summaryCalls, mainCalls)
		}

		// Case 2: Persistent ErrContextLength must stop after at most 1 recovery attempt (no infinite loop).
		sess2 := &store.Session{ID: "sess_passive_loop_guard", Title: "Loop Guard"}
		_ = st.Sessions().Create(ctx, sess2)
		for i := 0; i < 6; i++ {
			role := store.RoleUser
			if i%2 == 1 {
				role = store.RoleAssistant
			}
			_ = st.Messages().Create(ctx, &store.Message{
				ID: fmt.Sprintf("lg_%d", i), SessionID: sess2.ID, Role: role,
				Content: fmt.Sprintf("msg %d %s", i, strings.Repeat("m", 800)), CreatedAt: base.Add(time.Duration(i) * time.Second),
			})
		}
		alwaysTooLongMain := 0
		alwaysTooLongSummary := 0
		mockAlwaysFail := &affinityMockClient{
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					alwaysTooLongSummary++
					return &wire.ChatResponse{
						Model: "gpt-4o", StopReason: wire.StopReasonStop,
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "## 1. 排查目标与故障现象\n摘要"}},
					}, nil
				}
				alwaysTooLongMain++
				return nil, fmt.Errorf("still too long: %w", wire.ErrContextLength)
			},
		}
		_, err = orch.RunTurn(ctx, sess2.ID, "再试一次", RunOptions{UnifiedLLMClient: mockAlwaysFail})
		if !errors.Is(err, wire.ErrContextLength) {
			t.Fatalf("expected ErrContextLength after 1 recovery attempt, got %v", err)
		}
		if alwaysTooLongSummary != 1 || alwaysTooLongMain != 2 {
			t.Fatalf("expected exactly 1 recovery rollup and 2 main calls, got summary=%d main=%d", alwaysTooLongSummary, alwaysTooLongMain)
		}
	})
}

func TestRollupSmallContextWindowGuard(t *testing.T) {
	// Windows < 8192 MUST disable automatic rollup.
	for _, small := range []int{0, 1024, 4096, 8191} {
		eligible, _, _, _ := ComputeRollupWatermarks(small, 1024)
		if eligible {
			t.Fatalf("contextWindow=%d must NOT be eligible for auto rollup", small)
		}
		if small > 0 {
			budget := providers.ComputeContextBudget(small, small, 1024, false)
			if budget.AutoRollupEligible {
				t.Fatalf("ComputeContextBudget(%d).AutoRollupEligible should be false", small)
			}
		}
	}

	// Windows >= 8192 MUST strictly preserve 0 < keepRecentTokens < highWatermark < contextWindow
	// and ensure highWatermark - keepRecentTokens >= keepRecentTokens (hysteresis gap prevents thrashing).
	testWindows := []int{8192, 16384, 32768, 65536, 128000, 200000, 1000000}
	testMaxTokens := []int{0, 1024, 4096, 8192, 16384, 32768}
	for _, cw := range testWindows {
		for _, mt := range testMaxTokens {
			eligible, reserve, hw, keep := ComputeRollupWatermarks(cw, mt)
			if !eligible {
				t.Fatalf("cw=%d mt=%d should be eligible", cw, mt)
			}
			if !(0 < keep && keep < hw && hw < cw) {
				t.Fatalf("invariant violated for cw=%d mt=%d: reserve=%d keep=%d hw=%d", cw, mt, reserve, keep, hw)
			}
			if keep > hw/2 {
				t.Fatalf("hysteresis gap violated for cw=%d mt=%d: keep=%d > hw/2=%d", cw, mt, keep, hw/2)
			}
		}
	}

	// Verify proactive rollup does NOT trigger in Orchestrator when ContextWindow < 8192.
	ctx := context.Background()
	st := openRollupTestStore(t)
	disp := newMockDispatcher()
	prov := &store.LLMProvider{
		ID: "prov-4k", Name: "Tiny 4K", ProviderType: store.ProviderTypeOllamaPro,
		WireAPI: store.WireAPIOllamaChat, AuthType: store.AuthTypeNone,
		BaseURL: "http://127.0.0.1:11434", ModelID: "tiny",
		ExtraConfigJSON: `{"context_window":4096,"num_ctx":4096}`, IsDefault: true,
	}
	_ = st.LLMProviders().Create(ctx, prov)
	sess := &store.Session{ID: "sess_4k", Title: "Small Window", LLMProviderID: &prov.ID}
	_ = st.Sessions().Create(ctx, sess)

	base := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		role := store.RoleUser
		if i%2 == 1 {
			role = store.RoleAssistant
		}
		_ = st.Messages().Create(ctx, &store.Message{
			ID: fmt.Sprintf("sm_%d", i), SessionID: sess.ID, Role: role,
			Content: strings.Repeat("S", 4000), CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
	}

	mockLLM := &affinityMockClient{
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			if req.PromptCaching != nil && !*req.PromptCaching {
				t.Errorf("proactive rollup MUST NOT run when context_window < 8192")
			}
			return &wire.ChatResponse{
				Model: "tiny", StopReason: wire.StopReasonStop,
				Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
			}, nil
		},
	}
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	if _, err := orch.RunTurn(ctx, sess.ID, "hello", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(mockLLM.Requests()) != 1 {
		t.Fatalf("expected exactly 1 call (no proactive rollup), got %d", len(mockLLM.Requests()))
	}
}

func TestRollupRefreshesStaticSnapshotAndBumpsAffinityEpoch(t *testing.T) {
	ctx := context.Background()
	st := openRollupTestStore(t)
	disp := newMockDispatcher()
	disp.SetNodeOnline("node-1", "")
	disp.SetNodeOnline("node-2", "")

	_ = st.Nodes().Create(ctx, &store.Node{ID: "node-1", Name: "web-01", SecretHash: store.HashNodeSecret("s1"), Status: store.NodeStatusOnline})
	_ = st.Nodes().Create(ctx, &store.Node{ID: "node-2", Name: "db-02", SecretHash: store.HashNodeSecret("s2"), Status: store.NodeStatusOnline, NodeContext: "PostgreSQL 16 主库"})

	runCase := func(t *testing.T, name string, supportsAffinity bool) {
		t.Helper()
		sess := &store.Session{ID: "sess_snap_" + name, Title: name}
		_ = st.Sessions().Create(ctx, sess)
		_ = st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-1", ColorToken: "blue", AddedAt: time.Now().UTC()})

		// Freeze old snapshot with only node-1 and old GlobalContext.
		_ = st.Settings().Set(ctx, &store.Setting{Key: store.SettingKeyGlobalContext, ValueJSON: `"OLD_GLOBAL_PREF"`, UpdatedAt: time.Now().UTC()})
		_ = st.Sessions().FreezePromptSnapshot(ctx, sess.ID, "OLD_FROZEN_SNAPSHOT", `{"v":1,"global_context_hash":"old","known_nodes":{"node-1":"old"}}`, time.Now().UTC())

		// Update GlobalContext and bind node-2 before Rollup.
		_ = st.Settings().Set(ctx, &store.Setting{Key: store.SettingKeyGlobalContext, ValueJSON: `"NEW_GLOBAL_PREF_ROLLUP"`, UpdatedAt: time.Now().UTC()})
		_ = st.Sessions().AddNode(ctx, &store.SessionNode{SessionID: sess.ID, NodeID: "node-2", ColorToken: "purple", AddedAt: time.Now().UTC()})

		base := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
		for i := 0; i < 6; i++ {
			role := store.RoleUser
			if i%2 == 1 {
				role = store.RoleAssistant
			}
			_ = st.Messages().Create(ctx, &store.Message{
				ID: fmt.Sprintf("%s_m%d", name, i), SessionID: sess.ID, Role: role,
				Content: fmt.Sprintf("msg %d %s", i, strings.Repeat("x", 1000)), CreatedAt: base.Add(time.Duration(i) * time.Second),
			})
		}

		var events []Event
		var mu sync.Mutex
		mockLLM := &affinityMockClient{
			affinity: supportsAffinity,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					Model: "gpt-4o", StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "## 1. 排查目标与故障现象\n刷新基线摘要"}},
				}, nil
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
			EventSink: func(ev Event) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		res, err := orch.CompactSession(ctx, sess.ID)
		if err != nil {
			t.Fatalf("CompactSession(%s): %v", name, err)
		}

		dbSess, err := st.Sessions().GetByID(ctx, sess.ID)
		if err != nil {
			t.Fatalf("GetByID: %v", err)
		}
		// Static snapshot MUST be refreshed to include NEW_GLOBAL_PREF_ROLLUP and node-2.
		if !strings.Contains(dbSess.SystemPromptSnapshot, "NEW_GLOBAL_PREF_ROLLUP") || !strings.Contains(dbSess.SystemPromptSnapshot, "PostgreSQL 16 主库") {
			t.Fatalf("expected refreshed system_prompt_snapshot with new GlobalContext and node-2, got: %s", dbSess.SystemPromptSnapshot)
		}

		stats := store.ParseSessionCacheStats(dbSess.CacheStatsJSON)
		var sawRollup, sawAffinityChanged bool
		for _, ev := range events {
			if ev.Type == EventSessionRollupCompleted {
				sawRollup = true
			}
			if ev.Type == EventSessionAffinityChanged {
				sawAffinityChanged = true
			}
		}
		if !sawRollup {
			t.Fatalf("expected EventSessionRollupCompleted")
		}

		if supportsAffinity {
			if dbSess.AffinityEpoch != 1 || res.AffinityEpoch != 1 || !res.AffinityBumped {
				t.Fatalf("expected affinity_epoch bumped to 1, got db=%d res=%+v", dbSess.AffinityEpoch, res)
			}
			if stats.LastEpochBumpReason != EpochBumpReasonRollupReset || stats.LastEpochBumpedAt == nil {
				t.Fatalf("expected last_epoch_bump_reason=rollup_reset, got %+v", stats)
			}
			if !sawAffinityChanged {
				t.Fatalf("expected EventSessionAffinityChanged when affinity channel bumps epoch")
			}
		} else {
			if dbSess.AffinityEpoch != 0 || res.AffinityEpoch != 0 || res.AffinityBumped {
				t.Fatalf("direct channel MUST NOT bump affinity_epoch, got db=%d res=%+v", dbSess.AffinityEpoch, res)
			}
			if stats.LastEpochBumpReason != "" {
				t.Fatalf("direct channel MUST NOT set last_epoch_bump_reason, got %+v", stats)
			}
			if sawAffinityChanged {
				t.Fatalf("direct channel MUST NOT emit EventSessionAffinityChanged")
			}
		}
	}

	t.Run("affinity_capable_channel", func(t *testing.T) { runCase(t, "affinity", true) })
	t.Run("direct_no_affinity_channel", func(t *testing.T) { runCase(t, "direct", false) })
}

func TestEstimateImageTokens_ResolutionsAndHybridContext(t *testing.T) {
	// Invalid / non-positive dimensions fall back conservatively to 1024.
	for _, tc := range [][2]int{{0, 0}, {-100, 500}, {500, 0}, {-1, -1}} {
		if got := EstimateImageTokens(tc[0], tc[1]); got != 1024 {
			t.Fatalf("EstimateImageTokens(%d,%d) = %d, want 1024", tc[0], tc[1], got)
		}
	}

	// Verify expected tile calculations & bounds across common screenshot resolutions.
	cases := []struct {
		name string
		w, h int
		want int
	}{
		{"small_dialog_400x300", 400, 300, 256},
		{"hd_720p_1280x720", 1280, 720, 1105},
		{"fhd_1080p_1920x1080", 1920, 1080, 1105},
		{"uhd_4k_3840x2160", 3840, 2160, 1105},
		{"tall_terminal_1080x4000", 1080, 4000, 1445},
		{"extreme_panorama_8000x800", 8000, 800, 765},
		{"square_2048x2048", 2048, 2048, 765},
	}
	for _, tc := range cases {
		got := EstimateImageTokens(tc.w, tc.h)
		if got < 256 || got > 2048 {
			t.Fatalf("%s (%dx%d): EstimateImageTokens = %d outside [256, 2048]", tc.name, tc.w, tc.h, got)
		}
		if got != tc.want {
			t.Fatalf("%s (%dx%d): EstimateImageTokens = %d, want %d", tc.name, tc.w, tc.h, got, tc.want)
		}
	}

	// Monotonicity on increasing square / landscape dimensions within standard range.
	if !(EstimateImageTokens(300, 300) <= EstimateImageTokens(1024, 768) &&
		EstimateImageTokens(1024, 768) <= EstimateImageTokens(1920, 1080)) {
		t.Fatalf("expected non-decreasing token estimates across 300x300 -> 1024x768 -> 1920x1080")
	}

	// Verify integration in EstimateUnifiedMessageTokens & EstimateHybridContextTokens
	// BEFORE upstream PromptTokens is received on first turn.
	blocksJSON, err := marshalMessageBlocks([]wire.ContentBlock{
		{Type: wire.BlockTypeImage, AttachmentID: "att_1", MIMEType: "image/png", Width: 1920, Height: 1080, SizeBytes: 400_000, Filename: "cpu.png"},
		{Type: wire.BlockTypeImage, AttachmentID: "att_2", MIMEType: "image/png", Width: 1280, Height: 720, SizeBytes: 300_000, Filename: "mem.png"},
		{Type: wire.BlockTypeText, Text: "分析截图"},
	}, nil)
	if err != nil {
		t.Fatalf("marshalMessageBlocks: %v", err)
	}
	userMsg := &store.Message{
		ID:         "msg_img_1",
		SessionID:  "sess_tok",
		Role:       store.RoleUser,
		Content:    "分析截图",
		BlocksJSON: blocksJSON,
		CreatedAt:  time.Now().UTC(),
	}
	wantImgTokens := EstimateImageTokens(1920, 1080) + EstimateImageTokens(1280, 720)
	msgTokens := EstimateStoreMessageTokens(userMsg)
	if msgTokens < wantImgTokens {
		t.Fatalf("EstimateStoreMessageTokens = %d, want >= %d (image tokens)", msgTokens, wantImgTokens)
	}

	hybridFirstTurn := EstimateHybridContextTokens("system prompt", &store.Session{ID: "sess_tok"}, []*store.Message{userMsg}, false, store.SessionCacheStats{})
	if hybridFirstTurn < wantImgTokens {
		t.Fatalf("EstimateHybridContextTokens (first turn before PromptTokens) = %d, want >= %d", hybridFirstTurn, wantImgTokens)
	}
}

func TestRollupImageOffload_TriggersAndPreventsTailLoop(t *testing.T) {
	ctx := context.Background()

	mkImageUserMsg := func(t *testing.T, id, sessID, text string, imgCount int, sizePerImg int64, filenamePrefix string, ts time.Time) *store.Message {
		t.Helper()
		blocks := make([]wire.ContentBlock, 0, imgCount+1)
		for i := 0; i < imgCount; i++ {
			fn := ""
			if filenamePrefix != "" {
				fn = fmt.Sprintf("%s_%d.png", filenamePrefix, i+1)
			}
			blocks = append(blocks, wire.ContentBlock{
				Type:         wire.BlockTypeImage,
				AttachmentID: fmt.Sprintf("att_%s_%d", id, i+1),
				MIMEType:     "image/png",
				Width:        1920,
				Height:       1080,
				SizeBytes:    sizePerImg,
				Filename:     fn,
			})
		}
		if text != "" {
			blocks = append(blocks, wire.ContentBlock{Type: wire.BlockTypeText, Text: text})
		}
		raw, err := marshalMessageBlocks(blocks, nil)
		if err != nil {
			t.Fatalf("marshal blocks: %v", err)
		}
		return &store.Message{
			ID:         id,
			SessionID:  sessID,
			Role:       store.RoleUser,
			Content:    text,
			BlocksJSON: raw,
			CreatedAt:  ts,
		}
	}

	stShared := openRollupTestStore(t)

	t.Run("anti_loop_all_images_in_protected_tail_never_triggers_rollup", func(t *testing.T) {
		st := stShared
		disp := newMockDispatcher()
		sess := &store.Session{ID: "sess_tail_loop", Title: "Anti Loop"}
		if err := st.Sessions().Create(ctx, sess); err != nil {
			t.Fatalf("create session: %v", err)
		}

		// Turn 1 & Turn 2 are pure text (archivable prefix has 0 images).
		// Turn 3 (recent tail) holds 4 * 5 MiB = 20 MiB > 16 MiB images.
		base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		_ = st.Messages().Create(ctx, &store.Message{ID: "m_u1", SessionID: sess.ID, Role: store.RoleUser, Content: "hello 1", CreatedAt: base})
		_ = st.Messages().Create(ctx, &store.Message{ID: "m_a1", SessionID: sess.ID, Role: store.RoleAssistant, Content: "reply 1", CreatedAt: base.Add(time.Second)})
		_ = st.Messages().Create(ctx, &store.Message{ID: "m_u2", SessionID: sess.ID, Role: store.RoleUser, Content: "hello 2", CreatedAt: base.Add(2 * time.Second)})
		_ = st.Messages().Create(ctx, &store.Message{ID: "m_a2", SessionID: sess.ID, Role: store.RoleAssistant, Content: "reply 2", CreatedAt: base.Add(3 * time.Second)})
		_ = st.Messages().Create(ctx, mkImageUserMsg(t, "m_u3", sess.ID, "4张大图", 4, 5*1024*1024, "tail", base.Add(4*time.Second)))

		history, _ := st.Messages().ListBySession(ctx, sess.ID)
		if trig, _, cnt, totalB := shouldTriggerImageRollup(history, DefaultRollupImageKeepRecentTurns); trig {
			t.Fatalf("expected anti-loop guard to block image rollup when all %d images (%d bytes) are in protected tail", cnt, totalB)
		}

		// Also verify end-to-end inside maybeProactiveRollup: ZERO summarizer calls!
		summaryCalls := 0
		mockLLM := &affinityMockClient{
			vision: true,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					summaryCalls++
				}
				return &wire.ChatResponse{
					Model: "gpt-4o", StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
				}, nil
			},
		}
		orch, err := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		rolled, err := orch.maybeProactiveRollup(ctx, sess.ID, resolvedLLM{client: mockLLM, modelID: "gpt-4o", contextWindow: 128_000}, nil)
		if err != nil {
			t.Fatalf("maybeProactiveRollup: %v", err)
		}
		if rolled || summaryCalls != 0 {
			t.Fatalf("anti-loop violated: rolled=%v summaryCalls=%d, want false / 0", rolled, summaryCalls)
		}
	})

	t.Run("image_bytes_threshold_offloads_old_images_and_skips_hydration_after_anchor", func(t *testing.T) {
		st := stShared
		disp := newMockDispatcher()
		rawAttStore, err := attachments.NewLocalStore(filepath.Join(t.TempDir(), "att"))
		if err != nil {
			t.Fatalf("NewLocalStore: %v", err)
		}
		countingStore := &countingAttachmentStore{inner: rawAttStore}

		sess := &store.Session{ID: "sess_img_offload", Title: "Image Offload"}
		if err := st.Sessions().Create(ctx, sess); err != nil {
			t.Fatalf("create session: %v", err)
		}

		// Seed real disk files for Turn 1 (old, archivable) and Turn 3 (recent, kept).
		oldAtt1, _ := seedDraftAttachment(t, st, countingStore, sess.ID, "att_old_1", "grafana-cpu.png", 1920, 1080)
		oldAtt2, _ := seedDraftAttachment(t, st, countingStore, sess.ID, "att_old_2", "", 1280, 720)
		keepAtt, _ := seedDraftAttachment(t, st, countingStore, sess.ID, "att_keep_1", "latest-log.png", 1024, 768)

		base := time.Now().UTC().Add(-10 * time.Minute)
		// Turn 1: 2 images (labeled as 5 MiB each in block metadata -> 10 MiB total) + assistant diagnosis.
		t1Blocks, _ := marshalMessageBlocks([]wire.ContentBlock{
			{Type: wire.BlockTypeImage, AttachmentID: oldAtt1.ID, MIMEType: "image/png", Width: 1920, Height: 1080, SizeBytes: 5 * 1024 * 1024, Filename: "grafana-cpu.png"},
			{Type: wire.BlockTypeImage, AttachmentID: oldAtt2.ID, MIMEType: "image/png", Width: 1280, Height: 720, SizeBytes: 5 * 1024 * 1024, Filename: ""},
			{Type: wire.BlockTypeText, Text: "第一轮监控截图"},
		}, nil)
		_ = st.Messages().Create(ctx, &store.Message{ID: "off_u1", SessionID: sess.ID, Role: store.RoleUser, Content: "第一轮监控截图", BlocksJSON: t1Blocks, CreatedAt: base})
		_ = st.Messages().Create(ctx, &store.Message{ID: "off_a1", SessionID: sess.ID, Role: store.RoleAssistant, Content: "截图显示 14:20 CPU 飙升至 98%", CreatedAt: base.Add(time.Second)})

		// Turn 2: 2 images (4 MiB each -> 8 MiB, cumulative 18 MiB > 16 MiB).
		t2Blocks, _ := marshalMessageBlocks([]wire.ContentBlock{
			{Type: wire.BlockTypeImage, AttachmentID: keepAtt.ID, MIMEType: "image/png", Width: 1024, Height: 768, SizeBytes: 8 * 1024 * 1024, Filename: "latest-log.png"},
			{Type: wire.BlockTypeText, Text: "第二轮日志截图"},
		}, nil)
		_ = st.Messages().Create(ctx, &store.Message{ID: "off_u2", SessionID: sess.ID, Role: store.RoleUser, Content: "第二轮日志截图", BlocksJSON: t2Blocks, CreatedAt: base.Add(2 * time.Second)})
		_ = st.Messages().Create(ctx, &store.Message{ID: "off_a2", SessionID: sess.ID, Role: store.RoleAssistant, Content: "日志显示连接池耗尽", CreatedAt: base.Add(3 * time.Second)})

		var summaryReqs []wire.ChatRequest
		var mainReqs []wire.ChatRequest
		mockLLM := &affinityMockClient{
			vision: true,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					summaryReqs = append(summaryReqs, req)
					return &wire.ChatResponse{
						Model: "gpt-4o", StopReason: wire.StopReasonStop,
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "## 1. 排查目标与故障现象\nCPU 98% 飙升\n## 2. 当前作用域节点与拓扑状态\n无\n## 3. 已确认事实与关键证据\n14:20 CPU 飙升至 98%\n## 4. 已执行的变更操作（L2/L3）与结果\n无\n## 5. 已排除的假设\n无\n## 6. 待办排查/修复下一步\n检查连接池"}},
					}, nil
				}
				mainReqs = append(mainReqs, req)
				return &wire.ChatResponse{
					Model: "gpt-4o", StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "收到，基于检查点继续分析。"}},
				}, nil
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store: st, Attachments: countingStore, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: mockLLM,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		// Turn 3 text turn triggers proactive image-offload Rollup (18 MiB > 16 MiB, Turn 1 is archivable!).
		if _, err := orch.RunTurn(ctx, sess.ID, "第三轮继续分析", RunOptions{}); err != nil {
			t.Fatalf("Turn 3 RunTurn: %v", err)
		}

		if len(summaryReqs) != 1 {
			t.Fatalf("expected exactly 1 proactive image-offload rollup summarization call, got %d", len(summaryReqs))
		}
		// Verify summarizer received text metadata placeholders and ZERO raw image blocks!
		sumReq := summaryReqs[0]
		sumText := ""
		for _, m := range sumReq.Messages {
			for _, b := range m.Blocks {
				if b.Type == wire.BlockTypeImage || b.ImageBase64 != "" || len(b.ImageData) > 0 {
					t.Fatalf("rollup summarizer MUST NOT receive raw image blocks: %+v", b)
				}
				sumText += b.Text
			}
		}
		if !strings.Contains(sumText, "[用户上传图片: grafana-cpu.png, 1920x1080]") {
			t.Fatalf("summarizer input missing named image placeholder: %s", sumText)
		}
		if !strings.Contains(sumText, "[用户上传图片: 1280x720]") {
			t.Fatalf("summarizer input missing unnamed image placeholder: %s", sumText)
		}

		// Verify anchor advanced to off_u2, old Turn 1 files were NEVER opened for hydration,
		// kept Turn 2 image WAS hydrated, and old disk files remain intact for UI history viewing!
		updatedSess, _ := st.Sessions().GetByID(ctx, sess.ID)
		if updatedSess.RollupAnchorMessageID != "off_u2" {
			t.Fatalf("RollupAnchorMessageID = %q, want off_u2", updatedSess.RollupAnchorMessageID)
		}
		if countingStore.OpenCountFor(oldAtt1.StorageKey) != 0 || countingStore.OpenCountFor(oldAtt2.StorageKey) != 0 {
			t.Fatalf("archived Turn 1 images must NOT be hydrated from disk after rollup: old1=%d old2=%d",
				countingStore.OpenCountFor(oldAtt1.StorageKey), countingStore.OpenCountFor(oldAtt2.StorageKey))
		}
		if countingStore.OpenCountFor(keepAtt.StorageKey) != 1 {
			t.Fatalf("active Turn 2 image should be hydrated exactly once, got %d", countingStore.OpenCountFor(keepAtt.StorageKey))
		}
		if rc, openErr := rawAttStore.Open(ctx, oldAtt1.StorageKey); openErr != nil {
			t.Fatalf("archived image file must remain on disk for history replay: %v", openErr)
		} else {
			_ = rc.Close()
		}
	})

	t.Run("image_count_over_12_triggers_rollup", func(t *testing.T) {
		base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		// 4 turns * 4 tiny images = 16 images (> 12), total bytes tiny (< 16 MiB).
		var hist []*store.Message
		for turn := 1; turn <= 4; turn++ {
			hist = append(hist,
				mkImageUserMsg(t, fmt.Sprintf("cnt_u%d", turn), "sess_cnt", "check", 4, 10*1024, "tiny", base.Add(time.Duration(turn*2)*time.Second)),
				&store.Message{ID: fmt.Sprintf("cnt_a%d", turn), SessionID: "sess_cnt", Role: store.RoleAssistant, Content: "ok", CreatedAt: base.Add(time.Duration(turn*2+1) * time.Second)},
			)
		}
		trig, cutIdx, cnt, _ := shouldTriggerImageRollup(hist, DefaultRollupImageKeepRecentTurns)
		if !trig || cnt != 16 || cutIdx <= 0 {
			t.Fatalf("expected >12 images across 4 turns to trigger image rollup: trig=%v cutIdx=%d cnt=%d", trig, cutIdx, cnt)
		}
	})
}
