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
  enableAutoModeWithSessionFallback,
  findReviewingApproval,
  mergeApprovalRequiredPayload,
  removeReviewingApproval,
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
