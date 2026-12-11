import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { renderToStaticMarkup } from "react-dom/server";
import {
  buildReasoningPanelId,
  renderReasoningPanelView,
} from "./reasoningPanelCore.ts";

describe("ReasoningPanel rendering, lazy mounting, accessibility, and XSS defense", () => {
  it("renders null when reasoning content is empty or whitespace-only", () => {
    const emptyEl = renderReasoningPanelView({
      id: "msg-empty",
      content: "   \n\t ",
      isThinking: false,
      isExpanded: true,
    });
    assert.equal(emptyEl, null);
  });

  it("defaults to compact collapsed button without mounting expanded content DOM (lazy rendering)", () => {
    const el = renderReasoningPanelView({
      id: "msg_hist_1",
      content: "SECRET_THINKING_BODY_NOT_MOUNTED_WHEN_COLLAPSED",
      isThinking: false,
      isExpanded: false,
    });
    assert.ok(el);
    const html = renderToStaticMarkup(el);

    assert.ok(html.includes('data-testid="reasoning-panel"'));
    assert.ok(html.includes('data-thinking="false"'));
    assert.ok(html.includes('data-expanded="false"'));
    assert.ok(html.includes("<button"));
    assert.ok(html.includes('type="button"'));
    assert.ok(html.includes('aria-expanded="false"'));
    assert.ok(
      html.includes(`aria-controls="${buildReasoningPanelId("msg_hist_1")}"`)
    );
    assert.ok(html.includes("思考过程"));

    // Strict lazy rendering: collapsed state must NOT mount panel container or reasoning body.
    assert.equal(html.includes('data-testid="reasoning-panel-content"'), false);
    assert.equal(
      html.includes("SECRET_THINKING_BODY_NOT_MOUNTED_WHEN_COLLAPSED"),
      false
    );
  });

  it("renders compact thinking indicator while streaming and keeps content lazily unmounted when collapsed", () => {
    const el = renderReasoningPanelView({
      id: "streaming-draft",
      content: "正在分析 502 错误日志...",
      isThinking: true,
      isExpanded: false,
    });
    assert.ok(el);
    const html = renderToStaticMarkup(el);

    assert.ok(html.includes('data-thinking="true"'));
    assert.ok(html.includes('aria-expanded="false"'));
    assert.ok(html.includes("思考中..."));
    assert.equal(html.includes('data-testid="reasoning-panel-content"'), false);
    assert.equal(html.includes("正在分析 502 错误日志"), false);
  });

  it("mounts scrollable guide-line content with SafeMarkdown (size='xs', highlightWarnings=false) and blocks XSS/external images when expanded", () => {
    const payload = [
      "1. 检查 `nginx -t` 输出",
      "- ⚠ 严禁直接删除配置（思考内不应高亮为警告色）",
      "",
      "<script>window.__REASONING_XSS=1</script>",
      "",
      '<img src="https://evil.example/pixel.png" onerror="window.__REASONING_XSS=2">',
      "",
      "[evil-js](javascript:alert(1))",
      "![leak-beacon](https://evil.example/beacon?secret=123)",
      "[safe-doc](https://nginx.org/en/docs/)",
    ].join("\n");

    const panelId = buildReasoningPanelId("msg_xss_1");
    const el = renderReasoningPanelView({
      id: "msg_xss_1",
      content: payload,
      isThinking: false,
      isExpanded: true,
    });
    assert.ok(el);
    const html = renderToStaticMarkup(el);

    assert.ok(html.includes('aria-expanded="true"'));
    assert.ok(html.includes(`aria-controls="${panelId}"`));
    assert.ok(html.includes(`id="${panelId}"`));
    assert.ok(html.includes('data-testid="reasoning-panel-content"'));
    assert.ok(html.includes("border-l-2"));
    assert.ok(html.includes("max-h-72"));
    assert.ok(html.includes("overflow-y-auto"));

    // highlightWarnings={false} => no amber warning highlight classes
    assert.equal(html.includes("amber-500"), false);
    assert.equal(html.includes("amber-600"), false);

    // XSS & external image blocking
    assert.equal(/<script[\s>]/i.test(html), false);
    assert.equal(/<img[\s>]/i.test(html), false);
    assert.ok(html.includes("&lt;script&gt;window.__REASONING_XSS=1&lt;/script&gt;"));
    assert.ok(html.includes('data-blocked-link="true"'));
    assert.ok(html.includes('data-blocked-image="true"'));
    assert.ok(html.includes("[已拦截外链图片: leak-beacon]"));
    assert.ok(html.includes('href="https://nginx.org/en/docs/"'));
    assert.ok(html.includes('rel="noopener noreferrer"'));
  });
});
