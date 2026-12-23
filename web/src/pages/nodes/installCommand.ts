/**
 * Pure URL normalization, parameter validation, POSIX Shell escaping, and
 * `scripts/install-agent.sh` command builders.
 *
 * Strictly aligned with:
 * - `scripts/install-agent.sh` (`parse_args`, `validate_http_url`, `validate_node_name`, `validate_run_user`)
 * - `internal/server/api/settings.go` (`normalizeAgentServerURL`)
 */

export type InstallArchOption = "auto" | "amd64" | "arm64";
export type AgentServerUrlSource = "saved" | "env" | "browser";

export const DEFAULT_RELAY_MAX_CONNECTIONS = 32;
export const MAX_RELAY_CONNECTIONS = 1024;

export interface OnlineInstallOptions {
  serverUrl: string;
  token: string;
  arch?: InstallArchOption;
  name?: string;
  tags?: string[];
  downloadBase?: string;
  caFile?: string;
  user?: string;
  signingPubkey?: string;
  allowHttp?: boolean;
  skipSigVerify?: boolean;
  skipSystemd?: boolean;
  relayEnabled?: boolean;
  relayListenAddr?: string;
  relayMaxConnections?: string | number;
}

export interface InstallValidationFieldErrors {
  serverUrl?: string;
  token?: string;
  arch?: string;
  name?: string;
  tags?: string;
  downloadBase?: string;
  caFile?: string;
  user?: string;
  signingPubkey?: string;
  allowHttp?: string;
  relayListenAddr?: string;
  relayMaxConnections?: string;
}

export interface OnlineInstallWarnings {
  relayLoopback?: string;
  relayPlaintextHttp?: string;
  relayPrivilegedPortNonRoot?: string;
}

export interface ParsedRelayListenAddr {
  normalized: string;
  host: string;
  canonicalIP: string;
  port: number;
  isIPv6: boolean;
  isLoopback: boolean;
}

export type ValidationResult<T> =
  | { ok: true; value: T }
  | { ok: false; error: string };

export interface NormalizedAgentUrl {
  normalized: string;
  scheme: "http" | "https";
  host: string;
  port: string;
}

const CONTROL_CHAR_RE = /[\x00-\x1f\x7f]/;
const WHITESPACE_OR_CONTROL_RE = /[\s\x00-\x1f\x7f]/;
const POSIX_USERNAME_RE = /^[a-z_][a-z0-9_-]*[$]?$/;
const DNS_LABEL_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const DIGITS_ONLY_RE = /^\d+$/;
const STRICT_POSITIVE_INT_RE = /^[1-9]\d*$/;
const IPV6_HEX_GROUP_RE = /^[0-9a-fA-F]{1,4}$/;
const IPV6_ZONE_RE = /^[a-zA-Z0-9._-]+$/;

function parseIPv4Octets(
  host: string
): [number, number, number, number] | null {
  const parts = host.split(".");
  if (parts.length !== 4) return null;
  const nums: number[] = [];
  for (const part of parts) {
    if (!DIGITS_ONLY_RE.test(part) || part.length > 3) return null;
    if (part.length > 1 && part.startsWith("0")) return null;
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 255) return null;
    nums.push(n);
  }
  return [nums[0], nums[1], nums[2], nums[3]];
}

function isValidIPv4(host: string): boolean {
  return parseIPv4Octets(host) !== null;
}

function parseIPv6ToGroups(ip: string): number[] | null {
  if (!ip || !ip.includes(":")) return null;
  if (!/^[0-9a-fA-F:.]+$/.test(ip)) return null;

  const doubleColonParts = ip.split("::");
  if (doubleColonParts.length > 2) return null;

  const parseSegment = (seg: string, allowTrailingIPv4: boolean): number[] | null => {
    if (!seg) return [];
    const tokens = seg.split(":");
    const out: number[] = [];
    for (let i = 0; i < tokens.length; i++) {
      const tok = tokens[i];
      if (!tok) return null;
      if (tok.includes(".")) {
        if (!allowTrailingIPv4 || i !== tokens.length - 1) return null;
        const octets = parseIPv4Octets(tok);
        if (!octets) return null;
        out.push((octets[0] << 8) | octets[1], (octets[2] << 8) | octets[3]);
      } else {
        if (!IPV6_HEX_GROUP_RE.test(tok)) return null;
        out.push(Number.parseInt(tok, 16));
      }
    }
    return out;
  };

  if (doubleColonParts.length === 1) {
    const groups = parseSegment(doubleColonParts[0], true);
    if (!groups || groups.length !== 8) return null;
    return groups;
  }

  const left = parseSegment(doubleColonParts[0], false);
  const right = parseSegment(doubleColonParts[1], true);
  if (!left || !right) return null;
  const missing = 8 - (left.length + right.length);
  if (missing < 1) return null;
  return [...left, ...new Array<number>(missing).fill(0), ...right];
}

function canonicalIPv4Key(octets: [number, number, number, number]): string {
  return `${octets[0]}.${octets[1]}.${octets[2]}.${octets[3]}`;
}

function canonicalIPv6Key(groups: number[]): string {
  return groups.map((g) => g.toString(16).padStart(4, "0")).join(":");
}

function classifyIPv4ForRelay(
  octets: [number, number, number, number]
): ValidationResult<{ canonicalIP: string; isLoopback: boolean }> {
  const [a, b, c, d] = octets;
  if (a === 0 && b === 0 && c === 0 && d === 0) {
    return {
      ok: false,
      error:
        "安全红线拦截：严禁监听 0.0.0.0 / :: / * 等通配或未指定地址，必须绑定具体内网网卡 IP",
    };
  }
  if ((a === 255 && b === 255 && c === 255 && d === 255) || (a >= 224 && a <= 239)) {
    return {
      ok: false,
      error: "安全红线拦截：严禁绑定组播或广播地址作为中继监听地址",
    };
  }

  const isLoopback = a === 127;
  const isPrivate =
    a === 10 ||
    (a === 172 && b >= 16 && b <= 31) ||
    (a === 192 && b === 168);
  const isLinkLocal = a === 169 && b === 254;
  const isCGNAT = a === 100 && b >= 64 && b <= 127;

  if (!(isLoopback || isPrivate || isLinkLocal || isCGNAT)) {
    return {
      ok: false,
      error:
        "安全红线拦截：仅允许绑定私网 / CGNAT / 链路本地 / 环回 IP，严禁绑定公网 IP",
    };
  }

  return {
    ok: true,
    value: {
      canonicalIP: canonicalIPv4Key(octets),
      isLoopback,
    },
  };
}

