import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  Clock,
  GitBranch,
  Loader2,
  MessageSquare,
  Pencil,
  Plus,
  RotateCcw,
  Search,
  SlidersHorizontal,
  Sparkles,
  Trash2,
  X,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import type { NodeDTO } from "@/lib/api";
import { cn } from "@/lib/utils";
import { SESSION_LIST_DEFAULT_WIDTH } from "@/pages/workbench/sessionSidebarWidth";
import type {
  SessionListFilterState,
  SessionTimePreset,
  WorkbenchSessionItem,
} from "@/pages/workbench/types";

interface SessionSidebarProps {
  sessions: WorkbenchSessionItem[];
  totalCount: number;
  hasMore: boolean;
  loadingList: boolean;
  loadingMore: boolean;
  filters: SessionListFilterState;
  activeFilterCount: number;
  allNodes: NodeDTO[];
  activeSessionId: string | null;
  onSelect: (id: string) => void;
  onCreate: () => void;
  onDelete: (id: string) => void;
  onRename?: (id: string, title: string) => void;
  onAutoTitle?: (id: string) => void;
  autoTitlingSessionIds?: ReadonlySet<string>;
  onUpdateFilters: (patch: Partial<SessionListFilterState>) => void;
  onResetFilters: () => void;
  onLoadMore: () => void;
  onOpenSearch: (initialQuery?: string) => void;
  mobileOpen: boolean;
  onCloseMobile: () => void;
  desktopWidth?: number;
}

interface SessionGroup {
  label: string;
  items: WorkbenchSessionItem[];
}

const TIME_PRESET_OPTIONS: Array<{ value: SessionTimePreset; label: string }> =
  [
    { value: "all", label: "全部" },
    { value: "today", label: "今天" },
    { value: "7d", label: "近 7 天" },
    { value: "30d", label: "近 30 天" },
    { value: "custom", label: "自定义" },
  ];

function groupSessionsByDate(sessions: WorkbenchSessionItem[]): SessionGroup[] {
  const now = new Date();
  const startOfToday = new Date(
    now.getFullYear(),
    now.getMonth(),
    now.getDate()
  ).getTime();
  const sevenDaysAgo = startOfToday - 6 * 24 * 60 * 60 * 1000;

  const today: WorkbenchSessionItem[] = [];
  const last7Days: WorkbenchSessionItem[] = [];
  const earlier: WorkbenchSessionItem[] = [];

  for (const s of sessions) {
    const ts = Date.parse(s.updatedAt || s.createdAt);
    if (Number.isNaN(ts) || ts >= startOfToday) {
      today.push(s);
    } else if (ts >= sevenDaysAgo) {
      last7Days.push(s);
    } else {
      earlier.push(s);
    }
  }

  const groups: SessionGroup[] = [];
  if (today.length > 0) groups.push({ label: "今天", items: today });
  if (last7Days.length > 0) groups.push({ label: "近 7 天", items: last7Days });
  if (earlier.length > 0) groups.push({ label: "更早", items: earlier });
  return groups;
}

