package execbus

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type captureToolUsageSink struct {
	mu     sync.Mutex
	events []store.ToolUsageEvent
}

func (c *captureToolUsageSink) Record(ev store.ToolUsageEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *captureToolUsageSink) Snapshot() []store.ToolUsageEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.ToolUsageEvent, len(c.events))
	copy(out, c.events)
	return out
}

func (c *captureToolUsageSink) WaitForCount(t *testing.T, want int, timeout time.Duration) []store.ToolUsageEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		snap := c.Snapshot()
		if len(snap) >= want {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d tool usage events, got %d (%+v)", want, len(snap), snap)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newToolUsageTestBus(t *testing.T, disp *mockDispatcher, sink *captureToolUsageSink) (*Bus, *store.SQLiteStore, *time.Time, *sync.Mutex) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "execbus_usage.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var nowMu sync.Mutex
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	if err := st.Nodes().Create(ctx, &store.Node{
		ID:         "node_prod_1",
		Name:       "prod-1",
		SecretHash: "hash1",
		Status:     store.NodeStatusOnline,
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}

	bus, err := New(Config{
		Store:         st,
		Dispatcher:    disp,
		Guard:         guard.NewDefault(),
		ToolUsageSink: sink,
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("execbus.New: %v", err)
	}
	t.Cleanup(func() { _ = bus.Close() })

	return bus, st, &now, &nowMu
}

func seedServiceToken(t *testing.T, st *store.SQLiteStore, id string, maxRisk store.RiskLevel, policy store.L2ApprovalPolicy, now time.Time) *store.ServiceToken {
	t.Helper()
	tok := &store.ServiceToken{
		ID:               id,
		Name:             "tok-" + id,
		ActorLabel:       "agent-" + id,
		TokenHash:        sha256Hex("raw-" + id),
		TokenPrefix:      "apis_st_" + id,
		NodeScopeJSON:    `["node_prod_1"]`,
		MaxRiskLevel:     maxRisk,
		L2ApprovalPolicy: policy,
		CapabilitiesJSON: `["exec:propose","nodes:read","audit:read"]`,
		ExpiresAt:        now.Add(24 * time.Hour),
		CreatedBy:        "admin",
		CreatedAt:        now,
	}
	if err := st.ServiceTokens().Create(context.Background(), tok); err != nil {
		t.Fatalf("create service token %q: %v", id, err)
	}
	return tok
}

func TestExecBus_ToolUsageRecordingAndSanitization(t *testing.T) {
	ctx := context.Background()
	sink := &captureToolUsageSink{}
	disp := &mockDispatcher{}
	bus, st, nowPtr, nowMu := newToolUsageTestBus(t, disp, sink)

	nowMu.Lock()
	baseNow := *nowPtr
	nowMu.Unlock()

	l1Tok := seedServiceToken(t, st, "st_l1", store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, baseNow)
	l2OOBTok := seedServiceToken(t, st, "st_l2_oob", store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, baseNow)

	if bus.ToolUsageSink() != sink {
		t.Fatal("Bus.ToolUsageSink() did not return configured sink")
	}

	// 1. L1 command with sensitive args -> sanitized command_key, origin=mcp, status=ok, single event.
	waitMS := 5000
	rec, err := bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:          l1Tok,
		Origin:         store.ExternalOriginMCP,
		Tool:           store.ExternalToolExecReadonly,
		NodeID:         "node_prod_1",
		Command:        "docker logs --tail 50 secret-container-token-xyz",
		Reason:         "inspect logs",
		IdempotencyKey: "idem_key_l1_docker_0001",
		WaitMS:         &waitMS,
	})
	if err != nil || rec.Status != store.ExternalExecStatusCompleted {
		t.Fatalf("L1 ProposeExternal err=%v rec=%+v", err, rec)
	}

	// Replay same idempotency key -> MUST NOT emit a duplicate event.
	replayRec, err := bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:          l1Tok,
		Origin:         store.ExternalOriginMCP,
		Tool:           store.ExternalToolExecReadonly,
		NodeID:         "node_prod_1",
		Command:        "docker logs --tail 50 secret-container-token-xyz",
		Reason:         "inspect logs retry",
		IdempotencyKey: "idem_key_l1_docker_0001",
		WaitMS:         &waitMS,
	})
	if err != nil || replayRec.ID != rec.ID {
		t.Fatalf("idempotent replay err=%v rec=%+v", err, replayRec)
	}

	evs := sink.WaitForCount(t, 1, 2*time.Second)
	time.Sleep(30 * time.Millisecond)
	evs = sink.Snapshot()
	if len(evs) != 1 {
		t.Fatalf("expected exactly 1 event after L1 exec + idempotent replay, got %d", len(evs))
	}
	ev0 := evs[0]
	if ev0.Origin != store.ToolUsageOriginMCP ||
		ev0.ToolCategory != store.ToolCategoryExec ||
		ev0.ToolName != string(store.ExternalToolExecReadonly) ||
		ev0.CommandKey != "docker logs" ||
		ev0.GuardTier != store.ToolGuardTierL1 ||
		ev0.Decision != store.ToolDecisionAutoAllow ||
		ev0.Status != store.ToolStatusOK ||
		ev0.ErrorCode != "" ||
		ev0.ExitCode == nil || *ev0.ExitCode != 0 ||
		ev0.NodeID != "node_prod_1" {
		t.Fatalf("unexpected L1 tool usage event: %+v", ev0)
	}

	// 2. L3 redline hard-blocked -> blocked / blocked_l3 / guard_tier=l3.
	_, err = bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   l2OOBTok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_prod_1",
		Command: "rm -rf /",
		Reason:  "destructive test",
	})
	if !errors.Is(err, ErrRedlineBlocked) {
		t.Fatalf("expected ErrRedlineBlocked, got %v", err)
	}
	evs = sink.WaitForCount(t, 2, 2*time.Second)
	evL3 := evs[1]
	if evL3.Status != store.ToolStatusBlocked ||
		evL3.Decision != store.ToolDecisionBlocked ||
		evL3.GuardTier != store.ToolGuardTierL3 ||
		evL3.ErrorCode != store.ToolErrorCodeBlockedL3 ||
		evL3.CommandKey != "rm" {
		t.Fatalf("unexpected L3 blocked event: %+v", evL3)
	}

	// 3. L1 readonly tool blocking L2 mutation -> blocked / blocked_l1.
	_, err = bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   l2OOBTok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_prod_1",
		Command: "systemctl restart nginx",
		Reason:  "should be blocked on readonly tool",
	})
	if !errors.Is(err, ErrReadonlyMutationDenied) {
		t.Fatalf("expected ErrReadonlyMutationDenied, got %v", err)
	}
	evs = sink.WaitForCount(t, 3, 2*time.Second)
	evRO := evs[2]
	if evRO.Status != store.ToolStatusBlocked ||
		evRO.Decision != store.ToolDecisionBlocked ||
		evRO.ErrorCode != store.ToolErrorCodeBlockedL1 ||
		evRO.CommandKey != "systemctl restart" {
		t.Fatalf("unexpected readonly blocked event: %+v", evRO)
	}

	// 4. L2 OOB approval -> approved after 2.5s -> completed with exit_code=1 (exit_nonzero).
	disp.mu.Lock()
	disp.dispatchFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error) {
		ch := make(chan hub.TaskResult, 1)
		ch <- hub.TaskResult{
			TaskID:     req.TaskID,
			NodeID:     nodeID,
			ExitCode:   1,
			Status:     string(protocol.ExecStatusCompleted),
			DurationMS: 45,
		}
		close(ch)
		return &mockDispatchedTask{ch: ch}, nil
	}
	disp.mu.Unlock()

	pendingApprove, err := bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   l2OOBTok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_prod_1",
		Command: "systemctl restart nginx",
		Reason:  "restart nginx",
	})
	if err != nil || pendingApprove.Status != store.ExternalExecStatusPendingApproval {
		t.Fatalf("expected pending_approval, err=%v rec=%+v", err, pendingApprove)
	}
	// Still 3 events while pending.
	if got := len(sink.Snapshot()); got != 3 {
		t.Fatalf("pending approval should not emit event yet, got %d", got)
	}

	nowMu.Lock()
	*nowPtr = (*nowPtr).Add(2500 * time.Millisecond)
	nowMu.Unlock()

	if _, err := bus.ApproveExternal(ctx, pendingApprove.ID, "admin_1", "approved"); err != nil {
		t.Fatalf("ApproveExternal: %v", err)
	}
	evs = sink.WaitForCount(t, 4, 2*time.Second)
	evApp := evs[3]
	if evApp.Decision != store.ToolDecisionApproved ||
		evApp.Status != store.ToolStatusError ||
		evApp.ErrorCode != store.ToolErrorCodeExitNonZero ||
		evApp.ExitCode == nil || *evApp.ExitCode != 1 ||
		evApp.DurationMS != 45 ||
		evApp.ApprovalWaitMS != 2500 ||
		evApp.GuardTier != store.ToolGuardTierL2 ||
		evApp.CommandKey != "systemctl restart" {
		t.Fatalf("unexpected approved non-zero event: %+v", evApp)
	}

	// 5. L2 OOB approval -> rejected by admin.
	pendingReject, err := bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   l2OOBTok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_prod_1",
		Command: "systemctl stop redis",
		Reason:  "stop redis",
	})
	if err != nil {
		t.Fatalf("ProposeExternal pendingReject: %v", err)
	}
	nowMu.Lock()
	*nowPtr = (*nowPtr).Add(1200 * time.Millisecond)
	nowMu.Unlock()
	if _, err := bus.RejectExternal(ctx, pendingReject.ID, "admin_1", "too risky"); err != nil {
		t.Fatalf("RejectExternal: %v", err)
	}
	evs = sink.WaitForCount(t, 5, 2*time.Second)
	evRej := evs[4]
	if evRej.Decision != store.ToolDecisionRejected ||
		evRej.Status != store.ToolStatusBlocked ||
		evRej.ErrorCode != store.ToolErrorCodeApprovalRejected ||
		evRej.ApprovalWaitMS != 1200 ||
		evRej.CommandKey != "systemctl stop" {
		t.Fatalf("unexpected rejected event: %+v", evRej)
	}

	// 6. L2 OOB approval -> expired via ReapOnce.
	pendingExpire, err := bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:       l2OOBTok,
		Origin:      store.ExternalOriginMCP,
		Tool:        store.ExternalToolExecMutate,
		NodeID:      "node_prod_1",
		Command:     "systemctl reload nginx",
		Reason:      "reload nginx",
		ApprovalTTL: 5 * time.Second,
	})
	if err != nil || pendingExpire.Status != store.ExternalExecStatusPendingApproval {
		t.Fatalf("ProposeExternal pendingExpire: err=%v rec=%+v", err, pendingExpire)
	}
	nowMu.Lock()
	*nowPtr = (*nowPtr).Add(10 * time.Second)
	nowMu.Unlock()
	expiredCount, err := bus.ReapOnce(ctx)
	if err != nil || expiredCount != 1 {
		t.Fatalf("ReapOnce = (%d, %v), want (1, nil)", expiredCount, err)
	}
	evs = sink.WaitForCount(t, 6, 2*time.Second)
	evExp := evs[5]
	if evExp.Decision != store.ToolDecisionExpired ||
		evExp.Status != store.ToolStatusBlocked ||
		evExp.ErrorCode != store.ToolErrorCodeApprovalExpired ||
		evExp.ApprovalWaitMS != 10000 ||
		evExp.CommandKey != "systemctl reload" {
		t.Fatalf("unexpected expired event: %+v", evExp)
	}

	// 7. Dispatch failure (hub.ErrNodeOffline) -> status=error, error_code=agent_offline.
	disp.mu.Lock()
	disp.dispatchFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error) {
		return nil, hub.ErrNodeOffline
	}
	disp.mu.Unlock()
	_, err = bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   l1Tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_prod_1",
		Command: "uptime",
		Reason:  "check uptime",
	})
	if !errors.Is(err, hub.ErrNodeOffline) {
		t.Fatalf("expected hub.ErrNodeOffline, got %v", err)
	}
	evs = sink.WaitForCount(t, 7, 2*time.Second)
	evOff := evs[6]
	if evOff.Status != store.ToolStatusError ||
		evOff.ErrorCode != store.ToolErrorCodeAgentOffline ||
		evOff.CommandKey != "uptime" {
		t.Fatalf("unexpected offline dispatch event: %+v", evOff)
	}
}
