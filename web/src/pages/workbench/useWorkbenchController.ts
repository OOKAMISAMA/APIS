import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import {
  api,
  type ApprovalDecisionRequest,
  type LLMProviderDTO,
  type MessageDTO,
  type NodeDTO,
  type SessionDTO,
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
  applyCancelCardUpdate,
  applyCommandDoneCardUpdate,
  applyCommandStreamCardUpdate,
  mergeLoadedToolCards,
} from "@/pages/workbench/timing";
import {
  assembleWorkbenchTimeline,
  clearStreamingReasoningExpanded,
  promoteStreamingReasoningExpanded,
  toggleReasoningExpanded,
  type ReasoningExpandedMap,
  type StreamingDraftInput,
} from "@/pages/workbench/timelineHelpers";
import {
  applySessionTitleUpdate,
  mergeLoadedSessionTitle,
} from "@/pages/workbench/sessionTitle";
import {
  approvalToToolCard,
  executionToToolCard,
  extractMetrics,
  normalizeWorkbenchMessage,
  type BackendSessionNodeBinding,
  type StepLimitState,
  type TimelineItem,
  type ToolCardItem,
  type WorkbenchMessageItem,
  type WorkbenchNode,
  type WorkbenchSessionItem,
} from "@/pages/workbench/types";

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
    affinityEpoch: epoch,
    affinityKey: s.affinity_key || (s.id ? `${s.id}-e${epoch}` : ""),
    supportsAffinityRouting: Boolean(s.supports_affinity_routing),
    promptFrozen: Boolean(s.prompt_frozen),
    cacheStats: s.cache_stats ?? null,
    contextBudget: s.context_budget ?? null,
    rollupState: s.rollup_state ?? null,
    createdAt: s.created_at,
    updatedAt: s.updated_at,
    pendingApprovalsCount: s.pending_approvals_count ?? 0,
    nodeCount: s.nodes?.length ?? 0,
  };
}

