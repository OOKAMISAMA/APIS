/**
 * Pure helpers for APIS Phase 3B (v1.11.0):
 * - Session Fork boundary computation (aligned with backend internal/server/ai/fork.go)
 * - Default fork title generation & real-time validation (1..120 Unicode code points)
 * - Pure-frontend Markdown diagnostics report builder (safe escaping, zero secrets)
 * - Diagnostics drawer session isolation & side-effect guards
 *
 * Kept free of Vite `@/` runtime imports so Node's native test runner
 * (`node --test`) can execute unit tests directly.
 */

import type {
  CommandExecutionDTO,
  ForkSessionResponse,
  SessionDiagnosticsResponse,
  SessionDiagnosticsSlowCommandDTO,
} from "@/lib/api";
import {
  formatAuditTimestamp,
  formatDurationMs,
} from "../audit/auditUtils.ts";
import { formatFileSizeBytes } from "./imageUpload.ts";
import {
  createLatestRequestGuard,
  formatCompactTokens,
  getTriageOriginMeta,
  getTriageStatusMeta,
  type LatestRequestGuard,
} from "../audit/triageHelpers.ts";

export const MAX_FORK_TITLE_RUNES = 120;
export const DEFAULT_FORK_TITLE_SUFFIX = " (分支)";
export const DEFAULT_SESSION_TITLE = "新排障会话";

// eslint-disable-next-line no-control-regex
const FORBIDDEN_TITLE_CONTROL_RE = /[\u0000-\u001f\u007f-\u009f]/;
// eslint-disable-next-line no-control-regex
const FORBIDDEN_TITLE_CONTROL_GLOBAL_RE = /[\u0000-\u001f\u007f-\u009f]/g;

export interface ForkableMessageLike {
  id: string;
  role: "user" | "assistant" | "tool" | "system" | string;
  blocks_json?: string | null;
  tool_calls_json?: string | null;
  tool_call_id?: string | null;
  isOptimistic?: boolean;
  isError?: boolean;
}

export interface ForkBoundaryAnalysis {
  /** Exact set of persisted message IDs that are valid atomic Turn fork boundaries. */
  forkableMessageIds: Set<string>;
  /**
   * Maps a ToolCallGroup's `groupKey` (the originating assistant message ID)
   * to the closing `role === "tool"` message ID once all tool calls in that
   * batch are closed. Incomplete batches are omitted.
   */
  toolGroupBoundaryByGroupKey: Record<string, string>;
  /** Number of persisted messages in the prefix up to and including each forkable message ID. */
  messageCountByBoundaryId: Record<string, number>;
}

export interface ForkTitleValidationResult {
  valid: boolean;
  trimmed: string;
  length: number;
  error?: string;
}

export function countUnicodeCodePoints(value: string): number {
  return Array.from(value).length;
}

export function containsForbiddenForkTitleChar(value: string): boolean {
  return FORBIDDEN_TITLE_CONTROL_RE.test(value);
}

export function sanitizeForkTitleControlChars(value: string): string {
  return value.replace(FORBIDDEN_TITLE_CONTROL_GLOBAL_RE, "");
}

export function truncateCodePoints(value: string, maxCodePoints: number): string {
  if (maxCodePoints <= 0) return "";
  const chars = Array.from(value);
  if (chars.length <= maxCodePoints) return value;
  return chars.slice(0, maxCodePoints).join("");
}

/**
 * Generates a default branch title matching backend `buildDefaultForkTitle`
 * and guarantees total length <= 120 Unicode code points without control chars.
 */
export function buildDefaultForkTitle(sourceTitle?: string | null): string {
  const cleaned = sanitizeForkTitleControlChars(sourceTitle ?? "").trim();
  const suffixLen = countUnicodeCodePoints(DEFAULT_FORK_TITLE_SUFFIX);
  const maxBaseLen = MAX_FORK_TITLE_RUNES - suffixLen;

  let base = cleaned || DEFAULT_SESSION_TITLE;
  if (countUnicodeCodePoints(base) > maxBaseLen) {
    base = truncateCodePoints(base, maxBaseLen).trim();
  }
  if (!base) {
    base = DEFAULT_SESSION_TITLE;
  }
  return `${base}${DEFAULT_FORK_TITLE_SUFFIX}`;
}

/**
 * Validates a user-entered fork title against the backend contract:
 * 1..120 Unicode runes, no NUL or control characters.
 */
