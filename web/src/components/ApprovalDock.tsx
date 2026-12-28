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
  Loader2,
  ShieldAlert,
  Terminal,
  X,
} from "lucide-react";
import { getNodeColorCapsule, type NodeAvailability } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  applyApprovalDraftChange,
  buildCommandPreviewMeta,
  createInitialApprovalDockState,
  evaluateApproveGuard,
  findEarliestExpiresAtMs,
  formatApprovalCountdown,
  isApprovalBoundToSession,
  isSelfHandledApprovalId,
  reconcileApprovalDockState,
  resolveDockKeyboardAction,
  validateModifiedCommandDraft,
  type ApprovalDockLocalState,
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
  /** 点击“定位上下文”时通知消息流滚动并高亮对应锚点 */
  onJumpToAnchor: (anchorMessageId: string, approvalId: string) => void;
  /** 批准原始命令 */
  onApprove: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  /** 修改命令后批准（仅当 item.editable === true） */
  onApproveModified: (
    item: PendingApprovalItem,
    modifiedCommand: string
  ) => Promise<ApprovalActionResult>;
  /** 拒绝命令 */
  onReject: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  /** 可选：通知托盘容器高度变化，供滚动区锚定使用 */
  onHeightChange?: (heightPx: number) => void;
  /** 可选：同步当前选中项给父级（供对话流内锚点高亮当前选中态） */
  onSelectedChange?: (approvalId: string | null) => void;
  /** 可选：当正在编辑的项被其他终端处理从 SSOT 队列移除时通知父级弹 Toast */
  onConcurrentResolved?: (approvalId: string) => void;
}

