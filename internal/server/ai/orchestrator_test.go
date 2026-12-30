package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// --- Test Fakes ---

type scriptStepFn func(ctx context.Context, req ChatRequest) (*ChatResponse, error)

type mockLLMClient struct {
	mu       sync.Mutex
	requests []ChatRequest
	steps    []scriptStepFn
	idx      int
}

func (m *mockLLMClient) StreamChat(ctx context.Context, req ChatRequest, onDelta func(StreamDelta)) (*ChatResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	var fn scriptStepFn
	if m.idx < len(m.steps) {
		fn = m.steps[m.idx]
		m.idx++
	}
	m.mu.Unlock()

	if fn == nil {
		return &ChatResponse{Content: "done", FinishReason: "stop"}, nil
	}
	resp, err := fn(ctx, req)
	if err != nil {
		return nil, err
	}
	if onDelta != nil && resp.Content != "" {
		onDelta(StreamDelta{Content: resp.Content, FinishReason: resp.FinishReason})
	}
	return resp, nil
}

func (m *mockLLMClient) TestConnection(ctx context.Context) (*ConnectionTestResult, error) {
	return &ConnectionTestResult{OK: true, ToolCallingSupported: true, Model: "mock-model"}, nil
}

func (m *mockLLMClient) Requests() []ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ChatRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

type mockTask struct {
	doneCh chan hub.TaskResult
}

func (t *mockTask) Done() <-chan hub.TaskResult {
	return t.doneCh
}

func (t *mockTask) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-t.doneCh:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

type execBehavior struct {
	chunks []string
	result hub.TaskResult
	delay  time.Duration
	block  bool // wait until CancelCommand or ctx
}

type dispatchedRecord struct {
	NodeID string
	Req    protocol.ExecReqPayload
}

type mockDispatcher struct {
	mu         sync.Mutex
	nodeStates map[string]hub.NodeState
	handlerFn  func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior
	dispatched []dispatchedRecord
	canceled   []string
	active     map[string]chan struct{}
}

func newMockDispatcher() *mockDispatcher {
	return &mockDispatcher{
		nodeStates: make(map[string]hub.NodeState),
		active:     make(map[string]chan struct{}),
	}
}

func (d *mockDispatcher) SetNodeOnline(nodeID string, relayID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	mode := protocol.ConnectModeDirect
	if relayID != "" {
		mode = protocol.ConnectModeRelay
	}
	d.nodeStates[nodeID] = hub.NodeState{
		NodeID:         nodeID,
		Status:         store.NodeStatusOnline,
		ConnectMode:    mode,
		ViaRelayNodeID: relayID,
		Connected:      true,
	}
}

func (d *mockDispatcher) SetNodeStatus(nodeID string, status store.NodeStatus) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.nodeStates[nodeID]
	st.NodeID = nodeID
	st.Status = status
	st.Connected = status == store.NodeStatusOnline
	d.nodeStates[nodeID] = st
}

func (d *mockDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (DispatchedTask, error) {
	d.mu.Lock()
	d.dispatched = append(d.dispatched, dispatchedRecord{NodeID: nodeID, Req: req})
	cancelCh := make(chan struct{})
	d.active[req.TaskID] = cancelCh
	fn := d.handlerFn
	d.mu.Unlock()

	doneCh := make(chan hub.TaskResult, 1)
	task := &mockTask{doneCh: doneCh}

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.active, req.TaskID)
			d.mu.Unlock()
		}()

		var beh execBehavior
		if fn != nil {
			beh = fn(ctx, nodeID, req, handler)
		} else {
			beh = execBehavior{
				chunks: []string{"ok\n"},
				result: hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, ExitCode: 0, Status: string(protocol.ExecStatusCompleted), DurationMS: 5},
			}
		}

		if beh.block {
			select {
			case <-cancelCh:
				doneCh <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, ExitCode: -1, Status: string(protocol.ExecStatusCanceled)}
				return
			case <-ctx.Done():
				return
			}
		}

		if beh.delay > 0 {
			select {
			case <-time.After(beh.delay):
			case <-cancelCh:
				doneCh <- hub.TaskResult{TaskID: req.TaskID, NodeID: nodeID, ExitCode: -1, Status: string(protocol.ExecStatusCanceled)}
				return
			case <-ctx.Done():
				return
			}
		}

		for i, ch := range beh.chunks {
			if handler.OnStream != nil {
				handler.OnStream(protocol.ExecStreamPayload{
					TaskID: req.TaskID,
					Seq:    int64(i + 1),
					Stream: protocol.StreamStdout,
					Chunk:  ch,
				})
			}
		}

		res := beh.result
		if res.TaskID == "" {
			res.TaskID = req.TaskID
		}
		if res.NodeID == "" {
			res.NodeID = nodeID
		}
		if res.Status == "" {
			res.Status = string(protocol.ExecStatusCompleted)
		}
		doneCh <- res
		if handler.OnDone != nil {
			handler.OnDone(res)
		}
	}()

	return task, nil
}

func (d *mockDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	d.mu.Lock()
	d.canceled = append(d.canceled, taskID)
	ch, ok := d.active[taskID]
	if ok {
		delete(d.active, taskID)
	}
	d.mu.Unlock()
	if ok {
		close(ch)
	}
	return nil
}

func (d *mockDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.nodeStates[nodeID]
	return st, ok
}

func (d *mockDispatcher) Dispatched() []dispatchedRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]dispatchedRecord, len(d.dispatched))
	copy(out, d.dispatched)
	return out
}

func (d *mockDispatcher) Canceled() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.canceled))
	copy(out, d.canceled)
	return out
}

type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{cur: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

// sqliteTestSem bounds the number of simultaneously open modernc.org/sqlite
// databases across parallel tests in this package to prevent Windows Go -race
// ThreadSanitizer VirtualAlloc shadow-region exhaustion under high GOMAXPROCS.
var sqliteTestSem = make(chan struct{}, 2)

func setupTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	sqliteTestSem <- struct{}{}
	dbPath := filepath.Join(t.TempDir(), "apis-ai-test.db")
	st, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		<-sqliteTestSem
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
		<-sqliteTestSem
	})
	return st
}

func toolCallJSON(id, nodeID, cmd, reason string) ToolCall {
	raw, _ := json.Marshal(ExecuteCommandArgs{
		NodeID:  nodeID,
		Command: cmd,
		Reason:  reason,
	})
	return ToolCall{
		ID:   id,
		Type: "function",
		Function: FunctionCall{
			Name:      ExecuteCommandToolName,
			Arguments: string(raw),
		},
	}
}

