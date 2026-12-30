import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { MemoryRouter } from "react-router-dom";
import { renderToStaticMarkup } from "react-dom/server";
import type { SetAutoModeRequest, SetAutoModeResponse } from "@/lib/api";
import { ApprovalDockView } from "@/components/ApprovalDock";
import { computeServerClockOffsetMs } from "@/pages/audit/externalApprovalHelpers";
import { AutoModeBanner } from "@/pages/workbench/components/AutoModeBanner";
import { ToolCallCard } from "@/pages/workbench/components/ToolCallCard";
import { WorkbenchTopBar } from "@/pages/workbench/components/WorkbenchTopBar";
import {
  buildAutoModeReconciledToast,
  classifyAutoApproveNotice,
  clearReviewingApprovals,
  computeAutoModeRemainingSec,
  disableAutoModePessimistic,
  enableAutoModeWithSessionFallback,
  findReviewingApproval,
  mergeApprovalRequiredPayload,
  removeReviewingApproval,
  resolveEffectiveReviewingApprovals,
  shouldApplyLoadedAutoModeSnapshot,
  shouldCalibrateClockFromEvent,
  upsertReviewingApproval,
  type ReviewingApprovalItem,
} from "@/pages/workbench/smartAutoModeHelpers";
import type { ToolCardItem } from "@/pages/workbench/types";
import {
  createInitialApprovalDockState,
  type PendingApprovalItem,
} from "@/utils/approvalDockHelpers";

describe("Smart Auto Mode B3 (empty session auto-create) & B2 (reconciled toast)", () => {
  it("calls ensureActiveSession before setAutoMode when activeSessionId is null", async () => {
    const callOrder: string[] = [];
    let capturedSessionId = "";
    let capturedPayload: SetAutoModeRequest | null = null;

    const fakeResponse: SetAutoModeResponse = {
      session_id: "sess_auto_created",
      enabled: true,
      auto_mode_until: "2026-12-30T10:15:00Z",
      auto_mode_level: "smart_readonly",
      server_time: "2026-12-30T10:00:00Z",
      reconciled_pending_count: 2,
    };

    const result = await enableAutoModeWithSessionFallback({
      activeSessionId: null,
      durationMinutes: 15,
      level: "smart_readonly",
      ensureActiveSession: async () => {
        callOrder.push("ensureActiveSession");
        return "sess_auto_created";
      },
      setAutoMode: async (sid, payload) => {
        callOrder.push("setAutoMode");
        capturedSessionId = sid;
        capturedPayload = payload;
        return fakeResponse;
      },
    });

    assert.deepEqual(callOrder, ["ensureActiveSession", "setAutoMode"]);
    assert.equal(capturedSessionId, "sess_auto_created");
    assert.deepEqual(capturedPayload, {
      enabled: true,
      duration_minutes: 15,
      level: "smart_readonly",
    });
    assert.equal(result?.sessionId, "sess_auto_created");
    assert.equal(
      buildAutoModeReconciledToast(
        result!.response.auto_mode_level,
        result!.response.reconciled_pending_count
      ),
      "已开启智能只读自动，并自动放行 2 条待审批命令"
    );
  });

  it("aborts cleanly without calling setAutoMode if ensureActiveSession returns null", async () => {
    let setAutoModeCalls = 0;
    const result = await enableAutoModeWithSessionFallback({
      activeSessionId: null,
      durationMinutes: 30,
      level: "smart_ops",
      ensureActiveSession: async () => null,
      setAutoMode: async () => {
        setAutoModeCalls += 1;
        throw new Error("should not be called");
      },
    });
    assert.equal(result, null);
    assert.equal(setAutoModeCalls, 0);
    assert.equal(buildAutoModeReconciledToast("smart_ops", 0), null);
  });
});

