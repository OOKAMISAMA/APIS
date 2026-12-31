import type { NodeColorToken, RiskLevel } from "@/lib/semantics";

// ============================================================================
// Common Error & Auth Token Handling
// ============================================================================

export class APIError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly retryAfterSeconds?: number;
  readonly details?: unknown;

  constructor(
    message: string,
    status: number,
    options?: {
      code?: string;
      retryAfterSeconds?: number;
      details?: unknown;
    }
  ) {
    super(message);
    this.name = "APIError";
    this.status = status;
    this.code = options?.code;
    this.retryAfterSeconds = options?.retryAfterSeconds;
    this.details = options?.details;
  }
}

let inMemoryAuthToken: string | null = null;
let unauthorizedHandler: (() => void) | null = null;

export function setAuthToken(token: string | null): void {
  inMemoryAuthToken = token && token.trim() ? token.trim() : null;
}

export function getAuthToken(): string | null {
  return inMemoryAuthToken;
}

export function setUnauthorizedHandler(handler: (() => void) | null): void {
  unauthorizedHandler = handler;
}

function parseRetryAfter(headerValue: string | null): number | undefined {
  if (!headerValue) return undefined;
  const trimmed = headerValue.trim();
  const asSeconds = Number(trimmed);
  if (Number.isFinite(asSeconds) && asSeconds > 0) {
    return Math.ceil(asSeconds);
  }
  const parsedDate = Date.parse(trimmed);
  if (!Number.isNaN(parsedDate)) {
    const diffSec = Math.ceil((parsedDate - Date.now()) / 1000);
    if (diffSec > 0) return diffSec;
  }
  return undefined;
}

interface RequestOptions {
  method?: "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
  body?: unknown;
  query?: Record<string, string | number | boolean | undefined | null>;
  signal?: AbortSignal;
  /** Suppress automatic 401 unauthorized callback (e.g. login / auth status) */
  skipAuthRedirect?: boolean;
  headers?: Record<string, string>;
}

const API_BASE = "";

function buildURL(
  path: string,
  query?: Record<string, string | number | boolean | undefined | null>
): string {
  const url = `${API_BASE}${path}`;
  if (!query) return url;
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value !== undefined && value !== null && value !== "") {
      params.set(key, String(value));
    }
  }
  const qs = params.toString();
  return qs ? `${url}?${qs}` : url;
}

async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const {
    method = "GET",
    body,
    query,
    signal,
    skipAuthRedirect = false,
    headers: customHeaders,
  } = options;

  const isFormData =
    typeof FormData !== "undefined" && body instanceof FormData;

  const headers: Record<string, string> = {
    Accept: "application/json",
    ...customHeaders,
  };

  if (isFormData) {
    delete headers["Content-Type"];
    delete headers["content-type"];
  } else if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }

  if (inMemoryAuthToken) {
    headers["Authorization"] = `Bearer ${inMemoryAuthToken}`;
  }

  let response: Response;
  try {
    response = await fetch(buildURL(path, query), {
      method,
      headers,
      body:
        body === undefined
          ? undefined
          : isFormData
            ? body
            : JSON.stringify(body),
      credentials: "include",
      signal,
    });
  } catch (err) {
    if (err instanceof DOMException && err.name === "AbortError") {
      throw err;
    }
    throw new APIError("无法连接到 APIS 服务端，请检查服务是否已启动", 0, {
      code: "network_error",
      details: err,
    });
  }

  const contentType = response.headers.get("content-type") || "";
  let parsedBody: unknown = undefined;
  if (response.status !== 204) {
    if (contentType.includes("application/json")) {
      try {
        parsedBody = await response.json();
      } catch {
        parsedBody = undefined;
      }
    } else {
      try {
        const text = await response.text();
        parsedBody = text || undefined;
      } catch {
        parsedBody = undefined;
      }
    }
  }

  if (!response.ok) {
    const bodyObj =
      parsedBody && typeof parsedBody === "object"
        ? (parsedBody as Record<string, unknown>)
        : null;

    const message =
      (typeof bodyObj?.message === "string" && bodyObj.message) ||
      (typeof bodyObj?.error === "string" && bodyObj.error) ||
      (typeof parsedBody === "string" && parsedBody.trim()) ||
      `请求失败 (${response.status})`;

    const code =
      typeof bodyObj?.code === "string"
        ? bodyObj.code
        : typeof bodyObj?.error === "string"
          ? bodyObj.error
          : undefined;

    const retryFromHeader = parseRetryAfter(
      response.headers.get("Retry-After")
    );
    const retryFromBody =
      typeof bodyObj?.retry_after === "number"
        ? bodyObj.retry_after
        : typeof bodyObj?.retry_after_seconds === "number"
          ? bodyObj.retry_after_seconds
          : undefined;

    if (response.status === 401 && !skipAuthRedirect) {
      setAuthToken(null);
      unauthorizedHandler?.();
    }

    throw new APIError(message, response.status, {
      code,
      retryAfterSeconds: retryFromHeader ?? retryFromBody,
      details: parsedBody,
    });
  }

  return parsedBody as T;
}

// ============================================================================
// Domain DTOs (Aligned with internal/server/api & internal/server/store)
// ============================================================================

export interface HealthResponse {
  status: string;
}

export interface AuthStatusResponse {
  initialized: boolean;
  authenticated: boolean;
  username?: string;
}

export interface AuthUser {
  username: string;
}

export interface AuthTokenResponse {
  token: string;
  expires_at: string;
  user: AuthUser;
}

export interface AuthMeResponse {
  authenticated: boolean;
  username: string;
  expires_at?: string;
}

export interface LogoutResponse {
  ok: boolean;
}

export interface ChangePasswordRequest {
  current_password: string;
  new_password: string;
}

export interface ChangePasswordResponse {
  ok?: boolean;
  token?: string;
  expires_at?: string;
}

export type NodeStatus = "online" | "offline" | "relay_lost";
export type ConnectMode = "direct" | "proxy" | "relay";

export interface NodeMetrics {
  cpu_percent?: number;
  mem_percent?: number;
  disk_percent?: number;
  load_avg?: number[];
  uptime_sec?: number;
  [key: string]: unknown;
}

export interface SelfUpdateCapabilityDTO {
  supported: boolean;
  reason?: string;
  runtime_mode?: string;
  verify_release_sig?: string;
  allow_downgrade?: boolean;
}

export type AgentUpgradeStatus =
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

export type AgentUpgradeBatchStatus =
  | "running"
  | "completed"
  | "partial_failed"
  | "paused"
  | "canceled";

export interface NodeActiveUpgradeSummaryDTO {
  upgrade_id: string;
  batch_id?: string;
  from_version: string;
  target_version: string;
  status: AgentUpgradeStatus;
  progress_pct: number;
  error_code?: string;
  error_message?: string;
  created_at?: string;
}

export interface UpgradeStageHistoryEntryDTO {
  stage: string;
  ts_ms: number;
  detail?: string;
}

export interface AgentUpgradeDTO {
  id: string;
  batch_id?: string;
  node_id?: string;
  node_name_snapshot: string;
  is_relay: boolean;
  wave: number;
  from_version: string;
  target_version: string;
  target_os: string;
  target_arch: string;
  target_sha256: string;
  file_size: number;
  busy_policy: "reject" | "drain" | string;
  allow_downgrade: boolean;
  status: AgentUpgradeStatus;
  progress_pct: number;
  error_code?: string;
  error_message?: string;
  stage_history: UpgradeStageHistoryEntryDTO[];
  initiated_by: string;
  client_ip?: string;
  expires_at: string;
  created_at: string;
  started_at?: string | null;
  finished_at?: string | null;
}

export interface AgentUpgradeListResponse {
  upgrades: AgentUpgradeDTO[];
  total: number;
  limit: number;
  offset: number;
}

export interface ListUpgradesQuery {
  node_id?: string;
  batch_id?: string;
  status?: AgentUpgradeStatus | "";
  q?: string;
  from?: string;
  to?: string;
  limit?: number;
  offset?: number;
}

export interface StartNodeUpgradeRequest {
  target_version?: string;
  busy_policy?: "reject" | "drain";
  drain_timeout_sec?: number;
  allow_downgrade?: boolean;
  confirm_downgrade?: boolean;
  allow_dev_overwrite?: boolean;
  confirm_relay_impact?: boolean;
}

export interface StartBatchUpgradeRequest {
  node_ids: string[];
  target_version?: string;
  max_concurrency?: number;
  failure_policy?: "continue" | "pause_on_error";
  busy_policy?: "reject" | "drain";
  drain_timeout_sec?: number;
  allow_downgrade?: boolean;
  confirm_downgrade?: boolean;
  allow_dev_overwrite?: boolean;
  confirm_relay_impact?: boolean;
}

export interface AgentUpgradeBatchDTO {
  id: string;
  target_version: string;
  max_concurrency: number;
  failure_policy: "continue" | "pause_on_error" | string;
  busy_policy: "reject" | "drain" | string;
  allow_downgrade: boolean;
  status: AgentUpgradeBatchStatus;
  total_count: number;
  succeeded_count: number;
  failed_count: number;
  canceled_count: number;
  initiated_by: string;
  client_ip?: string;
  created_at: string;
  finished_at?: string | null;
}

export interface BatchUpgradeDetailResponse {
  batch: AgentUpgradeBatchDTO;
  upgrades: AgentUpgradeDTO[];
}

export interface BlockingNodeInfoDTO {
  node_id: string;
  name?: string;
  reason: string;
}

export interface BatchNodeValidationErrorDTO {
  node_id: string;
  name?: string;
  code: string;
  message: string;
  blocking_nodes?: BlockingNodeInfoDTO[];
}

export interface NodeDTO {
  id: string;
  name: string;
  status: NodeStatus;
  connect_mode: ConnectMode | string;
  via_relay_node_id?: string | null;
  relay_listen_addr?: string;
  internal_ip?: string;
  public_ip?: string;
  os_info?: string;
  agent_version?: string;
  agent_commit?: string;
  os_name?: string;
  arch?: string;
  capabilities?: string[];
  self_update?: SelfUpdateCapabilityDTO | null;
  active_upgrade?: NodeActiveUpgradeSummaryDTO | null;
  tags: string[];
  node_context?: string;
  metrics?: NodeMetrics | null;
  connected?: boolean;
  downstream_count?: number;
  last_heartbeat_at?: string | null;
  created_at?: string;
}

export type ReleaseChannel = "stable" | "prerelease" | "dev";

export interface ServerBuildInfoDTO {
  version: string;
  git_commit: string;
  dirty: boolean;
  build_time?: string;
  go_version: string;
  os: string;
  arch: string;
  channel: ReleaseChannel | string;
  started_at: string;
  uptime_sec: number;
}

export interface ReleaseWarningDTO {
  code: string;
  message: string;
}

export interface ReleaseAssetDTO {
  os: string;
  arch: string;
  version: string;
  filename: string;
  size_bytes: number;
  sha256: string;
  signed: boolean;
  source_dir: string;
}

