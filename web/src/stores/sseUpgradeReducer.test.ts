import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  mergeNodeUpgradeEvent,
  mergeNodeVersionMeta,
  type RealtimeNodeUpgradeState,
} from "./sseUpgradeReducer.ts";

describe("sseUpgradeReducer - node_upgrade_updated & node_status merging", () => {
  it("merges node_upgrade_updated transitions and preserves monotonic downloading progress", () => {
    let map: Record<string, RealtimeNodeUpgradeState> = {};

    map = mergeNodeUpgradeEvent(
      map,
      {
        upgrade_id: "upg_1",
        batch_id: "bat_1",
        node_id: "node_a",
        from_version: "1.1.0",
        target_version: "1.2.0",
        status: "downloading",
        progress_pct: 55,
      },
      "2026-12-16T10:00:01Z"
    );
    assert.equal(map.node_a.status, "downloading");
    assert.equal(map.node_a.progressPct, 55);
    assert.equal(map.node_a.batchId, "bat_1");

    // Out-of-order lower progress tick in downloading must not regress progressPct.
    map = mergeNodeUpgradeEvent(
      map,
      {
        upgrade_id: "upg_1",
        node_id: "node_a",
        status: "downloading",
        progress_pct: 30,
      },
      "2026-12-16T10:00:02Z"
    );
    assert.equal(map.node_a.progressPct, 55);

    // Terminal event converges cleanly.
    map = mergeNodeUpgradeEvent(
      map,
      {
        upgrade_id: "upg_1",
        node_id: "node_a",
        status: "succeeded",
        progress_pct: 100,
      },
      "2026-12-16T10:00:10Z"
    );
    assert.equal(map.node_a.status, "succeeded");
    assert.equal(map.node_a.progressPct, 100);
    assert.equal(map.node_a.fromVersion, "1.1.0");
    assert.equal(map.node_a.targetVersion, "1.2.0");
  });

  it("ignores delayed terminal events from a superseded older upgrade_id while a newer task is active", () => {
    let map: Record<string, RealtimeNodeUpgradeState> = {};
    map = mergeNodeUpgradeEvent(map, {
      upgrade_id: "upg_new",
      node_id: "node_a",
      from_version: "1.1.0",
      target_version: "1.2.0",
      status: "downloading",
      progress_pct: 40,
    });

    map = mergeNodeUpgradeEvent(map, {
      upgrade_id: "upg_old",
      node_id: "node_a",
      status: "failed",
      error_code: "dispatch_timeout",
    });

    assert.equal(map.node_a.upgradeId, "upg_new");
    assert.equal(map.node_a.status, "downloading");
    assert.equal(map.node_a.progressPct, 40);
  });

  it("merges node_status version metadata without clobbering untouched fields", () => {
    const initial = {
      agentVersion: "1.1.0",
      agentCommit: "old111",
      osName: "linux",
      arch: "amd64",
      capabilities: ["self_update_v1"],
      selfUpdate: { supported: true, verify_release_sig: "strict" },
    };

    const updated = mergeNodeVersionMeta(initial, {
      agent_version: "1.2.0",
      agent_commit: "new222",
      self_update: { supported: true, verify_release_sig: "server_only" },
    });

    assert.equal(updated.agentVersion, "1.2.0");
    assert.equal(updated.agentCommit, "new222");
    assert.equal(updated.osName, "linux");
    assert.equal(updated.arch, "amd64");
    assert.deepEqual(updated.capabilities, ["self_update_v1"]);
    assert.equal(updated.selfUpdate?.verify_release_sig, "server_only");
  });
});
