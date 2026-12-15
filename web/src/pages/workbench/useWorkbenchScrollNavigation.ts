import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  computeDistanceFromBottom,
  computeTurnScrollTargetTop,
  createInitialScrollFollowState,
  createScrollSpyLock,
  extractConversationTurns,
  isScrollSpyLocked,
  reduceScrollFollowOnContentGrowth,
  reduceScrollFollowOnJumpToBottom,
  reduceScrollFollowOnScroll,
  reduceScrollFollowOnTurnJump,
  resolveActiveTurnId,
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
import type { TimelineItem } from "@/pages/workbench/types";

interface UseWorkbenchScrollNavigationParams {
  activeSessionId: string | null;
  loading: boolean;
  sessionLoading: boolean;
  timeline: TimelineItem[];
  isRunning: boolean;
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
  showScrollToBottom: boolean;
  hasUnreadUpdate: boolean;
  handleSelectTurn: (turnId: string) => void;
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
  loading,
  sessionLoading,
  timeline,
  isRunning,
  scrollContainerRef,
  contentWrapperRef,
  chatViewportRef,
}: UseWorkbenchScrollNavigationParams): UseWorkbenchScrollNavigationResult {
  const turns = useMemo(() => extractConversationTurns(timeline), [timeline]);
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
  const initializedSessionKeyRef = useRef<string | null>(null);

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
  }, []);

  useEffect(() => {
    return () => {
      clearScrollSpyLock();
      clearHighlight();
    };
  }, [clearHighlight, clearScrollSpyLock]);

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
    clearHighlight();
    jumpToBottomActiveRef.current = false;
    userUpwardIntentRef.current = false;
    commitFollowState(createInitialScrollFollowState());

    const raf = requestAnimationFrame(() => {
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
    clearScrollSpyLock();
    clearHighlight();
    jumpToBottomActiveRef.current = false;
    userUpwardIntentRef.current = false;
    commitFollowState(createInitialScrollFollowState());
  }, [activeSessionId, clearHighlight, clearScrollSpyLock, commitFollowState]);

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

  return {
    turns,
    showTimeline,
    timelineMaxHeightPx,
    activeTurnId,
    highlightedTurnId,
    showScrollToBottom: followState.showScrollToBottom,
    hasUnreadUpdate: followState.hasUnreadUpdate,
    handleSelectTurn,
    handleJumpToBottom,
    notifyUserSentMessage,
  };
}