export function validateForkTitleInput(raw: string): ForkTitleValidationResult {
  if (containsForbiddenForkTitleChar(raw)) {
    const trimmed = raw.trim();
    return {
      valid: false,
      trimmed,
      length: countUnicodeCodePoints(trimmed),
      error: "分支标题不能包含换行或控制字符",
    };
  }
  const trimmed = raw.trim();
  const length = countUnicodeCodePoints(trimmed);
  if (length < 1) {
    return {
      valid: false,
      trimmed,
      length,
      error: "请输入分支标题（1~120 个字符）",
    };
  }
  if (length > MAX_FORK_TITLE_RUNES) {
    return {
      valid: false,
      trimmed,
      length,
      error: `分支标题长度不能超过 ${MAX_FORK_TITLE_RUNES} 个字符`,
    };
  }
  return {
    valid: true,
    trimmed,
    length,
  };
}

/**
 * Identifies ephemeral client-only messages that do not exist in SQLite and
 * therefore must never display a fork action.
 */
export function isSyntheticClientMessage(msg: ForkableMessageLike): boolean {
  if (!msg || !msg.id) return true;
  if (msg.isOptimistic === true) return true;
  const id = msg.id.trim();
  if (!id) return true;
  if (
    id === "streaming-draft" ||
    id.startsWith("msg-user-") ||
    id.startsWith("msg-ai-err-") ||
    id.startsWith("sys-auto-exp") ||
    id.startsWith("sys-affinity-") ||
    id.startsWith("sys-continue-")
  ) {
    return true;
  }
  return false;
}

interface ParsedCallIdsResult {
  ids: string[];
  malformed: boolean;
}

function parseBlockEnvelopeToolIds(
  rawBlocks: string | null | undefined,
  targetBlockType: "tool_call" | "tool_result"
): ParsedCallIdsResult | null {
  const trimmed = (rawBlocks ?? "").trim();
  if (!trimmed) {
    return null;
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== "object") {
    return null;
  }
  const blocks = (parsed as { blocks?: unknown }).blocks;
  if (!Array.isArray(blocks) || blocks.length === 0) {
    return null;
  }
  const ids: string[] = [];
  for (const blk of blocks) {
    if (!blk || typeof blk !== "object") {
      continue;
    }
    if ((blk as { type?: unknown }).type !== targetBlockType) {
      continue;
    }
    const id =
      typeof (blk as { tool_call_id?: unknown }).tool_call_id === "string"
        ? (blk as { tool_call_id: string }).tool_call_id.trim()
        : "";
    if (!id) {
      return { ids: [], malformed: true };
    }
    ids.push(id);
  }
  if (ids.length > 0) {
    return { ids, malformed: false };
  }
  return null;
}

function parseAssistantToolCallIds(
  msg: ForkableMessageLike
): ParsedCallIdsResult {
  const fromBlocks = parseBlockEnvelopeToolIds(msg.blocks_json, "tool_call");
  if (fromBlocks !== null) {
    return fromBlocks;
  }

  const trimmed = (msg.tool_calls_json ?? "").trim();
  if (!trimmed || trimmed === "[]" || trimmed === "null") {
    return { ids: [], malformed: false };
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return { ids: [], malformed: true };
  }
  if (!Array.isArray(parsed)) {
    return { ids: [], malformed: true };
  }
  const ids: string[] = [];
  for (const item of parsed) {
    if (!item || typeof item !== "object") {
      return { ids: [], malformed: true };
    }
    const id =
      typeof (item as { id?: unknown }).id === "string"
        ? (item as { id: string }).id.trim()
        : "";
    if (!id) {
      return { ids: [], malformed: true };
    }
    ids.push(id);
  }
  return { ids, malformed: false };
}

