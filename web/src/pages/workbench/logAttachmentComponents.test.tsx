import assert from "node:assert/strict";
import { describe, it } from "node:test";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import type { MessageAttachment } from "@/lib/api";
import { ChatComposer } from "@/pages/workbench/components/ChatComposer";
import { LogAttachmentCard } from "@/pages/workbench/components/LogAttachmentCard";
import { LogInspectCard } from "@/pages/workbench/components/LogInspectCard";
import { ToolCallGroup } from "@/pages/workbench/components/ToolCallGroup";
import type { DraftAttachment, ToolCardItem } from "@/pages/workbench/types";

function makeLogDraft(overrides: Partial<DraftAttachment> = {}): DraftAttachment {
  const file = new File(["ERROR test\n"], "alert_orcl.log", {
    type: "text/plain",
  });
  const att: MessageAttachment = {
    id: "att_log_draft_1",
    kind: "text_log",
    mime_type: "text/plain; charset=utf-8",
    filename: "alert_orcl.log",
    size_bytes: 4096,
    width: 0,
    height: 0,
    encoding: "gb18030",
    line_count: 180,
    redaction_count: 2,
    hydration_mode: "inline_full",
    url: "/api/v1/sessions/sess_1/attachments/att_log_draft_1",
  };
  return {
    localId: "draft-log-1",
    kind: "text_log",
    file,
    previewUrl: "",
    filename: "alert_orcl.log",
    mimeType: "text/plain",
    sizeBytes: 4096,
    width: 0,
    height: 0,
    encoding: "gb18030",
    lineCount: 180,
    redactionCount: 2,
    hydrationMode: "inline_full",
    status: "ready",
    attachment: att,
    ...overrides,
  };
}

function makeImageDraft(
  overrides: Partial<DraftAttachment> = {}
): DraftAttachment {
  const file = new File([new Uint8Array([1, 2, 3])], "screen.png", {
    type: "image/png",
  });
  const att: MessageAttachment = {
    id: "att_img_draft_1",
    kind: "image",
    mime_type: "image/png",
    filename: "screen.png",
    size_bytes: 20480,
    width: 1280,
    height: 720,
    url: "/api/v1/sessions/sess_1/attachments/att_img_draft_1",
  };
  return {
    localId: "draft-img-1",
    kind: "image",
    file,
    previewUrl: "blob:screen",
    filename: "screen.png",
    mimeType: "image/png",
    sizeBytes: 20480,
    width: 1280,
    height: 720,
    status: "ready",
    attachment: att,
    ...overrides,
  };
}

