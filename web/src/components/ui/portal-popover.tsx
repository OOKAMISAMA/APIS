import React, {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { cn } from "@/lib/utils";
import {
  attachPortalPositionTrackers,
  computePortalPosition,
  isRectClippedByContainer,
  isRectHiddenOrOutsideViewport,
  resolveOverlayKeyAction,
  shouldDismissOnPointerDown,
  type PortalAlign,
  type PortalPositionResult,
  type PortalSide,
} from "@/components/ui/portal-position";

export type { PortalAlign, PortalSide };

export interface PortalPopoverProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  triggerRef: React.RefObject<HTMLElement | null>;
  align?: PortalAlign;
  preferredSide?: PortalSide;
  sideOffset?: number;
  viewportPadding?: number;
  /** Match minimum width to the trigger element width (e.g. combobox listboxes) */
  matchTriggerWidth?: boolean;
  /** Z-index utility class; override e.g. `z-[60]` when rendered above a z-50 modal */
  zIndexClass?: string;
  id?: string;
  role?: React.AriaRole;
  ariaLabel?: string;
  testId?: string;
  className?: string;
  /** Whether clicking outside the popover & trigger closes it (default: true) */
  closeOnOutsideClick?: boolean;
  /** Whether pressing Escape closes it (default: true) */
  closeOnEscape?: boolean;
  /** Whether pressing Tab closes it (default: false) */
  closeOnTab?: boolean;
  /** Whether pressing Escape restores focus to triggerRef (default: true) */
  restoreFocusOnEscape?: boolean;
  /** Optional selector to auto-focus first matching element inside popover on open */
  autoFocusSelector?: string;
  /** Optional selector enabling ArrowDown/ArrowUp/Home/End roving focus */
  rovingFocusSelector?: string;
  /** Set false for non-interactive hover/focus tooltips (adds pointer-events-none) */
  interactive?: boolean;
  onKeyDown?: React.KeyboardEventHandler<HTMLDivElement>;
  children: React.ReactNode;
}

const OVERFLOW_CLIP_RE = /(auto|scroll|hidden|clip)/;

function isTriggerClippedByAncestor(
  trigger: HTMLElement,
  triggerRect: DOMRect
): boolean {
  let parent = trigger.parentElement;
  while (
    parent &&
    parent !== document.body &&
    parent !== document.documentElement
  ) {
    const style = window.getComputedStyle(parent);
    const clipsX =
      OVERFLOW_CLIP_RE.test(style.overflowX) &&
      parent.scrollWidth > parent.clientWidth + 1;
    const clipsY =
      OVERFLOW_CLIP_RE.test(style.overflowY) &&
      parent.scrollHeight > parent.clientHeight + 1;

    if (clipsX || clipsY) {
      const parentRect = parent.getBoundingClientRect();
      if (
        isRectClippedByContainer(triggerRect, parentRect, {
          x: clipsX,
          y: clipsY,
        })
      ) {
        return true;
      }
    }
    parent = parent.parentElement;
  }
  return false;
}

function queryFocusableItems(
  container: HTMLElement,
  selector: string
): HTMLElement[] {
  return Array.from(container.querySelectorAll<HTMLElement>(selector));
}

/**
 * Reusable Portal-mounted floating overlay anchored via `position: fixed` to `triggerRef`.
 * Escapes ancestor `overflow` clipping and `backdrop-blur`/`transform` containing blocks,
 * flips automatically at viewport boundaries, tracks scroll/resize without drift, and
 * isolates outside-click / Escape handling so nested modal overlays never mis-close.
 */
