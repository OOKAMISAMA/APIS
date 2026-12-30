/**
 * Pure helpers for the Usage Analytics (/usage) module:
 * - UTC date window conversion (24h / 7d / 30d / 90d -> YYYY-MM-DD)
 * - URL search param parsing & legacy /audit?tab=token-usage redirect builder
 * - Null-safe / NaN-safe number, rate, and duration formatters
 * - Chart data normalization for TokenDailyChart, ToolDailyChart, GuardFunnelChart
 * - Drill-down URL builders (Audit Log & Workbench Session)
 *
 * Kept free of Vite `@/` runtime imports so Node's native test runner
 * (`node --test`) can execute deterministic unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import type {
  TokenUsageDailyPointDTO,
  TokenUsagePurpose,
  ToolGuardFunnelResponse,
  ToolUsageCategory,
  ToolUsageDailyPointDTO,
  UsageOrigin,
  UsageWindowPreset,
} from "@/lib/api";

export type UsageTabKey = "tokens" | "tools";

export const DEFAULT_USAGE_TAB: UsageTabKey = "tokens";
export const DEFAULT_USAGE_WINDOW: UsageWindowPreset = "7d";

export const USAGE_WINDOW_OPTIONS: readonly {
  value: UsageWindowPreset;
  label: string;
  shortLabel: string;
}[] = [
  { value: "24h", label: "近 24 小时", shortLabel: "24h" },
  { value: "7d", label: "近 7 天", shortLabel: "7d" },
  { value: "30d", label: "近 30 天", shortLabel: "30d" },
  { value: "90d", label: "近 90 天", shortLabel: "90d" },
] as const;

export const USAGE_ORIGIN_OPTIONS: readonly {
  value: UsageOrigin | "";
  label: string;
}[] = [
  { value: "", label: "全部来源" },
  { value: "web", label: "Web" },
  { value: "mcp", label: "MCP" },
  { value: "cron", label: "Cron" },
  { value: "triage", label: "Triage" },
] as const;

export const TOOL_CATEGORIES_ORDER: readonly ToolUsageCategory[] = [
  "exec",
  "log_inspect",
  "skill",
  "subagent",
  "mcp",
  "other",
] as const;

export const TOOL_CATEGORY_OPTIONS: readonly {
  value: ToolUsageCategory | "";
  label: string;
}[] = [
  { value: "", label: "全部分类" },
  { value: "exec", label: "Shell 命令 (exec)" },
  { value: "log_inspect", label: "日志检索 (log_inspect)" },
  { value: "skill", label: "Ops Skills (skill)" },
  { value: "subagent", label: "子代理分诊 (subagent)" },
  { value: "mcp", label: "外部 MCP (mcp)" },
  { value: "other", label: "其他 (other)" },
] as const;

export interface ToolCategoryMeta {
  key: ToolUsageCategory;
  label: string;
  shortLabel: string;
  colorHex: string;
  dotClass: string;
  badgeClass: string;
}

export const TOOL_CATEGORY_META: Record<ToolUsageCategory, ToolCategoryMeta> = {
  exec: {
    key: "exec",
    label: "Shell 命令",
    shortLabel: "exec",
    colorHex: "#3b82f6",
    dotClass: "bg-blue-500",
    badgeClass: SEMANTIC_STYLES.blue.badge,
  },
  log_inspect: {
    key: "log_inspect",
    label: "日志检索",
    shortLabel: "log_inspect",
    colorHex: "#10b981",
    dotClass: "bg-emerald-500",
    badgeClass: SEMANTIC_STYLES.emerald.badge,
  },
  skill: {
    key: "skill",
    label: "Ops Skills",
    shortLabel: "skill",
    colorHex: "#f59e0b",
    dotClass: "bg-amber-500",
    badgeClass: SEMANTIC_STYLES.amber.badge,
  },
  subagent: {
    key: "subagent",
    label: "子代理分诊",
    shortLabel: "subagent",
    colorHex: "#8b5cf6",
    dotClass: "bg-violet-500",
    badgeClass:
      "border border-violet-500/35 bg-violet-500/15 text-violet-700 dark:text-violet-300",
  },
  mcp: {
    key: "mcp",
    label: "外部 MCP",
    shortLabel: "mcp",
    colorHex: "#06b6d4",
    dotClass: "bg-cyan-500",
    badgeClass:
      "border border-cyan-500/35 bg-cyan-500/15 text-cyan-700 dark:text-cyan-300",
  },
  other: {
    key: "other",
    label: "其他",
    shortLabel: "other",
    colorHex: "#64748b",
    dotClass: "bg-slate-500",
    badgeClass: SEMANTIC_STYLES.slate.badge,
  },
};

export function getToolCategoryMeta(
  category?: string | null
): ToolCategoryMeta {
  const key = (category ?? "").trim().toLowerCase() as ToolUsageCategory;
  if (key in TOOL_CATEGORY_META) {
    return TOOL_CATEGORY_META[key];
  }
  return TOOL_CATEGORY_META.other;
}

export interface AttributionMeta {
  key: string;
  label: string;
  barClass: string;
  badgeClass: string;
}

const ATTRIBUTION_META_MAP: Record<string, AttributionMeta> = {
  chat: {
    key: "chat",
    label: "主对话 (chat)",
    barClass: "bg-blue-500",
    badgeClass: SEMANTIC_STYLES.blue.badge,
  },
  auto_review: {
    key: "auto_review",
    label: "智能自动审查",
    barClass: "bg-indigo-500",
    badgeClass:
      "border border-indigo-500/35 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300",
  },
  triage: {
    key: "triage",
    label: "自主排障 (triage)",
    barClass: "bg-emerald-500",
    badgeClass: SEMANTIC_STYLES.emerald.badge,
  },
  cron: {
    key: "cron",
    label: "定时巡检 (cron)",
    barClass: "bg-amber-500",
    badgeClass: SEMANTIC_STYLES.amber.badge,
  },
  title: {
    key: "title",
    label: "自动标题 (title)",
    barClass: "bg-cyan-500",
    badgeClass:
      "border border-cyan-500/35 bg-cyan-500/15 text-cyan-700 dark:text-cyan-300",
  },
  rollup: {
    key: "rollup",
    label: "上下文压缩 (rollup)",
    barClass: "bg-violet-500",
    badgeClass:
      "border border-violet-500/35 bg-violet-500/15 text-violet-700 dark:text-violet-300",
  },
  other: {
    key: "other",
    label: "其他 (other)",
    barClass: "bg-slate-500",
    badgeClass: SEMANTIC_STYLES.slate.badge,
  },
};

export function getAttributionMeta(
  attribution?: string | null
): AttributionMeta {
  const normalized = (attribution ?? "").trim().toLowerCase();
  if (normalized in ATTRIBUTION_META_MAP) {
    return ATTRIBUTION_META_MAP[normalized];
  }
  if (!normalized) {
    return ATTRIBUTION_META_MAP.other;
  }
  return {
    key: normalized,
    label: normalized,
    barClass: "bg-slate-500",
    badgeClass: SEMANTIC_STYLES.slate.badge,
  };
}

export interface UsageOriginMeta {
  origin: string;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getUsageOriginMeta(origin?: string | null): UsageOriginMeta {
  switch ((origin ?? "").trim().toLowerCase()) {
    case "web":
      return {
        origin: "web",
        label: "Web",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "mcp":
      return {
        origin: "mcp",
        label: "MCP",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "cron":
      return {
        origin: "cron",
        label: "Cron",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "triage":
      return {
        origin: "triage",
        label: "Triage",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    default:
      return {
        origin: origin || "unknown",
        label: origin ? origin.toUpperCase() : "未知",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
  }
}

const TOOL_ERROR_CODE_LABELS: Record<string, string> = {
  exit_nonzero: "非零退出码",
  exec_timeout: "执行超时",
  timeout: "执行超时",
  agent_offline: "节点离线",
  blocked_l1: "L1 策略拦截",
  blocked_l3: "L3 红线拦截",
  approval_rejected: "审批被拒绝",
  approval_expired: "审批已过期",
  canceled: "执行已取消",
  tool_internal_error: "工具内部错误",
  unknown_error: "未知错误",
};

export function formatToolErrorCodeLabel(code?: string | null): string {
  const normalized = (code ?? "").trim().toLowerCase();
  if (!normalized) return "未知错误";
  return TOOL_ERROR_CODE_LABELS[normalized] ?? code!.trim();
}

// ============================================================================
// UTC Date Window Conversion (Strictly Aligned with Lane C API)
// ============================================================================

export interface UsageDateWindow {
  from: string; // YYYY-MM-DD (UTC)
  to: string; // YYYY-MM-DD (UTC)
  days: number;
}

function formatUTCDateDay(date: Date): string {
  const y = date.getUTCFullYear();
  const m = String(date.getUTCMonth() + 1).padStart(2, "0");
  const d = String(date.getUTCDate()).padStart(2, "0");
  return `${y}-${m}-${d}`;
}

/**
 * Converts a UsageWindowPreset into UTC `YYYY-MM-DD` `from` and `to` bounds:
 * - `24h`: todayUTC - 1d .. todayUTC (2 calendar days)
 * - `7d`:  todayUTC - 6d .. todayUTC (7 calendar days)
 * - `30d`: todayUTC - 29d .. todayUTC (30 calendar days)
 * - `90d`: todayUTC - 89d .. todayUTC (90 calendar days)
 */
