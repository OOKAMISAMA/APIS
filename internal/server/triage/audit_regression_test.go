package triage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// hookTriageStore wraps store.Store to inject deterministic synchronization hooks
// into TriageRepository operations for concurrency/red-team regression tests.
type hookTriageStore struct {
	store.Store
	triageRepo *hookTriageRepo
}

func (s *hookTriageStore) Triage() store.TriageRepository {
	return s.triageRepo
}

type hookTriageRepo struct {
	store.TriageRepository
	onCreateRun  func(ctx context.Context, run *store.TriageRun)
	onCreateExec func(ctx context.Context, exec *store.TriageExecution)
}

func (r *hookTriageRepo) CreateRunWithIdempotencyWindow(ctx context.Context, run *store.TriageRun, window time.Duration, now time.Time) error {
	if r.onCreateRun != nil {
		r.onCreateRun(ctx, run)
	}
	return r.TriageRepository.CreateRunWithIdempotencyWindow(ctx, run, window, now)
}

func (r *hookTriageRepo) CreateExecution(ctx context.Context, exec *store.TriageExecution) error {
	if r.onCreateExec != nil {
		r.onCreateExec(ctx, exec)
	}
	return r.TriageRepository.CreateExecution(ctx, exec)
}

func seedAuditRegressionFixtures(t *testing.T, st *store.SQLiteStore) (*store.Node, *store.ServiceToken) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	node := &store.Node{
		ID:          "node_audit_1",
		Name:        "audit-web-01",
		SecretHash:  store.HashNodeSecret("sec-audit-1"),
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   now,
	}
	if err := st.Nodes().Create(ctx, node); err != nil {
		t.Fatalf("create node: %v", err)
	}

	tok := &store.ServiceToken{
		ID:               "st_audit_1",
		Name:             "Audit External Agent",
		ActorLabel:       "redteam-agent",
		TokenHash:        "hash-audit-1",
		TokenPrefix:      "apis_st_aud",
		NodeScopeJSON:    `["node_audit_1"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		L2ApprovalPolicy: store.L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["triage:delegate","nodes:read","audit:read"]`,
		ExpiresAt:        now.Add(24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        now,
	}
	if err := st.ServiceTokens().Create(ctx, tok); err != nil {
		t.Fatalf("create service token: %v", err)
	}

	for _, sid := range []string{"sess_h01", "sess_h02", "sess_m02_panic"} {
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        sid,
			Title:     "Test " + sid,
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
	}

	return node, tok
}