export interface AgentReleasesSnapshotDTO {
  ready: boolean;
  target_version: string;
  source: "local" | "builtin" | "none" | string;
  signed: boolean;
  signature_verified: boolean;
  online_sync_enabled: boolean;
  github_repo?: string;
  release_pubkey_fingerprint: string;
  scanned_at: string;
  assets: ReleaseAssetDTO[];
  missing_arches: string[];
  warnings: ReleaseWarningDTO[];
}

export interface SyncAgentReleasesRequest {
  tag?: string;
}

export interface SyncAgentReleasesResponse {
  agent_releases: AgentReleasesSnapshotDTO;
  synced_tag: string;
  synced_at: string;
  github_repo?: string;
}

export interface FleetVersionSummaryDTO {
  total: number;
  up_to_date: number;
  upgradable: number;
  ahead: number;
  legacy_manual: number;
  unsupported: number;
  unknown: number;
  upgrading: number;
}

export interface SystemVersionResponse {
  server: ServerBuildInfoDTO;
  agent_releases: AgentReleasesSnapshotDTO;
  fleet_summary: FleetVersionSummaryDTO;
}

export interface NodeSummary {
  total: number;
  online: number;
  offline: number;
  relay_lost: number;
}

export interface ListNodesResponse {
  nodes: NodeDTO[];
  summary: NodeSummary;
}

export interface NodeDetailResponse {
  node: NodeDTO;
  downstream_nodes?: NodeDTO[];
}

export interface ListNodesQuery {
  status?: NodeStatus | "";
  search?: string;
  tag?: string;
  via_relay_node_id?: string;
  connect_mode?: string;
}

export interface UpdateNodeRequest {
  name?: string;
  tags?: string[];
  node_context?: string;
}

export interface SessionNodeBinding {
  session_id?: string;
  node_id: string;
  color_token: NodeColorToken | string;
  added_at?: string;
  node?: NodeDTO;
}

export interface SessionCacheStatsDTO {
  v?: number;
  requests: number;
  cache_hit_requests: number;
  total_input_tokens: number;
  total_cache_read_tokens: number;
  total_cache_write_tokens: number;
  total_output_tokens: number;
  last_input_tokens: number;
  last_cache_read_tokens: number;
  last_cache_write_tokens: number;
  last_context_tokens: number;
  last_hit_rate: number;
  avg_hit_rate: number;
  last_provider_type?: string;
  last_model_id?: string;
  last_epoch_bump_reason?: string;
  last_epoch_bumped_at?: string | null;
  rollup_count?: number;
  last_rollup_at?: string | null;
  warming_count?: number;
}

export interface ContextBudgetDTO {
  estimated_tokens: number;
  context_window: number;
  high_watermark_tokens?: number;
  keep_recent_tokens?: number;
  usage_ratio?: number;
  has_rollup?: boolean;
  auto_rollup_eligible?: boolean;
  // Backwards-compatible aliases
  reserve_tokens?: number;
  high_watermark?: number;
  rollup_eligible?: boolean;
}

export interface SessionRollupStateDTO {
  anchor_message_id?: string;
  summary_text?: string;
  rollup_count: number;
  last_rollup_at?: string | null;
}

export interface CompactSessionResponse {
  session_id: string;
  anchor_message_id: string;
  summary_text: string;
  archived_messages_count: number;
  kept_messages_count: number;
  estimated_before_tokens: number;
  estimated_after_tokens: number;
  saved_tokens: number;
  rollup_count: number;
  affinity_epoch: number;
  affinity_key: string;
  affinity_bumped: boolean;
  cache_stats: SessionCacheStatsDTO;
  context_budget: ContextBudgetDTO;
  session?: SessionDTO;
}

export interface TokenUsageDTO {
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  reasoning_tokens?: number;
  total_tokens?: number;
}

export interface RotateAffinityResponse {
  session_id: string;
  affinity_epoch: number;
  affinity_key: string;
  reason: string;
}

export type SessionTitleSource = "default" | "auto" | "manual";

export type AutoModeLevel = "smart_readonly" | "smart_ops";

export type ReviewSource = "none" | "static_guard" | "llm_reviewer";

export interface AutoReviewConfig {
  enabled: boolean;
  provider_id: string;
  model_id: string;
  timeout_sec: number;
  min_confidence: number;
  max_concurrency: number;
}

export interface SetAutoModeRequest {
  enabled: boolean;
  duration_minutes?: number;
  level?: AutoModeLevel;
}

export interface SetAutoModeResponse {
  session_id: string;
  enabled: boolean;
  auto_mode_until: string | null;
  auto_mode_level: AutoModeLevel;
  server_time: string;
  reconciled_pending_count: number;
}

export interface SessionDTO {
  id: string;
  title: string;
  title_source?: SessionTitleSource;
  llm_provider_id?: string | null;
  auto_mode_until?: string | null;
  auto_mode_level?: AutoModeLevel;
  affinity_epoch?: number;
  affinity_key?: string;
  supports_affinity_routing?: boolean;
  prompt_frozen?: boolean;
  cache_stats?: SessionCacheStatsDTO | null;
  context_budget?: ContextBudgetDTO | null;
  rollup_state?: SessionRollupStateDTO | null;
  forked_from_session_id?: string;
  forked_from_message_id?: string;
  forked_from_title?: string;
  created_at: string;
  updated_at: string;
  nodes?: SessionNodeBinding[];
  pending_approvals_count?: number;
  is_running?: boolean;
}

export interface ForkSessionRequest {
  up_to_message_id: string;
  title?: string;
}

export interface ForkSessionResponse {
  session: SessionDTO;
  redirect_url: string;
  copied_message_count: number;
  copied_attachment_count: number;
  omitted_attachment_count: number;
  retained_node_ids: string[];
  dropped_node_ids: string[];
  rollup_preserved: boolean;
}

export interface SessionDiagnosticsCacheContextDTO {
  prompt_frozen: boolean;
  affinity_epoch: number;
  rollup_active: boolean;
  rollup_anchor_message_id?: string;
  rollup_cutoff_message_id?: string;
  skills_tool_enabled: boolean;
  subagent_tool_enabled: boolean;
  log_inspect_tool_enabled?: boolean;
  known_node_count: number;
  log_attachments_count?: number;
  log_attachments_total_bytes?: number;
  log_inspect_calls_count?: number;
  requests: number;
  cache_hit_requests: number;
  total_input_tokens: number;
  total_cache_read_tokens: number;
  total_cache_write_tokens: number;
  total_output_tokens: number;
  total_prompt_tokens: number;
  cache_hit_rate: number;
  last_hit_rate: number;
  last_context_tokens: number;
  rollup_count: number;
  warming_count: number;
  last_provider_type?: string;
  last_model_id?: string;
  cache_stats: SessionCacheStatsDTO;
}

export interface SessionDiagnosticsSlowCommandDTO {
  id: string;
  node_id: string;
  original_command: string;
  final_command: string;
  risk_level: RiskLevel;
  trigger_type: TriggerType;
  status: string;
  exit_code?: number | null;
  duration_ms: number;
  created_at: string;
}

export interface SessionDiagnosticsCommandsDTO {
  total_count: number;
  l1_count: number;
  l2_count: number;
  l3_count: number;
  by_status: Record<string, number>;
  finished_count: number;
  total_duration_ms: number;
  avg_duration_ms: number;
  p95_duration_ms: number;
  slowest_commands: SessionDiagnosticsSlowCommandDTO[];
}

export interface SessionDiagnosticsSubagentSummaryDTO {
  id: string;
  origin_kind: TriageOriginKind;
  objective: string;
  status: TriageRunStatus;
  steps_used: number;
  max_steps: number;
  node_ids: string[];
  model_id?: string;
  prompt_tokens: number;
  completion_tokens: number;
  cached_tokens: number;
  duration_ms: number;
  started_at: string;
  finished_at?: string | null;
  created_at: string;
}

export interface SessionDiagnosticsSubagentsDTO {
  total_runs: number;
  by_status: Record<string, number>;
  total_steps: number;
  total_duration_ms: number;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_cached_tokens: number;
  cache_hit_rate: number;
  recent_runs: SessionDiagnosticsSubagentSummaryDTO[];
}

export interface SessionForkSummaryDTO {
  id: string;
  title: string;
  forked_from_message_id: string;
  created_at: string;
  updated_at: string;
}

export interface SessionDiagnosticsLineageDTO {
  has_parent: boolean;
  parent_exists: boolean;
  parent_deleted: boolean;
  parent_session_id?: string;
  parent_title?: string;
  forked_from_message_id?: string;
  forked_from_title?: string;
  child_forks: SessionForkSummaryDTO[];
  total_child_forks: number;
}

export type TokenUsagePurpose =
  | "chat"
  | "rollup"
  | "title"
  | "warmer"
  | "auto_review"
  | "triage_subagent"
  | "triage_external"
  | "cron"
  | "connection_test"
  | "unknown";

export type TokenUsageActorType = "user" | "service_token" | "cron" | "system";

export type TokenUsageStatus = "exact" | "partial" | "unavailable";

export type TokenUsageOutcome = "completed" | "cancelled" | "error";

export type TokenUsageRangePreset = "24h" | "7d" | "30d" | "90d" | "custom";

export interface TokenUsageRangeDTO {
  from: string;
  to: string;
  granularity: "hour" | "day" | string;
  source: "events" | "daily_rollup" | string;
}

export type UsageOrigin = "web" | "mcp" | "cron" | "triage";

export type UsageWindowPreset = "24h" | "7d" | "30d" | "90d";

export type UsageBreakdownGroupBy = "provider_model" | "attribution";

export type ToolUsageCategory =
  | "exec"
  | "log_inspect"
  | "skill"
  | "subagent"
  | "mcp"
  | "other";

export interface TokenUsageTotalsDTO {
  requests: number;
  total_calls?: number;
  exact_usage_requests: number;
  partial_usage_requests: number;
  unavailable_requests: number;
  cache_hit_requests: number;
  error_requests: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_rate: number;
  cache_hit_ratio?: number | null;
  avg_latency_ms: number;
}

export interface TokenUsageSeriesPointDTO {
  bucket: string;
  requests: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_rate: number;
  cache_hit_ratio?: number | null;
}

export interface TokenUsagePurposeBreakdownDTO {
  purpose: TokenUsagePurpose;
  requests: number;
  exact_usage_requests: number;
  partial_usage_requests: number;
  unavailable_requests: number;
  cache_hit_requests: number;
  error_requests: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_rate: number;
  avg_latency_ms: number;
}

export interface TokenUsageProviderModelBreakdownDTO {
  provider_id: string;
  provider_name: string;
  provider_type: string;
  model_id: string;
  requests: number;
  exact_usage_requests: number;
  partial_usage_requests: number;
  unavailable_requests: number;
  cache_hit_requests: number;
  error_requests: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_rate: number;
  avg_latency_ms: number;
}

