import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  ArrowLeftRight,
  Ban,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Clock,
  Copy,
  Edit3,
  Info,
  Loader2,
  ShieldAlert,
  Sparkles,
  Square,
  Terminal,
  WifiOff,
  WrapText,
  X,
  XCircle,
  Zap,
} from "lucide-react";
import type { ApprovalDecisionRequest, CommandExecutionDTO } from "@/lib/api";
import { getNodeColorCapsule } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { AnsiOutput, splitOutputLines } from "@/pages/workbench/ansi";
import {
  analyzeCommandText,
  COMMAND_COLLAPSED_MAX_HEIGHT_PX,
  computeCommandTextareaRows,
  copyCommandText,
  resolveApprovalSubmission,
} from "@/pages/workbench/commandDisplay";
import {
  clampNonNegativeMs,
  computeCardElapsedMs,
  formatCardDuration,
} from "@/pages/workbench/timing";
import { LogInspectCard } from "@/pages/workbench/components/LogInspectCard";
import { SkillLoadCard } from "@/pages/workbench/components/SkillLoadCard";
import { SubagentRunCard } from "@/pages/workbench/components/SubagentRunCard";
import { isLogInspectCard } from "@/pages/workbench/logInspectToolCard";
import { isSkillLoadCard } from "@/pages/workbench/skillToolCard";
import { isSubagentRunCard } from "@/pages/workbench/subagentToolCard";
import {
  classifyAutoApproveNotice,
  findReviewingApproval,
  type ReviewingApprovalItem,
} from "@/pages/workbench/smartAutoModeHelpers";
import type { ToolCardItem, WorkbenchNode } from "@/pages/workbench/types";

interface ToolCallCardProps {
  card: ToolCardItem;
  node?: WorkbenchNode;
  nodeById?: Record<string, WorkbenchNode>;
  reviewingApprovalsByKey?: Readonly<Record<string, ReviewingApprovalItem>>;
  highlighted?: boolean;
  highlightTone?: "primary" | "amber";
  forceExpandOutputNonce?: number;
  onSubmitApproval: (
    taskId: string,
    decision: ApprovalDecisionRequest
  ) => Promise<void>;
  onCancelTask: (taskId: string) => Promise<void>;
  onOpenExecutionSnapshot?: (exec: CommandExecutionDTO) => void;
  onOpenLogPreviewById?: (
    attachmentId: string,
    options?: {
      filename?: string;
      highlightStartLine?: number;
      highlightEndLine?: number;
    }
  ) => void;
}

const formatDuration = formatCardDuration;

export const ToolCallCard: React.FC<ToolCallCardProps> = (props) => {
  if (isSkillLoadCard(props.card)) {
    return (
      <SkillLoadCard
        card={props.card}
        highlighted={props.highlighted}
        highlightTone={props.highlightTone}
      />
    );
  }
  if (isLogInspectCard(props.card)) {
    return (
      <LogInspectCard
        card={props.card}
        highlighted={props.highlighted}
        highlightTone={props.highlightTone}
        onOpenLogPreviewById={props.onOpenLogPreviewById}
      />
    );
  }
  if (isSubagentRunCard(props.card)) {
    return (
      <SubagentRunCard
        card={props.card}
        nodeById={props.nodeById ?? (props.node ? { [props.node.nodeId]: props.node } : {})}
        highlighted={props.highlighted}
        highlightTone={props.highlightTone}
        onCancelTask={props.onCancelTask}
        onOpenExecutionSnapshot={props.onOpenExecutionSnapshot}
      />
    );
  }
  return <CommandToolCallCard {...props} />;
};

