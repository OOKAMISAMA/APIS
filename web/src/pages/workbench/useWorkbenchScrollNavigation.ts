import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  computeDistanceFromBottom,
  computeTurnScrollTargetTop,
  createInitialScrollFollowState,
  createScrollSpyLock,
  DEEP_LINK_HIGHLIGHT_DURATION_MS,
  extractConversationTurns,
  isScrollSpyLocked,
  reduceScrollFollowOnContentGrowth,
  reduceScrollFollowOnJumpToBottom,
  reduceScrollFollowOnScroll,
  reduceScrollFollowOnTurnJump,
  resolveActiveTurnId,
  resolveTimelineDeepLinkTarget,
  SCROLL_SPY_LOCK_MAX_MS,
  shouldShowConversationTimeline,
  TIMELINE_MAX_HEIGHT_RATIO,
  TURN_HIGHLIGHT_DURATION_MS,
  TURN_JUMP_TOP_OFFSET_PX,
  type ConversationTurnItem,
  type ScrollFollowState,
  type ScrollMetrics,
  type ScrollSpyLock,
  type TurnAnchorPosition,
} from "@/pages/workbench/chatNavigation";
import type {
  DeepLinkTarget,
  ForceExpandTaskSignal,
  TimelineItem,
} from "@/pages/workbench/types";

interface UseWorkbenchScrollNavigationParams {
  activeSessionId: string | null;
  loadedSessionId: string | null;
  loading: boolean;
  sessionLoading: boolean;
  timeline: TimelineItem[];
  isRunning: boolean;
  pendingDeepLink: DeepLinkTarget | null;
  onDeepLinkSettled: () => void;
  onDeepLinkNotFound: (kind: "message" | "execution") => void;
  onRequestExpandTask: (signal: ForceExpandTaskSignal) => void;
  scrollContainerRef: React.RefObject<HTMLDivElement>;
  contentWrapperRef: React.RefObject<HTMLDivElement>;
  chatViewportRef: React.RefObject<HTMLDivElement>;
}

export interface UseWorkbenchScrollNavigationResult {
  turns: ConversationTurnItem[];
  showTimeline: boolean;
  timelineMaxHeightPx: number;
  activeTurnId: string | null;
  highlightedTurnId: string | null;
  highlightedMessageId: string | null;
  highlightedTaskId: string | null;
  highlightedTaskTone: "primary" | "amber";
  showScrollToBottom: boolean;
  hasUnreadUpdate: boolean;
  handleSelectTurn: (turnId: string) => void;
  handleJumpToTaskCard: (
    taskId: string,
    options?: { tone?: "primary" | "amber" }
  ) => void;
  handleJumpToApprovalAnchor: (
    anchorMessageId: string,
    approvalId: string
  ) => void;
  handleDockHeightChange: (heightPx: number) => void;
  handleJumpToBottom: () => void;
  notifyUserSentMessage: () => void;
}

function readScrollMetrics(el: HTMLElement): ScrollMetrics {
  return {
    scrollTop: el.scrollTop,
    scrollHeight: el.scrollHeight,
    clientHeight: el.clientHeight,
  };
}

function sameScrollFollowState(
  a: ScrollFollowState,
  b: ScrollFollowState
): boolean {
  return (
    a.isFollowingBottom === b.isFollowingBottom &&
    a.showScrollToBottom === b.showScrollToBottom &&
    a.hasUnreadUpdate === b.hasUnreadUpdate
  );
}

function queryTurnAnchorPositions(container: HTMLElement): TurnAnchorPosition[] {
  const cRect = container.getBoundingClientRect();
  const nodes = container.querySelectorAll<HTMLElement>("[data-turn-id]");
  const anchors: TurnAnchorPosition[] = [];
  nodes.forEach((node) => {
    const id = node.getAttribute("data-turn-id");
    if (!id) return;
    const top = node.getBoundingClientRect().top - cRect.top + container.scrollTop;
    anchors.push({ id, top });
  });
  return anchors;
}

function findTurnElement(
  container: HTMLElement,
  turnId: string
): HTMLElement | null {
  const nodes = container.querySelectorAll<HTMLElement>("[data-turn-id]");
  for (let i = 0; i < nodes.length; i += 1) {
    if (nodes[i].getAttribute("data-turn-id") === turnId) {
      return nodes[i];
    }
  }
  return null;
}

function findDeepLinkElement(
  container: HTMLElement,
  domKind: "message" | "execution",
  targetId: string
): HTMLElement | null {
  const attr = domKind === "execution" ? "data-execution-id" : "data-message-id";
  const nodes = container.querySelectorAll<HTMLElement>(`[${attr}]`);
  for (let i = 0; i < nodes.length; i += 1) {
    if (nodes[i].getAttribute(attr) === targetId) {
      return nodes[i];
    }
  }
  if (domKind === "message") {
    return findTurnElement(container, targetId);
  }
  return null;
}

function prefersReducedMotion(): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
    return false;
  }
  return window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

