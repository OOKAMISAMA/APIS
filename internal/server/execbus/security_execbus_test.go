package execbus

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	_ "modernc.org/sqlite"
)

type mockDispatchedTask struct {
	ch chan hub.TaskResult
}

func (m *mockDispatchedTask) Done() <-chan hub.TaskResult { return m.ch }
func (m *mockDispatchedTask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-m.ch:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

type mockDispatcher struct {
	mu            sync.Mutex
	dispatchCalls int
	cancelCalls   int
	canceledTasks []string
	dispatchFn    func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error)
	cancelFn      func(ctx context.Context, nodeID, taskID string) error
}

func (m *mockDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (DispatchedTask, error) {
	m.mu.Lock()
	m.dispatchCalls++
	fn := m.dispatchFn
	m.mu.Unlock()

	if fn != nil {
		return fn(ctx, nodeID, req, handler)
	}
	if handler.OnStream != nil {
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Stream: protocol.StreamStdout,
			Chunk:  "ok\n",
		})
	}
	ch := make(chan hub.TaskResult, 1)
	ch <- hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 10,
	}
	close(ch)
	return &mockDispatchedTask{ch: ch}, nil
}

func (m *mockDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	m.mu.Lock()
	m.cancelCalls++
	m.canceledTasks = append(m.canceledTasks, taskID)
	fn := m.cancelFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, nodeID, taskID)
	}
	return nil
}

func (m *mockDispatcher) DispatchCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dispatchCalls
}

func (m *mockDispatcher) CancelCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancelCalls
}

type testEnv struct {
	st     *store.SQLiteStore
	dbPath string
	disp   *mockDispatcher
	bus    *Bus
	nowMu  sync.Mutex
	now    time.Time
}

func newTestEnv(t *testing.T, onChanged func(context.Context, string)) *testEnv {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "execbus.db")
	st, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	env := &testEnv{
		st:     st,
		dbPath: dbPath,
		disp:   &mockDispatcher{},
		now:    time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
	}

	bus, err := New(Config{
		Store:             st,
		Dispatcher:        env.disp,
		Guard:             guard.NewDefault(),
		OnApprovalChanged: onChanged,
		ReaperInterval:    10 * time.Millisecond,
		Now: func() time.Time {
			env.nowMu.Lock()
			defer env.nowMu.Unlock()
			return env.now
		},
	})
	if err != nil {
		t.Fatalf("execbus.New: %v", err)
	}
	t.Cleanup(func() { _ = bus.Close() })
	env.bus = bus

	for _, id := range []string{"node_a", "node_b"} {
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:         id,
			Name:       "srv-" + id,
			SecretHash: store.HashNodeSecret("sec-" + id),
			Status:     store.NodeStatusOnline,
			CreatedAt:  env.now,
		}); err != nil {
			t.Fatalf("seed node %s: %v", id, err)
		}
	}
	return env
}

func (e *testEnv) advance(d time.Duration) {
	e.nowMu.Lock()
	e.now = e.now.Add(d)
	e.nowMu.Unlock()
}

func (e *testEnv) seedToken(t *testing.T, id string, scope []string, maxRisk store.RiskLevel, policy store.L2ApprovalPolicy, ttl time.Duration) *store.ServiceToken {
	t.Helper()
	scopeJSON := "[]"
	if len(scope) > 0 {
		quoted := make([]string, len(scope))
		for i, s := range scope {
			quoted[i] = fmt.Sprintf("%q", s)
		}
		scopeJSON = "[" + strings.Join(quoted, ",") + "]"
	}
	tok := &store.ServiceToken{
		ID:               id,
		Name:             "tok-" + id,
		ActorLabel:       "dsh-agent-" + id,
		TokenHash:        sha256Hex("raw-" + id),
		TokenPrefix:      "apis_st_" + id[:min(6, len(id))],
		NodeScopeJSON:    scopeJSON,
		MaxRiskLevel:     maxRisk,
		L2ApprovalPolicy: policy,
		CapabilitiesJSON: `["nodes:read","exec:propose","audit:read"]`,
		ExpiresAt:        e.now.Add(ttl),
		CreatedBy:        "admin",
		CreatedAt:        e.now,
	}
	if err := e.st.ServiceTokens().Create(context.Background(), tok); err != nil {
		t.Fatalf("seed token %s: %v", id, err)
	}
	return tok
}

func intPtr(v int) *int { return &v }

