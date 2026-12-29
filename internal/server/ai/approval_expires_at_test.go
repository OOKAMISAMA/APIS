package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/guard"
)

func TestPendingApproval_DefaultNoTimeout_OmitsExpiresAtAndIgnoresTimeoutSec(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	fixedNow := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					Content: "restarting nginx",
					ToolCalls: []ToolCall{
						{
							ID:   "tc_no_exp_1",
							Type: "function",
							Function: FunctionCall{
								Name:      ExecuteCommandToolName,
								Arguments: `{"node_id":"node_app","command":"systemctl restart nginx","reason":"restart","timeout_sec":120}`,
							},
						},
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done", FinishReason: "stop"}, nil
			},
		},
	}

	approvalEvCh := make(chan Event, 2)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
		Now:        func() time.Time { return fixedNow },
		EventSink: func(ev Event) {
			if ev.Type == EventApprovalRequired {
				approvalEvCh <- ev
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	runDone := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "restart nginx", RunOptions{})
		runDone <- runErr
	}()

	var ev Event
	select {
	case ev = <-approvalEvCh:
	case err := <-runDone:
		t.Fatalf("RunTurn finished early: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for approval_required")
	}

	if ev.Approval == nil {
		t.Fatal("EventApprovalRequired missing Approval payload")
	}
	if ev.Approval.TimeoutSec != 120 {
		t.Fatalf("TimeoutSec = %d, want 120", ev.Approval.TimeoutSec)
	}
	if ev.Approval.ExpiresAt != "" {
		t.Fatalf("default ApprovalWaitTimeout=0 must NOT fabricate ExpiresAt (even with TimeoutSec=120), got %q", ev.Approval.ExpiresAt)
	}

	rawEv, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if strings.Contains(string(rawEv), `"expires_at"`) {
		t.Fatalf("approval_required JSON must omit expires_at when no approval wait timeout is set: %s", string(rawEv))
	}

	snap := orch.ListPendingApprovals(sessionID)
	if len(snap) != 1 {
		t.Fatalf("ListPendingApprovals len = %d, want 1", len(snap))
	}
	if snap[0].ExpiresAt != "" {
		t.Fatalf("snapshot ExpiresAt = %q, want empty", snap[0].ExpiresAt)
	}
	rawSnap, err := json.Marshal(snap[0])
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if strings.Contains(string(rawSnap), `"expires_at"`) {
		t.Fatalf("snapshot PendingApproval JSON must omit expires_at when unset: %s", string(rawSnap))
	}

	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID: ev.Approval.TaskID,
		Action: ApprovalActionReject,
	}); err != nil {
		t.Fatalf("SubmitApproval reject: %v", err)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
}

