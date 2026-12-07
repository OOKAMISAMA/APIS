import React, { useEffect, useRef, useState } from "react";
import {
  Activity,
  Archive,
  Database,
  Info,
  Loader2,
  RefreshCw,
  Route,
  Sparkles,
} from "lucide-react";
import type {
  ContextBudgetDTO,
  SessionCacheStatsDTO,
  SessionRollupStateDTO,
} from "@/lib/api";
import { cn } from "@/lib/utils";

interface CacheAffinityBadgeProps {
  affinityEpoch: number;
  affinityKey: string;
  supportsAffinityRouting: boolean;
  promptFrozen: boolean;
  cacheStats: SessionCacheStatsDTO | null;
  contextBudget: ContextBudgetDTO | null;
  rollupState?: SessionRollupStateDTO | null;
  isRunning: boolean;
  rotatingAffinity: boolean;
  onRotateAffinity: () => void;
  compactingSession?: boolean;
  canCompact?: boolean;
  compactFeedback?: { type: "success" | "error"; message: string } | null;
  onCompactSession?: () => void;
  onOpenChange?: (open: boolean) => void;
  externalCloseSignal?: number;
}

function formatPercent(ratio?: number | null): string {
  if (typeof ratio !== "number" || !Number.isFinite(ratio)) return "--";
  const clamped = Math.max(0, Math.min(1, ratio));
  return `${Math.round(clamped * 100)}%`;
}

