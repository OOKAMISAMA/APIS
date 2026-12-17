import type {
  CommandExecutionDTO,
  ListSessionsQuery,
  ListSessionsResponse,
  MessageDTO,
  SearchMatchType,
  SessionDTO,
  SessionSearchGroupDTO,
  SessionSearchHitDTO,
  SessionSearchQuery,
  SessionSearchResponse,
} from "@/lib/api";
import type { DemoWorkbenchDataset } from "@/pages/workbench/demoFixtures";
import {
  buildSnippetSegments,
  parseSearchTerms,
  stripAnsiText,
} from "./searchHelpers.ts";
import type {
  ToolCardItem,
  WorkbenchMessageItem,
  WorkbenchSessionItem,
} from "@/pages/workbench/types";

export interface DemoLiveOverlay {
  sessions?: ReadonlyArray<WorkbenchSessionItem>;
  activeSessionId?: string | null;
  activeMessages?: ReadonlyArray<WorkbenchMessageItem>;
  activeToolCards?: ReadonlyArray<ToolCardItem>;
}

function containsAllTerms(text: string, terms: ReadonlyArray<string>): boolean {
  if (terms.length === 0) return false;
  const lower = text.toLowerCase();
  return terms.every((t) => lower.includes(t.toLowerCase()));
}

function classifyDemoCommandMatch(
  orig: string,
  finalCmd: string,
  terms: ReadonlyArray<string>
): { matched: boolean; field: "original" | "final" | "both"; text: string } {
  if (finalCmd && orig && finalCmd !== orig) {
    const origOk = containsAllTerms(orig, terms);
    const finalOk = containsAllTerms(finalCmd, terms);
    if (origOk && finalOk) return { matched: true, field: "both", text: finalCmd };
    if (finalOk) return { matched: true, field: "final", text: finalCmd };
    if (origOk) return { matched: true, field: "original", text: orig };
    const combined = `${orig}\n${finalCmd}`;
    if (containsAllTerms(combined, terms)) {
      return { matched: true, field: "both", text: combined };
    }
    return { matched: false, field: "final", text: "" };
  }
  if (finalCmd && containsAllTerms(finalCmd, terms)) {
    return { matched: true, field: "final", text: finalCmd };
  }
  if (orig && containsAllTerms(orig, terms)) {
    return { matched: true, field: "original", text: orig };
  }
  return { matched: false, field: "final", text: "" };
}

function mergeDemoSessionList(
  dataset: DemoWorkbenchDataset,
  overlay?: DemoLiveOverlay
): SessionDTO[] {
  if (overlay?.sessions) {
    return overlay.sessions.map((s) => {
      const base = dataset.sessions.find((d) => d.id === s.id);
      return {
        ...(base ?? {}),
        id: s.id,
        title: s.title,
        title_source: s.titleSource,
        llm_provider_id: s.llmProviderId,
        auto_mode_until: s.autoModeUntil,
        created_at: s.createdAt,
        updated_at: s.updatedAt,
        pending_approvals_count: s.pendingApprovalsCount,
        nodes: dataset.sessionNodesBySession[s.id] ?? base?.nodes ?? [],
      };
    });
  }
  return dataset.sessions.map((s) => ({
    ...s,
    nodes: dataset.sessionNodesBySession[s.id] ?? s.nodes ?? [],
  }));
}

export function filterDemoSessions(
  dataset: DemoWorkbenchDataset,
  query: ListSessionsQuery = {},
  overlay?: DemoLiveOverlay
): ListSessionsResponse {
  const terms = parseSearchTerms(query.q ?? "");
  const fromMs = query.from ? Date.parse(query.from) : Number.NaN;
  const toMs = query.to ? Date.parse(query.to) : Number.NaN;
  const nodeId = query.node_id?.trim() || "";

  let list = mergeDemoSessionList(dataset, overlay);
  list.sort(
    (a, b) =>
      Date.parse(b.updated_at || b.created_at) -
        Date.parse(a.updated_at || a.created_at) || a.id.localeCompare(b.id)
  );

  list = list.filter((s) => {
    if (terms.length > 0 && !containsAllTerms(s.title || "", terms)) {
      return false;
    }
    if (nodeId) {
      const bindings = dataset.sessionNodesBySession[s.id] ?? s.nodes ?? [];
      if (!bindings.some((b) => b.node_id === nodeId)) {
        return false;
      }
    }
    const updMs = Date.parse(s.updated_at || s.created_at);
    if (Number.isFinite(fromMs) && updMs < fromMs) return false;
    if (Number.isFinite(toMs) && updMs > toMs) return false;
    if (typeof query.has_pending_approvals === "boolean") {
      const hasPending = (s.pending_approvals_count ?? 0) > 0;
      if (hasPending !== query.has_pending_approvals) return false;
    }
    return true;
  });

  const total = list.length;
  const limit = Math.min(200, Math.max(1, query.limit ?? 50));
  const offset = Math.max(0, query.offset ?? 0);
  const page = list.slice(offset, offset + limit);

  return {
    sessions: page,
    total,
    limit,
    offset,
    has_more: offset + page.length < total,
    server_time: new Date().toISOString(),
  };
}

