/**
 * Dual-path anti-spoofing normalizer for the built-in `spawn_readonly_subagent`
 * L1 read-only autonomous triage tool and Handoff context cards.
 *
 * Security Invariants (Phase 2B P2B-08):
 * 1. Subagent card recognition STRICTLY trusts structured tool metadata
 *    (`meta.name === "spawn_readonly_subagent"`). Untrusted stdout from
 *    `execute_command` starting with `<subagent_report` MUST NEVER be
 *    misclassified as a SubagentRunCard.
 * 2. Handoff context card recognition STRICTLY trusts structured metadata
 *    (`role === "system"` with `handoff.kind === "triage_handoff"` or
 *    `tool_calls_json` JSON object `kind === "triage_handoff"`). Free-form
 *    message text prefixes MUST NEVER spoof a handoff card.
 *
 * Kept free of Vite `@/` runtime imports so `node --test` can execute unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import type {
  MessageDTO,
  TriageHandoffContextMeta,
  TriageRunStatus,
  TriageSuggestedAction,
  TriageTokenUsage,
} from "@/lib/api";
import type { SSEAIEventPayload } from "@/lib/sse";
import type { RealtimeSubagentProgress } from "@/stores/sseSubagentProgress";
import type { ToolCardItem, ToolCardStatus } from "@/pages/workbench/types";

export const SPAWN_READONLY_SUBAGENT_TOOL_NAME = "spawn_readonly_subagent";
export const TRIAGE_HANDOFF_META_KIND = "triage_handoff";

export type SubagentRunStatus = TriageRunStatus;

export interface SubagentRunCardModel {
  toolName: typeof SPAWN_READONLY_SUBAGENT_TOOL_NAME;
  toolCallId: string;
  triageId: string;
  status: SubagentRunStatus;
  objective: string;
  nodeIds: string[];
  skillSlugs: string[];
  stepsUsed: number;
  maxSteps: number;
  execCount: number;
  evidenceExecIds: string[];
  summaryMarkdown: string;
  summaryPreview?: string;
  suggestedActions: TriageSuggestedAction[];
  tokenUsage?: TriageTokenUsage | null;
  durationMs: number;
  latestNodeId?: string;
  latestCommand?: string;
  error?: string;
  note?: string;
}

export interface StrippedSubagentReportEnvelope {
  body: string;
  summaryMarkdown: string;
  triageId?: string;
  status?: string;
  stepsUsed?: number;
  maxSteps?: number;
  hadEnvelope: boolean;
}

const SUBAGENT_ERROR_NOTES: Record<string, string> = {
  CONCURRENCY_LIMIT_EXCEEDED:
    "当前会话或服务并发子代理槽位已满，请稍后重试或直接使用普通命令排查。",
  SKILL_NOT_AVAILABLE:
    "指定的预加载 Ops Skill 不存在或未启用，子代理未能启动。",
  SCOPE_FORBIDDEN: "目标节点不在当前会话活跃作用域内，服务端已拒绝启动子代理。",
  NO_LLM_PROVIDER: "当前未配置可用的主模型 Provider，无法启动只读子代理。",
  INVALID_ARGUMENTS: "子代理调用参数校验失败，AI 已收到提示。",
  SUBAGENT_TOOL_DISABLED:
    "当前会话未启用只读排障子代理工具（老会话在上下文压缩前维持原工具集）。",
  SUBAGENT_UNAVAILABLE: "只读排障子代理服务当前不可用。",
  SUBAGENT_RUN_FAILED: "只读排障子代理执行失败，请查看审计详情或改用分步排查。",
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

function normalizeStringArray(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const out: string[] = [];
  const seen = new Set<string>();
  for (const item of raw) {
    if (typeof item !== "string") continue;
    const clean = item.trim();
    if (!clean || seen.has(clean)) continue;
    seen.add(clean);
    out.push(clean);
  }
  return out;
}

function normalizeSuggestedActions(raw: unknown): TriageSuggestedAction[] {
  if (!Array.isArray(raw)) return [];
  const out: TriageSuggestedAction[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const obj = item as Record<string, unknown>;
    const command = typeof obj.command === "string" ? obj.command.trim() : "";
    const nodeId = typeof obj.node_id === "string" ? obj.node_id.trim() : "";
    const reason = typeof obj.reason === "string" ? obj.reason.trim() : "";
    const riskHint =
      typeof obj.risk_hint === "string" ? obj.risk_hint.trim() : undefined;
    if (!command && !reason) continue;
    out.push({
      node_id: nodeId,
      command,
      reason,
      ...(riskHint ? { risk_hint: riskHint } : {}),
    });
  }
  return out;
}

function normalizeTokenUsage(raw: unknown): TriageTokenUsage | null {
  if (!raw || typeof raw !== "object") return null;
  const obj = raw as Record<string, unknown>;
  const prompt =
    typeof obj.prompt_tokens === "number" && Number.isFinite(obj.prompt_tokens)
      ? Math.max(0, Math.floor(obj.prompt_tokens))
      : 0;
  const completion =
    typeof obj.completion_tokens === "number" &&
    Number.isFinite(obj.completion_tokens)
      ? Math.max(0, Math.floor(obj.completion_tokens))
      : 0;
  const cached =
    typeof obj.cached_tokens === "number" && Number.isFinite(obj.cached_tokens)
      ? Math.max(0, Math.floor(obj.cached_tokens))
      : 0;
  if (prompt === 0 && completion === 0 && cached === 0) return null;
  return {
    prompt_tokens: prompt,
    completion_tokens: completion,
    cached_tokens: cached,
  };
}

export function normalizeSubagentCardStatus(
  raw: string | undefined,
  fallback: SubagentRunStatus = "completed"
): SubagentRunStatus {
  const s = (raw || "").trim().toLowerCase();
  switch (s) {
    case "running":
    case "completed":
    case "partial":
    case "failed":
    case "canceled":
      return s;
    case "cancelled":
    case "aborted":
      return "canceled";
    case "error":
      return "failed";
    default:
      return fallback;
  }
}

export function isTerminalSubagentCardStatus(status: SubagentRunStatus): boolean {
  return (
    status === "completed" ||
    status === "partial" ||
    status === "failed" ||
    status === "canceled"
  );
}

/**
 * Strips the outer `<subagent_report ...>...</subagent_report>` isolation
 * envelope produced by `internal/server/ai/subagent_tool.go#FormatSubagentReport`,
 * and also extracts the clean summary portion before appended auto-generated
 * `### 证据索引` / `### 只读建议修复操作` sections when rendered alongside
 * structured UI sections.
 */
