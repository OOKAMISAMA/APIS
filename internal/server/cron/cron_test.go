package cron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
	"github.com/OOKAMISAMA/APIS/internal/server/triage"
)

// --- Test Doubles ---

type mockTaskHandle struct {
	doneCh chan hub.TaskResult
}

func (m *mockTaskHandle) Done() <-chan hub.TaskResult { return m.doneCh }

func (m *mockTaskHandle) Wait(ctx context.Context) (hub.TaskResult, error) {
	select {
	case res := <-m.doneCh:
		return res, nil
	case <-ctx.Done():
		return hub.TaskResult{}, ctx.Err()
	}
}

type mockDispatcher struct {
	mu            sync.Mutex
	dispatchCount int
	nodeStates    map[string]hub.NodeState
	dispatchFn    func(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (ai.DispatchedTask, error)
}

func newMockDispatcher() *mockDispatcher {
	return &mockDispatcher{
		nodeStates: make(map[string]hub.NodeState),
	}
}

func (d *mockDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (ai.DispatchedTask, error) {
	d.mu.Lock()
	d.dispatchCount++
	fn := d.dispatchFn
	d.mu.Unlock()

	if fn != nil {
		return fn(ctx, nodeID, req, handler)
	}
	ch := make(chan hub.TaskResult, 1)
	if handler.OnStream != nil {
		handler.OnStream(protocol.ExecStreamPayload{
			TaskID: req.TaskID,
			Stream: protocol.StreamStdout,
			Chunk:  "ok: " + req.Command + "\n",
		})
	}
	ch <- hub.TaskResult{
		TaskID:     req.TaskID,
		NodeID:     nodeID,
		ExitCode:   0,
		Status:     string(protocol.ExecStatusCompleted),
		DurationMS: 8,
	}
	close(ch)
	return &mockTaskHandle{doneCh: ch}, nil
}

func (d *mockDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	return nil
}

func (d *mockDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.nodeStates[nodeID]
	return st, ok
}

func (d *mockDispatcher) DispatchCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dispatchCount
}

type scriptedLLM struct {
	mu      sync.Mutex
	calls   int
	handler func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error)
}

func (s *scriptedLLM) StreamChat(ctx context.Context, req wire.ChatRequest, onEvent func(wire.StreamEvent)) (*wire.ChatResponse, error) {
	s.mu.Lock()
	idx := s.calls
	s.calls++
	h := s.handler
	s.mu.Unlock()
	return h(ctx, idx, req)
}

func (s *scriptedLLM) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	return &wire.ConnectionTestResult{OK: true, Model: "mock-model"}, nil
}

func (s *scriptedLLM) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type staticProviderFactory struct {
	client wire.LLMClient
}

func (f *staticProviderFactory) BuildFromProvider(provider *store.LLMProvider) (wire.LLMClient, error) {
	return f.client, nil
}

type mockNotifier struct {
	mu      sync.Mutex
	alerts  []notify.CronTriageAlertPayload
	onAlert func(payload notify.CronTriageAlertPayload)
}

func (n *mockNotifier) EmitCronTriageAlert(ctx context.Context, payload notify.CronTriageAlertPayload) bool {
	if n.onAlert != nil {
		n.onAlert(payload)
	}
	n.mu.Lock()
	n.alerts = append(n.alerts, payload)
	n.mu.Unlock()
	return true
}

func (n *mockNotifier) Alerts() []notify.CronTriageAlertPayload {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]notify.CronTriageAlertPayload, len(n.alerts))
	copy(out, n.alerts)
	return out
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

type testHarness struct {
	store    *store.SQLiteStore
	engine   *triage.Engine
	disp     *mockDispatcher
	notifier *mockNotifier
	clock    *testClock
	sched    *Scheduler
}

func setupCronHarness(t *testing.T, llm wire.LLMClient, cfgMut func(*Config)) *testHarness {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := &testClock{now: time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)}

	for _, id := range []string{"node_1", "node_2"} {
		if err := st.Nodes().Create(ctx, &store.Node{
			ID:         id,
			Name:       "Host-" + id,
			SecretHash: store.HashNodeSecret("sec-" + id),
			Status:     store.NodeStatusOnline,
			OSInfo:     "Ubuntu 24.04",
			InternalIP: "10.0.1.10",
			CreatedAt:  clk.Now(),
		}); err != nil {
			t.Fatalf("seed node %s: %v", id, err)
		}
	}

	if err := st.LLMProviders().Create(ctx, &store.LLMProvider{
		ID:           "llm_default",
		Name:         "Default Test Provider",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "http://127.0.0.1:9999/v1",
		ModelID:      "gpt-test",
		Temperature:  0.1,
		MaxToolSteps: 10,
		IsDefault:    true,
	}); err != nil {
		t.Fatalf("seed llm provider: %v", err)
	}

	g, err := guard.New(guard.Config{})
	if err != nil {
		t.Fatalf("guard.New: %v", err)
	}

	disp := newMockDispatcher()
	disp.nodeStates["node_1"] = hub.NodeState{NodeID: "node_1", Status: store.NodeStatusOnline}
	disp.nodeStates["node_2"] = hub.NodeState{NodeID: "node_2", Status: store.NodeStatusOnline}

	var factory ai.ProviderClientBuilder
	if llm != nil {
		factory = &staticProviderFactory{client: llm}
	}

	eng, err := triage.NewEngine(triage.Config{
		Store:           st,
		Dispatcher:      disp,
		Guard:           g,
		ProviderFactory: factory,
		Now:             clk.Now,
	})
	if err != nil {
		t.Fatalf("triage.NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	noti := &mockNotifier{}
	cfg := Config{
		Store:           st,
		Engine:          eng,
		NodeStates:      disp,
		Notifier:        noti,
		BaseURLResolver: func(context.Context) string { return "https://apis.example.com" },
		Now:             clk.Now,
	}
	if cfgMut != nil {
		cfgMut(&cfg)
	}

	sched, err := NewScheduler(cfg)
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sched.Shutdown(shutCtx)
	})

	return &testHarness{
		store:    st,
		engine:   eng,
		disp:     disp,
		notifier: noti,
		clock:    clk,
		sched:    sched,
	}
}

