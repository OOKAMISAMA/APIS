package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func readSSEEventByName(t *testing.T, body *bufio.Scanner, targetEvent string, timeout time.Duration) string {
	t.Helper()
	type result struct {
		data string
		ok   bool
	}
	ch := make(chan result, 1)
	go func() {
		var curEvent string
		for body.Scan() {
			line := body.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			} else if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				if curEvent == targetEvent {
					ch <- result{data: data, ok: true}
					return
				}
			}
		}
		ch <- result{ok: false}
	}()

	select {
	case res := <-ch:
		if !res.ok {
			t.Fatalf("SSE stream ended before event %q arrived", targetEvent)
		}
		return res.data
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE event %q", targetEvent)
		return ""
	}
}

func TestSessionApprovalExpiresAt_SnapshotAndSSEConsistency(t *testing.T) {
	t.Run("default_no_wait_timeout_omits_expires_at_in_snapshot_and_sse", func(t *testing.T) {
		env := newTestEnv(t)
		token, _ := env.setupAndLogin("ExpireTestPass1!")
		sessionID, nodeID := setupTimingTestSession(t, env, token)

		var stepMu sync.Mutex
		step := 0
		env.llm.handler = func(ctx context.Context, req ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error) {
			stepMu.Lock()
			step++
			cur := step
			stepMu.Unlock()
			if cur == 1 {
				return &ai.ChatResponse{
					Content: "reloading nginx",
					ToolCalls: []ai.ToolCall{{
						ID:   "tc_api_no_exp",
						Type: "function",
						Function: ai.FunctionCall{
							Name:      ai.ExecuteCommandToolName,
							Arguments: `{"node_id":"` + nodeID + `","command":"systemctl reload nginx","reason":"reload","timeout_sec":120}`,
						},
					}},
				}, nil
			}
			return &ai.ChatResponse{Content: "done", FinishReason: "stop"}, nil
		}

		sseCtx, sseCancel := context.WithCancel(context.Background())
		defer sseCancel()
		req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, env.ts.URL+"/api/v1/events?session_id="+sessionID, nil)
		if err != nil {
			t.Fatalf("new sse req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		sseResp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("open sse: %v", err)
		}
		defer sseResp.Body.Close()

		scanner := bufio.NewScanner(sseResp.Body)
		// Wait for initial connected event before triggering turn.
		_ = readSSEEventByName(t, scanner, "connected", 3*time.Second)

		postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sessionID+"/messages", token, map[string]any{
			"content": "reload nginx",
		})
		if postResp.StatusCode != http.StatusAccepted {
			t.Fatalf("post message failed: %d %s", postResp.StatusCode, postRaw)
		}

		rawSSEData := readSSEEventByName(t, scanner, "approval_required", 3*time.Second)
		if strings.Contains(rawSSEData, `"expires_at"`) {
			t.Fatalf("default approval_required SSE payload must omit expires_at: %s", rawSSEData)
		}
		var sseEvent ai.Event
		if err := json.Unmarshal([]byte(rawSSEData), &sseEvent); err != nil {
			t.Fatalf("decode sse event: %v", err)
		}
		if sseEvent.Approval == nil || sseEvent.Approval.TimeoutSec != 120 || sseEvent.Approval.ExpiresAt != "" {
			t.Fatalf("unexpected SSE approval payload: %+v", sseEvent.Approval)
		}

		// Snapshot via GET /api/v1/sessions/{id}
		snapResp, snapRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
		if snapResp.StatusCode != http.StatusOK {
			t.Fatalf("get session failed: %d %s", snapResp.StatusCode, snapRaw)
		}
		if strings.Contains(string(snapRaw), `"expires_at"`) {
			t.Fatalf("session snapshot must omit expires_at when no approval wait timeout is configured: %s", string(snapRaw))
		}
		var detail api.SessionDetailResponse
		if err := json.Unmarshal(snapRaw, &detail); err != nil {
			t.Fatalf("decode session detail: %v", err)
		}
		if detail.ServerTime.IsZero() {
			t.Fatalf("session detail missing server_time")
		}
		if len(detail.PendingApprovals) != 1 || detail.PendingApprovals[0].TaskID != sseEvent.Approval.TaskID {
			t.Fatalf("unexpected snapshot pending_approvals: %+v", detail.PendingApprovals)
		}

		// Reject to cleanly terminate background turn.
		rejResp, rejRaw := env.doJSON(http.MethodPost, "/api/v1/approvals/"+sseEvent.Approval.TaskID, token, map[string]any{
			"action": "reject",
		})
		if rejResp.StatusCode != http.StatusOK {
			t.Fatalf("reject failed: %d %s", rejResp.StatusCode, rejRaw)
		}
	})
}

