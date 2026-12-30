import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  buildAuditDrilldownUrl,
  buildGuardFunnelSteps,
  buildTokenDailyChartData,
  buildToolDailyChartData,
  buildWorkbenchSessionUrl,
  formatCompactNumber,
  formatExactInteger,
  formatNullableDurationMs,
  formatNullablePercent,
  formatRateWhenCounted,
  formatToolErrorCodeLabel,
  getAttributionMeta,
  NULL_DISPLAY_PLACEHOLDER,
  parseUsageSearchParams,
  resolveLegacyAuditTokenRedirect,
  resolveUsageDateWindow,
} from "./usageHelpers.ts";
import {
  getUsagePurposeMeta,
  TOKEN_USAGE_PURPOSE_OPTIONS,
} from "../audit/tokenUsageHelpers.ts";

describe("usageHelpers UTC date window conversion", () => {
  it("converts 24h, 7d, 30d, and 90d presets to exact UTC YYYY-MM-DD bounds", () => {
    const fixedNow = new Date("2026-12-29T07:35:00.000Z");

    assert.deepEqual(resolveUsageDateWindow("24h", fixedNow), {
      from: "2026-12-28",
      to: "2026-12-29",
      days: 2,
    });
    assert.deepEqual(resolveUsageDateWindow("7d", fixedNow), {
      from: "2026-12-23",
      to: "2026-12-29",
      days: 7,
    });
    assert.deepEqual(resolveUsageDateWindow("30d", fixedNow), {
      from: "2026-11-30",
      to: "2026-12-29",
      days: 30,
    });
    assert.deepEqual(resolveUsageDateWindow("90d", fixedNow), {
      from: "2026-10-01",
      to: "2026-12-29",
      days: 90,
    });
  });

  it("handles UTC year boundary transitions cleanly", () => {
    const janFirst = new Date("2027-01-01T00:05:00.000Z");
    assert.deepEqual(resolveUsageDateWindow("24h", janFirst), {
      from: "2026-12-31",
      to: "2027-01-01",
      days: 2,
    });
    assert.deepEqual(resolveUsageDateWindow("7d", janFirst), {
      from: "2026-12-26",
      to: "2027-01-01",
      days: 7,
    });
  });
});

describe("usageHelpers URL parsing and legacy /audit redirect", () => {
  it("parses /usage search params with safe defaults", () => {
    assert.deepEqual(parseUsageSearchParams(""), {
      tab: "tokens",
      window: "7d",
      origin: "",
      providerId: "",
      modelId: "",
      purpose: "",
      nodeId: "",
      toolCategory: "",
    });

    assert.deepEqual(
      parseUsageSearchParams(
        "?tab=tools&window=30d&origin=mcp&purpose=auto_review&node_id=node_01&tool_category=exec"
      ),
      {
        tab: "tools",
        window: "30d",
        origin: "mcp",
        providerId: "",
        modelId: "",
        purpose: "auto_review",
        nodeId: "node_01",
        toolCategory: "exec",
      }
    );

    // Accepts legacy `range` alias and rejects invalid enum values gracefully
    assert.deepEqual(
      parseUsageSearchParams(
        "?tab=bogus&range=90d&origin=invalid&purpose=bogus&tool_category=invalid&provider_id=prov_1&model_id=gpt-5"
      ),
      {
        tab: "tokens",
        window: "90d",
        origin: "",
        providerId: "prov_1",
        modelId: "gpt-5",
        purpose: "",
        nodeId: "",
        toolCategory: "",
      }
    );
  });

  it("silently redirects retired /audit?tab=token-usage and /audit?tab=token_usage while preserving compatible params", () => {
    assert.equal(
      resolveLegacyAuditTokenRedirect("?tab=token-usage"),
      "/usage?tab=tokens"
    );
    assert.equal(
      resolveLegacyAuditTokenRedirect("?tab=token_usage"),
      "/usage?tab=tokens"
    );
    assert.equal(
      resolveLegacyAuditTokenRedirect(
        "?tab=token-usage&range=30d&origin=cron&provider_id=prov_a&session_id=sess_1"
      ),
      "/usage?tab=tokens&window=30d&origin=cron&provider_id=prov_a&session_id=sess_1"
    );
    assert.equal(
      resolveLegacyAuditTokenRedirect("?tab=token_usage&window=90d&origin=web"),
      "/usage?tab=tokens&window=90d&origin=web"
    );
    // Unrelated audit tabs return null (no redirect)
    assert.equal(resolveLegacyAuditTokenRedirect(""), null);
    assert.equal(resolveLegacyAuditTokenRedirect("?tab=commands"), null);
    assert.equal(resolveLegacyAuditTokenRedirect("?tab=triage"), null);
    assert.equal(resolveLegacyAuditTokenRedirect("?tab=upgrades"), null);
  });
});

