export type SessionTitleSourceValue = "default" | "auto" | "manual";

export interface SessionTitlePatchTarget {
  id: string;
  title: string;
  titleSource?: SessionTitleSourceValue;
  updatedAt: string;
}

export interface SessionTitleUpdatedInput {
  session_id?: string;
  title?: string;
  title_source?: SessionTitleSourceValue;
  updated_at?: string;
  timestamp?: string;
}

/**
 * Immutably patches a matching session's title in-place without reordering the
 * session list or disrupting sidebar scroll position. Returns the original array
 * reference when no change is needed.
 */
export function applySessionTitleUpdate<T extends SessionTitlePatchTarget>(
  sessions: T[],
  event: SessionTitleUpdatedInput
): T[] {
  const sessionId = event.session_id?.trim();
  const nextTitle = event.title?.trim();
  if (!sessionId || !nextTitle) {
    return sessions;
  }

  let changed = false;
  const next = sessions.map((session) => {
    if (session.id !== sessionId) {
      return session;
    }
    const nextSource = event.title_source ?? session.titleSource;
    const nextUpdatedAt = event.updated_at || event.timestamp || session.updatedAt;
    if (
      session.title === nextTitle &&
      session.titleSource === nextSource &&
      session.updatedAt === nextUpdatedAt
    ) {
      return session;
    }
    changed = true;
    return {
      ...session,
      title: nextTitle,
      titleSource: nextSource,
      updatedAt: nextUpdatedAt,
    };
  });

  return changed ? next : sessions;
}

export interface TitleDraftSyncInput {
  currentDraft: string;
  incomingTitle: string;
  isEditing: boolean;
  sessionChanged: boolean;
}

export interface TitleDraftSyncResult {
  nextDraft: string;
  nextEditing: boolean;
}

/**
 * Synchronizes an inline title input draft when session metadata updates arrive.
 * While the user is actively editing the SAME session's title, incoming SSE title
 * updates must never overwrite their in-progress draft text.
 */
export function resolveTitleDraftSync(
  input: TitleDraftSyncInput
): TitleDraftSyncResult {
  if (input.sessionChanged) {
    return {
      nextDraft: input.incomingTitle,
      nextEditing: false,
    };
  }
  if (input.isEditing) {
    return {
      nextDraft: input.currentDraft,
      nextEditing: true,
    };
  }
  return {
    nextDraft: input.incomingTitle,
    nextEditing: false,
  };
}

const TITLE_SOURCE_RANK: Record<SessionTitleSourceValue, number> = {
  default: 0,
  auto: 1,
  manual: 2,
};

/**
 * Prevents a stale in-flight GET /sessions/{id} response (e.g. triggered right
 * at run_completed) from regressing a newer auto/manual title delivered via SSE.
 */
export function mergeLoadedSessionTitle<T extends SessionTitlePatchTarget>(
  prev: T,
  loaded: T
): T {
  const prevRank = prev.titleSource ? TITLE_SOURCE_RANK[prev.titleSource] : 0;
  const loadedRank = loaded.titleSource
    ? TITLE_SOURCE_RANK[loaded.titleSource]
    : 0;
  if (prevRank > loadedRank) {
    return {
      ...loaded,
      title: prev.title,
      titleSource: prev.titleSource,
    };
  }
  return loaded;
}

/**
 * Merges a freshly fetched session list with existing client-side session
 * entries so an in-flight GET /sessions response never regresses a newer
 * auto/manual title already delivered over SSE.
 */
export function mergeLoadedSessionListTitles<T extends SessionTitlePatchTarget>(
  prev: readonly T[],
  loaded: readonly T[]
): T[] {
  if (prev.length === 0 || loaded.length === 0) {
    return [...loaded];
  }
  const prevById = new Map<string, T>();
  for (const item of prev) {
    prevById.set(item.id, item);
  }
  return loaded.map((item) => {
    const existing = prevById.get(item.id);
    return existing ? mergeLoadedSessionTitle(existing, item) : item;
  });
}

const DEFAULT_SESSION_TITLE = "新排障会话";

/**
 * Reports whether any session in the sidebar still holds the default placeholder
 * title, indicating an asynchronous auto-title update could have been missed
 * across an SSE reconnect or session switch gap.
 */
export function hasDefaultTitledSession(
  sessions: ReadonlyArray<Pick<SessionTitlePatchTarget, "title" | "titleSource">>
): boolean {
  return sessions.some(
    (s) =>
      s.titleSource === "default" ||
      (!s.titleSource && s.title.trim() === DEFAULT_SESSION_TITLE)
  );
}

