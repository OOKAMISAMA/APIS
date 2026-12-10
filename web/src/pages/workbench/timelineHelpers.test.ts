import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  assembleWorkbenchTimeline,
  shouldRenderHistoryMessage,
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
        reasoningContent: "正在定位 502",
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
          id: "m-assistant-final",
          role: "assistant",
          content: "Nginx 配置正常。",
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
      ],
      null
    );

    assert.deepEqual(
      timeline.map((item) => ({ kind: item.kind, id: item.id })),
      [
        { kind: "message", id: "m-user-1" },
        { kind: "tool_group", id: "group-m-assistant-tool-only" },
        { kind: "message", id: "m-assistant-final" },
      ]
    );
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
        content: "正在重新生成...",
        reasoning: "",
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
      assert.equal(timeline[1].id, "streaming-draft");
      assert.equal(timeline[1].isStreaming, true);
      assert.equal(timeline[1].createdAt, "2026-12-10T09:01:10Z");
    }
  });
});
