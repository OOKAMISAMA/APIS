import React, { useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  CheckCheck,
  ChevronDown,
  ChevronRight,
  GitBranch,
  Layers,
  XCircle,
} from "lucide-react";
import type { ApprovalDecisionRequest, CommandExecutionDTO } from "@/lib/api";
import { getNodeColorCapsule } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import type { ForkAnchorTarget } from "@/pages/workbench/components/ForkSessionModal";
import { ToolCallCard } from "@/pages/workbench/components/ToolCallCard";
import { isSkillLoadCard } from "@/pages/workbench/skillToolCard";
import { isSubagentRunCard } from "@/pages/workbench/subagentToolCard";
import type {
  ForceExpandTaskSignal,
  ToolCardItem,
  WorkbenchNode,
} from "@/pages/workbench/types";

interface ToolCallGroupProps {
  groupId: string;
  cards: ToolCardItem[];
  nodeById: Record<string, WorkbenchNode>;
  highlightedTaskId?: string | null;
  highlightedTaskTone?: "primary" | "amber";
  forceExpandTask?: ForceExpandTaskSignal | null;
  onSubmitApproval: (
    taskId: string,
    decision: ApprovalDecisionRequest
  ) => Promise<void>;
  onSubmitBatchL2: (
    action: "approve" | "reject",
    taskIds: string[],
    rejectReason?: string
  ) => Promise<void>;
  onCancelTask: (taskId: string) => Promise<void>;
  onOpenExecutionSnapshot?: (exec: CommandExecutionDTO) => void;
  /** Closing `role === "tool"` message ID for this batch when fully closed & forkable. */
  forkBoundaryMessageId?: string;
  forkMessageCount?: number;
  forkDisabled?: boolean;
  forkDisabledReason?: string;
  onRequestFork?: (anchor: ForkAnchorTarget) => void;
}

/**
 * Multi-node concurrent display & batch L2 approval container:
 * - 1 card: full-width
 * - 2~3 cards: 2-column grid on desktop (`lg:grid-cols-2`), vertical stack on mobile
 * - >= 4 cards: compact collapsible list on desktop (pending cards stay expanded), vertical stack on mobile
 * - Batch bar appears when >= 2 L2 pending approvals exist; L3 red-line cards are strictly excluded.
 */
