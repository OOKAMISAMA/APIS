/**
 * Pure validation, Tier 0 budget telemetry helpers, SKILL.md preview parser,
 * and Chinese error mapping for the Ops Skills settings panel.
 *
 * Kept free of Vite `@/` runtime imports so `node --test` can run unit tests
 * directly without a bundler.
 */

import type {
  CreateSkillRequest,
  SkillSource,
  UpdateSkillRequest,
} from "@/lib/api";

export const SKILL_SLUG_REGEX = /^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$/;
export const MIN_SKILL_SLUG_LEN = 3;
export const MAX_SKILL_SLUG_LEN = 64;
export const MAX_SKILL_NAME_RUNES = 80;
export const MAX_SKILL_DESCRIPTION_RUNES = 160;
export const MAX_SKILL_BODY_RUNES = 16000;
export const MAX_SKILL_TAGS = 10;
export const MAX_SKILL_TAG_RUNES = 32;
export const MAX_SKILL_IMPORT_BYTES = 64 * 1024; // 64 KiB
export const DEFAULT_MAX_ENABLED_SKILLS = 50;
export const DEFAULT_MAX_INDEX_RUNES = 4000;

export type OpsSkillFilterTab = "all" | "enabled" | "builtin" | "custom";

export interface SkillFormDraft {
  slug: string;
  name: string;
  description: string;
  tagsText: string;
  bodyMarkdown: string;
  enabled: boolean;
}

export interface Tier0BudgetState {
  enabledCount: number;
  maxEnabledCount: number;
  indexRunes: number;
  maxIndexRunes: number;
  countRatio: number;
  runesRatio: number;
  countNearLimit: boolean;
  countAtLimit: boolean;
  runesNearLimit: boolean;
  runesAtLimit: boolean;
  nearLimit: boolean;
  atLimit: boolean;
  canEnableMore: boolean;
  tone: "emerald" | "amber" | "rose";
}

export interface SkillSourceMeta {
  source: SkillSource;
  label: string;
  badgeClass: string;
}

export interface ParsedSkillMarkdownPreview {
  ok: boolean;
  slug: string;
  name: string;
  description: string;
  tags: string[];
  bodyMarkdown: string;
  warnings: string[];
  error?: string;
}

/**
 * Counts Unicode code points (runes) matching Go `utf8.RuneCountInString`.
 */
export function countRunes(str: string): number {
  return Array.from(str).length;
}

/**
 * Computes exact UTF-8 byte length for 64 KiB SKILL.md import pre-validation.
 */
export function getUtf8ByteLength(str: string): number {
  if (typeof TextEncoder !== "undefined") {
    return new TextEncoder().encode(str).length;
  }
  return Buffer.byteLength(str, "utf8");
}

export function normalizeLineEndings(str: string): string {
  return str.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
}

function hasControlChar(str: string, allowNewlines = false): boolean {
  for (const ch of str) {
    const cp = ch.codePointAt(0) ?? 0;
    if (cp === 0) return true;
    if (cp < 0x20 || cp === 0x7f) {
      if (allowNewlines && (ch === "\n" || ch === "\t")) {
        continue;
      }
      return true;
    }
  }
  return false;
}

export function parseTagsInput(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const token of raw.split(/[\n,，;；]+/)) {
    const cleaned = token.trim().toLowerCase();
    if (!cleaned || seen.has(cleaned)) continue;
    seen.add(cleaned);
    out.push(cleaned);
  }
  out.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
  return out;
}

export function createEmptySkillDraft(): SkillFormDraft {
  return {
    slug: "",
    name: "",
    description: "",
    tagsText: "",
    bodyMarkdown: "",
    enabled: false,
  };
}