export interface TokenUsageTopSessionDTO {
  session_id: string;
  title: string;
  origin?: string;
  session_deleted: boolean;
  requests: number;
  call_count?: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_rate: number;
  cache_hit_ratio?: number | null;
  last_activity_at?: string | null;
  last_active_at?: string | null;
}

export interface TokenUsageDailyPointDTO {
  day_utc: string;
  requests: number;
  total_calls: number;
  input_tokens: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_ratio: number | null;
}

export interface TokenUsageDailyResponse {
  from: string;
  to: string;
  origin?: string;
  items: TokenUsageDailyPointDTO[];
  server_time: string;
}

export interface TokenUsageBreakdownItemDTO {
  group_key: string;
  provider_id?: string;
  provider_name?: string;
  provider_type?: string;
  model_id?: string;
  attribution?: string;
  uncached_input_tokens: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  call_count: number;
  error_count: number;
  cache_hit_ratio: number | null;
  avg_latency_ms: number;
}

export interface TokenUsageBreakdownResponse {
  from: string;
  to: string;
  group_by: UsageBreakdownGroupBy | string;
  origin?: string;
  items: TokenUsageBreakdownItemDTO[];
  server_time: string;
}

export interface TokenUsageTopSessionAnalyticsDTO {
  session_id: string;
  title: string;
  origin: string;
  session_deleted: boolean;
  call_count: number;
  uncached_input_tokens: number;
  input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_ratio: number | null;
  last_active_at?: string | null;
}

export interface TokenUsageTopSessionsResponse {
  from: string;
  to: string;
  origin?: string;
  limit: number;
  items: TokenUsageTopSessionAnalyticsDTO[];
  server_time: string;
}

export interface ToolUsageSummaryResponse {
  from: string;
  to: string;
  total_calls: number;
  ok_calls: number;
  error_calls: number;
  success_rate: number;
  exec_calls: number;
  auto_allow_count: number;
  auto_allow_rate: number;
  guard_intervention_count: number;
  guard_intervention_rate: number;
  avg_duration_ms: number;
  p95_duration_ms: number | null;
  avg_approval_wait_ms: number;
  server_time: string;
}

export interface ToolUsageDailyPointDTO {
  day_utc: string;
  tool_category: ToolUsageCategory | string;
  call_count: number;
  error_count: number;
}

export interface ToolUsageDailyResponse {
  from: string;
  to: string;
  items: ToolUsageDailyPointDTO[];
  server_time: string;
}

export interface ToolGuardFunnelResponse {
  from: string;
  to: string;
  auto_allow: number;
  approved: number;
  rejected: number;
  expired: number;
  blocked: number;
  server_time: string;
}

export interface ToolTopCommandDTO {
  command_key: string;
  call_count: number;
  ok_count: number;
  error_count: number;
  success_rate: number;
  approval_count: number;
  approval_rate: number;
  avg_duration_ms: number;
}

export interface ToolTopCommandsResponse {
  from: string;
  to: string;
  limit: number;
  items: ToolTopCommandDTO[];
  server_time: string;
}

export interface ToolTopErrorDTO {
  tool_category: ToolUsageCategory | string;
  tool_name: string;
  command_key: string;
  error_code: string;
  count: number;
}

export interface ToolTopErrorsResponse {
  from: string;
  to: string;
  limit: number;
  items: ToolTopErrorDTO[];
  server_time: string;
}

export interface ToolTopNodeDTO {
  node_id: string;
  node_name: string;
  node_deleted: boolean;
  call_count: number;
  error_count: number;
  error_rate: number;
  avg_duration_ms: number;
}

export interface ToolTopNodesResponse {
  from: string;
  to: string;
  limit: number;
  items: ToolTopNodeDTO[];
  server_time: string;
}

export interface TokenUsageRecorderHealthDTO {
  dropped_events: number;
  write_errors: number;
  write_failed_events?: number;
  retention_days: number;
}

export interface TokenUsageSummaryResponse {
  range: TokenUsageRangeDTO;
  totals: TokenUsageTotalsDTO;
  series: TokenUsageSeriesPointDTO[];
  by_purpose: TokenUsagePurposeBreakdownDTO[];
  by_provider_model: TokenUsageProviderModelBreakdownDTO[];
  top_sessions: TokenUsageTopSessionDTO[];
  top_sessions_partial?: boolean;
  recorder_health: TokenUsageRecorderHealthDTO;
  server_time: string;
}

export interface TokenUsageEventDTO {
  id: string;
  created_at: string;
  usage_date: string;
  purpose: TokenUsagePurpose;
  session_id?: string;
  triage_run_id?: string;
  cron_job_id?: string;
  actor_type: TokenUsageActorType;
  actor_id?: string;
  provider_id: string;
  provider_name: string;
  provider_type: string;
  wire_api: string;
  model_id: string;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  usage_status: TokenUsageStatus;
  outcome: TokenUsageOutcome;
  stop_reason?: string;
  affinity_hit: boolean;
  latency_ms: number;
}

export interface TokenUsageEventsResponse {
  items: TokenUsageEventDTO[];
  total: number;
  limit: number;
  offset: number;
  server_time: string;
}

export interface TokenUsageSummaryQuery {
  range?: TokenUsageRangePreset;
  from?: string;
  to?: string;
  origin?: UsageOrigin | "";
  provider_id?: string;
  model_id?: string;
  purpose?: TokenUsagePurpose | "";
  session_id?: string;
  triage_run_id?: string;
  cron_job_id?: string;
}

export interface TokenUsageDailyQuery {
  from?: string;
  to?: string;
  origin?: UsageOrigin | "";
  provider_id?: string;
  model_id?: string;
  purpose?: TokenUsagePurpose | "";
}

export interface TokenUsageBreakdownQuery {
  from?: string;
  to?: string;
  group_by?: UsageBreakdownGroupBy;
  origin?: UsageOrigin | "";
  provider_id?: string;
  model_id?: string;
  purpose?: TokenUsagePurpose | "";
}

export interface TokenUsageTopSessionsQuery {
  from?: string;
  to?: string;
  origin?: UsageOrigin | "";
  provider_id?: string;
  model_id?: string;
  purpose?: TokenUsagePurpose | "";
  limit?: number;
}

export interface ToolUsageQuery {
  from?: string;
  to?: string;
  origin?: UsageOrigin | "";
  node_id?: string;
  tool_category?: ToolUsageCategory | "";
}

export interface ToolUsageTopQuery extends ToolUsageQuery {
  limit?: number;
}

export interface TokenUsageEventsQuery {
  from?: string;
  to?: string;
  provider_id?: string;
  model_id?: string;
  purpose?: TokenUsagePurpose | "";
  session_id?: string;
  triage_run_id?: string;
  cron_job_id?: string;
  usage_status?: TokenUsageStatus | "";
  outcome?: TokenUsageOutcome | "";
  limit?: number;
  offset?: number;
}

export interface SessionDiagnosticsTokenUsageDTO {
  total_requests: number;
  exact_usage_requests: number;
  partial_usage_requests: number;
  unavailable_requests: number;
  cache_hit_requests: number;
  error_requests: number;
  uncached_input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_input_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  total_tokens: number;
  cache_hit_rate: number;
  direct_branch_tokens: number;
  subagent_tokens: number;
  by_purpose: TokenUsagePurposeBreakdownDTO[];
  by_model: TokenUsageProviderModelBreakdownDTO[];
  ledger_backed: boolean;
}

export interface SessionDiagnosticsResponse {
  session_id: string;
  title: string;
  created_at: string;
  updated_at: string;
  message_count: number;
  cache_and_context: SessionDiagnosticsCacheContextDTO;
  commands: SessionDiagnosticsCommandsDTO;
  subagents: SessionDiagnosticsSubagentsDTO;
  lineage: SessionDiagnosticsLineageDTO;
  token_usage?: SessionDiagnosticsTokenUsageDTO;
}

export interface ListSessionsQuery {
  q?: string;
  node_id?: string;
  from?: string;
  to?: string;
  has_pending_approvals?: boolean;
  limit?: number;
  offset?: number;
}

export interface ListSessionsResponse {
  sessions: SessionDTO[];
  total?: number;
  limit?: number;
  offset?: number;
  has_more?: boolean;
  server_time?: string;
}

export type SearchMatchType =
  | "title"
  | "user"
  | "assistant"
  | "command"
  | "output";

export type SearchSortMode = "relevance" | "updated_at";

export interface SnippetSegmentDTO {
  text: string;
  match: boolean;
}

export interface SessionSearchHitDTO {
  match_type: SearchMatchType;
  command_field?: "original" | "final" | "both" | string;
  session_id: string;
  message_id: string | null;
  execution_id: string | null;
  node_id?: string;
  node_name?: string;
  snippet: string;
  snippet_segments: SnippetSegmentDTO[];
  created_at: string;
  score: number;
}

export interface SessionSearchGroupDTO {
  session_id: string;
  session_title: string;
  session_updated_at: string;
  nodes: SessionNodeBinding[];
  pending_approvals_count: number;
  match_count: number;
  matches: SessionSearchHitDTO[];
}

export interface SessionSearchQuery {
  q: string;
  include_commands?: boolean;
  include_output?: boolean;
  session_id?: string;
  node_id?: string;
  from?: string;
  to?: string;
  sort?: SearchSortMode;
  limit?: number;
  offset?: number;
  hits_per_session?: number;
}

export interface SessionSearchResponse {
  query: string;
  terms: string[];
  sort: SearchSortMode;
  include_commands: boolean;
  include_output: boolean;
  items: SessionSearchGroupDTO[];
  total_sessions: number;
  total_hits: number;
  limit: number;
  offset: number;
  has_more: boolean;
  candidates_capped: boolean;
  output_scan_truncated: boolean;
  output_scan_limit_reason?: "row_limit" | "byte_limit" | "timeout" | string;
  server_time?: string;
}

export interface CreateSessionRequest {
  title?: string;
  llm_provider_id?: string;
  node_ids?: string[];
}

export interface MessageAttachment {
  id: string;
  session_id?: string;
  kind?: "image" | "text_log";
  mime_type: string;
  filename?: string;
  size_bytes: number;
  width: number;
  height: number;
  encoding?: string;
  line_count?: number;
  redaction_count?: number;
  hydration_mode?: "inline_full" | "digest_tool" | string;
  url: string;
  created_at?: string;
}

export interface LogTimeRangeDTO {
  first?: string;
  last?: string;
}

export interface LogLevelCountsDTO {
  fatal: number;
  error: number;
  warn: number;
}

export interface LogErrorFingerprintDTO {
  fingerprint: string;
  count: number;
  first_line: number;
  last_line: number;
}

export interface LogSummaryDTO {
  version: number;
  line_count: number;
  size_bytes: number;
  encoding: string;
  redaction_count: number;
  time_range?: LogTimeRangeDTO;
  level_counts: LogLevelCountsDTO;
  top_errors?: LogErrorFingerprintDTO[];
}

