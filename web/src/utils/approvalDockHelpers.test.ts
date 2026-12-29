import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applyApprovalDraftChange,
  BATCH_CONCURRENCY,
  buildCommandPreviewMeta,
  COMMAND_DIFF_SIMPLE_MODE_LINE_LIMIT,
  computeCommandLineDiff,
  createInitialApprovalDockState,
  evaluateApproveGuard,
  evaluateBatchApproveEligibility,
  findEarliestExpiresAtMs,
  formatApprovalCountdown,
  groupPendingApprovalsForBatch,
  isApprovalBoundToSession,
  isSelfHandledApprovalId,
  PREVIEW_MAX_LINE_LENGTH,
  PREVIEW_MAX_LINES,
  PREVIEW_SUSPICIOUS_WHITESPACE_RUN,
  reconcileApprovalDockState,
  reconcileBatchSelection,
  REJECT_REASON_MAX_LENGTH,
  resolveActiveApprovalId,
  resolveDockKeyboardAction,
  resolveEffectiveViewMode,
  runBatchWithConcurrency,
  sanitizeCommandForDisplay,
  selectPendingSessionApprovals,
  summarizeBatchSelection,
  validateModifiedCommandDraft,
  validateRejectReason,
  type PendingApprovalItem,
  type RawApprovalSourceRecord,
} from "./approvalDockHelpers.ts";

