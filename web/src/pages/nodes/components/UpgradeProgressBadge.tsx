import React from "react";
import { Loader2, XCircle } from "lucide-react";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  formatVersionDisplay,
} from "@/pages/nodes/versionCompare";
import {
  getUpgradeStageMeta,
  isUpgradeStatusActive,
} from "@/pages/nodes/upgradeHelpers";

export interface UpgradeProgressBadgeProps {
  status: string;
  progressPct?: number;
  targetVersion?: string;
  compact?: boolean;
  onCancel?: () => void;
  cancelingRequest?: boolean;
  showCancelButton?: boolean;
  nodeId?: string;
}

export const UpgradeProgressBadge: React.FC<UpgradeProgressBadgeProps> = ({
  status,
  progressPct = 0,
  targetVersion,
  compact = false,
  onCancel,
  cancelingRequest = false,
  showCancelButton = false,
  nodeId,
}) => {
  const meta = getUpgradeStageMeta(status, progressPct);
  const toneStyle = SEMANTIC_STYLES[meta.tone];
  const pct = Math.max(0, Math.min(100, Math.round(progressPct || 0)));
  const active = isUpgradeStatusActive(status);

  return (
    <div
      data-testid={nodeId ? `upgrade-progress-${nodeId}` : "upgrade-progress-badge"}
      data-upgrade-status={status}
      className={cn(
        "flex flex-col gap-1.5",
        compact ? "min-w-[136px] max-w-[190px]" : "w-full"
      )}
    >
      <div className="flex flex-wrap items-center gap-1.5">
        <span
          className={cn(
            "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium",
            toneStyle.badge
          )}
        >
          {meta.pulsing && (
            <span className="relative flex h-2 w-2 shrink-0">
              <span
                className={cn(
                  "absolute inline-flex h-full w-full animate-ping rounded-full opacity-75",
                  meta.tone === "amber" ? "bg-amber-400" : "bg-blue-400"
                )}
              />
              <span
                className={cn(
                  "relative inline-flex h-2 w-2 rounded-full",
                  toneStyle.dot
                )}
              />
            </span>
          )}
          <span className="font-mono">{meta.label}</span>
        </span>

        {targetVersion && !compact && (
          <span className="font-mono text-[11px] text-muted-foreground">
            → {formatVersionDisplay(targetVersion)}
          </span>
        )}

        {showCancelButton && active && onCancel && (
          <button
            type="button"
            disabled={!meta.cancelable || cancelingRequest}
            title={
              meta.cancelable
                ? "取消升级任务"
                : meta.cancelDisabledReason || "当前阶段不可取消"
            }
            data-testid={nodeId ? `cancel-upgrade-btn-${nodeId}` : "cancel-upgrade-btn"}
            onClick={(e) => {
              e.stopPropagation();
              onCancel();
            }}
            className={cn(
              "inline-flex min-h-[36px] items-center gap-1 rounded-md border px-2 py-0.5 text-[11px] font-medium transition-colors md:min-h-[24px]",
              meta.cancelable
                ? "border-rose-500/40 bg-rose-500/10 text-rose-600 hover:bg-rose-500/20 dark:text-rose-300"
                : "cursor-not-allowed border-border bg-muted/40 text-muted-foreground opacity-60"
            )}
          >
            {cancelingRequest ? (
              <Loader2 className="h-3 w-3 animate-spin" />
            ) : (
              <XCircle className="h-3 w-3" />
            )}
            <span>取消</span>
          </button>
        )}
      </div>

      {meta.showProgressBar && (
        <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
          <div
            className={cn(
              "h-full rounded-full transition-all duration-300",
              status === "downloading"
                ? "bg-blue-500"
                : "w-full animate-pulse bg-blue-500/80"
            )}
            style={
              status === "downloading"
                ? { width: `${Math.max(4, pct)}%` }
                : undefined
            }
          />
        </div>
      )}
    </div>
  );
};