/**
 * Strictly parses and validates a Relay listen_addr literal aligned with
 * `internal/agent/relay/config.go` and `internal/server/hub/relay_addr.go`
 * (production ports strictly in [1, 65535]).
 */
export function parseRelayListenAddr(
  raw: string
): ValidationResult<ParsedRelayListenAddr> {
  if (CONTROL_CHAR_RE.test(raw)) {
    return {
      ok: false,
      error: "监听地址不可包含换行符、回车或 ASCII 控制字符",
    };
  }
  const trimmed = raw.trim();
  if (!trimmed) {
    return {
      ok: false,
      error: "开启 Relay 模式时必须填写内网监听地址（如 10.0.1.10:9443）",
    };
  }
  if (WHITESPACE_OR_CONTROL_RE.test(trimmed)) {
    return {
      ok: false,
      error: "监听地址不可包含空格、换行符或控制字符",
    };
  }
  if (/[/?#@\\]/.test(trimmed)) {
    return {
      ok: false,
      error: "监听地址不可包含路径、查询参数或认证符号",
    };
  }

  let host = "";
  let portStr = "";
  let isBracketed = false;

  if (trimmed.startsWith("[")) {
    isBracketed = true;
    const closeIdx = trimmed.indexOf("]");
    if (closeIdx <= 1 || trimmed[closeIdx + 1] !== ":") {
      return {
        ok: false,
        error: "IPv6 监听地址格式应为 [具体内网IPv6]:端口（如 [fd00::1]:9443）",
      };
    }
    host = trimmed.slice(1, closeIdx);
    portStr = trimmed.slice(closeIdx + 2);
    if (host.includes("[") || host.includes("]")) {
      return {
        ok: false,
        error: "IPv6 监听地址格式无效",
      };
    }
  } else {
    const firstColon = trimmed.indexOf(":");
    const lastColon = trimmed.lastIndexOf(":");
    if (firstColon !== lastColon) {
      return {
        ok: false,
        error: "IPv6 监听地址必须使用方括号包裹（如 [fd00::1]:9443）",
      };
    }
    if (lastColon <= 0) {
      return {
        ok: false,
        error: "监听地址必须为 内网IP:端口 格式（例如 10.0.1.10:9443）",
      };
    }
    host = trimmed.slice(0, lastColon);
    portStr = trimmed.slice(lastColon + 1);
    if (host.includes("[") || host.includes("]")) {
      return {
        ok: false,
        error: "监听地址格式无效，请检查方括号位置",
      };
    }
  }

  if (!STRICT_POSITIVE_INT_RE.test(portStr)) {
    return {
      ok: false,
      error: "监听端口必须为 1 ~ 65535 之间的纯数字（不可含前导零或端口 0）",
    };
  }
  const port = Number(portStr);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return {
      ok: false,
      error: "监听端口必须在 1 ~ 65535 范围内",
    };
  }

  if (isBracketed) {
    let ipPart = host;
    let zone = "";
    const pctIdx = host.indexOf("%");
    if (pctIdx !== -1) {
      if (host.indexOf("%", pctIdx + 1) !== -1) {
        return { ok: false, error: "IPv6 区域标识（%zone）格式无效" };
      }
      ipPart = host.slice(0, pctIdx);
      zone = host.slice(pctIdx + 1);
      if (!zone || !IPV6_ZONE_RE.test(zone)) {
        return { ok: false, error: "IPv6 区域标识（%zone）格式无效" };
      }
    }

    const groups = parseIPv6ToGroups(ipPart);
    if (!groups) {
      return {
        ok: false,
        error: "方括号内须为合法 IPv6 字面量（禁止 IPv4、域名或非法格式）",
      };
    }

    const isIPv4Mapped =
      groups[0] === 0 &&
      groups[1] === 0 &&
      groups[2] === 0 &&
      groups[3] === 0 &&
      groups[4] === 0 &&
      groups[5] === 0xffff;

    if (isIPv4Mapped) {
      if (zone !== "") {
        return {
          ok: false,
          error: "IPv6 网卡区域标识（%zone）仅允许用于链路本地单播地址（fe80::/10）",
        };
      }
      const mappedOctets: [number, number, number, number] = [
        (groups[6] >> 8) & 0xff,
        groups[6] & 0xff,
        (groups[7] >> 8) & 0xff,
        groups[7] & 0xff,
      ];
      const v4Check = classifyIPv4ForRelay(mappedOctets);
      if (!v4Check.ok) {
        return v4Check;
      }
      return {
        ok: true,
        value: {
          normalized: trimmed,
          host,
          canonicalIP: v4Check.value.canonicalIP,
          port,
          isIPv6: true,
          isLoopback: v4Check.value.isLoopback,
        },
      };
    }

    const isLinkLocalUnicast = (groups[0] & 0xffc0) === 0xfe80;
    if (zone !== "" && !isLinkLocalUnicast) {
      return {
        ok: false,
        error: "IPv6 网卡区域标识（%zone）仅允许用于链路本地单播地址（fe80::/10）",
      };
    }
    if (groups.every((g) => g === 0)) {
      return {
        ok: false,
        error:
          "安全红线拦截：严禁监听 0.0.0.0 / :: / * 等通配或未指定地址，必须绑定具体内网网卡 IP",
      };
    }
    if ((groups[0] & 0xff00) === 0xff00) {
      return {
        ok: false,
        error: "安全红线拦截：严禁绑定组播或广播地址作为中继监听地址",
      };
    }

    const isLoopback =
      groups[0] === 0 &&
      groups[1] === 0 &&
      groups[2] === 0 &&
      groups[3] === 0 &&
      groups[4] === 0 &&
      groups[5] === 0 &&
      groups[6] === 0 &&
      groups[7] === 1;
    const isULA = (groups[0] & 0xfe00) === 0xfc00;

    if (!(isLoopback || isULA || isLinkLocalUnicast)) {
      return {
        ok: false,
        error:
          "安全红线拦截：仅允许绑定内网 ULA / 链路本地 / 环回 IPv6，严禁绑定公网 IPv6",
      };
    }

    return {
      ok: true,
      value: {
        normalized: trimmed,
        host,
        canonicalIP: canonicalIPv6Key(groups),
        port,
        isIPv6: true,
        isLoopback,
      },
    };
  }

  if (host === "*") {
    return {
      ok: false,
      error:
        "安全红线拦截：严禁监听 0.0.0.0 / :: / * 等通配或未指定地址，必须绑定具体内网网卡 IP",
    };
  }

  const octets = parseIPv4Octets(host);
  if (!octets) {
    return {
      ok: false,
      error:
        "监听地址主机须为合法内网 IP 字面量（禁止域名、通配符或含前导零的 IPv4 段）",
    };
  }

  const v4Check = classifyIPv4ForRelay(octets);
  if (!v4Check.ok) {
    return v4Check;
  }

  return {
    ok: true,
    value: {
      normalized: trimmed,
      host,
      canonicalIP: v4Check.value.canonicalIP,
      port,
      isIPv6: false,
      isLoopback: v4Check.value.isLoopback,
    },
  };
}

