package ai

import (
	"context"
	"errors"
	"fmt"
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

func TestBUG01_SameMillisecondToolFail_TransformAndRollupSafeCut(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	// Freeze clock so assistant(tool_call) and fast-failing tool(tool_result) land in the exact same millisecond.
	fixedTime := time.Date(2026, 12, 22, 10, 0, 0, 500000000, time.UTC)
	disp.SetNodeStatus("node_app", store.NodeStatusOffline)

	var secondReqMessages []wire.UnifiedMessage
	llm := &mockUnifiedLLMClient{
		steps: []unifiedStepFn{
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					ID:         "resp_1",
					Model:      "gpt-4o",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_fast_fail_1",
							ToolName:   ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_app","command":"uptime","reason":"check"}`,
						},
					},
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeOpenAI,
						WireAPI:      store.WireAPIOpenAIChat,
						ModelID:      "gpt-4o",
					},
				}, nil
			},
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				secondReqMessages = append([]wire.UnifiedMessage(nil), req.Messages...)
				return &wire.ChatResponse{
					ID:         "resp_2",
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "node_app is offline."},
					},
				}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: llm,
		Now:              func() time.Time { return fixedTime },
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Run 10 rounds at the exact same millisecond to eliminate any 50/50 random ID luck.
	for i := 0; i < 10; i++ {
		llm.mu.Lock()
		llm.idx = 0
		llm.mu.Unlock()
		if _, err := orch.RunTurn(ctx, sessionID, "check node_app", RunOptions{}); err != nil {
			t.Fatalf("round %d RunTurn: %v", i, err)
		}
	}

	// Verify DB messages always keep assistant(tool_call) strictly before tool(tool_result).
	msgs, err := st.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role == store.RoleTool {
			if i == 0 || msgs[i-1].Role != store.RoleAssistant {
				t.Fatalf("tool message at index %d (id=%s) is not immediately preceded by assistant message", i, msgs[i].ID)
			}
		}
	}

	// Verify wire.TransformMessages produces ZERO synthetic orphan tool results.
	for _, m := range secondReqMessages {
		for _, b := range m.Blocks {
			if b.Type == wire.BlockTypeToolResult && strings.Contains(b.ToolResultText, "命令未返回结果") {
				t.Fatalf("unexpected synthetic orphan tool result produced by wire.TransformMessages: %+v", b)
			}
		}
	}

	// Verify Rollup safe cut point never splits an assistant(tool_call) / tool(tool_result) group.
	cutIdx, err := selectSafeRollupCut(msgs, 50)
	if err != nil {
		t.Fatalf("selectSafeRollupCut failed: %v", err)
	}
	if cutIdx >= len(msgs) || msgs[cutIdx].Role == store.RoleTool {
		t.Fatalf("selectSafeRollupCut selected unsafe index %d (role=%v)", cutIdx, msgs[cutIdx].Role)
	}
}

func TestBUG04_RemoveNodeWhilePending_MustBlockDispatchOnApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	var (
		dispatchMu      sync.Mutex
		dispatchedNodes []string
	)
	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		dispatchMu.Lock()
		dispatchedNodes = append(dispatchedNodes, nodeID)
		dispatchMu.Unlock()
		return execBehavior{
			result: hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: "success", ExitCode: 0},
		}
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					Content: "准备重启 nginx",
					ToolCalls: []ToolCall{
						toolCallJSON("tc_l2_remove", "node_app", "systemctl restart nginx", "重启服务"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "已收到反馈。"}, nil
			},
		},
	}

	approvalCh := make(chan PendingApproval, 4)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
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

	runDone := make(chan error, 1)
	go func() {
		_, err := orch.RunTurn(ctx, sessionID, "重启 node_app 的 nginx", RunOptions{})
		runDone <- err
	}()

	var pending PendingApproval
	select {
	case pending = <-approvalCh:
	case err := <-runDone:
		t.Fatalf("RunTurn ended before approval: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for pending approval")
	}

	// Remove node_app from session scope while approval is pending!
	if err := st.Sessions().RemoveNode(ctx, sessionID, "node_app"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}

	// Attempt to approve the pending task for the now-removed node.
	// SubmitApproval MUST reject it and MUST NEVER dispatch to node_app!
	submitErr := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID: pending.TaskID,
		Action: ApprovalActionApprove,
	})
	if submitErr == nil {
		t.Fatalf("BUG-04 reproduced: SubmitApproval succeeded for removed node %q", pending.NodeID)
	}

	// Wait for the turn to complete (it should receive the revoked tool error and finish cleanly).
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunTurn returned error after approval revocation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunTurn hung after SubmitApproval rejected removed node")
	}

	dispatchMu.Lock()
	defer dispatchMu.Unlock()
	if len(dispatchedNodes) != 0 {
		t.Fatalf("BUG-04 reproduced: command was still dispatched to removed nodes: %v", dispatchedNodes)
	}
}

func TestBUG04_ScopeGenerationAndPendingRevocation(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	sessBefore, err := st.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetByID before: %v", err)
	}
	if err := st.Sessions().RemoveNode(ctx, sessionID, "node_app"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	sessAfter, err := st.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetByID after: %v", err)
	}
	if sessAfter.ScopeGeneration <= sessBefore.ScopeGeneration {
		t.Fatalf("expected ScopeGeneration to increment on RemoveNode: before=%d after=%d",
			sessBefore.ScopeGeneration, sessAfter.ScopeGeneration)
	}
}

