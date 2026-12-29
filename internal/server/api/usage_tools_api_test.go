package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func seedToolUsageNode(t *testing.T, st *store.SQLiteStore, id, name string, now time.Time) {
	t.Helper()
	if err := st.Nodes().Create(context.Background(), &store.Node{
		ID:         id,
		Name:       name,
		SecretHash: store.HashNodeSecret("secret-" + id),
		Status:     store.NodeStatusOnline,
		CreatedAt:  now,
	}); err != nil {
		t.Fatalf("seed node %s: %v", id, err)
	}
}

func recordToolUsageEvents(t *testing.T, st *store.SQLiteStore, events ...store.ToolUsageEvent) {
	t.Helper()
	if err := st.ToolUsage().RecordToolUsageBatch(context.Background(), events); err != nil {
		t.Fatalf("RecordToolUsageBatch: %v", err)
	}
}

func toolExitCodePtr(v int) *int { return &v }

func TestToolUsageEmptyResponsesSerializeAsArrays(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	// 1. Summary: p95_duration_ms must serialize as JSON null; default 7-day UTC window.
	sumRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/summary", nil)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET tools/summary = %d %s", sumRec.Code, sumRec.Body.String())
	}
	var rawSum map[string]any
	if err := json.Unmarshal(sumRec.Body.Bytes(), &rawSum); err != nil {
		t.Fatalf("decode raw tools/summary: %v", err)
	}
	if rawSum["from"] != "2026-12-22" || rawSum["to"] != "2026-12-28" {
		t.Fatalf("unexpected default window: from=%v to=%v", rawSum["from"], rawSum["to"])
	}
	if _, exists := rawSum["p95_duration_ms"]; !exists {
		t.Fatalf("expected p95_duration_ms key in response")
	}
	if rawSum["p95_duration_ms"] != nil {
		t.Fatalf("expected p95_duration_ms == null on empty db, got %v", rawSum["p95_duration_ms"])
	}
	if rawSum["total_calls"] != float64(0) {
		t.Fatalf("expected total_calls == 0, got %v", rawSum["total_calls"])
	}

	// 2. Guard funnel: all five counters zero.
	funnelRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/guard-funnel", nil)
	if funnelRec.Code != http.StatusOK {
		t.Fatalf("GET tools/guard-funnel = %d %s", funnelRec.Code, funnelRec.Body.String())
	}
	var funnelResp ToolGuardFunnelResponse
	if err := json.Unmarshal(funnelRec.Body.Bytes(), &funnelResp); err != nil {
		t.Fatalf("decode guard-funnel: %v", err)
	}
	if funnelResp.AutoAllow != 0 || funnelResp.Approved != 0 || funnelResp.Rejected != 0 || funnelResp.Expired != 0 || funnelResp.Blocked != 0 {
		t.Fatalf("expected all-zero guard funnel, got %+v", funnelResp)
	}

	// 3. List endpoints: items must serialize as JSON [] (never null).
	listEndpoints := []string{
		"/api/v1/usage/tools/daily",
		"/api/v1/usage/tools/top-commands",
		"/api/v1/usage/tools/top-errors",
		"/api/v1/usage/tools/top-nodes",
	}
	for _, ep := range listEndpoints {
		rec := h.doAdmin(http.MethodGet, ep, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s empty = %d %s", ep, rec.Code, rec.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode %s: %v", ep, err)
		}
		arr, ok := raw["items"].([]any)
		if !ok || len(arr) != 0 {
			t.Fatalf("%s empty items = %T (%v), want []", ep, raw["items"], raw["items"])
		}
	}
}

