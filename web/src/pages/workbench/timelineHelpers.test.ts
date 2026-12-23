import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  assembleWorkbenchTimeline,
  clearStreamingReasoningExpanded,
  mergeLoadedMessages,
  promoteStreamingReasoningExpanded,
  resolveMessageReasoningContent,
  shouldRenderHistoryMessage,
  STREAMING_DRAFT_ID,
  toggleReasoningExpanded,
} from "./timelineHelpers.ts";

describe("workbench timelineHelpers", () => {
  it("filters empty non-streaming historical assistant messages while preserving attached tool groups", () => {
    assert.equal(
      shouldRenderHistoryMessage({ role: "assistant", content: "" }),
      false
    );
    assert.equal(
      shouldRenderHistoryMessage({ role: "assistant", content: "   \n\t " }),
      false
    );
    assert.equal(
      shouldRenderHistoryMessage({
        role: "assistant",
        content: "",
        reasoning_content: "   \n\t ",
      }),
      false
    );
    assert.equal(
      shouldRenderHistoryMessage({
        role: "assistant",
        content: "",
        reasoningContent: "正在定位 502",
      }),
      true
    );
    assert.equal(
      shouldRenderHistoryMessage({
        role: "assistant",
        content: "",
        reasoning_content: "通过 snake_case 历史回放思考",
      }),
      true
    );
    assert.equal(
      shouldRenderHistoryMessage({
        role: "assistant",
        content: "排查完成",
      }),
      true
    );
    assert.equal(
      shouldRenderHistoryMessage({ role: "tool", content: "stdout" }),
      false
    );

    const timeline = assembleWorkbenchTimeline(
      [
        {
          id: "m-user-1",
          role: "user",
          content: "检查 nginx",
          created_at: "2026-12-10T09:00:00Z",
        },
        {
          id: "m-assistant-tool-only",
          role: "assistant",
          content: "",
          created_at: "2026-12-10T09:00:01Z",
        },
        {
          id: "m-assistant-reasoning-only-tool",
          role: "assistant",
          content: "",
          reasoning_content: "先检查 nginx 配置语法与错误日志",
          created_at: "2026-12-10T09:00:03Z",
        },
        {
          id: "m-assistant-final",
          role: "assistant",
          content: "Nginx 配置正常。",
          reasoning_content: "所有检查均通过，可以汇总结论。",
          created_at: "2026-12-10T09:00:05Z",
        },
      ],
      [
        {
          id: "task-1",
          groupKey: "m-assistant-tool-only",
          messageId: "m-assistant-tool-only",
          createdAt: "2026-12-10T09:00:02Z",
        },
        {
          id: "task-2",
          groupKey: "m-assistant-reasoning-only-tool",
          messageId: "m-assistant-reasoning-only-tool",
          createdAt: "2026-12-10T09:00:04Z",
        },
      ],
      null
    );

    assert.deepEqual(
      timeline.map((item) => ({ kind: item.kind, id: item.id })),
      [
        { kind: "message", id: "m-user-1" },
        { kind: "tool_group", id: "group-m-assistant-tool-only" },
        { kind: "message", id: "m-assistant-reasoning-only-tool" },
        { kind: "tool_group", id: "group-m-assistant-reasoning-only-tool" },
        { kind: "message", id: "m-assistant-final" },
      ]
    );

    const reasoningOnlyItem = timeline[2];
    assert.equal(reasoningOnlyItem.kind, "message");
    if (reasoningOnlyItem.kind === "message") {
      assert.equal(reasoningOnlyItem.content, "");
      assert.equal(
        reasoningOnlyItem.reasoningContent,
        "先检查 nginx 配置语法与错误日志"
      );
    }

    const finalItem = timeline[4];
    assert.equal(finalItem.kind, "message");
    if (finalItem.kind === "message") {
      assert.equal(
        finalItem.reasoningContent,
        "所有检查均通过，可以汇总结论。"
      );
    }
  });

  it("preserves error-marked partial assistant messages and live streaming drafts", () => {
    const timeline = assembleWorkbenchTimeline(
      [
        {
          id: "m-err-partial",
          role: "assistant",
          content: "已采集到部分诊断信息...",
          created_at: "2026-12-10T09:01:00Z",
          isError: true,
          errorMessage: "upstream EOF",
        },
      ],
      [],
      {
        content: "",
        reasoning: "正在推理根因...",
        createdAt: "2026-12-10T09:01:10Z",
      }
    );

    assert.equal(timeline.length, 2);
    assert.equal(timeline[0].kind, "message");
    if (timeline[0].kind === "message") {
      assert.equal(timeline[0].isError, true);
      assert.equal(timeline[0].errorMessage, "upstream EOF");
    }
    assert.equal(timeline[1].kind, "message");
    if (timeline[1].kind === "message") {
      assert.equal(timeline[1].id, STREAMING_DRAFT_ID);
      assert.equal(timeline[1].isStreaming, true);
      assert.equal(timeline[1].content, "");
      assert.equal(timeline[1].reasoningContent, "正在推理根因...");
      assert.equal(timeline[1].createdAt, "2026-12-10T09:01:10Z");
    }
  });

  it("preserves manual reasoning expand/collapse state across streaming-to-finalized transitions", () => {
    // 1. Untouched draft stays default collapsed on finalize
    let expanded = promoteStreamingReasoningExpanded({}, "msg_untouched");
    assert.equal(Boolean(expanded["msg_untouched"]), false);

    // 2. User expands during streaming -> stays expanded after assistant_message finalizes
    expanded = toggleReasoningExpanded({}, STREAMING_DRAFT_ID);
    assert.equal(expanded[STREAMING_DRAFT_ID], true);
    expanded = promoteStreamingReasoningExpanded(expanded, "msg_step_1");
    assert.equal(expanded["msg_step_1"], true);
    assert.equal(STREAMING_DRAFT_ID in expanded, false);

    // 3. Subsequent step starts collapsed while msg_step_1 remains expanded
    assert.equal(Boolean(expanded[STREAMING_DRAFT_ID]), false);
    assert.equal(expanded["msg_step_1"], true);

    // 4. User expands then collapses during step 2 -> stays explicitly collapsed on finalize
    expanded = toggleReasoningExpanded(expanded, STREAMING_DRAFT_ID);
    expanded = toggleReasoningExpanded(expanded, STREAMING_DRAFT_ID);
    assert.equal(expanded[STREAMING_DRAFT_ID], false);
    expanded = promoteStreamingReasoningExpanded(expanded, "msg_step_2");
    assert.equal(expanded["msg_step_2"], false);
    assert.equal(expanded["msg_step_1"], true);

    // 5. Clear removes transient draft key without affecting finalized messages
    expanded = toggleReasoningExpanded(expanded, STREAMING_DRAFT_ID);
    expanded = clearStreamingReasoningExpanded(expanded);
    assert.equal(STREAMING_DRAFT_ID in expanded, false);
    assert.equal(expanded["msg_step_1"], true);

    // 6. Helper resolves non-empty reasoning from camelCase or snake_case
    assert.equal(resolveMessageReasoningContent({ reasoning_content: "  " }), undefined);
    assert.equal(
      resolveMessageReasoningContent({ reasoning_content: "snake" }),
      "snake"
    );
    assert.equal(
      resolveMessageReasoningContent({
        reasoningContent: "camel",
        reasoning_content: "snake",
      }),
      "camel"
    );
  });

  it("merges reloaded session messages without clobbering concurrent SSE messages (R-10)", () => {
    const requestStartedAtMs = 1000;
    const prev = [
      { id: "m-1", session_id: "sess_1", created_at: "2026-12-22T10:00:00Z", content: "old" },
      // Arrived via SSE BEFORE reload started and missing from server snapshot -> should be dropped.
      { id: "m-stale", session_id: "sess_1", created_at: "2026-12-22T10:00:01Z", content: "stale" },
      // Arrived via SSE AFTER reload started -> MUST be preserved!
      { id: "m-live-sse", session_id: "sess_1", created_at: "2026-12-22T10:00:05Z", content: "live" },
      // Different session -> MUST NOT bleed into sess_1.
      { id: "m-other", session_id: "sess_2", created_at: "2026-12-22T10:00:06Z", content: "other" },
    ];
    const loaded = [
      { id: "m-1", session_id: "sess_1", created_at: "2026-12-22T10:00:00Z", content: "updated-from-server" },
      { id: "m-2", session_id: "sess_1", created_at: "2026-12-22T10:00:02Z", content: "server-2" },
    ];
    const sseArrivalTimeByMessageId = new Map<string, number>([
      ["m-stale", 500],
      ["m-live-sse", 1200],
      ["m-other", 1300],
    ]);

    const merged = mergeLoadedMessages(prev, loaded, "sess_1", {
      requestStartedAtMs,
      sseArrivalTimeByMessageId,
    });
    assert.deepEqual(
      merged.map((m) => m.id),
      ["m-1", "m-2", "m-live-sse"]
    );
    assert.equal(merged[0].content, "updated-from-server");
  });

  it("preserves unconfirmed optimistic user messages across reload rehydration (R-10)", () => {
    const optimisticExplicit = {
      id: "opt-1",
      session_id: "sess_1",
      role: "user",
      content: "checking disk space",
      created_at: "2026-12-22T10:01:00Z",
      isOptimistic: true,
    };
    const optimisticLegacyId = {
      id: "msg-user-1734861660000",
      session_id: "sess_1",
      role: "user",
      content: "second pending prompt",
      created_at: "2026-12-22T10:01:05Z",
    };
    const optimisticOtherSession = {
      id: "msg-user-1734861660999",
      session_id: "sess_2",
      role: "user",
      content: "other session prompt",
      created_at: "2026-12-22T10:01:06Z",
      isOptimistic: true,
    };

    const merged = mergeLoadedMessages(
      [optimisticExplicit, optimisticLegacyId, optimisticOtherSession],
      [],
      "sess_1",
      {
        requestStartedAtMs: Date.now(),
        sseArrivalTimeByMessageId: new Map(),
      }
    );

    assert.deepEqual(
      merged.map((m) => m.id),
      ["opt-1", "msg-user-1734861660000"]
    );
  });
});
