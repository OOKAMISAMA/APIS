import React from "react";
import { cn } from "@/lib/utils";

export interface SafeMarkdownProps {
  content: string;
  className?: string;
  emptyFallback?: React.ReactNode;
  highlightWarnings?: boolean;
  size?: "xs" | "sm";
  streaming?: boolean;
}

const WARNING_PATTERN = /⚠|严禁|禁止|禁忌|不可直接|切勿/;

/**
 * Renders inline markdown tokens (`code`, **bold**, *italic*) purely with React nodes.
 * Never uses dangerouslySetInnerHTML.
 */
function renderInline(text: string): React.ReactNode[] {
  const nodes: React.ReactNode[] = [];
  const tokenRegex = /(`[^`]+`|\*\*[^*]+\*\*|\*[^*]+\*)/g;
  let lastIndex = 0;
  let match: RegExpExecArray | null;
  let key = 0;

  while ((match = tokenRegex.exec(text)) !== null) {
    if (match.index > lastIndex) {
      nodes.push(text.slice(lastIndex, match.index));
    }
    const token = match[0];
    if (token.startsWith("`") && token.endsWith("`") && token.length > 2) {
      nodes.push(
        <code
          key={`inline-${key++}`}
          className="break-all rounded border border-border/80 bg-muted/80 px-1 py-0.5 font-mono text-[11px] text-blue-600 dark:text-blue-300"
        >
          {token.slice(1, -1)}
        </code>
      );
    } else if (token.startsWith("**") && token.endsWith("**") && token.length > 4) {
      nodes.push(
        <strong
          key={`inline-${key++}`}
          className="font-semibold text-foreground"
        >
          {token.slice(2, -2)}
        </strong>
      );
    } else if (token.startsWith("*") && token.endsWith("*") && token.length > 2) {
      nodes.push(
        <em key={`inline-${key++}`} className="italic">
          {token.slice(1, -1)}
        </em>
      );
    } else {
      nodes.push(token);
    }
    lastIndex = match.index + token.length;
  }

  if (lastIndex < text.length) {
    nodes.push(text.slice(lastIndex));
  }

  return nodes.length > 0 ? nodes : [text];
}

export const SafeMarkdown: React.FC<SafeMarkdownProps> = ({
  content,
  className,
  emptyFallback = null,
  highlightWarnings = false,
  size = "xs",
  streaming = false,
}) => {
  const trimmed = content.trim();
  if (!trimmed) {
    if (streaming) {
      return (
        <div className={cn("min-w-0 max-w-full", className)}>
          <span className="inline-block h-3.5 w-1.5 animate-pulse bg-blue-400 align-middle" />
        </div>
      );
    }
    if (!emptyFallback) {
      return null;
    }
    return <>{emptyFallback}</>;
  }

  const bodyTextClass =
    size === "sm" ? "text-[13px] leading-6" : "text-xs leading-relaxed";

  const lines = content.replace(/\r\n/g, "\n").split("\n");
  const blocks: React.ReactNode[] = [];
  let i = 0;
  let blockKey = 0;

  while (i < lines.length) {
    const line = lines[i];

    // Fenced code block (gracefully supports unclosed fence while streaming)
    if (line.trim().startsWith("```")) {
      const lang = line.trim().slice(3).trim();
      const codeLines: string[] = [];
      i += 1;
      while (i < lines.length && !lines[i].trim().startsWith("```")) {
        codeLines.push(lines[i]);
        i += 1;
      }
      if (i < lines.length) {
        i += 1; // skip closing fence
      }
      blocks.push(
        <div
          key={`b-${blockKey++}`}
          className="my-2 w-full min-w-0 max-w-full overflow-hidden rounded-md border border-border bg-slate-950 text-slate-100"
        >
          {lang && (
            <div className="border-b border-slate-800 px-2.5 py-1 font-mono text-[10px] uppercase tracking-wider text-slate-400">
              {lang}
            </div>
          )}
          <pre className="apis-terminal-scroll max-w-full overflow-x-auto p-2.5 font-mono text-xs leading-relaxed">
            <code>{codeLines.join("\n")}</code>
          </pre>
        </div>
      );
      continue;
    }

    // Blank line
    if (!line.trim()) {
      i += 1;
      continue;
    }

    // Horizontal rule
    if (/^(-{3,}|\*{3,}|_{3,})$/.test(line.trim())) {
      blocks.push(
        <hr key={`b-${blockKey++}`} className="my-3 border-border" />
      );
      i += 1;
      continue;
    }

    // Headings (# to ####)
    const headingMatch = /^(#{1,4})\s+(.*)$/.exec(line.trim());
    if (headingMatch) {
      const level = headingMatch[1].length;
      const text = headingMatch[2];
      const headingClass =
        level === 1
          ? "mt-3 mb-1.5 border-b border-border/60 pb-1 text-sm font-bold text-foreground break-words [overflow-wrap:anywhere]"
          : level === 2
            ? size === "sm"
              ? "mt-3 mb-1 text-[13px] font-bold text-blue-600 dark:text-blue-400 break-words [overflow-wrap:anywhere]"
              : "mt-3 mb-1 text-xs font-bold uppercase tracking-wide text-blue-600 dark:text-blue-400 break-words [overflow-wrap:anywhere]"
            : level === 3
              ? "mt-2.5 mb-1 text-[13px] font-semibold text-foreground break-words [overflow-wrap:anywhere]"
              : "mt-2 mb-0.5 text-xs font-semibold text-foreground/90 break-words [overflow-wrap:anywhere]";
      blocks.push(
        <div key={`b-${blockKey++}`} className={headingClass}>
          {renderInline(text)}
        </div>
      );
      i += 1;
      continue;
    }

    // Blockquote
    if (line.trim().startsWith(">")) {
      const quoteLines: string[] = [];
      while (i < lines.length && lines[i].trim().startsWith(">")) {
        quoteLines.push(lines[i].trim().replace(/^>\s?/, ""));
        i += 1;
      }
      const joined = quoteLines.join("\n");
      const isWarning = highlightWarnings && WARNING_PATTERN.test(joined);
      blocks.push(
        <blockquote
          key={`b-${blockKey++}`}
          className={cn(
            "my-2 min-w-0 max-w-full rounded-r-md border-l-2 px-3 py-1.5 break-words [overflow-wrap:anywhere]",
            bodyTextClass,
            isWarning
              ? "border-amber-500 bg-amber-500/10 text-amber-700 dark:text-amber-300"
              : "border-border bg-muted/40 text-muted-foreground"
          )}
        >
          {quoteLines.map((ql, idx) => (
            <p key={idx} className="break-words [overflow-wrap:anywhere]">
              {renderInline(ql)}
            </p>
          ))}
        </blockquote>
      );
      continue;
    }

    // Unordered list
    if (/^\s*[-*+]\s+/.test(line)) {
      const items: string[] = [];
      while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
        items.push(lines[i].replace(/^\s*[-*+]\s+/, ""));
        i += 1;
      }
      blocks.push(
        <ul
          key={`b-${blockKey++}`}
          className={cn(
            "my-1.5 min-w-0 max-w-full list-disc space-y-1 pl-4 text-foreground/90",
            bodyTextClass
          )}
        >
          {items.map((item, idx) => (
            <li
              key={idx}
              className={cn(
                "break-words [overflow-wrap:anywhere]",
                highlightWarnings &&
                  WARNING_PATTERN.test(item) &&
                  "font-medium text-amber-600 dark:text-amber-300"
              )}
            >
              {renderInline(item)}
            </li>
          ))}
        </ul>
      );
      continue;
    }

    // Ordered list
    if (/^\s*\d+\.\s+/.test(line)) {
      const items: string[] = [];
      while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
        items.push(lines[i].replace(/^\s*\d+\.\s+/, ""));
        i += 1;
      }
      blocks.push(
        <ol
          key={`b-${blockKey++}`}
          className={cn(
            "my-1.5 min-w-0 max-w-full list-decimal space-y-1 pl-4 text-foreground/90",
            bodyTextClass
          )}
        >
          {items.map((item, idx) => (
            <li
              key={idx}
              className={cn(
                "break-words [overflow-wrap:anywhere]",
                highlightWarnings &&
                  WARNING_PATTERN.test(item) &&
                  "font-medium text-amber-600 dark:text-amber-300"
              )}
            >
              {renderInline(item)}
            </li>
          ))}
        </ol>
      );
      continue;
    }

    // Regular paragraph
    const paraLines: string[] = [];
    while (
      i < lines.length &&
      lines[i].trim() !== "" &&
      !lines[i].trim().startsWith("```") &&
      !/^(-{3,}|\*{3,}|_{3,})$/.test(lines[i].trim()) &&
      !/^(#{1,4})\s+/.test(lines[i].trim()) &&
      !lines[i].trim().startsWith(">") &&
      !/^\s*[-*+]\s+/.test(lines[i]) &&
      !/^\s*\d+\.\s+/.test(lines[i])
    ) {
      paraLines.push(lines[i]);
      i += 1;
    }
    const text = paraLines.join("\n");
    const isWarning = highlightWarnings && WARNING_PATTERN.test(text);
    blocks.push(
      <p
        key={`b-${blockKey++}`}
        className={cn(
          "my-1.5 min-w-0 max-w-full whitespace-pre-wrap break-words [overflow-wrap:anywhere]",
          bodyTextClass,
          isWarning
            ? "rounded-md border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 font-medium text-amber-700 dark:text-amber-300"
            : "text-foreground/90"
        )}
      >
        {renderInline(text)}
      </p>
    );
  }

  return (
    <div className={cn("min-w-0 max-w-full space-y-1", className)}>
      {blocks}
      {streaming && (
        <span className="inline-block h-3.5 w-1.5 animate-pulse bg-blue-400 align-middle" />
      )}
    </div>
  );
};
