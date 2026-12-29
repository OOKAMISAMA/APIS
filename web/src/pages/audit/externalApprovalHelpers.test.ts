import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  AUDIT_ORIGIN_OPTIONS,
  computeApprovalCountdown,
  computeServerClockOffsetMs,
  formatExternalApprovalError,
  getAuditOriginBadgeMeta,
  parseAuditSearchParams,
} from "./externalApprovalHelpers.ts";

describe("externalApprovalHelpers URL deep-link parsing", () => {
  it("parses external-approvals, triage (?tab=triage&run=<id>&cron_job_id=<id>), cron, upgrades, commands drill-down, and legacy token-usage redirect", () => {
    assert.deepEqual(
      parseAuditSearchParams("?tab=external-approvals&approval=ext_01abc"),
      {
        tab: "external-approvals",
        approvalId: "ext_01abc",
        triageRunId: null,
        cronJobId: null,
        sessionId: null,
        legacyRedirectTo: null,
        query: null,
        nodeId: null,
        origin: null,
        range: null,
      }
    );

    // Deep link with approval param alone routes directly to external-approvals
    assert.deepEqual(parseAuditSearchParams("?approval=ext_02def"), {
      tab: "external-approvals",
      approvalId: "ext_02def",
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });

    // Triage deep link: ?tab=triage&run=<triage_id>, ?tab=triage&cron_job_id=<cron_id>, and standalone params
    assert.deepEqual(parseAuditSearchParams("?tab=triage&run=trg_01xyz"), {
      tab: "triage",
      approvalId: null,
      triageRunId: "trg_01xyz",
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });
    assert.deepEqual(
      parseAuditSearchParams("?tab=triage&cron_job_id=crn_01abc"),
      {
        tab: "triage",
        approvalId: null,
        triageRunId: null,
        cronJobId: "crn_01abc",
        sessionId: null,
        legacyRedirectTo: null,
        query: null,
        nodeId: null,
        origin: null,
        range: null,
      }
    );
    assert.deepEqual(parseAuditSearchParams("?run=trg_02uvw"), {
      tab: "triage",
      approvalId: null,
      triageRunId: "trg_02uvw",
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });
    assert.deepEqual(parseAuditSearchParams("?tab=triage"), {
      tab: "triage",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });

    // Cron jobs tab deep link
    assert.deepEqual(parseAuditSearchParams("?tab=cron"), {
      tab: "cron",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });

    // Legacy token usage deep links (?tab=token_usage / ?tab=token-usage) resolve to silent /usage?tab=tokens redirect
    assert.equal(
      parseAuditSearchParams("?tab=token_usage").legacyRedirectTo,
      "/usage?tab=tokens"
    );
    assert.equal(
      parseAuditSearchParams("?tab=token-usage&range=30d&origin=mcp")
        .legacyRedirectTo,
      "/usage?tab=tokens&window=30d&origin=mcp"
    );
    assert.equal(
      parseAuditSearchParams("?tab=token_usage&session_id=sess_123")
        .legacyRedirectTo,
      "/usage?tab=tokens&session_id=sess_123"
    );

    // Usage Analytics Tab 2 drill-down params (?q=...&node_id=...&origin=...&range=...)
    assert.deepEqual(
      parseAuditSearchParams(
        "?q=docker+logs&node_id=node_prod_1&origin=external&range=7d"
      ),
      {
        tab: "commands",
        approvalId: null,
        triageRunId: null,
        cronJobId: null,
        sessionId: null,
        legacyRedirectTo: null,
        query: "docker logs",
        nodeId: "node_prod_1",
        origin: "external",
        range: "7d",
      }
    );
    assert.deepEqual(
      parseAuditSearchParams(
        "?q=docker+logs&node_id=node_deleted_9&origin=web&range=90d"
      ),
      {
        tab: "commands",
        approvalId: null,
        triageRunId: null,
        cronJobId: null,
        sessionId: null,
        legacyRedirectTo: null,
        query: "docker logs",
        nodeId: "node_deleted_9",
        origin: "web",
        range: "90d",
      }
    );

    // Explicit commands or upgrades tab ignores/clears approvalId, triageRunId, cronJobId, and sessionId
    assert.deepEqual(
      parseAuditSearchParams(
        "?tab=commands&approval=ext_stale&run=trg_stale&cron_job_id=crn_stale&session_id=sess_stale"
      ),
      {
        tab: "commands",
        approvalId: null,
        triageRunId: null,
        cronJobId: null,
        sessionId: null,
        legacyRedirectTo: null,
        query: null,
        nodeId: null,
        origin: null,
        range: null,
      }
    );
    assert.deepEqual(parseAuditSearchParams("?tab=upgrades"), {
      tab: "upgrades",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });
    assert.deepEqual(parseAuditSearchParams(""), {
      tab: "commands",
      approvalId: null,
      triageRunId: null,
      cronJobId: null,
      sessionId: null,
      legacyRedirectTo: null,
      query: null,
      nodeId: null,
      origin: null,
      range: null,
    });
  });

  it("exposes triage in AUDIT_ORIGIN_OPTIONS for unified three-table audit filtering", () => {
    assert.deepEqual(
      AUDIT_ORIGIN_OPTIONS.map((o) => o.value),
      ["all", "web", "external", "triage"]
    );
  });
});

