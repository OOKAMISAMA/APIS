package triage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestConcurrencyLimiter_TryAcquireCron_YieldsToInteractiveAndCapsAtOne(t *testing.T) {
	lim := NewConcurrencyLimiter(3, 2, 4)

	// 1. Acquire 3 interactive/DSH slots (globalUsed = 3).
	r1, err := lim.TryAcquire(SlotKey{SessionID: "sess_1"})
	if err != nil {
		t.Fatalf("acquire slot 1: %v", err)
	}
	r2, err := lim.TryAcquire(SlotKey{SessionID: "sess_1"})
	if err != nil {
		t.Fatalf("acquire slot 2: %v", err)
	}
	r3, err := lim.TryAcquire(SlotKey{ServiceTokenID: "st_1"})
	if err != nil {
		t.Fatalf("acquire slot 3: %v", err)
	}

	// Cron MUST defer when globalUsed == 3 (reserving 4th slot for emergency human/DSH).
	if _, err := lim.TryAcquireCron(); !errors.Is(err, ErrCronConcurrencyDeferred) {
		t.Fatalf("expected ErrCronConcurrencyDeferred at globalUsed=3, got %v", err)
	}

	// Interactive 4th slot MUST still succeed immediately.
	r4, err := lim.TryAcquire(SlotKey{ServiceTokenID: "st_1"})
	if err != nil {
		t.Fatalf("expected 4th interactive slot to succeed, got %v", err)
	}
	snap := lim.Snapshot()
	if snap.Global != 4 || snap.Cron != 0 {
		t.Fatalf("unexpected snapshot at global=4: %+v", snap)
	}

	// Release two interactive slots -> globalUsed = 2 (< 3).
	r4()
	r3()

	// Cron slot should now succeed (globalUsed -> 3, cronUsed -> 1).
	rc1, err := lim.TryAcquireCron()
	if err != nil {
		t.Fatalf("expected first cron slot to succeed at global=2, got %v", err)
	}
	snap = lim.Snapshot()
	if snap.Global != 3 || snap.Cron != 1 {
		t.Fatalf("unexpected snapshot after cron acquire: %+v", snap)
	}

	// Second concurrent cron MUST defer (cronUsed == 1).
	if _, err := lim.TryAcquireCron(); !errors.Is(err, ErrCronConcurrencyDeferred) {
		t.Fatalf("expected ErrCronConcurrencyDeferred for 2nd cron, got %v", err)
	}

	// Interactive 4th slot MUST still succeed while cron holds 1 of 3.
	r4b, err := lim.TryAcquire(SlotKey{ServiceTokenID: "st_2"})
	if err != nil {
		t.Fatalf("expected interactive slot to acquire 4th slot alongside cron, got %v", err)
	}

	// Idempotent double release must not underflow.
	rc1()
	rc1()
	r4b()
	r2()
	r1()

	snap = lim.Snapshot()
	if snap.Global != 0 || snap.Cron != 0 || len(snap.PerSession) != 0 || len(snap.PerToken) != 0 {
		t.Fatalf("expected zeroed snapshot after full release, got %+v", snap)
	}
}

func TestPrompts_OriginCronSeverityInjectionAndFailSafeParsing(t *testing.T) {
	nodes := []ai.NodeContextInfo{{ID: "node_a", Name: "Web-01", Status: store.NodeStatusOnline}}

	// Non-cron origins MUST remain byte-for-byte identical to BuildSubagentSystemPrompt.
	legacy := BuildSubagentSystemPrompt("prefer concise", nodes, nil, nil)
	for _, origin := range []OriginKind{OriginWebSubagent, OriginExternalMCP, OriginExternalREST} {
		got := BuildSubagentSystemPromptForOrigin(origin, "prefer concise", nodes, nil, nil)
		if got != legacy {
			t.Fatalf("prompt drifted for legacy origin %q", origin)
		}
	}

	// Cron origin MUST append severity output instructions.
	cronPrompt := BuildSubagentSystemPromptForOrigin(OriginCronTriage, "prefer concise", nodes, nil, nil)
	if !strings.HasPrefix(cronPrompt, legacy) {
		t.Fatalf("cron prompt must extend base prompt")
	}
	for _, want := range []string{`"severity"`, `"healthy"`, `"warning"`, `"critical"`} {
		if !strings.Contains(cronPrompt, want) {
			t.Fatalf("cron prompt missing %s", want)
		}
	}

	cases := []struct {
		name     string
		raw      string
		origin   OriginKind
		wantSev  Severity
		wantActs int
	}{
		{
			name:     "fenced_healthy_no_actions",
			raw:      "All checks green.\n```json\n{\"severity\":\"healthy\",\"suggested_actions\":[]}\n```",
			origin:   OriginCronTriage,
			wantSev:  SeverityHealthy,
			wantActs: 0,
		},
		{
			name:     "fenced_critical_with_action",
			raw:      "Disk at 99%.\n```json\n{\"severity\":\"CRITICAL\",\"suggested_actions\":[{\"node_id\":\"node_a\",\"command\":\"journalctl --vacuum-time=3d\",\"reason\":\"free disk\",\"risk_hint\":\"L2\"}]}\n```",
			origin:   OriginCronTriage,
			wantSev:  SeverityCritical,
			wantActs: 1,
		},
		{
			name:     "pure_json_severity_only",
			raw:      `{"severity":"healthy"}`,
			origin:   OriginCronTriage,
			wantSev:  SeverityHealthy,
			wantActs: 0,
		},
		{
			name:     "missing_severity_failsafe_warning",
			raw:      "CPU looks okay without json block.",
			origin:   OriginCronTriage,
			wantSev:  SeverityWarning,
			wantActs: 0,
		},
		{
			name:     "invalid_severity_failsafe_warning",
			raw:      "Summary\n```json\n{\"severity\":\"ok_all_good\",\"suggested_actions\":[]}\n```",
			origin:   OriginCronTriage,
			wantSev:  SeverityWarning,
			wantActs: 0,
		},
		{
			name:     "malformed_json_failsafe_warning",
			raw:      "Summary\n```json\n{\"severity\":\n```",
			origin:   OriginCronTriage,
			wantSev:  SeverityWarning,
			wantActs: 0,
		},
		{
			name:     "non_cron_origin_ignores_severity",
			raw:      "Done\n```json\n{\"severity\":\"critical\",\"suggested_actions\":[]}\n```",
			origin:   OriginWebSubagent,
			wantSev:  SeverityNone,
			wantActs: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			summary, actions, sev := ExtractStructuredReportWithSeverity(tc.raw, tc.origin)
			if sev != tc.wantSev {
				t.Fatalf("severity = %q, want %q (summary=%q)", sev, tc.wantSev, summary)
			}
			if len(actions) != tc.wantActs {
				t.Fatalf("actions len = %d, want %d", len(actions), tc.wantActs)
			}
			if tc.origin == OriginCronTriage && strings.TrimSpace(summary) == "" {
				t.Fatalf("expected non-empty summary for cron triage")
			}
		})
	}
}

