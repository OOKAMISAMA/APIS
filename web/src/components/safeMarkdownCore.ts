import React from "react";
import type { Components } from "react-markdown";
import remarkBreaks from "remark-breaks";
import remarkCjkFriendly from "remark-cjk-friendly";
import remarkGfm from "remark-gfm";

export const WARNING_PATTERN = /⚠|严禁|禁止|禁忌|不可直接|切勿/;

const ALLOWED_HREF_PROTOCOLS = new Set(["http:", "https:", "mailto:"]);

const BLOCK_CONTAINER_TYPES = new Set(["root", "blockquote", "listItem"]);

interface MdastNode {
  type: string;
  value?: string;
  children?: MdastNode[];
}

/**
 * Sanitizes a Markdown link href against a strict protocol allowlist.
 * Only allows explicit `http:`, `https:`, and `mailto:` URLs.
 * Rejects `javascript:`, `data:`, `vbscript:`, control-character obfuscation,
 * scheme-relative `//` URLs, and malformed/empty values.
 */
export function sanitizeHref(rawHref?: string | null): string | null {
  if (typeof rawHref !== "string") {
    return null;
  }
  const trimmed = rawHref.trim();
  if (!trimmed) {
    return null;
  }
  // Reject control chars (NUL, tab, CR/LF, etc.) commonly used to obfuscate schemes.
  if (/[\u0000-\u001F\u007F]/.test(trimmed)) {
    return null;
  }
  // Reject scheme-relative URLs (e.g. //evil.example).
  if (trimmed.startsWith("//")) {
    return null;
  }

  try {
    const parsed = new URL(trimmed);
    const protocol = parsed.protocol.toLowerCase();
    if (!ALLOWED_HREF_PROTOCOLS.has(protocol)) {
      return null;
    }
    return parsed.href;
  } catch {
    return null;
  }
}

/**
 * Formats the read-only placeholder used in place of Markdown `<img>` tags
 * to prevent prompt-injection tracking pixels from triggering automatic requests.
 */
export function formatBlockedImagePlaceholder(alt?: string | null): string {
  const label = typeof alt === "string" && alt.trim() ? alt.trim() : "未命名图片";
  return `[已拦截外链图片: ${label}]`;
}

/**
 * Remark plugin that converts all raw `html` mdast nodes into safe `text` nodes:
 * - Block-level HTML nodes (direct children of root/blockquote/listItem) are wrapped
 *   in a paragraph containing a text node so standalone tags like `<configuration>`
 *   or `<script>` render cleanly with paragraph spacing and word-wrapping.
 * - Inline HTML nodes (e.g. `<node-id>`, `<nil>`, `<stdout>`) become plain text nodes.
 *
 * This guarantees angle-bracket ops text is never silently dropped AND raw HTML
 * can never be interpreted as DOM elements (zero rehype-raw / zero innerHTML).
 */
export function remarkPreserveHtmlAsText() {
  function transform(node: MdastNode): void {
    if (!Array.isArray(node.children)) {
      return;
    }
    const isBlockContainer = BLOCK_CONTAINER_TYPES.has(node.type);
    const nextChildren: MdastNode[] = [];

    for (const child of node.children) {
      if (child.type === "html") {
        const rawText = typeof child.value === "string" ? child.value : "";
        if (isBlockContainer) {
          nextChildren.push({
            type: "paragraph",
            children: [{ type: "text", value: rawText }],
          });
        } else {
          nextChildren.push({
            type: "text",
            value: rawText,
          });
        }
      } else {
        transform(child);
        nextChildren.push(child);
      }
    }

    node.children = nextChildren;
  }

  return (tree: MdastNode) => {
    transform(tree);
  };
}

/**
 * Shared remark plugin pipeline (module-level constant for stable referential identity).
 */
export const SAFE_MARKDOWN_REMARK_PLUGINS = [
  remarkGfm,
  remarkCjkFriendly,
  remarkBreaks,
  remarkPreserveHtmlAsText,
];

