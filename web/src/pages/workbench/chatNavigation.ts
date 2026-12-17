import type { RectLike, SizeLike } from "@/components/ui/portal-position";

export const MIN_TIMELINE_TURNS = 2;
export const MIN_TIMELINE_VIEWPORT_WIDTH_PX = 768;
export const MIN_TIMELINE_CONTAINER_WIDTH_PX = 520;
export const SCROLL_TO_BOTTOM_SHOW_THRESHOLD_PX = 140;
export const SCROLL_AT_BOTTOM_THRESHOLD_PX = 48;
export const SCROLL_SPY_LOCK_MAX_MS = 1100;
export const TURN_JUMP_TOP_OFFSET_PX = 20;
export const TURN_HIGHLIGHT_DURATION_MS = 1250;
export const DEEP_LINK_HIGHLIGHT_DURATION_MS = 1800;
export const TIMELINE_MAX_HEIGHT_RATIO = 0.58;

export interface TurnAttachmentLike {
  filename?: string;
  width?: number;
  height?: number;
}

export interface TimelineLikeMessageItem {
  kind: "message";
  id: string;
  role: "user" | "assistant" | "system";
  content: string;
  attachments?: ReadonlyArray<TurnAttachmentLike>;
  createdAt?: string;
}

export interface TimelineLikeToolGroupItem {
  kind: "tool_group";
  id: string;
  groupKey?: string;
  cards?: ReadonlyArray<{ id: string; taskId?: string }>;
}

export type TimelineLikeItem =
  | TimelineLikeMessageItem
  | TimelineLikeToolGroupItem;

export interface ConversationTurnItem {
  id: string;
  index: number;
  summary: string;
  fullText: string;
  attachmentsCount: number;
  createdAt?: string;
}

export interface ScrollMetrics {
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
}

export interface TurnAnchorPosition {
  id: string;
  top: number;
}

export interface ScrollSpyLock {
  targetTurnId: string;
  lockedUntilMs: number;
}

export interface ScrollFollowState {
  isFollowingBottom: boolean;
  showScrollToBottom: boolean;
  hasUnreadUpdate: boolean;
}

export interface LeftTooltipPosition {
  top: number;
  left: number;
  maxWidth: number;
}

function roundHalfPixel(value: number): number {
  return Math.round(value * 2) / 2;
}

function resolveAttachmentsInfo(
  attachments?: ReadonlyArray<TurnAttachmentLike> | number
): { count: number; first?: TurnAttachmentLike } {
  if (typeof attachments === "number") {
    return { count: Math.max(0, Math.floor(attachments)) };
  }
  if (Array.isArray(attachments) && attachments.length > 0) {
    return { count: attachments.length, first: attachments[0] };
  }
  return { count: 0 };
}

function imageTagForCount(count: number): string {
  if (count <= 0) return "";
  return count === 1 ? "[图片]" : `[图片 ×${count}]`;
}

/**
 * Collapses multiline / irregular whitespace into a crisp single-line summary
 * suitable for the timeline directory list (paired with CSS `truncate`).
 */
export function normalizeTurnSummary(
  content: string,
  attachments?: ReadonlyArray<TurnAttachmentLike> | number
): string {
  const collapsed = content.replace(/\s+/g, " ").trim();
  const { count } = resolveAttachmentsInfo(attachments);
  if (count <= 0) {
    return collapsed.length > 0 ? collapsed : "（空白提问）";
  }
  const tag = imageTagForCount(count);
  return collapsed.length > 0 ? `${tag} ${collapsed}` : tag;
}

/**
 * Normalizes full user prompt text for the left-side hover tooltip:
 * preserves meaningful line breaks while removing excessive blank lines and
 * redundant inline spaces so up to 3 lines show maximum useful context.
 */
export function normalizeTurnTooltipText(
  content: string,
  attachments?: ReadonlyArray<TurnAttachmentLike> | number
): string {
  const normalized = content
    .replace(/\r\n?/g, "\n")
    .split("\n")
    .map((line) => line.replace(/[ \t\f\v]+/g, " ").trim())
    .filter((line) => line.length > 0)
    .join("\n")
    .trim();

  const { count, first } = resolveAttachmentsInfo(attachments);
  if (count <= 0) {
    return normalized.length > 0 ? normalized : "（空白提问）";
  }

  const tag = imageTagForCount(count);
  if (normalized.length > 0) {
    return `${tag} ${normalized}`;
  }

  const firstName = first?.filename?.trim() || "";
  if (count === 1) {
    const hasDims =
      typeof first?.width === "number" &&
      first.width > 0 &&
      typeof first?.height === "number" &&
      first.height > 0;
    const dimsText = hasDims ? `(${first!.width}×${first!.height})` : "";
    if (firstName && dimsText) {
      return `${tag} ${firstName} ${dimsText}`;
    }
    if (firstName) {
      return `${tag} ${firstName}`;
    }
    if (dimsText) {
      return `${tag} ${dimsText}`;
    }
    return tag;
  }

  if (firstName) {
    return `${tag} ${firstName} 等 ${count} 张截图`;
  }
  return `${tag} 共 ${count} 张截图`;
}