func TestEngine_CronTriage_L1Lock_SlotYield_AndSeverityFailSafe(t *testing.T) {
	ctx := context.Background()
	disp := newMockDispatcher()
	llm := &scriptedLLM{
		handler: func(ctx context.Context, callIdx int, req wire.ChatRequest) (*wire.ChatResponse, error) {
			switch callIdx {
			case 0:
				return &wire.ChatResponse{
					Model: "gpt-test",
					Blocks: []wire.ContentBlock{
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_l2",
							ToolName:   ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_a","command":"systemctl restart nginx"}`,
						},
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_l3",
							ToolName:   ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_a","command":"rm -rf /"}`,
						},
						{
							Type:       wire.BlockTypeToolCall,
							ToolCallID: "tc_l1",
							ToolName:   ExecuteCommandToolName,
							Arguments:  `{"node_id":"node_a","command":"df -h"}`,
						},
					},
				}, nil
			default:
				// Intentionally omit severity to verify Fail-Safe -> warning.
				return &wire.ChatResponse{
					Model: "gpt-test",
					Blocks: []wire.ContentBlock{
						{Type: wire.BlockTypeText, Text: "Disk inspection completed without explicit severity block."},
					},
				}, nil
			}
		},
	}

	st, eng := setupTestEnv(t, llm, disp)

	// Occupy 3 interactive slots -> cron Engine.Run MUST immediately yield with ErrCronConcurrencyDeferred.
	r1, _ := eng.Limiter().TryAcquire(SlotKey{SessionID: "s1"})
	r2, _ := eng.Limiter().TryAcquire(SlotKey{SessionID: "s1"})
	r3, _ := eng.Limiter().TryAcquire(SlotKey{ServiceTokenID: "st1"})
	_, err := eng.Run(ctx, RunRequest{
		Origin:    OriginCronTriage,
		CronJobID: "crn_test_01",
		NodeIDs:   []string{"node_a"},
		Objective: "Check disk usage",
	})
	if !errors.Is(err, ErrCronConcurrencyDeferred) {
		t.Fatalf("expected ErrCronConcurrencyDeferred, got %v", err)
	}
	if llm.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls when deferred, got %d", llm.CallCount())
	}
	r3()

	// Now globalUsed == 2 -> cron run should proceed, block L2/L3, run L1, and Fail-Safe severity to warning.
	res, err := eng.Run(ctx, RunRequest{
		Origin:     OriginCronTriage,
		CronJobID:  "crn_test_01",
		ActorLabel: "cron:disk-check",
		NodeIDs:    []string{"node_a"},
		Objective:  "Check disk usage",
	})
	r2()
	r1()
	if err != nil {
		t.Fatalf("cron Engine.Run failed: %v", err)
	}
	if res.Status != StatusCompleted {
		t.Fatalf("status = %q, want completed", res.Status)
	}
	if res.Severity != SeverityWarning {
		t.Fatalf("severity = %q, want warning (fail-safe)", res.Severity)
	}
	if disp.DispatchCount() != 1 {
		t.Fatalf("expected exactly 1 L1 dispatch (L2 & L3 blocked), got %d", disp.DispatchCount())
	}

	persisted, err := st.Triage().GetRunByID(ctx, res.TriageID)
	if err != nil {
		t.Fatalf("GetRunByID: %v", err)
	}
	if persisted.OriginKind != store.TriageOriginCron || persisted.CronJobID != "crn_test_01" || persisted.Severity != store.TriageSeverityWarning {
		t.Fatalf("unexpected persisted cron triage run: origin=%q cron_job_id=%q severity=%q",
			persisted.OriginKind, persisted.CronJobID, persisted.Severity)
	}

	snap := eng.Limiter().Snapshot()
	if snap.Global != 0 || snap.Cron != 0 {
		t.Fatalf("expected 0 active slots after cron run finished, got %+v", snap)
	}
}
