import React from "react";
import { AlertTriangle, OctagonX, PowerOff, Zap } from "lucide-react";

interface AutoModeBannerProps {
  active: boolean;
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
 * Persistent amber-red countdown alert banner when temporary auto-mode is active.
 * - Desktop (>= 768px): full status detail + [立即关闭] + [紧急中止]
 * - Mobile (< 768px): compact single-line red bar `⚡ 全自动 14:32` + [关闭] [中止] (>= 44px touch targets)
 */
export const AutoModeBanner: React.FC<AutoModeBannerProps> = ({
  active,
  remainingSec,
  onDisable,
  onEmergencyAbort,
}) => {
  if (!active) return null;

  const countdown = formatMMSS(remainingSec);

  return (
    <div
      role="alert"
      data-testid="auto-mode-banner"
      className="relative z-10 shrink-0 border-b border-rose-500/60 bg-gradient-to-r from-amber-600/95 via-rose-600/95 to-rose-700/95 text-white shadow-md transition-all duration-200"
    >
      {/* Desktop Layout (>= 768px) */}
      <div className="hidden items-center justify-between gap-3 px-4 py-2 md:flex">
        <div className="flex min-w-0 items-center gap-2.5 text-xs font-medium">
          <span className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-white/15">
            <AlertTriangle className="h-3.5 w-3.5 text-amber-200" />
          </span>
          <span className="font-semibold">临时全自动模式已开启</span>
          <span className="opacity-50">|</span>
          <span
            data-testid="auto-mode-countdown"
            className="rounded bg-black/25 px-2 py-0.5 font-mono text-xs font-bold tracking-wider"
          >
            剩余 {countdown}
          </span>
          <span className="opacity-50">|</span>
          <span className="truncate text-rose-50/95">
            L2 命令自动放行（L3 仍拦截）
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <button
            type="button"
            onClick={onDisable}
            data-testid="auto-banner-disable-btn"
            className="inline-flex h-8 items-center gap-1.5 rounded-md border border-white/30 bg-white/15 px-3 text-xs font-semibold text-white transition-colors hover:bg-white/25"
          >
            <PowerOff className="h-3.5 w-3.5" />
            <span>立即关闭</span>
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

      {/* Mobile Compact Single-Line Red Bar (< 768px) */}
      <div className="flex items-center justify-between gap-2 px-2.5 py-1.5 md:hidden">
        <div className="flex min-w-0 items-center gap-1.5 text-xs font-bold">
          <Zap className="h-4 w-4 shrink-0 text-amber-200" />
          <span className="truncate">全自动</span>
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
            onClick={onDisable}
            data-testid="auto-banner-disable-btn-mobile"
            className="inline-flex min-h-[44px] items-center justify-center rounded-lg border border-white/35 bg-white/15 px-3 text-xs font-semibold text-white active:bg-white/25"
          >
            关闭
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
