import React, { useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertCircle,
  ArrowUpCircle,
  Check,
  Columns2,
  Copy,
  Edit3,
  ExternalLink,
  Eye,
  FileText,
  History,
  KeyRound,
  Loader2,
  Network,
  Package,
  Play,
  Radio,
  RefreshCw,
  Save,
  Server,
  ShieldAlert,
  Sparkles,
  Terminal,
  Unlink,
  X,
} from "lucide-react";
import {
  api,
  APIError,
  type AgentUpgradeDTO,
  type CommandExecutionDTO,
  type SystemVersionResponse,
  type TriggerType,
} from "@/lib/api";
import {
  getNodeStatusMeta,
  getRiskMeta,
  SEMANTIC_STYLES,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { Button } from "@/components/ui/button";
import {
  copyToClipboard,
  countRunes,
  extractNodeMetrics,
  formatDateTime,
  formatDurationMs,
  formatRelativeTime,
  formatUptime,
  getDisplayAvailability,
  isRelayNode,
  mergeNodeWithSSE,
  parseTagsInput,
  type ExtendedNodeDTO,
  type HeartbeatSample,
} from "@/pages/nodes/nodesApi";
import {
  classifyNodeVersion,
  formatSelfUpdateReason,
  formatVersionDisplay,
} from "@/pages/nodes/versionCompare";
import {
  buildManualUpgradeCommand,
  resolveDefaultAgentServerUrl,
} from "@/pages/nodes/installCommand";
import {
  formatUpgradeErrorDiagnosis,
  isUpgradeStatusActive,
  MANUAL_BAK_ROLLBACK_COMMAND,
} from "@/pages/nodes/upgradeHelpers";
import { UpgradeProgressBadge } from "@/pages/nodes/components/UpgradeProgressBadge";
import {
  HeartbeatSparkline,
  NodeMetricsBars,
} from "@/pages/nodes/components/NodeMetricsBars";
import { SafeMarkdown } from "@/pages/nodes/components/SafeMarkdown";

export type NodeDrawerTab = "overview" | "context" | "history";
type EditorMode = "edit" | "split" | "preview";

const MAX_CONTEXT_RUNES = 4000;

const NODE_CONTEXT_TEMPLATE = `## 服务清单
- Nginx: \`systemctl status nginx\`（端口 80 / 443）
- 应用服务: \`systemctl status app.service\`（端口 8080）

## 核心日志路径
- Nginx 错误日志: \`/var/log/nginx/error.log\`
- 应用日志: \`/var/log/app/app.log\` 或 \`journalctl -u app.service -n 200\`

## 配置文件路径
- Nginx 配置: \`/etc/nginx/conf.d/\`
- 应用配置: \`/etc/app/config.yaml\`

## 运维禁忌
- ⚠ 严禁在业务高峰期（09:00-22:00）直接重启数据库或执行高 IO 全盘扫描
- ⚠ 变更配置前必须先备份并校验语法（如 \`nginx -t\`）`;

const TRIGGER_LABELS: Record<TriggerType, { label: string; style: string }> = {
  l1_auto: { label: "L1 自动", style: SEMANTIC_STYLES.emerald.badge },
  approved: { label: "人工批准", style: SEMANTIC_STYLES.blue.badge },
  modified: { label: "修改后批准", style: SEMANTIC_STYLES.amber.badge },
  auto_mode: { label: "全自动放行", style: SEMANTIC_STYLES.amber.badge },
  auto_mode_llm_review: {
    label: "AI 审查自动放行",
    style: SEMANTIC_STYLES.blue.badge,
  },
  rejected: { label: "已拒绝", style: SEMANTIC_STYLES.rose.badge },
};

interface NodeDrawerProps {
  node: ExtendedNodeDTO | null;
  initialTab: NodeDrawerTab;
  allNodesById: Record<string, ExtendedNodeDTO>;
  heartbeatHistory: HeartbeatSample[];
  systemVersion?: SystemVersionResponse | null;
  onClose: () => void;
  onSelectNode: (nodeId: string, tab?: NodeDrawerTab) => void;
  onNodeUpdated: (updated: ExtendedNodeDTO) => void;
  onRequestRevoke: (node: ExtendedNodeDTO) => void;
  onStartTroubleshoot: (node: ExtendedNodeDTO) => void;
  onRequestUpgrade?: (node: ExtendedNodeDTO) => void;
  onCancelUpgrade?: (upgradeId: string, node: ExtendedNodeDTO) => Promise<void>;
}

export const NodeDrawer: React.FC<NodeDrawerProps> = ({
  node,
  initialTab,
  allNodesById,
  heartbeatHistory,
  systemVersion,
  onClose,
  onSelectNode,
  onNodeUpdated,
  onRequestRevoke,
  onStartTroubleshoot,
  onRequestUpgrade,
  onCancelUpgrade,
}) => {
  const navigate = useNavigate();
  const sseNodesById = useSSEStore((s) => s.nodesById);
  const sseUpgradesByNodeId = useSSEStore((s) => s.upgradesByNodeId);

  const [activeTab, setActiveTab] = useState<NodeDrawerTab>(initialTab);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailNode, setDetailNode] = useState<ExtendedNodeDTO | null>(node);
  const [downstreamNodes, setDownstreamNodes] = useState<ExtendedNodeDTO[]>([]);
  const [copiedId, setCopiedId] = useState(false);
  const [latestNodeUpgrade, setLatestNodeUpgrade] =
    useState<AgentUpgradeDTO | null>(null);
  const [cancelingUpgrade, setCancelingUpgrade] = useState(false);
  const [manualServerUrl, setManualServerUrl] = useState("");
  const [copiedManualCmd, setCopiedManualCmd] = useState(false);
  const [copiedBakCmd, setCopiedBakCmd] = useState(false);

  // Inline Name & Tags editing state (Overview tab)
  const [editingMeta, setEditingMeta] = useState(false);
  const [draftName, setDraftName] = useState("");
  const [draftTagsInput, setDraftTagsInput] = useState("");
  const [savingMeta, setSavingMeta] = useState(false);
  const [metaFeedback, setMetaFeedback] = useState<{
    type: "success" | "error";
    text: string;
  } | null>(null);

  // Node Context Markdown Editor state (Context tab)
  const [editorMode, setEditorMode] = useState<EditorMode>("split");
  const [contextDraft, setContextDraft] = useState("");
  const [savingContext, setSavingContext] = useState(false);
  const [contextFeedback, setContextFeedback] = useState<{
    type: "success" | "error";
    text: string;
  } | null>(null);

  // Recent 20 Command History state (History tab)
  const [historyItems, setHistoryItems] = useState<CommandExecutionDTO[]>([]);
  const [historyLoading, setHistoryLoading] = useState(false);
  const [historyError, setHistoryError] = useState<string | null>(null);
  // SEC-15: Explicit opt-in only for --skip-sig-verify in manual upgrade block (always false by default).
  const [allowUnsignedManualUpgrade, setAllowUnsignedManualUpgrade] =
    useState(false);

  // Sync tab when drawer opens or switches target
  useEffect(() => {
    setActiveTab(initialTab);
    setAllowUnsignedManualUpgrade(false);
  }, [initialTab, node?.id]);

  // R-13: Automatically clear unsigned opt-in whenever hosted release metadata
  // transitions from unsigned to signed (or unready) so hidden state never emits
  // `--skip-sig-verify`.
  const isSignedOrNotReady = !systemVersion?.agent_releases.ready || Boolean(systemVersion.agent_releases.signed);
  useEffect(() => {
    if (isSignedOrNotReady) {
      setAllowUnsignedManualUpgrade(false);
    }
  }, [isSignedOrNotReady]);

  // ESC to close
  useEffect(() => {
    if (!node) return undefined;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [node, onClose]);

  // Load full node detail + downstream nodes via `api.nodes.get(id)`
  const loadNodeDetail = useCallback(
    async (nodeId: string, signal?: AbortSignal) => {
      setDetailLoading(true);
      try {
        const res = await api.nodes.get(nodeId, signal);
        if (signal?.aborted) return;
        const fetched = (res.node ?? res) as ExtendedNodeDTO;
        setDetailNode(fetched);
        setDownstreamNodes((res.downstream_nodes ?? []) as ExtendedNodeDTO[]);
        setContextDraft(fetched.node_context ?? "");
        setDraftName(fetched.name ?? "");
        setDraftTagsInput((fetched.tags ?? []).join(", "));
      } catch (err) {
        if (
          signal?.aborted ||
          (err instanceof DOMException && err.name === "AbortError")
        ) {
          return;
        }
        // Keep prop node as fallback
      } finally {
        if (!signal?.aborted) {
          setDetailLoading(false);
        }
      }
    },
    []
  );

  useEffect(() => {
    if (!node) {
      setDetailNode(null);
      setDownstreamNodes([]);
      setEditingMeta(false);
      setMetaFeedback(null);
      setContextFeedback(null);
      return undefined;
    }

    setDetailNode(node);
    setContextDraft(node.node_context ?? "");
    setDraftName(node.name ?? "");
    setDraftTagsInput((node.tags ?? []).join(", "));
    setEditingMeta(false);
    setMetaFeedback(null);
    setContextFeedback(null);

    const controller = new AbortController();
    void loadNodeDetail(node.id, controller.signal);

    // Load latest upgrade task for this node (for failure/rollback/timeout diagnostics)
    // and resolved agent_server_url for inline manual `--upgrade-only` command block.
    setLatestNodeUpgrade(null);
    setCopiedManualCmd(false);
    setCopiedBakCmd(false);
    api.upgrades
      .list({ node_id: node.id, limit: 1 }, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setLatestNodeUpgrade(res.upgrades?.[0] ?? null);
        }
      })
      .catch(() => {
        // Non-blocking
      });

    const browserOrigin =
      typeof window !== "undefined" ? window.location.origin : "";
    const initialUrl = resolveDefaultAgentServerUrl({ browserOrigin }).url;
    setManualServerUrl(initialUrl);
    api.settings
      .get(controller.signal)
      .then((settings) => {
        if (controller.signal.aborted) return;
        const resolved = resolveDefaultAgentServerUrl({
          savedDefault: settings.agent_server_url,
          envDefault: settings.env_default_agent_server_url,
          browserOrigin,
        });
        setManualServerUrl(resolved.url);
      })
      .catch(() => {
        // Fallback already set
      });

    return () => controller.abort();
  }, [node?.id, loadNodeDetail]);

  // Keep detailNode refreshed if parent node changes (e.g., after revoke)
  useEffect(() => {
    if (!node) return;
    setDetailNode((prev) => {
      if (!prev || prev.id !== node.id) return node;
      return {
        ...prev,
        ...node,
        transport: prev.transport ?? node.transport,
        revoked: node.revoked ?? prev.revoked,
      };
    });
  }, [node]);

  // Load recent 20 commands when History tab is active
  const loadHistory = useCallback(
    async (nodeId: string, signal?: AbortSignal) => {
      setHistoryLoading(true);
      setHistoryError(null);
      try {
        const res = await api.audit.list({ node_id: nodeId, limit: 20 }, signal);
        if (signal?.aborted) return;
        setHistoryItems(res.items ?? []);
      } catch (err) {
        if (
          signal?.aborted ||
          (err instanceof DOMException && err.name === "AbortError")
        ) {
          return;
        }
        setHistoryError(
          err instanceof APIError ? err.message : "加载近期命令历史失败"
        );
      } finally {
        if (!signal?.aborted) {
          setHistoryLoading(false);
        }
      }
    },
    []
  );

  useEffect(() => {
    if (!node || activeTab !== "history") return undefined;
    const controller = new AbortController();
    void loadHistory(node.id, controller.signal);
    return () => controller.abort();
  }, [node?.id, activeTab, loadHistory]);

  const effectiveNode = useMemo(() => {
    if (!detailNode) return null;
    return mergeNodeWithSSE(
      detailNode,
      sseNodesById[detailNode.id],
      sseUpgradesByNodeId[detailNode.id]
    );
  }, [detailNode, sseNodesById, sseUpgradesByNodeId]);

  const mergedDownstream = useMemo(() => {
    return downstreamNodes.map((child) =>
      mergeNodeWithSSE(
        child,
        sseNodesById[child.id],
        sseUpgradesByNodeId[child.id]
      )
    );
  }, [downstreamNodes, sseNodesById, sseUpgradesByNodeId]);

  if (!node || !effectiveNode) return null;

  const availability = getDisplayAvailability(effectiveNode);
  const statusMeta = getNodeStatusMeta(availability);
  const metrics = extractNodeMetrics(effectiveNode.metrics);
  const relayMode = isRelayNode(effectiveNode);
  const upstreamRelay = effectiveNode.via_relay_node_id
    ? allNodesById[effectiveNode.via_relay_node_id]
    : undefined;

  const savedContext = effectiveNode.node_context ?? "";
  const contextDirty = contextDraft !== savedContext;
  const runeCount = countRunes(contextDraft);
  const runeExceeded = runeCount > MAX_CONTEXT_RUNES;

  const handleCopyNodeId = async () => {
    const ok = await copyToClipboard(effectiveNode.id);
    if (ok) {
      setCopiedId(true);
      window.setTimeout(() => setCopiedId(false), 1800);
    }
  };

  const handleSaveMeta = async () => {
    const trimmedName = draftName.trim();
    if (!trimmedName) {
      setMetaFeedback({ type: "error", text: "节点名称不能为空" });
      return;
    }
    setSavingMeta(true);
    setMetaFeedback(null);
    try {
      const nextTags = parseTagsInput(draftTagsInput);
      const updated = (await api.nodes.update(effectiveNode.id, {
        name: trimmedName,
        tags: nextTags,
      })) as ExtendedNodeDTO;
      setDetailNode((prev) => ({ ...(prev ?? updated), ...updated }));
      onNodeUpdated(updated);
      setEditingMeta(false);
      setMetaFeedback({ type: "success", text: "节点名称与标签已更新" });
    } catch (err) {
      setMetaFeedback({
        type: "error",
        text: err instanceof APIError ? err.message : "保存失败，请重试",
      });
    } finally {
      setSavingMeta(false);
    }
  };

  const handleInsertTemplate = () => {
    setContextFeedback(null);
    if (!contextDraft.trim()) {
      setContextDraft(NODE_CONTEXT_TEMPLATE);
    } else {
      setContextDraft(`${contextDraft.trimEnd()}\n\n${NODE_CONTEXT_TEMPLATE}`);
    }
  };

  const handleSaveContext = async () => {
    if (runeExceeded) {
      setContextFeedback({
        type: "error",
        text: `环境备忘超出 ${MAX_CONTEXT_RUNES} 字符上限，请精简后再保存`,
      });
      return;
    }
    setSavingContext(true);
    setContextFeedback(null);
    try {
      const updated = (await api.nodes.update(effectiveNode.id, {
        node_context: contextDraft,
      })) as ExtendedNodeDTO;
      setDetailNode((prev) => ({ ...(prev ?? updated), ...updated }));
      onNodeUpdated(updated);
      setContextFeedback({
        type: "success",
        text: "Node Context 已保存，后续排障将自动注入 AI 上下文",
      });
    } catch (err) {
      setContextFeedback({
        type: "error",
        text: err instanceof APIError ? err.message : "保存环境备忘失败",
      });
    } finally {
      setSavingContext(false);
    }
  };

  const connectModeText =
    effectiveNode.connect_mode === "relay"
      ? `经由 ${upstreamRelay?.name || effectiveNode.via_relay_node_id || "未知中继"} 中继`
      : effectiveNode.connect_mode === "proxy"
        ? "标准代理（HTTP/SOCKS5）"
        : "直连中心端";

  const transportText =
    effectiveNode.transport === "long_poll"
      ? "HTTPS Long-Poll（降级回落）"
      : effectiveNode.transport === "wss"
        ? "WSS 双向长连接"
        : effectiveNode.connected
          ? "已建立连接"
          : "未连接";

  const versionComparison = classifyNodeVersion(
    effectiveNode,
    systemVersion?.agent_releases,
    systemVersion?.server.version
  );
  const versionToneStyle = SEMANTIC_STYLES[versionComparison.tone];
  const hasSelfUpdateCap = Array.isArray(effectiveNode.capabilities)
    ? effectiveNode.capabilities.includes("self_update_v1")
    : false;
  const selfUpdateInfo = effectiveNode.self_update ?? null;
  const runtimeModeLabel =
    selfUpdateInfo?.runtime_mode === "systemd"
      ? "systemd 托管"
      : selfUpdateInfo?.runtime_mode === "container"
        ? "容器环境"
        : selfUpdateInfo?.runtime_mode === "standalone"
          ? "独立进程"
          : "未上报";
  const verifySigLabel =
    selfUpdateInfo?.verify_release_sig === "server_only"
      ? "server_only（仅中心端签名）"
      : selfUpdateInfo?.verify_release_sig === "strict"
        ? "strict（强制离线发布公钥）"
        : hasSelfUpdateCap
          ? "strict（默认）"
          : "未上报";

  return (
    <div
      className="fixed inset-0 z-40 flex justify-end"
      role="dialog"
      aria-modal="true"
      aria-label={`节点详情抽屉: ${effectiveNode.name}`}
      data-testid="node-detail-drawer"
    >
      {/* Backdrop */}
      <div
        className="fixed inset-0 bg-slate-950/65 backdrop-blur-[2px]"
        onClick={onClose}
      />

      {/* Slide-over Panel (560px desktop / full-width mobile) */}
      <aside className="relative z-10 flex h-full w-full max-w-full flex-col border-l border-border bg-card shadow-2xl md:w-[560px]">
        {/* Header */}
        <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="truncate font-mono text-base font-bold text-foreground">
                {effectiveNode.name}
              </h2>
              <span
                className={cn(
                  "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium",
                  availability === "offline"
                    ? SEMANTIC_STYLES.slate.badge
                    : statusMeta.style.badge
                )}
              >
                {availability === "relay_lost" ? (
                  <Unlink className="h-3 w-3" />
                ) : (
                  <span
                    className={cn(
                      "h-1.5 w-1.5 rounded-full",
                      availability === "offline"
                        ? SEMANTIC_STYLES.slate.dot
                        : statusMeta.style.dot,
                      availability === "running" && "animate-pulse"
                    )}
                  />
                )}
                <span>{statusMeta.label}</span>
              </span>
              {relayMode && (
                <span
                  className={cn(
                    "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                    SEMANTIC_STYLES.blue.badge
                  )}
                >
                  <Radio className="h-3 w-3" />
                  <span>
                    中继节点 (承载{" "}
                    {Math.max(
                      effectiveNode.downstream_count ?? 0,
                      mergedDownstream.length
                    )}{" "}
                    台)
                  </span>
                </span>
              )}
              {effectiveNode.revoked && (
                <span
                  className={cn(
                    "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                    SEMANTIC_STYLES.rose.badge
                  )}
                >
                  <KeyRound className="h-3 w-3" />
                  <span>凭证已吊销</span>
                </span>
              )}
            </div>

            <div className="mt-1 flex flex-wrap items-center gap-2 font-mono text-[11px] text-muted-foreground">
              <button
                type="button"
                onClick={() => void handleCopyNodeId()}
                title="复制节点 ID"
                className="inline-flex items-center gap-1 rounded hover:text-foreground"
              >
                <span>{effectiveNode.id}</span>
                {copiedId ? (
                  <Check className="h-3 w-3 text-emerald-500" />
                ) : (
                  <Copy className="h-3 w-3" />
                )}
              </button>
              {effectiveNode.internal_ip && (
                <>
                  <span>·</span>
                  <span>内网 {effectiveNode.internal_ip}</span>
                </>
              )}
              {effectiveNode.public_ip && (
                <>
                  <span>·</span>
                  <span>出口 {effectiveNode.public_ip}</span>
                </>
              )}
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-1.5">
            <Button
              type="button"
              size="sm"
              onClick={() => onStartTroubleshoot(effectiveNode)}
              className="min-h-[44px] sm:min-h-[32px]"
            >
              <Play className="h-3.5 w-3.5" />
              <span className="hidden sm:inline">发起排障</span>
            </Button>
            <button
              type="button"
              onClick={onClose}
              aria-label="关闭节点详情抽屉"
              className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground sm:min-h-[32px] sm:min-w-[32px]"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>

        {/* Drawer Tabs */}
        <div
          className="grid grid-cols-3 border-b border-border bg-muted/30 px-2 pt-1.5"
          role="tablist"
        >
          {(
            [
              { key: "overview", label: "概览与拓扑", icon: Server },
              { key: "context", label: "环境备忘", icon: FileText },
              { key: "history", label: "近期命令历史", icon: History },
            ] as const
          ).map(({ key, label, icon: Icon }) => (
            <button
              key={key}
              type="button"
              role="tab"
              aria-selected={activeTab === key}
              data-testid={`drawer-tab-${key}`}
              onClick={() => setActiveTab(key)}
              className={cn(
                "inline-flex min-h-[44px] items-center justify-center gap-1.5 border-b-2 px-2 py-2 text-xs font-medium transition-colors sm:min-h-[38px]",
                activeTab === key
                  ? "border-primary text-primary"
                  : "border-transparent text-muted-foreground hover:text-foreground"
              )}
            >
              <Icon className="h-3.5 w-3.5 shrink-0" />
              <span className="truncate">{label}</span>
              {key === "context" && contextDirty && (
                <span
                  className="h-1.5 w-1.5 rounded-full bg-amber-500"
                  title="有未保存更改"
                />
              )}
            </button>
          ))}
        </div>

        {/* Drawer Body */}
        <div className="min-h-0 flex-1 overflow-y-auto p-4 sm:p-5">
          {activeTab === "overview" && (
            <div className="space-y-4">
              {/* Inline Name & Tags Editor */}
              <div className="rounded-xl border border-border bg-background/60 p-3.5">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs font-semibold text-foreground">
                    基础标识与标签
                  </span>
                  {!editingMeta && (
                    <button
                      type="button"
                      onClick={() => {
                        setDraftName(effectiveNode.name);
                        setDraftTagsInput((effectiveNode.tags ?? []).join(", "));
                        setMetaFeedback(null);
                        setEditingMeta(true);
                      }}
                      data-testid="drawer-edit-meta-btn"
                      className="inline-flex items-center gap-1 rounded px-2 py-1 text-[11px] font-medium text-primary hover:bg-primary/10"
                    >
                      <Edit3 className="h-3 w-3" />
                      <span>编辑名称/标签</span>
                    </button>
                  )}
                </div>

                {editingMeta ? (
                  <div className="mt-3 space-y-2.5">
                    <div className="space-y-1">
                      <label
                        htmlFor="drawer-edit-name"
                        className="block text-[11px] text-muted-foreground"
                      >
                        节点名称
                      </label>
                      <input
                        id="drawer-edit-name"
                        type="text"
                        value={draftName}
                        onChange={(e) => setDraftName(e.target.value)}
                        className="w-full rounded-md border border-input bg-card px-2.5 py-1.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                    <div className="space-y-1">
                      <label
                        htmlFor="drawer-edit-tags"
                        className="block text-[11px] text-muted-foreground"
                      >
                        标签（逗号或空格分隔）
                      </label>
                      <input
                        id="drawer-edit-tags"
                        type="text"
                        value={draftTagsInput}
                        onChange={(e) => setDraftTagsInput(e.target.value)}
                        placeholder="prod, db, relay"
                        className="w-full rounded-md border border-input bg-card px-2.5 py-1.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                    <div className="flex justify-end gap-2 pt-1">
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        disabled={savingMeta}
                        onClick={() => setEditingMeta(false)}
                        className="min-h-[44px] sm:min-h-[32px]"
                      >
                        取消
                      </Button>
                      <Button
                        type="button"
                        size="sm"
                        disabled={savingMeta}
                        onClick={() => void handleSaveMeta()}
                        data-testid="drawer-save-meta-btn"
                        className="min-h-[44px] sm:min-h-[32px]"
                      >
                        {savingMeta ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Save className="h-3.5 w-3.5" />
                        )}
                        <span>保存</span>
                      </Button>
                    </div>
                  </div>
                ) : (
                  <div className="mt-2 flex flex-wrap items-center gap-1.5">
                    {(effectiveNode.tags ?? []).length > 0 ? (
                      effectiveNode.tags.map((tag) => (
                        <span
                          key={tag}
                          className="rounded-md border border-border bg-muted/70 px-2 py-0.5 font-mono text-[11px] text-foreground"
                        >
                          #{tag}
                        </span>
                      ))
                    ) : (
                      <span className="text-xs text-muted-foreground">
                        未设置标签
                      </span>
                    )}
                  </div>
                )}

                {metaFeedback && (
                  <div
                    className={cn(
                      "mt-2.5 rounded-md border px-2.5 py-1.5 text-[11px]",
                      metaFeedback.type === "success"
                        ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-600 dark:text-emerald-300"
                        : "border-rose-500/35 bg-rose-500/10 text-rose-600 dark:text-rose-300"
                    )}
                  >
                    {metaFeedback.text}
                  </div>
                )}
              </div>

              {/* System & Network Details Grid */}
              <div className="rounded-xl border border-border bg-background/60 p-3.5">
                <div className="mb-2.5 flex items-center justify-between">
                  <span className="text-xs font-semibold text-foreground">
                    系统与连接元数据
                  </span>
                  {detailLoading && (
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-muted-foreground" />
                  )}
                </div>
                <dl className="grid grid-cols-1 gap-x-4 gap-y-2.5 text-xs sm:grid-cols-2">
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      OS / 内核 / 架构
                    </dt>
                    <dd className="mt-0.5 break-words font-mono text-foreground">
                      {effectiveNode.os_info || "--"}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      接入方式
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {connectModeText}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      传输通道
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {transportText}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      内网 IP / 出口 IP
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {effectiveNode.internal_ip || "--"} /{" "}
                      {effectiveNode.public_ip || "--"}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      Load (1m) / Uptime
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {metrics.load1m !== undefined
                        ? metrics.load1m.toFixed(2)
                        : "--"}{" "}
                      · {formatUptime(metrics.uptimeSec)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      最近心跳 / 创建时间
                    </dt>
                    <dd className="mt-0.5 font-mono text-[11px] text-foreground">
                      {formatRelativeTime(effectiveNode.last_heartbeat_at)} ·{" "}
                      {formatDateTime(effectiveNode.created_at)}
                    </dd>
                  </div>
                </dl>
              </div>

              {/* Agent Version & Remote Upgrade Section */}
              <div
                data-testid="drawer-agent-version-section"
                className="rounded-xl border border-border bg-background/60 p-3.5"
              >
                <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-1.5 text-xs font-semibold text-foreground">
                    <Package className="h-3.5 w-3.5 text-primary" aria-hidden="true" />
                    <span>Agent 版本与远程升级</span>
                  </div>
                  <span
                    data-testid="drawer-version-status-badge"
                    className={cn(
                      "inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-medium",
                      versionToneStyle.badge
                    )}
                  >
                    {versionComparison.label}
                  </span>
                </div>

                <dl className="grid grid-cols-1 gap-x-4 gap-y-2.5 text-xs sm:grid-cols-2">
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      当前 Agent 版本 / Commit
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {formatVersionDisplay(effectiveNode.agent_version)}
                      {effectiveNode.agent_commit
                        ? ` (${effectiveNode.agent_commit})`
                        : ""}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      目标对照版本
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {versionComparison.targetVersion
                        ? formatVersionDisplay(versionComparison.targetVersion)
                        : "--"}
                      {systemVersion?.agent_releases.ready
                        ? " · 托管资产"
                        : systemVersion?.server.version
                          ? " · 中央端基线"
                          : ""}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      平台 / 架构
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {effectiveNode.os_name || effectiveNode.arch
                        ? `${effectiveNode.os_name || "linux"}/${effectiveNode.arch || "unknown"}`
                        : "--"}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      运行形态
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {runtimeModeLabel}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      本地发布验签策略
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {verifySigLabel}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11px] text-muted-foreground">
                      远程自更新能力
                    </dt>
                    <dd className="mt-0.5 font-mono text-foreground">
                      {!hasSelfUpdateCap
                        ? "未上报 self_update_v1"
                        : selfUpdateInfo && !selfUpdateInfo.supported
                          ? `已禁用 (${selfUpdateInfo.reason || "受限"})`
                          : "支持 self_update_v1"}
                    </dd>
                  </div>
                </dl>

                <div
                  className={cn(
                    "mt-3 rounded-lg border px-2.5 py-2 text-[11px] leading-relaxed",
                    versionToneStyle.bg,
                    versionToneStyle.border,
                    versionToneStyle.text
                  )}
                >
                  {selfUpdateInfo && !selfUpdateInfo.supported
                    ? formatSelfUpdateReason(selfUpdateInfo.reason)
                    : versionComparison.detail}
                </div>

                {/* Live Active Upgrade Progress & Cancel Control */}
                {(() => {
                  const sseUpgrade = sseUpgradesByNodeId[effectiveNode.id];
                  const activeUpgrade = effectiveNode.active_upgrade ?? null;
                  const effectiveUpgrade = activeUpgrade
                    ? {
                        upgradeId: activeUpgrade.upgrade_id,
                        status: activeUpgrade.status,
                        progressPct: activeUpgrade.progress_pct,
                        targetVersion: activeUpgrade.target_version,
                        errorCode: activeUpgrade.error_code,
                        errorMessage: activeUpgrade.error_message,
                      }
                    : sseUpgrade
                      ? {
                          upgradeId: sseUpgrade.upgradeId,
                          status: sseUpgrade.status,
                          progressPct: sseUpgrade.progressPct,
                          targetVersion: sseUpgrade.targetVersion,
                          errorCode: sseUpgrade.errorCode,
                          errorMessage: sseUpgrade.errorMessage,
                        }
                      : latestNodeUpgrade
                        ? {
                            upgradeId: latestNodeUpgrade.id,
                            status: latestNodeUpgrade.status,
                            progressPct: latestNodeUpgrade.progress_pct,
                            targetVersion: latestNodeUpgrade.target_version,
                            errorCode: latestNodeUpgrade.error_code,
                            errorMessage: latestNodeUpgrade.error_message,
                          }
                        : null;

                  const hasActiveUpgrade = Boolean(
                    effectiveUpgrade && isUpgradeStatusActive(effectiveUpgrade.status)
                  );
                  const isErrorOutcome = Boolean(
                    effectiveUpgrade &&
                      (effectiveUpgrade.status === "failed" ||
                        effectiveUpgrade.status === "rolled_back" ||
                        effectiveUpgrade.status === "timeout")
                  );
                  const errorDiag = isErrorOutcome && effectiveUpgrade
                    ? formatUpgradeErrorDiagnosis(
                        effectiveUpgrade.errorCode,
                        effectiveUpgrade.errorMessage
                      )
                    : null;
                  const canTriggerRemote =
                    !hasActiveUpgrade &&
                    effectiveNode.status === "online" &&
                    !effectiveNode.revoked &&
                    versionComparison.status === "upgradable" &&
                    Boolean(onRequestUpgrade);

                  const needsManualCmd =
                    versionComparison.status === "legacy_manual" ||
                    versionComparison.status === "self_update_disabled" ||
                    Boolean(selfUpdateInfo && !selfUpdateInfo.supported);
                  const detectedArch = (effectiveNode.arch ?? "").trim().toLowerCase();
                  const isUnsignedHostedRelease = Boolean(
                    systemVersion?.agent_releases.ready &&
                      !systemVersion.agent_releases.signed
                  );
                  const manualCmdRes = needsManualCmd && manualServerUrl
                    ? buildManualUpgradeCommand({
                        serverUrl: manualServerUrl,
                        arch:
                          detectedArch === "amd64" || detectedArch === "arm64"
                            ? detectedArch
                            : "auto",
                        allowHttp: manualServerUrl.startsWith("http://"),
                        // SEC-15 / R-13: Only emit --skip-sig-verify when BOTH release is unsigned AND user explicitly opted in.
                        skipSigVerify: isUnsignedHostedRelease && allowUnsignedManualUpgrade,
                      })
                    : null;

                  return (
                    <div className="mt-3 space-y-3 border-t border-border/70 pt-3">
                      {hasActiveUpgrade && effectiveUpgrade && (
                        <div className="rounded-lg border border-blue-500/35 bg-blue-500/5 p-2.5">
                          <UpgradeProgressBadge
                            nodeId={effectiveNode.id}
                            status={effectiveUpgrade.status}
                            progressPct={effectiveUpgrade.progressPct}
                            targetVersion={effectiveUpgrade.targetVersion}
                            showCancelButton={Boolean(onCancelUpgrade)}
                            cancelingRequest={cancelingUpgrade}
                            onCancel={
                              onCancelUpgrade
                                ? () => {
                                    setCancelingUpgrade(true);
                                    void Promise.resolve(
                                      onCancelUpgrade(
                                        effectiveUpgrade.upgradeId,
                                        effectiveNode
                                      )
                                    ).finally(() => setCancelingUpgrade(false));
                                  }
                                : undefined
                            }
                          />
                        </div>
                      )}

                      {canTriggerRemote && (
                        <div className="flex flex-wrap items-center gap-2">
                          <Button
                            type="button"
                            size="sm"
                            onClick={() => onRequestUpgrade?.(effectiveNode)}
                            data-testid="drawer-start-upgrade-btn"
                            className="min-h-[44px] sm:min-h-[34px]"
                          >
                            <ArrowUpCircle className="h-3.5 w-3.5" />
                            <span>
                              一键升级至{" "}
                              {formatVersionDisplay(versionComparison.targetVersion)}
                            </span>
                          </Button>
                          <button
                            type="button"
                            onClick={() => {
                              onClose();
                              navigate("/audit?tab=upgrades");
                            }}
                            className="text-xs font-medium text-primary hover:underline"
                          >
                            查看升级审计记录
                          </button>
                        </div>
                      )}

                      {isErrorOutcome && effectiveUpgrade && errorDiag && (
                        <div
                          data-testid="drawer-upgrade-error-box"
                          className={cn(
                            "space-y-2 rounded-lg border p-3 text-xs",
                            effectiveUpgrade.status === "rolled_back"
                              ? "border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-200"
                              : "border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                          )}
                        >
                          <div className="flex flex-wrap items-center justify-between gap-1.5 font-semibold">
                            <span>
                              最近一次升级
                              {effectiveUpgrade.status === "rolled_back"
                                ? "已自动回滚"
                                : effectiveUpgrade.status === "timeout"
                                  ? "验证超时"
                                  : "失败"}
                              {effectiveUpgrade.errorCode
                                ? ` · ${effectiveUpgrade.errorCode}`
                                : ""}
                            </span>
                            <span className="font-mono text-[10px] opacity-80">
                              → {formatVersionDisplay(effectiveUpgrade.targetVersion)}
                            </span>
                          </div>
                          <p className="text-[11px] leading-relaxed">
                            {errorDiag.title}
                          </p>
                          {errorDiag.detail && (
                            <p className="font-mono text-[11px] opacity-85 break-all">
                              {errorDiag.detail}
                            </p>
                          )}

                          {(effectiveUpgrade.status === "timeout" ||
                            errorDiag.showBakRollback) && (
                            <div className="space-y-1.5 pt-1">
                              <div className="flex items-center justify-between gap-2 text-[11px] font-medium">
                                <span>.bak 手动回滚命令：</span>
                                <button
                                  type="button"
                                  onClick={() => {
                                    void copyToClipboard(
                                      MANUAL_BAK_ROLLBACK_COMMAND
                                    ).then((ok) => {
                                      if (ok) {
                                        setCopiedBakCmd(true);
                                        window.setTimeout(
                                          () => setCopiedBakCmd(false),
                                          1800
                                        );
                                      }
                                    });
                                  }}
                                  data-testid="drawer-copy-bak-cmd"
                                  className="inline-flex min-h-[32px] items-center gap-1 rounded border border-current/30 bg-background/60 px-2 py-0.5 text-[11px] hover:bg-background"
                                >
                                  {copiedBakCmd ? (
                                    <Check className="h-3 w-3 text-emerald-500" />
                                  ) : (
                                    <Copy className="h-3 w-3" />
                                  )}
                                  <span>{copiedBakCmd ? "已复制" : "复制回滚命令"}</span>
                                </button>
                              </div>
                              {isUnsignedHostedRelease && (
                            <div className="space-y-1.5 rounded-md border border-rose-500/35 bg-rose-500/10 p-2 text-[11px] text-rose-700 dark:text-rose-300">
                              <p className="leading-relaxed">
                                当前托管发布包无官方 Ed25519 签名。命令默认强制验签；仅在确认信任自建包时手动勾选下方高危确认：
                              </p>
                              <label className="inline-flex cursor-pointer items-center gap-1.5 font-medium">
                                <input
                                  type="checkbox"
                                  checked={allowUnsignedManualUpgrade}
                                  onChange={(e) =>
                                    setAllowUnsignedManualUpgrade(e.target.checked)
                                  }
                                  data-testid="drawer-skip-sig-checkbox"
                                  className="h-3.5 w-3.5 rounded border-input accent-rose-600"
                                />
                                <span>高危确认：附加 --skip-sig-verify（跳过 Ed25519 验签）</span>
                              </label>
                            </div>
                          )}
                          <div className="overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                                <pre className="whitespace-pre font-mono text-[11px]">
                                  <code>{MANUAL_BAK_ROLLBACK_COMMAND}</code>
                                </pre>
                              </div>
                            </div>
                          )}
                        </div>
                      )}

                      {manualCmdRes?.ok && (
                        <div
                          data-testid="drawer-manual-upgrade-block"
                          className="space-y-1.5 rounded-lg border border-border bg-muted/30 p-2.5"
                        >
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <span className="inline-flex items-center gap-1.5 text-[11px] font-semibold text-foreground">
                              <Terminal className="h-3.5 w-3.5 text-amber-500" />
                              <span>手动原地升级命令（保留现有配置）</span>
                            </span>
                            <button
                              type="button"
                              onClick={() => {
                                void copyToClipboard(manualCmdRes.command).then(
                                  (ok) => {
                                    if (ok) {
                                      setCopiedManualCmd(true);
                                      window.setTimeout(
                                        () => setCopiedManualCmd(false),
                                        1800
                                      );
                                    }
                                  }
                                );
                              }}
                              data-testid="drawer-copy-manual-upgrade-cmd"
                              className="inline-flex min-h-[32px] items-center gap-1 rounded border border-border bg-card px-2 py-0.5 text-[11px] font-medium text-foreground hover:bg-accent"
                            >
                              {copiedManualCmd ? (
                                <Check className="h-3 w-3 text-emerald-500" />
                              ) : (
                                <Copy className="h-3 w-3" />
                              )}
                              <span>{copiedManualCmd ? "已复制" : "一键复制"}</span>
                            </button>
                          </div>
                          {isUnsignedHostedRelease && (
                            <div className="space-y-1.5 rounded-md border border-rose-500/35 bg-rose-500/10 p-2 text-[11px] text-rose-700 dark:text-rose-300">
                              <p className="leading-relaxed">
                                当前托管发布包无官方 Ed25519 签名。命令默认强制验签；仅在确认信任自建包时手动勾选下方高危确认：
                              </p>
                              <label className="inline-flex cursor-pointer items-center gap-1.5 font-medium">
                                <input
                                  type="checkbox"
                                  checked={allowUnsignedManualUpgrade}
                                  onChange={(e) =>
                                    setAllowUnsignedManualUpgrade(e.target.checked)
                                  }
                                  data-testid="drawer-skip-sig-checkbox"
                                  className="h-3.5 w-3.5 rounded border-input accent-rose-600"
                                />
                                <span>高危确认：附加 --skip-sig-verify（跳过 Ed25519 验签）</span>
                              </label>
                            </div>
                          )}
                          <div className="overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                            <pre className="whitespace-pre font-mono text-[11px]">
                              <code>{manualCmdRes.command}</code>
                            </pre>
                          </div>
                        </div>
                      )}
                    </div>
                  );
                })()}
              </div>

              {/* Real-Time Telemetry + Sparkline */}
              <div className="space-y-3 rounded-xl border border-border bg-background/60 p-3.5">
                <div className="flex items-center justify-between">
                  <span className="text-xs font-semibold text-foreground">
                    实时资源监控
                  </span>
                  {metrics.runningTasks.length > 0 && (
                    <span
                      className={cn(
                        "inline-flex items-center gap-1 rounded-full px-2 py-0.5 font-mono text-[10px]",
                        SEMANTIC_STYLES.blue.badge
                      )}
                    >
                      <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-blue-500" />
                      正在执行 {metrics.runningTasks.length} 个任务
                    </span>
                  )}
                </div>
                <NodeMetricsBars
                  metrics={metrics}
                  lastHeartbeatAt={effectiveNode.last_heartbeat_at}
                  compact={false}
                />
                <HeartbeatSparkline
                  samples={heartbeatHistory}
                  currentMetrics={metrics}
                />
              </div>

              {/* Upstream Relay Link (if downstream node) */}
              {effectiveNode.via_relay_node_id && (
                <div
                  className={cn(
                    "rounded-xl border p-3.5",
                    availability === "relay_lost"
                      ? "border-amber-500/45 bg-amber-500/10"
                      : "border-border bg-background/60"
                  )}
                >
                  <div className="flex items-center justify-between gap-2">
                    <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
                      <Network
                        className={cn(
                          "h-4 w-4",
                          availability === "relay_lost"
                            ? "text-amber-500"
                            : "text-blue-500"
                        )}
                      />
                      <span>上游中继拓扑</span>
                    </div>
                    {upstreamRelay && (
                      <button
                        type="button"
                        onClick={() => onSelectNode(upstreamRelay.id, "overview")}
                        className="text-[11px] font-medium text-primary hover:underline"
                      >
                        查看中继节点
                      </button>
                    )}
                  </div>
                  <div className="mt-2 text-xs text-muted-foreground">
                    本节点通过上游中继{" "}
                    <span className="font-mono font-semibold text-foreground">
                      {upstreamRelay?.name || effectiveNode.via_relay_node_id}
                    </span>
                    {upstreamRelay?.relay_listen_addr
                      ? ` (${upstreamRelay.relay_listen_addr})`
                      : ""}{" "}
                    透传 TLS 连入中心端。
                    {availability === "relay_lost" && (
                      <span className="mt-1 block font-medium text-amber-600 dark:text-amber-300">
                        上游中继当前离线，导致下游链路级联失联，请优先恢复上游中继。
                      </span>
                    )}
                  </div>
                </div>
              )}

              {/* Downstream Mounted Nodes (if relay node) */}
              {relayMode && (
                <div
                  data-testid="drawer-downstream-nodes"
                  className="rounded-xl border border-blue-500/35 bg-blue-500/5 p-3.5"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
                      <Radio className="h-4 w-4 text-blue-500" />
                      <span>
                        下游挂载节点（{mergedDownstream.length} 台）
                      </span>
                    </div>
                    {effectiveNode.relay_listen_addr && (
                      <span className="rounded border border-blue-500/30 bg-blue-500/10 px-2 py-0.5 font-mono text-[11px] text-blue-600 dark:text-blue-300">
                        监听 {effectiveNode.relay_listen_addr}
                      </span>
                    )}
                  </div>

                  {mergedDownstream.length === 0 ? (
                    <p className="mt-2.5 text-xs text-muted-foreground">
                      当前暂无挂载到此中继的下游节点。可在「添加节点 → 离线 / 手动配置」中选择本节点作为上游中继。
                    </p>
                  ) : (
                    <div className="mt-3 space-y-2">
                      {mergedDownstream.map((child) => {
                        const childAvail = getDisplayAvailability(child);
                        const childMeta = getNodeStatusMeta(childAvail);
                        return (
                          <button
                            key={child.id}
                            type="button"
                            onClick={() => onSelectNode(child.id, "overview")}
                            className="flex w-full items-center justify-between gap-2 rounded-lg border border-border bg-card/90 px-3 py-2 text-left transition-colors hover:border-primary/50 hover:bg-accent/50"
                          >
                            <div className="min-w-0">
                              <div className="truncate font-mono text-xs font-semibold text-foreground">
                                {child.name}
                              </div>
                              <div className="truncate font-mono text-[11px] text-muted-foreground">
                                {child.internal_ip || child.id}
                              </div>
                            </div>
                            <span
                              className={cn(
                                "inline-flex shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                                childAvail === "offline"
                                  ? SEMANTIC_STYLES.slate.badge
                                  : childMeta.style.badge
                              )}
                            >
                              {childAvail === "relay_lost" ? (
                                <Unlink className="h-3 w-3" />
                              ) : (
                                <span
                                  className={cn(
                                    "h-1.5 w-1.5 rounded-full",
                                    childAvail === "offline"
                                      ? SEMANTIC_STYLES.slate.dot
                                      : childMeta.style.dot
                                  )}
                                />
                              )}
                              <span>{childMeta.label}</span>
                            </span>
                          </button>
                        );
                      })}
                    </div>
                  )}
                </div>
              )}

              {/* Bottom Red Danger Zone */}
              <div className="rounded-xl border border-rose-500/40 bg-rose-500/10 p-4">
                <div className="flex items-start gap-2.5">
                  <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-rose-500" />
                  <div className="min-w-0 flex-1">
                    <h3 className="text-xs font-semibold text-rose-600 dark:text-rose-300">
                      高危操作区：重置 / 吊销节点凭证
                    </h3>
                    <p className="mt-1 text-[11px] leading-relaxed text-muted-foreground">
                      吊销后中心端将立即销毁该节点的凭证哈希并强制踢下线，旧 Agent 将无法重连；如需恢复接入请重新签发配置。
                    </p>
                    <div className="mt-3">
                      <Button
                        type="button"
                        variant="destructive"
                        size="sm"
                        disabled={effectiveNode.revoked}
                        onClick={() => onRequestRevoke(effectiveNode)}
                        data-testid="drawer-revoke-node-btn"
                        className="min-h-[44px] sm:min-h-[34px]"
                      >
                        <KeyRound className="h-3.5 w-3.5" />
                        <span>
                          {effectiveNode.revoked
                            ? "凭证已吊销"
                            : "重置 / 吊销凭证"}
                        </span>
                      </Button>
                    </div>
                  </div>
                </div>
              </div>
            </div>
          )}

          {activeTab === "context" && (
            <div className="flex h-full flex-col space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="inline-flex rounded-lg border border-border bg-muted/40 p-0.5">
                  {(
                    [
                      { key: "edit", label: "编辑", icon: Edit3 },
                      { key: "split", label: "分屏", icon: Columns2 },
                      { key: "preview", label: "预览", icon: Eye },
                    ] as const
                  ).map(({ key, label, icon: Icon }) => (
                    <button
                      key={key}
                      type="button"
                      onClick={() => setEditorMode(key)}
                      data-testid={`context-mode-${key}`}
                      className={cn(
                        "inline-flex min-h-[44px] items-center gap-1 rounded-md px-2.5 text-xs font-medium transition-colors md:min-h-[28px]",
                        key === "split" && "hidden sm:inline-flex",
                        editorMode === key ||
                          (key === "edit" && editorMode === "split")
                          ? cn(
                              "bg-card text-foreground shadow-sm",
                              key === "edit" &&
                                editorMode === "split" &&
                                "sm:bg-transparent sm:text-muted-foreground sm:shadow-none sm:hover:text-foreground"
                            )
                          : "text-muted-foreground hover:text-foreground"
                      )}
                    >
                      <Icon className="h-3.5 w-3.5" />
                      <span>{label}</span>
                    </button>
                  ))}
                </div>

                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={handleInsertTemplate}
                  data-testid="insert-context-template-btn"
                  className="min-h-[44px] sm:min-h-[32px]"
                >
                  <Sparkles className="h-3.5 w-3.5 text-amber-500" />
                  <span>快速插入模板</span>
                </Button>
              </div>

              <p className="text-[11px] text-muted-foreground">
                Node Context 会在排障时自动注入给 AI，用于明确服务清单、日志路径、配置路径及运维禁忌（严禁触碰的红线）。
              </p>

              {/* Editor / Split / Preview Workspace */}
              <div
                className={cn(
                  "grid min-h-[300px] flex-1 gap-3",
                  editorMode === "split" ? "sm:grid-cols-2" : "grid-cols-1"
                )}
              >
                {(editorMode === "edit" || editorMode === "split") && (
                  <div className="flex flex-col">
                    <textarea
                      value={contextDraft}
                      onChange={(e) => {
                        setContextDraft(e.target.value);
                        setContextFeedback(null);
                      }}
                      data-testid="node-context-textarea"
                      placeholder="使用 Markdown 记录该节点的服务清单、核心日志路径、配置文件路径与运维禁忌..."
                      className={cn(
                        "min-h-[280px] flex-1 resize-y rounded-lg border bg-background p-3 font-mono text-xs leading-relaxed text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-1",
                        runeExceeded
                          ? "border-rose-500 focus:border-rose-500 focus:ring-rose-500"
                          : "border-input focus:border-primary focus:ring-primary"
                      )}
                    />
                  </div>
                )}

                {(editorMode === "preview" || editorMode === "split") && (
                  <div
                    data-testid="node-context-preview"
                    className={cn(
                      "min-h-[280px] overflow-y-auto rounded-lg border border-border bg-background/70 p-3",
                      editorMode === "split" && "hidden sm:block"
                    )}
                  >
                    <div className="mb-2 border-b border-border/60 pb-1 text-[10px] font-semibold uppercase tracking-wider text-muted-foreground">
                      Markdown 实时预览
                    </div>
                    <SafeMarkdown content={contextDraft} />
                  </div>
                )}
              </div>

              {/* Footer: Character Counter + Dirty Indicator + Save */}
              <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3">
                <div className="flex items-center gap-2 text-xs">
                  <span
                    data-testid="node-context-char-count"
                    className={cn(
                      "font-mono",
                      runeExceeded
                        ? "font-semibold text-rose-500"
                        : runeCount > 3600
                          ? "text-amber-500"
                          : "text-muted-foreground"
                    )}
                  >
                    {runeCount} / {MAX_CONTEXT_RUNES}
                  </span>
                  {contextDirty && (
                    <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-600 dark:text-amber-300">
                      未保存更改
                    </span>
                  )}
                </div>

                <div className="flex items-center gap-2">
                  {contextDirty && (
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      disabled={savingContext}
                      onClick={() => {
                        setContextDraft(savedContext);
                        setContextFeedback(null);
                      }}
                      className="min-h-[44px] sm:min-h-[34px]"
                    >
                      还原
                    </Button>
                  )}
                  <Button
                    type="button"
                    size="sm"
                    disabled={savingContext || runeExceeded || !contextDirty}
                    onClick={() => void handleSaveContext()}
                    data-testid="save-node-context-btn"
                    className="min-h-[44px] sm:min-h-[34px]"
                  >
                    {savingContext ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Save className="h-3.5 w-3.5" />
                    )}
                    <span>保存备忘</span>
                  </Button>
                </div>
              </div>

              {contextFeedback && (
                <div
                  role="status"
                  className={cn(
                    "rounded-lg border px-3 py-2 text-xs",
                    contextFeedback.type === "success"
                      ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-600 dark:text-emerald-300"
                      : "border-rose-500/35 bg-rose-500/10 text-rose-600 dark:text-rose-300"
                  )}
                >
                  {contextFeedback.text}
                </div>
              )}
            </div>
          )}

          {activeTab === "history" && (
            <div className="space-y-3">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs text-muted-foreground">
                  仅展示在该节点上执行的最近 20 条审计命令，点击可跳转所属排障会话
                </span>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={historyLoading}
                  onClick={() => void loadHistory(effectiveNode.id)}
                  className="min-h-[44px] shrink-0 sm:min-h-[30px]"
                >
                  <RefreshCw
                    className={cn(
                      "h-3.5 w-3.5",
                      historyLoading && "animate-spin"
                    )}
                  />
                  <span>刷新</span>
                </Button>
              </div>

              {historyError && (
                <div
                  role="alert"
                  className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 p-3 text-xs text-rose-600 dark:text-rose-300"
                >
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                  <span>{historyError}</span>
                </div>
              )}

              {historyLoading ? (
                <div className="flex flex-col items-center justify-center gap-2 py-12 text-xs text-muted-foreground">
                  <Loader2 className="h-5 w-5 animate-spin text-primary" />
                  <span>正在加载近期命令记录...</span>
                </div>
              ) : historyItems.length === 0 ? (
                <div className="flex flex-col items-center justify-center rounded-xl border border-dashed border-border py-12 text-center">
                  <History className="h-6 w-6 text-muted-foreground/60" />
                  <p className="mt-2 text-xs font-medium text-foreground">
                    该节点暂无历史命令执行记录
                  </p>
                  <p className="mt-1 text-[11px] text-muted-foreground">
                    发起一次排障会话并执行命令后，将在此按时间倒序呈现
                  </p>
                </div>
              ) : (
                <div className="space-y-2.5">
                  {historyItems.map((item) => {
                    const riskMeta = getRiskMeta(item.risk_level);
                    const triggerInfo = TRIGGER_LABELS[item.trigger_type] ?? {
                      label: item.trigger_type,
                      style: SEMANTIC_STYLES.slate.badge,
                    };
                    const exitOk =
                      item.exit_code === 0 && item.status !== "failed";
                    const cmdText =
                      item.final_command || item.original_command || "";

                    return (
                      <div
                        key={item.id}
                        role="button"
                        tabIndex={0}
                        onClick={() => {
                          onClose();
                          navigate(
                            `/workbench?session=${encodeURIComponent(item.session_id)}`
                          );
                        }}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            onClose();
                            navigate(
                              `/workbench?session=${encodeURIComponent(item.session_id)}`
                            );
                          }
                        }}
                        data-testid={`drawer-history-item-${item.id}`}
                        className="group cursor-pointer rounded-lg border border-border bg-background/70 p-3 transition-colors hover:border-primary/50 hover:bg-accent/40"
                      >
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span
                              className={cn(
                                "rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold",
                                riskMeta.style.badge
                              )}
                            >
                              {riskMeta.shortLabel}
                            </span>
                            <span
                              className={cn(
                                "rounded px-1.5 py-0.5 text-[10px] font-medium",
                                triggerInfo.style
                              )}
                            >
                              {triggerInfo.label}
                            </span>
                            {item.exit_code !== null &&
                              item.exit_code !== undefined && (
                                <span
                                  className={cn(
                                    "rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold",
                                    exitOk
                                      ? SEMANTIC_STYLES.emerald.badge
                                      : SEMANTIC_STYLES.rose.badge
                                  )}
                                >
                                  Exit {item.exit_code}
                                </span>
                              )}
                            <span className="font-mono text-[10px] text-muted-foreground">
                              {formatDurationMs(item.elapsed_ms ?? item.duration_ms)}
                            </span>
                          </div>
                          <div className="flex items-center gap-1 text-[10px] text-muted-foreground">
                            <span>{formatDateTime(item.created_at)}</span>
                            <ExternalLink className="h-3 w-3 opacity-60 transition-opacity group-hover:opacity-100" />
                          </div>
                        </div>

                        <div className="mt-2 rounded border border-border/70 bg-slate-950/90 px-2.5 py-1.5 text-slate-100">
                          <pre className="apis-terminal-scroll text-xs">
                            <code>{cmdText}</code>
                          </pre>
                        </div>
                      </div>
                    );
                  })}
                </div>
              )}
            </div>
          )}
        </div>
      </aside>
    </div>
  );
};
