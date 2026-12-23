package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type r09PaginationProbeRepo struct {
	store.SessionRepository

	mu                 sync.Mutex
	onFirstFiltered    func(ctx context.Context)
	firstFilteredFired bool
	onListIDsByNode    func(ctx context.Context)
	capturedIDs        []string
	listFilteredCalls  atomic.Int64
	listIDsByNodeCalls atomic.Int64
}

func (r *r09PaginationProbeRepo) ListFiltered(ctx context.Context, filter store.SessionFilter) ([]*store.SessionListRow, int, error) {
	r.listFilteredCalls.Add(1)
	rows, total, err := r.SessionRepository.ListFiltered(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	if filter.Offset == 0 {
		r.mu.Lock()
		cb := r.onFirstFiltered
		shouldFire := cb != nil && !r.firstFilteredFired
		if shouldFire {
			r.firstFilteredFired = true
		}
		r.mu.Unlock()
		if shouldFire {
			cb(ctx)
		}
	}
	return rows, total, nil
}

func (r *r09PaginationProbeRepo) ListIDsByNode(ctx context.Context, nodeID string) ([]string, error) {
	r.listIDsByNodeCalls.Add(1)
	r.mu.Lock()
	cb := r.onListIDsByNode
	r.mu.Unlock()
	if cb != nil {
		cb(ctx)
	}
	ids, err := r.SessionRepository.ListIDsByNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.capturedIDs = append([]string(nil), ids...)
	r.mu.Unlock()
	return ids, nil
}

// TestBatch7_R09_DeleteNodeOver200SessionsConcurrentPrepareUserMessageNoMissedLock
// replicates the 5th-round audit pagination-drift probe end-to-end:
//   - 205 sessions (sess_pg_000..sess_pg_204) are bound to node_pg, with
//     sess_pg_000 having the oldest updated_at (tail of page 2 under updated_at DESC).
//   - sess_pg_000 holds its real per-session scope RLock inside an in-flight
//     Orchestrator command dispatch.
//   - While handleDeleteNode runs, concurrent Orchestrator.PrepareUserMessage
//     updates sess_pg_000.updated_at to the newest timestamp.
//   - handleDeleteNode MUST block until sess_pg_000 releases its per-session scope
//     RLock, with all 205 unique sessions covered, 0 missed locks, 0 duplicates,
//     and 0 deadlocks.
func TestBatch7_R09_DeleteNodeOver200SessionsConcurrentPrepareUserMessageNoMissedLock(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "r09_batch7.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	probeRepo := &r09PaginationProbeRepo{
		SessionRepository: st.Sessions(),
	}
	wrappedStore := &hookSessionStore{Store: st, sessions: probeRepo}

	clk := newFakeClock()
	baseTime := clk.Now()

	dispatchEntered := make(chan struct{})
	releaseDispatch := make(chan struct{})
	var dispatchOnce sync.Once

	disp := newFakeDispatcher()
	disp.SetOnline("node_pg")
	disp.onExec = func(execCtx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error) {
		dispatchOnce.Do(func() { close(dispatchEntered) })
		select {
		case <-releaseDispatch:
		case <-execCtx.Done():
			return nil, execCtx.Err()
		}
		ch := make(chan hub.TaskResult, 1)
		res := hub.TaskResult{
			TaskID:     req.TaskID,
			NodeID:     nodeID,
			ExitCode:   0,
			Status:     string(protocol.ExecStatusCompleted),
			DurationMS: 5,
		}
		if handler.OnDone != nil {
			handler.OnDone(res)
		}
		ch <- res
		close(ch)
		return &fakeDispatchedTask{doneCh: ch}, nil
	}

	var llmStep atomic.Int32
	llm := &scriptedLLMClient{
		handler: func(_ context.Context, _ ai.ChatRequest, _ func(ai.StreamDelta)) (*ai.ChatResponse, error) {
			if llmStep.Add(1) == 1 {
				return &ai.ChatResponse{
					Content: "checking uptime",
					ToolCalls: []ai.ToolCall{
						{
							ID:   "tc_r09_pg_000",
							Type: "function",
							Function: ai.FunctionCall{
								Name:      "execute_command",
								Arguments: `{"node_id":"node_pg","command":"uptime","reason":"hold per-session scope RLock"}`,
							},
						},
					},
					FinishReason: "tool_calls",
				}, nil
			}
			return &ai.ChatResponse{Content: "done", FinishReason: "stop"}, nil
		},
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:      wrappedStore,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { _ = orch.Close() })

	srv, err := api.NewServer(api.ServerConfig{
		Store:        wrappedStore,
		Orchestrator: orch,
		CookieSecure: false,
		MasterKey:    bytes.Repeat([]byte{0x71}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// Setup admin and obtain bearer token.
	setupReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"Batch7Admin#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupReq.Header.Set("Origin", "http://127.0.0.1:8080")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup failed: %d %s", setupRec.Code, setupRec.Body.String())
	}
	var setupResp api.AuthTokenResponse
	if err := json.Unmarshal(setupRec.Body.Bytes(), &setupResp); err != nil {
		t.Fatalf("decode setup: %v", err)
	}
	token := setupResp.Token

	if err := st.Nodes().Create(ctx, &store.Node{
		ID:         "node_pg",
		Name:       "node_pg",
		SecretHash: store.HashNodeSecret("secret-node-pg"),
		Status:     store.NodeStatusOnline,
		CreatedAt:  baseTime,
	}); err != nil {
		t.Fatalf("seed node_pg: %v", err)
	}

	const totalBound = 205
	for i := 0; i < totalBound; i++ {
		sid := fmt.Sprintf("sess_pg_%03d", i)
		ts := baseTime.Add(time.Duration(i) * time.Second)
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: ts,
			UpdatedAt: ts,
		}); err != nil {
			t.Fatalf("seed session %s: %v", sid, err)
		}
		if err := st.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID:  sid,
			NodeID:     "node_pg",
			ColorToken: "blue",
			AddedAt:    ts,
		}); err != nil {
			t.Fatalf("bind %s: %v", sid, err)
		}
	}
	for _, sid := range []string{"sess_unbound_a", "sess_unbound_b"} {
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        sid,
			Title:     sid,
			CreatedAt: baseTime,
			UpdatedAt: baseTime,
		}); err != nil {
			t.Fatalf("seed unbound %s: %v", sid, err)
		}
	}

	// Start a real RunTurn on sess_pg_000 while clk is still at baseTime so
	// sess_pg_000 remains the oldest updated_at (tail of page 2 under DESC sort),
	// and pause inside DispatchCommand while Orchestrator holds sess_pg_000's
	// per-session scope RLock.
	runDone := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, "sess_pg_000", "initial check", ai.RunOptions{LLMClient: llm})
		runDone <- runErr
	}()

	select {
	case <-dispatchEntered:
	case runErr := <-runDone:
		t.Fatalf("RunTurn finished early before holding scope RLock: %v", runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sess_pg_000 to hold per-session scope RLock")
	}

	// Advance clock so concurrent PrepareUserMessage pushes sess_pg_000 to the
	// very top of updated_at DESC ordering.
	clk.Advance(10 * time.Minute)

	// Hook legacy ListFiltered page 1 boundary to deterministically trigger
	// pagination drift if ListFiltered is still used: sess_pg_000 starts at the
	// tail of page 2 (oldest updated_at) and is promoted to page 1 AFTER page 1
	// has been read, causing page 2 (Offset: 200) to skip sess_pg_000.
	startConcurrentWriter := make(chan struct{})
	var startWriterOnce sync.Once
	probeRepo.mu.Lock()
	probeRepo.onFirstFiltered = func(callCtx context.Context) {
		if _, _, prepErr := orch.PrepareUserMessage(callCtx, "sess_pg_000", "concurrent user message", nil, 0, nil); prepErr != nil {
			t.Errorf("PrepareUserMessage during pagination: %v", prepErr)
		}
		startWriterOnce.Do(func() { close(startConcurrentWriter) })
	}
	probeRepo.onListIDsByNode = func(callCtx context.Context) {
		if _, _, prepErr := orch.PrepareUserMessage(callCtx, "sess_pg_000", "concurrent user message before ListIDsByNode", nil, 0, nil); prepErr != nil {
			t.Errorf("PrepareUserMessage before ListIDsByNode: %v", prepErr)
		}
		startWriterOnce.Do(func() { close(startConcurrentWriter) })
	}
	probeRepo.mu.Unlock()

	// Also concurrently call PrepareUserMessage once enumeration begins so real
	// concurrent writes overlap with the deletion window.
	stopWriter := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		select {
		case <-startConcurrentWriter:
		case <-stopWriter:
			return
		}
		for i := 0; ; i++ {
			select {
			case <-stopWriter:
				return
			default:
			}
			clk.Advance(time.Millisecond)
			_, _, _ = orch.PrepareUserMessage(ctx, "sess_pg_000", fmt.Sprintf("concurrent msg %d", i), nil, 0, nil)
			select {
			case <-stopWriter:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()

	delRec := httptest.NewRecorder()
	delDone := make(chan struct{})
	go func() {
		defer close(delDone)
		req := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8080/api/v1/nodes/node_pg", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(delRec, req)
	}()

	// handleDeleteNode MUST block waiting for sess_pg_000's per-session scope RLock!
	select {
	case <-delDone:
		close(stopWriter)
		writerWG.Wait()
		close(releaseDispatch)
		<-runDone
		t.Fatalf("R-09 FAILURE: handleDeleteNode completed (HTTP %d) while sess_pg_000 still held per-session scope RLock (listFilteredCalls=%d)",
			delRec.Code, probeRepo.listFilteredCalls.Load())
	case <-time.After(150 * time.Millisecond):
		// Expected: handleDeleteNode is blocked on sess_pg_000's write barrier.
	}

	// Release sess_pg_000's RLock and verify deletion completes cleanly without deadlock.
	close(releaseDispatch)

	select {
	case <-delDone:
	case <-time.After(5 * time.Second):
		close(stopWriter)
		writerWG.Wait()
		t.Fatal("R-09 FAILURE: handleDeleteNode deadlocked after releasing sess_pg_000 RLock")
	}

	close(stopWriter)
	writerWG.Wait()

	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("RunTurn returned error: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn did not finish after releasing dispatch")
	}

	if delRec.Code != http.StatusOK {
		t.Fatalf("handleDeleteNode got HTTP %d, want 200: %s", delRec.Code, delRec.Body.String())
	}
	if got := probeRepo.listFilteredCalls.Load(); got != 0 {
		t.Fatalf("R-09 FAILURE: handleDeleteNode must not call paginated ListFiltered, got %d calls", got)
	}
	if got := probeRepo.listIDsByNodeCalls.Load(); got != 1 {
		t.Fatalf("R-09 FAILURE: handleDeleteNode expected 1 ListIDsByNode call, got %d", got)
	}
	probeRepo.mu.Lock()
	captured := append([]string(nil), probeRepo.capturedIDs...)
	probeRepo.mu.Unlock()
	if len(captured) != totalBound {
		t.Fatalf("R-09 FAILURE: ListIDsByNode captured %d sessions, want %d", len(captured), totalBound)
	}
	seen := make(map[string]struct{}, len(captured))
	for i, sid := range captured {
		want := fmt.Sprintf("sess_pg_%03d", i)
		if sid != want {
			t.Fatalf("R-09 FAILURE: captured[%d] = %q, want %q", i, sid, want)
		}
		if _, dup := seen[sid]; dup {
			t.Fatalf("R-09 FAILURE: duplicate session %q in captured affected IDs", sid)
		}
		seen[sid] = struct{}{}
	}
	if _, err := st.Nodes().GetByID(ctx, "node_pg"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected node_pg to be deleted (ErrNotFound), got %v", err)
	}
	if bindings, err := st.Sessions().ListNodes(ctx, "sess_pg_000"); err != nil {
		t.Fatalf("ListNodes(sess_pg_000): %v", err)
	} else if len(bindings) != 0 {
		t.Fatalf("expected 0 remaining bindings on sess_pg_000, got %d", len(bindings))
	}
}
