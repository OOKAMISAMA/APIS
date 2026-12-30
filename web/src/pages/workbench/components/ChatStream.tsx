import React, { memo, useCallback, useMemo, useState } from "react";
import {
  AlertTriangle,
  Archive,
  Bot,
  ChevronDown,
  ChevronUp,
  GitBranch,
  ImageOff,
  Loader2,
  RotateCcw,
  Sparkles,
  User,
  ZoomIn,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import { cn } from "@/lib/utils";
import type {
  ApprovalDecisionRequest,
  CommandExecutionDTO,
  MessageAttachment,
  SessionRollupStateDTO,
  TriageHandoffContextMeta,
} from "@/lib/api";
import type { ForkAnchorTarget } from "@/pages/workbench/components/ForkSessionModal";
import type { LightboxImageItem } from "@/pages/workbench/components/ImageLightbox";
import { LogAttachmentCard } from "@/pages/workbench/components/LogAttachmentCard";
import { ReasoningPanel } from "@/pages/workbench/components/ReasoningPanel";
import { StepLimitCard } from "@/pages/workbench/components/StepLimitCard";
import { ToolCallGroup } from "@/pages/workbench/components/ToolCallGroup";
import { TriageHandoffCard } from "@/pages/workbench/components/TriageHandoffCard";
import { isLogAttachment } from "@/pages/workbench/attachmentUpload";
import { computeImageBoxSize } from "@/pages/workbench/imageUpload";
import { extractHandoffMetaFromMessage } from "@/pages/workbench/subagentToolCard";
import type { ReasoningExpandedMap } from "@/pages/workbench/timelineHelpers";
import type {
  ForceExpandTaskSignal,
  ReviewingApprovalItem,
  StepLimitState,
  TimelineItem,
  WorkbenchNode,
} from "@/pages/workbench/types";
import type { PendingApprovalItem } from "@/utils/approvalDockHelpers";

interface ChatStreamProps {
  scrollContainerRef: React.RefObject<HTMLDivElement>;
  contentWrapperRef?: React.RefObject<HTMLDivElement>;
  timeline: TimelineItem[];
  nodeById: Record<string, WorkbenchNode>;
  isRunning: boolean;
  stepLimit: StepLimitState;
  highlightedTaskId: string | null;
  highlightedTaskTone?: "primary" | "amber";
  highlightedTurnId?: string | null;
  highlightedMessageId?: string | null;
  forceExpandTask?: ForceExpandTaskSignal | null;
  pendingApprovalById?: Record<string, PendingApprovalItem>;
  reviewingApprovalsByKey?: Readonly<Record<string, ReviewingApprovalItem>>;
  selectedDockApprovalId?: string | null;
  onFocusApprovalInDock?: (approvalId: string) => void;
  reserveTimelineSpace?: boolean;
  rollupState?: SessionRollupStateDTO | null;
  reasoningExpandedById?: ReasoningExpandedMap;
  onToggleReasoning?: (messageId: string) => void;
  localPreviewUrlByAttachmentId?: Record<string, string>;
  onRemotePreviewLoaded?: (attachmentId: string) => void;
  onOpenLightbox?: (items: LightboxImageItem[], initialIndex: number) => void;
  onOpenLogPreview?: (attachment: MessageAttachment) => void;
  onOpenLogPreviewById?: (
    attachmentId: string,
    options?: {
      filename?: string;
      highlightStartLine?: number;
      highlightEndLine?: number;
    }
  ) => void;
  onSubmitApproval: (
    taskId: string,
    decision: ApprovalDecisionRequest
  ) => Promise<void>;
  onCancelTask: (taskId: string) => Promise<void>;
  onOpenExecutionSnapshot?: (exec: CommandExecutionDTO) => void;
  onOpenEvidenceExecId?: (execId: string) => void;
  onContinueSteps: () => void;
  onSummarizeNow: () => void;
  onQuickPrompt: (prompt: string) => void;
  forkableMessageIds?: Set<string>;
  toolGroupBoundaryByGroupKey?: Record<string, string>;
  messageCountByBoundaryId?: Record<string, number>;
  forkDisabled?: boolean;
  forkDisabledReason?: string;
  onRequestFork?: (anchor: ForkAnchorTarget) => void;
}

const QUICK_PROMPTS = [
  "检查当前绑定节点的 CPU、内存与磁盘使用率，定位异常进程",
  "排查 Nginx 502 错误日志与上游端口监听连通性",
  "查看最近 50 行系统服务报错日志并给出修复建议",
];

interface AttachmentTileProps {
  attachment: MessageAttachment;
  localPreviewUrl?: string;
  isSingle: boolean;
  onRemoteLoaded?: (attachmentId: string) => void;
  onClick: () => void;
}

const AttachmentTile: React.FC<AttachmentTileProps> = memo(
  ({ attachment, localPreviewUrl, isSingle, onRemoteLoaded, onClick }) => {
    const [remoteLoaded, setRemoteLoaded] = useState(false);
    const [loadError, setLoadError] = useState(false);
    const [retryNonce, setRetryNonce] = useState(0);

    const singleBox = useMemo(
      () =>
        isSingle
          ? computeImageBoxSize(attachment.width, attachment.height)
          : null,
      [attachment.height, attachment.width, isSingle]
    );

    const remoteSrc =
      retryNonce > 0 ? `${attachment.url}?_r=${retryNonce}` : attachment.url;
    const hasLocalFallback = Boolean(localPreviewUrl) && !remoteLoaded && !loadError;

    const handleLoad = useCallback(() => {
      setRemoteLoaded(true);
      setLoadError(false);
      onRemoteLoaded?.(attachment.id);
    }, [attachment.id, onRemoteLoaded]);

    const handleError = useCallback(() => {
      setLoadError(true);
    }, []);

    const handleRetry = useCallback((e: React.MouseEvent) => {
      e.stopPropagation();
      setLoadError(false);
      setRemoteLoaded(false);
      setRetryNonce((n) => n + 1);
    }, []);

    const containerStyle: React.CSSProperties | undefined = singleBox
      ? {
          width: `${singleBox.width}px`,
          maxWidth: "100%",
          aspectRatio: `${singleBox.width} / ${singleBox.height}`,
        }
      : undefined;

    return (
      <div
        data-testid={`message-attachment-${attachment.id}`}
        data-attachment-loaded={remoteLoaded || hasLocalFallback ? "true" : "false"}
        style={containerStyle}
        className={cn(
          "group relative overflow-hidden rounded-xl border border-border/80 bg-muted/60",
          !isSingle && "aspect-[4/3] w-full"
        )}
      >
        {loadError ? (
          <div
            data-testid={`message-attachment-error-${attachment.id}`}
            className="flex h-full w-full flex-col items-center justify-center gap-1.5 bg-muted/80 p-2.5 text-center text-muted-foreground"
          >
            <ImageOff className="h-5 w-5 shrink-0 opacity-75" />
            <span className="text-[11px] font-medium text-foreground">
              图片无法加载
            </span>
            {attachment.filename && (
              <span className="max-w-full truncate font-mono text-[10px]">
                {attachment.filename}
              </span>
            )}
            <button
              type="button"
              onClick={handleRetry}
              className="mt-0.5 inline-flex min-h-[32px] items-center gap-1 rounded-md border border-border bg-background px-2 py-1 text-[11px] font-medium text-foreground transition-colors hover:bg-accent"
            >
              <RotateCcw className="h-3 w-3" />
              <span>重试</span>
            </button>
          </div>
        ) : (
          <button
            type="button"
            onClick={onClick}
            aria-label={`放大查看图片 ${attachment.filename || attachment.id}`}
            className="relative block h-full w-full cursor-zoom-in focus:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            {/* Zero-CLS Pulsing Skeleton (hidden immediately when optimistic local blob is available) */}
            {!remoteLoaded && !hasLocalFallback && (
              <div
                aria-hidden="true"
                className="absolute inset-0 animate-pulse bg-muted"
              />
            )}

            {/* Optimistic Local Blob Preview Layer (prevents post-send skeleton flicker) */}
            {hasLocalFallback && localPreviewUrl && (
              <img
                src={localPreviewUrl}
                alt={attachment.filename || "排障截图"}
                className="absolute inset-0 h-full w-full object-cover"
              />
            )}

            {/* Remote Authenticated Image Layer */}
            <img
              key={`${attachment.id}-${retryNonce}`}
              src={remoteSrc}
              alt={attachment.filename || "排障截图"}
              loading="lazy"
              decoding="async"
              onLoad={handleLoad}
              onError={handleError}
              className={cn(
                "h-full w-full object-cover transition-opacity duration-200",
                remoteLoaded ? "opacity-100" : "opacity-0"
              )}
            />

            {/* Hover Zoom Indicator & Resolution Badge */}
            <div className="pointer-events-none absolute inset-0 flex items-end justify-between bg-gradient-to-t from-slate-950/45 via-transparent to-transparent p-1.5 opacity-0 transition-opacity group-hover:opacity-100">
              {attachment.width > 0 && attachment.height > 0 ? (
                <span className="rounded bg-slate-950/70 px-1.5 py-0.5 font-mono text-[10px] text-slate-100">
                  {attachment.width}×{attachment.height}
                </span>
              ) : (
                <span />
              )}
              <span className="inline-flex h-6 w-6 items-center justify-center rounded-full bg-slate-950/70 text-white">
                <ZoomIn className="h-3.5 w-3.5" />
              </span>
            </div>
          </button>
        )}
      </div>
    );
  }
);

AttachmentTile.displayName = "AttachmentTile";

interface ChatMessageBubbleProps {
  id: string;
  role: "user" | "assistant" | "system";
  content: string;
  attachments?: MessageAttachment[];
  handoff?: TriageHandoffContextMeta | null;
  toolCallsJson?: string;
  nodeById?: Record<string, WorkbenchNode>;
  onOpenEvidenceExecId?: (execId: string) => void;
  reasoningContent?: string;
  reasoningExpanded: boolean;
  onToggleReasoning?: (messageId: string) => void;
  localPreviewUrlByAttachmentId?: Record<string, string>;
  onRemotePreviewLoaded?: (attachmentId: string) => void;
  onOpenLightbox?: (items: LightboxImageItem[], initialIndex: number) => void;
  onOpenLogPreview?: (attachment: MessageAttachment) => void;
  isHighlighted?: boolean;
  isStreaming?: boolean;
  isError?: boolean;
  errorMessage?: string;
  createdAt?: string;
  canFork?: boolean;
  forkMessageCount?: number;
  forkDisabled?: boolean;
  forkDisabledReason?: string;
  onRequestFork?: (anchor: ForkAnchorTarget) => void;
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
    attachments,
    handoff,
    toolCallsJson,
    nodeById,
    onOpenEvidenceExecId,
    reasoningContent,
    reasoningExpanded,
    onToggleReasoning,
    localPreviewUrlByAttachmentId,
    onRemotePreviewLoaded,
    onOpenLightbox,
    onOpenLogPreview,
    isHighlighted = false,
    isStreaming,
    isError,
    errorMessage,
    createdAt,
    canFork = false,
    forkMessageCount,
    forkDisabled = false,
    forkDisabledReason,
    onRequestFork,
  }) => {
    const handleToggleReasoning = useCallback(() => {
      onToggleReasoning?.(id);
    }, [id, onToggleReasoning]);

    const showForkButton = Boolean(canFork && !isStreaming && onRequestFork);

    const imageAttachments = useMemo(
      () => (attachments ?? []).filter((att) => !isLogAttachment(att)),
      [attachments]
    );
    const logAttachments = useMemo(
      () => (attachments ?? []).filter((att) => isLogAttachment(att)),
      [attachments]
    );

    const handleTriggerFork = useCallback(() => {
      if (!showForkButton || forkDisabled || !onRequestFork) return;
      const preview =
        content.trim() ||
        (logAttachments.length > 0 && imageAttachments.length === 0
          ? `[${logAttachments.length} 份日志附件]`
          : attachments && attachments.length > 0
            ? `[${attachments.length} 个附件]`
            : reasoningContent?.trim() || "(系统消息)");
      onRequestFork({
        messageId: id,
        role,
        previewText: preview,
        messageCount: forkMessageCount,
        createdAt,
      });
    }, [
      attachments,
      content,
      createdAt,
      forkDisabled,
      forkMessageCount,
      id,
      imageAttachments.length,
      logAttachments.length,
      onRequestFork,
      reasoningContent,
      role,
      showForkButton,
    ]);

    const handleOpenAttachment = useCallback(
      (index: number) => {
        if (imageAttachments.length === 0 || !onOpenLightbox) return;
        const lightboxItems: LightboxImageItem[] = imageAttachments.map(
          (att) => ({
            id: att.id,
            src: localPreviewUrlByAttachmentId?.[att.id] || att.url,
            downloadUrl: att.url,
            filename: att.filename,
            mimeType: att.mime_type,
            width: att.width,
            height: att.height,
            sizeBytes: att.size_bytes,
          })
        );
        onOpenLightbox(lightboxItems, index);
      },
      [imageAttachments, localPreviewUrlByAttachmentId, onOpenLightbox]
    );

    // System Scope-Change / Auto-mode Divider or Verified Handoff Context Card
    if (role === "system") {
      const verifiedHandoff = extractHandoffMetaFromMessage({
        role: "system",
        handoff,
        tool_calls_json: toolCallsJson,
      });
      if (verifiedHandoff) {
        return (
          <div className="space-y-1.5">
            <TriageHandoffCard
              handoff={verifiedHandoff}
              nodeById={nodeById ?? {}}
              onOpenEvidenceExecId={onOpenEvidenceExecId}
            />
            {showForkButton && (
              <div className="flex justify-end">
                <button
                  type="button"
                  disabled={forkDisabled}
                  onClick={handleTriggerFork}
                  title={
                    forkDisabled
                      ? forkDisabledReason || "当前状态暂不可分叉"
                      : "从此交接消息处分叉新会话"
                  }
                  data-testid={`fork-message-btn-${id}`}
                  className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border/80 bg-background/80 px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:border-primary/50 hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[26px] md:px-2 md:text-[11px]"
                >
                  <GitBranch className="h-3.5 w-3.5 shrink-0 md:h-3 md:w-3" />
                  <span>分叉</span>
                </button>
              </div>
            )}
          </div>
        );
      }
      return (
        <div
          data-testid="system-scope-divider"
          className="flex flex-wrap items-center justify-center gap-2 py-1"
        >
          <span className="h-px flex-1 bg-border/80" />
          <span className="text-center font-mono text-[11px] text-muted-foreground">
            {content}
          </span>
          {showForkButton && (
            <button
              type="button"
              disabled={forkDisabled}
              onClick={handleTriggerFork}
              title={
                forkDisabled
                  ? forkDisabledReason || "当前状态暂不可分叉"
                  : "从此系统边界分叉新会话"
              }
              data-testid={`fork-message-btn-${id}`}
              className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border/80 bg-background/80 px-2 text-xs font-medium text-muted-foreground transition-colors hover:border-primary/50 hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[24px] md:px-1.5 md:text-[10px]"
            >
              <GitBranch className="h-3 w-3 shrink-0" />
              <span>分叉</span>
            </button>
          )}
          <span className="h-px flex-1 bg-border/80" />
        </div>
      );
    }

    // User Bubble
    if (role === "user") {
      const hasImages = imageAttachments.length > 0;
      const hasLogs = logAttachments.length > 0;
      const hasText = content.trim().length > 0;
      const imgCount = imageAttachments.length;

      return (
        <div
          data-turn-id={id}
          data-message-id={id}
          data-testid={`chat-user-turn-${id}`}
          data-turn-highlighted={isHighlighted ? "true" : "false"}
          className="group/msg flex min-w-0 scroll-mt-5 items-start justify-end gap-2.5"
        >
          <div className="flex min-w-0 max-w-[85%] flex-col items-end gap-1">
            <div
              className={cn(
                "min-w-0 max-w-full rounded-2xl rounded-tr-sm border border-primary/30 bg-primary/15 text-sm leading-relaxed text-foreground transition-shadow duration-300",
                hasImages && !hasLogs && !hasText
                  ? "p-2"
                  : "space-y-2 px-3.5 py-2.5",
                isHighlighted && "apis-turn-highlight"
              )}
            >
              {hasImages && (
                <div
                  data-testid={`chat-user-attachments-${id}`}
                  className={cn(
                    imgCount === 1
                      ? "max-w-full"
                      : imgCount === 2
                        ? "grid w-[340px] max-w-full grid-cols-2 gap-1.5"
                        : "grid w-[380px] max-w-full grid-cols-2 gap-1.5"
                  )}
                >
                  {imageAttachments.map((att, idx) => (
                    <AttachmentTile
                      key={att.id}
                      attachment={att}
                      localPreviewUrl={localPreviewUrlByAttachmentId?.[att.id]}
                      isSingle={imgCount === 1}
                      onRemoteLoaded={onRemotePreviewLoaded}
                      onClick={() => handleOpenAttachment(idx)}
                    />
                  ))}
                </div>
              )}
              {hasLogs && (
                <div
                  data-testid={`chat-user-log-attachments-${id}`}
                  className="flex w-[340px] max-w-full flex-col gap-1.5"
                >
                  {logAttachments.map((att) => (
                    <LogAttachmentCard
                      key={att.id}
                      attachment={att}
                      onOpenPreview={onOpenLogPreview}
                    />
                  ))}
                </div>
              )}
              {hasText && (
                <div className="whitespace-pre-wrap break-words [overflow-wrap:anywhere]">
                  {content}
                </div>
              )}
            </div>
            {showForkButton && (
              <button
                type="button"
                disabled={forkDisabled}
                onClick={handleTriggerFork}
                title={
                  forkDisabled
                    ? forkDisabledReason || "当前状态暂不可分叉"
                    : "从此消息处分叉新会话"
                }
                data-testid={`fork-message-btn-${id}`}
                className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border/70 bg-background/80 px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:border-primary/50 hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[26px] md:border-transparent md:bg-transparent md:px-2 md:text-[11px] md:opacity-75 md:hover:border-border/80 md:hover:bg-accent md:group-hover/msg:opacity-100"
              >
                <GitBranch className="h-3.5 w-3.5 shrink-0 md:h-3 md:w-3" />
                <span>分叉</span>
              </button>
            )}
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
        data-message-highlighted={isHighlighted ? "true" : "false"}
        data-testid={
          isError
            ? "assistant-error-bubble"
            : isReasoningOnly
              ? "assistant-reasoning-only-bubble"
              : "assistant-message-bubble"
        }
        className="group/msg flex min-w-0 scroll-mt-5 items-start gap-2.5"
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
        <div className="flex min-w-0 flex-1 flex-col gap-1">
          <div
            className={cn(
              "min-w-0 space-y-2 rounded-2xl rounded-tl-sm border bg-card/85 px-3.5 py-2.5 text-sm leading-relaxed text-foreground transition-shadow duration-300",
              isError ? "border-rose-500/40" : "border-border",
              isHighlighted && "apis-message-highlight"
            )}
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
          {showForkButton && (
            <div className="flex items-center justify-start">
              <button
                type="button"
                disabled={forkDisabled}
                onClick={handleTriggerFork}
                title={
                  forkDisabled
                    ? forkDisabledReason || "当前状态暂不可分叉"
                    : "从此回复处分叉新会话"
                }
                data-testid={`fork-message-btn-${id}`}
                className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border/70 bg-background/80 px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:border-primary/50 hover:bg-accent hover:text-foreground disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[26px] md:border-transparent md:bg-transparent md:px-2 md:text-[11px] md:opacity-75 md:hover:border-border/80 md:hover:bg-accent md:group-hover/msg:opacity-100"
              >
                <GitBranch className="h-3.5 w-3.5 shrink-0 md:h-3 md:w-3" />
                <span>从此处分叉</span>
              </button>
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
  highlightedTaskTone = "amber",
  highlightedTurnId = null,
  highlightedMessageId = null,
  forceExpandTask = null,
  pendingApprovalById,
  reviewingApprovalsByKey,
  selectedDockApprovalId = null,
  onFocusApprovalInDock,
  reserveTimelineSpace = false,
  rollupState = null,
  reasoningExpandedById = {},
  onToggleReasoning,
  localPreviewUrlByAttachmentId,
  onRemotePreviewLoaded,
  onOpenLightbox,
  onOpenLogPreview,
  onOpenLogPreviewById,
  onSubmitApproval,
  onCancelTask,
  onOpenExecutionSnapshot,
  onOpenEvidenceExecId,
  onContinueSteps,
  onSummarizeNow,
  onQuickPrompt,
  forkableMessageIds,
  toolGroupBoundaryByGroupKey,
  messageCountByBoundaryId,
  forkDisabled = false,
  forkDisabledReason,
  onRequestFork,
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
              const groupForkBoundaryId =
                toolGroupBoundaryByGroupKey?.[item.groupKey];
              return (
                <ToolCallGroup
                  key={item.id}
                  groupId={item.groupKey}
                  cards={item.cards}
                  nodeById={nodeById}
                  highlightedTaskId={highlightedTaskId}
                  highlightedTaskTone={highlightedTaskTone}
                  forceExpandTask={forceExpandTask}
                  pendingApprovalById={pendingApprovalById}
                  reviewingApprovalsByKey={reviewingApprovalsByKey}
                  selectedDockApprovalId={selectedDockApprovalId}
                  onFocusApprovalInDock={onFocusApprovalInDock}
                  onSubmitApproval={onSubmitApproval}
                  onCancelTask={onCancelTask}
                  onOpenExecutionSnapshot={onOpenExecutionSnapshot}
                  onOpenLogPreviewById={onOpenLogPreviewById}
                  forkBoundaryMessageId={groupForkBoundaryId}
                  forkMessageCount={
                    groupForkBoundaryId
                      ? messageCountByBoundaryId?.[groupForkBoundaryId]
                      : undefined
                  }
                  forkDisabled={forkDisabled}
                  forkDisabledReason={forkDisabledReason}
                  onRequestFork={onRequestFork}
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
                    className="inline-flex min-h-[44px] items-center gap-1.5 rounded-full border border-border bg-muted/60 px-3 py-1.5 text-[11px] font-medium text-muted-foreground transition-colors hover:border-primary/40 hover:bg-accent hover:text-foreground md:min-h-[30px] md:py-1"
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
                  attachments={item.attachments}
                  handoff={item.handoff}
                  toolCallsJson={item.toolCallsJson}
                  nodeById={nodeById}
                  onOpenEvidenceExecId={onOpenEvidenceExecId}
                  reasoningContent={item.reasoningContent}
                  reasoningExpanded={Boolean(reasoningExpandedById[item.id])}
                  onToggleReasoning={onToggleReasoning}
                  localPreviewUrlByAttachmentId={localPreviewUrlByAttachmentId}
                  onRemotePreviewLoaded={onRemotePreviewLoaded}
                  onOpenLightbox={onOpenLightbox}
                  onOpenLogPreview={onOpenLogPreview}
                  isHighlighted={
                    item.role === "user"
                      ? highlightedTurnId === item.id ||
                        highlightedMessageId === item.id
                      : item.role === "assistant" &&
                        highlightedMessageId === item.id
                  }
                  isStreaming={item.isStreaming}
                  isError={item.isError}
                  errorMessage={item.errorMessage}
                  createdAt={item.createdAt}
                  canFork={Boolean(forkableMessageIds?.has(item.id))}
                  forkMessageCount={messageCountByBoundaryId?.[item.id]}
                  forkDisabled={forkDisabled}
                  forkDisabledReason={forkDisabledReason}
                  onRequestFork={onRequestFork}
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
