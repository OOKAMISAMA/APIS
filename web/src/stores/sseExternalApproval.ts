/**
 * Pure state-reconciliation helpers for external approval pending counts across
 * SSE `connected`, `external_approval.changed`, HTTP resyncs, and logout resets.
 *
 * Kept free of Vite path aliases so Node's native test runner (`node --test`)
 * can execute deterministic unit tests directly.
 */

export interface ExternalApprovalSyncState {
  externalPendingApprovalsCount: number;
  externalApprovalEventSeq: number;
  externalApprovalSyncEpoch: number;
  lastExternalApprovalExecId: string | null;
  externalApprovalLastServerTimeMs: number;
}

export function createInitialExternalApprovalState(): ExternalApprovalSyncState {
  return {
    externalPendingApprovalsCount: 0,
    externalApprovalEventSeq: 0,
    externalApprovalSyncEpoch: 0,
    lastExternalApprovalExecId: null,
    externalApprovalLastServerTimeMs: 0,
  };
}

export function clampPendingCount(value: unknown, fallback = 0): number {
  if (typeof value !== "number" || !Number.isFinite(value)) {
    return Math.max(0, Math.floor(fallback));
  }
  return Math.max(0, Math.floor(value));
}

export function parseServerTimeMs(serverTime?: string | null): number {
  if (!serverTime) return 0;
  const parsed = Date.parse(serverTime);
  return Number.isFinite(parsed) ? parsed : 0;
}

/**
 * Applies the initial or reconnected SSE `connected` frame's external count.
 */
export function applyConnectedExternalApprovals(
  state: ExternalApprovalSyncState,
  payload: {
    external_pending_approvals_count?: number;
    server_time?: string;
  }
): ExternalApprovalSyncState {
  if (typeof payload.external_pending_approvals_count !== "number") {
    return state;
  }
  const incomingTimeMs = parseServerTimeMs(payload.server_time);
  const nextCount = clampPendingCount(
    payload.external_pending_approvals_count,
    state.externalPendingApprovalsCount
  );
  return {
    ...state,
    externalPendingApprovalsCount: nextCount,
    externalApprovalLastServerTimeMs:
      incomingTimeMs > state.externalApprovalLastServerTimeMs
        ? incomingTimeMs
        : state.externalApprovalLastServerTimeMs,
  };
}

/**
 * Applies a real-time SSE `external_approval.changed` frame.
 * Always advances `externalApprovalEventSeq` so mounted approval queues refresh.
 */
export function applyExternalApprovalChangedEvent(
  state: ExternalApprovalSyncState,
  payload: {
    pending_count?: number;
    exec_id?: string;
    server_time?: string;
  }
): ExternalApprovalSyncState {
  const incomingTimeMs = parseServerTimeMs(payload.server_time);
  const execId =
    typeof payload.exec_id === "string" && payload.exec_id.trim()
      ? payload.exec_id.trim()
      : state.lastExternalApprovalExecId;

  // Reject stale out-of-order SSE frame if server_time explicitly regressed.
  if (
    incomingTimeMs > 0 &&
    state.externalApprovalLastServerTimeMs > 0 &&
    incomingTimeMs < state.externalApprovalLastServerTimeMs
  ) {
    return state;
  }

  return {
    ...state,
    externalPendingApprovalsCount: clampPendingCount(
      payload.pending_count,
      state.externalPendingApprovalsCount
    ),
    externalApprovalEventSeq: state.externalApprovalEventSeq + 1,
    lastExternalApprovalExecId: execId,
    externalApprovalLastServerTimeMs:
      incomingTimeMs > state.externalApprovalLastServerTimeMs
        ? incomingTimeMs
        : state.externalApprovalLastServerTimeMs,
  };
}

/**
 * Applies an HTTP calibration result (`GET /api/v1/external-approvals`) only if
 * neither logout/disconnect (`epoch`) nor a newer SSE event (`eventSeq` /
 * `server_time`) superseded it while the HTTP request was in flight.
 */
export function applyExternalApprovalHttpSync(
  state: ExternalApprovalSyncState,
  capturedEpoch: number,
  capturedEventSeq: number,
  payload: {
    pending_count?: number;
    server_time?: string;
  }
): ExternalApprovalSyncState {
  if (state.externalApprovalSyncEpoch !== capturedEpoch) {
    return state;
  }
  if (state.externalApprovalEventSeq !== capturedEventSeq) {
    return state;
  }
  const incomingTimeMs = parseServerTimeMs(payload.server_time);
  if (
    incomingTimeMs > 0 &&
    state.externalApprovalLastServerTimeMs > 0 &&
    incomingTimeMs < state.externalApprovalLastServerTimeMs
  ) {
    return state;
  }
  return {
    ...state,
    externalPendingApprovalsCount: clampPendingCount(
      payload.pending_count,
      state.externalPendingApprovalsCount
    ),
    externalApprovalLastServerTimeMs:
      incomingTimeMs > state.externalApprovalLastServerTimeMs
        ? incomingTimeMs
        : state.externalApprovalLastServerTimeMs,
  };
}

/**
 * Resets external approval counters on disconnect/logout and advances
 * `externalApprovalSyncEpoch` to invalidate any in-flight HTTP calibration.
 */
export function resetExternalApprovalStateOnDisconnect(
  state: ExternalApprovalSyncState
): ExternalApprovalSyncState {
  return {
    externalPendingApprovalsCount: 0,
    externalApprovalEventSeq: 0,
    externalApprovalSyncEpoch: state.externalApprovalSyncEpoch + 1,
    lastExternalApprovalExecId: null,
    externalApprovalLastServerTimeMs: 0,
  };
}
