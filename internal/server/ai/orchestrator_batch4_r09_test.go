package ai

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch4_R09_ConcurrentRemoveNodeAndSubmitApproval_ZeroPostRemovalDispatch(t *testing.T) {
	for round := 0; round < 20; round++ {
		t.Run(fmt.Sprintf("round_%d", round), func(t *testing.T) {
			st := setupTestStore(t)
			baseDisp := newMockDispatcher()
			sessionID := seedBasicTopology(t, st, baseDisp)

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			var (
				removed         atomic.Bool
				dispatchedAfter atomic.Int32
			)
			disp := &syncCheckDispatcher{
				inner: baseDisp,
				onDispatch: func(nodeID string) {
					// Runs synchronously INSIDE DispatchCommand while orchestrator holds
					// per-session scopeMu.RLock(). If MutateSessionScope already removed
					// node_app under scopeMu.Lock(), this MUST NEVER fire!
					if nodeID == "node_app" && removed.Load() {
						dispatchedAfter.Add(1)
					}
				},
			}

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						Content: "restarting nginx",
						ToolCalls: []ToolCall{
							toolCallJSON("tc_r09_race", "node_app", "systemctl restart nginx", "restart"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "done"}, nil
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
			t.Fatalf("round %d NewOrchestrator: %v", round, err)
		}

		runDone := make(chan error, 1)
		go func() {
			_, runErr := orch.RunTurn(ctx, sessionID, "restart nginx", RunOptions{})
			runDone <- runErr
		}()

		var pending PendingApproval
		select {
		case pending = <-approvalCh:
		case err := <-runDone:
			orch.Close()
			t.Fatalf("round %d RunTurn ended early: %v", round, err)
		case <-ctx.Done():
			orch.Close()
			t.Fatalf("round %d timed out waiting for approval", round)
		}

		// Race MutateSessionScope(RemoveNode) against SubmitApproval under the per-session barrier.
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = orch.MutateSessionScope(ctx, sessionID, []string{"node_app"}, func(c context.Context) error {
				err := st.Sessions().RemoveNode(c, sessionID, "node_app")
				if err == nil {
					removed.Store(true)
				}
				return err
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = orch.SubmitApproval(ctx, ApprovalDecision{
				TaskID: pending.TaskID,
				Action: ApprovalActionApprove,
			})
		}()
		close(start)
		wg.Wait()

		select {
		case err := <-runDone:
			if err != nil {
				orch.Close()
				t.Fatalf("round %d RunTurn failed: %v", round, err)
			}
		case <-time.After(5 * time.Second):
			orch.Close()
			t.Fatalf("round %d RunTurn hung", round)
		}
		orch.Close()

			if leaked := dispatchedAfter.Load(); leaked != 0 {
				t.Fatalf("R-09 FAILURE round %d: %d command(s) dispatched after node removal", round, leaked)
			}
		})
	}
}

func TestBatch4_R09_StaleScopeGenerationBlocksApprovalEvenAfterReAdd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	var dispatched atomic.Int32
	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		dispatched.Add(1)
		return execBehavior{
			result: hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: "success", ExitCode: 0},
		}
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					Content: "restarting nginx",
					ToolCalls: []ToolCall{
						toolCallJSON("tc_r09_gen", "node_app", "systemctl restart nginx", "restart"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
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
		_, runErr := orch.RunTurn(ctx, sessionID, "restart nginx", RunOptions{})
		runDone <- runErr
	}()

	var pending PendingApproval
	select {
	case pending = <-approvalCh:
	case err := <-runDone:
		t.Fatalf("RunTurn ended early: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for approval")
	}

	// Remove and re-add node_app so node_app is back in scope, BUT ScopeGeneration has changed!
	if err := st.Sessions().RemoveNode(ctx, sessionID, "node_app"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  sessionID,
		NodeID:     "node_app",
		ColorToken: "blue",
		AddedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatalf("AddNode: %v", err)
	}

	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID: pending.TaskID,
		Action: ApprovalActionApprove,
	}); err == nil {
		t.Fatal("R-09 FAILURE: SubmitApproval succeeded despite stale ScopeGeneration after remove+re-add")
	}

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn hung after stale ScopeGeneration rejection")
	}

	if dispatched.Load() != 0 {
		t.Fatalf("R-09 FAILURE: dispatched %d commands despite stale ScopeGeneration", dispatched.Load())
	}
}

type syncCheckDispatcher struct {
	inner      *mockDispatcher
	onDispatch func(nodeID string)
}

func (d *syncCheckDispatcher) DispatchCommand(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error) {
	if d.onDispatch != nil {
		d.onDispatch(nodeID)
	}
	return d.inner.DispatchCommand(ctx, nodeID, req, handler)
}

func (d *syncCheckDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	return d.inner.CancelCommand(ctx, nodeID, taskID)
}

func (d *syncCheckDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return d.inner.GetNodeState(nodeID)
}

