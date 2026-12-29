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

describe("AppShell PC sidebar viewport-lock and sticky layout invariants", () => {
  it("pins desktop sidebar to viewport height with internal nav scroll and avoids overflow-x-hidden on shell ancestors", () => {
    const html = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/nodes"]}>
        <Routes>
          <Route element={<AppShell />}>
            <Route path="/nodes" element={<div data-testid="mock-outlet" />} />
          </Route>
        </Routes>
      </MemoryRouter>
    );

    const rootShellClass = extractTagClassName(
      html,
      'class="flex min-h-screen'
    );
    assert.ok(
      rootShellClass.includes("overflow-x-clip"),
      "AppShell root container must use overflow-x-clip so position:sticky works"
    );
    assert.ok(
      !rootShellClass.includes("overflow-x-hidden"),
      "AppShell root container must not use overflow-x-hidden (breaks sticky)"
    );

    const sidebarClass = extractTagClassName(
      html,
      'data-testid="desktop-sidebar"'
    );
    for (const token of [
      "md:sticky",
      "md:top-0",
      "md:h-screen",
      "md:max-h-screen",
      "md:self-start",
      "md:overflow-hidden",
    ]) {
      assert.ok(
        sidebarClass.includes(token),
        `desktop-sidebar must include ${token} so tall content cannot stretch or scroll it away`
      );
    }

    const navClass = extractTagClassName(html, 'aria-label="一级模块导航"');
    for (const token of ["min-h-0", "flex-1", "overflow-y-auto"]) {
      assert.ok(
        navClass.includes(token),
        `primary sidebar nav must include ${token} for short viewports`
      );
    }

    const mainClass = extractTagClassName(html, "<main ");
    assert.ok(mainClass.includes("overflow-x-clip"));
    assert.ok(!mainClass.includes("overflow-x-hidden"));
  });

  it("keeps document root scroll/sticky-safe in index.css without overflow-x: hidden", () => {
    const css = fs.readFileSync(path.join(WEB_SRC_DIR, "index.css"), "utf8");
    const rootBlockMatch = css.match(
      /html,\s*body,\s*#root\s*\{[^}]*\}/m
    );
    assert.ok(rootBlockMatch, "expected html, body, #root base rule");
    assert.ok(
      !rootBlockMatch[0].includes("overflow-x: hidden"),
      "html/body/#root must not set overflow-x: hidden (breaks viewport sticky)"
    );
    assert.ok(
      !rootBlockMatch[0].includes("overflow-x: clip"),
      "html must leave overflow unset so body overflow-lock propagates without detaching sticky children"
    );
    assert.match(
      css,
      /body,\s*#root\s*\{[^}]*overflow-x:\s*clip;/m,
      "body and #root should clip horizontal overflow with overflow-x: clip"
    );
  });

  it("preserves sticky containers on NodesPage and SettingsPage", () => {
    const nodesSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/nodes/NodesPage.tsx"),
      "utf8"
    );
    assert.match(
      nodesSource,
      /data-testid="nodes-page"[\s\S]{0,160}overflow-x-clip/,
      "NodesPage root section must use overflow-x-clip so nodes-batch-selection-bar stays sticky"
    );

    const settingsSource = fs.readFileSync(
      path.join(WEB_SRC_DIR, "pages/settings/SettingsPage.tsx"),
      "utf8"
    );
    assert.match(
      settingsSource,
      /aria-label="系统设置二级导航"[\s\S]{0,220}md:sticky[\s\S]{0,60}md:top-5/,
      "SettingsPage secondary navigation should remain sticky on desktop"
    );
  });
});