func TestToolUsageSummaryFiltersAndP95Degradation(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	seedToolUsageNode(t, h.store, "node_alpha", "Alpha Prod", h.now)
	seedToolUsageNode(t, h.store, "node_beta", "Beta Staging", h.now)

	day1 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC).UnixMilli()
	day2 := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC).UnixMilli()

	// Seed 10 events: 7 exec + 3 non-exec across origins, nodes, and days.
	// Durations sorted: 100, 200, 300, 400, 500, 600, 700, 800, 900, 5000 -> nearest-rank P95 (ceil(0.95*10)-1 = 9) = 5000.
	recordToolUsageEvents(t, h.store,
		store.ToolUsageEvent{
			OccurredAt:   day1,
			NodeID:       "node_alpha",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "docker logs",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusOK,
			ExitCode:     toolExitCodePtr(0),
			DurationMS:   100,
		},
		store.ToolUsageEvent{
			OccurredAt:   day1 + 1000,
			NodeID:       "node_alpha",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "docker logs",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusOK,
			ExitCode:     toolExitCodePtr(0),
			DurationMS:   200,
		},
		store.ToolUsageEvent{
			OccurredAt:     day1 + 2000,
			NodeID:         "node_alpha",
			Origin:         store.ToolUsageOriginWeb,
			ToolCategory:   store.ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "systemctl restart",
			GuardTier:      store.ToolGuardTierL2,
			Decision:       store.ToolDecisionApproved,
			Status:         store.ToolStatusOK,
			ExitCode:       toolExitCodePtr(0),
			DurationMS:     300,
			ApprovalWaitMS: 10000,
		},
		store.ToolUsageEvent{
			OccurredAt:     day1 + 3000,
			NodeID:         "node_beta",
			Origin:         store.ToolUsageOriginWeb,
			ToolCategory:   store.ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "systemctl restart",
			GuardTier:      store.ToolGuardTierL2,
			Decision:       store.ToolDecisionRejected,
			Status:         store.ToolStatusBlocked,
			ErrorCode:      store.ToolErrorCodeApprovalRejected,
			DurationMS:     400,
			ApprovalWaitMS: 20000,
		},
		store.ToolUsageEvent{
			OccurredAt:     day2,
			NodeID:         "node_beta",
			Origin:         store.ToolUsageOriginMCP,
			ToolCategory:   store.ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "kubectl get",
			GuardTier:      store.ToolGuardTierL2,
			Decision:       store.ToolDecisionExpired,
			Status:         store.ToolStatusTimeout,
			ErrorCode:      store.ToolErrorCodeApprovalExpired,
			DurationMS:     500,
			ApprovalWaitMS: 30000,
		},
		store.ToolUsageEvent{
			OccurredAt:   day2 + 1000,
			NodeID:       "node_beta",
			Origin:       store.ToolUsageOriginMCP,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "rm",
			GuardTier:    store.ToolGuardTierL3,
			Decision:     store.ToolDecisionBlocked,
			Status:       store.ToolStatusBlocked,
			ErrorCode:    store.ToolErrorCodeBlockedL3,
			DurationMS:   600,
		},
		store.ToolUsageEvent{
			OccurredAt:   day2 + 2000,
			NodeID:       "node_alpha",
			Origin:       store.ToolUsageOriginCron,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "df",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusError,
			ErrorCode:    store.ToolErrorCodeExitNonZero,
			ExitCode:     toolExitCodePtr(1),
			DurationMS:   5000,
		},
		store.ToolUsageEvent{
			OccurredAt:   day2 + 3000,
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryLogInspect,
			ToolName:     "inspect_log_attachment",
			Decision:     store.ToolDecisionDirect,
			Status:       store.ToolStatusOK,
			DurationMS:   700,
		},
		store.ToolUsageEvent{
			OccurredAt:   day2 + 4000,
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategorySkill,
			ToolName:     "load_skill",
			Decision:     store.ToolDecisionDirect,
			Status:       store.ToolStatusOK,
			DurationMS:   800,
		},
		store.ToolUsageEvent{
			OccurredAt:   day2 + 5000,
			Origin:       store.ToolUsageOriginMCP,
			ToolCategory: store.ToolCategoryMCP,
			ToolName:     "apis_list_nodes",
			Decision:     store.ToolDecisionDirect,
			Status:       store.ToolStatusOK,
			DurationMS:   900,
		},
	)

	// 1. Overall summary.
	rec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/summary?from=2026-12-22&to=2026-12-28", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET tools/summary = %d %s", rec.Code, rec.Body.String())
	}
	var sum ToolUsageSummaryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatalf("decode tools/summary: %v", err)
	}
	// total=10, ok=6, error=4, exec=7 (3 auto_allow, 4 guard_intervention), sum_dur=9500 -> avg=950, p95=5000, avg_wait=(10000+20000+30000)/3=20000
	if sum.TotalCalls != 10 ||
		sum.OKCalls != 6 ||
		sum.ErrorCalls != 4 ||
		sum.ExecCalls != 7 ||
		sum.AutoAllowCount != 3 ||
		sum.GuardInterventionCount != 4 ||
		sum.AvgDurationMS != 950 ||
		sum.AvgApprovalWaitMS != 20000 {
		t.Fatalf("unexpected tools/summary: %+v", sum)
	}
	assertRateClose(t, sum.SuccessRate, 0.6, "success_rate")
	assertRateClose(t, sum.AutoAllowRate, 3.0/7.0, "auto_allow_rate")
	assertRateClose(t, sum.GuardInterventionRate, 4.0/7.0, "guard_intervention_rate")
	if sum.P95DurationMS == nil || *sum.P95DurationMS != 5000 {
		t.Fatalf("expected p95_duration_ms == 5000, got %v", sum.P95DurationMS)
	}

	// 2. Filtered summary (origin=mcp & node_id=node_beta): 2 events (500ms, 600ms), both errors.
	recFilt := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/summary?from=2026-12-22&to=2026-12-28&origin=mcp&node_id=node_beta", nil)
	if recFilt.Code != http.StatusOK {
		t.Fatalf("GET filtered tools/summary = %d %s", recFilt.Code, recFilt.Body.String())
	}
	var sumFilt ToolUsageSummaryResponse
	if err := json.Unmarshal(recFilt.Body.Bytes(), &sumFilt); err != nil {
		t.Fatalf("decode filtered tools/summary: %v", err)
	}
	if sumFilt.TotalCalls != 2 || sumFilt.OKCalls != 0 || sumFilt.ErrorCalls != 2 || sumFilt.AvgDurationMS != 550 {
		t.Fatalf("unexpected filtered tools/summary: %+v", sumFilt)
	}
	if sumFilt.P95DurationMS == nil || *sumFilt.P95DurationMS != 600 {
		t.Fatalf("expected filtered p95 == 600, got %v", sumFilt.P95DurationMS)
	}

	// 3. Filter by tool_category=skill: 1 call, 0 exec calls.
	recSkill := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/summary?from=2026-12-22&to=2026-12-28&tool_category=skill", nil)
	if recSkill.Code != http.StatusOK {
		t.Fatalf("GET skill summary = %d %s", recSkill.Code, recSkill.Body.String())
	}
	var sumSkill ToolUsageSummaryResponse
	if err := json.Unmarshal(recSkill.Body.Bytes(), &sumSkill); err != nil {
		t.Fatalf("decode skill summary: %v", err)
	}
	if sumSkill.TotalCalls != 1 || sumSkill.ExecCalls != 0 || sumSkill.AvgDurationMS != 800 {
		t.Fatalf("unexpected skill summary: %+v", sumSkill)
	}

	// 4. Prune day1 detail events -> P95 must gracefully degrade to JSON null while daily totals stay intact!
	pruned, err := h.store.ToolUsage().PruneToolUsageEvents(context.Background(), day2, 100)
	if err != nil {
		t.Fatalf("PruneToolUsageEvents: %v", err)
	}
	if pruned != 4 {
		t.Fatalf("expected 4 pruned detail events, got %d", pruned)
	}

	recDegraded := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/summary?from=2026-12-22&to=2026-12-28", nil)
	if recDegraded.Code != http.StatusOK {
		t.Fatalf("GET degraded tools/summary = %d %s", recDegraded.Code, recDegraded.Body.String())
	}
	var sumDegraded ToolUsageSummaryResponse
	if err := json.Unmarshal(recDegraded.Body.Bytes(), &sumDegraded); err != nil {
		t.Fatalf("decode degraded tools/summary: %v", err)
	}
	if sumDegraded.TotalCalls != 10 || sumDegraded.AvgDurationMS != 950 {
		t.Fatalf("daily rollup totals must survive detail pruning: %+v", sumDegraded)
	}
	if sumDegraded.P95DurationMS != nil {
		t.Fatalf("expected p95_duration_ms == nil after partial detail pruning, got %d", *sumDegraded.P95DurationMS)
	}
}