export function stripSubagentReportEnvelope(
  raw: string
): StrippedSubagentReportEnvelope {
  const normalized = (raw || "").replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const trimmed = normalized.trim();
  if (!trimmed) {
    return { body: "", summaryMarkdown: "", hadEnvelope: false };
  }

  let triageId: string | undefined;
  let status: string | undefined;
  let stepsUsed: number | undefined;
  let maxSteps: number | undefined;
  let inner = trimmed;
  let hadEnvelope = false;

  const openMatch = trimmed.match(/^<subagent_report\b([^>]*)>\s*\n?/i);
  if (openMatch) {
    hadEnvelope = true;
    const attrs = openMatch[1] || "";
    triageId = extractXmlAttr(attrs, "triage_id");
    status = extractXmlAttr(attrs, "status");
    const stepsAttr = extractXmlAttr(attrs, "steps");
    if (stepsAttr) {
      const m = stepsAttr.match(/^(\d+)\s*\/\s*(\d+)$/);
      if (m) {
        stepsUsed = Number.parseInt(m[1], 10);
        maxSteps = Number.parseInt(m[2], 10);
      }
    }
    inner = trimmed.slice(openMatch[0].length);
    const closeMatch = inner.match(/\n?\s*<\/subagent_report>\s*$/i);
    if (closeMatch) {
      inner = inner.slice(0, inner.length - closeMatch[0].length);
    }
  }

  const cleanBody = inner
    .replace(/&lt;\/subagent_report&gt;/gi, "</subagent_report>")
    .replace(/^\n+/, "")
    .replace(/\n+$/, "");

  // Extract the prose summary prior to the auto-appended evidence/actions blocks
  // so structured UI sections don't duplicate them verbatim.
  let summaryMarkdown = cleanBody;
  const trailerMatch = cleanBody.match(
    /\n{1,2}### (?:证据索引 \(evidence_exec_ids\)|只读建议修复操作 \(suggested_actions)/
  );
  if (trailerMatch && typeof trailerMatch.index === "number") {
    summaryMarkdown = cleanBody.slice(0, trailerMatch.index).trim();
  }

  return {
    body: cleanBody,
    summaryMarkdown: summaryMarkdown || cleanBody,
    triageId,
    status,
    stepsUsed,
    maxSteps,
    hadEnvelope,
  };
}

