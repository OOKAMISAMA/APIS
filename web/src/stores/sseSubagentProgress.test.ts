import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applySubagentProgressEvent,
  applySubagentProgressEventWithMeta,
  findSubagentProgress,
  markSubagentProgressCanceled,
  MAX_TERMINAL_SUBAGENT_ENTRIES,
  shouldSubagentProgressSetRunning,
  type RealtimeSubagentProgress,
} from "./sseSubagentProgress.ts";

describe("sseSubagentProgress reducer — anti-crosstalk, monotonic ordering, terminal lock", () => {
  it("ignores cross-session events and events when no session is active", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};

    // No active session
    map = applySubagentProgressEvent(map, null, {
      session_id: "sess_A",
      tool_name: "spawn_readonly_subagent",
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
      tool_name: "spawn_readonly_subagent",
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
        tool_name: "spawn_readonly_subagent",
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
        tool_name: "spawn_readonly_subagent",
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
        tool_name: "spawn_readonly_subagent",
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
        tool_name: "spawn_readonly_subagent",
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
      tool_name: "spawn_readonly_subagent",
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
      tool_name: "spawn_readonly_subagent",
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
      tool_name: "spawn_readonly_subagent",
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
      tool_name: "spawn_readonly_subagent",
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

  it("L-04: rejects late running frame after terminal state without flipping isRunning, strictly enforces session_id and tool_name", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};

    // Missing session_id MUST be rejected even when activeSessionId is set
    const missingSess = applySubagentProgressEventWithMeta(map, "sess_1", {
      tool_name: "spawn_readonly_subagent",
      tool_call_id: "call_missing_sess",
      triage_id: "trg_missing_sess",
      status: "running",
      steps_used: 1,
      max_steps: 6,
    });
    assert.equal(missingSess.accepted, false);
    assert.equal(shouldSubagentProgressSetRunning(missingSess), false);

    // Missing tool_name MUST be rejected (strict equality required)
    const missingTool = applySubagentProgressEventWithMeta(map, "sess_1", {
      session_id: "sess_1",
      tool_call_id: "call_missing_tool",
      triage_id: "trg_missing_tool",
      status: "running",
      steps_used: 1,
      max_steps: 6,
    });
    assert.equal(missingTool.accepted, false);
    assert.equal(shouldSubagentProgressSetRunning(missingTool), false);

    // Empty tool_name MUST be rejected
    const emptyTool = applySubagentProgressEventWithMeta(map, "sess_1", {
      session_id: "sess_1",
      tool_name: "   ",
      tool_call_id: "call_empty_tool",
      triage_id: "trg_empty_tool",
      status: "running",
      steps_used: 1,
      max_steps: 6,
    });
    assert.equal(emptyTool.accepted, false);
    assert.equal(shouldSubagentProgressSetRunning(emptyTool), false);

    // Mismatched tool_name MUST be rejected
    const wrongTool = applySubagentProgressEventWithMeta(map, "sess_1", {
      session_id: "sess_1",
      tool_name: "execute_command",
      tool_call_id: "call_wrong_tool",
      triage_id: "trg_wrong_tool",
      status: "running",
      steps_used: 1,
      max_steps: 6,
    });
    assert.equal(wrongTool.accepted, false);
    assert.equal(shouldSubagentProgressSetRunning(wrongTool), false);

    // Valid running frame with matching tool_name is accepted and may set isRunning
    const started = applySubagentProgressEventWithMeta(map, "sess_1", {
      session_id: "sess_1",
      tool_name: "spawn_readonly_subagent",
      tool_call_id: "call_sub_l04",
      triage_id: "trg_l04",
      status: "running",
      steps_used: 1,
      max_steps: 6,
      duration_ms: 500,
    });
    assert.equal(started.accepted, true);
    assert.equal(shouldSubagentProgressSetRunning(started), true);
    map = started.map;

    // Terminal completion accepted (does NOT set isRunning=true)
    const completed = applySubagentProgressEventWithMeta(map, "sess_1", {
      session_id: "sess_1",
      tool_name: "spawn_readonly_subagent",
      tool_call_id: "call_sub_l04",
      triage_id: "trg_l04",
      status: "completed",
      steps_used: 3,
      max_steps: 6,
      duration_ms: 2100,
    });
    assert.equal(completed.accepted, true);
    assert.equal(shouldSubagentProgressSetRunning(completed), false);
    map = completed.map;

    // Delayed running frame after completed MUST be rejected (accepted=false, shouldSetRunning=false)
    const lateRunning = applySubagentProgressEventWithMeta(map, "sess_1", {
      session_id: "sess_1",
      tool_name: "spawn_readonly_subagent",
      tool_call_id: "call_sub_l04",
      triage_id: "trg_l04",
      status: "running",
      steps_used: 2,
      max_steps: 6,
      duration_ms: 1500,
    });
    assert.equal(lateRunning.accepted, false);
    assert.equal(shouldSubagentProgressSetRunning(lateRunning), false);
    assert.equal(lateRunning.map["call_sub_l04"].status, "completed");
  });

  it("L-04: evicts oldest terminal entries beyond capacity cap while preserving running entries", () => {
    let map: Record<string, RealtimeSubagentProgress> = {};
    assert.equal(MAX_TERMINAL_SUBAGENT_ENTRIES, 100);

    // Seed 2 active running entries (must NEVER be evicted).
    map = applySubagentProgressEvent(
      map,
      "sess_cap",
      {
        session_id: "sess_cap",
        tool_name: "spawn_readonly_subagent",
        tool_call_id: "call_active_1",
        triage_id: "trg_active_1",
        status: "running",
        steps_used: 1,
        max_steps: 6,
      },
      10
    );
    map = applySubagentProgressEvent(
      map,
      "sess_cap",
      {
        session_id: "sess_cap",
        tool_name: "spawn_readonly_subagent",
        tool_call_id: "call_active_2",
        triage_id: "trg_active_2",
        status: "running",
        steps_used: 1,
        max_steps: 6,
      },
      20
    );

    // Insert 105 terminal entries with monotonically increasing receivedAt timestamps.
    for (let i = 1; i <= 105; i++) {
      map = applySubagentProgressEvent(
        map,
        "sess_cap",
        {
          session_id: "sess_cap",
          tool_name: "spawn_readonly_subagent",
          tool_call_id: `call_term_${i}`,
          triage_id: `trg_term_${i}`,
          status: "completed",
          steps_used: 2,
          max_steps: 6,
        },
        1000 + i
      );
    }

    const keys = Object.keys(map);
    assert.equal(keys.length, 102); // 100 terminal + 2 running
    assert.ok(map["call_active_1"], "running entry 1 must be preserved");
    assert.ok(map["call_active_2"], "running entry 2 must be preserved");
    // Oldest 5 terminal entries (1..5) must be evicted; newest 100 (6..105) retained.
    for (let i = 1; i <= 5; i++) {
      assert.equal(map[`call_term_${i}`], undefined, `call_term_${i} should be evicted`);
    }
    for (let i = 6; i <= 105; i++) {
      assert.ok(map[`call_term_${i}`], `call_term_${i} should be retained`);
    }
  });
});
