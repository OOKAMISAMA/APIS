import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  canCancelTriageRun,
  canHandoffTriageRun,
  createLatestRequestGuard,
  formatCompactTokens,
  getTriageOriginMeta,
  getTriageSeverityMeta,
  getTriageStatusMeta,
  getTriageTotalTokens,
  resolveDrawerActiveDetail,
  resolveHandoffTargetUrl,
  shouldApplyTriageDrawerMutation,
  TRIAGE_ORIGIN_FILTER_OPTIONS,
  TRIAGE_SEVERITY_FILTER_OPTIONS,
  triageExecutionToCommandExecutionDTO,
} from "./triageHelpers.ts";

describe("triageHelpers — status gating, handoff URLs, token formatting, and snapshot mapping", () => {
  it("enables Handoff strictly for completed and partial runs only", () => {
    assert.equal(canHandoffTriageRun("completed"), true);
    assert.equal(canHandoffTriageRun("partial"), true);
    assert.equal(canHandoffTriageRun("running"), false);
    assert.equal(canHandoffTriageRun("failed"), false);
    assert.equal(canHandoffTriageRun("canceled"), false);
    assert.equal(canHandoffTriageRun(undefined), false);
  });

  it("enables Cancel strictly for running triage runs only", () => {
    assert.equal(canCancelTriageRun("running"), true);
    assert.equal(canCancelTriageRun("completed"), false);
    assert.equal(canCancelTriageRun("partial"), false);
    assert.equal(canCancelTriageRun("failed"), false);
    assert.equal(canCancelTriageRun("canceled"), false);
  });

  it("maps triage statuses and origins to four-color security semantics", () => {
    assert.equal(getTriageStatusMeta("running").tone, "blue");
    assert.equal(getTriageStatusMeta("running").pulse, true);
    assert.equal(getTriageStatusMeta("completed").tone, "emerald");
    assert.equal(getTriageStatusMeta("partial").tone, "amber");
    assert.equal(getTriageStatusMeta("failed").tone, "rose");
    assert.equal(getTriageStatusMeta("canceled").tone, "rose");

    assert.equal(getTriageOriginMeta("web_subagent").shortLabel, "子代理");
    assert.equal(getTriageOriginMeta("cron_triage").shortLabel, "定时巡检");
    assert.equal(getTriageOriginMeta("cron_triage").tone, "blue");
    assert.equal(getTriageOriginMeta("external_mcp_triage").shortLabel, "MCP 委托");
    assert.equal(getTriageOriginMeta("external_rest_triage").shortLabel, "REST 委托");

    assert.ok(
      TRIAGE_ORIGIN_FILTER_OPTIONS.some((opt) => opt.value === "cron_triage")
    );
    assert.deepEqual(
      TRIAGE_SEVERITY_FILTER_OPTIONS.map((opt) => opt.value),
      ["", "healthy", "warning", "critical"]
    );
    assert.equal(getTriageSeverityMeta("healthy")?.tone, "emerald");
    assert.equal(getTriageSeverityMeta("warning")?.tone, "amber");
    assert.equal(getTriageSeverityMeta("critical")?.tone, "rose");
    assert.equal(getTriageSeverityMeta(""), null);
  });

  it("resolves safe Workbench Handoff navigation URLs and formats token totals", () => {
    assert.equal(
      resolveHandoffTargetUrl({
        session_id: "sess_handoff_1",
        workbench_url: "/workbench?session=sess_handoff_1",
      }),
      "/workbench?session=sess_handoff_1"
    );
    // Rejects unexpected non-/workbench redirect URLs by falling back to session_id
    assert.equal(
      resolveHandoffTargetUrl({
        session_id: "sess_handoff_2",
        workbench_url: "https://evil.example/phish",
      }),
      "/workbench?session=sess_handoff_2"
    );

    assert.equal(
      getTriageTotalTokens({
        prompt_tokens: 1200,
        completion_tokens: 350,
        cached_tokens: 400,
      }),
      1550
    );
    assert.equal(formatCompactTokens(1550), "1.6k");
    assert.equal(formatCompactTokens(420), "420");
    assert.equal(formatCompactTokens(1_250_000), "1.25M");
  });

  it("converts triage_executions step rows cleanly for ExecutionSnapshotDrawer", () => {
    const blockedDto = triageExecutionToCommandExecutionDTO(
      {
        id: "tex_blocked_1",
        triage_run_id: "trg_01",
        step_index: 2,
        node_id: "node_1",
        command: "systemctl restart nginx",
        risk_level: "L2",
        guard_rule: "L2_DEFAULT",
        guard_reason: "只读子代理禁止执行 L2 变更",
        status: "blocked",
        output_text: "",
        output_truncated: false,
        duration_ms: 0,
        created_at: "2026-12-24T01:00:00Z",
      },
      {
        origin_kind: "external_mcp_triage",
        actor_label: "dsh-wsl2",
        parent_session_id: "",
      }
    );

    assert.equal(blockedDto.id, "tex_blocked_1");
    assert.equal(blockedDto.triage_run_id, "trg_01");
    assert.equal(blockedDto.origin_kind, "external_mcp_triage");
    assert.equal(blockedDto.actor_label, "dsh-wsl2");
    assert.equal(blockedDto.trigger_type, "rejected");
    assert.equal(blockedDto.approval_mode, "blocked");
    assert.equal(blockedDto.reject_reason, "只读子代理禁止执行 L2 变更");
  });

  it("L-04: createLatestRequestGuard aborts request A and discards A's stale response on rapid A -> B drawer switch", () => {
    const guard = createLatestRequestGuard();
    let committedDetailId: string | null = null;

    // Request A starts for triage A
    const reqA = guard.start();
    assert.equal(reqA.signal.aborted, false);
    assert.equal(guard.isCurrent(reqA.seq, reqA.signal), true);

    // User rapidly switches drawer to triage B before A resolves
    const reqB = guard.start();
    assert.equal(reqA.signal.aborted, true, "switching to B must abort A");
    assert.equal(guard.isCurrent(reqA.seq, reqA.signal), false);
    assert.equal(guard.isCurrent(reqB.seq, reqB.signal), true);

    // Request B resolves first
    if (guard.isCurrent(reqB.seq, reqB.signal)) {
      committedDetailId = "trg_B";
    }
    assert.equal(committedDetailId, "trg_B");

    // Stale Request A resolves late (e.g. non-aborting mock or race) -> MUST be discarded
    if (guard.isCurrent(reqA.seq, reqA.signal)) {
      committedDetailId = "trg_A";
    }
    assert.equal(committedDetailId, "trg_B");

    // Closing drawer cancels in-flight requests
    guard.cancelAll();
    assert.equal(reqB.signal.aborted, true);
    assert.equal(guard.isCurrent(reqB.seq, reqB.signal), false);
  });

  it("L-04: shouldApplyTriageDrawerMutation blocks stale cancel-A callback after switching to B or closing drawer", () => {
    // Still open on triage A -> allowed to reload A
    assert.equal(shouldApplyTriageDrawerMutation(true, "trg_A", "trg_A"), true);

    // User switched drawer to triage B while cancel(A) was in flight -> MUST reject reload of A
    assert.equal(shouldApplyTriageDrawerMutation(true, "trg_B", "trg_A"), false);

    // User closed drawer while cancel(A) was in flight -> MUST reject reload of A
    assert.equal(shouldApplyTriageDrawerMutation(false, "trg_A", "trg_A"), false);
    assert.equal(shouldApplyTriageDrawerMutation(false, null, "trg_A"), false);
  });

  it("M-04: stale GET resolving after PATCH toggle cannot revert state once mutation calls cancelAll()", () => {
    const readGuard = createLatestRequestGuard();
    let enabledState = true;

    // 1. User triggers list refresh (GET #1 in flight, server still has enabled=true).
    const staleGet = readGuard.start();
    assert.equal(readGuard.isCurrent(staleGet.seq, staleGet.signal), true);

    // 2. User toggles enabled -> false via PATCH; on PATCH success, component calls cancelAll() before applying state.
    readGuard.cancelAll();
    enabledState = false;

    // 3. Stale GET #1 resolves late with old enabled=true -> MUST be discarded, toggle does NOT bounce back!
    if (readGuard.isCurrent(staleGet.seq, staleGet.signal)) {
      enabledState = true;
    }
    assert.equal(enabledState, false);
    assert.equal(staleGet.signal.aborted, true);
  });

  it("M-04: dispose() permanently latches LatestRequestGuard so unmounted components never start or commit requests", () => {
    const guard = createLatestRequestGuard();
    const inFlight = guard.start();
    assert.equal(guard.isDisposed(), false);
    assert.equal(guard.isCurrent(inFlight.seq, inFlight.signal), true);

    // Component unmounts -> permanent dispose() latch.
    guard.dispose();
    assert.equal(guard.isDisposed(), true);
    assert.equal(inFlight.signal.aborted, true);
    assert.equal(guard.isCurrent(inFlight.seq, inFlight.signal), false);

    // Even if a late mutation callback mistakenly invokes start() after unmount,
    // it MUST return an already-aborted signal and isCurrent() MUST stay false forever.
    const postUnmount = guard.start();
    assert.equal(postUnmount.signal.aborted, true);
    assert.equal(guard.isCurrent(postUnmount.seq, postUnmount.signal), false);
  });

  it("M-04: resolveDrawerActiveDetail immediately clears run A detail on A -> B switch first frame", () => {
    const detailA = {
      id: "trg_A",
      run: { id: "trg_A", summary_markdown: "Detail A" },
      executions: [{ id: "tex_1" }],
    };

    // Matching triageId -> returns detail A
    assert.equal(resolveDrawerActiveDetail(detailA, "trg_A"), detailA);

    // Rapid switch to B before useEffect clears state -> MUST return null so B never flashes A
    assert.equal(resolveDrawerActiveDetail(detailA, "trg_B"), null);

    // Closed drawer -> MUST return null
    assert.equal(resolveDrawerActiveDetail(detailA, null), null);
  });
});