interface ParsedSubagentToolMessageMeta {
  tool_call_id?: string;
  name?: string;
  tool_name?: string;
  triage_id?: string;
  status?: string;
  objective?: string;
  node_ids?: unknown;
  skill_slugs?: unknown;
  steps_used?: number;
  max_steps?: number;
  exec_count?: number;
  evidence_exec_ids?: unknown;
  suggested_actions?: unknown;
  token_usage?: unknown;
  duration_ms?: number;
  error?: string;
}

interface ParsedSubagentErrorJSON {
  status?: string;
  error?: string;
  note?: string;
}

export interface ParsedAssistantSubagentCallArgs {
  nodeIds: string[];
  objective: string;
  skillSlugs: string[];
  maxSteps: number;
}

function resolveFriendlySubagentErrorNote(
  errorCode?: string,
  fallbackNote?: string
): string {
  if (fallbackNote && fallbackNote.trim()) {
    return fallbackNote.trim();
  }
  if (errorCode && errorCode in SUBAGENT_ERROR_NOTES) {
    return SUBAGENT_ERROR_NOTES[errorCode];
  }
  return "只读排障子代理执行未完成，请查看详细信息或改用常规命令排查。";
}

/**
 * Normalizes a persisted `role === "tool"` message into a `SubagentRunCardModel`.
 *
 * ANTI-SPOOFING REDLINE:
 * Strictly checks `meta.name === "spawn_readonly_subagent"`. Any `execute_command`
 * message or metadata-less tool row whose output begins with `<subagent_report`
 * returns `null`.
 */
export function normalizeSubagentToolHistoryMessage(
  msg: Pick<MessageDTO, "id" | "role" | "content" | "tool_calls_json">,
  assistantArgs?: ParsedAssistantSubagentCallArgs
): SubagentRunCardModel | null {
  if (msg.role !== "tool") {
    return null;
  }

  const meta = tryParseJSONObject<ParsedSubagentToolMessageMeta>(
    msg.tool_calls_json
  );
  // STRICT ANTI-SPOOFING CHECK: ONLY structured metadata `meta.name === "spawn_readonly_subagent"`
  if (!meta || meta.name !== SPAWN_READONLY_SUBAGENT_TOOL_NAME) {
    return null;
  }

  const toolCallId = (meta.tool_call_id || msg.id || "").trim();
  const parsedErrJSON = tryParseJSONObject<ParsedSubagentErrorJSON>(msg.content);

  const nodeIds = normalizeStringArray(meta.node_ids);
  const resolvedNodeIds =
    nodeIds.length > 0 ? nodeIds : (assistantArgs?.nodeIds ?? []);
  const skillSlugs = normalizeStringArray(meta.skill_slugs);
  const resolvedSkillSlugs =
    skillSlugs.length > 0 ? skillSlugs : (assistantArgs?.skillSlugs ?? []);
  const objective =
    (meta.objective || "").trim() || assistantArgs?.objective || "";

  // Case 1: Early validation / rejection error JSON before engine run produced a report
  if (
    parsedErrJSON &&
    (parsedErrJSON.status === "error" || Boolean(parsedErrJSON.error))
  ) {
    const errCode = (meta.error || parsedErrJSON.error || "SUBAGENT_RUN_FAILED").trim();
    return {
      toolName: SPAWN_READONLY_SUBAGENT_TOOL_NAME,
      toolCallId,
      triageId: (meta.triage_id || "").trim(),
      status: "failed",
      objective,
      nodeIds: resolvedNodeIds,
      skillSlugs: resolvedSkillSlugs,
      stepsUsed: typeof meta.steps_used === "number" ? meta.steps_used : 0,
      maxSteps:
        (typeof meta.max_steps === "number" && meta.max_steps > 0
          ? meta.max_steps
          : assistantArgs?.maxSteps) || 6,
      execCount: typeof meta.exec_count === "number" ? meta.exec_count : 0,
      evidenceExecIds: normalizeStringArray(meta.evidence_exec_ids),
      summaryMarkdown: "",
      suggestedActions: normalizeSuggestedActions(meta.suggested_actions),
      tokenUsage: normalizeTokenUsage(meta.token_usage),
      durationMs:
        typeof meta.duration_ms === "number" && meta.duration_ms > 0
          ? meta.duration_ms
          : 0,
      error: errCode,
      note: resolveFriendlySubagentErrorNote(errCode, parsedErrJSON.note),
    };
  }

  // Case 2: Standard `<subagent_report ...>` envelope or persisted summary
  const stripped = stripSubagentReportEnvelope(msg.content || "");
  const status = normalizeSubagentCardStatus(
    meta.status || stripped.status,
    "completed"
  );
  const evidenceExecIds = normalizeStringArray(meta.evidence_exec_ids);
  const stepsUsed =
    typeof meta.steps_used === "number"
      ? Math.max(0, meta.steps_used)
      : (stripped.stepsUsed ?? 0);
  const maxSteps =
    (typeof meta.max_steps === "number" && meta.max_steps > 0
      ? meta.max_steps
      : stripped.maxSteps || assistantArgs?.maxSteps) || 6;
  const execCount =
    typeof meta.exec_count === "number"
      ? Math.max(0, meta.exec_count)
      : evidenceExecIds.length;
  const errorMsg = (meta.error || "").trim() || undefined;

  return {
    toolName: SPAWN_READONLY_SUBAGENT_TOOL_NAME,
    toolCallId,
    triageId: (meta.triage_id || stripped.triageId || "").trim(),
    status,
    objective,
    nodeIds: resolvedNodeIds,
    skillSlugs: resolvedSkillSlugs,
    stepsUsed,
    maxSteps,
    execCount,
    evidenceExecIds,
    summaryMarkdown: stripped.summaryMarkdown,
    suggestedActions: normalizeSuggestedActions(meta.suggested_actions),
    tokenUsage: normalizeTokenUsage(meta.token_usage),
    durationMs:
      typeof meta.duration_ms === "number" && meta.duration_ms > 0
        ? meta.duration_ms
        : 0,
    error: errorMsg,
    note:
      status === "failed" && errorMsg
        ? resolveFriendlySubagentErrorNote(errorMsg, errorMsg)
        : undefined,
  };
}

