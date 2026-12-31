import type {
  AgentUpgradeStatus,
  AutoModeLevel,
  ContextBudgetDTO,
  NodeMetrics,
  NodeStatus,
  PendingApprovalDTO,
  ReviewSource,
  SelfUpdateCapabilityDTO,
  SessionCacheStatsDTO,
  SessionTitleSource,
  TokenUsageDTO,
  TriggerType,
} from "@/lib/api";
import type { RiskLevel, SSEConnectionStatus } from "@/lib/semantics";

// ============================================================================
// SSE Event Types & Payloads (Aligned with internal/server/ai & api/sse.go)
// ============================================================================

export const AI_SSE_EVENT_TYPES = [
  "run_started",
  "assistant_delta",
  "assistant_message",
  "approval_reviewing",
  "approval_required",
  "approval_resolved",
  "command_start",
  "command_stream",
  "command_done",
  "tool_result",
  "auto_mode_changed",
  "auto_mode_expired",
  "step_limit_reached",
  "session_cache_updated",
  "session_affinity_changed",
  "session_rollup_completed",
  "session_title_updated",
  "subagent.progress",
  "run_completed",
  "run_aborted",
  "run_error",
] as const;

export type AISSEEventType = (typeof AI_SSE_EVENT_TYPES)[number];

export const ALL_SSE_EVENT_TYPES = [
  "connected",
  "resync_required",
  "node_status",
  "node_heartbeat",
  "node_upgrade_updated",
  "external_approval.changed",
  ...AI_SSE_EVENT_TYPES,
] as const;

export type APISSEEventType = (typeof ALL_SSE_EVENT_TYPES)[number];

export interface SSEResyncRequiredPayload {
  reason?: "queue_overflow" | "history_gap" | string;
  server_time?: string;
}

export interface SSEConnectedPayload {
  pending_approvals_count: number;
  external_pending_approvals_count?: number;
  offline_nodes_count: number;
  relay_lost_nodes_count: number;
  has_llm_provider: boolean;
  server_time?: string;
}

export interface SSEExternalApprovalChangedPayload {
  pending_count: number;
  exec_id?: string;
  server_time?: string;
}

export interface SSENodeStatusPayload {
  node_id: string;
  old_status?: NodeStatus | string;
  new_status: NodeStatus;
  via_relay_node_id?: string | null;
  reason?: string;
  agent_version?: string;
  agent_commit?: string;
  os_name?: string;
  arch?: string;
  capabilities?: string[];
  self_update?: SelfUpdateCapabilityDTO | null;
  timestamp?: string;
}

export interface SSENodeUpgradeUpdatedPayload {
  upgrade_id: string;
  batch_id?: string;
  node_id: string;
  from_version: string;
  target_version: string;
  status: AgentUpgradeStatus;
  progress_pct: number;
  error_code?: string;
  error_message?: string;
  updated_at?: string;
}

export interface SSENodeHeartbeatPayload {
  node_id: string;
  status?: NodeStatus;
  metrics?: NodeMetrics | null;
  last_heartbeat_at?: string;
}

export interface SSEStreamDelta {
  content?: string;
  reasoning_content?: string;
  finish_reason?: string;
}

export interface SSELogInspectMeta {
  attachment_id?: string;
  filename?: string;
  action?: "stats" | "slice" | "search" | string;
  query?: string;
  fixed_string?: boolean;
  case_insensitive?: boolean;
  start_line?: number;
  end_line?: number;
  total_lines?: number;
  match_count?: number;
  returned_lines?: number;
  truncated?: boolean;
  duration_ms?: number;
}

export interface SSEAIEventPayload {
  type: AISSEEventType;
  session_id: string;
  message_id?: string;
  task_id?: string;
  node_id?: string;
  timestamp?: string;
  delta?: SSEStreamDelta;
  approval?: PendingApprovalDTO;
  action?: "approve" | "modify" | "reject";
  command?: string;
  risk_level?: RiskLevel;
  trigger_type?: TriggerType;
  stream?: "stdout" | "stderr" | string;
  chunk?: string;
  exit_code?: number | null;
  status?: string;
  truncated?: boolean;
  duration_ms?: number;
  steps_used?: number;
  max_steps?: number;
  enabled?: boolean;
  auto_mode_until?: string | null;
  auto_mode_level?: AutoModeLevel;
  server_time?: string;
  auto_approve_blocked?: boolean;
  auto_approve_block_code?: string;
  auto_approve_block_reason?: string;
  review_source?: ReviewSource | string;
  review_decision?: string;
  review_model?: string;
  review_reason?: string;
  review_latency_ms?: number;
  content?: string;
  reasoning_content?: string;
  usage?: TokenUsageDTO;
  affinity_epoch?: number;
  affinity_key?: string;
  supports_affinity_routing?: boolean;
  reason?: string;
  cache_stats?: SessionCacheStatsDTO;
  context_budget?: ContextBudgetDTO;
  rollup_count?: number;
  anchor_message_id?: string;
  saved_tokens?: number;
  title?: string;
  title_source?: SessionTitleSource;
  force?: boolean;
  updated_at?: string;
  tool_call_id?: string;
  tool_name?: string;
  triage_id?: string;
  exec_count?: number;
  latest_node_id?: string;
  latest_command?: string;
  summary_preview?: string;
  slug?: string;
  name?: string;
  already_loaded?: boolean;
  log_inspect?: SSELogInspectMeta;
  error?: string;
}

