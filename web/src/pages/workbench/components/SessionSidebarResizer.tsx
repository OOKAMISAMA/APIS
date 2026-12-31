import React from "react";
import { cn } from "@/lib/utils";
import { SESSION_LIST_MIN_WIDTH } from "@/pages/workbench/sessionSidebarWidth";

export interface SessionSidebarResizerProps {
  width: number;
  minWidth?: number;
  maxWidth: number;
  isResizing: boolean;
  onPointerDown: (event: React.PointerEvent<HTMLDivElement>) => void;
  onDoubleClick: () => void;
  onKeyDown?: (event: React.KeyboardEvent<HTMLDivElement>) => void;
}

/**
 * Desktop-only draggable column separator for the Workbench session list.
 * Hidden on < 1024px viewports where SessionSidebar renders as a mobile drawer.
 */
export const SessionSidebarResizer: React.FC<SessionSidebarResizerProps> = ({
  width,
  minWidth = SESSION_LIST_MIN_WIDTH,
  maxWidth,
  isResizing,
  onPointerDown,
  onDoubleClick,
  onKeyDown,
}) => {
  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label="拖拽调整会话列表宽度，双击重置默认宽度"
      aria-valuemin={minWidth}
      aria-valuemax={maxWidth}
      aria-valuenow={width}
      tabIndex={0}
      title="拖拽调整宽度 · 双击重置默认宽度"
      data-testid="workbench-session-resizer"
      data-resizing={isResizing ? "true" : "false"}
      onPointerDown={onPointerDown}
      onDoubleClick={onDoubleClick}
      onKeyDown={onKeyDown}
      className={cn(
        "group relative z-10 -mx-[3px] hidden w-[6px] shrink-0 cursor-col-resize touch-none select-none items-center justify-center transition-colors focus-visible:outline-none lg:flex",
        isResizing
          ? "bg-primary/15"
          : "hover:bg-primary/10 focus-visible:bg-primary/10"
      )}
    >
      <span
        aria-hidden="true"
        className={cn(
          "pointer-events-none h-full transition-all duration-150",
          isResizing
            ? "w-[2px] bg-primary shadow-[0_0_8px_hsl(var(--primary)/0.45)]"
            : "w-px bg-transparent group-hover:w-[2px] group-hover:bg-primary/75 group-focus-visible:w-[2px] group-focus-visible:bg-primary/75"
        )}
      />
    </div>
  );
};