describe("usageHelpers null-safe and NaN-safe formatters", () => {
  it("formats nullable percentages and never emits NaN%", () => {
    assert.equal(formatNullablePercent(null), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatNullablePercent(undefined), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatNullablePercent(Number.NaN), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(
      formatNullablePercent(Number.POSITIVE_INFINITY),
      NULL_DISPLAY_PLACEHOLDER
    );
    assert.equal(formatNullablePercent(0), "0.0%");
    assert.equal(formatNullablePercent(0.7528), "75.3%");
    assert.equal(formatNullablePercent(1.4), "100.0%");
    assert.equal(formatNullablePercent(-0.2), "0.0%");

    assert.equal(formatRateWhenCounted(0, 0), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatRateWhenCounted(0.95, 0), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatRateWhenCounted(0.9392, 1842), "93.9%");
  });

  it("formats nullable durations and never emits 0ms or NaN for null/invalid inputs", () => {
    assert.equal(formatNullableDurationMs(null), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatNullableDurationMs(undefined), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatNullableDurationMs(Number.NaN), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatNullableDurationMs(-5), NULL_DISPLAY_PLACEHOLDER);
    assert.equal(formatNullableDurationMs(0), "0 ms");
    assert.equal(formatNullableDurationMs(642), "642 ms");
    assert.equal(formatNullableDurationMs(3180), "3.18 s");
    assert.equal(formatNullableDurationMs(14500), "14.5 s");
    assert.equal(formatNullableDurationMs(125000), "2m 5s");
  });

  it("formats compact & exact integers and tool error labels safely", () => {
    assert.equal(formatCompactNumber(null), "0");
    assert.equal(formatCompactNumber(Number.NaN), "0");
    assert.equal(formatCompactNumber(850), "850");
    assert.equal(formatCompactNumber(1842), "1.84K");
    assert.equal(formatCompactNumber(2_500_000), "2.50M");
    assert.equal(formatExactInteger(1842), "1,842");
    assert.equal(formatExactInteger(-10), "0");

    assert.equal(formatToolErrorCodeLabel("exec_timeout"), "执行超时");
    assert.equal(formatToolErrorCodeLabel("blocked_l3"), "L3 红线拦截");
    assert.equal(formatToolErrorCodeLabel("custom_code"), "custom_code");
    assert.equal(formatToolErrorCodeLabel(""), "未知错误");
  });
});

describe("usageHelpers chart data normalizers & drill-down URLs", () => {
  it("normalizes daily token series with null cache_hit_ratio gaps cleanly", () => {
    const empty = buildTokenDailyChartData([]);
    assert.equal(empty.points.length, 0);
    assert.equal(empty.maxStackedTokens, 0);
    assert.equal(empty.hasAnyCacheRatio, false);

    const chart = buildTokenDailyChartData([
      {
        day_utc: "2026-12-27",
        requests: 10,
        total_calls: 10,
        input_tokens: 1000,
        uncached_input_tokens: 300,
        cache_read_tokens: 600,
        cache_creation_tokens: 100,
        output_tokens: 200,
        reasoning_tokens: 0,
        total_tokens: 1200,
        cache_hit_ratio: 0.6,
      },
      {
        day_utc: "2026-12-28",
        requests: 0,
        total_calls: 0,
        input_tokens: 0,
        uncached_input_tokens: 0,
        cache_read_tokens: 0,
        cache_creation_tokens: 0,
        output_tokens: 0,
        reasoning_tokens: 0,
        total_tokens: 0,
        cache_hit_ratio: null,
      },
    ]);

    assert.equal(chart.points.length, 2);
    assert.equal(chart.maxStackedTokens, 1200);
    assert.equal(chart.hasAnyCacheRatio, true);
    assert.equal(chart.points[0].label, "12-27");
    assert.equal(chart.points[0].cacheHitRatio, 0.6);
    assert.equal(chart.points[1].cacheHitRatio, null);
  });

  it("pivots daily tool category points and computes guard funnel shares", () => {
    const toolChart = buildToolDailyChartData([
      { day_utc: "2026-12-28", tool_category: "exec", call_count: 15, error_count: 2 },
      { day_utc: "2026-12-28", tool_category: "skill", call_count: 5, error_count: 0 },
      { day_utc: "2026-12-27", tool_category: "mcp", call_count: 8, error_count: 1 },
    ]);

    assert.equal(toolChart.points.length, 2);
    assert.equal(toolChart.points[0].dayUTC, "2026-12-27");
    assert.equal(toolChart.points[0].totalCalls, 8);
    assert.equal(toolChart.points[1].dayUTC, "2026-12-28");
    assert.equal(toolChart.points[1].totalCalls, 20);
    assert.equal(toolChart.points[1].errorCalls, 2);
    assert.equal(toolChart.maxTotalCalls, 20);
    assert.deepEqual(toolChart.activeCategories, ["exec", "skill", "mcp"]);

    const funnel = buildGuardFunnelSteps({
      from: "2026-12-22",
      to: "2026-12-28",
      auto_allow: 80,
      approved: 10,
      rejected: 4,
      expired: 2,
      blocked: 4,
      server_time: "2026-12-28T00:00:00Z",
    });
    assert.equal(funnel.total, 100);
    assert.equal(funnel.steps.length, 5);
    assert.equal(funnel.steps[0].key, "auto_allow");
    assert.equal(funnel.steps[0].shareRatio, 0.8);
    assert.equal(funnel.steps[4].key, "blocked");
    assert.equal(funnel.steps[4].shareRatio, 0.04);

    const emptyFunnel = buildGuardFunnelSteps(null);
    assert.equal(emptyFunnel.total, 0);
    assert.equal(emptyFunnel.steps[0].shareRatio, null);
  });

  it("builds Audit and Workbench drill-down URLs accurately", () => {
    assert.equal(
      buildAuditDrilldownUrl({
        commandKey: "docker logs",
        nodeId: "node_prod_1",
        origin: "mcp",
        window: "7d",
      }),
      "/audit?q=docker+logs&node_id=node_prod_1&origin=external&range=7d"
    );
    assert.equal(
      buildAuditDrilldownUrl({
        commandKey: "unknown",
        nodeId: "node_a",
        origin: "cron",
        window: "90d",
      }),
      "/audit?node_id=node_a&origin=triage&range=90d"
    );
    assert.equal(
      buildWorkbenchSessionUrl("sess/123"),
      "/workbench?session=sess%2F123"
    );
  });

  it("maps auto_review attribution and purpose to localized Chinese labels without raw underscore enums", () => {
    const attrMeta = getAttributionMeta("auto_review");
    assert.equal(attrMeta.key, "auto_review");
    assert.equal(attrMeta.label, "智能自动审查");
    assert.equal(attrMeta.label.includes("auto_review"), false);
    assert.equal(attrMeta.barClass, "bg-indigo-500");

    const purposeMeta = getUsagePurposeMeta("auto_review");
    assert.equal(purposeMeta.purpose, "auto_review");
    assert.equal(purposeMeta.label, "智能自动审查");
    assert.ok(
      TOKEN_USAGE_PURPOSE_OPTIONS.some(
        (opt) => opt.value === "auto_review" && opt.label === "智能自动审查"
      )
    );
  });
});
