import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  applyKnownSessionTitle,
  applySessionTitleUpdate,
  executeAutoTitleAction,
  hasDefaultTitledSession,
  isDefaultTitledSession,
  mergeLoadedSessionListTitles,
  mergeLoadedSessionTitle,
  resolveTitleDraftSync,
  type SessionTitlePatchTarget,
} from "./sessionTitle.ts";

describe("workbench sessionTitle helpers", () => {
  it("updates matching session title in place without reordering sidebar items", () => {
    const initial: SessionTitlePatchTarget[] = [
      {
        id: "sess_1",
        title: "新排障会话",
        titleSource: "default",
        updatedAt: "2026-12-15T10:00:00Z",
      },
      {
        id: "sess_2",
        title: "历史数据库排障",
        titleSource: "manual",
        updatedAt: "2026-12-15T09:00:00Z",
      },
    ];

    const updated = applySessionTitleUpdate(initial, {
      session_id: "sess_1",
      title: "Nginx 502 网关异常排查",
      title_source: "auto",
      updated_at: "2026-12-15T10:00:12Z",
    });

    assert.notEqual(updated, initial);
    assert.deepEqual(
      updated.map((s) => s.id),
      ["sess_1", "sess_2"]
    );
    assert.equal(updated[0].title, "Nginx 502 网关异常排查");
    assert.equal(updated[0].titleSource, "auto");
    assert.equal(updated[0].updatedAt, "2026-12-15T10:00:12Z");
    // Unrelated session preserves identity
    assert.equal(updated[1], initial[1]);
  });

  it("updates non-active sidebar sessions seamlessly and skips no-op/invalid events", () => {
    const initial: SessionTitlePatchTarget[] = [
      {
        id: "sess_active",
        title: "当前会话",
        titleSource: "manual",
        updatedAt: "2026-12-15T10:05:00Z",
      },
      {
        id: "sess_bg",
        title: "新排障会话",
        titleSource: "default",
        updatedAt: "2026-12-15T10:04:00Z",
      },
    ];

    const updated = applySessionTitleUpdate(initial, {
      session_id: "sess_bg",
      title: "Redis 连接池耗尽分析",
      title_source: "auto",
      timestamp: "2026-12-15T10:05:10Z",
    });
    assert.equal(updated[1].title, "Redis 连接池耗尽分析");
    assert.equal(updated[1].titleSource, "auto");
    assert.equal(updated[0], initial[0]);

    // No-op when same payload arrives again
    const deduped = applySessionTitleUpdate(updated, {
      session_id: "sess_bg",
      title: "Redis 连接池耗尽分析",
      title_source: "auto",
      updated_at: "2026-12-15T10:05:10Z",
    });
    assert.equal(deduped, updated);

    // No-op on missing session_id or blank title
    assert.equal(
      applySessionTitleUpdate(updated, { session_id: "sess_bg", title: "   " }),
      updated
    );
    assert.equal(
      applySessionTitleUpdate(updated, { session_id: "sess_unknown", title: "Foo" }),
      updated
    );
  });

  it("protects inline rename draft from being overwritten while user is editing", () => {
    const editingResult = resolveTitleDraftSync({
      currentDraft: "我正准备输入的自定义名称",
      incomingTitle: "AI 刚推送的标题",
      isEditing: true,
      sessionChanged: false,
    });
    assert.deepEqual(editingResult, {
      nextDraft: "我正准备输入的自定义名称",
      nextEditing: true,
    });

    const idleResult = resolveTitleDraftSync({
      currentDraft: "新排障会话",
      incomingTitle: "AI 刚推送的标题",
      isEditing: false,
      sessionChanged: false,
    });
    assert.deepEqual(idleResult, {
      nextDraft: "AI 刚推送的标题",
      nextEditing: false,
    });

    const switchedResult = resolveTitleDraftSync({
      currentDraft: "编辑了一半的旧会话标题",
      incomingTitle: "另一个会话的标题",
      isEditing: true,
      sessionChanged: true,
    });
    assert.deepEqual(switchedResult, {
      nextDraft: "另一个会话的标题",
      nextEditing: false,
    });
  });

  it("prevents stale GET session responses from reverting newer auto/manual SSE titles", () => {
    const sseAuto: SessionTitlePatchTarget = {
      id: "sess_1",
      title: "Nginx 502 故障排查",
      titleSource: "auto",
      updatedAt: "2026-12-15T10:00:12Z",
    };
    const staleDefault: SessionTitlePatchTarget = {
      id: "sess_1",
      title: "新排障会话",
      titleSource: "default",
      updatedAt: "2026-12-15T10:00:01Z",
    };

    const merged = mergeLoadedSessionTitle(sseAuto, staleDefault);
    assert.equal(merged.title, "Nginx 502 故障排查");
    assert.equal(merged.titleSource, "auto");

    const manualLoaded: SessionTitlePatchTarget = {
      id: "sess_1",
      title: "人工重命名标题",
      titleSource: "manual",
      updatedAt: "2026-12-15T10:00:20Z",
    };
    const mergedManual = mergeLoadedSessionTitle(sseAuto, manualLoaded);
    assert.equal(mergedManual.title, "人工重命名标题");
    assert.equal(mergedManual.titleSource, "manual");
  });

  it("merges loaded session lists without regressing newer SSE titles", () => {
    const prev: SessionTitlePatchTarget[] = [
      {
        id: "sess_1",
        title: "Nginx 502 故障排查",
        titleSource: "auto",
        updatedAt: "2026-12-15T10:00:12Z",
      },
      {
        id: "sess_2",
        title: "新排障会话",
        titleSource: "default",
        updatedAt: "2026-12-15T10:00:05Z",
      },
    ];
    const loaded: SessionTitlePatchTarget[] = [
      {
        id: "sess_1",
        title: "新排障会话",
        titleSource: "default",
        updatedAt: "2026-12-15T10:00:01Z",
      },
      {
        id: "sess_2",
        title: "Redis 连接池超时排查",
        titleSource: "auto",
        updatedAt: "2026-12-15T10:00:15Z",
      },
      {
        id: "sess_3",
        title: "新会话",
        titleSource: "manual",
        updatedAt: "2026-12-15T10:00:20Z",
      },
    ];

    const merged = mergeLoadedSessionListTitles(prev, loaded);
    assert.equal(merged[0].title, "Nginx 502 故障排查");
    assert.equal(merged[0].titleSource, "auto");
    assert.equal(merged[1].title, "Redis 连接池超时排查");
    assert.equal(merged[1].titleSource, "auto");
    assert.equal(merged[2].title, "新会话");
  });

  it("detects default-titled sessions for SSE reconnect resync", () => {
    assert.equal(
      hasDefaultTitledSession([
        { title: "Nginx 502 排查", titleSource: "auto" },
        { title: "人工命名", titleSource: "manual" },
      ]),
      false
    );
    assert.equal(
      hasDefaultTitledSession([
        { title: "Nginx 502 排查", titleSource: "auto" },
        { title: "新排障会话", titleSource: "default" },
      ]),
      true
    );
    assert.equal(
      hasDefaultTitledSession([{ title: "新排障会话" }]),
      true
    );
    assert.equal(isDefaultTitledSession(null), false);
    assert.equal(
      isDefaultTitledSession({ title: "新排障会话", titleSource: "default" }),
      true
    );
  });

  it("prevents late auto SSE update from overwriting manual title and merges cached SSE titles + detached active session", () => {
    const manualList: SessionTitlePatchTarget[] = [
      {
        id: "sess_manual",
        title: "人工锁定标题",
        titleSource: "manual",
        updatedAt: "2026-12-15T10:05:00Z",
      },
    ];
    const unchanged = applySessionTitleUpdate(manualList, {
      session_id: "sess_manual",
      title: "迟到的自动标题",
      title_source: "auto",
      updated_at: "2026-12-15T10:05:02Z",
    });
    assert.equal(unchanged, manualList);
    assert.equal(unchanged[0].title, "人工锁定标题");

    const knownTitles = {
      sess_boot: {
        session_id: "sess_boot",
        title: "SSE 缓存中的标题",
        title_source: "auto" as const,
        updated_at: "2026-12-15T10:06:00Z",
      },
    };
    const detached: SessionTitlePatchTarget = {
      id: "sess_detached",
      title: "脱队会话自动标题",
      titleSource: "auto",
      updatedAt: "2026-12-15T10:06:05Z",
    };
    const loaded: SessionTitlePatchTarget[] = [
      {
        id: "sess_boot",
        title: "新排障会话",
        titleSource: "default",
        updatedAt: "2026-12-15T10:05:50Z",
      },
      {
        id: "sess_detached",
        title: "新排障会话",
        titleSource: "default",
        updatedAt: "2026-12-15T10:05:55Z",
      },
    ];

    const merged = mergeLoadedSessionListTitles([], loaded, {
      extraExisting: detached,
      knownTitles,
    });
    assert.equal(merged[0].title, "SSE 缓存中的标题");
    assert.equal(merged[0].titleSource, "auto");
    assert.equal(merged[1].title, "脱队会话自动标题");
    assert.equal(merged[1].titleSource, "auto");

    const single = applyKnownSessionTitle(loaded[0], knownTitles);
    assert.equal(single.title, "SSE 缓存中的标题");
    assert.equal(single.titleSource, "auto");
  });

  it("allows explicit force=true AI rename to overwrite manual title and syncs newer server auto title on reload", () => {
    const manualList: SessionTitlePatchTarget[] = [
      {
        id: "sess_manual",
        title: "人工锁定标题",
        titleSource: "manual",
        updatedAt: "2026-12-31T10:00:00Z",
      },
    ];

    const forced = applySessionTitleUpdate(manualList, {
      session_id: "sess_manual",
      title: "AI 重新提炼的标题",
      title_source: "auto",
      force: true,
      updated_at: "2026-12-31T10:05:00Z",
    });
    assert.notEqual(forced, manualList);
    assert.equal(forced[0].title, "AI 重新提炼的标题");
    assert.equal(forced[0].titleSource, "auto");

    const reloadedNewerAuto: SessionTitlePatchTarget = {
      id: "sess_manual",
      title: "AI 重新提炼的标题",
      titleSource: "auto",
      updatedAt: "2026-12-31T10:05:00Z",
    };
    const merged = mergeLoadedSessionTitle(manualList[0], reloadedNewerAuto);
    assert.equal(merged.title, "AI 重新提炼的标题");
    assert.equal(merged.titleSource, "auto");
  });

  it("ignores stale force=true title updates whose updated_at is older than local state (F-02)", () => {
    const newerManualList: SessionTitlePatchTarget[] = [
      {
        id: "sess_race",
        title: "人工刚保存的新标题",
        titleSource: "manual",
        updatedAt: "2026-12-31T10:05:00Z",
      },
    ];

    // Stale force=true SSE frame with an older updated_at MUST be ignored.
    const ignored = applySessionTitleUpdate(newerManualList, {
      session_id: "sess_race",
      title: "晚到的旧 AI 标题",
      title_source: "auto",
      force: true,
      updated_at: "2026-12-31T10:04:59Z",
    });
    assert.equal(ignored, newerManualList);
    assert.equal(ignored[0].title, "人工刚保存的新标题");
    assert.equal(ignored[0].titleSource, "manual");
    assert.equal(ignored[0].updatedAt, "2026-12-31T10:05:00Z");

    // Equal or newer updated_at with force=true still applies normally.
    const applied = applySessionTitleUpdate(newerManualList, {
      session_id: "sess_race",
      title: "更新的 AI 标题",
      title_source: "auto",
      force: true,
      updated_at: "2026-12-31T10:05:00Z",
    });
    assert.notEqual(applied, newerManualList);
    assert.equal(applied[0].title, "更新的 AI 标题");
    assert.equal(applied[0].titleSource, "auto");
  });

  it("executeAutoTitleAction handles loading state, duplicate click guard, success update, and failure preservation", async () => {
    const inFlight = new Set<string>();
    const loadingEvents: Array<{ id: string; loading: boolean }> = [];
    let sessions: SessionTitlePatchTarget[] = [
      {
        id: "sess_1",
        title: "人工原标题",
        titleSource: "manual",
        updatedAt: "2026-12-31T09:00:00Z",
      },
    ];
    const errors: string[] = [];

    let resolveReq!: (val: {
      id: string;
      title: string;
      title_source: "auto";
      updated_at: string;
    }) => void;
    let apiCalls = 0;

    const firstPromise = executeAutoTitleAction({
      sessionId: "sess_1",
      inFlightIds: inFlight,
      onLoadingChange: (id, loading) => loadingEvents.push({ id, loading }),
      requestAutoTitle: () => {
        apiCalls += 1;
        return new Promise((resolve) => {
          resolveReq = resolve;
        });
      },
      onSuccess: (patch) => {
        sessions = applySessionTitleUpdate(sessions, patch);
      },
      onError: (msg) => errors.push(msg),
    });

    // Duplicate click while in flight must be ignored without firing a second API call.
    const dupResult = await executeAutoTitleAction({
      sessionId: "sess_1",
      inFlightIds: inFlight,
      onLoadingChange: (id, loading) => loadingEvents.push({ id, loading }),
      requestAutoTitle: async () => {
        apiCalls += 1;
        return {
          id: "sess_1",
          title: "不应触发",
          title_source: "auto",
          updated_at: "2026-12-31T09:02:00Z",
        };
      },
      onSuccess: (patch) => {
        sessions = applySessionTitleUpdate(sessions, patch);
      },
      onError: (msg) => errors.push(msg),
    });
    assert.equal(dupResult, false);
    assert.equal(apiCalls, 1);
    assert.equal(inFlight.has("sess_1"), true);

    resolveReq({
      id: "sess_1",
      title: "Redis 慢查询与内存碎片排查",
      title_source: "auto",
      updated_at: "2026-12-31T09:01:00Z",
    });

    const firstResult = await firstPromise;
    assert.equal(firstResult, true);
    assert.equal(inFlight.has("sess_1"), false);
    assert.deepEqual(loadingEvents, [
      { id: "sess_1", loading: true },
      { id: "sess_1", loading: false },
    ]);
    assert.equal(sessions[0].title, "Redis 慢查询与内存碎片排查");
    assert.equal(sessions[0].titleSource, "auto");
    assert.equal(errors.length, 0);

    // Failure branch (e.g. 400 empty session or 502 LLM error) preserves original title and reports error.
    const failResult = await executeAutoTitleAction({
      sessionId: "sess_1",
      inFlightIds: inFlight,
      onLoadingChange: (id, loading) => loadingEvents.push({ id, loading }),
      requestAutoTitle: async () => {
        throw new Error("当前会话暂无对话内容，无法生成标题");
      },
      onSuccess: (patch) => {
        sessions = applySessionTitleUpdate(sessions, patch);
      },
      onError: (msg) => errors.push(msg),
    });
    assert.equal(failResult, false);
    assert.equal(inFlight.has("sess_1"), false);
    assert.equal(sessions[0].title, "Redis 慢查询与内存碎片排查");
    assert.deepEqual(errors, ["当前会话暂无对话内容，无法生成标题"]);
  });
});
