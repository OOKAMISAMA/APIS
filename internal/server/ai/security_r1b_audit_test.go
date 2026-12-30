package ai

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TestR1B_H05_AutoLLMAllowBlockedAfterScopeRemoveAndReAdd verifies H-05:
// When a node is removed and re-added to a session during an in-flight Layer 2
// LLM review (incrementing ScopeGeneration), the unconditional R-09 generation
// barrier MUST reject dispatching the stale allow decision (`dispatch == 0`).
func TestR1B_H05_AutoLLMAllowBlockedAfterScopeRemoveAndReAdd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	reviewStarted := make(chan struct{}, 1)
	releaseReview := make(chan struct{})
	spy := &spyCommandAutoReviewer{
		fn: func(_ context.Context, _ AutoReviewInput) AutoReviewResult {
			select {
			case reviewStarted <- struct{}{}:
			default:
			}
			<-releaseReview
			return AutoReviewResult{
				Allowed:      true,
				Decision:     "allow",
				IsReadOnly:   false,
				RiskLevel:    "low",
				Confidence:   0.96,
				Category:     "low_risk_ops",
				Reason:       "清理临时诊断文件",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    true,
			}
		},
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_h05", "node_app", "rm /tmp/h05_diag.log", "clean temp"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "清理 /tmp/h05_diag.log", RunOptions{})
		doneCh <- runErr
	}()

	select {
	case <-reviewStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for reviewer to start")
	}

	// Remove then re-add node_app while LLM review is in flight -> ScopeGeneration increments.
	if err := orch.MutateSessionScope(ctx, sessionID, []string{"node_app"}, func(ctx context.Context) error {
		return st.Sessions().RemoveNode(ctx, sessionID, "node_app")
	}); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if err := orch.MutateSessionScope(ctx, sessionID, nil, func(ctx context.Context) error {
		return st.Sessions().AddNode(ctx, &store.SessionNode{
			SessionID: sessionID,
			NodeID:    "node_app",
			AddedAt:   time.Now().UTC(),
		})
	}); err != nil {
		t.Fatalf("AddNode: %v", err)
	}

	close(releaseReview)

	select {
	case runErr := <-doneCh:
		if runErr != nil {
			t.Fatalf("RunTurn returned unexpected error: %v", runErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for RunTurn")
	}

	if got := len(disp.Dispatched()); got != 0 {
		t.Fatalf("H-05 FAILURE: expected dispatch=0 after remove->re-add during LLM review, got %d", got)
	}
}

// TestR1B_H06_DisableAutoModeOnApprovalResolvedBlocksDirectLLMDispatch verifies H-06:
// Synchronously invoking DisableAutoMode inside the EventApprovalResolved callback
// MUST be caught by the atomic scopeLocks -> o.mu autoModeEpoch barrier (`dispatch == 0`).
func TestR1B_H06_DisableAutoModeOnApprovalResolvedBlocksDirectLLMDispatch(t *testing.T) {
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
				Reason:       "低风险清理",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    true,
			}
		},
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_h06_direct", "node_app", "rm /tmp/h06_direct.log", "clean"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}

	var orch *Orchestrator
	var disableCalled atomic.Bool
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
		EventSink: func(ev Event) {
			if ev.Type == EventApprovalResolved && ev.Trigger == store.TriggerAutoModeLLMReview {
				if disableCalled.CompareAndSwap(false, true) {
					_ = orch.DisableAutoMode(context.Background(), sessionID)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}

	if _, err := orch.RunTurn(ctx, sessionID, "清理 /tmp/h06_direct.log", RunOptions{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if !disableCalled.Load() {
		t.Fatal("expected DisableAutoMode callback on EventApprovalResolved to fire")
	}
	if got := len(disp.Dispatched()); got != 0 {
		t.Fatalf("H-06 FAILURE: expected dispatch=0 when DisableAutoMode called on EventApprovalResolved, got %d", got)
	}
}

// TestR1B_H06_DisableAutoModeOnB2ResolvedBlocksPendingDispatch verifies H-06 on
// the B2 pending reconciliation path: calling DisableAutoMode inside the B2
// EventApprovalResolved callback MUST prevent DispatchCommand (`dispatch == 0`).
func TestR1B_H06_DisableAutoModeOnB2ResolvedBlocksPendingDispatch(t *testing.T) {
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
				Reason:       "低风险清理",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    true,
			}
		},
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_h06_b2", "node_app", "rm /tmp/h06_b2.log", "clean"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}

	pendingReady := make(chan struct{}, 1)
	var orch *Orchestrator
	var disableCalled atomic.Bool

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
		EventSink: func(ev Event) {
			switch ev.Type {
			case EventApprovalRequired:
				select {
				case pendingReady <- struct{}{}:
				default:
				}
			case EventApprovalResolved:
				if ev.Trigger == store.TriggerAutoModeLLMReview && disableCalled.CompareAndSwap(false, true) {
					_ = orch.DisableAutoMode(context.Background(), sessionID)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	doneCh := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "清理 /tmp/h06_b2.log", RunOptions{})
		doneCh <- runErr
	}()

	select {
	case <-pendingReady:
	case <-ctx.Done():
		t.Fatal("timed out waiting for pending approval")
	}

	if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
		t.Fatalf("EnableAutoModeWithLevel: %v", err)
	}

	select {
	case runErr := <-doneCh:
		if runErr != nil {
			t.Fatalf("RunTurn: %v", runErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for RunTurn")
	}

	if !disableCalled.Load() {
		t.Fatal("expected DisableAutoMode callback on B2 EventApprovalResolved to fire")
	}
	if got := len(disp.Dispatched()); got != 0 {
		t.Fatalf("H-06 B2 FAILURE: expected dispatch=0 when DisableAutoMode called on B2 EventApprovalResolved, got %d", got)
	}
}

// TestR1B_H06_L1BAndConfigTighteningAtomicDispatchGate verifies H-06 on Layer 1B
// (in-flight disable during evaluation) and Detail #5 (auto_review MinConfidence
// tightening before dispatch).
func TestR1B_H06_L1BAndConfigTighteningAtomicDispatchGate(t *testing.T) {
	t.Run("L1B_disabled_after_eval_blocks_dispatch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		st := setupTestStore(t)
		disp := newMockDispatcher()
		sessionID := seedBasicTopology(t, st, disp)

		var orch *Orchestrator
		baseGuard := guard.NewDefault()
		hookGuard := &evalHookGuard{
			inner: baseGuard,
			onEval: func(cmd, level string) {
				if strings.Contains(cmd, "systemctl restart nginx") && orch != nil {
					_ = orch.DisableAutoMode(context.Background(), sessionID)
				}
			},
		}

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						ToolCalls: []ToolCall{
							toolCallJSON("tc_l1b_h06", "node_app", "systemctl restart nginx", "restart"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "done"}, nil
				},
			},
		}

		var err error
		orch, err = NewOrchestrator(OrchestratorConfig{
			Store:      st,
			Dispatcher: disp,
			Guard:      hookGuard,
			LLMClient:  llm,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
			t.Fatalf("EnableAutoModeWithLevel: %v", err)
		}

		if _, err := orch.RunTurn(ctx, sessionID, "重启 nginx", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if got := len(disp.Dispatched()); got != 0 {
			t.Fatalf("H-06 L1B FAILURE: expected dispatch=0 when DisableAutoMode fired after L1B eval, got %d", got)
		}
	})

	t.Run("Detail5_config_min_confidence_tightened_on_resolved_blocks_dispatch", func(t *testing.T) {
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
					Confidence:   0.88,
					Category:     "low_risk_ops",
					Reason:       "低风险清理",
					ReviewSource: ReviewSourceLLMReviewer,
					ReviewModel:  "spy-rev",
					Cacheable:    true,
				}
			},
		}

		llm := &mockLLMClient{
			steps: []scriptStepFn{
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{
						ToolCalls: []ToolCall{
							toolCallJSON("tc_cfg_tighten", "node_app", "rm /tmp/cfg_tighten.log", "clean"),
						},
					}, nil
				},
				func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
					return &ChatResponse{Content: "done"}, nil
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
				if ev.Type == EventApprovalResolved && ev.Trigger == store.TriggerAutoModeLLMReview {
					// Tighten min_confidence from 0.85 -> 0.99 right before dispatch!
					_ = st.Settings().Set(context.Background(), &store.Setting{
						Key:       store.SettingKeyAutoReview,
						ValueJSON: `{"enabled":true,"min_confidence":0.99}`,
						UpdatedAt: time.Now().UTC(),
					})
				}
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		if _, _, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil {
			t.Fatalf("EnableAutoModeWithLevel: %v", err)
		}
		if _, err := orch.RunTurn(ctx, sessionID, "清理 /tmp/cfg_tighten.log", RunOptions{}); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if got := len(disp.Dispatched()); got != 0 {
			t.Fatalf("Detail #5 FAILURE: expected dispatch=0 after MinConfidence raised to 0.99 before dispatch, got %d", got)
		}
	})
}