export function resolveUsageDateWindow(
  preset: UsageWindowPreset,
  now: Date = new Date()
): UsageDateWindow {
  const offsetMap: Record<UsageWindowPreset, number> = {
    "24h": 1,
    "7d": 6,
    "30d": 29,
    "90d": 89,
  };
  const offsetDays = offsetMap[preset] ?? 6;

  const toDate = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate())
  );
  const fromDate = new Date(toDate.getTime() - offsetDays * 86_400_000);

  return {
    from: formatUTCDateDay(fromDate),
    to: formatUTCDateDay(toDate),
    days: offsetDays + 1,
  };
}

export function isValidUsageWindowPreset(
  value?: string | null
): value is UsageWindowPreset {
  return (
    value === "24h" || value === "7d" || value === "30d" || value === "90d"
  );
}

export function isValidUsageOrigin(
  value?: string | null
): value is UsageOrigin {
  return (
    value === "web" ||
    value === "mcp" ||
    value === "cron" ||
    value === "triage"
  );
}

export function isValidToolCategory(
  value?: string | null
): value is ToolUsageCategory {
  return (
    value === "exec" ||
    value === "log_inspect" ||
    value === "skill" ||
    value === "subagent" ||
    value === "mcp" ||
    value === "other"
  );
}

export function isValidUsagePurpose(
  value?: string | null
): value is TokenUsagePurpose {
  return (
    value === "chat" ||
    value === "auto_review" ||
    value === "rollup" ||
    value === "title" ||
    value === "warmer" ||
    value === "triage_subagent" ||
    value === "triage_external" ||
    value === "cron" ||
    value === "connection_test" ||
    value === "unknown"
  );
}

