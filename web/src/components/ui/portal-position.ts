export type PortalSide = "bottom" | "top";
export type PortalAlign = "start" | "center" | "end";

export interface RectLike {
  top: number;
  right: number;
  bottom: number;
  left: number;
  width: number;
  height: number;
}

export interface SizeLike {
  width: number;
  height: number;
}

export interface ComputePortalPositionInput {
  triggerRect: RectLike;
  contentSize: SizeLike;
  viewport: SizeLike;
  preferredSide?: PortalSide;
  align?: PortalAlign;
  sideOffset?: number;
  viewportPadding?: number;
  matchTriggerWidth?: boolean;
}

export interface PortalPositionResult {
  top: number;
  left: number;
  side: PortalSide;
  align: PortalAlign;
  width?: number;
  maxWidth: number;
}

export type OverlayKeyAction =
  | "close-escape"
  | "close-tab"
  | "focus-next"
  | "focus-prev"
  | "focus-first"
  | "focus-last"
  | "none";

function roundHalfPixel(value: number): number {
  return Math.round(value * 2) / 2;
}

/**
 * Pure viewport-aware positioning algorithm for fixed Portal overlays.
 * Supports automatic vertical flipping (bottom <-> top), horizontal alignment
 * flipping (start <-> end), center alignment, width matching, and viewport clamping.
 */
export function computePortalPosition(
  input: ComputePortalPositionInput
): PortalPositionResult {
  const {
    triggerRect,
    contentSize,
    viewport,
    preferredSide = "bottom",
    align = "end",
    sideOffset = 4,
    viewportPadding = 8,
    matchTriggerWidth = false,
  } = input;

  const vw = Math.max(0, viewport.width);
  const vh = Math.max(0, viewport.height);
  const maxWidth = Math.max(0, vw - viewportPadding * 2);

  const matchedWidth = matchTriggerWidth
    ? Math.min(Math.max(0, triggerRect.width), maxWidth || triggerRect.width)
    : undefined;

  const rawContentWidth =
    matchedWidth !== undefined ? matchedWidth : contentSize.width;
  const effectiveWidth =
    maxWidth > 0 ? Math.min(rawContentWidth, maxWidth) : rawContentWidth;
  const effectiveHeight = contentSize.height;

  // Vertical placement with automatic upward/downward flip
  const spaceBelow = vh - triggerRect.bottom - sideOffset - viewportPadding;
  const spaceAbove = triggerRect.top - sideOffset - viewportPadding;

  let side: PortalSide = preferredSide;
  if (preferredSide === "bottom") {
    if (spaceBelow < effectiveHeight && spaceAbove > spaceBelow) {
      side = "top";
    }
  } else if (spaceAbove < effectiveHeight && spaceBelow > spaceAbove) {
    side = "bottom";
  }

  const rawTop =
    side === "top"
      ? triggerRect.top - sideOffset - effectiveHeight
      : triggerRect.bottom + sideOffset;
  const maxTop = Math.max(viewportPadding, vh - viewportPadding - effectiveHeight);
  const clampedTop = Math.min(Math.max(rawTop, viewportPadding), maxTop);

  // Horizontal placement with start/end flip & viewport clamping
  let resolvedAlign: PortalAlign = align;
  let rawLeft: number;

  if (align === "center") {
    rawLeft = triggerRect.left + (triggerRect.width - effectiveWidth) / 2;
  } else if (align === "end") {
    const endLeft = triggerRect.right - effectiveWidth;
    const startLeft = triggerRect.left;
    if (
      endLeft < viewportPadding &&
      startLeft + effectiveWidth <= vw - viewportPadding
    ) {
      resolvedAlign = "start";
      rawLeft = startLeft;
    } else {
      rawLeft = endLeft;
    }
  } else {
    const startLeft = triggerRect.left;
    const endLeft = triggerRect.right - effectiveWidth;
    if (
      startLeft + effectiveWidth > vw - viewportPadding &&
      endLeft >= viewportPadding
    ) {
      resolvedAlign = "end";
      rawLeft = endLeft;
    } else {
      rawLeft = startLeft;
    }
  }

  const maxLeft = Math.max(viewportPadding, vw - viewportPadding - effectiveWidth);
  const clampedLeft = Math.min(Math.max(rawLeft, viewportPadding), maxLeft);

  return {
    top: roundHalfPixel(clampedTop),
    left: roundHalfPixel(clampedLeft),
    side,
    align: resolvedAlign,
    width: matchedWidth !== undefined ? roundHalfPixel(matchedWidth) : undefined,
    maxWidth: roundHalfPixel(maxWidth),
  };
}