// TestR1B_L03_B2AbortedReconcileRefreshesPendingAndClearsReviewing verifies L-03:
// When DisableAutoMode occurs while B2 review is in flight, tryReconcileApprovePending
// returns false AND emits a refreshed EventApprovalRequired so frontend clears reviewing.
func TestR1B_L03_B2AbortedReconcileRefreshesPendingAndClearsReviewing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	reviewStarted := make(chan struct{}, 1)
	releaseReview := make(chan struct{})
	spy := &spyCommandAutoReviewer{
		fn: func(_ context.Context, _ AutoReviewInput) AutoReviewResult {
			select {
			case reviewStarted <- struct{}{}:
			default:
			}
			<-releaseReview
			return AutoReviewResult{
				Allowed:      true,
				Decision:     "allow",
				IsReadOnly:   false,
				RiskLevel:    "low",
				Confidence:   0.95,
				Category:     "low_risk_ops",
				Reason:       "低风险清理",
				ReviewSource: ReviewSourceLLMReviewer,
				ReviewModel:  "spy-rev",
				Cacheable:    true,
			}
		},
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("tc_l03", "node_app", "rm /tmp/l03.log", "clean"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "done"}, nil
			},
		},
	}

	var approvalReqCount atomic.Int32
	pendingCh := make(chan PendingApproval, 4)

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        guard.NewDefault(),
		AutoReviewer: spy,
		LLMClient:    llm,
		EventSink: func(ev Event) {
			if ev.Type == EventApprovalRequired && ev.Approval != nil {
				approvalReqCount.Add(1)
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

	doneCh := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "清理 /tmp/l03.log", RunOptions{})
		doneCh <- runErr
	}()

	var firstPending PendingApproval
	select {
	case firstPending = <-pendingCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial pending approval")
	}

	enableDone := make(chan int, 1)
	go func() {
		_, _, rec, _ := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps)
		enableDone <- rec
	}()

	select {
	case <-reviewStarted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for B2 review to start")
	}

	// Disable auto-mode while B2 review is in flight.
	if err := orch.DisableAutoMode(ctx, sessionID); err != nil {
		t.Fatalf("DisableAutoMode: %v", err)
	}
	close(releaseReview)

	if rec := <-enableDone; rec != 0 {
		t.Fatalf("L-03 expected reconciled=0 after DisableAutoMode, got %d", rec)
	}
	if approvalReqCount.Load() < 2 {
		t.Fatalf("L-03 expected refreshed EventApprovalRequired emitted after aborted B2 reconcile (got %d events)", approvalReqCount.Load())
	}

	// Reject remaining pending approval to cleanly end RunTurn.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{TaskID: firstPending.TaskID, Action: ApprovalActionReject}); err != nil {
		t.Fatalf("SubmitApproval reject: %v", err)
	}
	<-doneCh

	if got := len(disp.Dispatched()); got != 0 {
		t.Fatalf("L-03 expected dispatch=0, got %d", got)
	}
}

