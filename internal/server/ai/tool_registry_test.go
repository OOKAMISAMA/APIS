package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type stubTool struct {
	name string
	desc string
	exec func(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error)
}

func (s *stubTool) Name() string { return s.name }
func (s *stubTool) Definition() wire.ToolDefinition {
	return wire.ToolDefinition{
		Name:        s.name,
		Description: s.desc,
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}
func (s *stubTool) Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
	if s.exec != nil {
		return s.exec(ctx, call)
	}
	return ToolExecutionOutcome{Text: "ok:" + s.name}, nil
}

func TestToolRegistryDeterministicASCIISorting(t *testing.T) {
	names := []string{"zeta_tool", "alpha_tool", "Beta_tool", "execute_command", "a_tool"}
	wantOrder := []string{"Beta_tool", "a_tool", "alpha_tool", "execute_command", "zeta_tool"}

	reg, err := NewToolRegistry()
	if err != nil {
		t.Fatalf("NewToolRegistry: %v", err)
	}
	for _, n := range names {
		if err := reg.Register(&stubTool{name: n, desc: "desc-" + n}); err != nil {
			t.Fatalf("Register %q: %v", n, err)
		}
	}

	// Verify deterministic ASCII order across repeated calls.
	var firstBytes []byte
	for i := 0; i < 50; i++ {
		defs := reg.Definitions()
		gotNames := reg.Names()
		if len(defs) != len(wantOrder) || len(gotNames) != len(wantOrder) {
			t.Fatalf("len mismatch: defs=%d names=%d want=%d", len(defs), len(gotNames), len(wantOrder))
		}
		for idx, want := range wantOrder {
			if defs[idx].Name != want {
				t.Fatalf("iter %d defs[%d].Name = %q, want %q", i, idx, defs[idx].Name, want)
			}
			if gotNames[idx] != want {
				t.Fatalf("iter %d names[%d] = %q, want %q", i, idx, gotNames[idx], want)
			}
		}
		raw, err := json.Marshal(defs)
		if err != nil {
			t.Fatalf("marshal defs: %v", err)
		}
		if firstBytes == nil {
			firstBytes = raw
		} else if !bytes.Equal(firstBytes, raw) {
			t.Fatalf("non-deterministic Definitions serialization on iter %d", i)
		}
	}
}

func TestToolRegistryValidationAndConcurrency(t *testing.T) {
	reg, err := NewToolRegistry()
	if err != nil {
		t.Fatalf("NewToolRegistry: %v", err)
	}

	if err := reg.Register(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("register nil err = %v, want ErrInvalidConfig", err)
	}
	if err := reg.Register(&stubTool{name: "   "}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("register empty name err = %v, want ErrInvalidConfig", err)
	}
	if err := reg.Register(&stubTool{name: "dup_tool"}); err != nil {
		t.Fatalf("first register failed: %v", err)
	}
	if err := reg.Register(&stubTool{name: "dup_tool"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("duplicate register err = %v, want ErrInvalidConfig", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			_ = reg.Register(&stubTool{name: fmt.Sprintf("tool_%02d", id)})
		}(i)
		go func() {
			defer wg.Done()
			_ = reg.Definitions()
			_, _ = reg.Lookup("dup_tool")
			_ = reg.Names()
		}()
	}
	wg.Wait()
}

type captureToolSink struct {
	mu     sync.Mutex
	events []store.ToolUsageEvent
}

func (c *captureToolSink) Record(ev store.ToolUsageEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *captureToolSink) Snapshot() []store.ToolUsageEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.ToolUsageEvent, len(c.events))
	copy(out, c.events)
	return out
}

