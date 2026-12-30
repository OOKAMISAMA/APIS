/**
 * Pure domain helpers, localized enum mappings, clock-calibrated countdown,
 * and `approval_reviewing` state reducers for v1.15.0 Smart Auto Mode.
 *
 * Kept free of Vite `@/` runtime imports so Node's native test runner
 * (`node --test`) can execute unit tests directly.
 */

import type {
  AutoModeLevel,
  PendingApprovalDTO,
  ReviewSource,
  SetAutoModeRequest,
  SetAutoModeResponse,
} from "@/lib/api";

export const DEFAULT_AUTO_MODE_LEVEL: AutoModeLevel = "smart_readonly";

export function normalizeAutoModeLevel(raw?: string | null): AutoModeLevel {
  return raw === "smart_ops" ? "smart_ops" : "smart_readonly";
}

export interface AutoModeLevelMeta {
  level: AutoModeLevel;
  label: string;
  shortLabel: string;
  selectorDescription: string;
  bannerTitle: string;
  bannerDetail: string;
  warningText?: string;
}

export const AUTO_MODE_LEVEL_META: Record<AutoModeLevel, AutoModeLevelMeta> = {
  smart_readonly: {
    level: "smart_readonly",
    label: "智能只读自动",
    shortLabel: "智能只读",
    selectorDescription:
      "仅自动放行只读与无副作用探查，所有变更及高危操作仍需人工审批。",
    bannerTitle: "智能只读自动已开启",
    bannerDetail:
      "仅自动放行只读与无副作用探查，所有变更及高危操作仍需审批",
  },
  smart_ops: {
    level: "smart_ops",
    label: "智能运维自动",
    shortLabel: "智能运维",
    selectorDescription:
      "自动放行低风险可逆运维操作，高危变更、隐蔽执行载体与 L3 红线强制拦截。",
    bannerTitle: "智能运维自动已开启",
    bannerDetail:
      "自动放行低风险运维操作，高危变更与 L3 红线强制拦截",
    warningText:
      "注意：该档位会自动放行服务重载、常规配置修改等低风险可逆变更；高危变更、隐蔽执行载体及 L3 毁灭性红线仍强制拦截。",
  },
};

export function getAutoModeLevelMeta(
  level?: AutoModeLevel | string | null
): AutoModeLevelMeta {
  return AUTO_MODE_LEVEL_META[normalizeAutoModeLevel(level)];
}

/**
 * Computes auto-mode remaining countdown in whole seconds using server-calibrated
 * wall-clock time (`effectiveNowMs = nowMs + serverClockOffsetMs`), matching
 * ApprovalDock's countdown baseline (B4 / SEC-10).
 */
export function computeAutoModeRemainingSec(
  autoModeUntil: string | null | undefined,
  nowMs: number,
  serverClockOffsetMs: number = 0
): number {
  if (!autoModeUntil) return 0;
  const untilMs = Date.parse(autoModeUntil);
  if (!Number.isFinite(untilMs)) return 0;
  const safeNow = Number.isFinite(nowMs) ? nowMs : Date.now();
  const safeOffset = Number.isFinite(serverClockOffsetMs)
    ? serverClockOffsetMs
    : 0;
  const effectiveNowMs = safeNow + safeOffset;
  return Math.max(0, Math.ceil((untilMs - effectiveNowMs) / 1000));
}

export function buildAutoModeReconciledToast(
  level: AutoModeLevel,
  reconciledCount?: number | null
): string | null {
  if (
    typeof reconciledCount !== "number" ||
    !Number.isFinite(reconciledCount) ||
    reconciledCount <= 0
  ) {
    return null;
  }
  const meta = getAutoModeLevelMeta(level);
  return `已开启${meta.label}，并自动放行 ${Math.floor(reconciledCount)} 条待审批命令`;
}

/**
 * Pure orchestration helper for B3 (empty-session auto-mode activation):
 * ensures an active session exists before invoking the backend auto-mode API.
 */