export const ToolCallGroup: React.FC<ToolCallGroupProps> = ({
  groupId,
  cards,
  nodeById,
  highlightedTaskId,
  highlightedTaskTone = "amber",
  forceExpandTask = null,
  onSubmitApproval,
  onSubmitBatchL2,
  onCancelTask,
  onOpenExecutionSnapshot,
  forkBoundaryMessageId,
  forkMessageCount,
  forkDisabled = false,
  forkDisabledReason,
  onRequestFork,
}) => {
  const [batchBusy, setBatchBusy] = useState(false);
  const [expandedRowIds, setExpandedRowIds] = useState<Record<string, boolean>>(
    () => {
      const init: Record<string, boolean> = {};
      for (const c of cards) {
        if (c.status === "pending" || c.status === "failed") {
          init[c.taskId] = true;
        }
      }
      return init;
    }
  );

  // One-shot imperative expansion when a deep-link targets a card inside a compact
  // group (>= 4 cards). Users remain free to collapse the card again afterwards.
  useEffect(() => {
    if (!forceExpandTask) return;
    if (!cards.some((c) => c.taskId === forceExpandTask.taskId)) return;
    setExpandedRowIds((prev) =>
      prev[forceExpandTask.taskId]
        ? prev
        : { ...prev, [forceExpandTask.taskId]: true }
    );
  }, [cards, forceExpandTask]);

  const skillCards = useMemo(
    () => cards.filter((c) => isSkillLoadCard(c)),
    [cards]
  );
  const subagentCards = useMemo(
    () => cards.filter((c) => isSubagentRunCard(c)),
    [cards]
  );
  const commandCards = useMemo(
    () => cards.filter((c) => !isSkillLoadCard(c) && !isSubagentRunCard(c)),
    [cards]
  );

  const pendingL2Cards = useMemo(
    () =>
      commandCards.filter((c) => c.status === "pending" && c.riskLevel === "L2"),
    [commandCards]
  );
  const pendingL3Cards = useMemo(
    () =>
      commandCards.filter((c) => c.status === "pending" && c.riskLevel === "L3"),
    [commandCards]
  );

  const isTwoColGrid = commandCards.length >= 2 && commandCards.length <= 3;
  const isCompactList = commandCards.length >= 4;

  const handleBatch = async (action: "approve" | "reject") => {
    if (pendingL2Cards.length === 0) return;
    setBatchBusy(true);
    try {
      await onSubmitBatchL2(
        action,
        pendingL2Cards.map((c) => c.taskId)
      );
    } finally {
      setBatchBusy(false);
    }
  };

      const pendingCardExists = cards.some((c) => c.status === "pending");
      const effectiveForkDisabled = forkDisabled || pendingCardExists;
      const effectiveForkReason =
        forkDisabledReason ||
        (pendingCardExists ? "该工具批处理存在待审批命令，暂不可分叉" : undefined);

      const handleRequestGroupFork = () => {
        if (!forkBoundaryMessageId || !onRequestFork || effectiveForkDisabled) {
          return;
        }
        const summaryParts = cards.slice(0, 3).map((c) => {
          if (c.skillLoad) return `load_skill(${c.skillLoad.slug})`;
          if (c.subagentRun) return `subagent(${c.subagentRun.triageId || "triage"})`;
          return c.finalCommand || c.originalCommand || c.toolName || "command";
        });
        const suffix = cards.length > 3 ? ` 等共 ${cards.length} 项工具调用` : "";
        onRequestFork({
          messageId: forkBoundaryMessageId,
          role: "tool",
          previewText: `${summaryParts.join(" ; ")}${suffix}`,
          messageCount: forkMessageCount,
          createdAt: cards[cards.length - 1]?.createdAt,
        });
      };

      return (
    <div
      data-testid={`tool-group-${groupId}`}
      data-layout-mode={
        isTwoColGrid ? "grid-2col" : isCompactList ? "compact-list" : "single"
      }
      className="min-w-0 space-y-2.5"
    >
      {/* Lightweight Ops Skill Hydration Cards (rendered cleanly alongside or without shell commands) */}
      {skillCards.length > 0 && (
        <div
          data-testid={`skill-cards-group-${groupId}`}
          className="min-w-0 space-y-2"
        >
          {skillCards.map((card) => (
            <ToolCallCard
              key={card.taskId}
              card={card}
              highlighted={highlightedTaskId === card.taskId}
              highlightTone={highlightedTaskTone}
              onSubmitApproval={onSubmitApproval}
              onCancelTask={onCancelTask}
            />
          ))}
        </div>
      )}

      {/* L1 Read-Only Subagent Cards (full-width expandable triage cards) */}
      {subagentCards.length > 0 && (
        <div
          data-testid={`subagent-cards-group-${groupId}`}
          className="min-w-0 space-y-2.5"
        >
          {subagentCards.map((card) => (
            <ToolCallCard
              key={card.taskId}
              card={card}
              nodeById={nodeById}
              highlighted={highlightedTaskId === card.taskId}
              highlightTone={highlightedTaskTone}
              onSubmitApproval={onSubmitApproval}
              onCancelTask={onCancelTask}
              onOpenExecutionSnapshot={onOpenExecutionSnapshot}
            />
          ))}
        </div>
      )}

      {/* Concurrent Group Summary Header (for 2+ command cards) */}
      {commandCards.length >= 2 && (
        <div className="flex flex-wrap items-center justify-between gap-2 px-0.5 text-[11px] text-muted-foreground">
          <div className="flex items-center gap-1.5">
            <Layers className="h-3.5 w-3.5 text-blue-400" />
            <span className="font-medium text-foreground">
              并发执行组 · {commandCards.length} 条命令
            </span>
          </div>
          {isCompactList && (
            <span className="hidden text-[11px] text-muted-foreground lg:inline">
              &gt;= 4 条指令默认紧凑折叠，点击单行展开详情
            </span>
          )}
        </div>
      )}

      {/* Batch L2 Approval Shortcut Bar (strictly excludes L3!) */}
      {pendingL2Cards.length >= 2 && (
        <div
          data-testid={`batch-approval-bar-${groupId}`}
          className="flex flex-col gap-2.5 rounded-xl border border-amber-500/50 bg-amber-500/10 px-3.5 py-2.5 sm:flex-row sm:items-center sm:justify-between"
        >
          <div className="flex min-w-0 items-start gap-2 text-xs">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
            <div className="min-w-0">
              <span className="font-semibold text-amber-700 dark:text-amber-200">
                当前有 {pendingL2Cards.length} 条 L2 命令待审批
              </span>
              {pendingL3Cards.length > 0 && (
                <span className="ml-1.5 text-[11px] text-rose-500 dark:text-rose-300">
                  （{pendingL3Cards.length} 条 L3 红线禁用批量批准，须单独勾选确认）
                </span>
              )}
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-2.5">
            <button
              type="button"
              disabled={batchBusy}
              onClick={() => void handleBatch("reject")}
              data-testid={`batch-reject-l2-btn-${groupId}`}
              className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 rounded-lg border border-border bg-background px-3 text-xs font-semibold text-foreground hover:border-rose-500/50 hover:text-rose-400 disabled:opacity-50 sm:flex-initial md:min-h-[34px]"
            >
              <XCircle className="h-3.5 w-3.5" />
              <span>全部拒绝</span>
            </button>
            <button
              type="button"
              disabled={batchBusy}
              onClick={() => void handleBatch("approve")}
              data-testid={`batch-approve-l2-btn-${groupId}`}
              className="inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 rounded-lg bg-emerald-600 px-3.5 text-xs font-semibold text-white hover:bg-emerald-500 disabled:opacity-50 sm:flex-initial md:min-h-[34px]"
            >
              <CheckCheck className="h-3.5 w-3.5" />
              <span>全部批准 ({pendingL2Cards.length} 条 L2)</span>
            </button>
          </div>
        </div>
      )}

      {/* Layout A & B: Single card OR 2~3 concurrent cards in 2-column grid */}
      {commandCards.length > 0 && !isCompactList && (
        <div
          className={cn(
            "grid min-w-0 gap-3",
            isTwoColGrid ? "grid-cols-1 lg:grid-cols-2" : "grid-cols-1"
          )}
        >
          {commandCards.map((card) => (
            <div key={card.taskId} className="min-w-0">
              <ToolCallCard
                card={card}
                node={nodeById[card.nodeId]}
                highlighted={highlightedTaskId === card.taskId}
                highlightTone={highlightedTaskTone}
                forceExpandOutputNonce={
                  forceExpandTask &&
                  forceExpandTask.taskId === card.taskId &&
                  forceExpandTask.expandOutput
                    ? forceExpandTask.nonce
                    : undefined
                }
                onSubmitApproval={onSubmitApproval}
                onCancelTask={onCancelTask}
              />
            </div>
          ))}
        </div>
      )}

      {/* Layout C: >= 4 cards compact collapsible list (pending/failed stay open) */}
      {commandCards.length > 0 && isCompactList && (
        <div className="min-w-0 space-y-2">
          {commandCards.map((card) => {
            const forceOpen = card.status === "pending";
            const isOpen = forceOpen || Boolean(expandedRowIds[card.taskId]);
            const node = nodeById[card.nodeId];
            const capsule = getNodeColorCapsule(
              node?.colorToken,
              card.nodeId,
              node?.status
            );

            if (isOpen) {
              return (
                <div key={card.taskId} className="min-w-0">
                  {!forceOpen && (
                    <div className="mb-1 flex justify-end">
                      <button
                        type="button"
                        onClick={() =>
                          setExpandedRowIds((prev) => ({
                            ...prev,
                            [card.taskId]: false,
                          }))
                        }
                        className="inline-flex items-center gap-1 text-[11px] text-muted-foreground hover:text-foreground"
                      >
                        <ChevronDown className="h-3.5 w-3.5" />
                        <span>折叠该卡片</span>
                      </button>
                    </div>
                  )}
                  <ToolCallCard
                    card={card}
                    node={node}
                    highlighted={highlightedTaskId === card.taskId}
                    highlightTone={highlightedTaskTone}
                    forceExpandOutputNonce={
                      forceExpandTask &&
                      forceExpandTask.taskId === card.taskId &&
                      forceExpandTask.expandOutput
                        ? forceExpandTask.nonce
                        : undefined
                    }
                    onSubmitApproval={onSubmitApproval}
                    onCancelTask={onCancelTask}
                  />
                </div>
              );
            }

            return (
              <button
                key={card.taskId}
                type="button"
                onClick={() =>
                  setExpandedRowIds((prev) => ({
                    ...prev,
                    [card.taskId]: true,
                  }))
                }
                data-testid={`compact-tool-row-${card.taskId}`}
                className={cn(
                  "flex w-full min-w-0 items-center justify-between gap-2 rounded-lg border border-border border-l-4 bg-card px-3 py-2 text-left transition-colors hover:bg-accent/60",
                  capsule.border
                )}
              >
                <div className="flex min-w-0 flex-1 items-center gap-2">
                  <ChevronRight className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
                  <span
                    className={cn(
                      "shrink-0 rounded-full px-2 py-0.5 font-mono text-[11px] font-semibold",
                      capsule.pill
                    )}
                  >
                    {node?.name || card.nodeId}
                  </span>
                  <code className="min-w-0 flex-1 truncate font-mono text-xs text-foreground">
                    $ {card.finalCommand}
                  </code>
                </div>

                <span
                  className={cn(
                    "shrink-0 rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold",
                    card.status === "success"
                      ? "bg-emerald-500/15 text-emerald-400"
                      : card.status === "running"
                        ? "bg-blue-500/15 text-blue-400"
                        : card.status === "timeout"
                          ? "bg-amber-500/15 text-amber-400"
                          : card.status === "disconnected" ||
                              card.status === "failed"
                            ? "bg-rose-500/15 text-rose-400"
                            : "bg-slate-500/15 text-slate-400"
                  )}
                >
                  {card.status === "success"
                    ? "Exit 0"
                    : card.status === "running"
                      ? "执行中"
                      : card.status === "failed"
                        ? `Exit ${card.exitCode ?? 1}`
                        : card.status === "timeout"
                          ? "超时"
                          : card.status === "canceled"
                            ? "已中止"
                            : card.status === "disconnected"
                              ? "连接中断"
                              : card.status === "rejected"
                                ? "已拒绝"
                                : card.status}
                </span>
              </button>
            );
          })}
        </div>
      )}

      {/* Closed Tool Batch Fork Action Bar */}
      {forkBoundaryMessageId && onRequestFork && (
        <div className="flex items-center justify-end pt-0.5">
          <button
            type="button"
            disabled={effectiveForkDisabled}
            onClick={handleRequestGroupFork}
            title={
              effectiveForkDisabled
                ? effectiveForkReason || "当前状态暂不可分叉"
                : "从此已闭环工具批次后分叉新会话"
            }
            data-testid={`fork-tool-group-btn-${groupId}`}
            className="inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border border-border/80 bg-background/80 px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:border-primary/50 hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[28px] md:px-2 md:text-[11px]"
          >
            <GitBranch className="h-3.5 w-3.5 shrink-0 md:h-3 md:w-3" />
            <span>从此处分叉</span>
          </button>
        </div>
      )}
    </div>
  );
};
