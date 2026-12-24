import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  computeTier0BudgetState,
  countRunes,
  createEmptySkillDraft,
  formatSkillAPIError,
  getSkillSourceMeta,
  getUtf8ByteLength,
  isSkillSlugConflictError,
  MAX_SKILL_BODY_RUNES,
  MAX_SKILL_IMPORT_BYTES,
  parseSkillMarkdownPreview,
  parseTagsInput,
  validateImportPayloadSize,
  validateSkillFormDraft,
} from "./opsSkillsHelpers.ts";

describe("opsSkillsHelpers validation & Unicode rune counting", () => {
  it("counts Unicode runes accurately for ASCII, CJK, and surrogate-pair emoji", () => {
    assert.equal(countRunes("abc"), 3);
    assert.equal(countRunes("运维技能"), 4);
    // "🚀" has UTF-16 length 2, but 1 Unicode code point (Go utf8.RuneCountInString == 1).
    assert.equal("🚀".length, 2);
    assert.equal(countRunes("🚀排查"), 3);
  });

  it("normalizes, deduplicates, lowercases, and ASCII-sorts tags", () => {
    assert.deepEqual(
      parseTagsInput("Linux, OOM, linux；performance\nDocker"),
      ["docker", "linux", "oom", "performance"]
    );
  });

  it("validates create/edit skill drafts and enforces builtin slug immutability", () => {
    const validDraft = {
      ...createEmptySkillDraft(),
      slug: "linux-tcp-triage",
      name: "Linux TCP 排查",
      description: "排查端口超时与\n连接重置问题",
      tagsText: "Network, linux",
      bodyMarkdown: "# 排查步骤\r\n1. 执行 `ss -s`",
      enabled: true,
    };

    const created = validateSkillFormDraft(validDraft, { mode: "create" });
    assert.equal(created.ok, true);
    if (created.ok) {
      assert.equal(created.createPayload.slug, "linux-tcp-triage");
      assert.equal(created.createPayload.description, "排查端口超时与 连接重置问题");
      assert.deepEqual(created.createPayload.tags, ["linux", "network"]);
      assert.equal(created.createPayload.body_markdown, "# 排查步骤\n1. 执行 `ss -s`");
      assert.equal(created.createPayload.enabled, true);
      // M-02: updatePayload must NEVER carry enabled (toggle strictly uses PATCH /enabled)
      assert.equal("enabled" in created.updatePayload, false);
    }

    // Builtin edit omits both slug and enabled from updatePayload
    const builtinEdit = validateSkillFormDraft(
      { ...validDraft, slug: "linux-high-load-oom" },
      { mode: "edit", isBuiltin: true }
    );
    assert.equal(builtinEdit.ok, true);
    if (builtinEdit.ok) {
      assert.equal("slug" in builtinEdit.updatePayload, false);
      assert.equal("enabled" in builtinEdit.updatePayload, false);
    }

    // Invalid kebab-case slug
    const badSlug = validateSkillFormDraft(
      { ...validDraft, slug: "Bad_Slug!" },
      { mode: "create" }
    );
    assert.equal(badSlug.ok, false);

    // NUL byte rejected
    const nulBody = validateSkillFormDraft(
      { ...validDraft, bodyMarkdown: "hello\0world" },
      { mode: "create" }
    );
    assert.equal(nulBody.ok, false);

    // Body exceeding 16,000 runes rejected
    const hugeBody = validateSkillFormDraft(
      { ...validDraft, bodyMarkdown: "a".repeat(MAX_SKILL_BODY_RUNES + 1) },
      { mode: "create" }
    );
    assert.equal(hugeBody.ok, false);

    // > 10 tags rejected
    const tooManyTags = validateSkillFormDraft(
      {
        ...validDraft,
        tagsText: "t1,t2,t3,t4,t5,t6,t7,t8,t9,t10,t11",
      },
      { mode: "create" }
    );
    assert.equal(tooManyTags.ok, false);
  });
});

