import { useCallback, useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertTriangle,
  ArrowRightLeft,
  BookOpen,
  Bot,
  CalendarClock,
  Check,
  Clock,
  Copy,
  Cpu,
  Loader2,
  RefreshCw,
  ShieldAlert,
  Square,
  Timer,
  X,
  XCircle,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type CommandExecutionDTO,
  type NodeDTO,
  type TriageExecutionDTO,
  type TriageRunDetailResponse,
  type TriageRunDTO,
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
} from "./auditUtils";
import {
  canCancelTriageRun,
  canHandoffTriageRun,
  createLatestRequestGuard,
  formatCompactTokens,
  getTriageOriginMeta,
  getTriageSeverityMeta,
  getTriageStatusMeta,
  getTriageTotalTokens,
  resolveDrawerActiveDetail,
  resolveHandoffTargetUrl,
  shouldApplyTriageDrawerMutation,
  triageExecutionToCommandExecutionDTO,
} from "./triageHelpers";

interface TriageRunDrawerProps {
  triageId: string | null;
  initialRun?: TriageRunDTO | null;
  nodesMap: Record<string, NodeDTO>;
  /** When a nested ExecutionSnapshotDrawer is open on top, suppress Escape closing this drawer. */
  isChildDrawerOpen?: boolean;
  onClose: () => void;
  onOpenExecutionSnapshot: (exec: CommandExecutionDTO) => void;
  onRunMutated?: () => void;
}

function getStepStatusMeta(exec: TriageExecutionDTO): {
  label: string;
  badgeClass: string;
} {
  if (exec.status === "blocked") {
    return { label: "策略阻断", badgeClass: SEMANTIC_STYLES.rose.badge };
  }
  if (exec.status === "running") {
    return { label: "执行中", badgeClass: SEMANTIC_STYLES.blue.badge };
  }
  if (exec.status === "canceled") {
    return { label: "已中止", badgeClass: SEMANTIC_STYLES.rose.badge };
  }
  if (
    exec.status === "failed" ||
    (typeof exec.exit_code === "number" && exec.exit_code !== 0)
  ) {
    return {
      label:
        typeof exec.exit_code === "number" ? `Exit ${exec.exit_code}` : "失败",
      badgeClass: SEMANTIC_STYLES.rose.badge,
    };
  }
  return {
    label:
      typeof exec.exit_code === "number" ? `Exit ${exec.exit_code}` : "Exit 0",
    badgeClass: SEMANTIC_STYLES.emerald.badge,
  };
}

