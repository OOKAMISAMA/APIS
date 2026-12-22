import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { evaluateCrossOriginCredentialGuard } from "./providerOriginGuard.ts";

describe("SEC-06 cross-origin LLM provider credential guard", () => {
  it("blocks save when editing base_url to a different host without new api_key", () => {
    const res = evaluateCrossOriginCredentialGuard({
      isEditing: true,
      savedBaseUrl: "https://api.openai.com/v1",
      draftBaseUrl: "https://attacker.example/v1",
      savedApiKeySet: true,
      effectiveAuthType: "api_key",
      draftApiKey: "",
      clearApiKey: false,
    });
    assert.equal(res.isCrossOriginEdit, true);
    assert.equal(res.requiresNewApiKey, true);
    assert.equal(res.saveBlocked, true);
    assert.ok(res.blockReason);
  });

  it("blocks save on scheme or port change without new api_key", () => {
    for (const draftBaseUrl of [
      "http://api.openai.com/v1",
      "https://api.openai.com:8443/v1",
    ]) {
      const res = evaluateCrossOriginCredentialGuard({
        isEditing: true,
        savedBaseUrl: "https://api.openai.com/v1",
        draftBaseUrl,
        savedApiKeySet: true,
        effectiveAuthType: "api_key",
        draftApiKey: "",
        clearApiKey: false,
      });
      assert.equal(res.saveBlocked, true, `expected block for ${draftBaseUrl}`);
    }
  });

  it("allows save when only path or default port changes (same origin)", () => {
    const res = evaluateCrossOriginCredentialGuard({
      isEditing: true,
      savedBaseUrl: "https://api.openai.com/v1",
      draftBaseUrl: "https://api.openai.com:443/v2",
      savedApiKeySet: true,
      effectiveAuthType: "api_key",
      draftApiKey: "",
      clearApiKey: false,
    });
    assert.equal(res.isCrossOriginEdit, false);
    assert.equal(res.saveBlocked, false);
  });

  it("allows cross-origin save when a new api_key is provided", () => {
    const res = evaluateCrossOriginCredentialGuard({
      isEditing: true,
      savedBaseUrl: "https://api.openai.com/v1",
      draftBaseUrl: "https://new-gateway.example/v1",
      savedApiKeySet: true,
      effectiveAuthType: "api_key",
      draftApiKey: "sk-new-key",
      clearApiKey: false,
    });
    assert.equal(res.isCrossOriginEdit, true);
    assert.equal(res.saveBlocked, false);
  });

  it("allows cross-origin save when clearing key and switching to auth_type=none", () => {
    const res = evaluateCrossOriginCredentialGuard({
      isEditing: true,
      savedBaseUrl: "https://api.openai.com/v1",
      draftBaseUrl: "http://127.0.0.1:11434/v1",
      savedApiKeySet: true,
      effectiveAuthType: "none",
      draftApiKey: "",
      clearApiKey: true,
    });
    assert.equal(res.saveBlocked, false);
  });

  it("blocks cross-origin OAuth Codex edit until new pendingOAuthId is bound", () => {
    const blocked = evaluateCrossOriginCredentialGuard({
      isEditing: true,
      savedBaseUrl: "https://chatgpt.com/backend-api/codex",
      draftBaseUrl: "https://attacker.example/codex",
      savedOAuthConnected: true,
      effectiveAuthType: "oauth_codex",
      draftApiKey: "",
      clearApiKey: false,
      pendingOAuthId: "",
    });
    assert.equal(blocked.requiresNewOAuth, true);
    assert.equal(blocked.saveBlocked, true);

    const allowed = evaluateCrossOriginCredentialGuard({
      isEditing: true,
      savedBaseUrl: "https://chatgpt.com/backend-api/codex",
      draftBaseUrl: "https://custom-codex.example/codex",
      savedOAuthConnected: true,
      effectiveAuthType: "oauth_codex",
      draftApiKey: "",
      clearApiKey: false,
      pendingOAuthId: "pending_oauth_123",
    });
    assert.equal(allowed.saveBlocked, false);
  });
});