export async function enableAutoModeWithSessionFallback(params: {
  activeSessionId: string | null;
  durationMinutes: 15 | 30 | 60;
  level: AutoModeLevel;
  ensureActiveSession: () => Promise<string | null>;
  setAutoMode: (
    sessionId: string,
    payload: SetAutoModeRequest
  ) => Promise<SetAutoModeResponse>;
}): Promise<{ sessionId: string; response: SetAutoModeResponse } | null> {
  let sid = params.activeSessionId?.trim() || null;
  if (!sid) {
    sid = await params.ensureActiveSession();
    if (!sid) {
      return null;
    }
  }
  const response = await params.setAutoMode(sid, {
    enabled: true,
    duration_minutes: params.durationMinutes,
    level: params.level,
  });
  return { sessionId: sid, response };
}

/**
 * Pure orchestration helper for M-06 (pessimistic auto-mode disable):
 * NEVER clears local auto-mode state before a 2xx backend response.
 * On request failure, immediately reconciles session detail from the server
 * and returns `{ ok: false, errorMessage }` so the UI never falsely displays "OFF".
 */
export async function disableAutoModePessimistic(params: {
  sessionId: string;
  setAutoMode: (
    sessionId: string,
    payload: SetAutoModeRequest
  ) => Promise<SetAutoModeResponse>;
  reconcileSessionDetail: (sessionId: string) => Promise<unknown>;
}): Promise<
  | { ok: true; response: SetAutoModeResponse }
  | { ok: false; errorMessage: string }
> {
  try {
    const response = await params.setAutoMode(params.sessionId, {
      enabled: false,
    });
    return { ok: true, response };
  } catch (err) {
    const errorMessage =
      err instanceof Error ? err.message : "关闭智能自动模式失败";
    try {
      await params.reconcileSessionDetail(params.sessionId);
    } catch {
      // Best-effort reconcile; original disable error still surfaces to the user.
    }
    return { ok: false, errorMessage };
  }
}

export interface AutoModeSSEUpdateStamp {
  sessionId: string;
  at: number;
}

/**
 * M-06 stale detail guard: returns false if a newer `auto_mode_changed` or
 * `auto_mode_expired` SSE update arrived for `sessionId` at or after the
 * session-detail HTTP request started, preventing an older GET snapshot from
 * overwriting live auto-mode state.
 */
export function shouldApplyLoadedAutoModeSnapshot(params: {
  sessionId: string;
  requestStartedAtMs: number;
  lastSseAutoModeUpdate: AutoModeSSEUpdateStamp | null;
}): boolean {
  const stamp = params.lastSseAutoModeUpdate;
  if (!stamp) return true;
  if (stamp.sessionId !== params.sessionId) return true;
  return stamp.at < params.requestStartedAtMs;
}

const EMPTY_REVIEWING_MAP: Readonly<Record<string, ReviewingApprovalItem>> =
  Object.freeze({});

/**
 * L-03 reviewing badge visibility guard: when auto-mode is NOT active,
 * force-hide any lingering `approval_reviewing` indicators.
 */
export function resolveEffectiveReviewingApprovals(
  map: Readonly<Record<string, ReviewingApprovalItem>> | undefined,
  isAutoModeActive: boolean
): Readonly<Record<string, ReviewingApprovalItem>> {
  if (!isAutoModeActive || !map) {
    return EMPTY_REVIEWING_MAP;
  }
  return map;
}

export type ClockCalibrationSource =
  | "http_response"
  | "sse_connected"
  | "sse_ping"
  | "sse_auto_mode_changed"
  | "sse_auto_mode_expired";

/**
 * L-04 clock offset calibration policy: ONLY calibrate `serverClockOffsetMs`
 * from real-time HTTP responses (`setAutoMode`, `loadSessionDetail`) and live
 * `connected` / `ping` SSE frames. Replayable `auto_mode_changed` and
 * `auto_mode_expired` frames MUST NOT overwrite the clock offset.
 */
