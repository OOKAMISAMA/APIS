import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  Check,
  CheckCircle2,
  Clock,
  Copy,
  Download,
  FileText,
  Loader2,
  Network,
  Play,
  Radio,
  RefreshCw,
  Server,
  ShieldAlert,
  Terminal,
  X,
} from "lucide-react";
import { api, APIError, type ConnectMode } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { Button } from "@/components/ui/button";
import {
  buildOnlineInstallCommand,
  buildSystemdSetupCommand,
  copyToClipboard,
  deriveDefaultServerEndpoints,
  downloadTextFile,
  formatCountdown,
  nodesApi,
  parseTagsInput,
  validateProxyUrl,
  validateRelayListenAddr,
  type ExtendedNodeDTO,
  type NodeArch,
  type OfflineNodeResponse,
  type RegisterTokenResponse,
} from "@/pages/nodes/nodesApi";

type ModalTab = "online" | "offline";

interface AddNodeModalProps {
  open: boolean;
  existingNodes: ExtendedNodeDTO[];
  onClose: () => void;
  onNodesChanged: () => void;
  onOpenNodeContext: (node: ExtendedNodeDTO) => void;
  onStartTroubleshoot: (node: ExtendedNodeDTO) => void;
}

export const AddNodeModal: React.FC<AddNodeModalProps> = ({
  open,
  existingNodes,
  onClose,
  onNodesChanged,
  onOpenNodeContext,
  onStartTroubleshoot,
}) => {
  const [activeTab, setActiveTab] = useState<ModalTab>("online");

  // --- Tab 1: Online One-Click Install ---
  const [onlineArch, setOnlineArch] = useState<NodeArch>("amd64");
  const [onlineTagsInput, setOnlineTagsInput] = useState("");
  const [issuingToken, setIssuingToken] = useState(false);
  const [onlineError, setOnlineError] = useState<string | null>(null);
  const [tokenInfo, setTokenInfo] = useState<RegisterTokenResponse | null>(
    null
  );
  const [remainingSec, setRemainingSec] = useState(0);
  const [copiedCmd, setCopiedCmd] = useState(false);
  const [detectedNode, setDetectedNode] = useState<ExtendedNodeDTO | null>(
    null
  );

  // Snapshot of known nodes at the moment a register token is issued
  const baselineNodeMapRef = useRef<Map<string, string>>(new Map());
  const appliedPresetTagsRef = useRef<Set<string>>(new Set());

  const sseNodesById = useSSEStore((s) => s.nodesById);

  // --- Tab 2: Offline / Manual Setup ---
  const defaults = useMemo(() => deriveDefaultServerEndpoints(), []);
  const [offlineName, setOfflineName] = useState("");
  const [offlineArch, setOfflineArch] = useState<NodeArch>("amd64");
  const [offlineTagsInput, setOfflineTagsInput] = useState("");
  const [connectMode, setConnectMode] = useState<ConnectMode>("direct");
  const [proxyUrl, setProxyUrl] = useState("");
  const [viaRelayNodeId, setViaRelayNodeId] = useState("");
  const [relayEnabled, setRelayEnabled] = useState(false);
  const [relayListenAddr, setRelayListenAddr] = useState("");
  const [relayMaxConns, setRelayMaxConns] = useState("32");
  const [serverUrl, setServerUrl] = useState(defaults.serverUrl);
  const [serverAddr, setServerAddr] = useState(defaults.serverAddr);
  const [showAdvancedServer, setShowAdvancedServer] = useState(false);

  const [offlineSubmitting, setOfflineSubmitting] = useState(false);
  const [offlineError, setOfflineError] = useState<string | null>(null);
  const [offlineResult, setOfflineResult] =
    useState<OfflineNodeResponse | null>(null);
  const [copiedBlock, setCopiedBlock] = useState<
    "binary" | "config" | "systemd" | null
  >(null);

  // Eligible relay nodes (have relay_listen_addr configured)
  const relayCandidates = useMemo(() => {
    return existingNodes
      .filter((n) => Boolean(n.relay_listen_addr?.trim()))
      .sort((a, b) => {
        if (a.status === "online" && b.status !== "online") return -1;
        if (a.status !== "online" && b.status === "online") return 1;
        return a.name.localeCompare(b.name);
      });
  }, [existingNodes]);

  const onlineRelayNodes = useMemo(
    () => relayCandidates.filter((n) => n.status === "online"),
    [relayCandidates]
  );

  // Reset transient state when modal closes
  useEffect(() => {
    if (!open) {
      setOnlineError(null);
      setOfflineError(null);
      setTokenInfo(null);
      setRemainingSec(0);
      setDetectedNode(null);
      setCopiedCmd(false);
      setOfflineResult(null);
      setCopiedBlock(null);
      return undefined;
    }

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, onClose]);

  // Auto-select first online relay node when switching to relay mode
  useEffect(() => {
    if (
      connectMode === "relay" &&
      !viaRelayNodeId &&
      onlineRelayNodes.length > 0
    ) {
      setViaRelayNodeId(onlineRelayNodes[0].id);
    }
  }, [connectMode, viaRelayNodeId, onlineRelayNodes]);

  // Countdown timer for 15-minute registration token
  useEffect(() => {
    if (!open || !tokenInfo || detectedNode) return undefined;

    const computeRemaining = () => {
      const expiresMs = Date.parse(tokenInfo.expires_at);
      if (Number.isNaN(expiresMs)) return 0;
      return Math.max(0, Math.floor((expiresMs - Date.now()) / 1000));
    };

    setRemainingSec(computeRemaining());
    const timer = window.setInterval(() => {
      setRemainingSec(computeRemaining());
    }, 1000);
    return () => window.clearInterval(timer);
  }, [open, tokenInfo, detectedNode]);

  // Helper to finalize when a newly connected node is spotted
  const handleNodeConnected = (node: ExtendedNodeDTO) => {
    const presetTags = parseTagsInput(onlineTagsInput);
    if (
      presetTags.length > 0 &&
      !appliedPresetTagsRef.current.has(node.id)
    ) {
      appliedPresetTagsRef.current.add(node.id);
      const mergedTags = Array.from(
        new Set([...(node.tags ?? []), ...presetTags])
      );
      void api.nodes
        .update(node.id, { tags: mergedTags })
        .then((updated) => {
          setDetectedNode(updated as ExtendedNodeDTO);
          onNodesChanged();
        })
        .catch(() => {
          setDetectedNode(node);
          onNodesChanged();
        });
    } else {
      setDetectedNode(node);
      onNodesChanged();
    }
  };

  // Real-time handshake watcher #1: watch SSE store `nodesById`
  useEffect(() => {
    if (!open || activeTab !== "online" || !tokenInfo || detectedNode) {
      return;
    }
    const baseline = baselineNodeMapRef.current;
    const entries = Object.entries(sseNodesById);
    const matched =
      entries.find(
        ([nodeId, live]) => live.status === "online" && !baseline.has(nodeId)
      ) ??
      entries.find(
        ([nodeId, live]) =>
          live.status === "online" &&
          baseline.has(nodeId) &&
          baseline.get(nodeId) !== "online"
      );

    if (!matched) return;
    const [nodeId, live] = matched;
    void api.nodes
      .get(nodeId)
      .then((res) => {
        const fullNode = (res.node ?? res) as ExtendedNodeDTO;
        handleNodeConnected({ ...fullNode, status: "online" });
      })
      .catch(() => {
        handleNodeConnected({
          id: nodeId,
          name: live.name || nodeId,
          status: "online",
          connect_mode: "direct",
          tags: parseTagsInput(onlineTagsInput),
          metrics: live.metrics,
          last_heartbeat_at: live.lastHeartbeatAt,
        });
      });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, activeTab, tokenInfo, detectedNode, sseNodesById]);

  // Real-time handshake watcher #2: poll `api.nodes.list()` every 3s
  useEffect(() => {
    if (
      !open ||
      activeTab !== "online" ||
      !tokenInfo ||
      detectedNode ||
      remainingSec <= 0
    ) {
      return undefined;
    }

    let cancelled = false;
    const pollOnce = async () => {
      try {
        const res = await api.nodes.list();
        if (cancelled) return;
        const baseline = baselineNodeMapRef.current;
        const nodes = (res.nodes ?? []) as ExtendedNodeDTO[];
        // Prefer a brand new online node; fallback to any newly-online node not online at baseline
        const brandNewOnline = nodes.find(
          (n) => n.status === "online" && !baseline.has(n.id)
        );
        if (brandNewOnline) {
          handleNodeConnected(brandNewOnline);
          return;
        }
        const newlyOnline = nodes.find(
          (n) =>
            n.status === "online" &&
            baseline.has(n.id) &&
            baseline.get(n.id) !== "online"
        );
        if (newlyOnline) {
          handleNodeConnected(newlyOnline);
        }
      } catch {
        // Ignore transient poll errors; next tick retries
      }
    };

    const intervalId = window.setInterval(() => {
      void pollOnce();
    }, 3000);

    return () => {
      cancelled = true;
      window.clearInterval(intervalId);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, activeTab, tokenInfo, detectedNode, remainingSec]);

  if (!open) return null;

  const onlineTags = parseTagsInput(onlineTagsInput);
  const installCommand = tokenInfo
    ? buildOnlineInstallCommand({
        origin: defaults.httpOrigin,
        token: tokenInfo.register_token,
        arch: onlineArch,
        tags: onlineTags,
      })
    : "";

  const handleGenerateInstallCommand = async () => {
    setIssuingToken(true);
    setOnlineError(null);
    setDetectedNode(null);
    setCopiedCmd(false);

    // Snapshot baseline nodes before issuing token
    const snapshot = new Map<string, string>();
    for (const n of existingNodes) {
      snapshot.set(n.id, n.status);
    }
    for (const [id, live] of Object.entries(useSSEStore.getState().nodesById)) {
      if (!snapshot.has(id)) {
        snapshot.set(id, live.status);
      }
    }
    baselineNodeMapRef.current = snapshot;

    try {
      const resp = await nodesApi.issueRegisterToken();
      setTokenInfo(resp);
      setRemainingSec(resp.ttl_seconds || 900);
    } catch (err) {
      setOnlineError(
        err instanceof APIError ? err.message : "生成注册 Token 失败，请重试"
      );
    } finally {
      setIssuingToken(false);
    }
  };

  const handleCopyInstallCmd = async () => {
    if (!installCommand) return;
    const ok = await copyToClipboard(installCommand);
    if (ok) {
      setCopiedCmd(true);
      window.setTimeout(() => setCopiedCmd(false), 2000);
    }
  };

  const handleOfflineSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setOfflineError(null);

    const trimmedName = offlineName.trim();
    if (!trimmedName) {
      setOfflineError("请填写节点名称");
      return;
    }

    if (connectMode === "proxy") {
      const proxyErr = validateProxyUrl(proxyUrl);
      if (proxyErr) {
        setOfflineError(proxyErr);
        return;
      }
    }

    let selectedRelay: ExtendedNodeDTO | undefined;
    if (connectMode === "relay") {
      if (!viaRelayNodeId) {
        setOfflineError("请选择一个在线的中继节点");
        return;
      }
      selectedRelay = relayCandidates.find((n) => n.id === viaRelayNodeId);
      if (!selectedRelay) {
        setOfflineError("所选中继节点不存在，请重新选择");
        return;
      }
    }

    if (relayEnabled) {
      const relayErr = validateRelayListenAddr(relayListenAddr);
      if (relayErr) {
        setOfflineError(relayErr);
        return;
      }
    }

    const maxConnsNum = Number(relayMaxConns);
    if (
      relayEnabled &&
      relayMaxConns.trim() !== "" &&
      (!Number.isInteger(maxConnsNum) || maxConnsNum < 1 || maxConnsNum > 1024)
    ) {
      setOfflineError("中继最大连接数须为 1 ~ 1024 之间的整数");
      return;
    }

    setOfflineSubmitting(true);
    try {
      const payloadTags = parseTagsInput(offlineTagsInput);
      const result = await nodesApi.createOfflineNode({
        name: trimmedName,
        connect_mode: connectMode,
        server_url: serverUrl.trim() || defaults.serverUrl,
        server_addr: serverAddr.trim() || defaults.serverAddr,
        proxy_url: connectMode === "proxy" ? proxyUrl.trim() : undefined,
        via_relay_node_id:
          connectMode === "relay" ? viaRelayNodeId : undefined,
        via_relay_addr:
          connectMode === "relay"
            ? selectedRelay?.relay_listen_addr?.trim() || undefined
            : undefined,
        relay_enabled: relayEnabled || undefined,
        relay_listen_addr: relayEnabled ? relayListenAddr.trim() : undefined,
        relay_max_connections:
          relayEnabled && Number.isInteger(maxConnsNum) && maxConnsNum > 0
            ? maxConnsNum
            : undefined,
        tags: payloadTags.length > 0 ? payloadTags : undefined,
      });

      setOfflineResult(result);
      onNodesChanged();
    } catch (err) {
      setOfflineError(
        err instanceof APIError ? err.message : "生成离线节点配置失败，请重试"
      );
    } finally {
      setOfflineSubmitting(false);
    }
  };

  const binaryFilename = `apis-agent-linux-${offlineArch}`;
  const binaryInstallCmd = `sha256sum -c --ignore-missing SHA256SUMS\nsudo install -m 0755 ./${binaryFilename} /usr/local/bin/apis-agent\nsudo mkdir -p /etc/apis-agent\nsudo chmod 700 /etc/apis-agent`;
  const systemdCmd = offlineResult
    ? buildSystemdSetupCommand(offlineResult.name)
    : "";

  const handleCopyBlock = async (
    key: "binary" | "config" | "systemd",
    text: string
  ) => {
    const ok = await copyToClipboard(text);
    if (ok) {
      setCopiedBlock(key);
      window.setTimeout(() => setCopiedBlock(null), 2000);
    }
  };

  const tokenExpired = Boolean(tokenInfo) && remainingSec <= 0 && !detectedNode;

  return (
    <div
      className="fixed inset-0 z-50 flex items-end justify-center sm:items-center sm:p-4"
      role="dialog"
      aria-modal="true"
      aria-labelledby="add-node-modal-title"
      data-testid="add-node-modal"
    >
      <div
        className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
        onClick={onClose}
      />

      <div className="relative z-10 flex max-h-[92dvh] w-full max-w-2xl flex-col overflow-hidden rounded-t-2xl border border-border bg-card shadow-2xl sm:rounded-xl">
        {/* Header */}
        <div className="flex items-center justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="flex min-w-0 items-center gap-2.5">
            <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-primary/35 bg-primary/15 text-primary">
              <Server className="h-4 w-4" />
            </div>
            <div className="min-w-0">
              <h2
                id="add-node-modal-title"
                className="truncate text-sm font-semibold text-foreground"
              >
                添加被管节点
              </h2>
              <p className="truncate text-[11px] text-muted-foreground">
                支持公网一键接入、HTTP/SOCKS5 代理及 L4 TLS 中继离线部署
              </p>
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="关闭添加节点弹窗"
            className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground sm:min-h-[32px] sm:min-w-[32px]"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Dual Tabs */}
        <div
          className="grid grid-cols-2 border-b border-border bg-muted/30 p-1.5"
          role="tablist"
        >
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === "online"}
            data-testid="add-node-tab-online"
            onClick={() => setActiveTab("online")}
            className={cn(
              "inline-flex min-h-[44px] items-center justify-center gap-2 rounded-lg px-3 py-2 text-xs font-medium transition-colors sm:min-h-[36px]",
              activeTab === "online"
                ? "bg-card text-foreground shadow-sm ring-1 ring-border"
                : "text-muted-foreground hover:text-foreground"
            )}
          >
            <Terminal className="h-3.5 w-3.5 text-emerald-500" />
            <span className="truncate">在线一键安装（推荐）</span>
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === "offline"}
            data-testid="add-node-tab-offline"
            onClick={() => setActiveTab("offline")}
            className={cn(
              "inline-flex min-h-[44px] items-center justify-center gap-2 rounded-lg px-3 py-2 text-xs font-medium transition-colors sm:min-h-[36px]",
              activeTab === "offline"
                ? "bg-card text-foreground shadow-sm ring-1 ring-border"
                : "text-muted-foreground hover:text-foreground"
            )}
          >
            <Network className="h-3.5 w-3.5 text-blue-500" />
            <span className="truncate">离线 / 手动配置</span>
          </button>
        </div>

        {/* Body */}
        <div className="min-h-0 flex-1 overflow-y-auto p-4 sm:p-5">
          {activeTab === "online" ? (
            <div className="space-y-4">
              {detectedNode ? (
                /* Green Success State when Handshake Completes */
                <div
                  data-testid="online-install-success"
                  className={cn(
                    "rounded-xl border p-5 text-center",
                    SEMANTIC_STYLES.emerald.bg,
                    SEMANTIC_STYLES.emerald.border
                  )}
                >
                  <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-full bg-emerald-500/20 text-emerald-500">
                    <CheckCircle2 className="h-6 w-6" />
                  </div>
                  <h3 className="mt-3 text-base font-semibold text-emerald-600 dark:text-emerald-300">
                    新节点已成功握手上线！
                  </h3>
                  <p className="mt-1 text-xs text-muted-foreground">
                    节点已完成凭证交换并建立心跳通道，可立即补充环境备忘或发起 AI 排障。
                  </p>

                  <div className="mx-auto mt-4 max-w-md rounded-lg border border-emerald-500/30 bg-card/90 p-3 text-left text-xs">
                    <div className="flex items-center justify-between gap-2">
                      <span className="font-mono font-semibold text-foreground">
                        {detectedNode.name}
                      </span>
                      <span
                        className={cn(
                          "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                          SEMANTIC_STYLES.emerald.badge
                        )}
                      >
                        <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                        在线
                      </span>
                    </div>
                    <div className="mt-1.5 grid grid-cols-2 gap-x-3 gap-y-1 font-mono text-[11px] text-muted-foreground">
                      <span className="truncate">ID: {detectedNode.id}</span>
                      <span className="truncate">
                        IP:{" "}
                        {detectedNode.internal_ip ||
                          detectedNode.public_ip ||
                          "--"}
                      </span>
                    </div>
                  </div>

                  <div className="mt-5 flex flex-col justify-center gap-2.5 sm:flex-row">
                    <Button
                      type="button"
                      variant="outline"
                      onClick={() => {
                        onClose();
                        onOpenNodeContext(detectedNode);
                      }}
                      className="min-h-[44px] sm:min-h-[38px]"
                    >
                      <FileText className="h-4 w-4" />
                      <span>填写 Node Context</span>
                    </Button>
                    <Button
                      type="button"
                      onClick={() => {
                        onClose();
                        onStartTroubleshoot(detectedNode);
                      }}
                      className="min-h-[44px] bg-emerald-600 text-white hover:bg-emerald-500 sm:min-h-[38px]"
                    >
                      <Play className="h-4 w-4" />
                      <span>立即排障</span>
                    </Button>
                  </div>
                </div>
              ) : (
                <>
                  {/* Arch Radio */}
                  <div className="space-y-2">
                    <label className="block text-xs font-medium text-foreground">
                      目标节点架构
                    </label>
                    <div className="grid grid-cols-2 gap-2.5">
                      {(["amd64", "arm64"] as const).map((arch) => (
                        <label
                          key={arch}
                          className={cn(
                            "flex min-h-[44px] cursor-pointer items-center gap-2.5 rounded-lg border px-3 py-2 text-xs transition-colors",
                            onlineArch === arch
                              ? "border-primary bg-primary/10 text-foreground"
                              : "border-border bg-background/60 text-muted-foreground hover:bg-accent/50"
                          )}
                        >
                          <input
                            type="radio"
                            name="online-arch"
                            value={arch}
                            checked={onlineArch === arch}
                            onChange={() => setOnlineArch(arch)}
                            className="accent-primary"
                          />
                          <div>
                            <div className="font-mono font-semibold text-foreground">
                              Linux {arch}
                            </div>
                            <div className="text-[10px] text-muted-foreground">
                              {arch === "amd64"
                                ? "x86_64 常规云服务器"
                                : "ARM64 / AWS Graviton / 树莓派"}
                            </div>
                          </div>
                        </label>
                      ))}
                    </div>
                  </div>

                  {/* Optional Preset Tags */}
                  <div className="space-y-1.5">
                    <label
                      htmlFor="online-preset-tags"
                      className="block text-xs font-medium text-foreground"
                    >
                      预设标签（可选）
                    </label>
                    <input
                      id="online-preset-tags"
                      type="text"
                      value={onlineTagsInput}
                      onChange={(e) => setOnlineTagsInput(e.target.value)}
                      placeholder="例如：prod, web, beijing（逗号或空格分隔）"
                      className="w-full rounded-lg border border-input bg-background px-3 py-2 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary"
                    />
                    {onlineTags.length > 0 && (
                      <div className="flex flex-wrap gap-1 pt-0.5">
                        {onlineTags.map((tag) => (
                          <span
                            key={tag}
                            className="rounded-md border border-border bg-muted px-2 py-0.5 font-mono text-[11px] text-foreground"
                          >
                            #{tag}
                          </span>
                        ))}
                      </div>
                    )}
                  </div>

                  {onlineError && (
                    <div
                      role="alert"
                      className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-600 dark:text-rose-300"
                    >
                      <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                      <span>{onlineError}</span>
                    </div>
                  )}

                  {/* Generate Button */}
                  <div className="flex items-center gap-2">
                    <Button
                      type="button"
                      disabled={issuingToken}
                      onClick={() => void handleGenerateInstallCommand()}
                      data-testid="generate-install-command-btn"
                      className="min-h-[44px] w-full sm:min-h-[38px] sm:w-auto"
                    >
                      {issuingToken ? (
                        <Loader2 className="h-4 w-4 animate-spin" />
                      ) : tokenInfo ? (
                        <RefreshCw className="h-4 w-4" />
                      ) : (
                        <Terminal className="h-4 w-4" />
                      )}
                      <span>
                        {tokenInfo ? "重新生成一次性安装命令" : "生成安装命令"}
                      </span>
                    </Button>
                  </div>

                  {/* Command Block & Live Countdown */}
                  {tokenInfo && (
                    <div className="space-y-3 rounded-xl border border-border bg-background/70 p-3.5">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex items-center gap-2 text-xs font-medium text-foreground">
                          <span>一次性安装命令</span>
                          <span
                            data-testid="register-token-countdown"
                            className={cn(
                              "inline-flex items-center gap-1 rounded-full px-2 py-0.5 font-mono text-[11px]",
                              tokenExpired
                                ? SEMANTIC_STYLES.rose.badge
                                : remainingSec <= 120
                                  ? SEMANTIC_STYLES.amber.badge
                                  : SEMANTIC_STYLES.emerald.badge
                            )}
                          >
                            <Clock className="h-3 w-3" />
                            {tokenExpired
                              ? "凭证已过期，请重新生成"
                              : `有效期剩余 ${formatCountdown(remainingSec)}`}
                          </span>
                        </div>
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          disabled={tokenExpired}
                          onClick={() => void handleCopyInstallCmd()}
                          data-testid="copy-install-command-btn"
                          className="min-h-[44px] sm:min-h-[32px]"
                        >
                          {copiedCmd ? (
                            <Check className="h-3.5 w-3.5 text-emerald-500" />
                          ) : (
                            <Copy className="h-3.5 w-3.5" />
                          )}
                          <span>{copiedCmd ? "已复制" : "一键复制"}</span>
                        </Button>
                      </div>

                      <div className="rounded-lg border border-slate-800 bg-slate-950 p-3 text-slate-100">
                        <pre
                          data-testid="install-command-block"
                          className="apis-terminal-scroll text-xs leading-relaxed whitespace-pre"
                        >
                          <code>{installCommand}</code>
                        </pre>
                      </div>

                      {/* Real-Time Handshake Waiting Indicator */}
                      <div
                        data-testid="handshake-waiting-indicator"
                        className={cn(
                          "flex items-center justify-between gap-3 rounded-lg border px-3 py-2.5 text-xs",
                          tokenExpired
                            ? "border-rose-500/35 bg-rose-500/10 text-rose-600 dark:text-rose-300"
                            : "border-blue-500/35 bg-blue-500/10 text-blue-700 dark:text-blue-300"
                        )}
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          {tokenExpired ? (
                            <AlertCircle className="h-4 w-4 shrink-0" />
                          ) : (
                            <span className="relative flex h-2.5 w-2.5 shrink-0">
                              <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-blue-400 opacity-75" />
                              <span className="relative inline-flex h-2.5 w-2.5 rounded-full bg-blue-500" />
                            </span>
                          )}
                          <span className="truncate font-medium">
                            {tokenExpired
                              ? "一次性注册 Token 已超时失效，请重新生成后再执行脚本。"
                              : "正在等待新节点握手上线..."}
                          </span>
                        </div>
                        {!tokenExpired && (
                          <span className="hidden shrink-0 font-mono text-[10px] opacity-80 sm:inline">
                            SSE + 3s 轮询监听中
                          </span>
                        )}
                      </div>
                    </div>
                  )}
                </>
              )}
            </div>
          ) : offlineResult ? (
            /* Tab 2 Result: 3-Step Offline Onboarding Guide */
            <div className="space-y-4" data-testid="offline-onboarding-steps">
              <div
                className={cn(
                  "flex items-start gap-2.5 rounded-lg border p-3 text-xs",
                  SEMANTIC_STYLES.emerald.bg,
                  SEMANTIC_STYLES.emerald.border
                )}
              >
                <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-500" />
                <div className="min-w-0 space-y-0.5">
                  <div className="font-semibold text-emerald-700 dark:text-emerald-300">
                    节点「{offlineResult.name}」凭证与配置已生成
                  </div>
                  <div className="font-mono text-[11px] text-muted-foreground">
                    Node ID: {offlineResult.node_id}（Node Secret 仅展示一次，请立即保存配置文件）
                  </div>
                </div>
              </div>

              {/* Step 1: Download Offline Binary */}
              <div className="space-y-2 rounded-xl border border-border bg-background/60 p-3.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-primary/15 font-mono text-[11px] text-primary">
                      1
                    </span>
                    <span>下载离线静态二进制包并安装</span>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <a
                      href={`/downloads/${binaryFilename}`}
                      download={binaryFilename}
                      className="inline-flex min-h-[44px] items-center gap-1.5 rounded-md border border-input bg-background px-3 text-xs font-medium text-foreground shadow-sm hover:bg-accent sm:min-h-[32px]"
                    >
                      <Download className="h-3.5 w-3.5" />
                      <span className="font-mono">{binaryFilename}</span>
                    </a>
                    <a
                      href="/downloads/SHA256SUMS"
                      download="SHA256SUMS"
                      className="inline-flex min-h-[44px] items-center gap-1.5 rounded-md border border-input bg-background px-2.5 text-xs font-medium text-muted-foreground shadow-sm hover:bg-accent hover:text-foreground sm:min-h-[32px]"
                    >
                      <Download className="h-3.5 w-3.5" />
                      <span className="font-mono">SHA256SUMS</span>
                    </a>
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        void handleCopyBlock("binary", binaryInstallCmd)
                      }
                      className="min-h-[44px] sm:min-h-[32px]"
                    >
                      {copiedBlock === "binary" ? (
                        <Check className="h-3.5 w-3.5 text-emerald-500" />
                      ) : (
                        <Copy className="h-3.5 w-3.5" />
                      )}
                      <span>{copiedBlock === "binary" ? "已复制" : "复制命令"}</span>
                    </Button>
                  </div>
                </div>
                <div className="rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                  <pre className="apis-terminal-scroll text-xs leading-relaxed">
                    <code>{binaryInstallCmd}</code>
                  </pre>
                </div>
              </div>

              {/* Step 2: Copy or Download config.yaml */}
              <div className="space-y-2 rounded-xl border border-border bg-background/60 p-3.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-primary/15 font-mono text-[11px] text-primary">
                      2
                    </span>
                    <span>部署配置文件 /etc/apis-agent/config.yaml</span>
                  </div>
                  <div className="flex items-center gap-2">
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        downloadTextFile(
                          `${offlineResult.name}-config.yaml`,
                          offlineResult.config_yaml
                        )
                      }
                      data-testid="download-config-yaml-btn"
                      className="min-h-[44px] sm:min-h-[32px]"
                    >
                      <Download className="h-3.5 w-3.5" />
                      <span>下载 YAML</span>
                    </Button>
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        void handleCopyBlock("config", offlineResult.config_yaml)
                      }
                      data-testid="copy-config-yaml-btn"
                      className="min-h-[44px] sm:min-h-[32px]"
                    >
                      {copiedBlock === "config" ? (
                        <Check className="h-3.5 w-3.5 text-emerald-500" />
                      ) : (
                        <Copy className="h-3.5 w-3.5" />
                      )}
                      <span>{copiedBlock === "config" ? "已复制" : "复制 YAML"}</span>
                    </Button>
                  </div>
                </div>

                <div className="rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                  <pre
                    data-testid="generated-config-yaml"
                    className="apis-terminal-scroll max-h-52 text-xs leading-relaxed"
                  >
                    <code>{offlineResult.config_yaml}</code>
                  </pre>
                </div>

                <div className="flex items-start gap-2 rounded-md border border-amber-500/35 bg-amber-500/10 px-2.5 py-2 text-[11px] text-amber-700 dark:text-amber-300">
                  <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                  <span>
                    安全提醒：上传至目标节点后请立即收紧文件权限：
                    <code className="ml-1 rounded bg-background/60 px-1 py-0.5 font-mono">
                      sudo chmod 600 /etc/apis-agent/config.yaml
                    </code>
                  </span>
                </div>
              </div>

              {/* Step 3: Systemd Service */}
              <div className="space-y-2 rounded-xl border border-border bg-background/60 p-3.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
                    <span className="flex h-5 w-5 items-center justify-center rounded-full bg-primary/15 font-mono text-[11px] text-primary">
                      3
                    </span>
                    <span>注册并启动 systemd 守护服务</span>
                  </div>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => void handleCopyBlock("systemd", systemdCmd)}
                    data-testid="copy-systemd-btn"
                    className="min-h-[44px] sm:min-h-[32px]"
                  >
                    {copiedBlock === "systemd" ? (
                      <Check className="h-3.5 w-3.5 text-emerald-500" />
                    ) : (
                      <Copy className="h-3.5 w-3.5" />
                    )}
                    <span>{copiedBlock === "systemd" ? "已复制" : "复制服务命令"}</span>
                  </Button>
                </div>

                <div className="rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                  <pre className="apis-terminal-scroll max-h-56 text-xs leading-relaxed">
                    <code>{systemdCmd}</code>
                  </pre>
                </div>
              </div>

              <div className="flex flex-col-reverse gap-2 pt-1 sm:flex-row sm:justify-between">
                <Button
                  type="button"
                  variant="outline"
                  onClick={() => {
                    setOfflineResult(null);
                    setOfflineName("");
                    setOfflineTagsInput("");
                    setProxyUrl("");
                    setRelayListenAddr("");
                    setRelayEnabled(false);
                  }}
                  className="min-h-[44px] sm:min-h-[36px]"
                >
                  继续添加其他离线节点
                </Button>
                <Button
                  type="button"
                  onClick={onClose}
                  className="min-h-[44px] sm:min-h-[36px]"
                >
                  完成并返回看板
                </Button>
              </div>
            </div>
          ) : (
            /* Tab 2 Form: Offline / Manual Configuration */
            <form onSubmit={(e) => void handleOfflineSubmit(e)} className="space-y-4">
              <div className="grid grid-cols-1 gap-3.5 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <label
                    htmlFor="offline-node-name"
                    className="block text-xs font-medium text-foreground"
                  >
                    节点名称 <span className="text-rose-500">*</span>
                  </label>
                  <input
                    id="offline-node-name"
                    type="text"
                    required
                    value={offlineName}
                    onChange={(e) => setOfflineName(e.target.value)}
                    placeholder="例如：db-mysql-primary-01"
                    className="w-full rounded-lg border border-input bg-background px-3 py-2 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary"
                  />
                </div>

                <div className="space-y-1.5">
                  <label
                    htmlFor="offline-node-tags"
                    className="block text-xs font-medium text-foreground"
                  >
                    标签（可选）
                  </label>
                  <input
                    id="offline-node-tags"
                    type="text"
                    value={offlineTagsInput}
                    onChange={(e) => setOfflineTagsInput(e.target.value)}
                    placeholder="prod, mysql, isolated"
                    className="w-full rounded-lg border border-input bg-background px-3 py-2 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary"
                  />
                </div>
              </div>

              {/* Target Arch for Step 1 Binary */}
              <div className="space-y-1.5">
                <span className="block text-xs font-medium text-foreground">
                  离线二进制包架构
                </span>
                <div className="flex flex-wrap gap-2">
                  {(["amd64", "arm64"] as const).map((arch) => (
                    <label
                      key={arch}
                      className={cn(
                        "inline-flex min-h-[44px] cursor-pointer items-center gap-2 rounded-lg border px-3 py-1.5 font-mono text-xs transition-colors sm:min-h-[34px]",
                        offlineArch === arch
                          ? "border-primary bg-primary/10 text-foreground"
                          : "border-border bg-background/60 text-muted-foreground hover:bg-accent/50"
                      )}
                    >
                      <input
                        type="radio"
                        name="offline-arch"
                        value={arch}
                        checked={offlineArch === arch}
                        onChange={() => setOfflineArch(arch)}
                        className="accent-primary"
                      />
                      <span>Linux {arch}</span>
                    </label>
                  ))}
                </div>
              </div>

              {/* Connect Mode Radio */}
              <div className="space-y-2">
                <span className="block text-xs font-medium text-foreground">
                  接入方式
                </span>
                <div className="space-y-2">
                  <label
                    className={cn(
                      "flex min-h-[44px] cursor-pointer items-start gap-2.5 rounded-lg border p-3 text-xs transition-colors",
                      connectMode === "direct"
                        ? "border-primary bg-primary/10"
                        : "border-border bg-background/60 hover:bg-accent/40"
                    )}
                  >
                    <input
                      type="radio"
                      name="offline-connect-mode"
                      value="direct"
                      checked={connectMode === "direct"}
                      onChange={() => setConnectMode("direct")}
                      className="mt-0.5 accent-primary"
                    />
                    <div>
                      <div className="font-medium text-foreground">
                        直连中心端（Direct）
                      </div>
                      <div className="text-[11px] text-muted-foreground">
                        目标节点可直接访问 APIS 中心端地址（WSS / HTTPS）
                      </div>
                    </div>
                  </label>

                  <label
                    className={cn(
                      "flex min-h-[44px] cursor-pointer items-start gap-2.5 rounded-lg border p-3 text-xs transition-colors",
                      connectMode === "proxy"
                        ? "border-primary bg-primary/10"
                        : "border-border bg-background/60 hover:bg-accent/40"
                    )}
                  >
                    <input
                      type="radio"
                      name="offline-connect-mode"
                      value="proxy"
                      checked={connectMode === "proxy"}
                      onChange={() => setConnectMode("proxy")}
                      className="mt-0.5 accent-primary"
                    />
                    <div className="min-w-0 flex-1">
                      <div className="font-medium text-foreground">
                        通过已有标准代理（HTTP / SOCKS5）
                      </div>
                      <div className="text-[11px] text-muted-foreground">
                        经由企业内网现有代理服务器出网连接中心端
                      </div>
                    </div>
                  </label>

                  {connectMode === "proxy" && (
                    <div className="ml-6 space-y-1.5 rounded-lg border border-border/80 bg-muted/30 p-3">
                      <label
                        htmlFor="offline-proxy-url"
                        className="block text-xs font-medium text-foreground"
                      >
                        代理地址 (proxy_url) <span className="text-rose-500">*</span>
                      </label>
                      <input
                        id="offline-proxy-url"
                        type="text"
                        value={proxyUrl}
                        onChange={(e) => setProxyUrl(e.target.value)}
                        placeholder="http://10.0.1.5:8080 或 socks5://10.0.1.5:1080"
                        className="w-full rounded-md border border-input bg-background px-3 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                      />
                      <p className="text-[11px] text-muted-foreground">
                        支持协议：<code>http://</code>、<code>https://</code>、
                        <code>socks5://</code>、<code>socks5h://</code>
                      </p>
                    </div>
                  )}

                  <label
                    className={cn(
                      "flex min-h-[44px] cursor-pointer items-start gap-2.5 rounded-lg border p-3 text-xs transition-colors",
                      connectMode === "relay"
                        ? "border-primary bg-primary/10"
                        : "border-border bg-background/60 hover:bg-accent/40"
                    )}
                  >
                    <input
                      type="radio"
                      name="offline-connect-mode"
                      value="relay"
                      checked={connectMode === "relay"}
                      onChange={() => setConnectMode("relay")}
                      className="mt-0.5 accent-primary"
                    />
                    <div className="min-w-0 flex-1">
                      <div className="font-medium text-foreground">
                        通过已有中继节点接入（Relay）
                      </div>
                      <div className="text-[11px] text-muted-foreground">
                        隔离内网/数据库专用：经由已开启 Relay 的联网节点做 L4 TLS 端到端盲转发
                      </div>
                    </div>
                  </label>

                  {connectMode === "relay" && (
                    <div className="ml-6 space-y-1.5 rounded-lg border border-border/80 bg-muted/30 p-3">
                      <label
                        htmlFor="offline-relay-select"
                        className="block text-xs font-medium text-foreground"
                      >
                        选择上游中继节点 <span className="text-rose-500">*</span>
                      </label>
                      {relayCandidates.length === 0 ? (
                        <div className="rounded-md border border-amber-500/35 bg-amber-500/10 p-2.5 text-[11px] text-amber-700 dark:text-amber-300">
                          当前暂无开启 Relay 模式的节点。请先在联网节点配置并开启 Relay 模式（绑定内网 IP:端口）。
                        </div>
                      ) : (
                        <select
                          id="offline-relay-select"
                          value={viaRelayNodeId}
                          onChange={(e) => setViaRelayNodeId(e.target.value)}
                          className="w-full rounded-md border border-input bg-background px-3 py-2 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
                        >
                          <option value="">-- 请选择上游中继节点 --</option>
                          {relayCandidates.map((relay) => (
                            <option
                              key={relay.id}
                              value={relay.id}
                              disabled={relay.status !== "online"}
                            >
                              {relay.name} ({relay.relay_listen_addr}) —{" "}
                              {relay.status === "online" ? "在线" : "离线"}
                            </option>
                          ))}
                        </select>
                      )}
                      {relayCandidates.length > 0 &&
                        onlineRelayNodes.length === 0 && (
                          <p className="text-[11px] text-amber-500">
                            已有中继节点当前均处于离线状态，请先恢复上游中继在线。
                          </p>
                        )}
                    </div>
                  )}
                </div>
              </div>

              {/* Optional Toggle: Act as Relay Node */}
              <div className="space-y-2.5 rounded-lg border border-border bg-background/50 p-3">
                <label className="flex cursor-pointer items-center justify-between gap-3">
                  <div className="flex items-center gap-2">
                    <Radio className="h-4 w-4 text-blue-500" />
                    <div>
                      <div className="text-xs font-medium text-foreground">
                        作为中继节点（开启 Relay 模式）
                      </div>
                      <div className="text-[11px] text-muted-foreground">
                        仅 L4 TLS 盲转发至固定中心端地址，不解密下游流量
                      </div>
                    </div>
                  </div>
                  <input
                    type="checkbox"
                    checked={relayEnabled}
                    onChange={(e) => setRelayEnabled(e.target.checked)}
                    data-testid="offline-relay-enabled-toggle"
                    className="h-4 w-4 accent-primary"
                  />
                </label>

                {relayEnabled && (
                  <div className="grid grid-cols-1 gap-3 border-t border-border/70 pt-2.5 sm:grid-cols-3">
                    <div className="space-y-1 sm:col-span-2">
                      <label
                        htmlFor="offline-relay-listen"
                        className="block text-[11px] font-medium text-foreground"
                      >
                        内网监听地址 (relay_listen_addr){" "}
                        <span className="text-rose-500">*</span>
                      </label>
                      <input
                        id="offline-relay-listen"
                        type="text"
                        value={relayListenAddr}
                        onChange={(e) => setRelayListenAddr(e.target.value)}
                        placeholder="10.0.1.10:9443（严禁 0.0.0.0）"
                        className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                    <div className="space-y-1">
                      <label
                        htmlFor="offline-relay-max-conns"
                        className="block text-[11px] font-medium text-foreground"
                      >
                        最大承载连接数
                      </label>
                      <input
                        id="offline-relay-max-conns"
                        type="number"
                        min={1}
                        max={1024}
                        value={relayMaxConns}
                        onChange={(e) => setRelayMaxConns(e.target.value)}
                        className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                    <p className="text-[11px] text-amber-600 dark:text-amber-300 sm:col-span-3">
                      安全规范：必须绑定具体内网网卡 IP 与端口，禁止填写 <code>0.0.0.0</code>、<code>::</code> 或 <code>*</code>。
                    </p>
                  </div>
                )}
              </div>

              {/* Collapsible Server Endpoint Override */}
              <div className="rounded-lg border border-border/70 bg-muted/20 px-3 py-2">
                <button
                  type="button"
                  onClick={() => setShowAdvancedServer((prev) => !prev)}
                  className="flex w-full items-center justify-between text-[11px] font-medium text-muted-foreground hover:text-foreground"
                >
                  <span>中心端接入地址（默认自动检测）</span>
                  <span className="font-mono text-[10px]">
                    {showAdvancedServer ? "收起" : serverAddr}
                  </span>
                </button>
                {showAdvancedServer && (
                  <div className="mt-2.5 grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                    <div className="space-y-1">
                      <label
                        htmlFor="offline-server-addr"
                        className="block text-[11px] text-muted-foreground"
                      >
                        中心端 TCP/TLS 地址 (server.addr)
                      </label>
                      <input
                        id="offline-server-addr"
                        type="text"
                        value={serverAddr}
                        onChange={(e) => setServerAddr(e.target.value)}
                        className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                    <div className="space-y-1">
                      <label
                        htmlFor="offline-server-url"
                        className="block text-[11px] text-muted-foreground"
                      >
                        Agent WebSocket URL (server.url)
                      </label>
                      <input
                        id="offline-server-url"
                        type="text"
                        value={serverUrl}
                        onChange={(e) => setServerUrl(e.target.value)}
                        className="w-full rounded-md border border-input bg-background px-2.5 py-1.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                  </div>
                )}
              </div>

              {offlineError && (
                <div
                  role="alert"
                  data-testid="offline-form-error"
                  className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-600 dark:text-rose-300"
                >
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                  <span>{offlineError}</span>
                </div>
              )}

              <div className="flex flex-col-reverse gap-2 pt-1 sm:flex-row sm:justify-end">
                <Button
                  type="button"
                  variant="outline"
                  onClick={onClose}
                  className="min-h-[44px] sm:min-h-[38px]"
                >
                  取消
                </Button>
                <Button
                  type="submit"
                  disabled={offlineSubmitting}
                  data-testid="generate-offline-config-btn"
                  className="min-h-[44px] sm:min-h-[38px]"
                >
                  {offlineSubmitting && (
                    <Loader2 className="h-4 w-4 animate-spin" />
                  )}
                  <span>生成节点凭证与配置</span>
                </Button>
              </div>
            </form>
          )}
        </div>
      </div>
    </div>
  );
};
