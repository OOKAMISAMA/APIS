package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// SEC-08A: Deterministic B2 Pending reconciliation verification:
//   - Emits EventApprovalReviewing for grey-zone pending item
//   - Reconciles grey-zone item via LLM review and persists TriggerAutoModeLLMReview + all 5 review columns
//   - Keeps L3 red-line item pending and pushes refreshed EventApprovalRequired with static_guard metadata
func TestSEC08_PendingReconciliation_AuditProvenanceAndL3Preserved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	spy := &spyCommandAutoReviewer{
		fn: func(_ context.Context, input AutoReviewInput) AutoReviewResult {
			return AutoReviewResult{
				Allowed:      true,
				Decision:     "allow",
				IsReadOnly:   false,
				RiskLevel:    "low",
				Confidence:   0.94,
				Category:     "low_risk_ops",
				Reason:       "清理 /tmp 临时诊断文件，低风险可逆",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "gpt-4o-mini-rev",
				LatencyMS:    37,
				Cacheable:    true,
			}
		},
	}

	var (
		evMu             sync.Mutex
		reviewingEvents  []Event
		resolvedEvents   []Event
		approvalEvents   []Event
	)
	initialPendingCh := make(chan PendingApproval, 4)

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_grey_b2", "node_app", "rm /tmp/diag.log", "clean temp log"),
						toolCallJSON("tc_l3_b2", "node_db", "rm -rf /etc", "bad l3"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "all resolved"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
		EventSink: func(ev Event) {
			evMu.Lock()
			switch ev.Type {
			case EventApprovalReviewing:
				reviewingEvents = append(reviewingEvents, ev)
			case EventApprovalResolved:
				resolvedEvents = append(resolvedEvents, ev)
			case EventApprovalRequired:
				approvalEvents = append(approvalEvents, ev)
				if ev.Approval != nil && !ev.Approval.AutoApproveBlocked {
					select {
					case initialPendingCh <- *ev.Approval:
					default:
					}
				}
			}
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	doneCh := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "清理 /tmp/diag.log", RunOptions{})
		doneCh <- runErr
	}()

	// Wait until BOTH pending approvals (grey-zone + L3) are registered.
	var l3TaskID string
	for i := 0; i < 2; i++ {
		select {
		case p := <-initialPendingCh:
			if p.RiskLevel == guard.RiskLevelL3 {
				l3TaskID = p.TaskID
			}
		case runErr := <-doneCh:
			t.Fatalf("RunTurn ended before both pending approvals arrived: %v", runErr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial pending approvals")
		}
	}
	if l3TaskID == "" {
		t.Fatal("missing L3 pending approval")
	}

	// Enable smart_ops -> triggers B2 Pending reconciliation!
	_, level, reconciledCount, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps)
	if err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}
	if level != store.AutoModeLevelSmartOps || reconciledCount != 1 {
		t.Fatalf("expected level=smart_ops reconciledCount=1, got level=%q reconciled=%d", level, reconciledCount)
	}

	// L3 MUST remain pending with refreshed static_guard block metadata.
	remaining := orch.ListPendingApprovals(sessionID)
	if len(remaining) != 1 || remaining[0].TaskID != l3TaskID || !remaining[0].AutoApproveBlocked ||
		remaining[0].AutoApproveBlockCode != guard.BlockCodeL3HardBlock || remaining[0].ReviewSource != ReviewSourceStaticGuard {
		t.Fatalf("expected L3 to remain pending with L3_HARD_BLOCK metadata, got %+v", remaining)
	}

	// Reject remaining L3 so turn finishes cleanly.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID:       l3TaskID,
		Action:       ApprovalActionReject,
		RejectReason: "L3 denied",
	}); err != nil {
		t.Fatalf("SubmitApproval reject L3: %v", err)
	}

	if err := <-doneCh; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	// Verify EventApprovalReviewing was emitted during B2 reconciliation.
	evMu.Lock()
	if len(reviewingEvents) != 1 || reviewingEvents[0].Command != "rm /tmp/diag.log" || reviewingEvents[0].AutoModeLevel != store.AutoModeLevelSmartOps {
		evMu.Unlock()
		t.Fatalf("expected 1 EventApprovalReviewing for grey-zone pending item, got %+v", reviewingEvents)
	}
	var foundLLMResolved bool
	for _, ev := range resolvedEvents {
		if ev.Trigger == store.TriggerAutoModeLLMReview &&
			ev.ReviewSource == ReviewSourceLLMReviewer &&
			ev.ReviewModel == "gpt-4o-mini-rev" &&
			ev.ReviewLatencyMS == 37 &&
			strings.Contains(ev.ReviewReason, "低风险可逆") {
			foundLLMResolved = true
		}
	}
	evMu.Unlock()
	if !foundLLMResolved {
		t.Fatalf("expected EventApprovalResolved with auto_mode_llm_review provenance, got %+v", resolvedEvents)
	}

	// Verify persisted audit record in SQLite contains TriggerAutoModeLLMReview + all 5 review columns.
	execs, err := st.CommandExecutions().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListBySession executions: %v", err)
	}
	var foundAudit *store.CommandExecution
	for _, ex := range execs {
		if ex.OriginalCommand == "rm /tmp/diag.log" {
			foundAudit = ex
			break
		}
	}
	if foundAudit == nil {
		t.Fatalf("missing audit execution record for rm /tmp/diag.log")
	}
	if foundAudit.TriggerType != store.TriggerAutoModeLLMReview ||
		foundAudit.ReviewSource != ReviewSourceLLMReviewer ||
		foundAudit.ReviewDecision != "allow" ||
		foundAudit.ReviewModel != "gpt-4o-mini-rev" ||
		foundAudit.ReviewReason != "清理 /tmp 临时诊断文件，低风险可逆" ||
		foundAudit.ReviewLatencyMS != 37 {
		t.Fatalf("audit provenance mismatch: %+v", foundAudit)
	}
}