export function isValidUTCDateString(value?: string | null): boolean {
  if (!value || !/^\d{4}-\d{2}-\d{2}$/.test(value)) return false;
  const [y, m, d] = value.split("-").map(Number);
  const dt = new Date(Date.UTC(y, m - 1, d));
  return (
    dt.getUTCFullYear() === y &&
    dt.getUTCMonth() === m - 1 &&
    dt.getUTCDate() === d
  );
}

// ============================================================================
// URL Param Parsing & Legacy /audit?tab=token-usage Redirect
// ============================================================================

export interface ParsedUsageSearchParams {
  tab: UsageTabKey;
  window: UsageWindowPreset;
  origin: UsageOrigin | "";
  providerId: string;
  modelId: string;
  purpose: TokenUsagePurpose | "";
  nodeId: string;
  toolCategory: ToolUsageCategory | "";
}

export function parseUsageSearchParams(
  params: URLSearchParams | string
): ParsedUsageSearchParams {
  const sp =
    typeof params === "string"
      ? new URLSearchParams(params.startsWith("?") ? params.slice(1) : params)
      : params;

  const rawTab = (sp.get("tab") ?? "").trim().toLowerCase();
  const tab: UsageTabKey = rawTab === "tools" ? "tools" : "tokens";

  const rawWindow = (sp.get("window") ?? sp.get("range") ?? "")
    .trim()
    .toLowerCase();
  const windowPreset: UsageWindowPreset = isValidUsageWindowPreset(rawWindow)
    ? rawWindow
    : DEFAULT_USAGE_WINDOW;

  const rawOrigin = (sp.get("origin") ?? "").trim().toLowerCase();
  const origin: UsageOrigin | "" = isValidUsageOrigin(rawOrigin)
    ? rawOrigin
    : "";

  const providerId = (sp.get("provider_id") ?? "").trim();
  const modelId = (sp.get("model_id") ?? "").trim();
  const rawPurpose = (sp.get("purpose") ?? "").trim().toLowerCase();
  const purpose: TokenUsagePurpose | "" = isValidUsagePurpose(rawPurpose)
    ? rawPurpose
    : "";
  const nodeId = (sp.get("node_id") ?? "").trim();

  const rawCategory = (sp.get("tool_category") ?? "").trim().toLowerCase();
  const toolCategory: ToolUsageCategory | "" = isValidToolCategory(rawCategory)
    ? rawCategory
    : "";

  return {
    tab,
    window: windowPreset,
    origin,
    providerId,
    modelId,
    purpose,
    nodeId,
    toolCategory,
  };
}