const CommandToolCallCard: React.FC<ToolCallCardProps> = ({
  card,
  node,
  reviewingApprovalsByKey,
  highlighted = false,
  highlightTone = "amber",
  forceExpandOutputNonce,
  onSubmitApproval,
  onCancelTask,
}) => {
  const [editingCmd, setEditingCmd] = useState(false);
  const [cmdDraft, setCmdDraft] = useState(card.finalCommand);
  const [wrapCommand, setWrapCommand] = useState(true);
  const [commandExpanded, setCommandExpanded] = useState(false);
  const [commandOverflowsHeight, setCommandOverflowsHeight] = useState(false);
  const [copiedCommand, setCopiedCommand] = useState(false);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const commandViewportRef = useRef<HTMLDivElement | null>(null);

  const [rejectFormOpen, setRejectFormOpen] = useState(false);
  const [rejectReason, setRejectReason] = useState("");

  const [l3Confirmed, setL3Confirmed] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [reviewDetailExpanded, setReviewDetailExpanded] = useState(false);

  const commandMetrics = useMemo(
    () => analyzeCommandText(card.finalCommand),
    [card.finalCommand]
  );
  const editTextareaRows = useMemo(
    () => computeCommandTextareaRows(cmdDraft),
    [cmdDraft]
  );

  useEffect(() => {
    return () => {
      if (copyTimerRef.current) {
        clearTimeout(copyTimerRef.current);
      }
    };
  }, []);

  useEffect(() => {
    if (editingCmd) {
      return undefined;
    }
    const el = commandViewportRef.current;
    if (!el) return undefined;

    const measure = () => {
      const exceedsCap = commandExpanded
        ? el.scrollHeight > COMMAND_COLLAPSED_MAX_HEIGHT_PX + 2
        : el.scrollHeight > el.clientHeight + 2;
      setCommandOverflowsHeight(exceedsCap);
    };

    measure();
    const raf = requestAnimationFrame(measure);

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(measure);
      observer.observe(el);
    }

    return () => {
      cancelAnimationFrame(raf);
      observer?.disconnect();
    };
  }, [card.finalCommand, wrapCommand, commandExpanded, editingCmd]);

  // Output collapse state: Exit 0 > 10 lines defaults collapsed; Exit Non-0 defaults expanded
  const outputLines = useMemo(
    () => splitOutputLines(card.outputText),
    [card.outputText]
  );
  const exceedsCollapseThreshold = outputLines.length > 10;
  const [outputExpanded, setOutputExpanded] = useState(
    card.status !== "success" ||
      !exceedsCollapseThreshold ||
      (forceExpandOutputNonce !== undefined && forceExpandOutputNonce > 0)
  );

  // One-shot imperative output expansion when deep-linking to an `output` search hit.
  useEffect(() => {
    if (forceExpandOutputNonce !== undefined && forceExpandOutputNonce > 0) {
      setOutputExpanded(true);
    }
  }, [forceExpandOutputNonce]);

  // Keep failed cards expanded when transitioning to failed; collapse long Exit 0 cards
  const prevStatusRef = useRef(card.status);
  useEffect(() => {
    if (prevStatusRef.current !== card.status) {
      if (card.status === "failed" || card.status === "running") {
        setOutputExpanded(true);
      } else if (card.status === "success" && outputLines.length > 10) {
        setOutputExpanded(false);
      }
      prevStatusRef.current = card.status;
    }
  }, [card.status, outputLines.length]);

  // Live timer while running — compute initial value synchronously from baseStart
  // so remounting/switching back never flashes 0.0s on the first frame.
  const fallbackStartRef = useRef<number | null>(null);
  const effectiveBaseStart = useMemo<number | null>(() => {
    if (card.status !== "running") {
      fallbackStartRef.current = null;
      return null;
    }
    if (typeof card.startedAtMs === "number" && Number.isFinite(card.startedAtMs)) {
      fallbackStartRef.current = card.startedAtMs;
      return card.startedAtMs;
    }
    if (fallbackStartRef.current === null) {
      fallbackStartRef.current = Date.now() - clampNonNegativeMs(card.durationMs);
    }
    return fallbackStartRef.current;
  }, [card.status, card.startedAtMs, card.durationMs]);

  const [, setTickNow] = useState<number>(() => Date.now());
  useEffect(() => {
    if (card.status !== "running" || effectiveBaseStart === null) {
      return undefined;
    }
    setTickNow(Date.now());
    const timer = setInterval(() => {
      setTickNow(Date.now());
    }, 100);
    return () => clearInterval(timer);
  }, [card.status, effectiveBaseStart]);

  const elapsedMs =
    card.status === "running" && effectiveBaseStart !== null
      ? computeCardElapsedMs(
          {
            status: card.status,
            startedAtMs: effectiveBaseStart,
            durationMs: card.durationMs,
          },
          Date.now()
        )
      : clampNonNegativeMs(card.durationMs);

  // Auto-scroll live output to bottom while running
  const liveOutputRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    if (card.status === "running" && liveOutputRef.current) {
      liveOutputRef.current.scrollTop = liveOutputRef.current.scrollHeight;
    }
  }, [card.status, card.outputText]);

  const nodeName = node?.name || card.nodeId || "unknown";
  const capsule = getNodeColorCapsule(
    node?.colorToken,
    card.nodeId,
    node?.status
  );

  const isL3 = card.riskLevel === "L3";
  const isPending = card.status === "pending";
  const isRunning = card.status === "running";
  const isSuccess = card.status === "success";
  const isFailed = card.status === "failed";
  const isRejected = card.status === "rejected";
  const isTimeout = card.status === "timeout";
  const isCanceled = card.status === "canceled";
  const isDisconnected = card.status === "disconnected";
  const isAutoApproved = card.triggerType === "auto_mode";
  const isLLMReviewApproved = card.triggerType === "auto_mode_llm_review";
  const matchedReviewing = useMemo(
    () =>
      findReviewingApproval(reviewingApprovalsByKey, {
        taskId: card.taskId,
        toolCallId: card.toolCallId,
      }),
    [reviewingApprovalsByKey, card.taskId, card.toolCallId]
  );
  const autoApproveNotice = useMemo(
    () =>
      classifyAutoApproveNotice({
        autoApproveBlocked: card.autoApproveBlocked,
        autoApproveBlockCode: card.autoApproveBlockCode,
        autoApproveBlockReason: card.autoApproveBlockReason,
        reviewSource: card.reviewSource,
        reviewModel: card.reviewModel,
        reviewLatencyMs: card.reviewLatencyMs,
        riskLevel: card.riskLevel,
      }),
    [
      card.autoApproveBlocked,
      card.autoApproveBlockCode,
      card.autoApproveBlockReason,
      card.reviewSource,
      card.reviewModel,
      card.reviewLatencyMs,
      card.riskLevel,
    ]
  );
  const hasLLMReviewDetail = Boolean(
    isLLMReviewApproved &&
      (card.reviewReason ||
        card.reviewModel ||
        (typeof card.reviewLatencyMs === "number" && card.reviewLatencyMs > 0))
  );
  const llmReviewTooltip = useMemo(() => {
    if (!isLLMReviewApproved) return undefined;
    const parts: string[] = [];
    if (card.reviewReason) parts.push(`理由：${card.reviewReason}`);
    if (card.reviewModel) parts.push(`模型：${card.reviewModel}`);
    if (typeof card.reviewLatencyMs === "number" && card.reviewLatencyMs > 0) {
      parts.push(`耗时：${card.reviewLatencyMs} ms`);
    }
    return parts.length > 0 ? parts.join(" · ") : "已通过 AI 语义审查自动放行";
  }, [
    isLLMReviewApproved,
    card.reviewReason,
    card.reviewModel,
    card.reviewLatencyMs,
  ]);
  const isModified =
    card.triggerType === "modified" ||
    (card.originalCommand &&
      card.finalCommand &&
      card.originalCommand !== card.finalCommand);

  const approvalSubmission = useMemo(
    () =>
      resolveApprovalSubmission({
        originalCommand: card.finalCommand,
        draftCommand: cmdDraft,
        isEditing: editingCmd,
        isL3,
        l3Confirmed,
      }),
    [card.finalCommand, cmdDraft, editingCmd, isL3, l3Confirmed]
  );

  const commandWasEdited = approvalSubmission.isModified;

  const handleCopyCommand = async () => {
    const ok = await copyCommandText(card.finalCommand);
    if (!ok) return;
    setCopiedCommand(true);
    if (copyTimerRef.current) {
      clearTimeout(copyTimerRef.current);
    }
    copyTimerRef.current = setTimeout(() => {
      setCopiedCommand(false);
    }, 1800);
  };

  const handleApproveOrModify = async () => {
    if (!approvalSubmission.canSubmit || !approvalSubmission.payload) return;
    setSubmitting(true);
    try {
      await onSubmitApproval(card.taskId, approvalSubmission.payload);
      setEditingCmd(false);
    } finally {
      setSubmitting(false);
    }
  };

  const handleConfirmReject = async () => {
    setSubmitting(true);
    try {
      await onSubmitApproval(card.taskId, {
        action: "reject",
        reject_reason: rejectReason.trim() || undefined,
      });
      setRejectFormOpen(false);
    } finally {
      setSubmitting(false);
    }
  };

  // Determine container visual styling by state machine
  const cardBorderClass = isPending
    ? isL3
      ? "border-rose-500/85 bg-rose-500/[0.08] dark:bg-rose-950/35 ring-1 ring-rose-500/45"
      : "border-amber-500/70 bg-amber-500/[0.05] dark:bg-amber-950/20"
    : isRunning
      ? "border-blue-500/60 bg-card"
      : isFailed
        ? "border-rose-500/60 bg-card"
        : isTimeout || isDisconnected
          ? "border-amber-500/60 bg-card"
          : isRejected || isCanceled
            ? "border-border bg-card/60 opacity-90"
            : "border-border bg-card";

  // Output rendering lines
  const runningTailLines = isRunning ? outputLines.slice(-10) : [];
  const collapsedHeadLines =
    isSuccess && exceedsCollapseThreshold && !outputExpanded
      ? outputLines.slice(0, 3)
      : [];
  const collapsedTailLines =
    isSuccess && exceedsCollapseThreshold && !outputExpanded
      ? outputLines.slice(-3)
      : [];
  const omittedCount = Math.max(0, outputLines.length - 6);

  return (
    <article
      id={`approval-card-${card.taskId}`}
      data-execution-id={card.taskId}
      data-testid={`tool-card-${card.taskId}`}
      data-card-status={card.status}
      data-risk-level={card.riskLevel}
      data-pending-approval-card={isPending ? "true" : undefined}
      className={cn(
        "min-w-0 max-w-full scroll-mt-5 overflow-hidden rounded-xl border border-l-4 transition-all",
        capsule.border,
        cardBorderClass,
        highlighted &&
          (highlightTone === "primary"
            ? "apis-message-highlight ring-2 ring-primary/70 ring-offset-2 ring-offset-background"
            : "ring-2 ring-amber-400 ring-offset-2 ring-offset-background")
      )}
    >
      {/* Card Header */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border/70 px-3 py-2">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          {/* Inherited Multi-Node Color Capsule */}
          <span
            data-testid={`tool-card-node-${card.taskId}`}
            className={cn(
              "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 font-mono text-[11px] font-semibold",
              capsule.pill
            )}
          >
            <span className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)} />
            <span className="max-w-[120px] truncate">{nodeName}</span>
          </span>

          {/* State Badge */}
          {isPending && !isL3 && (
            <span className="inline-flex items-center gap-1 rounded-md border border-amber-500/45 bg-amber-500/15 px-2 py-0.5 text-[11px] font-semibold text-amber-700 dark:text-amber-300">
              <AlertTriangle className="h-3 w-3" />
              <span>等待审批 (L2 变更操作)</span>
            </span>
          )}

          {isPending && isL3 && (
            <span className="inline-flex items-center gap-1.5 rounded-md border border-rose-500/60 bg-rose-500/20 px-2 py-0.5 text-[11px] font-bold text-rose-700 dark:text-rose-200">
              <span className="relative flex h-2 w-2">
                <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-rose-400 opacity-85" />
                <span className="relative inline-flex h-2 w-2 rounded-full bg-rose-500" />
              </span>
              <span>L3 绝对毁灭性红线拦截</span>
            </span>
          )}

          {isRunning && (
            <span className="inline-flex items-center gap-1.5 rounded-md border border-blue-500/40 bg-blue-500/15 px-2 py-0.5 text-[11px] font-semibold text-blue-700 dark:text-blue-300">
              <span className="relative flex h-2 w-2">
                <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-blue-400 opacity-75" />
                <span className="relative inline-flex h-2 w-2 rounded-full bg-blue-500" />
              </span>
              <span>执行中</span>
              <span
                data-testid={`tool-card-duration-${card.taskId}`}
                className="font-mono"
              >
                {formatDuration(elapsedMs)}
              </span>
            </span>
          )}

          {isSuccess && (
            <span className="inline-flex items-center gap-1 rounded-md border border-emerald-500/35 bg-emerald-500/15 px-2 py-0.5 font-mono text-[11px] font-semibold text-emerald-700 dark:text-emerald-300">
              <CheckCircle2 className="h-3 w-3" />
              <span>Exit 0</span>
              <span
                data-testid={`tool-card-duration-${card.taskId}`}
                className="opacity-80"
              >
                ({formatDuration(card.durationMs)})
              </span>
            </span>
          )}

          {isFailed && (
            <span className="inline-flex items-center gap-1 rounded-md border border-rose-500/45 bg-rose-500/15 px-2 py-0.5 font-mono text-[11px] font-semibold text-rose-700 dark:text-rose-300">
              <XCircle className="h-3 w-3" />
              <span>Exit {card.exitCode ?? 1}</span>
              <span
                data-testid={`tool-card-duration-${card.taskId}`}
                className="opacity-80"
              >
                ({formatDuration(card.durationMs)})
              </span>
            </span>
          )}

          {isRejected && (
            <span className="inline-flex items-center gap-1 rounded-md border border-slate-500/35 bg-slate-500/15 px-2 py-0.5 text-[11px] font-medium text-slate-600 dark:text-slate-300">
              <Ban className="h-3 w-3" />
              <span>已拒绝</span>
            </span>
          )}

          {isTimeout && (
            <span className="inline-flex items-center gap-1 rounded-md border border-amber-500/45 bg-amber-500/15 px-2 py-0.5 text-[11px] font-semibold text-amber-700 dark:text-amber-300">
              <Clock className="h-3 w-3" />
              <span>执行超时</span>
              <span
                data-testid={`tool-card-duration-${card.taskId}`}
                className="font-mono opacity-80"
              >
                ({formatDuration(card.durationMs)})
              </span>
            </span>
          )}

          {isCanceled && (
            <span className="inline-flex items-center gap-1 rounded-md border border-slate-500/45 bg-slate-500/15 px-2 py-0.5 text-[11px] font-semibold text-slate-600 dark:text-slate-300">
              <Square className="h-3 w-3" />
              <span>已中止</span>
              <span
                data-testid={`tool-card-duration-${card.taskId}`}
                className="font-mono opacity-80"
              >
                ({formatDuration(card.durationMs)})
              </span>
            </span>
          )}

          {isDisconnected && (
            <span className="inline-flex items-center gap-1 rounded-md border border-rose-500/45 bg-rose-500/15 px-2 py-0.5 text-[11px] font-semibold text-rose-700 dark:text-rose-300">
              <WifiOff className="h-3 w-3" />
              <span>连接中断</span>
              <span
                data-testid={`tool-card-duration-${card.taskId}`}
                className="font-mono opacity-80"
              >
                ({formatDuration(card.durationMs)})
              </span>
            </span>
          )}

          {/* Reviewing Indicator Badge (Dual-Key Match on taskId / toolCallId) */}
          {matchedReviewing && (
            <span
              data-testid={`reviewing-badge-${card.taskId}`}
              className="inline-flex items-center gap-1.5 rounded-full border border-indigo-500/45 bg-indigo-500/15 px-2 py-0.5 text-[11px] font-medium text-indigo-700 dark:text-indigo-200"
            >
              <Loader2 className="h-3 w-3 shrink-0 animate-spin" />
              <span>
                AI 审查中（{matchedReviewing.reviewModel || "审查模型"}）...
              </span>
            </span>
          )}

          {/* Auto-Approved Tag */}
          {isAutoApproved && (
            <span
              data-testid={`auto-approved-badge-${card.taskId}`}
              className="inline-flex items-center gap-1 rounded-full border border-amber-500/50 bg-amber-500/20 px-2 py-0.5 text-[11px] font-semibold text-amber-700 dark:text-amber-300"
            >
              <Zap className="h-3 w-3" />
              <span>全自动放行</span>
            </span>
          )}

          {/* AI Review Approved Tag (Hover + Click Expandable Provenance) */}
          {isLLMReviewApproved && (
            <button
              type="button"
              onClick={() =>
                hasLLMReviewDetail && setReviewDetailExpanded((prev) => !prev)
              }
              title={llmReviewTooltip}
              aria-expanded={hasLLMReviewDetail ? reviewDetailExpanded : undefined}
              data-testid={`llm-review-approved-badge-${card.taskId}`}
              className={cn(
                "inline-flex items-center gap-1 rounded-full border border-indigo-500/50 bg-indigo-500/15 px-2 py-0.5 text-[11px] font-semibold text-indigo-800 transition-colors dark:border-indigo-400/50 dark:bg-indigo-500/20 dark:text-indigo-200",
                hasLLMReviewDetail &&
                  "cursor-pointer hover:bg-indigo-500/25 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
              )}
            >
              <Zap className="h-3 w-3 shrink-0 text-amber-600 dark:text-amber-300" />
              <span>⚡ AI 审查已放行</span>
              {hasLLMReviewDetail &&
                (reviewDetailExpanded ? (
                  <ChevronUp className="h-3 w-3 shrink-0 opacity-75" />
                ) : (
                  <ChevronDown className="h-3 w-3 shrink-0 opacity-75" />
                ))}
            </button>
          )}

          {/* Modified Tag */}
          {isModified && !isPending && (
            <span className="inline-flex items-center gap-1 rounded-full border border-blue-500/35 bg-blue-500/15 px-2 py-0.5 text-[10px] font-medium text-blue-600 dark:text-blue-300">
              已人工修改
            </span>
          )}

          {/* Truncated Output Warning */}
          {card.truncated && (
            <span
              data-testid={`truncated-badge-${card.taskId}`}
              className="inline-flex items-center gap-1 rounded-md border border-amber-500/45 bg-amber-500/15 px-2 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300"
            >
              已截断（前端保留 1MB / LLM 仅见首尾）
            </span>
          )}
        </div>

        {/* Single-card Abort Button while Running */}
        {isRunning && (
          <button
            type="button"
            onClick={() => void onCancelTask(card.taskId)}
            data-testid={`cancel-task-btn-${card.taskId}`}
            className="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-rose-500/50 bg-rose-500/15 px-2.5 text-xs font-semibold text-rose-500 hover:bg-rose-500/25 dark:text-rose-300"
          >
            <Square className="h-3 w-3 fill-current" />
            <span>中止</span>
          </button>
        )}
      </div>

      {/* Card Body */}
      <div className="min-w-0 space-y-2.5 p-3">
        {/* Expandable AI Review Approved Provenance Strip */}
        {isLLMReviewApproved && hasLLMReviewDetail && reviewDetailExpanded && (
          <div
            data-testid={`llm-review-detail-${card.taskId}`}
            className="flex min-w-0 items-start gap-2 rounded-lg border border-indigo-500/35 bg-indigo-500/10 px-3 py-2 text-xs text-indigo-900 dark:text-indigo-200"
          >
            <Sparkles className="mt-0.5 h-3.5 w-3.5 shrink-0 text-indigo-600 dark:text-indigo-300" />
            <div className="min-w-0 space-y-1 break-words [overflow-wrap:anywhere]">
              {card.reviewReason && (
                <div>
                  <span className="font-semibold">审查依据：</span>
                  <span>{card.reviewReason}</span>
                </div>
              )}
              <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 font-mono text-[11px] text-indigo-800/85 dark:text-indigo-300/90">
                {card.reviewModel && <span>模型：{card.reviewModel}</span>}
                {typeof card.reviewLatencyMs === "number" &&
                  card.reviewLatencyMs > 0 && (
                    <span>耗时：{card.reviewLatencyMs} ms</span>
                  )}
              </div>
            </div>
          </div>
        )}

        {/* Three-State Auto-Approve Blocked / Rejected / Degraded Notice */}
        {isPending && autoApproveNotice && (
          <div
            data-testid={`auto-block-notice-${card.taskId}`}
            data-notice-kind={autoApproveNotice.kind}
            className={cn(
              "flex min-w-0 items-start gap-2 rounded-lg border px-3 py-2 text-xs",
              autoApproveNotice.kind === "hard_block"
                ? "border-orange-500/55 bg-orange-500/12 text-orange-900 dark:border-rose-500/55 dark:bg-rose-500/15 dark:text-rose-200"
                : autoApproveNotice.kind === "llm_rejected"
                  ? "border-amber-500/55 bg-amber-500/12 text-amber-900 dark:bg-amber-500/15 dark:text-amber-200"
                  : "border-slate-500/45 bg-slate-500/12 text-slate-800 dark:border-blue-400/40 dark:bg-slate-800/70 dark:text-slate-200"
            )}
          >
            {autoApproveNotice.kind === "hard_block" ? (
              <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-orange-600 dark:text-rose-300" />
            ) : autoApproveNotice.kind === "llm_rejected" ? (
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-300" />
            ) : (
              <Info className="mt-0.5 h-4 w-4 shrink-0 text-slate-600 dark:text-blue-300" />
            )}
            <div className="min-w-0 break-words [overflow-wrap:anywhere]">
              <span className="font-semibold">{autoApproveNotice.prefix}</span>
              <span> · {autoApproveNotice.reason}</span>
            </div>
          </div>
        )}

        {/* L3 Matched Red-Line Rule Callout */}
        {isPending && isL3 && (
          <div
            data-testid={`l3-redline-reason-${card.taskId}`}
            className="flex min-w-0 items-start gap-2 rounded-lg border border-rose-500/55 bg-rose-500/15 px-3 py-2 text-xs text-rose-700 dark:text-rose-200"
          >
            <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-rose-500 dark:text-rose-300" />
            <div className="min-w-0 break-words [overflow-wrap:anywhere]">
              <span className="font-bold">命中红线：</span>
              <span>
                {card.riskReason ||
                  card.ruleId ||
                  "递归删除根目录 / 磁盘格式化 / 关机重启"}
              </span>
            </div>
          </div>
        )}

        {/* AI Reasoning Explanation */}
        {card.reason && (
          <p className="min-w-0 break-words text-xs leading-relaxed text-muted-foreground [overflow-wrap:anywhere]">
            <span className="font-medium text-foreground">理由：</span>
            {card.reason}
          </p>
        )}

        {/* Command Block: Default full auto-wrap for safety, optional horizontal scroll toggle, vertical cap + expand for very tall commands */}
        <div className="min-w-0 max-w-full">
          {isPending && editingCmd ? (
            <div className="min-w-0 max-w-full space-y-1.5">
              <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 text-[11px]">
                <span className="min-w-0 font-medium text-amber-700 dark:text-amber-300">
                  正在行内编辑命令（提交后将自动告知 LLM 已人工修改）
                </span>
                <button
                  type="button"
                  onClick={() => {
                    setCmdDraft(card.finalCommand);
                    setEditingCmd(false);
                  }}
                  data-testid={`cancel-edit-cmd-btn-${card.taskId}`}
                  className="inline-flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-muted-foreground hover:bg-accent hover:text-foreground"
                >
                  <X className="h-3 w-3" />
                  <span>取消编辑</span>
                </button>
              </div>
              <textarea
                value={cmdDraft}
                onChange={(e) => setCmdDraft(e.target.value)}
                rows={editTextareaRows}
                wrap="soft"
                spellCheck={false}
                data-testid={`edit-cmd-input-${card.taskId}`}
                className="min-w-0 w-full max-w-full max-h-[26rem] resize-y overflow-y-auto whitespace-pre-wrap break-words rounded-lg border border-amber-500/60 bg-slate-950 p-3 font-mono text-xs leading-relaxed text-slate-100 [overflow-wrap:anywhere] focus:border-primary focus:outline-none"
              />
              {approvalSubmission.isEmptyDraft && (
                <p
                  data-testid={`edit-cmd-empty-error-${card.taskId}`}
                  className="text-[11px] text-rose-600 dark:text-rose-400"
                >
                  命令内容不能为空，请填写有效命令或点击取消编辑。
                </p>
              )}
            </div>
          ) : (
            <div className="min-w-0 max-w-full overflow-hidden rounded-lg border border-border/80 bg-slate-950 text-slate-100">
              {/* Slim Command Utility Bar */}
              <div className="flex min-w-0 flex-wrap items-center justify-between gap-1.5 border-b border-slate-800/90 bg-slate-900/80 px-2.5 py-1.5">
                <div className="flex min-w-0 items-center gap-1.5 text-[11px] text-slate-400">
                  <Terminal
                    className="h-3.5 w-3.5 shrink-0 text-emerald-400"
                    aria-hidden="true"
                  />
                  <span className="truncate font-mono font-medium text-slate-300">
                    {commandMetrics.isMultiline
                      ? `多行脚本 · ${commandMetrics.lineCount} 行`
                      : "执行命令"}
                  </span>
                </div>

                <div className="flex shrink-0 items-center gap-1">
                  <button
                    type="button"
                    onClick={() => {
                      setWrapCommand((prev) => !prev);
                      setCommandExpanded(false);
                    }}
                    data-testid={`toggle-cmd-wrap-btn-${card.taskId}`}
                    aria-pressed={wrapCommand}
                    title={
                      wrapCommand
                        ? "当前为自动换行，点击切换为横向滚动"
                        : "当前为横向滚动，点击切换为自动换行"
                    }
                    className="inline-flex min-h-[26px] items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-1.5 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white"
                  >
                    {wrapCommand ? (
                      <WrapText className="h-3 w-3 shrink-0 text-emerald-400" />
                    ) : (
                      <ArrowLeftRight className="h-3 w-3 shrink-0 text-blue-400" />
                    )}
                    <span>{wrapCommand ? "换行" : "滚动"}</span>
                  </button>

                  <button
                    type="button"
                    onClick={() => void handleCopyCommand()}
                    data-testid={`copy-cmd-btn-${card.taskId}`}
                    title="复制原始命令"
                    className="inline-flex min-h-[26px] items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-1.5 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white"
                  >
                    {copiedCommand ? (
                      <>
                        <Check className="h-3 w-3 shrink-0 text-emerald-400" />
                        <span className="text-emerald-300">已复制</span>
                      </>
                    ) : (
                      <>
                        <Copy className="h-3 w-3 shrink-0" />
                        <span>复制</span>
                      </>
                    )}
                  </button>

                  {isPending && (
                    <button
                      type="button"
                      onClick={() => {
                        setCmdDraft(card.finalCommand);
                        setEditingCmd(true);
                      }}
                      data-testid={`edit-cmd-btn-${card.taskId}`}
                      title="编辑命令后执行"
                      className="inline-flex min-h-[26px] items-center gap-1 rounded border border-slate-700 bg-slate-900 px-2 py-0.5 text-[11px] font-medium text-slate-200 transition-colors hover:border-amber-400/60 hover:text-amber-300"
                    >
                      <Edit3 className="h-3 w-3 shrink-0" />
                      <span>编辑</span>
                    </button>
                  )}
                </div>
              </div>

              {/* Command Code Viewport */}
              <div
                ref={commandViewportRef}
                data-testid={`command-scroll-container-${card.taskId}`}
                data-wrap-mode={wrapCommand ? "wrap" : "scroll"}
                data-command-expanded={commandExpanded ? "true" : "false"}
                className={cn(
                  "apis-terminal-scroll min-w-0 max-w-full px-3 py-2.5",
                  !commandExpanded && "max-h-[17rem] overflow-y-auto"
                )}
              >
                <pre
                  className={cn(
                    "m-0 min-w-0 max-w-full font-mono text-xs leading-relaxed text-slate-100",
                    wrapCommand
                      ? "whitespace-pre-wrap break-words [overflow-wrap:anywhere]"
                      : "whitespace-pre"
                  )}
                >
                  <code
                    data-testid={`command-code-${card.taskId}`}
                    className="font-mono"
                  >
                    {!commandMetrics.isMultiline && (
                      <span className="select-none text-emerald-400">$ </span>
                    )}
                    {card.finalCommand}
                  </code>
                </pre>
              </div>

              {/* Expand / Collapse Bar for Tall Commands */}
              {(commandOverflowsHeight || commandExpanded) && (
                <button
                  type="button"
                  onClick={() => setCommandExpanded((prev) => !prev)}
                  data-testid={`toggle-cmd-expand-btn-${card.taskId}`}
                  className="flex w-full items-center justify-center gap-1 border-t border-slate-800 bg-slate-900/90 py-1.5 text-[11px] font-medium text-blue-400 transition-colors hover:bg-slate-800 hover:text-blue-300"
                >
                  {commandExpanded ? (
                    <>
                      <ChevronUp className="h-3.5 w-3.5" />
                      <span>收起命令</span>
                    </>
                  ) : (
                    <>
                      <ChevronDown className="h-3.5 w-3.5" />
                      <span>
                        {commandMetrics.isMultiline
                          ? `展开完整命令（共 ${commandMetrics.lineCount} 行）`
                          : "展开完整命令"}
                      </span>
                    </>
                  )}
                </button>
              )}
            </div>
          )}
        </div>

        {/* Pending Approval Interactive Controls */}
        {isPending && (
          <div className="space-y-3 pt-1">
            {/* L3 Mandatory Risk Confirmation Checkbox */}
            {isL3 && (
              <label
                data-testid={`l3-confirm-label-${card.taskId}`}
                className="flex min-h-[44px] cursor-pointer items-center gap-2.5 rounded-lg border border-rose-500/45 bg-rose-500/10 px-3 py-2 text-xs font-medium text-rose-700 dark:text-rose-200"
              >
                <input
                  type="checkbox"
                  checked={l3Confirmed}
                  onChange={(e) => setL3Confirmed(e.target.checked)}
                  data-testid={`l3-confirm-checkbox-${card.taskId}`}
                  className="h-4 w-4 shrink-0 rounded border-rose-400 accent-rose-600"
                />
                <span>
                  我已确认风险，允许在{" "}
                  <strong className="font-mono">[{nodeName}]</strong>{" "}
                  执行此高危操作
                </span>
              </label>
            )}

            {/* Optional Reject Reason Inline Form */}
            {rejectFormOpen && (
              <div
                data-testid={`reject-reason-box-${card.taskId}`}
                className="space-y-2 rounded-lg border border-border bg-background/90 p-2.5"
              >
                <input
                  type="text"
                  value={rejectReason}
                  onChange={(e) => setRejectReason(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") {
                      e.preventDefault();
                      void handleConfirmReject();
                    }
                  }}
                  placeholder="可选填拒绝理由，例如：先别重启，看下日志"
                  data-testid={`reject-reason-input-${card.taskId}`}
                  autoFocus
                  className="w-full rounded-md border border-input bg-card px-2.5 py-2 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                />
                <div className="flex items-center justify-end gap-2">
                  <button
                    type="button"
                    onClick={() => setRejectFormOpen(false)}
                    className="min-h-[44px] rounded-lg border border-border px-3 text-xs text-muted-foreground hover:bg-accent md:min-h-[34px]"
                  >
                    取消
                  </button>
                  <button
                    type="button"
                    disabled={submitting}
                    onClick={() => void handleConfirmReject()}
                    data-testid={`confirm-reject-btn-${card.taskId}`}
                    className="min-h-[44px] rounded-lg bg-rose-600 px-3.5 text-xs font-semibold text-white hover:bg-rose-500 disabled:opacity-50 md:min-h-[34px]"
                  >
                    确认拒绝
                  </button>
                </div>
              </div>
            )}

            {/* Primary Approval Buttons: >= 44px height on mobile, generous spacing */}
            <div className="flex flex-wrap items-center justify-between gap-2.5 sm:justify-end">
              <button
                type="button"
                disabled={submitting}
                onClick={() => setRejectFormOpen((prev) => !prev)}
                data-testid={`reject-btn-${card.taskId}`}
                className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg border border-border bg-background px-3.5 text-xs font-semibold text-foreground transition-colors hover:border-rose-500/50 hover:bg-rose-500/10 hover:text-rose-400 disabled:opacity-50 sm:flex-initial md:min-h-[36px]"
              >
                <X className="h-3.5 w-3.5 shrink-0" />
                <span>拒绝执行</span>
              </button>

              <button
                type="button"
                disabled={submitting || !approvalSubmission.canSubmit}
                onClick={() => void handleApproveOrModify()}
                data-testid={`approve-btn-${card.taskId}`}
                className={cn(
                  "inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-3.5 text-xs font-semibold text-white shadow-sm transition-colors disabled:cursor-not-allowed disabled:opacity-40 sm:flex-initial md:min-h-[36px]",
                  isL3
                    ? "bg-rose-600 hover:bg-rose-500"
                    : commandWasEdited
                      ? "bg-blue-600 hover:bg-blue-500"
                      : "bg-emerald-600 hover:bg-emerald-500"
                )}
              >
                <Check className="h-3.5 w-3.5 shrink-0" />
                <span>
                  {commandWasEdited ? "保存修改并执行" : "批准并执行"}
                </span>
              </button>
            </div>
          </div>
        )}

        {/* Rejected Reason Display */}
        {isRejected && card.rejectReason && (
          <div className="min-w-0 break-words rounded-md border border-border bg-muted/40 px-2.5 py-1.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">
            <span className="font-medium text-foreground">拒绝理由：</span>
            {card.rejectReason}
          </div>
        )}

        {/* Timeout / Agent Disconnected Warning Callouts */}
        {isTimeout && (
          <div className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 px-2.5 py-2 text-xs text-amber-600 dark:text-amber-300">
            <Clock className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>命令执行超过超时阈值，已被执行器按进程组强杀终止。</span>
          </div>
        )}

        {isDisconnected && (
          <div
            data-testid={`disconnected-warning-${card.taskId}`}
            className="flex items-start gap-2 rounded-md border border-rose-500/40 bg-rose-500/10 px-2.5 py-2 text-xs text-rose-600 dark:text-rose-300"
          >
            <WifiOff className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span>Agent 连接中断，执行结果未知，请谨慎重试。</span>
          </div>
        )}

        {/* Terminal Output Area */}
        {!isPending && outputLines.length > 0 && (
          <div className="min-w-0">
            {/* Running: Live latest 10 lines with ANSI rendering */}
            {isRunning && (
              <div
                ref={liveOutputRef}
                data-testid={`live-output-${card.taskId}`}
                className="apis-terminal-scroll max-h-56 overflow-y-auto rounded-lg border border-blue-500/35 bg-slate-950 p-2.5 font-mono text-[11px] leading-5 text-slate-200"
              >
                {runningTailLines.map((line, i) => (
                  <div key={i} className="whitespace-pre">
                    <AnsiOutput text={line} />
                  </div>
                ))}
              </div>
            )}

            {/* Exit 0 Collapsed Summary (> 10 lines -> first 3 + last 3 + expand button) */}
            {isSuccess && exceedsCollapseThreshold && !outputExpanded && (
              <div className="overflow-hidden rounded-lg border border-border/80 bg-slate-950">
                <div className="apis-terminal-scroll p-2.5 font-mono text-[11px] leading-5 text-slate-200">
                  {collapsedHeadLines.map((line, i) => (
                    <div key={`h-${i}`} className="whitespace-pre">
                      <AnsiOutput text={line} />
                    </div>
                  ))}
                  <div className="my-1 select-none font-mono text-[10px] text-slate-500">
                    ··· 已折叠中间 {omittedCount} 行输出 ···
                  </div>
                  {collapsedTailLines.map((line, i) => (
                    <div key={`t-${i}`} className="whitespace-pre">
                      <AnsiOutput text={line} />
                    </div>
                  ))}
                </div>
                <button
                  type="button"
                  onClick={() => setOutputExpanded(true)}
                  data-testid={`expand-output-btn-${card.taskId}`}
                  className="flex w-full items-center justify-center gap-1 border-t border-slate-800 bg-slate-900/90 py-1.5 text-[11px] font-medium text-blue-400 transition-colors hover:bg-slate-800"
                >
                  <ChevronDown className="h-3.5 w-3.5" />
                  <span>展开全部 {outputLines.length} 行</span>
                </button>
              </div>
            )}

            {/* Expanded Output (Exit 0 expanded, Exit Non-0 default expanded, Timeout/Disconnected with logs) */}
            {!isRunning &&
              !(isSuccess && exceedsCollapseThreshold && !outputExpanded) && (
                <div
                  className={cn(
                    "overflow-hidden rounded-lg border bg-slate-950",
                    isFailed ? "border-rose-500/55" : "border-border/80"
                  )}
                >
                  <div
                    data-testid={`full-output-${card.taskId}`}
                    className={cn(
                      "apis-terminal-scroll max-h-80 overflow-y-auto p-2.5 font-mono text-[11px] leading-5",
                      isFailed ? "text-rose-200" : "text-slate-200"
                    )}
                  >
                    {outputLines.map((line, i) => (
                      <div key={i} className="whitespace-pre">
                        <AnsiOutput text={line} />
                      </div>
                    ))}
                  </div>
                  {isSuccess && exceedsCollapseThreshold && (
                    <button
                      type="button"
                      onClick={() => setOutputExpanded(false)}
                      data-testid={`collapse-output-btn-${card.taskId}`}
                      className="flex w-full items-center justify-center gap-1 border-t border-slate-800 bg-slate-900/90 py-1.5 text-[11px] font-medium text-slate-400 transition-colors hover:bg-slate-800 hover:text-slate-200"
                    >
                      <ChevronUp className="h-3.5 w-3.5" />
                      <span>收起输出（共 {outputLines.length} 行）</span>
                    </button>
                  )}
                </div>
              )}
          </div>
        )}
      </div>
    </article>
  );
};
