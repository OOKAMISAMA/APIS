import type {
  SessionSearchGroupDTO,
  SessionSearchHitDTO,
  SnippetSegmentDTO,
} from "@/lib/api";
import type {
  DeepLinkTarget,
  SessionListFilterState,
  SessionTimePreset,
} from "@/pages/workbench/types";

export const DEFAULT_SESSION_LIST_FILTERS: SessionListFilterState = {
  q: "",
  nodeId: "",
  timePreset: "all",
  customFrom: "",
  customTo: "",
  onlyPendingApprovals: false,
};

export interface ParsedWorkbenchDeepLink {
  sessionId: string | null;
  target:
    | { kind: "message"; messageId: string }
    | { kind: "execution"; executionId: string }
    | null;
}

/**
 * Parses `/workbench` query parameters into session & deep-link target.
 * When both `msg` and `exec` appear, `exec` takes precedence as it is strictly
 * more specific.
 */
export function parseDeepLinkFromSearchParams(
  params: URLSearchParams
): ParsedWorkbenchDeepLink {
  const sessionId = params.get("session")?.trim() || null;
  const execId = params.get("exec")?.trim() || null;
  const msgId = params.get("msg")?.trim() || null;

  if (execId) {
    return {
      sessionId,
      target: { kind: "execution", executionId: execId },
    };
  }
  if (msgId) {
    return {
      sessionId,
      target: { kind: "message", messageId: msgId },
    };
  }
  return { sessionId, target: null };
}

/**
 * Converts a URL-parsed deep link into an executable DeepLinkTarget.
 * Direct `?exec=` URLs and Back/Forward history jumps expand long command output
 * by default so the targeted execution evidence is immediately visible.
 */
export function createDeepLinkTargetFromParsed(
  sessionId: string,
  target: ParsedWorkbenchDeepLink["target"],
  nonce: number
): DeepLinkTarget | null {
  if (!target) return null;
  if (target.kind === "execution") {
    return {
      kind: "execution",
      sessionId,
      executionId: target.executionId,
      expandOutput: true,
      nonce,
    };
  }
  return {
    kind: "message",
    sessionId,
    messageId: target.messageId,
    nonce,
  };
}

/**
 * Preserves the currently active session snapshot as `detachedActiveSession` when
 * a filtered sidebar replacement omits it (e.g. "only pending approvals" returning 0),
 * and clears `detachedActiveSession` once the active session reappears in the list.
 */
export function resolveDetachedActiveOnListReplace<T extends { id: string }>(
  activeSessionId: string | null,
  prevSessions: ReadonlyArray<T>,
  prevDetached: T | null,
  nextSessions: ReadonlyArray<T>
): T | null {
  if (!activeSessionId) {
    return null;
  }
  if (nextSessions.some((s) => s.id === activeSessionId)) {
    return null;
  }
  return (
    prevSessions.find((s) => s.id === activeSessionId) ??
    (prevDetached && prevDetached.id === activeSessionId ? prevDetached : null)
  );
}

/**
 * Builds updated URLSearchParams while preserving unrelated flags (`demo`, `node`).
 */
export function buildWorkbenchSearchParams(
  current: URLSearchParams,
  next: {
    sessionId: string | null;
    msgId?: string | null;
    execId?: string | null;
  }
): URLSearchParams {
  const out = new URLSearchParams(current);
  if (next.sessionId) {
    out.set("session", next.sessionId);
  } else {
    out.delete("session");
  }
  out.delete("msg");
  out.delete("exec");
  if (next.execId) {
    out.set("exec", next.execId);
  } else if (next.msgId) {
    out.set("msg", next.msgId);
  }
  return out;
}

/**
 * Resolves a sidebar/modal time preset or custom YYYY-MM-DD range into inclusive
 * UTC ISO timestamps suitable for `from` / `to` query parameters.
 */
