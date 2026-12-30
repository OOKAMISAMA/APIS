export type ToolCardStatus =
  | "pending"
  | "running"
  | "success"
  | "failed"
  | "rejected"
  | "timeout"
  | "canceled"
  | "disconnected";

export interface ExecutionTimingInput {
  status: string;
  trigger_type?: string;
  exit_code?: number | null;
  duration_ms?: number | null;
  elapsed_ms?: number | null;
  started_at?: string | null;
  created_at?: string | null;
}

export interface RunningAnchorOptions {
  nowMs?: number;
  serverTimeMs?: number;
}

export interface MergeLoadedToolCardsOptions {
  requestStartedAtMs?: number;
  sseMutationTimeByTaskId?: ReadonlyMap<string, number>;
}

export function clampNonNegativeMs(ms: number | null | undefined): number {
  if (typeof ms !== "number" || !Number.isFinite(ms) || ms <= 0) {
    return 0;
  }
  return ms;
}

export function isTerminalToolCardStatus(status: ToolCardStatus): boolean {
  return (
    status === "success" ||
    status === "failed" ||
    status === "rejected" ||
    status === "timeout" ||
    status === "canceled" ||
    status === "disconnected"
  );
}

export function mapExecutionStatus(
  exec: Pick<ExecutionTimingInput, "status" | "trigger_type" | "exit_code">
): ToolCardStatus {
  const s = (exec.status || "").toLowerCase().trim();
  if (s === "pending" || s === "awaiting_approval" || s === "waiting_approval") {
    return "pending";
  }
  if (s === "running" || s === "dispatched" || s === "executing") {
    return "running";
  }
  if (s === "rejected" || exec.trigger_type === "rejected") {
    return "rejected";
  }
  if (s === "timeout" || s === "timed_out") {
    return "timeout";
  }
  if (s === "aborted" || s === "cancelled" || s === "canceled") {
    return "canceled";
  }
  if (
    s === "disconnected" ||
    s === "agent_disconnected" ||
    s === "connection_lost" ||
    s === "unknown"
  ) {
    return "disconnected";
  }
  if (s === "failed" || s === "error") {
    return "failed";
  }
  if (typeof exec.exit_code === "number") {
    return exec.exit_code === 0 ? "success" : "failed";
  }
  return "success";
}

export function mapCommandDoneStatus(
  rawStatus?: string,
  exitCode?: number | null
): ToolCardStatus {
  const s = (rawStatus || "").toLowerCase().trim();
  if (s === "rejected") {
    return "rejected";
  }
  if (s === "timeout" || s === "timed_out") {
    return "timeout";
  }
  if (s === "aborted" || s === "cancelled" || s === "canceled") {
    return "canceled";
  }
  if (
    s === "disconnected" ||
    s === "agent_disconnected" ||
    s === "connection_lost" ||
    s === "unknown"
  ) {
    return "disconnected";
  }
  if (
    s === "failed" ||
    s === "error" ||
    (typeof exitCode === "number" && exitCode !== 0)
  ) {
    return "failed";
  }
  return "success";
}

/**
 * Resolves a local monotonic wall-clock anchor (`startedAtMs`) for a running
 * execution, preferring server-computed `elapsed_ms` (immune to client clock
 * skew) and falling back to `(serverTimeMs - started_at)`, `started_at`,
 * `duration_ms`, or legacy `created_at`.
 */
export function resolveRunningStartedAtMs(
  exec: ExecutionTimingInput,
  options: RunningAnchorOptions = {}
): number | undefined {
  if (mapExecutionStatus(exec) !== "running") {
    return undefined;
  }

  const nowMs =
    typeof options.nowMs === "number" && Number.isFinite(options.nowMs)
      ? options.nowMs
      : Date.now();

  if (typeof exec.elapsed_ms === "number" && Number.isFinite(exec.elapsed_ms)) {
    return nowMs - clampNonNegativeMs(exec.elapsed_ms);
  }

  const rawStart = exec.started_at || exec.created_at || "";
  const parsedStart = rawStart ? Date.parse(rawStart) : Number.NaN;

  if (
    typeof options.serverTimeMs === "number" &&
    Number.isFinite(options.serverTimeMs) &&
    Number.isFinite(parsedStart)
  ) {
    return nowMs - clampNonNegativeMs(options.serverTimeMs - parsedStart);
  }

  if (exec.started_at) {
    const parsedExplicitStart = Date.parse(exec.started_at);
    if (Number.isFinite(parsedExplicitStart)) {
      return Math.min(nowMs, parsedExplicitStart);
    }
  }

  if (
    typeof exec.duration_ms === "number" &&
    Number.isFinite(exec.duration_ms) &&
    exec.duration_ms > 0
  ) {
    return nowMs - exec.duration_ms;
  }

  if (Number.isFinite(parsedStart)) {
    return Math.min(nowMs, parsedStart);
  }

  return nowMs;
}

