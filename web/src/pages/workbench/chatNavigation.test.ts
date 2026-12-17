import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  computeDistanceFromBottom,
  computeLeftTooltipPosition,
  computeNestedScrollIntoViewTop,
  computeTurnScrollTargetTop,
  createInitialScrollFollowState,
  createScrollSpyLock,
  extractConversationTurns,
  isScrollableContent,
  isScrollSpyLocked,
  normalizeTurnSummary,
  normalizeTurnTooltipText,
  reduceScrollFollowOnContentGrowth,
  reduceScrollFollowOnJumpToBottom,
  reduceScrollFollowOnScroll,
  reduceScrollFollowOnTurnJump,
  resolveActiveTurnId,
  resolveTimelineDeepLinkTarget,
  SCROLL_TO_BOTTOM_SHOW_THRESHOLD_PX,
  shouldShowConversationTimeline,
  type TimelineLikeItem,
} from "./chatNavigation.ts";

describe("workbench chatNavigation — turn extraction & timeline visibility", () => {
  it("extracts only user messages in chronological order, skipping assistant/system/tool_group", () => {
    const turns = extractConversationTurns([
      {
        kind: "message",
        id: "m-sys-0",
        role: "system",
        content: "— 已将节点 gw-01 加入本次排障 —",
      },
      {
        kind: "message",
        id: "m-u-1",
        role: "user",
        content: "  检查 app-01 的   5432 端口\n\n以及  PostgreSQL\t状态  ",
        createdAt: "2026-12-15T01:00:00Z",
      },
      {
        kind: "message",
        id: "m-a-1",
        role: "assistant",
        content: "正在检查...",
      },
      {
        kind: "tool_group",
        id: "group-1",
      },
      {
        kind: "message",
        id: "m-u-2",
        role: "user",
        content: "第一行问题说明\r\n\r\n第二行补充日志路径 /var/log/nginx/error.log\n第三行追踪上游连接",
        createdAt: "2026-12-15T01:05:00Z",
      },
    ]);

    assert.equal(turns.length, 2);
    assert.deepEqual(
      turns.map((t) => ({ id: t.id, index: t.index })),
      [
        { id: "m-u-1", index: 0 },
        { id: "m-u-2", index: 1 },
      ]
    );
    assert.equal(turns[0].summary, "检查 app-01 的 5432 端口 以及 PostgreSQL 状态");
    assert.equal(
      turns[0].fullText,
      "检查 app-01 的 5432 端口\n以及 PostgreSQL 状态"
    );
    assert.equal(
      turns[1].summary,
      "第一行问题说明 第二行补充日志路径 /var/log/nginx/error.log 第三行追踪上游连接"
    );
    assert.equal(
      turns[1].fullText,
      "第一行问题说明\n第二行补充日志路径 /var/log/nginx/error.log\n第三行追踪上游连接"
    );
  });

  it("handles empty, whitespace-only, and ultra-long multiline prompts safely", () => {
    assert.equal(normalizeTurnSummary("   \n\t  "), "（空白提问）");
    assert.equal(normalizeTurnTooltipText("\r\n   \n\t"), "（空白提问）");

    const veryLong = "排障上下文：".repeat(80);
    const turns = extractConversationTurns([
      { kind: "message", id: "u-long", role: "user", content: veryLong },
    ]);
    assert.equal(turns.length, 1);
    assert.equal(turns[0].summary, veryLong);
    assert.equal(turns[0].fullText, veryLong);
    assert.equal(turns[0].attachmentsCount, 0);
  });

  it("formats image-only, multi-image, and mixed text+image timeline summaries & tooltips", () => {
    const singleImageOnly = [
      { filename: "grafana-cpu-spike.png", width: 1920, height: 1080 },
    ];
    assert.equal(normalizeTurnSummary("", singleImageOnly), "[图片]");
    assert.equal(
      normalizeTurnTooltipText("", singleImageOnly),
      "[图片] grafana-cpu-spike.png (1920×1080)"
    );

    const multiImagesOnly = [
      { filename: "grafana.png", width: 1920, height: 1080 },
      { filename: "nginx-err.png", width: 1280, height: 720 },
      { filename: "top-cpu.png", width: 1440, height: 900 },
    ];
    assert.equal(normalizeTurnSummary("   ", multiImagesOnly), "[图片 ×3]");
    assert.equal(
      normalizeTurnTooltipText("   ", multiImagesOnly),
      "[图片 ×3] grafana.png 等 3 张截图"
    );

    // Mixed single image + text
    assert.equal(
      normalizeTurnSummary("帮我看下这个报错", singleImageOnly),
      "[图片] 帮我看下这个报错"
    );
    assert.equal(
      normalizeTurnTooltipText("帮我看下这个报错", singleImageOnly),
      "[图片] 帮我看下这个报错"
    );

    // Mixed multiple images + text
    assert.equal(
      normalizeTurnSummary("对比两张曲线图", multiImagesOnly.slice(0, 2)),
      "[图片 ×2] 对比两张曲线图"
    );
    assert.equal(
      normalizeTurnTooltipText("对比两张曲线图", multiImagesOnly.slice(0, 2)),
      "[图片 ×2] 对比两张曲线图"
    );

    // Extract turns preserves attachmentsCount
    const turns = extractConversationTurns([
      {
        kind: "message",
        id: "u-img-1",
        role: "user",
        content: "",
        attachments: singleImageOnly,
      },
      {
        kind: "message",
        id: "u-img-2",
        role: "user",
        content: "看下负载曲线",
        attachments: multiImagesOnly,
      },
    ]);
    assert.equal(turns.length, 2);
    assert.equal(turns[0].attachmentsCount, 1);
    assert.equal(turns[0].summary, "[图片]");
    assert.equal(turns[0].fullText, "[图片] grafana-cpu-spike.png (1920×1080)");
    assert.equal(turns[1].attachmentsCount, 3);
    assert.equal(turns[1].summary, "[图片 ×3] 看下负载曲线");
    assert.equal(turns[1].fullText, "[图片 ×3] 看下负载曲线");
  });

  it("hides timeline for empty/single-turn sessions, mobile viewports, or narrow chat areas", () => {
    // Empty & single-turn sessions -> hidden
    assert.equal(
      shouldShowConversationTimeline({
        turnCount: 0,
        containerWidth: 900,
        viewportWidth: 1440,
      }),
      false
    );
    assert.equal(
      shouldShowConversationTimeline({
        turnCount: 1,
        containerWidth: 900,
        viewportWidth: 1440,
      }),
      false
    );

    // 2+ turns on desktop wide container -> visible
    assert.equal(
      shouldShowConversationTimeline({
        turnCount: 2,
        containerWidth: 700,
        viewportWidth: 1440,
      }),
      true
    );

    // 2+ turns on 1280px laptop with all panels open (540px chat area) -> visible
    assert.equal(
      shouldShowConversationTimeline({
        turnCount: 5,
        containerWidth: 540,
        viewportWidth: 1280,
      }),
      true
    );

    // Narrow split window (< 520px container) -> hidden
    assert.equal(
      shouldShowConversationTimeline({
        turnCount: 5,
        containerWidth: 480,
        viewportWidth: 1280,
      }),
      false
    );

    // Mobile viewport (< 768px) -> hidden
    assert.equal(
      shouldShowConversationTimeline({
        turnCount: 5,
        containerWidth: 600,
        viewportWidth: 767,
      }),
      false
    );
  });
});

