import { useCallback, useEffect, useState } from "react";
import {
  ArrowRight,
  Check,
  ChevronLeft,
  ChevronRight,
  Clock,
  Copy,
  FileSearch,
  Filter,
  Loader2,
  Package,
  Radio,
  RefreshCw,
  RotateCcw,
  Search,
  Server,
  ShieldAlert,
  Terminal,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type AgentUpgradeDTO,
  type AgentUpgradeStatus,
  type ListUpgradesQuery,
  type NodeDTO,
} from "@/lib/api";
import { getNodeColorCapsule, SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { copyToClipboard } from "@/pages/nodes/nodesApi";
import {
  formatBytes,
  formatVersionDisplay,
} from "@/pages/nodes/versionCompare";
import {
  formatStageHistoryDetail,
  formatStageHistoryLabel,
  formatUpgradeDuration,
  formatUpgradeErrorDiagnosis,
  getUpgradeStageMeta,
  MANUAL_BAK_ROLLBACK_COMMAND,
} from "@/pages/nodes/upgradeHelpers";
import {
  formatAuditShortTime,
  formatAuditTimestamp,
  resolveTimeRangeBounds,
  TIME_RANGE_OPTIONS,
  type TimeRangePreset,
} from "./auditUtils";

const PAGE_SIZE = 20;

const UPGRADE_STATUS_OPTIONS: Array<{
  value: AgentUpgradeStatus | "";
  label: string;
}> = [
  { value: "", label: "全部状态" },
  { value: "succeeded", label: "升级成功 (succeeded)" },
  { value: "failed", label: "升级失败 (failed)" },
  { value: "rolled_back", label: "已自动回滚 (rolled_back)" },
  { value: "timeout", label: "验证超时 (timeout)" },
  { value: "canceled", label: "已取消 (canceled)" },
  { value: "canceling", label: "正在取消 (canceling)" },
  { value: "pending", label: "等待派发 (pending)" },
  { value: "dispatched", label: "已下发 (dispatched)" },
  { value: "downloading", label: "下载中 (downloading)" },
  { value: "verifying", label: "验签预检中 (verifying)" },
  { value: "applying", label: "切换中 (applying)" },
  { value: "restarting", label: "重启恢复中 (restarting)" },
];

interface UpgradeAuditTabProps {
  nodes: NodeDTO[];
  nodesMap: Record<string, NodeDTO>;
  refreshToken: number;
}

export function UpgradeAuditTab({
  nodes,
  nodesMap,
  refreshToken,
}: UpgradeAuditTabProps) {
  const upgradeEventSeq = useSSEStore((s) => s.upgradeEventSeq);

  // Filters
  const [timePreset, setTimePreset] = useState<TimeRangePreset>("all");
  const [customFrom, setCustomFrom] = useState("");
  const [customTo, setCustomTo] = useState("");
  const [nodeId, setNodeId] = useState("");
  const [statusFilter, setStatusFilter] = useState<AgentUpgradeStatus | "">("");
  const [searchInput, setSearchInput] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [page, setPage] = useState(0);

  // Data
  const [items, setItems] = useState<AgentUpgradeDTO[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [localRefreshTick, setLocalRefreshTick] = useState(0);

  // Detail slide-over drawer
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [selectedDetail, setSelectedDetail] = useState<AgentUpgradeDTO | null>(
    null
  );
  const [detailLoading, setDetailLoading] = useState(false);
  const [copiedSha, setCopiedSha] = useState(false);
  const [copiedBak, setCopiedBak] = useState(false);

  // Debounce keyword/version search
  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedQuery(searchInput.trim());
      setPage(0);
    }, 300);
    return () => window.clearTimeout(timer);
  }, [searchInput]);

  const hasActiveFilters = Boolean(
    timePreset !== "all" || nodeId || statusFilter || debouncedQuery
  );

  // Fetch paginated upgrade audit records
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError(null);

    const bounds = resolveTimeRangeBounds(timePreset, customFrom, customTo);
    const query: ListUpgradesQuery = {
      node_id: nodeId || undefined,
      status: statusFilter || undefined,
      q: debouncedQuery || undefined,
      from: bounds.from,
      to: bounds.to,
      limit: PAGE_SIZE,
      offset: page * PAGE_SIZE,
    };

    api.upgrades
      .list(query, controller.signal)
      .then((res) => {
        if (controller.signal.aborted) return;
        setItems(res.upgrades ?? []);
        setTotal(res.total ?? 0);
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setError(
          err instanceof APIError
            ? err.message
            : "加载 Agent 升级审计记录失败"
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
    nodeId,
    statusFilter,
    debouncedQuery,
    page,
    refreshToken,
    localRefreshTick,
    upgradeEventSeq,
  ]);

  // Load fresh detail when drawer opens
  useEffect(() => {
    if (!selectedId) {
      setSelectedDetail(null);
      return undefined;
    }
    const controller = new AbortController();
    setDetailLoading(true);
    setCopiedSha(false);
    setCopiedBak(false);

    api.upgrades
      .get(selectedId, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setSelectedDetail(res);
        }
      })
      .catch(() => {
        // Keep initial row detail if fetch fails
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setDetailLoading(false);
        }
      });

    return () => controller.abort();
  }, [selectedId, upgradeEventSeq]);

  // ESC closes detail drawer
  useEffect(() => {
    if (!selectedId) return undefined;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setSelectedId(null);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [selectedId]);

  const handleResetFilters = useCallback(() => {
    setTimePreset("all");
    setCustomFrom("");
    setCustomTo("");
    setNodeId("");
    setStatusFilter("");
    setSearchInput("");
    setDebouncedQuery("");
    setPage(0);
  }, []);

  const openDetail = (item: AgentUpgradeDTO) => {
    setSelectedId(item.id);
    setSelectedDetail(item);
  };

  const hasNextPage = (page + 1) * PAGE_SIZE < total;
  const rangeStart = items.length === 0 ? 0 : page * PAGE_SIZE + 1;
  const rangeEnd = page * PAGE_SIZE + items.length;

  return (
    <div data-testid="upgrade-audit-tab" className="flex flex-col gap-5">
      {/* Multi-Dimensional Filter Bar */}
      <section
        aria-label="Agent 升级审计筛选栏"
        className="space-y-3 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:p-4"
      >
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
                  data-testid={`upgrade-audit-time-${opt.value}`}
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

          <div className="flex items-center gap-2">
            <div className="relative flex w-full items-center lg:w-72">
              <Search
                className="pointer-events-none absolute left-3 h-4 w-4 text-muted-foreground"
                aria-hidden="true"
              />
              <input
                type="search"
                value={searchInput}
                onChange={(e) => setSearchInput(e.target.value)}
                placeholder="检索节点名 / 版本 / 错误码 / 任务ID..."
                aria-label="检索升级审计关键词"
                data-testid="upgrade-audit-search-input"
                className="h-11 w-full rounded-lg border border-input bg-background pl-9 pr-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
              />
            </div>

            {hasActiveFilters && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={handleResetFilters}
                data-testid="upgrade-audit-reset-btn"
                className="min-h-[44px] shrink-0 gap-1 md:min-h-[36px]"
              >
                <RotateCcw className="h-3.5 w-3.5" />
                <span className="hidden sm:inline">重置</span>
              </Button>
            )}
          </div>
        </div>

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
                className="h-11 rounded-md border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
              />
            </label>
          </div>
        )}

        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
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
              aria-label="按目标节点筛选升级记录"
              data-testid="upgrade-audit-filter-node"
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
              升级状态
            </span>
            <select
              value={statusFilter}
              onChange={(e) => {
                setStatusFilter(e.target.value as AgentUpgradeStatus | "");
                setPage(0);
              }}
              aria-label="按升级状态筛选"
              data-testid="upgrade-audit-filter-status"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              {UPGRADE_STATUS_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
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
            onClick={() => setLocalRefreshTick((t) => t + 1)}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            <RefreshCw className="h-3.5 w-3.5" />
            <span>重试</span>
          </Button>
        </div>
      )}

      {/* Main List Card */}
      <section className="overflow-hidden rounded-xl border border-border bg-card shadow-sm">
        {loading && items.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-3 py-16 text-sm text-muted-foreground">
            <Loader2 className="h-6 w-6 animate-spin text-primary" />
            <span>正在加载 Agent 升级审计记录...</span>
          </div>
        ) : items.length === 0 ? (
          <div className="flex flex-col items-center justify-center gap-3 px-4 py-16 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-muted/40 text-muted-foreground">
              <FileSearch className="h-6 w-6" />
            </div>
            <div>
              <p className="text-sm font-medium text-foreground">
                暂无匹配的 Agent 升级审计记录
              </p>
              <p className="mt-1 text-xs text-muted-foreground">
                {hasActiveFilters
                  ? "请尝试调整时间范围、节点、状态或搜索关键词"
                  : "从节点资产页发起单节点或批量远程升级后，完整阶段时间轴与验签摘要将记录于此"}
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
              <table className="w-full min-w-[880px] border-collapse text-left text-xs">
                <thead>
                  <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                    <th className="whitespace-nowrap px-3.5 py-3">时间</th>
                    <th className="whitespace-nowrap px-3 py-3">目标节点</th>
                    <th className="whitespace-nowrap px-3 py-3">版本变更</th>
                    <th className="whitespace-nowrap px-3 py-3">平台 / 架构</th>
                    <th className="whitespace-nowrap px-3 py-3">状态</th>
                    <th className="whitespace-nowrap px-3 py-3 text-right">
                      耗时
                    </th>
                    <th className="whitespace-nowrap px-3.5 py-3 text-right">
                      发起来源
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border/70">
                  {items.map((item) => {
                    const liveNode = item.node_id
                      ? nodesMap[item.node_id]
                      : undefined;
                    const displayName =
                      liveNode?.name ||
                      item.node_name_snapshot ||
                      item.node_id ||
                      "已删除节点";
                    const isDeletedNode = Boolean(!liveNode && !item.node_id);
                    const capsule = getNodeColorCapsule(
                      undefined,
                      item.node_id || item.node_name_snapshot || item.id,
                      liveNode?.status
                    );
                    const stageMeta = getUpgradeStageMeta(
                      item.status,
                      item.progress_pct
                    );
                    const toneStyle = SEMANTIC_STYLES[stageMeta.tone];

                    return (
                      <tr
                        key={item.id}
                        tabIndex={0}
                        onClick={() => openDetail(item)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            openDetail(item);
                          }
                        }}
                        data-testid={`upgrade-audit-row-${item.id}`}
                        className="cursor-pointer align-middle transition-colors hover:bg-accent/50 focus-visible:bg-accent/60 focus-visible:outline-none"
                      >
                        <td
                          className="whitespace-nowrap px-3.5 py-3 font-mono text-muted-foreground"
                          title={formatAuditTimestamp(item.created_at)}
                        >
                          {formatAuditShortTime(item.created_at)}
                        </td>

                        <td className="px-3 py-3">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span
                              title={displayName}
                              className={cn(
                                "inline-flex max-w-[180px] items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                                isDeletedNode
                                  ? SEMANTIC_STYLES.slate.badge
                                  : capsule.pill
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 shrink-0 rounded-full",
                                  isDeletedNode
                                    ? SEMANTIC_STYLES.slate.dot
                                    : capsule.dot
                                )}
                              />
                              <span className="truncate">{displayName}</span>
                            </span>
                            {isDeletedNode && (
                              <span className="rounded border border-border bg-muted px-1 py-0.5 text-[10px] text-muted-foreground">
                                已删除
                              </span>
                            )}
                            {item.is_relay && (
                              <span className="inline-flex items-center gap-0.5 rounded bg-blue-500/10 px-1.5 py-0.5 text-[10px] font-medium text-blue-600 dark:text-blue-300">
                                <Radio className="h-2.5 w-2.5" />
                                Relay
                              </span>
                            )}
                          </div>
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 font-mono">
                          <div className="inline-flex items-center gap-1.5 text-foreground">
                            <span className="text-muted-foreground">
                              {formatVersionDisplay(item.from_version)}
                            </span>
                            <ArrowRight className="h-3 w-3 text-muted-foreground" />
                            <span className="font-semibold">
                              {formatVersionDisplay(item.target_version)}
                            </span>
                            {item.allow_downgrade && (
                              <span className="rounded border border-amber-500/40 bg-amber-500/10 px-1 py-0.5 text-[10px] text-amber-700 dark:text-amber-300">
                                降级
                              </span>
                            )}
                          </div>
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 font-mono text-muted-foreground">
                          {item.target_os}/{item.target_arch}
                        </td>

                        <td className="whitespace-nowrap px-3 py-3">
                          <div className="flex flex-col items-start gap-0.5">
                            <span
                              className={cn(
                                "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium",
                                toneStyle.badge
                              )}
                            >
                              {stageMeta.pulsing && (
                                <span
                                  className={cn(
                                    "h-1.5 w-1.5 animate-pulse rounded-full",
                                    toneStyle.dot
                                  )}
                                />
                              )}
                              <span>{stageMeta.label}</span>
                            </span>
                            {item.error_code && (
                              <span className="font-mono text-[10px] text-muted-foreground">
                                {item.error_code}
                              </span>
                            )}
                          </div>
                        </td>

                        <td className="whitespace-nowrap px-3 py-3 text-right font-mono text-muted-foreground">
                          {formatUpgradeDuration(
                            item.started_at,
                            item.finished_at,
                            item.created_at
                          )}
                        </td>

                        <td className="whitespace-nowrap px-3.5 py-3 text-right font-mono text-[11px] text-muted-foreground">
                          <div>
                            {item.initiated_by || "admin"}
                            {item.batch_id ? ` · Wave ${item.wave}` : ""}
                          </div>
                          {item.client_ip && (
                            <div className="text-[10px] opacity-80">
                              {item.client_ip}
                            </div>
                          )}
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
                const liveNode = item.node_id
                  ? nodesMap[item.node_id]
                  : undefined;
                const displayName =
                  liveNode?.name ||
                  item.node_name_snapshot ||
                  item.node_id ||
                  "已删除节点";
                const capsule = getNodeColorCapsule(
                  undefined,
                  item.node_id || item.node_name_snapshot || item.id,
                  liveNode?.status
                );
                const stageMeta = getUpgradeStageMeta(
                  item.status,
                  item.progress_pct
                );
                const toneStyle = SEMANTIC_STYLES[stageMeta.tone];

                return (
                  <div
                    key={item.id}
                    data-testid={`upgrade-audit-card-${item.id}`}
                    className="space-y-2.5 p-3.5"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span
                        className={cn(
                          "inline-flex max-w-[65%] items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-medium",
                          !liveNode && !item.node_id
                            ? SEMANTIC_STYLES.slate.badge
                            : capsule.pill
                        )}
                      >
                        <span
                          className={cn(
                            "h-2 w-2 shrink-0 rounded-full",
                            !liveNode && !item.node_id
                              ? SEMANTIC_STYLES.slate.dot
                              : capsule.dot
                          )}
                        />
                        <span className="truncate">{displayName}</span>
                      </span>

                      <span
                        className={cn(
                          "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                          toneStyle.badge
                        )}
                      >
                        {stageMeta.label}
                      </span>
                    </div>

                    <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border/70 bg-muted/25 px-2.5 py-2 font-mono text-xs">
                      <span className="inline-flex items-center gap-1.5 text-foreground">
                        <span className="text-muted-foreground">
                          {formatVersionDisplay(item.from_version)}
                        </span>
                        <ArrowRight className="h-3 w-3 text-muted-foreground" />
                        <span className="font-semibold">
                          {formatVersionDisplay(item.target_version)}
                        </span>
                      </span>
                      <span className="text-[11px] text-muted-foreground">
                        {item.target_os}/{item.target_arch}
                      </span>
                    </div>

                    <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
                      <div className="flex flex-wrap items-center gap-2 font-mono text-[11px]">
                        <span>{formatAuditShortTime(item.created_at)}</span>
                        <span>
                          {formatUpgradeDuration(
                            item.started_at,
                            item.finished_at,
                            item.created_at
                          )}
                        </span>
                      </div>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => openDetail(item)}
                        className="min-h-[44px] px-3.5 text-xs"
                      >
                        查看时间轴
                      </Button>
                    </div>
                  </div>
                );
              })}
            </div>
          </>
        )}

        {/* Pagination Footer */}
        {items.length > 0 && (
          <div className="flex flex-col items-center justify-between gap-2.5 border-t border-border bg-muted/20 px-4 py-3 text-xs text-muted-foreground sm:flex-row">
            <div className="font-mono">
              显示第 {rangeStart} – {rangeEnd} 条 · 共 {total} 条（第 {page + 1}{" "}
              页）
            </div>
            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={page === 0 || loading}
                onClick={() => setPage((p) => Math.max(0, p - 1))}
                className="min-h-[44px] gap-1 md:min-h-[32px]"
              >
                <ChevronLeft className="h-3.5 w-3.5" />
                <span>上一页</span>
              </Button>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={!hasNextPage || loading}
                onClick={() => setPage((p) => p + 1)}
                className="min-h-[44px] gap-1 md:min-h-[32px]"
              >
                <span>下一页</span>
                <ChevronRight className="h-3.5 w-3.5" />
              </Button>
            </div>
          </div>
        )}
      </section>

      {/* Upgrade Audit Detail Slide-Over Drawer */}
      {selectedId && selectedDetail && (
        <div
          className="fixed inset-0 z-50 flex justify-end"
          role="dialog"
          aria-modal="true"
          aria-label={`升级任务详情: ${selectedDetail.id}`}
          data-testid="upgrade-audit-detail-drawer"
        >
          <div
            className="fixed inset-0 bg-slate-950/65 backdrop-blur-[2px]"
            onClick={() => setSelectedId(null)}
          />

          <aside className="relative z-10 flex h-full w-full max-w-full flex-col border-l border-border bg-card shadow-2xl md:w-[560px]">
            {/* Drawer Header */}
            <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  <Package className="h-4 w-4 shrink-0 text-primary" />
                  <h2 className="truncate font-mono text-sm font-bold text-foreground sm:text-base">
                    {selectedDetail.node_name_snapshot ||
                      selectedDetail.node_id ||
                      "已删除节点"}
                  </h2>
                  {(() => {
                    const m = getUpgradeStageMeta(
                      selectedDetail.status,
                      selectedDetail.progress_pct
                    );
                    return (
                      <span
                        className={cn(
                          "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
                          SEMANTIC_STYLES[m.tone].badge
                        )}
                      >
                        {m.label}
                      </span>
                    );
                  })()}
                </div>
                <div className="mt-1 flex flex-wrap items-center gap-2 font-mono text-[11px] text-muted-foreground">
                  <span>{selectedDetail.id}</span>
                  {selectedDetail.batch_id && (
                    <>
                      <span>·</span>
                      <span>
                        批次 {selectedDetail.batch_id} (Wave {selectedDetail.wave})
                      </span>
                    </>
                  )}
                </div>
              </div>
              <button
                type="button"
                onClick={() => setSelectedId(null)}
                aria-label="关闭升级审计详情抽屉"
                className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground sm:min-h-[32px] sm:min-w-[32px]"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {/* Drawer Body */}
            <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-4 sm:p-5">
              {/* Metadata Grid */}
              <div className="rounded-xl border border-border bg-background/60 p-3.5">
                <div className="mb-2.5 flex items-center justify-between">
                  <span className="text-xs font-semibold text-foreground">
                    升级任务元数据
                  </span>
                  {detailLoading && (
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-muted-foreground" />
                  )}
                </div>
                <dl className="grid grid-cols-1 gap-x-4 gap-y-2.5 text-xs sm:grid-cols-2">
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      版本变更
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {formatVersionDisplay(selectedDetail.from_version)} →{" "}
                      {formatVersionDisplay(selectedDetail.target_version)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      目标平台与包大小
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {selectedDetail.target_os}/{selectedDetail.target_arch} ·{" "}
                      {formatBytes(selectedDetail.file_size)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      策略与标记
                    </dt>
                    <dd className="mt-0.5 flex flex-wrap items-center gap-1.5 font-mono text-[11px] text-foreground">
                      <span>busy={selectedDetail.busy_policy}</span>
                      {selectedDetail.allow_downgrade && (
                        <span className="rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] text-amber-700 dark:text-amber-300">
                          允许降级
                        </span>
                      )}
                      {selectedDetail.is_relay && (
                        <span className="rounded border border-blue-500/40 bg-blue-500/10 px-1.5 py-0.5 text-[10px] text-blue-700 dark:text-blue-300">
                          Relay 中继
                        </span>
                      )}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      操作人与来源 IP
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {selectedDetail.initiated_by || "admin"}
                      {selectedDetail.client_ip
                        ? ` (${selectedDetail.client_ip})`
                        : ""}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      创建时间 / 耗时
                    </dt>
                    <dd className="mt-0.5 font-mono text-[11px] text-foreground">
                      {formatAuditTimestamp(selectedDetail.created_at)} ·{" "}
                      {formatUpgradeDuration(
                        selectedDetail.started_at,
                        selectedDetail.finished_at,
                        selectedDetail.created_at
                      )}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      完成时间
                    </dt>
                    <dd className="mt-0.5 font-mono text-[11px] text-foreground">
                      {formatAuditTimestamp(selectedDetail.finished_at)}
                    </dd>
                  </div>
                </dl>

                {/* Target SHA-256 */}
                <div className="mt-3 border-t border-border/70 pt-2.5">
                  <div className="flex items-center justify-between gap-2 text-[11px] text-muted-foreground">
                    <span>目标二进制 SHA-256</span>
                    <button
                      type="button"
                      onClick={() => {
                        void copyToClipboard(selectedDetail.target_sha256).then(
                          (ok) => {
                            if (ok) {
                              setCopiedSha(true);
                              window.setTimeout(() => setCopiedSha(false), 1800);
                            }
                          }
                        );
                      }}
                      className="inline-flex items-center gap-1 text-primary hover:underline"
                    >
                      {copiedSha ? (
                        <Check className="h-3 w-3 text-emerald-500" />
                      ) : (
                        <Copy className="h-3 w-3" />
                      )}
                      <span>{copiedSha ? "已复制" : "复制摘要"}</span>
                    </button>
                  </div>
                  <div className="mt-1 overflow-x-auto rounded-md border border-border bg-muted/50 px-2.5 py-1.5 font-mono text-[11px] text-foreground">
                    {selectedDetail.target_sha256}
                  </div>
                </div>
              </div>

              {/* Error Details & Manual Recovery Guidance */}
              {(selectedDetail.status === "failed" ||
                selectedDetail.status === "rolled_back" ||
                selectedDetail.status === "timeout" ||
                selectedDetail.error_code) && (() => {
                const diag = formatUpgradeErrorDiagnosis(
                  selectedDetail.error_code,
                  selectedDetail.error_message
                );
                const isAmber = selectedDetail.status === "rolled_back";
                return (
                  <div
                    className={cn(
                      "space-y-2 rounded-xl border p-3.5 text-xs",
                      isAmber
                        ? "border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-200"
                        : "border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                    )}
                  >
                    <div className="flex items-center gap-1.5 font-semibold">
                      <ShieldAlert className="h-4 w-4 shrink-0" />
                      <span>
                        错误诊断
                        {selectedDetail.error_code
                          ? ` (${selectedDetail.error_code})`
                          : ""}
                      </span>
                    </div>
                    <p className="leading-relaxed">{diag.title}</p>
                    {diag.detail && (
                      <p className="break-all font-mono text-[11px] opacity-90">
                        {diag.detail}
                      </p>
                    )}

                    {(selectedDetail.status === "timeout" ||
                      diag.showBakRollback) && (
                      <div className="space-y-1.5 pt-1">
                        <div className="flex items-center justify-between gap-2 text-[11px] font-medium">
                          <span className="inline-flex items-center gap-1">
                            <Terminal className="h-3.5 w-3.5" />
                            <span>手动 .bak 紧急回滚命令</span>
                          </span>
                          <button
                            type="button"
                            onClick={() => {
                              void copyToClipboard(
                                MANUAL_BAK_ROLLBACK_COMMAND
                              ).then((ok) => {
                                if (ok) {
                                  setCopiedBak(true);
                                  window.setTimeout(
                                    () => setCopiedBak(false),
                                    1800
                                  );
                                }
                              });
                            }}
                            className="inline-flex min-h-[32px] items-center gap-1 rounded border border-current/30 bg-background/60 px-2 py-0.5 text-[11px] hover:bg-background"
                          >
                            {copiedBak ? (
                              <Check className="h-3 w-3 text-emerald-500" />
                            ) : (
                              <Copy className="h-3 w-3" />
                            )}
                            <span>{copiedBak ? "已复制" : "一键复制"}</span>
                          </button>
                        </div>
                        <div className="overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                          <pre className="whitespace-pre font-mono text-[11px]">
                            <code>{MANUAL_BAK_ROLLBACK_COMMAND}</code>
                          </pre>
                        </div>
                      </div>
                    )}
                  </div>
                );
              })()}

              {/* Stage History Timeline */}
              <div className="rounded-xl border border-border bg-background/60 p-3.5">
                <h3 className="mb-3 text-xs font-semibold text-foreground">
                  状态流转时间轴（stage_history）
                </h3>

                {(selectedDetail.stage_history ?? []).length === 0 ? (
                  <p className="text-xs text-muted-foreground">暂无阶段记录</p>
                ) : (
                  <ol
                    data-testid="upgrade-stage-timeline"
                    className="relative space-y-3 border-l border-border pl-4"
                  >
                    {selectedDetail.stage_history.map((entry, idx) => {
                      const entryMeta = getUpgradeStageMeta(entry.stage);
                      const toneStyle = SEMANTIC_STYLES[entryMeta.tone];
                      const formattedDetail = formatStageHistoryDetail(
                        entry.detail
                      );
                      const tsIso =
                        entry.ts_ms > 0
                          ? new Date(entry.ts_ms).toISOString()
                          : undefined;
                      return (
                        <li key={`${entry.stage}-${entry.ts_ms}-${idx}`} className="relative">
                          <span
                            className={cn(
                              "absolute -left-[21px] top-1.5 h-2.5 w-2.5 rounded-full ring-2 ring-card",
                              toneStyle.dot
                            )}
                          />
                          <div className="flex flex-wrap items-center justify-between gap-1.5">
                            <span className="text-xs font-semibold text-foreground">
                              {formatStageHistoryLabel(entry.stage)}
                            </span>
                            <span className="font-mono text-[10px] text-muted-foreground">
                              {formatAuditTimestamp(tsIso)}
                            </span>
                          </div>
                          {formattedDetail && (
                            <p className="mt-0.5 break-words font-mono text-[11px] leading-relaxed text-muted-foreground">
                              {formattedDetail}
                            </p>
                          )}
                        </li>
                      );
                    })}
                  </ol>
                )}
              </div>
            </div>
          </aside>
        </div>
      )}
    </div>
  );
}
