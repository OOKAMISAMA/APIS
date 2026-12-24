/**
 * Dual-path normalizer for the built-in `load_skill` Tier 1 hydration tool.
 *
 * Unifies:
 * 1. Real-time SSE `EventToolResult` (`tool_result`, `tool_name === "load_skill"`)
 * 2. Persisted history replay from `GET /api/v1/sessions/{id}` / `/messages`
 *    (`role === "tool"`, `tool_calls_json` metadata + `<ops_skill>` or JSON `content`)
 *
 * Kept free of Vite `@/` runtime imports so `node --test` can execute unit tests directly.
 */

import type { MessageDTO } from "@/lib/api";
import type { SSEAIEventPayload } from "@/lib/sse";
import type { ToolCardItem } from "@/pages/workbench/types";

export const LOAD_SKILL_TOOL_NAME = "load_skill";

export type SkillLoadStatus = "loaded" | "already_loaded" | "error";

export interface SkillLoadCardModel {
  toolName: typeof LOAD_SKILL_TOOL_NAME;
  toolCallId: string;
  slug: string;
  name?: string;
  status: SkillLoadStatus;
  alreadyLoaded: boolean;
  bodyMarkdown: string;
  note?: string;
  errorCode?: string;
  contentSha256?: string;
}

export interface StrippedOpsSkillEnvelope {
  body: string;
  slug?: string;
  name?: string;
  hadEnvelope: boolean;
}

const DEFAULT_ALREADY_LOADED_NOTE =
  "此技能内容已在当前对话上下文中，AI 可直接参考前文。";

const SKILL_TOOL_ERROR_NOTES: Record<string, string> = {
  SKILL_NOT_AVAILABLE:
    "该运维技能不存在或未启用，仅可加载当前已启用目录中的技能。",
  INVALID_ARGUMENTS: "技能调用参数无效，AI 已收到提示并继续常规排查。",
  SKILL_STORE_UNAVAILABLE: "运维技能库暂不可用，AI 将按常规方式继续排查。",
  SKILL_LOAD_FAILED: "读取运维技能失败，AI 将按常规方式继续排查。",
};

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

/**
 * Strips the outer `<ops_skill ...>...</ops_skill>` isolation envelope and
 * the leading advisory security boundary declaration line injected by
 * `internal/server/ai/skill_tool.go#formatIsolatedSkillBody`, returning clean
 * SOP Markdown suitable for `SafeMarkdown`.
 */
export function stripOpsSkillEnvelope(raw: string): StrippedOpsSkillEnvelope {
  const normalized = (raw || "").replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const trimmed = normalized.trim();
  if (!trimmed) {
    return { body: "", hadEnvelope: false };
  }

  let slug: string | undefined;
  let name: string | undefined;
  let inner = normalized;
  let hadEnvelope = false;

  const openMatch = trimmed.match(/^<ops_skill\b([^>]*)>\s*\n?/i);
  if (openMatch) {
    hadEnvelope = true;
    const attrs = openMatch[1] || "";
    slug = extractXmlAttr(attrs, "slug");
    name = extractXmlAttr(attrs, "name");
    inner = trimmed.slice(openMatch[0].length);
    const closeMatch = inner.match(/\n?\s*<\/ops_skill>\s*$/i);
    if (closeMatch) {
      inner = inner.slice(0, inner.length - closeMatch[0].length);
    }
  }

  // Strip the mandatory leading advisory security boundary line if present.
  const lines = inner.split("\n");
  if (
    lines.length > 0 &&
    /^\s*\[安全边界声明[：:].*\]\s*$/.test(lines[0])
  ) {
    lines.shift();
  }

  const cleanBody = lines
    .join("\n")
    .replace(/&lt;\/ops_skill&gt;/gi, "</ops_skill>")
    .replace(/^\n+/, "")
    .replace(/\n+$/, "");

  return {
    body: cleanBody,
    slug,
    name,
    hadEnvelope,
  };
}

interface ParsedToolMessageMeta {
  tool_call_id?: string;
  name?: string;
  skill_slug?: string;
  skill_name?: string;
  skill_content_sha256?: string;
  already_loaded?: boolean;
}

