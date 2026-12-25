/**
 * Pure helpers for the Audit Page "定时巡检" (Scheduled Read-Only Cron Triage) tab.
 *
 * Kept free of Vite path aliases in runtime imports so Node's native test runner
 * (`node --test`) can execute unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import type {
  CreateCronJobRequest,
  CronJobDTO,
  CronNotifyMinSeverity,
  UpdateCronJobRequest,
} from "@/lib/api";

export const MAX_CRON_NAME_RUNES = 80;
export const MAX_CRON_OBJECTIVE_RUNES = 500;
export const MIN_CRON_NODES = 1;
export const MAX_CRON_NODES = 5;
export const MAX_CRON_SKILLS = 3;
export const MIN_CRON_INTERVAL_MINUTES = 15;
export const DEFAULT_CRON_MAX_STEPS = 6;
export const MIN_CRON_MAX_STEPS = 1;
export const MAX_CRON_MAX_STEPS = 10;
export const DEFAULT_CRON_TIMEOUT_SEC = 120;
export const MIN_CRON_TIMEOUT_SEC = 15;
export const MAX_CRON_TIMEOUT_SEC = 180;
export const CIRCUIT_BREAKER_THRESHOLD = 5;

export interface CronSchedulePreset {
  key: string;
  label: string;
  expr: string;
  description: string;
}

export const CRON_SCHEDULE_PRESETS: readonly CronSchedulePreset[] = [
  {
    key: "every_15m",
    label: "每 15 分钟",
    expr: "*/15 * * * *",
    description: "最高频合规周期（满足 >= 15 分钟下限）",
  },
  {
    key: "every_30m",
    label: "每 30 分钟",
    expr: "*/30 * * * *",
    description: "每半小时整点/30 分执行",
  },
  {
    key: "hourly",
    label: "每小时",
    expr: "0 * * * *",
    description: "每小时整点执行一次只读巡检",
  },
  {
    key: "daily_0800",
    label: "每天 08:00",
    expr: "0 8 * * *",
    description: "每日早间 08:00 巡检汇总",
  },
  {
    key: "custom",
    label: "自定义 5 字段",
    expr: "",
    description: "标准 5 字段 Cron（分 时 日 月 周），间隔须 >= 15 分钟",
  },
] as const;

export const CRON_TIMEZONE_OPTIONS: readonly {
  value: string;
  label: string;
}[] = [
  { value: "Asia/Shanghai", label: "Asia/Shanghai (UTC+8 中国标准时间)" },
  { value: "UTC", label: "UTC (协调世界时)" },
  { value: "Asia/Tokyo", label: "Asia/Tokyo (UTC+9 东京)" },
  { value: "Asia/Singapore", label: "Asia/Singapore (UTC+8 新加坡)" },
  { value: "Asia/Hong_Kong", label: "Asia/Hong_Kong (UTC+8 香港)" },
  { value: "America/New_York", label: "America/New_York (美东)" },
  { value: "America/Los_Angeles", label: "America/Los_Angeles (美西)" },
  { value: "Europe/London", label: "Europe/London (伦敦)" },
  { value: "Europe/Berlin", label: "Europe/Berlin (柏林)" },
] as const;

export const CRON_NOTIFY_SEVERITY_OPTIONS: readonly {
  value: CronNotifyMinSeverity;
  label: string;
  description: string;
}[] = [
  {
    value: "warning",
    label: "警告及以上（warning / critical）",
    description: "巡检判定 warning 或 critical 时发送告警通知（推荐）",
  },
  {
    value: "critical",
    label: "仅严重异常（critical）",
    description: "仅在 critical 严重故障或熔断暂停时发送告警通知",
  },
  {
    value: "none",
    label: "不发送巡检通知（none）",
    description: "仅静默留存排障轨迹，不触发 Webhook 告警",
  },
] as const;

// ============================================================================
// Pure 5-Field Cron Expression Parser & >= 15 Minute Interval Validator
// Mirrors internal/server/cron/schedule.go semantics.
// ============================================================================

interface ParsedCronField {
  values: Set<number>;
  isWildcard: boolean;
}