function parseToolResultCallIds(msg: ForkableMessageLike): ParsedCallIdsResult {
  const fromBlocks = parseBlockEnvelopeToolIds(msg.blocks_json, "tool_result");
  if (fromBlocks !== null) {
    return fromBlocks;
  }

  const trimmed = (msg.tool_calls_json ?? "").trim();
  if (trimmed && trimmed !== "[]" && trimmed !== "{}" && trimmed !== "null") {
    let parsed: unknown;
    try {
      parsed = JSON.parse(trimmed);
    } catch {
      return { ids: [], malformed: true };
    }
    if (Array.isArray(parsed)) {
      const ids: string[] = [];
      for (const item of parsed) {
        if (!item || typeof item !== "object") {
          return { ids: [], malformed: true };
        }
        const id =
          typeof (item as { tool_call_id?: unknown }).tool_call_id === "string"
            ? (item as { tool_call_id: string }).tool_call_id.trim()
            : "";
        if (!id) {
          return { ids: [], malformed: true };
        }
        ids.push(id);
      }
      if (ids.length > 0) {
        return { ids, malformed: false };
      }
    } else if (parsed && typeof parsed === "object") {
      const id =
        typeof (parsed as { tool_call_id?: unknown }).tool_call_id === "string"
          ? (parsed as { tool_call_id: string }).tool_call_id.trim()
          : "";
      if (id) {
        return { ids: [id], malformed: false };
      }
    } else {
      return { ids: [], malformed: true };
    }
  }

  const directId = (msg.tool_call_id ?? "").trim();
  if (directId) {
    return { ids: [directId], malformed: false };
  }
  return { ids: [], malformed: false };
}

/**
 * Computes valid fork boundaries and maps closed `ToolCallGroup` containers
 * (keyed by originating assistant message ID) to their closing `tool` message ID.
 *
 * Strictly mirrors `internal/server/ai/fork.go#ValidateForkBoundary`:
 * - Prefers `blocks_json` (MessageBlocksEnvelope) and falls back to `tool_calls_json` / `tool_call_id`.
 * - Assistant messages declaring tool_calls (or duplicate tool_call_ids) are NOT forkable themselves.
 * - Intermediate tool results while sibling tool_call_ids remain open are NOT forkable.
 * - Any tool message with missing, undeclared, or already-closed duplicate tool_call_id
 *   immediately taints the prefix (`prefixTainted = true`), blocking that message and
 *   every subsequent message from forking.
 */
export function analyzeForkBoundaries(
  messages: readonly ForkableMessageLike[]
): ForkBoundaryAnalysis {
  const forkableMessageIds = new Set<string>();
  const toolGroupBoundaryByGroupKey: Record<string, string> = {};
  const messageCountByBoundaryId: Record<string, number> = {};

  const declaredCalls = new Set<string>();
  const openToolCalls = new Map<string, number>();
  const assistantByCallId = new Map<string, string>();
  let prefixTainted = false;
  let persistedCount = 0;

  for (const msg of messages) {
    if (!msg) continue;
    if (isSyntheticClientMessage(msg)) {
      continue;
    }
    persistedCount += 1;
    const msgId = msg.id.trim();

    if (msg.role === "assistant") {
      const { ids, malformed } = parseAssistantToolCallIds(msg);
      if (malformed) {
        prefixTainted = true;
        continue;
      }
      for (const callId of ids) {
        if (declaredCalls.has(callId)) {
          prefixTainted = true;
          continue;
        }
        declaredCalls.add(callId);
        openToolCalls.set(callId, (openToolCalls.get(callId) ?? 0) + 1);
        assistantByCallId.set(callId, msgId);
      }
      if (!prefixTainted && openToolCalls.size === 0) {
        forkableMessageIds.add(msgId);
        messageCountByBoundaryId[msgId] = persistedCount;
      }
      continue;
    }

    if (msg.role === "tool") {
      const { ids, malformed } = parseToolResultCallIds(msg);
      if (malformed || ids.length === 0) {
        prefixTainted = true;
        continue;
      }
      let ownerGroupKey: string | undefined;
      for (const callId of ids) {
        const cur = openToolCalls.get(callId) ?? 0;
        if (cur <= 0) {
          prefixTainted = true;
          continue;
        }
        if (cur > 1) {
          openToolCalls.set(callId, cur - 1);
        } else {
          openToolCalls.delete(callId);
        }
        const owner = assistantByCallId.get(callId);
        if (owner) {
          ownerGroupKey = owner;
        }
      }

      if (!prefixTainted && openToolCalls.size === 0) {
        forkableMessageIds.add(msgId);
        messageCountByBoundaryId[msgId] = persistedCount;
        if (ownerGroupKey) {
          toolGroupBoundaryByGroupKey[ownerGroupKey] = msgId;
        }
      }
      continue;
    }

    // user / system messages are valid boundaries only when prefix is untainted
    // and no tool call is left open.
    if (!prefixTainted && openToolCalls.size === 0) {
      forkableMessageIds.add(msgId);
      messageCountByBoundaryId[msgId] = persistedCount;
    }
  }

  return {
    forkableMessageIds,
    toolGroupBoundaryByGroupKey,
    messageCountByBoundaryId,
  };
}