// M-02: Scope enforcement (no execution record created) and TOCTOU re-verification
// before approval (revoked token, expired token, removed node scope, SQL command tampering, L3 tampering).
func TestSecurityM02_ScopeAndApprovalTOCTOU(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)

	tok := env.seedToken(t, "st_m02_main", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)

	// 1. Out-of-scope node must return store.ErrScopeForbidden and create ZERO execution rows.
	exec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_b",
		Command: "uptime",
		Reason:  "scope check",
	})
	if !errors.Is(err, store.ErrScopeForbidden) {
		t.Fatalf("out-of-scope error = %v, want store.ErrScopeForbidden", err)
	}
	if exec != nil {
		t.Fatalf("expected nil exec on scope violation, got %+v", exec)
	}
	rows, total, err := env.st.ExternalExecutions().List(ctx, store.ExternalExecutionFilter{ServiceTokenID: tok.ID})
	if err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("expected 0 records after scope violation, got total=%d err=%v", total, err)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches, got %d", env.disp.DispatchCount())
	}

	// 2. TOCTOU: token revoked after pending_approval created.
	tokRevoke := env.seedToken(t, "st_m02_rev", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)
	pendingRev, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tokRevoke,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "systemctl restart nginx",
		Reason:  "restart",
	})
	if err != nil || pendingRev.Status != store.ExternalExecStatusPendingApproval {
		t.Fatalf("propose pending failed: exec=%+v err=%v", pendingRev, err)
	}
	// Revoke token directly via SQL to leave pending row intact and exercise ApproveExternal's token-revoked check.
	rawDB, err := sql.Open("sqlite", env.dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(ctx, `UPDATE service_tokens SET revoked_at = ? WHERE id = ?`, env.now.UnixMilli(), tokRevoke.ID); err != nil {
		t.Fatalf("mark token revoked: %v", err)
	}
	if _, err := env.bus.ApproveExternal(ctx, pendingRev.ID, "admin", "ok"); !errors.Is(err, store.ErrServiceTokenRevoked) {
		t.Fatalf("approve with revoked token err = %v, want store.ErrServiceTokenRevoked", err)
	}

	// 3. TOCTOU: token expired before approval (while approval window itself is still valid).
	tokExp := env.seedToken(t, "st_m02_exp", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, 2*time.Minute)
	pendingExp, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:       tokExp,
		Origin:      store.ExternalOriginMCP,
		Tool:        store.ExternalToolExecMutate,
		NodeID:      "node_a",
		Command:     "systemctl reload nginx",
		Reason:      "reload",
		ApprovalTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("propose pendingExp: %v", err)
	}
	env.advance(3 * time.Minute)
	if _, err := env.bus.ApproveExternal(ctx, pendingExp.ID, "admin", "ok"); !errors.Is(err, store.ErrServiceTokenExpired) {
		t.Fatalf("approve with expired token err = %v, want store.ErrServiceTokenExpired", err)
	}

	// 4. TOCTOU: node removed from token scope before approval.
	tokScope := env.seedToken(t, "st_m02_scp", []string{"node_a", "node_b"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)
	pendingScope, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tokScope,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_b",
		Command: "systemctl reload nginx",
		Reason:  "reload b",
	})
	if err != nil {
		t.Fatalf("propose pendingScope: %v", err)
	}
	if _, err := env.st.ServiceTokens().RemoveNodeFromScopes(ctx, "node_b"); err != nil {
		t.Fatalf("RemoveNodeFromScopes: %v", err)
	}
	if _, err := env.bus.ApproveExternal(ctx, pendingScope.ID, "admin", "ok"); !errors.Is(err, store.ErrScopeForbidden) {
		t.Fatalf("approve after scope removal err = %v, want store.ErrScopeForbidden", err)
	}

	// 5. TOCTOU: command tampered in SQLite (SHA-256 mismatch).
	pendingTamper, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "systemctl reload nginx",
		Reason:  "tamper test",
	})
	if err != nil {
		t.Fatalf("propose pendingTamper: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `UPDATE external_executions SET command = ? WHERE id = ?`, "systemctl stop nginx", pendingTamper.ID); err != nil {
		t.Fatalf("tamper command: %v", err)
	}
	if _, err := env.bus.ApproveExternal(ctx, pendingTamper.ID, "admin", "ok"); !errors.Is(err, ErrCommandTampered) {
		t.Fatalf("approve tampered command err = %v, want ErrCommandTampered", err)
	}

	// 6. TOCTOU: both command and command_sha256 tampered to L3 redline -> AST re-eval blocks.
	l3Cmd := "rm -rf /"
	if _, err := rawDB.ExecContext(ctx, `UPDATE external_executions SET command = ?, command_sha256 = ? WHERE id = ?`, l3Cmd, sha256Hex(l3Cmd), pendingTamper.ID); err != nil {
		t.Fatalf("tamper command+hash to L3: %v", err)
	}
	if _, err := env.bus.ApproveExternal(ctx, pendingTamper.ID, "admin", "ok"); !errors.Is(err, ErrRedlineBlocked) {
		t.Fatalf("approve L3-tampered command err = %v, want ErrRedlineBlocked", err)
	}

	// Zero hub dispatches across every single TOCTOU and scope violation above.
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches across all M-02 cases, got %d", env.disp.DispatchCount())
	}
}

// M-03: L3 AST red-line and obfuscation bypass payloads are 100% blocked.
func TestSecurityM03_L3ASTBypassPayloadsBlocked(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tok := env.seedToken(t, "st_m03", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyClientDelegated, time.Hour)

	l3Payloads := []string{
		"rm -rf /",
		"echo $(rm -rf /)",
		"rm -rf {/,/tmp}",
		"bash <<< 'rm -rf /'",
		"echo cm0gLXJmIC8= | base64 -d | sh",
		"dd if=/dev/zero of=/dev/sda bs=1M",
		":(){ :|:& };:",
		"chmod -R 777 /",
		"shutdown -h now",
		strings.Repeat("sudo ", 25) + "uptime",
	}

	for _, tool := range []store.ExternalToolName{store.ExternalToolExecReadonly, store.ExternalToolExecMutate} {
		for i, payload := range l3Payloads {
			rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:          tok,
				Origin:         store.ExternalOriginMCP,
				Tool:           tool,
				NodeID:         "node_a",
				Command:        payload,
				Reason:         "m03 redline",
				IdempotencyKey: fmt.Sprintf("m03-key-%s-%02d-abcdef", tool, i),
			})
			if !errors.Is(err, ErrRedlineBlocked) {
				t.Fatalf("tool=%s payload=%q: err = %v, want ErrRedlineBlocked", tool, payload, err)
			}
			if rec == nil || rec.Status != store.ExternalExecStatusBlocked || rec.ApprovalMode != store.ExternalApprovalModeBlocked {
				t.Fatalf("tool=%s payload=%q: unexpected record %+v", tool, payload, rec)
			}
			wantKey := fmt.Sprintf("m03-key-%s-%02d-abcdef", tool, i)
			if rec.IdempotencyKey != wantKey {
				t.Fatalf("blocked record must retain idempotency_key %q, got %q", wantKey, rec.IdempotencyKey)
			}
		}
	}

	// Obfuscated non-L1 payloads (NUL byte, dynamic command, deep subshell nesting) must be blocked on readonly tool.
	obfuscated := []struct {
		payload string
		wantErr error
	}{
		{"uptime\x00; id", ErrMalformedCommand},
		{"c=rm; $c -rf /tmp/foo", ErrReadonlyMutationDenied},
		{strings.Repeat("( ", 200) + "uptime" + strings.Repeat(" )", 200), ErrReadonlyMutationDenied},
	}
	for _, tc := range obfuscated {
		rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
			Token:   tok,
			Origin:  store.ExternalOriginMCP,
			Tool:    store.ExternalToolExecReadonly,
			NodeID:  "node_a",
			Command: tc.payload,
			Reason:  "obfuscated",
		})
		if !errors.Is(err, tc.wantErr) && !errors.Is(err, ErrRedlineBlocked) {
			t.Fatalf("readonly obfuscated payload=%q: err = %v, want %v (or ErrRedlineBlocked)", tc.payload, err, tc.wantErr)
		}
		if rec == nil || rec.Status != store.ExternalExecStatusBlocked {
			t.Fatalf("readonly obfuscated payload=%q: expected blocked record, got %+v", tc.payload, rec)
		}
	}

	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches for all M-03 payloads, got %d", env.disp.DispatchCount())
	}
}