function parseCronField(
  raw: string,
  min: number,
  max: number,
  allowSevenAsZero = false
): ParsedCronField | null {
  const token = raw.trim();
  if (!token) return null;

  const isWildcard = token === "*";
  const values = new Set<number>();
  const parts = token.split(",");

  for (const part of parts) {
    const trimmed = part.trim();
    if (!trimmed) return null;

    const slashParts = trimmed.split("/");
    if (slashParts.length > 2) return null;

    const rangePart = slashParts[0];
    let step = 1;
    if (slashParts.length === 2) {
      if (!/^\d+$/.test(slashParts[1])) return null;
      step = Number(slashParts[1]);
      if (!Number.isInteger(step) || step <= 0) return null;
    }

    let start: number;
    let end: number;

    if (rangePart === "*") {
      start = min;
      end = max;
    } else if (rangePart.includes("-")) {
      const bounds = rangePart.split("-");
      if (bounds.length !== 2) return null;
      if (!/^\d+$/.test(bounds[0]) || !/^\d+$/.test(bounds[1])) return null;
      start = Number(bounds[0]);
      end = Number(bounds[1]);
      if (
        !Number.isInteger(start) ||
        !Number.isInteger(end) ||
        start < min ||
        end > max ||
        start > end
      ) {
        return null;
      }
    } else {
      if (!/^\d+$/.test(rangePart)) return null;
      start = Number(rangePart);
      if (!Number.isInteger(start) || start < min || start > max) return null;
      end = slashParts.length === 2 ? max : start;
    }

    for (let v = start; v <= end; v += step) {
      if (allowSevenAsZero && v === 7) {
        values.add(0);
      } else {
        values.add(v);
      }
    }
  }

  if (values.size === 0) return null;
  return { values, isWildcard };
}

function matchesDay(
  domField: ParsedCronField,
  dowField: ParsedCronField,
  dom: number,
  dow: number
): boolean {
  const domMatch = domField.values.has(dom);
  const dowMatch = dowField.values.has(dow);
  if (domField.isWildcard && dowField.isWildcard) return true;
  if (domField.isWildcard) return dowMatch;
  if (dowField.isWildcard) return domMatch;
  // Standard Vixie cron OR semantics when both DOM and DOW are restricted
  return domMatch || dowMatch;
}

export type CronValidationResult =
  | {
      ok: true;
      normalizedExpr: string;
      minIntervalMinutes: number;
    }
  | {
      ok: false;
      code: "invalid_expr" | "interval_too_short";
      error: string;
    };

/**
 * Validates a standard 5-field cron expression (`minute hour dom month dow`)
 * and verifies that the next 10 consecutive fire intervals are all >= 15 minutes.
 */