func seedBasicTopology(t *testing.T, st *store.SQLiteStore, disp *mockDispatcher) (sessionID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyGlobalContext,
		ValueJSON: `"优先使用中文回复，数据库节点禁止直接杀进程"`,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("set global context: %v", err)
	}

	relayID := "node_gw"
	nodes := []*store.Node{
		{
			ID:              "node_gw",
			Name:            "gw-01",
			SecretHash:      "hash_gw",
			Status:          store.NodeStatusOnline,
			ConnectMode:     protocol.ConnectModeDirect,
			RelayListenAddr: "10.0.0.5:9443",
			InternalIP:      "10.0.0.5",
			CreatedAt:       now,
		},
		{
			ID:          "node_app",
			Name:        "app-01",
			SecretHash:  "hash_app",
			Status:      store.NodeStatusOnline,
			ConnectMode: protocol.ConnectModeDirect,
			InternalIP:  "10.0.0.10",
			OSInfo:      "Ubuntu 24.04",
			TagsJSON:    `["web","prod"]`,
			NodeContext: "应用日志在 /var/log/nginx/error.log",
			CreatedAt:   now,
		},
		{
			ID:             "node_db",
			Name:           "db-01",
			SecretHash:     "hash_db",
			Status:         store.NodeStatusOnline,
			ConnectMode:    protocol.ConnectModeRelay,
			ViaRelayNodeID: &relayID,
			InternalIP:     "10.0.1.20",
			OSInfo:         "Debian 12",
			TagsJSON:       `["db"]`,
			NodeContext:    "核心 PostgreSQL 16 实例，严禁直接 kill",
			CreatedAt:      now,
		},
		{
			ID:          "node_offline",
			Name:        "cache-01",
			SecretHash:  "hash_off",
			Status:      store.NodeStatusOffline,
			ConnectMode: protocol.ConnectModeDirect,
			InternalIP:  "10.0.0.30",
			CreatedAt:   now,
		},
	}
	for _, n := range nodes {
		if err := st.Nodes().Create(ctx, n); err != nil {
			t.Fatalf("create node %s: %v", n.ID, err)
		}
	}

	disp.SetNodeOnline("node_app", "")
	disp.SetNodeOnline("node_db", "node_gw")
	disp.SetNodeStatus("node_offline", store.NodeStatusOffline)

	sessionID = "sess_main"
	if err := st.Sessions().Create(ctx, &store.Session{
		ID:        sessionID,
		Title:     "应用连不上数据库排查",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := st.Sessions().ReplaceNodes(ctx, sessionID, []*store.SessionNode{
		{SessionID: sessionID, NodeID: "node_app", ColorToken: "blue", AddedAt: now},
		{SessionID: sessionID, NodeID: "node_db", ColorToken: "purple", AddedAt: now},
	}); err != nil {
		t.Fatalf("bind session nodes: %v", err)
	}
	return sessionID
}

// --- E2E Acceptance Test ---

func TestE2E_FullLifecycle_L1_L2_AutoModeL3_StepLimit(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)
	clock := newFakeClock(time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC))

	// Configure encrypted LLMProvider so resolveLLMClient exercises AES-256-GCM decryption.
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	enc, err := store.NewEncryptor(masterKey)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	encKey, err := enc.Encrypt("sk-e2e-test")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if err := st.LLMProviders().Create(context.Background(), &store.LLMProvider{
		ID:              "prov_1",
		Name:            "MockProvider",
		BaseURL:         "https://example.invalid/v1",
		APIKeyEncrypted: encKey,
		ModelID:         "mock-v1",
		Temperature:     0.1,
		MaxToolSteps:    15,
		IsDefault:       true,
	}); err != nil {
		t.Fatalf("create provider: %v", err)
	}

	// Disable Layer 2 LLM review in this scripted E2E lifecycle test so we can
	// deterministically verify: (1) smart_readonly blocks mutating L2 without
	// consuming scripted main-LLM turns, (2) smart_ops Layer 1B fast-path auto-approves
	// `systemctl reload nginx`, and (3) L3 red-line commands remain strictly blocked.
	if err := st.Settings().Set(context.Background(), &store.Setting{
		Key:       store.SettingKeyAutoReview,
		ValueJSON: `{"enabled":false}`,
		UpdatedAt: clock.Now(),
	}); err != nil {
		t.Fatalf("disable auto_review for scripted e2e: %v", err)
	}

	// Build a 250-line ANSI log output for Step 1 to verify dual-path truncation end-to-end.
	var ansi250 strings.Builder
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&ansi250, "\x1b[31m[log-%03d]\x1b[0m nginx worker check\n", i)
	}
	raw250 := ansi250.String()

	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		if strings.Contains(req.Command, "ps aux") {
			return execBehavior{
				chunks: []string{raw250},
				result: hub.TaskResult{ExitCode: 0, Status: string(protocol.ExecStatusCompleted), DurationMS: 12},
			}
		}
		return execBehavior{
			chunks: []string{"executed: " + req.Command + "\n"},
			result: hub.TaskResult{ExitCode: 0, Status: string(protocol.ExecStatusCompleted), DurationMS: 15},
		}
	}

	llm := &mockLLMClient{}
	// Step 1: L1 read-only command -> auto-executes.
	llm.steps = append(llm.steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
		clock.Advance(time.Second)
		return &ChatResponse{
			Content:   "先在 app-01 检查 nginx 进程（L1 只读）。",
			ToolCalls: []ToolCall{toolCallJSON("tc_1", "node_app", "ps aux | grep nginx", "检查 nginx 进程")},
		}, nil
	})
	// Step 2: L2 mutating command -> hangs for human approval.
	llm.steps = append(llm.steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
		clock.Advance(time.Second)
		return &ChatResponse{
			Content:   "尝试重启 nginx（L2 变更）。",
			ToolCalls: []ToolCall{toolCallJSON("tc_2", "node_app", "systemctl restart nginx", "重启 nginx 服务")},
		}, nil
	})
	// Step 3: After auto-mode enabled, L2 command -> auto-approved!
	llm.steps = append(llm.steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
		clock.Advance(time.Second)
		return &ChatResponse{
			Content:   "重载 nginx 配置（全自动模式下应直接放行 L2）。",
			ToolCalls: []ToolCall{toolCallJSON("tc_3", "node_app", "systemctl reload nginx", "重载 nginx")},
		}, nil
	})
	// Step 4: Even in auto-mode, L3 red-line command -> MUST STILL BE BLOCKED!
	llm.steps = append(llm.steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
		clock.Advance(time.Second)
		return &ChatResponse{
			Content:   "危险操作测试（L3 红线）。",
			ToolCalls: []ToolCall{toolCallJSON("tc_4", "node_db", "rm -rf /etc", "清理配置")},
		}, nil
	})
	// Steps 5..15: L1 commands until hitting the 15-step circuit breaker.
	for step := 5; step <= 15; step++ {
		s := step
		llm.steps = append(llm.steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
			clock.Advance(time.Second)
			return &ChatResponse{
				ToolCalls: []ToolCall{toolCallJSON(fmt.Sprintf("tc_%d", s), "node_app", "uptime", fmt.Sprintf("第 %d 步检查负载", s))},
			}, nil
		})
	}
	// Step 16 (reached only if ContinueTurn is called, or SummarizeTurn handles summary).
	llm.steps = append(llm.steps, func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
		clock.Advance(time.Second)
		return &ChatResponse{
			Content: "最终总结：已完成根因定位与处理。",
		}, nil
	})

	var (
		eventsMu sync.Mutex
		events   []Event
	)
	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		MasterKey:  masterKey,
		ClientFactory: func(ctx context.Context, p *store.LLMProvider) (LLMClient, error) {
			return llm, nil
		},
		Now: clock.Now,
		EventSink: func(ev Event) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}
	defer orch.Close()

	// Drive human approvals concurrently while RunTurn executes.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type runOutcome struct {
		res *RunResult
		err error
	}
	runDone := make(chan runOutcome, 1)
	approvalCh := make(chan PendingApproval, 8)

	go func() {
		res, runErr := orch.RunTurn(ctx, sessionID, "app-01 报错连不上 db-01，帮我排查", RunOptions{
			EventSink: func(ev Event) {
				if ev.Type == EventApprovalRequired && ev.Approval != nil {
					approvalCh <- *ev.Approval
				}
			},
		})
		runDone <- runOutcome{res: res, err: runErr}
	}()

	// 1) Wait for Step 2 L2 approval (`systemctl restart nginx`).
	var l2Pending PendingApproval
	select {
	case l2Pending = <-approvalCh:
	case out := <-runDone:
		t.Fatalf("RunTurn finished early before L2 approval: res=%+v err=%v", out.res, out.err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for L2 approval")
	}
	if l2Pending.RiskLevel != guard.RiskLevelL2 || l2Pending.Command != "systemctl restart nginx" {
		t.Fatalf("unexpected L2 pending approval: %+v", l2Pending)
	}

	// 1a) Enabling default smart_readonly while `systemctl restart nginx` is pending
	//     MUST NOT auto-approve a mutating L2 command (auto_review disabled -> static guard block).
	if _, err := orch.EnableAutoMode(ctx, sessionID, 15*time.Minute); err != nil {
		t.Fatalf("EnableAutoMode (smart_readonly) failed: %v", err)
	}
	var refreshedPending PendingApproval
	select {
	case refreshedPending = <-approvalCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for refreshed approval_required under smart_readonly")
	}
	if !refreshedPending.AutoApproveBlocked ||
		refreshedPending.AutoApproveBlockCode != guard.BlockCodeNotInStaticAllowlist ||
		refreshedPending.ReviewSource != ReviewSourceStaticGuard {
		t.Fatalf("expected static_guard smart_readonly block metadata, got %+v", refreshedPending)
	}

	// Manually approve Step 2 (`systemctl restart nginx`), then switch to smart_ops
	// so Step 3 (`systemctl reload nginx`) passes via Layer 1B TriggerAutoMode.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID: l2Pending.TaskID,
		Action: ApprovalActionApprove,
	}); err != nil {
		t.Fatalf("SubmitApproval L2 failed: %v", err)
	}
	if _, level, _, err := orch.EnableAutoModeWithLevel(ctx, sessionID, 15*time.Minute, store.AutoModeLevelSmartOps); err != nil || level != store.AutoModeLevelSmartOps {
		t.Fatalf("EnableAutoModeWithLevel(smart_ops) failed: level=%q err=%v", level, err)
	}

	// 2) Step 3 L2 (`systemctl reload nginx`) MUST pass automatically without emitting approval_required.
	//    The next approval_required MUST be Step 4 L3 (`rm -rf /etc`)!
	var l3Pending PendingApproval
	select {
	case l3Pending = <-approvalCh:
	case out := <-runDone:
		t.Fatalf("RunTurn finished early before L3 approval: res=%+v err=%v", out.res, out.err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for L3 approval")
	}
	if l3Pending.RiskLevel != guard.RiskLevelL3 || l3Pending.Command != "rm -rf /etc" {
		t.Fatalf("expected L3 rm -rf /etc blocked even in auto-mode, got %+v", l3Pending)
	}

	// Verify L3 CANNOT be approved without ConfirmHighRisk=true.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID: l3Pending.TaskID,
		Action: ApprovalActionApprove,
	}); !errors.Is(err, ErrL3ConfirmationRequired) {
		t.Fatalf("expected ErrL3ConfirmationRequired, got %v", err)
	}
	// Still pending after rejected attempt.
	if pending := orch.ListPendingApprovals(sessionID); len(pending) != 1 || pending[0].TaskID != l3Pending.TaskID {
		t.Fatalf("expected L3 to remain pending, got %+v", pending)
	}

	// Approve L3 with explicit high-risk confirmation.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID:          l3Pending.TaskID,
		Action:          ApprovalActionApprove,
		ConfirmHighRisk: true,
	}); err != nil {
		t.Fatalf("SubmitApproval L3 with ConfirmHighRisk failed: %v", err)
	}

	// 3) Wait for 15-step circuit breaker pause.
	var finalOut runOutcome
	select {
	case finalOut = <-runDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for 15-step pause")
	}
	if finalOut.err != nil {
		t.Fatalf("RunTurn error: %v", finalOut.err)
	}
	if finalOut.res == nil || finalOut.res.Status != RunStatusPausedStepLimit || finalOut.res.StepsUsed != 15 {
		t.Fatalf("expected paused_step_limit at 15 steps, got %+v", finalOut.res)
	}

	// Verify Context Injection in Step 1 request.
	reqs := llm.Requests()
	if len(reqs) != 15 {
		t.Fatalf("expected 15 LLM requests, got %d", len(reqs))
	}
	sysMsg := reqs[0].Messages[0].Content
	for _, want := range []string{
		"优先使用中文回复，数据库节点禁止直接杀进程",
		"node_app",
		"app-01",
		"应用日志在 /var/log/nginx/error.log",
		"node_db",
		"db-01",
		"核心 PostgreSQL 16 实例，严禁直接 kill",
		"node_gw",
	} {
		if !strings.Contains(sysMsg, want) {
			t.Fatalf("System Prompt missing %q:\n%s", want, sysMsg)
		}
	}

	// Verify Step 2 LLM request received sanitized & 80/80 truncated output from Step 1.
	step2ToolOutput := ""
	for _, m := range reqs[1].Messages {
		if m.Role == "tool" && m.ToolCallID == "tc_1" {
			step2ToolOutput = m.Content
			break
		}
	}
	if strings.Contains(step2ToolOutput, "\x1b") {
		t.Fatalf("LLM tool feedback still contained ANSI escapes: %q", step2ToolOutput)
	}
	if !strings.Contains(step2ToolOutput, "[... 已省略中间 90 行日志，完整输出已展示给用户 ...]") {
		t.Fatalf("LLM tool feedback missing 80/80 omission marker: %q", step2ToolOutput)
	}

	// Verify Audit DB records: Step 1 kept raw ANSI 250 lines; Step 3 recorded TriggerAutoMode; Step 4 recorded RiskLevelL3.
	execs, err := st.CommandExecutions().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListBySession executions: %v", err)
	}
	if len(execs) != 15 {
		t.Fatalf("expected 15 CommandExecution audit records, got %d", len(execs))
	}
	if execs[0].TriggerType != store.TriggerL1Auto || execs[0].OutputText != raw250 {
		t.Fatalf("Step 1 audit record mismatch: trigger=%s outputLen=%d wantLen=%d", execs[0].TriggerType, len(execs[0].OutputText), len(raw250))
	}
	if execs[1].TriggerType != store.TriggerApproved || execs[1].RiskLevel != store.RiskLevelL2 {
		t.Fatalf("Step 2 audit record mismatch: %+v", execs[1])
	}
	if execs[2].TriggerType != store.TriggerAutoMode || execs[2].RiskLevel != store.RiskLevelL2 || execs[2].FinalCommand != "systemctl reload nginx" {
		t.Fatalf("Step 3 auto_mode L2 audit record mismatch: %+v", execs[2])
	}
	if execs[3].TriggerType != store.TriggerApproved || execs[3].RiskLevel != store.RiskLevelL3 || execs[3].FinalCommand != "rm -rf /etc" {
		t.Fatalf("Step 4 L3 audit record mismatch: %+v", execs[3])
	}

	// Verify SummarizeTurn works after hitting the 15-step circuit breaker.
	sumRes, err := orch.SummarizeTurn(ctx, sessionID, RunOptions{})
	if err != nil {
		t.Fatalf("SummarizeTurn failed: %v", err)
	}
	if sumRes.Status != RunStatusCompleted || sumRes.FinalContent != "最终总结：已完成根因定位与处理。" {
		t.Fatalf("unexpected SummarizeTurn result: %+v", sumRes)
	}

	// Verify EventStepLimitReached was emitted.
	eventsMu.Lock()
	hasStepLimit := slices.ContainsFunc(events, func(e Event) bool { return e.Type == EventStepLimitReached })
	eventsMu.Unlock()
	if !hasStepLimit {
		t.Fatalf("expected EventStepLimitReached event")
	}
}

