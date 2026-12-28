/**
 * Dual-path normalizer for the built-in `inspect_log_attachment` server-side
 * read-only log inspection tool.
 *
 * Unifies:
 * 1. Real-time SSE `EventToolResult` (`tool_result`, `tool_name === "inspect_log_attachment"`)
 * 2. Persisted history replay from `GET /api/v1/sessions/{id}` / `/messages`
 *    (`role === "tool"`, `tool_calls_json` metadata + `<untrusted_log_excerpt>` or error JSON)
 *
 * Kept free of Vite `@/` runtime imports so `node --import ./src/test-utils/tsxLoader.mjs --test`
 * can execute unit tests directly.
 */

import type { MessageDTO } from "@/lib/api";
import type { SSEAIEventPayload, SSELogInspectMeta } from "@/lib/sse";
import type { ToolCardItem } from "@/pages/workbench/types";

export const INSPECT_LOG_ATTACHMENT_TOOL_NAME = "inspect_log_attachment";

export type LogInspectAction = "stats" | "slice" | "search" | string;
export type LogInspectCardStatus = "completed" | "error";

export interface LogInspectCardModel {
  toolName: typeof INSPECT_LOG_ATTACHMENT_TOOL_NAME;
  toolCallId: string;
  attachmentId: string;
  filename: string;
  action: LogInspectAction;
  query?: string;
  fixedString?: boolean;
  caseInsensitive?: boolean;
  startLine?: number;
  endLine?: number;
  totalLines?: number;
  matchCount?: number;
  returnedLines?: number;
  truncated: boolean;
  durationMs: number;
  status: LogInspectCardStatus;
  errorCode?: string;
  note?: string;
  excerptPreview?: string;
}

const LOG_INSPECT_ERROR_NOTES: Record<string, string> = {
  LOG_ATTACHMENT_NOT_FOUND: "指定的日志附件不存在或当前会话无权访问。",
  INVALID_ARGUMENTS: "日志检索参数校验失败，AI 已收到提示并继续排查。",
  INVALID_REGEX: "正则表达式语法无效（Go RE2），AI 将改用字面量或修正正则重试。",
  LOG_INSPECT_TIMEOUT: "日志检索超时（超过 3 秒上限），请缩小行号范围或关键字。",
  LOG_ATTACHMENT_FILE_MISSING: "日志文件在存储目录中已丢失，无法读取正文。",
  LOG_INSPECT_FAILED: "读取日志文件失败，AI 将按常规方式继续排查。",
  CANCELED: "日志检索已取消。",
};

interface ParsedLogInspectToolMeta {
  tool_call_id?: string;
  name?: string;
  tool_name?: string;
  duration_ms?: number;
  log_inspect?: SSELogInspectMeta;
  error?: string;
}

interface ParsedLogInspectErrorJSON {
  status?: string;
  error?: string;
  note?: string;
}

function tryParseJSONObject<T>(raw: string | undefined): T | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed.startsWith("{") || !trimmed.endsWith("}")) {
    return null;
  }
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed as T;
    }
  } catch {
    return null;
  }
  return null;
}

function toPositiveInt(v: unknown): number | undefined {
  if (typeof v === "number" && Number.isFinite(v) && v > 0) {
    return Math.floor(v);
  }
  return undefined;
}

function toNonNegativeInt(v: unknown): number | undefined {
  if (typeof v === "number" && Number.isFinite(v) && v >= 0) {
    return Math.floor(v);
  }
  return undefined;
}

function unescapeXmlEntities(str: string): string {
  return str
    .replace(/&quot;/g, '"')
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&amp;/g, "&");
}

function extractXmlAttr(attrText: string, attrName: string): string | undefined {
  const re = new RegExp(`\\b${attrName}\\s*=\\s*"([^"]*)"`, "i");
  const match = attrText.match(re);
  if (!match) return undefined;
  return unescapeXmlEntities(match[1]).trim() || undefined;
}

export interface StrippedLogExcerptEnvelope {
  body: string;
  attachmentId?: string;
  filename?: string;
  action?: string;
  hadEnvelope: boolean;
}

