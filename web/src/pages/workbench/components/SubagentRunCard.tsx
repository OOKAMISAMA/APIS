import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import {
  AlertTriangle,
  BookOpen,
  Bot,
  Check,
  ChevronDown,
  ChevronUp,
  Clock,
  Copy,
  Cpu,
  ExternalLink,
  Loader2,
  RefreshCw,
  ShieldAlert,
  Square,
  Terminal,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import {
  api,
  APIError,
  type CommandExecutionDTO,
  type TriageExecutionDTO,
  type TriageRunDetailResponse,
} from "@/lib/api";
import { getNodeColorCapsule, SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { copyToClipboard, formatDurationMs } from "@/pages/audit/auditUtils";
import {
  formatSubagentTokenTotal,
  getSubagentCancelTargetId,
  getSubagentStatusMeta,
  isTerminalSubagentCardStatus,
  mergeLiveProgressIntoSubagentModel,
  type SubagentRunCardModel,
} from "@/pages/workbench/subagentToolCard";
import {
  clampNonNegativeMs,
  computeCardElapsedMs,
  formatCardDuration,
} from "@/pages/workbench/timing";
import type { ToolCardItem, WorkbenchNode } from "@/pages/workbench/types";
import { findSubagentProgress } from "@/stores/sseSubagentProgress";
import { useSSEStore } from "@/stores/sseStore";

interface SubagentRunCardProps {
  card: ToolCardItem;
  nodeById: Record<string, WorkbenchNode>;
  highlighted?: boolean;
  highlightTone?: "primary" | "amber";
  onCancelTask: (taskId: string) => Promise<void>;
  onOpenExecutionSnapshot?: (exec: CommandExecutionDTO) => void;
}

function triageExecToCommandDTO(
  exec: TriageExecutionDTO,
  sessionId: string
): CommandExecutionDTO {
  const isBlocked = exec.status === "blocked";
  return {
    id: exec.id,
    session_id: sessionId,
    node_id: exec.node_id,
    original_command: exec.command,
    final_command: exec.command,
    risk_level: exec.risk_level,
    trigger_type: isBlocked ? "rejected" : "l1_auto",
    reject_reason: isBlocked ? exec.guard_reason : undefined,
    status: exec.status,
    exit_code: exec.exit_code ?? null,
    output_text: exec.output_text,
    truncated: exec.output_truncated,
    duration_ms: exec.duration_ms,
    started_at: exec.started_at ?? null,
    created_at: exec.created_at,
    origin_kind: "web_subagent",
    tool_name: "execute_command",
    approval_mode: isBlocked ? "blocked" : "none_l1",
    triage_run_id: exec.triage_run_id,
  };
}

function getStepExecBadge(exec: TriageExecutionDTO): {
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
  if (exec.status === "failed" || (typeof exec.exit_code === "number" && exec.exit_code !== 0)) {
    return {
      label: typeof exec.exit_code === "number" ? `Exit ${exec.exit_code}` : "执行失败",
      badgeClass: SEMANTIC_STYLES.rose.badge,
    };
  }
  return {
    label: typeof exec.exit_code === "number" ? `Exit ${exec.exit_code}` : "Exit 0",
    badgeClass: SEMANTIC_STYLES.emerald.badge,
  };
}

export const SubagentRunCard: React.FC<SubagentRunCardProps> = ({
  card,
  nodeById,
  highlighted = false,
  highlightTone = "primary",
  onCancelTask,
  onOpenExecutionSnapshot,
}) => {
  const [expanded, setExpanded] = useState(false);
  const [canceling, setCanceling] = useState(false);
  const [detail, setDetail] = useState<TriageRunDetailResponse | null>(null);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [detailError, setDetailError] = useState<string | null>(null);
  const [copiedActionIdx, setCopiedActionIdx] = useState<number | null>(null);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
    };
  }, []);

  const baseModel: SubagentRunCardModel = useMemo(
    () =>
      card.subagentRun ?? {
        toolName: "spawn_readonly_subagent",
        toolCallId: card.toolCallId || card.taskId,
        triageId: "",
        status: card.status === "running" ? "running" : card.status === "failed" ? "failed" : card.status === "canceled" ? "canceled" : "completed",
        objective: card.finalCommand || "",
        nodeIds: card.nodeId ? [card.nodeId] : [],
        skillSlugs: [],
        stepsUsed: 0,
        maxSteps: 6,
        execCount: 0,
        evidenceExecIds: [],
        summaryMarkdown: card.outputText || "",
        suggestedActions: [],
        durationMs: card.durationMs || 0,
      },
    [card]
  );

  // Subscribe to unified sseStore subagent progress slice for this card.
  const liveProgress = useSSEStore((s) =>
    findSubagentProgress(
      s.subagentProgressByKey,
      baseModel.toolCallId,
      baseModel.triageId
    )
  );

  const model = useMemo(() => {
    const merged = mergeLiveProgressIntoSubagentModel(baseModel, liveProgress);
    if (!detail) return merged;
    return {
      ...merged,
      triageId: merged.triageId || detail.id,
      objective: merged.objective || detail.objective,
      nodeIds: merged.nodeIds.length > 0 ? merged.nodeIds : detail.node_ids,
      skillSlugs:
        merged.skillSlugs.length > 0 ? merged.skillSlugs : detail.skill_slugs,
      stepsUsed: Math.max(merged.stepsUsed, detail.steps_used),
      maxSteps: Math.max(merged.maxSteps, detail.max_steps),
      execCount: Math.max(merged.execCount, detail.executions?.length ?? 0),
      summaryMarkdown: merged.summaryMarkdown || detail.summary_markdown || "",
      suggestedActions:
        merged.suggestedActions.length > 0
          ? merged.suggestedActions
          : (detail.suggested_actions ?? []),
      tokenUsage: merged.tokenUsage ?? detail.token_usage ?? null,
      durationMs: Math.max(merged.durationMs, detail.duration_ms || 0),
      error: merged.error || detail.error_message || undefined,
    };
  }, [baseModel, liveProgress, detail]);

  const statusMeta = getSubagentStatusMeta(model.status);
  const isRunning = model.status === "running";
  const cancelTargetId = getSubagentCancelTargetId({
    toolCallId: model.toolCallId || card.toolCallId,
    subagentRun: model,
  });

  // Live timer while running
  const [, setTickNow] = useState<number>(() => Date.now());
  useEffect(() => {
    if (!isRunning) return undefined;
    setTickNow(Date.now());
    const timer = setInterval(() => setTickNow(Date.now()), 250);
    return () => clearInterval(timer);
  }, [isRunning]);

  const displayDurationMs = useMemo(() => {
    if (!isRunning) {
      return clampNonNegativeMs(model.durationMs || card.durationMs);
    }
    const elapsed = computeCardElapsedMs({
      status: "running",
      startedAtMs: card.startedAtMs,
      durationMs: Math.max(model.durationMs, card.durationMs),
    });
    return Math.max(elapsed, clampNonNegativeMs(model.durationMs));
  }, [isRunning, model.durationMs, card.durationMs, card.startedAtMs]);

  const fetchRunDetail = useCallback(
    async (triageId: string, signal?: AbortSignal) => {
      if (!triageId) return;
      setLoadingDetail(true);
      setDetailError(null);
      try {
        const res = await api.triages.get(triageId, signal);
        if (!signal?.aborted) {
          setDetail(res);
        }
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") return;
        if (!signal?.aborted) {
          setDetailError(
            err instanceof APIError ? err.message : "加载子代理取证步骤失败"
          );
        }
      } finally {
        if (!signal?.aborted) {
          setLoadingDetail(false);
        }
      }
    },
    []
  );

  // Lazily fetch step-level executions when expanded; re-fetch once when transitioning to terminal.
  const lastFetchedStatusRef = useRef<string | null>(null);
  useEffect(() => {
    if (!expanded || !model.triageId) return undefined;
    const shouldFetch =
      !detail ||
      detail.id !== model.triageId ||
      (isTerminalSubagentCardStatus(model.status) &&
        lastFetchedStatusRef.current !== model.status);
    if (!shouldFetch) return undefined;

    lastFetchedStatusRef.current = model.status;
    const controller = new AbortController();
    void fetchRunDetail(model.triageId, controller.signal);
    return () => controller.abort();
  }, [expanded, model.triageId, model.status, detail, fetchRunDetail]);

  const handleAbort = async () => {
    if (!cancelTargetId || canceling) return;
    setCanceling(true);
    try {
      await onCancelTask(cancelTargetId);
    } finally {
      setCanceling(false);
    }
  };

  const handleCopyAction = async (cmd: string, idx: number) => {
    if (!cmd) return;
    const ok = await copyToClipboard(cmd);
    if (ok) {
      setCopiedActionIdx(idx);
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      copyTimerRef.current = setTimeout(() => setCopiedActionIdx(null), 1800);
    }
  };

  const tokenTotalLabel = formatSubagentTokenTotal(model.tokenUsage);
  const executions = detail?.executions ?? [];
  const stepLabel =
    model.maxSteps > 0
      ? `第 ${model.stepsUsed}/${model.maxSteps} 步`
      : `${model.stepsUsed} 步`;
  const borderAccentClass =
    model.status === "running"
      ? "border-blue-500/45 border-l-blue-500 bg-blue-500/[0.04] dark:bg-blue-950/20"
      : model.status === "completed"
        ? "border-emerald-500/40 border-l-emerald-500 bg-emerald-500/[0.04] dark:bg-emerald-950/20"
        : model.status === "partial"
          ? "border-amber-500/45 border-l-amber-500 bg-amber-500/[0.05] dark:bg-amber-950/20"
          : "border-rose-500/45 border-l-rose-500 bg-rose-500/[0.05] dark:bg-rose-950/20";

  return (
    <article
      data-testid={`subagent-run-card-${card.taskId}`}
      data-tool-name="spawn_readonly_subagent"
      data-subagent-status={model.status}
      data-triage-id={model.triageId || undefined}
      className={cn(
        "min-w-0 max-w-full overflow-hidden rounded-xl border border-l-4 transition-all",
        borderAccentClass,
        highlighted &&
          (highlightTone === "primary"
            ? "ring-2 ring-primary/70 ring-offset-2 ring-offset-background"
            : "ring-2 ring-amber-400 ring-offset-2 ring-offset-background")
      )}
    >
      {/* Collapsed / Header Region */}
      <div className="space-y-2.5 px-3.5 py-3">
        <div className="flex flex-wrap items-start justify-between gap-2">
          <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
            {/* Role Tag */}
            <span className="inline-flex items-center gap-1 rounded-full border border-border bg-card px-2 py-0.5 text-[11px] font-semibold text-foreground">
              <Bot className="h-3.5 w-3.5 shrink-0 text-primary" aria-hidden="true" />
              <span>L1 只读子代理</span>
            </span>

            {/* Semantic Status + Live Steps Capsule */}
            <span
              data-testid={`subagent-status-badge-${card.taskId}`}
              className={cn(
                "inline-flex items-center gap-1.5 whitespace-nowrap rounded-full px-2.5 py-0.5 text-[11px] font-semibold",
                statusMeta.style.badge
              )}
            >
              <span
                className={cn(
                  "h-2 w-2 shrink-0 rounded-full",
                  statusMeta.style.dot,
                  statusMeta.pulse && "animate-pulse"
                )}
              />
              <span>{statusMeta.label}</span>
              <span className="font-mono opacity-85">· {stepLabel}</span>
            </span>

            {/* L1 Command Count */}
            <span
              data-testid={`subagent-exec-count-${card.taskId}`}
              className="inline-flex items-center gap-1 rounded-md border border-border/80 bg-card/80 px-2 py-0.5 font-mono text-[11px] text-muted-foreground"
            >
              <Terminal className="h-3 w-3 shrink-0" aria-hidden="true" />
              <span>{model.execCount} 条 L1 命令</span>
            </span>

            {/* Duration */}
            <span
              data-testid={`subagent-duration-${card.taskId}`}
              className="inline-flex items-center gap-1 font-mono text-[11px] text-muted-foreground"
            >
              <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
              <span>{formatCardDuration(displayDurationMs)}</span>
            </span>

            {tokenTotalLabel && (
              <span className="hidden items-center gap-1 font-mono text-[11px] text-muted-foreground sm:inline-flex">
                <Cpu className="h-3 w-3 shrink-0" aria-hidden="true" />
                <span>{tokenTotalLabel} tokens</span>
              </span>
            )}
          </div>

          {/* Right Controls: Running Single-Card Abort + Expand/Collapse */}
          <div className="flex shrink-0 flex-wrap items-center gap-1.5">
            {isRunning && cancelTargetId && (
              <button
                type="button"
                disabled={canceling}
                onClick={() => void handleAbort()}
                data-testid={`subagent-abort-btn-${card.taskId}`}
                className="inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-lg border border-rose-500/50 bg-rose-600 px-3 text-xs font-semibold text-white transition-colors hover:bg-rose-500 disabled:opacity-50 md:min-h-[30px] md:px-2.5 md:text-[11px]"
              >
                {canceling ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                ) : (
                  <Square className="h-3 w-3 fill-current" aria-hidden="true" />
                )}
                <span>中止</span>
              </button>
            )}

            <button
              type="button"
              aria-expanded={expanded}
              onClick={() => setExpanded((prev) => !prev)}
              data-testid={`subagent-toggle-btn-${card.taskId}`}
              className="inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-lg border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[30px] md:px-2.5 md:text-[11px]"
            >
              {expanded ? (
                <>
                  <ChevronUp className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>收起详情</span>
                </>
              ) : (
                <>
                  <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
                  <span>展开取证</span>
                </>
              )}
            </button>
          </div>
        </div>

        {/* Objective Summary */}
        {model.objective && (
          <p
            data-testid={`subagent-objective-${card.taskId}`}
            title={model.objective}
            className="line-clamp-2 break-words text-xs font-medium leading-relaxed text-foreground [overflow-wrap:anywhere]"
          >
            {model.objective}
          </p>
        )}

        {/* Bound Nodes Multi-Color Capsules + Live Running Hint */}
        <div className="flex flex-wrap items-center gap-1.5">
          {model.nodeIds.map((nid) => {
            const node = nodeById[nid];
            const capsule = getNodeColorCapsule(
              node?.colorToken,
              nid,
              node?.status
            );
            return (
              <span
                key={nid}
                data-testid={`subagent-node-capsule-${nid}`}
                title={`${node?.name || nid} (${nid})`}
                className={cn(
                  "inline-flex max-w-[180px] items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium",
                  capsule.pill
                )}
              >
                <span
                  className={cn("h-1.5 w-1.5 shrink-0 rounded-full", capsule.dot)}
                />
                <span className="truncate">{node?.name || nid}</span>
              </span>
            );
          })}

          {model.triageId && (
            <Link
              to={`/audit?tab=triage&run=${encodeURIComponent(model.triageId)}`}
              data-testid={`subagent-audit-link-${card.taskId}`}
              className="inline-flex items-center gap-1 rounded-md border border-border/80 bg-card/80 px-2 py-0.5 font-mono text-[10px] text-muted-foreground transition-colors hover:border-primary/40 hover:text-foreground"
            >
              <span>{model.triageId}</span>
              <ExternalLink className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
            </Link>
          )}
        </div>

        {/* Running Latest Command Preview Bar */}
        {isRunning && model.latestCommand && (
          <div
            data-testid={`subagent-live-cmd-${card.taskId}`}
            className="flex min-w-0 items-center gap-2 rounded-lg border border-blue-500/30 bg-slate-950/95 px-2.5 py-1.5 text-slate-100"
          >
            <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-blue-400" />
            {model.latestNodeId && (
              <span className="shrink-0 font-mono text-[10px] text-blue-300">
                [{nodeById[model.latestNodeId]?.name || model.latestNodeId}]
              </span>
            )}
            <div className="min-w-0 flex-1 overflow-x-auto">
              <code className="whitespace-pre font-mono text-[11px] text-slate-100">
                $ {model.latestCommand}
              </code>
            </div>
          </div>
        )}

        {/* Mild Error / Abort Notice in collapsed view */}
        {(model.status === "failed" || model.status === "canceled") &&
          (model.note || model.error) && (
            <div
              data-testid={`subagent-error-note-${card.taskId}`}
              className="flex items-start gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-2 text-xs text-rose-700 dark:text-rose-300"
            >
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                {model.note || model.error}
              </span>
            </div>
          )}
      </div>

      {/* Expanded Region: Skills, Step Commands, Token Breakdown, SafeMarkdown Summary, Suggested Actions */}
      {expanded && (
        <div
          data-testid={`subagent-expanded-body-${card.taskId}`}
          className="space-y-4 border-t border-border/70 bg-card/90 px-3.5 py-3.5"
        >
          {/* Preloaded Skills + Token Usage Bar */}
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
            <div className="flex flex-wrap items-center gap-1.5">
              {model.skillSlugs.length > 0 ? (
                <>
                  <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
                    <BookOpen className="h-3.5 w-3.5" aria-hidden="true" />
                    预加载技能:
                  </span>
                  {model.skillSlugs.map((slug) => (
                    <span
                      key={slug}
                      data-testid={`subagent-skill-badge-${slug}`}
                      className="inline-flex items-center rounded-full border border-emerald-500/35 bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] font-medium text-emerald-700 dark:text-emerald-300"
                    >
                      {slug}
                    </span>
                  ))}
                </>
              ) : (
                <span className="text-[11px] text-muted-foreground">
                  未指定预加载 Ops Skill
                </span>
              )}
            </div>

            {model.tokenUsage && (
              <div
                data-testid={`subagent-token-usage-${card.taskId}`}
                className="flex flex-wrap items-center gap-2 font-mono text-[11px] text-muted-foreground"
              >
                <span>Prompt {model.tokenUsage.prompt_tokens.toLocaleString()}</span>
                <span>·</span>
                <span>
                  Completion {model.tokenUsage.completion_tokens.toLocaleString()}
                </span>
                {model.tokenUsage.cached_tokens > 0 && (
                  <>
                    <span>·</span>
                    <span className="text-emerald-700 dark:text-emerald-300">
                      Cached {model.tokenUsage.cached_tokens.toLocaleString()}
                    </span>
                  </>
                )}
              </div>
            )}
          </div>

          {/* Step-by-Step L1 / Blocked Command List */}
          <div className="space-y-2">
            <div className="flex items-center justify-between gap-2">
              <h4 className="text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                内部只读取证步骤（{executions.length || model.execCount} 条）
              </h4>
              {model.triageId && (
                <button
                  type="button"
                  disabled={loadingDetail}
                  onClick={() => void fetchRunDetail(model.triageId)}
                  className="inline-flex min-h-[44px] items-center gap-1 rounded border border-border bg-background px-2.5 py-1 text-[11px] text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 sm:min-h-0 md:px-2 md:py-0.5"
                >
                  <RefreshCw
                    className={cn("h-3 w-3", loadingDetail && "animate-spin")}
                  />
                  <span>刷新步骤</span>
                </button>
              )}
            </div>

            {loadingDetail && executions.length === 0 ? (
              <div className="flex items-center gap-2 rounded-lg border border-border bg-background/60 px-3 py-3 text-xs text-muted-foreground">
                <Loader2 className="h-3.5 w-3.5 animate-spin text-primary" />
                <span>正在加载内部 L1 命令执行快照...</span>
              </div>
            ) : detailError ? (
              <div className="flex items-center justify-between gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300">
                <span>{detailError}</span>
                {model.triageId && (
                  <button
                    type="button"
                    onClick={() => void fetchRunDetail(model.triageId)}
                    className="inline-flex min-h-[44px] shrink-0 items-center font-medium underline sm:min-h-0"
                  >
                    重试
                  </button>
                )}
              </div>
            ) : executions.length > 0 ? (
              <div
                data-testid={`subagent-steps-list-${card.taskId}`}
                className="divide-y divide-border/70 overflow-hidden rounded-lg border border-border bg-background/70"
              >
                {executions.map((exec) => {
                  const node = nodeById[exec.node_id];
                  const capsule = getNodeColorCapsule(
                    node?.colorToken,
                    exec.node_id,
                    node?.status
                  );
                  const badge = getStepExecBadge(exec);
                  return (
                    <button
                      key={exec.id}
                      type="button"
                      onClick={() =>
                        onOpenExecutionSnapshot?.(
                          triageExecToCommandDTO(exec, card.sessionId)
                        )
                      }
                      data-testid={`subagent-step-exec-${exec.id}`}
                      className="flex min-h-[44px] w-full min-w-0 flex-col gap-1.5 px-3 py-2 text-left transition-colors hover:bg-accent/60 sm:min-h-0 sm:flex-row sm:items-center sm:justify-between"
                    >
                      <div className="flex min-w-0 flex-1 items-center gap-1.5">
                        <span className="shrink-0 font-mono text-[10px] text-muted-foreground">
                          #{exec.step_index}
                        </span>
                        <span
                          className={cn(
                            "inline-flex max-w-[130px] shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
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
                            {node?.name || exec.node_id}
                          </span>
                        </span>
                        <div className="apis-terminal-scroll min-w-0 flex-1 overflow-x-auto">
                          <code className="whitespace-nowrap font-mono text-[11px] text-foreground">
                            $ {exec.command}
                          </code>
                        </div>
                      </div>

                      <div className="flex shrink-0 items-center gap-2">
                        <span className="font-mono text-[10px] text-muted-foreground">
                          {formatDurationMs(exec.duration_ms)}
                        </span>
                        <span
                          className={cn(
                            "inline-flex items-center rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold",
                            badge.badgeClass
                          )}
                        >
                          {badge.label}
                        </span>
                      </div>
                    </button>
                  );
                })}
              </div>
            ) : (
              <p className="rounded-lg border border-dashed border-border px-3 py-2.5 text-xs text-muted-foreground">
                {isRunning
                  ? "子代理正在编排只读命令，稍后刷新可查看已落库步骤快照。"
                  : "暂无已落库的 L1 命令执行快照。"}
              </p>
            )}
          </div>

          {/* SafeMarkdown Forensic Summary */}
          {(model.summaryMarkdown || model.summaryPreview) && (
            <div className="space-y-1.5">
              <h4 className="text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                结构化取证摘要
              </h4>
              <div
                data-testid={`subagent-summary-markdown-${card.taskId}`}
                className="rounded-lg border border-border bg-background/80 px-3.5 py-3"
              >
                <SafeMarkdown
                  content={model.summaryMarkdown || model.summaryPreview || ""}
                  size="xs"
                />
              </div>
            </div>
          )}

          {/* Read-only Suggested Remediation Actions */}
          {model.suggestedActions.length > 0 && (
            <div className="space-y-2">
              <div className="flex items-center gap-1.5">
                <ShieldAlert
                  className="h-3.5 w-3.5 text-amber-600 dark:text-amber-400"
                  aria-hidden="true"
                />
                <h4 className="text-[11px] font-semibold uppercase tracking-wider text-amber-700 dark:text-amber-300">
                  只读建议修复操作（未自动执行）
                </h4>
              </div>

              <div
                data-testid={`subagent-suggested-actions-${card.taskId}`}
                className="space-y-2"
              >
                {model.suggestedActions.map((act, idx) => {
                  const node = nodeById[act.node_id];
                  const capsule = getNodeColorCapsule(
                    node?.colorToken,
                    act.node_id,
                    node?.status
                  );
                  return (
                    <div
                      key={`${act.node_id}-${idx}`}
                      className="min-w-0 max-w-full overflow-hidden rounded-lg border border-amber-500/35 bg-amber-500/[0.04] p-2.5"
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex flex-wrap items-center gap-1.5">
                          {act.node_id && (
                            <span
                              className={cn(
                                "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
                                capsule.pill
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 rounded-full",
                                  capsule.dot
                                )}
                              />
                              <span>{node?.name || act.node_id}</span>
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
                            onClick={() => void handleCopyAction(act.command, idx)}
                            className="inline-flex min-h-[44px] items-center gap-1 rounded border border-border bg-card px-2.5 py-1 text-[10px] font-medium text-muted-foreground hover:text-foreground sm:min-h-0 md:min-h-[28px] md:px-2 md:py-0.5"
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
                                <span>复制命令</span>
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
                        <div className="apis-terminal-scroll mt-1.5 min-w-0 max-w-full overflow-x-auto rounded-md border border-slate-800 bg-slate-950 px-2.5 py-2">
                          <pre className="m-0 whitespace-pre font-mono text-xs text-slate-100">
                            <code>$ {act.command}</code>
                          </pre>
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      )}
    </article>
  );
};