export interface ApprovalDockViewProps {
  activeSessionId: string;
  items: ReadonlyArray<PendingApprovalItem>;
  state: ApprovalDockLocalState;
  submittingIds: ReadonlySet<string>;
  localSubmittingIds: ReadonlySet<string>;
  nowMs: number;
  serverClockOffsetMs: number;
  focusPulse: boolean;
  containerRef?: React.RefObject<HTMLElement>;
  onSelectApprovalId: (approvalId: string) => void;
  onSetCollapsed: (collapsed: boolean) => void;
  onStartEdit: (item: PendingApprovalItem) => void;
  onCancelEdit: () => void;
  onChangeDraft: (approvalId: string, nextDraft: string) => void;
  onToggleExpandCommand: (approvalId: string, expanded: boolean) => void;
  onToggleL3Confirm: (approvalId: string, confirmed: boolean) => void;
  onJumpToAnchor: (anchorMessageId: string, approvalId: string) => void;
  onApproveClick: (item: PendingApprovalItem) => void;
  onApproveModifiedClick: (item: PendingApprovalItem) => void;
  onRejectClick: (item: PendingApprovalItem) => void;
  onDockKeyDown: (e: { key: string; preventDefault?: () => void }) => void;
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
  nowMs,
  serverClockOffsetMs,
  focusPulse,
  containerRef,
  onSelectApprovalId,
  onSetCollapsed,
  onStartEdit,
  onCancelEdit,
  onChangeDraft,
  onToggleExpandCommand,
  onToggleL3Confirm,
  onJumpToAnchor,
  onApproveClick,
  onApproveModifiedClick,
  onRejectClick,
  onDockKeyDown,
}) => {
  if (items.length === 0) {
    return null;
  }

  const activeIndex = Math.max(
    0,
    items.findIndex((i) => i.approvalId === state.selectedApprovalId)
  );
  const currentItem = items[activeIndex] ?? items[0];
  const isL3 = currentItem.riskLevel === "L3";
  const isSubmitting =
    submittingIds.has(currentItem.approvalId) ||
    localSubmittingIds.has(currentItem.approvalId);

  // Collapsed Capsule Mode (44px single-line docked directly above ChatComposer)
  if (state.isCollapsed) {
    const earliestExpiry = findEarliestExpiresAtMs(items);
    const earliestCountdown = formatApprovalCountdown(
      earliestExpiry,
      nowMs,
      serverClockOffsetMs
    );
    const hasAnyL3 = items.some((i) => i.riskLevel === "L3");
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
            <span className="truncate" data-testid="approval-dock-collapsed-summary">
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

  // Expanded Mode
  const previewMeta = buildCommandPreviewMeta(currentItem.command);
  const isEditing = state.editingApprovalId === currentItem.approvalId;
  const isCommandExpanded = Boolean(
    state.expandedCommandIds[currentItem.approvalId]
  );
  const currentDraft =
    state.draftByApprovalId[currentItem.approvalId] ?? currentItem.command;
  const inlineError = state.errorByApprovalId[currentItem.approvalId] ?? "";
  const isL3Confirmed = Boolean(state.l3ConfirmedIds[currentItem.approvalId]);

  const countdown = formatApprovalCountdown(
    currentItem.expiresAtMs,
    nowMs,
    serverClockOffsetMs
  );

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

  const displayedCommand =
    previewMeta.isTruncated && !isCommandExpanded
      ? previewMeta.previewText
      : previewMeta.fullCommand;
  const isWrappedExpandedView = previewMeta.isTruncated && isCommandExpanded;

  const truncationBannerText =
    previewMeta.truncationReason === "both"
      ? `还有 ${previewMeta.hiddenLineCount} 行未显示且存在超长/空白填充单行 · 展开完整折行视图以启用批准`
      : previewMeta.truncationReason === "long_line"
        ? previewMeta.hasSuspiciousWhitespacePadding
          ? "检测到超长单行或异常空白填充（可能隐藏尾部命令）· 展开完整折行视图以启用批准"
          : `单行超长（${previewMeta.maxLineLength} 字符，存在未完全可见内容）· 展开完整折行视图以启用批准`
        : `还有 ${previewMeta.hiddenLineCount} 行未显示 · 展开完整命令以启用批准`;

  const matchedRuleSummary = currentItem.matchedRules.join(" · ");

  return (
    <section
      ref={containerRef}
      role="region"
      aria-label="待审批命令队列"
      data-testid="approval-dock"
      data-collapsed="false"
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
          </div>

          {/* Right Header Controls: Jump to Context & Collapse */}
          <div className="flex shrink-0 items-center gap-1.5">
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

        {/* Scrollable Body (Command Preview / Editor + Reason + L3 Check + Error) */}
        <div className="min-h-0 flex-1 space-y-2 overflow-y-auto pr-0.5">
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
            <div className="min-w-0 max-w-full space-y-1.5">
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
                  data-truncation-reason={previewMeta.truncationReason ?? undefined}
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

        {/* Dock Action Footer (Always visible; zero Approve All button per SEC-05) */}
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 pt-2">
          <button
            type="button"
            disabled={isSubmitting}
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
                disabled={isSubmitting || approveGuard.blockedByL3Confirm || approveGuard.blockedByCrossSession}
                aria-busy={isSubmitting ? "true" : undefined}
                onClick={() => onApproveModifiedClick(currentItem)}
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
  onJumpToAnchor,
  onApprove,
  onApproveModified,
  onReject,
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
  }, [activeSessionId, clearAllSelfResolved]);

  useEffect(() => {
    return () => {
      clearAllSelfResolved();
    };
  }, [clearAllSelfResolved]);

  // Synchronously reconcile view state during render so session switches and
  // SSOT removals take effect immediately with zero single-frame stale flicker.
  const reconciled = useMemo(
    () =>
      reconcileApprovalDockState(state, {
        activeSessionId,
        items,
        externalFocusRequest,
      }),
    [state, activeSessionId, items, externalFocusRequest]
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
  useEffect(() => {
    if (items.length === 0) {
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
  }, [items.length, effectiveState.isCollapsed]);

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
      setState((prev) => ({
        ...prev,
        expandedCommandIds: {
          ...prev.expandedCommandIds,
          [approvalId]: expanded,
        },
      }));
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

      // SEC-03: Concurrency mutex lock
      if (!acquireSubmitLock(item.approvalId)) return;
      clearItemError(item.approvalId);

      void (async () => {
        try {
          const res = await onReject(item);
          if (!res.ok) {
            setItemError(
              item.approvalId,
              res.errorMessage || "拒绝命令失败，请稍后重试"
            );
          } else {
            markSelfResolved(item.approvalId);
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
      markSelfResolved,
      onReject,
      releaseSubmitLock,
      setItemError,
    ]
  );

  // SEC-04: Never bind bare Enter/Space to approve or reject; Escape exits edit.
  const handleDockKeyDown = useCallback(
    (e: { key: string; preventDefault?: () => void }) => {
      const action = resolveDockKeyboardAction({
        key: e.key,
        isEditing: Boolean(effectiveState.editingApprovalId),
      });
      if (action === "exit_edit") {
        e.preventDefault?.();
        handleCancelEdit();
      }
    },
    [handleCancelEdit, effectiveState.editingApprovalId]
  );

  return (
    <ApprovalDockView
      activeSessionId={activeSessionId}
      items={items}
      state={effectiveState}
      submittingIds={submittingIds}
      localSubmittingIds={localSubmittingIds}
      nowMs={nowMs}
      serverClockOffsetMs={serverClockOffsetMs}
      focusPulse={focusPulse}
      containerRef={containerRef}
      onSelectApprovalId={handleSelectApprovalId}
      onSetCollapsed={handleSetCollapsed}
      onStartEdit={handleStartEdit}
      onCancelEdit={handleCancelEdit}
      onChangeDraft={handleChangeDraft}
      onToggleExpandCommand={handleToggleExpandCommand}
      onToggleL3Confirm={handleToggleL3Confirm}
      onJumpToAnchor={onJumpToAnchor}
      onApproveClick={handleApproveClick}
      onApproveModifiedClick={handleApproveModifiedClick}
      onRejectClick={handleRejectClick}
      onDockKeyDown={handleDockKeyDown}
    />
  );
};
