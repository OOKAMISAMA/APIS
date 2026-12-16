import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  classifyNodeVersion,
  compareVersions,
  formatBytes,
  formatVersionDisplay,
  normalizeVersion,
  parseSemVer,
  type ComparableReleaseCatalog,
} from "./versionCompare.ts";

describe("versionCompare SemVer parsing & precedence", () => {
  it("normalizes optional leading v and parses strict SemVer 2.0.0", () => {
    assert.equal(normalizeVersion("v1.2.0"), "1.2.0");
    assert.equal(normalizeVersion("V2.0.1-rc.1"), "2.0.1-rc.1");
    assert.equal(normalizeVersion("dev"), "dev");
    assert.equal(formatVersionDisplay("1.2.0"), "v1.2.0");
    assert.equal(formatVersionDisplay("dev"), "dev");
    assert.equal(formatVersionDisplay(""), "未上报");

    assert.ok(parseSemVer("1.2.0"));
    assert.ok(parseSemVer("v1.2.0-rc.1+build.1"));
    assert.equal(parseSemVer("dev"), null);
    assert.equal(parseSemVer("01.2.3"), null);
    assert.equal(parseSemVer("1.2"), null);
    assert.equal(parseSemVer("1.2.3-01"), null);
  });

  it("orders prereleases and stable releases accurately", () => {
    assert.equal(compareVersions("1.0.0-alpha", "1.0.0-alpha.1"), -1);
    assert.equal(compareVersions("1.0.0-beta.2", "1.0.0-beta.11"), -1);
    assert.equal(compareVersions("1.0.0-rc.1", "1.0.0"), -1);
    assert.equal(compareVersions("v1.2.0+a", "1.2.0+b"), 0);
    assert.equal(compareVersions("1.3.0", "1.2.0"), 1);
    assert.equal(compareVersions("dev", "1.2.0"), null);
  });

  it("formats byte sizes cleanly", () => {
    assert.equal(formatBytes(512), "512 B");
    assert.equal(formatBytes(2048), "2.0 KiB");
    assert.equal(formatBytes(12 * 1024 * 1024), "12.00 MiB");
  });
});

describe("classifyNodeVersion status matrix", () => {
  const signedCatalog: ComparableReleaseCatalog = {
    ready: true,
    target_version: "1.2.0",
    signed: true,
    assets: [
      { os: "linux", arch: "amd64", version: "1.2.0", signed: true },
    ],
  };

  const unsignedCatalog: ComparableReleaseCatalog = {
    ready: true,
    target_version: "1.2.0",
    signed: false,
    assets: [
      { os: "linux", arch: "amd64", version: "1.2.0", signed: false },
    ],
  };

  it("identifies up_to_date, ahead, and dev_or_unknown", () => {
    assert.equal(
      classifyNodeVersion(
        { agent_version: "1.2.0", os_name: "linux", arch: "amd64" },
        signedCatalog,
        "1.2.0"
      ).status,
      "up_to_date"
    );
    assert.equal(
      classifyNodeVersion(
        { agent_version: "1.3.0", os_name: "linux", arch: "amd64" },
        signedCatalog,
        "1.2.0"
      ).status,
      "ahead"
    );
    assert.equal(
      classifyNodeVersion(
        { agent_version: "dev", os_name: "linux", arch: "amd64" },
        signedCatalog,
        "1.2.0"
      ).status,
      "dev_or_unknown"
    );
  });

  it("distinguishes upgradable, unsigned_blocked, legacy_manual, self_update_disabled, and asset_missing", () => {
    assert.equal(
      classifyNodeVersion(
        {
          agent_version: "1.1.0",
          os_name: "linux",
          arch: "amd64",
          capabilities: ["self_update_v1"],
          self_update: { supported: true, verify_release_sig: "strict" },
        },
        signedCatalog,
        "1.2.0"
      ).status,
      "upgradable"
    );

    // Unsigned bundle blocks strict node, but allows server_only node!
    const strictBlocked = classifyNodeVersion(
      {
        agent_version: "1.1.0",
        os_name: "linux",
        arch: "amd64",
        capabilities: ["self_update_v1"],
        self_update: { supported: true, verify_release_sig: "strict" },
      },
      unsignedCatalog,
      "1.2.0"
    );
    assert.equal(strictBlocked.status, "unsigned_blocked");
    assert.equal(strictBlocked.tone, "amber");

    const serverOnlyAllowed = classifyNodeVersion(
      {
        agent_version: "1.1.0",
        os_name: "linux",
        arch: "amd64",
        capabilities: ["self_update_v1"],
        self_update: { supported: true, verify_release_sig: "server_only" },
      },
      unsignedCatalog,
      "1.2.0"
    );
    assert.equal(serverOnlyAllowed.status, "upgradable");

    // Missing self_update_v1 -> legacy_manual
    assert.equal(
      classifyNodeVersion(
        { agent_version: "1.0.0", os_name: "linux", arch: "amd64", capabilities: [] },
        signedCatalog,
        "1.2.0"
      ).status,
      "legacy_manual"
    );

    // Non-root ProtectSystem=full -> self_update_disabled
    const disabled = classifyNodeVersion(
      {
        agent_version: "1.1.0",
        os_name: "linux",
        arch: "amd64",
        capabilities: ["self_update_v1"],
        self_update: { supported: false, reason: "binary_dir_not_writable" },
      },
      signedCatalog,
      "1.2.0"
    );
    assert.equal(disabled.status, "self_update_disabled");
    assert.ok(disabled.detail.includes("ProtectSystem=full"));

    // arm64 not in signedCatalog -> asset_missing
    assert.equal(
      classifyNodeVersion(
        {
          agent_version: "1.1.0",
          os_name: "linux",
          arch: "arm64",
          capabilities: ["self_update_v1"],
          self_update: { supported: true, verify_release_sig: "strict" },
        },
        signedCatalog,
        "1.2.0"
      ).status,
      "asset_missing"
    );
  });
});