// TestR1B_M01_StrictCategoryWhitelistGates verifies M-01:
// smart_readonly ONLY accepts readonly_inspect / health_check;
// smart_ops ONLY accepts readonly_inspect / health_check / low_risk_ops / config_change.
func TestR1B_M01_StrictCategoryWhitelistGates(t *testing.T) {
	t.Parallel()

	readonlyCases := []struct {
		category string
		want     bool
	}{
		{"readonly_inspect", true},
		{"health_check", true},
		{"state_mutation", false},
		{"config_change", false},
		{"low_risk_ops", false},
		{"high_risk", false},
		{"injection_suspected", false},
		{"uncertain", false},
	}
	for _, tc := range readonlyCases {
		t.Run("smart_readonly_"+tc.category, func(t *testing.T) {
			res := evaluateAutoReviewGates(parsedAutoReviewResponse{
				Decision:   "allow",
				IsReadOnly: true,
				RiskLevel:  "none",
				Confidence: 0.99,
				Category:   tc.category,
				Reason:     "test",
			}, store.AutoModeLevelSmartReadonly, 0.85, "m", 10)
			if res.Allowed != tc.want {
				t.Fatalf("M-01 smart_readonly category=%q Allowed=%v, want %v (code=%s)", tc.category, res.Allowed, tc.want, res.BlockCode)
			}
		})
	}

	opsCases := []struct {
		category string
		want     bool
	}{
		{"readonly_inspect", true},
		{"health_check", true},
		{"low_risk_ops", true},
		{"config_change", true},
		{"state_mutation", false},
		{"high_risk", false},
		{"injection_suspected", false},
		{"uncertain", false},
	}
	for _, tc := range opsCases {
		t.Run("smart_ops_"+tc.category, func(t *testing.T) {
			res := evaluateAutoReviewGates(parsedAutoReviewResponse{
				Decision:   "allow",
				IsReadOnly: false,
				RiskLevel:  "low",
				Confidence: 0.99,
				Category:   tc.category,
				Reason:     "test",
			}, store.AutoModeLevelSmartOps, 0.85, "m", 10)
			if res.Allowed != tc.want {
				t.Fatalf("M-01 smart_ops category=%q Allowed=%v, want %v (code=%s)", tc.category, res.Allowed, tc.want, res.BlockCode)
			}
		})
	}
}