function SidebarContent({
  sessions,
  totalCount,
  hasMore,
  loadingList,
  loadingMore,
  filters,
  activeFilterCount,
  allNodes,
  activeSessionId,
  onSelect,
  onCreate,
  onDelete,
  onRename,
  onAutoTitle,
  autoTitlingSessionIds,
  onUpdateFilters,
  onResetFilters,
  onLoadMore,
  onOpenSearch,
  onAfterSelect,
}: {
  sessions: WorkbenchSessionItem[];
  totalCount: number;
  hasMore: boolean;
  loadingList: boolean;
  loadingMore: boolean;
  filters: SessionListFilterState;
  activeFilterCount: number;
  allNodes: NodeDTO[];
  activeSessionId: string | null;
  onSelect: (id: string) => void;
  onCreate: () => void;
  onDelete: (id: string) => void;
  onRename?: (id: string, title: string) => void;
  onAutoTitle?: (id: string) => void;
  autoTitlingSessionIds?: ReadonlySet<string>;
  onUpdateFilters: (patch: Partial<SessionListFilterState>) => void;
  onResetFilters: () => void;
  onLoadMore: () => void;
  onOpenSearch: (initialQuery?: string) => void;
  onAfterSelect?: () => void;
}) {
  const groups = useMemo(() => groupSessionsByDate(sessions), [sessions]);
  const [editingSessionId, setEditingSessionId] = useState<string | null>(null);
  const [editingDraft, setEditingDraft] = useState("");
  const cancellingEditRef = useRef(false);

  const [filterPanelOpen, setFilterPanelOpen] = useState(false);
  const [titleDraft, setTitleDraft] = useState(filters.q);
  const titleDebounceRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const isComposingRef = useRef(false);

  const isMac = useMemo(
    () =>
      typeof navigator !== "undefined" &&
      /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent),
    []
  );

  // Sync external filter resets back into titleDraft
  useEffect(() => {
    setTitleDraft(filters.q);
  }, [filters.q]);

  useEffect(() => {
    return () => {
      if (titleDebounceRef.current) {
        clearTimeout(titleDebounceRef.current);
      }
    };
  }, []);

  const scheduleTitleFilter = (val: string) => {
    if (titleDebounceRef.current) {
      clearTimeout(titleDebounceRef.current);
    }
    titleDebounceRef.current = setTimeout(() => {
      titleDebounceRef.current = null;
      onUpdateFilters({ q: val });
    }, 220);
  };

  // If the session currently being inline-renamed is deleted or starts AI auto-titling,
  // exit edit mode cleanly.
  useEffect(() => {
    if (
      editingSessionId &&
      (!sessions.some((s) => s.id === editingSessionId) ||
        autoTitlingSessionIds?.has(editingSessionId))
    ) {
      setEditingSessionId(null);
      setEditingDraft("");
    }
  }, [editingSessionId, sessions, autoTitlingSessionIds]);

  const startInlineRename = (session: WorkbenchSessionItem) => {
    if (!onRename || autoTitlingSessionIds?.has(session.id)) return;
    cancellingEditRef.current = false;
    setEditingSessionId(session.id);
    setEditingDraft(session.title);
  };

  const cancelInlineRename = () => {
    cancellingEditRef.current = true;
    setEditingSessionId(null);
    setEditingDraft("");
  };

  const commitInlineRename = (session: WorkbenchSessionItem) => {
    if (cancellingEditRef.current) {
      cancellingEditRef.current = false;
      return;
    }
    const trimmed = editingDraft.trim();
    setEditingSessionId(null);
    setEditingDraft("");
    if (trimmed && trimmed !== session.title) {
      onRename?.(session.id, trimmed);
    }
  };

  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden">
      {/* Header: New Session + Search Trigger + Filter Toggle */}
      <div className="shrink-0 space-y-2 border-b border-border p-3">
        <Button
          type="button"
          onClick={() => {
            onCreate();
            onAfterSelect?.();
          }}
          data-testid="workbench-new-session-btn"
          className="min-h-[44px] w-full justify-center gap-2 font-medium md:min-h-[38px]"
        >
          <Plus className="h-4 w-4" aria-hidden="true" />
          <span>新建排障会话</span>
        </Button>

        <div className="flex items-center gap-1.5">
          <button
            type="button"
            onClick={() => {
              onAfterSelect?.();
              onOpenSearch(titleDraft.trim() || undefined);
            }}
            data-testid="sidebar-open-search-btn"
            aria-label="打开全局历史会话搜索"
            className="flex min-h-[44px] min-w-0 flex-1 items-center justify-between gap-1.5 rounded-lg border border-input bg-background px-2.5 text-xs text-muted-foreground transition-colors hover:border-primary/50 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[34px]"
          >
            <span className="flex min-w-0 items-center gap-1.5">
              <Search className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
              <span className="truncate">全文搜索…</span>
            </span>
            <kbd className="hidden shrink-0 rounded border border-border bg-muted px-1 py-0.5 font-mono text-[10px] leading-none text-muted-foreground lg:inline-block">
              {isMac ? "⌘K" : "Ctrl K"}
            </kbd>
          </button>

          <button
            type="button"
            onClick={() => setFilterPanelOpen((prev) => !prev)}
            aria-expanded={filterPanelOpen}
            aria-label="展开或收起会话筛选"
            data-testid="sidebar-filter-toggle-btn"
            className={cn(
              "relative inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg border transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[34px] md:min-w-[34px]",
              filterPanelOpen || activeFilterCount > 0
                ? "border-primary/60 bg-primary/10 text-primary dark:text-blue-200"
                : "border-input bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
            )}
          >
            <SlidersHorizontal className="h-3.5 w-3.5" aria-hidden="true" />
            {activeFilterCount > 0 && (
              <span
                data-testid="sidebar-filter-badge"
                className="absolute -right-1 -top-1 flex h-4 min-w-[16px] items-center justify-center rounded-full bg-primary px-1 font-mono text-[10px] font-semibold leading-none text-primary-foreground"
              >
                {activeFilterCount}
              </span>
            )}
          </button>
        </div>

        {/* Collapsible Filter Panel */}
        {filterPanelOpen && (
          <div
            data-testid="sidebar-filter-panel"
            className="space-y-2 rounded-lg border border-border bg-background/80 p-2 text-xs"
          >
            {/* Title Filter Input */}
            <div className="relative">
              <input
                type="text"
                value={titleDraft}
                onChange={(e) => {
                  const val = e.target.value;
                  setTitleDraft(val);
                  if (!isComposingRef.current) {
                    scheduleTitleFilter(val);
                  }
                }}
                onCompositionStart={() => {
                  isComposingRef.current = true;
                }}
                onCompositionEnd={(e) => {
                  isComposingRef.current = false;
                  scheduleTitleFilter(e.currentTarget.value);
                }}
                placeholder="按标题筛选…"
                aria-label="按会话标题筛选"
                data-testid="sidebar-title-filter-input"
                className="min-h-[44px] w-full rounded-md border border-input bg-background py-1.5 pl-2.5 pr-7 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none md:min-h-[32px]"
              />
              {titleDraft && (
                <button
                  type="button"
                  onClick={() => {
                    setTitleDraft("");
                    if (titleDebounceRef.current) {
                      clearTimeout(titleDebounceRef.current);
                    }
                    onUpdateFilters({ q: "" });
                  }}
                  aria-label="清空标题筛选"
                  className="absolute right-1 top-1/2 inline-flex h-6 w-6 -translate-y-1/2 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
                >
                  <X className="h-3 w-3" />
                </button>
              )}
            </div>

            {/* Node Filter Select */}
            <div>
              <select
                value={filters.nodeId}
                onChange={(e) => onUpdateFilters({ nodeId: e.target.value })}
                aria-label="按节点筛选会话"
                data-testid="sidebar-node-filter-select"
                className="min-h-[44px] w-full rounded-md border border-input bg-background px-2 py-1 text-xs text-foreground focus:border-primary focus:outline-none md:min-h-[32px]"
              >
                <option value="">全部节点</option>
                {allNodes.map((n) => (
                  <option key={n.id} value={n.id}>
                    {n.name}
                  </option>
                ))}
              </select>
            </div>

            {/* Time Preset Pills */}
            <div className="flex flex-wrap gap-1">
              {TIME_PRESET_OPTIONS.map((opt) => {
                const active = filters.timePreset === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    onClick={() =>
                      onUpdateFilters({
                        timePreset: opt.value,
                        ...(opt.value !== "custom"
                          ? { customFrom: "", customTo: "" }
                          : {}),
                      })
                    }
                    data-testid={`sidebar-time-preset-${opt.value}`}
                    className={cn(
                      "min-h-[44px] rounded-md border px-2.5 py-1 text-xs font-medium transition-colors md:min-h-[26px] md:px-2 md:py-0.5 md:text-[11px]",
                      active
                        ? "border-primary/60 bg-primary/15 text-primary dark:text-blue-200"
                        : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                    )}
                  >
                    {opt.label}
                  </button>
                );
              })}
            </div>

            {/* Custom Date Range Inputs */}
            {filters.timePreset === "custom" && (
              <div className="grid grid-cols-1 gap-1.5">
                <input
                  type="date"
                  value={filters.customFrom}
                  onChange={(e) =>
                    onUpdateFilters({ customFrom: e.target.value })
                  }
                  aria-label="起始日期"
                  data-testid="sidebar-date-from"
                  className="min-h-[44px] w-full rounded-md border border-input bg-background px-2 py-1 font-mono text-xs text-foreground focus:border-primary focus:outline-none md:min-h-[30px] md:text-[11px]"
                />
                <input
                  type="date"
                  value={filters.customTo}
                  onChange={(e) =>
                    onUpdateFilters({ customTo: e.target.value })
                  }
                  aria-label="结束日期"
                  data-testid="sidebar-date-to"
                  className="min-h-[44px] w-full rounded-md border border-input bg-background px-2 py-1 font-mono text-xs text-foreground focus:border-primary focus:outline-none md:min-h-[30px] md:text-[11px]"
                />
              </div>
            )}

            {/* Pending Approvals Toggle + Reset */}
            <div className="flex items-center justify-between gap-1.5 pt-0.5">
              <button
                type="button"
                onClick={() =>
                  onUpdateFilters({
                    onlyPendingApprovals: !filters.onlyPendingApprovals,
                  })
                }
                aria-pressed={filters.onlyPendingApprovals}
                data-testid="sidebar-pending-filter-btn"
                className={cn(
                  "inline-flex min-h-[44px] flex-1 items-center justify-center gap-1.5 rounded-md border px-2 py-1 text-[11px] font-medium transition-colors md:min-h-[30px]",
                  filters.onlyPendingApprovals
                    ? "border-amber-500/60 bg-amber-500/15 text-amber-800 dark:text-amber-200"
                    : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                )}
              >
                <span
                  className={cn(
                    "h-2 w-2 rounded-full",
                    filters.onlyPendingApprovals
                      ? "bg-amber-500"
                      : "bg-muted-foreground/40"
                  )}
                />
                <span>仅待审批</span>
              </button>

              {activeFilterCount > 0 && (
                <button
                  type="button"
                  onClick={onResetFilters}
                  data-testid="sidebar-filter-reset-btn"
                  title="重置筛选条件"
                  className="inline-flex min-h-[44px] items-center justify-center gap-1 rounded-md border border-border px-2 text-[11px] text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-[30px]"
                >
                  <RotateCcw className="h-3 w-3" />
                  <span>重置</span>
                </button>
              )}
            </div>
          </div>
        )}

        {/* Active Filter Compact Summary (when panel collapsed) */}
        {!filterPanelOpen && activeFilterCount > 0 && (
          <div
            data-testid="sidebar-active-filter-summary"
            className="flex items-center justify-between gap-2 rounded-md border border-primary/30 bg-primary/10 px-2 py-1 text-[11px] text-primary dark:text-blue-200"
          >
            <span className="truncate">
              已筛选 · {sessions.length} / {totalCount}
            </span>
            <button
              type="button"
              onClick={onResetFilters}
              className="shrink-0 font-medium underline underline-offset-2 hover:opacity-80"
            >
              清除
            </button>
          </div>
        )}
      </div>

      {/* Session List */}
      <div
        data-testid="session-sidebar-list"
        className="min-h-0 flex-1 overflow-y-auto overflow-x-hidden p-2.5"
      >
        {loadingList && sessions.length === 0 ? (
          <div className="flex items-center justify-center gap-2 py-8 text-xs text-muted-foreground">
            <Loader2 className="h-4 w-4 animate-spin text-primary" />
            <span>正在筛选会话…</span>
          </div>
        ) : groups.length === 0 ? (
          <div className="flex flex-col items-center justify-center rounded-lg border border-dashed border-border/80 px-3 py-8 text-center">
            <MessageSquare className="h-6 w-6 text-muted-foreground/60" />
            {activeFilterCount > 0 ? (
              <>
                <p className="mt-2 text-xs text-muted-foreground">
                  未找到符合条件的会话
                </p>
                <div className="mt-3 flex flex-col gap-1.5 w-full">
                  <button
                    type="button"
                    onClick={onResetFilters}
                    data-testid="sidebar-empty-reset-btn"
                    className="inline-flex min-h-[44px] items-center justify-center rounded-md border border-border bg-background px-2.5 text-xs font-medium text-foreground hover:bg-accent md:min-h-[32px]"
                  >
                    清空筛选
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      onAfterSelect?.();
                      onOpenSearch(filters.q.trim() || undefined);
                    }}
                    className="inline-flex min-h-[44px] items-center justify-center gap-1 rounded-md bg-primary/15 px-2.5 text-xs font-medium text-primary hover:bg-primary/20 dark:text-blue-200 md:min-h-[32px]"
                  >
                    <Search className="h-3.5 w-3.5" />
                    <span>去全文搜索</span>
                  </button>
                </div>
              </>
            ) : (
              <>
                <p className="mt-2 text-xs text-muted-foreground">
                  暂无历史排障会话
                </p>
                <p className="mt-1 text-[11px] text-muted-foreground/80">
                  点击上方按钮创建首个会话
                </p>
              </>
            )}
          </div>
        ) : (
          <div className="space-y-4">
            {groups.map((group) => (
              <div key={group.label}>
                <div className="mb-1.5 flex items-center gap-1.5 px-2 text-[11px] font-medium uppercase tracking-wider text-muted-foreground">
                  <Clock className="h-3 w-3" aria-hidden="true" />
                  <span>{group.label}</span>
                </div>
                <ul className="space-y-1">
                  {group.items.map((session) => {
                    const isActive = session.id === activeSessionId;
                    const isEditing = editingSessionId === session.id;
                    const isAutoTitling = Boolean(
                      autoTitlingSessionIds?.has(session.id)
                    );
                    return (
                      <li
                        key={session.id}
                        className="group relative min-w-0 overflow-hidden rounded-lg"
                      >
                        {isEditing ? (
                          <div className="flex min-h-[44px] items-center rounded-lg border border-primary bg-background px-2 py-1 md:min-h-[36px]">
                            <input
                              type="text"
                              value={editingDraft}
                              autoFocus
                              aria-label={`重命名会话 ${session.title}`}
                              data-testid={`session-rename-input-${session.id}`}
                              onChange={(e) => setEditingDraft(e.target.value)}
                              onBlur={() => commitInlineRename(session)}
                              onKeyDown={(e) => {
                                if (e.key === "Enter") {
                                  e.preventDefault();
                                  commitInlineRename(session);
                                }
                                if (e.key === "Escape") {
                                  e.preventDefault();
                                  cancelInlineRename();
                                }
                              }}
                              className="min-w-0 flex-1 bg-transparent text-xs font-medium text-foreground focus:outline-none"
                            />
                          </div>
                        ) : (
                          <>
                            <button
                              type="button"
                              onClick={() => {
                                onSelect(session.id);
                                onAfterSelect?.();
                              }}
                              onDoubleClick={(e) => {
                                if (!onRename || isAutoTitling) return;
                                e.stopPropagation();
                                startInlineRename(session);
                              }}
                              data-testid={`session-item-${session.id}`}
                              data-active={isActive ? "true" : "false"}
                              className={cn(
                                "flex w-full min-w-0 items-center gap-1.5 overflow-hidden rounded-lg px-2 py-2 text-left text-xs transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                                "min-h-[44px] md:min-h-[36px]",
                                isActive
                                  ? "bg-primary/15 font-medium text-primary dark:bg-primary/20 dark:text-blue-200"
                                  : "text-muted-foreground hover:bg-accent hover:text-foreground"
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 shrink-0 rounded-full",
                                  isActive
                                    ? "bg-primary"
                                    : "bg-muted-foreground/40"
                                )}
                              />
                              <span
                                title={session.title}
                                className="min-w-0 flex-1 truncate"
                              >
                                {session.title}
                              </span>
                              {(session.forkedFromSessionId ||
                                session.forkedFromTitle) && (
                                <span
                                  data-testid={`session-fork-badge-${session.id}`}
                                  title={
                                    session.forkedFromSessionId
                                      ? `分叉自：${session.forkedFromTitle || session.forkedFromSessionId}`
                                      : `分叉自：${session.forkedFromTitle || "原会话"}（原会话已删除）`
                                  }
                                  className="inline-flex shrink-0 items-center gap-0.5 rounded border border-primary/30 bg-primary/10 px-1 py-0.5 text-[10px] font-medium leading-none text-primary dark:text-blue-300"
                                >
                                  <GitBranch
                                    className="h-2.5 w-2.5 shrink-0"
                                    aria-hidden="true"
                                  />
                                  <span>分支</span>
                                </span>
                              )}
                              {session.pendingApprovalsCount > 0 && (
                                <span
                                  title={`${session.pendingApprovalsCount} 条待审批命令`}
                                  className="shrink-0 rounded-full bg-amber-500 px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none text-slate-950"
                                >
                                  {session.pendingApprovalsCount}
                                </span>
                              )}
                            </button>

                            <div
                              data-testid={`session-item-actions-${session.id}`}
                              className={cn(
                                "pointer-events-none absolute right-1 top-1/2 flex -translate-y-1/2 items-center gap-0.5 rounded-md border border-border/70 bg-card/95 p-0.5 opacity-0 shadow-sm backdrop-blur-sm transition-opacity focus-within:pointer-events-auto focus-within:opacity-100 group-hover:pointer-events-auto group-hover:opacity-100",
                                isActive &&
                                  "max-lg:pointer-events-auto max-lg:opacity-95",
                                isAutoTitling &&
                                  "pointer-events-auto opacity-100"
                              )}
                            >
                              {onAutoTitle && (
                                <button
                                  type="button"
                                  disabled={isAutoTitling}
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    onAutoTitle(session.id);
                                  }}
                                  title={
                                    isAutoTitling
                                      ? "AI 正在生成标题…"
                                      : "AI 自动重命名"
                                  }
                                  aria-label={`AI 自动重命名会话 ${session.title}`}
                                  aria-busy={isAutoTitling}
                                  data-testid={`session-auto-title-btn-${session.id}`}
                                  data-loading={isAutoTitling ? "true" : "false"}
                                  className={cn(
                                    "inline-flex h-6 w-6 items-center justify-center rounded transition-colors",
                                    isAutoTitling
                                      ? "cursor-wait text-primary dark:text-blue-300"
                                      : "text-muted-foreground/70 hover:bg-primary/15 hover:text-primary dark:hover:text-blue-300"
                                  )}
                                >
                                  {isAutoTitling ? (
                                    <Loader2
                                      className="h-3 w-3 animate-spin"
                                      aria-hidden="true"
                                    />
                                  ) : (
                                    <Sparkles
                                      className="h-3 w-3"
                                      aria-hidden="true"
                                    />
                                  )}
                                </button>
                              )}
                              {onRename && (
                                <button
                                  type="button"
                                  disabled={isAutoTitling}
                                  onClick={(e) => {
                                    if (isAutoTitling) return;
                                    e.stopPropagation();
                                    startInlineRename(session);
                                  }}
                                  title={
                                    isAutoTitling
                                      ? "AI 正在生成标题，暂不可手动重命名"
                                      : "重命名会话"
                                  }
                                  aria-label={`重命名会话 ${session.title}`}
                                  data-testid={`session-rename-btn-${session.id}`}
                                  className={cn(
                                    "inline-flex h-6 w-6 items-center justify-center rounded transition-colors",
                                    isAutoTitling
                                      ? "cursor-not-allowed text-muted-foreground/40"
                                      : "text-muted-foreground/70 hover:bg-accent hover:text-foreground"
                                  )}
                                >
                                  <Pencil className="h-3 w-3" />
                                </button>
                              )}
                              <button
                                type="button"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  onDelete(session.id);
                                }}
                                title="删除会话"
                                aria-label={`删除会话 ${session.title}`}
                                className="inline-flex h-6 w-6 items-center justify-center rounded text-muted-foreground/70 hover:bg-rose-500/15 hover:text-rose-600 dark:hover:text-rose-400"
                              >
                                <Trash2 className="h-3.5 w-3.5" />
                              </button>
                            </div>
                          </>
                        )}
                      </li>
                    );
                  })}
                </ul>
              </div>
            ))}

            {/* Pagination Footer */}
            {hasMore ? (
              <div className="pt-1">
                <button
                  type="button"
                  disabled={loadingMore}
                  onClick={onLoadMore}
                  data-testid="sidebar-load-more-btn"
                  className="inline-flex min-h-[44px] w-full items-center justify-center gap-1.5 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[34px]"
                >
                  {loadingMore && (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  )}
                  <span>
                    {loadingMore
                      ? "加载中…"
                      : `加载更多 (${sessions.length} / ${totalCount})`}
                  </span>
                </button>
              </div>
            ) : (
              totalCount > 30 && (
                <div className="py-1.5 text-center text-[11px] text-muted-foreground/80">
                  已显示全部 {totalCount} 条会话
                </div>
              )
            )}
          </div>
        )}
      </div>
    </div>
  );
}