export function shouldCalibrateClockFromEvent(
  source: ClockCalibrationSource
): boolean {
  return (
    source === "http_response" ||
    source === "sse_connected" ||
    source === "sse_ping"
  );
}

// ============================================================================
// Reviewing Approval State Map & Reliable Cleanup Reducers
// ============================================================================

export interface ReviewingApprovalItem {
  key: string;
  sessionId: string;
  taskId?: string;
  toolCallId?: string;
  nodeId: string;
  command: string;
  autoModeLevel: AutoModeLevel;
  reviewModel: string;
  timestamp: string;
}

export interface ReviewingApprovalEventInput {
  session_id?: string;
  task_id?: string;
  tool_call_id?: string;
  node_id?: string;
  command?: string;
  auto_mode_level?: AutoModeLevel | string;
  review_model?: string;
  timestamp?: string;
}

export function resolveReviewingApprovalKey(ids: {
  toolCallId?: string | null;
  taskId?: string | null;
}): string | null {
  const toolCallId = (ids.toolCallId ?? "").trim();
  if (toolCallId) return toolCallId;
  const taskId = (ids.taskId ?? "").trim();
  if (taskId) return taskId;
  return null;
}

export function upsertReviewingApproval(
  prev: Record<string, ReviewingApprovalItem>,
  activeSessionId: string | null,
  evt: ReviewingApprovalEventInput
): Record<string, ReviewingApprovalItem> {
  const targetSessionId = (activeSessionId ?? "").trim();
  const evtSessionId = (evt.session_id ?? "").trim();
  if (!targetSessionId || (evtSessionId && evtSessionId !== targetSessionId)) {
    return prev;
  }

  const taskId = (evt.task_id ?? "").trim() || undefined;
  const toolCallId = (evt.tool_call_id ?? "").trim() || undefined;
  const key = resolveReviewingApprovalKey({ toolCallId, taskId });
  if (!key) {
    return prev;
  }

  const next: Record<string, ReviewingApprovalItem> = { ...prev };
  // Deduplicate if an earlier entry was indexed by the alternate key.
  for (const [existingKey, item] of Object.entries(next)) {
    if (existingKey === key) continue;
    if (
      (taskId && (item.taskId === taskId || existingKey === taskId)) ||
      (toolCallId &&
        (item.toolCallId === toolCallId || existingKey === toolCallId))
    ) {
      delete next[existingKey];
    }
  }

  next[key] = {
    key,
    sessionId: evtSessionId || targetSessionId,
    taskId,
    toolCallId,
    nodeId: (evt.node_id ?? "").trim(),
    command: evt.command ?? "",
    autoModeLevel: normalizeAutoModeLevel(evt.auto_mode_level),
    reviewModel: (evt.review_model ?? "").trim(),
    timestamp: evt.timestamp || new Date().toISOString(),
  };
  return next;
}

export function removeReviewingApproval(
  prev: Record<string, ReviewingApprovalItem>,
  match: { taskId?: string | null; toolCallId?: string | null }
): Record<string, ReviewingApprovalItem> {
  const taskId = (match.taskId ?? "").trim();
  const toolCallId = (match.toolCallId ?? "").trim();
  if (!taskId && !toolCallId) {
    return prev;
  }

  let changed = false;
  const next: Record<string, ReviewingApprovalItem> = {};
  for (const [k, item] of Object.entries(prev)) {
    const matchesTask = Boolean(
      taskId && (k === taskId || item.taskId === taskId || item.toolCallId === taskId)
    );
    const matchesToolCall = Boolean(
      toolCallId &&
        (k === toolCallId ||
          item.toolCallId === toolCallId ||
          item.taskId === toolCallId)
    );
    if (matchesTask || matchesToolCall) {
      changed = true;
      continue;
    }
    next[k] = item;
  }
  return changed ? next : prev;
}

export function clearReviewingApprovals(
  prev: Record<string, ReviewingApprovalItem>
): Record<string, ReviewingApprovalItem> {
  return Object.keys(prev).length === 0 ? prev : {};
}

