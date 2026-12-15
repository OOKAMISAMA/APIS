import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  attachPortalPositionTrackers,
  computePortalPosition,
  isRectClippedByContainer,
  isRectHiddenOrOutsideViewport,
  resolveOverlayKeyAction,
  shouldDismissOnPointerDown,
  type ResizeObserverLike,
  type TrackerHost,
} from "./portal-position.ts";

describe("Portal positioning & boundary flipping", () => {
  it("opens below and end-aligned by default when space is sufficient", () => {
    const pos = computePortalPosition({
      triggerRect: {
        top: 318.8,
        right: 1239.2,
        bottom: 350.8,
        left: 1207.2,
        width: 32,
        height: 32,
      },
      contentSize: { width: 144, height: 73.6 },
      viewport: { width: 1280, height: 800 },
      preferredSide: "bottom",
      align: "end",
      sideOffset: 4,
      viewportPadding: 8,
    });

    assert.equal(pos.side, "bottom");
    assert.equal(pos.align, "end");
    assert.equal(pos.top, 355);
    assert.equal(pos.left, 1095);
  });

  it("flips upward (bottom -> top) when trigger is near the bottom of the viewport", () => {
    const pos = computePortalPosition({
      triggerRect: {
        top: 730,
        right: 1391,
        bottom: 762,
        left: 1359,
        width: 32,
        height: 32,
      },
      contentSize: { width: 144, height: 74 },
      viewport: { width: 1440, height: 800 },
      preferredSide: "bottom",
      align: "end",
      sideOffset: 4,
      viewportPadding: 8,
    });

    assert.equal(pos.side, "top");
    assert.equal(pos.top, 652); // 730 - 4 - 74
    assert.ok(pos.top + 74 <= 730 - 4);
  });

  it("flips downward (top -> bottom) when preferredSide is top near the top viewport edge", () => {
    const pos = computePortalPosition({
      triggerRect: {
        top: 20,
        right: 600,
        bottom: 44,
        left: 576,
        width: 24,
        height: 24,
      },
      contentSize: { width: 256, height: 72 },
      viewport: { width: 1280, height: 800 },
      preferredSide: "top",
      align: "center",
      sideOffset: 8,
      viewportPadding: 8,
    });

    assert.equal(pos.side, "bottom");
    assert.equal(pos.top, 52); // 44 + 8
    assert.equal(pos.align, "center");
    assert.equal(pos.left, 460); // 576 + (24 - 256) / 2
  });

  it("flips horizontal alignment (end -> start and start -> end) when overflowing edges", () => {
    // Near left edge with align="end" -> flips to "start"
    const flippedStart = computePortalPosition({
      triggerRect: {
        top: 60,
        right: 110,
        bottom: 96,
        left: 20,
        width: 90,
        height: 36,
      },
      contentSize: { width: 320, height: 200 },
      viewport: { width: 800, height: 800 },
      preferredSide: "bottom",
      align: "end",
      sideOffset: 6,
      viewportPadding: 8,
    });
    assert.equal(flippedStart.align, "start");
    assert.equal(flippedStart.left, 20);

    // Near right edge with align="start" -> flips to "end"
    const flippedEnd = computePortalPosition({
      triggerRect: {
        top: 60,
        right: 780,
        bottom: 96,
        left: 690,
        width: 90,
        height: 36,
      },
      contentSize: { width: 360, height: 220 },
      viewport: { width: 800, height: 800 },
      preferredSide: "bottom",
      align: "start",
      sideOffset: 6,
      viewportPadding: 8,
    });
    assert.equal(flippedEnd.align, "end");
    assert.equal(flippedEnd.left, 420); // 780 - 360
  });

  it("clamps coordinates strictly within viewport padding on narrow and short viewports", () => {
    const pos = computePortalPosition({
      triggerRect: {
        top: 120,
        right: 360,
        bottom: 156,
        left: 290,
        width: 70,
        height: 36,
      },
      contentSize: { width: 360, height: 280 },
      viewport: { width: 375, height: 320 },
      preferredSide: "bottom",
      align: "end",
      sideOffset: 6,
      viewportPadding: 8,
    });

    assert.equal(pos.maxWidth, 359); // 375 - 16
    assert.equal(pos.left, 8);
    assert.equal(pos.top, 32); // clamped to 320 - 8 - 280
  });

  it("matches trigger width when matchTriggerWidth is enabled (combobox listbox)", () => {
    const pos = computePortalPosition({
      triggerRect: {
        top: 520,
        right: 640,
        bottom: 556,
        left: 240,
        width: 400,
        height: 36,
      },
      contentSize: { width: 180, height: 224 },
      viewport: { width: 1280, height: 700 },
      preferredSide: "bottom",
      align: "start",
      sideOffset: 4,
      viewportPadding: 8,
      matchTriggerWidth: true,
    });

    assert.equal(pos.width, 400);
    assert.equal(pos.side, "top"); // spaceBelow=132 < 224, spaceAbove=508 > 132
    assert.equal(pos.top, 292); // 520 - 4 - 224
    assert.equal(pos.left, 240);
  });

  it("positions sidebar bottom and collapsed triggers upward without clipping left edge", () => {
    // Collapsed 68px sidebar bottom trigger (36x36 button centered at x=16..52, y=700..736)
    const collapsedPos = computePortalPosition({
      triggerRect: {
        top: 700,
        right: 52,
        bottom: 736,
        left: 16,
        width: 36,
        height: 36,
      },
      contentSize: { width: 160, height: 120 },
      viewport: { width: 1280, height: 800 },
      preferredSide: "top",
      align: "start",
      sideOffset: 6,
      viewportPadding: 8,
    });
    assert.equal(collapsedPos.side, "top");
    assert.equal(collapsedPos.align, "start");
    assert.equal(collapsedPos.top, 574); // 700 - 6 - 120
    assert.equal(collapsedPos.left, 16);

    // Top-right mobile/login compact trigger (44x44 at right edge of 390px viewport)
    const topRightPos = computePortalPosition({
      triggerRect: {
        top: 16,
        right: 374,
        bottom: 60,
        left: 330,
        width: 44,
        height: 44,
      },
      contentSize: { width: 160, height: 120 },
      viewport: { width: 390, height: 844 },
      preferredSide: "bottom",
      align: "end",
      sideOffset: 6,
      viewportPadding: 8,
    });
    assert.equal(topRightPos.side, "bottom");
    assert.equal(topRightPos.align, "end");
    assert.equal(topRightPos.top, 66); // 60 + 6
    assert.equal(topRightPos.left, 214); // 374 - 160
    assert.ok(topRightPos.left + 160 <= 390 - 8);
  });
});