export interface SSESubagentProgressPayload {
  session_id: string;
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

export interface APISSEEventEnvelope<T = unknown> {
  type: APISSEEventType;
  payload: T;
  receivedAt: number;
}

export interface APISSEClientOptions {
  /** Base URL for SSE endpoint. Defaults to "/api/v1/events". */
  endpoint?: string;
  /** Optional session_id filter query parameter. */
  sessionId?: string | null;
  /** Backoff schedule in milliseconds (default: 1s, 2s, 4s, 8s, 16s, 30s). */
  backoffScheduleMs?: number[];
  /** Random jitter ratio (default: 0.2 -> ±20%). */
  jitterRatio?: number;
  /** Called whenever connection status or retry count changes. */
  onStatusChange?: (status: SSEConnectionStatus, retryCount: number) => void;
  /** Called for every parsed typed SSE event. */
  onEvent?: (event: APISSEEventEnvelope) => void;
}

const DEFAULT_BACKOFF_MS = [1000, 2000, 4000, 8000, 16000, 30000];
const DEFAULT_JITTER_RATIO = 0.2;

/**
 * Computes exponential backoff delay with bounded random jitter.
 */
export function computeReconnectDelay(
  attempt: number,
  scheduleMs: number[] = DEFAULT_BACKOFF_MS,
  jitterRatio: number = DEFAULT_JITTER_RATIO
): number {
  const index = Math.max(0, Math.min(attempt - 1, scheduleMs.length - 1));
  const base = scheduleMs[index] ?? 30000;
  const spread = base * jitterRatio;
  const offset = (Math.random() * 2 - 1) * spread;
  return Math.max(250, Math.round(base + offset));
}

/**
 * Unified managed SSE client for APIS.
 *
 * Page components MUST NEVER instantiate raw EventSource directly.
 * Use sseStore (which owns the singleton APISSEClient) instead.
 */
export class APISSEClient {
  private readonly endpoint: string;
  private readonly backoffScheduleMs: number[];
  private readonly jitterRatio: number;
  private readonly onStatusChange?: (
    status: SSEConnectionStatus,
    retryCount: number
  ) => void;
  private readonly onEvent?: (event: APISSEEventEnvelope) => void;

  private eventSource: EventSource | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private sessionId: string | null;
  private lastEventId: string | null = null;
  private status: SSEConnectionStatus = "disconnected";
  private retryCount = 0;
  private closed = true;
  private generation = 0;

  constructor(options: APISSEClientOptions = {}) {
    this.endpoint = options.endpoint ?? "/api/v1/events";
    this.sessionId = options.sessionId ?? null;
    this.backoffScheduleMs = options.backoffScheduleMs ?? DEFAULT_BACKOFF_MS;
    this.jitterRatio = options.jitterRatio ?? DEFAULT_JITTER_RATIO;
    this.onStatusChange = options.onStatusChange;
    this.onEvent = options.onEvent;
  }

  getStatus(): SSEConnectionStatus {
    return this.status;
  }

  getRetryCount(): number {
    return this.retryCount;
  }

  getSessionId(): string | null {
    return this.sessionId;
  }

  /**
   * Opens the SSE connection. If already open for the same session, no-ops.
   */
  connect(sessionId?: string | null): void {
    const targetSession =
      sessionId !== undefined ? sessionId : this.sessionId;

    if (
      !this.closed &&
      this.sessionId === targetSession &&
      (this.status === "connected" || this.status === "connecting")
    ) {
      return;
    }

    this.teardownSource();
    this.clearReconnectTimer();

    if (this.sessionId !== (targetSession ?? null)) {
      this.lastEventId = null;
    }
    this.sessionId = targetSession ?? null;
    this.closed = false;
    this.retryCount = 0;
    this.generation += 1;

    this.openEventSource(this.generation, "connecting", false);
  }