// SEC-08B: Concurrent race stress across EnableAutoModeWithLevel (Pending reconciliation),
// MutateSessionScope(RemoveNode -> ScopeGeneration++), SubmitApproval, and ApprovalWaitTimeout.
// Guarantees under -race:
//   - Zero data races
//   - Zero dispatches to removed node_app after RemoveNode commits (R-09)
//   - Zero L3 auto-approvals
func TestSEC08_ConcurrentPendingReconciliation_R09Barrier_RaceStress(t *testing.T) {
	st := setupTestStore(t)
	now := time.Now().UTC()
	for _, nid := range []string{"node_app", "node_db"} {
		if err := st.Nodes().Create(context.Background(), &store.Node{
			ID:         nid,
			Name:       nid,
			SecretHash: "h-" + nid,
			Status:     store.NodeStatusOnline,
			CreatedAt:  now,
		}); err != nil {
			t.Fatalf("create node %s: %v", nid, err)
		}
	}

	for round := 0; round < 15; round++ {
		round := round
		t.Run(fmt.Sprintf("round_%d", round), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			baseDisp := newMockDispatcher()
			baseDisp.SetNodeOnline("node_app", "")
			baseDisp.SetNodeOnline("node_db", "")

			sessionID := fmt.Sprintf("sess_sec08_race_%d", round)
			if err := st.Sessions().Create(ctx, &store.Session{
				ID:        sessionID,
				Title:     sessionID,
				CreatedAt: now,
				UpdatedAt: now,
			}); err != nil {
				t.Fatalf("create session: %v", err)
			}
			for _, nid := range []string{"node_app", "node_db"} {
				if err := st.Sessions().AddNode(ctx, &store.SessionNode{
					SessionID:  sessionID,
					NodeID:     nid,
					ColorToken: "blue",
					AddedAt:    now,
				}); err != nil {
					t.Fatalf("add node %s: %v", nid, err)
				}
			}

			var (
				removed         atomic.Bool
				dispatchedAfter atomic.Int32
				l3Dispatched    atomic.Int32
			)
			disp := &syncCheckDispatcher{
				inner: baseDisp,
				onDispatch: func(nodeID string) {
					if nodeID == "node_app" && removed.Load() {
						dispatchedAfter.Add(1)
					}
					if nodeID == "node_db" {
						l3Dispatched.Add(1)
					}
				},
			}

			spy := &spyCommandAutoReviewer{
				fn: func(callCtx context.Context, input AutoReviewInput) AutoReviewResult {
					// Slight jitter to maximize overlap with RemoveNode / SubmitApproval / timeout.
					time.Sleep(time.Duration(round%4) * time.Millisecond)
					return AutoReviewResult{
						Allowed:      true,
						Decision:     "allow",
						IsReadOnly:   false,
						RiskLevel:    "low",
						Confidence:   0.95,
						Category:     "low_risk_ops",
						Reason:       "并发压测放行",
						ReviewSource: ReviewSourceLLMReviewer,
						ReviewModel:  "stress-rev",
						LatencyMS:    5,
						Cacheable:    true,
					}
				},
			}

			llm := &mockLLMClient{
				steps: []scriptStepFn{
					func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
						return &ChatResponse{
							ToolCalls: []ToolCall{
								toolCallJSON("tc_race_grey", "node_app", "rm /tmp/race.log", "clean temp"),
								toolCallJSON("tc_race_l1b", "node_app", "systemctl reload nginx", "reload nginx"),
								toolCallJSON("tc_race_l3", "node_db", "rm -rf /etc", "l3 must block"),
							},
						}, nil
					},
					func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
						return &ChatResponse{Content: "done"}, nil
					},
				},
			}

			pendingCh := make(chan PendingApproval, 12)
			orch, err := NewOrchestrator(OrchestratorConfig{
				Store:               st,
				Dispatcher:          disp,
				Guard:               guard.NewDefault(),
				AutoReviewer:        spy,
				LLMClient:           llm,
				ApprovalWaitTimeout: 40 * time.Millisecond, // also exercises concurrent approval timeout!
				EventSink: func(ev Event) {
					if ev.Type == EventApprovalRequired && ev.Approval != nil && !ev.Approval.AutoApproveBlocked {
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
				_, runErr := orch.RunTurn(ctx, sessionID, "清理并重载 nginx", RunOptions{})
				runDone <- runErr
			}()

			// Collect the 3 initial pending approvals.
			var collected []PendingApproval
			for len(collected) < 3 {
				select {
				case p := <-pendingCh:
					collected = append(collected, p)
				case runErr := <-runDone:
					t.Fatalf("round %d RunTurn ended early (%d pending): %v", round, len(collected), runErr)
				case <-ctx.Done():
					t.Fatalf("round %d timed out waiting for 3 pending approvals", round)
				}
			}

			// Race: EnableAutoModeWithLevel (B2 Pending reconciliation) vs
			// MutateSessionScope(RemoveNode node_app) vs manual SubmitApproval!
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				_, _, _, _ = orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps)
			}()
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
				for _, p := range collected {
					if p.RiskLevel == guard.RiskLevelL2 {
						_ = orch.SubmitApproval(ctx, ApprovalDecision{TaskID: p.TaskID, Action: ApprovalActionApprove})
					} else {
						// Attempt L3 approve WITHOUT ConfirmHighRisk -> must always fail.
						_ = orch.SubmitApproval(ctx, ApprovalDecision{TaskID: p.TaskID, Action: ApprovalActionApprove})
					}
				}
			}()
			close(start)
			wg.Wait()

			select {
			case err := <-runDone:
				if err != nil {
					t.Fatalf("round %d RunTurn failed: %v", round, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d RunTurn hung", round)
			}

			if leaked := dispatchedAfter.Load(); leaked != 0 {
				t.Fatalf("SEC-08 R-09 FAILURE round %d: %d command(s) dispatched to node_app after RemoveNode", round, leaked)
			}
			if l3 := l3Dispatched.Load(); l3 != 0 {
				t.Fatalf("SEC-08 L3 FAILURE round %d: %d L3 command(s) dispatched without ConfirmHighRisk", round, l3)
			}
		})
	}
}