export function validateSkillFormDraft(
  draft: SkillFormDraft,
  options: { mode: "create" | "edit"; isBuiltin?: boolean }
):
  | { ok: true; createPayload: CreateSkillRequest; updatePayload: UpdateSkillRequest }
  | { ok: false; error: string } {
  const slug = draft.slug.trim();
  if (!options.isBuiltin) {
    if (!SKILL_SLUG_REGEX.test(slug)) {
      return {
        ok: false,
        error:
          "slug 须为 3–64 位小写 kebab-case（仅限小写字母、数字和连字符，且首尾不能为连字符）",
      };
    }
  }

  const name = draft.name.trim();
  const nameRunes = countRunes(name);
  if (nameRunes < 1 || nameRunes > MAX_SKILL_NAME_RUNES) {
    return {
      ok: false,
      error: `技能名称须为 1–${MAX_SKILL_NAME_RUNES} 个字符（当前 ${nameRunes}）`,
    };
  }
  if (hasControlChar(name, false)) {
    return { ok: false, error: "技能名称不能包含换行或控制字符" };
  }

  const collapsedDescription = draft.description
    .replace(/\r\n|\r|\n/g, " ")
    .trim();
  const descRunes = countRunes(collapsedDescription);
  if (descRunes < 1 || descRunes > MAX_SKILL_DESCRIPTION_RUNES) {
    return {
      ok: false,
      error: `技能简介须为 1–${MAX_SKILL_DESCRIPTION_RUNES} 个字符（当前 ${descRunes}）`,
    };
  }
  if (hasControlChar(collapsedDescription, false)) {
    return { ok: false, error: "技能简介不能包含控制字符" };
  }

  const tags = parseTagsInput(draft.tagsText);
  if (tags.length > MAX_SKILL_TAGS) {
    return {
      ok: false,
      error: `标签最多支持 ${MAX_SKILL_TAGS} 个（当前 ${tags.length} 个）`,
    };
  }
  for (const tag of tags) {
    const tagRunes = countRunes(tag);
    if (tagRunes < 1 || tagRunes > MAX_SKILL_TAG_RUNES || hasControlChar(tag)) {
      return {
        ok: false,
        error: `标签 "${tag}" 无效，单个标签须为 1–${MAX_SKILL_TAG_RUNES} 个可见字符`,
      };
    }
  }

  const body = normalizeLineEndings(draft.bodyMarkdown);
  if (body.includes("\0")) {
    return { ok: false, error: "SOP 正文不能包含 NUL (0x00) 空字节" };
  }
  const bodyRunes = countRunes(body.trim());
  const fullBodyRunes = countRunes(body);
  if (bodyRunes < 1 || fullBodyRunes > MAX_SKILL_BODY_RUNES) {
    return {
      ok: false,
      error: `SOP 正文须为 1–${MAX_SKILL_BODY_RUNES.toLocaleString()} 个字符（当前 ${fullBodyRunes.toLocaleString()}）`,
    };
  }

  const createPayload: CreateSkillRequest = {
    slug,
    name,
    description: collapsedDescription,
    tags,
    body_markdown: body,
    enabled: draft.enabled,
  };

  const updatePayload: UpdateSkillRequest = {
    ...(options.isBuiltin ? {} : { slug }),
    name,
    description: collapsedDescription,
    tags,
    body_markdown: body,
    enabled: draft.enabled,
  };

  return { ok: true, createPayload, updatePayload };
}

/**
 * Computes UI presentation state strictly from backend-provided Tier 0 budget
 * telemetry (`enabled_count`, `max_enabled_count`, `index_runes`, `max_index_runes`).
 */
export function computeTier0BudgetState(input: {
  enabledCount: number;
  maxEnabledCount?: number;
  indexRunes: number;
  maxIndexRunes?: number;
}): Tier0BudgetState {
  const maxEnabledCount =
    input.maxEnabledCount && input.maxEnabledCount > 0
      ? input.maxEnabledCount
      : DEFAULT_MAX_ENABLED_SKILLS;
  const maxIndexRunes =
    input.maxIndexRunes && input.maxIndexRunes > 0
      ? input.maxIndexRunes
      : DEFAULT_MAX_INDEX_RUNES;
  const enabledCount = Math.max(0, Math.floor(input.enabledCount || 0));
  const indexRunes = Math.max(0, Math.floor(input.indexRunes || 0));

  const countRatio = Math.min(1, enabledCount / maxEnabledCount);
  const runesRatio = Math.min(1, indexRunes / maxIndexRunes);

  const countAtLimit = enabledCount >= maxEnabledCount;
  const runesAtLimit = indexRunes >= maxIndexRunes;
  const atLimit = countAtLimit || runesAtLimit;

  const countNearLimit = !countAtLimit && countRatio >= 0.8;
  const runesNearLimit = !runesAtLimit && runesRatio >= 0.8;
  const nearLimit = !atLimit && (countNearLimit || runesNearLimit);

  const tone: Tier0BudgetState["tone"] = atLimit
    ? "rose"
    : nearLimit
      ? "amber"
      : "emerald";

  return {
    enabledCount,
    maxEnabledCount,
    indexRunes,
    maxIndexRunes,
    countRatio,
    runesRatio,
    countNearLimit,
    countAtLimit,
    runesNearLimit,
    runesAtLimit,
    nearLimit,
    atLimit,
    canEnableMore: !atLimit,
    tone,
  };
}