describe("workbench chatNavigation — ScrollSpy, lock window & positioning", () => {
  const anchors = [
    { id: "u1", top: 20 },
    { id: "u2", top: 620 },
    { id: "u3", top: 1380 },
    { id: "u4", top: 2150 },
    { id: "u5", top: 2700 },
  ];

  it("resolves active turn across top, middle, and bottom scroll positions", () => {
    // Empty anchors -> null
    assert.equal(
      resolveActiveTurnId([], { scrollTop: 0, scrollHeight: 800, clientHeight: 600 }),
      null
    );

    // Very top -> first turn
    assert.equal(
      resolveActiveTurnId(anchors, {
        scrollTop: 0,
        scrollHeight: 3000,
        clientHeight: 600,
      }),
      "u1"
    );

    // Scrolled to u2 (with 20px top offset -> scrollTop = 600, anchorY = 684)
    assert.equal(
      resolveActiveTurnId(anchors, {
        scrollTop: 600,
        scrollHeight: 3000,
        clientHeight: 600,
      }),
      "u2"
    );

    // Scrolled past u3 into its long assistant reply
    assert.equal(
      resolveActiveTurnId(anchors, {
        scrollTop: 1850,
        scrollHeight: 3000,
        clientHeight: 600,
      }),
      "u3"
    );

    // Scrolled all the way to the bottom where u5 (top=2700) is visible in viewport [2400..3000]
    assert.equal(
      resolveActiveTurnId(anchors, {
        scrollTop: 2400,
        scrollHeight: 3000,
        clientHeight: 600,
      }),
      "u5"
    );
  });

  it("honors click scroll lock to prevent mid-scroll highlight flicker, and releases after expiry", () => {
    const lock = createScrollSpyLock("u4", 1000, 1000);
    assert.equal(isScrollSpyLocked(lock, 1500), true);
    assert.equal(isScrollSpyLocked(lock, 2000), false);

    // Mid-scroll passing through u2 while locked to u4 -> stays u4
    assert.equal(
      resolveActiveTurnId(
        anchors,
        { scrollTop: 600, scrollHeight: 3000, clientHeight: 600 },
        { lock, nowMs: 1400 }
      ),
      "u4"
    );

    // Lock expired -> resolves normally to u2
    assert.equal(
      resolveActiveTurnId(
        anchors,
        { scrollTop: 600, scrollHeight: 3000, clientHeight: 600 },
        { lock, nowMs: 2100 }
      ),
      "u2"
    );

    // Lock targeting a turn removed after session switch -> ignores stale lock
    assert.equal(
      resolveActiveTurnId(
        anchors,
        { scrollTop: 600, scrollHeight: 3000, clientHeight: 600 },
        { lock: createScrollSpyLock("deleted-turn", 1000, 1000), nowMs: 1200 }
      ),
      "u2"
    );
  });

  it("clamps turn jump target scrollTop cleanly with top offset", () => {
    assert.equal(computeTurnScrollTargetTop(10, 2000, 20), 0);
    assert.equal(computeTurnScrollTargetTop(620, 2000, 20), 600);
    assert.equal(computeTurnScrollTargetTop(2500, 2000, 20), 2000);
  });

  it("computes nested list scrollTop to reveal active timeline item without overscrolling", () => {
    // Already visible inside [0..300] -> unchanged
    assert.equal(
      computeNestedScrollIntoViewTop({
        itemTop: 120,
        itemHeight: 32,
        listScrollTop: 0,
        listClientHeight: 300,
      }),
      0
    );

    // Below visible viewport -> centers active item
    assert.equal(
      computeNestedScrollIntoViewTop({
        itemTop: 420,
        itemHeight: 32,
        listScrollTop: 0,
        listClientHeight: 300,
      }),
      286
    );

    // Above visible viewport -> scrolls back up
    assert.equal(
      computeNestedScrollIntoViewTop({
        itemTop: 20,
        itemHeight: 32,
        listScrollTop: 250,
        listClientHeight: 300,
      }),
      0
    );
  });

  it("positions left-side tooltip adjacent to expanded card and clamps within viewport", () => {
    const pos = computeLeftTooltipPosition({
      rowRect: { top: 300, bottom: 332, left: 1020, right: 1250, width: 230, height: 32 },
      cardRect: { top: 180, bottom: 540, left: 1010, right: 1260, width: 250, height: 360 },
      tooltipSize: { width: 280, height: 56 },
      viewport: { width: 1440, height: 900 },
      gapPx: 10,
      viewportPaddingPx: 12,
      preferredMaxWidthPx: 340,
    });

    assert.equal(pos.left, 720); // 1010 - 10 - 280
    assert.equal(pos.top, 288); // 300 + (32 - 56) / 2
    assert.equal(pos.maxWidth, 340);

    // Tight left space + near top edge -> clamps safely inside viewport
    const clamped = computeLeftTooltipPosition({
      rowRect: { top: 6, bottom: 38, left: 260, right: 490, width: 230, height: 32 },
      cardRect: { top: 4, bottom: 400, left: 250, right: 500, width: 250, height: 396 },
      tooltipSize: { width: 320, height: 64 },
      viewport: { width: 800, height: 600 },
      gapPx: 10,
      viewportPaddingPx: 12,
      preferredMaxWidthPx: 340,
    });

    assert.equal(clamped.maxWidth, 228); // 250 - 10 - 12
    assert.equal(clamped.left, 12);
    assert.equal(clamped.top, 12);
  });
});