func seedCronJob(t *testing.T, st store.Store, job *store.CronTriageJob) {
	t.Helper()
	if job.CronExpr == "" {
		job.CronExpr = "*/15 * * * *"
	}
	if job.Timezone == "" {
		job.Timezone = DefaultTimezone
	}
	if job.NodeIDsJSON == "" {
		job.NodeIDsJSON = `["node_1"]`
	}
	if job.SkillSlugsJSON == "" {
		job.SkillSlugsJSON = `[]`
	}
	if job.Objective == "" {
		job.Objective = "Inspect CPU, memory, and disk usage"
	}
	if job.MaxSteps == 0 {
		job.MaxSteps = 6
	}
	if job.TimeoutSec == 0 {
		job.TimeoutSec = 120
	}
	if job.NotifyMinSeverity == "" {
		job.NotifyMinSeverity = store.CronNotifyMinWarning
	}
	if err := st.CronJobs().Create(context.Background(), job); err != nil {
		t.Fatalf("seed cron job %q: %v", job.ID, err)
	}
}

// --- P3A-04: 15m Minimum Interval, Timezone/DST, Single-Flight Overlap, No Catch-Up, All-Offline 0-LLM ---

func TestP3A04_ScheduleParser_MinIntervalTimezoneAndDST(t *testing.T) {
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tooShortExprs := []string{
		"* * * * *",
		"*/5 * * * *",
		"*/14 * * * *",
		"0,10,30,50 * * * *",
		"0,55 * * * *",    // 00:55 -> 01:00 = 5m wrap-around
		"*/25 * * * *",    // 00,25,50 -> 00 = 10m wrap-around
		"0-15/5 * * * *",  // 5m steps
		"0,14 8 * * *",    // daily 08:00 & 08:14 = 14m gap
	}
	for _, expr := range tooShortExprs {
		if _, err := ParseScheduleAt(expr, "UTC", ref); !errors.Is(err, ErrIntervalTooShort) {
			t.Fatalf("expr %q: expected ErrIntervalTooShort, got %v", expr, err)
		}
	}

	validExprs := []string{
		"*/15 * * * *",
		"0,15,30,45 * * * *",
		"*/20 * * * *",
		"*/30 * * * *",
		"0 * * * *",
		"30 8 * * 1-5",
		"0 0 1,15 * *",
		"0 0 * * 7",
		"0 0 29 2 *",
	}
	for _, expr := range validExprs {
		if _, err := ParseScheduleAt(expr, "Asia/Shanghai", ref); err != nil {
			t.Fatalf("expr %q unexpectedly rejected: %v", expr, err)
		}
	}

	invalidExprs := []string{
		"",
		"* * * *",
		"* * * * * *",
		"*/0 * * * *",
		"60 * * * *",
		"0 24 * * *",
		"0 0 0 * *",
		"0 0 32 * *",
		"0 0 * 13 *",
		"0 0 * * 8",
		"0 0 31 2 *",
		"5-2 * * * *",
		"1,,2 * * * *",
		"5/15 * * * *",
		"abc * * * *",
	}
	for _, expr := range invalidExprs {
		if _, err := ParseScheduleAt(expr, "UTC", ref); !errors.Is(err, ErrInvalidCronExpr) {
			t.Fatalf("invalid expr %q: expected ErrInvalidCronExpr, got %v", expr, err)
		}
	}

	// Timezone validation (embedded time/tzdata).
	if _, norm, err := LoadTimezone(""); err != nil || norm != DefaultTimezone {
		t.Fatalf("empty timezone should default to %s, got norm=%q err=%v", DefaultTimezone, norm, err)
	}
	if _, _, err := LoadTimezone("Local"); !errors.Is(err, ErrInvalidTimezone) {
		t.Fatalf("expected ErrInvalidTimezone for Local, got %v", err)
	}
	if _, _, err := LoadTimezone("Invalid/Zone_XYZ"); !errors.Is(err, ErrInvalidTimezone) {
		t.Fatalf("expected ErrInvalidTimezone for bogus zone, got %v", err)
	}

	// Asia/Shanghai: "0 8 * * *" after 2026-06-01 07:30+08:00 -> 2026-06-01 08:00+08:00 (= 00:00 UTC).
	shSched, err := ParseScheduleAt("0 8 * * *", "Asia/Shanghai", ref)
	if err != nil {
		t.Fatalf("ParseScheduleAt Asia/Shanghai: %v", err)
	}
	shLoc, _ := time.LoadLocation("Asia/Shanghai")
	afterSH := time.Date(2026, 6, 1, 7, 30, 12, 0, shLoc)
	gotSH := shSched.Next(afterSH)
	wantSH := time.Date(2026, 6, 1, 8, 0, 0, 0, shLoc)
	if !gotSH.Equal(wantSH) {
		t.Fatalf("Asia/Shanghai Next = %s, want %s", gotSH, wantSH)
	}

	// DST Spring-Forward (America/New_York: 2026-03-08 jumps 01:59 EST -> 03:00 EDT; 02:30 does not exist).
	nyLoc, _ := time.LoadLocation("America/New_York")
	springSched, err := ParseScheduleAt("30 2 * * *", "America/New_York", ref)
	if err != nil {
		t.Fatalf("ParseScheduleAt NY spring: %v", err)
	}
	afterSpring := time.Date(2026, 3, 8, 1, 0, 0, 0, nyLoc)
	gotSpring := springSched.Next(afterSpring)
	wantSpring := time.Date(2026, 3, 9, 2, 30, 0, 0, nyLoc)
	if !gotSpring.Equal(wantSpring) {
		t.Fatalf("NY spring-forward Next = %s, want %s", gotSpring, wantSpring)
	}

	// DST Fall-Back (America/New_York: 2026-11-01 01:00-01:59 repeats; */15 must advance 15 real minutes each step).
	fallSched, err := ParseScheduleAt("*/15 * * * *", "America/New_York", ref)
	if err != nil {
		t.Fatalf("ParseScheduleAt NY fall: %v", err)
	}
	cur := time.Date(2026, 11, 1, 0, 45, 0, 0, nyLoc)
	for i := 0; i < 12; i++ {
		next := fallSched.Next(cur)
		if gap := next.Sub(cur); gap != 15*time.Minute {
			t.Fatalf("NY fall-back step %d: cur=%s next=%s gap=%s, want 15m", i, cur, next, gap)
		}
		cur = next
	}
}