describe("externalApprovalHelpers server clock skew calibration", () => {
  it("calibrates countdown using server_time offset so fast/slow client clocks do not misjudge expiry", () => {
    // True server time is 10:00:00Z, approval expires at 10:05:00Z (5 minutes left).
    const serverTime = "2026-12-23T10:00:00.000Z";
    const expiresAt = "2026-12-23T10:05:00.000Z";

    // Case A: Client clock is 10 minutes FAST (10:10:00Z).
    // Without calibration, client would wrongly think it expired 5 minutes ago!
    const fastClientNow = Date.parse("2026-12-23T10:10:00.000Z");
    const fastOffset = computeServerClockOffsetMs(serverTime, fastClientNow);
    assert.equal(fastOffset, -10 * 60 * 1000);

    const fastCountdown = computeApprovalCountdown(
      expiresAt,
      fastClientNow,
      fastOffset
    );
    assert.equal(fastCountdown.expired, false);
    assert.equal(fastCountdown.remainingMs, 5 * 60 * 1000);
    assert.equal(fastCountdown.label, "剩余 5m 00s");
    assert.equal(fastCountdown.isUrgent, false);

    // Case B: Client clock is 10 minutes SLOW (09:50:00Z), and 5m10s elapses so server is at 10:05:10Z.
    const slowClientInitial = Date.parse("2026-12-23T09:50:00.000Z");
    const slowOffset = computeServerClockOffsetMs(serverTime, slowClientInitial);
    assert.equal(slowOffset, 10 * 60 * 1000);

    const slowClientLater = slowClientInitial + 5 * 60 * 1000 + 10 * 1000;
    const expiredCountdown = computeApprovalCountdown(
      expiresAt,
      slowClientLater,
      slowOffset
    );
    assert.equal(expiredCountdown.expired, true);
    assert.equal(expiredCountdown.label, "已过期");
  });
});