describe("workbench chatNavigation — scroll-to-bottom & streaming auto-follow", () => {
  it("computes distance from bottom and scrollability accurately", () => {
    assert.equal(
      computeDistanceFromBottom({ scrollTop: 400, scrollHeight: 1200, clientHeight: 600 }),
      200
    );
    assert.equal(
      computeDistanceFromBottom({ scrollTop: 700, scrollHeight: 1200, clientHeight: 600 }),
      0
    );
    assert.equal(
      isScrollableContent({ scrollTop: 0, scrollHeight: 604, clientHeight: 600 }),
      false
    );
    assert.equal(
      isScrollableContent({ scrollTop: 0, scrollHeight: 900, clientHeight: 600 }),
      true
    );
  });

  it("shows jump-to-bottom button past 140px threshold and hides when near bottom or non-scrollable", () => {
    let state = createInitialScrollFollowState();
    assert.equal(state.isFollowingBottom, true);
    assert.equal(state.showScrollToBottom, false);

    // User scrolls up 100px (below 140px threshold, not streaming) -> detached, button still hidden
    state = reduceScrollFollowOnScroll(
      state,
      { scrollTop: 1500, scrollHeight: 2200, clientHeight: 600 },
      { userScrolledUp: true, isStreamingActive: false }
    );
    assert.equal(state.isFollowingBottom, false);
    assert.equal(state.showScrollToBottom, false);

    // User scrolls up past 140px threshold (distance = 300px) -> button visible
    state = reduceScrollFollowOnScroll(
      state,
      { scrollTop: 1300, scrollHeight: 2200, clientHeight: 600 },
      { userScrolledUp: true, isStreamingActive: false }
    );
    assert.equal(state.isFollowingBottom, false);
    assert.equal(state.showScrollToBottom, true);
    assert.ok(300 > SCROLL_TO_BOTTOM_SHOW_THRESHOLD_PX);

    // User scrolls back within 48px of bottom -> re-attaches & hides button
    state = reduceScrollFollowOnScroll(
      state,
      { scrollTop: 1570, scrollHeight: 2200, clientHeight: 600 },
      { userScrolledUp: false, isStreamingActive: false }
    );
    assert.equal(state.isFollowingBottom, true);
    assert.equal(state.showScrollToBottom, false);
    assert.equal(state.hasUnreadUpdate, false);

    // Non-scrollable content (e.g. empty session) -> resets cleanly
    state = reduceScrollFollowOnScroll(
      { isFollowingBottom: false, showScrollToBottom: true, hasUnreadUpdate: true },
      { scrollTop: 0, scrollHeight: 500, clientHeight: 600 }
    );
    assert.deepEqual(state, createInitialScrollFollowState());
  });

  it("coordinates streaming auto-follow without fighting upward scroll and resumes on jump click", () => {
    // 1. User is following bottom while AI streams -> content growth triggers auto-scroll
    let state = createInitialScrollFollowState();
    const growthWhileFollowing = reduceScrollFollowOnContentGrowth(
      state,
      { scrollTop: 1400, scrollHeight: 2300, clientHeight: 600 },
      { isStreamingActive: true, hasNewContent: true }
    );
    assert.equal(growthWhileFollowing.shouldAutoScroll, true);
    assert.equal(growthWhileFollowing.nextState.isFollowingBottom, true);
    assert.equal(growthWhileFollowing.nextState.showScrollToBottom, false);
    state = growthWhileFollowing.nextState;

    // 2. User deliberately scrolls UP even 30px (within 48px attach threshold) while streaming -> immediately detaches & shows button
    state = reduceScrollFollowOnScroll(
      state,
      { scrollTop: 1670, scrollHeight: 2300, clientHeight: 600 },
      { userScrolledUp: true, isStreamingActive: true }
    );
    assert.equal(state.isFollowingBottom, false);
    assert.equal(state.showScrollToBottom, true);

    // 2b. User continues scrolling up 80px -> stays detached with button visible
    state = reduceScrollFollowOnScroll(
      state,
      { scrollTop: 1620, scrollHeight: 2300, clientHeight: 600 },
      { userScrolledUp: true, isStreamingActive: true }
    );
    assert.equal(state.isFollowingBottom, false);
    assert.equal(state.showScrollToBottom, true);

    // 3. More streaming chunks arrive -> DOES NOT auto-scroll, sets hasUnreadUpdate=true
    const growthWhileDetached = reduceScrollFollowOnContentGrowth(
      state,
      { scrollTop: 1620, scrollHeight: 2500, clientHeight: 600 },
      { isStreamingActive: true, hasNewContent: true }
    );
    assert.equal(growthWhileDetached.shouldAutoScroll, false);
    assert.equal(growthWhileDetached.nextState.isFollowingBottom, false);
    assert.equal(growthWhileDetached.nextState.showScrollToBottom, true);
    assert.equal(growthWhileDetached.nextState.hasUnreadUpdate, true);
    state = growthWhileDetached.nextState;

    // 4. User clicks Jump-to-Bottom -> restores auto-follow, clears unread, hides button
    state = reduceScrollFollowOnJumpToBottom();
    assert.deepEqual(state, {
      isFollowingBottom: true,
      showScrollToBottom: false,
      hasUnreadUpdate: false,
    });
  });

  it("updates follow state appropriately when jumping to a historical turn via timeline", () => {
    const away = reduceScrollFollowOnTurnJump(
      { scrollTop: 2400, scrollHeight: 3000, clientHeight: 600 },
      200
    );
    assert.equal(away.isFollowingBottom, false);
    assert.equal(away.showScrollToBottom, true);

    const nearBottom = reduceScrollFollowOnTurnJump(
      { scrollTop: 0, scrollHeight: 3000, clientHeight: 600 },
      2380
    );
    assert.equal(nearBottom.isFollowingBottom, true);
    assert.equal(nearBottom.showScrollToBottom, false);
  });
});

