import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { describe, it } from "node:test";
import {
  computeExactCoverageRate,
  computeReasoningShare,
  computeStackedBarSegments,
  computeVisibleOutputTokens,
  formatExactCoverageBadge,
  formatExactTokenCount,
  formatUsageBucketLabel,
  formatUsageRatePct,
  getUsageOutcomeMeta,
  getUsagePurposeMeta,
  getUsageSourceBadgeLabel,
  getUsageStatusMeta,
  TOKEN_USAGE_PURPOSE_OPTIONS,
  TOKEN_USAGE_RANGE_OPTIONS,
} from "./tokenUsageHelpers.ts";

describe("tokenUsageHelpers metadata mappings", () => {
  it("maps all 9 purpose enum values and safely degrades unknown/empty inputs", () => {
    const expected: Record<string, string> = {
      chat: "主对话",
      triage_subagent: "子代理分诊",
      triage_external: "外部委托",
      cron: "定时巡检",
      rollup: "上下文压缩",
      warmer: "缓存预热",
      title: "自动标题",
      connection_test: "连通性测试",
      unknown: "未知",
    };

    for (const [purpose, label] of Object.entries(expected)) {
      const meta = getUsagePurposeMeta(purpose);
      assert.equal(meta.purpose, purpose);
      assert.equal(meta.label, label);
      assert.ok(meta.style.badge.length > 0);
    }

    assert.equal(getUsagePurposeMeta("unexpected_value").purpose, "unknown");
    assert.equal(getUsagePurposeMeta("unexpected_value").label, "未知");
    assert.equal(getUsagePurposeMeta(null).label, "未知");
    assert.equal(getUsagePurposeMeta(undefined).label, "未知");

    assert.equal(TOKEN_USAGE_PURPOSE_OPTIONS.length, 9);
    assert.deepEqual(
      TOKEN_USAGE_RANGE_OPTIONS.map((o) => o.value),
      ["24h", "7d", "30d", "90d"]
    );
  });

  it("maps usage_status and outcome enums with safe fallbacks", () => {
    assert.equal(getUsageStatusMeta("exact").label, "精确");
    assert.equal(getUsageStatusMeta("exact").tone, "emerald");
    assert.equal(getUsageStatusMeta("partial").label, "部分");
    assert.equal(getUsageStatusMeta("partial").tone, "amber");
    assert.equal(getUsageStatusMeta("unavailable").label, "缺失");
    assert.equal(getUsageStatusMeta("unavailable").tone, "slate");
    assert.equal(getUsageStatusMeta("bogus").status, "unavailable");
    assert.equal(getUsageStatusMeta(undefined).label, "缺失");

    assert.equal(getUsageOutcomeMeta("completed").label, "成功");
    assert.equal(getUsageOutcomeMeta("completed").tone, "emerald");
    assert.equal(getUsageOutcomeMeta("cancelled").label, "已取消");
    assert.equal(getUsageOutcomeMeta("canceled").label, "已取消");
    assert.equal(getUsageOutcomeMeta("cancelled").tone, "amber");
    assert.equal(getUsageOutcomeMeta("error").label, "失败");
    assert.equal(getUsageOutcomeMeta("error").tone, "rose");
    assert.equal(getUsageOutcomeMeta("unknown_outcome").label, "未知");
    assert.equal(getUsageOutcomeMeta(null).label, "未知");
  });

  it("formats data source badges accurately", () => {
    assert.equal(
      getUsageSourceBadgeLabel("events", "hour"),
      "热明细 / 小时级"
    );
    assert.equal(getUsageSourceBadgeLabel("events", "day"), "热明细 / 天级");
    assert.equal(
      getUsageSourceBadgeLabel("daily_rollup", "day"),
      "日聚合 / 天级"
    );
  });
});