export interface LogPreviewLine {
  number: number;
  text: string;
}

export interface LogPreviewResponse {
  attachment_id: string;
  session_id: string;
  filename?: string;
  encoding?: string;
  size_bytes: number;
  total_lines: number;
  redaction_count: number;
  hydration_mode?: "inline_full" | "digest_tool" | string;
  start_line: number;
  end_line: number;
  returned_lines: number;
  truncated: boolean;
  next_start_line?: number;
  summary?: LogSummaryDTO;
  lines: LogPreviewLine[];
}

export interface MessageDTO {
  id: string;
  session_id: string;
  role: "user" | "assistant" | "tool" | "system";
  content: string;
  reasoning_content?: string;
  tool_calls_json?: string;
  attachments?: MessageAttachment[];
  handoff?: TriageHandoffContextMeta | null;
  created_at: string;
}

export type SessionMessage = MessageDTO;

export interface PostSessionMessageResponse {
  accepted?: boolean;
  session_id?: string;
  status?: string;
  message_id?: string;
  attachments?: MessageAttachment[];
}

export type TriggerType =
  | "l1_auto"
  | "approved"
  | "modified"
  | "auto_mode"
  | "auto_mode_llm_review"
  | "rejected";

export type AuditOriginFilter = "all" | "web" | "external" | "triage";

export type ExternalOriginKind = "external_mcp" | "external_rest";

export type TriageOriginKind =
  | "web_subagent"
  | "external_mcp_triage"
  | "external_rest_triage"
  | "cron_triage";

export type TriageSeverity = "healthy" | "warning" | "critical";

export type TriageRunStatus =
  | "running"
  | "completed"
  | "partial"
  | "failed"
  | "canceled";

export type TriageExecutionStatus =
  | "blocked"
  | "running"
  | "completed"
  | "failed"
  | "canceled";

export interface TriageTokenUsage {
  prompt_tokens: number;
  completion_tokens: number;
  cached_tokens: number;
}

export interface TriageSuggestedAction {
  node_id: string;
  command: string;
  reason: string;
  risk_hint?: string;
}

export interface TriageRunDTO {
  id: string;
  origin_kind: TriageOriginKind;
  parent_session_id?: string;
  parent_tool_call_id?: string;
  service_token_id?: string;
  actor_label?: string;
  cron_job_id?: string;
  severity?: TriageSeverity | "";
  node_ids: string[];
  skill_slugs: string[];
  objective: string;
  status: TriageRunStatus;
  steps_used: number;
  max_steps: number;
  provider_id?: string;
  model_id?: string;
  token_usage: TriageTokenUsage;
  summary_markdown: string;
  suggested_actions: TriageSuggestedAction[];
  error_message?: string;
  handoff_session_id?: string;
  duration_ms: number;
  started_at: string;
  finished_at?: string | null;
  created_at: string;
}

export interface TriageExecutionDTO {
  id: string;
  triage_run_id: string;
  step_index: number;
  node_id: string;
  command: string;
  risk_level: RiskLevel;
  guard_rule?: string;
  guard_reason?: string;
  status: TriageExecutionStatus;
  exit_code?: number | null;
  output_text: string;
  output_truncated: boolean;
  duration_ms: number;
  started_at?: string | null;
  finished_at?: string | null;
  created_at: string;
}

export interface TriageRunListQuery {
  origin?: TriageOriginKind | "all" | "";
  status?: TriageRunStatus | "";
  cron_job_id?: string;
  severity?: TriageSeverity | "";
  node_id?: string;
  q?: string;
  from?: string;
  to?: string;
  limit?: number;
  offset?: number;
}

export interface TriageRunListResponse {
  items: TriageRunDTO[];
  total: number;
  running_count: number;
  limit: number;
  offset: number;
  server_time: string;
}

export interface TriageRunDetailResponse extends TriageRunDTO {
  run: TriageRunDTO;
  evidence_exec_ids: string[];
  executions: TriageExecutionDTO[];
  server_time: string;
}

export interface TriageHandoffContextMeta {
  kind: "triage_handoff" | string;
  triage_id: string;
  origin_kind: TriageOriginKind;
  actor_label?: string;
  status: TriageRunStatus;
  objective: string;
  node_ids: string[];
  bound_node_ids: string[];
  missing_node_ids?: string[];
  summary_markdown: string;
  evidence_exec_ids: string[];
  suggested_actions: TriageSuggestedAction[];
  steps_used: number;
  max_steps: number;
  duration_ms: number;
}

export interface TriageHandoffRequest {
  force_new?: boolean;
}

export interface TriageHandoffResponse {
  session_id: string;
  workbench_url: string;
  reused: boolean;
  bound_node_ids: string[];
  missing_node_ids?: string[];
  notice?: string;
}

export type ExternalToolName =
  | "apis_exec_readonly"
  | "apis_exec_mutate"
  | "rest";

export type ExternalApprovalMode =
  | "none_l1"
  | "apis_oob"
  | "client_delegated"
  | "blocked";

export type ExternalExecutionStatus =
  | "blocked"
  | "pending_approval"
  | "running"
  | "completed"
  | "failed"
  | "rejected"
  | "expired"
  | "canceled";

export type ServiceTokenMaxRiskLevel = "L1" | "L2";

export type L2ApprovalPolicy = "apis_oob" | "client_delegated";

export type ServiceTokenCapability =
  | "nodes:read"
  | "exec:propose"
  | "audit:read"
  | "history:search"
  | "skills:read"
  | "triage:delegate"
  | "cron:read";

// ============================================================================
// Event Notification Bus DTOs (Aligned with internal/server/api/notifications.go)
// ============================================================================

export type NotificationChannelType =
  | "generic_webhook"
  | "bark"
  | "feishu"
  | "dingtalk"
  | "telegram";

export type NotificationDeliveryStatus = "success" | "failed" | "suppressed";

export type NotificationEventType =
  | "external_approval.pending"
  | "cron_triage.alert"
  | "node.status_alert"
  | "test.ping";

export interface NotificationChannelExtraConfig {
  chat_id?: string;
  group?: string;
}

export interface NotificationChannelDTO {
  id: string;
  name: string;
  channel_type: NotificationChannelType;
  target_masked: string;
  has_secret: boolean;
  extra_config: NotificationChannelExtraConfig;
  events: string[];
  allowed_private_cidrs: string;
  debounce_sec: number;
  enabled: boolean;
  last_delivery_status?: string;
  last_delivery_at?: string | null;
  last_delivery_error?: string;
  created_at: string;
  updated_at: string;
}

export interface NotificationChannelListResponse {
  items: NotificationChannelDTO[];
  event_types: string[];
  server_time: string;
}

export interface CreateNotificationChannelRequest {
  name: string;
  channel_type: NotificationChannelType;
  target: string;
  secret?: string;
  extra_config?: NotificationChannelExtraConfig;
  events?: string[];
  allowed_private_cidrs?: string;
  debounce_sec?: number;
  enabled?: boolean;
}

export interface UpdateNotificationChannelRequest {
  name: string;
  channel_type: NotificationChannelType;
  target?: string;
  secret?: string;
  clear_secret?: boolean;
  extra_config?: NotificationChannelExtraConfig;
  events?: string[];
  allowed_private_cidrs?: string;
  debounce_sec?: number;
}

export interface DeleteNotificationChannelResponse {
  ok: boolean;
  id: string;
}

export interface NotificationDeliveryResult {
  delivery_id: string;
  channel_id: string;
  channel_name: string;
  status: NotificationDeliveryStatus;
  attempts: number;
  http_status: number;
  error_message?: string;
  duration_ms: number;
}

export interface NotificationDeliveryDTO {
  id: string;
  channel_id: string;
  channel_name: string;
  event_type: string;
  entity_id?: string;
  status: NotificationDeliveryStatus;
  attempts: number;
  http_status: number;
  error_message?: string;
  duration_ms: number;
  created_at: string;
}

export interface ListNotificationDeliveriesQuery {
  channel_id?: string;
  event_type?: string;
  status?: NotificationDeliveryStatus | "";
  limit?: number;
  offset?: number;
}

export interface NotificationDeliveryListResponse {
  items: NotificationDeliveryDTO[];
  total: number;
  limit: number;
  offset: number;
  server_time: string;
}

// ============================================================================
// Scheduled Read-Only Cron Triage DTOs (Aligned with internal/server/api/cron.go)
// ============================================================================

export type CronNotifyMinSeverity = "warning" | "critical" | "none";

export interface CronSchedulerStatusDTO {
  running: boolean;
  in_flight_count: number;
  in_flight_jobs: string[];
}

