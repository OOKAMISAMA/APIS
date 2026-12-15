import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  Clock,
  MessageSquare,
  Pencil,
  Plus,
  Trash2,
  X,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import type { WorkbenchSessionItem } from "@/pages/workbench/types";

interface SessionSidebarProps {
  sessions: WorkbenchSessionItem[];
  activeSessionId: string | null;
  onSelect: (id: string) => void;
  onCreate: () => void;
  onDelete: (id: string) => void;
  onRename?: (id: string, title: string) => void;
  mobileOpen: boolean;
  onCloseMobile: () => void;
}

interface SessionGroup {
  label: string;
  items: WorkbenchSessionItem[];
}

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
  activeSessionId,
  onSelect,
  onCreate,
  onDelete,
  onRename,
  onAfterSelect,
}: {
  sessions: WorkbenchSessionItem[];
  activeSessionId: string | null;
  onSelect: (id: string) => void;
  onCreate: () => void;
  onDelete: (id: string) => void;
  onRename?: (id: string, title: string) => void;
  onAfterSelect?: () => void;
}) {
  const groups = useMemo(() => groupSessionsByDate(sessions), [sessions]);
  const [editingSessionId, setEditingSessionId] = useState<string | null>(null);
  const [editingDraft, setEditingDraft] = useState("");
  const cancellingEditRef = useRef(false);

  // If the session currently being inline-renamed is deleted, exit edit mode cleanly.
  // Never sync `editingDraft` from `sessions` updates so async SSE auto-title events
  // cannot overwrite the user's in-progress draft text.
  useEffect(() => {
    if (editingSessionId && !sessions.some((s) => s.id === editingSessionId)) {
      setEditingSessionId(null);
      setEditingDraft("");
    }
  }, [editingSessionId, sessions]);

  const startInlineRename = (session: WorkbenchSessionItem) => {
    if (!onRename) return;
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
    <div className="flex h-full flex-col">
      <div className="border-b border-border p-3">
        <Button
          type="button"
          onClick={() => {
            onCreate();
            onAfterSelect?.();
          }}
          data-testid="workbench-new-session-btn"
          className="min-h-[40px] w-full justify-center gap-2 font-medium"
        >
          <Plus className="h-4 w-4" aria-hidden="true" />
          <span>新建排障会话</span>
        </Button>
      </div>

      <div className="flex-1 overflow-y-auto p-2.5">
        {groups.length === 0 ? (
          <div className="flex flex-col items-center justify-center rounded-lg border border-dashed border-border/80 px-3 py-8 text-center">
            <MessageSquare className="h-6 w-6 text-muted-foreground/60" />
            <p className="mt-2 text-xs text-muted-foreground">
              暂无历史排障会话
            </p>
            <p className="mt-1 text-[11px] text-muted-foreground/80">
              点击上方按钮创建首个会话
            </p>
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
                    return (
                      <li key={session.id} className="group relative">
                        {isEditing ? (
                          <div className="flex min-h-[40px] items-center rounded-lg border border-primary bg-background px-2 py-1 md:min-h-[36px]">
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
                                if (!onRename) return;
                                e.stopPropagation();
                                startInlineRename(session);
                              }}
                              data-testid={`session-item-${session.id}`}
                              data-active={isActive ? "true" : "false"}
                              className={cn(
                                "flex w-full items-center gap-2 rounded-lg px-2.5 py-2 text-left text-xs transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                                "min-h-[40px] md:min-h-[36px]",
                                isActive
                                  ? "bg-primary/15 font-medium text-primary dark:bg-primary/20 dark:text-blue-200"
                                  : "text-muted-foreground hover:bg-accent hover:text-foreground"
                              )}
                            >
                              <span
                                className={cn(
                                  "h-1.5 w-1.5 shrink-0 rounded-full",
                                  isActive ? "bg-primary" : "bg-muted-foreground/40"
                                )}
                              />
                              <span className="min-w-0 flex-1 truncate">
                                {session.title}
                              </span>
                              {session.pendingApprovalsCount > 0 && (
                                <span
                                  title={`${session.pendingApprovalsCount} 条待审批命令`}
                                  className="shrink-0 rounded-full bg-amber-500 px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none text-slate-950"
                                >
                                  {session.pendingApprovalsCount}
                                </span>
                              )}
                              <span className={onRename ? "w-11 shrink-0" : "w-5 shrink-0"} />
                            </button>

                            <div
                              className={cn(
                                "absolute right-1.5 top-1/2 flex -translate-y-1/2 items-center gap-0.5 opacity-0 transition-opacity focus-within:opacity-100 group-hover:opacity-100",
                                isActive && "opacity-75"
                              )}
                            >
                              {onRename && (
                                <button
                                  type="button"
                                  onClick={(e) => {
                                    e.stopPropagation();
                                    startInlineRename(session);
                                  }}
                                  title="重命名会话"
                                  aria-label={`重命名会话 ${session.title}`}
                                  data-testid={`session-rename-btn-${session.id}`}
                                  className="inline-flex h-6 w-6 items-center justify-center rounded text-muted-foreground/70 hover:bg-accent hover:text-foreground"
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
          </div>
        )}
      </div>
    </div>
  );
}

export const SessionSidebar: React.FC<SessionSidebarProps> = ({
  sessions,
  activeSessionId,
  onSelect,
  onCreate,
  onDelete,
  onRename,
  mobileOpen,
  onCloseMobile,
}) => {
  return (
    <>
      {/* Desktop Left Column (220px on lg..xl, 240px on 2xl+) */}
      <aside
        aria-label="历史排障会话"
        data-testid="workbench-session-sidebar"
        className="hidden w-[220px] shrink-0 flex-col border-r border-border bg-card/60 lg:flex 2xl:w-[240px]"
      >
        <SidebarContent
          sessions={sessions}
          activeSessionId={activeSessionId}
          onSelect={onSelect}
          onCreate={onCreate}
          onDelete={onDelete}
          onRename={onRename}
        />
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
                sessions={sessions}
                activeSessionId={activeSessionId}
                onSelect={onSelect}
                onCreate={onCreate}
                onDelete={onDelete}
                onRename={onRename}
                onAfterSelect={onCloseMobile}
              />
            </div>
          </div>
        </div>
      )}
    </>
  );
};