/**
 * Convenience wrapper returning the exact set of valid forkable boundary message IDs.
 */
export function getForkableMessageIds(
  messages: readonly ForkableMessageLike[]
): Set<string> {
  return analyzeForkBoundaries(messages).forkableMessageIds;
}

const FORK_ERROR_MESSAGES: Record<string, string> = {
  SESSION_RUNNING_CANNOT_FORK:
    "当前会话正在流式推理运行中，请等待本轮结束或中止后再分叉",
  SESSION_PENDING_APPROVAL_CANNOT_FORK:
    "当前会话存在待审批命令，请先批准或拒绝审批后再分叉",
  INVALID_FORK_BOUNDARY:
    "该消息位于未闭环的工具调用批次中，请选择已闭环的消息边界分叉",
  FORK_ATTACHMENT_LIMIT_EXCEEDED:
    "截至分叉点的图片附件超出单次分叉上限（最多 50 张且总计不超过 100 MiB）",
  INVALID_REQUEST: "分叉参数校验失败，请检查分支标题（1~120 字符且不含控制字符）",
  NOT_FOUND: "原会话或目标分叉消息不存在，请刷新页面后重试",
};

export function formatForkAPIError(
  err: unknown,
  fallback = "创建会话分支失败，请稍后重试"
): string {
  if (err && typeof err === "object") {
    const code =
      typeof (err as { code?: unknown }).code === "string"
        ? (err as { code: string }).code
        : undefined;
    if (code && code in FORK_ERROR_MESSAGES) {
      return FORK_ERROR_MESSAGES[code];
    }
    const message =
      typeof (err as { message?: unknown }).message === "string"
        ? (err as { message: string }).message.trim()
        : "";
    if (message) return message;
  }
  return fallback;
}

export function buildForkSuccessToast(res: ForkSessionResponse): {
  tone: "info" | "warning";
  message: string;
} {
  const title = res.session?.title || "新分支";
  const droppedCount = Array.isArray(res.dropped_node_ids)
    ? res.dropped_node_ids.length
    : 0;
  const omittedAttachments = Math.max(0, res.omitted_attachment_count || 0);

  const notices: string[] = [];
  if (droppedCount > 0) {
    notices.push(`${droppedCount} 个已删除节点未继承`);
  }
  if (omittedAttachments > 0) {
    notices.push(`${omittedAttachments} 个缺失图片附件已降级为文本提示`);
  }

  if (notices.length > 0) {
    return {
      tone: "warning",
      message: `已创建分支「${title}」（复制 ${res.copied_message_count} 条消息）；${notices.join("，")}。`,
    };
  }

  const rollupSuffix = res.rollup_preserved ? "，已继承归档检查点" : "";
  return {
    tone: "info",
    message: `已创建分支「${title}」（复制 ${res.copied_message_count} 条消息${rollupSuffix}）。`,
  };
}

/**
 * Returns `diag` ONLY when the drawer is open and `diag.session_id` matches the
 * currently active `sessionId`, eliminating first-frame cross-session flicker.
 */
export function resolveDiagnosticsForSession(
  diag: SessionDiagnosticsResponse | null,
  sessionId: string | null,
  open: boolean
): SessionDiagnosticsResponse | null {
  if (!open) return null;
  const target = (sessionId ?? "").trim();
  if (!diag || !target) return null;
  return diag.session_id === target ? diag : null;
}

/**
 * Binds a `LatestRequestGuard` instance to a `useEffect` mount/unmount cycle so
 * React `StrictMode` double-invocation (`setup -> cleanup -> setup`) creates a
 * fresh active guard on each setup and only disposes the local guard created by
 * that setup on cleanup, preserving permanent post-unmount disposal semantics.
 */
export function mountLatestRequestGuard(
  guardRef: { current: LatestRequestGuard },
  onSetup?: () => void,
  onCleanup?: () => void
): () => void {
  const guard = createLatestRequestGuard();
  guardRef.current = guard;
  onSetup?.();
  return () => {
    guard.dispose();
    onCleanup?.();
  };
}

/**
 * Guard helper verifying whether an async clipboard/timer callback in
 * SessionDiagnosticsDrawer still belongs to the active mounted session.
 */
export function shouldApplyDiagnosticsSideEffect(
  mounted: boolean,
  open: boolean,
  currentSessionId: string | null,
  targetSessionId: string | null
): boolean {
  const current = (currentSessionId ?? "").trim();
  const target = (targetSessionId ?? "").trim();
  return mounted && open && current !== "" && current === target;
}

