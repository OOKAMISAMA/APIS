import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  AlertCircle,
  ArrowLeftRight,
  ChevronLeft,
  ChevronRight,
  Download,
  FileText,
  Hash,
  Loader2,
  RefreshCw,
  ShieldCheck,
  WrapText,
  X,
} from "lucide-react";
import {
  api,
  formatAttachmentAPIError,
  type LogPreviewResponse,
  type MessageAttachment,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import { formatLogEncodingBadge } from "@/pages/workbench/attachmentUpload";
import { formatFileSizeBytes } from "@/pages/workbench/imageUpload";

export interface LogPreviewDrawerProps {
  open: boolean;
  sessionId: string | null;
  attachment: MessageAttachment | null;
  highlightStartLine?: number;
  highlightEndLine?: number;
  onClose: () => void;
}

const PREVIEW_PAGE_SIZE = 200;

const RE_LOG_FATAL = /\b(?:FATAL|CRITICAL|CRIT|PANIC|EMERG)\b/i;
const RE_LOG_ERROR =
  /(?:\b(?:ERROR|ERR|SEVERE)\b|\bORA-\d{4,5}\b|\b[A-Za-z0-9_.]*(?:Exception|Error):|\bHTTP\/[0-9.]+"?\s+5\d{2}\b)/i;
const RE_LOG_WARN = /\b(?:WARN|WARNING)\b/i;

type LogLineSeverity = "fatal" | "error" | "warn" | "normal";

function classifyLogLineSeverity(text: string): LogLineSeverity {
  if (!text) return "normal";
  if (RE_LOG_FATAL.test(text)) return "fatal";
  if (RE_LOG_ERROR.test(text)) return "error";
  if (RE_LOG_WARN.test(text)) return "warn";
  return "normal";
}

function computeInitialStartLine(highlightStartLine?: number): number {
  if (!highlightStartLine || highlightStartLine <= 1) {
    return 1;
  }
  return Math.max(1, highlightStartLine - 20);
}

export const LogPreviewDrawer: React.FC<LogPreviewDrawerProps> = ({
  open,
  sessionId,
  attachment,
  highlightStartLine,
  highlightEndLine,
  onClose,
}) => {
  const [pageStartLine, setPageStartLine] = useState<number>(1);
  const [jumpInput, setJumpInput] = useState<string>("");
  const [wrapLines, setWrapLines] = useState<boolean>(false);
  const [loading, setLoading] = useState<boolean>(false);
  const [error, setError] = useState<string | null>(null);
  const [preview, setPreview] = useState<LogPreviewResponse | null>(null);
  const [activeHighlight, setActiveHighlight] = useState<{
    start: number;
    end: number;
  } | null>(null);

  const reqSeqRef = useRef<number>(0);
  const abortRef = useRef<AbortController | null>(null);
  const firstHighlightedRowRef = useRef<HTMLDivElement | null>(null);
  const scrolledHighlightKeyRef = useRef<string>("");

  const attachmentId = attachment?.id ?? null;

  const fetchPage = useCallback(
    async (
      targetSessionId: string,
      targetAttachmentId: string,
      startLine: number
    ) => {
      abortRef.current?.abort();
      const controller = new AbortController();
      abortRef.current = controller;
      const seq = ++reqSeqRef.current;

      setLoading(true);
      setError(null);
      try {
        const res = await api.sessions.previewAttachment(
          targetSessionId,
          targetAttachmentId,
          { startLine, limit: PREVIEW_PAGE_SIZE },
          controller.signal
        );
        if (reqSeqRef.current !== seq) return;
        setPreview(res);
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (reqSeqRef.current !== seq) return;
        setError(formatAttachmentAPIError(err, "加载日志预览失败，请稍后重试"));
      } finally {
        if (reqSeqRef.current === seq) {
          setLoading(false);
        }
      }
    },
    []
  );

  // Single effect for drawer open/target changes: initializes pagination & highlight
  // and issues exactly one /preview request for the target line window (no wasted start_line=1 call).
  useEffect(() => {
    if (!open || !sessionId || !attachmentId) {
      abortRef.current?.abort();
      abortRef.current = null;
      setPreview(null);
      setError(null);
      setLoading(false);
      return;
    }

    const nextStart = computeInitialStartLine(highlightStartLine);
    setPageStartLine(nextStart);
    setJumpInput(highlightStartLine ? String(highlightStartLine) : "");
    setActiveHighlight(
      highlightStartLine && highlightStartLine > 0
        ? {
            start: highlightStartLine,
            end:
              highlightEndLine && highlightEndLine >= highlightStartLine
                ? highlightEndLine
                : highlightStartLine,
          }
        : null
    );
    scrolledHighlightKeyRef.current = "";
    void fetchPage(sessionId, attachmentId, nextStart);

    return () => {
      abortRef.current?.abort();
    };
  }, [open, sessionId, attachmentId, highlightStartLine, highlightEndLine, fetchPage]);

  // Escape closes drawer + lock body scroll while open.
  useEffect(() => {
    if (!open) return undefined;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, onClose]);

  // Scroll the first highlighted line into center view once rendered.
  useEffect(() => {
    if (!open || loading || !preview || !activeHighlight) return;
    const key = `${preview.attachment_id}:${preview.start_line}:${activeHighlight.start}-${activeHighlight.end}`;
    if (scrolledHighlightKeyRef.current === key) return;
    const targetEl = firstHighlightedRowRef.current;
    if (targetEl) {
      scrolledHighlightKeyRef.current = key;
      requestAnimationFrame(() => {
        targetEl.scrollIntoView({ behavior: "smooth", block: "center" });
      });
    }
  }, [open, loading, preview, activeHighlight]);

  const totalLines = preview?.total_lines ?? attachment?.line_count ?? 0;
  const currentStart = preview?.start_line ?? pageStartLine;
  const currentEnd = preview?.end_line ?? 0;
  const canGoPrev = currentStart > 1 && !loading;
  const canGoNext =
    !loading &&
    Boolean(
      (preview?.next_start_line && preview.next_start_line > currentEnd) ||
        (totalLines > 0 && currentEnd > 0 && currentEnd < totalLines)
    );

  const navigateToStartLine = useCallback(
    (nextStart: number) => {
      const safeStart = Math.max(1, nextStart);
      setPageStartLine(safeStart);
      if (sessionId && attachmentId) {
        void fetchPage(sessionId, attachmentId, safeStart);
      }
    },
    [attachmentId, fetchPage, sessionId]
  );

  const handlePrevPage = useCallback(() => {
    if (!canGoPrev) return;
    navigateToStartLine(Math.max(1, currentStart - PREVIEW_PAGE_SIZE));
  }, [canGoPrev, currentStart, navigateToStartLine]);

  const handleNextPage = useCallback(() => {
    if (!canGoNext) return;
    const nextStart =
      preview?.next_start_line && preview.next_start_line > 0
        ? preview.next_start_line
        : currentEnd + 1;
    navigateToStartLine(Math.max(1, nextStart));
  }, [canGoNext, currentEnd, navigateToStartLine, preview?.next_start_line]);

  const handleJumpSubmit = useCallback(
    (e: React.FormEvent) => {
      e.preventDefault();
      const parsed = Number.parseInt(jumpInput.trim(), 10);
      if (!Number.isFinite(parsed) || parsed < 1) return;
      const clamped = totalLines > 0 ? Math.min(parsed, totalLines) : parsed;
      const nextStart = Math.max(1, clamped - 20);
      scrolledHighlightKeyRef.current = "";
      setActiveHighlight({ start: clamped, end: clamped });
      navigateToStartLine(nextStart);
    },
    [jumpInput, navigateToStartLine, totalLines]
  );

  const displayFilename =
    preview?.filename || attachment?.filename || `${attachmentId ?? "log"}.log`;
  const displaySize = preview?.size_bytes ?? attachment?.size_bytes ?? 0;
  const displayEncoding = preview?.encoding || attachment?.encoding || "utf-8";
  const encodingConversionBadge = formatLogEncodingBadge(displayEncoding);
  const displayRedactions =
    preview?.redaction_count ?? attachment?.redaction_count ?? 0;
  const hydrationMode = preview?.hydration_mode ?? attachment?.hydration_mode;
  const downloadHref =
    attachment?.url ||
    (sessionId && attachmentId
      ? `/api/v1/sessions/${encodeURIComponent(sessionId)}/attachments/${encodeURIComponent(attachmentId)}`
      : "");

  const lineNumberWidthCh = useMemo(() => {
    const maxNum = Math.max(totalLines, currentEnd, 999);
    return Math.max(4, String(maxNum).length + 1);
  }, [totalLines, currentEnd]);

  if (!open || !attachment || typeof document === "undefined") {
    return null;
  }

  let firstHighlightAssigned = false;

  return createPortal(
    <div
      role="dialog"
      aria-modal="true"
      aria-label={`日志文件预览：${displayFilename}`}
      data-testid="log-preview-drawer"
      className="fixed inset-0 z-[60] flex justify-end"
    >
      {/* Backdrop */}
      <div
        onClick={onClose}
        data-testid="log-preview-drawer-backdrop"
        className="fixed inset-0 bg-slate-950/65 backdrop-blur-sm transition-opacity"
      />

      {/* Right Slide-Over Panel */}
      <div className="relative z-10 flex h-full w-full min-w-0 max-w-full flex-col overflow-hidden border-l border-border bg-card text-foreground shadow-2xl md:w-[760px] lg:w-[860px]">
        {/* Header */}
        <div className="flex shrink-0 flex-col gap-2 border-b border-border bg-card/95 px-4 py-3 sm:px-5">
          <div className="flex min-w-0 items-start justify-between gap-2">
            <div className="flex min-w-0 items-center gap-2.5">
              <span className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-blue-500/35 bg-blue-500/10 text-blue-600 dark:text-blue-400">
                <FileText className="h-4 w-4" aria-hidden="true" />
              </span>
              <div className="min-w-0">
                <h2
                  title={displayFilename}
                  className="truncate font-mono text-sm font-semibold text-foreground"
                >
                  {displayFilename}
                </h2>
                <div className="mt-0.5 flex flex-wrap items-center gap-x-2.5 gap-y-1 font-mono text-[11px] text-muted-foreground">
                  {displaySize > 0 && (
                    <span>{formatFileSizeBytes(displaySize)}</span>
                  )}
                  {totalLines > 0 && (
                    <span>共 {totalLines.toLocaleString()} 行</span>
                  )}
                  <span>
                    {encodingConversionBadge || displayEncoding.toUpperCase()}
                  </span>
                </div>
              </div>
            </div>

            <button
              type="button"
              onClick={onClose}
              aria-label="关闭日志预览抽屉"
              data-testid="log-preview-close-btn"
              className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg border border-border bg-background text-muted-foreground transition-colors hover:border-rose-500/50 hover:bg-rose-500/10 hover:text-rose-600 dark:hover:text-rose-300 md:min-h-[34px] md:min-w-[34px]"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          {/* Metadata & Summary Strip */}
          <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
            {hydrationMode && (
              <span
                className={cn(
                  "rounded-full border px-2 py-0.5 font-medium",
                  hydrationMode === "inline_full"
                    ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
                    : "border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300"
                )}
              >
                {hydrationMode === "inline_full"
                  ? "全文已加载"
                  : "摘要模式 · AI可按需检索"}
              </span>
            )}
            {displayRedactions > 0 && (
              <span className="inline-flex items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/15 px-2 py-0.5 font-medium text-amber-800 dark:text-amber-300">
                <ShieldCheck className="h-3 w-3 shrink-0" />
                <span>已脱敏 {displayRedactions} 处凭证</span>
              </span>
            )}
            {preview?.summary?.level_counts && (
              <>
                {preview.summary.level_counts.fatal > 0 && (
                  <span className="rounded-full border border-rose-500/45 bg-rose-500/15 px-2 py-0.5 font-mono font-semibold text-rose-700 dark:text-rose-300">
                    FATAL {preview.summary.level_counts.fatal}
                  </span>
                )}
                {preview.summary.level_counts.error > 0 && (
                  <span className="rounded-full border border-rose-500/35 bg-rose-500/10 px-2 py-0.5 font-mono font-medium text-rose-700 dark:text-rose-300">
                    ERROR {preview.summary.level_counts.error}
                  </span>
                )}
                {preview.summary.level_counts.warn > 0 && (
                  <span className="rounded-full border border-amber-500/35 bg-amber-500/10 px-2 py-0.5 font-mono font-medium text-amber-800 dark:text-amber-300">
                    WARN {preview.summary.level_counts.warn}
                  </span>
                )}
              </>
            )}
            {activeHighlight && (
              <span
                data-testid="log-preview-highlight-badge"
                className="rounded-full border border-blue-500/40 bg-blue-500/15 px-2 py-0.5 font-mono font-semibold text-blue-700 dark:text-blue-300"
              >
                定位高亮{" "}
                {activeHighlight.end > activeHighlight.start
                  ? `L${activeHighlight.start}–L${activeHighlight.end}`
                  : `L${activeHighlight.start}`}
              </span>
            )}
          </div>
        </div>

        {/* Interactive Toolbar (Jump-to-Line + Wrap Toggle + Download + Paging) */}
        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/35 px-4 py-2 sm:px-5">
          {/* Jump to Line Form */}
          <form
            onSubmit={handleJumpSubmit}
            className="flex min-w-0 items-center gap-1.5"
          >
            <label
              htmlFor="log-preview-jump-input"
              className="sr-only"
            >
              跳转到指定行号
            </label>
            <div className="relative flex items-center">
              <Hash
                className="pointer-events-none absolute left-2 h-3.5 w-3.5 text-muted-foreground"
                aria-hidden="true"
              />
              <input
                id="log-preview-jump-input"
                type="number"
                min={1}
                max={totalLines > 0 ? totalLines : undefined}
                value={jumpInput}
                onChange={(e) => setJumpInput(e.target.value)}
                placeholder="跳至行号"
                data-testid="log-preview-jump-input"
                className="min-h-[44px] w-28 rounded-lg border border-input bg-background pl-7 pr-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none md:min-h-[32px]"
              />
            </div>
            <button
              type="submit"
              data-testid="log-preview-jump-btn"
              className="inline-flex min-h-[44px] items-center justify-center rounded-lg border border-border bg-background px-3 text-xs font-medium text-foreground transition-colors hover:border-primary/50 hover:bg-accent md:min-h-[32px] md:px-2.5"
            >
              定位
            </button>
          </form>

          {/* Right Controls: Wrap Toggle + Download */}
          <div className="flex flex-wrap items-center gap-1.5">
            <button
              type="button"
              aria-pressed={wrapLines}
              onClick={() => setWrapLines((prev) => !prev)}
              data-testid="log-preview-wrap-btn"
              className={cn(
                "inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border px-2.5 text-xs font-medium transition-colors md:min-h-[32px]",
                wrapLines
                  ? "border-blue-500/45 bg-blue-500/15 text-blue-700 dark:text-blue-300"
                  : "border-border bg-background text-foreground hover:bg-accent"
              )}
            >
              {wrapLines ? (
                <WrapText className="h-3.5 w-3.5 shrink-0" />
              ) : (
                <ArrowLeftRight className="h-3.5 w-3.5 shrink-0" />
              )}
              <span>{wrapLines ? "自动换行" : "横向滚动"}</span>
            </button>

            {downloadHref && (
              <a
                href={downloadHref}
                download={displayFilename}
                data-testid="log-preview-download-link"
                className="inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:border-primary/50 hover:bg-accent md:min-h-[32px]"
              >
                <Download className="h-3.5 w-3.5 shrink-0" />
                <span>下载原件</span>
              </a>
            )}
          </div>
        </div>

        {/* Main Log Viewport (Independent overflow-x-auto for long lines) */}
        <div
          data-testid="log-preview-viewport"
          className="apis-terminal-scroll min-h-0 min-w-0 flex-1 overflow-y-auto overflow-x-auto bg-background"
        >
          {error ? (
            <div className="m-4 flex flex-col items-start gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-xs text-rose-700 dark:text-rose-300">
              <div className="flex items-center gap-2 font-medium">
                <AlertCircle className="h-4 w-4 shrink-0" />
                <span>{error}</span>
              </div>
              {sessionId && attachmentId && (
                <button
                  type="button"
                  onClick={() =>
                    void fetchPage(sessionId, attachmentId, pageStartLine)
                  }
                  className="inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border border-rose-500/45 bg-background px-3 text-xs font-medium text-rose-700 hover:bg-rose-500/10 dark:text-rose-300 md:min-h-[32px]"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>重试加载</span>
                </button>
              )}
            </div>
          ) : loading && !preview ? (
            <div className="flex h-full min-h-[240px] flex-col items-center justify-center gap-2 text-xs text-muted-foreground">
              <Loader2 className="h-5 w-5 animate-spin text-primary" />
              <span>正在按需加载日志行区间...</span>
            </div>
          ) : preview && preview.lines.length === 0 ? (
            <div className="flex h-full min-h-[240px] flex-col items-center justify-center gap-2 px-4 text-center text-xs text-muted-foreground">
              <span>当前行号区间（起始行 {currentStart}）无可显示内容。</span>
              {currentStart > 1 && (
                <button
                  type="button"
                  onClick={() => navigateToStartLine(1)}
                  className="inline-flex min-h-[44px] items-center rounded-lg border border-border bg-card px-3 text-xs font-medium text-foreground hover:bg-accent md:min-h-[32px]"
                >
                  返回第 1 行
                </button>
              )}
            </div>
          ) : preview ? (
            <div
              data-testid="log-preview-lines"
              className={cn(
                "relative py-2 font-mono text-xs leading-[1.6]",
                wrapLines ? "w-full min-w-0" : "min-w-max"
              )}
            >
              {loading && (
                <div className="sticky top-2 z-10 mx-auto mb-1 flex w-fit items-center gap-1.5 rounded-full border border-border bg-card/95 px-3 py-1 text-[11px] text-muted-foreground shadow-sm">
                  <Loader2 className="h-3 w-3 animate-spin text-primary" />
                  <span>正在翻页加载...</span>
                </div>
              )}

              {preview.lines.map((line) => {
                const severity = classifyLogLineSeverity(line.text);
                const isHighlighted = Boolean(
                  activeHighlight &&
                    line.number >= activeHighlight.start &&
                    line.number <= activeHighlight.end
                );
                let assignRef = false;
                if (isHighlighted && !firstHighlightAssigned) {
                  firstHighlightAssigned = true;
                  assignRef = true;
                }

                return (
                  <div
                    key={line.number}
                    ref={assignRef ? firstHighlightedRowRef : undefined}
                    data-line-number={line.number}
                    data-line-highlighted={isHighlighted ? "true" : undefined}
                    className={cn(
                      "flex items-start px-3 py-0.5 transition-colors hover:bg-muted/60",
                      isHighlighted
                        ? "border-l-2 border-blue-500 bg-blue-500/15 dark:bg-blue-500/20"
                        : severity === "fatal"
                          ? "border-l-2 border-rose-500 bg-rose-500/12 dark:bg-rose-500/15"
                          : severity === "error"
                            ? "border-l-2 border-rose-500/70 bg-rose-500/[0.06] dark:bg-rose-500/10"
                            : severity === "warn"
                              ? "border-l-2 border-amber-500/70 bg-amber-500/[0.06] dark:bg-amber-500/10"
                              : "border-l-2 border-transparent"
                    )}
                  >
                    <span
                      style={{ minWidth: `${lineNumberWidthCh}ch` }}
                      className={cn(
                        "mr-3 shrink-0 select-none text-right font-mono text-[11px]",
                        isHighlighted
                          ? "font-bold text-blue-700 dark:text-blue-300"
                          : "text-muted-foreground/75"
                      )}
                    >
                      {line.number}
                    </span>
                    <span
                      className={cn(
                        "min-w-0 flex-1",
                        wrapLines
                          ? "whitespace-pre-wrap break-words [overflow-wrap:anywhere]"
                          : "whitespace-pre",
                        severity === "fatal"
                          ? "font-semibold text-rose-700 dark:text-rose-300"
                          : severity === "error"
                            ? "text-rose-700 dark:text-rose-300"
                            : severity === "warn"
                              ? "text-amber-800 dark:text-amber-300"
                              : "text-foreground"
                      )}
                    >
                      {line.text || " "}
                    </span>
                  </div>
                );
              })}

              {preview.truncated && (
                <div className="mx-3 mt-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-1.5 font-sans text-[11px] text-amber-800 dark:text-amber-300">
                  单页预览已达 128 KiB 响应上限，请点击「下一页」继续阅读后续日志行。
                </div>
              )}
            </div>
          ) : null}
        </div>

        {/* Footer Pagination Bar */}
        <div className="flex shrink-0 items-center justify-between gap-2 border-t border-border bg-card/95 px-4 py-2.5 sm:px-5">
          <div className="font-mono text-xs text-muted-foreground">
            {currentEnd > 0 ? (
              <span>
                第 {currentStart.toLocaleString()}–{currentEnd.toLocaleString()}{" "}
                行{totalLines > 0 ? ` / 共 ${totalLines.toLocaleString()} 行` : ""}
              </span>
            ) : (
              <span>每页 {PREVIEW_PAGE_SIZE} 行</span>
            )}
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              disabled={!canGoPrev}
              onClick={handlePrevPage}
              data-testid="log-preview-prev-btn"
              className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border bg-background px-3 text-xs font-medium text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[34px]"
            >
              <ChevronLeft className="h-4 w-4" />
              <span>上一页</span>
            </button>
            <button
              type="button"
              disabled={!canGoNext}
              onClick={handleNextPage}
              data-testid="log-preview-next-btn"
              className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border bg-background px-3 text-xs font-medium text-foreground transition-colors hover:bg-accent disabled:cursor-not-allowed disabled:opacity-45 md:min-h-[34px]"
            >
              <span>下一页</span>
              <ChevronRight className="h-4 w-4" />
            </button>
          </div>
        </div>
      </div>
    </div>,
    document.body
  );
};
