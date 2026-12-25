import React, { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import Markdown from "react-markdown";
import { Check, Copy } from "lucide-react";
import {
  buildSafeMarkdownComponents,
  normalizeMarkdownInput,
  SAFE_MARKDOWN_REMARK_PLUGINS,
  sanitizeHref,
  type CodeBlockRenderProps,
} from "@/components/safeMarkdownCore";
import { cn } from "@/lib/utils";

export interface SafeMarkdownProps {
  content: string;
  className?: string;
  emptyFallback?: React.ReactNode;
  highlightWarnings?: boolean;
  size?: "xs" | "sm";
  streaming?: boolean;
}

function safeUrlTransform(url: string): string {
  return sanitizeHref(url) ?? "";
}

async function copyTextToClipboard(text: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall through to legacy textarea fallback.
    }
  }
  if (typeof document === "undefined") {
    return false;
  }
  try {
    const textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.setAttribute("readonly", "");
    textarea.style.position = "fixed";
    textarea.style.opacity = "0";
    textarea.style.pointerEvents = "none";
    document.body.appendChild(textarea);
    textarea.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}

const FencedCodeBlock: React.FC<CodeBlockRenderProps> = memo(({ lang, code }) => {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current) {
        clearTimeout(timerRef.current);
      }
    };
  }, []);

  const handleCopy = useCallback(() => {
    void copyTextToClipboard(code).then((ok) => {
      if (!ok) return;
      setCopied(true);
      if (timerRef.current) {
        clearTimeout(timerRef.current);
      }
      timerRef.current = setTimeout(() => {
        setCopied(false);
        timerRef.current = null;
      }, 1500);
    });
  }, [code]);

  return (
    <div
      data-md-code-block="true"
      className="my-2 w-full min-w-0 max-w-full overflow-hidden rounded-md border border-slate-300/90 bg-slate-950 text-slate-100 shadow-sm dark:border-slate-700/80"
    >
      <div className="flex items-center justify-between gap-2 border-b border-slate-800 bg-slate-900/90 px-2.5 py-1">
        <span className="truncate font-mono text-[10px] uppercase tracking-wider text-slate-300">
          {lang || "text"}
        </span>
        <button
          type="button"
          onClick={handleCopy}
          data-testid="md-code-copy-btn"
          aria-label={copied ? "已复制代码" : "复制代码"}
          className="inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded px-2.5 font-mono text-[11px] text-slate-300 transition-colors hover:bg-slate-800 hover:text-white focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-blue-400 md:min-h-0 md:h-6 md:px-1.5 md:text-[10px]"
        >
          {copied ? (
            <>
              <Check className="h-3 w-3 text-emerald-400" aria-hidden="true" />
              <span className="text-emerald-400">已复制</span>
            </>
          ) : (
            <>
              <Copy className="h-3 w-3" aria-hidden="true" />
              <span>复制</span>
            </>
          )}
        </button>
      </div>
      <pre className="apis-terminal-scroll max-w-full overflow-x-auto p-2.5 font-mono text-xs leading-relaxed">
        <code>{code}</code>
      </pre>
    </div>
  );
});

FencedCodeBlock.displayName = "FencedCodeBlock";

function renderInteractiveCodeBlock(props: CodeBlockRenderProps): React.ReactNode {
  return <FencedCodeBlock lang={props.lang} code={props.code} />;
}

const SafeMarkdownImpl: React.FC<SafeMarkdownProps> = ({
  content,
  className,
  emptyFallback = null,
  highlightWarnings = false,
  size = "xs",
  streaming = false,
}) => {
  const normalized = useMemo(() => normalizeMarkdownInput(content), [content]);
  const trimmed = normalized.trim();

  const components = useMemo(
    () =>
      buildSafeMarkdownComponents({
        size,
        highlightWarnings,
        renderCodeBlock: renderInteractiveCodeBlock,
      }),
    [size, highlightWarnings]
  );

  const renderedMarkdown = useMemo(() => {
    if (!trimmed) {
      return null;
    }
    return (
      <Markdown
        remarkPlugins={SAFE_MARKDOWN_REMARK_PLUGINS}
        urlTransform={safeUrlTransform}
        components={components}
      >
        {normalized}
      </Markdown>
    );
  }, [trimmed, normalized, components]);

  if (!trimmed) {
    if (streaming) {
      return (
        <div
          data-md-streaming="true"
          className={cn("min-w-0 max-w-full", className)}
        >
          <span className="inline-block h-3.5 w-1.5 animate-pulse bg-blue-400 align-middle" />
        </div>
      );
    }
    if (!emptyFallback) {
      return null;
    }
    return <>{emptyFallback}</>;
  }

  return (
    <div
      data-md-streaming={streaming ? "true" : undefined}
      className={cn(
        "min-w-0 max-w-full space-y-1 [&>*:first-child]:mt-0 [&>*:last-child]:mb-0",
        streaming && "apis-md-streaming",
        className
      )}
    >
      {renderedMarkdown}
    </div>
  );
};

export const SafeMarkdown = memo(SafeMarkdownImpl);
SafeMarkdown.displayName = "SafeMarkdown";