// TestR1B_M03_CacheFingerprintTTLAndConcurrentClearGeneration verifies M-03:
//  1. Config changes (min_confidence, model_id), UserIntent changes, and NodeMeta
//     changes all produce distinct cache keys.
//  2. Cache entries expire after 15m TTL.
//  3. Concurrent ClearSessionCache / ClearAllCaches during an in-flight StreamChat
//     prevents stale write-back via cacheGen.
func TestR1B_M03_CacheFingerprintTTLAndConcurrentClearGeneration(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)

	var fakeNowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		fakeNowMu.Lock()
		defer fakeNowMu.Unlock()
		return fakeNow
	}
	advanceClock := func(d time.Duration) {
		fakeNowMu.Lock()
		fakeNow = fakeNow.Add(d)
		fakeNowMu.Unlock()
	}

	var calls atomic.Int32
	client := &funcWireLLMClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			calls.Add(1)
			return &wire.ChatResponse{
				Model: req.Model,
				Blocks: []wire.ContentBlock{{
					Type: wire.BlockTypeText,
					Text: `{"decision":"allow","is_read_only":false,"risk_level":"low","confidence":0.82,"category":"low_risk_ops","reason":"安全操作"}`,
				}},
			}, nil
		},
	}

	// Set min_confidence=0.70 initially.
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAutoReview,
		ValueJSON: `{"enabled":true,"min_confidence":0.70}`,
		UpdatedAt: nowFn(),
	}); err != nil {
		t.Fatalf("set auto_review 0.70: %v", err)
	}

	reviewer := NewAutoReviewer(AutoReviewerConfig{
		Store: st,
		Now:   nowFn,
	})

	baseInput := AutoReviewInput{
		SessionID:     "sess_m03",
		NodeID:        "node_1",
		AutoModeLevel: store.AutoModeLevelSmartOps,
		UserIntent:    "清理 /tmp/a.log",
		NodeMeta:      AutoReviewNodeMeta{NodeID: "node_1", Hostname: "app-01", OS: "linux", Arch: "amd64"},
		CommandRaw:    "rm /tmp/a.log",
		PrimaryLLM:    resolvedLLM{client: client, modelID: "gpt-4o-mini"},
	}

	// 1. First call populates cache (confidence 0.82 >= 0.70 -> Allowed=true).
	r1 := reviewer.Review(ctx, baseInput)
	if !r1.Allowed || r1.FromCache || calls.Load() != 1 {
		t.Fatalf("call 1: allowed=%v fromCache=%v calls=%d", r1.Allowed, r1.FromCache, calls.Load())
	}

	// 2. Identical call hits cache.
	r2 := reviewer.Review(ctx, baseInput)
	if !r2.Allowed || !r2.FromCache || calls.Load() != 1 {
		t.Fatalf("call 2 expected cache hit: allowed=%v fromCache=%v calls=%d", r2.Allowed, r2.FromCache, calls.Load())
	}

	// 3. Raising min_confidence to 0.99 MUST miss cache and reject with LOW_CONFIDENCE.
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAutoReview,
		ValueJSON: `{"enabled":true,"min_confidence":0.99}`,
		UpdatedAt: nowFn(),
	}); err != nil {
		t.Fatalf("set auto_review 0.99: %v", err)
	}
	r3 := reviewer.Review(ctx, baseInput)
	if r3.Allowed || r3.FromCache || r3.BlockCode != BlockCodeLLMReviewLowConfidence || calls.Load() != 2 {
		t.Fatalf("M-03 FAILURE on min_confidence change: allowed=%v fromCache=%v code=%s calls=%d", r3.Allowed, r3.FromCache, r3.BlockCode, calls.Load())
	}

	// Restore 0.70, test intent change & node meta change & model change miss cache.
	_ = st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAutoReview,
		ValueJSON: `{"enabled":true,"min_confidence":0.70}`,
		UpdatedAt: nowFn(),
	})

	diffIntent := baseInput
	diffIntent.UserIntent = "排查数据库慢查询"
	r4 := reviewer.Review(ctx, diffIntent)
	if r4.FromCache || calls.Load() != 3 {
		t.Fatalf("M-03 FAILURE on intent change: fromCache=%v calls=%d", r4.FromCache, calls.Load())
	}

	diffMeta := baseInput
	diffMeta.NodeMeta = AutoReviewNodeMeta{NodeID: "node_1", Hostname: "prod-db-01", OS: "linux", Arch: "amd64"}
	r5 := reviewer.Review(ctx, diffMeta)
	if r5.FromCache || calls.Load() != 4 {
		t.Fatalf("M-03 FAILURE on nodeMeta change: fromCache=%v calls=%d", r5.FromCache, calls.Load())
	}

	diffModel := baseInput
	diffModel.PrimaryLLM = resolvedLLM{client: client, modelID: "gpt-4.1"}
	r6 := reviewer.Review(ctx, diffModel)
	if r6.FromCache || calls.Load() != 5 {
		t.Fatalf("M-03 FAILURE on model change: fromCache=%v calls=%d", r6.FromCache, calls.Load())
	}

	// 4. Advance clock past 15m TTL -> MUST miss cache!
	advanceClock(16 * time.Minute)
	r7 := reviewer.Review(ctx, baseInput)
	if r7.FromCache || calls.Load() != 6 {
		t.Fatalf("M-03 FAILURE on 15m TTL expiry: fromCache=%v calls=%d", r7.FromCache, calls.Load())
	}

	// 5. Concurrent ClearSessionCache during in-flight StreamChat MUST block stale write-back.
	inFlightStarted := make(chan struct{}, 1)
	releaseInFlight := make(chan struct{})
	var genCalls atomic.Int32
	blockingClient := &funcWireLLMClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			n := genCalls.Add(1)
			if n == 1 {
				select {
				case inFlightStarted <- struct{}{}:
				default:
				}
				<-releaseInFlight
			}
			return &wire.ChatResponse{
				Model: req.Model,
				Blocks: []wire.ContentBlock{{
					Type: wire.BlockTypeText,
					Text: `{"decision":"allow","is_read_only":false,"risk_level":"low","confidence":0.95,"category":"low_risk_ops","reason":"ok"}`,
				}},
			}, nil
		},
	}

	genInput := baseInput
	genInput.SessionID = "sess_m03_gen"
	genInput.PrimaryLLM = resolvedLLM{client: blockingClient, modelID: "gpt-4o-mini"}

	firstDone := make(chan AutoReviewResult, 1)
	go func() {
		firstDone <- reviewer.Review(ctx, genInput)
	}()

	<-inFlightStarted
	reviewer.ClearSessionCache(genInput.SessionID)
	close(releaseInFlight)
	<-firstDone

	// Second call MUST miss cache and invoke upstream a 2nd time!
	rAfterClear := reviewer.Review(ctx, genInput)
	if rAfterClear.FromCache || genCalls.Load() != 2 {
		t.Fatalf("M-03 cacheGen FAILURE: stale in-flight review polluted cache (fromCache=%v calls=%d)", rAfterClear.FromCache, genCalls.Load())
	}
}