func TestOrchestrator_ConcurrentMultiNodeAndOfflineFastFail(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	// Bind the offline node too so all 3 are in session scope.
	now := time.Now().UTC()
	if err := st.Sessions().AddNode(context.Background(), &store.SessionNode{
		SessionID:  sessionID,
		NodeID:     "node_offline",
		ColorToken: "slate",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("AddNode failed: %v", err)
	}

	// Barrier verifies app-01 and db-01 execute truly concurrently!
	var arrived atomic.Int32
	bothStarted := make(chan struct{})
	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		if arrived.Add(1) == 2 {
			close(bothStarted)
		}
		select {
		case <-bothStarted:
		case <-time.After(3 * time.Second):
			return execBehavior{
				result: hub.TaskResult{ExitCode: 1, Status: string(protocol.ExecStatusError), ErrorMsg: "did not run concurrently"},
			}
		}
		return execBehavior{
			chunks: []string{"host=" + nodeID + "\n"},
			result: hub.TaskResult{ExitCode: 0, Status: string(protocol.ExecStatusCompleted)},
		}
	}

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					Content: "并发检查三台节点",
					ToolCalls: []ToolCall{
						toolCallJSON("c1", "node_app", "uname -a", "查应用机内核"),
						toolCallJSON("c2", "node_db", "df -h", "查数据库磁盘"),
						toolCallJSON("c3", "node_offline", "uptime", "查缓存机负载"),
					},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "已汇总并发结果。"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	res, err := orch.RunTurn(context.Background(), sessionID, "联查三台机器", RunOptions{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Status != RunStatusCompleted || res.StepsUsed != 1 {
		t.Fatalf("unexpected RunResult: %+v", res)
	}

	reqs := llm.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	toolResults := map[string]string{}
	for _, m := range reqs[1].Messages {
		if m.Role == "tool" {
			toolResults[m.ToolCallID] = m.Content
		}
	}
	if !strings.Contains(toolResults["c1"], "host=node_app") || !strings.Contains(toolResults["c2"], "host=node_db") {
		t.Fatalf("concurrent outputs missing: %+v", toolResults)
	}
	if !strings.Contains(toolResults["c3"], "离线") {
		t.Fatalf("expected offline node fast-fail message, got %q", toolResults["c3"])
	}
}

func TestOrchestrator_L2Modify_RejectWithReason_AndBatchSkipL3(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			// Round 1: emits 1 L2 (will modify), 1 L2 (will reject), 1 L3 (will batch-approve skip then confirm).
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{
						toolCallJSON("c_mod", "node_app", "systemctl restart nginx", "重启 nginx"),
						toolCallJSON("c_rej", "node_db", "systemctl restart postgresql", "重启数据库"),
						toolCallJSON("c_l3", "node_app", "reboot", "重启机器"),
					},
				}, nil
			},
			// Round 2: LLM receives modification notice, rejection reason, and L3 output.
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "已按人工修改和拒绝理由完成处理。"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	approvalCh := make(chan PendingApproval, 4)
	doneCh := make(chan error, 1)
	go func() {
		_, runErr := orch.RunTurn(ctx, sessionID, "处理服务异常", RunOptions{
			EventSink: func(ev Event) {
				if ev.Type == EventApprovalRequired && ev.Approval != nil {
					approvalCh <- *ev.Approval
				}
			},
		})
		doneCh <- runErr
	}()

	pendingByTC := map[string]PendingApproval{}
	for len(pendingByTC) < 3 {
		select {
		case p := <-approvalCh:
			pendingByTC[p.ToolCallID] = p
		case err := <-doneCh:
			t.Fatalf("RunTurn exited unexpectedly: %v", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for 3 approvals")
		}
	}

	// Modifying an L2 command into an L3 command without ConfirmHighRisk must be rejected.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID:          pendingByTC["c_mod"].TaskID,
		Action:          ApprovalActionModify,
		ModifiedCommand: "rm -rf /",
	}); !errors.Is(err, ErrL3ConfirmationRequired) {
		t.Fatalf("expected ErrL3ConfirmationRequired when modifying to L3, got %v", err)
	}

	// Valid modify: restart -> reload.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID:          pendingByTC["c_mod"].TaskID,
		Action:          ApprovalActionModify,
		ModifiedCommand: "systemctl reload nginx",
	}); err != nil {
		t.Fatalf("SubmitApproval modify failed: %v", err)
	}

	// Reject c_rej with reason.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID:       pendingByTC["c_rej"].TaskID,
		Action:       ApprovalActionReject,
		RejectReason: "别重启数据库，先改用 reload",
	}); err != nil {
		t.Fatalf("SubmitApproval reject failed: %v", err)
	}

	// Batch approve remaining pending items: must skip L3!
	applied, skippedL3, err := orch.SubmitBatchApproval(ctx, sessionID, ApprovalActionApprove, "")
	if err != nil {
		t.Fatalf("SubmitBatchApproval failed: %v", err)
	}
	if len(applied) != 0 || len(skippedL3) != 1 || skippedL3[0] != pendingByTC["c_l3"].TaskID {
		t.Fatalf("expected batch approve to skip L3 %s, got applied=%v skipped=%v", pendingByTC["c_l3"].TaskID, applied, skippedL3)
	}

	// Confirm L3 individually.
	if err := orch.SubmitApproval(ctx, ApprovalDecision{
		TaskID:          pendingByTC["c_l3"].TaskID,
		Action:          ApprovalActionApprove,
		ConfirmHighRisk: true,
	}); err != nil {
		t.Fatalf("SubmitApproval L3 failed: %v", err)
	}

	if err := <-doneCh; err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}

	// Verify LLM round 2 received modification note + reject reason.
	reqs := llm.Requests()
	toolMsgs := map[string]string{}
	for _, m := range reqs[1].Messages {
		if m.Role == "tool" {
			toolMsgs[m.ToolCallID] = m.Content
		}
	}
	if !strings.Contains(toolMsgs["c_mod"], "systemctl reload nginx") || !strings.Contains(toolMsgs["c_mod"], "修改") {
		t.Fatalf("expected modified command notice in c_mod tool msg, got %q", toolMsgs["c_mod"])
	}
	if !strings.Contains(toolMsgs["c_rej"], "别重启数据库，先改用 reload") {
		t.Fatalf("expected reject reason in c_rej tool msg, got %q", toolMsgs["c_rej"])
	}

	// Verify audit rows.
	execs, err := st.CommandExecutions().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	byID := map[string]*store.CommandExecution{}
	for _, e := range execs {
		byID[e.ID] = e
	}
	modExec := byID[pendingByTC["c_mod"].TaskID]
	if modExec.TriggerType != store.TriggerModified || modExec.OriginalCommand != "systemctl restart nginx" || modExec.FinalCommand != "systemctl reload nginx" {
		t.Fatalf("unexpected modified execution record: %+v", modExec)
	}
	rejExec := byID[pendingByTC["c_rej"].TaskID]
	if rejExec.TriggerType != store.TriggerRejected || rejExec.Status != "rejected" || rejExec.RejectReason != "别重启数据库，先改用 reload" {
		t.Fatalf("unexpected rejected execution record: %+v", rejExec)
	}
}

