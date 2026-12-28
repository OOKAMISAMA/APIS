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

export type CommandTruncationReason = "lines" | "long_line" | "both";

const SUSPICIOUS_HORIZONTAL_WHITESPACE_RE = new RegExp(
  `[ \\t\\u00A0\\u1680\\u2000-\\u200B\\u202F\\u205F\\u3000]{${PREVIEW_SUSPICIOUS_WHITESPACE_RUN},}`
);

export interface PendingApprovalItem {
  /** 审批/执行唯一标识（与后端审批 API 路径参数一致） */
  approvalId: string;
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

    deduped.set(approvalId, {
      approvalId,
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
      isTruncated: false,
      truncationReason: null,
      hiddenLineCount: 0,
      previewText: "",
    };
  }

  const normalized = safeCommand.replace(/\r\n?/g, "\n");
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
  const isTruncated = exceedsLines || hasLongOrPaddedLine;
  const truncationReason: CommandTruncationReason | null =
    exceedsLines && hasLongOrPaddedLine
      ? "both"
      : exceedsLines
        ? "lines"
        : hasLongOrPaddedLine
          ? "long_line"
          : null;
  const hiddenLineCount = exceedsLines ? totalLines - safeMaxLines : 0;

  return {
    fullCommand: safeCommand,
    totalLines,
    maxLineLength,
    hasSuspiciousWhitespacePadding,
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
  };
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

  return {
    ...prev,
    draftByApprovalId: {
      ...prev.draftByApprovalId,
      [approvalId]: nextDraft,
    },
    errorByApprovalId: nextErrors,
    l3ConfirmedIds: nextL3ConfirmedIds,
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
  }
): ReconcileDockResult {
  const {
    activeSessionId,
    items,
    externalFocusRequest,
    suppressedConcurrentIds,
  } = input;
  const currentOrderedIds = items.map((i) => i.approvalId);
  const currentIdSet = new Set(currentOrderedIds);

  // Rule 3: Complete local state reset when activeSessionId changes.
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

  const draftByApprovalId = pruneMapToIds(prev.draftByApprovalId, currentIdSet);
  const expandedCommandIds = pruneMapToIds(
    prev.expandedCommandIds,
    currentIdSet
  );
  const errorByApprovalId = pruneMapToIds(prev.errorByApprovalId, currentIdSet);
  const l3ConfirmedIds = pruneMapToIds(prev.l3ConfirmedIds, currentIdSet);

  let selectedApprovalId = resolveActiveApprovalId(
    items,
    prev.selectedApprovalId,
    prev.knownApprovalIds
  );

  // Rule 1: Auto-expand collapsed capsule when a new approvalId arrives.
  let isCollapsed = hasNewArrival ? false : prev.isCollapsed;
  let lastFocusNonce = prev.lastFocusNonce;

  // Rule 4: External focus request from InlineApprovalAnchor.
  if (
    externalFocusRequest &&
    externalFocusRequest.nonce !== prev.lastFocusNonce &&
    currentIdSet.has(externalFocusRequest.approvalId)
  ) {
    selectedApprovalId = externalFocusRequest.approvalId;
    isCollapsed = false;
    lastFocusNonce = externalFocusRequest.nonce;
  }

  // If queue becomes empty, keep collapsed false so next arrival opens expanded.
  if (items.length === 0) {
    isCollapsed = false;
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
    lastFocusNonce === prev.lastFocusNonce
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
  const blockedByTruncation =
    !input.isEditing && input.isTruncated && !input.isCommandExpanded;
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
 * Bare Enter / Space NEVER triggers approval or rejection.
 * Only Escape exits inline editing mode.
 */
export function resolveDockKeyboardAction(input: {
  key: string;
  isEditing: boolean;
}): "exit_edit" | "noop" {
  if (input.key === "Escape" && input.isEditing) {
    return "exit_edit";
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