/**
 * Dual-key lookup for `ToolCallCard` and `ApprovalDock` so reviewing badges
 * match reliably regardless of whether an item carries `taskId`, `toolCallId`, or both.
 */
export function findReviewingApproval(
  map: Readonly<Record<string, ReviewingApprovalItem>> | undefined,
  ids: { taskId?: string | null; toolCallId?: string | null }
): ReviewingApprovalItem | null {
  if (!map) return null;
  const toolCallId = (ids.toolCallId ?? "").trim();
  const taskId = (ids.taskId ?? "").trim();
  if (toolCallId && map[toolCallId]) {
    return map[toolCallId];
  }
  if (taskId && map[taskId]) {
    return map[taskId];
  }
  if (!toolCallId && !taskId) {
    return null;
  }
  for (const item of Object.values(map)) {
    if (
      (toolCallId &&
        (item.toolCallId === toolCallId || item.taskId === toolCallId)) ||
      (taskId && (item.taskId === taskId || item.toolCallId === taskId))
    ) {
      return item;
    }
  }
  return null;
}

// ============================================================================
// Approval Required Payload Merge (B2 Re-evaluation In-Place Upsert)
// ============================================================================

export function mergeApprovalRequiredPayload(
  approval: PendingApprovalDTO,
  topLevel?: {
    auto_approve_blocked?: boolean;
    auto_approve_block_code?: string;
    auto_approve_block_reason?: string;
    review_source?: ReviewSource | string;
    review_model?: string;
    review_latency_ms?: number;
  }
): PendingApprovalDTO {
  const reviewSource = (approval.review_source ??
    topLevel?.review_source) as ReviewSource | undefined;
  return {
    ...approval,
    auto_approve_blocked:
      approval.auto_approve_blocked ?? topLevel?.auto_approve_blocked,
    auto_approve_block_code:
      approval.auto_approve_block_code ?? topLevel?.auto_approve_block_code,
    auto_approve_block_reason:
      approval.auto_approve_block_reason ?? topLevel?.auto_approve_block_reason,
    review_source: reviewSource,
    review_model: approval.review_model ?? topLevel?.review_model,
    review_latency_ms:
      approval.review_latency_ms ?? topLevel?.review_latency_ms,
  };
}

// ============================================================================
// Three-State Auto-Approve Notice Classification & Localized Labels
// ============================================================================

export type AutoApproveNoticeKind =
  | "hard_block"
  | "llm_rejected"
  | "llm_degraded";

export interface AutoApproveNotice {
  kind: AutoApproveNoticeKind;
  prefix: string;
  reason: string;
  fullText: string;
  reviewModel?: string;
  reviewLatencyMs?: number;
}

