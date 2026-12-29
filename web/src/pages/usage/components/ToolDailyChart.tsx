import { useMemo, useState } from "react";
import type { ToolUsageDailyPointDTO } from "@/lib/api";
import {
  buildToolDailyChartData,
  formatCompactNumber,
  formatExactInteger,
  TOOL_CATEGORIES_ORDER,
  TOOL_CATEGORY_META,
} from "../usageHelpers";

export interface ToolDailyChartProps {
  items: ToolUsageDailyPointDTO[];
  loading?: boolean;
}

const CHART_W = 760;
const CHART_H = 250;
const PAD_L = 50;
const PAD_R = 16;
const PAD_T = 20;
const PAD_B = 34;
const PLOT_W = CHART_W - PAD_L - PAD_R;
const PLOT_H = CHART_H - PAD_T - PAD_B;

export function ToolDailyChart({ items, loading }: ToolDailyChartProps) {
  const chart = useMemo(() => buildToolDailyChartData(items), [items]);
  const [hoveredIdx, setHoveredIdx] = useState<number | null>(null);

  if (!loading && chart.points.length === 0) {
    return (
      <div
        data-testid="tool-daily-chart-empty"
        className="flex h-56 flex-col items-center justify-center rounded-lg border border-dashed border-border bg-muted/20 px-4 text-center text-xs text-muted-foreground"
      >
        <p className="font-medium text-foreground">暂无按日工具调用趋势数据</p>
        <p className="mt-1">当前筛选条件下未记录到工具或命令执行事件</p>
      </div>
    );
  }

  const count = chart.points.length;
  const maxVal = Math.max(chart.maxTotalCalls, 1);
  const slotW = count > 0 ? PLOT_W / count : PLOT_W;
  const barW = Math.max(6, Math.min(34, slotW * 0.62));
  const labelStep = count > 24 ? Math.ceil(count / 8) : count > 12 ? 2 : 1;
  const yTicks = [0, 0.25, 0.5, 0.75, 1];

  const activePoint =
    hoveredIdx !== null && hoveredIdx >= 0 && hoveredIdx < count
      ? chart.points[hoveredIdx]
      : null;

  return (
    <div data-testid="tool-daily-chart" className="space-y-3">
      {/* Legend */}
      <div className="flex flex-wrap items-center gap-x-3.5 gap-y-1.5 text-[11px] text-muted-foreground">
        {TOOL_CATEGORIES_ORDER.map((cat) => {
          const meta = TOOL_CATEGORY_META[cat];
          return (
            <span key={cat} className="inline-flex items-center gap-1.5">
              <span
                className="h-2.5 w-2.5 rounded-sm"
                style={{ backgroundColor: meta.colorHex }}
              />
              <span>
                {meta.label} ({meta.shortLabel})
              </span>
            </span>
          );
        })}
      </div>

      {/* Responsive SVG Plot */}
      <div className="relative w-full overflow-x-auto">
        <svg
          viewBox={`0 0 ${CHART_W} ${CHART_H}`}
          role="img"
          aria-label="按日工具调用趋势与分类分布图"
          className="h-auto min-w-[520px] w-full select-none"
          onMouseLeave={() => setHoveredIdx(null)}
        >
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
                  {formatCompactNumber(Math.round(maxVal * ratio))}
                </text>
              </g>
            );
          })}

          {chart.points.map((pt, idx) => {
            const cx = PAD_L + slotW * idx + slotW / 2;
            const x = cx - barW / 2;
            const isHovered = hoveredIdx === idx;
            const showLabel =
              idx === 0 || idx === count - 1 || idx % labelStep === 0;

            let yCursor = PAD_T + PLOT_H;
            const rects = TOOL_CATEGORIES_ORDER.map((cat) => {
              const val = pt.counts[cat];
              if (val <= 0) return null;
              const h = (val / maxVal) * PLOT_H;
              const y = yCursor - h;
              yCursor = y;
              return {
                cat,
                y,
                h,
                color: TOOL_CATEGORY_META[cat].colorHex,
              };
            }).filter((r): r is NonNullable<typeof r> => r !== null);

            return (
              <g
                key={pt.dayUTC}
                onMouseEnter={() => setHoveredIdx(idx)}
                onFocus={() => setHoveredIdx(idx)}
                tabIndex={0}
                role="button"
                aria-label={`${pt.dayUTC}: 共 ${formatExactInteger(pt.totalCalls)} 次调用, 失败 ${formatExactInteger(pt.errorCalls)} 次`}
                className="cursor-pointer outline-none"
              >
                <rect
                  x={PAD_L + slotW * idx}
                  y={PAD_T}
                  width={slotW}
                  height={PLOT_H}
                  fill="currentColor"
                  fillOpacity={isHovered ? 0.08 : 0}
                  className="text-primary transition-opacity"
                />

                {rects.map((r, rIdx) => (
                  <rect
                    key={r.cat}
                    x={x}
                    y={r.y}
                    width={barW}
                    height={r.h}
                    rx={rIdx === rects.length - 1 ? 1.5 : 0}
                    fill={r.color}
                    fillOpacity={isHovered ? 1 : 0.88}
                  />
                ))}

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
        </svg>
      </div>

      {/* Hover / Active Detail Strip */}
      <div
        data-testid="tool-daily-chart-tooltip"
        className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border/80 bg-muted/30 px-3 py-2 text-xs"
      >
        {activePoint ? (
          <>
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono tabular-nums">
              <span className="font-semibold text-foreground">
                {activePoint.dayUTC} (UTC)
              </span>
              <span className="text-foreground">
                总计 {formatExactInteger(activePoint.totalCalls)}
              </span>
              {TOOL_CATEGORIES_ORDER.filter(
                (cat) => activePoint.counts[cat] > 0
              ).map((cat) => (
                <span key={cat} className="text-muted-foreground">
                  {TOOL_CATEGORY_META[cat].shortLabel}{" "}
                  <strong className="text-foreground">
                    {formatExactInteger(activePoint.counts[cat])}
                  </strong>
                </span>
              ))}
            </div>
            <span className="font-mono tabular-nums text-rose-700 dark:text-rose-300">
              错误 {formatExactInteger(activePoint.errorCalls)}
            </span>
          </>
        ) : (
          <span className="text-muted-foreground">
            悬停或聚焦任意日期柱体可查看各分类工具调用量与失败次数
          </span>
        )}
      </div>
    </div>
  );
}