func TestBatch5_R09_MutateMultiSessionScopeAndDynamicBarrier(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()

	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, nid := range []string{"node_a", "node_b"} {
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:         nid,
			Name:       nid,
			SecretHash: "hash-" + nid,
			Status:     store.NodeStatusOnline,
			CreatedAt:  now,
		}); err != nil {
			t.Fatalf("create node %s: %v", nid, err)
		}
	}
	for _, sid := range []string{"sess_1", "sess_2"} {
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
		if err := st.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID: sid, NodeID: "node_a", ColorToken: "blue", AddedAt: now,
		}); err != nil {
			t.Fatalf("bind node_a to %s: %v", sid, err)
		}
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Guard:      guard.NewDefault(),
		Dispatcher: disp,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Seed a pending approval on sess_2 for node_a, then run MutateMultiSessionScope
	// with unsorted duplicate session IDs (verifies canonical lock ordering & revocation).
	decisionCh := make(chan approvalOutcome, 1)
	orch.mu.Lock()
	orch.pending["task_multi_1"] = &pendingEntry{
		info: PendingApproval{
			TaskID:    "task_multi_1",
			SessionID: "sess_2",
			NodeID:    "node_a",
			Command:   "systemctl restart nginx",
			RiskLevel: guard.RiskLevelL2,
		},
		decisionCh: decisionCh,
	}
	orch.mu.Unlock()

	if err := orch.MutateMultiSessionScope(ctx, []string{"sess_2", "sess_1", "sess_2"}, []string{"node_a"}, func(ctx context.Context) error {
		return st.Nodes().Delete(ctx, "node_a")
	}); err != nil {
		t.Fatalf("MutateMultiSessionScope: %v", err)
	}

	select {
	case dec := <-decisionCh:
		if !dec.scopeRevoked {
			t.Fatalf("expected revoked decision to have scopeRevoked=true, got %+v", dec)
		}
	case <-time.After(time.Second):
		t.Fatal("R-09 FAILURE: pending approval on sess_2 was not revoked during MutateMultiSessionScope node deletion")
	}

	// Verify MutateSessionScopeDynamic computes removed IDs inside lock and revokes pending approval.
	if err := st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID: "sess_1", NodeID: "node_b", ColorToken: "green", AddedAt: now,
	}); err != nil {
		t.Fatalf("bind node_b: %v", err)
	}
	decisionCh2 := make(chan approvalOutcome, 1)
	orch.mu.Lock()
	orch.pending["task_dyn_1"] = &pendingEntry{
		info: PendingApproval{
			TaskID:    "task_dyn_1",
			SessionID: "sess_1",
			NodeID:    "node_b",
			Command:   "systemctl restart nginx",
			RiskLevel: guard.RiskLevelL2,
		},
		decisionCh: decisionCh2,
	}
	orch.mu.Unlock()

	if err := orch.MutateSessionScopeDynamic(ctx, "sess_1", func(ctx context.Context) ([]string, error) {
		if err := st.Sessions().ReplaceNodes(ctx, "sess_1", nil); err != nil {
			return nil, err
		}
		return []string{"node_b"}, nil
	}); err != nil {
		t.Fatalf("MutateSessionScopeDynamic: %v", err)
	}
	select {
	case dec := <-decisionCh2:
		if !dec.scopeRevoked {
			t.Fatalf("expected dynamic revoked decision to have scopeRevoked=true, got %+v", dec)
		}
	case <-time.After(time.Second):
		t.Fatal("R-09 FAILURE: MutateSessionScopeDynamic did not revoke pending approval")
	}
}

