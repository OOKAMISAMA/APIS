/**
 * Pure helpers for the Audit Page "Token 用量" tab and SessionDiagnosticsDrawer
 * token usage ledger display.
 *
 * Kept free of Vite `@/` runtime imports so Node's native test runner
 * (`node --test`) can execute unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import type {
  TokenUsageOutcome,
  TokenUsagePurpose,
  TokenUsageRangePreset,
  TokenUsageSeriesPointDTO,
  TokenUsageStatus,
  TokenUsageTotalsDTO,
} from "@/lib/api";

export const TOKEN_USAGE_RANGE_OPTIONS: readonly {
  value: Exclude<TokenUsageRangePreset, "custom">;
  label: string;
}[] = [
  { value: "24h", label: "近 24 小时" },
  { value: "7d", label: "近 7 天" },
  { value: "30d", label: "近 30 天" },
  { value: "90d", label: "近 90 天" },
] as const;

export const TOKEN_USAGE_PURPOSE_OPTIONS: readonly {
  value: TokenUsagePurpose | "";
  label: string;
}[] = [
  { value: "", label: "全部来源" },
  { value: "chat", label: "主对话" },
  { value: "auto_review", label: "智能自动审查" },
  { value: "triage_subagent", label: "子代理分诊" },
  { value: "triage_external", label: "外部委托" },
  { value: "cron", label: "定时巡检" },
  { value: "rollup", label: "上下文压缩" },
  { value: "warmer", label: "缓存预热" },
  { value: "title", label: "自动标题" },
  { value: "connection_test", label: "连通性测试" },
] as const;

export interface UsagePurposeMeta {
  purpose: TokenUsagePurpose;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getUsagePurposeMeta(
  purpose?: TokenUsagePurpose | string | null
): UsagePurposeMeta {
  switch ((purpose ?? "").trim().toLowerCase()) {
    case "chat":
      return {
        purpose: "chat",
        label: "主对话",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "auto_review":
      return {
        purpose: "auto_review",
        label: "智能自动审查",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "triage_subagent":
      return {
        purpose: "triage_subagent",
        label: "子代理分诊",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "triage_external":
      return {
        purpose: "triage_external",
        label: "外部委托",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "cron":
      return {
        purpose: "cron",
        label: "定时巡检",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "rollup":
      return {
        purpose: "rollup",
        label: "上下文压缩",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    case "warmer":
      return {
        purpose: "warmer",
        label: "缓存预热",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "title":
      return {
        purpose: "title",
        label: "自动标题",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    case "connection_test":
      return {
        purpose: "connection_test",
        label: "连通性测试",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    case "unknown":
    default:
      return {
        purpose: "unknown",
        label: "未知",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
  }
}

export interface UsageStatusMeta {
  status: TokenUsageStatus;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getUsageStatusMeta(
  status?: TokenUsageStatus | string | null
): UsageStatusMeta {
  switch ((status ?? "").trim().toLowerCase()) {
    case "exact":
      return {
        status: "exact",
        label: "精确",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "partial":
      return {
        status: "partial",
        label: "部分",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "unavailable":
    default:
      return {
        status: "unavailable",
        label: "缺失",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
  }
}

export interface UsageOutcomeMeta {
  outcome: TokenUsageOutcome;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getUsageOutcomeMeta(
  outcome?: TokenUsageOutcome | string | null
): UsageOutcomeMeta {
  switch ((outcome ?? "").trim().toLowerCase()) {
    case "completed":
      return {
        outcome: "completed",
        label: "成功",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "cancelled":
    case "canceled":
      return {
        outcome: "cancelled",
        label: "已取消",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "error":
      return {
        outcome: "error",
        label: "失败",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
      };
    default:
      return {
        outcome: "error",
        label: "未知",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
  }
}

function sanitizeNonNegative(value?: number | null): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value <= 0) {
    return 0;
  }
  return value;
}

export type CoverageTotalsLike =
  | Pick<TokenUsageTotalsDTO, "requests" | "exact_usage_requests">
  | { total_requests?: number; requests?: number; exact_usage_requests?: number };

/**
 * Computes exact usage coverage rate in [0, 1]: `exact_usage_requests / requests`.
 * Returns `0` when total requests is 0 or invalid.
 */
export function computeExactCoverageRate(
  totals?: CoverageTotalsLike | null
): number {
  if (!totals) return 0;
  const totalReq = sanitizeNonNegative(
    "requests" in totals && typeof totals.requests === "number"
      ? totals.requests
      : "total_requests" in totals
        ? totals.total_requests
        : 0
  );
  if (totalReq <= 0) return 0;
  const exactReq = sanitizeNonNegative(totals.exact_usage_requests);
  return Math.min(1, Math.max(0, exactReq / totalReq));
}

export function formatExactCoverageBadge(
  totals?: CoverageTotalsLike | null
): string {
  const rate = computeExactCoverageRate(totals);
  return `${(rate * 100).toFixed(1)}% 精确`;
}

/**
 * Derives visible output tokens = max(0, output - max(0, reasoning)).
 */
export function computeVisibleOutputTokens(
  output?: number | null,
  reasoning?: number | null
): number {
  const safeOut = sanitizeNonNegative(output);
  const safeReasoning = sanitizeNonNegative(reasoning);
  return Math.max(0, safeOut - safeReasoning);
}

