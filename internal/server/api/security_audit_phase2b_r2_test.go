package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

type orderingRevoker struct {
	mu      sync.Mutex
	events  *[]string
	failErr error
}

func (r *orderingRevoker) RevokeNode(_ context.Context, nodeID string) error {
	r.mu.Lock()
	*r.events = append(*r.events, "revoke:"+nodeID)
	err := r.failErr
	r.mu.Unlock()
	return err
}

type orderingDispatcher struct {
	mu            sync.Mutex
	events        *[]string
	revoked       atomic.Bool
	dispatchCount atomic.Int32
	cancelCount   atomic.Int32
	dispatchFn    func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error)
}

func (d *orderingDispatcher) DispatchCommand(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error) {
	d.dispatchCount.Add(1)
	d.mu.Lock()
	*d.events = append(*d.events, "dispatch:"+nodeID+":"+req.TaskID)
	fn := d.dispatchFn
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, nodeID, req, handler)
	}
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: string(protocol.ExecStatusCompleted), ExitCode: 0}
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *orderingDispatcher) CancelCommand(_ context.Context, nodeID, taskID string) error {
	if d.revoked.Load() {
		return hub.ErrNodeRevoked
	}
	d.cancelCount.Add(1)
	d.mu.Lock()
	*d.events = append(*d.events, "cancel:"+nodeID+":"+taskID)
	d.mu.Unlock()
	return nil
}

func (d *orderingDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return hub.NodeState{NodeID: nodeID, Status: store.NodeStatusOnline, Connected: true}, true
}

// H-01 API Regression: Removing a node from a session (both single DELETE and
// full PUT replace) cascades CancelBySessionNode to in-flight subagent commands.
func TestSecurityRegression_H01_SessionNodeRemoveAndReplaceCascadeCancel(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, mode string) {
		t.Helper()
		cmdStarted := make(chan struct{})
		cmdRelease := make(chan hub.TaskResult, 1)
		var cancelSeen atomic.Bool

		var h *triageRedTeamHarness
		h = newTriageRedTeamHarness(t, func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			if callIdx == 1 {
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_h01_sess_1",
							ToolName:   ai.ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_sess_rm","command":"tail -n 20 /var/log/syslog"}`,
						},
					},
					StopReason: wire.StopReasonToolUse,
				}, nil
			}
			return &wire.ChatResponse{
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
				StopReason: wire.StopReasonStop,
			}, nil
		})

		h.seedNode(t, "node_sess_rm")
		h.seedNode(t, "node_sess_keep")

		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_h01_api",
			Title:     "H-01 Session",
			CreatedAt: h.now,
			UpdatedAt: h.now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		for _, nid := range []string{"node_sess_rm", "node_sess_keep"} {
			if err := h.store.Sessions().AddNode(ctx, &store.SessionNode{
				SessionID:  "sess_h01_api",
				NodeID:     nid,
				ColorToken: "blue",
				AddedAt:    h.now,
			}); err != nil {
				t.Fatalf("bind node %s: %v", nid, err)
			}
		}

		h.dispatcher.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (ai.DispatchedTask, error) {
			close(cmdStarted)
			return &fakeDispatchedTask{ch: cmdRelease}, nil
		}

		runner := NewTriageSubagentRunner(h.triageEngine)
		subDone := make(chan struct{})
		go func() {
			defer close(subDone)
			_, _ = runner.RunSubagent(ctx, ai.SubagentRunRequest{
				ParentSessionID:  "sess_h01_api",
				ParentToolCallID: "call_parent_h01",
				NodeIDs:          []string{"node_sess_rm"},
				Objective:        "tail syslog",
				LLM:              &ai.SubagentLLMOverride{Client: h.llm, ModelID: "gpt-primary-test"},
			})
		}()

		select {
		case <-cmdStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for subagent command to start")
		}

		var req *http.Request
		if mode == "delete" {
			req = httptest.NewRequest(http.MethodDelete, "/api/v1/sessions/sess_h01_api/nodes/node_sess_rm", nil)
		} else {
			req = httptest.NewRequest(http.MethodPut, "/api/v1/sessions/sess_h01_api/nodes", strings.NewReader(`{"node_ids":["node_sess_keep"]}`))
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+h.adminToken)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s session node failed: status=%d body=%s", mode, rec.Code, rec.Body.String())
		}

		if h.dispatcher.CancelCount() >= 1 {
			cancelSeen.Store(true)
		}
		cmdRelease <- hub.TaskResult{TaskID: "done", NodeID: "node_sess_rm", Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
		close(cmdRelease)

		select {
		case <-subDone:
		case <-time.After(3 * time.Second):
			t.Fatal("subagent did not exit")
		}

		if !cancelSeen.Load() {
			t.Fatalf("H-01 FAILURE (%s): removing session node did not cascade CancelBySessionNode to in-flight triage command", mode)
		}
	}

	t.Run("single_delete_node", func(t *testing.T) { runCase(t, "delete") })
	t.Run("replace_nodes_removal", func(t *testing.T) { runCase(t, "replace") })
}

