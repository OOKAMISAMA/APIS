import { create } from "zustand";
import {
  api,
  type AgentUpgradeDTO,
  type NodeMetrics,
  type NodeStatus,
  type PendingApprovalDTO,
  type SelfUpdateCapabilityDTO,
} from "@/lib/api";
import type { SSEConnectionStatus } from "@/lib/semantics";
import {
  APISSEClient,
  type APISSEEventEnvelope,
  type SSEAIEventPayload,
  type SSEConnectedPayload,
  type SSEExternalApprovalChangedPayload,
  type SSENodeHeartbeatPayload,
  type SSENodeStatusPayload,
  type SSENodeUpgradeUpdatedPayload,
} from "@/lib/sse";
import {
  applyConnectedExternalApprovals,
  applyExternalApprovalChangedEvent,
  applyExternalApprovalHttpSync,
  clampPendingCount,
  resetExternalApprovalStateOnDisconnect,
} from "@/stores/sseExternalApproval";
import {
  mergeNodeUpgradeEvent,
  mergeNodeVersionMeta,
  type RealtimeNodeUpgradeState,
} from "@/stores/sseUpgradeReducer";
import {
  applySubagentProgressEventWithMeta,
  markSubagentProgressCanceled,
  type RealtimeSubagentProgress,
} from "@/stores/sseSubagentProgress";

export type { RealtimeNodeUpgradeState, RealtimeSubagentProgress };

export interface RealtimeNodeState {
  nodeId: string;
  name?: string;
  status: NodeStatus;
  viaRelayNodeId?: string | null;
  reason?: string;
  metrics?: NodeMetrics | null;
  lastHeartbeatAt?: string | null;
  agentVersion?: string;
  agentCommit?: string;
  osName?: string;
  arch?: string;
  capabilities?: string[];
  selfUpdate?: SelfUpdateCapabilityDTO | null;
  updatedAt: string;
}

export interface SSEEventRecord {
  id: string;
  type: APISSEEventEnvelope["type"];
  sessionId?: string;
  nodeId?: string;
  taskId?: string;
  summary: string;
  payload: unknown;
  receivedAt: number;
}

export type AIEventListener = (event: SSEAIEventPayload) => void;
export type ExternalApprovalEventListener = (
  event: SSEExternalApprovalChangedPayload
) => void;

const MAX_RECENT_EVENTS = 100;

let sseClientSingleton: APISSEClient | null = null;
let eventSequence = 0;
let inFlightExternalApprovalSync: Promise<void> | null = null;
const aiEventListeners = new Set<AIEventListener>();
const externalApprovalListeners = new Set<ExternalApprovalEventListener>();

function nextEventId(): string {
  eventSequence += 1;
  return `evt-${Date.now()}-${eventSequence}`;
}