function computeDemoScore(
  mt: SearchMatchType,
  text: string,
  normalizedQuery: string,
  hitIso: string,
  nowMs: number
): number {
  const weights: Record<SearchMatchType, number> = {
    title: 10.0,
    user: 4.0,
    command: 3.0,
    assistant: 2.5,
    output: 1.5,
  };
  let score = weights[mt];
  if (mt === "title") {
    const lt = text.trim().toLowerCase();
    const lq = normalizedQuery.trim().toLowerCase();
    if (lt === lq) score += 3.0;
    else if (lt.startsWith(lq)) score += 1.5;
  }
  const ts = Date.parse(hitIso);
  const ageDays = Number.isFinite(ts) ? Math.max(0, (nowMs - ts) / 86_400_000) : 0;
  score += 1.0 / (1.0 + ageDays / 30.0);
  return Math.round(score * 100) / 100;
}

export function searchDemoSessions(
  dataset: DemoWorkbenchDataset,
  query: SessionSearchQuery,
  overlay?: DemoLiveOverlay
): SessionSearchResponse {
  const trimmed = (query.q || "").trim();
  const terms = parseSearchTerms(trimmed);
  const sortMode = query.sort === "updated_at" ? "updated_at" : "relevance";
  const includeCommands = Boolean(query.include_commands);
  const includeOutput = Boolean(query.include_output);
  const limit = Math.min(50, Math.max(1, query.limit ?? 20));
  const offset = Math.max(0, query.offset ?? 0);
  const hitsPerSession = Math.min(10, Math.max(1, query.hits_per_session ?? 3));
  const nowMs = Date.now();

  if (terms.length === 0) {
    return {
      query: trimmed,
      terms: [],
      sort: sortMode,
      include_commands: includeCommands,
      include_output: includeOutput,
      items: [],
      total_sessions: 0,
      total_hits: 0,
      limit,
      offset,
      has_more: false,
      candidates_capped: false,
      output_scan_truncated: false,
      server_time: new Date().toISOString(),
    };
  }

  const nodeById = new Map(dataset.nodes.map((n) => [n.id, n]));
  const fromMs = query.from ? Date.parse(query.from) : Number.NaN;
  const toMs = query.to ? Date.parse(query.to) : Number.NaN;
  const filterNodeId = query.node_id?.trim() || "";
  const filterSessionId = query.session_id?.trim() || "";

  const allSessions = mergeDemoSessionList(dataset, overlay);
  const groups: Array<SessionSearchGroupDTO & { _groupScore: number }> = [];
  let totalHits = 0;

  for (const sess of allSessions) {
    if (filterSessionId && sess.id !== filterSessionId) continue;
    const bindings = dataset.sessionNodesBySession[sess.id] ?? sess.nodes ?? [];
    if (filterNodeId && !bindings.some((b) => b.node_id === filterNodeId)) {
      continue;
    }
    const updIso = sess.updated_at || sess.created_at;
    const updMs = Date.parse(updIso);
    if (Number.isFinite(fromMs) && updMs < fromMs) continue;
    if (Number.isFinite(toMs) && updMs > toMs) continue;

    const hits: SessionSearchHitDTO[] = [];

    // 1. Title
    if (containsAllTerms(sess.title || "", terms)) {
      const { snippet, segments } = buildSnippetSegments(sess.title, terms);
      hits.push({
        match_type: "title",
        session_id: sess.id,
        message_id: null,
        execution_id: null,
        snippet,
        snippet_segments: segments,
        created_at: updIso,
        score: computeDemoScore("title", sess.title, trimmed, updIso, nowMs),
      });
    }

    // 2. Messages (user & assistant only, non-empty content)
    const msgs: ReadonlyArray<MessageDTO> =
      overlay?.activeSessionId === sess.id && overlay.activeMessages
        ? overlay.activeMessages
        : dataset.messagesBySession[sess.id] ?? [];
    for (const msg of msgs) {
      if (msg.role !== "user" && msg.role !== "assistant") continue;
      if (!msg.content || !msg.content.trim()) continue;
      if (!containsAllTerms(msg.content, terms)) continue;
      const { snippet, segments } = buildSnippetSegments(msg.content, terms);
      hits.push({
        match_type: msg.role,
        session_id: sess.id,
        message_id: msg.id,
        execution_id: null,
        snippet,
        snippet_segments: segments,
        created_at: msg.created_at,
        score: computeDemoScore(
          msg.role,
          msg.content,
          trimmed,
          msg.created_at,
          nowMs
        ),
      });
    }

    // 3. Optional commands & outputs
    if (includeCommands || includeOutput) {
      let execs: ReadonlyArray<{
        id: string;
        nodeId: string;
        orig: string;
        finalCmd: string;
        output: string;
        createdAt: string;
      }>;
      if (overlay?.activeSessionId === sess.id && overlay.activeToolCards) {
        execs = overlay.activeToolCards
          .filter((c) => !c.isPendingApproval)
          .map((c) => ({
            id: c.taskId,
            nodeId: c.nodeId,
            orig: c.originalCommand,
            finalCmd: c.finalCommand,
            output: c.outputText,
            createdAt: c.createdAt,
          }));
      } else {
        const rawExecs: ReadonlyArray<CommandExecutionDTO> =
          dataset.executionsBySession[sess.id] ?? [];
        execs = rawExecs.map((e) => ({
          id: e.id,
          nodeId: e.node_id,
          orig: e.original_command,
          finalCmd: e.final_command,
          output: e.output_text || "",
          createdAt: e.created_at,
        }));
      }

      for (const ex of execs) {
        if (filterNodeId && ex.nodeId !== filterNodeId) continue;
        const nodeName = nodeById.get(ex.nodeId)?.name || ex.nodeId;

        if (includeCommands) {
          const cm = classifyDemoCommandMatch(ex.orig, ex.finalCmd, terms);
          if (cm.matched) {
            const { snippet, segments } = buildSnippetSegments(cm.text, terms);
            hits.push({
              match_type: "command",
              command_field: cm.field,
              session_id: sess.id,
              message_id: null,
              execution_id: ex.id,
              node_id: ex.nodeId,
              node_name: nodeName,
              snippet,
              snippet_segments: segments,
              created_at: ex.createdAt,
              score: computeDemoScore(
                "command",
                cm.text,
                trimmed,
                ex.createdAt,
                nowMs
              ),
            });
          }
        }

        if (includeOutput && ex.output) {
          const clean = stripAnsiText(ex.output);
          if (containsAllTerms(clean, terms)) {
            const { snippet, segments } = buildSnippetSegments(clean, terms);
            hits.push({
              match_type: "output",
              session_id: sess.id,
              message_id: null,
              execution_id: ex.id,
              node_id: ex.nodeId,
              node_name: nodeName,
              snippet,
              snippet_segments: segments,
              created_at: ex.createdAt,
              score: computeDemoScore(
                "output",
                snippet,
                trimmed,
                ex.createdAt,
                nowMs
              ),
            });
          }
        }
      }
    }

    if (hits.length === 0) continue;

    hits.sort(
      (a, b) =>
        b.score - a.score ||
        Date.parse(b.created_at) - Date.parse(a.created_at)
    );
    const maxScore = hits[0].score;
    const groupScore =
      Math.round((maxScore + 0.35 * Math.log1p(hits.length - 1)) * 100) / 100;
    totalHits += hits.length;

    groups.push({
      session_id: sess.id,
      session_title: sess.title,
      session_updated_at: updIso,
      nodes: bindings,
      pending_approvals_count: sess.pending_approvals_count ?? 0,
      match_count: hits.length,
      matches: hits.slice(0, hitsPerSession),
      _groupScore: groupScore,
    });
  }

  groups.sort((a, b) => {
    if (sortMode === "updated_at") {
      return (
        Date.parse(b.session_updated_at) - Date.parse(a.session_updated_at) ||
        b._groupScore - a._groupScore ||
        a.session_id.localeCompare(b.session_id)
      );
    }
    return (
      b._groupScore - a._groupScore ||
      Date.parse(b.session_updated_at) - Date.parse(a.session_updated_at) ||
      a.session_id.localeCompare(b.session_id)
    );
  });

  const totalSessions = groups.length;
  const page = groups.slice(offset, offset + limit).map(({ _groupScore: _, ...g }) => g);

  return {
    query: trimmed,
    terms,
    sort: sortMode,
    include_commands: includeCommands,
    include_output: includeOutput,
    items: page,
    total_sessions: totalSessions,
    total_hits: totalHits,
    limit,
    offset,
    has_more: offset + page.length < totalSessions,
    candidates_capped: false,
    output_scan_truncated: false,
    server_time: new Date().toISOString(),
  };
}