export const SessionSidebar: React.FC<SessionSidebarProps> = (props) => {
  const {
    mobileOpen,
    onCloseMobile,
    desktopWidth = SESSION_LIST_DEFAULT_WIDTH,
    ...contentProps
  } = props;
  return (
    <>
      {/* Desktop Left Column (resizable on lg+ desktop, defaults to 240px) */}
      <aside
        aria-label="历史排障会话"
        data-testid="workbench-session-sidebar"
        data-width={String(desktopWidth)}
        style={{ width: `${desktopWidth}px` }}
        className="hidden h-full min-h-0 shrink-0 flex-col overflow-hidden border-r border-border bg-card/60 lg:flex"
      >
        <SidebarContent {...contentProps} />
      </aside>

      {/* Mobile / Tablet Slide-out Sessions Drawer (< 1024px) */}
      {mobileOpen && (
        <div
          className="fixed inset-0 z-50 flex lg:hidden"
          role="dialog"
          aria-modal="true"
          aria-label="历史会话抽屉"
          data-testid="workbench-sessions-drawer"
        >
          <div
            className="fixed inset-0 bg-slate-950/70 backdrop-blur-sm"
            onClick={onCloseMobile}
          />
          <div className="relative z-10 flex h-full w-[280px] max-w-[85vw] flex-col border-r border-border bg-card shadow-2xl">
            <div className="flex h-12 items-center justify-between border-b border-border px-3">
              <span className="text-sm font-semibold text-foreground">
                历史排障会话
              </span>
              <button
                type="button"
                onClick={onCloseMobile}
                aria-label="关闭历史会话"
                className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <div className="min-h-0 flex-1">
              <SidebarContent
                {...contentProps}
                onAfterSelect={onCloseMobile}
              />
            </div>
          </div>
        </div>
      )}
    </>
  );
};