function isInsideScrollableDescendant(
  target: EventTarget | null,
  root: HTMLElement,
  deltaY: number
): boolean {
  let el = target instanceof HTMLElement ? target : null;
  while (el && el !== root) {
    const style = window.getComputedStyle(el);
    const canScrollY =
      (style.overflowY === "auto" || style.overflowY === "scroll") &&
      el.scrollHeight > el.clientHeight + 2;
    if (canScrollY) {
      if (deltaY < 0 && el.scrollTop > 0) {
        return true;
      }
      if (deltaY > 0 && el.scrollTop + el.clientHeight < el.scrollHeight - 1) {
        return true;
      }
    }
    el = el.parentElement;
  }
  return false;
}

export function useWorkbenchScrollNavigation({
  activeSessionId,
  loadedSessionId,
  loading,
  sessionLoading,
  timeline,
  isRunning,
  pendingDeepLink,
  onDeepLinkSettled,
  onDeepLinkNotFound,
  onRequestExpandTask,
  scrollContainerRef,
  contentWrapperRef,
  chatViewportRef,
}: UseWorkbenchScrollNavigationParams): UseWorkbenchScrollNavigationResult {
  const turns = useMemo(() => extractConversationTurns(timeline), [timeline]);
  const hasPendingDeepLink = Boolean(pendingDeepLink);
  const hasPendingDeepLinkRef = useRef(hasPendingDeepLink);
  hasPendingDeepLinkRef.current = hasPendingDeepLink;
  const isStreamingActive = useMemo(
    () =>
      isRunning ||
      timeline.some((item) => item.kind === "message" && Boolean(item.isStreaming)),
    [isRunning, timeline]
  );

  const [viewportBox, setViewportBox] = useState<{
    containerWidth: number;
    containerHeight: number;
    viewportWidth: number;
  }>(() => ({
    containerWidth:
      typeof window !== "undefined" ? Math.max(0, window.innerWidth - 480) : 0,
    containerHeight: typeof window !== "undefined" ? window.innerHeight : 720,
    viewportWidth: typeof window !== "undefined" ? window.innerWidth : 1280,
  }));

  const [activeTurnId, setActiveTurnId] = useState<string | null>(null);
  const [highlightedTurnId, setHighlightedTurnId] = useState<string | null>(
    null
  );
  const [highlightedMessageId, setHighlightedMessageId] = useState<
    string | null
  >(null);
  const [highlightedTaskId, setHighlightedTaskId] = useState<string | null>(
    null
  );
  const [highlightedTaskTone, setHighlightedTaskTone] = useState<
    "primary" | "amber"
  >("amber");
  const [followState, setFollowState] = useState<ScrollFollowState>(() =>
    createInitialScrollFollowState()
  );

  const followStateRef = useRef<ScrollFollowState>(followState);
  const isStreamingActiveRef = useRef<boolean>(isStreamingActive);
  isStreamingActiveRef.current = isStreamingActive;

  const lastScrollTopRef = useRef<number>(0);
  const prevScrollHeightRef = useRef<number>(0);
  const userUpwardIntentRef = useRef<boolean>(false);
  const programmaticScrollUntilRef = useRef<number>(0);
  const jumpToBottomActiveRef = useRef<boolean>(false);

  const scrollSpyLockRef = useRef<ScrollSpyLock | null>(null);
  const scrollSpyLockTimerRef = useRef<ReturnType<typeof setTimeout> | null>(
    null
  );
  const scrollSettleTimerRef = useRef<ReturnType<typeof setTimeout> | null>(
    null
  );
  const highlightTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const highlightRafRef = useRef<number | null>(null);
  const deepLinkRafRef = useRef<number | null>(null);
  const deepLinkDriftTimerRef = useRef<ReturnType<typeof setTimeout> | null>(
    null
  );
  const deepLinkDriftTokenRef = useRef<number>(0);
  const highlightedMessageIdRef = useRef<string | null>(null);
  highlightedMessageIdRef.current = highlightedMessageId;
  const highlightedTaskIdRef = useRef<string | null>(null);
  highlightedTaskIdRef.current = highlightedTaskId;
  const initializedSessionKeyRef = useRef<string | null>(null);
  const onDeepLinkSettledRef = useRef(onDeepLinkSettled);
  onDeepLinkSettledRef.current = onDeepLinkSettled;
  const onDeepLinkNotFoundRef = useRef(onDeepLinkNotFound);
  onDeepLinkNotFoundRef.current = onDeepLinkNotFound;
  const onRequestExpandTaskRef = useRef(onRequestExpandTask);
  onRequestExpandTaskRef.current = onRequestExpandTask;

  const cancelDeepLinkTimers = useCallback(() => {
    deepLinkDriftTokenRef.current += 1;
    if (deepLinkRafRef.current !== null) {
      cancelAnimationFrame(deepLinkRafRef.current);
      deepLinkRafRef.current = null;
    }
    if (deepLinkDriftTimerRef.current) {
      clearTimeout(deepLinkDriftTimerRef.current);
      deepLinkDriftTimerRef.current = null;
    }
  }, []);

  const commitFollowState = useCallback((next: ScrollFollowState) => {
    if (!sameScrollFollowState(followStateRef.current, next)) {
      followStateRef.current = next;
      setFollowState(next);
    }
  }, []);

  const clearScrollSpyLock = useCallback(() => {
    scrollSpyLockRef.current = null;
    if (scrollSpyLockTimerRef.current) {
      clearTimeout(scrollSpyLockTimerRef.current);
      scrollSpyLockTimerRef.current = null;
    }
    if (scrollSettleTimerRef.current) {
      clearTimeout(scrollSettleTimerRef.current);
      scrollSettleTimerRef.current = null;
    }
  }, []);

  const clearHighlight = useCallback(() => {
    if (highlightTimerRef.current) {
      clearTimeout(highlightTimerRef.current);
      highlightTimerRef.current = null;
    }
    if (highlightRafRef.current !== null) {
      cancelAnimationFrame(highlightRafRef.current);
      highlightRafRef.current = null;
    }
    setHighlightedTurnId(null);
    setHighlightedMessageId(null);
    setHighlightedTaskId(null);
  }, []);

  useEffect(() => {
    return () => {
      cancelDeepLinkTimers();
      clearScrollSpyLock();
      clearHighlight();
    };
  }, [cancelDeepLinkTimers, clearHighlight, clearScrollSpyLock]);

  // Measure chat viewport container & window size for responsive timeline visibility and max height
  useEffect(() => {
    const viewportEl = chatViewportRef.current;

    const measure = () => {
      const rect = viewportEl?.getBoundingClientRect();
      const nextWidth = rect ? Math.round(rect.width) : 0;
      const nextHeight = rect ? Math.round(rect.height) : window.innerHeight;
      const nextViewportWidth = window.innerWidth;
      setViewportBox((prev) =>
        prev.containerWidth === nextWidth &&
        prev.containerHeight === nextHeight &&
        prev.viewportWidth === nextViewportWidth
          ? prev
          : {
              containerWidth: nextWidth,
              containerHeight: nextHeight,
              viewportWidth: nextViewportWidth,
            }
      );
    };

    measure();
    const raf = requestAnimationFrame(measure);
    window.addEventListener("resize", measure);

    let observer: ResizeObserver | null = null;
    if (viewportEl && typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(measure);
      observer.observe(viewportEl);
    }

    return () => {
      cancelAnimationFrame(raf);
      window.removeEventListener("resize", measure);
      observer?.disconnect();
    };
  }, [chatViewportRef]);

  const showTimeline = useMemo(
    () =>
      !loading &&
      !sessionLoading &&
      shouldShowConversationTimeline({
        turnCount: turns.length,
        containerWidth: viewportBox.containerWidth,
        viewportWidth: viewportBox.viewportWidth,
      }),
    [loading, sessionLoading, turns.length, viewportBox]
  );

  const timelineMaxHeightPx = useMemo(
    () =>
      Math.max(
        180,
        Math.round(viewportBox.containerHeight * TIMELINE_MAX_HEIGHT_RATIO)
      ),
    [viewportBox.containerHeight]
  );

  const evaluateActiveTurn = useCallback(() => {
    const container = scrollContainerRef.current;
    if (!container) {
      return;
    }
    const anchors = queryTurnAnchorPositions(container);
    const metrics = readScrollMetrics(container);
    const resolved = resolveActiveTurnId(anchors, metrics, {
      lock: scrollSpyLockRef.current,
      nowMs: Date.now(),
    });
    setActiveTurnId((prev) => (prev === resolved ? prev : resolved));
  }, [scrollContainerRef]);

  const scrollInstantToBottom = useCallback(() => {
    const container = scrollContainerRef.current;
    if (!container) return;
    programmaticScrollUntilRef.current = Date.now() + 120;
    container.scrollTop = container.scrollHeight;
    lastScrollTopRef.current = container.scrollTop;
    prevScrollHeightRef.current = container.scrollHeight;
  }, [scrollContainerRef]);

  // Reset navigation & scroll-follow state when switching sessions or finishing session load
  useEffect(() => {
    if (loading || sessionLoading) {
      return undefined;
    }

    const sessionKey = activeSessionId ?? "__empty__";
    if (initializedSessionKeyRef.current === sessionKey) {
      return undefined;
    }
    initializedSessionKeyRef.current = sessionKey;

    clearScrollSpyLock();
    jumpToBottomActiveRef.current = false;
    userUpwardIntentRef.current = false;

    // When a deep-link jump (msg/exec) is pending for this session, suppress
    // auto-scroll-to-bottom and immediately detach follow-bottom so ResizeObserver
    // never yanks the viewport away from the deep-link target.
    if (hasPendingDeepLinkRef.current) {
      commitFollowState({
        isFollowingBottom: false,
        showScrollToBottom: false,
        hasUnreadUpdate: false,
      });
      return undefined;
    }

    clearHighlight();
    commitFollowState(createInitialScrollFollowState());

    const raf = requestAnimationFrame(() => {
      if (hasPendingDeepLinkRef.current) return;
      const container = scrollContainerRef.current;
      if (!container) return;
      if (timeline.length > 0) {
        scrollInstantToBottom();
      } else {
        programmaticScrollUntilRef.current = Date.now() + 120;
        container.scrollTop = 0;
        lastScrollTopRef.current = 0;
        prevScrollHeightRef.current = container.scrollHeight;
      }
      evaluateActiveTurn();
    });

    return () => cancelAnimationFrame(raf);
  }, [
    activeSessionId,
    clearHighlight,
    clearScrollSpyLock,
    commitFollowState,
    evaluateActiveTurn,
    loading,
    scrollContainerRef,
    scrollInstantToBottom,
    sessionLoading,
    timeline.length,
  ]);

  // Reset initialized marker when sessionId changes so next ready render resets cleanly
  useEffect(() => {
    initializedSessionKeyRef.current = null;
    cancelDeepLinkTimers();
    clearScrollSpyLock();
    clearHighlight();
    jumpToBottomActiveRef.current = false;
    userUpwardIntentRef.current = false;
    commitFollowState(
      hasPendingDeepLinkRef.current
        ? {
            isFollowingBottom: false,
            showScrollToBottom: false,
            hasUnreadUpdate: false,
          }
        : createInitialScrollFollowState()
    );
  }, [
    activeSessionId,
    cancelDeepLinkTimers,
    clearHighlight,
    clearScrollSpyLock,
    commitFollowState,
  ]);

  // Main scroll container listeners (ScrollSpy + scroll-to-bottom + manual user intent detection)
  useEffect(() => {
    if (loading || sessionLoading) {
      return undefined;
    }
    const container = scrollContainerRef.current;
    if (!container) {
      return undefined;
    }

    lastScrollTopRef.current = container.scrollTop;
    prevScrollHeightRef.current = container.scrollHeight;

    const releaseLocksOnUserInteraction = () => {
      if (scrollSpyLockRef.current) {
        clearScrollSpyLock();
      }
      if (jumpToBottomActiveRef.current) {
        jumpToBottomActiveRef.current = false;
        programmaticScrollUntilRef.current = 0;
      }
      if (deepLinkRafRef.current !== null || deepLinkDriftTimerRef.current) {
        cancelDeepLinkTimers();
        if (hasPendingDeepLinkRef.current) {
          onDeepLinkSettledRef.current();
        }
      }
    };

    const onWheel = (e: WheelEvent) => {
      if (isInsideScrollableDescendant(e.target, container, e.deltaY)) {
        return;
      }
      releaseLocksOnUserInteraction();
      if (e.deltaY < 0) {
        userUpwardIntentRef.current = true;
        // Immediately detach follow-bottom on upward wheel during streaming so concurrent chunks never yank back
        const metrics = readScrollMetrics(container);
        if (metrics.scrollHeight > metrics.clientHeight + 8) {
          const next = reduceScrollFollowOnScroll(followStateRef.current, {
            ...metrics,
            scrollTop: Math.max(0, metrics.scrollTop - Math.abs(e.deltaY)),
          }, {
            isProgrammaticScroll: false,
            userScrolledUp: true,
            isStreamingActive: isStreamingActiveRef.current,
          });
          commitFollowState(next);
        }
      }
    };

    const onTouchStart = () => {
      releaseLocksOnUserInteraction();
    };

    const onPointerDown = (e: PointerEvent) => {
      // Detect scrollbar thumb interaction on the right edge of scroll container
      const rect = container.getBoundingClientRect();
      if (e.clientX >= rect.right - 20) {
        releaseLocksOnUserInteraction();
      }
    };

    const onScroll = () => {
      const now = Date.now();
      const metrics = readScrollMetrics(container);
      const isProgrammatic =
        jumpToBottomActiveRef.current || now < programmaticScrollUntilRef.current;
      const scrolledUpByDelta = metrics.scrollTop < lastScrollTopRef.current - 2;
      const userScrolledUp =
        !isProgrammatic && (scrolledUpByDelta || userUpwardIntentRef.current);

      lastScrollTopRef.current = metrics.scrollTop;
      userUpwardIntentRef.current = false;

      if (
        jumpToBottomActiveRef.current &&
        computeDistanceFromBottom(metrics) <= 8
      ) {
        jumpToBottomActiveRef.current = false;
        programmaticScrollUntilRef.current = 0;
      }

      const nextFollow = reduceScrollFollowOnScroll(
        followStateRef.current,
        metrics,
        {
          isProgrammaticScroll: isProgrammatic,
          userScrolledUp,
          isStreamingActive: isStreamingActiveRef.current,
        }
      );
      commitFollowState(nextFollow);

      if (isScrollSpyLocked(scrollSpyLockRef.current, now)) {
        // Defer lock release until smooth scroll settles; do not overwrite locked activeTurnId
        if (scrollSettleTimerRef.current) {
          clearTimeout(scrollSettleTimerRef.current);
        }
        scrollSettleTimerRef.current = setTimeout(() => {
          clearScrollSpyLock();
        }, 160);
        return;
      }

      evaluateActiveTurn();
    };

    const onScrollEnd = () => {
      if (jumpToBottomActiveRef.current) {
        jumpToBottomActiveRef.current = false;
        programmaticScrollUntilRef.current = 0;
      }
      if (scrollSpyLockRef.current) {
        clearScrollSpyLock();
      }
    };

    container.addEventListener("wheel", onWheel, { passive: true });
    container.addEventListener("touchstart", onTouchStart, { passive: true });
    container.addEventListener("pointerdown", onPointerDown, { passive: true });
    container.addEventListener("scroll", onScroll, { passive: true });
    container.addEventListener("scrollend", onScrollEnd, { passive: true });

    const raf = requestAnimationFrame(evaluateActiveTurn);

    return () => {
      cancelAnimationFrame(raf);
      container.removeEventListener("wheel", onWheel);
      container.removeEventListener("touchstart", onTouchStart);
      container.removeEventListener("pointerdown", onPointerDown);
      container.removeEventListener("scroll", onScroll);
      container.removeEventListener("scrollend", onScrollEnd);
    };
  }, [
    clearScrollSpyLock,
    commitFollowState,
    evaluateActiveTurn,
    loading,
    scrollContainerRef,
    sessionLoading,
  ]);

  // Content growth & streaming auto-follow via ResizeObserver on ChatStream inner wrapper
  useEffect(() => {
    if (loading || sessionLoading) {
      return undefined;
    }
    const container = scrollContainerRef.current;
    const contentEl = contentWrapperRef.current;
    if (!container || !contentEl) {
      return undefined;
    }

    const handleContentChange = (hasNewContent: boolean) => {
      const metrics = readScrollMetrics(container);
      const grew = metrics.scrollHeight > prevScrollHeightRef.current + 1;
      prevScrollHeightRef.current = metrics.scrollHeight;

      const { nextState, shouldAutoScroll } = reduceScrollFollowOnContentGrowth(
        followStateRef.current,
        metrics,
        {
          isStreamingActive: isStreamingActiveRef.current,
          hasNewContent: hasNewContent || grew,
        }
      );

      commitFollowState(nextState);

      if (shouldAutoScroll) {
        if (jumpToBottomActiveRef.current) {
          if (grew) {
            container.scrollTo({
              top: container.scrollHeight,
              behavior: "smooth",
            });
          }
        } else if (grew || computeDistanceFromBottom(metrics) > 2) {
          scrollInstantToBottom();
        }
      }

      if (!isScrollSpyLocked(scrollSpyLockRef.current, Date.now())) {
        evaluateActiveTurn();
      }
    };

    const raf = requestAnimationFrame(() => handleContentChange(true));

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(() => {
        handleContentChange(false);
      });
      observer.observe(contentEl);
    }

    return () => {
      cancelAnimationFrame(raf);
      observer?.disconnect();
    };
  }, [
    commitFollowState,
    contentWrapperRef,
    evaluateActiveTurn,
    loading,
    scrollContainerRef,
    scrollInstantToBottom,
    sessionLoading,
    timeline,
    isRunning,
  ]);

  const handleSelectTurn = useCallback(
    (turnId: string) => {
      const container = scrollContainerRef.current;
      if (!container) return;

      const targetEl = findTurnElement(container, turnId);
      if (!targetEl) return;

      const cRect = container.getBoundingClientRect();
      const tRect = targetEl.getBoundingClientRect();
      const turnTopInContent = tRect.top - cRect.top + container.scrollTop;
      const maxScrollTop = Math.max(
        0,
        container.scrollHeight - container.clientHeight
      );
      const targetScrollTop = computeTurnScrollTargetTop(
        turnTopInContent,
        maxScrollTop,
        TURN_JUMP_TOP_OFFSET_PX
      );

      // Lock ScrollSpy to target turn during smooth scrolling to avoid flicker
      clearScrollSpyLock();
      jumpToBottomActiveRef.current = false;
      scrollSpyLockRef.current = createScrollSpyLock(
        turnId,
        Date.now(),
        SCROLL_SPY_LOCK_MAX_MS
      );
      scrollSpyLockTimerRef.current = setTimeout(() => {
        clearScrollSpyLock();
      }, SCROLL_SPY_LOCK_MAX_MS);

      setActiveTurnId(turnId);

      // Update follow state for target jump destination
      const metrics = readScrollMetrics(container);
      const nextFollow = reduceScrollFollowOnTurnJump(metrics, targetScrollTop, {
        isStreamingActive: isStreamingActiveRef.current,
      });
      commitFollowState(nextFollow);

      programmaticScrollUntilRef.current = Date.now() + SCROLL_SPY_LOCK_MAX_MS;
      container.scrollTo({
        top: targetScrollTop,
        behavior: "smooth",
      });

      // Trigger subtle 1.2s highlight pulse on target user turn
      clearHighlight();
      highlightRafRef.current = requestAnimationFrame(() => {
        highlightRafRef.current = null;
        setHighlightedTurnId(turnId);
        highlightTimerRef.current = setTimeout(() => {
          highlightTimerRef.current = null;
          setHighlightedTurnId(null);
        }, TURN_HIGHLIGHT_DURATION_MS);
      });
    },
    [
      clearHighlight,
      clearScrollSpyLock,
      commitFollowState,
      scrollContainerRef,
    ]
  );

  const handleJumpToBottom = useCallback(() => {
    const container = scrollContainerRef.current;
    if (!container) return;

    clearScrollSpyLock();
    commitFollowState(reduceScrollFollowOnJumpToBottom());

    jumpToBottomActiveRef.current = true;
    programmaticScrollUntilRef.current = Date.now() + 900;

    container.scrollTo({
      top: container.scrollHeight,
      behavior: "smooth",
    });

    // Fallback release if smooth scroll completes without firing scrollend
    if (scrollSettleTimerRef.current) {
      clearTimeout(scrollSettleTimerRef.current);
    }
    scrollSettleTimerRef.current = setTimeout(() => {
      jumpToBottomActiveRef.current = false;
      programmaticScrollUntilRef.current = 0;
      evaluateActiveTurn();
    }, 900);
  }, [
    clearScrollSpyLock,
    commitFollowState,
    evaluateActiveTurn,
    scrollContainerRef,
  ]);

  const notifyUserSentMessage = useCallback(() => {
    clearScrollSpyLock();
    commitFollowState(reduceScrollFollowOnJumpToBottom());
    jumpToBottomActiveRef.current = true;
    programmaticScrollUntilRef.current = Date.now() + 600;
    requestAnimationFrame(() => {
      const container = scrollContainerRef.current;
      if (!container) return;
      container.scrollTo({
        top: container.scrollHeight,
        behavior: "smooth",
      });
    });
  }, [clearScrollSpyLock, commitFollowState, scrollContainerRef]);

  // Deep-link execution: waits for session data, expands compact ToolCallGroup if needed,
  // waits for DOM stability (double-rAF), scrolls smoothly, and applies unified highlight.
  useEffect(() => {
    if (!pendingDeepLink) {
      return undefined;
    }
    if (
      loading ||
      sessionLoading ||
      activeSessionId !== pendingDeepLink.sessionId ||
      loadedSessionId !== pendingDeepLink.sessionId
    ) {
      return undefined;
    }

    const resolved = resolveTimelineDeepLinkTarget(timeline, pendingDeepLink);
    if (!resolved.found) {
      onDeepLinkNotFoundRef.current(pendingDeepLink.kind);
      onDeepLinkSettledRef.current();
      return undefined;
    }

    // Immediately detach follow-bottom before expanding or scrolling.
    commitFollowState({
      isFollowingBottom: false,
      showScrollToBottom: false,
      hasUnreadUpdate: false,
    });

    if (
      resolved.domKind === "execution" &&
      (resolved.needsGroupExpand ||
        (pendingDeepLink.kind === "execution" &&
          Boolean(pendingDeepLink.expandOutput)))
    ) {
      onRequestExpandTaskRef.current({
        taskId: resolved.targetId,
        expandOutput:
          pendingDeepLink.kind === "execution" &&
          Boolean(pendingDeepLink.expandOutput),
        nonce: pendingDeepLink.nonce,
      });
    }

    let cancelled = false;
    const startedAt = Date.now();
    const maxWaitMs = 1500;

    const performScrollAndHighlight = (
      container: HTMLElement,
      el: HTMLElement
    ) => {
      if (cancelled) return;
      const computeTargetTop = (targetEl: HTMLElement) => {
        const cRect = container.getBoundingClientRect();
        const tRect = targetEl.getBoundingClientRect();
        const elTopInContent = tRect.top - cRect.top + container.scrollTop;
        const maxScrollTop = Math.max(
          0,
          container.scrollHeight - container.clientHeight
        );
        const topOffset = Math.max(
          TURN_JUMP_TOP_OFFSET_PX,
          Math.min(96, Math.round(container.clientHeight * 0.14))
        );
        return computeTurnScrollTargetTop(elTopInContent, maxScrollTop, topOffset);
      };

      const targetScrollTop = computeTargetTop(el);

      clearScrollSpyLock();
      jumpToBottomActiveRef.current = false;
      if (resolved.enclosingTurnId) {
        scrollSpyLockRef.current = createScrollSpyLock(
          resolved.enclosingTurnId,
          Date.now(),
          SCROLL_SPY_LOCK_MAX_MS
        );
        scrollSpyLockTimerRef.current = setTimeout(() => {
          clearScrollSpyLock();
        }, SCROLL_SPY_LOCK_MAX_MS);
        setActiveTurnId(resolved.enclosingTurnId);
      }

      const metrics = readScrollMetrics(container);
      const nextFollow = reduceScrollFollowOnTurnJump(metrics, targetScrollTop, {
        isStreamingActive: isStreamingActiveRef.current,
      });
      commitFollowState(nextFollow);

      programmaticScrollUntilRef.current = Date.now() + SCROLL_SPY_LOCK_MAX_MS;
      const behavior: ScrollBehavior = prefersReducedMotion() ? "auto" : "smooth";
      container.scrollTo({
        top: targetScrollTop,
        behavior,
      });

      const applyHighlightNow = () => {
        if (resolved.domKind === "execution") {
          setHighlightedMessageId(null);
          setHighlightedTaskTone("primary");
          setHighlightedTaskId(resolved.targetId);
        } else {
          setHighlightedTaskId(null);
          setHighlightedMessageId(resolved.targetId);
        }
        highlightTimerRef.current = setTimeout(() => {
          highlightTimerRef.current = null;
          setHighlightedMessageId(null);
          setHighlightedTaskId(null);
        }, DEEP_LINK_HIGHLIGHT_DURATION_MS);
      };

      const isRehighlightingSameTarget =
        resolved.domKind === "execution"
          ? highlightedTaskIdRef.current === resolved.targetId
          : highlightedMessageIdRef.current === resolved.targetId;

      clearHighlight();
      if (isRehighlightingSameTarget) {
        highlightRafRef.current = requestAnimationFrame(() => {
          highlightRafRef.current = null;
          applyHighlightNow();
        });
      } else {
        applyHighlightNow();
      }

      // Single post-scroll layout drift correction if fonts/markdown shifted >24px.
      // Guarded by deepLinkDriftTokenRef (not effect `cancelled`) so settling
      // pendingDeepLink below does not prematurely abort the drift check.
      const driftToken = ++deepLinkDriftTokenRef.current;
      if (deepLinkDriftTimerRef.current) {
        clearTimeout(deepLinkDriftTimerRef.current);
      }
      deepLinkDriftTimerRef.current = setTimeout(() => {
        deepLinkDriftTimerRef.current = null;
        if (deepLinkDriftTokenRef.current !== driftToken) return;
        const currentContainer = scrollContainerRef.current;
        if (!currentContainer) return;
        const freshEl = findDeepLinkElement(
          currentContainer,
          resolved.domKind,
          resolved.targetId
        );
        if (!freshEl) return;
        const recalcTop = computeTargetTop(freshEl);
        if (Math.abs(recalcTop - targetScrollTop) > 24) {
          programmaticScrollUntilRef.current = Date.now() + 450;
          currentContainer.scrollTo({ top: recalcTop, behavior: "auto" });
        }
      }, 180);

      onDeepLinkSettledRef.current();
    };

    const pollForElement = () => {
      if (cancelled) return;
      const container = scrollContainerRef.current;
      if (container) {
        const el = findDeepLinkElement(
          container,
          resolved.domKind,
          resolved.targetId
        );
        if (el && el.offsetHeight > 0) {
          // Wait one additional frame (double-rAF) so expanded layout settles.
          deepLinkRafRef.current = requestAnimationFrame(() => {
            deepLinkRafRef.current = null;
            if (cancelled) return;
            const latestContainer = scrollContainerRef.current;
            const latestEl = latestContainer
              ? findDeepLinkElement(
                  latestContainer,
                  resolved.domKind,
                  resolved.targetId
                )
              : null;
            if (latestContainer && latestEl) {
              performScrollAndHighlight(latestContainer, latestEl);
            } else {
              onDeepLinkNotFoundRef.current(pendingDeepLink.kind);
              onDeepLinkSettledRef.current();
            }
          });
          return;
        }
      }

      if (Date.now() - startedAt >= maxWaitMs) {
        deepLinkRafRef.current = null;
        onDeepLinkNotFoundRef.current(pendingDeepLink.kind);
        onDeepLinkSettledRef.current();
        return;
      }
      deepLinkRafRef.current = requestAnimationFrame(pollForElement);
    };

    deepLinkRafRef.current = requestAnimationFrame(pollForElement);

    return () => {
      cancelled = true;
      if (deepLinkRafRef.current !== null) {
        cancelAnimationFrame(deepLinkRafRef.current);
        deepLinkRafRef.current = null;
      }
    };
  }, [
    activeSessionId,
    clearHighlight,
    clearScrollSpyLock,
    commitFollowState,
    loadedSessionId,
    loading,
    pendingDeepLink,
    scrollContainerRef,
    sessionLoading,
    timeline,
  ]);

  const handleJumpToTaskCard = useCallback(
    (taskId: string, options?: { tone?: "primary" | "amber" }) => {
      const container = scrollContainerRef.current;
      if (!container) return;
      const el =
        findDeepLinkElement(container, "execution", taskId) ??
        document.getElementById(`approval-card-${taskId}`);
      if (!el) return;

      const cRect = container.getBoundingClientRect();
      const tRect = el.getBoundingClientRect();
      const elTopInContent = tRect.top - cRect.top + container.scrollTop;
      const maxScrollTop = Math.max(
        0,
        container.scrollHeight - container.clientHeight
      );
      const topOffset = Math.max(
        TURN_JUMP_TOP_OFFSET_PX,
        Math.round(container.clientHeight * 0.2)
      );
      const targetScrollTop = computeTurnScrollTargetTop(
        elTopInContent,
        maxScrollTop,
        topOffset
      );

      clearScrollSpyLock();
      jumpToBottomActiveRef.current = false;
      const metrics = readScrollMetrics(container);
      commitFollowState(
        reduceScrollFollowOnTurnJump(metrics, targetScrollTop, {
          isStreamingActive: isStreamingActiveRef.current,
        })
      );
      programmaticScrollUntilRef.current = Date.now() + SCROLL_SPY_LOCK_MAX_MS;
      container.scrollTo({
        top: targetScrollTop,
        behavior: prefersReducedMotion() ? "auto" : "smooth",
      });

      clearHighlight();
      const tone = options?.tone ?? "amber";
      highlightRafRef.current = requestAnimationFrame(() => {
        highlightRafRef.current = null;
        setHighlightedTaskTone(tone);
        setHighlightedTaskId(taskId);
        highlightTimerRef.current = setTimeout(() => {
          highlightTimerRef.current = null;
          setHighlightedTaskId(null);
        }, DEEP_LINK_HIGHLIGHT_DURATION_MS);
      });
    },
    [clearHighlight, clearScrollSpyLock, commitFollowState, scrollContainerRef]
  );

  const handleJumpToApprovalAnchor = useCallback(
    (anchorMessageId: string, approvalId: string) => {
      const container = scrollContainerRef.current;
      if (!container) return;

      const findAnchorEl = (): HTMLElement | null => {
        const byExec = findDeepLinkElement(container, "execution", approvalId);
        if (byExec) return byExec;
        const byId = document.getElementById(`approval-card-${approvalId}`);
        if (byId) return byId;
        const anchorNodes = container.querySelectorAll<HTMLElement>(
          "[data-approval-anchor-id]"
        );
        for (let i = 0; i < anchorNodes.length; i += 1) {
          if (
            anchorNodes[i].getAttribute("data-approval-anchor-id") ===
            anchorMessageId
          ) {
            return anchorNodes[i];
          }
        }
        return findDeepLinkElement(container, "message", anchorMessageId);
      };

      const el = findAnchorEl();
      if (!el) return;

      clearScrollSpyLock();
      jumpToBottomActiveRef.current = false;

      const cRect = container.getBoundingClientRect();
      const tRect = el.getBoundingClientRect();
      const elTopInContent = tRect.top - cRect.top + container.scrollTop;
      const maxScrollTop = Math.max(
        0,
        container.scrollHeight - container.clientHeight
      );
      const centeredTop = computeTurnScrollTargetTop(
        elTopInContent,
        maxScrollTop,
        Math.max(0, Math.round((container.clientHeight - tRect.height) / 2))
      );

      const metrics = readScrollMetrics(container);
      commitFollowState(
        reduceScrollFollowOnTurnJump(metrics, centeredTop, {
          isStreamingActive: isStreamingActiveRef.current,
        })
      );

      programmaticScrollUntilRef.current = Date.now() + SCROLL_SPY_LOCK_MAX_MS;
      const behavior: ScrollBehavior = prefersReducedMotion() ? "auto" : "smooth";
      if (typeof el.scrollIntoView === "function") {
        el.scrollIntoView({ behavior, block: "center" });
      } else {
        container.scrollTo({ top: centeredTop, behavior });
      }

      clearHighlight();
      highlightRafRef.current = requestAnimationFrame(() => {
        highlightRafRef.current = null;
        setHighlightedTaskTone("amber");
        setHighlightedTaskId(approvalId);
        highlightTimerRef.current = setTimeout(() => {
          highlightTimerRef.current = null;
          setHighlightedTaskId(null);
        }, DEEP_LINK_HIGHLIGHT_DURATION_MS);
      });
    },
    [clearHighlight, clearScrollSpyLock, commitFollowState, scrollContainerRef]
  );

  // Scroll anchoring when ApprovalDock mounts, expands, collapses, or resizes:
  // ONLY keep scroll bottom-anchored if the user was already reading at the bottom
  // (<= 48px, tracked by followStateRef.isFollowingBottom). Never yank upward readers!
  const handleDockHeightChange = useCallback(
    (_heightPx: number) => {
      if (!followStateRef.current.isFollowingBottom) {
        return;
      }
      requestAnimationFrame(() => {
        if (!followStateRef.current.isFollowingBottom) {
          return;
        }
        scrollInstantToBottom();
      });
    },
    [scrollInstantToBottom]
  );

  return {
    turns,
    showTimeline,
    timelineMaxHeightPx,
    activeTurnId,
    highlightedTurnId,
    highlightedMessageId,
    highlightedTaskId,
    highlightedTaskTone,
    showScrollToBottom: followState.showScrollToBottom,
    hasUnreadUpdate: followState.hasUnreadUpdate,
    handleSelectTurn,
    handleJumpToTaskCard,
    handleJumpToApprovalAnchor,
    handleDockHeightChange,
    handleJumpToBottom,
    notifyUserSentMessage,
  };
}