// SEC-09: Multiple Layer 2 LLM reviews MUST NOT drift the primary session's
// frozen SystemPromptSnapshot, system/tools wire prefix bytes, or AffinityEpoch,
// while cleanly attributing review tokens to store.UsagePurposeAutoReview.
func TestSEC09_PromptCacheZeroDriftAcrossMultipleLLMReviews(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st := openPrefixTestStore(t)
	sessID, disp := seedPrefixSession(t, st)
	usageSink := &testUsageCaptureSink{}

	var (
		mu          sync.Mutex
		chatBodies  [][]byte
		reviewCount int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var doc struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(raw, &doc)

		w.Header().Set("Content-Type", "text/event-stream")
		// Detect stateless AutoReviewer requests by absence of tools + reviewer system prompt.
		isReviewer := len(doc.Tools) == 0 && len(doc.Messages) > 0 && strings.Contains(doc.Messages[0].Content, "Command Safety Reviewer")
		if isReviewer {
			mu.Lock()
			reviewCount++
			rc := reviewCount
			mu.Unlock()
			payload := fmt.Sprintf(`{\"decision\":\"allow\",\"is_read_only\":true,\"risk_level\":\"none\",\"confidence\":0.96,\"category\":\"health_check\",\"reason\":\"只读健康探测 #%d\"}`, rc)
			fmt.Fprintf(w, "data: {\"id\":\"rev_%d\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":35,\"total_tokens\":155}}\n\n", rc, payload)
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		mu.Lock()
		chatBodies = append(chatBodies, raw)
		step := len(chatBodies)
		mu.Unlock()

		switch step {
		case 1:
			// Grey-zone readonly command #1 -> triggers LLM review #1.
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"execute_command\",\"arguments\":\"{\\\"node_id\\\":\\\"node_web01\\\",\\\"command\\\":\\\"curl -sS -m 5 http://127.0.0.1:8080/health\\\",\\\"reason\\\":\\\"check 8080\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":30,\"total_tokens\":1030}}\n\n")
		case 2:
			// Grey-zone readonly command #2 -> triggers LLM review #2.
			fmt.Fprint(w, "data: {\"id\":\"c2\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"execute_command\",\"arguments\":\"{\\\"node_id\\\":\\\"node_web01\\\",\\\"command\\\":\\\"curl -sS -m 5 http://127.0.0.1:8081/metrics\\\",\\\"reason\\\":\\\"check 8081\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":1150,\"completion_tokens\":30,\"total_tokens\":1180}}\n\n")
		default:
			fmt.Fprint(w, "data: {\"id\":\"c3\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"检查完成，两个健康接口均正常。\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1300,\"completion_tokens\":25,\"total_tokens\":1325}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	boolTrue := true
	baseClient := &stubWireLLMClient{
		driver: wire.NewOpenAIChatDriver(),
		cfg: wire.DriverConfig{
			ProviderType:  store.ProviderTypeOpenAI,
			WireAPI:       store.WireAPIOpenAIChat,
			BaseURL:       srv.URL,
			ModelID:       "gpt-4o",
			PromptCaching: &boolTrue,
			HTTPClient:    srv.Client(),
		},
	}
	recordedClient := usage.NewRecordingClient(baseClient, usage.ProviderMeta{
		ProviderID:     "prov_sec09",
		ProviderName:   "OpenAI SEC09",
		ProviderType:   string(store.ProviderTypeOpenAI),
		WireAPI:        string(store.WireAPIOpenAIChat),
		DefaultModelID: "gpt-4o",
	}, usageSink)

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: recordedClient,
		UsageSink:        usageSink,
		SleepFn:          func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer func() { _ = orch.Close() }()

	if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessID, 15*time.Minute, store.AutoModeLevelSmartReadonly); err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}

	res, err := orch.RunTurn(ctx, sessID, "排查 8080 和 8081 健康状态", RunOptions{
		UnifiedLLMClient: recordedClient,
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.Status != RunStatusCompleted || res.StepsUsed != 2 {
		t.Fatalf("unexpected RunResult: %+v", res)
	}

	mu.Lock()
	gotReviewCount := reviewCount
	gotChatBodies := append([][]byte(nil), chatBodies...)
	mu.Unlock()

	if gotReviewCount != 2 {
		t.Fatalf("expected 2 LLM review calls, got %d", gotReviewCount)
	}
	if len(gotChatBodies) != 3 {
		t.Fatalf("expected 3 main chat wire requests, got %d", len(gotChatBodies))
	}

	extractPrefix := func(raw []byte) (json.RawMessage, json.RawMessage) {
		var doc struct {
			Messages []json.RawMessage `json:"messages"`
			Tools    json.RawMessage   `json:"tools"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal chat body: %v", err)
		}
		return doc.Messages[0], doc.Tools
	}
	sys1, tools1 := extractPrefix(gotChatBodies[0])
	for i := 1; i < len(gotChatBodies); i++ {
		sysN, toolsN := extractPrefix(gotChatBodies[i])
		if !bytes.Equal(sys1, sysN) {
			t.Fatalf("SEC-09 FAILURE: step %d system prompt bytes drifted after LLM review!", i+1)
		}
		if !bytes.Equal(tools1, toolsN) {
			t.Fatalf("SEC-09 FAILURE: step %d tools bytes drifted after LLM review!", i+1)
		}
	}

	sessAfter, err := st.Sessions().GetByID(ctx, sessID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if sessAfter.AffinityEpoch != 0 {
		t.Fatalf("SEC-09 FAILURE: AffinityEpoch bumped to %d after LLM reviews, want 0", sessAfter.AffinityEpoch)
	}
	cacheStats := store.ParseSessionCacheStats(sessAfter.CacheStatsJSON)
	if cacheStats.Requests != 3 {
		t.Fatalf("SEC-09 FAILURE: main session CacheStats.Requests = %d, want 3 (must not include review calls)", cacheStats.Requests)
	}

	// Verify usage attribution cleanly separates chat (3) vs auto_review (2).
	var chatUsageCount, reviewUsageCount int
	for _, ev := range usageSink.snapshot() {
		switch ev.Purpose {
		case store.UsagePurposeChat:
			chatUsageCount++
		case store.UsagePurposeAutoReview:
			reviewUsageCount++
		}
	}
	if chatUsageCount != 3 || reviewUsageCount != 2 {
		t.Fatalf("usage attribution mismatch: chat=%d (want 3), auto_review=%d (want 2)", chatUsageCount, reviewUsageCount)
	}
}
