import React from "react";
import Markdown from "react-markdown";
import {
  buildSafeMarkdownComponents,
  normalizeMarkdownInput,
  SAFE_MARKDOWN_REMARK_PLUGINS,
  sanitizeHref,
} from "../../../components/safeMarkdownCore.ts";

export const REASONING_PANEL_TOGGLE_CLASSES =
  "group inline-flex h-9 max-w-full items-center gap-1.5 rounded-lg border border-border/70 bg-muted/45 px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:border-border hover:bg-muted/75 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring sm:h-7";

export const REASONING_PANEL_CONTENT_WRAPPER_CLASSES =
  "mt-1.5 min-w-0 max-w-full border-l-2 border-border/80 pl-3";

export const REASONING_PANEL_SCROLL_CLASSES =
  "apis-terminal-scroll max-h-72 min-w-0 max-w-full overflow-y-auto pr-1 text-muted-foreground [&_h1]:text-muted-foreground [&_h2]:text-muted-foreground [&_h3]:text-muted-foreground [&_h4]:text-muted-foreground [&_li]:text-muted-foreground [&_ol]:text-muted-foreground [&_p]:text-muted-foreground [&_strong]:text-foreground/80 [&_ul]:text-muted-foreground";

export function buildReasoningPanelId(rawId: string): string {
  const safe = rawId.replace(/[^a-zA-Z0-9_-]/g, "_");
  return `reasoning-panel-${safe || "default"}`;
}

export function getReasoningPanelLabel(isThinking: boolean): string {
  return isThinking ? "思考中..." : "思考过程";
}

export interface ReasoningPanelViewProps {
  id: string;
  content: string;
  isThinking: boolean;
  isExpanded: boolean;
  onToggle?: () => void;
  className?: string;
  leadingIcon?: React.ReactNode;
  trailingIcon?: React.ReactNode;
  renderMarkdown?: (content: string, isThinking: boolean) => React.ReactNode;
}

function defaultRenderReasoningMarkdown(
  content: string,
  _isThinking: boolean
): React.ReactNode {
  const normalized = normalizeMarkdownInput(content);
  const components = buildSafeMarkdownComponents({
    size: "xs",
    highlightWarnings: false,
  });
  return React.createElement(
    "div",
    {
      className:
        "min-w-0 max-w-full space-y-1 [&>*:first-child]:mt-0 [&>*:last-child]:mb-0",
    },
    React.createElement(
      Markdown,
      {
        remarkPlugins: SAFE_MARKDOWN_REMARK_PLUGINS,
        urlTransform: (url: string) => sanitizeHref(url) ?? "",
        components,
      },
      normalized
    )
  );
}

/**
 * Pure render helper shared by ReasoningPanel.tsx and Node SSR unit tests.
 * Strictly guarantees lazy DOM rendering: when `isExpanded` is false, the
 * panel body and Markdown subtree are not created or mounted.
 */
export function renderReasoningPanelView({
  id,
  content,
  isThinking,
  isExpanded,
  onToggle,
  className,
  leadingIcon = null,
  trailingIcon = null,
  renderMarkdown = defaultRenderReasoningMarkdown,
}: ReasoningPanelViewProps): React.ReactElement | null {
  if (!content.trim()) {
    return null;
  }

  const panelId = buildReasoningPanelId(id);
  const outerClass = ["min-w-0 max-w-full", className].filter(Boolean).join(" ");

  return React.createElement(
    "div",
    {
      "data-testid": "reasoning-panel",
      "data-thinking": isThinking ? "true" : "false",
      "data-expanded": isExpanded ? "true" : "false",
      className: outerClass,
    },
    React.createElement(
      "button",
      {
        type: "button",
        onClick: onToggle,
        "aria-expanded": isExpanded,
        "aria-controls": panelId,
        "data-testid": "reasoning-panel-toggle",
        className: REASONING_PANEL_TOGGLE_CLASSES,
      },
      leadingIcon,
      React.createElement(
        "span",
        { className: "truncate" },
        getReasoningPanelLabel(isThinking)
      ),
      trailingIcon
    ),
    isExpanded
      ? React.createElement(
          "div",
          {
            id: panelId,
            "data-testid": "reasoning-panel-content",
            className: REASONING_PANEL_CONTENT_WRAPPER_CLASSES,
          },
          React.createElement(
            "div",
            { className: REASONING_PANEL_SCROLL_CLASSES },
            renderMarkdown(content, isThinking)
          )
        )
      : null
  );
}
