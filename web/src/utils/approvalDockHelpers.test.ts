import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applyApprovalDraftChange,
  buildCommandPreviewMeta,
  createInitialApprovalDockState,
  evaluateApproveGuard,
  findEarliestExpiresAtMs,
  formatApprovalCountdown,
  isApprovalBoundToSession,
  isSelfHandledApprovalId,
  PREVIEW_MAX_LINE_LENGTH,
  PREVIEW_MAX_LINES,
  PREVIEW_SUSPICIOUS_WHITESPACE_RUN,
  reconcileApprovalDockState,
  resolveActiveApprovalId,
  resolveDockKeyboardAction,
  selectPendingSessionApprovals,
  validateModifiedCommandDraft,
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
