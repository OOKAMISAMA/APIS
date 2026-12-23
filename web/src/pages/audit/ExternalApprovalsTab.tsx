import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  Cable,
  Check,
  CheckCircle2,
  Clock,
  Copy,
  Eye,
  Loader2,
  RefreshCw,
  ShieldAlert,
  Terminal,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type CommandExecutionDTO,
  type ExternalApprovalDTO,
  type NodeDTO,
} from "@/lib/api";
import {
  getNodeColorCapsule,
  getRiskMeta,
  SEMANTIC_STYLES,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { copyToClipboard, formatAuditTimestamp } from "./auditUtils";
import {
  computeApprovalCountdown,
  computeServerClockOffsetMs,
  formatExternalApprovalError,
  getAuditOriginBadgeMeta,
  getExternalOriginProtocolLabel,
  getExternalStatusMeta,
} from "./externalApprovalHelpers";

type ExternalQueueFilter = "pending" | "all";

interface ExternalApprovalsTabProps {
  nodesMap: Record<string, NodeDTO>;
  refreshToken: number;
  targetApprovalId: string | null;
  onClearTargetApproval: () => void;
  onOpenSnapshot: (
    item: CommandExecutionDTO,
    options?: { fromDeepLink?: boolean }
  ) => void;
}

function externalDtoToCommandExecution(
  item: ExternalApprovalDTO
): CommandExecutionDTO {
  return {
    id: item.id,
    session_id: "",
    node_id: item.node_id,
    original_command: item.command,
    final_command: item.command,
    risk_level: item.risk_level,
    trigger_type:
      item.status === "rejected" || item.status === "blocked"
        ? "rejected"
        : item.approval_mode === "none_l1"
          ? "l1_auto"
          : item.approval_mode === "client_delegated"
            ? "auto_mode"
            : "approved",
    reject_reason: item.reject_reason || (item.status === "blocked" ? item.guard_reason : undefined),
    status: item.status,
    exit_code: item.exit_code ?? null,
    output_text: item.output_text,
    truncated: item.truncated,
    duration_ms: item.duration_ms,
    started_at: item.started_at ?? null,
    created_at: item.created_at,
    origin_kind: item.origin_kind,
    actor_label: item.actor_label,
    tool_name: item.tool_name,
    approval_mode: item.approval_mode,
  };
}

export function ExternalApprovalsTab({
  nodesMap,
  refreshToken,
  targetApprovalId,
  onClearTargetApproval,
  onOpenSnapshot,
}: ExternalApprovalsTabProps) {
  const externalApprovalEventSeq = useSSEStore(
    (s) => s.externalApprovalEventSeq
  );

  const [queueFilter, setQueueFilter] =
    useState<ExternalQueueFilter>("pending");
  const [items, setItems] = useState<ExternalApprovalDTO[]>([]);
  const [pendingCount, setPendingCount] = useState(0);
  const [clockOffsetMs, setClockOffsetMs] = useState(0);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [loading, setLoading] = useState(true);
  const [hasLoadedOnce, setHasLoadedOnce] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [localRefreshTick, setLocalRefreshTick] = useState(0);

  // Per-card interaction state
  const [submittingId, setSubmittingId] = useState<string | null>(null);
  const [rejectingId, setRejectingId] = useState<string | null>(null);
  const [rejectReasonDraft, setRejectReasonDraft] = useState("");
  const [copiedCmdId, setCopiedCmdId] = useState<string | null>(null);

  // Action feedback & deep-link fallback status banner
  const [actionFeedback, setActionFeedback] = useState<{
    tone: "emerald" | "amber" | "rose";
    message: string;
  } | null>(null);
  const [deepLinkNotice, setDeepLinkNotice] = useState<{
    tone: "blue" | "amber" | "rose";
    message: string;
  } | null>(null);

  const cardRefs = useRef<Record<string, HTMLElement | null>>({});
  const handledDeepLinkKeyRef = useRef<string | null>(null);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
    };
  }, []);

  // Fetch queue whenever filter, manual refresh, or SSE external_approval.changed updates
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError(null);

    api.externalApprovals
      .list(
        {
          status: queueFilter === "pending" ? "pending_approval" : "all",
          limit: 50,
          offset: 0,
        },
        controller.signal
      )
      .then((res) => {
        if (controller.signal.aborted) return;
        const localNow = Date.now();
        setItems(res.items ?? []);
        setPendingCount(res.pending_count ?? 0);
        setClockOffsetMs(computeServerClockOffsetMs(res.server_time, localNow));
        setNowMs(localNow);
        setHasLoadedOnce(true);
        useSSEStore
          .getState()
          .setExternalPendingApprovalsCount(
            res.pending_count ?? 0,
            res.server_time
          );
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setError(
          err instanceof APIError
            ? err.message
            : "加载外部待审批队列失败，请检查网络连接"
        );
        setHasLoadedOnce(true);
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [queueFilter, refreshToken, localRefreshTick, externalApprovalEventSeq]);

  // 1-second timer only while at least one pending item exists
  const hasPendingItems = useMemo(
    () => items.some((item) => item.status === "pending_approval"),
    [items]
  );

  useEffect(() => {
    if (!hasPendingItems) return undefined;
    const timer = window.setInterval(() => {
      setNowMs(Date.now());
    }, 1000);
    return () => window.clearInterval(timer);
  }, [hasPendingItems]);

  // Deep-link resolution: scroll/highlight if present; otherwise fetch snapshot via GET /api/v1/audit/{id}
  useEffect(() => {
    if (!targetApprovalId) {
      handledDeepLinkKeyRef.current = null;
      return undefined;
    }
    if (!hasLoadedOnce || loading) {
      return undefined;
    }

    const deepLinkKey = `${targetApprovalId}:${queueFilter}`;
    const matched = items.find((item) => item.id === targetApprovalId);
    if (matched) {
      if (handledDeepLinkKeyRef.current !== deepLinkKey) {
        handledDeepLinkKeyRef.current = deepLinkKey;
        setDeepLinkNotice(null);
        requestAnimationFrame(() => {
          const el = cardRefs.current[targetApprovalId];
          el?.scrollIntoView({ behavior: "smooth", block: "center" });
        });
      }
      return undefined;
    }

    if (handledDeepLinkKeyRef.current === targetApprovalId) {
      return undefined;
    }
    handledDeepLinkKeyRef.current = targetApprovalId;

    const controller = new AbortController();
    api.audit
      .get(targetApprovalId, controller.signal)
      .then((record) => {
        if (controller.signal.aborted) return;
        const statusMeta = getExternalStatusMeta(record.status);
        setDeepLinkNotice({
          tone: "blue",
          message: `单据 ${targetApprovalId} 当前已不在待审批队列（状态：${statusMeta.label}），已为您打开执行快照。`,
        });
        onOpenSnapshot(record, { fromDeepLink: true });
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setDeepLinkNotice({
          tone: "rose",
          message:
            err instanceof APIError && err.status === 404
              ? `未找到审批单据 ${targetApprovalId}，可能已被清理或单据 ID 无效。`
              : `无法加载单据 ${targetApprovalId} 的详情：${err instanceof APIError ? err.message : "网络异常"}`,
        });
      });

    return () => controller.abort();
  }, [
    targetApprovalId,
    hasLoadedOnce,
    loading,
    items,
    queueFilter,
    onOpenSnapshot,
  ]);

  const triggerQueueRefresh = useCallback(() => {
    setLocalRefreshTick((t) => t + 1);
  }, []);

  const handleCopyCommand = async (id: string, command: string) => {
    const ok = await copyToClipboard(command);
    if (ok) {
      setCopiedCmdId(id);
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      copyTimerRef.current = setTimeout(() => setCopiedCmdId(null), 1600);
    }
  };

  const handleApprove = async (item: ExternalApprovalDTO) => {
    setSubmittingId(item.id);
    setActionFeedback(null);
    try {
      const res = await api.externalApprovals.approve(item.id);
      setActionFeedback({
        tone: "emerald",
        message: `已批准单据 ${item.id}，命令已签发至节点「${item.node_name || nodesMap[item.node_id]?.name || item.node_id}」执行（当前状态：${getExternalStatusMeta(res.execution.status).label}）。`,
      });
      if (targetApprovalId === item.id) {
        onClearTargetApproval();
      }
      triggerQueueRefresh();
    } catch (err) {
      const message =
        err instanceof APIError
          ? formatExternalApprovalError(err.code, err.message)
          : "批准执行失败，请检查网络连接后重试。";
      setActionFeedback({ tone: "rose", message });
      triggerQueueRefresh();
    } finally {
      setSubmittingId(null);
    }
  };

  const handleConfirmReject = async (item: ExternalApprovalDTO) => {
    setSubmittingId(item.id);
    setActionFeedback(null);
    try {
      await api.externalApprovals.reject(item.id, {
        reason: rejectReasonDraft.trim() || undefined,
      });
      setActionFeedback({
        tone: "amber",
        message: `已拒绝外部审批单据 ${item.id}。`,
      });
      setRejectingId(null);
      setRejectReasonDraft("");
      if (targetApprovalId === item.id) {
        onClearTargetApproval();
      }
      triggerQueueRefresh();
    } catch (err) {
      const message =
        err instanceof APIError
          ? formatExternalApprovalError(err.code, err.message)
          : "拒绝执行失败，请检查网络连接后重试。";
      setActionFeedback({ tone: "rose", message });
      setRejectingId(null);
      triggerQueueRefresh();
    } finally {
      setSubmittingId(null);
    }
  };

  return (
    <div
      data-testid="external-approvals-tab"
      className="flex min-w-0 flex-col gap-4"
    >
      {/* Top Filter & Status Bar */}
      <section className="flex flex-col gap-3 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:flex-row sm:items-center sm:justify-between sm:p-4">
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => setQueueFilter("pending")}
            data-testid="external-approvals-filter-pending"
            className={cn(
              "inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border px-3.5 text-xs font-medium transition-colors md:min-h-[34px]",
              queueFilter === "pending"
                ? "border-amber-500/50 bg-amber-500/15 text-amber-800 dark:text-amber-200"
                : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
            )}
          >
            <span>待审批</span>
            <span className="rounded-full bg-amber-500 px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none text-slate-950">
              {pendingCount}
            </span>
          </button>

          <button
            type="button"
            onClick={() => setQueueFilter("all")}
            data-testid="external-approvals-filter-all"
            className={cn(
              "inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border px-3.5 text-xs font-medium transition-colors md:min-h-[34px]",
              queueFilter === "all"
                ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
            )}
          >
            <span>全部外部记录</span>
          </button>
        </div>

        <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground sm:justify-end">
          <span>外部 L2 变更单据将通过实时事件流自动推送</span>
          {loading && (
            <Loader2
              className="h-3.5 w-3.5 shrink-0 animate-spin text-primary"
              aria-label="正在刷新外部审批队列"
            />
          )}
        </div>
      </section>

      {/* Deep-Link Fallback / Status Banner */}
      {deepLinkNotice && (
        <div
          role="status"
          data-testid="external-approval-deeplink-notice"
          className={cn(
            "flex items-start justify-between gap-3 rounded-xl border px-3.5 py-2.5 text-xs",
            SEMANTIC_STYLES[deepLinkNotice.tone].bg,
            SEMANTIC_STYLES[deepLinkNotice.tone].border,
            SEMANTIC_STYLES[deepLinkNotice.tone].text
          )}
        >
          <span className="leading-relaxed">{deepLinkNotice.message}</span>
          <button
            type="button"
            onClick={() => {
              setDeepLinkNotice(null);
              onClearTargetApproval();
            }}
            aria-label="关闭深链提示"
            className="shrink-0 opacity-75 hover:opacity-100"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
      )}

      {/* Action Feedback Banner */}
      {actionFeedback && (
        <div
          role="status"
          data-testid="external-approval-feedback"
          className={cn(
            "flex items-start justify-between gap-3 rounded-xl border px-3.5 py-2.5 text-xs",
            SEMANTIC_STYLES[actionFeedback.tone].bg,
            SEMANTIC_STYLES[actionFeedback.tone].border,
            SEMANTIC_STYLES[actionFeedback.tone].text
          )}
        >
          <span className="leading-relaxed">{actionFeedback.message}</span>
          <button
            type="button"
            onClick={() => setActionFeedback(null)}
            aria-label="关闭操作反馈"
            className="shrink-0 opacity-75 hover:opacity-100"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
      )}

      {/* Error State */}
      {error && (
        <div
          role="alert"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-xs text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2">
            <XCircle className="h-4 w-4 shrink-0" />
            <span>{error}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={triggerQueueRefresh}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            <RefreshCw className="h-3.5 w-3.5" />
            <span>重试</span>
          </Button>
        </div>
      )}

      {/* Queue List */}
      {loading && items.length === 0 ? (
        <div className="flex flex-col items-center justify-center gap-3 rounded-xl border border-border bg-card py-16 text-sm text-muted-foreground">
          <Loader2 className="h-6 w-6 animate-spin text-primary" />
          <span>正在加载外部审批队列...</span>
        </div>
      ) : items.length === 0 ? (
        <div className="flex flex-col items-center justify-center gap-3 rounded-xl border border-border bg-card px-4 py-16 text-center shadow-sm">
          <div className="flex h-12 w-12 items-center justify-center rounded-full border border-emerald-500/35 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400">
            <CheckCircle2 className="h-6 w-6" />
          </div>
          <div className="max-w-md space-y-1">
            <p className="text-sm font-medium text-foreground">
              {queueFilter === "pending"
                ? "当前没有待审批的外部命令"
                : "暂无外部 MCP / REST 执行记录"}
            </p>
            <p className="text-xs leading-relaxed text-muted-foreground">
              {queueFilter === "pending"
                ? "当外部 Agent（如 DeepSeek Harness）通过 apis_oob 令牌发起 L2 变更提议时，审批单据会实时出现在此队列中。"
                : "前往「系统设置 → MCP / 服务令牌」创建凭据并接入外部客户端后，执行记录将汇聚于此。"}
            </p>
          </div>
        </div>
      ) : (
        <div className="space-y-3" data-testid="external-approvals-list">
          {items.map((item) => {
            const nodeInfo = nodesMap[item.node_id];
            const nodeName = item.node_name || nodeInfo?.name || item.node_id;
            const nodeCapsule = getNodeColorCapsule(
              undefined,
              item.node_id,
              nodeInfo?.status
            );
            const riskMeta = getRiskMeta(item.risk_level);
            const statusMeta = getExternalStatusMeta(item.status);
            const protocol = getExternalOriginProtocolLabel(item.origin_kind);
            const originBadge = getAuditOriginBadgeMeta({
              session_id: "",
              origin_kind: item.origin_kind,
              actor_label: item.actor_label,
              tool_name: item.tool_name,
              approval_mode: item.approval_mode,
              status: item.status,
            });
            const isPending = item.status === "pending_approval";
            const countdown = isPending
              ? computeApprovalCountdown(
                  item.approval_expires_at,
                  nowMs,
                  clockOffsetMs
                )
              : null;
            const isHighlighted = targetApprovalId === item.id;
            const isBusy = submittingId === item.id;
            const isRejectOpen = rejectingId === item.id;

            return (
              <article
                key={item.id}
                ref={(el) => {
                  cardRefs.current[item.id] = el;
                }}
                data-testid={`external-approval-card-${item.id}`}
                data-highlighted={isHighlighted ? "true" : "false"}
                className={cn(
                  "min-w-0 max-w-full overflow-hidden rounded-xl border bg-card p-4 shadow-sm transition-shadow",
                  isHighlighted
                    ? "border-amber-500 ring-2 ring-amber-500/50"
                    : isPending
                      ? "border-amber-500/45"
                      : "border-border"
                )}
              >
                {/* Card Header Badges */}
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                    {/* Origin + Actor Label */}
                    <span className="inline-flex max-w-full items-center gap-1 rounded-md border border-blue-500/35 bg-blue-500/10 px-2 py-0.5 font-mono text-[11px] font-semibold text-blue-700 dark:text-blue-300">
                      <Cable className="h-3 w-3 shrink-0" />
                      <span className="truncate">
                        {protocol} · {item.actor_label}
                      </span>
                    </span>

                    {/* Tool Name */}
                    <span className="inline-flex items-center rounded border border-border bg-muted/60 px-2 py-0.5 font-mono text-[11px] text-foreground">
                      {item.tool_name}
                    </span>

                    {/* Target Node Capsule */}
                    <span
                      title={`${nodeName} (${item.node_id})`}
                      className={cn(
                        "inline-flex max-w-[180px] items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                        nodeCapsule.pill
                      )}
                    >
                      <span
                        className={cn(
                          "h-1.5 w-1.5 shrink-0 rounded-full",
                          nodeCapsule.dot
                        )}
                      />
                      <span className="truncate">{nodeName}</span>
                    </span>

                    {/* Risk Level */}
                    <span
                      className={cn(
                        "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                        riskMeta.style.badge
                      )}
                    >
                      {riskMeta.shortLabel}
                    </span>

                    {/* Origin/Approval Mode Badge */}
                    {originBadge && (
                      <span
                        className={cn(
                          "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                          originBadge.style.badge
                        )}
                      >
                        {originBadge.label}
                      </span>
                    )}
                  </div>

                  {/* Status + Countdown */}
                  <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                    <span
                      className={cn(
                        "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-semibold",
                        statusMeta.style.badge
                      )}
                    >
                      {statusMeta.label}
                    </span>

                    {isPending && countdown && (
                      <span
                        data-testid={`external-approval-countdown-${item.id}`}
                        title={
                          item.approval_expires_at
                            ? `过期时间：${formatAuditTimestamp(item.approval_expires_at)}`
                            : undefined
                        }
                        className={cn(
                          "inline-flex items-center gap-1 rounded-md px-2 py-0.5 font-mono text-[11px] font-semibold",
                          countdown.expired
                            ? SEMANTIC_STYLES.rose.badge
                            : countdown.isUrgent
                              ? SEMANTIC_STYLES.amber.badge
                              : SEMANTIC_STYLES.slate.badge
                        )}
                      >
                        <Clock className="h-3 w-3 shrink-0" />
                        <span>{countdown.label}</span>
                      </span>
                    )}

                    {isHighlighted && (
                      <button
                        type="button"
                        onClick={onClearTargetApproval}
                        title="清除定位高亮"
                        className="inline-flex items-center gap-0.5 rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 hover:bg-amber-500/25 dark:text-amber-200"
                      >
                        <X className="h-3 w-3" />
                        <span>取消定位</span>
                      </button>
                    )}
                  </div>
                </div>

                {/* Reason & Guard Rule Metadata */}
                <div className="mt-3 space-y-2 text-xs">
                  {item.reason && (
                    <div className="rounded-lg border border-border/80 bg-muted/30 px-3 py-2">
                      <span className="font-semibold text-foreground">
                        AI 操作理由：
                      </span>
                      <span className="break-words text-muted-foreground [overflow-wrap:anywhere]">
                        {item.reason}
                      </span>
                    </div>
                  )}

                  {(item.guard_rule || item.guard_reason) && (
                    <div className="flex items-start gap-2 rounded-lg border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-amber-800 dark:text-amber-200">
                      <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
                      <div className="min-w-0 space-y-0.5">
                        {item.guard_rule && (
                          <div className="font-mono text-[11px] font-semibold">
                            命中风控规则：{item.guard_rule}
                          </div>
                        )}
                        {item.guard_reason && (
                          <div className="break-words text-xs [overflow-wrap:anywhere]">
                            {item.guard_reason}
                          </div>
                        )}
                      </div>
                    </div>
                  )}
                </div>

                {/* Monospace Horizontally Scrollable Command Viewport */}
                <div className="mt-3 min-w-0 max-w-full overflow-hidden rounded-lg border border-slate-800 bg-slate-950 text-slate-100">
                  <div className="flex items-center justify-between gap-2 border-b border-slate-800/90 bg-slate-900/80 px-3 py-1.5">
                    <div className="flex min-w-0 items-center gap-1.5 text-[11px] text-slate-400">
                      <Terminal className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                      <span className="truncate font-mono">
                        待执行命令 ({item.id})
                      </span>
                    </div>
                    <button
                      type="button"
                      onClick={() => void handleCopyCommand(item.id, item.command)}
                      className="inline-flex min-h-[28px] shrink-0 items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-2 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white"
                    >
                      {copiedCmdId === item.id ? (
                        <>
                          <Check className="h-3 w-3 text-emerald-400" />
                          <span className="text-emerald-300">已复制</span>
                        </>
                      ) : (
                        <>
                          <Copy className="h-3 w-3" />
                          <span>复制</span>
                        </>
                      )}
                    </button>
                  </div>

                  <div
                    data-testid={`external-approval-cmd-${item.id}`}
                    className="apis-terminal-scroll min-w-0 max-w-full overflow-x-auto px-3 py-2.5"
                  >
                    <pre className="m-0 whitespace-pre font-mono text-xs leading-relaxed text-slate-100">
                      <code>{item.command}</code>
                    </pre>
                  </div>
                </div>

                {/* Timestamps & Audit Metadata */}
                <div className="mt-2.5 flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-muted-foreground">
                  <span>
                    提交时间：
                    <span className="font-mono text-foreground">
                      {formatAuditTimestamp(item.created_at)}
                    </span>
                  </span>
                  {item.approval_expires_at && (
                    <span>
                      审批截止：
                      <span className="font-mono text-foreground">
                        {formatAuditTimestamp(item.approval_expires_at)}
                      </span>
                    </span>
                  )}
                  {item.approved_by && (
                    <span>
                      审批人：
                      <span className="font-mono text-foreground">
                        {item.approved_by}
                      </span>
                    </span>
                  )}
                  {item.reject_reason && (
                    <span className="text-rose-700 dark:text-rose-300">
                      拒绝/失败说明：{item.reject_reason}
                    </span>
                  )}
                </div>

                {/* Action Controls (min-h-[44px] strictly enforced on mobile < 768px) */}
                {isPending ? (
                  <div className="mt-3.5 space-y-2.5 border-t border-border/70 pt-3">
                    {countdown?.expired && (
                      <div className="flex items-center gap-1.5 text-xs text-rose-700 dark:text-rose-300">
                        <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                        <span>该单据审批窗口已过期，不可再批准执行。</span>
                      </div>
                    )}

                    {!isRejectOpen ? (
                      <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-end">
                        <Button
                          type="button"
                          variant="outline"
                          disabled={isBusy || Boolean(countdown?.expired)}
                          onClick={() => {
                            setRejectingId(item.id);
                            setRejectReasonDraft("");
                          }}
                          data-testid={`external-approval-reject-${item.id}`}
                          className="min-h-[44px] w-full gap-1.5 border-rose-500/40 text-rose-700 hover:bg-rose-500/10 hover:text-rose-800 dark:text-rose-300 dark:hover:text-rose-200 sm:w-auto"
                        >
                          <XCircle className="h-4 w-4" />
                          <span>拒绝</span>
                        </Button>

                        <Button
                          type="button"
                          disabled={isBusy || Boolean(countdown?.expired)}
                          onClick={() => void handleApprove(item)}
                          data-testid={`external-approval-approve-${item.id}`}
                          className="min-h-[44px] w-full gap-1.5 bg-emerald-600 text-white hover:bg-emerald-500 dark:bg-emerald-600 dark:hover:bg-emerald-500 sm:w-auto"
                        >
                          {isBusy ? (
                            <Loader2 className="h-4 w-4 animate-spin" />
                          ) : (
                            <CheckCircle2 className="h-4 w-4" />
                          )}
                          <span>批准执行</span>
                        </Button>
                      </div>
                    ) : (
                      <div className="space-y-2 rounded-lg border border-rose-500/35 bg-rose-500/5 p-3">
                        <label className="flex flex-col gap-1 text-xs">
                          <span className="font-medium text-rose-700 dark:text-rose-300">
                            拒绝理由（可选，将反馈给外部客户端）
                          </span>
                          <input
                            type="text"
                            value={rejectReasonDraft}
                            onChange={(e) => setRejectReasonDraft(e.target.value)}
                            placeholder="例如：生产高峰期禁止重启 Nginx，请改在维护窗口提交"
                            data-testid={`external-approval-reject-reason-${item.id}`}
                            className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                          />
                        </label>
                        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
                          <Button
                            type="button"
                            variant="outline"
                            disabled={isBusy}
                            onClick={() => {
                              setRejectingId(null);
                              setRejectReasonDraft("");
                            }}
                            className="min-h-[44px] w-full sm:w-auto"
                          >
                            取消
                          </Button>
                          <Button
                            type="button"
                            variant="destructive"
                            disabled={isBusy}
                            onClick={() => void handleConfirmReject(item)}
                            data-testid={`external-approval-reject-confirm-${item.id}`}
                            className="min-h-[44px] w-full gap-1.5 sm:w-auto"
                          >
                            {isBusy && (
                              <Loader2 className="h-4 w-4 animate-spin" />
                            )}
                            <span>确认拒绝</span>
                          </Button>
                        </div>
                      </div>
                    )}
                  </div>
                ) : (
                  <div className="mt-3 flex justify-end border-t border-border/70 pt-3">
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() =>
                        onOpenSnapshot(externalDtoToCommandExecution(item))
                      }
                      data-testid={`external-approval-snapshot-${item.id}`}
                      className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[36px]"
                    >
                      <Eye className="h-3.5 w-3.5" />
                      <span>查看执行快照</span>
                    </Button>
                  </div>
                )}
              </article>
            );
          })}
        </div>
      )}
    </div>
  );
}
