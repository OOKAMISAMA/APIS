import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applyCancelCardUpdate,
  applyCommandDoneCardUpdate,
  applyCommandStreamCardUpdate,
  computeCardElapsedMs,
  formatCardDuration,
  mergeLoadedToolCards,
  resolveInitialCardDurationMs,
  resolveRunningStartedAtMs,
  type ToolCardStatus,
} from "./timing.ts";

interface TestCard {
  taskId: string;
  sessionId: string;
  status: ToolCardStatus;
  exitCode?: number | null;
  startedAtMs?: number;
  durationMs: number;
  outputText: string;
  stderrText?: string;
  truncated: boolean;
  isPendingApproval: boolean;
}

function makeCard(overrides: Partial<TestCard> = {}): TestCard {
  return {
    taskId: "task_1",
    sessionId: "sess_1",
    status: "running",
    exitCode: null,
    startedAtMs: 1_700_000_000_000,
    durationMs: 0,
    outputText: "",
    truncated: false,
    isPendingApproval: false,
    ...overrides,
  };
}

describe("workbench command execution timing", () => {
  it("anchors running timer from server elapsed_ms regardless of client clock skew", () => {
    // Client clock is skewed +10 minutes ahead of server clock.
    const serverStarted = Date.parse("2026-12-10T08:00:00.000Z");
    const serverNow = serverStarted + 14_500;
    const skewedClientNow = serverNow + 10 * 60 * 1000;

    const anchor = resolveRunningStartedAtMs(
      {
        status: "running",
        created_at: "2026-12-10T07:59:00.000Z", // 60s earlier (e.g. L2 approval wait)
        started_at: new Date(serverStarted).toISOString(),
        elapsed_ms: 14_500,
        duration_ms: 0,
      },
      { nowMs: skewedClientNow, serverTimeMs: serverNow }
    );

    assert.equal(anchor, skewedClientNow - 14_500);

    // First-frame render calculation immediately reflects 14.5s (no 0.0s flash).
    const firstFrameMs = computeCardElapsedMs(
      { status: "running", startedAtMs: anchor, durationMs: 0 },
      skewedClientNow
    );
    assert.equal(firstFrameMs, 14_500);
    assert.equal(formatCardDuration(firstFrameMs), "14.5s");

    // 3 seconds later -> 17.5s
    assert.equal(
      formatCardDuration(
        computeCardElapsedMs(
          { status: "running", startedAtMs: anchor, durationMs: 0 },
          skewedClientNow + 3_000
        )
      ),
      "17.5s"
    );
  });

  it("uses server_time - started_at (not created_at) when elapsed_ms is absent, and clamps negative skew to 0", () => {
    const clientNow = 1_700_000_500_000;
    const anchor = resolveRunningStartedAtMs(
      {
        status: "running",
        created_at: "2026-12-10T08:00:00.000Z", // L2 created 30s earlier
        started_at: "2026-12-10T08:00:30.000Z", // started after approval
        duration_ms: 0,
      },
      {
        nowMs: clientNow,
        serverTimeMs: Date.parse("2026-12-10T08:00:38.200Z"),
      }
    );
    assert.equal(anchor, clientNow - 8_200);

    // Negative elapsed_ms is clamped to 0.
    const clampedAnchor = resolveRunningStartedAtMs(
      {
        status: "running",
        created_at: "2026-12-10T08:00:00.000Z",
        started_at: "2026-12-10T08:00:10.000Z",
        elapsed_ms: -2500,
        duration_ms: 0,
      },
      { nowMs: clientNow }
    );
    assert.equal(clampedAnchor, clientNow);
    assert.equal(
      resolveInitialCardDurationMs({
        status: "running",
        elapsed_ms: -2500,
        duration_ms: -10,
      }),
      0
    );
  });

  it("falls back to created_at for legacy running records without started_at or elapsed_ms", () => {
    const serverTime = Date.parse("2026-12-10T08:00:20.000Z");
    const clientNow = 1_700_000_900_000;
    const anchor = resolveRunningStartedAtMs(
      {
        status: "running",
        created_at: "2026-12-10T08:00:05.000Z",
        started_at: null,
        duration_ms: 0,
      },
      { nowMs: clientNow, serverTimeMs: serverTime }
    );
    assert.equal(anchor, clientNow - 15_000);
  });

  it("command_stream backfills startedAtMs with ?? only when missing and never overwrites existing anchor", () => {
    const append = (prev: string, chunk: string) => ({
      text: prev + chunk,
      truncated: false,
    });

    const existingStart = 1_700_000_000_000;
    const withExisting = makeCard({
      status: "running",
      startedAtMs: existingStart,
      outputText: "line1\n",
    });
    const afterStream1 = applyCommandStreamCardUpdate(
      withExisting,
      "line2\n",
      "stdout",
      append,
      existingStart + 9_500
    );
    assert.equal(afterStream1.startedAtMs, existingStart);
    assert.equal(afterStream1.outputText, "line1\nline2\n");

    const pendingMissingStart = makeCard({
      status: "pending",
      startedAtMs: undefined,
      outputText: "",
    });
    const afterStream2 = applyCommandStreamCardUpdate(
      pendingMissingStart,
      "stderr err\n",
      "stderr",
      append,
      1_700_000_050_000
    );
    assert.equal(afterStream2.status, "running");
    assert.equal(afterStream2.startedAtMs, 1_700_000_050_000);
    assert.equal(afterStream2.stderrText, "stderr err\n");
  });

  it("freezes duration on manual cancel and command_done (canceled/timeout/disconnected)", () => {
    const start = 1_700_000_000_000;
    const runningCard = makeCard({
      status: "running",
      startedAtMs: start,
      durationMs: 0,
    });

    const canceled = applyCancelCardUpdate(
      runningCard,
      "[用户已手动中止该命令]",
      start + 6_300
    );
    assert.equal(canceled.status, "canceled");
    assert.equal(canceled.durationMs, 6_300);
    // Elapsed time stays frozen even 20 seconds later.
    assert.equal(computeCardElapsedMs(canceled, start + 26_300), 6_300);
    assert.equal(formatCardDuration(computeCardElapsedMs(canceled, start + 26_300)), "6.3s");

    // Authoritative server command_done updates frozen duration and keeps canceled status.
    const doneCanceled = applyCommandDoneCardUpdate(
      canceled,
      { status: "canceled", duration_ms: 6_410 },
      start + 6_500
    );
    assert.equal(doneCanceled.status, "canceled");
    assert.equal(doneCanceled.durationMs, 6_410);

    // Timeout freezes at server duration_ms.
    const doneTimeout = applyCommandDoneCardUpdate(
      runningCard,
      { status: "timeout", exit_code: -1, duration_ms: 30_000 },
      start + 30_500
    );
    assert.equal(doneTimeout.status, "timeout");
    assert.equal(doneTimeout.durationMs, 30_000);

    // Fallback when event omits duration_ms computes non-negative elapsed from startedAtMs.
    const doneFallback = applyCommandDoneCardUpdate(
      runningCard,
      { status: "connection_lost" },
      start + 8_100
    );
    assert.equal(doneFallback.status, "disconnected");
    assert.equal(doneFallback.durationMs, 8_100);
  });

  it("mergeLoadedToolCards never regresses SSE terminal cards back to running/pending and preserves in-flight SSE cards", () => {
    const reqStart = 1_700_000_100_000;
    const sseMutations = new Map<string, number>([
      ["task_done_via_sse", reqStart + 50],
      ["task_new_via_sse", reqStart + 80],
    ]);

    const prevCards: TestCard[] = [
      makeCard({
        taskId: "task_done_via_sse",
        sessionId: "sess_1",
        status: "canceled",
        durationMs: 7_200,
        outputText: "partial\n[用户已手动中止该命令]",
      }),
      makeCard({
        taskId: "task_still_running",
        sessionId: "sess_1",
        status: "running",
        startedAtMs: reqStart - 10_000,
        outputText: "live chunk 1\nlive chunk 2\n",
      }),
      makeCard({
        taskId: "task_new_via_sse",
        sessionId: "sess_1",
        status: "running",
        startedAtMs: reqStart + 80,
        outputText: "brand new",
      }),
    ];

    // Stale HTTP response still thinks task_done_via_sse is running and doesn't have task_new_via_sse yet.
    const loadedCards: TestCard[] = [
      makeCard({
        taskId: "task_done_via_sse",
        sessionId: "sess_1",
        status: "running",
        startedAtMs: reqStart - 7_000,
        durationMs: 7_000,
        outputText: "",
      }),
      makeCard({
        taskId: "task_still_running",
        sessionId: "sess_1",
        status: "running",
        startedAtMs: reqStart - 10_200,
        durationMs: 10_200,
        outputText: "",
      }),
    ];

    const merged = mergeLoadedToolCards(prevCards, loadedCards, "sess_1", {
      requestStartedAtMs: reqStart,
      sseMutationTimeByTaskId: sseMutations,
    });

    assert.equal(merged.length, 3);

    // Terminal SSE card MUST NOT regress to running.
    const doneCard = merged.find((c) => c.taskId === "task_done_via_sse");
    assert.equal(doneCard?.status, "canceled");
    assert.equal(doneCard?.durationMs, 7_200);

    // Running card keeps authoritative server anchor AND richer live streamed output.
    const runningCard = merged.find((c) => c.taskId === "task_still_running");
    assert.equal(runningCard?.status, "running");
    assert.equal(runningCard?.startedAtMs, reqStart - 10_200);
    assert.equal(runningCard?.outputText, "live chunk 1\nlive chunk 2\n");

    // Newly created in-flight SSE card is preserved.
    const newCard = merged.find((c) => c.taskId === "task_new_via_sse");
    assert.equal(newCard?.status, "running");
    assert.equal(newCard?.outputText, "brand new");

    // Switching to another session replaces cards cleanly without leaking sess_1 cards.
    const sess2Loaded = [
      makeCard({
        taskId: "task_sess2",
        sessionId: "sess_2",
        status: "success",
        durationMs: 500,
      }),
    ];
    const switched = mergeLoadedToolCards(prevCards, sess2Loaded, "sess_2", {
      requestStartedAtMs: reqStart,
      sseMutationTimeByTaskId: sseMutations,
    });
    assert.equal(switched.length, 1);
    assert.equal(switched[0].taskId, "task_sess2");
  });

  it("preserves independent running anchors across >=4 concurrent cards and formats >=60s durations", () => {
    const now = 1_700_000_200_000;
    const elapsedInputs = [3_200, 12_800, 65_000, 125_400];
    const anchors = elapsedInputs.map((elapsed) =>
      resolveRunningStartedAtMs(
        {
          status: "running",
          elapsed_ms: elapsed,
          duration_ms: 0,
          created_at: new Date(now - 300_000).toISOString(),
          started_at: new Date(now - elapsed).toISOString(),
        },
        { nowMs: now }
      )
    );

    // Simulate collapse + 4s wait + re-expand first-frame render for all 4 cards.
    const later = now + 4_000;
    const formatted = anchors.map((startedAtMs) =>
      formatCardDuration(
        computeCardElapsedMs(
          { status: "running", startedAtMs, durationMs: 0 },
          later
        )
      )
    );
    assert.deepEqual(formatted, ["7.2s", "16.8s", "1m9s", "2m9s"]);

    // Negative / NaN / 0 clamp safely to 0.0s.
    assert.equal(formatCardDuration(-500), "0.0s");
    assert.equal(formatCardDuration(Number.NaN), "0.0s");
    assert.equal(formatCardDuration(0), "0.0s");
  });

  it("mergeLoadedToolCards never regresses running->pending or success/timeout/failed->running", () => {
    const prevCards: TestCard[] = [
      makeCard({ taskId: "t_run", status: "running", startedAtMs: 1000 }),
      makeCard({ taskId: "t_ok", status: "success", exitCode: 0, durationMs: 420 }),
      makeCard({ taskId: "t_to", status: "timeout", exitCode: -1, durationMs: 30_000 }),
      makeCard({ taskId: "t_fail", status: "failed", exitCode: 2, durationMs: 890 }),
    ];
    const staleLoaded: TestCard[] = [
      makeCard({ taskId: "t_run", status: "pending", isPendingApproval: true }),
      makeCard({ taskId: "t_ok", status: "running", startedAtMs: 500 }),
      makeCard({ taskId: "t_to", status: "running", startedAtMs: 500 }),
      makeCard({ taskId: "t_fail", status: "running", startedAtMs: 500 }),
    ];

    const merged = mergeLoadedToolCards(prevCards, staleLoaded, "sess_1");
    assert.equal(merged.find((c) => c.taskId === "t_run")?.status, "running");
    assert.equal(merged.find((c) => c.taskId === "t_ok")?.status, "success");
    assert.equal(merged.find((c) => c.taskId === "t_to")?.status, "timeout");
    assert.equal(merged.find((c) => c.taskId === "t_fail")?.status, "failed");
  });
});
