/**
 * Pure SSOT derivation, preview truncation, selection fallback, countdown
 * formatting, and local state-machine helpers for the Workbench Approval Dock.
 *
 * Intentionally free of React / DOM / Vite `@/` runtime imports so Node's
 * native test runner (`node --test`) can execute unit tests directly.
 */

export type ApprovalRiskLevel = "L1" | "L2" | "L3" | "unknown";

export const PREVIEW_MAX_LINES = 4;
export const PREVIEW_MAX_LINE_LENGTH = 120;
export const PREVIEW_SUSPICIOUS_WHITESPACE_RUN = 12;
export const APPROVAL_COUNTDOWN_URGENT_THRESHOLD_MS = 60_000;
export const REJECT_REASON_MAX_LENGTH = 200;
export const COMMAND_DIFF_SIMPLE_MODE_LINE_LIMIT = 200;
export const BATCH_CONCURRENCY = 3;

export const REJECT_REASON_QUICK_TAGS = [
  "请改为只读命令排查",
  "变更范围过大，请拆分",
  "暂不重启服务",
  "目标节点有误",
] as const;

export type ApprovalDockViewMode = "single" | "batch";

export interface ApprovalBatchGroup {
  groupKey: string;
  isCrossNodeAggregate: boolean;
  riskLevel: ApprovalRiskLevel;
  command: string;
  items: PendingApprovalItem[];
  batchApprovable: boolean;
}

export type BatchEligibilityBlockedReason =
  | "l3_requires_individual_confirm"
  | "truncated_requires_expand"
  | "session_mismatch"
  | "submitting";

export interface BatchEligibilityResult {
  eligible: boolean;
  reason?: BatchEligibilityBlockedReason;
}

export interface LineDiffHunk {
  type: "context" | "removed" | "added" | "omitted";
  text: string;
  omittedCount?: number;
}

export interface CommandDiffResult {
  hasChanges: boolean;
  addedCount: number;
  removedCount: number;
  fallbackSimpleMode: boolean;
  hunks: LineDiffHunk[];
}

export interface BatchSubmitProgress {
  action: "approve" | "reject";
  total: number;
  completed: number;
  succeededIds: string[];
  failedById: Record<string, string>;
}

export interface BatchSummaryBanner {
  tone: "info" | "warning" | "error";
  message: string;
}

export type CommandTruncationReason =
  | "lines"
  | "long_line"
  | "both"
  | "control_chars";

const SUSPICIOUS_HORIZONTAL_WHITESPACE_RE = new RegExp(
  `[ \\t\\u00A0\\u1680\\u2000-\\u200B\\u202F\\u205F\\u3000]{${PREVIEW_SUSPICIOUS_WHITESPACE_RUN},}`
);

/**
 * H-04 + L-09: Matches Unicode bidirectional control characters
 * (U+202A–U+202E, U+2066–U+2069, U+200E, U+200F), invisible formatting chars
 * (U+200B–U+200D, U+2060, U+FEFF), and bare CR (\r not followed by \n).
 */
const SUSPICIOUS_CONTROL_CHAR_RE =
  /[\u202A-\u202E\u2066-\u2069\u200E\u200F\u200B-\u200D\u2060\uFEFF]|\r(?!\n)/;
const SANITIZE_CONTROL_CHAR_RE =
  /[\u202A-\u202E\u2066-\u2069\u200E\u200F\u200B-\u200D\u2060\uFEFF]|\r(?!\n)/g;

/**
 * Escapes Unicode bidirectional/invisible control characters and bare CR (\r)
 * into explicit visible escape markers (e.g. `\u202E`, `\r`) for safe terminal
 * rendering while keeping the raw command untouched for backend execution.
 */
export function sanitizeCommandForDisplay(cmd: string): string {
  if (typeof cmd !== "string" || cmd.length === 0) {
    return "";
  }
  return cmd.replace(SANITIZE_CONTROL_CHAR_RE, (ch) => {
    if (ch === "\r") {
      return "\\r";
    }
    const hex = ch.codePointAt(0)?.toString(16).toUpperCase().padStart(4, "0");
    return `\\u${hex ?? "FFFD"}`;
  });
}

export interface PendingApprovalItem {
  /** 审批/执行唯一标识（与后端审批 API 路径参数一致） */
  approvalId: string;
  /** 对应模型 tool_call_id（供 reviewing 双键查找） */
  toolCallId?: string;
  /** 所属会话 ID（用于强校验，防跨会话错批） */
  sessionId: string;
  /** 对话流内对应消息/工具组的 DOM 定位锚点 ID */
  anchorMessageId: string;
  /** 目标节点名称或标识 */
  nodeName: string;
  nodeId?: string;
  /** 继承多节点色标与可用性状态（用于节点胶囊渲染） */
  nodeColorToken?: string;
  nodeStatus?: string;
  /** 原始待执行完整命令（严禁提前截断） */
  command: string;
  /** 风险等级与命中的安全规则摘要 */
  riskLevel: ApprovalRiskLevel;
  matchedRules: string[];
  /** 审批原因/LLM 意图说明（可选） */
  reasonSummary?: string;
  /** 创建时间戳（ms，用于稳定升序排列） */
  createdAtMs: number;
  /** 过期时间戳（ms，可选；若无则不显示倒计时） */
  expiresAtMs?: number;
  /** 是否允许用户在审批前修改命令（对齐后端既有能力） */
  editable: boolean;
  /** Smart Auto Mode 未自动放行 / AI 审查降级与拦截溯源 */
  autoApproveBlocked?: boolean;
  autoApproveBlockCode?: string;
  autoApproveBlockReason?: string;
  reviewSource?: string;
  reviewModel?: string;
  reviewLatencyMs?: number;
}

export interface CommandPreviewMeta {
  /** 原始完整命令 */
  fullCommand: string;
  /** 总行数 */
  totalLines: number;
  /** 单行最大字符长度 */
  maxLineLength: number;
  /** 是否存在异常连续水平空白填充（>= 12 连续空格/制表符等） */
  hasSuspiciousWhitespacePadding: boolean;
  /** H-04/L-09: 是否存在双向控制符、不可见格式符或裸 CR (\r) */
  hasSuspiciousControlChars: boolean;
  /** 默认折叠预览是否隐藏或可能横向裁切了部分内容 */
  isTruncated: boolean;
  /** 截断/警示原因：超过行数、超长/空白填充单行、或两者兼有；未截断时为 null */
  truncationReason: CommandTruncationReason | null;
  /** 折叠态下未显示的行数 */
  hiddenLineCount: number;
  /** 默认预览文本（仅当 !expanded 时展示） */
  previewText: string;
}

export interface ApprovalCountdownDisplay {
  label: string;
  isUrgent: boolean;
  isExpired: boolean;
}

export interface NodeLookupEntry {
  name?: string;
  colorToken?: string;
  status?: string;
}