func TestOrchestrator_AutoModeSessionIsolationAndExpiry(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionA := seedBasicTopology(t, st, disp)

	// Create Session B scoped to the same node_app.
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	sessionB := "sess_isolated"
	if err := st.Sessions().Create(context.Background(), &store.Session{
		ID:        sessionB,
		Title:     "隔离会话 B",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create sessionB: %v", err)
	}
	if err := st.Sessions().AddNode(context.Background(), &store.SessionNode{
		SessionID:  sessionB,
		NodeID:     "node_app",
		ColorToken: "blue",
		AddedAt:    now,
	}); err != nil {
		t.Fatalf("bind node to sessionB: %v", err)
	}

	clock := newFakeClock(now)
	var expiredEvents atomic.Int32

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			// Turn 1 (Session B): L2 must still require approval even though Session A has auto-mode.
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{ToolCalls: []ToolCall{toolCallJSON("b1", "node_app", "systemctl restart nginx", "B test")}}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "B done"}, nil
			},
			// Turn 2 (Session A after clock expires): L2 must now require approval again!
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{ToolCalls: []ToolCall{toolCallJSON("a1", "node_app", "systemctl restart nginx", "A expired test")}}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "A done"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llm,
		Now:        clock.Now,
		EventSink: func(ev Event) {
			if ev.Type == EventAutoModeExpired {
				expiredEvents.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Enable auto-mode ONLY on Session A for 15 minutes.
	if _, err := orch.EnableAutoMode(ctx, sessionA, 15*time.Minute); err != nil {
		t.Fatalf("EnableAutoMode: %v", err)
	}

	// Run Session B: L2 must trigger approval_required!
	approveFromSink := func(sessID string) {
		approvalCh := make(chan PendingApproval, 1)
		errCh := make(chan error, 1)
		go func() {
			_, runErr := orch.RunTurn(ctx, sessID, "restart nginx", RunOptions{
				EventSink: func(ev Event) {
					if ev.Type == EventApprovalRequired && ev.Approval != nil {
						approvalCh <- *ev.Approval
					}
				},
			})
			errCh <- runErr
		}()

		select {
		case p := <-approvalCh:
			if err := orch.SubmitApproval(ctx, ApprovalDecision{TaskID: p.TaskID, Action: ApprovalActionApprove}); err != nil {
				t.Fatalf("SubmitApproval: %v", err)
			}
		case runErr := <-errCh:
			t.Fatalf("expected approval_required for %s, but RunTurn finished with err=%v", sessID, runErr)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for approval in %s", sessID)
		}

		if runErr := <-errCh; runErr != nil {
			t.Fatalf("RunTurn %s failed: %v", sessID, runErr)
		}
	}

	approveFromSink(sessionB)

	// Advance fake clock 16 minutes -> Session A auto-mode expires.
	clock.Advance(16 * time.Minute)
	approveFromSink(sessionA)

	if expiredEvents.Load() != 1 {
		t.Fatalf("expected 1 EventAutoModeExpired, got %d", expiredEvents.Load())
	}
	sessARec, err := st.Sessions().GetByID(ctx, sessionA)
	if err != nil {
		t.Fatalf("GetByID sessionA: %v", err)
	}
	if sessARec.AutoModeUntil != nil {
		t.Fatalf("expected AutoModeUntil cleared after expiry, got %v", sessARec.AutoModeUntil)
	}
}

func TestOrchestrator_OneClickAbort_AndConnectionLost(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	// Part 1: One-click Abort while a command is running on Hub.
	startedCh := make(chan string, 1)
	disp.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		select {
		case startedCh <- req.TaskID:
		default:
		}
		return execBehavior{block: true}
	}

	llmAbort := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{toolCallJSON("tc_hang", "node_app", "ping -c 100 127.0.0.1", "长时间测试")},
				}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		LLMClient:  llmAbort,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type out struct {
		res *RunResult
		err error
	}
	outCh := make(chan out, 1)
	go func() {
		r, e := orch.RunTurn(ctx, sessionID, "ping test", RunOptions{})
		outCh <- out{res: r, err: e}
	}()

	var runningTaskID string
	select {
	case runningTaskID = <-startedCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for task dispatch")
	}

	if err := orch.AbortSession(ctx, sessionID); err != nil {
		t.Fatalf("AbortSession failed: %v", err)
	}

	res := <-outCh
	if !errors.Is(res.err, ErrAborted) || res.res == nil || res.res.Status != RunStatusAborted {
		t.Fatalf("expected ErrAborted & RunStatusAborted, got res=%+v err=%v", res.res, res.err)
	}
	if !slices.Contains(disp.Canceled(), runningTaskID) {
		t.Fatalf("expected CancelCommand called for %s, got %v", runningTaskID, disp.Canceled())
	}

	// Part 2: CONNECTION_LOST warning injected into LLM context.
	disp2 := newMockDispatcher()
	disp2.SetNodeOnline("node_app", "")
	disp2.handlerFn = func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) execBehavior {
		return execBehavior{
			result: hub.TaskResult{
				ExitCode: -1,
				Status:   protocol.TaskStatusConnectionLost,
				ErrorMsg: hub.ConnectionLostWarning,
			},
		}
	}

	llmLost := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{toolCallJSON("tc_lost", "node_app", "df -h", "查磁盘")},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "节点已断联。"}, nil
			},
		},
	}

	orch2, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp2,
		Guard:      guard.NewDefault(),
		LLMClient:  llmLost,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator2: %v", err)
	}
	defer orch2.Close()

	if _, err := orch2.RunTurn(ctx, sessionID, "check disk", RunOptions{}); err != nil {
		t.Fatalf("RunTurn connection lost failed: %v", err)
	}
	reqs2 := llmLost.Requests()
	if len(reqs2) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs2))
	}
	foundWarning := false
	for _, m := range reqs2[1].Messages {
		if m.Role == "tool" && strings.Contains(m.Content, hub.ConnectionLostWarning) {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected ConnectionLostWarning in LLM tool message")
	}
}

type customGuardMock struct{}

func (customGuardMock) Evaluate(command string) guard.Result {
	if strings.HasPrefix(command, "custom-ro") {
		return guard.Result{Level: guard.RiskLevelL1, RuleID: guard.RuleL1CustomAllowlist}
	}
	return guard.Result{Level: guard.RiskLevelL3, RuleID: guard.RuleL3SystemPower, Reason: "blocked by mock"}
}

func TestOrchestrator_DecoupledGuardInterface(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	llm := &mockLLMClient{
		steps: []scriptStepFn{
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{
					ToolCalls: []ToolCall{toolCallJSON("tc_custom", "node_app", "custom-ro --status", "自定义只读")},
				}, nil
			},
			func(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
				return &ChatResponse{Content: "ok"}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      customGuardMock{},
		LLMClient:  llm,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	res, err := orch.RunTurn(context.Background(), sessionID, "run custom ro", RunOptions{})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Status != RunStatusCompleted || len(disp.Dispatched()) != 1 {
		t.Fatalf("expected custom L1 command to auto-dispatch, got res=%+v dispatched=%d", res, len(disp.Dispatched()))
	}
}

// --- Phase 4 Unified Multi-Protocol Orchestrator Tests ---

type unifiedStepFn func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error)

type mockUnifiedLLMClient struct {
	mu       sync.Mutex
	requests []wire.ChatRequest
	steps    []unifiedStepFn
	idx      int
}

func (m *mockUnifiedLLMClient) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	var fn unifiedStepFn
	if m.idx < len(m.steps) {
		fn = m.steps[m.idx]
		m.idx++
	}
	m.mu.Unlock()
	if fn == nil {
		return &wire.ChatResponse{
			Model:      req.Model,
			StopReason: wire.StopReasonStop,
			Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "done"}},
		}, nil
	}
	return fn(ctx, req, onEvent)
}

