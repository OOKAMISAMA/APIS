import React, { useEffect, useMemo, useState } from "react";
import {
  ChevronDown,
  ChevronRight,
  GitBranch,
  Layers,
} from "lucide-react";
import { InlineApprovalAnchor } from "@/components/InlineApprovalAnchor";
import type { ApprovalDecisionRequest, CommandExecutionDTO } from "@/lib/api";
import { getNodeColorCapsule } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import type { ForkAnchorTarget } from "@/pages/workbench/components/ForkSessionModal";
import { ToolCallCard } from "@/pages/workbench/components/ToolCallCard";
import { isLogInspectCard } from "@/pages/workbench/logInspectToolCard";
import { isSkillLoadCard } from "@/pages/workbench/skillToolCard";
import { isSubagentRunCard } from "@/pages/workbench/subagentToolCard";
import type {
  ForceExpandTaskSignal,
  ReviewingApprovalItem,
  ToolCardItem,
  WorkbenchNode,
} from "@/pages/workbench/types";
import type { PendingApprovalItem } from "@/utils/approvalDockHelpers";

interface ToolCallGroupProps {
  groupId: string;
  cards: ToolCardItem[];
  nodeById: Record<string, WorkbenchNode>;
  highlightedTaskId?: string | null;
  highlightedTaskTone?: "primary" | "amber";
  forceExpandTask?: ForceExpandTaskSignal | null;
  pendingApprovalById?: Record<string, PendingApprovalItem>;
  reviewingApprovalsByKey?: Readonly<Record<string, ReviewingApprovalItem>>;
  selectedDockApprovalId?: string | null;
  onFocusApprovalInDock?: (approvalId: string) => void;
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
  /** Closing `role === "tool"` message ID for this batch when fully closed & forkable. */
  forkBoundaryMessageId?: string;
  forkMessageCount?: number;
  forkDisabled?: boolean;
  forkDisabledReason?: string;
  onRequestFork?: (anchor: ForkAnchorTarget) => void;
}

/**
 * Multi-node concurrent display container:
 * - 1 card: full-width
 * - 2~3 cards: 2-column grid on desktop (`lg:grid-cols-2`), vertical stack on mobile
 * - >= 4 cards: compact collapsible list on desktop (pending cards stay visible as read-only anchors), vertical stack on mobile
 * - Pending approval cards render as read-only `<InlineApprovalAnchor />` pointing to `<ApprovalDock />` (no inline batch/approve buttons).
 */
export const ToolCallGroup: React.FC<ToolCallGroupProps> = ({
  groupId,
  cards,
  nodeById,
  highlightedTaskId,
  highlightedTaskTone = "amber",
  forceExpandTask = null,
  pendingApprovalById,
  reviewingApprovalsByKey,
  selectedDockApprovalId = null,
  onFocusApprovalInDock,
  onSubmitApproval,
  onCancelTask,
  onOpenExecutionSnapshot,
  onOpenLogPreviewById,
  forkBoundaryMessageId,
  forkMessageCount,
  forkDisabled = false,
  forkDisabledReason,
  onRequestFork,
}) => {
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
  const logInspectCards = useMemo(
    () => cards.filter((c) => isLogInspectCard(c)),
    [cards]
  );
  const subagentCards = useMemo(
    () => cards.filter((c) => isSubagentRunCard(c)),
    [cards]
  );
  const commandCards = useMemo(
    () =>
      cards.filter(
        (c) => !isSkillLoadCard(c) && !isLogInspectCard(c) && !isSubagentRunCard(c)
      ),
    [cards]
  );

  const isTwoColGrid = commandCards.length >= 2 && commandCards.length <= 3;
  const isCompactList = commandCards.length >= 4;

  const resolvePendingAnchorItem = (
    card: ToolCardItem,
    node?: WorkbenchNode
  ): PendingApprovalItem => {
    const existing = pendingApprovalById?.[card.taskId];
    if (existing) {
      return existing;
    }
    const rules: string[] = [];
    if (card.riskReason) rules.push(card.riskReason);
    if (card.ruleId && card.ruleId !== card.riskReason) rules.push(card.ruleId);
    const parsedCreated = Date.parse(card.createdAt);
    return {
      approvalId: card.taskId,
      toolCallId: card.toolCallId,
      sessionId: card.sessionId,
      anchorMessageId: card.messageId || card.taskId,
      nodeName: node?.name || card.nodeId || "unknown",
      nodeId: card.nodeId || undefined,
      nodeColorToken: node?.colorToken,
      nodeStatus: node?.status,
      command: card.finalCommand || card.originalCommand,
      riskLevel: card.riskLevel,
      matchedRules: rules,
      reasonSummary: card.reason,
      createdAtMs: Number.isFinite(parsedCreated) ? parsedCreated : 0,
      editable: true,
      autoApproveBlocked: card.autoApproveBlocked,
      autoApproveBlockCode: card.autoApproveBlockCode,
      autoApproveBlockReason: card.autoApproveBlockReason,
      reviewSource: card.reviewSource,
      reviewModel: card.reviewModel,
      reviewLatencyMs: card.reviewLatencyMs,
    };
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
          if (c.logInspectCard)
            return `inspect_log(${c.logInspectCard.filename})`;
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

      {/* Server-Side Read-Only Log Inspection Cards */}
      {logInspectCards.length > 0 && (
        <div
          data-testid={`log-inspect-cards-group-${groupId}`}
          className="min-w-0 space-y-2"
        >
          {logInspectCards.map((card) => (
            <ToolCallCard
              key={card.taskId}
              card={card}
              highlighted={highlightedTaskId === card.taskId}
              highlightTone={highlightedTaskTone}
              onSubmitApproval={onSubmitApproval}
              onCancelTask={onCancelTask}
              onOpenLogPreviewById={onOpenLogPreviewById}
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

      {/* Layout A & B: Single card OR 2~3 concurrent cards in 2-column grid */}
      {commandCards.length > 0 && !isCompactList && (
        <div
          className={cn(
            "grid min-w-0 gap-3",
            isTwoColGrid ? "grid-cols-1 lg:grid-cols-2" : "grid-cols-1"
          )}
        >
          {commandCards.map((card) => {
            const node = nodeById[card.nodeId];
            if (card.status === "pending" && onFocusApprovalInDock) {
              return (
                <div key={card.taskId} className="min-w-0">
                  <InlineApprovalAnchor
                    item={resolvePendingAnchorItem(card, node)}
                    isSelectedInDock={selectedDockApprovalId === card.taskId}
                    isHighlighted={highlightedTaskId === card.taskId}
                    onFocusInDock={onFocusApprovalInDock}
                  />
                </div>
              );
            }
            return (
              <div key={card.taskId} className="min-w-0">
                <ToolCallCard
                  card={card}
                  node={node}
                  reviewingApprovalsByKey={reviewingApprovalsByKey}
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
          })}
        </div>
      )}

      {/* Layout C: >= 4 cards compact collapsible list (pending anchors & failed stay open) */}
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

            if (card.status === "pending" && onFocusApprovalInDock) {
              return (
                <div key={card.taskId} className="min-w-0">
                  <InlineApprovalAnchor
                    item={resolvePendingAnchorItem(card, node)}
                    isSelectedInDock={selectedDockApprovalId === card.taskId}
                    isHighlighted={highlightedTaskId === card.taskId}
                    onFocusInDock={onFocusApprovalInDock}
                  />
                </div>
              );
            }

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
