import assert from "node:assert/strict";
import { describe, it } from "node:test";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import Markdown from "react-markdown";
import {
  buildSafeMarkdownComponents,
  formatBlockedImagePlaceholder,
  normalizeMarkdownInput,
  SAFE_MARKDOWN_REMARK_PLUGINS,
  sanitizeHref,
} from "./safeMarkdownCore.ts";

function renderMarkdown(
  content: string,
  options: { size?: "xs" | "sm"; highlightWarnings?: boolean } = {}
): string {
  const { size = "sm", highlightWarnings = false } = options;
  const components = buildSafeMarkdownComponents({ size, highlightWarnings });
  return renderToStaticMarkup(
    React.createElement(
      Markdown,
      {
        remarkPlugins: SAFE_MARKDOWN_REMARK_PLUGINS,
        urlTransform: (url: string) => sanitizeHref(url) ?? "",
        components,
      },
      normalizeMarkdownInput(content)
    )
  );
}

describe("SafeMarkdown AST pipeline & security rules", () => {
  it("preserves SELECT * and Cron wildcards without stripping asterisks or misfiring italics", () => {
    const md = [
      "SQL 查询对比：请检查 SELECT * FROM pg_stat_activity 和 SELECT * FROM pg_locks 的锁等待行数。",
      "Cron 表达式：0 * * * * root /usr/local/bin/rotate.sh",
    ].join("\n");

    const html = renderMarkdown(md);
    assert.ok(html.includes("SELECT * FROM pg_stat_activity 和 SELECT * FROM pg_locks"));
    assert.ok(html.includes("0 * * * * root /usr/local/bin/rotate.sh"));
    assert.equal(html.includes("<em>"), false);
  });

  it("renders nested 4-backtick fenced code blocks wrapping 3-backtick blocks intact", () => {
    const md = [
      "````markdown",
      "请在回复中使用如下命令模板：",
      "```bash",
      "systemctl status nginx --no-pager",
      "```",
      "执行后回报退出码。",
      "````",
    ].join("\n");

    const html = renderMarkdown(md);
    // Exactly one code block with language "markdown" (not "`markdown")
    const codeBlockMatches = html.match(/data-md-code-block="true"/g) ?? [];
    assert.equal(codeBlockMatches.length, 1);
    assert.ok(html.includes(">markdown<"));
    assert.equal(html.includes("`markdown"), false);
    assert.ok(html.includes("```bash"));
    assert.ok(html.includes("systemctl status nginx --no-pager"));
    assert.ok(html.includes("执行后回报退出码。"));
  });

  it("renders GFM wide tables inside an overflow-x-auto wrapper with alignment preserved", () => {
    const md = [
      "| 节点 ID | 状态 | CPU% |",
      "| :--- | :---: | ---: |",
      "| prod-web-01 | online | 87.4% |",
    ].join("\n");

    const html = renderMarkdown(md);
    assert.ok(html.includes('data-md-table-wrapper="true"'));
    assert.ok(html.includes("overflow-x-auto"));
    assert.ok(html.includes("<table"));
    assert.ok(html.includes("<thead"));
    assert.ok(html.includes("<tbody"));
    assert.ok(html.includes("text-align:center"));
    assert.ok(html.includes("text-align:right"));
    assert.ok(html.includes("prod-web-01"));
  });

  it("preserves multi-level nested lists, task lists, and ordered list numbering across embedded blocks", () => {
    const md = [
      "- 一级 A",
      "  - 二级 A-1",
      "    - 三级 A-1-a",
      "",
      "- [x] 已采集指标",
      "- [ ] 待重启服务",
      "",
      "1. 第一步：检查配置",
      "   - 子检查项",
      "   ```bash",
      "   nginx -t",
      "   ```",
      "   > 引用说明",
      "2. 第二步：重载服务",
      "3. 第三步：确认恢复",
    ].join("\n");

    const html = renderMarkdown(md);
    // Nested <ul> inside <li> (3 levels deep: 一级 A -> 二级 A-1 -> 三级 A-1-a)
    assert.ok(/一级 A[\s\S]*?<ul[\s\S]*?二级 A-1[\s\S]*?<ul[\s\S]*?三级 A-1-a/.test(html));
    // Task checkboxes rendered
    const checkboxMatches = html.match(/type="checkbox"/g) ?? [];
    assert.equal(checkboxMatches.length, 2);
    // Single <ol> containing all 3 ordered steps (numbering never resets to 1.)
    const olMatches = html.match(/<ol/g) ?? [];
    assert.equal(olMatches.length, 1);
    assert.ok(html.includes("第二步：重载服务"));
    assert.ok(html.includes("第三步：确认恢复"));
  });

  it("renders CJK characters directly adjacent to bold with Chinese quotes and parentheses cleanly", () => {
    const md = [
      "请检查**“高危操作”**记录",
      "注意**（关键参数）**变更",
      "**“高危操作”**：修改前请先备份。",
      "**注意**（详见下文）：不要跳过校验。",
    ].join("\n");

    const html = renderMarkdown(md);
    assert.ok(html.includes("请检查<strong"));
    assert.ok(html.includes(">“高危操作”</strong>记录"));
    assert.ok(html.includes("注意<strong"));
    assert.ok(html.includes(">（关键参数）</strong>变更"));
    assert.equal(html.includes("**"), false);
  });

  it("preserves single line breaks for ops key-value text without breaking tables, lists, or code blocks", () => {
    const md = [
      "Host: prod-web-01",
      "IP: 10.0.1.11",
      "Status: online",
      "",
      "| K | V |",
      "| --- | --- |",
      "| cpu | 80% |",
    ].join("\n");

    const html = renderMarkdown(md);
    assert.ok(html.includes("Host: prod-web-01<br/>"));
    assert.ok(html.includes("IP: 10.0.1.11<br/>"));
    assert.ok(html.includes("<table"));
  });

  it("escapes XSS payloads and angle-bracket ops text safely, and degrades dangerous link protocols to <span>", () => {
    const md = [
      "<script>window.__XSS_PWNED='script'</script>",
      "",
      '<img src=x onerror="window.__XSS_PWNED=1">',
      "",
      '<svg onload="alert(1)"><circle r="10"/></svg>',
      "",
      '<iframe src="javascript:alert(1)"></iframe>',
      "",
      "参数：<node-id>、<nil>、<stdout>、<configuration><property name=\"max_conn\">500</property></configuration>",
      "",
      "[js](javascript:alert(1))",
      "[mixed](JaVaScRiPt:alert(1))",
      "[entity](&#106;&#97;&#118;&#97;&#115;&#99;&#114;&#105;&#112;&#116;:alert(1))",
      "[data](data:text/html,<script>alert(1)</script>)",
      "[vb](vbscript:msgbox(1))",
      "[safe](https://example.com/docs)",
      "[mail](mailto:ops@example.com)",
    ].join("\n");

    const html = renderMarkdown(md);

    // Zero dangerous HTML elements
    assert.equal(/<script[\s>]/i.test(html), false);
    assert.equal(/<iframe[\s>]/i.test(html), false);
    assert.equal(/<img[\s>]/i.test(html), false);
    assert.equal(/<svg[\s>]/i.test(html), false);

    // Angle brackets preserved visibly as escaped text
    assert.ok(html.includes("&lt;node-id&gt;"));
    assert.ok(html.includes("&lt;nil&gt;"));
    assert.ok(html.includes("&lt;stdout&gt;"));
    assert.ok(html.includes("&lt;configuration&gt;"));
    assert.ok(html.includes("&lt;script&gt;window.__XSS_PWNED="));

    // Only the 2 safe links render as <a>, and both have target="_blank" + rel="noopener noreferrer"
    const anchorMatches = html.match(/<a\s[^>]*>/g) ?? [];
    assert.equal(anchorMatches.length, 2);
    for (const tag of anchorMatches) {
      assert.ok(tag.includes('target="_blank"'));
      assert.ok(tag.includes('rel="noopener noreferrer"'));
      assert.equal(tag.includes('href=""'), false);
    }

    // All 5 dangerous protocol links degraded to <span data-blocked-link="true">
    const blockedLinks = html.match(/data-blocked-link="true"/g) ?? [];
    assert.equal(blockedLinks.length, 5);

    // Direct sanitizeHref checks including control-character obfuscation
    assert.equal(sanitizeHref("java\tscript:alert(1)"), null);
    assert.equal(sanitizeHref("javascript:alert(1)"), null);
    assert.equal(sanitizeHref("JaVaScRiPt:alert(1)"), null);
    assert.equal(sanitizeHref("data:text/html,hi"), null);
    assert.equal(sanitizeHref("vbscript:msgbox(1)"), null);
    assert.equal(sanitizeHref("//evil.example/a"), null);
    assert.equal(sanitizeHref("https://nginx.org/en/docs/"), "https://nginx.org/en/docs/");
    assert.equal(sanitizeHref("http://10.0.0.1:8080/healthz"), "http://10.0.0.1:8080/healthz");
    assert.equal(sanitizeHref("mailto:ops@example.com"), "mailto:ops@example.com");
  });

  it("blocks remote Markdown images with zero <img> tags and read-only placeholder text", () => {
    const md = [
      "![tracker](https://example.com/pixel?leak=secret_token)",
      "![](/api/v1/leak-probe?leak=prod_db_password)",
    ].join("\n");

    const html = renderMarkdown(md);
    assert.equal(/<img[\s>]/i.test(html), false);
    const blockedImgs = html.match(/data-blocked-image="true"/g) ?? [];
    assert.equal(blockedImgs.length, 2);
    assert.ok(html.includes(formatBlockedImagePlaceholder("tracker")));
    assert.ok(html.includes(formatBlockedImagePlaceholder("")));
  });

  it("supports highlightWarnings in amber and keeps size='xs' H2 case-preserving without uppercase", () => {
    const md = [
      "## nginx.conf 核心路径",
      "- ⚠ 严禁直接重启服务",
      "",
      "禁止在高峰期执行全表扫描。",
      "",
      "> 切勿删除生产数据目录",
    ].join("\n");

    const htmlWithWarnings = renderMarkdown(md, {
      size: "xs",
      highlightWarnings: true,
    });
    assert.ok(htmlWithWarnings.includes("<h2"));
    assert.equal(htmlWithWarnings.includes("uppercase"), false);
    assert.ok(htmlWithWarnings.includes("nginx.conf 核心路径"));
    assert.ok(htmlWithWarnings.includes("text-amber-600"));
    assert.ok(htmlWithWarnings.includes("text-amber-700"));
    assert.ok(htmlWithWarnings.includes("border-amber-500"));

    const htmlNoWarnings = renderMarkdown(md, {
      size: "sm",
      highlightWarnings: false,
    });
    assert.equal(htmlNoWarnings.includes("amber-500"), false);
    assert.equal(htmlNoWarnings.includes("amber-600"), false);
  });
});
