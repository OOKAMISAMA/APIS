import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  analyzeAuditCommand,
  buildAuditListCommandPreview,
  computeCommandDiff,
  getAuditApprovalModeLabel,
  getAuditReviewDecisionLabel,
  getAuditReviewSourceLabel,
  getTriggerMeta,
  hasAuditReviewProvenance,
  splitDiffPartsByLine,
  TRIGGER_TYPE_OPTIONS,
} from "./auditUtils.ts";
import { isExternalExecutionRecord } from "./externalApprovalHelpers.ts";

describe("auditUtils command analysis and list preview", () => {
  it("analyzes single-line long pipeline and no-space token commands accurately", () => {
    const pipeline =
      'journalctl -u orders-api.service --no-pager | grep -E "502|FATAL" | sort | uniq -c | head -n 50';
    const pipelineMetrics = analyzeAuditCommand(pipeline);
    assert.deepEqual(pipelineMetrics, {
      lineCount: 1,
      isMultiline: false,
      isEmpty: false,
    });

    const noSpace = `curl -fsSL "https://example.invalid/${"A".repeat(900)}"`;
    const noSpaceMetrics = analyzeAuditCommand(noSpace);
    assert.deepEqual(noSpaceMetrics, {
      lineCount: 1,
      isMultiline: false,
      isEmpty: false,
    });

    assert.deepEqual(analyzeAuditCommand(""), {
      lineCount: 0,
      isMultiline: false,
      isEmpty: true,
    });
  });

  it("preserves newlines in list preview and only caps extreme lengths for DOM safety", () => {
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
    ].join("\n");

    const preview = buildAuditListCommandPreview(heredoc);
    assert.equal(preview.isMultiline, true);
    assert.equal(preview.lineCount, 9);
    assert.equal(preview.isPreviewCapped, false);
    assert.equal(preview.text, heredoc);
    assert.ok(preview.text.includes("\n    listen 443 ssl http2;\n"));

    // Trailing newline does not inflate lineCount.
    const withTrailing = buildAuditListCommandPreview(`${heredoc}\n`);
    assert.equal(withTrailing.lineCount, 9);

    // Extreme single-line payload caps list preview text without losing metadata.
    const huge = `echo ${"X".repeat(1200)}`;
    const capped = buildAuditListCommandPreview(huge, 120);
    assert.equal(capped.isPreviewCapped, true);
    assert.equal(capped.text.length, 120);
    assert.equal(capped.lineCount, 1);
  });
});

describe("auditUtils computeCommandDiff & splitDiffPartsByLine", () => {
  it("preserves exact command text and highlights changed tokens in long single-line diffs", () => {
    const original =
      'rsync -avz --delete --bwlimit=50000 /var/lib/postgresql/16/main/ backup@10.24.99.20:/mnt/archive/full/ && systemctl restart postgresql';
    const modified =
      'rsync -avz --dry-run --bwlimit=20000 /var/lib/postgresql/16/main/ backup@10.24.99.20:/mnt/archive/staging/ && pg_isready -h 127.0.0.1';

    const { beforeParts, afterParts } = computeCommandDiff(original, modified);

    assert.equal(
      beforeParts.map((p) => p.text).join(""),
      original
    );
    assert.equal(
      afterParts.map((p) => p.text).join(""),
      modified
    );
    assert.ok(beforeParts.some((p) => p.type === "removed" && p.text.includes("--delete")));
    assert.ok(afterParts.some((p) => p.type === "added" && p.text.includes("--dry-run")));
  });

  it("keeps newlines and indentation intact in multiline diffs and line splitting", () => {
    const original = [
      "set -euo pipefail",
      "cat <<'EOF'",
      "    timeout 5s;",
      "    retries 3;",
      "EOF",
    ].join("\n");

    const modified = [
      "set -euo pipefail",
      "cat <<'EOF'",
      "    timeout 30s;",
      "    retries 5;",
      "EOF",
    ].join("\n");

    const { beforeParts, afterParts } = computeCommandDiff(original, modified);
    assert.equal(beforeParts.map((p) => p.text).join(""), original);
    assert.equal(afterParts.map((p) => p.text).join(""), modified);

    const beforeLines = splitDiffPartsByLine(beforeParts);
    const afterLines = splitDiffPartsByLine(afterParts);

    assert.equal(beforeLines.length, 5);
    assert.equal(afterLines.length, 5);
    assert.equal(beforeLines[2].map((p) => p.text).join(""), "    timeout 5s;");
    assert.equal(afterLines[2].map((p) => p.text).join(""), "    timeout 30s;");
    assert.ok(beforeLines[2].some((p) => p.type === "removed" && p.text === "5s"));
    assert.ok(afterLines[2].some((p) => p.type === "added" && p.text === "30s"));
  });

  it("preserves empty lines when splitting diff parts by line", () => {
    const lines = splitDiffPartsByLine([
      { type: "same", text: "line1\n\nline3" },
    ]);
    assert.equal(lines.length, 3);
    assert.deepEqual(lines[0], [{ type: "same", text: "line1" }]);
    assert.deepEqual(lines[1], []);
    assert.deepEqual(lines[2], [{ type: "same", text: "line3" }]);
    assert.deepEqual(splitDiffPartsByLine([]), []);
  });
});

describe("auditUtils Smart Auto Mode trigger_type & review provenance labels", () => {
  it("maps auto_mode_llm_review trigger_type and web_auto_mode_llm_review approval_mode to localized Chinese labels", () => {
    const meta = getTriggerMeta("auto_mode_llm_review");
    assert.equal(meta.type, "auto_mode_llm_review");
    assert.equal(meta.label, "AI 审查自动放行");
    assert.equal(meta.badgeLabel, "⚡ AI 审查自动放行");
    assert.ok(
      TRIGGER_TYPE_OPTIONS.some(
        (opt) =>
          opt.value === "auto_mode_llm_review" && opt.label === "AI 审查自动放行"
      )
    );

    assert.equal(
      getAuditApprovalModeLabel("web_auto_mode_llm_review"),
      "AI 审查自动放行"
    );
    assert.equal(
      isExternalExecutionRecord({
        session_id: "",
        approval_mode: "web_auto_mode_llm_review",
      }),
      false
    );
  });

  it("localizes review_source and review_decision and detects review provenance", () => {
    assert.equal(hasAuditReviewProvenance({ review_source: "none" }), false);
    assert.equal(hasAuditReviewProvenance({ review_source: "" }), false);
    assert.equal(
      hasAuditReviewProvenance({ review_source: "llm_reviewer" }),
      true
    );
    assert.equal(
      hasAuditReviewProvenance({ review_source: "static_guard" }),
      true
    );

    assert.equal(getAuditReviewSourceLabel("static_guard"), "确定性 AST 护栏");
    assert.equal(getAuditReviewSourceLabel("llm_reviewer"), "LLM 语义审查");
    assert.equal(getAuditReviewDecisionLabel("allow"), "自动放行");
    assert.equal(
      getAuditReviewDecisionLabel("require_approval"),
      "转人工审批"
    );
  });
});
