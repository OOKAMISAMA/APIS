/**
 * Pure helpers for Audit Page deep-links, external approval countdown
 * calibration, error code localization, and source/approval-mode badges.
 *
 * Kept free of Vite path aliases in runtime imports so Node's native test
 * runner (`node --test`) can execute unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import { resolveLegacyAuditTokenRedirect } from "../usage/usageHelpers.ts";
import type {
  AuditOriginFilter,
  CommandExecutionDTO,
  ExternalExecutionStatus,
} from "@/lib/api";

export { resolveLegacyAuditTokenRedirect };

export type AuditTabKey =
  | "commands"
  | "external-approvals"
  | "triage"
  | "cron"
  | "upgrades";

export interface ParsedAuditSearchParams {
  tab: AuditTabKey;
  approvalId: string | null;
  triageRunId: string | null;
  cronJobId: string | null;
  sessionId: string | null;
  /** Optional deep-link redirect target when accessing retired `/audit?tab=token-usage` */
  legacyRedirectTo: string | null;
  /** Optional command-tab filter pre-fills from Usage Analytics drill-down */
  query: string | null;
  nodeId: string | null;
  origin: AuditOriginFilter | null;
  range: "1h" | "24h" | "7d" | "30d" | "90d" | null;
}

/**
 * Parses URL search params for AuditPage:
 * - `?tab=token-usage` / `?tab=token_usage` -> legacyRedirectTo `/usage?tab=tokens...`
 * - `?tab=external-approvals&approval=<exec_id>` -> external-approvals + approvalId
 * - `?approval=<exec_id>` (without explicit tab) -> external-approvals + approvalId
 * - `?tab=triage&run=<triage_id>&cron_job_id=<cron_id>` -> triage + triageRunId + cronJobId
 * - `?run=<triage_id>` (without explicit tab) -> triage + triageRunId
 * - `?cron_job_id=<cron_id>` (without explicit tab) -> triage + cronJobId
 * - `?tab=cron` -> cron
 * - `?tab=upgrades` -> upgrades
 * - `?q=<cmd>&node_id=<id>&origin=<origin>&range=<preset>` -> commands + pre-filled filters
 * - default / invalid -> commands
 */
