import React, { useCallback, useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { AlertCircle, AlertTriangle, Info, Loader2, X } from "lucide-react";
import { AutoModeBanner } from "@/pages/workbench/components/AutoModeBanner";
import { ChatComposer } from "@/pages/workbench/components/ChatComposer";
import { ChatStream } from "@/pages/workbench/components/ChatStream";
import { ConversationTimeline } from "@/pages/workbench/components/ConversationTimeline";
import {
  ImageLightbox,
  type LightboxImageItem,
} from "@/pages/workbench/components/ImageLightbox";
import { MobilePendingBar } from "@/pages/workbench/components/MobilePendingBar";
import { NodeContextPanel } from "@/pages/workbench/components/NodeContextPanel";
import { ScrollToBottomButton } from "@/pages/workbench/components/ScrollToBottomButton";
import { SessionSidebar } from "@/pages/workbench/components/SessionSidebar";
import { WorkbenchTopBar } from "@/pages/workbench/components/WorkbenchTopBar";
import type { DraftAttachment } from "@/pages/workbench/types";
import { useWorkbenchController } from "@/pages/workbench/useWorkbenchController";
import { useWorkbenchScrollNavigation } from "@/pages/workbench/useWorkbenchScrollNavigation";

export const WorkbenchPage: React.FC = () => {
  const ctrl = useWorkbenchController();

  const [rightPanelOpen, setRightPanelOpen] = useState(true);
  const [mobileSessionsOpen, setMobileSessionsOpen] = useState(false);
  const [mobileNodesOpen, setMobileNodesOpen] = useState(false);

  const chatViewportRef = useRef<HTMLDivElement>(null);
  const chatScrollRef = useRef<HTMLDivElement>(null);
  const chatContentRef = useRef<HTMLDivElement>(null);
  const [showMobilePendingBar, setShowMobilePendingBar] = useState(false);
  const [highlightedTaskId, setHighlightedTaskId] = useState<string | null>(
    null
  );
  const highlightTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [lightboxState, setLightboxState] = useState<{
    open: boolean;
    items: LightboxImageItem[];
    initialIndex: number;
  }>({ open: false, items: [], initialIndex: 0 });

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
      const readyDrafts = ctrl.draftAttachments.filter(
        (d) => d.status === "ready"
      );
      if (readyDrafts.length === 0) return;
      const idx = Math.max(
        0,
        readyDrafts.findIndex((d) => d.localId === draft.localId)
      );
      const items: LightboxImageItem[] = readyDrafts.map((d) => ({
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
    [ctrl.draftAttachments, handleOpenLightbox]
  );

  const nav = useWorkbenchScrollNavigation({
    activeSessionId: ctrl.activeSessionId,
    loading: ctrl.loading,
    sessionLoading: ctrl.sessionLoading,
    timeline: ctrl.timeline,
    isRunning: ctrl.isRunning,
    scrollContainerRef: chatScrollRef,
    contentWrapperRef: chatContentRef,
    chatViewportRef,
  });

  // Determine whether any pending approval card is currently visible inside the scroll container.
  // If pending approvals exist and none are visible in the viewport, show the mobile sticky bar.
  const evaluatePendingVisibility = useCallback(() => {
    const container = chatScrollRef.current;
    if (!container || ctrl.pendingApprovalCards.length === 0) {
      setShowMobilePendingBar(false);
      return;
    }

    const pendingEls = container.querySelectorAll<HTMLElement>(
      '[data-pending-approval-card="true"]'
    );
    if (pendingEls.length === 0) {
      setShowMobilePendingBar(false);
      return;
    }

    const cRect = container.getBoundingClientRect();
    let anyVisible = false;
    pendingEls.forEach((el) => {
      const r = el.getBoundingClientRect();
      // Consider visible if at least 48px of the card intersects the scroll viewport
      const overlap =
        Math.min(r.bottom, cRect.bottom) - Math.max(r.top, cRect.top);
      if (overlap >= 48) {
        anyVisible = true;
      }
    });

    setShowMobilePendingBar(!anyVisible);
  }, [ctrl.pendingApprovalCards.length]);

  useEffect(() => {
    const container = chatScrollRef.current;
    if (!container) return undefined;

    evaluatePendingVisibility();

    const onScroll = () => evaluatePendingVisibility();
    container.addEventListener("scroll", onScroll, { passive: true });
    window.addEventListener("resize", onScroll);

    const raf = requestAnimationFrame(evaluatePendingVisibility);
    return () => {
      cancelAnimationFrame(raf);
      container.removeEventListener("scroll", onScroll);
      window.removeEventListener("resize", onScroll);
    };
  }, [evaluatePendingVisibility, ctrl.timeline.length]);

  useEffect(() => {
    return () => {
      if (highlightTimerRef.current) {
        clearTimeout(highlightTimerRef.current);
      }
    };
  }, []);

  const handleJumpToPending = useCallback(() => {
    const firstPending = ctrl.pendingApprovalCards[0];
    if (!firstPending) return;
    const el = document.getElementById(`approval-card-${firstPending.taskId}`);
    if (el) {
      el.scrollIntoView({ behavior: "smooth", block: "center" });
      setHighlightedTaskId(firstPending.taskId);
      if (highlightTimerRef.current) {
        clearTimeout(highlightTimerRef.current);
      }
      highlightTimerRef.current = setTimeout(() => {
        setHighlightedTaskId(null);
      }, 1800);
    }
  }, [ctrl.pendingApprovalCards]);

  return (
    <section
      data-testid="workbench-page"
      className="flex h-[calc(100dvh-3.5rem)] w-full max-w-full flex-col overflow-hidden bg-background text-foreground md:h-screen"
    >
      {/* Top Bar: Session Title + Dynamic Multi-Node Capsules + Scope Picker + Model + Auto-Mode */}
      <WorkbenchTopBar
        sessionId={ctrl.activeSessionId}
        sessionTitle={ctrl.activeSession?.title || "AI 排障工作台"}
        onRenameSession={(title) => void ctrl.renameSession(title)}
        allNodes={ctrl.allNodes}
        boundNodes={ctrl.boundNodes}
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
        autoModeRemainingSec={ctrl.autoModeRemainingSec}
        onEnableAutoMode={(mins) => void ctrl.enableAutoMode(mins)}
        onDisableAutoMode={() => void ctrl.disableAutoMode()}
        rightPanelOpen={rightPanelOpen}
        onToggleRightPanel={() => setRightPanelOpen((prev) => !prev)}
        onOpenMobileSessions={() => setMobileSessionsOpen(true)}
        onOpenMobileNodes={() => setMobileNodesOpen(true)}
      />

      {/* Persistent Amber-Red Temporary Auto-Mode Countdown Banner */}
      <AutoModeBanner
        active={ctrl.isAutoModeActive}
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
      <div className="flex min-h-0 min-w-0 flex-1 overflow-hidden">
        {/* Left Column: Historical Sessions (240px desktop / slide-out drawer mobile) */}
        <SessionSidebar
          sessions={ctrl.sessions}
          activeSessionId={ctrl.activeSessionId}
          onSelect={(id) => void ctrl.selectSession(id)}
          onCreate={() => void ctrl.createSession()}
          onDelete={(id) => void ctrl.deleteSession(id)}
          onRename={(id, title) => void ctrl.renameSession(title, id)}
          mobileOpen={mobileSessionsOpen}
          onCloseMobile={() => setMobileSessionsOpen(false)}
        />

        {/* Center Column: Main Troubleshooting Stream + Mobile Pending Bar + Composer */}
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
                  highlightedTaskId={highlightedTaskId}
                  highlightedTurnId={nav.highlightedTurnId}
                  reserveTimelineSpace={nav.showTimeline}
                  rollupState={ctrl.activeSession?.rollupState ?? null}
                  reasoningExpandedById={ctrl.reasoningExpandedById}
                  onToggleReasoning={ctrl.toggleReasoningPanel}
                  localPreviewUrlByAttachmentId={
                    ctrl.localPreviewUrlByAttachmentId
                  }
                  onRemotePreviewLoaded={ctrl.handleRemotePreviewLoaded}
                  onOpenLightbox={handleOpenLightbox}
                  onSubmitApproval={ctrl.submitApproval}
                  onSubmitBatchL2={ctrl.submitBatchL2}
                  onCancelTask={ctrl.cancelTask}
                  onContinueSteps={() => void ctrl.continueSteps(10)}
                  onSummarizeNow={() => void ctrl.summarizeNow()}
                  onQuickPrompt={(prompt) => {
                    nav.notifyUserSentMessage();
                    void ctrl.sendMessage(prompt);
                  }}
                />

                {/* Right-side Multi-Turn Conversation Timeline (DeepSeek-style) */}
                <ConversationTimeline
                  turns={nav.turns}
                  activeTurnId={nav.activeTurnId}
                  visible={nav.showTimeline}
                  maxPanelHeightPx={nav.timelineMaxHeightPx}
                  onSelectTurn={nav.handleSelectTurn}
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

          {/* Mobile (< 768px) Sticky Pending Approval Locator Bar */}
          <MobilePendingBar
            pendingCount={ctrl.pendingApprovalCards.length}
            visible={showMobilePendingBar}
            onJumpToPending={handleJumpToPending}
          />

          {/* Bottom Composer / Running Emergency Stop */}
          <ChatComposer
            disabled={ctrl.loading}
            isRunning={ctrl.isRunning}
            isSending={ctrl.isSendingMessage}
            boundNodeCount={ctrl.boundNodes.length}
            supportsVision={ctrl.supportsVision}
            activeProviderLabel={
              ctrl.activeProvider
                ? `${ctrl.activeProvider.name} (${ctrl.activeProvider.model_id})`
                : undefined
            }
            draftAttachments={ctrl.draftAttachments}
            onAddFiles={(files) => void ctrl.addDraftFiles(files)}
            onRemoveDraft={(localId) => void ctrl.removeDraftAttachment(localId)}
            onRetryDraft={(localId) => ctrl.retryDraftAttachment(localId)}
            onPreviewDraft={handlePreviewDraft}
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
    </section>
  );
};

export default WorkbenchPage;
