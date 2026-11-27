import React from "react";
import { cn } from "@/lib/utils";

interface SafeMarkdownProps {
  content: string;
  className?: string;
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
    if (token.startsWith("`") && token.endsWith("`")) {
      nodes.push(
        <code
          key={`inline-${key++}`}
          className="rounded border border-border/80 bg-muted/80 px-1 py-0.5 font-mono text-[11px] text-blue-600 dark:text-blue-300"
        >
          {token.slice(1, -1)}
        </code>
      );
    } else if (token.startsWith("**") && token.endsWith("**")) {
      nodes.push(
        <strong
          key={`inline-${key++}`}
          className="font-semibold text-foreground"
        >
          {token.slice(2, -2)}
        </strong>
      );
    } else if (token.startsWith("*") && token.endsWith("*")) {
      nodes.push(
        <em key={`inline-${key++}`} className="italic">
          {token.slice(1, -1)}
        </em>
      );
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
}) => {
  const trimmed = content.trim();
  if (!trimmed) {
    return (
      <div className={cn("text-xs text-muted-foreground", className)}>
        暂无内容。点击「快速插入模板」或直接输入该节点的服务清单、日志路径与运维禁忌。
      </div>
    );
  }

  const lines = content.replace(/\r\n/g, "\n").split("\n");
  const blocks: React.ReactNode[] = [];
  let i = 0;
  let blockKey = 0;

  while (i < lines.length) {
    const line = lines[i];

    // Fenced code block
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
          className="my-2 overflow-hidden rounded-md border border-border bg-slate-950 text-slate-100"
        >
          {lang && (
            <div className="border-b border-slate-800 px-2.5 py-1 font-mono text-[10px] uppercase tracking-wider text-slate-400">
              {lang}
            </div>
          )}
          <pre className="apis-terminal-scroll p-2.5 text-xs leading-relaxed">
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

    // Headings
    const headingMatch = /^(#{1,3})\s+(.*)$/.exec(line.trim());
    if (headingMatch) {
      const level = headingMatch[1].length;
      const text = headingMatch[2];
      const headingClass =
        level === 1
          ? "mt-3 mb-1.5 text-sm font-bold text-foreground border-b border-border/60 pb-1"
          : level === 2
            ? "mt-3 mb-1 text-xs font-bold uppercase tracking-wide text-blue-600 dark:text-blue-400"
            : "mt-2 mb-1 text-xs font-semibold text-foreground";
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
      const isWarning = WARNING_PATTERN.test(joined);
      blocks.push(
        <blockquote
          key={`b-${blockKey++}`}
          className={cn(
            "my-2 rounded-r-md border-l-2 px-3 py-1.5 text-xs leading-relaxed",
            isWarning
              ? "border-amber-500 bg-amber-500/10 text-amber-700 dark:text-amber-300"
              : "border-border bg-muted/40 text-muted-foreground"
          )}
        >
          {quoteLines.map((ql, idx) => (
            <p key={idx}>{renderInline(ql)}</p>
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
          className="my-1.5 list-disc space-y-1 pl-4 text-xs leading-relaxed text-foreground/90"
        >
          {items.map((item, idx) => (
            <li
              key={idx}
              className={cn(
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
          className="my-1.5 list-decimal space-y-1 pl-4 text-xs leading-relaxed text-foreground/90"
        >
          {items.map((item, idx) => (
            <li
              key={idx}
              className={cn(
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
      !/^(#{1,3})\s+/.test(lines[i].trim()) &&
      !lines[i].trim().startsWith(">") &&
      !/^\s*[-*+]\s+/.test(lines[i]) &&
      !/^\s*\d+\.\s+/.test(lines[i])
    ) {
      paraLines.push(lines[i]);
      i += 1;
    }
    const text = paraLines.join("\n");
    const isWarning = WARNING_PATTERN.test(text);
    blocks.push(
      <p
        key={`b-${blockKey++}`}
        className={cn(
          "my-1.5 whitespace-pre-wrap break-words text-xs leading-relaxed",
          isWarning
            ? "rounded-md border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 font-medium text-amber-700 dark:text-amber-300"
            : "text-foreground/90"
        )}
      >
        {renderInline(text)}
      </p>
    );
  }

  return <div className={cn("space-y-1", className)}>{blocks}</div>;
};
