import React, { useState } from "react";
import {
  AlertTriangle,
  ChevronDown,
  ChevronUp,
  ExternalLink,
  FileSearch,
  Scissors,
} from "lucide-react";
import { cn } from "@/lib/utils";
import {
  formatLogInspectActionLabel,
  formatLogInspectLineRange,
  type LogInspectCardModel,
} from "@/pages/workbench/logInspectToolCard";
import type { ToolCardItem } from "@/pages/workbench/types";

export interface LogInspectCardProps {
  card: ToolCardItem;
  highlighted?: boolean;
  highlightTone?: "primary" | "amber";
  onOpenLogPreviewById?: (
    attachmentId: string,
    options?: {
      filename?: string;
      highlightStartLine?: number;
      highlightEndLine?: number;
    }
  ) => void;
}

export const LogInspectCard: React.FC<LogInspectCardProps> = ({
  card,
  highlighted = false,
  highlightTone = "primary",
  onOpenLogPreviewById,
}) => {
  const [expanded, setExpanded] = useState(false);

  const model: LogInspectCardModel = card.logInspectCard ?? {
    toolName: "inspect_log_attachment",
    toolCallId: card.toolCallId || card.taskId,
    attachmentId: "",
    filename: "unknown.log",
    action: "inspect",
    truncated: card.truncated,
    durationMs: card.durationMs,
    status: card.status === "failed" ? "error" : "completed",
  };

  const isError = model.status === "error";
  const actionLabel = formatLogInspectActionLabel(model);
  const lineRange = formatLogInspectLineRange(model.startLine, model.endLine);
  const canOpenPreview = Boolean(model.attachmentId && onOpenLogPreviewById);
  const hasExcerpt = Boolean(!isError && model.excerptPreview?.trim());

  const handleOpenDrawer = () => {
    if (!canOpenPreview || !onOpenLogPreviewById) return;
    onOpenLogPreviewById(model.attachmentId, {
      filename: model.filename,
      highlightStartLine: model.startLine,
      highlightEndLine: model.endLine ?? model.startLine,
    });
  };

  return (
    <article
      data-testid={`log-inspect-card-${card.taskId}`}
      data-tool-name="inspect_log_attachment"
      data-log-inspect-action={model.action}
      data-log-inspect-status={model.status}
      className={cn(
        "min-w-0 max-w-full overflow-hidden rounded-xl border transition-all",
        isError
          ? "border-amber-500/45 bg-amber-500/[0.06] dark:bg-amber-950/20"
          : "border-blue-500/35 bg-blue-500/[0.04] dark:bg-blue-950/20",
        highlighted &&
          (highlightTone === "primary"
            ? "ring-2 ring-primary/70 ring-offset-2 ring-offset-background"
            : "ring-2 ring-amber-400 ring-offset-2 ring-offset-background")
      )}
    >
      {/* Compact Single-Row Summary Header */}
      <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5 text-xs">
          {/* Action Pill */}
          <span
            className={cn(
              "inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[11px] font-semibold",
              isError
                ? "border-amber-500/45 bg-amber-500/15 text-amber-800 dark:text-amber-300"
                : "border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300"
            )}
          >
            {isError ? (
              <AlertTriangle className="h-3 w-3 shrink-0" aria-hidden="true" />
            ) : (
              <FileSearch className="h-3 w-3 shrink-0" aria-hidden="true" />
            )}
            <span>日志检索</span>
          </span>

          {/* Target Filename */}
          <span
            title={model.filename}
            className="max-w-[200px] truncate font-mono text-xs font-semibold text-foreground"
          >
            {model.filename}
          </span>

          <span className="text-muted-foreground">·</span>

          {/* Action + Query / Range */}
          <span
            title={actionLabel}
            className="max-w-[260px] truncate font-mono text-[11px] text-foreground"
          >
            {actionLabel}
          </span>

          {/* Clickable Line Range Pill (for search or slice with line range) */}
          {lineRange && model.action !== "slice" && canOpenPreview && (
            <button
              type="button"
              onClick={handleOpenDrawer}
              data-testid={`log-inspect-range-${card.taskId}`}
              className="inline-flex min-h-[44px] items-center rounded-md border border-blue-500/35 bg-blue-500/10 px-2.5 py-0.5 font-mono text-[11px] font-medium text-blue-700 transition-colors hover:bg-blue-500/20 dark:text-blue-300 md:min-h-0 md:px-1.5"
            >
              {lineRange}
            </button>
          )}

          {/* Match / Returned Lines Count */}
          {!isError &&
            model.action === "search" &&
            typeof model.matchCount === "number" && (
              <span className="rounded-md border border-emerald-500/35 bg-emerald-500/15 px-1.5 py-0.5 font-mono text-[11px] font-medium text-emerald-700 dark:text-emerald-300">
                命中 {model.matchCount} 处
              </span>
            )}
          {!isError &&
            model.action === "slice" &&
            typeof model.returnedLines === "number" && (
              <span className="rounded-md border border-border bg-muted/70 px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                {model.returnedLines} 行
              </span>
            )}

          {/* Truncated Indicator */}
          {model.truncated && (
            <span
              data-testid={`log-inspect-truncated-${card.taskId}`}
              className="inline-flex items-center gap-0.5 rounded-md border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-semibold text-amber-800 dark:text-amber-300"
            >
              <Scissors className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
              <span>已截断</span>
            </span>
          )}

          {/* Duration */}
          <span className="font-mono text-[11px] text-muted-foreground">
            {model.durationMs}ms
          </span>
        </div>

        {/* Right Action Buttons (>= 44px on mobile) */}
        <div className="flex shrink-0 items-center gap-1.5">
          {hasExcerpt && (
            <button
              type="button"
              aria-expanded={expanded}
              onClick={() => setExpanded((prev) => !prev)}
              data-testid={`log-inspect-toggle-${card.taskId}`}
              className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border bg-card px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:min-h-[28px] md:px-2 md:text-[11px]"
            >
              {expanded ? (
                <>
                  <ChevronUp className="h-3.5 w-3.5" />
                  <span>收起</span>
                </>
              ) : (
                <>
                  <ChevronDown className="h-3.5 w-3.5" />
                  <span>片段</span>
                </>
              )}
            </button>
          )}

          {canOpenPreview && (
            <button
              type="button"
              onClick={handleOpenDrawer}
              data-testid={`log-inspect-open-drawer-${card.taskId}`}
              className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-blue-500/40 bg-blue-500/10 px-2.5 text-xs font-medium text-blue-700 transition-colors hover:bg-blue-500/20 dark:text-blue-300 md:min-h-[28px] md:px-2 md:text-[11px]"
            >
              <span>查看日志</span>
              <ExternalLink className="h-3 w-3 shrink-0" aria-hidden="true" />
            </button>
          )}
        </div>
      </div>

      {/* Error Note Strip */}
      {isError && model.note && (
        <div
          data-testid={`log-inspect-error-${card.taskId}`}
          className="border-t border-amber-500/25 px-3 py-2 text-xs text-amber-800 dark:text-amber-200"
        >
          {model.note}
        </div>
      )}

      {/* Optional Collapsed Excerpt Preview (independent overflow-x-auto) */}
      {hasExcerpt && expanded && (
        <div
          data-testid={`log-inspect-excerpt-${card.taskId}`}
          className="apis-terminal-scroll max-h-60 min-w-0 max-w-full overflow-auto border-t border-blue-500/20 bg-background/90 px-3 py-2"
        >
          <pre className="m-0 whitespace-pre font-mono text-[11px] leading-relaxed text-foreground">
            {model.excerptPreview}
          </pre>
        </div>
      )}
    </article>
  );
};