/**
 * Strictly enforces AGENTS.md Section 4 (Relay Mode Security Rule).
 * Shared by Tab 1 (online install) and Tab 2 (offline/manual setup).
 */
export function validateRelayListenAddr(raw: string): string | null {
  const res = parseRelayListenAddr(raw);
  return res.ok ? null : res.error;
}

function canonicalizeTargetHostIP(host: string): string | null {
  const cleaned =
    host.startsWith("[") && host.endsWith("]") ? host.slice(1, -1) : host;
  const pctIdx = cleaned.indexOf("%");
  const ipOnly = pctIdx === -1 ? cleaned : cleaned.slice(0, pctIdx);

  const octets = parseIPv4Octets(ipOnly);
  if (octets) {
    return canonicalIPv4Key(octets);
  }
  const groups = parseIPv6ToGroups(ipOnly);
  if (!groups) return null;
  if (
    groups[0] === 0 &&
    groups[1] === 0 &&
    groups[2] === 0 &&
    groups[3] === 0 &&
    groups[4] === 0 &&
    groups[5] === 0xffff
  ) {
    return canonicalIPv4Key([
      (groups[6] >> 8) & 0xff,
      groups[6] & 0xff,
      (groups[7] >> 8) & 0xff,
      groups[7] & 0xff,
    ]);
  }
  return canonicalIPv6Key(groups);
}

/**
 * Checks whether a valid relay listen_addr loops back to server.addr (`host:port`).
 */
export function isRelaySelfLoop(
  listenAddr: string,
  serverAddr: string
): boolean {
  const parsed = parseRelayListenAddr(listenAddr);
  if (!parsed.ok) return false;

  const trimmedSrv = serverAddr.trim();
  if (!trimmedSrv) return false;

  let srvHost = "";
  let srvPortStr = "";
  if (trimmedSrv.startsWith("[")) {
    const closeIdx = trimmedSrv.indexOf("]");
    if (closeIdx <= 1 || trimmedSrv[closeIdx + 1] !== ":") return false;
    srvHost = trimmedSrv.slice(0, closeIdx + 1);
    srvPortStr = trimmedSrv.slice(closeIdx + 2);
  } else {
    const lastColon = trimmedSrv.lastIndexOf(":");
    if (lastColon <= 0 || trimmedSrv.indexOf(":") !== lastColon) return false;
    srvHost = trimmedSrv.slice(0, lastColon);
    srvPortStr = trimmedSrv.slice(lastColon + 1);
  }

  if (!STRICT_POSITIVE_INT_RE.test(srvPortStr)) return false;
  const srvPort = Number(srvPortStr);
  if (srvPort !== parsed.value.port) return false;

  const srvCanonicalIP = canonicalizeTargetHostIP(srvHost);
  if (srvCanonicalIP !== null) {
    return srvCanonicalIP === parsed.value.canonicalIP;
  }

  if (parsed.value.isLoopback) {
    const lowerHost = srvHost.toLowerCase().replace(/\.+$/, "");
    if (lowerHost === "localhost" || lowerHost.endsWith(".localhost")) {
      return true;
    }
  }
  return false;
}

/**
 * Validates optional relay max_connections (1..1024; empty returns null -> default 32).
 */
export function validateRelayMaxConnections(
  raw?: string | number
): ValidationResult<number | null> {
  if (raw === undefined || raw === null) {
    return { ok: true, value: null };
  }
  if (typeof raw === "number") {
    if (
      !Number.isInteger(raw) ||
      raw < 1 ||
      raw > MAX_RELAY_CONNECTIONS
    ) {
      return {
        ok: false,
        error: `中继最大连接数须为 1 ~ ${MAX_RELAY_CONNECTIONS} 之间的整数`,
      };
    }
    return { ok: true, value: raw };
  }

  if (CONTROL_CHAR_RE.test(raw)) {
    return {
      ok: false,
      error: "中继最大连接数不能包含换行符或控制字符",
    };
  }
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: true, value: null };
  }
  if (!STRICT_POSITIVE_INT_RE.test(trimmed)) {
    return {
      ok: false,
      error: `中继最大连接数须为 1 ~ ${MAX_RELAY_CONNECTIONS} 之间的正整数（不可含前导零或非数字字符）`,
    };
  }
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 1 || n > MAX_RELAY_CONNECTIONS) {
    return {
      ok: false,
      error: `中继最大连接数须为 1 ~ ${MAX_RELAY_CONNECTIONS} 之间的整数`,
    };
  }
  return { ok: true, value: n };
}