/**
 * Strips the outer `<untrusted_log_excerpt ...>...</untrusted_log_excerpt>` wrapper
 * when rendering a compact optional preview from persisted tool history.
 */
export function stripUntrustedLogExcerptEnvelope(
  raw: string
): StrippedLogExcerptEnvelope {
  const normalized = (raw || "").replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const trimmed = normalized.trim();
  if (!trimmed) {
    return { body: "", hadEnvelope: false };
  }

  const openMatch = trimmed.match(/^<untrusted_log_excerpt\b([^>]*)>\s*\n?/i);
  if (!openMatch) {
    return { body: trimmed, hadEnvelope: false };
  }

  const attrs = openMatch[1] || "";
  let inner = trimmed.slice(openMatch[0].length);
  const closeMatch = inner.match(/\n?\s*<\/untrusted_log_excerpt>\s*$/i);
  if (closeMatch) {
    inner = inner.slice(0, inner.length - closeMatch[0].length);
  }

  return {
    body: inner.replace(/^\n+/, "").replace(/\n+$/, ""),
    attachmentId: extractXmlAttr(attrs, "attachment_id"),
    filename: extractXmlAttr(attrs, "filename"),
    action: extractXmlAttr(attrs, "action"),
    hadEnvelope: true,
  };
}

function resolveFriendlyLogInspectErrorNote(
  errorCode?: string,
  fallbackNote?: string
): string {
  if (fallbackNote && fallbackNote.trim()) {
    return fallbackNote.trim();
  }
  if (errorCode && errorCode in LOG_INSPECT_ERROR_NOTES) {
    return LOG_INSPECT_ERROR_NOTES[errorCode];
  }
  return "日志检索未能完成，AI 将继续按现有上下文排查。";
}

function buildModelFromMeta(params: {
  toolCallId: string;
  meta?: SSELogInspectMeta | null;
  statusRaw?: string;
  errorCodeRaw?: string;
  noteRaw?: string;
  truncatedFallback?: boolean;
  durationMsFallback?: number;
  envelope?: StrippedLogExcerptEnvelope;
}): LogInspectCardModel {
  const meta = params.meta ?? undefined;
  const errorCode = (params.errorCodeRaw || "").trim() || undefined;
  const statusLower = (params.statusRaw || "").trim().toLowerCase();
  const isError = statusLower === "error" || Boolean(errorCode);

  const attachmentId = (
    meta?.attachment_id ||
    params.envelope?.attachmentId ||
    ""
  ).trim();
  const filename = (
    meta?.filename ||
    params.envelope?.filename ||
    attachmentId ||
    "unknown.log"
  ).trim();
  const action = (
    meta?.action ||
    params.envelope?.action ||
    "inspect"
  ).trim();

  const startLine = toPositiveInt(meta?.start_line);
  const endLine = toPositiveInt(meta?.end_line);
  const totalLines = toNonNegativeInt(meta?.total_lines);
  const matchCount = toNonNegativeInt(meta?.match_count);
  const returnedLines = toNonNegativeInt(meta?.returned_lines);
  const durationMs =
    toNonNegativeInt(meta?.duration_ms) ??
    toNonNegativeInt(params.durationMsFallback) ??
    0;
  const truncated = Boolean(meta?.truncated ?? params.truncatedFallback);

  return {
    toolName: INSPECT_LOG_ATTACHMENT_TOOL_NAME,
    toolCallId: params.toolCallId,
    attachmentId,
    filename,
    action,
    query: typeof meta?.query === "string" && meta.query ? meta.query : undefined,
    fixedString: meta?.fixed_string ? true : undefined,
    caseInsensitive: meta?.case_insensitive ? true : undefined,
    startLine,
    endLine,
    totalLines,
    matchCount,
    returnedLines,
    truncated,
    durationMs,
    status: isError ? "error" : "completed",
    errorCode: isError ? errorCode || "LOG_INSPECT_FAILED" : undefined,
    note: isError
      ? resolveFriendlyLogInspectErrorNote(errorCode, params.noteRaw)
      : undefined,
    excerptPreview:
      !isError && params.envelope?.body ? params.envelope.body : undefined,
  };
}