export interface CronJobDTO {
  id: string;
  name: string;
  cron_expr: string;
  timezone: string;
  node_ids: string[];
  skill_slugs: string[];
  objective: string;
  max_steps: number;
  timeout_sec: number;
  notify_min_severity: CronNotifyMinSeverity;
  auto_handoff_on_critical: boolean;
  enabled: boolean;
  consecutive_failures: number;
  last_run_id?: string;
  last_run_status?: string;
  last_severity?: TriageSeverity | "";
  last_error?: string;
  last_run_at?: string | null;
  next_run_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface CronJobListResponse {
  items: CronJobDTO[];
  scheduler: CronSchedulerStatusDTO;
  server_time: string;
}

export interface ListCronJobsQuery {
  enabled_only?: boolean;
}

export interface CreateCronJobRequest {
  name: string;
  cron_expr: string;
  timezone?: string;
  node_ids: string[];
  skill_slugs?: string[];
  objective: string;
  max_steps?: number;
  timeout_sec?: number;
  notify_min_severity?: CronNotifyMinSeverity;
  auto_handoff_on_critical?: boolean;
  enabled?: boolean;
}

export interface UpdateCronJobRequest {
  name: string;
  cron_expr: string;
  timezone?: string;
  node_ids: string[];
  skill_slugs?: string[];
  objective: string;
  max_steps?: number;
  timeout_sec?: number;
  notify_min_severity?: CronNotifyMinSeverity;
  auto_handoff_on_critical?: boolean;
}

export interface DeleteCronJobResponse {
  ok: boolean;
  id: string;
  canceled_in_flight: boolean;
}

export interface TriggerCronJobResponse {
  triage_id?: string;
  status?: TriageRunStatus;
  severity?: TriageSeverity | "";
  skipped: boolean;
  skip_reason?: string;
  handoff_session_id?: string;
  handoff_url?: string;
}

export interface ListCronJobRunsQuery {
  severity?: TriageSeverity | "";
  status?: TriageRunStatus | "";
  limit?: number;
  offset?: number;
}

export type SkillSource = "builtin" | "custom" | "imported";

export interface SkillDTO {
  id: string;
  slug: string;
  name: string;
  description: string;
  tags: string[];
  body_markdown: string;
  source: SkillSource;
  enabled: boolean;
  content_sha256: string;
  created_at: string;
  updated_at: string;
}

export interface SkillListResponse {
  items: SkillDTO[];
  enabled_count: number;
  max_enabled_count: number;
  index_runes: number;
  max_index_runes: number;
}

export interface ListSkillsQuery {
  enabled?: boolean;
  source?: SkillSource | "";
  tag?: string;
  q?: string;
}

export interface CreateSkillRequest {
  slug: string;
  name: string;
  description: string;
  tags?: string[];
  body_markdown: string;
  enabled?: boolean;
}

export interface UpdateSkillRequest {
  slug?: string;
  name: string;
  description: string;
  tags?: string[];
  body_markdown: string;
  enabled?: boolean;
}

export interface ImportSkillRequest {
  markdown: string;
  overwrite_slug?: boolean;
}

export interface DeleteSkillResponse {
  ok: boolean;
  id: string;
}

export interface ExportSkillResult {
  filename: string;
  content: string;
}

export type ServiceTokenStatus = "active" | "expired" | "revoked";

export interface ServiceTokenDTO {
  id: string;
  name: string;
  actor_label: string;
  token_prefix: string;
  node_scope_ids: string[];
  max_risk_level: ServiceTokenMaxRiskLevel;
  l2_approval_policy: L2ApprovalPolicy;
  capabilities: ServiceTokenCapability[];
  allowed_cidrs: string[];
  expires_at: string;
  revoked_at?: string | null;
  last_used_at?: string | null;
  last_used_ip?: string;
  created_by: string;
  created_at: string;
  status: ServiceTokenStatus;
}

export interface ServiceTokenListResponse {
  tokens: ServiceTokenDTO[];
}

export interface CreateServiceTokenRequest {
  name: string;
  actor_label: string;
  node_scope_ids: string[];
  max_risk_level?: ServiceTokenMaxRiskLevel;
  l2_approval_policy?: L2ApprovalPolicy;
  capabilities?: ServiceTokenCapability[];
  allowed_cidrs?: string[];
  expires_in_days?: number;
}

export interface CreateServiceTokenResponse {
  token: ServiceTokenDTO;
  raw_token: string;
  mcp_endpoint: string;
}

export interface RevokeServiceTokenResponse {
  ok: boolean;
  id: string;
  revoked: boolean;
  canceled_pending_approvals: number;
}

export interface ExternalApprovalDTO {
  id: string;
  origin_kind: ExternalOriginKind;
  service_token_id: string;
  actor_label: string;
  tool_name: ExternalToolName;
  node_id: string;
  node_name?: string;
  command: string;
  reason?: string;
  risk_level: RiskLevel;
  guard_rule?: string;
  guard_reason?: string;
  approval_mode: ExternalApprovalMode;
  status: ExternalExecutionStatus;
  approval_url?: string;
  approval_expires_at?: string | null;
  approved_by?: string;
  approved_at?: string | null;
  reject_reason?: string;
  exit_code?: number | null;
  output_text: string;
  truncated: boolean;
  duration_ms: number;
  started_at?: string | null;
  finished_at?: string | null;
  created_at: string;
}

export interface ExternalApprovalListQuery {
  status?: ExternalExecutionStatus | "all";
  limit?: number;
  offset?: number;
}

export interface ExternalApprovalListResponse {
  items: ExternalApprovalDTO[];
  total: number;
  pending_count: number;
  limit: number;
  offset: number;
  server_time: string;
}

export interface ApproveExternalApprovalRequest {
  comment?: string;
}

export interface RejectExternalApprovalRequest {
  reason?: string;
}

export interface ExternalApprovalDecisionResponse {
  ok: boolean;
  execution: ExternalApprovalDTO;
}

export interface CommandExecutionDTO {
  id: string;
  session_id: string;
  message_id?: string | null;
  node_id: string;
  original_command: string;
  final_command: string;
  risk_level: RiskLevel;
  trigger_type: TriggerType;
  reject_reason?: string;
  status: string;
  exit_code?: number | null;
  output_text?: string;
  truncated: boolean;
  duration_ms: number;
  elapsed_ms?: number | null;
  started_at?: string | null;
  created_at: string;
  origin_kind?: ExternalOriginKind | TriageOriginKind | "web_session" | string;
  actor_label?: string;
  tool_name?: ExternalToolName | string;
  approval_mode?: ExternalApprovalMode | string;
  triage_run_id?: string;
  review_source?: ReviewSource | string;
  review_decision?: string;
  review_model?: string;
  review_reason?: string;
  review_latency_ms?: number;
}

export interface PendingApprovalDTO {
  task_id: string;
  session_id: string;
  message_id: string;
  tool_call_id: string;
  node_id: string;
  command: string;
  reason: string;
  timeout_sec: number;
  risk_level: RiskLevel;
  rule_id: string;
  risk_reason: string;
  created_at: string;
  expires_at?: string;
  auto_approve_blocked?: boolean;
  auto_approve_block_code?: string;
  auto_approve_block_reason?: string;
  review_source?: ReviewSource;
  review_model?: string;
  review_latency_ms?: number;
}

export interface SessionDetailResponse {
  session: SessionDTO;
  nodes: SessionNodeBinding[];
  messages: MessageDTO[];
  executions: CommandExecutionDTO[];
  pending_approvals: PendingApprovalDTO[];
  is_running?: boolean;
  server_time?: string;
}

export interface ApprovalDecisionRequest {
  action: "approve" | "modify" | "reject";
  modified_command?: string;
  reject_reason?: string;
  confirm_high_risk?: boolean;
}

export interface BatchApprovalDecisionItem extends ApprovalDecisionRequest {
  task_id: string;
}

export interface ListApprovalsResponse {
  approvals: PendingApprovalDTO[];
}

export interface AuditQuery {
  origin?: AuditOriginFilter;
  session_id?: string;
  triage_run_id?: string;
  node_id?: string;
  risk_level?: RiskLevel | "";
  trigger_type?: TriggerType | "";
  status?: string;
  q?: string;
  from?: string;
  to?: string;
  limit?: number;
  offset?: number;
}

export interface ListAuditResponse {
  items: CommandExecutionDTO[];
  limit: number;
  offset: number;
  server_time?: string;
}

export type ProviderType =
  | "openai"
  | "claude"
  | "gemini"
  | "deepseek"
  | "opencode_go"
  | "ollama_pro"
  | "codex";

export type WireAPI =
  | "openai_chat"
  | "openai_responses"
  | "anthropic_messages"
  | "gemini_generate"
  | "ollama_chat";

export type AuthType = "api_key" | "oauth_codex" | "none";

export type OAuthStatus =
  | "disconnected"
  | "valid"
  | "expiring_soon"
  | "expired";

export type ThinkingLevel =
  | "off"
  | "minimal"
  | "low"
  | "medium"
  | "high"
  | "max";

export type ReasoningSummaryLevel = "auto" | "concise" | "detailed";

export type ModelSource = "remote" | "preset" | "preset_fallback";

export type CacheTTLOption = "5m" | "1h";
export type PromptCacheKeyMode = "auto" | "enabled" | "disabled";

export interface ProviderExtraConfig {
  max_tokens?: number;
  thinking_level?: ThinkingLevel | "";
  thinking_budget?: number;
  num_ctx?: number;
  prompt_caching?: boolean;
  cache_ttl?: CacheTTLOption | "";
  prompt_cache_key_mode?: PromptCacheKeyMode | "";
  session_affinity_header?: string;
  context_window?: number;
  reasoning_summary?: ReasoningSummaryLevel | "";
  supports_vision?: boolean | null;
  custom_headers?: Record<string, string>;
}

export interface RecommendedModelDTO {
  id: string;
  label: string;
  supports_vision?: boolean;
}

export interface OpenCodeGoPrefixRuleDTO {
  prefixes: string[];
  wire_api: WireAPI;
  base_url: string;
  note?: string;
}

export interface ProviderPresetDTO {
  provider_type: ProviderType;
  display_name: string;
  description: string;
  default_base_url: string;
  default_wire_api: WireAPI;
  allowed_wire_apis: WireAPI[];
  default_auth_type: AuthType;
  allowed_auth_types: AuthType[];
  default_model_id: string;
  recommended_models: RecommendedModelDTO[];
  default_temperature: number;
  default_max_tool_steps: number;
  default_extra_config: ProviderExtraConfig;
  config_hint: string;
  model_prefix_rules?: OpenCodeGoPrefixRuleDTO[];
}

export interface ProviderCatalogDTO {
  presets: ProviderPresetDTO[];
  opencode_go_rules: OpenCodeGoPrefixRuleDTO[];
}

export interface LLMProviderDTO {
  id: string;
  name: string;
  provider_type: ProviderType;
  wire_api: WireAPI;
  auth_type: AuthType;
  base_url: string;
  model_id: string;
  temperature: number;
  max_tool_steps: number;
  is_default: boolean;
  api_key_set: boolean;
  api_key_masked: string;
  oauth_connected: boolean;
  oauth_account_masked: string;
  oauth_expires_at?: string | null;
  oauth_status: OAuthStatus;
  extra_config: ProviderExtraConfig;
  supports_vision: boolean;
  supports_vision_override: boolean | null;
  supports_vision_detected: boolean;
}

export interface CreateLLMProviderRequest {
  name: string;
  provider_type?: ProviderType;
  wire_api?: WireAPI;
  auth_type?: AuthType;
  base_url?: string;
  api_key?: string;
  pending_oauth_id?: string;
  model_id: string;
  temperature?: number;
  max_tool_steps?: number;
  is_default?: boolean;
  extra_config?: ProviderExtraConfig;
  extra_config_json?: string;
  supports_vision?: boolean | null;
  supports_vision_override?: boolean | null;
}

export interface UpdateLLMProviderRequest {
  name?: string;
  provider_type?: ProviderType;
  wire_api?: WireAPI;
  auth_type?: AuthType;
  base_url?: string;
  api_key?: string;
  clear_api_key?: boolean;
  pending_oauth_id?: string;
  model_id?: string;
  temperature?: number;
  max_tool_steps?: number;
  is_default?: boolean;
  extra_config?: ProviderExtraConfig;
  extra_config_json?: string;
  supports_vision?: boolean | null;
  supports_vision_override?: boolean | null;
}

export type UpsertLLMProviderRequest = CreateLLMProviderRequest &
  UpdateLLMProviderRequest;

export interface TestLLMConfigPayload {
  provider_id?: string;
  provider_type?: ProviderType;
  wire_api?: WireAPI;
  auth_type?: AuthType;
  base_url?: string;
  api_key?: string;
  pending_oauth_id?: string;
  model_id?: string;
  temperature?: number;
  extra_config?: ProviderExtraConfig;
  extra_config_json?: string;
}

export interface FetchModelsRequest {
  provider_id?: string;
  provider_type?: ProviderType;
  wire_api?: WireAPI;
  auth_type?: AuthType;
  base_url?: string;
  api_key?: string;
  pending_oauth_id?: string;
  model_id?: string;
}

export interface FetchModelsResponse {
  source: ModelSource;
  models: RecommendedModelDTO[];
  warning?: string;
}

export interface CodexOAuthStartRequest {
  provider_id?: string;
}

export interface CodexOAuthStartResponse {
  flow_id: string;
  authorize_url: string;
  expires_at: string;
}

export interface CodexOAuthExchangeRequest {
  flow_id: string;
  callback_input?: string;
  code?: string;
  state?: string;
}

export interface CodexOAuthExchangeResponse {
  ok: boolean;
  provider_id?: string;
  pending_oauth_id?: string;
  oauth_connected: boolean;
  oauth_account_masked: string;
  oauth_expires_at: string;
  oauth_status: OAuthStatus;
}

export interface CodexOAuthRevokeResponse {
  ok: boolean;
  id: string;
  oauth_connected: boolean;
  oauth_status: OAuthStatus;
}

export interface LLMConnectionTestResult {
  ok: boolean;
  latency_ms: number;
  model: string;
  tool_calling_supported: boolean;
  message: string;
}

export interface SettingsResponse {
  global_context: string;
  l1_custom_whitelist: string[];
  disabled_builtins: string[];
  builtin_l1_rules: unknown[];
  builtin_l3_rules: unknown[];
  llm_providers_count: number;
  has_llm_provider: boolean;
  approval_cache_warming_enabled?: boolean;
  agent_server_url?: string;
  env_default_agent_server_url?: string;
  console_url?: string;
  ai_max_steps?: number;
  node_offline_notify_grace_seconds?: number;
  auto_review?: AutoReviewConfig;
}

// ============================================================================
// Unified API Client
// ============================================================================

export const api = {
  health: {
    check: (signal?: AbortSignal) =>
      request<HealthResponse>("/api/v1/health", {
        signal,
        skipAuthRedirect: true,
      }),
  },

  auth: {
    status: (signal?: AbortSignal) =>
      request<AuthStatusResponse>("/api/v1/auth/status", {
        signal,
        skipAuthRedirect: true,
      }),

    setup: (payload: { password: string; username?: string }) =>
      request<AuthTokenResponse>("/api/v1/auth/setup", {
        method: "POST",
        body: payload,
        skipAuthRedirect: true,
      }),

    login: (payload: { password: string; username?: string }) =>
      request<AuthTokenResponse>("/api/v1/auth/login", {
        method: "POST",
        body: payload,
        skipAuthRedirect: true,
      }),

    logout: () =>
      request<LogoutResponse>("/api/v1/auth/logout", {
        method: "POST",
        skipAuthRedirect: true,
      }),

    me: (signal?: AbortSignal) =>
      request<AuthMeResponse>("/api/v1/auth/me", { signal }),

    changePassword: (payload: ChangePasswordRequest) =>
      request<ChangePasswordResponse>("/api/v1/auth/password", {
        method: "POST",
        body: payload,
      }),
  },

  nodes: {
    list: (query?: ListNodesQuery, signal?: AbortSignal) =>
      request<ListNodesResponse>("/api/v1/nodes", {
        query: query as Record<string, string | undefined>,
        signal,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<NodeDetailResponse>(`/api/v1/nodes/${encodeURIComponent(id)}`, {
        signal,
      }),

    update: (id: string, payload: UpdateNodeRequest) =>
      request<NodeDTO>(`/api/v1/nodes/${encodeURIComponent(id)}`, {
        method: "PATCH",
        body: payload,
      }),

    delete: (id: string) =>
      request<{ ok?: boolean }>(`/api/v1/nodes/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),

    revoke: (id: string) =>
      request<{ ok?: boolean }>(
        `/api/v1/nodes/${encodeURIComponent(id)}/revoke`,
        {
          method: "POST",
        }
      ),

    upgrade: (id: string, payload: StartNodeUpgradeRequest = {}) =>
      request<AgentUpgradeDTO>(
        `/api/v1/nodes/${encodeURIComponent(id)}/upgrade`,
        {
          method: "POST",
          body: payload,
        }
      ),
  },

  upgrades: {
    startNode: (nodeId: string, payload: StartNodeUpgradeRequest = {}) =>
      request<AgentUpgradeDTO>(
        `/api/v1/nodes/${encodeURIComponent(nodeId)}/upgrade`,
        {
          method: "POST",
          body: payload,
        }
      ),

    startBatch: (payload: StartBatchUpgradeRequest) =>
      request<BatchUpgradeDetailResponse>("/api/v1/upgrades/batch", {
        method: "POST",
        body: payload,
      }),

    list: (query?: ListUpgradesQuery, signal?: AbortSignal) =>
      request<AgentUpgradeListResponse>("/api/v1/upgrades", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<AgentUpgradeDTO>(`/api/v1/upgrades/${encodeURIComponent(id)}`, {
        signal,
      }),

    cancel: (id: string) =>
      request<AgentUpgradeDTO>(
        `/api/v1/upgrades/${encodeURIComponent(id)}/cancel`,
        {
          method: "POST",
          body: {},
        }
      ),

    getBatch: (batchId: string, signal?: AbortSignal) =>
      request<BatchUpgradeDetailResponse>(
        `/api/v1/upgrades/batches/${encodeURIComponent(batchId)}`,
        { signal }
      ),

    cancelBatch: (batchId: string) =>
      request<BatchUpgradeDetailResponse>(
        `/api/v1/upgrades/batches/${encodeURIComponent(batchId)}/cancel`,
        {
          method: "POST",
          body: {},
        }
      ),

    resumeBatch: (batchId: string) =>
      request<BatchUpgradeDetailResponse>(
        `/api/v1/upgrades/batches/${encodeURIComponent(batchId)}/resume`,
        {
          method: "POST",
          body: {},
        }
      ),
  },

  sessions: {
    list: (query?: ListSessionsQuery, signal?: AbortSignal) =>
      request<ListSessionsResponse>("/api/v1/sessions", {
        query: query as Record<string, string | number | boolean | undefined>,
        signal,
      }),

    search: (query: SessionSearchQuery, signal?: AbortSignal) =>
      request<SessionSearchResponse>("/api/v1/sessions/search", {
        query: query as unknown as Record<
          string,
          string | number | boolean | undefined
        >,
        signal,
      }),

    create: (payload: CreateSessionRequest) =>
      request<SessionDTO>("/api/v1/sessions", {
        method: "POST",
        body: payload,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<SessionDetailResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}`,
        { signal }
      ),

    update: (
      id: string,
      payload: { title?: string; llm_provider_id?: string | null }
    ) =>
      request<SessionDTO>(`/api/v1/sessions/${encodeURIComponent(id)}`, {
        method: "PATCH",
        body: payload,
      }),

    autoTitle: (id: string) =>
      request<SessionDTO>(
        `/api/v1/sessions/${encodeURIComponent(id)}/auto-title`,
        {
          method: "POST",
        }
      ),

    delete: (id: string) =>
      request<{ ok?: boolean }>(`/api/v1/sessions/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),

    setNodes: (id: string, node_ids: string[]) =>
      request<{ nodes: SessionNodeBinding[] }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/nodes`,
        {
          method: "PUT",
          body: { node_ids },
        }
      ),

    addNode: (id: string, node_id: string) =>
      request<{ nodes: SessionNodeBinding[] }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/nodes`,
        {
          method: "POST",
          body: { node_id },
        }
      ),

    removeNode: (id: string, nodeId: string) =>
      request<{ ok?: boolean }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/nodes/${encodeURIComponent(nodeId)}`,
        {
          method: "DELETE",
        }
      ),

    getMessages: (id: string, signal?: AbortSignal) =>
      request<{ messages: MessageDTO[]; executions: CommandExecutionDTO[] }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/messages`,
        { signal }
      ),

    uploadAttachment: (
      id: string,
      file: File,
      signal?: AbortSignal
    ): Promise<MessageAttachment> => {
      const formData = new FormData();
      const fallbackName = file.type?.startsWith("image/")
        ? "screenshot.png"
        : "attachment.log";
      formData.append("file", file, file.name || fallbackName);
      return request<MessageAttachment>(
        `/api/v1/sessions/${encodeURIComponent(id)}/attachments`,
        {
          method: "POST",
          body: formData,
          signal,
        }
      );
    },

    previewAttachment: (
      sessionId: string,
      attachmentId: string,
      params?: { startLine?: number; limit?: number },
      signal?: AbortSignal
    ): Promise<LogPreviewResponse> =>
      request<LogPreviewResponse>(
        `/api/v1/sessions/${encodeURIComponent(sessionId)}/attachments/${encodeURIComponent(attachmentId)}/preview`,
        {
          query: {
            start_line: params?.startLine,
            limit: params?.limit,
          },
          signal,
        }
      ),

    deleteAttachment: (
      id: string,
      attachmentId: string
    ): Promise<{ ok: boolean; id: string }> =>
      request<{ ok: boolean; id: string }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/attachments/${encodeURIComponent(attachmentId)}`,
        {
          method: "DELETE",
        }
      ),

    sendMessage: (
      id: string,
      payload: {
        content: string;
        max_steps?: number;
        attachment_ids?: string[];
      }
    ) =>
      request<PostSessionMessageResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}/messages`,
        {
          method: "POST",
          body: payload,
        }
      ),

    continueRun: (id: string, extra_steps?: number) =>
      request<{ status?: string }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/continue`,
        {
          method: "POST",
          body: extra_steps ? { extra_steps } : {},
        }
      ),

