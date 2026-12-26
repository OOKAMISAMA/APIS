import assert from "node:assert/strict";
import { describe, it } from "node:test";
import type { SessionDiagnosticsResponse } from "@/lib/api";
import {
  analyzeForkBoundaries,
  buildDefaultForkTitle,
  buildDiagnosticsMarkdownReport,
  buildForkSuccessToast,
  DEFAULT_FORK_TITLE_SUFFIX,
  escapeMarkdownCodeSpan,
  escapeMarkdownInline,
  formatForkAPIError,
  getForkableMessageIds,
  MAX_FORK_TITLE_RUNES,
  resolveDiagnosticsForSession,
  shouldApplyDiagnosticsSideEffect,
  slowCommandToExecutionDTO,
  validateForkTitleInput,
} from "./sessionForkHelpers.ts";

describe("sessionForkHelpers — boundary calculation (P3B-01 parity)", () => {
  it("allows user, plain assistant, system, and final closing tool messages while excluding assistant(tool_calls) and intermediate tool results", () => {
    const messages = [
      { id: "msg_u1", role: "user" },
      { id: "msg_sys1", role: "system" },
      {
        id: "msg_a1_tc",
        role: "assistant",
        tool_calls_json: JSON.stringify([
          { id: "call_1", type: "function", function: { name: "execute_command", arguments: "{}" } },
          { id: "call_2", type: "function", function: { name: "execute_command", arguments: "{}" } },
        ]),
      },
      {
        id: "msg_t1",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_1", name: "execute_command" }),
      },
      {
        id: "msg_t2",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_2", name: "execute_command" }),
      },
      {
        id: "msg_a2_final",
        role: "assistant",
        tool_calls_json: "[]",
      },
    ];

    const analysis = analyzeForkBoundaries(messages);
    const ids = getForkableMessageIds(messages);

    assert.equal(ids.has("msg_u1"), true);
    assert.equal(ids.has("msg_sys1"), true);
    assert.equal(ids.has("msg_a1_tc"), false, "assistant declaring tool_calls is NOT forkable");
    assert.equal(ids.has("msg_t1"), false, "intermediate tool message with sibling call open is NOT forkable");
    assert.equal(ids.has("msg_t2"), true, "final closing tool message IS forkable");
    assert.equal(ids.has("msg_a2_final"), true, "plain assistant message IS forkable");

    assert.equal(analysis.toolGroupBoundaryByGroupKey["msg_a1_tc"], "msg_t2");
    assert.equal(analysis.messageCountByBoundaryId["msg_u1"], 1);
    assert.equal(analysis.messageCountByBoundaryId["msg_t2"], 5);
    assert.equal(analysis.messageCountByBoundaryId["msg_a2_final"], 6);
  });

  it("blocks incomplete tool call batches and orphaned tool messages", () => {
    const incomplete = [
      { id: "msg_u1", role: "user" },
      {
        id: "msg_a_open",
        role: "assistant",
        tool_calls_json: JSON.stringify([{ id: "call_a" }, { id: "call_b" }]),
      },
      {
        id: "msg_t_only_a",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_a" }),
      },
      { id: "msg_u2_after_open", role: "user" },
    ];

    const analysis = analyzeForkBoundaries(incomplete);
    assert.equal(analysis.forkableMessageIds.has("msg_u1"), true);
    assert.equal(analysis.forkableMessageIds.has("msg_a_open"), false);
    assert.equal(analysis.forkableMessageIds.has("msg_t_only_a"), false);
    assert.equal(analysis.forkableMessageIds.has("msg_u2_after_open"), false);
    assert.equal(analysis.toolGroupBoundaryByGroupKey["msg_a_open"], undefined);

    const orphaned = [
      { id: "msg_u1", role: "user" },
      {
        id: "msg_t_orphan",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_undeclared" }),
      },
    ];
    const orphanIds = getForkableMessageIds(orphaned);
    assert.equal(orphanIds.has("msg_u1"), true);
    assert.equal(orphanIds.has("msg_t_orphan"), false);
  });

  it("excludes synthetic optimistic/streaming client messages and rejects malformed JSON prefixes", () => {
    const messages = [
      { id: "msg_real_1", role: "user" },
      { id: "msg-user-1700000", role: "user", isOptimistic: true },
      { id: "streaming-draft", role: "assistant" },
      { id: "sys-auto-exp-123", role: "system" },
      { id: "msg_bad_json", role: "assistant", tool_calls_json: "{not-json" },
      { id: "msg_after_bad", role: "user" },
    ];

    const ids = getForkableMessageIds(messages);
    assert.equal(ids.has("msg_real_1"), true);
    assert.equal(ids.has("msg-user-1700000"), false);
    assert.equal(ids.has("streaming-draft"), false);
    assert.equal(ids.has("sys-auto-exp-123"), false);
    assert.equal(ids.has("msg_bad_json"), false);
    assert.equal(ids.has("msg_after_bad"), false);
  });
});

