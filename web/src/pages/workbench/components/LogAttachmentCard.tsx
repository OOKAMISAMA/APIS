import React from "react";
import {
  FileSearch,
  FileText,
  ShieldCheck,
  Sparkles,
} from "lucide-react";
import type { MessageAttachment } from "@/lib/api";
import { cn } from "@/lib/utils";
import { formatLogEncodingBadge } from "@/pages/workbench/attachmentUpload";
import { formatFileSizeBytes } from "@/pages/workbench/imageUpload";

export interface LogAttachmentCardProps {
  attachment: MessageAttachment;
  onOpenPreview?: (attachment: MessageAttachment) => void;
}

export const LogAttachmentCard: React.FC<LogAttachmentCardProps> = ({
  attachment,
  onOpenPreview,
}) => {
  const filename = attachment.filename?.trim() || `${attachment.id}.log`;
  const sizeLabel = formatFileSizeBytes(attachment.size_bytes || 0);
  const lineCount =
    typeof attachment.line_count === "number" && attachment.line_count > 0
      ? attachment.line_count
      : null;
  const encodingBadge = formatLogEncodingBadge(attachment.encoding);
  const redactionCount =
    typeof attachment.redaction_count === "number" &&
    attachment.redaction_count > 0
      ? attachment.redaction_count
      : 0;
  const isInlineFull = attachment.hydration_mode === "inline_full";

  return (
    <button
      type="button"
      onClick={() => onOpenPreview?.(attachment)}
      data-testid={`log-attachment-card-${attachment.id}`}
      data-hydration-mode={attachment.hydration_mode || "digest_tool"}
      aria-label={`预览日志文件 ${filename}`}
      className={cn(
        "group flex min-h-[44px] w-full min-w-0 max-w-full flex-col gap-1.5 rounded-xl border border-border/90 bg-card/95 px-3 py-2 text-left text-foreground shadow-sm transition-colors",
        "hover:border-primary/50 hover:bg-accent/50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
      )}
    >
      {/* Row 1: Filename + Size / Lines */}
      <div className="flex w-full min-w-0 items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-2">
          <span className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-blue-500/30 bg-blue-500/10 text-blue-600 dark:text-blue-400">
            <FileText className="h-3.5 w-3.5" aria-hidden="true" />
          </span>
          <div className="min-w-0">
            <div
              title={filename}
              className="truncate font-mono text-xs font-semibold text-foreground"
            >
              {filename}
            </div>
            <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[10px] text-muted-foreground">
              <span>{sizeLabel}</span>
              {lineCount !== null && (
                <span>{lineCount.toLocaleString()} 行</span>
              )}
            </div>
          </div>
        </div>

        <span className="shrink-0 rounded-md border border-border bg-background px-2 py-0.5 text-[10px] font-medium text-muted-foreground transition-colors group-hover:border-primary/40 group-hover:text-primary">
          查看日志
        </span>
      </div>

      {/* Row 2: Semantic Badges (Encoding Conversion / Redaction / Hydration Mode) */}
      <div className="flex flex-wrap items-center gap-1.5 text-[10px]">
        <span
          className={cn(
            "inline-flex items-center gap-1 rounded-full border px-2 py-0.5 font-medium",
            isInlineFull
              ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
              : "border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300"
          )}
        >
          {isInlineFull ? (
            <Sparkles className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
          ) : (
            <FileSearch className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
          )}
          <span>
            {isInlineFull ? "全文已加载" : "摘要 · AI可按需检索"}
          </span>
        </span>

        {encodingBadge && (
          <span
            data-testid={`log-encoding-badge-${attachment.id}`}
            className="inline-flex items-center rounded-full border border-blue-500/30 bg-blue-500/10 px-2 py-0.5 font-mono font-medium text-blue-700 dark:text-blue-300"
          >
            {encodingBadge}
          </span>
        )}

        {redactionCount > 0 && (
          <span
            data-testid={`log-redaction-badge-${attachment.id}`}
            className="inline-flex items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/15 px-2 py-0.5 font-medium text-amber-800 dark:text-amber-300"
          >
            <ShieldCheck className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
            <span>已脱敏 {redactionCount} 处</span>
          </span>
        )}
      </div>
    </button>
  );
};
