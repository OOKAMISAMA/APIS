import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { renderToStaticMarkup } from "react-dom/server";
import { NAV_MODULES } from "../../layouts/navConfig.ts";
import { AuditPage } from "../audit/AuditPage.tsx";
import { UsagePage } from "./UsagePage.tsx";
import type { TokensUsageTabData } from "./TokensUsageTab.tsx";
import type { ToolsUsageTabData } from "./ToolsUsageTab.tsx";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const WEB_DIR = path.resolve(__dirname, "../../..");

describe("Usage Analytics navigation, routing & AuditPage decoupling", () => {
  it("registers /usage ('用量分析') in primary navigation adjacent to /audit ('审计日志')", () => {
    const auditIdx = NAV_MODULES.findIndex((m) => m.key === "audit");
    const usageIdx = NAV_MODULES.findIndex((m) => m.key === "usage");
    assert.notEqual(auditIdx, -1);
    assert.equal(usageIdx, auditIdx + 1);
    assert.equal(NAV_MODULES[usageIdx].path, "/usage");
    assert.equal(NAV_MODULES[usageIdx].label, "用量分析");
  });

  it("ensures zero heavy chart dependencies in package.json and zero usage API calls in AuditPage", () => {
    const pkg = JSON.parse(
      fs.readFileSync(path.join(WEB_DIR, "package.json"), "utf8")
    ) as { dependencies?: Record<string, string> };
    const deps = Object.keys(pkg.dependencies ?? {});
    for (const forbidden of ["echarts", "chart.js", "recharts", "apexcharts"]) {
      assert.equal(
        deps.includes(forbidden),
        false,
        `must not depend on heavy chart library ${forbidden}`
      );
    }

    const auditSrc = fs.readFileSync(
      path.join(WEB_DIR, "src/pages/audit/AuditPage.tsx"),
      "utf8"
    );
    assert.equal(auditSrc.includes("TokenUsageTab"), false);
    assert.equal(auditSrc.includes("/api/v1/usage"), false);
    assert.equal(auditSrc.includes("getTokenUsageSummary"), false);
    assert.equal(auditSrc.includes("listTokenUsageEvents"), false);
    assert.equal(
      fs.existsSync(path.join(WEB_DIR, "src/pages/audit/TokenUsageTab.tsx")),
      false,
      "retired TokenUsageTab.tsx should be removed"
    );
  });

  it("renders AuditPage without token_usage tab and redirects /audit?tab=token-usage & ?tab=token_usage", () => {
    const auditHtml = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/audit"]}>
        <Routes>
          <Route path="/audit" element={<AuditPage />} />
        </Routes>
      </MemoryRouter>
    );
    assert.ok(auditHtml.includes('data-testid="audit-page"'));
    assert.equal(auditHtml.includes('data-testid="audit-tab-token-usage"'), false);

    // Legacy /audit?tab=token-usage silently redirects (returns <Navigate replace />, so audit-page is not rendered)
    const redirectHtml1 = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/audit?tab=token-usage&range=30d"]}>
        <Routes>
          <Route path="/audit" element={<AuditPage />} />
          <Route
            path="/usage"
            element={<div data-testid="usage-redirect-target" />}
          />
        </Routes>
      </MemoryRouter>
    );
    assert.equal(redirectHtml1.includes('data-testid="audit-page"'), false);

    const redirectHtml2 = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/audit?tab=token_usage"]}>
        <Routes>
          <Route path="/audit" element={<AuditPage />} />
        </Routes>
      </MemoryRouter>
    );
    assert.equal(redirectHtml2.includes('data-testid="audit-page"'), false);
  });
});

