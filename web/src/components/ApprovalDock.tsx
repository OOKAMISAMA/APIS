import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  AlertTriangle,
  ArrowUpRight,
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Clock,
  Edit3,
  GitCompareArrows,
  Info,
  Layers,
  ListChecks,
  Loader2,
  MessageSquarePlus,
  ShieldAlert,
  Terminal,
  X,
} from "lucide-react";
import { getNodeColorCapsule, type NodeAvailability } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  classifyAutoApproveNotice,
  findReviewingApproval,
  resolveEffectiveReviewingApprovals,
  type ReviewingApprovalItem,
} from "@/pages/workbench/smartAutoModeHelpers";
import {
  applyApprovalDraftChange,
  BATCH_CONCURRENCY,
  buildCommandPreviewMeta,
  computeCommandLineDiff,
  createInitialApprovalDockState,
  evaluateApproveGuard,
  evaluateBatchApproveEligibility,
  findEarliestExpiresAtMs,
  formatApprovalCountdown,
  groupPendingApprovalsForBatch,
  isApprovalBoundToSession,
  isSelfHandledApprovalId,
  reconcileApprovalDockState,
  reconcileBatchSelection,
  REJECT_REASON_MAX_LENGTH,
  REJECT_REASON_QUICK_TAGS,
  resolveDockKeyboardAction,
  resolveEffectiveViewMode,
  runBatchWithConcurrency,
  sanitizeCommandForDisplay,
  summarizeBatchSelection,
  validateModifiedCommandDraft,
  validateRejectReason,
  type ApprovalBatchGroup,
  type ApprovalDockLocalState,
  type ApprovalDockViewMode,
  type BatchEligibilityResult,
  type BatchSubmitProgress,
  type ExternalFocusRequest,
  type PendingApprovalItem,
} from "@/utils/approvalDockHelpers";

const SELF_RESOLVED_TTL_MS = 10_000;

export interface ApprovalActionResult {
  ok: boolean;
  errorMessage?: string;
}

export interface ApprovalDockProps {
  activeSessionId: string;
  items: ReadonlyArray<PendingApprovalItem>;
  /** 当前正在提交中的 approvalId 集合（防止重复点击） */
  submittingIds: ReadonlySet<string>;
  /** 来自对话流锚点点击的外部聚焦请求（带递增 nonce 以便重复点击同一项也能触发展开+高亮） */
  externalFocusRequest?: ExternalFocusRequest | null;
  /** 服务端时间偏移量（ms） */
  serverClockOffsetMs?: number;
  /** 当前会话是否处于自动模式激活态（L-03：非激活态兜底不渲染 approval_reviewing 徽标与进度条） */
  isAutoModeActive?: boolean;
  /** 正在进行 LLM 安全审查的命令映射（支持 taskId / toolCallId 双键查找） */
  reviewingApprovalsByKey?: Readonly<Record<string, ReviewingApprovalItem>>;
  /** 点击“定位上下文”时通知消息流滚动并高亮对应锚点 */
  onJumpToAnchor: (anchorMessageId: string, approvalId: string) => void;
  /** 批准原始命令 */
  onApprove: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  /** 修改命令后批准（仅当 item.editable === true） */
  onApproveModified: (
    item: PendingApprovalItem,
    modifiedCommand: string
  ) => Promise<ApprovalActionResult>;
  /** 拒绝命令（支持可选拒绝原因） */
  onReject: (
    item: PendingApprovalItem,
    rejectReason?: string
  ) => Promise<ApprovalActionResult>;
  /** 可选：受控批量批准 L2（冻结快照 + 3 并发 + 部分失败自愈） */
  onBatchApprove?: (
    items: ReadonlyArray<PendingApprovalItem>,
    options?: {
      expandedCommandIds?: Readonly<Record<string, boolean>>;
      onProgress?: (progress: BatchSubmitProgress) => void;
    }
  ) => Promise<BatchSubmitProgress>;
  /** 可选：受控批量拒绝（冻结快照 + 3 并发 + 可选拒绝原因） */
  onBatchReject?: (
    items: ReadonlyArray<PendingApprovalItem>,
    rejectReason?: string,
    options?: {
      onProgress?: (progress: BatchSubmitProgress) => void;
    }
  ) => Promise<BatchSubmitProgress>;
  /** 可选：通知托盘容器高度变化，供滚动区锚定使用 */
  onHeightChange?: (heightPx: number) => void;
  /** 可选：同步当前选中项给父级（供对话流内锚点高亮当前选中态） */
  onSelectedChange?: (approvalId: string | null) => void;
  /** 可选：当正在编辑或选中的项被其他终端处理从 SSOT 队列移除时通知父级弹 Toast */
  onConcurrentResolved?: (approvalId: string) => void;
}

export interface ApprovalDockViewProps {
  activeSessionId: string;
  items: ReadonlyArray<PendingApprovalItem>;
  state: ApprovalDockLocalState;
  submittingIds: ReadonlySet<string>;
  localSubmittingIds: ReadonlySet<string>;
  batchProgress: BatchSubmitProgress | null;
  nowMs: number;
  serverClockOffsetMs: number;
  isAutoModeActive?: boolean;
  reviewingApprovalsByKey?: Readonly<Record<string, ReviewingApprovalItem>>;
  focusPulse: boolean;
  containerRef?: React.RefObject<HTMLElement>;
  onSelectApprovalId: (approvalId: string) => void;
  onSetCollapsed: (collapsed: boolean) => void;
  onSetViewMode: (mode: ApprovalDockViewMode) => void;
  onStartEdit: (item: PendingApprovalItem) => void;
  onEditFromBatch: (item: PendingApprovalItem) => void;
  onOpenSingleForItem: (approvalId: string) => void;
  onCancelEdit: () => void;
  onChangeDraft: (approvalId: string, nextDraft: string) => void;
  onToggleExpandCommand: (approvalId: string, expanded: boolean) => void;
  onToggleExpandCommands: (
    approvalIds: ReadonlyArray<string>,
    expanded: boolean
  ) => void;
  onToggleL3Confirm: (approvalId: string, confirmed: boolean) => void;
  onToggleSelectBatchItem: (approvalId: string, selected: boolean) => void;
  onToggleSelectBatchGroup: (
    group: ApprovalBatchGroup,
    selected: boolean
  ) => void;
  onSelectAllEligibleL2: () => void;
  onClearBatchSelection: () => void;
  onToggleRejectReason: () => void;
  onChangeRejectReason: (nextReason: string) => void;
  onPickRejectQuickTag: (tag: string) => void;
  onToggleEditDiffCollapsed: (approvalId: string) => void;
  onDismissBatchSummary: () => void;
  onJumpToAnchor: (anchorMessageId: string, approvalId: string) => void;
  onApproveClick: (item: PendingApprovalItem) => void;
  onApproveModifiedClick: (item: PendingApprovalItem) => void;
  onRejectClick: (item: PendingApprovalItem) => void;
  onBatchApproveClick: () => void;
  onBatchRejectClick: () => void;
  onDockKeyDown: (e: { key: string; preventDefault?: () => void }) => void;
}

function formatTruncationBannerText(
  meta: ReturnType<typeof buildCommandPreviewMeta>,
  forBatch: boolean
): string {
  const actionHint = forBatch ? "展开完整折行视图以启用勾选" : "展开完整折行视图以启用批准";
  if (meta.hasSuspiciousControlChars) {
    return `检测到隐藏/双向控制符或裸 CR（已转义显示）· ${actionHint}`;
  }
  if (meta.truncationReason === "both") {
    return `还有 ${meta.hiddenLineCount} 行未显示且存在超长/空白填充单行 · ${actionHint}`;
  }
  if (meta.truncationReason === "long_line") {
    if (meta.hasSuspiciousWhitespacePadding) {
      return `检测到超长单行或异常空白填充（可能隐藏尾部命令）· ${actionHint}`;
    }
    return `单行超长（${meta.maxLineLength} 字符，存在未完全可见内容）· ${actionHint}`;
  }
  return forBatch
    ? `还有 ${meta.hiddenLineCount} 行未显示 · 展开完整命令以启用勾选`
    : `还有 ${meta.hiddenLineCount} 行未显示 · 展开完整命令以启用批准`;
}

/**
 * Pure presentational view for ApprovalDock, exported for deterministic unit
 * & interactive testing alongside the stateful `<ApprovalDock />` wrapper.
 */
