import React, {
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
} from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertCircle,
  Check,
  ChevronDown,
  FileText,
  Filter,
  Globe,
  KeyRound,
  Loader2,
  MoreHorizontal,
  Network,
  Play,
  Plus,
  Radio,
  RefreshCw,
  Search,
  Server,
  Tag,
  Trash2,
  Unlink,
  Wifi,
  WifiOff,
  X,
} from "lucide-react";
import { api, APIError, type ConnectMode, type NodeSummary } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { Button } from "@/components/ui/button";
import { PortalMenu } from "@/components/ui/portal-menu";
import { PortalPopover } from "@/components/ui/portal-popover";
import {
  extractNodeMetrics,
  getDisplayAvailability,
  getEffectiveNodeStatus,
  isRelayNode,
  mergeNodeWithSSE,
  type ExtendedNodeDTO,
  type HeartbeatSample,
} from "@/pages/nodes/nodesApi";
import { NodeMetricsBars } from "@/pages/nodes/components/NodeMetricsBars";
import { AddNodeModal } from "@/pages/nodes/components/AddNodeModal";
import {
  NodeDrawer,
  type NodeDrawerTab,
} from "@/pages/nodes/components/NodeDrawer";
import { ConfirmDialog } from "@/pages/nodes/components/ConfirmDialog";

type StatusFilterKey = "all" | "online" | "offline" | "relay_lost";
type ConnectModeFilter = "all" | ConnectMode;

interface PendingConfirmAction {
  kind: "revoke" | "delete";
  node: ExtendedNodeDTO;
}

const MAX_HEARTBEAT_SAMPLES = 20;

function getContextPreviewLines(nodeContext?: string): string[] {
  if (!nodeContext) return [];
  return nodeContext
    .replace(/\r\n/g, "\n")
    .split("\n")
    .map((line) => line.trim())
    .filter(Boolean)
    .slice(0, 2);
}

function NodeStatusBadge({
  node,
  upstreamRelayName,
}: {
  node: ExtendedNodeDTO;
  upstreamRelayName?: string;
}) {
  const availability = getDisplayAvailability(node);

  return (
    <div className="flex flex-col items-start gap-1">
      {availability === "online" && (
        <span
          className={cn(
            "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-xs font-medium",
            SEMANTIC_STYLES.emerald.badge
          )}
        >
          <span className="h-2 w-2 rounded-full bg-emerald-500" />
          <span>在线</span>
        </span>
      )}

      {availability === "running" && (
        <span
          className={cn(
            "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-xs font-medium",
            SEMANTIC_STYLES.blue.badge
          )}
        >
          <span className="relative flex h-2 w-2">
            <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-blue-400 opacity-75" />
            <span className="relative inline-flex h-2 w-2 rounded-full bg-blue-500" />
          </span>
          <span>执行中</span>
        </span>
      )}

      {availability === "offline" && (
        <span
          className={cn(
            "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-xs font-medium",
            SEMANTIC_STYLES.slate.badge
          )}
        >
          <span className="h-2 w-2 rounded-full bg-slate-400 dark:bg-slate-500" />
          <span>离线</span>
        </span>
      )}

      {availability === "relay_lost" && (
        <div className="space-y-0.5">
          <span
            className={cn(
              "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-xs font-medium",
              SEMANTIC_STYLES.amber.badge
            )}
          >
            <Unlink className="h-3 w-3 shrink-0" />
            <span>
              中继失联 (上游 {upstreamRelayName || node.via_relay_node_id || "未知"}{" "}
              离线)
            </span>
          </span>
        </div>
      )}

      {node.revoked && (
        <span
          className={cn(
            "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
            SEMANTIC_STYLES.rose.badge
          )}
        >
          <KeyRound className="h-2.5 w-2.5" />
          <span>凭证已吊销</span>
        </span>
      )}
    </div>
  );
}

