import {
  APIError,
  getAuthToken,
  type ConnectMode,
  type NodeDTO,
  type NodeMetrics,
  type NodeStatus,
} from "@/lib/api";
import type { NodeAvailability } from "@/lib/semantics";
import type {
  RealtimeNodeState,
  RealtimeNodeUpgradeState,
} from "@/stores/sseStore";
import { isUpgradeStatusActive } from "@/stores/sseUpgradeReducer";

// ============================================================================
// Extended Node & Registration Types (aligned with internal/server/api/*.go)
// ============================================================================

export type NodeArch = "amd64" | "arm64";

export interface ExtendedNodeDTO extends NodeDTO {
  transport?: string;
  revoked?: boolean;
}

export interface ExtendedNodeDetailResponse {
  node: ExtendedNodeDTO;
  downstream_nodes?: ExtendedNodeDTO[];
}

export interface RegisterTokenResponse {
  register_token: string;
  expires_at: string;
  ttl_seconds: number;
}

export interface OfflineNodeRequest {
  name: string;
  server_addr?: string;
  server_url?: string;
  proxy_url?: string;
  connect_mode?: ConnectMode;
  relay_enabled?: boolean;
  relay_listen_addr?: string;
  relay_max_connections?: number;
  via_relay_node_id?: string;
  via_relay_addr?: string;
  tags?: string[];
  node_context?: string;
}

export interface OfflineNodeResponse {
  node_id: string;
  name: string;
  node_secret: string;
  config_yaml: string;
}

export interface NormalizedMetrics {
  cpuPct?: number;
  memPct?: number;
  diskPct?: number;
  load1m?: number;
  uptimeSec?: number;
  runningTasks: string[];
}

export interface HeartbeatSample {
  timestamp: number;
  cpuPct: number;
  memPct: number;
  diskPct: number;
}

// ============================================================================
// Local Fetch Helpers (without modifying shared web/src/lib/api.ts)
// ============================================================================

async function nodesPostRequest<T>(path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {
    Accept: "application/json",
  };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  const token = getAuthToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }

  let response: Response;
  try {
    response = await fetch(path, {
      method: "POST",
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      credentials: "include",
    });
  } catch (err) {
    throw new APIError("无法连接到 APIS 服务端，请检查服务是否已启动", 0, {
      code: "network_error",
      details: err,
    });
  }

  const contentType = response.headers.get("content-type") || "";
  let parsedBody: unknown = undefined;
  if (response.status !== 204) {
    if (contentType.includes("application/json")) {
      try {
        parsedBody = await response.json();
      } catch {
        parsedBody = undefined;
      }
    } else {
      try {
        const text = await response.text();
        parsedBody = text || undefined;
      } catch {
        parsedBody = undefined;
      }
    }
  }

  if (!response.ok) {
    const bodyObj =
      parsedBody && typeof parsedBody === "object"
        ? (parsedBody as Record<string, unknown>)
        : null;
    const message =
      (typeof bodyObj?.message === "string" && bodyObj.message) ||
      (typeof bodyObj?.error === "string" && bodyObj.error) ||
      (typeof parsedBody === "string" && parsedBody.trim()) ||
      `请求失败 (${response.status})`;
    const code =
      typeof bodyObj?.code === "string"
        ? bodyObj.code
        : typeof bodyObj?.error === "string"
          ? bodyObj.error
          : undefined;
    throw new APIError(message, response.status, {
      code,
      details: parsedBody,
    });
  }

  return parsedBody as T;
}

export const nodesApi = {
  issueRegisterToken: () =>
    nodesPostRequest<RegisterTokenResponse>("/api/v1/register-tokens"),

  createOfflineNode: (payload: OfflineNodeRequest) =>
    nodesPostRequest<OfflineNodeResponse>("/api/v1/nodes/offline", payload),
};

// ============================================================================
// Domain Helpers & Validation
// ============================================================================

function toFiniteNumber(val: unknown): number | undefined {
  if (typeof val === "number" && Number.isFinite(val)) {
    return val;
  }
  return undefined;
}

/**
 * Extracts normalized metrics supporting both protocol snake_case (`cpu_pct`, `mem_pct`, `disk_pct`)
 * and legacy aliases (`cpu_percent`, `mem_percent`, `disk_percent`).
 */
export function extractNodeMetrics(
  metrics?: NodeMetrics | null
): NormalizedMetrics {
  if (!metrics || typeof metrics !== "object") {
    return { runningTasks: [] };
  }
  const raw = metrics as Record<string, unknown>;
  const cpuPct = toFiniteNumber(raw.cpu_pct) ?? toFiniteNumber(raw.cpu_percent);
  const memPct = toFiniteNumber(raw.mem_pct) ?? toFiniteNumber(raw.mem_percent);
  const diskPct =
    toFiniteNumber(raw.disk_pct) ?? toFiniteNumber(raw.disk_percent);
  const load1m =
    toFiniteNumber(raw.load_1m) ??
    (Array.isArray(raw.load_avg) ? toFiniteNumber(raw.load_avg[0]) : undefined);
  const uptimeSec = toFiniteNumber(raw.uptime_sec);
  const runningTasks = Array.isArray(raw.running_tasks)
    ? raw.running_tasks.filter((item): item is string => typeof item === "string")
    : [];

  return { cpuPct, memPct, diskPct, load1m, uptimeSec, runningTasks };
}