/**
 * Structural input record accepted by `selectPendingSessionApprovals`.
 * Supports both workbench `ToolCardItem` entities (`status: "pending"`,
 * `taskId`, `finalCommand`, `ruleId`, `riskReason`, `createdAt`) and
 * normalized pending-approval DTO records (`status: "pending_approval"`,
 * `approvalId`, `command`, `matchedRules`, `createdAtMs`, `expiresAtMs`).
 */
export interface RawApprovalSourceRecord {
  approvalId?: string;
  taskId?: string;
  task_id?: string;
  toolCallId?: string;
  tool_call_id?: string;
  id?: string;
  sessionId?: string;
  session_id?: string;
  status?: string;
  toolName?: string;
  skillLoad?: unknown;
  subagentRun?: unknown;
  anchorMessageId?: string | null;
  messageId?: string | null;
  message_id?: string | null;
  nodeId?: string;
  node_id?: string;
  nodeName?: string;
  node_name?: string;
  nodeColorToken?: string;
  nodeStatus?: string;
  command?: string;
  finalCommand?: string;
  originalCommand?: string;
  riskLevel?: string;
  risk_level?: string;
  matchedRules?: ReadonlyArray<string>;
  ruleId?: string;
  rule_id?: string;
  riskReason?: string;
  risk_reason?: string;
  reasonSummary?: string;
  reason?: string;
  createdAtMs?: number;
  createdAt?: string;
  created_at?: string;
  expiresAtMs?: number;
  expiresAt?: string | null;
  expires_at?: string | null;
  editable?: boolean;
  autoApproveBlocked?: boolean;
  auto_approve_blocked?: boolean;
  autoApproveBlockCode?: string;
  auto_approve_block_code?: string;
  autoApproveBlockReason?: string;
  auto_approve_block_reason?: string;
  reviewSource?: string;
  review_source?: string;
  reviewModel?: string;
  review_model?: string;
  reviewLatencyMs?: number;
  review_latency_ms?: number;
}

export interface SelectPendingApprovalsOptions {
  nodeById?: Record<string, NodeLookupEntry | undefined>;
}

function normalizeRiskLevel(raw?: string): ApprovalRiskLevel {
  const upper = (raw ?? "").trim().toUpperCase();
  if (upper === "L1" || upper === "L2" || upper === "L3") {
    return upper;
  }
  return "unknown";
}

function isPendingApprovalStatus(raw?: string): boolean {
  const s = (raw ?? "").trim().toLowerCase();
  return (
    s === "pending_approval" ||
    s === "pending" ||
    s === "awaiting_approval" ||
    s === "waiting_approval"
  );
}

function parseTimestampMs(
  numericMs: number | undefined,
  isoString: string | null | undefined
): number | undefined {
  if (typeof numericMs === "number" && Number.isFinite(numericMs)) {
    return numericMs;
  }
  if (typeof isoString === "string" && isoString.trim() !== "") {
    const parsed = Date.parse(isoString);
    if (Number.isFinite(parsed)) {
      return parsed;
    }
  }
  return undefined;
}

function buildMatchedRules(raw: RawApprovalSourceRecord): string[] {
  if (Array.isArray(raw.matchedRules) && raw.matchedRules.length > 0) {
    return Array.from(
      new Set(
        raw.matchedRules
          .map((r) => (typeof r === "string" ? r.trim() : ""))
          .filter(Boolean)
      )
    );
  }
  const rules: string[] = [];
  const riskReason = (raw.riskReason ?? raw.risk_reason ?? "").trim();
  const ruleId = (raw.ruleId ?? raw.rule_id ?? "").trim();
  if (riskReason) {
    rules.push(riskReason);
  }
  if (ruleId && ruleId !== riskReason) {
    rules.push(ruleId);
  }
  return rules;
}

/**
 * Derives the active session's pending approval queue directly from normalized
 * SSOT records (e.g. `toolCards` in `useWorkbenchController`):
 * 1. Strictly enforces `item.sessionId === activeSessionId` (SEC-02) and
 *    pending approval status (excluding skill/subagent cards).
 * 2. Deduplicates by `approvalId`.
 * 3. Deterministically sorts by `createdAtMs` ascending, breaking ties by
 *    `approvalId` lexicographical order.
 */
export function selectPendingSessionApprovals(
  activeSessionId: string | null,
  rawItems: ReadonlyArray<RawApprovalSourceRecord>,
  options?: SelectPendingApprovalsOptions
): PendingApprovalItem[] {
  const targetSessionId = (activeSessionId ?? "").trim();
  if (!targetSessionId || !Array.isArray(rawItems) || rawItems.length === 0) {
    return [];
  }

  const nodeById = options?.nodeById;
  const deduped = new Map<string, PendingApprovalItem>();

  for (const raw of rawItems) {
    if (!raw || typeof raw !== "object") continue;

    // Exclude non-command tool cards (Ops Skills & Read-Only Subagent runs).
    if (
      raw.skillLoad ||
      raw.subagentRun ||
      raw.toolName === "load_skill" ||
      raw.toolName === "spawn_readonly_subagent"
    ) {
      continue;
    }

    const sessionId = (raw.sessionId ?? raw.session_id ?? "").trim();
    if (!sessionId || sessionId !== targetSessionId) {
      continue;
    }

    if (!isPendingApprovalStatus(raw.status)) {
      continue;
    }

    const approvalId = (
      raw.approvalId ??
      raw.taskId ??
      raw.task_id ??
      raw.id ??
      ""
    ).trim();
    if (!approvalId || deduped.has(approvalId)) {
      continue;
    }

    const nodeId = (raw.nodeId ?? raw.node_id ?? "").trim() || undefined;
    const lookupNode = nodeId ? nodeById?.[nodeId] : undefined;
    const nodeName =
      (raw.nodeName ?? raw.node_name ?? "").trim() ||
      (lookupNode?.name ?? "").trim() ||
      nodeId ||
      "unknown";

    const command =
      typeof raw.command === "string"
        ? raw.command
        : typeof raw.finalCommand === "string" && raw.finalCommand.length > 0
          ? raw.finalCommand
          : typeof raw.originalCommand === "string"
            ? raw.originalCommand
            : "";

    const anchorMessageId =
      (
        raw.anchorMessageId ??
        raw.messageId ??
        raw.message_id ??
        ""
      ).trim() || approvalId;

    const createdAtMs =
      parseTimestampMs(raw.createdAtMs, raw.createdAt ?? raw.created_at) ?? 0;
    const expiresAtMs = parseTimestampMs(
      raw.expiresAtMs,
      raw.expiresAt ?? raw.expires_at
    );

    const reasonSummary =
      (raw.reasonSummary ?? raw.reason ?? "").trim() || undefined;
    const toolCallId =
      (raw.toolCallId ?? raw.tool_call_id ?? "").trim() || undefined;
    const autoApproveBlocked =
      raw.autoApproveBlocked ?? raw.auto_approve_blocked;
    const autoApproveBlockCode =
      (raw.autoApproveBlockCode ?? raw.auto_approve_block_code ?? "").trim() ||
      undefined;
    const autoApproveBlockReason =
      (
        raw.autoApproveBlockReason ??
        raw.auto_approve_block_reason ??
        ""
      ).trim() || undefined;
    const reviewSource =
      (raw.reviewSource ?? raw.review_source ?? "").trim() || undefined;
    const reviewModel =
      (raw.reviewModel ?? raw.review_model ?? "").trim() || undefined;
    const rawLatency = raw.reviewLatencyMs ?? raw.review_latency_ms;
    const reviewLatencyMs =
      typeof rawLatency === "number" && Number.isFinite(rawLatency)
        ? rawLatency
        : undefined;

    deduped.set(approvalId, {
      approvalId,
      toolCallId,
      sessionId,
      anchorMessageId,
      nodeName,
      nodeId,
      nodeColorToken: raw.nodeColorToken ?? lookupNode?.colorToken,
      nodeStatus: raw.nodeStatus ?? lookupNode?.status,
      command,
      riskLevel: normalizeRiskLevel(raw.riskLevel ?? raw.risk_level),
      matchedRules: buildMatchedRules(raw),
      reasonSummary,
      createdAtMs,
      expiresAtMs,
      editable: raw.editable !== undefined ? Boolean(raw.editable) : true,
      autoApproveBlocked,
      autoApproveBlockCode,
      autoApproveBlockReason,
      reviewSource,
      reviewModel,
      reviewLatencyMs,
    });
  }

  return Array.from(deduped.values()).sort((a, b) => {
    if (a.createdAtMs !== b.createdAtMs) {
      return a.createdAtMs - b.createdAtMs;
    }
    if (a.approvalId < b.approvalId) return -1;
    if (a.approvalId > b.approvalId) return 1;
    return 0;
  });
}

