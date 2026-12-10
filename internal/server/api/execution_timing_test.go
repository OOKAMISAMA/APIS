package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func setupTimingTestSession(t *testing.T, env *testEnv, token string) (string, string) {
	t.Helper()
	ctx := context.Background()

	// Seed an online node (leave default LLM provider unseeded so Orchestrator uses env.llm).
	nodeID := "node_timing_01"
	if err := env.store.Nodes().Create(ctx, &store.Node{
		ID:          nodeID,
		Name:        "app-01",
		SecretHash:  "hash",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   env.clock.Now(),
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	env.dispatcher.SetOnline(nodeID)

	// Create session bound to node.
	sessResp, sessRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "Timing Test Session",
		"node_ids": []string{nodeID},
	})
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", sessResp.StatusCode, sessRaw)
	}
	var sess api.SessionResponse
	if err := json.Unmarshal(sessRaw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	return sess.ID, nodeID
}

func TestSessionDetail_RunningTiming_L1_L2_Abort_And_AuthoritativeIsRunning(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("TimingPass123!")
	sessionID, nodeID := setupTimingTestSession(t, env, token)

	// 1. Authoritative is_running during LLM thinking (no running tool card yet).
	llmEnteredCh := make(chan struct{}, 1)
	llmReleaseCh := make(chan struct{})
	taskStartedCh := make(chan string, 2)
	taskDoneCh := make(chan hub.TaskResult, 1)

	var stepMu sync.Mutex
	step := 0
	env.llm.handler = func(ctx context.Context, req ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		stepMu.Lock()
		step++
		cur := step
		stepMu.Unlock()

		if cur == 1 {
			select {
			case llmEnteredCh <- struct{}{}:
			default:
			}
			select {
			case <-llmReleaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &ai.ChatResponse{
				Content: "Running L1 check",
				ToolCalls: []ai.ToolCall{
					{
						ID:   "tc_l1",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"` + nodeID + `","command":"df -h","reason":"check disk"}`,
						},
					},
				},
			}, nil
		}
		if cur == 2 {
			// Return L2 command requiring human approval.
			return &ai.ChatResponse{
				Content: "Reloading nginx",
				ToolCalls: []ai.ToolCall{
					{
						ID:   "tc_l2",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"` + nodeID + `","command":"systemctl reload nginx","reason":"reload config"}`,
						},
					},
				},
			}, nil
		}
		return &ai.ChatResponse{Content: "All done", FinishReason: "stop"}, nil
	}

	var execMu sync.Mutex
	execCount := 0
	l2TaskReleaseCh := make(chan hub.TaskResult, 1)
	env.dispatcher.onExec = func(ctx context.Context, nID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error) {
		execMu.Lock()
		execCount++
		n := execCount
		execMu.Unlock()

		taskStartedCh <- req.TaskID
		if n == 1 {
			return &fakeDispatchedTask{doneCh: taskDoneCh}, nil
		}
		return &fakeDispatchedTask{doneCh: l2TaskReleaseCh}, nil
	}

	// Trigger turn via POST /api/v1/sessions/{id}/messages.
	postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sessionID+"/messages", token, map[string]any{
		"content": "diagnose disk and reload nginx",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post message failed: %d %s", postResp.StatusCode, postRaw)
	}

	// Wait until LLM is actively thinking (0 executions yet).
	select {
	case <-llmEnteredCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for LLM thinking phase")
	}

	thinkResp, thinkRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
	if thinkResp.StatusCode != http.StatusOK {
		t.Fatalf("get session during LLM think failed: %d %s", thinkResp.StatusCode, thinkRaw)
	}
	var thinkDetail api.SessionDetailResponse
	if err := json.Unmarshal(thinkRaw, &thinkDetail); err != nil {
		t.Fatalf("decode think detail: %v", err)
	}
	if !thinkDetail.IsRunning || !thinkDetail.Session.IsRunning {
		t.Fatalf("expected authoritative is_running=true during LLM thinking with 0 tool cards, got detail=%v session=%v", thinkDetail.IsRunning, thinkDetail.Session.IsRunning)
	}
	if len(thinkDetail.Executions) != 0 {
		t.Fatalf("expected 0 executions during LLM think, got %d", len(thinkDetail.Executions))
	}

	// Release LLM -> dispatches L1 command.
	close(llmReleaseCh)
	var l1TaskID string
	select {
	case l1TaskID = <-taskStartedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for L1 command start")
	}

	// Advance clock by 9.2s while L1 is running.
	env.clock.Advance(9200 * time.Millisecond)

	// Verify GET /api/v1/sessions/{id}, /messages, /audit, and /audit/{id} all report elapsed_ms=9200 & started_at.
	l1Resp, l1Raw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
	if l1Resp.StatusCode != http.StatusOK {
		t.Fatalf("get session during L1 running failed: %d %s", l1Resp.StatusCode, l1Raw)
	}
	var l1Detail api.SessionDetailResponse
	_ = json.Unmarshal(l1Raw, &l1Detail)
	if !l1Detail.IsRunning || l1Detail.ServerTime.IsZero() {
		t.Fatalf("expected is_running=true and non-zero server_time, got %+v", l1Detail)
	}
	if len(l1Detail.Executions) != 1 {
		t.Fatalf("expected 1 L1 execution, got %d", len(l1Detail.Executions))
	}
	l1Exec := l1Detail.Executions[0]
	if l1Exec.ID != l1TaskID || l1Exec.StartedAt == nil || l1Exec.ElapsedMS == nil || *l1Exec.ElapsedMS != 9200 {
		t.Fatalf("unexpected L1 running execution payload: %+v", l1Exec)
	}

	// Check /messages endpoint.
	msgResp, msgRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID+"/messages", token, nil)
	if msgResp.StatusCode != http.StatusOK {
		t.Fatalf("get messages failed: %d %s", msgResp.StatusCode, msgRaw)
	}
	var msgBody struct {
		Executions []api.CommandExecutionResponse `json:"executions"`
		IsRunning  bool                           `json:"is_running"`
		ServerTime time.Time                      `json:"server_time"`
	}
	_ = json.Unmarshal(msgRaw, &msgBody)
	if !msgBody.IsRunning || msgBody.ServerTime.IsZero() || len(msgBody.Executions) != 1 || msgBody.Executions[0].ElapsedMS == nil || *msgBody.Executions[0].ElapsedMS != 9200 {
		t.Fatalf("unexpected /messages running payload: %+v", msgBody)
	}

	// Check /audit and /audit/{id} endpoints.
	auditListResp, auditListRaw := env.doJSON(http.MethodGet, "/api/v1/audit?session_id="+sessionID, token, nil)
	if auditListResp.StatusCode != http.StatusOK {
		t.Fatalf("get audit list failed: %d %s", auditListResp.StatusCode, auditListRaw)
	}
	var auditList api.AuditListResponse
	_ = json.Unmarshal(auditListRaw, &auditList)
	if auditList.ServerTime.IsZero() || len(auditList.Items) != 1 || auditList.Items[0].ElapsedMS == nil || *auditList.Items[0].ElapsedMS != 9200 {
		t.Fatalf("unexpected /audit running payload: %+v", auditList)
	}
	auditOneResp, auditOneRaw := env.doJSON(http.MethodGet, "/api/v1/audit/"+l1TaskID, token, nil)
	if auditOneResp.StatusCode != http.StatusOK {
		t.Fatalf("get audit detail failed: %d %s", auditOneResp.StatusCode, auditOneRaw)
	}
	var auditOne api.CommandExecutionResponse
	_ = json.Unmarshal(auditOneRaw, &auditOne)
	if auditOne.StartedAt == nil || auditOne.ElapsedMS == nil || *auditOne.ElapsedMS != 9200 {
		t.Fatalf("unexpected /audit/{id} running payload: %+v", auditOne)
	}

	// Finish L1 command -> LLM proposes L2 command requiring approval.
	taskDoneCh <- hub.TaskResult{
		TaskID:     l1TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 9200,
	}

	// Poll until L2 pending approval appears.
	var l2TaskID string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, raw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
		if r.StatusCode == http.StatusOK {
			var d api.SessionDetailResponse
			_ = json.Unmarshal(raw, &d)
			if len(d.PendingApprovals) == 1 {
				l2TaskID = d.PendingApprovals[0].TaskID
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if l2TaskID == "" {
		t.Fatalf("timed out waiting for L2 pending approval")
	}

	// 2. Wait 40 seconds before approving L2 -> elapsed_ms must EXCLUDE these 40s!
	env.clock.Advance(40 * time.Second)
	appResp, appRaw := env.doJSON(http.MethodPost, "/api/v1/approvals/"+l2TaskID, token, map[string]any{
		"action": "approve",
	})
	if appResp.StatusCode != http.StatusOK {
		t.Fatalf("approve L2 failed: %d %s", appResp.StatusCode, appRaw)
	}

	select {
	case startedID := <-taskStartedCh:
		if startedID != l2TaskID {
			t.Fatalf("started task %q, want %q", startedID, l2TaskID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for L2 command dispatch")
	}

	// Advance 5.5s of actual L2 running time.
	env.clock.Advance(5500 * time.Millisecond)

	l2Resp, l2Raw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
	if l2Resp.StatusCode != http.StatusOK {
		t.Fatalf("get session during L2 running failed: %d %s", l2Resp.StatusCode, l2Raw)
	}
	var l2Detail api.SessionDetailResponse
	_ = json.Unmarshal(l2Raw, &l2Detail)
	var l2Exec *api.CommandExecutionResponse
	for i := range l2Detail.Executions {
		if l2Detail.Executions[i].ID == l2TaskID {
			l2Exec = &l2Detail.Executions[i]
		}
	}
	if l2Exec == nil || l2Exec.StartedAt == nil || l2Exec.ElapsedMS == nil {
		t.Fatalf("missing L2 running execution fields: %+v", l2Detail.Executions)
	}
	if *l2Exec.ElapsedMS != 5500 {
		t.Fatalf("L2 running elapsed_ms = %d, want 5500 (must exclude 40s approval wait)", *l2Exec.ElapsedMS)
	}
	if l2Exec.StartedAt.Sub(l2Exec.CreatedAt) != 40*time.Second {
		t.Fatalf("L2 started_at - created_at = %v, want 40s", l2Exec.StartedAt.Sub(l2Exec.CreatedAt))
	}

	// 3. Abort session after +2s more (total L2 execution = 7.5s) -> duration_ms=7500, is_running=false.
	env.clock.Advance(2 * time.Second)
	abortResp, abortRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sessionID+"/abort", token, nil)
	if abortResp.StatusCode != http.StatusOK {
		t.Fatalf("abort session failed: %d %s", abortResp.StatusCode, abortRaw)
	}

	// Wait for run cleanup to finish.
	var finalDetail api.SessionDetailResponse
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r, raw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
		if r.StatusCode == http.StatusOK {
			_ = json.Unmarshal(raw, &finalDetail)
			if !finalDetail.IsRunning {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalDetail.IsRunning {
		t.Fatalf("expected is_running=false after abort")
	}
	var abortedL2 *api.CommandExecutionResponse
	for i := range finalDetail.Executions {
		if finalDetail.Executions[i].ID == l2TaskID {
			abortedL2 = &finalDetail.Executions[i]
		}
	}
	if abortedL2 == nil || abortedL2.Status != string(protocol.ExecStatusCanceled) || abortedL2.DurationMS != 7500 || abortedL2.ElapsedMS != nil {
		t.Fatalf("unexpected aborted L2 execution: %+v", abortedL2)
	}

	// 4. Stale DB running row with NO active orchestrator run MUST still report is_running=false.
	staleStart := env.clock.Now().Add(-15 * time.Second)
	if err := env.store.CommandExecutions().Create(context.Background(), &store.CommandExecution{
		ID:              "task_stale_dirty",
		SessionID:       sessionID,
		NodeID:          nodeID,
		OriginalCommand: "sleep 99",
		FinalCommand:    "sleep 99",
		RiskLevel:       store.RiskLevelL1,
		TriggerType:     store.TriggerL1Auto,
		Status:          "running",
		StartedAt:       &staleStart,
		CreatedAt:       staleStart,
	}); err != nil {
		t.Fatalf("seed stale running row: %v", err)
	}
	staleResp, staleRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
	if staleResp.StatusCode != http.StatusOK {
		t.Fatalf("get session with stale row failed: %d %s", staleResp.StatusCode, staleRaw)
	}
	var staleDetail api.SessionDetailResponse
	_ = json.Unmarshal(staleRaw, &staleDetail)
	if staleDetail.IsRunning || staleDetail.Session.IsRunning {
		t.Fatalf("expected authoritative is_running=false despite stale DB running row, got detail=%v session=%v", staleDetail.IsRunning, staleDetail.Session.IsRunning)
	}
}