describe("externalApprovalHelpers origin/approval-mode badges & error messages", () => {
  it("maps client_delegated, apis_oob, none_l1, blocked, and Web fallback accurately", () => {
    const delegated = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_mcp",
      actor_label: "dsh-wsl2-dev",
      tool_name: "apis_exec_mutate",
      approval_mode: "client_delegated",
      status: "completed",
    });
    assert.ok(delegated);
    assert.equal(delegated.label, "MCP · 客户端委托放行");
    assert.equal(delegated.tone, "amber");

    const oobApproved = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_mcp",
      actor_label: "dsh-wsl2-dev",
      tool_name: "apis_exec_mutate",
      approval_mode: "apis_oob",
      status: "completed",
    });
    assert.ok(oobApproved);
    assert.equal(oobApproved.label, "MCP · APIS 人工批准");
    assert.equal(oobApproved.tone, "blue");

    const mcpReadonly = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_mcp",
      actor_label: "dsh-wsl2-dev",
      tool_name: "apis_exec_readonly",
      approval_mode: "none_l1",
      status: "completed",
    });
    assert.ok(mcpReadonly);
    assert.equal(mcpReadonly.label, "MCP · L1 只读");
    assert.equal(mcpReadonly.tone, "emerald");

    const restReadonly = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_rest",
      actor_label: "ci-runner",
      tool_name: "rest",
      approval_mode: "none_l1",
      status: "completed",
    });
    assert.ok(restReadonly);
    assert.equal(restReadonly.label, "REST · L1 只读");
    assert.equal(restReadonly.tone, "emerald");

    const blocked = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_mcp",
      actor_label: "dsh-wsl2-dev",
      tool_name: "apis_exec_mutate",
      approval_mode: "blocked",
      status: "blocked",
    });
    assert.ok(blocked);
    assert.equal(blocked.label, "MCP · 策略阻断");
    assert.equal(blocked.tone, "rose");

    // Standard Web execution returns null so AuditPage falls back to TriggerType badge
    const webRecord = getAuditOriginBadgeMeta({
      session_id: "sess_123",
      status: "completed",
    });
    assert.equal(webRecord, null);

    // Triage executions (web_subagent, external_mcp_triage, external_rest_triage)
    const webSubagent = getAuditOriginBadgeMeta({
      session_id: "sess_123",
      origin_kind: "web_subagent",
      approval_mode: "none_l1",
      status: "completed",
      triage_run_id: "trg_sub_1",
    });
    assert.ok(webSubagent);
    assert.equal(webSubagent.label, "子代理 · L1 只读");
    assert.equal(webSubagent.tone, "emerald");
    assert.equal(webSubagent.triageRunId, "trg_sub_1");
    assert.equal(webSubagent.isTriage, true);

    const mcpTriage = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_mcp_triage",
      actor_label: "dsh-wsl2",
      approval_mode: "none_l1",
      status: "completed",
      triage_run_id: "trg_mcp_1",
    });
    assert.ok(mcpTriage);
    assert.equal(mcpTriage.label, "MCP 委托 · L1 只读");
    assert.equal(mcpTriage.actorLabel, "dsh-wsl2");
    assert.equal(mcpTriage.triageRunId, "trg_mcp_1");

    const blockedTriage = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "external_rest_triage",
      actor_label: "ops-bot",
      approval_mode: "blocked",
      status: "blocked",
      triage_run_id: "trg_rest_1",
    });
    assert.ok(blockedTriage);
    assert.equal(blockedTriage.label, "REST 委托 · 策略阻断");
    assert.equal(blockedTriage.tone, "rose");

    const cronTriage = getAuditOriginBadgeMeta({
      session_id: "",
      origin_kind: "cron_triage",
      approval_mode: "none_l1",
      status: "completed",
      triage_run_id: "trg_cron_1",
    });
    assert.ok(cronTriage);
    assert.equal(cronTriage.protocol, "CRON");
    assert.equal(cronTriage.label, "定时巡检 · L1 只读");
    assert.equal(cronTriage.tone, "blue");
    assert.equal(cronTriage.triageRunId, "trg_cron_1");
  });

  it("localizes known backend external approval error codes clearly", () => {
    assert.ok(formatExternalApprovalError("APPROVAL_EXPIRED").includes("过期"));
    assert.ok(
      formatExternalApprovalError("SERVICE_TOKEN_REVOKED").includes("吊销")
    );
    assert.ok(formatExternalApprovalError("SCOPE_FORBIDDEN").includes("Scope"));
    assert.ok(formatExternalApprovalError("DISPATCH_FAILED").includes("离线"));
    assert.equal(
      formatExternalApprovalError("UNKNOWN_CODE", "custom fallback"),
      "custom fallback"
    );
  });
});
