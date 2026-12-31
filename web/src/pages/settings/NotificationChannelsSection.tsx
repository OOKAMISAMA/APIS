import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  Bell,
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Clock,
  Edit3,
  Filter,
  KeyRound,
  Loader2,
  Plus,
  RefreshCw,
  Save,
  Send,
  ShieldAlert,
  Timer,
  Trash2,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { api, APIError } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  formatAuditShortTime,
  formatAuditTimestamp,
  formatDurationMs,
} from "@/pages/audit/auditUtils";
import { createLatestRequestGuard } from "@/pages/audit/triageHelpers";
import {
  createNotificationChannel,
  DEFAULT_NODE_OFFLINE_GRACE_SECONDS,
  deleteNotificationChannel,
  listNotificationChannels,
  listNotificationDeliveries,
  MAX_NODE_OFFLINE_GRACE_SECONDS,
  MIN_NODE_OFFLINE_GRACE_SECONDS,
  setNotificationChannelEnabled,
  testNotificationChannel,
  updateNodeOfflineNotifyGraceSeconds,
  updateNotificationChannel,
  type CreateNotificationChannelRequest,
  type NotificationChannelDTO,
  type NotificationChannelType,
  type NotificationDeliveryDTO,
  type NotificationDeliveryStatus,
  type UpdateNotificationChannelRequest,
} from "./settingsApi";
import {
  createEditNotificationChannelDraft,
  createInitialNotificationChannelDraft,
  formatNotificationAPIError,
  getNotificationChannelTypeMeta,
  getNotificationDeliveryStatusMeta,
  getNotificationEventMeta,
  MAX_NOTIFICATION_NAME_RUNES,
  NOTIFICATION_CHANNEL_TYPE_OPTIONS,
  NOTIFICATION_CIDR_PRESETS,
  SUBSCRIBABLE_NOTIFICATION_EVENTS,
  validateNotificationChannelForm,
  type NotificationChannelFormDraft,
} from "./notificationHelpers";
import { appendCIDRPreset } from "./serviceTokenHelpers";

const DELIVERY_PAGE_SIZE = 20;

