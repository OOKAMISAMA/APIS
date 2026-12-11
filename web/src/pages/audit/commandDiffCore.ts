import React from "react";
import {
  ArrowLeftRight,
  ChevronDown,
  ChevronUp,
  GitCompareArrows,
  WrapText,
} from "lucide-react";
import { cn } from "../../lib/utils.ts";
import {
  computeCommandDiff,
  splitDiffPartsByLine,
  type DiffPart,
} from "./auditUtils.ts";

export interface CommandDiffModel {
  beforeLines: DiffPart[][];
  afterLines: DiffPart[][];
  isMultilineDiff: boolean;
}

export function buildCommandDiffModel(
  originalCommand: string,
  finalCommand: string
): CommandDiffModel {
  const { beforeParts, afterParts } = computeCommandDiff(
    originalCommand,
    finalCommand
  );
  const beforeLines = splitDiffPartsByLine(beforeParts);
  const afterLines = splitDiffPartsByLine(afterParts);
  return {
    beforeLines,
    afterLines,
    isMultilineDiff: beforeLines.length > 1 || afterLines.length > 1,
  };
}

interface DiffPaneViewProps {
  variant: "before" | "after";
  lines: DiffPart[][];
  showLineNumbers: boolean;
  wrapLines: boolean;
}

function renderDiffPaneView({
  variant,
  lines,
  showLineNumbers,
  wrapLines,
}: DiffPaneViewProps): React.ReactElement {
  const isBefore = variant === "before";
  const prefixSymbol = isBefore ? "-" : "+";
  const highlightType = isBefore ? "removed" : "added";
  const renderedLines: (DiffPart[] | null)[] = lines.length > 0 ? lines : [null];

  return React.createElement(
    "div",
    {
      "data-testid": isBefore ? "audit-diff-before" : "audit-diff-after",
      className: cn(
        wrapLines ? "w-full min-w-0" : "w-max min-w-full",
        isBefore ? "bg-rose-950/35" : "bg-emerald-950/30"
      ),
    },
    renderedLines.map((lineParts, lineIdx) => {
      const isFirst = lineIdx === 0;
      const isLast = lineIdx === renderedLines.length - 1;

      const gutterChildren: React.ReactNode[] = [];
      if (showLineNumbers && lineParts !== null) {
        gutterChildren.push(
          React.createElement(
            "span",
            {
              key: "ln",
              className: cn(
                "text-[10px] tabular-nums",
                isBefore ? "text-rose-300/60" : "text-emerald-300/60"
              ),
            },
            String(lineIdx + 1)
          )
        );
      }
      gutterChildren.push(
        React.createElement("span", { key: "sym", className: "font-bold" }, prefixSymbol)
      );

      let contentNode: React.ReactNode;
      if (lineParts === null) {
        contentNode = React.createElement(
          "span",
          { className: "italic text-slate-500" },
          "(空)"
        );
      } else if (lineParts.length === 0) {
        contentNode = "\u00A0";
      } else {
        contentNode = lineParts.map((part, idx) =>
          part.type === highlightType
            ? React.createElement(
                "mark",
                {
                  key: idx,
                  className: cn(
                    "rounded px-0.5 underline [box-decoration-break:clone]",
                    isBefore
                      ? "bg-rose-500/35 text-rose-100 decoration-rose-400/70"
                      : "bg-emerald-500/30 text-emerald-100 decoration-emerald-400/70"
                  ),
                },
                part.text
              )
            : React.createElement("span", { key: idx }, part.text)
        );
      }

      return React.createElement(
        "div",
        {
          key: `${variant}-${lineIdx}`,
          "data-testid": isBefore
            ? "audit-diff-line-before"
            : "audit-diff-line-after",
          className: "flex min-w-0 items-stretch",
        },
        React.createElement(
          "span",
          {
            "aria-label": isFirst
              ? isBefore
                ? "修改前"
                : "修改后"
              : undefined,
            className: cn(
              "flex shrink-0 select-none items-start border-r font-mono leading-relaxed",
              showLineNumbers
                ? "w-14 justify-end gap-1.5 px-2"
                : "w-9 justify-center px-1",
              isFirst ? "pt-2.5" : "pt-0.5",
              isLast ? "pb-2.5" : "pb-0.5",
              isBefore
                ? "border-rose-500/25 bg-rose-500/15 text-rose-400"
                : "border-emerald-500/25 bg-emerald-500/15 text-emerald-400"
            ),
          },
          gutterChildren
        ),
        React.createElement(
          "div",
          {
            className: cn(
              "min-w-0 flex-1 px-3 font-mono text-xs leading-relaxed",
              isFirst ? "pt-2.5" : "pt-0.5",
              isLast ? "pb-2.5" : "pb-0.5",
              isBefore ? "text-rose-200/90" : "text-emerald-200/90",
              wrapLines
                ? "whitespace-pre-wrap break-words [overflow-wrap:anywhere]"
                : "whitespace-pre"
            ),
          },
          contentNode
        )
      );
    })
  );
}