/**
 * Computes default preview truncation metadata for a raw shell command.
 * Preserves `fullCommand` verbatim and detects:
 * 1. Multi-line overflow (`totalLines > maxPreviewLines`)
 * 2. Single-line horizontal overflow (`maxLineLength > maxLineLengthThreshold`)
 * 3. Suspicious horizontal whitespace padding (`>= 12` consecutive spaces/tabs)
 * so UI guards can block blind approval of hidden tails (SEC-01).
 */
export function buildCommandPreviewMeta(
  command: string,
  maxPreviewLines: number = PREVIEW_MAX_LINES,
  maxLineLengthThreshold: number = PREVIEW_MAX_LINE_LENGTH
): CommandPreviewMeta {
  const safeCommand = typeof command === "string" ? command : "";
  const safeMaxLines = Math.max(1, Math.floor(maxPreviewLines));
  const safeMaxLineLen = Math.max(1, Math.floor(maxLineLengthThreshold));

  if (safeCommand.length === 0) {
    return {
      fullCommand: "",
      totalLines: 0,
      maxLineLength: 0,
      hasSuspiciousWhitespacePadding: false,
      hasSuspiciousControlChars: false,
      isTruncated: false,
      truncationReason: null,
      hiddenLineCount: 0,
      previewText: "",
    };
  }

  const hasSuspiciousControlChars = SUSPICIOUS_CONTROL_CHAR_RE.test(safeCommand);
  // L-09: Only CRLF and LF are shell line breaks; bare CR (\r) stays on the same
  // line and is flagged via hasSuspiciousControlChars + escaped in display layer.
  const normalized = safeCommand.replace(/\r\n/g, "\n");
  const lines = normalized.split("\n");
  // Drop only a single trailing empty element produced by a terminating newline
  // while preserving leading blank lines and extra trailing blank lines so
  // whitespace-padded destructive payloads cannot slip below the fold unnoticed.
  if (lines.length > 1 && lines[lines.length - 1] === "") {
    lines.pop();
  }

  const totalLines = lines.length;
  let maxLineLength = 0;
  let hasSuspiciousWhitespacePadding = false;
  for (const line of lines) {
    if (line.length > maxLineLength) {
      maxLineLength = line.length;
    }
    if (
      !hasSuspiciousWhitespacePadding &&
      SUSPICIOUS_HORIZONTAL_WHITESPACE_RE.test(line)
    ) {
      hasSuspiciousWhitespacePadding = true;
    }
  }

  const exceedsLines = totalLines > safeMaxLines;
  const hasLongOrPaddedLine =
    maxLineLength > safeMaxLineLen || hasSuspiciousWhitespacePadding;
  const isTruncated =
    exceedsLines || hasLongOrPaddedLine || hasSuspiciousControlChars;
  const truncationReason: CommandTruncationReason | null =
    exceedsLines && hasLongOrPaddedLine
      ? "both"
      : exceedsLines
        ? "lines"
        : hasLongOrPaddedLine
          ? "long_line"
          : hasSuspiciousControlChars
            ? "control_chars"
            : null;
  const hiddenLineCount = exceedsLines ? totalLines - safeMaxLines : 0;

  return {
    fullCommand: safeCommand,
    totalLines,
    maxLineLength,
    hasSuspiciousWhitespacePadding,
    hasSuspiciousControlChars,
    isTruncated,
    truncationReason,
    hiddenLineCount,
    previewText: exceedsLines ? lines.slice(0, safeMaxLines).join("\n") : safeCommand,
  };
}

/**
 * Resolves the active approvalId when queue membership changes:
 * - Keeps `currentSelectedId` if it still exists in `items`.
 * - If removed, prefers the item now occupying its former index (next item),
 *   or falls back to the new tail if the removed item was at the end.
 * - Falls back to `items[0].approvalId` if previous ordering is unavailable.
 * - Returns `null` when `items` is empty.
 */
export function resolveActiveApprovalId(
  items: ReadonlyArray<Pick<PendingApprovalItem, "approvalId">>,
  currentSelectedId: string | null,
  previousOrderedIds?: ReadonlyArray<string>
): string | null {
  if (!items || items.length === 0) {
    return null;
  }

  if (
    currentSelectedId &&
    items.some((item) => item.approvalId === currentSelectedId)
  ) {
    return currentSelectedId;
  }

  if (currentSelectedId && previousOrderedIds && previousOrderedIds.length > 0) {
    const prevIdx = previousOrderedIds.indexOf(currentSelectedId);
    if (prevIdx >= 0) {
      const clampedIdx = Math.min(prevIdx, items.length - 1);
      return items[clampedIdx].approvalId;
    }
  }

  return items[0].approvalId;
}

/**
 * Formats an optional approval expiry timestamp into a server-clock-calibrated
 * countdown badge descriptor (`MM:SS` or `HH:MM:SS`).
 * Returns `null` when `expiresAtMs` is absent or invalid.
 */
