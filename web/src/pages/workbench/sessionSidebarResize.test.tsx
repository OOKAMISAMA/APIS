import assert from "node:assert/strict";
import { describe, it } from "node:test";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { SessionSidebar } from "@/pages/workbench/components/SessionSidebar";
import { SessionSidebarResizer } from "@/pages/workbench/components/SessionSidebarResizer";
import { DEFAULT_SESSION_LIST_FILTERS } from "@/pages/workbench/searchHelpers";
import {
  clampSessionListWidth,
  getSessionListMaxWidth,
  parseStoredSessionListWidth,
  readSessionListWidth,
  resetSessionListWidth,
  SESSION_LIST_DEFAULT_WIDTH,
  SESSION_LIST_MAX_WIDTH,
  SESSION_LIST_MIN_WIDTH,
  SESSION_LIST_WIDTH_STORAGE_KEY,
  writeSessionListWidth,
} from "@/pages/workbench/sessionSidebarWidth";
import {
  startSidebarPointerDrag,
  type DragBodyLike,
  type PointerEventTargetLike,
} from "@/pages/workbench/useSessionSidebarResize";
import type { WorkbenchSessionItem } from "@/pages/workbench/types";

class MemoryStorage {
  private map = new Map<string, string>();
  getItem(key: string): string | null {
    return this.map.has(key) ? this.map.get(key)! : null;
  }
  setItem(key: string, value: string): void {
    this.map.set(key, value);
  }
}

class FakeEventTarget implements PointerEventTargetLike {
  listeners = new Map<string, Set<(event: PointerEvent) => void>>();

  addEventListener(type: string, listener: (event: PointerEvent) => void): void {
    if (!this.listeners.has(type)) {
      this.listeners.set(type, new Set());
    }
    this.listeners.get(type)!.add(listener);
  }

  removeEventListener(
    type: string,
    listener: (event: PointerEvent) => void
  ): void {
    this.listeners.get(type)?.delete(listener);
  }

  dispatch(type: string, event: Partial<PointerEvent> = {}): void {
    const handlers = Array.from(this.listeners.get(type) ?? []);
    for (const fn of handlers) {
      fn(event as PointerEvent);
    }
  }

  activeListenerCount(): number {
    let total = 0;
    for (const set of this.listeners.values()) {
      total += set.size;
    }
    return total;
  }
}

function createFakeBody(initialCursor = ""): {
  body: DragBodyLike;
  classes: Set<string>;
} {
  const classes = new Set<string>();
  const body: DragBodyLike = {
    classList: {
      add(token: string) {
        classes.add(token);
      },
      remove(token: string) {
        classes.delete(token);
      },
    },
    style: {
      cursor: initialCursor,
    },
  };
  return { body, classes };
}

function makeSession(
  overrides: Partial<WorkbenchSessionItem> = {}
): WorkbenchSessionItem {
  return {
    id: "sess_narrow",
    title: "超长排障会话标题：生产集群节点高频 OOM 与 Nginx 502 根因追踪",
    titleSource: "manual",
    llmProviderId: null,
    autoModeUntil: null,
    autoModeLevel: "smart_readonly",
    affinityEpoch: 0,
    affinityKey: "sess_narrow-e0",
    supportsAffinityRouting: false,
    promptFrozen: false,
    cacheStats: null,
    contextBudget: null,
    rollupState: null,
    createdAt: "2026-12-31T08:00:00Z",
    updatedAt: "2026-12-31T08:05:00Z",
    pendingApprovalsCount: 3,
    nodeCount: 2,
    forkedFromSessionId: "sess_root",
    forkedFromTitle: "原始会话",
    ...overrides,
  };
}

describe("Workbench session sidebar width clamping & dynamic bounds (#20)", () => {
  it("clamps candidate widths to [200, 460] when container is wide or unspecified", () => {
    assert.equal(clampSessionListWidth(120), SESSION_LIST_MIN_WIDTH);
    assert.equal(clampSessionListWidth(0), SESSION_LIST_MIN_WIDTH);
    assert.equal(clampSessionListWidth(-50), SESSION_LIST_MIN_WIDTH);
    assert.equal(clampSessionListWidth(200), 200);
    assert.equal(clampSessionListWidth(312.6), 313);
    assert.equal(clampSessionListWidth(460), 460);
    assert.equal(clampSessionListWidth(500), SESSION_LIST_MAX_WIDTH);
    assert.equal(clampSessionListWidth(9999), SESSION_LIST_MAX_WIDTH);
    assert.equal(clampSessionListWidth(Number.NaN), SESSION_LIST_DEFAULT_WIDTH);
    assert.equal(
      clampSessionListWidth(Number.POSITIVE_INFINITY),
      SESSION_LIST_DEFAULT_WIDTH
    );
  });

  it("enforces dynamic 40% container width cap with a 200px safety floor", () => {
    // 800 * 0.4 = 320
    assert.equal(getSessionListMaxWidth(800), 320);
    assert.equal(clampSessionListWidth(400, 800), 320);
    assert.equal(clampSessionListWidth(280, 800), 280);

    // 1400 * 0.4 = 560 -> capped at absolute 460
    assert.equal(getSessionListMaxWidth(1400), 460);
    assert.equal(clampSessionListWidth(520, 1400), 460);

    // 450 * 0.4 = 180 -> floored at 200 so min <= max
    assert.equal(getSessionListMaxWidth(450), 200);
    assert.equal(clampSessionListWidth(260, 450), 200);
    assert.equal(clampSessionListWidth(150, 450), 200);

    // Missing / invalid container width falls back to 460
    assert.equal(getSessionListMaxWidth(null), 460);
    assert.equal(getSessionListMaxWidth(undefined), 460);
    assert.equal(getSessionListMaxWidth(0), 460);
    assert.equal(getSessionListMaxWidth(-100), 460);
  });
});

