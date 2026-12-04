import React, { useEffect, useMemo, useState } from "react";
import {
  CheckCircle2,
  Edit3,
  Eye,
  Loader2,
  Save,
  Sparkles,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { api, APIError } from "@/lib/api";
import { cn } from "@/lib/utils";

const MAX_GLOBAL_CONTEXT_CHARS = 16000;

const QUICK_PREFERENCE_CHIPS = [
  "优先使用中文回复",
  "默认先排查日志再查网络",
  "高危变更前先提供回滚步骤",
  "执行任何命令前先简述诊断思路",
  "最终结论需包含根因分析与建议验证命令",
];

interface GlobalContextSectionProps {
  initialContext: string;
  onSaved: (nextContext: string) => void;
}

// ============================================================================
// Pure React Safe Markdown Renderer (Zero dangerouslySetInnerHTML)
// ============================================================================

function renderInlineMarkdown(text: string): React.ReactNode[] {
  const nodes: React.ReactNode[] = [];
  const tokenRe = /(`[^`]+`|\*\*[^*]+\*\*|\*[^*]+\*)/g;
  let lastIndex = 0;
  let key = 0;
  let match: RegExpExecArray | null;

  while ((match = tokenRe.exec(text)) !== null) {
    if (match.index > lastIndex) {
      nodes.push(
        <React.Fragment key={key++}>
          {text.slice(lastIndex, match.index)}
        </React.Fragment>
      );
    }
    const token = match[0];
    if (token.startsWith("`") && token.endsWith("`")) {
      nodes.push(
        <code
          key={key++}
          className="rounded bg-muted px-1.5 py-0.5 font-mono text-[12px] text-foreground"
        >
          {token.slice(1, -1)}
        </code>
      );
    } else if (token.startsWith("**") && token.endsWith("**")) {
      nodes.push(
        <strong key={key++} className="font-semibold text-foreground">
          {token.slice(2, -2)}
        </strong>
      );
    } else if (token.startsWith("*") && token.endsWith("*")) {
      nodes.push(
        <em key={key++} className="italic">
          {token.slice(1, -1)}
        </em>
      );
    }
    lastIndex = tokenRe.lastIndex;
  }

  if (lastIndex < text.length) {
    nodes.push(
      <React.Fragment key={key++}>{text.slice(lastIndex)}</React.Fragment>
    );
  }
  return nodes;
}

function SafeMarkdownPreview({ markdown }: { markdown: string }) {
  const blocks = useMemo(() => {
    const lines = markdown.replace(/\r\n/g, "\n").split("\n");
    const result: React.ReactNode[] = [];
    let i = 0;
    let blockKey = 0;

    while (i < lines.length) {
      const line = lines[i];

      // Fenced code block
      if (line.trimStart().startsWith("```")) {
        const codeLines: string[] = [];
        i += 1;
        while (i < lines.length && !lines[i].trimStart().startsWith("```")) {
          codeLines.push(lines[i]);
          i += 1;
        }
        if (i < lines.length) i += 1;
        result.push(
          <div
            key={blockKey++}
            className="apis-terminal-scroll overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 p-3 font-mono text-xs text-slate-100"
          >
            <pre className="whitespace-pre">{codeLines.join("\n")}</pre>
          </div>
        );
        continue;
      }

      // Blank line
      if (!line.trim()) {
        i += 1;
        continue;
      }

      // Headings
      const headingMatch = line.match(/^(#{1,3})\s+(.*)$/);
      if (headingMatch) {
        const level = headingMatch[1].length;
        const content = renderInlineMarkdown(headingMatch[2]);
        if (level === 1) {
          result.push(
            <h1
              key={blockKey++}
              className="border-b border-border pb-1 text-base font-bold text-foreground"
            >
              {content}
            </h1>
          );
        } else if (level === 2) {
          result.push(
            <h2
              key={blockKey++}
              className="text-sm font-semibold text-foreground"
            >
              {content}
            </h2>
          );
        } else {
          result.push(
            <h3
              key={blockKey++}
              className="text-xs font-semibold uppercase tracking-wide text-foreground"
            >
              {content}
            </h3>
          );
        }
        i += 1;
        continue;
      }

      // Blockquote
      if (line.trimStart().startsWith("> ")) {
        const quoteLines: string[] = [];
        while (i < lines.length && lines[i].trimStart().startsWith("> ")) {
          quoteLines.push(lines[i].trimStart().slice(2));
          i += 1;
        }
        result.push(
          <blockquote
            key={blockKey++}
            className="border-l-2 border-primary/60 pl-3 text-xs italic text-muted-foreground"
          >
            {quoteLines.map((ql, idx) => (
              <p key={idx}>{renderInlineMarkdown(ql)}</p>
            ))}
          </blockquote>
        );
        continue;
      }

      // Unordered list
      if (/^\s*[-*]\s+/.test(line)) {
        const listItems: string[] = [];
        while (i < lines.length && /^\s*[-*]\s+/.test(lines[i])) {
          listItems.push(lines[i].replace(/^\s*[-*]\s+/, ""));
          i += 1;
        }
        result.push(
          <ul
            key={blockKey++}
            className="list-disc space-y-1 pl-5 text-xs text-foreground/90"
          >
            {listItems.map((item, idx) => (
              <li key={idx}>{renderInlineMarkdown(item)}</li>
            ))}
          </ul>
        );
        continue;
      }

      // Ordered list
      if (/^\s*\d+\.\s+/.test(line)) {
        const listItems: string[] = [];
        while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
          listItems.push(lines[i].replace(/^\s*\d+\.\s+/, ""));
          i += 1;
        }
        result.push(
          <ol
            key={blockKey++}
            className="list-decimal space-y-1 pl-5 text-xs text-foreground/90"
          >
            {listItems.map((item, idx) => (
              <li key={idx}>{renderInlineMarkdown(item)}</li>
            ))}
          </ol>
        );
        continue;
      }

      // Paragraph
      const paraLines: string[] = [];
      while (
        i < lines.length &&
        lines[i].trim() &&
        !lines[i].trimStart().startsWith("```") &&
        !/^(#{1,3})\s+/.test(lines[i]) &&
        !lines[i].trimStart().startsWith("> ") &&
        !/^\s*[-*]\s+/.test(lines[i]) &&
        !/^\s*\d+\.\s+/.test(lines[i])
      ) {
        paraLines.push(lines[i]);
        i += 1;
      }
      result.push(
        <p key={blockKey++} className="text-xs leading-relaxed text-foreground/90">
          {renderInlineMarkdown(paraLines.join(" "))}
        </p>
      );
    }

    return result;
  }, [markdown]);

  if (!markdown.trim()) {
    return (
      <div className="py-12 text-center text-xs text-muted-foreground">
        暂无全局运维偏好内容，请切换到“编辑”模式填写或点击上方快捷偏好标签插入。
      </div>
    );
  }

  return <div className="space-y-3">{blocks}</div>;
}