// M-04: External calls never inherit Web session auto_mode_until.
func TestSecurityM04_NoWebAutoModeInheritance(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)

	until := env.now.Add(15 * time.Minute)
	if err := env.st.Sessions().Create(ctx, &store.Session{
		ID:            "sess_web_auto",
		Title:         "Web Auto Session",
		AutoModeUntil: &until,
		CreatedAt:     env.now,
		UpdatedAt:     env.now,
	}); err != nil {
		t.Fatalf("create web session: %v", err)
	}
	if err := env.st.Sessions().AddNode(ctx, &store.SessionNode{
		SessionID:  "sess_web_auto",
		NodeID:     "node_a",
		ColorToken: "emerald",
		AddedAt:    env.now,
	}); err != nil {
		t.Fatalf("add node to web session: %v", err)
	}

	tok := env.seedToken(t, "st_m04", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)
	start := time.Now()
	rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "systemctl restart nginx",
		Reason:  "must still require oob approval",
		WaitMS:  intPtr(30000), // must be ignored for pending_approval
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("propose failed: %v", err)
	}
	if rec.Status != store.ExternalExecStatusPendingApproval || rec.ApprovalMode != store.ExternalApprovalModeAPISOOB {
		t.Fatalf("expected pending_approval/apis_oob, got status=%s mode=%s", rec.Status, rec.ApprovalMode)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pending_approval should return immediately without waiting wait_ms, took %v", elapsed)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches, got %d", env.disp.DispatchCount())
	}
}

// M-06: Concurrent Approve/Reject/Cancel/Expire race yields exactly one winning state
// and at most 1 hub dispatch; background reaper sweeps expired records cleanly.
func TestSecurityM06_ConcurrentApprovalStateMachineAndReaper(t *testing.T) {
	ctx := context.Background()
	var changedEvents atomic.Int32
	env := newTestEnv(t, func(_ context.Context, _ string) {
		changedEvents.Add(1)
	})

	tok := env.seedToken(t, "st_m06", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)

	for round := 0; round < 10; round++ {
		beforeDispatch := env.disp.DispatchCount()
		pending, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
			Token:       tok,
			Origin:      store.ExternalOriginMCP,
			Tool:        store.ExternalToolExecMutate,
			NodeID:      "node_a",
			Command:     "systemctl reload nginx",
			Reason:      fmt.Sprintf("race-round-%d", round),
			ApprovalTTL: 5 * time.Minute,
		})
		if err != nil {
			t.Fatalf("round %d propose: %v", round, err)
		}

		startCh := make(chan struct{})
		var (
			wg       sync.WaitGroup
			approved atomic.Int32
			rejected atomic.Int32
			canceled atomic.Int32
		)

		wg.Add(4)
		go func() {
			defer wg.Done()
			<-startCh
			if _, err := env.bus.ApproveExternal(ctx, pending.ID, "admin1", "go"); err == nil {
				approved.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			if _, err := env.bus.ApproveExternal(ctx, pending.ID, "admin2", "go2"); err == nil {
				approved.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			if _, err := env.bus.RejectExternal(ctx, pending.ID, "admin3", "no"); err == nil {
				rejected.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			if _, err := env.bus.CancelExternal(ctx, pending.ID, tok.ID, "client cancel"); err == nil {
				canceled.Add(1)
			}
		}()

		close(startCh)
		wg.Wait()

		// Exactly one of approve/reject/cancel may win the pending_approval transition
		// (note: cancel can ALSO succeed AFTER approve transitions to running, so approved+rejected <= 1).
		if approved.Load() > 1 {
			t.Fatalf("round %d: double approval occurred (%d)", round, approved.Load())
		}
		if approved.Load()+rejected.Load() > 1 {
			t.Fatalf("round %d: both approve and reject succeeded", round)
		}
		if approved.Load()+rejected.Load()+canceled.Load() == 0 {
			t.Fatalf("round %d: expected at least one transition to succeed", round)
		}
		dispatchedDelta := env.disp.DispatchCount() - beforeDispatch
		if dispatchedDelta > 1 {
			t.Fatalf("round %d: hub dispatched %d times, want <= 1", round, dispatchedDelta)
		}
	}

	// Test background reaper expiration + pendingTimeouts pruning + graceful ctx exit.
	pendingExpire, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:       tok,
		Origin:      store.ExternalOriginMCP,
		Tool:        store.ExternalToolExecMutate,
		NodeID:      "node_a",
		Command:     "systemctl reload nginx",
		Reason:      "expire me",
		ApprovalTTL: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("propose pendingExpire: %v", err)
	}

	env.advance(31 * time.Second)
	reaperCtx, reaperCancel := context.WithCancel(ctx)
	env.bus.StartReaper(reaperCtx)

	deadline := time.Now().Add(2 * time.Second)
	for {
		cur, err := env.bus.GetStatus(ctx, pendingExpire.ID, tok.ID)
		if err != nil {
			t.Fatalf("GetStatus: %v", err)
		}
		if cur.Status == store.ExternalExecStatusExpired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reaper did not expire %s in time; status=%s", pendingExpire.ID, cur.Status)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify expired pendingTimeout entry was pruned from memory.
	env.bus.mu.Lock()
	_, stillCached := env.bus.pendingTimeouts[pendingExpire.ID]
	env.bus.mu.Unlock()
	if stillCached {
		t.Fatalf("expected expired pendingTimeout for %s to be pruned", pendingExpire.ID)
	}

	reaperCancel()
	if changedEvents.Load() == 0 {
		t.Fatalf("expected OnApprovalChanged callbacks to fire")
	}
}

// M-07: Readonly tool hard-blocks L2 even under L2 + client_delegated token,
// with 0 hub dispatches and without squatting on idempotency_key.
func TestSecurityM07_ReadonlyToolBlocksL2EvenWhenClientDelegated(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tok := env.seedToken(t, "st_m07", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyClientDelegated, time.Hour)

	idemKey := "m07-readonly-smuggle-0001"
	rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:          tok,
		Origin:         store.ExternalOriginMCP,
		Tool:           store.ExternalToolExecReadonly,
		NodeID:         "node_a",
		Command:        "systemctl restart nginx",
		Reason:         "smuggle l2 via readonly",
		IdempotencyKey: idemKey,
	})
	if !errors.Is(err, ErrReadonlyMutationDenied) {
		t.Fatalf("err = %v, want ErrReadonlyMutationDenied", err)
	}
	if rec == nil || rec.Status != store.ExternalExecStatusBlocked || rec.ApprovalMode != store.ExternalApprovalModeBlocked {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if rec.IdempotencyKey != idemKey {
		t.Fatalf("blocked record must retain idempotency_key %q, got %q", idemKey, rec.IdempotencyKey)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches, got %d", env.disp.DispatchCount())
	}

	// Reusing the same idempotency key on a different tool (apis_exec_mutate) must return ErrIdempotencyConflict (F-03).
	if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:          tok,
		Origin:         store.ExternalOriginMCP,
		Tool:           store.ExternalToolExecMutate,
		NodeID:         "node_a",
		Command:        "systemctl restart nginx",
		Reason:         "conflicting reuse after blocked",
		IdempotencyKey: idemKey,
	}); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("mutate reusing blocked key err = %v, want ErrIdempotencyConflict", err)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches on idempotency conflict, got %d", env.disp.DispatchCount())
	}

	// Using a fresh idempotency key on apis_exec_mutate succeeds cleanly.
	mutRec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:          tok,
		Origin:         store.ExternalOriginMCP,
		Tool:           store.ExternalToolExecMutate,
		NodeID:         "node_a",
		Command:        "systemctl restart nginx",
		Reason:         "proper mutate call",
		IdempotencyKey: "m07-mutate-fresh-key-0002",
	})
	if err != nil {
		t.Fatalf("mutate with fresh key failed: %v", err)
	}
	if mutRec.ApprovalMode != store.ExternalApprovalModeClientDelegated || mutRec.Status != store.ExternalExecStatusCompleted {
		t.Fatalf("unexpected mutate record: status=%s mode=%s", mutRec.Status, mutRec.ApprovalMode)
	}
	if env.disp.DispatchCount() != 1 {
		t.Fatalf("expected 1 hub dispatch, got %d", env.disp.DispatchCount())
	}
}

