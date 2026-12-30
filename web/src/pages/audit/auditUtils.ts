import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import type { CommandExecutionDTO, TriggerType } from "@/lib/api";

// ============================================================================
// Time Range Presets & Formatting
// ============================================================================

export type TimeRangePreset =
  | "all"
  | "1h"
  | "24h"
  | "7d"
  | "30d"
  | "90d"
  | "custom";

export interface TimeRangeOption {
  value: TimeRangePreset;
  label: string;
}

export const TIME_RANGE_OPTIONS: TimeRangeOption[] = [
  { value: "all", label: "全部时间" },
  { value: "1h", label: "近 1 小时" },
  { value: "24h", label: "近 24 小时" },
  { value: "7d", label: "近 7 天" },
  { value: "30d", label: "近 30 天" },
  { value: "90d", label: "近 90 天" },
  { value: "custom", label: "自定义" },
];

export function resolveTimeRangeBounds(
  preset: TimeRangePreset,
  customFrom: string,
  customTo: string
): { from?: string; to?: string } {
  if (preset === "all") {
    return {};
  }
  if (preset === "custom") {
    const out: { from?: string; to?: string } = {};
    if (customFrom) {
      const parsed = new Date(customFrom);
      if (!Number.isNaN(parsed.getTime())) {
        out.from = parsed.toISOString();
      }
    }
    if (customTo) {
      const parsed = new Date(customTo);
      if (!Number.isNaN(parsed.getTime())) {
        out.to = parsed.toISOString();
      }
    }
    return out;
  }

  const now = Date.now();
  const msMap: Record<Exclude<TimeRangePreset, "all" | "custom">, number> = {
    "1h": 60 * 60 * 1000,
    "24h": 24 * 60 * 60 * 1000,
    "7d": 7 * 24 * 60 * 60 * 1000,
    "30d": 30 * 24 * 60 * 60 * 1000,
    "90d": 90 * 24 * 60 * 60 * 1000,
  };
  return {
    from: new Date(now - msMap[preset]).toISOString(),
  };
}

