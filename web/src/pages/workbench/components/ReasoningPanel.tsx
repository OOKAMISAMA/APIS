import React, { memo, useCallback, useState } from "react";
import { Brain, ChevronDown, ChevronUp, Loader2 } from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import { renderReasoningPanelView } from "@/pages/workbench/components/reasoningPanelCore";

export interface ReasoningPanelProps {
  /** Stable identifier used to construct the deterministic aria-controls target ID. */
  id: string;
  /** Human-readable reasoning/thinking Markdown text. */
  content: string;
  /** True while the model is actively streaming thinking tokens before answer output or completion. */
  isThinking?: boolean;
  /** Controlled expanded state; when omitted, component manages local state defaulting to collapsed (false). */
  expanded?: boolean;
  /** Optional toggle callback when controlled externally. */
  onToggle?: () => void;
  /** Optional wrapper className. */
  className?: string;
}

function renderSafeReasoningMarkdown(
  markdownContent: string,
  streaming: boolean
): React.ReactNode {
  return (
    <SafeMarkdown
      content={markdownContent}
      size="xs"
      highlightWarnings={false}
      streaming={streaming}
    />
  );
}

const ReasoningPanelImpl: React.FC<ReasoningPanelProps> = ({
  id,
  content,
  isThinking = false,
  expanded,
  onToggle,
  className,
}) => {
  const [uncontrolledExpanded, setUncontrolledExpanded] = useState(false);

  const isControlled = typeof expanded === "boolean";
  const isExpanded = isControlled ? expanded : uncontrolledExpanded;

  const handleToggle = useCallback(() => {
    if (onToggle) {
      onToggle();
      return;
    }
    setUncontrolledExpanded((prev) => !prev);
  }, [onToggle]);

  const leadingIcon = isThinking ? (
    <Loader2
      className="h-3.5 w-3.5 shrink-0 animate-spin text-blue-500 dark:text-blue-400"
      aria-hidden="true"
    />
  ) : (
    <Brain
      className="h-3.5 w-3.5 shrink-0 text-muted-foreground transition-colors group-hover:text-foreground"
      aria-hidden="true"
    />
  );

  const trailingIcon = isExpanded ? (
    <ChevronUp
      className="h-3.5 w-3.5 shrink-0 text-muted-foreground/80"
      aria-hidden="true"
    />
  ) : (
    <ChevronDown
      className="h-3.5 w-3.5 shrink-0 text-muted-foreground/80"
      aria-hidden="true"
    />
  );

  return renderReasoningPanelView({
    id,
    content,
    isThinking,
    isExpanded,
    onToggle: handleToggle,
    className,
    leadingIcon,
    trailingIcon,
    renderMarkdown: renderSafeReasoningMarkdown,
  });
};

export const ReasoningPanel = memo(ReasoningPanelImpl);
ReasoningPanel.displayName = "ReasoningPanel";