func TestP3A04_SingleFlightOverlap_AndNoCatchUpStorm(t *testing.T) {
	ctx := context.Background()
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})

	var startOnce sync.Once
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			if callIdx == 0 {
				return &wire.ChatResponse{
					Model: "gpt-test",
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeToolCall, ToolCallID: "tc_ov_1", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"uptime"}`},
					},
				}, nil
			}
			startOnce.Do(func() { close(startedCh) })
			select {
			case <-releaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &wire.ChatResponse{
				Model: "gpt-test",
				Blocks: []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: "All good.\n```json\n{\"severity\":\"healthy\",\"suggested_actions\":[]}\n```"},
				},
			}, nil
		},
	}

	h := setupCronHarness(t, llm, nil)
	// Seed a job whose next_run_at was 5 hours in the past (simulating downtime).
	pastDue := h.clock.Now().Add(-5 * time.Hour)
	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:        "crn_overlap_01",
		Name:      "Overlap Test",
		CronExpr:  "*/15 * * * *",
		Timezone:  "UTC",
		Enabled:   true,
		NextRunAt: &pastDue,
		CreatedAt: pastDue,
		UpdatedAt: pastDue,
	})

	// Tick 1: dispatches job once and advances next_run_at directly to Next(now) (NO catch-up).
	if err := h.sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cron LLM invocation")
	}

	afterTick1, err := h.store.CronJobs().GetByID(ctx, "crn_overlap_01")
	if err != nil {
		t.Fatalf("GetByID after Tick 1: %v", err)
	}
	wantNext := h.clock.Now().Add(15 * time.Minute)
	if afterTick1.NextRunAt == nil || !afterTick1.NextRunAt.Equal(wantNext) {
		t.Fatalf("next_run_at after downtime = %v, want %v (must advance from Next(now), no catch-up)", afterTick1.NextRunAt, wantNext)
	}

	// Manual TriggerNow while in-flight -> skipped_overlap.
	manualRes, err := h.sched.TriggerNow(ctx, "crn_overlap_01")
	if err != nil {
		t.Fatalf("manual TriggerNow during overlap: %v", err)
	}
	if !manualRes.Skipped || manualRes.SkipReason != RunStatusSkippedOverlap {
		t.Fatalf("expected skipped_overlap from TriggerNow, got %+v", manualRes)
	}

	// Advance clock by 15 minutes so next_run_at becomes due while Run 1 is STILL in-flight.
	h.clock.Set(wantNext)
	if err := h.sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}

	afterTick2, err := h.store.CronJobs().GetByID(ctx, "crn_overlap_01")
	if err != nil {
		t.Fatalf("GetByID after Tick 2: %v", err)
	}
	if afterTick2.LastRunStatus != RunStatusSkippedOverlap {
		t.Fatalf("last_run_status = %q, want %q", afterTick2.LastRunStatus, RunStatusSkippedOverlap)
	}
	wantNext2 := wantNext.Add(15 * time.Minute)
	if afterTick2.NextRunAt == nil || !afterTick2.NextRunAt.Equal(wantNext2) {
		t.Fatalf("next_run_at after overlap = %v, want %v", afterTick2.NextRunAt, wantNext2)
	}
	if llm.CallCount() != 2 {
		t.Fatalf("expected strictly 2 LLM calls for Run 1 during overlap (no Run 2 calls), got %d", llm.CallCount())
	}

	// Release Run 1 and verify clean completion.
	close(releaseCh)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.sched.Status().InFlightCount == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if h.sched.Status().InFlightCount != 0 {
		t.Fatalf("inFlight not drained after run release")
	}
	finalJob, _ := h.store.CronJobs().GetByID(ctx, "crn_overlap_01")
	if finalJob.LastRunStatus != RunStatusCompleted || finalJob.LastSeverity != "healthy" {
		t.Fatalf("unexpected final job state: status=%q severity=%q", finalJob.LastRunStatus, finalJob.LastSeverity)
	}
}

