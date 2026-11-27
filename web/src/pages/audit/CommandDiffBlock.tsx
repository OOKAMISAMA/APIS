import { useMemo } from "react";
import { GitCompareArrows } from "lucide-react";
import { computeCommandDiff } from "./auditUtils";

interface CommandDiffBlockProps {
  originalCommand: string;
  finalCommand: string;
}

export function CommandDiffBlock({
  originalCommand,
  finalCommand,
}: CommandDiffBlockProps) {
  const { beforeParts, afterParts } = useMemo(
    () => computeCommandDiff(originalCommand, finalCommand),
    [originalCommand, finalCommand]
  );

  return (
    <div
      data-testid="audit-command-diff"
      className="overflow-hidden rounded-lg border border-amber-500/40 bg-slate-950/90"
    >
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-amber-500/25 bg-amber-500/10 px-3 py-2">
        <div className="flex items-center gap-2 text-xs font-medium text-amber-300">
          <GitCompareArrows className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          <span>修改前后命令对比（Diff）</span>
        </div>
        <span className="text-[11px] text-amber-200/80">
          原 AI 建议命令已被运维人员人工修订
        </span>
      </div>

      <div className="divide-y divide-slate-800/80 font-mono text-xs leading-relaxed">
        {/* Before / Original */}
        <div className="flex bg-rose-950/35">
          <span
            aria-label="修改前"
            className="flex w-9 shrink-0 select-none items-start justify-center border-r border-rose-500/25 bg-rose-500/15 py-2.5 font-bold text-rose-400"
          >
            -
          </span>
          <div className="apis-terminal-scroll min-w-0 flex-1 overflow-x-auto px-3 py-2.5">
            <pre className="whitespace-pre text-rose-200/90">
              {beforeParts.length > 0 ? (
                beforeParts.map((part, idx) =>
                  part.type === "removed" ? (
                    <mark
                      key={idx}
                      className="rounded bg-rose-500/35 px-0.5 text-rose-100 underline decoration-rose-400/70"
                    >
                      {part.text}
                    </mark>
                  ) : (
                    <span key={idx}>{part.text}</span>
                  )
                )
              ) : (
                <span className="italic text-slate-500">(空)</span>
              )}
            </pre>
          </div>
        </div>

        {/* After / Final */}
        <div className="flex bg-emerald-950/30">
          <span
            aria-label="修改后"
            className="flex w-9 shrink-0 select-none items-start justify-center border-r border-emerald-500/25 bg-emerald-500/15 py-2.5 font-bold text-emerald-400"
          >
            +
          </span>
          <div className="apis-terminal-scroll min-w-0 flex-1 overflow-x-auto px-3 py-2.5">
            <pre className="whitespace-pre text-emerald-200/90">
              {afterParts.length > 0 ? (
                afterParts.map((part, idx) =>
                  part.type === "added" ? (
                    <mark
                      key={idx}
                      className="rounded bg-emerald-500/30 px-0.5 text-emerald-100 underline decoration-emerald-400/70"
                    >
                      {part.text}
                    </mark>
                  ) : (
                    <span key={idx}>{part.text}</span>
                  )
                )
              ) : (
                <span className="italic text-slate-500">(空)</span>
              )}
            </pre>
          </div>
        </div>
      </div>
    </div>
  );
}