describe("Smart Auto Mode B4 / SEC-10 (serverClockOffsetMs countdown calibration)", () => {
  it("shows 15:00 instead of expiring when browser clock is 20 minutes ahead of server", () => {
    const serverTimeIso = "2026-12-30T10:00:00Z";
    const autoModeUntilIso = "2026-12-30T10:15:00Z";
    const serverNowMs = Date.parse(serverTimeIso);
    // Browser local clock is 20 minutes FAST (already past auto_mode_until in local time)
    const skewedLocalNowMs = serverNowMs + 20 * 60 * 1000;

    // Without offset calibration, naive local clock would falsely treat it as expired (0s)
    assert.equal(
      computeAutoModeRemainingSec(autoModeUntilIso, skewedLocalNowMs, 0),
      0
    );

    // With serverClockOffsetMs calibrated from response server_time, countdown is exact 15:00 (900s)
    const serverClockOffsetMs = computeServerClockOffsetMs(
      serverTimeIso,
      skewedLocalNowMs
    );
    assert.equal(serverClockOffsetMs, -20 * 60 * 1000);
    assert.equal(
      computeAutoModeRemainingSec(
        autoModeUntilIso,
        skewedLocalNowMs,
        serverClockOffsetMs
      ),
      900
    );

    // 1 second later on the skewed client clock -> 899s (14:59)
    assert.equal(
      computeAutoModeRemainingSec(
        autoModeUntilIso,
        skewedLocalNowMs + 1000,
        serverClockOffsetMs
      ),
      899
    );
  });
});

describe("Smart Auto Mode approval_reviewing lifecycle, dual-key lookup & B2 merge", () => {
  it("upserts reviewing state, matches by taskId or toolCallId, and clears on terminal/transition events", () => {
    let map: Record<string, ReviewingApprovalItem> = {};
    map = upsertReviewingApproval(map, "sess_1", {
      session_id: "sess_1",
      task_id: "task_101",
      tool_call_id: "call_101",
      node_id: "node_web_01",
      command: "curl -sS http://127.0.0.1:8080/health",
      auto_mode_level: "smart_readonly",
      review_model: "gpt-4o-mini",
      timestamp: "2026-12-30T10:00:01Z",
    });

    // Dual-key lookup works via toolCallId, taskId, or both
    assert.equal(
      findReviewingApproval(map, { toolCallId: "call_101" })?.reviewModel,
      "gpt-4o-mini"
    );
    assert.equal(
      findReviewingApproval(map, { taskId: "task_101" })?.command,
      "curl -sS http://127.0.0.1:8080/health"
    );

    // Cross-session event is ignored
    const afterCrossSession = upsertReviewingApproval(map, "sess_1", {
      session_id: "sess_other",
      task_id: "task_999",
      tool_call_id: "call_999",
      node_id: "node_x",
      command: "ls",
      auto_mode_level: "smart_readonly",
      review_model: "gpt-4o-mini",
    });
    assert.equal(Object.keys(afterCrossSession).length, 1);

    // Cleared when approval_required / approval_resolved arrives by taskId
    const afterRequired = removeReviewingApproval(map, { taskId: "task_101" });
    assert.equal(Object.keys(afterRequired).length, 0);

    // Cleared when tool_result / command_start arrives by toolCallId
    const afterToolResult = removeReviewingApproval(map, {
      toolCallId: "call_101",
    });
    assert.equal(Object.keys(afterToolResult).length, 0);

    // Full clear on done / error / session switch / resync snapshot
    const cleared = clearReviewingApprovals(map);
    assert.deepEqual(cleared, {});
  });

  it("merges top-level and nested approval_required review fields for B2 re-evaluation", () => {
    const merged = mergeApprovalRequiredPayload(
      {
        task_id: "task_b2",
        session_id: "sess_1",
        message_id: "msg_1",
        tool_call_id: "call_b2",
        node_id: "node_1",
        command: "sed -i 's/a/b/' /etc/nginx/conf.d/app.conf",
        reason: "调整配置",
        timeout_sec: 120,
        risk_level: "L2",
        rule_id: "L2_DEFAULT",
        risk_reason: "修改文件",
        created_at: "2026-12-30T10:00:00Z",
      },
      {
        auto_approve_blocked: true,
        auto_approve_block_code: "LLM_REVIEW_REJECTED",
        auto_approve_block_reason: "当前为智能只读自动，禁止修改配置文件",
        review_source: "llm_reviewer",
        review_model: "deepseek-chat",
        review_latency_ms: 820,
      }
    );

    assert.equal(merged.auto_approve_blocked, true);
    assert.equal(merged.auto_approve_block_code, "LLM_REVIEW_REJECTED");
    assert.equal(
      merged.auto_approve_block_reason,
      "当前为智能只读自动，禁止修改配置文件"
    );
    assert.equal(merged.review_source, "llm_reviewer");
    assert.equal(merged.review_model, "deepseek-chat");
    assert.equal(merged.review_latency_ms, 820);
  });
});

