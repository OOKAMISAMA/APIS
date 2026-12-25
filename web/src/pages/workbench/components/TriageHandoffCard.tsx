import React, { useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import {
  AlertTriangle,
  ArrowRightLeft,
  Check,
  Clock,
  Copy,
  ExternalLink,
  FileSearch,
  ShieldAlert,
  Terminal,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import type { TriageHandoffContextMeta } from "@/lib/api";
import { getNodeColorCapsule } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { copyToClipboard, formatDurationMs } from "@/pages/audit/auditUtils";
import { getSubagentStatusMeta } from "@/pages/workbench/subagentToolCard";
import type { WorkbenchNode } from "@/pages/workbench/types";

interface TriageHandoffCardProps {
  handoff: TriageHandoffContextMeta;
  nodeById: Record<string, WorkbenchNode>;
  onOpenEvidenceExecId?: (execId: string) => void;
}

function getHandoffOriginLabel(
  originKind: TriageHandoffContextMeta["origin_kind"],
  actorLabel?: string
): string {
  switch (originKind) {
    case "cron_triage":
      return actorLabel ? `定时巡检 · ${actorLabel}` : "定时只读巡检";
    case "external_mcp_triage":
      return actorLabel ? `MCP 委托 · ${actorLabel}` : "MCP 委托排障";
    case "external_rest_triage":
      return actorLabel ? `REST 委托 · ${actorLabel}` : "REST 委托排障";
    case "web_subagent":
    default:
      return "工作台子代理排障";
  }
}

export const TriageHandoffCard: React.FC<TriageHandoffCardProps> = ({
  handoff,
  nodeById,
  onOpenEvidenceExecId,
}) => {
  const [copiedIdx, setCopiedIdx] = useState<number | null>(null);
  const copyTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
    };
  }, []);

  const statusMeta = getSubagentStatusMeta(handoff.status);
  const originLabel = getHandoffOriginLabel(
    handoff.origin_kind,
    handoff.actor_label
  );

  const handleCopyCommand = async (cmd: string, idx: number) => {
    if (!cmd) return;
    const ok = await copyToClipboard(cmd);
    if (ok) {
      setCopiedIdx(idx);
      if (copyTimerRef.current) clearTimeout(copyTimerRef.current);
      copyTimerRef.current = setTimeout(() => setCopiedIdx(null), 1800);
    }
  };

  return (
    <section
      data-testid="triage-handoff-card"
      data-triage-id={handoff.triage_id}
      aria-label="自主排障交接只读上下文"
      className="min-w-0 max-w-full overflow-hidden rounded-2xl border border-blue-500/40 bg-blue-500/[0.04] shadow-sm dark:bg-blue-950/20"
    >
      {/* Card Header */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-blue-500/25 bg-blue-500/[0.06] px-4 py-3 dark:bg-blue-950/35">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <span className="inline-flex items-center gap-1.5 rounded-full border border-blue-500/40 bg-blue-500/15 px-2.5 py-0.5 text-xs font-semibold text-blue-700 dark:text-blue-300">
            <ArrowRightLeft className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            <span>来源：自主排障</span>
          </span>

          <Link
            to={`/audit?tab=triage&run=${encodeURIComponent(handoff.triage_id)}`}
            data-testid="triage-handoff-id-link"
            className="inline-flex items-center gap-1 rounded-md border border-border bg-card px-2 py-0.5 font-mono text-xs font-semibold text-foreground transition-colors hover:border-primary/50 hover:text-primary"
          >
            <span>{handoff.triage_id}</span>
            <ExternalLink className="h-3 w-3 shrink-0" aria-hidden="true" />
          </Link>

          <span
            className={cn(
              "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-semibold",
              statusMeta.style.badge
            )}
          >
            <span className={cn("h-1.5 w-1.5 rounded-full", statusMeta.style.dot)} />
            <span>{statusMeta.label}</span>
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-2 text-[11px] text-muted-foreground">
          <span className="rounded border border-border/80 bg-card/80 px-2 py-0.5 font-mono text-foreground">
            {originLabel}
          </span>
          {handoff.max_steps > 0 && (
            <span className="font-mono">
              {handoff.steps_used}/{handoff.max_steps} 步
            </span>
          )}
          <span className="inline-flex items-center gap-1 font-mono">
            <Clock className="h-3 w-3 shrink-0" aria-hidden="true" />
            {formatDurationMs(handoff.duration_ms)}
          </span>
        </div>
      </div>

      {/* Body */}
      <div className="space-y-4 px-4 py-3.5">
        {/* Objective & Nodes */}
        <div className="space-y-2">
          {handoff.objective && (
            <div className="text-sm font-semibold leading-snug text-foreground">
              {handoff.objective}
            </div>
          )}

          {handoff.bound_node_ids.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="text-[11px] text-muted-foreground">已自动绑定节点：</span>
              {handoff.bound_node_ids.map((nid) => {
                const node = nodeById[nid];
                const capsule = getNodeColorCapsule(
                  node?.colorToken,
                  nid,
                  node?.status
                );
                return (
                  <span
                    key={nid}
                    className={cn(
                      "inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                      capsule.pill
                    )}
                  >
                    <span className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)} />
                    <span>{node?.name || nid}</span>
                  </span>
                );
              })}
            </div>
          )}

          {handoff.missing_node_ids && handoff.missing_node_ids.length > 0 && (
            <div className="flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-800 dark:text-amber-200">
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>
                部分原排障节点已不存在，已跳过绑定：
                <span className="ml-1 font-mono">
                  {handoff.missing_node_ids.join(", ")}
                </span>
              </span>
            </div>
          )}
        </div>

        {/* Diagnostic Summary */}
        {handoff.summary_markdown && (
          <div className="space-y-1.5">
            <h3 className="text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
              L1 只读诊断摘要
            </h3>
            <div
              data-testid="triage-handoff-summary"
              className="rounded-xl border border-border bg-card/90 px-3.5 py-3"
            >
              <SafeMarkdown content={handoff.summary_markdown} size="sm" />
            </div>
          </div>
        )}

        {/* Evidence Exec IDs */}
        {handoff.evidence_exec_ids.length > 0 && (
          <div className="space-y-1.5">
            <h3 className="inline-flex items-center gap-1.5 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
              <FileSearch className="h-3.5 w-3.5" aria-hidden="true" />
              取证快照索引（{handoff.evidence_exec_ids.length}）
            </h3>
            <div className="flex flex-wrap items-center gap-1.5">
              {handoff.evidence_exec_ids.map((execId) => (
                <button
                  key={execId}
                  type="button"
                  onClick={() => onOpenEvidenceExecId?.(execId)}
                  data-testid={`triage-handoff-evidence-${execId}`}
                  className="inline-flex min-h-[44px] items-center gap-1 rounded-md border border-border bg-card px-2.5 py-1 font-mono text-[11px] text-foreground transition-colors hover:border-primary/50 hover:bg-accent sm:min-h-0 md:px-2"
                >
                  <Terminal className="h-3 w-3 shrink-0 text-primary" />
                  <span>{execId}</span>
                </button>
              ))}
            </div>
          </div>
        )}

        {/* Read-only Suggested Actions */}
        {handoff.suggested_actions.length > 0 && (
          <div className="space-y-2">
            <div className="flex items-center gap-1.5">
              <ShieldAlert
                className="h-3.5 w-3.5 text-amber-600 dark:text-amber-400"
                aria-hidden="true"
              />
              <h3 className="text-[11px] font-semibold uppercase tracking-wider text-amber-700 dark:text-amber-300">
                只读建议修复清单（未自动执行，需您确认后在下方发出修复指令）
              </h3>
            </div>
            <div
              data-testid="triage-handoff-suggested-actions"
              className="space-y-2"
            >
              {handoff.suggested_actions.map((act, idx) => {
                const node = nodeById[act.node_id];
                const capsule = getNodeColorCapsule(
                  node?.colorToken,
                  act.node_id,
                  node?.status
                );
                return (
                  <div
                    key={`${act.node_id}-${idx}`}
                    className="min-w-0 max-w-full overflow-hidden rounded-xl border border-amber-500/35 bg-card/90 p-3"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-1.5">
                        {act.node_id && (
                          <span
                            className={cn(
                              "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                              capsule.pill
                            )}
                          >
                            <span
                              className={cn("h-1.5 w-1.5 rounded-full", capsule.dot)}
                            />
                            <span>{node?.name || act.node_id}</span>
                          </span>
                        )}
                        {act.risk_hint && (
                          <span className="rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 font-mono text-[10px] font-semibold text-amber-800 dark:text-amber-300">
                            {act.risk_hint}
                          </span>
                        )}
                      </div>

                      {act.command && (
                        <button
                          type="button"
                          onClick={() => void handleCopyCommand(act.command, idx)}
                          className="inline-flex min-h-[44px] items-center gap-1 rounded border border-border bg-background px-2.5 py-1 text-[11px] font-medium text-muted-foreground hover:text-foreground sm:min-h-0 md:min-h-[28px] md:px-2 md:py-0.5"
                        >
                          {copiedIdx === idx ? (
                            <>
                              <Check className="h-3 w-3 text-emerald-600 dark:text-emerald-400" />
                              <span className="text-emerald-700 dark:text-emerald-300">
                                已复制
                              </span>
                            </>
                          ) : (
                            <>
                              <Copy className="h-3 w-3" />
                              <span>复制命令</span>
                            </>
                          )}
                        </button>
                      )}
                    </div>

                    {act.reason && (
                      <p className="mt-1.5 text-xs leading-relaxed text-foreground">
                        {act.reason}
                      </p>
                    )}

                    {act.command && (
                      <div className="apis-terminal-scroll mt-2 min-w-0 max-w-full overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 px-3 py-2">
                        <pre className="m-0 whitespace-pre font-mono text-xs text-slate-100">
                          <code>$ {act.command}</code>
                        </pre>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          </div>
        )}
      </div>

      {/* Footer Passive Readiness Notice */}
      <div className="border-t border-blue-500/20 bg-blue-500/[0.04] px-4 py-2 text-[11px] text-muted-foreground">
        只读交接上下文已就绪，系统不会自动触发 AI 推理或执行任何变更；请审阅上方诊断结论后，在下方输入框手动发出修复指令。
      </div>
    </section>
  );
};