func TestP3A04_AllOfflineShortCircuit_ZeroLLM_CriticalAlertAndHandoff(t *testing.T) {
	ctx := context.Background()
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			t.Errorf("LLM must NEVER be invoked during all-offline short-circuit")
			return nil, errors.New("unexpected llm call")
		},
	}

	h := setupCronHarness(t, llm, nil)
	h.disp.nodeStates["node_1"] = hub.NodeState{NodeID: "node_1", Status: store.NodeStatusOffline}
	h.disp.nodeStates["node_2"] = hub.NodeState{NodeID: "node_2", Status: store.NodeStatusRelayLost, ViaRelayNodeID: "relay_01"}

	seedCronJob(t, h.store, &store.CronTriageJob{
		ID:                    "crn_offline_01",
		Name:                  "Prod Cluster Check",
		NodeIDsJSON:           `["node_1","node_2"]`,
		NotifyMinSeverity:     store.CronNotifyMinWarning,
		AutoHandoffOnCritical: true,
		Enabled:               true,
		ConsecutiveFailures:   3,
		CreatedAt:             h.clock.Now(),
		UpdatedAt:             h.clock.Now(),
	})

	res, err := h.sched.TriggerNow(ctx, "crn_offline_01")
	if err != nil {
		t.Fatalf("TriggerNow all-offline: %v", err)
	}
	if res.Skipped || res.Status != store.TriageRunStatusCompleted || res.Severity != store.TriageSeverityCritical {
		t.Fatalf("unexpected all-offline result: %+v", res)
	}
	if llm.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls on all-offline short-circuit, got %d", llm.CallCount())
	}

	// Verify persisted triage_run.
	run, err := h.store.Triage().GetRunByID(ctx, res.TriageID)
	if err != nil {
		t.Fatalf("GetRunByID: %v", err)
	}
	if run.OriginKind != store.TriageOriginCron || run.CronJobID != "crn_offline_01" ||
		run.Status != store.TriageRunStatusCompleted || run.Severity != store.TriageSeverityCritical || run.StepsUsed != 0 {
		t.Fatalf("unexpected persisted offline run: %+v", run)
	}
	if run.HandoffSessionID == "" || run.HandoffSessionID != res.HandoffSessionID {
		t.Fatalf("expected critical auto-handoff session id, got run=%q res=%q", run.HandoffSessionID, res.HandoffSessionID)
	}

	// Verify job state: consecutive_failures reset to 0 (not counted as model failure).
	job, _ := h.store.CronJobs().GetByID(ctx, "crn_offline_01")
	if job.ConsecutiveFailures != 0 || !job.Enabled || job.LastSeverity != "critical" {
		t.Fatalf("unexpected job state after offline short-circuit: failures=%d enabled=%v sev=%q",
			job.ConsecutiveFailures, job.Enabled, job.LastSeverity)
	}

	// Verify notification payload includes handoff_url and critical severity.
	alerts := h.notifier.Alerts()
	if len(alerts) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerts))
	}
	if alerts[0].Severity != "critical" || alerts[0].TriageID != res.TriageID || !strings.Contains(alerts[0].HandoffURL, "/workbench?session="+res.HandoffSessionID) {
		t.Fatalf("unexpected alert payload: %+v", alerts[0])
	}

	// Verify handoff message is isomorphic kind:"triage_handoff" with 0 AI inference.
	msgs, err := h.store.Messages().ListBySession(ctx, res.HandoffSessionID)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected exactly 1 system handoff message, got len=%d err=%v", len(msgs), err)
	}
	var meta triage.HandoffContextMeta
	if err := json.Unmarshal([]byte(msgs[0].ToolCallsJSON), &meta); err != nil {
		t.Fatalf("unmarshal handoff meta: %v", err)
	}
	if meta.Kind != triage.HandoffMetaKind || meta.TriageID != res.TriageID {
		t.Fatalf("unexpected handoff metadata: %+v", meta)
	}
}

// --- P3A-05: L1 Read-Only Hard Lock, Slot Yield (skipped_busy), Consecutive 5-Failure Circuit Breaker ---

