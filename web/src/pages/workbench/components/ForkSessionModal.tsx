import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  AlertCircle,
  GitBranch,
  Loader2,
  MessageSquare,
  ShieldAlert,
  Wrench,
  X,
} from "lucide-react";
import type { ForkSessionResponse } from "@/lib/api";
import { cn } from "@/lib/utils";
import { createLatestRequestGuard } from "@/pages/audit/triageHelpers";
import {
  buildDefaultForkTitle,
  formatForkAPIError,
  MAX_FORK_TITLE_RUNES,
  mountLatestRequestGuard,
  validateForkTitleInput,
} from "@/pages/workbench/sessionForkHelpers";

export interface ForkAnchorTarget {
  messageId: string;
  role: "user" | "assistant" | "tool" | "system";
  previewText: string;
  messageCount?: number;
  createdAt?: string;
}

export interface ForkSessionModalProps {
  open: boolean;
  sessionId: string | null;
  sourceTitle: string;
  anchor: ForkAnchorTarget | null;
  onClose: () => void;
  onSubmitFork: (
    sessionId: string,
    upToMessageId: string,
    title: string,
    signal: AbortSignal
  ) => Promise<ForkSessionResponse>;
  onForkSuccess: (response: ForkSessionResponse) => Promise<void> | void;
}

function getAnchorRoleLabel(role: ForkAnchorTarget["role"]): string {
  switch (role) {
    case "user":
      return "用户提问消息";
    case "assistant":
      return "AI 回复消息";
    case "tool":
      return "已闭环工具执行批次";
    case "system":
      return "系统事件消息";
    default:
      return "历史消息";
  }
}