export const PortalPopover: React.FC<PortalPopoverProps> = ({
  open,
  onOpenChange,
  triggerRef,
  align = "end",
  preferredSide = "bottom",
  sideOffset = 6,
  viewportPadding = 8,
  matchTriggerWidth = false,
  zIndexClass = "z-50",
  id,
  role,
  ariaLabel,
  testId,
  className,
  closeOnOutsideClick = true,
  closeOnEscape = true,
  closeOnTab = false,
  restoreFocusOnEscape = true,
  autoFocusSelector,
  rovingFocusSelector,
  interactive = true,
  onKeyDown,
  children,
}) => {
  const contentRef = useRef<HTMLDivElement>(null);
  const [position, setPosition] = useState<PortalPositionResult | null>(null);
  const hasAutoFocusedRef = useRef(false);
  const isPositioned = position !== null;

  const updatePosition = useCallback(() => {
    const trigger = triggerRef.current;
    const content = contentRef.current;
    if (!trigger || !content || !trigger.isConnected) {
      onOpenChange(false);
      return;
    }

    const triggerRect = trigger.getBoundingClientRect();
    const viewport = { width: window.innerWidth, height: window.innerHeight };

    if (
      isRectHiddenOrOutsideViewport(triggerRect, viewport) ||
      isTriggerClippedByAncestor(trigger, triggerRect)
    ) {
      onOpenChange(false);
      return;
    }

    const contentRect = content.getBoundingClientRect();
    const next = computePortalPosition({
      triggerRect,
      contentSize: {
        width: contentRect.width || content.offsetWidth,
        height: contentRect.height || content.offsetHeight,
      },
      viewport,
      preferredSide,
      align,
      sideOffset,
      viewportPadding,
      matchTriggerWidth,
    });

    setPosition((prev) => {
      if (
        prev &&
        prev.top === next.top &&
        prev.left === next.left &&
        prev.side === next.side &&
        prev.align === next.align &&
        prev.width === next.width &&
        prev.maxWidth === next.maxWidth
      ) {
        return prev;
      }
      return next;
    });
  }, [
    align,
    matchTriggerWidth,
    onOpenChange,
    preferredSide,
    sideOffset,
    triggerRef,
    viewportPadding,
  ]);

  // Synchronously calculate position before paint to prevent flicker
  useLayoutEffect(() => {
    if (!open) {
      setPosition(null);
      return;
    }
    updatePosition();
  }, [open, updatePosition]);

  // Mount scroll / resize / ResizeObserver trackers ONLY while open, clean up completely on close/unmount
  useEffect(() => {
    if (!open) return undefined;

    return attachPortalPositionTrackers({
      host: window,
      onUpdate: updatePosition,
      isInternalScrollTarget: (target) =>
        target instanceof Node && Boolean(contentRef.current?.contains(target)),
      observeTarget: contentRef.current,
      createResizeObserver: (callback) =>
        typeof ResizeObserver !== "undefined"
          ? new ResizeObserver(callback)
          : null,
    });
  }, [open, updatePosition]);

  // Optional auto-focus on open (run after position is committed and visibility is "visible",
  // since browsers ignore .focus() on visibility: hidden elements).
  useEffect(() => {
    if (!open) {
      hasAutoFocusedRef.current = false;
      return;
    }
    if (!isPositioned || !autoFocusSelector || hasAutoFocusedRef.current) {
      return;
    }
    const content = contentRef.current;
    if (!content) return;
    hasAutoFocusedRef.current = true;
    const items = queryFocusableItems(content, autoFocusSelector);
    if (items.length > 0) {
      items[0].focus({ preventScroll: true });
    } else {
      content.focus({ preventScroll: true });
    }
  }, [open, isPositioned, autoFocusSelector]);

  // Outside click and capture-phase Escape / Tab dismissal
  useEffect(() => {
    if (!open) return undefined;
    if (!closeOnOutsideClick && !closeOnEscape && !closeOnTab) return undefined;

    const handlePointerDown = (event: PointerEvent) => {
      if (!closeOnOutsideClick) return;
      const shouldDismiss = shouldDismissOnPointerDown(
        event.target as Node | null,
        (node) => Boolean(contentRef.current?.contains(node)),
        (node) => Boolean(triggerRef.current?.contains(node))
      );
      if (shouldDismiss) {
        onOpenChange(false);
      }
    };

    const handleKeyDown = (event: KeyboardEvent) => {
      const action = resolveOverlayKeyAction(event.key, {
        closeOnEscape,
        closeOnTab,
        enableRovingFocus: false,
      });
      if (action === "close-escape") {
        event.preventDefault();
        event.stopPropagation();
        event.stopImmediatePropagation();
        onOpenChange(false);
        if (restoreFocusOnEscape) {
          triggerRef.current?.focus({ preventScroll: true });
        }
      } else if (action === "close-tab") {
        onOpenChange(false);
      }
    };

    if (closeOnOutsideClick) {
      document.addEventListener("pointerdown", handlePointerDown, true);
    }
    if (closeOnEscape || closeOnTab) {
      window.addEventListener("keydown", handleKeyDown, true);
    }

    return () => {
      if (closeOnOutsideClick) {
        document.removeEventListener("pointerdown", handlePointerDown, true);
      }
      if (closeOnEscape || closeOnTab) {
        window.removeEventListener("keydown", handleKeyDown, true);
      }
    };
  }, [
    open,
    closeOnOutsideClick,
    closeOnEscape,
    closeOnTab,
    restoreFocusOnEscape,
    onOpenChange,
    triggerRef,
  ]);

  const handleContentKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    onKeyDown?.(event);
    if (event.defaultPrevented || !rovingFocusSelector) return;

    const content = contentRef.current;
    if (!content) return;

    const action = resolveOverlayKeyAction(event.key, {
      closeOnEscape: false,
      closeOnTab: false,
      enableRovingFocus: true,
    });
    if (action === "none") return;

    const items = queryFocusableItems(content, rovingFocusSelector);
    if (items.length === 0) return;

    const activeIdx = items.findIndex((el) => el === document.activeElement);
    event.preventDefault();
    if (action === "focus-next") {
      items[activeIdx < 0 ? 0 : (activeIdx + 1) % items.length].focus({
        preventScroll: true,
      });
    } else if (action === "focus-prev") {
      items[
        activeIdx < 0
          ? items.length - 1
          : (activeIdx - 1 + items.length) % items.length
      ].focus({ preventScroll: true });
    } else if (action === "focus-first") {
      items[0].focus({ preventScroll: true });
    } else if (action === "focus-last") {
      items[items.length - 1].focus({ preventScroll: true });
    }
  };

  if (!open || typeof document === "undefined") {
    return null;
  }

  return createPortal(
    <div
      ref={contentRef}
      id={id}
      role={role}
      tabIndex={autoFocusSelector ? -1 : undefined}
      aria-label={ariaLabel}
      data-testid={testId}
      data-side={position?.side ?? preferredSide}
      data-align={position?.align ?? align}
      onClick={interactive ? (e) => e.stopPropagation() : undefined}
      onKeyDown={interactive ? handleContentKeyDown : undefined}
      style={{
        position: "fixed",
        top: position ? `${position.top}px` : 0,
        left: position ? `${position.left}px` : 0,
        width:
          position?.width !== undefined ? `${position.width}px` : undefined,
        maxWidth:
          position && position.maxWidth > 0 ? `${position.maxWidth}px` : undefined,
        visibility: position ? "visible" : "hidden",
      }}
      className={cn(
        zIndexClass,
        !interactive && "pointer-events-none",
        "outline-none",
        className
      )}
    >
      {children}
    </div>,
    document.body
  );
};