/**
 * Normalizes a real-time SSE `tool_result` event (`tool_name === "inspect_log_attachment"`)
 * into the unified `LogInspectCardModel`.
 */
export function normalizeLogInspectToolEvent(
  evt: Pick<
    SSEAIEventPayload,
    | "tool_call_id"
    | "tool_name"
    | "status"
    | "error"
    | "truncated"
    | "duration_ms"
    | "log_inspect"
  >
): LogInspectCardModel | null {
  if (evt.tool_name !== INSPECT_LOG_ATTACHMENT_TOOL_NAME) {
    return null;
  }

  return buildModelFromMeta({
    toolCallId: (evt.tool_call_id || "").trim(),
    meta: evt.log_inspect,
    statusRaw: evt.status,
    errorCodeRaw: evt.error,
    truncatedFallback: evt.truncated,
    durationMsFallback: evt.duration_ms,
  });
}

/**
 * Normalizes a persisted `role === "tool"` message returned by
 * `GET /api/v1/sessions/{id}` or `/messages` into the unified `LogInspectCardModel`.
 *
 * Strictly checks structured `tool_calls_json` metadata (never untrusted stdout
 * content prefix) to prevent managed-node output spoofing (L-05).
 */
export function normalizeLogInspectToolHistoryMessage(
  msg: Pick<MessageDTO, "id" | "role" | "content" | "tool_calls_json">
): LogInspectCardModel | null {
  if (msg.role !== "tool") {
    return null;
  }

  const meta = tryParseJSONObject<ParsedLogInspectToolMeta>(msg.tool_calls_json);
  const isLogInspect =
    meta?.name === INSPECT_LOG_ATTACHMENT_TOOL_NAME ||
    meta?.tool_name === INSPECT_LOG_ATTACHMENT_TOOL_NAME;

  if (!isLogInspect) {
    return null;
  }

  const toolCallId = (meta?.tool_call_id || msg.id || "").trim();
  const parsedErrorJSON = tryParseJSONObject<ParsedLogInspectErrorJSON>(
    msg.content
  );
  const hasJsonError = Boolean(
    parsedErrorJSON &&
      (parsedErrorJSON.status === "error" || parsedErrorJSON.error)
  );
  const errorCode =
    meta?.error?.trim() || parsedErrorJSON?.error?.trim() || undefined;
  const noteRaw = parsedErrorJSON?.note?.trim() || undefined;

  const envelope =
    !hasJsonError && !errorCode && msg.content
      ? stripUntrustedLogExcerptEnvelope(msg.content)
      : undefined;

  return buildModelFromMeta({
    toolCallId,
    meta: meta?.log_inspect,
    statusRaw: hasJsonError || errorCode ? "error" : "completed",
    errorCodeRaw: errorCode,
    noteRaw,
    durationMsFallback: meta?.duration_ms,
    envelope,
  });
}

export function buildLogInspectCardTaskId(
  toolCallId?: string,
  fallbackId?: string
): string {
  const key = (toolCallId || fallbackId || "").trim();
  return key ? `log-inspect-${key}` : `log-inspect-${Date.now()}`;
}

export function logInspectModelToToolCard(
  model: LogInspectCardModel,
  meta: {
    sessionId: string;
    messageId?: string | null;
    groupKey?: string;
    createdAt: string;
    fallbackId?: string;
  }
): ToolCardItem {
  const taskId = buildLogInspectCardTaskId(model.toolCallId, meta.fallbackId);
  const groupKey = meta.groupKey || meta.messageId || taskId;
  return {
    id: taskId,
    taskId,
    toolCallId: model.toolCallId || undefined,
    toolName: INSPECT_LOG_ATTACHMENT_TOOL_NAME,
    logInspectCard: model,
    sessionId: meta.sessionId,
    messageId: meta.messageId ?? null,
    groupKey,
    nodeId: "",
    originalCommand: "",
    finalCommand: "",
    riskLevel: "L1",
    triggerType: "l1_auto",
    status: model.status === "error" ? "failed" : "success",
    exitCode: null,
    outputText: "",
    truncated: model.truncated,
    durationMs: model.durationMs,
    createdAt: meta.createdAt,
    isPendingApproval: false,
  };
}

