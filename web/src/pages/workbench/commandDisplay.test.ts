import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  analyzeCommandText,
  computeCommandTextareaRows,
  resolveApprovalSubmission,
} from "./commandDisplay.ts";

describe("workbench commandDisplay helpers", () => {
  it("analyzes single-line long piped commands accurately without mutating text", () => {
    const cmd =
      'journalctl -u orders-api.service --since "2026-12-10 08:00:00" --no-pager | grep -E "502|FATAL" | awk \'{print $1, $2, $3}\' | sort | uniq -c | sort -rn | head -n 50 && sudo systemctl reload nginx';
    const metrics = analyzeCommandText(cmd, 56);

    assert.equal(metrics.lineCount, 1);
    assert.equal(metrics.isMultiline, false);
    assert.equal(metrics.estimatedWrappedLines, Math.ceil(cmd.length / 56));
    assert.equal(computeCommandTextareaRows(cmd), Math.ceil(cmd.length / 56) + 1);
  });

  it("analyzes ultra-long no-space tokens and caps textarea rows cleanly", () => {
    const longToken = "A".repeat(1200);
    const cmd = `curl -fsSL "https://example.invalid/${longToken}"`;
    const metrics = analyzeCommandText(cmd, 56);

    assert.equal(metrics.lineCount, 1);
    assert.equal(metrics.isMultiline, false);
    assert.ok(metrics.estimatedWrappedLines > 16);
    assert.equal(computeCommandTextareaRows(cmd), 16);
  });

  it("preserves multiline/heredoc line counts and indentation semantics", () => {
    const heredoc = [
      "set -euo pipefail",
      "cat <<'EOF' | sudo tee /etc/nginx/conf.d/orders.conf >/dev/null",
      "server {",
      "    listen 443 ssl http2;",
      "    location /api/ {",
      "        proxy_pass http://orders_backend;",
      "    }",
      "}",
      "EOF",
      "sudo nginx -t && sudo systemctl reload nginx",
    ].join("\n");

    const metrics = analyzeCommandText(heredoc);
    assert.equal(metrics.lineCount, 10);
    assert.equal(metrics.isMultiline, true);
    assert.ok(computeCommandTextareaRows(heredoc) >= 11);

    // Trailing newline does not create a phantom extra line count.
    const withTrailingNewline = `${heredoc}\n`;
    const trailingMetrics = analyzeCommandText(withTrailingNewline);
    assert.equal(trailingMetrics.lineCount, 10);
    assert.equal(trailingMetrics.isMultiline, true);
  });

  it("uses minimum comfortable rows for short commands and empty strings", () => {
    assert.equal(computeCommandTextareaRows("ls -la"), 4);
    assert.equal(computeCommandTextareaRows(""), 4);
  });

  it("resolves approval and modified submissions with exact raw text fidelity", () => {
    const original = "cat <<'EOF'\n    indented line\nEOF";

    // Unedited approve -> action: "approve" without modified_command
    const approveRes = resolveApprovalSubmission({
      originalCommand: original,
      draftCommand: original,
      isEditing: false,
      isL3: false,
      l3Confirmed: false,
    });
    assert.equal(approveRes.canSubmit, true);
    assert.equal(approveRes.isModified, false);
    assert.deepEqual(approveRes.payload, {
      action: "approve",
      confirm_high_risk: undefined,
    });

    // Editing mode opened, but content unchanged -> still "approve"
    const untouchedEditRes = resolveApprovalSubmission({
      originalCommand: original,
      draftCommand: original,
      isEditing: true,
      isL3: false,
      l3Confirmed: false,
    });
    assert.equal(untouchedEditRes.canSubmit, true);
    assert.equal(untouchedEditRes.isModified, false);
    assert.deepEqual(untouchedEditRes.payload, {
      action: "approve",
      confirm_high_risk: undefined,
    });

    // Edited multiline script -> preserves exact indentation and newlines verbatim
    const edited = "cat <<'EOF'\n    indented line\n        deeper indent\nEOF";
    const modifyRes = resolveApprovalSubmission({
      originalCommand: original,
      draftCommand: edited,
      isEditing: true,
      isL3: false,
      l3Confirmed: false,
    });
    assert.equal(modifyRes.canSubmit, true);
    assert.equal(modifyRes.isModified, true);
    assert.deepEqual(modifyRes.payload, {
      action: "modify",
      modified_command: edited,
      confirm_high_risk: undefined,
    });

    // Blank draft in edit mode -> blocks submission
    const emptyRes = resolveApprovalSubmission({
      originalCommand: original,
      draftCommand: "   \n  ",
      isEditing: true,
      isL3: false,
      l3Confirmed: false,
    });
    assert.equal(emptyRes.canSubmit, false);
    assert.equal(emptyRes.isEmptyDraft, true);
    assert.equal(emptyRes.payload, null);

    // L3 without confirmation -> strictly blocked even if edited
    const l3Blocked = resolveApprovalSubmission({
      originalCommand: "rm -rf /tmp/foo",
      draftCommand: "rm -rf /tmp/bar",
      isEditing: true,
      isL3: true,
      l3Confirmed: false,
    });
    assert.equal(l3Blocked.canSubmit, false);
    assert.equal(l3Blocked.payload, null);

    // L3 with confirmation -> sets confirm_high_risk: true
    const l3Allowed = resolveApprovalSubmission({
      originalCommand: "rm -rf /tmp/foo",
      draftCommand: "rm -rf /tmp/bar",
      isEditing: true,
      isL3: true,
      l3Confirmed: true,
    });
    assert.equal(l3Allowed.canSubmit, true);
    assert.deepEqual(l3Allowed.payload, {
      action: "modify",
      modified_command: "rm -rf /tmp/bar",
      confirm_high_risk: true,
    });
  });
});
