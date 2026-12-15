import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  detectModelSupportsVision,
  resolveEffectiveVisionStatus,
  serializeVisionOverrideForProviderPayload,
  visionModeToOverride,
  visionOverrideToMode,
} from "./visionConfig.ts";

describe("settings visionConfig — tri-state override serialization & detection", () => {
  it("maps tri-state override values to and from UI modes cleanly", () => {
    assert.equal(visionOverrideToMode(null), "auto");
    assert.equal(visionOverrideToMode(undefined), "auto");
    assert.equal(visionOverrideToMode(true), "force_on");
    assert.equal(visionOverrideToMode(false), "force_off");

    assert.equal(visionModeToOverride("auto"), null);
    assert.equal(visionModeToOverride("force_on"), true);
    assert.equal(visionModeToOverride("force_off"), false);
  });

  it("serializes tri-state vision toggle cleanly for create/update payloads", () => {
    // Auto mode removes extra_config.supports_vision and sends explicit null override
    const autoSerialized = serializeVisionOverrideForProviderPayload("auto", {
      max_tokens: 4096,
      supports_vision: true,
    });
    assert.equal(autoSerialized.supports_vision_override, null);
    assert.equal("supports_vision" in autoSerialized.extra_config, false);
    assert.equal(autoSerialized.extra_config.max_tokens, 4096);

    // Force ON sets both fields to true
    const onSerialized = serializeVisionOverrideForProviderPayload("force_on", {
      num_ctx: 32768,
    });
    assert.equal(onSerialized.supports_vision_override, true);
    assert.equal(onSerialized.extra_config.supports_vision, true);
    assert.equal(onSerialized.extra_config.num_ctx, 32768);

    // Force OFF sets both fields to false
    const offSerialized = serializeVisionOverrideForProviderPayload(
      "force_off",
      {}
    );
    assert.equal(offSerialized.supports_vision_override, false);
    assert.equal(offSerialized.extra_config.supports_vision, false);
  });

  it("detects built-in provider/model vision capabilities consistently with backend rules", () => {
    assert.equal(detectModelSupportsVision("openai", "gpt-4o"), true);
    assert.equal(detectModelSupportsVision("openai", "gpt-5.4"), true);
    assert.equal(detectModelSupportsVision("openai", "gpt-3.5-turbo"), false);
    assert.equal(detectModelSupportsVision("claude", "claude-sonnet-4-6"), true);
    assert.equal(detectModelSupportsVision("gemini", "gemini-2.5-pro"), true);
    assert.equal(detectModelSupportsVision("deepseek", "deepseek-chat"), false);
    assert.equal(
      detectModelSupportsVision("deepseek", "deepseek-reasoner"),
      false
    );
    assert.equal(detectModelSupportsVision("ollama_pro", "qwen2.5vl:7b"), true);
    assert.equal(detectModelSupportsVision("ollama_pro", "llama3.3"), false);
    assert.equal(
      detectModelSupportsVision("opencode_go", "kimi-k2.5"),
      true
    );
    assert.equal(
      detectModelSupportsVision("opencode_go", "deepseek-v4.1-flash"),
      false
    );
  });

  it("resolves effective vision status honoring manual override and server detected value", () => {
    const autoMatch = resolveEffectiveVisionStatus({
      mode: "auto",
      providerType: "openai",
      modelId: "custom-vision-alias",
      serverDetected: true,
      matchesSavedModel: true,
    });
    assert.deepEqual(autoMatch, { detected: true, effective: true });

    const forceOff = resolveEffectiveVisionStatus({
      mode: "force_off",
      providerType: "openai",
      modelId: "gpt-4o",
    });
    assert.deepEqual(forceOff, { detected: true, effective: false });

    const forceOn = resolveEffectiveVisionStatus({
      mode: "force_on",
      providerType: "deepseek",
      modelId: "deepseek-chat",
    });
    assert.deepEqual(forceOn, { detected: false, effective: true });
  });
});