func TestBatch6_R09_MutateGlobalNodeDeleteScope_BlocksConcurrentAddAndNoDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	now := time.Now().UTC().Truncate(time.Millisecond)

	for _, nid := range []string{"node_del_1", "node_del_2"} {
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:         nid,
			Name:       nid,
			SecretHash: "hash-" + nid,
			Status:     store.NodeStatusOnline,
			CreatedAt:  now,
		}); err != nil {
			t.Fatalf("create node %s: %v", nid, err)
		}
	}
	for _, sid := range []string{"sess_a", "sess_b"} {
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session %s: %v", sid, err)
		}
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Guard:      guard.NewDefault(),
		Dispatcher: disp,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// 1. Verify different sessions still mutate concurrently under scopeMembershipMu.RLock().
	s1Entered := make(chan struct{})
	s2Entered := make(chan struct{})
	releaseBoth := make(chan struct{})
	var concWG sync.WaitGroup
	concWG.Add(2)
	go func() {
		defer concWG.Done()
		_ = orch.MutateSessionScope(ctx, "sess_a", nil, func(context.Context) error {
			close(s1Entered)
			<-releaseBoth
			return nil
		})
	}()
	go func() {
		defer concWG.Done()
		_ = orch.MutateSessionScope(ctx, "sess_b", nil, func(context.Context) error {
			close(s2Entered)
			<-releaseBoth
			return nil
		})
	}()
	select {
	case <-s1Entered:
	case <-time.After(2 * time.Second):
		close(releaseBoth)
		t.Fatal("sess_a MutateSessionScope did not enter")
	}
	select {
	case <-s2Entered:
	case <-time.After(2 * time.Second):
		close(releaseBoth)
		t.Fatal("different-session MutateSessionScope blocked each other unexpectedly")
	}
	close(releaseBoth)
	concWG.Wait()

	// 2. Global node delete holds scopeMembershipMu.Lock() during listAffectedFn:
	//    a concurrent MutateSessionScope(add) MUST block until delete finishes.
	listEntered := make(chan struct{})
	releaseList := make(chan struct{})
	delDone := make(chan error, 1)
	go func() {
		delDone <- orch.MutateGlobalNodeDeleteScope(ctx, "node_del_1",
			func(c context.Context) ([]string, error) {
				rows, _, lerr := st.Sessions().ListFiltered(c, store.SessionFilter{NodeID: "node_del_1"})
				if lerr != nil {
					return nil, lerr
				}
				var ids []string
				for _, r := range rows {
					ids = append(ids, r.Session.ID)
				}
				close(listEntered)
				<-releaseList
				return ids, nil
			},
			func(c context.Context) error {
				return st.Nodes().Delete(c, "node_del_1")
			},
		)
	}()

	<-listEntered

	addDone := make(chan error, 1)
	go func() {
		addDone <- orch.MutateSessionScope(ctx, "sess_a", nil, func(c context.Context) error {
			return st.Sessions().AddNode(c, &store.SessionNode{
				SessionID:  "sess_a",
				NodeID:     "node_del_1",
				ColorToken: "blue",
				AddedAt:    now,
			})
		})
	}()

	select {
	case err := <-addDone:
		close(releaseList)
		<-delDone
		t.Fatalf("R-09 FAILURE: concurrent AddNode slipped past MutateGlobalNodeDeleteScope barrier (err=%v)", err)
	case <-time.After(80 * time.Millisecond):
		// Expected: add is blocked by exclusive scopeMembershipMu.Lock().
	}

	close(releaseList)
	if err := <-delDone; err != nil {
		t.Fatalf("MutateGlobalNodeDeleteScope failed: %v", err)
	}
	if err := <-addDone; err == nil {
		t.Fatal("R-09 FAILURE: AddNode succeeded after node_del_1 was deleted")
	}

	// 3. Reverse ordering: MutateSessionScope adds node_del_2 while holding barrier,
	//    concurrent MutateGlobalNodeDeleteScope waits, then enumerates sess_b inside lock
	//    and revokes pending approval on sess_b for node_del_2.
	decisionCh := make(chan approvalOutcome, 1)
	orch.mu.Lock()
	orch.pending["task_global_del_2"] = &pendingEntry{
		info: PendingApproval{
			TaskID:    "task_global_del_2",
			SessionID: "sess_b",
			NodeID:    "node_del_2",
			Command:   "systemctl restart nginx",
			RiskLevel: guard.RiskLevelL2,
		},
		decisionCh: decisionCh,
	}
	orch.mu.Unlock()

	addEntered := make(chan struct{})
	releaseAdd := make(chan struct{})
	add2Done := make(chan error, 1)
	go func() {
		add2Done <- orch.MutateSessionScope(ctx, "sess_b", nil, func(c context.Context) error {
			if err := st.Sessions().AddNode(c, &store.SessionNode{
				SessionID:  "sess_b",
				NodeID:     "node_del_2",
				ColorToken: "green",
				AddedAt:    now,
			}); err != nil {
				return err
			}
			close(addEntered)
			<-releaseAdd
			return nil
		})
	}()

	<-addEntered

	del2Done := make(chan error, 1)
	go func() {
		del2Done <- orch.MutateGlobalNodeDeleteScope(ctx, "node_del_2",
			func(c context.Context) ([]string, error) {
				rows, _, lerr := st.Sessions().ListFiltered(c, store.SessionFilter{NodeID: "node_del_2"})
				if lerr != nil {
					return nil, lerr
				}
				var ids []string
				for _, r := range rows {
					ids = append(ids, r.Session.ID)
				}
				return ids, nil
			},
			func(c context.Context) error {
				return st.Nodes().Delete(c, "node_del_2")
			},
		)
	}()

	select {
	case err := <-del2Done:
		close(releaseAdd)
		<-add2Done
		t.Fatalf("R-09 FAILURE: MutateGlobalNodeDeleteScope returned while MutateSessionScope held write barrier (err=%v)", err)
	case <-time.After(80 * time.Millisecond):
		// Expected: delete waits for MutateSessionScope to release scopeMembershipMu.RLock().
	}

	close(releaseAdd)
	if err := <-add2Done; err != nil {
		t.Fatalf("add2 failed: %v", err)
	}
	if err := <-del2Done; err != nil {
		t.Fatalf("del2 failed: %v", err)
	}
	select {
	case dec := <-decisionCh:
		if !dec.scopeRevoked {
			t.Fatalf("expected revoked decision scopeRevoked=true, got %+v", dec)
		}
	case <-time.After(time.Second):
		t.Fatal("R-09 FAILURE: pending approval on late-bound sess_b was not revoked by MutateGlobalNodeDeleteScope")
	}
}