export function resolveInitialCardDurationMs(exec: ExecutionTimingInput): number {
  const status = mapExecutionStatus(exec);
  if (
    status === "running" &&
    typeof exec.elapsed_ms === "number" &&
    Number.isFinite(exec.elapsed_ms)
  ) {
    return clampNonNegativeMs(exec.elapsed_ms);
  }
  return clampNonNegativeMs(exec.duration_ms);
}

export function computeCardElapsedMs(
  card: {
    status: ToolCardStatus;
    startedAtMs?: number;
    durationMs: number;
  },
  nowMs: number = Date.now()
): number {
  if (card.status !== "running") {
    return clampNonNegativeMs(card.durationMs);
  }
  const baseStart =
    typeof card.startedAtMs === "number" && Number.isFinite(card.startedAtMs)
      ? card.startedAtMs
      : nowMs - clampNonNegativeMs(card.durationMs);
  return clampNonNegativeMs(nowMs - baseStart);
}

export function formatCardDuration(ms: number): string {
  const safe = clampNonNegativeMs(ms);
  if (safe <= 0) return "0.0s";
  if (safe < 60000) return `${(safe / 1000).toFixed(1)}s`;
  const m = Math.floor(safe / 60000);
  const s = Math.floor((safe % 60000) / 1000);
  return `${m}m${s}s`;
}

export function applyCommandStreamCardUpdate<
  T extends {
    status: ToolCardStatus;
    startedAtMs?: number;
    outputText: string;
    stderrText?: string;
    truncated: boolean;
  },
>(
  card: T,
  chunk: string,
  stream: string | undefined,
  appendOutput: (prev: string, chunk: string) => { text: string; truncated: boolean },
  nowMs: number = Date.now()
): T {
  const appended = appendOutput(card.outputText, chunk);
  const nextStatus: ToolCardStatus =
    card.status === "pending" ? "running" : card.status;
  return {
    ...card,
    status: nextStatus,
    startedAtMs: card.startedAtMs ?? nowMs,
    outputText: appended.text,
    stderrText:
      stream === "stderr" ? (card.stderrText || "") + chunk : card.stderrText,
    truncated: card.truncated || appended.truncated,
  };
}

export function applyCommandDoneCardUpdate<
  T extends {
    status: ToolCardStatus;
    exitCode?: number | null;
    durationMs: number;
    startedAtMs?: number;
    truncated: boolean;
    isPendingApproval: boolean;
  },
>(
  card: T,
  evt: {
    status?: string;
    exit_code?: number | null;
    duration_ms?: number;
    truncated?: boolean;
  },
  nowMs: number = Date.now()
): T {
  const nextStatus = mapCommandDoneStatus(evt.status, evt.exit_code);
  const hasServerDuration =
    typeof evt.duration_ms === "number" &&
    Number.isFinite(evt.duration_ms) &&
    evt.duration_ms >= 0;
  const fallbackDuration =
    typeof card.startedAtMs === "number" && Number.isFinite(card.startedAtMs)
      ? clampNonNegativeMs(nowMs - card.startedAtMs)
      : clampNonNegativeMs(card.durationMs);
  return {
    ...card,
    status: nextStatus,
    exitCode: evt.exit_code ?? card.exitCode,
    durationMs: hasServerDuration ? evt.duration_ms! : fallbackDuration,
    truncated: Boolean(evt.truncated ?? card.truncated),
    isPendingApproval: false,
  };
}

export function applyCancelCardUpdate<
  T extends {
    status: ToolCardStatus;
    startedAtMs?: number;
    durationMs: number;
    outputText: string;
    isPendingApproval: boolean;
  },
>(card: T, notice: string, nowMs: number = Date.now()): T {
  const frozenDurationMs =
    card.status === "running" &&
    typeof card.startedAtMs === "number" &&
    Number.isFinite(card.startedAtMs)
      ? clampNonNegativeMs(nowMs - card.startedAtMs)
      : clampNonNegativeMs(card.durationMs);

  return {
    ...card,
    status: "canceled",
    durationMs: frozenDurationMs,
    isPendingApproval: false,
    outputText:
      notice && !card.outputText.includes(notice)
        ? card.outputText + (card.outputText ? "\n" : "") + notice
        : card.outputText,
  };
}

/**
 * Reconciles a freshly fetched `loadSessionDetail` card list against current
 * in-memory cards for the same session so stale HTTP responses cannot regress
 * SSE-advanced terminal cards back to `running`/`pending`, drop live stream
 * output, or wipe SSE-created cards that arrived while the fetch was in flight.
 */