/**
 * Computes reasoning share of total output tokens, clamped to [0, 1].
 */
export function computeReasoningShare(
  output?: number | null,
  reasoning?: number | null
): number {
  const safeOut = sanitizeNonNegative(output);
  if (safeOut <= 0) return 0;
  const safeReasoning = sanitizeNonNegative(reasoning);
  return Math.min(1, Math.max(0, safeReasoning / safeOut));
}

export interface StackedBarSegments {
  totalTokens: number;
  totalHeightPct: number;
  cacheReadPct: number;
  uncachedInputPct: number;
  cacheWritePct: number;
  outputPct: number;
}

export type StackedBarPointLike = Pick<
  TokenUsageSeriesPointDTO,
  | "cache_read_tokens"
  | "uncached_input_tokens"
  | "cache_write_tokens"
  | "output_tokens"
>;

/**
 * Normalizes a single time bucket into percentage heights (0..100) relative to `maxTotal`
 * for a CSS/SVG stacked column chart. Guards against 0, NaN, negatives, and points
 * exceeding `maxTotal`.
 */
export function computeStackedBarSegments(
  point?: Partial<StackedBarPointLike> | null,
  maxTotal?: number | null
): StackedBarSegments {
  if (!point) {
    return {
      totalTokens: 0,
      totalHeightPct: 0,
      cacheReadPct: 0,
      uncachedInputPct: 0,
      cacheWritePct: 0,
      outputPct: 0,
    };
  }

  const cacheRead = sanitizeNonNegative(point.cache_read_tokens);
  const uncachedInput = sanitizeNonNegative(point.uncached_input_tokens);
  const cacheWrite = sanitizeNonNegative(point.cache_write_tokens);
  const output = sanitizeNonNegative(point.output_tokens);
  const sum = cacheRead + uncachedInput + cacheWrite + output;

  const safeMax = sanitizeNonNegative(maxTotal);
  if (sum <= 0 || safeMax <= 0) {
    return {
      totalTokens: sum,
      totalHeightPct: 0,
      cacheReadPct: 0,
      uncachedInputPct: 0,
      cacheWritePct: 0,
      outputPct: 0,
    };
  }

  const denom = Math.max(safeMax, sum);
  const cacheReadPct = (cacheRead / denom) * 100;
  const uncachedInputPct = (uncachedInput / denom) * 100;
  const cacheWritePct = (cacheWrite / denom) * 100;
  const outputPct = (output / denom) * 100;
  const totalHeightPct = Math.min(
    100,
    cacheReadPct + uncachedInputPct + cacheWritePct + outputPct
  );

  return {
    totalTokens: sum,
    totalHeightPct,
    cacheReadPct,
    uncachedInputPct,
    cacheWritePct,
    outputPct,
  };
}

/**
 * Formats a time bucket label:
 * - `hour`: `MM-DD HH:00` (in local timezone when ISO timestamp is valid)
 * - `day`:  `MM-DD`
 */
export function formatUsageBucketLabel(
  bucket?: string | null,
  granularity?: string | null
): string {
  const raw = (bucket ?? "").trim();
  if (!raw) return "--";

  const pad = (n: number) => String(n).padStart(2, "0");
  const gran = (granularity ?? "").trim().toLowerCase();

  if (gran === "hour") {
    const parsed = new Date(raw);
    if (!Number.isNaN(parsed.getTime())) {
      return `${pad(parsed.getMonth() + 1)}-${pad(parsed.getDate())} ${pad(
        parsed.getHours()
      )}:00`;
    }
    const isoMatch = raw.match(/^\d{4}-(\d{2})-(\d{2})[T ](\d{2})/);
    if (isoMatch) {
      return `${isoMatch[1]}-${isoMatch[2]} ${isoMatch[3]}:00`;
    }
    return raw;
  }

  const dayMatch = raw.match(/^\d{4}-(\d{2})-(\d{2})/);
  if (dayMatch) {
    return `${dayMatch[1]}-${dayMatch[2]}`;
  }
  const parsed = new Date(raw);
  if (!Number.isNaN(parsed.getTime())) {
    return `${pad(parsed.getMonth() + 1)}-${pad(parsed.getDate())}`;
  }
  return raw;
}

export function formatExactTokenCount(value?: number | null): string {
  return Math.floor(sanitizeNonNegative(value)).toLocaleString("en-US");
}

export function formatUsageRatePct(rate?: number | null): string {
  if (typeof rate !== "number" || !Number.isFinite(rate) || rate <= 0) {
    return "0.0%";
  }
  const clamped = Math.min(1, Math.max(0, rate));
  return `${(clamped * 100).toFixed(1)}%`;
}

export function getUsageSourceBadgeLabel(
  source?: string | null,
  granularity?: string | null
): string {
  const src = (source ?? "").trim().toLowerCase();
  const gran = (granularity ?? "").trim().toLowerCase();
  if (src === "daily_rollup") {
    return "日聚合 / 天级";
  }
  if (gran === "hour") {
    return "热明细 / 小时级";
  }
  return "热明细 / 天级";
}
