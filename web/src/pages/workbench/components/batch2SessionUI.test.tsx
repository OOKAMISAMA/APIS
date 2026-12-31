import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { renderToStaticMarkup } from "react-dom/server";
import { SessionSidebar } from "@/pages/workbench/components/SessionSidebar";
import { ChatComposer } from "@/pages/workbench/components/ChatComposer";
import { DEFAULT_SESSION_LIST_FILTERS } from "@/pages/workbench/searchHelpers";
import type { WorkbenchSessionItem } from "@/pages/workbench/types";

function makeSession(
  overrides: Partial<WorkbenchSessionItem> = {}
): WorkbenchSessionItem {
  return {
    id: "sess_1",
    title: "人工命名的排查会话",
    titleSource: "manual",
    llmProviderId: null,
    autoModeUntil: null,
    autoModeLevel: "smart_readonly",
    affinityEpoch: 0,
    affinityKey: "sess_1-e0",
    supportsAffinityRouting: false,
    promptFrozen: false,
    cacheStats: null,
    contextBudget: null,
    rollupState: null,
    createdAt: "2026-12-31T08:00:00Z",
    updatedAt: "2026-12-31T08:05:00Z",
    pendingApprovalsCount: 0,
    nodeCount: 0,
    ...overrides,
  };
}

describe("Batch 2 #19: SessionSidebar AI auto-rename button", () => {
  it("renders AI auto-rename action button with tooltip and idle state", () => {
    const sessions = [makeSession({ id: "sess_idle", title: "Nginx 排查" })];
    const html = renderToStaticMarkup(
      <SessionSidebar
        sessions={sessions}
        totalCount={1}
        hasMore={false}
        loadingList={false}
        loadingMore={false}
        filters={DEFAULT_SESSION_LIST_FILTERS}
        activeFilterCount={0}
        allNodes={[]}
        activeSessionId="sess_idle"
        onSelect={() => {}}
        onCreate={() => {}}
        onDelete={() => {}}
        onRename={() => {}}
        onAutoTitle={() => {}}
        autoTitlingSessionIds={new Set()}
        onUpdateFilters={() => {}}
        onResetFilters={() => {}}
        onLoadMore={() => {}}
        onOpenSearch={() => {}}
        mobileOpen={false}
        onCloseMobile={() => {}}
      />
    );

    assert.match(html, /data-testid="session-auto-title-btn-sess_idle"/);
    assert.match(html, /title="AI 自动重命名"/);
    assert.match(html, /data-loading="false"/);
    assert.doesNotMatch(
      html,
      /data-testid="session-auto-title-btn-sess_idle"[^>]*disabled/
    );
    assert.match(html, /data-testid="session-rename-btn-sess_idle"/);
    assert.doesNotMatch(
      html,
      /<button[^>]*disabled=""[^>]*data-testid="session-rename-btn-sess_idle"/
    );
  });

  it("renders loading spinner and disables duplicate clicks while auto-title is in flight", () => {
    const sessions = [makeSession({ id: "sess_busy", title: "手动标题" })];
    const html = renderToStaticMarkup(
      <SessionSidebar
        sessions={sessions}
        totalCount={1}
        hasMore={false}
        loadingList={false}
        loadingMore={false}
        filters={DEFAULT_SESSION_LIST_FILTERS}
        activeFilterCount={0}
        allNodes={[]}
        activeSessionId="sess_busy"
        onSelect={() => {}}
        onCreate={() => {}}
        onDelete={() => {}}
        onRename={() => {}}
        onAutoTitle={() => {}}
        autoTitlingSessionIds={new Set(["sess_busy"])}
        onUpdateFilters={() => {}}
        onResetFilters={() => {}}
        onLoadMore={() => {}}
        onOpenSearch={() => {}}
        mobileOpen={false}
        onCloseMobile={() => {}}
      />
    );

    assert.match(html, /data-testid="session-auto-title-btn-sess_busy"/);
    assert.match(html, /title="AI 正在生成标题…"/);
    assert.match(html, /data-loading="true"/);
    assert.match(html, /aria-busy="true"/);
    assert.match(html, /disabled=""/);
    assert.match(html, /animate-spin/);
    // F-02: inline manual rename button MUST also be disabled while AI auto-title is loading.
    assert.match(
      html,
      /<button[^>]*disabled=""[^>]*title="AI 正在生成标题，暂不可手动重命名"[^>]*data-testid="session-rename-btn-sess_busy"/
    );
  });
});

describe("Batch 2 #21: ChatComposer empty-node pure-chat guidance", () => {
  it("shows lightweight pure-chat mode hint and add-node trigger when boundNodeCount is 0", () => {
    const html = renderToStaticMarkup(
      <ChatComposer
        isRunning={false}
        boundNodeCount={0}
        supportsVision={false}
        draftAttachments={[]}
        onAddFiles={() => {}}
        onRemoveDraft={() => {}}
        onRetryDraft={() => {}}
        onOpenAddNode={() => {}}
        onSend={() => {}}
        onAbort={() => {}}
      />
    );

    assert.match(html, /data-testid="composer-empty-node-hint"/);
    assert.match(
      html,
      /当前未关联节点（纯对话模式），如需执行主机命令请先添加节点/
    );
    assert.match(html, /data-testid="composer-add-node-btn"/);
    assert.match(html, /添加节点/);
  });

  it("hides empty-node guidance once at least one node is bound", () => {
    const html = renderToStaticMarkup(
      <ChatComposer
        isRunning={false}
        boundNodeCount={1}
        supportsVision={false}
        draftAttachments={[]}
        onAddFiles={() => {}}
        onRemoveDraft={() => {}}
        onRetryDraft={() => {}}
        onOpenAddNode={() => {}}
        onSend={() => {}}
        onAbort={() => {}}
      />
    );

    assert.doesNotMatch(html, /data-testid="composer-empty-node-hint"/);
    assert.doesNotMatch(html, /data-testid="composer-add-node-btn"/);
  });
});
