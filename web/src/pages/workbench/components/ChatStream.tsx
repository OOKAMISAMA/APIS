import React from "react";
import { Bot, Loader2, Sparkles, User } from "lucide-react";
import type { ApprovalDecisionRequest } from "@/lib/api";
import { StepLimitCard } from "@/pages/workbench/components/StepLimitCard";
import { ToolCallGroup } from "@/pages/workbench/components/ToolCallGroup";
import type {
  StepLimitState,
  TimelineItem,
  WorkbenchNode,
} from "@/pages/workbench/types";

interface ChatStreamProps {
  scrollContainerRef: React.RefObject<HTMLDivElement>;
  timeline: TimelineItem[];
  nodeById: Record<string, WorkbenchNode>;
  isRunning: boolean;
  stepLimit: StepLimitState;
  highlightedTaskId: string | null;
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

function renderInlineMarkdown(text: string): React.ReactNode {
  // Lightweight safe formatting for `code` and **bold** spans without HTML injection
  const parts = text.split(/(`[^`]+`|\*\*[^*]+\*\*)/g);
  return parts.map((part, i) => {
    if (part.startsWith("`") && part.endsWith("`") && part.length > 2) {
      return (
        <code
          key={i}
          className="break-all rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-blue-500 dark:text-blue-300"
        >
          {part.slice(1, -1)}
        </code>
      );
    }
    if (part.startsWith("**") && part.endsWith("**") && part.length > 4) {
      return (
        <strong key={i} className="font-semibold text-foreground">
          {part.slice(2, -2)}
        </strong>
      );
    }
    return <React.Fragment key={i}>{part}</React.Fragment>;
  });
}

export const ChatStream: React.FC<ChatStreamProps> = ({
  scrollContainerRef,
  timeline,
  nodeById,
  isRunning,
  stepLimit,
  highlightedTaskId,
  onSubmitApproval,
  onSubmitBatchL2,
  onCancelTask,
  onContinueSteps,
  onSummarizeNow,
  onQuickPrompt,
}) => {
  return (
    <div
      ref={scrollContainerRef}
      data-testid="workbench-chat-stream"
      className="min-h-0 min-w-0 flex-1 overflow-y-auto overflow-x-hidden px-3 py-4 sm:px-5"
    >
      <div className="mx-auto flex w-full max-w-4xl min-w-0 flex-col gap-4">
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

            // System Scope-Change / Auto-mode Divider
            if (item.role === "system") {
              return (
                <div
                  key={item.id}
                  data-testid="system-scope-divider"
                  className="flex items-center justify-center gap-3 py-1"
                >
                  <span className="h-px flex-1 bg-border/80" />
                  <span className="text-center font-mono text-[11px] text-muted-foreground">
                    {item.content}
                  </span>
                  <span className="h-px flex-1 bg-border/80" />
                </div>
              );
            }

            // User Bubble
            if (item.role === "user") {
              return (
                <div
                  key={item.id}
                  className="flex min-w-0 items-start justify-end gap-2.5"
                >
                  <div className="min-w-0 max-w-[85%] rounded-2xl rounded-tr-sm border border-primary/30 bg-primary/15 px-3.5 py-2.5 text-sm leading-relaxed text-foreground">
                    <div className="whitespace-pre-wrap break-words [overflow-wrap:anywhere]">
                      {item.content}
                    </div>
                  </div>
                  <div className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full border border-border bg-card text-muted-foreground">
                    <User className="h-3.5 w-3.5" />
                  </div>
                </div>
              );
            }

            // Assistant Bubble
            return (
              <div key={item.id} className="flex min-w-0 items-start gap-2.5">
                <div className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full border border-blue-500/35 bg-blue-500/15 text-blue-400">
                  <Bot className="h-3.5 w-3.5" />
                </div>
                <div className="min-w-0 flex-1 space-y-2 rounded-2xl rounded-tl-sm border border-border bg-card/85 px-3.5 py-2.5 text-sm leading-relaxed text-foreground">
                  {item.reasoningContent && (
                    <div className="rounded-md border border-border/70 bg-muted/40 px-2.5 py-1.5 text-xs text-muted-foreground whitespace-pre-wrap break-words [overflow-wrap:anywhere]">
                      {item.reasoningContent}
                    </div>
                  )}
                  <div className="whitespace-pre-wrap break-words [overflow-wrap:anywhere] text-[13px] leading-6">
                    {renderInlineMarkdown(item.content)}
                    {item.isStreaming && (
                      <span className="ml-1 inline-block h-3.5 w-1.5 animate-pulse bg-blue-400 align-middle" />
                    )}
                  </div>
                </div>
              </div>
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
