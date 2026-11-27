import React from "react";
import { PauseCircle, Play, Sparkles } from "lucide-react";

interface StepLimitCardProps {
  stepsUsed: number;
  maxSteps: number;
  onContinue: () => void;
  onSummarize: () => void;
}

export const StepLimitCard: React.FC<StepLimitCardProps> = ({
  stepsUsed,
  maxSteps,
  onContinue,
  onSummarize,
}) => {
  const displaySteps = stepsUsed || maxSteps || 15;

  return (
    <div
      data-testid="step-limit-card"
      role="status"
      className="rounded-xl border border-amber-500/55 bg-amber-500/10 p-4 shadow-sm"
    >
      <div className="flex items-start gap-3">
        <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg bg-amber-500/20 text-amber-500 dark:text-amber-300">
          <PauseCircle className="h-5 w-5" />
        </div>
        <div className="min-w-0 flex-1">
          <h3 className="text-sm font-semibold text-foreground">
            已达到单轮最大自动排查步数（{displaySteps} 步）
          </h3>
          <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
            AI 尚未输出最终结论，为避免死循环消耗 Token，系统已暂停推理。
          </p>

          <div className="mt-3 flex flex-col gap-2.5 sm:flex-row sm:items-center">
            <button
              type="button"
              onClick={onContinue}
              data-testid="step-limit-continue-btn"
              className="inline-flex min-h-[44px] items-center justify-center gap-1.5 rounded-lg bg-primary px-4 text-xs font-semibold text-primary-foreground shadow-sm transition-colors hover:bg-primary/90 md:min-h-[36px]"
            >
              <Play className="h-3.5 w-3.5" />
              <span>继续排查（+10 步）</span>
            </button>
            <button
              type="button"
              onClick={onSummarize}
              data-testid="step-limit-summarize-btn"
              className="inline-flex min-h-[44px] items-center justify-center gap-1.5 rounded-lg border border-border bg-background px-4 text-xs font-semibold text-foreground transition-colors hover:bg-accent md:min-h-[36px]"
            >
              <Sparkles className="h-3.5 w-3.5 text-blue-400" />
              <span>让 AI 立即基于现有信息总结</span>
            </button>
          </div>
        </div>
      </div>
    </div>
  );
};