/**
 * Converts a Top 10 slow command row from GET /sessions/{id}/diagnostics into
 * an initial CommandExecutionDTO suitable for ExecutionSnapshotDrawer.
 */
export function slowCommandToExecutionDTO(
  cmd: SessionDiagnosticsSlowCommandDTO,
  sessionId: string
): CommandExecutionDTO {
  return {
    id: cmd.id,
    session_id: sessionId,
    node_id: cmd.node_id,
    original_command: cmd.original_command,
    final_command: cmd.final_command || cmd.original_command,
    risk_level: cmd.risk_level,
    trigger_type: cmd.trigger_type,
    status: cmd.status,
    exit_code: cmd.exit_code ?? null,
    output_text: "",
    truncated: false,
    duration_ms: Math.max(0, cmd.duration_ms || 0),
    created_at: cmd.created_at,
    origin_kind: "web_session",
    tool_name: "execute_command",
  };
}

// ============================================================================
// Pure-Frontend Safe Markdown Diagnostics Report Builder
// ============================================================================

export function formatPercentRate(rate: number | undefined | null): string {
  if (typeof rate !== "number" || !Number.isFinite(rate) || rate <= 0) {
    return "0.0%";
  }
  const clamped = Math.min(1, Math.max(0, rate));
  return `${(clamped * 100).toFixed(1)}%`;
}

/**
 * Strips control characters, collapses newlines, and escapes Markdown special
 * characters so untrusted titles/commands/objectives cannot break tables or
 * inject HTML/Markdown structures.
 */