func TestP3A05_L1HardLock_SlotYield_AndCircuitBreaker(t *testing.T) {
	t.Run("L1_hard_lock_blocks_L2_L3_and_AST_obfuscation", func(t *testing.T) {
		ctx := context.Background()
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				if callIdx == 0 {
					return &wire.ChatResponse{
						Model: "gpt-test",
						Blocks: []wire.ContentBlock{
							{Type: wire.BlockTypeToolCall, ToolCallID: "c1", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"systemctl restart nginx"}`},
							{Type: wire.BlockTypeToolCall, ToolCallID: "c2", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"rm -rf /"}`},
							{Type: wire.BlockTypeToolCall, ToolCallID: "c3", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"echo $(id) > /tmp/pwn"}`},
							{Type: wire.BlockTypeToolCall, ToolCallID: "c4", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"uptime"}`},
						},
					}, nil
				}
				return &wire.ChatResponse{
					Model: "gpt-test",
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "Load normal.\n```json\n{\"severity\":\"healthy\",\"suggested_actions\":[]}\n```"},
					},
				}, nil
			},
		}

		h := setupCronHarness(t, llm, nil)
		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:        "crn_l1_01",
			Name:      "L1 Lock Check",
			Enabled:   true,
			CreatedAt: h.clock.Now(),
			UpdatedAt: h.clock.Now(),
		})

		res, err := h.sched.TriggerNow(ctx, "crn_l1_01")
		if err != nil {
			t.Fatalf("TriggerNow: %v", err)
		}
		if res.Status != store.TriageRunStatusCompleted || res.Severity != store.TriageSeverityHealthy {
			t.Fatalf("unexpected result: %+v", res)
		}
		if h.disp.DispatchCount() != 1 {
			t.Fatalf("expected strictly 1 L1 Hub dispatch, got %d", h.disp.DispatchCount())
		}
		execs, err := h.store.Triage().ListExecutionsByRun(ctx, res.TriageID)
		if err != nil {
			t.Fatalf("ListExecutionsByRun: %v", err)
		}
		blocked := 0
		for _, ex := range execs {
			if ex.Status == store.TriageExecStatusBlocked {
				blocked++
			}
		}
		if blocked != 3 {
			t.Fatalf("expected 3 blocked executions (L2/L3/obfuscated), got %d", blocked)
		}
	})

	t.Run("low_priority_slot_yield_records_skipped_busy_without_incrementing_failures", func(t *testing.T) {
		ctx := context.Background()
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				t.Errorf("LLM must not be called when cron slot yields")
				return nil, errors.New("unexpected")
			},
		}

		h := setupCronHarness(t, llm, nil)
		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:                  "crn_busy_01",
			Name:                "Yield Under Load",
			Enabled:             true,
			ConsecutiveFailures: 4,
			CreatedAt:           h.clock.Now(),
			UpdatedAt:           h.clock.Now(),
		})

		// Occupy 3 interactive/DSH slots.
		r1, err := h.engine.Limiter().TryAcquire(triage.SlotKey{SessionID: "sess_a"})
		if err != nil {
			t.Fatalf("slot 1: %v", err)
		}
		r2, err := h.engine.Limiter().TryAcquire(triage.SlotKey{SessionID: "sess_a"})
		if err != nil {
			t.Fatalf("slot 2: %v", err)
		}
		r3, err := h.engine.Limiter().TryAcquire(triage.SlotKey{ServiceTokenID: "st_a"})
		if err != nil {
			t.Fatalf("slot 3: %v", err)
		}
		defer func() { r3(); r2(); r1() }()

		res, err := h.sched.TriggerNow(ctx, "crn_busy_01")
		if err != nil {
			t.Fatalf("TriggerNow busy: %v", err)
		}
		if !res.Skipped || res.SkipReason != RunStatusSkippedBusy {
			t.Fatalf("expected skipped_busy, got %+v", res)
		}

		// 4th human/DSH emergency slot MUST remain available.
		r4, err := h.engine.Limiter().TryAcquire(triage.SlotKey{ServiceTokenID: "st_b"})
		if err != nil {
			t.Fatalf("4th interactive slot must succeed: %v", err)
		}
		r4()

		job, _ := h.store.CronJobs().GetByID(ctx, "crn_busy_01")
		if job.LastRunStatus != RunStatusSkippedBusy || job.ConsecutiveFailures != 4 || !job.Enabled {
			t.Fatalf("skipped_busy must not increment failures or trip breaker: status=%q failures=%d enabled=%v",
				job.LastRunStatus, job.ConsecutiveFailures, job.Enabled)
		}
	})

	t.Run("consecutive_5_failures_trips_circuit_breaker_and_notifies", func(t *testing.T) {
		ctx := context.Background()
		var failMode atomic.Bool
		failMode.Store(true)

		var recoverStep atomic.Int32
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				if failMode.Load() {
					return nil, errors.New("upstream 503 service unavailable")
				}
				if recoverStep.Add(1) == 1 {
					return &wire.ChatResponse{
						Model: "gpt-test",
						Blocks: []wire.ContentBlock{
							{Type: wire.BlockTypeToolCall, ToolCallID: "tc_cb_ok", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"uptime"}`},
						},
					}, nil
				}
				return &wire.ChatResponse{
					Model: "gpt-test",
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "Recovered.\n```json\n{\"severity\":\"healthy\",\"suggested_actions\":[]}\n```"},
					},
				}, nil
			},
		}

		h := setupCronHarness(t, llm, nil)
		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:        "crn_cb_01",
			Name:      "Breaker Check",
			Enabled:   true,
			CreatedAt: h.clock.Now(),
			UpdatedAt: h.clock.Now(),
		})

		// 4 failures: still enabled, no breaker alert yet.
		for i := 1; i <= 4; i++ {
			res, err := h.sched.TriggerNow(ctx, "crn_cb_01")
			if err != nil {
				t.Fatalf("fail %d: %v", i, err)
			}
			if res.Status != store.TriageRunStatusFailed {
				t.Fatalf("fail %d: status=%q, want failed", i, res.Status)
			}
			job, _ := h.store.CronJobs().GetByID(ctx, "crn_cb_01")
			if job.ConsecutiveFailures != i || !job.Enabled {
				t.Fatalf("after fail %d: failures=%d enabled=%v", i, job.ConsecutiveFailures, job.Enabled)
			}
		}
		if len(h.notifier.Alerts()) != 0 {
			t.Fatalf("expected 0 breaker alerts before 5th failure, got %d", len(h.notifier.Alerts()))
		}

		// 5th consecutive failure: auto-pause + circuit_breaker_paused + notification.
		if _, err := h.sched.TriggerNow(ctx, "crn_cb_01"); err != nil {
			t.Fatalf("fail 5: %v", err)
		}
		job, _ := h.store.CronJobs().GetByID(ctx, "crn_cb_01")
		if job.Enabled || job.ConsecutiveFailures != 5 || job.LastError != LastErrorCircuitBreakerPaused {
			t.Fatalf("breaker did not trip properly: enabled=%v failures=%d last_error=%q",
				job.Enabled, job.ConsecutiveFailures, job.LastError)
		}
		alerts := h.notifier.Alerts()
		if len(alerts) != 1 || !alerts[0].CircuitBreakerPaused || alerts[0].Reason != LastErrorCircuitBreakerPaused {
			t.Fatalf("expected 1 circuit breaker alert, got %+v", alerts)
		}

		// Re-enable & succeed -> consecutive_failures resets to 0.
		failMode.Store(false)
		nextRun := h.clock.Now().Add(15 * time.Minute)
		if _, err := h.store.CronJobs().SetEnabled(ctx, "crn_cb_01", true, &nextRun, true, h.clock.Now()); err != nil {
			t.Fatalf("SetEnabled: %v", err)
		}
		if _, err := h.sched.TriggerNow(ctx, "crn_cb_01"); err != nil {
			t.Fatalf("recovery trigger: %v", err)
		}
		recovered, _ := h.store.CronJobs().GetByID(ctx, "crn_cb_01")
		if recovered.ConsecutiveFailures != 0 || recovered.LastSeverity != "healthy" || recovered.LastError != "" {
			t.Fatalf("expected clean reset after success, got failures=%d sev=%q err=%q",
				recovered.ConsecutiveFailures, recovered.LastSeverity, recovered.LastError)
		}
	})
}