export function formatApprovalCountdown(
  expiresAtMs: number | undefined,
  nowMs: number,
  serverOffsetMs: number = 0
): ApprovalCountdownDisplay | null {
  if (typeof expiresAtMs !== "number" || !Number.isFinite(expiresAtMs)) {
    return null;
  }
  const safeNow = Number.isFinite(nowMs) ? nowMs : Date.now();
  const safeOffset = Number.isFinite(serverOffsetMs) ? serverOffsetMs : 0;
  const effectiveNowMs = safeNow + safeOffset;
  const remainingMs = expiresAtMs - effectiveNowMs;

  if (remainingMs <= 0) {
    return {
      label: "已过期",
      isUrgent: true,
      isExpired: true,
    };
  }

  const totalSec = Math.ceil(remainingMs / 1000);
  const hours = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;

  const pad2 = (n: number) => String(n).padStart(2, "0");
  const label =
    hours > 0
      ? `${pad2(hours)}:${pad2(mins)}:${pad2(secs)}`
      : `${pad2(mins)}:${pad2(secs)}`;

  return {
    label,
    isUrgent: remainingMs < APPROVAL_COUNTDOWN_URGENT_THRESHOLD_MS,
    isExpired: false,
  };
}

/**
 * Finds the earliest (smallest) valid `expiresAtMs` across a pending queue,
 * used by the collapsed capsule summary strip.
 */
export function findEarliestExpiresAtMs(
  items: ReadonlyArray<Pick<PendingApprovalItem, "expiresAtMs">>
): number | undefined {
  let earliest: number | undefined;
  for (const item of items) {
    if (typeof item.expiresAtMs === "number" && Number.isFinite(item.expiresAtMs)) {
      if (earliest === undefined || item.expiresAtMs < earliest) {
        earliest = item.expiresAtMs;
      }
    }
  }
  return earliest;
}

// ============================================================================
// Pure Local UI State Machine & Security Invariants for ApprovalDock
// ============================================================================

export interface ExternalFocusRequest {
  approvalId: string;
  nonce: number;
}

export interface ApprovalDockLocalState {
  sessionId: string;
  selectedApprovalId: string | null;
  isCollapsed: boolean;
  editingApprovalId: string | null;
  draftByApprovalId: Record<string, string>;
  expandedCommandIds: Record<string, boolean>;
  errorByApprovalId: Record<string, string>;
  l3ConfirmedIds: Record<string, boolean>;
  knownApprovalIds: string[];
  lastFocusNonce: number | null;
  /** Phase 2A: user-locked view mode preference (reset on empty queue or session switch) */
  userPreferredViewMode: ApprovalDockViewMode | null;
  /** Phase 2A: view mode to return to after cancelling/completing edit initiated from batch view */
  returnViewModeAfterEdit: ApprovalDockViewMode | null;
  /** Phase 2A: explicitly checked approvalIds in batch view (never auto-populated on SSE arrival) */
  batchSelectedIds: string[];
  /** Phase 2A: optional reject reason drawer state */
  rejectReasonOpen: boolean;
  rejectReasonDraft: string;
  rejectReasonError: string | null;
  /** Phase 2A: per-item collapsed toggle for edit command line diff panel */
  diffCollapsedByApprovalId: Record<string, boolean>;
  /** Phase 2A: top summary banner for partial batch failures or status */
  batchSummaryBanner: BatchSummaryBanner | null;
}

export function createInitialApprovalDockState(
  activeSessionId: string,
  items: ReadonlyArray<PendingApprovalItem>
): ApprovalDockLocalState {
  const orderedIds = items.map((i) => i.approvalId);
  return {
    sessionId: activeSessionId,
    selectedApprovalId: orderedIds[0] ?? null,
    isCollapsed: false,
    editingApprovalId: null,
    draftByApprovalId: {},
    expandedCommandIds: {},
    errorByApprovalId: {},
    l3ConfirmedIds: {},
    knownApprovalIds: orderedIds,
    lastFocusNonce: null,
    userPreferredViewMode: null,
    returnViewModeAfterEdit: null,
    batchSelectedIds: [],
    rejectReasonOpen: false,
    rejectReasonDraft: "",
    rejectReasonError: null,
    diffCollapsedByApprovalId: {},
    batchSummaryBanner: null,
  };
}

/**
 * Resolves the effective dock view mode (`single` vs `batch`) per Phase 2A §3.1:
 * - Active inline editing always renders in `single` view.
 * - Fewer than 2 queued items always renders in `single` view.
 * - Explicit user preference is preserved until queue clears or session switches.
 * - Auto default enters `batch` when >= 2 L2 approvals exist; otherwise `single`.
 */
export function resolveEffectiveViewMode(
  items: ReadonlyArray<PendingApprovalItem>,
  userPreferredViewMode: ApprovalDockViewMode | null,
  editingApprovalId: string | null = null
): ApprovalDockViewMode {
  if (editingApprovalId) {
    return "single";
  }
  if (items.length < 2) {
    return "single";
  }
  if (userPreferredViewMode !== null) {
    return userPreferredViewMode;
  }
  let l2Count = 0;
  for (const item of items) {
    if (item.riskLevel === "L2") {
      l2Count += 1;
      if (l2Count >= 2) return "batch";
    }
  }
  return "single";
}

function pruneMapToIds<T>(
  map: Record<string, T>,
  activeIdSet: ReadonlySet<string>
): Record<string, T> {
  let changed = false;
  const next: Record<string, T> = {};
  for (const [k, v] of Object.entries(map)) {
    if (activeIdSet.has(k)) {
      next[k] = v;
    } else {
      changed = true;
    }
  }
  return changed ? next : map;
}

export interface ReconcileDockResult {
  nextState: ApprovalDockLocalState;
  /** Non-null when an approval currently being edited vanished from SSOT (excluding self-submitted IDs). */
  concurrentEditedRemovedId: string | null;
  /** Non-null when the currently active (edited or selected) approval vanished from SSOT (excluding self-submitted IDs). */
  concurrentRemovedId: string | null;
}

/**
 * Checks whether an `approvalId` is currently being submitted by this tab or
 * was just successfully resolved by this tab, so SSE/state reconciliation never
 * misclassifies a self-submitted approval as an external concurrent resolution.
 */
export function isSelfHandledApprovalId(
  approvalId: string | null | undefined,
  sources: {
    inFlightIds?: ReadonlySet<string>;
    submittingIds?: ReadonlySet<string>;
    selfResolvedIds?: ReadonlySet<string>;
  }
): boolean {
  if (!approvalId) return false;
  return Boolean(
    sources.inFlightIds?.has(approvalId) ||
      sources.submittingIds?.has(approvalId) ||
      sources.selfResolvedIds?.has(approvalId)
  );
}

/**
 * Updates the inline edit draft for an `approvalId`, clears any stale inline
 * error, and resets its per-ID L3 risk confirmation to `false` whenever the
 * command text changes so operators must re-confirm the modified payload.
 */