function isValidDnsOrIPv4Host(host: string): boolean {
  if (!host || host.length > 253) return false;
  if (isValidIPv4(host)) return true;
  if (host.startsWith(".") || host.endsWith(".")) return false;
  const labels = host.split(".");
  for (const label of labels) {
    if (!DNS_LABEL_RE.test(label)) return false;
  }
  return true;
}

function isValidBracketedIPv6(ipStr: string): boolean {
  if (!ipStr || !ipStr.includes(":")) return false;
  if (!/^[0-9a-fA-F:.]+$/.test(ipStr)) return false;
  try {
    const parsed = new URL(`http://[${ipStr}]`);
    return parsed.hostname.startsWith("[") && parsed.hostname.endsWith("]");
  } catch {
    return false;
  }
}

function parseAuthority(
  authority: string,
  scheme: "http" | "https"
): ValidationResult<{ host: string; port: string; normalizedHostPort: string }> {
  if (!authority) {
    return { ok: false, error: "地址缺少有效主机名或 IP" };
  }

  let host = "";
  let portStr = "";

  if (authority.startsWith("[")) {
    const closeIdx = authority.indexOf("]");
    if (closeIdx <= 1) {
      return { ok: false, error: "IPv6 地址格式无效，应使用方括号包裹" };
    }
    const ipStr = authority.slice(1, closeIdx);
    if (!isValidBracketedIPv6(ipStr)) {
      return { ok: false, error: "IPv6 主机地址格式无效" };
    }
    host = `[${ipStr.toLowerCase()}]`;
    const after = authority.slice(closeIdx + 1);
    if (after !== "") {
      if (!after.startsWith(":")) {
        return { ok: false, error: "IPv6 主机后包含非法字符" };
      }
      portStr = after.slice(1);
      if (!portStr) {
        return { ok: false, error: "端口号不能为空" };
      }
    }
  } else {
    const firstColon = authority.indexOf(":");
    const lastColon = authority.lastIndexOf(":");
    if (firstColon !== lastColon) {
      return { ok: false, error: "IPv6 地址必须使用方括号包裹（如 [2001:db8::1]）" };
    }
    if (firstColon !== -1) {
      host = authority.slice(0, firstColon).toLowerCase();
      portStr = authority.slice(firstColon + 1);
      if (!portStr) {
        return { ok: false, error: "端口号不能为空" };
      }
    } else {
      host = authority.toLowerCase();
    }
    if (!isValidDnsOrIPv4Host(host)) {
      return { ok: false, error: "主机名或 IPv4 地址格式无效" };
    }
  }

  let normalizedPort = "";
  if (portStr !== "") {
    if (!DIGITS_ONLY_RE.test(portStr)) {
      return { ok: false, error: "端口必须为 1 ~ 65535 之间的整数" };
    }
    const portNum = Number(portStr);
    if (!Number.isInteger(portNum) || portNum < 1 || portNum > 65535) {
      return { ok: false, error: "端口必须在 1 ~ 65535 范围内" };
    }
    const canonicalPort = String(portNum);
    if (
      !(
        (scheme === "https" && canonicalPort === "443") ||
        (scheme === "http" && canonicalPort === "80")
      )
    ) {
      normalizedPort = canonicalPort;
    }
  }

  const normalizedHostPort = normalizedPort ? `${host}:${normalizedPort}` : host;
  return {
    ok: true,
    value: { host, port: normalizedPort, normalizedHostPort },
  };
}

/**
 * Validates and normalizes the Agent ingress URL (`--server` / `agent_server_url`).
 * Strictly mirrors backend `normalizeAgentServerURL` in `internal/server/api/settings.go`:
 * - Trims surrounding spaces and trailing slashes.
 * - Rejects whitespace, newlines, and ASCII control characters.
 * - Accepts only `http://` or `https://` pure origins (`scheme://host[:port]`) with no path/query/fragment/userinfo.
 */