function summarizeEvent(envelope: APISSEEventEnvelope): {
  sessionId?: string;
  nodeId?: string;
  taskId?: string;
  summary: string;
} {
  const raw = (envelope.payload ?? {}) as Record<string, unknown>;
  const sessionId =
    typeof raw.session_id === "string" ? raw.session_id : undefined;
  const nodeId = typeof raw.node_id === "string" ? raw.node_id : undefined;
  const taskId = typeof raw.task_id === "string" ? raw.task_id : undefined;

  switch (envelope.type) {
    case "connected":
      return { summary: "SSE 实时事件通道握手成功" };
    case "resync_required":
      return { summary: "SSE 检测到断线或慢消费缺口，正在同步最新状态" };
    case "node_status": {
      const status = typeof raw.new_status === "string" ? raw.new_status : "";
      const relay =
        typeof raw.via_relay_node_id === "string" && raw.via_relay_node_id
          ? ` (via ${raw.via_relay_node_id})`
          : "";
      return {
        nodeId,
        summary: `节点 ${nodeId ?? "unknown"} 状态变更 -> ${status}${relay}`,
      };
    }
    case "node_heartbeat":
      return {
        nodeId,
        summary: `收到节点 ${nodeId ?? "unknown"} 心跳指标`,
      };
    case "node_upgrade_updated": {
      const status = typeof raw.status === "string" ? raw.status : "";
      const targetVer =
        typeof raw.target_version === "string" ? raw.target_version : "";
      return {
        nodeId,
        summary: `节点 ${nodeId ?? "unknown"} 升级状态 -> ${status}${targetVer ? ` (${targetVer})` : ""}`,
      };
    }
    case "external_approval.changed": {
      const pending =
        typeof raw.pending_count === "number" ? raw.pending_count : 0;
      const execId =
        typeof raw.exec_id === "string" && raw.exec_id ? ` (${raw.exec_id})` : "";
      return {
        taskId: typeof raw.exec_id === "string" ? raw.exec_id : undefined,
        summary: `外部待审批队列更新 -> 待审批 ${pending} 条${execId}`,
      };
    }
    case "approval_reviewing": {
      const model =
        typeof raw.review_model === "string" && raw.review_model.trim()
          ? ` (${raw.review_model.trim()})`
          : "";
      return {
        sessionId,
        nodeId,
        taskId:
          taskId ||
          (typeof raw.tool_call_id === "string" ? raw.tool_call_id : undefined),
        summary: `AI 安全审查中${model}`,
      };
    }
    case "approval_required":
      return {
        sessionId,
        nodeId,
        taskId,
        summary: `待审批命令 (${String(raw.risk_level ?? "L2")})`,
      };
    case "approval_resolved":
      return {
        sessionId,
        nodeId,
        taskId,
        summary: `审批已处理: ${String(raw.action ?? "resolved")}`,
      };
    case "auto_mode_changed": {
      const enabled = Boolean(raw.enabled ?? raw.auto_mode_until);
      const levelLabel =
        raw.auto_mode_level === "smart_ops" ? "智能运维自动" : "智能只读自动";
      return {
        sessionId,
        summary: enabled ? `已开启${levelLabel}` : "已关闭智能自动模式",
      };
    }
    case "auto_mode_expired":
      return {
        sessionId,
        summary: "智能自动模式已到期自动关闭",
      };
    case "command_start":
      return {
        sessionId,
        nodeId,
        taskId,
        summary: `开始执行命令: ${String(raw.command ?? "")}`,
      };
    case "command_stream":
      return {
        sessionId,
        nodeId,
        taskId,
        summary: `命令流式输出 (${String(raw.stream ?? "stdout")})`,
      };
    case "command_done":
      return {
        sessionId,
        nodeId,
        taskId,
        summary: `命令完成 (exit=${String(raw.exit_code ?? "?")})`,
      };
    case "tool_result": {
      const toolName = typeof raw.tool_name === "string" ? raw.tool_name : "";
      if (toolName === "load_skill") {
        const slug = typeof raw.slug === "string" ? raw.slug : "";
        const alreadyLoaded = Boolean(raw.already_loaded);
        return {
          sessionId,
          summary: alreadyLoaded
            ? `技能已在上下文: ${slug || "unknown"}`
            : `已加载运维技能: ${slug || "unknown"}`,
        };
      }
      if (toolName === "spawn_readonly_subagent") {
        const triageId = typeof raw.triage_id === "string" ? raw.triage_id : "";
        const status = typeof raw.status === "string" ? raw.status : "";
        return {
          sessionId,
          taskId: triageId || (typeof raw.tool_call_id === "string" ? raw.tool_call_id : undefined),
          summary: `只读子代理结束 (${status || "completed"})${triageId ? ` · ${triageId}` : ""}`,
        };
      }
      return {
        sessionId,
        summary: `工具结果: ${toolName || "tool"}`,
      };
    }
    case "subagent.progress": {
      const triageId = typeof raw.triage_id === "string" ? raw.triage_id : "";
      const status = typeof raw.status === "string" ? raw.status : "running";
      const stepsUsed = typeof raw.steps_used === "number" ? raw.steps_used : 0;
      const maxSteps = typeof raw.max_steps === "number" ? raw.max_steps : 0;
      const execCount = typeof raw.exec_count === "number" ? raw.exec_count : 0;
      return {
        sessionId,
        nodeId:
          typeof raw.latest_node_id === "string"
            ? raw.latest_node_id
            : undefined,
        taskId:
          triageId ||
          (typeof raw.tool_call_id === "string" ? raw.tool_call_id : undefined),
        summary: `子代理排障进度 (${status}) · 第 ${stepsUsed}/${maxSteps || "?"} 步 · ${execCount} 条 L1 命令`,
      };
    }
    case "session_cache_updated":
      return {
        sessionId,
        summary: "会话缓存统计已更新",
      };
    case "session_affinity_changed":
      return {
        sessionId,
        summary: `会话亲和通道切换至 e${String(raw.affinity_epoch ?? "?")}`,
      };
    case "session_rollup_completed":
      return {
        sessionId,
        summary: `上下文已归档为运维检查点（第 ${String(raw.rollup_count ?? "?")} 次）`,
      };
    case "session_title_updated":
      return {
        sessionId,
        summary: `会话标题已更新: ${String(raw.title ?? "")}`,
      };
    default:
      return {
        sessionId,
        nodeId,
        taskId,
        summary: `事件: ${envelope.type}`,
      };
  }
}

