import { useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertOctagon,
  CheckCircle2,
  ExternalLink,
  Filter,
  Loader2,
  Server,
  ShieldAlert,
  Terminal,
  Timer,
  Wrench,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  usageApi,
  type ToolGuardFunnelResponse,
  type ToolTopCommandsResponse,
  type ToolTopErrorsResponse,
  type ToolTopNodesResponse,
  type ToolUsageCategory,
  type ToolUsageDailyResponse,
  type ToolUsageSummaryResponse,
  type UsageOrigin,
  type UsageWindowPreset,
} from "@/api/usage";
import { APIError, type NodeDTO } from "@/lib/api";
import { cn } from "@/lib/utils";
import { GuardFunnelChart } from "./components/GuardFunnelChart";
import { ToolDailyChart } from "./components/ToolDailyChart";
import {
  buildAuditDrilldownUrl,
  formatExactInteger,
  formatNullableDurationMs,
  formatRateWhenCounted,
  formatToolErrorCodeLabel,
  getToolCategoryMeta,
  TOOL_CATEGORY_OPTIONS,
} from "./usageHelpers";

export interface ToolsUsageTabData {
  summary: ToolUsageSummaryResponse | null;
  daily: ToolUsageDailyResponse | null;
  guardFunnel: ToolGuardFunnelResponse | null;
  topCommands: ToolTopCommandsResponse | null;
  topErrors: ToolTopErrorsResponse | null;
  topNodes: ToolTopNodesResponse | null;
}

export interface ToolsUsageTabProps {
  from: string;
  to: string;
  windowPreset: UsageWindowPreset;
  origin: UsageOrigin | "";
  nodeId: string;
  toolCategory: ToolUsageCategory | "";
  onChangeNodeId: (nodeId: string) => void;
  onChangeToolCategory: (category: ToolUsageCategory | "") => void;
  nodes: NodeDTO[];
  refreshToken: number;
  /** Optional preloaded data for deterministic testing / SSR */
  initialData?: ToolsUsageTabData;
}

