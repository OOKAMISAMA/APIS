package ai

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// r2HookStore wraps store.Store to intercept CommandExecutions().Create for
// deterministic R2-04 concurrency linearization verification.
type r2HookStore struct {
	store.Store
	execRepo *r2HookExecRepo
}

func (s *r2HookStore) CommandExecutions() store.CommandExecutionRepository {
	return s.execRepo
}

type r2HookExecRepo struct {
	store.CommandExecutionRepository
	onCreate func(ctx context.Context, exec *store.CommandExecution)
}

func (r *r2HookExecRepo) Create(ctx context.Context, exec *store.CommandExecution) error {
	if r.onCreate != nil {
		r.onCreate(ctx, exec)
	}
	return r.CommandExecutionRepository.Create(ctx, exec)
}

// r2SeqDispatcher wraps mockDispatcher to stamp a monotonic linearization
// sequence number at the exact point DispatchCommand is invoked.
type r2SeqDispatcher struct {
	*mockDispatcher
	seq             *atomic.Int64
	lastDispatchSeq *atomic.Int64
}

func (d *r2SeqDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (DispatchedTask, error) {
	d.lastDispatchSeq.Store(d.seq.Add(1))
	return d.mockDispatcher.DispatchCommand(ctx, nodeID, req, handler)
}

// TestR2_04_DisableAutoModeLinearizesWithPostBarrierCreateAndDispatch verifies R2-04:
// When an independent goroutine invokes DisableAutoMode concurrently while
// executeCommandToolCall is already inside the scopeMu.RLock dispatch critical
// section (at CommandExecutions().Create), DisableAutoMode MUST block on
// scopeMu.Lock() until DispatchCommand finishes and scopeMu.RUnlock() runs.
// Thus it is strictly impossible for DisableAutoMode to return first and have
// DispatchCommand fire afterward (zero out-of-order dispatch, zero deadlock,
// zero race under -race).
func TestR2_04_DisableAutoModeLinearizesWithPostBarrierCreateAndDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	baseStore := setupTestStore(t)
	baseDisp := newMockDispatcher()
	sessionID := seedBasicTopology(t, baseStore, baseDisp)

	var (
		seq             atomic.Int64
		lastDispatchSeq atomic.Int64
		disableDoneSeq  atomic.Int64
		disableErrCh    = make(chan error, 1)
		disableDoneCh   = make(chan struct{})
		hookTriggered   atomic.Bool
		orchPtr         atomic.Pointer[Orchestrator]
	)

	hookedStore := &r2HookStore{
		Store: baseStore,
		execRepo: &r2HookExecRepo{
			CommandExecutionRepository: baseStore.CommandExecutions(),
			onCreate: func(_ context.Context, exec *store.CommandExecution) {
				if exec == nil || exec.Status != "running" {
					return
				}
				if !hookTriggered.CompareAndSwap(false, true) {
					return
				}
				// Spawn an independent goroutine (matching real HTTP handler
				// concurrency) to call DisableAutoMode while executeCommandToolCall
				// holds scopeMu.RLock() across Create -> DispatchCommand.
				go func() {
					err := orchPtr.Load().DisableAutoMode(ctx, sessionID)
					disableDoneSeq.Store(seq.Add(1))
					disableErrCh <- err
					close(disableDoneCh)
				}()

				// Give the DisableAutoMode goroutine time to enter autoMu.Lock()
				// and attempt scopeMu.Lock(). It MUST remain blocked here while
				// we still hold scopeMu.RLock().
				select {
				case <-disableDoneCh:
					t.Errorf("R2-04 LINEARIZATION VIOLATION: DisableAutoMode returned before scopeMu.RLock dispatch critical section completed")
				case <-time.After(120 * time.Millisecond):
				}
			},
		},
	}

	seqDisp := &r2SeqDispatcher{
		mockDispatcher:  baseDisp,
		seq:             &seq,
		lastDispatchSeq: &lastDispatchSeq,
	}

	spy := &spyCommandAutoReviewer{
		fn: func(_ context.Context, _ AutoReviewInput) AutoReviewResult {
			return AutoReviewResult{
				Allowed:      true,
				Decision:     "allow",
				IsReadOnly:   false,
				RiskLevel:    "low",
				Confidence:   0.96,
				Category:     "low_risk_ops",
				Reason:       "允许清理临时诊断文件",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    false,
			}
		},
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_r2_04", "node_app", "rm /tmp/r2_04_diag.log", "clean temp"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        hookedStore,
		Dispatcher:   seqDisp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()
	orchPtr.Store(orch)

	if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}

	if _, err := orch.RunTurn(ctx, sessionID, "清理临时日志", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	select {
	case dErr := <-disableErrCh:
		if dErr != nil {
			t.Fatalf("DisableAutoMode returned error: %v", dErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for DisableAutoMode goroutine to finish")
	}

	if !hookTriggered.Load() {
		t.Fatal("expected CommandExecutions().Create hook to trigger")
	}
	dSeq := lastDispatchSeq.Load()
	offSeq := disableDoneSeq.Load()
	if dSeq == 0 || offSeq == 0 {
		t.Fatalf("expected non-zero sequence numbers, got dispatchSeq=%d disableDoneSeq=%d", dSeq, offSeq)
	}
	if offSeq <= dSeq {
		t.Fatalf("R2-04 LINEARIZATION FAILURE: DisableAutoMode completed (seq=%d) BEFORE DispatchCommand (seq=%d)", offSeq, dSeq)
	}

	// Verify auto-mode is definitively disabled in SQLite after DisableAutoMode returned.
	sess, err := baseStore.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if sess.AutoModeUntil != nil {
		t.Fatalf("expected AutoModeUntil == nil after DisableAutoMode, got %v", sess.AutoModeUntil)
	}
}

// TestR2_04_DisableAutoModeWinningLockGuaranteesZeroDispatch verifies the other
// side of the R2-04 linearization point: when an independent goroutine invokes
// DisableAutoMode right before executeCommandToolCall acquires scopeMu.RLock()
// (at EventApprovalResolved) and wins scopeMu.Lock() first, the dispatch barrier
// MUST deterministically reject and guarantee dispatch == 0.
func TestR2_04_DisableAutoModeWinningLockGuaranteesZeroDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	spy := &spyCommandAutoReviewer{
		fn: func(_ context.Context, _ AutoReviewInput) AutoReviewResult {
			return AutoReviewResult{
				Allowed:      true,
				Decision:     "allow",
				IsReadOnly:   false,
				RiskLevel:    "low",
				Confidence:   0.98,
				Category:     "low_risk_ops",
				Reason:       "允许清理临时诊断文件",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    false,
			}
		},
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_r2_04_zero", "node_app", "rm /tmp/r2_04_zero.log", "clean temp"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}

	var (
		orchPtr   atomic.Pointer[Orchestrator]
		triggered atomic.Bool
	)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
		EventSink: func(ev Event) {
			if ev.Type != EventApprovalResolved {
				return
			}
			if !triggered.CompareAndSwap(false, true) {
				return
			}
			// Independent goroutine acquires autoMu -> scopeMu.Lock() and
			// completes DisableAutoMode right before executeCommandToolCall
			// enters scopeMu.RLock().
			errCh := make(chan error, 1)
			go func() {
				errCh <- orchPtr.Load().DisableAutoMode(ctx, sessionID)
			}()
			if dErr := <-errCh; dErr != nil {
				t.Errorf("DisableAutoMode failed: %v", dErr)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()
	orchPtr.Store(orch)

	if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}

	if _, err := orch.RunTurn(ctx, sessionID, "清理临时日志", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	if !triggered.Load() {
		t.Fatal("expected EventApprovalResolved hook to fire")
	}
	if got := len(disp.Dispatched()); got != 0 {
		t.Fatalf("R2-04 FAILURE: expected dispatch=0 when DisableAutoMode won lock before barrier, got %d", got)
	}
}

// TestR2_04_ConcurrentToggleAndDispatchNoDeadlockUnderRace stresses concurrent
// EnableAutoModeWithLevel, DisableAutoMode, and scope mutations against live
// turns to confirm zero deadlocks and zero data races across the lock hierarchy
// (`autoModeLocks -> scopeMembershipMu -> scopeLocks -> o.mu -> autoReviewer.mu`).
func TestR2_04_ConcurrentToggleAndDispatchNoDeadlockUnderRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	spy := &spyCommandAutoReviewer{
		fn: func(_ context.Context, _ AutoReviewInput) AutoReviewResult {
			return AutoReviewResult{
				Allowed:      true,
				Decision:     "allow",
				IsReadOnly:   false,
				RiskLevel:    "low",
				Confidence:   0.95,
				Category:     "low_risk_ops",
				Reason:       "safe temp cleanup",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    false,
			}
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient: &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						ToolCalls: []ToolCall{
							toolCallJSON("tc_r2_stress", "node_app", "systemctl restart nginx", "restart"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "ok"}, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_, _, _, _ = orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps)
			_ = orch.DisableAutoMode(ctx, sessionID)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = orch.MutateSessionScope(ctx, sessionID, nil, func(ctx context.Context) error {
				_, err := st.Sessions().GetByID(ctx, sessionID)
				return err
			})
		}
	}()

	_, _, _, _ = orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps)
	turnCtx, turnCancel := context.WithTimeout(ctx, 2*time.Second)
	defer turnCancel()
	if _, err := orch.RunTurn(turnCtx, sessionID, "重启 nginx", RunOptions{}); err != nil {
		// Turn may end early if concurrent DisableAutoMode converts the command
		// into pending approval and turnCtx expires; the invariant is zero deadlock/race.
		t.Logf("RunTurn ended with: %v", err)
	}
	close(stop)
	wg.Wait()
}
