import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  createSessionListFetchCoordinator,
  type SessionListLoadingFlags,
} from "./sessionListFetch.ts";

describe("sessionListFetch coordinator (L-07) — silent SSE resync vs loading flags", () => {
  it("resets sessionsLoadingList to false when silent SSE resync aborts an in-flight user filter request", () => {
    const snapshots: SessionListLoadingFlags[] = [];
    const coord = createSessionListFetchCoordinator((f) => snapshots.push({ ...f }));

    // 1. User triggers normal filter request (silent=false, append=false)
    const userReq = coord.begin({ append: false, silent: false });
    assert.deepEqual(coord.getState(), { loadingList: true, loadingMore: false });
    assert.equal(coord.canLoadMore(true), false);

    // 2. While userReq is in-flight, SSE resync fires silent=true refresh
    const silentReq = coord.begin({ append: false, silent: true });
    assert.equal(userReq.controller.signal.aborted, true);
    assert.equal(coord.isLatest(userReq.seq), false);
    assert.equal(coord.isLatest(silentReq.seq), true);

    // 3. Aborted userReq enters finally (seq mismatch -> must not clobber)
    coord.finish(userReq.seq, userReq.controller);

    // 4. silentReq finishes (success or error) -> MUST reset both loading flags to false
    coord.finish(silentReq.seq, silentReq.controller);
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: false });
    assert.equal(coord.canLoadMore(true), true);
    assert.ok(snapshots.length >= 2);
  });

  it("resets sessionsLoadingMore to false when silent SSE resync aborts in-flight loadMoreSessions and allows subsequent loadMore", () => {
    const coord = createSessionListFetchCoordinator();

    // 1. User clicks "加载更多" (append=true, silent=false)
    const loadMoreReq = coord.begin({ append: true, silent: false });
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: true });
    assert.equal(coord.canLoadMore(true), false);

    // 2. SSE resync arrives with silent=true and aborts loadMoreReq
    const resyncReq = coord.begin({ append: false, silent: true });
    assert.equal(loadMoreReq.controller.signal.aborted, true);

    // 3. Aborted loadMoreReq settles first, then resyncReq settles
    coord.finish(loadMoreReq.seq, loadMoreReq.controller);
    coord.finish(resyncReq.seq, resyncReq.controller);

    // 4. Both flags MUST be false so subsequent loadMoreSessions is never wedged
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: false });
    assert.equal(coord.canLoadMore(true), true);

    // 5. Subsequent loadMoreSessions executes cleanly
    const nextLoadMore = coord.begin({ append: true, silent: false });
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: true });
    coord.finish(nextLoadMore.seq, nextLoadMore.controller);
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: false });
    assert.equal(coord.canLoadMore(true), true);
  });

  it("does not flash loading flags on standalone silent refresh and does not clobber a newer user loadMore request", () => {
    const changes: SessionListLoadingFlags[] = [];
    const coord = createSessionListFetchCoordinator((f) => changes.push({ ...f }));

    // Standalone silent refresh never turns loading on
    const silent1 = coord.begin({ append: false, silent: true });
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: false });
    coord.finish(silent1.seq, silent1.controller);
    assert.equal(changes.length, 0);

    // Silent refresh in-flight when user clicks loadMoreSessions -> silent's finally must NOT clear loadingMore
    const silent2 = coord.begin({ append: false, silent: true });
    const userLoadMore = coord.begin({ append: true, silent: false });
    assert.equal(silent2.controller.signal.aborted, true);
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: true });

    // Aborted silent2 settles -> must leave loadingMore === true intact!
    coord.finish(silent2.seq, silent2.controller);
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: true });

    // userLoadMore finishes -> resets to false
    coord.finish(userLoadMore.seq, userLoadMore.controller);
    assert.deepEqual(coord.getState(), { loadingList: false, loadingMore: false });
  });
});
