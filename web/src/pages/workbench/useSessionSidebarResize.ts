import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type RefObject,
} from "react";
import {
  clampSessionListWidth,
  getSessionListMaxWidth,
  readSessionListWidth,
  resetSessionListWidth,
  SESSION_LIST_KEYBOARD_STEP,
  writeSessionListWidth,
} from "@/pages/workbench/sessionSidebarWidth";

export interface PointerEventTargetLike {
  addEventListener: (
    type: string,
    listener: (event: PointerEvent) => void
  ) => void;
  removeEventListener: (
    type: string,
    listener: (event: PointerEvent) => void
  ) => void;
}

export interface DragBodyLike {
  classList: {
    add: (token: string) => void;
    remove: (token: string) => void;
  };
  style: {
    cursor: string;
  };
}

export interface StartSidebarPointerDragOptions {
  startX: number;
  startWidth: number;
  pointerId?: number;
  getContainerWidth: () => number | null;
  onWidthChange: (width: number) => void;
  onDragEnd?: (finalWidth: number) => void;
  captureElement?: {
    setPointerCapture?: (pointerId: number) => void;
    releasePointerCapture?: (pointerId: number) => void;
  } | null;
  eventTarget?: PointerEventTargetLike | null;
  body?: DragBodyLike | null;
  storage?: Pick<Storage, "setItem"> | null;
}

/**
 * Begins an active pointer drag session with automatic text-selection suppression,
 * col-resize cursor lock, dynamic container-width clamping, and guaranteed cleanup
 * on pointerup / pointercancel / window blur / manual abort.
 */
export function startSidebarPointerDrag(
  options: StartSidebarPointerDragOptions
): () => void {
  const {
    startX,
    startWidth,
    pointerId,
    getContainerWidth,
    onWidthChange,
    onDragEnd,
    captureElement,
    storage,
  } = options;

  const target: PointerEventTargetLike | null =
    options.eventTarget !== undefined
      ? options.eventTarget
      : typeof window !== "undefined"
        ? (window as unknown as PointerEventTargetLike)
        : null;

  const body: DragBodyLike | null =
    options.body !== undefined
      ? options.body
      : typeof document !== "undefined"
        ? document.body
        : null;

  let currentWidth = clampSessionListWidth(startWidth, getContainerWidth());
  let finished = false;
  const previousCursor = body ? body.style.cursor : "";

  if (body) {
    body.classList.add("select-none");
    body.style.cursor = "col-resize";
  }

  if (typeof pointerId === "number" && captureElement?.setPointerCapture) {
    try {
      captureElement.setPointerCapture(pointerId);
    } catch {
      // Non-fatal in synthetic/unsupported pointer environments.
    }
  }

  const cleanup = (persist: boolean) => {
    if (finished) return;
    finished = true;

    if (target) {
      target.removeEventListener("pointermove", handlePointerMove);
      target.removeEventListener("pointerup", handlePointerFinish);
      target.removeEventListener("pointercancel", handlePointerFinish);
      target.removeEventListener("blur", handleWindowBlur);
    }

    if (body) {
      body.classList.remove("select-none");
      body.style.cursor = previousCursor;
    }

    if (
      typeof pointerId === "number" &&
      captureElement?.releasePointerCapture
    ) {
      try {
        captureElement.releasePointerCapture(pointerId);
      } catch {
        // Ignore if capture was already released.
      }
    }

    if (persist) {
      writeSessionListWidth(currentWidth, storage);
    }
    onDragEnd?.(currentWidth);
  };

  const handlePointerMove = (event: PointerEvent) => {
    if (finished) return;
    const deltaX = event.clientX - startX;
    const nextWidth = clampSessionListWidth(
      startWidth + deltaX,
      getContainerWidth()
    );
    if (nextWidth !== currentWidth) {
      currentWidth = nextWidth;
      onWidthChange(nextWidth);
    }
  };

  const handlePointerFinish = () => {
    cleanup(true);
  };

  const handleWindowBlur = () => {
    cleanup(true);
  };

  if (target) {
    target.addEventListener("pointermove", handlePointerMove);
    target.addEventListener("pointerup", handlePointerFinish);
    target.addEventListener("pointercancel", handlePointerFinish);
    target.addEventListener("blur", handleWindowBlur);
  }

  return () => cleanup(false);
}

export interface UseSessionSidebarResizeResult {
  width: number;
  maxWidth: number;
  isResizing: boolean;
  handlePointerDown: (event: ReactPointerEvent<HTMLDivElement>) => void;
  handleDoubleClick: () => void;
  handleKeyDown: (event: ReactKeyboardEvent<HTMLDivElement>) => void;
  resetWidth: () => void;
}

