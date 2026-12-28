import React, {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import {
  AlertTriangle,
  EyeOff,
  ImagePlus,
  Loader2,
  RotateCcw,
  Send,
  ShieldAlert,
  Square,
  Upload,
  X,
} from "lucide-react";
import { cn } from "@/lib/utils";
import {
  extractFilesFromDataTransfer,
  extractImageFilesFromClipboard,
  formatFileSizeBytes,
  IMAGE_FILE_ACCEPT,
  MAX_ATTACHMENTS_PER_MESSAGE,
} from "@/pages/workbench/imageUpload";
import type { DraftAttachment } from "@/pages/workbench/types";

interface ChatComposerProps {
  disabled?: boolean;
  isRunning: boolean;
  isSending?: boolean;
  pendingApprovalsCount?: number;
  boundNodeCount: number;
  supportsVision: boolean;
  activeProviderLabel?: string;
  draftAttachments: DraftAttachment[];
  onAddFiles: (files: File[]) => void;
  onRemoveDraft: (localId: string) => void;
  onRetryDraft: (localId: string) => void;
  onPreviewDraft?: (draft: DraftAttachment) => void;
  onSend: (content: string) => void;
  onAbort: () => void;
}

const COMPOSER_MIN_HEIGHT_PX = 44;
const COMPOSER_MAX_HEIGHT_PX = 128; // Matches max-h-32 (8rem)

export const ChatComposer: React.FC<ChatComposerProps> = ({
  disabled = false,
  isRunning,
  isSending = false,
  pendingApprovalsCount = 0,
  boundNodeCount,
  supportsVision,
  activeProviderLabel,
  draftAttachments,
  onAddFiles,
  onRemoveDraft,
  onRetryDraft,
  onPreviewDraft,
  onSend,
  onAbort,
}) => {
  const [text, setText] = useState("");
  const [isDragging, setIsDragging] = useState(false);
  const dragDepthRef = useRef(0);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const textareaWrapperRef = useRef<HTMLDivElement | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  const syncTextareaHeight = useCallback(() => {
    const el = textareaRef.current;
    if (!el) return;

    el.style.height = `${COMPOSER_MIN_HEIGHT_PX}px`;

    if (text.length === 0) {
      el.style.overflowY = "hidden";
      return;
    }

    // Keep exact single-line baseline height when text fits in one line
    // to prevent 1px jumps under fractional display scaling or font metrics.
    if (el.scrollHeight <= el.clientHeight) {
      el.style.overflowY = "hidden";
      return;
    }

    const computed = window.getComputedStyle(el);
    const borderY =
      (parseFloat(computed.borderTopWidth) || 0) +
      (parseFloat(computed.borderBottomWidth) || 0);
    const contentHeight = Math.ceil(el.scrollHeight + borderY);
    const nextHeight = Math.min(
      Math.max(contentHeight, COMPOSER_MIN_HEIGHT_PX),
      COMPOSER_MAX_HEIGHT_PX
    );

    el.style.height = `${nextHeight}px`;
    el.style.overflowY =
      contentHeight > COMPOSER_MAX_HEIGHT_PX ? "auto" : "hidden";
  }, [text]);

  useLayoutEffect(() => {
    syncTextareaHeight();
  }, [syncTextareaHeight]);

  useEffect(() => {
    const wrapper = textareaWrapperRef.current;
    if (!wrapper || typeof ResizeObserver === "undefined") return undefined;

    let lastWidth = wrapper.clientWidth;
    const observer = new ResizeObserver((entries) => {
      const nextWidth = entries[0]?.contentRect.width ?? wrapper.clientWidth;
      if (Math.abs(nextWidth - lastWidth) < 0.5) return;
      lastWidth = nextWidth;
      syncTextareaHeight();
    });

    observer.observe(wrapper);
    return () => observer.disconnect();
  }, [syncTextareaHeight]);

  const readyDrafts = draftAttachments.filter((d) => d.status === "ready");
  const hasUploading = draftAttachments.some(
    (d) => d.status === "preparing" || d.status === "uploading"
  );
  const hasFailed = draftAttachments.some((d) => d.status === "error");
  const hasVisionMismatch = !supportsVision && readyDrafts.length > 0;
  const atAttachmentLimit =
    draftAttachments.length >= MAX_ATTACHMENTS_PER_MESSAGE;

  const hasPendingApprovals = pendingApprovalsCount > 0;

  const canSend =
    !disabled &&
    !isRunning &&
    !isSending &&
    !hasPendingApprovals &&
    !hasUploading &&
    !hasFailed &&
    !hasVisionMismatch &&
    (text.trim().length > 0 || readyDrafts.length > 0);

  const handleSubmit = (e?: React.FormEvent) => {
    e?.preventDefault();
    if (!canSend) return;
    onSend(text.trim());
    setText("");
  };

  const handlePaste = (e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    if (disabled || isRunning) return;
    const imageFiles = extractImageFilesFromClipboard(e.clipboardData);
    if (imageFiles.length === 0) return;

    const plainText = e.clipboardData?.getData("text/plain") ?? "";
    // For mixed text + image clipboard, let the text paste normally while uploading the image(s).
    if (!plainText) {
      e.preventDefault();
    }
    onAddFiles(imageFiles);
  };

  const handleDragEnter = (e: React.DragEvent<HTMLFormElement>) => {
    if (disabled || isRunning) return;
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    e.stopPropagation();
    dragDepthRef.current += 1;
    setIsDragging(true);
  };

  const handleDragOver = (e: React.DragEvent<HTMLFormElement>) => {
    if (disabled || isRunning) return;
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = supportsVision ? "copy" : "none";
  };

  const handleDragLeave = (e: React.DragEvent<HTMLFormElement>) => {
    if (!isDragging) return;
    e.preventDefault();
    e.stopPropagation();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) {
      setIsDragging(false);
    }
  };

  const handleDrop = (e: React.DragEvent<HTMLFormElement>) => {
    e.preventDefault();
    e.stopPropagation();
    dragDepthRef.current = 0;
    setIsDragging(false);
    if (disabled || isRunning) return;
    const files = extractFilesFromDataTransfer(e.dataTransfer);
    if (files.length > 0) {
      onAddFiles(files);
    }
  };

  const handleFileInputChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = e.target.files ? Array.from(e.target.files) : [];
    e.target.value = "";
    if (files.length > 0) {
      onAddFiles(files);
    }
  };

  const imageBtnDisabled =
    disabled || isRunning || !supportsVision || atAttachmentLimit;

  const imageBtnTitle = !supportsVision
    ? `当前模型${activeProviderLabel ? `（${activeProviderLabel}）` : ""}不支持视觉输入，请切换视觉模型或在设置中手动开启`
    : atAttachmentLimit
      ? `单条消息最多附加 ${MAX_ATTACHMENTS_PER_MESSAGE} 张图片`
      : `添加排障截图（PNG/JPEG/WebP，最多 ${MAX_ATTACHMENTS_PER_MESSAGE} 张，支持粘贴与拖拽）`;

  return (
    <form
      onSubmit={handleSubmit}
      onDragEnter={handleDragEnter}
      onDragOver={handleDragOver}
      onDragLeave={handleDragLeave}
      onDrop={handleDrop}
      data-testid="workbench-composer"
      className="relative shrink-0 border-t border-border bg-card/95 px-3 py-2.5 backdrop-blur sm:px-5"
    >
      {/* Drag-and-Drop Overlay */}
      {isDragging && (
        <div
          data-testid="composer-drop-overlay"
          className={cn(
            "pointer-events-none absolute inset-1.5 z-20 flex items-center justify-center gap-2 rounded-xl border-2 border-dashed backdrop-blur-[2px]",
            supportsVision
              ? "border-primary bg-primary/10 text-primary dark:border-blue-400 dark:bg-blue-500/15 dark:text-blue-200"
              : "border-amber-500/70 bg-amber-500/10 text-amber-700 dark:text-amber-300"
          )}
        >
          {supportsVision ? (
            <>
              <Upload className="h-4 w-4 shrink-0" />
              <span className="text-xs font-semibold">释放以添加排障截图</span>
            </>
          ) : (
            <>
              <EyeOff className="h-4 w-4 shrink-0" />
              <span className="text-xs font-semibold">
                当前模型不支持视觉输入，释放可查看切换提示
              </span>
            </>
          )}
        </div>
      )}

      <div className="mx-auto flex w-full max-w-4xl flex-col gap-2">
        {/* Soft pending-approval lock notice (draft preserved while awaiting decision) */}
        {hasPendingApprovals && (
          <div
            role="status"
            aria-live="polite"
            data-testid="composer-pending-approval-hint"
            className="flex items-center gap-1.5 rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-800 dark:text-amber-200"
          >
            <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
            <span>
              当前有 {pendingApprovalsCount} 条待审批命令，请先处理上方审批或拒绝后再发送新消息（输入草稿会自动保留）。
            </span>
          </div>
        )}

        {/* Draft Attachment Queue */}
        {draftAttachments.length > 0 && (
          <div
            data-testid="composer-draft-queue"
            className="flex flex-col gap-1.5 rounded-xl border border-border/80 bg-background/70 p-2"
          >
            <div className="flex flex-wrap items-start gap-2.5">
              {draftAttachments.map((draft) => {
                const isBusy =
                  draft.status === "preparing" || draft.status === "uploading";
                const isError = draft.status === "error";
                const isReady = draft.status === "ready";
                return (
                  <div
                    key={draft.localId}
                    data-testid={`composer-draft-item-${draft.localId}`}
                    data-draft-status={draft.status}
                    className={cn(
                      "group relative flex w-[132px] flex-col overflow-visible rounded-lg border bg-card transition-colors sm:w-[144px]",
                      isError
                        ? "border-rose-500/60 bg-rose-500/5"
                        : "border-border"
                    )}
                  >
                    {/* Thumbnail Area */}
                    <button
                      type="button"
                      disabled={!isReady || !onPreviewDraft}
                      onClick={() => {
                        if (isReady && onPreviewDraft) {
                          onPreviewDraft(draft);
                        }
                      }}
                      aria-label={
                        isReady
                          ? `预览待发送截图 ${draft.filename}`
                          : draft.filename
                      }
                      className={cn(
                        "relative h-[74px] w-full overflow-hidden rounded-t-lg bg-muted/60 text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                        isReady && onPreviewDraft
                          ? "cursor-zoom-in"
                          : "cursor-default"
                      )}
                    >
                      <img
                        src={draft.previewUrl}
                        alt={draft.filename}
                        className={cn(
                          "h-full w-full object-cover transition-opacity",
                          isBusy ? "opacity-55" : "opacity-100"
                        )}
                      />

                      {isBusy && (
                        <div className="absolute inset-0 flex flex-col items-center justify-center gap-1 bg-slate-950/45 text-[10px] font-medium text-white">
                          <Loader2 className="h-4 w-4 animate-spin" />
                          <span>
                            {draft.status === "preparing"
                              ? "处理中..."
                              : "上传中..."}
                          </span>
                        </div>
                      )}

                      {isError && (
                        <div className="absolute inset-0 flex flex-col items-center justify-center gap-1 bg-rose-950/65 px-1.5 text-center text-[10px] font-medium text-rose-100">
                          <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-rose-300" />
                          <span className="line-clamp-2 leading-tight">
                            {draft.error || "上传失败"}
                          </span>
                        </div>
                      )}
                    </button>

                    {/* Metadata / Retry Strip */}
                    <div className="flex items-center justify-between gap-1 px-1.5 py-1 text-[10px] text-muted-foreground">
                      <span
                        title={draft.filename}
                        className="min-w-0 flex-1 truncate font-mono"
                      >
                        {draft.filename}
                      </span>
                      {isError ? (
                        <button
                          type="button"
                          onClick={() => onRetryDraft(draft.localId)}
                          data-testid={`composer-draft-retry-${draft.localId}`}
                          className="inline-flex shrink-0 items-center gap-0.5 rounded px-1 py-0.5 font-medium text-rose-600 hover:bg-rose-500/15 dark:text-rose-300"
                        >
                          <RotateCcw className="h-3 w-3" />
                          <span>重试</span>
                        </button>
                      ) : (
                        <span className="shrink-0 font-mono opacity-80">
                          {formatFileSizeBytes(draft.sizeBytes)}
                        </span>
                      )}
                    </div>

                    {/* Remove / Cancel Button (>= 44x44px hit target on mobile < 768px) */}
                    <button
                      type="button"
                      onClick={() => onRemoveDraft(draft.localId)}
                      aria-label={
                        isBusy
                          ? `取消上传 ${draft.filename}`
                          : `移除截图 ${draft.filename}`
                      }
                      data-testid={`composer-draft-remove-${draft.localId}`}
                      className="absolute -right-2 -top-2 z-10 inline-flex min-h-[44px] min-w-[44px] items-start justify-end p-0.5 focus:outline-none md:min-h-[24px] md:min-w-[24px] md:items-center md:justify-center md:p-0"
                    >
                      <span className="inline-flex h-6 w-6 items-center justify-center rounded-full border border-border bg-card/95 text-muted-foreground shadow-sm transition-colors hover:border-rose-500/50 hover:bg-rose-500/15 hover:text-rose-600 dark:hover:text-rose-300">
                        <X className="h-3.5 w-3.5" />
                      </span>
                    </button>
                  </div>
                );
              })}
            </div>

            {hasVisionMismatch && (
              <div
                role="alert"
                className="flex items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-700 dark:text-amber-300"
              >
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                <span>
                  当前模型不支持图片输入，请切换视觉模型或移除上述待发截图后再发送。
                </span>
              </div>
            )}

            {/* Subtle Privacy Boundary Notice */}
            <div
              data-testid="composer-vision-privacy-hint"
              className="flex items-start gap-1.5 px-0.5 text-[11px] leading-snug text-muted-foreground"
            >
              <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
              <span>
                截图将以原图发送给当前模型，文本脱敏不作用于图片像素，请勿上传含明文密钥或密码的截屏。
              </span>
            </div>
          </div>
        )}

        {/* Main Input Toolbar Row */}
        <div className="flex items-end gap-2">
          {/* Hidden File Input */}
          <input
            ref={fileInputRef}
            type="file"
            accept={IMAGE_FILE_ACCEPT}
            multiple
            onChange={handleFileInputChange}
            data-testid="composer-image-file-input"
            className="hidden"
          />

          {/* Image Picker Button (>= 44x44px touch target on mobile) */}
          <button
            type="button"
            disabled={imageBtnDisabled}
            onClick={() => fileInputRef.current?.click()}
            title={imageBtnTitle}
            aria-label={imageBtnTitle}
            data-testid="composer-image-picker-btn"
            className={cn(
              "inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-xl border border-input bg-background text-muted-foreground transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
              imageBtnDisabled
                ? "cursor-not-allowed opacity-45"
                : "hover:border-primary/50 hover:bg-accent hover:text-foreground"
            )}
          >
            <ImagePlus className="h-4 w-4 shrink-0" />
          </button>

          <div ref={textareaWrapperRef} className="min-w-0 flex-1">
            <textarea
              ref={textareaRef}
              value={text}
              onChange={(e) => setText(e.target.value)}
              onPaste={handlePaste}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !e.shiftKey) {
                  e.preventDefault();
                  handleSubmit();
                }
              }}
              rows={1}
              disabled={disabled || (isRunning && !hasPendingApprovals)}
              placeholder={
                hasPendingApprovals
                  ? "可先起草下一条消息，处理完上方待审批命令后即可发送..."
                  : readyDrafts.length > 0
                  ? "可补充故障说明，或直接按 Enter 仅发送截图..."
                  : boundNodeCount === 0
                    ? supportsVision
                      ? "请先在顶栏绑定节点，或直接描述故障现象 / Ctrl+V 粘贴截图..."
                      : "请先在顶栏绑定节点，或直接描述故障现象..."
                    : supportsVision
                      ? "描述故障现象、追问或 Ctrl+V 粘贴排障截图...（Enter 发送，Shift+Enter 换行）"
                      : "描述故障现象或追问...（Enter 发送，Shift+Enter 换行）"
              }
              data-testid="workbench-chat-input"
              className="block max-h-32 min-h-[44px] w-full resize-none overflow-y-hidden rounded-xl border border-input bg-background px-3.5 py-[10px] text-sm leading-[22px] text-foreground placeholder:truncate placeholder:text-muted-foreground focus:border-primary focus:outline-none disabled:opacity-60"
            />
          </div>

          {isRunning ? (
            <button
              type="button"
              onClick={onAbort}
              data-testid="workbench-abort-btn"
              className="inline-flex h-11 shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-xl border border-transparent bg-rose-600 px-4 text-xs font-bold leading-none text-white shadow-sm transition-colors hover:bg-rose-500 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              <Square className="h-3.5 w-3.5 shrink-0 fill-current" />
              <span className="hidden sm:inline">停止生成并中止命令</span>
              <span className="sm:hidden">中止</span>
            </button>
          ) : (
            <button
              type="submit"
              disabled={!canSend}
              data-testid="workbench-send-btn"
              className="inline-flex h-11 shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-xl border border-transparent bg-primary px-4 text-xs font-semibold leading-none text-primary-foreground shadow-sm transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-45"
            >
              {isSending ? (
                <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin" />
              ) : (
                <Send className="h-3.5 w-3.5 shrink-0" />
              )}
              <span>发送</span>
            </button>
          )}
        </div>
      </div>
    </form>
  );
};