describe("Portal visibility clipping & dismissal rules", () => {
  it("detects hidden triggers, out-of-viewport triggers, and ancestor clipping", () => {
    assert.equal(
      isRectHiddenOrOutsideViewport(
        { top: 0, right: 0, bottom: 0, left: 0, width: 0, height: 0 },
        { width: 1280, height: 800 }
      ),
      true
    );
    assert.equal(
      isRectHiddenOrOutsideViewport(
        { top: -40, right: 200, bottom: -8, left: 168, width: 32, height: 32 },
        { width: 1280, height: 800 }
      ),
      true
    );
    assert.equal(
      isRectClippedByContainer(
        { top: 200, right: 820, bottom: 232, left: 788, width: 32, height: 32 },
        { top: 100, right: 788, bottom: 600, left: 264, width: 524, height: 500 },
        { x: true, y: false }
      ),
      true
    );
    assert.equal(
      isRectClippedByContainer(
        { top: 200, right: 770, bottom: 232, left: 738, width: 32, height: 32 },
        { top: 100, right: 788, bottom: 600, left: 264, width: 524, height: 500 },
        { x: true, y: false }
      ),
      false
    );
  });

  it("dismisses on outside pointerdown, ignores content clicks, and ignores same-trigger pointerdown (no double-toggle flicker)", () => {
    const triggerNode = { id: "trigger" };
    const contentNode = { id: "menu" };
    const outsideNode = { id: "outside" };

    // Clicking outside -> dismiss
    assert.equal(
      shouldDismissOnPointerDown(
        outsideNode,
        (n) => n === contentNode,
        (n) => n === triggerNode
      ),
      true
    );

    // Clicking inside menu -> stay open
    assert.equal(
      shouldDismissOnPointerDown(
        contentNode,
        (n) => n === contentNode,
        (n) => n === triggerNode
      ),
      false
    );

    // Clicking same trigger button -> pointerdown does NOT close so onClick cleanly toggles open->false once
    assert.equal(
      shouldDismissOnPointerDown(
        triggerNode,
        (n) => n === contentNode,
        (n) => n === triggerNode
      ),
      false
    );
  });

  it("resolves Escape, Tab, and roving focus keyboard actions accurately", () => {
    assert.equal(
      resolveOverlayKeyAction("Escape", { closeOnEscape: true }),
      "close-escape"
    );
    assert.equal(
      resolveOverlayKeyAction("Escape", { closeOnEscape: false }),
      "none"
    );
    assert.equal(
      resolveOverlayKeyAction("Tab", { closeOnTab: true }),
      "close-tab"
    );
    assert.equal(
      resolveOverlayKeyAction("Tab", { closeOnTab: false }),
      "none"
    );
    assert.equal(
      resolveOverlayKeyAction("ArrowDown", { enableRovingFocus: true }),
      "focus-next"
    );
    assert.equal(
      resolveOverlayKeyAction("ArrowUp", { enableRovingFocus: true }),
      "focus-prev"
    );
    assert.equal(
      resolveOverlayKeyAction("Home", { enableRovingFocus: true }),
      "focus-first"
    );
    assert.equal(
      resolveOverlayKeyAction("End", { enableRovingFocus: true }),
      "focus-last"
    );
  });
});

