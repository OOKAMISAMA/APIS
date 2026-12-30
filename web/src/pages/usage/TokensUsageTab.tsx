import { useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  Activity,
  AlertTriangle,
  BarChart3,
  Cpu,
  ExternalLink,
  Info,
  Layers,
  Loader2,
  MessageSquare,
  Sparkles,
  Stethoscope,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  usageApi,
  type TokenUsageBreakdownResponse,
  type TokenUsageDailyResponse,
  type TokenUsageSummaryResponse,
  type TokenUsageTopSessionsResponse,
  type UsageOrigin,
} from "@/api/usage";
import { APIError, type LLMProviderDTO, type TokenUsagePurpose } from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  formatAuditShortTime,
  formatAuditTimestamp,
} from "@/pages/audit/auditUtils";
import { TOKEN_USAGE_PURPOSE_OPTIONS } from "@/pages/audit/tokenUsageHelpers";
import { TokenDailyChart } from "./components/TokenDailyChart";
import {
  buildWorkbenchSessionUrl,
  formatCompactNumber,
  formatExactInteger,
  formatNullableDurationMs,
  formatNullablePercent,
  getAttributionMeta,
  getUsageOriginMeta,
} from "./usageHelpers";

export interface TokensUsageTabData {
  summary: TokenUsageSummaryResponse | null;
  daily: TokenUsageDailyResponse | null;
  attribution: TokenUsageBreakdownResponse | null;
  providerModels: TokenUsageBreakdownResponse | null;
  topSessions: TokenUsageTopSessionsResponse | null;
}

export interface TokensUsageTabProps {
  from: string;
  to: string;
  origin: UsageOrigin | "";
  providerId: string;
  modelId: string;
  purpose?: TokenUsagePurpose | "";
  onChangeProviderId: (providerId: string) => void;
  onChangeModelId: (modelId: string) => void;
  onChangePurpose?: (purpose: TokenUsagePurpose | "") => void;
  knownProviders: LLMProviderDTO[];
  refreshToken: number;
  onOpenSessionDiagnostics: (sessionId: string, title?: string) => void;
  /** Optional preloaded data for deterministic testing / SSR */
  initialData?: TokensUsageTabData;
}

const FORK_DEDUP_TOOLTIP = "按实际事件去重统计，不受 Fork 共享历史放大";