export function isRelayNode(node: ExtendedNodeDTO): boolean {
  return (
    Boolean(node.relay_listen_addr && node.relay_listen_addr.trim() !== "") ||
    (node.downstream_count ?? 0) > 0
  );
}

export function mergeNodeWithSSE(
  node: ExtendedNodeDTO,
  sseState?: RealtimeNodeState,
  sseUpgrade?: RealtimeNodeUpgradeState
): ExtendedNodeDTO {
  let merged = node;
  if (sseState) {
    merged = {
      ...merged,
      status: sseState.status ?? merged.status,
      via_relay_node_id:
        sseState.viaRelayNodeId !== undefined
          ? sseState.viaRelayNodeId
          : merged.via_relay_node_id,
      metrics: sseState.metrics ?? merged.metrics,
      last_heartbeat_at: sseState.lastHeartbeatAt ?? merged.last_heartbeat_at,
      agent_version: sseState.agentVersion ?? merged.agent_version,
      agent_commit:
        sseState.agentCommit !== undefined
          ? sseState.agentCommit
          : merged.agent_commit,
      os_name: sseState.osName ?? merged.os_name,
      arch: sseState.arch ?? merged.arch,
      capabilities: sseState.capabilities ?? merged.capabilities,
      self_update:
        sseState.selfUpdate !== undefined
          ? sseState.selfUpdate
          : merged.self_update,
    };
  }
  if (sseUpgrade) {
    if (isUpgradeStatusActive(sseUpgrade.status)) {
      merged = {
        ...merged,
        active_upgrade: {
          upgrade_id: sseUpgrade.upgradeId,
          batch_id: sseUpgrade.batchId,
          from_version: sseUpgrade.fromVersion,
          target_version: sseUpgrade.targetVersion,
          status: sseUpgrade.status,
          progress_pct: sseUpgrade.progressPct,
          error_code: sseUpgrade.errorCode,
          error_message: sseUpgrade.errorMessage,
          created_at: sseUpgrade.updatedAt,
        },
      };
    } else if (
      !merged.active_upgrade ||
      merged.active_upgrade.upgrade_id === sseUpgrade.upgradeId
    ) {
      merged = {
        ...merged,
        active_upgrade: null,
        agent_version:
          sseUpgrade.status === "succeeded" && sseUpgrade.targetVersion
            ? sseUpgrade.targetVersion
            : merged.agent_version,
      };
    }
  }
  return merged;
}

export function getDisplayAvailability(
  node: ExtendedNodeDTO
): NodeAvailability {
  if (node.status === "relay_lost") return "relay_lost";
  if (node.status === "offline") return "offline";
  const metrics = extractNodeMetrics(node.metrics);
  if (metrics.runningTasks.length > 0) {
    return "running";
  }
  return "online";
}

export function getEffectiveNodeStatus(node: ExtendedNodeDTO): NodeStatus {
  if (node.status === "online" || node.status === "relay_lost") {
    return node.status;
  }
  return "offline";
}

export function parseTagsInput(raw: string): string[] {
  const parts = raw
    .split(/[,，\s]+/)
    .map((item) => item.trim())
    .filter(Boolean);
  return Array.from(new Set(parts));
}

export function countRunes(text: string): number {
  return Array.from(text).length;
}

/**
 * Validates proxy_url for standard proxy mode:
 * must use http://, https://, socks5://, or socks5h:// and include a valid host.
 */
export function validateProxyUrl(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) {
    return "请输入标准代理地址（如 http://10.0.0.1:8080 或 socks5://10.0.0.1:1080）";
  }
  const lower = trimmed.toLowerCase();
  const validScheme =
    lower.startsWith("http://") ||
    lower.startsWith("https://") ||
    lower.startsWith("socks5://") ||
    lower.startsWith("socks5h://");
  if (!validScheme) {
    return "代理地址必须以 http://、https://、socks5:// 或 socks5h:// 开头";
  }
  try {
    const parsed = new URL(trimmed);
    if (!parsed.hostname) {
      return "代理地址缺少有效主机名或 IP";
    }
  } catch {
    return "代理地址格式无效，请检查协议、主机与端口";
  }
  return null;
}

/**
 * Strictly enforces AGENTS.md Section 4 (Relay Mode Security Rule):
 * Relay listen_addr must specify a concrete internal interface IP/host + port,
 * never 0.0.0.0, ::, *, or missing port.
 */
