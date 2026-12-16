import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  formatReleaseSyncError,
  resolveDefaultSyncTargetLabel,
  validateSyncReleaseTag,
} from "./releaseSyncHelpers.ts";

describe("releaseSyncHelpers", () => {
  it("validates safe release tags and rejects traversal/query/whitespace inputs", () => {
    assert.deepEqual(validateSyncReleaseTag(""), {
      valid: true,
      normalized: "",
    });
    assert.deepEqual(validateSyncReleaseTag("   "), {
      valid: true,
      normalized: "",
    });
    assert.deepEqual(validateSyncReleaseTag("v1.4.0"), {
      valid: true,
      normalized: "v1.4.0",
    });
    assert.deepEqual(validateSyncReleaseTag("v1.4.0-rc.1"), {
      valid: true,
      normalized: "v1.4.0-rc.1",
    });

    for (const bad of [
      "../v1.4.0",
      "v1.4.0/../../etc",
      "v1.4.0?token=1",
      "v1.4.0#frag",
      "v1.4.0 beta",
      ".hidden",
    ]) {
      const res = validateSyncReleaseTag(bad);
      assert.equal(res.valid, false, `expected ${bad} to be rejected`);
      assert.ok(res.error);
    }
  });

  it("resolves default sync target label for formal vs dev server versions", () => {
    assert.equal(resolveDefaultSyncTargetLabel("1.4.0"), "v1.4.0");
    assert.equal(resolveDefaultSyncTargetLabel("v1.4.0-rc.2"), "v1.4.0-rc.2");
    assert.match(resolveDefaultSyncTargetLabel("dev"), /Latest/);
    assert.match(resolveDefaultSyncTargetLabel(""), /Latest/);
  });

  it("formats structured sync API errors cleanly", () => {
    assert.match(
      formatReleaseSyncError({
        status: 429,
        code: "github_rate_limited",
        message: "",
      }),
      /APIS_GITHUB_TOKEN/
    );

    assert.match(
      formatReleaseSyncError({
        status: 409,
        code: "release_sync_in_progress",
        message: "",
      }),
      /正在执行/
    );

    assert.equal(
      formatReleaseSyncError({
        status: 502,
        code: "release_signature_invalid",
        message: "Ed25519 验签失败",
      }),
      "Ed25519 验签失败"
    );

    assert.match(
      formatReleaseSyncError({
        status: 403,
        code: "online_release_sync_disabled",
        message: "",
      }),
      /APIS_DISABLE_ONLINE_RELEASE_SYNC/
    );
  });
});
