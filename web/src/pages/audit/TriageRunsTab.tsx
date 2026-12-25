import { useCallback, useEffect, useRef, useState } from "react";
import {
  AlertTriangle,
  ArrowRightLeft,
  Bot,
  CalendarClock,
  ChevronLeft,
  ChevronRight,
  Cpu,
  FileSearch,
  Filter,
  Loader2,
  RotateCcw,
  Search,
  Server,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type NodeDTO,
  type TriageOriginKind,
  type TriageRunDTO,
  type TriageRunStatus,
  type TriageSeverity,
} from "@/lib/api";
import { getNodeColorCapsule } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  formatAuditShortTime,
  formatAuditTimestamp,
  formatDurationMs,
} from "./auditUtils";
import {
  createLatestRequestGuard,
  formatCompactTokens,
  getTriageOriginMeta,
  getTriageSeverityMeta,
  getTriageStatusMeta,
  getTriageTotalTokens,
  TRIAGE_ORIGIN_FILTER_OPTIONS,
  TRIAGE_SEVERITY_FILTER_OPTIONS,
  TRIAGE_STATUS_FILTER_OPTIONS,
} from "./triageHelpers";

const PAGE_SIZE = 20;

interface TriageRunsTabProps {
  nodes: NodeDTO[];
  nodesMap: Record<string, NodeDTO>;
  refreshToken: number;
  cronJobId?: string | null;
  onClearCronJobId?: () => void;
  onSelectRun: (run: TriageRunDTO) => void;
  onRunningCountChange?: (count: number) => void;
}