/**
 * Checks whether `/audit` query params point to the retired Token Usage tab
 * (`?tab=token-usage` or `?tab=token_usage`).
 * Returns the silent redirect target `/usage?tab=tokens...` (preserving time window
 * and compatible filters) or `null` when no redirect is needed.
 */
export function resolveLegacyAuditTokenRedirect(
  params: URLSearchParams | string
): string | null {
  const sp =
    typeof params === "string"
      ? new URLSearchParams(params.startsWith("?") ? params.slice(1) : params)
      : params;

  const rawTab = (sp.get("tab") ?? "").trim().toLowerCase();
  if (rawTab !== "token-usage" && rawTab !== "token_usage") {
    return null;
  }

  const next = new URLSearchParams();
  next.set("tab", "tokens");

  const rawWindow = (sp.get("window") ?? sp.get("range") ?? "")
    .trim()
    .toLowerCase();
  if (isValidUsageWindowPreset(rawWindow)) {
    next.set("window", rawWindow);
  }

  const rawOrigin = (sp.get("origin") ?? "").trim().toLowerCase();
  if (isValidUsageOrigin(rawOrigin)) {
    next.set("origin", rawOrigin);
  }

  const providerId = (sp.get("provider_id") ?? "").trim();
  if (providerId) {
    next.set("provider_id", providerId);
  }

  const modelId = (sp.get("model_id") ?? "").trim();
  if (modelId) {
    next.set("model_id", modelId);
  }

  const sessionId = (sp.get("session_id") ?? "").trim();
  if (sessionId) {
    next.set("session_id", sessionId);
  }

  return `/usage?${next.toString()}`;
}

// ============================================================================
// Null-Safe & NaN-Safe Formatters
// ============================================================================

export const NULL_DISPLAY_PLACEHOLDER = "—";

function sanitizeNonNegative(value?: number | null): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value <= 0) {
    return 0;
  }
  return value;
}

/**
 * Formats a nullable ratio in [0, 1] as percentage (`75.3%`).
 * Explicitly returns `"—"` for `null`, `undefined`, or non-finite values.
 */
