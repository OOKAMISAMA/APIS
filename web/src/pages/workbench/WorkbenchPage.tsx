import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { AlertCircle, AlertTriangle, Info, Loader2, X } from "lucide-react";
import { ApprovalDock } from "@/components/ApprovalDock";
import type { CommandExecutionDTO, NodeDTO } from "@/lib/api";
import { ExecutionSnapshotDrawer } from "@/pages/audit/ExecutionSnapshotDrawer";
import { AutoModeBanner } from "@/pages/workbench/components/AutoModeBanner";
import { ChatComposer } from "@/pages/workbench/components/ChatComposer";
import { ChatStream } from "@/pages/workbench/components/ChatStream";
import { ConversationTimeline } from "@/pages/workbench/components/ConversationTimeline";
import {
  ForkSessionModal,
  type ForkAnchorTarget,
} from "@/pages/workbench/components/ForkSessionModal";
import {
  ImageLightbox,
  type LightboxImageItem,
} from "@/pages/workbench/components/ImageLightbox";
import { LogPreviewDrawer } from "@/pages/workbench/components/LogPreviewDrawer";
import { NodeContextPanel } from "@/pages/workbench/components/NodeContextPanel";
import type { PendingApprovalItem } from "@/utils/approvalDockHelpers";
import { ScrollToBottomButton } from "@/pages/workbench/components/ScrollToBottomButton";
import { SessionDiagnosticsDrawer } from "@/pages/workbench/components/SessionDiagnosticsDrawer";
import { SessionSearchModal } from "@/pages/workbench/components/SessionSearchModal";
import { SessionSidebar } from "@/pages/workbench/components/SessionSidebar";
import { SessionSidebarResizer } from "@/pages/workbench/components/SessionSidebarResizer";
import { WorkbenchTopBar } from "@/pages/workbench/components/WorkbenchTopBar";
import type {
  DraftAttachment,
  ForceExpandTaskSignal,
} from "@/pages/workbench/types";
import { useSessionSidebarResize } from "@/pages/workbench/useSessionSidebarResize";
import { useWorkbenchController } from "@/pages/workbench/useWorkbenchController";
import { useWorkbenchScrollNavigation } from "@/pages/workbench/useWorkbenchScrollNavigation";

