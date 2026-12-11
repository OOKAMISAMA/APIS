import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { renderToStaticMarkup } from "react-dom/server";
import {
  buildCommandDiffModel,
  renderCommandDiffBlockView,
} from "./commandDiffCore.ts";

describe("CommandDiffBlock long-command wrapping and alignment", () => {
  it("defaults to auto-wrap with shrink-0 top-aligned prefixes and unbroken highlight styling", () => {
    const original =
      'curl -fsSL "https://example.invalid/very/long/unbroken/' +
      "A".repeat(160) +
      '" --max-time 60';
    const final =
      'curl -fsSL "https://example.invalid/very/long/unbroken/' +
      "B".repeat(160) +
      '" --max-time 15';

    const model = buildCommandDiffModel(original, final);
    const html = renderToStaticMarkup(
      renderCommandDiffBlockView({
        model,
        wrapLines: true,
        expanded: false,
        overflowsHeight: false,
      })
    );

    assert.ok(html.includes('data-testid="audit-command-diff"'));
    assert.ok(html.includes('data-wrap-mode="wrap"'));
    assert.ok(html.includes("whitespace-pre-wrap"));
    assert.ok(html.includes("[overflow-wrap:anywhere]"));
    assert.ok(html.includes("overflow-x-hidden"));
    assert.ok(html.includes("shrink-0"));
    assert.ok(html.includes("items-start"));
    assert.ok(html.includes("[box-decoration-break:clone]"));
    // Verbatim full tokens preserved without truncation
    assert.ok(html.includes("A".repeat(160)));
    assert.ok(html.includes("B".repeat(160)));
  });

  it("supports horizontal scroll mode and expand toggle bar", () => {
    const model = buildCommandDiffModel("ls -la /var/log", "ls -lah /var/log");
    const html = renderToStaticMarkup(
      renderCommandDiffBlockView({
        model,
        wrapLines: false,
        expanded: false,
        overflowsHeight: true,
      })
    );

    assert.ok(html.includes('data-wrap-mode="scroll"'));
    assert.ok(html.includes("whitespace-pre"));
    assert.ok(html.includes("overflow-x-auto"));
    assert.ok(html.includes('data-testid="audit-diff-expand-toggle"'));
    assert.ok(html.includes("展开完整对比"));
  });

  it("renders multiline modified scripts with per-line rows, line numbers, and preserved indentation", () => {
    const original = [
      "set -euo pipefail",
      "cat <<'EOF'",
      "    proxy_read_timeout 15s;",
      "EOF",
    ].join("\n");
    const final = [
      "set -euo pipefail",
      "cat <<'EOF'",
      "    proxy_read_timeout 45s;",
      "EOF",
    ].join("\n");

    const model = buildCommandDiffModel(original, final);
    const html = renderToStaticMarkup(
      renderCommandDiffBlockView({
        model,
        wrapLines: true,
        expanded: false,
        overflowsHeight: false,
      })
    );

    const beforeLineMatches = html.match(/data-testid="audit-diff-line-before"/g);
    const afterLineMatches = html.match(/data-testid="audit-diff-line-after"/g);
    assert.equal(beforeLineMatches?.length, 4);
    assert.equal(afterLineMatches?.length, 4);
    // Indentation preserved verbatim
    assert.ok(html.includes("    proxy_read_timeout"));
    assert.ok(html.includes("15s"));
    assert.ok(html.includes("45s"));
  });

  it("handles empty original or final command cleanly", () => {
    const model = buildCommandDiffModel("", "echo ok");
    const html = renderToStaticMarkup(
      renderCommandDiffBlockView({
        model,
        wrapLines: true,
        expanded: false,
        overflowsHeight: false,
      })
    );

    assert.ok(html.includes("(空)"));
    assert.ok(html.includes("echo ok"));
  });
});
