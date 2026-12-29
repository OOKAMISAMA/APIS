import { useMemo, useState } from "react";
import type { TokenUsageDailyPointDTO } from "@/lib/api";
import {
  buildTokenDailyChartData,
  formatCompactNumber,
  formatExactInteger,
  formatNullablePercent,
} from "../usageHelpers";

export interface TokenDailyChartProps {
  items: TokenUsageDailyPointDTO[];
  loading?: boolean;
}

const CHART_W = 760;
const CHART_H = 260;
const PAD_L = 56;
const PAD_R = 48;
const PAD_T = 20;
const PAD_B = 34;
const PLOT_W = CHART_W - PAD_L - PAD_R;
const PLOT_H = CHART_H - PAD_T - PAD_B;

export function TokenDailyChart({ items, loading }: TokenDailyChartProps) {
  const chart = useMemo(() => buildTokenDailyChartData(items), [items]);
  const [hoveredIdx, setHoveredIdx] = useState<number | null>(null);

  if (!loading && chart.points.length === 0) {
    return (
      <div
        data-testid="token-daily-chart-empty"
        className="flex h-60 flex-col items-center justify-center rounded-lg border border-dashed border-border bg-muted/20 px-4 text-center text-xs text-muted-foreground"
      >
        <p className="font-medium text-foreground">暂无按日 Token 消耗数据</p>
        <p className="mt-1">当前筛选窗口内未记录到 LLM 调用事件</p>
      </div>
    );
  }

  const count = chart.points.length;
  const maxVal = Math.max(chart.maxStackedTokens, 1);
  const slotW = count > 0 ? PLOT_W / count : PLOT_W;
  const barW = Math.max(6, Math.min(34, slotW * 0.62));
  const labelStep = count > 24 ? Math.ceil(count / 8) : count > 12 ? 2 : 1;

  // Build polyline segments splitting cleanly across null cache_hit_ratio gaps
  const lineSegments: Array<Array<{ x: number; y: number; idx: number }>> = [];
  let currentSeg: Array<{ x: number; y: number; idx: number }> = [];
  chart.points.forEach((pt, idx) => {
    const cx = PAD_L + slotW * idx + slotW / 2;
    if (pt.cacheHitRatio !== null) {
      const cy = PAD_T + PLOT_H * (1 - pt.cacheHitRatio);
      currentSeg.push({ x: cx, y: cy, idx });
    } else if (currentSeg.length > 0) {
      lineSegments.push(currentSeg);
      currentSeg = [];
    }
  });
  if (currentSeg.length > 0) {
    lineSegments.push(currentSeg);
  }

  const activePoint =
    hoveredIdx !== null && hoveredIdx >= 0 && hoveredIdx < count
      ? chart.points[hoveredIdx]
      : null;

  const yTicks = [0, 0.25, 0.5, 0.75, 1];

  return (
    <div data-testid="token-daily-chart" className="space-y-3">
      {/* Legend */}
      <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
        <div className="flex flex-wrap items-center gap-x-3.5 gap-y-1.5">
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-sm bg-blue-500" />
            <span>Uncached Input</span>
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-sm bg-emerald-500" />
            <span>Cache Read</span>
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-sm bg-amber-500" />
            <span>Cache Creation</span>
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-sm bg-violet-500" />
            <span>Output</span>
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-0.5 w-4 rounded bg-rose-500" />
            <span>缓存命中率 (%)</span>
          </span>
        </div>
        {activePoint && (
          <span className="font-mono text-foreground">
            {activePoint.dayUTC} · 总计 {formatCompactNumber(activePoint.totalTokens)}
          </span>
        )}
      </div>

      {/* Responsive SVG Plot */}
      <div className="relative w-full overflow-x-auto">
        <svg
          viewBox={`0 0 ${CHART_W} ${CHART_H}`}
          role="img"
          aria-label="按日 Token 消耗与缓存命中率趋势图"
          className="h-auto min-w-[520px] w-full select-none"
          onMouseLeave={() => setHoveredIdx(null)}
        >
          {/* Horizontal grid lines + Left (Tokens) & Right (Cache Hit Ratio %) axis ticks */}
          {yTicks.map((ratio) => {
            const y = PAD_T + PLOT_H * (1 - ratio);
            return (
              <g key={ratio}>
                <line
                  x1={PAD_L}
                  x2={CHART_W - PAD_R}
                  y1={y}
                  y2={y}
                  stroke="currentColor"
                  strokeOpacity={ratio === 0 ? 0.22 : 0.1}
                  strokeDasharray={ratio === 0 ? undefined : "3 3"}
                  className="text-foreground"
                />
                <text
                  x={PAD_L - 8}
                  y={y + 3.5}
                  textAnchor="end"
                  className="fill-muted-foreground font-mono text-[10px]"
                >
                  {formatCompactNumber(maxVal * ratio)}
                </text>
                <text
                  x={CHART_W - PAD_R + 8}
                  y={y + 3.5}
                  textAnchor="start"
                  className="fill-muted-foreground font-mono text-[10px]"
                >
                  {`${Math.round(ratio * 100)}%`}
                </text>
              </g>
            );
          })}

          {/* Stacked Columns */}
          {chart.points.map((pt, idx) => {
            const cx = PAD_L + slotW * idx + slotW / 2;
            const x = cx - barW / 2;
            const isHovered = hoveredIdx === idx;

            const hUncached = (pt.uncachedInput / maxVal) * PLOT_H;
            const hCacheRead = (pt.cacheRead / maxVal) * PLOT_H;
            const hCacheCreate = (pt.cacheCreation / maxVal) * PLOT_H;
            const hOutput = (pt.output / maxVal) * PLOT_H;

            let yCursor = PAD_T + PLOT_H;
            const yUncached = yCursor - hUncached;
            yCursor = yUncached;
            const yCacheRead = yCursor - hCacheRead;
            yCursor = yCacheRead;
            const yCacheCreate = yCursor - hCacheCreate;
            yCursor = yCacheCreate;
            const yOutput = yCursor - hOutput;

            const showLabel =
              idx === 0 || idx === count - 1 || idx % labelStep === 0;

            return (
              <g
                key={pt.dayUTC}
                onMouseEnter={() => setHoveredIdx(idx)}
                onFocus={() => setHoveredIdx(idx)}
                tabIndex={0}
                role="button"
                aria-label={`${pt.dayUTC}: 总计 ${formatExactInteger(pt.totalTokens)} Tokens, 缓存命中率 ${formatNullablePercent(pt.cacheHitRatio)}`}
                className="cursor-pointer outline-none"
              >
                {/* Hover highlight column */}
                <rect
                  x={PAD_L + slotW * idx}
                  y={PAD_T}
                  width={slotW}
                  height={PLOT_H}
                  fill="currentColor"
                  fillOpacity={isHovered ? 0.08 : 0}
                  className="text-primary transition-opacity"
                />

                {hUncached > 0 && (
                  <rect
                    x={x}
                    y={yUncached}
                    width={barW}
                    height={hUncached}
                    fill="#3b82f6"
                    fillOpacity={isHovered ? 1 : 0.88}
                  />
                )}
                {hCacheRead > 0 && (
                  <rect
                    x={x}
                    y={yCacheRead}
                    width={barW}
                    height={hCacheRead}
                    fill="#10b981"
                    fillOpacity={isHovered ? 1 : 0.88}
                  />
                )}
                {hCacheCreate > 0 && (
                  <rect
                    x={x}
                    y={yCacheCreate}
                    width={barW}
                    height={hCacheCreate}
                    fill="#f59e0b"
                    fillOpacity={isHovered ? 1 : 0.88}
                  />
                )}
                {hOutput > 0 && (
                  <rect
                    x={x}
                    y={yOutput}
                    width={barW}
                    height={hOutput}
                    rx={1.5}
                    fill="#8b5cf6"
                    fillOpacity={isHovered ? 1 : 0.88}
                  />
                )}

                {showLabel && (
                  <text
                    x={cx}
                    y={CHART_H - 10}
                    textAnchor="middle"
                    className="fill-muted-foreground font-mono text-[10px]"
                  >
                    {pt.label}
                  </text>
                )}
              </g>
            );
          })}

          {/* Cache Hit Ratio Overlay Line */}
          {lineSegments.map((seg, segIdx) => (
            <g key={segIdx}>
              {seg.length > 1 && (
                <polyline
                  fill="none"
                  stroke="#f43f5e"
                  strokeWidth={2}
                  strokeLinecap="round"
                  strokeLinejoin="round"
                  points={seg.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ")}
                  className="pointer-events-none"
                />
              )}
              {seg.map((p) => (
                <circle
                  key={p.idx}
                  cx={p.x}
                  cy={p.y}
                  r={hoveredIdx === p.idx ? 4.5 : 3}
                  fill="#f43f5e"
                  stroke="var(--card-bg, #ffffff)"
                  strokeWidth={1.5}
                  className="pointer-events-none"
                />
              ))}
            </g>
          ))}
        </svg>
      </div>

      {/* Hover / Active Detail Strip (Accessible Tooltip) */}
      <div
        data-testid="token-daily-chart-tooltip"
        className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border/80 bg-muted/30 px-3 py-2 text-xs"
      >
        {activePoint ? (
          <>
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono tabular-nums">
              <span className="font-semibold text-foreground">
                {activePoint.dayUTC} (UTC)
              </span>
              <span className="text-muted-foreground">
                调用 {formatExactInteger(activePoint.totalCalls)} 次
              </span>
              <span className="text-blue-700 dark:text-blue-300">
                Uncached {formatExactInteger(activePoint.uncachedInput)}
              </span>
              <span className="text-emerald-700 dark:text-emerald-300">
                Cache Read {formatExactInteger(activePoint.cacheRead)}
              </span>
              <span className="text-amber-700 dark:text-amber-300">
                Cache Create {formatExactInteger(activePoint.cacheCreation)}
              </span>
              <span className="text-violet-700 dark:text-violet-300">
                Output {formatExactInteger(activePoint.output)}
              </span>
            </div>
            <div className="font-mono font-semibold tabular-nums text-rose-700 dark:text-rose-300">
              缓存命中率 {formatNullablePercent(activePoint.cacheHitRatio)}
            </div>
          </>
        ) : (
          <span className="text-muted-foreground">
            悬停或聚焦任意日期柱体可查看当日 Token 拆分与缓存命中率详情
          </span>
        )}
      </div>
    </div>
  );
}