function formatTokens(n?: number | null): string {
  if (typeof n !== "number" || !Number.isFinite(n) || n < 0) return "0";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`;
  return String(Math.round(n));
}

function formatBumpReason(reason?: string): string {
  switch (reason) {
    case "upstream_5xx":
      return "上游 5xx 自动换路";
    case "manual_rotate":
      return "手动换路";
    case "rollup_reset":
      return "上下文压缩重置";
    default:
      return reason || "默认初始通道";
  }
}

function formatShortTime(iso?: string | null): string {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  try {
    return new Date(ts).toLocaleTimeString([], {
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    });
  } catch {
    return "";
  }
}

export const CacheAffinityBadge: React.FC<CacheAffinityBadgeProps> = ({
  affinityEpoch,
  affinityKey,
  supportsAffinityRouting,
  promptFrozen,
  cacheStats,
  contextBudget,
  rollupState,
  isRunning,
  rotatingAffinity,
  onRotateAffinity,
  compactingSession = false,
  canCompact = false,
  compactFeedback = null,
  onCompactSession,
  onOpenChange,
  externalCloseSignal,
}) => {
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (externalCloseSignal !== undefined && externalCloseSignal > 0) {
      setOpen(false);
    }
  }, [externalCloseSignal]);

  useEffect(() => {
    const onPointerDown = (e: MouseEvent) => {
      if (open && rootRef.current && !rootRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && open) {
        setOpen(false);
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [open]);

  const requests = cacheStats?.requests ?? 0;
  const hasStats = requests > 0;
  const lastRate = hasStats ? cacheStats?.last_hit_rate ?? 0 : null;
  const avgRate = hasStats ? cacheStats?.avg_hit_rate ?? 0 : null;

  const badgeToneClass = !hasStats
    ? "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
    : (lastRate ?? 0) >= 0.7
      ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-700 hover:bg-emerald-500/20 dark:text-emerald-300"
      : (lastRate ?? 0) >= 0.3
        ? "border-amber-500/35 bg-amber-500/15 text-amber-700 hover:bg-amber-500/20 dark:text-amber-300"
        : "border-slate-400/35 bg-slate-500/10 text-slate-700 hover:bg-slate-500/15 dark:border-slate-500/35 dark:text-slate-300";

  const contextWindow = contextBudget?.context_window ?? 0;
  const estimatedTokens =
    contextBudget?.estimated_tokens || cacheStats?.last_context_tokens || 0;
  const highWatermark =
    contextBudget?.high_watermark_tokens ?? contextBudget?.high_watermark ?? 0;
  const rollupCount =
    rollupState?.rollup_count ?? cacheStats?.rollup_count ?? 0;
  const usagePct =
    contextWindow > 0
      ? Math.max(0, Math.min(100, (estimatedTokens / contextWindow) * 100))
      : 0;
  const watermarkPct =
    contextWindow > 0 && highWatermark > 0
      ? Math.max(10, Math.min(95, (highWatermark / contextWindow) * 100))
      : 75;

  const barToneClass =
    usagePct >= watermarkPct
      ? "bg-rose-500"
      : usagePct >= watermarkPct * 0.8
        ? "bg-amber-500"
        : "bg-emerald-500";

  const toggleOpen = () => {
    const next = !open;
    setOpen(next);
    onOpenChange?.(next);
  };

  return (
    <div className="relative" ref={rootRef}>
      <button
        type="button"
        onClick={toggleOpen}
        data-testid="cache-affinity-badge"
        aria-expanded={open}
        aria-label="查看会话缓存与亲和通道状态"
        className={cn(
          "inline-flex min-h-[36px] items-center gap-1.5 rounded-lg border px-2 py-1.5 text-xs font-medium transition-colors",
          badgeToneClass
        )}
      >
        <Database className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
        <span className="hidden sm:inline">缓存</span>
        <span className="font-mono tabular-nums">
          {formatPercent(lastRate)}
        </span>
        {supportsAffinityRouting && (
          <span className="font-mono text-[11px] opacity-85">
            · e{affinityEpoch}
          </span>
        )}
      </button>

      {open && (
        <div
          data-testid="cache-affinity-popover"
          className="absolute right-0 top-full z-50 mt-1.5 w-80 max-w-[calc(100vw-1.5rem)] rounded-xl border border-border bg-popover p-3.5 text-xs text-popover-foreground shadow-xl"
        >
          {/* Header */}
          <div className="mb-3 flex items-center justify-between gap-2 border-b border-border pb-2">
            <div className="flex items-center gap-1.5 font-semibold text-foreground">
              <Sparkles className="h-3.5 w-3.5 text-primary" />
              <span>缓存与通道亲和</span>
            </div>
            <span
              className={cn(
                "rounded-full border px-2 py-0.5 text-[10px] font-medium",
                promptFrozen
                  ? "border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300"
                  : "border-border bg-muted text-muted-foreground"
              )}
            >
              {promptFrozen ? "前缀已冻结" : "首轮待冻结"}
            </span>
          </div>

          {/* 1. Cache Hit Summary */}
          <div className="space-y-2">
            <div className="flex items-center justify-between text-[11px] text-muted-foreground">
              <span className="inline-flex items-center gap-1 font-medium text-foreground">
                <Activity className="h-3 w-3 text-emerald-500" />
                缓存命中概况
              </span>
              <span className="font-mono tabular-nums">
                {cacheStats?.cache_hit_requests ?? 0}/{requests} 轮命中
              </span>
            </div>

            <div className="grid grid-cols-2 gap-2">
              <div className="rounded-lg border border-border bg-muted/40 px-2.5 py-2">
                <div className="text-[10px] text-muted-foreground">最近一轮命中</div>
                <div className="mt-0.5 font-mono text-sm font-semibold tabular-nums text-foreground">
                  {formatPercent(lastRate)}
                </div>
              </div>
              <div className="rounded-lg border border-border bg-muted/40 px-2.5 py-2">
                <div className="text-[10px] text-muted-foreground">累计平均命中</div>
                <div className="mt-0.5 font-mono text-sm font-semibold tabular-nums text-foreground">
                  {formatPercent(avgRate)}
                </div>
              </div>
            </div>

            <div className="grid grid-cols-3 gap-1.5 rounded-lg border border-border/80 bg-background/60 px-2 py-1.5 text-center font-mono text-[11px] tabular-nums">
              <div>
                <div className="font-sans text-[10px] text-muted-foreground">
                  Cache Read
                </div>
                <div className="font-semibold text-emerald-600 dark:text-emerald-400">
                  {formatTokens(cacheStats?.total_cache_read_tokens)}
                </div>
              </div>
              <div>
                <div className="font-sans text-[10px] text-muted-foreground">
                  Cache Write
                </div>
                <div className="font-semibold text-amber-600 dark:text-amber-400">
                  {formatTokens(cacheStats?.total_cache_write_tokens)}
                </div>
              </div>
              <div>
                <div className="font-sans text-[10px] text-muted-foreground">
                  Uncached
                </div>
                <div className="font-semibold text-foreground">
                  {formatTokens(cacheStats?.total_input_tokens)}
                </div>
              </div>
            </div>
          </div>

          {/* 2. Context Budget Progress Bar & Manual Rollup Compact */}
          {contextWindow > 0 && (
            <div className="mt-3 space-y-2 border-t border-border pt-2.5">
              <div className="flex items-center justify-between text-[11px]">
                <span className="font-medium text-foreground">上下文水位</span>
                <span className="font-mono tabular-nums text-muted-foreground">
                  {formatTokens(estimatedTokens)} / {formatTokens(contextWindow)} (
                  {Math.round(usagePct)}%)
                </span>
              </div>
              <div className="relative h-2 w-full overflow-hidden rounded-full bg-muted">
                <div
                  className={cn(
                    "h-full rounded-full transition-all duration-300",
                    barToneClass
                  )}
                  style={{ width: `${Math.min(100, Math.max(usagePct, estimatedTokens > 0 ? 2 : 0))}%` }}
                />
                <div
                  title={`75% 高水位自动归档参考线 (${formatTokens(highWatermark)})`}
                  className="pointer-events-none absolute inset-y-0 border-l border-dashed border-amber-600 dark:border-amber-400"
                  style={{ left: `${watermarkPct}%` }}
                />
              </div>
              <div className="flex items-center justify-between text-[10px] text-muted-foreground">
                <span>
                  高水位线（{Math.round(watermarkPct)}%）：{formatTokens(highWatermark)}
                </span>
                <span className="font-mono tabular-nums">
                  已归档 {rollupCount} 次
                </span>
              </div>

              {onCompactSession && (
                <div className="space-y-1.5 pt-0.5">
                  <button
                    type="button"
                    disabled={isRunning || compactingSession || !canCompact}
                    onClick={() => onCompactSession()}
                    data-testid="compact-context-btn"
                    className={cn(
                      "inline-flex min-h-[44px] w-full items-center justify-center gap-1.5 rounded-lg border px-3 py-2 text-xs font-medium transition-colors sm:min-h-[36px]",
                      isRunning || compactingSession || !canCompact
                        ? "cursor-not-allowed border-border bg-muted text-muted-foreground opacity-60"
                        : "border-primary/40 bg-primary/10 text-primary hover:bg-primary/20 dark:text-blue-300"
                    )}
                  >
                    {compactingSession ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Archive className="h-3.5 w-3.5" />
                    )}
                    <span>
                      {isRunning
                        ? "运行中暂不可压缩"
                        : compactingSession
                          ? "正在归档压缩上下文..."
                          : !canCompact
                            ? "历史消息不足，暂无需压缩"
                            : "立即压缩上下文"}
                    </span>
                  </button>
                  {compactFeedback && (
                    <div
                      data-testid="compact-feedback"
                      className={cn(
                        "rounded-md border px-2.5 py-1.5 text-[11px] leading-snug",
                        compactFeedback.type === "success"
                          ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                          : "border-rose-500/35 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                      )}
                    >
                      {compactFeedback.message}
                    </div>
                  )}
                </div>
              )}
            </div>
          )}

          {/* 3. Channel Affinity Routing Status & Action */}
          <div className="mt-3 space-y-2 border-t border-border pt-2.5">
            <div className="flex items-center justify-between">
              <span className="inline-flex items-center gap-1 text-[11px] font-medium text-foreground">
                <Route className="h-3 w-3 text-blue-500" />
                通道亲和状态
              </span>
              {supportsAffinityRouting ? (
                <span className="rounded bg-blue-500/15 px-1.5 py-0.5 font-mono text-[10px] font-medium text-blue-700 dark:text-blue-300">
                  代际 e{affinityEpoch}
                </span>
              ) : (
                <span className="rounded bg-muted px-1.5 py-0.5 text-[10px] text-muted-foreground">
                  直连无亲和键
                </span>
              )}
            </div>

            {supportsAffinityRouting ? (
              <>
                <div className="rounded-lg border border-border bg-muted/40 px-2.5 py-1.5">
                  <div className="text-[10px] text-muted-foreground">
                    Affinity Key
                  </div>
                  <div className="mt-0.5 overflow-x-auto whitespace-nowrap font-mono text-[11px] text-foreground">
                    {affinityKey || "--"}
                  </div>
                  {cacheStats?.last_epoch_bump_reason && (
                    <div className="mt-1 flex items-center justify-between gap-2 border-t border-border/60 pt-1 text-[10px] text-muted-foreground">
                      <span>
                        上次切换：{formatBumpReason(cacheStats.last_epoch_bump_reason)}
                      </span>
                      {cacheStats.last_epoch_bumped_at && (
                        <span className="font-mono tabular-nums">
                          {formatShortTime(cacheStats.last_epoch_bumped_at)}
                        </span>
                      )}
                    </div>
                  )}
                </div>

                <button
                  type="button"
                  disabled={isRunning || rotatingAffinity}
                  onClick={() => onRotateAffinity()}
                  data-testid="rotate-affinity-btn"
                  className={cn(
                    "inline-flex min-h-[44px] w-full items-center justify-center gap-1.5 rounded-lg border px-3 py-2 text-xs font-medium transition-colors sm:min-h-[36px]",
                    isRunning || rotatingAffinity
                      ? "cursor-not-allowed border-border bg-muted text-muted-foreground opacity-60"
                      : "border-amber-500/40 bg-amber-500/10 text-amber-700 hover:bg-amber-500/20 dark:text-amber-300"
                  )}
                >
                  {rotatingAffinity ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <RefreshCw className="h-3.5 w-3.5" />
                  )}
                  <span>
                    {isRunning
                      ? "运行中暂不可换路"
                      : rotatingAffinity
                        ? "正在切换亲和通道..."
                        : "手动换路（重置通道）"}
                  </span>
                </button>
                <p className="text-[10px] leading-relaxed text-muted-foreground">
                  当上游通道持续卡顿或异常时可手动递增亲和代际；切换后下一轮会重新建立上游缓存。
                </p>
              </>
            ) : (
              <div className="space-y-2">
                <div className="flex items-start gap-2 rounded-lg border border-border bg-muted/40 p-2.5 text-[11px] leading-relaxed text-muted-foreground">
                  <Info className="mt-0.5 h-3.5 w-3.5 shrink-0 text-blue-500" />
                  <span>
                    当前直连渠道不使用亲和路由键，仅依赖前缀缓存优化。如遇瞬时上游异常将自动退避重试，无需手动换路。
                  </span>
                </div>
                <button
                  type="button"
                  disabled
                  data-testid="rotate-affinity-btn"
                  className="inline-flex min-h-[44px] w-full cursor-not-allowed items-center justify-center gap-1.5 rounded-lg border border-border bg-muted/60 px-3 py-2 text-xs font-medium text-muted-foreground opacity-60 sm:min-h-[36px]"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>当前直连渠道不支持手动换路</span>
                </button>
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
};
