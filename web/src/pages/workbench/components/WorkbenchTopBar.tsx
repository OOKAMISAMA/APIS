import React, { useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import {
  Activity,
  AlertTriangle,
  Check,
  ChevronDown,
  Cpu,
  Eye,
  GitBranch,
  History,
  PanelRightClose,
  PanelRightOpen,
  Plus,
  Search,
  Server,
  Settings,
  ShieldAlert,
  Tag,
  WifiOff,
  X,
  Zap,
} from "lucide-react";
import type {
  AutoModeLevel,
  ContextBudgetDTO,
  LLMProviderDTO,
  NodeDTO,
  SessionCacheStatsDTO,
  SessionRollupStateDTO,
} from "@/lib/api";
import {
  AUTO_MODE_LEVEL_META,
  DEFAULT_AUTO_MODE_LEVEL,
  getAutoModeLevelMeta,
} from "@/pages/workbench/smartAutoModeHelpers";
import {
  getNodeColorCapsule,
  getNodeStatusMeta,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { PortalPopover } from "@/components/ui/portal-popover";
import {
  getOAuthStatusMeta,
  getProviderBadgeMeta,
} from "@/pages/settings/providerMeta";
import { CacheAffinityBadge } from "@/pages/workbench/components/CacheAffinityBadge";
import { resolveTitleDraftSync } from "@/pages/workbench/sessionTitle";
import type { WorkbenchNode } from "@/pages/workbench/types";

const MAX_SESSION_NODES = 10;
const AUTO_MODE_DURATIONS: Array<15 | 30 | 60> = [15, 30, 60];

function formatCountdown(sec: number): string {
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  return `${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
}

interface WorkbenchTopBarProps {
  sessionId?: string | null;
  sessionTitle: string;
  forkedFromSessionId?: string;
  forkedFromTitle?: string;
  onSelectSession?: (sessionId: string) => void;
  onOpenDiagnostics?: () => void;
  onRenameSession: (title: string) => void;
  allNodes: NodeDTO[];
  boundNodes: WorkbenchNode[];
  openScopeSignal?: number;
  onSetSessionNodeIds: (nodeIds: string[]) => void;
  onRemoveNode: (nodeId: string) => void;
  providers: LLMProviderDTO[];
  selectedProviderId: string | null;
  onSelectProvider: (providerId: string) => void;
  affinityEpoch: number;
  affinityKey: string;
  supportsAffinityRouting: boolean;
  promptFrozen: boolean;
  cacheStats: SessionCacheStatsDTO | null;
  contextBudget: ContextBudgetDTO | null;
  rollupState: SessionRollupStateDTO | null;
  isRunning: boolean;
  rotatingAffinity: boolean;
  onRotateAffinity: () => void;
  compactingSession: boolean;
  canCompact: boolean;
  compactFeedback: { type: "success" | "error"; message: string } | null;
  onCompactSession: () => void;
  isAutoModeActive: boolean;
  isUpdatingAutoMode?: boolean;
  autoModeLevel?: AutoModeLevel;
  autoModeRemainingSec: number;
  onEnableAutoMode: (minutes: 15 | 30 | 60, level: AutoModeLevel) => void;
  onDisableAutoMode: () => void;
  rightPanelOpen: boolean;
  onToggleRightPanel: () => void;
  onOpenMobileSessions: () => void;
  onOpenMobileNodes: () => void;
  onOpenSearch: () => void;
}

export const WorkbenchTopBar: React.FC<WorkbenchTopBarProps> = ({
  sessionId,
  sessionTitle,
  forkedFromSessionId,
  forkedFromTitle,
  onSelectSession,
  onOpenDiagnostics,
  onRenameSession,
  allNodes,
  boundNodes,
  openScopeSignal = 0,
  onSetSessionNodeIds,
  onRemoveNode,
  providers,
  selectedProviderId,
  onSelectProvider,
  affinityEpoch,
  affinityKey,
  supportsAffinityRouting,
  promptFrozen,
  cacheStats,
  contextBudget,
  rollupState,
  isRunning,
  rotatingAffinity,
  onRotateAffinity,
  compactingSession,
  canCompact,
  compactFeedback,
  onCompactSession,
  isAutoModeActive,
  isUpdatingAutoMode = false,
  autoModeLevel = DEFAULT_AUTO_MODE_LEVEL,
  autoModeRemainingSec,
  onEnableAutoMode,
  onDisableAutoMode,
  rightPanelOpen,
  onToggleRightPanel,
  onOpenMobileSessions,
  onOpenMobileNodes,
  onOpenSearch,
}) => {
  const [editingTitle, setEditingTitle] = useState(false);
  const [titleDraft, setTitleDraft] = useState(sessionTitle);
  const editingTitleRef = useRef(editingTitle);
  const titleDraftRef = useRef(titleDraft);
  const prevSessionIdRef = useRef(sessionId);

  editingTitleRef.current = editingTitle;
  titleDraftRef.current = titleDraft;

  const [scopeOpen, setScopeOpen] = useState(false);
  const [nodeSearch, setNodeSearch] = useState("");
  const [activeTagFilter, setActiveTagFilter] = useState<string | null>(null);
  const [draftNodeIds, setDraftNodeIds] = useState<string[]>([]);

  const [autoPopoverOpen, setAutoPopoverOpen] = useState(false);
  const [selectedLevel, setSelectedLevel] = useState<AutoModeLevel>(
    DEFAULT_AUTO_MODE_LEVEL
  );
  const [selectedDuration, setSelectedDuration] = useState<15 | 30 | 60>(15);

  const [modelOpen, setModelOpen] = useState(false);
  const [cacheCloseSignal, setCacheCloseSignal] = useState(0);

  const scopeTriggerRef = useRef<HTMLButtonElement | null>(null);
  const autoTriggerRef = useRef<HTMLButtonElement | null>(null);
  const modelTriggerRef = useRef<HTMLButtonElement | null>(null);
  const boundNodesRef = useRef(boundNodes);
  boundNodesRef.current = boundNodes;

  useEffect(() => {
    if (openScopeSignal <= 0) return;
    setDraftNodeIds(boundNodesRef.current.map((n) => n.nodeId));
    setNodeSearch("");
    setActiveTagFilter(null);
    setScopeOpen(true);
    setAutoPopoverOpen(false);
    setModelOpen(false);
    setCacheCloseSignal((n) => n + 1);
  }, [openScopeSignal]);

  useEffect(() => {
    const sessionChanged = prevSessionIdRef.current !== sessionId;
    prevSessionIdRef.current = sessionId;
    const synced = resolveTitleDraftSync({
      currentDraft: titleDraftRef.current,
      incomingTitle: sessionTitle,
      isEditing: editingTitleRef.current,
      sessionChanged,
    });
    if (synced.nextEditing !== editingTitleRef.current) {
      setEditingTitle(synced.nextEditing);
    }
    if (synced.nextDraft !== titleDraftRef.current) {
      setTitleDraft(synced.nextDraft);
    }
  }, [sessionId, sessionTitle]);

  const openScopePicker = () => {
    setDraftNodeIds(boundNodes.map((n) => n.nodeId));
    setNodeSearch("");
    setActiveTagFilter(null);
    setScopeOpen((prev) => !prev);
    setAutoPopoverOpen(false);
    setModelOpen(false);
    setCacheCloseSignal((n) => n + 1);
  };

  const allTags = useMemo(() => {
    const set = new Set<string>();
    for (const n of allNodes) {
      for (const t of n.tags ?? []) {
        if (t.trim()) set.add(t.trim());
      }
    }
    return Array.from(set).sort();
  }, [allNodes]);

  const filteredNodes = useMemo(() => {
    const q = nodeSearch.trim().toLowerCase();
    return allNodes.filter((n) => {
      if (activeTagFilter && !(n.tags ?? []).includes(activeTagFilter)) {
        return false;
      }
      if (!q) return true;
      return (
        n.name.toLowerCase().includes(q) ||
        (n.internal_ip ?? "").toLowerCase().includes(q) ||
        (n.tags ?? []).some((t) => t.toLowerCase().includes(q))
      );
    });
  }, [allNodes, nodeSearch, activeTagFilter]);

  const toggleDraftNode = (nodeId: string) => {
    setDraftNodeIds((prev) => {
      if (prev.includes(nodeId)) {
        return prev.filter((id) => id !== nodeId);
      }
      if (prev.length >= MAX_SESSION_NODES) {
        return prev;
      }
      return [...prev, nodeId];
    });
  };

  const toggleNodesByTag = (tag: string) => {
    const matching = allNodes
      .filter((n) => (n.tags ?? []).includes(tag))
      .map((n) => n.id);
    if (matching.length === 0) return;

    setDraftNodeIds((prev) => {
      const allSelected = matching.every((id) => prev.includes(id));
      if (allSelected) {
        return prev.filter((id) => !matching.includes(id));
      }
      const next = [...prev];
      for (const id of matching) {
        if (!next.includes(id) && next.length < MAX_SESSION_NODES) {
          next.push(id);
        }
      }
      return next;
    });
  };

  const applyScopeSelection = () => {
    onSetSessionNodeIds(draftNodeIds);
    setScopeOpen(false);
  };

  const activeProvider = useMemo(() => {
    return (
      providers.find((p) => p.id === selectedProviderId) ??
      providers.find((p) => p.is_default) ??
      providers[0] ??
      null
    );
  }, [providers, selectedProviderId]);

  const activeProviderMeta = activeProvider
    ? getProviderBadgeMeta(activeProvider.provider_type)
    : null;
  const activeCodexNeedsAuth = Boolean(
    activeProvider &&
      activeProvider.provider_type === "codex" &&
      (activeProvider.oauth_status === "disconnected" ||
        activeProvider.oauth_status === "expired")
  );

  const commitTitle = () => {
    setEditingTitle(false);
    const trimmed = titleDraft.trim();
    if (trimmed && trimmed !== sessionTitle) {
      onRenameSession(trimmed);
    } else {
      setTitleDraft(sessionTitle);
    }
  };

  return (
    <header
      data-testid="workbench-topbar"
      className="relative z-20 flex min-w-0 max-w-full shrink-0 flex-col gap-2 border-b border-border bg-card/90 px-3 py-2 backdrop-blur lg:flex-row lg:items-center lg:justify-between"
    >
      {/* Row 1 (Mobile) / Left+Title+Capsules (Desktop) */}
      <div className="flex min-w-0 flex-1 flex-col gap-2 lg:flex-row lg:flex-wrap lg:items-center">
        {/* Title Row: Mobile includes History trigger & right-aligned Nodes button */}
        <div className="flex min-w-0 items-center justify-between gap-2 lg:justify-start">
          <div className="flex min-w-0 flex-1 items-center gap-2 lg:flex-initial">
            <button
              type="button"
              onClick={onOpenMobileSessions}
              data-testid="mobile-sessions-trigger"
              aria-label="打开历史会话列表"
              className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg border border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground lg:hidden"
            >
              <History className="h-4 w-4" />
            </button>

            <button
              type="button"
              onClick={onOpenSearch}
              data-testid="mobile-search-trigger"
              aria-label="搜索历史会话"
              className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg border border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground lg:hidden"
            >
              <Search className="h-4 w-4" />
            </button>

            {/* Editable Session Title */}
            <div className="min-w-0 flex-1 lg:max-w-[240px] lg:flex-initial">
              {editingTitle ? (
                <input
                  type="text"
                  value={titleDraft}
                  autoFocus
                  onChange={(e) => setTitleDraft(e.target.value)}
                  onBlur={commitTitle}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") commitTitle();
                    if (e.key === "Escape") {
                      setTitleDraft(sessionTitle);
                      setEditingTitle(false);
                    }
                  }}
                  className="w-full rounded border border-primary bg-background px-2 py-1 text-sm font-semibold text-foreground focus:outline-none"
                />
              ) : (
                <button
                  type="button"
                  onClick={() => {
                    setTitleDraft(sessionTitle);
                    setEditingTitle(true);
                  }}
                  title="点击修改会话标题"
                  data-testid="workbench-session-title"
                  className="block w-full truncate rounded px-1.5 py-0.5 text-left text-sm font-semibold text-foreground hover:bg-accent"
                >
                  {sessionTitle}
                </button>
              )}
            </div>
          </div>

          {/* Mobile Quick Nodes Sheet Trigger (stays neatly on Row 1) */}
          <button
            type="button"
            onClick={onOpenMobileNodes}
            data-testid="mobile-nodes-sheet-trigger"
            aria-label="查看当前会话节点状态与备忘"
            className="inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-foreground hover:bg-accent lg:hidden"
          >
            <Server className="h-3.5 w-3.5 text-emerald-400" />
            <span className="font-mono">{boundNodes.length}</span>
          </button>
        </div>

        {/* Fork Lineage Capsule (Parent Alive Clickable / Parent Deleted Muted) */}
        {(forkedFromSessionId || forkedFromTitle) && (
          <div className="flex min-w-0 items-center">
            {forkedFromSessionId && onSelectSession ? (
              <button
                type="button"
                onClick={() => onSelectSession(forkedFromSessionId)}
                data-testid="topbar-fork-parent-link"
                title={`点击跳转到父会话：${forkedFromTitle || forkedFromSessionId}`}
                className="inline-flex min-h-[44px] max-w-full items-center gap-1.5 rounded-full border border-primary/35 bg-primary/10 px-2.5 py-1 text-xs font-medium text-primary transition-colors hover:bg-primary/20 dark:text-blue-200 md:min-h-[26px] md:max-w-[220px] md:py-0.5 md:text-[11px]"
              >
                <GitBranch className="h-3 w-3 shrink-0" aria-hidden="true" />
                <span className="truncate">
                  分叉自 · {forkedFromTitle || forkedFromSessionId}
                </span>
              </button>
            ) : (
              <span
                data-testid="topbar-fork-parent-deleted"
                title={`分叉自原会话「${forkedFromTitle || "原会话"}」（原会话已删除）`}
                className="inline-flex max-w-full items-center gap-1.5 rounded-full border border-border bg-muted/70 px-2.5 py-1 text-[11px] font-medium text-muted-foreground md:max-w-[240px] md:py-0.5"
              >
                <GitBranch className="h-3 w-3 shrink-0 opacity-70" aria-hidden="true" />
                <span className="truncate">
                  分叉自 · {forkedFromTitle || "原会话"}（原会话已删除）
                </span>
              </span>
            )}
          </div>
        )}

        {/* Bound Node Capsules + Scope Picker (horizontally scrollable single-line on mobile, wraps cleanly on desktop) */}
        <div
          data-testid="workbench-node-capsules"
          className="flex min-w-0 items-center gap-1.5 overflow-x-auto pb-0.5 lg:flex-wrap lg:overflow-visible lg:pb-0"
        >
          {boundNodes.map((node) => {
            const capsule = getNodeColorCapsule(
              node.colorToken,
              node.nodeId,
              node.status
            );
            const isOffline = node.rawStatus === "offline";
            const isRelayLost = node.rawStatus === "relay_lost";
            const tooltip = isRelayLost
              ? `中继节点 ${node.viaRelayNodeName || "上游"} 失联`
              : isOffline
                ? "节点离线"
                : `${node.name} (${node.internalIp || "在线"})`;

            return (
              <span
                key={node.nodeId}
                title={tooltip}
                data-testid={`node-capsule-${node.nodeId}`}
                data-node-status={node.rawStatus}
                className={cn(
                  "inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-full px-2.5 py-1 font-mono text-xs font-medium transition-colors",
                  capsule.pill
                )}
              >
                {isOffline ? (
                  <WifiOff className="h-3 w-3 shrink-0" aria-hidden="true" />
                ) : isRelayLost ? (
                  <AlertTriangle
                    className="h-3 w-3 shrink-0"
                    aria-hidden="true"
                  />
                ) : (
                  <span
                    className={cn(
                      "h-2 w-2 shrink-0 rounded-full",
                      capsule.dot,
                      node.status === "running" && "animate-pulse"
                    )}
                  />
                )}
                <span className="max-w-[110px] truncate">{node.name}</span>
                <button
                  type="button"
                  onClick={() => onRemoveNode(node.nodeId)}
                  aria-label={`从当前会话移除节点 ${node.name}`}
                  data-testid={`remove-node-${node.nodeId}`}
                  className="ml-0.5 inline-flex h-4 w-4 shrink-0 items-center justify-center rounded-full opacity-70 hover:bg-background/40 hover:opacity-100"
                >
                  <X className="h-3 w-3" />
                </button>
              </span>
            );
          })}

          {/* + Add Node Scope Picker Trigger */}
          <div className="relative shrink-0">
            <button
              ref={scopeTriggerRef}
              type="button"
              onClick={openScopePicker}
              aria-expanded={scopeOpen}
              aria-haspopup="dialog"
              data-testid="add-node-scope-btn"
              className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-full border border-dashed border-border bg-background/70 px-2.5 py-1 text-xs font-medium text-muted-foreground transition-colors hover:border-primary/60 hover:text-foreground"
            >
              <Plus className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span>添加节点</span>
            </button>

            <PortalPopover
              open={scopeOpen}
              onOpenChange={setScopeOpen}
              triggerRef={scopeTriggerRef}
              align="start"
              preferredSide="bottom"
              sideOffset={8}
              role="dialog"
              ariaLabel="选择会话节点"
              testId="node-scope-popover"
              className="w-[360px] max-w-[calc(100vw-16px)] max-h-[calc(100dvh-24px)] overflow-y-auto rounded-xl border border-border bg-popover p-3 shadow-2xl"
            >
                <div className="flex items-center justify-between gap-2 pb-2">
                  <div className="text-xs font-semibold text-foreground">
                    节点作用域选择
                  </div>
                  <span className="font-mono text-[11px] text-muted-foreground">
                    已选 {draftNodeIds.length}/{MAX_SESSION_NODES}
                  </span>
                </div>

                {/* Search Input */}
                <div className="relative">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                  <input
                    type="text"
                    value={nodeSearch}
                    onChange={(e) => setNodeSearch(e.target.value)}
                    placeholder="搜索节点名称、IP 或标签..."
                    data-testid="node-scope-search"
                    className="w-full rounded-lg border border-input bg-background py-1.5 pl-8 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                  />
                </div>

                {/* Quick Tag Selector */}
                {allTags.length > 0 && (
                  <div className="mt-2.5">
                    <div className="mb-1 flex items-center gap-1 text-[11px] text-muted-foreground">
                      <Tag className="h-3 w-3" />
                      <span>按标签一键勾选 / 筛选：</span>
                    </div>
                    <div className="flex flex-wrap gap-1.5">
                      {allTags.map((tag) => {
                        const taggedNodes = allNodes.filter((n) =>
                          (n.tags ?? []).includes(tag)
                        );
                        const allChecked =
                          taggedNodes.length > 0 &&
                          taggedNodes.every((n) => draftNodeIds.includes(n.id));
                        return (
                          <button
                            key={tag}
                            type="button"
                            onClick={() => toggleNodesByTag(tag)}
                            onContextMenu={(e) => {
                              e.preventDefault();
                              setActiveTagFilter((prev) =>
                                prev === tag ? null : tag
                              );
                            }}
                            title="点击一键勾选/取消该标签下的节点"
                            className={cn(
                              "inline-flex items-center gap-1 rounded-md border px-2 py-0.5 font-mono text-[11px] transition-colors",
                              allChecked
                                ? "border-primary/60 bg-primary/15 text-primary dark:text-blue-300"
                                : "border-border bg-background text-muted-foreground hover:border-primary/40 hover:text-foreground"
                            )}
                          >
                            <span>#{tag}</span>
                            <span className="opacity-70">
                              ({taggedNodes.length})
                            </span>
                          </button>
                        );
                      })}
                    </div>
                  </div>
                )}

                {/* Node List */}
                <div className="mt-2.5 max-h-56 space-y-1 overflow-y-auto pr-0.5">
                  {filteredNodes.length === 0 ? (
                    <div className="py-6 text-center text-xs text-muted-foreground">
                      没有匹配的节点
                    </div>
                  ) : (
                    filteredNodes.map((node) => {
                      const checked = draftNodeIds.includes(node.id);
                      const disabled =
                        !checked && draftNodeIds.length >= MAX_SESSION_NODES;
                      const statusMeta = getNodeStatusMeta(node.status);
                      return (
                        <button
                          key={node.id}
                          type="button"
                          disabled={disabled}
                          onClick={() => toggleDraftNode(node.id)}
                          data-testid={`scope-option-${node.id}`}
                          className={cn(
                            "flex w-full items-center justify-between gap-2 rounded-lg border px-2.5 py-2 text-left transition-colors",
                            checked
                              ? "border-primary/50 bg-primary/10"
                              : "border-transparent bg-background/60 hover:bg-accent",
                            disabled && "cursor-not-allowed opacity-45"
                          )}
                        >
                          <div className="flex min-w-0 items-center gap-2">
                            <span
                              className={cn(
                                "flex h-4 w-4 shrink-0 items-center justify-center rounded border",
                                checked
                                  ? "border-primary bg-primary text-primary-foreground"
                                  : "border-muted-foreground/40 bg-background"
                              )}
                            >
                              {checked && <Check className="h-3 w-3" />}
                            </span>
                            <div className="min-w-0">
                              <div className="flex items-center gap-1.5">
                                <span className="truncate font-mono text-xs font-semibold text-foreground">
                                  {node.name}
                                </span>
                                {node.connect_mode === "relay" && (
                                  <span className="rounded bg-blue-500/15 px-1.5 py-0.5 text-[10px] text-blue-400">
                                    中继
                                  </span>
                                )}
                              </div>
                              <div className="truncate font-mono text-[11px] text-muted-foreground">
                                {node.internal_ip || node.id}
                              </div>
                            </div>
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
                        </button>
                      );
                    })
                  )}
                </div>

                {/* Footer */}
                <div className="mt-3 flex items-center justify-between gap-2 border-t border-border pt-2.5">
                  <span className="text-[11px] text-muted-foreground">
                    变更将在对话流写入系统分割线
                  </span>
                  <div className="flex items-center gap-1.5">
                    <button
                      type="button"
                      onClick={() => setScopeOpen(false)}
                      className="rounded-md border border-border px-2.5 py-1.5 text-xs text-muted-foreground hover:bg-accent hover:text-foreground"
                    >
                      取消
                    </button>
                    <button
                      type="button"
                      onClick={applyScopeSelection}
                      data-testid="node-scope-apply-btn"
                      className="rounded-md bg-primary px-3 py-1.5 text-xs font-medium text-primary-foreground hover:bg-primary/90"
                    >
                      确认应用
                    </button>
                  </div>
                </div>
            </PortalPopover>
          </div>
        </div>
      </div>

      {/* Right Controls: Diagnostics + Cache Affinity Badge + Model Switcher + Auto Mode Toggle + Right Panel Toggle */}
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 lg:flex-nowrap lg:justify-end">
        {/* Session Diagnostics Drawer Trigger */}
        {onOpenDiagnostics && (
          <button
            type="button"
            disabled={!sessionId}
            onClick={() => {
              setScopeOpen(false);
              setModelOpen(false);
              setAutoPopoverOpen(false);
              setCacheCloseSignal((n) => n + 1);
              onOpenDiagnostics();
            }}
            data-testid="workbench-diagnostics-btn"
            aria-label="打开会话排障诊断抽屉"
            title="查看会话缓存效能、慢命令、Subagent 汇总与分叉谱系"
            className="inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border border-border bg-background px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:border-primary/50 hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50 md:min-h-[36px]"
          >
            <Activity
              className="h-3.5 w-3.5 shrink-0 text-primary"
              aria-hidden="true"
            />
            <span className="whitespace-nowrap">诊断</span>
          </button>
        )}

        {/* Session Cache & Channel Affinity Badge */}
        <CacheAffinityBadge
          affinityEpoch={affinityEpoch}
          affinityKey={affinityKey}
          supportsAffinityRouting={supportsAffinityRouting}
          promptFrozen={promptFrozen}
          cacheStats={cacheStats}
          contextBudget={contextBudget}
          rollupState={rollupState}
          isRunning={isRunning}
          rotatingAffinity={rotatingAffinity}
          onRotateAffinity={onRotateAffinity}
          compactingSession={compactingSession}
          canCompact={canCompact}
          compactFeedback={compactFeedback}
          onCompactSession={onCompactSession}
          externalCloseSignal={cacheCloseSignal}
          onOpenChange={(isOpen) => {
            if (isOpen) {
              setScopeOpen(false);
              setModelOpen(false);
              setAutoPopoverOpen(false);
            }
          }}
        />

        {/* Model Switcher */}
        <div className="relative">
          <button
            ref={modelTriggerRef}
            type="button"
            onClick={() => {
              setModelOpen((prev) => !prev);
              setScopeOpen(false);
              setAutoPopoverOpen(false);
              setCacheCloseSignal((n) => n + 1);
            }}
            aria-expanded={modelOpen}
            aria-haspopup="menu"
            data-testid="model-switcher-btn"
            className={cn(
              "inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border bg-background px-2.5 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[36px]",
              activeCodexNeedsAuth
                ? "border-amber-500/60"
                : "border-border"
            )}
          >
            {activeCodexNeedsAuth ? (
              <AlertTriangle
                className="h-3.5 w-3.5 shrink-0 text-amber-400"
                aria-hidden="true"
              />
            ) : (
              <Cpu className="h-3.5 w-3.5 shrink-0 text-blue-400" aria-hidden="true" />
            )}
            {activeProviderMeta && (
              <span
                className={cn(
                  "hidden rounded px-1.5 py-0.5 text-[10px] font-medium sm:inline-flex",
                  activeProviderMeta.compactBadgeClass
                )}
              >
                {activeProviderMeta.shortName}
              </span>
            )}
            <span className="max-w-[115px] truncate font-mono">
              {activeProvider?.name || "未配置模型"}
            </span>
            {activeProvider?.supports_vision && (
              <Eye
                className="h-3.5 w-3.5 shrink-0 text-emerald-600 dark:text-emerald-400"
                aria-label="支持视觉输入"
                data-testid="active-model-vision-icon"
              />
            )}
            <ChevronDown className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
          </button>

          <PortalPopover
            open={modelOpen}
            onOpenChange={setModelOpen}
            triggerRef={modelTriggerRef}
            align="end"
            preferredSide="bottom"
            sideOffset={6}
            ariaLabel="切换 LLM 模型"
            testId="model-switcher-menu"
            className="w-72 max-w-[calc(100vw-16px)] max-h-[calc(100dvh-24px)] overflow-y-auto rounded-xl border border-border bg-popover p-1.5 shadow-xl"
          >
              {providers.length === 0 ? (
                <div className="space-y-2 px-2.5 py-3 text-xs text-muted-foreground">
                  <p>暂无可用模型，请前往系统设置配置 LLM Provider。</p>
                  <Link
                    to="/settings?tab=llm"
                    onClick={() => setModelOpen(false)}
                    className="inline-flex items-center gap-1 text-blue-400 hover:underline"
                  >
                    <Settings className="h-3.5 w-3.5" />
                    前往系统设置
                  </Link>
                </div>
              ) : (
                <div className="space-y-1">
                  {providers.map((provider) => {
                    const isSelected = activeProvider?.id === provider.id;
                    const pMeta = getProviderBadgeMeta(provider.provider_type);
                    const isCodexAuthIssue =
                      provider.provider_type === "codex" &&
                      (provider.oauth_status === "disconnected" ||
                        provider.oauth_status === "expired");
                    const isCodexExpiring =
                      provider.provider_type === "codex" &&
                      provider.oauth_status === "expiring_soon";
                    const oauthMeta = getOAuthStatusMeta(provider.oauth_status);

                    return (
                      <div
                        key={provider.id}
                        className={cn(
                          "rounded-lg transition-colors",
                          isSelected
                            ? "bg-primary/15"
                            : "hover:bg-accent"
                        )}
                      >
                        <button
                          type="button"
                          onClick={() => {
                            onSelectProvider(provider.id);
                            setModelOpen(false);
                          }}
                          data-testid={`model-option-${provider.id}`}
                          className={cn(
                            "flex w-full items-start justify-between gap-2 rounded-lg px-2.5 py-2 text-left text-xs",
                            isSelected
                              ? "text-primary dark:text-blue-300"
                              : "text-foreground"
                          )}
                        >
                          <div className="min-w-0 flex-1 space-y-1">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span
                                className={cn(
                                  "inline-flex shrink-0 items-center rounded px-1.5 py-0.5 text-[10px] font-medium leading-none",
                                  pMeta.compactBadgeClass
                                )}
                              >
                                {pMeta.shortName}
                              </span>
                              <span className="truncate font-medium">
                                {provider.name}
                              </span>
                            </div>

                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="truncate font-mono text-[10px] text-muted-foreground">
                                {provider.model_id}
                              </span>
                              {provider.supports_vision && (
                                <span
                                  data-testid={`model-option-vision-${provider.id}`}
                                  title="支持视觉图片输入"
                                  className="inline-flex items-center gap-0.5 rounded border border-emerald-500/35 bg-emerald-500/10 px-1 py-0.5 text-[10px] font-medium leading-none text-emerald-700 dark:text-emerald-300"
                                >
                                  <Eye className="h-2.5 w-2.5 shrink-0" />
                                  <span>Vision</span>
                                </span>
                              )}
                              {(isCodexAuthIssue || isCodexExpiring) && (
                                <span
                                  data-testid={`model-option-oauth-warn-${provider.id}`}
                                  className={cn(
                                    "inline-flex items-center gap-1 rounded-full px-1.5 py-0.5 text-[10px] font-medium leading-none",
                                    oauthMeta.badgeClass
                                  )}
                                >
                                  <AlertTriangle className="h-2.5 w-2.5 shrink-0" />
                                  {oauthMeta.shortLabel}
                                </span>
                              )}
                            </div>

                            {isCodexAuthIssue && (
                              <div className="text-[10px] leading-snug text-amber-700 dark:text-amber-300">
                                {provider.oauth_status === "expired"
                                  ? "Codex 授权已过期，请前往设置页刷新或重新授权"
                                  : "Codex 尚未完成 OAuth 授权，请前往设置页授权"}
                              </div>
                            )}
                          </div>
                          {isSelected && (
                            <Check className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                          )}
                        </button>
                      </div>
                    );
                  })}

                  <div className="mt-1 border-t border-border/70 pt-1">
                    <Link
                      to="/settings?tab=llm"
                      onClick={() => setModelOpen(false)}
                      data-testid="model-switcher-settings-link"
                      className="flex items-center justify-between rounded-lg px-2.5 py-1.5 text-[11px] text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                    >
                      <span className="inline-flex items-center gap-1.5">
                        <Settings className="h-3.5 w-3.5" />
                        前往设置页管理 / 授权模型
                      </span>
                      <span className="font-mono text-[10px] text-blue-400">
                        设置 &rarr;
                      </span>
                    </Link>
                  </div>
                </div>
              )}
          </PortalPopover>
        </div>

        {/* Temporary Smart Auto-Mode Button + Dual-Tier Confirmation Popover */}
        <div className="relative">
          {(() => {
            const activeLevelMeta = getAutoModeLevelMeta(autoModeLevel);
            const isOpsActive = activeLevelMeta.level === "smart_ops";
            const selectedLevelMeta = getAutoModeLevelMeta(selectedLevel);
            const isOpsSelected = selectedLevel === "smart_ops";

            return (
              <>
                <button
                  ref={autoTriggerRef}
                  type="button"
                  disabled={isUpdatingAutoMode}
                  onClick={() => {
                    if (isAutoModeActive) {
                      onDisableAutoMode();
                      return;
                    }
                    setSelectedLevel(DEFAULT_AUTO_MODE_LEVEL);
                    setAutoPopoverOpen((prev) => !prev);
                    setScopeOpen(false);
                    setModelOpen(false);
                    setCacheCloseSignal((n) => n + 1);
                  }}
                  aria-expanded={autoPopoverOpen && !isAutoModeActive}
                  aria-haspopup="dialog"
                  data-testid="auto-mode-toggle-btn"
                  data-auto-active={isAutoModeActive ? "true" : "false"}
                  data-auto-updating={isUpdatingAutoMode ? "true" : "false"}
                  data-auto-level={isAutoModeActive ? activeLevelMeta.level : ""}
                  className={cn(
                    "inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs font-semibold transition-colors disabled:cursor-wait disabled:opacity-70 md:min-h-[36px]",
                    isAutoModeActive
                      ? isOpsActive
                        ? "border-orange-500/75 bg-orange-500/15 text-orange-800 hover:bg-orange-500/25 dark:border-rose-500/70 dark:bg-rose-500/20 dark:text-rose-200"
                        : "border-amber-500/75 bg-amber-500/15 text-amber-900 hover:bg-amber-500/25 dark:border-amber-400/70 dark:bg-amber-500/20 dark:text-amber-200"
                      : "border-border bg-background text-muted-foreground hover:border-amber-500/50 hover:text-foreground"
                  )}
                >
                  <Zap
                    className={cn(
                      "h-3.5 w-3.5",
                      isAutoModeActive
                        ? isOpsActive
                          ? "text-orange-600 dark:text-rose-300"
                          : "text-amber-600 dark:text-amber-300"
                        : "text-muted-foreground"
                    )}
                    aria-hidden="true"
                  />
                  <span className="whitespace-nowrap">
                    {isAutoModeActive
                      ? isUpdatingAutoMode
                        ? `${activeLevelMeta.shortLabel}: 关闭中...`
                        : `${activeLevelMeta.shortLabel}: 开 ${formatCountdown(autoModeRemainingSec)}`
                      : isUpdatingAutoMode
                        ? "智能自动: 开启中..."
                        : "智能自动: 关"}
                  </span>
                </button>

                <PortalPopover
                  open={autoPopoverOpen && !isAutoModeActive}
                  onOpenChange={setAutoPopoverOpen}
                  triggerRef={autoTriggerRef}
                  align="end"
                  preferredSide="bottom"
                  sideOffset={8}
                  role="dialog"
                  ariaLabel="开启智能自动模式确认"
                  testId="auto-mode-confirm-popover"
                  className={cn(
                    "w-[390px] max-w-[calc(100vw-16px)] max-h-[calc(100dvh-24px)] overflow-y-auto rounded-xl border bg-popover p-4 shadow-2xl",
                    isOpsSelected
                      ? "border-orange-500/60 dark:border-rose-500/60"
                      : "border-amber-500/55"
                  )}
                >
                  <div className="flex items-start gap-2.5">
                    <div
                      className={cn(
                        "flex h-8 w-8 shrink-0 items-center justify-center rounded-lg",
                        isOpsSelected
                          ? "bg-orange-500/15 text-orange-700 dark:bg-rose-500/15 dark:text-rose-300"
                          : "bg-amber-500/15 text-amber-700 dark:text-amber-300"
                      )}
                    >
                      <ShieldAlert className="h-4 w-4" />
                    </div>
                    <div className="min-w-0">
                      <h3 className="text-sm font-semibold text-foreground">
                        开启智能自动模式
                      </h3>
                      <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
                        仅对当前会话限时生效，
                        <strong className="text-rose-600 dark:text-rose-400">
                          L3 绝对毁灭性红线与隐蔽执行载体始终强制拦截
                        </strong>
                        。
                      </p>
                    </div>
                  </div>

                  {/* Dual-Tier Strategy Cards */}
                  <div className="mt-3.5 space-y-2">
                    <div className="text-[11px] font-medium text-muted-foreground">
                      选择自动放行档位：
                    </div>
                    <div
                      role="radiogroup"
                      aria-label="自动模式档位"
                      className="space-y-2"
                    >
                      {(["smart_readonly", "smart_ops"] as const).map(
                        (tier) => {
                          const meta = AUTO_MODE_LEVEL_META[tier];
                          const active = selectedLevel === tier;
                          const isOps = tier === "smart_ops";
                          return (
                            <button
                              key={tier}
                              type="button"
                              role="radio"
                              aria-checked={active}
                              onClick={() => setSelectedLevel(tier)}
                              data-testid={`auto-level-card-${tier}`}
                              data-selected={active ? "true" : "false"}
                              className={cn(
                                "flex w-full items-start gap-2.5 rounded-lg border p-2.5 text-left transition-colors",
                                active
                                  ? isOps
                                    ? "border-orange-500 bg-orange-500/10 ring-1 ring-orange-500/40 dark:border-rose-500 dark:bg-rose-500/15 dark:ring-rose-500/40"
                                    : "border-amber-500 bg-amber-500/10 ring-1 ring-amber-500/40 dark:border-amber-400 dark:bg-amber-500/15"
                                  : "border-border bg-background hover:border-amber-500/40 hover:bg-accent/60"
                              )}
                            >
                              <span
                                className={cn(
                                  "mt-0.5 flex h-4 w-4 shrink-0 items-center justify-center rounded-full border",
                                  active
                                    ? isOps
                                      ? "border-orange-600 bg-orange-600 text-white dark:border-rose-500 dark:bg-rose-500"
                                      : "border-amber-600 bg-amber-500 text-white dark:border-amber-400"
                                    : "border-muted-foreground/50 bg-background"
                                )}
                              >
                                {active && <Check className="h-2.5 w-2.5" />}
                              </span>
                              <div className="min-w-0 flex-1">
                                <div className="flex flex-wrap items-center gap-1.5">
                                  <span
                                    className={cn(
                                      "text-xs font-semibold",
                                      active
                                        ? isOps
                                          ? "text-orange-800 dark:text-rose-200"
                                          : "text-amber-900 dark:text-amber-200"
                                        : "text-foreground"
                                    )}
                                  >
                                    {meta.label}
                                  </span>
                                  {tier === "smart_readonly" ? (
                                    <span className="rounded bg-amber-500/20 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 dark:text-amber-200">
                                      默认推荐
                                    </span>
                                  ) : (
                                    <span className="rounded bg-orange-500/20 px-1.5 py-0.5 text-[10px] font-medium text-orange-800 dark:bg-rose-500/25 dark:text-rose-200">
                                      含低风险变更
                                    </span>
                                  )}
                                </div>
                                <p className="mt-1 text-[11px] leading-relaxed text-muted-foreground">
                                  {meta.selectorDescription}
                                </p>
                              </div>
                            </button>
                          );
                        }
                      )}
                    </div>

                    {isOpsSelected && selectedLevelMeta.warningText && (
                      <div
                        role="note"
                        data-testid="auto-mode-ops-warning"
                        className="flex items-start gap-2 rounded-lg border border-orange-500/45 bg-orange-500/10 px-2.5 py-2 text-[11px] leading-relaxed text-orange-900 dark:border-rose-500/45 dark:bg-rose-500/15 dark:text-rose-200"
                      >
                        <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-orange-600 dark:text-rose-300" />
                        <span>{selectedLevelMeta.warningText}</span>
                      </div>
                    )}
                  </div>

                  {/* Duration Options: 15 / 30 / 60 min */}
                  <div className="mt-3.5">
                    <div className="mb-1.5 text-[11px] font-medium text-muted-foreground">
                      选择自动放行时长：
                    </div>
                    <div className="grid grid-cols-3 gap-2">
                      {AUTO_MODE_DURATIONS.map((mins) => {
                        const active = selectedDuration === mins;
                        return (
                          <button
                            key={mins}
                            type="button"
                            onClick={() => setSelectedDuration(mins)}
                            data-testid={`auto-duration-${mins}`}
                            aria-pressed={active}
                            className={cn(
                              "min-h-[44px] rounded-lg border font-mono text-xs font-semibold transition-colors md:min-h-[38px]",
                              active
                                ? isOpsSelected
                                  ? "border-orange-500 bg-orange-500/15 text-orange-800 dark:border-rose-500 dark:bg-rose-500/20 dark:text-rose-200"
                                  : "border-amber-500 bg-amber-500/15 text-amber-900 dark:border-amber-400 dark:bg-amber-500/20 dark:text-amber-200"
                                : "border-border bg-background text-muted-foreground hover:border-amber-500/50 hover:text-foreground"
                            )}
                          >
                            {mins} 分钟
                          </button>
                        );
                      })}
                    </div>
                  </div>

                  <div className="mt-4 flex items-center justify-end gap-2 border-t border-border pt-3">
                    <button
                      type="button"
                      onClick={() => setAutoPopoverOpen(false)}
                      data-testid="auto-mode-cancel-btn"
                      className="min-h-[44px] rounded-lg border border-border px-3 text-xs font-medium text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-[38px]"
                    >
                      取消
                    </button>
                    <button
                      type="button"
                      onClick={() => {
                        onEnableAutoMode(selectedDuration, selectedLevel);
                        setAutoPopoverOpen(false);
                      }}
                      data-testid="auto-mode-confirm-btn"
                      className={cn(
                        "min-h-[44px] rounded-lg px-3.5 text-xs font-semibold text-white shadow-sm transition-colors md:min-h-[38px]",
                        isOpsSelected
                          ? "bg-gradient-to-r from-orange-600 to-rose-600 hover:from-orange-500 hover:to-rose-500"
                          : "bg-amber-600 hover:bg-amber-500"
                      )}
                    >
                      确认开启{selectedLevelMeta.label} ({selectedDuration} 分钟)
                    </button>
                  </div>
                </PortalPopover>
              </>
            );
          })()}
        </div>

        {/* Desktop Right Context Panel Collapse Toggle */}
        <button
          type="button"
          onClick={onToggleRightPanel}
          aria-expanded={rightPanelOpen}
          data-testid="toggle-node-context-panel"
          title={rightPanelOpen ? "折叠节点上下文面板" : "展开节点上下文面板"}
          aria-label={
            rightPanelOpen ? "折叠节点上下文面板" : "展开节点上下文面板"
          }
          className="hidden min-h-[36px] min-w-[36px] items-center justify-center rounded-lg border border-border bg-background text-muted-foreground transition-colors hover:bg-accent hover:text-foreground xl:inline-flex"
        >
          {rightPanelOpen ? (
            <PanelRightClose className="h-4 w-4" />
          ) : (
            <PanelRightOpen className="h-4 w-4" />
          )}
        </button>

        {/* Tablet Node Context Bottom Sheet Trigger (lg to xl) */}
        <button
          type="button"
          onClick={onOpenMobileNodes}
          aria-label="查看当前会话节点状态与备忘"
          className="hidden min-h-[36px] items-center gap-1 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-foreground hover:bg-accent lg:inline-flex xl:hidden"
        >
          <Server className="h-3.5 w-3.5 text-emerald-400" />
          <span className="font-mono">{boundNodes.length}</span>
        </button>
      </div>
    </header>
  );
};