export function getSkillSourceMeta(source: SkillSource): SkillSourceMeta {
  switch (source) {
    case "builtin":
      return {
        source: "builtin",
        label: "内置模板",
        badgeClass:
          "border border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300",
      };
    case "imported":
      return {
        source: "imported",
        label: "已导入",
        badgeClass:
          "border border-indigo-500/35 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300",
      };
    case "custom":
    default:
      return {
        source: "custom",
        label: "自定义",
        badgeClass:
          "border border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300",
      };
  }
}

export function validateImportPayloadSize(
  rawMarkdown: string,
  fileSizeBytes?: number
): { ok: true; byteLength: number } | { ok: false; error: string; byteLength: number } {
  const textBytes = getUtf8ByteLength(rawMarkdown);
  const effectiveBytes =
    typeof fileSizeBytes === "number" && fileSizeBytes > textBytes
      ? fileSizeBytes
      : textBytes;

  if (rawMarkdown.includes("\0")) {
    return {
      ok: false,
      byteLength: effectiveBytes,
      error: "SKILL.md 文件包含非法 NUL (0x00) 空字节，已拒绝导入",
    };
  }
  if (effectiveBytes > MAX_SKILL_IMPORT_BYTES) {
    return {
      ok: false,
      byteLength: effectiveBytes,
      error: `SKILL.md 体积超过 64 KiB 上限（当前 ${(effectiveBytes / 1024).toFixed(1)} KiB）`,
    };
  }
  if (!rawMarkdown.trim()) {
    return {
      ok: false,
      byteLength: effectiveBytes,
      error: "请上传 .md 文件或粘贴包含 YAML Frontmatter 的 SKILL.md 原文",
    };
  }
  return { ok: true, byteLength: effectiveBytes };
}

function unquoteYamlScalar(raw: string): string {
  const trimmed = raw.trim();
  if (
    (trimmed.startsWith('"') && trimmed.endsWith('"') && trimmed.length >= 2) ||
    (trimmed.startsWith("'") && trimmed.endsWith("'") && trimmed.length >= 2)
  ) {
    return trimmed.slice(1, -1);
  }
  return trimmed;
}

/**
 * Lightweight client-side preview parser for standard SKILL.md Frontmatter.
 * Backend `skills.ParseMarkdown` remains the authoritative validator.
 */
export function parseSkillMarkdownPreview(
  rawInput: string
): ParsedSkillMarkdownPreview {
  const normalized = normalizeLineEndings(rawInput).replace(/^\uFEFF/, "");
  const trimmed = normalized.trim();
  if (!trimmed) {
    return {
      ok: false,
      slug: "",
      name: "",
      description: "",
      tags: [],
      bodyMarkdown: "",
      warnings: [],
      error: "尚未输入 SKILL.md 内容",
    };
  }
  if (normalized.includes("\0")) {
    return {
      ok: false,
      slug: "",
      name: "",
      description: "",
      tags: [],
      bodyMarkdown: "",
      warnings: [],
      error: "内容包含非法 NUL (0x00) 空字节",
    };
  }

  const lines = normalized.split("\n");
  if (lines[0]?.trim() !== "---") {
    return {
      ok: false,
      slug: "",
      name: "",
      description: "",
      tags: [],
      bodyMarkdown: normalized,
      warnings: [],
      error: "缺少 YAML Frontmatter 起始分隔符 `---`",
    };
  }

  let closingIdx = -1;
  for (let i = 1; i < lines.length; i += 1) {
    if (lines[i].trim() === "---") {
      closingIdx = i;
      break;
    }
  }
  if (closingIdx < 0) {
    return {
      ok: false,
      slug: "",
      name: "",
      description: "",
      tags: [],
      bodyMarkdown: "",
      warnings: [],
      error: "缺少 YAML Frontmatter 结束分隔符 `---`",
    };
  }

  let slug = "";
  let name = "";
  let description = "";
  const rawTags: string[] = [];
  let inTagsList = false;

  for (let i = 1; i < closingIdx; i += 1) {
    const line = lines[i];
    const stripped = line.trim();
    if (!stripped || stripped.startsWith("#")) continue;

    if (inTagsList && /^\s*-\s+/.test(line)) {
      const item = unquoteYamlScalar(line.replace(/^\s*-\s+/, ""));
      if (item) rawTags.push(item);
      continue;
    }

    inTagsList = false;
    const colonIdx = line.indexOf(":");
    if (colonIdx <= 0) continue;
    const key = line.slice(0, colonIdx).trim().toLowerCase();
    const val = line.slice(colonIdx + 1).trim();

    if (key === "slug") {
      slug = unquoteYamlScalar(val);
    } else if (key === "name") {
      name = unquoteYamlScalar(val);
    } else if (key === "description") {
      description = unquoteYamlScalar(val);
    } else if (key === "tags") {
      if (!val) {
        inTagsList = true;
      } else if (val.startsWith("[") && val.endsWith("]")) {
        const inner = val.slice(1, -1);
        for (const piece of inner.split(",")) {
          const item = unquoteYamlScalar(piece);
          if (item) rawTags.push(item);
        }
      } else {
        const item = unquoteYamlScalar(val);
        if (item) rawTags.push(item);
      }
    }
  }

  const tags = parseTagsInput(rawTags.join(","));
  const bodyMarkdown = lines
    .slice(closingIdx + 1)
    .join("\n")
    .replace(/^\n+/, "");

  const warnings: string[] = [];
  if (!slug || !SKILL_SLUG_REGEX.test(slug)) {
    warnings.push("slug 缺失或不符合 3–64 位小写 kebab-case 规范");
  }
  if (!name || countRunes(name) > MAX_SKILL_NAME_RUNES) {
    warnings.push(`name 缺失或超过 ${MAX_SKILL_NAME_RUNES} 字符上限`);
  }
  if (!description || countRunes(description) > MAX_SKILL_DESCRIPTION_RUNES) {
    warnings.push(`description 缺失或超过 ${MAX_SKILL_DESCRIPTION_RUNES} 字符上限`);
  }
  if (!bodyMarkdown.trim() || countRunes(bodyMarkdown) > MAX_SKILL_BODY_RUNES) {
    warnings.push(`正文为空或超过 ${MAX_SKILL_BODY_RUNES.toLocaleString()} 字符上限`);
  }
  if (tags.length > MAX_SKILL_TAGS) {
    warnings.push(`tags 数量超过 ${MAX_SKILL_TAGS} 个上限`);
  }

  return {
    ok: warnings.length === 0,
    slug,
    name,
    description,
    tags,
    bodyMarkdown,
    warnings,
  };
}