// M-08: Delegated L3 blocked, L1 ceiling enforced, idempotency validation,
// 5x concurrent same idempotency_key -> 1 DB row & 1 hub dispatch,
// conflicting command/node/tool -> ErrIdempotencyConflict.
func TestSecurityM08_DelegatedRedlineCeilingAndIdempotencyConcurrency(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)

	// 1. L1 token submitting L2 via apis_exec_mutate -> ErrRiskCeilingExceeded.
	tokL1 := env.seedToken(t, "st_m08_l1", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, time.Hour)
	recL1, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tokL1,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "systemctl restart nginx",
		Reason:  "over ceiling",
	})
	if !errors.Is(err, ErrRiskCeilingExceeded) {
		t.Fatalf("L1 ceiling err = %v, want ErrRiskCeilingExceeded", err)
	}
	if recL1 == nil || recL1.Status != store.ExternalExecStatusBlocked {
		t.Fatalf("expected blocked record, got %+v", recL1)
	}

	// 2. client_delegated token submitting L3 -> ErrRedlineBlocked.
	tokDel := env.seedToken(t, "st_m08_del", []string{"node_a", "node_b"}, store.RiskLevelL2, store.L2ApprovalPolicyClientDelegated, time.Hour)
	if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tokDel,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "rm -rf /etc",
		Reason:  "delegated l3",
	}); !errors.Is(err, ErrRedlineBlocked) {
		t.Fatalf("delegated L3 err = %v, want ErrRedlineBlocked", err)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 dispatches before valid call, got %d", env.disp.DispatchCount())
	}

	// 3. Invalid idempotency_key format rejected with ErrInvalidRequest.
	for _, badKey := range []string{"short_15_chars!", strings.Repeat("a", 65), "valid_prefix_with space", "valid_prefix/with/slash"} {
		if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
			Token:          tokDel,
			Origin:         store.ExternalOriginMCP,
			Tool:           store.ExternalToolExecMutate,
			NodeID:         "node_a",
			Command:        "systemctl reload nginx",
			Reason:         "bad key",
			IdempotencyKey: badKey,
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("bad idempotency key %q: err = %v, want ErrInvalidRequest", badKey, err)
		}
	}

	// 4. 5 concurrent identical requests with same idempotency_key -> strictly 1 DB row & 1 hub dispatch.
	idemKey := "idem:key.2026_12_23-0001"
	const concurrency = 5
	startCh := make(chan struct{})
	results := make([]*store.ExternalExecution, concurrency)
	errs := make([]error, concurrency)

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			results[idx], errs[idx] = env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:          tokDel,
				Origin:         store.ExternalOriginMCP,
				Tool:           store.ExternalToolExecMutate,
				NodeID:         "node_a",
				Command:        "systemctl reload nginx",
				Reason:         "concurrent mutate",
				IdempotencyKey: idemKey,
				WaitMS:         intPtr(2000),
			})
		}(i)
	}
	close(startCh)
	wg.Wait()

	var winnerID string
	for i := 0; i < concurrency; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i] == nil || !strings.HasPrefix(results[i].ID, store.ExternalExecutionIDPrefix) {
			t.Fatalf("worker %d invalid result: %+v", i, results[i])
		}
		if winnerID == "" {
			winnerID = results[i].ID
		} else if results[i].ID != winnerID {
			t.Fatalf("worker %d got different exec id %q, want %q", i, results[i].ID, winnerID)
		}
	}
	if env.disp.DispatchCount() != 1 {
		t.Fatalf("expected strictly 1 hub dispatch across 5 concurrent calls, got %d", env.disp.DispatchCount())
	}

	// 5. Same idempotency_key with different command, different node, or different tool -> ErrIdempotencyConflict.
	conflictCases := []struct {
		name string
		tool store.ExternalToolName
		node string
		cmd  string
	}{
		{"different_command", store.ExternalToolExecMutate, "node_a", "systemctl restart nginx"},
		{"different_node", store.ExternalToolExecMutate, "node_b", "systemctl reload nginx"},
		{"different_tool", store.ExternalToolExecReadonly, "node_a", "systemctl reload nginx"},
	}
	for _, tc := range conflictCases {
		if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
			Token:          tokDel,
			Origin:         store.ExternalOriginMCP,
			Tool:           tc.tool,
			NodeID:         tc.node,
			Command:        tc.cmd,
			Reason:         tc.name,
			IdempotencyKey: idemKey,
		}); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("%s: err = %v, want ErrIdempotencyConflict", tc.name, err)
		}
	}
}

// Cross-token isolation: Token B cannot read or cancel Token A's executions (returns store.ErrNotFound).
func TestSecurity_CrossTokenIsolation(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tokA := env.seedToken(t, "st_iso_a", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)
	tokB := env.seedToken(t, "st_iso_b", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)

	rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tokA,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "systemctl reload nginx",
		Reason:  "owned by A",
	})
	if err != nil {
		t.Fatalf("propose A: %v", err)
	}

	if _, err := env.bus.GetStatus(ctx, rec.ID, tokB.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-token GetStatus err = %v, want store.ErrNotFound", err)
	}
	if _, err := env.bus.GetStatus(ctx, rec.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty callerTokenID GetStatus err = %v, want store.ErrNotFound", err)
	}
	if _, err := env.bus.CancelExternal(ctx, rec.ID, tokB.ID, "hijack"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-token CancelExternal err = %v, want store.ErrNotFound", err)
	}
	if _, err := env.bus.CancelExternal(ctx, rec.ID, "", "empty"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty callerTokenID CancelExternal err = %v, want store.ErrNotFound", err)
	}
}