function ConnectModeBadge({
  node,
  upstreamRelayName,
}: {
  node: ExtendedNodeDTO;
  upstreamRelayName?: string;
}) {
  if (node.connect_mode === "relay") {
    return (
      <span className="inline-flex items-center gap-1.5 rounded-md border border-blue-500/30 bg-blue-500/10 px-2 py-0.5 text-xs text-blue-700 dark:text-blue-300">
        <Network className="h-3 w-3 shrink-0" />
        <span className="truncate font-mono">
          经由 {upstreamRelayName || node.via_relay_node_id || "未知"} 中继
        </span>
      </span>
    );
  }
  if (node.connect_mode === "proxy") {
    return (
      <span className="inline-flex items-center gap-1.5 rounded-md border border-border bg-muted/60 px-2 py-0.5 text-xs text-foreground">
        <Globe className="h-3 w-3 shrink-0 text-muted-foreground" />
        <span>代理</span>
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1.5 rounded-md border border-border bg-muted/40 px-2 py-0.5 text-xs text-muted-foreground">
      <Wifi className="h-3 w-3 shrink-0" />
      <span>直连</span>
    </span>
  );
}

function ContextMemoIcon({
  nodeContext,
  onClick,
}: {
  nodeContext?: string;
  onClick: (e: React.MouseEvent) => void;
}) {
  const previewLines = getContextPreviewLines(nodeContext);
  const [open, setOpen] = useState(false);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const tooltipId = useId();

  if (previewLines.length === 0) return null;

  return (
    <div className="relative inline-flex">
      <button
        ref={triggerRef}
        type="button"
        onClick={(e) => {
          setOpen(false);
          onClick(e);
        }}
        onMouseEnter={() => setOpen(true)}
        onMouseLeave={() => setOpen(false)}
        onFocus={() => setOpen(true)}
        onBlur={() => setOpen(false)}
        aria-label="查看节点环境备忘"
        aria-describedby={open ? tooltipId : undefined}
        data-testid="node-context-memo-btn"
        className="inline-flex h-6 w-6 items-center justify-center rounded border border-blue-500/35 bg-blue-500/10 text-blue-600 transition-colors hover:bg-blue-500/20 dark:text-blue-300"
      >
        <FileText className="h-3.5 w-3.5" />
      </button>

      {/* Portal Hover / Focus 2-line preview tooltip (escapes table overflow-x-auto clipping) */}
      <PortalPopover
        id={tooltipId}
        open={open}
        onOpenChange={setOpen}
        triggerRef={triggerRef}
        preferredSide="top"
        align="center"
        sideOffset={8}
        role="tooltip"
        testId="node-context-memo-tooltip"
        interactive={false}
        closeOnOutsideClick={false}
        closeOnEscape
        restoreFocusOnEscape={false}
        className="w-64 rounded-lg border border-border bg-popover p-2.5 text-left shadow-xl"
      >
        <div className="mb-1 text-[10px] font-semibold uppercase tracking-wider text-blue-500">
          Node Context 预览
        </div>
        <div className="space-y-0.5 font-mono text-[11px] leading-snug text-popover-foreground">
          {previewLines.map((line, idx) => (
            <div key={idx} className="truncate">
              {line}
            </div>
          ))}
        </div>
      </PortalPopover>
    </div>
  );
}

function NodeRowActionMenu({
  node,
  open,
  onOpenChange,
  onRequestRevoke,
  onRequestDelete,
}: {
  node: ExtendedNodeDTO;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onRequestRevoke: () => void;
  onRequestDelete: () => void;
}) {
  const triggerRef = useRef<HTMLButtonElement>(null);
  const menuId = useId();

  return (
    <div className="relative" data-node-action-menu="true">
      <Button
        ref={triggerRef}
        type="button"
        size="icon"
        variant="ghost"
        aria-label="更多操作"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? menuId : undefined}
        data-testid={`node-more-btn-${node.id}`}
        onClick={() => onOpenChange(!open)}
        className="h-8 w-8 text-muted-foreground hover:text-foreground"
      >
        <MoreHorizontal className="h-4 w-4" />
      </Button>

      <PortalMenu
        id={menuId}
        open={open}
        onOpenChange={onOpenChange}
        triggerRef={triggerRef}
        align="end"
        preferredSide="bottom"
        ariaLabel={`${node.name} 更多操作`}
        testId={`node-more-menu-${node.id}`}
        className="w-36"
      >
        <button
          type="button"
          role="menuitem"
          tabIndex={-1}
          disabled={node.revoked}
          data-testid={`node-revoke-action-${node.id}`}
          onClick={() => {
            onOpenChange(false);
            onRequestRevoke();
          }}
          className="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-xs text-amber-600 transition-colors hover:bg-amber-500/10 focus-visible:bg-amber-500/10 focus-visible:outline-none disabled:cursor-not-allowed disabled:opacity-45 dark:text-amber-400"
        >
          <KeyRound className="h-3.5 w-3.5 shrink-0" />
          <span>{node.revoked ? "凭证已吊销" : "吊销凭证"}</span>
        </button>
        <button
          type="button"
          role="menuitem"
          tabIndex={-1}
          data-testid={`node-delete-action-${node.id}`}
          onClick={() => {
            onOpenChange(false);
            onRequestDelete();
          }}
          className="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-xs text-rose-600 transition-colors hover:bg-rose-500/10 focus-visible:bg-rose-500/10 focus-visible:outline-none dark:text-rose-400"
        >
          <Trash2 className="h-3.5 w-3.5 shrink-0" />
          <span>删除节点</span>
        </button>
      </PortalMenu>
    </div>
  );
}