func TestPendingApproval_ConfiguredWaitTimeout_ConsistentExpiresAtAndAutoExpiry(t *testing.T) {
	t.Run("consistent_rfc3339_expires_at", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		st := setupTestStore(t)
		disp := newMockDispatcher()
		sessionID := seedBasicTopology(t, st, disp)

		fixedNow := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		waitTimeout := 10 * time.Minute
		wantExpiresAt := fixedNow.Add(waitTimeout).UTC().Format(time.RFC3339)

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						Content: "reloading nginx",
						ToolCalls: []ToolCall{
							{
								ID:   "tc_exp_1",
								Type: "function",
								Function: FunctionCall{
									Name:      ExecuteCommandToolName,
									Arguments: `{"node_id":"node_app","command":"systemctl reload nginx","reason":"reload","timeout_sec":45}`,
								},
							},
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "done", FinishReason: "stop"}, nil
				},
			},
		}

		approvalCh := make(chan PendingApproval, 2)
		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:               st,
			Dispatcher:          disp,
			Guard:               guard.NewDefault(),
			LLMClient:           llm,
			Now:                 func() time.Time { return fixedNow },
			ApprovalWaitTimeout: waitTimeout,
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
			_, runErr := orch.RunTurn(ctx, sessionID, "reload nginx", RunOptions{})
			runDone <- runErr
		}()

		var ssePending PendingApproval
		select {
		case ssePending = <-approvalCh:
		case err := <-runDone:
			t.Fatalf("RunTurn ended early: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for approval_required")
		}

		if ssePending.TimeoutSec != 45 {
			t.Fatalf("TimeoutSec = %d, want 45", ssePending.TimeoutSec)
		}
		if ssePending.ExpiresAt != wantExpiresAt {
			t.Fatalf("SSE ExpiresAt = %q, want %q", ssePending.ExpiresAt, wantExpiresAt)
		}

		snap := orch.ListPendingApprovals(sessionID)
		if len(snap) != 1 {
			t.Fatalf("ListPendingApprovals len = %d, want 1", len(snap))
		}
		if snap[0].ExpiresAt != ssePending.ExpiresAt {
			t.Fatalf("snapshot ExpiresAt %q != SSE ExpiresAt %q", snap[0].ExpiresAt, ssePending.ExpiresAt)
		}

		if err := orch.SubmitApproval(ctx, ApprovalDecision{
			TaskID: ssePending.TaskID,
			Action: ApprovalActionReject,
		}); err != nil {
			t.Fatalf("SubmitApproval: %v", err)
		}
		if err := <-runDone; err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
	})

	t.Run("real_timer_auto_expiry", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		st := setupTestStore(t)
		disp := newMockDispatcher()
		sessionID := seedBasicTopology(t, st, disp)

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						Content: "restarting nginx",
						ToolCalls: []ToolCall{
							toolCallJSON("tc_auto_exp", "node_app", "systemctl restart nginx", "restart"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "approval timed out", FinishReason: "stop"}, nil
				},
			},
		}

		var (
			evMu     sync.Mutex
			events   []Event
			taskIDCh = make(chan string, 1)
		)
		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:               st,
			Dispatcher:          disp,
			Guard:               guard.NewDefault(),
			LLMClient:           llm,
			ApprovalWaitTimeout: 40 * time.Millisecond,
			EventSink: func(ev Event) {
				evMu.Lock()
				events = append(events, ev)
				evMu.Unlock()
				if ev.Type == EventApprovalRequired && ev.Approval != nil {
					select {
					case taskIDCh <- ev.Approval.TaskID:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		res, err := orch.RunTurn(ctx, sessionID, "restart nginx", RunOptions{})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.Status != RunStatusCompleted {
			t.Fatalf("RunTurn status = %s, want completed", res.Status)
		}

		taskID := <-taskIDCh
		if pending := orch.ListPendingApprovals(sessionID); len(pending) != 0 {
			t.Fatalf("expected 0 pending approvals after expiry, got %d", len(pending))
		}
		if err := orch.SubmitApproval(ctx, ApprovalDecision{
			TaskID: taskID,
			Action: ApprovalActionApprove,
		}); !errors.Is(err, ErrApprovalNotFound) {
			t.Fatalf("late SubmitApproval err = %v, want ErrApprovalNotFound", err)
		}

		evMu.Lock()
		defer evMu.Unlock()
		var sawResolved bool
		for _, ev := range events {
			if ev.Type == EventApprovalResolved && ev.TaskID == taskID {
				sawResolved = true
				if ev.Action != ApprovalActionReject || !strings.Contains(ev.Content, "超时") {
					t.Fatalf("unexpected expiry EventApprovalResolved: %+v", ev)
				}
			}
		}
		if !sawResolved {
			t.Fatalf("expected EventApprovalResolved for expired task %s", taskID)
		}
	})
}

// TestL08_ApprovalExpiresAtSubSecondPrecisionAligned verifies L-08:
// When createdAt has sub-second nanoseconds, ExpiresAt uses RFC3339Nano so the wire
// timestamp has zero drift against the real approval wait timer deadline.
func TestL08_ApprovalExpiresAtSubSecondPrecisionAligned(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	fixedNow := time.Date(2026, 12, 28, 12, 0, 0, 987654321, time.UTC)
	waitTimeout := 10 * time.Minute
	wantDeadline := fixedNow.Add(waitTimeout).UTC()

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					Content: "restarting nginx",
					ToolCalls: []ToolCall{
						toolCallJSON("tc_l08", "node_app", "systemctl restart nginx", "restart"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done", FinishReason: "stop"}, nil
			},
		},
	}

	pendingCh := make(chan PendingApproval, 1)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:               st,
		Dispatcher:          disp,
		Guard:               guard.NewDefault(),
		LLMClient:           llm,
		ApprovalWaitTimeout: waitTimeout,
		Now:                 func() time.Time { return fixedNow },
		EventSink: func(ev Event) {
			if ev.Type == EventApprovalRequired && ev.Approval != nil {
				select {
				case pendingCh <- *ev.Approval:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	runDone := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "restart nginx", RunOptions{})
		runDone <- runErr
	}()

	var ssePending PendingApproval
	select {
	case ssePending = <-pendingCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for EventApprovalRequired")
	}

	parsed, err := time.Parse(time.RFC3339Nano, ssePending.ExpiresAt)
	if err != nil {
		t.Fatalf("parse ExpiresAt %q: %v", ssePending.ExpiresAt, err)
	}
	if !parsed.Equal(wantDeadline) {
		t.Fatalf("L-08 drift: parsed ExpiresAt = %s, want exact %s (raw=%q)", parsed.Format(time.RFC3339Nano), wantDeadline.Format(time.RFC3339Nano), ssePending.ExpiresAt)
	}

	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID: ssePending.TaskID,
		Action: ApprovalActionReject,
	}); err != nil {
		t.Fatalf("SubmitApproval: %v", err)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
}
