package ai

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock(t time.Time) *manualClock {
	return &manualClock{now: t.UTC()}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestOrchestrator_ExecutionTiming_L2ApprovalExcludesWaitAndAbortTimeoutClamp(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("l2_approval_started_at_excludes_wait_and_abort_writes_duration", func(t *testing.T) {
		st := setupTestStore(t)
		disp := newMockDispatcher()
		sessionID := seedBasicTopology(t, st, disp)
		clk := newManualClock(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))

		approvalPendingCh := make(chan PendingApproval, 1)
		cmdStartedCh := make(chan Event, 1)
		cmdDoneCh := make(chan Event, 1)

		disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
			return execBehavior{block: true}
		}

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						ToolCalls: []ToolCall{
							toolCallJSON("tc_l2_abort", "node_app", "systemctl reload nginx", "重载 Nginx"),
						},
					}, nil
				},
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:      st,
			Dispatcher: disp,
			Guard:      guard.NewDefault(),
			LLMClient:  llm,
			Now:        clk.Now,
			EventSink: func(ev Event) {
				switch ev.Type {
				case EventApprovalRequired:
					if ev.Approval != nil {
						select {
						case approvalPendingCh <- *ev.Approval:
						default:
						}
					}
				case EventCommandStart:
					select {
					case cmdStartedCh <- ev:
					default:
					}
				case EventCommandDone:
					select {
					case cmdDoneCh <- ev:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		doneRunCh := make(chan error, 1)
		go func() {
			_, runErr := orch.RunTurn(ctx, sessionID, "reload nginx", RunOptions{})
			doneRunCh <- runErr
		}()

		var pending PendingApproval
		select {
		case pending = <-approvalPendingCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for approval_required")
		}

		// Simulate 25 seconds waiting for human operator approval.
		clk.Advance(25 * time.Second)

		if err := orch.SubmitApproval(ctx, ApprovalDecision{
			TaskID: pending.TaskID,
			Action: ApprovalActionApprove,
		}); err != nil {
			t.Fatalf("SubmitApproval: %v", err)
		}

		var startEv Event
		select {
		case startEv = <-cmdStartedCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for command_start")
		}

		// Verify DB record while running: created_at != started_at (25s gap).
		runningRec, err := st.CommandExecutions().GetByID(ctx, startEv.TaskID)
		if err != nil {
			t.Fatalf("GetByID running: %v", err)
		}
		if runningRec.StartedAt == nil {
			t.Fatalf("expected non-nil StartedAt when running")
		}
		waitGap := runningRec.StartedAt.Sub(runningRec.CreatedAt)
		if waitGap != 25*time.Second {
			t.Fatalf("StartedAt - CreatedAt = %v, want 25s", waitGap)
		}

		// Command runs for 6.5s, then operator aborts session.
		clk.Advance(6500 * time.Millisecond)
		if err := orch.AbortSession(ctx, sessionID); err != nil {
			t.Fatalf("AbortSession: %v", err)
		}

		var doneEv Event
		select {
		case doneEv = <-cmdDoneCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for command_done after abort")
		}
		if doneEv.Status != string(protocol.ExecStatusCanceled) {
			t.Fatalf("doneEv.Status = %q, want canceled", doneEv.Status)
		}
		if doneEv.DurationMS != 6500 {
			t.Fatalf("doneEv.DurationMS = %d, want 6500 (must exclude 25s approval wait)", doneEv.DurationMS)
		}

		select {
		case runErr := <-doneRunCh:
			if !errors.Is(runErr, ErrAborted) {
				t.Fatalf("expected ErrAborted, got %v", runErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for RunTurn exit")
		}

		persisted, err := st.CommandExecutions().GetByID(ctx, startEv.TaskID)
		if err != nil {
			t.Fatalf("GetByID persisted: %v", err)
		}
		if persisted.Status != string(protocol.ExecStatusCanceled) || persisted.DurationMS != 6500 {
			t.Fatalf("persisted = {status:%s duration_ms:%d}, want {canceled 6500}", persisted.Status, persisted.DurationMS)
		}
	})

	t.Run("timeout_and_clock_rollback_compute_non_negative_duration_from_started_at", func(t *testing.T) {
		st := setupTestStore(t)
		disp := newMockDispatcher()
		sessionID := seedBasicTopology(t, st, disp)
		clk := newManualClock(time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))

		callNum := 0
		disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
			callNum++
			if callNum == 1 {
				// Simulate 30s timeout where agent/dispatcher reported DurationMS=0.
				clk.Advance(30 * time.Second)
				return execBehavior{
					result: hub.TaskResult{
						TaskID:     req.TaskID,
						NodeID:     nodeID,
						ExitCode:   -1,
						Status:     string(protocol.ExecStatusTimeout),
						DurationMS: 0,
					},
				}
			}
			// Second command: simulate clock moving backwards (-10s) and negative DurationMS.
			clk.Advance(-10 * time.Second)
			return execBehavior{
				result: hub.TaskResult{
					TaskID:     req.TaskID,
					NodeID:     nodeID,
					ExitCode:   -1,
					Status:     string(protocol.ExecStatusTimeout),
					DurationMS: -500,
				},
			}
		}

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						ToolCalls: []ToolCall{
							toolCallJSON("tc_to_1", "node_app", "tail -n 100 /var/log/syslog", "查看日志1"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						ToolCalls: []ToolCall{
							toolCallJSON("tc_to_2", "node_app", "tail -n 100 /var/log/auth.log", "查看日志2"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "done", FinishReason: "stop"}, nil
				},
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store:      st,
			Dispatcher: disp,
			Guard:      guard.NewDefault(),
			LLMClient:  llm,
			Now:        clk.Now,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		if _, err := orch.RunTurn(ctx, sessionID, "tail logs", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}

		execs, err := st.CommandExecutions().ListBySession(ctx, sessionID)
		if err != nil {
			t.Fatalf("ListBySession: %v", err)
		}
		if len(execs) != 2 {
			t.Fatalf("len(execs) = %d, want 2", len(execs))
		}
		// Find by command because second row has an earlier created_at due to clock rollback.
		byCmd := map[string]*store.CommandExecution{}
		for _, e := range execs {
			byCmd[e.FinalCommand] = e
		}
		rec1 := byCmd["tail -n 100 /var/log/syslog"]
		rec2 := byCmd["tail -n 100 /var/log/auth.log"]
		if rec1 == nil || rec1.StartedAt == nil || rec1.DurationMS != 30_000 {
			t.Fatalf("timeout rec1 = %+v, want StartedAt != nil and DurationMS == 30000", rec1)
		}
		if rec2 == nil || rec2.StartedAt == nil || rec2.DurationMS != 0 {
			t.Fatalf("clock-rollback rec2 = %+v, want StartedAt != nil and non-negative clamped DurationMS == 0", rec2)
		}
	})
}
