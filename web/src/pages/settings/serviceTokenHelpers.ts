/**
 * Pure form validation, TTL policy, CIDR parsing, and DSH MCP JSON config
 * builders for Agent Service Tokens.
 *
 * Kept free of Vite path aliases in runtime imports so Node's native test
 * runner (`node --test`) can execute unit tests directly.
 */

import type {
  CreateServiceTokenRequest,
  L2ApprovalPolicy,
  ServiceTokenCapability,
  ServiceTokenMaxRiskLevel,
} from "@/lib/api";

export const ACTOR_LABEL_REGEX = /^[a-zA-Z0-9._:/-]{1,64}$/;
export const MAX_SERVICE_TOKEN_NAME_LENGTH = 64;

export const DEFAULT_TTL_DAYS_APIS_OOB = 30;
export const MAX_TTL_DAYS_APIS_OOB = 365;
export const DEFAULT_TTL_DAYS_CLIENT_DELEGATED = 7;
export const MAX_TTL_DAYS_CLIENT_DELEGATED = 30;

export interface ServiceTokenCapabilityMeta {
  value: ServiceTokenCapability;
  label: string;
  description: string;
  defaultChecked: boolean;
}

export const SERVICE_TOKEN_CAPABILITY_OPTIONS: readonly ServiceTokenCapabilityMeta[] =
  [
    {
      value: "nodes:read",
      label: "nodes:read",
      description: "查看授权节点列表、在线状态与指标",
      defaultChecked: true,
    },
    {
      value: "exec:propose",
      label: "exec:propose",
      description: "发起只读/变更命令提议与取消本人任务（不含审批权）",
      defaultChecked: true,
    },
    {
      value: "audit:read",
      label: "audit:read",
      description: "查询本令牌发起的执行状态与分段输出",
      defaultChecked: false,
    },
    {
      value: "history:search",
      label: "history:search",
      description: "检索授权节点范围内的历史排障记录",
      defaultChecked: false,
    },
    {
      value: "skills:read",
      label: "skills:read",
      description: "只读获取已启用的 Ops Skills 目录与排障 SOP 正文（不可修改）",
      defaultChecked: false,
    },
    {
      value: "triage:delegate",
      label: "triage:delegate",
      description:
        "允许通过 MCP 发起 L1 只读多机自主排障，消耗主模型 Token，单 Token 并发上限 2",
      defaultChecked: false,
    },
    {
      value: "cron:read",
      label: "cron:read",
      description: "只读查看 Scope 内节点的定时巡检任务与结果",
      defaultChecked: false,
    },
  ] as const;

export const DEFAULT_SERVICE_TOKEN_CAPABILITIES: ServiceTokenCapability[] = [
  "nodes:read",
  "exec:propose",
];

export interface CIDRPreset {
  cidr: string;
  label: string;
}

export const CIDR_PRESETS: readonly CIDRPreset[] = [
  { cidr: "127.0.0.1/32", label: "本机回环" },
  { cidr: "100.64.0.0/10", label: "Tailscale / CGNAT" },
  { cidr: "192.168.0.0/16", label: "局域网 192.168.x" },
  { cidr: "10.0.0.0/8", label: "内网 10.x" },
  { cidr: "172.16.0.0/12", label: "WSL2 / Docker 私网" },
] as const;

export interface ServiceTokenTTLBounds {
  minDays: number;
  defaultDays: number;
  maxDays: number;
}

export function getServiceTokenTTLBounds(
  maxRiskLevel: ServiceTokenMaxRiskLevel,
  l2ApprovalPolicy: L2ApprovalPolicy
): ServiceTokenTTLBounds {
  if (maxRiskLevel === "L2" && l2ApprovalPolicy === "client_delegated") {
    return {
      minDays: 1,
      defaultDays: DEFAULT_TTL_DAYS_CLIENT_DELEGATED,
      maxDays: MAX_TTL_DAYS_CLIENT_DELEGATED,
    };
  }
  return {
    minDays: 1,
    defaultDays: DEFAULT_TTL_DAYS_APIS_OOB,
    maxDays: MAX_TTL_DAYS_APIS_OOB,
  };
}

export interface ServiceTokenFormDraft {
  name: string;
  actorLabel: string;
  nodeScopeIds: string[];
  capabilities: ServiceTokenCapability[];
  maxRiskLevel: ServiceTokenMaxRiskLevel;
  l2ApprovalPolicy: L2ApprovalPolicy;
  expiresInDays: number;
  allowedCidrsText: string;
}

export function createInitialServiceTokenDraft(): ServiceTokenFormDraft {
  return {
    name: "",
    actorLabel: "",
    nodeScopeIds: [],
    capabilities: [...DEFAULT_SERVICE_TOKEN_CAPABILITIES],
    maxRiskLevel: "L1",
    l2ApprovalPolicy: "apis_oob",
    expiresInDays: DEFAULT_TTL_DAYS_APIS_OOB,
    allowedCidrsText: "",
  };
}