export function applyApprovalDraftChange(
  prev: ApprovalDockLocalState,
  approvalId: string,
  nextDraft: string
): ApprovalDockLocalState {
  const nextErrors = { ...prev.errorByApprovalId };
  delete nextErrors[approvalId];

  const prevDraft = prev.draftByApprovalId[approvalId];
  const draftChanged = prevDraft !== nextDraft;

  let nextL3ConfirmedIds = prev.l3ConfirmedIds;
  if (draftChanged && prev.l3ConfirmedIds[approvalId]) {
    nextL3ConfirmedIds = {
      ...prev.l3ConfirmedIds,
      [approvalId]: false,
    };
  }

  // M-07: Reset expanded review flag whenever the edited command draft changes
  // so truncated or control-char-bearing drafts require explicit re-review.
  let nextExpandedCommandIds = prev.expandedCommandIds;
  if (draftChanged && prev.expandedCommandIds[approvalId]) {
    nextExpandedCommandIds = {
      ...prev.expandedCommandIds,
      [approvalId]: false,
    };
  }

  return {
    ...prev,
    draftByApprovalId: {
      ...prev.draftByApprovalId,
      [approvalId]: nextDraft,
    },
    errorByApprovalId: nextErrors,
    l3ConfirmedIds: nextL3ConfirmedIds,
    expandedCommandIds: nextExpandedCommandIds,
  };
}

/**
 * Pure reconciliation transition applied whenever `activeSessionId`, `items`,
 * or `externalFocusRequest` updates:
 * - Resets all local UI state on `activeSessionId` switch (SEC-02).
 * - Auto-expands a collapsed capsule when a brand-new `approvalId` arrives.
 * - Detects concurrent removal of an actively edited/selected item, exits edit
 *   mode, clears its draft/error/L3 confirmation, and signals the caller to
 *   show a sync toast unless suppressed as self-submitted.
 * - Smoothly resolves the next active item via `resolveActiveApprovalId`.
 */
export function reconcileApprovalDockState(
  prev: ApprovalDockLocalState,
  input: {
    activeSessionId: string;
    items: ReadonlyArray<PendingApprovalItem>;
    externalFocusRequest?: ExternalFocusRequest | null;
    suppressedConcurrentIds?: ReadonlySet<string>;
    submittingIds?: ReadonlySet<string>;
  }
): ReconcileDockResult {
  const {
    activeSessionId,
    items,
    externalFocusRequest,
    suppressedConcurrentIds,
    submittingIds,
  } = input;
  const currentOrderedIds = items.map((i) => i.approvalId);
  const currentIdSet = new Set(currentOrderedIds);

  // Rule 3: Complete local state reset when activeSessionId changes (SEC-02).
  if (prev.sessionId !== activeSessionId) {
    let base = createInitialApprovalDockState(activeSessionId, items);
    if (
      externalFocusRequest &&
      currentIdSet.has(externalFocusRequest.approvalId)
    ) {
      base = {
        ...base,
        selectedApprovalId: externalFocusRequest.approvalId,
        isCollapsed: false,
        lastFocusNonce: externalFocusRequest.nonce,
        userPreferredViewMode: items.length >= 2 ? "single" : null,
      };
    }
    return {
      nextState: base,
      concurrentEditedRemovedId: null,
      concurrentRemovedId: null,
    };
  }

  const prevKnownSet = new Set(prev.knownApprovalIds);
  const hasNewArrival = currentOrderedIds.some((id) => !prevKnownSet.has(id));

  // Rule 2: Concurrent edit/selection self-healing if active item vanished from SSOT.
  const rawEditedRemovedId =
    prev.editingApprovalId && !currentIdSet.has(prev.editingApprovalId)
      ? prev.editingApprovalId
      : null;
  const rawSelectedRemovedId =
    prev.selectedApprovalId && !currentIdSet.has(prev.selectedApprovalId)
      ? prev.selectedApprovalId
      : null;
  const rawActiveRemovedId = rawEditedRemovedId ?? rawSelectedRemovedId;

  const concurrentEditedRemovedId =
    rawEditedRemovedId && !suppressedConcurrentIds?.has(rawEditedRemovedId)
      ? rawEditedRemovedId
      : null;
  const concurrentRemovedId =
    rawActiveRemovedId && !suppressedConcurrentIds?.has(rawActiveRemovedId)
      ? rawActiveRemovedId
      : null;

  const editingApprovalId = rawEditedRemovedId ? null : prev.editingApprovalId;
  let returnViewModeAfterEdit = rawEditedRemovedId
    ? null
    : prev.returnViewModeAfterEdit;

  const draftByApprovalId = pruneMapToIds(prev.draftByApprovalId, currentIdSet);
  const expandedCommandIds = pruneMapToIds(
    prev.expandedCommandIds,
    currentIdSet
  );
  const errorByApprovalId = pruneMapToIds(prev.errorByApprovalId, currentIdSet);
  const l3ConfirmedIds = pruneMapToIds(prev.l3ConfirmedIds, currentIdSet);
  const diffCollapsedByApprovalId = pruneMapToIds(
    prev.diffCollapsedByApprovalId,
    currentIdSet
  );

  // Reconcile batch selection (SEC-07: never auto-select new arrivals; prune invalid/ineligible items).
  const reconciledBatchSet = reconcileBatchSelection(
    new Set(prev.batchSelectedIds),
    items,
    activeSessionId,
    expandedCommandIds,
    submittingIds ?? new Set<string>()
  );
  const nextBatchSelectedIds =
    prev.batchSelectedIds.length === reconciledBatchSet.size &&
    prev.batchSelectedIds.every((id) => reconciledBatchSet.has(id))
      ? prev.batchSelectedIds
      : Array.from(reconciledBatchSet);

  let selectedApprovalId = resolveActiveApprovalId(
    items,
    prev.selectedApprovalId,
    prev.knownApprovalIds
  );

  // Rule 1: Auto-expand collapsed capsule when a new approvalId arrives.
  let isCollapsed = hasNewArrival ? false : prev.isCollapsed;
  let lastFocusNonce = prev.lastFocusNonce;
  let userPreferredViewMode = prev.userPreferredViewMode;
  let rejectReasonOpen = prev.rejectReasonOpen;
  let rejectReasonDraft = prev.rejectReasonDraft;
  let rejectReasonError = prev.rejectReasonError;
  let batchSummaryBanner = prev.batchSummaryBanner;

  // Rule 4: External focus request from InlineApprovalAnchor.
  if (
    externalFocusRequest &&
    externalFocusRequest.nonce !== prev.lastFocusNonce &&
    currentIdSet.has(externalFocusRequest.approvalId)
  ) {
    selectedApprovalId = externalFocusRequest.approvalId;
    isCollapsed = false;
    lastFocusNonce = externalFocusRequest.nonce;
    if (items.length >= 2) {
      userPreferredViewMode = "single";
    }
  }

  // If queue becomes empty, reset transient view/reject preferences so next arrival starts fresh.
  if (items.length === 0) {
    isCollapsed = false;
    userPreferredViewMode = null;
    returnViewModeAfterEdit = null;
    rejectReasonOpen = false;
    rejectReasonDraft = "";
    rejectReasonError = null;
    batchSummaryBanner = null;
  }

  const sameKnown =
    prev.knownApprovalIds.length === currentOrderedIds.length &&
    prev.knownApprovalIds.every((id, idx) => id === currentOrderedIds[idx]);

  if (
    sameKnown &&
    selectedApprovalId === prev.selectedApprovalId &&
    isCollapsed === prev.isCollapsed &&
    editingApprovalId === prev.editingApprovalId &&
    draftByApprovalId === prev.draftByApprovalId &&
    expandedCommandIds === prev.expandedCommandIds &&
    errorByApprovalId === prev.errorByApprovalId &&
    l3ConfirmedIds === prev.l3ConfirmedIds &&
    lastFocusNonce === prev.lastFocusNonce &&
    userPreferredViewMode === prev.userPreferredViewMode &&
    returnViewModeAfterEdit === prev.returnViewModeAfterEdit &&
    nextBatchSelectedIds === prev.batchSelectedIds &&
    rejectReasonOpen === prev.rejectReasonOpen &&
    rejectReasonDraft === prev.rejectReasonDraft &&
    rejectReasonError === prev.rejectReasonError &&
    diffCollapsedByApprovalId === prev.diffCollapsedByApprovalId &&
    batchSummaryBanner === prev.batchSummaryBanner
  ) {
    return {
      nextState: prev,
      concurrentEditedRemovedId: null,
      concurrentRemovedId: null,
    };
  }

  return {
    nextState: {
      sessionId: activeSessionId,
      selectedApprovalId,
      isCollapsed,
      editingApprovalId,
      draftByApprovalId,
      expandedCommandIds,
      errorByApprovalId,
      l3ConfirmedIds,
      knownApprovalIds: currentOrderedIds,
      lastFocusNonce,
      userPreferredViewMode,
      returnViewModeAfterEdit,
      batchSelectedIds: nextBatchSelectedIds,
      rejectReasonOpen,
      rejectReasonDraft,
      rejectReasonError,
      diffCollapsedByApprovalId,
      batchSummaryBanner,
    },
    concurrentEditedRemovedId,
    concurrentRemovedId,
  };
}

