/**
 * Pure helpers for the Audit Page "自主排障轨迹" (Triage Runs) tab and TriageRunDrawer.
 *
 * Kept free of Vite path aliases in runtime imports so Node's native test runner
 * (`node --test`) can execute deterministic unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import type {
  CommandExecutionDTO,
  TriageExecutionDTO,
  TriageOriginKind,
  TriageRunDTO,
  TriageRunStatus,
  TriageSeverity,
  TriageTokenUsage,
} from "@/lib/api";

export const TRIAGE_ORIGIN_FILTER_OPTIONS: readonly {
  value: TriageOriginKind | "all";
  label: string;
}[] = [
  { value: "all", label: "全部排障来源" },
  { value: "web_subagent", label: "工作台子代理" },
  { value: "cron_triage", label: "定时巡检" },
  { value: "external_mcp_triage", label: "MCP 委托排障" },
  { value: "external_rest_triage", label: "REST 委托排障" },
] as const;

export const TRIAGE_SEVERITY_FILTER_OPTIONS: readonly {
  value: TriageSeverity | "";
  label: string;
}[] = [
  { value: "", label: "全部严重度" },
  { value: "healthy", label: "健康 (healthy)" },
  { value: "warning", label: "警告 (warning)" },
  { value: "critical", label: "严重 (critical)" },
] as const;

export interface TriageSeverityMeta {
  severity: TriageSeverity;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getTriageSeverityMeta(
  severity?: TriageSeverity | string | null
): TriageSeverityMeta | null {
  switch ((severity ?? "").toLowerCase().trim()) {
    case "healthy":
      return {
        severity: "healthy",
        label: "健康",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "warning":
      return {
        severity: "warning",
        label: "警告",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
      };
    case "critical":
      return {
        severity: "critical",
        label: "严重",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
      };
    default:
      return null;
  }
}

export const TRIAGE_STATUS_FILTER_OPTIONS: readonly {
  value: TriageRunStatus | "";
  label: string;
}[] = [
  { value: "", label: "全部状态" },
  { value: "running", label: "排障中" },
  { value: "completed", label: "已完成" },
  { value: "partial", label: "部分完成" },
  { value: "failed", label: "执行失败" },
  { value: "canceled", label: "已中止" },
] as const;

export interface TriageStatusMeta {
  status: TriageRunStatus;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
  pulse: boolean;
}

export function getTriageStatusMeta(
  status?: TriageRunStatus | string | null
): TriageStatusMeta {
  switch ((status ?? "").toLowerCase().trim()) {
    case "running":
      return {
        status: "running",
        label: "排障中",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
        pulse: true,
      };
    case "completed":
      return {
        status: "completed",
        label: "已完成",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
        pulse: false,
      };
    case "partial":
      return {
        status: "partial",
        label: "部分完成",
        tone: "amber",
        style: SEMANTIC_STYLES.amber,
        pulse: false,
      };
    case "canceled":
      return {
        status: "canceled",
        label: "已中止",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
        pulse: false,
      };
    case "failed":
    default:
      return {
        status: "failed",
        label: "执行失败",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
        pulse: false,
      };
  }
}

export interface TriageOriginMeta {
  origin: TriageOriginKind;
  label: string;
  shortLabel: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getTriageOriginMeta(
  origin?: TriageOriginKind | string | null
): TriageOriginMeta {
  switch ((origin ?? "").toLowerCase().trim()) {
    case "cron_triage":
      return {
        origin: "cron_triage",
        label: "定时巡检",
        shortLabel: "定时巡检",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "external_mcp_triage":
      return {
        origin: "external_mcp_triage",
        label: "MCP 委托排障",
        shortLabel: "MCP 委托",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "external_rest_triage":
      return {
        origin: "external_rest_triage",
        label: "REST 委托排障",
        shortLabel: "REST 委托",
        tone: "blue",
        style: SEMANTIC_STYLES.blue,
      };
    case "web_subagent":
    default:
      return {
        origin: "web_subagent",
        label: "工作台子代理",
        shortLabel: "子代理",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
  }
}

/**
 * Handoff to Workbench is strictly enabled ONLY for `completed` and `partial` terminal runs.
 */
export function canHandoffTriageRun(
  status?: TriageRunStatus | string | null
): boolean {
  const s = (status ?? "").toLowerCase().trim();
  return s === "completed" || s === "partial";
}

export function canCancelTriageRun(
  status?: TriageRunStatus | string | null
): boolean {
  return (status ?? "").toLowerCase().trim() === "running";
}

