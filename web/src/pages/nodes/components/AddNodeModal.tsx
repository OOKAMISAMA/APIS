import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  AlertTriangle,
  BookmarkCheck,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Copy,
  Download,
  FileText,
  Globe,
  Loader2,
  Network,
  Play,
  Radio,
  RefreshCw,
  Server,
  ShieldAlert,
  SlidersHorizontal,
  Terminal,
  Trash2,
  X,
} from "lucide-react";
import { api, APIError, type ConnectMode } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { Button } from "@/components/ui/button";
import {
  buildOfflineBinaryInstallCommand,
  buildOnlineInstallCommand,
  buildUninstallCommand,
  countActiveAdvancedInstallOptions,
  deriveEndpointsFromAgentOrigin,
  isRelaySelfLoop,
  resolveDefaultAgentServerUrl,
  validateAgentServerUrl,
  validateOnlineInstallOptions,
  validateRelayMaxConnections,
  type InstallArchOption,
} from "@/pages/nodes/installCommand";
import {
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

  const defaults = useMemo(() => deriveDefaultServerEndpoints(), []);

  // --- Shared Agent Ingress URL & Defaults (Saved > Env > Browser Origin) ---
  const [savedDefaultAgentUrl, setSavedDefaultAgentUrl] = useState("");
  const [envDefaultAgentUrl, setEnvDefaultAgentUrl] = useState("");
  const [agentServerUrl, setAgentServerUrl] = useState(defaults.httpOrigin);
  const [savingDefaultUrl, setSavingDefaultUrl] = useState(false);
  const [saveDefaultFeedback, setSaveDefaultFeedback] = useState<{
    type: "success" | "error";
    text: string;
  } | null>(null);
  const agentUrlTouchedRef = useRef(false);
  const offlineEndpointTouchedRef = useRef(false);
  // Generation counter + mount ref to prevent late async responses from mutating
  // state after the modal closes, reopens, or unmounts (R-13).
  const modalGenRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      modalGenRef.current += 1;
    };
  }, []);

  // --- Tab 1: Online One-Click Install ---
  const [onlineArch, setOnlineArch] = useState<InstallArchOption>("auto");
  const [onlineNodeName, setOnlineNodeName] = useState("");
  const [onlineTagsInput, setOnlineTagsInput] = useState("");
  // Advanced install-agent.sh options
  const [showAdvancedOptions, setShowAdvancedOptions] = useState(false);
  const [downloadBaseInput, setDownloadBaseInput] = useState("");
  const [caFileInput, setCaFileInput] = useState("");
  const [runUserInput, setRunUserInput] = useState("");
  const [signingPubkeyInput, setSigningPubkeyInput] = useState("");
  const [allowHttp, setAllowHttp] = useState(false);
  const [skipSigVerify, setSkipSigVerify] = useState(false);
  const [skipSystemd, setSkipSystemd] = useState(false);
  const [onlineRelayEnabled, setOnlineRelayEnabled] = useState(false);
  const [onlineRelayListenAddr, setOnlineRelayListenAddr] = useState("");
  const [onlineRelayMaxConns, setOnlineRelayMaxConns] = useState("32");
  const [showUninstallSnippet, setShowUninstallSnippet] = useState(false);
  const [copiedUninstallCmd, setCopiedUninstallCmd] = useState(false);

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

  // Reset transient state when modal closes; load server default Agent ingress URL when opening
  useEffect(() => {
    if (!open) {
      // Invalidate any in-flight token/offline/default-URL requests immediately (R-13).
      modalGenRef.current += 1;
      setIssuingToken(false);
      setOfflineSubmitting(false);
      setSavingDefaultUrl(false);
      setSavedDefaultAgentUrl("");
      setEnvDefaultAgentUrl("");
      setAgentServerUrl(defaults.httpOrigin);
      setServerUrl(defaults.serverUrl);
      setServerAddr(defaults.serverAddr);
      setOnlineError(null);
      setOfflineError(null);
      setTokenInfo(null);
      setRemainingSec(0);
      setDetectedNode(null);
      setCopiedCmd(false);
      setCopiedUninstallCmd(false);
      setOfflineResult(null);
      setCopiedBlock(null);
      setSaveDefaultFeedback(null);
      // Reset relay toggle, advanced options, and all transient checkboxes/inputs on close (R-13).
      setActiveTab("online");
      setOnlineArch("auto");
      setOnlineNodeName("");
      setOnlineTagsInput("");
      setShowAdvancedOptions(false);
      setDownloadBaseInput("");
      setCaFileInput("");
      setRunUserInput("");
      setSigningPubkeyInput("");
      setAllowHttp(false);
      setSkipSigVerify(false);
      setSkipSystemd(false);
      setShowUninstallSnippet(false);
      setOnlineRelayEnabled(false);
      setOnlineRelayListenAddr("");
      setOnlineRelayMaxConns("32");
      setOfflineName("");
      setOfflineArch("amd64");
      setOfflineTagsInput("");
      setConnectMode("direct");
      setProxyUrl("");
      setViaRelayNodeId("");
      setShowAdvancedServer(false);
      setRelayEnabled(false);
      setRelayListenAddr("");
      setRelayMaxConns("32");
      agentUrlTouchedRef.current = false;
      offlineEndpointTouchedRef.current = false;
      baselineNodeMapRef.current = new Map();
      appliedPresetTagsRef.current = new Set();
      return undefined;
    }

    const controller = new AbortController();
    void api.settings
      .get(controller.signal)
      .then((res) => {
        if (controller.signal.aborted) return;
        const saved = (res.agent_server_url ?? "").trim();
        const envDef = (res.env_default_agent_server_url ?? "").trim();
        setSavedDefaultAgentUrl(saved);
        setEnvDefaultAgentUrl(envDef);

        if (!agentUrlTouchedRef.current) {
          const resolved = resolveDefaultAgentServerUrl({
            savedDefault: saved,
            envDefault: envDef,
            browserOrigin: defaults.httpOrigin,
          });
          setAgentServerUrl(resolved.url);
          if (!offlineEndpointTouchedRef.current) {
            const derived = deriveEndpointsFromAgentOrigin(resolved.url);
            if (derived) {
              setServerUrl(derived.serverUrl);
              setServerAddr(derived.serverAddr);
            }
          }
        }
      })
      .catch(() => {
        // Fallback silently to browser origin when settings cannot be loaded.
      });

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => {
      controller.abort();
      window.removeEventListener("keydown", onKeyDown);
    };
  }, [open, onClose, defaults.httpOrigin, defaults.serverUrl, defaults.serverAddr]);

  // Keep Tab 2 offline server endpoints synced with Agent ingress URL unless manually overridden
  useEffect(() => {
    if (!open || offlineEndpointTouchedRef.current) return;
    const derived = deriveEndpointsFromAgentOrigin(agentServerUrl);
    if (derived) {
      setServerUrl(derived.serverUrl);
      setServerAddr(derived.serverAddr);
    }
  }, [open, agentServerUrl]);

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
    const reqGen = modalGenRef.current;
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
          if (!mountedRef.current || modalGenRef.current !== reqGen) return;
          setDetectedNode(updated as ExtendedNodeDTO);
          onNodesChanged();
        })
        .catch(() => {
          if (!mountedRef.current || modalGenRef.current !== reqGen) return;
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

  const serverUrlCheck = validateAgentServerUrl(agentServerUrl);
  const normalizedAgentUrl =
    serverUrlCheck.ok && serverUrlCheck.value
      ? serverUrlCheck.value.normalized
      : "";
  const isAgentUrlHttp =
    serverUrlCheck.ok && serverUrlCheck.value?.scheme === "http";

  const agentUrlSourceBadge = (() => {
    if (!normalizedAgentUrl) return null;
    if (savedDefaultAgentUrl && normalizedAgentUrl === savedDefaultAgentUrl) {
      return { label: "已保存默认", style: SEMANTIC_STYLES.emerald.badge };
    }
    if (envDefaultAgentUrl && normalizedAgentUrl === envDefaultAgentUrl) {
      return { label: "环境变量默认", style: SEMANTIC_STYLES.blue.badge };
    }
    if (normalizedAgentUrl === defaults.httpOrigin.replace(/\/+$/, "").toLowerCase()) {
      return { label: "当前浏览器", style: SEMANTIC_STYLES.slate.badge };
    }
    return { label: "自定义接入域名", style: SEMANTIC_STYLES.amber.badge };
  })();

  const onlineValidation = validateOnlineInstallOptions(
    {
      serverUrl: agentServerUrl,
      token: tokenInfo?.register_token ?? "",
      arch: onlineArch,
      name: onlineNodeName,
      tags: onlineTags,
      downloadBase: downloadBaseInput,
      caFile: caFileInput,
      user: runUserInput,
      signingPubkey: signingPubkeyInput,
      allowHttp,
      skipSigVerify,
      skipSystemd,
      relayEnabled: onlineRelayEnabled,
      relayListenAddr: onlineRelayListenAddr,
      relayMaxConnections: onlineRelayMaxConns,
    },
    { requireToken: false }
  );

  const fieldErrors = onlineValidation.ok ? {} : onlineValidation.fieldErrors;
  const onlineWarnings = onlineValidation.warnings;
  const hasAdvancedFieldErrors = Boolean(
    fieldErrors.downloadBase ||
      fieldErrors.caFile ||
      fieldErrors.user ||
      fieldErrors.signingPubkey ||
      fieldErrors.allowHttp ||
      fieldErrors.relayListenAddr ||
      fieldErrors.relayMaxConnections
  );
  const activeAdvancedCount = countActiveAdvancedInstallOptions({
    downloadBase: downloadBaseInput,
    caFile: caFileInput,
    user: runUserInput,
    signingPubkey: signingPubkeyInput,
    allowHttp,
    skipSigVerify,
    skipSystemd,
    relayEnabled: onlineRelayEnabled,
  });

  const installCommandResult = tokenInfo
    ? buildOnlineInstallCommand({
        serverUrl: agentServerUrl,
        token: tokenInfo.register_token,
        arch: onlineArch,
        name: onlineNodeName,
        tags: onlineTags,
        downloadBase: downloadBaseInput,
        caFile: caFileInput,
        user: runUserInput,
        signingPubkey: signingPubkeyInput,
        allowHttp,
        skipSigVerify,
        skipSystemd,
        relayEnabled: onlineRelayEnabled,
        relayListenAddr: onlineRelayListenAddr,
        relayMaxConnections: onlineRelayMaxConns,
      })
    : null;
  const installCommand =
    installCommandResult && installCommandResult.ok
      ? installCommandResult.command
      : "";

  const uninstallCmdResult = buildUninstallCommand({
    serverUrl: agentServerUrl,
    caFile: caFileInput,
  });
  const uninstallCommand = uninstallCmdResult.ok
    ? uninstallCmdResult.value
    : "";

  const handleSaveDefaultAgentUrl = async () => {
    setSaveDefaultFeedback(null);
    if (!serverUrlCheck.ok || !serverUrlCheck.value) {
      setSaveDefaultFeedback({
        type: "error",
        text: serverUrlCheck.ok
          ? "请输入有效的 Agent 接入地址"
          : serverUrlCheck.error,
      });
      return;
    }

    const reqGen = modalGenRef.current;
    setSavingDefaultUrl(true);
    try {
      const target = serverUrlCheck.value.normalized;
      const res = await api.settings.updateAgentServerUrl(target);
      if (!mountedRef.current || modalGenRef.current !== reqGen) return;
      const persisted = res.agent_server_url ?? target;
      setSavedDefaultAgentUrl(persisted);
      setAgentServerUrl(persisted);
      setSaveDefaultFeedback({
        type: "success",
        text: `已将 ${persisted} 设为默认接入地址`,
      });
    } catch (err) {
      if (!mountedRef.current || modalGenRef.current !== reqGen) return;
      setSaveDefaultFeedback({
        type: "error",
        text:
          err instanceof APIError
            ? err.message
            : "保存默认 Agent 接入地址失败",
      });
    } finally {
      if (mountedRef.current && modalGenRef.current === reqGen) {
        setSavingDefaultUrl(false);
      }
    }
  };

  const handleGenerateInstallCommand = async () => {
    if (!onlineValidation.ok) {
      setOnlineError(onlineValidation.error);
      return;
    }

    const reqGen = modalGenRef.current;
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
      if (!mountedRef.current || modalGenRef.current !== reqGen) return;
      setTokenInfo(resp);
      setRemainingSec(resp.ttl_seconds || 900);
    } catch (err) {
      if (!mountedRef.current || modalGenRef.current !== reqGen) return;
      setOnlineError(
        err instanceof APIError ? err.message : "生成注册 Token 失败，请重试"
      );
    } finally {
      if (mountedRef.current && modalGenRef.current === reqGen) {
        setIssuingToken(false);
      }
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

  const handleCopyUninstallCmd = async () => {
    if (!uninstallCommand) return;
    const ok = await copyToClipboard(uninstallCommand);
    if (ok) {
      setCopiedUninstallCmd(true);
      window.setTimeout(() => setCopiedUninstallCmd(false), 2000);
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
      if (
        isRelaySelfLoop(relayListenAddr, serverAddr.trim() || defaults.serverAddr)
      ) {
        setOfflineError(
          "监听地址不可与中心端 TCP/TLS 地址（server.addr）相同，避免形成转发自环"
        );
        return;
      }
    }

    let maxConnsNum: number | undefined;
    if (relayEnabled) {
      const maxCheck = validateRelayMaxConnections(relayMaxConns);
      if (!maxCheck.ok) {
        setOfflineError(maxCheck.error);
        return;
      }
      if (maxCheck.value !== null) {
        maxConnsNum = maxCheck.value;
      }
    }

    const reqGen = modalGenRef.current;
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
          relayEnabled && maxConnsNum !== undefined ? maxConnsNum : undefined,
        tags: payloadTags.length > 0 ? payloadTags : undefined,
      });

      if (!mountedRef.current || modalGenRef.current !== reqGen) return;
      setOfflineResult(result);
      onNodesChanged();
    } catch (err) {
      if (!mountedRef.current || modalGenRef.current !== reqGen) return;
      setOfflineError(
        err instanceof APIError ? err.message : "生成离线节点配置失败，请重试"
      );
    } finally {
      if (mountedRef.current && modalGenRef.current === reqGen) {
        setOfflineSubmitting(false);
      }
    }
  };

  const binaryFilename = `apis-agent-linux-${offlineArch}`;
  const binaryInstallCmd = buildOfflineBinaryInstallCommand({
    serverUrl: normalizedAgentUrl || defaults.httpOrigin,
    arch: offlineArch,
  });
  const effectiveOfflineServerUrl = serverUrl.trim() || defaults.serverUrl;
  const systemdCmd = offlineResult
    ? buildSystemdSetupCommand(offlineResult.name, {
        allowInsecureTransport: /^(ws|http):\/\//i.test(
          effectiveOfflineServerUrl
        ),
      })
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
                支持公网一键接入（可选开启 Relay）、HTTP/SOCKS5 代理及 L4 TLS 中继离线部署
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
                    {detectedNode.relay_listen_addr?.trim() && (
                      <div className="mt-2 flex flex-wrap items-center justify-between gap-1.5 border-t border-emerald-500/20 pt-2 text-[11px]">
                        <span
                          className={cn(
                            "inline-flex items-center gap-1 rounded-full px-2 py-0.5 font-mono font-medium",
                            SEMANTIC_STYLES.blue.badge
                          )}
                        >
                          <Radio className="h-3 w-3" />
                          <span>中继监听 {detectedNode.relay_listen_addr}</span>
                        </span>
                        <span className="text-[10px] text-muted-foreground">
                          可在「离线 / 手动配置」中选为上游中继
                        </span>
                      </div>
                    )}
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
                  {/* Basic Section: Agent Ingress URL (--server) */}
                  <div className="space-y-1.5">
                    <div className="flex flex-wrap items-center justify-between gap-1.5">
                      <label
                        htmlFor="online-agent-server-url"
                        className="inline-flex items-center gap-1.5 text-xs font-medium text-foreground"
                      >
                        <Globe className="h-3.5 w-3.5 text-primary" />
                        <span>Agent 接入地址（Server URL / 域名）</span>
                        <span className="text-rose-500">*</span>
                      </label>
                      {agentUrlSourceBadge && (
                        <span
                          data-testid="agent-url-source-badge"
                          className={cn(
                            "inline-flex items-center rounded-full px-2 py-0.5 text-[10px] font-medium",
                            agentUrlSourceBadge.style
                          )}
                        >
                          {agentUrlSourceBadge.label}
                        </span>
                      )}
                    </div>

                    <div className="flex flex-col gap-2 sm:flex-row">
                      <input
                        id="online-agent-server-url"
                        type="text"
                        value={agentServerUrl}
                        onChange={(e) => {
                          agentUrlTouchedRef.current = true;
                          setAgentServerUrl(e.target.value);
                          setSaveDefaultFeedback(null);
                          setOnlineError(null);
                        }}
                        placeholder="https://agent.example.com 或 http://10.0.0.2:8080"
                        data-testid="online-agent-server-url-input"
                        className={cn(
                          "min-h-[44px] w-full flex-1 rounded-lg border bg-background px-3 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary sm:min-h-[36px]",
                          fieldErrors.serverUrl
                            ? "border-rose-500"
                            : "border-input"
                        )}
                      />
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        disabled={
                          savingDefaultUrl ||
                          !normalizedAgentUrl ||
                          normalizedAgentUrl === savedDefaultAgentUrl
                        }
                        onClick={() => void handleSaveDefaultAgentUrl()}
                        data-testid="save-default-agent-url-btn"
                        className="min-h-[44px] shrink-0 gap-1.5 sm:min-h-[36px]"
                      >
                        {savingDefaultUrl ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : normalizedAgentUrl &&
                          normalizedAgentUrl === savedDefaultAgentUrl ? (
                          <BookmarkCheck className="h-3.5 w-3.5 text-emerald-500" />
                        ) : (
                          <BookmarkCheck className="h-3.5 w-3.5" />
                        )}
                        <span>
                          {normalizedAgentUrl &&
                          normalizedAgentUrl === savedDefaultAgentUrl
                            ? "已是默认"
                            : "设为默认"}
                        </span>
                      </Button>
                    </div>

                    {fieldErrors.serverUrl ? (
                      <p
                        role="alert"
                        className="text-[11px] text-rose-600 dark:text-rose-400"
                      >
                        {fieldErrors.serverUrl}
                      </p>
                    ) : (
                      <p className="text-[11px] text-muted-foreground">
                        用于拉取安装脚本与 Agent 回连中心端；当面板前置 Zero Trust
                        或独立反代时，可填写独立接入域名并设为默认。
                      </p>
                    )}

                    {saveDefaultFeedback && (
                      <p
                        role="status"
                        data-testid="save-default-agent-url-feedback"
                        className={cn(
                          "text-[11px]",
                          saveDefaultFeedback.type === "success"
                            ? "text-emerald-600 dark:text-emerald-400"
                            : "text-rose-600 dark:text-rose-400"
                        )}
                      >
                        {saveDefaultFeedback.text}
                      </p>
                    )}

                    {/* Quick dependency prompt when http:// is used without --allow-http */}
                    {isAgentUrlHttp && !allowHttp && (
                      <div
                        data-testid="http-allow-http-prompt"
                        className="flex items-start justify-between gap-2.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-800 dark:text-amber-300"
                      >
                        <div className="flex items-start gap-2">
                          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                          <span>
                            检测到明文 <code className="font-mono">http://</code>
                            ，脚本默认强制 HTTPS，须显式开启{" "}
                            <code className="font-mono">--allow-http</code>
                            （仅限隔离内网/开发环境）。
                          </span>
                        </div>
                        <button
                          type="button"
                          onClick={() => {
                            setAllowHttp(true);
                            setOnlineError(null);
                          }}
                          data-testid="quick-enable-allow-http-btn"
                          className="shrink-0 rounded-md border border-amber-500/50 bg-background/80 px-2 py-1 font-medium text-amber-800 hover:bg-amber-500/20 dark:text-amber-200"
                        >
                          一键开启
                        </button>
                      </div>
                    )}
                  </div>

                  {/* Basic Section: Arch Selector (--arch) */}
                  <div className="space-y-2">
                    <label className="block text-xs font-medium text-foreground">
                      目标节点架构（<code className="font-mono text-[11px]">--arch</code>）
                    </label>
                    <div className="grid grid-cols-1 gap-2 sm:grid-cols-3">
                      {(
                        [
                          {
                            value: "auto",
                            title: "自动检测（默认）",
                            desc: "省略 --arch，由脚本自动识别",
                          },
                          {
                            value: "amd64",
                            title: "Linux amd64",
                            desc: "x86_64 常规云服务器",
                          },
                          {
                            value: "arm64",
                            title: "Linux arm64",
                            desc: "ARM64 / Graviton / 树莓派",
                          },
                        ] as const
                      ).map((item) => (
                        <label
                          key={item.value}
                          className={cn(
                            "flex min-h-[44px] cursor-pointer items-center gap-2 rounded-lg border px-3 py-2 text-xs transition-colors",
                            onlineArch === item.value
                              ? "border-primary bg-primary/10 text-foreground"
                              : "border-border bg-background/60 text-muted-foreground hover:bg-accent/50"
                          )}
                        >
                          <input
                            type="radio"
                            name="online-arch"
                            value={item.value}
                            checked={onlineArch === item.value}
                            onChange={() => setOnlineArch(item.value)}
                            className="accent-primary"
                          />
                          <div className="min-w-0">
                            <div className="truncate font-mono font-semibold text-foreground">
                              {item.title}
                            </div>
                            <div className="truncate text-[10px] text-muted-foreground">
                              {item.desc}
                            </div>
                          </div>
                        </label>
                      ))}
                    </div>
                  </div>

                  {/* Basic Section: Node Name (--name) & Preset Tags (--tags) */}
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <label
                        htmlFor="online-node-name"
                        className="block text-xs font-medium text-foreground"
                      >
                        节点名称（可选，<code className="font-mono text-[11px]">--name</code>）
                      </label>
                      <input
                        id="online-node-name"
                        type="text"
                        value={onlineNodeName}
                        onChange={(e) => {
                          setOnlineNodeName(e.target.value);
                          setOnlineError(null);
                        }}
                        placeholder="留空默认使用目标主机 hostname"
                        data-testid="online-node-name-input"
                        className={cn(
                          "min-h-[44px] w-full rounded-lg border bg-background px-3 py-2 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary sm:min-h-[36px]",
                          fieldErrors.name ? "border-rose-500" : "border-input"
                        )}
                      />
                      {fieldErrors.name && (
                        <p className="text-[11px] text-rose-600 dark:text-rose-400">
                          {fieldErrors.name}
                        </p>
                      )}
                    </div>

                    <div className="space-y-1.5">
                      <label
                        htmlFor="online-preset-tags"
                        className="block text-xs font-medium text-foreground"
                      >
                        预设标签（可选，<code className="font-mono text-[11px]">--tags</code>）
                      </label>
                      <input
                        id="online-preset-tags"
                        type="text"
                        value={onlineTagsInput}
                        onChange={(e) => {
                          setOnlineTagsInput(e.target.value);
                          setOnlineError(null);
                        }}
                        placeholder="prod, web, beijing（逗号或空格分隔）"
                        className="min-h-[44px] w-full rounded-lg border border-input bg-background px-3 py-2 text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none focus:ring-1 focus:ring-primary sm:min-h-[36px]"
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
                  </div>

                  {/* Collapsible Advanced install-agent.sh Options */}
                  <div className="rounded-xl border border-border bg-muted/20">
                    <button
                      type="button"
                      onClick={() => setShowAdvancedOptions((prev) => !prev)}
                      aria-expanded={showAdvancedOptions}
                      aria-controls="online-advanced-install-options"
                      data-testid="toggle-advanced-install-options"
                      className="flex min-h-[44px] w-full items-center justify-between gap-2 px-3.5 py-2 text-xs font-medium text-foreground hover:bg-accent/40 sm:min-h-[38px]"
                    >
                      <span className="inline-flex items-center gap-2">
                        {showAdvancedOptions ? (
                          <ChevronDown className="h-4 w-4 text-muted-foreground" />
                        ) : (
                          <ChevronRight className="h-4 w-4 text-muted-foreground" />
                        )}
                        <SlidersHorizontal className="h-3.5 w-3.5 text-primary" />
                        <span>高级参数配置（安装脚本可选参数）</span>
                      </span>
                      <span className="inline-flex items-center gap-1.5 text-[11px] text-muted-foreground">
                        {!showAdvancedOptions && hasAdvancedFieldErrors && (
                          <span
                            data-testid="advanced-options-error-badge"
                            className={cn(
                              "rounded-full px-2 py-0.5 text-[10px] font-semibold",
                              SEMANTIC_STYLES.rose.badge
                            )}
                          >
                            参数需修正
                          </span>
                        )}
                        {activeAdvancedCount > 0 ? (
                          <span
                            data-testid="advanced-options-count-badge"
                            className={cn(
                              "rounded-full px-2 py-0.5 font-mono text-[10px] font-semibold",
                              SEMANTIC_STYLES.blue.badge
                            )}
                          >
                            已配置 {activeAdvancedCount} 项
                          </span>
                        ) : (
                          <span>默认全部省略</span>
                        )}
                      </span>
                    </button>

                    {showAdvancedOptions && (
                      <div
                        id="online-advanced-install-options"
                        data-testid="advanced-install-options-panel"
                        className="space-y-3.5 border-t border-border px-3.5 py-3.5"
                      >
                        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                          {/* --download-base */}
                          <div className="space-y-1">
                            <label
                              htmlFor="online-download-base"
                              className="block text-[11px] font-medium text-foreground"
                            >
                              下载基址（<code className="font-mono">--download-base</code>）
                            </label>
                            <input
                              id="online-download-base"
                              type="text"
                              value={downloadBaseInput}
                              onChange={(e) => {
                                setDownloadBaseInput(e.target.value);
                                setOnlineError(null);
                              }}
                              placeholder={
                                normalizedAgentUrl
                                  ? `默认 ${normalizedAgentUrl}/downloads`
                                  : "默认 <接入地址>/downloads"
                              }
                              data-testid="online-download-base-input"
                              className={cn(
                                "w-full rounded-md border bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none",
                                fieldErrors.downloadBase
                                  ? "border-rose-500"
                                  : "border-input"
                              )}
                            />
                            {fieldErrors.downloadBase ? (
                              <p className="text-[11px] text-rose-600 dark:text-rose-400">
                                {fieldErrors.downloadBase}
                              </p>
                            ) : (
                              <p className="text-[10px] text-muted-foreground">
                                覆盖 Agent 二进制与 SHA256SUMS 下载基址（留空默认随接入地址）
                              </p>
                            )}
                          </div>

                          {/* --ca-file */}
                          <div className="space-y-1">
                            <label
                              htmlFor="online-ca-file"
                              className="block text-[11px] font-medium text-foreground"
                            >
                              自定义 CA 证书路径（<code className="font-mono">--ca-file</code>）
                            </label>
                            <input
                              id="online-ca-file"
                              type="text"
                              value={caFileInput}
                              onChange={(e) => {
                                setCaFileInput(e.target.value);
                                setOnlineError(null);
                              }}
                              placeholder="/etc/ssl/certs/apis-ca.pem"
                              data-testid="online-ca-file-input"
                              className={cn(
                                "w-full rounded-md border bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none",
                                fieldErrors.caFile
                                  ? "border-rose-500"
                                  : "border-input"
                              )}
                            />
                            {fieldErrors.caFile ? (
                              <p className="text-[11px] text-rose-600 dark:text-rose-400">
                                {fieldErrors.caFile}
                              </p>
                            ) : (
                              <p className="text-[10px] text-muted-foreground">
                                同步附加到外层 <code className="font-mono">curl --cacert</code> 与 Agent TLS 配置
                              </p>
                            )}
                          </div>

                          {/* --user */}
                          <div className="space-y-1">
                            <label
                              htmlFor="online-run-user"
                              className="block text-[11px] font-medium text-foreground"
                            >
                              非 root 运行用户（<code className="font-mono">--user</code>）
                            </label>
                            <input
                              id="online-run-user"
                              type="text"
                              value={runUserInput}
                              onChange={(e) => {
                                setRunUserInput(e.target.value);
                                setOnlineError(null);
                              }}
                              placeholder="留空默认 root（如 apis-agent）"
                              data-testid="online-run-user-input"
                              className={cn(
                                "w-full rounded-md border bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none",
                                fieldErrors.user
                                  ? "border-rose-500"
                                  : "border-input"
                              )}
                            />
                            {fieldErrors.user ? (
                              <p className="text-[11px] text-rose-600 dark:text-rose-400">
                                {fieldErrors.user}
                              </p>
                            ) : (
                              <p className="text-[10px] text-muted-foreground">
                                以目标主机已有非 root 用户运行并启用最小权限 systemd 加固
                              </p>
                            )}
                          </div>

                          {/* --signing-pubkey */}
                          <div className="space-y-1">
                            <label
                              htmlFor="online-signing-pubkey"
                              className="block text-[11px] font-medium text-foreground"
                            >
                              自定义签名公钥（<code className="font-mono">--signing-pubkey</code>）
                            </label>
                            <input
                              id="online-signing-pubkey"
                              type="text"
                              disabled={skipSigVerify}
                              value={signingPubkeyInput}
                              onChange={(e) => {
                                setSigningPubkeyInput(e.target.value);
                                setOnlineError(null);
                              }}
                              placeholder={
                                skipSigVerify
                                  ? "已跳过签名校验，此项不生效"
                                  : "留空使用内置官方 Ed25519 公钥（44 位 Base64 或 PEM 路径）"
                              }
                              data-testid="online-signing-pubkey-input"
                              className={cn(
                                "w-full rounded-md border bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none disabled:cursor-not-allowed disabled:opacity-55",
                                fieldErrors.signingPubkey
                                  ? "border-rose-500"
                                  : "border-input"
                              )}
                            />
                            {fieldErrors.signingPubkey ? (
                              <p className="text-[11px] text-rose-600 dark:text-rose-400">
                                {fieldErrors.signingPubkey}
                              </p>
                            ) : (
                              <p className="text-[10px] text-muted-foreground">
                                {skipSigVerify
                                  ? "已开启 --skip-sig-verify，命令行将自动省略此参数"
                                  : "仅在自建签名发布源时覆盖"}
                              </p>
                            )}
                          </div>
                        </div>

                        {/* Directional L4 TLS Relay Mode */}
                        <div className="space-y-2.5 border-t border-border/70 pt-3">
                          <div
                            className={cn(
                              "space-y-2.5 rounded-lg border p-3 transition-colors",
                              onlineRelayEnabled
                                ? fieldErrors.relayListenAddr ||
                                  fieldErrors.relayMaxConnections
                                  ? "border-rose-500/50 bg-rose-500/5"
                                  : "border-blue-500/45 bg-blue-500/5"
                                : "border-border bg-background/60"
                            )}
                          >
                            <label className="flex min-h-[44px] cursor-pointer items-center justify-between gap-3 sm:min-h-[38px]">
                              <div className="flex min-w-0 items-center gap-2">
                                <Radio className="h-4 w-4 shrink-0 text-blue-500" />
                                <div className="min-w-0">
                                  <div className="text-xs font-medium text-foreground">
                                    作为中继节点（开启 Relay 模式，
                                    <code className="font-mono text-[11px]">
                                      --enable-relay
                                    </code>
                                    ）
                                  </div>
                                  <div className="text-[11px] text-muted-foreground">
                                    仅 L4 TLS 盲转发至固定中心端地址，不解密下游流量
                                  </div>
                                </div>
                              </div>
                              <input
                                type="checkbox"
                                checked={onlineRelayEnabled}
                                onChange={(e) => {
                                  setOnlineRelayEnabled(e.target.checked);
                                  setCopiedCmd(false);
                                  setOnlineError(null);
                                }}
                                data-testid="online-relay-enabled-checkbox"
                                className="h-4 w-4 shrink-0 accent-primary"
                              />
                            </label>

                            {onlineRelayEnabled && (
                              <div
                                data-testid="online-relay-config-fields"
                                className="space-y-2.5 border-t border-border/70 pt-2.5"
                              >
                                <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                                  <div className="space-y-1 sm:col-span-2">
                                    <label
                                      htmlFor="online-relay-listen"
                                      className="block text-[11px] font-medium text-foreground"
                                    >
                                      内网监听地址（
                                      <code className="font-mono">
                                        --relay-listen
                                      </code>
                                      ） <span className="text-rose-500">*</span>
                                    </label>
                                    <input
                                      id="online-relay-listen"
                                      type="text"
                                      value={onlineRelayListenAddr}
                                      onChange={(e) => {
                                        setOnlineRelayListenAddr(e.target.value);
                                        setCopiedCmd(false);
                                        setOnlineError(null);
                                      }}
                                      placeholder="10.0.1.10:9443（严禁 0.0.0.0 或公网 IP）"
                                      data-testid="online-relay-listen-input"
                                      className={cn(
                                        "min-h-[44px] w-full rounded-md border bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none sm:min-h-[36px]",
                                        fieldErrors.relayListenAddr
                                          ? "border-rose-500"
                                          : "border-input"
                                      )}
                                    />
                                    {fieldErrors.relayListenAddr && (
                                      <p
                                        role="alert"
                                        data-testid="online-relay-listen-error"
                                        className="text-[11px] text-rose-600 dark:text-rose-400"
                                      >
                                        {fieldErrors.relayListenAddr}
                                      </p>
                                    )}
                                  </div>

                                  <div className="space-y-1">
                                    <label
                                      htmlFor="online-relay-max-conns"
                                      className="block text-[11px] font-medium text-foreground"
                                    >
                                      最大承载连接数（
                                      <code className="font-mono">
                                        --relay-max-connections
                                      </code>
                                      ）
                                    </label>
                                    <input
                                      id="online-relay-max-conns"
                                      type="number"
                                      min={1}
                                      max={1024}
                                      value={onlineRelayMaxConns}
                                      onChange={(e) => {
                                        setOnlineRelayMaxConns(e.target.value);
                                        setCopiedCmd(false);
                                        setOnlineError(null);
                                      }}
                                      placeholder="默认 32"
                                      data-testid="online-relay-max-conns-input"
                                      className={cn(
                                        "min-h-[44px] w-full rounded-md border bg-background px-2.5 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none sm:min-h-[36px]",
                                        fieldErrors.relayMaxConnections
                                          ? "border-rose-500"
                                          : "border-input"
                                      )}
                                    />
                                    {fieldErrors.relayMaxConnections ? (
                                      <p
                                        role="alert"
                                        data-testid="online-relay-max-conns-error"
                                        className="text-[11px] text-rose-600 dark:text-rose-400"
                                      >
                                        {fieldErrors.relayMaxConnections}
                                      </p>
                                    ) : (
                                      <p className="text-[10px] text-muted-foreground">
                                        默认 32（未修改时命令自动省略）
                                      </p>
                                    )}
                                  </div>
                                </div>

                                <p className="text-[11px] leading-relaxed text-amber-800 dark:text-amber-300">
                                  安全规范：必须绑定具体内网网卡 IP 与端口，严禁填写{" "}
                                  <code className="font-mono">0.0.0.0</code>、
                                  <code className="font-mono">::</code> 或公网 IP。L4
                                  盲转发端口不含源 IP 鉴权，建议在宿主机防火墙/安全组中仅放行需要接入的下游内网 IP。
                                </p>

                                {onlineWarnings.relayLoopback && (
                                  <div
                                    data-testid="online-relay-loopback-warning"
                                    className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 px-2.5 py-2 text-[11px] text-amber-800 dark:text-amber-300"
                                  >
                                    <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                                    <span>{onlineWarnings.relayLoopback}</span>
                                  </div>
                                )}

                                {onlineWarnings.relayPrivilegedPortNonRoot && (
                                  <div
                                    data-testid="online-relay-privileged-port-warning"
                                    className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 px-2.5 py-2 text-[11px] text-amber-800 dark:text-amber-300"
                                  >
                                    <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                                    <span>
                                      {onlineWarnings.relayPrivilegedPortNonRoot}
                                    </span>
                                  </div>
                                )}

                                {onlineWarnings.relayPlaintextHttp && (
                                  <div
                                    data-testid="online-relay-plaintext-warning"
                                    className="flex items-start gap-2 rounded-md border border-rose-500/40 bg-rose-500/10 px-2.5 py-2 text-[11px] text-rose-700 dark:text-rose-300"
                                  >
                                    <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                                    <span>
                                      {onlineWarnings.relayPlaintextHttp}
                                    </span>
                                  </div>
                                )}
                              </div>
                            )}
                          </div>
                        </div>

                        {/* Boolean Flags */}
                        <div className="space-y-2 border-t border-border/70 pt-3">
                          <label
                            className={cn(
                              "flex min-h-[44px] cursor-pointer items-start justify-between gap-3 rounded-lg border px-3 py-2 text-xs transition-colors sm:min-h-[38px]",
                              allowHttp
                                ? "border-amber-500/50 bg-amber-500/10"
                                : "border-border bg-background/60 hover:bg-accent/40"
                            )}
                          >
                            <div className="min-w-0">
                              <div className="font-medium text-foreground">
                                允许明文 HTTP（<code className="font-mono text-[11px]">--allow-http</code>）
                              </div>
                              <div className="text-[11px] text-amber-700 dark:text-amber-300">
                                仅限隔离内网/开发环境使用；会同时在 systemd 中附加{" "}
                                <code className="font-mono">--allow-insecure-transport</code>
                              </div>
                            </div>
                            <input
                              type="checkbox"
                              checked={allowHttp}
                              onChange={(e) => {
                                setAllowHttp(e.target.checked);
                                setOnlineError(null);
                              }}
                              data-testid="online-allow-http-checkbox"
                              className="mt-1 h-4 w-4 shrink-0 accent-amber-500"
                            />
                          </label>

                          <label
                            className={cn(
                              "flex min-h-[44px] cursor-pointer items-start justify-between gap-3 rounded-lg border px-3 py-2 text-xs transition-colors sm:min-h-[38px]",
                              skipSigVerify
                                ? "border-amber-500/50 bg-amber-500/10"
                                : "border-border bg-background/60 hover:bg-accent/40"
                            )}
                          >
                            <div className="min-w-0">
                              <div className="font-medium text-foreground">
                                跳过签名校验（<code className="font-mono text-[11px]">--skip-sig-verify</code>）
                              </div>
                              <div className="text-[11px] text-amber-700 dark:text-amber-300">
                                跳过 <code className="font-mono">SHA256SUMS.sig</code> Ed25519
                                验签（仅限未签名本地/开发构建，生产环境严禁开启）
                              </div>
                            </div>
                            <input
                              type="checkbox"
                              checked={skipSigVerify}
                              onChange={(e) => {
                                setSkipSigVerify(e.target.checked);
                                setOnlineError(null);
                              }}
                              data-testid="online-skip-sig-verify-checkbox"
                              className="mt-1 h-4 w-4 shrink-0 accent-amber-500"
                            />
                          </label>

                          <label
                            className={cn(
                              "flex min-h-[44px] cursor-pointer items-start justify-between gap-3 rounded-lg border px-3 py-2 text-xs transition-colors sm:min-h-[38px]",
                              skipSystemd
                                ? "border-primary/50 bg-primary/10"
                                : "border-border bg-background/60 hover:bg-accent/40"
                            )}
                          >
                            <div className="min-w-0">
                              <div className="font-medium text-foreground">
                                跳过 systemd 注册（<code className="font-mono text-[11px]">--skip-systemd</code>）
                              </div>
                              <div className="text-[11px] text-muted-foreground">
                                仅安装二进制与 <code className="font-mono">/etc/apis-agent/config.yaml</code>，不创建/启动服务（适用于容器或非 systemd 环境）
                              </div>
                            </div>
                            <input
                              type="checkbox"
                              checked={skipSystemd}
                              onChange={(e) => {
                                setSkipSystemd(e.target.checked);
                                setOnlineError(null);
                              }}
                              data-testid="online-skip-systemd-checkbox"
                              className="mt-1 h-4 w-4 shrink-0 accent-primary"
                            />
                          </label>
                        </div>

                        {fieldErrors.allowHttp && (
                          <div
                            role="alert"
                            className="flex items-start gap-2 rounded-md border border-rose-500/40 bg-rose-500/10 px-2.5 py-2 text-[11px] text-rose-700 dark:text-rose-300"
                          >
                            <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                            <span>{fieldErrors.allowHttp}</span>
                          </div>
                        )}
                      </div>
                    )}
                  </div>

                  {!onlineValidation.ok &&
                    !showAdvancedOptions &&
                    hasAdvancedFieldErrors && (
                      <div
                        role="alert"
                        data-testid="collapsed-advanced-error-banner"
                        className="flex items-center justify-between gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
                      >
                        <div className="flex min-w-0 items-start gap-2">
                          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                          <span>高级参数配置有误：{onlineValidation.error}</span>
                        </div>
                        <button
                          type="button"
                          onClick={() => setShowAdvancedOptions(true)}
                          className="shrink-0 rounded-md border border-rose-500/40 bg-background/80 px-2.5 py-1 text-[11px] font-medium text-rose-700 hover:bg-rose-500/15 dark:text-rose-200"
                        >
                          展开修正
                        </button>
                      </div>
                    )}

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
                      disabled={issuingToken || !onlineValidation.ok}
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
                          disabled={tokenExpired || !installCommand}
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

                      {installCommandResult && !installCommandResult.ok ? (
                        <div
                          role="alert"
                          className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-700 dark:text-rose-300"
                        >
                          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                          <span>
                            当前参数存在校验错误，请修正后复制：{installCommandResult.error}
                          </span>
                        </div>
                      ) : (
                        <div className="rounded-lg border border-slate-800 bg-slate-950 p-3 text-slate-100">
                          <pre
                            data-testid="install-command-block"
                            className="apis-terminal-scroll overflow-x-auto text-xs leading-relaxed whitespace-pre"
                          >
                            <code>{installCommand}</code>
                          </pre>
                        </div>
                      )}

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

                  {/* Standalone Synced Uninstall Command Disclosure (--uninstall) */}
                  <div className="rounded-lg border border-border/70 bg-muted/15">
                    <button
                      type="button"
                      onClick={() => setShowUninstallSnippet((prev) => !prev)}
                      aria-expanded={showUninstallSnippet}
                      aria-controls="online-uninstall-command-panel"
                      data-testid="toggle-uninstall-command-snippet"
                      className="flex min-h-[40px] w-full items-center justify-between gap-2 px-3 py-2 text-[11px] font-medium text-muted-foreground hover:text-foreground"
                    >
                      <span className="inline-flex items-center gap-1.5">
                        {showUninstallSnippet ? (
                          <ChevronDown className="h-3.5 w-3.5" />
                        ) : (
                          <ChevronRight className="h-3.5 w-3.5" />
                        )}
                        <Trash2 className="h-3 w-3" />
                        <span>卸载节点命令参考（--uninstall）</span>
                      </span>
                      <span className="font-mono text-[10px]">
                        联动当前接入地址
                      </span>
                    </button>
                    {showUninstallSnippet && (
                      <div
                        id="online-uninstall-command-panel"
                        className="space-y-2 border-t border-border/70 p-3"
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="text-[11px] text-muted-foreground">
                            停止服务并彻底清理二进制、systemd 单元与配置文件
                          </span>
                          <Button
                            type="button"
                            size="sm"
                            variant="outline"
                            disabled={!uninstallCommand}
                            onClick={() => void handleCopyUninstallCmd()}
                            data-testid="copy-uninstall-command-btn"
                            className="min-h-[44px] sm:min-h-[30px]"
                          >
                            {copiedUninstallCmd ? (
                              <Check className="h-3 w-3 text-emerald-500" />
                            ) : (
                              <Copy className="h-3 w-3" />
                            )}
                            <span>{copiedUninstallCmd ? "已复制" : "复制"}</span>
                          </Button>
                        </div>
                        {uninstallCommand ? (
                          <div className="rounded-lg border border-slate-800 bg-slate-950 p-2.5 text-slate-100">
                            <pre
                              data-testid="uninstall-command-block"
                              className="apis-terminal-scroll overflow-x-auto text-xs leading-relaxed whitespace-pre"
                            >
                              <code>{uninstallCommand}</code>
                            </pre>
                          </div>
                        ) : (
                          <p className="text-[11px] text-rose-600 dark:text-rose-400">
                            请先填写合法的 Agent 接入地址以生成卸载命令。
                          </p>
                        )}
                      </div>
                    )}
                  </div>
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
                    <a
                      href="/downloads/SHA256SUMS.sig"
                      download="SHA256SUMS.sig"
                      className="inline-flex min-h-[44px] items-center gap-1.5 rounded-md border border-input bg-background px-2.5 text-xs font-medium text-muted-foreground shadow-sm hover:bg-accent hover:text-foreground sm:min-h-[32px]"
                    >
                      <Download className="h-3.5 w-3.5" />
                      <span className="font-mono">SHA256SUMS.sig</span>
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
                  aria-expanded={showAdvancedServer}
                  className="flex w-full items-center justify-between text-[11px] font-medium text-muted-foreground hover:text-foreground"
                >
                  <span>中心端接入地址（默认随 Agent 接入域名联动）</span>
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
                        onChange={(e) => {
                          offlineEndpointTouchedRef.current = true;
                          setServerAddr(e.target.value);
                        }}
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
                        onChange={(e) => {
                          offlineEndpointTouchedRef.current = true;
                          setServerUrl(e.target.value);
                        }}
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