func (m *mockUnifiedLLMClient) TestConnection(_ context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true, ToolCallingSupported: true, Model: "mock-unified"}, nil
}

func (m *mockUnifiedLLMClient) Requests() []wire.ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]wire.ChatRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

type funcProviderBuilder func(provider *store.LLMProvider) (wire.LLMClient, error)

func (f funcProviderBuilder) BuildFromProvider(provider *store.LLMProvider) (wire.LLMClient, error) {
	return f(provider)
}

func TestOrchestrator_UnifiedMultiTurn_DualWriteAndSameOriginReplay(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	ctx := context.Background()
	geminiProv := &store.LLMProvider{
		ID:              "llm_gemini_1",
		Name:            "Gemini Pro",
		ProviderType:    store.ProviderTypeGemini,
		WireAPI:         store.WireAPIGeminiGenerate,
		AuthType:        store.AuthTypeAPIKey,
		BaseURL:         "https://generativelanguage.googleapis.com/v1beta",
		APIKeyEncrypted: "v1:fake-encrypted-payload",
		ModelID:         "gemini-2.5-pro",
		Temperature:     0.2,
		MaxToolSteps:    10,
		ExtraConfigJSON: `{"thinking_level":"medium","max_tokens":4096}`,
		IsDefault:       true,
	}
	if err := st.LLMProviders().Create(ctx, geminiProv); err != nil {
		t.Fatalf("create gemini provider: %v", err)
	}

	sess, err := st.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	sess.LLMProviderID = &geminiProv.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("bind provider to session: %v", err)
	}

	const (
		wantThinkSig   = "dGhpbmtfc2lnXzE="
		wantTextSig    = "dGV4dF9zaWdfMQ=="
		wantThoughtSig = "dGhvdWdodF9zaWdfMQ=="
		wantThinkText  = "Checking uptime on node_app before drawing conclusions."
	)

	toolArgs := `{"node_id":"node_app","command":"uptime","reason":"检查节点负载"}`
	unifiedMock := &mockUnifiedLLMClient{
		steps: []unifiedStepFn{
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if onEvent != nil {
					onEvent(wire.StreamEvent{Type: wire.StreamEventThinkingDelta, ThinkDelta: wantThinkText})
					onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: "正在检查负载..."})
					onEvent(wire.StreamEvent{Type: wire.StreamEventToolCallStart, BlockIndex: 2, ToolCallID: "call_gem_1", ToolName: ExecuteCommandToolName})
					onEvent(wire.StreamEvent{Type: wire.StreamEventToolCallDelta, BlockIndex: 2, ToolCallID: "call_gem_1", ToolName: ExecuteCommandToolName, ArgsDelta: toolArgs})
					onEvent(wire.StreamEvent{Type: wire.StreamEventDone, StopReason: wire.StopReasonToolUse})
				}
				return &wire.ChatResponse{
					ID:         "resp_gem_step1",
					Model:      "gemini-2.5-pro",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeThinking, Thinking: wantThinkText, ThinkingSignature: wantThinkSig},
						{Type: wire.BlockTypeText, Text: "正在检查负载...", TextSignature: wantTextSig},
						{Type: wire.BlockTypeToolCall, ToolCallID: "call_gem_1", ToolName: ExecuteCommandToolName, Arguments: toolArgs, ThoughtSignature: wantThoughtSig},
					},
					Usage: &wire.TokenUsage{
						InputTokens:      120,
						OutputTokens:     45,
						CacheReadTokens:  30,
						CacheWriteTokens: 10,
						ReasoningTokens:  25,
						TotalTokens:      165,
					},
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeGemini,
						WireAPI:      store.WireAPIGeminiGenerate,
						ModelID:      "gemini-2.5-pro",
						ResponseID:   "resp_gem_step1",
					},
				}, nil
			},
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if onEvent != nil {
					onEvent(wire.StreamEvent{Type: wire.StreamEventTextDelta, TextDelta: "节点 app-01 负载正常。"})
					onEvent(wire.StreamEvent{Type: wire.StreamEventDone, StopReason: wire.StopReasonStop})
				}
				return &wire.ChatResponse{
					ID:         "resp_gem_step2",
					Model:      "gemini-2.5-pro",
					StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "节点 app-01 负载正常。"},
					},
					Usage: &wire.TokenUsage{
						InputTokens:     200,
						OutputTokens:    20,
						CacheReadTokens: 80,
						TotalTokens:     220,
					},
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeGemini,
						WireAPI:      store.WireAPIGeminiGenerate,
						ModelID:      "gemini-2.5-pro",
						ResponseID:   "resp_gem_step2",
					},
				}, nil
			},
		},
	}

	var logBuf bytes.Buffer
	testLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		ProviderFactory: funcProviderBuilder(func(p *store.LLMProvider) (wire.LLMClient, error) {
			if p.ID != geminiProv.ID {
				return nil, fmt.Errorf("unexpected provider %s", p.ID)
			}
			return unifiedMock, nil
		}),
		Logger: testLogger,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	var events []Event
	var evMu sync.Mutex
	res, err := orch.RunTurn(ctx, sessionID, "检查 app-01 负载", RunOptions{
		EventSink: func(ev Event) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Status != RunStatusCompleted || res.FinalContent != "节点 app-01 负载正常。" {
		t.Fatalf("unexpected run result: %+v", res)
	}

	// 1. Verify SessionID & Thinking/Signature replay on Step 2.
	reqs := unifiedMock.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(reqs))
	}
	for i, r := range reqs {
		if r.SessionID != sessionID {
			t.Fatalf("req[%d].SessionID = %q, want %q", i, r.SessionID, sessionID)
		}
		if r.ThinkingLevel != wire.ThinkingLevelMedium || r.MaxTokens != 4096 {
			t.Fatalf("req[%d] missing extra config params: thinking=%q maxTokens=%d", i, r.ThinkingLevel, r.MaxTokens)
		}
	}

	// Step 2 messages must preserve same-origin ThinkingSignature, TextSignature, ThoughtSignature, and Origin.
	var foundAssistantReplay bool
	for _, m := range reqs[1].Messages {
		if m.Role != wire.RoleAssistant {
			continue
		}
		foundAssistantReplay = true
		if m.Origin == nil || m.Origin.ProviderType != store.ProviderTypeGemini || m.Origin.ModelID != "gemini-2.5-pro" {
			t.Fatalf("replayed assistant message lost origin: %+v", m.Origin)
		}
		if len(m.Blocks) != 3 {
			t.Fatalf("expected 3 replayed blocks, got %d: %+v", len(m.Blocks), m.Blocks)
		}
		if m.Blocks[0].Type != wire.BlockTypeThinking || m.Blocks[0].ThinkingSignature != wantThinkSig {
			t.Fatalf("thinking signature lost on replay: %+v", m.Blocks[0])
		}
		if m.Blocks[1].Type != wire.BlockTypeText || m.Blocks[1].TextSignature != wantTextSig {
			t.Fatalf("text signature lost on replay: %+v", m.Blocks[1])
		}
		if m.Blocks[2].Type != wire.BlockTypeToolCall || m.Blocks[2].ThoughtSignature != wantThoughtSig {
			t.Fatalf("thought signature lost on replay: %+v", m.Blocks[2])
		}
	}
	if !foundAssistantReplay {
		t.Fatalf("expected replayed assistant message in step 2 request")
	}

	// 2. Verify SQLite dual-write for both assistant and tool messages.
	dbMsgs, err := st.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	var checkedAssistDualWrite, checkedToolDualWrite bool
	for _, m := range dbMsgs {
		if m.Role == store.RoleAssistant && strings.Contains(m.Content, "正在检查负载") {
			if m.ToolCallsJSON == "" || m.ToolCallsJSON == "[]" {
				t.Fatalf("assistant legacy ToolCallsJSON not populated: %q", m.ToolCallsJSON)
			}
			var env wire.MessageBlocksEnvelope
			if err := json.Unmarshal([]byte(m.BlocksJSON), &env); err != nil {
				t.Fatalf("assistant BlocksJSON unmarshal failed: %v (%s)", err, m.BlocksJSON)
			}
			if env.Origin == nil || env.Origin.ProviderType != store.ProviderTypeGemini || len(env.Blocks) != 3 {
				t.Fatalf("unexpected assistant blocks envelope: %+v", env)
			}
			if env.Blocks[0].ThinkingSignature != wantThinkSig || env.Blocks[2].ThoughtSignature != wantThoughtSig {
				t.Fatalf("assistant BlocksJSON missing signatures: %+v", env.Blocks)
			}
			checkedAssistDualWrite = true
		}
		if m.Role == store.RoleTool {
			if !strings.Contains(m.ToolCallsJSON, "call_gem_1") {
				t.Fatalf("tool legacy ToolCallsJSON missing tool_call_id: %q", m.ToolCallsJSON)
			}
			var env wire.MessageBlocksEnvelope
			if err := json.Unmarshal([]byte(m.BlocksJSON), &env); err != nil || len(env.Blocks) != 1 {
				t.Fatalf("tool BlocksJSON invalid: err=%v raw=%q", err, m.BlocksJSON)
			}
			if env.Blocks[0].Type != wire.BlockTypeToolResult || env.Blocks[0].ToolCallID != "call_gem_1" {
				t.Fatalf("unexpected tool block: %+v", env.Blocks[0])
			}
			checkedToolDualWrite = true
		}
	}
	if !checkedAssistDualWrite || !checkedToolDualWrite {
		t.Fatalf("expected both assistant (%v) and tool (%v) dual-write records", checkedAssistDualWrite, checkedToolDualWrite)
	}

	// 3. Verify StreamEvent -> ai.Event compatibility mapping and Usage on SSE + slog.
	var sawReasoning, sawContent, sawToolDelta, sawFinish, sawUsageEvent bool
	for _, ev := range events {
		if ev.Type == EventAssistantDelta && ev.Delta != nil {
			if ev.Delta.ReasoningContent != "" {
				sawReasoning = true
			}
			if ev.Delta.Content != "" {
				sawContent = true
			}
			if len(ev.Delta.ToolCallDeltas) > 0 {
				sawToolDelta = true
			}
			if ev.Delta.FinishReason != "" {
				sawFinish = true
			}
		}
		if ev.Type == EventAssistantMessage && ev.Usage != nil && ev.Usage.CacheReadTokens == 30 && ev.Usage.ReasoningTokens == 25 {
			sawUsageEvent = true
		}
	}
	if !sawReasoning || !sawContent || !sawToolDelta || !sawFinish || !sawUsageEvent {
		t.Fatalf("missing mapped SSE fields: reasoning=%v content=%v toolDelta=%v finish=%v usage=%v",
			sawReasoning, sawContent, sawToolDelta, sawFinish, sawUsageEvent)
	}

	logOut := logBuf.String()
	if !strings.Contains(logOut, "cache_read_tokens=30") || !strings.Contains(logOut, "reasoning_tokens=25") {
		t.Fatalf("expected extended token usage in slog output, got: %s", logOut)
	}
	if strings.Contains(logOut, wantThinkText) || strings.Contains(logOut, "v1:fake-encrypted-payload") {
		t.Fatalf("slog output leaked message content or credential: %s", logOut)
	}
}