export function TokensUsageTab({
  from,
  to,
  origin,
  providerId,
  modelId,
  purpose = "",
  onChangeProviderId,
  onChangeModelId,
  onChangePurpose,
  knownProviders,
  refreshToken,
  onOpenSessionDiagnostics,
  initialData,
}: TokensUsageTabProps) {
  const navigate = useNavigate();
  const [localRetryTick, setLocalRetryTick] = useState(0);

  const requestKey = useMemo(
    () =>
      JSON.stringify([
        from,
        to,
        origin,
        providerId,
        modelId,
        purpose,
        refreshToken,
        localRetryTick,
      ]),
    [from, to, origin, providerId, modelId, purpose, refreshToken, localRetryTick]
  );

  const [state, setState] = useState<{
    key: string;
    data: TokensUsageTabData;
  } | null>(() => (initialData ? { key: requestKey, data: initialData } : null));
  const [loading, setLoading] = useState(!initialData);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (initialData && localRetryTick === 0 && refreshToken === 0) {
      setState({ key: requestKey, data: initialData });
      setLoading(false);
      setError(null);
      return undefined;
    }

    const controller = new AbortController();
    setLoading(true);
    setError(null);

    const common = {
      from,
      to,
      origin: origin || undefined,
      provider_id: providerId || undefined,
      model_id: modelId || undefined,
      purpose: purpose || undefined,
    };

    Promise.all([
      usageApi.getSummary(common, controller.signal),
      usageApi.getDaily(common, controller.signal),
      usageApi.getBreakdown(
        { ...common, group_by: "attribution" },
        controller.signal
      ),
      usageApi.getBreakdown(
        { ...common, group_by: "provider_model" },
        controller.signal
      ),
      usageApi.getTopSessions({ ...common, limit: 20 }, controller.signal),
    ])
      .then(([summary, daily, attribution, providerModels, topSessions]) => {
        if (!controller.signal.aborted) {
          setState({
            key: requestKey,
            data: {
              summary,
              daily,
              attribution,
              providerModels,
              topSessions,
            },
          });
        }
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (!controller.signal.aborted) {
          setError(
            err instanceof APIError
              ? err.message
              : "加载 Token 与缓存用量数据失败，请检查网络连接"
          );
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [
    requestKey,
    from,
    to,
    origin,
    providerId,
    modelId,
    purpose,
    refreshToken,
    localRetryTick,
    initialData,
  ]);

  const activeData: TokensUsageTabData | null =
    state && state.key === requestKey ? state.data : null;

  const summary = activeData?.summary ?? null;
  const totals = summary?.totals ?? null;
  const dailyItems = activeData?.daily?.items ?? [];
  const attributionItems = activeData?.attribution?.items ?? [];
  const providerModelItems = activeData?.providerModels?.items ?? [];
  const topSessionItems = activeData?.topSessions?.items ?? [];

  const recorderHealth = summary?.recorder_health;
  const hasRecorderDegradation =
    (recorderHealth?.dropped_events ?? 0) > 0 ||
    (recorderHealth?.write_errors ?? 0) > 0 ||
    (recorderHealth?.write_failed_events ?? 0) > 0;

  // Merge active LLM providers + historical providers from breakdown
  const providerOptions = useMemo(() => {
    const map = new Map<string, { id: string; label: string }>();
    for (const p of knownProviders) {
      if (!p.id) continue;
      const suffix = p.provider_type ? ` (${p.provider_type})` : "";
      map.set(p.id, { id: p.id, label: `${p.name || p.id}${suffix}` });
    }
    for (const row of providerModelItems) {
      if (!row.provider_id || map.has(row.provider_id)) continue;
      const suffix = row.provider_type ? ` (${row.provider_type})` : "";
      map.set(row.provider_id, {
        id: row.provider_id,
        label: `${row.provider_name || row.provider_id}${suffix} · 历史`,
      });
    }
    if (providerId && !map.has(providerId)) {
      map.set(providerId, { id: providerId, label: providerId });
    }
    return Array.from(map.values()).sort((a, b) =>
      a.label.localeCompare(b.label, "zh-CN")
    );
  }, [knownProviders, providerModelItems, providerId]);

  const modelOptions = useMemo(() => {
    const set = new Set<string>();
    for (const row of providerModelItems) {
      if (row.model_id) set.add(row.model_id);
    }
    if (modelId) set.add(modelId);
    return Array.from(set).sort((a, b) => a.localeCompare(b));
  }, [providerModelItems, modelId]);

  const attributionTotalTokens = useMemo(
    () =>
      attributionItems.reduce(
        (sum, row) => sum + Math.max(0, row.total_tokens || 0),
        0
      ),
    [attributionItems]
  );

  const totalCalls = totals
    ? (totals.total_calls ?? totals.requests ?? 0)
    : null;
  const cacheHitRatio = totals
    ? totals.cache_hit_ratio !== undefined
      ? totals.cache_hit_ratio
      : totals.total_input_tokens > 0
        ? totals.cache_hit_rate
        : null
    : null;

  return (
    <div data-testid="usage-tab-tokens-panel" className="space-y-4">
      {/* Local Tab 1 Filters: Provider & Model */}
      <section
        aria-label="Token 局部筛选"
        className="grid grid-cols-1 gap-2.5 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:grid-cols-2 lg:grid-cols-4"
      >
        <label className="flex flex-col gap-1">
          <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
            <Cpu className="h-3 w-3" />
            LLM Provider
          </span>
          <select
            value={providerId}
            onChange={(e) => onChangeProviderId(e.target.value)}
            aria-label="筛选 LLM Provider"
            data-testid="usage-tokens-filter-provider"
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

        <label className="flex flex-col gap-1">
          <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
            <Sparkles className="h-3 w-3" />
            模型 (Model)
          </span>
          <select
            value={modelId}
            onChange={(e) => onChangeModelId(e.target.value)}
            aria-label="筛选模型"
            data-testid="usage-tokens-filter-model"
            className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
          >
            <option value="">全部模型</option>
            {modelOptions.map((m) => (
              <option key={m} value={m}>
                {m}
              </option>
            ))}
          </select>
        </label>

        <label className="flex flex-col gap-1">
          <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
            <Layers className="h-3 w-3" />
            调用用途
          </span>
          <select
            value={purpose}
            onChange={(e) =>
              onChangePurpose?.(e.target.value as TokenUsagePurpose | "")
            }
            aria-label="筛选调用用途"
            data-testid="usage-tokens-filter-purpose"
            className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
          >
            {TOKEN_USAGE_PURPOSE_OPTIONS.map((opt) => (
              <option key={opt.value || "all"} value={opt.value}>
                {opt.label}
              </option>
            ))}
          </select>
        </label>

        {(providerId || modelId || purpose) && (
          <div className="flex items-end">
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => {
                onChangeProviderId("");
                onChangeModelId("");
                onChangePurpose?.("");
              }}
              data-testid="usage-tokens-clear-local-filters"
              className="min-h-[44px] md:min-h-[36px]"
            >
              清空局部筛选
            </Button>
          </div>
        )}
      </section>

      {/* Recorder Degradation Notice */}
      {hasRecorderDegradation && recorderHealth && (
        <div
          role="alert"
          data-testid="usage-tokens-recorder-warning"
          className="flex items-start gap-2.5 rounded-xl border border-amber-500/45 bg-amber-500/10 px-4 py-3 text-xs text-amber-800 dark:text-amber-200"
        >
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <div className="space-y-0.5">
            <p className="font-semibold">
              异步记账引擎检测到部分事件降级（不影响排障主链路）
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

      {/* Error State */}
      {error && (
        <div
          role="alert"
          data-testid="usage-tokens-error"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-sm text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2.5">
            <XCircle className="h-5 w-5 shrink-0" />
            <span>{error}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setLocalRetryTick((t) => t + 1)}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重试加载
          </Button>
        </div>
      )}

      {/* 4 Core KPI Cards */}
      <section
        aria-label="Token 与缓存核心指标"
        className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4"
      >
        {/* KPI 1: Total Tokens */}
        <div
          data-testid="usage-kpi-total-tokens"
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
                ? `精确总计：${formatExactInteger(totals.total_tokens)} tokens`
                : undefined
            }
          >
            {totals ? formatCompactNumber(totals.total_tokens) : "—"}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            <span>
              Input{" "}
              {totals ? formatCompactNumber(totals.total_input_tokens) : "—"}
            </span>
            <span>·</span>
            <span>
              Output {totals ? formatCompactNumber(totals.output_tokens) : "—"}
            </span>
          </div>
        </div>

        {/* KPI 2: Overall Cache Hit Ratio */}
        <div
          data-testid="usage-kpi-cache-hit-ratio"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>整体缓存命中率</span>
            <Layers className="h-4 w-4 text-emerald-600 dark:text-emerald-400" />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold tabular-nums text-emerald-700 dark:text-emerald-400">
            {formatNullablePercent(cacheHitRatio)}
          </div>
          <div className="mt-1.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            {totals && (totalCalls ?? 0) > 0
              ? `命中请求 ${formatExactInteger(totals.cache_hit_requests)} / ${formatExactInteger(totalCalls)}`
              : "尚无 Input Token 样本"}
          </div>
        </div>

        {/* KPI 3: Cache Read Tokens Saved */}
        <div
          data-testid="usage-kpi-cache-saved"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>缓存节省 Input Token</span>
            <Sparkles className="h-4 w-4 text-emerald-600 dark:text-emerald-400" />
          </div>
          <div
            className="mt-2 font-mono text-2xl font-bold tabular-nums text-foreground"
            title={
              totals
                ? `Cache Read：${formatExactInteger(totals.cache_read_tokens)} tokens`
                : undefined
            }
          >
            {totals ? formatCompactNumber(totals.cache_read_tokens) : "—"}
          </div>
          <div className="mt-1.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            Cache Creation{" "}
            {totals ? formatCompactNumber(totals.cache_write_tokens) : "—"}
          </div>
        </div>

        {/* KPI 4: Total LLM Calls */}
        <div
          data-testid="usage-kpi-total-calls"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>LLM 总调用次数</span>
            <Activity className="h-4 w-4 text-blue-600 dark:text-blue-400" />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold tabular-nums text-foreground">
            {totalCalls !== null ? formatExactInteger(totalCalls) : "—"}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            <span
              className={
                totals && totals.error_requests > 0
                  ? "text-rose-700 dark:text-rose-400"
                  : undefined
              }
            >
              错误 {totals ? formatExactInteger(totals.error_requests) : "—"}
            </span>
            <span>·</span>
            <span>
              均耗时{" "}
              {totals && (totalCalls ?? 0) > 0
                ? formatNullableDurationMs(totals.avg_latency_ms)
                : "—"}
            </span>
          </div>
        </div>
      </section>

      {/* Daily Token & Cache Trend Chart */}
      <section
        aria-label="按日 Token 与缓存趋势图"
        className="rounded-xl border border-border bg-card p-4 shadow-sm"
      >
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-sm font-semibold text-foreground">
              按日 Token 与缓存趋势
            </h2>
            <p className="text-xs text-muted-foreground">
              堆叠展示 Uncached Input / Cache Read / Cache Creation / Output，叠加每日缓存命中率折线
            </p>
          </div>
          {loading && (
            <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
              <Loader2 className="h-3.5 w-3.5 animate-spin text-primary" />
              <span>刷新中...</span>
            </span>
          )}
        </div>
        <TokenDailyChart items={dailyItems} loading={loading} />
      </section>

      {/* Attribution Breakdown & Provider/Model Comparison */}
      <div className="grid grid-cols-1 gap-4 xl:grid-cols-12">
        {/* Attribution Horizontal Bar Chart */}
        <section
          aria-label="归因分布"
          data-testid="usage-attribution-section"
          className="rounded-xl border border-border bg-card p-4 shadow-sm xl:col-span-5"
        >
          <div className="mb-3">
            <h2 className="text-sm font-semibold text-foreground">归因分布</h2>
            <p className="text-xs text-muted-foreground">
              按主对话、智能自动审查、自主排障、定时巡检、自动标题与上下文压缩统计 Token 占比
            </p>
          </div>

          {attributionItems.length === 0 ? (
            <div
              data-testid="usage-attribution-empty"
              className="flex h-44 flex-col items-center justify-center rounded-lg border border-dashed border-border bg-muted/20 px-4 text-center text-xs text-muted-foreground"
            >
              暂无归因分布数据
            </div>
          ) : (
            <div className="space-y-3">
              {attributionItems.map((row) => {
                const attrKey = row.attribution || row.group_key;
                const meta = getAttributionMeta(attrKey);
                const share =
                  attributionTotalTokens > 0
                    ? row.total_tokens / attributionTotalTokens
                    : null;
                const widthPct = share !== null ? Math.max(2, share * 100) : 0;

                return (
                  <div
                    key={row.group_key}
                    data-testid={`usage-attribution-row-${attrKey}`}
                    className="space-y-1"
                  >
                    <div className="flex items-center justify-between gap-2 text-xs">
                      <span
                        className={cn(
                          "inline-flex items-center rounded px-1.5 py-0.5 text-[11px] font-medium",
                          meta.badgeClass
                        )}
                      >
                        {meta.label}
                      </span>
                      <div className="flex items-center gap-2 font-mono tabular-nums">
                        <span className="font-semibold text-foreground">
                          {formatCompactNumber(row.total_tokens)}
                        </span>
                        <span className="text-[11px] text-muted-foreground">
                          ({formatExactInteger(row.call_count)} 次)
                        </span>
                        <span className="w-11 text-right text-[11px] text-muted-foreground">
                          {formatNullablePercent(share)}
                        </span>
                      </div>
                    </div>
                    <div className="h-2 w-full overflow-hidden rounded-full bg-muted/70">
                      <div
                        className={cn("h-full rounded-full", meta.barClass)}
                        style={{
                          width: row.total_tokens > 0 ? `${widthPct}%` : "0%",
                        }}
                      />
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </section>

        {/* Provider / Model Efficiency Table */}
        <section
          aria-label="Provider / Model 效能对比"
          data-testid="usage-provider-model-section"
          className="overflow-hidden rounded-xl border border-border bg-card shadow-sm xl:col-span-7"
        >
          <div className="border-b border-border px-4 py-3.5">
            <h2 className="text-sm font-semibold text-foreground">
              Provider / Model 效能对比
            </h2>
            <p className="text-xs text-muted-foreground">
              各模型调用量、总 Token、缓存读取收益、缓存命中率与错误数对比
            </p>
          </div>

          {providerModelItems.length === 0 ? (
            <div
              data-testid="usage-provider-model-empty"
              className="flex h-44 flex-col items-center justify-center px-4 text-center text-xs text-muted-foreground"
            >
              暂无 Provider / Model 对比数据
            </div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[600px] border-collapse text-left text-xs">
                <thead>
                  <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                    <th className="px-3.5 py-2.5">Provider</th>
                    <th className="px-3.5 py-2.5">Model</th>
                    <th className="px-3.5 py-2.5 text-right">调用次数</th>
                    <th className="px-3.5 py-2.5 text-right">总 Token</th>
                    <th className="px-3.5 py-2.5 text-right">缓存读取</th>
                    <th className="px-3.5 py-2.5 text-right">缓存命中率</th>
                    <th className="px-3.5 py-2.5 text-right">错误数</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {providerModelItems.map((row) => (
                    <tr
                      key={row.group_key}
                      data-testid={`usage-provider-model-row-${row.group_key}`}
                      className="transition-colors hover:bg-accent/40"
                    >
                      <td className="px-3.5 py-2.5">
                        <div className="font-medium text-foreground">
                          {row.provider_name || row.provider_id || "—"}
                        </div>
                        {row.provider_type && (
                          <div className="font-mono text-[10px] text-muted-foreground">
                            {row.provider_type}
                          </div>
                        )}
                      </td>
                      <td className="px-3.5 py-2.5 font-mono text-foreground">
                        {row.model_id || "—"}
                      </td>
                      <td className="px-3.5 py-2.5 text-right font-mono tabular-nums text-foreground">
                        {formatExactInteger(row.call_count)}
                      </td>
                      <td
                        className="px-3.5 py-2.5 text-right font-mono font-semibold tabular-nums text-foreground"
                        title={formatExactInteger(row.total_tokens)}
                      >
                        {formatCompactNumber(row.total_tokens)}
                      </td>
                      <td
                        className="px-3.5 py-2.5 text-right font-mono tabular-nums text-emerald-700 dark:text-emerald-400"
                        title={formatExactInteger(row.cache_read_tokens)}
                      >
                        {formatCompactNumber(row.cache_read_tokens)}
                      </td>
                      <td className="px-3.5 py-2.5 text-right font-mono tabular-nums text-foreground">
                        {formatNullablePercent(row.cache_hit_ratio)}
                      </td>
                      <td
                        className={cn(
                          "px-3.5 py-2.5 text-right font-mono tabular-nums",
                          row.error_count > 0
                            ? "font-semibold text-rose-700 dark:text-rose-400"
                            : "text-muted-foreground"
                        )}
                      >
                        {formatExactInteger(row.error_count)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      </div>

      {/* Top 20 Consuming Sessions Ranking */}
      <section
        aria-label="Top 消耗会话排行"
        data-testid="usage-top-sessions-section"
        className="overflow-hidden rounded-xl border border-border bg-card shadow-sm"
      >
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3.5">
          <div className="flex flex-wrap items-center gap-2">
            <MessageSquare className="h-4 w-4 text-primary" />
            <h2 className="text-sm font-semibold text-foreground">
              Top 消耗会话排行（Top 20）
            </h2>
            <span
              data-testid="usage-fork-dedup-tooltip"
              title={FORK_DEDUP_TOOLTIP}
              aria-label={FORK_DEDUP_TOOLTIP}
              className="inline-flex items-center gap-1 rounded-md border border-blue-500/35 bg-blue-500/10 px-2 py-0.5 text-[11px] font-medium text-blue-700 dark:text-blue-300"
            >
              <Info className="h-3 w-3 shrink-0" />
              <span>{FORK_DEDUP_TOOLTIP}</span>
            </span>
          </div>
          {summary?.top_sessions_partial && (
            <span
              data-testid="usage-top-sessions-partial-badge"
              className="rounded-md border border-amber-500/35 bg-amber-500/10 px-2 py-0.5 text-[11px] text-amber-800 dark:text-amber-300"
            >
              仅覆盖明细保留期内的活跃会话
            </span>
          )}
        </div>

        {topSessionItems.length === 0 ? (
          <div
            data-testid="usage-top-sessions-empty"
            className="flex h-40 flex-col items-center justify-center px-4 text-center text-xs text-muted-foreground"
          >
            当前窗口内暂无会话消耗排行数据
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[740px] border-collapse text-left text-xs">
              <thead>
                <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                  <th className="px-3.5 py-2.5">会话标题</th>
                  <th className="px-3.5 py-2.5">Origin</th>
                  <th className="px-3.5 py-2.5 text-right">调用次数</th>
                  <th className="px-3.5 py-2.5 text-right">总 Token</th>
                  <th className="px-3.5 py-2.5 text-right">缓存命中率</th>
                  <th className="px-3.5 py-2.5 text-right">最近活跃时间</th>
                  <th className="px-3.5 py-2.5 text-right">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/70">
                {topSessionItems.map((sess) => {
                  const originMeta = getUsageOriginMeta(sess.origin);
                  const displayTitle =
                    sess.title?.trim() || sess.session_id || "未命名会话";

                  return (
                    <tr
                      key={sess.session_id}
                      data-testid={`usage-top-session-row-${sess.session_id}`}
                      className="transition-colors hover:bg-accent/40"
                    >
                      <td className="max-w-[280px] px-3.5 py-2.5">
                        <div className="flex min-w-0 items-center gap-2">
                          {sess.session_deleted ? (
                            <span
                              className="truncate text-muted-foreground line-through"
                              title={`${displayTitle} (${sess.session_id})`}
                            >
                              {displayTitle}
                            </span>
                          ) : (
                            <button
                              type="button"
                              onClick={() =>
                                navigate(
                                  buildWorkbenchSessionUrl(sess.session_id)
                                )
                              }
                              title={`跳转到会话：${displayTitle}`}
                              className="truncate text-left font-medium text-foreground underline-offset-2 hover:text-primary hover:underline"
                            >
                              {displayTitle}
                            </button>
                          )}
                          {sess.session_deleted && (
                            <span
                              data-testid={`usage-session-deleted-${sess.session_id}`}
                              className="inline-flex shrink-0 items-center rounded border border-slate-500/30 bg-slate-500/15 px-1.5 py-0.5 text-[10px] font-medium text-slate-700 dark:text-slate-300"
                            >
                              已删除
                            </span>
                          )}
                        </div>
                        <div className="truncate font-mono text-[10px] text-muted-foreground">
                          {sess.session_id}
                        </div>
                      </td>

                      <td className="whitespace-nowrap px-3.5 py-2.5">
                        <span
                          className={cn(
                            "inline-flex items-center rounded px-1.5 py-0.5 text-[11px] font-medium",
                            originMeta.style.badge
                          )}
                        >
                          {originMeta.label}
                        </span>
                      </td>

                      <td className="whitespace-nowrap px-3.5 py-2.5 text-right font-mono tabular-nums text-foreground">
                        {formatExactInteger(sess.call_count)}
                      </td>

                      <td
                        className="whitespace-nowrap px-3.5 py-2.5 text-right font-mono font-semibold tabular-nums text-foreground"
                        title={formatExactInteger(sess.total_tokens)}
                      >
                        {formatCompactNumber(sess.total_tokens)}
                      </td>

                      <td className="whitespace-nowrap px-3.5 py-2.5 text-right font-mono tabular-nums text-emerald-700 dark:text-emerald-400">
                        {formatNullablePercent(sess.cache_hit_ratio)}
                      </td>

                      <td
                        className="whitespace-nowrap px-3.5 py-2.5 text-right font-mono text-muted-foreground"
                        title={
                          sess.last_active_at
                            ? formatAuditTimestamp(sess.last_active_at)
                            : undefined
                        }
                      >
                        {sess.last_active_at
                          ? formatAuditShortTime(sess.last_active_at)
                          : "—"}
                      </td>

                      <td className="whitespace-nowrap px-3.5 py-2.5 text-right">
                        <div className="inline-flex items-center justify-end gap-1.5">
                          {!sess.session_deleted && (
                            <>
                              <button
                                type="button"
                                onClick={() =>
                                  onOpenSessionDiagnostics(
                                    sess.session_id,
                                    displayTitle
                                  )
                                }
                                data-testid={`usage-session-diag-btn-${sess.session_id}`}
                                className="inline-flex min-h-[36px] items-center gap-1 rounded-md border border-border bg-background px-2 py-1 text-[11px] font-medium text-foreground transition-colors hover:border-primary/50 hover:bg-accent md:min-h-[28px]"
                              >
                                <Stethoscope className="h-3 w-3 shrink-0 text-primary" />
                                <span>诊断</span>
                              </button>
                              <button
                                type="button"
                                onClick={() =>
                                  navigate(
                                    buildWorkbenchSessionUrl(sess.session_id)
                                  )
                                }
                                data-testid={`usage-session-open-btn-${sess.session_id}`}
                                className="inline-flex min-h-[36px] items-center gap-1 rounded-md border border-border bg-background px-2 py-1 text-[11px] font-medium text-primary transition-colors hover:border-primary/50 hover:bg-accent dark:text-blue-300 md:min-h-[28px]"
                              >
                                <span>打开</span>
                                <ExternalLink className="h-3 w-3 shrink-0" />
                              </button>
                            </>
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
      </section>
    </div>
  );
}
