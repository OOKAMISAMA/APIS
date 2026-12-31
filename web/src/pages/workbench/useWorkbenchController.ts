import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import {
  api,
  APIError,
  formatAttachmentAPIError,
  type ApprovalDecisionRequest,
  type AutoModeLevel,
  type ForkSessionResponse,
  type LLMProviderDTO,
  type ListSessionsQuery,
  type MessageAttachment,
  type NodeDTO,
  type SessionDiagnosticsResponse,
  type SessionDTO,
  type SessionSearchHitDTO,
  type SessionSearchQuery,
  type SessionSearchResponse,
} from "@/lib/api";
import {
  NODE_COLOR_TOKENS,
  type NodeAvailability,
  type NodeColorToken,
} from "@/lib/semantics";
import type { SSEAIEventPayload } from "@/lib/sse";
import { useSSEStore } from "@/stores";
import {
  createDemoWorkbenchDataset,
  type DemoWorkbenchDataset,
} from "@/pages/workbench/demoFixtures";
import {
  filterDemoSessions,
  searchDemoSessions,
} from "@/pages/workbench/demoSearch";
import {
  buildWorkbenchSearchParams,
  countActiveSessionFilters,
  createDeepLinkTargetFromParsed,
  DEFAULT_SESSION_LIST_FILTERS,
  mergeUniqueSessions,
  parseDeepLinkFromSearchParams,
  promoteSessionToTop,
  resolveDetachedActiveOnListReplace,
  resolveTimePresetRange,
} from "@/pages/workbench/searchHelpers";
import {
  applyCancelCardUpdate,
  applyCommandDoneCardUpdate,
  applyCommandStreamCardUpdate,
  mergeLoadedToolCards,
} from "@/pages/workbench/timing";
import {
  assembleWorkbenchTimeline,
  clearStreamingReasoningExpanded,
  mergeLoadedMessages,
  promoteStreamingReasoningExpanded,
  toggleReasoningExpanded,
  type ReasoningExpandedMap,
  type StreamingDraftInput,
} from "@/pages/workbench/timelineHelpers";
import {
  applyKnownSessionTitle,
  applySessionTitleUpdate,
  executeAutoTitleAction,
  hasDefaultTitledSession,
  isDefaultTitledSession,
  mergeLoadedSessionListTitles,
  mergeLoadedSessionTitle,
} from "@/pages/workbench/sessionTitle";
import { createSessionListFetchCoordinator } from "@/pages/workbench/sessionListFetch";
import {
  analyzeForkBoundaries,
  buildForkSuccessToast,
} from "@/pages/workbench/sessionForkHelpers";
import {
  MAX_ATTACHMENTS_PER_MESSAGE,
  prepareImageForUpload,
} from "@/pages/workbench/imageUpload";
import {
  classifyAttachmentFile,
  countTextLines,
  createPastedLogFile,
  isLogAttachment,
} from "@/pages/workbench/attachmentUpload";
import {
  extractLogInspectToolCardsFromMessages,
  INSPECT_LOG_ATTACHMENT_TOOL_NAME,
  isLogInspectCard,
  logInspectEventToToolCard,
} from "@/pages/workbench/logInspectToolCard";
import {
  extractSkillToolCardsFromMessages,
  isSkillLoadCard,
  LOAD_SKILL_TOOL_NAME,
  skillEventToToolCard,
} from "@/pages/workbench/skillToolCard";
import {
  buildSubagentCardTaskId,
  extractSubagentToolCardsFromMessages,
  getSubagentCancelTargetId,
  isSubagentRunCard,
  normalizeSubagentLiveEvent,
  SPAWN_READONLY_SUBAGENT_TOOL_NAME,
  subagentModelToToolCard,
} from "@/pages/workbench/subagentToolCard";
import {
  buildAutoModeReconciledToast,
  clearReviewingApprovals,
  computeAutoModeRemainingSec,
  DEFAULT_AUTO_MODE_LEVEL,
  disableAutoModePessimistic,
  enableAutoModeWithSessionFallback,
  getAutoModeLevelMeta,
  mergeApprovalRequiredPayload,
  normalizeAutoModeLevel,
  removeReviewingApproval,
  resolveEffectiveReviewingApprovals,
  shouldApplyLoadedAutoModeSnapshot,
  shouldCalibrateClockFromEvent,
  upsertReviewingApproval,
  type AutoModeSSEUpdateStamp,
  type ReviewingApprovalItem,
} from "@/pages/workbench/smartAutoModeHelpers";
import type { ApprovalActionResult } from "@/components/ApprovalDock";
import { computeServerClockOffsetMs } from "@/pages/audit/externalApprovalHelpers";
import {
  BATCH_CONCURRENCY,
  evaluateBatchApproveEligibility,
  isApprovalBoundToSession,
  runBatchWithConcurrency,
  selectPendingSessionApprovals,
  validateRejectReason,
  type BatchSubmitProgress,
  type PendingApprovalItem,
} from "@/utils/approvalDockHelpers";
import {
  approvalToToolCard,
  executionToToolCard,
  extractMetrics,
  normalizeWorkbenchMessage,
  type BackendSessionNodeBinding,
  type DeepLinkTarget,
  type DraftAttachment,
  type LogPreviewDrawerState,
  type SessionListFilterState,
  type StepLimitState,
  type TimelineItem,
  type ToolCardItem,
  type WorkbenchMessageItem,
  type WorkbenchNode,
  type WorkbenchSessionItem,
} from "@/pages/workbench/types";

export interface WorkbenchToast {
  id: number;
  tone: "info" | "warning" | "error";
  message: string;
  actionLabel?: string;
  actionTo?: string;
}

const PENDING_DRAFT_SESSION_KEY = "__pending__";
const SESSION_PAGE_SIZE = 30;

const MAX_SESSION_NODES = 10;
const MAX_FRONTEND_OUTPUT_BYTES = 1024 * 1024; // 1MB cap per UI spec

function pickNextColor(used: Set<string>): NodeColorToken {
  for (const token of NODE_COLOR_TOKENS) {
    if (!used.has(token)) return token;
  }
  return NODE_COLOR_TOKENS[used.size % NODE_COLOR_TOKENS.length];
}

function appendCappedOutput(prev: string, chunk: string): {
  text: string;
  truncated: boolean;
} {
  const combined = prev + chunk;
  if (combined.length <= MAX_FRONTEND_OUTPUT_BYTES) {
    return { text: combined, truncated: false };
  }
  return {
    text: combined.slice(combined.length - MAX_FRONTEND_OUTPUT_BYTES),
    truncated: true,
  };
}

function normalizeSessionItem(s: SessionDTO): WorkbenchSessionItem {
  const epoch = typeof s.affinity_epoch === "number" ? s.affinity_epoch : 0;
  return {
    id: s.id,
    title: s.title || "新排障会话",
    titleSource: s.title_source,
    llmProviderId: s.llm_provider_id ?? null,
    autoModeUntil: s.auto_mode_until ?? null,
    autoModeLevel: normalizeAutoModeLevel(s.auto_mode_level),
    affinityEpoch: epoch,
    affinityKey: s.affinity_key || (s.id ? `${s.id}-e${epoch}` : ""),
    supportsAffinityRouting: Boolean(s.supports_affinity_routing),
    promptFrozen: Boolean(s.prompt_frozen),
    cacheStats: s.cache_stats ?? null,
    contextBudget: s.context_budget ?? null,
    rollupState: s.rollup_state ?? null,
    forkedFromSessionId: s.forked_from_session_id || undefined,
    forkedFromMessageId: s.forked_from_message_id || undefined,
    forkedFromTitle: s.forked_from_title || undefined,
    createdAt: s.created_at,
    updatedAt: s.updated_at,
    pendingApprovalsCount: s.pending_approvals_count ?? 0,
    nodeCount: s.nodes?.length ?? 0,
  };
}