func TestSessionApprovalExpiresAt_WithConfiguredWaitTimeout_SnapshotAndSSEMatch(t *testing.T) {
	waitTimeout := 5 * time.Minute
	disp := newFakeDispatcher()
	llm := &scriptedLLMClient{}

	var customOrch *ai.Orchestrator
	env := newTestEnv(t, func(cfg *api.ServerConfig) {
		var err error
		customOrch, err = ai.NewOrchestrator(ai.OrchestratorConfig{
			Store:               cfg.Store,
			Dispatcher:          disp,
			Guard:               cfg.Guard,
			LLMClient:           llm,
			MasterKey:           cfg.MasterKey,
			Now:                 cfg.Now,
			ApprovalWaitTimeout: waitTimeout,
			EventSink:           cfg.SSEBroker.PublishAIEvent,
		})
		if err != nil {
			t.Fatalf("new custom orchestrator: %v", err)
		}
		cfg.Orchestrator = customOrch
	})
	t.Cleanup(func() {
		if customOrch != nil {
			_ = customOrch.Close()
		}
	})

	token, _ := env.setupAndLogin("ExpireTestPass2!")
	ctx := context.Background()
	nodeID := "node_exp_01"
	if err := env.store.Nodes().Create(ctx, &store.Node{
		ID:          nodeID,
		Name:        "web-exp-01",
		SecretHash:  "hash",
		Status:      store.NodeStatusOnline,
		ConnectMode: protocol.ConnectModeDirect,
		CreatedAt:   env.clock.Now(),
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	disp.SetOnline(nodeID)

	sessResp, sessRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":    "Approval Expiry Consistency",
		"node_ids": []string{nodeID},
	})
	if sessResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session failed: %d %s", sessResp.StatusCode, sessRaw)
	}
	var sess api.SessionResponse
	if err := json.Unmarshal(sessRaw, &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	sessionID := sess.ID

	var stepMu sync.Mutex
	step := 0
	llm.handler = func(ctx context.Context, req ai.ChatRequest, onDelta func(ai.StreamDelta)) (*ai.ChatResponse, error) {
		stepMu.Lock()
		step++
		cur := step
		stepMu.Unlock()
		if cur == 1 {
			return &ai.ChatResponse{
				Content: "restarting nginx",
				ToolCalls: []ai.ToolCall{{
					ID:   "tc_api_exp",
					Type: "function",
					Function: ai.FunctionCall{
						Name:      ai.ExecuteCommandToolName,
						Arguments: `{"node_id":"` + nodeID + `","command":"systemctl restart nginx","reason":"restart","timeout_sec":30}`,
					},
				}},
			}, nil
		}
		return &ai.ChatResponse{Content: "done", FinishReason: "stop"}, nil
	}

	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, env.ts.URL+"/api/v1/events?session_id="+sessionID, nil)
	if err != nil {
		t.Fatalf("new sse req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("open sse: %v", err)
	}
	defer sseResp.Body.Close()

	scanner := bufio.NewScanner(sseResp.Body)
	_ = readSSEEventByName(t, scanner, "connected", 3*time.Second)

	postResp, postRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sessionID+"/messages", token, map[string]any{
		"content": "restart nginx",
	})
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("post message failed: %d %s", postResp.StatusCode, postRaw)
	}

	rawSSEData := readSSEEventByName(t, scanner, "approval_required", 3*time.Second)
	var sseEvent ai.Event
	if err := json.Unmarshal([]byte(rawSSEData), &sseEvent); err != nil {
		t.Fatalf("decode sse event: %v", err)
	}
	if sseEvent.Approval == nil {
		t.Fatalf("approval_required missing approval: %s", rawSSEData)
	}

	wantExpiresAt := env.clock.Now().Add(waitTimeout).UTC().Format(time.RFC3339)
	if sseEvent.Approval.ExpiresAt != wantExpiresAt {
		t.Fatalf("SSE approval.expires_at = %q, want %q (timeout_sec=%d)", sseEvent.Approval.ExpiresAt, wantExpiresAt, sseEvent.Approval.TimeoutSec)
	}
	if _, err := time.Parse(time.RFC3339, sseEvent.Approval.ExpiresAt); err != nil {
		t.Fatalf("SSE expires_at is not valid RFC3339: %v", err)
	}

	// Verify GET /api/v1/sessions/{id} snapshot returns identical expires_at and valid RFC3339 server_time.
	snapResp, snapRaw := env.doJSON(http.MethodGet, "/api/v1/sessions/"+sessionID, token, nil)
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("get session failed: %d %s", snapResp.StatusCode, snapRaw)
	}
	var detail api.SessionDetailResponse
	if err := json.Unmarshal(snapRaw, &detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	if len(detail.PendingApprovals) != 1 {
		t.Fatalf("snapshot pending_approvals len = %d, want 1", len(detail.PendingApprovals))
	}
	if detail.PendingApprovals[0].ExpiresAt != sseEvent.Approval.ExpiresAt {
		t.Fatalf("snapshot expires_at %q != SSE expires_at %q", detail.PendingApprovals[0].ExpiresAt, sseEvent.Approval.ExpiresAt)
	}

	// Verify GET /api/v1/approvals also returns identical expires_at.
	listResp, listRaw := env.doJSON(http.MethodGet, "/api/v1/approvals?session_id="+sessionID, token, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list approvals failed: %d %s", listResp.StatusCode, listRaw)
	}
	var listBody struct {
		Approvals []ai.PendingApproval `json:"approvals"`
	}
	if err := json.Unmarshal(listRaw, &listBody); err != nil {
		t.Fatalf("decode list approvals: %v", err)
	}
	if len(listBody.Approvals) != 1 || listBody.Approvals[0].ExpiresAt != wantExpiresAt {
		t.Fatalf("GET /api/v1/approvals expires_at mismatch: %+v, want %q", listBody.Approvals, wantExpiresAt)
	}

	// Cleanly reject to finish background turn.
	rejResp, rejRaw := env.doJSON(http.MethodPost, "/api/v1/approvals/"+sseEvent.Approval.TaskID, token, map[string]any{
		"action": "reject",
	})
	if rejResp.StatusCode != http.StatusOK {
		t.Fatalf("reject failed: %d %s", rejResp.StatusCode, rejRaw)
	}
}