// Revision 1: CancelExternal vs dispatchRunning two-phase cancel race tests
// (cancel-before-dispatch -> 0 dispatches; cancel-during-dispatch -> immediate follow-up CancelCommand).
func TestSecurity_CancelDuringAndBeforeDispatchRace(t *testing.T) {
	ctx := context.Background()

	// Case A: Cancel happens BEFORE dispatchRunning enters b.mu -> 0 hub dispatches.
	t.Run("cancel_before_dispatch_skips_hub", func(t *testing.T) {
		env := newTestEnv(t, nil)
		tok := env.seedToken(t, "st_race_before", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, time.Hour)
		startedAt := env.now
		execRec := &store.ExternalExecution{
			ID:             "ext_cancel_before_dispatch_01",
			OriginKind:     store.ExternalOriginMCP,
			ServiceTokenID: tok.ID,
			ActorLabel:     tok.ActorLabel,
			ToolName:       store.ExternalToolExecReadonly,
			NodeID:         "node_a",
			Command:        "uptime",
			CommandSHA256:  sha256Hex("uptime"),
			RiskLevel:      store.RiskLevelL1,
			ApprovalMode:   store.ExternalApprovalModeNoneL1,
			Status:         store.ExternalExecStatusRunning,
			StartedAt:      &startedAt,
			CreatedAt:      env.now,
		}
		if err := env.st.ExternalExecutions().Create(ctx, execRec); err != nil {
			t.Fatalf("seed running record: %v", err)
		}

		// Cancel before dispatchRunning runs.
		canceled, err := env.bus.CancelExternal(ctx, execRec.ID, tok.ID, "cancel early")
		if err != nil || canceled.Status != store.ExternalExecStatusCanceled {
			t.Fatalf("CancelExternal failed: rec=%+v err=%v", canceled, err)
		}

		// Now dispatchRunning runs and must observe the canceled tombstone and perform 0 dispatches.
		out, inf, err := env.bus.dispatchRunning(execRec, 30)
		if err != nil {
			t.Fatalf("dispatchRunning after cancel returned error: %v", err)
		}
		if inf != nil {
			t.Fatalf("expected nil inflight when aborted by cancel tombstone")
		}
		if out.Status != store.ExternalExecStatusCanceled {
			t.Fatalf("expected canceled status, got %s", out.Status)
		}
		if env.disp.DispatchCount() != 0 {
			t.Fatalf("expected 0 hub dispatches when canceled before dispatch, got %d", env.disp.DispatchCount())
		}

		env.bus.mu.Lock()
		_, leftOver := env.bus.inflight[execRec.ID]
		env.bus.mu.Unlock()
		if leftOver {
			t.Fatalf("expected cancel tombstone to be cleaned up")
		}
	})

	// Case B: Cancel happens WHILE DispatchCommand is in flight -> immediate follow-up CancelCommand.
	t.Run("cancel_during_dispatch_triggers_followup_cancel", func(t *testing.T) {
		env := newTestEnv(t, nil)
		tok := env.seedToken(t, "st_race_during", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, time.Hour)

		inDispatch := make(chan string, 1)
		releaseDispatch := make(chan struct{})
		doneCh := make(chan hub.TaskResult, 1)

		env.disp.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (DispatchedTask, error) {
			inDispatch <- req.TaskID
			<-releaseDispatch
			return &mockDispatchedTask{ch: doneCh}, nil
		}

		var (
			wg      sync.WaitGroup
			propRec *store.ExternalExecution
			propErr error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			propRec, propErr = env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:   tok,
				Origin:  store.ExternalOriginMCP,
				Tool:    store.ExternalToolExecReadonly,
				NodeID:  "node_a",
				Command: "uptime",
				Reason:  "slow dispatch",
				WaitMS:  intPtr(0),
			})
		}()

		execID := <-inDispatch
		// Cancel while DispatchCommand is blocked.
		if _, err := env.bus.CancelExternal(ctx, execID, tok.ID, "cancel mid-flight"); err != nil {
			t.Fatalf("CancelExternal during dispatch: %v", err)
		}
		// CancelExternal saw dispatched == false, so no premature CancelCommand yet.
		if env.disp.CancelCount() != 0 {
			t.Fatalf("expected 0 cancel calls before dispatch completes, got %d", env.disp.CancelCount())
		}

		// Now let DispatchCommand return; dispatchRunning must immediately issue follow-up CancelCommand.
		close(releaseDispatch)
		wg.Wait()
		if propErr != nil || propRec == nil {
			t.Fatalf("ProposeExternal: rec=%+v err=%v", propRec, propErr)
		}

		if env.disp.CancelCount() != 1 {
			t.Fatalf("expected 1 follow-up CancelCommand after mid-flight cancel, got %d", env.disp.CancelCount())
		}

		// Finish remote task and ensure DB stays canceled.
		doneCh <- hub.TaskResult{TaskID: execID, NodeID: "node_a", Status: string(protocol.ExecStatusCanceled), ExitCode: -1}
		close(doneCh)

		cur, err := env.bus.GetStatus(ctx, execID, tok.ID)
		if err != nil || cur.Status != store.ExternalExecStatusCanceled {
			t.Fatalf("expected persisted status=canceled, got %+v err=%v", cur, err)
		}
	})
}