describe("Workbench session sidebar localStorage persistence & resilience (#20)", () => {
  it("reads and writes valid widths using apis_workbench_session_list_width", () => {
    const storage = new MemoryStorage();
    assert.equal(readSessionListWidth(storage), SESSION_LIST_DEFAULT_WIDTH);

    assert.equal(writeSessionListWidth(340, storage), true);
    assert.equal(storage.getItem(SESSION_LIST_WIDTH_STORAGE_KEY), "340");
    assert.equal(readSessionListWidth(storage), 340);

    // Valid stored width clamps down when viewport container narrows to 800px (40% = 320)
    assert.equal(readSessionListWidth(storage, 800), 320);
  });

  it("falls back to default width for non-numeric, NaN, empty, or out-of-range stored values", () => {
    for (const bad of [
      null,
      undefined,
      "",
      "   ",
      "abc",
      "NaN",
      "Infinity",
      "240px",
      "-10",
      "0",
      "199",
      "461",
      "9999",
    ]) {
      assert.equal(
        parseStoredSessionListWidth(bad),
        SESSION_LIST_DEFAULT_WIDTH,
        `expected ${String(bad)} to fall back to default width`
      );
    }

    const storage = new MemoryStorage();
    storage.setItem(SESSION_LIST_WIDTH_STORAGE_KEY, "not-a-number");
    assert.equal(readSessionListWidth(storage), SESSION_LIST_DEFAULT_WIDTH);

    storage.setItem(SESSION_LIST_WIDTH_STORAGE_KEY, "888");
    assert.equal(readSessionListWidth(storage), SESSION_LIST_DEFAULT_WIDTH);
  });

  it("catches storage exceptions safely in restricted/incognito environments", () => {
    const throwingStorage = {
      getItem(): string | null {
        throw new Error("SecurityError: localStorage blocked");
      },
      setItem(): void {
        throw new Error("QuotaExceededError");
      },
    };

    assert.equal(
      readSessionListWidth(throwingStorage),
      SESSION_LIST_DEFAULT_WIDTH
    );
    assert.equal(writeSessionListWidth(300, throwingStorage), false);
    assert.equal(
      resetSessionListWidth(throwingStorage),
      SESSION_LIST_DEFAULT_WIDTH
    );
  });
});

