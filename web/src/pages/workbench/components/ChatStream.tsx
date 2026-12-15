import React, { memo, useCallback, useState } from "react";
import {
  AlertTriangle,
  Archive,
  Bot,
  ChevronDown,
  ChevronUp,
  Loader2,
  Sparkles,
  User,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import { cn } from "@/lib/utils";
import type {
  ApprovalDecisionRequest,
  SessionRollupStateDTO,
} from "@/lib/api";
import { ReasoningPanel } from "@/pages/workbench/components/ReasoningPanel";
import { StepLimitCard } from "@/pages/workbench/components/StepLimitCard";
import { ToolCallGroup } from "@/pages/workbench/components/ToolCallGroup";
import type { ReasoningExpandedMap } from "@/pages/workbench/timelineHelpers";
import type {
  StepLimitState,
  TimelineItem,
  WorkbenchNode,
} from "@/pages/workbench/types";

interface ChatStreamProps {
  scrollContainerRef: React.RefObject<HTMLDivElement>;
  contentWrapperRef?: React.RefObject<HTMLDivElement>;
  timeline: TimelineItem[];
  nodeById: Record<string, WorkbenchNode>;
  isRunning: boolean;
  stepLimit: StepLimitState;
  highlightedTaskId: string | null;
  highlightedTurnId?: string | null;
  reserveTimelineSpace?: boolean;
  rollupState?: SessionRollupStateDTO | null;
  reasoningExpandedById?: ReasoningExpandedMap;
  onToggleReasoning?: (messageId: string) => void;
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
  onContinueSteps: () => void;
  onSummarizeNow: () => void;
  onQuickPrompt: (prompt: string) => void;
}

const QUICK_PROMPTS = [
  "检查当前绑定节点的 CPU、内存与磁盘使用率，定位异常进程",
  "排查 Nginx 502 错误日志与上游端口监听连通性",
  "查看最近 50 行系统服务报错日志并给出修复建议",
];

interface ChatMessageBubbleProps {
  id: string;
  role: "user" | "assistant" | "system";
  content: string;
  reasoningContent?: string;
  reasoningExpanded: boolean;
  onToggleReasoning?: (messageId: string) => void;
  isHighlighted?: boolean;
  isStreaming?: boolean;
  isError?: boolean;
  errorMessage?: string;
}

/**
 * Memoized message bubble receiving primitive props so historical messages
 * do not re-render while the active SSE streaming draft updates.
 */
const ChatMessageBubble: React.FC<ChatMessageBubbleProps> = memo(
  ({
    id,
    role,
    content,
    reasoningContent,
    reasoningExpanded,
    onToggleReasoning,
    isHighlighted = false,
    isStreaming,
    isError,
    errorMessage,
  }) => {
    const handleToggleReasoning = useCallback(() => {
      onToggleReasoning?.(id);
    }, [id, onToggleReasoning]);

    // System Scope-Change / Auto-mode Divider
    if (role === "system") {
      return (
        <div
          data-testid="system-scope-divider"
          className="flex items-center justify-center gap-3 py-1"
        >
          <span className="h-px flex-1 bg-border/80" />
          <span className="text-center font-mono text-[11px] text-muted-foreground">
            {content}
          </span>
          <span className="h-px flex-1 bg-border/80" />
        </div>
      );
    }

    // User Bubble
    if (role === "user") {
      return (
        <div
          data-turn-id={id}
          data-testid={`chat-user-turn-${id}`}
          data-turn-highlighted={isHighlighted ? "true" : "false"}
          className="flex min-w-0 scroll-mt-5 items-start justify-end gap-2.5"
        >
          <div
            className={cn(
              "min-w-0 max-w-[85%] rounded-2xl rounded-tr-sm border border-primary/30 bg-primary/15 px-3.5 py-2.5 text-sm leading-relaxed text-foreground transition-shadow duration-300",
              isHighlighted && "apis-turn-highlight"
            )}
          >
            <div className="whitespace-pre-wrap break-words [overflow-wrap:anywhere]">
              {content}
            </div>
          </div>
          <div className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full border border-border bg-card text-muted-foreground">
            <User className="h-3.5 w-3.5" />
          </div>
        </div>
      );
    }

    const hasContent = content.trim().length > 0;
    const hasReasoning = Boolean(reasoningContent?.trim());

    // Defensive guard against blank historical assistant bubbles
    if (!isStreaming && !isError && !hasContent && !hasReasoning) {
      return null;
    }

    const isReasoningOnly = hasReasoning && !hasContent && !isError;
    const isThinkingActive = Boolean(isStreaming && !hasContent);

    // Assistant Bubble
    return (
      <div
        data-message-id={id}
        data-testid={
          isError
            ? "assistant-error-bubble"
            : isReasoningOnly
              ? "assistant-reasoning-only-bubble"
              : "assistant-message-bubble"
        }
        className="flex min-w-0 items-start gap-2.5"
      >
        <div
          className={
            isError
              ? "flex h-7 w-7 shrink-0 items-center justify-center rounded-full border border-rose-500/40 bg-rose-500/15 text-rose-500 dark:text-rose-400"
              : "flex h-7 w-7 shrink-0 items-center justify-center rounded-full border border-blue-500/35 bg-blue-500/15 text-blue-400"
          }
        >
          <Bot className="h-3.5 w-3.5" />
        </div>
        <div
          className={
            isError
              ? "min-w-0 flex-1 space-y-2 rounded-2xl rounded-tl-sm border border-rose-500/40 bg-card/85 px-3.5 py-2.5 text-sm leading-relaxed text-foreground"
              : "min-w-0 flex-1 space-y-2 rounded-2xl rounded-tl-sm border border-border bg-card/85 px-3.5 py-2.5 text-sm leading-relaxed text-foreground"
          }
        >
          {hasReasoning && (
            <ReasoningPanel
              id={id}
              content={reasoningContent!}
              isThinking={isThinkingActive}
              expanded={reasoningExpanded}
              onToggle={onToggleReasoning ? handleToggleReasoning : undefined}
            />
          )}
          {(hasContent || (isStreaming && !hasReasoning)) && (
            <SafeMarkdown
              content={content}
              size="sm"
              highlightWarnings={false}
              streaming={isStreaming}
            />
          )}
          {isError && (
            <div
              role="alert"
              data-testid="assistant-stream-error-notice"
              className="flex items-start gap-1.5 rounded-md border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-xs text-rose-700 dark:text-rose-300"
            >
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span className="min-w-0 break-words">
                生成因异常中断，已保留上述已输出内容
                {errorMessage ? `：${errorMessage}` : ""}
              </span>
            </div>
          )}
        </div>
      </div>
    );
  }
);

ChatMessageBubble.displayName = "ChatMessageBubble";

export const ChatStream: React.FC<ChatStreamProps> = ({
  scrollContainerRef,
  contentWrapperRef,
  timeline,
  nodeById,
  isRunning,
  stepLimit,
  highlightedTaskId,
  highlightedTurnId = null,
  reserveTimelineSpace = false,
  rollupState = null,
  reasoningExpandedById = {},
  onToggleReasoning,
  onSubmitApproval,
  onSubmitBatchL2,
  onCancelTask,
  onContinueSteps,
  onSummarizeNow,
  onQuickPrompt,
}) => {
  const [rollupExpanded, setRollupExpanded] = useState(false);
  const rollupAnchorId = rollupState?.anchor_message_id || "";
  const rollupCount = rollupState?.rollup_count ?? 0;
  const rollupSummary = rollupState?.summary_text || "";

  return (
    <div
      ref={scrollContainerRef}
      data-testid="workbench-chat-stream"
      className={cn(
        "min-h-0 min-w-0 flex-1 overflow-y-auto overflow-x-hidden py-4 pl-3 sm:pl-5",
        reserveTimelineSpace ? "pr-11 sm:pr-12" : "pr-3 sm:pr-5"
      )}
    >
      <div
        ref={contentWrapperRef}
        className="mx-auto flex w-full max-w-4xl min-w-0 flex-col gap-4 pb-8"
      >
        {timeline.length === 0 && !isRunning ? (
          <div className="my-10 flex flex-col items-center justify-center rounded-2xl border border-dashed border-border bg-card/40 px-5 py-10 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-primary/30 bg-primary/15 text-primary">
              <Sparkles className="h-6 w-6" />
            </div>
            <h2 className="mt-4 text-base font-semibold text-foreground">
              AI 交互式多机排障工作台
            </h2>
            <p className="mt-1.5 max-w-md text-xs leading-relaxed text-muted-foreground">
              在顶栏绑定一台或多台服务器节点，输入自然语言故障现象。L1
              只读命令自动并发采集，L2 变更需人工确认，L3 毁灭性红线强制拦截。
            </p>
            <div className="mt-5 flex w-full max-w-lg flex-col gap-2">
              {QUICK_PROMPTS.map((prompt) => (
                <button
                  key={prompt}
                  type="button"
                  onClick={() => onQuickPrompt(prompt)}
                  className="rounded-lg border border-border bg-background/80 px-3 py-2.5 text-left text-xs text-muted-foreground transition-colors hover:border-primary/50 hover:text-foreground"
                >
                  {prompt}
                </button>
              ))}
            </div>
          </div>
        ) : (
          timeline.map((item) => {
            if (item.kind === "tool_group") {
              return (
                <ToolCallGroup
                  key={item.id}
                  groupId={item.groupKey}
                  cards={item.cards}
                  nodeById={nodeById}
                  highlightedTaskId={highlightedTaskId}
                  onSubmitApproval={onSubmitApproval}
                  onSubmitBatchL2={onSubmitBatchL2}
                  onCancelTask={onCancelTask}
                />
              );
            }

            const showRollupCheckpoint =
              Boolean(rollupAnchorId) && item.id === rollupAnchorId;

            const rollupDividerNode = showRollupCheckpoint ? (
              <div
                data-testid="rollup-checkpoint-divider"
                className="my-2 flex min-w-0 max-w-full flex-col gap-2"
              >
                <div className="flex items-center justify-center gap-2.5">
                  <span className="h-px flex-1 bg-border/80" />
                  <button
                    type="button"
                    onClick={() => setRollupExpanded((prev) => !prev)}
                    aria-expanded={rollupExpanded}
                    data-testid="rollup-checkpoint-toggle"
                    className="inline-flex min-h-[44px] items-center gap-1.5 rounded-full border border-border bg-muted/60 px-3 py-1.5 text-[11px] font-medium text-muted-foreground transition-colors hover:border-primary/40 hover:bg-accent hover:text-foreground sm:min-h-[30px] sm:py-1"
                  >
                    <Archive className="h-3.5 w-3.5 shrink-0 text-primary" />
                    <span>
                      以上早期对话已归档为运维检查点（第 {Math.max(1, rollupCount)}{" "}
                      次），原始记录完整保留
                    </span>
                    {rollupSummary &&
                      (rollupExpanded ? (
                        <ChevronUp className="h-3.5 w-3.5 shrink-0" />
                      ) : (
                        <ChevronDown className="h-3.5 w-3.5 shrink-0" />
                      ))}
                  </button>
                  <span className="h-px flex-1 bg-border/80" />
                </div>

                {rollupExpanded && rollupSummary && (
                  <div
                    data-testid="rollup-checkpoint-summary"
                    className="min-w-0 max-w-full overflow-hidden rounded-xl border border-border bg-card/85 p-3.5 text-xs shadow-sm"
                  >
                    <div className="mb-2 flex items-center justify-between border-b border-border/70 pb-1.5 text-[11px] font-semibold text-foreground">
                      <span className="inline-flex items-center gap-1.5">
                        <Archive className="h-3.5 w-3.5 text-primary" />
                        运维检查点归档摘要（第 {Math.max(1, rollupCount)} 次）
                      </span>
                      <span className="font-normal text-muted-foreground">
                        非破坏性归档 · 上方历史仍可正常查阅
                      </span>
                    </div>
                    <SafeMarkdown
                      content={rollupSummary}
                      size="sm"
                      highlightWarnings={false}
                    />
                  </div>
                )}
              </div>
            ) : null;

            return (
              <React.Fragment key={item.id}>
                {rollupDividerNode}
                <ChatMessageBubble
                  id={item.id}
                  role={item.role}
                  content={item.content}
                  reasoningContent={item.reasoningContent}
                  reasoningExpanded={Boolean(reasoningExpandedById[item.id])}
                  onToggleReasoning={onToggleReasoning}
                  isHighlighted={
                    item.role === "user" && highlightedTurnId === item.id
                  }
                  isStreaming={item.isStreaming}
                  isError={item.isError}
                  errorMessage={item.errorMessage}
                />
              </React.Fragment>
            );
          })
        )}

        {/* AI Thinking Indicator when Running without Delta Text Yet */}
        {isRunning &&
          !timeline.some((i) => i.kind === "message" && i.isStreaming) && (
            <div className="flex items-center gap-2 text-xs text-blue-400">
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
              <span>AI 正在推理并编排节点命令...</span>
            </div>
          )}

        {/* 15-Step Circuit Breaker Card */}
        {stepLimit.reached && (
          <StepLimitCard
            stepsUsed={stepLimit.stepsUsed}
            maxSteps={stepLimit.maxSteps}
            onContinue={onContinueSteps}
            onSummarize={onSummarizeNow}
          />
        )}
      </div>
    </div>
  );
};
