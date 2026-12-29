import { useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  Activity,
  AlertTriangle,
  BarChart3,
  Brain,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Clock,
  Cpu,
  Database,
  ExternalLink,
  Filter,
  Layers,
  Loader2,
  MessageSquare,
  Sparkles,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type LLMProviderDTO,
  type TokenUsageEventDTO,
  type TokenUsageOutcome,
  type TokenUsagePurpose,
  type TokenUsageRangePreset,
  type TokenUsageSeriesPointDTO,
  type TokenUsageStatus,
  type TokenUsageSummaryResponse,
} from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  formatAuditShortTime,
  formatAuditTimestamp,
  formatDurationMs,
} from "./auditUtils";
import { formatCompactTokens } from "./triageHelpers";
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
} from "./tokenUsageHelpers";

const EVENTS_PAGE_SIZE = 20;

export interface TokenUsageTabProps {
  refreshToken: number;
  initialSessionId?: string | null;
  initialCronJobId?: string | null;
  onClearSessionId?: () => void;
  onClearCronJobId?: () => void;
  onOpenTriageRun: (runId: string) => void;
}

export function TokenUsageTab({
  refreshToken,
  initialSessionId = null,
  initialCronJobId = null,
  onClearSessionId,
  onClearCronJobId,
  onOpenTriageRun,
}: TokenUsageTabProps) {
  const navigate = useNavigate();

  // Filter state
  const [rangePreset, setRangePreset] =
    useState<Exclude<TokenUsageRangePreset, "custom">>("7d");
  const [purpose, setPurpose] = useState<TokenUsagePurpose | "">("");
  const [providerId, setProviderId] = useState("");
  const [sessionId, setSessionId] = useState<string>(initialSessionId ?? "");
  const [cronJobId, setCronJobId] = useState<string>(initialCronJobId ?? "");
  const [usageStatusFilter, setUsageStatusFilter] = useState<
    TokenUsageStatus | ""
  >("");
  const [outcomeFilter, setOutcomeFilter] = useState<TokenUsageOutcome | "">(
    ""
  );

  // Sync URL-driven filters when navigating via deep link
  useEffect(() => {
    setSessionId(initialSessionId ?? "");
    setEventsPage(0);
  }, [initialSessionId]);

  useEffect(() => {
    setCronJobId(initialCronJobId ?? "");
    setEventsPage(0);
  }, [initialCronJobId]);

  // Known LLM providers (fetched silently on mount)
  const [knownProviders, setKnownProviders] = useState<LLMProviderDTO[]>([]);

  useEffect(() => {
    const controller = new AbortController();
    api.settings
      .listLLMProviders(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setKnownProviders(res.providers ?? []);
        }
      })
      .catch(() => {
        // Non-blocking: dropdown still merges historical providers from summary.
      });
    return () => controller.abort();
  }, []);

  const [localRefreshTick, setLocalRefreshTick] = useState(0);

  // Summary state (bound to activeSummaryKey so stale values never leak across filters, M-06)
  const activeSummaryKey = useMemo(
    () =>
      JSON.stringify([
        rangePreset,
        purpose,
        providerId,
        sessionId,
        cronJobId,
        refreshToken,
        localRefreshTick,
      ]),
    [
      rangePreset,
      purpose,
      providerId,
      sessionId,
      cronJobId,
      refreshToken,
      localRefreshTick,
    ]
  );
  const [summaryEntry, setSummaryEntry] = useState<{
    key: string;
    data: TokenUsageSummaryResponse;
  } | null>(null);
  const summary =
    summaryEntry && summaryEntry.key === activeSummaryKey
      ? summaryEntry.data
      : null;
  const [summaryLoading, setSummaryLoading] = useState(true);
  const [summaryError, setSummaryError] = useState<string | null>(null);

  // Active inspected bucket in stacked chart
  const [activeBucketKey, setActiveBucketKey] = useState<string | null>(null);

  // Collapsible events ledger state
  const [eventsExpanded, setEventsExpanded] = useState(true);
  const [eventsPage, setEventsPage] = useState(0);
  const [events, setEvents] = useState<TokenUsageEventDTO[]>([]);
  const [eventsTotal, setEventsTotal] = useState(0);
  const [eventsLoading, setEventsLoading] = useState(true);
  const [eventsError, setEventsError] = useState<string | null>(null);

  // Fetch usage summary
  useEffect(() => {
    const controller = new AbortController();
    setSummaryEntry(null);
    setEvents([]);
    setEventsTotal(0);
    setSummaryLoading(true);
    setSummaryError(null);

    api
      .getTokenUsageSummary(
        {
          range: rangePreset,
          purpose: purpose || undefined,
          provider_id: providerId || undefined,
          session_id: sessionId || undefined,
          cron_job_id: cronJobId || undefined,
        },
        controller.signal
      )
      .then((res) => {
        if (!controller.signal.aborted) {
          setSummaryEntry({ key: activeSummaryKey, data: res });
          setActiveBucketKey(null);
        }
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (!controller.signal.aborted) {
          setSummaryEntry(null);
          setSummaryError(
            err instanceof APIError
              ? err.message
              : "加载 Token 用量统计失败，请检查网络连接"
          );
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setSummaryLoading(false);
        }
      });

    return () => controller.abort();
  }, [
    activeSummaryKey,
    rangePreset,
    purpose,
    providerId,
    sessionId,
    cronJobId,
    refreshToken,
    localRefreshTick,
  ]);

  // L-06: Reuse frozen server summary window (range.from / range.to) for paginated
  // events ledger so browser clock skew or pagination never drifts from KPI totals.
  const summaryFromIso = summary?.range?.from ?? "";
  const summaryToIso = summary?.range?.to ?? "";

  useEffect(() => {
    if (!eventsExpanded) return undefined;
    if (!summaryFromIso || !summaryToIso) {
      setEvents([]);
      setEventsTotal(0);
      setEventsError(null);
      setEventsLoading(summaryLoading);
      return undefined;
    }

    const controller = new AbortController();
    setEventsLoading(true);
    setEventsError(null);

    api
      .listTokenUsageEvents(
        {
          from: summaryFromIso,
          to: summaryToIso,
          purpose: purpose || undefined,
          provider_id: providerId || undefined,
          session_id: sessionId || undefined,
          cron_job_id: cronJobId || undefined,
          usage_status: usageStatusFilter || undefined,
          outcome: outcomeFilter || undefined,
          limit: EVENTS_PAGE_SIZE,
          offset: eventsPage * EVENTS_PAGE_SIZE,
        },
        controller.signal
      )
      .then((res) => {
        if (!controller.signal.aborted) {
          setEvents(res.items ?? []);
          setEventsTotal(res.total ?? 0);
        }
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (!controller.signal.aborted) {
          setEvents([]);
          setEventsTotal(0);
          setEventsError(
            err instanceof APIError
              ? err.message
              : "加载 Token 调用明细流水失败，请检查网络连接"
          );
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setEventsLoading(false);
        }
      });

    return () => controller.abort();
  }, [
    eventsExpanded,
    summaryFromIso,
    summaryToIso,
    summaryLoading,
    purpose,
    providerId,
    sessionId,
    cronJobId,
    usageStatusFilter,
    outcomeFilter,
    eventsPage,
  ]);

  // Merge active LLM providers + historical providers from summary so deleted providers remain filterable
  const providerOptions = useMemo(() => {
    const map = new Map<
      string,
      { id: string; label: string; deleted: boolean }
    >();
    for (const p of knownProviders) {
      if (!p.id) continue;
      const typeSuffix = p.provider_type ? ` (${p.provider_type})` : "";
      map.set(p.id, {
        id: p.id,
        label: `${p.name || p.id}${typeSuffix}`,
        deleted: false,
      });
    }
    for (const row of summary?.by_provider_model ?? []) {
      if (!row.provider_id || map.has(row.provider_id)) continue;
      const name = row.provider_name || row.provider_id;
      const typeSuffix = row.provider_type ? ` (${row.provider_type})` : "";
      map.set(row.provider_id, {
        id: row.provider_id,
        label: `${name}${typeSuffix} · 历史`,
        deleted: true,
      });
    }
    if (providerId && !map.has(providerId)) {
      map.set(providerId, {
        id: providerId,
        label: providerId,
        deleted: true,
      });
    }
    return Array.from(map.values()).sort((a, b) =>
      a.label.localeCompare(b.label, "zh-CN")
    );
  }, [knownProviders, summary?.by_provider_model, providerId]);

  const handleClearSession = useCallback(() => {
    setSessionId("");
    setEventsPage(0);
    onClearSessionId?.();
  }, [onClearSessionId]);

  const handleClearCronJob = useCallback(() => {
    setCronJobId("");
    setEventsPage(0);
    onClearCronJobId?.();
  }, [onClearCronJobId]);

  const handleFilterBySession = useCallback((targetSessionId: string) => {
    const clean = targetSessionId.trim();
    if (!clean) return;
    setSessionId(clean);
    setEventsPage(0);
  }, []);

  const handleTogglePurposeFilter = useCallback(
    (clickedPurpose: TokenUsagePurpose) => {
      setPurpose((prev) => (prev === clickedPurpose ? "" : clickedPurpose));
      setEventsPage(0);
    },
    []
  );

  const totals = summary?.totals;
  const series = summary?.series ?? [];
  const byPurpose = summary?.by_purpose ?? [];
  const byProviderModel = summary?.by_provider_model ?? [];
  const topSessions = summary?.top_sessions ?? [];
  const topSessionsPartial = Boolean(summary?.top_sessions_partial);
  const recorderHealth = summary?.recorder_health;
  const hasRecorderDegradation =
    (recorderHealth?.dropped_events ?? 0) > 0 ||
    (recorderHealth?.write_errors ?? 0) > 0 ||
    (recorderHealth?.write_failed_events ?? 0) > 0;

  const maxSeriesTokens = useMemo(() => {
    let maxVal = 0;
    for (const pt of series) {
      const sum =
        Math.max(0, pt.cache_read_tokens) +
        Math.max(0, pt.uncached_input_tokens) +
        Math.max(0, pt.cache_write_tokens) +
        Math.max(0, pt.output_tokens);
      if (sum > maxVal) maxVal = sum;
    }
    return maxVal;
  }, [series]);

  const activeBucketPoint: TokenUsageSeriesPointDTO | null = useMemo(() => {
    if (!activeBucketKey) return null;
    return series.find((pt) => pt.bucket === activeBucketKey) ?? null;
  }, [activeBucketKey, series]);

  const exactCoverageRate = computeExactCoverageRate(totals);
  const reasoningShare = computeReasoningShare(
    totals?.output_tokens,
    totals?.reasoning_tokens
  );

  const eventsRangeStart =
    events.length === 0 ? 0 : eventsPage * EVENTS_PAGE_SIZE + 1;
  const eventsRangeEnd = eventsPage * EVENTS_PAGE_SIZE + events.length;
  const hasNextEventsPage = (eventsPage + 1) * EVENTS_PAGE_SIZE < eventsTotal;

  return (
    <div data-testid="token-usage-tab" className="space-y-4">
      {/* Top Filter Bar */}
      <section
        aria-label="Token 用量筛选栏"
        className="space-y-3 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:p-4"
      >
        <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
          {/* Time Range Presets */}
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="mr-1 inline-flex items-center gap-1 text-xs font-medium text-muted-foreground">
              <Clock className="h-3.5 w-3.5" />
              时间窗口
            </span>
            {TOKEN_USAGE_RANGE_OPTIONS.map((opt) => {
              const active = rangePreset === opt.value;
              return (
                <button
                  key={opt.value}
                  type="button"
                  onClick={() => {
                    setRangePreset(opt.value);
                    setEventsPage(0);
                  }}
                  data-testid={`token-usage-range-${opt.value}`}
                  className={cn(
                    "min-h-[44px] rounded-md border px-2.5 text-xs font-medium transition-colors md:min-h-[32px]",
                    active
                      ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                      : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                  )}
                >
                  {opt.label}
                </button>
              );
            })}
          </div>

          {/* Data Source Badge */}
          <div className="flex flex-wrap items-center gap-2">
            {summary?.range && (
              <span
                data-testid="token-usage-source-badge"
                title={`数据窗口：${formatAuditTimestamp(summary.range.from)} ~ ${formatAuditTimestamp(summary.range.to)}`}
                className={cn(
                  "inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 text-[11px] font-medium",
                  summary.range.source === "daily_rollup"
                    ? SEMANTIC_STYLES.slate.badge
                    : SEMANTIC_STYLES.blue.badge
                )}
              >
                <Database className="h-3 w-3 shrink-0" />
                <span>
                  {getUsageSourceBadgeLabel(
                    summary.range.source,
                    summary.range.granularity
                  )}
                </span>
              </span>
            )}
            {recorderHealth && (
              <span className="rounded-md border border-border bg-muted/40 px-2 py-1 font-mono text-[11px] text-muted-foreground">
                明细保留{" "}
                {recorderHealth.retention_days > 0
                  ? `${recorderHealth.retention_days} 天`
                  : "永久"}
              </span>
            )}
          </div>
        </div>

        {/* Purpose & Provider Dropdowns + Active Deep-Link Pills */}
        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Filter className="h-3 w-3" />
              业务来源
            </span>
            <select
              value={purpose}
              onChange={(e) => {
                setPurpose(e.target.value as TokenUsagePurpose | "");
                setEventsPage(0);
              }}
              aria-label="筛选业务来源"
              data-testid="token-usage-filter-purpose"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {TOKEN_USAGE_PURPOSE_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Cpu className="h-3 w-3" />
              LLM Provider
            </span>
            <select
              value={providerId}
              onChange={(e) => {
                setProviderId(e.target.value);
                setEventsPage(0);
              }}
              aria-label="筛选 LLM Provider"
              data-testid="token-usage-filter-provider"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              <option value="">全部 Provider</option>
              {providerOptions.map((opt) => (
                <option key={opt.id} value={opt.id}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          {/* Active Session / Cron Deep-Link Filter Pills */}
          {(sessionId || cronJobId) && (
            <div className="flex flex-wrap items-end gap-2 sm:col-span-2">
              {sessionId && (
                <div
                  data-testid="token-usage-session-filter-pill"
                  className={cn(
                    "inline-flex min-h-[44px] max-w-full items-center gap-1.5 rounded-lg px-3 py-1 text-xs font-medium md:min-h-[36px]",
                    SEMANTIC_STYLES.blue.badge
                  )}
                >
                  <MessageSquare className="h-3.5 w-3.5 shrink-0" />
                  <span className="truncate font-mono" title={sessionId}>
                    会话: {sessionId}
                  </span>
                  <button
                    type="button"
                    onClick={() =>
                      navigate(
                        `/workbench?session=${encodeURIComponent(sessionId)}`
                      )
                    }
                    title="打开工作台会话"
                    className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded hover:bg-blue-500/20 md:h-6 md:w-6 md:min-h-0 md:min-w-0"
                  >
                    <ExternalLink className="h-3.5 w-3.5 md:h-3 md:w-3" />
                  </button>
                  <button
                    type="button"
                    onClick={handleClearSession}
                    aria-label="清除会话过滤"
                    data-testid="token-usage-clear-session-filter"
                    className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded hover:bg-blue-500/20 md:h-6 md:w-6 md:min-h-0 md:min-w-0"
                  >
                    <X className="h-4 w-4 md:h-3.5 md:w-3.5" />
                  </button>
                </div>
              )}

              {cronJobId && (
                <div
                  data-testid="token-usage-cron-filter-pill"
                  className={cn(
                    "inline-flex min-h-[44px] max-w-full items-center gap-1.5 rounded-lg px-3 py-1 text-xs font-medium md:min-h-[36px]",
                    SEMANTIC_STYLES.amber.badge
                  )}
                >
                  <span className="truncate font-mono" title={cronJobId}>
                    定时任务: {cronJobId}
                  </span>
                  <button
                    type="button"
                    onClick={handleClearCronJob}
                    aria-label="清除定时任务过滤"
                    className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded hover:bg-amber-500/20 md:h-6 md:w-6 md:min-h-0 md:min-w-0"
                  >
                    <X className="h-4 w-4 md:h-3.5 md:w-3.5" />
                  </button>
                </div>
              )}
            </div>
          )}
        </div>
      </section>

      {/* Recorder Degradation Warning */}
      {hasRecorderDegradation && recorderHealth && (
        <div
          role="alert"
          data-testid="token-usage-recorder-warning"
          className="flex items-start gap-2.5 rounded-xl border border-amber-500/45 bg-amber-500/10 px-4 py-3 text-xs text-amber-800 dark:text-amber-200"
        >
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <div className="space-y-0.5">
            <p className="font-semibold">
              异步记账引擎检测到部分事件降级（不阻塞排障主链路）
            </p>
            <p className="font-mono tabular-nums text-[11px] opacity-90">
              队列丢弃: {recorderHealth.dropped_events} · 写盘错误:{" "}
              {recorderHealth.write_errors}
              {(recorderHealth.write_failed_events ?? 0) > 0 &&
                ` · 丢失事件: ${recorderHealth.write_failed_events}`}
            </p>
          </div>
        </div>
      )}

      {/* Summary Error */}
      {summaryError && (
        <div
          role="alert"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-sm text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2.5">
            <XCircle className="h-5 w-5 shrink-0" />
            <span>{summaryError}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setLocalRefreshTick((t) => t + 1)}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重试加载
          </Button>
        </div>
      )}

      {/* 4 Core KPI Cards */}
      <section
        aria-label="Token 用量核心指标"
        className="grid grid-cols-2 gap-3 lg:grid-cols-4"
      >
        {/* KPI 1: Total Tokens */}
        <div
          data-testid="token-usage-kpi-total"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>总 Token 消耗</span>
            <BarChart3 className="h-4 w-4 text-blue-600 dark:text-blue-400" />
          </div>
          <div
            className="mt-2 font-mono text-2xl font-bold tabular-nums text-foreground"
            title={
              totals
                ? `精确总计：${formatExactTokenCount(totals.total_tokens)} tokens`
                : undefined
            }
          >
            {!totals ? "--" : formatCompactTokens(totals.total_tokens)}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            <span
              title={
                totals
                  ? `总输入：${formatExactTokenCount(totals.total_input_tokens)}`
                  : undefined
              }
            >
              In {totals ? formatCompactTokens(totals.total_input_tokens) : "--"}
            </span>
            <span>·</span>
            <span
              title={
                totals
                  ? `总输出：${formatExactTokenCount(totals.output_tokens)}`
                  : undefined
              }
            >
              Out {totals ? formatCompactTokens(totals.output_tokens) : "--"}
            </span>
          </div>
        </div>

        {/* KPI 2: Prompt Cache Hit Rate */}
        <div
          data-testid="token-usage-kpi-cache"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>Prompt 缓存命中率</span>
            <Layers className="h-4 w-4 text-emerald-600 dark:text-emerald-400" />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold tabular-nums text-emerald-700 dark:text-emerald-400">
            {!totals ? "--" : formatUsageRatePct(totals.cache_hit_rate)}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            <span
              title={
                totals
                  ? `Cache Read：${formatExactTokenCount(totals.cache_read_tokens)}`
                  : undefined
              }
            >
              Read {totals ? formatCompactTokens(totals.cache_read_tokens) : "--"}
            </span>
            <span>·</span>
            <span
              title={
                totals
                  ? `Cache Write：${formatExactTokenCount(totals.cache_write_tokens)}`
                  : undefined
              }
            >
              Write {totals ? formatCompactTokens(totals.cache_write_tokens) : "--"}
            </span>
          </div>
        </div>

        {/* KPI 3: Total Requests & Coverage */}
        <div
          data-testid="token-usage-kpi-requests"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>总请求数与覆盖率</span>
            <Activity className="h-4 w-4 text-blue-600 dark:text-blue-400" />
          </div>
          <div className="mt-2 flex flex-wrap items-baseline gap-2">
            <span className="font-mono text-2xl font-bold tabular-nums text-foreground">
              {!totals ? "--" : totals.requests.toLocaleString("en-US")}
            </span>
            {totals && totals.requests > 0 && (
              <span
                className={cn(
                  "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold tabular-nums",
                  exactCoverageRate >= 0.95
                    ? SEMANTIC_STYLES.emerald.badge
                    : exactCoverageRate >= 0.7
                      ? SEMANTIC_STYLES.amber.badge
                      : SEMANTIC_STYLES.slate.badge
                )}
              >
                {formatExactCoverageBadge(totals)}
              </span>
            )}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            {!totals ? (
              summaryError ? (
                <span className="text-rose-700 dark:text-rose-400">
                  统计加载失败
                </span>
              ) : (
                <span>加载中...</span>
              )
            ) : totals.requests === 0 ? (
              <span>暂无请求记录</span>
            ) : totals.partial_usage_requests > 0 ||
              totals.unavailable_requests > 0 ||
              totals.error_requests > 0 ? (
              <>
                {totals.partial_usage_requests > 0 && (
                  <span className="text-amber-700 dark:text-amber-400">
                    部分 {totals.partial_usage_requests}
                  </span>
                )}
                {totals.unavailable_requests > 0 && (
                  <span>缺失 {totals.unavailable_requests}</span>
                )}
                {totals.error_requests > 0 && (
                  <span className="text-rose-700 dark:text-rose-400">
                    错误 {totals.error_requests}
                  </span>
                )}
              </>
            ) : (
              <span>上游 Usage 统计完整</span>
            )}
          </div>
        </div>

        {/* KPI 4: Reasoning Tokens & Avg Latency */}
        <div
          data-testid="token-usage-kpi-reasoning"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>推理思考 Token</span>
            <Brain className="h-4 w-4 text-amber-600 dark:text-amber-400" />
          </div>
          <div
            className="mt-2 font-mono text-2xl font-bold tabular-nums text-foreground"
            title={
              totals
                ? `Reasoning：${formatExactTokenCount(totals.reasoning_tokens)} / Visible Output：${formatExactTokenCount(computeVisibleOutputTokens(totals.output_tokens, totals.reasoning_tokens))}`
                : undefined
            }
          >
            {!totals ? "--" : formatCompactTokens(totals.reasoning_tokens)}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            <span>
              占输出 {totals ? formatUsageRatePct(reasoningShare) : "--"}
            </span>
            <span>·</span>
            <span>
              均耗 {totals ? formatDurationMs(totals.avg_latency_ms) : "--"}
            </span>
          </div>
        </div>
      </section>

      {/* Lightweight Stacked Bar Trend Chart */}
      <section
        aria-label="Token 消耗堆叠趋势图"
        data-testid="token-usage-trend-chart"
        className="rounded-xl border border-border bg-card p-4 shadow-sm"
      >
        <div className="mb-3 flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <h2 className="text-sm font-semibold text-foreground">
              消耗趋势（按
              {summary?.range?.granularity === "hour" ? "小时" : "日"}堆叠）
            </h2>
            <p className="text-[11px] text-muted-foreground">
              正交拆解 Cache Read / Uncached Input / Cache Write / Output（不重复计入 Reasoning）
            </p>
          </div>

          {/* Legend */}
          <div className="flex flex-wrap items-center gap-3 text-[11px] text-muted-foreground">
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-sm bg-emerald-500" />
              <span>Cache Read</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-sm bg-blue-500" />
              <span>Uncached Input</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-sm bg-indigo-500" />
              <span>Cache Write</span>
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="h-2.5 w-2.5 rounded-sm bg-amber-500" />
              <span>Output</span>
            </span>
          </div>
        </div>

        {summaryLoading && series.length === 0 ? (
          <div className="flex h-48 items-center justify-center gap-2 text-xs text-muted-foreground">
            <Loader2 className="h-4 w-4 animate-spin text-primary" />
            <span>正在聚合趋势数据...</span>
          </div>
        ) : series.length === 0 ? (
          <div className="flex h-44 flex-col items-center justify-center gap-1.5 rounded-lg border border-dashed border-border text-center text-xs text-muted-foreground">
            <Sparkles className="h-5 w-5 opacity-60" />
            <span>当前筛选条件下暂无 LLM Token 消耗记录</span>
          </div>
        ) : (
          <div className="space-y-2.5">
            {/* Hover / Focus Active Bucket Detail Strip */}
            <div className="flex min-h-[28px] flex-wrap items-center justify-between gap-2 rounded-lg border border-border/70 bg-muted/35 px-3 py-1.5 font-mono text-[11px] tabular-nums text-muted-foreground">
              {activeBucketPoint ? (
                <>
                  <span className="font-semibold text-foreground">
                    {formatUsageBucketLabel(
                      activeBucketPoint.bucket,
                      summary?.range?.granularity
                    )}
                  </span>
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5">
                    <span>请求 {activeBucketPoint.requests}</span>
                    <span>
                      总计 {formatCompactTokens(activeBucketPoint.total_tokens)}
                    </span>
                    <span className="text-emerald-700 dark:text-emerald-400">
                      Read{" "}
                      {formatCompactTokens(activeBucketPoint.cache_read_tokens)}
                    </span>
                    <span className="text-blue-700 dark:text-blue-400">
                      Uncached{" "}
                      {formatCompactTokens(
                        activeBucketPoint.uncached_input_tokens
                      )}
                    </span>
                    <span className="text-indigo-700 dark:text-indigo-400">
                      Write{" "}
                      {formatCompactTokens(
                        activeBucketPoint.cache_write_tokens
                      )}
                    </span>
                    <span className="text-amber-700 dark:text-amber-400">
                      Out {formatCompactTokens(activeBucketPoint.output_tokens)}
                    </span>
                    <span>
                      命中率{" "}
                      {formatUsageRatePct(activeBucketPoint.cache_hit_rate)}
                    </span>
                  </div>
                </>
              ) : (
                <>
                  <span>共 {series.length} 个时间桶</span>
                  <span>
                    峰值桶：{formatCompactTokens(maxSeriesTokens)} Tokens ·
                    悬浮或点击柱体查看明细
                  </span>
                </>
              )}
            </div>

            {/* Horizontally Scrollable Pure-CSS Stacked Bar Chart */}
            <div className="overflow-x-auto pb-1">
              <div
                className="flex items-end gap-1.5 pt-2"
                style={{
                  minWidth: `${Math.max(320, series.length * 40)}px`,
                }}
              >
                {series.map((pt) => {
                  const seg = computeStackedBarSegments(pt, maxSeriesTokens);
                  const label = formatUsageBucketLabel(
                    pt.bucket,
                    summary?.range?.granularity
                  );
                  const isActive = activeBucketKey === pt.bucket;
                  const tooltip = [
                    `${label} (${pt.requests} 次请求)`,
                    `总计: ${formatExactTokenCount(pt.total_tokens)}`,
                    `Cache Read: ${formatExactTokenCount(pt.cache_read_tokens)}`,
                    `Uncached Input: ${formatExactTokenCount(pt.uncached_input_tokens)}`,
                    `Cache Write: ${formatExactTokenCount(pt.cache_write_tokens)}`,
                    `Output: ${formatExactTokenCount(pt.output_tokens)} (Reasoning: ${formatExactTokenCount(pt.reasoning_tokens)})`,
                    `缓存命中率: ${formatUsageRatePct(pt.cache_hit_rate)}`,
                  ].join("\n");

                  return (
                    <button
                      key={pt.bucket}
                      type="button"
                      title={tooltip}
                      onMouseEnter={() => setActiveBucketKey(pt.bucket)}
                      onFocus={() => setActiveBucketKey(pt.bucket)}
                      onClick={() =>
                        setActiveBucketKey((prev) =>
                          prev === pt.bucket ? null : pt.bucket
                        )
                      }
                      className={cn(
                        "group flex min-w-[34px] flex-1 flex-col items-center gap-1.5 rounded-md px-0.5 py-1 transition-colors focus:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                        isActive ? "bg-accent/70" : "hover:bg-accent/40"
                      )}
                    >
                      <div className="flex h-40 w-full max-w-[34px] flex-col-reverse overflow-hidden rounded-t bg-muted/45">
                        {seg.cacheReadPct > 0 && (
                          <div
                            className="w-full bg-emerald-500 transition-all"
                            style={{ height: `${seg.cacheReadPct}%` }}
                          />
                        )}
                        {seg.uncachedInputPct > 0 && (
                          <div
                            className="w-full bg-blue-500 transition-all"
                            style={{ height: `${seg.uncachedInputPct}%` }}
                          />
                        )}
                        {seg.cacheWritePct > 0 && (
                          <div
                            className="w-full bg-indigo-500 transition-all"
                            style={{ height: `${seg.cacheWritePct}%` }}
                          />
                        )}
                        {seg.outputPct > 0 && (
                          <div
                            className="w-full bg-amber-500 transition-all"
                            style={{ height: `${seg.outputPct}%` }}
                          />
                        )}
                      </div>
                      <span className="max-w-full truncate font-mono text-[10px] tabular-nums text-muted-foreground">
                        {label}
                      </span>
                    </button>
                  );
                })}
              </div>
            </div>
          </div>
        )}
      </section>

      {/* Two-Column Breakdown: By Purpose | By Provider & Model */}
      <section className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        {/* Left: By Purpose */}
        <div
          data-testid="token-usage-by-purpose"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="mb-3 flex items-center justify-between gap-2">
            <h2 className="text-sm font-semibold text-foreground">
              按业务来源拆解
            </h2>
            <span className="text-[11px] text-muted-foreground">
              点击行可快捷筛选来源
            </span>
          </div>

          {byPurpose.length === 0 ? (
            <div className="rounded-lg border border-dashed border-border p-6 text-center text-xs text-muted-foreground">
              暂无业务来源分布数据
            </div>
          ) : (
            <div className="space-y-2">
              {byPurpose.map((row) => {
                const meta = getUsagePurposeMeta(row.purpose);
                const totalTokensAll = Math.max(1, totals?.total_tokens ?? 0);
                const sharePct = Math.min(
                  100,
                  Math.max(0, (row.total_tokens / totalTokensAll) * 100)
                );
                const isSelected = purpose === row.purpose;

                return (
                  <button
                    key={row.purpose}
                    type="button"
                    onClick={() => handleTogglePurposeFilter(row.purpose)}
                    data-testid={`token-usage-purpose-row-${row.purpose}`}
                    className={cn(
                      "flex min-h-[44px] w-full flex-col gap-1.5 rounded-lg border px-3 py-2 text-left transition-colors",
                      isSelected
                        ? "border-primary/60 bg-primary/10"
                        : "border-border/80 bg-background/50 hover:bg-accent/50"
                    )}
                  >
                    <div className="flex w-full flex-wrap items-center justify-between gap-2 text-xs">
                      <div className="flex items-center gap-2">
                        <span
                          className={cn(
                            "inline-flex items-center rounded px-2 py-0.5 text-[11px] font-medium",
                            meta.style.badge
                          )}
                        >
                          {meta.label}
                        </span>
                        <span className="font-mono text-[11px] tabular-nums text-muted-foreground">
                          {row.requests} 次
                        </span>
                      </div>
                      <div className="flex items-center gap-3 font-mono text-[11px] tabular-nums">
                        <span
                          className="font-semibold text-foreground"
                          title={`总计：${formatExactTokenCount(row.total_tokens)}`}
                        >
                          {formatCompactTokens(row.total_tokens)}
                        </span>
                        <span className="text-emerald-700 dark:text-emerald-400">
                          命中 {formatUsageRatePct(row.cache_hit_rate)}
                        </span>
                      </div>
                    </div>
                    <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
                      <div
                        className="h-full rounded-full bg-blue-500 transition-all"
                        style={{ width: `${sharePct}%` }}
                      />
                    </div>
                  </button>
                );
              })}
            </div>
          )}
        </div>

        {/* Right: By Provider & Model */}
        <div
          data-testid="token-usage-by-model"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="mb-3 flex items-center justify-between gap-2">
            <h2 className="text-sm font-semibold text-foreground">
              按 Provider & 模型拆解
            </h2>
            <span className="font-mono text-[11px] tabular-nums text-muted-foreground">
              {byProviderModel.length} 个组合
            </span>
          </div>

          {byProviderModel.length === 0 ? (
            <div className="rounded-lg border border-dashed border-border p-6 text-center text-xs text-muted-foreground">
              暂无模型维度分布数据
            </div>
          ) : (
            <div className="overflow-x-auto rounded-lg border border-border/80">
              <table className="w-full min-w-[460px] border-collapse text-left text-xs">
                <thead>
                  <tr className="border-b border-border bg-muted/40 text-[11px] text-muted-foreground">
                    <th className="px-2.5 py-2 font-medium">Provider / 模型</th>
                    <th className="px-2 py-2 text-right font-medium">请求</th>
                    <th className="px-2 py-2 text-right font-medium">
                      In / Out
                    </th>
                    <th className="px-2 py-2 text-right font-medium">命中率</th>
                    <th className="px-2.5 py-2 text-right font-medium">均耗</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {byProviderModel.map((row) => {
                    const key = `${row.provider_id}::${row.model_id}`;
                    return (
                      <tr
                        key={key}
                        className="transition-colors hover:bg-accent/40"
                      >
                        <td className="px-2.5 py-2">
                          <div className="min-w-0">
                            <div className="truncate font-medium text-foreground">
                              {row.provider_name || row.provider_id || "未知"}
                              {row.provider_type && (
                                <span className="ml-1.5 font-mono text-[10px] font-normal text-muted-foreground">
                                  ({row.provider_type})
                                </span>
                              )}
                            </div>
                            <div className="truncate font-mono text-[11px] text-muted-foreground">
                              {row.model_id || "--"}
                            </div>
                          </div>
                        </td>
                        <td className="whitespace-nowrap px-2 py-2 text-right font-mono tabular-nums text-muted-foreground">
                          {row.requests}
                        </td>
                        <td
                          className="whitespace-nowrap px-2 py-2 text-right font-mono tabular-nums text-foreground"
                          title={`In: ${formatExactTokenCount(row.total_input_tokens)} / Out: ${formatExactTokenCount(row.output_tokens)}`}
                        >
                          {formatCompactTokens(row.total_input_tokens)} /{" "}
                          {formatCompactTokens(row.output_tokens)}
                        </td>
                        <td className="whitespace-nowrap px-2 py-2 text-right font-mono tabular-nums text-emerald-700 dark:text-emerald-400">
                          {formatUsageRatePct(row.cache_hit_rate)}
                        </td>
                        <td className="whitespace-nowrap px-2.5 py-2 text-right font-mono tabular-nums text-muted-foreground">
                          {formatDurationMs(row.avg_latency_ms)}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </section>

      {/* Top 10 Consuming Sessions (shown when data exists) */}
      {topSessions.length > 0 && (
        <section
          aria-label="高消耗会话排行"
          data-testid="token-usage-top-sessions"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-sm font-semibold text-foreground">
              高消耗会话排行（Top {topSessions.length}）
            </h2>
            <span className="text-[11px] text-muted-foreground">
              已删除会话仍保留完整账本统计，不受删除影响
            </span>
          </div>

          {topSessionsPartial && (
            <div
              data-testid="token-usage-top-sessions-partial-notice"
              className="mb-3 flex items-center gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-200"
            >
              <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
              <span>
                明细仅保留近 {recorderHealth?.retention_days ?? 90} 天，排行榜仅统计热表窗口内会话
              </span>
            </div>
          )}

          <div className="overflow-x-auto rounded-lg border border-border/80">
            <table className="w-full min-w-[600px] border-collapse text-left text-xs">
              <thead>
                <tr className="border-b border-border bg-muted/40 text-[11px] text-muted-foreground">
                  <th className="px-3 py-2 font-medium">会话</th>
                  <th className="px-2.5 py-2 text-right font-medium">请求</th>
                  <th className="px-2.5 py-2 text-right font-medium">
                    总 Token
                  </th>
                  <th className="px-2.5 py-2 text-right font-medium">
                    缓存命中率
                  </th>
                  <th className="px-3 py-2 text-right font-medium">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/70">
                {topSessions.map((sess) => (
                  <tr
                    key={sess.session_id}
                    className="transition-colors hover:bg-accent/40"
                  >
                    <td className="px-3 py-2">
                      <div className="flex min-w-0 items-center gap-2">
                        {sess.session_deleted ? (
                          <span className="truncate text-muted-foreground">
                            {sess.title || sess.session_id}
                          </span>
                        ) : (
                          <button
                            type="button"
                            onClick={() =>
                              navigate(
                                `/workbench?session=${encodeURIComponent(sess.session_id)}`
                              )
                            }
                            data-testid={`token-usage-top-session-link-${sess.session_id}`}
                            className="inline-flex min-w-0 items-center gap-1 truncate font-medium text-primary underline-offset-2 hover:underline dark:text-blue-400"
                          >
                            <span className="truncate">
                              {sess.title || sess.session_id}
                            </span>
                            <ExternalLink className="h-3 w-3 shrink-0" />
                          </button>
                        )}
                        {sess.session_deleted && (
                          <span
                            className={cn(
                              "shrink-0 rounded px-1.5 py-0.5 text-[10px] font-medium",
                              SEMANTIC_STYLES.slate.badge
                            )}
                          >
                            已删除会话
                          </span>
                        )}
                      </div>
                      <div className="mt-0.5 truncate font-mono text-[10px] text-muted-foreground">
                        {sess.session_id}
                      </div>
                    </td>
                    <td className="whitespace-nowrap px-2.5 py-2 text-right font-mono tabular-nums text-muted-foreground">
                      {sess.requests}
                    </td>
                    <td
                      className="whitespace-nowrap px-2.5 py-2 text-right font-mono font-semibold tabular-nums text-foreground"
                      title={`精确总计：${formatExactTokenCount(sess.total_tokens)}`}
                    >
                      {formatCompactTokens(sess.total_tokens)}
                    </td>
                    <td className="whitespace-nowrap px-2.5 py-2 text-right font-mono tabular-nums text-emerald-700 dark:text-emerald-400">
                      {formatUsageRatePct(sess.cache_hit_rate)}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-right">
                      <button
                        type="button"
                        onClick={() => handleFilterBySession(sess.session_id)}
                        className="inline-flex min-h-[44px] items-center rounded-md border border-border bg-background px-3 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[28px] md:px-2.5 md:text-[11px]"
                      >
                        按会话筛选
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      )}

      {/* Collapsible Events Ledger Table */}
      <section
        aria-label="Token 调用明细流水"
        data-testid="token-usage-events-section"
        className="overflow-hidden rounded-xl border border-border bg-card shadow-sm"
      >
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3">
          <button
            type="button"
            onClick={() => setEventsExpanded((v) => !v)}
            data-testid="token-usage-events-toggle"
            className="inline-flex min-h-[44px] items-center gap-2 text-left text-sm font-semibold text-foreground md:min-h-[32px]"
          >
            {eventsExpanded ? (
              <ChevronUp className="h-4 w-4 text-muted-foreground" />
            ) : (
              <ChevronDown className="h-4 w-4 text-muted-foreground" />
            )}
            <span>调用明细流水</span>
            <span className="rounded-full bg-muted px-2 py-0.5 font-mono text-[11px] font-medium tabular-nums text-muted-foreground">
              {eventsTotal.toLocaleString("en-US")} 条
            </span>
          </button>

          {eventsExpanded && (
            <div className="flex flex-wrap items-center gap-2">
              <select
                value={usageStatusFilter}
                onChange={(e) => {
                  setUsageStatusFilter(e.target.value as TokenUsageStatus | "");
                  setEventsPage(0);
                }}
                aria-label="筛选统计覆盖率状态"
                className="h-11 rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-8"
              >
                <option value="">全部覆盖状态</option>
                <option value="exact">精确 (exact)</option>
                <option value="partial">部分 (partial)</option>
                <option value="unavailable">缺失 (unavailable)</option>
              </select>

              <select
                value={outcomeFilter}
                onChange={(e) => {
                  setOutcomeFilter(e.target.value as TokenUsageOutcome | "");
                  setEventsPage(0);
                }}
                aria-label="筛选执行结果"
                className="h-11 rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-8"
              >
                <option value="">全部执行结果</option>
                <option value="completed">成功</option>
                <option value="cancelled">已取消</option>
                <option value="error">失败</option>
              </select>
            </div>
          )}
        </div>

        {eventsExpanded && (
          <>
            {eventsError && (
              <div
                role="alert"
                className="m-4 flex items-center justify-between gap-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
              >
                <span>{eventsError}</span>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => setLocalRefreshTick((t) => t + 1)}
                  className="min-h-[44px] md:min-h-[30px]"
                >
                  重试
                </Button>
              </div>
            )}

            {eventsLoading && events.length === 0 ? (
              <div className="flex items-center justify-center gap-2 py-12 text-xs text-muted-foreground">
                <Loader2 className="h-4 w-4 animate-spin text-primary" />
                <span>正在加载调用明细流水...</span>
              </div>
            ) : events.length === 0 ? (
              <div className="py-12 text-center text-xs text-muted-foreground">
                当前时间窗口与筛选条件下暂无明细事件
              </div>
            ) : (
              <div className="overflow-x-auto">
                <table className="w-full min-w-[920px] border-collapse text-left text-xs">
                  <thead>
                    <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                      <th className="whitespace-nowrap px-3 py-2.5">时间</th>
                      <th className="whitespace-nowrap px-3 py-2.5">来源</th>
                      <th className="whitespace-nowrap px-3 py-2.5">
                        Provider / 模型
                      </th>
                      <th className="whitespace-nowrap px-3 py-2.5 text-right">
                        Input (Uncached / Read / Write)
                      </th>
                      <th className="whitespace-nowrap px-3 py-2.5 text-right">
                        Output (含 Reasoning)
                      </th>
                      <th className="whitespace-nowrap px-3 py-2.5">
                        状态 / 覆盖率
                      </th>
                      <th className="whitespace-nowrap px-3 py-2.5 text-right">
                        耗时
                      </th>
                      <th className="whitespace-nowrap px-3 py-2.5 text-right">
                        关联跳转
                      </th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border/70">
                    {events.map((ev) => {
                      const purposeMeta = getUsagePurposeMeta(ev.purpose);
                      const statusMeta = getUsageStatusMeta(ev.usage_status);
                      const outcomeMeta = getUsageOutcomeMeta(ev.outcome);

                      return (
                        <tr
                          key={ev.id}
                          data-testid={`token-usage-event-row-${ev.id}`}
                          className="align-middle transition-colors hover:bg-accent/40"
                        >
                          <td
                            className="whitespace-nowrap px-3 py-2.5 font-mono tabular-nums text-muted-foreground"
                            title={formatAuditTimestamp(ev.created_at)}
                          >
                            {formatAuditShortTime(ev.created_at)}
                          </td>

                          <td className="whitespace-nowrap px-3 py-2.5">
                            <span
                              className={cn(
                                "inline-flex items-center rounded px-2 py-0.5 text-[11px] font-medium",
                                purposeMeta.style.badge
                              )}
                            >
                              {purposeMeta.label}
                            </span>
                          </td>

                          <td className="max-w-[220px] px-3 py-2.5">
                            <div className="truncate font-medium text-foreground">
                              {ev.provider_name || ev.provider_id || "--"}
                            </div>
                            <div className="truncate font-mono text-[11px] text-muted-foreground">
                              {ev.model_id || "--"}
                            </div>
                          </td>

                          <td
                            className="whitespace-nowrap px-3 py-2.5 text-right font-mono tabular-nums"
                            title={`总输入: ${formatExactTokenCount(ev.total_input_tokens)} | Uncached: ${formatExactTokenCount(ev.uncached_input_tokens)} | Cache Read: ${formatExactTokenCount(ev.cache_read_tokens)} | Cache Write: ${formatExactTokenCount(ev.cache_write_tokens)}`}
                          >
                            <div className="font-semibold text-foreground">
                              {formatCompactTokens(ev.total_input_tokens)}
                            </div>
                            <div className="text-[10px] text-muted-foreground">
                              {formatCompactTokens(ev.uncached_input_tokens)} /{" "}
                              <span className="text-emerald-700 dark:text-emerald-400">
                                {formatCompactTokens(ev.cache_read_tokens)}
                              </span>{" "}
                              /{" "}
                              <span className="text-indigo-700 dark:text-indigo-400">
                                {formatCompactTokens(ev.cache_write_tokens)}
                              </span>
                            </div>
                          </td>

                          <td
                            className="whitespace-nowrap px-3 py-2.5 text-right font-mono tabular-nums"
                            title={`总输出: ${formatExactTokenCount(ev.output_tokens)} | Reasoning: ${formatExactTokenCount(ev.reasoning_tokens)}`}
                          >
                            <div className="font-semibold text-foreground">
                              {formatCompactTokens(ev.output_tokens)}
                            </div>
                            {ev.reasoning_tokens > 0 && (
                              <div className="text-[10px] text-amber-700 dark:text-amber-400">
                                思考 {formatCompactTokens(ev.reasoning_tokens)}
                              </div>
                            )}
                          </td>

                          <td className="whitespace-nowrap px-3 py-2.5">
                            <div className="flex items-center gap-1.5">
                              <span
                                className={cn(
                                  "inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-semibold",
                                  outcomeMeta.style.badge
                                )}
                              >
                                {outcomeMeta.label}
                              </span>
                              <span
                                className={cn(
                                  "inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium",
                                  statusMeta.style.badge
                                )}
                              >
                                {statusMeta.label}
                              </span>
                            </div>
                          </td>

                          <td className="whitespace-nowrap px-3 py-2.5 text-right font-mono tabular-nums text-muted-foreground">
                            {formatDurationMs(ev.latency_ms)}
                          </td>

                          <td className="whitespace-nowrap px-3 py-2.5 text-right">
                            <div className="inline-flex items-center justify-end gap-2">
                              {ev.session_id && (
                                <button
                                  type="button"
                                  onClick={() =>
                                    navigate(
                                      `/workbench?session=${encodeURIComponent(ev.session_id!)}`
                                    )
                                  }
                                  title={`打开会话 ${ev.session_id}`}
                                  data-testid={`token-usage-event-session-${ev.id}`}
                                  className="inline-flex min-h-[44px] items-center gap-0.5 px-2 font-mono text-xs font-medium text-primary underline-offset-2 hover:underline dark:text-blue-400 md:min-h-0 md:px-0 md:text-[11px]"
                                >
                                  <span>会话</span>
                                  <ExternalLink className="h-3 w-3 shrink-0" />
                                </button>
                              )}
                              {ev.triage_run_id && (
                                <button
                                  type="button"
                                  onClick={() =>
                                    onOpenTriageRun(ev.triage_run_id!)
                                  }
                                  title={`查看自主排障轨迹 ${ev.triage_run_id}`}
                                  data-testid={`token-usage-event-triage-${ev.id}`}
                                  className="inline-flex min-h-[44px] items-center gap-0.5 px-2 font-mono text-xs font-medium text-emerald-700 underline-offset-2 hover:underline dark:text-emerald-400 md:min-h-0 md:px-0 md:text-[11px]"
                                >
                                  <span>排障轨迹</span>
                                  <ExternalLink className="h-3 w-3 shrink-0" />
                                </button>
                              )}
                              {!ev.session_id && !ev.triage_run_id && (
                                <span className="font-mono text-[11px] text-muted-foreground">
                                  --
                                </span>
                              )}
                            </div>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}

            {/* Events Pagination Footer */}
            <div className="flex flex-col items-center justify-between gap-3 border-t border-border bg-muted/20 px-4 py-3 sm:flex-row">
              <div className="flex items-center gap-2 text-xs text-muted-foreground">
                <span>
                  第{" "}
                  <strong className="font-mono tabular-nums text-foreground">
                    {eventsPage + 1}
                  </strong>{" "}
                  页
                  {events.length > 0 && (
                    <>
                      {" "}
                      · 显示{" "}
                      <span className="font-mono tabular-nums text-foreground">
                        {eventsRangeStart}–{eventsRangeEnd}
                      </span>{" "}
                      / 共{" "}
                      <span className="font-mono tabular-nums text-foreground">
                        {eventsTotal.toLocaleString("en-US")}
                      </span>{" "}
                      条
                    </>
                  )}
                </span>
                {eventsLoading && events.length > 0 && (
                  <Loader2 className="h-3.5 w-3.5 animate-spin text-primary" />
                )}
              </div>

              <div className="flex w-full items-center justify-end gap-2 sm:w-auto">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={eventsPage === 0 || eventsLoading}
                  onClick={() => setEventsPage((p) => Math.max(0, p - 1))}
                  data-testid="token-usage-events-prev"
                  className="min-h-[44px] flex-1 gap-1 sm:flex-initial md:min-h-[34px]"
                >
                  <ChevronLeft className="h-4 w-4" />
                  <span>上一页</span>
                </Button>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={!hasNextEventsPage || eventsLoading}
                  onClick={() => setEventsPage((p) => p + 1)}
                  data-testid="token-usage-events-next"
                  className="min-h-[44px] flex-1 gap-1 sm:flex-initial md:min-h-[34px]"
                >
                  <span>下一页</span>
                  <ChevronRight className="h-4 w-4" />
                </Button>
              </div>
            </div>
          </>
        )}
      </section>
    </div>
  );
}

export default TokenUsageTab;