describe("Lane 4/5 workbench log attachment UI contracts", () => {
  it("ChatComposer allows log picker & sending log drafts on non-vision models while guarding image drafts", () => {
    const noop = () => {};

    // Case 1: Non-vision model with ready text_log draft -> enabled picker, enabled send, no vision warning
    const htmlLogOnly = renderToStaticMarkup(
      React.createElement(ChatComposer, {
        isRunning: false,
        boundNodeCount: 0,
        supportsVision: false,
        activeProviderLabel: "DeepSeek (deepseek-chat)",
        draftAttachments: [makeLogDraft()],
        onAddFiles: noop,
        onRemoveDraft: noop,
        onRetryDraft: noop,
        onSend: noop,
        onAbort: noop,
      })
    );

    assert.ok(
      htmlLogOnly.includes('data-testid="composer-image-picker-btn"'),
      "unified attachment picker button should render"
    );
    assert.ok(
      !htmlLogOnly.includes('data-testid="composer-image-picker-btn" disabled=""') &&
        !/<button[^>]*disabled=""[^>]*data-testid="composer-image-picker-btn"/.test(
          htmlLogOnly
        ),
      "attachment picker must stay enabled on non-vision models for log upload"
    );
    assert.ok(
      htmlLogOnly.includes('accept=".log,.txt,') &&
        !htmlLogOnly.includes('accept="image/png,'),
      "non-vision accept attribute should target log files only"
    );
    assert.ok(
      !/<button[^>]*disabled=""[^>]*data-testid="workbench-send-btn"/.test(
        htmlLogOnly
      ),
      "send button must stay enabled when only ready log drafts are queued on non-vision model"
    );
    assert.equal(
      htmlLogOnly.includes("当前模型不支持图片输入"),
      false,
      "hasVisionMismatch must NOT trigger for text_log drafts"
    );
    assert.equal(
      htmlLogOnly.includes('data-testid="composer-vision-privacy-hint"'),
      false,
      "pixel privacy hint should be hidden when no image draft is queued"
    );
    assert.ok(
      htmlLogOnly.includes("overflow-x-auto") && htmlLogOnly.includes("h-11"),
      "draft strip must stay single-row horizontally scrollable with compact <=48px chip height"
    );

    // Case 2: Non-vision model with ready image draft -> shows mismatch alert, disables send, shows pixel privacy hint
    const htmlWithImg = renderToStaticMarkup(
      React.createElement(ChatComposer, {
        isRunning: false,
        boundNodeCount: 1,
        supportsVision: false,
        draftAttachments: [makeImageDraft()],
        onAddFiles: noop,
        onRemoveDraft: noop,
        onRetryDraft: noop,
        onSend: noop,
        onAbort: noop,
      })
    );

    assert.ok(htmlWithImg.includes("当前模型不支持图片输入"));
    assert.ok(
      /<button[^>]*disabled=""[^>]*data-testid="workbench-send-btn"/.test(
        htmlWithImg
      ),
      "send button must remain disabled when an image draft is queued on a non-vision model"
    );
    assert.ok(htmlWithImg.includes('data-testid="composer-vision-privacy-hint"'));
  });

  it("ChatComposer unlocks draft input & attachment picker while isRunning && hasPendingApprovals", () => {
    const noop = () => {};
    const html = renderToStaticMarkup(
      React.createElement(ChatComposer, {
        isRunning: true,
        pendingApprovalsCount: 2,
        boundNodeCount: 1,
        supportsVision: false,
        draftAttachments: [],
        onAddFiles: noop,
        onRemoveDraft: noop,
        onRetryDraft: noop,
        onSend: noop,
        onAbort: noop,
      })
    );

    assert.ok(html.includes('data-testid="composer-pending-approval-hint"'));
    assert.ok(
      !/<textarea[^>]*disabled=""/.test(html),
      "textarea must stay unlocked during pending approvals for draft editing & Paste-to-File"
    );
    assert.ok(
      !/<button[^>]*disabled=""[^>]*data-testid="composer-image-picker-btn"/.test(
        html
      ),
      "attachment picker must stay unlocked during pending approvals for pre-uploading logs"
    );
    assert.ok(
      html.includes('data-testid="workbench-abort-btn"'),
      "running state must render abort button rather than allowing premature send"
    );
    assert.equal(html.includes('data-testid="workbench-send-btn"'), false);
  });

  it("LogAttachmentCard renders encoding conversion, redaction, and hydration mode badges cleanly", () => {
    const digestHtml = renderToStaticMarkup(
      React.createElement(LogAttachmentCard, {
        attachment: {
          id: "att_digest_1",
          kind: "text_log",
          mime_type: "text/plain; charset=utf-8",
          filename: "alert_orcl.log",
          size_bytes: 1_843_200,
          width: 0,
          height: 0,
          encoding: "gb18030",
          line_count: 14280,
          redaction_count: 4,
          hydration_mode: "digest_tool",
          url: "/api/v1/sessions/s1/attachments/att_digest_1",
        },
      })
    );

    assert.ok(digestHtml.includes("alert_orcl.log"));
    assert.ok(digestHtml.includes("14,280 行"));
    assert.ok(digestHtml.includes("GB18030→UTF-8"));
    assert.ok(digestHtml.includes("已脱敏 4 处"));
    assert.ok(digestHtml.includes("摘要 · AI可按需检索"));
    assert.ok(digestHtml.includes("min-h-[44px]"));

    const inlineHtml = renderToStaticMarkup(
      React.createElement(LogAttachmentCard, {
        attachment: {
          id: "att_inline_1",
          kind: "text_log",
          mime_type: "text/plain; charset=utf-8",
          filename: "small.log",
          size_bytes: 1024,
          width: 0,
          height: 0,
          encoding: "utf-8",
          line_count: 30,
          redaction_count: 0,
          hydration_mode: "inline_full",
          url: "/api/v1/sessions/s1/attachments/att_inline_1",
        },
      })
    );

    assert.ok(inlineHtml.includes("全文已加载"));
    assert.equal(inlineHtml.includes("→UTF-8"), false);
    assert.equal(inlineHtml.includes("已脱敏"), false);
  });

  it("LogInspectCard & ToolCallGroup render search metadata, truncation, drawer action, and mixed tool separation", () => {
    const inspectCard: ToolCardItem = {
      id: "log-inspect-call_1",
      taskId: "log-inspect-call_1",
      toolCallId: "call_1",
      toolName: "inspect_log_attachment",
      logInspectCard: {
        toolName: "inspect_log_attachment",
        toolCallId: "call_1",
        attachmentId: "att_alert_1",
        filename: "alert_orcl.log",
        action: "search",
        query: "ORA-01555",
        startLine: 1204,
        endLine: 14190,
        matchCount: 6,
        truncated: true,
        durationMs: 12,
        status: "completed",
      },
      sessionId: "sess_1",
      messageId: "msg_asst_1",
      groupKey: "msg_asst_1",
      nodeId: "",
      originalCommand: "",
      finalCommand: "",
      riskLevel: "L1",
      triggerType: "l1_auto",
      status: "success",
      exitCode: null,
      outputText: "",
      truncated: true,
      durationMs: 12,
      createdAt: "2026-12-28T10:00:00Z",
      isPendingApproval: false,
    };

    const cmdCard: ToolCardItem = {
      id: "exec_1",
      taskId: "exec_1",
      toolName: "execute_command",
      sessionId: "sess_1",
      messageId: "msg_asst_1",
      groupKey: "msg_asst_1",
      nodeId: "node_1",
      originalCommand: "uptime",
      finalCommand: "uptime",
      riskLevel: "L1",
      triggerType: "l1_auto",
      status: "success",
      exitCode: 0,
      outputText: "up 10 days",
      truncated: false,
      durationMs: 42,
      createdAt: "2026-12-28T10:00:01Z",
      isPendingApproval: false,
    };

    const cardHtml = renderToStaticMarkup(
      React.createElement(LogInspectCard, {
        card: inspectCard,
        onOpenLogPreviewById: () => {},
      })
    );
    assert.ok(cardHtml.includes("alert_orcl.log"));
    assert.ok(cardHtml.includes("ORA-01555"));
    assert.ok(cardHtml.includes("L1204–L14190"));
    assert.ok(cardHtml.includes("命中 6 处"));
    assert.ok(cardHtml.includes("已截断"));
    assert.ok(cardHtml.includes("12ms"));
    assert.ok(cardHtml.includes("查看日志"));
    assert.ok(cardHtml.includes("min-h-[44px]"));

    const groupHtml = renderToStaticMarkup(
      React.createElement(ToolCallGroup, {
        groupId: "msg_asst_1",
        cards: [inspectCard, cmdCard],
        nodeById: {},
        onSubmitApproval: async () => {},
        onCancelTask: async () => {},
        onOpenLogPreviewById: () => {},
      })
    );

    assert.ok(groupHtml.includes('data-testid="log-inspect-cards-group-msg_asst_1"'));
    assert.ok(groupHtml.includes('data-layout-mode="single"'));
    assert.equal(
      groupHtml.includes("并发执行组"),
      false,
      "inspect_log_attachment must NOT be counted as a concurrent shell command"
    );
  });
});
