import React from "react";
import { AlertTriangle, ArrowDownCircle } from "lucide-react";

interface MobilePendingBarProps {
  pendingCount: number;
  visible: boolean;
  onJumpToPending: () => void;
}

/**
 * Mobile (< 768px) floating sticky pending approval locator bar.
 * Shown automatically above the bottom composer when pending approvals exist
 * and the user has scrolled away from them.
 */
export const MobilePendingBar: React.FC<MobilePendingBarProps> = ({
  pendingCount,
  visible,
  onJumpToPending,
}) => {
  if (pendingCount <= 0 || !visible) return null;

  return (
    <div
      data-testid="mobile-sticky-pending-bar"
      className="sticky bottom-0 z-20 border-t border-amber-500/60 bg-amber-950/95 px-3 py-2 text-amber-100 shadow-lg backdrop-blur md:hidden"
    >
      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-2 text-xs font-semibold">
          <AlertTriangle className="h-4 w-4 shrink-0 text-amber-400" />
          <span className="truncate">有 {pendingCount} 条待审批命令</span>
        </div>
        <button
          type="button"
          onClick={onJumpToPending}
          data-testid="mobile-jump-to-approval-btn"
          className="inline-flex min-h-[44px] shrink-0 items-center gap-1.5 rounded-lg bg-amber-500 px-3.5 text-xs font-bold text-slate-950 shadow-sm active:bg-amber-400"
        >
          <ArrowDownCircle className="h-4 w-4" />
          <span>定位到审批</span>
        </button>
      </div>
    </div>
  );
};