/**
 * Merges a live SSE `subagent.progress` or `tool_result` (`spawn_readonly_subagent`)
 * event into an existing (or new) `SubagentRunCardModel`, honoring terminal-state
 * locking and monotonic step/exec progression.
 */
export function normalizeSubagentLiveEvent(
  evt: Pick<
    SSEAIEventPayload,
    | "type"
    | "tool_call_id"
    | "tool_name"
    | "triage_id"
    | "status"
    | "steps_used"
    | "max_steps"
    | "exec_count"
    | "latest_node_id"
    | "latest_command"
    | "duration_ms"
    | "summary_preview"
    | "content"
    | "error"
  >,
  existing?: SubagentRunCardModel | null,
  assistantArgs?: ParsedAssistantSubagentCallArgs
): SubagentRunCardModel | null {
  if (
    evt.type !== "subagent.progress" &&
    !(
      evt.type === "tool_result" &&
      evt.tool_name === SPAWN_READONLY_SUBAGENT_TOOL_NAME
    )
  ) {
    return null;
  }

  const toolCallId = (evt.tool_call_id || existing?.toolCallId || "").trim();
  const triageId = (evt.triage_id || existing?.triageId || "").trim();
  if (!toolCallId && !triageId) {
    return null;
  }

  const incomingStatus = normalizeSubagentCardStatus(
    evt.status || (evt.error ? "failed" : undefined),
    evt.type === "tool_result" ? "completed" : (existing?.status ?? "running")
  );

  // Terminal-state lock: never let delayed running progress regress a finished card.
  if (
    existing &&
    isTerminalSubagentCardStatus(existing.status) &&
    !isTerminalSubagentCardStatus(incomingStatus)
  ) {
    return existing;
  }

  const stripped =
    evt.type === "tool_result" && evt.content
      ? stripSubagentReportEnvelope(evt.content)
      : null;

  const stepsUsedRaw =
    typeof evt.steps_used === "number" && Number.isFinite(evt.steps_used)
      ? Math.max(0, Math.floor(evt.steps_used))
      : (stripped?.stepsUsed ?? existing?.stepsUsed ?? 0);
  const stepsUsed = existing
    ? Math.max(existing.stepsUsed, stepsUsedRaw)
    : stepsUsedRaw;

  const maxSteps =
    (typeof evt.max_steps === "number" && evt.max_steps > 0
      ? Math.floor(evt.max_steps)
      : stripped?.maxSteps || existing?.maxSteps || assistantArgs?.maxSteps) || 6;

  const execCountRaw =
    typeof evt.exec_count === "number" && Number.isFinite(evt.exec_count)
      ? Math.max(0, Math.floor(evt.exec_count))
      : (existing?.execCount ?? 0);
  const execCount = existing
    ? Math.max(existing.execCount, execCountRaw)
    : execCountRaw;

  const durationMsRaw =
    typeof evt.duration_ms === "number" && Number.isFinite(evt.duration_ms)
      ? Math.max(0, Math.floor(evt.duration_ms))
      : (existing?.durationMs ?? 0);
  const durationMs = existing
    ? Math.max(existing.durationMs, durationMsRaw)
    : durationMsRaw;

  const latestNodeId =
    (evt.latest_node_id || "").trim() || existing?.latestNodeId;
  const nodeIds = (() => {
    const base =
      existing && existing.nodeIds.length > 0
        ? existing.nodeIds
        : (assistantArgs?.nodeIds ?? []);
    if (latestNodeId && !base.includes(latestNodeId)) {
      return [...base, latestNodeId];
    }
    return base;
  })();

  const errorMsg = (evt.error || "").trim() || existing?.error;
  const summaryMarkdown =
    stripped?.summaryMarkdown || existing?.summaryMarkdown || "";
  const summaryPreview =
    (evt.summary_preview || "").trim() || existing?.summaryPreview;

  return {
    toolName: SPAWN_READONLY_SUBAGENT_TOOL_NAME,
    toolCallId,
    triageId: triageId || stripped?.triageId || "",
    status: incomingStatus,
    objective: existing?.objective || assistantArgs?.objective || "",
    nodeIds,
    skillSlugs:
      existing && existing.skillSlugs.length > 0
        ? existing.skillSlugs
        : (assistantArgs?.skillSlugs ?? []),
    stepsUsed,
    maxSteps,
    execCount,
    evidenceExecIds: existing?.evidenceExecIds ?? [],
    summaryMarkdown,
    summaryPreview,
    suggestedActions: existing?.suggestedActions ?? [],
    tokenUsage: existing?.tokenUsage ?? null,
    durationMs,
    latestNodeId,
    latestCommand:
      (evt.latest_command || "").trim() || existing?.latestCommand,
    error: errorMsg,
    note:
      incomingStatus === "failed" && errorMsg
        ? resolveFriendlySubagentErrorNote(errorMsg, existing?.note)
        : existing?.note,
  };
}

