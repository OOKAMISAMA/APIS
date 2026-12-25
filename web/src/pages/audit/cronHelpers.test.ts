import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  createEditCronJobDraft,
  createInitialCronJobDraft,
  describeCronExpressionZh,
  detectCronPresetKey,
  formatCronAPIError,
  formatCronTriggerFeedback,
  formatNextRunCountdown,
  getCronJobAlertBanner,
  getCronRunStatusMeta,
  validateCronExpression,
  validateCronJobForm,
} from "./cronHelpers.ts";

describe("cronHelpers 5-field cron parser & >= 15 minute interval guardrail", () => {
  it("accepts valid 5-field expressions with >= 15 minute trigger intervals", () => {
    const r15 = validateCronExpression("*/15 * * * *");
    assert.equal(r15.ok, true);
    if (r15.ok) assert.equal(r15.minIntervalMinutes, 15);

    const r30 = validateCronExpression("*/30 * * * *");
    assert.equal(r30.ok, true);
    if (r30.ok) assert.equal(r30.minIntervalMinutes, 30);

    const rHourly = validateCronExpression("0 * * * *");
    assert.equal(rHourly.ok, true);
    if (rHourly.ok) assert.equal(rHourly.minIntervalMinutes, 60);

    const rDaily = validateCronExpression("0 8 * * *");
    assert.equal(rDaily.ok, true);
    if (rDaily.ok) assert.equal(rDaily.minIntervalMinutes, 1440);

    const rList = validateCronExpression("0,20,40 * * * *");
    assert.equal(rList.ok, true);
    if (rList.ok) assert.equal(rList.minIntervalMinutes, 20);
  });

  it("rejects schedules shorter than 15 minutes including cross-hour gaps and invalid syntax", () => {
    for (const expr of [
      "* * * * *",
      "*/5 * * * *",
      "*/10 * * * *",
      "0,10,30 * * * *",
      "0,55 * * * *", // 55 -> 00 next hour is 5 minutes!
    ]) {
      const res = validateCronExpression(expr);
      assert.equal(res.ok, false, `expected ${expr} to be rejected`);
      if (!res.ok) {
        assert.equal(res.code, "interval_too_short");
      }
    }

    for (const bad of [
      "",
      "*/15 * * *",
      "0 */15 * * * *",
      "60 * * * *",
      "0 25 * * *",
      "abc * * * *",
    ]) {
      const res = validateCronExpression(bad);
      assert.equal(res.ok, false, `expected ${bad} to fail syntax`);
      if (!res.ok) {
        assert.equal(res.code, "invalid_expr");
      }
    }
  });

  it("formats common Cron expressions into readable Chinese labels and detects presets", () => {
    assert.equal(describeCronExpressionZh("*/15 * * * *"), "每 15 分钟");
    assert.equal(describeCronExpressionZh("*/30 * * * *"), "每 30 分钟");
    assert.equal(describeCronExpressionZh("0 * * * *"), "每小时整点");
    assert.equal(describeCronExpressionZh("0 8 * * *"), "每天 08:00");
    assert.equal(describeCronExpressionZh("30 9 * * 1"), "每周一 09:30");

    assert.equal(detectCronPresetKey("*/15 * * * *"), "every_15m");
    assert.equal(detectCronPresetKey("0 * * * *"), "hourly");
    assert.equal(detectCronPresetKey("0 8 * * *"), "daily_0800");
    assert.equal(detectCronPresetKey("15 */2 * * *"), "custom");
  });
});