describe("Smart Auto Mode dual-tier UI & three-state approval/tool card rendering", () => {
  it("renders AutoModeBanner with distinct amber (smart_readonly) vs orange-red (smart_ops) styling and copy", () => {
    const readonlyHtml = renderToStaticMarkup(
      <AutoModeBanner
        active={true}
        level="smart_readonly"
        remainingSec={900}
        onDisable={() => {}}
        onEmergencyAbort={() => {}}
      />
    );
    assert.ok(readonlyHtml.includes('data-auto-level="smart_readonly"'));
    assert.ok(readonlyHtml.includes("from-amber-700/95"));
    assert.ok(readonlyHtml.includes("智能只读自动已开启"));
    assert.ok(readonlyHtml.includes("剩余 15:00"));
    assert.ok(
      readonlyHtml.includes(
        "仅自动放行只读与无副作用探查，所有变更及高危操作仍需审批"
      )
    );

    const opsHtml = renderToStaticMarkup(
      <AutoModeBanner
        active={true}
        level="smart_ops"
        remainingSec={605}
        onDisable={() => {}}
        onEmergencyAbort={() => {}}
      />
    );
    assert.ok(opsHtml.includes('data-auto-level="smart_ops"'));
    assert.ok(opsHtml.includes("from-orange-600/95"));
    assert.ok(opsHtml.includes("via-rose-600/95"));
    assert.ok(opsHtml.includes("智能运维自动已开启"));
    assert.ok(opsHtml.includes("剩余 10:05"));
    assert.ok(
      opsHtml.includes("自动放行低风险运维操作，高危变更与 L3 红线强制拦截")
    );
  });

  it("renders WorkbenchTopBar toggle label & colors per auto-mode tier without exposing raw enum labels", () => {
    const baseProps = {
      sessionId: "sess_1",
      sessionTitle: "排查 502",
      onRenameSession: () => {},
      allNodes: [],
      boundNodes: [],
      onSetSessionNodeIds: () => {},
      onRemoveNode: () => {},
      providers: [],
      selectedProviderId: null,
      onSelectProvider: () => {},
      affinityEpoch: 1,
      affinityKey: "sess_1-e1",
      supportsAffinityRouting: false,
      promptFrozen: false,
      cacheStats: null,
      contextBudget: null,
      rollupState: null,
      isRunning: false,
      rotatingAffinity: false,
      onRotateAffinity: () => {},
      compactingSession: false,
      canCompact: false,
      compactFeedback: null,
      onCompactSession: () => {},
      onEnableAutoMode: () => {},
      onDisableAutoMode: () => {},
      rightPanelOpen: true,
      onToggleRightPanel: () => {},
      onOpenMobileSessions: () => {},
      onOpenMobileNodes: () => {},
      onOpenSearch: () => {},
    };

    const readonlyTopBar = renderToStaticMarkup(
      <MemoryRouter>
        <WorkbenchTopBar
          {...baseProps}
          isAutoModeActive={true}
          autoModeLevel="smart_readonly"
          autoModeRemainingSec={900}
        />
      </MemoryRouter>
    );
    assert.ok(readonlyTopBar.includes("智能只读: 开 15:00"));
    assert.ok(readonlyTopBar.includes("border-amber-500/75"));

    const opsTopBar = renderToStaticMarkup(
      <MemoryRouter>
        <WorkbenchTopBar
          {...baseProps}
          isAutoModeActive={true}
          autoModeLevel="smart_ops"
          autoModeRemainingSec={300}
        />
      </MemoryRouter>
    );
    assert.ok(opsTopBar.includes("智能运维: 开 05:00"));
    assert.ok(opsTopBar.includes("border-orange-500/75"));
  });

  it("classifies and renders hard_block, llm_rejected, llm_degraded, reviewing, and llm_review approved badges cleanly", () => {
    const hardBlock = classifyAutoApproveNotice({
      autoApproveBlocked: true,
      autoApproveBlockCode: "GTFOBINS_FLAG_BLOCK",
      autoApproveBlockReason: "tar 携带 --checkpoint-action 间接执行参数",
      reviewSource: "static_guard",
    });
    assert.equal(hardBlock?.kind, "hard_block");
    assert.equal(
      hardBlock?.fullText,
      "自动模式未放行 · tar 携带 --checkpoint-action 间接执行参数"
    );

    const llmRejected = classifyAutoApproveNotice({
      autoApproveBlocked: true,
      autoApproveBlockCode: "LLM_REVIEW_REJECTED",
      autoApproveBlockReason: "命令会重启生产数据库服务",
      reviewSource: "llm_reviewer",
      reviewModel: "gpt-4o-mini",
    });
    assert.equal(llmRejected?.kind, "llm_rejected");
    assert.equal(
      llmRejected?.fullText,
      "AI 审查转人工（gpt-4o-mini） · 命令会重启生产数据库服务"
    );

    const llmDegraded = classifyAutoApproveNotice({
      autoApproveBlocked: true,
      autoApproveBlockCode: "LLM_REVIEW_TIMEOUT",
      autoApproveBlockReason: "",
      reviewSource: "llm_reviewer",
    });
    assert.equal(llmDegraded?.kind, "llm_degraded");
    assert.ok(llmDegraded?.fullText.startsWith("AI 审查已降级为人工审批 · "));
    assert.equal(llmDegraded?.fullText.includes("LLM_REVIEW_TIMEOUT"), false);

    // ApprovalDockView renders reviewing bar when pending queue is empty
    const reviewingMap: Record<string, ReviewingApprovalItem> = {
      call_rev_1: {
        key: "call_rev_1",
        sessionId: "sess_1",
        taskId: "task_rev_1",
        toolCallId: "call_rev_1",
        nodeId: "node_1",
        command: "curl -sS http://127.0.0.1:8080/health",
        autoModeLevel: "smart_readonly",
        reviewModel: "gpt-4o-mini",
        timestamp: "2026-12-30T10:00:00Z",
      },
    };
    const emptyState = createInitialApprovalDockState("sess_1", []);
    const noop = () => {};
    const reviewingBarHtml = renderToStaticMarkup(
      <ApprovalDockView
        activeSessionId="sess_1"
        items={[]}
        state={emptyState}
        submittingIds={new Set()}
        localSubmittingIds={new Set()}
        batchProgress={null}
        nowMs={Date.now()}
        serverClockOffsetMs={0}
        reviewingApprovalsByKey={reviewingMap}
        focusPulse={false}
        onSelectApprovalId={noop}
        onSetCollapsed={noop}
        onSetViewMode={noop}
        onStartEdit={noop}
        onEditFromBatch={noop}
        onOpenSingleForItem={noop}
        onCancelEdit={noop}
        onChangeDraft={noop}
        onToggleExpandCommand={noop}
        onToggleExpandCommands={noop}
        onToggleL3Confirm={noop}
        onToggleSelectBatchItem={noop}
        onToggleSelectBatchGroup={noop}
        onSelectAllEligibleL2={noop}
        onClearBatchSelection={noop}
        onToggleRejectReason={noop}
        onChangeRejectReason={noop}
        onPickRejectQuickTag={noop}
        onToggleEditDiffCollapsed={noop}
        onDismissBatchSummary={noop}
        onJumpToAnchor={noop}
        onApproveClick={noop}
        onApproveModifiedClick={noop}
        onRejectClick={noop}
        onBatchApproveClick={noop}
        onBatchRejectClick={noop}
        onDockKeyDown={noop}
      />
    );
    assert.ok(reviewingBarHtml.includes('data-testid="approval-dock-reviewing-bar"'));
    assert.ok(reviewingBarHtml.includes("AI 审查中（gpt-4o-mini）..."));

    // ApprovalDockView single mode renders three-state notice & reviewing badge via dual-key match
    const pendingItem: PendingApprovalItem = {
      approvalId: "task_rev_1",
      toolCallId: "call_rev_1",
      sessionId: "sess_1",
      anchorMessageId: "msg_1",
      nodeName: "prod-web-01",
      nodeId: "node_1",
      command: "systemctl restart nginx",
      riskLevel: "L2",
      matchedRules: [],
      createdAtMs: 1700000000000,
      editable: true,
      autoApproveBlocked: true,
      autoApproveBlockCode: "LLM_REVIEW_REJECTED",
      autoApproveBlockReason: "当前为只读自动档，服务重启需人工确认",
      reviewSource: "llm_reviewer",
      reviewModel: "deepseek-chat",
    };
    const singleState = createInitialApprovalDockState("sess_1", [pendingItem]);
    const singleDockHtml = renderToStaticMarkup(
      <ApprovalDockView
        activeSessionId="sess_1"
        items={[pendingItem]}
        state={singleState}
        submittingIds={new Set()}
        localSubmittingIds={new Set()}
        batchProgress={null}
        nowMs={Date.now()}
        serverClockOffsetMs={0}
        reviewingApprovalsByKey={reviewingMap}
        focusPulse={false}
        onSelectApprovalId={noop}
        onSetCollapsed={noop}
        onSetViewMode={noop}
        onStartEdit={noop}
        onEditFromBatch={noop}
        onOpenSingleForItem={noop}
        onCancelEdit={noop}
        onChangeDraft={noop}
        onToggleExpandCommand={noop}
        onToggleExpandCommands={noop}
        onToggleL3Confirm={noop}
        onToggleSelectBatchItem={noop}
        onToggleSelectBatchGroup={noop}
        onSelectAllEligibleL2={noop}
        onClearBatchSelection={noop}
        onToggleRejectReason={noop}
        onChangeRejectReason={noop}
        onPickRejectQuickTag={noop}
        onToggleEditDiffCollapsed={noop}
        onDismissBatchSummary={noop}
        onJumpToAnchor={noop}
        onApproveClick={noop}
        onApproveModifiedClick={noop}
        onRejectClick={noop}
        onBatchApproveClick={noop}
        onBatchRejectClick={noop}
        onDockKeyDown={noop}
      />
    );
    assert.ok(singleDockHtml.includes('data-testid="approval-dock-auto-block-notice"'));
    assert.ok(singleDockHtml.includes('data-notice-kind="llm_rejected"'));
    assert.ok(singleDockHtml.includes("AI 审查转人工（deepseek-chat）"));
    assert.ok(singleDockHtml.includes("当前为只读自动档，服务重启需人工确认"));
    assert.ok(singleDockHtml.includes('data-testid="approval-dock-reviewing-badge"'));
    assert.equal(singleDockHtml.includes("LLM_REVIEW_REJECTED"), false);

    // ToolCallCard renders ⚡ AI 审查已放行 badge for trigger_type === auto_mode_llm_review
    const approvedCard: ToolCardItem = {
      id: "exec_llm_1",
      taskId: "exec_llm_1",
      toolCallId: "call_exec_1",
      toolName: "execute_command",
      sessionId: "sess_1",
      groupKey: "msg_2",
      nodeId: "node_1",
      originalCommand: "curl -sS http://127.0.0.1:8080/actuator/health",
      finalCommand: "curl -sS http://127.0.0.1:8080/actuator/health",
      riskLevel: "L2",
      triggerType: "auto_mode_llm_review",
      status: "success",
      exitCode: 0,
      outputText: '{"status":"UP"}',
      truncated: false,
      durationMs: 140,
      createdAt: "2026-12-30T10:01:00Z",
      isPendingApproval: false,
      reviewSource: "llm_reviewer",
      reviewDecision: "allow",
      reviewModel: "gpt-4o-mini",
      reviewReason: "本地回环只读健康探测，无副作用",
      reviewLatencyMs: 650,
    };
    const approvedHtml = renderToStaticMarkup(
      <ToolCallCard
        card={approvedCard}
        onSubmitApproval={async () => {}}
        onCancelTask={async () => {}}
      />
    );
    assert.ok(
      approvedHtml.includes('data-testid="llm-review-approved-badge-exec_llm_1"')
    );
    assert.ok(approvedHtml.includes("⚡ AI 审查已放行"));
    assert.ok(approvedHtml.includes("本地回环只读健康探测，无副作用"));
    assert.ok(approvedHtml.includes("gpt-4o-mini"));
    assert.ok(approvedHtml.includes("650 ms"));
    assert.equal(approvedHtml.includes("auto_mode_llm_review"), false);
  });
});

