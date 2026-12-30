import type {
  AutoModeLevel,
  CommandExecutionDTO,
  ContextBudgetDTO,
  LLMProviderDTO,
  MessageAttachment,
  MessageDTO,
  NodeDTO,
  NodeMetrics,
  NodeStatus,
  PendingApprovalDTO,
  ReviewSource,
  SessionCacheStatsDTO,
  SessionDTO,
  SessionNodeBinding,
  SessionRollupStateDTO,
  SessionTitleSource,
  TriageHandoffContextMeta,
  TriggerType,
} from "@/lib/api";
import type { ReviewingApprovalItem } from "@/pages/workbench/smartAutoModeHelpers";
import type { NodeAvailability, NodeColorToken, RiskLevel } from "@/lib/semantics";
import type { SkillLoadCardModel } from "@/pages/workbench/skillToolCard";
import type { SubagentRunCardModel } from "@/pages/workbench/subagentToolCard";
import type { LogInspectCardModel } from "@/pages/workbench/logInspectToolCard";
import {
  isTerminalToolCardStatus,
  mapExecutionStatus,
  resolveInitialCardDurationMs,
  resolveRunningStartedAtMs,
  type RunningAnchorOptions,
  type ToolCardStatus,
} from "@/pages/workbench/timing";

export { isTerminalToolCardStatus, mapExecutionStatus };
export type { ReviewingApprovalItem, RunningAnchorOptions, ToolCardStatus };

/**
 * Normalized node representation bound to the active troubleshooting session.
 * Smoothly merges both backend flat SessionNodeItem fields and full NodeDTO metadata.
 */
export interface WorkbenchNode {
  nodeId: string;
  name: string;
  status: NodeAvailability;
  rawStatus: NodeStatus;
  connectMode: string;
  viaRelayNodeId?: string | null;
  viaRelayNodeName?: string;
  relayListenAddr?: string;
  internalIp?: string;
  publicIp?: string;
  osInfo?: string;
  tags: string[];
  nodeContext: string;
  metrics: {
    cpuPct?: number;
    memPct?: number;
    diskPct?: number;
    load1m?: number;
  };
  colorToken: NodeColorToken | string;
  addedAt?: string;
}

/**
 * Unified runtime model for a command execution / approval card in the timeline.
 */
export interface ToolCardItem {
  id: string;
  taskId: string;
  toolCallId?: string;
  toolName?:
    | "execute_command"
    | "load_skill"
    | "spawn_readonly_subagent"
    | "inspect_log_attachment"
    | string;
  skillLoad?: SkillLoadCardModel;
  subagentRun?: SubagentRunCardModel;
  logInspectCard?: LogInspectCardModel;
  sessionId: string;
  messageId?: string | null;
  groupKey: string;
  nodeId: string;
  originalCommand: string;
  finalCommand: string;
  reason?: string;
  riskLevel: RiskLevel;
  ruleId?: string;
  riskReason?: string;
  triggerType: TriggerType | "pending";
  rejectReason?: string;
  status: ToolCardStatus;
  exitCode?: number | null;
  outputText: string;
  stderrText?: string;
  truncated: boolean;
  durationMs: number;
  startedAtMs?: number;
  createdAt: string;
  expiresAt?: string;
  timeoutSec?: number;
  /** Whether this card originated from a pending approval waiting on the user. */
  isPendingApproval: boolean;
  /** Smart Auto Mode review & block provenance fields */
  autoApproveBlocked?: boolean;
  autoApproveBlockCode?: string;
  autoApproveBlockReason?: string;
  reviewSource?: ReviewSource | string;
  reviewDecision?: string;
  reviewModel?: string;
  reviewReason?: string;
  reviewLatencyMs?: number;
}

export type DraftAttachmentStatus = "preparing" | "uploading" | "ready" | "error";

export interface DraftAttachment {
  localId: string;
  kind: "image" | "text_log";
  file: File;
  preparedFile?: File;
  previewUrl: string;
  filename: string;
  mimeType: string;
  sizeBytes: number;
  width: number;
  height: number;
  encoding?: string;
  lineCount?: number;
  redactionCount?: number;
  hydrationMode?: "inline_full" | "digest_tool" | string;
  pasteUndoText?: string;
  status: DraftAttachmentStatus;
  error?: string;
  attachment?: MessageAttachment;
}

export interface LogPreviewDrawerState {
  open: boolean;
  sessionId: string | null;
  attachment: MessageAttachment | null;
  highlightStartLine?: number;
  highlightEndLine?: number;
}

export interface TimelineMessageItem {
  kind: "message";
  id: string;
  role: "user" | "assistant" | "system";
  content: string;
  reasoningContent?: string;
  attachments?: MessageAttachment[];
  handoff?: TriageHandoffContextMeta | null;
  toolCallsJson?: string;
  createdAt: string;
  isStreaming?: boolean;
  isError?: boolean;
  errorMessage?: string;
}

export interface TimelineToolGroupItem {
  kind: "tool_group";
  id: string;
  groupKey: string;
  createdAt: string;
  cards: ToolCardItem[];
}

export type TimelineItem = TimelineMessageItem | TimelineToolGroupItem;

export interface StepLimitState {
  reached: boolean;
  stepsUsed: number;
  maxSteps: number;
}

export interface WorkbenchSessionItem {
  id: string;
  title: string;
  titleSource?: SessionTitleSource;
  llmProviderId: string | null;
  autoModeUntil: string | null;
  autoModeLevel: AutoModeLevel;
  affinityEpoch: number;
  affinityKey: string;
  supportsAffinityRouting: boolean;
  promptFrozen: boolean;
  cacheStats: SessionCacheStatsDTO | null;
  contextBudget: ContextBudgetDTO | null;
  rollupState: SessionRollupStateDTO | null;
  forkedFromSessionId?: string;
  forkedFromMessageId?: string;
  forkedFromTitle?: string;
  createdAt: string;
  updatedAt: string;
  pendingApprovalsCount: number;
  nodeCount: number;
}