const BLOCK_CODE_FALLBACK_REASONS: Record<string, string> = {
  L3_HARD_BLOCK: "命中 L3 绝对毁灭性红线，任何自动模式均禁止自动放行",
  NO_AUTO_DYNAMIC_COMMAND: "包含动态命令名，存在绕过静态安全校验风险",
  NO_AUTO_DYNAMIC_TARGET: "包含动态重定向写入目标，无法静态确认写入路径安全",
  NO_AUTO_OPAQUE_SHELL_PIPE: "包含隐蔽 Shell 管道或进程替换载体，强制人工审批",
  NO_AUTO_INLINE_INTERPRETER: "包含内联脚本解释器执行参数，强制人工审批",
  GTFOBINS_FLAG_BLOCK: "命中高危间接执行参数，自动模式禁止放行",
  SENSITIVE_PATH_BLOCK: "涉及敏感系统路径或持久化目标，强制人工审批",
  SENSITIVE_TARGET_BLOCK: "涉及敏感系统路径或持久化目标，强制人工审批",
  DATA_EXFIL_FLAG_BLOCK: "包含本地文件上传或任意落盘参数，强制人工审批",
  EXFIL_FLAG_BLOCK: "包含本地文件上传或任意落盘参数，强制人工审批",
  CLOUD_METADATA_BLOCK: "禁止自动放行访问云元数据地址或携带云元数据请求头（SSRF 红线）",
  AST_SUMMARY_TRUNCATED: "命令结构过长导致 AST 摘要截断，按安全原则强制转人工审批",
  PARSE_ERROR: "命令语法解析失败，按安全原则强制转人工审批",
  LLM_REVIEW_REJECTED: "AI 审查判定该命令存在变更或安全风险，需人工确认",
  LLM_REVIEW_TIMEOUT: "AI 审查超时，已自动降级为人工审批",
  LLM_REVIEW_ERROR: "AI 审查服务暂时不可用，已自动降级为人工审批",
  LLM_REVIEW_LOW_CONFIDENCE: "AI 审查置信度未达放行阈值，已自动降级为人工审批",
  LLM_REVIEW_INVALID_OUTPUT: "AI 审查输出校验未通过，已自动降级为人工审批",
  LLM_REVIEW_COMMAND_TOO_LONG: "待审查命令长度超限，已强制转人工审批",
  LLM_REVIEW_SECRET_DETECTED: "待审查命令疑似包含密钥或凭据，已强制转人工审批",
  LLM_REVIEW_DISABLED: "系统未启用 LLM 语义审查，已转人工审批",
  LLM_REVIEW_READONLY_GUARD: "智能只读自动仅允许无副作用只读命令，已转人工审批",
};

const DEGRADED_LLM_CODES = new Set([
  "LLM_REVIEW_TIMEOUT",
  "LLM_REVIEW_ERROR",
  "LLM_REVIEW_LOW_CONFIDENCE",
  "LLM_REVIEW_INVALID_OUTPUT",
  "LLM_REVIEW_COMMAND_TOO_LONG",
  "LLM_REVIEW_SECRET_DETECTED",
  "LLM_REVIEW_DISABLED",
]);

export function formatAutoApproveBlockReason(
  blockCode?: string | null,
  blockReason?: string | null
): string {
  const trimmedReason = (blockReason ?? "").trim();
  if (trimmedReason) {
    return trimmedReason;
  }
  const normalizedCode = (blockCode ?? "").trim().toUpperCase();
  if (normalizedCode && normalizedCode in BLOCK_CODE_FALLBACK_REASONS) {
    return BLOCK_CODE_FALLBACK_REASONS[normalizedCode];
  }
  if (normalizedCode.startsWith("LLM_REVIEW_")) {
    return "AI 审查未自动放行，已转入人工审批";
  }
  return "当前自动模式策略未放行该命令，请人工确认";
}