/**
 * Extracts chronological user turns from the assembled workbench timeline,
 * strictly excluding assistant replies, system dividers, and tool call groups.
 */
export function extractConversationTurns(
  items: ReadonlyArray<TimelineLikeItem>
): ConversationTurnItem[] {
  const turns: ConversationTurnItem[] = [];
  for (const item of items) {
    if (item.kind !== "message" || item.role !== "user") {
      continue;
    }
    const attachmentsCount = item.attachments?.length ?? 0;
    turns.push({
      id: item.id,
      index: turns.length,
      summary: normalizeTurnSummary(item.content, item.attachments),
      fullText: normalizeTurnTooltipText(item.content, item.attachments),
      attachmentsCount,
      createdAt: item.createdAt,
    });
  }
  return turns;
}

/**
 * Determines whether the right-side conversation timeline should be mounted.
 * Hidden for empty/single-turn sessions (< 2 user turns), mobile viewports,
 * or narrow chat containers where the rail would crowd reading width.
 */
export function shouldShowConversationTimeline(input: {
  turnCount: number;
  containerWidth: number;
  viewportWidth: number;
  minTurns?: number;
  minContainerWidth?: number;
  minViewportWidth?: number;
}): boolean {
  const {
    turnCount,
    containerWidth,
    viewportWidth,
    minTurns = MIN_TIMELINE_TURNS,
    minContainerWidth = MIN_TIMELINE_CONTAINER_WIDTH_PX,
    minViewportWidth = MIN_TIMELINE_VIEWPORT_WIDTH_PX,
  } = input;

  return (
    turnCount >= minTurns &&
    viewportWidth >= minViewportWidth &&
    containerWidth >= minContainerWidth
  );
}

export function createScrollSpyLock(
  targetTurnId: string,
  nowMs: number,
  durationMs: number = SCROLL_SPY_LOCK_MAX_MS
): ScrollSpyLock {
  return {
    targetTurnId,
    lockedUntilMs: nowMs + Math.max(0, durationMs),
  };
}

export function isScrollSpyLocked(
  lock: ScrollSpyLock | null | undefined,
  nowMs: number
): boolean {
  return Boolean(lock && nowMs < lock.lockedUntilMs);
}

/**
 * Computes distance in pixels from the bottom edge of the scroll viewport
 * to the bottom of the scroll content, clamped to >= 0.
 */
export function computeDistanceFromBottom(metrics: ScrollMetrics): number {
  const raw = metrics.scrollHeight - metrics.scrollTop - metrics.clientHeight;
  return Number.isFinite(raw) ? Math.max(0, raw) : 0;
}

/**
 * Returns true if the container actually overflows vertically enough to scroll.
 */
export function isScrollableContent(
  metrics: ScrollMetrics,
  minOverflowPx: number = 8
): boolean {
  return metrics.scrollHeight - metrics.clientHeight > minOverflowPx;
}

/**
 * Computes the clamped `scrollTop` target to align a user turn near the top
 * of the scroll viewport with comfortable top breathing room.
 */
export function computeTurnScrollTargetTop(
  turnTopInContent: number,
  maxScrollTop: number,
  topOffsetPx: number = TURN_JUMP_TOP_OFFSET_PX
): number {
  const clampedMax = Math.max(0, maxScrollTop);
  const desired = Math.max(0, turnTopInContent - topOffsetPx);
  return Math.min(clampedMax, desired);
}

/**
 * Resolves the currently active user turn ID for ScrollSpy based on turn anchor
 * offsets inside the scroll container and current scroll metrics.
 * Honors an active click-navigation lock to prevent intermediate flicker.
 */
