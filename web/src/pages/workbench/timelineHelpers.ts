export interface TimelineSourceMessage {
  id: string;
  role: "user" | "assistant" | "tool" | "system";
  content: string;
  reasoningContent?: string;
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

/**
 * Determines whether a non-streaming historical message should render a chat bubble.
 * - `tool` messages are represented by tool cards, never chat bubbles.
 * - Non-streaming `assistant` messages with both empty content and empty reasoning
 *   (e.g. tool-call-only historical turns) are filtered out to prevent blank bubbles.
 */
export function shouldRenderHistoryMessage(msg: {
  role: string;
  content?: string | null;
  reasoningContent?: string | null;
  isError?: boolean;
}): boolean {
  if (msg.role === "tool") {
    return false;
  }
  if (msg.role === "assistant" && !msg.isError) {
    const hasContent = typeof msg.content === "string" && msg.content.trim().length > 0;
    const hasReasoning =
      typeof msg.reasoningContent === "string" && msg.reasoningContent.trim().length > 0;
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
    if (shouldRenderHistoryMessage(msg) && msg.role !== "tool") {
      items.push({
        kind: "message",
        id: msg.id,
        role: msg.role,
        content: msg.content,
        reasoningContent: msg.reasoningContent,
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

  if (streamingDraft && (streamingDraft.content || streamingDraft.reasoning)) {
    items.push({
      kind: "message",
      id: "streaming-draft",
      role: "assistant",
      content: streamingDraft.content,
      reasoningContent: streamingDraft.reasoning,
      createdAt: streamingDraft.createdAt,
      isStreaming: true,
    });
  }

  return items;
}
