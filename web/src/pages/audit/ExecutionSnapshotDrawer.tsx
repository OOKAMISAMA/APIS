import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertTriangle,
  ArrowLeftRight,
  Cable,
  Check,
  ChevronDown,
  ChevronUp,
  Clock,
  Copy,
  ExternalLink,
  Loader2,
  RefreshCw,
  Sparkles,
  Terminal,
  Timer,
  WrapText,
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
  analyzeAuditCommand,
  AUDIT_COMMAND_COLLAPSED_MAX_HEIGHT_PX,
  copyToClipboard,
  formatAuditTimestamp,
  formatDurationMs,
  getAuditApprovalModeLabel,
  getAuditReviewDecisionLabel,
  getAuditReviewSourceLabel,
  getExecutionOutcomeMeta,
  getTriggerMeta,
  hasAuditReviewProvenance,
  isCommandModified,
  parseAnsiSegments,
} from "./auditUtils";
import {
  getAuditOriginBadgeMeta,
  isExternalExecutionRecord,
  isTriageExecutionRecord,
} from "./externalApprovalHelpers";

interface ExecutionSnapshotDrawerProps {
  executionId: string | null;
  initialItem: CommandExecutionDTO | null;
  nodesMap: Record<string, NodeDTO>;
  onClose: () => void;
  onNavigateToTriageRun?: (triageRunId: string) => void;
}

