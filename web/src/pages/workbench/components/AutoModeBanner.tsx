import React from "react";
import { AlertTriangle, OctagonX, PowerOff, ShieldCheck, Zap } from "lucide-react";
import type { AutoModeLevel } from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  DEFAULT_AUTO_MODE_LEVEL,
  getAutoModeLevelMeta,
} from "@/pages/workbench/smartAutoModeHelpers";

interface AutoModeBannerProps {
  active: boolean;
  updating?: boolean;
  level?: AutoModeLevel;
  remainingSec: number;
  onDisable: () => void;
  onEmergencyAbort: () => void;
}

function formatMMSS(sec: number): string {
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  return `${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
}

/**
 * Persistent dual-tier countdown banner when Smart Auto Mode is active:
 * - `smart_readonly`: Amber banner (`智能只读自动已开启 · 剩余 MM:SS · ...`)
 * - `smart_ops`: Orange-Red warning banner (`智能运维自动已开启 · 剩余 MM:SS · ...`)
 * - Mobile (< 768px): compact single-line bar with >= 44px touch targets.
 */
export const AutoModeBanner: React.FC<AutoModeBannerProps> = ({
  active,
  updating = false,
  level = DEFAULT_AUTO_MODE_LEVEL,
  remainingSec,
  onDisable,
  onEmergencyAbort,
}) => {
  if (!active) return null;

  const meta = getAutoModeLevelMeta(level);
  const isOps = meta.level === "smart_ops";
  const countdown = formatMMSS(remainingSec);

  return (
    <div
      role="alert"
      data-testid="auto-mode-banner"
      data-auto-level={meta.level}
      className={cn(
        "relative z-10 shrink-0 border-b text-white shadow-md transition-all duration-200",
        isOps
          ? "border-rose-500/70 bg-gradient-to-r from-orange-600/95 via-rose-600/95 to-red-700/95"
          : "border-amber-500/70 bg-gradient-to-r from-amber-700/95 via-amber-600/95 to-amber-700/95"
      )}
    >
      {/* Desktop Layout (>= 768px) */}
      <div className="hidden items-center justify-between gap-3 px-4 py-2 md:flex">
        <div className="flex min-w-0 items-center gap-2 text-xs font-medium">
          <span className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-white/15">
            {isOps ? (
              <AlertTriangle className="h-3.5 w-3.5 text-amber-100" />
            ) : (
              <ShieldCheck className="h-3.5 w-3.5 text-amber-100" />
            )}
          </span>
          <span data-testid="auto-mode-banner-title" className="shrink-0 font-semibold">
            {meta.bannerTitle}
          </span>
          <span className="opacity-60">·</span>
          <span
            data-testid="auto-mode-countdown"
            className="shrink-0 rounded bg-black/25 px-2 py-0.5 font-mono text-xs font-bold tracking-wider"
          >
            剩余 {countdown}
          </span>
          <span className="opacity-60">·</span>
          <span
            data-testid="auto-mode-banner-detail"
            className="truncate text-white/95"
          >
            {meta.bannerDetail}
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <button
            type="button"
            disabled={updating}
            onClick={onDisable}
            data-testid="auto-banner-disable-btn"
            className="inline-flex h-8 items-center gap-1.5 rounded-md border border-white/30 bg-white/15 px-3 text-xs font-semibold text-white transition-colors hover:bg-white/25 disabled:cursor-wait disabled:opacity-70"
          >
            <PowerOff className="h-3.5 w-3.5" />
            <span>{updating ? "关闭中..." : "立即关闭"}</span>
          </button>
          <button
            type="button"
            onClick={onEmergencyAbort}
            data-testid="auto-banner-abort-btn"
            className="inline-flex h-8 items-center gap-1.5 rounded-md bg-slate-950 px-3 text-xs font-bold text-rose-300 ring-1 ring-rose-300/50 transition-colors hover:bg-slate-900"
          >
            <OctagonX className="h-3.5 w-3.5" />
            <span>紧急中止</span>
          </button>
        </div>
      </div>

      {/* Mobile Compact Single-Line Bar (< 768px) */}
      <div className="flex items-center justify-between gap-2 px-2.5 py-1.5 md:hidden">
        <div className="flex min-w-0 items-center gap-1.5 text-xs font-bold">
          <Zap className="h-4 w-4 shrink-0 text-amber-100" />
          <span className="truncate">{meta.shortLabel}</span>
          <span
            data-testid="auto-mode-countdown-mobile"
            className="rounded bg-black/25 px-1.5 py-0.5 font-mono text-xs"
          >
            {countdown}
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <button
            type="button"
            disabled={updating}
            onClick={onDisable}
            data-testid="auto-banner-disable-btn-mobile"
            className="inline-flex min-h-[44px] items-center justify-center rounded-lg border border-white/35 bg-white/15 px-3 text-xs font-semibold text-white active:bg-white/25 disabled:cursor-wait disabled:opacity-70"
          >
            {updating ? "关闭中" : "关闭"}
          </button>
          <button
            type="button"
            onClick={onEmergencyAbort}
            data-testid="auto-banner-abort-btn-mobile"
            className="inline-flex min-h-[44px] items-center justify-center rounded-lg bg-slate-950 px-3 text-xs font-bold text-rose-300 ring-1 ring-rose-300/50 active:bg-slate-900"
          >
            中止
          </button>
        </div>
      </div>
    </div>
  );
};