func TestBUG05_MaxStepsCannotOverrideProviderOrGlobalCap(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	// Create provider with MaxToolSteps = 3 and bind to session.
	prov := &store.LLMProvider{
		ID:              "llm_bug05_cap",
		Name:            "Capped Provider",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.com/v1",
		ModelID:         "gpt-4o",
		Temperature:     0.1,
		MaxToolSteps:    3,
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}
	if err := st.LLMProviders().Create(ctx, prov); err != nil {
		t.Fatalf("Create provider: %v", err)
	}
	sess, err := st.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	sess.LLMProviderID = &prov.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("Update session: %v", err)
	}

	// LLM always returns an L1 tool call for 20 steps.
	steps := make([]scriptStepFn, 0, 20)
	for i := 0; i < 20; i++ {
		idx := i
		steps = append(steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
			return &ChatResponse{
				ToolCalls: []ToolCall{toolCallJSON(fmt.Sprintf("tc_step_%d", idx), "node_app", "uptime", "check")},
			}, nil
		})
	}
	llm := &mockLLMClient{steps: steps}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Attempt to override max_steps to 500 (must be clamped to provider's 3!).
	res, err := orch.RunTurn(ctx, sessionID, "loop check", RunOptions{MaxSteps: 500, LLMClient: llm})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Status != RunStatusPausedStepLimit {
		t.Fatalf("Status = %q, want %q", res.Status, RunStatusPausedStepLimit)
	}
	if res.StepsUsed != 3 {
		t.Fatalf("BUG-05 reproduced: client MaxSteps=500 overrode provider cap 3 (StepsUsed=%d)", res.StepsUsed)
	}
}

func TestBUG05_ContinueRequiresPausedStateAndEnforcesContinueLimit(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	loopSteps := make([]scriptStepFn, 0, 10)
	for i := 0; i < 10; i++ {
		idx := i
		loopSteps = append(loopSteps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
			return &ChatResponse{
				ToolCalls: []ToolCall{toolCallJSON(fmt.Sprintf("tc_cont_%d", idx), "node_app", "uptime", "check")},
			}, nil
		})
	}
	llm := &mockLLMClient{steps: loopSteps}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:           st,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		LLMClient:       llm,
		DefaultMaxSteps: 1,
		MaxContinueRuns: 2,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// 1) Calling ContinueTurn on a fresh session (never paused) MUST fail with ErrSessionNotPaused.
	if _, err := orch.ContinueTurn(ctx, sessionID, 5, RunOptions{LLMClient: llm}); !errors.Is(err, ErrSessionNotPaused) {
		t.Fatalf("ContinueTurn on unpaused session err = %v, want ErrSessionNotPaused", err)
	}

	// 2) RunTurn hits step limit (1 step) -> paused_step_limit.
	res, err := orch.RunTurn(ctx, sessionID, "start loop", RunOptions{LLMClient: llm})
	if err != nil || res.Status != RunStatusPausedStepLimit {
		t.Fatalf("RunTurn = (%+v, %v), want paused_step_limit", res, err)
	}

	// 3) Continue #1 & #2 succeed (extraSteps=500 clamped to provider/default limit=1).
	for c := 1; c <= 2; c++ {
		cres, cerr := orch.ContinueTurn(ctx, sessionID, 500, RunOptions{LLMClient: llm})
		if cerr != nil {
			t.Fatalf("ContinueTurn #%d failed: %v", c, cerr)
		}
		if cres.Status != RunStatusPausedStepLimit || cres.StepsUsed != 1 {
			t.Fatalf("ContinueTurn #%d = %+v, want paused_step_limit with StepsUsed=1", c, cres)
		}
	}

	// 4) Continue #3 MUST fail with ErrContinueLimitExceeded.
	if _, err := orch.ContinueTurn(ctx, sessionID, 1, RunOptions{LLMClient: llm}); !errors.Is(err, ErrContinueLimitExceeded) {
		t.Fatalf("ContinueTurn #3 err = %v, want ErrContinueLimitExceeded", err)
	}
}

func TestBUG05_SingleTurnToolCallsCapAndBoundedConcurrency(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	// Subtest 1: Returning 25 tool_calls in a single assistant turn MUST be rejected without dispatching.
	manyCalls := make([]ToolCall, 25)
	for i := range manyCalls {
		manyCalls[i] = toolCallJSON(fmt.Sprintf("tc_flood_%d", i), "node_app", "uptime", "flood")
	}
	floodLLM := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{ToolCalls: manyCalls}, nil
			},
		},
	}
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  floodLLM,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	if _, err := orch.RunTurn(ctx, sessionID, "flood test", RunOptions{LLMClient: floodLLM}); err == nil {
		t.Fatalf("BUG-05 reproduced: 25 tool_calls in single turn were allowed instead of rejected")
	}

	// Subtest 2: 10 tool_calls (within cap) must be concurrency-bounded (<= 4 in-flight at once).
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		inFlight.Add(-1)
		return execBehavior{
			result: hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: "success", ExitCode: 0},
		}
	}

	tenCalls := make([]ToolCall, 10)
	for i := range tenCalls {
		tenCalls[i] = toolCallJSON(fmt.Sprintf("tc_conc_%d", i), "node_app", "uptime", "conc")
	}
	concLLM := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{ToolCalls: tenCalls}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}
	if _, err := orch.RunTurn(ctx, sessionID, "concurrency test", RunOptions{LLMClient: concLLM}); err != nil {
		t.Fatalf("RunTurn concurrency test: %v", err)
	}
	if peak := maxInFlight.Load(); peak > 4 {
		t.Fatalf("BUG-05 reproduced: peak concurrent tool_calls = %d, want <= 4", peak)
	}
}