describe("Portal scroll/resize/ResizeObserver lifecycle cleanup", () => {
  it("coalesces updates via rAF, ignores internal popover scroll, and fully cleans up listeners, ResizeObserver, and pending rAF", () => {
    const listeners = new Map<string, Set<(event?: unknown) => void>>();
    const pendingRafs = new Map<number, () => void>();
    const canceledRafIds: number[] = [];
    let nextRafId = 1;
    let updateCalls = 0;
    let observerObserved: unknown = null;
    let observerDisconnected = false;
    let triggerObserverCallback: (() => void) | null = null;

    const host: TrackerHost = {
      addEventListener(type, listener, options) {
        const key = `${type}:${Boolean(options)}`;
        if (!listeners.has(key)) listeners.set(key, new Set());
        listeners.get(key)!.add(listener);
      },
      removeEventListener(type, listener, options) {
        const key = `${type}:${Boolean(options)}`;
        listeners.get(key)?.delete(listener);
      },
      requestAnimationFrame(cb) {
        const id = nextRafId++;
        pendingRafs.set(id, cb);
        return id;
      },
      cancelAnimationFrame(id) {
        canceledRafIds.push(id);
        pendingRafs.delete(id);
      },
    };

    const contentEl = { id: "listbox" };
    const cleanup = attachPortalPositionTrackers({
      host,
      onUpdate: () => {
        updateCalls += 1;
      },
      isInternalScrollTarget: (target) => target === contentEl,
      observeTarget: contentEl,
      createResizeObserver: (cb): ResizeObserverLike => {
        triggerObserverCallback = cb;
        return {
          observe(target) {
            observerObserved = target;
          },
          disconnect() {
            observerDisconnected = true;
          },
        };
      },
    });

    assert.equal(listeners.get("scroll:true")?.size, 1);
    assert.equal(listeners.get("resize:false")?.size, 1);
    assert.equal(observerObserved, contentEl);

    // Internal scroll inside the popover/listbox itself must NOT schedule update
    for (const fn of listeners.get("scroll:true")!) {
      fn({ target: contentEl });
    }
    assert.equal(pendingRafs.size, 0);

    // External scroll + resize coalesce into a single rAF
    for (const fn of listeners.get("scroll:true")!) {
      fn({ target: { id: "modal-body" } });
    }
    for (const fn of listeners.get("resize:false")!) {
      fn();
    }
    assert.equal(pendingRafs.size, 1);
    assert.deepEqual(canceledRafIds, [1]);

    // Flush rAF -> runs onUpdate once
    for (const [id, cb] of Array.from(pendingRafs.entries())) {
      pendingRafs.delete(id);
      cb();
    }
    assert.equal(updateCalls, 1);

    // Schedule another update from ResizeObserver, then immediately close/unmount before rAF fires
    triggerObserverCallback!();
    assert.equal(pendingRafs.size, 1);
    const pendingBeforeCleanup = Array.from(pendingRafs.keys())[0];

    cleanup();

    assert.equal(listeners.get("scroll:true")?.size, 0);
    assert.equal(listeners.get("resize:false")?.size, 0);
    assert.equal(observerDisconnected, true);
    assert.ok(canceledRafIds.includes(pendingBeforeCleanup));
    assert.equal(pendingRafs.size, 0);
    assert.equal(updateCalls, 1);
  });
});