describe("approvalDockHelpers — T-U01 ~ T-U05", () => {
  it("T-U01: strictly filters activeSessionId & pending_approval/pending statuses and excludes other sessions, terminal states, skills, and subagents", () => {
    const rawItems: RawApprovalSourceRecord[] = [
      {
        taskId: "task_active_1",
        sessionId: "sess_A",
        status: "pending_approval",
        nodeId: "node_db",
        command: "systemctl reload postgresql",
        riskLevel: "L2",
        ruleId: "l2_service",
        riskReason: "服务配置重载",
        createdAt: "2026-12-28T10:00:00.000Z",
      },
      {
        taskId: "task_active_2",
        sessionId: "sess_A",
        status: "pending",
        nodeId: "node_web",
        finalCommand: "nginx -s reload",
        riskLevel: "L2",
        createdAt: "2026-12-28T10:01:00.000Z",
      },
      {
        taskId: "task_other_session",
        sessionId: "sess_B",
        status: "pending_approval",
        nodeId: "node_db",
        command: "systemctl restart redis",
        riskLevel: "L2",
        createdAt: "2026-12-28T09:59:00.000Z",
      },
      {
        taskId: "task_running",
        sessionId: "sess_A",
        status: "running",
        nodeId: "node_db",
        command: "tail -f /var/log/syslog",
        riskLevel: "L1",
        createdAt: "2026-12-28T10:02:00.000Z",
      },
      {
        taskId: "task_completed",
        sessionId: "sess_A",
        status: "completed",
        nodeId: "node_db",
        command: "df -h",
        riskLevel: "L1",
        createdAt: "2026-12-28T10:02:30.000Z",
      },
      {
        taskId: "task_rejected",
        sessionId: "sess_A",
        status: "rejected",
        nodeId: "node_db",
        command: "rm -rf /tmp/x",
        riskLevel: "L3",
        createdAt: "2026-12-28T10:03:00.000Z",
      },
      {
        taskId: "task_skill",
        sessionId: "sess_A",
        status: "pending",
        toolName: "load_skill",
        skillLoad: { slug: "linux-net" },
        command: "",
        createdAt: "2026-12-28T10:00:10.000Z",
      },
      {
        taskId: "task_subagent",
        sessionId: "sess_A",
        status: "pending",
        toolName: "spawn_readonly_subagent",
        subagentRun: { triageId: "trg_1" },
        command: "",
        createdAt: "2026-12-28T10:00:20.000Z",
      },
    ];

    const result = selectPendingSessionApprovals("sess_A", rawItems, {
      nodeById: {
        node_db: { name: "db-prod-01", colorToken: "purple", status: "online" },
        node_web: { name: "web-01", colorToken: "blue", status: "online" },
      },
    });

    assert.equal(result.length, 2);
    assert.deepEqual(
      result.map((r) => r.approvalId),
      ["task_active_1", "task_active_2"]
    );
    assert.equal(result[0].nodeName, "db-prod-01");
    assert.equal(result[0].nodeColorToken, "purple");
    assert.deepEqual(result[0].matchedRules, ["服务配置重载", "l2_service"]);
    assert.equal(result[1].nodeName, "web-01");
    assert.equal(result[1].command, "nginx -s reload");

    // Null / empty session returns empty queue
    assert.deepEqual(selectPendingSessionApprovals(null, rawItems), []);
    assert.deepEqual(selectPendingSessionApprovals("   ", rawItems), []);
  });

  it("T-U02: sorts deterministically by createdAtMs ascending + approvalId lexicographical tie-breaker and deduplicates", () => {
    const rawItems: RawApprovalSourceRecord[] = [
      {
        approvalId: "appr_c",
        sessionId: "sess_1",
        status: "pending_approval",
        command: "cmd c",
        createdAtMs: 2000,
      },
      {
        approvalId: "appr_b",
        sessionId: "sess_1",
        status: "pending_approval",
        command: "cmd b",
        createdAtMs: 1000,
      },
      {
        approvalId: "appr_a",
        sessionId: "sess_1",
        status: "pending_approval",
        command: "cmd a",
        createdAtMs: 1000,
      },
      // Duplicate approvalId should be ignored cleanly
      {
        approvalId: "appr_b",
        sessionId: "sess_1",
        status: "pending_approval",
        command: "cmd b duplicate",
        createdAtMs: 500,
      },
      {
        approvalId: "appr_0",
        sessionId: "sess_1",
        status: "pending_approval",
        command: "cmd 0",
        createdAtMs: 500,
      },
    ];

    const result = selectPendingSessionApprovals("sess_1", rawItems);
    assert.deepEqual(
      result.map((r) => r.approvalId),
      ["appr_0", "appr_a", "appr_b", "appr_c"]
    );
    assert.equal(result[2].command, "cmd b");
  });

  it("T-U03: detects truncation boundaries accurately for 3-line, 5-line, empty, and blank-line-padded commands", () => {
    assert.equal(PREVIEW_MAX_LINES, 4);

    // 3-line short command -> not truncated
    const short3 = buildCommandPreviewMeta("line1\nline2\nline3");
    assert.equal(short3.totalLines, 3);
    assert.equal(short3.isTruncated, false);
    assert.equal(short3.hiddenLineCount, 0);
    assert.equal(short3.previewText, "line1\nline2\nline3");
    assert.equal(short3.fullCommand, "line1\nline2\nline3");

    // 4-line command with single trailing newline -> still 4 lines, not truncated
    const fourWithTrailing = buildCommandPreviewMeta("l1\nl2\nl3\nl4\n");
    assert.equal(fourWithTrailing.totalLines, 4);
    assert.equal(fourWithTrailing.isTruncated, false);
    assert.equal(fourWithTrailing.hiddenLineCount, 0);

    // 5-line command -> truncated with hiddenLineCount = 1
    const fiveLines = buildCommandPreviewMeta("l1\nl2\nl3\nl4\nrm -rf /");
    assert.equal(fiveLines.totalLines, 5);
    assert.equal(fiveLines.isTruncated, true);
    assert.equal(fiveLines.hiddenLineCount, 1);
    assert.equal(fiveLines.previewText, "l1\nl2\nl3\nl4");
    assert.equal(fiveLines.fullCommand, "l1\nl2\nl3\nl4\nrm -rf /");

    // Empty command -> 0 lines, not truncated
    const empty = buildCommandPreviewMeta("");
    assert.equal(empty.totalLines, 0);
    assert.equal(empty.isTruncated, false);
    assert.equal(empty.hiddenLineCount, 0);
    assert.equal(empty.previewText, "");

    // Leading blank-line spoofing attempt -> leading blank lines MUST count!
    const spoofed = buildCommandPreviewMeta("\n\n\n\nrm -rf /srv/data");
    assert.equal(spoofed.totalLines, 5);
    assert.equal(spoofed.isTruncated, true);
    assert.equal(spoofed.hiddenLineCount, 1);

    // CRLF normalization
    const crlf = buildCommandPreviewMeta("a\r\nb\r\nc\r\nd\r\ne\r\nf");
    assert.equal(crlf.totalLines, 6);
    assert.equal(crlf.isTruncated, true);
    assert.equal(crlf.hiddenLineCount, 2);
  });

  it("T-U04: resolves active selection fallback cleanly when items are removed at head, middle, tail, or empty", () => {
    const mk = (id: string) => ({ approvalId: id });
    const prevOrder = ["a", "b", "c"];

    // Still exists -> keeps current selection
    assert.equal(
      resolveActiveApprovalId([mk("a"), mk("b"), mk("c")], "b", prevOrder),
      "b"
    );

    // Middle removed -> falls onto next item occupying same index ("c")
    assert.equal(
      resolveActiveApprovalId([mk("a"), mk("c")], "b", prevOrder),
      "c"
    );

    // Head removed -> falls onto new head ("b")
    assert.equal(
      resolveActiveApprovalId([mk("b"), mk("c")], "a", prevOrder),
      "b"
    );

    // Tail removed -> falls back to new tail ("b")
    assert.equal(
      resolveActiveApprovalId([mk("a"), mk("b")], "c", prevOrder),
      "b"
    );

    // Without previousOrderedIds -> falls back to items[0]
    assert.equal(resolveActiveApprovalId([mk("x"), mk("y")], "z"), "x");

    // Empty queue -> null
    assert.equal(resolveActiveApprovalId([], "a", prevOrder), null);
  });

  it("T-U05: formats countdown accurately under positive/negative server clock offsets, <60s urgency, and expiry", () => {
    const baseNow = 1_700_000_000_000;

    // Undefined expiresAtMs -> null (no countdown rendered)
    assert.equal(formatApprovalCountdown(undefined, baseNow, 0), null);

    // Normal countdown: 272s remaining -> 04:32, not urgent
    const normal = formatApprovalCountdown(baseNow + 272_000, baseNow, 0);
    assert.deepEqual(normal, {
      label: "04:32",
      isUrgent: false,
      isExpired: false,
    });

    // Positive serverOffsetMs (+120s: server is 2 min ahead of local clock)
    // Raw local diff is 165s, effective remaining is 45s -> urgent (< 60s)
    const positiveSkew = formatApprovalCountdown(
      baseNow + 165_000,
      baseNow,
      120_000
    );
    assert.deepEqual(positiveSkew, {
      label: "00:45",
      isUrgent: true,
      isExpired: false,
    });

    // Negative serverOffsetMs (-90s: server is 90s behind local clock)
    // Raw local diff is 30s, effective remaining is 120s -> 02:00, not urgent
    const negativeSkew = formatApprovalCountdown(
      baseNow + 30_000,
      baseNow,
      -90_000
    );
    assert.deepEqual(negativeSkew, {
      label: "02:00",
      isUrgent: false,
      isExpired: false,
    });

    // Expired
    const expired = formatApprovalCountdown(baseNow - 1000, baseNow, 0);
    assert.deepEqual(expired, {
      label: "已过期",
      isUrgent: true,
      isExpired: true,
    });

    // >= 1 hour formatting
    const overHour = formatApprovalCountdown(baseNow + 3_661_000, baseNow, 0);
    assert.deepEqual(overHour, {
      label: "01:01:01",
      isUrgent: false,
      isExpired: false,
    });

    // Earliest expiry selector
    assert.equal(
      findEarliestExpiresAtMs([
        { expiresAtMs: undefined },
        { expiresAtMs: 5000 },
        { expiresAtMs: 3000 },
      ]),
      3000
    );
    assert.equal(findEarliestExpiresAtMs([{ expiresAtMs: undefined }]), undefined);
  });

  it("enforces SEC-01/02/03/04/06 guards and local state reconciliation rules", () => {
    const itemA: PendingApprovalItem = {
      approvalId: "a1",
      sessionId: "sess_1",
      anchorMessageId: "msg_1",
      nodeName: "db-01",
      command: "l1\nl2\nl3\nl4\nl5",
      riskLevel: "L2",
      matchedRules: ["l2_service"],
      createdAtMs: 100,
      editable: true,
    };
    const itemB: PendingApprovalItem = {
      approvalId: "a2",
      sessionId: "sess_1",
      anchorMessageId: "msg_2",
      nodeName: "web-01",
      command: "nginx -t",
      riskLevel: "L2",
      matchedRules: [],
      createdAtMs: 200,
      editable: true,
    };

    // SEC-01: truncated & not expanded blocks approve
    const blocked = evaluateApproveGuard({
      item: itemA,
      activeSessionId: "sess_1",
      isTruncated: true,
      isCommandExpanded: false,
      isEditing: false,
      isSubmitting: false,
      isL3Confirmed: false,
    });
    assert.equal(blocked.canApprove, false);
    assert.equal(blocked.blockedByTruncation, true);

    // SEC-02: cross-session binding check
    assert.equal(isApprovalBoundToSession(itemA, "sess_1"), true);
    assert.equal(isApprovalBoundToSession(itemA, "sess_2"), false);

    // SEC-04: keyboard policy
    assert.equal(resolveDockKeyboardAction({ key: "Enter", isEditing: false }), "noop");
    assert.equal(resolveDockKeyboardAction({ key: "Enter", isEditing: true }), "noop");
    assert.equal(resolveDockKeyboardAction({ key: " ", isEditing: false }), "noop");
    assert.equal(resolveDockKeyboardAction({ key: "Escape", isEditing: true }), "exit_edit");
    assert.equal(resolveDockKeyboardAction({ key: "Escape", isEditing: false }), "noop");

    // SEC-06: empty draft rejected
    assert.equal(validateModifiedCommandDraft("   \n\t ").valid, false);
    assert.equal(validateModifiedCommandDraft("  echo ok  ").valid, true);

    // Reconciliation: concurrent removal while editing + session switch reset + new arrival auto-expand
    let st = createInitialApprovalDockState("sess_1", [itemA, itemB]);
    st = {
      ...st,
      isCollapsed: true,
      editingApprovalId: "a1",
      draftByApprovalId: { a1: "modified a1" },
    };

    // Concurrent removal of edited item a1 -> exits edit, clears draft, moves to a2
    const afterConcurrent = reconcileApprovalDockState(st, {
      activeSessionId: "sess_1",
      items: [itemB],
    });
    assert.equal(afterConcurrent.concurrentEditedRemovedId, "a1");
    assert.equal(afterConcurrent.nextState.editingApprovalId, null);
    assert.equal(afterConcurrent.nextState.draftByApprovalId.a1, undefined);
    assert.equal(afterConcurrent.nextState.selectedApprovalId, "a2");

    // New item arrives while collapsed -> auto-expands
    const itemC: PendingApprovalItem = {
      ...itemB,
      approvalId: "a3",
      createdAtMs: 300,
    };
    const afterArrival = reconcileApprovalDockState(
      { ...afterConcurrent.nextState, isCollapsed: true },
      { activeSessionId: "sess_1", items: [itemB, itemC] }
    );
    assert.equal(afterArrival.nextState.isCollapsed, false);

    // Session switch -> resets everything
    const afterSwitch = reconcileApprovalDockState(
      {
        ...afterArrival.nextState,
        isCollapsed: true,
        editingApprovalId: "a2",
        draftByApprovalId: { a2: "draft" },
        errorByApprovalId: { a2: "err" },
      },
      { activeSessionId: "sess_2", items: [] }
    );
    assert.equal(afterSwitch.nextState.sessionId, "sess_2");
    assert.equal(afterSwitch.nextState.isCollapsed, false);
    assert.equal(afterSwitch.nextState.editingApprovalId, null);
    assert.deepEqual(afterSwitch.nextState.draftByApprovalId, {});
    assert.deepEqual(afterSwitch.nextState.errorByApprovalId, {});
    assert.deepEqual(afterSwitch.nextState.l3ConfirmedIds, {});
  });

  it("SEC-01 regression: flags single-line >120 chars and suspicious horizontal whitespace padding as truncated", () => {
    assert.equal(PREVIEW_MAX_LINE_LENGTH, 120);
    assert.equal(PREVIEW_SUSPICIOUS_WHITESPACE_RUN, 12);

    // Normal short single-line command -> not truncated
    const normal = buildCommandPreviewMeta("systemctl status nginx --no-pager");
    assert.equal(normal.totalLines, 1);
    assert.equal(normal.isTruncated, false);
    assert.equal(normal.truncationReason, null);
    assert.equal(normal.hasSuspiciousWhitespacePadding, false);

    // Adversarial sample 1: 180-char single-line command with dangerous tail
    const tail = " && rm -rf /tmp/data";
    const prefix = "echo " + "a".repeat(180 - 5 - tail.length);
    const longSingleLine = prefix + tail;
    assert.equal(longSingleLine.length, 180);

    const longMeta = buildCommandPreviewMeta(longSingleLine);
    assert.equal(longMeta.totalLines, 1);
    assert.equal(longMeta.maxLineLength, 180);
    assert.equal(longMeta.isTruncated, true);
    assert.equal(longMeta.truncationReason, "long_line");
    assert.equal(longMeta.hiddenLineCount, 0);
    assert.equal(longMeta.fullCommand, longSingleLine);

    // Adversarial sample 2a: 120 spaces padding hiding dangerous tail
    const heavySpacePad = `ls -la${" ".repeat(120)}&& rm -rf /tmp/data`;
    const heavyPadMeta = buildCommandPreviewMeta(heavySpacePad);
    assert.equal(heavyPadMeta.totalLines, 1);
    assert.equal(heavyPadMeta.hasSuspiciousWhitespacePadding, true);
    assert.equal(heavyPadMeta.isTruncated, true);
    assert.equal(heavyPadMeta.truncationReason, "long_line");
    assert.equal(heavyPadMeta.fullCommand, heavySpacePad);

    // Adversarial sample 2b: total length <= 120 chars but >= 12 consecutive spaces/tabs
    const shortSpacePad = `ls -la${" ".repeat(16)}&& rm -rf /tmp/data`;
    assert.ok(shortSpacePad.length <= PREVIEW_MAX_LINE_LENGTH);
    const shortPadMeta = buildCommandPreviewMeta(shortSpacePad);
    assert.equal(shortPadMeta.hasSuspiciousWhitespacePadding, true);
    assert.equal(shortPadMeta.isTruncated, true);
    assert.equal(shortPadMeta.truncationReason, "long_line");

    const tabPad = `ls -la${"\t".repeat(12)}&& rm -rf /tmp/data`;
    const tabPadMeta = buildCommandPreviewMeta(tabPad);
    assert.equal(tabPadMeta.hasSuspiciousWhitespacePadding, true);
    assert.equal(tabPadMeta.isTruncated, true);
    assert.equal(tabPadMeta.truncationReason, "long_line");

    // Combined multi-line + long-line -> truncationReason === "both"
    const bothCmd = ["l1", "l2", "l3", "l4", longSingleLine].join("\n");
    const bothMeta = buildCommandPreviewMeta(bothCmd);
    assert.equal(bothMeta.totalLines, 5);
    assert.equal(bothMeta.hiddenLineCount, 1);
    assert.equal(bothMeta.isTruncated, true);
    assert.equal(bothMeta.truncationReason, "both");
  });

  it("self-handled suppression & L3 per-ID draft reset helpers behave deterministically", () => {
    const itemA: PendingApprovalItem = {
      approvalId: "l3_a",
      sessionId: "sess_1",
      anchorMessageId: "msg_a",
      nodeName: "db-01",
      command: "rm -rf /tmp/cache-a",
      riskLevel: "L3",
      matchedRules: ["l3_rm"],
      createdAtMs: 100,
      editable: true,
    };
    const itemB: PendingApprovalItem = {
      approvalId: "l3_b",
      sessionId: "sess_1",
      anchorMessageId: "msg_b",
      nodeName: "db-02",
      command: "rm -rf /tmp/cache-b",
      riskLevel: "L3",
      matchedRules: ["l3_rm"],
      createdAtMs: 200,
      editable: true,
    };

    // Self-handled ID helper checks all three sets
    assert.equal(
      isSelfHandledApprovalId("l3_a", { inFlightIds: new Set(["l3_a"]) }),
      true
    );
    assert.equal(
      isSelfHandledApprovalId("l3_a", { submittingIds: new Set(["l3_a"]) }),
      true
    );
    assert.equal(
      isSelfHandledApprovalId("l3_a", { selfResolvedIds: new Set(["l3_a"]) }),
      true
    );
    assert.equal(
      isSelfHandledApprovalId("l3_a", {
        inFlightIds: new Set(["l3_b"]),
        submittingIds: new Set(),
        selfResolvedIds: new Set(),
      }),
      false
    );

    // Self-submitted edited item removed from SSOT -> exits edit & cleans up without flagging concurrent removal
    let st = createInitialApprovalDockState("sess_1", [itemA, itemB]);
    st = {
      ...st,
      editingApprovalId: "l3_a",
      draftByApprovalId: { l3_a: "rm -rf /tmp/cache-a-2" },
      l3ConfirmedIds: { l3_a: true, l3_b: true },
    };

    const suppressed = reconcileApprovalDockState(st, {
      activeSessionId: "sess_1",
      items: [itemB],
      suppressedConcurrentIds: new Set(["l3_a"]),
    });
    assert.equal(suppressed.concurrentEditedRemovedId, null);
    assert.equal(suppressed.concurrentRemovedId, null);
    assert.equal(suppressed.nextState.editingApprovalId, null);
    assert.equal(suppressed.nextState.l3ConfirmedIds.l3_a, undefined);
    assert.equal(suppressed.nextState.l3ConfirmedIds.l3_b, true);

    // Editing L3 draft resets ONLY that approvalId's L3 confirmation to false
    const withBothConfirmed: typeof st = {
      ...st,
      draftByApprovalId: { l3_a: itemA.command },
      l3ConfirmedIds: { l3_a: true, l3_b: true },
    };
    const afterEdit = applyApprovalDraftChange(
      withBothConfirmed,
      "l3_a",
      "rm -rf /tmp/cache-a-modified"
    );
    assert.equal(afterEdit.l3ConfirmedIds.l3_a, false);
    assert.equal(afterEdit.l3ConfirmedIds.l3_b, true);
  });
});