export function validateCronExpression(
  expr: string,
  referenceNowMs: number = Date.UTC(2026, 0, 1, 0, 0, 0)
): CronValidationResult {
  const normalized = expr.trim().replace(/\s+/g, " ");
  if (!normalized) {
    return {
      ok: false,
      code: "invalid_expr",
      error: "请输入 5 字段 Cron 表达式（分 时 日 月 周）",
    };
  }

  const fields = normalized.split(" ");
  if (fields.length !== 5) {
    return {
      ok: false,
      code: "invalid_expr",
      error: "仅支持标准 5 字段 Cron 表达式（分 时 日 月 周，以空格分隔）",
    };
  }

  const minute = parseCronField(fields[0], 0, 59);
  const hour = parseCronField(fields[1], 0, 23);
  const dom = parseCronField(fields[2], 1, 31);
  const month = parseCronField(fields[3], 1, 12);
  const dow = parseCronField(fields[4], 0, 7, true);

  if (!minute || !hour || !dom || !month || !dow) {
    return {
      ok: false,
      code: "invalid_expr",
      error:
        "Cron 字段格式或取值越界（分 0–59、时 0–23、日 1–31、月 1–12、周 0–7）",
    };
  }

  // Compute next 10 trigger timestamps in UTC to verify >= 15m interval invariant.
  const occurrences: number[] = [];
  const startDate = new Date(referenceNowMs);
  startDate.setUTCSeconds(0, 0);
  let cursorMs = startDate.getTime() + 60_000;
  const maxCursorMs = cursorMs + 4 * 366 * 24 * 60 * 60_000;

  while (occurrences.length < 10 && cursorMs <= maxCursorMs) {
    const d = new Date(cursorMs);
    const m = d.getUTCMonth() + 1;
    if (!month.values.has(m)) {
      const nextMonth = Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 1, 1, 0, 0, 0);
      cursorMs = nextMonth;
      continue;
    }

    const dayOfMonth = d.getUTCDate();
    const dayOfWeek = d.getUTCDay();
    if (!matchesDay(dom, dow, dayOfMonth, dayOfWeek)) {
      const nextDay = Date.UTC(
        d.getUTCFullYear(),
        d.getUTCMonth(),
        dayOfMonth + 1,
        0,
        0,
        0
      );
      cursorMs = nextDay;
      continue;
    }

    const h = d.getUTCHours();
    if (!hour.values.has(h)) {
      const nextHour = Date.UTC(
        d.getUTCFullYear(),
        d.getUTCMonth(),
        dayOfMonth,
        h + 1,
        0,
        0
      );
      cursorMs = nextHour;
      continue;
    }

    const minVal = d.getUTCMinutes();
    if (minute.values.has(minVal)) {
      occurrences.push(cursorMs);
    }
    cursorMs += 60_000;
  }

  if (occurrences.length < 2) {
    return {
      ok: false,
      code: "invalid_expr",
      error: "该 Cron 表达式在未来 4 年内无法匹配到有效触发时间",
    };
  }

  let minGapMinutes = Infinity;
  for (let i = 1; i < occurrences.length; i += 1) {
    const gapMin = (occurrences[i] - occurrences[i - 1]) / 60_000;
    if (gapMin < minGapMinutes) {
      minGapMinutes = gapMin;
    }
  }

  if (minGapMinutes < MIN_CRON_INTERVAL_MINUTES) {
    return {
      ok: false,
      code: "interval_too_short",
      error: `最小调度间隔不得低于 ${MIN_CRON_INTERVAL_MINUTES} 分钟（当前最短间隔约 ${Math.floor(minGapMinutes)} 分钟）`,
    };
  }

  return {
    ok: true,
    normalizedExpr: normalized,
    minIntervalMinutes: Math.floor(minGapMinutes),
  };
}

const WEEKDAY_ZH: Record<string, string> = {
  "0": "周日",
  "1": "周一",
  "2": "周二",
  "3": "周三",
  "4": "周四",
  "5": "周五",
  "6": "周六",
  "7": "周日",
};

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

/**
 * Produces a concise Chinese human-readable description for common 5-field Cron expressions.
 */
export function describeCronExpressionZh(expr: string): string {
  const normalized = expr.trim().replace(/\s+/g, " ");
  const parts = normalized.split(" ");
  if (parts.length !== 5) return normalized || "--";

  const [min, hour, dom, month, dow] = parts;

  if (hour === "*" && dom === "*" && month === "*" && dow === "*") {
    const stepMatch = min.match(/^\*\/(\d+)$/);
    if (stepMatch) {
      return `每 ${Number(stepMatch[1])} 分钟`;
    }
    if (min === "0") {
      return "每小时整点";
    }
    if (/^\d+$/.test(min)) {
      return `每小时第 ${Number(min)} 分`;
    }
  }

  if (dom === "*" && month === "*" && dow === "*") {
    const hourStep = hour.match(/^\*\/(\d+)$/);
    if (hourStep && min === "0") {
      return `每 ${Number(hourStep[1])} 小时整点`;
    }
    if (/^\d+$/.test(min) && /^\d+$/.test(hour)) {
      return `每天 ${pad2(Number(hour))}:${pad2(Number(min))}`;
    }
  }

  if (
    dom === "*" &&
    month === "*" &&
    /^\d+$/.test(min) &&
    /^\d+$/.test(hour) &&
    dow in WEEKDAY_ZH
  ) {
    return `每${WEEKDAY_ZH[dow]} ${pad2(Number(hour))}:${pad2(Number(min))}`;
  }

  if (
    dow === "*" &&
    month === "*" &&
    /^\d+$/.test(dom) &&
    /^\d+$/.test(min) &&
    /^\d+$/.test(hour)
  ) {
    return `每月 ${Number(dom)} 日 ${pad2(Number(hour))}:${pad2(Number(min))}`;
  }

  return `自定义计划 (${normalized})`;
}

export function detectCronPresetKey(expr: string): string {
  const normalized = expr.trim().replace(/\s+/g, " ");
  const matched = CRON_SCHEDULE_PRESETS.find(
    (p) => p.key !== "custom" && p.expr === normalized
  );
  return matched ? matched.key : "custom";
}