export function formatNullablePercent(ratio?: number | null): string {
  if (ratio === null || ratio === undefined || !Number.isFinite(ratio)) {
    return NULL_DISPLAY_PLACEHOLDER;
  }
  const clamped = Math.min(1, Math.max(0, ratio));
  return `${(clamped * 100).toFixed(1)}%`;
}

/**
 * Formats a rate when backed by a denominator count; returns `"—"` if denominator <= 0
 * so empty datasets never falsely display `0.0%` or `NaN%`.
 */
export function formatRateWhenCounted(
  ratio?: number | null,
  denominator?: number | null
): string {
  if (
    denominator === null ||
    denominator === undefined ||
    !Number.isFinite(denominator) ||
    denominator <= 0
  ) {
    return NULL_DISPLAY_PLACEHOLDER;
  }
  return formatNullablePercent(ratio);
}

/**
 * Formats a nullable duration in milliseconds (`642 ms`, `3.18 s`, `2m 15s`).
 * Explicitly returns `"—"` for `null`, `undefined`, `NaN`, or negative values.
 */
export function formatNullableDurationMs(ms?: number | null): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms) || ms < 0) {
    return NULL_DISPLAY_PLACEHOLDER;
  }
  if (ms === 0) return "0 ms";
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms < 10_000 ? 2 : 1)} s`;
  const mins = Math.floor(ms / 60_000);
  const secs = Math.round((ms % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

/**
 * Formats compact integer counts (`0`, `1.2K`, `3.45M`, `1.20B`).
 */
export function formatCompactNumber(value?: number | null): string {
  const n = sanitizeNonNegative(value);
  if (n < 1000) return String(Math.floor(n));
  if (n < 1_000_000) {
    const k = n / 1000;
    return `${k >= 100 ? k.toFixed(0) : k >= 10 ? k.toFixed(1) : k.toFixed(2)}K`;
  }
  if (n < 1_000_000_000) {
    const m = n / 1_000_000;
    return `${m >= 100 ? m.toFixed(0) : m >= 10 ? m.toFixed(1) : m.toFixed(2)}M`;
  }
  return `${(n / 1_000_000_000).toFixed(2)}B`;
}

/**
 * Formats exact integer count with thousand separators.
 */
export function formatExactInteger(value?: number | null): string {
  return Math.floor(sanitizeNonNegative(value)).toLocaleString("en-US");
}

/**
 * Formats `YYYY-MM-DD` to compact `MM-DD` for chart x-axis ticks.
 */
export function formatShortUTCDay(dayUTC?: string | null): string {
  const raw = (dayUTC ?? "").trim();
  const match = raw.match(/^\d{4}-(\d{2})-(\d{2})/);
  if (match) return `${match[1]}-${match[2]}`;
  return raw || NULL_DISPLAY_PLACEHOLDER;
}

// ============================================================================
// Chart Data Normalizers
// ============================================================================

export interface NormalizedTokenDailyPoint {
  dayUTC: string;
  label: string;
  uncachedInput: number;
  cacheRead: number;
  cacheCreation: number;
  output: number;
  stackedTotal: number;
  totalTokens: number;
  totalCalls: number;
  cacheHitRatio: number | null;
}

export interface NormalizedTokenDailyChart {
  points: NormalizedTokenDailyPoint[];
  maxStackedTokens: number;
  hasAnyCacheRatio: boolean;
}

export function buildTokenDailyChartData(
  items?: TokenUsageDailyPointDTO[] | null
): NormalizedTokenDailyChart {
  if (!items || items.length === 0) {
    return {
      points: [],
      maxStackedTokens: 0,
      hasAnyCacheRatio: false,
    };
  }

  let maxStackedTokens = 0;
  let hasAnyCacheRatio = false;

  const points: NormalizedTokenDailyPoint[] = items.map((item) => {
    const uncachedInput = sanitizeNonNegative(item.uncached_input_tokens);
    const cacheRead = sanitizeNonNegative(item.cache_read_tokens);
    const cacheCreation = sanitizeNonNegative(item.cache_creation_tokens);
    const output = sanitizeNonNegative(item.output_tokens);
    const stackedTotal = uncachedInput + cacheRead + cacheCreation + output;
    if (stackedTotal > maxStackedTokens) {
      maxStackedTokens = stackedTotal;
    }

    const ratio =
      item.cache_hit_ratio !== null &&
      item.cache_hit_ratio !== undefined &&
      Number.isFinite(item.cache_hit_ratio)
        ? Math.min(1, Math.max(0, item.cache_hit_ratio))
        : null;
    if (ratio !== null) {
      hasAnyCacheRatio = true;
    }

    return {
      dayUTC: item.day_utc,
      label: formatShortUTCDay(item.day_utc),
      uncachedInput,
      cacheRead,
      cacheCreation,
      output,
      stackedTotal,
      totalTokens: sanitizeNonNegative(item.total_tokens) || stackedTotal,
      totalCalls: sanitizeNonNegative(item.total_calls ?? item.requests),
      cacheHitRatio: ratio,
    };
  });

  return {
    points,
    maxStackedTokens,
    hasAnyCacheRatio,
  };
}

export interface NormalizedToolDailyPoint {
  dayUTC: string;
  label: string;
  counts: Record<ToolUsageCategory, number>;
  totalCalls: number;
  errorCalls: number;
}

export interface NormalizedToolDailyChart {
  points: NormalizedToolDailyPoint[];
  maxTotalCalls: number;
  activeCategories: ToolUsageCategory[];
}

export function buildToolDailyChartData(
  items?: ToolUsageDailyPointDTO[] | null
): NormalizedToolDailyChart {
  if (!items || items.length === 0) {
    return {
      points: [],
      maxTotalCalls: 0,
      activeCategories: [],
    };
  }

  const byDay = new Map<string, NormalizedToolDailyPoint>();
  const categoryTotals: Record<ToolUsageCategory, number> = {
    exec: 0,
    log_inspect: 0,
    skill: 0,
    subagent: 0,
    mcp: 0,
    other: 0,
  };

  for (const row of items) {
    const day = (row.day_utc ?? "").trim();
    if (!day) continue;
    let bucket = byDay.get(day);
    if (!bucket) {
      bucket = {
        dayUTC: day,
        label: formatShortUTCDay(day),
        counts: {
          exec: 0,
          log_inspect: 0,
          skill: 0,
          subagent: 0,
          mcp: 0,
          other: 0,
        },
        totalCalls: 0,
        errorCalls: 0,
      };
      byDay.set(day, bucket);
    }

    const cat: ToolUsageCategory = isValidToolCategory(row.tool_category)
      ? row.tool_category
      : "other";
    const calls = sanitizeNonNegative(row.call_count);
    const errs = sanitizeNonNegative(row.error_count);
    bucket.counts[cat] += calls;
    bucket.totalCalls += calls;
    bucket.errorCalls += errs;
    categoryTotals[cat] += calls;
  }

  const points = Array.from(byDay.values()).sort((a, b) =>
    a.dayUTC.localeCompare(b.dayUTC)
  );
  let maxTotalCalls = 0;
  for (const pt of points) {
    if (pt.totalCalls > maxTotalCalls) {
      maxTotalCalls = pt.totalCalls;
    }
  }

  const activeCategories = TOOL_CATEGORIES_ORDER.filter(
    (cat) => categoryTotals[cat] > 0
  );

  return {
    points,
    maxTotalCalls,
    activeCategories,
  };
}

export type GuardFunnelKey =
  | "auto_allow"
  | "approved"
  | "rejected"
  | "expired"
  | "blocked";

export interface GuardFunnelStep {
  key: GuardFunnelKey;
  label: string;
  description: string;
  count: number;
  shareRatio: number | null;
  barWidthPct: number;
  tone: SemanticTone;
  barClass: string;
  badgeClass: string;
}

export interface NormalizedGuardFunnel {
  total: number;
  steps: GuardFunnelStep[];
}

export function buildGuardFunnelSteps(
  funnel?: ToolGuardFunnelResponse | null
): NormalizedGuardFunnel {
  const autoAllow = sanitizeNonNegative(funnel?.auto_allow);
  const approved = sanitizeNonNegative(funnel?.approved);
  const rejected = sanitizeNonNegative(funnel?.rejected);
  const expired = sanitizeNonNegative(funnel?.expired);
  const blocked = sanitizeNonNegative(funnel?.blocked);

  const total = autoAllow + approved + rejected + expired + blocked;
  const maxCount = Math.max(autoAllow, approved, rejected, expired, blocked, 0);

  const defs: Array<{
    key: GuardFunnelKey;
    label: string;
    description: string;
    count: number;
    tone: SemanticTone;
    barClass: string;
  }> = [
    {
      key: "auto_allow",
      label: "Auto-Mode / L1 自动放行",
      description: "L1 只读或单会话临时全自动放行",
      count: autoAllow,
      tone: "emerald",
      barClass: "bg-emerald-500",
    },
    {
      key: "approved",
      label: "人工批准",
      description: "L2 变更经操作员审批通过",
      count: approved,
      tone: "blue",
      barClass: "bg-blue-500",
    },
    {
      key: "rejected",
      label: "人工拒绝",
      description: "操作员明确驳回的变更命令",
      count: rejected,
      tone: "slate",
      barClass: "bg-slate-500",
    },
    {
      key: "expired",
      label: "审批超时过期",
      description: "待审批窗口内未处理自动过期",
      count: expired,
      tone: "amber",
      barClass: "bg-amber-500",
    },
    {
      key: "blocked",
      label: "L1·L3 硬拦截",
      description: "AST 红线或策略边界直接拦截",
      count: blocked,
      tone: "rose",
      barClass: "bg-rose-500",
    },
  ];

  const steps: GuardFunnelStep[] = defs.map((d) => ({
    key: d.key,
    label: d.label,
    description: d.description,
    count: d.count,
    shareRatio: total > 0 ? d.count / total : null,
    barWidthPct: maxCount > 0 ? (d.count / maxCount) * 100 : 0,
    tone: d.tone,
    barClass: d.barClass,
    badgeClass: SEMANTIC_STYLES[d.tone].badge,
  }));

  return { total, steps };
}

// ============================================================================
// Drill-down URL Builders
// ============================================================================

export interface AuditDrilldownParams {
  commandKey?: string;
  nodeId?: string;
  origin?: UsageOrigin | "";
  window?: UsageWindowPreset;
}

/**
 * Maps Usage Analytics origin & window into `/audit` query parameters so clicking
 * a top command fingerprint or hotspot node lands on a pre-filtered Audit view.
 */
export function buildAuditDrilldownUrl(params: AuditDrilldownParams): string {
  const sp = new URLSearchParams();
  const q = (params.commandKey ?? "").trim();
  if (q && q !== "unknown" && q !== "other") {
    sp.set("q", q);
  }
  const nodeId = (params.nodeId ?? "").trim();
  if (nodeId) {
    sp.set("node_id", nodeId);
  }
  if (params.origin === "web") {
    sp.set("origin", "web");
  } else if (params.origin === "mcp") {
    sp.set("origin", "external");
  } else if (params.origin === "cron" || params.origin === "triage") {
    sp.set("origin", "triage");
  }
  if (
    params.window === "24h" ||
    params.window === "7d" ||
    params.window === "30d" ||
    params.window === "90d"
  ) {
    sp.set("range", params.window);
  }

  const qs = sp.toString();
  return qs ? `/audit?${qs}` : "/audit";
}

export function buildWorkbenchSessionUrl(sessionId: string): string {
  const clean = sessionId.trim();
  return clean ? `/workbench?session=${encodeURIComponent(clean)}` : "/workbench";
}