export function getTriageTotalTokens(usage?: TriageTokenUsage | null): number {
  if (!usage) return 0;
  return (
    Math.max(0, usage.prompt_tokens || 0) +
    Math.max(0, usage.completion_tokens || 0)
  );
}

export function formatCompactTokens(total: number): string {
  if (!Number.isFinite(total) || total <= 0) return "0";
  if (total >= 1_000_000) return `${(total / 1_000_000).toFixed(2)}M`;
  if (total >= 1_000) return `${(total / 1_000).toFixed(1)}k`;
  return String(Math.floor(total));
}

export function resolveHandoffTargetUrl(res: {
  session_id: string;
  workbench_url?: string;
}): string {
  const raw = (res.workbench_url || "").trim();
  if (raw.startsWith("/workbench")) {
    return raw;
  }
  return `/workbench?session=${encodeURIComponent(res.session_id)}`;
}

export function triageExecutionToCommandExecutionDTO(
  exec: TriageExecutionDTO,
  run?: Pick<TriageRunDTO, "origin_kind" | "actor_label" | "parent_session_id"> | null
): CommandExecutionDTO {
  const isBlocked = exec.status === "blocked";
  return {
    id: exec.id,
    session_id: run?.parent_session_id || "",
    node_id: exec.node_id,
    original_command: exec.command,
    final_command: exec.command,
    risk_level: exec.risk_level,
    trigger_type: isBlocked ? "rejected" : "l1_auto",
    reject_reason: isBlocked ? exec.guard_reason : undefined,
    status: exec.status,
    exit_code: exec.exit_code ?? null,
    output_text: exec.output_text,
    truncated: exec.output_truncated,
    duration_ms: exec.duration_ms,
    started_at: exec.started_at ?? null,
    created_at: exec.created_at,
    origin_kind: run?.origin_kind || "web_subagent",
    actor_label: run?.actor_label,
    tool_name: "execute_command",
    approval_mode: isBlocked ? "blocked" : "none_l1",
    triage_run_id: exec.triage_run_id,
  };
}

/**
 * Latest-request race guard pairing a monotonic sequence number with an
 * AbortController so rapid drawer switches (A -> B) or overlapping refreshes
 * deterministically abort and discard stale responses (L-04).
 */
export interface LatestRequestGuard {
  start: () => { seq: number; signal: AbortSignal };
  isCurrent: (seq: number, signal: AbortSignal) => boolean;
  cancelAll: () => void;
  /** Permanently latches this guard as disposed (component unmounted). */
  dispose: () => void;
  /** Reports whether dispose() has been called. */
  isDisposed: () => boolean;
}

/**
 * Verifies whether an async drawer mutation (such as cancel A) is still
 * allowed to update drawer state or trigger `loadDetail(targetId)` without
 * clobbering a newly opened triage run B or a closed drawer (L-04 / M-04).
 */
export function shouldApplyTriageDrawerMutation(
  isOpen: boolean,
  currentTriageId: string | null,
  targetTriageId: string | null
): boolean {
  const current = (currentTriageId || "").trim();
  const target = (targetTriageId || "").trim();
  return isOpen && current !== "" && current === target;
}

/**
 * Returns `detail` ONLY when it matches the currently active `triageId`,
 * preventing run A's stale detail from flashing on the first render frame
 * after switching the drawer from A to B (M-04).
 */
export function resolveDrawerActiveDetail<
  T extends { id?: string; run?: { id?: string } | null },
>(detail: T | null, triageId: string | null): T | null {
  const target = (triageId || "").trim();
  if (!detail || !target) return null;
  const detailId = (detail.run?.id ?? detail.id ?? "").trim();
  return detailId === target ? detail : null;
}

export function createLatestRequestGuard(): LatestRequestGuard {
  let currentSeq = 0;
  let activeController: AbortController | null = null;
  let disposed = false;

  return {
    start() {
      activeController?.abort();
      if (disposed) {
        const aborted = new AbortController();
        aborted.abort();
        currentSeq += 1;
        return { seq: -1, signal: aborted.signal };
      }
      const controller = new AbortController();
      activeController = controller;
      currentSeq += 1;
      return { seq: currentSeq, signal: controller.signal };
    },
    isCurrent(seq, signal) {
      return !disposed && seq > 0 && seq === currentSeq && !signal.aborted;
    },
    cancelAll() {
      currentSeq += 1;
      activeController?.abort();
      activeController = null;
    },
    dispose() {
      disposed = true;
      currentSeq += 1;
      activeController?.abort();
      activeController = null;
    },
    isDisposed() {
      return disposed;
    },
  };
}