describe("opsSkillsHelpers Tier 0 budget bar & source metadata", () => {
  it("computes healthy, amber near-limit, and rose at-limit budget states from backend telemetry", () => {
    const healthy = computeTier0BudgetState({
      enabledCount: 2,
      maxEnabledCount: 50,
      indexRunes: 360,
      maxIndexRunes: 4000,
    });
    assert.equal(healthy.tone, "emerald");
    assert.equal(healthy.nearLimit, false);
    assert.equal(healthy.atLimit, false);
    assert.equal(healthy.canEnableMore, true);

    const nearRunes = computeTier0BudgetState({
      enabledCount: 20,
      maxEnabledCount: 50,
      indexRunes: 3400,
      maxIndexRunes: 4000,
    });
    assert.equal(nearRunes.tone, "amber");
    assert.equal(nearRunes.nearLimit, true);
    assert.equal(nearRunes.runesNearLimit, true);
    assert.equal(nearRunes.canEnableMore, true);

    const fullCount = computeTier0BudgetState({
      enabledCount: 50,
      maxEnabledCount: 50,
      indexRunes: 2500,
      maxIndexRunes: 4000,
    });
    assert.equal(fullCount.tone, "rose");
    assert.equal(fullCount.atLimit, true);
    assert.equal(fullCount.countAtLimit, true);
    assert.equal(fullCount.canEnableMore, false);

    const fullRunes = computeTier0BudgetState({
      enabledCount: 18,
      maxEnabledCount: 50,
      indexRunes: 4000,
      maxIndexRunes: 4000,
    });
    assert.equal(fullRunes.tone, "rose");
    assert.equal(fullRunes.atLimit, true);
    assert.equal(fullRunes.runesAtLimit, true);
    assert.equal(fullRunes.canEnableMore, false);
  });

  it("maps source badges for builtin, custom, and imported skills", () => {
    assert.equal(getSkillSourceMeta("builtin").label, "内置模板");
    assert.equal(getSkillSourceMeta("custom").label, "自定义");
    assert.equal(getSkillSourceMeta("imported").label, "已导入");
  });
});

describe("opsSkillsHelpers SKILL.md import preview & error translation", () => {
  it("enforces 64 KiB import size cap and parses standard YAML Frontmatter preview", () => {
    const sample = [
      "---",
      "slug: linux-high-load-oom",
      "name: Linux 高负载与 OOM 排查",
      "description: 定位 CPU 飙升与 OOM Killer 事件",
      "tags:",
      "  - linux",
      "  - oom",
      "---",
      "",
      "# 排查目标",
      "查看 dmesg 与 top。",
    ].join("\n");

    const sizeOk = validateImportPayloadSize(sample);
    assert.equal(sizeOk.ok, true);
    assert.equal(sizeOk.byteLength, getUtf8ByteLength(sample));

    const preview = parseSkillMarkdownPreview(sample);
    assert.equal(preview.ok, true);
    assert.equal(preview.slug, "linux-high-load-oom");
    assert.equal(preview.name, "Linux 高负载与 OOM 排查");
    assert.equal(preview.description, "定位 CPU 飙升与 OOM Killer 事件");
    assert.deepEqual(preview.tags, ["linux", "oom"]);
    assert.ok(preview.bodyMarkdown.includes("# 排查目标"));

    // Oversized payload > 64 KiB rejected upfront
    const huge = "x".repeat(MAX_SKILL_IMPORT_BYTES + 1);
    const sizeTooLarge = validateImportPayloadSize(huge);
    assert.equal(sizeTooLarge.ok, false);

    // Missing frontmatter delimiter reports error
    const noFm = parseSkillMarkdownPreview("# Just Markdown without frontmatter");
    assert.equal(noFm.ok, false);
    assert.ok(noFm.error);
  });

  it("maps 409 slug conflict, budget limits, and 413 payload errors to clear Chinese guidance", () => {
    const conflictErr = { status: 409, code: "SKILL_SLUG_CONFLICT" };
    assert.equal(isSkillSlugConflictError(conflictErr), true);
    assert.ok(formatSkillAPIError(conflictErr).includes("覆盖同名 slug"));

    assert.ok(
      formatSkillAPIError({ status: 400, code: "SKILL_ENABLED_LIMIT_EXCEEDED" }).includes("50")
    );
    assert.ok(
      formatSkillAPIError({ status: 400, code: "SKILL_INDEX_BUDGET_EXCEEDED" }).includes("4,000")
    );
    assert.ok(formatSkillAPIError({ status: 413 }).includes("256 KiB"));
    assert.ok(
      formatSkillAPIError({ status: 400, code: "SKILL_BUILTIN_DELETE_FORBIDDEN" }).includes("内置模板")
    );
  });
});