  /**
   * Switches active session_id subscription safely by closing the prior stream,
   * clearing any pending reconnect timer, bumping generation, and immediately
   * opening a fresh stream with the new session_id URL (BUG-02).
   */
  switchSession(sessionId: string | null): void {
    const targetSession = sessionId ?? null;
    if (this.sessionId === targetSession && !this.closed) {
      return;
    }
    this.teardownSource();
    this.clearReconnectTimer();
    this.sessionId = targetSession;
    this.lastEventId = null;
    if (!this.closed) {
      this.retryCount = 0;
      this.generation += 1;
      this.openEventSource(this.generation, "connecting", false);
    }
  }

  /**
   * Permanently closes the SSE connection and cancels any pending reconnects.
   */
  close(): void {
    this.closed = true;
    this.generation += 1;
    this.retryCount = 0;
    this.lastEventId = null;
    this.clearReconnectTimer();
    this.teardownSource();
    this.updateStatus("disconnected");
  }

  private buildURL(includeLastEventId: boolean): string {
    const params: string[] = [];
    if (this.sessionId) {
      params.push(`session_id=${encodeURIComponent(this.sessionId)}`);
    }
    if (includeLastEventId && this.lastEventId) {
      params.push(`last_event_id=${encodeURIComponent(this.lastEventId)}`);
    }
    if (params.length === 0) {
      return this.endpoint;
    }
    const separator = this.endpoint.includes("?") ? "&" : "?";
    return `${this.endpoint}${separator}${params.join("&")}`;
  }

  private openEventSource(
    gen: number,
    initialStatus: "connecting" | "reconnecting",
    includeLastEventId: boolean
  ): void {
    if (this.closed || gen !== this.generation) {
      return;
    }
    if (typeof EventSource === "undefined") {
      this.updateStatus("disconnected");
      return;
    }

    this.updateStatus(initialStatus);

    let es: EventSource;
    try {
      es = new EventSource(this.buildURL(includeLastEventId), {
        withCredentials: true,
      });
    } catch {
      this.scheduleReconnect(gen);
      return;
    }

    this.eventSource = es;

    es.onopen = () => {
      if (this.closed || gen !== this.generation) {
        es.close();
        return;
      }
      this.retryCount = 0;
      this.updateStatus("connected");
    };

    for (const eventType of ALL_SSE_EVENT_TYPES) {
      es.addEventListener(eventType, (rawEvent: Event) => {
        if (this.closed || gen !== this.generation) {
          return;
        }
        const messageEvent = rawEvent as MessageEvent<string>;
        if (
          typeof messageEvent.lastEventId === "string" &&
          messageEvent.lastEventId.trim() !== ""
        ) {
          const incoming = messageEvent.lastEventId.trim();
          // R-10: Advance lastEventId monotonically for numeric SSE event IDs
          // so out-of-order/control frames can never rewind the cursor.
          if (/^\d+$/.test(incoming)) {
            const incomingNum = BigInt(incoming);
            const currentNum =
              this.lastEventId && /^\d+$/.test(this.lastEventId)
                ? BigInt(this.lastEventId)
                : 0n;
            if (incomingNum > currentNum) {
              this.lastEventId = incoming;
            }
          } else if (!this.lastEventId) {
            this.lastEventId = incoming;
          }
        }
        let payload: unknown = {};
        if (typeof messageEvent.data === "string" && messageEvent.data.trim()) {
          try {
            payload = JSON.parse(messageEvent.data);
          } catch {
            payload = { raw: messageEvent.data };
          }
        }
        if (eventType === "connected") {
          this.retryCount = 0;
          this.updateStatus("connected");
        }
        this.onEvent?.({
          type: eventType,
          payload,
          receivedAt: Date.now(),
        });
      });
    }

    es.onerror = () => {
      if (this.closed || gen !== this.generation) {
        return;
      }
      // Close the browser-managed EventSource so we fully control exponential backoff + jitter.
      this.teardownSource();
      this.scheduleReconnect(gen);
    };
  }

  private scheduleReconnect(gen: number): void {
    if (this.closed || gen !== this.generation) {
      return;
    }
    this.clearReconnectTimer();
    this.retryCount += 1;
    this.updateStatus("reconnecting");

    const delayMs = computeReconnectDelay(
      this.retryCount,
      this.backoffScheduleMs,
      this.jitterRatio
    );

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      if (this.closed || gen !== this.generation) {
        return;
      }
      this.openEventSource(gen, "reconnecting", true);
    }, delayMs);
  }

  private teardownSource(): void {
    if (this.eventSource) {
      try {
        this.eventSource.onopen = null;
        this.eventSource.onerror = null;
        this.eventSource.close();
      } catch {
        // Ignore close errors.
      }
      this.eventSource = null;
    }
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private updateStatus(next: SSEConnectionStatus): void {
    if (this.status === next && next !== "reconnecting") {
      return;
    }
    this.status = next;
    this.onStatusChange?.(this.status, this.retryCount);
  }
}