const SKILL_ERROR_MESSAGES: Record<string, string> = {
  SKILL_SLUG_CONFLICT:
    "已存在相同 slug 的运维技能。如需覆盖原有内容，请勾选「覆盖同名 slug」后重试。",
  SKILL_ENABLED_LIMIT_EXCEEDED:
    "已达到全局最多 50 条已启用技能上限，请先关闭其他技能后再启用。",
  SKILL_INDEX_BUDGET_EXCEEDED:
    "启用后 Tier 0 索引总字符将超过 4,000 runes 上限，请先精简简介或关闭部分已启用技能。",
  SKILL_IMPORT_TOO_LARGE:
    "导入内容超出大小上限（SKILL.md 原文最大 64 KiB，请求体最大 256 KiB）。",
  SKILL_BUILTIN_DELETE_FORBIDDEN:
    "预装内置模板禁止物理删除，你可以关闭停用或一键恢复默认内容。",
  SKILL_BUILTIN_SLUG_IMMUTABLE:
    "预装内置模板的 slug 不可修改，仅支持编辑名称、简介、标签与 SOP 正文。",
  SKILL_NOT_BUILTIN: "仅预装内置模板支持「恢复默认」操作。",
  SKILL_NOT_FOUND: "目标运维技能不存在或已被删除，请刷新列表。",
};

export function isSkillSlugConflictError(err: unknown): boolean {
  if (!err || typeof err !== "object") return false;
  const e = err as { status?: number; code?: string };
  return e.status === 409 || e.code === "SKILL_SLUG_CONFLICT";
}

export function formatSkillAPIError(
  err: unknown,
  fallback = "运维技能操作失败，请稍后重试"
): string {
  if (err && typeof err === "object") {
    const e = err as { status?: number; code?: string; message?: string };
    if (e.code && e.code in SKILL_ERROR_MESSAGES) {
      return SKILL_ERROR_MESSAGES[e.code];
    }
    if (e.status === 409) {
      return SKILL_ERROR_MESSAGES.SKILL_SLUG_CONFLICT;
    }
    if (e.status === 413) {
      return "请求体超过服务端 256 KiB 限制，请精简 SKILL.md 内容后重试。";
    }
    if (typeof e.message === "string" && e.message.trim()) {
      return e.message;
    }
  }
  if (err instanceof Error && err.message) {
    return err.message;
  }
  return fallback;
}
