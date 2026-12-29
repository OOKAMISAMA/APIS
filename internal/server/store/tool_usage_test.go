package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func openToolUsageTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	st, err := OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite(:memory:) failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func intPtr(v int) *int { return &v }

func TestToolUsage_RecordBatchNormalizationAndDailyUpsert(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	// Empty batch is a clean no-op.
	if err := repo.RecordToolUsageBatch(ctx, nil); err != nil {
		t.Fatalf("RecordToolUsageBatch(nil) failed: %v", err)
	}
	if err := repo.RecordToolUsageBatch(ctx, []ToolUsageEvent{}); err != nil {
		t.Fatalf("RecordToolUsageBatch(empty) failed: %v", err)
	}

	ts := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()

	// Record events testing clamping, default normalization, command_key sanitization,
	// and daily WITHOUT ROWID accumulation.
	batch := []ToolUsageEvent{
		{
			OccurredAt:     ts,
			Origin:         "", // defaults to web
			ToolCategory:   ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "DOCKER LOGS", // lowercased to "docker logs"
			GuardTier:      "L2",          // lowercased to "l2"
			Decision:       ToolDecisionApproved,
			Status:         ToolStatusOK,
			ErrorCode:      "exit_nonzero", // cleared because status == ok
			ExitCode:       intPtr(0),
			DurationMS:     -150, // clamped to 0
			ApprovalWaitMS: 12000,
		},
		{
			OccurredAt:     ts + 1000,
			DayUTC:         "2026-12-28",
			Origin:         ToolUsageOriginWeb,
			ToolCategory:   ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "docker logs",
			GuardTier:      ToolGuardTierL2,
			Decision:       ToolDecisionApproved,
			Status:         ToolStatusOK,
			ExitCode:       intPtr(0),
			DurationMS:     800,
			ApprovalWaitMS: 6000,
		},
		{
			// Defense-in-depth: raw command with secrets in CommandKey must NOT persist verbatim.
			OccurredAt:     ts + 2000,
			Origin:         "invalid_origin", // defaults to web
			ToolCategory:   ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "curl -H 'Authorization: Bearer sk-secret-123' https://10.0.0.1",
			GuardTier:      "invalid_tier", // defaults to none
			Decision:       "invalid_dec",  // defaults to direct
			Status:         ToolStatusError,
			ErrorCode:      "stderr: fatal secret=abc123", // normalized to unknown_error
			DurationMS:     500,
			ApprovalWaitMS: -99, // clamped to 0
		},
		{
			// Non-exec tool must clear CommandKey and ExitCode.
			OccurredAt:   ts + 3000,
			Origin:       ToolUsageOriginMCP,
			ToolCategory: ToolCategoryLogInspect,
			ToolName:     "inspect_log_attachment",
			CommandKey:   "should_be_cleared",
			ExitCode:     intPtr(1),
			Status:       "cancelled", // normalized to canceled
			ErrorCode:    "",          // normalized to unknown_error
			DurationMS:   250,
		},
	}

	if err := repo.RecordToolUsageBatch(ctx, batch); err != nil {
		t.Fatalf("RecordToolUsageBatch failed: %v", err)
	}

	// Verify daily upsert accumulated the two identical "docker logs" rows.
	var (
		callCount         int64
		errorCount        int64
		totalDurMS        int64
		maxDurMS          int64
		totalWaitMS       int64
		approvalWaitCount int64
	)
	if err := st.db.QueryRowContext(ctx, `
		SELECT call_count, error_count, total_duration_ms, max_duration_ms,
		       total_approval_wait_ms, approval_wait_count
		FROM tool_usage_daily
		WHERE day_utc = '2026-12-28' AND origin = 'web' AND tool_category = 'exec'
		  AND tool_name = 'run_command' AND command_key = 'docker logs'
		  AND node_id = '' AND decision = 'approved' AND status = 'ok'`,
	).Scan(&callCount, &errorCount, &totalDurMS, &maxDurMS, &totalWaitMS, &approvalWaitCount); err != nil {
		t.Fatalf("query tool_usage_daily: %v", err)
	}
	if callCount != 2 || errorCount != 0 || totalDurMS != 800 || maxDurMS != 800 || totalWaitMS != 18000 || approvalWaitCount != 2 {
		t.Fatalf("daily accumulation mismatch: calls=%d errs=%d totalDur=%d maxDur=%d totalWait=%d waitCnt=%d",
			callCount, errorCount, totalDurMS, maxDurMS, totalWaitMS, approvalWaitCount)
	}

	// Verify raw command and raw stderr never entered tool_usage_events.
	var leaked int
	if err := st.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM tool_usage_events
		WHERE command_key LIKE '%sk-secret%' OR error_code LIKE '%secret%' OR command_key = 'should_be_cleared'`,
	).Scan(&leaked); err != nil {
		t.Fatalf("check leaked rows: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("found %d leaked raw command/stderr rows in tool_usage_events", leaked)
	}

	// Verify top errors normalized unlisted error_code to unknown_error.
	topErrors, err := repo.GetToolTopErrors(ctx, ToolUsageFilter{FromDay: "2026-12-28", ToDay: "2026-12-28"}, 10)
	if err != nil {
		t.Fatalf("GetToolTopErrors failed: %v", err)
	}
	if len(topErrors) != 2 {
		t.Fatalf("topErrors len = %d, want 2: %+v", len(topErrors), topErrors)
	}
	for _, te := range topErrors {
		if te.ErrorCode != ToolErrorCodeUnknown {
			t.Fatalf("expected error_code=%q, got %+v", ToolErrorCodeUnknown, te)
		}
		if te.ToolName == "run_command" && te.CommandKey != "other" {
			t.Fatalf("expected sanitized command_key='other', got %+v", te)
		}
		if te.ToolName == "inspect_log_attachment" && te.CommandKey != "" {
			t.Fatalf("expected empty command_key for log_inspect, got %+v", te)
		}
	}
}

func TestToolUsage_SummaryP95AndPruningGracefulDegradation(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	// Empty DB: P95 must be nil and rates 0 (no NaN).
	emptySum, err := repo.GetToolUsageSummary(ctx, ToolUsageFilter{FromDay: "2026-12-20", ToDay: "2026-12-28"})
	if err != nil {
		t.Fatalf("GetToolUsageSummary empty failed: %v", err)
	}
	if emptySum.TotalCalls != 0 || emptySum.P95DurationMS != nil || emptySum.SuccessRate != 0 {
		t.Fatalf("unexpected empty summary: %+v", emptySum)
	}

	// Day 1 (2026-12-20): 20 exec calls with durations 100..2000 step 100 -> nearest-rank P95 = 1900.
	day1Base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day2Base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	batch := make([]ToolUsageEvent, 0, 25)
	for i := 1; i <= 20; i++ {
		decision := ToolDecisionAutoAllow
		status := ToolStatusOK
		errCode := ""
		waitMS := int64(0)
		if i > 16 && i <= 18 {
			decision = ToolDecisionApproved
			waitMS = 10000
		} else if i == 19 {
			decision = ToolDecisionRejected
			status = ToolStatusError
			errCode = ToolErrorCodeApprovalRejected
			waitMS = 16000
		} else if i == 20 {
			decision = ToolDecisionBlocked
			status = ToolStatusBlocked
			errCode = ToolErrorCodeBlockedL3
		}
		batch = append(batch, ToolUsageEvent{
			OccurredAt:     day1Base.Add(time.Duration(i) * time.Second).UnixMilli(),
			DayUTC:         "2026-12-20",
			SessionID:      "sess_p95",
			NodeID:         "node_1",
			Origin:         ToolUsageOriginWeb,
			ToolCategory:   ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "df",
			GuardTier:      ToolGuardTierL1,
			Decision:       decision,
			Status:         status,
			ErrorCode:      errCode,
			DurationMS:     int64(i * 100),
			ApprovalWaitMS: waitMS,
		})
	}
	// Day 2 (2026-12-28): 5 non-exec skill calls (durations 50, 100, 150, 200, 500 -> P95 = 500).
	day2Durs := []int64{50, 100, 150, 200, 500}
	for i, dur := range day2Durs {
		batch = append(batch, ToolUsageEvent{
			OccurredAt:   day2Base.Add(time.Duration(i) * time.Second).UnixMilli(),
			DayUTC:       "2026-12-28",
			SessionID:    "sess_p95",
			Origin:       ToolUsageOriginWeb,
			ToolCategory: ToolCategorySkill,
			ToolName:     "load_skill",
			Decision:     ToolDecisionDirect,
			Status:       ToolStatusOK,
			DurationMS:   dur,
		})
	}
	if err := repo.RecordToolUsageBatch(ctx, batch); err != nil {
		t.Fatalf("RecordToolUsageBatch failed: %v", err)
	}

	// Verify Day 1 exact KPIs & P95 = 1900.
	sumDay1, err := repo.GetToolUsageSummary(ctx, ToolUsageFilter{FromDay: "2026-12-20", ToDay: "2026-12-20"})
	if err != nil {
		t.Fatalf("GetToolUsageSummary day1 failed: %v", err)
	}
	if sumDay1.TotalCalls != 20 || sumDay1.OKCalls != 18 || sumDay1.ErrorCalls != 2 ||
		sumDay1.ExecCalls != 20 || sumDay1.AutoAllowCount != 16 || sumDay1.GuardInterventionCount != 4 ||
		sumDay1.AvgDurationMS != 1050 || sumDay1.AvgApprovalWaitMS != 12000 {
		t.Fatalf("day1 summary mismatch: %+v", sumDay1)
	}
	assertFloatAlmostEqual(t, "day1 success_rate", sumDay1.SuccessRate, 18.0/20.0)
	assertFloatAlmostEqual(t, "day1 auto_allow_rate", sumDay1.AutoAllowRate, 16.0/20.0)
	assertFloatAlmostEqual(t, "day1 guard_intervention_rate", sumDay1.GuardInterventionRate, 4.0/20.0)
	if sumDay1.P95DurationMS == nil || *sumDay1.P95DurationMS != 1900 {
		t.Fatalf("day1 P95DurationMS = %v, want 1900", sumDay1.P95DurationMS)
	}

	// Prune Day 1 detail events in batches of 7 (cutoff = 2026-12-25): expect 7, 7, 6, 0.
	if _, err := repo.PruneToolUsageEvents(ctx, 0, 10); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("PruneToolUsageEvents(cutoff=0) expected ErrInvalidInput, got %v", err)
	}
	cutoffMS := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC).UnixMilli()
	wantPruned := []int64{7, 7, 6, 0}
	for i, want := range wantPruned {
		deleted, err := repo.PruneToolUsageEvents(ctx, cutoffMS, 7)
		if err != nil {
			t.Fatalf("PruneToolUsageEvents pass %d failed: %v", i+1, err)
		}
		if deleted != want {
			t.Fatalf("PruneToolUsageEvents pass %d = %d, want %d", i+1, deleted, want)
		}
	}

	// Day 1 daily aggregates MUST remain completely intact, while P95 degrades gracefully to nil!
	sumDay1AfterPrune, err := repo.GetToolUsageSummary(ctx, ToolUsageFilter{FromDay: "2026-12-20", ToDay: "2026-12-20"})
	if err != nil {
		t.Fatalf("GetToolUsageSummary day1 after prune failed: %v", err)
	}
	if sumDay1AfterPrune.TotalCalls != 20 || sumDay1AfterPrune.AvgDurationMS != 1050 {
		t.Fatalf("day1 daily totals damaged by prune: %+v", sumDay1AfterPrune)
	}
	if sumDay1AfterPrune.P95DurationMS != nil {
		t.Fatalf("day1 P95DurationMS after prune = %d, want nil", *sumDay1AfterPrune.P95DurationMS)
	}

	// Multi-day window [2026-12-20..2026-12-28] partially pruned (5 events < 25 daily calls) -> P95 degrades to nil!
	sumSpan, err := repo.GetToolUsageSummary(ctx, ToolUsageFilter{FromDay: "2026-12-20", ToDay: "2026-12-28"})
	if err != nil {
		t.Fatalf("GetToolUsageSummary span failed: %v", err)
	}
	if sumSpan.TotalCalls != 25 || sumSpan.P95DurationMS != nil {
		t.Fatalf("partially pruned span expected total=25 p95=nil, got total=%d p95=%v", sumSpan.TotalCalls, sumSpan.P95DurationMS)
	}

	// Day 2 window (fully retained) -> P95 is still computed accurately (500ms)!
	sumDay2, err := repo.GetToolUsageSummary(ctx, ToolUsageFilter{FromDay: "2026-12-28", ToDay: "2026-12-28"})
	if err != nil {
		t.Fatalf("GetToolUsageSummary day2 failed: %v", err)
	}
	if sumDay2.TotalCalls != 5 || sumDay2.P95DurationMS == nil || *sumDay2.P95DurationMS != 500 {
		t.Fatalf("day2 summary mismatch: total=%d p95=%v", sumDay2.TotalCalls, sumDay2.P95DurationMS)
	}
}

func TestToolUsage_MultiDimQueriesNodeFallbackAndLimitClamping(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	if err := st.Nodes().Create(ctx, &Node{
		ID:         "node_live",
		Name:       "edge-sg-01",
		SecretHash: "hash_live",
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node_live: %v", err)
	}
	if err := st.Nodes().Create(ctx, &Node{
		ID:         "node_gone",
		Name:       "retired-node",
		SecretHash: "hash_gone",
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("create node_gone: %v", err)
	}

	day1 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC).UnixMilli()
	day2 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()

	events := []ToolUsageEvent{
		// Exec events across all 5 guard decisions + 2 nodes
		{OccurredAt: day1, DayUTC: "2026-12-27", NodeID: "node_live", Origin: ToolUsageOriginWeb, ToolCategory: ToolCategoryExec, ToolName: "run_command", CommandKey: "docker logs", GuardTier: ToolGuardTierL1, Decision: ToolDecisionAutoAllow, Status: ToolStatusOK, DurationMS: 200},
		{OccurredAt: day1 + 1, DayUTC: "2026-12-27", NodeID: "node_live", Origin: ToolUsageOriginWeb, ToolCategory: ToolCategoryExec, ToolName: "run_command", CommandKey: "docker logs", GuardTier: ToolGuardTierL2, Decision: ToolDecisionApproved, Status: ToolStatusOK, DurationMS: 400, ApprovalWaitMS: 5000},
		{OccurredAt: day1 + 2, DayUTC: "2026-12-27", NodeID: "node_live", Origin: ToolUsageOriginWeb, ToolCategory: ToolCategoryExec, ToolName: "run_command", CommandKey: "docker logs", GuardTier: ToolGuardTierL2, Decision: ToolDecisionRejected, Status: ToolStatusError, ErrorCode: ToolErrorCodeApprovalRejected, DurationMS: 0, ApprovalWaitMS: 3000},
		{OccurredAt: day2, DayUTC: "2026-12-28", NodeID: "node_gone", Origin: ToolUsageOriginWeb, ToolCategory: ToolCategoryExec, ToolName: "run_command", CommandKey: "systemctl restart", GuardTier: ToolGuardTierL2, Decision: ToolDecisionExpired, Status: ToolStatusTimeout, ErrorCode: ToolErrorCodeApprovalExpired, DurationMS: 0, ApprovalWaitMS: 60000},
		{OccurredAt: day2 + 1, DayUTC: "2026-12-28", NodeID: "node_gone", Origin: ToolUsageOriginMCP, ToolCategory: ToolCategoryExec, ToolName: "run_command", CommandKey: "rm", GuardTier: ToolGuardTierL3, Decision: ToolDecisionBlocked, Status: ToolStatusBlocked, ErrorCode: ToolErrorCodeBlockedL3, DurationMS: 5},
		{OccurredAt: day2 + 2, DayUTC: "2026-12-28", NodeID: "node_gone", Origin: ToolUsageOriginMCP, ToolCategory: ToolCategoryExec, ToolName: "run_command", CommandKey: "rm", GuardTier: ToolGuardTierL3, Decision: ToolDecisionBlocked, Status: ToolStatusBlocked, ErrorCode: ToolErrorCodeBlockedL3, DurationMS: 5},
		// Non-exec tool events (empty command_key, empty node_id)
		{OccurredAt: day2 + 3, DayUTC: "2026-12-28", Origin: ToolUsageOriginWeb, ToolCategory: ToolCategoryLogInspect, ToolName: "inspect_log_attachment", Decision: ToolDecisionDirect, Status: ToolStatusOK, DurationMS: 50},
		{OccurredAt: day2 + 4, DayUTC: "2026-12-28", Origin: ToolUsageOriginTriage, ToolCategory: ToolCategorySubagent, ToolName: "subagent_triage", Decision: ToolDecisionDirect, Status: ToolStatusError, ErrorCode: ToolErrorCodeToolInternal, DurationMS: 1200},
	}
	if err := repo.RecordToolUsageBatch(ctx, events); err != nil {
		t.Fatalf("RecordToolUsageBatch failed: %v", err)
	}

	// Delete node_gone to test graceful fallback to node_id.
	if err := st.Nodes().Delete(ctx, "node_gone"); err != nil {
		t.Fatalf("delete node_gone: %v", err)
	}

	fullFilter := ToolUsageFilter{FromDay: "2026-12-27", ToDay: "2026-12-28"}

	// 1. Daily trend grouped by (day_utc, tool_category).
	daily, err := repo.GetToolUsageDaily(ctx, fullFilter)
	if err != nil {
		t.Fatalf("GetToolUsageDaily failed: %v", err)
	}
	if len(daily) != 4 {
		t.Fatalf("daily len = %d, want 4: %+v", len(daily), daily)
	}
	if daily[0].DayUTC != "2026-12-27" || daily[0].ToolCategory != ToolCategoryExec || daily[0].CallCount != 3 || daily[0].ErrorCount != 1 {
		t.Fatalf("daily[0] mismatch: %+v", daily[0])
	}

	// 2. Guard funnel (strictly exec).
	funnel, err := repo.GetToolGuardFunnel(ctx, fullFilter)
	if err != nil {
		t.Fatalf("GetToolGuardFunnel failed: %v", err)
	}
	if funnel.AutoAllow != 1 || funnel.Approved != 1 || funnel.Rejected != 1 || funnel.Expired != 1 || funnel.Blocked != 2 {
		t.Fatalf("funnel mismatch: %+v", funnel)
	}
	// Non-exec category filter on guard funnel returns zeros.
	nonExecFunnel, err := repo.GetToolGuardFunnel(ctx, ToolUsageFilter{FromDay: "2026-12-27", ToDay: "2026-12-28", ToolCategory: ToolCategorySkill})
	if err != nil {
		t.Fatalf("GetToolGuardFunnel(skill) failed: %v", err)
	}
	if *nonExecFunnel != (ToolGuardFunnel{}) {
		t.Fatalf("expected zero funnel for skill category, got %+v", nonExecFunnel)
	}

	// 3. Top commands (must exclude empty command_key from non-exec tools).
	topCmds, err := repo.GetToolTopCommands(ctx, fullFilter, 10)
	if err != nil {
		t.Fatalf("GetToolTopCommands failed: %v", err)
	}
	if len(topCmds) != 3 {
		t.Fatalf("topCmds len = %d, want 3: %+v", len(topCmds), topCmds)
	}
	// docker logs: 3 calls (2 ok, 1 error), 2 approvals (approved + rejected), avg duration = 600/3 = 200ms
	if topCmds[0].CommandKey != "docker logs" || topCmds[0].CallCount != 3 || topCmds[0].OKCount != 2 || topCmds[0].ApprovalCount != 2 || topCmds[0].AvgDurationMS != 200 {
		t.Fatalf("topCmds[0] mismatch: %+v", topCmds[0])
	}
	assertFloatAlmostEqual(t, "docker logs success_rate", topCmds[0].SuccessRate, 2.0/3.0)
	assertFloatAlmostEqual(t, "docker logs approval_rate", topCmds[0].ApprovalRate, 2.0/3.0)

	// 4. Top errors (non-ok only, grouped by tool_name, command_key, error_code).
	topErrs, err := repo.GetToolTopErrors(ctx, fullFilter, 10)
	if err != nil {
		t.Fatalf("GetToolTopErrors failed: %v", err)
	}
	if len(topErrs) != 4 {
		t.Fatalf("topErrs len = %d, want 4: %+v", len(topErrs), topErrs)
	}
	if topErrs[0].CommandKey != "rm" || topErrs[0].ErrorCode != ToolErrorCodeBlockedL3 || topErrs[0].Count != 2 {
		t.Fatalf("topErrs[0] mismatch: %+v", topErrs[0])
	}

	// 5. Top nodes (LEFT JOIN nodes; deleted node falls back to node_id).
	topNodes, err := repo.GetToolTopNodes(ctx, fullFilter, 10)
	if err != nil {
		t.Fatalf("GetToolTopNodes failed: %v", err)
	}
	if len(topNodes) != 2 {
		t.Fatalf("topNodes len = %d, want 2: %+v", len(topNodes), topNodes)
	}
	// Both have 3 calls -> deterministic tie-break by node_id ASC: node_gone, node_live.
	if topNodes[0].NodeID != "node_gone" || !topNodes[0].NodeDeleted || topNodes[0].NodeName != "node_gone" || topNodes[0].ErrorCount != 3 {
		t.Fatalf("topNodes[0] (deleted) mismatch: %+v", topNodes[0])
	}
	if topNodes[1].NodeID != "node_live" || topNodes[1].NodeDeleted || topNodes[1].NodeName != "edge-sg-01" || topNodes[1].ErrorCount != 1 {
		t.Fatalf("topNodes[1] (live) mismatch: %+v", topNodes[1])
	}

	// 6. Origin + NodeID filters.
	mcpNodes, err := repo.GetToolTopNodes(ctx, ToolUsageFilter{FromDay: "2026-12-27", ToDay: "2026-12-28", Origin: ToolUsageOriginMCP}, 10)
	if err != nil {
		t.Fatalf("GetToolTopNodes(origin=mcp) failed: %v", err)
	}
	if len(mcpNodes) != 1 || mcpNodes[0].NodeID != "node_gone" || mcpNodes[0].CallCount != 2 {
		t.Fatalf("mcp filtered nodes mismatch: %+v", mcpNodes)
	}

	// 7. Limit clamping: insert 60 distinct command_keys, verify limit=0 -> 20, limit=999 -> 50, limit=5 -> 5.
	many := make([]ToolUsageEvent, 0, 60)
	for i := 0; i < 60; i++ {
		many = append(many, ToolUsageEvent{
			OccurredAt:   day2 + int64(100+i),
			DayUTC:       "2026-12-29",
			Origin:       ToolUsageOriginWeb,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   fmt.Sprintf("cmd-%02d", i),
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			DurationMS:   10,
		})
	}
	if err := repo.RecordToolUsageBatch(ctx, many); err != nil {
		t.Fatalf("RecordToolUsageBatch 60 cmds failed: %v", err)
	}
	day3Filter := ToolUsageFilter{FromDay: "2026-12-29", ToDay: "2026-12-29"}
	if got, err := repo.GetToolTopCommands(ctx, day3Filter, 0); err != nil || len(got) != 20 {
		t.Fatalf("limit=0 expected 20 items, got len=%d err=%v", len(got), err)
	}
	if got, err := repo.GetToolTopCommands(ctx, day3Filter, 999); err != nil || len(got) != 50 {
		t.Fatalf("limit=999 expected clamped 50 items, got len=%d err=%v", len(got), err)
	}
	if got, err := repo.GetToolTopCommands(ctx, day3Filter, 5); err != nil || len(got) != 5 {
		t.Fatalf("limit=5 expected 5 items, got len=%d err=%v", len(got), err)
	}

	// 8. Invalid filter parameters rejected with ErrInvalidInput.
	badFilters := []ToolUsageFilter{
		{FromDay: "2026-13-40"},
		{ToDay: "not-a-date"},
		{FromDay: "2026-12-29", ToDay: "2026-12-20"},
		{FromDay: "2025-12-27", ToDay: "2026-12-28"}, // 366d > 365d
		{FromDay: "2025-01-01", ToDay: "2026-12-31"}, // > 365d
		{Origin: "invalid_origin"},
		{ToolCategory: "invalid_category"},
	}
	for i, bf := range badFilters {
		if _, err := repo.GetToolUsageSummary(ctx, bf); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("badFilter[%d] (%+v) expected ErrInvalidInput, got %v", i, bf, err)
		}
	}
}

func TestToolUsage_SaturatingInt64AntiOverflow(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	nearMax := int64(math.MaxInt64) - 10
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO tool_usage_daily (
			day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status,
			call_count, error_count, total_duration_ms, max_duration_ms,
			total_approval_wait_ms, approval_wait_count
		) VALUES (
			'2026-12-28', 'web', 'exec', 'run_command', 'docker ps', 'node_sat', 'approved', 'error',
			?, ?, ?, ?, ?, ?
		)`,
		nearMax, nearMax, nearMax, nearMax, nearMax, nearMax,
	); err != nil {
		t.Fatalf("seed near-max tool_usage_daily row: %v", err)
	}

	ts := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	if err := repo.RecordToolUsageBatch(ctx, []ToolUsageEvent{
		{
			OccurredAt:     ts,
			DayUTC:         "2026-12-28",
			NodeID:         "node_sat",
			Origin:         ToolUsageOriginWeb,
			ToolCategory:   ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "docker ps",
			GuardTier:      ToolGuardTierL2,
			Decision:       ToolDecisionApproved,
			Status:         ToolStatusError,
			ErrorCode:      ToolErrorCodeExitNonZero,
			DurationMS:     500,
			ApprovalWaitMS: 500,
		},
	}); err != nil {
		t.Fatalf("RecordToolUsageBatch into near-max row failed: %v", err)
	}

	var storedType string
	var storedDur, storedWait int64
	if err := st.db.QueryRowContext(ctx, `
		SELECT typeof(total_duration_ms), total_duration_ms, total_approval_wait_ms
		FROM tool_usage_daily
		WHERE day_utc = '2026-12-28' AND command_key = 'docker ps'`,
	).Scan(&storedType, &storedDur, &storedWait); err != nil {
		t.Fatalf("query saturated row: %v", err)
	}
	if storedType != "integer" || storedDur != math.MaxInt64 || storedWait != math.MaxInt64 {
		t.Fatalf("saturation failed: typeof=%q dur=%d wait=%d, want integer/MaxInt64", storedType, storedDur, storedWait)
	}

	// Add a second MaxInt64 row so SUM/TOTAL across rows exceeds int64 and would overflow without saturatingInt64.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO tool_usage_daily (
			day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status,
			call_count, error_count, total_duration_ms, max_duration_ms,
			total_approval_wait_ms, approval_wait_count
		) VALUES (
			'2026-12-28', 'mcp', 'exec', 'run_command', 'docker ps', 'node_sat', 'approved', 'error',
			?, ?, ?, ?, ?, ?
		)`,
		int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64),
	); err != nil {
		t.Fatalf("seed second MaxInt64 row: %v", err)
	}

	filter := ToolUsageFilter{FromDay: "2026-12-28", ToDay: "2026-12-28"}
	sum, err := repo.GetToolUsageSummary(ctx, filter)
	if err != nil {
		t.Fatalf("GetToolUsageSummary on overflow rows failed: %v", err)
	}
	if sum.TotalCalls != math.MaxInt64 || sum.ErrorCalls != math.MaxInt64 {
		t.Fatalf("summary saturation mismatch: %+v", sum)
	}

	daily, err := repo.GetToolUsageDaily(ctx, filter)
	if err != nil || len(daily) != 1 || daily[0].CallCount != math.MaxInt64 {
		t.Fatalf("daily saturation mismatch: daily=%+v err=%v", daily, err)
	}

	funnel, err := repo.GetToolGuardFunnel(ctx, filter)
	if err != nil || funnel.Approved != math.MaxInt64 {
		t.Fatalf("funnel saturation mismatch: funnel=%+v err=%v", funnel, err)
	}

	topCmds, err := repo.GetToolTopCommands(ctx, filter, 10)
	if err != nil || len(topCmds) != 1 || topCmds[0].CallCount != math.MaxInt64 {
		t.Fatalf("topCommands saturation mismatch: %+v err=%v", topCmds, err)
	}

	topNodes, err := repo.GetToolTopNodes(ctx, filter, 10)
	if err != nil || len(topNodes) != 1 || topNodes[0].CallCount != math.MaxInt64 {
		t.Fatalf("topNodes saturation mismatch: %+v err=%v", topNodes, err)
	}
}

func TestToolUsage_ConcurrentWritesAndReads(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	baseMS := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	const (
		writers         = 4
		batchesPerWrite = 10
		eventsPerBatch  = 5
	)

	var wg sync.WaitGroup
	errCh := make(chan error, writers+4)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for b := 0; b < batchesPerWrite; b++ {
				events := make([]ToolUsageEvent, 0, eventsPerBatch)
				for e := 0; e < eventsPerBatch; e++ {
					events = append(events, ToolUsageEvent{
						OccurredAt:   baseMS + int64(workerID*1000+b*10+e),
						DayUTC:       "2026-12-28",
						NodeID:       fmt.Sprintf("node_%d", workerID),
						Origin:       ToolUsageOriginWeb,
						ToolCategory: ToolCategoryExec,
						ToolName:     "run_command",
						CommandKey:   "docker ps",
						GuardTier:    ToolGuardTierL1,
						Decision:     ToolDecisionAutoAllow,
						Status:       ToolStatusOK,
						DurationMS:   int64(10 + e),
					})
				}
				if err := repo.RecordToolUsageBatch(ctx, events); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}

	filter := ToolUsageFilter{FromDay: "2026-12-28", ToDay: "2026-12-28"}
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if _, err := repo.GetToolUsageSummary(ctx, filter); err != nil {
					errCh <- err
					return
				}
				if _, err := repo.GetToolUsageDaily(ctx, filter); err != nil {
					errCh <- err
					return
				}
				if _, err := repo.GetToolTopCommands(ctx, filter, 10); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent tool usage error: %v", err)
	}

	wantTotal := int64(writers * batchesPerWrite * eventsPerBatch)
	sum, err := repo.GetToolUsageSummary(ctx, filter)
	if err != nil {
		t.Fatalf("final GetToolUsageSummary failed: %v", err)
	}
	if sum.TotalCalls != wantTotal {
		t.Fatalf("final TotalCalls = %d, want %d", sum.TotalCalls, wantTotal)
	}
}

func TestToolUsage_H01AndM01_IdentifierAndCommandKeySanitization(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	ts := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC).UnixMilli()
	oversized := strings.Repeat("A", 100_000)

	adversarialBatch := []ToolUsageEvent{
		{
			OccurredAt:   ts,
			DayUTC:       "2026-12-29",
			SessionID:    oversized,
			NodeID:       oversized,
			Origin:       ToolUsageOriginMCP,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "sk-live-secret-998877",
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			DurationMS:   10,
		},
		{
			OccurredAt:   ts + 1,
			DayUTC:       "2026-12-29",
			SessionID:    "sess with spaces",
			NodeID:       "node/with/slash",
			Origin:       ToolUsageOriginMCP,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "10.244.12.88",
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			DurationMS:   15,
		},
		{
			OccurredAt:   ts + 2,
			DayUTC:       "2026-12-29",
			SessionID:    "sess_valid_1",
			NodeID:       "node_valid:01",
			Origin:       ToolUsageOriginWeb,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "kubectl secret-ns",
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			DurationMS:   20,
		},
		{
			OccurredAt:   ts + 3,
			DayUTC:       "2026-12-29",
			SessionID:    "sess_valid_1",
			NodeID:       "node_valid:01",
			Origin:       ToolUsageOriginWeb,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "service billing-api",
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			DurationMS:   25,
		},
	}

	if err := repo.RecordToolUsageBatch(ctx, adversarialBatch); err != nil {
		t.Fatalf("RecordToolUsageBatch adversarial failed: %v", err)
	}

	// H-01: Oversized / illegal NodeID and SessionID must be normalized to "".
	var badIDCount int
	if err := st.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM tool_usage_events
		WHERE length(node_id) > 128 OR length(session_id) > 128
		   OR node_id LIKE '%/%' OR session_id LIKE '% %'`,
	).Scan(&badIDCount); err != nil {
		t.Fatalf("check bad ids in events: %v", err)
	}
	if badIDCount != 0 {
		t.Fatalf("H-01 VIOLATION: found %d unsanitized node_id/session_id rows", badIDCount)
	}

	topNodes, err := repo.GetToolTopNodes(ctx, ToolUsageFilter{FromDay: "2026-12-29", ToDay: "2026-12-29"}, 20)
	if err != nil {
		t.Fatalf("GetToolTopNodes: %v", err)
	}
	if len(topNodes) != 1 || topNodes[0].NodeID != "node_valid:01" || topNodes[0].CallCount != 2 {
		t.Fatalf("expected only node_valid:01 (count=2), got %+v", topNodes)
	}

	// M-01 / L-01: All 4 adversarial command keys must downgrade to "other".
	topCmds, err := repo.GetToolTopCommands(ctx, ToolUsageFilter{FromDay: "2026-12-29", ToDay: "2026-12-29"}, 20)
	if err != nil {
		t.Fatalf("GetToolTopCommands: %v", err)
	}
	if len(topCmds) != 1 || topCmds[0].CommandKey != "other" || topCmds[0].CallCount != 4 {
		t.Fatalf("M-01/L-01 VIOLATION: expected all 4 adversarial command keys downgraded to 'other', got %+v", topCmds)
	}
}

