/**
 * Pure state-merging reducers for real-time SSE `node_status` (version metadata)
 * and `node_upgrade_updated` events.
 *
 * Kept free of Vite path aliases so Node's native test runner (`node --test`)
 * can execute deterministic unit tests directly.
 */

export type UpgradeStatusValue =
  | "pending"
  | "dispatched"
  | "downloading"
  | "verifying"
  | "applying"
  | "restarting"
  | "canceling"
  | "succeeded"
  | "failed"
  | "rolled_back"
  | "timeout"
  | "canceled";

export interface RealtimeSelfUpdateCap {
  supported: boolean;
  reason?: string;
  runtime_mode?: string;
  verify_release_sig?: string;
  allow_downgrade?: boolean;
}

export interface RealtimeNodeUpgradeState {
  upgradeId: string;
  batchId?: string;
  nodeId: string;
  fromVersion: string;
  targetVersion: string;
  status: UpgradeStatusValue;
  progressPct: number;
  errorCode?: string;
  errorMessage?: string;
  updatedAt: string;
}

export interface NodeUpgradeUpdatedEventInput {
  upgrade_id?: string;
  batch_id?: string;
  node_id?: string;
  from_version?: string;
  target_version?: string;
  status?: UpgradeStatusValue | string;
  progress_pct?: number;
  error_code?: string;
  error_message?: string;
  updated_at?: string;
}

export interface NodeVersionMetaPatch {
  agent_version?: string;
  agent_commit?: string;
  os_name?: string;
  arch?: string;
  capabilities?: string[];
  self_update?: RealtimeSelfUpdateCap | null;
}

const ACTIVE_UPGRADE_STATUSES = new Set<string>([
  "pending",
  "dispatched",
  "downloading",
  "verifying",
  "applying",
  "restarting",
  "canceling",
]);

const TERMINAL_UPGRADE_STATUSES = new Set<string>([
  "succeeded",
  "failed",
  "rolled_back",
  "timeout",
  "canceled",
]);

export function isUpgradeStatusActive(status?: string | null): boolean {
  return Boolean(status && ACTIVE_UPGRADE_STATUSES.has(status));
}

export function isUpgradeStatusTerminal(status?: string | null): boolean {
  return Boolean(status && TERMINAL_UPGRADE_STATUSES.has(status));
}

/**
 * Merges an incoming `node_upgrade_updated` SSE payload into the `upgradesByNodeId`
 * map. Guards against stale out-of-order events for an older upgrade_id and
 * preserves monotonic progress within `downloading`.
 */
export function mergeNodeUpgradeEvent(
  currentMap: Record<string, RealtimeNodeUpgradeState>,
  payload: NodeUpgradeUpdatedEventInput,
  fallbackNowIso: string = new Date().toISOString()
): Record<string, RealtimeNodeUpgradeState> {
  const nodeId = payload.node_id?.trim();
  const upgradeId = payload.upgrade_id?.trim();
  const status = payload.status?.trim() as UpgradeStatusValue | undefined;
  if (!nodeId || !upgradeId || !status) {
    return currentMap;
  }

  const prev = currentMap[nodeId];
  // Never overwrite a newer active task with a delayed event from an older task ID.
  if (
    prev &&
    prev.upgradeId !== upgradeId &&
    isUpgradeStatusActive(prev.status) &&
    isUpgradeStatusTerminal(status)
  ) {
    return currentMap;
  }

  let nextPct =
    typeof payload.progress_pct === "number" && Number.isFinite(payload.progress_pct)
      ? Math.max(0, Math.min(100, Math.round(payload.progress_pct)))
      : prev && prev.upgradeId === upgradeId
        ? prev.progressPct
        : 0;

  // Preserve monotonic download progress for the same upgrade task.
  if (
    prev &&
    prev.upgradeId === upgradeId &&
    prev.status === "downloading" &&
    status === "downloading" &&
    nextPct < prev.progressPct
  ) {
    nextPct = prev.progressPct;
  }

  const nextEntry: RealtimeNodeUpgradeState = {
    upgradeId,
    batchId:
      payload.batch_id !== undefined
        ? payload.batch_id || undefined
        : prev?.upgradeId === upgradeId
          ? prev.batchId
          : undefined,
    nodeId,
    fromVersion:
      payload.from_version ??
      (prev?.upgradeId === upgradeId ? prev.fromVersion : ""),
    targetVersion:
      payload.target_version ??
      (prev?.upgradeId === upgradeId ? prev.targetVersion : ""),
    status,
    progressPct: nextPct,
    errorCode: payload.error_code ?? "",
    errorMessage: payload.error_message ?? "",
    updatedAt: payload.updated_at || fallbackNowIso,
  };

  return {
    ...currentMap,
    [nodeId]: nextEntry,
  };
}

/**
 * Merges optional version/capability metadata from a `node_status` SSE event
 * onto an existing realtime node state object without clobbering untouched fields.
 */
export function mergeNodeVersionMeta<
  T extends {
    agentVersion?: string;
    agentCommit?: string;
    osName?: string;
    arch?: string;
    capabilities?: string[];
    selfUpdate?: RealtimeSelfUpdateCap | null;
  },
>(existing: T | undefined, patch: NodeVersionMetaPatch): {
  agentVersion?: string;
  agentCommit?: string;
  osName?: string;
  arch?: string;
  capabilities?: string[];
  selfUpdate?: RealtimeSelfUpdateCap | null;
} {
  return {
    agentVersion:
      patch.agent_version !== undefined && patch.agent_version !== ""
        ? patch.agent_version
        : existing?.agentVersion,
    agentCommit:
      patch.agent_commit !== undefined
        ? patch.agent_commit
        : existing?.agentCommit,
    osName:
      patch.os_name !== undefined && patch.os_name !== ""
        ? patch.os_name
        : existing?.osName,
    arch:
      patch.arch !== undefined && patch.arch !== ""
        ? patch.arch
        : existing?.arch,
    capabilities:
      patch.capabilities !== undefined
        ? patch.capabilities
        : existing?.capabilities,
    selfUpdate:
      patch.self_update !== undefined
        ? patch.self_update
        : existing?.selfUpdate,
  };
}