export function validateRelayListenAddr(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) {
    return "开启 Relay 模式时必须填写内网监听地址（如 10.0.1.10:9443）";
  }

  let host = "";
  let portStr = "";

  if (trimmed.startsWith("[")) {
    const closeIdx = trimmed.indexOf("]");
    if (closeIdx === -1 || trimmed[closeIdx + 1] !== ":") {
      return "IPv6 监听地址格式应为 [具体内网IPv6]:端口";
    }
    host = trimmed.slice(1, closeIdx).trim();
    portStr = trimmed.slice(closeIdx + 2).trim();
  } else {
    const lastColon = trimmed.lastIndexOf(":");
    if (lastColon <= 0 || trimmed.indexOf(":") !== lastColon) {
      return "监听地址必须为 内网IP:端口 格式（例如 10.0.1.10:9443）";
    }
    host = trimmed.slice(0, lastColon).trim();
    portStr = trimmed.slice(lastColon + 1).trim();
  }

  if (!host) {
    return "监听地址缺少具体绑定的内网 IP";
  }

  const normalizedHost = host.toLowerCase();
  if (
    normalizedHost === "0.0.0.0" ||
    normalizedHost === "::" ||
    normalizedHost === "*" ||
    normalizedHost === "::0" ||
    normalizedHost === "0:0:0:0:0:0:0:0"
  ) {
    return "安全红线拦截：严禁监听 0.0.0.0 / :: / * 等通配地址，必须绑定具体内网网卡 IP";
  }

  if (!/^\d+$/.test(portStr)) {
    return "监听端口必须为 1-65535 之间的数字";
  }
  const port = Number(portStr);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return "监听端口必须在 1-65535 范围内";
  }

  return null;
}

export function deriveDefaultServerEndpoints(): {
  serverUrl: string;
  serverAddr: string;
  httpOrigin: string;
} {
  if (typeof window === "undefined") {
    return {
      serverUrl: "wss://apis.example.com/api/v1/agent/ws",
      serverAddr: "apis.example.com:443",
      httpOrigin: "https://apis.example.com",
    };
  }
  const { protocol, hostname, port, host, origin } = window.location;
  const isHttps = protocol === "https:";
  const wsProto = isHttps ? "wss:" : "ws:";
  const resolvedPort = port || (isHttps ? "443" : "80");
  const addrHost = hostname.includes(":") ? `[${hostname}]` : hostname;
  return {
    serverUrl: `${wsProto}//${host}/api/v1/agent/ws`,
    serverAddr: `${addrHost}:${resolvedPort}`,
    httpOrigin: origin,
  };
}

export function buildSystemdSetupCommand(
  nodeName: string,
  options?: { allowInsecureTransport?: boolean }
): string {
  const safeDesc = nodeName.replace(/[\r\n]/g, " ").trim() || "managed-node";
  const execStart = options?.allowInsecureTransport
    ? "/usr/local/bin/apis-agent -config /etc/apis-agent/config.yaml --allow-insecure-transport"
    : "/usr/local/bin/apis-agent -config /etc/apis-agent/config.yaml";
  return `sudo tee /etc/systemd/system/apis-agent.service > /dev/null <<'EOF'
[Unit]
Description=APIS Managed Node Agent (${safeDesc})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=${execStart}
Restart=always
RestartSec=5
LimitNOFILE=65536
NoNewPrivileges=false

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable --now apis-agent
sudo systemctl status apis-agent --no-pager`;
}

// ============================================================================
// Formatting & Browser Utilities
// ============================================================================

export function formatRelativeTime(iso?: string | null): string {
  if (!iso) return "从未上报";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "未知";
  const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (diffSec < 10) return "刚刚";
  if (diffSec < 60) return `${diffSec} 秒前`;
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin} 分钟前`;
  const diffHour = Math.floor(diffMin / 60);
  if (diffHour < 24) return `${diffHour} 小时前`;
  const diffDay = Math.floor(diffHour / 24);
  return `${diffDay} 天前`;
}

export function formatDateTime(iso?: string | null): string {
  if (!iso) return "--";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  });
}

export function formatUptime(sec?: number): string {
  if (typeof sec !== "number" || !Number.isFinite(sec) || sec < 0) return "--";
  const days = Math.floor(sec / 86400);
  const hours = Math.floor((sec % 86400) / 3600);
  const mins = Math.floor((sec % 3600) / 60);
  if (days > 0) return `${days}d ${hours}h ${mins}m`;
  if (hours > 0) return `${hours}h ${mins}m`;
  return `${mins}m`;
}

export function formatDurationMs(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return "--";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  return `${(ms / 1000).toFixed(2)}s`;
}

export function formatCountdown(seconds: number): string {
  const clamped = Math.max(0, Math.floor(seconds));
  const m = Math.floor(clamped / 60);
  const s = clamped % 60;
  return `${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
}

export async function copyToClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fallback below
  }
  try {
    const textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.style.position = "fixed";
    textarea.style.left = "-9999px";
    textarea.style.top = "0";
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}

export function downloadTextFile(filename: string, content: string): void {
  const blob = new Blob([content], { type: "text/yaml;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
  URL.revokeObjectURL(url);
}
