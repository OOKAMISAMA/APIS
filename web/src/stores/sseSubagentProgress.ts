/**
 * Pure state-reconciliation reducer for real-time `subagent.progress` SSE events.
 *
 * Guarantees:
 * 1. Session isolation: events for non-active sessions are ignored (anti-crosstalk).
 * 2. Terminal state locking: once a subagent reaches completed/partial/failed/canceled,
 *    delayed running or older progress frames cannot regress it.
 * 3. Out-of-order monotonic write-back protection: running updates reject regressed
 *    timestamps, regressed step counts, or regressed exec/duration counters.
 * 4. Clean reset on session switch, unmount, and logout/disconnect.
 *
 * Kept free of Vite path aliases in runtime imports so Node's native test runner
 * (`node --test`) can execute deterministic unit tests directly.
 */

import type { TriageRunStatus } from "@/lib/api";

export interface RealtimeSubagentProgress {
  key: string;
  sessionId: string;
  messageId?: string;
  toolCallId: string;
  triageId: string;
  status: TriageRunStatus;
  stepsUsed: number;
  maxSteps: number;
  execCount: number;
  latestNodeId?: string;
  latestCommand?: string;
  durationMs: number;
  summaryPreview?: string;
  lastTimestampMs: number;
  updatedAt: number;
}

export interface SubagentProgressEventInput {
  session_id?: string;
  message_id?: string;
  tool_call_id?: string;
  tool_name?: string;
  triage_id?: string;
  status?: string;
  steps_used?: number;
  max_steps?: number;
  exec_count?: number;
  latest_node_id?: string;
  latest_command?: string;
  duration_ms?: number;
  summary_preview?: string;
  timestamp?: string;
}

export const SPAWN_READONLY_SUBAGENT_TOOL = "spawn_readonly_subagent";

/**
 * Maximum number of terminal subagent entries retained in memory per active
 * session to prevent unbounded map growth in long-lived sessions (L-04).
 */
export const MAX_TERMINAL_SUBAGENT_ENTRIES = 100;

export interface SubagentProgressApplyResult {
  map: Record<string, RealtimeSubagentProgress>;
  accepted: boolean;
  entry?: RealtimeSubagentProgress;
}

export function isTerminalSubagentStatus(status: string | undefined): boolean {
  const s = (status || "").trim().toLowerCase();
  return (
    s === "completed" ||
    s === "partial" ||
    s === "failed" ||
    s === "canceled"
  );
}

export function normalizeSubagentStatus(
  status: string | undefined,
  fallback: TriageRunStatus = "running"
): TriageRunStatus {
  const s = (status || "").trim().toLowerCase();
  switch (s) {
    case "running":
    case "completed":
    case "partial":
    case "failed":
    case "canceled":
      return s;
    case "cancelled":
    case "aborted":
      return "canceled";
    case "error":
      return "failed";
    default:
      return fallback;
  }
}

export function resolveSubagentProgressKey(input: {
  tool_call_id?: string;
  triage_id?: string;
}): string {
  const toolCallId = (input.tool_call_id || "").trim();
  if (toolCallId) return toolCallId;
  const triageId = (input.triage_id || "").trim();
  if (triageId) return triageId;
  return "";
}

function parseTimestampMs(raw?: string): number {
  if (!raw) return 0;
  const parsed = Date.parse(raw);
  return Number.isFinite(parsed) ? parsed : 0;
}

function clampNonNegativeInt(value: unknown, fallback = 0): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) {
    return fallback;
  }
  return Math.floor(value);
}

function evictExcessTerminalEntries(
  map: Record<string, RealtimeSubagentProgress>,
  maxTerminalEntries: number
): Record<string, RealtimeSubagentProgress> {
  if (maxTerminalEntries <= 0) return map;
  const terminalEntries: Array<[string, RealtimeSubagentProgress]> = [];
  for (const [k, entry] of Object.entries(map)) {
    if (isTerminalSubagentStatus(entry.status)) {
      terminalEntries.push([k, entry]);
    }
  }
  if (terminalEntries.length <= maxTerminalEntries) {
    return map;
  }
  // Evict oldest terminal entries first (ascending updatedAt, tie-break key).
  terminalEntries.sort((a, b) => {
    if (a[1].updatedAt !== b[1].updatedAt) {
      return a[1].updatedAt - b[1].updatedAt;
    }
    return a[0].localeCompare(b[0]);
  });
  const toRemove = terminalEntries.length - maxTerminalEntries;
  const pruned = { ...map };
  for (let i = 0; i < toRemove; i++) {
    delete pruned[terminalEntries[i][0]];
  }
  return pruned;
}

/**
 * Merges a single `subagent.progress` SSE frame into the active session's
 * progress map and explicitly reports whether the frame was accepted (not
 * rejected by session isolation, tool_name guard, terminal lock, or out-of-order
 * regression). Caps terminal entries at `maxTerminalEntries` (L-04).
 */