export const WorkbenchPage: React.FC = () => {
  const ctrl = useWorkbenchController();

  const [rightPanelOpen, setRightPanelOpen] = useState(true);
  const [mobileSessionsOpen, setMobileSessionsOpen] = useState(false);
  const [mobileNodesOpen, setMobileNodesOpen] = useState(false);
  const [searchModalOpen, setSearchModalOpen] = useState(false);
  const [searchInitialQuery, setSearchInitialQuery] = useState<
    string | undefined
  >(undefined);
  const [forceExpandTask, setForceExpandTask] =
    useState<ForceExpandTaskSignal | null>(null);
  const [snapshotDrawerState, setSnapshotDrawerState] = useState<{
    executionId: string | null;
    initialItem: CommandExecutionDTO | null;
  }>({ executionId: null, initialItem: null });
  const [diagnosticsDrawerOpen, setDiagnosticsDrawerOpen] = useState(false);
  const [forkModalAnchor, setForkModalAnchor] =
    useState<ForkAnchorTarget | null>(null);
  const [openScopeSignal, setOpenScopeSignal] = useState(0);

  const forkDisabled =
    ctrl.isRunning || ctrl.pendingApprovalCards.length > 0;
  const forkDisabledReason = ctrl.pendingApprovalCards.length > 0
    ? "当前会话存在待审批命令，请先处理审批后再分叉"
    : ctrl.isRunning
      ? "会话正在推理运行中，暂不可分叉"
      : undefined;

  // Close fork modal automatically if active session switches underneath it
  useEffect(() => {
    setForkModalAnchor(null);
  }, [ctrl.activeSessionId]);

  const allNodesMap = useMemo(() => {
    const map: Record<string, NodeDTO> = {};
    for (const node of ctrl.allNodes) {
      map[node.id] = node;
    }
    return map;
  }, [ctrl.allNodes]);

  const handleOpenExecutionSnapshot = useCallback(
    (exec: CommandExecutionDTO) => {
      setSnapshotDrawerState({ executionId: exec.id, initialItem: exec });
    },
    []
  );

  const handleOpenEvidenceExecId = useCallback((execId: string) => {
    const clean = execId.trim();
    if (!clean) return;
    setSnapshotDrawerState({ executionId: clean, initialItem: null });
  }, []);

  const handleCloseSnapshotDrawer = useCallback(() => {
    setSnapshotDrawerState({ executionId: null, initialItem: null });
  }, []);

  const workspaceContainerRef = useRef<HTMLDivElement>(null);
  const chatViewportRef = useRef<HTMLDivElement>(null);
  const chatScrollRef = useRef<HTMLDivElement>(null);
  const chatContentRef = useRef<HTMLDivElement>(null);
  const sessionSidebarResize = useSessionSidebarResize(workspaceContainerRef);
  const dockFocusNonceRef = useRef(0);
  const [selectedDockApprovalId, setSelectedDockApprovalId] = useState<
    string | null
  >(null);
  const [dockFocusRequest, setDockFocusRequest] = useState<{
    approvalId: string;
    nonce: number;
  } | null>(null);
  const [lightboxState, setLightboxState] = useState<{
    open: boolean;
    items: LightboxImageItem[];
    initialIndex: number;
  }>({ open: false, items: [], initialIndex: 0 });

  useEffect(() => {
    setSelectedDockApprovalId(null);
    setDockFocusRequest(null);
  }, [ctrl.activeSessionId]);

  const pendingApprovalById = useMemo(() => {
    const map: Record<string, PendingApprovalItem> = {};
    for (const item of ctrl.pendingApprovals) {
      map[item.approvalId] = item;
    }
    return map;
  }, [ctrl.pendingApprovals]);

  const handleFocusApprovalInDock = useCallback((approvalId: string) => {
    dockFocusNonceRef.current += 1;
    setDockFocusRequest({
      approvalId,
      nonce: dockFocusNonceRef.current,
    });
  }, []);

  const handleConcurrentApprovalResolved = useCallback(() => {
    ctrl.showToast("该审批项已在其他终端处理，状态已同步", "info");
  }, [ctrl.showToast]);

  const handleOpenSearchModal = useCallback((initialQuery?: string) => {
    setSearchInitialQuery(initialQuery);
    setSearchModalOpen(true);
  }, []);

  // Global workbench shortcut: Ctrl+K / Cmd+K toggles SessionSearchModal
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.isComposing || e.altKey || e.shiftKey) return;
      if (!(e.ctrlKey || e.metaKey)) return;
      if (e.key.toLowerCase() !== "k") return;
      if (lightboxState.open || forkModalAnchor || ctrl.logPreviewDrawer.open)
        return;
      e.preventDefault();
      setSearchInitialQuery(undefined);
      setSearchModalOpen((prev) => !prev);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [lightboxState.open, forkModalAnchor, ctrl.logPreviewDrawer.open]);

  const handleOpenLightbox = useCallback(
    (items: LightboxImageItem[], initialIndex: number) => {
      if (items.length === 0) return;
      setLightboxState({ open: true, items, initialIndex });
    },
    []
  );

  const handleCloseLightbox = useCallback(() => {
    setLightboxState((prev) => ({ ...prev, open: false }));
  }, []);

  const handlePreviewDraft = useCallback(
    (draft: DraftAttachment) => {
      if (draft.status !== "ready") return;
      if (draft.kind === "text_log") {
        if (draft.attachment) {
          ctrl.openLogPreview(draft.attachment);
        }
        return;
      }
      const readyImageDrafts = ctrl.draftAttachments.filter(
        (d) => d.status === "ready" && d.kind === "image"
      );
      if (readyImageDrafts.length === 0) return;
      const idx = Math.max(
        0,
        readyImageDrafts.findIndex((d) => d.localId === draft.localId)
      );
      const items: LightboxImageItem[] = readyImageDrafts.map((d) => ({
        id: d.attachment?.id || d.localId,
        src: d.previewUrl || d.attachment?.url || "",
        downloadUrl: d.attachment?.url || d.previewUrl,
        filename: d.filename,
        mimeType: d.mimeType,
        width: d.width || d.attachment?.width,
        height: d.height || d.attachment?.height,
        sizeBytes: d.sizeBytes || d.attachment?.size_bytes,
      }));
      handleOpenLightbox(items, idx);
    },
    [ctrl, handleOpenLightbox]
  );

  const nav = useWorkbenchScrollNavigation({
    activeSessionId: ctrl.activeSessionId,
    loadedSessionId: ctrl.loadedSessionId,
    loading: ctrl.loading,
    sessionLoading: ctrl.sessionLoading,
    timeline: ctrl.timeline,
    isRunning: ctrl.isRunning,
    pendingDeepLink: ctrl.pendingDeepLink,
    onDeepLinkSettled: ctrl.clearPendingDeepLink,
    onDeepLinkNotFound: ctrl.notifyDeepLinkNotFound,
    onRequestExpandTask: setForceExpandTask,
    scrollContainerRef: chatScrollRef,
    contentWrapperRef: chatContentRef,
    chatViewportRef,
  });

  return (
    <section
      data-testid="workbench-page"
      className="flex h-[calc(100dvh-3.5rem)] w-full max-w-full flex-col overflow-hidden bg-background text-foreground md:h-full"
    >
      {/* Top Bar: Session Title + Dynamic Multi-Node Capsules + Scope Picker + Model + Auto-Mode */}
      <WorkbenchTopBar
        sessionId={ctrl.activeSessionId}
        sessionTitle={ctrl.activeSession?.title || "AI 排障工作台"}
        forkedFromSessionId={ctrl.activeSession?.forkedFromSessionId}
        forkedFromTitle={ctrl.activeSession?.forkedFromTitle}
        onSelectSession={(id) => void ctrl.selectSession(id)}
        onOpenDiagnostics={() => setDiagnosticsDrawerOpen(true)}
        onRenameSession={(title) => void ctrl.renameSession(title)}
        allNodes={ctrl.allNodes}
        boundNodes={ctrl.boundNodes}
        openScopeSignal={openScopeSignal}
        onSetSessionNodeIds={(ids) => void ctrl.setSessionNodeIds(ids)}
        onRemoveNode={(nodeId) => void ctrl.removeNodeFromSession(nodeId)}
        providers={ctrl.providers}
        selectedProviderId={ctrl.activeSession?.llmProviderId ?? null}
        onSelectProvider={(pid) => void ctrl.setSessionModel(pid)}
        affinityEpoch={ctrl.activeSession?.affinityEpoch ?? 0}
        affinityKey={ctrl.activeSession?.affinityKey ?? ""}
        supportsAffinityRouting={
          ctrl.activeSession?.supportsAffinityRouting ?? false
        }
        promptFrozen={ctrl.activeSession?.promptFrozen ?? false}
        cacheStats={ctrl.activeSession?.cacheStats ?? null}
        contextBudget={ctrl.activeSession?.contextBudget ?? null}
        rollupState={ctrl.activeSession?.rollupState ?? null}
        isRunning={ctrl.isRunning}
        rotatingAffinity={ctrl.rotatingAffinity}
        onRotateAffinity={() => void ctrl.rotateSessionAffinity()}
        compactingSession={ctrl.compactingSession}
        canCompact={ctrl.canCompactSession}
        compactFeedback={ctrl.compactFeedback}
        onCompactSession={() => void ctrl.compactSession()}
        isAutoModeActive={ctrl.isAutoModeActive}
        isUpdatingAutoMode={ctrl.isUpdatingAutoMode}
        autoModeLevel={ctrl.autoModeLevel}
        autoModeRemainingSec={ctrl.autoModeRemainingSec}
        onEnableAutoMode={(mins, level) => void ctrl.enableAutoMode(mins, level)}
        onDisableAutoMode={() => void ctrl.disableAutoMode()}
        rightPanelOpen={rightPanelOpen}
        onToggleRightPanel={() => setRightPanelOpen((prev) => !prev)}
        onOpenMobileSessions={() => setMobileSessionsOpen(true)}
        onOpenMobileNodes={() => setMobileNodesOpen(true)}
        onOpenSearch={() => handleOpenSearchModal()}
      />

      {/* Persistent Dual-Tier Smart Auto-Mode Countdown Banner */}
      <AutoModeBanner
        active={ctrl.isAutoModeActive}
        updating={ctrl.isUpdatingAutoMode}
        level={ctrl.autoModeLevel}
        remainingSec={ctrl.autoModeRemainingSec}
        onDisable={() => void ctrl.disableAutoMode()}
        onEmergencyAbort={() => void ctrl.emergencyAbort()}
      />

      {/* Inline Error Banner */}
      {ctrl.error && (
        <div
          role="alert"
          data-testid="workbench-error-banner"
          className="flex items-center justify-between gap-2 border-b border-rose-500/40 bg-rose-500/15 px-4 py-2 text-xs text-rose-600 dark:text-rose-300"
        >
          <div className="flex min-w-0 items-center gap-2">
            <AlertCircle className="h-4 w-4 shrink-0" />
            <span className="truncate">{ctrl.error}</span>
          </div>
          <button
            type="button"
            onClick={ctrl.clearError}
            aria-label="关闭错误提示"
            className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded hover:bg-rose-500/20"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* Non-blocking Workbench Toast */}
      {ctrl.toast && (
        <div
          role="status"
          data-testid="workbench-toast"
          className={
            ctrl.toast.tone === "error"
              ? "flex items-center justify-between gap-2 border-b border-rose-500/40 bg-rose-500/10 px-4 py-2 text-xs text-rose-700 dark:text-rose-300"
              : ctrl.toast.tone === "warning"
                ? "flex items-center justify-between gap-2 border-b border-amber-500/40 bg-amber-500/10 px-4 py-2 text-xs text-amber-800 dark:text-amber-200"
                : "flex items-center justify-between gap-2 border-b border-blue-500/35 bg-blue-500/10 px-4 py-2 text-xs text-blue-800 dark:text-blue-200"
          }
        >
          <div className="flex min-w-0 items-center gap-2">
            {ctrl.toast.tone === "error" ? (
              <AlertCircle className="h-4 w-4 shrink-0" />
            ) : ctrl.toast.tone === "warning" ? (
              <AlertTriangle className="h-4 w-4 shrink-0" />
            ) : (
              <Info className="h-4 w-4 shrink-0" />
            )}
            <span className="min-w-0 break-words">{ctrl.toast.message}</span>
            {ctrl.toast.actionLabel && ctrl.toast.actionTo && (
              <Link
                to={ctrl.toast.actionTo}
                className="shrink-0 font-semibold underline underline-offset-2 hover:opacity-80"
              >
                {ctrl.toast.actionLabel}
              </Link>
            )}
          </div>
          <button
            type="button"
            onClick={ctrl.dismissToast}
            aria-label="关闭提示"
            className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded hover:bg-background/30"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* Three-Column Main Workspace */}
      <div
        ref={workspaceContainerRef}
        data-testid="workbench-main-columns"
        className="flex min-h-0 min-w-0 flex-1 overflow-hidden"
      >
        {/* Left Column: Historical Sessions (resizable desktop / slide-out drawer mobile) */}
        <SessionSidebar
          sessions={ctrl.sessions}
          totalCount={ctrl.sessionsTotal}
          hasMore={ctrl.sessionsHasMore}
          loadingList={ctrl.sessionsLoadingList}
          loadingMore={ctrl.sessionsLoadingMore}
          filters={ctrl.sessionFilters}
          activeFilterCount={ctrl.activeFilterCount}
          allNodes={ctrl.allNodes}
          activeSessionId={ctrl.activeSessionId}
          onSelect={(id) => void ctrl.selectSession(id)}
          onCreate={() => void ctrl.createSession()}
          onDelete={(id) => void ctrl.deleteSession(id)}
          onRename={(id, title) => void ctrl.renameSession(title, id)}
          onAutoTitle={(id) => void ctrl.autoTitleSession(id)}
          autoTitlingSessionIds={ctrl.autoTitlingSessionIds}
          onUpdateFilters={ctrl.updateSessionFilters}
          onResetFilters={ctrl.resetSessionFilters}
          onLoadMore={ctrl.loadMoreSessions}
          onOpenSearch={handleOpenSearchModal}
          mobileOpen={mobileSessionsOpen}
          onCloseMobile={() => setMobileSessionsOpen(false)}
          desktopWidth={sessionSidebarResize.width}
        />

        {/* Desktop-only Draggable Resizer Handle (>= 1024px) */}
        <SessionSidebarResizer
          width={sessionSidebarResize.width}
          maxWidth={sessionSidebarResize.maxWidth}
          isResizing={sessionSidebarResize.isResizing}
          onPointerDown={sessionSidebarResize.handlePointerDown}
          onDoubleClick={sessionSidebarResize.handleDoubleClick}
          onKeyDown={sessionSidebarResize.handleKeyDown}
        />

        {/* Center Column: Main Troubleshooting Stream + Approval Dock + Composer */}
        <div className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          <div
            ref={chatViewportRef}
            data-testid="workbench-chat-viewport"
            className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden"
          >
            {ctrl.loading || ctrl.sessionLoading ? (
              <div className="flex flex-1 flex-col items-center justify-center gap-2 text-xs text-muted-foreground">
                <Loader2 className="h-5 w-5 animate-spin text-primary" />
                <span>正在加载排障会话上下文...</span>
              </div>
            ) : (
              <>
                <ChatStream
                  scrollContainerRef={chatScrollRef}
                  contentWrapperRef={chatContentRef}
                  timeline={ctrl.timeline}
                  nodeById={ctrl.boundNodeById}
                  isRunning={ctrl.isRunning}
                  stepLimit={ctrl.stepLimit}
                  highlightedTaskId={nav.highlightedTaskId}
                  highlightedTaskTone={nav.highlightedTaskTone}
                  highlightedTurnId={nav.highlightedTurnId}
                  highlightedMessageId={nav.highlightedMessageId}
                  forceExpandTask={forceExpandTask}
                  pendingApprovalById={pendingApprovalById}
                  reviewingApprovalsByKey={ctrl.reviewingApprovalsByKey}
                  selectedDockApprovalId={selectedDockApprovalId}
                  onFocusApprovalInDock={handleFocusApprovalInDock}
                  reserveTimelineSpace={nav.showTimeline}
                  rollupState={ctrl.activeSession?.rollupState ?? null}
                  reasoningExpandedById={ctrl.reasoningExpandedById}
                  onToggleReasoning={ctrl.toggleReasoningPanel}
                  localPreviewUrlByAttachmentId={
                    ctrl.localPreviewUrlByAttachmentId
                  }
                  onRemotePreviewLoaded={ctrl.handleRemotePreviewLoaded}
                  onOpenLightbox={handleOpenLightbox}
                  onOpenLogPreview={ctrl.openLogPreview}
                  onOpenLogPreviewById={ctrl.openLogPreviewById}
                  onSubmitApproval={ctrl.submitApproval}
                  onCancelTask={ctrl.cancelTask}
                  onOpenExecutionSnapshot={handleOpenExecutionSnapshot}
                  onOpenEvidenceExecId={handleOpenEvidenceExecId}
                  onContinueSteps={() => void ctrl.continueSteps(10)}
                  onSummarizeNow={() => void ctrl.summarizeNow()}
                  onQuickPrompt={(prompt) => {
                    nav.notifyUserSentMessage();
                    void ctrl.sendMessage(prompt);
                  }}
                  forkableMessageIds={ctrl.forkableMessageIds}
                  toolGroupBoundaryByGroupKey={ctrl.toolGroupBoundaryByGroupKey}
                  messageCountByBoundaryId={ctrl.messageCountByBoundaryId}
                  forkDisabled={forkDisabled}
                  forkDisabledReason={forkDisabledReason}
                  onRequestFork={setForkModalAnchor}
                />

                {/* Right-side Multi-Turn Conversation Timeline (DeepSeek-style) */}
                <ConversationTimeline
                  turns={nav.turns}
                  activeTurnId={nav.activeTurnId}
                  visible={nav.showTimeline}
                  maxPanelHeightPx={nav.timelineMaxHeightPx}
                  onSelectTurn={(turnId) => {
                    ctrl.clearDeepLinkUrlAnchor();
                    nav.handleSelectTurn(turnId);
                  }}
                />

                {/* Floating Jump-to-Latest Button */}
                <ScrollToBottomButton
                  visible={nav.showScrollToBottom}
                  hasUnreadUpdate={nav.hasUnreadUpdate}
                  onClick={nav.handleJumpToBottom}
                />
              </>
            )}
          </div>

          {/* Flex-stacked Approval Dock directly above Composer (never fixed/absolute overlay) */}
          {ctrl.activeSessionId && (
            <ApprovalDock
              activeSessionId={ctrl.activeSessionId}
              items={ctrl.pendingApprovals}
              submittingIds={ctrl.submittingApprovalIds}
              externalFocusRequest={dockFocusRequest}
              serverClockOffsetMs={ctrl.serverClockOffsetMs}
              isAutoModeActive={ctrl.isAutoModeActive}
              reviewingApprovalsByKey={ctrl.reviewingApprovalsByKey}
              onJumpToAnchor={nav.handleJumpToApprovalAnchor}
              onApprove={ctrl.approvePendingItem}
              onApproveModified={ctrl.approveModifiedPendingItem}
              onReject={ctrl.rejectPendingItem}
              onBatchApprove={ctrl.batchApprovePendingItems}
              onBatchReject={ctrl.batchRejectPendingItems}
              onHeightChange={nav.handleDockHeightChange}
              onSelectedChange={setSelectedDockApprovalId}
              onConcurrentResolved={handleConcurrentApprovalResolved}
            />
          )}

          {/* Bottom Composer / Running Emergency Stop */}
          <ChatComposer
            disabled={ctrl.loading}
            isRunning={ctrl.isRunning}
            isSending={ctrl.isSendingMessage}
            pendingApprovalsCount={ctrl.pendingApprovals.length}
            boundNodeCount={ctrl.boundNodes.length}
            supportsVision={ctrl.supportsVision}
            activeProviderLabel={
              ctrl.activeProvider
                ? `${ctrl.activeProvider.name} (${ctrl.activeProvider.model_id})`
                : undefined
            }
            draftAttachments={ctrl.draftAttachments}
            onAddFiles={(files) => void ctrl.addDraftFiles(files)}
            onAddPastedLog={ctrl.addPastedTextAsLog}
            onRevertPasteToText={ctrl.revertPasteToText}
            onRemoveDraft={(localId) => void ctrl.removeDraftAttachment(localId)}
            onRetryDraft={(localId) => ctrl.retryDraftAttachment(localId)}
            onPreviewDraft={handlePreviewDraft}
            onOpenAddNode={() => setOpenScopeSignal((n) => n + 1)}
            onSend={(content) => {
              nav.notifyUserSentMessage();
              void ctrl.sendMessage(content);
            }}
            onAbort={() => void ctrl.abortRun()}
          />
        </div>

        {/* Right Column: Collapsible Node Context Panel (300px desktop / Bottom Sheet mobile) */}
        <NodeContextPanel
          sessionId={ctrl.activeSessionId}
          boundNodes={ctrl.boundNodes}
          desktopOpen={rightPanelOpen}
          onCloseDesktop={() => setRightPanelOpen(false)}
          mobileOpen={mobileNodesOpen}
          onCloseMobile={() => setMobileNodesOpen(false)}
          onUpdateNodeContext={ctrl.updateNodeContext}
        />
      </div>
      {/* Image Lightbox Modal (Portal) */}
      <ImageLightbox
        items={lightboxState.items}
        initialIndex={lightboxState.initialIndex}
        open={lightboxState.open}
        onClose={handleCloseLightbox}
      />
      {/* Log Attachment Read-Only Preview Drawer (Portal) */}
      <LogPreviewDrawer
        open={ctrl.logPreviewDrawer.open}
        sessionId={ctrl.logPreviewDrawer.sessionId}
        attachment={ctrl.logPreviewDrawer.attachment}
        highlightStartLine={ctrl.logPreviewDrawer.highlightStartLine}
        highlightEndLine={ctrl.logPreviewDrawer.highlightEndLine}
        onClose={ctrl.closeLogPreview}
      />
      {/* History Session Full-Text Search Modal (Portal, Ctrl/Cmd+K) */}
      <SessionSearchModal
        open={searchModalOpen}
        initialQuery={searchInitialQuery}
        allNodes={ctrl.allNodes}
        onClose={() => setSearchModalOpen(false)}
        onSearch={ctrl.searchSessions}
        onSelectHit={(hit) => {
          setMobileSessionsOpen(false);
          void ctrl.navigateToSearchHit(hit);
        }}
      />
      {/* Session Fork Modal (Portal, z-50) */}
      <ForkSessionModal
        open={Boolean(forkModalAnchor)}
        sessionId={ctrl.activeSessionId}
        sourceTitle={ctrl.activeSession?.title || "新排障会话"}
        anchor={forkModalAnchor}
        onClose={() => setForkModalAnchor(null)}
        onSubmitFork={ctrl.forkSession}
        onForkSuccess={async (res) => {
          setForkModalAnchor(null);
          await ctrl.completeForkSession(res);
        }}
      />
      {/* Session Diagnostics Drawer (z-40, below z-50 ExecutionSnapshotDrawer) */}
      <SessionDiagnosticsDrawer
        open={diagnosticsDrawerOpen}
        sessionId={ctrl.activeSessionId}
        sessionTitle={ctrl.activeSession?.title}
        nodesMap={allNodesMap}
        isChildDrawerOpen={Boolean(snapshotDrawerState.executionId)}
        fetchDiagnostics={ctrl.fetchSessionDiagnostics}
        onClose={() => setDiagnosticsDrawerOpen(false)}
        onOpenExecutionSnapshot={handleOpenExecutionSnapshot}
        onSelectSession={(id) => void ctrl.selectSession(id)}
      />
      {/* Execution Snapshot Drawer for Subagent Step Commands, Slow Commands & Handoff Evidence (z-50) */}
      <ExecutionSnapshotDrawer
        executionId={snapshotDrawerState.executionId}
        initialItem={snapshotDrawerState.initialItem}
        nodesMap={allNodesMap}
        onClose={handleCloseSnapshotDrawer}
      />
    </section>
  );
};

export default WorkbenchPage;