interface ParsedStructuredSkillJSON {
  slug?: string;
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

function resolveFriendlyErrorNote(errorCode?: string, fallbackNote?: string): string {
  if (fallbackNote && fallbackNote.trim()) {
    return fallbackNote.trim();
  }
  if (errorCode && errorCode in SKILL_TOOL_ERROR_NOTES) {
    return SKILL_TOOL_ERROR_NOTES[errorCode];
  }
  return "未能加载该运维技能，AI 将按常规方式继续排查。";
}

/**
 * Normalizes a real-time SSE `tool_result` event (`tool_name === "load_skill"`)
 * into the unified `SkillLoadCardModel`.
 */
export function normalizeSkillToolEvent(
  evt: Pick<
    SSEAIEventPayload,
    | "tool_call_id"
    | "tool_name"
    | "slug"
    | "name"
    | "already_loaded"
    | "status"
    | "content"
    | "error"
  >
): SkillLoadCardModel | null {
  if (evt.tool_name !== LOAD_SKILL_TOOL_NAME) {
    return null;
  }

  const toolCallId = (evt.tool_call_id || "").trim();
  const statusStr = (evt.status || "").trim().toLowerCase();
  const isError = statusStr === "error" || Boolean(evt.error);
  const isAlreadyLoaded =
    Boolean(evt.already_loaded) || statusStr === "already_loaded";

  if (isError) {
    const errorCode = (evt.error || "SKILL_LOAD_FAILED").trim();
    return {
      toolName: LOAD_SKILL_TOOL_NAME,
      toolCallId,
      slug: (evt.slug || "").trim(),
      name: evt.name?.trim() || undefined,
      status: "error",
      alreadyLoaded: false,
      bodyMarkdown: "",
      errorCode,
      note: resolveFriendlyErrorNote(errorCode),
    };
  }

  if (isAlreadyLoaded) {
    return {
      toolName: LOAD_SKILL_TOOL_NAME,
      toolCallId,
      slug: (evt.slug || "").trim(),
      name: evt.name?.trim() || undefined,
      status: "already_loaded",
      alreadyLoaded: true,
      bodyMarkdown: "",
      note: DEFAULT_ALREADY_LOADED_NOTE,
    };
  }

  const stripped = stripOpsSkillEnvelope(evt.content || "");
  return {
    toolName: LOAD_SKILL_TOOL_NAME,
    toolCallId,
    slug: (evt.slug || stripped.slug || "").trim(),
    name: evt.name?.trim() || stripped.name || undefined,
    status: "loaded",
    alreadyLoaded: false,
    bodyMarkdown: stripped.body,
  };
}

/**
 * Normalizes a persisted `role === "tool"` message returned by
 * `GET /api/v1/sessions/{id}` or `/messages` into the unified `SkillLoadCardModel`.
 * Returns `null` for non-`load_skill` tool messages (e.g. `execute_command`).
 */
export function normalizeSkillToolHistoryMessage(
  msg: Pick<MessageDTO, "id" | "role" | "content" | "tool_calls_json">
): SkillLoadCardModel | null {
  if (msg.role !== "tool") {
    return null;
  }

  const meta = tryParseJSONObject<ParsedToolMessageMeta>(msg.tool_calls_json);
  // Strictly rely on structured tool metadata (never classify by untrusted stdout prefix)
  // so malicious managed-node output starting with `<ops_skill` cannot spoof a skill card.
  const isLoadSkill =
    meta?.name === LOAD_SKILL_TOOL_NAME ||
    (!meta?.name && Boolean(meta?.skill_slug));

  if (!isLoadSkill) {
    return null;
  }

  const toolCallId = (meta?.tool_call_id || msg.id || "").trim();
  const parsedContentJSON = tryParseJSONObject<ParsedStructuredSkillJSON>(
    msg.content
  );

  // Case 1: Deduped / already loaded in active window
  if (
    meta?.already_loaded === true ||
    parsedContentJSON?.status === "already_loaded"
  ) {
    return {
      toolName: LOAD_SKILL_TOOL_NAME,
      toolCallId,
      slug: (meta?.skill_slug || parsedContentJSON?.slug || "").trim(),
      name: meta?.skill_name?.trim() || undefined,
      status: "already_loaded",
      alreadyLoaded: true,
      bodyMarkdown: "",
      note: parsedContentJSON?.note?.trim() || DEFAULT_ALREADY_LOADED_NOTE,
      contentSha256: meta?.skill_content_sha256 || undefined,
    };
  }

  // Case 2: Structured error JSON (not_available / invalid_arguments / error)
  if (
    parsedContentJSON &&
    (parsedContentJSON.error ||
      parsedContentJSON.status === "error" ||
      parsedContentJSON.status === "not_available" ||
      parsedContentJSON.status === "invalid_arguments")
  ) {
    const errorCode = parsedContentJSON.error?.trim() || "SKILL_NOT_AVAILABLE";
    return {
      toolName: LOAD_SKILL_TOOL_NAME,
      toolCallId,
      slug: (meta?.skill_slug || parsedContentJSON.slug || "").trim(),
      name: meta?.skill_name?.trim() || undefined,
      status: "error",
      alreadyLoaded: false,
      bodyMarkdown: "",
      errorCode,
      note: resolveFriendlyErrorNote(errorCode, parsedContentJSON.note),
    };
  }

  // Case 3: Normal hydrated SOP body wrapped in <ops_skill>...</ops_skill>
  const stripped = stripOpsSkillEnvelope(msg.content || "");
  return {
    toolName: LOAD_SKILL_TOOL_NAME,
    toolCallId,
    slug: (meta?.skill_slug || stripped.slug || "").trim(),
    name: meta?.skill_name?.trim() || stripped.name || undefined,
    status: "loaded",
    alreadyLoaded: false,
    bodyMarkdown: stripped.body,
    contentSha256: meta?.skill_content_sha256 || undefined,
  };
}

export function buildSkillCardTaskId(
  toolCallId?: string,
  fallbackId?: string
): string {
  const key = (toolCallId || fallbackId || "").trim();
  return key ? `skill-${key}` : `skill-${Date.now()}`;
}

export function skillModelToToolCard(
  model: SkillLoadCardModel,
  meta: {
    sessionId: string;
    messageId?: string | null;
    groupKey?: string;
    createdAt: string;
    fallbackId?: string;
  }
): ToolCardItem {
  const taskId = buildSkillCardTaskId(model.toolCallId, meta.fallbackId);
  const groupKey = meta.groupKey || meta.messageId || taskId;
  return {
    id: taskId,
    taskId,
    toolCallId: model.toolCallId || undefined,
    toolName: LOAD_SKILL_TOOL_NAME,
    skillLoad: model,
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
    truncated: false,
    durationMs: 0,
    createdAt: meta.createdAt,
    isPendingApproval: false,
  };
}

/**
 * Converts an SSE `tool_result` event for `load_skill` into a `ToolCardItem`.
 */
export function skillEventToToolCard(
  evt: SSEAIEventPayload,
  sessionId: string
): ToolCardItem | null {
  const model = normalizeSkillToolEvent(evt);
  if (!model) return null;
  const createdAt = evt.timestamp || new Date().toISOString();
  return skillModelToToolCard(model, {
    sessionId: evt.session_id || sessionId,
    messageId: evt.message_id ?? null,
    groupKey: evt.message_id || buildSkillCardTaskId(model.toolCallId),
    createdAt,
    fallbackId: `${Date.now()}`,
  });
}

interface AssistantToolCallEntry {
  id?: string;
}

/**
 * Extracts all `load_skill` tool cards from persisted session messages and
 * attaches each card to its originating assistant message ID so mixed turns
 * (`load_skill` + `execute_command`) group and render cleanly together.
 */
export function extractSkillToolCardsFromMessages(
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

    const model = normalizeSkillToolHistoryMessage(msg);
    if (!model) {
      continue;
    }

    const parentAssistantId =
      (model.toolCallId && assistantByToolCallId.get(model.toolCallId)) ||
      lastAssistantMsgId ||
      null;

    cards.push(
      skillModelToToolCard(model, {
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

export function isSkillLoadCard(
  card: Pick<ToolCardItem, "toolName" | "skillLoad"> | null | undefined
): boolean {
  if (!card) return false;
  return card.toolName === LOAD_SKILL_TOOL_NAME || Boolean(card.skillLoad);
}

export function getSkillLoadBadgeLabel(model: SkillLoadCardModel): string {
  const slugLabel = model.slug || "unknown";
  if (model.status === "already_loaded") {
    return `技能已在当前上下文 · ${slugLabel}`;
  }
  if (model.status === "error") {
    return model.slug
      ? `运维技能不可用 · ${slugLabel}`
      : "运维技能调用未生效";
  }
  return `已加载运维技能 · ${slugLabel}`;
}