export interface CommandDiffBlockViewProps {
  model: CommandDiffModel;
  wrapLines: boolean;
  expanded: boolean;
  overflowsHeight: boolean;
  viewportRef?: React.RefObject<HTMLDivElement | null>;
  onToggleWrap?: () => void;
  onToggleExpand?: () => void;
}

export function renderCommandDiffBlockView({
  model,
  wrapLines,
  expanded,
  overflowsHeight,
  viewportRef,
  onToggleWrap,
  onToggleExpand,
}: CommandDiffBlockViewProps): React.ReactElement {
  return React.createElement(
    "div",
    {
      "data-testid": "audit-command-diff",
      className:
        "min-w-0 max-w-full overflow-hidden rounded-lg border border-amber-500/40 bg-slate-950",
    },
    React.createElement(
      "div",
      {
        className:
          "flex min-w-0 items-center justify-between gap-2 border-b border-amber-500/25 bg-amber-500/10 px-3 py-2",
      },
      React.createElement(
        "div",
        {
          className:
            "flex min-w-0 items-center gap-2 text-xs font-medium text-amber-300",
          title: "原 AI 建议命令已被运维人员人工修订",
        },
        React.createElement(GitCompareArrows, {
          className: "h-3.5 w-3.5 shrink-0",
          "aria-hidden": "true",
        }),
        React.createElement(
          "span",
          { className: "truncate" },
          "修改前后命令对比（Diff）"
        )
      ),
      React.createElement(
        "button",
        {
          type: "button",
          onClick: onToggleWrap,
          "data-testid": "audit-diff-wrap-toggle",
          "aria-pressed": wrapLines,
          title: wrapLines
            ? "当前为自动换行，点击切换为横向滚动"
            : "当前为横向滚动，点击切换为自动换行",
          className:
            "inline-flex min-h-[26px] shrink-0 items-center gap-1 rounded border border-amber-500/35 bg-slate-900/90 px-2 py-0.5 text-[11px] font-medium text-amber-200 transition-colors hover:border-amber-400/60 hover:text-white",
        },
        wrapLines
          ? React.createElement(WrapText, {
              className: "h-3 w-3 shrink-0 text-emerald-400",
            })
          : React.createElement(ArrowLeftRight, {
              className: "h-3 w-3 shrink-0 text-blue-400",
            }),
        React.createElement("span", null, wrapLines ? "换行" : "滚动")
      )
    ),
    React.createElement(
      "div",
      {
        ref: viewportRef,
        "data-testid": "audit-command-diff-viewport",
        "data-wrap-mode": wrapLines ? "wrap" : "scroll",
        "data-diff-expanded": expanded ? "true" : "false",
        className: cn(
          "min-w-0 max-w-full",
          wrapLines
            ? "overflow-x-hidden"
            : "apis-terminal-scroll overflow-x-auto",
          !expanded && "max-h-[17rem] overflow-y-auto"
        ),
      },
      React.createElement(
        "div",
        {
          className: cn(
            "divide-y divide-slate-800/80 font-mono text-xs leading-relaxed",
            wrapLines ? "w-full min-w-0" : "w-max min-w-full"
          ),
        },
        renderDiffPaneView({
          variant: "before",
          lines: model.beforeLines,
          showLineNumbers: model.isMultilineDiff,
          wrapLines,
        }),
        renderDiffPaneView({
          variant: "after",
          lines: model.afterLines,
          showLineNumbers: model.isMultilineDiff,
          wrapLines,
        })
      )
    ),
    overflowsHeight || expanded
      ? React.createElement(
          "button",
          {
            type: "button",
            onClick: onToggleExpand,
            "data-testid": "audit-diff-expand-toggle",
            className:
              "flex w-full items-center justify-center gap-1 border-t border-slate-800 bg-slate-900/90 py-1.5 text-[11px] font-medium text-amber-300 transition-colors hover:bg-slate-800 hover:text-amber-200",
          },
          expanded
            ? React.createElement(
                React.Fragment,
                null,
                React.createElement(ChevronUp, { className: "h-3.5 w-3.5" }),
                React.createElement("span", null, "收起对比")
              )
            : React.createElement(
                React.Fragment,
                null,
                React.createElement(ChevronDown, { className: "h-3.5 w-3.5" }),
                React.createElement("span", null, "展开完整对比")
              )
        )
      : null
  );
}