export function classifyAutoApproveNotice(input: {
  autoApproveBlocked?: boolean;
  autoApproveBlockCode?: string | null;
  autoApproveBlockReason?: string | null;
  reviewSource?: ReviewSource | string | null;
  reviewModel?: string | null;
  reviewLatencyMs?: number | null;
  riskLevel?: string | null;
}): AutoApproveNotice | null {
  const blockCode = (input.autoApproveBlockCode ?? "").trim().toUpperCase();
  const rawReason = (input.autoApproveBlockReason ?? "").trim();
  const reviewSource = (input.reviewSource ?? "").trim().toLowerCase();
  const reviewModel = (input.reviewModel ?? "").trim() || undefined;
  const reviewLatencyMs =
    typeof input.reviewLatencyMs === "number" &&
    Number.isFinite(input.reviewLatencyMs) &&
    input.reviewLatencyMs >= 0
      ? input.reviewLatencyMs
      : undefined;

  const hasSignal = Boolean(
    input.autoApproveBlocked ||
      blockCode ||
      rawReason ||
      (reviewSource && reviewSource !== "none")
  );
  if (!hasSignal) {
    return null;
  }

  const reason = formatAutoApproveBlockReason(blockCode, rawReason);

  // 1. Deterministic hard block (Layer 0 / static_guard / L3)
  const isHardBlock =
    reviewSource === "static_guard" ||
    input.riskLevel === "L3" ||
    blockCode === "L3_HARD_BLOCK" ||
    blockCode === "CLOUD_METADATA_BLOCK" ||
    blockCode === "AST_SUMMARY_TRUNCATED" ||
    blockCode.startsWith("NO_AUTO_") ||
    blockCode.startsWith("L2_NO_AUTO_") ||
    blockCode.startsWith("GTFOBINS_") ||
    blockCode.startsWith("SENSITIVE_") ||
    blockCode.startsWith("DATA_EXFIL_") ||
    blockCode.startsWith("EXFIL_") ||
    blockCode === "PARSE_ERROR";

  if (isHardBlock) {
    const prefix = "自动模式未放行";
    return {
      kind: "hard_block",
      prefix,
      reason,
      fullText: `${prefix} · ${reason}`,
      reviewModel,
      reviewLatencyMs,
    };
  }

  // 2. LLM review rejected
  if (
    blockCode === "LLM_REVIEW_REJECTED" ||
    blockCode === "LLM_REVIEW_READONLY_GUARD"
  ) {
    const prefix = reviewModel
      ? `AI 审查转人工（${reviewModel}）`
      : "AI 审查转人工";
    return {
      kind: "llm_rejected",
      prefix,
      reason,
      fullText: `${prefix} · ${reason}`,
      reviewModel,
      reviewLatencyMs,
    };
  }

  // 3. LLM review degraded (timeout / error / low confidence / other LLM_REVIEW_*)
  if (
    DEGRADED_LLM_CODES.has(blockCode) ||
    blockCode.startsWith("LLM_REVIEW_")
  ) {
    const prefix = "AI 审查已降级为人工审批";
    return {
      kind: "llm_degraded",
      prefix,
      reason,
      fullText: `${prefix} · ${reason}`,
      reviewModel,
      reviewLatencyMs,
    };
  }

  // 4. Fallback when review_source is llm_reviewer without an explicit code
  if (reviewSource === "llm_reviewer") {
    const prefix = reviewModel
      ? `AI 审查转人工（${reviewModel}）`
      : "AI 审查转人工";
    return {
      kind: "llm_rejected",
      prefix,
      reason,
      fullText: `${prefix} · ${reason}`,
      reviewModel,
      reviewLatencyMs,
    };
  }

  const prefix = "自动模式未放行";
  return {
    kind: "hard_block",
    prefix,
    reason,
    fullText: `${prefix} · ${reason}`,
    reviewModel,
    reviewLatencyMs,
  };
}

export function getReviewSourceLabel(source?: string | null): string {
  switch ((source ?? "").trim().toLowerCase()) {
    case "static_guard":
      return "确定性 AST 护栏";
    case "llm_reviewer":
      return "LLM 语义审查";
    case "none":
    case "":
      return "未触发审查";
    default:
      return "智能审查引擎";
  }
}

export function getReviewDecisionLabel(decision?: string | null): string {
  switch ((decision ?? "").trim().toLowerCase()) {
    case "allow":
      return "自动放行";
    case "require_approval":
      return "转人工审批";
    case "hard_block":
    case "blocked":
      return "规则硬拦截";
    case "degraded":
    case "fallback":
      return "降级转人工";
    case "":
      return "—";
    default:
      return "转人工审批";
  }
}

export function getWebApprovalModeLabel(mode?: string | null): string | null {
  switch ((mode ?? "").trim().toLowerCase()) {
    case "web_auto_mode_llm_review":
      return "AI 审查自动放行";
    case "web_auto_mode":
      return "自动模式静态放行";
    case "web_l1_auto":
      return "L1 只读自动放行";
    case "web_manual_approve":
      return "Web 人工批准";
    case "web_manual_modify":
      return "Web 修改后批准";
    case "web_manual_reject":
      return "Web 人工拒绝";
    default:
      return null;
  }
}