export function resolveTimePresetRange(
  preset: SessionTimePreset,
  customFrom?: string,
  customTo?: string,
  now: Date = new Date()
): { from?: string; to?: string } {
  if (preset === "all") {
    return {};
  }
  const startOfToday = new Date(
    now.getFullYear(),
    now.getMonth(),
    now.getDate(),
    0,
    0,
    0,
    0
  );
  if (preset === "today") {
    return { from: startOfToday.toISOString() };
  }
  if (preset === "7d") {
    const d = new Date(startOfToday.getTime() - 6 * 24 * 60 * 60 * 1000);
    return { from: d.toISOString() };
  }
  if (preset === "30d") {
    const d = new Date(startOfToday.getTime() - 29 * 24 * 60 * 60 * 1000);
    return { from: d.toISOString() };
  }

  // Custom date range (YYYY-MM-DD in local timezone)
  const parseLocalDate = (raw?: string, endOfDay = false): string | undefined => {
    const trimmed = raw?.trim();
    if (!trimmed) return undefined;
    const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(trimmed);
    if (!match) return undefined;
    const year = Number(match[1]);
    const month = Number(match[2]) - 1;
    const day = Number(match[3]);
    const dt = endOfDay
      ? new Date(year, month, day, 23, 59, 59, 999)
      : new Date(year, month, day, 0, 0, 0, 0);
    if (Number.isNaN(dt.getTime())) return undefined;
    return dt.toISOString();
  };

  const from = parseLocalDate(customFrom, false);
  const to = parseLocalDate(customTo, true);
  if (from && to && Date.parse(from) > Date.parse(to)) {
    return { from: to, to: from };
  }
  return { from, to };
}

export function countActiveSessionFilters(
  filters: SessionListFilterState
): number {
  let count = 0;
  if (filters.q.trim()) count += 1;
  if (filters.nodeId.trim()) count += 1;
  if (filters.timePreset !== "all") {
    if (
      filters.timePreset !== "custom" ||
      filters.customFrom.trim() ||
      filters.customTo.trim()
    ) {
      count += 1;
    }
  }
  if (filters.onlyPendingApprovals) count += 1;
  return count;
}

/**
 * Appends paginated sessions while deduplicating by `id` so concurrent external
 * session creations never produce duplicate React keys.
 */
export function mergeUniqueSessions<T extends { id: string }>(
  prev: ReadonlyArray<T>,
  incoming: ReadonlyArray<T>
): T[] {
  if (incoming.length === 0) return [...prev];
  const seen = new Set(prev.map((s) => s.id));
  const merged = [...prev];
  for (const item of incoming) {
    if (!seen.has(item.id)) {
      seen.add(item.id);
      merged.push(item);
    }
  }
  return merged;
}

/**
 * Promotes a session (typically a `detachedActiveSession` that became active
 * after receiving/sending a new message) to the top of the unfiltered sidebar
 * list, deduplicating by `id`.
 */
export function promoteSessionToTop<T extends { id: string }>(
  sessions: ReadonlyArray<T>,
  target: T
): { next: T[]; added: boolean } {
  const existed = sessions.some((s) => s.id === target.id);
  const rest = sessions.filter((s) => s.id !== target.id);
  return {
    next: [target, ...rest],
    added: !existed,
  };
}

export interface FlatSearchHitItem {
  flatIndex: number;
  groupIndex: number;
  hitIndex: number;
  group: SessionSearchGroupDTO;
  hit: SessionSearchHitDTO;
  key: string;
}

/**
 * Flattens grouped search hits into a linear navigable array for keyboard
 * Up/Down/Enter navigation in SessionSearchModal.
 */
export function flattenSearchGroups(
  groups: ReadonlyArray<SessionSearchGroupDTO>
): FlatSearchHitItem[] {
  const flat: FlatSearchHitItem[] = [];
  for (let gi = 0; gi < groups.length; gi += 1) {
    const group = groups[gi];
    for (let hi = 0; hi < group.matches.length; hi += 1) {
      const hit = group.matches[hi];
      flat.push({
        flatIndex: flat.length,
        groupIndex: gi,
        hitIndex: hi,
        group,
        hit,
        key: `${group.session_id}:${hit.match_type}:${hit.message_id ?? hit.execution_id ?? "title"}:${hi}`,
      });
    }
  }
  return flat;
}

export interface SearchSummaryCounts {
  sessionsLabel: string;
  hitsLabel: string;
  isApproximate: boolean;
}

/**
 * Formats search header summary counts, appending `+` when either hot-text
 * candidates or output scans hit their safety cap.
 */