describe("tokenUsageHelpers coverage and derived metrics", () => {
  it("computes exact coverage rate and badge text with boundary safety", () => {
    assert.equal(computeExactCoverageRate(null), 0);
    assert.equal(
      computeExactCoverageRate({ requests: 0, exact_usage_requests: 0 }),
      0
    );
    assert.equal(
      computeExactCoverageRate({ requests: -5, exact_usage_requests: 3 }),
      0
    );
    assert.equal(
      computeExactCoverageRate({ requests: 100, exact_usage_requests: 120 }),
      1
    );

    const rate = computeExactCoverageRate({
      requests: 428,
      exact_usage_requests: 420,
    });
    assert.ok(Math.abs(rate - 420 / 428) < 1e-9);
    assert.equal(
      formatExactCoverageBadge({ requests: 428, exact_usage_requests: 420 }),
      "98.1% 精确"
    );
    assert.equal(
      formatExactCoverageBadge({ total_requests: 10, exact_usage_requests: 9 }),
      "90.0% 精确"
    );
    assert.equal(
      formatExactCoverageBadge({ requests: 0, exact_usage_requests: 0 }),
      "0.0% 精确"
    );
  });

  it("computes visible output tokens and reasoning share safely", () => {
    assert.equal(computeVisibleOutputTokens(1000, 350), 650);
    assert.equal(computeVisibleOutputTokens(1000, 0), 1000);
    assert.equal(computeVisibleOutputTokens(1000, -50), 1000);
    assert.equal(computeVisibleOutputTokens(300, 500), 0);
    assert.equal(computeVisibleOutputTokens(-10, 5), 0);
    assert.equal(computeVisibleOutputTokens(Number.NaN, 10), 0);

    assert.equal(computeReasoningShare(0, 0), 0);
    assert.equal(computeReasoningShare(0, 100), 0);
    assert.equal(computeReasoningShare(-100, 50), 0);
    assert.equal(computeReasoningShare(1000, -20), 0);
    assert.equal(computeReasoningShare(400, 100), 0.25);
    assert.equal(computeReasoningShare(300, 500), 1);

    assert.equal(formatUsageRatePct(0.7528), "75.3%");
    assert.equal(formatUsageRatePct(-0.2), "0.0%");
    assert.equal(formatUsageRatePct(1.5), "100.0%");
    assert.equal(formatUsageRatePct(Number.NaN), "0.0%");
    assert.equal(formatExactTokenCount(1820400), "1,820,400");
    assert.equal(formatExactTokenCount(-10), "0");
  });
});

describe("tokenUsageHelpers stacked bar normalization", () => {
  it("handles zero, null, NaN, and negative inputs safely", () => {
    const empty = computeStackedBarSegments(null, 1000);
    assert.deepEqual(empty, {
      totalTokens: 0,
      totalHeightPct: 0,
      cacheReadPct: 0,
      uncachedInputPct: 0,
      cacheWritePct: 0,
      outputPct: 0,
    });

    const zeroMax = computeStackedBarSegments(
      {
        cache_read_tokens: 100,
        uncached_input_tokens: 50,
        cache_write_tokens: 20,
        output_tokens: 30,
      },
      0
    );
    assert.equal(zeroMax.totalTokens, 200);
    assert.equal(zeroMax.totalHeightPct, 0);

    const negatives = computeStackedBarSegments(
      {
        cache_read_tokens: -100,
        uncached_input_tokens: Number.NaN,
        cache_write_tokens: 0,
        output_tokens: 0,
      },
      500
    );
    assert.equal(negatives.totalTokens, 0);
    assert.equal(negatives.totalHeightPct, 0);
  });

  it("normalizes 100% cache hit, mixed segments, and single-bucket peak overflow", () => {
    const fullCache = computeStackedBarSegments(
      {
        cache_read_tokens: 5000,
        uncached_input_tokens: 0,
        cache_write_tokens: 0,
        output_tokens: 0,
      },
      5000
    );
    assert.equal(fullCache.totalTokens, 5000);
    assert.equal(fullCache.totalHeightPct, 100);
    assert.equal(fullCache.cacheReadPct, 100);
    assert.equal(fullCache.uncachedInputPct, 0);
    assert.equal(fullCache.cacheWritePct, 0);
    assert.equal(fullCache.outputPct, 0);

    const mixed = computeStackedBarSegments(
      {
        cache_read_tokens: 500,
        uncached_input_tokens: 250,
        cache_write_tokens: 100,
        output_tokens: 150,
      },
      2000
    );
    assert.equal(mixed.totalTokens, 1000);
    assert.equal(mixed.totalHeightPct, 50);
    assert.equal(mixed.cacheReadPct, 25);
    assert.equal(mixed.uncachedInputPct, 12.5);
    assert.equal(mixed.cacheWritePct, 5);
    assert.equal(mixed.outputPct, 7.5);

    // If a bucket sum exceeds passed maxTotal, denominator clamps so totalHeightPct never exceeds 100
    const overflow = computeStackedBarSegments(
      {
        cache_read_tokens: 600,
        uncached_input_tokens: 400,
        cache_write_tokens: 0,
        output_tokens: 0,
      },
      500
    );
    assert.equal(overflow.totalHeightPct, 100);
    assert.equal(overflow.cacheReadPct, 60);
    assert.equal(overflow.uncachedInputPct, 40);
  });
});