function getOrCreateClient(): APISSEClient {
  if (!sseClientSingleton) {
    sseClientSingleton = new APISSEClient({
      endpoint: "/api/v1/events",
      onStatusChange: (status, retryCount) => {
        useSSEStore.setState({ status, retryCount });
      },
      onEvent: (envelope) => {
        useSSEStore.getState().handleEvent(envelope);
      },
    });
  }
  return sseClientSingleton;
}

export interface CachedSessionTitleEntry {
  session_id: string;
  title: string;
  title_source?: "default" | "auto" | "manual";
  force?: boolean;
  updated_at?: string;
  timestamp?: string;
}

const MAX_CACHED_SESSION_TITLES = 200;

const CACHED_TITLE_SOURCE_RANK: Record<string, number> = {
  default: 0,
  auto: 1,
  manual: 2,
};

function mergeCachedSessionTitle(
  prev: Record<string, CachedSessionTitleEntry>,
  incoming: CachedSessionTitleEntry
): Record<string, CachedSessionTitleEntry> {
  const sessionId = incoming.session_id.trim();
  const title = incoming.title.trim();
  if (!sessionId || !title) {
    return prev;
  }
  const existing = prev[sessionId];
  if (existing) {
    const existingRank = existing.title_source
      ? (CACHED_TITLE_SOURCE_RANK[existing.title_source] ?? 0)
      : 0;
    const incomingRank = incoming.title_source
      ? (CACHED_TITLE_SOURCE_RANK[incoming.title_source] ?? 0)
      : 0;
    if (!incoming.force && existingRank > incomingRank) {
      return prev;
    }
    if (
      existing.title === title &&
      existing.title_source === incoming.title_source &&
      existing.updated_at === incoming.updated_at
    ) {
      return prev;
    }
  }
  const next: Record<string, CachedSessionTitleEntry> = { ...prev };
  delete next[sessionId];
  next[sessionId] = {
    session_id: sessionId,
    title,
    title_source: incoming.title_source,
    force: incoming.force,
    updated_at: incoming.updated_at,
    timestamp: incoming.timestamp,
  };
  const keys = Object.keys(next);
  if (keys.length > MAX_CACHED_SESSION_TITLES) {
    for (let i = 0; i < keys.length - MAX_CACHED_SESSION_TITLES; i++) {
      delete next[keys[i]];
    }
  }
  return next;
}

export interface SSEState {
  status: SSEConnectionStatus;
  retryCount: number;
  activeSessionId: string | null;
  lastConnectedAt: string | null;
  connectedSeq: number;
  resyncSeq: number;
  badgesHydrated: boolean;

  // Global navigation badge state
  pendingApprovalsCount: number;
  externalPendingApprovalsCount: number;
  offlineNodesCount: number;
  relayLostNodesCount: number;
  hasLLMProvider: boolean;

  // External approval sync state
  externalApprovalEventSeq: number;
  externalApprovalSyncEpoch: number;
  lastExternalApprovalExecId: string | null;
  externalApprovalLastServerTimeMs: number;

  // Real-time node map (keyed by node_id)
  nodesById: Record<string, RealtimeNodeState>;
  // Real-time Agent upgrade status map (keyed by node_id)
  upgradesByNodeId: Record<string, RealtimeNodeUpgradeState>;
  // Monotonic counter bumped on every node_upgrade_updated event (used to sync active batch views)
  upgradeEventSeq: number;
  // Tracked pending approvals (keyed by task_id)
  pendingApprovalsById: Record<string, PendingApprovalDTO>;
  // Real-time subagent progress map for the active session (keyed by toolCallId || triageId)
  subagentProgressByKey: Record<string, RealtimeSubagentProgress>;
  // Outcome of the latest subagent.progress event evaluated by the reducer (L-04)
  lastSubagentProgressOutcome: {
    accepted: boolean;
    status?: string;
    key?: string;
    receivedAt: number;
  } | null;
  // Cached recent session_title_updated payloads so global title updates arriving
  // during bootstrap, filter resets, or route switches are never lost.
  sessionTitlesById: Record<string, CachedSessionTitleEntry>;
  // Ring buffer of recent events for debugging & workbench consumption
  recentEvents: SSEEventRecord[];