describe("Workbench session sidebar pointer drag lifecycle & double-click reset (#20)", () => {
  it("tracks pointermove with 40% cap, toggles select-none, cleans up listeners, and persists on pointerup", () => {
    const target = new FakeEventTarget();
    const { body, classes } = createFakeBody("default");
    const storage = new MemoryStorage();
    const widths: number[] = [];
    let endedWith: number | null = null;
    let capturedId: number | null = null;
    let releasedId: number | null = null;

    startSidebarPointerDrag({
      startX: 240,
      startWidth: 240,
      pointerId: 7,
      getContainerWidth: () => 800, // dynamic cap = 320
      onWidthChange: (w) => widths.push(w),
      onDragEnd: (finalW) => {
        endedWith = finalW;
      },
      captureElement: {
        setPointerCapture(id) {
          capturedId = id;
        },
        releasePointerCapture(id) {
          releasedId = id;
        },
      },
      eventTarget: target,
      body,
      storage,
    });

    assert.equal(capturedId, 7);
    assert.equal(classes.has("select-none"), true);
    assert.equal(body.style.cursor, "col-resize");
    assert.ok(target.activeListenerCount() > 0);

    // Drag right by +60 -> 300
    target.dispatch("pointermove", { clientX: 300 });
    // Drag further right by +200 -> clamped to 320 (40% of 800)
    target.dispatch("pointermove", { clientX: 440 });
    // Drag left past min -> clamped to 200
    target.dispatch("pointermove", { clientX: 100 });
    // Drag back to 290
    target.dispatch("pointermove", { clientX: 290 });

    assert.deepEqual(widths, [300, 320, 200, 290]);
    // Must not persist until drag finishes
    assert.equal(storage.getItem(SESSION_LIST_WIDTH_STORAGE_KEY), null);

    target.dispatch("pointerup");

    assert.equal(endedWith, 290);
    assert.equal(releasedId, 7);
    assert.equal(classes.has("select-none"), false);
    assert.equal(body.style.cursor, "default");
    assert.equal(target.activeListenerCount(), 0);
    assert.equal(storage.getItem(SESSION_LIST_WIDTH_STORAGE_KEY), "290");
  });

  it("cleans up listeners and restores selection state on pointercancel", () => {
    const target = new FakeEventTarget();
    const { body, classes } = createFakeBody("");
    const storage = new MemoryStorage();

    startSidebarPointerDrag({
      startX: 240,
      startWidth: 240,
      getContainerWidth: () => 1200,
      onWidthChange: () => {},
      eventTarget: target,
      body,
      storage,
    });

    assert.equal(classes.has("select-none"), true);
    target.dispatch("pointermove", { clientX: 310 });
    target.dispatch("pointercancel");

    assert.equal(classes.has("select-none"), false);
    assert.equal(body.style.cursor, "");
    assert.equal(target.activeListenerCount(), 0);
    assert.equal(storage.getItem(SESSION_LIST_WIDTH_STORAGE_KEY), "310");
  });

  it("resets width to default and syncs localStorage on resizer double-click", () => {
    const storage = new MemoryStorage();
    writeSessionListWidth(380, storage);
    let currentWidth = readSessionListWidth(storage);
    assert.equal(currentWidth, 380);

    const handleDoubleClick = () => {
      currentWidth = resetSessionListWidth(storage, 1280);
    };

    const element = SessionSidebarResizer({
      width: currentWidth,
      maxWidth: 460,
      isResizing: false,
      onPointerDown: () => {},
      onDoubleClick: handleDoubleClick,
    }) as React.ReactElement<{
      onDoubleClick: () => void;
      role: string;
      "aria-orientation": string;
      "aria-valuenow": number;
      "data-testid": string;
      className: string;
    }>;

    assert.equal(element.props.role, "separator");
    assert.equal(element.props["aria-orientation"], "vertical");
    assert.equal(element.props["aria-valuenow"], 380);
    assert.equal(element.props["data-testid"], "workbench-session-resizer");
    assert.match(element.props.className, /\bhidden\b/);
    assert.match(element.props.className, /\blg:flex\b/);
    assert.match(element.props.className, /\bcursor-col-resize\b/);

    // Simulate double-click on the separator handle
    element.props.onDoubleClick();

    assert.equal(currentWidth, SESSION_LIST_DEFAULT_WIDTH);
    assert.equal(
      storage.getItem(SESSION_LIST_WIDTH_STORAGE_KEY),
      String(SESSION_LIST_DEFAULT_WIDTH)
    );
  });

  it("renders SessionSidebar cleanly at 200px minimum width with truncated title and non-overflowing actions/badges", () => {
    const session = makeSession();
    const html = renderToStaticMarkup(
      <SessionSidebar
        sessions={[session]}
        totalCount={1}
        hasMore={false}
        loadingList={false}
        loadingMore={false}
        filters={DEFAULT_SESSION_LIST_FILTERS}
        activeFilterCount={0}
        allNodes={[]}
        activeSessionId={session.id}
        onSelect={() => {}}
        onCreate={() => {}}
        onDelete={() => {}}
        onRename={() => {}}
        onAutoTitle={() => {}}
        autoTitlingSessionIds={new Set()}
        onUpdateFilters={() => {}}
        onResetFilters={() => {}}
        onLoadMore={() => {}}
        onOpenSearch={() => {}}
        mobileOpen={false}
        onCloseMobile={() => {}}
        desktopWidth={SESSION_LIST_MIN_WIDTH}
      />
    );

    assert.match(html, /data-testid="workbench-session-sidebar"/);
    assert.match(html, /data-width="200"/);
    assert.match(html, /style="width:200px"/);
    assert.match(html, /min-w-0 flex-1 truncate/);
    assert.match(html, /data-testid="session-fork-badge-sess_narrow"/);
    assert.match(html, /data-testid="session-item-actions-sess_narrow"/);
    assert.match(html, /data-testid="session-auto-title-btn-sess_narrow"/);
    assert.match(html, /data-testid="session-rename-btn-sess_narrow"/);
    assert.doesNotMatch(
      html,
      /w-\[74px\]/,
      "must not reserve an oversized permanent spacer that overflows at 200px width"
    );
  });
});