export function TriageRunDrawer({
  triageId,
  initialRun = null,
  nodesMap,
  isChildDrawerOpen = false,
  onClose,
  onOpenExecutionSnapshot,
  onRunMutated,
}: TriageRunDrawerProps) {
  const navigate = useNavigate();
  const [detail, setDetail] = useState<TriageRunDetailResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [canceling, setCanceling] = useState(false);
  const [handingOff, setHandingOff] = useState(false);
  const [actionFeedback, setActionFeedback] = useState<{
    tone: "emerald" | "amber" | "rose";
    message: string;
  } | null>(null);
  const [copiedActionIdx, setCopiedActionIdx] = useState<number | null>(null);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const mountedRef = useRef(true);
  const detailGuardRef = useRef(createLatestRequestGuard());
  const currentTriageIdRef = useRef<string | null>(triageId);
  const isOpenRef = useRef<boolean>(Boolean(triageId));

  currentTriageIdRef.current = triageId;
  isOpenRef.current = Boolean(triageId);

  useEffect(() => {
    mountedRef.current = true;
    const guard = detailGuardRef.current;
    return () => {
      mountedRef.current = false;
      isOpenRef.current = false;
      currentTriageIdRef.current = null;
      guard.dispose();
      if (copyTimerRef.current) {
        clearTimeout(copyTimerRef.current);
        copyTimerRef.current = null;
      }
    };
  }, []);

  const loadDetail = useCallback(async (id: string) => {
    const guard = detailGuardRef.current;
    if (!mountedRef.current || guard.isDisposed()) return;
    const { seq, signal } = guard.start();
    setLoading(true);
    setError(null);
    try {
      const res = await api.triages.get(id, signal);
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setDetail(res);
      }
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setError(
          err instanceof APIError ? err.message : "加载自主排障轨迹详情失败"
        );
      }
    } finally {
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    const guard = detailGuardRef.current;
    setActionFeedback(null);
    setCopiedActionIdx(null);
    if (copyTimerRef.current) {
      clearTimeout(copyTimerRef.current);
      copyTimerRef.current = null;
    }
    setCanceling(false);
    setHandingOff(false);
    if (!triageId) {
      guard.cancelAll();
      setDetail(null);
      setError(null);
      setLoading(false);
      return;
    }
    setDetail(null);
    void loadDetail(triageId);
    return () => guard.cancelAll();
  }, [triageId, loadDetail]);

  // Escape closes TriageRunDrawer ONLY when no child ExecutionSnapshotDrawer is open on top.
  useEffect(() => {
    if (!triageId) return undefined;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !isChildDrawerOpen) {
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
  }, [triageId, isChildDrawerOpen, onClose]);

  if (!triageId) return null;

  // M-04: Never let run A's stale detail render on the first frame when triageId switches A -> B.
  const activeDetail = resolveDrawerActiveDetail(detail, triageId);
  const run: TriageRunDTO | null =
    activeDetail?.run ?? activeDetail ?? initialRun ?? null;
  const executions = activeDetail?.executions ?? [];
  const statusMeta = getTriageStatusMeta(run?.status ?? "running");
  const originMeta = getTriageOriginMeta(run?.origin_kind);
  const severityMeta = getTriageSeverityMeta(run?.severity);
  const canHandoff = canHandoffTriageRun(run?.status);
  const canCancel = canCancelTriageRun(run?.status);
  const totalTokens = getTriageTotalTokens(run?.token_usage);

  const handleCancelRun = async () => {
    const targetId = triageId;
    if (!targetId || canceling) return;
    setCanceling(true);
    setActionFeedback(null);
    try {
      await api.triages.cancel(targetId);
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        onRunMutated?.();
        setActionFeedback({
          tone: "amber",
          message: "已发送中止指令，排障任务已终止。",
        });
        await loadDetail(targetId);
      }
    } catch (err) {
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        setActionFeedback({
          tone: "rose",
          message:
            err instanceof APIError ? err.message : "中止排障任务失败，请重试",
        });
      }
    } finally {
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        setCanceling(false);
      }
    }
  };

  const handleHandoff = async () => {
    const targetId = triageId;
    if (!targetId || !canHandoff || handingOff) return;
    setHandingOff(true);
    setActionFeedback(null);
    try {
      const res = await api.triages.handoff(targetId);
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        onRunMutated?.();
        const targetUrl = resolveHandoffTargetUrl(res);
        onClose();
        navigate(targetUrl);
      }
    } catch (err) {
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        setActionFeedback({
          tone: "rose",
          message:
            err instanceof APIError ? err.message : "转入工作台修复失败，请重试",
        });
      }
    } finally {
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        setHandingOff(false);
      }
    }
  };

  const handleCopyAction = async (cmd: string, idx: number) => {
    const targetId = triageId;
    if (!cmd || !targetId) return;
    const ok = await copyToClipboard(cmd);
    if (
      !ok ||
      !mountedRef.current ||
      !shouldApplyTriageDrawerMutation(
        isOpenRef.current,
        currentTriageIdRef.current,
        targetId
      )
    ) {
      return;
    }
    setCopiedActionIdx(idx);
    if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
    copyTimerRef.current = setTimeout(() => {
      if (
        mountedRef.current &&
        shouldApplyTriageDrawerMutation(
          isOpenRef.current,
          currentTriageIdRef.current,
          targetId
        )
      ) {
        setCopiedActionIdx(null);
      }
      copyTimerRef.current = null;
    }, 1800);
  };

  return (
    <div
      className="fixed inset-0 z-40 flex justify-end"
      role="dialog"
      aria-modal="true"
      aria-label="自主排障轨迹详情抽屉"
      data-testid="triage-run-drawer"
    >
      {/* Backdrop */}
      <div
        onClick={onClose}
        data-testid="triage-drawer-backdrop"
        className="fixed inset-0 bg-slate-950/70 backdrop-blur-sm transition-opacity"
      />

      {/* Slide-Over Panel */}
      <div className="relative z-10 flex h-full w-full min-w-0 max-w-full flex-col overflow-hidden border-l border-border bg-card shadow-2xl md:w-[680px]">
        {/* Header */}
        <div className="flex min-w-0 items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <Bot className="h-4 w-4 shrink-0 text-primary" aria-hidden="true" />
              <h2 className="truncate text-base font-semibold text-foreground">
                自主排障轨迹详情
              </h2>
              {loading && (
                <Loader2
                  className="h-3.5 w-3.5 shrink-0 animate-spin text-muted-foreground"
                  aria-label="正在加载详情"
                />
              )}
            </div>
            <p className="mt-1 truncate font-mono text-xs text-muted-foreground">
              ID: {triageId}
            </p>
          </div>

          <div className="flex shrink-0 items-center gap-1.5">
            <button
              type="button"
              onClick={() => void loadDetail(triageId)}
              disabled={loading}
              aria-label="刷新排障详情"
              className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[36px] md:min-w-[36px]"
            >
              <RefreshCw className={cn("h-4 w-4", loading && "animate-spin")} />
            </button>
            <button
              type="button"
              onClick={onClose}
              aria-label="关闭自主排障详情抽屉"
              data-testid="triage-drawer-close"
              className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:min-h-[36px] md:min-w-[36px]"
            >
              <X className="h-5 w-5" />
            </button>
          </div>
        </div>

        {/* Body */}
        <div className="min-w-0 flex-1 space-y-5 overflow-y-auto overflow-x-hidden px-4 py-4 sm:px-5">
          {error && (
            <div
              role="alert"
              className="flex min-w-0 items-center justify-between gap-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
            >
              <div className="flex min-w-0 items-center gap-2">
                <XCircle className="h-4 w-4 shrink-0" />
                <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                  {error}
                </span>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => void loadDetail(triageId)}
                className="min-h-[44px] shrink-0 border-rose-500/40 text-xs md:min-h-[34px]"
              >
                重试
              </Button>
            </div>
          )}

          {actionFeedback && (
            <div
              role="status"
              data-testid="triage-drawer-feedback"
              className={cn(
                "rounded-lg border px-3.5 py-2.5 text-xs",
                SEMANTIC_STYLES[actionFeedback.tone].bg,
                SEMANTIC_STYLES[actionFeedback.tone].border,
                SEMANTIC_STYLES[actionFeedback.tone].text
              )}
            >
              {actionFeedback.message}
            </div>
          )}

          {run && (
            <>
              {/* Metadata Card */}
              <section
                aria-label="排障任务元信息"
                className="min-w-0 max-w-full space-y-3 rounded-xl border border-border bg-background/60 p-3.5"
              >
                {/* Status + Origin + Actor + Steps */}
                <div className="flex flex-wrap items-center gap-2">
                  <span
                    data-testid="triage-drawer-status"
                    className={cn(
                      "inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-semibold",
                      statusMeta.style.badge
                    )}
                  >
                    <span
                      className={cn(
                        "h-2 w-2 rounded-full",
                        statusMeta.style.dot,
                        statusMeta.pulse && "animate-pulse"
                      )}
                    />
                    <span>{statusMeta.label}</span>
                  </span>

                  <span
                    data-testid="triage-drawer-origin"
                    className={cn(
                      "inline-flex items-center rounded-md px-2 py-0.5 text-xs font-medium",
                      originMeta.style.badge
                    )}
                  >
                    {originMeta.label}
                  </span>

                  {severityMeta && (
                    <span
                      data-testid="triage-drawer-severity"
                      className={cn(
                        "inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-xs font-semibold",
                        severityMeta.style.badge
                      )}
                    >
                      <span
                        className={cn(
                          "h-1.5 w-1.5 rounded-full",
                          severityMeta.style.dot
                        )}
                      />
                      <span>严重度：{severityMeta.label}</span>
                    </span>
                  )}

                  {run.cron_job_id && (
                    <span
                      data-testid="triage-drawer-cron-job-id"
                      className="inline-flex items-center gap-1 rounded border border-border bg-card px-2 py-0.5 font-mono text-[11px] text-muted-foreground"
                    >
                      <CalendarClock className="h-3 w-3 shrink-0" />
                      {run.cron_job_id}
                    </span>
                  )}

                  {run.actor_label && (
                    <span className="inline-flex items-center rounded border border-border bg-card px-2 py-0.5 font-mono text-[11px] font-semibold text-foreground">
                      {run.actor_label}
                    </span>
                  )}

                  <span className="inline-flex items-center rounded border border-border bg-muted/50 px-2 py-0.5 font-mono text-[11px] text-foreground">
                    步数 {run.steps_used}/{run.max_steps}
                  </span>

                  {run.model_id && (
                    <span className="inline-flex items-center rounded border border-border bg-card px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
                      {run.model_id}
                    </span>
                  )}
                </div>

                {/* Objective */}
                <div className="rounded-lg border border-border/70 bg-card/80 px-3 py-2.5">
                  <div className="text-[11px] font-medium text-muted-foreground">
                    排障目标
                  </div>
                  <p
                    data-testid="triage-drawer-objective"
                    className="mt-1 whitespace-pre-wrap break-words text-xs font-medium leading-relaxed text-foreground [overflow-wrap:anywhere]"
                  >
                    {run.objective}
                  </p>
                </div>

                {/* Target Nodes */}
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="text-[11px] text-muted-foreground">
                    目标节点 ({run.node_ids.length}):
                  </span>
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
                        title={`${nodeInfo?.name || nid} (${nid})`}
                        className={cn(
                          "inline-flex max-w-[180px] items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                          capsule.pill
                        )}
                      >
                        <span
                          className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)}
                        />
                        <span className="truncate">{nodeInfo?.name || nid}</span>
                      </span>
                    );
                  })}
                </div>

                {/* Preloaded Skills */}
                {run.skill_slugs && run.skill_slugs.length > 0 && (
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
                      <BookOpen className="h-3 w-3" />
                      预加载技能:
                    </span>
                    {run.skill_slugs.map((slug) => (
                      <span
                        key={slug}
                        className="inline-flex items-center rounded-full border border-emerald-500/35 bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] font-medium text-emerald-700 dark:text-emerald-300"
                      >
                        {slug}
                      </span>
                    ))}
                  </div>
                )}

                {/* Timing & Token Stats */}
                <div className="grid grid-cols-1 gap-2 border-t border-border/60 pt-3 text-xs text-muted-foreground sm:grid-cols-2">
                  <div className="flex items-center gap-1.5">
                    <Clock className="h-3.5 w-3.5 shrink-0" />
                    <span>开始时间：</span>
                    <span className="truncate font-mono text-foreground">
                      {formatAuditTimestamp(run.started_at || run.created_at)}
                    </span>
                  </div>
                  <div className="flex items-center gap-1.5">
                    <Timer className="h-3.5 w-3.5 shrink-0" />
                    <span>总耗时：</span>
                    <span className="font-mono text-foreground">
                      {formatDurationMs(run.duration_ms)}
                    </span>
                  </div>
                  <div className="flex flex-wrap items-center gap-1.5 sm:col-span-2">
                    <Cpu className="h-3.5 w-3.5 shrink-0" />
                    <span>Token 消耗：</span>
                    <span
                      data-testid="triage-drawer-tokens"
                      className="font-mono text-foreground"
                    >
                      共 {formatCompactTokens(totalTokens)}（Prompt{" "}
                      {(run.token_usage?.prompt_tokens ?? 0).toLocaleString()} /
                      Completion{" "}
                      {(run.token_usage?.completion_tokens ?? 0).toLocaleString()}
                      {(run.token_usage?.cached_tokens ?? 0) > 0
                        ? ` / Cached ${run.token_usage.cached_tokens.toLocaleString()}`
                        : ""}
                      ）
                    </span>
                  </div>
                </div>

                {/* Error Message */}
                {run.error_message && (
                  <div className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300">
                    <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                    <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                      {run.error_message}
                    </span>
                  </div>
                )}
              </section>

              {/* Step Executions Snapshot List */}
              <section className="min-w-0 max-w-full space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    步骤命令快照列表（{executions.length} 条）
                  </h3>
                  <span className="text-[11px] text-muted-foreground">
                    点击任意步骤查看完整命令与终端输出
                  </span>
                </div>

                {loading && executions.length === 0 ? (
                  <div className="flex items-center gap-2 rounded-lg border border-border bg-background/60 px-3.5 py-5 text-xs text-muted-foreground">
                    <Loader2 className="h-4 w-4 animate-spin text-primary" />
                    <span>正在加载全部 L1 / 拦截命令快照...</span>
                  </div>
                ) : executions.length === 0 ? (
                  <div className="rounded-lg border border-dashed border-border px-3.5 py-5 text-center text-xs text-muted-foreground">
                    本次自主排障暂未产生命令执行快照。
                  </div>
                ) : (
                  <div
                    data-testid="triage-drawer-executions"
                    className="divide-y divide-border/70 overflow-hidden rounded-xl border border-border bg-background/60"
                  >
                    {executions.map((exec) => {
                      const nodeInfo = nodesMap[exec.node_id];
                      const nodeName = nodeInfo?.name || exec.node_id;
                      const capsule = getNodeColorCapsule(
                        undefined,
                        exec.node_id,
                        nodeInfo?.status
                      );
                      const riskMeta = getRiskMeta(exec.risk_level);
                      const stepStatus = getStepStatusMeta(exec);

                      return (
                        <button
                          key={exec.id}
                          type="button"
                          onClick={() =>
                            onOpenExecutionSnapshot(
                              triageExecutionToCommandExecutionDTO(exec, run)
                            )
                          }
                          data-testid={`triage-drawer-exec-${exec.id}`}
                          className="flex min-h-[44px] w-full min-w-0 flex-col gap-2 px-3.5 py-3 text-left transition-colors hover:bg-accent/55 md:min-h-0"
                        >
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="font-mono text-[11px] font-semibold text-muted-foreground">
                                Step #{exec.step_index}
                              </span>
                              <span
                                className={cn(
                                  "inline-flex max-w-[160px] items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                                  capsule.pill
                                )}
                              >
                                <span
                                  className={cn(
                                    "h-1.5 w-1.5 shrink-0 rounded-full",
                                    capsule.dot
                                  )}
                                />
                                <span className="truncate">{nodeName}</span>
                              </span>
                              <span
                                className={cn(
                                  "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold",
                                  riskMeta.style.badge
                                )}
                              >
                                {riskMeta.level}
                              </span>
                            </div>

                            <div className="flex items-center gap-2">
                              <span className="font-mono text-[11px] text-muted-foreground">
                                {formatDurationMs(exec.duration_ms)}
                              </span>
                              <span
                                className={cn(
                                  "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                                  stepStatus.badgeClass
                                )}
                              >
                                {stepStatus.label}
                              </span>
                            </div>
                          </div>

                          <div className="apis-terminal-scroll min-w-0 max-w-full overflow-x-auto rounded-md border border-slate-800 bg-slate-950 px-2.5 py-1.5">
                            <code className="whitespace-pre font-mono text-xs text-slate-100">
                              <span className="select-none text-emerald-400">
                                ${" "}
                              </span>
                              {exec.command}
                            </code>
                          </div>

                          {exec.status === "blocked" && exec.guard_reason && (
                            <div className="text-[11px] text-rose-700 dark:text-rose-300">
                              风控拦截：{exec.guard_reason}
                            </div>
                          )}
                        </button>
                      );
                    })}
                  </div>
                )}
              </section>

              {/* Forensic Summary */}
              {run.summary_markdown && (
                <section className="min-w-0 max-w-full space-y-2">
                  <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    根因诊断摘要
                  </h3>
                  <div
                    data-testid="triage-drawer-summary"
                    className="rounded-xl border border-border bg-background/80 p-3.5"
                  >
                    <SafeMarkdown content={run.summary_markdown} size="sm" />
                  </div>
                </section>
              )}

              {/* Read-Only Suggested Actions */}
              {run.suggested_actions && run.suggested_actions.length > 0 && (
                <section className="min-w-0 max-w-full space-y-2">
                  <div className="flex items-center gap-1.5">
                    <ShieldAlert
                      className="h-4 w-4 text-amber-600 dark:text-amber-400"
                      aria-hidden="true"
                    />
                    <h3 className="text-xs font-semibold uppercase tracking-wider text-amber-700 dark:text-amber-300">
                      只读建议修复操作（未自动执行）
                    </h3>
                  </div>

                  <div
                    data-testid="triage-drawer-suggested-actions"
                    className="space-y-2.5"
                  >
                    {run.suggested_actions.map((act, idx) => {
                      const nodeInfo = nodesMap[act.node_id];
                      const capsule = getNodeColorCapsule(
                        undefined,
                        act.node_id,
                        nodeInfo?.status
                      );
                      return (
                        <div
                          key={`${act.node_id}-${idx}`}
                          className="min-w-0 max-w-full overflow-hidden rounded-xl border border-amber-500/35 bg-amber-500/[0.04] p-3"
                        >
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <div className="flex flex-wrap items-center gap-1.5">
                              {act.node_id && (
                                <span
                                  className={cn(
                                    "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                                    capsule.pill
                                  )}
                                >
                                  <span
                                    className={cn(
                                      "h-1.5 w-1.5 rounded-full",
                                      capsule.dot
                                    )}
                                  />
                                  <span>{nodeInfo?.name || act.node_id}</span>
                                </span>
                              )}
                              {act.risk_hint && (
                                <span className="rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 font-mono text-[10px] font-semibold text-amber-800 dark:text-amber-300">
                                  {act.risk_hint}
                                </span>
                              )}
                            </div>

                            {act.command && (
                              <button
                                type="button"
                                onClick={() =>
                                  void handleCopyAction(act.command, idx)
                                }
                                className="inline-flex min-h-[44px] items-center gap-1 rounded border border-border bg-card px-2.5 py-1 text-[11px] font-medium text-muted-foreground hover:text-foreground md:min-h-[28px] md:px-2 md:py-0.5"
                              >
                                {copiedActionIdx === idx ? (
                                  <>
                                    <Check className="h-3 w-3 text-emerald-600 dark:text-emerald-400" />
                                    <span className="text-emerald-700 dark:text-emerald-300">
                                      已复制
                                    </span>
                                  </>
                                ) : (
                                  <>
                                    <Copy className="h-3 w-3" />
                                    <span>复制</span>
                                  </>
                                )}
                              </button>
                            )}
                          </div>

                          {act.reason && (
                            <p className="mt-1.5 text-xs leading-relaxed text-foreground">
                              {act.reason}
                            </p>
                          )}

                          {act.command && (
                            <div className="apis-terminal-scroll mt-2 min-w-0 max-w-full overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 px-3 py-2">
                              <pre className="m-0 whitespace-pre font-mono text-xs text-slate-100">
                                <code>$ {act.command}</code>
                              </pre>
                            </div>
                          )}
                        </div>
                      );
                    })}
                  </div>
                </section>
              )}
            </>
          )}
        </div>

        {/* Footer */}
        <div className="flex flex-col gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-5">
          <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
            {canCancel && (
              <Button
                type="button"
                variant="destructive"
                disabled={canceling}
                onClick={() => void handleCancelRun()}
                data-testid="triage-drawer-cancel-btn"
                className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[38px]"
              >
                {canceling ? (
                  <Loader2 className="h-4 w-4 animate-spin" />
                ) : (
                  <Square className="h-3.5 w-3.5 fill-current" />
                )}
                <span>中止任务</span>
              </Button>
            )}

            <Button
              type="button"
              disabled={!canHandoff || handingOff}
              onClick={() => void handleHandoff()}
              title={
                canHandoff
                  ? "创建或复用绑定有效节点的工作台会话并带入只读诊断上下文"
                  : "仅支持对已完成（completed）或部分完成（partial）的排障任务发起转入修复"
              }
              data-testid="triage-drawer-handoff-btn"
              className="min-h-[44px] w-full gap-2 sm:w-auto md:min-h-[38px]"
            >
              {handingOff ? (
                <Loader2 className="h-4 w-4 animate-spin" />
              ) : (
                <ArrowRightLeft className="h-4 w-4" />
              )}
              <span>
                {run?.handoff_session_id ? "转入工作台修复（复用会话）" : "转入工作台修复"}
              </span>
            </Button>
          </div>

          <Button
            type="button"
            variant="outline"
            onClick={onClose}
            className="min-h-[44px] w-full sm:w-auto md:min-h-[38px]"
          >
            关闭
          </Button>
        </div>
      </div>
    </div>
  );
}