/**
 * Raw SessionNodeBinding may carry flat backend fields (name, status, connect_mode, via_relay_node_id)
 * in addition to the optional nested `node?: NodeDTO`.
 */
export interface BackendSessionNodeBinding extends SessionNodeBinding {
  name?: string;
  status?: NodeStatus;
  connect_mode?: string;
  via_relay_node_id?: string | null;
}

export function extractMetrics(metrics?: NodeMetrics | null): WorkbenchNode["metrics"] {
  if (!metrics || typeof metrics !== "object") {
    return {};
  }
  const raw = metrics as Record<string, unknown>;
  const toNum = (v: unknown): number | undefined =>
    typeof v === "number" && Number.isFinite(v) ? v : undefined;

  return {
    cpuPct: toNum(raw.cpu_pct) ?? toNum(raw.cpu_percent),
    memPct: toNum(raw.mem_pct) ?? toNum(raw.mem_percent),
    diskPct: toNum(raw.disk_pct) ?? toNum(raw.disk_percent),
    load1m:
      toNum(raw.load_1m) ??
      (Array.isArray(raw.load_avg) ? toNum(raw.load_avg[0]) : undefined),
  };
}

export function executionToToolCard(
  exec: CommandExecutionDTO,
  options?: RunningAnchorOptions
): ToolCardItem {
  const status = mapExecutionStatus(exec);
  return {
    id: exec.id,
    taskId: exec.id,
    toolName: exec.tool_name || "execute_command",
    sessionId: exec.session_id,
    messageId: exec.message_id ?? null,
    groupKey: exec.message_id || `exec-${exec.id}`,
    nodeId: exec.node_id,
    originalCommand: exec.original_command,
    finalCommand: exec.final_command || exec.original_command,
    riskLevel: exec.risk_level,
    triggerType: exec.trigger_type,
    rejectReason: exec.reject_reason,
    status,
    exitCode: exec.exit_code ?? null,
    outputText: exec.output_text || "",
    truncated: Boolean(exec.truncated),
    durationMs: resolveInitialCardDurationMs(exec),
    startedAtMs: resolveRunningStartedAtMs(exec, options),
    createdAt: exec.created_at,
    isPendingApproval: status === "pending",
    reviewSource: exec.review_source,
    reviewDecision: exec.review_decision,
    reviewModel: exec.review_model,
    reviewReason: exec.review_reason,
    reviewLatencyMs: exec.review_latency_ms,
  };
}

export function approvalToToolCard(approval: PendingApprovalDTO): ToolCardItem {
  return {
    id: `approval-${approval.task_id}`,
    taskId: approval.task_id,
    toolCallId: approval.tool_call_id,
    toolName: "execute_command",
    sessionId: approval.session_id,
    messageId: approval.message_id || null,
    groupKey: approval.message_id || `pending-${approval.created_at.slice(0, 19)}`,
    nodeId: approval.node_id,
    originalCommand: approval.command,
    finalCommand: approval.command,
    reason: approval.reason,
    riskLevel: approval.risk_level,
    ruleId: approval.rule_id,
    riskReason: approval.risk_reason,
    triggerType: "pending",
    status: "pending",
    exitCode: null,
    outputText: "",
    truncated: false,
    durationMs: 0,
    createdAt: approval.created_at,
    expiresAt: approval.expires_at,
    timeoutSec: approval.timeout_sec,
    isPendingApproval: true,
    autoApproveBlocked: approval.auto_approve_blocked,
    autoApproveBlockCode: approval.auto_approve_block_code,
    autoApproveBlockReason: approval.auto_approve_block_reason,
    reviewSource: approval.review_source,
    reviewModel: approval.review_model,
    reviewLatencyMs: approval.review_latency_ms,
  };
}

export interface WorkbenchMessageItem extends MessageDTO {
  reasoningContent?: string;
  isError?: boolean;
  errorMessage?: string;
  /** True for client-side optimistic user messages awaiting server persistence confirmation (R-10). */
  isOptimistic?: boolean;
}

export function normalizeWorkbenchMessage(
  msg: MessageDTO & {
    reasoningContent?: string;
    isError?: boolean;
    errorMessage?: string;
  }
): WorkbenchMessageItem {
  const rawReasoning =
    typeof msg.reasoningContent === "string"
      ? msg.reasoningContent
      : typeof msg.reasoning_content === "string"
        ? msg.reasoning_content
        : "";
  const reasoning = rawReasoning.trim() ? rawReasoning : undefined;
  return {
    ...msg,
    reasoning_content: reasoning,
    reasoningContent: reasoning,
  };
}

export type SessionSummaryDTO = SessionDTO;
export type ProviderOptionDTO = LLMProviderDTO;
export type RawMessageDTO = MessageDTO;
export type RawNodeDTO = NodeDTO;

export type SessionTimePreset = "all" | "today" | "7d" | "30d" | "custom";

export interface SessionListFilterState {
  q: string;
  nodeId: string;
  timePreset: SessionTimePreset;
  customFrom: string;
  customTo: string;
  onlyPendingApprovals: boolean;
}

export type DeepLinkTarget =
  | {
      kind: "message";
      sessionId: string;
      messageId: string;
      nonce: number;
    }
  | {
      kind: "execution";
      sessionId: string;
      executionId: string;
      expandOutput?: boolean;
      nonce: number;
    };

export interface ForceExpandTaskSignal {
  taskId: string;
  expandOutput: boolean;
  nonce: number;
}