// TestR1B_M04_PayloadSizeLimitSecretFailClosedAndNodeMetaSanitization verifies M-04:
//  1. CommandRaw > 4096 bytes -> Fail-Closed LLM_REVIEW_COMMAND_TOO_LONG (0 LLM calls).
//  2. CommandRaw containing secrets -> Fail-Closed LLM_REVIEW_SECRET_DETECTED (0 LLM calls).
//  3. NodeMeta strips ANSI, redacts secrets, caps field length <= 64 runes and tags <= 8.
//  4. System Prompt explicitly declares ALL payload fields untrusted.
func TestR1B_M04_PayloadSizeLimitSecretFailClosedAndNodeMetaSanitization(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)

	var (
		mu             sync.Mutex
		capturedSys    string
		capturedUser   string
		upstreamCalls  atomic.Int32
	)
	client := &funcWireLLMClient{
		fn: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			upstreamCalls.Add(1)
			mu.Lock()
			capturedSys = req.SystemPrompt
			if len(req.Messages) > 0 && len(req.Messages[0].Blocks) > 0 {
				capturedUser = req.Messages[0].Blocks[0].Text
			}
			mu.Unlock()
			return &wire.ChatResponse{
				Model: "gpt-4o-mini",
				Blocks: []wire.ContentBlock{{
					Type: wire.BlockTypeText,
					Text: `{"decision":"allow","is_read_only":true,"risk_level":"none","confidence":0.95,"category":"health_check","reason":"ok"}`,
				}},
			}, nil
		},
	}

	reviewer := NewAutoReviewer(AutoReviewerConfig{Store: st})
	primary := resolvedLLM{client: client, modelID: "gpt-4o-mini"}

	// 1. Oversized command (> 4096 bytes) fails closed with 0 upstream calls.
	tooLong := reviewer.Review(ctx, AutoReviewInput{
		SessionID:     "sess_m04",
		NodeID:        "node_1",
		AutoModeLevel: store.AutoModeLevelSmartOps,
		CommandRaw:    "echo " + strings.Repeat("A", 5000),
		PrimaryLLM:    primary,
	})
	if tooLong.Allowed || tooLong.BlockCode != BlockCodeLLMReviewCommandTooLong || upstreamCalls.Load() != 0 {
		t.Fatalf("M-04 too-long FAILURE: allowed=%v code=%s calls=%d", tooLong.Allowed, tooLong.BlockCode, upstreamCalls.Load())
	}

	// 2. Command containing secret token fails closed with 0 upstream calls.
	secretCmd := reviewer.Review(ctx, AutoReviewInput{
		SessionID:     "sess_m04",
		NodeID:        "node_1",
		AutoModeLevel: store.AutoModeLevelSmartOps,
		CommandRaw:    `curl -H "Authorization: Bearer sk-live-secret1234567890abcdef" http://127.0.0.1:8080/health`,
		PrimaryLLM:    primary,
	})
	if secretCmd.Allowed || secretCmd.BlockCode != BlockCodeLLMReviewSecretDetected || upstreamCalls.Load() != 0 {
		t.Fatalf("M-04 secret-detected FAILURE: allowed=%v code=%s calls=%d", secretCmd.Allowed, secretCmd.BlockCode, upstreamCalls.Load())
	}

	// 3. NodeMeta sanitization & System Prompt untrusted declaration.
	dirtyTags := []string{
		"\x1b[31mtag01\x1b[0m",
		"token=sk-proj-secret1234567890abcdef",
		"tag03", "tag04", "tag05", "tag06", "tag07", "tag08", "tag09", "tag10",
	}
	okRes := reviewer.Review(ctx, AutoReviewInput{
		SessionID:     "sess_m04",
		NodeID:        "node_1",
		AutoModeLevel: store.AutoModeLevelSmartReadonly,
		UserIntent:    "检查健康状态",
		NodeMeta: AutoReviewNodeMeta{
			NodeID:   "node_1",
			Hostname: "\x1b[32m" + strings.Repeat("host", 30) + "\x1b[0m",
			OS:       "Ubuntu password=SuperSecretPass123",
			Arch:     "amd64",
			Tags:     dirtyTags,
		},
		CommandRaw: "curl -s http://127.0.0.1:8080/health",
		PrimaryLLM: primary,
	})
	if !okRes.Allowed || upstreamCalls.Load() != 1 {
		t.Fatalf("expected clean command to succeed: %+v calls=%d", okRes, upstreamCalls.Load())
	}

	mu.Lock()
	sysPrompt := capturedSys
	userJSON := capturedUser
	mu.Unlock()

	if strings.Contains(userJSON, "\x1b[") || strings.Contains(userJSON, "sk-proj-secret1234567890abcdef") || strings.Contains(userJSON, "SuperSecretPass123") {
		t.Fatalf("M-04 NodeMeta sanitization leaked ANSI or secret into payload: %s", userJSON)
	}
	var payload struct {
		NodeMeta AutoReviewNodeMeta `json:"node_meta"`
	}
	if err := json.Unmarshal([]byte(userJSON), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if len([]rune(payload.NodeMeta.Hostname)) > AutoReviewMaxNodeMetaFieldRunes {
		t.Fatalf("M-04 hostname rune length=%d > %d", len([]rune(payload.NodeMeta.Hostname)), AutoReviewMaxNodeMetaFieldRunes)
	}
	if len(payload.NodeMeta.Tags) > AutoReviewMaxNodeMetaTags {
		t.Fatalf("M-04 tags count=%d > %d", len(payload.NodeMeta.Tags), AutoReviewMaxNodeMetaTags)
	}
	for _, requiredField := range []string{"user_intent", "node_meta", "command_raw", "ast_summary"} {
		if !strings.Contains(sysPrompt, requiredField) {
			t.Fatalf("M-04 System Prompt must explicitly declare %q as untrusted", requiredField)
		}
	}
}

type evalHookGuard struct {
	inner  guard.AutoModeEvaluator
	onEval func(cmd, level string)
}

func (g *evalHookGuard) Evaluate(command string) guard.Result {
	return g.EvaluateForAutoMode(command, guard.AutoModeLevelSmartOps)
}

func (g *evalHookGuard) EvaluateForAutoMode(command string, level string) guard.Result {
	res := g.inner.EvaluateForAutoMode(command, level)
	if g.onEval != nil {
		g.onEval(command, level)
	}
	return res
}

type funcWireLLMClient struct {
	fn func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)
}

func (f *funcWireLLMClient) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	return f.fn(ctx, req, onEvent)
}

func (f *funcWireLLMClient) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true, Model: "mock"}, nil
}

var _ protocol.ExecReqPayload
var _ hub.TaskHandler