export function useSessionSidebarResize(
  containerRef: RefObject<HTMLElement>
): UseSessionSidebarResizeResult {
  const [width, setWidth] = useState<number>(() => readSessionListWidth());
  const [containerWidth, setContainerWidth] = useState<number | null>(null);
  const [isResizing, setIsResizing] = useState(false);

  const widthRef = useRef(width);
  widthRef.current = width;

  const activeDragAbortRef = useRef<(() => void) | null>(null);

  const getMeasuredContainerWidth = useCallback((): number | null => {
    const el = containerRef.current;
    if (!el) return null;
    const measured = el.clientWidth;
    return Number.isFinite(measured) && measured > 0 ? measured : null;
  }, [containerRef]);

  const syncBoundsWithContainer = useCallback(() => {
    const measured = getMeasuredContainerWidth();
    setContainerWidth(measured);
    if (measured !== null) {
      setWidth((prev) => {
        const clamped = clampSessionListWidth(prev, measured);
        widthRef.current = clamped;
        return clamped;
      });
    }
  }, [getMeasuredContainerWidth]);

  // Sync on mount, window resize, and container resize (e.g. AppShell sidebar collapse/expand)
  useEffect(() => {
    syncBoundsWithContainer();

    const handleResize = () => {
      syncBoundsWithContainer();
    };
    window.addEventListener("resize", handleResize);

    let observer: ResizeObserver | null = null;
    const node = containerRef.current;
    if (node && typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(() => {
        syncBoundsWithContainer();
      });
      observer.observe(node);
    }

    return () => {
      window.removeEventListener("resize", handleResize);
      observer?.disconnect();
    };
  }, [containerRef, syncBoundsWithContainer]);

  // Ensure drag listeners & body selection lock are always cleaned up on unmount
  useEffect(() => {
    return () => {
      activeDragAbortRef.current?.();
      activeDragAbortRef.current = null;
    };
  }, []);

  const handlePointerDown = useCallback(
    (event: ReactPointerEvent<HTMLDivElement>) => {
      if (event.pointerType === "mouse" && event.button !== 0) {
        return;
      }
      event.preventDefault();

      // Abort any stale drag before starting a fresh one
      activeDragAbortRef.current?.();

      const measured = getMeasuredContainerWidth();
      if (measured !== null) {
        setContainerWidth(measured);
      }

      setIsResizing(true);
      activeDragAbortRef.current = startSidebarPointerDrag({
        startX: event.clientX,
        startWidth: widthRef.current,
        pointerId: event.pointerId,
        captureElement: event.currentTarget,
        getContainerWidth: getMeasuredContainerWidth,
        onWidthChange: (nextWidth) => {
          widthRef.current = nextWidth;
          setWidth(nextWidth);
        },
        onDragEnd: () => {
          activeDragAbortRef.current = null;
          setIsResizing(false);
        },
      });
    },
    [getMeasuredContainerWidth]
  );

  const resetWidth = useCallback(() => {
    activeDragAbortRef.current?.();
    activeDragAbortRef.current = null;
    setIsResizing(false);

    const measured = getMeasuredContainerWidth();
    const nextWidth = resetSessionListWidth(undefined, measured);
    widthRef.current = nextWidth;
    setWidth(nextWidth);
  }, [getMeasuredContainerWidth]);

  const handleDoubleClick = useCallback(() => {
    resetWidth();
  }, [resetWidth]);

  const handleKeyDown = useCallback(
    (event: ReactKeyboardEvent<HTMLDivElement>) => {
      const measured = getMeasuredContainerWidth();
      if (event.key === "ArrowLeft") {
        event.preventDefault();
        const nextWidth = clampSessionListWidth(
          widthRef.current - SESSION_LIST_KEYBOARD_STEP,
          measured
        );
        widthRef.current = nextWidth;
        setWidth(nextWidth);
        writeSessionListWidth(nextWidth);
      } else if (event.key === "ArrowRight") {
        event.preventDefault();
        const nextWidth = clampSessionListWidth(
          widthRef.current + SESSION_LIST_KEYBOARD_STEP,
          measured
        );
        widthRef.current = nextWidth;
        setWidth(nextWidth);
        writeSessionListWidth(nextWidth);
      } else if (event.key === "Home") {
        event.preventDefault();
        resetWidth();
      }
    },
    [getMeasuredContainerWidth, resetWidth]
  );

  const maxWidth = getSessionListMaxWidth(containerWidth);

  return {
    width,
    maxWidth,
    isResizing,
    handlePointerDown,
    handleDoubleClick,
    handleKeyDown,
    resetWidth,
  };
}