export function ExecutionSnapshotDrawer({
  executionId,
  initialItem,
  nodesMap,
  onClose,
  onNavigateToTriageRun,
}: ExecutionSnapshotDrawerProps) {
  const navigate = useNavigate();
  const [detail, setDetail] = useState<CommandExecutionDTO | null>(initialItem);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [copiedCommand, setCopiedCommand] = useState(false);
  const [copiedOutput, setCopiedOutput] = useState(false);
  const [wrapCommand, setWrapCommand] = useState(true);
  const [commandExpanded, setCommandExpanded] = useState(false);
  const [commandOverflowsHeight, setCommandOverflowsHeight] = useState(false);
  const [wrapOutput, setWrapOutput] = useState(true);
  const commandViewportRef = useRef<HTMLDivElement | null>(null);
  const copyCommandTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const copyOutputTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyCommandTimerRef.current) {
        clearTimeout(copyCommandTimerRef.current);
      }
      if (copyOutputTimerRef.current) {
        clearTimeout(copyOutputTimerRef.current);
      }
    };
  }, []);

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
    setWrapCommand(true);
    setCommandExpanded(false);
    setCommandOverflowsHeight(false);
    setWrapOutput(true);
    setCopiedCommand(false);
    setCopiedOutput(false);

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
  const executedCommand =
    record?.final_command || record?.original_command || "";
  const commandMetrics = useMemo(
    () => analyzeAuditCommand(executedCommand),
    [executedCommand]
  );

  useEffect(() => {
    if (!executionId) return undefined;
    const el = commandViewportRef.current;
    if (!el) return undefined;

    const measure = () => {
      const exceedsCap = commandExpanded
        ? el.scrollHeight > AUDIT_COMMAND_COLLAPSED_MAX_HEIGHT_PX + 2
        : el.scrollHeight > el.clientHeight + 2;
      setCommandOverflowsHeight(exceedsCap);
    };

    measure();
    const raf = requestAnimationFrame(measure);

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(measure);
      observer.observe(el);
    }

    return () => {
      cancelAnimationFrame(raf);
      observer?.disconnect();
    };
  }, [executionId, executedCommand, wrapCommand, commandExpanded]);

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
  const isTriage = isTriageExecutionRecord(record);
  const isExternal = isExternalExecutionRecord(record);
  const originBadge = getAuditOriginBadgeMeta(record);
  const outcomeMeta = record
    ? getExecutionOutcomeMeta(record)
    : { label: "--", tone: "slate" as const, style: SEMANTIC_STYLES.slate };

  const showDiff = record ? isCommandModified(record) : false;

  const handleCopyCommand = async () => {
    if (!executedCommand) return;
    const ok = await copyToClipboard(executedCommand);
    if (ok) {
      setCopiedCommand(true);
      if (copyCommandTimerRef.current) {
        clearTimeout(copyCommandTimerRef.current);
      }
      copyCommandTimerRef.current = setTimeout(
        () => setCopiedCommand(false),
        1800
      );
    }
  };

  const handleCopyOutput = async () => {
    if (!record?.output_text) return;
    const ok = await copyToClipboard(record.output_text);
    if (ok) {
      setCopiedOutput(true);
      if (copyOutputTimerRef.current) {
        clearTimeout(copyOutputTimerRef.current);
      }
      copyOutputTimerRef.current = setTimeout(
        () => setCopiedOutput(false),
        1800
      );
    }
  };

  const handleJumpToSession = () => {
    if (!record?.session_id) return;
    const target = `/workbench?session=${encodeURIComponent(record.session_id)}&exec=${encodeURIComponent(record.id)}`;
    onClose();
    navigate(target);
  };

  const handleJumpToTriageRun = () => {
    const runId = record?.triage_run_id?.trim();
    if (!runId) return;
    onClose();
    if (onNavigateToTriageRun) {
      onNavigateToTriageRun(runId);
    } else {
      navigate(`/audit?tab=triage&run=${encodeURIComponent(runId)}`);
    }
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
      <div className="relative z-10 flex h-full w-full min-w-0 max-w-full flex-col overflow-hidden border-l border-border bg-card shadow-2xl md:w-[600px]">
        {/* Header */}
        <div className="flex min-w-0 items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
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
        <div className="min-w-0 flex-1 space-y-5 overflow-y-auto overflow-x-hidden px-4 py-4 sm:px-5">
          {error && (
            <div className="flex min-w-0 items-center justify-between gap-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300">
              <div className="flex min-w-0 items-center gap-2">
                <XCircle className="h-4 w-4 shrink-0" />
                <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                  {error}
                </span>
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
                className="min-w-0 max-w-full rounded-lg border border-border bg-background/60 p-3.5"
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

                  {/* Trigger Type or External Origin / Approval Mode */}
                  {originBadge ? (
                    <span
                      data-testid="audit-drawer-origin-badge"
                      className={cn(
                        "inline-flex items-center rounded-md px-2 py-0.5 text-xs font-medium",
                        originBadge.style.badge
                      )}
                    >
                      {originBadge.label}
                    </span>
                  ) : (
                    <span
                      className={cn(
                        "inline-flex items-center rounded-md px-2 py-0.5 text-xs font-medium",
                        triggerMeta.style.badge
                      )}
                    >
                      {triggerMeta.badgeLabel}
                    </span>
                  )}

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

                <div className="mt-3 grid min-w-0 grid-cols-1 gap-2 border-t border-border/60 pt-3 text-xs text-muted-foreground sm:grid-cols-2">
                  <div className="flex min-w-0 items-center gap-2">
                    <Clock className="h-3.5 w-3.5 shrink-0" />
                    <span className="shrink-0">执行时间：</span>
                    <span className="min-w-0 truncate font-mono text-foreground">
                      {formatAuditTimestamp(record.started_at || record.created_at)}
                    </span>
                  </div>
                  <div className="flex min-w-0 items-center gap-2">
                    <Timer className="h-3.5 w-3.5 shrink-0" />
                    <span className="shrink-0">执行耗时：</span>
                    <span className="min-w-0 truncate font-mono text-foreground">
                      {formatDurationMs(record.elapsed_ms ?? record.duration_ms)}
                    </span>
                  </div>
                </div>

                {isTriage && record.triage_run_id && (
                  <div
                    data-testid="audit-drawer-triage-meta"
                    className="mt-3 flex flex-wrap items-center gap-2 border-t border-border/60 pt-3 text-xs"
                  >
                    <span className="inline-flex items-center gap-1 text-muted-foreground">
                      <Cable className="h-3.5 w-3.5 shrink-0 text-primary" />
                      <span>所属自主排障任务：</span>
                    </span>
                    <button
                      type="button"
                      onClick={handleJumpToTriageRun}
                      data-testid="audit-drawer-triage-link"
                      className="inline-flex items-center gap-1 rounded border border-primary/40 bg-primary/10 px-2 py-0.5 font-mono text-[11px] font-semibold text-primary transition-colors hover:bg-primary/20 dark:text-blue-300"
                    >
                      <span>{record.triage_run_id}</span>
                      <ExternalLink className="h-3 w-3 shrink-0" />
                    </button>
                    {record.actor_label && (
                      <span className="inline-flex items-center rounded border border-border bg-card px-2 py-0.5 font-mono text-[11px] font-semibold text-foreground">
                        {record.actor_label}
                      </span>
                    )}
                  </div>
                )}

                {isExternal && (
                  <div
                    data-testid="audit-drawer-external-meta"
                    className="mt-3 flex flex-wrap items-center gap-2 border-t border-border/60 pt-3 text-xs"
                  >
                    <span className="inline-flex items-center gap-1 text-muted-foreground">
                      <Cable className="h-3.5 w-3.5 shrink-0 text-primary" />
                      <span>外部来源：</span>
                    </span>
                    {record.actor_label && (
                      <span className="inline-flex items-center rounded border border-border bg-card px-2 py-0.5 font-mono text-[11px] font-semibold text-foreground">
                        {record.actor_label}
                      </span>
                    )}
                    {record.tool_name && (
                      <span className="inline-flex items-center rounded border border-border bg-muted/60 px-2 py-0.5 font-mono text-[11px] text-foreground">
                        {record.tool_name}
                      </span>
                    )}
                    {originBadge && (
                      <span
                        className={cn(
                          "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                          originBadge.style.badge
                        )}
                      >
                        {originBadge.label}
                      </span>
                    )}
                  </div>
                )}

                {record.reject_reason && (
                  <div className="mt-3 min-w-0 rounded-md border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-xs">
                    <div className="font-medium text-rose-700 dark:text-rose-400">
                      {record.status === "blocked" ? "风控阻断说明" : "拒绝理由"}
                    </div>
                    <p className="mt-1 whitespace-pre-wrap break-words text-rose-800 [overflow-wrap:anywhere] dark:text-rose-200/90">
                      {record.reject_reason}
                    </p>
                  </div>
                )}

                {hasAuditReviewProvenance(record) && (
                  <div
                    data-testid="audit-drawer-review-provenance"
                    className="mt-3 min-w-0 space-y-2 rounded-lg border border-indigo-500/35 bg-indigo-500/[0.07] p-3 text-xs dark:bg-indigo-950/30"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-1.5 font-semibold text-indigo-800 dark:text-indigo-200">
                        <Sparkles className="h-3.5 w-3.5 shrink-0" />
                        <span>智能自动审查溯源</span>
                      </span>
                      {getAuditApprovalModeLabel(record.approval_mode) && (
                        <span
                          data-testid="audit-drawer-approval-mode"
                          className="rounded border border-indigo-500/35 bg-indigo-500/15 px-1.5 py-0.5 text-[10px] font-medium text-indigo-800 dark:text-indigo-200"
                        >
                          {getAuditApprovalModeLabel(record.approval_mode)}
                        </span>
                      )}
                    </div>

                    <div className="grid grid-cols-1 gap-1.5 text-xs sm:grid-cols-2">
                      <div className="flex min-w-0 items-center gap-1.5">
                        <span className="shrink-0 text-muted-foreground">
                          审查来源：
                        </span>
                        <span
                          data-testid="audit-drawer-review-source"
                          className="truncate font-medium text-foreground"
                        >
                          {getAuditReviewSourceLabel(record.review_source)}
                        </span>
                      </div>

                      {record.review_decision && (
                        <div className="flex min-w-0 items-center gap-1.5">
                          <span className="shrink-0 text-muted-foreground">
                            审查结论：
                          </span>
                          <span
                            data-testid="audit-drawer-review-decision"
                            className="truncate font-medium text-foreground"
                          >
                            {getAuditReviewDecisionLabel(record.review_decision)}
                          </span>
                        </div>
                      )}

                      {record.review_model && (
                        <div className="flex min-w-0 items-center gap-1.5">
                          <span className="shrink-0 text-muted-foreground">
                            审查模型：
                          </span>
                          <span
                            data-testid="audit-drawer-review-model"
                            className="truncate font-mono text-foreground"
                          >
                            {record.review_model}
                          </span>
                        </div>
                      )}

                      {typeof record.review_latency_ms === "number" &&
                        record.review_latency_ms > 0 && (
                          <div className="flex min-w-0 items-center gap-1.5">
                            <span className="shrink-0 text-muted-foreground">
                              审查耗时：
                            </span>
                            <span
                              data-testid="audit-drawer-review-latency"
                              className="truncate font-mono text-foreground"
                            >
                              {record.review_latency_ms} ms
                            </span>
                          </div>
                        )}
                    </div>

                    {record.review_reason && (
                      <div className="border-t border-indigo-500/20 pt-2">
                        <div className="text-[11px] font-medium text-muted-foreground">
                          审查理由
                        </div>
                        <p
                          data-testid="audit-drawer-review-reason"
                          className="mt-0.5 whitespace-pre-wrap break-words text-foreground [overflow-wrap:anywhere]"
                        >
                          {record.review_reason}
                        </p>
                      </div>
                    )}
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
              <section className="min-w-0 max-w-full space-y-2">
                <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                  {showDiff ? "实际执行命令（最终版）" : "完整执行命令"}
                </h3>

                <div className="min-w-0 max-w-full overflow-hidden rounded-lg border border-slate-800 bg-slate-950 text-slate-100">
                  {/* Slim Command Utility Bar (Aligned with Workbench ToolCallCard) */}
                  <div className="flex min-w-0 flex-wrap items-center justify-between gap-1.5 border-b border-slate-800/90 bg-slate-900/80 px-3 py-1.5">
                    <div className="flex min-w-0 items-center gap-1.5 text-[11px] text-slate-400">
                      <Terminal
                        className="h-3.5 w-3.5 shrink-0 text-emerald-400"
                        aria-hidden="true"
                      />
                      <span className="truncate font-mono font-medium text-slate-300">
                        {commandMetrics.isMultiline
                          ? `多行脚本 · ${commandMetrics.lineCount} 行`
                          : "执行命令"}
                      </span>
                    </div>

                    <div className="flex shrink-0 items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => {
                          setWrapCommand((prev) => !prev);
                          setCommandExpanded(false);
                        }}
                        data-testid="audit-cmd-wrap-toggle"
                        aria-pressed={wrapCommand}
                        title={
                          wrapCommand
                            ? "当前为自动换行，点击切换为横向滚动"
                            : "当前为横向滚动，点击切换为自动换行"
                        }
                        className="inline-flex min-h-[28px] items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-2 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white"
                      >
                        {wrapCommand ? (
                          <WrapText className="h-3 w-3 shrink-0 text-emerald-400" />
                        ) : (
                          <ArrowLeftRight className="h-3 w-3 shrink-0 text-blue-400" />
                        )}
                        <span>{wrapCommand ? "换行" : "滚动"}</span>
                      </button>

                      <button
                        type="button"
                        onClick={() => void handleCopyCommand()}
                        disabled={!executedCommand}
                        data-testid="audit-cmd-copy-btn"
                        title="复制原始命令"
                        className="inline-flex min-h-[28px] items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-2 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white disabled:opacity-40"
                      >
                        {copiedCommand ? (
                          <>
                            <Check className="h-3 w-3 shrink-0 text-emerald-400" />
                            <span className="text-emerald-300">已复制</span>
                          </>
                        ) : (
                          <>
                            <Copy className="h-3 w-3 shrink-0" />
                            <span>复制</span>
                          </>
                        )}
                      </button>
                    </div>
                  </div>

                  {/* Full Command Code Viewport (Zero ellipsis truncation) */}
                  <div
                    ref={commandViewportRef}
                    data-testid="audit-cmd-viewport"
                    data-wrap-mode={wrapCommand ? "wrap" : "scroll"}
                    data-command-expanded={commandExpanded ? "true" : "false"}
                    className={cn(
                      "min-w-0 max-w-full px-3.5 py-2.5",
                      wrapCommand
                        ? "overflow-x-hidden"
                        : "apis-terminal-scroll overflow-x-auto",
                      !commandExpanded && "max-h-[17rem] overflow-y-auto"
                    )}
                  >
                    <pre
                      className={cn(
                        "m-0 min-w-0 max-w-full font-mono text-xs leading-relaxed text-slate-100",
                        wrapCommand
                          ? "whitespace-pre-wrap break-words [overflow-wrap:anywhere]"
                          : "whitespace-pre"
                      )}
                    >
                      <code
                        data-testid="audit-cmd-code"
                        className="font-mono"
                      >
                        {!commandMetrics.isMultiline && !commandMetrics.isEmpty && (
                          <span className="select-none text-emerald-400">$ </span>
                        )}
                        {executedCommand || "(空命令)"}
                      </code>
                    </pre>
                  </div>

                  {/* Expand / Collapse Bar for Tall Commands */}
                  {(commandOverflowsHeight || commandExpanded) && (
                    <button
                      type="button"
                      onClick={() => setCommandExpanded((prev) => !prev)}
                      data-testid="audit-cmd-expand-toggle"
                      className="flex w-full items-center justify-center gap-1 border-t border-slate-800 bg-slate-900/90 py-1.5 text-[11px] font-medium text-blue-400 transition-colors hover:bg-slate-800 hover:text-blue-300"
                    >
                      {commandExpanded ? (
                        <>
                          <ChevronUp className="h-3.5 w-3.5" />
                          <span>收起命令</span>
                        </>
                      ) : (
                        <>
                          <ChevronDown className="h-3.5 w-3.5" />
                          <span>
                            {commandMetrics.isMultiline
                              ? `展开完整命令（共 ${commandMetrics.lineCount} 行）`
                              : "展开完整命令"}
                          </span>
                        </>
                      )}
                    </button>
                  )}
                </div>
              </section>

              {/* Full Output Terminal Block */}
              <section className="min-w-0 max-w-full space-y-2">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                    完整终端输出
                  </h3>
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

                {record.truncated && (
                  <div className="flex min-w-0 items-start gap-2 rounded-md border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">
                    <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                    <span className="min-w-0 break-words [overflow-wrap:anywhere]">
                      该命令产生的输出超过审计存储上限，系统已保留关键首尾片段并标记截断。
                    </span>
                  </div>
                )}

                <div className="min-w-0 max-w-full overflow-hidden rounded-lg border border-slate-800 bg-slate-950 text-slate-200">
                  <div className="flex min-w-0 flex-wrap items-center justify-between gap-1.5 border-b border-slate-800/90 bg-slate-900/80 px-3 py-1.5">
                    <span className="truncate font-mono text-[11px] text-slate-400">
                      {outputLinesCount > 0 ? `共 ${outputLinesCount} 行输出` : "终端输出"}
                    </span>

                    <div className="flex shrink-0 items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() => setWrapOutput((prev) => !prev)}
                        disabled={!record.output_text}
                        data-testid="audit-output-wrap-toggle"
                        aria-pressed={wrapOutput}
                        title={
                          wrapOutput
                            ? "当前为自动换行，点击切换为横向滚动"
                            : "当前为横向滚动，点击切换为自动换行"
                        }
                        className="inline-flex min-h-[28px] items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-2 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white disabled:opacity-40"
                      >
                        {wrapOutput ? (
                          <WrapText className="h-3 w-3 shrink-0 text-emerald-400" />
                        ) : (
                          <ArrowLeftRight className="h-3 w-3 shrink-0 text-blue-400" />
                        )}
                        <span>{wrapOutput ? "换行" : "滚动"}</span>
                      </button>

                      <button
                        type="button"
                        onClick={() => void handleCopyOutput()}
                        disabled={!record.output_text}
                        data-testid="audit-output-copy-btn"
                        title="复制原始终端输出"
                        className="inline-flex min-h-[28px] items-center gap-1 rounded border border-slate-700/80 bg-slate-900 px-2 py-0.5 text-[11px] font-medium text-slate-300 transition-colors hover:border-slate-500 hover:text-white disabled:opacity-40"
                      >
                        {copiedOutput ? (
                          <>
                            <Check className="h-3 w-3 shrink-0 text-emerald-400" />
                            <span className="text-emerald-300">已复制</span>
                          </>
                        ) : (
                          <>
                            <Copy className="h-3 w-3 shrink-0" />
                            <span>复制</span>
                          </>
                        )}
                      </button>
                    </div>
                  </div>

                  <div
                    data-testid="audit-output-viewport"
                    data-wrap-mode={wrapOutput ? "wrap" : "scroll"}
                    className={cn(
                      "max-h-[420px] min-w-0 max-w-full overflow-y-auto p-3.5 font-mono text-xs leading-relaxed text-slate-200",
                      wrapOutput
                        ? "overflow-x-hidden"
                        : "apis-terminal-scroll overflow-x-auto"
                    )}
                  >
                    {record.output_text ? (
                      <pre
                        className={cn(
                          "m-0 min-w-0 max-w-full",
                          wrapOutput
                            ? "whitespace-pre-wrap break-words [overflow-wrap:anywhere]"
                            : "whitespace-pre"
                        )}
                      >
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
                </div>
              </section>
            </>
          )}
        </div>

        {/* Footer */}
        <div className="flex flex-col gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-5">
          {isTriage && record?.triage_run_id ? (
            <Button
              type="button"
              onClick={handleJumpToTriageRun}
              data-testid="audit-jump-triage"
              className="min-h-[44px] w-full gap-2 sm:w-auto md:min-h-[38px]"
            >
              <ExternalLink className="h-4 w-4" />
              <span>查看自主排障轨迹 ({record.triage_run_id})</span>
            </Button>
          ) : isExternal ? (
            <div
              data-testid="audit-drawer-external-footer"
              className="flex min-w-0 flex-wrap items-center gap-1.5 text-xs text-muted-foreground"
            >
              <Cable className="h-3.5 w-3.5 shrink-0 text-primary" />
              <span className="font-mono text-foreground">
                {record?.actor_label || "external-agent"}
              </span>
              {record?.tool_name && (
                <>
                  <span>·</span>
                  <span className="font-mono">{record.tool_name}</span>
                </>
              )}
              {originBadge && (
                <>
                  <span>·</span>
                  <span>{originBadge.label}</span>
                </>
              )}
            </div>
          ) : record?.session_id ? (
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
