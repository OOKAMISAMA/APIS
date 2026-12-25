/**
 * Pure request-sequencing & loading-flag coordinator for `fetchSessionsPage` (L-07).
 *
 * Guarantees:
 * 1. `silent: true` requests never flash loading indicators to `true` on start.
 * 2. When a `silent: true` SSE resync aborts an in-flight user filter or
 *    `loadMore` request, the latest request's `finally` (matching `seq === currentSeq`)
 *    unconditionally resets both `loadingList` and `loadingMore` to `false` so
 *    pagination (`loadMoreSessions`) can never wedge permanently.
 * 3. If a newer user request (`loadMore` or filter) supersedes an in-flight
 *    `silent: true` request, the older silent request's `finally` sees a
 *    mismatched `seq` and never clobbers the active `loadMore` loading state.
 *
 * Kept free of Vite path aliases so Node's native test runner (`node --test`)
 * executes unit tests directly.
 */

export interface SessionListLoadingFlags {
  loadingList: boolean;
  loadingMore: boolean;
}

export interface SessionListFetchRequestOptions {
  append?: boolean;
  silent?: boolean;
}

export interface SessionListFetchCoordinator {
  begin: (options?: SessionListFetchRequestOptions) => {
    seq: number;
    controller: AbortController;
  };
  isLatest: (seq: number) => boolean;
  finish: (seq: number, controller: AbortController) => void;
  abortAll: () => void;
  canLoadMore: (hasMore: boolean) => boolean;
  getState: () => SessionListLoadingFlags;
}

export function createSessionListFetchCoordinator(
  onLoadingChange?: (flags: SessionListLoadingFlags) => void
): SessionListFetchCoordinator {
  let seqCounter = 0;
  let activeController: AbortController | null = null;
  let flags: SessionListLoadingFlags = {
    loadingList: false,
    loadingMore: false,
  };

  const emit = (next: SessionListLoadingFlags) => {
    if (
      next.loadingList === flags.loadingList &&
      next.loadingMore === flags.loadingMore
    ) {
      return;
    }
    flags = next;
    onLoadingChange?.(flags);
  };

  return {
    begin(options) {
      const append = Boolean(options?.append);
      const silent = Boolean(options?.silent);

      activeController?.abort();
      const controller = new AbortController();
      activeController = controller;
      seqCounter += 1;
      const seq = seqCounter;

      if (!silent) {
        emit({
          loadingList: append ? flags.loadingList : true,
          loadingMore: append ? true : flags.loadingMore,
        });
      }

      return { seq, controller };
    },

    isLatest(seq) {
      return seq === seqCounter;
    },

    finish(seq, controller) {
      if (activeController === controller) {
        activeController = null;
      }
      // L-07: Always reconcile loading flags when the latest sequence finishes
      // (including silent SSE resyncs that aborted an earlier user request),
      // while leaving a newer superseded request's loading flags untouched.
      if (seq === seqCounter) {
        emit({ loadingList: false, loadingMore: false });
      }
    },

    abortAll() {
      seqCounter += 1;
      activeController?.abort();
      activeController = null;
      emit({ loadingList: false, loadingMore: false });
    },

    canLoadMore(hasMore) {
      return hasMore && !flags.loadingList && !flags.loadingMore;
    },

    getState() {
      return { ...flags };
    },
  };
}
