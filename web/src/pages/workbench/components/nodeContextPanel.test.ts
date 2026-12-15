import assert from "node:assert/strict";
import { describe, it } from "node:test";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import {
  buildNodeContextContentId,
  createInitialNodeContextExpandState,
  extractNodeContextWarningLines,
  formatWarningPreviewLine,
  isNodeContextExpanded,
  renderNodeContextDisclosureView,
  setNodeContextExpanded,
  summarizeNodeContext,
  toggleNodeContextExpanded,
} from "./nodeContextPanelCore.ts";

function renderDisclosureHtml(opts: {
  nodeId: string;
  surface: "desktop" | "mobile";
  nodeContext: string;
  expanded: boolean;
  editing?: boolean;
}): string {
  const el = renderNodeContextDisclosureView({
    nodeId: opts.nodeId,
    surface: opts.surface,
    nodeContext: opts.nodeContext,
    expanded: opts.expanded,
    editing: Boolean(opts.editing),
    onToggle: () => {},
    onStartEdit: () => {},
    renderChevron: (isOpen) =>
      React.createElement("span", { "data-chevron": isOpen ? "down" : "right" }),
    renderFileIcon: () => React.createElement("span", { "data-icon": "file" }),
    renderWarningIcon: () =>
      React.createElement("span", { "data-icon": "warn" }),
    renderEditIcon: () => React.createElement("span", { "data-icon": "edit" }),
    editorSlot: React.createElement("textarea", {
      "data-testid": "mock-editor",
    }),
  });
  return renderToStaticMarkup(el);
}

describe("NodeContextPanel default collapse & session-isolated state", () => {
  it("defaults every node context to collapsed even when warning keywords exist", () => {
    const state = createInitialNodeContextExpandState("sess_a");
    assert.equal(isNodeContextExpanded(state, "sess_a", "node_prod_01"), false);

    const ctx = "## 服务清单\n- Nginx 80/443\n- ⚠ 严禁在业务高峰期直接重启数据库";
    const expanded = isNodeContextExpanded(state, "sess_a", "node_prod_01");
    const html = renderDisclosureHtml({
      nodeId: "node_prod_01",
      surface: "desktop",
      nodeContext: ctx,
      expanded,
    });

    const expectedControlId = buildNodeContextContentId("desktop", "node_prod_01");
    assert.ok(html.includes('data-testid="toggle-node-context-node_prod_01"'));
    assert.ok(html.includes('aria-expanded="false"'));
    assert.ok(html.includes(`aria-controls="${expectedControlId}"`));
    assert.ok(html.includes('data-chevron="right"'));
    assert.ok(html.includes("已填写 · "));
    assert.ok(
      html.includes('data-testid="node-context-warning-preview-node_prod_01"')
    );
    // Warning preview strips duplicate leading "- ⚠ " marker while preserving full body text.
    assert.ok(html.includes("严禁在业务高峰期直接重启数据库"));
    assert.equal(html.includes("- ⚠ 严禁"), false);
    assert.equal(
      formatWarningPreviewLine("  - ⚠ 严禁在业务高峰期直接重启数据库"),
      "严禁在业务高峰期直接重启数据库"
    );
    assert.equal(
      html.includes('data-testid="node-context-body-node_prod_01"'),
      false
    );
    assert.equal(html.includes("Nginx 80/443"), false);
  });

  it("mounts body with aria-expanded=true when manually expanded and hides collapsed warning bar", () => {
    let state = createInitialNodeContextExpandState("sess_a");
    state = toggleNodeContextExpanded(state, "sess_a", "node_prod_01");
    assert.equal(isNodeContextExpanded(state, "sess_a", "node_prod_01"), true);

    const ctx = "## 服务清单\n- Nginx 80/443\n- ⚠ 严禁在业务高峰期直接重启数据库";
    const html = renderDisclosureHtml({
      nodeId: "node_prod_01",
      surface: "desktop",
      nodeContext: ctx,
      expanded: isNodeContextExpanded(state, "sess_a", "node_prod_01"),
    });

    const expectedControlId = buildNodeContextContentId("desktop", "node_prod_01");
    assert.ok(html.includes('aria-expanded="true"'));
    assert.ok(html.includes('data-chevron="down"'));
    assert.ok(html.includes(`id="${expectedControlId}"`));
    assert.ok(html.includes('data-testid="node-context-body-node_prod_01"'));
    assert.ok(html.includes("Nginx 80/443"));
    assert.equal(
      html.includes('data-testid="node-context-warning-preview-node_prod_01"'),
      false
    );
  });

  it("isolates expand state across sessions without flash on session switch", () => {
    let state = createInitialNodeContextExpandState("sess_a");
    state = toggleNodeContextExpanded(state, "sess_a", "node_1");
    assert.equal(isNodeContextExpanded(state, "sess_a", "node_1"), true);
    assert.equal(isNodeContextExpanded(state, "sess_a", "node_2"), false);

    // Switching to sess_b immediately evaluates to collapsed without waiting for effect.
    assert.equal(isNodeContextExpanded(state, "sess_b", "node_1"), false);

    // Mutating in sess_b drops previous session map cleanly.
    state = setNodeContextExpanded(state, "sess_b", "node_2", true);
    assert.equal(isNodeContextExpanded(state, "sess_b", "node_2"), true);
    assert.equal(isNodeContextExpanded(state, "sess_b", "node_1"), false);
    assert.equal(isNodeContextExpanded(state, "sess_a", "node_1"), false);

    // Toggling off in sess_b collapses cleanly.
    state = toggleNodeContextExpanded(state, "sess_b", "node_2");
    assert.equal(isNodeContextExpanded(state, "sess_b", "node_2"), false);
  });

  it("summarizes empty vs filled node context and supports mobile surface controls", () => {
    const empty = summarizeNodeContext("   \n ");
    assert.equal(empty.hasContent, false);
    assert.equal(empty.charCount, 0);
    assert.equal(empty.summaryText, "未填写");

    const filled = summarizeNodeContext("Nginx\n⚠ 严禁重启");
    assert.equal(filled.hasContent, true);
    assert.equal(filled.charCount, Array.from("Nginx\n⚠ 严禁重启").length);
    assert.equal(filled.summaryText, `已填写 · ${filled.charCount} 字`);

    const warnings = extractNodeContextWarningLines(
      "普通备注\n- ⚠ 禁止高峰重启\n- 严禁删库"
    );
    assert.equal(warnings.length, 2);
    assert.ok(warnings[0].includes("禁止高峰重启"));

    const mobileHtml = renderDisclosureHtml({
      nodeId: "node_mobile_01",
      surface: "mobile",
      nodeContext: "",
      expanded: false,
    });
    const expectedMobileId = buildNodeContextContentId(
      "mobile",
      "node_mobile_01"
    );
    assert.ok(mobileHtml.includes('aria-expanded="false"'));
    assert.ok(mobileHtml.includes(`aria-controls="${expectedMobileId}"`));
    assert.ok(mobileHtml.includes("未填写"));
    assert.equal(
      mobileHtml.includes('data-testid="node-context-body-node_mobile_01"'),
      false
    );
  });
});
