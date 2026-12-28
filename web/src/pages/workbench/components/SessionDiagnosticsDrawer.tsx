import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  Activity,
  ArrowRight,
  BarChart3,
  Bot,
  Check,
  Clock,
  Copy,
  ExternalLink,
  GitBranch,
  GitFork,
  Info,
  Layers,
  Loader2,
  RefreshCw,
  Shield,
  Terminal,
  Timer,
  X,
  XCircle,
} from "lucide-react";
import {
  APIError,
  type CommandExecutionDTO,
  type NodeDTO,
  type SessionDiagnosticsResponse,
} from "@/lib/api";
import {
  getNodeColorCapsule,
  getRiskMeta,
  SEMANTIC_STYLES,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  copyToClipboard,
  formatAuditTimestamp,
  formatDurationMs,
  getExecutionOutcomeMeta,
} from "@/pages/audit/auditUtils";
import {
  createLatestRequestGuard,
  formatCompactTokens,
  getTriageOriginMeta,
  getTriageStatusMeta,
} from "@/pages/audit/triageHelpers";
import {
  computeExactCoverageRate,
  computeReasoningShare,
  formatExactCoverageBadge,
  formatExactTokenCount,
  formatUsageRatePct,
  getUsagePurposeMeta,
} from "@/pages/audit/tokenUsageHelpers";
import {
  buildDiagnosticsMarkdownReport,
  formatPercentRate,
  mountLatestRequestGuard,
  resolveDiagnosticsForSession,
  shouldApplyDiagnosticsSideEffect,
  slowCommandToExecutionDTO,
} from "@/pages/workbench/sessionForkHelpers";
import { formatFileSizeBytes } from "@/pages/workbench/imageUpload";

export interface SessionDiagnosticsDrawerProps {
  open: boolean;
  sessionId: string | null;
  sessionTitle?: string;
  nodesMap: Record<string, NodeDTO>;
  /**
   * Must be true whenever top-level ExecutionSnapshotDrawer (z-50) is open
   * on top of this drawer (z-40), so Escape #1 closes only the snapshot drawer
   * and Escape #2 closes this diagnostics drawer.
   */
  isChildDrawerOpen?: boolean;
  fetchDiagnostics: (
    sessionId: string,
    signal: AbortSignal
  ) => Promise<SessionDiagnosticsResponse>;
  onClose: () => void;
  onOpenExecutionSnapshot: (exec: CommandExecutionDTO) => void;
  onSelectSession: (sessionId: string) => void;
}

export const SessionDiagnosticsDrawer: React.FC<
  SessionDiagnosticsDrawerProps
