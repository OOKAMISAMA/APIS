import React, { useState } from "react";
import {
  AlertTriangle,
  ChevronDown,
  ChevronRight,
  Edit3,
  FileText,
  Network,
  PanelRightClose,
  Save,
  Server,
  X,
} from "lucide-react";
import {
  getNodeColorCapsule,
  getNodeStatusMeta,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import type { WorkbenchNode } from "@/pages/workbench/types";
import {
  createInitialNodeContextExpandState,
  isNodeContextExpanded,
  normalizeSessionKey,
  renderNodeContextDisclosureView,
  setNodeContextExpanded,
  toggleNodeContextExpanded,
  type NodeContextExpandState,
} from "@/pages/workbench/components/nodeContextPanelCore";

interface NodeContextPanelProps {
  sessionId?: string | null;
  boundNodes: WorkbenchNode[];
  desktopOpen: boolean;
  onCloseDesktop: () => void;
  mobileOpen: boolean;
  onCloseMobile: () => void;
  onUpdateNodeContext: (nodeId: string, nodeContext: string) => Promise<void>;
}

function MetricBar({
  label,
  value,
}: {
  label: string;
  value?: number;
}) {
  const pct = typeof value === "number" ? Math.min(100, Math.max(0, value)) : null;
  const barColor =
    pct === null
      ? "bg-muted-foreground/30"
      : pct >= 90
        ? "bg-rose-500"
        : pct >= 85
          ? "bg-amber-500"
          : "bg-emerald-500";

  return (
    <div className="space-y-1">
      <div className="flex items-center justify-between font-mono text-[11px]">
        <span className="text-muted-foreground">{label}</span>
        <span
          className={cn(
            "font-semibold",
            pct !== null && pct >= 90
              ? "text-rose-600 dark:text-rose-400"
              : pct !== null && pct >= 85
                ? "text-amber-600 dark:text-amber-400"
                : "text-foreground"
          )}
        >
          {pct !== null ? `${Math.round(pct)}%` : "--"}
        </span>
      </div>
      <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
        <div
          className={cn("h-full rounded-full transition-all", barColor)}
          style={{ width: `${pct ?? 0}%` }}
        />
      </div>
    </div>
  );
}

function NodeContextCard({
  node,
  surface,
  expanded,
  onToggleExpand,
  onSetExpanded,
  onSaveContext,
}: {
  node: WorkbenchNode;
  surface: "desktop" | "mobile";
  expanded: boolean;
  onToggleExpand: () => void;
  onSetExpanded: (next: boolean) => void;
  onSaveContext: (nodeId: string, ctx: string) => Promise<void>;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(node.nodeContext);
  const [saving, setSaving] = useState(false);

  const capsule = getNodeColorCapsule(node.colorToken, node.nodeId, node.status);
  const statusMeta = getNodeStatusMeta(node.status);

  const handleSave = async () => {
    setSaving(true);
    try {
      await onSaveContext(node.nodeId, draft);
      setEditing(false);
      onSetExpanded(true);
    } finally {
      setSaving(false);
    }
  };

  return (
    <div
      data-testid={`node-context-card-${node.nodeId}`}
      className={cn(
        "rounded-lg border border-border bg-background/80 p-3 border-l-4 transition-colors",
        capsule.border
      )}
    >
      {/* Header */}
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="flex items-center gap-1.5">
            <span
              className={cn(
                "h-2 w-2 shrink-0 rounded-full",
                statusMeta.style.dot,
                node.status === "running" && "animate-pulse"
              )}
            />
            <span className="truncate font-mono text-xs font-bold text-foreground">
              {node.name}
            </span>
          </div>
          <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-[11px] text-muted-foreground">
            <span className={statusMeta.style.text}>{statusMeta.label}</span>
            <span>·</span>
            <span>
              {node.connectMode === "relay"
                ? "中继"
                : node.connectMode === "proxy"
                  ? "代理"
                  : "直连"}
            </span>
            {node.internalIp && (
              <>
                <span>·</span>
                <span className="font-mono">{node.internalIp}</span>
              </>
            )}
          </div>
        </div>
      </div>

      {/* Relay Chain Info */}
      {node.connectMode === "relay" && (
        <div
          className={cn(
            "mt-2 flex items-center gap-1.5 rounded-md px-2 py-1 text-[11px]",
            node.rawStatus === "relay_lost"
              ? "border border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300"
              : "bg-muted/70 text-muted-foreground"
          )}
        >
          <Network className="h-3 w-3 shrink-0" />
          <span className="truncate font-mono">
            经由: {node.viaRelayNodeName || node.viaRelayNodeId || "未知中继"}
            {node.rawStatus === "relay_lost" ? "（失联）" : ""}
          </span>
        </div>
      )}

      {/* Telemetry */}
      <div className="mt-2.5 grid grid-cols-2 gap-2.5">
        <MetricBar label="CPU" value={node.metrics.cpuPct} />
        <MetricBar label="MEM" value={node.metrics.memPct} />
      </div>

      {/* Node Context Disclosure (Collapsed by Default) & Inline Editor */}
      {renderNodeContextDisclosureView({
        nodeId: node.nodeId,
        surface,
        nodeContext: node.nodeContext,
        expanded,
        editing,
        onToggle: () => {
          if (editing) {
            setEditing(false);
            onSetExpanded(false);
            return;
          }
          onToggleExpand();
        },
        onStartEdit: () => {
          setDraft(node.nodeContext);
          setEditing(true);
          onSetExpanded(true);
        },
        renderChevron: (isOpen) =>
          isOpen ? (
            <ChevronDown className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          ) : (
            <ChevronRight className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
          ),
        renderFileIcon: () => (
          <FileText className="h-3 w-3 shrink-0" aria-hidden="true" />
        ),
        renderWarningIcon: () => (
          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
        ),
        renderEditIcon: () => <Edit3 className="h-3 w-3" />,
        editorSlot: (
          <div className="mt-2 space-y-2">
            <textarea
              value={draft}
              onChange={(e) => setDraft(e.target.value.slice(0, 4000))}
              rows={5}
              placeholder="记录该节点的服务清单、日志路径、配置路径及运维禁忌..."
              className="w-full rounded-md border border-input bg-card p-2 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
            />
            <div className="flex items-center justify-between gap-2">
              <span className="font-mono text-[10px] text-muted-foreground">
                {Array.from(draft).length} / 4000
              </span>
              <div className="flex items-center gap-1.5">
                <button
                  type="button"
                  onClick={() => setEditing(false)}
                  className="rounded border border-border px-2 py-1 text-[11px] text-muted-foreground hover:bg-accent"
                >
                  取消
                </button>
                <button
                  type="button"
                  disabled={saving}
                  onClick={() => void handleSave()}
                  className="inline-flex items-center gap-1 rounded bg-primary px-2.5 py-1 text-[11px] font-medium text-primary-foreground hover:bg-primary/90 disabled:opacity-50"
                >
                  <Save className="h-3 w-3" />
                  <span>{saving ? "保存中..." : "保存"}</span>
                </button>
              </div>
            </div>
          </div>
        ),
      })}
    </div>
  );
}

function PanelBody({
  sessionId,
  surface,
  boundNodes,
  expandState,
  onToggleNode,
  onSetNodeExpanded,
  onUpdateNodeContext,
}: {
  sessionId?: string | null;
  surface: "desktop" | "mobile";
  boundNodes: WorkbenchNode[];
  expandState: NodeContextExpandState;
  onToggleNode: (nodeId: string) => void;
  onSetNodeExpanded: (nodeId: string, expanded: boolean) => void;
  onUpdateNodeContext: (nodeId: string, nodeContext: string) => Promise<void>;
}) {
  const sessionKey = normalizeSessionKey(sessionId);

  if (boundNodes.length === 0) {
    return (
      <div className="flex flex-col items-center justify-center rounded-lg border border-dashed border-border p-6 text-center">
        <Server className="h-6 w-6 text-muted-foreground/60" />
        <p className="mt-2 text-xs text-muted-foreground">
          当前会话尚未绑定任何节点
        </p>
        <p className="mt-1 text-[11px] text-muted-foreground/80">
          请在顶栏点击「+ 添加节点」选择目标服务器
        </p>
      </div>
    );
  }

  return (
    <div className="space-y-3">
      {boundNodes.map((node) => (
        <NodeContextCard
          key={`${sessionKey}:${node.nodeId}`}
          node={node}
          surface={surface}
          expanded={isNodeContextExpanded(expandState, sessionId, node.nodeId)}
          onToggleExpand={() => onToggleNode(node.nodeId)}
          onSetExpanded={(next) => onSetNodeExpanded(node.nodeId, next)}
          onSaveContext={onUpdateNodeContext}
        />
      ))}
    </div>
  );
}

export const NodeContextPanel: React.FC<NodeContextPanelProps> = ({
  sessionId,
  boundNodes,
  desktopOpen,
  onCloseDesktop,
  mobileOpen,
  onCloseMobile,
  onUpdateNodeContext,
}) => {
  const [expandState, setExpandState] = useState<NodeContextExpandState>(() =>
    createInitialNodeContextExpandState(sessionId)
  );

  const handleToggleNode = (nodeId: string) => {
    setExpandState((prev) => toggleNodeContextExpanded(prev, sessionId, nodeId));
  };

  const handleSetNodeExpanded = (nodeId: string, expanded: boolean) => {
    setExpandState((prev) =>
      setNodeContextExpanded(prev, sessionId, nodeId, expanded)
    );
  };

  return (
    <>
      {/* Desktop Right Collapsible Column (280px on xl, 300px on 2xl+) */}
      {desktopOpen && (
        <aside
          aria-label="节点上下文面板"
          data-testid="workbench-node-context-panel"
          className="hidden h-full min-h-0 w-[280px] shrink-0 flex-col overflow-hidden border-l border-border bg-card/60 xl:flex 2xl:w-[300px]"
        >
          <div className="flex h-11 shrink-0 items-center justify-between border-b border-border px-3">
            <div className="flex items-center gap-1.5 text-xs font-semibold text-foreground">
              <Server className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
              <span>当前会话节点</span>
              <span className="font-mono text-muted-foreground">
                ({boundNodes.length}/10)
              </span>
            </div>
            <button
              type="button"
              onClick={onCloseDesktop}
              title="折叠面板"
              aria-label="折叠节点上下文面板"
              className="inline-flex h-7 w-7 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
            >
              <PanelRightClose className="h-4 w-4" />
            </button>
          </div>
          <div className="min-h-0 flex-1 overflow-y-auto p-3">
            <PanelBody
              sessionId={sessionId}
              surface="desktop"
              boundNodes={boundNodes}
              expandState={expandState}
              onToggleNode={handleToggleNode}
              onSetNodeExpanded={handleSetNodeExpanded}
              onUpdateNodeContext={onUpdateNodeContext}
            />
          </div>
        </aside>
      )}

      {/* Mobile / Tablet Bottom Sheet (< 1280px) */}
      {mobileOpen && (
        <div
          className="fixed inset-0 z-50 flex flex-col justify-end xl:hidden"
          role="dialog"
          aria-modal="true"
          aria-label="节点状态与上下文抽屉"
          data-testid="workbench-node-bottom-sheet"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={onCloseMobile}
          />
          <div className="relative z-10 flex max-h-[82vh] w-full flex-col rounded-t-2xl border-t border-border bg-card shadow-2xl">
            <div className="flex justify-center pt-2">
              <span className="h-1 w-10 rounded-full bg-muted-foreground/30" />
            </div>
            <div className="flex items-center justify-between border-b border-border px-4 py-2.5">
              <div className="flex items-center gap-2 text-sm font-semibold text-foreground">
                <Server className="h-4 w-4 text-emerald-600 dark:text-emerald-400" />
                <span>当前会话节点 ({boundNodes.length}/10)</span>
              </div>
              <button
                type="button"
                onClick={onCloseMobile}
                aria-label="关闭节点面板"
                className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground"
              >
                <X className="h-5 w-5" />
              </button>
            </div>
            <div className="min-h-0 flex-1 overflow-y-auto p-4">
              <PanelBody
                sessionId={sessionId}
                surface="mobile"
                boundNodes={boundNodes}
                expandState={expandState}
                onToggleNode={handleToggleNode}
                onSetNodeExpanded={handleSetNodeExpanded}
                onUpdateNodeContext={onUpdateNodeContext}
              />
            </div>
          </div>
        </div>
      )}
    </>
  );
};