describe("UsagePage dual-tab rendering, empty states, null handling & XSS safety", () => {
  it("renders Tab 1 (?tab=tokens) empty state and null cache_hit_ratio as '—' without NaN%", () => {
    const emptyTokens: TokensUsageTabData = {
      summary: {
        range: {
          from: "2026-12-23T00:00:00Z",
          to: "2026-12-29T23:59:59Z",
          granularity: "day",
          source: "daily_rollup",
        },
        totals: {
          requests: 0,
          total_calls: 0,
          exact_usage_requests: 0,
          partial_usage_requests: 0,
          unavailable_requests: 0,
          cache_hit_requests: 0,
          error_requests: 0,
          uncached_input_tokens: 0,
          cache_read_tokens: 0,
          cache_write_tokens: 0,
          total_input_tokens: 0,
          output_tokens: 0,
          reasoning_tokens: 0,
          total_tokens: 0,
          cache_hit_rate: 0,
          cache_hit_ratio: null,
          avg_latency_ms: 0,
        },
        series: [],
        by_purpose: [],
        by_provider_model: [],
        top_sessions: [],
        recorder_health: {
          dropped_events: 0,
          write_errors: 0,
          retention_days: 30,
        },
        server_time: "2026-12-29T00:00:00Z",
      },
      daily: {
        from: "2026-12-23",
        to: "2026-12-29",
        items: [],
        server_time: "2026-12-29T00:00:00Z",
      },
      attribution: {
        from: "2026-12-23",
        to: "2026-12-29",
        group_by: "attribution",
        items: [],
        server_time: "2026-12-29T00:00:00Z",
      },
      providerModels: {
        from: "2026-12-23",
        to: "2026-12-29",
        group_by: "provider_model",
        items: [],
        server_time: "2026-12-29T00:00:00Z",
      },
      topSessions: {
        from: "2026-12-23",
        to: "2026-12-29",
        limit: 20,
        items: [],
        server_time: "2026-12-29T00:00:00Z",
      },
    };

    const html = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/usage?tab=tokens"]}>
        <Routes>
          <Route
            path="/usage"
            element={<UsagePage initialTokensData={emptyTokens} />}
          />
        </Routes>
      </MemoryRouter>
    );

    assert.ok(html.includes('data-testid="usage-page"'));
    assert.ok(html.includes('data-testid="usage-tab-tokens-panel"'));
    assert.ok(html.includes('data-testid="token-daily-chart-empty"'));
    assert.ok(html.includes('data-testid="usage-attribution-empty"'));
    assert.ok(html.includes('data-testid="usage-provider-model-empty"'));
    assert.ok(html.includes('data-testid="usage-top-sessions-empty"'));
    assert.ok(html.includes("按实际事件去重统计，不受 Fork 共享历史放大"));
    assert.ok(html.includes("—"));
    assert.equal(html.includes("NaN"), false);
  });

  it("renders Tab 1 (?tab=tokens) populated metrics, SVG chart, deleted session badge, and escapes untrusted titles", () => {
    const populatedTokens: TokensUsageTabData = {
      summary: {
        range: {
          from: "2026-12-23T00:00:00Z",
          to: "2026-12-29T23:59:59Z",
          granularity: "day",
          source: "daily_rollup",
        },
        totals: {
          requests: 42,
          total_calls: 42,
          exact_usage_requests: 42,
          partial_usage_requests: 0,
          unavailable_requests: 0,
          cache_hit_requests: 30,
          error_requests: 1,
          uncached_input_tokens: 100_000,
          cache_read_tokens: 300_000,
          cache_write_tokens: 20_000,
          total_input_tokens: 420_000,
          output_tokens: 80_000,
          reasoning_tokens: 10_000,
          total_tokens: 500_000,
          cache_hit_rate: 0.7143,
          cache_hit_ratio: 0.7143,
          avg_latency_ms: 1250,
        },
        series: [],
        by_purpose: [],
        by_provider_model: [],
        top_sessions: [],
        recorder_health: {
          dropped_events: 0,
          write_errors: 0,
          retention_days: 30,
        },
        server_time: "2026-12-29T00:00:00Z",
      },
      daily: {
        from: "2026-12-23",
        to: "2026-12-29",
        items: [
          {
            day_utc: "2026-12-28",
            requests: 20,
            total_calls: 20,
            input_tokens: 200_000,
            uncached_input_tokens: 50_000,
            cache_read_tokens: 140_000,
            cache_creation_tokens: 10_000,
            output_tokens: 40_000,
            reasoning_tokens: 5_000,
            total_tokens: 240_000,
            cache_hit_ratio: 0.7,
          },
          {
            day_utc: "2026-12-29",
            requests: 22,
            total_calls: 22,
            input_tokens: 220_000,
            uncached_input_tokens: 50_000,
            cache_read_tokens: 160_000,
            cache_creation_tokens: 10_000,
            output_tokens: 40_000,
            reasoning_tokens: 5_000,
            total_tokens: 260_000,
            cache_hit_ratio: 0.7273,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
      attribution: {
        from: "2026-12-23",
        to: "2026-12-29",
        group_by: "attribution",
        items: [
          {
            group_key: "chat",
            attribution: "chat",
            uncached_input_tokens: 80_000,
            input_tokens: 340_000,
            output_tokens: 60_000,
            cache_read_tokens: 240_000,
            cache_creation_tokens: 20_000,
            reasoning_tokens: 10_000,
            total_tokens: 400_000,
            call_count: 32,
            error_count: 0,
            cache_hit_ratio: 0.7059,
            avg_latency_ms: 1200,
          },
          {
            group_key: "triage",
            attribution: "triage",
            uncached_input_tokens: 20_000,
            input_tokens: 80_000,
            output_tokens: 20_000,
            cache_read_tokens: 60_000,
            cache_creation_tokens: 0,
            reasoning_tokens: 0,
            total_tokens: 100_000,
            call_count: 10,
            error_count: 1,
            cache_hit_ratio: 0.75,
            avg_latency_ms: 1400,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
      providerModels: {
        from: "2026-12-23",
        to: "2026-12-29",
        group_by: "provider_model",
        items: [
          {
            group_key: "prov_1::claude-sonnet-4",
            provider_id: "prov_1",
            provider_name: "Anthropic Prod",
            provider_type: "anthropic",
            model_id: "claude-sonnet-4",
            uncached_input_tokens: 100_000,
            input_tokens: 420_000,
            output_tokens: 80_000,
            cache_read_tokens: 300_000,
            cache_creation_tokens: 20_000,
            reasoning_tokens: 10_000,
            total_tokens: 500_000,
            call_count: 42,
            error_count: 1,
            cache_hit_ratio: 0.7143,
            avg_latency_ms: 1250,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
      topSessions: {
        from: "2026-12-23",
        to: "2026-12-29",
        limit: 20,
        items: [
          {
            session_id: "sess_live",
            title: "<script>alert(1)</script> Prod OOM",
            origin: "web",
            session_deleted: false,
            call_count: 18,
            uncached_input_tokens: 40_000,
            input_tokens: 180_000,
            cache_read_tokens: 140_000,
            cache_creation_tokens: 0,
            output_tokens: 20_000,
            reasoning_tokens: 0,
            total_tokens: 200_000,
            cache_hit_ratio: 0.7778,
            last_active_at: "2026-12-29T06:00:00Z",
          },
          {
            session_id: "sess_gone",
            title: "",
            origin: "cron",
            session_deleted: true,
            call_count: 5,
            uncached_input_tokens: 10_000,
            input_tokens: 10_000,
            cache_read_tokens: 0,
            cache_creation_tokens: 0,
            output_tokens: 2_000,
            reasoning_tokens: 0,
            total_tokens: 12_000,
            cache_hit_ratio: null,
            last_active_at: null,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
    };

    const html = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/usage?tab=tokens&window=30d&origin=web"]}>
        <Routes>
          <Route
            path="/usage"
            element={<UsagePage initialTokensData={populatedTokens} />}
          />
        </Routes>
      </MemoryRouter>
    );

    assert.ok(html.includes('data-testid="token-daily-chart"'));
    assert.ok(html.includes("<svg"));
    assert.ok(html.includes("71.4%"));
    assert.ok(html.includes("500K"));
    assert.ok(html.includes("Anthropic Prod"));
    assert.ok(html.includes("claude-sonnet-4"));
    assert.ok(html.includes('data-testid="usage-session-deleted-sess_gone"'));
    assert.ok(html.includes('data-testid="usage-session-diag-btn-sess_live"'));
    // XSS check: raw <script> tag must be escaped
    assert.equal(html.includes("<script>alert(1)</script>"), false);
    assert.ok(html.includes("&lt;script&gt;alert(1)&lt;/script&gt;"));
    assert.equal(html.includes("NaN"), false);
  });

  it("renders Tab 2 (?tab=tools) with null p95_duration_ms as '—', Guard funnel, top commands, errors, and deleted hotspot node", () => {
    const toolsData: ToolsUsageTabData = {
      summary: {
        from: "2026-12-23",
        to: "2026-12-29",
        total_calls: 1842,
        ok_calls: 1730,
        error_calls: 112,
        success_rate: 0.9392,
        exec_calls: 1120,
        auto_allow_count: 880,
        auto_allow_rate: 0.7857,
        guard_intervention_count: 240,
        guard_intervention_rate: 0.2143,
        avg_duration_ms: 642,
        p95_duration_ms: null,
        avg_approval_wait_ms: 14500,
        server_time: "2026-12-29T00:00:00Z",
      },
      daily: {
        from: "2026-12-23",
        to: "2026-12-29",
        items: [
          {
            day_utc: "2026-12-28",
            tool_category: "exec",
            call_count: 100,
            error_count: 5,
          },
          {
            day_utc: "2026-12-28",
            tool_category: "log_inspect",
            call_count: 30,
            error_count: 0,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
      guardFunnel: {
        from: "2026-12-23",
        to: "2026-12-29",
        auto_allow: 880,
        approved: 180,
        rejected: 25,
        expired: 15,
        blocked: 20,
        server_time: "2026-12-29T00:00:00Z",
      },
      topCommands: {
        from: "2026-12-23",
        to: "2026-12-29",
        limit: 20,
        items: [
          {
            command_key: "docker logs",
            call_count: 420,
            ok_count: 410,
            error_count: 10,
            success_rate: 0.9762,
            approval_count: 4,
            approval_rate: 0.0095,
            avg_duration_ms: 320,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
      topErrors: {
        from: "2026-12-23",
        to: "2026-12-29",
        limit: 10,
        items: [
          {
            tool_category: "exec",
            tool_name: "run_command",
            command_key: "systemctl restart",
            error_code: "exec_timeout",
            count: 18,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
      topNodes: {
        from: "2026-12-23",
        to: "2026-12-29",
        limit: 10,
        items: [
          {
            node_id: "node_prod_01",
            node_name: "prod-api-01",
            node_deleted: false,
            call_count: 500,
            error_count: 12,
            error_rate: 0.024,
            avg_duration_ms: 410,
          },
          {
            node_id: "node_deleted_99",
            node_name: "",
            node_deleted: true,
            call_count: 25,
            error_count: 5,
            error_rate: 0.2,
            avg_duration_ms: 950,
          },
        ],
        server_time: "2026-12-29T00:00:00Z",
      },
    };

    const html = renderToStaticMarkup(
      <MemoryRouter initialEntries={["/usage?tab=tools&window=7d&origin=mcp"]}>
        <Routes>
          <Route
            path="/usage"
            element={<UsagePage initialToolsData={toolsData} />}
          />
        </Routes>
      </MemoryRouter>
    );

    assert.ok(html.includes('data-testid="usage-tab-tools-panel"'));
    assert.ok(html.includes("1,842"));
    assert.ok(html.includes("93.9%"));
    assert.ok(html.includes("21.4%"));
    assert.ok(html.includes("78.6%"));
    assert.ok(html.includes("642 ms"));
    assert.match(
      html,
      /data-testid="usage-tools-kpi-p95"[^>]*>—<\/span>/
    );
    assert.ok(html.includes("14.5 s"));
    assert.ok(html.includes('data-testid="tool-daily-chart"'));
    assert.ok(html.includes('data-testid="guard-funnel-chart"'));
    assert.ok(html.includes('data-testid="usage-top-command-row-docker logs"'));
    assert.ok(html.includes("exec_timeout"));
    assert.ok(html.includes("prod-api-01"));
    assert.ok(html.includes('data-testid="usage-node-deleted-node_deleted_99"'));
    assert.equal(html.includes("NaN"), false);
  });

  it("verifies AbortController cancellation hooks exist in both tabs to prevent concurrent filter races", () => {
    const tokensSrc = fs.readFileSync(
      path.join(WEB_DIR, "src/pages/usage/TokensUsageTab.tsx"),
      "utf8"
    );
    const toolsSrc = fs.readFileSync(
      path.join(WEB_DIR, "src/pages/usage/ToolsUsageTab.tsx"),
      "utf8"
    );

    for (const [name, src] of [
      ["TokensUsageTab", tokensSrc],
      ["ToolsUsageTab", toolsSrc],
    ]) {
      assert.ok(
        src.includes("new AbortController()"),
        `${name} must create AbortController`
      );
      assert.ok(
        src.includes("controller.abort()"),
        `${name} must abort in-flight requests on cleanup`
      );
      assert.equal(
        src.includes("dangerouslySetInnerHTML"),
        false,
        `${name} must never use dangerouslySetInnerHTML`
      );
    }
  });
});
