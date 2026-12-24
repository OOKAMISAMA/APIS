import type { MessageAttachment, TriageHandoffContextMeta } from "@/lib/api";

export const STREAMING_DRAFT_ID = "streaming-draft";

export interface TimelineSourceMessage {
  id: string;
  role: "user" | "assistant" | "tool" | "system";
  content: string;
  reasoningContent?: string;
  reasoning_content?: string;
  attachments?: MessageAttachment[];
  handoff?: TriageHandoffContextMeta | null;
  tool_calls_json?: string;
  created_at: string;
  isError?: boolean;
  errorMessage?: string;
}

export interface TimelineToolCardLike {
  id: string;
  groupKey?: string;
  messageId?: string | null;
  createdAt: string;
}

export interface TimelineMessageOutput {
  kind: "message";
  id: string;
  role: "user" | "assistant" | "system";
  content: string;
  reasoningContent?: string;
  attachments?: MessageAttachment[];
  handoff?: TriageHandoffContextMeta | null;
  toolCallsJson?: string;
  createdAt: string;
  isStreaming?: boolean;
  isError?: boolean;
  errorMessage?: string;
}

export interface TimelineToolGroupOutput<TCard extends TimelineToolCardLike> {
  kind: "tool_group";
  id: string;
  groupKey: string;
  createdAt: string;
  cards: TCard[];
}

export type AssembledTimelineItem<TCard extends TimelineToolCardLike> =
  | TimelineMessageOutput
  | TimelineToolGroupOutput<TCard>;

export interface StreamingDraftInput {
  content: string;
  reasoning: string;
  createdAt: string;
}

export type ReasoningExpandedMap = Record<string, boolean>;

/**
 * Resolves human-readable reasoning text from either camelCase (`reasoningContent`)
 * or API snake_case (`reasoning_content`) fields, returning `undefined` when blank.
 */
export function resolveMessageReasoningContent(msg: {
  reasoningContent?: string | null;
  reasoning_content?: string | null;
}): string | undefined {
  const raw =
    typeof msg.reasoningContent === "string"
      ? msg.reasoningContent
      : typeof msg.reasoning_content === "string"
        ? msg.reasoning_content
        : "";
  return raw.trim().length > 0 ? raw : undefined;
}

/**
 * Toggles the manual expanded/collapsed state for a single message's reasoning panel.
 */
export function toggleReasoningExpanded(
  state: ReasoningExpandedMap,
  messageId: string
): ReasoningExpandedMap {
  return {
    ...state,
    [messageId]: !state[messageId],
  };
}

/**
 * Transfers any explicit user expand/collapse choice made during streaming onto
 * the finalized persisted message ID and clears the draft key for subsequent turns.
 */
export function promoteStreamingReasoningExpanded(
  state: ReasoningExpandedMap,
  finalizedMessageId: string,
  draftId: string = STREAMING_DRAFT_ID
): ReasoningExpandedMap {
  if (!(draftId in state)) {
    return state;
  }
  const draftExpanded = Boolean(state[draftId]);
  const next: ReasoningExpandedMap = { ...state };
  delete next[draftId];
  if (finalizedMessageId) {
    next[finalizedMessageId] = draftExpanded;
  }
  return next;
}

/**
 * Clears any transient expanded state attached to the active streaming draft.
 */
export function clearStreamingReasoningExpanded(
  state: ReasoningExpandedMap,
  draftId: string = STREAMING_DRAFT_ID
): ReasoningExpandedMap {
  if (!(draftId in state)) {
    return state;
  }
  const next: ReasoningExpandedMap = { ...state };
  delete next[draftId];
  return next;
}

/**
 * Determines whether a non-streaming historical message should render a chat bubble.
 * - `tool` messages are represented by tool cards, never chat bubbles.
 * - Non-streaming `assistant` messages with both empty content and empty reasoning
 *   (e.g. tool-call-only historical turns without thinking) are filtered out to prevent blank bubbles.
 * - Assistant messages with non-empty reasoningContent and empty content (e.g. thinking before
 *   tool calls) are preserved so users can inspect the reasoning process.
 */
export function shouldRenderHistoryMessage(msg: {
  role: string;
  content?: string | null;
  reasoningContent?: string | null;
  reasoning_content?: string | null;
  isError?: boolean;
}): boolean {
  if (msg.role === "tool") {
    return false;
  }
  if (msg.role === "assistant" && !msg.isError) {
    const hasContent =
      typeof msg.content === "string" && msg.content.trim().length > 0;
    const hasReasoning = Boolean(resolveMessageReasoningContent(msg));
    return hasContent || hasReasoning;
  }
  return true;
}