func TestToolRegistry_TelemetryCategoriesErrorsAndSkipShellExec(t *testing.T) {
	sink := &captureToolSink{}
	fixedNow := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)

	reg, err := NewToolRegistry(
		&stubTool{name: InspectLogAttachmentToolName},
		&stubTool{name: LoadSkillToolName},
		&stubTool{name: "skill_k8s_debug"},
		&stubTool{name: SpawnReadonlySubagentToolName},
		&stubTool{name: "subagent_triage"},
		&stubTool{name: "custom_diag_tool"},
		&stubTool{name: ExecuteCommandToolName},
		&stubTool{name: "run_command"},
		&stubTool{name: "exec_command"},
		&stubTool{
			name: "failing_timeout_tool",
			exec: func(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
				return ToolExecutionOutcome{IsError: true}, fmt.Errorf("upstream secret details: %w", context.DeadlineExceeded)
			},
		},
		&stubTool{
			name: "failing_cancel_tool",
			exec: func(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
				return ToolExecutionOutcome{IsError: true}, context.Canceled
			},
		},
		&stubTool{
			name: "failing_internal_tool",
			exec: func(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
				return ToolExecutionOutcome{IsError: true}, errors.New("raw stack trace password=secret")
			},
		},
	)
	if err != nil {
		t.Fatalf("NewToolRegistry: %v", err)
	}
	reg.SetToolUsageSink(sink)
	reg.SetNowFn(func() time.Time { return fixedNow })

	ctx := usage.WithAttribution(context.Background(), usage.Attribution{
		Purpose:   store.UsagePurposeChat,
		SessionID: "sess_reg_1",
	})

	// 1. Shell execution tools MUST be skipped to prevent double-counting.
	for _, shellName := range []string{ExecuteCommandToolName, "run_command", "exec_command"} {
		if _, err := reg.Execute(ctx, shellName, ToolCallContext{SessionID: "sess_reg_1", ToolName: shellName}); err != nil {
			t.Fatalf("Execute(%s): %v", shellName, err)
		}
	}
	if got := sink.Snapshot(); len(got) != 0 {
		t.Fatalf("shell tools must not emit ToolRegistry events, got %d: %+v", len(got), got)
	}

	// 2. Non-shell tools map to canonical categories.
	expectedCats := []struct {
		name string
		cat  string
	}{
		{InspectLogAttachmentToolName, store.ToolCategoryLogInspect},
		{LoadSkillToolName, store.ToolCategorySkill},
		{"skill_k8s_debug", store.ToolCategorySkill},
		{SpawnReadonlySubagentToolName, store.ToolCategorySubagent},
		{"subagent_triage", store.ToolCategorySubagent},
		{"custom_diag_tool", store.ToolCategoryOther},
	}
	for _, tc := range expectedCats {
		if _, err := reg.Execute(ctx, tc.name, ToolCallContext{SessionID: "sess_reg_1", ToolName: tc.name}); err != nil {
			t.Fatalf("Execute(%s): %v", tc.name, err)
		}
	}

	// 3. Failure error codes use fixed whitelist (never leaking raw error text).
	_, _ = reg.Execute(ctx, "failing_timeout_tool", ToolCallContext{SessionID: "sess_reg_1"})
	_, _ = reg.Execute(ctx, "failing_cancel_tool", ToolCallContext{SessionID: "sess_reg_1"})
	_, _ = reg.Execute(ctx, "failing_internal_tool", ToolCallContext{SessionID: "sess_reg_1"})

	evs := sink.Snapshot()
	if len(evs) != len(expectedCats)+3 {
		t.Fatalf("recorded events = %d, want %d", len(evs), len(expectedCats)+3)
	}
	for i, tc := range expectedCats {
		ev := evs[i]
		if ev.ToolName != tc.name || ev.ToolCategory != tc.cat || ev.Status != store.ToolStatusOK || ev.ErrorCode != "" || ev.Origin != store.ToolUsageOriginWeb || ev.SessionID != "sess_reg_1" {
			t.Fatalf("ev[%d] = %+v, want tool=%s cat=%s status=ok", i, ev, tc.name, tc.cat)
		}
	}

	evTimeout := evs[len(expectedCats)]
	if evTimeout.Status != store.ToolStatusTimeout || evTimeout.ErrorCode != store.ToolErrorCodeTimeout {
		t.Fatalf("timeout event = %+v, want timeout/timeout", evTimeout)
	}
	evCancel := evs[len(expectedCats)+1]
	if evCancel.Status != store.ToolStatusCanceled || evCancel.ErrorCode != store.ToolErrorCodeCanceled {
		t.Fatalf("cancel event = %+v, want canceled/canceled", evCancel)
	}
	evInternal := evs[len(expectedCats)+2]
	if evInternal.Status != store.ToolStatusError || evInternal.ErrorCode != store.ToolErrorCodeToolInternal {
		t.Fatalf("internal error event = %+v, want error/tool_internal_error", evInternal)
	}
}

func TestOrchestrator_WebShellCommandEmitsSingleEventNoDoubleCount(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "orch_usage.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	node := &store.Node{
		ID:         "node_web_1",
		Name:       "web-1",
		SecretHash: "hash_web_1",
		Status:     store.NodeStatusOnline,
		CreatedAt:  now,
	}
	if err := st.Nodes().Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	sess := &store.Session{
		ID:        "sess_web_usage_1",
		Title:     "Web Usage Test",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  sess.ID,
		NodeID:     node.ID,
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("add session node: %v", err)
	}

	disp := newMockDispatcher()
	disp.SetNodeOnline(node.ID, "")
	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		return execBehavior{
			chunks: []string{"Filesystem Size Used Avail\n"},
			result: hub.TaskResult{
				TaskID:     req.TaskID,
				NodeID:     nodeID,
				Status:     string(protocol.ExecStatusCompleted),
				ExitCode:   0,
				DurationMS: 22,
			},
		}
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					FinishReason: "tool_calls",
					ToolCalls: []ToolCall{
						{
							ID:   "call_shell_1",
							Type: "function",
							Function: FunctionCall{
								Name:      ExecuteCommandToolName,
								Arguments: `{"node_id":"node_web_1","command":"df -h /var/lib/secret","reason":"check disk"}`,
							},
						},
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "Disk looks healthy.", FinishReason: "stop"}, nil
			},
		},
	}

	sink := &captureToolSink{}
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:         st,
		Dispatcher:    disp,
		Guard:         guard.NewDefault(),
		LLMClient:     llm,
		ToolUsageSink: sink,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer func() { _ = orch.Close() }()

	if _, err := orch.RunTurn(ctx, sess.ID, "check disk usage", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	evs := sink.Snapshot()
	if len(evs) != 1 {
		t.Fatalf("expected exactly 1 tool usage event for Web execute_command (zero double counting), got %d: %+v", len(evs), evs)
	}
	ev := evs[0]
	if ev.Origin != store.ToolUsageOriginWeb ||
		ev.SessionID != sess.ID ||
		ev.NodeID != node.ID ||
		ev.ToolCategory != store.ToolCategoryExec ||
		ev.ToolName != ExecuteCommandToolName ||
		ev.CommandKey != "df" ||
		ev.GuardTier != store.ToolGuardTierL1 ||
		ev.Decision != store.ToolDecisionAutoAllow ||
		ev.Status != store.ToolStatusOK ||
		ev.ExitCode == nil || *ev.ExitCode != 0 {
		t.Fatalf("unexpected Web shell command tool usage event: %+v", ev)
	}
}