export function useWorkbenchController() {
  const [searchParams] = useSearchParams();
  const isDemoMode = searchParams.get("demo") === "1";

  const sseNodesById = useSSEStore((s) => s.nodesById);
  const sseStatus = useSSEStore((s) => s.status);

  const demoRef = useRef<DemoWorkbenchDataset | null>(null);
  if (isDemoMode && !demoRef.current) {
    demoRef.current = createDemoWorkbenchDataset();
  }

  const [loading, setLoading] = useState(!isDemoMode);
  const [sessionLoading, setSessionLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const [allNodes, setAllNodes] = useState<NodeDTO[]>(() =>
    demoRef.current ? demoRef.current.nodes : []
  );
  const [providers, setProviders] = useState<LLMProviderDTO[]>(() =>
    demoRef.current ? demoRef.current.providers : []
  );
  const [sessions, setSessions] = useState<WorkbenchSessionItem[]>(() =>
    demoRef.current ? demoRef.current.sessions.map(normalizeSessionItem) : []
  );
  const [activeSessionId, setActiveSessionId] = useState<string | null>(() =>
    demoRef.current ? demoRef.current.activeSessionId : null
  );

  const [sessionBindings, setSessionBindings] = useState<
    BackendSessionNodeBinding[]
  >(() =>
    demoRef.current
      ? demoRef.current.sessionNodesBySession[demoRef.current.activeSessionId] ??
        []
      : []
  );

  const [messages, setMessages] = useState<WorkbenchMessageItem[]>(() =>
    demoRef.current
      ? (
          demoRef.current.messagesBySession[demoRef.current.activeSessionId] ??
          []
        ).map(normalizeWorkbenchMessage)
      : []
  );
  const [reasoningExpandedById, setReasoningExpandedById] =
    useState<ReasoningExpandedMap>({});

  const toggleReasoningPanel = useCallback((messageId: string) => {
    setReasoningExpandedById((prev) => toggleReasoningExpanded(prev, messageId));
  }, []);

  const [toolCards, setToolCards] = useState<ToolCardItem[]>(() => {
    if (!demoRef.current) return [];
    const sid = demoRef.current.activeSessionId;
    const execCards = (demoRef.current.executionsBySession[sid] ?? []).map(
      (exec) => executionToToolCard(exec)
    );
    const approvalCards = (demoRef.current.approvalsBySession[sid] ?? []).map(
      approvalToToolCard
    );
    return [...execCards, ...approvalCards];
  });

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
    if (demoRef.current) {
      const sid = demoRef.current.activeSessionId;
      return (
        demoRef.current.stepLimitBySession[sid] ?? {
          reached: false,
          stepsUsed: 0,
          maxSteps: 15,
        }
      );
    }
    return { reached: false, stepsUsed: 0, maxSteps: 15 };
  });

  const [autoModeUntil, setAutoModeUntil] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const autoExpiredHandledRef = useRef<string | null>(null);
  const activeSessionIdRef = useRef<string | null>(activeSessionId);
  const loadSeqRef = useRef(0);
  const sseTaskMutationTimeRef = useRef<Map<string, number>>(new Map());
  const sseRunStateUpdatedAtRef = useRef<{
    sessionId: string;
    at: number;
  } | null>(null);

  useEffect(() => {
    activeSessionIdRef.current = activeSessionId;
  }, [activeSessionId]);

  const activeSession = useMemo(
    () => sessions.find((s) => s.id === activeSessionId) ?? null,
    [sessions, activeSessionId]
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
      if (card.status === "running") {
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

  // Pending approvals in current session
  const pendingApprovalCards = useMemo(
    () => toolCards.filter((c) => c.status === "pending"),
    [toolCards]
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

  // Auto-mode remaining countdown (ticks every 1s while active)
  const autoModeRemainingSec = useMemo(() => {
    if (!autoModeUntil) return 0;
    const untilMs = Date.parse(autoModeUntil);
    if (Number.isNaN(untilMs)) return 0;
    return Math.max(0, Math.ceil((untilMs - nowMs) / 1000));
  }, [autoModeUntil, nowMs]);

  const isAutoModeActive = autoModeRemainingSec > 0;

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

    setAutoModeUntil(null);
    setSessions((prev) =>
      prev.map((s) =>
        s.id === activeSessionId ? { ...s, autoModeUntil: null } : s
      )
    );
    setMessages((prev) => [
      ...prev,
      {
        id: `sys-auto-exp-${Date.now()}`,
        session_id: activeSessionId || "",
        role: "system",
        content: "— 临时全自动模式已到期自动关闭 —",
        created_at: new Date().toISOString(),
      },
    ]);
  }, [autoModeUntil, autoModeRemainingSec, activeSessionId]);

  // Load session detail from real backend API
  const loadSessionDetail = useCallback(
    async (
      sessionId: string,
      options?: { preserveStoppedRunState?: boolean; silent?: boolean }
    ) => {
      if (isDemoMode && demoRef.current) {
        clearDemoStreamTimers();
        const ds = demoRef.current;
        const sess = ds.sessions.find((s) => s.id === sessionId);
        setSessionBindings(ds.sessionNodesBySession[sessionId] ?? []);
        setMessages(
          (ds.messagesBySession[sessionId] ?? []).map(normalizeWorkbenchMessage)
        );
        const execCards = (ds.executionsBySession[sessionId] ?? []).map(
          (exec) => executionToToolCard(exec)
        );
        const approvalCards = (ds.approvalsBySession[sessionId] ?? []).map(
          approvalToToolCard
        );
        setToolCards([...execCards, ...approvalCards]);
        setAutoModeUntil(sess?.auto_mode_until ?? null);
        setStepLimit(
          ds.stepLimitBySession[sessionId] ?? {
            reached: false,
            stepsUsed: 0,
            maxSteps: 15,
          }
        );
        resetStreamingDraft(null);
        setIsRunning(false);
        return;
      }

      if (!options?.silent) {
        setSessionLoading(true);
      }
      const seq = ++loadSeqRef.current;
      const requestStartedAtMs = Date.now();
      try {
        const detail = await api.sessions.get(sessionId);
        if (
          loadSeqRef.current !== seq ||
          (activeSessionIdRef.current !== null &&
            activeSessionIdRef.current !== sessionId)
        ) {
          return;
        }
        setSessionBindings(
          (detail.nodes ?? detail.session.nodes ?? []) as BackendSessionNodeBinding[]
        );
        setMessages((detail.messages ?? []).map(normalizeWorkbenchMessage));

        const parsedServerTime = detail.server_time
          ? Date.parse(detail.server_time)
          : Number.NaN;
        const anchorOptions = {
          nowMs: Date.now(),
          serverTimeMs: Number.isFinite(parsedServerTime)
            ? parsedServerTime
            : undefined,
        };
        const execCards = (detail.executions ?? []).map((exec) =>
          executionToToolCard(exec, anchorOptions)
        );
        const execTaskIds = new Set(execCards.map((c) => c.taskId));
        const approvalCards = (detail.pending_approvals ?? [])
          .filter((a) => !execTaskIds.has(a.task_id))
          .map(approvalToToolCard);

        const loadedCards = [...execCards, ...approvalCards];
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

        setAutoModeUntil(detail.session.auto_mode_until ?? null);
        autoExpiredHandledRef.current = null;
        setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
        resetStreamingDraft(null);
        setSessions((prev) =>
          prev.map((s) =>
            s.id === sessionId
              ? mergeLoadedSessionTitle(s, normalizeSessionItem(detail.session))
              : s
          )
        );
        setError(null);
      } catch (err) {
        if (loadSeqRef.current !== seq) {
          return;
        }
        setError(
          err instanceof Error ? err.message : "加载会话详情失败，请稍后重试"
        );
      } finally {
        if (!options?.silent && loadSeqRef.current === seq) {
          setSessionLoading(false);
        }
      }
    },
    [clearDemoStreamTimers, isDemoMode, resetStreamingDraft]
  );

  // Initial bootstrap (real backend mode)
  const bootstrap = useCallback(async () => {
    if (isDemoMode) {
      setLoading(false);
      return;
    }

    setLoading(true);
    setError(null);
    try {
      const [nodesRes, providersRes, sessionsRes] = await Promise.allSettled([
        api.nodes.list(),
        api.settings.listLLMProviders(),
        api.sessions.list(),
      ]);

      if (nodesRes.status === "fulfilled" && nodesRes.value) {
        setAllNodes(nodesRes.value.nodes ?? []);
      }
      if (providersRes.status === "fulfilled" && providersRes.value) {
        setProviders(providersRes.value.providers ?? []);
      }
      if (sessionsRes.status === "fulfilled" && sessionsRes.value) {
        const list = (sessionsRes.value.sessions ?? []).map(normalizeSessionItem);
        setSessions(list);
        const requestedSession = searchParams.get("session");
        const initialId =
          (requestedSession &&
            list.some((s) => s.id === requestedSession) &&
            requestedSession) ||
          list[0]?.id ||
          null;
        activeSessionIdRef.current = initialId;
        setActiveSessionId(initialId);
        if (initialId) {
          await loadSessionDetail(initialId);
        }
      } else {
        setError("加载排障会话列表失败");
      }
    } finally {
      setLoading(false);
    }
  }, [isDemoMode, loadSessionDetail, searchParams]);

  useEffect(() => {
    void bootstrap();
  }, [bootstrap]);

  // Bind SSE subscription to active session cleanly via unified sseStore
  useEffect(() => {
    if (isDemoMode) return undefined;
    useSSEStore.getState().switchSession(activeSessionId);
    return () => {
      useSSEStore.getState().switchSession(null);
    };
  }, [activeSessionId, isDemoMode]);

  // Subscribe to AI & command streaming events for active session
  useEffect(() => {
    if (isDemoMode) return undefined;

    const unsubscribe = useSSEStore.getState().subscribeAIEvent((evt: SSEAIEventPayload) => {
      if (evt.type === "session_title_updated") {
        setSessions((prev) => applySessionTitleUpdate(prev, evt));
        return;
      }

      if (!activeSessionId || (evt.session_id && evt.session_id !== activeSessionId)) {
        return;
      }

      switch (evt.type) {
        case "run_started": {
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
          } else {
            setReasoningExpandedById((prev) =>
              clearStreamingReasoningExpanded(prev)
            );
          }
          break;
        }
        case "approval_required": {
          if (evt.approval) {
            const card = approvalToToolCard(evt.approval);
            sseTaskMutationTimeRef.current.set(card.taskId, Date.now());
            setToolCards((prev) => {
              const exists = prev.some((c) => c.taskId === card.taskId);
              if (exists) {
                return prev.map((c) => (c.taskId === card.taskId ? card : c));
              }
              return [...prev, card];
            });
          }
          break;
        }
        case "approval_resolved": {
          const taskId = evt.task_id ?? evt.approval?.task_id;
          if (!taskId) break;
          const now = Date.now();
          sseTaskMutationTimeRef.current.set(taskId, now);
          setToolCards((prev) =>
            prev.map((card) => {
              if (card.taskId !== taskId) return card;
              if (evt.action === "reject") {
                return {
                  ...card,
                  status: "rejected",
                  triggerType: "rejected",
                  isPendingApproval: false,
                  rejectReason: evt.content || card.rejectReason,
                };
              }
              return {
                ...card,
                status: "running",
                finalCommand: evt.command || card.finalCommand,
                triggerType:
                  evt.action === "modify" ? "modified" : "approved",
                isPendingApproval: false,
                startedAtMs: card.startedAtMs ?? now,
              };
            })
          );
          break;
        }
        case "command_start": {
          const taskId = evt.task_id;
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
                      status: "running",
                      finalCommand: evt.command || c.finalCommand,
                      riskLevel: evt.risk_level || c.riskLevel,
                      triggerType: evt.trigger_type || c.triggerType,
                      startedAtMs: c.startedAtMs ?? now,
                      isPendingApproval: false,
                    }
                  : c
              );
            }
            const newCard: ToolCardItem = {
              id: taskId,
              taskId,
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
        case "auto_mode_changed": {
          setAutoModeUntil(evt.auto_mode_until ?? null);
          autoExpiredHandledRef.current = null;
          setSessions((prev) =>
            prev.map((s) =>
              s.id === activeSessionId
                ? { ...s, autoModeUntil: evt.auto_mode_until ?? null }
                : s
            )
          );
          break;
        }
        case "auto_mode_expired": {
          setAutoModeUntil(null);
          setMessages((prev) => [
            ...prev,
            {
              id: `sys-auto-exp-sse-${Date.now()}`,
              session_id: activeSessionId,
              role: "system",
              content: "— 临时全自动模式已到期自动关闭 —",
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
          setReasoningExpandedById((prev) =>
            clearStreamingReasoningExpanded(prev)
          );
          resetStreamingDraft(null);
          setStepLimit({
            reached: true,
            stepsUsed: evt.steps_used ?? 15,
            maxSteps: evt.max_steps ?? 15,
          });
          break;
        }
        case "run_completed":
        case "run_aborted": {
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: Date.now(),
          };
          setIsRunning(false);
          setReasoningExpandedById((prev) =>
            clearStreamingReasoningExpanded(prev)
          );
          resetStreamingDraft(null);
          void loadSessionDetail(activeSessionId, {
            preserveStoppedRunState: true,
            silent: true,
          });
          break;
        }
        case "run_error": {
          sseRunStateUpdatedAtRef.current = {
            sessionId: activeSessionId,
            at: Date.now(),
          };
          const partialDraft = flushPendingDelta();
          setIsRunning(false);
          resetStreamingDraft(null);
          if (
            partialDraft &&
            (partialDraft.content.trim() || partialDraft.reasoning.trim())
          ) {
            const errMsgId = `msg-ai-err-${Date.now()}`;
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
        default:
          break;
      }
    });

    return unsubscribe;
  }, [
    activeSessionId,
    enqueueDelta,
    flushPendingDelta,
    isDemoMode,
    loadSessionDetail,
    resetStreamingDraft,
  ]);

  // =========================================================================
  // Session & Scope Actions
  // =========================================================================

  const selectSession = useCallback(
    async (sessionId: string) => {
      if (sessionId === activeSessionId) return;
      activeSessionIdRef.current = sessionId;
      setActiveSessionId(sessionId);
      setReasoningExpandedById({});
      await loadSessionDetail(sessionId);
    },
    [activeSessionId, loadSessionDetail]
  );

  const createSession = useCallback(async () => {
    const defaultProvider =
      providers.find((p) => p.is_default)?.id ?? providers[0]?.id;
    const defaultNodeIds = mergedAllNodes
      .filter((n) => n.status === "online")
      .slice(0, 1)
      .map((n) => n.id);

    if (isDemoMode) {
      const id = `sess_demo_${Date.now()}`;
      const now = new Date().toISOString();
      const newSess: WorkbenchSessionItem = {
        id,
        title: "新排障会话",
        llmProviderId: defaultProvider ?? null,
        autoModeUntil: null,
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
      setActiveSessionId(id);
      const bindings: BackendSessionNodeBinding[] = defaultNodeIds.map(
        (nid, i) => ({
          session_id: id,
          node_id: nid,
          name: mergedNodesMap[nid]?.name || nid,
          status: mergedNodesMap[nid]?.status || "online",
          connect_mode: mergedNodesMap[nid]?.connect_mode || "direct",
          color_token: NODE_COLOR_TOKENS[i % NODE_COLOR_TOKENS.length],
          added_at: now,
        })
      );
      setSessionBindings(bindings);
      setMessages([]);
      setReasoningExpandedById({});
      setToolCards([]);
      setAutoModeUntil(null);
      setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });
      return;
    }

    try {
      const created = await api.sessions.create({
        title: "新排障会话",
        llm_provider_id: defaultProvider,
        node_ids: defaultNodeIds,
      });
      const item = normalizeSessionItem(created);
      setSessions((prev) => [item, ...prev]);
      activeSessionIdRef.current = item.id;
      setActiveSessionId(item.id);
      setReasoningExpandedById({});
      await loadSessionDetail(item.id);
    } catch (err) {
      setError(err instanceof Error ? err.message : "新建会话失败");
    }
  }, [
    isDemoMode,
    loadSessionDetail,
    mergedAllNodes,
    mergedNodesMap,
    providers,
  ]);

  const deleteSession = useCallback(
    async (sessionId: string) => {
      if (!isDemoMode) {
        try {
          await api.sessions.delete(sessionId);
        } catch (err) {
          setError(err instanceof Error ? err.message : "删除会话失败");
          return;
        }
      }
      setSessions((prev) => {
        const remaining = prev.filter((s) => s.id !== sessionId);
        if (activeSessionId === sessionId) {
          const nextId = remaining[0]?.id ?? null;
          activeSessionIdRef.current = nextId;
          setActiveSessionId(nextId);
          setReasoningExpandedById({});
          if (nextId) {
            void loadSessionDetail(nextId);
          } else {
            setSessionBindings([]);
            setMessages([]);
            setToolCards([]);
            setAutoModeUntil(null);
          }
        }
        return remaining;
      });
    },
    [activeSessionId, isDemoMode, loadSessionDetail]
  );

  const renameSession = useCallback(
    async (title: string, targetSessionId?: string) => {
      const sessionId = targetSessionId ?? activeSessionId;
      const trimmed = title.trim();
      if (!sessionId || !trimmed) return;
      setSessions((prev) =>
        prev.map((s) =>
          s.id === sessionId
            ? { ...s, title: trimmed, titleSource: "manual" }
            : s
        )
      );
      if (!isDemoMode) {
        try {
          const updated = await api.sessions.update(sessionId, {
            title: trimmed,
          });
          if (updated && updated.id) {
            setSessions((prev) =>
              applySessionTitleUpdate(prev, {
                session_id: updated.id,
                title: updated.title,
                title_source: updated.title_source ?? "manual",
                updated_at: updated.updated_at,
              })
            );
          }
        } catch (err) {
          setError(err instanceof Error ? err.message : "修改会话标题失败");
        }
      }
    },
    [activeSessionId, isDemoMode]
  );

  const setSessionModel = useCallback(
    async (providerId: string) => {
      if (!activeSessionId) return;
      setSessions((prev) =>
        prev.map((s) =>
          s.id === activeSessionId ? { ...s, llmProviderId: providerId } : s
        )
      );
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
                      ...s,
                      ...normalized,
                      nodeCount: s.nodeCount,
                      pendingApprovalsCount: s.pendingApprovalsCount,
                    }
                  : s
              )
            );
          }
        } catch (err) {
          setError(err instanceof Error ? err.message : "切换模型失败");
        }
      }
    },
    [activeSessionId, isDemoMode]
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
    async (durationMinutes: 15 | 30 | 60) => {
      if (!activeSessionId) return;
      const untilIso = new Date(
        Date.now() + durationMinutes * 60 * 1000
      ).toISOString();

      if (isDemoMode) {
        autoExpiredHandledRef.current = null;
        setAutoModeUntil(untilIso);
        setSessions((prev) =>
          prev.map((s) =>
            s.id === activeSessionId ? { ...s, autoModeUntil: untilIso } : s
          )
        );
        setMessages((prev) => [
          ...prev,
          {
            id: `sys-auto-on-${Date.now()}`,
            session_id: activeSessionId,
            role: "system",
            content: `— 已开启临时全自动模式（${durationMinutes} 分钟，仅限当前会话，L3 红线依然拦截） —`,
            created_at: new Date().toISOString(),
          },
        ]);
        return;
      }

      try {
        const res = await api.sessions.setAutoMode(activeSessionId, {
          enabled: true,
          duration_minutes: durationMinutes,
        });
        const resolvedUntil = res.auto_mode_until ?? untilIso;
        autoExpiredHandledRef.current = null;
        setAutoModeUntil(resolvedUntil);
        setSessions((prev) =>
          prev.map((s) =>
            s.id === activeSessionId
              ? { ...s, autoModeUntil: resolvedUntil }
              : s
          )
        );
      } catch (err) {
        setError(err instanceof Error ? err.message : "开启全自动模式失败");
      }
    },
    [activeSessionId, isDemoMode]
  );

  const disableAutoMode = useCallback(async () => {
    if (!activeSessionId) return;
    setAutoModeUntil(null);
    setSessions((prev) =>
      prev.map((s) =>
        s.id === activeSessionId ? { ...s, autoModeUntil: null } : s
      )
    );
    setMessages((prev) => [
      ...prev,
      {
        id: `sys-auto-off-${Date.now()}`,
        session_id: activeSessionId,
        role: "system",
        content: "— 已手动关闭临时全自动模式 —",
        created_at: new Date().toISOString(),
      },
    ]);

    if (!isDemoMode) {
      try {
        await api.sessions.setAutoMode(activeSessionId, { enabled: false });
      } catch (err) {
        setError(err instanceof Error ? err.message : "关闭全自动模式失败");
      }
    }
  }, [activeSessionId, isDemoMode]);

  const abortRun = useCallback(async () => {
    if (!activeSessionId) return;
    clearDemoStreamTimers();
    const now = Date.now();
    sseRunStateUpdatedAtRef.current = { sessionId: activeSessionId, at: now };
    setIsRunning(false);
    setReasoningExpandedById((prev) => clearStreamingReasoningExpanded(prev));
    resetStreamingDraft(null);
    setToolCards((prev) =>
      prev.map((c) => {
        if (c.status !== "running") return c;
        sseTaskMutationTimeRef.current.set(c.taskId, now);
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
    setAutoModeUntil(null);
    setSessions((prev) =>
      prev.map((s) =>
        s.id === activeSessionId ? { ...s, autoModeUntil: null } : s
      )
    );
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
    await abortRun();
    if (!isDemoMode) {
      try {
        await api.sessions.setAutoMode(activeSessionId, { enabled: false });
      } catch {
        // Ignore follow-up error after abort.
      }
    }
  }, [abortRun, activeSessionId, isDemoMode]);

  const cancelTask = useCallback(
    async (taskId: string) => {
      if (!activeSessionId) return;
      const now = Date.now();
      sseTaskMutationTimeRef.current.set(taskId, now);
      setToolCards((prev) =>
        prev.map((c) =>
          c.taskId === taskId
            ? applyCancelCardUpdate(c, "[用户已手动中止该命令]", now)
            : c
        )
      );
      if (!isDemoMode) {
        try {
          await api.sessions.cancelTask(activeSessionId, taskId);
        } catch (err) {
          setError(err instanceof Error ? err.message : "中止单条命令失败");
        }
      }
    },
    [activeSessionId, isDemoMode]
  );

  // =========================================================================
  // Chat, Approval & Step-Limit Actions
  // =========================================================================

  const sendMessage = useCallback(
    async (content: string) => {
      const trimmed = content.trim();
      if (!trimmed || !activeSessionId) return;

      const optimisticMsg: MessageDTO = {
        id: `msg-user-${Date.now()}`,
        session_id: activeSessionId,
        role: "user",
        content: trimmed,
        created_at: new Date().toISOString(),
      };
      setMessages((prev) => [...prev, optimisticMsg]);
      setStepLimit({ reached: false, stepsUsed: 0, maxSteps: 15 });

      if (isDemoMode) {
        clearDemoStreamTimers();
        setIsRunning(true);
        const startedIso = new Date().toISOString();
        const targetSessionId = activeSessionId;
        const reasoningChunks = [
          "1. 正在读取当前会话已绑定节点的拓扑与指标快照...\n",
          "2. 结合历史排障上下文检查最新命令执行结果与待审批任务...\n",
        ];
        const contentChunks = [
          `已收到指令「${trimmed}」，正在演练模式下流式输出分析结论：\n\n`,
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
              session_id: targetSessionId,
              role: "assistant",
              content: accContent,
              reasoning_content: accReasoning,
              created_at: new Date().toISOString(),
            }),
          ]);
        });
        return;
      }

      sseRunStateUpdatedAtRef.current = {
        sessionId: activeSessionId,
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
        await api.sessions.sendMessage(activeSessionId, { content: trimmed });
      } catch (err) {
        sseRunStateUpdatedAtRef.current = {
          sessionId: activeSessionId,
          at: Date.now(),
        };
        setIsRunning(false);
        resetStreamingDraft(null);
        setError(err instanceof Error ? err.message : "发送消息失败");
      }
    },
    [activeSessionId, clearDemoStreamTimers, isDemoMode, resetStreamingDraft]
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

  return {
    isDemoMode,
    loading,
    sessionLoading,
    error,
    clearError: () => setError(null),
    sseStatus,
    sessions,
    activeSessionId,
    activeSession,
    allNodes: mergedAllNodes,
    boundNodes,
    boundNodeById,
    providers,
    timeline,
    reasoningExpandedById,
    toggleReasoningPanel,
    pendingApprovalCards,
    isRunning,
    rotatingAffinity,
    compactingSession,
    canCompactSession,
    compactFeedback,
    stepLimit,
    autoModeUntil,
    autoModeRemainingSec,
    isAutoModeActive,
    selectSession,
    createSession,
    deleteSession,
    renameSession,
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
    sendMessage,
    submitApproval,
    submitBatchL2,
    continueSteps,
    summarizeNow,
    refresh: bootstrap,
  };
}