export function resolveActiveTurnId(
  turns: ReadonlyArray<TurnAnchorPosition>,
  metrics: ScrollMetrics,
  options?: {
    anchorOffsetPx?: number;
    bottomThresholdPx?: number;
    lock?: ScrollSpyLock | null;
    nowMs?: number;
  }
): string | null {
  if (turns.length === 0) {
    return null;
  }

  const nowMs = options?.nowMs ?? Date.now();
  if (options?.lock && isScrollSpyLocked(options.lock, nowMs)) {
    const lockedStillExists = turns.some(
      (t) => t.id === options.lock?.targetTurnId
    );
    if (lockedStillExists) {
      return options.lock.targetTurnId;
    }
  }

  if (turns.length === 1) {
    return turns[0].id;
  }

  if (metrics.scrollTop <= 4) {
    return turns[0].id;
  }

  const bottomThresholdPx = options?.bottomThresholdPx ?? 12;
  const distanceFromBottom = computeDistanceFromBottom(metrics);
  const lastTurn = turns[turns.length - 1];

  // When scrolled to the very bottom, activate the last turn if it is visible
  // in the viewport (handles short final turns that cannot reach the top anchor).
  if (
    distanceFromBottom <= bottomThresholdPx &&
    lastTurn.top < metrics.scrollTop + metrics.clientHeight
  ) {
    return lastTurn.id;
  }

  const anchorOffsetPx =
    options?.anchorOffsetPx ??
    Math.max(36, Math.min(88, Math.round(metrics.clientHeight * 0.14)));
  const anchorY = metrics.scrollTop + anchorOffsetPx;

  let activeId = turns[0].id;
  for (const turn of turns) {
    if (turn.top <= anchorY) {
      activeId = turn.id;
    } else {
      break;
    }
  }

  return activeId;
}

/**
 * Computes the scrollTop needed inside the expanded timeline card's own
 * scrollable list to bring the active item into view without scrolling outer containers.
 */
export function computeNestedScrollIntoViewTop(input: {
  itemTop: number;
  itemHeight: number;
  listScrollTop: number;
  listClientHeight: number;
  paddingPx?: number;
}): number {
  const {
    itemTop,
    itemHeight,
    listScrollTop,
    listClientHeight,
    paddingPx = 12,
  } = input;

  if (listClientHeight <= 0) {
    return Math.max(0, listScrollTop);
  }

  const visibleTop = listScrollTop + paddingPx;
  const visibleBottom = listScrollTop + listClientHeight - paddingPx;
  const itemBottom = itemTop + itemHeight;

  if (itemTop >= visibleTop && itemBottom <= visibleBottom) {
    return listScrollTop;
  }

  // Center the item comfortably inside the nested list viewport
  const centered = itemTop - (listClientHeight - itemHeight) / 2;
  return Math.max(0, Math.round(centered));
}

/**
 * Computes viewport-clamped `position: fixed` coordinates for the full-text
 * tooltip bubble rendered to the LEFT of the expanded conversation timeline card.
 */
export function computeLeftTooltipPosition(input: {
  rowRect: RectLike;
  cardRect: RectLike;
  tooltipSize: SizeLike;
  viewport: SizeLike;
  gapPx?: number;
  viewportPaddingPx?: number;
  preferredMaxWidthPx?: number;
}): LeftTooltipPosition {
  const {
    rowRect,
    cardRect,
    tooltipSize,
    viewport,
    gapPx = 10,
    viewportPaddingPx = 12,
    preferredMaxWidthPx = 340,
  } = input;

  const vw = Math.max(0, viewport.width);
  const vh = Math.max(0, viewport.height);
  const availableLeft = Math.max(0, cardRect.left - gapPx - viewportPaddingPx);
  const maxWidth = Math.min(preferredMaxWidthPx, availableLeft);
  const effectiveWidth =
    maxWidth > 0 ? Math.min(tooltipSize.width, maxWidth) : tooltipSize.width;
  const effectiveHeight = tooltipSize.height;

  const rawLeft = cardRect.left - gapPx - effectiveWidth;
  const maxLeft = Math.max(
    viewportPaddingPx,
    vw - viewportPaddingPx - effectiveWidth
  );
  const clampedLeft = Math.min(Math.max(rawLeft, viewportPaddingPx), maxLeft);

  const rawTop = rowRect.top + (rowRect.height - effectiveHeight) / 2;
  const maxTop = Math.max(
    viewportPaddingPx,
    vh - viewportPaddingPx - effectiveHeight
  );
  const clampedTop = Math.min(Math.max(rawTop, viewportPaddingPx), maxTop);

  return {
    top: roundHalfPixel(clampedTop),
    left: roundHalfPixel(clampedLeft),
    maxWidth: roundHalfPixel(Math.max(0, maxWidth)),
  };
}