export function applySubagentProgressEventWithMeta(
  prevMap: Record<string, RealtimeSubagentProgress>,
  activeSessionId: string | null,
  payload: SubagentProgressEventInput,
  receivedAt: number = Date.now(),
  maxTerminalEntries: number = MAX_TERMINAL_SUBAGENT_ENTRIES
): SubagentProgressApplyResult {
  const eventSessionId = (payload.session_id || "").trim();
  const activeId = (activeSessionId || "").trim();

  // Strict session isolation: never accept cross-session or sessionless events.
  if (!activeId || !eventSessionId || eventSessionId !== activeId) {
    return { map: prevMap, accepted: false };
  }

  // Strictly require tool_name === "spawn_readonly_subagent" (reject missing or mismatched tool_name, L-04).
  const toolName = (payload.tool_name || "").trim();
  if (toolName !== SPAWN_READONLY_SUBAGENT_TOOL) {
    return { map: prevMap, accepted: false };
  }

  const toolCallId = (payload.tool_call_id || "").trim();
  const triageId = (payload.triage_id || "").trim();
  let key = resolveSubagentProgressKey({
    tool_call_id: toolCallId,
    triage_id: triageId,
  });
  if (!key) {
    return { map: prevMap, accepted: false };
  }

  // If keyed previously by triageId and now toolCallId arrives (or vice versa), find existing entry.
  let existing = prevMap[key];
  let legacyKeyToDelete: string | null = null;
  if (!existing && triageId) {
    for (const [k, entry] of Object.entries(prevMap)) {
      if (entry.triageId && entry.triageId === triageId) {
        existing = entry;
        if (toolCallId && k !== toolCallId) {
          key = toolCallId;
          legacyKeyToDelete = k;
        } else {
          key = k;
        }
        break;
      }
    }
  }
  if (!existing && toolCallId) {
    for (const [k, entry] of Object.entries(prevMap)) {
      if (entry.toolCallId && entry.toolCallId === toolCallId) {
        existing = entry;
        key = k;
        break;
      }
    }
  }

  const incomingStatus = normalizeSubagentStatus(
    payload.status,
    existing?.status ?? "running"
  );
  const incomingTsMs = parseTimestampMs(payload.timestamp);
  const incomingSteps = clampNonNegativeInt(
    payload.steps_used,
    existing?.stepsUsed ?? 0
  );
  const incomingMaxSteps =
    clampNonNegativeInt(payload.max_steps, 0) || existing?.maxSteps || 6;
  const incomingExecCount = clampNonNegativeInt(
    payload.exec_count,
    existing?.execCount ?? 0
  );
  const incomingDurationMs = clampNonNegativeInt(
    payload.duration_ms,
    existing?.durationMs ?? 0
  );

  if (existing) {
    // Terminal state lock: once terminal, never allow regression back to running or older frame.
    if (isTerminalSubagentStatus(existing.status)) {
      if (!isTerminalSubagentStatus(incomingStatus)) {
        return { map: prevMap, accepted: false };
      }
      // If both terminal, only allow filling missing metadata (e.g. triageId or summaryPreview)
      // when timestamp didn't regress.
      if (
        incomingTsMs > 0 &&
        existing.lastTimestampMs > 0 &&
        incomingTsMs < existing.lastTimestampMs
      ) {
        return { map: prevMap, accepted: false };
      }
      const nextTerminal: RealtimeSubagentProgress = {
        ...existing,
        key,
        toolCallId: existing.toolCallId || toolCallId,
        triageId: existing.triageId || triageId,
        messageId: existing.messageId || payload.message_id?.trim() || undefined,
        stepsUsed: Math.max(existing.stepsUsed, incomingSteps),
        maxSteps: Math.max(existing.maxSteps, incomingMaxSteps),
        execCount: Math.max(existing.execCount, incomingExecCount),
        durationMs: Math.max(existing.durationMs, incomingDurationMs),
        summaryPreview:
          existing.summaryPreview || payload.summary_preview?.trim() || undefined,
        lastTimestampMs: Math.max(existing.lastTimestampMs, incomingTsMs),
        updatedAt: receivedAt,
      };
      const nextMap = { ...prevMap, [key]: nextTerminal };
      if (legacyKeyToDelete) {
        delete nextMap[legacyKeyToDelete];
      }
      return {
        map: evictExcessTerminalEntries(nextMap, maxTerminalEntries),
        accepted: true,
        entry: nextTerminal,
      };
    }

    // Both non-terminal (running): enforce monotonic ordering against out-of-order delivery.
    if (!isTerminalSubagentStatus(incomingStatus)) {
      if (
        incomingTsMs > 0 &&
        existing.lastTimestampMs > 0 &&
        incomingTsMs < existing.lastTimestampMs
      ) {
        return { map: prevMap, accepted: false };
      }
      if (incomingSteps < existing.stepsUsed) {
        return { map: prevMap, accepted: false };
      }
      if (
        incomingSteps === existing.stepsUsed &&
        incomingExecCount < existing.execCount
      ) {
        return { map: prevMap, accepted: false };
      }
      if (
        incomingSteps === existing.stepsUsed &&
        incomingExecCount === existing.execCount &&
        incomingDurationMs < existing.durationMs
      ) {
        return { map: prevMap, accepted: false };
      }
    }
  }

  const nextEntry: RealtimeSubagentProgress = {
    key,
    sessionId: eventSessionId,
    messageId: payload.message_id?.trim() || existing?.messageId,
    toolCallId: toolCallId || existing?.toolCallId || "",
    triageId: triageId || existing?.triageId || "",
    status: incomingStatus,
    stepsUsed: existing ? Math.max(existing.stepsUsed, incomingSteps) : incomingSteps,
    maxSteps: incomingMaxSteps,
    execCount: existing ? Math.max(existing.execCount, incomingExecCount) : incomingExecCount,
    latestNodeId: payload.latest_node_id?.trim() || existing?.latestNodeId,
    latestCommand: payload.latest_command?.trim() || existing?.latestCommand,
    durationMs: existing ? Math.max(existing.durationMs, incomingDurationMs) : incomingDurationMs,
    summaryPreview: payload.summary_preview?.trim() || existing?.summaryPreview,
    lastTimestampMs: Math.max(existing?.lastTimestampMs ?? 0, incomingTsMs),
    updatedAt: receivedAt,
  };

  const nextMap = { ...prevMap, [key]: nextEntry };
  if (legacyKeyToDelete) {
    delete nextMap[legacyKeyToDelete];
  }
  return {
    map: evictExcessTerminalEntries(nextMap, maxTerminalEntries),
    accepted: true,
    entry: nextEntry,
  };
}