/**
 * Recursively extracts plain text from React children for warning detection and code copy.
 */
export function extractReactText(node: React.ReactNode): string {
  if (typeof node === "string" || typeof node === "number") {
    return String(node);
  }
  if (Array.isArray(node)) {
    return node.map(extractReactText).join("");
  }
  if (React.isValidElement<{ children?: React.ReactNode }>(node)) {
    return extractReactText(node.props.children);
  }
  return "";
}

/**
 * Normalizes line endings without altering Markdown content semantics.
 */
export function normalizeMarkdownInput(content: string): string {
  return content.replace(/\r\n?/g, "\n");
}

function joinClasses(...values: Array<string | false | null | undefined>): string {
  return values.filter(Boolean).join(" ");
}

export interface CodeBlockRenderProps {
  lang: string;
  code: string;
}

export interface BuildSafeMarkdownComponentsOptions {
  size: "xs" | "sm";
  highlightWarnings: boolean;
  renderCodeBlock?: (props: CodeBlockRenderProps) => React.ReactNode;
}

function defaultRenderCodeBlock({ lang, code }: CodeBlockRenderProps): React.ReactNode {
  return React.createElement(
    "div",
    {
      "data-md-code-block": "true",
      className:
        "my-2 w-full min-w-0 max-w-full overflow-hidden rounded-md border border-slate-300/90 bg-slate-950 text-slate-100 shadow-sm dark:border-slate-700/80",
    },
    React.createElement(
      "div",
      {
        className:
          "flex items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1",
      },
      React.createElement(
        "span",
        {
          className:
            "truncate font-mono text-[10px] uppercase tracking-wider text-slate-300",
        },
        lang || "text"
      )
    ),
    React.createElement(
      "pre",
      {
        className:
          "apis-terminal-scroll max-w-full overflow-x-auto p-2.5 font-mono text-xs leading-relaxed",
      },
      React.createElement("code", null, code)
    )
  );
}

/**
 * Extracts language identifier and raw code string from react-markdown's `<pre><code>` child.
 */
export function extractCodeBlockFromPreChildren(children: React.ReactNode): CodeBlockRenderProps {
  const childArray = React.Children.toArray(children);
  const firstChild = childArray[0];

  if (
    React.isValidElement<{ className?: string; children?: React.ReactNode }>(
      firstChild
    )
  ) {
    const className = firstChild.props.className || "";
    const langMatch = /language-([^\s]+)/.exec(className);
    const lang = langMatch ? langMatch[1] : "";
    const rawCode = extractReactText(firstChild.props.children).replace(/\n$/, "");
    return { lang, code: rawCode };
  }

  return {
    lang: "",
    code: extractReactText(children).replace(/\n$/, ""),
  };
}

/**
 * Builds the `react-markdown` custom components map with strict security rules,
 * semantic headings, scrollable GFM tables, and optional warning highlights.
 */
