import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { createDemoWorkbenchDataset } from "./demoFixtures.ts";
import { filterDemoSessions, searchDemoSessions } from "./demoSearch.ts";
import {
  buildSnippetSegments,
  buildWorkbenchSearchParams,
  countActiveSessionFilters,
  createDeepLinkTargetFromParsed,
  DEFAULT_SESSION_LIST_FILTERS,
  flattenSearchGroups,
  formatSearchSummaryCounts,
  mergeUniqueSessions,
  parseDeepLinkFromSearchParams,
  promoteSessionToTop,
  resolveDetachedActiveOnListReplace,
  resolveTimePresetRange,
  stripAnsiText,
} from "./searchHelpers.ts";

describe("workbench searchHelpers — URL deep links & filters", () => {
  it("parses deep-link params with exec taking precedence over msg", () => {
    const p1 = parseDeepLinkFromSearchParams(
      new URLSearchParams("session=s1&msg=m1&exec=e1")
    );
    assert.deepEqual(p1, {
      sessionId: "s1",
      target: { kind: "execution", executionId: "e1" },
    });

    const p2 = parseDeepLinkFromSearchParams(
      new URLSearchParams("session=s2&msg=m9")
    );
    assert.deepEqual(p2, {
      sessionId: "s2",
      target: { kind: "message", messageId: "m9" },
    });

    const p3 = parseDeepLinkFromSearchParams(new URLSearchParams("session=s3"));
    assert.deepEqual(p3, { sessionId: "s3", target: null });
  });

  it("preserves demo and node params while switching deep-link anchors", () => {
    const base = new URLSearchParams("demo=1&node=n1&session=s1&msg=m1");
    const next = buildWorkbenchSearchParams(base, {
      sessionId: "s2",
      execId: "e5",
    });
    assert.equal(next.get("demo"), "1");
    assert.equal(next.get("node"), "n1");
    assert.equal(next.get("session"), "s2");
    assert.equal(next.get("exec"), "e5");
    assert.equal(next.get("msg"), null);

    const cleared = buildWorkbenchSearchParams(next, { sessionId: "s2" });
    assert.equal(cleared.get("exec"), null);
    assert.equal(cleared.get("msg"), null);
    assert.equal(cleared.get("demo"), "1");
  });

  it("computes active filter counts and custom time preset ranges", () => {
    assert.equal(countActiveSessionFilters(DEFAULT_SESSION_LIST_FILTERS), 0);
    assert.equal(
      countActiveSessionFilters({
        q: "nginx",
        nodeId: "n1",
        timePreset: "7d",
        customFrom: "",
        customTo: "",
        onlyPendingApprovals: true,
      }),
      4
    );

    const now = new Date(2026, 11, 17, 14, 30, 0);
    const today = resolveTimePresetRange("today", "", "", now);
    assert.ok(today.from);
    assert.equal(today.to, undefined);

    // Inverted custom dates auto-swap so from <= to
    const custom = resolveTimePresetRange("custom", "2026-12-17", "2026-12-10", now);
    assert.ok(custom.from && custom.to);
    assert.ok(Date.parse(custom.from) <= Date.parse(custom.to));
  });

  it("deduplicates paginated sessions and promotes detached active session to top", () => {
    const merged = mergeUniqueSessions(
      [{ id: "s1" }, { id: "s2" }],
      [{ id: "s2" }, { id: "s3" }]
    );
    assert.deepEqual(
      merged.map((s) => s.id),
      ["s1", "s2", "s3"]
    );

    const promoNew = promoteSessionToTop(
      [{ id: "s1", title: "A" }, { id: "s2", title: "B" }],
      { id: "s9", title: "Detached" }
    );
    assert.equal(promoNew.added, true);
    assert.deepEqual(
      promoNew.next.map((s) => s.id),
      ["s9", "s1", "s2"]
    );

    const promoExisting = promoteSessionToTop(
      [{ id: "s1", title: "A" }, { id: "s2", title: "B" }],
      { id: "s2", title: "B-new" }
    );
    assert.equal(promoExisting.added, false);
    assert.deepEqual(
      promoExisting.next.map((s) => s.id),
      ["s2", "s1"]
    );
  });

  it("formats approximate upper-bound counts when capped or output truncated", () => {
    assert.deepEqual(
      formatSearchSummaryCounts({
        totalSessions: 12,
        totalHits: 34,
        candidatesCapped: false,
        outputScanTruncated: false,
      }),
      { sessionsLabel: "12", hitsLabel: "34", isApproximate: false }
    );
    assert.deepEqual(
      formatSearchSummaryCounts({
        totalSessions: 12,
        totalHits: 34,
        candidatesCapped: true,
        outputScanTruncated: false,
      }),
      { sessionsLabel: "12+", hitsLabel: "34+", isApproximate: true }
    );
    assert.deepEqual(
      formatSearchSummaryCounts({
        totalSessions: 5,
        totalHits: 8,
        outputScanTruncated: true,
      }),
      { sessionsLabel: "5+", hitsLabel: "8+", isApproximate: true }
    );
  });

  it("builds code-point safe snippet segments without breaking emoji or XSS literals", () => {
    const raw = "前缀 🔥数据库🔥 <img src=x onerror=alert(1)> 结尾";
    const { snippet, segments } = buildSnippetSegments(raw, ["数据库", "alert"]);
    assert.equal(
      segments.map((s) => s.text).join(""),
      snippet
    );
    assert.equal(
      segments.filter((s) => s.match).map((s) => s.text).join(","),
      "数据库,alert"
    );
    assert.ok(snippet.includes("<img src=x onerror=alert(1)>"));
    assert.ok(snippet.includes("🔥数据库🔥"));
    assert.equal(stripAnsiText("\x1b[31mFATAL\x1b[0m: ok"), "FATAL: ok");
  });

  it("expands output for URL-parsed execution deep links and preserves detached active session across empty filters", () => {
    const parsedExec = parseDeepLinkFromSearchParams(
      new URLSearchParams("session=sess_45&exec=exec_4")
    );
    assert.deepEqual(
      createDeepLinkTargetFromParsed("sess_45", parsedExec.target, 7),
      {
        kind: "execution",
        sessionId: "sess_45",
        executionId: "exec_4",
        expandOutput: true,
        nonce: 7,
      }
    );

    const parsedMsg = parseDeepLinkFromSearchParams(
      new URLSearchParams("session=sess_05&msg=msg_2")
    );
    assert.deepEqual(
      createDeepLinkTargetFromParsed("sess_05", parsedMsg.target, 8),
      {
        kind: "message",
        sessionId: "sess_05",
        messageId: "msg_2",
        nonce: 8,
      }
    );

    const s1 = { id: "s1", title: "Active" };
    const s2 = { id: "s2", title: "Other" };
    // Filter yields 0 results -> preserves active session snapshot in detachedActiveSession
    assert.deepEqual(
      resolveDetachedActiveOnListReplace("s1", [s1, s2], null, []),
      s1
    );
    // Subsequent empty/different filter keeps detached snapshot
    assert.deepEqual(
      resolveDetachedActiveOnListReplace("s1", [], s1, [s2]),
      s1
    );
    // Resetting filter brings s1 back into list -> clears detached
    assert.equal(
      resolveDetachedActiveOnListReplace("s1", [], s1, [s1, s2]),
      null
    );
  });
});

