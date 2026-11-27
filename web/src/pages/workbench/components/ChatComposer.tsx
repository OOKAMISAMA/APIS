import React, { useState } from "react";
import { Send, Square } from "lucide-react";

interface ChatComposerProps {
  disabled?: boolean;
  isRunning: boolean;
  boundNodeCount: number;
  onSend: (content: string) => void;
  onAbort: () => void;
}

export const ChatComposer: React.FC<ChatComposerProps> = ({
  disabled = false,
  isRunning,
  boundNodeCount,
  onSend,
  onAbort,
}) => {
  const [text, setText] = useState("");

  const handleSubmit = (e?: React.FormEvent) => {
    e?.preventDefault();
    const trimmed = text.trim();
    if (!trimmed || isRunning || disabled) return;
    onSend(trimmed);
    setText("");
  };

  return (
    <form
      onSubmit={handleSubmit}
      data-testid="workbench-composer"
      className="shrink-0 border-t border-border bg-card/95 px-3 py-2.5 backdrop-blur sm:px-5"
    >
      <div className="mx-auto flex w-full max-w-4xl items-end gap-2">
        <div className="min-w-0 flex-1">
          <textarea
            value={text}
            onChange={(e) => setText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey) {
                e.preventDefault();
                handleSubmit();
              }
            }}
            rows={1}
            disabled={disabled || isRunning}
            placeholder={
              boundNodeCount === 0
                ? "请先在顶栏绑定节点，或直接描述故障现象..."
                : "描述故障现象或追问...（Enter 发送，Shift+Enter 换行）"
            }
            data-testid="workbench-chat-input"
            className="max-h-32 min-h-[44px] w-full resize-none rounded-xl border border-input bg-background px-3.5 py-2.5 text-sm text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none disabled:opacity-60"
          />
        </div>

        {isRunning ? (
          <button
            type="button"
            onClick={onAbort}
            data-testid="workbench-abort-btn"
            className="inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 rounded-xl bg-rose-600 px-4 text-xs font-bold text-white shadow-sm transition-colors hover:bg-rose-500"
          >
            <Square className="h-3.5 w-3.5 fill-current" />
            <span className="hidden sm:inline">停止生成并中止命令</span>
            <span className="sm:hidden">中止</span>
          </button>
        ) : (
          <button
            type="submit"
            disabled={disabled || !text.trim()}
            data-testid="workbench-send-btn"
            className="inline-flex min-h-[44px] shrink-0 items-center justify-center gap-1.5 rounded-xl bg-primary px-4 text-xs font-semibold text-primary-foreground shadow-sm transition-colors hover:bg-primary/90 disabled:cursor-not-allowed disabled:opacity-45"
          >
            <Send className="h-3.5 w-3.5" />
            <span>发送</span>
          </button>
        )}
      </div>
    </form>
  );
};