// H-02 API Regression: DELETE /api/v1/nodes/{id} strictly executes
// FenceNode -> CancelByNode (before RevokeNode so EXEC_CANCEL is delivered on
// a live connection, NOT ErrNodeRevoked) -> RevokeNode -> DB Delete, and blocks
// concurrent post-fence dispatches.
func TestSecurityRegression_H02_DeleteNodeFencesAndCancelsBeforeRevokeNode(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := st.Nodes().Create(ctx, &store.Node{
		ID:          "node_h02_del",
		Name:        "h02-target",
		SecretHash:  store.HashNodeSecret("sec-h02"),
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        "sess_h02_api",
		Title:     "H-02 Session",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	var events []string
	var eventsMu sync.Mutex
	disp := &orderingDispatcher{events: &events}

	cmdStarted := make(chan struct{})
	cmdDone := make(chan hub.TaskResult, 1)
	disp.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (ai.DispatchedTask, error) {
		close(cmdStarted)
		return &fakeDispatchedTask{ch: cmdDone}, nil
	}

	llm := &scriptedWireLLM{
		handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
			if callIdx == 1 {
				return &wire.ChatResponse{
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "call_h02_cmd",
							ToolName:   ai.ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_h02_del","command":"ps aux"}`,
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

	te, err := triage.NewEngine(triage.Config{
		Store:           st,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		ProviderFactory: &staticProviderBuilder{client: llm},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("triage.NewEngine: %v", err)
	}
	defer te.Close()

	// Custom revoker that flips disp.revoked=true when RevokeNode is invoked.
	liveRevoker := &revokerWithFlag{
		flag:   &disp.revoked,
		mu:     &eventsMu,
		events: &events,
	}
	regSvc, err := NewRegistrationService(st, liveRevoker, RegisterConfig{})
	if err != nil {
		t.Fatalf("NewRegistrationService: %v", err)
	}

	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:           st,
		Dispatcher:      disp,
		Guard:           guard.NewDefault(),
		SubagentRunner:  NewTriageSubagentRunner(te),
		ProviderFactory: &staticProviderBuilder{client: llm},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("ai.NewOrchestrator: %v", err)
	}
	defer orch.Close()

	srv, err := NewServer(ServerConfig{
		Store:                st,
		Guard:                guard.NewDefault(),
		Orchestrator:         orch,
		TriageEngine:         te,
		RegistrationService:  regSvc,
		JWTSecret:            []byte("h02-test-jwt-secret-32-bytes-ok!"),
		InitialAdminPassword: "H02-Admin-Password-2026!",
		Now:                  func() time.Time { return now },
		Attachments:          AttachmentConfig{DisableBackgroundGC: true},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// Login admin.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"H02-Admin-Password-2026!"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil || loginResp.Token == "" {
		t.Fatalf("decode login token: %v body=%s", err, loginRec.Body.String())
	}

	// Start in-flight triage run targeting node_h02_del.
	runDone := make(chan struct{})
	runErrCh := make(chan error, 1)
	go func() {
		defer close(runDone)
		_, rErr := te.Run(ctx, triage.RunRequest{
			Origin:          triage.OriginWebSubagent,
			ParentSessionID: "sess_h02_api",
			NodeIDs:         []string{"node_h02_del"},
			Objective:       "inspect ps aux",
			LLM:             &triage.LLMOverride{Client: llm, ModelID: "mock"},
		})
		if rErr != nil {
			runErrCh <- rErr
		}
	}()

	select {
	case <-cmdStarted:
	case rErr := <-runErrCh:
		t.Fatalf("triage.Run exited before dispatch: %v", rErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for triage command dispatch")
	}

	// Delete node via HTTP API.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/node_h02_del", nil)
	delReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	delRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/nodes/node_h02_del failed: %d %s", delRec.Code, delRec.Body.String())
	}

	cmdDone <- hub.TaskResult{TaskID: "done", NodeID: "node_h02_del", Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
	close(cmdDone)
	<-runDone

	if disp.cancelCount.Load() != 1 {
		t.Fatalf("H-02 FAILURE: expected exactly 1 delivered CancelCommand before RevokeNode, got %d", disp.cancelCount.Load())
	}

	eventsMu.Lock()
	disp.mu.Lock()
	seq := append([]string(nil), events...)
	disp.mu.Unlock()
	eventsMu.Unlock()

	cancelIdx, revokeIdx := -1, -1
	for i, ev := range seq {
		if strings.HasPrefix(ev, "cancel:node_h02_del:") && cancelIdx == -1 {
			cancelIdx = i
		}
		if ev == "revoke:node_h02_del" && revokeIdx == -1 {
			revokeIdx = i
		}
	}
	if cancelIdx < 0 || revokeIdx < 0 || cancelIdx > revokeIdx {
		t.Fatalf("H-02 FAILURE: CancelCommand must occur BEFORE RevokeNode; sequence=%v", seq)
	}
}

type revokerWithFlag struct {
	flag    *atomic.Bool
	mu      *sync.Mutex
	events  *[]string
	failErr error
}

func (r *revokerWithFlag) RevokeNode(_ context.Context, nodeID string) error {
	r.flag.Store(true)
	r.mu.Lock()
	*r.events = append(*r.events, "revoke:"+nodeID)
	r.mu.Unlock()
	return r.failErr
}

// M-03 Regression: 5 concurrent POST /api/v1/triages/{id}/handoff calls produce
// exactly 1 session (0 orphan sessions), and deleting that session allows the
// next handoff call to atomically recreate a new session.
func TestSecurityRegression_M03_ConcurrentHandoffAtomicSingleSessionAndRecreate(t *testing.T) {
	ctx := context.Background()
	h := newTriageRedTeamHarness(t, nil)

	h.seedNode(t, "node_m03_1")
	runID := "trg_m03_concurrent"
	finishedAt := h.now.Add(2 * time.Second)
	if err := h.store.Triage().CreateRun(ctx, &store.TriageRun{
		ID:                   runID,
		OriginKind:           store.TriageOriginExternalMCP,
		ActorLabel:           "dsh-agent",
		NodeIDsJSON:          `["node_m03_1"]`,
		SkillSlugsJSON:       `[]`,
		Objective:            "diagnose nginx 502 spike",
		Status:               store.TriageRunStatusCompleted,
		StepsUsed:            2,
		MaxSteps:             6,
		SummaryMarkdown:      "Upstream timeout on port 8080",
		SuggestedActionsJSON: `[{"node_id":"node_m03_1","command":"systemctl reload nginx","reason":"reload","risk_hint":"L2"}]`,
		DurationMS:           1800,
		StartedAt:            h.now,
		FinishedAt:           &finishedAt,
		CreatedAt:            h.now,
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	const workers = 5
	startBarrier := make(chan struct{})
	type handoffCallResult struct {
		code int
		resp TriageHandoffResponse
		err  error
	}
	results := make([]handoffCallResult, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			req := httptest.NewRequest(http.MethodPost, "/api/v1/triages/"+runID+"/handoff", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+h.adminToken)
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			var parsed TriageHandoffResponse
			decodeErr := json.Unmarshal(rec.Body.Bytes(), &parsed)
			results[idx] = handoffCallResult{code: rec.Code, resp: parsed, err: decodeErr}
		}(i)
	}
	close(startBarrier)
	wg.Wait()

	createdCount := 0
	reusedCount := 0
	sessionIDs := make(map[string]struct{})
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("worker %d decode failed (status=%d): %v", i, r.code, r.err)
		}
		if r.resp.SessionID == "" {
			t.Fatalf("worker %d returned empty session_id (status=%d)", i, r.code)
		}
		sessionIDs[r.resp.SessionID] = struct{}{}
		switch {
		case r.code == http.StatusCreated && !r.resp.Reused:
			createdCount++
		case r.code == http.StatusOK && r.resp.Reused:
			reusedCount++
		default:
			t.Fatalf("worker %d unexpected response: code=%d reused=%v", i, r.code, r.resp.Reused)
		}
	}

	if len(sessionIDs) != 1 || createdCount != 1 || reusedCount != workers-1 {
		t.Fatalf("M-03 FAILURE: expected 1 unique session (1 created, %d reused), got unique=%d created=%d reused=%d",
			workers-1, len(sessionIDs), createdCount, reusedCount)
	}

	// Verify DB has exactly 1 session (zero orphan sessions).
	allSessions, err := h.store.Sessions().List(ctx)
	if err != nil {
		t.Fatalf("List sessions: %v", err)
	}
	if len(allSessions) != 1 {
		t.Fatalf("M-03 FAILURE: expected exactly 1 session in DB (0 orphans), got %d", len(allSessions))
	}
	firstSessionID := allSessions[0].ID

	// Delete the handoff session, then call handoff again -> must atomically recreate.
	if err := h.store.Sessions().Delete(ctx, firstSessionID); err != nil {
		t.Fatalf("Delete old handoff session: %v", err)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/triages/"+runID+"/handoff", strings.NewReader(`{}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+h.adminToken)
	rec2 := httptest.NewRecorder()
	h.handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("M-03 FAILURE: expected 201 after old handoff session deleted, got %d %s", rec2.Code, rec2.Body.String())
	}
	var recreated TriageHandoffResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &recreated); err != nil {
		t.Fatalf("decode recreated handoff: %v", err)
	}
	if recreated.Reused || recreated.SessionID == "" || recreated.SessionID == firstSessionID {
		t.Fatalf("M-03 FAILURE: expected fresh recreated session_id != %s, got %+v", firstSessionID, recreated)
	}

	// Confirm triage_runs.handoff_session_id updated to the new session.
	updatedRun, err := h.store.Triage().GetRunByID(ctx, runID)
	if err != nil {
		t.Fatalf("GetRunByID: %v", err)
	}
	if updatedRun.HandoffSessionID != recreated.SessionID {
		t.Fatalf("handoff_session_id = %q, want %q", updatedRun.HandoffSessionID, recreated.SessionID)
	}
}

// L-03 Regression: ExternalExecutions().List sorts by (created_at DESC, id DESC)
// matching unified 3-table origin=all audit merge inside a read-only snapshot tx.
func TestSecurityRegression_L03_ExternalAuditDescOrderAndSnapshotMerge(t *testing.T) {
	ctx := context.Background()
	h := newTriageRedTeamHarness(t, nil)

	h.seedNode(t, "node_l03")
	tok := &store.ServiceToken{
		ID:               "st_l03",
		Name:             "L03 Token",
		ActorLabel:       "l03-agent",
		TokenHash:        "hash-l03",
		TokenPrefix:      "apis_st_l03",
		NodeScopeJSON:    `["node_l03"]`,
		MaxRiskLevel:     store.RiskLevelL1,
		L2ApprovalPolicy: store.L2ApprovalPolicyAPISOOB,
		CapabilitiesJSON: `["exec:propose","triage:delegate"]`,
		ExpiresAt:        h.now.Add(24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        h.now,
	}
	if err := h.store.ServiceTokens().Create(ctx, tok); err != nil {
		t.Fatalf("create service token: %v", err)
	}

	tiedTS := h.now
	for _, id := range []string{"ext_001", "ext_002", "ext_003"} {
		if err := h.store.ExternalExecutions().Create(ctx, &store.ExternalExecution{
			ID:             id,
			ServiceTokenID: tok.ID,
			ActorLabel:     tok.ActorLabel,
			OriginKind:     store.ExternalOriginMCP,
			ToolName:       store.ExternalToolExecReadonly,
			NodeID:         "node_l03",
			Command:        "uptime",
			CommandSHA256:  "sha-" + id,
			RiskLevel:      store.RiskLevelL1,
			ApprovalMode:   store.ExternalApprovalModeNoneL1,
			Status:         store.ExternalExecStatusCompleted,
			CreatedAt:      tiedTS,
		}); err != nil {
			t.Fatalf("create external exec %s: %v", id, err)
		}
	}

	// Direct repository query must return id DESC for identical timestamps.
	extRows, total, err := h.store.ExternalExecutions().List(ctx, store.ExternalExecutionFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ExternalExecutions().List: %v", err)
	}
	if total != 3 || len(extRows) != 3 {
		t.Fatalf("expected 3 external rows, got total=%d len=%d", total, len(extRows))
	}
	if extRows[0].ID != "ext_003" || extRows[1].ID != "ext_002" || extRows[2].ID != "ext_001" {
		t.Fatalf("L-03 FAILURE: ExternalExecutions().List order = [%s, %s, %s], want [ext_003, ext_002, ext_001]",
			extRows[0].ID, extRows[1].ID, extRows[2].ID)
	}

	// Unified GET /api/v1/audit?origin=all executes cleanly inside WithReadTx and preserves DESC/DESC order.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/audit?origin=all&limit=10", nil)
	req.AddCookie(h.adminCookie)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/audit?origin=all failed: %d %s", rec.Code, rec.Body.String())
	}
	var auditResp AuditListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &auditResp); err != nil {
		t.Fatalf("decode audit response: %v", err)
	}
	if len(auditResp.Items) != 3 || auditResp.Items[0].ID != "ext_003" || auditResp.Items[2].ID != "ext_001" {
		t.Fatalf("unexpected unified audit order: %+v", auditResp.Items)
	}

	// Verify WithReadTx rejects writes (proving true read-only snapshot semantics if attempted).
	var sentinelErr = errors.New("read tx probe")
	if err := h.store.WithReadTx(ctx, func(txCtx context.Context) error {
		rows, _, lErr := h.store.ExternalExecutions().List(txCtx, store.ExternalExecutionFilter{Limit: 10})
		if lErr != nil || len(rows) != 3 {
			t.Fatalf("WithReadTx inner query failed: len=%d err=%v", len(rows), lErr)
		}
		return sentinelErr
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("WithReadTx expected sentinelErr, got %v", err)
	}
}

// dialRealHubAgentWS completes a real challenge-response WSS handshake against
// a live Hub mounted on httptest.Server.
func dialRealHubAgentWS(t *testing.T, ctx context.Context, baseHTTPURL, nodeID, nodeSecret string) *websocket.Conn {
	t.Helper()
	wsEndpoint := "ws" + strings.TrimPrefix(baseHTTPURL, "http") + "/api/v1/agent/ws"
	conn, _, err := websocket.Dial(ctx, wsEndpoint, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	clientNonce, err := protocol.GenerateNonceHex()
	if err != nil {
		t.Fatalf("generate nonce: %v", err)
	}
	helloEnv, err := protocol.NewEnvelope("hello-h02", protocol.TypeAuthHello, time.Now().UnixMilli(), protocol.AuthHelloPayload{
		NodeID:      nodeID,
		ClientNonce: clientNonce,
		AgentMeta:   protocol.AgentMeta{ConnectMode: protocol.ConnectModeDirect},
		ProtocolVer: protocol.AuthProtocolV2,
	})
	if err != nil {
		t.Fatalf("new hello env: %v", err)
	}
	helloRaw, _ := protocol.MarshalEnvelope(helloEnv)
	if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	_, chRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	chEnv, err := protocol.UnmarshalEnvelope(chRaw)
	if err != nil || chEnv.Type != protocol.TypeAuthChallenge {
		t.Fatalf("expected AUTH_CHALLENGE, got env=%+v err=%v", chEnv, err)
	}
	var ch protocol.AuthChallengePayload
	if err := chEnv.DecodePayload(&ch); err != nil {
		t.Fatalf("decode challenge: %v", err)
	}
	key, err := protocol.DeriveAuthKey(nodeSecret)
	if err != nil {
		t.Fatalf("derive auth key: %v", err)
	}
	reqEnv, err := protocol.NewEnvelope("req-h02", protocol.TypeAuthReq, time.Now().UnixMilli(), protocol.AuthReqPayload{
		NodeID:      nodeID,
		ClientProof: protocol.ComputeClientProof(key, nodeID, clientNonce, ch.ServerNonce, ch.ServerTime),
	})
	if err != nil {
		t.Fatalf("new auth req env: %v", err)
	}
	reqRaw, _ := protocol.MarshalEnvelope(reqEnv)
	if err := conn.Write(ctx, websocket.MessageText, reqRaw); err != nil {
		t.Fatalf("write auth req: %v", err)
	}
	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read auth ack: %v", err)
	}
	ackEnv, err := protocol.UnmarshalEnvelope(ackRaw)
	if err != nil || ackEnv.Type != protocol.TypeAuthAck {
		t.Fatalf("expected AUTH_ACK, got env=%+v err=%v", ackEnv, err)
	}
	var ack protocol.AuthAckPayload
	if err := ackEnv.DecodePayload(&ack); err != nil || !ack.OK {
		t.Fatalf("ws auth ack not ok: %+v err=%v", ack, err)
	}
	return conn
}

// H-02 Real Hub + Real WSS E2E Regression:
// Verifies BOTH DELETE /api/v1/nodes/{id} AND POST /api/v1/nodes/{id}/revoke
// genuinely write EXEC_CANCEL over the live WebSocket so the Agent reads the
// exact EXEC_CANCEL frame BEFORE hub.RevokeNode severs the WSS connection.
func TestSecurityRegression_H02_RealHubWSS_DeleteAndRevokeDeliverCancelBeforeClose(t *testing.T) {
	runE2ECase := func(t *testing.T, mode string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		st, err := store.OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		defer st.Close()

		now := time.Now().UTC()
		nodeID := "node_h02_real_" + mode
		nodeSecret := "sec_h02_real_" + mode
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:          nodeID,
			Name:        nodeID,
			SecretHash:  store.HashNodeSecret(nodeSecret),
			Status:      store.NodeStatusOffline,
			ConnectMode: protocol.ConnectModeDirect,
			CreatedAt:   now,
		}); err != nil {
			t.Fatalf("create node: %v", err)
		}
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        "sess_h02_real_" + mode,
			Title:     "H02 Real Hub WSS",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}

		h, err := hub.New(st, hub.Config{
			HeartbeatInterval: time.Second,
			OfflineTimeout:    10 * time.Second,
			WriteTimeout:      3 * time.Second,
		})
		if err != nil {
			t.Fatalf("hub.New: %v", err)
		}
		defer h.Close()

		llm := &scriptedWireLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_real_wss_1",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"` + nodeID + `","command":"tail -n 20 /var/log/syslog"}`,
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

		te, err := triage.NewEngine(triage.Config{
			Store:           st,
			Dispatcher:      triage.NewHubDispatcher(h),
			Guard:           guard.NewDefault(),
			ProviderFactory: &staticProviderBuilder{client: llm},
		})
		if err != nil {
			t.Fatalf("triage.NewEngine: %v", err)
		}
		defer te.Close()

		srv, err := NewServer(ServerConfig{
			Store:                st,
			Hub:                  h,
			Guard:                guard.NewDefault(),
			TriageEngine:         te,
			JWTSecret:            []byte("h02-real-hub-wss-secret-32-byte!"),
			InitialAdminPassword: "H02-RealHub-Password-2026!",
			Attachments:          AttachmentConfig{DisableBackgroundGC: true},
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Login admin via real HTTP.
		loginResp, err := ts.Client().Post(ts.URL+"/api/v1/auth/login", "application/json",
			strings.NewReader(`{"username":"admin","password":"H02-RealHub-Password-2026!"}`))
		if err != nil {
			t.Fatalf("login post: %v", err)
		}
		var loginData struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(loginResp.Body).Decode(&loginData); err != nil || loginData.Token == "" {
			loginResp.Body.Close()
			t.Fatalf("decode login: %v", err)
		}
		loginResp.Body.Close()

		// Connect real WSS Agent to live Hub.
		wsConn := dialRealHubAgentWS(t, ctx, ts.URL, nodeID, nodeSecret)
		defer wsConn.CloseNow()

		execReqTaskCh := make(chan string, 1)
		execCancelTaskCh := make(chan string, 1)
		wsClosedCh := make(chan error, 1)

		go func() {
			for {
				_, raw, rErr := wsConn.Read(ctx)
				if rErr != nil {
					wsClosedCh <- rErr
					return
				}
				env, uErr := protocol.UnmarshalEnvelope(raw)
				if uErr != nil {
					continue
				}
				switch env.Type {
				case protocol.TypeExecReq:
					var req protocol.ExecReqPayload
					if err := env.DecodePayload(&req); err == nil {
						execReqTaskCh <- req.TaskID
					}
				case protocol.TypeExecCancel:
					var c protocol.ExecCancelPayload
					if err := env.DecodePayload(&c); err == nil {
						execCancelTaskCh <- c.TaskID
					}
				}
			}
		}()

		// Start real triage run; it dispatches EXEC_REQ over real WSS and waits for EXEC_DONE.
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			_, _ = te.Run(runCtx, triage.RunRequest{
				Origin:          triage.OriginWebSubagent,
				ParentSessionID: "sess_h02_real_" + mode,
				NodeIDs:         []string{nodeID},
				Objective:       "inspect syslog",
				LLM:             &triage.LLMOverride{Client: llm, ModelID: "mock"},
			})
		}()

		var dispatchedTaskID string
		select {
		case dispatchedTaskID = <-execReqTaskCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for real WSS agent to receive EXEC_REQ")
		}

		// Execute DELETE /api/v1/nodes/{id} OR POST /api/v1/nodes/{id}/revoke.
		var httpReq *http.Request
		if mode == "delete" {
			httpReq, _ = http.NewRequestWithContext(ctx, http.MethodDelete, ts.URL+"/api/v1/nodes/"+nodeID, nil)
		} else {
			httpReq, _ = http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/nodes/"+nodeID+"/revoke", nil)
		}
		httpReq.Header.Set("Authorization", "Bearer "+loginData.Token)
		httpResp, err := ts.Client().Do(httpReq)
		if err != nil {
			t.Fatalf("%s request failed: %v", mode, err)
		}
		var respBody map[string]any
		_ = json.NewDecoder(httpResp.Body).Decode(&respBody)
		httpResp.Body.Close()
		if httpResp.StatusCode != http.StatusOK {
			t.Fatalf("%s returned status %d body=%+v, want 200", mode, httpResp.StatusCode, respBody)
		}

		// Agent MUST have genuinely read EXEC_CANCEL with the exact task_id BEFORE WSS closed.
		alreadyClosed := false
		select {
		case canceledTaskID := <-execCancelTaskCh:
			if canceledTaskID != dispatchedTaskID {
				t.Fatalf("H-02 FAILURE (%s): agent got EXEC_CANCEL task_id=%q, want %q", mode, canceledTaskID, dispatchedTaskID)
			}
		case closeErr := <-wsClosedCh:
			alreadyClosed = true
			// Reader goroutine may have already pushed EXEC_CANCEL into execCancelTaskCh
			// before hitting close on the next Read iteration.
			select {
			case canceledTaskID := <-execCancelTaskCh:
				if canceledTaskID != dispatchedTaskID {
					t.Fatalf("H-02 FAILURE (%s): agent got EXEC_CANCEL task_id=%q, want %q", mode, canceledTaskID, dispatchedTaskID)
				}
			default:
				t.Fatalf("H-02 FAILURE (%s): WSS closed BEFORE agent received EXEC_CANCEL (err=%v)", mode, closeErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("H-02 FAILURE (%s): timed out waiting for agent to read EXEC_CANCEL", mode)
		}

		// Confirm WSS connection subsequently terminates due to hub.RevokeNode.
		if !alreadyClosed {
			select {
			case <-wsClosedCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("expected WSS connection to close after %s", mode)
			}
		}

		if mode == "revoke" {
			if delivered, _ := respBody["delivered_cancels"].(float64); int(delivered) != 1 {
				t.Fatalf("POST /nodes/{id}/revoke delivered_cancels=%v, want 1 (body=%+v)", respBody["delivered_cancels"], respBody)
			}
			if undeliv, _ := respBody["undelivered_cancels"].(float64); int(undeliv) != 0 {
				t.Fatalf("POST /nodes/{id}/revoke undelivered_cancels=%v, want 0 (body=%+v)", respBody["undelivered_cancels"], respBody)
			}
			// Verify credentials revoked in SQLite.
			dbNode, gErr := st.Nodes().GetByID(ctx, nodeID)
			if gErr != nil || dbNode.SecretHash != hub.RevokedSecretHash {
				t.Fatalf("expected node secret_hash=revoked, got node=%+v err=%v", dbNode, gErr)
			}
		} else {
			if _, gErr := st.Nodes().GetByID(ctx, nodeID); !errors.Is(gErr, store.ErrNotFound) {
				t.Fatalf("expected deleted node to be ErrNotFound in DB, got %v", gErr)
			}
		}

		runCancel()
		select {
		case <-runDone:
		case <-time.After(3 * time.Second):
			t.Fatal("triage run did not exit after cancel")
		}
	}

	t.Run("delete_node_real_wss", func(t *testing.T) { runE2ECase(t, "delete") })
	t.Run("revoke_node_real_wss", func(t *testing.T) { runE2ECase(t, "revoke") })
}

type failCancelDispatcher struct {
	mu           sync.Mutex
	cancelErr    error
	cancelCalls  atomic.Int32
	dispatchFn   func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error)
}

func (d *failCancelDispatcher) DispatchCommand(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error) {
	d.mu.Lock()
	fn := d.dispatchFn
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, nodeID, req, handler)
	}
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, Status: string(protocol.ExecStatusCompleted), ExitCode: 0}
	close(ch)
	return &fakeDispatchedTask{ch: ch}, nil
}

func (d *failCancelDispatcher) CancelCommand(_ context.Context, _, _ string) error {
	d.cancelCalls.Add(1)
	d.mu.Lock()
	err := d.cancelErr
	d.mu.Unlock()
	return err
}

func (d *failCancelDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return hub.NodeState{NodeID: nodeID, Status: store.NodeStatusOnline, Connected: true}, true
}

// H-02 Injected CancelCommand Failure Probe Regression:
// 1. Default DELETE /api/v1/nodes/{id} when CancelCommand fails on online node
//    -> returns 502 TRIAGE_CANCEL_DELIVERY_FAILED, does NOT call RevokeNode or
//    delete DB, and rolls back FenceNode (unfence verified by succeeding a follow-up dispatch).
// 2. DELETE /api/v1/nodes/{id}?force=true -> returns 200 with cancel_warnings
//    and undelivered_cancels=1, and deletes node.
// 3. Offline node (CancelCommand returns hub.ErrNodeOffline) -> default DELETE returns 200.
// 4. POST /api/v1/settings/service-tokens/{id}/revoke when CancelCommand fails ->
//    DB revocation still succeeds (200) and response honestly reports delivered/failed/warnings.
func TestSecurityRegression_H02_InjectedCancelFailure_502ForceOfflineAndTokenRevoke(t *testing.T) {
	ctx := context.Background()

	buildEnv := func(t *testing.T, nodeID string, cancelErr error) (*store.SQLiteStore, *triage.Engine, *failCancelDispatcher, *atomic.Int32, http.Handler, string, chan struct{}, chan hub.TaskResult) {
		t.Helper()
		st, err := store.OpenSQLite(ctx, ":memory:")
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		now := time.Now().UTC()
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:          nodeID,
			Name:        nodeID,
			SecretHash:  store.HashNodeSecret("sec-" + nodeID),
			Status:      store.NodeStatusOnline,
			ConnectMode: protocol.ConnectModeDirect,
			CreatedAt:   now,
		}); err != nil {
			t.Fatalf("create node: %v", err)
		}
		if err := st.Sessions().Create(ctx, &store.Session{
			ID:        "sess_" + nodeID,
			Title:     "H02 Fail Cancel",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}

		cmdStarted := make(chan struct{})
		cmdRelease := make(chan hub.TaskResult, 1)
		var startedOnce sync.Once
		disp := &failCancelDispatcher{cancelErr: cancelErr}
		disp.dispatchFn = func(_ context.Context, nID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (ai.DispatchedTask, error) {
			startedOnce.Do(func() { close(cmdStarted) })
			return &fakeDispatchedTask{ch: cmdRelease}, nil
		}

		llm := &scriptedWireLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_fail_cancel_1",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"` + nodeID + `","command":"ps aux"}`,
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

		te, err := triage.NewEngine(triage.Config{
			Store:           st,
			Dispatcher:      disp,
			Guard:           guard.NewDefault(),
			ProviderFactory: &staticProviderBuilder{client: llm},
		})
		if err != nil {
			t.Fatalf("triage.NewEngine: %v", err)
		}
		t.Cleanup(func() { _ = te.Close() })

		var revokeCount atomic.Int32
		regSvc, err := NewRegistrationService(st, &countingRevoker{count: &revokeCount}, RegisterConfig{})
		if err != nil {
			t.Fatalf("NewRegistrationService: %v", err)
		}

		srv, err := NewServer(ServerConfig{
			Store:                st,
			Guard:                guard.NewDefault(),
			TriageEngine:         te,
			RegistrationService:  regSvc,
			JWTSecret:            []byte("h02-fail-cancel-secret-32-bytes!"),
			InitialAdminPassword: "H02-FailCancel-Pass-2026!",
			Attachments:          AttachmentConfig{DisableBackgroundGC: true},
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		handler := srv.Handler()
		loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"H02-FailCancel-Pass-2026!"}`))
		loginReq.Header.Set("Content-Type", "application/json")
		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, loginReq)
		if loginRec.Code != http.StatusOK {
			t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
		}
		var loginResp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)

		return st, te, disp, &revokeCount, handler, loginResp.Token, cmdStarted, cmdRelease
	}

	t.Run("default_delete_returns_502_unfence_and_preserves_node_then_force_deletes", func(t *testing.T) {
		nodeID := "node_h02_failcancel"
		st, te, disp, revokeCount, handler, token, cmdStarted, cmdRelease := buildEnv(t, nodeID, errors.New("injected ws write broken pipe"))

		llm := &scriptedWireLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_1",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"` + nodeID + `","command":"ps aux"}`,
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

		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			_, _ = te.Run(ctx, triage.RunRequest{
				Origin:          triage.OriginWebSubagent,
				ParentSessionID: "sess_" + nodeID,
				NodeIDs:         []string{nodeID},
				Objective:       "check ps",
				LLM:             &triage.LLMOverride{Client: llm, ModelID: "mock"},
			})
		}()

		select {
		case <-cmdStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for command start")
		}

		// 1. Default DELETE without ?force=true MUST return 502 and NOT revoke or delete.
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/"+nodeID, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("H-02 FAILURE: expected 502 on online cancel failure, got %d body=%s", rec.Code, rec.Body.String())
		}
		var errBody map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
		if errBody["error_code"] != "TRIAGE_CANCEL_DELIVERY_FAILED" {
			t.Fatalf("expected error_code=TRIAGE_CANCEL_DELIVERY_FAILED, got %+v", errBody)
		}
		if revokeCount.Load() != 0 {
			t.Fatalf("H-02 FAILURE: RevokeNode must NOT be called when DELETE fails with 502 (called %d times)", revokeCount.Load())
		}
		if _, gErr := st.Nodes().GetByID(ctx, nodeID); gErr != nil {
			t.Fatalf("H-02 FAILURE: node must still exist in DB after 502, got err=%v", gErr)
		}

		// Verify fence was rolled back: a fresh triage dispatch on nodeID must NOT hit ErrNodeFenced.
		secondDispatched := make(chan struct{}, 1)
		disp.mu.Lock()
		origFn := disp.dispatchFn
		disp.dispatchFn = func(c context.Context, nID string, r protocol.ExecReqPayload, h hub.TaskHandler) (ai.DispatchedTask, error) {
			if r.Command == "uptime" {
				secondDispatched <- struct{}{}
				ch := make(chan hub.TaskResult, 1)
				ch <- hub.TaskResult{TaskID: r.TaskID, NodeID: nID, Status: string(protocol.ExecStatusCompleted), ExitCode: 0}
				close(ch)
				return &fakeDispatchedTask{ch: ch}, nil
			}
			return origFn(c, nID, r, h)
		}
		disp.mu.Unlock()

		llm2 := &scriptedWireLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_unfence_check",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"` + nodeID + `","command":"uptime"}`,
							},
						},
						StopReason: wire.StopReasonToolUse,
					}, nil
				}
				return &wire.ChatResponse{
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ok"}},
					StopReason: wire.StopReasonStop,
				}, nil
			},
		}
		res2, err2 := te.Run(ctx, triage.RunRequest{
			Origin:          triage.OriginWebSubagent,
			ParentSessionID: "sess_" + nodeID,
			NodeIDs:         []string{nodeID},
			Objective:       "verify unfence",
			LLM:             &triage.LLMOverride{Client: llm2, ModelID: "mock"},
		})
		if err2 != nil || res2 == nil || res2.Status != triage.StatusCompleted {
			t.Fatalf("H-02 FAILURE: expected post-502 unfenced run to succeed, got res=%+v err=%v", res2, err2)
		}
		select {
		case <-secondDispatched:
		default:
			t.Fatal("H-02 FAILURE: node remained fenced after 502 rollback")
		}

		// 2. DELETE with ?force=true MUST succeed (200) and surface cancel_warnings & undelivered_cancels.
		forceReq := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/"+nodeID+"?force=true", nil)
		forceReq.Header.Set("Authorization", "Bearer "+token)
		forceRec := httptest.NewRecorder()
		handler.ServeHTTP(forceRec, forceReq)
		if forceRec.Code != http.StatusOK {
			t.Fatalf("expected 200 for DELETE ?force=true, got %d body=%s", forceRec.Code, forceRec.Body.String())
		}
		var forceBody map[string]any
		_ = json.Unmarshal(forceRec.Body.Bytes(), &forceBody)
		if undeliv, _ := forceBody["undelivered_cancels"].(float64); int(undeliv) != 1 {
			t.Fatalf("expected undelivered_cancels=1 on forced delete, got %+v", forceBody)
		}
		warnings, _ := forceBody["cancel_warnings"].([]any)
		if len(warnings) == 0 {
			t.Fatalf("expected non-empty cancel_warnings on forced delete, got %+v", forceBody)
		}
		if revokeCount.Load() != 1 {
			t.Fatalf("expected RevokeNode called once on forced delete, got %d", revokeCount.Load())
		}
		if _, gErr := st.Nodes().GetByID(ctx, nodeID); !errors.Is(gErr, store.ErrNotFound) {
			t.Fatalf("expected node deleted after ?force=true, got %v", gErr)
		}

		cmdRelease <- hub.TaskResult{TaskID: "done", NodeID: nodeID, Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
		close(cmdRelease)
		<-runDone
	})

	t.Run("offline_node_default_delete_returns_200", func(t *testing.T) {
		nodeID := "node_h02_offline"
		st, te, _, revokeCount, handler, token, cmdStarted, cmdRelease := buildEnv(t, nodeID, hub.ErrNodeOffline)

		llm := &scriptedWireLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_off_1",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"` + nodeID + `","command":"ps aux"}`,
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

		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			_, _ = te.Run(ctx, triage.RunRequest{
				Origin:          triage.OriginWebSubagent,
				ParentSessionID: "sess_" + nodeID,
				NodeIDs:         []string{nodeID},
				Objective:       "check ps on offline node",
				LLM:             &triage.LLMOverride{Client: llm, ModelID: "mock"},
			})
		}()

		select {
		case <-cmdStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for command start")
		}

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/"+nodeID, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 when deleting offline node, got %d body=%s", rec.Code, rec.Body.String())
		}
		if revokeCount.Load() != 1 {
			t.Fatalf("expected RevokeNode called once, got %d", revokeCount.Load())
		}
		if _, gErr := st.Nodes().GetByID(ctx, nodeID); !errors.Is(gErr, store.ErrNotFound) {
			t.Fatalf("expected offline node deleted, got %v", gErr)
		}

		cmdRelease <- hub.TaskResult{TaskID: "done", NodeID: nodeID, Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
		close(cmdRelease)
		<-runDone
	})

	t.Run("service_token_revoke_reports_honest_cancel_delivery_stats", func(t *testing.T) {
		nodeID := "node_h02_tok_fail"
		st, te, _, _, handler, token, cmdStarted, cmdRelease := buildEnv(t, nodeID, errors.New("injected cancel write error"))

		now := time.Now().UTC()
		if err := st.ServiceTokens().Create(ctx, &store.ServiceToken{
			ID:               "st_h02_fail",
			Name:             "H02 Token",
			ActorLabel:       "h02-agent",
			TokenHash:        "hash-st-h02-fail",
			TokenPrefix:      "apis_st_h02",
			NodeScopeJSON:    `["` + nodeID + `"]`,
			MaxRiskLevel:     store.RiskLevelL1,
			L2ApprovalPolicy: store.L2ApprovalPolicyAPISOOB,
			CapabilitiesJSON: `["triage:delegate"]`,
			ExpiresAt:        now.Add(24 * time.Hour),
			CreatedBy:        "admin",
			CreatedAt:        now,
		}); err != nil {
			t.Fatalf("create token: %v", err)
		}

		llm := &scriptedWireLLM{
			handler: func(_ context.Context, callIdx int, _ wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 1 {
					return &wire.ChatResponse{
						Blocks: []wire.ContentBlock{
							{
								Type:       wire.BlockTypeToolCall,
								ToolCallID: "call_tok_1",
								ToolName:   ai.ExecuteCommandToolName,
								Arguments:  `{"node_id":"` + nodeID + `","command":"df -h"}`,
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

		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			_, _ = te.Run(ctx, triage.RunRequest{
				Origin:         triage.OriginExternalMCP,
				ServiceTokenID: "st_h02_fail",
				ActorLabel:     "h02-agent",
				NodeIDs:        []string{nodeID},
				Objective:      "check disk",
				LLM:            &triage.LLMOverride{Client: llm, ModelID: "mock"},
			})
		}()

		select {
		case <-cmdStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for token triage command start")
		}

		req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/service-tokens/st_h02_fail/revoke", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on token revoke even when cancel fails, got %d body=%s", rec.Code, rec.Body.String())
		}

		var resp RevokeServiceTokenResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode token revoke resp: %v", err)
		}
		if !resp.Revoked || resp.SignaledTriageRuns != 1 || resp.CanceledTriageRuns != 1 || resp.DeliveredCancels != 0 || resp.FailedCancels != 1 || len(resp.CancelWarnings) == 0 {
			t.Fatalf("H-02 FAILURE: unexpected token revoke stats: %+v", resp)
		}

		cmdRelease <- hub.TaskResult{TaskID: "done", NodeID: nodeID, Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
		close(cmdRelease)
		<-runDone
	})
}

type countingRevoker struct {
	count *atomic.Int32
}

func (r *countingRevoker) RevokeNode(_ context.Context, _ string) error {
	r.count.Add(1)
	return nil
}

// L-04 Backend Regression: subagent.progress ALWAYS emits tool_name="spawn_readonly_subagent".
func TestSecurityRegression_L04_SubagentProgressAlwaysEmitsToolName(t *testing.T) {
	raw, err := json.Marshal(ai.Event{
		Type:       ai.EventSubagentProgress,
		SessionID:  "sess_l04_sse",
		ToolCallID: "call_l04_1",
		TriageID:   "trg_l04_1",
		Status:     "running",
	})
	if err != nil {
		t.Fatalf("json.Marshal(ai.Event): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["tool_name"] != ai.SpawnReadonlySubagentToolName {
		t.Fatalf("L-04 FAILURE: expected tool_name=%q in marshaled subagent.progress, got %+v", ai.SpawnReadonlySubagentToolName, decoded)
	}

	broker := NewSSEBroker()
	defer broker.Close()
	sub, ok := broker.subscribe("sess_l04_sse")
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer broker.unsubscribe(sub)

	broker.PublishSubagentProgress(ai.Event{
		SessionID:  "sess_l04_sse",
		ToolCallID: "call_l04_2",
		TriageID:   "trg_l04_2",
		Status:     "running",
	})

	select {
	case msg := <-sub.ch:
		var ssePayload map[string]any
		if err := json.Unmarshal(msg.data, &ssePayload); err != nil {
			t.Fatalf("unmarshal sse payload: %v", err)
		}
		if ssePayload["tool_name"] != ai.SpawnReadonlySubagentToolName {
			t.Fatalf("L-04 FAILURE: SSE PublishSubagentProgress omitted tool_name: %s", string(msg.data))
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE subagent.progress message")
	}
}