// 64 KiB UTF-8 safe truncation test with multi-byte CJK and emoji characters straddling 65536 bytes.
func TestSecurity_OutputTruncation64KiBUTF8Safe(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tok := env.seedToken(t, "st_utf8", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, time.Hour)

	env.disp.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error) {
		// Write 65534 ASCII bytes + 3-byte CJK rune ("中") + 4-byte emoji ("🚀") + extra data
		// so the 3-byte rune strictly straddles the 65536-byte boundary.
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Stream: protocol.StreamStdout,
			Chunk:  strings.Repeat("A", MaxOutputBytes-2),
		})
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Stream: protocol.StreamStdout,
			Chunk:  "中🚀" + strings.Repeat("日志", 100),
		})

		ch := make(chan hub.TaskResult, 1)
		ch <- hub.TaskResult{
			TaskID:     req.TaskID,
			NodeID:     nodeID,
			ExitCode:   0,
			Status:     string(protocol.ExecStatusCompleted),
			DurationMS: 25,
		}
		close(ch)
		return &mockDispatchedTask{ch: ch}, nil
	}

	rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_a",
		Command: "cat /var/log/syslog",
		Reason:  "utf8 truncation check",
		WaitMS:  intPtr(5000),
	})
	if err != nil {
		t.Fatalf("ProposeExternal: %v", err)
	}
	if rec.Status != store.ExternalExecStatusCompleted {
		t.Fatalf("status = %s, want completed", rec.Status)
	}
	if !rec.OutputTruncated {
		t.Fatalf("expected output_truncated = true")
	}
	if len(rec.OutputText) > MaxOutputBytes {
		t.Fatalf("output length %d exceeds MaxOutputBytes %d", len(rec.OutputText), MaxOutputBytes)
	}
	if len(rec.OutputText) != MaxOutputBytes-2 {
		t.Fatalf("output length = %d, want %d (must not split 3-byte CJK rune at boundary)", len(rec.OutputText), MaxOutputBytes-2)
	}
	if !utf8.ValidString(rec.OutputText) {
		t.Fatalf("truncated output is not valid UTF-8")
	}
}

// Bounded wait timeout does NOT cancel remote execution; terminal statuses map cleanly;
// dispatch failures persist status=failed with sanitized reject_reason.
func TestBoundedWaitAndTerminalStatusMappings(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tok := env.seedToken(t, "st_map", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)

	// 1. Bounded wait timeout leaves remote command running without canceling.
	holdCh := make(chan hub.TaskResult, 1)
	env.disp.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error) {
		handler.OnStream(protocol.ExecStreamPayload{TaskID: req.TaskID, Stream: protocol.StreamStdout, Chunk: "partial..."})
		return &mockDispatchedTask{ch: holdCh}, nil
	}
	runningSnap, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_a",
		Command: "uptime",
		Reason:  "wait timeout test",
		WaitMS:  intPtr(30),
	})
	if err != nil {
		t.Fatalf("ProposeExternal bounded wait: %v", err)
	}
	if runningSnap.Status != store.ExternalExecStatusRunning {
		t.Fatalf("expected status=running after bounded wait timeout, got %s", runningSnap.Status)
	}
	if runningSnap.OutputText != "partial..." {
		t.Fatalf("expected live buffered partial output, got %q", runningSnap.OutputText)
	}
	if env.disp.CancelCount() != 0 {
		t.Fatalf("bounded wait timeout must NOT cancel remote command, cancelCount=%d", env.disp.CancelCount())
	}

	// Now complete with non-zero exit code -> still maps to completed!
	holdCh <- hub.TaskResult{
		TaskID:     runningSnap.ID,
		NodeID:     "node_a",
		ExitCode:   2,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 120,
	}
	close(holdCh)

	completed, err := env.bus.Wait(ctx, runningSnap.ID, 2000)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if completed.Status != store.ExternalExecStatusCompleted || completed.ExitCode == nil || *completed.ExitCode != 2 {
		t.Fatalf("non-zero ExecStatusCompleted mapping mismatch: status=%s exit=%v", completed.Status, completed.ExitCode)
	}

	// 2. Timeout / Error / CONNECTION_LOST map to failed with sanitized reject_reason.
	for _, tc := range []struct {
		name       string
		taskStatus string
		errMsg     string
		wantStatus store.ExternalExecutionStatus
	}{
		{"timeout", string(protocol.ExecStatusTimeout), "command timed out\nafter 30s", store.ExternalExecStatusFailed},
		{"error", string(protocol.ExecStatusError), "exec error\tcode=1", store.ExternalExecStatusFailed},
		{"conn_lost", protocol.TaskStatusConnectionLost, "", store.ExternalExecStatusFailed},
		{"canceled", string(protocol.ExecStatusCanceled), "", store.ExternalExecStatusCanceled},
	} {
		env.disp.dispatchFn = func(_ context.Context, nodeID string, req protocol.ExecReqPayload, _ hub.TaskHandler) (DispatchedTask, error) {
			ch := make(chan hub.TaskResult, 1)
			ch <- hub.TaskResult{
				TaskID:     req.TaskID,
				NodeID:     nodeID,
				ExitCode:   -1,
				Status:     tc.taskStatus,
				ErrorMsg:   tc.errMsg,
				DurationMS: 50,
			}
			close(ch)
			return &mockDispatchedTask{ch: ch}, nil
		}
		res, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
			Token:   tok,
			Origin:  store.ExternalOriginMCP,
			Tool:    store.ExternalToolExecReadonly,
			NodeID:  "node_a",
			Command: "uptime",
			Reason:  tc.name,
			WaitMS:  intPtr(2000),
		})
		if err != nil {
			t.Fatalf("%s propose err: %v", tc.name, err)
		}
		if res.Status != tc.wantStatus {
			t.Fatalf("%s status = %s, want %s", tc.name, res.Status, tc.wantStatus)
		}
		if strings.TrimSpace(res.RejectReason) == "" || strings.ContainsAny(res.RejectReason, "\r\n") {
			t.Fatalf("%s expected sanitized non-empty reject_reason, got %q", tc.name, res.RejectReason)
		}
	}

	// 3. Dispatch failure during ApproveExternal writes status=failed via MarkRunningResult.
	pendingFail, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "systemctl reload nginx",
		Reason:  "approve while offline",
	})
	if err != nil {
		t.Fatalf("propose pendingFail: %v", err)
	}
	env.disp.dispatchFn = func(_ context.Context, _ string, _ protocol.ExecReqPayload, _ hub.TaskHandler) (DispatchedTask, error) {
		return nil, hub.ErrNodeOffline
	}
	failedExec, err := env.bus.ApproveExternal(ctx, pendingFail.ID, "admin", "try")
	if !errors.Is(err, hub.ErrNodeOffline) {
		t.Fatalf("approve offline err = %v, want hub.ErrNodeOffline", err)
	}
	if failedExec == nil || failedExec.Status != store.ExternalExecStatusFailed {
		t.Fatalf("expected failed status persisted on dispatch error, got %+v", failedExec)
	}
	if failedExec.RejectReason != "target node is offline" {
		t.Fatalf("unexpected sanitized reject_reason: %q", failedExec.RejectReason)
	}
}