/**
 * SEC-02: Verifies that an approval item belongs strictly to the active session.
 */
export function isApprovalBoundToSession(
  item: Pick<PendingApprovalItem, "sessionId">,
  activeSessionId: string | null | undefined
): boolean {
  const active = (activeSessionId ?? "").trim();
  const itemSession = (item.sessionId ?? "").trim();
  return active !== "" && itemSession !== "" && active === itemSession;
}

/**
 * SEC-06: Validates a modified command draft before submission without mutating
 * internal whitespace/newlines.
 */
export function validateModifiedCommandDraft(draft: string): {
  valid: boolean;
  errorMessage?: string;
} {
  if (typeof draft !== "string" || draft.trim().length === 0) {
    return {
      valid: false,
      errorMessage: "命令内容不能为空，请填写有效命令或取消编辑。",
    };
  }
  return { valid: true };
}

/**
 * SEC-01 + SEC-02 + SEC-03 + L3 guard: determines whether the approve button
 * is permitted to submit for the current approval item.
 */
export function evaluateApproveGuard(input: {
  item: PendingApprovalItem;
  activeSessionId: string;
  isTruncated: boolean;
  isCommandExpanded: boolean;
  isEditing: boolean;
  isSubmitting: boolean;
  isL3Confirmed: boolean;
}): {
  canApprove: boolean;
  blockedByTruncation: boolean;
  blockedByL3Confirm: boolean;
  blockedByCrossSession: boolean;
} {
  const blockedByCrossSession = !isApprovalBoundToSession(
    input.item,
    input.activeSessionId
  );
  // M-07: Enforce SEC-01 truncation/control-char expand gate in BOTH normal and
  // edit modes so truncated or obfuscated drafts cannot bypass review.
  const blockedByTruncation = input.isTruncated && !input.isCommandExpanded;
  const blockedByL3Confirm =
    input.item.riskLevel === "L3" && !input.isL3Confirmed;

  return {
    canApprove:
      !input.isSubmitting &&
      !blockedByCrossSession &&
      !blockedByTruncation &&
      !blockedByL3Confirm,
    blockedByTruncation,
    blockedByL3Confirm,
    blockedByCrossSession,
  };
}

/**
 * SEC-04: Explicit keyboard policy for the ApprovalDock.
 * Bare Enter / Space NEVER triggers approval, batch approval, or rejection.
 * Escape closes the reject-reason panel when open, or exits inline edit mode.
 */
export function resolveDockKeyboardAction(input: {
  key: string;
  isEditing: boolean;
  isRejectReasonOpen?: boolean;
}): "exit_edit" | "close_reject_reason" | "noop" {
  if (input.key === "Escape") {
    if (input.isRejectReasonOpen) {
      return "close_reject_reason";
    }
    if (input.isEditing) {
      return "exit_edit";
    }
  }
  return "noop";
}

/**
 * Formats a concise single-line summary of a potentially multi-line shell
 * command for read-only inline anchors.
 */
export function formatSingleLineCommandSummary(command: string): string {
  const collapsed = (command ?? "").replace(/\s+/g, " ").trim();
  return collapsed || "(空命令)";
}

// ============================================================================
// Phase 2A: Controlled L2 Batch Approval, Reject Reason & Lightweight Line Diff
// ============================================================================

/**
 * 1. Groups pending approvals for batch view:
 * - Aggregates ONLY `riskLevel === "L2"` items with strictly equal (`===`)
 *   command strings (zero trim / zero whitespace normalization, SEC-08).
 * - NEVER aggregates `L3` (or non-L2) items: every L3 item stays isolated as
 *   its own non-batch-approvable entry (SEC-05).
 */
export function groupPendingApprovalsForBatch(
  items: ReadonlyArray<PendingApprovalItem>
): ApprovalBatchGroup[] {
  const groups: ApprovalBatchGroup[] = [];
  const l2ByExactCommand = new Map<string, ApprovalBatchGroup>();

  for (const item of items) {
    if (item.riskLevel === "L2") {
      const existing = l2ByExactCommand.get(item.command);
      if (existing) {
        existing.items.push(item);
        existing.isCrossNodeAggregate = existing.items.length > 1;
      } else {
        const group: ApprovalBatchGroup = {
          groupKey: `l2:${item.approvalId}`,
          isCrossNodeAggregate: false,
          riskLevel: "L2",
          command: item.command,
          items: [item],
          batchApprovable: true,
        };
        l2ByExactCommand.set(item.command, group);
        groups.push(group);
      }
    } else {
      groups.push({
        groupKey: `item:${item.approvalId}`,
        isCrossNodeAggregate: false,
        riskLevel: item.riskLevel,
        command: item.command,
        items: [item],
        batchApprovable: false,
      });
    }
  }

  return groups;
}