func TestOrchestrator_MidSessionProviderSwitch_StripsForeignThinkingAndSignatures(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)
	ctx := context.Background()

	geminiProv := &store.LLMProvider{
		ID:              "llm_switch_gemini",
		Name:            "Gemini",
		ProviderType:    store.ProviderTypeGemini,
		WireAPI:         store.WireAPIGeminiGenerate,
		AuthType:        store.AuthTypeAPIKey,
		BaseURL:         "https://generativelanguage.googleapis.com/v1beta",
		APIKeyEncrypted: "v1:gem-key",
		ModelID:         "gemini-2.5-pro",
		Temperature:     0.1,
		MaxToolSteps:    15,
		ExtraConfigJSON: "{}",
	}
	claudeProv := &store.LLMProvider{
		ID:              "llm_switch_claude",
		Name:            "Claude",
		ProviderType:    store.ProviderTypeClaude,
		WireAPI:         store.WireAPIAnthropicMessages,
		AuthType:        store.AuthTypeAPIKey,
		BaseURL:         "https://api.anthropic.com",
		APIKeyEncrypted: "v1:claude-key",
		ModelID:         "claude-sonnet-4-6",
		Temperature:     0.1,
		MaxToolSteps:    15,
		ExtraConfigJSON: "{}",
	}
	if err := st.LLMProviders().Create(ctx, geminiProv); err != nil {
		t.Fatalf("create gemini: %v", err)
	}
	if err := st.LLMProviders().Create(ctx, claudeProv); err != nil {
		t.Fatalf("create claude: %v", err)
	}

	sess, err := st.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	sess.LLMProviderID = &geminiProv.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("bind gemini: %v", err)
	}

	geminiClient := &mockUnifiedLLMClient{
		steps: []unifiedStepFn{
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					ID:         "gem_1",
					Model:      "gemini-2.5-pro",
					StopReason: wire.StopReasonToolUse,
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeThinking, Thinking: "gemini private thought", ThinkingSignature: "Z2VtX3NpZw=="},
						{Type: wire.BlockTypeText, Text: "检查磁盘空间", TextSignature: "Z2VtX3RleHRfc2ln"},
						{Type: wire.BlockTypeToolCall, ToolCallID: "gem:call/1", ToolName: ExecuteCommandToolName, Arguments: `{"node_id":"node_app","command":"df -h","reason":"查磁盘"}`, ThoughtSignature: "Z2VtX3Rob3VnaHRfc2ln"},
					},
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeGemini,
						WireAPI:      store.WireAPIGeminiGenerate,
						ModelID:      "gemini-2.5-pro",
					},
				}, nil
			},
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					ID:         "gem_2",
					Model:      "gemini-2.5-pro",
					StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeThinking, Thinking: "gemini final thought", ThinkingSignature: "Z2VtX2ZpbmFs"},
						{Type: wire.BlockTypeText, Text: "磁盘充足。", TextSignature: "Z2VtX2ZpbmFsX3RleHQ="},
					},
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeGemini,
						WireAPI:      store.WireAPIGeminiGenerate,
						ModelID:      "gemini-2.5-pro",
					},
				}, nil
			},
		},
	}

	claudeClient := &mockUnifiedLLMClient{
		steps: []unifiedStepFn{
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					ID:         "claude_1",
					Model:      "claude-sonnet-4-6",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Claude 接手分析完毕。"}},
					Origin: wire.MessageOrigin{
						ProviderType: store.ProviderTypeClaude,
						WireAPI:      store.WireAPIAnthropicMessages,
						ModelID:      "claude-sonnet-4-6",
					},
				}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:      st,
		Dispatcher: disp,
		Guard:      guard.NewDefault(),
		ProviderFactory: funcProviderBuilder(func(p *store.LLMProvider) (wire.LLMClient, error) {
			if p.ID == geminiProv.ID {
				return geminiClient, nil
			}
			return claudeClient, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Turn 1 on Gemini.
	if _, err := orch.RunTurn(ctx, sessionID, "查一下磁盘", RunOptions{}); err != nil {
		t.Fatalf("Turn 1 (Gemini): %v", err)
	}

	// Switch session mid-conversation to Claude.
	sess, _ = st.Sessions().GetByID(ctx, sessionID)
	sess.LLMProviderID = &claudeProv.ID
	if err := st.Sessions().Update(ctx, sess); err != nil {
		t.Fatalf("switch session provider to claude: %v", err)
	}

	// Turn 2 on Claude.
	if _, err := orch.RunTurn(ctx, sessionID, "继续分析内存情况", RunOptions{}); err != nil {
		t.Fatalf("Turn 2 (Claude): %v", err)
	}

	claudeReqs := claudeClient.Requests()
	if len(claudeReqs) != 1 {
		t.Fatalf("expected 1 Claude request, got %d", len(claudeReqs))
	}

	var toolCallIDSeen, toolResultIDSeen string
	for _, m := range claudeReqs[0].Messages {
		if m.Role == wire.RoleAssistant && m.Origin != nil {
			t.Fatalf("expected foreign origin cleared when switching to Claude, got %+v", m.Origin)
		}
		for _, b := range m.Blocks {
			if b.Type == wire.BlockTypeThinking {
				t.Fatalf("foreign thinking block leaked across provider switch: %+v", b)
			}
			if b.ThinkingSignature != "" || b.TextSignature != "" || b.ThoughtSignature != "" {
				t.Fatalf("foreign signature leaked across provider switch: %+v", b)
			}
			if b.Type == wire.BlockTypeToolCall {
				toolCallIDSeen = b.ToolCallID
			}
			if b.Type == wire.BlockTypeToolResult {
				toolResultIDSeen = b.ToolCallID
			}
		}
	}
	if toolCallIDSeen == "" || toolCallIDSeen != toolResultIDSeen {
		t.Fatalf("expected normalized matching tool_call_id/tool_result_id, got call=%q result=%q", toolCallIDSeen, toolResultIDSeen)
	}
	if strings.ContainsAny(toolCallIDSeen, ":/") {
		t.Fatalf("expected Anthropic-safe normalized tool_call_id, got %q", toolCallIDSeen)
	}
}

func TestOrchestrator_LegacyHistoryWithoutBlocksJSON_BackwardCompatible(t *testing.T) {
	t.Parallel()

	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)
	ctx := context.Background()
	base := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)

	// Seed pre-migration legacy rows where BlocksJSON is completely empty "".
	legacyToolCalls, _ := json.Marshal([]ToolCall{
		toolCallJSON("call_legacy_1", "node_app", "uptime", "老会话检查负载"),
	})
	legacyRows := []*store.Message{
		{
			ID:            "msg_leg_1",
			SessionID:     sessionID,
			Role:          store.RoleUser,
			Content:       "老会话问题：CPU 飙高",
			ToolCallsJSON: "[]",
			BlocksJSON:    "",
			CreatedAt:     base,
		},
		{
			ID:            "msg_leg_2",
			SessionID:     sessionID,
			Role:          store.RoleAssistant,
			Content:       "先检查负载",
			ToolCallsJSON: string(legacyToolCalls),
			BlocksJSON:    "",
			CreatedAt:     base.Add(time.Second),
		},
		{
			ID:            "msg_leg_3",
			SessionID:     sessionID,
			Role:          store.RoleTool,
			Content:       "load average: 8.10",
			ToolCallsJSON: marshalToolMessageMeta("call_legacy_1", ExecuteCommandToolName),
			BlocksJSON:    "",
			CreatedAt:     base.Add(2 * time.Second),
		},
		{
			ID:            "msg_leg_4",
			SessionID:     sessionID,
			Role:          store.RoleSystem,
			Content:       "— 已将节点 db-01 加入本次排障 —",
			ToolCallsJSON: "[]",
			BlocksJSON:    "",
			CreatedAt:     base.Add(3 * time.Second),
		},
	}
	for _, m := range legacyRows {
		if err := st.Messages().Create(ctx, m); err != nil {
			t.Fatalf("seed legacy message %s: %v", m.ID, err)
		}
	}

	unifiedMock := &mockUnifiedLLMClient{
		steps: []unifiedStepFn{
			func(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					Model:      "gpt-4o",
					StopReason: wire.StopReasonStop,
					Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "已基于历史记录继续分析。"}},
				}, nil
			},
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: unifiedMock,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	res, err := orch.RunTurn(ctx, sessionID, "接着看看数据库", RunOptions{})
	if err != nil {
		t.Fatalf("RunTurn on legacy session: %v", err)
	}
	if res.Status != RunStatusCompleted || res.FinalContent != "已基于历史记录继续分析。" {
		t.Fatalf("unexpected result: %+v", res)
	}

	reqs := unifiedMock.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
	msgs := reqs[0].Messages
	if len(msgs) != 5 {
		t.Fatalf("expected 5 reconstructed unified messages (4 legacy + 1 new user), got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != wire.RoleUser || msgs[0].Blocks[0].Text != "老会话问题：CPU 飙高" {
		t.Fatalf("unexpected msg[0]: %+v", msgs[0])
	}
	if msgs[1].Role != wire.RoleAssistant || len(msgs[1].Blocks) != 2 || msgs[1].Blocks[1].ToolCallID != "call_legacy_1" {
		t.Fatalf("unexpected msg[1]: %+v", msgs[1])
	}
	if msgs[2].Role != wire.RoleToolResult || msgs[2].Blocks[0].ToolCallID != "call_legacy_1" || msgs[2].Blocks[0].ToolResultText != "load average: 8.10" {
		t.Fatalf("unexpected msg[2]: %+v", msgs[2])
	}
	if msgs[3].Role != wire.RoleSystem || !strings.Contains(msgs[3].Blocks[0].Text, "db-01") {
		t.Fatalf("unexpected msg[3]: %+v", msgs[3])
	}
	if msgs[4].Role != wire.RoleUser || msgs[4].Blocks[0].Text != "接着看看数据库" {
		t.Fatalf("unexpected msg[4]: %+v", msgs[4])
	}
}