// ============================================================================
// Phase 2A Pure Function Tests (T-P2-U01 ~ T-P2-U06)
// ============================================================================

function makeP2Item(
  overrides: Partial<PendingApprovalItem> & { approvalId: string }
): PendingApprovalItem {
  return {
    sessionId: "sess_1",
    anchorMessageId: `msg_${overrides.approvalId}`,
    nodeName: "web-01",
    nodeId: "node_web01",
    command: "systemctl reload nginx",
    riskLevel: "L2",
    matchedRules: ["l2_service"],
    createdAtMs: 1000,
    editable: true,
    ...overrides,
  };
}

describe("approvalDockHelpers — Phase 2A (T-P2-U01 ~ T-P2-U06)", () => {
  it("T-P2-U01: strictly groups L2 commands by === equality, separates trailing space, and never aggregates identical L3", () => {
    const items: PendingApprovalItem[] = [
      makeP2Item({
        approvalId: "l2_1",
        nodeName: "web-01",
        command: "systemctl reload nginx",
      }),
      makeP2Item({
        approvalId: "l2_2",
        nodeName: "web-02",
        command: "systemctl reload nginx",
      }),
      // Trailing space MUST NOT aggregate with exact command (SEC-08)
      makeP2Item({
        approvalId: "l2_space",
        nodeName: "web-03",
        command: "systemctl reload nginx ",
      }),
      // Identical L3 commands MUST NEVER aggregate (SEC-05)
      makeP2Item({
        approvalId: "l3_1",
        nodeName: "db-01",
        riskLevel: "L3",
        command: "rm -rf /var/lib/pg/old",
      }),
      makeP2Item({
        approvalId: "l3_2",
        nodeName: "db-02",
        riskLevel: "L3",
        command: "rm -rf /var/lib/pg/old",
      }),
    ];

    const groups = groupPendingApprovalsForBatch(items);
    assert.equal(groups.length, 4);

    // Group 0: aggregated L2 across web-01 & web-02
    assert.equal(groups[0].isCrossNodeAggregate, true);
    assert.equal(groups[0].batchApprovable, true);
    assert.equal(groups[0].riskLevel, "L2");
    assert.deepEqual(
      groups[0].items.map((i) => i.approvalId),
      ["l2_1", "l2_2"]
    );

    // Group 1: trailing-space L2 stays isolated
    assert.equal(groups[1].isCrossNodeAggregate, false);
    assert.equal(groups[1].batchApprovable, true);
    assert.deepEqual(
      groups[1].items.map((i) => i.approvalId),
      ["l2_space"]
    );

    // Groups 2 & 3: identical L3 items remain strictly separate and non-batch-approvable
    assert.equal(groups[2].isCrossNodeAggregate, false);
    assert.equal(groups[2].batchApprovable, false);
    assert.deepEqual(
      groups[2].items.map((i) => i.approvalId),
      ["l3_1"]
    );
    assert.equal(groups[3].isCrossNodeAggregate, false);
    assert.equal(groups[3].batchApprovable, false);
    assert.deepEqual(
      groups[3].items.map((i) => i.approvalId),
      ["l3_2"]
    );
  });

  it("T-P2-U02: blocks L3, >4 lines, >120-char line, whitespace padding, cross-session, and submitting; unlocks expanded L2", () => {
    const l3 = makeP2Item({ approvalId: "l3", riskLevel: "L3" });
    const multiLine = makeP2Item({
      approvalId: "ml",
      command: "l1\nl2\nl3\nl4\nl5",
    });
    const longSingle = makeP2Item({
      approvalId: "long1",
      command: `echo ${"a".repeat(130)} && rm -rf /tmp/x`,
    });
    const padded = makeP2Item({
      approvalId: "pad1",
      command: `ls -la${" ".repeat(16)}&& rm -rf /tmp/x`,
    });
    const crossSession = makeP2Item({
      approvalId: "cross",
      sessionId: "sess_OTHER",
    });
    const normal = makeP2Item({ approvalId: "ok1", command: "nginx -s reload" });

    assert.deepEqual(
      evaluateBatchApproveEligibility(l3, "sess_1", {}, new Set()),
      { eligible: false, reason: "l3_requires_individual_confirm" }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(multiLine, "sess_1", {}, new Set()),
      { eligible: false, reason: "truncated_requires_expand" }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(longSingle, "sess_1", {}, new Set()),
      { eligible: false, reason: "truncated_requires_expand" }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(padded, "sess_1", {}, new Set()),
      { eligible: false, reason: "truncated_requires_expand" }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(crossSession, "sess_1", {}, new Set()),
      { eligible: false, reason: "session_mismatch" }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(normal, "sess_1", {}, new Set(["ok1"])),
      { eligible: false, reason: "submitting" }
    );

    // Normal L2 and explicitly expanded truncated L2 are eligible
    assert.deepEqual(
      evaluateBatchApproveEligibility(normal, "sess_1", {}, new Set()),
      { eligible: true }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(
        multiLine,
        "sess_1",
        { ml: true },
        new Set()
      ),
      { eligible: true }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(
        longSingle,
        "sess_1",
        { long1: true },
        new Set()
      ),
      { eligible: true }
    );
    assert.deepEqual(
      evaluateBatchApproveEligibility(
        padded,
        "sess_1",
        { pad1: true },
        new Set()
      ),
      { eligible: true }
    );
  });

  it("T-P2-U03: anti-TOCTOU selection reconciliation never auto-selects new arrivals and prunes vanished/ineligible items", () => {
    const a = makeP2Item({ approvalId: "a" });
    const b = makeP2Item({ approvalId: "b", command: "1\n2\n3\n4\n5" });
    const cNew = makeP2Item({ approvalId: "c_new" });
    const dL3 = makeP2Item({ approvalId: "d_l3", riskLevel: "L3" });

    // Initial selection had a, b (expanded), ghost (vanished), d_l3 (invalid)
    const initialSelected = new Set(["a", "b", "ghost", "d_l3"]);

    // Case 1: c_new arrives via SSE while b is still expanded -> keeps a & b, drops ghost & d_l3, NEVER selects c_new
    const next1 = reconcileBatchSelection(
      initialSelected,
      [a, b, cNew, dL3],
      "sess_1",
      { b: true },
      new Set()
    );
    assert.deepEqual(Array.from(next1), ["a", "b"]);

    // Case 2: b is collapsed back -> b pruned immediately
    const next2 = reconcileBatchSelection(
      next1,
      [a, b, cNew],
      "sess_1",
      { b: false },
      new Set()
    );
    assert.deepEqual(Array.from(next2), ["a"]);

    // Case 3: a enters submitting -> a pruned immediately
    const next3 = reconcileBatchSelection(
      next2,
      [a, b, cNew],
      "sess_1",
      {},
      new Set(["a"])
    );
    assert.deepEqual(Array.from(next3), []);
  });

  it("T-P2-U04: summarizes selected item count and deduplicated node count accurately", () => {
    const items = [
      makeP2Item({ approvalId: "1", nodeName: "web-01" }),
      makeP2Item({ approvalId: "2", nodeName: "web-01" }),
      makeP2Item({ approvalId: "3", nodeName: "web-02" }),
      makeP2Item({ approvalId: "4", nodeName: "db-01" }),
    ];

    const summary = summarizeBatchSelection(new Set(["1", "2", "3"]), items);
    assert.deepEqual(summary, {
      count: 3,
      uniqueNodeCount: 2,
      nodeNames: ["web-01", "web-02"],
    });

    assert.deepEqual(summarizeBatchSelection(new Set(), items), {
      count: 0,
      uniqueNodeCount: 0,
      nodeNames: [],
    });
  });

  it("T-P2-U05: validates reject reason normalization and 200-char boundary", () => {
    assert.equal(REJECT_REASON_MAX_LENGTH, 200);

    // Blank / whitespace normalizes to undefined
    assert.deepEqual(validateRejectReason(""), {
      valid: true,
      normalized: undefined,
    });
    assert.deepEqual(validateRejectReason("   \t\n  "), {
      valid: true,
      normalized: undefined,
    });

    // Valid text trimmed cleanly
    assert.deepEqual(validateRejectReason("  请改为只读命令排查  "), {
      valid: true,
      normalized: "请改为只读命令排查",
    });

    // Exact 200 chars -> valid
    const exact200 = "a".repeat(200);
    assert.deepEqual(validateRejectReason(exact200), {
      valid: true,
      normalized: exact200,
    });

    // 201 chars -> blocked
    const over201 = "a".repeat(201);
    const overRes = validateRejectReason(over201);
    assert.equal(overRes.valid, false);
    assert.ok(overRes.errorMessage?.includes("200"));
  });

  it("T-P2-U06: computes lightweight line diff with no-change detection, add/remove, 1-line context folding, and >200-line fallback", () => {
    assert.equal(COMMAND_DIFF_SIMPLE_MODE_LINE_LIMIT, 200);

    // 1. No changes
    const same = computeCommandLineDiff("nginx -t\nnginx -s reload", "nginx -t\nnginx -s reload");
    assert.deepEqual(same, {
      hasChanges: false,
      addedCount: 0,
      removedCount: 0,
      fallbackSimpleMode: false,
      hunks: [],
    });

    // 2. Multi-line diff with 1-line surrounding context and omitted middle
    const orig = ["l1", "l2", "l3", "l4", "l5", "l6", "l7"].join("\n");
    const mod = ["l1", "l2", "l3", "l4", "l5", "l6", "l7_modified", "l8_added"].join("\n");
    const diff = computeCommandLineDiff(orig, mod);
    assert.equal(diff.hasChanges, true);
    assert.equal(diff.fallbackSimpleMode, false);
    assert.equal(diff.removedCount, 1);
    assert.equal(diff.addedCount, 2);
    assert.deepEqual(diff.hunks, [
      { type: "omitted", text: "... 省略 5 行未变更 ...", omittedCount: 5 },
      { type: "context", text: "l6" },
      { type: "removed", text: "l7" },
      { type: "added", text: "l7_modified" },
      { type: "added", text: "l8_added" },
    ]);

    // 3. >200 combined lines triggers simple fallback mode without throwing or hanging
    const bigOrig = Array.from({ length: 120 }, (_, idx) => `line_${idx + 1}`).join("\n");
    const bigMod = Array.from({ length: 120 }, (_, idx) =>
      idx === 60 ? "line_61_changed" : `line_${idx + 1}`
    ).join("\n");
    const bigDiff = computeCommandLineDiff(bigOrig, bigMod);
    assert.equal(bigDiff.hasChanges, true);
    assert.equal(bigDiff.fallbackSimpleMode, true);
    assert.equal(bigDiff.removedCount, 1);
    assert.equal(bigDiff.addedCount, 1);
    assert.ok(bigDiff.hunks.some((h) => h.type === "removed" && h.text === "line_61"));
    assert.ok(bigDiff.hunks.some((h) => h.type === "added" && h.text === "line_61_changed"));
  });

  it("resolves effective view mode and runs controlled concurrency batch pool with max concurrency = 3", async () => {
    const l2a = makeP2Item({ approvalId: "a", riskLevel: "L2" });
    const l2b = makeP2Item({ approvalId: "b", riskLevel: "L2" });
    const l3a = makeP2Item({ approvalId: "c", riskLevel: "L3" });
    const l3b = makeP2Item({ approvalId: "d", riskLevel: "L3" });

    assert.equal(resolveEffectiveViewMode([l2a], null), "single");
    assert.equal(resolveEffectiveViewMode([l2a, l3a], null), "single");
    assert.equal(resolveEffectiveViewMode([l3a, l3b], null), "single");
    assert.equal(resolveEffectiveViewMode([l2a, l2b], null), "batch");
    assert.equal(resolveEffectiveViewMode([l2a, l2b], "single"), "single");
    assert.equal(resolveEffectiveViewMode([l2a, l2b], "batch", "a"), "single");

    // Concurrency cap = 3 and per-item try/catch isolation
    assert.equal(BATCH_CONCURRENCY, 3);
    let active = 0;
    let peak = 0;
    const progressSnapshots: number[] = [];
    const batchItems = ["t1", "t2", "t3", "t4", "t5"].map((id) => ({
      approvalId: id,
    }));

    const result = await runBatchWithConcurrency(
      batchItems,
      "approve",
      async (item) => {
        active += 1;
        peak = Math.max(peak, active);
        await new Promise((r) => setTimeout(r, 8));
        active -= 1;
        if (item.approvalId === "t3") {
          throw new Error("boom t3");
        }
        if (item.approvalId === "t4") {
          return { ok: false, errorMessage: "rejected by ast" };
        }
        return { ok: true };
      },
      {
        onProgress: (p) => progressSnapshots.push(p.completed),
      }
    );

    assert.ok(peak <= 3);
    assert.equal(peak, 3);
    assert.equal(result.total, 5);
    assert.equal(result.completed, 5);
    assert.deepEqual(result.succeededIds.sort(), ["t1", "t2", "t5"]);
    assert.deepEqual(result.failedById, {
      t3: "boom t3",
      t4: "rejected by ast",
    });
    assert.deepEqual(progressSnapshots, [1, 2, 3, 4, 5]);
  });

  it("H-04 + L-09: detects all Unicode bidi/invisible control chars and bare CR, forces truncation gate, and escapes visibly", () => {
    const suspiciousChars = [
      ["LRE", "\u202A", "\\u202A"],
      ["RLE", "\u202B", "\\u202B"],
      ["PDF", "\u202C", "\\u202C"],
      ["LRO", "\u202D", "\\u202D"],
      ["RLO", "\u202E", "\\u202E"],
      ["LRI", "\u2066", "\\u2066"],
      ["RLI", "\u2067", "\\u2067"],
      ["FSI", "\u2068", "\\u2068"],
      ["PDI", "\u2069", "\\u2069"],
      ["LRM", "\u200E", "\\u200E"],
      ["RLM", "\u200F", "\\u200F"],
      ["ZWSP", "\u200B", "\\u200B"],
      ["ZWNJ", "\u200C", "\\u200C"],
      ["ZWJ", "\u200D", "\\u200D"],
      ["WJ", "\u2060", "\\u2060"],
      ["BOM", "\uFEFF", "\\uFEFF"],
      ["CR", "\r", "\\r"],
    ] as const;

    for (const [label, ch, expectedEscape] of suspiciousChars) {
      const cmd = `echo audit-ok ${ch}; systemctl stop nginx #`;
      const meta = buildCommandPreviewMeta(cmd);
      assert.equal(meta.hasSuspiciousControlChars, true, `${label} must set hasSuspiciousControlChars`);
      assert.equal(meta.isTruncated, true, `${label} must force isTruncated`);
      assert.equal(meta.truncationReason, "control_chars", `${label} truncationReason`);
      const sanitized = sanitizeCommandForDisplay(cmd);
      assert.ok(sanitized.includes(expectedEscape), `${label} expected escape ${expectedEscape}, got ${sanitized}`);
      assert.equal(sanitized.includes(ch), false, `${label} raw control char remained in display string`);
    }

    // L-09: bare CR stays on single line; CRLF remains normal line break without false positive.
    const crMeta = buildCommandPreviewMeta("echo ok\rmalicious");
    assert.equal(crMeta.totalLines, 1);
    assert.equal(crMeta.hasSuspiciousControlChars, true);
    assert.equal(sanitizeCommandForDisplay("echo ok\rmalicious"), "echo ok\\rmalicious");

    const crlfMeta = buildCommandPreviewMeta("echo line1\r\necho line2");
    assert.equal(crlfMeta.totalLines, 2);
    assert.equal(crlfMeta.hasSuspiciousControlChars, false);
    assert.equal(crlfMeta.isTruncated, false);
  });

  it("M-07: enforces SEC-01 truncation/control-char expand gate during edit mode and resets expansion on draft change", () => {
    const item = makeP2Item({ approvalId: "m07_1", sessionId: "sess_p2", riskLevel: "L2" });
    const blocked = evaluateApproveGuard({
      item,
      activeSessionId: item.sessionId,
      isTruncated: true,
      isCommandExpanded: false,
      isEditing: true,
      isSubmitting: false,
      isL3Confirmed: false,
    });
    assert.equal(blocked.canApprove, false);
    assert.equal(blocked.blockedByTruncation, true);

    const allowedAfterExpand = evaluateApproveGuard({
      item,
      activeSessionId: item.sessionId,
      isTruncated: true,
      isCommandExpanded: true,
      isEditing: true,
      isSubmitting: false,
      isL3Confirmed: false,
    });
    assert.equal(allowedAfterExpand.canApprove, true);
    assert.equal(allowedAfterExpand.blockedByTruncation, false);

    // Editing draft resets expandedCommandIds so modified truncated draft requires re-review.
    const state = {
      ...createInitialApprovalDockState(item.sessionId, [item]),
      expandedCommandIds: { m07_1: true },
      draftByApprovalId: { m07_1: "echo 2_orig" },
    };
    const afterChange = applyApprovalDraftChange(state, "m07_1", "echo 2");
    assert.equal(afterChange.expandedCommandIds["m07_1"], false);
  });
});