export function useWorkbenchController() {
  const [searchParams, setSearchParams] = useSearchParams();
  const isDemoMode = searchParams.get("demo") === "1";
  const initialSearchParamsRef = useRef<URLSearchParams>(
    new URLSearchParams(searchParams)
  );
  const lastSyncedSearchRef = useRef<string>(searchParams.toString());
  const searchParamsRef = useRef<URLSearchParams>(searchParams);
  searchParamsRef.current = searchParams;
  const setSearchParamsRef = useRef(setSearchParams);
  setSearchParamsRef.current = setSearchParams;
  const bootstrappedRef = useRef<boolean>(false);
  const bootstrappedModeRef = useRef<"demo" | "real" | null>(null);

  const sseNodesById = useSSEStore((s) => s.nodesById);
  const sseStatus = useSSEStore((s) => s.status);

  const demoRef = useRef<DemoWorkbenchDataset | null>(null);
  if (isDemoMode && !demoRef.current) {
    demoRef.current = createDemoWorkbenchDataset();
  }
  const initialDemoSessionId = useMemo(() => {
    if (!demoRef.current) return null;
    const requested = initialSearchParamsRef.current.get("session")?.trim();
    if (
      requested &&
      demoRef.current.sessions.some((s) => s.id === requested)
    ) {
      return requested;
    }
    return demoRef.current.activeSessionId;
  }, []);

  const [loading, setLoading] = useState(!isDemoMode);
  const [sessionLoading, setSessionLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [toast, setToast] = useState<WorkbenchToast | null>(null);
  const toastTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const showToast = useCallback(
    (
      message: string,
      tone: WorkbenchToast["tone"] = "warning",
      options?: { actionLabel?: string; actionTo?: string; durationMs?: number }
    ) => {
      if (toastTimerRef.current) {
        clearTimeout(toastTimerRef.current);
      }
      const next: WorkbenchToast = {
        id: Date.now() + Math.floor(Math.random() * 1000),
        tone,
        message,
        actionLabel: options?.actionLabel,
        actionTo: options?.actionTo,
      };
      setToast(next);
      toastTimerRef.current = setTimeout(() => {
        setToast((curr) => (curr?.id === next.id ? null : curr));
        toastTimerRef.current = null;
      }, options?.durationMs ?? 5500);
    },
    []
  );

  const dismissToast = useCallback(() => {
    if (toastTimerRef.current) {
      clearTimeout(toastTimerRef.current);
      toastTimerRef.current = null;
    }
    setToast(null);
  }, []);

  // Per-session isolated draft attachment queues & optimistic local blob previews
  const [draftsBySession, setDraftsBySession] = useState<
    Record<string, DraftAttachment[]>
  >({});
  const draftsBySessionRef = useRef<Record<string, DraftAttachment[]>>({});
  const [localPreviewUrlByAttachmentId, setLocalPreviewUrlByAttachmentId] =
    useState<Record<string, string>>({});
  const localPreviewUrlByAttachmentIdRef = useRef<Record<string, string>>({});
  const uploadAbortControllersRef = useRef<Map<string, AbortController>>(
    new Map()
  );
  const detailAbortRef = useRef<AbortController | null>(null);
  const listFetchCoordinatorRef = useRef(
    createSessionListFetchCoordinator(({ loadingList, loadingMore }) => {
      setSessionsLoadingList(loadingList);
      setSessionsLoadingMore(loadingMore);
    })
  );
  const deepLinkNonceRef = useRef(0);
  const creatingSessionPromiseRef = useRef<Promise<string | null> | null>(null);
  const autoTitlingSessionIdsRef = useRef<Set<string>>(new Set());
  const [autoTitlingSessionIds, setAutoTitlingSessionIds] = useState<
    Set<string>
  >(() => new Set());
  const [isSendingMessage, setIsSendingMessage] = useState(false);

  useEffect(() => {
    draftsBySessionRef.current = draftsBySession;
  }, [draftsBySession]);

  useEffect(() => {
    localPreviewUrlByAttachmentIdRef.current = localPreviewUrlByAttachmentId;
  }, [localPreviewUrlByAttachmentId]);

  const safeRevokeObjectUrl = useCallback((url?: string | null) => {
    if (!url || !url.startsWith("blob:")) return;
    try {
      URL.revokeObjectURL(url);
    } catch {
      // Ignore revoke errors
    }
  }, []);

  useEffect(() => {
    return () => {
      if (toastTimerRef.current) {
        clearTimeout(toastTimerRef.current);
      }
      for (const controller of uploadAbortControllersRef.current.values()) {
        controller.abort();
      }
      uploadAbortControllersRef.current.clear();
      detailAbortRef.current?.abort();
      listFetchCoordinatorRef.current.abortAll();
      const seen = new Set<string>();
      for (const list of Object.values(draftsBySessionRef.current)) {
        for (const item of list) {
          if (item.previewUrl && !seen.has(item.previewUrl)) {
            seen.add(item.previewUrl);
            safeRevokeObjectUrl(item.previewUrl);
          }
        }
      }
      for (const url of Object.values(localPreviewUrlByAttachmentIdRef.current)) {
        if (url && !seen.has(url)) {
          seen.add(url);
          safeRevokeObjectUrl(url);
        }
      }
    };
  }, [safeRevokeObjectUrl]);

  const [allNodes, setAllNodes] = useState<NodeDTO[]>(() =>
    demoRef.current ? demoRef.current.nodes : []
  );
  const [providers, setProviders] = useState<LLMProviderDTO[]>(() =>
    demoRef.current ? demoRef.current.providers : []
  );
  const [sessions, setSessions] = useState<WorkbenchSessionItem[]>(() =>
    demoRef.current ? demoRef.current.sessions.map(normalizeSessionItem) : []
  );
  const sessionsRef = useRef<WorkbenchSessionItem[]>(sessions);
  sessionsRef.current = sessions;
  const [sessionsTotal, setSessionsTotal] = useState<number>(() =>
    demoRef.current ? demoRef.current.sessions.length : 0
  );
  const [sessionsHasMore, setSessionsHasMore] = useState<boolean>(false);
  const [sessionsLoadingList, setSessionsLoadingList] = useState<boolean>(false);
  const [sessionsLoadingMore, setSessionsLoadingMore] = useState<boolean>(false);
  const [sessionFilters, setSessionFilters] = useState<SessionListFilterState>(
    () => ({ ...DEFAULT_SESSION_LIST_FILTERS })
  );
  const sessionFiltersRef = useRef<SessionListFilterState>(sessionFilters);
  sessionFiltersRef.current = sessionFilters;

  const [activeSessionId, setActiveSessionId] = useState<string | null>(() =>
    demoRef.current ? initialDemoSessionId : null
  );
  const [detachedActiveSession, setDetachedActiveSession] =
    useState<WorkbenchSessionItem | null>(null);
  const detachedActiveSessionRef = useRef<WorkbenchSessionItem | null>(null);
  detachedActiveSessionRef.current = detachedActiveSession;
  const [loadedSessionId, setLoadedSessionId] = useState<string | null>(() =>
    demoRef.current ? initialDemoSessionId : null
  );
  const [pendingDeepLink, setPendingDeepLink] =
    useState<DeepLinkTarget | null>(null);

  const [sessionBindings, setSessionBindings] = useState<
    BackendSessionNodeBinding[]
  >(() =>
    demoRef.current && initialDemoSessionId
      ? demoRef.current.sessionNodesBySession[initialDemoSessionId] ?? []
      : []
  );

  const [messages, setMessages] = useState<WorkbenchMessageItem[]>(() =>
    demoRef.current && initialDemoSessionId
      ? (demoRef.current.messagesBySession[initialDemoSessionId] ?? []).map(
          normalizeWorkbenchMessage
        )
      : []
  );
  const messagesRef = useRef<WorkbenchMessageItem[]>(messages);
  messagesRef.current = messages;
  const [reasoningExpandedById, setReasoningExpandedById] =
    useState<ReasoningExpandedMap>({});

  const toggleReasoningPanel = useCallback((messageId: string) => {
    setReasoningExpandedById((prev) => toggleReasoningExpanded(prev, messageId));
  }, []);

  const [toolCards, setToolCards] = useState<ToolCardItem[]>(() => {
    if (!demoRef.current || !initialDemoSessionId) return [];
    const sid = initialDemoSessionId;
    const skillCards = extractSkillToolCardsFromMessages(
      demoRef.current.messagesBySession[sid] ?? [],
      sid
    );
    const subagentCards = extractSubagentToolCardsFromMessages(
      demoRef.current.messagesBySession[sid] ?? [],
      sid
    );
    const logInspectCards = extractLogInspectToolCardsFromMessages(
      demoRef.current.messagesBySession[sid] ?? [],
      sid
    );
    const execCards = (demoRef.current.executionsBySession[sid] ?? []).map(
      (exec) => executionToToolCard(exec)
    );
    const approvalCards = (demoRef.current.approvalsBySession[sid] ?? []).map(
      approvalToToolCard
    );
    return [
      ...skillCards,
      ...subagentCards,
      ...logInspectCards,
      ...execCards,
      ...approvalCards,
    ];
  });
  const toolCardsRef = useRef<ToolCardItem[]>(toolCards);
  toolCardsRef.current = toolCards;

  const [streamingDraft, setStreamingDraft] =
    useState<StreamingDraftInput | null>(null);
  const streamingDraftRef = useRef<StreamingDraftInput | null>(null);
  const pendingDeltaRef = useRef<{ content: string; reasoning: string }>({
    content: "",
    reasoning: "",
  });
  const deltaRafIdRef = useRef<number | null>(null);
  const demoStreamTimersRef = useRef<Array<ReturnType<typeof setTimeout>>>([]);

  const clearDemoStreamTimers = useCallback(() => {
    for (const timer of demoStreamTimersRef.current) {
      clearTimeout(timer);
    }
    demoStreamTimersRef.current = [];
  }, []);

  const cancelPendingDeltaRaf = useCallback(() => {
    if (deltaRafIdRef.current !== null) {
      if (typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(deltaRafIdRef.current);
      } else {
        clearTimeout(deltaRafIdRef.current);
      }
      deltaRafIdRef.current = null;
    }
  }, []);

  const resetStreamingDraft = useCallback(
    (next: StreamingDraftInput | null) => {
      cancelPendingDeltaRaf();
      pendingDeltaRef.current = { content: "", reasoning: "" };
      streamingDraftRef.current = next;
      setStreamingDraft(next);
    },
    [cancelPendingDeltaRaf]
  );

  const flushPendingDelta = useCallback((): StreamingDraftInput | null => {
    cancelPendingDeltaRaf();
    const pending = pendingDeltaRef.current;
    if (!pending.content && !pending.reasoning) {
      return streamingDraftRef.current;
    }
    pendingDeltaRef.current = { content: "", reasoning: "" };
    const prev = streamingDraftRef.current;
    const next: StreamingDraftInput = {
      content: (prev?.content ?? "") + pending.content,
      reasoning: (prev?.reasoning ?? "") + pending.reasoning,
      createdAt: prev?.createdAt ?? new Date().toISOString(),
    };
    streamingDraftRef.current = next;
    setStreamingDraft(next);
    return next;
  }, [cancelPendingDeltaRaf]);

  const enqueueDelta = useCallback(
    (contentChunk: string, reasoningChunk: string) => {
      if (!contentChunk && !reasoningChunk) {
        return;
      }
      pendingDeltaRef.current.content += contentChunk;
      pendingDeltaRef.current.reasoning += reasoningChunk;
      if (deltaRafIdRef.current !== null) {
        return;
      }
      if (typeof requestAnimationFrame === "function") {
        deltaRafIdRef.current = requestAnimationFrame(() => {
          deltaRafIdRef.current = null;
          flushPendingDelta();
        });
      } else {
        deltaRafIdRef.current = setTimeout(() => {
          deltaRafIdRef.current = null;
          flushPendingDelta();
        }, 16) as unknown as number;
      }
    },
    [flushPendingDelta]
  );

  useEffect(() => {
    return () => {
      cancelPendingDeltaRaf();
      clearDemoStreamTimers();
    };
  }, [cancelPendingDeltaRaf, clearDemoStreamTimers]);

  const [isRunning, setIsRunning] = useState(false);
  const [rotatingAffinity, setRotatingAffinity] = useState(false);
  const [compactingSession, setCompactingSession] = useState(false);
  const [compactFeedback, setCompactFeedback] = useState<{
    type: "success" | "error";
    message: string;
  } | null>(null);
  const [stepLimit, setStepLimit] = useState<StepLimitState>(() => {
    if (demoRef.current && initialDemoSessionId) {
      return (
        demoRef.current.stepLimitBySession[initialDemoSessionId] ?? {
          reached: false,
          stepsUsed: 0,
          maxSteps: 15,
        }
      );
    }
    return { reached: false, stepsUsed: 0, maxSteps: 15 };
  });

  const [autoModeUntil, setAutoModeUntil] = useState<string | null>(null);
  const [autoModeLevel, setAutoModeLevel] = useState<AutoModeLevel>(
    DEFAULT_AUTO_MODE_LEVEL
  );
  const [isUpdatingAutoMode, setIsUpdatingAutoMode] = useState<boolean>(false);
  const [reviewingApprovalsByKey, setReviewingApprovalsByKey] = useState<
    Record<string, ReviewingApprovalItem>
  >({});
  const [serverClockOffsetMs, setServerClockOffsetMs] = useState<number>(0);
  const [submittingApprovalIds, setSubmittingApprovalIds] = useState<Set<string>>(
    () => new Set()
  );
  const submittingApprovalIdsRef = useRef<Set<string>>(new Set());
  const [nowMs, setNowMs] = useState(() => Date.now());
  const autoExpiredHandledRef = useRef<string | null>(null);
  const activeSessionIdRef = useRef<string | null>(activeSessionId);
  const isAutoModeActiveRef = useRef<boolean>(false);
  const loadSeqRef = useRef(0);
  const sseTaskMutationTimeRef = useRef<Map<string, number>>(new Map());
  const sseMessageArrivalTimeRef = useRef<Map<string, number>>(new Map());
  const sseTerminalRunStateRef = useRef<{
    sessionId: string;
    at: number;
  } | null>(null);
  const sseRunStateUpdatedAtRef = useRef<{
    sessionId: string;
    at: number;
  } | null>(null);
  const sseAutoModeUpdatedAtRef = useRef<AutoModeSSEUpdateStamp | null>(null);

  const [logPreviewDrawer, setLogPreviewDrawer] = useState<LogPreviewDrawerState>(
    () => ({
      open: false,
      sessionId: null,
      attachment: null,
    })
  );

  useEffect(() => {
    activeSessionIdRef.current = activeSessionId;
    sseMessageArrivalTimeRef.current.clear();
    sseTerminalRunStateRef.current = null;
    setReviewingApprovalsByKey(clearReviewingApprovals);
    setLogPreviewDrawer((prev) =>
      prev.open ? { open: false, sessionId: null, attachment: null } : prev
    );
  }, [activeSessionId]);

  const activeSession = useMemo(
    () =>
      sessions.find((s) => s.id === activeSessionId) ??
      (detachedActiveSession?.id === activeSessionId
        ? detachedActiveSession
        : null),
    [sessions, activeSessionId, detachedActiveSession]
  );

  const activeFilterCount = useMemo(
    () => countActiveSessionFilters(sessionFilters),
    [sessionFilters]
  );

  const syncUrlParams = useCallback(
    (
      next: {
        sessionId: string | null;
        msgId?: string | null;
        execId?: string | null;
      },
      options?: { replace?: boolean }
    ) => {
      const nextParams = buildWorkbenchSearchParams(
        searchParamsRef.current,
        next
      );
      const nextStr = nextParams.toString();
      if (nextStr === searchParamsRef.current.toString()) {
        return;
      }
      lastSyncedSearchRef.current = nextStr;
      setSearchParamsRef.current(nextParams, { replace: options?.replace ?? true });
    },
    []
  );

  const patchSessionMetadata = useCallback(
    (
      sessionId: string,
      updater: (item: WorkbenchSessionItem) => WorkbenchSessionItem
    ) => {
      setSessions((prev) => {
        let changed = false;
        const next = prev.map((s) => {
          if (s.id !== sessionId) return s;
          changed = true;
          return updater(s);
        });
        return changed ? next : prev;
      });
      setDetachedActiveSession((prev) =>
        prev && prev.id === sessionId ? updater(prev) : prev
      );
    },
    []
  );

  // Revision Patch #3: When user sends or receives new activity on a detached
  // (out-of-page) active session while no sidebar filters are active, promote it
  // to the top of the sidebar list (deduped) and clear detachedActiveSession.
  const promoteDetachedActiveIfUnfiltered = useCallback(
    (
      sessionId: string,
      patch?: Partial<Pick<WorkbenchSessionItem, "updatedAt" | "title">>
    ) => {
      const detached = detachedActiveSessionRef.current;
      if (!detached || detached.id !== sessionId) {
        return;
      }
      if (countActiveSessionFilters(sessionFiltersRef.current) > 0) {
        setDetachedActiveSession((prev) =>
          prev && prev.id === sessionId
            ? {
                ...prev,
                ...patch,
                updatedAt: patch?.updatedAt ?? new Date().toISOString(),
              }
            : prev
        );
        return;
      }
      const promoted: WorkbenchSessionItem = {
        ...detached,
        ...patch,
        updatedAt: patch?.updatedAt ?? new Date().toISOString(),
      };
      detachedActiveSessionRef.current = null;
      setDetachedActiveSession(null);
      setSessions((prev) => {
        const { next, added } = promoteSessionToTop(prev, promoted);
        if (added) {
          setSessionsTotal((t) => Math.max(next.length, t + 1));
        }
        return next;
      });
    },
    []
  );

  const activeProvider = useMemo(() => {
    const pid = activeSession?.llmProviderId ?? null;
    return (
      providers.find((p) => p.id === pid) ??
      providers.find((p) => p.is_default) ??
      providers[0] ??
      null
    );
  }, [providers, activeSession?.llmProviderId]);

  const supportsVision = activeProvider
    ? Boolean(activeProvider.supports_vision)
    : false;

  const activeDraftKey = activeSessionId ?? PENDING_DRAFT_SESSION_KEY;
  const activeDraftAttachments = useMemo(
    () => draftsBySession[activeDraftKey] ?? [],
    [draftsBySession, activeDraftKey]
  );

  const sessionHasImageMessages = useMemo(
    () =>
      messages.some((m) =>
        (m.attachments ?? []).some((att) => !isLogAttachment(att))
      ),
    [messages]
  );

  // Merge live SSE node telemetry into node catalog (isolated in ?demo=1 mode)
  const mergedNodesMap = useMemo(() => {
    const map: Record<string, NodeDTO> = {};
    for (const node of allNodes) {
      const live = isDemoMode ? undefined : sseNodesById[node.id];
      map[node.id] = live
        ? {
            ...node,
            status: live.status ?? node.status,
            via_relay_node_id:
              live.viaRelayNodeId !== undefined
                ? live.viaRelayNodeId
                : node.via_relay_node_id,
            metrics: live.metrics ?? node.metrics,
            last_heartbeat_at: live.lastHeartbeatAt ?? node.last_heartbeat_at,
          }
        : node;
    }
    return map;
  }, [allNodes, isDemoMode, sseNodesById]);

  const mergedAllNodes = useMemo(
    () => Object.values(mergedNodesMap),
    [mergedNodesMap]
  );

  // Track which nodes currently have a running command
  const runningNodeIds = useMemo(() => {
    const set = new Set<string>();
    for (const card of toolCards) {
      if (isSkillLoadCard(card) || isLogInspectCard(card)) continue;
      if (isSubagentRunCard(card)) {
        if (card.subagentRun?.status === "running") {
          for (const nid of card.subagentRun.nodeIds) {
            if (nid) set.add(nid);
          }
          if (card.subagentRun.latestNodeId) {
            set.add(card.subagentRun.latestNodeId);
          }
        }
        continue;
      }
      if (card.status === "running" && card.nodeId) {
        set.add(card.nodeId);
      }
    }
    return set;
  }, [toolCards]);

  // Normalized bound nodes for the active session
  const boundNodes = useMemo<WorkbenchNode[]>(() => {
    return sessionBindings.map((binding, idx) => {
      const catalog = mergedNodesMap[binding.node_id] ?? binding.node;
      const rawStatus = catalog?.status ?? binding.status ?? "offline";
      const status: NodeAvailability =
        rawStatus === "online" && runningNodeIds.has(binding.node_id)
          ? "running"
          : rawStatus;
      const viaRelayId =
        catalog?.via_relay_node_id ?? binding.via_relay_node_id ?? null;
      const relayNode = viaRelayId ? mergedNodesMap[viaRelayId] : undefined;

      return {
        nodeId: binding.node_id,
        name: catalog?.name || binding.name || binding.node_id,
        status,
        rawStatus,
        connectMode: catalog?.connect_mode || binding.connect_mode || "direct",
        viaRelayNodeId: viaRelayId,
        viaRelayNodeName: relayNode?.name || viaRelayId || undefined,
        relayListenAddr: catalog?.relay_listen_addr,
        internalIp: catalog?.internal_ip,
        publicIp: catalog?.public_ip,
        osInfo: catalog?.os_info,
        tags: catalog?.tags ?? [],
        nodeContext: catalog?.node_context ?? "",
        metrics: extractMetrics(catalog?.metrics),
        colorToken:
          binding.color_token ||
          NODE_COLOR_TOKENS[idx % NODE_COLOR_TOKENS.length],
        addedAt: binding.added_at,
      };
    });
  }, [sessionBindings, mergedNodesMap, runningNodeIds]);

  const boundNodeById = useMemo(() => {
    const map: Record<string, WorkbenchNode> = {};
    for (const n of boundNodes) {
      map[n.nodeId] = n;
    }
    return map;
  }, [boundNodes]);

  // Pending approvals in current session (SSOT derived directly from toolCards)
  const pendingApprovalCards = useMemo(
    () =>
      toolCards.filter(
        (c) =>
          !isSkillLoadCard(c) &&
          !isSubagentRunCard(c) &&
          !isLogInspectCard(c) &&
          c.status === "pending"
      ),
    [toolCards]
  );

  const pendingApprovals = useMemo<PendingApprovalItem[]>(
    () =>
      selectPendingSessionApprovals(activeSessionId, toolCards, {
        nodeById: boundNodeById,
      }),
    [activeSessionId, toolCards, boundNodeById]
  );

  // Keep global nav workbench pending badge in sync in demo mode
  useEffect(() => {
    if (isDemoMode) {
      useSSEStore.getState().setNavigationBadges({
        pendingApprovalsCount: pendingApprovalCards.length,
        hasLLMProvider: providers.length > 0,
      });
    }
  }, [isDemoMode, pendingApprovalCards.length, providers.length]);

  // Auto-mode remaining countdown (ticks every 1s while active, calibrated with serverClockOffsetMs)
  const autoModeRemainingSec = useMemo(
    () =>
      computeAutoModeRemainingSec(autoModeUntil, nowMs, serverClockOffsetMs),
    [autoModeUntil, nowMs, serverClockOffsetMs]
  );

  const isAutoModeActive = autoModeRemainingSec > 0;
  isAutoModeActiveRef.current = isAutoModeActive;

  // L-03: Never expose lingering reviewing indicators once auto-mode is inactive.
  const effectiveReviewingApprovalsByKey = useMemo(
    () =>
      resolveEffectiveReviewingApprovals(
        reviewingApprovalsByKey,
        isAutoModeActive
      ),
    [reviewingApprovalsByKey, isAutoModeActive]
  );

  const reviewingApprovals = useMemo<ReviewingApprovalItem[]>(
    () => Object.values(effectiveReviewingApprovalsByKey),
    [effectiveReviewingApprovalsByKey]
  );

  useEffect(() => {
    if (!autoModeUntil) return undefined;
    setNowMs(Date.now());
    const timer = setInterval(() => {
      setNowMs(Date.now());
    }, 1000);
    return () => clearInterval(timer);
  }, [autoModeUntil]);

  // Automatically close auto-mode & append system divider when countdown hits 0
  useEffect(() => {
    if (!autoModeUntil || autoModeRemainingSec > 0) return;
    if (autoExpiredHandledRef.current === autoModeUntil) return;
    autoExpiredHandledRef.current = autoModeUntil;

    const expiredLevelMeta = getAutoModeLevelMeta(autoModeLevel);
    setAutoModeUntil(null);
    setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
    setReviewingApprovalsByKey(clearReviewingApprovals);
    patchSessionMetadata(activeSessionId || "", (s) => ({
      ...s,
      autoModeUntil: null,
      autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
    }));
    setMessages((prev) => [
      ...prev,
      {
        id: `sys-auto-exp-${Date.now()}`,
        session_id: activeSessionId || "",
        role: "system",
        content: `— ${expiredLevelMeta.label}已到期自动关闭 —`,
        created_at: new Date().toISOString(),
      },
    ]);
  }, [
    autoModeUntil,
    autoModeRemainingSec,
    autoModeLevel,
    activeSessionId,
    patchSessionMetadata,
  ]);

  // Bounded post-turn title reconciliation: if a session still holds the default
  // placeholder title after reaching a naming boundary (run_completed, approval_required,
  // step_limit_reached, run_aborted) and the async SSE session_title_updated frame was
  // lost in transit (e.g. proxy hiccup or switch gap), perform at most 2 lightweight
  // checks and cancel immediately as soon as SSE delivers the title.
  const titleReconcileTimersRef = useRef<
    Map<string, Array<ReturnType<typeof setTimeout>>>
  >(new Map());

  const cancelTitleReconcile = useCallback((sessionId: string) => {
    const timers = titleReconcileTimersRef.current.get(sessionId);
    if (!timers) return;
    for (const timer of timers) {
      clearTimeout(timer);
    }
    titleReconcileTimersRef.current.delete(sessionId);
  }, []);

  const scheduleTitleReconcile = useCallback(
    (sessionId: string | null | undefined) => {
      if (isDemoMode || !sessionId) return;
      const target =
        sessionsRef.current.find((s) => s.id === sessionId) ??
        (detachedActiveSessionRef.current?.id === sessionId
          ? detachedActiveSessionRef.current
          : null);
      if (!isDefaultTitledSession(target)) {
        cancelTitleReconcile(sessionId);
        return;
      }
      if (titleReconcileTimersRef.current.has(sessionId)) {
        return;
      }

      const delaysMs = [3500, 10000];
      const timers: Array<ReturnType<typeof setTimeout>> = [];
      delaysMs.forEach((delay, idx) => {
        const timer = setTimeout(() => {
          const current =
            sessionsRef.current.find((s) => s.id === sessionId) ??
            (detachedActiveSessionRef.current?.id === sessionId
              ? detachedActiveSessionRef.current
              : null);
          if (!isDefaultTitledSession(current)) {
            cancelTitleReconcile(sessionId);
            return;
          }
          void api.sessions
            .get(sessionId)
            .then((detail) => {
              const s = detail?.session;
              if (!s?.title) return;
              if (
                s.title_source === "auto" ||
                s.title_source === "manual" ||
                (s.title.trim() !== "" && s.title.trim() !== "新排障会话")
              ) {
                const patchEvt = {
                  session_id: s.id,
                  title: s.title,
                  title_source: s.title_source ?? ("auto" as const),
                  updated_at: s.updated_at,
                };
                useSSEStore.getState().recordSessionTitle(patchEvt);
                setSessions((prev) => applySessionTitleUpdate(prev, patchEvt));
                setDetachedActiveSession((prev) => {
                  if (!prev || prev.id !== s.id) return prev;
                  const updated = applySessionTitleUpdate([prev], patchEvt);
                  return updated[0] ?? prev;
                });
                cancelTitleReconcile(sessionId);
              }
            })
            .catch(() => {
              // Silent best-effort reconciliation.
            })
            .finally(() => {
              if (idx === delaysMs.length - 1) {
                titleReconcileTimersRef.current.delete(sessionId);
              }
            });
        }, delay);
        timers.push(timer);
      });
      titleReconcileTimersRef.current.set(sessionId, timers);
    },
    [cancelTitleReconcile, isDemoMode]
  );

  useEffect(() => {
    const timersMap = titleReconcileTimersRef.current;
    return () => {
      for (const timers of timersMap.values()) {
        for (const timer of timers) {
          clearTimeout(timer);
        }
      }
      timersMap.clear();
    };
  }, []);

  // Load session detail from real backend API
  const loadSessionDetail = useCallback(
    async (
      sessionId: string,
      options?: {
        preserveStoppedRunState?: boolean;
        silent?: boolean;
        preserveStreamingDraft?: boolean;
      }
    ): Promise<"ok" | "not_found" | "error" | "aborted"> => {
      if (isDemoMode && demoRef.current) {
        clearDemoStreamTimers();
        const ds = demoRef.current;
        const sess = ds.sessions.find((s) => s.id === sessionId);
        const liveSess = sessionsRef.current.find((s) => s.id === sessionId);
        if (!sess && !liveSess) {
          return "not_found";
        }
        setSessionBindings(ds.sessionNodesBySession[sessionId] ?? []);
        setMessages(
          (ds.messagesBySession[sessionId] ?? []).map(normalizeWorkbenchMessage)
        );
        const skillCards = extractSkillToolCardsFromMessages(
          ds.messagesBySession[sessionId] ?? [],
          sessionId
        );
        const subagentCards = extractSubagentToolCardsFromMessages(
          ds.messagesBySession[sessionId] ?? [],
          sessionId
        );
        const logInspectCards = extractLogInspectToolCardsFromMessages(
          ds.messagesBySession[sessionId] ?? [],
          sessionId
        );
        const execCards = (ds.executionsBySession[sessionId] ?? []).map(
          (exec) => executionToToolCard(exec)
        );
        const approvalCards = (ds.approvalsBySession[sessionId] ?? []).map(
          approvalToToolCard
        );
        setToolCards([
          ...skillCards,
          ...subagentCards,
          ...logInspectCards,
          ...execCards,
          ...approvalCards,
        ]);
        const demoUntil = sess?.auto_mode_until ?? liveSess?.autoModeUntil ?? null;
        const demoLevel = normalizeAutoModeLevel(
          sess?.auto_mode_level ?? liveSess?.autoModeLevel
        );
        setNowMs(Date.now());
        setAutoModeUntil(demoUntil);
        setAutoModeLevel(demoUntil ? demoLevel : DEFAULT_AUTO_MODE_LEVEL);
        setReviewingApprovalsByKey(clearReviewingApprovals);
        setStepLimit(
          ds.stepLimitBySession[sessionId] ?? {
            reached: false,
            stepsUsed: 0,
            maxSteps: 15,
          }
        );
        resetStreamingDraft(null);
        setIsRunning(false);
        setLoadedSessionId(sessionId);
        return "ok";
      }

      if (!options?.silent) {
        setSessionLoading(true);
      }
      detailAbortRef.current?.abort();
      const controller = new AbortController();
      detailAbortRef.current = controller;
      const seq = ++loadSeqRef.current;
      const requestStartedAtMs = Date.now();
      try {
        const detail = await api.sessions.get(sessionId, controller.signal);
        if (
          loadSeqRef.current !== seq ||
          (activeSessionIdRef.current !== null &&
            activeSessionIdRef.current !== sessionId)
        ) {
          return "aborted";
        }
        setSessionBindings(
          (detail.nodes ?? detail.session.nodes ?? []) as BackendSessionNodeBinding[]
        );
        const loadedMessages = (detail.messages ?? []).map(normalizeWorkbenchMessage);
        setMessages((prev) =>
          mergeLoadedMessages(prev, loadedMessages, sessionId, {
            requestStartedAtMs,
            sseArrivalTimeByMessageId: sseMessageArrivalTimeRef.current,
          })
        );

        const parsedServerTime = detail.server_time
          ? Date.parse(detail.server_time)
          : Number.NaN;
        const loadNowMs = Date.now();
        setNowMs(loadNowMs);
        if (detail.server_time) {
          setServerClockOffsetMs(
            computeServerClockOffsetMs(detail.server_time, loadNowMs)
          );
        }
        const anchorOptions = {
          nowMs: loadNowMs,
          serverTimeMs: Number.isFinite(parsedServerTime)
            ? parsedServerTime
            : undefined,
        };
        const skillCards = extractSkillToolCardsFromMessages(
          loadedMessages,
          sessionId
        );
        const subagentCards = extractSubagentToolCardsFromMessages(
          loadedMessages,
          sessionId
        );
        const logInspectCards = extractLogInspectToolCardsFromMessages(
          loadedMessages,
          sessionId
        );
        const execCards = (detail.executions ?? []).map((exec) =>
          executionToToolCard(exec, anchorOptions)
        );
        const execTaskIds = new Set(execCards.map((c) => c.taskId));
        const approvalCards = (detail.pending_approvals ?? [])
          .filter((a) => !execTaskIds.has(a.task_id))
          .map(approvalToToolCard);

        const loadedCards = [
          ...skillCards,
          ...subagentCards,
          ...logInspectCards,
          ...execCards,
          ...approvalCards,
        ];
        setToolCards((prev) =>
          mergeLoadedToolCards(prev, loadedCards, sessionId, {
            requestStartedAtMs,
            sseMutationTimeByTaskId: sseTaskMutationTimeRef.current,
          })
        );

        const backendIsRunning = Boolean(
          detail.is_running ?? detail.session?.is_running ?? false
        );
        const lastRunUpdate = sseRunStateUpdatedAtRef.current;
        const sseChangedRunDuringLoad =
          lastRunUpdate !== null &&
          lastRunUpdate.sessionId === sessionId &&
          lastRunUpdate.at >= requestStartedAtMs;
        if (!sseChangedRunDuringLoad) {
          if (options?.preserveStoppedRunState && backendIsRunning) {
            // Avoid flipping isRunning back to true during the sub-ms window
            // between run_completed/run_aborted emission and backend run cleanup.
            setIsRunning(false);
          } else {
            setIsRunning(backendIsRunning);
          }
        }

        const loadedUntil = detail.session.auto_mode_until ?? null;
        const loadedLevel = loadedUntil
          ? normalizeAutoModeLevel(detail.session.auto_mode_level)
          : DEFAULT_AUTO_MODE_LEVEL;
        if (
          shouldApplyLoadedAutoModeSnapshot({
            sessionId,
            requestStartedAtMs,
            lastSseAutoModeUpdate: sseAutoModeUpdatedAtRef.current,
          })
        ) {
          setAutoModeUntil(loadedUntil);
          setAutoModeLevel(loadedLevel);
          setReviewingApprovalsByKey(clearReviewingApprovals);
          autoExpiredHandledRef.current = null;
        }
        if (!(options?.preserveStreamingDraft && backendIsRunning)) {
          setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
          resetStreamingDraft(null);
        }
        const normalizedLoaded = applyKnownSessionTitle(
          normalizeSessionItem(detail.session),
          useSSEStore.getState().sessionTitlesById
        );
        if (!isDefaultTitledSession(normalizedLoaded)) {
          cancelTitleReconcile(sessionId);
        }
        const inSidebar = sessionsRef.current.some((s) => s.id === sessionId);
        if (inSidebar) {
          setSessions((prev) =>
            prev.map((s) =>
              s.id === sessionId
                ? mergeLoadedSessionTitle(s, normalizedLoaded)
                : s
            )
          );
          if (detachedActiveSessionRef.current?.id === sessionId) {
            detachedActiveSessionRef.current = null;
            setDetachedActiveSession(null);
          }
        } else {
          const mergedDetached =
            detachedActiveSessionRef.current?.id === sessionId
              ? mergeLoadedSessionTitle(
                  detachedActiveSessionRef.current,
                  normalizedLoaded
                )
              : normalizedLoaded;
          detachedActiveSessionRef.current = mergedDetached;
          setDetachedActiveSession(mergedDetached);
        }
        setLoadedSessionId(sessionId);
        setError(null);
        return "ok";
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return "aborted";
        }
        if (loadSeqRef.current !== seq) {
          return "aborted";
        }
        if (err instanceof APIError && err.status === 404) {
          return "not_found";
        }
        setError(
          err instanceof Error ? err.message : "加载会话详情失败，请稍后重试"
        );
        return "error";
      } finally {
        if (detailAbortRef.current === controller) {
          detailAbortRef.current = null;
        }
        if (!options?.silent && loadSeqRef.current === seq) {
          setSessionLoading(false);
        }
      }
    },
    [cancelTitleReconcile, clearDemoStreamTimers, isDemoMode, resetStreamingDraft]
  );

  const buildListQueryFromFilters = useCallback(
    (
      filters: SessionListFilterState,
      offset: number,
      limitOverride?: number
    ): ListSessionsQuery => {
      const timeRange = resolveTimePresetRange(
        filters.timePreset,
        filters.customFrom,
        filters.customTo
      );
      return {
        q: filters.q.trim() || undefined,
        node_id: filters.nodeId.trim() || undefined,
        from: timeRange.from,
        to: timeRange.to,
        has_pending_approvals: filters.onlyPendingApprovals ? true : undefined,
        limit: limitOverride ?? SESSION_PAGE_SIZE,
        offset,
      };
    },
    []
  );

  const fetchSessionsPage = useCallback(
    async (
      filters: SessionListFilterState,
      options?: {
        offset?: number;
        append?: boolean;
        silent?: boolean;
        limit?: number;
      }
    ) => {
      const append = Boolean(options?.append);
      const silent = Boolean(options?.silent);
      const offset = options?.offset ?? (append ? sessionsRef.current.length : 0);
      const query = buildListQueryFromFilters(filters, offset, options?.limit);

      if (isDemoMode && demoRef.current) {
        const res = filterDemoSessions(demoRef.current, query);
        const normalized = (res.sessions ?? []).map(normalizeSessionItem);
        const knownTitles = useSSEStore.getState().sessionTitlesById;
        const prevDetached = detachedActiveSessionRef.current;
        const mergedNormalized = mergeLoadedSessionListTitles(
          sessionsRef.current,
          normalized,
          { extraExisting: prevDetached, knownTitles }
        );
        if (!append) {
          const nextDetached = resolveDetachedActiveOnListReplace(
            activeSessionIdRef.current,
            sessionsRef.current,
            prevDetached,
            mergedNormalized
          );
          detachedActiveSessionRef.current = nextDetached;
          setDetachedActiveSession(nextDetached);
        }
        setSessions((prev) => {
          const merged = mergeLoadedSessionListTitles(prev, normalized, {
            extraExisting: prevDetached,
            knownTitles,
          });
          return append ? mergeUniqueSessions(prev, merged) : merged;
        });
        setSessionsTotal(res.total ?? normalized.length);
        setSessionsHasMore(Boolean(res.has_more));
        return;
      }

      const coordinator = listFetchCoordinatorRef.current;
      const { seq, controller } = coordinator.begin({ append, silent });

      try {
        const res = await api.sessions.list(query, controller.signal);
        if (!coordinator.isLatest(seq)) return;
        const normalized = (res.sessions ?? []).map(normalizeSessionItem);
        const knownTitles = useSSEStore.getState().sessionTitlesById;
        const prevDetached = detachedActiveSessionRef.current;
        const mergedNormalized = mergeLoadedSessionListTitles(
          sessionsRef.current,
          normalized,
          { extraExisting: prevDetached, knownTitles }
        );
        if (!append) {
          const nextDetached = resolveDetachedActiveOnListReplace(
            activeSessionIdRef.current,
            sessionsRef.current,
            prevDetached,
            mergedNormalized
          );
          detachedActiveSessionRef.current = nextDetached;
          setDetachedActiveSession(nextDetached);
        }
        setSessions((prev) => {
          const merged = mergeLoadedSessionListTitles(prev, normalized, {
            extraExisting: prevDetached,
            knownTitles,
          });
          return append ? mergeUniqueSessions(prev, merged) : merged;
        });
        const total =
          typeof res.total === "number" ? res.total : normalized.length;
        setSessionsTotal(total);
        setSessionsHasMore(
          typeof res.has_more === "boolean"
            ? res.has_more
            : offset + normalized.length < total
        );
        const currentDetached = detachedActiveSessionRef.current;
        if (
          currentDetached &&
          normalized.some((s) => s.id === currentDetached.id)
        ) {
          detachedActiveSessionRef.current = null;
          setDetachedActiveSession(null);
        }
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (!coordinator.isLatest(seq)) return;
        if (!silent) {
          setError(err instanceof Error ? err.message : "加载排障会话列表失败");
        }
      } finally {
        coordinator.finish(seq, controller);
      }
    },
    [buildListQueryFromFilters, isDemoMode]
  );

  const updateSessionFilters = useCallback(
    (patch: Partial<SessionListFilterState>) => {
      const next: SessionListFilterState = {
        ...sessionFiltersRef.current,
        ...patch,
      };
      sessionFiltersRef.current = next;
      setSessionFilters(next);
      void fetchSessionsPage(next, { offset: 0, append: false });
    },
    [fetchSessionsPage]
  );

  const resetSessionFilters = useCallback(() => {
    const next: SessionListFilterState = { ...DEFAULT_SESSION_LIST_FILTERS };
    sessionFiltersRef.current = next;
    setSessionFilters(next);
    void fetchSessionsPage(next, { offset: 0, append: false });
  }, [fetchSessionsPage]);

  const loadMoreSessions = useCallback(() => {
    if (sessionsLoadingMore || sessionsLoadingList || !sessionsHasMore) {
      return;
    }
    void fetchSessionsPage(sessionFiltersRef.current, {
      offset: sessionsRef.current.length,
      append: true,
    });
  }, [fetchSessionsPage, sessionsHasMore, sessionsLoadingList, sessionsLoadingMore]);

  // Initial bootstrap (decoupled from searchParams so setSearchParams never retriggers bootstrap!)
  const bootstrap = useCallback(async () => {
    const modeKey: "demo" | "real" = isDemoMode ? "demo" : "real";
    if (bootstrappedModeRef.current === modeKey) {
      return;
    }
    bootstrappedModeRef.current = modeKey;
    const parsedInitial = parseDeepLinkFromSearchParams(
      initialSearchParamsRef.current
    );

    if (isDemoMode && demoRef.current) {
      const ds = demoRef.current;
      const requested = parsedInitial.sessionId;
      let targetSessionId = ds.activeSessionId;
      if (requested) {
        if (ds.sessions.some((s) => s.id === requested)) {
          targetSessionId = requested;
        } else {
          showToast("目标会话不存在或已被删除", "warning");
          syncUrlParams({ sessionId: targetSessionId }, { replace: true });
        }
      }
      activeSessionIdRef.current = targetSessionId;
      setActiveSessionId(targetSessionId);
      await loadSessionDetail(targetSessionId);
      if (parsedInitial.target && (!requested || targetSessionId === requested)) {
        const nonce = ++deepLinkNonceRef.current;
        setPendingDeepLink(
          createDeepLinkTargetFromParsed(
            targetSessionId,
            parsedInitial.target,
            nonce
          )
        );
      }
      setLoading(false);
      bootstrappedRef.current = true;
      return;
    }

    setLoading(true);
    setError(null);
    try {
      const [nodesRes, providersRes, sessionsRes] = await Promise.allSettled([
        api.nodes.list(),
        api.settings.listLLMProviders(),
        api.sessions.list({ limit: SESSION_PAGE_SIZE, offset: 0 }),
      ]);

      if (nodesRes.status === "fulfilled" && nodesRes.value) {
        setAllNodes(nodesRes.value.nodes ?? []);
      }
      if (providersRes.status === "fulfilled" && providersRes.value) {
        setProviders(providersRes.value.providers ?? []);
      }
      if (sessionsRes.status === "fulfilled" && sessionsRes.value) {
        const rawList = (sessionsRes.value.sessions ?? []).map(normalizeSessionItem);
        const list = mergeLoadedSessionListTitles([], rawList, {
          knownTitles: useSSEStore.getState().sessionTitlesById,
        });
        const total =
          typeof sessionsRes.value.total === "number"
            ? sessionsRes.value.total
            : list.length;
        setSessions((prev) =>
          mergeLoadedSessionListTitles(prev, list, {
            knownTitles: useSSEStore.getState().sessionTitlesById,
          })
        );
        setSessionsTotal(total);
        setSessionsHasMore(
          typeof sessionsRes.value.has_more === "boolean"
            ? sessionsRes.value.has_more
            : list.length < total
        );

        const requestedSession = parsedInitial.sessionId;
        const fallbackId = list[0]?.id || null;
        const targetId = requestedSession || fallbackId;
        activeSessionIdRef.current = targetId;
        setActiveSessionId(targetId);

        if (targetId) {
          const outcome = await loadSessionDetail(targetId);
          if (outcome === "not_found" && requestedSession) {
            showToast("目标会话不存在或已被删除", "warning");
            syncUrlParams({ sessionId: fallbackId }, { replace: true });
            activeSessionIdRef.current = fallbackId;
            setActiveSessionId(fallbackId);
            if (fallbackId) {
              await loadSessionDetail(fallbackId);
            }
          } else if (outcome === "ok" && parsedInitial.target) {
            const nonce = ++deepLinkNonceRef.current;
            setPendingDeepLink(
              createDeepLinkTargetFromParsed(
                targetId,
                parsedInitial.target,
                nonce
              )
            );
          }
        }
      } else {
        setError("加载排障会话列表失败");
      }
    } finally {
      setLoading(false);
      bootstrappedRef.current = true;
    }
  }, [isDemoMode, loadSessionDetail, showToast, syncUrlParams]);

  useEffect(() => {
    void bootstrap();
  }, [bootstrap]);

  // React to browser Back/Forward navigation on URL search params
  const searchParamsString = searchParams.toString();
  useEffect(() => {
    if (!bootstrappedRef.current) return;
    if (searchParamsString === lastSyncedSearchRef.current) return;
    lastSyncedSearchRef.current = searchParamsString;

    const parsed = parseDeepLinkFromSearchParams(
      new URLSearchParams(searchParamsString)
    );
    if (!parsed.sessionId) return;

    const targetSessionId = parsed.sessionId;
    if (parsed.target) {
      const nonce = ++deepLinkNonceRef.current;
      setPendingDeepLink(
        createDeepLinkTargetFromParsed(targetSessionId, parsed.target, nonce)
      );
    } else {
      setPendingDeepLink(null);
    }

    if (targetSessionId !== activeSessionIdRef.current) {
      activeSessionIdRef.current = targetSessionId;
      setActiveSessionId(targetSessionId);
      setReasoningExpandedById({});
      void loadSessionDetail(targetSessionId).then((outcome) => {
        if (outcome === "not_found") {
          setPendingDeepLink(null);
          showToast("目标会话不存在或已被删除", "warning");
        }
      });
    }
  }, [loadSessionDetail, searchParamsString, showToast]);

  // Bind SSE subscription to active session cleanly via unified sseStore.
  // Keep unmount cleanup separate from [activeSessionId] so switching A -> B
  // performs a single switchSession(B) instead of double teardown (null -> B).
  useEffect(() => {
    if (isDemoMode) return;
    useSSEStore.getState().switchSession(activeSessionId);
  }, [activeSessionId, isDemoMode]);

  useEffect(() => {
    if (isDemoMode) return undefined;
    return () => {
      useSSEStore.getState().switchSession(null);
    };
  }, [isDemoMode]);

  // BUG-02: Rehydrate active session detail + pending approvals safely whenever SSE
  // reconnects (connectedSeq advances) or server flags resync_required (queue overflow / gap).
  const sseConnectedSeq = useSSEStore((s) => s.connectedSeq);
  const sseResyncSeq = useSSEStore((s) => s.resyncSeq);
  const lastResyncConnectedSeqRef = useRef(sseConnectedSeq);
  const lastResyncGapSeqRef = useRef(sseResyncSeq);

  useEffect(() => {
    if (isDemoMode) return;
    const connectedAdvanced =
      sseConnectedSeq > 0 && sseConnectedSeq !== lastResyncConnectedSeqRef.current;
    const resyncAdvanced =
      sseResyncSeq > 0 && sseResyncSeq !== lastResyncGapSeqRef.current;

    lastResyncConnectedSeqRef.current = sseConnectedSeq;
    lastResyncGapSeqRef.current = sseResyncSeq;

    const shouldRefreshSidebar =
      resyncAdvanced ||
      (connectedAdvanced &&
        (hasDefaultTitledSession(sessionsRef.current) ||
          isDefaultTitledSession(detachedActiveSessionRef.current)));
    if (shouldRefreshSidebar) {
      const resyncLimit = Math.min(
        200,
        Math.max(SESSION_PAGE_SIZE, sessionsRef.current.length)
      );
      void fetchSessionsPage(sessionFiltersRef.current, {
        offset: 0,
        append: false,
        silent: true,
        limit: resyncLimit,
      });
    }

    if (!activeSessionId) return;
    if (resyncAdvanced) {
      void loadSessionDetail(activeSessionId, {
        silent: true,
        preserveStreamingDraft: true,
        preserveStoppedRunState: true,
      });
      return;
    }
    if (connectedAdvanced && loadedSessionId === activeSessionId) {
      void loadSessionDetail(activeSessionId, {
        silent: true,
        preserveStreamingDraft: true,
        preserveStoppedRunState: true,
      });
    }
  }, [
    activeSessionId,
    fetchSessionsPage,
    isDemoMode,
    loadSessionDetail,
    loadedSessionId,
    sseConnectedSeq,
    sseResyncSeq,
  ]);

  // Subscribe to AI & command streaming events for active session
  useEffect(() => {
    if (isDemoMode) return undefined;

    const unsubscribe = useSSEStore.getState().subscribeAIEvent((evt: SSEAIEventPayload) => {
      if (evt.type === "session_title_updated") {
        if (evt.session_id) {
          cancelTitleReconcile(evt.session_id);
        }
        setSessions((prev) => applySessionTitleUpdate(prev, evt));
        setDetachedActiveSession((prev) => {
          if (!prev || prev.id !== evt.session_id) return prev;
          const updated = applySessionTitleUpdate([prev], evt);
          return updated[0] ?? prev;
        });
        return;
      }

      if (!activeSessionId || (evt.session_id && evt.session_id !== activeSessionId)) {
        return;
      }

      switch (evt.type) {
        case "run_started": {
          sseTerminalRunStateRef.current = null;
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: Date.now(),
          };
          setIsRunning(true);
          setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
          setReasoningExpandedById((prev) =>
            clearStreamingReasoningExpanded(prev)
          );
          resetStreamingDraft({
            content: "",
            reasoning: "",
            createdAt: evt.timestamp || new Date().toISOString(),
          });
          break;
        }
        case "assistant_delta": {
          // R-10: Do not let a stale/delayed delta flip an already-terminated run
          // back to isRunning=true before a new run_started arrives.
          if (
            sseTerminalRunStateRef.current !== null &&
            sseTerminalRunStateRef.current.sessionId === activeSessionId
          ) {
            break;
          }
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: Date.now(),
          };
          setIsRunning(true);
          enqueueDelta(
            evt.delta?.content ?? "",
            evt.delta?.reasoning_content ?? ""
          );
          break;
        }
        case "assistant_message": {
          const prevDraft = flushPendingDelta();
          resetStreamingDraft(null);
          const resolvedReasoning =
            typeof evt.reasoning_content === "string"
              ? evt.reasoning_content
              : (prevDraft?.reasoning ?? "");
          const hasContent = Boolean(evt.content?.trim());
          const hasReasoning = Boolean(resolvedReasoning.trim());
          if (hasContent || hasReasoning) {
            const msgId = evt.message_id || `msg-ai-${Date.now()}`;
            sseMessageArrivalTimeRef.current.set(msgId, Date.now());
            setReasoningExpandedById((prev) =>
              promoteStreamingReasoningExpanded(prev, msgId)
            );
            setMessages((prev) => {
              if (prev.some((m) => m.id === msgId)) return prev;
              return [
                ...prev,
                normalizeWorkbenchMessage({
                  id: msgId,
                  session_id: activeSessionId,
                  role: "assistant",
                  content: evt.content || "",
                  reasoning_content: hasReasoning
                    ? resolvedReasoning
                    : undefined,
                  created_at: evt.timestamp || new Date().toISOString(),
                }),
              ];
            });
            promoteDetachedActiveIfUnfiltered(activeSessionId, {
              updatedAt: evt.timestamp || new Date().toISOString(),
            });
          } else {
            setReasoningExpandedById((prev) =>
              clearStreamingReasoningExpanded(prev)
            );
          }
          break;
        }
        case "approval_reviewing": {
          // L-03: Ignore late reviewing frames when auto-mode is already inactive.
          if (!isAutoModeActiveRef.current) {
            break;
          }
          setReviewingApprovalsByKey((prev) =>
            upsertReviewingApproval(prev, activeSessionId, evt)
          );
          break;
        }
        case "approval_required": {
          const mergedApproval = evt.approval
            ? mergeApprovalRequiredPayload(evt.approval, evt)
            : null;
          setReviewingApprovalsByKey((prev) =>
            removeReviewingApproval(prev, {
              taskId: mergedApproval?.task_id ?? evt.task_id,
              toolCallId: mergedApproval?.tool_call_id ?? evt.tool_call_id,
            })
          );
          if (mergedApproval) {
            const card = approvalToToolCard(mergedApproval);
            sseTaskMutationTimeRef.current.set(card.taskId, Date.now());
            let addedPending = false;
            setToolCards((prev) => {
              const existing = prev.find((c) => c.taskId === card.taskId);
              if (existing) {
                // In-place Upsert/Merge for B2 pending re-evaluation updates:
                // keep stable identity/timestamps while updating review & block provenance.
                return prev.map((c) =>
                  c.taskId === card.taskId
                    ? {
                        ...c,
                        toolCallId: card.toolCallId ?? c.toolCallId,
                        nodeId: card.nodeId || c.nodeId,
                        originalCommand: card.originalCommand || c.originalCommand,
                        finalCommand: card.finalCommand || c.finalCommand,
                        reason: card.reason ?? c.reason,
                        riskLevel: card.riskLevel || c.riskLevel,
                        ruleId: card.ruleId ?? c.ruleId,
                        riskReason: card.riskReason ?? c.riskReason,
                        expiresAt: card.expiresAt ?? c.expiresAt,
                        timeoutSec: card.timeoutSec ?? c.timeoutSec,
                        autoApproveBlocked:
                          card.autoApproveBlocked ?? c.autoApproveBlocked,
                        autoApproveBlockCode:
                          card.autoApproveBlockCode ?? c.autoApproveBlockCode,
                        autoApproveBlockReason:
                          card.autoApproveBlockReason ?? c.autoApproveBlockReason,
                        reviewSource: card.reviewSource ?? c.reviewSource,
                        reviewModel: card.reviewModel ?? c.reviewModel,
                        reviewLatencyMs:
                          card.reviewLatencyMs ?? c.reviewLatencyMs,
                      }
                    : c
                );
              }
              addedPending = true;
              return [...prev, card];
            });
            if (addedPending) {
              patchSessionMetadata(activeSessionId, (s) => ({
                ...s,
                pendingApprovalsCount: s.pendingApprovalsCount + 1,
              }));
            }
          }
          scheduleTitleReconcile(activeSessionId);
          break;
        }
        case "approval_resolved": {
          const taskId = evt.task_id ?? evt.approval?.task_id;
          const toolCallId = evt.tool_call_id ?? evt.approval?.tool_call_id;
          setReviewingApprovalsByKey((prev) =>
            removeReviewingApproval(prev, { taskId, toolCallId })
          );
          if (!taskId) break;
          const now = Date.now();
          sseTaskMutationTimeRef.current.set(taskId, now);
          let resolvedPending = false;
          setToolCards((prev) =>
            prev.map((card) => {
              if (card.taskId !== taskId) return card;
              if (card.status === "pending") {
                resolvedPending = true;
              }
              if (evt.action === "reject") {
                return {
                  ...card,
                  status: "rejected",
                  triggerType: evt.trigger_type || "rejected",
                  isPendingApproval: false,
                  rejectReason: evt.content || card.rejectReason,
                  reviewSource: evt.review_source ?? card.reviewSource,
                  reviewDecision: evt.review_decision ?? card.reviewDecision,
                  reviewModel: evt.review_model ?? card.reviewModel,
                  reviewReason: evt.review_reason ?? card.reviewReason,
                  reviewLatencyMs: evt.review_latency_ms ?? card.reviewLatencyMs,
                };
              }
              return {
                ...card,
                status: "running",
                finalCommand: evt.command || card.finalCommand,
                triggerType:
                  evt.trigger_type ||
                  (evt.action === "modify" ? "modified" : "approved"),
                isPendingApproval: false,
                startedAtMs: card.startedAtMs ?? now,
                reviewSource: evt.review_source ?? card.reviewSource,
                reviewDecision: evt.review_decision ?? card.reviewDecision,
                reviewModel: evt.review_model ?? card.reviewModel,
                reviewReason: evt.review_reason ?? card.reviewReason,
                reviewLatencyMs: evt.review_latency_ms ?? card.reviewLatencyMs,
              };
            })
          );
          if (resolvedPending) {
            patchSessionMetadata(activeSessionId, (s) => ({
              ...s,
              pendingApprovalsCount: Math.max(0, s.pendingApprovalsCount - 1),
            }));
          }
          break;
        }
        case "command_start": {
          const taskId = evt.task_id;
          setReviewingApprovalsByKey((prev) =>
            removeReviewingApproval(prev, {
              taskId,
              toolCallId: evt.tool_call_id,
            })
          );
          if (!taskId) break;
          const now = Date.now();
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: now,
          };
          sseTaskMutationTimeRef.current.set(taskId, now);
          setIsRunning(true);
          setToolCards((prev) => {
            const existing = prev.find((c) => c.taskId === taskId);
            if (existing) {
              return prev.map((c) =>
                c.taskId === taskId
                  ? {
                      ...c,
                      toolCallId: evt.tool_call_id ?? c.toolCallId,
                      status: "running",
                      finalCommand: evt.command || c.finalCommand,
                      riskLevel: evt.risk_level || c.riskLevel,
                      triggerType: evt.trigger_type || c.triggerType,
                      startedAtMs: c.startedAtMs ?? now,
                      isPendingApproval: false,
                      reviewSource: evt.review_source ?? c.reviewSource,
                      reviewDecision: evt.review_decision ?? c.reviewDecision,
                      reviewModel: evt.review_model ?? c.reviewModel,
                      reviewReason: evt.review_reason ?? c.reviewReason,
                      reviewLatencyMs:
                        evt.review_latency_ms ?? c.reviewLatencyMs,
                    }
                  : c
              );
            }
            const newCard: ToolCardItem = {
              id: taskId,
              taskId,
              toolCallId: evt.tool_call_id,
              sessionId: activeSessionId,
              messageId: evt.message_id ?? null,
              groupKey: evt.message_id || `live-${evt.timestamp?.slice(0, 19) || now}`,
              nodeId: evt.node_id || "",
              originalCommand: evt.command || "",
              finalCommand: evt.command || "",
              riskLevel: evt.risk_level || "L1",
              triggerType: evt.trigger_type || "l1_auto",
              status: "running",
              exitCode: null,
              outputText: "",
              truncated: false,
              durationMs: 0,
              startedAtMs: now,
              createdAt: evt.timestamp || new Date().toISOString(),
              isPendingApproval: false,
              reviewSource: evt.review_source,
              reviewDecision: evt.review_decision,
              reviewModel: evt.review_model,
              reviewReason: evt.review_reason,
              reviewLatencyMs: evt.review_latency_ms,
            };
            return [...prev, newCard];
          });
          break;
        }
        case "command_stream": {
          const taskId = evt.task_id;
          const chunk = evt.chunk ?? "";
          if (!taskId || !chunk) break;
          const now = Date.now();
          sseTaskMutationTimeRef.current.set(taskId, now);
          setToolCards((prev) =>
            prev.map((card) => {
              if (card.taskId !== taskId) return card;
              return applyCommandStreamCardUpdate(
                card,
                chunk,
                evt.stream,
                appendCappedOutput,
                now
              );
            })
          );
          break;
        }
        case "command_done": {
          const taskId = evt.task_id;
          if (!taskId) break;
          const now = Date.now();
          sseTaskMutationTimeRef.current.set(taskId, now);
          setToolCards((prev) =>
            prev.map((card) => {
              if (card.taskId !== taskId) return card;
              return applyCommandDoneCardUpdate(card, evt, now);
            })
          );
          break;
        }
        case "subagent.progress": {
          // L-04: Strictly require exact active session match (reject missing
          // session_id), verify tool_name when present, and only update
          // isRunning / card state when the sseSubagentProgress reducer actually
          // accepted this frame (not terminal-locked or out-of-order rejected).
          const evtSessionId = (evt.session_id || "").trim();
          if (!evtSessionId || evtSessionId !== activeSessionId) break;
          const evtToolName = (evt.tool_name || "").trim();
          if (evtToolName !== SPAWN_READONLY_SUBAGENT_TOOL_NAME) {
            break;
          }
          const toolCallId = (evt.tool_call_id || "").trim();
          const triageId = (evt.triage_id || "").trim();
          if (!toolCallId && !triageId) break;

          const lastOutcome = useSSEStore.getState().lastSubagentProgressOutcome;
          if (!lastOutcome || !lastOutcome.accepted) {
            break;
          }

          const now = Date.now();
          const cardTaskId = buildSubagentCardTaskId(toolCallId, triageId);
          sseTaskMutationTimeRef.current.set(cardTaskId, now);
          if (lastOutcome.status === "running") {
            sseRunStateUpdatedAtRef.current = {
              sessionId: activeSessionId,
              at: now,
            };
            setIsRunning(true);
          }
          setToolCards((prev) => {
            const idx = prev.findIndex(
              (c) =>
                isSubagentRunCard(c) &&
                (c.taskId === cardTaskId ||
                  (toolCallId && c.subagentRun?.toolCallId === toolCallId) ||
                  (triageId && c.subagentRun?.triageId === triageId))
            );
            const existingCard = idx >= 0 ? prev[idx] : undefined;
            const model = normalizeSubagentLiveEvent(
              evt,
              existingCard?.subagentRun ?? null
            );
            if (!model) return prev;
            const updatedCard = subagentModelToToolCard(model, {
              sessionId: activeSessionId,
              messageId: existingCard?.messageId ?? evt.message_id ?? null,
              groupKey:
                existingCard?.groupKey ||
                evt.message_id ||
                buildSubagentCardTaskId(model.toolCallId, model.triageId),
              createdAt:
                existingCard?.createdAt ||
                evt.timestamp ||
                new Date().toISOString(),
              startedAtMs: existingCard?.startedAtMs ?? now,
            });
            if (idx >= 0) {
              const next = [...prev];
              next[idx] = updatedCard;
              return next;
            }
            return [...prev, updatedCard];
          });
          break;
        }
        case "tool_result": {
          setReviewingApprovalsByKey((prev) =>
            removeReviewingApproval(prev, {
              taskId: evt.task_id,
              toolCallId: evt.tool_call_id,
            })
          );
          if (evt.tool_name === LOAD_SKILL_TOOL_NAME) {
            const card = skillEventToToolCard(evt, activeSessionId);
            if (!card) break;
            sseTaskMutationTimeRef.current.set(card.taskId, Date.now());
            setToolCards((prev) => {
              const idx = prev.findIndex((c) => c.taskId === card.taskId);
              if (idx >= 0) {
                const next = [...prev];
                next[idx] = card;
                return next;
              }
              return [...prev, card];
            });
            break;
          }
          if (evt.tool_name === INSPECT_LOG_ATTACHMENT_TOOL_NAME) {
            const card = logInspectEventToToolCard(evt, activeSessionId);
            if (!card) break;
            sseTaskMutationTimeRef.current.set(card.taskId, Date.now());
            setToolCards((prev) => {
              const idx = prev.findIndex((c) => c.taskId === card.taskId);
              if (idx >= 0) {
                const next = [...prev];
                next[idx] = card;
                return next;
              }
              return [...prev, card];
            });
            break;
          }
          if (evt.tool_name === SPAWN_READONLY_SUBAGENT_TOOL_NAME) {
            const now = Date.now();
            const toolCallId = (evt.tool_call_id || "").trim();
            const triageId = (evt.triage_id || "").trim();
            const cardTaskId = buildSubagentCardTaskId(toolCallId, triageId);
            sseTaskMutationTimeRef.current.set(cardTaskId, now);
            setToolCards((prev) => {
              const idx = prev.findIndex(
                (c) =>
                  isSubagentRunCard(c) &&
                  (c.taskId === cardTaskId ||
                    (toolCallId && c.subagentRun?.toolCallId === toolCallId) ||
                    (triageId && c.subagentRun?.triageId === triageId))
              );
              const existingCard = idx >= 0 ? prev[idx] : undefined;
              const model = normalizeSubagentLiveEvent(
                evt,
                existingCard?.subagentRun ?? null
              );
              if (!model) return prev;
              const updatedCard = subagentModelToToolCard(model, {
                sessionId: activeSessionId,
                messageId: existingCard?.messageId ?? evt.message_id ?? null,
                groupKey:
                  existingCard?.groupKey ||
                  evt.message_id ||
                  buildSubagentCardTaskId(model.toolCallId, model.triageId),
                createdAt:
                  existingCard?.createdAt ||
                  evt.timestamp ||
                  new Date().toISOString(),
                startedAtMs: existingCard?.startedAtMs,
              });
              if (idx >= 0) {
                const next = [...prev];
                next[idx] = updatedCard;
                return next;
              }
              return [...prev, updatedCard];
            });
            break;
          }
          break;
        }
        case "auto_mode_changed": {
          const syncNowMs = Date.now();
          sseAutoModeUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: syncNowMs,
          };
          const nextUntil =
            evt.enabled === false ? null : (evt.auto_mode_until ?? null);
          const nextLevel = nextUntil
            ? normalizeAutoModeLevel(evt.auto_mode_level)
            : DEFAULT_AUTO_MODE_LEVEL;
          setNowMs(syncNowMs);
          // L-04: Do NOT calibrate serverClockOffsetMs from replayable auto_mode_changed frames.
          if (
            evt.server_time &&
            shouldCalibrateClockFromEvent("sse_auto_mode_changed")
          ) {
            setServerClockOffsetMs(
              computeServerClockOffsetMs(evt.server_time, syncNowMs)
            );
          }
          setAutoModeUntil(nextUntil);
          setAutoModeLevel(nextLevel);
          if (!nextUntil) {
            setReviewingApprovalsByKey(clearReviewingApprovals);
          }
          autoExpiredHandledRef.current = null;
          patchSessionMetadata(activeSessionId, (s) => ({
            ...s,
            autoModeUntil: nextUntil,
            autoModeLevel: nextLevel,
          }));
          break;
        }
        case "auto_mode_expired": {
          const syncNowMs = Date.now();
          sseAutoModeUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: syncNowMs,
          };
          setNowMs(syncNowMs);
          // L-04: Do NOT calibrate serverClockOffsetMs from replayable auto_mode_expired frames.
          if (
            evt.server_time &&
            shouldCalibrateClockFromEvent("sse_auto_mode_expired")
          ) {
            setServerClockOffsetMs(
              computeServerClockOffsetMs(evt.server_time, syncNowMs)
            );
          }
          const expiredMeta = getAutoModeLevelMeta(
            evt.auto_mode_level ?? autoModeLevel
          );
          setAutoModeUntil(null);
          setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
          setReviewingApprovalsByKey(clearReviewingApprovals);
          patchSessionMetadata(activeSessionId, (s) => ({
            ...s,
            autoModeUntil: null,
            autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
          }));
          setMessages((prev) => [
            ...prev,
            {
              id: `sys-auto-exp-sse-${Date.now()}`,
              session_id: activeSessionId,
              role: "system",
              content: `— ${expiredMeta.label}已到期自动关闭 —`,
              created_at: evt.timestamp || new Date().toISOString(),
            },
          ]);
          break;
        }
        case "step_limit_reached": {
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: Date.now(),
          };
          setIsRunning(false);
          setReviewingApprovalsByKey(clearReviewingApprovals);
          setReasoningExpandedById((prev) =>
            clearStreamingReasoningExpanded(prev)
          );
          resetStreamingDraft(null);
          setStepLimit({
            reached: true,
            stepsUsed: evt.steps_used ?? 15,
            maxSteps: evt.max_steps ?? 15,
          });
          scheduleTitleReconcile(activeSessionId);
          break;
        }
        case "run_completed":
        case "run_aborted": {
          const termAt = Date.now();
          sseTerminalRunStateRef.current = {
            sessionId: activeSessionId,
            at: termAt,
          };
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: termAt,
          };
          setIsRunning(false);
          setReviewingApprovalsByKey(clearReviewingApprovals);
          setReasoningExpandedById((prev) =>
            clearStreamingReasoningExpanded(prev)
          );
          resetStreamingDraft(null);
          void loadSessionDetail(activeSessionId, {
            preserveStoppedRunState: true,
            silent: true,
          });
          scheduleTitleReconcile(activeSessionId);
          break;
        }
        case "run_error": {
          const termAt = Date.now();
          sseTerminalRunStateRef.current = {
            sessionId: activeSessionId,
            at: termAt,
          };
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: termAt,
          };
          const partialDraft = flushPendingDelta();
          setIsRunning(false);
          setReviewingApprovalsByKey(clearReviewingApprovals);
          resetStreamingDraft(null);
          if (
            partialDraft &&
            (partialDraft.content.trim() || partialDraft.reasoning.trim())
          ) {
            const errMsgId = `msg-ai-err-${Date.now()}`;
            sseMessageArrivalTimeRef.current.set(errMsgId, termAt);
            setReasoningExpandedById((prev) =>
              promoteStreamingReasoningExpanded(prev, errMsgId)
            );
            setMessages((prev) => [
              ...prev,
              normalizeWorkbenchMessage({
                id: errMsgId,
                session_id: activeSessionId,
                role: "assistant",
                content: partialDraft.content,
                reasoning_content: partialDraft.reasoning.trim()
                  ? partialDraft.reasoning
                  : undefined,
                created_at:
                  partialDraft.createdAt ||
                  evt.timestamp ||
                  new Date().toISOString(),
                isError: true,
                errorMessage: evt.error || "流式响应异常中断",
              }),
            ]);
          } else {
            setReasoningExpandedById((prev) =>
              clearStreamingReasoningExpanded(prev)
            );
          }
          if (evt.error) {
            setError(evt.error);
          }
          break;
        }
        case "session_cache_updated": {
          setSessions((prev) =>
            prev.map((s) => {
              if (s.id !== activeSessionId) return s;
              return {
                ...s,
                affinityEpoch:
                  typeof evt.affinity_epoch === "number"
                    ? evt.affinity_epoch
                    : s.affinityEpoch,
                affinityKey: evt.affinity_key ?? s.affinityKey,
                supportsAffinityRouting:
                  typeof evt.supports_affinity_routing === "boolean"
                    ? evt.supports_affinity_routing
                    : s.supportsAffinityRouting,
                promptFrozen: true,
                cacheStats: evt.cache_stats ?? s.cacheStats,
                contextBudget: evt.context_budget ?? s.contextBudget,
              };
            })
          );
          break;
        }
        case "session_affinity_changed": {
          const nextEpoch =
            typeof evt.affinity_epoch === "number" ? evt.affinity_epoch : null;
          setSessions((prev) =>
            prev.map((s) => {
              if (s.id !== activeSessionId) return s;
              const epoch = nextEpoch ?? s.affinityEpoch;
              return {
                ...s,
                affinityEpoch: epoch,
                affinityKey: evt.affinity_key || `${s.id}-e${epoch}`,
                supportsAffinityRouting:
                  typeof evt.supports_affinity_routing === "boolean"
                    ? evt.supports_affinity_routing
                    : s.supportsAffinityRouting,
                cacheStats: evt.cache_stats ?? s.cacheStats,
              };
            })
          );
          const epochLabel = nextEpoch !== null ? `e${nextEpoch}` : "新代际";
          const dividerText =
            evt.reason === "upstream_5xx"
              ? `— 上游通道异常，已自动切换至亲和代际 ${epochLabel} —`
              : evt.reason === "manual_rotate"
                ? `— 已手动切换至亲和代际 ${epochLabel} —`
                : evt.reason === "rollup_reset"
                  ? `— 上下文已归档压缩，亲和通道切换至 ${epochLabel} —`
                  : `— 会话亲和通道已切换至 ${epochLabel} —`;
          setMessages((prev) => [
            ...prev,
            {
              id: `sys-affinity-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`,
              session_id: activeSessionId,
              role: "system",
              content: dividerText,
              created_at: evt.timestamp || new Date().toISOString(),
            },
          ]);
          break;
        }
        case "session_rollup_completed": {
          setSessions((prev) =>
            prev.map((s) => {
              if (s.id !== activeSessionId) return s;
              return {
                ...s,
                affinityEpoch:
                  typeof evt.affinity_epoch === "number"
                    ? evt.affinity_epoch
                    : s.affinityEpoch,
                affinityKey: evt.affinity_key ?? s.affinityKey,
                promptFrozen: true,
                cacheStats: evt.cache_stats ?? s.cacheStats,
                contextBudget: evt.context_budget ?? s.contextBudget,
                rollupState: {
                  anchor_message_id:
                    evt.anchor_message_id ?? s.rollupState?.anchor_message_id,
                  summary_text: s.rollupState?.summary_text,
                  rollup_count:
                    typeof evt.rollup_count === "number"
                      ? evt.rollup_count
                      : (s.rollupState?.rollup_count ?? 0) + 1,
                  last_rollup_at: evt.timestamp ?? new Date().toISOString(),
                },
              };
            })
          );
          void loadSessionDetail(activeSessionId, { silent: true });
          break;
        }
        default: {
          const rawType = String(evt.type ?? "");
          if (rawType === "tool_start") {
            setReviewingApprovalsByKey((prev) =>
              removeReviewingApproval(prev, {
                taskId: evt.task_id,
                toolCallId: evt.tool_call_id,
              })
            );
          } else if (rawType === "done" || rawType === "error") {
            setReviewingApprovalsByKey(clearReviewingApprovals);
          }
          break;
        }
      }
    });

    return unsubscribe;
  }, [
    activeSessionId,
    autoModeLevel,
    cancelTitleReconcile,
    enqueueDelta,
    flushPendingDelta,
    isDemoMode,
    loadSessionDetail,
    patchSessionMetadata,
    promoteDetachedActiveIfUnfiltered,
    resetStreamingDraft,
    scheduleTitleReconcile,
  ]);

  // =========================================================================
  // Session & Scope Actions
  // =========================================================================

  const selectSession = useCallback(
    async (sessionId: string) => {
      setPendingDeepLink(null);
      syncUrlParams({ sessionId }, { replace: false });
      if (sessionId === activeSessionId) return;
      activeSessionIdRef.current = sessionId;
      setActiveSessionId(sessionId);
      setReasoningExpandedById({});
      const outcome = await loadSessionDetail(sessionId);
      if (outcome === "not_found") {
        showToast("目标会话不存在或已被删除", "warning");
      }
    },
    [activeSessionId, loadSessionDetail, showToast, syncUrlParams]
  );

  const navigateToSearchHit = useCallback(
    async (hit: SessionSearchHitDTO) => {
      const targetSessionId = hit.session_id;
      // Revision Patch #4: Clicking a title hit performs a normal session switch
      // without setting pendingDeepLink so normal scroll-to-bottom is preserved.
      if (
        hit.match_type === "title" ||
        (!hit.execution_id && !hit.message_id)
      ) {
        await selectSession(targetSessionId);
        return;
      }

      const nonce = ++deepLinkNonceRef.current;
      const target: DeepLinkTarget = hit.execution_id
        ? {
            kind: "execution",
            sessionId: targetSessionId,
            executionId: hit.execution_id,
            expandOutput: hit.match_type === "output",
            nonce,
          }
        : {
            kind: "message",
            sessionId: targetSessionId,
            messageId: hit.message_id!,
            nonce,
          };

      syncUrlParams(
        {
          sessionId: targetSessionId,
          msgId: target.kind === "message" ? target.messageId : null,
          execId: target.kind === "execution" ? target.executionId : null,
        },
        { replace: false }
      );
      setPendingDeepLink(target);

      if (targetSessionId !== activeSessionIdRef.current) {
        activeSessionIdRef.current = targetSessionId;
        setActiveSessionId(targetSessionId);
        setReasoningExpandedById({});
        const outcome = await loadSessionDetail(targetSessionId);
        if (outcome === "not_found") {
          setPendingDeepLink(null);
          showToast("目标会话不存在或已被删除", "warning");
        }
      }
    },
    [loadSessionDetail, selectSession, showToast, syncUrlParams]
  );

  const clearPendingDeepLink = useCallback(() => {
    setPendingDeepLink(null);
  }, []);

  const notifyDeepLinkNotFound = useCallback(
    (kind: "message" | "execution") => {
      showToast(
        kind === "execution"
          ? "未在当前会话中找到目标命令卡片"
          : "未在当前会话中找到目标消息",
        "warning"
      );
      syncUrlParams(
        { sessionId: activeSessionIdRef.current },
        { replace: true }
      );
    },
    [showToast, syncUrlParams]
  );

  const clearDeepLinkUrlAnchor = useCallback(() => {
    if (
      searchParamsRef.current.has("msg") ||
      searchParamsRef.current.has("exec")
    ) {
      syncUrlParams(
        { sessionId: activeSessionIdRef.current },
        { replace: true }
      );
    }
  }, [syncUrlParams]);

  const searchSessions = useCallback(
    async (
      query: SessionSearchQuery,
      signal?: AbortSignal
    ): Promise<SessionSearchResponse> => {
      if (isDemoMode && demoRef.current) {
        return searchDemoSessions(demoRef.current, query, {
          sessions: sessionsRef.current,
          activeSessionId: activeSessionIdRef.current,
          activeMessages: messagesRef.current,
          activeToolCards: toolCardsRef.current,
        });
      }
      return api.sessions.search(query, signal);
    },
    [isDemoMode]
  );

  const createSession = useCallback(async (): Promise<string | null> => {
    if (creatingSessionPromiseRef.current) {
      return creatingSessionPromiseRef.current;
    }

    const task = (async (): Promise<string | null> => {
      const defaultProvider =
        providers.find((p) => p.is_default)?.id ?? providers[0]?.id;
      const defaultNodeIds: string[] = [];

      if (isDemoMode) {
        const id = `sess_demo_${Date.now()}`;
        const now = new Date().toISOString();
        const newSess: WorkbenchSessionItem = {
          id,
          title: "新排障会话",
          llmProviderId: defaultProvider ?? null,
          autoModeUntil: null,
          autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
          affinityEpoch: 0,
          affinityKey: `${id}-e0`,
          supportsAffinityRouting: true,
          promptFrozen: false,
          cacheStats: null,
          contextBudget: {
            context_window: 128000,
            high_watermark_tokens: 96000,
            keep_recent_tokens: 44800,
            estimated_tokens: 0,
            usage_ratio: 0,
            has_rollup: false,
            auto_rollup_eligible: true,
          },
          rollupState: null,
          createdAt: now,
          updatedAt: now,
          pendingApprovalsCount: 0,
          nodeCount: defaultNodeIds.length,
        };
        setSessions((prev) => [newSess, ...prev]);
        setSessionsTotal((t) => t + 1);
        activeSessionIdRef.current = id;
        setActiveSessionId(id);
        setLoadedSessionId(id);
        setPendingDeepLink(null);
        syncUrlParams({ sessionId: id }, { replace: true });
        const bindings: BackendSessionNodeBinding[] = [];
        setSessionBindings(bindings);
        setMessages([]);
        setReasoningExpandedById({});
        setToolCards([]);
        setAutoModeUntil(null);
        setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
        setReviewingApprovalsByKey(clearReviewingApprovals);
        setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
        return id;
      }

      try {
        const created = await api.sessions.create({
          title: "新排障会话",
          llm_provider_id: defaultProvider,
          node_ids: defaultNodeIds,
        });
        const item = normalizeSessionItem(created);
        if (countActiveSessionFilters(sessionFiltersRef.current) > 0) {
          const cleared = { ...DEFAULT_SESSION_LIST_FILTERS };
          sessionFiltersRef.current = cleared;
          setSessionFilters(cleared);
          void fetchSessionsPage(cleared, { offset: 0, append: false });
        } else {
          setSessions((prev) => [item, ...prev]);
          setSessionsTotal((t) => t + 1);
        }
        detachedActiveSessionRef.current = null;
        setDetachedActiveSession(null);
        activeSessionIdRef.current = item.id;
        setActiveSessionId(item.id);
        setPendingDeepLink(null);
        syncUrlParams({ sessionId: item.id }, { replace: true });
        setReasoningExpandedById({});
        await loadSessionDetail(item.id, { silent: true });
        return item.id;
      } catch (err) {
        setError(err instanceof Error ? err.message : "新建会话失败");
        return null;
      }
    })();

    creatingSessionPromiseRef.current = task;
    try {
      return await task;
    } finally {
      if (creatingSessionPromiseRef.current === task) {
        creatingSessionPromiseRef.current = null;
      }
    }
  }, [
    fetchSessionsPage,
    isDemoMode,
    loadSessionDetail,
    providers,
    syncUrlParams,
  ]);

  const ensureActiveSession = useCallback(async (): Promise<string | null> => {
    if (activeSessionIdRef.current) {
      return activeSessionIdRef.current;
    }
    return createSession();
  }, [createSession]);

  const deleteSession = useCallback(
    async (sessionId: string) => {
      cancelTitleReconcile(sessionId);
      if (!isDemoMode) {
        try {
          await api.sessions.delete(sessionId);
        } catch (err) {
          setError(err instanceof Error ? err.message : "删除会话失败");
          return;
        }
      }
      const removedDrafts = draftsBySessionRef.current[sessionId] ?? [];
      for (const draft of removedDrafts) {
        const controller = uploadAbortControllersRef.current.get(draft.localId);
        if (controller) {
          controller.abort();
          uploadAbortControllersRef.current.delete(draft.localId);
        }
        safeRevokeObjectUrl(draft.previewUrl);
      }
      setDraftsBySession((prev) => {
        if (!(sessionId in prev)) return prev;
        const next = { ...prev };
        delete next[sessionId];
        return next;
      });
      if (detachedActiveSessionRef.current?.id === sessionId) {
        detachedActiveSessionRef.current = null;
        setDetachedActiveSession(null);
      }
      setSessionsTotal((t) => Math.max(0, t - 1));
      setSessions((prev) => {
        const remaining = prev.filter((s) => s.id !== sessionId);
        if (activeSessionId === sessionId) {
          const nextId = remaining[0]?.id ?? null;
          activeSessionIdRef.current = nextId;
          setActiveSessionId(nextId);
          setPendingDeepLink(null);
          syncUrlParams({ sessionId: nextId }, { replace: true });
          setReasoningExpandedById({});
          if (nextId) {
            void loadSessionDetail(nextId);
          } else {
            setLoadedSessionId(null);
            setSessionBindings([]);
            setMessages([]);
            setToolCards([]);
            setAutoModeUntil(null);
            setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
            setReviewingApprovalsByKey(clearReviewingApprovals);
          }
        }
        return remaining;
      });
    },
    [
      activeSessionId,
      cancelTitleReconcile,
      isDemoMode,
      loadSessionDetail,
      safeRevokeObjectUrl,
      syncUrlParams,
    ]
  );

  const renameSession = useCallback(
    async (title: string, targetSessionId?: string) => {
      const sessionId = targetSessionId ?? activeSessionId;
      const trimmed = title.trim();
      if (!sessionId || !trimmed) return;
      cancelTitleReconcile(sessionId);
      useSSEStore.getState().recordSessionTitle({
        session_id: sessionId,
        title: trimmed,
        title_source: "manual",
      });
      patchSessionMetadata(sessionId, (s) => ({
        ...s,
        title: trimmed,
        titleSource: "manual",
      }));
      if (!isDemoMode) {
        try {
          const updated = await api.sessions.update(sessionId, {
            title: trimmed,
          });
          if (updated && updated.id) {
            const patchEvt = {
              session_id: updated.id,
              title: updated.title,
              title_source: updated.title_source ?? ("manual" as const),
              updated_at: updated.updated_at,
            };
            useSSEStore.getState().recordSessionTitle(patchEvt);
            setSessions((prev) => applySessionTitleUpdate(prev, patchEvt));
            setDetachedActiveSession((prev) =>
              prev && prev.id === updated.id
                ? applySessionTitleUpdate([prev], patchEvt)[0]
                : prev
            );
          }
        } catch (err) {
          setError(err instanceof Error ? err.message : "修改会话标题失败");
        }
      }
    },
    [activeSessionId, cancelTitleReconcile, isDemoMode, patchSessionMetadata]
  );

  const autoTitleSession = useCallback(
    async (targetSessionId?: string) => {
      const sessionId = (targetSessionId ?? activeSessionId ?? "").trim();
      if (!sessionId) return;

      await executeAutoTitleAction({
        sessionId,
        inFlightIds: autoTitlingSessionIdsRef.current,
        onLoadingChange: (id, loading) => {
          setAutoTitlingSessionIds((prev) => {
            const has = prev.has(id);
            if (loading === has) return prev;
            const next = new Set(prev);
            if (loading) {
              next.add(id);
            } else {
              next.delete(id);
            }
            return next;
          });
        },
        requestAutoTitle: async (id) => {
          if (isDemoMode) {
            const demoMsgs =
              id === activeSessionIdRef.current
                ? messagesRef.current
                : (demoRef.current?.messagesBySession[id] ?? []).map(
                    normalizeWorkbenchMessage
                  );
            const hasConversation = demoMsgs.some(
              (m) =>
                (m.role === "user" || m.role === "assistant") &&
                (m.content.trim().length > 0 || (m.attachments?.length ?? 0) > 0)
            );
            if (!hasConversation) {
              throw new Error("当前会话暂无对话内容，无法生成标题");
            }
            const firstUser = demoMsgs.find(
              (m) => m.role === "user" && m.content.trim().length > 0
            );
            const summary = firstUser
              ? firstUser.content.trim().slice(0, 18)
              : "排障会话分析";
            const now = new Date().toISOString();
            if (demoRef.current) {
              const target = demoRef.current.sessions.find((s) => s.id === id);
              if (target) {
                target.title = `AI: ${summary}`;
                target.title_source = "auto";
                target.updated_at = now;
              }
            }
            return {
              id,
              title: `AI: ${summary}`,
              title_source: "auto",
              updated_at: now,
            };
          }
          const updated = await api.sessions.autoTitle(id);
          return {
            id: updated.id,
            title: updated.title,
            title_source: updated.title_source ?? "auto",
            updated_at: updated.updated_at,
          };
        },
        onSuccess: (patchEvt) => {
          cancelTitleReconcile(sessionId);
          useSSEStore.getState().recordSessionTitle({
            session_id: patchEvt.session_id || sessionId,
            title: patchEvt.title || "",
            title_source: patchEvt.title_source ?? "auto",
            force: true,
            updated_at: patchEvt.updated_at,
          });
          setSessions((prev) => applySessionTitleUpdate(prev, patchEvt));
          setDetachedActiveSession((prev) =>
            prev && prev.id === sessionId
              ? applySessionTitleUpdate([prev], patchEvt)[0]
              : prev
          );
        },
        onError: (message) => {
          showToast(message, "error");
        },
      });
    },
    [activeSessionId, cancelTitleReconcile, isDemoMode, showToast]
  );

  const setSessionModel = useCallback(
    async (providerId: string) => {
      if (!activeSessionId) return;
      const targetProvider = providers.find((p) => p.id === providerId) ?? null;
      const prevProviderId = activeSession?.llmProviderId ?? null;
      setSessions((prev) =>
        prev.map((s) =>
          s.id === activeSessionId ? { ...s, llmProviderId: providerId } : s
        )
      );
      let succeeded = true;
      if (!isDemoMode) {
        try {
          const updated = await api.sessions.update(activeSessionId, {
            llm_provider_id: providerId,
          });
          if (updated && updated.id) {
            const normalized = normalizeSessionItem(updated);
            setSessions((prev) =>
              prev.map((s) =>
                s.id === activeSessionId
                  ? {
                      ...mergeLoadedSessionTitle(s, normalized),
                      nodeCount: s.nodeCount,
                      pendingApprovalsCount: s.pendingApprovalsCount,
                    }
                  : s
              )
            );
          }
        } catch (err) {
          succeeded = false;
          setSessions((prev) =>
            prev.map((s) =>
              s.id === activeSessionId
                ? { ...s, llmProviderId: prevProviderId }
                : s
            )
          );
          setError(err instanceof Error ? err.message : "切换模型失败");
        }
      }
      if (
        succeeded &&
        targetProvider &&
        !targetProvider.supports_vision &&
        sessionHasImageMessages
      ) {
        showToast(
          "已切换为纯文本模型，历史截图将自动降级为文本占位，后续暂不可继续上传新图片。",
          "info",
          { durationMs: 6500 }
        );
      }
    },
    [
      activeSession?.llmProviderId,
      activeSessionId,
      isDemoMode,
      providers,
      sessionHasImageMessages,
      showToast,
    ]
  );

  const rotateSessionAffinity = useCallback(async () => {
    if (!activeSessionId || isRunning || rotatingAffinity) return;
    if (isDemoMode) {
      setSessions((prev) =>
        prev.map((s) => {
          if (s.id !== activeSessionId) return s;
          const nextEpoch = s.affinityEpoch + 1;
          const nowIso = new Date().toISOString();
          return {
            ...s,
            affinityEpoch: nextEpoch,
            affinityKey: `${s.id}-e${nextEpoch}`,
            cacheStats: {
              requests: s.cacheStats?.requests ?? 0,
              cache_hit_requests: s.cacheStats?.cache_hit_requests ?? 0,
              total_input_tokens: s.cacheStats?.total_input_tokens ?? 0,
              total_cache_read_tokens: s.cacheStats?.total_cache_read_tokens ?? 0,
              total_cache_write_tokens: s.cacheStats?.total_cache_write_tokens ?? 0,
              total_output_tokens: s.cacheStats?.total_output_tokens ?? 0,
              last_input_tokens: s.cacheStats?.last_input_tokens ?? 0,
              last_cache_read_tokens: s.cacheStats?.last_cache_read_tokens ?? 0,
              last_cache_write_tokens: s.cacheStats?.last_cache_write_tokens ?? 0,
              last_context_tokens: s.cacheStats?.last_context_tokens ?? 0,
              last_hit_rate: s.cacheStats?.last_hit_rate ?? 0,
              avg_hit_rate: s.cacheStats?.avg_hit_rate ?? 0,
              ...s.cacheStats,
              last_epoch_bump_reason: "manual_rotate",
              last_epoch_bumped_at: nowIso,
            },
          };
        })
      );
      return;
    }

    setRotatingAffinity(true);
    setError(null);
    try {
      const res = await api.sessions.rotateAffinity(activeSessionId);
      const nowIso = new Date().toISOString();
      setSessions((prev) =>
        prev.map((s) => {
          if (s.id !== activeSessionId) return s;
          return {
            ...s,
            affinityEpoch: res.affinity_epoch,
            affinityKey: res.affinity_key,
            cacheStats: s.cacheStats
              ? {
                  ...s.cacheStats,
                  last_epoch_bump_reason: res.reason || "manual_rotate",
                  last_epoch_bumped_at: nowIso,
                }
              : {
                  requests: 0,
                  cache_hit_requests: 0,
                  total_input_tokens: 0,
                  total_cache_read_tokens: 0,
                  total_cache_write_tokens: 0,
                  total_output_tokens: 0,
                  last_input_tokens: 0,
                  last_cache_read_tokens: 0,
                  last_cache_write_tokens: 0,
                  last_context_tokens: 0,
                  last_hit_rate: 0,
                  avg_hit_rate: 0,
                  last_epoch_bump_reason: res.reason || "manual_rotate",
                  last_epoch_bumped_at: nowIso,
                },
          };
        })
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : "手动换路失败");
    } finally {
      setRotatingAffinity(false);
    }
  }, [activeSessionId, isDemoMode, isRunning, rotatingAffinity]);

  const canCompactSession = useMemo(() => {
    if (!activeSessionId || isRunning) return false;
    const anchorId = activeSession?.rollupState?.anchor_message_id;
    let activeMsgs = messages;
    if (anchorId) {
      const idx = messages.findIndex((m) => m.id === anchorId);
      if (idx >= 0) {
        activeMsgs = messages.slice(idx);
      }
    }
    const nonSystem = activeMsgs.filter((m) => m.role !== "system");
    return nonSystem.length >= 3;
  }, [activeSession?.rollupState?.anchor_message_id, activeSessionId, isRunning, messages]);

  const compactSession = useCallback(async () => {
    if (!activeSessionId || isRunning || compactingSession) return;
    setCompactFeedback(null);
    if (isDemoMode) {
      const anchor = messages.find((m, idx) => idx >= 2 && (m.role === "user" || m.role === "assistant"));
      if (!anchor) {
        setCompactFeedback({
          type: "error",
          message: "当前会话历史上下文不足，暂无可安全压缩的归档切点",
        });
        return;
      }
      const nowIso = new Date().toISOString();
      setSessions((prev) =>
        prev.map((s) =>
          s.id === activeSessionId
            ? {
                ...s,
                rollupState: {
                  anchor_message_id: anchor.id,
                  summary_text:
                    "## 1. 排查目标与故障现象\n演示模式检查点归档。\n## 2. 当前作用域节点与拓扑状态\n已绑定节点在线。\n## 3. 已确认事实与关键证据\n历史日志已保留。\n## 4. 已执行的变更操作（L2/L3）与结果\n无\n## 5. 已排除的假设\n无\n## 6. 待办排查/修复下一步\n继续排障。",
                  rollup_count: (s.rollupState?.rollup_count ?? 0) + 1,
                  last_rollup_at: nowIso,
                },
              }
            : s
        )
      );
      setCompactFeedback({
        type: "success",
        message: "已完成上下文归档压缩（演示模式）",
      });
      return;
    }

    setCompactingSession(true);
    setError(null);
    try {
      const res = await api.sessions.compact(activeSessionId);
      setSessions((prev) =>
        prev.map((s) => {
          if (s.id !== activeSessionId) return s;
          if (res.session) {
            const norm = normalizeSessionItem(res.session);
            return {
              ...s,
              ...norm,
              nodeCount: s.nodeCount,
              pendingApprovalsCount: s.pendingApprovalsCount,
            };
          }
          return {
            ...s,
            affinityEpoch: res.affinity_epoch,
            affinityKey: res.affinity_key,
            promptFrozen: true,
            cacheStats: res.cache_stats ?? s.cacheStats,
            contextBudget: res.context_budget ?? s.contextBudget,
            rollupState: {
              anchor_message_id: res.anchor_message_id,
              summary_text: res.summary_text,
              rollup_count: res.rollup_count,
              last_rollup_at: new Date().toISOString(),
            },
          };
        })
      );
      const savedLabel =
        res.saved_tokens >= 1000
          ? `${(res.saved_tokens / 1000).toFixed(1)}k`
          : String(res.saved_tokens);
      setCompactFeedback({
        type: "success",
        message: `已归档 ${res.archived_messages_count} 条早期消息，节省约 ${savedLabel} tokens`,
      });
    } catch (err) {
      const msg = err instanceof Error ? err.message : "上下文压缩归档失败";
      setCompactFeedback({ type: "error", message: msg });
    } finally {
      setCompactingSession(false);
    }
  }, [activeSessionId, compactingSession, isDemoMode, isRunning, messages]);

  const setSessionNodeIds = useCallback(
    async (nextNodeIds: string[]) => {
      if (!activeSessionId) return;
      const deduped = Array.from(new Set(nextNodeIds)).slice(
        0,
        MAX_SESSION_NODES
      );

      const prevSet = new Set(sessionBindings.map((b) => b.node_id));
      const nextSet = new Set(deduped);

      const addedIds = deduped.filter((id) => !prevSet.has(id));
      const removedIds = sessionBindings
        .map((b) => b.node_id)
        .filter((id) => !nextSet.has(id));

      if (addedIds.length === 0 && removedIds.length === 0) return;

      const addedNames = addedIds.map((id) => mergedNodesMap[id]?.name || id);
      const removedNames = removedIds.map(
        (id) => mergedNodesMap[id]?.name || id
      );

      const dividerParts: string[] = [];
      if (addedNames.length > 0) {
        dividerParts.push(`已将节点 ${addedNames.join("、")} 加入本次排障`);
      }
      if (removedNames.length > 0) {
        dividerParts.push(`已将节点 ${removedNames.join("、")} 移出本次排障`);
      }

      if (isDemoMode) {
        const usedColors = new Set<string>();
        const existingMap = new Map(sessionBindings.map((b) => [b.node_id, b]));
        for (const id of deduped) {
          const prev = existingMap.get(id);
          if (prev?.color_token) usedColors.add(prev.color_token);
        }

        const nextBindings: BackendSessionNodeBinding[] = deduped.map((id) => {
          const prev = existingMap.get(id);
          if (prev) return prev;
          const color = pickNextColor(usedColors);
          usedColors.add(color);
          const catalog = mergedNodesMap[id];
          return {
            session_id: activeSessionId,
            node_id: id,
            name: catalog?.name || id,
            status: catalog?.status || "offline",
            connect_mode: catalog?.connect_mode || "direct",
            via_relay_node_id: catalog?.via_relay_node_id ?? null,
            color_token: color,
            added_at: new Date().toISOString(),
          };
        });
        setSessionBindings(nextBindings);
        if (dividerParts.length > 0) {
          setMessages((prev) => [
            ...prev,
            {
              id: `sys-scope-${Date.now()}`,
              session_id: activeSessionId,
              role: "system",
              content: `— ${dividerParts.join("；")} —`,
              created_at: new Date().toISOString(),
            },
          ]);
        }
        return;
      }

      try {
        const res = await api.sessions.setNodes(activeSessionId, deduped);
        setSessionBindings((res.nodes ?? []) as BackendSessionNodeBinding[]);
        if (dividerParts.length > 0) {
          setMessages((prev) => [
            ...prev,
            {
              id: `sys-scope-${Date.now()}`,
              session_id: activeSessionId,
              role: "system",
              content: `— ${dividerParts.join("；")} —`,
              created_at: new Date().toISOString(),
            },
          ]);
        }
      } catch (err) {
        setError(err instanceof Error ? err.message : "更新会话节点失败");
      }
    },
    [activeSessionId, isDemoMode, mergedNodesMap, sessionBindings]
  );

  const removeNodeFromSession = useCallback(
    async (nodeId: string) => {
      const nextIds = sessionBindings
        .map((b) => b.node_id)
        .filter((id) => id !== nodeId);
      await setSessionNodeIds(nextIds);
    },
    [sessionBindings, setSessionNodeIds]
  );

  const updateNodeContext = useCallback(
    async (nodeId: string, nodeContext: string) => {
      setAllNodes((prev) =>
        prev.map((n) =>
          n.id === nodeId ? { ...n, node_context: nodeContext } : n
        )
      );
      if (!isDemoMode) {
        try {
          await api.nodes.update(nodeId, { node_context: nodeContext });
        } catch (err) {
          setError(err instanceof Error ? err.message : "保存节点备忘失败");
          throw err;
        }
      }
    },
    [isDemoMode]
  );

  // =========================================================================
  // Auto-mode & Emergency Abort Actions
  // =========================================================================

  const enableAutoMode = useCallback(
    async (
      durationMinutes: 15 | 30 | 60,
      level: AutoModeLevel = DEFAULT_AUTO_MODE_LEVEL
    ) => {
      const normalizedLevel = normalizeAutoModeLevel(level);
      const levelMeta = getAutoModeLevelMeta(normalizedLevel);

      if (isDemoMode) {
        let sid = activeSessionIdRef.current;
        if (!sid) {
          sid = await ensureActiveSession();
          if (!sid) return;
        }
        const syncNowMs = Date.now();
        const untilIso = new Date(
          syncNowMs + durationMinutes * 60 * 1000
        ).toISOString();
        autoExpiredHandledRef.current = null;
        setNowMs(syncNowMs);
        setAutoModeUntil(untilIso);
        setAutoModeLevel(normalizedLevel);
        patchSessionMetadata(sid, (s) => ({
          ...s,
          autoModeUntil: untilIso,
          autoModeLevel: normalizedLevel,
        }));
        setMessages((prev) => [
          ...prev,
          {
            id: `sys-auto-on-${Date.now()}`,
            session_id: sid!,
            role: "system",
            content: `— 已开启${levelMeta.label}（${durationMinutes} 分钟，仅限当前会话，L3 红线依然拦截） —`,
            created_at: new Date().toISOString(),
          },
        ]);
        return;
      }

      setIsUpdatingAutoMode(true);
      try {
        const result = await enableAutoModeWithSessionFallback({
          activeSessionId: activeSessionIdRef.current,
          durationMinutes,
          level: normalizedLevel,
          ensureActiveSession,
          setAutoMode: api.sessions.setAutoMode,
        });
        if (!result) return;
        const { sessionId: sid, response: res } = result;
        const syncNowMs = Date.now();
        const fallbackUntilIso = new Date(
          syncNowMs + durationMinutes * 60 * 1000
        ).toISOString();
        const resolvedUntil = res.auto_mode_until ?? fallbackUntilIso;
        const resolvedLevel = normalizeAutoModeLevel(
          res.auto_mode_level ?? normalizedLevel
        );

        autoExpiredHandledRef.current = null;
        sseAutoModeUpdatedAtRef.current = { sessionId: sid, at: syncNowMs };
        setNowMs(syncNowMs);
        if (
          res.server_time &&
          shouldCalibrateClockFromEvent("http_response")
        ) {
          setServerClockOffsetMs(
            computeServerClockOffsetMs(res.server_time, syncNowMs)
          );
        }
        setAutoModeUntil(resolvedUntil);
        setAutoModeLevel(resolvedLevel);
        patchSessionMetadata(sid, (s) => ({
          ...s,
          autoModeUntil: resolvedUntil,
          autoModeLevel: resolvedLevel,
        }));

        const reconciledToast = buildAutoModeReconciledToast(
          resolvedLevel,
          res.reconciled_pending_count
        );
        if (reconciledToast) {
          showToast(reconciledToast, "info", { durationMs: 6000 });
        }
      } catch (err) {
        setError(err instanceof Error ? err.message : "开启智能自动模式失败");
      } finally {
        setIsUpdatingAutoMode(false);
      }
    },
    [ensureActiveSession, isDemoMode, patchSessionMetadata, showToast]
  );

  const disableAutoMode = useCallback(async () => {
    if (!activeSessionId) return;
    const prevLevelMeta = getAutoModeLevelMeta(autoModeLevel);

    if (isDemoMode) {
      sseAutoModeUpdatedAtRef.current = {
        sessionId: activeSessionId,
        at: Date.now(),
      };
      setAutoModeUntil(null);
      setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
      setReviewingApprovalsByKey(clearReviewingApprovals);
      patchSessionMetadata(activeSessionId, (s) => ({
        ...s,
        autoModeUntil: null,
        autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
      }));
      setMessages((prev) => [
        ...prev,
        {
          id: `sys-auto-off-${Date.now()}`,
          session_id: activeSessionId,
          role: "system",
          content: `— 已手动关闭${prevLevelMeta.label} —`,
          created_at: new Date().toISOString(),
        },
      ]);
      return;
    }

    // M-06 pessimistic disable: keep current active state visible while request
    // is in flight; clear local auto-mode ONLY after 2xx confirmation. On failure,
    // immediately reconcile from session detail and surface an explicit error.
    setIsUpdatingAutoMode(true);
    try {
      const outcome = await disableAutoModePessimistic({
        sessionId: activeSessionId,
        setAutoMode: api.sessions.setAutoMode,
        reconcileSessionDetail: (sid) =>
          loadSessionDetail(sid, { silent: true }),
      });
      if (!outcome.ok) {
        setError(outcome.errorMessage);
        return;
      }
      const syncNowMs = Date.now();
      sseAutoModeUpdatedAtRef.current = {
        sessionId: activeSessionId,
        at: syncNowMs,
      };
      setNowMs(syncNowMs);
      if (
        outcome.response?.server_time &&
        shouldCalibrateClockFromEvent("http_response")
      ) {
        setServerClockOffsetMs(
          computeServerClockOffsetMs(outcome.response.server_time, syncNowMs)
        );
      }
      setAutoModeUntil(null);
      setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
      setReviewingApprovalsByKey(clearReviewingApprovals);
      patchSessionMetadata(activeSessionId, (s) => ({
        ...s,
        autoModeUntil: null,
        autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
      }));
      setMessages((prev) => [
        ...prev,
        {
          id: `sys-auto-off-${Date.now()}`,
          session_id: activeSessionId,
          role: "system",
          content: `— 已手动关闭${prevLevelMeta.label} —`,
          created_at: new Date().toISOString(),
        },
      ]);
    } finally {
      setIsUpdatingAutoMode(false);
    }
  }, [
    activeSessionId,
    autoModeLevel,
    isDemoMode,
    loadSessionDetail,
    patchSessionMetadata,
  ]);

  const abortRun = useCallback(async () => {
    if (!activeSessionId) return;
    clearDemoStreamTimers();
    const now = Date.now();
    sseRunStateUpdatedAtRef.current = { sessionId: activeSessionId, at: now };
    setIsRunning(false);
    setReviewingApprovalsByKey(clearReviewingApprovals);
    setReasoningExpandedById((prev) => clearStreamingReasoningExpanded(prev));
    resetStreamingDraft(null);
    setToolCards((prev) =>
      prev.map((c) => {
        if (c.status !== "running") return c;
        sseTaskMutationTimeRef.current.set(c.taskId, now);
        if (isSubagentRunCard(c) && c.subagentRun) {
          const cancelId = getSubagentCancelTargetId(c);
          if (cancelId) {
            useSSEStore.getState().markSubagentCanceled(cancelId);
          }
          return {
            ...applyCancelCardUpdate(c, "", now),
            subagentRun: {
              ...c.subagentRun,
              status: "canceled",
              error: c.subagentRun.error || "会话已紧急中止",
            },
          };
        }
        return applyCancelCardUpdate(
          c,
          "[已收到紧急中止指令，进程组已终止]",
          now
        );
      })
    );
    if (!isDemoMode) {
      try {
        await api.sessions.abort(activeSessionId);
      } catch (err) {
        setError(err instanceof Error ? err.message : "中止执行失败");
      }
    }
  }, [activeSessionId, clearDemoStreamTimers, isDemoMode, resetStreamingDraft]);

  const emergencyAbort = useCallback(async () => {
    if (!activeSessionId) return;
    await abortRun();

    if (isDemoMode) {
      sseAutoModeUpdatedAtRef.current = {
        sessionId: activeSessionId,
        at: Date.now(),
      };
      setAutoModeUntil(null);
      setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
      setReviewingApprovalsByKey(clearReviewingApprovals);
      patchSessionMetadata(activeSessionId, (s) => ({
        ...s,
        autoModeUntil: null,
        autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
      }));
      setMessages((prev) => [
        ...prev,
        {
          id: `sys-abort-${Date.now()}`,
          session_id: activeSessionId,
          role: "system",
          content: "— 已触发紧急中止：所有运行中命令已强杀并关闭全自动模式 —",
          created_at: new Date().toISOString(),
        },
      ]);
      return;
    }

    // M-06: Pessimistically disable auto-mode and NEVER swallow disable errors.
    setIsUpdatingAutoMode(true);
    try {
      const outcome = await disableAutoModePessimistic({
        sessionId: activeSessionId,
        setAutoMode: api.sessions.setAutoMode,
        reconcileSessionDetail: (sid) =>
          loadSessionDetail(sid, { silent: true }),
      });
      if (!outcome.ok) {
        setError(`紧急中止已发送，但关闭自动模式失败：${outcome.errorMessage}`);
        return;
      }
      const syncNowMs = Date.now();
      sseAutoModeUpdatedAtRef.current = {
        sessionId: activeSessionId,
        at: syncNowMs,
      };
      setNowMs(syncNowMs);
      if (
        outcome.response?.server_time &&
        shouldCalibrateClockFromEvent("http_response")
      ) {
        setServerClockOffsetMs(
          computeServerClockOffsetMs(outcome.response.server_time, syncNowMs)
        );
      }
      setAutoModeUntil(null);
      setAutoModeLevel(DEFAULT_AUTO_MODE_LEVEL);
      setReviewingApprovalsByKey(clearReviewingApprovals);
      patchSessionMetadata(activeSessionId, (s) => ({
        ...s,
        autoModeUntil: null,
        autoModeLevel: DEFAULT_AUTO_MODE_LEVEL,
      }));
      setMessages((prev) => [
        ...prev,
        {
          id: `sys-abort-${Date.now()}`,
          session_id: activeSessionId,
          role: "system",
          content: "— 已触发紧急中止：所有运行中命令已强杀并关闭全自动模式 —",
          created_at: new Date().toISOString(),
        },
      ]);
    } finally {
      setIsUpdatingAutoMode(false);
    }
  }, [
    abortRun,
    activeSessionId,
    isDemoMode,
    loadSessionDetail,
    patchSessionMetadata,
  ]);

  const cancelTask = useCallback(
    async (taskId: string) => {
      if (!activeSessionId) return;
      const now = Date.now();
      const matchedSubagent = toolCardsRef.current.find(
        (c) =>
          isSubagentRunCard(c) &&
          (c.taskId === taskId ||
            c.subagentRun?.triageId === taskId ||
            c.subagentRun?.toolCallId === taskId ||
            c.toolCallId === taskId)
      );
      const apiTaskId = matchedSubagent
        ? getSubagentCancelTargetId(matchedSubagent) || taskId
        : taskId;

      if (matchedSubagent) {
        sseTaskMutationTimeRef.current.set(matchedSubagent.taskId, now);
        useSSEStore.getState().markSubagentCanceled(apiTaskId);
        setToolCards((prev) =>
          prev.map((c) => {
            if (c.taskId !== matchedSubagent.taskId || !c.subagentRun) return c;
            return {
              ...applyCancelCardUpdate(c, "", now),
              subagentRun: {
                ...c.subagentRun,
                status: "canceled",
                error: "子代理排障已被人工中止",
              },
            };
          })
        );
      } else {
        sseTaskMutationTimeRef.current.set(taskId, now);
        setToolCards((prev) =>
          prev.map((c) =>
            c.taskId === taskId
              ? applyCancelCardUpdate(c, "[用户已手动中止该命令]", now)
              : c
          )
        );
      }

      if (!isDemoMode) {
        try {
          await api.sessions.cancelTask(activeSessionId, apiTaskId);
        } catch (err) {
          setError(
            err instanceof Error
              ? err.message
              : matchedSubagent
                ? "中止子代理任务失败"
                : "中止单条命令失败"
          );
        }
      }
    },
    [activeSessionId, isDemoMode]
  );

  // =========================================================================
  // Multimodal Draft Attachments & Optimistic Preview Handoff
  // =========================================================================

  const updateDraftItem = useCallback(
    (
      sessionKey: string,
      localId: string,
      updater: (item: DraftAttachment) => DraftAttachment
    ) => {
      setDraftsBySession((prev) => {
        const list = prev[sessionKey];
        if (!list) return prev;
        let changed = false;
        const nextList = list.map((item) => {
          if (item.localId !== localId) return item;
          changed = true;
          return updater(item);
        });
        if (!changed) return prev;
        return { ...prev, [sessionKey]: nextList };
      });
    },
    []
  );

  const runDraftUpload = useCallback(
    async (
      sessionKey: string,
      localId: string,
      kind: "image" | "text_log",
      rawFile: File,
      existingPreparedFile?: File
    ) => {
      const stillExists = () =>
        (draftsBySessionRef.current[sessionKey] ?? []).some(
          (d) => d.localId === localId
        );

      let uploadFile = existingPreparedFile ?? rawFile;
      let width = 0;
      let height = 0;
      let mimeType =
        rawFile.type || (kind === "text_log" ? "text/plain" : "image/png");

      if (kind === "image") {
        if (!existingPreparedFile) {
          updateDraftItem(sessionKey, localId, (item) => ({
            ...item,
            status: "preparing",
            error: undefined,
          }));
          try {
            const prepared = await prepareImageForUpload(rawFile);
            if (!stillExists()) return;
            uploadFile = prepared.file;
            width = prepared.width;
            height = prepared.height;
            mimeType = prepared.mimeType;
            updateDraftItem(sessionKey, localId, (item) => ({
              ...item,
              preparedFile: prepared.file,
              filename: prepared.file.name || item.filename,
              mimeType: prepared.mimeType,
              sizeBytes: prepared.sizeBytes,
              width: prepared.width,
              height: prepared.height,
              status: "uploading",
              error: undefined,
            }));
          } catch (err) {
            if (!stillExists()) return;
            updateDraftItem(sessionKey, localId, (item) => ({
              ...item,
              status: "error",
              error:
                err instanceof Error
                  ? err.message
                  : "图片预处理失败，请检查文件格式",
            }));
            return;
          }
        } else {
          updateDraftItem(sessionKey, localId, (item) => ({
            ...item,
            status: "uploading",
            error: undefined,
          }));
        }
      } else {
        // Log attachments bypass Canvas compression and upload directly.
        updateDraftItem(sessionKey, localId, (item) => ({
          ...item,
          status: "uploading",
          error: undefined,
        }));
      }

      if (isDemoMode) {
        const demoAttId = `att_demo_${Date.now()}_${Math.random().toString(36).slice(2, 7)}`;
        const currentDraft = (draftsBySessionRef.current[sessionKey] ?? []).find(
          (d) => d.localId === localId
        );
        if (!currentDraft) return;
        let demoLines = 0;
        if (kind === "text_log") {
          try {
            const text = await uploadFile.text();
            demoLines = countTextLines(text);
          } catch {
            demoLines = 1;
          }
        }
        const demoHydrationMode =
          kind === "text_log"
            ? uploadFile.size <= 32 * 1024 && demoLines <= 400
              ? "inline_full"
              : "digest_tool"
            : undefined;
        const att: MessageAttachment = {
          id: demoAttId,
          session_id: sessionKey,
          kind,
          mime_type:
            kind === "text_log" ? "text/plain; charset=utf-8" : mimeType,
          filename: uploadFile.name || currentDraft.filename,
          size_bytes: uploadFile.size,
          width: kind === "image" ? width || currentDraft.width || 1280 : 0,
          height: kind === "image" ? height || currentDraft.height || 720 : 0,
          encoding: kind === "text_log" ? "utf-8" : undefined,
          line_count: kind === "text_log" ? demoLines : undefined,
          redaction_count: kind === "text_log" ? 0 : undefined,
          hydration_mode: demoHydrationMode,
          url: kind === "image" ? currentDraft.previewUrl : "",
          created_at: new Date().toISOString(),
        };
        updateDraftItem(sessionKey, localId, (item) => ({
          ...item,
          status: "ready",
          encoding: att.encoding,
          lineCount: att.line_count,
          redactionCount: att.redaction_count,
          hydrationMode: att.hydration_mode,
          attachment: att,
          error: undefined,
        }));
        return;
      }

      const controller = new AbortController();
      uploadAbortControllersRef.current.set(localId, controller);
      try {
        const uploaded = await api.sessions.uploadAttachment(
          sessionKey,
          uploadFile,
          controller.signal
        );
        if (!stillExists()) {
          // User removed while uploading — best-effort server draft cleanup
          void api.sessions
            .deleteAttachment(sessionKey, uploaded.id)
            .catch(() => {});
          return;
        }
        const resolvedKind =
          uploaded.kind === "text_log" || uploaded.kind === "image"
            ? uploaded.kind
            : kind;
        updateDraftItem(sessionKey, localId, (item) => ({
          ...item,
          kind: resolvedKind,
          status: "ready",
          filename: uploaded.filename || item.filename,
          mimeType: uploaded.mime_type || item.mimeType,
          sizeBytes: uploaded.size_bytes ?? item.sizeBytes,
          width: uploaded.width ?? item.width,
          height: uploaded.height ?? item.height,
          encoding: uploaded.encoding || item.encoding,
          lineCount:
            typeof uploaded.line_count === "number"
              ? uploaded.line_count
              : item.lineCount,
          redactionCount:
            typeof uploaded.redaction_count === "number"
              ? uploaded.redaction_count
              : item.redactionCount,
          hydrationMode: uploaded.hydration_mode || item.hydrationMode,
          attachment: {
            ...uploaded,
            kind: resolvedKind,
          },
          error: undefined,
        }));
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (!stillExists()) return;
        updateDraftItem(sessionKey, localId, (item) => ({
          ...item,
          status: "error",
          error: formatAttachmentAPIError(
            err,
            kind === "text_log"
              ? "日志文件上传失败，请点击重试"
              : "图片上传失败，请点击重试"
          ),
        }));
      } finally {
        if (uploadAbortControllersRef.current.get(localId) === controller) {
          uploadAbortControllersRef.current.delete(localId);
        }
      }
    },
    [isDemoMode, updateDraftItem]
  );

  const addDraftFiles = useCallback(
    async (
      incomingFiles: File[],
      options?: { pasteUndoText?: string }
    ): Promise<string[]> => {
      if (!incomingFiles || incomingFiles.length === 0) return [];

      const validItems: Array<{
        file: File;
        kind: "image" | "text_log";
        mimeType: string;
      }> = [];
      let visionBlockedCount = 0;
      let firstRejectionReason: string | null = null;

      for (const file of incomingFiles) {
        const res = classifyAttachmentFile(file);
        if (res.kind === "rejected") {
          if (!firstRejectionReason) {
            firstRejectionReason = res.reason;
          }
          continue;
        }
        if (res.kind === "image" && !supportsVision) {
          visionBlockedCount += 1;
          continue;
        }
        validItems.push({ file, kind: res.kind, mimeType: res.mimeType });
      }

      if (visionBlockedCount > 0) {
        const modelLabel = activeProvider
          ? `${activeProvider.name} (${activeProvider.model_id})`
          : "当前未配置模型";
        showToast(
          validItems.length > 0
            ? `当前模型 ${modelLabel} 不支持视觉输入，已忽略 ${visionBlockedCount} 张图片，日志文件将正常上传。`
            : `当前模型 ${modelLabel} 不支持视觉输入，请切换视觉模型或在设置中开启视觉能力（纯文本日志文件可直接上传）。`,
          "warning",
          {
            actionLabel: "前往设置",
            actionTo: "/settings?tab=llm",
            durationMs: 6500,
          }
        );
      } else if (firstRejectionReason && validItems.length === 0) {
        showToast(firstRejectionReason, "warning", { durationMs: 6000 });
      } else if (firstRejectionReason) {
        showToast(`部分文件已忽略：${firstRejectionReason}`, "warning", {
          durationMs: 6000,
        });
      }

      if (validItems.length === 0) return [];

      // Ensure a session exists before uploading (seamless blank-workbench Ctrl+V UX)
      let targetSessionId = activeSessionIdRef.current;
      if (!targetSessionId) {
        targetSessionId = await ensureActiveSession();
        if (!targetSessionId) {
          showToast("自动创建排障会话失败，请稍后重试", "error");
          return [];
        }
      }

      const existing = draftsBySessionRef.current[targetSessionId] ?? [];
      const remainingSlots = Math.max(
        0,
        MAX_ATTACHMENTS_PER_MESSAGE - existing.length
      );
      if (remainingSlots === 0) {
        showToast(
          `单条消息最多附加 ${MAX_ATTACHMENTS_PER_MESSAGE} 个附件，请先移除已有草稿后再添加。`,
          "warning"
        );
        return [];
      }

      const accepted = validItems.slice(0, remainingSlots);
      if (validItems.length > remainingSlots) {
        showToast(
          `单条消息最多附加 ${MAX_ATTACHMENTS_PER_MESSAGE} 个附件，已自动取前 ${remainingSlots} 个，其余已忽略。`,
          "warning"
        );
      }

      const newDrafts: DraftAttachment[] = accepted.map((entry, idx) => ({
        localId: `draft-${Date.now()}-${idx}-${Math.random().toString(36).slice(2, 7)}`,
        kind: entry.kind,
        file: entry.file,
        previewUrl:
          entry.kind === "image" ? URL.createObjectURL(entry.file) : "",
        filename:
          entry.file.name ||
          (entry.kind === "image"
            ? `screenshot-${idx + 1}.png`
            : `attachment-${idx + 1}.log`),
        mimeType: entry.mimeType,
        sizeBytes: entry.file.size,
        width: 0,
        height: 0,
        pasteUndoText:
          idx === 0 && entry.kind === "text_log"
            ? options?.pasteUndoText
            : undefined,
        status: entry.kind === "image" ? "preparing" : "uploading",
      }));

      setDraftsBySession((prev) => ({
        ...prev,
        [targetSessionId!]: [...(prev[targetSessionId!] ?? []), ...newDrafts],
      }));

      // Keep draftsBySessionRef immediately in sync before starting async upload
      draftsBySessionRef.current = {
        ...draftsBySessionRef.current,
        [targetSessionId]: [
          ...(draftsBySessionRef.current[targetSessionId] ?? []),
          ...newDrafts,
        ],
      };

      const createdLocalIds = newDrafts.map((d) => d.localId);

      // Upload with bounded concurrency (max 2 parallel)
      const queue = [...newDrafts];
      const workerCount = Math.min(2, queue.length);
      const workers = Array.from({ length: workerCount }, async () => {
        while (queue.length > 0) {
          const item = queue.shift();
          if (!item) break;
          await runDraftUpload(
            targetSessionId!,
            item.localId,
            item.kind,
            item.file
          );
        }
      });
      void Promise.all(workers);

      return createdLocalIds;
    },
    [
      activeProvider,
      ensureActiveSession,
      runDraftUpload,
      showToast,
      supportsVision,
    ]
  );

  const addPastedTextAsLog = useCallback(
    async (rawText: string): Promise<string | null> => {
      const file = createPastedLogFile(rawText);
      const ids = await addDraftFiles([file], { pasteUndoText: rawText });
      return ids[0] ?? null;
    },
    [addDraftFiles]
  );

  const retryDraftAttachment = useCallback(
    (localId: string) => {
      const sessionKey = activeSessionIdRef.current;
      if (!sessionKey) return;
      const draft = (draftsBySessionRef.current[sessionKey] ?? []).find(
        (d) => d.localId === localId
      );
      if (!draft) return;
      void runDraftUpload(
        sessionKey,
        draft.localId,
        draft.kind,
        draft.file,
        draft.preparedFile
      );
    },
    [runDraftUpload]
  );

  const removeDraftAttachment = useCallback(
    async (localId: string) => {
      const sessionKey = activeSessionIdRef.current ?? PENDING_DRAFT_SESSION_KEY;
      const list = draftsBySessionRef.current[sessionKey] ?? [];
      const target = list.find((d) => d.localId === localId);
      if (!target) return;

      const controller = uploadAbortControllersRef.current.get(localId);
      if (controller) {
        controller.abort();
        uploadAbortControllersRef.current.delete(localId);
      }

      setDraftsBySession((prev) => ({
        ...prev,
        [sessionKey]: (prev[sessionKey] ?? []).filter(
          (d) => d.localId !== localId
        ),
      }));
      safeRevokeObjectUrl(target.previewUrl);

      if (
        !isDemoMode &&
        target.status === "ready" &&
        target.attachment?.id &&
        sessionKey !== PENDING_DRAFT_SESSION_KEY
      ) {
        try {
          await api.sessions.deleteAttachment(sessionKey, target.attachment.id);
        } catch (err) {
          // Best effort: ignore if already deleted/not found
          const msg = formatAttachmentAPIError(err, "");
          if (msg && !msg.includes("不存在")) {
            showToast(msg, "warning");
          }
        }
      }
    },
    [isDemoMode, safeRevokeObjectUrl, showToast]
  );

  const revertPasteToText = useCallback(
    async (localId: string): Promise<string | null> => {
      const sessionKey = activeSessionIdRef.current ?? PENDING_DRAFT_SESSION_KEY;
      const list = draftsBySessionRef.current[sessionKey] ?? [];
      const target = list.find((d) => d.localId === localId);
      if (!target) return null;
      const originalText = target.pasteUndoText ?? null;
      await removeDraftAttachment(localId);
      return originalText;
    },
    [removeDraftAttachment]
  );

  const openLogPreview = useCallback(
    (
      attachment: MessageAttachment,
      options?: { highlightStartLine?: number; highlightEndLine?: number }
    ) => {
      const sid = attachment.session_id || activeSessionIdRef.current;
      if (!sid) return;
      setLogPreviewDrawer({
        open: true,
        sessionId: sid,
        attachment: {
          ...attachment,
          kind: "text_log",
          session_id: sid,
        },
        highlightStartLine: options?.highlightStartLine,
        highlightEndLine: options?.highlightEndLine,
      });
    },
    []
  );

  const openLogPreviewById = useCallback(
    (
      attachmentId: string,
      options?: {
        filename?: string;
        highlightStartLine?: number;
        highlightEndLine?: number;
      }
    ) => {
      const cleanId = attachmentId.trim();
      const sid = activeSessionIdRef.current;
      if (!cleanId || !sid) return;

      let matched: MessageAttachment | null = null;
      for (const msg of messagesRef.current) {
        const found = msg.attachments?.find((a) => a.id === cleanId);
        if (found) {
          matched = found;
          break;
        }
      }
      if (!matched) {
        const draftMatch = (draftsBySessionRef.current[sid] ?? []).find(
          (d) => d.attachment?.id === cleanId
        );
        if (draftMatch?.attachment) {
          matched = draftMatch.attachment;
        }
      }

      const targetAttachment: MessageAttachment = matched ?? {
        id: cleanId,
        session_id: sid,
        kind: "text_log",
        mime_type: "text/plain; charset=utf-8",
        filename: options?.filename || `${cleanId}.log`,
        size_bytes: 0,
        width: 0,
        height: 0,
        url: `/api/v1/sessions/${encodeURIComponent(sid)}/attachments/${encodeURIComponent(cleanId)}`,
      };

      openLogPreview(targetAttachment, {
        highlightStartLine: options?.highlightStartLine,
        highlightEndLine: options?.highlightEndLine,
      });
    },
    [openLogPreview]
  );

  const closeLogPreview = useCallback(() => {
    setLogPreviewDrawer((prev) => ({ ...prev, open: false }));
  }, []);

  const handleRemotePreviewLoaded = useCallback(
    (attachmentId: string) => {
      const existingUrl = localPreviewUrlByAttachmentIdRef.current[attachmentId];
      if (!existingUrl) return;
      setLocalPreviewUrlByAttachmentId((prev) => {
        if (!(attachmentId in prev)) return prev;
        const next = { ...prev };
        delete next[attachmentId];
        return next;
      });
      // Delay revoke slightly to ensure smooth opacity fade has completed
      setTimeout(() => {
        safeRevokeObjectUrl(existingUrl);
      }, 300);
    },
    [safeRevokeObjectUrl]
  );

  // =========================================================================
  // Chat, Approval & Step-Limit Actions
  // =========================================================================

  const sendMessage = useCallback(
    async (content: string) => {
      const trimmed = content.trim();
      let targetSessionId = activeSessionIdRef.current;
      if (!targetSessionId) {
        if (!trimmed) return;
        targetSessionId = await ensureActiveSession();
        if (!targetSessionId) return;
      }

      const currentDrafts = draftsBySessionRef.current[targetSessionId] ?? [];
      const hasUploading = currentDrafts.some(
        (d) => d.status === "preparing" || d.status === "uploading"
      );
      const hasFailed = currentDrafts.some((d) => d.status === "error");
      if (hasUploading || hasFailed) {
        showToast(
          hasUploading
            ? "请等待附件上传完成后再发送"
            : "存在上传失败的附件，请重试或移除后再发送",
          "warning"
        );
        return;
      }

      const readyDrafts = currentDrafts.filter(
        (d) => d.status === "ready" && Boolean(d.attachment)
      );
      if (!trimmed && readyDrafts.length === 0) return;

      const hasReadyImageDrafts = readyDrafts.some((d) => d.kind === "image");
      if (hasReadyImageDrafts && !supportsVision) {
        showToast(
          "当前模型不支持图片输入，请切换视觉模型或移除待发图片后再发送。",
          "warning",
          { actionLabel: "前往设置", actionTo: "/settings?tab=llm" }
        );
        return;
      }

      const readyAttachments = readyDrafts.map((d) => d.attachment!);
      const attachmentIds = readyAttachments.map((a) => a.id);

      // Transfer local blob preview URLs to message-stream handoff map (zero flicker!)
      if (readyDrafts.length > 0) {
        const previewPatch: Record<string, string> = {};
        for (const d of readyDrafts) {
          if (d.kind === "image" && d.attachment?.id && d.previewUrl) {
            previewPatch[d.attachment.id] = d.previewUrl;
          }
        }
        if (Object.keys(previewPatch).length > 0) {
          setLocalPreviewUrlByAttachmentId((prev) => ({
            ...prev,
            ...previewPatch,
          }));
        }
        setDraftsBySession((prev) => ({
          ...prev,
          [targetSessionId!]: [],
        }));
      }

      const optimisticId = `msg-user-${Date.now()}`;
      const optimisticMsg: WorkbenchMessageItem = {
        id: optimisticId,
        session_id: targetSessionId,
        role: "user",
        content: trimmed,
        attachments: readyAttachments.length > 0 ? readyAttachments : undefined,
        created_at: new Date().toISOString(),
        isOptimistic: true,
      };
      setMessages((prev) => [...prev, optimisticMsg]);
      setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
      clearDeepLinkUrlAnchor();
      promoteDetachedActiveIfUnfiltered(targetSessionId, {
        updatedAt: optimisticMsg.created_at,
      });

      if (isDemoMode) {
        clearDemoStreamTimers();
        setIsRunning(true);
        const startedIso = new Date().toISOString();
        const demoPromptLabel =
          trimmed || `[${readyAttachments.length} 张排障截图]`;
        const reasoningChunks = [
          "1. 正在读取当前会话已绑定节点的拓扑与指标快照...\n",
          "2. 结合历史排障上下文检查最新命令执行结果与待审批任务...\n",
        ];
        const contentChunks = [
          `已收到指令「${demoPromptLabel}」，正在演练模式下流式输出分析结论：\n\n`,
          "- **链路检查**：`app-01 -> gw-01 -> db-01` 中继隧道延迟正常（2.4ms）；\n",
          "- **配置核查**：`pg_hba.conf` 已备份，待执行 L2 平滑重载；\n",
          "- **风险拦截**：L3 危险清理命令已强制锁定，需显式拒绝或取消；\n\n",
          "您可以继续测试右侧多轮时间线跳转、流式输出期间向上翻阅历史（不被强行拉回）以及点击底部回底按钮恢复自动跟随。",
        ];

        resetStreamingDraft({
          content: "",
          reasoning: reasoningChunks[0],
          createdAt: startedIso,
        });

        let accReasoning = reasoningChunks[0];
        let accContent = "";
        const scheduleStep = (delayMs: number, fn: () => void) => {
          const id = setTimeout(() => {
            if (activeSessionIdRef.current !== targetSessionId) return;
            fn();
          }, delayMs);
          demoStreamTimersRef.current.push(id);
        };

        scheduleStep(350, () => {
          accReasoning += reasoningChunks[1];
          resetStreamingDraft({
            content: accContent,
            reasoning: accReasoning,
            createdAt: startedIso,
          });
        });

        contentChunks.forEach((chunk, idx) => {
          scheduleStep(750 + idx * 420, () => {
            accContent += chunk;
            resetStreamingDraft({
              content: accContent,
              reasoning: accReasoning,
              createdAt: startedIso,
            });
          });
        });

        scheduleStep(750 + contentChunks.length * 420 + 250, () => {
          resetStreamingDraft(null);
          setIsRunning(false);
          setMessages((prev) => [
            ...prev,
            normalizeWorkbenchMessage({
              id: `msg-ai-demo-${Date.now()}`,
              session_id: targetSessionId!,
              role: "assistant",
              content: accContent,
              reasoning_content: accReasoning,
              created_at: new Date().toISOString(),
            }),
          ]);
        });
        return;
      }

      setIsSendingMessage(true);
      sseRunStateUpdatedAtRef.current = {
        sessionId: targetSessionId,
        at: Date.now(),
      };
      setIsRunning(true);
      setReasoningExpandedById((prev) => clearStreamingReasoningExpanded(prev));
      resetStreamingDraft({
        content: "",
        reasoning: "",
        createdAt: new Date().toISOString(),
      });
      try {
        const res = await api.sessions.sendMessage(targetSessionId, {
          content: trimmed,
          ...(attachmentIds.length > 0 ? { attachment_ids: attachmentIds } : {}),
        });
        if (res?.message_id) {
          const confirmedId = res.message_id;
          sseMessageArrivalTimeRef.current.set(confirmedId, Date.now());
          setMessages((prev) => {
            const alreadyLoaded = prev.some((m) => m.id === confirmedId);
            if (alreadyLoaded) {
              return prev.filter((m) => m.id !== optimisticId);
            }
            return prev.map((m) =>
              m.id === optimisticId
                ? {
                    ...m,
                    id: confirmedId,
                    isOptimistic: undefined,
                    attachments:
                      res.attachments && res.attachments.length > 0
                        ? res.attachments
                        : m.attachments,
                  }
                : m
            );
          });
        }
      } catch (err) {
        sseRunStateUpdatedAtRef.current = {
          sessionId: targetSessionId,
          at: Date.now(),
        };
        setIsRunning(false);
        resetStreamingDraft(null);
        // Roll back optimistic message and restore ready drafts so user doesn't lose uploads
        setMessages((prev) => prev.filter((m) => m.id !== optimisticId));
        if (readyDrafts.length > 0) {
          setDraftsBySession((prev) => ({
            ...prev,
            [targetSessionId!]: [
              ...readyDrafts,
              ...(prev[targetSessionId!] ?? []),
            ],
          }));
        }
        setError(formatAttachmentAPIError(err, "发送消息失败"));
      } finally {
        setIsSendingMessage(false);
      }
    },
    [
      clearDeepLinkUrlAnchor,
      clearDemoStreamTimers,
      ensureActiveSession,
      isDemoMode,
      promoteDetachedActiveIfUnfiltered,
      resetStreamingDraft,
      showToast,
      supportsVision,
    ]
  );

  const dispatchApprovalDecisionLocked = useCallback(
    async (
      item: PendingApprovalItem,
      decision: ApprovalDecisionRequest
    ): Promise<ApprovalActionResult> => {
      // SEC-02: Strict cross-session guard immediately before dispatch
      if (!isApprovalBoundToSession(item, activeSessionIdRef.current)) {
        console.warn(
          "[WorkbenchController] Blocked cross-session approval submission:",
          item.approvalId,
          item.sessionId,
          "active:",
          activeSessionIdRef.current
        );
        return {
          ok: false,
          errorMessage: "该审批项不属于当前活跃会话，已中止提交。",
        };
      }

      const taskId = item.approvalId;
      const targetCard = toolCardsRef.current.find((c) => c.taskId === taskId);
      if (!targetCard) {
        return {
          ok: false,
          errorMessage: "未找到对应的待审批命令，可能已被其他终端处理。",
        };
      }

      // Hard safety guard on client side: L3 requires confirm_high_risk=true when approving/modifying
      if (
        targetCard.riskLevel === "L3" &&
        decision.action !== "reject" &&
        !decision.confirm_high_risk
      ) {
        return {
          ok: false,
          errorMessage: "L3 高危红线命令必须先勾选风险确认框才可批准执行",
        };
      }

      try {
        if (isDemoMode) {
          if (decision.action === "reject") {
            setToolCards((prev) =>
              prev.map((c) =>
                c.taskId === taskId
                  ? {
                      ...c,
                      status: "rejected",
                      triggerType: "rejected",
                      rejectReason: decision.reject_reason || "人工拒绝执行",
                      isPendingApproval: false,
                    }
                  : c
              )
            );
            return { ok: true };
          }

          const cmdToRun =
            decision.action === "modify" && decision.modified_command?.trim()
              ? decision.modified_command
              : targetCard.finalCommand;

          setToolCards((prev) =>
            prev.map((c) =>
              c.taskId === taskId
                ? {
                    ...c,
                    finalCommand: cmdToRun,
                    triggerType:
                      decision.action === "modify" ? "modified" : "approved",
                    status: "running",
                    startedAtMs: Date.now(),
                    outputText: `\x1b[36m[exec]\x1b[0m Dispatching to ${boundNodeById[c.nodeId]?.name || c.nodeId}: ${cmdToRun}\n`,
                    isPendingApproval: false,
                  }
                : c
            )
          );

          setTimeout(() => {
            setToolCards((prev) =>
              prev.map((c) =>
                c.taskId === taskId
                  ? {
                      ...c,
                      status: "success",
                      exitCode: 0,
                      durationMs: 520,
                      outputText:
                        c.outputText +
                        "\x1b[32m✓ Configuration reloaded cleanly (exit 0)\x1b[0m\n" +
                        (decision.action === "modify"
                          ? "\x1b[33m[APIS]\x1b[0m 已向 LLM 同步人工修改后的实际执行命令。\n"
                          : ""),
                    }
                  : c
              )
            );
          }, 700);
          return { ok: true };
        }

        await api.approvals.submit(taskId, decision);
        const now = Date.now();
        sseTaskMutationTimeRef.current.set(taskId, now);
        setToolCards((prev) =>
          prev.map((c) => {
            if (c.taskId !== taskId) return c;
            if (decision.action === "reject") {
              return {
                ...c,
                status: "rejected",
                triggerType: "rejected",
                rejectReason: decision.reject_reason,
                isPendingApproval: false,
              };
            }
            return {
              ...c,
              finalCommand:
                decision.action === "modify" && decision.modified_command
                  ? decision.modified_command
                  : c.finalCommand,
              triggerType:
                decision.action === "modify" ? "modified" : "approved",
              status: "running",
              startedAtMs: c.startedAtMs ?? now,
              isPendingApproval: false,
            };
          })
        );
        return { ok: true };
      } catch (err) {
        const errorMessage =
          err instanceof Error ? err.message : "提交审批结果失败，请稍后重试";
        return { ok: false, errorMessage };
      }
    },
    [boundNodeById, isDemoMode]
  );

  const submitApprovalWithResult = useCallback(
    async (
      item: PendingApprovalItem,
      decision: ApprovalDecisionRequest
    ): Promise<ApprovalActionResult> => {
      // SEC-02: Strict cross-session guard before acquiring lock
      if (!isApprovalBoundToSession(item, activeSessionIdRef.current)) {
        return {
          ok: false,
          errorMessage: "该审批项不属于当前活跃会话，已中止提交。",
        };
      }

      const taskId = item.approvalId;
      // SEC-03: Synchronous submission mutex lock per approvalId
      if (submittingApprovalIdsRef.current.has(taskId)) {
        return { ok: false };
      }
      submittingApprovalIdsRef.current.add(taskId);
      setSubmittingApprovalIds(new Set(submittingApprovalIdsRef.current));

      try {
        return await dispatchApprovalDecisionLocked(item, decision);
      } finally {
        submittingApprovalIdsRef.current.delete(taskId);
        setSubmittingApprovalIds(new Set(submittingApprovalIdsRef.current));
      }
    },
    [dispatchApprovalDecisionLocked]
  );

  const approvePendingItem = useCallback(
    (item: PendingApprovalItem): Promise<ApprovalActionResult> =>
      submitApprovalWithResult(item, {
        action: "approve",
        confirm_high_risk: item.riskLevel === "L3" ? true : undefined,
      }),
    [submitApprovalWithResult]
  );

  const approveModifiedPendingItem = useCallback(
    (
      item: PendingApprovalItem,
      modifiedCommand: string
    ): Promise<ApprovalActionResult> =>
      submitApprovalWithResult(item, {
        action: "modify",
        modified_command: modifiedCommand,
        confirm_high_risk: item.riskLevel === "L3" ? true : undefined,
      }),
    [submitApprovalWithResult]
  );

  const rejectPendingItem = useCallback(
    async (
      item: PendingApprovalItem,
      rejectReason?: string
    ): Promise<ApprovalActionResult> => {
      const validation = validateRejectReason(rejectReason ?? "");
      if (!validation.valid) {
        return {
          ok: false,
          errorMessage: validation.errorMessage || "拒绝原因不合法",
        };
      }
      return submitApprovalWithResult(item, {
        action: "reject",
        reject_reason: validation.normalized,
      });
    },
    [submitApprovalWithResult]
  );

  const batchApprovePendingItems = useCallback(
    async (
      items: ReadonlyArray<PendingApprovalItem>,
      options?: {
        expandedCommandIds?: Readonly<Record<string, boolean>>;
        onProgress?: (progress: BatchSubmitProgress) => void;
      }
    ): Promise<BatchSubmitProgress> => {
      // Freeze target snapshot immediately (SEC-07 anti-TOCTOU)
      const snapshot = Array.from(items);
      const activeSid = activeSessionIdRef.current ?? "";
      const expandedMap = options?.expandedCommandIds ?? {};
      const preFailedById: Record<string, string> = {};
      const eligibleItems: PendingApprovalItem[] = [];
      const seenIds = new Set<string>();

      for (const item of snapshot) {
        if (seenIds.has(item.approvalId)) continue;
        seenIds.add(item.approvalId);

        const eligibility = evaluateBatchApproveEligibility(
          item,
          activeSid,
          expandedMap,
          submittingApprovalIdsRef.current
        );
        if (!eligibility.eligible) {
          preFailedById[item.approvalId] =
            eligibility.reason === "session_mismatch"
              ? "该审批项不属于当前活跃会话，已中止提交。"
              : eligibility.reason === "l3_requires_individual_confirm"
                ? "L3 高危红线命令禁止批量批准，请单独确认。"
                : eligibility.reason === "truncated_requires_expand"
                  ? "命令存在截断内容，请展开完整命令后再批准。"
                  : "该审批项正在提交中，请勿重复操作。";
          continue;
        }
        eligibleItems.push(item);
      }

      // Synchronously acquire mutex lock for the entire snapshot (SEC-03)
      for (const item of eligibleItems) {
        submittingApprovalIdsRef.current.add(item.approvalId);
      }
      if (eligibleItems.length > 0) {
        setSubmittingApprovalIds(new Set(submittingApprovalIdsRef.current));
      }

      try {
        return await runBatchWithConcurrency(
          eligibleItems,
          "approve",
          async (item) => {
            try {
              return await dispatchApprovalDecisionLocked(item, {
                action: "approve",
              });
            } finally {
              submittingApprovalIdsRef.current.delete(item.approvalId);
              setSubmittingApprovalIds(
                new Set(submittingApprovalIdsRef.current)
              );
            }
          },
          {
            concurrency: BATCH_CONCURRENCY,
            onProgress: options?.onProgress,
            initialFailedById: preFailedById,
            totalOverride: seenIds.size,
          }
        );
      } finally {
        let changed = false;
        for (const item of eligibleItems) {
          if (submittingApprovalIdsRef.current.delete(item.approvalId)) {
            changed = true;
          }
        }
        if (changed) {
          setSubmittingApprovalIds(new Set(submittingApprovalIdsRef.current));
        }
      }
    },
    [dispatchApprovalDecisionLocked]
  );

  const batchRejectPendingItems = useCallback(
    async (
      items: ReadonlyArray<PendingApprovalItem>,
      rejectReason?: string,
      options?: {
        onProgress?: (progress: BatchSubmitProgress) => void;
      }
    ): Promise<BatchSubmitProgress> => {
      // Freeze target snapshot immediately (SEC-07 anti-TOCTOU)
      const snapshot = Array.from(items);
      const activeSid = activeSessionIdRef.current ?? "";
      const reasonValidation = validateRejectReason(rejectReason ?? "");
      const preFailedById: Record<string, string> = {};
      const eligibleItems: PendingApprovalItem[] = [];
      const seenIds = new Set<string>();

      if (!reasonValidation.valid) {
        const errMsg = reasonValidation.errorMessage || "拒绝原因不合法";
        for (const item of snapshot) {
          if (seenIds.has(item.approvalId)) continue;
          seenIds.add(item.approvalId);
          preFailedById[item.approvalId] = errMsg;
        }
        const invalidProgress: BatchSubmitProgress = {
          action: "reject",
          total: seenIds.size,
          completed: seenIds.size,
          succeededIds: [],
          failedById: preFailedById,
        };
        options?.onProgress?.(invalidProgress);
        return invalidProgress;
      }

      for (const item of snapshot) {
        if (seenIds.has(item.approvalId)) continue;
        seenIds.add(item.approvalId);

        if (!isApprovalBoundToSession(item, activeSid)) {
          preFailedById[item.approvalId] =
            "该审批项不属于当前活跃会话，已中止提交。";
          continue;
        }
        if (submittingApprovalIdsRef.current.has(item.approvalId)) {
          preFailedById[item.approvalId] = "该审批项正在提交中，请勿重复操作。";
          continue;
        }
        eligibleItems.push(item);
      }

      // Synchronously acquire mutex lock for the entire snapshot (SEC-03)
      for (const item of eligibleItems) {
        submittingApprovalIdsRef.current.add(item.approvalId);
      }
      if (eligibleItems.length > 0) {
        setSubmittingApprovalIds(new Set(submittingApprovalIdsRef.current));
      }

      try {
        return await runBatchWithConcurrency(
          eligibleItems,
          "reject",
          async (item) => {
            try {
              return await dispatchApprovalDecisionLocked(item, {
                action: "reject",
                reject_reason: reasonValidation.normalized,
              });
            } finally {
              submittingApprovalIdsRef.current.delete(item.approvalId);
              setSubmittingApprovalIds(
                new Set(submittingApprovalIdsRef.current)
              );
            }
          },
          {
            concurrency: BATCH_CONCURRENCY,
            onProgress: options?.onProgress,
            initialFailedById: preFailedById,
            totalOverride: seenIds.size,
          }
        );
      } finally {
        let changed = false;
        for (const item of eligibleItems) {
          if (submittingApprovalIdsRef.current.delete(item.approvalId)) {
            changed = true;
          }
        }
        if (changed) {
          setSubmittingApprovalIds(new Set(submittingApprovalIdsRef.current));
        }
      }
    },
    [dispatchApprovalDecisionLocked]
  );

  const submitApproval = useCallback(
    async (taskId: string, decision: ApprovalDecisionRequest) => {
      const targetCard = toolCards.find((c) => c.taskId === taskId);
      if (!targetCard) return;

      // Hard safety guard on client side: L3 requires confirm_high_risk=true when approving/modifying
      if (
        targetCard.riskLevel === "L3" &&
        decision.action !== "reject" &&
        !decision.confirm_high_risk
      ) {
        setError("L3 高危红线命令必须先勾选风险确认框才可批准执行");
        return;
      }

      if (isDemoMode) {
        if (decision.action === "reject") {
          setToolCards((prev) =>
            prev.map((c) =>
              c.taskId === taskId
                ? {
                    ...c,
                    status: "rejected",
                    triggerType: "rejected",
                    rejectReason: decision.reject_reason || "人工拒绝执行",
                    isPendingApproval: false,
                  }
                : c
            )
          );
          return;
        }

        const cmdToRun =
          decision.action === "modify" && decision.modified_command?.trim()
            ? decision.modified_command.trim()
            : targetCard.finalCommand;

        setToolCards((prev) =>
          prev.map((c) =>
            c.taskId === taskId
              ? {
                  ...c,
                  finalCommand: cmdToRun,
                  triggerType:
                    decision.action === "modify" ? "modified" : "approved",
                  status: "running",
                  startedAtMs: Date.now(),
                  outputText: `\x1b[36m[exec]\x1b[0m Dispatching to ${boundNodeById[c.nodeId]?.name || c.nodeId}: ${cmdToRun}\n`,
                  isPendingApproval: false,
                }
              : c
          )
        );

        setTimeout(() => {
          setToolCards((prev) =>
            prev.map((c) =>
              c.taskId === taskId
                ? {
                    ...c,
                    status: "success",
                    exitCode: 0,
                    durationMs: 520,
                    outputText:
                      c.outputText +
                      "\x1b[32m✓ Configuration reloaded cleanly (exit 0)\x1b[0m\n" +
                      (decision.action === "modify"
                        ? "\x1b[33m[APIS]\x1b[0m 已向 LLM 同步人工修改后的实际执行命令。\n"
                        : ""),
                  }
                : c
            )
          );
        }, 700);
        return;
      }

      try {
        await api.approvals.submit(taskId, decision);
        const now = Date.now();
        sseTaskMutationTimeRef.current.set(taskId, now);
        setToolCards((prev) =>
          prev.map((c) => {
            if (c.taskId !== taskId) return c;
            if (decision.action === "reject") {
              return {
                ...c,
                status: "rejected",
                triggerType: "rejected",
                rejectReason: decision.reject_reason,
                isPendingApproval: false,
              };
            }
            return {
              ...c,
              finalCommand:
                decision.action === "modify" && decision.modified_command
                  ? decision.modified_command
                  : c.finalCommand,
              triggerType:
                decision.action === "modify" ? "modified" : "approved",
              status: "running",
              startedAtMs: c.startedAtMs ?? now,
              isPendingApproval: false,
            };
          })
        );
      } catch (err) {
        setError(err instanceof Error ? err.message : "提交审批结果失败");
      }
    },
    [boundNodeById, isDemoMode, toolCards]
  );

  const submitBatchL2 = useCallback(
    async (
      action: "approve" | "reject",
      candidateTaskIds: string[],
      rejectReason?: string
    ) => {
      // STRICT SAFETY RULE: L3 red-line commands can NEVER be batch approved.
      const eligibleCards = toolCards.filter(
        (c) =>
          candidateTaskIds.includes(c.taskId) &&
          c.status === "pending" &&
          c.riskLevel === "L2"
      );
      if (eligibleCards.length === 0) return;

      if (isDemoMode) {
        for (const card of eligibleCards) {
          await submitApproval(card.taskId, {
            action,
            reject_reason: action === "reject" ? rejectReason : undefined,
          });
        }
        return;
      }

      try {
        await api.approvals.submitBatch(
          eligibleCards.map((c) => ({
            task_id: c.taskId,
            action,
            reject_reason: action === "reject" ? rejectReason : undefined,
          }))
        );
        const idSet = new Set(eligibleCards.map((c) => c.taskId));
        const now = Date.now();
        for (const id of idSet) {
          sseTaskMutationTimeRef.current.set(id, now);
        }
        setToolCards((prev) =>
          prev.map((c) => {
            if (!idSet.has(c.taskId)) return c;
            if (action === "reject") {
              return {
                ...c,
                status: "rejected",
                triggerType: "rejected",
                rejectReason,
                isPendingApproval: false,
              };
            }
            return {
              ...c,
              status: "running",
              triggerType: "approved",
              startedAtMs: c.startedAtMs ?? now,
              isPendingApproval: false,
            };
          })
        );
      } catch (err) {
        setError(err instanceof Error ? err.message : "批量审批提交失败");
      }
    },
    [isDemoMode, submitApproval, toolCards]
  );

  const continueSteps = useCallback(
    async (extraSteps = 10) => {
      if (!activeSessionId) return;
      setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 + extraSteps });
      if (isDemoMode) {
        setMessages((prev) => [
          ...prev,
          {
            id: `sys-continue-${Date.now()}`,
            session_id: activeSessionId,
            role: "system",
            content: `— 已放行继续排查（+${extraSteps} 步） —`,
            created_at: new Date().toISOString(),
          },
        ]);
        return;
      }

      sseRunStateUpdatedAtRef.current = {
        sessionId: activeSessionId,
        at: Date.now(),
      };
      setIsRunning(true);
      try {
        await api.sessions.continueRun(activeSessionId, extraSteps);
      } catch (err) {
        sseRunStateUpdatedAtRef.current = {
          sessionId: activeSessionId,
          at: Date.now(),
        };
        setIsRunning(false);
        setError(err instanceof Error ? err.message : "继续排查请求失败");
      }
    },
    [activeSessionId, isDemoMode]
  );

  const summarizeNow = useCallback(async () => {
    if (!activeSessionId) return;
    setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
    if (isDemoMode) {
      setMessages((prev) => [
        ...prev,
        {
          id: `msg-summary-demo-${Date.now()}`,
          session_id: activeSessionId,
          role: "assistant",
          content:
            "【排障总结】根因已确认为 `db-01` 的 `pg_hba.conf` 缺少 `app-01 (10.0.0.10/32)` 授权条目，已自动备份原配置，待审批执行 `systemctl reload postgresql` 后即可恢复。",
          created_at: new Date().toISOString(),
        },
      ]);
      return;
    }

    sseRunStateUpdatedAtRef.current = {
      sessionId: activeSessionId,
      at: Date.now(),
    };
    setIsRunning(true);
    try {
      await api.sessions.summarize(activeSessionId);
    } catch (err) {
      sseRunStateUpdatedAtRef.current = {
        sessionId: activeSessionId,
        at: Date.now(),
      };
      setIsRunning(false);
      setError(err instanceof Error ? err.message : "请求总结失败");
    }
  }, [activeSessionId, isDemoMode]);

  // =========================================================================
  // Assemble Chronological Timeline (Messages + Grouped Tool Cards)
  // =========================================================================

  const timeline = useMemo<TimelineItem[]>(() => {
    return assembleWorkbenchTimeline(messages, toolCards, streamingDraft);
  }, [messages, streamingDraft, toolCards]);

  const forkBoundaryAnalysis = useMemo(
    () => analyzeForkBoundaries(messages),
    [messages]
  );

  const forkSession = useCallback(
    async (
      sourceSessionId: string,
      upToMessageId: string,
      title: string,
      signal: AbortSignal
    ): Promise<ForkSessionResponse> => {
      if (isDemoMode && demoRef.current) {
        const ds = demoRef.current;
        const srcMessages = ds.messagesBySession[sourceSessionId] ?? [];
        const boundaryIdx = srcMessages.findIndex(
          (m) => m.id === upToMessageId
        );
        if (boundaryIdx < 0) {
          throw new APIError("boundary message not found", 404, {
            code: "NOT_FOUND",
          });
        }
        const srcSess =
          ds.sessions.find((s) => s.id === sourceSessionId) ?? null;
        const nowIso = new Date().toISOString();
        const newId = `sess_demo_fork_${Date.now()}`;
        const copiedSlice = srcMessages.slice(0, boundaryIdx + 1).map((m, i) => ({
          ...m,
          id: `msg_fork_${Date.now()}_${i + 1}`,
          session_id: newId,
        }));
        const srcBindings = ds.sessionNodesBySession[sourceSessionId] ?? [];
        const copiedBindings = srcBindings.map((b) => ({
          ...b,
          session_id: newId,
        }));
        const newSessionDTO: SessionDTO = {
          id: newId,
          title,
          title_source: "manual",
          llm_provider_id: srcSess?.llm_provider_id ?? null,
          auto_mode_until: null,
          affinity_epoch: 0,
          affinity_key: `${newId}-e0`,
          supports_affinity_routing: true,
          prompt_frozen: true,
          cache_stats: null,
          context_budget: srcSess?.context_budget ?? null,
          rollup_state: null,
          forked_from_session_id: sourceSessionId,
          forked_from_message_id: upToMessageId,
          forked_from_title: srcSess?.title || "演示会话",
          created_at: nowIso,
          updated_at: nowIso,
          nodes: copiedBindings,
          pending_approvals_count: 0,
          is_running: false,
        };
        ds.sessions.unshift(newSessionDTO);
        ds.sessionNodesBySession[newId] = copiedBindings;
        ds.messagesBySession[newId] = copiedSlice;
        ds.executionsBySession[newId] = [];
        ds.approvalsBySession[newId] = [];
        return {
          session: newSessionDTO,
          redirect_url: `/workbench?session=${encodeURIComponent(newId)}`,
          copied_message_count: copiedSlice.length,
          copied_attachment_count: 0,
          omitted_attachment_count: 0,
          retained_node_ids: copiedBindings.map((b) => b.node_id),
          dropped_node_ids: [],
          rollup_preserved: false,
        };
      }

      return api.sessions.fork(
        sourceSessionId,
        { up_to_message_id: upToMessageId, title },
        signal
      );
    },
    [isDemoMode]
  );

  const completeForkSession = useCallback(
    async (res: ForkSessionResponse) => {
      const newItem = normalizeSessionItem(res.session);
      const newId = newItem.id;

      // Advance list fetch guard & refresh sidebar cleanly so the new branch appears immediately.
      if (countActiveSessionFilters(sessionFiltersRef.current) > 0) {
        const cleared = { ...DEFAULT_SESSION_LIST_FILTERS };
        sessionFiltersRef.current = cleared;
        setSessionFilters(cleared);
        await fetchSessionsPage(cleared, { offset: 0, append: false, silent: true });
      } else {
        setSessions((prev) => {
          const { next, added } = promoteSessionToTop(prev, newItem);
          if (added) {
            setSessionsTotal((t) => Math.max(next.length, t + 1));
          }
          return next;
        });
        await fetchSessionsPage(sessionFiltersRef.current, {
          offset: 0,
          append: false,
          silent: true,
        });
      }

      detachedActiveSessionRef.current = null;
      setDetachedActiveSession(null);
      setPendingDeepLink(null);
      activeSessionIdRef.current = newId;
      setActiveSessionId(newId);
      setReasoningExpandedById({});
      syncUrlParams({ sessionId: newId }, { replace: false });
      await loadSessionDetail(newId);

      const toastInfo = buildForkSuccessToast(res);
      showToast(toastInfo.message, toastInfo.tone, { durationMs: 6500 });
    },
    [fetchSessionsPage, loadSessionDetail, showToast, syncUrlParams]
  );

  const fetchSessionDiagnostics = useCallback(
    async (
      sessionId: string,
      signal: AbortSignal
    ): Promise<SessionDiagnosticsResponse> => {
      if (isDemoMode && demoRef.current) {
        const ds = demoRef.current;
        const sess =
          ds.sessions.find((s) => s.id === sessionId) ?? ds.sessions[0];
        const msgs = ds.messagesBySession[sessionId] ?? [];
        const execs = ds.executionsBySession[sessionId] ?? [];
        const sortedExecs = [...execs]
          .sort((a, b) => (b.duration_ms || 0) - (a.duration_ms || 0))
          .slice(0, 10);
        const l1 = execs.filter((e) => e.risk_level === "L1").length;
        const l2 = execs.filter((e) => e.risk_level === "L2").length;
        const l3 = execs.filter((e) => e.risk_level === "L3").length;
        const totalDur = execs.reduce((acc, e) => acc + (e.duration_ms || 0), 0);
        const avgDur = execs.length > 0 ? Math.round(totalDur / execs.length) : 0;
        const p95Dur =
          sortedExecs.length > 0 ? sortedExecs[0].duration_ms || 0 : 0;
        const byStatus: Record<string, number> = {};
        for (const e of execs) {
          byStatus[e.status] = (byStatus[e.status] ?? 0) + 1;
        }
        const parentId = sess?.forked_from_session_id || "";
        const parentSess = parentId
          ? ds.sessions.find((s) => s.id === parentId)
          : undefined;
        const hasParent = Boolean(parentId || sess?.forked_from_title);
        const childForks = ds.sessions
          .filter((s) => s.forked_from_session_id === sessionId)
          .map((c) => ({
            id: c.id,
            title: c.title,
            forked_from_message_id: c.forked_from_message_id || "",
            created_at: c.created_at,
            updated_at: c.updated_at,
          }));
        return {
          session_id: sessionId,
          title: sess?.title || "演示会话",
          created_at: sess?.created_at || new Date().toISOString(),
          updated_at: sess?.updated_at || new Date().toISOString(),
          message_count: msgs.length,
          cache_and_context: {
            prompt_frozen: true,
            affinity_epoch: sess?.affinity_epoch ?? 1,
            rollup_active: Boolean(sess?.rollup_state?.anchor_message_id),
            rollup_anchor_message_id: sess?.rollup_state?.anchor_message_id,
            skills_tool_enabled: true,
            subagent_tool_enabled: true,
            log_inspect_tool_enabled: true,
            known_node_count: (ds.sessionNodesBySession[sessionId] ?? []).length,
            log_attachments_count: 0,
            log_attachments_total_bytes: 0,
            log_inspect_calls_count: 0,
            requests: 6,
            cache_hit_requests: 5,
            total_input_tokens: 9200,
            total_cache_read_tokens: 34800,
            total_cache_write_tokens: 4100,
            total_output_tokens: 4200,
            total_prompt_tokens: 48100,
            cache_hit_rate: 34800 / 48100,
            last_hit_rate: 0.78,
            last_context_tokens: 12400,
            rollup_count: sess?.rollup_state?.rollup_count ?? 0,
            warming_count: 1,
            last_provider_type: "deepseek",
            last_model_id: "deepseek-chat",
            cache_stats: {
              requests: 6,
              cache_hit_requests: 5,
              total_input_tokens: 9200,
              total_cache_read_tokens: 34800,
              total_cache_write_tokens: 4100,
              total_output_tokens: 4200,
              last_input_tokens: 1800,
              last_cache_read_tokens: 6400,
              last_cache_write_tokens: 0,
              last_context_tokens: 12400,
              last_hit_rate: 0.78,
              avg_hit_rate: 34800 / 48100,
            },
          },
          commands: {
            total_count: execs.length,
            l1_count: l1,
            l2_count: l2,
            l3_count: l3,
            by_status: byStatus,
            finished_count: execs.length,
            total_duration_ms: totalDur,
            avg_duration_ms: avgDur,
            p95_duration_ms: p95Dur,
            slowest_commands: sortedExecs.map((e) => ({
              id: e.id,
              node_id: e.node_id,
              original_command: e.original_command,
              final_command: e.final_command,
              risk_level: e.risk_level,
              trigger_type: e.trigger_type,
              status: e.status,
              exit_code: e.exit_code ?? null,
              duration_ms: e.duration_ms || 0,
              created_at: e.created_at,
            })),
          },
          subagents: {
            total_runs: 1,
            by_status: { completed: 1 },
            total_steps: 4,
            total_duration_ms: 6800,
            total_prompt_tokens: 14200,
            total_completion_tokens: 1950,
            total_cached_tokens: 7100,
            cache_hit_rate: 0.5,
            recent_runs: [
              {
                id: "trg_demo_01",
                origin_kind: "web_subagent",
                objective: "排查 app-01 与 db-01 5432 端口连通性及 pg_hba.conf 认证拒绝",
                status: "completed",
                steps_used: 4,
                max_steps: 8,
                node_ids: ["node_app01", "node_db01"],
                model_id: "deepseek-chat",
                prompt_tokens: 14200,
                completion_tokens: 1950,
                cached_tokens: 7100,
                duration_ms: 6800,
                started_at: new Date(Date.now() - 600_000).toISOString(),
                finished_at: new Date(Date.now() - 593_200).toISOString(),
                created_at: new Date(Date.now() - 600_000).toISOString(),
              },
            ],
          },
          lineage: {
            has_parent: hasParent,
            parent_exists: Boolean(parentSess),
            parent_deleted: hasParent && !parentSess,
            parent_session_id: parentSess?.id,
            parent_title: parentSess?.title,
            forked_from_message_id: sess?.forked_from_message_id,
            forked_from_title: sess?.forked_from_title,
            child_forks: childForks,
            total_child_forks: childForks.length,
          },
        };
      }
      return api.sessions.diagnostics(sessionId, signal);
    },
    [isDemoMode]
  );

  return {
    isDemoMode,
    loading,
    sessionLoading,
    error,
    clearError: () => setError(null),
    toast,
    showToast,
    dismissToast,
    sseStatus,
    sessions,
    sessionsTotal,
    sessionsHasMore,
    sessionsLoadingList,
    sessionsLoadingMore,
    sessionFilters,
    activeFilterCount,
    updateSessionFilters,
    resetSessionFilters,
    loadMoreSessions,
    activeSessionId,
    loadedSessionId,
    activeSession,
    pendingDeepLink,
    clearPendingDeepLink,
    notifyDeepLinkNotFound,
    clearDeepLinkUrlAnchor,
    navigateToSearchHit,
    searchSessions,
    activeProvider,
    supportsVision,
    allNodes: mergedAllNodes,
    boundNodes,
    boundNodeById,
    providers,
    timeline,
    forkableMessageIds: forkBoundaryAnalysis.forkableMessageIds,
    toolGroupBoundaryByGroupKey: forkBoundaryAnalysis.toolGroupBoundaryByGroupKey,
    messageCountByBoundaryId: forkBoundaryAnalysis.messageCountByBoundaryId,
    forkSession,
    completeForkSession,
    fetchSessionDiagnostics,
    draftAttachments: activeDraftAttachments,
    localPreviewUrlByAttachmentId,
    isSendingMessage,
    reasoningExpandedById,
    toggleReasoningPanel,
    pendingApprovalCards,
    pendingApprovals,
    submittingApprovalIds,
    serverClockOffsetMs,
    approvePendingItem,
    approveModifiedPendingItem,
    rejectPendingItem,
    batchApprovePendingItems,
    batchRejectPendingItems,
    isRunning,
    rotatingAffinity,
    compactingSession,
    canCompactSession,
    compactFeedback,
    stepLimit,
    autoModeUntil,
    autoModeLevel,
    autoModeRemainingSec,
    isAutoModeActive,
    isUpdatingAutoMode,
    reviewingApprovalsByKey: effectiveReviewingApprovalsByKey,
    reviewingApprovals,
    selectSession,
    createSession,
    deleteSession,
    renameSession,
    autoTitleSession,
    autoTitlingSessionIds,
    setSessionModel,
    rotateSessionAffinity,
    compactSession,
    setSessionNodeIds,
    removeNodeFromSession,
    updateNodeContext,
    enableAutoMode,
    disableAutoMode,
    abortRun,
    emergencyAbort,
    cancelTask,
    addDraftFiles,
    addPastedTextAsLog,
    retryDraftAttachment,
    removeDraftAttachment,
    revertPasteToText,
    logPreviewDrawer,
    openLogPreview,
    openLogPreviewById,
    closeLogPreview,
    handleRemotePreviewLoaded,
    sendMessage,
    submitApproval,
    submitBatchL2,
    continueSteps,
    summarizeNow,
    refresh: bootstrap,
  };
}