/**
 * 2. Evaluates whether a single pending approval item is currently eligible
 * for batch approval selection & execution (SEC-01, SEC-02, SEC-03, SEC-05).
 */
export function evaluateBatchApproveEligibility(
  item: PendingApprovalItem,
  activeSessionId: string,
  expandedCommandIds: Readonly<Record<string, boolean>>,
  submittingIds: ReadonlySet<string>
): BatchEligibilityResult {
  if (!isApprovalBoundToSession(item, activeSessionId)) {
    return { eligible: false, reason: "session_mismatch" };
  }
  if (item.riskLevel !== "L2") {
    return { eligible: false, reason: "l3_requires_individual_confirm" };
  }
  if (submittingIds.has(item.approvalId)) {
    return { eligible: false, reason: "submitting" };
  }
  const preview = buildCommandPreviewMeta(item.command);
  if (preview.isTruncated && !expandedCommandIds[item.approvalId]) {
    return { eligible: false, reason: "truncated_requires_expand" };
  }
  return { eligible: true };
}

/**
 * 3. Reconciles the selected batch approval ID set against current SSOT items:
 * - Prunes vanished, cross-session, submitting, non-L2, or newly collapsed
 *   truncated items.
 * - NEVER auto-selects newly arrived SSE items (SEC-07 anti-TOCTOU).
 */
export function reconcileBatchSelection(
  selectedIds: ReadonlySet<string>,
  items: ReadonlyArray<PendingApprovalItem>,
  activeSessionId: string,
  expandedCommandIds: Readonly<Record<string, boolean>>,
  submittingIds: ReadonlySet<string>
): Set<string> {
  const next = new Set<string>();
  if (selectedIds.size === 0 || items.length === 0) {
    return next;
  }
  for (const item of items) {
    if (!selectedIds.has(item.approvalId)) {
      continue;
    }
    const eligibility = evaluateBatchApproveEligibility(
      item,
      activeSessionId,
      expandedCommandIds,
      submittingIds
    );
    if (eligibility.eligible) {
      next.add(item.approvalId);
    }
  }
  return next;
}

/**
 * 4. Summarizes selected approval count and deduplicated target node names
 * for the sticky batch decision bar (e.g. `批量批准已选 K 条 L2（涉及 N 个节点）`).
 */
export function summarizeBatchSelection(
  selectedIds: ReadonlySet<string>,
  items: ReadonlyArray<PendingApprovalItem>
): { count: number; uniqueNodeCount: number; nodeNames: string[] } {
  let count = 0;
  const seenNodes = new Set<string>();
  const nodeNames: string[] = [];

  for (const item of items) {
    if (!selectedIds.has(item.approvalId)) continue;
    count += 1;
    const label = (item.nodeName ?? "").trim() || item.nodeId || "unknown";
    if (!seenNodes.has(label)) {
      seenNodes.add(label);
      nodeNames.push(label);
    }
  }

  return {
    count,
    uniqueNodeCount: nodeNames.length,
    nodeNames,
  };
}

/**
 * 5. Validates and normalizes optional reject reason text (SEC-08: 200-char cap).
 * Empty / whitespace-only input normalizes to `undefined` so default rejections
 * omit `reject_reason`.
 */
export function validateRejectReason(rawReason: string): {
  valid: boolean;
  normalized?: string;
  errorMessage?: string;
} {
  const safe = typeof rawReason === "string" ? rawReason : "";
  const trimmed = safe.trim();
  if (trimmed.length === 0) {
    return { valid: true, normalized: undefined };
  }
  if (trimmed.length > REJECT_REASON_MAX_LENGTH) {
    return {
      valid: false,
      errorMessage: `拒绝原因不能超过 ${REJECT_REASON_MAX_LENGTH} 个字符，请精简后重试。`,
    };
  }
  return { valid: true, normalized: trimmed };
}

function splitNormalizedLines(text: string): string[] {
  const normalized = (typeof text === "string" ? text : "").replace(
    /\r\n?/g,
    "\n"
  );
  if (normalized.length === 0) {
    return [];
  }
  return normalized.split("\n");
}

function foldContextOps(
  rawOps: ReadonlyArray<{ type: "context" | "removed" | "added"; text: string }>
): LineDiffHunk[] {
  const len = rawOps.length;
  if (len === 0) return [];

  const keep = new Array<boolean>(len).fill(false);
  for (let i = 0; i < len; i += 1) {
    if (rawOps[i].type !== "context") {
      keep[i] = true;
      if (i > 0 && rawOps[i - 1].type === "context") {
        keep[i - 1] = true;
      }
      if (i + 1 < len && rawOps[i + 1].type === "context") {
        keep[i + 1] = true;
      }
    }
  }

  const hunks: LineDiffHunk[] = [];
  let i = 0;
  while (i < len) {
    if (keep[i]) {
      hunks.push({ type: rawOps[i].type, text: rawOps[i].text });
      i += 1;
    } else {
      let count = 0;
      while (i < len && !keep[i]) {
        count += 1;
        i += 1;
      }
      hunks.push({
        type: "omitted",
        text: `... 省略 ${count} 行未变更 ...`,
        omittedCount: count,
      });
    }
  }
  return hunks;
}

/**
 * 6. Lightweight bounded line-level diff for inline command editing (zero deps):
 * - Returns `hasChanges: false` when `originalCommand === modifiedCommand`.
 * - Automatically degrades to O(N) simple summary mode when
 *   `origLines.length + modLines.length > 200` to keep typing lag-free.
 * - Otherwise computes exact LCS line diff with 1 line of surrounding context
 *   and collapses unchanged runs into `... 省略 N 行未变更 ...`.
 */