export const ApprovalDockView: React.FC<ApprovalDockViewProps> = ({
  activeSessionId,
  items,
  state,
  submittingIds,
  localSubmittingIds,
  batchProgress,
  nowMs,
  serverClockOffsetMs,
  isAutoModeActive = true,
  reviewingApprovalsByKey,
  focusPulse,
  containerRef,
  onSelectApprovalId,
  onSetCollapsed,
  onSetViewMode,
  onStartEdit,
  onEditFromBatch,
  onOpenSingleForItem,
  onCancelEdit,
  onChangeDraft,
  onToggleExpandCommand,
  onToggleExpandCommands,
  onToggleL3Confirm,
  onToggleSelectBatchItem,
  onToggleSelectBatchGroup,
  onSelectAllEligibleL2,
  onClearBatchSelection,
  onToggleRejectReason,
  onChangeRejectReason,
  onPickRejectQuickTag,
  onToggleEditDiffCollapsed,
  onDismissBatchSummary,
  onJumpToAnchor,
  onApproveClick,
  onApproveModifiedClick,
  onRejectClick,
  onBatchApproveClick,
  onBatchRejectClick,
  onDockKeyDown,
}) => {
  // L-03: Hide approval_reviewing badges & progress bars whenever auto-mode is inactive.
  const effectiveReviewingMap = resolveEffectiveReviewingApprovals(
    reviewingApprovalsByKey,
    isAutoModeActive
  );
  const reviewingEntries = Object.values(effectiveReviewingMap);

  const renderAutoApproveNotice = (
    item: PendingApprovalItem,
    testId: string
  ) => {
    const notice = classifyAutoApproveNotice({
      autoApproveBlocked: item.autoApproveBlocked,
      autoApproveBlockCode: item.autoApproveBlockCode,
      autoApproveBlockReason: item.autoApproveBlockReason,
      reviewSource: item.reviewSource,
      reviewModel: item.reviewModel,
      reviewLatencyMs: item.reviewLatencyMs,
      riskLevel: item.riskLevel,
    });
    if (!notice) return null;

    return (
      <div
        role="note"
        data-testid={testId}
        data-notice-kind={notice.kind}
        className={cn(
          "flex min-w-0 items-start gap-2 rounded-lg border px-2.5 py-1.5 text-xs",
          notice.kind === "hard_block"
            ? "border-orange-500/55 bg-orange-500/12 text-orange-900 dark:border-rose-500/55 dark:bg-rose-500/15 dark:text-rose-200"
            : notice.kind === "llm_rejected"
              ? "border-amber-500/55 bg-amber-500/12 text-amber-900 dark:bg-amber-500/15 dark:text-amber-200"
              : "border-slate-500/45 bg-slate-500/12 text-slate-800 dark:border-blue-400/40 dark:bg-slate-800/70 dark:text-slate-200"
        )}
      >
        {notice.kind === "hard_block" ? (
          <ShieldAlert
            className="mt-0.5 h-3.5 w-3.5 shrink-0 text-orange-600 dark:text-rose-300"
            aria-hidden="true"
          />
        ) : notice.kind === "llm_rejected" ? (
          <AlertTriangle
            className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-300"
            aria-hidden="true"
          />
        ) : (
          <Info
            className="mt-0.5 h-3.5 w-3.5 shrink-0 text-slate-600 dark:text-blue-300"
            aria-hidden="true"
          />
        )}
        <span className="min-w-0 break-words [overflow-wrap:anywhere]">
          <strong className="font-semibold">{notice.prefix}</strong>
          <span> · {notice.reason}</span>
        </span>
      </div>
    );
  };

  if (items.length === 0) {
    if (reviewingEntries.length === 0) {
      return null;
    }
    return (
      <section
        ref={containerRef}
        role="status"
        aria-live="polite"
        aria-label="AI 正在安全审查命令"
        data-testid="approval-dock-reviewing-bar"
        className="min-w-0 max-w-full shrink-0 border-t border-indigo-500/40 bg-indigo-50/90 px-3 py-2 text-indigo-900 dark:bg-indigo-950/40 dark:text-indigo-100 sm:px-5"
      >
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-1.5">
          {reviewingEntries.map((entry) => (
            <div
              key={entry.key}
              data-testid={`approval-reviewing-item-${entry.key}`}
              className="flex min-w-0 items-center gap-2 text-xs"
            >
              <Loader2
                className="h-3.5 w-3.5 shrink-0 animate-spin text-indigo-600 dark:text-indigo-300"
                aria-hidden="true"
              />
              <span className="shrink-0 font-semibold">
                AI 审查中（{entry.reviewModel || "审查模型"}）...
              </span>
              {entry.command && (
                <code className="min-w-0 flex-1 truncate rounded bg-indigo-500/10 px-1.5 py-0.5 font-mono text-[11px] text-indigo-950 dark:bg-indigo-400/15 dark:text-indigo-100">
                  $ {entry.command}
                </code>
              )}
            </div>
          ))}
        </div>
      </section>
    );
  }

  const allSubmittingIds = new Set<string>(submittingIds);
  for (const id of localSubmittingIds) {
    allSubmittingIds.add(id);
  }
  const isBatchSubmitting = batchProgress !== null;

  const activeIndex = Math.max(
    0,
    items.findIndex((i) => i.approvalId === state.selectedApprovalId)
  );
  const currentItem = items[activeIndex] ?? items[0];
  const hasAnyL3 = items.some((i) => i.riskLevel === "L3");
  const effectiveViewMode = resolveEffectiveViewMode(
    items,
    state.userPreferredViewMode,
    state.editingApprovalId
  );

  // Collapsed Capsule Mode (44px single-line docked directly above ChatComposer)
  if (state.isCollapsed) {
    const earliestExpiry = findEarliestExpiresAtMs(items);
    const earliestCountdown = formatApprovalCountdown(
      earliestExpiry,
      nowMs,
      serverClockOffsetMs
    );
    const firstNodeName = currentItem.nodeName;
    const nodeSummary =
      items.length > 1 ? `${firstNodeName} 等` : firstNodeName;

    return (
      <section
        ref={containerRef}
        role="region"
        aria-label="待审批命令队列"
        data-testid="approval-dock"
        data-collapsed="true"
        data-view-mode={effectiveViewMode}
        data-pending-count={items.length}
        className={cn(
          "min-w-0 max-w-full shrink-0 border-t-2 px-3 py-1.5 transition-colors sm:px-5",
          hasAnyL3
            ? "border-rose-500/80 bg-rose-50/95 text-rose-900 dark:border-rose-500/70 dark:bg-rose-950/45 dark:text-rose-100"
            : "border-amber-400/85 bg-amber-50/95 text-amber-950 dark:border-amber-500/60 dark:bg-amber-950/40 dark:text-amber-100"
        )}
      >
        <div className="mx-auto flex min-h-[44px] w-full max-w-4xl min-w-0 items-center justify-between gap-2">
          <div
            aria-live="polite"
            className="flex min-w-0 flex-1 items-center gap-2 text-xs font-semibold"
          >
            {hasAnyL3 ? (
              <ShieldAlert
                className="h-4 w-4 shrink-0 text-rose-600 dark:text-rose-400"
                aria-hidden="true"
              />
            ) : (
              <AlertTriangle
                className="h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400"
                aria-hidden="true"
              />
            )}
            <span
              className="truncate"
              data-testid="approval-dock-collapsed-summary"
            >
              {items.length} 条命令待审批（{nodeSummary}）
            </span>
            {earliestCountdown && (
              <span
                data-testid="approval-dock-collapsed-countdown"
                className={cn(
                  "inline-flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                  earliestCountdown.isUrgent || earliestCountdown.isExpired
                    ? "bg-rose-500/20 text-rose-700 dark:text-rose-200"
                    : "bg-amber-500/20 text-amber-800 dark:text-amber-200"
                )}
              >
                <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
                <span>
                  {earliestCountdown.isExpired
                    ? earliestCountdown.label
                    : `最早剩余 ${earliestCountdown.label}`}
                </span>
              </span>
            )}
          </div>

          <button
            type="button"
            onClick={() => onSetCollapsed(false)}
            data-testid="approval-dock-expand-btn"
            className={cn(
              "inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-lg border px-3 text-xs font-semibold transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[34px]",
              hasAnyL3
                ? "border-rose-500/60 bg-rose-600 text-white hover:bg-rose-500"
                : "border-amber-500/60 bg-amber-500 text-slate-950 hover:bg-amber-400"
            )}
          >
            <ChevronUp className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <span>展开审批</span>
          </button>
        </div>
      </section>
    );
  }

  // Shared reject reason validation & panel renderer
  const rejectReasonTrimmedLen = state.rejectReasonDraft.trim().length;
  const rejectReasonLiveLen = state.rejectReasonDraft.length;
  const rejectReasonOverLimit = rejectReasonTrimmedLen > REJECT_REASON_MAX_LENGTH;
  const displayedRejectReasonError =
    state.rejectReasonError ||
    (rejectReasonOverLimit
      ? `拒绝原因不能超过 ${REJECT_REASON_MAX_LENGTH} 个字符，请精简后重试。`
      : null);

  const renderRejectReasonPanel = (disabled: boolean) => {
    if (!state.rejectReasonOpen) return null;
    return (
      <div
        data-testid="approval-dock-reject-reason-panel"
        className="shrink-0 space-y-1.5 border-t border-border/70 bg-background/80 px-2.5 py-2 mt-1.5 rounded-lg"
      >
        <div className="flex flex-wrap items-center justify-between gap-1.5">
          <span className="text-[11px] font-semibold text-foreground">
            可选拒绝原因（发送给 AI 以调整排障方案）
          </span>
          <span
            data-testid="approval-dock-reject-reason-count"
            data-over-limit={rejectReasonOverLimit ? "true" : "false"}
            className={cn(
              "font-mono text-[11px]",
              rejectReasonOverLimit
                ? "font-semibold text-rose-600 dark:text-rose-400"
                : "text-muted-foreground"
            )}
          >
            {rejectReasonLiveLen} / {REJECT_REASON_MAX_LENGTH}
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {REJECT_REASON_QUICK_TAGS.map((tag, idx) => (
            <button
              key={tag}
              type="button"
              disabled={disabled}
              onClick={() => onPickRejectQuickTag(tag)}
              data-testid={`approval-dock-reject-quick-${idx}`}
              className="inline-flex min-h-[44px] items-center rounded-full border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:border-amber-500/60 hover:bg-amber-500/10 disabled:opacity-50 md:min-h-[24px] md:px-2.5 md:text-[11px]"
            >
              {tag}
            </button>
          ))}
        </div>

        <input
          type="text"
          value={state.rejectReasonDraft}
          disabled={disabled}
          placeholder="输入拒绝原因（可选，Enter 不会提交，Esc 收起）"
          aria-label="拒绝原因"
          data-testid="approval-dock-reject-reason-input"
          onChange={(e) => onChangeRejectReason(e.target.value)}
          onKeyDown={(e) => {
            // SEC-04: Enter NEVER submits; Escape closes the panel.
            if (e.key === "Enter") {
              e.preventDefault();
              return;
            }
            if (e.key === "Escape") {
              e.preventDefault();
              onToggleRejectReason();
            }
          }}
          className={cn(
            "w-full min-w-0 rounded-md border bg-background px-2.5 py-1.5 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:opacity-60",
            rejectReasonOverLimit
              ? "border-rose-500 focus:ring-rose-500/40"
              : "border-border"
          )}
        />

        {displayedRejectReasonError && (
          <div
            role="alert"
            data-testid="approval-dock-reject-reason-error"
            className="flex items-start gap-1.5 text-[11px] font-medium text-rose-700 dark:text-rose-300"
          >
            <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <span className="min-w-0 break-words [overflow-wrap:anywhere]">
              {displayedRejectReasonError}
            </span>
          </div>
        )}
      </div>
    );
  };

  // Segmented Mode Switcher (`单条 | 清单`), visible only when items.length >= 2
  const renderModeSwitcher = () => {
    if (items.length < 2) return null;
    return (
      <div
        role="group"
        aria-label="审批视图切换"
        data-testid="approval-dock-mode-switcher"
        className="inline-flex shrink-0 items-center rounded-md border border-border bg-background/90 p-0.5"
      >
        <button
          type="button"
          aria-pressed={effectiveViewMode === "single"}
          onClick={() => onSetViewMode("single")}
          data-testid="approval-dock-mode-single-btn"
          className={cn(
            "inline-flex min-h-[44px] items-center rounded px-2 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[24px] md:text-[11px]",
            effectiveViewMode === "single"
              ? "bg-primary text-primary-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          单条
        </button>
        <button
          type="button"
          aria-pressed={effectiveViewMode === "batch"}
          onClick={() => onSetViewMode("batch")}
          data-testid="approval-dock-mode-batch-btn"
          className={cn(
            "inline-flex min-h-[44px] items-center gap-1 rounded px-2 text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[24px] md:text-[11px]",
            effectiveViewMode === "batch"
              ? "bg-primary text-primary-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground"
          )}
        >
          <ListChecks className="h-3 w-3 shrink-0" aria-hidden="true" />
          <span>清单</span>
        </button>
      </div>
    );
  };

  // ============================================================================
  // BATCH MODE (Controlled L2 Batch Approval + Cross-Node Aggregation)
  // ============================================================================
  if (effectiveViewMode === "batch") {
    const groups = groupPendingApprovalsForBatch(items);
    const eligibilityById: Record<string, BatchEligibilityResult> = {};
    const eligibleL2Items: PendingApprovalItem[] = [];
    let truncatedUnexpandedL2Count = 0;
    let l3Count = 0;

    for (const item of items) {
      if (item.riskLevel === "L3") {
        l3Count += 1;
      }
      const res = evaluateBatchApproveEligibility(
        item,
        activeSessionId,
        state.expandedCommandIds,
        allSubmittingIds
      );
      eligibilityById[item.approvalId] = res;
      if (res.eligible) {
        eligibleL2Items.push(item);
      } else if (
        item.riskLevel === "L2" &&
        res.reason === "truncated_requires_expand"
      ) {
        truncatedUnexpandedL2Count += 1;
      }
    }

    const selectedSet = reconcileBatchSelection(
      new Set(state.batchSelectedIds),
      items,
      activeSessionId,
      state.expandedCommandIds,
      allSubmittingIds
    );
    const selectedSummary = summarizeBatchSelection(selectedSet, items);
    const selectedEligibleCount = eligibleL2Items.filter((i) =>
      selectedSet.has(i.approvalId)
    ).length;

    const earliestExpiry = findEarliestExpiresAtMs(items);
    const earliestCountdown = formatApprovalCountdown(
      earliestExpiry,
      nowMs,
      serverClockOffsetMs
    );

    const batchApproveButtonLabel =
      isBatchSubmitting && batchProgress?.action === "approve"
        ? `批准中 ${batchProgress.completed}/${batchProgress.total}...`
        : `批量批准已选 ${selectedSummary.count} 条 L2（涉及 ${selectedSummary.uniqueNodeCount} 个节点）`;

    const batchRejectButtonLabel =
      isBatchSubmitting && batchProgress?.action === "reject"
        ? `拒绝中 ${batchProgress.completed}/${batchProgress.total}...`
        : `批量拒绝已选（${selectedSummary.count}）`;

    return (
      <section
        ref={containerRef}
        role="region"
        aria-label="待审批命令队列"
        data-testid="approval-dock"
        data-collapsed="false"
        data-view-mode="batch"
        data-pending-count={items.length}
        data-focus-pulse={focusPulse ? "true" : "false"}
        onKeyDown={onDockKeyDown}
        className={cn(
          "flex max-h-[45dvh] min-h-0 min-w-0 max-w-full shrink-0 flex-col overflow-hidden border-t-2 transition-shadow md:max-h-[40vh]",
          hasAnyL3
            ? "border-rose-500/85 bg-rose-50/95 text-foreground dark:border-rose-500/75 dark:bg-rose-950/40"
            : "border-amber-400/85 bg-amber-50/95 text-foreground dark:border-amber-500/60 dark:bg-amber-950/35",
          focusPulse &&
            (hasAnyL3
              ? "ring-2 ring-inset ring-rose-500/80"
              : "ring-2 ring-inset ring-amber-500/80")
        )}
      >
        <div className="mx-auto flex min-h-0 w-full max-w-4xl flex-1 flex-col px-3 py-2 sm:px-5">
          {/* Batch Header */}
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 pb-1.5">
            <div className="flex min-w-0 flex-wrap items-center gap-1.5">
              <span
                aria-live="polite"
                data-testid="approval-dock-counter"
                className={cn(
                  "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs font-bold",
                  hasAnyL3
                    ? "border-rose-500/55 bg-rose-500/20 text-rose-800 dark:text-rose-200"
                    : "border-amber-500/50 bg-amber-500/20 text-amber-900 dark:text-amber-200"
                )}
              >
                {hasAnyL3 ? (
                  <ShieldAlert className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                ) : (
                  <AlertTriangle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                )}
                <span>待审批 {items.length} 条</span>
              </span>

              {l3Count > 0 && (
                <span
                  data-testid="approval-dock-l3-count-badge"
                  className="inline-flex items-center gap-1 rounded-md border border-rose-500/60 bg-rose-500/15 px-2 py-0.5 text-[11px] font-semibold text-rose-700 dark:text-rose-200"
                >
                  <ShieldAlert className="h-3 w-3 shrink-0" aria-hidden="true" />
                  <span>含 {l3Count} 条 L3 需单条确认</span>
                </span>
              )}

              {earliestCountdown && (
                <span
                  data-testid="approval-dock-countdown"
                  data-urgent={earliestCountdown.isUrgent ? "true" : "false"}
                  data-expired={earliestCountdown.isExpired ? "true" : "false"}
                  className={cn(
                    "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 font-mono text-[11px] font-semibold",
                    earliestCountdown.isUrgent || earliestCountdown.isExpired
                      ? "border-rose-500/55 bg-rose-500/20 text-rose-700 dark:text-rose-200"
                      : "border-amber-500/40 bg-background/80 text-amber-800 dark:text-amber-200"
                  )}
                >
                  <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
                  <span>
                    {earliestCountdown.isExpired
                      ? earliestCountdown.label
                      : `最早剩余 ${earliestCountdown.label}`}
                  </span>
                </span>
              )}
            </div>

            <div className="flex shrink-0 items-center gap-1.5">
              {renderModeSwitcher()}
              <button
                type="button"
                onClick={() => onSetCollapsed(true)}
                data-testid="approval-dock-collapse-btn"
                title="收起审批托盘为单行胶囊，方便阅读历史日志"
                className="inline-flex min-h-[44px] items-center gap-1 rounded-md border border-border bg-background/90 px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[28px] md:px-2 md:text-[11px]"
              >
                <ChevronDown className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>收起</span>
              </button>
            </div>
          </div>

          {/* Batch Selection Toolbar */}
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-y border-border/60 py-1.5 text-xs">
            <div className="flex flex-wrap items-center gap-1.5">
              <button
                type="button"
                disabled={eligibleL2Items.length === 0 || isBatchSubmitting}
                onClick={onSelectAllEligibleL2}
                data-testid="approval-dock-select-all-l2-btn"
                className="inline-flex min-h-[44px] items-center gap-1 rounded-md border border-border bg-background/90 px-2.5 text-xs font-semibold text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50 md:min-h-[26px] md:text-[11px]"
              >
                <ListChecks className="h-3.5 w-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" aria-hidden="true" />
                <span>
                  全选可批 L2（{selectedEligibleCount}/{eligibleL2Items.length}）
                </span>
              </button>

              <button
                type="button"
                disabled={selectedSet.size === 0 || isBatchSubmitting}
                onClick={onClearBatchSelection}
                data-testid="approval-dock-clear-selection-btn"
                className="inline-flex min-h-[44px] items-center gap-1 rounded-md border border-border bg-background/90 px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-50 md:min-h-[26px] md:text-[11px]"
              >
                <span>清空选择</span>
              </button>
            </div>

            {truncatedUnexpandedL2Count > 0 && (
              <span
                data-testid="approval-dock-truncated-hint"
                className="inline-flex items-center gap-1 text-[11px] font-medium text-amber-800 dark:text-amber-200"
              >
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>
                  另有 {truncatedUnexpandedL2Count} 条长命令需展开查看后方可勾选
                </span>
              </span>
            )}
          </div>

          {/* Batch Partial-Failure / Status Summary Banner (plain text, SEC-06) */}
          {state.batchSummaryBanner && (
            <div
              role="status"
              aria-live="polite"
              data-testid="approval-dock-batch-summary"
              className={cn(
                "mt-1.5 flex shrink-0 items-center justify-between gap-2 rounded-lg border px-3 py-1.5 text-xs font-medium",
                state.batchSummaryBanner.tone === "error"
                  ? "border-rose-500/55 bg-rose-500/15 text-rose-800 dark:text-rose-200"
                  : state.batchSummaryBanner.tone === "warning"
                    ? "border-amber-500/55 bg-amber-500/15 text-amber-900 dark:text-amber-200"
                    : "border-blue-500/45 bg-blue-500/15 text-blue-800 dark:text-blue-200"
              )}
            >
              <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                {state.batchSummaryBanner.message}
              </span>
              <button
                type="button"
                onClick={onDismissBatchSummary}
                aria-label="关闭批量结果提示"
                className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded hover:bg-background/40 md:h-5 md:w-5 md:min-h-0 md:min-w-0"
              >
                <X className="h-3.5 w-3.5" aria-hidden="true" />
              </button>
            </div>
          )}

          {/* Scrollable Batch List */}
          <div
            data-testid="approval-dock-batch-list"
            className="min-h-0 flex-1 space-y-2 overflow-y-auto py-2 pr-0.5"
          >
            {groups.map((group) => {
              const previewMeta = buildCommandPreviewMeta(group.command);

              if (group.isCrossNodeAggregate) {
                const groupItemIds = group.items.map((i) => i.approvalId);
                const isGroupExpanded = group.items.every((i) =>
                  Boolean(state.expandedCommandIds[i.approvalId])
                );
                const isGroupWrapped = previewMeta.isTruncated && isGroupExpanded;
                const groupEligibleItems = group.items.filter(
                  (i) => eligibilityById[i.approvalId]?.eligible
                );
                const groupSelectedCount = group.items.filter((i) =>
                  selectedSet.has(i.approvalId)
                ).length;
                const isAllSelected =
                  groupEligibleItems.length > 0 &&
                  groupSelectedCount === groupEligibleItems.length;
                const isPartialSelected =
                  groupSelectedCount > 0 &&
                  groupSelectedCount < groupEligibleItems.length;
                const groupCheckboxDisabled =
                  isBatchSubmitting ||
                  groupEligibleItems.length === 0 ||
                  (previewMeta.isTruncated && !isGroupExpanded);
                const groupEarliestExpiry = findEarliestExpiresAtMs(group.items);
                const groupCountdown = formatApprovalCountdown(
                  groupEarliestExpiry,
                  nowMs,
                  serverClockOffsetMs
                );
                const displayedCommand = sanitizeCommandForDisplay(
                  previewMeta.isTruncated && !isGroupExpanded
                    ? previewMeta.previewText
                    : previewMeta.fullCommand
                );

                return (
                  <div
                    key={group.groupKey}
                    data-testid={`approval-batch-group-${group.groupKey}`}
                    data-aggregate="true"
                    className="min-w-0 max-w-full space-y-2 rounded-lg border border-amber-500/45 bg-background/90 p-2.5"
                  >
                    {/* Aggregate Card Header */}
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex min-w-0 flex-wrap items-center gap-2">
                        <label className="inline-flex min-h-[44px] min-w-[44px] cursor-pointer items-center justify-center md:min-h-0 md:min-w-0">
                          <input
                            type="checkbox"
                            checked={isAllSelected}
                            aria-checked={
                              isAllSelected
                                ? "true"
                                : isPartialSelected
                                  ? "mixed"
                                  : "false"
                            }
                            disabled={groupCheckboxDisabled}
                            aria-label={`选择跨节点同命令组（${group.items.length} 个节点）`}
                            data-testid={`approval-batch-group-checkbox-${group.groupKey}`}
                            ref={(el) => {
                              if (el) {
                                el.indeterminate = isPartialSelected;
                              }
                            }}
                            onChange={(e) =>
                              onToggleSelectBatchGroup(group, e.target.checked)
                            }
                            className="h-4 w-4 shrink-0 rounded border-amber-500 accent-emerald-600 disabled:cursor-not-allowed disabled:opacity-45"
                          />
                        </label>

                        <span
                          data-testid={`approval-batch-group-badge-${group.groupKey}`}
                          className="inline-flex items-center gap-1 rounded-md border border-blue-500/40 bg-blue-500/15 px-2 py-0.5 text-[11px] font-semibold text-blue-800 dark:text-blue-200"
                        >
                          <Layers className="h-3 w-3 shrink-0" aria-hidden="true" />
                          <span>跨节点同命令 · {group.items.length} 个节点</span>
                        </span>

                        <span className="inline-flex items-center rounded-md border border-amber-500/45 bg-amber-500/15 px-1.5 py-0.5 text-[11px] font-semibold text-amber-800 dark:text-amber-200">
                          L2 变更
                        </span>

                        {groupCountdown && (
                          <span
                            className={cn(
                              "inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                              groupCountdown.isUrgent || groupCountdown.isExpired
                                ? "bg-rose-500/20 text-rose-700 dark:text-rose-200"
                                : "bg-amber-500/15 text-amber-800 dark:text-amber-200"
                            )}
                          >
                            <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
                            <span>{groupCountdown.label}</span>
                          </span>
                        )}
                      </div>
                    </div>

                    {/* Per-Node Independent Capsules */}
                    <div className="flex flex-wrap items-center gap-1.5">
                      {group.items.map((item) => {
                        const elig = eligibilityById[item.approvalId];
                        const isItemSubmitting = allSubmittingIds.has(
                          item.approvalId
                        );
                        const itemChecked = selectedSet.has(item.approvalId);
                        const capsule = getNodeColorCapsule(
                          item.nodeColorToken,
                          item.nodeId || item.nodeName,
                          item.nodeStatus as NodeAvailability | undefined
                        );
                        return (
                          <div
                            key={item.approvalId}
                            data-testid={`approval-batch-node-capsule-${item.approvalId}`}
                            className={cn(
                              "inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[11px] font-medium transition-colors",
                              itemChecked
                                ? "border-emerald-500/60 bg-emerald-500/10 text-foreground"
                                : "border-border bg-card text-foreground",
                              isItemSubmitting && "opacity-60"
                            )}
                          >
                            <label className="inline-flex min-h-[44px] min-w-[44px] cursor-pointer items-center justify-center md:min-h-0 md:min-w-0">
                              <input
                                type="checkbox"
                                checked={itemChecked}
                                disabled={!elig?.eligible || isBatchSubmitting}
                                aria-label={`选择节点 ${item.nodeName}`}
                                data-testid={`approval-batch-item-checkbox-${item.approvalId}`}
                                onChange={(e) =>
                                  onToggleSelectBatchItem(
                                    item.approvalId,
                                    e.target.checked
                                  )
                                }
                                className="h-4 w-4 shrink-0 rounded accent-emerald-600 disabled:cursor-not-allowed disabled:opacity-45 md:h-3.5 md:w-3.5"
                              />
                            </label>
                            <span
                              className={cn(
                                "inline-flex items-center gap-1 rounded-full px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                                capsule.pill
                              )}
                            >
                              <span
                                className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)}
                              />
                              <span className="max-w-[120px] truncate">
                                {item.nodeName}
                              </span>
                            </span>
                            <button
                              type="button"
                              onClick={() =>
                                onJumpToAnchor(
                                  item.anchorMessageId,
                                  item.approvalId
                                )
                              }
                              title={`定位 ${item.nodeName} 上下文`}
                              aria-label={`定位 ${item.nodeName} 上下文`}
                              data-testid={`approval-batch-jump-${item.approvalId}`}
                              className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-full text-muted-foreground hover:bg-accent hover:text-foreground md:h-5 md:w-5 md:min-h-0 md:min-w-0"
                            >
                              <ArrowUpRight className="h-3.5 w-3.5 md:h-3 md:w-3" aria-hidden="true" />
                            </button>
                            {item.editable && (
                              <button
                                type="button"
                                disabled={isItemSubmitting || isBatchSubmitting}
                                onClick={() => onEditFromBatch(item)}
                                title={`修改 ${item.nodeName} 命令`}
                                aria-label={`修改 ${item.nodeName} 命令`}
                                data-testid={`approval-batch-edit-${item.approvalId}`}
                                className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-full text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-45 md:h-5 md:w-5 md:min-h-0 md:min-w-0"
                              >
                                <Edit3 className="h-3.5 w-3.5 md:h-3 md:w-3" aria-hidden="true" />
                              </button>
                            )}
                          </div>
                        );
                      })}
                    </div>

                    {/* Per-item inline errors inside aggregate group (plain text, SEC-06) */}
                    {group.items.map((item) => {
                      const err = state.errorByApprovalId[item.approvalId];
                      if (!err) return null;
                      return (
                        <div
                          key={`err-${item.approvalId}`}
                          role="alert"
                          data-testid={`approval-batch-item-error-${item.approvalId}`}
                          className="flex items-start gap-1.5 rounded-md border border-rose-500/50 bg-rose-500/15 px-2.5 py-1.5 text-[11px] text-rose-700 dark:text-rose-200"
                        >
                          <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                          <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                            <strong className="font-mono">[{item.nodeName}]</strong>{" "}
                            {err}
                          </span>
                        </div>
                      );
                    })}

                    {/* Shared Command Preview with SEC-01 Forced Wrap Unlock */}
                    <div className="min-w-0 max-w-full overflow-hidden rounded-md border border-slate-700/80 bg-slate-950 text-slate-100">
                      <div className="flex items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1 text-[11px] text-slate-300">
                        <span className="inline-flex items-center gap-1.5 font-mono">
                          <Terminal className="h-3 w-3 shrink-0 text-emerald-400" aria-hidden="true" />
                          <span>
                            {previewMeta.totalLines > 1
                              ? `共享命令 · 共 ${previewMeta.totalLines} 行`
                              : "共享命令"}
                          </span>
                        </span>
                        {isGroupWrapped && (
                          <div className="flex items-center gap-2">
                            <span className="rounded bg-emerald-500/15 px-1.5 py-0.5 text-[10px] font-medium text-emerald-300">
                              已自动折行显示全部
                            </span>
                            <button
                              type="button"
                              onClick={() =>
                                onToggleExpandCommands(groupItemIds, false)
                              }
                              data-testid={`approval-batch-collapse-group-${group.groupKey}`}
                              className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium text-blue-300 hover:bg-slate-800"
                            >
                              <ChevronUp className="h-3 w-3" aria-hidden="true" />
                              <span>收起预览</span>
                            </button>
                          </div>
                        )}
                      </div>

                      <div
                        data-testid={`approval-batch-group-viewport-${group.groupKey}`}
                        data-wrapped={isGroupWrapped ? "true" : "false"}
                        className={cn(
                          "apis-terminal-scroll min-w-0 max-w-full px-2.5 py-1.5",
                          isGroupWrapped
                            ? "max-h-40 overflow-y-auto overflow-x-hidden"
                            : "overflow-x-auto"
                        )}
                      >
                        <pre
                          data-testid={`approval-batch-group-pre-${group.groupKey}`}
                          className={cn(
                            "m-0 font-mono text-xs leading-relaxed text-slate-100",
                            isGroupWrapped
                              ? "whitespace-pre-wrap break-all"
                              : "whitespace-pre"
                          )}
                        >
                          <code>
                            {previewMeta.totalLines <= 1 && (
                              <span className="select-none text-emerald-400">$ </span>
                            )}
                            {displayedCommand}
                          </code>
                        </pre>
                      </div>

                      {previewMeta.isTruncated && !isGroupExpanded && (
                        <button
                          type="button"
                          onClick={() =>
                            onToggleExpandCommands(groupItemIds, true)
                          }
                          data-testid={`approval-batch-expand-group-${group.groupKey}`}
                          data-truncation-reason={
                            previewMeta.truncationReason ?? undefined
                          }
                          className="flex min-h-[44px] w-full items-center justify-center gap-1.5 border-t border-amber-500/60 bg-amber-500/20 px-3 py-1 text-xs font-semibold text-amber-200 transition-colors hover:bg-amber-500/30 md:min-h-[30px]"
                        >
                          <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-300" aria-hidden="true" />
                          <span>
                            {formatTruncationBannerText(previewMeta, true)}
                          </span>
                        </button>
                      )}
                    </div>
                  </div>
                );
              }

              // Singleton Card (L2 or isolated L3)
              const item = group.items[0];
              const isL3 = item.riskLevel === "L3";
              const elig = eligibilityById[item.approvalId];
              const isItemSubmitting = allSubmittingIds.has(item.approvalId);
              const isItemExpanded = Boolean(
                state.expandedCommandIds[item.approvalId]
              );
              const isItemWrapped = previewMeta.isTruncated && isItemExpanded;
              const itemChecked = !isL3 && selectedSet.has(item.approvalId);
              const itemError = state.errorByApprovalId[item.approvalId] ?? "";
              const capsule = getNodeColorCapsule(
                item.nodeColorToken,
                item.nodeId || item.nodeName,
                item.nodeStatus as NodeAvailability | undefined
              );
              const itemCountdown = formatApprovalCountdown(
                item.expiresAtMs,
                nowMs,
                serverClockOffsetMs
              );
              const displayedCommand = sanitizeCommandForDisplay(
                previewMeta.isTruncated && !isItemExpanded
                  ? previewMeta.previewText
                  : previewMeta.fullCommand
              );

              return (
                <div
                  key={item.approvalId}
                  data-testid={`approval-batch-card-${item.approvalId}`}
                  data-risk-level={item.riskLevel}
                  className={cn(
                    "min-w-0 max-w-full space-y-1.5 rounded-lg border p-2.5",
                    isL3
                      ? "border-rose-500/60 bg-rose-500/10 dark:bg-rose-950/35"
                      : "border-border bg-background/90",
                    isItemSubmitting && "opacity-75"
                  )}
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                      <label className="inline-flex min-h-[44px] min-w-[44px] cursor-pointer items-center justify-center md:min-h-0 md:min-w-0">
                        <input
                          type="checkbox"
                          checked={itemChecked}
                          disabled={
                            isL3 || !elig?.eligible || isBatchSubmitting
                          }
                          aria-label={
                            isL3
                              ? `L3 高危命令禁止批量勾选（${item.nodeName}）`
                              : `选择节点 ${item.nodeName} 待批命令`
                          }
                          data-testid={`approval-batch-item-checkbox-${item.approvalId}`}
                          onChange={(e) =>
                            !isL3 &&
                            onToggleSelectBatchItem(
                              item.approvalId,
                              e.target.checked
                            )
                          }
                          className="h-4 w-4 shrink-0 rounded accent-emerald-600 disabled:cursor-not-allowed disabled:opacity-45"
                        />
                      </label>

                      <span
                        className={cn(
                          "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 font-mono text-[11px] font-semibold",
                          capsule.pill
                        )}
                      >
                        <span
                          className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)}
                        />
                        <span className="max-w-[140px] truncate">
                          {item.nodeName}
                        </span>
                      </span>

                      {isL3 ? (
                        <span
                          data-testid={`approval-batch-l3-badge-${item.approvalId}`}
                          className="inline-flex items-center gap-1 rounded-md border border-rose-500/60 bg-rose-500/15 px-2 py-0.5 text-[11px] font-semibold text-rose-700 dark:text-rose-200"
                        >
                          <ShieldAlert className="h-3 w-3 shrink-0" aria-hidden="true" />
                          <span>L3 高危 · 需单独确认</span>
                        </span>
                      ) : (
                        <span className="inline-flex items-center gap-1 rounded-md border border-amber-500/45 bg-amber-500/15 px-1.5 py-0.5 text-[11px] font-semibold text-amber-800 dark:text-amber-200">
                          <span>
                            {item.riskLevel === "L2"
                              ? "L2 变更"
                              : item.riskLevel}
                          </span>
                          {item.matchedRules.length > 0 && (
                            <span className="max-w-[180px] truncate font-normal opacity-90">
                              · {item.matchedRules.join(" · ")}
                            </span>
                          )}
                        </span>
                      )}

                      {itemCountdown && (
                        <span
                          className={cn(
                            "inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[11px] font-semibold",
                            itemCountdown.isUrgent || itemCountdown.isExpired
                              ? "bg-rose-500/20 text-rose-700 dark:text-rose-200"
                              : "bg-amber-500/15 text-amber-800 dark:text-amber-200"
                          )}
                        >
                          <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
                          <span>{itemCountdown.label}</span>
                        </span>
                      )}

                      {(() => {
                        const matchedRev = findReviewingApproval(
                          effectiveReviewingMap,
                          {
                            taskId: item.approvalId,
                            toolCallId: item.toolCallId,
                          }
                        );
                        if (!matchedRev) return null;
                        return (
                          <span
                            data-testid={`approval-batch-reviewing-${item.approvalId}`}
                            className="inline-flex items-center gap-1 rounded-md border border-indigo-500/45 bg-indigo-500/15 px-1.5 py-0.5 text-[11px] font-medium text-indigo-800 dark:text-indigo-200"
                          >
                            <Loader2
                              className="h-3 w-3 shrink-0 animate-spin"
                              aria-hidden="true"
                            />
                            <span>
                              AI 审查中（{matchedRev.reviewModel || "审查模型"}）...
                            </span>
                          </span>
                        );
                      })()}
                    </div>

                    <div className="flex shrink-0 items-center gap-1">
                      {isL3 && (
                        <button
                          type="button"
                          onClick={() => onOpenSingleForItem(item.approvalId)}
                          data-testid={`approval-batch-open-single-${item.approvalId}`}
                          className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center gap-1 rounded-md border border-rose-500/60 bg-rose-600 px-2.5 text-xs font-semibold text-white hover:bg-rose-500 md:min-h-[24px] md:min-w-0 md:px-2 md:text-[11px]"
                        >
                          <span>前往单条确认</span>
                        </button>
                      )}
                      {item.editable && !isL3 && (
                        <button
                          type="button"
                          disabled={isItemSubmitting || isBatchSubmitting}
                          onClick={() => onEditFromBatch(item)}
                          data-testid={`approval-batch-edit-${item.approvalId}`}
                          className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center gap-1 rounded-md border border-border bg-background px-2.5 text-xs font-medium text-foreground hover:bg-accent disabled:opacity-45 md:min-h-[24px] md:min-w-0 md:px-2 md:text-[11px]"
                        >
                          <Edit3 className="h-3.5 w-3.5 shrink-0 md:h-3 md:w-3" aria-hidden="true" />
                          <span>修改</span>
                        </button>
                      )}
                      <button
                        type="button"
                        onClick={() =>
                          onJumpToAnchor(item.anchorMessageId, item.approvalId)
                        }
                        data-testid={`approval-batch-jump-${item.approvalId}`}
                        title="在对话流中定位"
                        aria-label={`定位 ${item.nodeName} 上下文`}
                        className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center gap-1 rounded-md border border-border bg-background px-2.5 text-xs font-medium text-foreground hover:bg-accent md:min-h-[24px] md:min-w-0 md:px-2 md:text-[11px]"
                      >
                        <ArrowUpRight className="h-3.5 w-3.5 shrink-0 md:h-3 md:w-3" aria-hidden="true" />
                        <span>定位</span>
                      </button>
                    </div>
                  </div>

                  {/* Three-State Auto-Approve Notice in Batch Card */}
                  {renderAutoApproveNotice(
                    item,
                    `approval-batch-auto-notice-${item.approvalId}`
                  )}

                  {/* Command Preview */}
                  <div className="min-w-0 max-w-full overflow-hidden rounded-md border border-slate-700/80 bg-slate-950 text-slate-100">
                    {isItemWrapped && (
                      <div className="flex items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1 text-[11px] text-slate-300">
                        <span className="rounded bg-emerald-500/15 px-1.5 py-0.5 text-[10px] font-medium text-emerald-300">
                          已自动折行显示全部
                        </span>
                        <button
                          type="button"
                          onClick={() =>
                            onToggleExpandCommand(item.approvalId, false)
                          }
                          data-testid={`approval-batch-collapse-item-${item.approvalId}`}
                          className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium text-blue-300 hover:bg-slate-800"
                        >
                          <ChevronUp className="h-3 w-3" aria-hidden="true" />
                          <span>收起预览</span>
                        </button>
                      </div>
                    )}

                    <div
                      data-testid={`approval-batch-item-viewport-${item.approvalId}`}
                      data-wrapped={isItemWrapped ? "true" : "false"}
                      className={cn(
                        "apis-terminal-scroll min-w-0 max-w-full px-2.5 py-1.5",
                        isItemWrapped
                          ? "max-h-40 overflow-y-auto overflow-x-hidden"
                          : "overflow-x-auto"
                      )}
                    >
                      <pre
                        data-testid={`approval-batch-item-pre-${item.approvalId}`}
                        className={cn(
                          "m-0 font-mono text-xs leading-relaxed text-slate-100",
                          isItemWrapped
                            ? "whitespace-pre-wrap break-all"
                            : "whitespace-pre"
                        )}
                      >
                        <code>
                          {previewMeta.totalLines <= 1 && (
                            <span className="select-none text-emerald-400">$ </span>
                          )}
                          {displayedCommand}
                        </code>
                      </pre>
                    </div>

                    {previewMeta.isTruncated && !isItemExpanded && !isL3 && (
                      <button
                        type="button"
                        onClick={() =>
                          onToggleExpandCommand(item.approvalId, true)
                        }
                        data-testid={`approval-batch-expand-item-${item.approvalId}`}
                        data-truncation-reason={
                          previewMeta.truncationReason ?? undefined
                        }
                        className="flex min-h-[44px] w-full items-center justify-center gap-1.5 border-t border-amber-500/60 bg-amber-500/20 px-3 py-1 text-xs font-semibold text-amber-200 transition-colors hover:bg-amber-500/30 md:min-h-[30px]"
                      >
                        <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-300" aria-hidden="true" />
                        <span>
                          {formatTruncationBannerText(previewMeta, true)}
                        </span>
                      </button>
                    )}
                  </div>

                  {/* Plain-text inline error (SEC-06) */}
                  {itemError && (
                    <div
                      role="alert"
                      data-testid={`approval-batch-item-error-${item.approvalId}`}
                      className="flex items-start gap-1.5 rounded-md border border-rose-500/50 bg-rose-500/15 px-2.5 py-1.5 text-[11px] text-rose-700 dark:text-rose-200"
                    >
                      <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                      <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                        {itemError}
                      </span>
                    </div>
                  )}
                </div>
              );
            })}
          </div>

          {/* Optional Reject Reason Drawer */}
          {renderRejectReasonPanel(isBatchSubmitting)}

          {/* Sticky Batch Decision Footer */}
          <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t border-border/60 pt-2">
            <div className="flex flex-1 flex-wrap items-center gap-1.5 sm:flex-initial">
              <button
                type="button"
                disabled={
                  selectedSummary.count === 0 ||
                  isBatchSubmitting ||
                  rejectReasonOverLimit
                }
                aria-busy={
                  isBatchSubmitting && batchProgress?.action === "reject"
                    ? "true"
                    : undefined
                }
                onClick={onBatchRejectClick}
                data-testid="approval-dock-batch-reject-btn"
                className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg border border-border bg-background px-3 text-xs font-semibold text-foreground transition-colors hover:border-rose-500/60 hover:bg-rose-500/10 hover:text-rose-700 dark:hover:text-rose-300 disabled:cursor-not-allowed disabled:opacity-50 sm:flex-initial md:min-h-[36px]"
              >
                {isBatchSubmitting && batchProgress?.action === "reject" ? (
                  <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin" aria-hidden="true" />
                ) : (
                  <X className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                )}
                <span>{batchRejectButtonLabel}</span>
              </button>

              <button
                type="button"
                disabled={isBatchSubmitting}
                onClick={onToggleRejectReason}
                data-testid="approval-dock-toggle-reject-reason-btn"
                aria-expanded={state.rejectReasonOpen}
                className={cn(
                  "inline-flex min-h-[44px] items-center justify-center gap-1 whitespace-nowrap rounded-lg border px-2.5 text-xs font-medium transition-colors disabled:opacity-50 md:min-h-[36px]",
                  state.rejectReasonOpen
                    ? "border-amber-500/60 bg-amber-500/15 text-amber-900 dark:text-amber-200"
                    : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                )}
              >
                <MessageSquarePlus className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>
                  {state.rejectReasonOpen ? "收起拒绝原因" : "+ 附带拒绝原因"}
                </span>
              </button>
            </div>

            <button
              type="button"
              disabled={selectedSummary.count === 0 || isBatchSubmitting}
              aria-busy={
                isBatchSubmitting && batchProgress?.action === "approve"
                  ? "true"
                  : undefined
              }
              onClick={onBatchApproveClick}
              data-testid="approval-dock-batch-approve-btn"
              className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg bg-emerald-600 px-4 text-xs font-semibold text-white shadow-sm transition-colors hover:bg-emerald-500 disabled:cursor-not-allowed disabled:opacity-45 sm:flex-initial md:min-h-[36px]"
            >
              {isBatchSubmitting && batchProgress?.action === "approve" ? (
                <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin" aria-hidden="true" />
              ) : (
                <Check className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              )}
              <span>{batchApproveButtonLabel}</span>
            </button>
          </div>
        </div>
      </section>
    );
  }

  // ============================================================================
  // SINGLE MODE (Phase 1 Carousel + Phase 2A Reject Reason & Edit Line Diff)
  // ============================================================================
  const isL3 = currentItem.riskLevel === "L3";
  const isSubmitting = allSubmittingIds.has(currentItem.approvalId);

  const isEditing = state.editingApprovalId === currentItem.approvalId;
  const isCommandExpanded = Boolean(
    state.expandedCommandIds[currentItem.approvalId]
  );
  const currentDraft =
    state.draftByApprovalId[currentItem.approvalId] ?? currentItem.command;
  // M-07: Compute preview metadata from currentDraft while editing so SEC-01
  // truncation and control-char review gates stay active in edit mode.
  const previewMeta = buildCommandPreviewMeta(
    isEditing ? currentDraft : currentItem.command
  );
  const inlineError = state.errorByApprovalId[currentItem.approvalId] ?? "";
  const isL3Confirmed = Boolean(state.l3ConfirmedIds[currentItem.approvalId]);

  const editDiff = isEditing
    ? computeCommandLineDiff(currentItem.command, currentDraft)
    : null;
  const isEditDiffCollapsed = Boolean(
    state.diffCollapsedByApprovalId[currentItem.approvalId]
  );

  const countdown = formatApprovalCountdown(
    currentItem.expiresAtMs,
    nowMs,
    serverClockOffsetMs
  );
  const currentReviewing = findReviewingApproval(effectiveReviewingMap, {
    taskId: currentItem.approvalId,
    toolCallId: currentItem.toolCallId,
  });

  const approveGuard = evaluateApproveGuard({
    item: currentItem,
    activeSessionId,
    isTruncated: previewMeta.isTruncated,
    isCommandExpanded,
    isEditing,
    isSubmitting,
    isL3Confirmed,
  });

  const capsule = getNodeColorCapsule(
    currentItem.nodeColorToken,
    currentItem.nodeId || currentItem.nodeName,
    currentItem.nodeStatus as NodeAvailability | undefined
  );

  const prevItem =
    items.length > 1
      ? items[(activeIndex - 1 + items.length) % items.length]
      : null;
  const nextItem =
    items.length > 1 ? items[(activeIndex + 1) % items.length] : null;

  const displayedCommand = sanitizeCommandForDisplay(
    previewMeta.isTruncated && !isCommandExpanded
      ? previewMeta.previewText
      : previewMeta.fullCommand
  );
  const isWrappedExpandedView = previewMeta.isTruncated && isCommandExpanded;
  const truncationBannerText = formatTruncationBannerText(previewMeta, false);
  const matchedRuleSummary = currentItem.matchedRules.join(" · ");

  return (
    <section
      ref={containerRef}
      role="region"
      aria-label="待审批命令队列"
      data-testid="approval-dock"
      data-collapsed="false"
      data-view-mode="single"
      data-active-approval-id={currentItem.approvalId}
      data-risk-level={currentItem.riskLevel}
      data-editing={isEditing ? "true" : "false"}
      data-focus-pulse={focusPulse ? "true" : "false"}
      onKeyDown={onDockKeyDown}
      className={cn(
        "flex max-h-[45dvh] min-h-0 min-w-0 max-w-full shrink-0 flex-col overflow-hidden border-t-2 transition-shadow md:max-h-[40vh]",
        isL3
          ? "border-rose-500/85 bg-rose-50/95 text-foreground dark:border-rose-500/75 dark:bg-rose-950/40"
          : "border-amber-400/85 bg-amber-50/95 text-foreground dark:border-amber-500/60 dark:bg-amber-950/35",
        focusPulse &&
          (isL3
            ? "ring-2 ring-inset ring-rose-500/80"
            : "ring-2 ring-inset ring-amber-500/80")
      )}
    >
      <div className="mx-auto flex min-h-0 w-full max-w-4xl flex-1 flex-col px-3 py-2 sm:px-5">
        {/* Dock Header (Fixed at top of dock) */}
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 pb-2">
          <div className="flex min-w-0 flex-wrap items-center gap-1.5">
            {/* Queue Counter */}
            <span
              aria-live="polite"
              data-testid="approval-dock-counter"
              className={cn(
                "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs font-bold",
                isL3
                  ? "border-rose-500/55 bg-rose-500/20 text-rose-800 dark:text-rose-200"
                  : "border-amber-500/50 bg-amber-500/20 text-amber-900 dark:text-amber-200"
              )}
            >
              {isL3 ? (
                <ShieldAlert className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              ) : (
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              )}
              <span>
                待审批 {activeIndex + 1}/{items.length}
              </span>
            </span>

            {/* Prev / Next Queue Switchers */}
            {items.length > 1 && (
              <div className="inline-flex items-center gap-1">
                <button
                  type="button"
                  onClick={() =>
                    prevItem && onSelectApprovalId(prevItem.approvalId)
                  }
                  aria-label="上一条待审批命令"
                  data-testid="approval-dock-prev-btn"
                  className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-md border border-border bg-background/90 text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[28px] md:min-w-[28px]"
                >
                  <ChevronLeft className="h-4 w-4 md:h-3.5 md:w-3.5" />
                </button>
                <button
                  type="button"
                  onClick={() =>
                    nextItem && onSelectApprovalId(nextItem.approvalId)
                  }
                  aria-label="下一条待审批命令"
                  data-testid="approval-dock-next-btn"
                  className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-md border border-border bg-background/90 text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[28px] md:min-w-[28px]"
                >
                  <ChevronRight className="h-4 w-4 md:h-3.5 md:w-3.5" />
                </button>
              </div>
            )}

            {/* Node Color Capsule */}
            <span
              data-testid="approval-dock-node-badge"
              className={cn(
                "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 font-mono text-[11px] font-semibold",
                capsule.pill
              )}
            >
              <span className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)} />
              <span className="max-w-[140px] truncate">
                {currentItem.nodeName}
              </span>
            </span>

            {/* Risk Level + Matched Rule Summary */}
            <span
              data-testid="approval-dock-risk-badge"
              className={cn(
                "inline-flex max-w-full items-center gap-1 rounded-md border px-2 py-0.5 text-[11px] font-semibold",
                isL3
                  ? "border-rose-500/60 bg-rose-500/15 text-rose-700 dark:text-rose-200"
                  : "border-amber-500/45 bg-amber-500/15 text-amber-800 dark:text-amber-200"
              )}
            >
              <span>
                {isL3
                  ? "L3 绝对红线"
                  : currentItem.riskLevel === "L2"
                    ? "L2 变更"
                    : currentItem.riskLevel}
              </span>
              {matchedRuleSummary && (
                <span className="max-w-[220px] truncate font-normal opacity-90">
                  · {matchedRuleSummary}
                </span>
              )}
            </span>

            {/* Calibrated Countdown (only when expiresAtMs is provided) */}
            {countdown && (
              <span
                data-testid="approval-dock-countdown"
                data-urgent={countdown.isUrgent ? "true" : "false"}
                data-expired={countdown.isExpired ? "true" : "false"}
                className={cn(
                  "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 font-mono text-[11px] font-semibold",
                  countdown.isUrgent || countdown.isExpired
                    ? "border-rose-500/55 bg-rose-500/20 text-rose-700 dark:text-rose-200"
                    : "border-amber-500/40 bg-background/80 text-amber-800 dark:text-amber-200"
                )}
              >
                <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
                <span>{countdown.label}</span>
              </span>
            )}

            {/* Reviewing Indicator Badge (Dual-Key Lookup on taskId / toolCallId) */}
            {currentReviewing && (
              <span
                data-testid="approval-dock-reviewing-badge"
                className="inline-flex items-center gap-1 rounded-md border border-indigo-500/45 bg-indigo-500/15 px-2 py-0.5 text-[11px] font-medium text-indigo-800 dark:text-indigo-200"
              >
                <Loader2 className="h-3 w-3 shrink-0 animate-spin" aria-hidden="true" />
                <span>
                  AI 审查中（{currentReviewing.reviewModel || "审查模型"}）...
                </span>
              </span>
            )}
          </div>

          {/* Right Header Controls: Mode Switcher, Jump to Context & Collapse */}
          <div className="flex shrink-0 items-center gap-1.5">
            {renderModeSwitcher()}

            <button
              type="button"
              onClick={() =>
                onJumpToAnchor(
                  currentItem.anchorMessageId,
                  currentItem.approvalId
                )
              }
              data-testid="approval-dock-jump-btn"
              title="在上方对话流中定位该审批的上下文位置"
              className="inline-flex min-h-[44px] items-center gap-1 rounded-md border border-border bg-background/90 px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[28px] md:px-2 md:text-[11px]"
            >
              <ArrowUpRight className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>定位</span>
            </button>

            <button
              type="button"
              onClick={() => onSetCollapsed(true)}
              data-testid="approval-dock-collapse-btn"
              title="收起审批托盘为单行胶囊，方便阅读历史日志"
              className="inline-flex min-h-[44px] items-center gap-1 rounded-md border border-border bg-background/90 px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[28px] md:px-2 md:text-[11px]"
            >
              <ChevronDown className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>收起</span>
            </button>
          </div>
        </div>

        {/* Scrollable Body (Command Preview / Editor + Live Diff + Reason + L3 Check + Error) */}
        <div className="min-h-0 flex-1 space-y-2 overflow-y-auto pr-0.5">
          {renderAutoApproveNotice(
            currentItem,
            "approval-dock-auto-block-notice"
          )}

          {currentItem.reasonSummary && (
            <p
              data-testid="approval-dock-reason"
              className="min-w-0 break-words text-xs leading-relaxed text-muted-foreground [overflow-wrap:anywhere]"
            >
              <span className="font-semibold text-foreground">意图说明：</span>
              {currentItem.reasonSummary}
            </p>
          )}

          {isEditing ? (
            <div className="min-w-0 max-w-full space-y-2">
              <div className="flex flex-wrap items-center justify-between gap-2 text-[11px]">
                <span className="font-medium text-amber-800 dark:text-amber-200">
                  正在修改待执行命令（Enter 换行，Esc 退出编辑，须点击按钮确认提交）
                </span>
                <button
                  type="button"
                  disabled={isSubmitting}
                  onClick={onCancelEdit}
                  data-testid="approval-dock-cancel-edit-btn"
                  className="inline-flex min-h-[44px] items-center gap-1 rounded px-2 text-xs text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[26px] md:text-[11px]"
                >
                  <X className="h-3 w-3 shrink-0" aria-hidden="true" />
                  <span>取消编辑</span>
                </button>
              </div>

              <textarea
                value={currentDraft}
                disabled={isSubmitting}
                onChange={(e) =>
                  onChangeDraft(currentItem.approvalId, e.target.value)
                }
                onKeyDown={onDockKeyDown}
                rows={Math.min(10, Math.max(4, previewMeta.totalLines + 1))}
                spellCheck={false}
                aria-label="修改待审批命令"
                data-testid="approval-dock-edit-textarea"
                className="w-full min-w-0 max-w-full resize-y overflow-x-auto whitespace-pre rounded-lg border border-amber-500/70 bg-slate-950 p-2.5 font-mono text-xs leading-relaxed text-slate-100 focus:border-primary focus:outline-none disabled:opacity-60"
              />

              {/* M-07 / H-04: Mandatory SEC-01 review/expand strip in edit mode */}
              {previewMeta.isTruncated && !isCommandExpanded && (
                <button
                  type="button"
                  onClick={() =>
                    onToggleExpandCommand(currentItem.approvalId, true)
                  }
                  data-testid="approval-dock-expand-full-cmd-btn"
                  data-truncation-reason={
                    previewMeta.truncationReason ?? undefined
                  }
                  className="flex min-h-[44px] w-full items-center justify-center gap-1.5 rounded-lg border border-amber-500/60 bg-amber-500/20 px-3 py-1.5 text-xs font-semibold text-amber-900 transition-colors hover:bg-amber-500/30 dark:text-amber-200 md:min-h-[34px]"
                >
                  <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-300" aria-hidden="true" />
                  <span>{truncationBannerText}</span>
                </button>
              )}

              {previewMeta.isTruncated && isCommandExpanded && (
                <div
                  data-testid="approval-dock-edit-sanitized-review"
                  className="min-w-0 max-w-full overflow-hidden rounded-lg border border-emerald-500/45 bg-slate-950 text-slate-100"
                >
                  <div className="flex items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/95 px-2.5 py-1 text-[11px] text-slate-300">
                    <span className="font-medium text-emerald-300">
                      完整审阅视图（自动折行 · 控制符已转义）
                    </span>
                    <button
                      type="button"
                      onClick={() =>
                        onToggleExpandCommand(currentItem.approvalId, false)
                      }
                      className="inline-flex min-h-[44px] items-center gap-1 rounded px-2 text-xs text-blue-300 hover:bg-slate-800 md:min-h-0 md:px-1.5 md:py-0.5 md:text-[11px]"
                    >
                      <ChevronUp className="h-3 w-3" aria-hidden="true" />
                      <span>收起审阅</span>
                    </button>
                  </div>
                  <pre className="m-0 max-h-48 overflow-y-auto whitespace-pre-wrap break-all px-3 py-2 font-mono text-xs leading-relaxed text-slate-100">
                    <code>{sanitizeCommandForDisplay(currentDraft)}</code>
                  </pre>
                </div>
              )}

              {/* Phase 2A §3.5: Real-Time Lightweight Line-Level Diff */}
              {editDiff && editDiff.hasChanges && (
                <div
                  data-testid="approval-dock-edit-diff"
                  data-fallback-simple={
                    editDiff.fallbackSimpleMode ? "true" : "false"
                  }
                  className="min-w-0 max-w-full overflow-hidden rounded-lg border border-amber-500/45 bg-slate-950 text-slate-100"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/95 px-2.5 py-1.5 text-[11px]">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="inline-flex items-center gap-1 font-semibold text-amber-300">
                        <GitCompareArrows className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                        <span>原命令 vs 修改后命令</span>
                      </span>
                      <span
                        data-testid="approval-dock-edit-diff-stats"
                        className="inline-flex items-center gap-1.5 font-mono text-[11px]"
                      >
                        <span className="text-rose-300">
                          -{editDiff.removedCount}
                        </span>
                        <span className="text-emerald-300">
                          +{editDiff.addedCount}
                        </span>
                      </span>
                      {editDiff.fallbackSimpleMode && (
                        <span
                          data-testid="approval-dock-edit-diff-fallback"
                          className="rounded bg-amber-500/20 px-1.5 py-0.5 text-[10px] font-medium text-amber-200"
                        >
                          摘要对比模式（&gt;200 行自动降级）
                        </span>
                      )}
                    </div>

                    <button
                      type="button"
                      onClick={() =>
                        onToggleEditDiffCollapsed(currentItem.approvalId)
                      }
                      data-testid="approval-dock-edit-diff-toggle"
                      className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium text-slate-300 hover:bg-slate-800 hover:text-white"
                    >
                      {isEditDiffCollapsed ? (
                        <>
                          <ChevronDown className="h-3 w-3" aria-hidden="true" />
                          <span>展开对比</span>
                        </>
                      ) : (
                        <>
                          <ChevronUp className="h-3 w-3" aria-hidden="true" />
                          <span>折叠对比</span>
                        </>
                      )}
                    </button>
                  </div>

                  {!isEditDiffCollapsed && (
                    <div
                      data-testid="approval-dock-edit-diff-body"
                      className="apis-terminal-scroll max-h-40 overflow-x-auto overflow-y-auto font-mono text-xs leading-relaxed"
                    >
                      {editDiff.hunks.map((hunk, idx) => {
                        if (hunk.type === "omitted") {
                          return (
                            <div
                              key={`omitted-${idx}`}
                              data-diff-hunk="omitted"
                              className="border-y border-slate-800/80 bg-slate-900/90 px-3 py-0.5 text-[11px] italic text-slate-400"
                            >
                              {hunk.text}
                            </div>
                          );
                        }
                        const isRemoved = hunk.type === "removed";
                        const isAdded = hunk.type === "added";
                        const prefix = isRemoved ? "-" : isAdded ? "+" : " ";
                        return (
                          <div
                            key={`${hunk.type}-${idx}`}
                            data-diff-hunk={hunk.type}
                            className={cn(
                              "flex min-w-max whitespace-pre px-2.5 py-0.5",
                              isRemoved && "bg-rose-500/20 text-rose-200",
                              isAdded && "bg-emerald-500/20 text-emerald-200",
                              !isRemoved && !isAdded && "text-slate-300"
                            )}
                          >
                            <span
                              className={cn(
                                "mr-2 inline-block w-3 shrink-0 select-none font-bold",
                                isRemoved && "text-rose-400",
                                isAdded && "text-emerald-400",
                                !isRemoved && !isAdded && "text-slate-500"
                              )}
                            >
                              {prefix}
                            </span>
                            <span>{hunk.text === "" ? " " : hunk.text}</span>
                          </div>
                        );
                      })}
                    </div>
                  )}
                </div>
              )}
            </div>
          ) : (
            <div className="min-w-0 max-w-full overflow-hidden rounded-lg border border-slate-700/80 bg-slate-950 text-slate-100">
              <div className="flex items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1 text-[11px] text-slate-300">
                <span className="inline-flex items-center gap-1.5 font-mono">
                  <Terminal
                    className="h-3.5 w-3.5 shrink-0 text-emerald-400"
                    aria-hidden="true"
                  />
                  <span>
                    {previewMeta.totalLines > 1
                      ? `待执行脚本 · 共 ${previewMeta.totalLines} 行`
                      : "待执行命令"}
                  </span>
                </span>
                {isWrappedExpandedView && (
                  <div className="flex items-center gap-2">
                    <span
                      data-testid="approval-dock-wrapped-indicator"
                      className="rounded bg-emerald-500/15 px-1.5 py-0.5 text-[10px] font-medium text-emerald-300"
                    >
                      已自动折行显示全部
                    </span>
                    <button
                      type="button"
                      onClick={() =>
                        onToggleExpandCommand(currentItem.approvalId, false)
                      }
                      data-testid="approval-dock-collapse-cmd-btn"
                      className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium text-blue-300 hover:bg-slate-800"
                    >
                      <ChevronUp className="h-3 w-3" aria-hidden="true" />
                      <span>收起预览</span>
                    </button>
                  </div>
                )}
              </div>

              {/* Monospace command container: horizontal scroll in preview, forced wrap + vertical scroll when expanded (SEC-01) */}
              <div
                data-testid="approval-dock-command-viewport"
                data-wrapped={isWrappedExpandedView ? "true" : "false"}
                className={cn(
                  "apis-terminal-scroll min-w-0 max-w-full px-3 py-2",
                  isWrappedExpandedView
                    ? "max-h-48 overflow-y-auto overflow-x-hidden"
                    : "overflow-x-auto"
                )}
              >
                <pre
                  data-testid="approval-dock-command-pre"
                  className={cn(
                    "m-0 font-mono text-xs leading-relaxed text-slate-100",
                    isWrappedExpandedView
                      ? "whitespace-pre-wrap break-all"
                      : "whitespace-pre"
                  )}
                >
                  <code>
                    {previewMeta.totalLines <= 1 && (
                      <span className="select-none text-emerald-400">$ </span>
                    )}
                    {displayedCommand}
                  </code>
                </pre>
              </div>

              {/* SEC-01: Mandatory High-Contrast Truncation Guard Strip */}
              {previewMeta.isTruncated && !isCommandExpanded && (
                <button
                  type="button"
                  onClick={() =>
                    onToggleExpandCommand(currentItem.approvalId, true)
                  }
                  data-testid="approval-dock-expand-full-cmd-btn"
                  data-truncation-reason={
                    previewMeta.truncationReason ?? undefined
                  }
                  className="flex min-h-[44px] w-full items-center justify-center gap-1.5 border-t border-amber-500/60 bg-amber-500/20 px-3 py-1.5 text-xs font-semibold text-amber-200 transition-colors hover:bg-amber-500/30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-amber-400 md:min-h-[34px]"
                >
                  <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-300" aria-hidden="true" />
                  <span>{truncationBannerText}</span>
                </button>
              )}
            </div>
          )}

          {/* L3 Mandatory Risk Confirmation Checkbox (web-frontend.md §4) */}
          {isL3 && (
            <label
              data-testid="approval-dock-l3-confirm-label"
              className="flex min-h-[44px] cursor-pointer items-center gap-2.5 rounded-lg border border-rose-500/55 bg-rose-500/15 px-3 py-2 text-xs font-medium text-rose-800 dark:text-rose-200"
            >
              <input
                type="checkbox"
                checked={isL3Confirmed}
                disabled={isSubmitting}
                onChange={(e) =>
                  onToggleL3Confirm(currentItem.approvalId, e.target.checked)
                }
                data-testid="approval-dock-l3-confirm-checkbox"
                className="h-4 w-4 shrink-0 rounded border-rose-500 accent-rose-600"
              />
              <span>
                我已确认 L3 红线风险，允许在{" "}
                <strong className="font-mono">[{currentItem.nodeName}]</strong>{" "}
                执行此高危命令
              </span>
            </label>
          )}

          {/* SEC-06: Plain-Text Inline Error Display (never dangerouslySetInnerHTML) */}
          {inlineError && (
            <div
              role="alert"
              aria-live="polite"
              data-testid="approval-dock-error"
              className="flex items-start gap-2 rounded-lg border border-rose-500/55 bg-rose-500/15 px-3 py-2 text-xs text-rose-700 dark:text-rose-200"
            >
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                {inlineError}
              </span>
            </div>
          )}
        </div>

        {/* Optional Reject Reason Drawer */}
        {renderRejectReasonPanel(isSubmitting)}

        {/* Dock Action Footer */}
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 pt-2">
          <div className="flex flex-1 flex-wrap items-center gap-1.5 sm:flex-initial">
            <button
              type="button"
              disabled={isSubmitting || rejectReasonOverLimit}
              aria-busy={isSubmitting ? "true" : undefined}
              onClick={() => onRejectClick(currentItem)}
              data-testid="approval-dock-reject-btn"
              className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg border border-border bg-background px-3.5 text-xs font-semibold text-foreground transition-colors hover:border-rose-500/60 hover:bg-rose-500/10 hover:text-rose-700 dark:hover:text-rose-300 disabled:cursor-not-allowed disabled:opacity-50 sm:flex-initial md:min-h-[36px]"
            >
              {isSubmitting ? (
                <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin" aria-hidden="true" />
              ) : (
                <X className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              )}
              <span>拒绝</span>
            </button>

            <button
              type="button"
              disabled={isSubmitting}
              onClick={onToggleRejectReason}
              data-testid="approval-dock-toggle-reject-reason-btn"
              aria-expanded={state.rejectReasonOpen}
              className={cn(
                "inline-flex min-h-[44px] items-center justify-center gap-1 whitespace-nowrap rounded-lg border px-2.5 text-xs font-medium transition-colors disabled:opacity-50 md:min-h-[36px]",
                state.rejectReasonOpen
                  ? "border-amber-500/60 bg-amber-500/15 text-amber-900 dark:text-amber-200"
                  : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
              )}
            >
              <MessageSquarePlus className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>
                {state.rejectReasonOpen ? "收起拒绝原因" : "+ 附带拒绝原因"}
              </span>
            </button>
          </div>

          <div className="flex flex-1 flex-wrap items-center justify-end gap-2 sm:flex-initial">
            {currentItem.editable && !isEditing && (
              <button
                type="button"
                disabled={isSubmitting}
                onClick={() => onStartEdit(currentItem)}
                data-testid="approval-dock-edit-btn"
                className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg border border-border bg-background px-3.5 text-xs font-semibold text-foreground transition-colors hover:border-amber-500/60 hover:bg-amber-500/10 disabled:cursor-not-allowed disabled:opacity-50 sm:flex-initial md:min-h-[36px]"
              >
                <Edit3 className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>修改命令</span>
              </button>
            )}

            {isEditing ? (
              <button
                type="button"
                disabled={!approveGuard.canApprove}
                aria-busy={isSubmitting ? "true" : undefined}
                onClick={() => onApproveModifiedClick(currentItem)}
                title={
                  approveGuard.blockedByTruncation
                    ? "请先点击展开完整审阅草稿命令后再批准执行"
                    : approveGuard.blockedByL3Confirm
                      ? "请先勾选 L3 风险确认复选框"
                      : undefined
                }
                data-testid="approval-dock-approve-modified-btn"
                className={cn(
                  "inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-4 text-xs font-semibold text-white shadow-sm transition-colors disabled:cursor-not-allowed disabled:opacity-45 sm:flex-initial md:min-h-[36px]",
                  isL3
                    ? "bg-rose-600 hover:bg-rose-500"
                    : "bg-blue-600 hover:bg-blue-500"
                )}
              >
                {isSubmitting ? (
                  <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin" aria-hidden="true" />
                ) : (
                  <Check className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                )}
                <span>修改并批准</span>
              </button>
            ) : (
              <button
                type="button"
                disabled={!approveGuard.canApprove}
                aria-busy={isSubmitting ? "true" : undefined}
                onClick={() => onApproveClick(currentItem)}
                title={
                  approveGuard.blockedByTruncation
                    ? "请先点击展开完整命令，审查后再批准执行"
                    : approveGuard.blockedByL3Confirm
                      ? "请先勾选 L3 风险确认复选框"
                      : undefined
                }
                data-testid="approval-dock-approve-btn"
                className={cn(
                  "inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-4 text-xs font-semibold text-white shadow-sm transition-colors disabled:cursor-not-allowed disabled:opacity-45 sm:flex-initial md:min-h-[36px]",
                  isL3
                    ? "bg-rose-600 hover:bg-rose-500"
                    : "bg-emerald-600 hover:bg-emerald-500"
                )}
              >
                {isSubmitting ? (
                  <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin" aria-hidden="true" />
                ) : (
                  <Check className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                )}
                <span>
                  {approveGuard.blockedByTruncation
                    ? "请先展开完整命令"
                    : "批准执行"}
                </span>
              </button>
            )}
          </div>
        </div>
      </div>
    </section>
  );
};