// ============================================================================
// Status, Pause Alert Classification & Countdown Formatting
// ============================================================================

export interface CronRunStatusMeta {
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getCronRunStatusMeta(status?: string | null): CronRunStatusMeta {
  switch ((status ?? "").toLowerCase().trim()) {
    case "completed":
      return { label: "已完成", tone: "emerald", style: SEMANTIC_STYLES.emerald };
    case "partial":
      return { label: "部分完成", tone: "amber", style: SEMANTIC_STYLES.amber };
    case "failed":
      return { label: "执行失败", tone: "rose", style: SEMANTIC_STYLES.rose };
    case "canceled":
      return { label: "已中止", tone: "rose", style: SEMANTIC_STYLES.rose };
    case "skipped_overlap":
      return {
        label: "跳过（上轮未结束）",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    case "skipped_busy":
      return {
        label: "跳过（槽位繁忙）",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "disabled_no_nodes":
      return {
        label: "已暂停（无节点）",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
      };
    default:
      return { label: "尚未执行", tone: "slate", style: SEMANTIC_STYLES.slate };
  }
}

export type CronJobAlertKind =
  | "circuit_breaker"
  | "all_nodes_deleted"
  | "failure_warning"
  | "other_error";

export interface CronJobAlertBanner {
  kind: CronJobAlertKind;
  tone: "rose" | "amber";
  title: string;
  description: string;
}

/**
 * Classifies pause / failure alert banners for a cron job card, explicitly
 * distinguishing circuit_breaker_paused from all_nodes_deleted and noting
 * automatic failure-counter reset upon re-enabling.
 */
export function getCronJobAlertBanner(
  job: Pick<
    CronJobDTO,
    "enabled" | "consecutive_failures" | "last_error" | "last_run_status" | "node_ids"
  >
): CronJobAlertBanner | null {
  const err = (job.last_error ?? "").trim();
  const status = (job.last_run_status ?? "").trim();

  if (err === "circuit_breaker_paused") {
    const count =
      job.consecutive_failures > 0
        ? job.consecutive_failures
        : CIRCUIT_BREAKER_THRESHOLD;
    return {
      kind: "circuit_breaker",
      tone: "rose",
      title: `连续失败 ${count} 次触发熔断，任务已自动暂停`,
      description:
        "为防止上游异常持续消耗额度，系统已自动熔断暂停本任务。排查修复后重新启用开关将自动重置失败计数。",
    };
  }

  if (
    err === "all_nodes_deleted" ||
    status === "disabled_no_nodes" ||
    job.node_ids.length === 0
  ) {
    return {
      kind: "all_nodes_deleted",
      tone: "amber",
      title: "目标节点已全部删除，任务已自动暂停",
      description:
        "当前任务已无有效目标节点。请点击「编辑」重新选择 1～5 台有效节点后再重新启用（启用后将自动重置失败计数）。",
    };
  }

  if (job.consecutive_failures > 0) {
    return {
      kind: "failure_warning",
      tone: "amber",
      title: `近期连续失败 ${job.consecutive_failures}/${CIRCUIT_BREAKER_THRESHOLD} 次`,
      description:
        "连续失败满 5 次将自动触发熔断暂停；下一次巡检成功或重新启用后将自动重置失败计数。",
    };
  }

  if (err) {
    return {
      kind: "other_error",
      tone: "rose",
      title: "最近调度异常",
      description: err,
    };
  }

  return null;
}

export function formatNextRunCountdown(
  nextRunAt?: string | null,
  enabled = true,
  localNowMs: number = Date.now(),
  clockOffsetMs = 0
): string {
  if (!enabled) return "已暂停";
  if (!nextRunAt) return "--";
  const nextMs = Date.parse(nextRunAt);
  if (!Number.isFinite(nextMs)) return "--";
  const diffMs = nextMs - (localNowMs + clockOffsetMs);
  if (diffMs <= 15_000) return "即将执行";
  const totalMin = Math.ceil(diffMs / 60_000);
  if (totalMin < 60) return `${totalMin} 分钟后`;
  const hours = Math.floor(totalMin / 60);
  const mins = totalMin % 60;
  if (hours < 24) {
    return mins > 0 ? `${hours} 小时 ${mins} 分后` : `${hours} 小时后`;
  }
  const days = Math.floor(hours / 24);
  const remHours = hours % 24;
  return remHours > 0 ? `${days} 天 ${remHours} 小时后` : `${days} 天后`;
}

export function formatCronTriggerFeedback(res: {
  triage_id?: string;
  status?: string;
  severity?: string;
  skipped: boolean;
  skip_reason?: string;
}): { tone: "emerald" | "amber" | "blue"; message: string } {
  if (res.skipped) {
    if (res.skip_reason === "skipped_overlap") {
      return {
        tone: "amber",
        message: "该任务上一轮巡检仍在执行中，本轮已跳过（单飞防重入保护）。",
      };
    }
    if (res.skip_reason === "skipped_busy") {
      return {
        tone: "amber",
        message:
          "当前并发排障槽位繁忙，定时巡检已主动让路（不计入连续失败），请稍后重试。",
      };
    }
    return {
      tone: "amber",
      message: `本次立即巡检被跳过${res.skip_reason ? `（${res.skip_reason}）` : ""}。`,
    };
  }
  if (res.triage_id) {
    return {
      tone: "emerald",
      message: `已触发只读巡检任务（${res.triage_id}），可点击「查看历史」追踪完整轨迹。`,
    };
  }
  return {
    tone: "blue",
    message: "已受理立即巡检请求，后台正在执行只读排查。",
  };
}

// ============================================================================
// Create / Edit Form Draft & Validation
// ============================================================================

export interface CronJobFormDraft {
  name: string;
  presetKey: string;
  cronExpr: string;
  timezone: string;
  nodeIds: string[];
  skillSlugs: string[];
  objective: string;
  maxSteps: number;
  timeoutSec: number;
  notifyMinSeverity: CronNotifyMinSeverity;
  autoHandoffOnCritical: boolean;
}

export function createInitialCronJobDraft(): CronJobFormDraft {
  return {
    name: "",
    presetKey: "hourly",
    cronExpr: "0 * * * *",
    timezone: "Asia/Shanghai",
    nodeIds: [],
    skillSlugs: [],
    objective: "",
    maxSteps: DEFAULT_CRON_MAX_STEPS,
    timeoutSec: DEFAULT_CRON_TIMEOUT_SEC,
    notifyMinSeverity: "warning",
    autoHandoffOnCritical: false,
  };
}

export function createEditCronJobDraft(job: CronJobDTO): CronJobFormDraft {
  const expr = (job.cron_expr ?? "").trim() || "0 * * * *";
  return {
    name: job.name ?? "",
    presetKey: detectCronPresetKey(expr),
    cronExpr: expr,
    timezone: job.timezone || "Asia/Shanghai",
    nodeIds: Array.isArray(job.node_ids) ? [...job.node_ids] : [],
    skillSlugs: Array.isArray(job.skill_slugs) ? [...job.skill_slugs] : [],
    objective: job.objective ?? "",
    maxSteps: job.max_steps || DEFAULT_CRON_MAX_STEPS,
    timeoutSec: job.timeout_sec || DEFAULT_CRON_TIMEOUT_SEC,
    notifyMinSeverity: job.notify_min_severity || "warning",
    autoHandoffOnCritical: Boolean(job.auto_handoff_on_critical),
  };
}

export function validateCronJobForm(
  draft: CronJobFormDraft,
  mode: "create" | "edit"
):
  | { ok: true; payload: CreateCronJobRequest | UpdateCronJobRequest }
  | { ok: false; error: string } {
  const name = draft.name.trim();
  if (!name) {
    return { ok: false, error: "任务名称不能为空" };
  }
  if (Array.from(name).length > MAX_CRON_NAME_RUNES) {
    return {
      ok: false,
      error: `任务名称不能超过 ${MAX_CRON_NAME_RUNES} 个字符`,
    };
  }
  if (/[\x00\r\n]/.test(name)) {
    return { ok: false, error: "任务名称不能包含换行或控制字符" };
  }

  const cronValidation = validateCronExpression(draft.cronExpr);
  if (!cronValidation.ok) {
    return { ok: false, error: cronValidation.error };
  }

  const timezone = draft.timezone.trim();
  if (!timezone) {
    return { ok: false, error: "请选择有效的 IANA 时区" };
  }

  const nodeIds = Array.from(
    new Set(draft.nodeIds.map((id) => id.trim()).filter(Boolean))
  );
  if (nodeIds.length < MIN_CRON_NODES || nodeIds.length > MAX_CRON_NODES) {
    return {
      ok: false,
      error: `目标节点须选择 ${MIN_CRON_NODES}–${MAX_CRON_NODES} 台（当前已选 ${nodeIds.length} 台）`,
    };
  }

  const skillSlugs = Array.from(
    new Set(draft.skillSlugs.map((s) => s.trim()).filter(Boolean))
  );
  if (skillSlugs.length > MAX_CRON_SKILLS) {
    return {
      ok: false,
      error: `最多只能关联 ${MAX_CRON_SKILLS} 个已启用的 Ops Skills`,
    };
  }

  const objective = draft.objective.trim();
  if (!objective) {
    return { ok: false, error: "巡检目标描述不能为空" };
  }
  if (Array.from(objective).length > MAX_CRON_OBJECTIVE_RUNES) {
    return {
      ok: false,
      error: `巡检目标描述不能超过 ${MAX_CRON_OBJECTIVE_RUNES} 个字符`,
    };
  }
  if (objective.includes("\x00")) {
    return { ok: false, error: "巡检目标描述不能包含非法空字符" };
  }

  const maxSteps = Number(draft.maxSteps);
  if (
    !Number.isInteger(maxSteps) ||
    maxSteps < MIN_CRON_MAX_STEPS ||
    maxSteps > MAX_CRON_MAX_STEPS
  ) {
    return {
      ok: false,
      error: `单次最大步数须在 ${MIN_CRON_MAX_STEPS}–${MAX_CRON_MAX_STEPS} 之间`,
    };
  }

  const timeoutSec = Number(draft.timeoutSec);
  if (
    !Number.isInteger(timeoutSec) ||
    timeoutSec < MIN_CRON_TIMEOUT_SEC ||
    timeoutSec > MAX_CRON_TIMEOUT_SEC
  ) {
    return {
      ok: false,
      error: `单次超时时间须在 ${MIN_CRON_TIMEOUT_SEC}–${MAX_CRON_TIMEOUT_SEC} 秒之间`,
    };
  }

  const notifyMinSeverity: CronNotifyMinSeverity =
    draft.notifyMinSeverity === "critical" || draft.notifyMinSeverity === "none"
      ? draft.notifyMinSeverity
      : "warning";

  const basePayload = {
    name,
    cron_expr: cronValidation.normalizedExpr,
    timezone,
    node_ids: nodeIds,
    skill_slugs: skillSlugs,
    objective,
    max_steps: maxSteps,
    timeout_sec: timeoutSec,
    notify_min_severity: notifyMinSeverity,
    auto_handoff_on_critical: Boolean(draft.autoHandoffOnCritical),
  };

  if (mode === "create") {
    return { ok: true, payload: basePayload as CreateCronJobRequest };
  }

  // Edit mode: strictly omit `enabled` so PUT never races with PATCH .../enabled.
  return { ok: true, payload: basePayload as UpdateCronJobRequest };
}

export function formatCronAPIError(
  err: unknown,
  fallback = "定时巡检操作失败，请稍后重试"
): string {
  if (err && typeof err === "object") {
    const e = err as { code?: string; message?: string };
    switch (e.code) {
      case "CRON_INTERVAL_TOO_SHORT":
        return "调度周期过密：Cron 最小触发间隔不得低于 15 分钟。";
      case "CRON_INVALID_EXPRESSION":
        return "Cron 表达式无效，请检查标准 5 字段格式（分 时 日 月 周）。";
      case "CRON_INVALID_TIMEZONE":
        return "所选 IANA 时区无效，请重新选择。";
      case "CRON_JOB_NOT_FOUND":
        return "该定时巡检任务不存在或已被删除，请刷新列表。";
      case "CRON_SCHEDULER_UNAVAILABLE":
        return "定时巡检调度器暂不可用，请稍后重试。";
      default:
        if (typeof e.message === "string" && e.message.trim()) {
          return e.message.trim();
        }
    }
  }
  if (err instanceof Error && err.message.trim()) {
    return err.message.trim();
  }
  return fallback;
}