describe("cronHelpers alert banners, status, countdown & form validation", () => {
  it("clearly distinguishes circuit_breaker_paused from all_nodes_deleted and notes auto failure reset", () => {
    const breaker = getCronJobAlertBanner({
      enabled: false,
      consecutive_failures: 5,
      last_error: "circuit_breaker_paused",
      last_run_status: "failed",
      node_ids: ["node_1"],
    });
    assert.ok(breaker);
    assert.equal(breaker.kind, "circuit_breaker");
    assert.equal(breaker.tone, "rose");
    assert.ok(breaker.description.includes("自动重置失败计数"));

    const deletedNodes = getCronJobAlertBanner({
      enabled: false,
      consecutive_failures: 0,
      last_error: "all_nodes_deleted",
      last_run_status: "disabled_no_nodes",
      node_ids: [],
    });
    assert.ok(deletedNodes);
    assert.equal(deletedNodes.kind, "all_nodes_deleted");
    assert.equal(deletedNodes.tone, "amber");
    assert.ok(deletedNodes.title.includes("目标节点已全部删除"));
    assert.ok(deletedNodes.description.includes("自动重置失败计数"));

    const warning = getCronJobAlertBanner({
      enabled: true,
      consecutive_failures: 3,
      last_error: "",
      last_run_status: "failed",
      node_ids: ["node_1"],
    });
    assert.ok(warning);
    assert.equal(warning.kind, "failure_warning");
    assert.equal(warning.tone, "amber");

    const healthy = getCronJobAlertBanner({
      enabled: true,
      consecutive_failures: 0,
      last_error: "",
      last_run_status: "completed",
      node_ids: ["node_1"],
    });
    assert.equal(healthy, null);
  });

  it("validates create/edit forms, enforces default autoHandoffOnCritical=false, and omits enabled on edit PUT", () => {
    const initial = createInitialCronJobDraft();
    assert.equal(initial.autoHandoffOnCritical, false);
    assert.equal(initial.notifyMinSeverity, "warning");

    // Must select 1..5 nodes
    const noNodes = validateCronJobForm(
      { ...initial, name: "Hourly Check", objective: "Check disk" },
      "create"
    );
    assert.equal(noNodes.ok, false);

    // Too many skills (>3) rejected
    const tooManySkills = validateCronJobForm(
      {
        ...initial,
        name: "Hourly Check",
        nodeIds: ["n1"],
        skillSlugs: ["s1", "s2", "s3", "s4"],
        objective: "Check disk",
      },
      "create"
    );
    assert.equal(tooManySkills.ok, false);

    // Valid edit draft strictly omits `enabled`
    const editDraft = createEditCronJobDraft({
      id: "crn_01",
      name: "Prod Hourly",
      cron_expr: "0 * * * *",
      timezone: "Asia/Shanghai",
      node_ids: ["node_1", "node_2"],
      skill_slugs: ["disk-full-triage"],
      objective: "检查磁盘与核心服务状态",
      max_steps: 6,
      timeout_sec: 120,
      notify_min_severity: "warning",
      auto_handoff_on_critical: false,
      enabled: false,
      consecutive_failures: 0,
      created_at: "2026-12-25T00:00:00Z",
      updated_at: "2026-12-25T00:00:00Z",
    });

    const editRes = validateCronJobForm(editDraft, "edit");
    assert.equal(editRes.ok, true);
    if (editRes.ok) {
      assert.equal(
        "enabled" in editRes.payload,
        false,
        "PUT update MUST NOT send enabled field"
      );
      assert.equal(editRes.payload.cron_expr, "0 * * * *");
      assert.equal(editRes.payload.auto_handoff_on_critical, false);
    }
  });

  it("formats next run countdowns, trigger feedback, run statuses, and API errors", () => {
    const now = Date.parse("2026-12-25T10:00:00Z");
    assert.equal(
      formatNextRunCountdown("2026-12-25T10:15:00Z", true, now, 0),
      "15 分钟后"
    );
    assert.equal(
      formatNextRunCountdown("2026-12-25T10:15:00Z", false, now, 0),
      "已暂停"
    );

    assert.equal(getCronRunStatusMeta("skipped_overlap").tone, "slate");
    assert.equal(getCronRunStatusMeta("skipped_busy").tone, "amber");

    const overlapFb = formatCronTriggerFeedback({
      skipped: true,
      skip_reason: "skipped_overlap",
    });
    assert.equal(overlapFb.tone, "amber");
    assert.ok(overlapFb.message.includes("单飞"));

    const startedFb = formatCronTriggerFeedback({
      triage_id: "trg_cron_1",
      status: "running",
      skipped: false,
    });
    assert.equal(startedFb.tone, "emerald");
    assert.ok(startedFb.message.includes("trg_cron_1"));

    assert.ok(
      formatCronAPIError({ code: "CRON_INTERVAL_TOO_SHORT" }).includes("15 分钟")
    );
  });
});