export function TriageRunsTab({
  nodes,
  nodesMap,
  refreshToken,
  cronJobId = null,
  onClearCronJobId,
  onSelectRun,
  onRunningCountChange,
}: TriageRunsTabProps) {
  const [origin, setOrigin] = useState<TriageOriginKind | "all">(
    cronJobId ? "cron_triage" : "all"
  );
  const [status, setStatus] = useState<TriageRunStatus | "">("");
  const [severity, setSeverity] = useState<TriageSeverity | "">("");
  const [nodeId, setNodeId] = useState("");
  const [searchInput, setSearchInput] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [page, setPage] = useState(0);

  const [items, setItems] = useState<TriageRunDTO[]>([]);
  const [total, setTotal] = useState(0);
  const [runningCount, setRunningCount] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [localRefresh, setLocalRefresh] = useState(0);

  const listGuardRef = useRef(createLatestRequestGuard());

  useEffect(() => {
    const guard = listGuardRef.current;
    return () => guard.cancelAll();
  }, []);

  // Synchronize origin and pagination when navigating from CronJobsTab (?tab=triage&cron_job_id=...)
  useEffect(() => {
    if (cronJobId) {
      setOrigin("cron_triage");
      setPage(0);
    }
  }, [cronJobId]);

  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedQuery(searchInput.trim());
      setPage(0);
    }, 300);
    return () => window.clearTimeout(timer);
  }, [searchInput]);

  useEffect(() => {
    const guard = listGuardRef.current;
    const { seq, signal } = guard.start();
    setLoading(true);
    setError(null);

    api.triages
      .list(
        {
          origin: origin !== "all" ? origin : undefined,
          status: status || undefined,
          severity: severity || undefined,
          cron_job_id: cronJobId || undefined,
          node_id: nodeId || undefined,
          q: debouncedQuery || undefined,
          limit: PAGE_SIZE,
          offset: page * PAGE_SIZE,
        },
        signal
      )
      .then((res) => {
        if (!guard.isCurrent(seq, signal)) return;
        setItems(res.items ?? []);
        setTotal(res.total ?? 0);
        const nextRunning = res.running_count ?? 0;
        setRunningCount(nextRunning);
        onRunningCountChange?.(nextRunning);
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (guard.isCurrent(seq, signal)) {
          setError(
            err instanceof APIError
              ? err.message
              : "加载自主排障轨迹列表失败，请检查网络连接"
          );
        }
      })
      .finally(() => {
        if (guard.isCurrent(seq, signal)) {
          setLoading(false);
        }
      });

    return () => guard.cancelAll();
  }, [
    origin,
    status,
    severity,
    cronJobId,
    nodeId,
    debouncedQuery,
    page,
    refreshToken,
    localRefresh,
    onRunningCountChange,
  ]);

  const hasActiveFilters = Boolean(
    origin !== "all" ||
      status ||
      severity ||
      cronJobId ||
      nodeId ||
      debouncedQuery
  );

  const handleReset = useCallback(() => {
    setOrigin("all");
    setStatus("");
    setSeverity("");
    setNodeId("");
    setSearchInput("");
    setDebouncedQuery("");
    setPage(0);
    onClearCronJobId?.();
  }, [onClearCronJobId]);

  const hasNextPage = (page + 1) * PAGE_SIZE < total;
  const rangeStart = items.length === 0 ? 0 : page * PAGE_SIZE + 1;
  const rangeEnd = page * PAGE_SIZE + items.length;

  return (
    <div data-testid="triage-runs-tab" className="space-y-4">
      {/* Filter Bar */}
      <section
        aria-label="自主排障轨迹筛选栏"
        className="space-y-3 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:p-4"
      >
        <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
          <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
            <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
              <Bot className="h-4 w-4 text-primary" />
              自主排障任务共{" "}
              <strong className="font-mono text-foreground">{total}</strong> 次
            </span>
            {runningCount > 0 && (
              <span className="inline-flex items-center gap-1.5 rounded-full border border-blue-500/35 bg-blue-500/15 px-2.5 py-0.5 font-mono text-[11px] font-semibold text-blue-700 dark:text-blue-300">
                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-blue-500" />
                运行中 {runningCount}
              </span>
            )}
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <form
              onSubmit={(e) => {
                e.preventDefault();
                setDebouncedQuery(searchInput.trim());
                setPage(0);
              }}
              className="relative flex w-full items-center sm:w-72"
            >
              <Search
                className="pointer-events-none absolute left-3 h-4 w-4 text-muted-foreground"
                aria-hidden="true"
              />
              <input
                type="search"
                value={searchInput}
                onChange={(e) => setSearchInput(e.target.value)}
                placeholder="检索排障目标、摘要或 ID..."
                aria-label="检索自主排障任务"
                data-testid="triage-search-input"
                className="h-11 w-full rounded-lg border border-input bg-background pl-9 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
              />
            </form>
            {hasActiveFilters && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={handleReset}
                className="min-h-[44px] gap-1.5 md:min-h-[36px]"
              >
                <RotateCcw className="h-3.5 w-3.5" />
                <span>重置</span>
              </Button>
            )}
          </div>
        </div>

        {/* Active Cron Job Filter Banner (?tab=triage&cron_job_id=...) */}
        {cronJobId && (
          <div
            data-testid="triage-cron-job-filter-banner"
            className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-blue-500/35 bg-blue-500/10 px-3 py-2 text-xs text-blue-700 dark:text-blue-300"
          >
            <div className="flex items-center gap-2">
              <CalendarClock className="h-4 w-4 shrink-0" />
              <span>
                当前仅展示定时巡检任务{" "}
                <code className="rounded bg-background/70 px-1.5 py-0.5 font-mono text-[11px] font-semibold text-foreground">
                  {cronJobId}
                </code>{" "}
                的历史巡检轨迹
              </span>
            </div>
            {onClearCronJobId && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => {
                  onClearCronJobId();
                  setPage(0);
                }}
                data-testid="triage-clear-cron-filter"
                className="min-h-[44px] gap-1 border-blue-500/40 text-xs sm:min-h-0 md:min-h-[28px]"
              >
                <X className="h-3.5 w-3.5" />
                <span>查看全部任务</span>
              </Button>
            )}
          </div>
        )}

        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Filter className="h-3 w-3" />
              任务来源
            </span>
            <select
              value={origin}
              onChange={(e) => {
                setOrigin(e.target.value as TriageOriginKind | "all");
                setPage(0);
              }}
              aria-label="筛选排障任务来源"
              data-testid="triage-filter-origin"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {TRIAGE_ORIGIN_FILTER_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Bot className="h-3 w-3" />
              任务状态
            </span>
            <select
              value={status}
              onChange={(e) => {
                setStatus(e.target.value as TriageRunStatus | "");
                setPage(0);
              }}
              aria-label="筛选排障任务状态"
              data-testid="triage-filter-status"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {TRIAGE_STATUS_FILTER_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <AlertTriangle className="h-3 w-3" />
              巡检严重度
            </span>
            <select
              value={severity}
              onChange={(e) => {
                setSeverity(e.target.value as TriageSeverity | "");
                setPage(0);
              }}
              aria-label="筛选排障严重度"
              data-testid="triage-filter-severity"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {TRIAGE_SEVERITY_FILTER_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Server className="h-3 w-3" />
              目标节点
            </span>
            <select
              value={nodeId}
              onChange={(e) => {
                setNodeId(e.target.value);
                setPage(0);
              }}
              aria-label="筛选排障目标节点"
              data-testid="triage-filter-node"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              <option value="">全部节点</option>
              {nodes.map((n) => (
                <option key={n.id} value={n.id}>
                  {n.name} ({n.id})
                </option>
              ))}
            </select>
          </label>
        </div>
      </section>

      {/* Error State */}
      {error && (
        <div
          role="alert"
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
            onClick={() => setLocalRefresh((n) => n + 1)}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重试加载
          </Button>
        </div>
      )}

      {/* List Container */}
      <section className="overflow-hidden rounded-xl border border-border bg-card shadow-sm">
        {loading && items.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-3 py-16 text-sm text-muted-foreground">
            <Loader2 className="h-6 w-6 animate-spin text-primary" />
            <span>正在加载自主排障轨迹...</span>
          </div>
        ) : items.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-3 px-4 py-16 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-muted/40 text-muted-foreground">
              <FileSearch className="h-6 w-6" />
            </div>
            <div>
              <p className="text-sm font-medium text-foreground">
                暂无自主排障轨迹记录
              </p>
              <p className="mt-1 text-xs text-muted-foreground">
                {hasActiveFilters
                  ? "请尝试放宽来源、状态、节点或关键词筛选条件"
                  : "当工作台子代理或外部 MCP / REST 委托排障执行后，任务轨迹将在此聚合展示"}
              </p>
            </div>
            {hasActiveFilters && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={handleReset}
                className="mt-1 min-h-[44px] md:min-h-[36px]"
              >
                清空所有筛选条件
              </Button>
            )}
          </div>
        ) : (
          <>
            {/* Desktop Table */}
            <div className="hidden overflow-x-auto md:block">
              <table className="w-full min-w-[920px] table-fixed border-collapse text-left text-xs">
                <colgroup>
                  <col className="w-[118px]" />
                  <col className="w-[152px]" />
                  <col />
                  <col className="w-[180px]" />
                  <col className="w-[116px]" />
                  <col className="w-[104px]" />
                  <col className="w-[82px]" />
                </colgroup>
                <thead>
                  <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                    <th className="px-3 py-3">开始时间</th>
                    <th className="px-3 py-3">来源 / Actor</th>
                    <th className="px-3 py-3">排障目标与 ID</th>
                    <th className="px-3 py-3">目标节点</th>
                    <th className="px-3 py-3">状态 / 步数</th>
                    <th className="px-3 py-3 text-right">Token</th>
                    <th className="px-3 py-3 text-right">耗时</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {items.map((run) => {
                    const statusMeta = getTriageStatusMeta(run.status);
                    const originMeta = getTriageOriginMeta(run.origin_kind);
                    const severityMeta = getTriageSeverityMeta(run.severity);
                    const totalTokens = getTriageTotalTokens(run.token_usage);
                    const visibleNodes = run.node_ids.slice(0, 2);
                    const extraNodes = Math.max(0, run.node_ids.length - 2);

                    return (
                      <tr
                        key={run.id}
                        tabIndex={0}
                        onClick={() => onSelectRun(run)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            onSelectRun(run);
                          }
                        }}
                        data-testid={`triage-row-${run.id}`}
                        className="cursor-pointer align-middle transition-colors hover:bg-accent/50 focus-visible:bg-accent/60 focus-visible:outline-none"
                      >
                        <td
                          className="whitespace-nowrap px-3 py-3 font-mono text-muted-foreground"
                          title={formatAuditTimestamp(
                            run.started_at || run.created_at
                          )}
                        >
                          {formatAuditShortTime(
                            run.started_at || run.created_at
                          )}
                        </td>

                        <td className="px-3 py-3">
                          <div className="flex min-w-0 flex-col items-start gap-0.5">
                            <span
                              className={cn(
                                "inline-flex max-w-full items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                                originMeta.style.badge
                              )}
                            >
                              <span className="truncate">
                                {originMeta.shortLabel}
                              </span>
                            </span>
                            {run.actor_label && (
                              <span className="max-w-full truncate font-mono text-[10px] text-muted-foreground">
                                {run.actor_label}
                              </span>
                            )}
                          </div>
                        </td>

                        <td className="min-w-0 px-3 py-3">
                          <div className="min-w-0 space-y-1">
                            <p
                              title={run.objective}
                              className="line-clamp-2 break-words text-xs font-medium text-foreground [overflow-wrap:anywhere]"
                            >
                              {run.objective}
                            </p>
                            <div className="flex flex-wrap items-center gap-1.5 font-mono text-[10px] text-muted-foreground">
                              <span>{run.id}</span>
                              {run.cron_job_id && (
                                <span className="inline-flex items-center gap-0.5 rounded border border-border bg-muted/50 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                                  <CalendarClock className="h-2.5 w-2.5" />
                                  {run.cron_job_id}
                                </span>
                              )}
                              {run.handoff_session_id && (
                                <span className="inline-flex items-center gap-0.5 rounded border border-blue-500/35 bg-blue-500/10 px-1.5 py-0.5 font-sans text-[10px] font-medium text-blue-700 dark:text-blue-300">
                                  <ArrowRightLeft className="h-2.5 w-2.5" />
                                  已转交工作台
                                </span>
                              )}
                            </div>
                          </div>
                        </td>

                        <td className="px-3 py-3">
                          <div className="flex flex-wrap items-center gap-1">
                            {visibleNodes.map((nid) => {
                              const nodeInfo = nodesMap[nid];
                              const capsule = getNodeColorCapsule(
                                undefined,
                                nid,
                                nodeInfo?.status
                              );
                              return (
                                <span
                                  key={nid}
                                  title={nodeInfo?.name || nid}
                                  className={cn(
                                    "inline-flex max-w-[110px] items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
                                    capsule.pill
                                  )}
                                >
                                  <span
                                    className={cn(
                                      "h-1.5 w-1.5 shrink-0 rounded-full",
                                      capsule.dot
                                    )}
                                  />
                                  <span className="truncate">
                                    {nodeInfo?.name || nid}
                                  </span>
                                </span>
                              );
                            })}
                            {extraNodes > 0 && (
                              <span className="rounded-full border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                                +{extraNodes}
                              </span>
                            )}
                          </div>
                        </td>

                        <td className="px-3 py-3">
                          <div className="flex flex-col items-start gap-1">
                            <div className="flex flex-wrap items-center gap-1">
                              <span
                                className={cn(
                                  "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-semibold",
                                  statusMeta.style.badge
                                )}
                              >
                                <span
                                  className={cn(
                                    "h-1.5 w-1.5 rounded-full",
                                    statusMeta.style.dot,
                                    statusMeta.pulse && "animate-pulse"
                                  )}
                                />
                                <span>{statusMeta.label}</span>
                              </span>
                              {severityMeta && (
                                <span
                                  data-testid={`triage-severity-${run.id}`}
                                  className={cn(
                                    "inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-semibold",
                                    severityMeta.style.badge
                                  )}
                                >
                                  {severityMeta.label}
                                </span>
                              )}
                            </div>
                            <span className="font-mono text-[10px] text-muted-foreground">
                              {run.steps_used}/{run.max_steps} 步
                            </span>
                          </div>
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 text-right font-mono text-muted-foreground">
                          <span className="inline-flex items-center gap-1">
                            <Cpu className="h-3 w-3 shrink-0 opacity-70" />
                            {formatCompactTokens(totalTokens)}
                          </span>
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 text-right font-mono text-muted-foreground">
                          {formatDurationMs(run.duration_ms)}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            {/* Mobile Card List */}
            <div className="divide-y divide-border md:hidden">
              {items.map((run) => {
                const statusMeta = getTriageStatusMeta(run.status);
                const originMeta = getTriageOriginMeta(run.origin_kind);
                const severityMeta = getTriageSeverityMeta(run.severity);
                const totalTokens = getTriageTotalTokens(run.token_usage);

                return (
                  <div
                    key={run.id}
                    data-testid={`triage-card-${run.id}`}
                    className="min-w-0 max-w-full space-y-2.5 overflow-hidden p-3.5"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span
                          className={cn(
                            "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                            originMeta.style.badge
                          )}
                        >
                          {originMeta.shortLabel}
                        </span>
                        {severityMeta && (
                          <span
                            className={cn(
                              "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-semibold",
                              severityMeta.style.badge
                            )}
                          >
                            {severityMeta.label}
                          </span>
                        )}
                        {run.actor_label && (
                          <span className="rounded border border-border bg-muted/40 px-1.5 py-0.5 font-mono text-[10px] text-foreground">
                            {run.actor_label}
                          </span>
                        )}
                      </div>

                      <span
                        className={cn(
                          "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-semibold",
                          statusMeta.style.badge
                        )}
                      >
                        <span
                          className={cn(
                            "h-1.5 w-1.5 rounded-full",
                            statusMeta.style.dot,
                            statusMeta.pulse && "animate-pulse"
                          )}
                        />
                        <span>{statusMeta.label}</span>
                      </span>
                    </div>

                    <p className="line-clamp-2 break-words text-xs font-medium leading-relaxed text-foreground [overflow-wrap:anywhere]">
                      {run.objective}
                    </p>

                    <div className="flex flex-wrap items-center gap-1.5">
                      {run.node_ids.map((nid) => {
                        const nodeInfo = nodesMap[nid];
                        const capsule = getNodeColorCapsule(
                          undefined,
                          nid,
                          nodeInfo?.status
                        );
                        return (
                          <span
                            key={nid}
                            className={cn(
                              "inline-flex max-w-[140px] items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                              capsule.pill
                            )}
                          >
                            <span
                              className={cn(
                                "h-1.5 w-1.5 shrink-0 rounded-full",
                                capsule.dot
                              )}
                            />
                            <span className="truncate">
                              {nodeInfo?.name || nid}
                            </span>
                          </span>
                        );
                      })}
                    </div>

                    <div className="flex items-center justify-between gap-2 pt-1 text-xs text-muted-foreground">
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px]">
                        <span>
                          {run.steps_used}/{run.max_steps} 步
                        </span>
                        <span>{formatCompactTokens(totalTokens)} tok</span>
                        <span>{formatDurationMs(run.duration_ms)}</span>
                      </div>

                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => onSelectRun(run)}
                        className="min-h-[44px] shrink-0 px-3.5 text-xs"
                      >
                        查看轨迹
                      </Button>
                    </div>
                  </div>
                );
              })}
            </div>
          </>
        )}

        {/* Pagination Footer */}
        <div className="flex flex-col items-center justify-between gap-3 border-t border-border bg-muted/20 px-4 py-3 sm:flex-row">
          <div className="flex items-center gap-2 text-xs text-muted-foreground">
            <span>
              第 <strong className="font-mono text-foreground">{page + 1}</strong>{" "}
              页
              {items.length > 0 && (
                <>
                  {" "}
                  · 显示{" "}
                  <span className="font-mono text-foreground">
                    {rangeStart}–{rangeEnd}
                  </span>{" "}
                  / {total} 条
                </>
              )}
            </span>
            {loading && items.length > 0 && (
              <Loader2 className="h-3.5 w-3.5 animate-spin text-primary" />
            )}
          </div>

          <div className="flex w-full items-center justify-end gap-2 sm:w-auto">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={page === 0 || loading}
              onClick={() => setPage((p) => Math.max(0, p - 1))}
              data-testid="triage-prev-page"
              className="min-h-[44px] flex-1 gap-1 sm:flex-initial md:min-h-[34px]"
            >
              <ChevronLeft className="h-4 w-4" />
              <span>上一页</span>
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={!hasNextPage || loading}
              onClick={() => setPage((p) => p + 1)}
              data-testid="triage-next-page"
              className="min-h-[44px] flex-1 gap-1 sm:flex-initial md:min-h-[34px]"
            >
              <span>下一页</span>
              <ChevronRight className="h-4 w-4" />
            </Button>
          </div>
        </div>
      </section>
    </div>
  );
}