describe("workbench chatNavigation — deep-link target resolution (T-10)", () => {
  const sampleTimeline: ReadonlyArray<TimelineLikeItem> = [
    { kind: "message", id: "u-1", role: "user", content: "检查 nginx" },
    { kind: "message", id: "a-1", role: "assistant", content: "我来排查" },
    {
      kind: "tool_group",
      id: "tg-small",
      groupKey: "a-hidden-1",
      cards: [
        { id: "c-1", taskId: "exec-1" },
        { id: "c-2", taskId: "exec-2" },
      ],
    },
    { kind: "message", id: "u-2", role: "user", content: "继续排查上游" },
    {
      kind: "tool_group",
      id: "tg-compact",
      groupKey: "a-hidden-2",
      cards: [
        { id: "c-3", taskId: "exec-3" },
        { id: "c-4", taskId: "exec-4" },
        { id: "c-5", taskId: "exec-5" },
        { id: "c-6", taskId: "exec-6" },
      ],
    },
    { kind: "message", id: "a-2", role: "assistant", content: "根因已定位" },
  ];

  it("resolves direct user and assistant message deep links with enclosing turn ID", () => {
    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "message", messageId: "u-1" }),
      {
        found: true,
        domKind: "message",
        targetId: "u-1",
        needsGroupExpand: false,
        enclosingTurnId: "u-1",
      }
    );

    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "message", messageId: "a-2" }),
      {
        found: true,
        domKind: "message",
        targetId: "a-2",
        needsGroupExpand: false,
        enclosingTurnId: "u-2",
      }
    );
  });

  it("distinguishes normal (< 4 cards) vs compact (>= 4 cards) ToolCallGroup expansion", () => {
    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "execution", executionId: "exec-2" }),
      {
        found: true,
        domKind: "execution",
        targetId: "exec-2",
        needsGroupExpand: false,
        enclosingTurnId: "u-1",
      }
    );

    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "execution", executionId: "exec-5" }),
      {
        found: true,
        domKind: "execution",
        targetId: "exec-5",
        needsGroupExpand: true,
        enclosingTurnId: "u-2",
      }
    );
  });

  it("falls back to first execution card when messageId matches a hidden tool-call-only assistant groupKey", () => {
    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "message", messageId: "a-hidden-2" }),
      {
        found: true,
        domKind: "execution",
        targetId: "exec-3",
        needsGroupExpand: true,
        enclosingTurnId: "u-2",
      }
    );
  });

  it("returns found: false for missing message or execution IDs", () => {
    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "message", messageId: "missing" }),
      { found: false }
    );
    assert.deepEqual(
      resolveTimelineDeepLinkTarget(sampleTimeline, { kind: "execution", executionId: "missing" }),
      { found: false }
    );
  });
});