describe("sessionForkHelpers — default title & validation", () => {
  it("builds default fork title and safely truncates long CJK/emoji titles to <= 120 code points", () => {
    assert.equal(buildDefaultForkTitle("Nginx 502 排查"), `Nginx 502 排查${DEFAULT_FORK_TITLE_SUFFIX}`);
    assert.equal(buildDefaultForkTitle("   "), `新排障会话${DEFAULT_FORK_TITLE_SUFFIX}`);
    assert.equal(buildDefaultForkTitle("Line1\n\x00Line2"), `Line1Line2${DEFAULT_FORK_TITLE_SUFFIX}`);

    const longEmojiTitle = "🚀排障".repeat(80);
    const built = buildDefaultForkTitle(longEmojiTitle);
    assert.ok(built.endsWith(DEFAULT_FORK_TITLE_SUFFIX));
    assert.ok(Array.from(built).length <= MAX_FORK_TITLE_RUNES);
  });

  it("validates 1..120 code points and rejects NUL/control characters", () => {
    assert.equal(validateForkTitleInput("").valid, false);
    assert.equal(validateForkTitleInput("   ").valid, false);
    assert.equal(validateForkTitleInput("ok\u0000bad").valid, false);
    assert.equal(validateForkTitleInput("line1\nline2").valid, false);
    assert.equal(validateForkTitleInput("a".repeat(121)).valid, false);

    const exact120 = "测".repeat(120);
    const ok = validateForkTitleInput(`  ${exact120}  `);
    assert.equal(ok.valid, true);
    assert.equal(ok.length, 120);
    assert.equal(ok.trimmed, exact120);
  });
});