export const NodesPage: React.FC = () => {
  const navigate = useNavigate();

  const sseNodesById = useSSEStore((s) => s.nodesById);
  const setNavigationBadges = useSSEStore((s) => s.setNavigationBadges);

  const [rawNodes, setRawNodes] = useState<ExtendedNodeDTO[]>([]);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [bannerNotice, setBannerNotice] = useState<{
    tone: "emerald" | "amber" | "rose";
    text: string;
  } | null>(null);

  // Filters
  const [statusFilter, setStatusFilter] = useState<StatusFilterKey>("all");
  const [searchQuery, setSearchQuery] = useState("");
  const [selectedTags, setSelectedTags] = useState<string[]>([]);
  const [connectModeFilter, setConnectModeFilter] =
    useState<ConnectModeFilter>("all");
  const [tagDropdownOpen, setTagDropdownOpen] = useState(false);

  // Action menus, modals, drawer
  const [openMenuNodeId, setOpenMenuNodeId] = useState<string | null>(null);
  const [addModalOpen, setAddModalOpen] = useState(false);
  const [drawerNodeId, setDrawerNodeId] = useState<string | null>(null);
  const [drawerTab, setDrawerTab] = useState<NodeDrawerTab>("overview");
  const [pendingConfirm, setPendingConfirm] =
    useState<PendingConfirmAction | null>(null);
  const [confirmLoading, setConfirmLoading] = useState(false);
  const [creatingSessionNodeId, setCreatingSessionNodeId] = useState<
    string | null
  >(null);

  // Live heartbeat history samples per node for drawer sparkline
  const [heartbeatHistoryById, setHeartbeatHistoryById] = useState<
    Record<string, HeartbeatSample[]>
  >({});
  const lastRecordedHbRef = useRef<Record<string, string>>({});
  const knownIdsRef = useRef<Set<string>>(new Set());

  const tagDropdownRef = useRef<HTMLDivElement>(null);

  const fetchNodes = useCallback(
    async (options?: { silent?: boolean; signal?: AbortSignal }) => {
      if (!options?.silent) {
        setRefreshing(true);
      }
      setError(null);
      try {
        const res = await api.nodes.list(undefined, options?.signal);
        if (options?.signal?.aborted) return;
        const list = (res.nodes ?? []) as ExtendedNodeDTO[];
        setRawNodes(list);
        knownIdsRef.current = new Set(list.map((n) => n.id));
      } catch (err) {
        if (
          options?.signal?.aborted ||
          (err instanceof DOMException && err.name === "AbortError")
        ) {
          return;
        }
        setError(
          err instanceof APIError ? err.message : "加载节点资产列表失败"
        );
      } finally {
        if (!options?.signal?.aborted) {
          setLoading(false);
          setRefreshing(false);
        }
      }
    },
    []
  );

  useEffect(() => {
    const controller = new AbortController();
    void fetchNodes({ silent: true, signal: controller.signal });
    return () => controller.abort();
  }, [fetchNodes]);

  // Close tag dropdown on outside click / ESC
  useEffect(() => {
    const handleMouseDown = (e: MouseEvent) => {
      if (
        tagDropdownRef.current &&
        !tagDropdownRef.current.contains(e.target as Node)
      ) {
        setTagDropdownOpen(false);
      }
    };
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setTagDropdownOpen(false);
      }
    };
    document.addEventListener("mousedown", handleMouseDown);
    window.addEventListener("keydown", handleKeyDown);
    return () => {
      document.removeEventListener("mousedown", handleMouseDown);
      window.removeEventListener("keydown", handleKeyDown);
    };
  }, []);

  // Auto-refresh if SSE reports a brand-new node ID not yet present in rawNodes
  useEffect(() => {
    if (loading) return;
    const sseIds = Object.keys(sseNodesById);
    const hasUnknown = sseIds.some((id) => !knownIdsRef.current.has(id));
    if (hasUnknown) {
      void fetchNodes({ silent: true });
    }
  }, [sseNodesById, loading, fetchNodes]);

  // Record live SSE heartbeat metrics samples for sparkline
  useEffect(() => {
    const updates: Record<string, HeartbeatSample> = {};
    for (const [nodeId, live] of Object.entries(sseNodesById)) {
      if (!live.metrics) continue;
      const stamp = live.lastHeartbeatAt || live.updatedAt;
      if (!stamp || lastRecordedHbRef.current[nodeId] === stamp) continue;
      const m = extractNodeMetrics(live.metrics);
      if (
        m.cpuPct === undefined &&
        m.memPct === undefined &&
        m.diskPct === undefined
      ) {
        continue;
      }
      lastRecordedHbRef.current[nodeId] = stamp;
      updates[nodeId] = {
        timestamp: Date.parse(stamp) || Date.now(),
        cpuPct: m.cpuPct ?? 0,
        memPct: m.memPct ?? 0,
        diskPct: m.diskPct ?? 0,
      };
    }

    if (Object.keys(updates).length === 0) return;

    setHeartbeatHistoryById((prev) => {
      const next = { ...prev };
      for (const [nodeId, sample] of Object.entries(updates)) {
        const list = prev[nodeId] ?? [];
        next[nodeId] = [...list, sample].slice(-MAX_HEARTBEAT_SAMPLES);
      }
      return next;
    });
  }, [sseNodesById]);

  // Merge REST nodes with real-time SSE updates
  const mergedNodes = useMemo<ExtendedNodeDTO[]>(() => {
    return rawNodes.map((n) => mergeNodeWithSSE(n, sseNodesById[n.id]));
  }, [rawNodes, sseNodesById]);

  const nodesByIdMap = useMemo<Record<string, ExtendedNodeDTO>>(() => {
    const map: Record<string, ExtendedNodeDTO> = {};
    for (const n of mergedNodes) {
      map[n.id] = n;
    }
    return map;
  }, [mergedNodes]);

  // Compute live summary counts from merged nodes
  const summary = useMemo<NodeSummary>(() => {
    const stats: NodeSummary = {
      total: mergedNodes.length,
      online: 0,
      offline: 0,
      relay_lost: 0,
    };
    for (const node of mergedNodes) {
      const st = getEffectiveNodeStatus(node);
      if (st === "online") stats.online += 1;
      else if (st === "relay_lost") stats.relay_lost += 1;
      else stats.offline += 1;
    }
    return stats;
  }, [mergedNodes]);

  // Keep global AppShell navigation badges in sync
  useEffect(() => {
    if (loading) return;
    setNavigationBadges({
      offlineNodesCount: summary.offline,
      relayLostNodesCount: summary.relay_lost,
    });
  }, [loading, summary.offline, summary.relay_lost, setNavigationBadges]);

  // Distinct available tags for multi-select filter
  const allAvailableTags = useMemo(() => {
    const set = new Set<string>();
    for (const n of mergedNodes) {
      for (const tag of n.tags ?? []) {
        if (tag.trim()) set.add(tag.trim());
      }
    }
    return Array.from(set).sort((a, b) => a.localeCompare(b));
  }, [mergedNodes]);

  // Filtered list
  const filteredNodes = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    return mergedNodes.filter((node) => {
      if (statusFilter !== "all") {
        if (getEffectiveNodeStatus(node) !== statusFilter) return false;
      }

      if (connectModeFilter !== "all") {
        if ((node.connect_mode || "direct") !== connectModeFilter) return false;
      }

      if (selectedTags.length > 0) {
        const nodeTags = node.tags ?? [];
        const hasAll = selectedTags.every((t) => nodeTags.includes(t));
        if (!hasAll) return false;
      }

      if (q) {
        const upstreamName = node.via_relay_node_id
          ? nodesByIdMap[node.via_relay_node_id]?.name ?? ""
          : "";
        const haystack = [
          node.name,
          node.id,
          node.internal_ip ?? "",
          node.public_ip ?? "",
          upstreamName,
          ...(node.tags ?? []),
        ]
          .join(" ")
          .toLowerCase();
        if (!haystack.includes(q)) return false;
      }

      return true;
    });
  }, [
    mergedNodes,
    statusFilter,
    connectModeFilter,
    selectedTags,
    searchQuery,
    nodesByIdMap,
  ]);

  const activeDrawerNode = drawerNodeId ? nodesByIdMap[drawerNodeId] ?? null : null;

  const toggleStatusCard = (key: StatusFilterKey) => {
    if (key === "all") {
      setStatusFilter("all");
      return;
    }
    setStatusFilter((prev) => (prev === key ? "all" : key));
  };

  const toggleTagSelection = (tag: string) => {
    setSelectedTags((prev) =>
      prev.includes(tag) ? prev.filter((item) => item !== tag) : [...prev, tag]
    );
  };

  const handleOpenDrawer = (nodeId: string, tab: NodeDrawerTab = "overview") => {
    setDrawerNodeId(nodeId);
    setDrawerTab(tab);
    setOpenMenuNodeId(null);
  };

  const handleStartTroubleshoot = useCallback(
    async (node: ExtendedNodeDTO) => {
      setCreatingSessionNodeId(node.id);
      try {
        const session = await api.sessions.create({
          title: `${node.name} 排障`,
          node_ids: [node.id],
        });
        if (session?.id) {
          navigate(
            `/workbench?session=${encodeURIComponent(session.id)}&node=${encodeURIComponent(node.id)}`
          );
          return;
        }
      } catch {
        // Fallback to workbench with node query param
      } finally {
        setCreatingSessionNodeId(null);
      }
      navigate(`/workbench?node=${encodeURIComponent(node.id)}`);
    },
    [navigate]
  );

  const handleNodeUpdated = useCallback((updated: ExtendedNodeDTO) => {
    setRawNodes((prev) =>
      prev.map((item) =>
        item.id === updated.id ? { ...item, ...updated } : item
      )
    );
  }, []);

  const handleConfirmAction = async () => {
    if (!pendingConfirm) return;
    setConfirmLoading(true);
    setBannerNotice(null);

    const { kind, node } = pendingConfirm;
    try {
      if (kind === "revoke") {
        await api.nodes.revoke(node.id);
        setRawNodes((prev) =>
          prev.map((item) =>
            item.id === node.id
              ? { ...item, revoked: true, status: "offline", connected: false }
              : item
          )
        );
        setBannerNotice({
          tone: "amber",
          text: `节点「${node.name}」的凭证已吊销并强制断开连接。`,
        });
      } else {
        await api.nodes.delete(node.id);
        setRawNodes((prev) => prev.filter((item) => item.id !== node.id));
        if (drawerNodeId === node.id) {
          setDrawerNodeId(null);
        }
        setBannerNotice({
          tone: "emerald",
          text: `节点「${node.name}」已从资产清单删除。`,
        });
      }
      setPendingConfirm(null);
      void fetchNodes({ silent: true });
    } catch (err) {
      setBannerNotice({
        tone: "rose",
        text:
          err instanceof APIError
            ? err.message
            : kind === "revoke"
              ? "吊销节点凭证失败"
              : "删除节点失败",
      });
    } finally {
      setConfirmLoading(false);
    }
  };

  const hasActiveFilters =
    statusFilter !== "all" ||
    connectModeFilter !== "all" ||
    selectedTags.length > 0 ||
    searchQuery.trim() !== "";

  const clearAllFilters = () => {
    setStatusFilter("all");
    setConnectModeFilter("all");
    setSelectedTags([]);
    setSearchQuery("");
  };

  const summaryCards: Array<{
    key: StatusFilterKey;
    label: string;
    value: number;
    icon: React.ComponentType<{ className?: string }>;
    accentClass: string;
    activeRing: string;
  }> = [
    {
      key: "all",
      label: "总节点数",
      value: summary.total,
      icon: Server,
      accentClass: "text-blue-500 dark:text-blue-400",
      activeRing: "border-blue-500/60 bg-blue-500/10 ring-1 ring-blue-500/40",
    },
    {
      key: "online",
      label: "在线",
      value: summary.online,
      icon: Wifi,
      accentClass: "text-emerald-500 dark:text-emerald-400",
      activeRing:
        "border-emerald-500/60 bg-emerald-500/10 ring-1 ring-emerald-500/40",
    },
    {
      key: "offline",
      label: "离线",
      value: summary.offline,
      icon: WifiOff,
      accentClass: "text-slate-500 dark:text-slate-400",
      activeRing:
        "border-slate-500/60 bg-slate-500/10 ring-1 ring-slate-500/40",
    },
    {
      key: "relay_lost",
      label: "中继失联",
      value: summary.relay_lost,
      icon: Unlink,
      accentClass: "text-amber-500 dark:text-amber-400",
      activeRing:
        "border-amber-500/60 bg-amber-500/10 ring-1 ring-amber-500/40",
    },
  ];

  return (
    <section
      data-testid="nodes-page"
      className="mx-auto flex min-h-full w-full max-w-[1440px] flex-col gap-4 overflow-x-hidden p-4 sm:p-6"
    >
      {/* Page Title Row */}
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div className="min-w-0">
          <h1 className="text-lg font-bold tracking-tight text-foreground sm:text-xl">
            节点资产与拓扑状态看板
          </h1>
          <p className="mt-0.5 text-xs text-muted-foreground">
            实时监控被管节点心跳、直连/代理/L4 中继拓扑链路与 Node Context 环境备忘
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={refreshing}
            onClick={() => void fetchNodes()}
            data-testid="nodes-refresh-btn"
            className="min-h-[44px] sm:min-h-[36px]"
          >
            <RefreshCw
              className={cn("h-4 w-4", refreshing && "animate-spin")}
            />
            <span>刷新</span>
          </Button>
          <Button
            type="button"
            size="sm"
            onClick={() => setAddModalOpen(true)}
            data-testid="add-node-btn"
            className="min-h-[44px] flex-1 sm:min-h-[36px] sm:flex-none"
          >
            <Plus className="h-4 w-4" />
            <span>添加节点</span>
          </Button>
        </div>
      </div>

      {/* 4.1 Top 4 Clickable Summary Filter Cards */}
      <div
        className="grid grid-cols-2 gap-3 lg:grid-cols-4"
        role="group"
        aria-label="节点状态快捷筛选"
      >
        {summaryCards.map((card) => {
          const Icon = card.icon;
          const isActive = statusFilter === card.key;
          return (
            <button
              key={card.key}
              type="button"
              onClick={() => toggleStatusCard(card.key)}
              aria-pressed={isActive}
              data-testid={`summary-card-${card.key}`}
              className={cn(
                "flex min-h-[76px] flex-col justify-between rounded-xl border p-3.5 text-left transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                isActive
                  ? card.activeRing
                  : "border-border bg-card/80 hover:border-border/80 hover:bg-accent/40"
              )}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-medium text-muted-foreground">
                  {card.label}
                </span>
                <Icon className={cn("h-4 w-4 shrink-0", card.accentClass)} />
              </div>
              <div className="mt-2 flex items-baseline justify-between gap-2">
                <span className="font-mono text-2xl font-bold text-foreground">
                  {card.value}
                </span>
                {isActive && card.key !== "all" && (
                  <span className="text-[10px] font-medium text-primary">
                    筛选中 · 再次点击重置
                  </span>
                )}
              </div>
            </button>
          );
        })}
      </div>

      {/* Feedback Banner / Error Banner */}
      {bannerNotice && (
        <div
          role="status"
          className={cn(
            "flex items-center justify-between gap-2 rounded-lg border px-3.5 py-2.5 text-xs",
            SEMANTIC_STYLES[bannerNotice.tone].bg,
            SEMANTIC_STYLES[bannerNotice.tone].border,
            SEMANTIC_STYLES[bannerNotice.tone].text
          )}
        >
          <span>{bannerNotice.text}</span>
          <button
            type="button"
            onClick={() => setBannerNotice(null)}
            aria-label="关闭提示"
            className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded hover:bg-background/40"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {error && (
        <div
          role="alert"
          className="flex items-center justify-between gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-600 dark:text-rose-300"
        >
          <div className="flex items-center gap-2">
            <AlertCircle className="h-4 w-4 shrink-0" />
            <span>{error}</span>
          </div>
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => void fetchNodes()}
            className="h-7 text-xs"
          >
            重试
          </Button>
        </div>
      )}

      {/* Toolbar: Search + Multi-Select Tags + Connect Mode Filter */}
      <div className="flex flex-col gap-2.5 rounded-xl border border-border bg-card/80 p-3 md:flex-row md:items-center md:justify-between">
        <div className="flex flex-1 flex-col gap-2 sm:flex-row sm:flex-wrap sm:items-center">
          {/* Keyword Search */}
          <div className="relative min-w-0 flex-1 sm:max-w-xs">
            <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
            <input
              type="search"
              value={searchQuery}
              onChange={(e) => setSearchQuery(e.target.value)}
              data-testid="nodes-search-input"
              placeholder="搜索节点名称 / 内网IP / 出口IP..."
              className="min-h-[44px] w-full rounded-lg border border-input bg-background pl-9 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary sm:min-h-[36px]"
            />
          </div>

          {/* Multi-Select Tag Filter */}
          <div className="relative" ref={tagDropdownRef}>
            <button
              type="button"
              onClick={() => setTagDropdownOpen((prev) => !prev)}
              data-testid="nodes-tag-filter-btn"
              className={cn(
                "inline-flex min-h-[44px] w-full items-center justify-between gap-2 rounded-lg border px-3 text-xs font-medium transition-colors sm:min-h-[36px] sm:w-auto",
                selectedTags.length > 0
                  ? "border-primary/60 bg-primary/10 text-primary"
                  : "border-input bg-background text-foreground hover:bg-accent"
              )}
            >
              <span className="inline-flex items-center gap-1.5">
                <Tag className="h-3.5 w-3.5" />
                <span>
                  标签筛选
                  {selectedTags.length > 0 ? ` (${selectedTags.length})` : ""}
                </span>
              </span>
              <ChevronDown className="h-3.5 w-3.5 text-muted-foreground" />
            </button>

            {tagDropdownOpen && (
              <div
                data-testid="nodes-tag-filter-menu"
                className="absolute left-0 z-30 mt-1.5 w-60 rounded-xl border border-border bg-popover p-2 shadow-xl"
              >
                <div className="mb-1.5 flex items-center justify-between px-1.5">
                  <span className="text-[11px] font-semibold text-muted-foreground">
                    多选标签（AND 匹配）
                  </span>
                  {selectedTags.length > 0 && (
                    <button
                      type="button"
                      onClick={() => setSelectedTags([])}
                      className="text-[11px] text-primary hover:underline"
                    >
                      清空
                    </button>
                  )}
                </div>
                {allAvailableTags.length === 0 ? (
                  <div className="px-2 py-3 text-center text-xs text-muted-foreground">
                    暂无可用标签
                  </div>
                ) : (
                  <div className="max-h-52 space-y-0.5 overflow-y-auto">
                    {allAvailableTags.map((tag) => {
                      const checked = selectedTags.includes(tag);
                      return (
                        <button
                          key={tag}
                          type="button"
                          onClick={() => toggleTagSelection(tag)}
                          className={cn(
                            "flex min-h-[36px] w-full items-center justify-between rounded-md px-2 py-1 text-left font-mono text-xs transition-colors",
                            checked
                              ? "bg-primary/15 text-primary"
                              : "text-foreground hover:bg-accent"
                          )}
                        >
                          <span className="truncate">#{tag}</span>
                          {checked && <Check className="h-3.5 w-3.5 shrink-0" />}
                        </button>
                      );
                    })}
                  </div>
                )}
              </div>
            )}
          </div>

          {/* Connect Mode Filter */}
          <div className="flex items-center gap-1.5">
            <Filter className="hidden h-3.5 w-3.5 text-muted-foreground sm:block" />
            <select
              aria-label="按接入方式筛选"
              data-testid="nodes-connect-mode-filter"
              value={connectModeFilter}
              onChange={(e) =>
                setConnectModeFilter(e.target.value as ConnectModeFilter)
              }
              className="min-h-[44px] w-full rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:border-primary focus:outline-none sm:min-h-[36px] sm:w-auto"
            >
              <option value="all">接入方式：全部</option>
              <option value="direct">直连</option>
              <option value="proxy">标准代理</option>
              <option value="relay">中继接入</option>
            </select>
          </div>
        </div>

        {/* Active Filter Summary / Clear */}
        <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground md:justify-end">
          <span className="font-mono">
            显示 {filteredNodes.length} / {mergedNodes.length} 台
          </span>
          {hasActiveFilters && (
            <button
              type="button"
              onClick={clearAllFilters}
              className="text-xs font-medium text-primary hover:underline"
            >
              重置筛选
            </button>
          )}
        </div>
      </div>

      {/* Selected Tags Quick Pills */}
      {selectedTags.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5">
          {selectedTags.map((tag) => (
            <button
              key={tag}
              type="button"
              onClick={() => toggleTagSelection(tag)}
              className="inline-flex items-center gap-1 rounded-full border border-primary/40 bg-primary/10 px-2.5 py-1 font-mono text-[11px] text-primary hover:bg-primary/20"
            >
              <span>#{tag}</span>
              <X className="h-3 w-3" />
            </button>
          ))}
        </div>
      )}

      {/* Main List Container */}
      {loading ? (
        <div className="flex flex-1 flex-col items-center justify-center gap-2 rounded-xl border border-border bg-card/60 py-16 text-xs text-muted-foreground">
          <Loader2 className="h-6 w-6 animate-spin text-primary" />
          <span>正在加载节点资产与实时心跳...</span>
        </div>
      ) : filteredNodes.length === 0 ? (
        <div className="flex flex-col items-center justify-center rounded-xl border border-dashed border-border bg-card/40 px-4 py-16 text-center">
          <Server className="h-8 w-8 text-muted-foreground/50" />
          <h3 className="mt-3 text-sm font-semibold text-foreground">
            {mergedNodes.length === 0
              ? "尚未纳管任何服务器节点"
              : "没有符合当前筛选条件的节点"}
          </h3>
          <p className="mt-1 max-w-md text-xs text-muted-foreground">
            {mergedNodes.length === 0
              ? "点击右上角「+ 添加节点」，支持 15 分钟一次性在线安装脚本，或为隔离内网/数据库生成离线配置与 L4 中继接入。"
              : "尝试调整搜索关键词、清空标签筛选或切换状态卡片。"}
          </p>
          <div className="mt-4 flex flex-wrap justify-center gap-2">
            {hasActiveFilters ? (
              <Button
                type="button"
                variant="outline"
                onClick={clearAllFilters}
                className="min-h-[44px] sm:min-h-[36px]"
              >
                清除全部筛选条件
              </Button>
            ) : (
              <Button
                type="button"
                onClick={() => setAddModalOpen(true)}
                className="min-h-[44px] sm:min-h-[36px]"
              >
                <Plus className="h-4 w-4" />
                <span>添加第一个节点</span>
              </Button>
            )}
          </div>
        </div>
      ) : (
        <>
          {/* Desktop Table (>= 768px) */}
          <div className="hidden overflow-x-auto rounded-xl border border-border bg-card/80 md:block">
            <table className="w-full border-collapse text-left text-xs">
              <thead>
                <tr className="border-b border-border bg-muted/40 text-[11px] font-semibold text-muted-foreground">
                  <th className="px-4 py-3">节点名称 & IP</th>
                  <th className="px-3 py-3">在线状态</th>
                  <th className="px-3 py-3">接入方式</th>
                  <th className="px-3 py-3">实时资源（心跳）</th>
                  <th className="px-3 py-3">标签 & 备忘</th>
                  <th className="px-4 py-3 text-right">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/70">
                {filteredNodes.map((node) => {
                  const relayMode = isRelayNode(node);
                  const upstreamRelay = node.via_relay_node_id
                    ? nodesByIdMap[node.via_relay_node_id]
                    : undefined;
                  const metrics = extractNodeMetrics(node.metrics);
                  const isBusySession = creatingSessionNodeId === node.id;

                  return (
                    <tr
                      key={node.id}
                      data-testid={`node-row-${node.id}`}
                      onClick={() => handleOpenDrawer(node.id, "overview")}
                      className="cursor-pointer transition-colors hover:bg-accent/40"
                    >
                      {/* Col 1: Name & IP + Relay Badge */}
                      <td className="px-4 py-3 align-top">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span className="font-mono text-sm font-semibold text-foreground">
                            {node.name}
                          </span>
                          {relayMode && (
                            <span
                              className={cn(
                                "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
                                SEMANTIC_STYLES.blue.badge
                              )}
                            >
                              <Radio className="h-2.5 w-2.5" />
                              <span>
                                中继节点 (承载 {node.downstream_count ?? 0} 台)
                              </span>
                            </span>
                          )}
                        </div>
                        <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] text-muted-foreground">
                          <span>内网 {node.internal_ip || "--"}</span>
                          {node.public_ip && (
                            <>
                              <span>·</span>
                              <span>出口 {node.public_ip}</span>
                            </>
                          )}
                        </div>
                      </td>

                      {/* Col 2: Online Status */}
                      <td className="px-3 py-3 align-top">
                        <NodeStatusBadge
                          node={node}
                          upstreamRelayName={upstreamRelay?.name}
                        />
                      </td>

                      {/* Col 3: Connect Mode */}
                      <td className="px-3 py-3 align-top">
                        <ConnectModeBadge
                          node={node}
                          upstreamRelayName={upstreamRelay?.name}
                        />
                      </td>

                      {/* Col 4: Real-time Metrics */}
                      <td className="px-3 py-3 align-top">
                        <NodeMetricsBars
                          metrics={metrics}
                          lastHeartbeatAt={node.last_heartbeat_at}
                          compact
                        />
                      </td>

                      {/* Col 5: Tags & Context Memo */}
                      <td className="px-3 py-3 align-top">
                        <div className="flex max-w-[220px] flex-wrap items-center gap-1.5">
                          <ContextMemoIcon
                            nodeContext={node.node_context}
                            onClick={(e) => {
                              e.stopPropagation();
                              handleOpenDrawer(node.id, "context");
                            }}
                          />
                          {(node.tags ?? []).slice(0, 4).map((tag) => (
                            <span
                              key={tag}
                              className="rounded border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[10px] text-foreground"
                            >
                              #{tag}
                            </span>
                          ))}
                          {(node.tags ?? []).length > 4 && (
                            <span className="font-mono text-[10px] text-muted-foreground">
                              +{node.tags.length - 4}
                            </span>
                          )}
                          {(node.tags ?? []).length === 0 &&
                            !node.node_context?.trim() && (
                              <span className="text-[11px] text-muted-foreground/70">
                                --
                              </span>
                            )}
                        </div>
                      </td>

                      {/* Col 6: Actions */}
                      <td
                        className="px-4 py-3 text-right align-top"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <div className="inline-flex items-center justify-end gap-1.5">
                          <Button
                            type="button"
                            size="sm"
                            disabled={isBusySession}
                            onClick={() => void handleStartTroubleshoot(node)}
                            data-testid={`node-troubleshoot-btn-${node.id}`}
                            className="h-8 px-2.5 text-xs"
                          >
                            {isBusySession ? (
                              <Loader2 className="h-3.5 w-3.5 animate-spin" />
                            ) : (
                              <Play className="h-3.5 w-3.5" />
                            )}
                            <span>发起排障</span>
                          </Button>

                          <Button
                            type="button"
                            size="sm"
                            variant="outline"
                            onClick={() => handleOpenDrawer(node.id, "context")}
                            data-testid={`node-detail-btn-${node.id}`}
                            className="h-8 px-2.5 text-xs"
                          >
                            详情/备忘
                          </Button>

                          {/* More Menu (Portal-mounted to document.body with viewport boundary flip) */}
                          <NodeRowActionMenu
                            node={node}
                            open={openMenuNodeId === node.id}
                            onOpenChange={(nextOpen) =>
                              setOpenMenuNodeId(nextOpen ? node.id : null)
                            }
                            onRequestRevoke={() =>
                              setPendingConfirm({ kind: "revoke", node })
                            }
                            onRequestDelete={() =>
                              setPendingConfirm({ kind: "delete", node })
                            }
                          />
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>

          {/* Mobile Stacked Card Layout (< 768px) */}
          <div className="space-y-3 md:hidden">
            {filteredNodes.map((node) => {
              const relayMode = isRelayNode(node);
              const upstreamRelay = node.via_relay_node_id
                ? nodesByIdMap[node.via_relay_node_id]
                : undefined;
              const metrics = extractNodeMetrics(node.metrics);
              const isBusySession = creatingSessionNodeId === node.id;
              const previewLines = getContextPreviewLines(node.node_context);

              return (
                <article
                  key={node.id}
                  data-testid={`node-card-${node.id}`}
                  className="rounded-xl border border-border bg-card/90 p-3.5 shadow-sm"
                >
                  {/* Card Top: Name + Status */}
                  <div
                    role="button"
                    tabIndex={0}
                    onClick={() => handleOpenDrawer(node.id, "overview")}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" || e.key === " ") {
                        e.preventDefault();
                        handleOpenDrawer(node.id, "overview");
                      }
                    }}
                    className="space-y-2.5"
                  >
                    <div className="flex items-start justify-between gap-2">
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <h3 className="truncate font-mono text-sm font-bold text-foreground">
                            {node.name}
                          </h3>
                          {relayMode && (
                            <span
                              className={cn(
                                "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10px] font-medium",
                                SEMANTIC_STYLES.blue.badge
                              )}
                            >
                              <Radio className="h-2.5 w-2.5" />
                              <span>
                                中继节点 (承载 {node.downstream_count ?? 0} 台)
                              </span>
                            </span>
                          )}
                        </div>
                        <div className="mt-1 font-mono text-[11px] text-muted-foreground">
                          内网 {node.internal_ip || "--"}
                          {node.public_ip ? ` · 出口 ${node.public_ip}` : ""}
                        </div>
                      </div>
                    </div>

                    <div className="flex flex-wrap items-center gap-2">
                      <NodeStatusBadge
                        node={node}
                        upstreamRelayName={upstreamRelay?.name}
                      />
                      <ConnectModeBadge
                        node={node}
                        upstreamRelayName={upstreamRelay?.name}
                      />
                    </div>

                    {/* Metrics */}
                    <div className="rounded-lg border border-border/70 bg-background/60 p-2.5">
                      <NodeMetricsBars
                        metrics={metrics}
                        lastHeartbeatAt={node.last_heartbeat_at}
                        compact={false}
                      />
                    </div>

                    {/* Tags & Context preview */}
                    {((node.tags ?? []).length > 0 ||
                      previewLines.length > 0) && (
                      <div className="space-y-1.5">
                        {(node.tags ?? []).length > 0 && (
                          <div className="flex flex-wrap gap-1">
                            {node.tags.map((tag) => (
                              <span
                                key={tag}
                                className="rounded border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[10px] text-foreground"
                              >
                                #{tag}
                              </span>
                            ))}
                          </div>
                        )}
                        {previewLines.length > 0 && (
                          <div className="flex items-start gap-1.5 rounded-md border border-blue-500/25 bg-blue-500/5 px-2 py-1.5 text-[11px] text-muted-foreground">
                            <FileText className="mt-0.5 h-3.5 w-3.5 shrink-0 text-blue-500" />
                            <div className="min-w-0 flex-1 font-mono">
                              {previewLines.map((line, idx) => (
                                <div key={idx} className="truncate">
                                  {line}
                                </div>
                              ))}
                            </div>
                          </div>
                        )}
                      </div>
                    )}
                  </div>

                  {/* Mobile Actions (all >= 44px height) */}
                  <div className="mt-3 grid grid-cols-2 gap-2 border-t border-border/70 pt-3">
                    <Button
                      type="button"
                      disabled={isBusySession}
                      onClick={() => void handleStartTroubleshoot(node)}
                      className="min-h-[44px] w-full text-xs"
                    >
                      {isBusySession ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : (
                        <Play className="h-4 w-4" />
                      )}
                      <span>发起排障</span>
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      onClick={() => handleOpenDrawer(node.id, "context")}
                      className="min-h-[44px] w-full text-xs"
                    >
                      <FileText className="h-4 w-4" />
                      <span>详情/备忘</span>
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      disabled={node.revoked}
                      onClick={() =>
                        setPendingConfirm({ kind: "revoke", node })
                      }
                      className="min-h-[44px] w-full border-amber-500/35 text-xs text-amber-600 hover:bg-amber-500/10 dark:text-amber-300"
                    >
                      <KeyRound className="h-4 w-4" />
                      <span>{node.revoked ? "凭证已吊销" : "吊销凭证"}</span>
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      onClick={() =>
                        setPendingConfirm({ kind: "delete", node })
                      }
                      className="min-h-[44px] w-full border-rose-500/35 text-xs text-rose-600 hover:bg-rose-500/10 dark:text-rose-300"
                    >
                      <Trash2 className="h-4 w-4" />
                      <span>删除节点</span>
                    </Button>
                  </div>
                </article>
              );
            })}
          </div>
        </>
      )}

      {/* 4.2 Dual-Tab Add Node Modal */}
      <AddNodeModal
        open={addModalOpen}
        existingNodes={mergedNodes}
        onClose={() => setAddModalOpen(false)}
        onNodesChanged={() => void fetchNodes({ silent: true })}
        onOpenNodeContext={(node) => {
          setRawNodes((prev) =>
            prev.some((n) => n.id === node.id) ? prev : [node, ...prev]
          );
          handleOpenDrawer(node.id, "context");
        }}
        onStartTroubleshoot={(node) => void handleStartTroubleshoot(node)}
      />

      {/* 4.3 Node Detail Slide-Over Drawer */}
      <NodeDrawer
        node={activeDrawerNode}
        initialTab={drawerTab}
        allNodesById={nodesByIdMap}
        heartbeatHistory={
          activeDrawerNode ? heartbeatHistoryById[activeDrawerNode.id] ?? [] : []
        }
        onClose={() => setDrawerNodeId(null)}
        onSelectNode={(targetId, tab) =>
          handleOpenDrawer(targetId, tab ?? "overview")
        }
        onNodeUpdated={handleNodeUpdated}
        onRequestRevoke={(target) =>
          setPendingConfirm({ kind: "revoke", node: target })
        }
        onStartTroubleshoot={(target) => void handleStartTroubleshoot(target)}
      />

      {/* Confirm Dialog for Revoke / Delete */}
      <ConfirmDialog
        open={Boolean(pendingConfirm)}
        title={
          pendingConfirm?.kind === "revoke"
            ? `确认吊销节点「${pendingConfirm.node.name}」的凭证？`
            : `确认永久删除节点「${pendingConfirm?.node.name ?? ""}」？`
        }
        description={
          pendingConfirm?.kind === "revoke"
            ? "吊销凭证将立即踢下线该节点并使旧 Node Secret 永久失效。若该节点为中继节点，其下游挂载节点也将触发中继失联告警。"
            : "删除节点将强制断开其活跃连接，并从当前资产清单中移除该节点记录（历史审计日志仍保留）。此操作不可撤销。"
        }
        confirmLabel={
          pendingConfirm?.kind === "revoke" ? "确认吊销凭证" : "确认删除节点"
        }
        tone={pendingConfirm?.kind === "revoke" ? "amber" : "rose"}
        loading={confirmLoading}
        onConfirm={() => void handleConfirmAction()}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
};

export default NodesPage;
