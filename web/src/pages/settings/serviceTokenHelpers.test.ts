import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  appendCIDRPreset,
  applyL2PolicyChange,
  applyMaxRiskLevelChange,
  buildDSHMCPConfig,
  buildDSHMCPConfigJSON,
  createInitialServiceTokenDraft,
  DEFAULT_SERVICE_TOKEN_CAPABILITIES,
  getServiceTokenTTLBounds,
  parseAndValidateCIDRInput,
  resolveMCPEndpointURL,
  SERVICE_TOKEN_CAPABILITY_OPTIONS,
  validateCreateServiceTokenForm,
} from "./serviceTokenHelpers.ts";

describe("serviceTokenHelpers policy & TTL guardrails", () => {
  it("enforces dynamic TTL caps and defaults when toggling L1/L2 and apis_oob/client_delegated", () => {
    let draft = createInitialServiceTokenDraft();
    assert.equal(draft.maxRiskLevel, "L1");
    assert.equal(draft.l2ApprovalPolicy, "apis_oob");
    assert.equal(draft.expiresInDays, 30);

    // L1 cannot switch to client_delegated.
    draft = applyL2PolicyChange(draft, "client_delegated");
    assert.equal(draft.l2ApprovalPolicy, "apis_oob");
    assert.deepEqual(
      getServiceTokenTTLBounds(draft.maxRiskLevel, draft.l2ApprovalPolicy),
      { minDays: 1, defaultDays: 30, maxDays: 365 }
    );

    // Upgrade to L2 then select client_delegated -> max 30, default 7.
    draft = applyMaxRiskLevelChange(draft, "L2");
    draft = applyL2PolicyChange(draft, "client_delegated");
    assert.equal(draft.l2ApprovalPolicy, "client_delegated");
    assert.equal(draft.expiresInDays, 7);
    assert.deepEqual(
      getServiceTokenTTLBounds(draft.maxRiskLevel, draft.l2ApprovalPolicy),
      { minDays: 1, defaultDays: 7, maxDays: 30 }
    );

    // Switch back to apis_oob -> restores max 365, default 30.
    draft = applyL2PolicyChange(draft, "apis_oob");
    assert.equal(draft.l2ApprovalPolicy, "apis_oob");
    assert.equal(draft.expiresInDays, 30);
    assert.deepEqual(
      getServiceTokenTTLBounds(draft.maxRiskLevel, draft.l2ApprovalPolicy),
      { minDays: 1, defaultDays: 30, maxDays: 365 }
    );

    // Switching L2+client_delegated back down to L1 resets policy and TTL.
    draft = applyL2PolicyChange(draft, "client_delegated");
    assert.equal(draft.expiresInDays, 7);
    draft = applyMaxRiskLevelChange(draft, "L1");
    assert.equal(draft.maxRiskLevel, "L1");
    assert.equal(draft.l2ApprovalPolicy, "apis_oob");
    assert.equal(draft.expiresInDays, 30);
  });

  it("validates form fields, actor_label regex, node scope, capabilities, TTL, and CIDRs", () => {
    const base = {
      ...createInitialServiceTokenDraft(),
      name: "DSH Prod Readonly",
      actorLabel: "dsh-wsl2:dev/01",
      nodeScopeIds: ["node_1", "node_2"],
    };

    const okRes = validateCreateServiceTokenForm(base);
    assert.equal(okRes.ok, true);
    if (okRes.ok) {
      assert.equal(okRes.payload.name, "DSH Prod Readonly");
      assert.equal(okRes.payload.actor_label, "dsh-wsl2:dev/01");
      assert.deepEqual(okRes.payload.node_scope_ids, ["node_1", "node_2"]);
      assert.equal(okRes.payload.max_risk_level, "L1");
      assert.equal(okRes.payload.l2_approval_policy, "apis_oob");
      assert.equal(okRes.payload.allowed_cidrs, undefined);
    }

    // Invalid actor_label with spaces
    const badActor = validateCreateServiceTokenForm({
      ...base,
      actorLabel: "bad actor with spaces",
    });
    assert.equal(badActor.ok, false);

    // Empty node scope
    const emptyScope = validateCreateServiceTokenForm({
      ...base,
      nodeScopeIds: [],
    });
    assert.equal(emptyScope.ok, false);

    // client_delegated TTL > 30 must be rejected
    const badDelegatedTTL = validateCreateServiceTokenForm({
      ...base,
      maxRiskLevel: "L2",
      l2ApprovalPolicy: "client_delegated",
      expiresInDays: 31,
    });
    assert.equal(badDelegatedTTL.ok, false);

    // Valid client_delegated with CIDRs
    const okDelegated = validateCreateServiceTokenForm({
      ...base,
      maxRiskLevel: "L2",
      l2ApprovalPolicy: "client_delegated",
      expiresInDays: 14,
      allowedCidrsText: "127.0.0.1/32, 100.64.0.0/10, ::1/128",
    });
    assert.equal(okDelegated.ok, true);
    if (okDelegated.ok) {
      assert.deepEqual(okDelegated.payload.allowed_cidrs, [
        "127.0.0.1/32",
        "100.64.0.0/10",
        "::1/128",
      ]);
    }
  });

  it("parses, validates, and appends CIDR presets cleanly", () => {
    const valid = parseAndValidateCIDRInput("127.0.0.1/32; 10.0.0.0/8\n127.0.0.1/32");
    assert.deepEqual(valid, {
      ok: true,
      cidrs: ["127.0.0.1/32", "10.0.0.0/8"],
    });

    const invalid = parseAndValidateCIDRInput("127.0.0.1/33");
    assert.equal(invalid.ok, false);

    const invalidNoMask = parseAndValidateCIDRInput("192.168.1.1");
    assert.equal(invalidNoMask.ok, false);

    let text = appendCIDRPreset("", "127.0.0.1/32");
    assert.equal(text, "127.0.0.1/32");
    text = appendCIDRPreset(text, "100.64.0.0/10");
    assert.equal(text, "127.0.0.1/32, 100.64.0.0/10");
    // Deduplicates existing preset
    text = appendCIDRPreset(text, "127.0.0.1/32");
    assert.equal(text, "127.0.0.1/32, 100.64.0.0/10");
  });

  it("exposes skills:read unchecked by default, allows opt-in, and strictly blocks skills:write", () => {
    const skillsOpt = SERVICE_TOKEN_CAPABILITY_OPTIONS.find(
      (opt) => opt.value === "skills:read"
    );
    assert.ok(skillsOpt, "skills:read must be exposed in capability options");
    assert.equal(skillsOpt?.defaultChecked, false);
    assert.ok((skillsOpt?.description ?? "").includes("只读"));

    // Must never expose skills:write
    assert.equal(
      SERVICE_TOKEN_CAPABILITY_OPTIONS.some(
        (opt) => (opt.value as string) === "skills:write"
      ),
      false
    );

    // Default capabilities exclude skills:read
    assert.deepEqual(DEFAULT_SERVICE_TOKEN_CAPABILITIES, [
      "nodes:read",
      "exec:propose",
    ]);
    const initial = createInitialServiceTokenDraft();
    assert.equal(initial.capabilities.includes("skills:read"), false);

    // Explicitly checking skills:read passes validation; forged skills:write is stripped
    const res = validateCreateServiceTokenForm({
      ...initial,
      name: "DSH Skills Reader",
      actorLabel: "dsh-skills-ro",
      nodeScopeIds: ["node_1"],
      capabilities: [
        "nodes:read",
        "skills:read",
        "skills:write" as unknown as "skills:read",
      ],
    });
    assert.equal(res.ok, true);
    if (res.ok) {
      assert.deepEqual(res.payload.capabilities, ["nodes:read", "skills:read"]);
    }
  });

  it("exposes triage:delegate unchecked by default with concurrency note and allows opt-in", () => {
    const triageOpt = SERVICE_TOKEN_CAPABILITY_OPTIONS.find(
      (opt) => opt.value === "triage:delegate"
    );
    assert.ok(triageOpt, "triage:delegate must be exposed in capability options");
    assert.equal(triageOpt?.defaultChecked, false);
    assert.ok((triageOpt?.description ?? "").includes("L1 只读"));
    assert.ok((triageOpt?.description ?? "").includes("并发上限 2"));

    // Default capabilities exclude triage:delegate
    const initial = createInitialServiceTokenDraft();
    assert.equal(initial.capabilities.includes("triage:delegate"), false);

    // Explicitly opting into triage:delegate passes validation
    const res = validateCreateServiceTokenForm({
      ...initial,
      name: "DSH Autonomous Triage",
      actorLabel: "dsh-triage-agent",
      nodeScopeIds: ["node_1", "node_2"],
      capabilities: ["nodes:read", "triage:delegate"],
    });
    assert.equal(res.ok, true);
    if (res.ok) {
      assert.deepEqual(res.payload.capabilities, [
        "nodes:read",
        "triage:delegate",
      ]);
    }
  });

  it("exposes cron:read unchecked by default, allows opt-in, and strictly blocks cron:write", () => {
    const cronOpt = SERVICE_TOKEN_CAPABILITY_OPTIONS.find(
      (opt) => opt.value === "cron:read"
    );
    assert.ok(cronOpt, "cron:read must be exposed in capability options");
    assert.equal(cronOpt?.defaultChecked, false);
    assert.ok((cronOpt?.description ?? "").includes("定时巡检"));

    const initial = createInitialServiceTokenDraft();
    assert.equal(initial.capabilities.includes("cron:read"), false);

    const res = validateCreateServiceTokenForm({
      ...initial,
      name: "DSH Cron Inspector",
      actorLabel: "dsh-cron-ro",
      nodeScopeIds: ["node_1"],
      capabilities: [
        "nodes:read",
        "cron:read",
        "cron:write" as unknown as "cron:read",
      ],
    });
    assert.equal(res.ok, true);
    if (res.ok) {
      assert.deepEqual(res.payload.capabilities, ["nodes:read", "cron:read"]);
    }
  });
});