func TestOrchestrator_ReserveSessionRun_ConcurrentDoubleSubmitNoDanglingMessage(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	llmEntered := make(chan struct{})
	releaseLLM := make(chan struct{})
	client := &affinityMockClient{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			select {
			case <-llmEntered:
			default:
				close(llmEntered)
			}
			<-releaseLLM
			return &wire.ChatResponse{
				Model:      "gpt-4o",
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "reply ok"}},
			}, nil
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: client,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Launch 8 concurrent double-submit contenders: reserve -> prepare -> run.
	const contenders = 8
	var (
		wonCount    atomic.Int32
		busyCount   atomic.Int32
		wg          sync.WaitGroup
		reserveWG   sync.WaitGroup
		startCh     = make(chan struct{})
		releaseOnce sync.Once
	)
	release := func() {
		releaseOnce.Do(func() {
			close(releaseLLM)
		})
	}
	defer release()

	reserveWG.Add(contenders)
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			res, rerr := orch.ReserveSessionRun(sessionID)
			reserveWG.Done()
			if errors.Is(rerr, ErrSessionBusy) {
				busyCount.Add(1)
				return
			}
			if rerr != nil {
				t.Errorf("contender %d unexpected reserve error: %v", idx, rerr)
				return
			}
			wonCount.Add(1)
			msg, _, perr := orch.PrepareUserMessage(ctx, sessionID, fmt.Sprintf("msg-%d", idx), nil, 4, nil)
			if perr != nil {
				orch.ReleaseSessionRun(res)
				t.Errorf("PrepareUserMessage failed: %v", perr)
				return
			}
			if _, runErr := orch.RunPreparedTurn(ctx, res, sessionID, msg.ID, RunOptions{}); runErr != nil {
				t.Errorf("RunPreparedTurn failed: %v", runErr)
			}
		}(i)
	}

	close(startCh)
	select {
	case <-llmEntered:
	case <-time.After(5 * time.Second):
		release()
		t.Fatalf("timed out waiting for winning contender to enter LLM")
	}

	// Keep the winning contender blocked inside the mock LLM until EVERY
	// contender has completed its ReserveSessionRun attempt so a delayed
	// goroutine under parallel CPU load cannot legitimately acquire the slot
	// after the first run has already finished and released it.
	allReserved := make(chan struct{})
	go func() {
		reserveWG.Wait()
		close(allReserved)
	}()
	select {
	case <-allReserved:
	case <-time.After(5 * time.Second):
		release()
		t.Fatalf("timed out waiting for all contenders to complete ReserveSessionRun")
	}

	release()
	wg.Wait()

	if wonCount.Load() != 1 || busyCount.Load() != contenders-1 {
		t.Fatalf("expected exactly 1 winner and %d busy rejections, got won=%d busy=%d", contenders-1, wonCount.Load(), busyCount.Load())
	}

	// Verify strictly 1 user message + 1 assistant message persisted (zero dangling duplicate user messages).
	msgs, err := st.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		t.Fatalf("ListBySession: %v", err)
	}
	userMsgs := 0
	for _, m := range msgs {
		if m.Role == store.RoleUser {
			userMsgs++
		}
	}
	if userMsgs != 1 {
		t.Fatalf("expected strictly 1 user message, got %d (dangling message leaked!)", userMsgs)
	}

	// Verify slot is cleanly released after RunPreparedTurn finishes.
	res2, err := orch.ReserveSessionRun(sessionID)
	if err != nil {
		t.Fatalf("expected session slot released after completion, got %v", err)
	}
	orch.ReleaseSessionRun(res2)
}

func TestOrchestrator_HydrateActiveImages_MissingFileDegradesGracefully(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	attStore, err := attachments.NewLocalStore(filepath.Join(t.TempDir(), "att"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	att, _ := seedDraftAttachment(t, st, attStore, sessionID, "att_missing_01", "vanished.png", 640, 480)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var capturedReqs []wire.ChatRequest
	client := &affinityMockClient{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			capturedReqs = append(capturedReqs, req)
			return &wire.ChatResponse{
				Model:      "gpt-4o",
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "继续分析"}},
			}, nil
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Attachments:      attStore,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: client,
		Logger:           logger,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	// Turn 1 binds attachment normally while file exists.
	if _, err := orch.RunTurn(ctx, sessionID, "先看图", RunOptions{AttachmentIDs: []string{att.ID}}); err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	// Simulate manual file deletion on disk before Turn 2.
	if err := attStore.Delete(ctx, att.StorageKey); err != nil {
		t.Fatalf("Delete attachment file: %v", err)
	}

	// Turn 2 must NOT crash; missing file must degrade to placeholder text and log a warning.
	res, err := orch.RunTurn(ctx, sessionID, "再看下", RunOptions{})
	if err != nil || res.Status != RunStatusCompleted {
		t.Fatalf("Turn 2 with missing historical image file failed: res=%+v err=%v", res, err)
	}

	if len(capturedReqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(capturedReqs))
	}
	var turn2Text strings.Builder
	for _, m := range capturedReqs[1].Messages {
		for _, b := range m.Blocks {
			if b.Type == wire.BlockTypeImage {
				t.Fatalf("missing file block should have degraded to text, found BlockTypeImage: %+v", b)
			}
			turn2Text.WriteString(b.Text)
		}
	}
	wantPlaceholder := "[历史图片文件已丢失 (vanished.png, 640x480)]"
	if !strings.Contains(turn2Text.String(), wantPlaceholder) {
		t.Fatalf("Turn 2 missing degraded placeholder %q in %q", wantPlaceholder, turn2Text.String())
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "active image attachment file missing") || !strings.Contains(logs, att.ID) {
		t.Fatalf("expected slog.Warn mentioning missing file & attachment_id, got: %s", logs)
	}
}