export function validateAgentServerUrl(
  raw: string,
  opts?: { allowEmpty?: boolean }
): ValidationResult<NormalizedAgentUrl | null> {
  const trimmed = raw.trim();
  if (!trimmed) {
    if (opts?.allowEmpty) {
      return { ok: true, value: null };
    }
    return {
      ok: false,
      error: "请输入 Agent 接入地址（如 https://agent.example.com）",
    };
  }

  if (WHITESPACE_OR_CONTROL_RE.test(trimmed)) {
    return {
      ok: false,
      error: "接入地址不可包含空格、换行符或控制字符",
    };
  }

  const lower = trimmed.toLowerCase();
  let scheme: "http" | "https";
  let rest: string;
  if (lower.startsWith("https://")) {
    scheme = "https";
    rest = trimmed.slice("https://".length);
  } else if (lower.startsWith("http://")) {
    scheme = "http";
    rest = trimmed.slice("http://".length);
  } else {
    return {
      ok: false,
      error: "接入地址必须以 https:// 或 http:// 开头",
    };
  }

  rest = rest.replace(/\/+$/, "");
  if (!rest) {
    return { ok: false, error: "接入地址缺少有效域名或 IP" };
  }
  if (/[/?#@\\]/.test(rest)) {
    return {
      ok: false,
      error:
        "接入地址仅允许填写协议、域名/IP 与可选端口（不含路径、查询参数或认证信息）",
    };
  }

  const parsedAuth = parseAuthority(rest, scheme);
  if (!parsedAuth.ok) {
    return parsedAuth;
  }

  const { host, port, normalizedHostPort } = parsedAuth.value;
  return {
    ok: true,
    value: {
      normalized: `${scheme}://${normalizedHostPort}`,
      scheme,
      host,
      port,
    },
  };
}

export function normalizeAgentServerUrl(raw: string): string | null {
  const res = validateAgentServerUrl(raw);
  if (!res.ok || !res.value) return null;
  return res.value.normalized;
}

/**
 * Resolves the initial Agent ingress URL using strict priority:
 * 1. Saved system setting (`agent_server_url`)
 * 2. Backend env default (`env_default_agent_server_url`)
 * 3. Current browser `window.location.origin`
 */
export function resolveDefaultAgentServerUrl(input: {
  savedDefault?: string | null;
  envDefault?: string | null;
  browserOrigin?: string | null;
}): { url: string; source: AgentServerUrlSource } {
  const saved = input.savedDefault
    ? normalizeAgentServerUrl(input.savedDefault)
    : null;
  if (saved) {
    return { url: saved, source: "saved" };
  }

  const env = input.envDefault ? normalizeAgentServerUrl(input.envDefault) : null;
  if (env) {
    return { url: env, source: "env" };
  }

  const browser = input.browserOrigin
    ? normalizeAgentServerUrl(input.browserOrigin)
    : null;
  if (browser) {
    return { url: browser, source: "browser" };
  }

  return { url: "https://apis.example.com", source: "browser" };
}

/**
 * Derives offline `server.url` (`ws(s)://...`) and `server.addr` (`host:port`)
 * from an Agent ingress origin URL.
 */
export function deriveEndpointsFromAgentOrigin(origin: string): {
  httpOrigin: string;
  serverUrl: string;
  serverAddr: string;
} | null {
  const parsed = validateAgentServerUrl(origin);
  if (!parsed.ok || !parsed.value) return null;

  const { normalized, scheme, host, port } = parsed.value;
  const wsScheme = scheme === "https" ? "wss" : "ws";
  const effectivePort = port || (scheme === "https" ? "443" : "80");
  const hostPortForUrl = port ? `${host}:${port}` : host;

  return {
    httpOrigin: normalized,
    serverUrl: `${wsScheme}://${hostPortForUrl}/api/v1/agent/ws`,
    serverAddr: `${host}:${effectivePort}`,
  };
}

/**
 * Validates optional `--download-base <URL>`. Allows subpaths (e.g. GitHub Releases
 * or internal mirror paths), rejects query/fragment/userinfo/whitespace/control chars.
 */
export function validateDownloadBaseUrl(
  raw: string
): ValidationResult<{ normalized: string; scheme: "http" | "https" } | null> {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: true, value: null };
  }
  if (WHITESPACE_OR_CONTROL_RE.test(trimmed)) {
    return {
      ok: false,
      error: "下载基址不可包含空格、换行符或控制字符",
    };
  }

  const lower = trimmed.toLowerCase();
  let scheme: "http" | "https";
  let rest: string;
  if (lower.startsWith("https://")) {
    scheme = "https";
    rest = trimmed.slice("https://".length);
  } else if (lower.startsWith("http://")) {
    scheme = "http";
    rest = trimmed.slice("http://".length);
  } else {
    return {
      ok: false,
      error: "下载基址必须以 https:// 或 http:// 开头",
    };
  }

  if (/[?#@\\]/.test(rest)) {
    return {
      ok: false,
      error: "下载基址不能包含查询参数、锚点或认证信息",
    };
  }

  const slashIdx = rest.indexOf("/");
  const authority = slashIdx === -1 ? rest : rest.slice(0, slashIdx);
  const pathPart =
    slashIdx === -1 ? "" : rest.slice(slashIdx).replace(/\/+$/, "");

  const parsedAuth = parseAuthority(authority, scheme);
  if (!parsedAuth.ok) {
    return parsedAuth;
  }

  return {
    ok: true,
    value: {
      normalized: `${scheme}://${parsedAuth.value.normalizedHostPort}${pathPart}`,
      scheme,
    },
  };
}

/**
 * Validates optional `--name <NAME>` (mirrors `validate_node_name` in `install-agent.sh`).
 */
export function validateInstallNodeName(raw: string): ValidationResult<string> {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: true, value: "" };
  }
  if (CONTROL_CHAR_RE.test(trimmed)) {
    return {
      ok: false,
      error: "节点名称不能包含换行符、回车或 ASCII 控制字符",
    };
  }
  return { ok: true, value: trimmed };
}

/**
 * Validates optional `--user <USER>` (mirrors `validate_run_user` in `install-agent.sh`).
 */
export function validatePosixUsername(raw: string): ValidationResult<string> {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: true, value: "" };
  }
  if (CONTROL_CHAR_RE.test(trimmed) || !POSIX_USERNAME_RE.test(trimmed)) {
    return {
      ok: false,
      error:
        "运行用户须为合法 POSIX 用户名（小写字母或下划线开头，仅含小写字母、数字、下划线或连字符）",
    };
  }
  if (trimmed === "root") {
    return {
      ok: false,
      error: "--user 仅用于指定非 root 用户；如需以 root 运行请留空",
    };
  }
  return { ok: true, value: trimmed };
}

function validateNoControlChars(
  raw: string,
  label: string
): ValidationResult<string> {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: true, value: "" };
  }
  if (CONTROL_CHAR_RE.test(trimmed)) {
    return {
      ok: false,
      error: `${label}不能包含换行符或控制字符`,
    };
  }
  return { ok: true, value: trimmed };
}

/**
 * Safely wraps any string in POSIX single quotes (`'...'`), escaping embedded
 * single quotes as `'\''`. Rejects CR/LF/NUL defensively so a single shell line
 * can never be broken into multiple commands.
 */
export function posixShellQuote(value: string): string {
  if (/[\r\n\0]/.test(value)) {
    throw new Error("posixShellQuote refuses strings containing CR, LF, or NUL");
  }
  return `'${value.replace(/'/g, "'\\''")}'`;
}