export const ForkSessionModal: React.FC<ForkSessionModalProps> = ({
  open,
  sessionId,
  sourceTitle,
  anchor,
  onClose,
  onSubmitFork,
  onForkSuccess,
}) => {
  const [title, setTitle] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const mountedRef = useRef(true);
  const submittingRef = useRef(false);
  const requestGuardRef = useRef(createLatestRequestGuard());
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(
    () =>
      mountLatestRequestGuard(
        requestGuardRef,
        () => {
          mountedRef.current = true;
          submittingRef.current = false;
        },
        () => {
          mountedRef.current = false;
          submittingRef.current = false;
        }
      ),
    []
  );

  useEffect(() => {
    if (!open) {
      requestGuardRef.current.cancelAll();
      submittingRef.current = false;
      setSubmitting(false);
      setError(null);
      return;
    }
    setTitle(buildDefaultForkTitle(sourceTitle));
    setError(null);
    submittingRef.current = false;
    setSubmitting(false);

    const raf = requestAnimationFrame(() => {
      inputRef.current?.focus();
      inputRef.current?.select();
    });
    return () => cancelAnimationFrame(raf);
  }, [open, sourceTitle, anchor?.messageId]);

  const handleClose = useCallback(() => {
    requestGuardRef.current.cancelAll();
    submittingRef.current = false;
    setSubmitting(false);
    onClose();
  }, [onClose]);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        handleClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, handleClose]);

  const validation = useMemo(() => validateForkTitleInput(title), [title]);

  const handleSubmit = useCallback(
    async (e?: React.FormEvent) => {
      e?.preventDefault();
      const guard = requestGuardRef.current;
      if (
        !open ||
        !sessionId ||
        !anchor ||
        !validation.valid ||
        submittingRef.current ||
        guard.isDisposed()
      ) {
        return;
      }

      submittingRef.current = true;
      setSubmitting(true);
      setError(null);
      const { seq, signal } = guard.start();

      try {
        const res = await onSubmitFork(
          sessionId,
          anchor.messageId,
          validation.trimmed,
          signal
        );
        if (!mountedRef.current || !guard.isCurrent(seq, signal)) {
          return;
        }
        await onForkSuccess(res);
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (mountedRef.current && guard.isCurrent(seq, signal)) {
          setError(formatForkAPIError(err));
        }
      } finally {
        if (mountedRef.current && !guard.isDisposed()) {
          submittingRef.current = false;
          setSubmitting(false);
        }
      }
    },
    [anchor, onForkSuccess, onSubmitFork, open, sessionId, validation]
  );

  if (!open || !anchor) return null;

  const trimmedPreview = anchor.previewText.trim();
  const previewSnippet =
    trimmedPreview.length > 200
      ? `${trimmedPreview.slice(0, 200)}…`
      : trimmedPreview || "(无纯文本内容)";

  const modalContent = (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-3 md:p-4"
      role="dialog"
      aria-modal="true"
      aria-labelledby="fork-session-modal-title"
      data-testid="fork-session-modal"
    >
      {/* Backdrop */}
      <div
        onClick={handleClose}
        data-testid="fork-session-modal-backdrop"
        className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
      />

      {/* Modal Card */}
      <div className="relative z-10 flex max-h-[calc(100dvh-24px)] w-full max-w-lg min-w-0 flex-col overflow-hidden rounded-2xl border border-border bg-card text-foreground shadow-2xl">
        {/* Header */}
        <div className="flex min-w-0 items-center justify-between gap-3 border-b border-border px-4 py-3.5 md:px-5">
          <div className="flex min-w-0 items-center gap-2.5">
            <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-primary/35 bg-primary/15 text-primary">
              <GitBranch className="h-4 w-4" aria-hidden="true" />
            </div>
            <div className="min-w-0">
              <h2
                id="fork-session-modal-title"
                className="truncate text-base font-semibold text-foreground"
              >
                从此处分叉会话
              </h2>
              <p className="truncate text-xs text-muted-foreground">
                源会话：{sourceTitle || "未命名会话"}
              </p>
            </div>
          </div>

          <button
            type="button"
            onClick={handleClose}
            aria-label="关闭分叉弹窗"
            data-testid="fork-modal-close-btn"
            className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:min-h-[36px] md:min-w-[36px]"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        {/* Form Body */}
        <form
          onSubmit={(e) => void handleSubmit(e)}
          className="flex min-h-0 flex-1 flex-col overflow-hidden"
        >
          <div className="min-w-0 flex-1 space-y-4 overflow-y-auto px-4 py-4 md:px-5">
            {/* Anchor Preview Card */}
            <div
              data-testid="fork-anchor-preview"
              className="min-w-0 rounded-xl border border-border bg-background/70 p-3"
            >
              <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
                <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                  {anchor.role === "tool" ? (
                    <Wrench className="h-3.5 w-3.5 shrink-0 text-blue-600 dark:text-blue-400" />
                  ) : (
                    <MessageSquare className="h-3.5 w-3.5 shrink-0 text-primary" />
                  )}
                  <span>分叉锚点：{getAnchorRoleLabel(anchor.role)}</span>
                </span>
                <div className="flex flex-wrap items-center gap-1.5">
                  {typeof anchor.messageCount === "number" &&
                    anchor.messageCount > 0 && (
                      <span className="rounded-md border border-border bg-muted/70 px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                        保留前 {anchor.messageCount} 条消息
                      </span>
                    )}
                  <span className="max-w-[160px] truncate rounded-md border border-border bg-muted/70 px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                    {anchor.messageId}
                  </span>
                </div>
              </div>
              <p className="mt-2 line-clamp-3 whitespace-pre-wrap break-words text-xs leading-relaxed text-muted-foreground [overflow-wrap:anywhere]">
                {previewSnippet}
              </p>
            </div>

            {/* Branch Title Input */}
            <div className="space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <label
                  htmlFor="fork-branch-title-input"
                  className="text-xs font-semibold text-foreground"
                >
                  新分支标题
                </label>
                <span
                  data-testid="fork-title-counter"
                  className={cn(
                    "font-mono text-[11px]",
                    validation.valid
                      ? "text-muted-foreground"
                      : "font-semibold text-rose-600 dark:text-rose-400"
                  )}
                >
                  {validation.length} / {MAX_FORK_TITLE_RUNES}
                </span>
              </div>
              <input
                ref={inputRef}
                id="fork-branch-title-input"
                type="text"
                value={title}
                disabled={submitting}
                onChange={(e) => {
                  setTitle(e.target.value);
                  if (error) setError(null);
                }}
                placeholder="输入新分支会话标题（1~120 字符）"
                aria-invalid={!validation.valid}
                data-testid="fork-title-input"
                className={cn(
                  "min-h-[44px] w-full rounded-lg border bg-background px-3 py-2 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 md:min-h-[38px]",
                  validation.valid
                    ? "border-input focus:border-primary focus:ring-primary/25"
                    : "border-rose-500/70 focus:border-rose-500 focus:ring-rose-500/25"
                )}
              />
              {!validation.valid && validation.error && (
                <p
                  role="alert"
                  data-testid="fork-title-validation-error"
                  className="text-xs text-rose-600 dark:text-rose-400"
                >
                  {validation.error}
                </p>
              )}
            </div>

            {/* Security & Non-Inheritance Notice */}
            <div
              data-testid="fork-safety-notice"
              className="flex min-w-0 items-start gap-2.5 rounded-xl border border-amber-500/40 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-800 dark:text-amber-200"
            >
              <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
              <div className="min-w-0 space-y-1 leading-relaxed">
                <p className="font-semibold">安全边界与行为说明</p>
                <p>
                  新分支<strong>不会继承 L2 自动审批</strong>（临时全自动模式将强制关闭），且创建后
                  <strong>不会触发自动 AI 推理</strong>。历史命令审计记录永久保留在原会话中，绝不重复记账。
                </p>
              </div>
            </div>

            {/* Submission Error Alert */}
            {error && (
              <div
                role="alert"
                data-testid="fork-modal-error"
                className="flex min-w-0 items-start gap-2 rounded-lg border border-rose-500/45 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-700 dark:text-rose-300"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                  {error}
                </span>
              </div>
            )}
          </div>

          {/* Footer Buttons */}
          <div className="flex flex-col-reverse gap-2 border-t border-border bg-card/95 px-4 py-3 md:flex-row md:items-center md:justify-end md:px-5">
            <button
              type="button"
              onClick={handleClose}
              data-testid="fork-modal-cancel-btn"
              className="inline-flex min-h-[44px] w-full items-center justify-center rounded-lg border border-border bg-background px-4 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[38px] md:w-auto"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={submitting || !validation.valid}
              data-testid="fork-modal-submit-btn"
              className="inline-flex min-h-[44px] w-full items-center justify-center gap-2 rounded-lg bg-primary px-4 text-xs font-semibold text-primary-foreground shadow-sm transition-colors hover:bg-primary/90 disabled:cursor-not-allowed disabled:opacity-50 md:min-h-[38px] md:w-auto"
            >
              {submitting ? (
                <>
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  <span>正在创建分支...</span>
                </>
              ) : (
                <>
                  <GitBranch className="h-3.5 w-3.5" />
                  <span>创建分支并跳转</span>
                </>
              )}
            </button>
          </div>
        </form>
      </div>
    </div>
  );

  return typeof document !== "undefined"
    ? createPortal(modalContent, document.body)
    : modalContent;
};