export function escapeMarkdownInline(value: string | undefined | null): string {
  if (!value) return "";
  return value
    .replace(/\r\n|\r|\n/g, " ")
    .replace(FORBIDDEN_TITLE_CONTROL_GLOBAL_RE, "")
    .replace(/\\/g, "\\\\")
    .replace(/([`*_[\]<>|])/g, "\\$1")
    .trim();
}

export function escapeMarkdownCodeSpan(
  value: string | undefined | null,
  maxChars = 120
): string {
  if (!value) return "`--`";
  const singleLine = value
    .replace(/\r\n|\r|\n/g, " ")
    .replace(FORBIDDEN_TITLE_CONTROL_GLOBAL_RE, "")
    .replace(/\|/g, "\\|")
    .trim();
  const truncated =
    countUnicodeCodePoints(singleLine) > maxChars
      ? `${truncateCodePoints(singleLine, maxChars)}…`
      : singleLine;
  if (!truncated) return "`--`";
  // Pick a backtick fence longer than any consecutive backtick run in content.
  const runs = truncated.match(/`+/g);
  const maxRun = runs ? Math.max(...runs.map((r) => r.length)) : 0;
  const fence = "`".repeat(maxRun + 1);
  const needsPad = truncated.startsWith("`") || truncated.endsWith("`");
  return needsPad ? `${fence} ${truncated} ${fence}` : `${fence}${truncated}${fence}`;
}

function formatStatusMapInline(byStatus?: Record<string, number> | null): string {
  if (!byStatus) return "无";
  const entries = Object.entries(byStatus)
    .filter(([, count]) => typeof count === "number" && count > 0)
    .sort(([a], [b]) => a.localeCompare(b));
  if (entries.length === 0) return "无";
  return entries
    .map(([status, count]) => `${escapeMarkdownInline(status)}: ${count}`)
    .join(" / ");
}

export interface DiagnosticsReportOptions {
  nodeNameById?: Record<string, string>;
}

const REDACTED_MARKER = "[REDACTED]";
const REDACTED_PRIVATE_KEY_MARKER = "[REDACTED_PRIVATE_KEY]";

const PEM_PRIVATE_KEY_BLOCK_RE =
  /-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----/g;
const PEM_PRIVATE_KEY_HEADER_RE = /-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----/g;
const URL_USERINFO_CRED_RE =
  /(\b[a-z][a-z0-9+.-]*:\/\/)([^/\s:@"'`<>|;]+):([^@\s"'`<>|;]+)@/gi;
const URL_SENSITIVE_QUERY_RE =
  /([?&](?:token|access_token|api_key|apikey|secret|password|passwd|sig|signature|auth|key)=)([^&\s"'`#<>|;]+)/gi;
const AUTH_HEADER_CRED_RE =
  /(\bAuthorization\s*[:=]\s*)(Bearer|Basic|Token)\s+([^\s"'`<>|;]+)/gi;
const CLI_FLAG_CRED_RE =
  /(--(?:password|passwd|token|access-token|auth-token|api-key|apikey|secret|client-secret|private-key)(?:\s*=\s*|\s+))(?:"[^"]*"|'[^']*'|[^\s"'`<>|;]+)/gi;
const KV_CRED_ASSIGN_RE =
  /(\b[A-Za-z0-9_]*(?:api_?key|auth_?token|access_?token|refresh_?token|client_?secret|private_?key|token|secret|password|passwd)\s*=\s*)(?:"[^"]*"|'[^']*'|[^\s"'`<>|;&]+)/gi;
const STANDALONE_BEARER_RE =
  /(\bBearer\s+)(?!\[REDACTED\])([A-Za-z0-9._~+/=-]{6,})/gi;
const STANDALONE_BASIC_RE =
  /(\bBasic\s+)(?!\[REDACTED\])([A-Za-z0-9+/=]{8,})/g;
const APIS_SERVICE_TOKEN_RE = /\bapis_st_[A-Za-z0-9_.-]+/g;
const SK_KEY_RE = /\bsk-[A-Za-z0-9_.-]{8,}/g;
const GITHUB_TOKEN_RE = /\bgh[pousr]_[A-Za-z0-9]{12,}/g;
const GITLAB_TOKEN_RE = /\bglpat-[A-Za-z0-9_-]{12,}/g;
const GOOGLE_API_KEY_RE = /\bAIza[0-9A-Za-z_-]{16,}/g;
const AWS_ACCESS_KEY_RE = /\bAKIA[0-9A-Z]{16}\b/g;
const SLACK_TOKEN_RE = /\bxox[baprs]-[A-Za-z0-9-]{10,}/g;
const JWT_TOKEN_RE =
  /\beyJ[A-Za-z0-9_-]{6,}\.eyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}/g;

/**
 * Redacts credentials, tokens, URL secrets, CLI secret flags, env assignments,
 * and PEM private key markers from untrusted command/objective/title strings
 * before Markdown escaping or truncation (M-02 / Design §2.7).
 */
export function redactDiagnosticsSensitiveText(input: string): string {
  if (!input) return "";
  return input
    .replace(PEM_PRIVATE_KEY_BLOCK_RE, REDACTED_PRIVATE_KEY_MARKER)
    .replace(PEM_PRIVATE_KEY_HEADER_RE, REDACTED_PRIVATE_KEY_MARKER)
    .replace(URL_USERINFO_CRED_RE, `$1$2:${REDACTED_MARKER}@`)
    .replace(URL_SENSITIVE_QUERY_RE, `$1${REDACTED_MARKER}`)
    .replace(AUTH_HEADER_CRED_RE, `$1$2 ${REDACTED_MARKER}`)
    .replace(CLI_FLAG_CRED_RE, `$1${REDACTED_MARKER}`)
    .replace(KV_CRED_ASSIGN_RE, `$1${REDACTED_MARKER}`)
    .replace(STANDALONE_BEARER_RE, `$1${REDACTED_MARKER}`)
    .replace(STANDALONE_BASIC_RE, `$1${REDACTED_MARKER}`)
    .replace(APIS_SERVICE_TOKEN_RE, REDACTED_MARKER)
    .replace(SK_KEY_RE, REDACTED_MARKER)
    .replace(GITHUB_TOKEN_RE, REDACTED_MARKER)
    .replace(GITLAB_TOKEN_RE, REDACTED_MARKER)
    .replace(GOOGLE_API_KEY_RE, REDACTED_MARKER)
    .replace(AWS_ACCESS_KEY_RE, REDACTED_MARKER)
    .replace(SLACK_TOKEN_RE, REDACTED_MARKER)
    .replace(JWT_TOKEN_RE, REDACTED_MARKER);
}

/**
 * Pure frontend generator for a clean, safely escaped, secret-free Markdown
 * troubleshooting postmortem report from GET /api/v1/sessions/{id}/diagnostics.
 */
export function buildDiagnosticsMarkdownReport(
  diag: SessionDiagnosticsResponse,
  options?: DiagnosticsReportOptions
): string {
  const nodeNameById = options?.nodeNameById ?? {};
  const cc = diag.cache_and_context;
  const cmds = diag.commands;
  const subs = diag.subagents;
  const lin = diag.lineage;

  const lines: string[] = [];

  lines.push(
    `# APIS 排障复盘简报：${escapeMarkdownInline(redactDiagnosticsSensitiveText(diag.title || "")) || "未命名会话"}`
  );
  lines.push("");
  lines.push("## 1. 会话概览");
  lines.push(`- **会话 ID**: ${escapeMarkdownCodeSpan(diag.session_id)}`);
  lines.push(`- **创建时间**: ${formatAuditTimestamp(diag.created_at)}`);
  lines.push(`- **最近更新**: ${formatAuditTimestamp(diag.updated_at)}`);
  lines.push(`- **消息总数**: ${diag.message_count}`);
  if (cc.last_provider_type || cc.last_model_id) {
    const providerLabel = [cc.last_provider_type, cc.last_model_id]
      .filter(Boolean)
      .join(" / ");
    lines.push(`- **最近使用模型**: ${escapeMarkdownCodeSpan(providerLabel)}`);
  }

  lines.push("");
  lines.push("## 2. 上下文与缓存效能");
  lines.push(
    `- **Prompt 冻结**: ${cc.prompt_frozen ? "已冻结" : "未冻结"} | **Affinity Epoch**: ${escapeMarkdownCodeSpan(`e${cc.affinity_epoch}`)} | **已知节点数**: ${cc.known_node_count}`
  );
  lines.push(
    `- **能力开关**: Ops Skills ${cc.skills_tool_enabled ? "开启" : "关闭"} / Read-Only Subagent ${cc.subagent_tool_enabled ? "开启" : "关闭"} / Log Inspect ${cc.log_inspect_tool_enabled ? "开启" : "关闭"} / Rollup 归档 ${cc.rollup_active ? `已激活 (${cc.rollup_count} 次)` : `未激活 (${cc.rollup_count} 次)`}`
  );
  lines.push(
    `- **日志附件与检索**: 日志附件 ${cc.log_attachments_count ?? 0} 份（${formatFileSizeBytes(cc.log_attachments_total_bytes ?? 0)}），服务端检索调用 ${cc.log_inspect_calls_count ?? 0} 次`
  );
  lines.push(
    `- **主会话请求与缓存**: ${cc.requests} 次请求（命中 ${cc.cache_hit_requests} 次），综合缓存命中率 **${formatPercentRate(cc.cache_hit_rate)}**（最近一次 ${formatPercentRate(cc.last_hit_rate)}）`
  );
  lines.push(
    `- **主会话 Token**: 总输入 ${formatCompactTokens(cc.total_prompt_tokens)}（非缓存 ${formatCompactTokens(cc.total_input_tokens)} / 缓存读取 ${formatCompactTokens(cc.total_cache_read_tokens)} / 缓存写入 ${formatCompactTokens(cc.total_cache_write_tokens)}），输出 ${formatCompactTokens(cc.total_output_tokens)}，最近上下文 ${formatCompactTokens(cc.last_context_tokens)}`
  );
  lines.push(
    `- **Subagent Token 对比**: Prompt ${formatCompactTokens(subs.total_prompt_tokens)} / Completion ${formatCompactTokens(subs.total_completion_tokens)} / Cached ${formatCompactTokens(subs.total_cached_tokens)}（命中率 ${formatPercentRate(subs.cache_hit_rate)}）`
  );
  if (diag.token_usage?.ledger_backed) {
    const tu = diag.token_usage;
    lines.push(
      `- **账本累计消耗**: 总计 ${formatCompactTokens(tu.total_tokens)}（输入 ${formatCompactTokens(tu.total_input_tokens)} / 输出 ${formatCompactTokens(tu.output_tokens)}，Reasoning ${formatCompactTokens(tu.reasoning_tokens)}，命中率 ${formatPercentRate(tu.cache_hit_rate)}，精确覆盖 ${tu.exact_usage_requests}/${tu.total_requests}）`
    );
    lines.push(
      `- **账本口径拆分**: 本分支直接消耗 ${formatCompactTokens(tu.direct_branch_tokens)} / 子代理分诊消耗 ${formatCompactTokens(tu.subagent_tokens)}${lin.has_parent ? "（仅统计当前分支，不含父会话历史）" : ""}`
    );
  }

  lines.push("");
  lines.push("## 3. 命令风险分布与 Top 10 慢命令");
  lines.push(
    `- **执行总数**: ${cmds.total_count}（已完结 ${cmds.finished_count}） | **风险分级**: L1 只读 ${cmds.l1_count} / L2 变更 ${cmds.l2_count} / L3 红线 ${cmds.l3_count}`
  );
  lines.push(`- **状态分布**: ${formatStatusMapInline(cmds.by_status)}`);
  lines.push(
    `- **耗时统计**: 平均 ${formatDurationMs(cmds.avg_duration_ms)} / P95 ${formatDurationMs(cmds.p95_duration_ms)} / 总耗时 ${formatDurationMs(cmds.total_duration_ms)}`
  );

  if (cmds.slowest_commands.length > 0) {
    lines.push("");
    lines.push("| # | 节点 | 风险 | 状态 | 耗时 | 命令 |");
    lines.push("| --- | --- | --- | --- | --- | --- |");
    cmds.slowest_commands.slice(0, 10).forEach((sc, idx) => {
      const nodeLabel = redactDiagnosticsSensitiveText(
        nodeNameById[sc.node_id] || sc.node_id || "--"
      );
      const exitStr =
        typeof sc.exit_code === "number" ? ` (exit ${sc.exit_code})` : "";
      const cmdText = redactDiagnosticsSensitiveText(
        sc.final_command || sc.original_command || ""
      );
      lines.push(
        `| ${idx + 1} | ${escapeMarkdownInline(nodeLabel)} | ${escapeMarkdownInline(sc.risk_level)} | ${escapeMarkdownInline(sc.status)}${exitStr} | ${formatDurationMs(sc.duration_ms)} | ${escapeMarkdownCodeSpan(cmdText, 100)} |`
      );
    });
  } else {
    lines.push("- 暂无命令执行记录。");
  }

  lines.push("");
  lines.push("## 4. Subagent 分治汇总");
  lines.push(
    `- **派生次数**: ${subs.total_runs} | **总步数**: ${subs.total_steps} | **累计耗时**: ${formatDurationMs(subs.total_duration_ms)} | **状态分布**: ${formatStatusMapInline(subs.by_status)}`
  );
  if (subs.recent_runs.length > 0) {
    lines.push("");
    lines.push("| 运行 ID | 来源 | 状态 | 步数 | 耗时 | 排查目标 |");
    lines.push("| --- | --- | --- | --- | --- | --- |");
    for (const run of subs.recent_runs) {
      const statusMeta = getTriageStatusMeta(run.status);
      const originMeta = getTriageOriginMeta(run.origin_kind);
      const safeObjective = redactDiagnosticsSensitiveText(run.objective || "--");
      lines.push(
        `| ${escapeMarkdownCodeSpan(run.id)} | ${escapeMarkdownInline(originMeta.shortLabel)} | ${escapeMarkdownInline(statusMeta.label)} | ${run.steps_used}/${run.max_steps} | ${formatDurationMs(run.duration_ms)} | ${escapeMarkdownInline(truncateCodePoints(safeObjective, 90))} |`
      );
    }
  } else {
    lines.push("- 暂无 Subagent 分治排障记录。");
  }

  lines.push("");
  lines.push("## 5. 分叉谱系");
  if (!lin.has_parent) {
    lines.push("- **父会话**: 无（原始根会话）");
  } else if (lin.parent_exists && lin.parent_session_id) {
    const pTitle = escapeMarkdownInline(
      redactDiagnosticsSensitiveText(
        lin.parent_title || lin.forked_from_title || lin.parent_session_id
      )
    );
    const anchor = lin.forked_from_message_id
      ? `（锚点消息 ${escapeMarkdownCodeSpan(lin.forked_from_message_id)}）`
      : "";
    lines.push(
      `- **父会话**: ${pTitle} (${escapeMarkdownCodeSpan(lin.parent_session_id)})${anchor}`
    );
  } else {
    const deletedTitle = escapeMarkdownInline(
      redactDiagnosticsSensitiveText(
        lin.forked_from_title || lin.parent_title || "原会话"
      )
    );
    lines.push(`- **父会话**: ${deletedTitle}（原会话已删除）`);
  }

  lines.push(`- **直接子分支数**: ${lin.total_child_forks}`);
  if (lin.child_forks.length > 0) {
    for (const child of lin.child_forks) {
      lines.push(
        `  - ${escapeMarkdownInline(redactDiagnosticsSensitiveText(child.title || ""))} (${escapeMarkdownCodeSpan(child.id)}) · 分叉于 ${formatAuditTimestamp(child.created_at)}`
      );
    }
  }

  return lines.join("\n");
}