export function computeCommandLineDiff(
  originalCommand: string,
  modifiedCommand: string
): CommandDiffResult {
  const origStr = typeof originalCommand === "string" ? originalCommand : "";
  const modStr = typeof modifiedCommand === "string" ? modifiedCommand : "";

  if (origStr === modStr) {
    return {
      hasChanges: false,
      addedCount: 0,
      removedCount: 0,
      fallbackSimpleMode: false,
      hunks: [],
    };
  }

  const origLines = splitNormalizedLines(origStr);
  const modLines = splitNormalizedLines(modStr);

  // Common prefix & suffix trim (exact in both normal and degraded modes)
  let prefix = 0;
  const minLen = Math.min(origLines.length, modLines.length);
  while (prefix < minLen && origLines[prefix] === modLines[prefix]) {
    prefix += 1;
  }

  let suffix = 0;
  while (
    suffix < minLen - prefix &&
    origLines[origLines.length - 1 - suffix] ===
      modLines[modLines.length - 1 - suffix]
  ) {
    suffix += 1;
  }

  // Degraded simple summary mode for very large commands (> 200 combined lines)
  if (origLines.length + modLines.length > COMMAND_DIFF_SIMPLE_MODE_LINE_LIMIT) {
    const removedSlice = origLines.slice(prefix, origLines.length - suffix);
    const addedSlice = modLines.slice(prefix, modLines.length - suffix);
    const removedCount = removedSlice.length;
    const addedCount = addedSlice.length;

    const hunks: LineDiffHunk[] = [];
    if (prefix > 0) {
      if (prefix > 1) {
        hunks.push({
          type: "omitted",
          text: `... 省略 ${prefix - 1} 行未变更 ...`,
          omittedCount: prefix - 1,
        });
      }
      hunks.push({ type: "context", text: origLines[prefix - 1] });
    }

    const PREVIEW_CAP = 5;
    for (let i = 0; i < Math.min(removedSlice.length, PREVIEW_CAP); i += 1) {
      hunks.push({ type: "removed", text: removedSlice[i] });
    }
    if (removedSlice.length > PREVIEW_CAP) {
      const rest = removedSlice.length - PREVIEW_CAP;
      hunks.push({
        type: "omitted",
        text: `... 省略其余 ${rest} 行删除 ...`,
        omittedCount: rest,
      });
    }

    for (let i = 0; i < Math.min(addedSlice.length, PREVIEW_CAP); i += 1) {
      hunks.push({ type: "added", text: addedSlice[i] });
    }
    if (addedSlice.length > PREVIEW_CAP) {
      const rest = addedSlice.length - PREVIEW_CAP;
      hunks.push({
        type: "omitted",
        text: `... 省略其余 ${rest} 行新增 ...`,
        omittedCount: rest,
      });
    }

    if (suffix > 0) {
      hunks.push({
        type: "context",
        text: origLines[origLines.length - suffix],
      });
      if (suffix > 1) {
        hunks.push({
          type: "omitted",
          text: `... 省略 ${suffix - 1} 行未变更 ...`,
          omittedCount: suffix - 1,
        });
      }
    }

    return {
      hasChanges: removedCount > 0 || addedCount > 0,
      addedCount,
      removedCount,
      fallbackSimpleMode: true,
      hunks,
    };
  }

  // Exact LCS line diff on trimmed middle region
  const a = origLines.slice(prefix, origLines.length - suffix);
  const b = modLines.slice(prefix, modLines.length - suffix);
  const m = a.length;
  const n = b.length;

  const dp: Uint16Array[] = Array.from(
    { length: m + 1 },
    () => new Uint16Array(n + 1)
  );
  for (let i = m - 1; i >= 0; i -= 1) {
    for (let j = n - 1; j >= 0; j -= 1) {
      if (a[i] === b[j]) {
        dp[i][j] = dp[i + 1][j + 1] + 1;
      } else {
        dp[i][j] = dp[i + 1][j] >= dp[i][j + 1] ? dp[i + 1][j] : dp[i][j + 1];
      }
    }
  }

  const rawOps: Array<{ type: "context" | "removed" | "added"; text: string }> =
    [];
  for (let i = 0; i < prefix; i += 1) {
    rawOps.push({ type: "context", text: origLines[i] });
  }

  let i = 0;
  let j = 0;
  let addedCount = 0;
  let removedCount = 0;
  while (i < m && j < n) {
    if (a[i] === b[j]) {
      rawOps.push({ type: "context", text: a[i] });
      i += 1;
      j += 1;
    } else if (dp[i + 1][j] >= dp[i][j + 1]) {
      rawOps.push({ type: "removed", text: a[i] });
      removedCount += 1;
      i += 1;
    } else {
      rawOps.push({ type: "added", text: b[j] });
      addedCount += 1;
      j += 1;
    }
  }
  while (i < m) {
    rawOps.push({ type: "removed", text: a[i] });
    removedCount += 1;
    i += 1;
  }
  while (j < n) {
    rawOps.push({ type: "added", text: b[j] });
    addedCount += 1;
    j += 1;
  }

  for (let k = origLines.length - suffix; k < origLines.length; k += 1) {
    rawOps.push({ type: "context", text: origLines[k] });
  }

  const hasChanges = addedCount > 0 || removedCount > 0;
  return {
    hasChanges,
    addedCount,
    removedCount,
    fallbackSimpleMode: false,
    hunks: hasChanges ? foldContextOps(rawOps) : [],
  };
}

/**
 * Controlled-concurrency batch runner (`BATCH_CONCURRENCY = 3`) with per-item
 * error isolation and live progress reporting.
 */
export async function runBatchWithConcurrency<T extends { approvalId: string }>(
  items: ReadonlyArray<T>,
  action: "approve" | "reject",
  worker: (item: T) => Promise<{ ok: boolean; errorMessage?: string }>,
  options?: {
    concurrency?: number;
    onProgress?: (progress: BatchSubmitProgress) => void;
    initialFailedById?: Record<string, string>;
    totalOverride?: number;
  }
): Promise<BatchSubmitProgress> {
  const failedById: Record<string, string> = {
    ...(options?.initialFailedById ?? {}),
  };
  const succeededIds: string[] = [];
  const preFailedCount = Object.keys(failedById).length;
  const total = options?.totalOverride ?? items.length + preFailedCount;
  let completed = preFailedCount;

  const emitProgress = () => {
    options?.onProgress?.({
      action,
      total,
      completed,
      succeededIds: [...succeededIds],
      failedById: { ...failedById },
    });
  };

  if (items.length === 0) {
    emitProgress();
    return {
      action,
      total,
      completed,
      succeededIds,
      failedById,
    };
  }

  const maxWorkers = Math.max(
    1,
    Math.min(options?.concurrency ?? BATCH_CONCURRENCY, items.length)
  );
  let cursor = 0;

  const runWorker = async () => {
    while (cursor < items.length) {
      const idx = cursor;
      cursor += 1;
      const item = items[idx];
      try {
        const res = await worker(item);
        if (res.ok) {
          succeededIds.push(item.approvalId);
        } else {
          failedById[item.approvalId] =
            res.errorMessage ||
            (action === "approve" ? "批准命令失败" : "拒绝命令失败");
        }
      } catch (err) {
        failedById[item.approvalId] =
          err instanceof Error
            ? err.message
            : action === "approve"
              ? "批准命令失败"
              : "拒绝命令失败";
      } finally {
        completed += 1;
        emitProgress();
      }
    }
  };

  await Promise.all(Array.from({ length: maxWorkers }, () => runWorker()));

  return {
    action,
    total,
    completed,
    succeededIds,
    failedById,
  };
}
