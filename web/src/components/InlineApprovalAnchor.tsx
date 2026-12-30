import React from "react";
import { AlertTriangle, ArrowDownRight, ShieldAlert } from "lucide-react";
import { getNodeColorCapsule, type NodeAvailability } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  formatSingleLineCommandSummary,
  type PendingApprovalItem,
} from "@/utils/approvalDockHelpers";
import { classifyAutoApproveNotice } from "@/pages/workbench/smartAutoModeHelpers";

export interface InlineApprovalAnchorProps {
  item: PendingApprovalItem;
  /** 该项是否正被底部托盘选中展示 */
  isSelectedInDock: boolean;
  /** 外部定位跳转触发的瞬时高亮标记 */
  isHighlighted: boolean;
  /** 点击锚点时展开底部托盘并切换到此 approvalId */
  onFocusInDock: (approvalId: string) => void;
}

/**
 * Read-only in-stream status anchor that replaces the legacy inline approval
 * form while a command is in `pending_approval` state.
 *
 * Security & UX invariant: MUST NEVER render Approve / Modify / Reject action
 * buttons; clicking focuses and expands the corresponding item in ApprovalDock.
 */
export const InlineApprovalAnchor: React.FC<InlineApprovalAnchorProps> = ({
  item,
  isSelectedInDock,
  isHighlighted,
  onFocusInDock,
}) => {
  const isL3 = item.riskLevel === "L3";
  const capsule = getNodeColorCapsule(
    item.nodeColorToken,
    item.nodeId || item.nodeName,
    item.nodeStatus as NodeAvailability | undefined
  );
  const singleLineCommand = formatSingleLineCommandSummary(item.command);
  const autoApproveNotice = classifyAutoApproveNotice({
    autoApproveBlocked: item.autoApproveBlocked,
    autoApproveBlockCode: item.autoApproveBlockCode,
    autoApproveBlockReason: item.autoApproveBlockReason,
    reviewSource: item.reviewSource,
    reviewModel: item.reviewModel,
    reviewLatencyMs: item.reviewLatencyMs,
    riskLevel: item.riskLevel,
  });

  return (
    <article
      id={`approval-card-${item.approvalId}`}
      data-execution-id={item.approvalId}
      data-approval-anchor-id={item.anchorMessageId}
      data-pending-approval-anchor="true"
      data-risk-level={item.riskLevel}
      data-selected-in-dock={isSelectedInDock ? "true" : "false"}
      data-highlighted={isHighlighted ? "true" : "false"}
      data-testid={`inline-approval-anchor-${item.approvalId}`}
      className={cn(
        "min-w-0 max-w-full scroll-mt-5 overflow-hidden rounded-xl border border-l-4 transition-all",
        capsule.border,
        isL3
          ? isSelectedInDock
            ? "border-rose-500/80 bg-rose-50/90 dark:bg-rose-950/40"
            : "border-rose-500/55 bg-rose-50/60 dark:bg-rose-950/25"
          : isSelectedInDock
            ? "border-amber-500/80 bg-amber-50/90 dark:bg-amber-950/35"
            : "border-amber-500/50 bg-amber-50/60 dark:bg-amber-950/20",
        isHighlighted &&
          (isL3
            ? "apis-message-highlight ring-2 ring-rose-500 ring-offset-2 ring-offset-background"
            : "apis-message-highlight ring-2 ring-amber-400 ring-offset-2 ring-offset-background")
      )}
    >
      <button
        type="button"
        onClick={() => onFocusInDock(item.approvalId)}
        data-testid={`inline-approval-anchor-btn-${item.approvalId}`}
        aria-label={`定位到输入框上方审批托盘处理 ${item.nodeName} 的待审批命令`}
        className="flex min-h-[44px] w-full min-w-0 flex-col gap-1.5 px-3 py-2.5 text-left transition-colors hover:bg-background/40 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:flex-row sm:items-center sm:justify-between sm:gap-3"
      >
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
          {/* Pulsing status indicator */}
          <span className="relative flex h-2.5 w-2.5 shrink-0" aria-hidden="true">
            <span
              className={cn(
                "absolute inline-flex h-full w-full animate-ping rounded-full opacity-75",
                isL3 ? "bg-rose-500" : "bg-amber-500"
              )}
            />
            <span
              className={cn(
                "relative inline-flex h-2.5 w-2.5 rounded-full",
                isL3 ? "bg-rose-600 dark:bg-rose-400" : "bg-amber-500"
              )}
            />
          </span>

          {/* Inherited multi-node color capsule */}
          <span
            data-testid={`inline-approval-node-${item.approvalId}`}
            className={cn(
              "inline-flex shrink-0 items-center gap-1.5 rounded-full px-2 py-0.5 font-mono text-[11px] font-semibold",
              capsule.pill
            )}
          >
            <span className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)} />
            <span className="max-w-[120px] truncate">{item.nodeName}</span>
          </span>

          {/* Risk level badge */}
          <span
            className={cn(
              "inline-flex shrink-0 items-center gap-1 rounded-md border px-1.5 py-0.5 text-[11px] font-semibold",
              isL3
                ? "border-rose-500/55 bg-rose-500/15 text-rose-700 dark:text-rose-200"
                : "border-amber-500/45 bg-amber-500/15 text-amber-800 dark:text-amber-200"
            )}
          >
            {isL3 ? (
              <ShieldAlert className="h-3 w-3 shrink-0" aria-hidden="true" />
            ) : (
              <AlertTriangle className="h-3 w-3 shrink-0" aria-hidden="true" />
            )}
            <span>{isL3 ? "L3 红线" : item.riskLevel === "L2" ? "L2 变更" : item.riskLevel}</span>
          </span>

          {/* Single-line command summary */}
          <code
            data-testid={`inline-approval-summary-${item.approvalId}`}
            className="min-w-0 flex-1 truncate font-mono text-xs text-foreground"
          >
            $ {singleLineCommand}
          </code>

          {autoApproveNotice && (
            <span
              data-testid={`inline-approval-notice-${item.approvalId}`}
              data-notice-kind={autoApproveNotice.kind}
              title={autoApproveNotice.fullText}
              className={cn(
                "inline-flex max-w-[220px] shrink-0 items-center truncate rounded-md border px-1.5 py-0.5 text-[10px] font-medium",
                autoApproveNotice.kind === "hard_block"
                  ? "border-orange-500/50 bg-orange-500/15 text-orange-800 dark:border-rose-500/50 dark:bg-rose-500/20 dark:text-rose-200"
                  : autoApproveNotice.kind === "llm_rejected"
                    ? "border-amber-500/50 bg-amber-500/15 text-amber-900 dark:text-amber-200"
                    : "border-slate-500/45 bg-slate-500/15 text-slate-700 dark:border-blue-400/40 dark:bg-slate-800/80 dark:text-slate-200"
              )}
            >
              {autoApproveNotice.prefix}
            </span>
          )}
        </div>

        {/* Read-only guidance badge directing operator to ApprovalDock */}
        <div className="flex shrink-0 items-center gap-1 text-[11px] font-medium text-amber-800 dark:text-amber-200">
          <span
            className={cn(
              isL3
                ? "text-rose-700 dark:text-rose-200"
                : "text-amber-800 dark:text-amber-200"
            )}
          >
            等待审批 · 请在输入框上方处理
          </span>
          <ArrowDownRight
            className={cn(
              "h-3.5 w-3.5 shrink-0",
              isL3
                ? "text-rose-600 dark:text-rose-300"
                : "text-amber-700 dark:text-amber-300"
            )}
            aria-hidden="true"
          />
        </div>
      </button>
    </article>
  );
};
