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
  force?: boolean;
  updated_at?: string;
  timestamp?: string;
}

const TITLE_SOURCE_RANK: Record<SessionTitleSourceValue, number> = {
  default: 0,
  auto: 1,
  manual: 2,
};

function titleSourceRank(source?: SessionTitleSourceValue): number {
  return source ? (TITLE_SOURCE_RANK[source] ?? 0) : 0;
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
    if (event.force) {
      const incomingUpdatedAtRaw =
        event.updated_at?.trim() || event.timestamp?.trim();
      if (incomingUpdatedAtRaw && session.updatedAt) {
        const incomingMs = Date.parse(incomingUpdatedAtRaw);
        const currentMs = Date.parse(session.updatedAt);
        if (
          Number.isFinite(incomingMs) &&
          Number.isFinite(currentMs) &&
          incomingMs < currentMs
        ) {
          return session;
        }
      }
    } else if (
      event.title_source &&
      session.titleSource &&
      titleSourceRank(session.titleSource) > titleSourceRank(event.title_source)
    ) {
      return session;
    }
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

/**
 * Prevents a stale in-flight GET /sessions/{id} response (e.g. triggered right
 * at run_completed) from regressing a newer auto/manual title delivered via SSE.
 */
export function mergeLoadedSessionTitle<T extends SessionTitlePatchTarget>(
  prev: T,
  loaded: T
): T {
  const prevRank = titleSourceRank(prev.titleSource);
  const loadedRank = titleSourceRank(loaded.titleSource);
  if (prevRank > loadedRank) {
    // Allow an explicit server-side AI rename (manual -> auto with a strictly newer
    // updated_at timestamp) to take precedence over an older client manual snapshot.
    if (prev.titleSource === "manual" && loaded.titleSource === "auto") {
      const prevMs = Date.parse(prev.updatedAt || "");
      const loadedMs = Date.parse(loaded.updatedAt || "");
      if (Number.isFinite(prevMs) && Number.isFinite(loadedMs) && loadedMs > prevMs) {
        return loaded;
      }
    }
    return {
      ...loaded,
      title: prev.title,
      titleSource: prev.titleSource,
    };
  }
  return loaded;
}

/**
 * Applies any cached global SSE session_title_updated entry that outranks the
 * freshly loaded session snapshot (preventing lost updates when an SSE frame
 * arrived during bootstrap, filter reset, or while the session was detached).
 */
export function applyKnownSessionTitle<T extends SessionTitlePatchTarget>(
  session: T,
  knownTitles: Readonly<Record<string, SessionTitleUpdatedInput>> | null | undefined
): T {
  if (!knownTitles) return session;
  const cached = knownTitles[session.id];
  const cachedTitle = cached?.title?.trim();
  if (!cached || !cachedTitle) return session;
  const cachedRank = titleSourceRank(cached.title_source);
  const currentRank = titleSourceRank(session.titleSource);
  const cachedTs = Date.parse(cached.updated_at || cached.timestamp || "");
  const currentTs = Date.parse(session.updatedAt || "");
  const isForcedNewer =
    Boolean(cached.force) &&
    (!Number.isFinite(currentTs) ||
      (Number.isFinite(cachedTs) && cachedTs >= currentTs));
  if (cachedRank > currentRank || isForcedNewer) {
    return {
      ...session,
      title: cachedTitle,
      titleSource: cached.title_source ?? session.titleSource,
      updatedAt: cached.updated_at || cached.timestamp || session.updatedAt,
    };
  }
  return session;
}

/**
 * Merges a freshly fetched session list with existing client-side session
 * entries (plus optional detached active session and global SSE title cache)
 * so an in-flight GET /sessions response never regresses or drops a newer
 * auto/manual title already delivered over SSE.
 */
export function mergeLoadedSessionListTitles<T extends SessionTitlePatchTarget>(
  prev: readonly T[],
  loaded: readonly T[],
  options?: {
    extraExisting?: T | null;
    knownTitles?: Readonly<Record<string, SessionTitleUpdatedInput>> | null;
  }
): T[] {
  if (loaded.length === 0) {
    return [];
  }
  const prevById = new Map<string, T>();
  for (const item of prev) {
    prevById.set(item.id, item);
  }
  if (options?.extraExisting) {
    const existing = prevById.get(options.extraExisting.id);
    prevById.set(
      options.extraExisting.id,
      existing
        ? mergeLoadedSessionTitle(options.extraExisting, existing)
        : options.extraExisting
    );
  }
  return loaded.map((item) => {
    const existing = prevById.get(item.id);
    const merged = existing ? mergeLoadedSessionTitle(existing, item) : item;
    return applyKnownSessionTitle(merged, options?.knownTitles);
  });
}

const DEFAULT_SESSION_TITLE = "新排障会话";

/**
 * Reports whether a single session still holds the default placeholder title.
 */
export function isDefaultTitledSession(
  session: Pick<SessionTitlePatchTarget, "title" | "titleSource"> | null | undefined
): boolean {
  if (!session) return false;
  return (
    session.titleSource === "default" ||
    (!session.titleSource && session.title.trim() === DEFAULT_SESSION_TITLE)
  );
}

/**
 * Reports whether any session in the sidebar still holds the default placeholder
 * title, indicating an asynchronous auto-title update could have been missed
 * across an SSE reconnect or session switch gap.
 */
export function hasDefaultTitledSession(
  sessions: ReadonlyArray<Pick<SessionTitlePatchTarget, "title" | "titleSource">>
): boolean {
  return sessions.some((s) => isDefaultTitledSession(s));
}

export interface AutoTitleActionDeps {
  sessionId: string;
  inFlightIds: Set<string>;
  onLoadingChange: (sessionId: string, loading: boolean) => void;
  requestAutoTitle: (sessionId: string) => Promise<{
    id: string;
    title: string;
    title_source?: SessionTitleSourceValue;
    updated_at?: string;
  }>;
  onSuccess: (patch: SessionTitleUpdatedInput) => void;
  onError: (message: string) => void;
}

/**
 * Runs a per-session guarded explicit AI auto-rename request.
 * Prevents duplicate concurrent triggers for the same session, updates title on
 * success with force=true (allowing manual -> auto overwrite), and leaves the
 * original title completely untouched on failure while surfacing the error.
 */
export async function executeAutoTitleAction(
  deps: AutoTitleActionDeps
): Promise<boolean> {
  const sessionId = deps.sessionId.trim();
  if (!sessionId || deps.inFlightIds.has(sessionId)) {
    return false;
  }

  deps.inFlightIds.add(sessionId);
  deps.onLoadingChange(sessionId, true);
  try {
    const updated = await deps.requestAutoTitle(sessionId);
    const title = updated?.title?.trim();
    if (!updated?.id || !title) {
      deps.onError("AI 生成标题失败，请稍后重试");
      return false;
    }
    deps.onSuccess({
      session_id: updated.id,
      title,
      title_source: updated.title_source ?? "auto",
      force: true,
      updated_at: updated.updated_at,
    });
    return true;
  } catch (err) {
    const message =
      err instanceof Error && err.message.trim()
        ? err.message.trim()
        : "AI 自动重命名失败，请稍后重试";
    deps.onError(message);
    return false;
  } finally {
    deps.inFlightIds.delete(sessionId);
    deps.onLoadingChange(sessionId, false);
  }
}