/**
 * Assembles the chronological workbench timeline from messages, tool cards,
 * and optional active streaming draft. Preserves tool-card attachment order even
 * when a parent tool-call-only assistant message has empty text and is hidden.
 */
export function assembleWorkbenchTimeline<TCard extends TimelineToolCardLike>(
  messages: TimelineSourceMessage[],
  toolCards: TCard[],
  streamingDraft: StreamingDraftInput | null
): AssembledTimelineItem<TCard>[] {
  const items: AssembledTimelineItem<TCard>[] = [];

  const groupOrder: string[] = [];
  const cardsByGroup = new Map<string, TCard[]>();
  for (const card of toolCards) {
    const key = card.groupKey || card.messageId || `card-${card.id}`;
    if (!cardsByGroup.has(key)) {
      cardsByGroup.set(key, []);
      groupOrder.push(key);
    }
    cardsByGroup.get(key)!.push(card);
  }

  const attachedGroups = new Set<string>();

  for (const msg of messages) {
    const reasoningContent = resolveMessageReasoningContent(msg);
    if (shouldRenderHistoryMessage(msg) && msg.role !== "tool") {
      items.push({
        kind: "message",
        id: msg.id,
        role: msg.role,
        content: msg.content,
        reasoningContent,
        attachments: msg.attachments,
        handoff: msg.handoff ?? null,
        toolCallsJson: msg.tool_calls_json,
        createdAt: msg.created_at,
        isError: msg.isError,
        errorMessage: msg.errorMessage,
      });
    }

    const attached = cardsByGroup.get(msg.id);
    if (attached && attached.length > 0) {
      attachedGroups.add(msg.id);
      items.push({
        kind: "tool_group",
        id: `group-${msg.id}`,
        groupKey: msg.id,
        createdAt: attached[0].createdAt,
        cards: attached,
      });
    }
  }

  for (const key of groupOrder) {
    if (attachedGroups.has(key)) continue;
    const groupCards = cardsByGroup.get(key);
    if (!groupCards || groupCards.length === 0) continue;
    items.push({
      kind: "tool_group",
      id: `group-${key}`,
      groupKey: key,
      createdAt: groupCards[0].createdAt,
      cards: groupCards,
    });
  }

  if (
    streamingDraft &&
    (streamingDraft.content.length > 0 ||
      streamingDraft.reasoning.trim().length > 0)
  ) {
    items.push({
      kind: "message",
      id: STREAMING_DRAFT_ID,
      role: "assistant",
      content: streamingDraft.content,
      reasoningContent: streamingDraft.reasoning.trim()
        ? streamingDraft.reasoning
        : undefined,
      createdAt: streamingDraft.createdAt,
      isStreaming: true,
    });
  }

  return items;
}

export interface MergeableWorkbenchMessage {
  id: string;
  session_id?: string;
  seq?: number;
  created_at: string;
  isOptimistic?: boolean;
}

function isOptimisticMessage(msg: MergeableWorkbenchMessage): boolean {
  return msg.isOptimistic === true || msg.id.startsWith("msg-user-");
}

/**
 * Merges a freshly loaded session detail message list with in-memory messages
 * so concurrent SSE messages that arrived during the in-flight GET request AND
 * unconfirmed optimistic user messages are preserved rather than clobbered (R-10).
 * Ordering respects backend `seq` when present and falls back to `created_at` + stable order.
 */
export function mergeLoadedMessages<T extends MergeableWorkbenchMessage>(
  prev: T[],
  loaded: T[],
  sessionId: string,
  options: {
    requestStartedAtMs: number;
    sseArrivalTimeByMessageId: Map<string, number>;
  }
): T[] {
  const byId = new Map<string, T>();
  const ordered: T[] = [];

  for (const msg of loaded) {
    byId.set(msg.id, msg);
    ordered.push(msg);
  }

  for (const msg of prev) {
    if (msg.session_id && msg.session_id !== sessionId) continue;
    if (byId.has(msg.id)) continue;
    if (isOptimisticMessage(msg)) {
      byId.set(msg.id, msg);
      ordered.push(msg);
      continue;
    }
    const arrivedAt = options.sseArrivalTimeByMessageId.get(msg.id);
    if (arrivedAt !== undefined && arrivedAt >= options.requestStartedAtMs) {
      byId.set(msg.id, msg);
      ordered.push(msg);
    }
  }

  return ordered;
}