describe("workbench demoSearch — demo mode filtering & full-text search", () => {
  it("filters demo sessions by title, node_id, pending approvals, and pagination", () => {
    const ds = createDemoWorkbenchDataset();
    const pendingRes = filterDemoSessions(ds, { has_pending_approvals: true });
    assert.equal(pendingRes.total, 1);
    assert.equal(pendingRes.sessions[0].id, "sess_demo_db");

    const nodeRes = filterDemoSessions(ds, { node_id: "node_cache01" });
    assert.equal(nodeRes.total, 1);
    assert.equal(nodeRes.sessions[0].id, "sess_demo_redis");

    const page1 = filterDemoSessions(ds, { limit: 2, offset: 0 });
    assert.equal(page1.sessions.length, 2);
    assert.equal(page1.has_more, true);
    assert.equal(page1.total, 4);
  });

  it("searches demo dataset excluding system messages, stripping ANSI, and flattening hits", () => {
    const ds = createDemoWorkbenchDataset();

    // System divider text must NOT match
    const sysRes = searchDemoSessions(ds, { q: "已将节点 gw-01 加入本次排障" });
    assert.equal(sysRes.total_hits, 0);

    // 2-char CJK works
    const cjkRes = searchDemoSessions(ds, { q: "磁盘" });
    assert.ok(cjkRes.total_sessions >= 1);

    // Command & ANSI output search finds collapsed exec_demo_6 and strips ANSI
    const cmdRes = searchDemoSessions(ds, {
      q: "tcpdump",
      include_commands: true,
      include_output: true,
    });
    assert.equal(cmdRes.total_sessions, 1);
    const flat = flattenSearchGroups(cmdRes.items);
    assert.ok(flat.some((f) => f.hit.execution_id === "exec_demo_6"));

    const outRes = searchDemoSessions(ds, {
      q: "FATAL",
      include_output: true,
    });
    assert.ok(outRes.total_hits >= 1);
    for (const item of flattenSearchGroups(outRes.items)) {
      assert.equal(item.hit.snippet.includes("\x1b"), false);
    }
  });
});