/**
 * Merges live `sseStore` progress onto a `SubagentRunCardModel` without allowing
 * terminal-state regression or step/exec counter downgrade.
 */
export function mergeLiveProgressIntoSubagentModel(
  model: SubagentRunCardModel,
  live?: RealtimeSubagentProgress | null
): SubagentRunCardModel {
  if (!live) return model;
  if (
    isTerminalSubagentCardStatus(model.status) &&
    !isTerminalSubagentCardStatus(live.status)
  ) {
    return model;
  }
  const mergedNodeIds =
    live.latestNodeId && !model.nodeIds.includes(live.latestNodeId)
      ? [...model.nodeIds, live.latestNodeId]
      : model.nodeIds;
  return {
    ...model,
    triageId: model.triageId || live.triageId,
    status: isTerminalSubagentCardStatus(model.status)
      ? model.status
      : live.status,
    stepsUsed: Math.max(model.stepsUsed, live.stepsUsed),
    maxSteps: Math.max(model.maxSteps, live.maxSteps),
    execCount: Math.max(model.execCount, live.execCount),
    durationMs: Math.max(model.durationMs, live.durationMs),
    nodeIds: mergedNodeIds,
    latestNodeId: live.latestNodeId || model.latestNodeId,
    latestCommand: live.latestCommand || model.latestCommand,
    summaryPreview: live.summaryPreview || model.summaryPreview,
  };
}

export function buildSubagentCardTaskId(
  toolCallId?: string,
  triageId?: string,
  fallbackId?: string
): string {
  const key = (toolCallId || triageId || fallbackId || "").trim();
  return key ? `subagent-${key}` : `subagent-${Date.now()}`;
}

export function mapSubagentStatusToToolCardStatus(
  status: SubagentRunStatus
): ToolCardStatus {
  switch (status) {
    case "running":
      return "running";
    case "completed":
    case "partial":
      return "success";
    case "canceled":
      return "canceled";
    case "failed":
    default:
      return "failed";
  }
}