export function ToolsUsageTab({
  from,
  to,
  windowPreset,
  origin,
  nodeId,
  toolCategory,
  onChangeNodeId,
  onChangeToolCategory,
  nodes,
  refreshToken,
  initialData,
}: ToolsUsageTabProps) {
  const navigate = useNavigate();
  const [localRetryTick, setLocalRetryTick] = useState(0);

  const requestKey = useMemo(
    () =>
      JSON.stringify([
        from,
        to,
        origin,
        nodeId,
        toolCategory,
        refreshToken,
        localRetryTick,
      ]),
    [from, to, origin, nodeId, toolCategory, refreshToken, localRetryTick]
  );

  const [state, setState] = useState<{
    key: string;
    data: ToolsUsageTabData;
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
      node_id: nodeId || undefined,
      tool_category: toolCategory || undefined,
    };

    Promise.all([
      usageApi.getToolsSummary(common, controller.signal),
      usageApi.getToolsDaily(common, controller.signal),
      usageApi.getToolsGuardFunnel(common, controller.signal),
      usageApi.getToolsTopCommands({ ...common, limit: 20 }, controller.signal),
      usageApi.getToolsTopErrors({ ...common, limit: 10 }, controller.signal),
      usageApi.getToolsTopNodes({ ...common, limit: 10 }, controller.signal),
    ])
      .then(
        ([
          summary,
          daily,
          guardFunnel,
          topCommands,
          topErrors,
          topNodes,
        ]) => {
          if (!controller.signal.aborted) {
            setState({
              key: requestKey,
              data: {
                summary,
                daily,
                guardFunnel,
                topCommands,
                topErrors,
                topNodes,
              },
            });
          }
        }
      )
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (!controller.signal.aborted) {
          setError(
            err instanceof APIError
              ? err.message
              : "加载工具与命令用量数据失败，请检查网络连接"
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
    nodeId,
    toolCategory,
    refreshToken,
    localRetryTick,
    initialData,
  ]);

  const activeData: ToolsUsageTabData | null =
    state && state.key === requestKey ? state.data : null;

  const summary = activeData?.summary ?? null;
  const dailyItems = activeData?.daily?.items ?? [];
  const guardFunnel = activeData?.guardFunnel ?? null;
  const topCommands = activeData?.topCommands?.items ?? [];
  const topErrors = activeData?.topErrors?.items ?? [];
  const topNodes = activeData?.topNodes?.items ?? [];

  // Merge live nodes + historical hotspot nodes so deleted nodes remain filterable
  const nodeOptions = useMemo(() => {
    const map = new Map<string, { id: string; label: string }>();
    for (const n of nodes) {
      map.set(n.id, { id: n.id, label: `${n.name} (${n.id})` });
    }
    for (const row of topNodes) {
      if (!row.node_id || map.has(row.node_id)) continue;
      const label = row.node_deleted
        ? `${row.node_id} (已删除)`
        : `${row.node_name || row.node_id} (${row.node_id})`;
      map.set(row.node_id, { id: row.node_id, label });
    }
    if (nodeId && !map.has(nodeId)) {
      map.set(nodeId, { id: nodeId, label: nodeId });
    }
    return Array.from(map.values()).sort((a, b) =>
      a.label.localeCompare(b.label, "zh-CN")
    );
  }, [nodes, topNodes, nodeId]);

  const avgDurationDisplay =
    summary && summary.total_calls > 0
      ? formatNullableDurationMs(summary.avg_duration_ms)
      : "—";
  const p95DurationDisplay = formatNullableDurationMs(
    summary?.p95_duration_ms ?? null
  );
  const avgApprovalWaitDisplay =
    summary && summary.avg_approval_wait_ms > 0
      ? formatNullableDurationMs(summary.avg_approval_wait_ms)
      : "—";

  return (
    <div data-testid="usage-tab-tools-panel" className="space-y-4">
      {/* Local Tab 2 Filters: Node & Tool Category */}
      <section
        aria-label="工具与命令局部筛选"
        className="grid grid-cols-1 gap-2.5 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:grid-cols-2 lg:grid-cols-4"
      >
        <label className="flex flex-col gap-1">
          <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
            <Server className="h-3 w-3" />
            目标节点
          </span>
          <select
            value={nodeId}
            onChange={(e) => onChangeNodeId(e.target.value)}
            aria-label="筛选节点"
            data-testid="usage-tools-filter-node"
            className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
          >
            <option value="">全部节点</option>
            {nodeOptions.map((opt) => (
              <option key={opt.id} value={opt.id}>
                {opt.label}
              </option>
            ))}
          </select>
        </label>

        <label className="flex flex-col gap-1">
          <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
            <Filter className="h-3 w-3" />
            工具分类
          </span>
          <select
            value={toolCategory}
            onChange={(e) =>
              onChangeToolCategory(e.target.value as ToolUsageCategory | "")
            }
            aria-label="筛选工具分类"
            data-testid="usage-tools-filter-category"
            className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
          >
            {TOOL_CATEGORY_OPTIONS.map((opt) => (
              <option key={opt.value || "all"} value={opt.value}>
                {opt.label}
              </option>
            ))}
          </select>
        </label>

        {(nodeId || toolCategory) && (
          <div className="flex items-end sm:col-span-2">
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => {
                onChangeNodeId("");
                onChangeToolCategory("");
              }}
              data-testid="usage-tools-clear-local-filters"
              className="min-h-[44px] md:min-h-[36px]"
            >
              清空工具筛选
            </Button>
          </div>
        )}
      </section>

      {/* Error State */}
      {error && (
        <div
          role="alert"
          data-testid="usage-tools-error"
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
        aria-label="工具与命令核心指标"
        className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4"
      >
        {/* KPI 1: Total Tool Calls */}
        <div
          data-testid="usage-tools-kpi-total-calls"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>工具总调用次数</span>
            <Wrench className="h-4 w-4 text-blue-600 dark:text-blue-400" />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold tabular-nums text-foreground">
            {summary ? formatExactInteger(summary.total_calls) : "—"}
          </div>
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            <span className="text-emerald-700 dark:text-emerald-400">
              成功 {summary ? formatExactInteger(summary.ok_calls) : "—"}
            </span>
            <span>·</span>
            <span
              className={
                summary && summary.error_calls > 0
                  ? "text-rose-700 dark:text-rose-400"
                  : undefined
              }
            >
              失败 {summary ? formatExactInteger(summary.error_calls) : "—"}
            </span>
          </div>
        </div>

        {/* KPI 2: Success Rate */}
        <div
          data-testid="usage-tools-kpi-success-rate"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>执行成功率</span>
            <CheckCircle2 className="h-4 w-4 text-emerald-600 dark:text-emerald-400" />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold tabular-nums text-emerald-700 dark:text-emerald-400">
            {formatRateWhenCounted(summary?.success_rate, summary?.total_calls)}
          </div>
          <div className="mt-1.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            Shell 执行 {summary ? formatExactInteger(summary.exec_calls) : "—"} 次
          </div>
        </div>

        {/* KPI 3: Guard Intervention & Auto-Allow */}
        <div
          data-testid="usage-tools-kpi-guard"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>Guard 拦截与审批占比</span>
            <ShieldAlert className="h-4 w-4 text-amber-600 dark:text-amber-400" />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold tabular-nums text-amber-700 dark:text-amber-400">
            {formatRateWhenCounted(
              summary?.guard_intervention_rate,
              summary?.exec_calls
            )}
          </div>
          <div className="mt-1.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            Auto-Mode 放行率{" "}
            <span className="font-semibold text-foreground">
              {formatRateWhenCounted(
                summary?.auto_allow_rate,
                summary?.exec_calls
              )}
            </span>
          </div>
        </div>

        {/* KPI 4: Avg / P95 Execution Duration & Avg Approval Wait */}
        <div
          data-testid="usage-tools-kpi-latency"
          className="rounded-xl border border-border bg-card p-4 shadow-sm"
        >
          <div className="flex items-center justify-between gap-2 text-xs font-medium text-muted-foreground">
            <span>执行与审批耗时</span>
            <Timer className="h-4 w-4 text-blue-600 dark:text-blue-400" />
          </div>
          <div className="mt-2 flex flex-wrap items-baseline gap-1.5 font-mono tabular-nums">
            <span className="text-xl font-bold text-foreground">
              {avgDurationDisplay}
            </span>
            <span className="text-xs text-muted-foreground">/ P95</span>
            <span
              data-testid="usage-tools-kpi-p95"
              className="text-sm font-semibold text-foreground"
            >
              {p95DurationDisplay}
            </span>
          </div>
          <div className="mt-1.5 font-mono text-[11px] tabular-nums text-muted-foreground">
            平均审批等待{" "}
            <span className="text-foreground">{avgApprovalWaitDisplay}</span>
          </div>
        </div>
      </section>

      {/* Daily Trend Chart + Guard Decision Funnel */}
      <div className="grid grid-cols-1 gap-4 xl:grid-cols-12">
        <section
          aria-label="按日工具调用趋势与分类分布"
          className="rounded-xl border border-border bg-card p-4 shadow-sm xl:col-span-7"
        >
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <div>
              <h2 className="text-sm font-semibold text-foreground">
                按日工具调用趋势与分类分布
              </h2>
              <p className="text-xs text-muted-foreground">
                按 exec / log_inspect / skill / subagent / mcp / other 堆叠统计每日调用量
              </p>
            </div>
            {loading && (
              <span className="inline-flex items-center gap-1.5 text-xs text-muted-foreground">
                <Loader2 className="h-3.5 w-3.5 animate-spin text-primary" />
                <span>刷新中...</span>
              </span>
            )}
          </div>
          <ToolDailyChart items={dailyItems} loading={loading} />
        </section>

        <section
          aria-label="Guard 决策漏斗"
          className="rounded-xl border border-border bg-card p-4 shadow-sm xl:col-span-5"
        >
          <div className="mb-3">
            <h2 className="text-sm font-semibold text-foreground">
              Guard 决策漏斗
            </h2>
            <p className="text-xs text-muted-foreground">
              受 Guard 管控的 Shell 命令决策分布（自动放行 / 人工批准 / 拒绝 / 超时 / 硬拦截）
            </p>
          </div>
          <GuardFunnelChart funnel={guardFunnel} loading={loading} />
        </section>
      </div>

      {/* Top 20 Frequent Command Fingerprints */}
      <section
        aria-label="高频命令指纹 Top 20"
        data-testid="usage-top-commands-section"
        className="overflow-hidden rounded-xl border border-border bg-card shadow-sm"
      >
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3.5">
          <div className="flex items-center gap-2">
            <Terminal className="h-4 w-4 text-primary" />
            <div>
              <h2 className="text-sm font-semibold text-foreground">
                高频命令指纹 Top 20
              </h2>
              <p className="text-xs text-muted-foreground">
                经 L3 AST 脱敏归一化的命令指纹，点击任意行一键跳转「审计日志」查看明细
              </p>
            </div>
          </div>
        </div>

        {topCommands.length === 0 ? (
          <div
            data-testid="usage-top-commands-empty"
            className="flex h-36 flex-col items-center justify-center px-4 text-center text-xs text-muted-foreground"
          >
            当前窗口内暂无高频命令指纹记录
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[640px] border-collapse text-left text-xs">
              <thead>
                <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                  <th className="px-3.5 py-2.5">命令指纹 (command_key)</th>
                  <th className="px-3.5 py-2.5 text-right">调用次数</th>
                  <th className="px-3.5 py-2.5 text-right">成功率</th>
                  <th className="px-3.5 py-2.5 text-right">人工审批率</th>
                  <th className="px-3.5 py-2.5 text-right">平均耗时</th>
                  <th className="px-3.5 py-2.5 text-right">审计下钻</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/70">
                {topCommands.map((cmd) => {
                  const drillUrl = buildAuditDrilldownUrl({
                    commandKey: cmd.command_key,
                    nodeId,
                    origin,
                    window: windowPreset,
                  });

                  return (
                    <tr
                      key={cmd.command_key}
                      tabIndex={0}
                      onClick={() => navigate(drillUrl)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" || e.key === " ") {
                          e.preventDefault();
                          navigate(drillUrl);
                        }
                      }}
                      data-testid={`usage-top-command-row-${cmd.command_key}`}
                      className="cursor-pointer transition-colors hover:bg-accent/50 focus-visible:bg-accent/60 focus-visible:outline-none"
                    >
                      <td className="px-3.5 py-2.5">
                        <code className="rounded border border-border/70 bg-muted/60 px-2 py-0.5 font-mono text-xs font-medium text-foreground">
                          {cmd.command_key || "unknown"}
                        </code>
                      </td>
                      <td className="px-3.5 py-2.5 text-right font-mono font-semibold tabular-nums text-foreground">
                        {formatExactInteger(cmd.call_count)}
                      </td>
                      <td className="px-3.5 py-2.5 text-right font-mono tabular-nums text-emerald-700 dark:text-emerald-400">
                        {formatRateWhenCounted(cmd.success_rate, cmd.call_count)}
                      </td>
                      <td className="px-3.5 py-2.5 text-right font-mono tabular-nums text-amber-700 dark:text-amber-400">
                        {formatRateWhenCounted(
                          cmd.approval_rate,
                          cmd.call_count
                        )}
                      </td>
                      <td className="px-3.5 py-2.5 text-right font-mono tabular-nums text-muted-foreground">
                        {formatNullableDurationMs(cmd.avg_duration_ms)}
                      </td>
                      <td className="px-3.5 py-2.5 text-right">
                        <span className="inline-flex items-center gap-1 text-[11px] font-medium text-primary dark:text-blue-300">
                          <span>查看审计</span>
                          <ExternalLink className="h-3 w-3 shrink-0" />
                        </span>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* Top 10 Errors & Top 10 Hotspot Nodes */}
      <div className="grid grid-cols-1 gap-4 xl:grid-cols-12">
        {/* Top 10 Failures / Timeouts */}
        <section
          aria-label="高频失败/超时榜"
          data-testid="usage-top-errors-section"
          className="overflow-hidden rounded-xl border border-border bg-card shadow-sm xl:col-span-6"
        >
          <div className="flex items-center gap-2 border-b border-border px-4 py-3.5">
            <AlertOctagon className="h-4 w-4 text-rose-600 dark:text-rose-400" />
            <div>
              <h2 className="text-sm font-semibold text-foreground">
                高频失败 / 超时榜（Top 10）
              </h2>
              <p className="text-xs text-muted-foreground">
                按工具名、命令指纹与标准错误码聚合暴露系统性异常
              </p>
            </div>
          </div>

          {topErrors.length === 0 ? (
            <div
              data-testid="usage-top-errors-empty"
              className="flex h-40 flex-col items-center justify-center px-4 text-center text-xs text-muted-foreground"
            >
              当前窗口内无工具失败或超时记录
            </div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[460px] border-collapse text-left text-xs">
                <thead>
                  <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                    <th className="px-3.5 py-2.5">工具</th>
                    <th className="px-3.5 py-2.5">命令指纹</th>
                    <th className="px-3.5 py-2.5">错误码</th>
                    <th className="px-3.5 py-2.5 text-right">次数</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {topErrors.map((errRow, idx) => {
                    const catMeta = getToolCategoryMeta(errRow.tool_category);
                    return (
                      <tr
                        key={`${errRow.tool_name}-${errRow.command_key}-${errRow.error_code}-${idx}`}
                        data-testid={`usage-top-error-row-${idx}`}
                        className="transition-colors hover:bg-accent/40"
                      >
                        <td className="px-3.5 py-2.5">
                          <div className="font-mono text-foreground">
                            {errRow.tool_name || "—"}
                          </div>
                          <span
                            className={cn(
                              "mt-0.5 inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium",
                              catMeta.badgeClass
                            )}
                          >
                            {catMeta.shortLabel}
                          </span>
                        </td>
                        <td className="px-3.5 py-2.5 font-mono text-muted-foreground">
                          {errRow.command_key || "—"}
                        </td>
                        <td className="px-3.5 py-2.5">
                          <div className="font-medium text-rose-700 dark:text-rose-300">
                            {formatToolErrorCodeLabel(errRow.error_code)}
                          </div>
                          <div className="font-mono text-[10px] text-muted-foreground">
                            {errRow.error_code || "unknown_error"}
                          </div>
                        </td>
                        <td className="px-3.5 py-2.5 text-right font-mono font-semibold tabular-nums text-rose-700 dark:text-rose-400">
                          {formatExactInteger(errRow.count)}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </section>

        {/* Top 10 Hotspot Nodes */}
        <section
          aria-label="热点节点榜"
          data-testid="usage-top-nodes-section"
          className="overflow-hidden rounded-xl border border-border bg-card shadow-sm xl:col-span-6"
        >
          <div className="flex items-center gap-2 border-b border-border px-4 py-3.5">
            <Server className="h-4 w-4 text-primary" />
            <div>
              <h2 className="text-sm font-semibold text-foreground">
                热点节点榜（Top 10）
              </h2>
              <p className="text-xs text-muted-foreground">
                按节点统计调用频次、失败率与平均耗时，点击节点跳转「审计日志」
              </p>
            </div>
          </div>

          {topNodes.length === 0 ? (
            <div
              data-testid="usage-top-nodes-empty"
              className="flex h-40 flex-col items-center justify-center px-4 text-center text-xs text-muted-foreground"
            >
              当前窗口内暂无节点执行热度数据
            </div>
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full min-w-[460px] border-collapse text-left text-xs">
                <thead>
                  <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                    <th className="px-3.5 py-2.5">节点</th>
                    <th className="px-3.5 py-2.5 text-right">调用量</th>
                    <th className="px-3.5 py-2.5 text-right">失败率</th>
                    <th className="px-3.5 py-2.5 text-right">平均耗时</th>
                    <th className="px-3.5 py-2.5 text-right">下钻</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {topNodes.map((row) => {
                    const drillUrl = buildAuditDrilldownUrl({
                      nodeId: row.node_id,
                      origin,
                      window: windowPreset,
                    });
                    const displayName = row.node_deleted
                      ? row.node_name || row.node_id
                      : row.node_name || row.node_id;

                    return (
                      <tr
                        key={row.node_id}
                        tabIndex={0}
                        onClick={() => navigate(drillUrl)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            navigate(drillUrl);
                          }
                        }}
                        data-testid={`usage-top-node-row-${row.node_id}`}
                        className="cursor-pointer transition-colors hover:bg-accent/50 focus-visible:bg-accent/60 focus-visible:outline-none"
                      >
                        <td className="px-3.5 py-2.5">
                          <div className="flex items-center gap-1.5">
                            <span
                              className={cn(
                                "font-medium",
                                row.node_deleted
                                  ? "text-muted-foreground"
                                  : "text-foreground"
                              )}
                            >
                              {displayName}
                            </span>
                            {row.node_deleted && (
                              <span
                                data-testid={`usage-node-deleted-${row.node_id}`}
                                className="inline-flex shrink-0 items-center rounded border border-slate-500/30 bg-slate-500/15 px-1.5 py-0.5 text-[10px] font-medium text-slate-700 dark:text-slate-300"
                              >
                                已删除
                              </span>
                            )}
                          </div>
                          <div className="font-mono text-[10px] text-muted-foreground">
                            {row.node_id}
                          </div>
                        </td>
                        <td className="px-3.5 py-2.5 text-right font-mono font-semibold tabular-nums text-foreground">
                          {formatExactInteger(row.call_count)}
                        </td>
                        <td
                          className={cn(
                            "px-3.5 py-2.5 text-right font-mono tabular-nums",
                            row.error_rate > 0.1
                              ? "font-semibold text-rose-700 dark:text-rose-400"
                              : "text-foreground"
                          )}
                        >
                          {formatRateWhenCounted(row.error_rate, row.call_count)}
                        </td>
                        <td className="px-3.5 py-2.5 text-right font-mono tabular-nums text-muted-foreground">
                          {formatNullableDurationMs(row.avg_duration_ms)}
                        </td>
                        <td className="px-3.5 py-2.5 text-right">
                          <span className="inline-flex items-center gap-1 text-[11px] font-medium text-primary dark:text-blue-300">
                            <span>审计</span>
                            <ExternalLink className="h-3 w-3 shrink-0" />
                          </span>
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
    </div>
  );
}