func TestToolUsageDailyGuardFunnelAndRankings(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	seedToolUsageNode(t, h.store, "node_live", "Prod Web 01", h.now)
	seedToolUsageNode(t, h.store, "node_gone", "Ephemeral Node", h.now)

	day1 := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC).UnixMilli()
	day2 := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC).UnixMilli()

	recordToolUsageEvents(t, h.store,
		// docker logs x3 on node_live (2 ok auto_allow, 1 error approved)
		store.ToolUsageEvent{
			OccurredAt:   day1,
			NodeID:       "node_live",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "docker logs",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusOK,
			DurationMS:   100,
		},
		store.ToolUsageEvent{
			OccurredAt:   day1 + 1000,
			NodeID:       "node_live",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "docker logs",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusOK,
			DurationMS:   200,
		},
		store.ToolUsageEvent{
			OccurredAt:     day2,
			NodeID:         "node_live",
			Origin:         store.ToolUsageOriginWeb,
			ToolCategory:   store.ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "docker logs",
			GuardTier:      store.ToolGuardTierL2,
			Decision:       store.ToolDecisionApproved,
			Status:         store.ToolStatusError,
			ErrorCode:      store.ToolErrorCodeExitNonZero,
			DurationMS:     300,
			ApprovalWaitMS: 5000,
		},
		// systemctl restart x2 on node_gone (1 rejected, 1 expired)
		store.ToolUsageEvent{
			OccurredAt:     day2 + 1000,
			NodeID:         "node_gone",
			Origin:         store.ToolUsageOriginMCP,
			ToolCategory:   store.ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "systemctl restart",
			GuardTier:      store.ToolGuardTierL2,
			Decision:       store.ToolDecisionRejected,
			Status:         store.ToolStatusBlocked,
			ErrorCode:      store.ToolErrorCodeApprovalRejected,
			DurationMS:     50,
			ApprovalWaitMS: 4000,
		},
		store.ToolUsageEvent{
			OccurredAt:     day2 + 2000,
			NodeID:         "node_gone",
			Origin:         store.ToolUsageOriginMCP,
			ToolCategory:   store.ToolCategoryExec,
			ToolName:       "run_command",
			CommandKey:     "systemctl restart",
			GuardTier:      store.ToolGuardTierL2,
			Decision:       store.ToolDecisionExpired,
			Status:         store.ToolStatusTimeout,
			ErrorCode:      store.ToolErrorCodeApprovalExpired,
			DurationMS:     150,
			ApprovalWaitMS: 60000,
		},
		// rm x1 blocked L3 on node_live
		store.ToolUsageEvent{
			OccurredAt:   day2 + 3000,
			NodeID:       "node_live",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "rm",
			GuardTier:    store.ToolGuardTierL3,
			Decision:     store.ToolDecisionBlocked,
			Status:       store.ToolStatusBlocked,
			ErrorCode:    store.ToolErrorCodeBlockedL3,
			DurationMS:   10,
		},
		// Second error for docker logs exit_nonzero so it ranks #1 in top-errors
		store.ToolUsageEvent{
			OccurredAt:   day2 + 4000,
			NodeID:       "node_live",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "docker logs",
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusError,
			ErrorCode:    store.ToolErrorCodeExitNonZero,
			DurationMS:   400,
		},
		// Non-exec tool on day2 (should NOT appear in guard-funnel or top-commands)
		store.ToolUsageEvent{
			OccurredAt:   day2 + 5000,
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryLogInspect,
			ToolName:     "inspect_log_attachment",
			Decision:     store.ToolDecisionDirect,
			Status:       store.ToolStatusError,
			ErrorCode:    store.ToolErrorCodeNotFound,
			DurationMS:   80,
		},
	)

	// Delete node_gone to verify top-nodes graceful fallback.
	if err := h.store.Nodes().Delete(context.Background(), "node_gone"); err != nil {
		t.Fatalf("delete node_gone: %v", err)
	}

	// 1. GET /api/v1/usage/tools/daily
	dailyRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/daily?from=2026-12-27&to=2026-12-28", nil)
	if dailyRec.Code != http.StatusOK {
		t.Fatalf("GET tools/daily = %d %s", dailyRec.Code, dailyRec.Body.String())
	}
	var dailyResp ToolUsageDailyResponse
	if err := json.Unmarshal(dailyRec.Body.Bytes(), &dailyResp); err != nil {
		t.Fatalf("decode tools/daily: %v", err)
	}
	if len(dailyResp.Items) != 3 {
		t.Fatalf("expected 3 daily category buckets, got %d: %+v", len(dailyResp.Items), dailyResp.Items)
	}
	if dailyResp.Items[0].DayUTC != "2026-12-27" || dailyResp.Items[0].ToolCategory != "exec" || dailyResp.Items[0].CallCount != 2 || dailyResp.Items[0].ErrorCount != 0 {
		t.Fatalf("unexpected daily[0]: %+v", dailyResp.Items[0])
	}
	if dailyResp.Items[1].DayUTC != "2026-12-28" || dailyResp.Items[1].ToolCategory != "exec" || dailyResp.Items[1].CallCount != 5 || dailyResp.Items[1].ErrorCount != 5 {
		t.Fatalf("unexpected daily[1]: %+v", dailyResp.Items[1])
	}
	if dailyResp.Items[2].DayUTC != "2026-12-28" || dailyResp.Items[2].ToolCategory != "log_inspect" || dailyResp.Items[2].CallCount != 1 || dailyResp.Items[2].ErrorCount != 1 {
		t.Fatalf("unexpected daily[2]: %+v", dailyResp.Items[2])
	}

	// 2. GET /api/v1/usage/tools/guard-funnel
	funnelRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/guard-funnel?from=2026-12-27&to=2026-12-28", nil)
	if funnelRec.Code != http.StatusOK {
		t.Fatalf("GET tools/guard-funnel = %d %s", funnelRec.Code, funnelRec.Body.String())
	}
	var funnelResp ToolGuardFunnelResponse
	if err := json.Unmarshal(funnelRec.Body.Bytes(), &funnelResp); err != nil {
		t.Fatalf("decode guard-funnel: %v", err)
	}
	if funnelResp.AutoAllow != 3 ||
		funnelResp.Approved != 1 ||
		funnelResp.Rejected != 1 ||
		funnelResp.Expired != 1 ||
		funnelResp.Blocked != 1 {
		t.Fatalf("unexpected guard funnel: %+v", funnelResp)
	}

	// Non-exec tool_category on guard-funnel must return all zeros.
	funnelNonExec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/guard-funnel?from=2026-12-27&to=2026-12-28&tool_category=log_inspect", nil)
	if funnelNonExec.Code != http.StatusOK {
		t.Fatalf("GET non-exec guard-funnel = %d %s", funnelNonExec.Code, funnelNonExec.Body.String())
	}
	var funnelZero ToolGuardFunnelResponse
	if err := json.Unmarshal(funnelNonExec.Body.Bytes(), &funnelZero); err != nil {
		t.Fatalf("decode non-exec guard-funnel: %v", err)
	}
	if funnelZero.AutoAllow != 0 || funnelZero.Approved != 0 || funnelZero.Rejected != 0 || funnelZero.Expired != 0 || funnelZero.Blocked != 0 {
		t.Fatalf("expected all-zero funnel for log_inspect, got %+v", funnelZero)
	}

	// 3. GET /api/v1/usage/tools/top-commands?limit=2
	cmdRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/top-commands?from=2026-12-27&to=2026-12-28&limit=2", nil)
	if cmdRec.Code != http.StatusOK {
		t.Fatalf("GET tools/top-commands = %d %s", cmdRec.Code, cmdRec.Body.String())
	}
	var cmdResp ToolTopCommandsResponse
	if err := json.Unmarshal(cmdRec.Body.Bytes(), &cmdResp); err != nil {
		t.Fatalf("decode top-commands: %v", err)
	}
	if cmdResp.Limit != 2 || len(cmdResp.Items) != 2 {
		t.Fatalf("expected limit=2 with 2 items, got %+v", cmdResp)
	}
	// #1: docker logs (4 calls, 2 ok, 2 errors, 1 approval, avg dur = 1000/4 = 250)
	if cmdResp.Items[0].CommandKey != "docker logs" ||
		cmdResp.Items[0].CallCount != 4 ||
		cmdResp.Items[0].OKCount != 2 ||
		cmdResp.Items[0].ErrorCount != 2 ||
		cmdResp.Items[0].ApprovalCount != 1 ||
		cmdResp.Items[0].AvgDurationMS != 250 {
		t.Fatalf("unexpected top-commands[0]: %+v", cmdResp.Items[0])
	}
	assertRateClose(t, cmdResp.Items[0].SuccessRate, 0.5, "docker logs success_rate")
	assertRateClose(t, cmdResp.Items[0].ApprovalRate, 0.25, "docker logs approval_rate")
	// #2: systemctl restart (2 calls, 0 ok, 2 errors, 2 approvals)
	if cmdResp.Items[1].CommandKey != "systemctl restart" || cmdResp.Items[1].CallCount != 2 || cmdResp.Items[1].ApprovalCount != 2 {
		t.Fatalf("unexpected top-commands[1]: %+v", cmdResp.Items[1])
	}
	assertRateClose(t, cmdResp.Items[1].ApprovalRate, 1.0, "systemctl restart approval_rate")

	// 4. GET /api/v1/usage/tools/top-errors?limit=3
	errRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/top-errors?from=2026-12-27&to=2026-12-28&limit=3", nil)
	if errRec.Code != http.StatusOK {
		t.Fatalf("GET tools/top-errors = %d %s", errRec.Code, errRec.Body.String())
	}
	var errResp ToolTopErrorsResponse
	if err := json.Unmarshal(errRec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode top-errors: %v", err)
	}
	if errResp.Limit != 3 || len(errResp.Items) != 3 {
		t.Fatalf("expected 3 top-errors, got %+v", errResp)
	}
	if errResp.Items[0].ToolName != "run_command" ||
		errResp.Items[0].CommandKey != "docker logs" ||
		errResp.Items[0].ErrorCode != store.ToolErrorCodeExitNonZero ||
		errResp.Items[0].Count != 2 {
		t.Fatalf("unexpected top-errors[0]: %+v", errResp.Items[0])
	}

	// 5. GET /api/v1/usage/tools/top-nodes
	nodeRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/top-nodes?from=2026-12-27&to=2026-12-28", nil)
	if nodeRec.Code != http.StatusOK {
		t.Fatalf("GET tools/top-nodes = %d %s", nodeRec.Code, nodeRec.Body.String())
	}
	var nodeResp ToolTopNodesResponse
	if err := json.Unmarshal(nodeRec.Body.Bytes(), &nodeResp); err != nil {
		t.Fatalf("decode top-nodes: %v", err)
	}
	if len(nodeResp.Items) != 2 {
		t.Fatalf("expected 2 top-nodes, got %+v", nodeResp.Items)
	}
	// #1: node_live (5 calls, 3 errors, name="Prod Web 01", avg_dur=1010/5=202)
	if nodeResp.Items[0].NodeID != "node_live" ||
		nodeResp.Items[0].NodeName != "Prod Web 01" ||
		nodeResp.Items[0].NodeDeleted ||
		nodeResp.Items[0].CallCount != 5 ||
		nodeResp.Items[0].ErrorCount != 3 ||
		nodeResp.Items[0].AvgDurationMS != 202 {
		t.Fatalf("unexpected top-nodes[0]: %+v", nodeResp.Items[0])
	}
	assertRateClose(t, nodeResp.Items[0].ErrorRate, 0.6, "node_live error_rate")
	// #2: node_gone (deleted -> node_deleted=true, node_name falls back to node_id)
	if nodeResp.Items[1].NodeID != "node_gone" ||
		nodeResp.Items[1].NodeName != "node_gone" ||
		!nodeResp.Items[1].NodeDeleted ||
		nodeResp.Items[1].CallCount != 2 ||
		nodeResp.Items[1].ErrorCount != 2 {
		t.Fatalf("unexpected top-nodes[1]: %+v", nodeResp.Items[1])
	}
	assertRateClose(t, nodeResp.Items[1].ErrorRate, 1.0, "node_gone error_rate")
}