export function createInitialScrollFollowState(): ScrollFollowState {
  return {
    isFollowingBottom: true,
    showScrollToBottom: false,
    hasUnreadUpdate: false,
  };
}

/**
 * Pure transition for scroll-to-bottom button visibility and auto-follow state
 * on scroll events.
 */
export function reduceScrollFollowOnScroll(
  prev: ScrollFollowState,
  metrics: ScrollMetrics,
  options?: {
    isProgrammaticScroll?: boolean;
    userScrolledUp?: boolean;
    isStreamingActive?: boolean;
    showThresholdPx?: number;
    attachThresholdPx?: number;
  }
): ScrollFollowState {
  const showThresholdPx =
    options?.showThresholdPx ?? SCROLL_TO_BOTTOM_SHOW_THRESHOLD_PX;
  const attachThresholdPx =
    options?.attachThresholdPx ?? SCROLL_AT_BOTTOM_THRESHOLD_PX;
  const isProgrammaticScroll = Boolean(options?.isProgrammaticScroll);
  const userScrolledUp = Boolean(options?.userScrolledUp);
  const isStreamingActive = Boolean(options?.isStreamingActive);

  if (!isScrollableContent(metrics)) {
    return createInitialScrollFollowState();
  }

  const distance = computeDistanceFromBottom(metrics);

  if (distance <= attachThresholdPx && !userScrolledUp) {
    return {
      isFollowingBottom: true,
      showScrollToBottom: false,
      hasUnreadUpdate: false,
    };
  }

  if (isProgrammaticScroll) {
    if (prev.isFollowingBottom) {
      return {
        isFollowingBottom: true,
        showScrollToBottom: false,
        hasUnreadUpdate: false,
      };
    }
    return {
      isFollowingBottom: false,
      showScrollToBottom:
        distance > showThresholdPx ||
        (isStreamingActive && distance > attachThresholdPx),
      hasUnreadUpdate: prev.hasUnreadUpdate,
    };
  }

  if (userScrolledUp) {
    if (distance <= 4) {
      return {
        isFollowingBottom: true,
        showScrollToBottom: false,
        hasUnreadUpdate: false,
      };
    }
    return {
      isFollowingBottom: false,
      showScrollToBottom:
        distance > showThresholdPx || (isStreamingActive && distance > 8),
      hasUnreadUpdate: prev.hasUnreadUpdate,
    };
  }

  // Non-upward scroll (e.g. content grew taller while following bottom, or
  // user scrolled partially downward while still detached).
  if (prev.isFollowingBottom) {
    return {
      isFollowingBottom: true,
      showScrollToBottom: false,
      hasUnreadUpdate: false,
    };
  }

  return {
    isFollowingBottom: false,
    showScrollToBottom:
      distance > showThresholdPx ||
      (isStreamingActive && distance > attachThresholdPx),
    hasUnreadUpdate: prev.hasUnreadUpdate,
  };
}

/**
 * Pure transition when chat content grows or streaming updates arrive.
 * Auto-scrolls only when user is actively in follow-bottom mode; otherwise
 * preserves scroll position and surfaces unread indicator on the button.
 */
export function reduceScrollFollowOnContentGrowth(
  prev: ScrollFollowState,
  metrics: ScrollMetrics,
  options: {
    isStreamingActive: boolean;
    hasNewContent: boolean;
    showThresholdPx?: number;
    attachThresholdPx?: number;
  }
): {
  nextState: ScrollFollowState;
  shouldAutoScroll: boolean;
} {
  const showThresholdPx =
    options.showThresholdPx ?? SCROLL_TO_BOTTOM_SHOW_THRESHOLD_PX;
  const attachThresholdPx =
    options.attachThresholdPx ?? SCROLL_AT_BOTTOM_THRESHOLD_PX;

  if (!isScrollableContent(metrics)) {
    return {
      nextState: createInitialScrollFollowState(),
      shouldAutoScroll: false,
    };
  }

  if (prev.isFollowingBottom) {
    return {
      nextState: {
        isFollowingBottom: true,
        showScrollToBottom: false,
        hasUnreadUpdate: false,
      },
      shouldAutoScroll: true,
    };
  }

  const distance = computeDistanceFromBottom(metrics);
  const unread =
    prev.hasUnreadUpdate || (options.hasNewContent && options.isStreamingActive);
  const showButton =
    distance > showThresholdPx ||
    ((options.isStreamingActive || unread) && distance > attachThresholdPx);

  return {
    nextState: {
      isFollowingBottom: false,
      showScrollToBottom: showButton,
      hasUnreadUpdate: unread,
    },
    shouldAutoScroll: false,
  };
}

