import React, { useState } from "react";
import {
  BookOpen,
  BookOpenCheck,
  ChevronDown,
  ChevronUp,
  Info,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import { cn } from "@/lib/utils";
import {
  getSkillLoadBadgeLabel,
  type SkillLoadCardModel,
} from "@/pages/workbench/skillToolCard";
import type { ToolCardItem } from "@/pages/workbench/types";

interface SkillLoadCardProps {
  card: ToolCardItem;
  highlighted?: boolean;
  highlightTone?: "primary" | "amber";
}

export const SkillLoadCard: React.FC<SkillLoadCardProps> = ({
  card,
  highlighted = false,
  highlightTone = "primary",
}) => {
  const [expanded, setExpanded] = useState(false);

  const model: SkillLoadCardModel = card.skillLoad ?? {
    toolName: "load_skill",
    toolCallId: card.toolCallId || card.taskId,
    slug: "unknown",
    status: card.status === "failed" ? "error" : "loaded",
    alreadyLoaded: false,
    bodyMarkdown: "",
  };

  const isLoaded = model.status === "loaded";
  const isAlreadyLoaded = model.status === "already_loaded";
  const isError = model.status === "error";
  const hasBody = isLoaded && model.bodyMarkdown.trim().length > 0;
  const badgeLabel = getSkillLoadBadgeLabel(model);

  return (
    <article
      data-testid={`skill-load-card-${card.taskId}`}
      data-skill-slug={model.slug || undefined}
      data-skill-status={model.status}
      data-tool-name="load_skill"
      className={cn(
        "min-w-0 max-w-full overflow-hidden rounded-xl border transition-all",
        isLoaded
          ? "border-emerald-500/35 bg-emerald-500/[0.04] dark:bg-emerald-950/20"
          : isAlreadyLoaded
            ? "border-blue-500/35 bg-blue-500/[0.04] dark:bg-blue-950/20"
            : "border-amber-500/40 bg-amber-500/[0.06] dark:bg-amber-950/20",
        highlighted &&
          (highlightTone === "primary"
            ? "ring-2 ring-primary/70 ring-offset-2 ring-offset-background"
            : "ring-2 ring-amber-400 ring-offset-2 ring-offset-background")
      )}
    >
      {/* Compact Knowledge Card Header */}
      <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <span
            data-testid={`skill-load-badge-${card.taskId}`}
            className={cn(
              "inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-semibold",
              isLoaded
                ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
                : isAlreadyLoaded
                  ? "border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300"
                  : "border-amber-500/40 bg-amber-500/15 text-amber-800 dark:text-amber-300"
            )}
          >
            {isLoaded ? (
              <BookOpenCheck className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            ) : isAlreadyLoaded ? (
              <BookOpen className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            ) : (
              <Info className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            )}
            <span className="font-mono">{badgeLabel}</span>
          </span>

          {model.name && (
            <span
              data-testid={`skill-load-name-${card.taskId}`}
              className="truncate text-xs font-medium text-foreground"
            >
              {model.name}
            </span>
          )}

          {isLoaded && (
            <span className="hidden text-[11px] text-muted-foreground sm:inline">
              只读参考 SOP
            </span>
          )}
        </div>

        {hasBody && (
          <button
            type="button"
            aria-expanded={expanded}
            onClick={() => setExpanded((prev) => !prev)}
            data-testid={`skill-load-toggle-${card.taskId}`}
            className="inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-lg border border-border bg-card px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[28px] md:text-[11px]"
          >
            {expanded ? (
              <>
                <ChevronUp className="h-3.5 w-3.5" aria-hidden="true" />
                <span>收起正文</span>
              </>
            ) : (
              <>
                <ChevronDown className="h-3.5 w-3.5" aria-hidden="true" />
                <span>展开 SOP</span>
              </>
            )}
          </button>
        )}
      </div>

      {/* Dedup / Mild Error Note */}
      {(isAlreadyLoaded || isError) && model.note && (
        <div
          data-testid={`skill-load-note-${card.taskId}`}
          className={cn(
            "border-t px-3 py-2 text-xs leading-relaxed",
            isAlreadyLoaded
              ? "border-blue-500/20 text-blue-800/90 dark:text-blue-200/90"
              : "border-amber-500/25 text-amber-800 dark:text-amber-200"
          )}
        >
          {model.note}
        </div>
      )}

      {/* Expandable Clean SOP Markdown Body (default collapsed) */}
      {hasBody && expanded && (
        <div
          data-testid={`skill-load-body-${card.taskId}`}
          className="border-t border-emerald-500/20 bg-card/85 px-3.5 py-3"
        >
          <SafeMarkdown content={model.bodyMarkdown} size="xs" />
        </div>
      )}
    </article>
  );
};
