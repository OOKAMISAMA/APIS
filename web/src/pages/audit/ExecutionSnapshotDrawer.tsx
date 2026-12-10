import { Fragment, useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertTriangle,
  Check,
  Clock,
  Copy,
  ExternalLink,
  Loader2,
  RefreshCw,
  Terminal,
  Timer,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type CommandExecutionDTO,
  type NodeDTO,
} from "@/lib/api";
import {
  getNodeColorCapsule,
  getRiskMeta,
  SEMANTIC_STYLES,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { CommandDiffBlock } from "./CommandDiffBlock";
import {
  copyToClipboard,
  formatAuditTimestamp,
  formatDurationMs,
  getExecutionOutcomeMeta,
  getTriggerMeta,
  isCommandModified,
  parseAnsiSegments,
} from "./auditUtils";

interface ExecutionSnapshotDrawerProps {
  executionId: string | null;
  initialItem: CommandExecutionDTO | null;
  nodesMap: Record<string, NodeDTO>;
  onClose: () => void;
}

export function ExecutionSnapshotDrawer({
  executionId,
  initialItem,
  nodesMap,
  onClose,
}: ExecutionSnapshotDrawerProps) {
  const navigate = useNavigate();
  const [detail, setDetail] = useState<CommandExecutionDTO | null>(initialItem);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [copiedCommand, setCopiedCommand] = useState(false);
  const [copiedOutput, setCopiedOutput] = useState(false);

  const loadDetail = useCallback(
    async (id: string, signal?: AbortSignal) => {
      setLoading(true);
      setError(null);
      try {
        const res = await api.audit.get(id, signal);
        setDetail(res);
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setError(
          err instanceof APIError ? err.message : "加载执行快照详情失败"
        );
      } finally {
        if (!signal?.aborted) {
          setLoading(false);
        }
      }
    },
    []
  );

  useEffect(() => {
    if (!executionId) {
      setDetail(null);
      setError(null);
      return;
    }

    setDetail(initialItem);
    const controller = new AbortController();
    void loadDetail(executionId, controller.signal);

    return () => {
      controller.abort();
    };
  }, [executionId, initialItem, loadDetail]);

  useEffect(() => {
    if (!executionId) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [executionId, onClose]);

  const record = detail ?? initialItem;

  const outputLinesCount = useMemo(() => {
    if (!record?.output_text) return 0;
    const normalized = record.output_text.replace(/\r\n/g, "\n");
    const lines = normalized.split("\n");
    if (lines.length > 1 && lines[lines.length - 1] === "") {
      lines.pop();
    }
    return lines.length;
  }, [record?.output_text]);

  if (!executionId) return null;

  const nodeInfo = record ? nodesMap[record.node_id] : undefined;
  const nodeName = nodeInfo?.name || record?.node_id || "--";
  const nodeCapsule = getNodeColorCapsule(
    undefined,
    record?.node_id ?? "",
    nodeInfo?.status
  );
  const riskMeta = getRiskMeta(record?.risk_level ?? "L2");
  const triggerMeta = getTriggerMeta(record?.trigger_type);
  const outcomeMeta = record
    ? getExecutionOutcomeMeta(record)
    : { label: "--", tone: "slate" as const, style: SEMANTIC_STYLES.slate };

  const executedCommand =
    record?.final_command || record?.original_command || "";
  const showDiff = record ? isCommandModified(record) : false;

  const handleCopyCommand = async () => {
    if (!executedCommand) return;
    const ok = await copyToClipboard(executedCommand);
    if (ok) {
      setCopiedCommand(true);
      window.setTimeout(() => setCopiedCommand(false), 1800);
    }
  };

  const handleCopyOutput = async () => {
    if (!record?.output_text) return;
    const ok = await copyToClipboard(record.output_text);
    if (ok) {
      setCopiedOutput(true);
      window.setTimeout(() => setCopiedOutput(false), 1800);
    }
  };

  const handleJumpToSession = () => {
    if (!record?.session_id) return;
    const target = `/workbench?session=${encodeURIComponent(record.session_id)}`;
    onClose();
    navigate(target);
  };

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end"
      role="dialog"
      aria-modal="true"
      aria-label="命令执行快照抽屉"
      data-testid="audit-snapshot-drawer"
    >
      {/* Backdrop */}
      <div
        onClick={onClose}
        data-testid="audit-drawer-backdrop"
        className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm transition-opacity"
      />

      {/* Slide-Over Panel (~600px desktop, full-width mobile) */}
      <div className="relative z-10 flex h-full w-full max-w-full flex-col border-l border-border bg-card shadow-2xl md:w-[600px]">
        {/* Header */}
        <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <Terminal
                className="h-4 w-4 shrink-0 text-primary"
                aria-hidden="true"
              />
              <h2 className="truncate text-base font-semibold text-foreground">
                执行快照详情
              </h2>
              {loading && (
                <Loader2
                  className="h-3.5 w-3.5 shrink-0 animate-spin text-muted-foreground"
                  aria-label="正在加载详情"
                />
              )}
            </div>
            <p className="mt-1 truncate font-mono text-xs text-muted-foreground">
              ID: {executionId}
            </p>
          </div>

          <button
            type="button"
            onClick={onClose}
            aria-label="关闭执行快照抽屉"
            data-testid="audit-drawer-close"
            className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-accent hover:text-foreground md:min-h-[36px] md:min-w-[36px]"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        {/* Body */}
        <div className="flex-1 space-y-5 overflow-y-auto px-4 py-4 sm:px-5">
          {error && (
            <div className="flex items-center justify-between gap-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300">
              <div className="flex items-center gap-2">
                <XCircle className="h-4 w-4 shrink-0" />
                <span>{error}</span>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => void loadDetail(executionId)}
                className="min-h-[44px] shrink-0 border-rose-500/40 text-xs md:min-h-[36px]"
              >
                <RefreshCw className="h-3.5 w-3.5" />
                重试
              </Button>
            </div>
          )}

          {record && (
            <>
              {/* Metadata Badges Grid */}
              <section
                aria-label="执行元信息"
                className="rounded-lg border border-border bg-background/60 p-3.5"
              >
                <div className="flex flex-wrap items-center gap-2">
                  {/* Node Capsule */}
                  <span
                    className={cn(
                      "inline-flex items-center gap-1.5 rounded-full px-2.5 py-1 text-xs font-medium",
                      nodeCapsule.pill
                    )}
                  >
                    <span
                      className={cn("h-2 w-2 rounded-full", nodeCapsule.dot)}
                    />
                    <span className="max-w-[180px] truncate">{nodeName}</span>
                  </span>

                  {/* Risk Level */}
                  <span
                    className={cn(
                      "inline-flex items-center rounded-md px-2 py-0.5 font-mono text-xs font-semibold",
                      riskMeta.style.badge
                    )}
                  >
                    {riskMeta.shortLabel}
                  </span>

                  {/* Trigger Type */}
                  <span
                    className={cn(
                      "inline-flex items-center rounded-md px-2 py-0.5 text-xs font-medium",
                      triggerMeta.style.badge
                    )}
                  >
                    {triggerMeta.badgeLabel}
                  </span>

                  {/* Exit Code / Outcome */}
                  <span
                    className={cn(
                      "inline-flex items-center gap-1.5 rounded-md px-2 py-0.5 font-mono text-xs font-semibold",
                      outcomeMeta.style.badge
                    )}
                  >
                    {outcomeMeta.isRunning && (
                      <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-blue-400" />
                    )}
                    {outcomeMeta.label}
                  </span>
                </div>

                <div className="mt-3 grid grid-cols-1 gap-2 border-t border-border/60 pt-3 text-xs text-muted-foreground sm:grid-cols-2">
                  <div className="flex items-center gap-2">
                    <Clock className="h-3.5 w-3.5 shrink-0" />
                    <span>执行时间：</span>
                    <span className="font-mono text-foreground">
                      {formatAuditTimestamp(record.started_at || record.created_at)}
                    </span>
                  </div>
                  <div className="flex items-center gap-2">
                    <Timer className="h-3.5 w-3.5 shrink-0" />
                    <span>执行耗时：</span>
                    <span className="font-mono text-foreground">
                      {formatDurationMs(record.elapsed_ms ?? record.duration_ms)}
                    </span>
                  </div>
                </div>

                {record.reject_reason && (
                  <div className="mt-3 rounded-md border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs">
                    <div className="font-medium text-rose-700 dark:text-rose-400">拒绝理由</div>
                    <p className="mt-1 whitespace-pre-wrap text-rose-800 dark:text-rose-200/90">
                      {record.reject_reason}
                    </p>
                  </div>
                )}
              </section>

              {/* Modified Command Diff Block */}
              {showDiff && (
                <CommandDiffBlock
                  originalCommand={record.original_command}
                  finalCommand={record.final_command}
                />
              )}

              {/* Full Executed Command Block */}
              <section className="space-y-2">
                <div className="flex items-center justify-between gap-2">
                  <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    {showDiff ? "实际执行命令（最终版）" : "完整执行命令"}
                  </h3>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void handleCopyCommand()}
                    disabled={!executedCommand}
                    className="min-h-[44px] gap-1.5 px-3 text-xs md:min-h-[32px]"
                  >
                    {copiedCommand ? (
                      <>
                        <Check className="h-3.5 w-3.5 text-emerald-400" />
                        <span>已复制</span>
                      </>
                    ) : (
                      <>
                        <Copy className="h-3.5 w-3.5" />
                        <span>复制命令</span>
                      </>
                    )}
                  </Button>
                </div>

                <div className="apis-terminal-scroll rounded-lg border border-slate-800 bg-slate-950 p-3.5 font-mono text-xs text-slate-100">
                  <pre className="whitespace-pre">
                    <span className="mr-2 select-none text-emerald-400">$</span>
                    {executedCommand || "(空命令)"}
                  </pre>
                </div>
              </section>

              {/* Full Output Terminal Block */}
              <section className="space-y-2">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                      完整终端输出
                    </h3>
                    {outputLinesCount > 0 && (
                      <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                        {outputLinesCount} 行
                      </span>
                    )}
                    {record.truncated && (
                      <span
                        data-testid="audit-truncated-badge"
                        className={cn(
                          "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium",
                          SEMANTIC_STYLES.amber.badge
                        )}
                      >
                        <AlertTriangle className="h-3 w-3 shrink-0" />
                        输出已截断
                      </span>
                    )}
                  </div>

                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void handleCopyOutput()}
                    disabled={!record.output_text}
                    className="min-h-[44px] gap-1.5 px-3 text-xs md:min-h-[32px]"
                  >
                    {copiedOutput ? (
                      <>
                        <Check className="h-3.5 w-3.5 text-emerald-400" />
                        <span>已复制</span>
                      </>
                    ) : (
                      <>
                        <Copy className="h-3.5 w-3.5" />
                        <span>复制输出</span>
                      </>
                    )}
                  </Button>
                </div>

                {record.truncated && (
                  <div className="flex items-start gap-2 rounded-md border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">
                    <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                    <span>
                      该命令产生的输出超过审计存储上限，系统已保留关键首尾片段并标记截断。
                    </span>
                  </div>
                )}

                <div className="apis-terminal-scroll max-h-[420px] overflow-auto rounded-lg border border-slate-800 bg-slate-950 p-3.5 font-mono text-xs leading-relaxed text-slate-200">
                  {record.output_text ? (
                    <pre className="whitespace-pre">
                      {parseAnsiSegments(record.output_text).map((seg, idx) =>
                        seg.className ? (
                          <span key={idx} className={seg.className}>
                            {seg.text}
                          </span>
                        ) : (
                          <Fragment key={idx}>{seg.text}</Fragment>
                        )
                      )}
                    </pre>
                  ) : (
                    <div className="py-6 text-center text-slate-500">
                      {record.trigger_type === "rejected"
                        ? "该命令已被拒绝执行，无终端输出。"
                        : "（无标准输出内容）"}
                    </div>
                  )}
                </div>
              </section>
            </>
          )}
        </div>

        {/* Footer */}
        <div className="flex flex-col gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-5">
          {record?.session_id ? (
            <Button
              type="button"
              onClick={handleJumpToSession}
              data-testid="audit-jump-session"
              className="min-h-[44px] w-full gap-2 sm:w-auto md:min-h-[38px]"
            >
              <ExternalLink className="h-4 w-4" />
              <span>跳转到所属排障会话</span>
            </Button>
          ) : (
            <span className="text-xs text-muted-foreground">
              无关联排障会话 ID
            </span>
          )}

          <Button
            type="button"
            variant="outline"
            onClick={onClose}
            className="min-h-[44px] w-full sm:w-auto md:min-h-[38px]"
          >
            关闭
          </Button>
        </div>
      </div>
    </div>
  );
}
