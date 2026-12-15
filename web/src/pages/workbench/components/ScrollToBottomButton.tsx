import React from "react";
import { ArrowDown } from "lucide-react";
import { cn } from "@/lib/utils";

export interface ScrollToBottomButtonProps {
  visible: boolean;
  hasUnreadUpdate?: boolean;
  onClick: () => void;
}

/**
 * Floating jump-to-latest button centered above the chat composer (and above
 * MobilePendingBar when present). Smoothly animates in/out and displays a
 * subtle pulsing indicator when new streaming output arrives while reading history.
 */
export const ScrollToBottomButton: React.FC<ScrollToBottomButtonProps> = ({
  visible,
  hasUnreadUpdate = false,
  onClick,
}) => {
  return (
    <div
      aria-hidden={!visible}
      className={cn(
        "pointer-events-none absolute inset-x-0 bottom-3.5 z-20 flex justify-center transition-all duration-200 ease-out",
        visible ? "translate-y-0 opacity-100" : "translate-y-2 opacity-0"
      )}
    >
      <button
        type="button"
        tabIndex={visible ? 0 : -1}
        onClick={onClick}
        aria-label="跳至最新位置"
        title="跳至最新位置"
        data-testid="scroll-to-bottom-btn"
        data-visible={visible ? "true" : "false"}
        data-has-unread={hasUnreadUpdate ? "true" : "false"}
        className={cn(
          "relative inline-flex h-11 w-11 items-center justify-center rounded-full border border-border/90 bg-card/95 text-foreground shadow-md shadow-slate-950/10 backdrop-blur-sm transition-all duration-150 hover:border-primary/45 hover:bg-accent hover:text-foreground active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring dark:bg-card/95 dark:shadow-black/45 sm:h-9 sm:w-9",
          visible ? "pointer-events-auto" : "pointer-events-none",
          hasUnreadUpdate &&
            "border-primary/50 text-primary dark:border-blue-400/50 dark:text-blue-300"
        )}
      >
        <ArrowDown className="h-4 w-4" aria-hidden="true" />
        {hasUnreadUpdate && (
          <span
            data-testid="scroll-to-bottom-unread-dot"
            aria-hidden="true"
            className="absolute right-0.5 top-0.5 flex h-2.5 w-2.5"
          >
            <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-blue-500 opacity-75" />
            <span className="relative inline-flex h-2.5 w-2.5 rounded-full bg-blue-500 ring-2 ring-card" />
          </span>
        )}
      </button>
    </div>
  );
};
