import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  buildAutoReviewSubmitPayload,
  DEFAULT_AUTO_REVIEW_CONFIG,
  isAutoReviewDraftDirty,
  isFollowSessionModelDraft,
  normalizeAutoReviewConfig,
} from "./autoReviewHelpers.ts";

describe("autoReviewHelpers validation and paired model payload rules", () => {
  it("normalizes missing or out-of-range backend config to safe defaults", () => {
    assert.deepEqual(normalizeAutoReviewConfig(null), DEFAULT_AUTO_REVIEW_CONFIG);
    assert.deepEqual(
      normalizeAutoReviewConfig({
        enabled: false,
        provider_id: "prov_only",
        model_id: "",
        timeout_sec: 99,
        min_confidence: 0.2,
        max_concurrency: 10,
      }),
      {
        enabled: false,
        provider_id: "",
        model_id: "",
        timeout_sec: 10,
        min_confidence: 0.85,
        max_concurrency: 3,
      }
    );
  });

  it("submits paired empty provider_id and model_id when following session main model", () => {
    assert.equal(isFollowSessionModelDraft({ provider_id: "" }), true);
    assert.equal(isFollowSessionModelDraft({ provider_id: "prov_1" }), false);

    // Even if draft held a stale model_id before switching back to follow session model,
    // submit payload strictly clears both provider_id and model_id in pair.
    const res = buildAutoReviewSubmitPayload({
      enabled: true,
      provider_id: "",
      model_id: "stale-model-id",
      timeout_sec: 12,
      min_confidence: 0.9,
      max_concurrency: 2,
    });
    assert.equal(res.ok, true);
    if (res.ok) {
      assert.deepEqual(res.payload, {
        enabled: true,
        provider_id: "",
        model_id: "",
        timeout_sec: 12,
        min_confidence: 0.9,
        max_concurrency: 2,
      });
    }
  });

  it("requires non-empty model_id when an independent provider is selected", () => {
    const missingModel = buildAutoReviewSubmitPayload({
      enabled: true,
      provider_id: "prov_openai",
      model_id: "   ",
      timeout_sec: 10,
      min_confidence: 0.85,
      max_concurrency: 3,
    });
    assert.equal(missingModel.ok, false);
    if (!missingModel.ok) {
      assert.ok(missingModel.errors.model);
    }

    const pairedCustom = buildAutoReviewSubmitPayload({
      enabled: true,
      provider_id: "prov_openai",
      model_id: "gpt-4o-mini",
      timeout_sec: 8,
      min_confidence: 0.88,
      max_concurrency: 4,
    });
    assert.equal(pairedCustom.ok, true);
    if (pairedCustom.ok) {
      assert.equal(pairedCustom.payload.provider_id, "prov_openai");
      assert.equal(pairedCustom.payload.model_id, "gpt-4o-mini");
    }
  });

  it("validates timeout_sec (3..30), min_confidence (0.70..0.99), and max_concurrency (1..5)", () => {
    // Lower/upper boundary checks
    assert.equal(
      buildAutoReviewSubmitPayload({
        enabled: true,
        provider_id: "",
        model_id: "",
        timeout_sec: 3,
        min_confidence: 0.7,
        max_concurrency: 1,
      }).ok,
      true
    );
    assert.equal(
      buildAutoReviewSubmitPayload({
        enabled: true,
        provider_id: "",
        model_id: "",
        timeout_sec: 30,
        min_confidence: 0.99,
        max_concurrency: 5,
      }).ok,
      true
    );

    // Out-of-bounds checks
    const invalid = buildAutoReviewSubmitPayload({
      enabled: true,
      provider_id: "",
      model_id: "",
      timeout_sec: 2,
      min_confidence: 0.69,
      max_concurrency: 6,
    });
    assert.equal(invalid.ok, false);
    if (!invalid.ok) {
      assert.ok(invalid.errors.timeout_sec);
      assert.ok(invalid.errors.min_confidence);
      assert.ok(invalid.errors.max_concurrency);
    }

    // Non-integer timeout / concurrency rejected
    const nonInt = buildAutoReviewSubmitPayload({
      enabled: true,
      provider_id: "",
      model_id: "",
      timeout_sec: 10.5,
      min_confidence: 0.85,
      max_concurrency: 2.5,
    });
    assert.equal(nonInt.ok, false);
    if (!nonInt.ok) {
      assert.ok(nonInt.errors.timeout_sec);
      assert.ok(nonInt.errors.max_concurrency);
    }
  });

  it("detects dirty state accurately", () => {
    assert.equal(
      isAutoReviewDraftDirty(
        { ...DEFAULT_AUTO_REVIEW_CONFIG },
        DEFAULT_AUTO_REVIEW_CONFIG
      ),
      false
    );
    assert.equal(
      isAutoReviewDraftDirty(
        { ...DEFAULT_AUTO_REVIEW_CONFIG, timeout_sec: 15 },
        DEFAULT_AUTO_REVIEW_CONFIG
      ),
      true
    );
  });
});