// H-01 Regression: Remove session node (and revoke service token) strictly AFTER
// fast ScopeChecker returns and BEFORE hub.DispatchCommand enqueue -> dispatch_count == 0
// and the already-persisted triage_execution row is finalized to canceled.
func TestSecurityRegression_H01_DispatchGateBlocksRemovedSessionNodeAndRevokedToken(t *testing.T) {
	t.Run("web_subagent_dispatch_gate_blocks_node_removed_after_scope_checker", func(t *testing.T) {
		ctx := context.Background()
		baseStore, err := store.OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer baseStore.Close()

		node, _ := seedAuditRegressionFixtures(t, baseStore)
		var nodeInScope atomic.Bool
		nodeInScope.Store(true)

		// Hook fires right after fast ScopeChecker passed and right as CreateExecution runs,
		// simulating node removal in the exact TOCTOU window before DispatchCommand.
		wrapped := &hookTriageStore{
			Store: baseStore,
			triageRepo: &hookTriageRepo{
				TriageRepository: baseStore.Triage(),
				onCreateExec: func(_ context.Context, _ *store.TriageExecution) {
					nodeInScope.Store(false)
				},
			},
		}

		disp := newMockDispatcher()
		llm := &scriptedLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 0 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_h01_web",
								ToolName:   ExecuteCommandToolName,
								Arguments:  `{"node_id":"node_audit_1","command":"uname -a"}`,
							},
						},
						StopReason: wire.StopReasonToolUse,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		eng, err := NewEngine(Config{
			Store:           wrapped,
			Dispatcher:      disp,
			Guard:           guard.NewDefault(),
			ProviderFactory: &staticProviderFactory{client: llm},
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer eng.Close()

		var gateMu sync.RWMutex
		res, err := eng.Run(ctx, RunRequest{
			Origin:          OriginWebSubagent,
			ParentSessionID: "sess_h01",
			NodeIDs:         []string{node.ID},
			Objective:       "check uname",
			ScopeChecker: func(_ context.Context, nodeID string) error {
				if !nodeInScope.Load() {
					return ErrScopeForbidden
				}
				return nil
			},
			DispatchGate: func(_ context.Context, nodeID string, dispatch func() error) error {
				gateMu.RLock()
				defer gateMu.RUnlock()
				if !nodeInScope.Load() {
					return ai.ErrNodeRemovedFromScope
				}
				return dispatch()
			},
			LLM: &LLMOverride{Client: llm, ModelID: "mock"},
		})
		if err != nil {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
		if disp.DispatchCount() != 0 {
			t.Fatalf("H-01 FAILURE: expected dispatch_count == 0 when node removed before enqueue, got %d", disp.DispatchCount())
		}
		if res.Status != StatusFailed {
			t.Fatalf("expected run to abort as failed once all target nodes revoked, got %s", res.Status)
		}

		execs, err := baseStore.Triage().ListExecutionsByRun(ctx, res.TriageID)
		if err != nil {
			t.Fatalf("ListExecutionsByRun: %v", err)
		}
		if len(execs) != 1 || execs[0].Status != store.TriageExecStatusCanceled {
			t.Fatalf("expected persisted triage_execution to transition to canceled, got %+v", execs)
		}
	})

	t.Run("external_token_revoked_after_scope_checker_blocks_dispatch", func(t *testing.T) {
		ctx := context.Background()
		baseStore, err := store.OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer baseStore.Close()

		node, tok := seedAuditRegressionFixtures(t, baseStore)
		var tokenRevoked atomic.Bool

		var eng *Engine
		wrapped := &hookTriageStore{
			Store: baseStore,
			triageRepo: &hookTriageRepo{
				TriageRepository: baseStore.Triage(),
				onCreateExec: func(_ context.Context, _ *store.TriageExecution) {
					// Simulate FenceToken + DB revocation firing right after fast ScopeChecker passed.
					_ = eng.FenceToken(tok.ID)
					tokenRevoked.Store(true)
				},
			},
		}

		disp := newMockDispatcher()
		llm := &scriptedLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 0 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_h01_tok",
								ToolName:   ExecuteCommandToolName,
								Arguments:  `{"node_id":"node_audit_1","command":"uptime"}`,
							},
						},
						StopReason: wire.StopReasonToolUse,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}

		eng, err = NewEngine(Config{
			Store:           wrapped,
			Dispatcher:      disp,
			Guard:           guard.NewDefault(),
			ProviderFactory: &staticProviderFactory{client: llm},
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer eng.Close()

		res, err := eng.Run(ctx, RunRequest{
			Origin:         OriginExternalMCP,
			ServiceTokenID: tok.ID,
			ActorLabel:     tok.ActorLabel,
			NodeIDs:        []string{node.ID},
			Objective:      "check uptime",
			ScopeChecker: func(_ context.Context, _ string) error {
				if tokenRevoked.Load() {
					return store.ErrServiceTokenRevoked
				}
				return nil
			},
			LLM: &LLMOverride{Client: llm, ModelID: "mock"},
		})
		if err != nil {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
		if disp.DispatchCount() != 0 {
			t.Fatalf("H-01 FAILURE: expected dispatch_count == 0 when token revoked before enqueue, got %d", disp.DispatchCount())
		}
		if res.Status != StatusFailed {
			t.Fatalf("expected failed status on revoked token, got %s", res.Status)
		}
		execs, err := baseStore.Triage().ListExecutionsByRun(ctx, res.TriageID)
		if err != nil {
			t.Fatalf("ListExecutionsByRun: %v", err)
		}
		if len(execs) != 1 || execs[0].Status != store.TriageExecStatusCanceled {
			t.Fatalf("expected persisted triage_execution canceled on token fence, got %+v", execs)
		}
	})
}

// H-02 Regression: FenceNode drains already-authorized microsecond enqueue,
// blocks subsequent dispatches, CancelByNode distinguishes delivered vs errors,
// and unfence restores dispatch capability on rollback.
func TestSecurityRegression_H02_FenceNodeDrainsBlocksAndReportsCancelErrors(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	node, _ := seedAuditRegressionFixtures(t, st)

	dispatchEntered := make(chan struct{})
	releaseDispatch := make(chan struct{})
	cmdDoneCh := make(chan hub.TaskResult, 1)

	disp := newMockDispatcher()
	disp.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (ai.DispatchedTask, error) {
		close(dispatchEntered)
		<-releaseDispatch
		return &mockTaskHandle{doneCh: cmdDoneCh}, nil
	}

	llm := &scriptedLLM{
		handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			if callIdx == 0 {
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_h02_inflight",
							ToolName:   ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_audit_1","command":"vmstat 1 2"}`,
						},
					},
					StopReason: wire.StopReasonToolUse,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "summary"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	eng, err := NewEngine(Config{
		Store:           st,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderFactory{client: llm},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	runDone := make(chan *RunResult, 1)
	runErrCh := make(chan error, 1)
	go func() {
		r, rErr := eng.Run(ctx, RunRequest{
			Origin:          OriginWebSubagent,
			ParentSessionID: "sess_h02",
			NodeIDs:         []string{node.ID},
			Objective:       "check vmstat",
			LLM:             &LLMOverride{Client: llm, ModelID: "mock"},
		})
		runErrCh <- rErr
		runDone <- r
	}()

	select {
	case <-dispatchEntered:
	case rErr := <-runErrCh:
		t.Fatalf("Run exited unexpectedly before dispatch: %v", rErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for dispatchEntered")
	}

	// Start FenceNode while command #1 is mid-enqueue -> must wait until enqueue finishes.
	fenceDone := make(chan func(), 1)
	go func() {
		fenceDone <- eng.FenceNode(node.ID)
	}()

	select {
	case <-fenceDone:
		t.Fatal("H-02 FAILURE: FenceNode returned before in-flight enqueue completed")
	case <-time.After(30 * time.Millisecond):
	}

	// Complete command #1's enqueue; FenceNode must now return promptly.
	close(releaseDispatch)
	var unfence func()
	select {
	case unfence = <-fenceDone:
	case <-time.After(2 * time.Second):
		t.Fatal("FenceNode did not return after in-flight enqueue completed")
	}

	// CancelByNode must now see command #1 and deliver EXEC_CANCEL with err == nil.
	delivered, cancelErr := eng.CancelByNode(ctx, node.ID)
	if cancelErr != nil || delivered != 1 {
		t.Fatalf("CancelByNode = (delivered=%d, err=%v), want (1, nil)", delivered, cancelErr)
	}

	// While fenced, any new dispatch attempt on node.ID must be rejected before DispatchCommand.
	if _, bErr := eng.beginDispatch(node.ID, ""); !errors.Is(bErr, ErrNodeFenced) {
		t.Fatalf("expected ErrNodeFenced while node fenced, got %v", bErr)
	}

	// Unfence (simulating DB delete failure rollback) must restore dispatch capability.
	unfence()
	end, bErr := eng.beginDispatch(node.ID, "")
	if bErr != nil {
		t.Fatalf("expected beginDispatch to succeed after unfence, got %v", bErr)
	}
	end()

	// Finish command #1 so run terminates cleanly.
	cmdDoneCh <- hub.TaskResult{TaskID: "done", NodeID: node.ID, Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
	close(cmdDoneCh)

	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("triage run did not exit cleanly")
	}
}

// M-01 Regression: Concurrent CancelRun during CreateRun window must converge to
// StatusCanceled with llm_calls == 0, dispatch_count == 0, and 0 leaked slots.
func TestSecurityRegression_M01_CancelDuringCreateRunZeroLLMZeroDispatch(t *testing.T) {
	ctx := context.Background()
	baseStore, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer baseStore.Close()

	node, tok := seedAuditRegressionFixtures(t, baseStore)

	inCreateRun := make(chan string, 1)
	releaseCreateRun := make(chan struct{})

	wrapped := &hookTriageStore{
		Store: baseStore,
		triageRepo: &hookTriageRepo{
			TriageRepository: baseStore.Triage(),
			onCreateRun: func(_ context.Context, run *store.TriageRun) {
				inCreateRun <- run.ID
				<-releaseCreateRun
			},
		},
	}

	disp := newMockDispatcher()
	llm := &scriptedLLM{
		handler: func(_ context.Context, _ int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			return &wire.ChatResponse{
				Blocks: []wire.ContentBlock{
					{
						Type:       wire.BlockTypeToolCall,
						ToolCallID: "call_should_never_run",
						ToolName:   ExecuteCommandToolName,
						Arguments:  `{"node_id":"node_audit_1","command":"uname -a"}`,
					},
				},
				StopReason: wire.StopReasonToolUse,
			}, nil
		},
	}

	eng, err := NewEngine(Config{
		Store:           wrapped,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderFactory{client: llm},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	delegateDone := make(chan *store.TriageRun, 1)
	go func() {
		run, dErr := eng.Delegate(ctx, RunRequest{
			Origin:         OriginExternalMCP,
			ServiceTokenID: tok.ID,
			ActorLabel:     tok.ActorLabel,
			NodeIDs:        []string{node.ID},
			Objective:      "m01 cancel during create",
			LLM:            &LLMOverride{Client: llm, ModelID: "mock"},
		}, 5000)
		if dErr != nil {
			t.Errorf("Delegate error: %v", dErr)
		}
		delegateDone <- run
	}()

	var runID string
	select {
	case runID = <-inCreateRun:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CreateRun hook")
	}

	// Concurrently invoke CancelRun while CreateRun is still in flight.
	cancelDone := make(chan *store.TriageRun, 1)
	cancelErrCh := make(chan error, 1)
	go func() {
		r, cErr := eng.CancelRun(ctx, runID)
		cancelErrCh <- cErr
		cancelDone <- r
	}()

	// Give CancelRun a moment to hit pre-registered activeRuns and trigger cancel().
	time.Sleep(25 * time.Millisecond)
	close(releaseCreateRun)

	if cErr := <-cancelErrCh; cErr != nil {
		t.Fatalf("CancelRun returned error: %v", cErr)
	}
	canceledRun := <-cancelDone
	if canceledRun == nil || canceledRun.Status != StatusCanceled {
		t.Fatalf("M-01 FAILURE: CancelRun returned status %+v, want canceled", canceledRun)
	}

	delegated := <-delegateDone
	if delegated == nil || delegated.Status != StatusCanceled {
		t.Fatalf("M-01 FAILURE: Delegate returned status %+v, want canceled", delegated)
	}

	// Wait for background goroutine cleanup.
	_ = eng.Close()

	if llm.CallCount() != 0 {
		t.Fatalf("M-01 FAILURE: expected llm_calls == 0 after CreateRun-window cancel, got %d", llm.CallCount())
	}
	if disp.DispatchCount() != 0 {
		t.Fatalf("M-01 FAILURE: expected dispatch_count == 0 after CreateRun-window cancel, got %d", disp.DispatchCount())
	}
	snap := eng.Limiter().Snapshot()
	if snap.Global != 0 || len(snap.PerToken) != 0 || len(snap.PerSession) != 0 {
		t.Fatalf("M-01 FAILURE: leaked limiter slots: %+v", snap)
	}
}

// M-02 Regression: Panic inside OnRunStarted callback must be recovered cleanly
// without crashing, releasing concurrency slots, clearing activeRuns, and marking
// the persisted triage_runs row as failed ("internal_panic").
func TestSecurityRegression_M02_OnRunStartedPanicReleasesSlotAndFailsRun(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	node, tok := seedAuditRegressionFixtures(t, st)
	disp := newMockDispatcher()
	llm := &scriptedLLM{
		handler: func(_ context.Context, _ int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "should not reach"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	eng, err := NewEngine(Config{
		Store:           st,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderFactory{client: llm},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	var capturedRunID string
	_, runErr := eng.Run(ctx, RunRequest{
		Origin:          OriginWebSubagent,
		ParentSessionID: "sess_m02_panic",
		ServiceTokenID:  tok.ID,
		NodeIDs:         []string{node.ID},
		Objective:       "trigger OnRunStarted panic",
		LLM:             &LLMOverride{Client: llm, ModelID: "mock"},
		OnRunStarted: func(triageID string) {
			capturedRunID = triageID
			panic("injected_on_run_started_panic")
		},
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "panic") {
		t.Fatalf("M-02 FAILURE: expected recovered panic error, got %v", runErr)
	}
	if capturedRunID == "" {
		t.Fatal("expected OnRunStarted to capture triageID before panicking")
	}

	// Limiter slots must be completely back to zero.
	snap := eng.Limiter().Snapshot()
	if snap.Global != 0 || len(snap.PerSession) != 0 || len(snap.PerToken) != 0 {
		t.Fatalf("M-02 FAILURE: concurrency slots leaked after OnRunStarted panic: %+v", snap)
	}

	// activeRuns map must be empty.
	eng.mu.Lock()
	activeCount := len(eng.activeRuns)
	eng.mu.Unlock()
	if activeCount != 0 {
		t.Fatalf("M-02 FAILURE: expected active_runs == 0, got %d", activeCount)
	}

	// DB record must be failed with error_message == "internal_panic".
	rec, err := st.Triage().GetRunByID(ctx, capturedRunID)
	if err != nil {
		t.Fatalf("GetRunByID(%s): %v", capturedRunID, err)
	}
	if rec.Status != StatusFailed || rec.ErrorMessage != "internal_panic" {
		t.Fatalf("M-02 FAILURE: DB row = (status=%s, err=%q), want (failed, \"internal_panic\")", rec.Status, rec.ErrorMessage)
	}
	if llm.CallCount() != 0 || disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 LLM calls and 0 dispatches after panic, got llm=%d disp=%d", llm.CallCount(), disp.DispatchCount())
	}
}

// L-01 Regression: Idempotency key deduplicates & enforces 409 conflict within
// the 10-minute window; once terminal and clock advances > 10m, reusing the
// same key creates a fresh run while retaining the original audit record.
func TestSecurityRegression_L01_IdempotencyWindowTenMinutesAndAuditRetention(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	node, tok := seedAuditRegressionFixtures(t, st)

	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}

	disp := newMockDispatcher()
	llm := &scriptedLLM{
		handler: func(_ context.Context, _ int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok diagnostic summary"}},
				StopReason: wire.StopReasonStop,
			}, nil
		},
	}

	eng, err := NewEngine(Config{
		Store:           st,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderFactory{client: llm},
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	idemKey := "idem-window-test-000001"
	req1 := RunRequest{
		Origin:         OriginExternalMCP,
		ServiceTokenID: tok.ID,
		ActorLabel:     tok.ActorLabel,
		IdempotencyKey: idemKey,
		NodeIDs:        []string{node.ID},
		Objective:      "check disk latency",
		LLM:            &LLMOverride{Client: llm, ModelID: "mock"},
	}

	// 1. First run completes at T0.
	res1, err := eng.Run(ctx, req1)
	if err != nil {
		t.Fatalf("Run #1 failed: %v", err)
	}
	if res1.Status != StatusCompleted {
		t.Fatalf("Run #1 status = %s, want completed", res1.Status)
	}

	// 2. Within 10-minute window (T0 + 5m): exact same request replays Run #1.
	advanceClock(5 * time.Minute)
	replayRes, err := eng.Run(ctx, req1)
	if err != nil {
		t.Fatalf("Replay within 10m failed: %v", err)
	}
	if replayRes.TriageID != res1.TriageID {
		t.Fatalf("expected replay within 10m to return %s, got %s", res1.TriageID, replayRes.TriageID)
	}

	// 3. Within 10-minute window: same key with different objective returns ErrIdempotencyConflict.
	conflictReq := req1
	conflictReq.Objective = "different objective within 10m"
	if _, err := eng.Run(ctx, conflictReq); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict within 10m, got %v", err)
	}

	// 4. Advance clock past 10 minutes (T0 + 10m + 1s): same key creates a brand-new run!
	advanceClock(5*time.Minute + time.Second)
	res2, err := eng.Run(ctx, conflictReq)
	if err != nil {
		t.Fatalf("L-01 FAILURE: reuse after 10m window failed: %v", err)
	}
	if res2.TriageID == res1.TriageID {
		t.Fatalf("L-01 FAILURE: expected new triage run after 10m window, got replayed %s", res2.TriageID)
	}
	if res2.Status != StatusCompleted {
		t.Fatalf("Run #2 status = %s, want completed", res2.Status)
	}

	// 5. Original Run #1 audit record MUST remain intact in SQLite (only idempotency_key cleared).
	oldRec, err := st.Triage().GetRunByID(ctx, res1.TriageID)
	if err != nil {
		t.Fatalf("L-01 FAILURE: original audit record %s lost: %v", res1.TriageID, err)
	}
	if oldRec.Objective != req1.Objective || oldRec.Status != StatusCompleted {
		t.Fatalf("original audit record altered: %+v", oldRec)
	}
	if oldRec.IdempotencyKey != "" {
		t.Fatalf("expected expired run's idempotency_key cleared to empty string, got %q", oldRec.IdempotencyKey)
	}
}
