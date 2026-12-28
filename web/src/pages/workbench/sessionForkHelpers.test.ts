import assert from "node:assert/strict";
import { describe, it } from "node:test";
import type { SessionDiagnosticsResponse } from "@/lib/api";
import { createLatestRequestGuard } from "../audit/triageHelpers.ts";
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
  mountLatestRequestGuard,
  redactDiagnosticsSensitiveText,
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

  it("H-01: taints prefix on orphan tool, missing tool_call_id, duplicate closed tool result, and duplicate assistant call_id", () => {
    // 1. Orphan tool followed by plain user & assistant
    const orphanPrefix = [
      { id: "m_u1", role: "user" },
      {
        id: "m_t_orphan",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_ghost" }),
      },
      { id: "m_u2_after_orphan", role: "user" },
      { id: "m_a2_after_orphan", role: "assistant", tool_calls_json: "[]" },
    ];
    const orphanIds = getForkableMessageIds(orphanPrefix);
    assert.equal(orphanIds.has("m_u1"), true);
    assert.equal(orphanIds.has("m_t_orphan"), false);
    assert.equal(orphanIds.has("m_u2_after_orphan"), false, "later user after orphan tool must be blocked");
    assert.equal(orphanIds.has("m_a2_after_orphan"), false, "later assistant after orphan tool must be blocked");

    // 2. Duplicate tool result for already-closed tool_call_id
    const dupClosed = [
      { id: "m_u1", role: "user" },
      {
        id: "m_a1",
        role: "assistant",
        tool_calls_json: JSON.stringify([{ id: "call_once" }]),
      },
      {
        id: "m_t1_ok",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_once" }),
      },
      {
        id: "m_t2_dup",
        role: "tool",
        tool_calls_json: JSON.stringify({ tool_call_id: "call_once" }),
      },
      { id: "m_u2_after_dup", role: "user" },
    ];
    const dupIds = getForkableMessageIds(dupClosed);
    assert.equal(dupIds.has("m_u1"), true);
    assert.equal(dupIds.has("m_t1_ok"), true);
    assert.equal(dupIds.has("m_t2_dup"), false, "duplicate already-closed tool must be blocked");
    assert.equal(dupIds.has("m_u2_after_dup"), false, "user after duplicate tool must be blocked");

    // 3. Tool message missing tool_call_id entirely
    const missingToolId = [
      { id: "m_u1", role: "user" },
      { id: "m_t_empty", role: "tool", tool_calls_json: "{}" },
      { id: "m_u2_after_empty", role: "user" },
    ];
    const emptyIds = getForkableMessageIds(missingToolId);
    assert.equal(emptyIds.has("m_u1"), true);
    assert.equal(emptyIds.has("m_t_empty"), false);
    assert.equal(emptyIds.has("m_u2_after_empty"), false);

    // 4. Assistant declaring duplicate tool_call_id
    const dupAssistantCall = [
      { id: "m_u1", role: "user" },
      {
        id: "m_a_dup",
        role: "assistant",
        tool_calls_json: JSON.stringify([{ id: "call_same" }, { id: "call_same" }]),
      },
      { id: "m_t1", role: "tool", tool_calls_json: JSON.stringify({ tool_call_id: "call_same" }) },
      { id: "m_t2", role: "tool", tool_calls_json: JSON.stringify({ tool_call_id: "call_same" }) },
      { id: "m_u2", role: "user" },
    ];
    const dupAsstIds = getForkableMessageIds(dupAssistantCall);
    assert.equal(dupAsstIds.has("m_u1"), true);
    assert.equal(dupAsstIds.has("m_t2"), false);
    assert.equal(dupAsstIds.has("m_u2"), false);
  });

  it("L-01: parses blocks_json first for unclosed and closed tool calls when tool_calls_json is empty", () => {
    const blocksOnlyClosed = [
      { id: "m_u1", role: "user" },
      {
        id: "m_a_blocks",
        role: "assistant",
        tool_calls_json: "",
        blocks_json: JSON.stringify({
          v: 1,
          blocks: [
            { type: "text", text: "Checking disk and memory" },
            { type: "tool_call", tool_call_id: "blk_call_1", tool_name: "execute_command", arguments: "{}" },
            { type: "tool_call", tool_call_id: "blk_call_2", tool_name: "execute_command", arguments: "{}" },
          ],
        }),
      },
      {
        id: "m_t_blk_1",
        role: "tool",
        tool_calls_json: "",
        blocks_json: JSON.stringify({
          v: 1,
          blocks: [
            { type: "tool_result", tool_call_id: "blk_call_1", tool_result_text: "ok1" },
          ],
        }),
      },
      {
        id: "m_t_blk_2",
        role: "tool",
        tool_calls_json: "",
        blocks_json: JSON.stringify({
          v: 1,
          blocks: [
            { type: "tool_result", tool_call_id: "blk_call_2", tool_result_text: "ok2" },
          ],
        }),
      },
      { id: "m_a_done", role: "assistant", tool_calls_json: "" },
    ];

    const closedAnalysis = analyzeForkBoundaries(blocksOnlyClosed);
    assert.equal(closedAnalysis.forkableMessageIds.has("m_u1"), true);
    assert.equal(closedAnalysis.forkableMessageIds.has("m_a_blocks"), false, "assistant with blocks_json tool_call is NOT forkable");
    assert.equal(closedAnalysis.forkableMessageIds.has("m_t_blk_1"), false, "intermediate blocks_json tool_result is NOT forkable");
    assert.equal(closedAnalysis.forkableMessageIds.has("m_t_blk_2"), true, "closing blocks_json tool_result IS forkable");
    assert.equal(closedAnalysis.forkableMessageIds.has("m_a_done"), true);
    assert.equal(closedAnalysis.toolGroupBoundaryByGroupKey["m_a_blocks"], "m_t_blk_2");

    // Unclosed tool call stored only in blocks_json must block both assistant and subsequent user.
    const blocksOnlyOpen = [
      { id: "m_u1", role: "user" },
      {
        id: "m_a_open_blk",
        role: "assistant",
        tool_calls_json: "[]",
        blocks_json: JSON.stringify({
          v: 1,
          blocks: [
            { type: "tool_call", tool_call_id: "blk_open_only", tool_name: "execute_command", arguments: "{}" },
          ],
        }),
      },
      { id: "m_u2_after_open_blk", role: "user" },
    ];
    const openIds = getForkableMessageIds(blocksOnlyOpen);
    assert.equal(openIds.has("m_u1"), true);
    assert.equal(openIds.has("m_a_open_blk"), false);
    assert.equal(openIds.has("m_u2_after_open_blk"), false);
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
    assert.ok(md.includes("Log Inspect 关闭"));
    assert.ok(md.includes("日志附件 0 份"));
    assert.ok(md.includes("75.0%"));

    const mdWithLogs = buildDiagnosticsMarkdownReport(
      {
        ...sampleDiag,
        cache_and_context: {
          ...sampleDiag.cache_and_context,
          log_inspect_tool_enabled: true,
          log_attachments_count: 2,
          log_attachments_total_bytes: 512 * 1024,
          log_inspect_calls_count: 5,
        },
      },
      { nodeNameById: { node_db01: "db-01" } }
    );
    assert.ok(mdWithLogs.includes("Log Inspect 开启"));
    assert.ok(mdWithLogs.includes("日志附件 2 份（512 KB）"));
    assert.ok(mdWithLogs.includes("服务端检索调用 5 次"));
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

  it("M-01: mountLatestRequestGuard survives React StrictMode double-mount (setup -> cleanup -> setup) and permanently disposes on final unmount", () => {
    const guardRef = { current: createLatestRequestGuard() };
    let mounted = false;
    let isOpen = false;
    let currentSessionId: string | null = null;
    const latestProps = { open: true, sessionId: "sess_strict_01" };

    const runEffectSetup = () =>
      mountLatestRequestGuard(
        guardRef,
        () => {
          mounted = true;
          isOpen = latestProps.open;
          currentSessionId = latestProps.sessionId;
        },
        () => {
          mounted = false;
          isOpen = false;
          currentSessionId = null;
        }
      );

    // 1. StrictMode mount #1
    const cleanup1 = runEffectSetup();
    const guard1 = guardRef.current;
    assert.equal(mounted, true);
    assert.equal(isOpen, true);
    assert.equal(currentSessionId, "sess_strict_01");
    assert.equal(guard1.isDisposed(), false);
    const req1 = guard1.start();
    assert.equal(guard1.isCurrent(req1.seq, req1.signal), true);

    // 2. StrictMode simulated cleanup #1 -> disposes guard1 only
    cleanup1();
    assert.equal(guard1.isDisposed(), true);
    assert.equal(req1.signal.aborted, true);
    assert.equal(guard1.isCurrent(req1.seq, req1.signal), false);
    assert.equal(mounted, false);
    assert.equal(isOpen, false);
    assert.equal(currentSessionId, null);

    // 3. StrictMode remount #2 -> creates fresh active guard2 & restores live refs
    const cleanup2 = runEffectSetup();
    const guard2 = guardRef.current;
    assert.notEqual(guard2, guard1);
    assert.equal(guard2.isDisposed(), false);
    assert.equal(mounted, true);
    assert.equal(isOpen, true);
    assert.equal(currentSessionId, "sess_strict_01");

    // In-flight request started after remount succeeds while stale req1 remains rejected
    const req2 = guard2.start();
    assert.equal(req2.seq > 0, true);
    assert.equal(req2.signal.aborted, false);
    assert.equal(guard2.isCurrent(req2.seq, req2.signal), true);
    assert.equal(guard1.isCurrent(req1.seq, req1.signal), false);

    // 4. Real final unmount -> permanently disposes guard2 and blocks all stale callbacks
    cleanup2();
    assert.equal(guard2.isDisposed(), true);
    assert.equal(req2.signal.aborted, true);
    assert.equal(guard2.isCurrent(req2.seq, req2.signal), false);
    assert.equal(mounted, false);
    assert.equal(isOpen, false);
    assert.equal(currentSessionId, null);

    const afterUnmountReq = guardRef.current.start();
    assert.equal(afterUnmountReq.seq, -1);
    assert.equal(afterUnmountReq.signal.aborted, true);
  });

  it("M-02: redacts all credentials/secrets in diagnostics Markdown report while preserving XSS/Markdown escaping", () => {
    const jwtSample =
      "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJhZG1pbl8xMjM0NSJ9.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c";
    const ghToken = "ghp_1234567890abcdef1234567890abcdef1234";
    const glToken = "glpat-SecretGitLabToken_987654";
    const googleKey = "AIzaSyD-SecretGoogleApiKey123456789";
    const awsKey = "AKIAIOSFODNN7EXAMPLE";
    const slackToken = "xoxb-1234567890-9876543210-secretSlack";

    const sensitiveDiag: SessionDiagnosticsResponse = {
      ...sampleDiag,
      title: `Incident <img src=x onerror=alert(1)> TOKEN=title_secret_001 ${awsKey}`,
      commands: {
        ...sampleDiag.commands,
        slowest_commands: [
          {
            ...sampleDiag.commands.slowest_commands[0],
            id: "exec_dsh_1",
            original_command:
              'curl -H "Authorization: Bearer apis_st_SECRET_PROBE_123" https://example.invalid',
            final_command:
              'curl -H "Authorization: Bearer apis_st_SECRET_PROBE_123" https://example.invalid',
          },
          {
            ...sampleDiag.commands.slowest_commands[0],
            id: "exec_dsh_2",
            original_command:
              "curl https://ops:SuperSecretDBPass@db.internal/q?token=url_tok_111&access_token=url_acc_222&api_key=url_key_333&sig=url_sig_444",
            final_command:
              "curl https://ops:SuperSecretDBPass@db.internal/q?token=url_tok_111&access_token=url_acc_222&api_key=url_key_333&sig=url_sig_444",
          },
          {
            ...sampleDiag.commands.slowest_commands[0],
            id: "exec_dsh_3",
            original_command: `mysql --password='my cli secret' --token=cli_tok_777 --api-key "cli_key_888" && echo ${jwtSample}`,
            final_command: `mysql --password='my cli secret' --token=cli_tok_777 --api-key "cli_key_888" && echo ${jwtSample}`,
          },
          {
            ...sampleDiag.commands.slowest_commands[0],
            id: "exec_dsh_4",
            original_command: `PASSWORD="env_pass_999" AUTH_TOKEN=env_auth_888 curl -H "Authorization: Basic dXNlcjpzZWNyZXQ=" ${ghToken} ${glToken}`,
            final_command: `PASSWORD="env_pass_999" AUTH_TOKEN=env_auth_888 curl -H "Authorization: Basic dXNlcjpzZWNyZXQ=" ${ghToken} ${glToken}`,
          },
        ],
      },
      subagents: {
        ...sampleDiag.subagents,
        recent_runs: [
          {
            ...sampleDiag.subagents.recent_runs[0],
            id: "trg_dsh_1",
            objective:
              "debug with API_KEY=sk-live-SECRET_OBJECTIVE_456 <img src=x onerror=alert(2)>",
          },
          {
            ...sampleDiag.subagents.recent_runs[0],
            id: "trg_dsh_2",
            objective: `inspect ${googleKey} ${slackToken} -----BEGIN RSA PRIVATE KEY-----`,
          },
        ],
      },
      lineage: {
        ...sampleDiag.lineage,
        forked_from_title: "Parent Bearer standalone_bearer_secret_777",
        child_forks: [
          {
            ...sampleDiag.lineage.child_forks[0],
            title: "Child PASSWD=child_pw_555 apis_st_CHILD_SECRET_999",
          },
        ],
      },
    };

    const md = buildDiagnosticsMarkdownReport(sensitiveDiag, {
      nodeNameById: { node_db01: "db-01" },
    });

    const forbiddenSecrets = [
      "apis_st_SECRET_PROBE_123",
      "SECRET_PROBE_123",
      "sk-live-SECRET_OBJECTIVE_456",
      "SECRET_OBJECTIVE_456",
      "title_secret_001",
      "SuperSecretDBPass",
      "url_tok_111",
      "url_acc_222",
      "url_key_333",
      "url_sig_444",
      "my cli secret",
      "cli_tok_777",
      "cli_key_888",
      "env_pass_999",
      "env_auth_888",
      "dXNlcjpzZWNyZXQ=",
      "standalone_bearer_secret_777",
      "child_pw_555",
      "apis_st_CHILD_SECRET_999",
      jwtSample,
      ghToken,
      glToken,
      googleKey,
      awsKey,
      slackToken,
      "-----BEGIN RSA PRIVATE KEY-----",
    ];
    for (const secret of forbiddenSecrets) {
      assert.equal(
        md.includes(secret),
        false,
        `diagnostics Markdown report must NOT leak secret: ${secret}`
      );
    }

    // Must contain redaction markers and preserve safe HTML/XSS escaping
    assert.ok(md.includes("[REDACTED]"));
    assert.equal(
      /(?<!\\)<img\b/i.test(md),
      false,
      "raw unescaped <img> tag must never appear"
    );
    assert.ok(md.includes("\\<img src=x onerror=alert(1)\\>"));
    assert.ok(md.includes("\\<img src=x onerror=alert(2)\\>"));

    // Direct helper check for PEM multi-line block & standalone Bearer
    const pemInput =
      "key:\n-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0\n-----END PRIVATE KEY-----\ndone";
    const pemRedacted = redactDiagnosticsSensitiveText(pemInput);
    assert.ok(!pemRedacted.includes("MIIEvQIBADANBgkqhkiG9w0"));
    assert.ok(pemRedacted.includes("[REDACTED_PRIVATE_KEY]"));
  });
});