describe("serviceTokenHelpers DSH MCP JSON config generation", () => {
  it("resolves relative mcp_endpoint against window origin and preserves absolute URLs", () => {
    assert.equal(
      resolveMCPEndpointURL("/api/v1/mcp", "https://ops.example.com/"),
      "https://ops.example.com/api/v1/mcp"
    );
    assert.equal(
      resolveMCPEndpointURL("https://apis.internal:8443/api/v1/mcp", "http://localhost:5173"),
      "https://apis.internal:8443/api/v1/mcp"
    );
    assert.equal(resolveMCPEndpointURL("/api/v1/mcp", ""), "/api/v1/mcp");
  });

  it("generates valid DSH Streamable HTTP MCP JSON with Bearer raw_token", () => {
    const rawToken = "apis_st_abcdefghijklmnopqrstuvwxyz0123456789ABCDE";
    const obj = buildDSHMCPConfig("/api/v1/mcp", rawToken, "https://ops.example.com");
    assert.deepEqual(obj, {
      mcpServers: {
        apis: {
          type: "http",
          url: "https://ops.example.com/api/v1/mcp",
          headers: {
            Authorization: `Bearer ${rawToken}`,
          },
        },
      },
    });

    const jsonText = buildDSHMCPConfigJSON(
      "https://public.apis.local/api/v1/mcp",
      rawToken,
      "http://localhost:5173"
    );
    const parsed = JSON.parse(jsonText);
    assert.equal(
      parsed.mcpServers.apis.url,
      "https://public.apis.local/api/v1/mcp"
    );
    assert.equal(
      parsed.mcpServers.apis.headers.Authorization,
      `Bearer ${rawToken}`
    );
  });
});