  connect: (sessionId?: string | null) => void;
  switchSession: (sessionId: string | null) => void;
  disconnect: () => void;
  clearSubagentProgress: () => void;
  markSubagentCanceled: (identifier: string) => void;
  recordSessionTitle: (entry: CachedSessionTitleEntry) => void;
  hydrateSummary: () => Promise<void>;
  syncExternalPendingApprovals: () => Promise<void>;
  handleEvent: (envelope: APISSEEventEnvelope) => void;
  seedNodeUpgrade: (upgrade: AgentUpgradeDTO) => void;
  subscribeAIEvent: (listener: AIEventListener) => () => void;
  subscribeExternalApprovalEvent: (
    listener: ExternalApprovalEventListener
  ) => () => void;
  setExternalPendingApprovalsCount: (
    count: number,
    serverTime?: string
  ) => void;
  setNavigationBadges: (patch: {
    pendingApprovalsCount?: number;
    externalPendingApprovalsCount?: number;
    offlineNodesCount?: number;
    relayLostNodesCount?: number;
    hasLLMProvider?: boolean;
  }) => void;
}

export const useSSEStore = create<SSEState>((set, get) => ({
  status: "disconnected",
  retryCount: 0,
  activeSessionId: null,
  lastConnectedAt: null,
  connectedSeq: 0,
  resyncSeq: 0,
  badgesHydrated: false,

  pendingApprovalsCount: 0,
  externalPendingApprovalsCount: 0,
  offlineNodesCount: 0,
  relayLostNodesCount: 0,
  hasLLMProvider: true,

  externalApprovalEventSeq: 0,
  externalApprovalSyncEpoch: 0,
  lastExternalApprovalExecId: null,
  externalApprovalLastServerTimeMs: 0,

  nodesById: {},
  upgradesByNodeId: {},
  upgradeEventSeq: 0,
  pendingApprovalsById: {},
  subagentProgressByKey: {},
  lastSubagentProgressOutcome: null,
  sessionTitlesById: {},
  recentEvents: [],

  connect: (sessionId) => {
    const client = getOrCreateClient();
    const prevSession = get().activeSessionId;
    const nextSession =
      sessionId !== undefined ? sessionId : prevSession;
    const normalizedNext = nextSession ?? null;
    set((state) => ({
      activeSessionId: normalizedNext,
      subagentProgressByKey:
        prevSession !== normalizedNext ? {} : state.subagentProgressByKey,
      lastSubagentProgressOutcome:
        prevSession !== normalizedNext ? null : state.lastSubagentProgressOutcome,
    }));
    client.connect(normalizedNext);
  },

  switchSession: (sessionId) => {
    const client = getOrCreateClient();
    const normalizedNext = sessionId ?? null;
    set((state) => ({
      activeSessionId: normalizedNext,
      subagentProgressByKey:
        state.activeSessionId !== normalizedNext || normalizedNext === null
          ? {}
          : state.subagentProgressByKey,
      lastSubagentProgressOutcome:
        state.activeSessionId !== normalizedNext || normalizedNext === null
          ? null
          : state.lastSubagentProgressOutcome,
    }));
    client.switchSession(normalizedNext);
  },

  clearSubagentProgress: () => {
    set({ subagentProgressByKey: {}, lastSubagentProgressOutcome: null });
  },

  markSubagentCanceled: (identifier) => {
    set((state) => ({
      subagentProgressByKey: markSubagentProgressCanceled(
        state.subagentProgressByKey,
        identifier
      ),
    }));
  },

  recordSessionTitle: (entry) => {
    set((state) => ({
      sessionTitlesById: mergeCachedSessionTitle(
        state.sessionTitlesById,
        entry
      ),
    }));
  },

  disconnect: () => {
    if (sseClientSingleton) {
      sseClientSingleton.close();
    }
    inFlightExternalApprovalSync = null;
    set((state) => ({
      status: "disconnected",
      retryCount: 0,
      activeSessionId: null,
      connectedSeq: 0,
      resyncSeq: 0,
      badgesHydrated: false,
      pendingApprovalsCount: 0,
      offlineNodesCount: 0,
      relayLostNodesCount: 0,
      hasLLMProvider: true,
      ...resetExternalApprovalStateOnDisconnect(state),
      nodesById: {},
      upgradesByNodeId: {},
      upgradeEventSeq: 0,
      pendingApprovalsById: {},
      subagentProgressByKey: {},
      lastSubagentProgressOutcome: null,
      sessionTitlesById: {},
      recentEvents: [],
    }));
  },

  syncExternalPendingApprovals: async () => {
    if (inFlightExternalApprovalSync) {
      return inFlightExternalApprovalSync;
    }
    const { externalApprovalSyncEpoch, externalApprovalEventSeq } = get();
    const requestPromise = api.externalApprovals
      .list({ status: "pending_approval", limit: 1 })
      .then((res) => {
        if (!res) return;
        set((state) =>
          applyExternalApprovalHttpSync(
            state,
            externalApprovalSyncEpoch,
            externalApprovalEventSeq,
            {
              pending_count: res.pending_count,
              server_time: res.server_time,
            }
          )
        );
      })
      .catch(() => {
        // Non-blocking calibration; next SSE event or manual refresh will retry.
      })
      .finally(() => {
        if (inFlightExternalApprovalSync === requestPromise) {
          inFlightExternalApprovalSync = null;
        }
      });

    inFlightExternalApprovalSync = requestPromise;
    return requestPromise;
  },

  hydrateSummary: async () => {
    const [nodesRes, approvalsRes, settingsRes] = await Promise.allSettled([
      api.nodes.list(),
      api.approvals.list(),
      api.settings.get(),
      get().syncExternalPendingApprovals(),
    ]);

    set((state) => {
      const next: Partial<SSEState> = { badgesHydrated: true };

      if (nodesRes.status === "fulfilled" && nodesRes.value) {
        const { nodes = [], summary } = nodesRes.value;
        const nextNodesById: Record<string, RealtimeNodeState> = {
          ...state.nodesById,
        };
        let nextUpgradesByNodeId = state.upgradesByNodeId;
        for (const node of nodes) {
          nextNodesById[node.id] = {
            nodeId: node.id,
            name: node.name,
            status: node.status,
            viaRelayNodeId: node.via_relay_node_id ?? null,
            metrics: node.metrics ?? null,
            lastHeartbeatAt: node.last_heartbeat_at ?? null,
            agentVersion: node.agent_version,
            agentCommit: node.agent_commit,
            osName: node.os_name,
            arch: node.arch,
            capabilities: node.capabilities,
            selfUpdate: node.self_update ?? null,
            updatedAt: new Date().toISOString(),
          };
          if (node.active_upgrade) {
            nextUpgradesByNodeId = mergeNodeUpgradeEvent(nextUpgradesByNodeId, {
              upgrade_id: node.active_upgrade.upgrade_id,
              batch_id: node.active_upgrade.batch_id,
              node_id: node.id,
              from_version: node.active_upgrade.from_version,
              target_version: node.active_upgrade.target_version,
              status: node.active_upgrade.status,
              progress_pct: node.active_upgrade.progress_pct,
              error_code: node.active_upgrade.error_code,
              error_message: node.active_upgrade.error_message,
              updated_at: node.active_upgrade.created_at,
            });
          }
        }
        next.nodesById = nextNodesById;
        next.upgradesByNodeId = nextUpgradesByNodeId;
        if (summary) {
          next.offlineNodesCount = summary.offline ?? 0;
          next.relayLostNodesCount = summary.relay_lost ?? 0;
        }
      }

      if (approvalsRes.status === "fulfilled" && approvalsRes.value) {
        const approvals = approvalsRes.value.approvals ?? [];
        const byId: Record<string, PendingApprovalDTO> = {};
        for (const item of approvals) {
          byId[item.task_id] = item;
        }
        next.pendingApprovalsById = byId;
        next.pendingApprovalsCount = approvals.length;
      }

      if (settingsRes.status === "fulfilled" && settingsRes.value) {
        next.hasLLMProvider = Boolean(settingsRes.value.has_llm_provider);
      }

      return next;
    });
  },

  handleEvent: (envelope) => {
    const meta = summarizeEvent(envelope);
    const record: SSEEventRecord = {
      id: nextEventId(),
      type: envelope.type,
      sessionId: meta.sessionId,
      nodeId: meta.nodeId,
      taskId: meta.taskId,
      summary: meta.summary,
      payload: envelope.payload,
      receivedAt: envelope.receivedAt,
    };

    if (envelope.type === "connected") {
      const payload = (envelope.payload ?? {}) as Partial<SSEConnectedPayload>;
      const isReconnect = get().connectedSeq > 0;
      set((state) => ({
        status: "connected",
        retryCount: 0,
        lastConnectedAt: payload.server_time ?? new Date().toISOString(),
        connectedSeq: state.connectedSeq + 1,
        badgesHydrated: true,
        pendingApprovalsCount:
          typeof payload.pending_approvals_count === "number"
            ? payload.pending_approvals_count
            : state.pendingApprovalsCount,
        ...applyConnectedExternalApprovals(state, payload),
        offlineNodesCount:
          typeof payload.offline_nodes_count === "number"
            ? payload.offline_nodes_count
            : state.offlineNodesCount,
        relayLostNodesCount:
          typeof payload.relay_lost_nodes_count === "number"
            ? payload.relay_lost_nodes_count
            : state.relayLostNodesCount,
        hasLLMProvider:
          typeof payload.has_llm_provider === "boolean"
            ? payload.has_llm_provider
            : state.hasLLMProvider,
        recentEvents: [record, ...state.recentEvents].slice(
          0,
          MAX_RECENT_EVENTS
        ),
      }));
      if (isReconnect) {
        void get().hydrateSummary();
      }
      return;
    }

    if (envelope.type === "resync_required") {
      set((state) => ({
        resyncSeq: state.resyncSeq + 1,
        externalApprovalEventSeq: state.externalApprovalEventSeq + 1,
        recentEvents: [record, ...state.recentEvents].slice(
          0,
          MAX_RECENT_EVENTS
        ),
      }));
      void get().hydrateSummary();
      return;
    }

    if (envelope.type === "external_approval.changed") {
      const payload = (envelope.payload ??
        {}) as Partial<SSEExternalApprovalChangedPayload>;
      set((state) => ({
        ...applyExternalApprovalChangedEvent(state, payload),
        recentEvents: [record, ...state.recentEvents].slice(
          0,
          MAX_RECENT_EVENTS
        ),
      }));
      const normalizedPayload: SSEExternalApprovalChangedPayload = {
        pending_count: clampPendingCount(
          payload.pending_count,
          get().externalPendingApprovalsCount
        ),
        exec_id: payload.exec_id,
        server_time: payload.server_time,
      };
      for (const listener of externalApprovalListeners) {
        try {
          listener(normalizedPayload);
        } catch {
          // Isolate subscriber exceptions so SSE stream stays healthy.
        }
      }
      return;
    }

    if (envelope.type === "node_status") {
      const payload = (envelope.payload ?? {}) as Partial<SSENodeStatusPayload>;
      const nodeId = payload.node_id;
      const newStatus = payload.new_status;
      if (!nodeId || !newStatus) return;

      set((state) => {
        const existing = state.nodesById[nodeId];
        const prevStatus = (existing?.status ?? payload.old_status) as
          | NodeStatus
          | undefined;

        let offlineCount = state.offlineNodesCount;
        let relayLostCount = state.relayLostNodesCount;

        if (prevStatus !== newStatus) {
          if (prevStatus === "offline") {
            offlineCount = Math.max(0, offlineCount - 1);
          } else if (prevStatus === "relay_lost") {
            relayLostCount = Math.max(0, relayLostCount - 1);
          }

          if (newStatus === "offline") {
            offlineCount += 1;
          } else if (newStatus === "relay_lost") {
            relayLostCount += 1;
          }
        }

        const mergedVersionMeta = mergeNodeVersionMeta(existing, payload);

        return {
          offlineNodesCount: offlineCount,
          relayLostNodesCount: relayLostCount,
          nodesById: {
            ...state.nodesById,
            [nodeId]: {
              nodeId,
              name: existing?.name,
              status: newStatus,
              viaRelayNodeId:
                payload.via_relay_node_id !== undefined
                  ? payload.via_relay_node_id
                  : existing?.viaRelayNodeId ?? null,
              reason: payload.reason ?? existing?.reason,
              metrics: existing?.metrics ?? null,
              lastHeartbeatAt: existing?.lastHeartbeatAt ?? null,
              ...mergedVersionMeta,
              updatedAt: payload.timestamp ?? new Date().toISOString(),
            },
          },
          recentEvents: [record, ...state.recentEvents].slice(
            0,
            MAX_RECENT_EVENTS
          ),
        };
      });
      return;
    }

    if (envelope.type === "node_upgrade_updated") {
      const payload = (envelope.payload ??
        {}) as Partial<SSENodeUpgradeUpdatedPayload>;
      const nodeId = payload.node_id?.trim();
      if (!nodeId || !payload.upgrade_id || !payload.status) return;

      set((state) => {
        const nextUpgradesByNodeId = mergeNodeUpgradeEvent(
          state.upgradesByNodeId,
          payload
        );
        let nextNodesById = state.nodesById;
        // Optimistically update agentVersion if upgrade converged to succeeded
        // before or alongside the node_status frame.
        if (payload.status === "succeeded" && payload.target_version) {
          const existingNode = state.nodesById[nodeId];
          if (existingNode) {
            nextNodesById = {
              ...state.nodesById,
              [nodeId]: {
                ...existingNode,
                agentVersion: payload.target_version,
                updatedAt: payload.updated_at ?? new Date().toISOString(),
              },
            };
          }
        }
        return {
          nodesById: nextNodesById,
          upgradesByNodeId: nextUpgradesByNodeId,
          upgradeEventSeq: state.upgradeEventSeq + 1,
          recentEvents: [record, ...state.recentEvents].slice(
            0,
            MAX_RECENT_EVENTS
          ),
        };
      });
      return;
    }

    if (envelope.type === "node_heartbeat") {
      const payload = (envelope.payload ??
        {}) as Partial<SSENodeHeartbeatPayload>;
      const nodeId = payload.node_id;
      if (!nodeId) return;

      set((state) => {
        const existing = state.nodesById[nodeId];
        const nextStatus: NodeStatus =
          payload.status ?? existing?.status ?? "online";

        let offlineCount = state.offlineNodesCount;
        let relayLostCount = state.relayLostNodesCount;

        if (existing && existing.status !== nextStatus) {
          if (existing.status === "offline") {
            offlineCount = Math.max(0, offlineCount - 1);
          } else if (existing.status === "relay_lost") {
            relayLostCount = Math.max(0, relayLostCount - 1);
          }
          if (nextStatus === "offline") {
            offlineCount += 1;
          } else if (nextStatus === "relay_lost") {
            relayLostCount += 1;
          }
        }

        return {
          offlineNodesCount: offlineCount,
          relayLostNodesCount: relayLostCount,
          nodesById: {
            ...state.nodesById,
            [nodeId]: {
              ...existing,
              nodeId,
              name: existing?.name,
              status: nextStatus,
              viaRelayNodeId: existing?.viaRelayNodeId ?? null,
              reason: existing?.reason,
              metrics: payload.metrics ?? existing?.metrics ?? null,
              lastHeartbeatAt:
                payload.last_heartbeat_at ??
                existing?.lastHeartbeatAt ??
                new Date().toISOString(),
              updatedAt: new Date().toISOString(),
            },
          },
          recentEvents: [record, ...state.recentEvents].slice(
            0,
            MAX_RECENT_EVENTS
          ),
        };
      });
      return;
    }

    // AI / Command orchestration events
    const aiPayload = {
      ...((envelope.payload ?? {}) as Partial<SSEAIEventPayload>),
      type: envelope.type,
    } as SSEAIEventPayload;

    // Skip Zustand recentEvents churn on high-frequency token deltas so unrelated
    // subscribers do not re-render on every streamed chunk.
    if (envelope.type !== "assistant_delta") {
      set((state) => {
        let pendingApprovalsById = state.pendingApprovalsById;
        let pendingApprovalsCount = state.pendingApprovalsCount;
        let subagentProgressByKey = state.subagentProgressByKey;
        let lastSubagentProgressOutcome = state.lastSubagentProgressOutcome;
        let sessionTitlesById = state.sessionTitlesById;

        if (envelope.type === "session_title_updated") {
          const sid = aiPayload.session_id?.trim();
          const title = aiPayload.title?.trim();
          if (sid && title) {
            sessionTitlesById = mergeCachedSessionTitle(sessionTitlesById, {
              session_id: sid,
              title,
              title_source: aiPayload.title_source,
              force: aiPayload.force,
              updated_at: aiPayload.updated_at,
              timestamp: aiPayload.timestamp,
            });
          }
        } else if (envelope.type === "approval_required") {
          const approval = aiPayload.approval;
          const taskId = approval?.task_id ?? aiPayload.task_id;
          if (taskId) {
            const existing = pendingApprovalsById[taskId];
            const alreadyTracked = Boolean(existing);
            if (approval) {
              const mergedApproval: PendingApprovalDTO = {
                ...existing,
                ...approval,
                auto_approve_blocked:
                  approval.auto_approve_blocked ??
                  aiPayload.auto_approve_blocked ??
                  existing?.auto_approve_blocked,
                auto_approve_block_code:
                  approval.auto_approve_block_code ??
                  aiPayload.auto_approve_block_code ??
                  existing?.auto_approve_block_code,
                auto_approve_block_reason:
                  approval.auto_approve_block_reason ??
                  aiPayload.auto_approve_block_reason ??
                  existing?.auto_approve_block_reason,
                review_source:
                  approval.review_source ??
                  (aiPayload.review_source as PendingApprovalDTO["review_source"]) ??
                  existing?.review_source,
                review_model:
                  approval.review_model ??
                  aiPayload.review_model ??
                  existing?.review_model,
                review_latency_ms:
                  approval.review_latency_ms ??
                  aiPayload.review_latency_ms ??
                  existing?.review_latency_ms,
              };
              pendingApprovalsById = {
                ...pendingApprovalsById,
                [taskId]: mergedApproval,
              };
            }
            if (!alreadyTracked) {
              pendingApprovalsCount += 1;
            }
          }
        } else if (envelope.type === "approval_resolved") {
          const taskId = aiPayload.task_id ?? aiPayload.approval?.task_id;
          if (taskId && pendingApprovalsById[taskId]) {
            const nextMap = { ...pendingApprovalsById };
            delete nextMap[taskId];
            pendingApprovalsById = nextMap;
          }
          pendingApprovalsCount = Math.max(0, pendingApprovalsCount - 1);
        } else if (envelope.type === "subagent.progress") {
          const applied = applySubagentProgressEventWithMeta(
            state.subagentProgressByKey,
            state.activeSessionId,
            aiPayload,
            envelope.receivedAt
          );
          subagentProgressByKey = applied.map;
          lastSubagentProgressOutcome = {
            accepted: applied.accepted,
            status: applied.entry?.status,
            key: applied.entry?.key,
            receivedAt: envelope.receivedAt,
          };
        } else if (
          envelope.type === "tool_result" &&
          aiPayload.tool_name === "spawn_readonly_subagent"
        ) {
          const applied = applySubagentProgressEventWithMeta(
            state.subagentProgressByKey,
            state.activeSessionId,
            aiPayload,
            envelope.receivedAt
          );
          subagentProgressByKey = applied.map;
        }

        return {
          pendingApprovalsById,
          pendingApprovalsCount,
          subagentProgressByKey,
          lastSubagentProgressOutcome,
          sessionTitlesById,
          recentEvents: [record, ...state.recentEvents].slice(
            0,
            MAX_RECENT_EVENTS
          ),
        };
      });
    }

    for (const listener of aiEventListeners) {
      try {
        listener(aiPayload);
      } catch {
        // Isolate subscriber exceptions so SSE stream stays healthy.
      }
    }
  },

  seedNodeUpgrade: (upgrade) => {
    const nodeId = upgrade.node_id?.trim();
    if (!nodeId) return;
    set((state) => ({
      upgradesByNodeId: mergeNodeUpgradeEvent(state.upgradesByNodeId, {
        upgrade_id: upgrade.id,
        batch_id: upgrade.batch_id,
        node_id: nodeId,
        from_version: upgrade.from_version,
        target_version: upgrade.target_version,
        status: upgrade.status,
        progress_pct: upgrade.progress_pct,
        error_code: upgrade.error_code,
        error_message: upgrade.error_message,
        updated_at: upgrade.finished_at ?? upgrade.started_at ?? upgrade.created_at,
      }),
      upgradeEventSeq: state.upgradeEventSeq + 1,
    }));
  },

  subscribeAIEvent: (listener) => {
    aiEventListeners.add(listener);
    return () => {
      aiEventListeners.delete(listener);
    };
  },

  subscribeExternalApprovalEvent: (listener) => {
    externalApprovalListeners.add(listener);
    return () => {
      externalApprovalListeners.delete(listener);
    };
  },

  setExternalPendingApprovalsCount: (count, serverTime) => {
    set((state) => {
      const parsedMs = serverTime ? Date.parse(serverTime) : 0;
      return {
        externalPendingApprovalsCount: clampPendingCount(count),
        externalApprovalLastServerTimeMs:
          Number.isFinite(parsedMs) &&
          parsedMs > state.externalApprovalLastServerTimeMs
            ? parsedMs
            : state.externalApprovalLastServerTimeMs,
      };
    });
  },

  setNavigationBadges: (patch) => {
    set((state) => ({
      pendingApprovalsCount:
        patch.pendingApprovalsCount ?? state.pendingApprovalsCount,
      externalPendingApprovalsCount:
        patch.externalPendingApprovalsCount !== undefined
          ? clampPendingCount(patch.externalPendingApprovalsCount)
          : state.externalPendingApprovalsCount,
      offlineNodesCount: patch.offlineNodesCount ?? state.offlineNodesCount,
      relayLostNodesCount:
        patch.relayLostNodesCount ?? state.relayLostNodesCount,
      hasLLMProvider: patch.hasLLMProvider ?? state.hasLLMProvider,
    }));
  },
}));