    summarize: (id: string) =>
      request<{ status?: string }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/summarize`,
        {
          method: "POST",
        }
      ),

    abort: (id: string) =>
      request<{ ok?: boolean }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/abort`,
        {
          method: "POST",
        }
      ),

    cancelTask: (id: string, taskId: string) =>
      request<{ ok?: boolean }>(
        `/api/v1/sessions/${encodeURIComponent(id)}/tasks/${encodeURIComponent(taskId)}/cancel`,
        {
          method: "POST",
        }
      ),

    setAutoMode: (
      id: string,
      payload: SetAutoModeRequest
    ) =>
      request<SetAutoModeResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}/auto-mode`,
        {
          method: "POST",
          body: payload,
        }
      ),

    rotateAffinity: (id: string) =>
      request<RotateAffinityResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}/affinity/rotate`,
        {
          method: "POST",
        }
      ),

    compact: (id: string) =>
      request<CompactSessionResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}/compact`,
        {
          method: "POST",
        }
      ),

    fork: (
      id: string,
      payload: ForkSessionRequest,
      signal?: AbortSignal
    ) =>
      request<ForkSessionResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}/fork`,
        {
          method: "POST",
          body: payload,
          signal,
        }
      ),

    diagnostics: (id: string, signal?: AbortSignal) =>
      request<SessionDiagnosticsResponse>(
        `/api/v1/sessions/${encodeURIComponent(id)}/diagnostics`,
        { signal }
      ),
  },

  approvals: {
    list: (sessionId?: string, signal?: AbortSignal) =>
      request<ListApprovalsResponse>("/api/v1/approvals", {
        query: sessionId ? { session_id: sessionId } : undefined,
        signal,
      }),

    submit: (taskId: string, payload: ApprovalDecisionRequest) =>
      request<{ ok?: boolean }>(
        `/api/v1/approvals/${encodeURIComponent(taskId)}`,
        {
          method: "POST",
          body: payload,
        }
      ),

    submitBatch: (decisions: BatchApprovalDecisionItem[]) =>
      request<{ ok?: boolean }>("/api/v1/approvals/batch", {
        method: "POST",
        body: { decisions },
      }),
  },

  externalApprovals: {
    list: (query?: ExternalApprovalListQuery, signal?: AbortSignal) =>
      request<ExternalApprovalListResponse>("/api/v1/external-approvals", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    approve: (id: string, payload?: ApproveExternalApprovalRequest) => {
      const comment = payload?.comment?.trim();
      return request<ExternalApprovalDecisionResponse>(
        `/api/v1/external-approvals/${encodeURIComponent(id)}/approve`,
        {
          method: "POST",
          body: comment ? { comment } : {},
        }
      );
    },

    reject: (id: string, payload?: RejectExternalApprovalRequest) => {
      const reason = payload?.reason?.trim();
      return request<ExternalApprovalDecisionResponse>(
        `/api/v1/external-approvals/${encodeURIComponent(id)}/reject`,
        {
          method: "POST",
          body: reason ? { reason } : {},
        }
      );
    },
  },

  audit: {
    list: (query?: AuditQuery, signal?: AbortSignal) =>
      request<ListAuditResponse>("/api/v1/audit", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<CommandExecutionDTO>(`/api/v1/audit/${encodeURIComponent(id)}`, {
        signal,
      }),
  },

  triages: {
    list: (query?: TriageRunListQuery, signal?: AbortSignal) =>
      request<TriageRunListResponse>("/api/v1/triages", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<TriageRunDetailResponse>(
        `/api/v1/triages/${encodeURIComponent(id)}`,
        { signal }
      ),

    cancel: (id: string) =>
      request<TriageRunDTO>(
        `/api/v1/triages/${encodeURIComponent(id)}/cancel`,
        {
          method: "POST",
          body: {},
        }
      ),

    handoff: (id: string, payload?: TriageHandoffRequest) =>
      request<TriageHandoffResponse>(
        `/api/v1/triages/${encodeURIComponent(id)}/handoff`,
        {
          method: "POST",
          body: payload ?? {},
        }
      ),
  },

  system: {
    getVersion: (signal?: AbortSignal) =>
      request<SystemVersionResponse>("/api/v1/system/version", { signal }),

    rescanAgentReleases: () =>
      request<AgentReleasesSnapshotDTO>(
        "/api/v1/system/agent-releases/rescan",
        {
          method: "POST",
          body: {},
        }
      ),

    syncAgentReleases: (payload?: SyncAgentReleasesRequest) => {
      const trimmedTag = payload?.tag?.trim();
      return request<SyncAgentReleasesResponse>(
        "/api/v1/system/agent-releases/sync",
        {
          method: "POST",
          body: trimmedTag ? { tag: trimmedTag } : {},
        }
      );
    },
  },

  settings: {
    get: (signal?: AbortSignal) =>
      request<SettingsResponse>("/api/v1/settings", { signal }),

    updateCacheWarming: (approval_cache_warming_enabled: boolean) =>
      request<{
        ok?: boolean;
        approval_cache_warming_enabled: boolean;
        updated_at?: string;
      }>("/api/v1/settings", {
        method: "PUT",
        body: { approval_cache_warming_enabled },
      }),

    updateAgentServerUrl: (agent_server_url: string) =>
      request<{
        ok?: boolean;
        agent_server_url: string;
        updated_at?: string;
      }>("/api/v1/settings", {
        method: "PUT",
        body: { agent_server_url },
      }),

    updateConsoleUrl: (console_url: string) =>
      request<{
        ok?: boolean;
        console_url: string;
        updated_at?: string;
      }>("/api/v1/settings", {
        method: "PUT",
        body: { console_url },
      }),

    updateAIMaxSteps: (ai_max_steps: number) =>
      request<{
        ok?: boolean;
        ai_max_steps: number;
        updated_at?: string;
      }>("/api/v1/settings", {
        method: "PUT",
        body: { ai_max_steps },
      }),

    updateNodeOfflineNotifyGraceSeconds: (
      node_offline_notify_grace_seconds: number
    ) =>
      request<{
        ok?: boolean;
        node_offline_notify_grace_seconds: number;
        updated_at?: string;
      }>("/api/v1/settings", {
        method: "PUT",
        body: { node_offline_notify_grace_seconds },
      }),

    updateAutoReview: (auto_review: AutoReviewConfig) =>
      request<{
        ok?: boolean;
        auto_review: AutoReviewConfig;
        updated_at?: string;
      }>("/api/v1/settings", {
        method: "PUT",
        body: { auto_review },
      }),

    updateGlobalContext: (global_context: string) =>
      request<{ ok?: boolean }>("/api/v1/settings/global-context", {
        method: "PUT",
        body: { global_context },
      }),

    updateSecurity: (payload: {
      custom_commands: string[];
      disabled_builtins?: string[];
    }) =>
      request<{ ok?: boolean }>("/api/v1/settings/security", {
        method: "PUT",
        body: payload,
      }),

    getLLMProviderPresets: (signal?: AbortSignal) =>
      request<ProviderCatalogDTO>("/api/v1/settings/llm-providers/presets", {
        signal,
      }),

    fetchLLMProviderModels: (
      payload: FetchModelsRequest,
      signal?: AbortSignal
    ) =>
      request<FetchModelsResponse>("/api/v1/settings/llm-providers/models", {
        method: "POST",
        body: payload,
        signal,
      }),

    startCodexOAuth: (providerId?: string) =>
      request<CodexOAuthStartResponse>(
        "/api/v1/settings/llm-providers/codex/oauth/start",
        {
          method: "POST",
          body: providerId ? { provider_id: providerId } : {},
        }
      ),

    exchangeCodexOAuth: (payload: CodexOAuthExchangeRequest) =>
      request<CodexOAuthExchangeResponse>(
        "/api/v1/settings/llm-providers/codex/oauth/exchange",
        {
          method: "POST",
          body: payload,
        }
      ),

    refreshProviderOAuth: (id: string) =>
      request<CodexOAuthExchangeResponse>(
        `/api/v1/settings/llm-providers/${encodeURIComponent(id)}/oauth/refresh`,
        {
          method: "POST",
        }
      ),

    revokeProviderOAuth: (id: string) =>
      request<CodexOAuthRevokeResponse>(
        `/api/v1/settings/llm-providers/${encodeURIComponent(id)}/oauth`,
        {
          method: "DELETE",
        }
      ),

    listLLMProviders: (signal?: AbortSignal) =>
      request<{ providers: LLMProviderDTO[] }>(
        "/api/v1/settings/llm-providers",
        { signal }
      ),

    createLLMProvider: (payload: CreateLLMProviderRequest) =>
      request<LLMProviderDTO>("/api/v1/settings/llm-providers", {
        method: "POST",
        body: payload,
      }),

    updateLLMProvider: (id: string, payload: UpdateLLMProviderRequest) =>
      request<LLMProviderDTO>(
        `/api/v1/settings/llm-providers/${encodeURIComponent(id)}`,
        {
          method: "PUT",
          body: payload,
        }
      ),

    setDefaultLLMProvider: (id: string) =>
      request<{ ok?: boolean }>(
        `/api/v1/settings/llm-providers/${encodeURIComponent(id)}/default`,
        {
          method: "POST",
        }
      ),

    deleteLLMProvider: (id: string) =>
      request<{ ok?: boolean }>(
        `/api/v1/settings/llm-providers/${encodeURIComponent(id)}`,
        {
          method: "DELETE",
        }
      ),

    testLLMProviderById: (id: string) =>
      request<LLMConnectionTestResult>(
        `/api/v1/settings/llm-providers/${encodeURIComponent(id)}/test`,
        {
          method: "POST",
        }
      ),

    testLLMProvider: (payload: TestLLMConfigPayload) =>
      request<LLMConnectionTestResult>("/api/v1/settings/llm-providers/test", {
        method: "POST",
        body: payload,
      }),

    listServiceTokens: (signal?: AbortSignal) =>
      request<ServiceTokenListResponse>("/api/v1/settings/service-tokens", {
        signal,
      }),

    createServiceToken: (payload: CreateServiceTokenRequest) =>
      request<CreateServiceTokenResponse>("/api/v1/settings/service-tokens", {
        method: "POST",
        body: payload,
      }),

    revokeServiceToken: (id: string) =>
      request<RevokeServiceTokenResponse>(
        `/api/v1/settings/service-tokens/${encodeURIComponent(id)}/revoke`,
        {
          method: "POST",
          body: {},
        }
      ),
  },

  skills: {
    list: (query?: ListSkillsQuery, signal?: AbortSignal) =>
      request<SkillListResponse>("/api/v1/skills", {
        query: query as Record<string, string | number | boolean | undefined>,
        signal,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<SkillDTO>(`/api/v1/skills/${encodeURIComponent(id)}`, {
        signal,
      }),

    create: (payload: CreateSkillRequest) =>
      request<SkillDTO>("/api/v1/skills", {
        method: "POST",
        body: payload,
      }),

    update: (id: string, payload: UpdateSkillRequest) =>
      request<SkillDTO>(`/api/v1/skills/${encodeURIComponent(id)}`, {
        method: "PUT",
        body: payload,
      }),

    setEnabled: (id: string, enabled: boolean) =>
      request<SkillDTO>(`/api/v1/skills/${encodeURIComponent(id)}/enabled`, {
        method: "PATCH",
        body: { enabled },
      }),

    importMarkdown: (payload: ImportSkillRequest) =>
      request<SkillDTO>("/api/v1/skills/import", {
        method: "POST",
        body: payload,
      }),

    resetBuiltin: (id: string) =>
      request<SkillDTO>(
        `/api/v1/skills/${encodeURIComponent(id)}/reset-builtin`,
        {
          method: "POST",
          body: {},
        }
      ),

    delete: (id: string) =>
      request<DeleteSkillResponse>(`/api/v1/skills/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),

    exportMarkdown: async (
      id: string,
      fallbackSlug?: string,
      signal?: AbortSignal
    ): Promise<ExportSkillResult> => {
      const headers: Record<string, string> = {
        Accept: "text/markdown, application/json",
      };
      if (inMemoryAuthToken) {
        headers["Authorization"] = `Bearer ${inMemoryAuthToken}`;
      }

      let response: Response;
      try {
        response = await fetch(
          buildURL(`/api/v1/skills/${encodeURIComponent(id)}/export`),
          {
            method: "GET",
            headers,
            credentials: "include",
            signal,
          }
        );
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          throw err;
        }
        throw new APIError("无法连接到 APIS 服务端，请检查服务是否已启动", 0, {
          code: "network_error",
          details: err,
        });
      }

      if (!response.ok) {
        const ct = response.headers.get("content-type") || "";
        let parsed: Record<string, unknown> | null = null;
        let rawText = "";
        if (ct.includes("application/json")) {
          try {
            parsed = (await response.json()) as Record<string, unknown>;
          } catch {
            parsed = null;
          }
        } else {
          try {
            rawText = await response.text();
          } catch {
            rawText = "";
          }
        }
        const message =
          (typeof parsed?.message === "string" && parsed.message) ||
          (typeof parsed?.error === "string" && parsed.error) ||
          rawText.trim() ||
          `导出失败 (${response.status})`;
        const code =
          typeof parsed?.code === "string"
            ? parsed.code
            : typeof parsed?.error === "string"
              ? parsed.error
              : undefined;

        if (response.status === 401) {
          setAuthToken(null);
          unauthorizedHandler?.();
        }
        throw new APIError(message, response.status, {
          code,
          details: parsed ?? rawText,
        });
      }

      const content = await response.text();
      const disposition = response.headers.get("content-disposition") || "";
      const filenameMatch = disposition.match(/filename="?([^";\r\n]+)"?/i);
      const safeFallback = `${fallbackSlug || id}.md`;
      const filename = filenameMatch?.[1]?.trim() || safeFallback;
      return { filename, content };
    },
  },

  notifications: {
    listChannels: (signal?: AbortSignal) =>
      request<NotificationChannelListResponse>(
        "/api/v1/notifications/channels",
        { signal }
      ),

    createChannel: (payload: CreateNotificationChannelRequest) =>
      request<NotificationChannelDTO>("/api/v1/notifications/channels", {
        method: "POST",
        body: payload,
      }),

    updateChannel: (id: string, payload: UpdateNotificationChannelRequest) =>
      request<NotificationChannelDTO>(
        `/api/v1/notifications/channels/${encodeURIComponent(id)}`,
        {
          method: "PUT",
          body: payload,
        }
      ),

    setChannelEnabled: (id: string, enabled: boolean) =>
      request<NotificationChannelDTO>(
        `/api/v1/notifications/channels/${encodeURIComponent(id)}/enabled`,
        {
          method: "PATCH",
          body: { enabled },
        }
      ),

    deleteChannel: (id: string) =>
      request<DeleteNotificationChannelResponse>(
        `/api/v1/notifications/channels/${encodeURIComponent(id)}`,
        {
          method: "DELETE",
        }
      ),

    testChannel: (id: string) =>
      request<NotificationDeliveryResult>(
        `/api/v1/notifications/channels/${encodeURIComponent(id)}/test`,
        {
          method: "POST",
          body: {},
        }
      ),

    listDeliveries: (
      query?: ListNotificationDeliveriesQuery,
      signal?: AbortSignal
    ) =>
      request<NotificationDeliveryListResponse>(
        "/api/v1/notifications/deliveries",
        {
          query: query as Record<string, string | number | undefined>,
          signal,
        }
      ),
  },

  cronJobs: {
    list: (query?: ListCronJobsQuery, signal?: AbortSignal) =>
      request<CronJobListResponse>("/api/v1/cron-jobs", {
        query: query as Record<string, string | number | boolean | undefined>,
        signal,
      }),

    get: (id: string, signal?: AbortSignal) =>
      request<CronJobDTO>(`/api/v1/cron-jobs/${encodeURIComponent(id)}`, {
        signal,
      }),

    create: (payload: CreateCronJobRequest) =>
      request<CronJobDTO>("/api/v1/cron-jobs", {
        method: "POST",
        body: payload,
      }),

    update: (id: string, payload: UpdateCronJobRequest) =>
      request<CronJobDTO>(`/api/v1/cron-jobs/${encodeURIComponent(id)}`, {
        method: "PUT",
        body: payload,
      }),

    setEnabled: (id: string, enabled: boolean) =>
      request<CronJobDTO>(
        `/api/v1/cron-jobs/${encodeURIComponent(id)}/enabled`,
        {
          method: "PATCH",
          body: { enabled },
        }
      ),

    delete: (id: string) =>
      request<DeleteCronJobResponse>(
        `/api/v1/cron-jobs/${encodeURIComponent(id)}`,
        {
          method: "DELETE",
        }
      ),

    trigger: (id: string) =>
      request<TriggerCronJobResponse>(
        `/api/v1/cron-jobs/${encodeURIComponent(id)}/trigger`,
        {
          method: "POST",
          body: {},
        }
      ),

    listRuns: (
      id: string,
      query?: ListCronJobRunsQuery,
      signal?: AbortSignal
    ) =>
      request<TriageRunListResponse>(
        `/api/v1/cron-jobs/${encodeURIComponent(id)}/runs`,
        {
          query: query as Record<string, string | number | undefined>,
          signal,
        }
      ),
  },

  usage: {
    getSummary: (
      query?: TokenUsageSummaryQuery,
      signal?: AbortSignal
    ): Promise<TokenUsageSummaryResponse> =>
      request<TokenUsageSummaryResponse>("/api/v1/usage/summary", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getDaily: (
      query?: TokenUsageDailyQuery,
      signal?: AbortSignal
    ): Promise<TokenUsageDailyResponse> =>
      request<TokenUsageDailyResponse>("/api/v1/usage/daily", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getBreakdown: (
      query?: TokenUsageBreakdownQuery,
      signal?: AbortSignal
    ): Promise<TokenUsageBreakdownResponse> =>
      request<TokenUsageBreakdownResponse>("/api/v1/usage/breakdown", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getTopSessions: (
      query?: TokenUsageTopSessionsQuery,
      signal?: AbortSignal
    ): Promise<TokenUsageTopSessionsResponse> =>
      request<TokenUsageTopSessionsResponse>("/api/v1/usage/top-sessions", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getToolsSummary: (
      query?: ToolUsageQuery,
      signal?: AbortSignal
    ): Promise<ToolUsageSummaryResponse> =>
      request<ToolUsageSummaryResponse>("/api/v1/usage/tools/summary", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getToolsDaily: (
      query?: ToolUsageQuery,
      signal?: AbortSignal
    ): Promise<ToolUsageDailyResponse> =>
      request<ToolUsageDailyResponse>("/api/v1/usage/tools/daily", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getToolsGuardFunnel: (
      query?: ToolUsageQuery,
      signal?: AbortSignal
    ): Promise<ToolGuardFunnelResponse> =>
      request<ToolGuardFunnelResponse>("/api/v1/usage/tools/guard-funnel", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getToolsTopCommands: (
      query?: ToolUsageTopQuery,
      signal?: AbortSignal
    ): Promise<ToolTopCommandsResponse> =>
      request<ToolTopCommandsResponse>("/api/v1/usage/tools/top-commands", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getToolsTopErrors: (
      query?: ToolUsageTopQuery,
      signal?: AbortSignal
    ): Promise<ToolTopErrorsResponse> =>
      request<ToolTopErrorsResponse>("/api/v1/usage/tools/top-errors", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),

    getToolsTopNodes: (
      query?: ToolUsageTopQuery,
      signal?: AbortSignal
    ): Promise<ToolTopNodesResponse> =>
      request<ToolTopNodesResponse>("/api/v1/usage/tools/top-nodes", {
        query: query as Record<string, string | number | undefined>,
        signal,
      }),
  },

  listTokenUsageEvents: (
    query?: TokenUsageEventsQuery,
    signal?: AbortSignal
  ): Promise<TokenUsageEventsResponse> =>
    request<TokenUsageEventsResponse>("/api/v1/usage/events", {
      query: query as Record<string, string | number | undefined>,
      signal,
    }),
};

export function uploadSessionAttachment(
  sessionId: string,
  file: File,
  signal?: AbortSignal
): Promise<MessageAttachment> {
  return api.sessions.uploadAttachment(sessionId, file, signal);
}

export function deleteSessionAttachment(
  sessionId: string,
  attachmentId: string
): Promise<{ ok: boolean; id: string }> {
  return api.sessions.deleteAttachment(sessionId, attachmentId);
}

export function postSessionMessage(
  sessionId: string,
  content: string,
  opts?: { maxSteps?: number; attachmentIds?: string[] }
): Promise<PostSessionMessageResponse> {
  return api.sessions.sendMessage(sessionId, {
    content,
    ...(opts?.maxSteps !== undefined ? { max_steps: opts.maxSteps } : {}),
    ...(opts?.attachmentIds && opts.attachmentIds.length > 0
      ? { attachment_ids: opts.attachmentIds }
      : {}),
  });
}

const ATTACHMENT_ERROR_CODE_MESSAGES: Record<string, string> = {
  vision_not_supported:
    "当前模型不支持图片输入，请切换视觉模型或在设置中开启视觉能力",
  attachment_too_large:
    "附件体积超出限制（单张图片上限 5 MiB，单个日志文件上限 10 MiB）",
  unsupported_media_type:
    "不支持的文件类型，仅支持静态 PNG/JPEG/WebP 图片或 UTF-8/UTF-16/GB18030 纯文本日志",
  unsupported_attachment_kind: "仅支持预览纯文本日志附件",
  invalid_preview_params: "日志预览参数无效，请检查行号与页大小",
  image_dimensions_exceeded:
    "图片分辨率超出上限（单边最大 8192px，总像素不超过 33MP）",
  too_many_attachments: "单条消息最多附加 4 个附件",
  duplicate_attachment_id: "存在重复的附件，请重新选择",
  session_quota_exceeded:
    "当前会话附件数量已达上限（50 个），请新建会话或清理未发送草稿",
  storage_quota_exceeded:
    "服务端附件存储空间已达配额上限，请清理历史会话后重试",
  attachment_already_bound: "已发送的历史附件不可删除",
  attachment_not_found: "附件不存在或已被清理，请重新上传",
  attachment_file_missing: "附件文件已丢失，请重新上传",
  session_not_found: "当前会话不存在，请刷新后重试",
  invalid_multipart: "附件上传请求格式无效，请重试",
  attachments_unavailable: "服务端暂未启用附件存储",
};

export function formatAttachmentAPIError(
  err: unknown,
  fallback = "附件操作失败，请稍后重试"
): string {
  if (err instanceof APIError) {
    if (err.code && err.code in ATTACHMENT_ERROR_CODE_MESSAGES) {
      return ATTACHMENT_ERROR_CODE_MESSAGES[err.code];
    }
    if (err.status === 413) {
      return ATTACHMENT_ERROR_CODE_MESSAGES.attachment_too_large;
    }
    if (err.message) {
      return err.message;
    }
  }
  if (err instanceof Error && err.message) {
    return err.message;
  }
  return fallback;
}