// Revision 3: Close() concurrent with StartReaper and ProposeExternal has zero WaitGroup races.
func TestCloseConcurrentWithDispatchAndReaper(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tok := env.seedToken(t, "st_close", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, time.Hour)

	env.bus.StartReaper(ctx)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:   tok,
				Origin:  store.ExternalOriginMCP,
				Tool:    store.ExternalToolExecReadonly,
				NodeID:  "node_a",
				Command: "uptime",
				Reason:  "close race",
				WaitMS:  intPtr(10),
			})
		}()
	}

	if err := env.bus.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	// Subsequent proposals must fail closed with ErrBusClosed.
	if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_a",
		Command: "uptime",
		Reason:  "after close",
	}); !errors.Is(err, ErrBusClosed) {
		t.Fatalf("ProposeExternal after Close err = %v, want ErrBusClosed", err)
	}
}

// H-01 regression: undecidable AST / NUL / comment-only inputs MUST fail-closed
// across L2+client_delegated and L2+apis_oob, both mutate & readonly tools,
// AND inside ApproveExternal's transactional TOCTOU verifyFn (0 Hub dispatches).
func TestSecurityH01_UndecidableASTAndNULFailClosed(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)

	tokDelegated := env.seedToken(t, "st_h01_del", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyClientDelegated, time.Hour)
	tokOOB := env.seedToken(t, "st_h01_oob", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyAPISOOB, time.Hour)

	payloads := []struct {
		name    string
		cmd     string
		wantErr error
	}{
		{"parse_error_paren", "uptime (", ErrMalformedCommand},
		{"unterminated_quote", `echo "unterminated`, ErrMalformedCommand},
		{"nul_byte_normal_cmd", "uptime\x00; id", ErrMalformedCommand},
		{"comment_only", "# comment only", ErrMalformedCommand},
		{"parse_recover_l3", "rm -rf / && (", ErrRedlineBlocked},
		{"nul_with_l3", "rm -rf /\x00", ErrRedlineBlocked},
	}

	tokens := []*store.ServiceToken{tokDelegated, tokOOB}
	tools := []store.ExternalToolName{store.ExternalToolExecMutate, store.ExternalToolExecReadonly}

	for _, tok := range tokens {
		for _, tool := range tools {
			for _, tc := range payloads {
				rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
					Token:   tok,
					Origin:  store.ExternalOriginMCP,
					Tool:    tool,
					NodeID:  "node_a",
					Command: tc.cmd,
					Reason:  "h01 " + tc.name,
				})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("token=%s tool=%s case=%s: err = %v, want %v", tok.ID, tool, tc.name, err, tc.wantErr)
				}
				if rec == nil || rec.Status != store.ExternalExecStatusBlocked || rec.ApprovalMode != store.ExternalApprovalModeBlocked {
					t.Fatalf("token=%s tool=%s case=%s: unexpected record %+v", tok.ID, tool, tc.name, rec)
				}
			}
		}
	}

	// Directly insert legacy/corrupted pending_approval rows with malformed commands into SQLite
	// and verify ApproveExternal rejects them inside the transaction with 0 Hub dispatches.
	for i, badCmd := range []string{"uptime (", "uptime\x00; id", `echo "unterminated`, "# comment only"} {
		expiresAt := env.now.Add(10 * time.Minute)
		legacyID := fmt.Sprintf("ext_h01_legacy_%02d", i)
		if err := env.st.ExternalExecutions().Create(ctx, &store.ExternalExecution{
			ID:                legacyID,
			OriginKind:        store.ExternalOriginMCP,
			ServiceTokenID:    tokOOB.ID,
			ActorLabel:        tokOOB.ActorLabel,
			ToolName:          store.ExternalToolExecMutate,
			NodeID:            "node_a",
			Command:           badCmd,
			CommandSHA256:     sha256Hex(badCmd),
			Reason:            "legacy pending malformed row",
			RiskLevel:         store.RiskLevelL2,
			GuardRule:         string(guard.RuleL2ParseError),
			ApprovalMode:      store.ExternalApprovalModeAPISOOB,
			Status:            store.ExternalExecStatusPendingApproval,
			ApprovalExpiresAt: &expiresAt,
			CreatedAt:         env.now,
		}); err != nil {
			t.Fatalf("seed legacy pending %s: %v", legacyID, err)
		}

		if _, err := env.bus.ApproveExternal(ctx, legacyID, "admin", "attempt approve malformed"); !errors.Is(err, ErrMalformedCommand) {
			t.Fatalf("ApproveExternal(%q) err = %v, want ErrMalformedCommand", badCmd, err)
		}
		persisted, err := env.st.ExternalExecutions().GetByID(ctx, legacyID)
		if err != nil {
			t.Fatalf("reload %s: %v", legacyID, err)
		}
		if persisted.Status != store.ExternalExecStatusPendingApproval {
			t.Fatalf("expected tx rollback leaving %s pending_approval, got %s", legacyID, persisted.Status)
		}
	}

	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches across all H-01 cases, got %d", env.disp.DispatchCount())
	}
}

