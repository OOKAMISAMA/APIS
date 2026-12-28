import { useCallback, useEffect, useMemo, useState } from "react";
import { useSearchParams } from "react-router-dom";
import {
  BarChart3,
  Bot,
  Cable,
  CalendarClock,
  ChevronLeft,
  ChevronRight,
  Clock,
  ExternalLink,
  FileSearch,
  Filter,
  GitCompareArrows,
  Loader2,
  Package,
  RefreshCw,
  RotateCcw,
  Search,
  Server,
  ShieldAlert,
  ShieldCheck,
  Terminal,
  Timer,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type AuditOriginFilter,
  type AuditQuery,
  type CommandExecutionDTO,
  type NodeDTO,
  type TriageRunDTO,
  type TriggerType,
} from "@/lib/api";
import {
  getNodeColorCapsule,
  getRiskMeta,
  type RiskLevel,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { CronJobsTab } from "./CronJobsTab";
import { ExecutionSnapshotDrawer } from "./ExecutionSnapshotDrawer";
import { ExternalApprovalsTab } from "./ExternalApprovalsTab";
import { TokenUsageTab } from "./TokenUsageTab";
import { TriageRunDrawer } from "./TriageRunDrawer";
import { TriageRunsTab } from "./TriageRunsTab";
import { UpgradeAuditTab } from "./UpgradeAuditTab";
import {
  buildAuditListCommandPreview,
  EXIT_STATUS_OPTIONS,
  formatAuditShortTime,
  formatAuditTimestamp,
  formatDurationMs,
  getExecutionOutcomeMeta,
  getTriggerMeta,
  isCommandModified,
  matchesExitStatusFilter,
  resolveTimeRangeBounds,
  TIME_RANGE_OPTIONS,
  TRIGGER_TYPE_OPTIONS,
  type ExitStatusFilter,
  type TimeRangePreset,
} from "./auditUtils";
import {
  AUDIT_ORIGIN_OPTIONS,
  getAuditOriginBadgeMeta,
  parseAuditSearchParams,
  type AuditTabKey,
} from "./externalApprovalHelpers";

const PAGE_SIZE = 20;
const CLIENT_FILTER_FETCH_LIMIT = 200;

export function AuditPage() {
  const [searchParams, setSearchParams] = useSearchParams();
  const {
    tab: activeTab,
    approvalId: targetApprovalId,
    triageRunId: targetTriageRunId,
    cronJobId: targetCronJobId,
    sessionId: targetSessionId,
  } = useMemo(() => parseAuditSearchParams(searchParams), [searchParams]);

  const externalPendingApprovalsCount = useSSEStore(
    (s) => s.externalPendingApprovalsCount
  );
  const [runningTriageCount, setRunningTriageCount] = useState(0);
  const [selectedTriageRun, setSelectedTriageRun] =
    useState<TriageRunDTO | null>(null);

  const handleSelectTab = useCallback(
    (tab: AuditTabKey) => {
      const next = new URLSearchParams(searchParams);
      if (tab === "upgrades") {
        next.set("tab", "upgrades");
        next.delete("approval");
        next.delete("run");
        next.delete("cron_job_id");
        next.delete("session_id");
      } else if (tab === "external-approvals") {
        next.set("tab", "external-approvals");
        next.delete("run");
        next.delete("cron_job_id");
        next.delete("session_id");
      } else if (tab === "triage") {
        next.set("tab", "triage");
        next.delete("approval");
        next.delete("session_id");
      } else if (tab === "cron") {
        next.set("tab", "cron");
        next.delete("approval");
        next.delete("run");
        next.delete("cron_job_id");
        next.delete("session_id");
      } else if (tab === "token_usage") {
        next.set("tab", "token_usage");
        next.delete("approval");
        next.delete("run");
      } else {
        next.delete("tab");
        next.delete("approval");
        next.delete("run");
        next.delete("cron_job_id");
        next.delete("session_id");
      }
      setSearchParams(next, { replace: true });
    },
    [searchParams, setSearchParams]
  );

  const handleClearSessionIdParam = useCallback(() => {
    if (!searchParams.has("session_id")) return;
    const next = new URLSearchParams(searchParams);
    next.delete("session_id");
    setSearchParams(next, { replace: true });
  }, [searchParams, setSearchParams]);

  const handleViewCronJobHistory = useCallback(
    (cronJobId: string) => {
      const cleanId = cronJobId.trim();
      if (!cleanId) return;
      const next = new URLSearchParams(searchParams);
      next.set("tab", "triage");
      next.set("cron_job_id", cleanId);
      next.delete("approval");
      next.delete("run");
      setSearchParams(next, { replace: false });
    },
    [searchParams, setSearchParams]
  );

  const handleClearCronJobIdParam = useCallback(() => {
    if (!searchParams.has("cron_job_id")) return;
    const next = new URLSearchParams(searchParams);
    next.delete("cron_job_id");
    setSearchParams(next, { replace: true });
  }, [searchParams, setSearchParams]);

  const handleClearApprovalParam = useCallback(() => {
    if (!searchParams.has("approval")) return;
    const next = new URLSearchParams(searchParams);
    next.delete("approval");
    setSearchParams(next, { replace: true });
  }, [searchParams, setSearchParams]);

  const handleOpenTriageRun = useCallback(
    (runId: string, initialRun?: TriageRunDTO | null) => {
      const cleanId = runId.trim();
      if (!cleanId) return;
      setSelectedTriageRun(initialRun ?? null);
      const next = new URLSearchParams(searchParams);
      next.set("tab", "triage");
      next.set("run", cleanId);
      next.delete("approval");
      next.delete("session_id");
      setSearchParams(next, { replace: false });
    },
    [searchParams, setSearchParams]
  );

  const handleCloseTriageDrawer = useCallback(() => {
    setSelectedTriageRun(null);
    if (!searchParams.has("run")) return;
    const next = new URLSearchParams(searchParams);
    next.delete("run");
    setSearchParams(next, { replace: true });
  }, [searchParams, setSearchParams]);

  // Filter state
  const [timePreset, setTimePreset] = useState<TimeRangePreset>("all");
  const [customFrom, setCustomFrom] = useState("");
  const [customTo, setCustomTo] = useState("");
  const [origin, setOrigin] = useState<AuditOriginFilter>("all");
  const [nodeId, setNodeId] = useState("");
  const [triggerType, setTriggerType] = useState<TriggerType | "">("");
  const [exitStatus, setExitStatus] = useState<ExitStatusFilter>("");
  const [riskLevel, setRiskLevel] = useState<RiskLevel | "">("");
  const [searchInput, setSearchInput] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [page, setPage] = useState(0);

  // Data state
  const [nodes, setNodes] = useState<NodeDTO[]>([]);
  const [items, setItems] = useState<CommandExecutionDTO[]>([]);
  const [hasNextPage, setHasNextPage] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [refreshTick, setRefreshTick] = useState(0);

  // Snapshot drawer state (shared across commands & external-approvals tabs)
  const [selectedItem, setSelectedItem] = useState<CommandExecutionDTO | null>(
    null
  );
  const [drawerFromDeepLink, setDrawerFromDeepLink] = useState(false);

  const handleOpenSnapshot = useCallback(
    (item: CommandExecutionDTO, options?: { fromDeepLink?: boolean }) => {
      setSelectedItem(item);
      setDrawerFromDeepLink(Boolean(options?.fromDeepLink));
    },
    []
  );

  const handleCloseSnapshot = useCallback(() => {
    setSelectedItem(null);
    if (drawerFromDeepLink) {
      setDrawerFromDeepLink(false);
      handleClearApprovalParam();
    }
  }, [drawerFromDeepLink, handleClearApprovalParam]);

  // Debounce keyword search
  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedQuery(searchInput.trim());
      setPage(0);
    }, 300);
    return () => window.clearTimeout(timer);
  }, [searchInput]);

  // Load nodes for target node selector & capsule resolution
  useEffect(() => {
    const controller = new AbortController();
    api.nodes
      .list(undefined, controller.signal)
      .then((res) => {
        setNodes(res.nodes ?? []);
      })
      .catch(() => {
        // Non-blocking: audit log table can still render raw node_id if nodes API fails.
      });
    return () => controller.abort();
  }, []);

  const nodesMap = useMemo(() => {
    const map: Record<string, NodeDTO> = {};
    for (const node of nodes) {
      map[node.id] = node;
    }
    return map;
  }, [nodes]);

  const hasActiveFilters = Boolean(
    timePreset !== "all" ||
      origin !== "all" ||
      nodeId ||
      triggerType ||
      exitStatus ||
      riskLevel ||
      debouncedQuery
  );

  const needsClientExitFilter =
    exitStatus === "success" || exitStatus === "failed";

  // Fetch command audit list whenever filters / pagination change (only when commands tab is active)
  useEffect(() => {
    if (activeTab !== "commands") return undefined;
    const controller = new AbortController();
    setLoading(true);
    setError(null);

    const bounds = resolveTimeRangeBounds(timePreset, customFrom, customTo);

    const query: AuditQuery = {
      origin: origin !== "all" ? origin : undefined,
      node_id: nodeId || undefined,
      trigger_type:
        origin === "external" ? undefined : triggerType || undefined,
      risk_level: riskLevel || undefined,
      q: debouncedQuery || undefined,
      from: bounds.from,
      to: bounds.to,
    };

    if (exitStatus === "rejected") {
      query.status = "rejected";
    } else if (exitStatus === "running") {
      query.status = "running";
    }

    if (needsClientExitFilter) {
      query.limit = CLIENT_FILTER_FETCH_LIMIT;
      query.offset = 0;
    } else {
      // Request one extra row to deterministically know whether a next page exists.
      query.limit = PAGE_SIZE + 1;
      query.offset = page * PAGE_SIZE;
    }

    api.audit
      .list(query, controller.signal)
      .then((res) => {
        const raw = res.items ?? [];
        if (needsClientExitFilter) {
          const filtered = raw.filter((item) =>
            matchesExitStatusFilter(item, exitStatus)
          );
          const start = page * PAGE_SIZE;
          const sliced = filtered.slice(start, start + PAGE_SIZE);
          setItems(sliced);
          setHasNextPage(filtered.length > start + PAGE_SIZE);
        } else {
          setHasNextPage(raw.length > PAGE_SIZE);
          setItems(raw.slice(0, PAGE_SIZE));
        }
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setError(
          err instanceof APIError
            ? err.message
            : "加载审计日志失败，请检查网络连接"
        );
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [
    timePreset,
    customFrom,
    customTo,
    origin,
    nodeId,
    triggerType,
    exitStatus,
    riskLevel,
    debouncedQuery,
    page,
    needsClientExitFilter,
    refreshTick,
    activeTab,
  ]);

  const handleResetFilters = useCallback(() => {
    setTimePreset("all");
    setCustomFrom("");
    setCustomTo("");
    setOrigin("all");
    setNodeId("");
    setTriggerType("");
    setExitStatus("");
    setRiskLevel("");
    setSearchInput("");
    setDebouncedQuery("");
    setPage(0);
  }, []);

  const handleSearchSubmit = (event: React.FormEvent) => {
    event.preventDefault();
    setDebouncedQuery(searchInput.trim());
    setPage(0);
  };

  const rangeStart = items.length === 0 ? 0 : page * PAGE_SIZE + 1;
  const rangeEnd = page * PAGE_SIZE + items.length;

  return (
    <div
      data-testid="audit-page"
      className="mx-auto flex w-full max-w-[1440px] flex-col gap-5 px-4 py-5 sm:px-6 lg:px-8"
    >
      {/* Page Header */}
      <header className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h1 className="text-xl font-bold tracking-tight text-foreground sm:text-2xl">
            审计日志
          </h1>
          <p className="mt-1 text-sm text-muted-foreground">
            {activeTab === "upgrades"
              ? "全量追踪 Agent 远程升级任务、阶段时间轴、离线验签摘要与回滚诊断"
              : activeTab === "external-approvals"
                ? "处理外部 MCP / REST Agent 发起的 L2 变更待审批单据，支持实时推送与一键批准/拒绝"
                : activeTab === "triage"
                  ? "按排障任务维度聚合查看工作台子代理、定时巡检与外部委托 L1 只读排障轨迹，支持一键转入工作台修复"
                  : activeTab === "cron"
                    ? "配置无人值守的定时 L1 只读巡检计划，自动检出异常推送通知并联动排障轨迹"
                    : activeTab === "token_usage"
                      ? "按时间窗口、模型与业务来源统计全平台 LLM Token 消耗、Prompt 缓存命中率与后台调用流水"
                      : "全量追踪 Web、子代理自主排障、定时巡检与外部 Agent 命令执行快照、审批轨迹、修改前后 Diff 与终端输出结果"}
          </p>
        </div>

        <div className="flex items-center gap-2">
          {activeTab === "commands" && hasActiveFilters && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={handleResetFilters}
              data-testid="audit-reset-filters"
              className="min-h-[44px] gap-1.5 md:min-h-[36px]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              <span>重置筛选</span>
            </Button>
          )}
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setRefreshTick((t) => t + 1)}
            disabled={activeTab === "commands" && loading}
            data-testid="audit-refresh"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <RefreshCw
              className={cn(
                "h-3.5 w-3.5",
                activeTab === "commands" && loading && "animate-spin"
              )}
            />
            <span>刷新</span>
          </Button>
        </div>
      </header>

      {/* Segmented Tab Switcher (All Records | External Approvals | Triage Runs | Cron Jobs | Agent Upgrades) */}
      <div
        role="tablist"
        aria-label="审计日志分类切换"
        className="flex w-full max-w-full overflow-x-auto rounded-xl border border-border bg-muted/40 p-1 sm:inline-flex sm:w-auto sm:self-start"
      >
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "commands"}
          data-testid="audit-tab-commands"
          onClick={() => handleSelectTab("commands")}
          className={cn(
            "inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-medium transition-colors sm:px-4 md:min-h-[36px]",
            activeTab === "commands"
              ? "bg-card text-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <Terminal className="h-3.5 w-3.5 shrink-0" />
          <span>全部记录</span>
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "external-approvals"}
          data-testid="audit-tab-external-approvals"
          onClick={() => handleSelectTab("external-approvals")}
          className={cn(
            "inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-medium transition-colors sm:px-4 md:min-h-[36px]",
            activeTab === "external-approvals"
              ? "bg-card text-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <ShieldCheck className="h-3.5 w-3.5 shrink-0" />
          <span>外部待审批</span>
          <span
            data-testid="audit-tab-external-approvals-count"
            className={cn(
              "inline-flex min-w-[20px] items-center justify-center rounded-full px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none",
              externalPendingApprovalsCount > 0
                ? "bg-amber-500 text-slate-950"
                : "bg-muted text-muted-foreground"
            )}
          >
            {externalPendingApprovalsCount > 99
              ? "99+"
              : externalPendingApprovalsCount}
          </span>
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "triage"}
          data-testid="audit-tab-triage"
          onClick={() => handleSelectTab("triage")}
          className={cn(
            "inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-medium transition-colors sm:px-4 md:min-h-[36px]",
            activeTab === "triage"
              ? "bg-card text-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <Bot className="h-3.5 w-3.5 shrink-0" />
          <span>自主排障轨迹</span>
          {runningTriageCount > 0 && (
            <span
              data-testid="audit-tab-triage-running-count"
              className="inline-flex min-w-[20px] items-center justify-center rounded-full bg-blue-500 px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none text-white"
            >
              {runningTriageCount > 99 ? "99+" : runningTriageCount}
            </span>
          )}
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "cron"}
          data-testid="audit-tab-cron"
          onClick={() => handleSelectTab("cron")}
          className={cn(
            "inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-medium transition-colors sm:px-4 md:min-h-[36px]",
            activeTab === "cron"
              ? "bg-card text-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <CalendarClock className="h-3.5 w-3.5 shrink-0" />
          <span>定时巡检</span>
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "upgrades"}
          data-testid="audit-tab-upgrades"
          onClick={() => handleSelectTab("upgrades")}
          className={cn(
            "inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-medium transition-colors sm:px-4 md:min-h-[36px]",
            activeTab === "upgrades"
              ? "bg-card text-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <Package className="h-3.5 w-3.5 shrink-0" />
          <span>Agent 升级审计</span>
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "token_usage"}
          data-testid="audit-tab-token-usage"
          onClick={() => handleSelectTab("token_usage")}
          className={cn(
            "inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-medium transition-colors sm:px-4 md:min-h-[36px]",
            activeTab === "token_usage"
              ? "bg-card text-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <BarChart3 className="h-3.5 w-3.5 shrink-0" />
          <span>Token 用量</span>
        </button>
      </div>

      {activeTab === "upgrades" ? (
        <UpgradeAuditTab
          nodes={nodes}
          nodesMap={nodesMap}
          refreshToken={refreshTick}
        />
      ) : activeTab === "external-approvals" ? (
        <ExternalApprovalsTab
          nodesMap={nodesMap}
          refreshToken={refreshTick}
          targetApprovalId={targetApprovalId}
          onClearTargetApproval={handleClearApprovalParam}
          onOpenSnapshot={handleOpenSnapshot}
        />
      ) : activeTab === "triage" ? (
        <TriageRunsTab
          nodes={nodes}
          nodesMap={nodesMap}
          refreshToken={refreshTick}
          cronJobId={targetCronJobId}
          onClearCronJobId={handleClearCronJobIdParam}
          onSelectRun={(run) => handleOpenTriageRun(run.id, run)}
          onRunningCountChange={setRunningTriageCount}
        />
      ) : activeTab === "cron" ? (
        <CronJobsTab
          nodes={nodes}
          nodesMap={nodesMap}
          refreshToken={refreshTick}
          onViewHistory={handleViewCronJobHistory}
          onOpenTriageRun={(runId) => handleOpenTriageRun(runId)}
        />
      ) : activeTab === "token_usage" ? (
        <TokenUsageTab
          refreshToken={refreshTick}
          initialSessionId={targetSessionId}
          initialCronJobId={targetCronJobId}
          onClearSessionId={handleClearSessionIdParam}
          onClearCronJobId={handleClearCronJobIdParam}
          onOpenTriageRun={(runId) => handleOpenTriageRun(runId)}
        />
      ) : (
        <>

      {/* Multi-Dimensional Filter Bar */}
      <section
        aria-label="审计日志筛选栏"
        className="space-y-3 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:p-4"
      >
        {/* Row 1: Time Preset Pills + Keyword Search */}
        <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="mr-1 inline-flex items-center gap-1 text-xs font-medium text-muted-foreground">
              <Clock className="h-3.5 w-3.5" />
              时间范围
            </span>
            {TIME_RANGE_OPTIONS.map((opt) => {
              const active = timePreset === opt.value;
              return (
                <button
                  key={opt.value}
                  type="button"
                  onClick={() => {
                    setTimePreset(opt.value);
                    setPage(0);
                  }}
                  data-testid={`audit-time-${opt.value}`}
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

          <form
            onSubmit={handleSearchSubmit}
            className="relative flex w-full items-center lg:w-80"
          >
            <Search
              className="pointer-events-none absolute left-3 h-4 w-4 text-muted-foreground"
              aria-hidden="true"
            />
            <input
              type="search"
              value={searchInput}
              onChange={(e) => setSearchInput(e.target.value)}
              placeholder="全文检索命令关键词..."
              aria-label="全文检索命令关键词"
              data-testid="audit-search-input"
              className="h-11 w-full rounded-lg border border-input bg-background pl-9 pr-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            />
          </form>
        </div>

        {/* Custom Time Range Inputs */}
        {timePreset === "custom" && (
          <div className="grid grid-cols-1 gap-3 rounded-lg border border-border/70 bg-background/60 p-3 sm:grid-cols-2">
            <label className="flex flex-col gap-1 text-xs text-muted-foreground">
              <span>开始时间</span>
              <input
                type="datetime-local"
                value={customFrom}
                onChange={(e) => {
                  setCustomFrom(e.target.value);
                  setPage(0);
                }}
                data-testid="audit-custom-from"
                className="h-11 rounded-md border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
              />
            </label>
            <label className="flex flex-col gap-1 text-xs text-muted-foreground">
              <span>结束时间</span>
              <input
                type="datetime-local"
                value={customTo}
                onChange={(e) => {
                  setCustomTo(e.target.value);
                  setPage(0);
                }}
                data-testid="audit-custom-to"
                className="h-11 rounded-md border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
              />
            </label>
          </div>
        )}

        {/* Row 2: Origin, Target Node, Trigger Type, Exit Status, Risk Level */}
        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-5">
          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Cable className="h-3 w-3" />
              执行来源
            </span>
            <select
              value={origin}
              onChange={(e) => {
                const nextOrigin = e.target.value as AuditOriginFilter;
                setOrigin(nextOrigin);
                if (nextOrigin === "external") {
                  setTriggerType("");
                }
                setPage(0);
              }}
              aria-label="筛选执行来源"
              data-testid="audit-filter-origin"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {AUDIT_ORIGIN_OPTIONS.map((opt) => (
                <option key={opt.value} value={opt.value}>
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
              aria-label="筛选目标节点"
              data-testid="audit-filter-node"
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

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Filter className="h-3 w-3" />
              触发方式
            </span>
            <select
              value={triggerType}
              disabled={origin === "external"}
              title={
                origin === "external"
                  ? "触发方式筛选仅适用于 Web 会话记录"
                  : undefined
              }
              onChange={(e) => {
                setTriggerType(e.target.value as TriggerType | "");
                setPage(0);
              }}
              aria-label="筛选触发方式"
              data-testid="audit-filter-trigger"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:cursor-not-allowed disabled:opacity-50 md:h-9"
            >
              {TRIGGER_TYPE_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {origin === "external" && opt.value === ""
                    ? "仅适用于 Web 会话"
                    : opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Timer className="h-3 w-3" />
              退出状态
            </span>
            <select
              value={exitStatus}
              onChange={(e) => {
                setExitStatus(e.target.value as ExitStatusFilter);
                setPage(0);
              }}
              aria-label="筛选退出状态"
              data-testid="audit-filter-status"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {EXIT_STATUS_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <ShieldAlert className="h-3 w-3" />
              风险等级
            </span>
            <select
              value={riskLevel}
              onChange={(e) => {
                setRiskLevel(e.target.value as RiskLevel | "");
                setPage(0);
              }}
              aria-label="筛选风险等级"
              data-testid="audit-filter-risk"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              <option value="">全部风险等级</option>
              <option value="L1">L1 只读</option>
              <option value="L2">L2 变更</option>
              <option value="L3">L3 红线</option>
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
            onClick={() => setRefreshTick((t) => t + 1)}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重试加载
          </Button>
        </div>
      )}

      {/* Main Content Area */}
      <section className="overflow-hidden rounded-xl border border-border bg-card shadow-sm">
        {loading && items.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-3 py-16 text-sm text-muted-foreground">
            <Loader2 className="h-6 w-6 animate-spin text-primary" />
            <span>正在加载审计记录...</span>
          </div>
        ) : items.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-3 px-4 py-16 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-muted/40 text-muted-foreground">
              <FileSearch className="h-6 w-6" />
            </div>
            <div>
              <p className="text-sm font-medium text-foreground">
                暂无匹配的命令审计记录
              </p>
              <p className="mt-1 text-xs text-muted-foreground">
                {hasActiveFilters
                  ? "请尝试放宽时间范围、节点或关键词筛选条件"
                  : "当你在 AI 排障工作台执行或审批命令后，系统将自动记录完整快照"}
              </p>
            </div>
            {hasActiveFilters && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={handleResetFilters}
                className="mt-1 min-h-[44px] md:min-h-[36px]"
              >
                清空所有筛选条件
              </Button>
            )}
          </div>
        ) : (
          <>
            {/* Desktop Table (>= 768px) */}
            <div className="hidden overflow-x-auto md:block">
              <table className="w-full min-w-[920px] table-fixed border-collapse text-left text-xs">
                <colgroup>
                  <col className="w-[116px]" />
                  <col className="w-[144px]" />
                  <col />
                  <col className="w-[56px]" />
                  <col className="w-[168px]" />
                  <col className="w-[70px]" />
                  <col className="w-[122px]" />
                </colgroup>
                <thead>
                  <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                    <th className="whitespace-nowrap px-3 py-3">时间</th>
                    <th className="whitespace-nowrap px-3 py-3">目标节点</th>
                    <th className="px-3 py-3">命令摘要</th>
                    <th className="whitespace-nowrap px-3 py-3">风险</th>
                    <th className="whitespace-nowrap px-3 py-3">
                      来源 / 放行模式
                    </th>
                    <th className="whitespace-nowrap px-3 py-3 text-right">
                      耗时
                    </th>
                    <th className="whitespace-nowrap px-3 py-3 text-right">
                      结果 / Exit Code
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {items.map((item) => {
                    const nodeInfo = nodesMap[item.node_id];
                    const nodeName = nodeInfo?.name || item.node_id;
                    const capsule = getNodeColorCapsule(
                      undefined,
                      item.node_id,
                      nodeInfo?.status
                    );
                    const riskMeta = getRiskMeta(item.risk_level);
                    const triggerMeta = getTriggerMeta(item.trigger_type);
                    const originBadge = getAuditOriginBadgeMeta(item);
                    const outcomeMeta = getExecutionOutcomeMeta(item);
                    const cmdSummary =
                      item.final_command || item.original_command || "";
                    const preview = buildAuditListCommandPreview(cmdSummary);
                    const modified = isCommandModified(item);

                    return (
                      <tr
                        key={item.id}
                        tabIndex={0}
                        onClick={() => handleOpenSnapshot(item)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            handleOpenSnapshot(item);
                          }
                        }}
                        data-testid={`audit-row-${item.id}`}
                        className="cursor-pointer align-middle transition-colors hover:bg-accent/50 focus-visible:bg-accent/60 focus-visible:outline-none"
                      >
                        <td
                          className="whitespace-nowrap px-3 py-3 font-mono text-muted-foreground"
                          title={formatAuditTimestamp(item.created_at)}
                        >
                          {formatAuditShortTime(item.created_at)}
                        </td>

                        <td className="px-3 py-3">
                          <span
                            title={nodeName}
                            className={cn(
                              "inline-flex max-w-full items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                              capsule.pill
                            )}
                          >
                            <span
                              className={cn(
                                "h-1.5 w-1.5 shrink-0 rounded-full",
                                capsule.dot
                              )}
                            />
                            <span className="min-w-0 truncate">{nodeName}</span>
                          </span>
                        </td>

                        <td className="min-w-0 px-3 py-2.5">
                          <div className="flex min-w-0 max-w-full items-start gap-2">
                            <div
                              data-testid={`audit-row-cmd-${item.id}`}
                              title={cmdSummary}
                              className="min-w-0 flex-1 overflow-hidden rounded-md border border-border/60 bg-muted/75 px-2.5 py-1.5 dark:border-slate-800/80 dark:bg-slate-950/90"
                            >
                              <code className="line-clamp-2 whitespace-pre-wrap break-words font-mono text-[12px] leading-[1.45] text-foreground [overflow-wrap:anywhere] dark:text-slate-100">
                                {preview.isEmpty ? "(空命令)" : preview.text}
                              </code>
                            </div>
                            {(modified || preview.isMultiline) && (
                              <div className="flex shrink-0 flex-col items-end gap-1 pt-0.5">
                                {modified && (
                                  <span
                                    title="已修改原建议命令，点击查看 Diff"
                                    className="inline-flex shrink-0 items-center gap-0.5 rounded border border-amber-500/35 bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-600 dark:text-amber-400"
                                  >
                                    <GitCompareArrows className="h-3 w-3" />
                                    Diff
                                  </span>
                                )}
                                {preview.isMultiline && (
                                  <span
                                    title={`多行脚本（共 ${preview.lineCount} 行），点击查看完整命令`}
                                    data-testid={`audit-row-multiline-badge-${item.id}`}
                                    className="inline-flex shrink-0 items-center rounded border border-blue-500/30 bg-blue-500/10 px-1.5 py-0.5 font-mono text-[10px] font-medium text-blue-600 dark:text-blue-300"
                                  >
                                    {preview.lineCount} 行
                                  </span>
                                )}
                              </div>
                            )}
                          </div>
                        </td>

                        <td className="whitespace-nowrap px-3 py-3">
                          <span
                            className={cn(
                              "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                              riskMeta.style.badge
                            )}
                          >
                            {riskMeta.level}
                          </span>
                        </td>

                        <td className="px-3 py-3">
                          {originBadge ? (
                            <div className="flex min-w-0 flex-col items-start gap-0.5">
                              <span
                                data-testid={`audit-origin-badge-${item.id}`}
                                className={cn(
                                  "inline-flex max-w-full items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                                  originBadge.style.badge
                                )}
                              >
                                <span className="truncate">
                                  {originBadge.label}
                                </span>
                              </span>
                              {originBadge.actorLabel && (
                                <span
                                  title={`${originBadge.actorLabel}${originBadge.toolName ? ` (${originBadge.toolName})` : ""}`}
                                  className="max-w-full truncate font-mono text-[10px] text-muted-foreground"
                                >
                                  {originBadge.actorLabel}
                                </span>
                              )}
                              {originBadge.triageRunId && (
                                <button
                                  type="button"
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    handleOpenTriageRun(originBadge.triageRunId!);
                                  }}
                                  data-testid={`audit-triage-link-${item.id}`}
                                  title={`查看自主排障轨迹 ${originBadge.triageRunId}`}
                                  className="inline-flex max-w-full items-center gap-0.5 font-mono text-[10px] font-medium text-primary underline-offset-2 hover:underline dark:text-blue-400"
                                >
                                  <span className="truncate">
                                    {originBadge.triageRunId}
                                  </span>
                                  <ExternalLink className="h-2.5 w-2.5 shrink-0" />
                                </button>
                              )}
                            </div>
                          ) : (
                            <span
                              className={cn(
                                "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                                triggerMeta.style.badge
                              )}
                            >
                              {triggerMeta.badgeLabel}
                            </span>
                          )}
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 text-right font-mono text-muted-foreground">
                          {formatDurationMs(item.elapsed_ms ?? item.duration_ms)}
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 text-right">
                          <span
                            className={cn(
                              "inline-flex items-center gap-1.5 rounded-md px-2 py-0.5 font-mono text-[11px] font-semibold",
                              outcomeMeta.style.badge
                            )}
                          >
                            {outcomeMeta.isRunning && (
                              <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-blue-400" />
                            )}
                            {outcomeMeta.label}
                          </span>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            {/* Mobile Card List (< 768px) */}
            <div className="divide-y divide-border md:hidden">
              {items.map((item) => {
                const nodeInfo = nodesMap[item.node_id];
                const nodeName = nodeInfo?.name || item.node_id;
                const capsule = getNodeColorCapsule(
                  undefined,
                  item.node_id,
                  nodeInfo?.status
                );
                const riskMeta = getRiskMeta(item.risk_level);
                const triggerMeta = getTriggerMeta(item.trigger_type);
                const originBadge = getAuditOriginBadgeMeta(item);
                const outcomeMeta = getExecutionOutcomeMeta(item);
                const cmdSummary =
                  item.final_command || item.original_command || "";
                const preview = buildAuditListCommandPreview(cmdSummary);
                const modified = isCommandModified(item);

                return (
                  <div
                    key={item.id}
                    data-testid={`audit-card-${item.id}`}
                    className="min-w-0 max-w-full space-y-2.5 overflow-hidden p-3.5"
                  >
                    <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                      <span
                        className={cn(
                          "inline-flex min-w-0 max-w-full items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-medium",
                          capsule.pill
                        )}
                      >
                        <span
                          className={cn(
                            "h-2 w-2 shrink-0 rounded-full",
                            capsule.dot
                          )}
                        />
                        <span className="max-w-[160px] truncate">
                          {nodeName}
                        </span>
                      </span>

                      <span
                        className={cn(
                          "inline-flex shrink-0 items-center gap-1 rounded-md px-2 py-0.5 font-mono text-xs font-semibold",
                          outcomeMeta.style.badge
                        )}
                      >
                        {outcomeMeta.label}
                      </span>
                    </div>

                    {/* Controlled wrapped command preview on mobile; tap to open full snapshot drawer */}
                    <button
                      type="button"
                      onClick={() => handleOpenSnapshot(item)}
                      data-testid={`audit-card-cmd-${item.id}`}
                      aria-label="点击查看完整命令与执行快照"
                      className="block w-full min-w-0 max-w-full overflow-hidden rounded-lg border border-slate-800 bg-slate-950 px-3 py-2 text-left font-mono text-xs text-slate-100 transition-colors hover:border-slate-700"
                    >
                      <code className="line-clamp-3 whitespace-pre-wrap break-words font-mono text-xs leading-relaxed text-slate-100 [overflow-wrap:anywhere]">
                        {preview.isEmpty ? "(空命令)" : preview.text}
                      </code>
                      {preview.isMultiline && (
                        <div className="mt-1.5 flex items-center justify-between border-t border-slate-800/80 pt-1 text-[10px] text-slate-400">
                          <span>多行脚本 · 共 {preview.lineCount} 行</span>
                          <span className="text-blue-400">查看完整命令</span>
                        </div>
                      )}
                    </button>

                    <div className="flex flex-wrap items-center gap-1.5">
                      <span
                        className={cn(
                          "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                          riskMeta.style.badge
                        )}
                      >
                        {riskMeta.shortLabel}
                      </span>
                      {originBadge ? (
                        <span
                          className={cn(
                            "inline-flex items-center rounded px-2 py-0.5 text-[11px] font-medium",
                            originBadge.style.badge
                          )}
                        >
                          {originBadge.label}
                        </span>
                      ) : (
                        <span
                          className={cn(
                            "inline-flex items-center rounded px-2 py-0.5 text-[11px] font-medium",
                            triggerMeta.style.badge
                          )}
                        >
                          {triggerMeta.badgeLabel}
                        </span>
                      )}
                      {originBadge?.actorLabel && (
                        <span className="inline-flex items-center rounded border border-border bg-muted/40 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                          {originBadge.actorLabel}
                        </span>
                      )}
                      {originBadge?.triageRunId && (
                        <button
                          type="button"
                          onClick={() =>
                            handleOpenTriageRun(originBadge.triageRunId!)
                          }
                          data-testid={`audit-card-triage-link-${item.id}`}
                          className="inline-flex min-h-[44px] items-center gap-1 rounded border border-primary/40 bg-primary/10 px-2.5 py-1 font-mono text-[11px] font-medium text-primary dark:text-blue-300 md:min-h-0 md:px-1.5 md:py-0.5 md:text-[10px]"
                        >
                          <span>{originBadge.triageRunId}</span>
                          <ExternalLink className="h-2.5 w-2.5 shrink-0" />
                        </button>
                      )}
                      {modified && (
                        <span className="inline-flex items-center gap-1 rounded border border-amber-500/35 bg-amber-500/15 px-1.5 py-0.5 text-[11px] font-medium text-amber-600 dark:text-amber-400">
                          <GitCompareArrows className="h-3 w-3" />
                          含 Diff
                        </span>
                      )}
                    </div>

                    <div className="flex items-center justify-between gap-2 pt-1 text-xs text-muted-foreground">
                      <div className="flex items-center gap-3 font-mono">
                        <span>{formatAuditShortTime(item.created_at)}</span>
                        <span>
                          {formatDurationMs(item.elapsed_ms ?? item.duration_ms)}
                        </span>
                      </div>

                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => handleOpenSnapshot(item)}
                        className="min-h-[44px] px-3.5 text-xs"
                      >
                        查看快照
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
                  条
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
              data-testid="audit-prev-page"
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
              data-testid="audit-next-page"
              className="min-h-[44px] flex-1 gap-1 sm:flex-initial md:min-h-[34px]"
            >
              <span>下一页</span>
              <ChevronRight className="h-4 w-4" />
            </Button>
          </div>
        </div>
      </section>
        </>
      )}

      {/* Triage Run Detail Slide-Over Drawer (z-40, below ExecutionSnapshotDrawer z-50) */}
      <TriageRunDrawer
        triageId={activeTab === "triage" ? targetTriageRunId : null}
        initialRun={selectedTriageRun}
        nodesMap={nodesMap}
        isChildDrawerOpen={Boolean(selectedItem)}
        onClose={handleCloseTriageDrawer}
        onOpenExecutionSnapshot={(exec) => handleOpenSnapshot(exec)}
        onRunMutated={() => setRefreshTick((t) => t + 1)}
      />

      {/* Execution Snapshot Slide-Over Drawer (z-50, shared across Commands, External Approvals, and Triage) */}
      <ExecutionSnapshotDrawer
        executionId={selectedItem?.id ?? null}
        initialItem={selectedItem}
        nodesMap={nodesMap}
        onClose={handleCloseSnapshot}
        onNavigateToTriageRun={(runId) => handleOpenTriageRun(runId)}
      />
    </div>
  );
}

export default AuditPage;