/**
 * Stateful Approval Dock anchored directly above `<ChatComposer />` inside the
 * Workbench center Flex column (never `position: fixed` or `position: absolute`).
 */
export const ApprovalDock: React.FC<ApprovalDockProps> = ({
  activeSessionId,
  items,
  submittingIds,
  externalFocusRequest = null,
  serverClockOffsetMs = 0,
  isAutoModeActive = true,
  reviewingApprovalsByKey,
  onJumpToAnchor,
  onApprove,
  onApproveModified,
  onReject,
  onBatchApprove,
  onBatchReject,
  onHeightChange,
  onSelectedChange,
  onConcurrentResolved,
}) => {
  const [state, setState] = useState<ApprovalDockLocalState>(() =>
    createInitialApprovalDockState(activeSessionId, items)
  );
  const [localSubmittingIds, setLocalSubmittingIds] = useState<Set<string>>(
    () => new Set()
  );
  const [batchProgress, setBatchProgress] =
    useState<BatchSubmitProgress | null>(null);
  const inFlightIdsRef = useRef<Set<string>>(new Set());
  const selfResolvedIdsRef = useRef<Set<string>>(new Set());
  const selfResolvedTimersRef = useRef<
    Map<string, ReturnType<typeof setTimeout>>
  >(new Map());
  const [focusPulse, setFocusPulse] = useState(false);
  const focusPulseTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const lastPulseNonceRef = useRef<number | null>(null);
  const containerRef = useRef<HTMLElement>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const onConcurrentResolvedRef = useRef(onConcurrentResolved);
  onConcurrentResolvedRef.current = onConcurrentResolved;
  const onSelectedChangeRef = useRef(onSelectedChange);
  onSelectedChangeRef.current = onSelectedChange;
  const onHeightChangeRef = useRef(onHeightChange);
  onHeightChangeRef.current = onHeightChange;

  const clearAllSelfResolved = useCallback(() => {
    for (const timer of selfResolvedTimersRef.current.values()) {
      clearTimeout(timer);
    }
    selfResolvedTimersRef.current.clear();
    selfResolvedIdsRef.current.clear();
  }, []);

  const markSelfResolved = useCallback((approvalId: string) => {
    selfResolvedIdsRef.current.add(approvalId);
    const prevTimer = selfResolvedTimersRef.current.get(approvalId);
    if (prevTimer) {
      clearTimeout(prevTimer);
    }
    const timer = setTimeout(() => {
      selfResolvedIdsRef.current.delete(approvalId);
      selfResolvedTimersRef.current.delete(approvalId);
    }, SELF_RESOLVED_TTL_MS);
    selfResolvedTimersRef.current.set(approvalId, timer);
  }, []);

  useEffect(() => {
    clearAllSelfResolved();
    setBatchProgress(null);
  }, [activeSessionId, clearAllSelfResolved]);

  useEffect(() => {
    return () => {
      clearAllSelfResolved();
    };
  }, [clearAllSelfResolved]);

  const mergedSubmittingIds = useMemo(() => {
    const merged = new Set<string>(submittingIds);
    for (const id of localSubmittingIds) {
      merged.add(id);
    }
    return merged;
  }, [submittingIds, localSubmittingIds]);

  // Synchronously reconcile view state during render so session switches and
  // SSOT removals take effect immediately with zero single-frame stale flicker.
  const reconciled = useMemo(
    () =>
      reconcileApprovalDockState(state, {
        activeSessionId,
        items,
        externalFocusRequest,
        submittingIds: mergedSubmittingIds,
      }),
    [state, activeSessionId, items, externalFocusRequest, mergedSubmittingIds]
  );
  const effectiveState = reconciled.nextState;

  // Persist reconciled state and emit concurrent-resolution toast ONLY when
  // the vanished approvalId was neither in-flight nor recently self-resolved.
  useEffect(() => {
    if (reconciled.nextState !== state) {
      setState(reconciled.nextState);
    }
    const concurrentId =
      reconciled.concurrentEditedRemovedId ?? reconciled.concurrentRemovedId;
    if (
      concurrentId &&
      !isSelfHandledApprovalId(concurrentId, {
        inFlightIds: inFlightIdsRef.current,
        submittingIds,
        selfResolvedIds: selfResolvedIdsRef.current,
      })
    ) {
      onConcurrentResolvedRef.current?.(concurrentId);
    }
  }, [reconciled, state, submittingIds]);

  // Brief focus border pulse when jumped from an InlineApprovalAnchor.
  useEffect(() => {
    if (
      !externalFocusRequest ||
      externalFocusRequest.nonce === lastPulseNonceRef.current
    ) {
      return;
    }
    if (!items.some((i) => i.approvalId === externalFocusRequest.approvalId)) {
      return;
    }
    lastPulseNonceRef.current = externalFocusRequest.nonce;
    setFocusPulse(true);
    if (focusPulseTimerRef.current) {
      clearTimeout(focusPulseTimerRef.current);
    }
    focusPulseTimerRef.current = setTimeout(() => {
      setFocusPulse(false);
      focusPulseTimerRef.current = null;
    }, 1200);
  }, [externalFocusRequest, items]);

  useEffect(() => {
    return () => {
      if (focusPulseTimerRef.current) {
        clearTimeout(focusPulseTimerRef.current);
      }
    };
  }, []);

  // Notify parent of current active selected approvalId (for InlineApprovalAnchor).
  const effectiveSelectedId = useMemo(() => {
    if (items.length === 0) return null;
    if (
      effectiveState.selectedApprovalId &&
      items.some((i) => i.approvalId === effectiveState.selectedApprovalId)
    ) {
      return effectiveState.selectedApprovalId;
    }
    return items[0].approvalId;
  }, [items, effectiveState.selectedApprovalId]);

  useEffect(() => {
    onSelectedChangeRef.current?.(effectiveSelectedId);
  }, [effectiveSelectedId]);

  // Tick 1s timer only when at least one pending item carries an expiresAtMs.
  const hasAnyCountdown = useMemo(
    () =>
      items.some(
        (i) => typeof i.expiresAtMs === "number" && Number.isFinite(i.expiresAtMs)
      ),
    [items]
  );

  useEffect(() => {
    if (!hasAnyCountdown) return undefined;
    setNowMs(Date.now());
    const timer = setInterval(() => {
      setNowMs(Date.now());
    }, 1000);
    return () => clearInterval(timer);
  }, [hasAnyCountdown]);

  // Observe dock height changes so parent scroll container keeps bottom-anchored
  // ONLY when user was already reading at the bottom (<= 48px).
  const effectiveDockReviewingMap = resolveEffectiveReviewingApprovals(
    reviewingApprovalsByKey,
    isAutoModeActive
  );
  const reviewingCount = Object.keys(effectiveDockReviewingMap).length;
  useEffect(() => {
    if (items.length === 0 && reviewingCount === 0) {
      onHeightChangeRef.current?.(0);
      return undefined;
    }
    const el = containerRef.current;
    if (!el) return undefined;

    const notify = () => {
      const h = Math.round(el.getBoundingClientRect().height);
      onHeightChangeRef.current?.(h);
    };

    notify();
    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(notify);
      observer.observe(el);
    }

    return () => {
      observer?.disconnect();
    };
  }, [items.length, reviewingCount, effectiveState.isCollapsed]);

  const setItemError = useCallback((approvalId: string, errorMessage: string) => {
    setState((prev) => ({
      ...prev,
      errorByApprovalId: {
        ...prev.errorByApprovalId,
        [approvalId]: errorMessage,
      },
    }));
  }, []);

  const clearItemError = useCallback((approvalId: string) => {
    setState((prev) => {
      if (!(approvalId in prev.errorByApprovalId)) return prev;
      const nextErrors = { ...prev.errorByApprovalId };
      delete nextErrors[approvalId];
      return { ...prev, errorByApprovalId: nextErrors };
    });
  }, []);

  const acquireSubmitLock = useCallback(
    (approvalId: string): boolean => {
      if (
        submittingIds.has(approvalId) ||
        inFlightIdsRef.current.has(approvalId)
      ) {
        return false;
      }
      inFlightIdsRef.current.add(approvalId);
      setLocalSubmittingIds(new Set(inFlightIdsRef.current));
      return true;
    },
    [submittingIds]
  );

  const releaseSubmitLock = useCallback((approvalId: string) => {
    if (!inFlightIdsRef.current.has(approvalId)) return;
    inFlightIdsRef.current.delete(approvalId);
    setLocalSubmittingIds(new Set(inFlightIdsRef.current));
  }, []);

  const handleSelectApprovalId = useCallback((approvalId: string) => {
    setState((prev) => ({
      ...prev,
      selectedApprovalId: approvalId,
      editingApprovalId:
        prev.editingApprovalId && prev.editingApprovalId !== approvalId
          ? null
          : prev.editingApprovalId,
    }));
  }, []);

  const handleSetCollapsed = useCallback((collapsed: boolean) => {
    setState((prev) => ({
      ...prev,
      isCollapsed: collapsed,
    }));
  }, []);

  const handleSetViewMode = useCallback((mode: ApprovalDockViewMode) => {
    setState((prev) => ({
      ...prev,
      userPreferredViewMode: mode,
      returnViewModeAfterEdit: null,
      editingApprovalId: mode === "batch" ? null : prev.editingApprovalId,
    }));
  }, []);

  const handleStartEdit = useCallback((item: PendingApprovalItem) => {
    if (!item.editable) return;
    setState((prev) => ({
      ...prev,
      editingApprovalId: item.approvalId,
      draftByApprovalId:
        item.approvalId in prev.draftByApprovalId
          ? prev.draftByApprovalId
          : { ...prev.draftByApprovalId, [item.approvalId]: item.command },
    }));
  }, []);

  const handleEditFromBatch = useCallback((item: PendingApprovalItem) => {
    if (!item.editable) return;
    setState((prev) => ({
      ...prev,
      selectedApprovalId: item.approvalId,
      userPreferredViewMode: "single",
      returnViewModeAfterEdit: "batch",
      editingApprovalId: item.approvalId,
      draftByApprovalId:
        item.approvalId in prev.draftByApprovalId
          ? prev.draftByApprovalId
          : { ...prev.draftByApprovalId, [item.approvalId]: item.command },
    }));
  }, []);

  const handleOpenSingleForItem = useCallback((approvalId: string) => {
    setState((prev) => ({
      ...prev,
      selectedApprovalId: approvalId,
      userPreferredViewMode: "single",
      returnViewModeAfterEdit: null,
      editingApprovalId: null,
    }));
  }, []);

  const handleCancelEdit = useCallback(() => {
    setState((prev) => {
      const targetId = prev.editingApprovalId;
      const nextErrors = { ...prev.errorByApprovalId };
      if (targetId) {
        delete nextErrors[targetId];
      }
      return {
        ...prev,
        editingApprovalId: null,
        errorByApprovalId: nextErrors,
        userPreferredViewMode:
          prev.returnViewModeAfterEdit ?? prev.userPreferredViewMode,
        returnViewModeAfterEdit: null,
      };
    });
  }, []);

  const handleChangeDraft = useCallback(
    (approvalId: string, nextDraft: string) => {
      setState((prev) =>
        applyApprovalDraftChange(prev, approvalId, nextDraft)
      );
    },
    []
  );

  const handleToggleExpandCommand = useCallback(
    (approvalId: string, expanded: boolean) => {
      setState((prev) => {
        const nextExpanded = {
          ...prev.expandedCommandIds,
          [approvalId]: expanded,
        };
        const nextBatchSelectedIds = expanded
          ? prev.batchSelectedIds
          : prev.batchSelectedIds.filter((id) => id !== approvalId);
        return {
          ...prev,
          expandedCommandIds: nextExpanded,
          batchSelectedIds: nextBatchSelectedIds,
        };
      });
    },
    []
  );

  const handleToggleExpandCommands = useCallback(
    (approvalIds: ReadonlyArray<string>, expanded: boolean) => {
      if (approvalIds.length === 0) return;
      const idSet = new Set(approvalIds);
      setState((prev) => {
        const nextExpanded = { ...prev.expandedCommandIds };
        for (const id of approvalIds) {
          nextExpanded[id] = expanded;
        }
        const nextBatchSelectedIds = expanded
          ? prev.batchSelectedIds
          : prev.batchSelectedIds.filter((id) => !idSet.has(id));
        return {
          ...prev,
          expandedCommandIds: nextExpanded,
          batchSelectedIds: nextBatchSelectedIds,
        };
      });
    },
    []
  );

  const handleToggleL3Confirm = useCallback(
    (approvalId: string, confirmed: boolean) => {
      setState((prev) => ({
        ...prev,
        l3ConfirmedIds: {
          ...prev.l3ConfirmedIds,
          [approvalId]: confirmed,
        },
      }));
    },
    []
  );

  const handleToggleSelectBatchItem = useCallback(
    (approvalId: string, selected: boolean) => {
      const target = items.find((i) => i.approvalId === approvalId);
      if (!target) return;
      if (selected) {
        const eligibility = evaluateBatchApproveEligibility(
          target,
          activeSessionId,
          effectiveState.expandedCommandIds,
          mergedSubmittingIds
        );
        if (!eligibility.eligible) return;
      }
      setState((prev) => {
        const next = new Set(prev.batchSelectedIds);
        if (selected) {
          next.add(approvalId);
        } else {
          next.delete(approvalId);
        }
        return {
          ...prev,
          batchSelectedIds: Array.from(next),
        };
      });
    },
    [
      activeSessionId,
      effectiveState.expandedCommandIds,
      items,
      mergedSubmittingIds,
    ]
  );

  const handleToggleSelectBatchGroup = useCallback(
    (group: ApprovalBatchGroup, selected: boolean) => {
      setState((prev) => {
        const next = new Set(prev.batchSelectedIds);
        for (const item of group.items) {
          if (selected) {
            const elig = evaluateBatchApproveEligibility(
              item,
              activeSessionId,
              prev.expandedCommandIds,
              mergedSubmittingIds
            );
            if (elig.eligible) {
              next.add(item.approvalId);
            }
          } else {
            next.delete(item.approvalId);
          }
        }
        return {
          ...prev,
          batchSelectedIds: Array.from(next),
        };
      });
    },
    [activeSessionId, mergedSubmittingIds]
  );

  const handleSelectAllEligibleL2 = useCallback(() => {
    setState((prev) => {
      const next = new Set<string>(prev.batchSelectedIds);
      for (const item of items) {
        const elig = evaluateBatchApproveEligibility(
          item,
          activeSessionId,
          prev.expandedCommandIds,
          mergedSubmittingIds
        );
        if (elig.eligible) {
          next.add(item.approvalId);
        }
      }
      return {
        ...prev,
        batchSelectedIds: Array.from(next),
      };
    });
  }, [activeSessionId, items, mergedSubmittingIds]);

  const handleClearBatchSelection = useCallback(() => {
    setState((prev) =>
      prev.batchSelectedIds.length === 0
        ? prev
        : { ...prev, batchSelectedIds: [] }
    );
  }, []);

  const handleToggleRejectReason = useCallback(() => {
    setState((prev) => ({
      ...prev,
      rejectReasonOpen: !prev.rejectReasonOpen,
      rejectReasonError: null,
    }));
  }, []);

  const handleChangeRejectReason = useCallback((nextReason: string) => {
    setState((prev) => ({
      ...prev,
      rejectReasonDraft: nextReason,
      rejectReasonError: null,
    }));
  }, []);

  const handlePickRejectQuickTag = useCallback((tag: string) => {
    setState((prev) => ({
      ...prev,
      rejectReasonDraft: tag,
      rejectReasonError: null,
    }));
  }, []);

  const handleToggleEditDiffCollapsed = useCallback((approvalId: string) => {
    setState((prev) => ({
      ...prev,
      diffCollapsedByApprovalId: {
        ...prev.diffCollapsedByApprovalId,
        [approvalId]: !prev.diffCollapsedByApprovalId[approvalId],
      },
    }));
  }, []);

  const handleDismissBatchSummary = useCallback(() => {
    setState((prev) => ({ ...prev, batchSummaryBanner: null }));
  }, []);

  const handleApproveClick = useCallback(
    (item: PendingApprovalItem) => {
      // SEC-02: Strict cross-session guard before submission
      if (!isApprovalBoundToSession(item, activeSessionId)) {
        console.warn(
          "[ApprovalDock] Blocked cross-session approve attempt:",
          item.approvalId,
          item.sessionId,
          "active:",
          activeSessionId
        );
        return;
      }

      // SEC-01 + L3 guard re-check
      const previewMeta = buildCommandPreviewMeta(item.command);
      const isExpanded = Boolean(
        effectiveState.expandedCommandIds[item.approvalId]
      );
      const isL3Confirmed = Boolean(
        effectiveState.l3ConfirmedIds[item.approvalId]
      );
      const guard = evaluateApproveGuard({
        item,
        activeSessionId,
        isTruncated: previewMeta.isTruncated,
        isCommandExpanded: isExpanded,
        isEditing: false,
        isSubmitting:
          submittingIds.has(item.approvalId) ||
          inFlightIdsRef.current.has(item.approvalId),
        isL3Confirmed,
      });
      if (!guard.canApprove) return;

      // SEC-03: Concurrency mutex lock
      if (!acquireSubmitLock(item.approvalId)) return;
      clearItemError(item.approvalId);

      void (async () => {
        try {
          const res = await onApprove(item);
          if (!res.ok) {
            setItemError(
              item.approvalId,
              res.errorMessage || "批准命令失败，请稍后重试"
            );
          } else {
            markSelfResolved(item.approvalId);
          }
        } catch (err) {
          setItemError(
            item.approvalId,
            err instanceof Error ? err.message : "批准命令失败，请稍后重试"
          );
        } finally {
          releaseSubmitLock(item.approvalId);
        }
      })();
    },
    [
      acquireSubmitLock,
      activeSessionId,
      clearItemError,
      markSelfResolved,
      onApprove,
      releaseSubmitLock,
      setItemError,
      effectiveState.expandedCommandIds,
      effectiveState.l3ConfirmedIds,
      submittingIds,
    ]
  );

  const handleApproveModifiedClick = useCallback(
    (item: PendingApprovalItem) => {
      if (!item.editable) return;

      // SEC-02: Strict cross-session guard
      if (!isApprovalBoundToSession(item, activeSessionId)) {
        console.warn(
          "[ApprovalDock] Blocked cross-session modified approve attempt:",
          item.approvalId,
          item.sessionId,
          "active:",
          activeSessionId
        );
        return;
      }

      // L3 confirmation check
      if (
        item.riskLevel === "L3" &&
        !effectiveState.l3ConfirmedIds[item.approvalId]
      ) {
        return;
      }

      // SEC-06: Validate modified draft non-empty
      const draft =
        effectiveState.draftByApprovalId[item.approvalId] ?? item.command;
      const validation = validateModifiedCommandDraft(draft);
      if (!validation.valid) {
        setItemError(
          item.approvalId,
          validation.errorMessage || "命令内容不能为空"
        );
        return;
      }

      // M-07 / H-04: Enforce SEC-01 expand review gate on edited draft before submit
      const draftMeta = buildCommandPreviewMeta(draft);
      if (
        draftMeta.isTruncated &&
        !effectiveState.expandedCommandIds[item.approvalId]
      ) {
        return;
      }

      // SEC-03: Concurrency mutex lock
      if (!acquireSubmitLock(item.approvalId)) return;
      clearItemError(item.approvalId);

      void (async () => {
        try {
          const res = await onApproveModified(item, draft);
          if (!res.ok) {
            setItemError(
              item.approvalId,
              res.errorMessage || "提交修改后的命令失败，请检查后重试"
            );
          } else {
            markSelfResolved(item.approvalId);
            setState((prev) => {
              const nextDrafts = { ...prev.draftByApprovalId };
              delete nextDrafts[item.approvalId];
              return {
                ...prev,
                editingApprovalId:
                  prev.editingApprovalId === item.approvalId
                    ? null
                    : prev.editingApprovalId,
                userPreferredViewMode:
                  prev.returnViewModeAfterEdit ?? prev.userPreferredViewMode,
                returnViewModeAfterEdit: null,
                draftByApprovalId: nextDrafts,
              };
            });
          }
        } catch (err) {
          setItemError(
            item.approvalId,
            err instanceof Error
              ? err.message
              : "提交修改后的命令失败，请检查后重试"
          );
        } finally {
          releaseSubmitLock(item.approvalId);
        }
      })();
    },
    [
      acquireSubmitLock,
      activeSessionId,
      clearItemError,
      markSelfResolved,
      onApproveModified,
      releaseSubmitLock,
      setItemError,
      effectiveState.draftByApprovalId,
      effectiveState.expandedCommandIds,
      effectiveState.l3ConfirmedIds,
    ]
  );

  const handleRejectClick = useCallback(
    (item: PendingApprovalItem) => {
      // SEC-02: Strict cross-session guard
      if (!isApprovalBoundToSession(item, activeSessionId)) {
        console.warn(
          "[ApprovalDock] Blocked cross-session reject attempt:",
          item.approvalId,
          item.sessionId,
          "active:",
          activeSessionId
        );
        return;
      }

      // SEC-08: Validate optional reject reason (only when panel is open or draft non-empty)
      const rawReason = effectiveState.rejectReasonOpen
        ? effectiveState.rejectReasonDraft
        : "";
      const reasonValidation = validateRejectReason(rawReason);
      if (!reasonValidation.valid) {
        setState((prev) => ({
          ...prev,
          rejectReasonError:
            reasonValidation.errorMessage || "拒绝原因超过字数上限",
        }));
        return;
      }

      // SEC-03: Concurrency mutex lock
      if (!acquireSubmitLock(item.approvalId)) return;
      clearItemError(item.approvalId);

      void (async () => {
        try {
          const res = await onReject(item, reasonValidation.normalized);
          if (!res.ok) {
            setItemError(
              item.approvalId,
              res.errorMessage || "拒绝命令失败，请稍后重试"
            );
          } else {
            markSelfResolved(item.approvalId);
            setState((prev) => ({
              ...prev,
              rejectReasonOpen: false,
              rejectReasonDraft: "",
              rejectReasonError: null,
            }));
          }
        } catch (err) {
          setItemError(
            item.approvalId,
            err instanceof Error ? err.message : "拒绝命令失败，请稍后重试"
          );
        } finally {
          releaseSubmitLock(item.approvalId);
        }
      })();
    },
    [
      acquireSubmitLock,
      activeSessionId,
      clearItemError,
      effectiveState.rejectReasonDraft,
      effectiveState.rejectReasonOpen,
      markSelfResolved,
      onReject,
      releaseSubmitLock,
      setItemError,
    ]
  );

  const handleBatchApproveClick = useCallback(() => {
    if (batchProgress !== null) return;

    // SEC-07: Freeze target snapshot at click instant
    const selectedSet = reconcileBatchSelection(
      new Set(effectiveState.batchSelectedIds),
      items,
      activeSessionId,
      effectiveState.expandedCommandIds,
      mergedSubmittingIds
    );
    const snapshot = items.filter((item) => selectedSet.has(item.approvalId));
    if (snapshot.length === 0) return;

    // Synchronously lock ALL items in snapshot (SEC-03)
    const lockedIds: string[] = [];
    for (const item of snapshot) {
      if (
        !submittingIds.has(item.approvalId) &&
        !inFlightIdsRef.current.has(item.approvalId)
      ) {
        inFlightIdsRef.current.add(item.approvalId);
        lockedIds.push(item.approvalId);
      }
    }
    if (lockedIds.length === 0) return;
    setLocalSubmittingIds(new Set(inFlightIdsRef.current));

    const targetSnapshot = snapshot.filter((i) =>
      lockedIds.includes(i.approvalId)
    );
    const expandedSnapshot = { ...effectiveState.expandedCommandIds };

    setState((prev) => {
      const nextErrors = { ...prev.errorByApprovalId };
      for (const id of lockedIds) {
        delete nextErrors[id];
      }
      return {
        ...prev,
        errorByApprovalId: nextErrors,
        batchSummaryBanner: null,
      };
    });

    const initialProgress: BatchSubmitProgress = {
      action: "approve",
      total: targetSnapshot.length,
      completed: 0,
      succeededIds: [],
      failedById: {},
    };
    setBatchProgress(initialProgress);

    const handleProgress = (progress: BatchSubmitProgress) => {
      for (const id of progress.succeededIds) {
        markSelfResolved(id);
      }
      setBatchProgress(progress);
    };

    void (async () => {
      try {
        const result = onBatchApprove
          ? await onBatchApprove(targetSnapshot, {
              expandedCommandIds: expandedSnapshot,
              onProgress: handleProgress,
            })
          : await runBatchWithConcurrency(
              targetSnapshot,
              "approve",
              (item) => onApprove(item),
              {
                concurrency: BATCH_CONCURRENCY,
                onProgress: handleProgress,
              }
            );

        for (const id of result.succeededIds) {
          markSelfResolved(id);
        }

        const failedEntries = Object.entries(result.failedById);
        const succeededCount = result.succeededIds.length;
        const failedCount = failedEntries.length;

        setState((prev) => {
          const nextErrors = { ...prev.errorByApprovalId };
          for (const [id, msg] of failedEntries) {
            nextErrors[id] = msg;
          }
          const succeededSet = new Set(result.succeededIds);
          const nextSelected = prev.batchSelectedIds.filter(
            (id) => !succeededSet.has(id)
          );
          let banner = prev.batchSummaryBanner;
          if (failedCount > 0 && succeededCount > 0) {
            banner = {
              tone: "warning",
              message: `已批准 ${succeededCount} 条，${failedCount} 条失败，请查看下方红色错误明细`,
            };
          } else if (failedCount > 0) {
            banner = {
              tone: "error",
              message: `批量批准失败（${failedCount} 条），请查看下方错误明细后重试`,
            };
          } else {
            banner = null;
          }
          return {
            ...prev,
            errorByApprovalId: nextErrors,
            batchSelectedIds: nextSelected,
            batchSummaryBanner: banner,
          };
        });
      } finally {
        for (const id of lockedIds) {
          inFlightIdsRef.current.delete(id);
        }
        setLocalSubmittingIds(new Set(inFlightIdsRef.current));
        setBatchProgress(null);
      }
    })();
  }, [
    activeSessionId,
    batchProgress,
    effectiveState.batchSelectedIds,
    effectiveState.expandedCommandIds,
    items,
    markSelfResolved,
    mergedSubmittingIds,
    onApprove,
    onBatchApprove,
    submittingIds,
  ]);

  const handleBatchRejectClick = useCallback(() => {
    if (batchProgress !== null) return;

    // SEC-08: Validate optional reject reason before locking
    const rawReason = effectiveState.rejectReasonOpen
      ? effectiveState.rejectReasonDraft
      : "";
    const reasonValidation = validateRejectReason(rawReason);
    if (!reasonValidation.valid) {
      setState((prev) => ({
        ...prev,
        rejectReasonError:
          reasonValidation.errorMessage || "拒绝原因超过字数上限",
      }));
      return;
    }

    // SEC-07: Freeze target snapshot at click instant
    const selectedSet = reconcileBatchSelection(
      new Set(effectiveState.batchSelectedIds),
      items,
      activeSessionId,
      effectiveState.expandedCommandIds,
      mergedSubmittingIds
    );
    const snapshot = items.filter((item) => selectedSet.has(item.approvalId));
    if (snapshot.length === 0) return;

    const lockedIds: string[] = [];
    for (const item of snapshot) {
      if (
        !submittingIds.has(item.approvalId) &&
        !inFlightIdsRef.current.has(item.approvalId)
      ) {
        inFlightIdsRef.current.add(item.approvalId);
        lockedIds.push(item.approvalId);
      }
    }
    if (lockedIds.length === 0) return;
    setLocalSubmittingIds(new Set(inFlightIdsRef.current));

    const targetSnapshot = snapshot.filter((i) =>
      lockedIds.includes(i.approvalId)
    );

    setState((prev) => {
      const nextErrors = { ...prev.errorByApprovalId };
      for (const id of lockedIds) {
        delete nextErrors[id];
      }
      return {
        ...prev,
        errorByApprovalId: nextErrors,
        rejectReasonError: null,
        batchSummaryBanner: null,
      };
    });

    const initialProgress: BatchSubmitProgress = {
      action: "reject",
      total: targetSnapshot.length,
      completed: 0,
      succeededIds: [],
      failedById: {},
    };
    setBatchProgress(initialProgress);

    const handleProgress = (progress: BatchSubmitProgress) => {
      for (const id of progress.succeededIds) {
        markSelfResolved(id);
      }
      setBatchProgress(progress);
    };

    void (async () => {
      try {
        const result = onBatchReject
          ? await onBatchReject(targetSnapshot, reasonValidation.normalized, {
              onProgress: handleProgress,
            })
          : await runBatchWithConcurrency(
              targetSnapshot,
              "reject",
              (item) => onReject(item, reasonValidation.normalized),
              {
                concurrency: BATCH_CONCURRENCY,
                onProgress: handleProgress,
              }
            );

        for (const id of result.succeededIds) {
          markSelfResolved(id);
        }

        const failedEntries = Object.entries(result.failedById);
        const succeededCount = result.succeededIds.length;
        const failedCount = failedEntries.length;

        setState((prev) => {
          const nextErrors = { ...prev.errorByApprovalId };
          for (const [id, msg] of failedEntries) {
            nextErrors[id] = msg;
          }
          const succeededSet = new Set(result.succeededIds);
          const nextSelected = prev.batchSelectedIds.filter(
            (id) => !succeededSet.has(id)
          );
          let banner = prev.batchSummaryBanner;
          if (failedCount > 0 && succeededCount > 0) {
            banner = {
              tone: "warning",
              message: `已拒绝 ${succeededCount} 条，${failedCount} 条失败，请查看下方错误明细`,
            };
          } else if (failedCount > 0) {
            banner = {
              tone: "error",
              message: `批量拒绝失败（${failedCount} 条），已保留拒绝原因便于重试`,
            };
          } else {
            banner = null;
          }
          return {
            ...prev,
            errorByApprovalId: nextErrors,
            batchSelectedIds: nextSelected,
            batchSummaryBanner: banner,
            // SEC-06: clear reject reason only when whole batch succeeded; preserve on failure
            rejectReasonOpen: failedCount > 0 ? prev.rejectReasonOpen : false,
            rejectReasonDraft: failedCount > 0 ? prev.rejectReasonDraft : "",
            rejectReasonError: null,
          };
        });
      } finally {
        for (const id of lockedIds) {
          inFlightIdsRef.current.delete(id);
        }
        setLocalSubmittingIds(new Set(inFlightIdsRef.current));
        setBatchProgress(null);
      }
    })();
  }, [
    activeSessionId,
    batchProgress,
    effectiveState.batchSelectedIds,
    effectiveState.expandedCommandIds,
    effectiveState.rejectReasonDraft,
    effectiveState.rejectReasonOpen,
    items,
    markSelfResolved,
    mergedSubmittingIds,
    onBatchReject,
    onReject,
    submittingIds,
  ]);

  // SEC-04: Never bind bare Enter/Space to approve, batch approve, or reject;
  // Escape closes reject-reason panel or exits inline editing.
  const handleDockKeyDown = useCallback(
    (e: { key: string; preventDefault?: () => void }) => {
      const action = resolveDockKeyboardAction({
        key: e.key,
        isEditing: Boolean(effectiveState.editingApprovalId),
        isRejectReasonOpen: effectiveState.rejectReasonOpen,
      });
      if (action === "close_reject_reason") {
        e.preventDefault?.();
        handleToggleRejectReason();
      } else if (action === "exit_edit") {
        e.preventDefault?.();
        handleCancelEdit();
      }
    },
    [
      effectiveState.editingApprovalId,
      effectiveState.rejectReasonOpen,
      handleCancelEdit,
      handleToggleRejectReason,
    ]
  );

  return (
    <ApprovalDockView
      activeSessionId={activeSessionId}
      items={items}
      state={effectiveState}
      submittingIds={submittingIds}
      localSubmittingIds={localSubmittingIds}
      batchProgress={batchProgress}
      nowMs={nowMs}
      serverClockOffsetMs={serverClockOffsetMs}
      isAutoModeActive={isAutoModeActive}
      reviewingApprovalsByKey={effectiveDockReviewingMap}
      focusPulse={focusPulse}
      containerRef={containerRef}
      onSelectApprovalId={handleSelectApprovalId}
      onSetCollapsed={handleSetCollapsed}
      onSetViewMode={handleSetViewMode}
      onStartEdit={handleStartEdit}
      onEditFromBatch={handleEditFromBatch}
      onOpenSingleForItem={handleOpenSingleForItem}
      onCancelEdit={handleCancelEdit}
      onChangeDraft={handleChangeDraft}
      onToggleExpandCommand={handleToggleExpandCommand}
      onToggleExpandCommands={handleToggleExpandCommands}
      onToggleL3Confirm={handleToggleL3Confirm}
      onToggleSelectBatchItem={handleToggleSelectBatchItem}
      onToggleSelectBatchGroup={handleToggleSelectBatchGroup}
      onSelectAllEligibleL2={handleSelectAllEligibleL2}
      onClearBatchSelection={handleClearBatchSelection}
      onToggleRejectReason={handleToggleRejectReason}
      onChangeRejectReason={handleChangeRejectReason}
      onPickRejectQuickTag={handlePickRejectQuickTag}
      onToggleEditDiffCollapsed={handleToggleEditDiffCollapsed}
      onDismissBatchSummary={handleDismissBatchSummary}
      onJumpToAnchor={onJumpToAnchor}
      onApproveClick={handleApproveClick}
      onApproveModifiedClick={handleApproveModifiedClick}
      onRejectClick={handleRejectClick}
      onBatchApproveClick={handleBatchApproveClick}
      onBatchRejectClick={handleBatchRejectClick}
      onDockKeyDown={handleDockKeyDown}
    />
  );
};
