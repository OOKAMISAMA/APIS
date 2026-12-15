import React, { useCallback, useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  ChevronLeft,
  ChevronRight,
  Download,
  ExternalLink,
  ImageOff,
  Maximize2,
  Minimize2,
  X,
  ZoomIn,
  ZoomOut,
} from "lucide-react";
import { cn } from "@/lib/utils";
import { formatFileSizeBytes } from "@/pages/workbench/imageUpload";

export interface LightboxImageItem {
  id: string;
  src: string;
  downloadUrl?: string;
  filename?: string;
  mimeType?: string;
  width?: number;
  height?: number;
  sizeBytes?: number;
}

export interface ImageLightboxProps {
  items: LightboxImageItem[];
  initialIndex: number;
  open: boolean;
  onClose: () => void;
}

type ZoomMode = "fit" | "actual";

const MIN_ZOOM_SCALE = 0.5;
const MAX_ZOOM_SCALE = 4;
const ZOOM_STEP = 0.25;

export const ImageLightbox: React.FC<ImageLightboxProps> = ({
  items,
  initialIndex,
  open,
  onClose,
}) => {
  const [activeIndex, setActiveIndex] = useState(0);
  const [zoomMode, setZoomMode] = useState<ZoomMode>("fit");
  const [zoomScale, setZoomScale] = useState(1);
  const [naturalSize, setNaturalSize] = useState<{
    width: number;
    height: number;
  } | null>(null);
  const [loadError, setLoadError] = useState(false);
  const [isDraggingPan, setIsDraggingPan] = useState(false);

  const stageRef = useRef<HTMLDivElement | null>(null);
  const dragStateRef = useRef<{
    active: boolean;
    pointerId: number;
    startX: number;
    startY: number;
    scrollLeft: number;
    scrollTop: number;
    moved: boolean;
  }>({
    active: false,
    pointerId: -1,
    startX: 0,
    startY: 0,
    scrollLeft: 0,
    scrollTop: 0,
    moved: false,
  });

  // Sync active index and reset zoom when opening or changing initialIndex
  useEffect(() => {
    if (!open) return;
    const clamped =
      items.length > 0
        ? Math.max(0, Math.min(initialIndex, items.length - 1))
        : 0;
    setActiveIndex(clamped);
    setZoomMode("fit");
    setZoomScale(1);
    setNaturalSize(null);
    setLoadError(false);
  }, [open, initialIndex, items.length]);

  const currentItem = items[activeIndex] ?? null;

  // Reset image-specific zoom/error when switching slides
  useEffect(() => {
    setZoomMode("fit");
    setZoomScale(1);
    setNaturalSize(
      currentItem?.width && currentItem?.height
        ? { width: currentItem.width, height: currentItem.height }
        : null
    );
    setLoadError(false);
    if (stageRef.current) {
      stageRef.current.scrollLeft = 0;
      stageRef.current.scrollTop = 0;
    }
  }, [currentItem?.id, currentItem?.src, currentItem?.width, currentItem?.height]);

  const canNavigate = items.length > 1;

  const goPrev = useCallback(() => {
    if (items.length <= 1) return;
    setActiveIndex((prev) => (prev - 1 + items.length) % items.length);
  }, [items.length]);

  const goNext = useCallback(() => {
    if (items.length <= 1) return;
    setActiveIndex((prev) => (prev + 1) % items.length);
  }, [items.length]);

  const toggleFitActual = useCallback(() => {
    setZoomMode((prev) => {
      const next: ZoomMode = prev === "fit" ? "actual" : "fit";
      setZoomScale(1);
      return next;
    });
  }, []);

  const stepZoom = useCallback((delta: number) => {
    setZoomMode("actual");
    setZoomScale((prev) => {
      const next = Math.round((prev + delta) * 100) / 100;
      return Math.max(MIN_ZOOM_SCALE, Math.min(MAX_ZOOM_SCALE, next));
    });
  }, []);

  // Keyboard shortcuts + body scroll lock
  useEffect(() => {
    if (!open) return undefined;

    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      } else if (e.key === "ArrowLeft") {
        e.preventDefault();
        goPrev();
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        goNext();
      } else if (e.key === "+" || e.key === "=") {
        e.preventDefault();
        stepZoom(ZOOM_STEP);
      } else if (e.key === "-") {
        e.preventDefault();
        stepZoom(-ZOOM_STEP);
      } else if (e.key === "0") {
        e.preventDefault();
        setZoomMode("fit");
        setZoomScale(1);
      } else if (e.key === "1") {
        e.preventDefault();
        setZoomMode("actual");
        setZoomScale(1);
      }
    };

    window.addEventListener("keydown", handleKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";

    return () => {
      window.removeEventListener("keydown", handleKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, onClose, goPrev, goNext, stepZoom]);

  const isActualOrZoomed = zoomMode === "actual";

  const handleStageWheel = (e: React.WheelEvent<HTMLDivElement>) => {
    if (e.ctrlKey || e.metaKey || zoomMode === "fit") {
      if (Math.abs(e.deltaY) < 4) return;
      e.preventDefault();
      stepZoom(e.deltaY < 0 ? ZOOM_STEP : -ZOOM_STEP);
    }
  };

  const handlePointerDown = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!isActualOrZoomed || e.button !== 0) return;
    const stage = stageRef.current;
    if (!stage) return;
    dragStateRef.current = {
      active: true,
      pointerId: e.pointerId,
      startX: e.clientX,
      startY: e.clientY,
      scrollLeft: stage.scrollLeft,
      scrollTop: stage.scrollTop,
      moved: false,
    };
    setIsDraggingPan(true);
    try {
      stage.setPointerCapture(e.pointerId);
    } catch {
      // Ignore synthetic events without active pointerId
    }
  };

  const handlePointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragStateRef.current;
    if (!drag.active) return;
    const stage = stageRef.current;
    if (!stage) return;
    const dx = e.clientX - drag.startX;
    const dy = e.clientY - drag.startY;
    if (Math.abs(dx) > 3 || Math.abs(dy) > 3) {
      drag.moved = true;
    }
    stage.scrollLeft = drag.scrollLeft - dx;
    stage.scrollTop = drag.scrollTop - dy;
  };

  const endPointerDrag = (e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragStateRef.current;
    if (!drag.active) return;
    drag.active = false;
    setIsDraggingPan(false);
    const stage = stageRef.current;
    if (stage) {
      try {
        if (stage.hasPointerCapture(e.pointerId)) {
          stage.releasePointerCapture(e.pointerId);
        }
      } catch {
        // Ignore
      }
    }
  };

  const handleStageClick = (e: React.MouseEvent<HTMLDivElement>) => {
    if (dragStateRef.current.moved) {
      dragStateRef.current.moved = false;
      return;
    }
    // Close only when clicking directly on the empty backdrop area around the image
    if (e.target === e.currentTarget) {
      onClose();
    }
  };

  if (!open || !currentItem || typeof document === "undefined") {
    return null;
  }

  const displayWidth = naturalSize?.width ?? currentItem.width ?? 0;
  const displayHeight = naturalSize?.height ?? currentItem.height ?? 0;
  const actualScaledW =
    displayWidth > 0 ? Math.round(displayWidth * zoomScale) : undefined;
  const actualScaledH =
    displayHeight > 0 ? Math.round(displayHeight * zoomScale) : undefined;
  const downloadHref = currentItem.downloadUrl || currentItem.src;
  const displayName = currentItem.filename?.trim() || `image-${activeIndex + 1}`;

  return createPortal(
    <div
      role="dialog"
      aria-modal="true"
      aria-label={`图片预览：${displayName}`}
      data-testid="image-lightbox"
      className="fixed inset-0 z-[80] flex flex-col bg-slate-950/85 backdrop-blur-sm dark:bg-black/90"
    >
      {/* Top Toolbar */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-b border-border/80 bg-card/95 px-3 py-2 text-foreground shadow-sm sm:px-4">
        <div className="flex min-w-0 items-center gap-2">
          <span
            data-testid="lightbox-page-indicator"
            className="shrink-0 rounded-md border border-border bg-muted px-2 py-0.5 font-mono text-xs font-medium text-foreground"
          >
            {activeIndex + 1} / {items.length}
          </span>
          <span
            title={displayName}
            className="min-w-0 truncate font-mono text-xs font-medium text-foreground"
          >
            {displayName}
          </span>
        </div>

        {/* Zoom Controls + Close */}
        <div className="flex shrink-0 items-center gap-1 sm:gap-1.5">
          <button
            type="button"
            onClick={() => stepZoom(-ZOOM_STEP)}
            disabled={isActualOrZoomed && zoomScale <= MIN_ZOOM_SCALE}
            aria-label="缩小"
            title="缩小 (-)"
            data-testid="lightbox-zoom-out-btn"
            className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg border border-border bg-background text-foreground transition-colors hover:bg-accent disabled:opacity-40 md:min-h-[34px] md:min-w-[34px]"
          >
            <ZoomOut className="h-4 w-4" />
          </button>

          <button
            type="button"
            onClick={toggleFitActual}
            data-testid="lightbox-zoom-mode-btn"
            title={
              zoomMode === "fit"
                ? "切换至 100% 原尺寸（可拖拽平移查看小字）"
                : "恢复适应屏幕"
            }
            className={cn(
              "inline-flex min-h-[44px] items-center justify-center gap-1 rounded-lg border px-2.5 text-xs font-medium transition-colors md:min-h-[34px]",
              zoomMode === "actual"
                ? "border-primary bg-primary/15 text-primary dark:text-blue-300"
                : "border-border bg-background text-foreground hover:bg-accent"
            )}
          >
            {zoomMode === "fit" ? (
              <>
                <Maximize2 className="h-3.5 w-3.5 shrink-0" />
                <span className="hidden sm:inline">100% 原尺寸</span>
                <span className="sm:hidden">100%</span>
              </>
            ) : (
              <>
                <Minimize2 className="h-3.5 w-3.5 shrink-0" />
                <span className="font-mono">
                  {Math.round(zoomScale * 100)}% · 适应屏幕
                </span>
              </>
            )}
          </button>

          <button
            type="button"
            onClick={() => stepZoom(ZOOM_STEP)}
            disabled={isActualOrZoomed && zoomScale >= MAX_ZOOM_SCALE}
            aria-label="放大"
            title="放大 (+)"
            data-testid="lightbox-zoom-in-btn"
            className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg border border-border bg-background text-foreground transition-colors hover:bg-accent disabled:opacity-40 md:min-h-[34px] md:min-w-[34px]"
          >
            <ZoomIn className="h-4 w-4" />
          </button>

          <button
            type="button"
            onClick={onClose}
            aria-label="关闭原图预览"
            title="关闭 (Esc)"
            data-testid="lightbox-close-btn"
            className="ml-1 inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg border border-border bg-background text-foreground transition-colors hover:border-rose-500/50 hover:bg-rose-500/15 hover:text-rose-600 dark:hover:text-rose-300 md:min-h-[34px] md:min-w-[34px]"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
      </div>

      {/* Main Viewport Stage */}
      <div className="relative flex min-h-0 flex-1 overflow-hidden">
        {/* Previous Slide Button */}
        {canNavigate && (
          <button
            type="button"
            onClick={(e) => {
              e.stopPropagation();
              goPrev();
            }}
            aria-label="上一张图片"
            data-testid="lightbox-prev-btn"
            className="absolute left-2 top-1/2 z-20 inline-flex min-h-[44px] min-w-[44px] -translate-y-1/2 items-center justify-center rounded-full border border-border/80 bg-card/90 text-foreground shadow-lg backdrop-blur transition-colors hover:bg-accent sm:left-4"
          >
            <ChevronLeft className="h-5 w-5" />
          </button>
        )}

        {/* Scrollable / Draggable Image Canvas */}
        <div
          ref={stageRef}
          data-testid="lightbox-stage"
          data-zoom-mode={zoomMode}
          onWheel={handleStageWheel}
          onPointerDown={handlePointerDown}
          onPointerMove={handlePointerMove}
          onPointerUp={endPointerDrag}
          onPointerCancel={endPointerDrag}
          onClick={handleStageClick}
          className={cn(
            "flex h-full w-full flex-1 select-none",
            isActualOrZoomed
              ? cn(
                  "overflow-auto p-4",
                  isDraggingPan ? "cursor-grabbing" : "cursor-grab"
                )
              : "items-center justify-center overflow-hidden p-4 sm:p-8"
          )}
        >
          {loadError ? (
            <div className="m-auto flex flex-col items-center gap-2 rounded-xl border border-border bg-card/95 px-6 py-5 text-center text-foreground shadow-lg">
              <ImageOff className="h-7 w-7 text-muted-foreground" />
              <div className="text-sm font-medium">原图加载失败</div>
              <div className="font-mono text-xs text-muted-foreground">
                {displayName}
              </div>
            </div>
          ) : (
            <div
              onClick={handleStageClick}
              className={cn(
                isActualOrZoomed
                  ? "m-auto inline-flex shrink-0 items-center justify-center"
                  : "flex max-h-full max-w-full items-center justify-center"
              )}
            >
              <img
                src={currentItem.src}
                alt={displayName}
                draggable={false}
                data-testid="lightbox-image"
                onLoad={(e) => {
                  const el = e.currentTarget;
                  if (el.naturalWidth > 0 && el.naturalHeight > 0) {
                    setNaturalSize({
                      width: el.naturalWidth,
                      height: el.naturalHeight,
                    });
                  }
                }}
                onError={() => setLoadError(true)}
                style={
                  isActualOrZoomed && actualScaledW && actualScaledH
                    ? {
                        width: `${actualScaledW}px`,
                        height: `${actualScaledH}px`,
                        maxWidth: "none",
                        maxHeight: "none",
                      }
                    : isActualOrZoomed
                      ? {
                          transform:
                            zoomScale !== 1
                              ? `scale(${zoomScale})`
                              : undefined,
                          transformOrigin: "top left",
                          maxWidth: "none",
                          maxHeight: "none",
                        }
                      : undefined
                }
                className={cn(
                  "rounded-md shadow-2xl",
                  isActualOrZoomed
                    ? "block shrink-0"
                    : "max-h-[calc(100dvh-140px)] max-w-full object-contain"
                )}
              />
            </div>
          )}
        </div>

        {/* Next Slide Button */}
        {canNavigate && (
          <button
            type="button"
            onClick={(e) => {
              e.stopPropagation();
              goNext();
            }}
            aria-label="下一张图片"
            data-testid="lightbox-next-btn"
            className="absolute right-2 top-1/2 z-20 inline-flex min-h-[44px] min-w-[44px] -translate-y-1/2 items-center justify-center rounded-full border border-border/80 bg-card/90 text-foreground shadow-lg backdrop-blur transition-colors hover:bg-accent sm:right-4"
          >
            <ChevronRight className="h-5 w-5" />
          </button>
        )}
      </div>

      {/* Bottom Metadata & Action Bar */}
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t border-border/80 bg-card/95 px-3 py-2 text-xs text-muted-foreground sm:px-4">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px]">
          {displayWidth > 0 && displayHeight > 0 && (
            <span>
              {displayWidth} × {displayHeight}
            </span>
          )}
          {typeof currentItem.sizeBytes === "number" &&
            currentItem.sizeBytes > 0 && (
              <span>{formatFileSizeBytes(currentItem.sizeBytes)}</span>
            )}
          {currentItem.mimeType && <span>{currentItem.mimeType}</span>}
          {isActualOrZoomed && (
            <span className="font-sans text-primary dark:text-blue-300">
              按住鼠标拖拽或滚动以平移查看细节
            </span>
          )}
        </div>

        <div className="flex items-center gap-1.5">
          <a
            href={downloadHref}
            target="_blank"
            rel="noopener noreferrer"
            data-testid="lightbox-open-tab-link"
            className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[32px]"
          >
            <ExternalLink className="h-3.5 w-3.5" />
            <span>新标签打开</span>
          </a>
          <a
            href={downloadHref}
            download={displayName}
            data-testid="lightbox-download-link"
            className="inline-flex min-h-[44px] items-center gap-1 rounded-lg border border-border bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-accent md:min-h-[32px]"
          >
            <Download className="h-3.5 w-3.5" />
            <span>下载原图</span>
          </a>
        </div>
      </div>
    </div>,
    document.body
  );
};