/**
 * Converts an SSE `tool_result` event for `inspect_log_attachment` into a `ToolCardItem`.
 */
export function logInspectEventToToolCard(
  evt: SSEAIEventPayload,
  sessionId: string
): ToolCardItem | null {
  const model = normalizeLogInspectToolEvent(evt);
  if (!model) return null;
  const createdAt = evt.timestamp || new Date().toISOString();
  return logInspectModelToToolCard(model, {
    sessionId: evt.session_id || sessionId,
    messageId: evt.message_id ?? null,
    groupKey: evt.message_id || buildLogInspectCardTaskId(model.toolCallId),
    createdAt,
    fallbackId: `${Date.now()}`,
  });
}

interface AssistantToolCallEntry {
  id?: string;
}

/**
 * Extracts all `inspect_log_attachment` tool cards from persisted session messages
 * and attaches each card to its originating assistant message ID so mixed turns
 * group cleanly in the timeline.
 */
export function extractLogInspectToolCardsFromMessages(
  messages: readonly Pick<
    MessageDTO,
    "id" | "session_id" | "role" | "content" | "tool_calls_json" | "created_at"
  >[],
  sessionId: string
): ToolCardItem[] {
  const assistantByToolCallId = new Map<string, string>();
  let lastAssistantMsgId: string | null = null;
  const cards: ToolCardItem[] = [];

  for (const msg of messages) {
    if (msg.role === "assistant") {
      lastAssistantMsgId = msg.id;
      if (msg.tool_calls_json && msg.tool_calls_json.trim().startsWith("[")) {
        try {
          const parsed: unknown = JSON.parse(msg.tool_calls_json);
          if (Array.isArray(parsed)) {
            for (const item of parsed as AssistantToolCallEntry[]) {
              if (item && typeof item.id === "string" && item.id.trim()) {
                assistantByToolCallId.set(item.id.trim(), msg.id);
              }
            }
          }
        } catch {
          // Ignore malformed historical tool_calls_json arrays.
        }
      }
      continue;
    }

    if (msg.role !== "tool") {
      continue;
    }

    const model = normalizeLogInspectToolHistoryMessage(msg);
    if (!model) {
      continue;
    }

    const parentAssistantId =
      (model.toolCallId && assistantByToolCallId.get(model.toolCallId)) ||
      lastAssistantMsgId ||
      null;

    cards.push(
      logInspectModelToToolCard(model, {
        sessionId: msg.session_id || sessionId,
        messageId: parentAssistantId,
        groupKey: parentAssistantId || msg.id,
        createdAt: msg.created_at,
        fallbackId: msg.id,
      })
    );
  }

  return cards;
}

export function isLogInspectCard(
  card: Pick<ToolCardItem, "toolName" | "logInspectCard"> | null | undefined
): boolean {
  if (!card) return false;
  return (
    card.toolName === INSPECT_LOG_ATTACHMENT_TOOL_NAME ||
    Boolean(card.logInspectCard)
  );
}

export function formatLogInspectLineRange(
  startLine?: number,
  endLine?: number
): string | null {
  if (!startLine || startLine <= 0) return null;
  if (endLine && endLine >= startLine && endLine !== startLine) {
    return `L${startLine}–L${endLine}`;
  }
  return `L${startLine}`;
}

export function formatLogInspectActionLabel(model: LogInspectCardModel): string {
  switch (model.action) {
    case "stats":
      return "摘要概览";
    case "slice": {
      const range = formatLogInspectLineRange(model.startLine, model.endLine);
      return range ? `读取 ${range}` : "读取区间";
    }
    case "search":
      return model.query ? `检索 "${model.query}"` : "关键字检索";
    default:
      return model.action || "检索";
  }
}
