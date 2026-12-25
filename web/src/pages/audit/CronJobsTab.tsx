import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  ArrowRightLeft,
  Bell,
  BookOpen,
  CalendarClock,
  CheckCircle2,
  Clock,
  Edit3,
  History,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  Search,
  Server,
  ShieldAlert,
  Trash2,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  type CreateCronJobRequest,
  type CronJobDTO,
  type CronNotifyMinSeverity,
  type CronSchedulerStatusDTO,
  type NodeDTO,
  type SkillDTO,
  type UpdateCronJobRequest,
} from "@/lib/api";
import {
  getNodeColorCapsule,
  getNodeStatusMeta,
  SEMANTIC_STYLES,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { formatAuditShortTime, formatAuditTimestamp } from "./auditUtils";
import { computeServerClockOffsetMs } from "./externalApprovalHelpers";
import {
  createLatestRequestGuard,
  getTriageSeverityMeta,
} from "./triageHelpers";
import {
  createEditCronJobDraft,
  createInitialCronJobDraft,
  CRON_NOTIFY_SEVERITY_OPTIONS,
  CRON_SCHEDULE_PRESETS,
  CRON_TIMEZONE_OPTIONS,
  describeCronExpressionZh,
  formatCronAPIError,
  formatCronTriggerFeedback,
  formatNextRunCountdown,
  getCronJobAlertBanner,
  getCronRunStatusMeta,
  MAX_CRON_MAX_STEPS,
  MAX_CRON_NAME_RUNES,
  MAX_CRON_NODES,
  MAX_CRON_OBJECTIVE_RUNES,
  MAX_CRON_SKILLS,
  MAX_CRON_TIMEOUT_SEC,
  MIN_CRON_MAX_STEPS,
  MIN_CRON_NODES,
  MIN_CRON_TIMEOUT_SEC,
  validateCronExpression,
  validateCronJobForm,
  type CronJobFormDraft,
} from "./cronHelpers";

interface CronJobsTabProps {
  nodes: NodeDTO[];
  nodesMap: Record<string, NodeDTO>;
  refreshToken: number;
  onViewHistory: (cronJobId: string) => void;
  onOpenTriageRun: (triageRunId: string) => void;
}

export function CronJobsTab({
  nodes,
  nodesMap,
  refreshToken,
  onViewHistory,
  onOpenTriageRun,
}: CronJobsTabProps) {
  const [jobs, setJobs] = useState<CronJobDTO[]>([]);
  const [scheduler, setScheduler] = useState<CronSchedulerStatusDTO | null>(
    null
  );
  const [clockOffsetMs, setClockOffsetMs] = useState(0);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<{
    tone: "emerald" | "amber" | "rose" | "blue";
    message: string;
    triageId?: string;
  } | null>(null);

  const [enabledSkills, setEnabledSkills] = useState<SkillDTO[]>([]);
  const [togglingIds, setTogglingIds] = useState<Record<string, boolean>>({});
  const [triggeringIds, setTriggeringIds] = useState<Record<string, boolean>>(
    {}
  );

  // Create / Edit Modal state
  const [modalMode, setModalMode] = useState<"create" | "edit" | null>(null);
  const [editingJob, setEditingJob] = useState<CronJobDTO | null>(null);
  const [draft, setDraft] = useState<CronJobFormDraft>(() =>
    createInitialCronJobDraft()
  );
  const [nodeSearch, setNodeSearch] = useState("");
  const [formError, setFormError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  // Delete confirmation modal state
  const [deleteTarget, setDeleteTarget] = useState<CronJobDTO | null>(null);
  const [deleting, setDeleting] = useState(false);

  const mountedRef = useRef(true);
  const submittingRef = useRef(false);
  const deletingRef = useRef(false);
  const listGuardRef = useRef(createLatestRequestGuard());

  useEffect(() => {
    mountedRef.current = true;
    const guard = listGuardRef.current;
    return () => {
      mountedRef.current = false;
      guard.dispose();
    };
  }, []);

  // Periodic minute ticker for relative next-run countdown display
  useEffect(() => {
    const timer = window.setInterval(() => {
      setNowMs(Date.now());
    }, 30_000);
    return () => window.clearInterval(timer);
  }, []);

  const loadJobs = useCallback(async () => {
    const guard = listGuardRef.current;
    if (!mountedRef.current || guard.isDisposed()) return;
    const { seq, signal } = guard.start();
    setLoading(true);
    setError(null);
    try {
      const res = await api.cronJobs.list(undefined, signal);
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setJobs(res.items ?? []);
        setScheduler(res.scheduler ?? null);
        setClockOffsetMs(computeServerClockOffsetMs(res.server_time));
        setNowMs(Date.now());
      }
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setError(formatCronAPIError(err, "加载定时巡检任务失败，请检查网络连接"));
      }
    } finally {
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    void loadJobs();
  }, [loadJobs, refreshToken]);

  // Load enabled Ops Skills for modal selection
  useEffect(() => {
    const controller = new AbortController();
    api.skills
      .list({ enabled: true }, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setEnabledSkills(res.items ?? []);
        }
      })
      .catch(() => {
        // Non-blocking: skills selection is optional (0..3)
      });
    return () => controller.abort();
  }, [refreshToken]);

  // Escape & body scroll lock for modals
  const anyModalOpen = Boolean(modalMode || deleteTarget);
  useEffect(() => {
    if (!anyModalOpen) return undefined;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      if (deleteTarget && !deleting) {
        setDeleteTarget(null);
      } else if (modalMode && !submitting) {
        setModalMode(null);
        setEditingJob(null);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => {
      document.body.style.overflow = prevOverflow;
      window.removeEventListener("keydown", onKeyDown);
    };
  }, [anyModalOpen, deleteTarget, deleting, modalMode, submitting]);

  const inFlightSet = useMemo(
    () => new Set(scheduler?.in_flight_jobs ?? []),
    [scheduler?.in_flight_jobs]
  );

  const liveCronCheck = useMemo(
    () => validateCronExpression(draft.cronExpr),
    [draft.cronExpr]
  );

  const filteredModalNodes = useMemo(() => {
    const q = nodeSearch.trim().toLowerCase();
    if (!q) return nodes;
    return nodes.filter(
      (n) =>
        n.name.toLowerCase().includes(q) ||
        n.id.toLowerCase().includes(q) ||
        (n.internal_ip ?? "").toLowerCase().includes(q)
    );
  }, [nodes, nodeSearch]);

  const timezoneOptions = useMemo(() => {
    const hasCurrent = CRON_TIMEZONE_OPTIONS.some(
      (opt) => opt.value === draft.timezone
    );
    if (!draft.timezone || hasCurrent) return CRON_TIMEZONE_OPTIONS;
    return [
      { value: draft.timezone, label: `${draft.timezone}（自定义）` },
      ...CRON_TIMEZONE_OPTIONS,
    ];
  }, [draft.timezone]);

  const handleOpenCreate = () => {
    setModalMode("create");
    setEditingJob(null);
    setDraft(createInitialCronJobDraft());
    setNodeSearch("");
    setFormError(null);
  };

  const handleOpenEdit = (job: CronJobDTO) => {
    setModalMode("edit");
    setEditingJob(job);
    setDraft(createEditCronJobDraft(job));
    setNodeSearch("");
    setFormError(null);
  };

  const handleSelectPreset = (presetKey: string) => {
    const found = CRON_SCHEDULE_PRESETS.find((p) => p.key === presetKey);
    if (!found) return;
    setDraft((prev) => ({
      ...prev,
      presetKey,
      cronExpr: found.key === "custom" ? prev.cronExpr : found.expr,
    }));
  };

  const handleToggleNode = (nid: string) => {
    setDraft((prev) => {
      const exists = prev.nodeIds.includes(nid);
      if (exists) {
        return { ...prev, nodeIds: prev.nodeIds.filter((id) => id !== nid) };
      }
      if (prev.nodeIds.length >= MAX_CRON_NODES) {
        return prev;
      }
      return { ...prev, nodeIds: [...prev.nodeIds, nid] };
    });
  };

  const handleToggleSkill = (slug: string) => {
    setDraft((prev) => {
      const exists = prev.skillSlugs.includes(slug);
      if (exists) {
        return {
          ...prev,
          skillSlugs: prev.skillSlugs.filter((s) => s !== slug),
        };
      }
      if (prev.skillSlugs.length >= MAX_CRON_SKILLS) {
        return prev;
      }
      return { ...prev, skillSlugs: [...prev.skillSlugs, slug] };
    });
  };

  const handleSubmitModal = async (event: React.FormEvent) => {
    event.preventDefault();
    if (!modalMode || submittingRef.current) return;
    setFormError(null);

    const validated = validateCronJobForm(draft, modalMode);
    if (!validated.ok) {
      setFormError(validated.error);
      return;
    }

    submittingRef.current = true;
    setSubmitting(true);
    try {
      if (modalMode === "create") {
        const created = await api.cronJobs.create(
          validated.payload as CreateCronJobRequest
        );
        if (!mountedRef.current) return;
        listGuardRef.current.cancelAll();
        setJobs((prev) => [created, ...prev]);
        setModalMode(null);
        setFeedback({
          tone: "emerald",
          message: `已创建定时只读巡检任务「${created.name}」（${describeCronExpressionZh(created.cron_expr)} · ${created.timezone}）。`,
        });
      } else if (editingJob) {
        const updated = await api.cronJobs.update(
          editingJob.id,
          validated.payload as UpdateCronJobRequest
        );
        if (!mountedRef.current) return;
        listGuardRef.current.cancelAll();
        setJobs((prev) =>
          prev.map((item) => (item.id === updated.id ? updated : item))
        );
        setModalMode(null);
        setEditingJob(null);
        setFeedback({
          tone: "emerald",
          message: `已更新定时巡检任务「${updated.name}」。`,
        });
      }
    } catch (err) {
      if (!mountedRef.current) return;
      setFormError(
        formatCronAPIError(
          err,
          modalMode === "create" ? "创建定时巡检任务失败" : "更新定时巡检任务失败"
        )
      );
    } finally {
      submittingRef.current = false;
      if (mountedRef.current) {
        setSubmitting(false);
      }
    }
  };

  const handleToggleEnabled = async (job: CronJobDTO) => {
    if (togglingIds[job.id]) return;
    const nextEnabled = !job.enabled;
    setTogglingIds((prev) => ({ ...prev, [job.id]: true }));
    setFeedback(null);
    try {
      const updated = await api.cronJobs.setEnabled(job.id, nextEnabled);
      if (!mountedRef.current) return;
      listGuardRef.current.cancelAll();
      setJobs((prev) =>
        prev.map((item) => (item.id === updated.id ? updated : item))
      );
      setFeedback({
        tone: nextEnabled ? "emerald" : "amber",
        message: nextEnabled
          ? `已重新启用定时巡检「${updated.name}」，连续失败计数已自动重置。`
          : `已暂停定时巡检「${updated.name}」。`,
      });
    } catch (err) {
      if (!mountedRef.current) return;
      setFeedback({
        tone: "rose",
        message: formatCronAPIError(err, "切换定时巡检启停状态失败"),
      });
    } finally {
      if (mountedRef.current) {
        setTogglingIds((prev) => {
          const next = { ...prev };
          delete next[job.id];
          return next;
        });
      }
    }
  };

  const handleTriggerNow = async (job: CronJobDTO) => {
    if (triggeringIds[job.id]) return;
    setTriggeringIds((prev) => ({ ...prev, [job.id]: true }));
    setFeedback(null);
    try {
      const res = await api.cronJobs.trigger(job.id);
      if (!mountedRef.current) return;
      listGuardRef.current.cancelAll();
      const fb = formatCronTriggerFeedback(res);
      setFeedback({
        tone: fb.tone,
        message: fb.message,
        triageId: res.triage_id || undefined,
      });
      if (mountedRef.current && !listGuardRef.current.isDisposed()) {
        void loadJobs();
      }
    } catch (err) {
      if (!mountedRef.current) return;
      setFeedback({
        tone: "rose",
        message: formatCronAPIError(err, "触发立即巡检失败"),
      });
    } finally {
      if (mountedRef.current) {
        setTriggeringIds((prev) => {
          const next = { ...prev };
          delete next[job.id];
          return next;
        });
      }
    }
  };

  const handleConfirmDelete = async () => {
    if (!deleteTarget || deletingRef.current) return;
    const target = deleteTarget;
    deletingRef.current = true;
    setDeleting(true);
    setFeedback(null);
    try {
      const res = await api.cronJobs.delete(target.id);
      if (!mountedRef.current) return;
      listGuardRef.current.cancelAll();
      setJobs((prev) => prev.filter((item) => item.id !== target.id));
      const cancelNote = res.canceled_in_flight
        ? "，并已中止该任务正在执行中的巡检"
        : "";
      setFeedback({
        tone: "amber",
        message: `已删除定时巡检「${target.name}」${cancelNote}（历史排障轨迹记录将永久保留）。`,
      });
      setDeleteTarget(null);
    } catch (err) {
      if (!mountedRef.current) return;
      setFeedback({
        tone: "rose",
        message: formatCronAPIError(err, "删除定时巡检任务失败"),
      });
      setDeleteTarget(null);
    } finally {
      deletingRef.current = false;
      if (mountedRef.current) {
        setDeleting(false);
      }
    }
  };

  return (
    <div data-testid="cron-jobs-tab" className="space-y-4">
      {/* Top Toolbar & Scheduler Status */}
      <section className="flex flex-col gap-3 rounded-xl border border-border bg-card p-3.5 shadow-sm sm:flex-row sm:items-center sm:justify-between sm:p-4">
        <div className="min-w-0 space-y-1">
          <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
            <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
              <CalendarClock className="h-4 w-4 text-primary" />
              定时只读巡检任务共{" "}
              <strong className="font-mono text-foreground">{jobs.length}</strong>{" "}
              项
            </span>
            {scheduler && (
              <span
                data-testid="cron-scheduler-status"
                className={cn(
                  "inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                  scheduler.running
                    ? SEMANTIC_STYLES.emerald.badge
                    : SEMANTIC_STYLES.slate.badge
                )}
              >
                <span
                  className={cn(
                    "h-1.5 w-1.5 rounded-full",
                    scheduler.running
                      ? SEMANTIC_STYLES.emerald.dot
                      : SEMANTIC_STYLES.slate.dot
                  )}
                />
                {scheduler.running ? "调度器运行中" : "调度器未启动"}
              </span>
            )}
            {scheduler && scheduler.in_flight_count > 0 && (
              <span className="inline-flex items-center gap-1.5 rounded-full border border-blue-500/35 bg-blue-500/15 px-2.5 py-0.5 font-mono text-[11px] font-semibold text-blue-700 dark:text-blue-300">
                <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-blue-500" />
                巡检执行中 {scheduler.in_flight_count}
              </span>
            )}
          </div>
          <p className="text-[11px] text-muted-foreground">
            所有定时巡检强制锁定 L1 只读权限（永不执行变更或弹窗审批），并采用低优先级独立槽位，绝不抢占人工排障名额。
          </p>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadJobs()}
            disabled={loading}
            data-testid="cron-jobs-refresh-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <RefreshCw className={cn("h-3.5 w-3.5", loading && "animate-spin")} />
            <span>刷新</span>
          </Button>
          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreate}
            data-testid="cron-jobs-create-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>新建定时巡检</span>
          </Button>
        </div>
      </section>

      {/* Feedback Banner */}
      {feedback && (
        <div
          role="status"
          data-testid="cron-jobs-feedback"
          className={cn(
            "flex flex-col gap-2 rounded-lg border px-3.5 py-2.5 text-xs sm:flex-row sm:items-center sm:justify-between",
            SEMANTIC_STYLES[feedback.tone].bg,
            SEMANTIC_STYLES[feedback.tone].border,
            SEMANTIC_STYLES[feedback.tone].text
          )}
        >
          <span className="min-w-0 break-words leading-relaxed [overflow-wrap:anywhere]">
            {feedback.message}
          </span>
          <div className="flex shrink-0 items-center gap-2">
            {feedback.triageId && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => onOpenTriageRun(feedback.triageId!)}
                className="min-h-[44px] text-xs md:min-h-[28px]"
              >
                打开轨迹详情
              </Button>
            )}
            <button
              type="button"
              onClick={() => setFeedback(null)}
              aria-label="关闭定时巡检提示"
              className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded opacity-75 hover:opacity-100 md:min-h-0 md:min-w-0"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        </div>
      )}

      {/* Error State */}
      {error && (
        <div
          role="alert"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-sm text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2.5">
            <XCircle className="h-5 w-5 shrink-0" />
            <span>{error}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadJobs()}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重试加载
          </Button>
        </div>
      )}

      {/* Jobs List */}
      {loading && jobs.length === 0 ? (
        <div className="flex flex-col items-center justify-center gap-3 rounded-xl border border-border bg-card py-16 text-sm text-muted-foreground">
          <Loader2 className="h-6 w-6 animate-spin text-primary" />
          <span>正在加载定时巡检任务...</span>
        </div>
      ) : jobs.length === 0 ? (
        <div
          data-testid="cron-jobs-empty"
          className="flex flex-col items-center justify-center gap-3 rounded-xl border border-dashed border-border bg-card px-4 py-14 text-center"
        >
          <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-muted/40 text-muted-foreground">
            <CalendarClock className="h-6 w-6" />
          </div>
          <div className="max-w-md space-y-1">
            <p className="text-sm font-medium text-foreground">
              尚未创建定时只读巡检任务
            </p>
            <p className="text-xs leading-relaxed text-muted-foreground">
              创建后系统将按设定周期自动在目标节点执行 L1 只读排查，检出 warning / critical 异常时主动通过消息通知推送告警，并完整保留排障轨迹。
            </p>
          </div>
          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreate}
            className="mt-1 min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>创建第一个定时巡检</span>
          </Button>
        </div>
      ) : (
        <div className="space-y-3" data-testid="cron-jobs-list">
          {jobs.map((job) => {
            const sevMeta = getTriageSeverityMeta(job.last_severity);
            const runStatusMeta = getCronRunStatusMeta(job.last_run_status);
            const alertBanner = getCronJobAlertBanner(job);
            const isInFlight = inFlightSet.has(job.id);
            const isToggling = Boolean(togglingIds[job.id]);
            const isTriggering = Boolean(triggeringIds[job.id]);
            const countdown = formatNextRunCountdown(
              job.next_run_at,
              job.enabled,
              nowMs,
              clockOffsetMs
            );

            return (
              <article
                key={job.id}
                data-testid={`cron-job-card-${job.id}`}
                className={cn(
                  "min-w-0 rounded-xl border bg-card p-4 shadow-sm transition-colors",
                  alertBanner?.kind === "circuit_breaker"
                    ? "border-rose-500/45"
                    : alertBanner?.kind === "all_nodes_deleted"
                      ? "border-amber-500/45"
                      : job.enabled
                        ? "border-border"
                        : "border-border/70 opacity-85"
                )}
              >
                <div className="flex flex-col gap-3.5 lg:flex-row lg:items-start lg:justify-between">
                  {/* Left Main Info */}
                  <div className="min-w-0 flex-1 space-y-2.5">
                    {/* Title + Severity + Running / Status */}
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="truncate text-sm font-semibold text-foreground">
                        {job.name}
                      </h3>

                      {isInFlight && (
                        <span className="inline-flex items-center gap-1 rounded-full border border-blue-500/35 bg-blue-500/15 px-2 py-0.5 text-[11px] font-semibold text-blue-700 dark:text-blue-300">
                          <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-blue-500" />
                          巡检中
                        </span>
                      )}

                      {sevMeta && (
                        <span
                          data-testid={`cron-job-severity-${job.id}`}
                          className={cn(
                            "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-semibold",
                            sevMeta.style.badge
                          )}
                        >
                          <span
                            className={cn(
                              "h-1.5 w-1.5 rounded-full",
                              sevMeta.style.dot
                            )}
                          />
                          {sevMeta.label}
                        </span>
                      )}

                      {job.last_run_status && (
                        <span
                          className={cn(
                            "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                            runStatusMeta.style.badge
                          )}
                        >
                          {runStatusMeta.label}
                        </span>
                      )}

                      {job.auto_handoff_on_critical && (
                        <span className="inline-flex items-center gap-1 rounded border border-blue-500/35 bg-blue-500/10 px-1.5 py-0.5 text-[10px] font-medium text-blue-700 dark:text-blue-300">
                          <ArrowRightLeft className="h-2.5 w-2.5" />
                          Critical 自动预建 Handoff
                        </span>
                      )}
                    </div>

                    {/* Cron Expr + Human-Readable + Timezone + Next Run */}
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5 text-xs">
                      <span className="inline-flex items-center gap-1.5 rounded-md border border-border bg-muted/45 px-2 py-0.5 font-mono text-[11px] text-foreground">
                        <CalendarClock className="h-3 w-3 text-primary" />
                        {job.cron_expr}
                      </span>
                      <span className="font-medium text-foreground">
                        {describeCronExpressionZh(job.cron_expr)}
                      </span>
                      <span className="font-mono text-[11px] text-muted-foreground">
                        {job.timezone}
                      </span>
                      <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
                        <Clock className="h-3 w-3 shrink-0" />
                        下次运行：
                        <strong
                          className="font-mono text-foreground"
                          title={
                            job.next_run_at
                              ? formatAuditTimestamp(job.next_run_at)
                              : undefined
                          }
                        >
                          {countdown}
                        </strong>
                        {job.enabled && job.next_run_at && (
                          <span className="font-mono text-[10px] text-muted-foreground">
                            ({formatAuditShortTime(job.next_run_at)})
                          </span>
                        )}
                      </span>
                    </div>

                    {/* Objective Preview */}
                    <p className="line-clamp-2 break-words text-xs leading-relaxed text-muted-foreground [overflow-wrap:anywhere]">
                      {job.objective}
                    </p>

                    {/* Nodes & Skills Capsules */}
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
                        <Server className="h-3 w-3" />
                        节点 ({job.node_ids.length}):
                      </span>
                      {job.node_ids.length === 0 ? (
                        <span className="text-[11px] font-medium text-amber-700 dark:text-amber-300">
                          无有效节点
                        </span>
                      ) : (
                        job.node_ids.map((nid) => {
                          const nodeInfo = nodesMap[nid];
                          const capsule = getNodeColorCapsule(
                            undefined,
                            nid,
                            nodeInfo?.status
                          );
                          return (
                            <span
                              key={nid}
                              title={`${nodeInfo?.name || nid} (${nid})`}
                              className={cn(
                                "inline-flex max-w-[160px] items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                                capsule.pill
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 shrink-0 rounded-full",
                                  capsule.dot
                                )}
                              />
                              <span className="truncate">
                                {nodeInfo?.name || nid}
                              </span>
                            </span>
                          );
                        })
                      )}

                      {job.skill_slugs.length > 0 && (
                        <>
                          <span className="ml-1 inline-flex items-center gap-1 text-[11px] text-muted-foreground">
                            <BookOpen className="h-3 w-3" />
                            Skills:
                          </span>
                          {job.skill_slugs.map((slug) => (
                            <span
                              key={slug}
                              className="inline-flex items-center rounded-full border border-emerald-500/35 bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] font-medium text-emerald-700 dark:text-emerald-300"
                            >
                              {slug}
                            </span>
                          ))}
                        </>
                      )}
                    </div>

                    {/* Meta row: notify threshold + last run time + budget */}
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
                      <span className="inline-flex items-center gap-1">
                        <Bell className="h-3 w-3 shrink-0" />
                        告警阈值：
                        <span className="font-mono text-foreground">
                          {job.notify_min_severity}
                        </span>
                      </span>
                      <span className="font-mono">
                        预算：{job.max_steps} 步 / {job.timeout_sec}s
                      </span>
                      {job.last_run_at && (
                        <span title={formatAuditTimestamp(job.last_run_at)}>
                          最近运行：
                          <span className="font-mono text-foreground">
                            {formatAuditShortTime(job.last_run_at)}
                          </span>
                        </span>
                      )}
                    </div>

                    {/* Pause / Circuit Breaker / All Nodes Deleted Alert Banner */}
                    {alertBanner && (
                      <div
                        data-testid={`cron-job-alert-${job.id}`}
                        data-alert-kind={alertBanner.kind}
                        className={cn(
                          "flex items-start gap-2 rounded-lg border px-3 py-2 text-xs",
                          SEMANTIC_STYLES[alertBanner.tone].bg,
                          SEMANTIC_STYLES[alertBanner.tone].border,
                          SEMANTIC_STYLES[alertBanner.tone].text
                        )}
                      >
                        {alertBanner.kind === "circuit_breaker" ? (
                          <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0" />
                        ) : (
                          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                        )}
                        <div className="min-w-0 space-y-0.5">
                          <div className="font-semibold">
                            {alertBanner.title}
                          </div>
                          <p className="text-[11px] leading-relaxed opacity-90">
                            {alertBanner.description}
                          </p>
                        </div>
                      </div>
                    )}
                  </div>

                  {/* Right Actions */}
                  <div className="flex flex-wrap items-center gap-2 lg:shrink-0 lg:justify-end">
                    <button
                      type="button"
                      role="switch"
                      aria-checked={job.enabled}
                      aria-label={`${job.enabled ? "暂停" : "启用"}定时巡检 ${job.name}`}
                      disabled={isToggling}
                      onClick={() => void handleToggleEnabled(job)}
                      data-testid={`cron-job-switch-${job.id}`}
                      className="inline-flex min-h-[44px] items-center gap-2 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent disabled:opacity-50 md:min-h-[34px]"
                    >
                      <span
                        className={cn(
                          "relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors",
                          job.enabled
                            ? "bg-emerald-500"
                            : "bg-slate-300 dark:bg-slate-600"
                        )}
                      >
                        <span
                          className={cn(
                            "inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform",
                            job.enabled ? "translate-x-4" : "translate-x-0.5"
                          )}
                        />
                      </span>
                      <span>{job.enabled ? "已启用" : "已暂停"}</span>
                    </button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={isTriggering || job.node_ids.length === 0}
                      onClick={() => void handleTriggerNow(job)}
                      data-testid={`cron-job-trigger-${job.id}`}
                      className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                    >
                      {isTriggering ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <Play className="h-3.5 w-3.5" />
                      )}
                      <span>立即巡检</span>
                    </Button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => onViewHistory(job.id)}
                      data-testid={`cron-job-history-${job.id}`}
                      className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                    >
                      <History className="h-3.5 w-3.5" />
                      <span>查看历史</span>
                    </Button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => handleOpenEdit(job)}
                      data-testid={`cron-job-edit-${job.id}`}
                      className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                    >
                      <Edit3 className="h-3.5 w-3.5" />
                      <span>编辑</span>
                    </Button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => setDeleteTarget(job)}
                      data-testid={`cron-job-delete-${job.id}`}
                      className="min-h-[44px] gap-1.5 border-rose-500/40 text-rose-700 hover:bg-rose-500/10 hover:text-rose-800 dark:text-rose-300 dark:hover:text-rose-200 md:min-h-[34px]"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                      <span>删除</span>
                    </Button>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}

      {/* ================================================================== */}
      {/* Create / Edit Cron Job Modal                                       */}
      {/* ================================================================== */}
      {modalMode && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="cron-job-modal-title"
          data-testid="cron-job-modal"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!submitting) {
                setModalMode(null);
                setEditingJob(null);
              }
            }}
          />

          <div className="relative z-10 flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
            <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
              <div>
                <h3
                  id="cron-job-modal-title"
                  className="text-base font-semibold text-foreground"
                >
                  {modalMode === "create"
                    ? "新建定时只读巡检任务"
                    : "编辑定时只读巡检任务"}
                </h3>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  仅执行 L1 只读采集命令，最小触发间隔 15 分钟；编辑保存不会覆盖当前启停开关状态。
                </p>
              </div>
              <button
                type="button"
                disabled={submitting}
                onClick={() => {
                  setModalMode(null);
                  setEditingJob(null);
                }}
                aria-label="关闭定时巡检弹窗"
                className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[36px] md:min-w-[36px]"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <form
              onSubmit={(e) => void handleSubmitModal(e)}
              className="flex min-h-0 flex-1 flex-col overflow-hidden"
            >
              <div className="flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-5">
                {formError && (
                  <div
                    role="alert"
                    data-testid="cron-modal-error"
                    className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-700 dark:text-rose-300"
                  >
                    <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                    <span>{formError}</span>
                  </div>
                )}

                {/* Task Name */}
                <label className="flex flex-col gap-1.5">
                  <span className="text-xs font-medium text-foreground">
                    任务名称 <span className="text-rose-600 dark:text-rose-400">*</span>
                  </span>
                  <input
                    type="text"
                    value={draft.name}
                    onChange={(e) =>
                      setDraft((prev) => ({ ...prev, name: e.target.value }))
                    }
                    maxLength={MAX_CRON_NAME_RUNES}
                    placeholder="例如：生产集群每小时磁盘与核心服务健康巡检"
                    data-testid="cron-form-name"
                    className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                  />
                </label>

                {/* Schedule Presets */}
                <div className="space-y-2">
                  <span className="text-xs font-medium text-foreground">
                    调度周期预设 <span className="text-rose-600 dark:text-rose-400">*</span>
                  </span>
                  <div className="flex flex-wrap gap-1.5">
                    {CRON_SCHEDULE_PRESETS.map((preset) => {
                      const active = draft.presetKey === preset.key;
                      return (
                        <button
                          key={preset.key}
                          type="button"
                          onClick={() => handleSelectPreset(preset.key)}
                          data-testid={`cron-preset-${preset.key}`}
                          className={cn(
                            "min-h-[44px] rounded-lg border px-3 text-xs font-medium transition-colors md:min-h-[34px]",
                            active
                              ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                              : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                          )}
                        >
                          {preset.label}
                        </button>
                      );
                    })}
                  </div>
                </div>

                {/* Cron Expr + Timezone */}
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      5 字段 Cron 表达式（分 时 日 月 周）{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <input
                      type="text"
                      value={draft.cronExpr}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          presetKey: "custom",
                          cronExpr: e.target.value,
                        }))
                      }
                      placeholder="*/15 * * * *"
                      data-testid="cron-form-expr"
                      className={cn(
                        "h-11 rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                        liveCronCheck.ok
                          ? "border-input"
                          : "border-rose-500/60"
                      )}
                    />
                  </label>

                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      时区（IANA）{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <select
                      value={draft.timezone}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          timezone: e.target.value,
                        }))
                      }
                      data-testid="cron-form-timezone"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    >
                      {timezoneOptions.map((tz) => (
                        <option key={tz.value} value={tz.value}>
                          {tz.label}
                        </option>
                      ))}
                    </select>
                  </label>
                </div>

                {/* Live Cron Validation Preview */}
                {liveCronCheck.ok ? (
                  <div
                    data-testid="cron-expr-valid-hint"
                    className="flex items-center gap-2 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-2 text-[11px] text-emerald-700 dark:text-emerald-300"
                  >
                    <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
                    <span>
                      计划解析：
                      <strong>
                        {describeCronExpressionZh(liveCronCheck.normalizedExpr)}
                      </strong>{" "}
                      · {draft.timezone}（最短触发间隔{" "}
                      <code className="font-mono">
                        {liveCronCheck.minIntervalMinutes}m
                      </code>{" "}
                      ≥ 15m）
                    </span>
                  </div>
                ) : (
                  <div
                    data-testid="cron-expr-invalid-hint"
                    className="flex items-center gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-[11px] text-rose-700 dark:text-rose-300"
                  >
                    <XCircle className="h-3.5 w-3.5 shrink-0" />
                    <span>{liveCronCheck.error}</span>
                  </div>
                )}

                {/* Target Nodes Multi-Select (1..5) */}
                <div className="space-y-2">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="text-xs font-medium text-foreground">
                      目标节点（{MIN_CRON_NODES}–{MAX_CRON_NODES} 台，已选{" "}
                      <strong className="font-mono">
                        {draft.nodeIds.length}/{MAX_CRON_NODES}
                      </strong>
                      ） <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <div className="relative w-full sm:w-52">
                      <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                      <input
                        type="search"
                        value={nodeSearch}
                        onChange={(e) => setNodeSearch(e.target.value)}
                        placeholder="搜索节点..."
                        className="h-9 w-full rounded-md border border-input bg-background pl-8 pr-2.5 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring"
                      />
                    </div>
                  </div>

                  {nodes.length === 0 ? (
                    <div className="rounded-lg border border-dashed border-border px-3 py-4 text-center text-xs text-muted-foreground">
                      当前暂无已注册节点，请先在「节点管理」中接入服务器。
                    </div>
                  ) : (
                    <div className="max-h-40 space-y-1.5 overflow-y-auto rounded-lg border border-border bg-background/60 p-2">
                      {filteredModalNodes.map((n) => {
                        const checked = draft.nodeIds.includes(n.id);
                        const disabled =
                          !checked && draft.nodeIds.length >= MAX_CRON_NODES;
                        const statusMeta = getNodeStatusMeta(n.status);
                        return (
                          <label
                            key={n.id}
                            className={cn(
                              "flex min-h-[44px] cursor-pointer items-center justify-between gap-2 rounded-md border px-2.5 py-1.5 text-xs transition-colors md:min-h-[40px]",
                              checked
                                ? "border-primary/45 bg-primary/10"
                                : "border-transparent hover:bg-accent/50",
                              disabled && "cursor-not-allowed opacity-50"
                            )}
                          >
                            <div className="flex min-w-0 items-center gap-2">
                              <input
                                type="checkbox"
                                checked={checked}
                                disabled={disabled}
                                onChange={() => handleToggleNode(n.id)}
                                data-testid={`cron-form-node-${n.id}`}
                                className="h-4 w-4 shrink-0 rounded border-input"
                              />
                              <span className="truncate font-medium text-foreground">
                                {n.name}
                              </span>
                              <span className="hidden truncate font-mono text-[10px] text-muted-foreground sm:inline">
                                ({n.id})
                              </span>
                            </div>
                            <span
                              className={cn(
                                "inline-flex shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
                                statusMeta.style.badge
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 rounded-full",
                                  statusMeta.style.dot
                                )}
                              />
                              {statusMeta.label}
                            </span>
                          </label>
                        );
                      })}
                    </div>
                  )}
                </div>

                {/* Enabled Ops Skills Multi-Select (0..3) */}
                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-xs font-medium text-foreground">
                      关联已启用 Ops Skills（可选，0–{MAX_CRON_SKILLS} 个，已选{" "}
                      <strong className="font-mono">
                        {draft.skillSlugs.length}/{MAX_CRON_SKILLS}
                      </strong>
                      ）
                    </span>
                  </div>
                  {enabledSkills.length === 0 ? (
                    <p className="rounded-lg border border-dashed border-border px-3 py-2.5 text-[11px] text-muted-foreground">
                      当前暂无已启用的 Ops Skills，可直接留空，或前往「系统设置 → 运维技能库」启用只读排查 SOP。
                    </p>
                  ) : (
                    <div className="flex flex-wrap gap-1.5 rounded-lg border border-border bg-background/60 p-2.5">
                      {enabledSkills.map((sk) => {
                        const checked = draft.skillSlugs.includes(sk.slug);
                        const disabled =
                          !checked && draft.skillSlugs.length >= MAX_CRON_SKILLS;
                        return (
                          <button
                            key={sk.slug}
                            type="button"
                            disabled={disabled}
                            onClick={() => handleToggleSkill(sk.slug)}
                            data-testid={`cron-form-skill-${sk.slug}`}
                            title={sk.description}
                            className={cn(
                              "inline-flex min-h-[44px] items-center gap-1.5 rounded-full border px-2.5 py-1 text-xs transition-colors disabled:cursor-not-allowed disabled:opacity-45 md:min-h-0",
                              checked
                                ? "border-emerald-500/50 bg-emerald-500/15 font-medium text-emerald-700 dark:text-emerald-300"
                                : "border-border bg-card text-muted-foreground hover:bg-accent hover:text-foreground"
                            )}
                          >
                            <BookOpen className="h-3 w-3 shrink-0" />
                            <span>{sk.name}</span>
                            <code className="font-mono text-[10px] opacity-75">
                              {sk.slug}
                            </code>
                          </button>
                        );
                      })}
                    </div>
                  )}
                </div>

                {/* Inspection Objective */}
                <label className="flex flex-col gap-1.5">
                  <div className="flex items-center justify-between">
                    <span className="text-xs font-medium text-foreground">
                      巡检目标描述{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <span className="font-mono text-[11px] text-muted-foreground">
                      {Array.from(draft.objective.trim()).length}/
                      {MAX_CRON_OBJECTIVE_RUNES}
                    </span>
                  </div>
                  <textarea
                    rows={3}
                    value={draft.objective}
                    onChange={(e) =>
                      setDraft((prev) => ({
                        ...prev,
                        objective: e.target.value,
                      }))
                    }
                    maxLength={MAX_CRON_OBJECTIVE_RUNES}
                    placeholder="例如：检查磁盘使用率是否超过 85%、Docker 容器是否出现异常重启、以及最近 1 小时系统 journald 严重报错。"
                    data-testid="cron-form-objective"
                    className="rounded-lg border border-input bg-background px-3 py-2 text-xs leading-relaxed text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring"
                  />
                </label>

                {/* Notify Threshold & Budget */}
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                  <label className="flex flex-col gap-1.5 sm:col-span-1">
                    <span className="text-xs font-medium text-foreground">
                      通知最低严重度
                    </span>
                    <select
                      value={draft.notifyMinSeverity}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          notifyMinSeverity: e.target
                            .value as CronNotifyMinSeverity,
                        }))
                      }
                      data-testid="cron-form-notify-severity"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    >
                      {CRON_NOTIFY_SEVERITY_OPTIONS.map((opt) => (
                        <option key={opt.value} value={opt.value}>
                          {opt.label}
                        </option>
                      ))}
                    </select>
                  </label>

                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      最大步数（{MIN_CRON_MAX_STEPS}–{MAX_CRON_MAX_STEPS}）
                    </span>
                    <input
                      type="number"
                      min={MIN_CRON_MAX_STEPS}
                      max={MAX_CRON_MAX_STEPS}
                      value={draft.maxSteps}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          maxSteps: Number(e.target.value),
                        }))
                      }
                      data-testid="cron-form-max-steps"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>

                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      超时秒数（{MIN_CRON_TIMEOUT_SEC}–{MAX_CRON_TIMEOUT_SEC}）
                    </span>
                    <input
                      type="number"
                      min={MIN_CRON_TIMEOUT_SEC}
                      max={MAX_CRON_TIMEOUT_SEC}
                      step={15}
                      value={draft.timeoutSec}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          timeoutSec: Number(e.target.value),
                        }))
                      }
                      data-testid="cron-form-timeout"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>
                </div>

                {/* Default-OFF Critical Auto-Handoff Checkbox */}
                <label className="flex cursor-pointer items-start gap-2.5 rounded-xl border border-border bg-background/60 p-3 hover:bg-accent/40">
                  <input
                    type="checkbox"
                    checked={draft.autoHandoffOnCritical}
                    onChange={(e) =>
                      setDraft((prev) => ({
                        ...prev,
                        autoHandoffOnCritical: e.target.checked,
                      }))
                    }
                    data-testid="cron-form-auto-handoff"
                    className="mt-0.5 h-4 w-4 shrink-0 rounded border-input"
                  />
                  <div className="min-w-0 space-y-0.5">
                    <span className="text-xs font-medium text-foreground">
                      仅严重（critical）异常时自动预建只读 Handoff 会话（不触发 AI 推理）
                    </span>
                    <p className="text-[11px] leading-relaxed text-muted-foreground">
                      默认关闭以保持工作台侧边栏清爽。开启后仅当巡检判定为{" "}
                      <code className="font-mono">critical</code>{" "}
                      时单事务预置带诊断上下文的会话并在告警通知中附带直达链接，绝不自动调用大模型或执行修复命令。
                    </p>
                  </div>
                </label>
              </div>

              {/* Modal Footer */}
              <div className="flex flex-col-reverse gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:justify-end sm:px-5">
                <Button
                  type="button"
                  variant="outline"
                  disabled={submitting}
                  onClick={() => {
                    setModalMode(null);
                    setEditingJob(null);
                  }}
                  className="min-h-[44px] md:min-h-[36px]"
                >
                  取消
                </Button>
                <Button
                  type="submit"
                  disabled={submitting || !liveCronCheck.ok}
                  data-testid="cron-modal-submit"
                  className="min-h-[44px] gap-1.5 md:min-h-[36px]"
                >
                  {submitting && <Loader2 className="h-4 w-4 animate-spin" />}
                  <span>
                    {modalMode === "create" ? "创建定时巡检" : "保存修改"}
                  </span>
                </Button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Delete Confirmation Modal                                          */}
      {/* ================================================================== */}
      {deleteTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="delete-cron-job-title"
          data-testid="delete-cron-job-modal"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!deleting) setDeleteTarget(null);
            }}
          />
          <div className="relative z-10 w-full max-w-md space-y-4 rounded-xl border border-rose-500/40 bg-card p-5 shadow-2xl">
            <div className="flex items-start gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-rose-500/15 text-rose-600 dark:text-rose-400">
                <Trash2 className="h-4 w-4" />
              </div>
              <div className="min-w-0">
                <h3
                  id="delete-cron-job-title"
                  className="text-sm font-semibold text-foreground"
                >
                  确认删除定时巡检「{deleteTarget.name}」？
                </h3>
                <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
                  若该任务当前有在途巡检将自动中止，但已生成的历史自主排障轨迹与命令快照会完整保留在审计日志中。
                </p>
              </div>
            </div>

            <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
              <Button
                type="button"
                variant="outline"
                disabled={deleting}
                onClick={() => setDeleteTarget(null)}
                className="min-h-[44px] md:min-h-[36px]"
              >
                取消
              </Button>
              <Button
                type="button"
                variant="destructive"
                disabled={deleting}
                onClick={() => void handleConfirmDelete()}
                data-testid="confirm-delete-cron-job"
                className="min-h-[44px] gap-1.5 md:min-h-[36px]"
              >
                {deleting && <Loader2 className="h-4 w-4 animate-spin" />}
                <span>确认删除</span>
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