func TestToolUsage_M02_P95ThresholdAndTimeoutGracefulDegradation(t *testing.T) {
	ctx := context.Background()
	st := openToolUsageTestStore(t)
	repo := st.ToolUsage()

	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	events := make([]ToolUsageEvent, 0, 20)
	for i := 1; i <= 20; i++ {
		events = append(events, ToolUsageEvent{
			OccurredAt:   base.Add(time.Duration(i) * time.Second).UnixMilli(),
			DayUTC:       "2026-12-29",
			NodeID:       "node_p95_m02",
			Origin:       ToolUsageOriginWeb,
			ToolCategory: ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "df",
			GuardTier:    ToolGuardTierL1,
			Decision:     ToolDecisionAutoAllow,
			Status:       ToolStatusOK,
			DurationMS:   int64(i * 10),
		})
	}
	if err := repo.RecordToolUsageBatch(ctx, events); err != nil {
		t.Fatalf("RecordToolUsageBatch: %v", err)
	}

	filter := ToolUsageFilter{FromDay: "2026-12-29", ToDay: "2026-12-29"}

	// Verify single-day P95 query uses the covering index idx_tool_usage_events_day_duration.
	rows, err := st.db.QueryContext(ctx, `
		EXPLAIN QUERY PLAN
		SELECT duration_ms FROM tool_usage_events
		WHERE day_utc = '2026-12-29'
		ORDER BY duration_ms ASC
		LIMIT 1 OFFSET 18`)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if scanErr := rows.Scan(&id, &parent, &notused, &detail); scanErr != nil {
			_ = rows.Close()
			t.Fatalf("scan query plan: %v", scanErr)
		}
		planLines = append(planLines, detail)
	}
	_ = rows.Close()
	planText := strings.Join(planLines, "\n")
	if !strings.Contains(planText, "idx_tool_usage_events_day_duration") {
		t.Fatalf("expected P95 query plan to use idx_tool_usage_events_day_duration, got:\n%s", planText)
	}

	// Baseline: under default limits, P95 is computed accurately (190ms).
	sumOK, err := repo.GetToolUsageSummary(ctx, filter)
	if err != nil {
		t.Fatalf("GetToolUsageSummary baseline: %v", err)
	}
	if sumOK.TotalCalls != 20 || sumOK.P95DurationMS == nil || *sumOK.P95DurationMS != 190 {
		t.Fatalf("baseline summary mismatch: total=%d p95=%v", sumOK.TotalCalls, sumOK.P95DurationMS)
	}

	// 1. Sample count exceeds threshold -> gracefully degrades P95 to nil without error.
	st.toolUsageP95MaxEvents = 10
	sumOverCap, err := repo.GetToolUsageSummary(ctx, filter)
	if err != nil {
		t.Fatalf("GetToolUsageSummary over cap failed: %v", err)
	}
	if sumOverCap.TotalCalls != 20 || sumOverCap.P95DurationMS != nil {
		t.Fatalf("over-threshold summary expected total=20 p95=nil, got total=%d p95=%v", sumOverCap.TotalCalls, sumOverCap.P95DurationMS)
	}

	// 2. P95 sub-query timeout -> gracefully degrades P95 to nil without error.
	st.toolUsageP95MaxEvents = defaultToolUsageP95MaxEvents
	st.toolUsageP95Timeout = -1 * time.Millisecond
	sumTimeout, err := repo.GetToolUsageSummary(ctx, filter)
	if err != nil {
		t.Fatalf("GetToolUsageSummary on P95 timeout failed: %v", err)
	}
	if sumTimeout.TotalCalls != 20 || sumTimeout.P95DurationMS != nil {
		t.Fatalf("timeout summary expected total=20 p95=nil, got total=%d p95=%v", sumTimeout.TotalCalls, sumTimeout.P95DurationMS)
	}
}
