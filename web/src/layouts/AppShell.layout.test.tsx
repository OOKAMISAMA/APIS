import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { renderToStaticMarkup } from "react-dom/server";
import { AppShell } from "./AppShell";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const WEB_SRC_DIR = path.resolve(__dirname, "..");

function extractTagClassName(html: string, marker: string): string {
  const idx = html.indexOf(marker);
  assert.notEqual(idx, -1, `expected marker ${marker} in rendered HTML`);
  const tagStart = html.lastIndexOf("<", idx);
  const tagEnd = html.indexOf(">", idx);
  assert.notEqual(tagStart, -1);
  assert.notEqual(tagEnd, -1);
  const openTag = html.slice(tagStart, tagEnd + 1);
  const match = openTag.match(/class="([^"]*)"/);
  assert.ok(match, `expected class attribute on tag containing ${marker}`);
  return match[1];
}

function renderShellAt(routePath: string): string {
  return renderToStaticMarkup(
    <MemoryRouter initialEntries={[routePath]}>
      <Routes>
        <Route element={<AppShell />}>
          <Route path="/workbench" element={<div data-testid="mock-outlet" />} />
          <Route path="/nodes" element={<div data-testid="mock-outlet" />} />
          <Route path="/audit" element={<div data-testid="mock-outlet" />} />
          <Route path="/usage" element={<div data-testid="mock-outlet" />} />
          <Route path="/settings" element={<div data-testid="mock-outlet" />} />
        </Route>
      </Routes>
    </MemoryRouter>
  );
}

describe("AppShell PC viewport-lock and independent scrolling invariants (#17)", () => {
  it("locks desktop root to viewport height with fixed sidebar and independent main scroll on list/form routes", () => {
    for (const route of ["/nodes", "/audit", "/settings", "/usage"]) {
      const html = renderShellAt(route);

      const rootShellClass = extractTagClassName(
        html,
        'data-testid="app-shell-root"'
      );
      for (const token of [
        "flex",
        "min-h-screen",
        "overflow-x-clip",
        "md:h-screen",
        "md:overflow-hidden",
      ]) {
        assert.ok(
          rootShellClass.includes(token),
          `${route}: app-shell-root must include ${token}`
        );
      }

      const sidebarClass = extractTagClassName(
        html,
        'data-testid="desktop-sidebar"'
      );
      for (const token of [
        "shrink-0",
        "md:flex",
        "md:h-full",
        "md:max-h-full",
        "md:overflow-hidden",
      ]) {
        assert.ok(
          sidebarClass.includes(token),
          `${route}: desktop-sidebar must include ${token} so tall right-pane content cannot stretch it`
        );
      }

      const navClass = extractTagClassName(html, 'aria-label="一级模块导航"');
      for (const token of ["min-h-0", "flex-1", "overflow-y-auto"]) {
        assert.ok(
          navClass.includes(token),
          `${route}: primary sidebar nav must include ${token} for independent scrolling`
        );
      }

      const mainClass = extractTagClassName(
        html,
        'data-testid="app-main-content"'
      );
      for (const token of [
        "min-h-0",
        "min-w-0",
        "flex-1",
        "md:h-full",
        "md:overflow-y-auto",
      ]) {
        assert.ok(
          mainClass.includes(token),
          `${route}: app-main-content must include ${token}`
        );
      }
      assert.ok(
        !mainClass.includes("md:overflow-hidden"),
        `${route}: regular list/form routes must allow main vertical scrolling`
      );
      assert.match(html, /data-layout-mode="scroll"/);
    }
  });

  it("keeps outer main overflow-hidden on workbench route so multi-column panes scroll independently", () => {
    const html = renderShellAt("/workbench");

    const mainClass = extractTagClassName(
      html,
      'data-testid="app-main-content"'
    );
    for (const token of [
      "min-h-0",
      "min-w-0",
      "flex-1",
      "md:h-full",
      "md:overflow-hidden",
    ]) {
      assert.ok(
        mainClass.includes(token),
        `/workbench: app-main-content must include ${token}`
      );
    }
    assert.ok(
      !mainClass.includes("md:overflow-y-auto"),
      "/workbench: main container must not double-scroll outside multi-column panes"
    );
    assert.match(html, /data-layout-mode="workbench"/);
  });

  it("keeps document root scroll/sticky-safe in index.css without overflow-x: hidden", () => {
    const css = fs.readFileSync(path.join(WEB_SRC_DIR, "index.css"), "utf8");
    const rootBlockMatch = css.match(/html,\s*body,\s*#root\s*\{[^}]*\}/m);
    assert.ok(rootBlockMatch, "expected html, body, #root base rule");
    assert.ok(
      !rootBlockMatch[0].includes("overflow-x: hidden"),
      "html/body/#root must not set overflow-x: hidden"
    );
    assert.match(
      css,
      /body,\s*#root\s*\{[^}]*overflow-x:\s*clip;/m,
      "body and #root should clip horizontal overflow with overflow-x: clip"
    );
  });

  it("verifies all four main pages preserve single-scroll / multi-pane invariants", () => {
    const nodesSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/nodes/NodesPage.tsx"),
      "utf8"
    );
    assert.match(
      nodesSource,
      /data-testid="nodes-page"[\s\S]{0,160}overflow-x-clip/,
      "NodesPage root section must use overflow-x-clip so nodes-batch-selection-bar stays sticky inside main scrollport"
    );

    const auditSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/audit/AuditPage.tsx"),
      "utf8"
    );
    assert.match(
      auditSource,
      /data-testid="audit-page"[\s\S]{0,140}flex-col/,
      "AuditPage root should flow naturally inside AppShell main scroll container without nested outer scrollbars"
    );

    const settingsSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/settings/SettingsPage.tsx"),
      "utf8"
    );
    assert.match(
      settingsSource,
      /aria-label="系统设置二级导航"[\s\S]{0,220}md:sticky[\s\S]{0,60}md:top-5/,
      "SettingsPage secondary navigation should remain sticky inside main scrollport on desktop"
    );
    assert.match(
      settingsSource,
      /data-testid="app-main-content"/,
      "SettingsPage should reset AppShell main scrollTop when switching tabs on desktop"
    );

    const workbenchSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/workbench/WorkbenchPage.tsx"),
      "utf8"
    );
    assert.match(
      workbenchSource,
      /data-testid="workbench-page"[\s\S]{0,160}overflow-hidden[\s\S]{0,80}md:h-full/,
      "WorkbenchPage must fill AppShell main container with overflow-hidden on desktop"
    );

    const sidebarSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/workbench/components/SessionSidebar.tsx"),
      "utf8"
    );
    assert.match(
      sidebarSource,
      /data-testid="session-sidebar-list"[\s\S]{0,100}min-h-0 flex-1 overflow-y-auto/,
      "SessionSidebar list must scroll independently via min-h-0 flex-1 overflow-y-auto"
    );

    const nodePanelSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/workbench/components/NodeContextPanel.tsx"),
      "utf8"
    );
    assert.match(
      nodePanelSource,
      /data-testid="workbench-node-context-panel"[\s\S]{0,140}h-full min-h-0/,
      "NodeContextPanel desktop aside must include h-full min-h-0"
    );
  });
});