export function subagentModelToToolCard(
  model: SubagentRunCardModel,
  meta: {
    sessionId: string;
    messageId?: string | null;
    groupKey?: string;
    createdAt: string;
    startedAtMs?: number;
    fallbackId?: string;
  }
): ToolCardItem {
  const taskId = buildSubagentCardTaskId(
    model.toolCallId,
    model.triageId,
    meta.fallbackId
  );
  const groupKey = meta.groupKey || meta.messageId || taskId;
  return {
    id: taskId,
    taskId,
    toolCallId: model.toolCallId || undefined,
    toolName: SPAWN_READONLY_SUBAGENT_TOOL_NAME,
    subagentRun: model,
    sessionId: meta.sessionId,
    messageId: meta.messageId ?? null,
    groupKey,
    nodeId: model.nodeIds[0] || "",
    originalCommand: model.objective,
    finalCommand: model.objective,
    riskLevel: "L1",
    triggerType: "l1_auto",
    status: mapSubagentStatusToToolCardStatus(model.status),
    exitCode: null,
    outputText: model.summaryMarkdown || "",
    truncated: false,
    durationMs: model.durationMs,
    startedAtMs:
      model.status === "running"
        ? (meta.startedAtMs ?? Date.now() - Math.max(0, model.durationMs))
        : undefined,
    createdAt: meta.createdAt,
    isPendingApproval: false,
  };
}

interface AssistantToolCallEntry {
  id?: string;
  function?: {
    name?: string;
    arguments?: string;
  };
}

/**
 * Extracts all `spawn_readonly_subagent` tool cards from persisted session messages
 * and attaches each card to its originating assistant turn.
 *
 * Strictly rejects spoofed `execute_command` rows whose stdout begins with `<subagent_report`.
 */