export function GlobalContextSection({
  initialContext,
  onSaved,
}: GlobalContextSectionProps) {
  const [content, setContent] = useState(initialContext);
  const [mode, setMode] = useState<"edit" | "preview">("edit");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [savedNotice, setSavedNotice] = useState<string | null>(null);

  useEffect(() => {
    setContent(initialContext);
  }, [initialContext]);

  // Count Unicode code points (runes) to match Go backend utf8.RuneCountInString.
  const charCount = useMemo(() => Array.from(content).length, [content]);
  const isOverLimit = charCount > MAX_GLOBAL_CONTEXT_CHARS;
  const isNearLimit =
    charCount > MAX_GLOBAL_CONTEXT_CHARS * 0.85 && !isOverLimit;
  const isDirty = content !== initialContext;

  const handleInsertChip = (snippet: string) => {
    setError(null);
    setSavedNotice(null);
    if (content.includes(snippet)) return;
    const prefix = content.trim() ? `${content.replace(/\s+$/, "")}\n` : "";
    setContent(`${prefix}- ${snippet}`);
  };

  const handleSave = async () => {
    if (isOverLimit) {
      setError(`全局运维偏好不能超过 ${MAX_GLOBAL_CONTEXT_CHARS} 个字符`);
      return;
    }
    setSaving(true);
    setError(null);
    setSavedNotice(null);
    try {
      await api.settings.updateGlobalContext(content);
      onSaved(content);
      setSavedNotice("全局运维偏好已保存，将自动注入后续所有排障会话上下文");
    } catch (err) {
      setError(
        err instanceof APIError ? err.message : "保存全局运维偏好失败"
      );
    } finally {
      setSaving(false);
    }
  };

  return (
    <div data-testid="settings-section-context" className="space-y-5">
      {/* Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-lg font-semibold text-foreground">
            全局运维偏好（Global Context）
          </h2>
          <p className="mt-1 text-xs text-muted-foreground">
            使用 Markdown 描述通用运维习惯、团队规范与排查顺序，系统将在每轮 AI 推理时自动作为全局提示注入
          </p>
        </div>

        <Button
          type="button"
          size="sm"
          onClick={() => void handleSave()}
          disabled={saving || isOverLimit || !isDirty}
          data-testid="global-context-save-btn"
          className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[36px]"
        >
          {saving ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
          ) : (
            <Save className="h-3.5 w-3.5" />
          )}
          <span>保存偏好</span>
        </Button>
      </div>

      {error && (
        <div
          role="alert"
          className="flex items-center gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
        >
          <XCircle className="h-4 w-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {savedNotice && (
        <div
          role="status"
          data-testid="global-context-save-success"
          className="flex items-center gap-2.5 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-3.5 py-2.5 text-xs text-emerald-700 dark:text-emerald-300"
        >
          <CheckCircle2 className="h-4 w-4 shrink-0" />
          <span>{savedNotice}</span>
        </div>
      )}

      {/* Quick Insert Preference Chips */}
      <div className="space-y-2">
        <div className="flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
          <Sparkles className="h-3.5 w-3.5 text-primary" />
          <span>快速插入常用运维习惯</span>
        </div>
        <div className="flex flex-wrap gap-2">
          {QUICK_PREFERENCE_CHIPS.map((chip) => {
            const alreadyIncluded = content.includes(chip);
            return (
              <button
                key={chip}
                type="button"
                onClick={() => handleInsertChip(chip)}
                disabled={alreadyIncluded}
                data-testid={`context-chip-${chip}`}
                className={cn(
                  "min-h-[44px] rounded-full border px-3 text-xs transition-colors md:min-h-[30px]",
                  alreadyIncluded
                    ? "cursor-default border-emerald-500/35 bg-emerald-500/10 text-emerald-500 dark:text-emerald-300"
                    : "border-border bg-background text-muted-foreground hover:border-primary/40 hover:bg-primary/10 hover:text-foreground"
                )}
              >
                {alreadyIncluded ? `✓ ${chip}` : `+ ${chip}`}
              </button>
            );
          })}
        </div>
      </div>

      {/* Editor / Preview Card */}
      <div className="overflow-hidden rounded-xl border border-border bg-background/60">
        {/* Toolbar */}
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/25 px-3 py-2">
          <div
            role="tablist"
            aria-label="编辑器视图切换"
            className="inline-flex rounded-lg border border-border bg-background p-0.5"
          >
            <button
              type="button"
              role="tab"
              aria-selected={mode === "edit"}
              onClick={() => setMode("edit")}
              data-testid="context-tab-edit"
              className={cn(
                "inline-flex min-h-[44px] items-center gap-1.5 rounded-md px-3 text-xs font-medium transition-colors md:min-h-[30px]",
                mode === "edit"
                  ? "bg-primary/15 text-primary dark:text-blue-300"
                  : "text-muted-foreground hover:text-foreground"
              )}
            >
              <Edit3 className="h-3.5 w-3.5" />
              <span>编辑</span>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={mode === "preview"}
              onClick={() => setMode("preview")}
              data-testid="context-tab-preview"
              className={cn(
                "inline-flex min-h-[44px] items-center gap-1.5 rounded-md px-3 text-xs font-medium transition-colors md:min-h-[30px]",
                mode === "preview"
                  ? "bg-primary/15 text-primary dark:text-blue-300"
                  : "text-muted-foreground hover:text-foreground"
              )}
            >
              <Eye className="h-3.5 w-3.5" />
              <span>预览</span>
            </button>
          </div>

          <span
            data-testid="global-context-counter"
            className={cn(
              "font-mono text-xs",
              isOverLimit
                ? "font-semibold text-rose-400"
                : isNearLimit
                  ? "text-amber-400"
                  : "text-muted-foreground"
            )}
          >
            {charCount.toLocaleString()} /{" "}
            {MAX_GLOBAL_CONTEXT_CHARS.toLocaleString()}
          </span>
        </div>

        {/* Body */}
        {mode === "edit" ? (
          <textarea
            value={content}
            onChange={(e) => {
              setContent(e.target.value);
              setError(null);
              setSavedNotice(null);
            }}
            rows={14}
            placeholder={
              "## 通用排障习惯\n- 优先使用中文回复\n- 默认先排查 systemd / 应用日志再排查网络链路\n- 涉及配置修改前先备份原文件并给出回滚步骤"
            }
            aria-label="全局运维偏好 Markdown 编辑器"
            data-testid="global-context-textarea"
            className="w-full resize-y bg-transparent p-4 font-mono text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/70 focus:outline-none"
          />
        ) : (
          <div
            data-testid="global-context-preview"
            className="min-h-[310px] p-4"
          >
            <SafeMarkdownPreview markdown={content} />
          </div>
        )}
      </div>
    </div>
  );
}
