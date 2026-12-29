import { useMemo } from "react";
import type { ToolGuardFunnelResponse } from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  buildGuardFunnelSteps,
  formatExactInteger,
  formatNullablePercent,
} from "../usageHelpers";

export interface GuardFunnelChartProps {
  funnel: ToolGuardFunnelResponse | null;
  loading?: boolean;
}

export function GuardFunnelChart({ funnel, loading }: GuardFunnelChartProps) {
  const normalized = useMemo(() => buildGuardFunnelSteps(funnel), [funnel]);

  if (!loading && normalized.total === 0) {
    return (
      <div
        data-testid="guard-funnel-empty"
        className="flex h-52 flex-col items-center justify-center rounded-lg border border-dashed border-border bg-muted/20 px-4 text-center text-xs text-muted-foreground"
      >
        <p className="font-medium text-foreground">暂无 Guard 决策记录</p>
        <p className="mt-1">当前筛选范围内未发生受 Guard 管控的 Shell 命令决策</p>
      </div>
    );
  }

  return (
    <div data-testid="guard-funnel-chart" className="space-y-3">
      <div className="flex items-center justify-between text-xs text-muted-foreground">
        <span>Guard 受控决策总计</span>
        <span className="font-mono font-semibold tabular-nums text-foreground">
          {formatExactInteger(normalized.total)} 次
        </span>
      </div>

      <div className="space-y-2.5">
        {normalized.steps.map((step) => (
          <div
            key={step.key}
            data-testid={`guard-funnel-step-${step.key}`}
            className="space-y-1"
          >
            <div className="flex items-center justify-between gap-2 text-xs">
              <div className="flex min-w-0 items-center gap-2">
                <span
                  className={cn(
                    "inline-flex shrink-0 items-center rounded px-1.5 py-0.5 text-[11px] font-medium",
                    step.badgeClass
                  )}
                >
                  {step.label}
                </span>
                <span className="hidden truncate text-[11px] text-muted-foreground sm:inline">
                  {step.description}
                </span>
              </div>

              <div className="flex shrink-0 items-center gap-2 font-mono tabular-nums">
                <span className="font-semibold text-foreground">
                  {formatExactInteger(step.count)}
                </span>
                <span className="w-12 text-right text-[11px] text-muted-foreground">
                  {formatNullablePercent(step.shareRatio)}
                </span>
              </div>
            </div>

            <div className="h-2.5 w-full overflow-hidden rounded-full bg-muted/70">
              <div
                className={cn(
                  "h-full rounded-full transition-all duration-300",
                  step.barClass
                )}
                style={{
                  width:
                    step.count > 0
                      ? `${Math.max(2, step.barWidthPct)}%`
                      : "0%",
                }}
              />
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}