export function parseAuditSearchParams(
  params: URLSearchParams | string
): ParsedAuditSearchParams {
  const sp =
    typeof params === "string"
      ? new URLSearchParams(params.startsWith("?") ? params.slice(1) : params)
      : params;

  const legacyRedirectTo = resolveLegacyAuditTokenRedirect(sp);
  if (legacyRedirectTo) {
    return {
      tab: "commands",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }

  const rawTab = (sp.get("tab") ?? "").trim();
  const rawApproval = (sp.get("approval") ?? "").trim();
  const rawRun = (sp.get("run") ?? "").trim();
  const rawCronJobId = (sp.get("cron_job_id") ?? "").trim();
  const approvalId = rawApproval || null;
  const triageRunId = rawRun || null;
  const cronJobId = rawCronJobId || null;

  const rawQuery = (sp.get("q") ?? "").trim() || null;
  const rawNodeId = (sp.get("node_id") ?? "").trim() || null;
  const rawOrigin = (sp.get("origin") ?? "").trim().toLowerCase();
  const parsedOrigin: AuditOriginFilter | null =
    rawOrigin === "web" || rawOrigin === "external" || rawOrigin === "triage"
      ? rawOrigin
      : null;
  const rawRange = (sp.get("range") ?? "").trim().toLowerCase();
  const parsedRange: "1h" | "24h" | "7d" | "30d" | "90d" | null =
    rawRange === "1h" ||
    rawRange === "24h" ||
    rawRange === "7d" ||
    rawRange === "30d" ||
    rawRange === "90d"
      ? rawRange
      : null;

  if (rawTab === "external-approvals") {
    return {
      tab: "external-approvals",
      approvalId,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }
  if (rawTab === "triage") {
    return {
      tab: "triage",
      approvalId: null,
      triageRunId,
      cronJobId,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }
  if (rawTab === "cron") {
    return {
      tab: "cron",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }
  if (rawTab === "upgrades") {
    return {
      tab: "upgrades",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }
  if (rawTab === "commands") {
    return {
      tab: "commands",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: rawQuery,
      nodeId: rawNodeId,
      origin: parsedOrigin,
      range: parsedRange,
    };
  }
  if (!rawTab && (triageRunId || cronJobId)) {
    return {
      tab: "triage",
      approvalId: null,
      triageRunId,
      cronJobId,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }
  if (!rawTab && approvalId) {
    return {
      tab: "external-approvals",
      approvalId,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    };
  }
  return {
    tab: "commands",
    approvalId: null,
    triageRunId: null,
    cronJobId: null,
    sessionId: null,
    legacyRedirectTo: null,
    query: rawQuery,
    nodeId: rawNodeId,
    origin: parsedOrigin,
    range: parsedRange,
  };
}

export const AUDIT_ORIGIN_OPTIONS: readonly {
  value: AuditOriginFilter;
  label: string;
}[] = [
  { value: "all", label: "全部来源" },
  { value: "web", label: "Web 工作台" },
  { value: "external", label: "外部 MCP & API" },
  { value: "triage", label: "子代理 / 委托排障 (triage)" },
] as const;

/**
 * Computes server-minus-client clock offset in milliseconds so countdowns
 * remain accurate even when client wall clocks drift ahead or behind server time.
 */
export function computeServerClockOffsetMs(
  serverTime?: string | null,
  localNowMs: number = Date.now()
): number {
  if (!serverTime) return 0;
  const serverMs = Date.parse(serverTime);
  if (!Number.isFinite(serverMs)) return 0;
  return serverMs - localNowMs;
}

export interface ApprovalCountdown {
  expired: boolean;
  remainingMs: number;
  label: string;
  isUrgent: boolean;
}

export function computeApprovalCountdown(
  expiresAt?: string | null,
  localNowMs: number = Date.now(),
  clockOffsetMs: number = 0
): ApprovalCountdown {
  if (!expiresAt) {
    return {
      expired: false,
      remainingMs: 0,
      label: "--",
      isUrgent: false,
    };
  }
  const expiresMs = Date.parse(expiresAt);
  if (!Number.isFinite(expiresMs)) {
    return {
      expired: false,
      remainingMs: 0,
      label: "--",
      isUrgent: false,
    };
  }

  const effectiveNowMs = localNowMs + clockOffsetMs;
  const remainingMs = expiresMs - effectiveNowMs;
  if (remainingMs <= 0) {
    return {
      expired: true,
      remainingMs: 0,
      label: "已过期",
      isUrgent: true,
    };
  }

  const totalSec = Math.ceil(remainingMs / 1000);
  const hours = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;

  let label: string;
  if (hours > 0) {
    label = `剩余 ${hours}h ${mins}m`;
  } else if (mins > 0) {
    label = `剩余 ${mins}m ${String(secs).padStart(2, "0")}s`;
  } else {
    label = `剩余 ${secs}s`;
  }

  return {
    expired: false,
    remainingMs,
    label,
    isUrgent: remainingMs <= 60_000,
  };
}

export type ExternalOriginRecordLike = Pick<
  CommandExecutionDTO,
  | "session_id"
  | "origin_kind"
  | "actor_label"
  | "tool_name"
  | "approval_mode"
  | "status"
  | "triage_run_id"
>;

export function isTriageExecutionRecord(
  record?: Partial<ExternalOriginRecordLike> | null
): boolean {
  if (!record) return false;
  if (
    record.origin_kind === "web_subagent" ||
    record.origin_kind === "cron_triage" ||
    record.origin_kind === "external_mcp_triage" ||
    record.origin_kind === "external_rest_triage"
  ) {
    return true;
  }
  return Boolean(record.triage_run_id && record.triage_run_id.trim());
}

export function isExternalExecutionRecord(
  record?: Partial<ExternalOriginRecordLike> | null
): boolean {
  if (!record) return false;
  if (isTriageExecutionRecord(record)) {
    return false;
  }
  if (
    record.origin_kind === "external_mcp" ||
    record.origin_kind === "external_rest"
  ) {
    return true;
  }
  if (record.origin_kind === "web_session") {
    return false;
  }
  if ((record.approval_mode ?? "").trim().toLowerCase().startsWith("web_")) {
    return false;
  }
  return (
    !record.session_id &&
    Boolean(record.actor_label || record.tool_name || record.approval_mode)
  );
}

export function getExternalOriginProtocolLabel(
  originKind?: string | null
): "MCP" | "REST" {
  return originKind === "external_rest" || originKind === "external_rest_triage"
    ? "REST"
    : "MCP";
}

export interface AuditOriginBadgeMeta {
  protocol: "MCP" | "REST" | "SUBAGENT" | "CRON";
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
  actorLabel?: string;
  toolName?: string;
  approvalMode?: string;
  triageRunId?: string;
  isTriage?: boolean;
}

/**
 * Returns the semantic origin & approval-mode badge for external & triage audit
 * records, or `null` for standard Web workbench sessions (which keep TriggerType badges).
 */
export function getAuditOriginBadgeMeta(
  record?: Partial<ExternalOriginRecordLike> | null
): AuditOriginBadgeMeta | null {
  if (!record) {
    return null;
  }

  if (isTriageExecutionRecord(record)) {
    const status = (record.status ?? "").toLowerCase().trim();
    const isBlocked = status === "blocked" || record.approval_mode === "blocked";
    const triageRunId = record.triage_run_id?.trim() || undefined;
    const actorLabel = record.actor_label?.trim() || undefined;
    const origin = (record.origin_kind ?? "").trim();

    if (origin === "cron_triage") {
      return {
        protocol: "CRON",
        label: isBlocked ? "定时巡检 · 策略阻断" : "定时巡检 · L1 只读",
        tone: isBlocked ? "rose" : "blue",
        style: isBlocked ? SEMANTIC_STYLES.rose : SEMANTIC_STYLES.blue,
        actorLabel,
        toolName: record.tool_name?.trim() || undefined,
        approvalMode: record.approval_mode?.trim() || undefined,
        triageRunId,
        isTriage: true,
      };
    }

    if (origin === "external_mcp_triage") {
      return {
        protocol: "MCP",
        label: isBlocked ? "MCP 委托 · 策略阻断" : "MCP 委托 · L1 只读",
        tone: isBlocked ? "rose" : "blue",
        style: isBlocked ? SEMANTIC_STYLES.rose : SEMANTIC_STYLES.blue,
        actorLabel,
        toolName: record.tool_name?.trim() || undefined,
        approvalMode: record.approval_mode?.trim() || undefined,
        triageRunId,
        isTriage: true,
      };
    }

    if (origin === "external_rest_triage") {
      return {
        protocol: "REST",
        label: isBlocked ? "REST 委托 · 策略阻断" : "REST 委托 · L1 只读",
        tone: isBlocked ? "rose" : "blue",
        style: isBlocked ? SEMANTIC_STYLES.rose : SEMANTIC_STYLES.blue,
        actorLabel,
        toolName: record.tool_name?.trim() || undefined,
        approvalMode: record.approval_mode?.trim() || undefined,
        triageRunId,
        isTriage: true,
      };
    }

    return {
      protocol: "SUBAGENT",
      label: isBlocked ? "子代理 · 策略阻断" : "子代理 · L1 只读",
      tone: isBlocked ? "rose" : "emerald",
      style: isBlocked ? SEMANTIC_STYLES.rose : SEMANTIC_STYLES.emerald,
      actorLabel,
      toolName: record.tool_name?.trim() || undefined,
      approvalMode: record.approval_mode?.trim() || undefined,
      triageRunId,
      isTriage: true,
    };
  }

  if (!isExternalExecutionRecord(record)) {
    return null;
  }

  const protocol = getExternalOriginProtocolLabel(record.origin_kind);
  const mode = (record.approval_mode ?? "").trim();
  const status = (record.status ?? "").toLowerCase().trim();
  const base = {
    protocol,
    actorLabel: record.actor_label?.trim() || undefined,
    toolName: record.tool_name?.trim() || undefined,
    approvalMode: mode || undefined,
  };

  if (mode === "client_delegated") {
    return {
      ...base,
      label: `${protocol} · 客户端委托放行`,
      tone: "amber",
      style: SEMANTIC_STYLES.amber,
    };
  }

  if (mode === "apis_oob") {
    if (status === "pending_approval") {
      return {
        ...base,
        label: `${protocol} · 待 APIS 审批`,
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    }
    if (status === "rejected") {
      return {
        ...base,
        label: `${protocol} · APIS 已拒绝`,
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    }
    if (status === "expired") {
      return {
        ...base,
        label: `${protocol} · 审批已过期`,
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    }
    if (status === "canceled") {
      return {
        ...base,
        label: `${protocol} · 审批已取消`,
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    }
    return {
      ...base,
      label: `${protocol} · APIS 人工批准`,
      tone: "blue",
      style: SEMANTIC_STYLES.blue,
    };
  }

  if (mode === "none_l1") {
    return {
      ...base,
      label: `${protocol} · L1 只读`,
      tone: "emerald",
      style: SEMANTIC_STYLES.emerald,
    };
  }

  if (mode === "blocked") {
    return {
      ...base,
      label: `${protocol} · 策略阻断`,
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    };
  }

  return {
    ...base,
    label: `${protocol} · 外部调用`,
    tone: "blue",
    style: SEMANTIC_STYLES.blue,
  };
}

export interface ExternalStatusMeta {
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getExternalStatusMeta(
  status?: ExternalExecutionStatus | string | null
): ExternalStatusMeta {
  switch ((status ?? "").toLowerCase()) {
    case "pending_approval":
      return {
        label: "待人工审批",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "running":
      return {
        label: "执行中",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "completed":
      return {
        label: "执行完成",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "failed":
      return {
        label: "执行失败",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
      };
    case "blocked":
      return {
        label: "策略阻断",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
      };
    case "rejected":
      return {
        label: "已拒绝",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    case "expired":
      return {
        label: "已过期",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    case "canceled":
      return {
        label: "已取消",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    default:
      return {
        label: status || "未知状态",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
  }
}

const EXTERNAL_APPROVAL_ERROR_MESSAGES: Record<string, string> = {
  APPROVAL_EXPIRED: "该外部审批单据已过期（超过审批有效期），无法继续批准或拒绝，队列已自动刷新。",
  APPROVAL_NOT_PENDING: "该审批单据已被其他操作处理或状态已变更，队列已自动刷新。",
  SERVICE_TOKEN_REVOKED: "签发该单据的服务令牌已被吊销，服务端拒绝执行此命令。",
  SERVICE_TOKEN_EXPIRED: "签发该单据的服务令牌已过期，服务端拒绝执行此命令。",
  SCOPE_FORBIDDEN: "目标节点已不在该服务令牌的授权节点 Scope 内，服务端拒绝下发。",
  COMMAND_TAMPERED: "命令原文完整性校验失败（SHA-256 不一致），服务端已拦截执行。",
  REDLINE_BLOCKED: "审批前 AST 二次复核命中 L3 绝对毁灭性红线，服务端已强制阻断。",
  READONLY_TOOL_MUTATION_DENIED: "只读工具禁止执行非 L1 命令，服务端已拦截。",
  RISK_CEILING_EXCEEDED: "该命令超出服务令牌允许的风险上限，服务端已拦截。",
  DISPATCH_FAILED: "审批已通过，但目标节点当前离线或命令派发失败，请检查节点在线状态。",
  EXEC_BUS_UNAVAILABLE: "外部执行总线当前不可用或正在关闭，请稍后重试。",
  NOT_FOUND: "未找到对应的外部审批单据，可能已被清理。",
};

export function formatExternalApprovalError(
  code?: string | null,
  fallbackMessage?: string | null
): string {
  const normalized = (code ?? "").trim().toUpperCase();
  if (normalized && normalized in EXTERNAL_APPROVAL_ERROR_MESSAGES) {
    return EXTERNAL_APPROVAL_ERROR_MESSAGES[normalized];
  }
  if (fallbackMessage && fallbackMessage.trim()) {
    return fallbackMessage.trim();
  }
  return "处理外部审批请求失败，请刷新队列后重试。";
}
