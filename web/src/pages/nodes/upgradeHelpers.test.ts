import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  buildBatchWavePlan,
  formatStageHistoryDetail,
  formatStageHistoryLabel,
  formatUpgradeDuration,
  formatUpgradeErrorDiagnosis,
  getUpgradeStageMeta,
  isUpgradeStatusActive,
  isUpgradeStatusCancelable,
  isUpgradeStatusTerminal,
  type BatchPlanNodeInput,
} from "./upgradeHelpers.ts";

const SIGNED_RELEASES = {
  ready: true,
  target_version: "1.2.0",
  signed: true,
  assets: [
    { os: "linux", arch: "amd64", version: "1.2.0", signed: true },
    { os: "linux", arch: "arm64", version: "1.2.0", signed: true },
  ],
};

const UNSIGNED_RELEASES = {
  ready: true,
  target_version: "1.2.0",
  signed: false,
  assets: [{ os: "linux", arch: "amd64", version: "1.2.0", signed: false }],
};

function makeNode(overrides: Partial<BatchPlanNodeInput> = {}): BatchPlanNodeInput {
  return {
    id: "node_1",
    name: "web-01",
    status: "online",
    connect_mode: "direct",
    agent_version: "1.1.0",
    os_name: "linux",
    arch: "amd64",
    capabilities: ["self_update_v1"],
    self_update: {
      supported: true,
      runtime_mode: "systemd",
      verify_release_sig: "strict",
      allow_downgrade: false,
    },
    ...overrides,
  };
}

describe("upgradeHelpers - Wave 1 / Wave 2 grouping and filtering", () => {
  it("groups direct/leaf nodes into Wave 1 and Relay nodes into Wave 2 with impacted downstream list", () => {
    const relay = makeNode({
      id: "relay_1",
      name: "relay-sh",
      relay_listen_addr: "10.0.0.1:9443",
      downstream_count: 2,
    });
    const leaf1 = makeNode({
      id: "leaf_1",
      name: "db-01",
      connect_mode: "relay",
      via_relay_node_id: "relay_1",
    });
    const leaf2Unselected = makeNode({
      id: "leaf_2",
      name: "db-02",
      connect_mode: "relay",
      via_relay_node_id: "relay_1",
    });
    const direct = makeNode({ id: "direct_1", name: "app-01" });
    const offline = makeNode({ id: "off_1", name: "off-01", status: "offline" });
    const legacy = makeNode({ id: "leg_1", name: "legacy-01", capabilities: [] });

    const allNodes = [relay, leaf1, leaf2Unselected, direct, offline, legacy];
    const plan = buildBatchWavePlan(
      [relay, leaf1, direct, offline, legacy, leaf1],
      allNodes,
      SIGNED_RELEASES,
      "1.2.0"
    );

    assert.equal(plan.eligible.length, 3);
    assert.deepEqual(
      plan.wave1.map((n) => n.id),
      ["leaf_1", "direct_1"]
    );
    assert.deepEqual(
      plan.wave2.map((n) => n.id),
      ["relay_1"]
    );
    assert.equal(plan.requiresRelayConfirm, true);
    assert.equal(plan.impactedDownstream.length, 2);
    assert.deepEqual(
      plan.impactedDownstream.map((c) => c.childId).sort(),
      ["leaf_1", "leaf_2"]
    );
    assert.equal(plan.skipped.length, 2);
    assert.deepEqual(
      plan.skipped.map((s) => s.code),
      ["node_offline", "legacy_manual_only"]
    );
  });

  it("blocks strict nodes on unsigned releases while permitting server_only nodes", () => {
    const strictNode = makeNode({
      id: "n_strict",
      name: "strict-1",
      self_update: { supported: true, verify_release_sig: "strict" },
    });
    const serverOnlyNode = makeNode({
      id: "n_so",
      name: "server-only-1",
      self_update: { supported: true, verify_release_sig: "server_only" },
    });

    const plan = buildBatchWavePlan(
      [strictNode, serverOnlyNode],
      [strictNode, serverOnlyNode],
      UNSIGNED_RELEASES,
      "1.2.0"
    );
    assert.equal(plan.hasUnsignedRelease, true);
    assert.deepEqual(
      plan.wave1.map((n) => n.id),
      ["n_so"]
    );
    assert.equal(plan.skipped.length, 1);
    assert.equal(plan.skipped[0].code, "unsigned_release_for_strict_node");
  });

  it("flags dev overwrite and downgrade requirements cleanly", () => {
    const devNode = makeNode({ id: "n_dev", name: "dev-1", agent_version: "dev" });
    const aheadDisallowed = makeNode({
      id: "n_ahead_no",
      name: "ahead-no",
      agent_version: "1.3.0",
      self_update: { supported: true, allow_downgrade: false },
    });
    const aheadAllowed = makeNode({
      id: "n_ahead_yes",
      name: "ahead-yes",
      agent_version: "1.3.0",
      self_update: { supported: true, allow_downgrade: true },
    });

    const plan = buildBatchWavePlan(
      [devNode, aheadDisallowed, aheadAllowed],
      [devNode, aheadDisallowed, aheadAllowed],
      SIGNED_RELEASES,
      "1.2.0"
    );
    assert.equal(plan.needsDevOverwrite, true);
    assert.equal(plan.needsDowngradeConfirm, true);
    assert.deepEqual(
      plan.eligible.map((n) => n.id),
      ["n_dev", "n_ahead_yes"]
    );
    assert.equal(plan.skipped.length, 1);
    assert.equal(plan.skipped[0].code, "downgrade_forbidden");
  });
});