export function mergeLoadedToolCards<
  T extends {
    taskId: string;
    sessionId: string;
    status: ToolCardStatus;
    startedAtMs?: number;
    durationMs: number;
    outputText: string;
    truncated: boolean;
    autoApproveBlocked?: boolean;
    autoApproveBlockCode?: string;
    autoApproveBlockReason?: string;
    reviewSource?: string;
    reviewDecision?: string;
    reviewModel?: string;
    reviewReason?: string;
    reviewLatencyMs?: number;
  },
>(
  prevCards: T[],
  loadedCards: T[],
  sessionId: string,
  options: MergeLoadedToolCardsOptions = {}
): T[] {
  const prevSameSession = prevCards.filter((c) => c.sessionId === sessionId);
  if (prevSameSession.length === 0) {
    return loadedCards;
  }

  const prevByTaskId = new Map<string, T>();
  for (const card of prevSameSession) {
    prevByTaskId.set(card.taskId, card);
  }

  const loadedTaskIds = new Set<string>();
  const merged: T[] = loadedCards.map((loaded) => {
    loadedTaskIds.add(loaded.taskId);
    const prev = prevByTaskId.get(loaded.taskId);
    if (!prev) {
      return loaded;
    }

    // Never regress an SSE-terminal card back to running/pending.
    if (
      isTerminalToolCardStatus(prev.status) &&
      !isTerminalToolCardStatus(loaded.status)
    ) {
      return prev;
    }

    // Never regress a running card back to pending approval.
    if (prev.status === "running" && loaded.status === "pending") {
      return prev;
    }

    // Both running: keep richer live streamed output and authoritative anchor.
    if (prev.status === "running" && loaded.status === "running") {
      return {
        ...loaded,
        startedAtMs: loaded.startedAtMs ?? prev.startedAtMs,
        outputText:
          prev.outputText.length > loaded.outputText.length
            ? prev.outputText
            : loaded.outputText,
        truncated: prev.truncated || loaded.truncated,
        reviewSource: loaded.reviewSource ?? prev.reviewSource,
        reviewDecision: loaded.reviewDecision ?? prev.reviewDecision,
        reviewModel: loaded.reviewModel ?? prev.reviewModel,
        reviewReason: loaded.reviewReason ?? prev.reviewReason,
        reviewLatencyMs: loaded.reviewLatencyMs ?? prev.reviewLatencyMs,
      };
    }

    // Loaded is terminal: prefer authoritative server record, keeping any live
    // output if backend audit output happens to be empty.
    if (isTerminalToolCardStatus(loaded.status)) {
      return {
        ...loaded,
        outputText: loaded.outputText || prev.outputText,
        truncated: loaded.truncated || prev.truncated,
        reviewSource: loaded.reviewSource ?? prev.reviewSource,
        reviewDecision: loaded.reviewDecision ?? prev.reviewDecision,
        reviewModel: loaded.reviewModel ?? prev.reviewModel,
        reviewReason: loaded.reviewReason ?? prev.reviewReason,
        reviewLatencyMs: loaded.reviewLatencyMs ?? prev.reviewLatencyMs,
      };
    }

    // Pending approval: prefer loaded snapshot while preserving newer SSE
    // review/block metadata if the snapshot raced ahead of an SSE update.
    return {
      ...loaded,
      autoApproveBlocked: loaded.autoApproveBlocked ?? prev.autoApproveBlocked,
      autoApproveBlockCode:
        loaded.autoApproveBlockCode ?? prev.autoApproveBlockCode,
      autoApproveBlockReason:
        loaded.autoApproveBlockReason ?? prev.autoApproveBlockReason,
      reviewSource: loaded.reviewSource ?? prev.reviewSource,
      reviewDecision: loaded.reviewDecision ?? prev.reviewDecision,
      reviewModel: loaded.reviewModel ?? prev.reviewModel,
      reviewReason: loaded.reviewReason ?? prev.reviewReason,
      reviewLatencyMs: loaded.reviewLatencyMs ?? prev.reviewLatencyMs,
    };
  });

  // Preserve SSE-created cards for this session that arrived while the HTTP
  // snapshot request was already in flight.
  const requestStartedAtMs = options.requestStartedAtMs;
  const sseMutationTimeByTaskId = options.sseMutationTimeByTaskId;
  if (
    typeof requestStartedAtMs === "number" &&
    sseMutationTimeByTaskId &&
    sseMutationTimeByTaskId.size > 0
  ) {
    for (const prev of prevSameSession) {
      if (loadedTaskIds.has(prev.taskId)) continue;
      const mutatedAt = sseMutationTimeByTaskId.get(prev.taskId);
      if (typeof mutatedAt === "number" && mutatedAt >= requestStartedAtMs) {
        merged.push(prev);
      }
    }
  }

  return merged;
}
