import React, {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import {
  AlertTriangle,
  FileText,
  Loader2,
  Paperclip,
  Plus,
  RotateCcw,
  Send,
  Server,
  ShieldAlert,
  Square,
  Undo2,
  Upload,
  X,
} from "lucide-react";
import { cn } from "@/lib/utils";
import {
  countTextLines,
  extractClipboardFiles,
  getAttachmentFileAccept,
  shouldConvertPasteToLogFile,
} from "@/pages/workbench/attachmentUpload";
import {
  extractFilesFromDataTransfer,
  formatFileSizeBytes,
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
  onAddPastedLog?: (rawText: string) => Promise<string | null>;
  onRevertPasteToText?: (localId: string) => Promise<string | null>;
  onRemoveDraft: (localId: string) => void;
  onRetryDraft: (localId: string) => void;
  onPreviewDraft?: (draft: DraftAttachment) => void;
  onOpenAddNode?: () => void;
  onSend: (content: string) => void;
  onAbort: () => void;
}

interface PasteUndoBannerState {
  localId: string;
  lineCount: number;
  charCount: number;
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
  onAddPastedLog,
  onRevertPasteToText,
  onRemoveDraft,
  onRetryDraft,
  onPreviewDraft,
  onOpenAddNode,
  onSend,
  onAbort,
}) => {
  const [text, setText] = useState("");
  const [isDragging, setIsDragging] = useState(false);
  const [pasteUndo, setPasteUndo] = useState<PasteUndoBannerState | null>(null);
  const dragDepthRef = useRef(0);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const textareaWrapperRef = useRef<HTMLDivElement | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  // Automatically dismiss Paste-to-File undo strip when its draft is removed or sent.
  useEffect(() => {
    if (!pasteUndo) return;
    if (!draftAttachments.some((d) => d.localId === pasteUndo.localId)) {
      setPasteUndo(null);
    }
  }, [draftAttachments, pasteUndo]);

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
  const hasImageDrafts = draftAttachments.some((d) => d.kind === "image");
  // Only image drafts require vision capability; log drafts work on every model.
  const hasVisionMismatch =
    !supportsVision && readyDrafts.some((d) => d.kind === "image");
  const atAttachmentLimit =
    draftAttachments.length >= MAX_ATTACHMENTS_PER_MESSAGE;

  const hasPendingApprovals = pendingApprovalsCount > 0;
  // Allow pre-uploading drafts & Paste-to-File while waiting on pending approvals.
  const isDraftLocked = disabled || (isRunning && !hasPendingApprovals);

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
    setPasteUndo(null);
  };

  const handleRevertPaste = useCallback(async () => {
    if (!pasteUndo || !onRevertPasteToText) return;
    const targetId = pasteUndo.localId;
    setPasteUndo(null);
    const restored = await onRevertPasteToText(targetId);
    if (restored) {
      setText((prev) => (prev ? `${prev}\n${restored}` : restored));
      textareaRef.current?.focus();
    }
  }, [onRevertPasteToText, pasteUndo]);

  const handlePaste = (e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    if (isDraftLocked) return;

    const pastedFiles = extractClipboardFiles(e.clipboardData);
    const plainText = e.clipboardData?.getData("text/plain") ?? "";

    if (pastedFiles.length > 0) {
      // For mixed text + file clipboard, let text paste normally while uploading files.
      if (!plainText) {
        e.preventDefault();
      }
      onAddFiles(pastedFiles);
      return;
    }

    if (
      plainText &&
      onAddPastedLog &&
      !atAttachmentLimit &&
      shouldConvertPasteToLogFile(plainText)
    ) {
      e.preventDefault();
      const lineCount = countTextLines(plainText);
      const charCount = plainText.length;
      void onAddPastedLog(plainText).then((localId) => {
        if (localId) {
          setPasteUndo({ localId, lineCount, charCount });
        }
      });
    }
  };

  const handleDragEnter = (e: React.DragEvent<HTMLFormElement>) => {
    if (isDraftLocked) return;
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    e.stopPropagation();
    dragDepthRef.current += 1;
    setIsDragging(true);
  };

  const handleDragOver = (e: React.DragEvent<HTMLFormElement>) => {
    if (isDraftLocked) return;
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = "copy";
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
    if (isDraftLocked) return;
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

  const attachBtnDisabled = isDraftLocked || atAttachmentLimit;

  const attachBtnTitle = atAttachmentLimit
    ? `单条消息最多附加 ${MAX_ATTACHMENTS_PER_MESSAGE} 个附件`
    : supportsVision
      ? `添加截图或日志文件（最多 ${MAX_ATTACHMENTS_PER_MESSAGE} 个，支持拖拽与粘贴长日志自动转文件）`
      : `添加日志文件（当前模型${activeProviderLabel ? ` ${activeProviderLabel}` : ""}暂不支持图片，纯文本日志可直接上传）`;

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
          className="pointer-events-none absolute inset-1.5 z-20 flex items-center justify-center gap-2 rounded-xl border-2 border-dashed border-primary bg-primary/10 text-primary backdrop-blur-[2px] dark:border-blue-400 dark:bg-blue-500/15 dark:text-blue-200"
        >
          <Upload className="h-4 w-4 shrink-0" />
          <span className="text-xs font-semibold">
            {supportsVision
              ? "释放以添加排障截图或日志文件"
              : "释放以添加日志文件（当前纯文本模型将自动忽略图片）"}
          </span>
        </div>
      )}

      <div className="mx-auto flex w-full max-w-4xl flex-col gap-2">
        {/* Lightweight Pure-Chat / Empty-Node Guidance Banner */}
        {boundNodeCount === 0 && (
          <div
            role="status"
            aria-live="polite"
            data-testid="composer-empty-node-hint"
            className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-blue-500/30 bg-blue-500/10 px-2.5 py-1.5 text-[11px] text-blue-800 dark:text-blue-200"
          >
            <div className="flex min-w-0 items-center gap-1.5">
              <Server
                className="h-3.5 w-3.5 shrink-0 text-blue-600 dark:text-blue-400"
                aria-hidden="true"
              />
              <span className="min-w-0">
                当前未关联节点（纯对话模式），如需执行主机命令请先添加节点
              </span>
            </div>
            {onOpenAddNode && (
              <button
                type="button"
                onClick={onOpenAddNode}
                data-testid="composer-add-node-btn"
                className="inline-flex shrink-0 items-center gap-1 rounded-md border border-blue-500/40 bg-background/90 px-2 py-0.5 text-[11px] font-semibold text-blue-700 transition-colors hover:bg-blue-500/15 dark:text-blue-200"
              >
                <Plus className="h-3 w-3 shrink-0" aria-hidden="true" />
                <span>添加节点</span>
              </button>
            )}
          </div>
        )}

        {/* Soft pending-approval lock notice (draft & pre-upload preserved while awaiting decision) */}
        {hasPendingApprovals && (
          <div
            role="status"
            aria-live="polite"
            data-testid="composer-pending-approval-hint"
            className="flex items-center gap-1.5 rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-800 dark:text-amber-200"
          >
            <AlertTriangle className="h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
            <span>
              当前有 {pendingApprovalsCount} 条待审批命令，可先编辑草稿或预上传日志附件，处理完上方审批后即可发送。
            </span>
          </div>
        )}

        {/* Paste-to-File Inline Undo Notice */}
        {pasteUndo && onRevertPasteToText && (
          <div
            role="status"
            data-testid="composer-paste-undo-banner"
            className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-blue-500/35 bg-blue-500/10 px-2.5 py-1.5 text-[11px] text-blue-800 dark:text-blue-200"
          >
            <div className="flex min-w-0 items-center gap-1.5">
              <FileText className="h-3.5 w-3.5 shrink-0 text-blue-600 dark:text-blue-400" />
              <span className="min-w-0 truncate">
                已将长文本（{pasteUndo.lineCount.toLocaleString()} 行 /{" "}
                {pasteUndo.charCount.toLocaleString()} 字符）转为日志文件
              </span>
            </div>
            <button
              type="button"
              onClick={() => void handleRevertPaste()}
              data-testid="composer-paste-undo-btn"
              className="inline-flex shrink-0 items-center gap-1 rounded-md border border-blue-500/40 bg-background/90 px-2 py-0.5 text-[11px] font-semibold text-blue-700 transition-colors hover:bg-blue-500/15 dark:text-blue-300"
            >
              <Undo2 className="h-3 w-3 shrink-0" />
              <span>改为纯文本粘贴</span>
            </button>
          </div>
        )}

        {/* Compact Single-Row Horizontal Draft Strip (chip height <= 48px to coexist with ApprovalDock) */}
        {draftAttachments.length > 0 && (
          <div
            data-testid="composer-draft-queue"
            className="flex flex-col gap-1.5"
          >
            <div className="apis-terminal-scroll flex min-w-0 items-center gap-2 overflow-x-auto pb-0.5">
              {draftAttachments.map((draft) => {
                const isBusy =
                  draft.status === "preparing" || draft.status === "uploading";
                const isError = draft.status === "error";
                const isReady = draft.status === "ready";
                const isLog = draft.kind === "text_log";

                return (
                  <div
                    key={draft.localId}
                    data-testid={`composer-draft-item-${draft.localId}`}
                    data-draft-kind={draft.kind}
                    data-draft-status={draft.status}
                    className={cn(
                      "flex h-11 max-w-[240px] shrink-0 items-center gap-2 rounded-xl border bg-background/90 pl-1.5 pr-1 text-xs transition-colors",
                      isError
                        ? "border-rose-500/60 bg-rose-500/5"
                        : isLog
                          ? "border-blue-500/35 bg-blue-500/[0.04]"
                          : "border-border"
                    )}
                  >
                    {/* Preview Clickable Core */}
                    <button
                      type="button"
                      disabled={!isReady || !onPreviewDraft}
                      onClick={() => {
                        if (isReady && onPreviewDraft) {
                          onPreviewDraft(draft);
                        }
                      }}
                      title={
                        isError
                          ? draft.error || "上传失败"
                          : `${draft.filename} (${formatFileSizeBytes(draft.sizeBytes)})`
                      }
                      aria-label={
                        isReady
                          ? `预览待发送${isLog ? "日志" : "截图"} ${draft.filename}`
                          : draft.filename
                      }
                      className={cn(
                        "flex min-w-0 flex-1 items-center gap-2 text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                        isReady && onPreviewDraft
                          ? "cursor-pointer"
                          : "cursor-default"
                      )}
                    >
                      {/* Mini Thumbnail or Log Icon */}
                      <div className="relative flex h-8 w-8 shrink-0 items-center justify-center overflow-hidden rounded-lg border border-border/70 bg-muted/60">
                        {isLog ? (
                          <FileText
                            className={cn(
                              "h-4 w-4",
                              isError
                                ? "text-rose-600 dark:text-rose-400"
                                : "text-blue-600 dark:text-blue-400"
                            )}
                          />
                        ) : (
                          <img
                            src={draft.previewUrl}
                            alt={draft.filename}
                            className={cn(
                              "h-full w-full object-cover",
                              isBusy && "opacity-50"
                            )}
                          />
                        )}
                        {isBusy && (
                          <div className="absolute inset-0 flex items-center justify-center bg-slate-950/45 text-white">
                            <Loader2 className="h-3.5 w-3.5 animate-spin" />
                          </div>
                        )}
                      </div>

                      {/* Filename + Compact Meta */}
                      <div className="min-w-0 flex-1">
                        <div className="truncate font-mono text-[11px] font-medium leading-tight text-foreground">
                          {draft.filename}
                        </div>
                        <div className="mt-0.5 flex items-center gap-1.5 font-mono text-[10px] leading-tight text-muted-foreground">
                          {isError ? (
                            <span className="truncate font-sans text-rose-600 dark:text-rose-300">
                              {draft.error || "上传失败"}
                            </span>
                          ) : isBusy ? (
                            <span className="font-sans">
                              {draft.status === "preparing"
                                ? "处理中..."
                                : "上传中..."}
                            </span>
                          ) : (
                            <>
                              <span className="shrink-0">
                                {formatFileSizeBytes(draft.sizeBytes)}
                              </span>
                              {isLog &&
                                typeof draft.lineCount === "number" &&
                                draft.lineCount > 0 && (
                                  <span className="shrink-0">
                                    · {draft.lineCount.toLocaleString()}行
                                  </span>
                                )}
                            </>
                          )}
                        </div>
                      </div>
                    </button>

                    {/* Retry Button on Error */}
                    {isError && (
                      <button
                        type="button"
                        onClick={() => onRetryDraft(draft.localId)}
                        data-testid={`composer-draft-retry-${draft.localId}`}
                        title="重试上传"
                        aria-label={`重试上传 ${draft.filename}`}
                        className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-rose-600 transition-colors hover:bg-rose-500/15 dark:text-rose-300 md:h-8 md:w-8 md:min-h-0 md:min-w-0"
                      >
                        <RotateCcw className="h-3.5 w-3.5" />
                      </button>
                    )}

                    {/* Remove / Cancel Button */}
                    <button
                      type="button"
                      onClick={() => onRemoveDraft(draft.localId)}
                      aria-label={
                        isBusy
                          ? `取消上传 ${draft.filename}`
                          : `移除附件 ${draft.filename}`
                      }
                      data-testid={`composer-draft-remove-${draft.localId}`}
                      className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-rose-500/15 hover:text-rose-600 dark:hover:text-rose-300 md:h-8 md:w-8 md:min-h-0 md:min-w-0"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </div>
                );
              })}
            </div>

            {hasVisionMismatch && (
              <div
                role="alert"
                className="flex items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-800 dark:text-amber-300"
              >
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                <span>
                  当前模型不支持图片输入，请切换视觉模型或移除上述待发截图后再发送（日志文件不受影响）。
                </span>
              </div>
            )}

            {/* Pixel Privacy Notice (shown only when image drafts are queued) */}
            {hasImageDrafts && (
              <div
                data-testid="composer-vision-privacy-hint"
                className="flex items-start gap-1.5 px-0.5 text-[11px] leading-snug text-muted-foreground"
              >
                <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600 dark:text-amber-400" />
                <span>
                  截图将以原图发送给当前模型，文本脱敏不作用于图片像素，请勿上传含明文密钥或密码的截屏。
                </span>
              </div>
            )}
          </div>
        )}

        {/* Main Input Toolbar Row */}
        <div className="flex items-end gap-2">
          {/* Hidden Unified File Input (Images + Logs) */}
          <input
            ref={fileInputRef}
            type="file"
            accept={getAttachmentFileAccept(supportsVision)}
            multiple
            onChange={handleFileInputChange}
            data-testid="composer-image-file-input"
            className="hidden"
          />

          {/* Unified Attachment Picker Button (>= 44x44px touch target) */}
          <button
            type="button"
            disabled={attachBtnDisabled}
            onClick={() => fileInputRef.current?.click()}
            title={attachBtnTitle}
            aria-label={attachBtnTitle}
            data-testid="composer-image-picker-btn"
            className={cn(
              "inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-xl border border-input bg-background text-muted-foreground transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
              attachBtnDisabled
                ? "cursor-not-allowed opacity-45"
                : "hover:border-primary/50 hover:bg-accent hover:text-foreground"
            )}
          >
            <Paperclip className="h-4 w-4 shrink-0" />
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
              disabled={isDraftLocked}
              placeholder={
                hasPendingApprovals
                  ? "可先起草下一条消息或预上传日志，处理完上方待审批命令后即可发送..."
                  : readyDrafts.length > 0
                    ? "可补充故障说明，或直接按 Enter 发送附件..."
                    : boundNodeCount === 0
                      ? supportsVision
                        ? "直接输入问题开始对话、上传日志或粘贴截图，如需执行主机命令请先添加节点..."
                        : "直接输入问题开始对话或上传 / 粘贴报错日志，如需执行主机命令请先添加节点..."
                      : supportsVision
                        ? "描述故障现象、拖拽日志或 Ctrl+V 粘贴截图/长日志...（Enter 发送，Shift+Enter 换行）"
                        : "描述故障现象、拖拽日志或粘贴长报错...（Enter 发送，Shift+Enter 换行）"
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