// --- P3A-06: Fail-Safe Severity, Critical-Only Auto-Handoff (0 AI Inference), Healthy GC ---

func TestP3A06_SeverityFailSafe_CriticalOnlyAutoHandoff_AndHealthyGC(t *testing.T) {
	t.Run("severity_failsafe_and_critical_only_auto_handoff", func(t *testing.T) {
		ctx := context.Background()
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				switch callIdx {
				case 0:
					// Run 1 step 1: execute an L1 evidence command so healthy is backed by evidence (M-07).
					return &wire.ChatResponse{
						Model: "gpt-test",
						Blocks: []wire.ContentBlock{
							{Type: wire.BlockTypeToolCall, ToolCallID: "tc_h_1", ToolName: triage.ExecuteCommandToolName, Arguments: `{"node_id":"node_1","command":"uptime"}`},
						},
					}, nil
				case 1:
					return &wire.ChatResponse{
						Model:  "gpt-test",
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Everything healthy.\n```json\n{\"severity\":\"healthy\",\"suggested_actions\":[]}\n```"}},
					}, nil
				case 2:
					return &wire.ChatResponse{
						Model:  "gpt-test",
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "High CPU noticed but no json severity block."}},
					}, nil
				default:
					return &wire.ChatResponse{
						Model:  "gpt-test",
						Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "Root filesystem at 99% full!\n```json\n{\"severity\":\"critical\",\"suggested_actions\":[{\"node_id\":\"node_1\",\"command\":\"journalctl --vacuum-time=2d\",\"reason\":\"reclaim disk\",\"risk_hint\":\"L2\"}]}\n```"}},
					}, nil
				}
			},
		}

		h := setupCronHarness(t, llm, nil)
		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:                    "crn_handoff_01",
			Name:                  "Disk Guard",
			NotifyMinSeverity:     store.CronNotifyMinWarning,
			AutoHandoffOnCritical: true,
			Enabled:               true,
			CreatedAt:             h.clock.Now(),
			UpdatedAt:             h.clock.Now(),
		})

		// 1) healthy -> 0 alerts, 0 handoff sessions.
		rHealthy, err := h.sched.TriggerNow(ctx, "crn_handoff_01")
		if err != nil {
			t.Fatalf("healthy run: %v", err)
		}
		if rHealthy.Severity != store.TriageSeverityHealthy || rHealthy.HandoffSessionID != "" {
			t.Fatalf("unexpected healthy result: %+v", rHealthy)
		}
		if len(h.notifier.Alerts()) != 0 {
			t.Fatalf("healthy must remain silent, got %d alerts", len(h.notifier.Alerts()))
		}

		// 2) missing severity -> Fail-Safe warning -> 1 alert, STILL 0 handoff sessions.
		rWarn, err := h.sched.TriggerNow(ctx, "crn_handoff_01")
		if err != nil {
			t.Fatalf("warning run: %v", err)
		}
		if rWarn.Severity != store.TriageSeverityWarning || rWarn.HandoffSessionID != "" {
			t.Fatalf("warning must Fail-Safe without handoff: %+v", rWarn)
		}
		sessions, _ := h.store.Sessions().List(ctx)
		if len(sessions) != 0 {
			t.Fatalf("expected 0 handoff sessions after warning, got %d", len(sessions))
		}
		if len(h.notifier.Alerts()) != 1 || h.notifier.Alerts()[0].Severity != "warning" || h.notifier.Alerts()[0].HandoffURL != "" {
			t.Fatalf("unexpected warning alert: %+v", h.notifier.Alerts())
		}

		// 3) critical -> 1 read-only Handoff session (0 extra LLM calls) + alert with HandoffURL.
		callsBeforeCritical := llm.CallCount()
		rCrit, err := h.sched.TriggerNow(ctx, "crn_handoff_01")
		if err != nil {
			t.Fatalf("critical run: %v", err)
		}
		if rCrit.Severity != store.TriageSeverityCritical || rCrit.HandoffSessionID == "" {
			t.Fatalf("expected critical with handoff session, got %+v", rCrit)
		}
		if llm.CallCount() != callsBeforeCritical+1 {
			t.Fatalf("auto-handoff must trigger 0 extra LLM calls: before=%d after=%d", callsBeforeCritical, llm.CallCount())
		}

		sessions, _ = h.store.Sessions().List(ctx)
		if len(sessions) != 1 || sessions[0].ID != rCrit.HandoffSessionID {
			t.Fatalf("expected exactly 1 handoff session, got %d", len(sessions))
		}
		alerts := h.notifier.Alerts()
		if len(alerts) != 2 || alerts[1].Severity != "critical" || !strings.Contains(alerts[1].HandoffURL, rCrit.HandoffSessionID) {
			t.Fatalf("unexpected critical alert: %+v", alerts)
		}
	})

	t.Run("healthy_GC_prunes_aged_and_excess_healthy_but_preserves_warning_critical_and_handoff", func(t *testing.T) {
		ctx := context.Background()
		h := setupCronHarness(t, nil, nil)
		now := h.clock.Now()

		// Seed a session so handoff_session_id references a realistic session.
		if err := h.store.Sessions().Create(ctx, &store.Session{
			ID:        "sess_keep_gc",
			Title:     "Keep Me",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}

		createRun := func(id string, sev store.TriageSeverity, createdAt time.Time, handoffID string) {
			finished := createdAt
			if err := h.store.Triage().CreateRun(ctx, &store.TriageRun{
				ID:                   id,
				OriginKind:           store.TriageOriginCron,
				CronJobID:            "crn_gc_01",
				Severity:             sev,
				NodeIDsJSON:          `["node_1"]`,
				SkillSlugsJSON:       `[]`,
				Objective:            "GC test",
				Status:               store.TriageRunStatusCompleted,
				MaxSteps:             6,
				SuggestedActionsJSON: "[]",
				HandoffSessionID:     handoffID,
				StartedAt:            createdAt,
				FinishedAt:           &finished,
				CreatedAt:            createdAt,
			}); err != nil {
				t.Fatalf("create run %s: %v", id, err)
			}
		}

		// 60 recent healthy runs (within 7d) -> GC should keep top 50 and prune 10.
		for i := 0; i < 60; i++ {
			createRun(fmt.Sprintf("trg_recent_h_%02d", i), store.TriageSeverityHealthy, now.Add(-time.Duration(i+1)*time.Minute), "")
		}
		// 5 aged healthy runs (> 7d) -> all 5 pruned.
		for i := 0; i < 5; i++ {
			createRun(fmt.Sprintf("trg_aged_h_%02d", i), store.TriageSeverityHealthy, now.Add(-8*24*time.Hour-time.Duration(i)*time.Minute), "")
		}
		// 2 aged healthy runs WITH handoff_session_id -> MUST be preserved!
		createRun("trg_aged_h_handoff_1", store.TriageSeverityHealthy, now.Add(-10*24*time.Hour), "sess_keep_gc")
		createRun("trg_aged_h_handoff_2", store.TriageSeverityHealthy, now.Add(-11*24*time.Hour), "sess_keep_gc")

		// Aged warning & critical runs -> MUST be preserved!
		createRun("trg_aged_warn_1", store.TriageSeverityWarning, now.Add(-30*24*time.Hour), "")
		createRun("trg_aged_crit_1", store.TriageSeverityCritical, now.Add(-60*24*time.Hour), "")

		deleted, err := h.sched.RunGC(ctx)
		if err != nil {
			t.Fatalf("RunGC: %v", err)
		}
		if deleted != 15 {
			t.Fatalf("RunGC deleted = %d, want 15 (5 aged + 10 over-quota)", deleted)
		}

		// Verify preserved records.
		for _, keepID := range []string{"trg_aged_h_handoff_1", "trg_aged_h_handoff_2", "trg_aged_warn_1", "trg_aged_crit_1", "trg_recent_h_00", "trg_recent_h_49"} {
			if _, err := h.store.Triage().GetRunByID(ctx, keepID); err != nil {
				t.Fatalf("expected %s to be preserved by GC, got err=%v", keepID, err)
			}
		}
		for _, goneID := range []string{"trg_aged_h_00", "trg_recent_h_59"} {
			if _, err := h.store.Triage().GetRunByID(ctx, goneID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("expected %s to be pruned by GC, got err=%v", goneID, err)
			}
		}
	})
}

