import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applyConnectedExternalApprovals,
  applyExternalApprovalChangedEvent,
  applyExternalApprovalHttpSync,
  createInitialExternalApprovalState,
  resetExternalApprovalStateOnDisconnect,
} from "./sseExternalApproval.ts";

describe("sseExternalApproval state reconciliation & logout guard", () => {
  it("hydrates from connected frame and updates monotonically on external_approval.changed", () => {
    let state = createInitialExternalApprovalState();

    state = applyConnectedExternalApprovals(state, {
      external_pending_approvals_count: 2,
      server_time: "2026-12-23T10:00:00Z",
    });
    assert.equal(state.externalPendingApprovalsCount, 2);

    state = applyExternalApprovalChangedEvent(state, {
      pending_count: 4,
      exec_id: "ext_100",
      server_time: "2026-12-23T10:00:05Z",
    });
    assert.equal(state.externalPendingApprovalsCount, 4);
    assert.equal(state.externalApprovalEventSeq, 1);
    assert.equal(state.lastExternalApprovalExecId, "ext_100");

    // Stale out-of-order SSE frame with older server_time must be ignored.
    const unchanged = applyExternalApprovalChangedEvent(state, {
      pending_count: 1,
      exec_id: "ext_099",
      server_time: "2026-12-23T10:00:02Z",
    });
    assert.equal(unchanged.externalPendingApprovalsCount, 4);
    assert.equal(unchanged.externalApprovalEventSeq, 1);

    // Negative counts are clamped to 0.
    state = applyExternalApprovalChangedEvent(state, {
      pending_count: -5,
      exec_id: "ext_101",
      server_time: "2026-12-23T10:00:10Z",
    });
    assert.equal(state.externalPendingApprovalsCount, 0);
  });

  it("rejects in-flight HTTP calibration if a newer SSE event arrived during flight", () => {
    let state = createInitialExternalApprovalState();
    const capturedEpoch = state.externalApprovalSyncEpoch;
    const capturedSeq = state.externalApprovalEventSeq;

    // Newer SSE event arrives while HTTP request is still in flight.
    state = applyExternalApprovalChangedEvent(state, {
      pending_count: 3,
      exec_id: "ext_live",
      server_time: "2026-12-23T10:01:00Z",
    });

    // Stale HTTP response returns with older count=1.
    const afterHttp = applyExternalApprovalHttpSync(
      state,
      capturedEpoch,
      capturedSeq,
      {
        pending_count: 1,
        server_time: "2026-12-23T10:00:59Z",
      }
    );
    assert.equal(afterHttp.externalPendingApprovalsCount, 3);
  });

  it("resets count/execId and bumps epoch on disconnect so pre-logout HTTP requests cannot write back", () => {
    let state = createInitialExternalApprovalState();
    state = applyExternalApprovalChangedEvent(state, {
      pending_count: 5,
      exec_id: "ext_pre_logout",
      server_time: "2026-12-23T10:05:00Z",
    });

    const capturedEpoch = state.externalApprovalSyncEpoch;
    const capturedSeq = state.externalApprovalEventSeq;

    // Logout / disconnect happens while an HTTP sync is still in flight.
    state = resetExternalApprovalStateOnDisconnect(state);
    assert.equal(state.externalPendingApprovalsCount, 0);
    assert.equal(state.lastExternalApprovalExecId, null);
    assert.equal(state.externalApprovalSyncEpoch, capturedEpoch + 1);

    // Pre-logout HTTP response must NOT overwrite the zeroed state.
    const afterStaleHttp = applyExternalApprovalHttpSync(
      state,
      capturedEpoch,
      capturedSeq,
      {
        pending_count: 5,
        server_time: "2026-12-23T10:05:01Z",
      }
    );
    assert.equal(afterStaleHttp.externalPendingApprovalsCount, 0);
    assert.equal(afterStaleHttp.lastExternalApprovalExecId, null);
  });
});