export function extractSubagentToolCardsFromMessages(
  messages: readonly Pick<
    MessageDTO,
    "id" | "session_id" | "role" | "content" | "tool_calls_json" | "created_at"
  >[],
  sessionId: string
): ToolCardItem[] {
  const assistantByToolCallId = new Map<string, string>();
  const argsByToolCallId = new Map<string, ParsedAssistantSubagentCallArgs>();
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
              const id = typeof item?.id === "string" ? item.id.trim() : "";
              if (!id) continue;
              assistantByToolCallId.set(id, msg.id);
              if (item.function?.name === SPAWN_READONLY_SUBAGENT_TOOL_NAME) {
                const parsedArgs = tryParseJSONObject<{
                  node_ids?: unknown;
                  objective?: string;
                  skill_slugs?: unknown;
                  max_steps?: number;
                }>(item.function.arguments);
                if (parsedArgs) {
                  argsByToolCallId.set(id, {
                    nodeIds: normalizeStringArray(parsedArgs.node_ids),
                    objective: (parsedArgs.objective || "").trim(),
                    skillSlugs: normalizeStringArray(parsedArgs.skill_slugs),
                    maxSteps:
                      typeof parsedArgs.max_steps === "number" &&
                      parsedArgs.max_steps > 0
                        ? Math.floor(parsedArgs.max_steps)
                        : 6,
                  });
                }
              }
            }
          }
        } catch {
          // Ignore malformed tool_calls_json arrays.
        }
      }
      continue;
    }

    if (msg.role !== "tool") {
      continue;
    }

    const meta = tryParseJSONObject<ParsedSubagentToolMessageMeta>(
      msg.tool_calls_json
    );
    const toolCallId = (meta?.tool_call_id || "").trim();
    const model = normalizeSubagentToolHistoryMessage(
      msg,
      toolCallId ? argsByToolCallId.get(toolCallId) : undefined
    );
    if (!model) {
      continue;
    }

    const parentAssistantId =
      (model.toolCallId && assistantByToolCallId.get(model.toolCallId)) ||
      lastAssistantMsgId ||
      null;

    cards.push(
      subagentModelToToolCard(model, {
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

export function isSubagentRunCard(
  card: Pick<ToolCardItem, "toolName" | "subagentRun"> | null | undefined
): boolean {
  if (!card) return false;
  return (
    card.toolName === SPAWN_READONLY_SUBAGENT_TOOL_NAME ||
    Boolean(card.subagentRun)
  );
}

/**
 * Resolves the exact taskId accepted by `POST /api/v1/sessions/{id}/tasks/{taskId}/cancel`
 * for canceling an in-flight subagent (backend accepts either `triage_id` or `tool_call_id`).
 */
export function getSubagentCancelTargetId(
  card: Pick<ToolCardItem, "toolCallId" | "subagentRun">
): string {
  const triageId = card.subagentRun?.triageId?.trim();
  if (triageId) return triageId;
  const toolCallId =
    card.subagentRun?.toolCallId?.trim() || card.toolCallId?.trim() || "";
  return toolCallId;
}

export interface SubagentStatusBadgeMeta {
  status: SubagentRunStatus;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
  pulse: boolean;
}

export function getSubagentStatusMeta(
  status: SubagentRunStatus
): SubagentStatusBadgeMeta {
  switch (status) {
    case "running":
      return {
        status: "running",
        label: "排障取证中",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
        pulse: true,
      };
    case "completed":
      return {
        status: "completed",
        label: "取证完成",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
        pulse: false,
      };
    case "partial":
      return {
        status: "partial",
        label: "部分完成",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
        pulse: false,
      };
    case "canceled":
      return {
        status: "canceled",
        label: "已中止",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
        pulse: false,
      };
    case "failed":
    default:
      return {
        status: "failed",
        label: "执行失败",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
        pulse: false,
      };
  }
}

export function formatSubagentTokenTotal(
  usage?: TriageTokenUsage | null
): string | null {
  if (!usage) return null;
  const total =
    Math.max(0, usage.prompt_tokens || 0) +
    Math.max(0, usage.completion_tokens || 0);
  if (total <= 0) return null;
  if (total >= 1000) {
    return `${(total / 1000).toFixed(1)}k`;
  }
  return String(total);
}

/**
 * Extracts verified `TriageHandoffContextMeta` from a session message.
 *
 * ANTI-SPOOFING REDLINE:
 * Strictly requires `role === "system"` AND structured metadata with
 * `kind === "triage_handoff"` and non-empty `triage_id`. Plain text prefixes
 * inside `content` or non-system messages are NEVER classified as handoff cards.
 */
export function extractHandoffMetaFromMessage(
  msg: Pick<MessageDTO, "role" | "handoff" | "tool_calls_json"> | null | undefined
): TriageHandoffContextMeta | null {
  if (!msg || msg.role !== "system") {
    return null;
  }

  const candidate =
    msg.handoff && typeof msg.handoff === "object"
      ? msg.handoff
      : tryParseJSONObject<TriageHandoffContextMeta>(msg.tool_calls_json);

  if (!candidate || candidate.kind !== TRIAGE_HANDOFF_META_KIND) {
    return null;
  }

  const triageId =
    typeof candidate.triage_id === "string" ? candidate.triage_id.trim() : "";
  if (!triageId) {
    return null;
  }

  return {
    kind: TRIAGE_HANDOFF_META_KIND,
    triage_id: triageId,
    origin_kind: candidate.origin_kind || "external_mcp_triage",
    actor_label:
      typeof candidate.actor_label === "string"
        ? candidate.actor_label.trim() || undefined
        : undefined,
    status: normalizeSubagentCardStatus(candidate.status, "completed"),
    objective:
      typeof candidate.objective === "string" ? candidate.objective.trim() : "",
    node_ids: normalizeStringArray(candidate.node_ids),
    bound_node_ids: normalizeStringArray(candidate.bound_node_ids),
    missing_node_ids: normalizeStringArray(candidate.missing_node_ids),
    summary_markdown:
      typeof candidate.summary_markdown === "string"
        ? candidate.summary_markdown
        : "",
    evidence_exec_ids: normalizeStringArray(candidate.evidence_exec_ids),
    suggested_actions: normalizeSuggestedActions(candidate.suggested_actions),
    steps_used:
      typeof candidate.steps_used === "number" && Number.isFinite(candidate.steps_used)
        ? Math.max(0, Math.floor(candidate.steps_used))
        : 0,
    max_steps:
      typeof candidate.max_steps === "number" && Number.isFinite(candidate.max_steps)
        ? Math.max(0, Math.floor(candidate.max_steps))
        : 0,
    duration_ms:
      typeof candidate.duration_ms === "number" &&
      Number.isFinite(candidate.duration_ms)
        ? Math.max(0, Math.floor(candidate.duration_ms))
        : 0,
  };
}
