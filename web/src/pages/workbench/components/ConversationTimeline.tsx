import React, {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { Image as ImageIcon } from "lucide-react";
import { isRectClippedByContainer } from "@/components/ui/portal-position";
import { cn } from "@/lib/utils";
import {
  computeLeftTooltipPosition,
  computeNestedScrollIntoViewTop,
  type ConversationTurnItem,
  type LeftTooltipPosition,
} from "@/pages/workbench/chatNavigation";

export interface ConversationTimelineProps {
  turns: ConversationTurnItem[];
  activeTurnId: string | null;
  visible: boolean;
  maxPanelHeightPx: number;
  onSelectTurn: (turnId: string) => void;
}

const HOVER_OPEN_DELAY_MS = 50;
const HOVER_CLOSE_DELAY_MS = 180;

export const ConversationTimeline: React.FC<ConversationTimelineProps> = ({
  turns,
  activeTurnId,
  visible,
  maxPanelHeightPx,
  onSelectTurn,
}) => {
  const [expanded, setExpanded] = useState(false);
  const [hoveredTurnId, setHoveredTurnId] = useState<string | null>(null);
  const [tooltipPos, setTooltipPos] = useState<LeftTooltipPosition | null>(
    null
  );

  const openTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const closeTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const cardRef = useRef<HTMLDivElement | null>(null);
  const railRef = useRef<HTMLDivElement | null>(null);
  const listRef = useRef<HTMLDivElement | null>(null);
  const tooltipRef = useRef<HTMLDivElement | null>(null);
  const itemRefs = useRef<Map<string, HTMLButtonElement>>(new Map());
  const railTickRefs = useRef<Map<string, HTMLButtonElement>>(new Map());
  const wasExpandedRef = useRef(false);

  const clearTimers = useCallback(() => {
    if (openTimerRef.current) {
      clearTimeout(openTimerRef.current);
      openTimerRef.current = null;
    }
    if (closeTimerRef.current) {
      clearTimeout(closeTimerRef.current);
      closeTimerRef.current = null;
    }
  }, []);

  useEffect(() => {
    return () => {
      clearTimers();
    };
  }, [clearTimers]);

  // Reset hover/expanded state if timeline becomes hidden (e.g. session switch or narrow viewport)
  useEffect(() => {
    if (!visible) {
      clearTimers();
      setExpanded(false);
      setHoveredTurnId(null);
      setTooltipPos(null);
    }
  }, [visible, clearTimers]);

  // Clear stale hoveredTurnId if turns change (e.g. switching session)
  useEffect(() => {
    if (hoveredTurnId && !turns.some((t) => t.id === hoveredTurnId)) {
      setHoveredTurnId(null);
      setTooltipPos(null);
    }
  }, [hoveredTurnId, turns]);

  const handlePointerEnter = useCallback(() => {
    if (closeTimerRef.current) {
      clearTimeout(closeTimerRef.current);
      closeTimerRef.current = null;
    }
    if (expanded || openTimerRef.current) {
      return;
    }
    openTimerRef.current = setTimeout(() => {
      openTimerRef.current = null;
      setExpanded(true);
    }, HOVER_OPEN_DELAY_MS);
  }, [expanded]);

  const handlePointerLeave = useCallback(() => {
    if (openTimerRef.current) {
      clearTimeout(openTimerRef.current);
      openTimerRef.current = null;
    }
    if (closeTimerRef.current) {
      clearTimeout(closeTimerRef.current);
    }
    closeTimerRef.current = setTimeout(() => {
      closeTimerRef.current = null;
      setExpanded(false);
      setHoveredTurnId(null);
      setTooltipPos(null);
    }, HOVER_CLOSE_DELAY_MS);
  }, []);

  const handleFocusCapture = useCallback(() => {
    clearTimers();
    setExpanded(true);
  }, [clearTimers]);

  const handleBlurCapture = useCallback(
    (event: React.FocusEvent<HTMLElement>) => {
      const nextTarget = event.relatedTarget as Node | null;
      if (nextTarget && event.currentTarget.contains(nextTarget)) {
        return;
      }
      clearTimers();
      setExpanded(false);
      setHoveredTurnId(null);
      setTooltipPos(null);
    },
    [clearTimers]
  );

  const handleKeyDown = useCallback(
    (event: React.KeyboardEvent<HTMLElement>) => {
      if (event.key === "Escape") {
        clearTimers();
        setExpanded(false);
        setHoveredTurnId(null);
        setTooltipPos(null);
      }
    },
    [clearTimers]
  );

  // When transitioning from collapsed -> expanded, keep the active turn visible inside the nested list
  useLayoutEffect(() => {
    const justOpened = expanded && !wasExpandedRef.current;
    wasExpandedRef.current = expanded;

    if (!justOpened || !activeTurnId) {
      return;
    }

    const listEl = listRef.current;
    const activeBtn = itemRefs.current.get(activeTurnId);
    if (!listEl || !activeBtn) {
      return;
    }

    const listRect = listEl.getBoundingClientRect();
    const btnRect = activeBtn.getBoundingClientRect();
    const itemTop = btnRect.top - listRect.top + listEl.scrollTop;

    const nextScrollTop = computeNestedScrollIntoViewTop({
      itemTop,
      itemHeight: btnRect.height,
      listScrollTop: listEl.scrollTop,
      listClientHeight: listEl.clientHeight,
    });

    if (nextScrollTop !== listEl.scrollTop) {
      listEl.scrollTop = nextScrollTop;
    }
  }, [expanded, activeTurnId]);

  // Keep active tick visible in collapsed rail for very long sessions
  useLayoutEffect(() => {
    if (expanded || !activeTurnId) {
      return;
    }
    const railEl = railRef.current;
    const tickEl = railTickRefs.current.get(activeTurnId);
    if (!railEl || !tickEl || railEl.scrollHeight <= railEl.clientHeight + 2) {
      return;
    }
    const railRect = railEl.getBoundingClientRect();
    const tickRect = tickEl.getBoundingClientRect();
    const itemTop = tickRect.top - railRect.top + railEl.scrollTop;
    const nextScrollTop = computeNestedScrollIntoViewTop({
      itemTop,
      itemHeight: tickRect.height,
      listScrollTop: railEl.scrollTop,
      listClientHeight: railEl.clientHeight,
      paddingPx: 8,
    });
    if (nextScrollTop !== railEl.scrollTop) {
      railEl.scrollTop = nextScrollTop;
    }
  }, [expanded, activeTurnId, turns.length]);

  const hoveredTurn = useMemo(
    () =>
      hoveredTurnId
        ? (turns.find((t) => t.id === hoveredTurnId) ?? null)
        : null,
    [hoveredTurnId, turns]
  );

  const updateTooltipPosition = useCallback(() => {
    if (!expanded || !hoveredTurnId) {
      setTooltipPos(null);
      return;
    }
    const cardEl = cardRef.current;
    const listEl = listRef.current;
    const rowEl = itemRefs.current.get(hoveredTurnId);
    const tooltipEl = tooltipRef.current;
    if (!cardEl || !listEl || !rowEl || !tooltipEl) {
      return;
    }

    const cardRect = cardEl.getBoundingClientRect();
    const listRect = listEl.getBoundingClientRect();
    const rowRect = rowEl.getBoundingClientRect();

    if (
      isRectClippedByContainer(rowRect, listRect, { x: false, y: true }, 4)
    ) {
      setTooltipPos(null);
      return;
    }

    const tooltipRect = tooltipEl.getBoundingClientRect();
    const pos = computeLeftTooltipPosition({
      rowRect,
      cardRect,
      tooltipSize: {
        width: tooltipRect.width || 240,
        height: tooltipRect.height || 40,
      },
      viewport: {
        width: window.innerWidth,
        height: window.innerHeight,
      },
      gapPx: 10,
      viewportPaddingPx: 12,
      preferredMaxWidthPx: 340,
    });
    setTooltipPos(pos);
  }, [expanded, hoveredTurnId]);

  useLayoutEffect(() => {
    if (!expanded || !hoveredTurn) {
      setTooltipPos(null);
      return undefined;
    }

    updateTooltipPosition();
    const raf = requestAnimationFrame(updateTooltipPosition);

    const listEl = listRef.current;
    const onScrollOrResize = () => updateTooltipPosition();
    listEl?.addEventListener("scroll", onScrollOrResize, { passive: true });
    window.addEventListener("resize", onScrollOrResize);

    return () => {
      cancelAnimationFrame(raf);
      listEl?.removeEventListener("scroll", onScrollOrResize);
      window.removeEventListener("resize", onScrollOrResize);
    };
  }, [expanded, hoveredTurn, updateTooltipPosition]);

  const setItemRef = useCallback(
    (turnId: string) => (el: HTMLButtonElement | null) => {
      if (el) {
        itemRefs.current.set(turnId, el);
      } else {
        itemRefs.current.delete(turnId);
      }
    },
    []
  );

  const setRailTickRef = useCallback(
    (turnId: string) => (el: HTMLButtonElement | null) => {
      if (el) {
        railTickRefs.current.set(turnId, el);
      } else {
        railTickRefs.current.delete(turnId);
      }
    },
    []
  );

  if (!visible || turns.length < 2) {
    return null;
  }

  const effectiveMaxHeight = Math.max(180, Math.round(maxPanelHeightPx));
  const railCompact = turns.length > 16;

  return (
    <>
      <nav
        aria-label="对话轮次时间线"
        data-testid="conversation-timeline"
        data-expanded={expanded ? "true" : "false"}
        onMouseEnter={handlePointerEnter}
        onMouseLeave={handlePointerLeave}
        onFocusCapture={handleFocusCapture}
        onBlurCapture={handleBlurCapture}
        onKeyDown={handleKeyDown}
        className="pointer-events-auto absolute right-4 top-1/2 z-20 -translate-y-1/2 select-none"
      >
        {!expanded ? (
          /* Collapsed Tick Rail */
          <div
            ref={railRef}
            data-testid="conversation-timeline-rail"
            className={cn(
              "apis-scrollbar-none group/rail flex flex-col items-end overflow-y-auto overflow-x-hidden py-3 pl-4 pr-1",
              railCompact ? "gap-2" : "gap-2.5"
            )}
            style={{ maxHeight: effectiveMaxHeight }}
          >
            {turns.map((turn) => {
              const isActive = turn.id === activeTurnId;
              return (
                <button
                  key={turn.id}
                  ref={setRailTickRef(turn.id)}
                  type="button"
                  tabIndex={0}
                  aria-label={`跳转至第 ${turn.index + 1} 轮：${turn.summary}`}
                  aria-current={isActive ? "true" : undefined}
                  data-testid={`timeline-tick-${turn.id}`}
                  data-active={isActive ? "true" : "false"}
                  onClick={() => onSelectTurn(turn.id)}
                  className="flex h-2 items-center justify-end py-1 focus:outline-none"
                >
                  <span
                    className={cn(
                      "block rounded-full transition-all duration-150",
                      isActive
                        ? "h-[2.5px] w-4 bg-foreground dark:bg-primary"
                        : "h-[2px] w-2.5 bg-muted-foreground/35 group-hover/rail:bg-muted-foreground/55"
                    )}
                  />
                </button>
              );
            })}
          </div>
        ) : (
          /* Expanded Rounded Directory Card */
          <div
            ref={cardRef}
            data-testid="conversation-timeline-panel"
            className="w-[236px] rounded-2xl border border-border/80 bg-popover/95 p-1.5 shadow-xl shadow-slate-950/10 backdrop-blur-md transition-opacity duration-150 dark:bg-card/95 dark:shadow-black/45 sm:w-[256px]"
          >
            <div
              ref={listRef}
              data-testid="conversation-timeline-list"
              className="apis-timeline-scroll flex flex-col gap-0.5 overflow-y-auto overflow-x-hidden py-1 pl-1.5 pr-1"
              style={{ maxHeight: effectiveMaxHeight }}
            >
              {turns.map((turn) => {
                const isActive = turn.id === activeTurnId;
                const isHovered = turn.id === hoveredTurnId;
                return (
                  <button
                    key={turn.id}
                    ref={setItemRef(turn.id)}
                    type="button"
                    aria-current={isActive ? "true" : undefined}
                    data-testid={`timeline-turn-item-${turn.id}`}
                    data-active={isActive ? "true" : "false"}
                    onMouseEnter={() => setHoveredTurnId(turn.id)}
                    onMouseLeave={() =>
                      setHoveredTurnId((prev) =>
                        prev === turn.id ? null : prev
                      )
                    }
                    onFocus={() => setHoveredTurnId(turn.id)}
                    onClick={() => onSelectTurn(turn.id)}
                    className={cn(
                      "group flex w-full items-center justify-end gap-3 rounded-lg px-2 py-1.5 text-right transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                      isActive
                        ? "bg-accent/55 text-foreground"
                        : "text-muted-foreground hover:bg-accent/45 hover:text-foreground"
                    )}
                  >
                    <span
                      className={cn(
                        "inline-flex min-w-0 flex-1 items-center justify-end gap-1 text-[13px] leading-5 transition-colors",
                        isActive
                          ? "font-medium text-foreground"
                          : isHovered
                            ? "text-foreground"
                            : "text-muted-foreground"
                      )}
                    >
                      {turn.attachmentsCount > 0 && (
                        <ImageIcon
                          aria-hidden="true"
                          data-testid={`timeline-turn-image-icon-${turn.id}`}
                          className="h-3 w-3 shrink-0 text-primary/80 dark:text-blue-400/90"
                        />
                      )}
                      <span className="min-w-0 truncate">{turn.summary}</span>
                    </span>
                    <span
                      aria-hidden="true"
                      className={cn(
                        "block shrink-0 rounded-full transition-all duration-150",
                        isActive
                          ? "h-[2px] w-3.5 bg-foreground dark:bg-primary"
                          : isHovered
                            ? "h-[2px] w-3.5 bg-foreground/75"
                            : "h-[2px] w-3 bg-muted-foreground/35"
                      )}
                    />
                  </button>
                );
              })}
            </div>
          </div>
        )}
      </nav>

      {/* Left-side High-Contrast Full-Text Tooltip mounted via Portal to escape overflow clipping */}
      {expanded &&
        hoveredTurn &&
        typeof document !== "undefined" &&
        createPortal(
          <div
            ref={tooltipRef}
            role="tooltip"
            data-testid="timeline-turn-tooltip"
            style={{
              position: "fixed",
              top: tooltipPos ? `${tooltipPos.top}px` : "-9999px",
              left: tooltipPos ? `${tooltipPos.left}px` : "-9999px",
              maxWidth:
                tooltipPos && tooltipPos.maxWidth > 0
                  ? `${tooltipPos.maxWidth}px`
                  : "340px",
              visibility: tooltipPos ? "visible" : "hidden",
            }}
            className="pointer-events-none z-[60] rounded-xl bg-slate-900 px-3.5 py-2 text-xs font-medium leading-relaxed text-slate-50 shadow-xl ring-1 ring-white/10 dark:bg-slate-100 dark:text-slate-950 dark:ring-black/10"
          >
            <div className="line-clamp-3 whitespace-pre-line break-words [overflow-wrap:anywhere]">
              {hoveredTurn.fullText}
            </div>
          </div>,
          document.body
        )}
    </>
  );
};