describe("upgradeHelpers - stage formatting, cancelability, and audit helpers", () => {
  it("classifies active/terminal/cancelable statuses accurately", () => {
    assert.equal(isUpgradeStatusActive("downloading"), true);
    assert.equal(isUpgradeStatusActive("canceling"), true);
    assert.equal(isUpgradeStatusActive("succeeded"), false);
    assert.equal(isUpgradeStatusTerminal("rolled_back"), true);
    assert.equal(isUpgradeStatusTerminal("restarting"), false);

    assert.equal(isUpgradeStatusCancelable("pending"), true);
    assert.equal(isUpgradeStatusCancelable("verifying"), true);
    assert.equal(isUpgradeStatusCancelable("applying"), false);
    assert.equal(isUpgradeStatusCancelable("restarting"), false);
    assert.equal(isUpgradeStatusCancelable("canceling"), false);
  });

  it("formats stage badge metadata and cancel tooltips", () => {
    const dl = getUpgradeStageMeta("downloading", 62);
    assert.equal(dl.label, "下载中 62%");
    assert.equal(dl.tone, "blue");
    assert.equal(dl.showProgressBar, true);
    assert.equal(dl.cancelable, true);

    const applying = getUpgradeStageMeta("applying", 100);
    assert.equal(applying.label, "切换中");
    assert.equal(applying.cancelable, false);
    assert.ok(applying.cancelDisabledReason);

    const canceling = getUpgradeStageMeta("canceling");
    assert.equal(canceling.label, "正在取消...");
    assert.equal(canceling.tone, "amber");
    assert.equal(canceling.cancelable, false);
  });

  it("formats error diagnostics, .bak rollback flag, stage history, and duration", () => {
    const toDiag = formatUpgradeErrorDiagnosis("verify_timeout", "timed out");
    assert.equal(toDiag.showBakRollback, true);
    assert.match(toDiag.title, /210 秒/);

    assert.match(formatStageHistoryLabel("canceling"), /取消/);
    assert.match(
      formatStageHistoryDetail("cancel_missed_already_applied"),
      /收敛为成功/
    );

    assert.equal(
      formatUpgradeDuration(
        "2026-12-16T10:00:00.000Z",
        "2026-12-16T10:01:15.000Z"
      ),
      "1m 15s"
    );
    assert.equal(
      formatUpgradeDuration(
        "2026-12-16T10:00:00.000Z",
        "2026-12-16T10:00:08.500Z"
      ),
      "8.5 s"
    );
  });
});
