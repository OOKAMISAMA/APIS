import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applySubagentProgressEvent,
  findSubagentProgress,
  markSubagentProgressCanceled,
  type RealtimeSubagentProgress,
} from "./sseSubagentProgress.ts";

describe("sseSubagentProgress reducer — anti-crosstalk, monotonic ordering, terminal lock", () => {
  it("ignores cross-session events and events when no session is active", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};

    // No active session
    map = applySubagentProgressEvent(map, null, {
      session_id: "sess_A",
      tool_call_id: "call_1",
      triage_id: "trg_1",
      status: "running",
      steps_used: 1,
      max_steps: 6,
    });
    assert.deepEqual(map, {});

    // Different session
    map = applySubagentProgressEvent(map, "sess_B", {
      session_id: "sess_A",
      tool_call_id: "call_1",
      triage_id: "trg_1",
      status: "running",
      steps_used: 1,
      max_steps: 6,
    });
    assert.deepEqual(map, {});
  });

  it("rejects out-of-order regressed timestamps, steps, exec counts, and duration while running", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};

    map = applySubagentProgressEvent(
      map,
      "sess_1",
      {
        session_id: "sess_1",
        tool_call_id: "call_sub_1",
        triage_id: "trg_01",
        status: "running",
        steps_used: 3,
        max_steps: 6,
        exec_count: 5,
        latest_node_id: "node_1",
        latest_command: "ss -tulpn",
        duration_ms: 4200,
        timestamp: "2026-12-24T10:00:05.000Z",
      },
      1000
    );

    // Delayed frame with older timestamp MUST be rejected
    const afterOldTs = applySubagentProgressEvent(
      map,
      "sess_1",
      {
        session_id: "sess_1",
        tool_call_id: "call_sub_1",
        triage_id: "trg_01",
        status: "running",
        steps_used: 4,
        max_steps: 6,
        exec_count: 6,
        duration_ms: 5000,
        timestamp: "2026-12-24T10:00:02.000Z",
      },
      1050
    );
    assert.equal(afterOldTs["call_sub_1"].stepsUsed, 3);
    assert.equal(afterOldTs["call_sub_1"].execCount, 5);

    // Delayed frame with regressed step count MUST be rejected
    const afterRegressedStep = applySubagentProgressEvent(
      map,
      "sess_1",
      {
        session_id: "sess_1",
        tool_call_id: "call_sub_1",
        triage_id: "trg_01",
        status: "running",
        steps_used: 2,
        max_steps: 6,
        exec_count: 3,
        duration_ms: 2100,
        timestamp: "2026-12-24T10:00:06.000Z",
      },
      1100
    );
    assert.equal(afterRegressedStep["call_sub_1"].stepsUsed, 3);
    assert.equal(afterRegressedStep["call_sub_1"].latestCommand, "ss -tulpn");

    // Monotonic forward update succeeds
    const afterAdvance = applySubagentProgressEvent(
      map,
      "sess_1",
      {
        session_id: "sess_1",
        tool_call_id: "call_sub_1",
        triage_id: "trg_01",
        status: "running",
        steps_used: 4,
        max_steps: 6,
        exec_count: 7,
        latest_node_id: "node_2",
        latest_command: "journalctl -u nginx -n 50",
        duration_ms: 6100,
        timestamp: "2026-12-24T10:00:08.000Z",
      },
      1200
    );
    assert.equal(afterAdvance["call_sub_1"].stepsUsed, 4);
    assert.equal(afterAdvance["call_sub_1"].execCount, 7);
    assert.equal(afterAdvance["call_sub_1"].latestNodeId, "node_2");
    assert.equal(
      afterAdvance["call_sub_1"].latestCommand,
      "journalctl -u nginx -n 50"
    );
  });

  it("locks terminal state against delayed running frames and supports lookup by triageId or toolCallId", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};

    map = applySubagentProgressEvent(map, "sess_1", {
      session_id: "sess_1",
      tool_call_id: "call_sub_2",
      triage_id: "trg_02",
      status: "completed",
      steps_used: 4,
      max_steps: 6,
      exec_count: 6,
      duration_ms: 8200,
      summary_preview: "Nginx 上游端口 8080 未监听",
      timestamp: "2026-12-24T10:00:10.000Z",
    });

    // Delayed running frame arrives AFTER completed -> MUST NOT unlock or overwrite
    const afterDelayedRunning = applySubagentProgressEvent(map, "sess_1", {
      session_id: "sess_1",
      tool_call_id: "call_sub_2",
      triage_id: "trg_02",
      status: "running",
      steps_used: 3,
      max_steps: 6,
      exec_count: 4,
      duration_ms: 5000,
      timestamp: "2026-12-24T10:00:12.000Z",
    });

    const foundByTriage = findSubagentProgress(afterDelayedRunning, "", "trg_02");
    const foundByTool = findSubagentProgress(afterDelayedRunning, "call_sub_2");
    assert.ok(foundByTriage);
    assert.equal(foundByTriage, foundByTool);
    assert.equal(foundByTriage.status, "completed");
    assert.equal(foundByTriage.stepsUsed, 4);
    assert.equal(foundByTriage.execCount, 6);
  });

  it("optimistically locks canceled state via markSubagentProgressCanceled and blocks revival", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};

    map = applySubagentProgressEvent(map, "sess_1", {
      session_id: "sess_1",
      tool_call_id: "call_sub_3",
      triage_id: "trg_03",
      status: "running",
      steps_used: 2,
      max_steps: 6,
      exec_count: 3,
      duration_ms: 1900,
    });

    map = markSubagentProgressCanceled(map, "trg_03", 2000);
    assert.equal(map["call_sub_3"].status, "canceled");

    // Late running frame after manual abort MUST NOT revive the card
    map = applySubagentProgressEvent(map, "sess_1", {
      session_id: "sess_1",
      tool_call_id: "call_sub_3",
      triage_id: "trg_03",
      status: "running",
      steps_used: 3,
      max_steps: 6,
      exec_count: 4,
      duration_ms: 2500,
    });
    assert.equal(map["call_sub_3"].status, "canceled");
  });
});