/**
 * Transitions max_risk_level while enforcing backend invariants:
 * - L1 strictly forbids client_delegated and resets l2ApprovalPolicy to apis_oob.
 * - Switching from L2+client_delegated back to L1 restores default TTL to 30 days.
 */
export function applyMaxRiskLevelChange(
  draft: ServiceTokenFormDraft,
  nextRisk: ServiceTokenMaxRiskLevel
): ServiceTokenFormDraft {
  if (nextRisk === "L1") {
    const wasDelegated = draft.l2ApprovalPolicy === "client_delegated";
    return {
      ...draft,
      maxRiskLevel: "L1",
      l2ApprovalPolicy: "apis_oob",
      expiresInDays: wasDelegated
        ? DEFAULT_TTL_DAYS_APIS_OOB
        : Math.min(
            MAX_TTL_DAYS_APIS_OOB,
            Math.max(1, Math.floor(draft.expiresInDays || DEFAULT_TTL_DAYS_APIS_OOB))
          ),
    };
  }

  return {
    ...draft,
    maxRiskLevel: "L2",
  };
}

/**
 * Transitions l2_approval_policy and dynamically updates TTL default/cap:
 * - Switching to client_delegated automatically tightens max TTL to 30 days and sets default to 7 days.
 * - Switching back to apis_oob restores max TTL to 365 days and sets default to 30 days.
 */
export function applyL2PolicyChange(
  draft: ServiceTokenFormDraft,
  nextPolicy: L2ApprovalPolicy
): ServiceTokenFormDraft {
  if (draft.maxRiskLevel !== "L2") {
    return {
      ...draft,
      l2ApprovalPolicy: "apis_oob",
      expiresInDays: DEFAULT_TTL_DAYS_APIS_OOB,
    };
  }
  if (draft.l2ApprovalPolicy === nextPolicy) {
    return draft;
  }
  const bounds = getServiceTokenTTLBounds("L2", nextPolicy);
  return {
    ...draft,
    l2ApprovalPolicy: nextPolicy,
    expiresInDays: bounds.defaultDays,
  };
}

function isValidIPv4(ip: string): boolean {
  const parts = ip.split(".");
  if (parts.length !== 4) return false;
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return false;
    if (part.length > 1 && part.startsWith("0")) return false;
    const num = Number(part);
    if (!Number.isInteger(num) || num < 0 || num > 255) return false;
  }
  return true;
}

function isValidIPv6(ip: string): boolean {
  if (!ip || ip.includes(":::")) return false;
  const doubleColonParts = ip.split("::");
  if (doubleColonParts.length > 2) return false;

  const parseGroups = (segment: string): number | null => {
    if (!segment) return 0;
    const groups = segment.split(":");
    let count = 0;
    for (let i = 0; i < groups.length; i += 1) {
      const g = groups[i];
      if (g.includes(".")) {
        // IPv4-mapped IPv6 tail only allowed in final position
        if (i !== groups.length - 1 || !isValidIPv4(g)) return null;
        count += 2;
      } else {
        if (!/^[0-9a-fA-F]{1,4}$/.test(g)) return null;
        count += 1;
      }
    }
    return count;
  };

  if (doubleColonParts.length === 1) {
    return parseGroups(doubleColonParts[0]) === 8;
  }
  const left = parseGroups(doubleColonParts[0]);
  const right = parseGroups(doubleColonParts[1]);
  if (left === null || right === null) return false;
  return left + right < 8;
}

export function isValidCIDR(raw: string): boolean {
  const trimmed = raw.trim();
  const slashIdx = trimmed.indexOf("/");
  if (slashIdx <= 0 || slashIdx !== trimmed.lastIndexOf("/")) {
    return false;
  }
  const ip = trimmed.slice(0, slashIdx);
  const prefixRaw = trimmed.slice(slashIdx + 1);
  if (!/^\d{1,3}$/.test(prefixRaw)) return false;
  const prefix = Number(prefixRaw);
  if (!Number.isInteger(prefix) || prefix < 0) return false;

  if (ip.includes(":")) {
    return prefix <= 128 && isValidIPv6(ip);
  }
  return prefix <= 32 && isValidIPv4(ip);
}

export function parseAndValidateCIDRInput(
  rawText: string
): { ok: true; cidrs: string[] } | { ok: false; error: string } {
  const trimmed = rawText.trim();
  if (!trimmed) {
    return { ok: true, cidrs: [] };
  }

  const tokens = trimmed
    .split(/[\n,;]+/)
    .map((entry) => entry.trim())
    .filter((entry) => entry.length > 0);

  const unique: string[] = [];
  const seen = new Set<string>();
  for (const token of tokens) {
    if (!isValidCIDR(token)) {
      return {
        ok: false,
        error: `无效的 CIDR 网段 "${token}"，请使用如 127.0.0.1/32 或 100.64.0.0/10 的标准格式`,
      };
    }
    if (!seen.has(token)) {
      seen.add(token);
      unique.push(token);
    }
  }
  return { ok: true, cidrs: unique };
}