// --- P3A-08: CancelJob, Panic Recovery & Leak-Free Graceful Shutdown ---

func TestP3A08_CancelJob_PanicRecovery_AndGracefulShutdownNoLeak(t *testing.T) {
	t.Run("CancelJob_cancels_inflight_run_and_releases_slots", func(t *testing.T) {
		ctx := context.Background()
		llmBlocked := make(chan struct{})
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				close(llmBlocked)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}

		h := setupCronHarness(t, llm, nil)
		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:        "crn_cancel_01",
			Name:      "Cancel Me",
			Enabled:   true,
			CreatedAt: h.clock.Now(),
			UpdatedAt: h.clock.Now(),
		})

		tr, err := h.sched.TriggerAsync(ctx, "crn_cancel_01")
		if err != nil {
			t.Fatalf("TriggerAsync: %v", err)
		}
		if tr.TriageID == "" {
			t.Fatalf("expected non-empty triage_id from TriggerAsync")
		}
		select {
		case <-llmBlocked:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async job to enter LLM")
		}

		if ok := h.sched.CancelJob("crn_cancel_01"); !ok {
			t.Fatalf("expected CancelJob to return true for in-flight job")
		}
		if ok := h.sched.CancelJob("crn_cancel_01"); ok {
			t.Fatalf("expected second CancelJob to return false after completion")
		}

		if h.sched.Status().InFlightCount != 0 {
			t.Fatalf("expected 0 in-flight jobs after CancelJob, got %d", h.sched.Status().InFlightCount)
		}
		snap := h.engine.Limiter().Snapshot()
		if snap.Global != 0 || snap.Cron != 0 {
			t.Fatalf("limiter slot leaked after CancelJob: %+v", snap)
		}
		run, err := h.store.Triage().GetRunByID(ctx, tr.TriageID)
		if err != nil {
			t.Fatalf("GetRunByID: %v", err)
		}
		if run.Status != store.TriageRunStatusCanceled {
			t.Fatalf("persisted triage status = %q, want canceled", run.Status)
		}
	})

	t.Run("panic_in_notifier_and_handoff_is_recovered_without_leaking_slots", func(t *testing.T) {
		ctx := context.Background()
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				return &wire.ChatResponse{
					Model: "gpt-test",
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "Critical outage.\n```json\n{\"severity\":\"critical\",\"suggested_actions\":[]}\n```"},
					},
				}, nil
			},
		}

		h := setupCronHarness(t, llm, func(cfg *Config) {
			cfg.AutoHandoff = func(ctx context.Context, triageRunID string) (string, error) {
				panic("simulated handoff callback panic")
			}
		})
		h.notifier.onAlert = func(notify.CronTriageAlertPayload) {
			panic("simulated notifier callback panic")
		}

		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:                    "crn_panic_01",
			Name:                  "Panic Guard",
			NotifyMinSeverity:     store.CronNotifyMinWarning,
			AutoHandoffOnCritical: true,
			Enabled:               true,
			CreatedAt:             h.clock.Now(),
			UpdatedAt:             h.clock.Now(),
		})

		res, err := h.sched.TriggerNow(ctx, "crn_panic_01")
		if err != nil {
			t.Fatalf("TriggerNow should recover callback panics cleanly: %v", err)
		}
		if res.Status != store.TriageRunStatusCompleted || res.Severity != store.TriageSeverityCritical {
			t.Fatalf("unexpected result after recovered callback panics: %+v", res)
		}
		if h.sched.Status().InFlightCount != 0 {
			t.Fatalf("in-flight job leaked after panic recovery")
		}
		snap := h.engine.Limiter().Snapshot()
		if snap.Global != 0 || snap.Cron != 0 {
			t.Fatalf("limiter slot leaked after panic recovery: %+v", snap)
		}
	})

	t.Run("graceful_shutdown_drains_inflight_jobs_with_no_goroutine_leak", func(t *testing.T) {
		ctx := context.Background()
		entered := make(chan struct{})
		var once sync.Once
		llm := &scriptedLLM{
			handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
				once.Do(func() { close(entered) })
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}

		baseGoroutines := runtime.NumGoroutine()
		h := setupCronHarness(t, llm, func(cfg *Config) {
			cfg.TickInterval = 20 * time.Millisecond
			cfg.GCInterval = 50 * time.Millisecond
		})

		dueNow := h.clock.Now().Add(-1 * time.Minute)
		seedCronJob(t, h.store, &store.CronTriageJob{
			ID:        "crn_shutdown_01",
			Name:      "Shutdown Drain",
			Enabled:   true,
			NextRunAt: &dueNow,
			CreatedAt: dueNow,
			UpdatedAt: dueNow,
		})

		loopCtx, loopCancel := context.WithCancel(ctx)
		defer loopCancel()
		h.sched.Start(loopCtx)

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for scheduled tick to launch job")
		}

		shutCtx, shutCancel := context.WithTimeout(ctx, 5*time.Second)
		defer shutCancel()
		if err := h.sched.Shutdown(shutCtx); err != nil {
			t.Fatalf("Shutdown returned error: %v", err)
		}

		if st := h.sched.Status(); st.Running || st.InFlightCount != 0 {
			t.Fatalf("expected stopped scheduler with 0 in-flight jobs, got %+v", st)
		}
		if snap := h.engine.Limiter().Snapshot(); snap.Global != 0 || snap.Cron != 0 {
			t.Fatalf("expected 0 active slots after shutdown, got %+v", snap)
		}
		if _, err := h.sched.TriggerNow(ctx, "crn_shutdown_01"); !errors.Is(err, ErrSchedulerClosed) {
			t.Fatalf("expected ErrSchedulerClosed after Shutdown, got %v", err)
		}

		// Allow runtime goroutines to settle and ensure no runaway leak.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if runtime.NumGoroutine() <= baseGoroutines+4 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if after := runtime.NumGoroutine(); after > baseGoroutines+4 {
			t.Fatalf("potential goroutine leak after Shutdown: before=%d after=%d", baseGoroutines, after)
		}
	})
}