export function buildSafeMarkdownComponents({
  size,
  highlightWarnings,
  renderCodeBlock = defaultRenderCodeBlock,
}: BuildSafeMarkdownComponentsOptions): Components {
  const isSm = size === "sm";
  const bodyTextClass = isSm ? "text-[13px] leading-6" : "text-xs leading-relaxed";

  return {
    h1({ children }) {
      return React.createElement(
        "h1",
        {
          className: joinClasses(
            "mt-3.5 mb-1.5 min-w-0 max-w-full border-b border-border/60 pb-1 font-bold text-foreground break-words",
            isSm ? "text-[17px] leading-6" : "text-sm leading-5"
          ),
        },
        children
      );
    },
    h2({ children }) {
      return React.createElement(
        "h2",
        {
          className: joinClasses(
            "min-w-0 max-w-full font-bold text-blue-600 dark:text-blue-400 break-words",
            isSm ? "mt-3 mb-1.5 text-[15px] leading-6" : "mt-2.5 mb-1 text-[13px] leading-5"
          ),
        },
        children
      );
    },
    h3({ children }) {
      return React.createElement(
        "h3",
        {
          className: joinClasses(
            "min-w-0 max-w-full font-semibold text-foreground break-words",
            isSm ? "mt-2.5 mb-1 text-[14px] leading-5" : "mt-2 mb-0.5 text-xs leading-5"
          ),
        },
        children
      );
    },
    h4({ children }) {
      return React.createElement(
        "h4",
        {
          className: joinClasses(
            "mt-2 mb-0.5 min-w-0 max-w-full font-semibold text-foreground/95 break-words",
            isSm ? "text-[13px] leading-5" : "text-xs leading-4"
          ),
        },
        children
      );
    },
    h5({ children }) {
      return React.createElement(
        "h5",
        {
          className: joinClasses(
            "mt-1.5 mb-0.5 min-w-0 max-w-full font-semibold text-foreground/90 break-words",
            isSm ? "text-xs leading-5" : "text-[11px] leading-4"
          ),
        },
        children
      );
    },
    h6({ children }) {
      return React.createElement(
        "h6",
        {
          className: joinClasses(
            "mt-1.5 mb-0.5 min-w-0 max-w-full font-medium text-muted-foreground break-words",
            isSm ? "text-xs leading-5" : "text-[11px] leading-4"
          ),
        },
        children
      );
    },
    p({ children }) {
      const isWarning =
        highlightWarnings && WARNING_PATTERN.test(extractReactText(children));
      return React.createElement(
        "p",
        {
          className: joinClasses(
            "my-1.5 min-w-0 max-w-full break-words",
            bodyTextClass,
            isWarning
              ? "rounded-md border border-amber-500/35 bg-amber-500/10 px-2.5 py-1.5 font-medium text-amber-700 dark:text-amber-300"
              : "text-foreground/90"
          ),
        },
        children
      );
    },
    blockquote({ children }) {
      const isWarning =
        highlightWarnings && WARNING_PATTERN.test(extractReactText(children));
      return React.createElement(
        "blockquote",
        {
          className: joinClasses(
            "my-2 min-w-0 max-w-full rounded-r-md border-l-2 px-3 py-1.5 break-words [&>p:first-child]:mt-0 [&>p:last-child]:mb-0 [&>p]:rounded-none [&>p]:border-0 [&>p]:bg-transparent [&>p]:p-0",
            bodyTextClass,
            isWarning
              ? "border-amber-500 bg-amber-500/10 text-amber-700 dark:text-amber-300 [&>p]:text-amber-700 dark:[&>p]:text-amber-300"
              : "border-border bg-muted/40 text-muted-foreground [&>p]:text-muted-foreground"
          ),
        },
        children
      );
    },
    ul({ children, className }) {
      const isTaskList =
        typeof className === "string" && className.includes("contains-task-list");
      return React.createElement(
        "ul",
        {
          className: joinClasses(
            "my-1.5 min-w-0 max-w-full space-y-1 text-foreground/90 [&_ul]:my-1 [&_ol]:my-1",
            isTaskList ? "list-none pl-1" : "list-disc pl-5",
            bodyTextClass
          ),
        },
        children
      );
    },
    ol({ children, start }) {
      return React.createElement(
        "ol",
        {
          start,
          className: joinClasses(
            "my-1.5 min-w-0 max-w-full list-decimal space-y-1 pl-5 text-foreground/90 [&_ul]:my-1 [&_ol]:my-1",
            bodyTextClass
          ),
        },
        children
      );
    },
    li({ children, className }) {
      const isTaskItem =
        typeof className === "string" && className.includes("task-list-item");
      const isWarning =
        highlightWarnings && WARNING_PATTERN.test(extractReactText(children));
      return React.createElement(
        "li",
        {
          className: joinClasses(
            "min-w-0 break-words [&>p]:my-0.5",
            isTaskItem && "list-none",
            isWarning && "font-medium text-amber-600 dark:text-amber-300"
          ),
        },
        children
      );
    },
    input({ type, checked }) {
      if (type === "checkbox") {
        return React.createElement("input", {
          type: "checkbox",
          checked: Boolean(checked),
          readOnly: true,
          disabled: true,
          "aria-label": checked ? "已完成任务项" : "未完成任务项",
          className:
            "mr-1.5 h-3.5 w-3.5 rounded border-border accent-primary align-middle",
        });
      }
      return null;
    },
    hr() {
      return React.createElement("hr", { className: "my-3 border-border" });
    },
    strong({ children }) {
      return React.createElement(
        "strong",
        { className: "font-semibold text-foreground" },
        children
      );
    },
    em({ children }) {
      return React.createElement("em", { className: "italic" }, children);
    },
    del({ children }) {
      return React.createElement(
        "del",
        { className: "line-through text-muted-foreground" },
        children
      );
    },
    a({ href, children }) {
      const safeHref = sanitizeHref(href);
      if (!safeHref) {
        return React.createElement(
          "span",
          {
            "data-blocked-link": "true",
            className: "text-foreground/90 break-words",
          },
          children
        );
      }
      return React.createElement(
        "a",
        {
          href: safeHref,
          target: "_blank",
          rel: "noopener noreferrer",
          className:
            "text-blue-600 underline decoration-blue-500/40 underline-offset-2 transition-colors hover:text-blue-700 hover:decoration-blue-600 dark:text-blue-400 dark:hover:text-blue-300 break-words",
        },
        children
      );
    },
    img({ alt }) {
      return React.createElement(
        "span",
        {
          "data-blocked-image": "true",
          className:
            "inline-flex max-w-full items-center rounded border border-border/80 bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground break-words",
        },
        formatBlockedImagePlaceholder(alt)
      );
    },
    table({ children }) {
      return React.createElement(
        "div",
        {
          "data-md-table-wrapper": "true",
          className:
            "apis-terminal-scroll my-2 w-full min-w-0 max-w-full overflow-x-auto rounded-md border border-border bg-background/40",
        },
        React.createElement(
          "table",
          {
            className: "w-full min-w-max border-collapse text-left font-sans text-xs",
          },
          children
        )
      );
    },
    thead({ children }) {
      return React.createElement(
        "thead",
        { className: "border-b border-border bg-muted/60 text-foreground" },
        children
      );
    },
    tbody({ children }) {
      return React.createElement(
        "tbody",
        { className: "divide-y divide-border/70" },
        children
      );
    },
    tr({ children }) {
      return React.createElement(
        "tr",
        { className: "transition-colors hover:bg-muted/30" },
        children
      );
    },
    th({ children, style, align }) {
      const mergedStyle =
        align && (!style || !style.textAlign)
          ? { ...style, textAlign: align }
          : style;
      return React.createElement(
        "th",
        {
          style: mergedStyle,
          className:
            "whitespace-nowrap border-r border-border/60 px-2.5 py-1.5 font-semibold text-foreground last:border-r-0",
        },
        children
      );
    },
    td({ children, style, align }) {
      const mergedStyle =
        align && (!style || !style.textAlign)
          ? { ...style, textAlign: align }
          : style;
      return React.createElement(
        "td",
        {
          style: mergedStyle,
          className:
            "max-w-[360px] break-words border-r border-border/60 px-2.5 py-1.5 align-top text-foreground/90 last:border-r-0",
        },
        children
      );
    },
    pre({ children }) {
      const { lang, code } = extractCodeBlockFromPreChildren(children);
      return renderCodeBlock({ lang, code });
    },
    code({ children }) {
      return React.createElement(
        "code",
        {
          className:
            "break-words [overflow-wrap:anywhere] rounded border border-border/80 bg-muted/80 px-1 py-0.5 font-mono text-[11px] text-blue-600 dark:text-blue-300",
        },
        children
      );
    },
  };
}