export function isRectHiddenOrOutsideViewport(
  triggerRect: RectLike,
  viewport: SizeLike
): boolean {
  if (triggerRect.width <= 0 && triggerRect.height <= 0) {
    return true;
  }
  return (
    triggerRect.bottom <= 0 ||
    triggerRect.top >= viewport.height ||
    triggerRect.right <= 0 ||
    triggerRect.left >= viewport.width
  );
}

export function isRectClippedByContainer(
  triggerRect: RectLike,
  containerRect: RectLike,
  axes: { x: boolean; y: boolean },
  tolerance = 2
): boolean {
  if (
    axes.x &&
    (triggerRect.right <= containerRect.left + tolerance ||
      triggerRect.left >= containerRect.right - tolerance)
  ) {
    return true;
  }
  if (
    axes.y &&
    (triggerRect.bottom <= containerRect.top + tolerance ||
      triggerRect.top >= containerRect.bottom - tolerance)
  ) {
    return true;
  }
  return false;
}

/**
 * Determines whether a pointerdown event should dismiss the overlay.
 * Returns false if the target is inside the overlay content OR inside the trigger
 * (preventing pointerdown-close + click-reopen flicker on the same trigger).
 */
export function shouldDismissOnPointerDown<T>(
  target: T | null | undefined,
  isInsideContent: (node: T) => boolean,
  isInsideTrigger: (node: T) => boolean
): boolean {
  if (!target) return false;
  if (isInsideContent(target)) return false;
  if (isInsideTrigger(target)) return false;
  return true;
}

export function resolveOverlayKeyAction(
  key: string,
  options: {
    closeOnEscape?: boolean;
    closeOnTab?: boolean;
    enableRovingFocus?: boolean;
  }
): OverlayKeyAction {
  if (key === "Escape" && options.closeOnEscape !== false) {
    return "close-escape";
  }
  if (key === "Tab" && options.closeOnTab) {
    return "close-tab";
  }
  if (options.enableRovingFocus) {
    if (key === "ArrowDown") return "focus-next";
    if (key === "ArrowUp") return "focus-prev";
    if (key === "Home") return "focus-first";
    if (key === "End") return "focus-last";
  }
  return "none";
}

export interface TrackerHost {
  addEventListener: (
    type: string,
    listener: (event?: unknown) => void,
    options?: boolean | AddEventListenerOptions
  ) => void;
  removeEventListener: (
    type: string,
    listener: (event?: unknown) => void,
    options?: boolean | EventListenerOptions
  ) => void;
  requestAnimationFrame: (cb: () => void) => number;
  cancelAnimationFrame: (id: number) => void;
}

export interface ResizeObserverLike<TTarget = unknown> {
  observe: (target: TTarget) => void;
  disconnect: () => void;
}

/**
 * Attaches capture-phase scroll, resize, and optional ResizeObserver trackers
 * with rAF coalescing, returning a cleanup function that tears everything down
 * including any pending animation frame.
 */
export function attachPortalPositionTrackers<TTarget = unknown>(options: {
  host: TrackerHost;
  onUpdate: () => void;
  isInternalScrollTarget?: (target: unknown) => boolean;
  observeTarget?: TTarget | null;
  createResizeObserver?: (callback: () => void) => ResizeObserverLike<TTarget> | null;
}): () => void {
  const {
    host,
    onUpdate,
    isInternalScrollTarget,
    observeTarget,
    createResizeObserver,
  } = options;

  let rafId = 0;
  let disposed = false;

  const scheduleUpdate = () => {
    if (disposed) return;
    if (rafId) {
      host.cancelAnimationFrame(rafId);
    }
    rafId = host.requestAnimationFrame(() => {
      rafId = 0;
      if (!disposed) {
        onUpdate();
      }
    });
  };

  const handleScroll = (event?: unknown) => {
    const target =
      event && typeof event === "object" && "target" in event
        ? (event as { target?: unknown }).target
        : undefined;
    if (target && isInternalScrollTarget?.(target)) {
      return;
    }
    scheduleUpdate();
  };

  const handleResize = () => {
    scheduleUpdate();
  };

  host.addEventListener("scroll", handleScroll, true);
  host.addEventListener("resize", handleResize);

  const observer =
    observeTarget && createResizeObserver
      ? createResizeObserver(scheduleUpdate)
      : null;
  if (observer && observeTarget) {
    observer.observe(observeTarget);
  }

  return () => {
    disposed = true;
    if (rafId) {
      host.cancelAnimationFrame(rafId);
      rafId = 0;
    }
    host.removeEventListener("scroll", handleScroll, true);
    host.removeEventListener("resize", handleResize);
    observer?.disconnect();
  };
}