func TestOrchestrator_VisionErrorAndPayloadTooLargePolicy(t *testing.T) {
	ctx := context.Background()
	stShared := setupTestStore(t)
	attStoreShared, err := attachments.NewLocalStore(filepath.Join(t.TempDir(), "att"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	createSubSession := func(t *testing.T, id string) string {
		t.Helper()
		now := time.Now().UTC()
		if err := stShared.Sessions().Create(ctx, &store.Session{
			ID: id, Title: id, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session %s: %v", id, err)
		}
		return id
	}

	t.Run("ErrVisionNotSupported_fails_immediately_with_zero_rollup", func(t *testing.T) {
		st := stShared
		disp := newMockDispatcher()
		sessionID := createSubSession(t, "sess_err_vision")

		summaryCalls := 0
		mainCalls := 0
		var errEvents []Event
		client := &affinityMockClient{
			vision: true,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					summaryCalls++
					return &wire.ChatResponse{Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "summary"}}}, nil
				}
				mainCalls++
				return nil, wire.NewAPIError(400, "invalid_request_error", "vision_not_supported", "model does not support image input")
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store: st, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: client,
			EventSink: func(ev Event) {
				if ev.Type == EventRunError {
					errEvents = append(errEvents, ev)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		_, runErr := orch.RunTurn(ctx, sessionID, "看图", RunOptions{})
		if !errors.Is(runErr, wire.ErrVisionNotSupported) {
			t.Fatalf("expected wire.ErrVisionNotSupported, got %v", runErr)
		}
		if summaryCalls != 0 || mainCalls != 1 {
			t.Fatalf("ErrVisionNotSupported must NEVER trigger Rollup or retry: summary=%d main=%d", summaryCalls, mainCalls)
		}
		if len(errEvents) != 1 || !strings.Contains(errEvents[0].Error, "不支持图片") {
			t.Fatalf("expected clear user-facing vision error event, got %+v", errEvents)
		}
	})

	t.Run("ErrPayloadTooLarge_without_archivable_old_images_fails_without_rollup", func(t *testing.T) {
		st := stShared
		disp := newMockDispatcher()
		sessionID := createSubSession(t, "sess_err_413_no_old")
		attStore := attStoreShared
		att, _ := seedDraftAttachment(t, st, attStore, sessionID, "att_cur_only", "huge.png", 100, 100)

		// Turn 1 is pure text (no archivable images).
		base := time.Now().UTC().Add(-10 * time.Minute)
		_ = st.Messages().Create(ctx, &store.Message{ID: "p_u1", SessionID: sessionID, Role: store.RoleUser, Content: "纯文本1", CreatedAt: base})
		_ = st.Messages().Create(ctx, &store.Message{ID: "p_a1", SessionID: sessionID, Role: store.RoleAssistant, Content: "回复1", CreatedAt: base.Add(time.Second)})

		summaryCalls := 0
		mainCalls := 0
		client := &affinityMockClient{
			vision: true,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					summaryCalls++
					return &wire.ChatResponse{Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "summary"}}}, nil
				}
				mainCalls++
				return nil, wire.NewAPIError(413, "request_too_large", "payload_too_large", "image exceeds 5 MB maximum")
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store: st, Attachments: attStore, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: client,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		_, runErr := orch.RunTurn(ctx, sessionID, "大图超限", RunOptions{AttachmentIDs: []string{att.ID}})
		if !errors.Is(runErr, wire.ErrPayloadTooLarge) {
			t.Fatalf("expected wire.ErrPayloadTooLarge, got %v", runErr)
		}
		if summaryCalls != 0 || mainCalls != 1 {
			t.Fatalf("ErrPayloadTooLarge with zero archivable old images must NOT trigger Rollup: summary=%d main=%d", summaryCalls, mainCalls)
		}
	})

	t.Run("ErrPayloadTooLarge_with_archivable_old_images_triggers_one_rollup_and_retries", func(t *testing.T) {
		st := stShared
		disp := newMockDispatcher()
		sessionID := createSubSession(t, "sess_err_413_with_old")
		attStore := attStoreShared
		oldAtt, _ := seedDraftAttachment(t, st, attStore, sessionID, "att_old_413", "old.png", 100, 100)
		newAtt, _ := seedDraftAttachment(t, st, attStore, sessionID, "att_new_413", "new.png", 100, 100)

		// Turn 1 had an old image (archivable!).
		base := time.Now().UTC().Add(-10 * time.Minute)
		oldBlocks, _ := marshalMessageBlocks([]wire.ContentBlock{
			{Type: wire.BlockTypeImage, AttachmentID: oldAtt.ID, MIMEType: "image/png", Width: 100, Height: 100, SizeBytes: oldAtt.SizeBytes, Filename: "old.png"},
			{Type: wire.BlockTypeText, Text: "旧图"},
		}, nil)
		_ = st.Messages().Create(ctx, &store.Message{ID: "r_u1", SessionID: sessionID, Role: store.RoleUser, Content: "旧图", BlocksJSON: oldBlocks, CreatedAt: base})
		_ = st.Messages().Create(ctx, &store.Message{ID: "r_a1", SessionID: sessionID, Role: store.RoleAssistant, Content: "旧图分析结论", CreatedAt: base.Add(time.Second)})

		summaryCalls := 0
		mainCalls := 0
		client := &affinityMockClient{
			vision: true,
			handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
				if req.PromptCaching != nil && !*req.PromptCaching {
					summaryCalls++
					return &wire.ChatResponse{
						Model: "gpt-4o", StopReason: wire.StopReasonStop,
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "## 1. 排查目标与故障现象\n已归档旧图"}},
					}, nil
				}
				mainCalls++
				if mainCalls == 1 {
					return nil, wire.NewAPIError(413, "request_too_large", "payload_too_large", "request body too large")
				}
				// Second attempt after Rollup must only carry newAtt, NOT oldAtt!
				for _, m := range req.Messages {
					for _, b := range m.Blocks {
						if b.Type == wire.BlockTypeImage && b.AttachmentID == oldAtt.ID {
							t.Errorf("retried request after image-offload rollup still contained archived image %s", oldAtt.ID)
						}
					}
				}
				return &wire.ChatResponse{
					Model: "gpt-4o", StopReason: wire.StopReasonStop,
					Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "卸荷旧图后分析成功"}},
				}, nil
			},
		}

		orch, err := NewOrchestrator(OrchestratorConfig{
			Store: st, Attachments: attStore, Dispatcher: disp, Guard: guard.NewDefault(), UnifiedLLMClient: client,
		})
		if err != nil {
			t.Fatalf("NewOrchestrator: %v", err)
		}
		defer orch.Close()

		res, runErr := orch.RunTurn(ctx, sessionID, "新图", RunOptions{AttachmentIDs: []string{newAtt.ID}})
		if runErr != nil || res.Status != RunStatusCompleted || res.FinalContent != "卸荷旧图后分析成功" {
			t.Fatalf("expected recovery after passive image rollup, got res=%+v err=%v", res, runErr)
		}
		if summaryCalls != 1 || mainCalls != 2 {
			t.Fatalf("expected 1 rollup summary + 2 main calls, got summary=%d main=%d", summaryCalls, mainCalls)
		}
	})
}

func TestOrchestrator_SummarizeTurn_DowngradesImagesZeroDiskHydration(t *testing.T) {
	ctx := context.Background()
	st := setupTestStore(t)
	disp := newMockDispatcher()
	sessionID := seedBasicTopology(t, st, disp)

	rawAttStore, err := attachments.NewLocalStore(filepath.Join(t.TempDir(), "att"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	countingStore := &countingAttachmentStore{inner: rawAttStore}
	att, _ := seedDraftAttachment(t, st, countingStore, sessionID, "att_sum_01", "metrics.png", 800, 600)

	blocks, _ := marshalMessageBlocks([]wire.ContentBlock{
		{Type: wire.BlockTypeImage, AttachmentID: att.ID, MIMEType: "image/png", Width: 800, Height: 600, SizeBytes: att.SizeBytes, Filename: "metrics.png"},
		{Type: wire.BlockTypeText, Text: "看看监控"},
	}, nil)
	base := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	_ = st.Messages().Create(ctx, &store.Message{ID: "sum_u1", SessionID: sessionID, Role: store.RoleUser, Content: "看看监控", BlocksJSON: blocks, CreatedAt: base})
	_ = st.Messages().Create(ctx, &store.Message{ID: "sum_a1", SessionID: sessionID, Role: store.RoleAssistant, Content: "监控显示磁盘 IOPS 打满", CreatedAt: base.Add(time.Second)})

	var capturedReq *wire.ChatRequest
	client := &affinityMockClient{
		vision: true,
		handler: func(ctx context.Context, req wire.ChatRequest, _ func(wire.StreamEvent)) (*wire.ChatResponse, error) {
			cp := req
			capturedReq = &cp
			return &wire.ChatResponse{
				Model:      "gpt-4o",
				StopReason: wire.StopReasonStop,
				Blocks:     []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "最终根因总结：磁盘 IOPS 打满。"}},
			}, nil
		},
	}

	orch, err := NewOrchestrator(OrchestratorConfig{
		Store:            st,
		Attachments:      countingStore,
		Dispatcher:       disp,
		Guard:            guard.NewDefault(),
		UnifiedLLMClient: client,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	res, err := orch.SummarizeTurn(ctx, sessionID, RunOptions{})
	if err != nil || res.Status != RunStatusCompleted {
		t.Fatalf("SummarizeTurn failed: res=%+v err=%v", res, err)
	}
	if countingStore.openCalls.Load() != 0 {
		t.Fatalf("SummarizeTurn MUST NOT open/hydrate image files from disk, got %d opens", countingStore.openCalls.Load())
	}
	if capturedReq == nil {
		t.Fatalf("expected SummarizeTurn LLM request")
	}
	foundPlaceholder := false
	for _, m := range capturedReq.Messages {
		for _, b := range m.Blocks {
			if b.Type == wire.BlockTypeImage || b.ImageBase64 != "" || len(b.ImageData) > 0 {
				t.Fatalf("SummarizeTurn MUST downgrade historical images to text, got %+v", b)
			}
			if strings.Contains(b.Text, "metrics.png") && strings.Contains(b.Text, "历史图片已省略") {
				foundPlaceholder = true
			}
		}
	}
	if !foundPlaceholder {
		t.Fatalf("SummarizeTurn request missing downgraded image placeholder")
	}
}