describe("R1-B M-06 / L-03 / L-04 Frontend Security & State Consistency Regression", () => {
  it("M-06: pessimistic disableAutoMode does NOT clear state on 500/network failure and immediately reconciles session detail", async () => {
    const events: string[] = [];
    let reconciledSid = "";
    let localAutoUntil: string | null = "2026-12-30T10:15:00Z";

    const failOutcome = await disableAutoModePessimistic({
      sessionId: "sess_m06",
      setAutoMode: async (sid, payload) => {
        events.push(`setAutoMode:${sid}:${String(payload.enabled)}`);
        throw new Error("HTTP 500 Internal Server Error");
      },
      reconcileSessionDetail: async (sid) => {
        events.push(`reconcile:${sid}`);
        reconciledSid = sid;
      },
    });

    assert.equal(failOutcome.ok, false);
    if (!failOutcome.ok) {
      assert.ok(failOutcome.errorMessage.includes("500"));
    }
    assert.equal(reconciledSid, "sess_m06");
    assert.deepEqual(events, [
      "setAutoMode:sess_m06:false",
      "reconcile:sess_m06",
    ]);
    // Local auto-mode state remains untouched until backend confirms 2xx.
    assert.equal(localAutoUntil, "2026-12-30T10:15:00Z");

    // On 2xx success, returns ok=true with server response and does not trigger error reconcile.
    let reconcileCalls = 0;
    const okOutcome = await disableAutoModePessimistic({
      sessionId: "sess_m06",
      setAutoMode: async () => ({
        session_id: "sess_m06",
        enabled: false,
        auto_mode_until: null,
        auto_mode_level: "smart_readonly",
        server_time: "2026-12-30T10:02:00Z",
        reconciled_pending_count: 0,
      }),
      reconcileSessionDetail: async () => {
        reconcileCalls += 1;
      },
    });
    assert.equal(okOutcome.ok, true);
    assert.equal(reconcileCalls, 0);
    if (okOutcome.ok) {
      localAutoUntil = okOutcome.response.auto_mode_until;
    }
    assert.equal(localAutoUntil, null);
  });

  it("M-06: slow GET session detail snapshot MUST NOT overwrite newer SSE auto_mode_changed/expired state", () => {
    const reqStartedAt = 1_700_000_000_000;
    // SSE update arrived AFTER detail GET started -> MUST skip stale snapshot.
    assert.equal(
      shouldApplyLoadedAutoModeSnapshot({
        sessionId: "sess_1",
        requestStartedAtMs: reqStartedAt,
        lastSseAutoModeUpdate: { sessionId: "sess_1", at: reqStartedAt + 50 },
      }),
      false
    );
    // SSE update arrived at exact same ms -> still skip stale snapshot.
    assert.equal(
      shouldApplyLoadedAutoModeSnapshot({
        sessionId: "sess_1",
        requestStartedAtMs: reqStartedAt,
        lastSseAutoModeUpdate: { sessionId: "sess_1", at: reqStartedAt },
      }),
      false
    );
    // SSE update arrived BEFORE detail GET started -> safe to apply fresh detail snapshot.
    assert.equal(
      shouldApplyLoadedAutoModeSnapshot({
        sessionId: "sess_1",
        requestStartedAtMs: reqStartedAt,
        lastSseAutoModeUpdate: { sessionId: "sess_1", at: reqStartedAt - 10 },
      }),
      true
    );
    // SSE update for a DIFFERENT session -> does not block current session load.
    assert.equal(
      shouldApplyLoadedAutoModeSnapshot({
        sessionId: "sess_1",
        requestStartedAtMs: reqStartedAt,
        lastSseAutoModeUpdate: { sessionId: "sess_other", at: reqStartedAt + 50 },
      }),
      true
    );
  });

  it("L-03: hides approval_reviewing badges & progress bars when !isAutoModeActive", () => {
    const reviewingMap = upsertReviewingApproval({}, "sess_1", {
      session_id: "sess_1",
      task_id: "task_rev_1",
      tool_call_id: "call_rev_1",
      node_id: "node_1",
      command: "systemctl restart nginx",
      auto_mode_level: "smart_ops",
      review_model: "gpt-4o-mini",
    });

    assert.equal(
      Object.keys(resolveEffectiveReviewingApprovals(reviewingMap, true)).length,
      1
    );
    assert.equal(
      Object.keys(resolveEffectiveReviewingApprovals(reviewingMap, false)).length,
      0
    );

    const noop = () => {};
    // When isAutoModeActive=false, ApprovalDockView MUST render zero reviewing indicators
    // even if a stale reviewingApprovalsByKey map is still passed in.
    const inactiveHtml = renderToStaticMarkup(
      <ApprovalDockView
        activeSessionId="sess_1"
        items={[]}
        state={createInitialApprovalDockState("sess_1", [])}
        submittingIds={new Set()}
        localSubmittingIds={new Set()}
        batchProgress={null}
        nowMs={Date.parse("2026-12-30T10:00:00Z")}
        serverClockOffsetMs={0}
        isAutoModeActive={false}
        reviewingApprovalsByKey={reviewingMap}
        focusPulse={false}
        onSelectApprovalId={noop}
        onSetCollapsed={noop}
        onSetViewMode={noop}
        onStartEdit={noop}
        onEditFromBatch={noop}
        onOpenSingleForItem={noop}
        onCancelEdit={noop}
        onChangeDraft={noop}
        onToggleExpandCommand={noop}
        onToggleExpandCommands={noop}
        onToggleL3Confirm={noop}
        onToggleSelectBatchItem={noop}
        onToggleSelectBatchGroup={noop}
        onSelectAllEligibleL2={noop}
        onClearBatchSelection={noop}
        onToggleRejectReason={noop}
        onChangeRejectReason={noop}
        onPickRejectQuickTag={noop}
        onToggleEditDiffCollapsed={noop}
        onDismissBatchSummary={noop}
        onJumpToAnchor={noop}
        onApproveClick={noop}
        onApproveModifiedClick={noop}
        onRejectClick={noop}
        onBatchApproveClick={noop}
        onBatchRejectClick={noop}
        onDockKeyDown={noop}
      />
    );
    assert.equal(inactiveHtml.includes("approval-dock-reviewing-only"), false);
    assert.equal(inactiveHtml.includes("approval-dock-reviewing-badge"), false);
  });

  it("L-04: replayable auto_mode_changed/auto_mode_expired SSE frames MUST NOT calibrate serverClockOffsetMs", () => {
    assert.equal(shouldCalibrateClockFromEvent("sse_auto_mode_changed"), false);
    assert.equal(shouldCalibrateClockFromEvent("sse_auto_mode_expired"), false);
    assert.equal(shouldCalibrateClockFromEvent("http_response"), true);
    assert.equal(shouldCalibrateClockFromEvent("sse_connected"), true);
    assert.equal(shouldCalibrateClockFromEvent("sse_ping"), true);
  });

  it("M-06 UI: WorkbenchTopBar & AutoModeBanner render updating state cleanly while disable request is in flight", () => {
    const noop = () => {};
    const topbarHtml = renderToStaticMarkup(
      <MemoryRouter>
        <WorkbenchTopBar
          sessionId="sess_1"
          sessionTitle="Test"
          onRenameSession={noop}
          allNodes={[]}
          boundNodes={[]}
          onSetSessionNodeIds={noop}
          onRemoveNode={noop}
          providers={[]}
          selectedProviderId={null}
          onSelectProvider={noop}
          affinityEpoch={0}
          affinityKey="k"
          supportsAffinityRouting={false}
          promptFrozen={false}
          cacheStats={null}
          contextBudget={null}
          rollupState={null}
          isRunning={false}
          rotatingAffinity={false}
          onRotateAffinity={noop}
          compactingSession={false}
          canCompact={false}
          compactFeedback={null}
          onCompactSession={noop}
          isAutoModeActive={true}
          isUpdatingAutoMode={true}
          autoModeLevel="smart_ops"
          autoModeRemainingSec={420}
          onEnableAutoMode={noop}
          onDisableAutoMode={noop}
          rightPanelOpen={true}
          onToggleRightPanel={noop}
          onOpenMobileSessions={noop}
          onOpenMobileNodes={noop}
          onOpenSearch={noop}
        />
      </MemoryRouter>
    );
    assert.ok(topbarHtml.includes('data-auto-updating="true"'));
    assert.ok(topbarHtml.includes("智能运维: 关闭中..."));

    const bannerHtml = renderToStaticMarkup(
      <AutoModeBanner
        active={true}
        updating={true}
        level="smart_ops"
        remainingSec={420}
        onDisable={noop}
        onEmergencyAbort={noop}
      />
    );
    assert.ok(bannerHtml.includes("关闭中..."));

    // Verify new R1 block code localized notices classify accurately.
    const imdsNotice = classifyAutoApproveNotice({
      autoApproveBlocked: true,
      autoApproveBlockCode: "CLOUD_METADATA_BLOCK",
      reviewSource: "static_guard",
    });
    assert.equal(imdsNotice?.kind, "hard_block");
    assert.ok(imdsNotice?.reason.includes("云元数据"));

    const truncNotice = classifyAutoApproveNotice({
      autoApproveBlocked: true,
      autoApproveBlockCode: "AST_SUMMARY_TRUNCATED",
      reviewSource: "static_guard",
    });
    assert.equal(truncNotice?.kind, "hard_block");

    const secretNotice = classifyAutoApproveNotice({
      autoApproveBlocked: true,
      autoApproveBlockCode: "LLM_REVIEW_SECRET_DETECTED",
      reviewSource: "llm_reviewer",
    });
    assert.equal(secretNotice?.kind, "llm_degraded");
  });
});
