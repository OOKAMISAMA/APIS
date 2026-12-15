/**
 * Pure state, formatting, and disclosure view helpers for Workbench NodeContextPanel.
 * Uses plain TypeScript (.ts) + React.createElement so `node --test` can execute
 * direct SSR assertions without a JSX transpiler.
 */
import React from "react";

export interface NodeContextExpandState {
  sessionKey: string;
  expandedByNodeId: Record<string, boolean>;
}

const WARNING_LINE_RE = /⚠|严禁|禁止|禁忌/;

export function normalizeSessionKey(sessionId?: string | null): string {
  const trimmed = typeof sessionId === "string" ? sessionId.trim() : "";
  return trimmed || "__default__";
}

/**
 * Always starts with every node's Node Context collapsed (empty map),
 * regardless of whether node_context contains warning markers.
 */
export function createInitialNodeContextExpandState(
  sessionId?: string | null
): NodeContextExpandState {
  return {
    sessionKey: normalizeSessionKey(sessionId),
    expandedByNodeId: {},
  };
}

/**
 * Resolves whether a node's Node Context block is expanded within the active session.
 * Returns `false` (collapsed) by default and immediately returns `false` on session switch
 * without waiting for a React effect.
 */
export function isNodeContextExpanded(
  state: NodeContextExpandState,
  sessionId: string | null | undefined,
  nodeId: string
): boolean {
  if (state.sessionKey !== normalizeSessionKey(sessionId)) {
    return false;
  }
  return state.expandedByNodeId[nodeId] === true;
}

export function setNodeContextExpanded(
  state: NodeContextExpandState,
  sessionId: string | null | undefined,
  nodeId: string,
  expanded: boolean
): NodeContextExpandState {
  const nextKey = normalizeSessionKey(sessionId);
  const baseMap =
    state.sessionKey === nextKey ? state.expandedByNodeId : {};
  if (Boolean(baseMap[nodeId]) === expanded && state.sessionKey === nextKey) {
    return state;
  }
  const nextMap = { ...baseMap };
  if (expanded) {
    nextMap[nodeId] = true;
  } else {
    delete nextMap[nodeId];
  }
  return {
    sessionKey: nextKey,
    expandedByNodeId: nextMap,
  };
}

export function toggleNodeContextExpanded(
  state: NodeContextExpandState,
  sessionId: string | null | undefined,
  nodeId: string
): NodeContextExpandState {
  const currentlyExpanded = isNodeContextExpanded(state, sessionId, nodeId);
  return setNodeContextExpanded(state, sessionId, nodeId, !currentlyExpanded);
}

export function buildNodeContextContentId(
  surface: "desktop" | "mobile",
  nodeId: string
): string {
  const safeId = nodeId.replace(/[^A-Za-z0-9_-]/g, "_");
  return `node-context-body-${surface}-${safeId}`;
}

export function extractNodeContextWarningLines(nodeContext: string): string[] {
  if (!nodeContext) return [];
  return nodeContext
    .split("\n")
    .filter((line) => WARNING_LINE_RE.test(line));
}

/**
 * Strips redundant leading Markdown bullet and warning emoji so the collapsed
 * warning banner (which already renders an AlertTriangle icon) reads cleanly.
 */
export function formatWarningPreviewLine(line: string): string {
  const cleaned = line
    .replace(/^\s*[-*•]\s*/, "")
    .replace(/^⚠\uFE0F?\s*/, "")
    .trim();
  return cleaned || line.trim();
}

export function isWarningContextLine(line: string): boolean {
  return WARNING_LINE_RE.test(line);
}

export function summarizeNodeContext(nodeContext: string): {
  hasContent: boolean;
  charCount: number;
  summaryText: string;
} {
  const trimmed = nodeContext.trim();
  if (!trimmed) {
    return {
      hasContent: false,
      charCount: 0,
      summaryText: "未填写",
    };
  }
  const charCount = Array.from(nodeContext).length;
  return {
    hasContent: true,
    charCount,
    summaryText: `已填写 · ${charCount} 字`,
  };
}