export function cleanInstallTags(tags?: string[]): string[] {
  if (!Array.isArray(tags) || tags.length === 0) return [];
  const out: string[] = [];
  const seen = new Set<string>();
  for (const raw of tags) {
    const trimmed = raw.trim();
    if (!trimmed || seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
  }
  return out;
}

export function countActiveAdvancedInstallOptions(
  options: Pick<
    OnlineInstallOptions,
    | "downloadBase"
    | "caFile"
    | "user"
    | "signingPubkey"
    | "allowHttp"
    | "skipSigVerify"
    | "skipSystemd"
    | "relayEnabled"
  >
): number {
  let count = 0;
  if (options.downloadBase?.trim()) count += 1;
  if (options.caFile?.trim()) count += 1;
  if (options.user?.trim()) count += 1;
  if (!options.skipSigVerify && options.signingPubkey?.trim()) count += 1;
  if (options.relayEnabled) count += 1;
  if (options.allowHttp) count += 1;
  if (options.skipSigVerify) count += 1;
  if (options.skipSystemd) count += 1;
  return count;
}

export interface ValidatedOnlineInstallPlan {
  serverUrl: string;
  serverScheme: "http" | "https";
  token: string;
  arch: InstallArchOption;
  name: string;
  tags: string[];
  downloadBase: string;
  downloadBaseScheme: "http" | "https" | null;
  caFile: string;
  user: string;
  signingPubkey: string;
  allowHttp: boolean;
  skipSigVerify: boolean;
  skipSystemd: boolean;
  requiresAllowHttp: boolean;
  relayEnabled: boolean;
  relayListenAddr: string;
  relayMaxConnections: number | null;
  warnings: OnlineInstallWarnings;
}

export function validateOnlineInstallOptions(
  options: OnlineInstallOptions,
  opts?: { requireToken?: boolean }
):
  | { ok: true; plan: ValidatedOnlineInstallPlan; warnings: OnlineInstallWarnings }
  | {
      ok: false;
      error: string;
      fieldErrors: InstallValidationFieldErrors;
      warnings: OnlineInstallWarnings;
    } {
  const fieldErrors: InstallValidationFieldErrors = {};
  const warnings: OnlineInstallWarnings = {};

  const serverCheck = validateAgentServerUrl(options.serverUrl);
  let serverUrl = "";
  let serverScheme: "http" | "https" = "https";
  let derivedServerAddr = "";
  if (!serverCheck.ok || !serverCheck.value) {
    fieldErrors.serverUrl = serverCheck.ok
      ? "请输入有效的 Agent 接入地址"
      : serverCheck.error;
  } else {
    serverUrl = serverCheck.value.normalized;
    serverScheme = serverCheck.value.scheme;
    const effPort =
      serverCheck.value.port || (serverScheme === "https" ? "443" : "80");
    derivedServerAddr = `${serverCheck.value.host}:${effPort}`;
  }

  const token = options.token.trim();
  if (opts?.requireToken !== false) {
    if (!token) {
      fieldErrors.token = "缺少一次性注册 Token";
    } else if (WHITESPACE_OR_CONTROL_RE.test(token)) {
      fieldErrors.token = "注册 Token 格式无效";
    }
  }

  const arch: InstallArchOption = options.arch ?? "auto";
  if (arch !== "auto" && arch !== "amd64" && arch !== "arm64") {
    fieldErrors.arch = "目标架构仅支持自动检测、amd64 或 arm64";
  }

  const nameCheck = validateInstallNodeName(options.name ?? "");
  let name = "";
  if (!nameCheck.ok) {
    fieldErrors.name = nameCheck.error;
  } else {
    name = nameCheck.value;
  }

  const tags = cleanInstallTags(options.tags);
  for (const tag of tags) {
    if (CONTROL_CHAR_RE.test(tag)) {
      fieldErrors.tags = "节点标签不能包含换行符或控制字符";
      break;
    }
  }

  const dlCheck = validateDownloadBaseUrl(options.downloadBase ?? "");
  let downloadBase = "";
  let downloadBaseScheme: "http" | "https" | null = null;
  if (!dlCheck.ok) {
    fieldErrors.downloadBase = dlCheck.error;
  } else if (dlCheck.value) {
    downloadBase = dlCheck.value.normalized;
    downloadBaseScheme = dlCheck.value.scheme;
  }

  const caCheck = validateNoControlChars(options.caFile ?? "", "自定义 CA 证书路径");
  let caFile = "";
  if (!caCheck.ok) {
    fieldErrors.caFile = caCheck.error;
  } else {
    caFile = caCheck.value;
  }

  const userCheck = validatePosixUsername(options.user ?? "");
  let user = "";
  if (!userCheck.ok) {
    fieldErrors.user = userCheck.error;
  } else {
    user = userCheck.value;
  }

  const skipSigVerify = Boolean(options.skipSigVerify);
  let signingPubkey = "";
  if (!skipSigVerify) {
    const pubCheck = validateNoControlChars(
      options.signingPubkey ?? "",
      "自定义签名公钥"
    );
    if (!pubCheck.ok) {
      fieldErrors.signingPubkey = pubCheck.error;
    } else {
      signingPubkey = pubCheck.value;
    }
  }

  const allowHttp = Boolean(options.allowHttp);
  const skipSystemd = Boolean(options.skipSystemd);
  const requiresAllowHttp =
    serverScheme === "http" || downloadBaseScheme === "http";

  if (requiresAllowHttp && !allowHttp) {
    fieldErrors.allowHttp =
      "接入地址或下载基址使用了明文 http://，须显式开启 --allow-http（仅限隔离内网/开发环境）";
  }

  const relayEnabled = Boolean(options.relayEnabled);
  let relayListenAddr = "";
  let relayMaxConnections: number | null = null;
  if (relayEnabled) {
    const relayCheck = parseRelayListenAddr(options.relayListenAddr ?? "");
    if (!relayCheck.ok) {
      fieldErrors.relayListenAddr = relayCheck.error;
    } else {
      relayListenAddr = relayCheck.value.normalized;
      if (
        derivedServerAddr &&
        isRelaySelfLoop(relayListenAddr, derivedServerAddr)
      ) {
        fieldErrors.relayListenAddr =
          "监听地址不可与中心端接入地址（server.addr）相同，避免形成转发自环";
      } else {
        if (relayCheck.value.isLoopback) {
          warnings.relayLoopback =
            "当前监听环回地址，仅本机可达；其他内网主机无法直连此中继（除非配合本地隧道）。";
        }
        if (user && relayCheck.value.port < 1024) {
          warnings.relayPrivilegedPortNonRoot = `已指定非 root 运行用户（--user ${user}），在 NoNewPrivileges=true 加固下绑定 < 1024 特权端口（${relayCheck.value.port}）可能启动失败，建议改用 9443 等高位端口。`;
        }
      }
    }

    const maxConnsCheck = validateRelayMaxConnections(
      options.relayMaxConnections
    );
    if (!maxConnsCheck.ok) {
      fieldErrors.relayMaxConnections = maxConnsCheck.error;
    } else {
      relayMaxConnections = maxConnsCheck.value;
    }

    if (serverScheme === "http" || allowHttp) {
      warnings.relayPlaintextHttp =
        "当前接入地址或选项启用了明文 http://（--allow-http），经由该中继转发的命令与执行回显将无端到端 TLS 加密，仅限完全可信隔离环境。";
    }
  }

  const firstError = Object.values(fieldErrors).find(Boolean);
  if (firstError) {
    return { ok: false, error: firstError, fieldErrors, warnings };
  }

  return {
    ok: true,
    warnings,
    plan: {
      serverUrl,
      serverScheme,
      token,
      arch,
      name,
      tags,
      downloadBase,
      downloadBaseScheme,
      caFile,
      user,
      signingPubkey,
      allowHttp,
      skipSigVerify,
      skipSystemd,
      requiresAllowHttp,
      relayEnabled,
      relayListenAddr,
      relayMaxConnections,
      warnings,
    },
  };
}

/**
 * Builds the concise, POSIX-safe one-click install command for `scripts/install-agent.sh`.
 * Only appends optional flags when explicitly enabled or deviating from script defaults.
 */
export function buildOnlineInstallCommand(
  options: OnlineInstallOptions
):
  | { ok: true; command: string }
  | { ok: false; error: string; fieldErrors: InstallValidationFieldErrors } {
  const validated = validateOnlineInstallOptions(options, { requireToken: true });
  if (!validated.ok) {
    return validated;
  }

  const { plan } = validated;
  const scriptUrl = `${plan.serverUrl}/install.sh`;

  const curlParts = ["curl", "-fsSL"];
  if (plan.caFile) {
    curlParts.push("--cacert", posixShellQuote(plan.caFile));
  }
  curlParts.push(posixShellQuote(scriptUrl));

  const scriptArgs: string[] = [
    "--server",
    posixShellQuote(plan.serverUrl),
    "--token",
    posixShellQuote(plan.token),
  ];

  if (plan.arch !== "auto") {
    scriptArgs.push("--arch", posixShellQuote(plan.arch));
  }
  if (plan.name) {
    scriptArgs.push("--name", posixShellQuote(plan.name));
  }
  if (plan.tags.length > 0) {
    scriptArgs.push("--tags", posixShellQuote(plan.tags.join(",")));
  }
  if (plan.downloadBase) {
    scriptArgs.push("--download-base", posixShellQuote(plan.downloadBase));
  }
  if (plan.caFile) {
    scriptArgs.push("--ca-file", posixShellQuote(plan.caFile));
  }
  if (plan.user) {
    scriptArgs.push("--user", posixShellQuote(plan.user));
  }
  if (!plan.skipSigVerify && plan.signingPubkey) {
    scriptArgs.push("--signing-pubkey", posixShellQuote(plan.signingPubkey));
  }
  if (plan.allowHttp) {
    scriptArgs.push("--allow-http");
  }
  if (plan.skipSigVerify) {
    scriptArgs.push("--skip-sig-verify");
  }
  if (plan.skipSystemd) {
    scriptArgs.push("--skip-systemd");
  }
  if (plan.relayEnabled) {
    scriptArgs.push(
      "--enable-relay",
      "--relay-listen",
      posixShellQuote(plan.relayListenAddr)
    );
    if (
      plan.relayMaxConnections !== null &&
      plan.relayMaxConnections !== DEFAULT_RELAY_MAX_CONNECTIONS
    ) {
      scriptArgs.push(
        "--relay-max-connections",
        posixShellQuote(String(plan.relayMaxConnections))
      );
    }
  }

  return {
    ok: true,
    command: `${curlParts.join(" ")} | sudo sh -s -- ${scriptArgs.join(" ")}`,
  };
}

/**
 * Builds the standalone `--uninstall` command synced with the configured Agent ingress URL.
 */
export function buildUninstallCommand(options: {
  serverUrl: string;
  caFile?: string;
}): ValidationResult<string> {
  const serverCheck = validateAgentServerUrl(options.serverUrl);
  if (!serverCheck.ok || !serverCheck.value) {
    return {
      ok: false,
      error: serverCheck.ok ? "请输入有效的 Agent 接入地址" : serverCheck.error,
    };
  }
  const caCheck = validateNoControlChars(
    options.caFile ?? "",
    "自定义 CA 证书路径"
  );
  if (!caCheck.ok) {
    return caCheck;
  }

  const curlParts = ["curl", "-fsSL"];
  if (caCheck.value) {
    curlParts.push("--cacert", posixShellQuote(caCheck.value));
  }
  curlParts.push(posixShellQuote(`${serverCheck.value.normalized}/install.sh`));

  return {
    ok: true,
    value: `${curlParts.join(" ")} | sudo sh -s -- --uninstall`,
  };
}

/**
 * Built-in official APIS Ed25519 release signing public key (44-char standard Base64).
 * Must stay synchronized with RELEASE_SIGNING_PUBLIC_KEY in scripts/install-agent.sh.
 */
export const BUILTIN_RELEASE_SIGNING_PUBLIC_KEY =
  "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=";

/**
 * Builds the hardened offline/manual binary download + Ed25519 signature +
 * SHA-256 checksum install command synced with the configured Agent ingress URL.
 * Uses POSIX sh / dash compatible `set -eu`, an isolated `mktemp -d` directory
 * with `trap` cleanup (never writing fixed filenames into cwd), intermediate
 * files (no pipe swallowing non-zero exit codes), and `&&` chaining so any
 * download, signature, or checksum failure blocks `sudo install` (SEC-15, R-13).
 */
export function buildOfflineBinaryInstallCommand(options: {
  serverUrl?: string;
  arch: "amd64" | "arm64";
  signingPubkey?: string;
}): string {
  const binaryFilename = `apis-agent-linux-${options.arch}`;
  const normalized = options.serverUrl
    ? normalizeAgentServerUrl(options.serverUrl)
    : null;
  const pubkey = (options.signingPubkey ?? BUILTIN_RELEASE_SIGNING_PUBLIC_KEY).trim();

  const steps: string[] = [
    "set -eu",
    'TMPDIR="$(mktemp -d)"',
    'trap \'rm -rf "$TMPDIR"\' EXIT',
  ];
  if (normalized) {
    steps.push(
      `curl --proto '=https' --proto-redir '=https' -fsSL ${posixShellQuote(`${normalized}/downloads/${binaryFilename}`)} -o "$TMPDIR/${binaryFilename}"`,
      `curl --proto '=https' --proto-redir '=https' -fsSL ${posixShellQuote(`${normalized}/downloads/SHA256SUMS`)} -o "$TMPDIR/SHA256SUMS"`,
      `curl --proto '=https' --proto-redir '=https' -fsSL ${posixShellQuote(`${normalized}/downloads/SHA256SUMS.sig`)} -o "$TMPDIR/SHA256SUMS.sig"`
    );
  } else {
    steps.push(
      `cp ./${binaryFilename} ./SHA256SUMS ./SHA256SUMS.sig "$TMPDIR/"`
    );
  }
  steps.push(
    `printf '%s\\n' '-----BEGIN PUBLIC KEY-----' ${posixShellQuote(`MCowBQYDK2VwAyEA${pubkey}`)} '-----END PUBLIC KEY-----' > "$TMPDIR/release-signing.pub.pem"`,
    `tr -d '\\r\\n' < "$TMPDIR/SHA256SUMS.sig" > "$TMPDIR/SHA256SUMS.sig.b64"`,
    `openssl base64 -d -A -in "$TMPDIR/SHA256SUMS.sig.b64" -out "$TMPDIR/SHA256SUMS.sig.bin"`,
    `openssl pkeyutl -verify -rawin -pubin -inkey "$TMPDIR/release-signing.pub.pem" -sigfile "$TMPDIR/SHA256SUMS.sig.bin" -in "$TMPDIR/SHA256SUMS"`,
    `grep -E ${posixShellQuote(`[[:space:]](\\./|\\*)?${binaryFilename}$`)} "$TMPDIR/SHA256SUMS" > "$TMPDIR/SHA256SUMS.target"`,
    `(cd "$TMPDIR" && sha256sum -c "$TMPDIR/SHA256SUMS.target")`,
    `sudo install -m 0755 "$TMPDIR/${binaryFilename}" /usr/local/bin/apis-agent`,
    "sudo mkdir -p /etc/apis-agent",
    "sudo chmod 700 /etc/apis-agent"
  );
  return `(${steps.join(" && \\\n  ")})`;
}

export interface ManualUpgradeOptions {
  serverUrl: string;
  arch?: InstallArchOption;
  downloadBase?: string;
  caFile?: string;
  signingPubkey?: string;
  allowHttp?: boolean;
  skipSigVerify?: boolean;
  skipSystemd?: boolean;
}

/**
 * Builds the in-place manual upgrade command (`install-agent.sh --upgrade-only`)
 * synced with the resolved `agent_server_url` (no `--token` required; preserves
 * `/etc/apis-agent/config.yaml` and systemd unit hardening).
 */
export function buildManualUpgradeCommand(
  options: ManualUpgradeOptions
):
  | { ok: true; command: string }
  | { ok: false; error: string; fieldErrors: InstallValidationFieldErrors } {
  const validated = validateOnlineInstallOptions(
    {
      serverUrl: options.serverUrl,
      token: "",
      arch: options.arch,
      downloadBase: options.downloadBase,
      caFile: options.caFile,
      signingPubkey: options.signingPubkey,
      allowHttp: options.allowHttp,
      skipSigVerify: options.skipSigVerify,
      skipSystemd: options.skipSystemd,
    },
    { requireToken: false }
  );
  if (!validated.ok) {
    return validated;
  }

  const { plan } = validated;
  const scriptUrl = `${plan.serverUrl}/install.sh`;

  const curlParts = ["curl", "-fsSL"];
  if (plan.caFile) {
    curlParts.push("--cacert", posixShellQuote(plan.caFile));
  }
  curlParts.push(posixShellQuote(scriptUrl));

  const scriptArgs: string[] = [
    "--upgrade-only",
    "--server",
    posixShellQuote(plan.serverUrl),
  ];

  if (plan.arch !== "auto") {
    scriptArgs.push("--arch", posixShellQuote(plan.arch));
  }
  if (plan.downloadBase) {
    scriptArgs.push("--download-base", posixShellQuote(plan.downloadBase));
  }
  if (plan.caFile) {
    scriptArgs.push("--ca-file", posixShellQuote(plan.caFile));
  }
  if (!plan.skipSigVerify && plan.signingPubkey) {
    scriptArgs.push("--signing-pubkey", posixShellQuote(plan.signingPubkey));
  }
  if (plan.allowHttp) {
    scriptArgs.push("--allow-http");
  }
  if (plan.skipSigVerify) {
    scriptArgs.push("--skip-sig-verify");
  }
  if (plan.skipSystemd) {
    scriptArgs.push("--skip-systemd");
  }
  if (plan.relayEnabled) {
    scriptArgs.push(
      "--enable-relay",
      "--relay-listen",
      posixShellQuote(plan.relayListenAddr)
    );
    if (
      plan.relayMaxConnections !== null &&
      plan.relayMaxConnections !== DEFAULT_RELAY_MAX_CONNECTIONS
    ) {
      scriptArgs.push(
        "--relay-max-connections",
        posixShellQuote(String(plan.relayMaxConnections))
      );
    }
  }

  return {
    ok: true,
    command: `${curlParts.join(" ")} | sudo sh -s -- ${scriptArgs.join(" ")}`,
  };
}