/**
 * Merges a single `subagent.progress` SSE frame into the active session's
 * progress map with session isolation, terminal locking, and monotonic ordering.
 */
export function applySubagentProgressEvent(
  prevMap: Record<string, RealtimeSubagentProgress>,
  activeSessionId: string | null,
  payload: SubagentProgressEventInput,
  receivedAt: number = Date.now(),
  maxTerminalEntries: number = MAX_TERMINAL_SUBAGENT_ENTRIES
): Record<string, RealtimeSubagentProgress> {
  return applySubagentProgressEventWithMeta(
    prevMap,
    activeSessionId,
    payload,
    receivedAt,
    maxTerminalEntries
  ).map;
}

/**
 * Returns true strictly when the reducer accepted the frame AND the reconciled
 * status is still `running`, preventing delayed/terminal-locked frames from
 * flipping Workbench `isRunning` back to true (L-04).
 */
export function shouldSubagentProgressSetRunning(
  result: SubagentProgressApplyResult
): boolean {
  return result.accepted && result.entry?.status === "running";
}

/**
 * Optimistically locks a tracked subagent entry to `canceled` when the user
 * clicks the single-card Abort button, preventing delayed running frames from
 * reviving the spinner.
 */
export function markSubagentProgressCanceled(
  prevMap: Record<string, RealtimeSubagentProgress>,
  identifier: string,
  nowMs: number = Date.now()
): Record<string, RealtimeSubagentProgress> {
  const clean = (identifier || "").trim();
  if (!clean) return prevMap;

  let matchedKey: string | null = null;
  if (prevMap[clean]) {
    matchedKey = clean;
  } else {
    for (const [k, entry] of Object.entries(prevMap)) {
      if (entry.triageId === clean || entry.toolCallId === clean) {
        matchedKey = k;
        break;
      }
    }
  }
  if (!matchedKey) return prevMap;

  const existing = prevMap[matchedKey];
  if (isTerminalSubagentStatus(existing.status)) {
    return prevMap;
  }

  return {
    ...prevMap,
    [matchedKey]: {
      ...existing,
      status: "canceled",
      updatedAt: nowMs,
    },
  };
}

/**
 * Looks up live subagent progress by either `toolCallId` or `triageId`.
 */
export function findSubagentProgress(
  map: Record<string, RealtimeSubagentProgress>,
  toolCallId?: string,
  triageId?: string
): RealtimeSubagentProgress | undefined {
  const cleanTool = (toolCallId || "").trim();
  if (cleanTool && map[cleanTool]) {
    return map[cleanTool];
  }
  const cleanTriage = (triageId || "").trim();
  if (cleanTriage && map[cleanTriage]) {
    return map[cleanTriage];
  }
  for (const entry of Object.values(map)) {
    if (cleanTool && entry.toolCallId === cleanTool) return entry;
    if (cleanTriage && entry.triageId === cleanTriage) return entry;
  }
  return undefined;
}