describe("sessionForkHelpers — Markdown diagnostics report & race guards", () => {
  const sampleDiag: SessionDiagnosticsResponse = {
    session_id: "sess_diag_01",
    title: "Prod | DB <script>alert(1)</script> 排查",
    created_at: "2026-12-25T10:00:00Z",
    updated_at: "2026-12-25T10:25:00Z",
    message_count: 18,
    cache_and_context: {
      prompt_frozen: true,
      affinity_epoch: 2,
      rollup_active: true,
      rollup_anchor_message_id: "msg_10",
      rollup_cutoff_message_id: "msg_14",
      skills_tool_enabled: true,
      subagent_tool_enabled: true,
      known_node_count: 3,
      requests: 10,
      cache_hit_requests: 8,
      total_input_tokens: 12000,
      total_cache_read_tokens: 48000,
      total_cache_write_tokens: 4000,
      total_output_tokens: 6500,
      total_prompt_tokens: 64000,
      cache_hit_rate: 0.75,
      last_hit_rate: 0.82,
      last_context_tokens: 14200,
      rollup_count: 1,
      warming_count: 2,
      last_provider_type: "anthropic",
      last_model_id: "claude-sonnet-4-5",
      cache_stats: {
        requests: 10,
        cache_hit_requests: 8,
        total_input_tokens: 12000,
        total_cache_read_tokens: 48000,
        total_cache_write_tokens: 4000,
        total_output_tokens: 6500,
        last_input_tokens: 1200,
        last_cache_read_tokens: 8200,
        last_cache_write_tokens: 0,
        last_context_tokens: 14200,
        last_hit_rate: 0.82,
        avg_hit_rate: 0.75,
      },
    },
    commands: {
      total_count: 5,
      l1_count: 3,
      l2_count: 1,
      l3_count: 1,
      by_status: { completed: 4, blocked: 1 },
      finished_count: 4,
      total_duration_ms: 8400,
      avg_duration_ms: 2100,
      p95_duration_ms: 4800,
      slowest_commands: [
        {
          id: "exec_slow_1",
          node_id: "node_db01",
          original_command: "pg_stat_activity | grep `orders`",
          final_command: "psql -c 'SELECT * FROM pg_stat_activity' | head -n 20",
          risk_level: "L1",
          trigger_type: "l1_auto",
          status: "completed",
          exit_code: 0,
          duration_ms: 4800,
          created_at: "2026-12-25T10:12:00Z",
        },
      ],
    },
    subagents: {
      total_runs: 1,
      by_status: { completed: 1 },
      total_steps: 4,
      total_duration_ms: 9200,
      total_prompt_tokens: 16000,
      total_completion_tokens: 2400,
      total_cached_tokens: 8000,
      cache_hit_rate: 0.5,
      recent_runs: [
        {
          id: "trg_01",
          origin_kind: "web_subagent",
          objective: "检查 db-01 连接池 | 锁等待",
          status: "completed",
          steps_used: 4,
          max_steps: 8,
          node_ids: ["node_db01"],
          model_id: "claude-sonnet-4-5",
          prompt_tokens: 16000,
          completion_tokens: 2400,
          cached_tokens: 8000,
          duration_ms: 9200,
          started_at: "2026-12-25T10:15:00Z",
          finished_at: "2026-12-25T10:15:09Z",
          created_at: "2026-12-25T10:15:00Z",
        },
      ],
    },
    lineage: {
      has_parent: true,
      parent_exists: false,
      parent_deleted: true,
      forked_from_message_id: "msg_parent_4",
      forked_from_title: "原故障会话",
      child_forks: [
        {
          id: "sess_child_1",
          title: "替代索引方案 (分支)",
          forked_from_message_id: "msg_12",
          created_at: "2026-12-25T10:20:00Z",
          updated_at: "2026-12-25T10:22:00Z",
        },
      ],
      total_child_forks: 1,
    },
  };

  it("generates a complete, safely escaped Markdown diagnostics report", () => {
    const md = buildDiagnosticsMarkdownReport(sampleDiag, {
      nodeNameById: { node_db01: "db-01" },
    });

    assert.ok(md.includes("## 1. 会话概览"));
    assert.ok(md.includes("## 2. 上下文与缓存效能"));
    assert.ok(md.includes("75.0%"));
    assert.ok(md.includes("Subagent Token 对比"));
    assert.ok(md.includes("## 3. 命令风险分布与 Top 10 慢命令"));
    assert.ok(md.includes("L1 只读 3 / L2 变更 1 / L3 红线 1"));
    assert.ok(md.includes("db-01"));
    assert.ok(md.includes("## 4. Subagent 分治汇总"));
    assert.ok(md.includes("`trg_01`"));
    assert.ok(md.includes("## 5. 分叉谱系"));
    assert.ok(md.includes("原会话已删除"));
    assert.ok(md.includes("替代索引方案 (分支)"));

    // Untrusted HTML/table pipes must be escaped
    assert.ok(!md.includes("<script>"), "raw <script> must be escaped");
    assert.ok(md.includes("\\<script\\>"));
    assert.equal(escapeMarkdownInline("a | b\n<c>"), "a \\| b \\<c\\>");
    assert.equal(escapeMarkdownCodeSpan("echo `hi` | wc"), "``echo `hi` \\| wc``");
  });

  it("isolates diagnostics payload to active open session and validates side-effect guards (P3B-08)", () => {
    assert.equal(
      resolveDiagnosticsForSession(sampleDiag, "sess_diag_01", true),
      sampleDiag
    );
    assert.equal(
      resolveDiagnosticsForSession(sampleDiag, "sess_other", true),
      null,
      "switching sessionId must immediately return null on first frame"
    );
    assert.equal(
      resolveDiagnosticsForSession(sampleDiag, "sess_diag_01", false),
      null,
      "closed drawer must return null"
    );

    assert.equal(
      shouldApplyDiagnosticsSideEffect(true, true, "sess_A", "sess_A"),
      true
    );
    assert.equal(
      shouldApplyDiagnosticsSideEffect(true, true, "sess_B", "sess_A"),
      false
    );
    assert.equal(
      shouldApplyDiagnosticsSideEffect(true, false, "sess_A", "sess_A"),
      false
    );
    assert.equal(
      shouldApplyDiagnosticsSideEffect(false, true, "sess_A", "sess_A"),
      false
    );
  });

  it("formats fork API error codes, gentle warning toasts, and slow command snapshot DTOs", () => {
    assert.ok(
      formatForkAPIError({ code: "SESSION_RUNNING_CANNOT_FORK" }).includes("流式推理")
    );
    assert.ok(
      formatForkAPIError({ code: "SESSION_PENDING_APPROVAL_CANNOT_FORK" }).includes("待审批")
    );
    assert.ok(
      formatForkAPIError({ code: "FORK_ATTACHMENT_LIMIT_EXCEEDED" }).includes("50")
    );

    const warnToast = buildForkSuccessToast({
      session: {
        id: "sess_new",
        title: "分支 A",
        created_at: "2026-12-25T10:00:00Z",
        updated_at: "2026-12-25T10:00:00Z",
      },
      redirect_url: "/workbench?session=sess_new",
      copied_message_count: 6,
      copied_attachment_count: 1,
      omitted_attachment_count: 2,
      retained_node_ids: ["n1"],
      dropped_node_ids: ["n_del"],
      rollup_preserved: false,
    });
    assert.equal(warnToast.tone, "warning");
    assert.ok(warnToast.message.includes("1 个已删除节点"));
    assert.ok(warnToast.message.includes("2 个缺失图片附件"));

    const dto = slowCommandToExecutionDTO(
      sampleDiag.commands.slowest_commands[0],
      "sess_diag_01"
    );
    assert.equal(dto.id, "exec_slow_1");
    assert.equal(dto.session_id, "sess_diag_01");
    assert.equal(dto.duration_ms, 4800);
  });
});