export function reduceScrollFollowOnJumpToBottom(): ScrollFollowState {
  return {
    isFollowingBottom: true,
    showScrollToBottom: false,
    hasUnreadUpdate: false,
  };
}

/**
 * Pure transition when user clicks a timeline item to jump to a specific turn.
 */
export function reduceScrollFollowOnTurnJump(
  metrics: ScrollMetrics,
  targetScrollTop: number,
  options?: {
    isStreamingActive?: boolean;
    showThresholdPx?: number;
    attachThresholdPx?: number;
  }
): ScrollFollowState {
  const showThresholdPx =
    options?.showThresholdPx ?? SCROLL_TO_BOTTOM_SHOW_THRESHOLD_PX;
  const attachThresholdPx =
    options?.attachThresholdPx ?? SCROLL_AT_BOTTOM_THRESHOLD_PX;
  const isStreamingActive = Boolean(options?.isStreamingActive);

  if (!isScrollableContent(metrics)) {
    return createInitialScrollFollowState();
  }

  const targetDistance = computeDistanceFromBottom({
    ...metrics,
    scrollTop: targetScrollTop,
  });

  if (targetDistance <= attachThresholdPx) {
    return createInitialScrollFollowState();
  }

  return {
    isFollowingBottom: false,
    showScrollToBottom:
      targetDistance > showThresholdPx ||
      (isStreamingActive && targetDistance > attachThresholdPx),
    hasUnreadUpdate: false,
  };
}

export type ResolvedTimelineDeepLink =
  | {
      found: true;
      domKind: "message" | "execution";
      targetId: string;
      needsGroupExpand: boolean;
      enclosingTurnId: string | null;
    }
  | {
      found: false;
    };

/**
 * Resolves a deep-link message or execution target against the assembled workbench
 * timeline, computing whether a compact ToolCallGroup (>= 4 cards) must be expanded
 * and locating the enclosing user turn for ConversationTimeline ScrollSpy sync.
 * If a message ID belongs to a hidden tool-call-only assistant message whose
 * ToolCallGroup is rendered under the same groupKey, falls back to its first card.
 */
export function resolveTimelineDeepLinkTarget(
  items: ReadonlyArray<TimelineLikeItem>,
  target:
    | { kind: "message"; messageId: string }
    | { kind: "execution"; executionId: string }
): ResolvedTimelineDeepLink {
  let lastUserTurnId: string | null = null;

  if (target.kind === "message") {
    let fallbackGroupCard: {
      cardId: string;
      needsExpand: boolean;
      enclosingTurnId: string | null;
    } | null = null;

    for (const item of items) {
      if (item.kind === "message") {
        if (item.role === "user") {
          lastUserTurnId = item.id;
        }
        if (item.id === target.messageId) {
          return {
            found: true,
            domKind: "message",
            targetId: item.id,
            needsGroupExpand: false,
            enclosingTurnId: item.role === "user" ? item.id : lastUserTurnId,
          };
        }
      } else if (
        item.kind === "tool_group" &&
        !fallbackGroupCard &&
        item.groupKey === target.messageId &&
        item.cards &&
        item.cards.length > 0
      ) {
        const first = item.cards[0];
        fallbackGroupCard = {
          cardId: first.taskId || first.id,
          needsExpand: item.cards.length >= 4,
          enclosingTurnId: lastUserTurnId,
        };
      }
    }

    if (fallbackGroupCard) {
      return {
        found: true,
        domKind: "execution",
        targetId: fallbackGroupCard.cardId,
        needsGroupExpand: fallbackGroupCard.needsExpand,
        enclosingTurnId: fallbackGroupCard.enclosingTurnId,
      };
    }
    return { found: false };
  }

  for (const item of items) {
    if (item.kind === "message") {
      if (item.role === "user") {
        lastUserTurnId = item.id;
      }
      continue;
    }
    if (item.kind === "tool_group" && item.cards) {
      const matched = item.cards.find(
        (c) => c.taskId === target.executionId || c.id === target.executionId
      );
      if (matched) {
        return {
          found: true,
          domKind: "execution",
          targetId: matched.taskId || matched.id,
          needsGroupExpand: item.cards.length >= 4,
          enclosingTurnId: lastUserTurnId,
        };
      }
    }
  }

  return { found: false };
}