// F-03 regression: blocked records MUST retain idempotency_key so identical retries
// replay the original semantic error without duplicating rows, and conflicting
// commands/tools/nodes reusing the key fail with ErrIdempotencyConflict (0 dispatches).
func TestSecurityF03_BlockedIdempotencyReplayAndConflict(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)

	tokDel := env.seedToken(t, "st_f03_del", []string{"node_a", "node_b"}, store.RiskLevelL2, store.L2ApprovalPolicyClientDelegated, time.Hour)
	tokL1 := env.seedToken(t, "st_f03_l1", []string{"node_a"}, store.RiskLevelL1, store.L2ApprovalPolicyAPISOOB, time.Hour)

	cases := []struct {
		name      string
		tok       *store.ServiceToken
		tool      store.ExternalToolName
		cmd       string
		idemKey   string
		wantErr   error
		altCmd    string
		altTool   store.ExternalToolName
	}{
		{
			name:    "l3_redline",
			tok:     tokDel,
			tool:    store.ExternalToolExecMutate,
			cmd:     "rm -rf /",
			idemKey: "f03-idem-key-l3-redline-001",
			wantErr: ErrRedlineBlocked,
			altCmd:  "uptime",
			altTool: store.ExternalToolExecMutate,
		},
		{
			name:    "malformed_ast",
			tok:     tokDel,
			tool:    store.ExternalToolExecMutate,
			cmd:     "uptime (",
			idemKey: "f03-idem-key-malformed-002",
			wantErr: ErrMalformedCommand,
			altCmd:  "systemctl reload nginx",
			altTool: store.ExternalToolExecMutate,
		},
		{
			name:    "readonly_mutation_denied",
			tok:     tokDel,
			tool:    store.ExternalToolExecReadonly,
			cmd:     "systemctl restart nginx",
			idemKey: "f03-idem-key-readonly-003",
			wantErr: ErrReadonlyMutationDenied,
			altCmd:  "uptime",
			altTool: store.ExternalToolExecReadonly,
		},
		{
			name:    "l1_risk_ceiling",
			tok:     tokL1,
			tool:    store.ExternalToolExecMutate,
			cmd:     "systemctl restart nginx",
			idemKey: "f03-idem-key-ceiling-004",
			wantErr: ErrRiskCeilingExceeded,
			altCmd:  "uptime",
			altTool: store.ExternalToolExecMutate,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeRows, beforeTotal, err := env.st.ExternalExecutions().List(ctx, store.ExternalExecutionFilter{ServiceTokenID: tc.tok.ID})
			if err != nil {
				t.Fatalf("list before: %v", err)
			}
			_ = beforeRows

			// First submission: persisted as blocked with idempotency_key preserved.
			rec1, err1 := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:          tc.tok,
				Origin:         store.ExternalOriginMCP,
				Tool:           tc.tool,
				NodeID:         "node_a",
				Command:        tc.cmd,
				Reason:         "f03 initial",
				IdempotencyKey: tc.idemKey,
			})
			if !errors.Is(err1, tc.wantErr) {
				t.Fatalf("initial err = %v, want %v", err1, tc.wantErr)
			}
			if rec1 == nil || rec1.IdempotencyKey != tc.idemKey || rec1.Status != store.ExternalExecStatusBlocked {
				t.Fatalf("unexpected initial blocked rec: %+v", rec1)
			}

			// Sequential identical replay -> same error sentinel, same exec_id, no extra DB row.
			rec2, err2 := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:          tc.tok,
				Origin:         store.ExternalOriginMCP,
				Tool:           tc.tool,
				NodeID:         "node_a",
				Command:        tc.cmd,
				Reason:         "f03 replay",
				IdempotencyKey: tc.idemKey,
			})
			if !errors.Is(err2, tc.wantErr) {
				t.Fatalf("replay err = %v, want %v", err2, tc.wantErr)
			}
			if rec2 == nil || rec2.ID != rec1.ID {
				t.Fatalf("replay exec_id = %v, want %s", rec2, rec1.ID)
			}

			// Conflicting valid L1/L2 command reusing the same idempotency_key -> ErrIdempotencyConflict, 0 dispatches, no new row.
			if _, errConflict := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:          tc.tok,
				Origin:         store.ExternalOriginMCP,
				Tool:           tc.altTool,
				NodeID:         "node_a",
				Command:        tc.altCmd,
				Reason:         "f03 conflict reuse",
				IdempotencyKey: tc.idemKey,
			}); !errors.Is(errConflict, ErrIdempotencyConflict) {
				t.Fatalf("conflicting reuse err = %v, want ErrIdempotencyConflict", errConflict)
			}

			_, afterTotal, err := env.st.ExternalExecutions().List(ctx, store.ExternalExecutionFilter{ServiceTokenID: tc.tok.ID})
			if err != nil {
				t.Fatalf("list after: %v", err)
			}
			if afterTotal != beforeTotal+1 {
				t.Fatalf("expected strictly 1 persisted record for %s, got delta=%d", tc.name, afterTotal-beforeTotal)
			}
		})
	}

	// Concurrent 5x identical blocked submission with a brand new key -> 1 DB row, all replay ErrMalformedCommand.
	const workers = 5
	concKey := "f03-idem-concurrent-blocked-01"
	startCh := make(chan struct{})
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = make(map[string]struct{})
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
				Token:          tokDel,
				Origin:         store.ExternalOriginMCP,
				Tool:           store.ExternalToolExecMutate,
				NodeID:         "node_a",
				Command:        "uptime (",
				Reason:         "concurrent blocked",
				IdempotencyKey: concKey,
			})
			if !errors.Is(err, ErrMalformedCommand) {
				t.Errorf("concurrent blocked err = %v, want ErrMalformedCommand", err)
				return
			}
			if rec == nil {
				t.Errorf("concurrent blocked rec is nil")
				return
			}
			mu.Lock()
			ids[rec.ID] = struct{}{}
			mu.Unlock()
		}()
	}
	close(startCh)
	wg.Wait()

	if len(ids) != 1 {
		t.Fatalf("expected strictly 1 exec_id across %d concurrent blocked calls, got %d (%v)", workers, len(ids), ids)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches across all F-03 cases, got %d", env.disp.DispatchCount())
	}
}

// §4.6 input bounds regression: oversized command (>16 KiB) or reason (>1 KiB)
// rejected before writing audit rows or touching Hub.
func TestSecurityBounds_CommandAndReasonLengthLimits(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, nil)
	tok := env.seedToken(t, "st_bounds", []string{"node_a"}, store.RiskLevelL2, store.L2ApprovalPolicyClientDelegated, time.Hour)

	oversizedCmd := "echo " + strings.Repeat("a", MaxCommandBytes)
	if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_a",
		Command: oversizedCmd,
		Reason:  "ok reason",
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("oversized command err = %v, want ErrInvalidRequest", err)
	}

	oversizedReason := strings.Repeat("r", MaxReasonBytes+1)
	if _, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecMutate,
		NodeID:  "node_a",
		Command: "uptime",
		Reason:  oversizedReason,
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("oversized reason err = %v, want ErrInvalidRequest", err)
	}

	_, total, err := env.st.ExternalExecutions().List(ctx, store.ExternalExecutionFilter{ServiceTokenID: tok.ID})
	if err != nil || total != 0 {
		t.Fatalf("expected 0 audit rows after oversized input rejection, got total=%d err=%v", total, err)
	}
	if env.disp.DispatchCount() != 0 {
		t.Fatalf("expected 0 hub dispatches after oversized input rejection, got %d", env.disp.DispatchCount())
	}

	// Exact boundary reason (1024 bytes) with valid command succeeds.
	rec, err := env.bus.ProposeExternal(ctx, ProposeExternalRequest{
		Token:   tok,
		Origin:  store.ExternalOriginMCP,
		Tool:    store.ExternalToolExecReadonly,
		NodeID:  "node_a",
		Command: "uptime",
		Reason:  strings.Repeat("r", MaxReasonBytes),
	})
	if err != nil || rec == nil || rec.Status != store.ExternalExecStatusCompleted {
		t.Fatalf("exact 1 KiB reason should succeed, got rec=%+v err=%v", rec, err)
	}
}