describe("tokenUsageHelpers bucket label formatting", () => {
  it("formats day and hour buckets cleanly", () => {
    assert.equal(formatUsageBucketLabel("2026-12-27", "day"), "12-27");
    assert.equal(
      formatUsageBucketLabel("2026-12-27T00:00:00Z", "day"),
      "12-27"
    );

    const isoHour = "2026-12-27T14:00:00Z";
    const expectedDate = new Date(isoHour);
    const pad = (n: number) => String(n).padStart(2, "0");
    const expectedLocalHour = `${pad(expectedDate.getMonth() + 1)}-${pad(
      expectedDate.getDate()
    )} ${pad(expectedDate.getHours())}:00`;
    assert.equal(formatUsageBucketLabel(isoHour, "hour"), expectedLocalHour);

    assert.equal(formatUsageBucketLabel("", "day"), "--");
    assert.equal(formatUsageBucketLabel(null, "hour"), "--");
  });
});

describe("TokenUsageTab & workbench mobile/state regressions (M-06, L-06, M-12, L-07)", () => {
  it("enforces queryKey-bound summary state, server-window events alignment, top_sessions_partial notice, and 44px mobile touch targets", () => {
    const tokenUsageSrc = readFileSync(
      new URL("./TokenUsageTab.tsx", import.meta.url),
      "utf8"
    );
    const logInspectSrc = readFileSync(
      new URL("../workbench/components/LogInspectCard.tsx", import.meta.url),
      "utf8"
    );
    const composerSrc = readFileSync(
      new URL("../workbench/components/ChatComposer.tsx", import.meta.url),
      "utf8"
    );

    // M-06: queryKey-bound summary cleared on fetch/error; never show complete badge on failure/zero
    assert.ok(tokenUsageSrc.includes("activeSummaryKey"));
    assert.ok(tokenUsageSrc.includes("setSummaryEntry(null)"));
    assert.ok(tokenUsageSrc.includes("totals.requests === 0"));
    assert.ok(tokenUsageSrc.includes("统计加载失败"));

    // L-06: events query reuses frozen server summary.range.from & summary.range.to (no browser Date.now)
    assert.equal(tokenUsageSrc.includes("Date.now()"), false);
    assert.ok(tokenUsageSrc.includes("from: summaryFromIso"));
    assert.ok(tokenUsageSrc.includes("to: summaryToIso"));

    // M-12 & L-05: top_sessions_partial notice & write_failed_events visibility
    assert.ok(tokenUsageSrc.includes("top_sessions_partial"));
    assert.ok(tokenUsageSrc.includes("token-usage-top-sessions-partial-notice"));
    assert.ok(tokenUsageSrc.includes("write_failed_events"));

    // L-07: >=44px mobile touch targets on secondary controls
    assert.ok(tokenUsageSrc.includes('data-testid="token-usage-clear-session-filter"'));
    assert.ok(logInspectSrc.includes("min-h-[44px]"));
    assert.ok(composerSrc.includes("min-h-[44px] min-w-[44px]"));
  });
});
