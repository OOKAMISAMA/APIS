import React from "react";
import { Activity, Clock } from "lucide-react";
import { cn } from "@/lib/utils";
import {
  formatRelativeTime,
  type HeartbeatSample,
  type NormalizedMetrics,
} from "@/pages/nodes/nodesApi";

function getBarColor(pct: number | undefined): string {
  if (pct === undefined) return "bg-muted-foreground/25";
  if (pct >= 95) return "bg-rose-500";
  if (pct > 85) return "bg-amber-500";
  return "bg-emerald-500";
}

function getValueColor(pct: number | undefined): string {
  if (pct === undefined) return "text-muted-foreground";
  if (pct >= 95) return "font-semibold text-rose-500 dark:text-rose-400";
  if (pct > 85) return "font-semibold text-amber-600 dark:text-amber-400";
  return "text-foreground";
}

function SingleMetricRow({
  label,
  value,
  compact = false,
}: {
  label: string;
  value?: number;
  compact?: boolean;
}) {
  const clamped =
    typeof value === "number" && Number.isFinite(value)
      ? Math.min(100, Math.max(0, value))
      : undefined;

  return (
    <div
      className={cn(
        "flex items-center gap-2 font-mono",
        compact ? "text-[11px]" : "text-xs"
      )}
    >
      <span className="w-7 shrink-0 text-[10px] text-muted-foreground">
        {label}
      </span>
      <div className="h-1.5 min-w-[48px] flex-1 overflow-hidden rounded-full bg-muted">
        <div
          className={cn(
            "h-full rounded-full transition-all duration-300",
            getBarColor(clamped)
          )}
          style={{ width: `${clamped ?? 0}%` }}
        />
      </div>
      <span className={cn("w-9 shrink-0 text-right", getValueColor(clamped))}>
        {clamped !== undefined ? `${Math.round(clamped)}%` : "--"}
      </span>
    </div>
  );
}

export const NodeMetricsBars: React.FC<{
  metrics: NormalizedMetrics;
  lastHeartbeatAt?: string | null;
  compact?: boolean;
  showHeartbeatTime?: boolean;
}> = ({
  metrics,
  lastHeartbeatAt,
  compact = true,
  showHeartbeatTime = true,
}) => {
  return (
    <div className={cn("space-y-1", compact ? "min-w-[148px]" : "w-full")}>
      <SingleMetricRow label="CPU" value={metrics.cpuPct} compact={compact} />
      <SingleMetricRow label="MEM" value={metrics.memPct} compact={compact} />
      <SingleMetricRow label="DSK" value={metrics.diskPct} compact={compact} />
      {showHeartbeatTime && (
        <div className="flex items-center gap-1 pt-0.5 text-[10px] text-muted-foreground">
          <Clock className="h-3 w-3 shrink-0" />
          <span>心跳：{formatRelativeTime(lastHeartbeatAt)}</span>
        </div>
      )}
    </div>
  );
};

export const HeartbeatSparkline: React.FC<{
  samples: HeartbeatSample[];
  currentMetrics: NormalizedMetrics;
}> = ({ samples, currentMetrics }) => {
  // Ensure at least 1 visual point if currentMetrics exists
  const displaySamples: HeartbeatSample[] =
    samples.length > 0
      ? samples.slice(-16)
      : currentMetrics.cpuPct !== undefined ||
          currentMetrics.memPct !== undefined ||
          currentMetrics.diskPct !== undefined
        ? [
            {
              timestamp: Date.now(),
              cpuPct: currentMetrics.cpuPct ?? 0,
              memPct: currentMetrics.memPct ?? 0,
              diskPct: currentMetrics.diskPct ?? 0,
            },
          ]
        : [];

  return (
    <div className="rounded-lg border border-border bg-background/60 p-3">
      <div className="mb-2 flex items-center justify-between gap-2">
        <div className="flex items-center gap-1.5 text-xs font-medium text-foreground">
          <Activity className="h-3.5 w-3.5 text-emerald-500" />
          <span>心跳历史简图</span>
        </div>
        <div className="flex items-center gap-2.5 text-[10px] text-muted-foreground">
          <span className="inline-flex items-center gap-1">
            <span className="h-2 w-2 rounded-sm bg-emerald-500" />
            CPU
          </span>
          <span className="inline-flex items-center gap-1">
            <span className="h-2 w-2 rounded-sm bg-blue-500" />
            内存
          </span>
          <span className="font-mono">
            {displaySamples.length > 0
              ? `近 ${displaySamples.length} 次采样`
              : "等待心跳"}
          </span>
        </div>
      </div>

      {displaySamples.length === 0 ? (
        <div className="flex h-16 items-center justify-center rounded border border-dashed border-border/80 text-xs text-muted-foreground">
          暂无实时心跳采样数据
        </div>
      ) : (
        <div
          className="flex h-16 items-end gap-1 rounded border border-border/60 bg-card/70 px-2 pb-1.5 pt-2"
          aria-label="心跳 CPU 与内存趋势简图"
        >
          {displaySamples.map((s, idx) => {
            const cpuH = Math.max(6, Math.min(100, Math.round(s.cpuPct)));
            const memH = Math.max(6, Math.min(100, Math.round(s.memPct)));
            const cpuBarClass =
              s.cpuPct >= 95
                ? "bg-rose-500"
                : s.cpuPct > 85
                  ? "bg-amber-500"
                  : "bg-emerald-500/85";
            const memBarClass =
              s.memPct >= 95
                ? "bg-rose-400"
                : s.memPct > 85
                  ? "bg-amber-400"
                  : "bg-blue-500/80";

            return (
              <div
                key={`${s.timestamp}-${idx}`}
                title={`CPU ${Math.round(s.cpuPct)}% · MEM ${Math.round(s.memPct)}% · DISK ${Math.round(s.diskPct)}%`}
                className="flex h-full flex-1 items-end justify-center gap-0.5"
              >
                <div
                  className={cn("w-1/2 max-w-[8px] rounded-t-sm", cpuBarClass)}
                  style={{ height: `${cpuH}%` }}
                />
                <div
                  className={cn("w-1/2 max-w-[8px] rounded-t-sm", memBarClass)}
                  style={{ height: `${memH}%` }}
                />
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
};