export interface NodeContextDisclosureViewProps {
  nodeId: string;
  surface: "desktop" | "mobile";
  nodeContext: string;
  expanded: boolean;
  editing: boolean;
  onToggle: () => void;
  onStartEdit: () => void;
  renderChevron: (isOpen: boolean) => React.ReactNode;
  renderFileIcon: () => React.ReactNode;
  renderWarningIcon: () => React.ReactNode;
  renderEditIcon: () => React.ReactNode;
  editorSlot?: React.ReactNode;
}

export function renderNodeContextDisclosureView(
  props: NodeContextDisclosureViewProps
): React.ReactElement {
  const warningLines = extractNodeContextWarningLines(props.nodeContext);
  const summary = summarizeNodeContext(props.nodeContext);
  const contentId = buildNodeContextContentId(props.surface, props.nodeId);
  const isBodyOpen = props.expanded || props.editing;

  return React.createElement(
    React.Fragment,
    null,
    !isBodyOpen && warningLines.length > 0
      ? React.createElement(
          "div",
          {
            "data-testid": `node-context-warning-preview-${props.nodeId}`,
            className:
              "mt-2.5 flex items-start gap-1.5 rounded-md border border-amber-500/35 bg-amber-500/10 px-2 py-1.5 text-[11px] text-amber-700 dark:text-amber-300",
          },
          props.renderWarningIcon(),
          React.createElement(
            "span",
            { className: "line-clamp-2" },
            formatWarningPreviewLine(warningLines[0])
          )
        )
      : null,
    React.createElement(
      "div",
      {
        className:
          "mt-2.5 flex items-start justify-between gap-2 border-t border-border/70 pt-2",
      },
      React.createElement(
        "button",
        {
          type: "button",
          onClick: props.onToggle,
          "aria-expanded": isBodyOpen,
          "aria-controls": contentId,
          "data-testid": `toggle-node-context-${props.nodeId}`,
          className:
            "inline-flex min-w-0 flex-wrap items-center gap-x-1 gap-y-1 text-left text-[11px] font-medium text-muted-foreground hover:text-foreground",
        },
        React.createElement(
          "span",
          { className: "inline-flex shrink-0 items-center gap-1 whitespace-nowrap" },
          props.renderChevron(isBodyOpen),
          props.renderFileIcon(),
          React.createElement("span", null, "Node Context")
        ),
        React.createElement(
          "span",
          {
            "data-testid": `node-context-summary-${props.nodeId}`,
            className: summary.hasContent
              ? "shrink-0 whitespace-nowrap rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-foreground/80"
              : "shrink-0 whitespace-nowrap rounded px-1 py-0.5 font-mono text-[10px] text-muted-foreground/80",
          },
          summary.summaryText
        )
      ),
      !props.editing
        ? React.createElement(
            "button",
            {
              type: "button",
              onClick: props.onStartEdit,
              "data-testid": `edit-node-context-${props.nodeId}`,
              className:
                "inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded px-1.5 py-0.5 text-[11px] font-medium text-primary hover:bg-primary/10",
            },
            props.renderEditIcon(),
            React.createElement("span", null, "编辑备忘")
          )
        : null
    ),
    isBodyOpen && !props.editing
      ? React.createElement(
          "div",
          {
            id: contentId,
            "data-testid": `node-context-body-${props.nodeId}`,
            className:
              "mt-2 rounded-md border border-border/80 bg-card/90 p-2 font-mono text-[11px] leading-relaxed text-foreground/90 whitespace-pre-wrap break-words",
          },
          props.nodeContext
            ? props.nodeContext.split("\n").map((line, i) =>
                React.createElement(
                  "div",
                  {
                    key: i,
                    className: isWarningContextLine(line)
                      ? "font-semibold text-amber-600 dark:text-amber-300"
                      : undefined,
                  },
                  line || "\u00A0"
                )
              )
            : React.createElement(
                "span",
                { className: "text-muted-foreground" },
                "暂无 Node Context 备忘，点击右上角「编辑备忘」补充服务与运维禁忌。"
              )
        )
      : null,
    props.editing
      ? React.createElement("div", { id: contentId }, props.editorSlot)
      : null
  );
}