export function NotificationChannelsSection() {
  const [channels, setChannels] = useState<NotificationChannelDTO[]>([]);
  const [loadingChannels, setLoadingChannels] = useState(true);
  const [channelsError, setChannelsError] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<{
    tone: "emerald" | "amber" | "rose" | "blue";
    message: string;
  } | null>(null);

  // Track latest observed delivery duration per channel (from deliveries or test sends)
  const [latestDurationByChannel, setLatestDurationByChannel] = useState<
    Record<string, number>
  >({});
  const [togglingIds, setTogglingIds] = useState<Record<string, boolean>>({});
  const [testingIds, setTestingIds] = useState<Record<string, boolean>>({});

  // Node offline notification grace period state (#23)
  const [savedOfflineGraceSec, setSavedOfflineGraceSec] = useState<number>(
    DEFAULT_NODE_OFFLINE_GRACE_SECONDS
  );
  const [offlineGraceInput, setOfflineGraceInput] = useState<string>(
    String(DEFAULT_NODE_OFFLINE_GRACE_SECONDS)
  );
  const [offlineGraceLoading, setOfflineGraceLoading] = useState(true);
  const [offlineGraceSaving, setOfflineGraceSaving] = useState(false);
  const [offlineGraceMessage, setOfflineGraceMessage] = useState<string | null>(
    null
  );
  const [offlineGraceError, setOfflineGraceError] = useState<string | null>(
    null
  );

  // Create / Edit Modal state
  const [modalMode, setModalMode] = useState<"create" | "edit" | null>(null);
  const [editingChannel, setEditingChannel] =
    useState<NotificationChannelDTO | null>(null);
  const [draft, setDraft] = useState<NotificationChannelFormDraft>(() =>
    createInitialNotificationChannelDraft()
  );
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  // Delete confirmation modal state
  const [deleteTarget, setDeleteTarget] =
    useState<NotificationChannelDTO | null>(null);
  const [deleting, setDeleting] = useState(false);

  // Recent Deliveries state + race guard
  const [deliveryChannelId, setDeliveryChannelId] = useState("");
  const [deliveryEventType, setDeliveryEventType] = useState("");
  const [deliveryStatus, setDeliveryStatus] = useState<
    NotificationDeliveryStatus | ""
  >("");
  const [deliveryPage, setDeliveryPage] = useState(0);
  const [deliveries, setDeliveries] = useState<NotificationDeliveryDTO[]>([]);
  const [deliveriesTotal, setDeliveriesTotal] = useState(0);
  const [loadingDeliveries, setLoadingDeliveries] = useState(true);
  const [deliveriesError, setDeliveriesError] = useState<string | null>(null);
  const [deliveriesRefreshTick, setDeliveriesRefreshTick] = useState(0);

  const mountedRef = useRef(true);
  const submittingRef = useRef(false);
  const deletingRef = useRef(false);
  const channelsGuardRef = useRef(createLatestRequestGuard());
  const deliveriesGuardRef = useRef(createLatestRequestGuard());

  useEffect(() => {
    mountedRef.current = true;
    const channelsGuard = channelsGuardRef.current;
    const deliveriesGuard = deliveriesGuardRef.current;
    return () => {
      mountedRef.current = false;
      channelsGuard.dispose();
      deliveriesGuard.dispose();
    };
  }, []);

  const loadChannels = useCallback(async () => {
    const guard = channelsGuardRef.current;
    if (!mountedRef.current || guard.isDisposed()) return;
    const { seq, signal } = guard.start();
    setLoadingChannels(true);
    setChannelsError(null);
    try {
      const res = await listNotificationChannels(signal);
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setChannels(res.items ?? []);
      }
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setChannelsError(
          formatNotificationAPIError(err, "加载通知渠道列表失败，请检查网络连接")
        );
      }
    } finally {
      if (mountedRef.current && guard.isCurrent(seq, signal)) {
        setLoadingChannels(false);
      }
    }
  }, []);

  useEffect(() => {
    void loadChannels();
  }, [loadChannels]);

  useEffect(() => {
    const controller = new AbortController();
    setOfflineGraceLoading(true);
    api.settings
      .get(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          const val =
            typeof res.node_offline_notify_grace_seconds === "number"
              ? res.node_offline_notify_grace_seconds
              : DEFAULT_NODE_OFFLINE_GRACE_SECONDS;
          setSavedOfflineGraceSec(val);
          setOfflineGraceInput(String(val));
        }
      })
      .catch(() => {
        // Keep default 120s on transient failure.
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setOfflineGraceLoading(false);
        }
      });
    return () => controller.abort();
  }, []);

  const parsedOfflineGraceSec = Number(offlineGraceInput.trim());
  const offlineGraceValidationError =
    offlineGraceInput.trim() === "" ||
    !Number.isInteger(parsedOfflineGraceSec) ||
    parsedOfflineGraceSec < MIN_NODE_OFFLINE_GRACE_SECONDS ||
    parsedOfflineGraceSec > MAX_NODE_OFFLINE_GRACE_SECONDS
      ? `节点离线告警延迟须为 ${MIN_NODE_OFFLINE_GRACE_SECONDS} ~ ${MAX_NODE_OFFLINE_GRACE_SECONDS} 之间的整数秒`
      : null;
  const offlineGraceDirty =
    !offlineGraceValidationError &&
    parsedOfflineGraceSec !== savedOfflineGraceSec;

  const handleSaveOfflineGrace = async () => {
    if (offlineGraceSaving) return;
    setOfflineGraceError(null);
    setOfflineGraceMessage(null);
    if (offlineGraceValidationError) {
      setOfflineGraceError(offlineGraceValidationError);
      return;
    }
    setOfflineGraceSaving(true);
    try {
      const res = await updateNodeOfflineNotifyGraceSeconds(
        parsedOfflineGraceSec
      );
      const persisted =
        res.node_offline_notify_grace_seconds ?? parsedOfflineGraceSec;
      setSavedOfflineGraceSec(persisted);
      setOfflineGraceInput(String(persisted));
      setOfflineGraceMessage(
        persisted === 0
          ? "已设为 0 秒：节点离线将立即触发告警。"
          : `节点离线告警延迟已更新为 ${persisted} 秒。`
      );
    } catch (err) {
      setOfflineGraceError(
        err instanceof APIError
          ? err.message
          : "保存节点离线告警延迟配置失败"
      );
    } finally {
      setOfflineGraceSaving(false);
    }
  };

  useEffect(() => {
    const guard = deliveriesGuardRef.current;
    const { seq, signal } = guard.start();
    setLoadingDeliveries(true);
    setDeliveriesError(null);

    listNotificationDeliveries(
      {
        channel_id: deliveryChannelId || undefined,
        event_type: deliveryEventType || undefined,
        status: deliveryStatus || undefined,
        limit: DELIVERY_PAGE_SIZE,
        offset: deliveryPage * DELIVERY_PAGE_SIZE,
      },
      signal
    )
      .then((res) => {
        if (!guard.isCurrent(seq, signal)) return;
        const rows = res.items ?? [];
        setDeliveries(rows);
        setDeliveriesTotal(res.total ?? 0);
        // Hydrate latest observed duration for channels when viewing unfiltered first page
        if (
          !deliveryChannelId &&
          !deliveryEventType &&
          !deliveryStatus &&
          deliveryPage === 0
        ) {
          setLatestDurationByChannel((prev) => {
            const next = { ...prev };
            for (const row of rows) {
              if (!(row.channel_id in next) && typeof row.duration_ms === "number") {
                next[row.channel_id] = row.duration_ms;
              }
            }
            return next;
          });
        }
      })
      .catch((err) => {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (guard.isCurrent(seq, signal)) {
          setDeliveriesError(
            formatNotificationAPIError(err, "加载近期投递记录失败")
          );
        }
      })
      .finally(() => {
        if (guard.isCurrent(seq, signal)) {
          setLoadingDeliveries(false);
        }
      });
  }, [
    deliveryChannelId,
    deliveryEventType,
    deliveryStatus,
    deliveryPage,
    deliveriesRefreshTick,
  ]);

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
        setEditingChannel(null);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => {
      document.body.style.overflow = prevOverflow;
      window.removeEventListener("keydown", onKeyDown);
    };
  }, [anyModalOpen, deleteTarget, deleting, modalMode, submitting]);

  const currentTypeMeta = useMemo(
    () => getNotificationChannelTypeMeta(draft.channelType),
    [draft.channelType]
  );

  const handleOpenCreate = () => {
    setModalMode("create");
    setEditingChannel(null);
    setDraft(createInitialNotificationChannelDraft());
    setAdvancedOpen(false);
    setFormError(null);
  };

  const handleOpenEdit = (ch: NotificationChannelDTO) => {
    setModalMode("edit");
    setEditingChannel(ch);
    const editDraft = createEditNotificationChannelDraft(ch);
    setDraft(editDraft);
    setAdvancedOpen(Boolean(ch.allowed_private_cidrs));
    setFormError(null);
  };

  const handleToggleEvent = (evValue: string) => {
    setDraft((prev) => {
      const exists = prev.events.includes(evValue);
      return {
        ...prev,
        events: exists
          ? prev.events.filter((e) => e !== evValue)
          : [...prev.events, evValue],
      };
    });
  };

  const handleSubmitModal = async (event: React.FormEvent) => {
    event.preventDefault();
    if (!modalMode || submittingRef.current) return;
    setFormError(null);

    const validated = validateNotificationChannelForm(
      draft,
      modalMode,
      editingChannel?.channel_type
    );
    if (!validated.ok) {
      setFormError(validated.error);
      return;
    }

    submittingRef.current = true;
    setSubmitting(true);
    try {
      if (modalMode === "create") {
        const created = await createNotificationChannel(
          validated.payload as CreateNotificationChannelRequest
        );
        if (!mountedRef.current) return;
        channelsGuardRef.current.cancelAll();
        setChannels((prev) => [created, ...prev]);
        setModalMode(null);
        setFeedback({
          tone: "emerald",
          message: `已创建通知渠道「${created.name}」，可点击「发送测试」验证连通性。`,
        });
      } else if (editingChannel) {
        const updated = await updateNotificationChannel(
          editingChannel.id,
          validated.payload as UpdateNotificationChannelRequest
        );
        if (!mountedRef.current) return;
        channelsGuardRef.current.cancelAll();
        setChannels((prev) =>
          prev.map((item) => (item.id === updated.id ? updated : item))
        );
        setModalMode(null);
        setEditingChannel(null);
        setFeedback({
          tone: "emerald",
          message: `已更新通知渠道「${updated.name}」配置。`,
        });
      }
    } catch (err) {
      if (!mountedRef.current) return;
      setFormError(
        formatNotificationAPIError(
          err,
          modalMode === "create" ? "创建通知渠道失败" : "更新通知渠道失败"
        )
      );
    } finally {
      submittingRef.current = false;
      if (mountedRef.current) {
        setSubmitting(false);
      }
    }
  };

  const handleToggleEnabled = async (ch: NotificationChannelDTO) => {
    if (togglingIds[ch.id]) return;
    const nextEnabled = !ch.enabled;
    setTogglingIds((prev) => ({ ...prev, [ch.id]: true }));
    setFeedback(null);
    try {
      const updated = await setNotificationChannelEnabled(ch.id, nextEnabled);
      if (!mountedRef.current) return;
      channelsGuardRef.current.cancelAll();
      setChannels((prev) =>
        prev.map((item) => (item.id === updated.id ? updated : item))
      );
      setFeedback({
        tone: nextEnabled ? "emerald" : "amber",
        message: nextEnabled
          ? `已启用通知渠道「${updated.name}」`
          : `已停用通知渠道「${updated.name}」`,
      });
    } catch (err) {
      if (!mountedRef.current) return;
      setFeedback({
        tone: "rose",
        message: formatNotificationAPIError(err, "切换渠道启停状态失败"),
      });
    } finally {
      if (mountedRef.current) {
        setTogglingIds((prev) => {
          const next = { ...prev };
          delete next[ch.id];
          return next;
        });
      }
    }
  };

  const handleTestChannel = async (ch: NotificationChannelDTO) => {
    if (testingIds[ch.id]) return;
    setTestingIds((prev) => ({ ...prev, [ch.id]: true }));
    setFeedback(null);
    try {
      const res = await testNotificationChannel(ch.id);
      if (!mountedRef.current) return;
      channelsGuardRef.current.cancelAll();
      setLatestDurationByChannel((prev) => ({
        ...prev,
        [ch.id]: res.duration_ms,
      }));
      if (res.status === "success") {
        setFeedback({
          tone: "emerald",
          message: `渠道「${ch.name}」测试投递成功（HTTP ${res.http_status || 200}，耗时 ${formatDurationMs(res.duration_ms)}）`,
        });
      } else {
        setFeedback({
          tone: "rose",
          message: `渠道「${ch.name}」测试投递失败${res.http_status ? `（HTTP ${res.http_status}）` : ""}：${res.error_message || "请检查目标地址与内网白名单配置"}`,
        });
      }
      if (mountedRef.current && !channelsGuardRef.current.isDisposed()) {
        void loadChannels();
        setDeliveriesRefreshTick((n) => n + 1);
      }
    } catch (err) {
      if (!mountedRef.current) return;
      setFeedback({
        tone: "rose",
        message: formatNotificationAPIError(err, "发送测试通知失败"),
      });
    } finally {
      if (mountedRef.current) {
        setTestingIds((prev) => {
          const next = { ...prev };
          delete next[ch.id];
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
      await deleteNotificationChannel(target.id);
      if (!mountedRef.current) return;
      channelsGuardRef.current.cancelAll();
      setChannels((prev) => prev.filter((item) => item.id !== target.id));
      if (deliveryChannelId === target.id) {
        setDeliveryChannelId("");
        setDeliveryPage(0);
      }
      setFeedback({
        tone: "amber",
        message: `已删除通知渠道「${target.name}」及其关联投递日志。`,
      });
      setDeleteTarget(null);
      setDeliveriesRefreshTick((n) => n + 1);
    } catch (err) {
      if (!mountedRef.current) return;
      setFeedback({
        tone: "rose",
        message: formatNotificationAPIError(err, "删除通知渠道失败"),
      });
      setDeleteTarget(null);
    } finally {
      deletingRef.current = false;
      if (mountedRef.current) {
        setDeleting(false);
      }
    }
  };

  const hasDeliveryFilters = Boolean(
    deliveryChannelId || deliveryEventType || deliveryStatus
  );
  const hasNextDeliveryPage =
    (deliveryPage + 1) * DELIVERY_PAGE_SIZE < deliveriesTotal;
  const deliveryRangeStart =
    deliveries.length === 0 ? 0 : deliveryPage * DELIVERY_PAGE_SIZE + 1;
  const deliveryRangeEnd =
    deliveryPage * DELIVERY_PAGE_SIZE + deliveries.length;

  return (
    <div data-testid="notification-channels-section" className="space-y-6">
      {/* Section Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <Bell className="h-5 w-5 shrink-0 text-primary" aria-hidden="true" />
            <h2 className="text-base font-semibold text-foreground sm:text-lg">
              消息通知渠道（Webhook / IM / Bark）
            </h2>
          </div>
          <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
            配置外部待审批、定时只读巡检告警与节点离线通知推送。所有目标地址与签名密钥均以 AES-256-GCM 加密存储，出站投递严格受 SSRF 与防重定向保护。
          </p>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => {
              void loadChannels();
              setDeliveriesRefreshTick((n) => n + 1);
            }}
            disabled={loadingChannels}
            data-testid="notifications-refresh-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <RefreshCw
              className={cn("h-3.5 w-3.5", loadingChannels && "animate-spin")}
            />
            <span>刷新</span>
          </Button>
          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreate}
            data-testid="notifications-create-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>新增通知渠道</span>
          </Button>
        </div>
      </div>

      {/* Feedback Banner */}
      {feedback && (
        <div
          role="status"
          data-testid="notifications-feedback"
          className={cn(
            "flex items-start justify-between gap-3 rounded-lg border px-3.5 py-2.5 text-xs",
            SEMANTIC_STYLES[feedback.tone].bg,
            SEMANTIC_STYLES[feedback.tone].border,
            SEMANTIC_STYLES[feedback.tone].text
          )}
        >
          <span className="min-w-0 break-words leading-relaxed [overflow-wrap:anywhere]">
            {feedback.message}
          </span>
          <button
            type="button"
            onClick={() => setFeedback(null)}
            aria-label="关闭通知提示"
            className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded opacity-75 hover:opacity-100 md:min-h-0 md:min-w-0"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* Node Offline Notification Grace Period Card (#23) */}
      <section
        data-testid="node-offline-grace-card"
        className="rounded-xl border border-border bg-background/60 p-4"
      >
        <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
          <div className="min-w-0 flex-1 space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <Timer className="h-4 w-4 text-primary" />
              <label
                htmlFor="settings-node-offline-grace-seconds"
                className="text-sm font-semibold text-foreground"
              >
                节点离线告警延迟（秒）
              </label>
              <span className="rounded-md border border-blue-500/35 bg-blue-500/10 px-1.5 py-0.5 font-mono text-[10px] font-medium text-blue-700 dark:text-blue-300">
                默认 {DEFAULT_NODE_OFFLINE_GRACE_SECONDS}s · 范围{" "}
                {MIN_NODE_OFFLINE_GRACE_SECONDS} ~{" "}
                {MAX_NODE_OFFLINE_GRACE_SECONDS}s
              </span>
            </div>
            <p className="text-xs leading-relaxed text-muted-foreground">
              用于过滤网络闪断与 Agent 升级重启导致的误报。节点离线超过该宽限期仍未恢复时才派发离线告警；宽限期内恢复上线将静默取消，不触发离线或恢复通知（设为{" "}
              <code className="font-mono">0</code> 表示离线后立即告警；单渠道重复推送间隔请通过各渠道的「告警冷却」配置）。
            </p>
          </div>

          <div className="flex shrink-0 flex-wrap items-center gap-2">
            <input
              id="settings-node-offline-grace-seconds"
              type="number"
              inputMode="numeric"
              min={MIN_NODE_OFFLINE_GRACE_SECONDS}
              max={MAX_NODE_OFFLINE_GRACE_SECONDS}
              step={1}
              disabled={offlineGraceLoading || offlineGraceSaving}
              value={offlineGraceInput}
              onChange={(e) => {
                setOfflineGraceInput(e.target.value);
                setOfflineGraceError(null);
                setOfflineGraceMessage(null);
              }}
              data-testid="settings-node-offline-grace-input"
              className={cn(
                "h-11 w-28 rounded-lg border bg-background px-3 font-mono text-sm text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                offlineGraceValidationError ? "border-rose-500" : "border-input"
              )}
            />
            <Button
              type="button"
              size="sm"
              disabled={
                offlineGraceLoading ||
                offlineGraceSaving ||
                Boolean(offlineGraceValidationError) ||
                !offlineGraceDirty
              }
              onClick={() => void handleSaveOfflineGrace()}
              data-testid="settings-node-offline-grace-save-btn"
              className="min-h-[44px] gap-1.5 md:min-h-[36px]"
            >
              {offlineGraceSaving ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Save className="h-3.5 w-3.5" />
              )}
              <span>保存</span>
            </Button>
          </div>
        </div>

        {offlineGraceValidationError && (
          <p
            data-testid="settings-node-offline-grace-validation-error"
            className="mt-2 text-xs text-rose-600 dark:text-rose-400"
          >
            {offlineGraceValidationError}
          </p>
        )}
        {offlineGraceMessage && (
          <div
            role="status"
            data-testid="settings-node-offline-grace-success"
            className="mt-2.5 flex items-center gap-1.5 rounded-md border border-emerald-500/35 bg-emerald-500/10 px-2.5 py-1.5 text-xs text-emerald-700 dark:text-emerald-300"
          >
            <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
            <span>{offlineGraceMessage}</span>
          </div>
        )}
        {offlineGraceError && (
          <div
            role="alert"
            data-testid="settings-node-offline-grace-error"
            className="mt-2.5 flex items-center gap-1.5 rounded-md border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-xs text-rose-700 dark:text-rose-300"
          >
            <XCircle className="h-3.5 w-3.5 shrink-0" />
            <span>{offlineGraceError}</span>
          </div>
        )}
      </section>

      {/* Channel List Error */}
      {channelsError && (
        <div
          role="alert"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-xs text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2">
            <XCircle className="h-4 w-4 shrink-0" />
            <span>{channelsError}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadChannels()}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重试加载
          </Button>
        </div>
      )}

      {/* Channel Cards */}
      {loadingChannels && channels.length === 0 ? (
        <div className="flex items-center justify-center gap-2 py-12 text-sm text-muted-foreground">
          <Loader2 className="h-5 w-5 animate-spin text-primary" />
          <span>正在加载通知渠道配置...</span>
        </div>
      ) : channels.length === 0 ? (
        <div
          data-testid="notifications-empty-state"
          className="flex flex-col items-center justify-center gap-3 rounded-xl border border-dashed border-border bg-muted/20 px-4 py-12 text-center"
        >
          <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-card text-muted-foreground">
            <Bell className="h-5 w-5" />
          </div>
          <div className="max-w-md space-y-1">
            <p className="text-sm font-medium text-foreground">
              尚未配置任何消息通知渠道
            </p>
            <p className="text-xs leading-relaxed text-muted-foreground">
              支持 Generic Webhook（含 HMAC-SHA256 验签）、Bark、飞书、钉钉与 Telegram 免 SDK 推送，实现手机秒批 L2 变更与无人值守巡检告警。
            </p>
          </div>
          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreate}
            className="mt-1 min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>添加第一个通知渠道</span>
          </Button>
        </div>
      ) : (
        <div className="space-y-3" data-testid="notification-channels-list">
          {channels.map((ch) => {
            const typeMeta = getNotificationChannelTypeMeta(ch.channel_type);
            const lastStatusMeta = getNotificationDeliveryStatusMeta(
              ch.last_delivery_status
            );
            const isToggling = Boolean(togglingIds[ch.id]);
            const isTesting = Boolean(testingIds[ch.id]);
            const lastDuration = latestDurationByChannel[ch.id];

            return (
              <article
                key={ch.id}
                data-testid={`notification-channel-card-${ch.id}`}
                className={cn(
                  "min-w-0 rounded-xl border bg-background/60 p-4 transition-colors",
                  ch.enabled
                    ? ch.last_delivery_status === "failed"
                      ? "border-rose-500/40"
                      : "border-border"
                    : "border-border/70 opacity-80"
                )}
              >
                <div className="flex flex-col gap-3 lg:flex-row lg:items-start lg:justify-between">
                  <div className="min-w-0 flex-1 space-y-2.5">
                    {/* Title + Type Badge + Secret + Status */}
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="truncate text-sm font-semibold text-foreground">
                        {ch.name}
                      </h3>
                      <span
                        className={cn(
                          "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                          SEMANTIC_STYLES[typeMeta.badgeTone].badge
                        )}
                      >
                        {typeMeta.label}
                      </span>
                      {ch.has_secret && (
                        <span className="inline-flex items-center gap-1 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
                          <KeyRound className="h-2.5 w-2.5 shrink-0" />
                          已加签
                        </span>
                      )}
                      {ch.allowed_private_cidrs && (
                        <span className="inline-flex items-center rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 font-mono text-[10px] text-amber-700 dark:text-amber-300">
                          内网白名单
                        </span>
                      )}
                      {!ch.enabled && (
                        <span className="inline-flex items-center rounded-full border border-slate-500/30 bg-slate-500/15 px-2 py-0.5 text-[10px] font-medium text-slate-700 dark:text-slate-300">
                          已停用
                        </span>
                      )}
                    </div>

                    {/* Masked Target (independent horizontal scroll) */}
                    <div className="min-w-0 max-w-full overflow-x-auto rounded-lg border border-border/80 bg-muted/35 px-2.5 py-1.5">
                      <code
                        data-testid={`notification-channel-target-${ch.id}`}
                        className="whitespace-nowrap font-mono text-xs text-foreground"
                      >
                        {ch.target_masked || "(已加密存储)"}
                      </code>
                    </div>

                    {/* Subscribed Events Capsules */}
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-[11px] text-muted-foreground">
                        订阅事件:
                      </span>
                      {ch.events.length === 0 ? (
                        <span className="text-[11px] text-amber-700 dark:text-amber-300">
                          未订阅任何事件
                        </span>
                      ) : (
                        ch.events.map((ev) => {
                          const evMeta = getNotificationEventMeta(ev);
                          return (
                            <span
                              key={ev}
                              className={cn(
                                "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
                                evMeta.style.badge
                              )}
                            >
                              {evMeta.label}
                            </span>
                          );
                        })
                      )}
                      {ch.channel_type === "telegram" && ch.extra_config?.chat_id && (
                        <span className="rounded border border-border bg-card px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                          Chat: {ch.extra_config.chat_id}
                        </span>
                      )}
                      {ch.channel_type === "bark" && ch.extra_config?.group && (
                        <span className="rounded border border-border bg-card px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                          分组: {ch.extra_config.group}
                        </span>
                      )}
                      <span
                        title="告警冷却（debounce_sec）：同一节点告警触发后的最小重复推送间隔，区别于上方全局「节点离线告警延迟」宽限期"
                        className="rounded border border-border bg-card px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground"
                      >
                        告警冷却: {ch.debounce_sec > 0 ? `${ch.debounce_sec}s` : "关闭"}
                      </span>
                    </div>

                    {/* Last Delivery Status & Duration */}
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
                      <span className="inline-flex items-center gap-1.5">
                        <span>最近投递:</span>
                        <span
                          className={cn(
                            "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-semibold",
                            lastStatusMeta.style.badge
                          )}
                        >
                          <span
                            className={cn(
                              "h-1.5 w-1.5 rounded-full",
                              lastStatusMeta.style.dot
                            )}
                          />
                          {lastStatusMeta.label}
                        </span>
                      </span>
                      {ch.last_delivery_at && (
                        <span
                          className="inline-flex items-center gap-1 font-mono"
                          title={formatAuditTimestamp(ch.last_delivery_at)}
                        >
                          <Clock className="h-3 w-3 shrink-0" />
                          {formatAuditShortTime(ch.last_delivery_at)}
                        </span>
                      )}
                      {typeof lastDuration === "number" && (
                        <span className="font-mono text-foreground">
                          耗时 {formatDurationMs(lastDuration)}
                        </span>
                      )}
                    </div>

                    {/* Last Delivery Error (independent horizontal scroll) */}
                    {ch.last_delivery_error && (
                      <div className="min-w-0 max-w-full overflow-x-auto rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-700 dark:text-rose-300">
                        <span className="whitespace-nowrap font-mono">
                          最近错误：{ch.last_delivery_error}
                        </span>
                      </div>
                    )}
                  </div>

                  {/* Controls: Switch + Test + Edit + Delete */}
                  <div className="flex flex-wrap items-center gap-2 lg:shrink-0 lg:justify-end">
                    <button
                      type="button"
                      role="switch"
                      aria-checked={ch.enabled}
                      aria-label={`${ch.enabled ? "停用" : "启用"}渠道 ${ch.name}`}
                      disabled={isToggling}
                      onClick={() => void handleToggleEnabled(ch)}
                      data-testid={`notification-channel-switch-${ch.id}`}
                      className="inline-flex min-h-[44px] items-center gap-2 rounded-lg border border-border bg-card px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent disabled:opacity-50 md:min-h-[34px]"
                    >
                      <span
                        className={cn(
                          "relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors",
                          ch.enabled
                            ? "bg-emerald-500"
                            : "bg-slate-300 dark:bg-slate-600"
                        )}
                      >
                        <span
                          className={cn(
                            "inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform",
                            ch.enabled ? "translate-x-4" : "translate-x-0.5"
                          )}
                        />
                      </span>
                      <span>{ch.enabled ? "已启用" : "已停用"}</span>
                    </button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={isTesting}
                      onClick={() => void handleTestChannel(ch)}
                      data-testid={`notification-channel-test-${ch.id}`}
                      className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                    >
                      {isTesting ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <Send className="h-3.5 w-3.5" />
                      )}
                      <span>发送测试</span>
                    </Button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => handleOpenEdit(ch)}
                      data-testid={`notification-channel-edit-${ch.id}`}
                      className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                    >
                      <Edit3 className="h-3.5 w-3.5" />
                      <span>编辑</span>
                    </Button>

                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => setDeleteTarget(ch)}
                      data-testid={`notification-channel-delete-${ch.id}`}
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
      {/* Recent Deliveries Section                                          */}
      {/* ================================================================== */}
      <section
        aria-label="近期投递记录"
        data-testid="notification-deliveries-section"
        className="space-y-3 border-t border-border pt-6"
      >
        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <h3 className="text-sm font-semibold text-foreground">
              近期投递记录
            </h3>
            <p className="text-xs text-muted-foreground">
              自动保留最近 14 天且最多 2,000 条脱敏投递审计记录（共{" "}
              <span className="font-mono text-foreground">{deliveriesTotal}</span>{" "}
              条）
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            {hasDeliveryFilters && (
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => {
                  setDeliveryChannelId("");
                  setDeliveryEventType("");
                  setDeliveryStatus("");
                  setDeliveryPage(0);
                }}
                className="min-h-[44px] gap-1.5 md:min-h-[34px]"
              >
                <X className="h-3.5 w-3.5" />
                <span>清空筛选</span>
              </Button>
            )}
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => setDeliveriesRefreshTick((n) => n + 1)}
              disabled={loadingDeliveries}
              data-testid="deliveries-refresh-btn"
              className="min-h-[44px] gap-1.5 md:min-h-[34px]"
            >
              <RefreshCw
                className={cn(
                  "h-3.5 w-3.5",
                  loadingDeliveries && "animate-spin"
                )}
              />
              <span>刷新记录</span>
            </Button>
          </div>
        </div>

        {/* Deliveries Filters */}
        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Filter className="h-3 w-3" />
              按渠道筛选
            </span>
            <select
              value={deliveryChannelId}
              onChange={(e) => {
                setDeliveryChannelId(e.target.value);
                setDeliveryPage(0);
              }}
              aria-label="按通知渠道筛选投递记录"
              data-testid="deliveries-filter-channel"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              <option value="">全部渠道</option>
              {channels.map((ch) => (
                <option key={ch.id} value={ch.id}>
                  {ch.name}
                </option>
              ))}
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <Bell className="h-3 w-3" />
              按事件类型筛选
            </span>
            <select
              value={deliveryEventType}
              onChange={(e) => {
                setDeliveryEventType(e.target.value);
                setDeliveryPage(0);
              }}
              aria-label="按事件类型筛选投递记录"
              data-testid="deliveries-filter-event"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              <option value="">全部事件</option>
              {SUBSCRIBABLE_NOTIFICATION_EVENTS.map((ev) => (
                <option key={ev.value} value={ev.value}>
                  {ev.label} ({ev.value})
                </option>
              ))}
              <option value="test.ping">测试验证 (test.ping)</option>
            </select>
          </label>

          <label className="flex flex-col gap-1">
            <span className="inline-flex items-center gap-1 text-[11px] font-medium text-muted-foreground">
              <CheckCircle2 className="h-3 w-3" />
              按投递状态筛选
            </span>
            <select
              value={deliveryStatus}
              onChange={(e) => {
                setDeliveryStatus(
                  e.target.value as NotificationDeliveryStatus | ""
                );
                setDeliveryPage(0);
              }}
              aria-label="按状态筛选投递记录"
              data-testid="deliveries-filter-status"
              className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
            >
              <option value="">全部状态</option>
              <option value="success">成功</option>
              <option value="failed">失败</option>
              <option value="suppressed">防抖抑制</option>
            </select>
          </label>
        </div>

        {deliveriesError && (
          <div
            role="alert"
            className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
          >
            {deliveriesError}
          </div>
        )}

        <div className="overflow-hidden rounded-xl border border-border bg-background/50">
          {loadingDeliveries && deliveries.length === 0 ? (
            <div className="flex items-center justify-center gap-2 py-10 text-xs text-muted-foreground">
              <Loader2 className="h-4 w-4 animate-spin text-primary" />
              <span>正在加载投递记录...</span>
            </div>
          ) : deliveries.length === 0 ? (
            <div className="px-4 py-10 text-center text-xs text-muted-foreground">
              暂无符合条件的通知投递记录。
            </div>
          ) : (
            <>
              {/* Desktop Table */}
              <div className="hidden overflow-x-auto md:block">
                <table className="w-full min-w-[780px] border-collapse text-left text-xs">
                  <thead>
                    <tr className="border-b border-border bg-muted/35 text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">
                      <th className="px-3 py-2.5">时间</th>
                      <th className="px-3 py-2.5">渠道</th>
                      <th className="px-3 py-2.5">事件类型</th>
                      <th className="px-3 py-2.5">状态</th>
                      <th className="px-3 py-2.5 text-right">重试 / HTTP</th>
                      <th className="px-3 py-2.5 text-right">耗时</th>
                      <th className="px-3 py-2.5">脱敏错误信息</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border/70">
                    {deliveries.map((d) => {
                      const stMeta = getNotificationDeliveryStatusMeta(d.status);
                      const evMeta = getNotificationEventMeta(d.event_type);
                      return (
                        <tr
                          key={d.id}
                          data-testid={`delivery-row-${d.id}`}
                          className="align-top transition-colors hover:bg-accent/40"
                        >
                          <td
                            className="whitespace-nowrap px-3 py-2.5 font-mono text-muted-foreground"
                            title={formatAuditTimestamp(d.created_at)}
                          >
                            {formatAuditShortTime(d.created_at)}
                          </td>
                          <td className="px-3 py-2.5 font-medium text-foreground">
                            {d.channel_name || d.channel_id}
                          </td>
                          <td className="whitespace-nowrap px-3 py-2.5">
                            <span
                              className={cn(
                                "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
                                evMeta.style.badge
                              )}
                            >
                              {evMeta.label}
                            </span>
                          </td>
                          <td className="whitespace-nowrap px-3 py-2.5">
                            <span
                              className={cn(
                                "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-semibold",
                                stMeta.style.badge
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 rounded-full",
                                  stMeta.style.dot
                                )}
                              />
                              {stMeta.label}
                            </span>
                          </td>
                          <td className="whitespace-nowrap px-3 py-2.5 text-right font-mono text-muted-foreground">
                            <span>{d.attempts} 次</span>
                            <span className="mx-1 text-border">/</span>
                            <span className="text-foreground">
                              {d.http_status > 0 ? `HTTP ${d.http_status}` : "--"}
                            </span>
                          </td>
                          <td className="whitespace-nowrap px-3 py-2.5 text-right font-mono text-muted-foreground">
                            {formatDurationMs(d.duration_ms)}
                          </td>
                          <td className="max-w-[260px] px-3 py-2.5">
                            {d.error_message ? (
                              <div className="overflow-x-auto">
                                <code className="whitespace-nowrap font-mono text-[11px] text-rose-700 dark:text-rose-300">
                                  {d.error_message}
                                </code>
                              </div>
                            ) : (
                              <span className="text-muted-foreground">—</span>
                            )}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>

              {/* Mobile Delivery Cards */}
              <div className="divide-y divide-border md:hidden">
                {deliveries.map((d) => {
                  const stMeta = getNotificationDeliveryStatusMeta(d.status);
                  const evMeta = getNotificationEventMeta(d.event_type);
                  return (
                    <div
                      key={d.id}
                      data-testid={`delivery-card-${d.id}`}
                      className="min-w-0 space-y-2 p-3"
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <span className="truncate text-xs font-semibold text-foreground">
                          {d.channel_name || d.channel_id}
                        </span>
                        <span
                          className={cn(
                            "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-semibold",
                            stMeta.style.badge
                          )}
                        >
                          <span
                            className={cn(
                              "h-1.5 w-1.5 rounded-full",
                              stMeta.style.dot
                            )}
                          />
                          {stMeta.label}
                        </span>
                      </div>

                      <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
                        <span
                          className={cn(
                            "inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-medium",
                            evMeta.style.badge
                          )}
                        >
                          {evMeta.label}
                        </span>
                        <span className="font-mono text-muted-foreground">
                          {formatAuditShortTime(d.created_at)}
                        </span>
                        <span className="font-mono text-muted-foreground">
                          {d.attempts} 次 ·{" "}
                          {d.http_status > 0 ? `HTTP ${d.http_status}` : "HTTP --"}
                        </span>
                        <span className="font-mono text-muted-foreground">
                          {formatDurationMs(d.duration_ms)}
                        </span>
                      </div>

                      {d.error_message && (
                        <div className="min-w-0 max-w-full overflow-x-auto rounded border border-rose-500/35 bg-rose-500/10 px-2 py-1 text-[11px] text-rose-700 dark:text-rose-300">
                          <code className="whitespace-nowrap font-mono">
                            {d.error_message}
                          </code>
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>
            </>
          )}

          {/* Deliveries Pagination */}
          <div className="flex flex-col items-center justify-between gap-2 border-t border-border bg-muted/20 px-3.5 py-2.5 sm:flex-row">
            <span className="text-xs text-muted-foreground">
              第 <strong className="font-mono text-foreground">{deliveryPage + 1}</strong> 页
              {deliveries.length > 0 && (
                <>
                  {" "}
                  · 显示{" "}
                  <span className="font-mono text-foreground">
                    {deliveryRangeStart}–{deliveryRangeEnd}
                  </span>{" "}
                  / {deliveriesTotal} 条
                </>
              )}
            </span>
            <div className="flex w-full items-center justify-end gap-2 sm:w-auto">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={deliveryPage === 0 || loadingDeliveries}
                onClick={() => setDeliveryPage((p) => Math.max(0, p - 1))}
                className="min-h-[44px] flex-1 gap-1 md:min-h-[32px] md:flex-initial"
              >
                <ChevronLeft className="h-4 w-4" />
                <span>上一页</span>
              </Button>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={!hasNextDeliveryPage || loadingDeliveries}
                onClick={() => setDeliveryPage((p) => p + 1)}
                className="min-h-[44px] flex-1 gap-1 md:min-h-[32px] md:flex-initial"
              >
                <span>下一页</span>
                <ChevronRight className="h-4 w-4" />
              </Button>
            </div>
          </div>
        </div>
      </section>

      {/* ================================================================== */}
      {/* Create / Edit Channel Modal                                        */}
      {/* ================================================================== */}
      {modalMode && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="notification-channel-modal-title"
          data-testid="notification-channel-modal"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!submitting) {
                setModalMode(null);
                setEditingChannel(null);
              }
            }}
          />

          <div className="relative z-10 flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
            <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
              <div>
                <h3
                  id="notification-channel-modal-title"
                  className="text-base font-semibold text-foreground"
                >
                  {modalMode === "create" ? "新增消息通知渠道" : "编辑消息通知渠道"}
                </h3>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  {modalMode === "create"
                    ? "目标地址与签名密钥将使用 AES-256-GCM 加密存储，列表与日志永不明文回显。"
                    : "目标地址或签名密钥留空时保留服务端原加密值；启停状态请通过列表开关单独控制。"}
                </p>
              </div>
              <button
                type="button"
                disabled={submitting}
                onClick={() => {
                  setModalMode(null);
                  setEditingChannel(null);
                }}
                aria-label="关闭通知渠道弹窗"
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
                    data-testid="notification-modal-error"
                    className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-700 dark:text-rose-300"
                  >
                    <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                    <span>{formError}</span>
                  </div>
                )}

                {/* Name + Channel Type */}
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      渠道名称 <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <input
                      type="text"
                      value={draft.name}
                      onChange={(e) =>
                        setDraft((prev) => ({ ...prev, name: e.target.value }))
                      }
                      maxLength={MAX_NOTIFICATION_NAME_RUNES}
                      placeholder="例如：值班飞书告警群 / 个人 Bark 手机推送"
                      data-testid="notification-form-name"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>

                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      渠道类型 <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <select
                      value={draft.channelType}
                      onChange={(e) => {
                        const nextType = e.target
                          .value as NotificationChannelType;
                        setDraft((prev) => ({
                          ...prev,
                          channelType: nextType,
                          clearSecret: false,
                        }));
                        setFormError(null);
                      }}
                      data-testid="notification-form-type"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    >
                      {NOTIFICATION_CHANNEL_TYPE_OPTIONS.map((opt) => (
                        <option key={opt.type} value={opt.type}>
                          {opt.label}
                        </option>
                      ))}
                    </select>
                  </label>
                </div>

                {/* Channel Signature / Protocol Hint */}
                <div className="rounded-lg border border-blue-500/30 bg-blue-500/10 px-3 py-2 text-[11px] leading-relaxed text-blue-800 dark:text-blue-200">
                  {currentTypeMeta.signatureHint}
                </div>

                {/* Target URL / Bot Token */}
                <div className="space-y-1.5">
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      {currentTypeMeta.targetLabel}{" "}
                      {modalMode === "create" && (
                        <span className="text-rose-600 dark:text-rose-400">*</span>
                      )}
                    </span>
                    <input
                      type="text"
                      value={draft.target}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          target: e.target.value,
                        }))
                      }
                      autoComplete="off"
                      placeholder={
                        modalMode === "edit"
                          ? "留空保留原加密地址/Token（填写新值将覆盖）"
                          : currentTypeMeta.targetPlaceholder
                      }
                      data-testid="notification-form-target"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>
                  {modalMode === "edit" && editingChannel?.target_masked && (
                    <div className="overflow-x-auto text-[11px] text-muted-foreground">
                      当前脱敏地址：
                      <code className="font-mono text-foreground">
                        {editingChannel.target_masked}
                      </code>
                    </div>
                  )}
                  <p className="text-[11px] text-muted-foreground">
                    {currentTypeMeta.targetHelp}
                  </p>
                </div>

                {/* Channel-specific extra fields */}
                {currentTypeMeta.requiresChatId && (
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      Telegram Chat ID{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <input
                      type="text"
                      value={draft.chatId}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          chatId: e.target.value,
                        }))
                      }
                      placeholder="例如：-1001234567890 或个人数字 chat_id"
                      data-testid="notification-form-chat-id"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>
                )}

                {currentTypeMeta.supportsGroup && (
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      Bark 分组名称（可选）
                    </span>
                    <input
                      type="text"
                      value={draft.group}
                      onChange={(e) =>
                        setDraft((prev) => ({ ...prev, group: e.target.value }))
                      }
                      placeholder="默认 APIS"
                      data-testid="notification-form-bark-group"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>
                )}

                {currentTypeMeta.supportsSecret && (
                  <div className="space-y-2">
                    <label className="flex flex-col gap-1.5">
                      <span className="text-xs font-medium text-foreground">
                        {currentTypeMeta.secretLabel}
                      </span>
                      <input
                        type="password"
                        value={draft.secret}
                        onChange={(e) =>
                          setDraft((prev) => ({
                            ...prev,
                            secret: e.target.value,
                            clearSecret: e.target.value.trim()
                              ? false
                              : prev.clearSecret,
                          }))
                        }
                        autoComplete="new-password"
                        placeholder={
                          modalMode === "edit" && editingChannel?.has_secret
                            ? "留空保留原加密密钥（填写新值将替换）"
                            : currentTypeMeta.secretPlaceholder
                        }
                        data-testid="notification-form-secret"
                        className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                      />
                    </label>
                    {modalMode === "edit" && editingChannel?.has_secret && (
                      <label className="inline-flex min-h-[44px] cursor-pointer items-center gap-2 text-xs text-muted-foreground md:min-h-0">
                        <input
                          type="checkbox"
                          checked={draft.clearSecret}
                          onChange={(e) =>
                            setDraft((prev) => ({
                              ...prev,
                              clearSecret: e.target.checked,
                              secret: e.target.checked ? "" : prev.secret,
                            }))
                          }
                          className="h-4 w-4 rounded border-input"
                        />
                        <span>清除当前已保存的签名密钥</span>
                      </label>
                    )}
                  </div>
                )}

                {/* Subscribed Events */}
                <fieldset className="space-y-2">
                  <legend className="text-xs font-medium text-foreground">
                    订阅事件 <span className="text-rose-600 dark:text-rose-400">*</span>
                  </legend>
                  <div className="space-y-2">
                    {SUBSCRIBABLE_NOTIFICATION_EVENTS.map((ev) => {
                      const checked = draft.events.includes(ev.value);
                      return (
                        <label
                          key={ev.value}
                          className={cn(
                            "flex cursor-pointer items-start gap-2.5 rounded-lg border p-2.5 transition-colors",
                            checked
                              ? "border-primary/45 bg-primary/5"
                              : "border-border bg-background/60 hover:bg-accent/40"
                          )}
                        >
                          <input
                            type="checkbox"
                            checked={checked}
                            onChange={() => handleToggleEvent(ev.value)}
                            data-testid={`notification-form-event-${ev.value}`}
                            className="mt-0.5 h-4 w-4 shrink-0 rounded border-input"
                          />
                          <div className="min-w-0">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="text-xs font-medium text-foreground">
                                {ev.label}
                              </span>
                              <code className="font-mono text-[10px] text-muted-foreground">
                                {ev.value}
                              </code>
                            </div>
                            <p className="mt-0.5 text-[11px] leading-relaxed text-muted-foreground">
                              {ev.description}
                            </p>
                          </div>
                        </label>
                      );
                    })}
                  </div>
                </fieldset>

                {/* Node Alert Cooldown Window (debounce_sec) */}
                <label className="flex flex-col gap-1.5">
                  <span className="text-xs font-medium text-foreground">
                    单渠道告警冷却（秒，debounce_sec）
                  </span>
                  <input
                    type="number"
                    min={60}
                    max={3600}
                    step={30}
                    value={draft.debounceSec}
                    onChange={(e) =>
                      setDraft((prev) => ({
                        ...prev,
                        debounceSec: Number(e.target.value),
                      }))
                    }
                    data-testid="notification-form-debounce"
                    className="h-11 w-full rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring sm:w-48 md:h-9"
                  />
                  <span className="text-[11px] text-muted-foreground">
                    同一节点触发离线/恢复告警后，在该冷却时间内抑制本渠道重复推送（默认 300 秒，强制范围 60–3600 秒，不可关闭）；区别于上方全局「节点离线告警延迟」（首次离线宽限期）。外部待审批与巡检告警不受此冷却限制。
                  </span>
                </label>

                {/* Collapsible Advanced Private CIDR Allowlist */}
                <div className="rounded-xl border border-border bg-background/60">
                  <button
                    type="button"
                    onClick={() => setAdvancedOpen((v) => !v)}
                    aria-expanded={advancedOpen}
                    data-testid="notification-form-advanced-toggle"
                    className="flex min-h-[44px] w-full items-center justify-between gap-2 px-3.5 py-2.5 text-left text-xs font-medium text-foreground hover:bg-accent/40 md:min-h-0"
                  >
                    <span className="inline-flex items-center gap-2">
                      <ShieldAlert className="h-4 w-4 text-amber-600 dark:text-amber-400" />
                      <span>高级内网安全（允许自定义内网 CIDR 白名单）</span>
                    </span>
                    {advancedOpen ? (
                      <ChevronUp className="h-4 w-4 shrink-0 text-muted-foreground" />
                    ) : (
                      <ChevronDown className="h-4 w-4 shrink-0 text-muted-foreground" />
                    )}
                  </button>

                  {advancedOpen && (
                    <div className="space-y-3 border-t border-border px-3.5 py-3">
                      <div
                        data-testid="notification-cidr-warning"
                        className="flex items-start gap-2 rounded-lg border border-amber-500/45 bg-amber-500/10 px-3 py-2.5 text-[11px] leading-relaxed text-amber-800 dark:text-amber-200"
                      >
                        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
                        <span>
                          <strong>安全提示：</strong>
                          出站投递默认启用严格 SSRF 策略拦截全部私网地址。仅当推送至局域网或 Tailscale 自托管服务（如自托管 Bark / 内网 Webhook）时，才按需放行最小 CIDR 网段；云元数据（IMDS 169.254.169.254）、链路本地段（169.254.0.0/16、fe80::/10）与 3xx 重定向始终<strong>永久硬拦截</strong>，不可通过白名单豁免。
                        </span>
                      </div>

                      <label className="flex flex-col gap-1.5">
                        <span className="text-xs font-medium text-foreground">
                          允许的内网 CIDR（逗号分隔，留空表示仅允许公网目标）
                        </span>
                        <input
                          type="text"
                          value={draft.allowedPrivateCidrs}
                          onChange={(e) =>
                            setDraft((prev) => ({
                              ...prev,
                              allowedPrivateCidrs: e.target.value,
                            }))
                          }
                          placeholder="例如：192.168.1.0/24, 100.64.0.0/10"
                          data-testid="notification-form-cidrs"
                          className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                        />
                      </label>

                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="text-[11px] text-muted-foreground">
                          快捷添加：
                        </span>
                        {NOTIFICATION_CIDR_PRESETS.map((preset) => (
                          <button
                            key={preset.cidr}
                            type="button"
                            onClick={() =>
                              setDraft((prev) => ({
                                ...prev,
                                allowedPrivateCidrs: appendCIDRPreset(
                                  prev.allowedPrivateCidrs,
                                  preset.cidr
                                ),
                              }))
                            }
                            className="inline-flex min-h-[44px] items-center rounded-md border border-border bg-card px-2.5 py-1 font-mono text-[11px] text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-0"
                          >
                            + {preset.label} ({preset.cidr})
                          </button>
                        ))}
                      </div>
                    </div>
                  )}
                </div>
              </div>

              {/* Modal Footer */}
              <div className="flex flex-col-reverse gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:justify-end sm:px-5">
                <Button
                  type="button"
                  variant="outline"
                  disabled={submitting}
                  onClick={() => {
                    setModalMode(null);
                    setEditingChannel(null);
                  }}
                  className="min-h-[44px] md:min-h-[36px]"
                >
                  取消
                </Button>
                <Button
                  type="submit"
                  disabled={submitting}
                  data-testid="notification-modal-submit"
                  className="min-h-[44px] gap-1.5 md:min-h-[36px]"
                >
                  {submitting && <Loader2 className="h-4 w-4 animate-spin" />}
                  <span>
                    {modalMode === "create" ? "创建渠道" : "保存修改"}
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
          aria-labelledby="delete-notification-channel-title"
          data-testid="delete-notification-channel-modal"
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
                  id="delete-notification-channel-title"
                  className="text-sm font-semibold text-foreground"
                >
                  确认删除通知渠道「{deleteTarget.name}」？
                </h3>
                <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
                  删除后将同步清理该渠道的加密凭据与历史投递记录，后续事件将不再向该目标发送推送。此操作不可恢复。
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
                data-testid="confirm-delete-notification-channel"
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