export function formatAuditTimestamp(iso?: string | null): string {
  if (!iso) return "--";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(
    d.getHours()
  )}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function formatAuditShortTime(iso?: string | null): string {
  if (!iso) return "--";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(
    d.getHours()
  )}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function formatDurationMs(ms?: number | null): string {
  if (ms === undefined || ms === null || ms < 0) return "--";
  if (ms === 0) return "0 ms";
  if (ms < 1000) return `${ms} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms < 10_000 ? 2 : 1)} s`;
  const mins = Math.floor(ms / 60_000);
  const secs = Math.round((ms % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

// ============================================================================
// Trigger Type & Exit Status Metadata
// ============================================================================

export interface TriggerTypeMeta {
  type: TriggerType;
  label: string;
  badgeLabel: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export const TRIGGER_TYPE_META: Record<TriggerType, TriggerTypeMeta> = {
  l1_auto: {
    type: "l1_auto",
    label: "L1 自动",
    badgeLabel: "L1 自动",
    tone: "emerald",
    style: SEMANTIC_STYLES.emerald,
  },
  approved: {
    type: "approved",
    label: "人工批准",
    badgeLabel: "人工批准",
    tone: "blue",
    style: SEMANTIC_STYLES.blue,
  },
  modified: {
    type: "modified",
    label: "修改后批准",
    badgeLabel: "修改后批准",
    tone: "amber",
    style: SEMANTIC_STYLES.amber,
  },
  auto_mode: {
    type: "auto_mode",
    label: "全自动放行",
    badgeLabel: "⚡ 全自动放行",
    tone: "amber",
    style: SEMANTIC_STYLES.amber,
  },
  auto_mode_llm_review: {
    type: "auto_mode_llm_review",
    label: "AI 审查自动放行",
    badgeLabel: "⚡ AI 审查自动放行",
    tone: "blue",
    style: SEMANTIC_STYLES.blue,
  },
  rejected: {
    type: "rejected",
    label: "已拒绝",
    badgeLabel: "已拒绝",
    tone: "slate",
    style: SEMANTIC_STYLES.slate,
  },
};

export const TRIGGER_TYPE_OPTIONS: { value: TriggerType | ""; label: string }[] =
  [
    { value: "", label: "全部触发方式" },
    { value: "l1_auto", label: "L1 自动" },
    { value: "approved", label: "人工批准" },
    { value: "modified", label: "修改后批准" },
    { value: "auto_mode", label: "全自动放行" },
    { value: "auto_mode_llm_review", label: "AI 审查自动放行" },
    { value: "rejected", label: "已拒绝" },
  ];

export function getTriggerMeta(triggerType?: string): TriggerTypeMeta {
  if (
    triggerType === "l1_auto" ||
    triggerType === "approved" ||
    triggerType === "modified" ||
    triggerType === "auto_mode" ||
    triggerType === "auto_mode_llm_review" ||
    triggerType === "rejected"
  ) {
    return TRIGGER_TYPE_META[triggerType];
  }
  return {
    type: "approved",
    label: "其他",
    badgeLabel: "其他",
    tone: "slate",
    style: SEMANTIC_STYLES.slate,
  };
}

export function hasAuditReviewProvenance(
  record?: Pick<CommandExecutionDTO, "review_source"> | null
): boolean {
  const src = (record?.review_source ?? "").trim().toLowerCase();
  return Boolean(src && src !== "none");
}

export function getAuditReviewSourceLabel(source?: string | null): string {
  switch ((source ?? "").trim().toLowerCase()) {
    case "static_guard":
      return "确定性 AST 护栏";
    case "llm_reviewer":
      return "LLM 语义审查";
    case "none":
    case "":
      return "未触发审查";
    default:
      return "智能审查引擎";
  }
}

export function getAuditReviewDecisionLabel(decision?: string | null): string {
  switch ((decision ?? "").trim().toLowerCase()) {
    case "allow":
      return "自动放行";
    case "require_approval":
      return "转人工审批";
    case "hard_block":
    case "blocked":
      return "规则硬拦截";
    case "degraded":
    case "fallback":
      return "降级转人工";
    case "":
      return "—";
    default:
      return "转人工审批";
  }
}

export function getAuditApprovalModeLabel(mode?: string | null): string | null {
  switch ((mode ?? "").trim().toLowerCase()) {
    case "web_auto_mode_llm_review":
      return "AI 审查自动放行";
    case "web_auto_mode":
      return "自动模式静态放行";
    case "web_l1_auto":
      return "L1 只读自动放行";
    case "web_manual_approve":
      return "Web 人工批准";
    case "web_manual_modify":
      return "Web 修改后批准";
    case "web_manual_reject":
      return "Web 人工拒绝";
    case "none_l1":
      return "L1 只读放行";
    case "apis_oob":
      return "APIS 人工审批";
    case "client_delegated":
      return "客户端委托放行";
    case "blocked":
      return "策略阻断";
    default:
      return null;
  }
}

export type ExitStatusFilter =
  | ""
  | "success"
  | "failed"
  | "rejected"
  | "running";

export const EXIT_STATUS_OPTIONS: {
  value: ExitStatusFilter;
  label: string;
}[] = [
  { value: "", label: "全部状态" },
  { value: "success", label: "成功 (Exit 0)" },
  { value: "failed", label: "失败 (Non-0)" },
  { value: "rejected", label: "已拒绝" },
  { value: "running", label: "执行中" },
];

export interface ExecutionOutcomeMeta {
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
  isRunning?: boolean;
}

export function getExecutionOutcomeMeta(
  item: Pick<CommandExecutionDTO, "status" | "exit_code" | "trigger_type">
): ExecutionOutcomeMeta {
  const status = (item.status || "").toLowerCase();

  if (status === "blocked") {
    return {
      label: "策略阻断",
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    };
  }
  if (status === "pending_approval") {
    return {
      label: "待审批",
      tone: "amber",
      style: SEMANTIC_STYLES.amber,
    };
  }
  if (status === "expired") {
    return {
      label: "已过期",
      tone: "slate",
      style: SEMANTIC_STYLES.slate,
    };
  }
  if (status === "rejected" || item.trigger_type === "rejected") {
    return {
      label: "已拒绝",
      tone: "slate",
      style: SEMANTIC_STYLES.slate,
    };
  }
  if (status === "running" || status === "pending") {
    return {
      label: "执行中",
      tone: "blue",
      style: SEMANTIC_STYLES.blue,
      isRunning: true,
    };
  }
  if (status === "timeout") {
    return {
      label:
        item.exit_code !== null && item.exit_code !== undefined
          ? `超时 (${item.exit_code})`
          : "超时",
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    };
  }
  if (status === "canceled" || status === "cancelled") {
    return {
      label: "已中止",
      tone: "slate",
      style: SEMANTIC_STYLES.slate,
    };
  }
  if (status === "connection_lost") {
    return {
      label: "连接断开",
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    };
  }
  if (status === "error" || status === "failed") {
    return {
      label:
        item.exit_code !== null && item.exit_code !== undefined
          ? `Exit ${item.exit_code}`
          : "执行失败",
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    };
  }
  if (item.exit_code !== null && item.exit_code !== undefined) {
    if (item.exit_code === 0) {
      return {
        label: "Exit 0",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    }
    return {
      label: `Exit ${item.exit_code}`,
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    };
  }
  if (status === "completed" || status === "success") {
    return {
      label: "Exit 0",
      tone: "emerald",
      style: SEMANTIC_STYLES.emerald,
    };
  }
  return {
    label: item.status || "--",
    tone: "slate",
    style: SEMANTIC_STYLES.slate,
  };
}

export function matchesExitStatusFilter(
  item: CommandExecutionDTO,
  filter: ExitStatusFilter
): boolean {
  if (!filter) return true;
  const status = (item.status || "").toLowerCase();

  if (filter === "rejected") {
    return status === "rejected" || item.trigger_type === "rejected";
  }
  if (filter === "running") {
    return status === "running" || status === "pending";
  }
  if (filter === "success") {
    if (
      status === "rejected" ||
      status === "blocked" ||
      status === "pending_approval" ||
      status === "expired" ||
      item.trigger_type === "rejected" ||
      status === "running" ||
      status === "error" ||
      status === "failed" ||
      status === "timeout" ||
      status === "canceled" ||
      status === "connection_lost"
    ) {
      return false;
    }
    if (item.exit_code !== null && item.exit_code !== undefined) {
      return item.exit_code === 0;
    }
    return status === "completed" || status === "success";
  }
  if (filter === "failed") {
    if (
      status === "rejected" ||
      status === "pending_approval" ||
      status === "expired" ||
      (item.trigger_type === "rejected" && status !== "blocked")
    ) {
      return false;
    }
    if (status === "running" || status === "pending") {
      return false;
    }
    if (
      status === "blocked" ||
      status === "error" ||
      status === "failed" ||
      status === "timeout" ||
      status === "canceled" ||
      status === "connection_lost"
    ) {
      return true;
    }
    return (
      item.exit_code !== null &&
      item.exit_code !== undefined &&
      item.exit_code !== 0
    );
  }
  return true;
}

export function isCommandModified(item: CommandExecutionDTO): boolean {
  if (item.trigger_type === "modified") {
    return true;
  }
  const orig = item.original_command ?? "";
  const fin = item.final_command ?? "";
  return Boolean(orig && fin && orig !== fin);
}

// ============================================================================
// Command Metrics & List-Only Preview (Never mutates raw drawer/diff commands)
// ============================================================================

export const AUDIT_COMMAND_PREVIEW_MAX_CHARS = 600;
export const AUDIT_COMMAND_COLLAPSED_MAX_HEIGHT_PX = 272; // 17rem (~13 lines at 12px leading-relaxed)
export const AUDIT_DIFF_COLLAPSED_MAX_HEIGHT_PX = 272; // 17rem

export interface AuditCommandMetrics {
  lineCount: number;
  isMultiline: boolean;
  isEmpty: boolean;
}

/**
 * Inspects a raw shell command string without mutating its content.
 */
export function analyzeAuditCommand(command: string): AuditCommandMetrics {
  if (!command) {
    return {
      lineCount: 0,
      isMultiline: false,
      isEmpty: true,
    };
  }

  const normalized = command.replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");
  if (lines.length > 1 && lines[lines.length - 1] === "") {
    lines.pop();
  }

  const lineCount = lines.length;
  const isMultiline = lineCount > 1 || normalized.includes("\n");
  return {
    lineCount,
    isMultiline,
    isEmpty: false,
  };
}

export interface AuditCommandPreview extends AuditCommandMetrics {
  text: string;
  isPreviewCapped: boolean;
}

/**
 * Builds a lightweight preview strictly for audit list rows / mobile cards.
 * Preserves internal newlines (never collapses them to spaces) and caps only
 * ultra-large payloads for DOM performance. Never use this for drawer or diff.
 */
export function buildAuditListCommandPreview(
  command: string,
  maxChars: number = AUDIT_COMMAND_PREVIEW_MAX_CHARS
): AuditCommandPreview {
  const metrics = analyzeAuditCommand(command);
  if (metrics.isEmpty) {
    return {
      ...metrics,
      text: "",
      isPreviewCapped: false,
    };
  }

  const normalized = command.replace(/\r\n/g, "\n");
  const safeMaxChars = Math.max(32, Math.floor(maxChars));
  if (normalized.length <= safeMaxChars) {
    return {
      ...metrics,
      text: normalized,
      isPreviewCapped: false,
    };
  }

  return {
    ...metrics,
    text: normalized.slice(0, safeMaxChars),
    isPreviewCapped: true,
  };
}

// ============================================================================
// Token-Level Command Diff (LCS)
// ============================================================================

export interface DiffPart {
  type: "same" | "removed" | "added";
  text: string;
}

function tokenizeCommand(cmd: string): string[] {
  if (!cmd) return [];
  // Keep line breaks separate from inline whitespace and shell operators so
  // multi-line diffs preserve exact indentation and never swallow newlines.
  const matches = cmd.match(/\r?\n|[^\S\r\n]+|[|&;<>()]+|[^\s|&;<>()]+/g);
  return matches ?? [cmd];
}

export function computeCommandDiff(
  original: string,
  modified: string
): { beforeParts: DiffPart[]; afterParts: DiffPart[] } {
  const a = tokenizeCommand(original);
  const b = tokenizeCommand(modified);

  // Guard against extreme token lengths by falling back to whole-string diff.
  if (a.length * b.length > 40_000) {
    return {
      beforeParts: original ? [{ type: "removed", text: original }] : [],
      afterParts: modified ? [{ type: "added", text: modified }] : [],
    };
  }

  const m = a.length;
  const n = b.length;
  const dp: number[][] = Array.from({ length: m + 1 }, () =>
    new Array<number>(n + 1).fill(0)
  );

  for (let i = m - 1; i >= 0; i -= 1) {
    for (let j = n - 1; j >= 0; j -= 1) {
      if (a[i] === b[j]) {
        dp[i][j] = dp[i + 1][j + 1] + 1;
      } else {
        dp[i][j] = Math.max(dp[i + 1][j], dp[i][j + 1]);
      }
    }
  }

  const beforeParts: DiffPart[] = [];
  const afterParts: DiffPart[] = [];

  const pushPart = (arr: DiffPart[], part: DiffPart) => {
    const prev = arr[arr.length - 1];
    if (prev && prev.type === part.type) {
      prev.text += part.text;
    } else {
      arr.push({ ...part });
    }
  };

  let i = 0;
  let j = 0;
  while (i < m && j < n) {
    if (a[i] === b[j]) {
      pushPart(beforeParts, { type: "same", text: a[i] });
      pushPart(afterParts, { type: "same", text: b[j] });
      i += 1;
      j += 1;
    } else if (dp[i + 1][j] >= dp[i][j + 1]) {
      pushPart(beforeParts, { type: "removed", text: a[i] });
      i += 1;
    } else {
      pushPart(afterParts, { type: "added", text: b[j] });
      j += 1;
    }
  }
  while (i < m) {
    pushPart(beforeParts, { type: "removed", text: a[i] });
    i += 1;
  }
  while (j < n) {
    pushPart(afterParts, { type: "added", text: b[j] });
    j += 1;
  }

  return { beforeParts, afterParts };
}

/**
 * Splits flat DiffPart tokens into logical lines while preserving every
 * segment type, empty line, and indentation verbatim.
 */
export function splitDiffPartsByLine(parts: DiffPart[]): DiffPart[][] {
  if (parts.length === 0) {
    return [];
  }

  const lines: DiffPart[][] = [[]];
  for (const part of parts) {
    const normalized = part.text.replace(/\r\n/g, "\n");
    const chunks = normalized.split("\n");
    for (let idx = 0; idx < chunks.length; idx += 1) {
      if (idx > 0) {
        lines.push([]);
      }
      const chunk = chunks[idx];
      if (chunk.length > 0) {
        lines[lines.length - 1].push({ type: part.type, text: chunk });
      }
    }
  }

  return lines;
}

// ============================================================================
// Safe ANSI Terminal Output Renderer (No dangerouslySetInnerHTML)
// ============================================================================

const ANSI_FG: Record<number, string> = {
  30: "text-slate-500",
  31: "text-rose-400",
  32: "text-emerald-400",
  33: "text-amber-300",
  34: "text-blue-400",
  35: "text-purple-400",
  36: "text-cyan-400",
  37: "text-slate-100",
  90: "text-slate-400",
  91: "text-rose-300",
  92: "text-emerald-300",
  93: "text-amber-200",
  94: "text-blue-300",
  95: "text-purple-300",
  96: "text-cyan-300",
  97: "text-white",
};

// eslint-disable-next-line no-control-regex
const ANSI_RE = /\x1b\[([0-9;]*)m|\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;

export interface AnsiSegment {
  text: string;
  className?: string;
}

export function parseAnsiSegments(text: string): AnsiSegment[] {
  if (!text) return [];
  const segments: AnsiSegment[] = [];
  let fg: string | undefined;
  let bold = false;
  let dim = false;
  let lastIndex = 0;

  ANSI_RE.lastIndex = 0;
  let match: RegExpExecArray | null;
  while ((match = ANSI_RE.exec(text)) !== null) {
    if (match.index > lastIndex) {
      const chunk = text.slice(lastIndex, match.index);
      const cls = [fg, bold ? "font-semibold" : "", dim ? "opacity-70" : ""]
        .filter(Boolean)
        .join(" ");
      segments.push({
        text: chunk,
        className: cls || undefined,
      });
    }
    if (match[1] !== undefined) {
      const codes = match[1]
        .split(";")
        .map((c) => (c === "" ? 0 : Number(c)))
        .filter((n) => Number.isFinite(n));
      if (codes.length === 0) {
        fg = undefined;
        bold = false;
        dim = false;
      } else {
        for (const code of codes) {
          if (code === 0) {
            fg = undefined;
            bold = false;
            dim = false;
          } else if (code === 1) {
            bold = true;
          } else if (code === 2) {
            dim = true;
          } else if (code === 22) {
            bold = false;
            dim = false;
          } else if (code === 39) {
            fg = undefined;
          } else if (ANSI_FG[code]) {
            fg = ANSI_FG[code];
          }
        }
      }
    }
    lastIndex = ANSI_RE.lastIndex;
  }

  if (lastIndex < text.length) {
    const chunk = text.slice(lastIndex);
    const cls = [fg, bold ? "font-semibold" : "", dim ? "opacity-70" : ""]
      .filter(Boolean)
      .join(" ");
    segments.push({
      text: chunk,
      className: cls || undefined,
    });
  }
  return segments;
}

// ============================================================================
// Clipboard Helper
// ============================================================================

export async function copyToClipboard(text: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall back to execCommand below.
    }
  }
  try {
    const textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.style.position = "fixed";
    textarea.style.opacity = "0";
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}