> = ({
  open,
  sessionId,
  sessionTitle,
  nodesMap,
  isChildDrawerOpen = false,
  fetchDiagnostics,
  onClose,
  onOpenExecutionSnapshot,
  onSelectSession,
}) => {
  const navigate = useNavigate();
  const [rawDiag, setRawDiag] = useState<SessionDiagnosticsResponse | null>(
    null
  );
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [copiedReport, setCopiedReport] = useState(false);
  const [copyError, setCopyError] = useState<string | null>(null);

  const mountedRef = useRef(true);
  const detailGuardRef = useRef(createLatestRequestGuard());
  const latestPropsRef = useRef({ open, sessionId });
  const currentSessionIdRef = useRef<string | null>(sessionId);
  const isOpenRef = useRef<boolean>(open);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  latestPropsRef.current = { open, sessionId };
  currentSessionIdRef.current = sessionId;
  isOpenRef.current = open;

  const clearCopyTimer = useCallback(() => {
    if (copyTimerRef.current) {
      clearTimeout(copyTimerRef.current);
      copyTimerRef.current = null;
    }
  }, []);

  // StrictMode-safe mount/unmount guard lifecycle + timer cleanup:
  // each effect setup creates a fresh active guard and restores live refs,
  // while cleanup disposes only that setup's local guard instance.
  useEffect(
    () =>
      mountLatestRequestGuard(
        detailGuardRef,
        () => {
          mountedRef.current = true;
          isOpenRef.current = latestPropsRef.current.open;
          currentSessionIdRef.current = latestPropsRef.current.sessionId;
        },
        () => {
          mountedRef.current = false;
          isOpenRef.current = false;
          currentSessionIdRef.current = null;
          if (copyTimerRef.current) {
            clearTimeout(copyTimerRef.current);
            copyTimerRef.current = null;
          }
        }
      ),
    []
  );

  const loadDiagnostics = useCallback(
    async (targetSessionId: string) => {
      const guard = detailGuardRef.current;
      if (!mountedRef.current || guard.isDisposed()) return;
      const { seq, signal } = guard.start();
      setLoading(true);
      setError(null);

      try {
        const res = await fetchDiagnostics(targetSessionId, signal);
        if (
          mountedRef.current &&
          isOpenRef.current &&
          currentSessionIdRef.current === targetSessionId &&
          guard.isCurrent(seq, signal)
        ) {
          setRawDiag(res);
        }
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (
          mountedRef.current &&
          isOpenRef.current &&
          currentSessionIdRef.current === targetSessionId &&
          guard.isCurrent(seq, signal)
        ) {
          setError(
            err instanceof APIError ? err.message : "加载会话排障诊断数据失败"
          );
        }
      } finally {
        if (
          mountedRef.current &&
          !guard.isDisposed() &&
          guard.isCurrent(seq, signal)
        ) {
          setLoading(false);
        }
      }
    },
    [fetchDiagnostics]
  );

  // Immediately isolate/clear stale diagnostics on sessionId switch or close.
  useEffect(() => {
    clearCopyTimer();
    setCopiedReport(false);
    setCopyError(null);
    setError(null);

    if (!open || !sessionId) {
      detailGuardRef.current.cancelAll();
      setRawDiag(null);
      setLoading(false);
      return;
    }

    setRawDiag((prev) => (prev && prev.session_id === sessionId ? prev : null));
    void loadDiagnostics(sessionId);

    return () => {
      detailGuardRef.current.cancelAll();
    };
  }, [open, sessionId, loadDiagnostics, clearCopyTimer]);

  // Layered Escape key handling: do NOT close while z-50 ExecutionSnapshotDrawer is open.
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        if (isChildDrawerOpen) {
          return;
        }
        event.preventDefault();
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, isChildDrawerOpen, onClose]);

  const activeDiag = resolveDiagnosticsForSession(rawDiag, sessionId, open);

  const nodeNameById = useMemo(() => {
    const map: Record<string, string> = {};
    for (const [id, node] of Object.entries(nodesMap)) {
      if (node?.name) {
        map[id] = node.name;
      }
    }
    return map;
  }, [nodesMap]);

  const handleCopyReport = useCallback(async () => {
    if (!activeDiag || !sessionId) return;
    const targetSessionId = sessionId;
    const markdown = buildDiagnosticsMarkdownReport(activeDiag, {
      nodeNameById,
    });
    const ok = await copyToClipboard(markdown);

    if (
      !shouldApplyDiagnosticsSideEffect(
        mountedRef.current,
        isOpenRef.current,
        currentSessionIdRef.current,
        targetSessionId
      )
    ) {
      return;
    }

    clearCopyTimer();
    if (!ok) {
      setCopyError("无法访问剪贴板，请检查浏览器权限");
      copyTimerRef.current = setTimeout(() => {
        if (
          shouldApplyDiagnosticsSideEffect(
            mountedRef.current,
            isOpenRef.current,
            currentSessionIdRef.current,
            targetSessionId
          )
        ) {
          setCopyError(null);
        }
        copyTimerRef.current = null;
      }, 2400);
      return;
    }

    setCopyError(null);
    setCopiedReport(true);
    copyTimerRef.current = setTimeout(() => {
      if (
        shouldApplyDiagnosticsSideEffect(
          mountedRef.current,
          isOpenRef.current,
          currentSessionIdRef.current,
          targetSessionId
        )
      ) {
        setCopiedReport(false);
      }
      copyTimerRef.current = null;
    }, 2000);
  }, [activeDiag, clearCopyTimer, nodeNameById, sessionId]);

  if (!open) return null;

  const cc = activeDiag?.cache_and_context;
  const cmds = activeDiag?.commands;
  const subs = activeDiag?.subagents;
  const lineage = activeDiag?.lineage;
  const tokenUsage = activeDiag?.token_usage;
  const ledgerBacked = Boolean(tokenUsage?.ledger_backed);
  const ledgerCoverageRate = computeExactCoverageRate(tokenUsage);
  const ledgerReasoningShare = computeReasoningShare(
    tokenUsage?.output_tokens,
    tokenUsage?.reasoning_tokens
  );

  const cacheHitPct = cc
    ? Math.round(Math.min(1, Math.max(0, cc.cache_hit_rate)) * 100)
    : 0;
  const subagentHitPct = subs
    ? Math.round(Math.min(1, Math.max(0, subs.cache_hit_rate)) * 100)
    : 0;

  return (
    <div
      className="fixed inset-0 z-40 flex justify-end"
      role="dialog"
      aria-modal="true"
      aria-label="会话排障诊断抽屉"
      data-testid="session-diagnostics-drawer"
    >
      {/* Backdrop */}
      <div
        onClick={onClose}
        data-testid="diagnostics-drawer-backdrop"
        className="fixed inset-0 bg-slate-950/65 backdrop-blur-sm transition-opacity"
      />

      {/* Slide-Over Panel (z-40; sits underneath z-50 ExecutionSnapshotDrawer) */}
      <div className="relative z-10 flex h-full w-full min-w-0 max-w-full flex-col overflow-hidden border-l border-border bg-card text-foreground shadow-2xl md:w-[660px]">
        {/* Header */}
        <div className="flex min-w-0 flex-col gap-2.5 border-b border-border px-4 py-3.5 md:flex-row md:items-center md:justify-between md:px-5">
          <div className="flex min-w-0 items-start justify-between gap-2 md:flex-1">
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <Activity
                  className="h-4 w-4 shrink-0 text-primary"
                  aria-hidden="true"
                />
                <h2 className="truncate text-base font-semibold text-foreground">
                  会话排障诊断
                </h2>
                {loading && (
                  <Loader2
                    className="h-3.5 w-3.5 shrink-0 animate-spin text-muted-foreground"
                    aria-label="正在加载诊断数据"
                  />
                )}
              </div>
              <p className="mt-0.5 truncate text-xs text-muted-foreground">
                {activeDiag?.title || sessionTitle || sessionId || "未选择会话"}
              </p>
            </div>

            {/* Mobile Close Button (top-right row 1) */}
            <button
              type="button"
              onClick={onClose}
              aria-label="关闭诊断抽屉"
              data-testid="diagnostics-drawer-close-mobile"
              className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:hidden"
            >
              <X className="h-5 w-5" />
            </button>
          </div>

          {/* Header Actions: Copy Markdown Report + Refresh + Desktop Close */}
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={!activeDiag}
              onClick={() => void handleCopyReport()}
              data-testid="diagnostics-copy-report-btn"
              className={cn(
                "inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 rounded-lg border px-3 text-xs font-medium transition-colors disabled:cursor-not-allowed disabled:opacity-50 md:min-h-[34px] md:flex-initial",
                copiedReport
                  ? "border-emerald-500/50 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
                  : "border-border bg-background text-foreground hover:border-primary/50 hover:bg-accent"
              )}
            >
              {copiedReport ? (
                <>
                  <Check className="h-3.5 w-3.5 shrink-0" />
                  <span>已复制简报</span>
                </>
              ) : (
                <>
                  <Copy className="h-3.5 w-3.5 shrink-0" />
                  <span>复制复盘简报</span>
                </>
              )}
            </button>

            <button
              type="button"
              disabled={!sessionId || loading}
              onClick={() => sessionId && void loadDiagnostics(sessionId)}
              data-testid="diagnostics-refresh-btn"
              className="inline-flex min-h-[44px] items-center justify-center gap-1.5 rounded-lg border border-border bg-background px-3 text-xs font-medium text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50 md:min-h-[34px]"
            >
              <RefreshCw
                className={cn("h-3.5 w-3.5 shrink-0", loading && "animate-spin")}
              />
              <span>刷新</span>
            </button>

            <button
              type="button"
              onClick={onClose}
              aria-label="关闭诊断抽屉"
              data-testid="diagnostics-drawer-close"
              className="hidden min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:inline-flex md:min-h-[36px] md:min-w-[36px]"
            >
              <X className="h-5 w-5" />
            </button>
          </div>
        </div>

        {/* Body */}
        <div className="min-w-0 flex-1 space-y-5 overflow-y-auto overflow-x-hidden px-4 py-4 md:px-5">
          {copyError && (
            <div
              role="alert"
              className="flex min-w-0 items-center gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-200"
            >
              <XCircle className="h-4 w-4 shrink-0" />
              <span className="min-w-0 break-words">{copyError}</span>
            </div>
          )}

          {error && (
            <div
              role="alert"
              data-testid="diagnostics-error-banner"
              className="flex min-w-0 items-center justify-between gap-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
            >
              <div className="flex min-w-0 items-center gap-2">
                <XCircle className="h-4 w-4 shrink-0" />
                <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                  {error}
                </span>
              </div>
              {sessionId && (
                <button
                  type="button"
                  onClick={() => void loadDiagnostics(sessionId)}
                  className="inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-md border border-rose-500/40 bg-background px-2.5 text-xs font-medium text-rose-700 hover:bg-rose-500/10 dark:text-rose-300 md:min-h-[32px]"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>重试</span>
                </button>
              )}
            </div>
          )}

          {!sessionId ? (
            <div className="rounded-xl border border-dashed border-border p-8 text-center text-xs text-muted-foreground">
              请先选择或创建一个排障会话以查看诊断指标。
            </div>
          ) : loading && !activeDiag ? (
            <div
              data-testid="diagnostics-loading"
              className="flex flex-col items-center justify-center gap-2 py-12 text-xs text-muted-foreground"
            >
              <Loader2 className="h-5 w-5 animate-spin text-primary" />
              <span>正在聚合单快照只读诊断指标...</span>
            </div>
          ) : activeDiag && cc && cmds && subs && lineage ? (
            <>
              {/* Overview Strip */}
              <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 rounded-xl border border-border bg-background/60 px-3.5 py-2.5 text-xs text-muted-foreground">
                <span className="font-mono text-foreground">
                  {activeDiag.session_id}
                </span>
                <span>消息数：{activeDiag.message_count}</span>
                <span className="inline-flex items-center gap-1">
                  <Clock className="h-3.5 w-3.5 shrink-0" />
                  <span>更新于 {formatAuditTimestamp(activeDiag.updated_at)}</span>
                </span>
              </div>

              {/* Section 1: Context & Prompt Cache Efficiency */}
              <section
                aria-label="上下文与缓存效能"
                data-testid="diagnostics-section-cache"
                className="min-w-0 space-y-3 rounded-xl border border-border bg-background/60 p-4"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-foreground">
                    <Layers className="h-3.5 w-3.5 text-blue-600 dark:text-blue-400" />
                    <span>1. 上下文与缓存效能</span>
                  </h3>
                  {(cc.last_provider_type || cc.last_model_id) && (
                    <span className="max-w-full truncate rounded-md border border-border bg-muted/70 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
                      {[cc.last_provider_type, cc.last_model_id]
                        .filter(Boolean)
                        .join(" / ")}
                    </span>
                  )}
                </div>

                {/* Cache Hit Rate Progress Bar */}
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between text-xs">
                    <span className="text-muted-foreground">
                      主会话综合 Prompt 缓存命中率（{cc.cache_hit_requests}/
                      {cc.requests} 次请求命中）
                    </span>
                    <span className="font-mono font-semibold text-foreground">
                      {formatPercentRate(cc.cache_hit_rate)}
                    </span>
                  </div>
                  <div className="h-2 w-full overflow-hidden rounded-full bg-muted">
                    <div
                      className={cn(
                        "h-full rounded-full transition-all",
                        cacheHitPct >= 50
                          ? "bg-emerald-500"
                          : cacheHitPct > 0
                            ? "bg-blue-500"
                            : "bg-slate-400"
                      )}
                      style={{ width: `${cacheHitPct}%` }}
                    />
                  </div>
                </div>

                {/* Primary Session Token Grid */}
                <div className="grid grid-cols-2 gap-2 md:grid-cols-4">
                  <div className="rounded-lg border border-border/80 bg-card p-2.5">
                    <div className="text-[11px] text-muted-foreground">
                      总输入 Token
                    </div>
                    <div className="mt-0.5 font-mono text-sm font-semibold text-foreground">
                      {formatCompactTokens(cc.total_prompt_tokens)}
                    </div>
                  </div>
                  <div className="rounded-lg border border-border/80 bg-card p-2.5">
                    <div className="text-[11px] text-muted-foreground">
                      缓存读取
                    </div>
                    <div className="mt-0.5 font-mono text-sm font-semibold text-emerald-600 dark:text-emerald-400">
                      {formatCompactTokens(cc.total_cache_read_tokens)}
                    </div>
                  </div>
                  <div className="rounded-lg border border-border/80 bg-card p-2.5">
                    <div className="text-[11px] text-muted-foreground">
                      缓存写入
                    </div>
                    <div className="mt-0.5 font-mono text-sm font-semibold text-blue-600 dark:text-blue-400">
                      {formatCompactTokens(cc.total_cache_write_tokens)}
                    </div>
                  </div>
                  <div className="rounded-lg border border-border/80 bg-card p-2.5">
                    <div className="text-[11px] text-muted-foreground">
                      总输出 Token
                    </div>
                    <div className="mt-0.5 font-mono text-sm font-semibold text-foreground">
                      {formatCompactTokens(cc.total_output_tokens)}
                    </div>
                  </div>
                </div>

                {/* Capability & Context Badges */}
                <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
                  <span
                    className={cn(
                      "rounded-md px-2 py-0.5 font-medium",
                      cc.prompt_frozen
                        ? SEMANTIC_STYLES.emerald.badge
                        : SEMANTIC_STYLES.slate.badge
                    )}
                  >
                    {cc.prompt_frozen ? "L0 快照已冻结" : "L0 快照未冻结"}
                  </span>
                  <span
                    className={cn(
                      "rounded-md px-2 py-0.5 font-mono font-medium",
                      SEMANTIC_STYLES.blue.badge
                    )}
                  >
                    Affinity e{cc.affinity_epoch}
                  </span>
                  <span
                    className={cn(
                      "rounded-md px-2 py-0.5 font-medium",
                      cc.rollup_active
                        ? SEMANTIC_STYLES.amber.badge
                        : SEMANTIC_STYLES.slate.badge
                    )}
                  >
                    Rollup {cc.rollup_active ? `已归档 (${cc.rollup_count})` : "未触发"}
                  </span>
                  <span
                    className={cn(
                      "rounded-md px-2 py-0.5 font-medium",
                      cc.skills_tool_enabled
                        ? SEMANTIC_STYLES.emerald.badge
                        : SEMANTIC_STYLES.slate.badge
                    )}
                  >
                    Skills {cc.skills_tool_enabled ? "启用" : "关闭"}
                  </span>
                  <span
                    className={cn(
                      "rounded-md px-2 py-0.5 font-medium",
                      cc.subagent_tool_enabled
                        ? SEMANTIC_STYLES.emerald.badge
                        : SEMANTIC_STYLES.slate.badge
                    )}
                  >
                    Subagent {cc.subagent_tool_enabled ? "启用" : "关闭"}
                  </span>
                  <span
                    data-testid="diagnostics-log-inspect-badge"
                    className={cn(
                      "rounded-md px-2 py-0.5 font-medium",
                      cc.log_inspect_tool_enabled
                        ? SEMANTIC_STYLES.emerald.badge
                        : SEMANTIC_STYLES.slate.badge
                    )}
                  >
                    Log Inspect {cc.log_inspect_tool_enabled ? "启用" : "关闭"}
                  </span>
                    <span className="rounded-md border border-border bg-muted/60 px-2 py-0.5 font-mono text-muted-foreground">
                    已知节点 {cc.known_node_count}
                  </span>
                  <span
                    data-testid="diagnostics-last-context-tokens"
                    title="瞬时指标：最近一次请求发送给模型的上下文窗口占用量，区别于下方账本累计消耗"
                    className="rounded-md border border-border bg-muted/60 px-2 py-0.5 font-mono tabular-nums text-foreground"
                  >
                    当前上下文窗口（瞬时） {formatCompactTokens(cc.last_context_tokens)}
                  </span>
                  <span
                    data-testid="diagnostics-log-attachments-stat"
                    className="rounded-md border border-border bg-muted/60 px-2 py-0.5 font-mono text-muted-foreground"
                  >
                    日志附件 {cc.log_attachments_count ?? 0} 份
                    {(cc.log_attachments_total_bytes ?? 0) > 0
                      ? ` (${formatFileSizeBytes(cc.log_attachments_total_bytes ?? 0)})`
                      : ""}
                  </span>
                  <span
                    data-testid="diagnostics-log-inspect-calls-stat"
                    className="rounded-md border border-border bg-muted/60 px-2 py-0.5 font-mono text-muted-foreground"
                  >
                    日志检索调用 {cc.log_inspect_calls_count ?? 0} 次
                  </span>
                </div>

                {/* Primary vs Subagent Token Comparison */}
                <div className="rounded-lg border border-border/80 bg-card p-3 text-xs">
                  <div className="mb-2 flex items-center justify-between text-[11px] font-medium text-muted-foreground">
                    <span>主会话 vs Subagent Token 消耗对比</span>
                    <span className="font-mono">
                      Subagent 缓存命中率 {subagentHitPct}%
                    </span>
                  </div>
                  <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
                    <div className="flex items-center justify-between rounded-md bg-background/80 px-2.5 py-1.5">
                      <span className="text-muted-foreground">主会话总计</span>
                      <span className="font-mono font-semibold text-foreground">
                        In {formatCompactTokens(cc.total_prompt_tokens)} / Out{" "}
                        {formatCompactTokens(cc.total_output_tokens)}
                      </span>
                    </div>
                    <div className="flex items-center justify-between rounded-md bg-background/80 px-2.5 py-1.5">
                      <span className="text-muted-foreground">Subagent 总计</span>
                      <span className="font-mono font-semibold text-foreground">
                        In {formatCompactTokens(subs.total_prompt_tokens)} / Out{" "}
                        {formatCompactTokens(subs.total_completion_tokens)}
                      </span>
                    </div>
                  </div>
                </div>
              </section>

              {/* Section 1B: Ledger-Backed Token Usage Breakdown */}
              <section
                aria-label="账本级 Token 消耗明细"
                data-testid="diagnostics-section-token-usage"
                className="min-w-0 space-y-3 rounded-xl border border-border bg-background/60 p-4"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-foreground">
                    <BarChart3 className="h-3.5 w-3.5 text-blue-600 dark:text-blue-400" />
                    <span>账本累计 Token 消耗</span>
                  </h3>
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span
                      title="瞬时上下文窗口占用量 vs 账本累计消耗"
                      className="rounded-md border border-border bg-muted/60 px-2 py-0.5 font-mono text-[10px] tabular-nums text-muted-foreground"
                    >
                      瞬时上下文 {formatCompactTokens(cc.last_context_tokens)}
                    </span>
                    {ledgerBacked && tokenUsage && (
                      <span
                        data-testid="diagnostics-token-usage-coverage"
                        title={`精确统计 ${tokenUsage.exact_usage_requests} / ${tokenUsage.total_requests} 次上游请求`}
                        className={cn(
                          "rounded-md px-2 py-0.5 font-mono text-[10px] font-semibold tabular-nums",
                          ledgerCoverageRate >= 0.95
                            ? SEMANTIC_STYLES.emerald.badge
                            : ledgerCoverageRate >= 0.7
                              ? SEMANTIC_STYLES.amber.badge
                              : SEMANTIC_STYLES.slate.badge
                        )}
                      >
                        {formatExactCoverageBadge(tokenUsage)} (
                        {tokenUsage.exact_usage_requests}/
                        {tokenUsage.total_requests})
                      </span>
                    )}
                  </div>
                </div>

                {/* Fork Branch Isolation Notice */}
                {lineage.has_parent && (
                  <div
                    data-testid="diagnostics-token-usage-fork-notice"
                    className={cn(
                      "flex items-start gap-2 rounded-lg px-3 py-2 text-xs",
                      SEMANTIC_STYLES.blue.bg,
                      "border",
                      SEMANTIC_STYLES.blue.border,
                      "text-blue-700 dark:text-blue-300"
                    )}
                  >
                    <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                    <span>
                      仅统计当前分支实际产生的上游调用，不含父会话历史消耗
                    </span>
                  </div>
                )}

                {!ledgerBacked || !tokenUsage ? (
                  <div
                    data-testid="diagnostics-token-usage-legacy-fallback"
                    className="rounded-lg border border-dashed border-border bg-card/70 px-3.5 py-3 text-xs text-muted-foreground"
                  >
                    该会话暂无账本明细（账本统计自 v1.13.0
                    启用），上方仍展示历史缓存统计
                  </div>
                ) : (
                  <>
                    {/* Ledger KPI Row */}
                    <div className="grid grid-cols-2 gap-2 md:grid-cols-4">
                      <div className="rounded-lg border border-border/80 bg-card p-2.5">
                        <div className="text-[11px] text-muted-foreground">
                          累计总 Token
                        </div>
                        <div
                          className="mt-0.5 font-mono text-sm font-semibold tabular-nums text-foreground"
                          title={`精确总计：${formatExactTokenCount(tokenUsage.total_tokens)}`}
                        >
                          {formatCompactTokens(tokenUsage.total_tokens)}
                        </div>
                        <div className="mt-0.5 font-mono text-[10px] tabular-nums text-emerald-700 dark:text-emerald-400">
                          命中 {formatUsageRatePct(tokenUsage.cache_hit_rate)}
                        </div>
                      </div>

                      <div className="rounded-lg border border-border/80 bg-card p-2.5">
                        <div className="text-[11px] text-muted-foreground">
                          本分支直接消耗
                        </div>
                        <div
                          className="mt-0.5 font-mono text-sm font-semibold tabular-nums text-blue-700 dark:text-blue-400"
                          title={`Chat / Rollup / Warmer / Title：${formatExactTokenCount(tokenUsage.direct_branch_tokens)}`}
                        >
                          {formatCompactTokens(tokenUsage.direct_branch_tokens)}
                        </div>
                        <div className="mt-0.5 text-[10px] text-muted-foreground">
                          主对话 / 后台
                        </div>
                      </div>

                      <div className="rounded-lg border border-border/80 bg-card p-2.5">
                        <div className="text-[11px] text-muted-foreground">
                          子代理分诊消耗
                        </div>
                        <div
                          className="mt-0.5 font-mono text-sm font-semibold tabular-nums text-emerald-700 dark:text-emerald-400"
                          title={`Subagent：${formatExactTokenCount(tokenUsage.subagent_tokens)}`}
                        >
                          {formatCompactTokens(tokenUsage.subagent_tokens)}
                        </div>
                        <div className="mt-0.5 text-[10px] text-muted-foreground">
                          只读子代理
                        </div>
                      </div>

                      <div className="rounded-lg border border-border/80 bg-card p-2.5">
                        <div className="text-[11px] text-muted-foreground">
                          推理思考 Token
                        </div>
                        <div
                          className="mt-0.5 font-mono text-sm font-semibold tabular-nums text-amber-700 dark:text-amber-400"
                          title={`Reasoning：${formatExactTokenCount(tokenUsage.reasoning_tokens)}`}
                        >
                          {formatCompactTokens(tokenUsage.reasoning_tokens)}
                        </div>
                        <div className="mt-0.5 font-mono text-[10px] tabular-nums text-muted-foreground">
                          占输出 {formatUsageRatePct(ledgerReasoningShare)}
                        </div>
                      </div>
                    </div>

                    {/* Compact Breakdown: By Purpose & By Model */}
                    <div className="grid grid-cols-1 gap-2.5 md:grid-cols-2">
                      {tokenUsage.by_purpose.length > 0 && (
                        <div className="rounded-lg border border-border/80 bg-card p-3">
                          <div className="mb-2 text-[11px] font-medium text-muted-foreground">
                            按业务来源拆解
                          </div>
                          <div className="space-y-1.5">
                            {tokenUsage.by_purpose.map((row) => {
                              const meta = getUsagePurposeMeta(row.purpose);
                              const sharePct =
                                tokenUsage.total_tokens > 0
                                  ? Math.min(
                                      100,
                                      Math.max(
                                        0,
                                        (row.total_tokens /
                                          tokenUsage.total_tokens) *
                                          100
                                      )
                                    )
                                  : 0;
                              return (
                                <div key={row.purpose} className="space-y-1">
                                  <div className="flex items-center justify-between gap-2 text-[11px]">
                                    <span
                                      className={cn(
                                        "inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium",
                                        meta.style.badge
                                      )}
                                    >
                                      {meta.label}
                                    </span>
                                    <span className="font-mono tabular-nums text-foreground">
                                      {formatCompactTokens(row.total_tokens)}
                                      <span className="ml-1 text-[10px] text-muted-foreground">
                                        ({row.requests}次)
                                      </span>
                                    </span>
                                  </div>
                                  <div className="h-1 w-full overflow-hidden rounded-full bg-muted">
                                    <div
                                      className="h-full rounded-full bg-blue-500"
                                      style={{ width: `${sharePct}%` }}
                                    />
                                  </div>
                                </div>
                              );
                            })}
                          </div>
                        </div>
                      )}

                      {tokenUsage.by_model.length > 0 && (
                        <div className="rounded-lg border border-border/80 bg-card p-3">
                          <div className="mb-2 text-[11px] font-medium text-muted-foreground">
                            按模型拆解
                          </div>
                          <div className="space-y-1.5">
                            {tokenUsage.by_model.map((row) => {
                              const modelKey = `${row.provider_id}::${row.model_id}`;
                              const sharePct =
                                tokenUsage.total_tokens > 0
                                  ? Math.min(
                                      100,
                                      Math.max(
                                        0,
                                        (row.total_tokens /
                                          tokenUsage.total_tokens) *
                                          100
                                      )
                                    )
                                  : 0;
                              return (
                                <div key={modelKey} className="space-y-1">
                                  <div className="flex items-center justify-between gap-2 text-[11px]">
                                    <span
                                      className="min-w-0 truncate font-mono text-[10px] text-foreground"
                                      title={`${row.provider_name || row.provider_id} / ${row.model_id}`}
                                    >
                                      {row.model_id ||
                                        row.provider_name ||
                                        row.provider_id}
                                    </span>
                                    <span className="shrink-0 font-mono tabular-nums text-foreground">
                                      {formatCompactTokens(row.total_tokens)}
                                      <span className="ml-1 text-[10px] text-muted-foreground">
                                        ({row.requests}次)
                                      </span>
                                    </span>
                                  </div>
                                  <div className="h-1 w-full overflow-hidden rounded-full bg-muted">
                                    <div
                                      className="h-full rounded-full bg-emerald-500"
                                      style={{ width: `${sharePct}%` }}
                                    />
                                  </div>
                                </div>
                              );
                            })}
                          </div>
                        </div>
                      )}
                    </div>
                  </>
                )}

                {/* Quick Jump to Audit Token Usage Ledger */}
                <div className="flex justify-end pt-0.5">
                  <button
                    type="button"
                    onClick={() => {
                      onClose();
                      navigate(
                        `/audit?tab=token_usage&session_id=${encodeURIComponent(activeDiag.session_id)}`
                      );
                    }}
                    data-testid="diagnostics-view-usage-audit-btn"
                    className="inline-flex min-h-[44px] w-full items-center justify-center gap-1.5 rounded-lg border border-border bg-card px-3 text-xs font-medium text-primary transition-colors hover:border-primary/50 hover:bg-accent dark:text-blue-400 md:min-h-[34px] md:w-auto"
                  >
                    <span>在审计中查看完整流水</span>
                    <ArrowRight className="h-3.5 w-3.5 shrink-0" />
                  </button>
                </div>
              </section>

              {/* Section 2: Command Risk Distribution & Top 10 Slowest Commands */}
              <section
                aria-label="命令风险分布与慢命令"
                data-testid="diagnostics-section-commands"
                className="min-w-0 space-y-3 rounded-xl border border-border bg-background/60 p-4"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-foreground">
                    <Shield className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
                    <span>2. 命令执行画像与 Top 10 慢命令</span>
                  </h3>
                  <span className="font-mono text-[11px] text-muted-foreground">
                    共 {cmds.total_count} 条（已完结 {cmds.finished_count}）
                  </span>
                </div>

                {/* Risk Pills */}
                <div className="grid grid-cols-3 gap-2">
                  <div
                    className={cn(
                      "rounded-lg px-3 py-2 text-center",
                      SEMANTIC_STYLES.emerald.bg,
                      "border",
                      SEMANTIC_STYLES.emerald.border
                    )}
                  >
                    <div className="text-[11px] font-medium text-emerald-700 dark:text-emerald-300">
                      L1 只读
                    </div>
                    <div className="mt-0.5 font-mono text-base font-bold text-emerald-700 dark:text-emerald-300">
                      {cmds.l1_count}
                    </div>
                  </div>
                  <div
                    className={cn(
                      "rounded-lg px-3 py-2 text-center",
                      SEMANTIC_STYLES.amber.bg,
                      "border",
                      SEMANTIC_STYLES.amber.border
                    )}
                  >
                    <div className="text-[11px] font-medium text-amber-700 dark:text-amber-300">
                      L2 变更
                    </div>
                    <div className="mt-0.5 font-mono text-base font-bold text-amber-700 dark:text-amber-300">
                      {cmds.l2_count}
                    </div>
                  </div>
                  <div
                    className={cn(
                      "rounded-lg px-3 py-2 text-center",
                      SEMANTIC_STYLES.rose.bg,
                      "border",
                      SEMANTIC_STYLES.rose.border
                    )}
                  >
                    <div className="text-[11px] font-medium text-rose-700 dark:text-rose-300">
                      L3 红线
                    </div>
                    <div className="mt-0.5 font-mono text-base font-bold text-rose-700 dark:text-rose-300">
                      {cmds.l3_count}
                    </div>
                  </div>
                </div>

                {/* Latency Summary */}
                <div className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
                  <span className="inline-flex items-center gap-1">
                    <Timer className="h-3.5 w-3.5" />
                    <span>平均耗时：</span>
                    <strong className="font-mono text-foreground">
                      {formatDurationMs(cmds.avg_duration_ms)}
                    </strong>
                  </span>
                  <span>
                    P95 耗时：
                    <strong className="font-mono text-foreground">
                      {formatDurationMs(cmds.p95_duration_ms)}
                    </strong>
                  </span>
                  <span>
                    累计耗时：
                    <strong className="font-mono text-foreground">
                      {formatDurationMs(cmds.total_duration_ms)}
                    </strong>
                  </span>
                </div>

                {/* Status Breakdown */}
                {Object.keys(cmds.by_status || {}).length > 0 && (
                  <div className="flex flex-wrap gap-1.5">
                    {Object.entries(cmds.by_status).map(([status, count]) => (
                      <span
                        key={status}
                        className="rounded-md border border-border bg-card px-2 py-0.5 font-mono text-[11px] text-muted-foreground"
                      >
                        {status}: {count}
                      </span>
                    ))}
                  </div>
                )}

                {/* Top 10 Slowest Commands Table (Independent overflow-x-auto) */}
                {cmds.slowest_commands.length === 0 ? (
                  <div className="rounded-lg border border-dashed border-border p-4 text-center text-xs text-muted-foreground">
                    本会话暂无命令执行记录
                  </div>
                ) : (
                  <div
                    data-testid="diagnostics-slow-commands-scroll"
                    className="apis-terminal-scroll min-w-0 max-w-full overflow-x-auto rounded-lg border border-border bg-card"
                  >
                    <table className="w-full min-w-[540px] border-collapse text-left text-xs">
                      <thead>
                        <tr className="border-b border-border bg-muted/50 text-[11px] text-muted-foreground">
                          <th className="px-2.5 py-2 font-medium">节点</th>
                          <th className="px-2 py-2 font-medium">风险</th>
                          <th className="px-2 py-2 font-medium">状态</th>
                          <th className="px-2 py-2 font-medium">耗时</th>
                          <th className="px-2.5 py-2 font-medium">命令（点击查看快照）</th>
                        </tr>
                      </thead>
                      <tbody className="divide-y divide-border/70">
                        {cmds.slowest_commands.map((sc) => {
                          const nodeInfo = nodesMap[sc.node_id];
                          const nodeLabel = nodeInfo?.name || sc.node_id || "--";
                          const capsule = getNodeColorCapsule(
                            undefined,
                            sc.node_id,
                            nodeInfo?.status
                          );
                          const riskMeta = getRiskMeta(sc.risk_level);
                          const outcome = getExecutionOutcomeMeta(sc);
                          const cmdText =
                            sc.final_command || sc.original_command || "";
                          return (
                            <tr
                              key={sc.id}
                              className="transition-colors hover:bg-accent/50"
                            >
                              <td className="whitespace-nowrap px-2.5 py-1.5">
                                <span
                                  className={cn(
                                    "inline-flex items-center gap-1 rounded-full px-2 py-0.5 font-mono text-[11px] font-medium",
                                    capsule.pill
                                  )}
                                >
                                  <span
                                    className={cn(
                                      "h-1.5 w-1.5 rounded-full",
                                      capsule.dot
                                    )}
                                  />
                                  <span className="max-w-[96px] truncate">
                                    {nodeLabel}
                                  </span>
                                </span>
                              </td>
                              <td className="whitespace-nowrap px-2 py-1.5">
                                <span
                                  className={cn(
                                    "inline-flex rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                                    riskMeta.style.badge
                                  )}
                                >
                                  {sc.risk_level}
                                </span>
                              </td>
                              <td className="whitespace-nowrap px-2 py-1.5">
                                <span
                                  className={cn(
                                    "inline-flex rounded px-1.5 py-0.5 font-mono text-[11px] font-medium",
                                    outcome.style.badge
                                  )}
                                >
                                  {outcome.label}
                                </span>
                              </td>
                              <td className="whitespace-nowrap px-2 py-1.5 font-mono text-[11px] font-semibold text-foreground">
                                {formatDurationMs(sc.duration_ms)}
                              </td>
                              <td className="max-w-[240px] px-2.5 py-1">
                                <button
                                  type="button"
                                  onClick={() =>
                                    onOpenExecutionSnapshot(
                                      slowCommandToExecutionDTO(
                                        sc,
                                        activeDiag.session_id
                                      )
                                    )
                                  }
                                  data-testid={`diagnostics-slow-cmd-${sc.id}`}
                                  title={cmdText}
                                  className="inline-flex min-h-[44px] w-full items-center gap-1.5 rounded-md px-1.5 text-left font-mono text-[11px] text-foreground transition-colors hover:bg-primary/10 hover:text-primary md:min-h-[32px]"
                                >
                                  <Terminal className="h-3 w-3 shrink-0 text-muted-foreground" />
                                  <span className="min-w-0 flex-1 truncate">
                                    {cmdText || "(空命令)"}
                                  </span>
                                </button>
                              </td>
                            </tr>
                          );
                        })}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>

              {/* Section 3: Subagent Triage Summary */}
              <section
                aria-label="Subagent 分治汇总"
                data-testid="diagnostics-section-subagents"
                className="min-w-0 space-y-3 rounded-xl border border-border bg-background/60 p-4"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-foreground">
                    <Bot className="h-3.5 w-3.5 text-primary" />
                    <span>3. Subagent 分治汇总</span>
                  </h3>
                  <span className="font-mono text-[11px] text-muted-foreground">
                    派生 {subs.total_runs} 次 · {subs.total_steps} 步 ·{" "}
                    {formatDurationMs(subs.total_duration_ms)}
                  </span>
                </div>

                {subs.recent_runs.length === 0 ? (
                  <div className="rounded-lg border border-dashed border-border p-4 text-center text-xs text-muted-foreground">
                    本会话暂无只读 Subagent 分治记录
                  </div>
                ) : (
                  <div className="space-y-2">
                    {subs.recent_runs.map((run) => {
                      const statusMeta = getTriageStatusMeta(run.status);
                      const originMeta = getTriageOriginMeta(run.origin_kind);
                      return (
                        <button
                          key={run.id}
                          type="button"
                          onClick={() => {
                            onClose();
                            navigate(
                              `/audit?tab=triage&run=${encodeURIComponent(run.id)}`
                            );
                          }}
                          data-testid={`diagnostics-subagent-run-${run.id}`}
                          className="flex min-h-[44px] w-full flex-col gap-1.5 rounded-lg border border-border bg-card p-3 text-left transition-colors hover:border-primary/50 hover:bg-accent/50"
                        >
                          <div className="flex w-full flex-wrap items-center justify-between gap-2">
                            <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                              <span
                                className={cn(
                                  "rounded px-1.5 py-0.5 text-[10px] font-semibold",
                                  statusMeta.style.badge
                                )}
                              >
                                {statusMeta.label}
                              </span>
                              <span
                                className={cn(
                                  "rounded px-1.5 py-0.5 text-[10px] font-medium",
                                  originMeta.style.badge
                                )}
                              >
                                {originMeta.shortLabel}
                              </span>
                              <span className="font-mono text-[11px] text-muted-foreground">
                                {run.steps_used}/{run.max_steps} 步 ·{" "}
                                {formatDurationMs(run.duration_ms)}
                              </span>
                            </div>
                            <span className="inline-flex items-center gap-1 font-mono text-[11px] text-primary">
                              <span>轨迹详情</span>
                              <ExternalLink className="h-3 w-3 shrink-0" />
                            </span>
                          </div>
                          <p className="line-clamp-2 w-full break-words text-xs text-foreground [overflow-wrap:anywhere]">
                            {run.objective || run.id}
                          </p>
                          <div className="flex flex-wrap items-center gap-2 font-mono text-[10px] text-muted-foreground">
                            <span>{run.id}</span>
                            <span>
                              Tokens:{" "}
                              {formatCompactTokens(
                                run.prompt_tokens + run.completion_tokens
                              )}
                            </span>
                            {run.cached_tokens > 0 && (
                              <span>
                                Cached: {formatCompactTokens(run.cached_tokens)}
                              </span>
                            )}
                          </div>
                        </button>
                      );
                    })}
                  </div>
                )}
              </section>

              {/* Section 4: Fork Lineage (Parent & Child Branches) */}
              <section
                aria-label="分叉谱系"
                data-testid="diagnostics-section-lineage"
                className="min-w-0 space-y-3 rounded-xl border border-border bg-background/60 p-4"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-foreground">
                    <GitFork className="h-3.5 w-3.5 text-primary" />
                    <span>4. 分叉谱系</span>
                  </h3>
                  <span className="font-mono text-[11px] text-muted-foreground">
                    子分支：{lineage.total_child_forks}
                  </span>
                </div>

                {/* Parent Session */}
                <div className="space-y-1.5">
                  <div className="text-[11px] font-medium text-muted-foreground">
                    上游父会话
                  </div>
                  {!lineage.has_parent ? (
                    <div className="rounded-lg border border-dashed border-border px-3 py-2 text-xs text-muted-foreground">
                      原始根会话（非分叉创建）
                    </div>
                  ) : lineage.parent_exists && lineage.parent_session_id ? (
                    <button
                      type="button"
                      onClick={() => onSelectSession(lineage.parent_session_id!)}
                      data-testid="diagnostics-lineage-parent-link"
                      className="flex min-h-[44px] w-full items-center justify-between gap-2 rounded-lg border border-primary/35 bg-primary/10 px-3 py-2 text-left text-xs transition-colors hover:bg-primary/15 md:min-h-[38px]"
                    >
                      <div className="flex min-w-0 items-center gap-2">
                        <GitBranch className="h-3.5 w-3.5 shrink-0 text-primary" />
                        <div className="min-w-0">
                          <div className="truncate font-medium text-foreground">
                            {lineage.parent_title ||
                              lineage.forked_from_title ||
                              lineage.parent_session_id}
                          </div>
                          {lineage.forked_from_message_id && (
                            <div className="truncate font-mono text-[10px] text-muted-foreground">
                              锚点：{lineage.forked_from_message_id}
                            </div>
                          )}
                        </div>
                      </div>
                      <ExternalLink className="h-3.5 w-3.5 shrink-0 text-primary" />
                    </button>
                  ) : (
                    <div
                      data-testid="diagnostics-lineage-parent-deleted"
                      className="flex min-w-0 items-center justify-between gap-2 rounded-lg border border-border bg-muted/50 px-3 py-2 text-xs text-muted-foreground"
                    >
                      <div className="flex min-w-0 items-center gap-2">
                        <GitBranch className="h-3.5 w-3.5 shrink-0 opacity-60" />
                        <span className="truncate">
                          {lineage.forked_from_title ||
                            lineage.parent_title ||
                            "原会话"}
                        </span>
                      </div>
                      <span className="shrink-0 rounded border border-border bg-background px-1.5 py-0.5 text-[10px]">
                        原会话已删除
                      </span>
                    </div>
                  )}
                </div>

                {/* Direct Child Forks */}
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between text-[11px] font-medium text-muted-foreground">
                    <span>直接子分支</span>
                    {lineage.total_child_forks > lineage.child_forks.length && (
                      <span>
                        显示最近 {lineage.child_forks.length} /{" "}
                        {lineage.total_child_forks} 条
                      </span>
                    )}
                  </div>
                  {lineage.child_forks.length === 0 ? (
                    <div className="rounded-lg border border-dashed border-border px-3 py-2 text-xs text-muted-foreground">
                      暂无从当前会话派生的子分支
                    </div>
                  ) : (
                    <div className="space-y-1.5">
                      {lineage.child_forks.map((child) => (
                        <button
                          key={child.id}
                          type="button"
                          onClick={() => onSelectSession(child.id)}
                          data-testid={`diagnostics-lineage-child-${child.id}`}
                          className="flex min-h-[44px] w-full items-center justify-between gap-2 rounded-lg border border-border bg-card px-3 py-2 text-left text-xs transition-colors hover:border-primary/50 hover:bg-accent/50 md:min-h-[38px]"
                        >
                          <div className="flex min-w-0 items-center gap-2">
                            <GitFork className="h-3.5 w-3.5 shrink-0 text-primary" />
                            <div className="min-w-0">
                              <div className="truncate font-medium text-foreground">
                                {child.title}
                              </div>
                              <div className="truncate font-mono text-[10px] text-muted-foreground">
                                {child.forked_from_message_id
                                  ? `锚点 ${child.forked_from_message_id} · `
                                  : ""}
                                {formatAuditTimestamp(child.created_at)}
                              </div>
                            </div>
                          </div>
                          <ExternalLink className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
                        </button>
                      ))}
                    </div>
                  )}
                </div>
              </section>
            </>
          ) : null}
        </div>
      </div>
    </div>
  );
};