export function appendCIDRPreset(rawText: string, presetCIDR: string): string {
  const existing = rawText
    .split(/[\n,;]+/)
    .map((entry) => entry.trim())
    .filter((entry) => entry.length > 0);
  if (existing.includes(presetCIDR)) {
    return existing.join(", ");
  }
  return [...existing, presetCIDR].join(", ");
}

const ALLOWED_CAPABILITIES = new Set<ServiceTokenCapability>([
  "nodes:read",
  "exec:propose",
  "audit:read",
  "history:search",
  "skills:read",
  "triage:delegate",
  "cron:read",
]);

export function validateCreateServiceTokenForm(
  draft: ServiceTokenFormDraft
):
  | { ok: true; payload: CreateServiceTokenRequest }
  | { ok: false; error: string } {
  const name = draft.name.trim();
  if (!name || Array.from(name).length > MAX_SERVICE_TOKEN_NAME_LENGTH) {
    return { ok: false, error: "令牌名称不能为空，且不超过 64 个字符" };
  }

  const actorLabel = draft.actorLabel.trim();
  if (!ACTOR_LABEL_REGEX.test(actorLabel)) {
    return {
      ok: false,
      error:
        "来源标签（actor_label）须为 1–64 个字符，仅允许字母、数字及 . _ : / -",
    };
  }

  const nodeScopeIds = Array.from(
    new Set(draft.nodeScopeIds.map((id) => id.trim()).filter(Boolean))
  );
  if (nodeScopeIds.length === 0) {
    return { ok: false, error: "请至少选择 1 台授权节点（node_scope_ids）" };
  }

  const capabilities = Array.from(
    new Set(draft.capabilities.filter((c) => ALLOWED_CAPABILITIES.has(c)))
  );
  if (capabilities.length === 0) {
    return { ok: false, error: "请至少勾选 1 项令牌能力" };
  }

  const maxRiskLevel: ServiceTokenMaxRiskLevel =
    draft.maxRiskLevel === "L2" ? "L2" : "L1";
  const l2ApprovalPolicy: L2ApprovalPolicy =
    maxRiskLevel === "L2" && draft.l2ApprovalPolicy === "client_delegated"
      ? "client_delegated"
      : "apis_oob";

  const bounds = getServiceTokenTTLBounds(maxRiskLevel, l2ApprovalPolicy);
  if (
    !Number.isInteger(draft.expiresInDays) ||
    draft.expiresInDays < bounds.minDays ||
    draft.expiresInDays > bounds.maxDays
  ) {
    return {
      ok: false,
      error: `当前策略下有效期须为 ${bounds.minDays}–${bounds.maxDays} 天之间的整数`,
    };
  }

  const cidrResult = parseAndValidateCIDRInput(draft.allowedCidrsText);
  if (!cidrResult.ok) {
    return cidrResult;
  }

  const payload: CreateServiceTokenRequest = {
    name,
    actor_label: actorLabel,
    node_scope_ids: nodeScopeIds,
    max_risk_level: maxRiskLevel,
    l2_approval_policy: l2ApprovalPolicy,
    capabilities,
    expires_in_days: draft.expiresInDays,
    ...(cidrResult.cidrs.length > 0
      ? { allowed_cidrs: cidrResult.cidrs }
      : {}),
  };

  return { ok: true, payload };
}

/**
 * Resolves the MCP endpoint URL returned by POST /api/v1/settings/service-tokens.
 * If backend returned a relative path (e.g. "/api/v1/mcp"), combines it with
 * windowOrigin (e.g. "https://ops.example.com") to form a complete copyable URL.
 */
export function resolveMCPEndpointURL(
  mcpEndpoint: string,
  windowOrigin?: string
): string {
  const trimmed = (mcpEndpoint || "").trim();
  if (/^https?:\/\//i.test(trimmed)) {
    return trimmed;
  }
  const path = trimmed
    ? trimmed.startsWith("/")
      ? trimmed
      : `/${trimmed}`
    : "/api/v1/mcp";
  const cleanOrigin = (windowOrigin || "").trim().replace(/\/+$/, "");
  if (cleanOrigin && /^https?:\/\//i.test(cleanOrigin)) {
    return `${cleanOrigin}${path}`;
  }
  return path;
}

export interface DSHMCPConfigObject {
  mcpServers: {
    apis: {
      type: "http";
      url: string;
      headers: {
        Authorization: string;
      };
    };
  };
}

export function buildDSHMCPConfig(
  mcpEndpoint: string,
  rawToken: string,
  windowOrigin?: string
): DSHMCPConfigObject {
  return {
    mcpServers: {
      apis: {
        type: "http",
        url: resolveMCPEndpointURL(mcpEndpoint, windowOrigin),
        headers: {
          Authorization: `Bearer ${rawToken}`,
        },
      },
    },
  };
}

export function buildDSHMCPConfigJSON(
  mcpEndpoint: string,
  rawToken: string,
  windowOrigin?: string
): string {
  return JSON.stringify(
    buildDSHMCPConfig(mcpEndpoint, rawToken, windowOrigin),
    null,
    2
  );
}