export function formatSearchSummaryCounts(input: {
  totalSessions: number;
  totalHits: number;
  candidatesCapped?: boolean;
  outputScanTruncated?: boolean;
}): SearchSummaryCounts {
  const isApproximate = Boolean(
    input.candidatesCapped || input.outputScanTruncated
  );
  const suffix = isApproximate ? "+" : "";
  return {
    sessionsLabel: `${input.totalSessions}${suffix}`,
    hitsLabel: `${input.totalHits}${suffix}`,
    isApproximate,
  };
}

// eslint-disable-next-line no-control-regex
const ANSI_ESCAPE_RE = /\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]/g;

export function stripAnsiText(raw: string): string {
  if (!raw) return "";
  return raw.replace(ANSI_ESCAPE_RE, "");
}

export function parseSearchTerms(raw: string): string[] {
  const parts = raw
    .trim()
    .split(/\s+/)
    .filter((p) => p.length > 0);
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of parts) {
    const key = part.toLowerCase();
    if (!seen.has(key)) {
      seen.add(key);
      out.push(part);
    }
  }
  return out;
}

/**
 * Code-point safe snippet extraction & highlight segment builder (used by demo
 * search and client-side utilities; strictly avoids HTML strings / surrogate splits).
 */
export function buildSnippetSegments(
  raw: string,
  terms: ReadonlyArray<string>,
  maxCodePoints = 160,
  leadCodePoints = 45
): { snippet: string; segments: SnippetSegmentDTO[] } {
  const normalized = raw.replace(/\s+/g, " ").trim();
  if (!normalized) {
    return { snippet: "", segments: [] };
  }

  const chars = Array.from(normalized);
  const lowerChars = chars.map((c) => c.toLowerCase());
  const lowerTerms = terms
    .map((t) => Array.from(t.replace(/\s+/g, " ").trim().toLowerCase()))
    .filter((arr) => arr.length > 0);

  const spans: Array<{ start: number; end: number }> = [];
  for (const lt of lowerTerms) {
    const tLen = lt.length;
    if (tLen > lowerChars.length) continue;
    for (let i = 0; i <= lowerChars.length - tLen; i += 1) {
      let ok = true;
      for (let j = 0; j < tLen; j += 1) {
        if (lowerChars[i + j] !== lt[j]) {
          ok = false;
          break;
        }
      }
      if (ok) {
        spans.push({ start: i, end: i + tLen });
        i += tLen - 1;
      }
    }
  }

  const merged: Array<{ start: number; end: number }> = [];
  if (spans.length > 0) {
    spans.sort((a, b) => a.start - b.start || b.end - a.end);
    let curr = { ...spans[0] };
    for (let i = 1; i < spans.length; i += 1) {
      const sp = spans[i];
      if (sp.start <= curr.end) {
        if (sp.end > curr.end) curr.end = sp.end;
      } else {
        merged.push(curr);
        curr = { ...sp };
      }
    }
    merged.push(curr);
  }

  let winStart = 0;
  let winEnd = chars.length;
  if (chars.length > maxCodePoints) {
    const firstStart = merged.length > 0 ? merged[0].start : 0;
    winStart = Math.max(0, firstStart - leadCodePoints);
    winEnd = winStart + maxCodePoints;
    if (winEnd > chars.length) {
      winEnd = chars.length;
      winStart = Math.max(0, winEnd - maxCodePoints);
    }
  }

  const segments: SnippetSegmentDTO[] = [];
  const pushSeg = (text: string, match: boolean) => {
    if (!text) return;
    if (segments.length > 0 && segments[segments.length - 1].match === match) {
      segments[segments.length - 1].text += text;
      return;
    }
    segments.push({ text, match });
  };

  if (winStart > 0) pushSeg("…", false);
  let cursor = winStart;
  for (const sp of merged) {
    if (sp.end <= winStart) continue;
    if (sp.start >= winEnd) break;
    const s = Math.max(cursor, sp.start);
    const e = Math.min(winEnd, sp.end);
    if (s > cursor) pushSeg(chars.slice(cursor, s).join(""), false);
    if (e > s) {
      pushSeg(chars.slice(s, e).join(""), true);
      cursor = e;
    }
  }
  if (cursor < winEnd) pushSeg(chars.slice(cursor, winEnd).join(""), false);
  if (winEnd < chars.length) pushSeg("…", false);

  return {
    snippet: segments.map((s) => s.text).join(""),
    segments,
  };
}
