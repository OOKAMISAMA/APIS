package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	cancelCommandTimeout = 3 * time.Second
	blocksEnvelopeVer    = 1
)

// OrchestratorConfig configures the multi-node ReAct AI orchestration engine.
type OrchestratorConfig struct {
	Store            store.Store
	Dispatcher       CommandDispatcher
	Guard            guard.Evaluator
	LLMClient        LLMClient
	UnifiedLLMClient wire.LLMClient
	ClientFactory    LLMClientFactory
	ProviderFactory  ProviderClientBuilder
	MasterKey        []byte
	TruncateConfig   TruncateConfig
	DefaultMaxSteps  int
	Now                     func() time.Time
	SleepFn                 func(ctx context.Context, d time.Duration) error
	CacheWarmingInterval    time.Duration
	CacheWarmingMaxRefreshes int
	AutoTitleTimeout        time.Duration
	EventSink               func(Event)
	Logger                  *slog.Logger
}

type activeSessionRun struct {
	sessionID string
	cancel    context.CancelFunc

	mu              sync.Mutex
	tasks           map[string]string // taskID -> nodeID
	warmingSnap     *warmingSnapshot
	approvalWaiters int
	warmer          *approvalWarmer
	titleResolved   resolvedLLM
	titleHint       string
}

func (r *activeSessionRun) setAutoTitleHint(resolved resolvedLLM, hint string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.titleResolved = resolved
	r.titleHint = hint
	r.mu.Unlock()
}

func (r *activeSessionRun) autoTitleHint() (resolvedLLM, string) {
	if r == nil {
		return resolvedLLM{}, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.titleResolved, r.titleHint
}

func (r *activeSessionRun) setWarmingSnapshot(snap *warmingSnapshot) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.warmingSnap = snap
	r.mu.Unlock()
}

func (r *activeSessionRun) acquireApprovalWarmer(startFn func(snap *warmingSnapshot) *approvalWarmer) func() {
	if r == nil || startFn == nil {
		return func() {}
	}
	r.mu.Lock()
	r.approvalWaiters++
	if r.approvalWaiters == 1 && r.warmer == nil && r.warmingSnap != nil {
		r.warmer = startFn(r.warmingSnap)
	}
	r.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.approvalWaiters > 0 {
				r.approvalWaiters--
			}
			var toStop *approvalWarmer
			if r.approvalWaiters == 0 && r.warmer != nil {
				toStop = r.warmer
				r.warmer = nil
			}
			r.mu.Unlock()
			if toStop != nil {
				toStop.Stop()
			}
		})
	}
}

func (r *activeSessionRun) stopAllWarmers() {
	if r == nil {
		return
	}
	r.mu.Lock()
	toStop := r.warmer
	r.warmer = nil
	r.warmingSnap = nil
	r.mu.Unlock()
	if toStop != nil {
		toStop.Stop()
	}
}

func (r *activeSessionRun) addTask(taskID, nodeID string) {
	r.mu.Lock()
	r.tasks[taskID] = nodeID
	r.mu.Unlock()
}

func (r *activeSessionRun) removeTask(taskID string) {
	r.mu.Lock()
	delete(r.tasks, taskID)
	r.mu.Unlock()
}

func (r *activeSessionRun) snapshotTasks() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[string]string, len(r.tasks))
	for k, v := range r.tasks {
		cp[k] = v
	}
	return cp
}

type approvalOutcome struct {
	decision ApprovalDecision
	reeval   *guard.Result
}

type pendingEntry struct {
	info       PendingApproval
	decisionCh chan approvalOutcome
}

type autoTimerEntry struct {
	gen   uint64
	until time.Time
	timer *time.Timer
}

// Orchestrator drives multi-node ReAct troubleshooting loops, deterministic
// Shell AST guard evaluation, human-in-the-loop approvals, temporary session
// auto-mode expiry, step-limit circuit breaking, and one-click abort.
type Orchestrator struct {
	store                store.Store
	dispatcher           CommandDispatcher
	guard                guard.Evaluator
	defaultClient        LLMClient
	defaultUnifiedClient wire.LLMClient
	clientFactory        LLMClientFactory
	providerFactory      ProviderClientBuilder
	masterKey            []byte
	truncateCfg          TruncateConfig
	defaultMaxSteps      int
	nowFn                func() time.Time
	sleepFn              func(ctx context.Context, d time.Duration) error
	warmingInterval      time.Duration
	warmingMaxRefreshes  int
	autoTitleTimeout     time.Duration
	breaker              *AffinityBreaker
	globalSink           func(Event)
	logger               *slog.Logger

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu             sync.Mutex
	closed         bool
	activeRuns     map[string]*activeSessionRun
	pending        map[string]*pendingEntry
	autoTimers     map[string]*autoTimerEntry
	titleInFlight  map[string]struct{}
	titleAttempted map[string]struct{}
	timerSeq       uint64
	bgWG           sync.WaitGroup
}

// NewOrchestrator constructs a new AI Orchestrator.
func NewOrchestrator(cfg OrchestratorConfig) (*Orchestrator, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new orchestrator: nil store: %w", ErrInvalidConfig)
	}
	if cfg.Dispatcher == nil {
		return nil, fmt.Errorf("new orchestrator: nil dispatcher: %w", ErrInvalidConfig)
	}
	if cfg.Guard == nil {
		return nil, fmt.Errorf("new orchestrator: nil guard: %w", ErrInvalidConfig)
	}

	maxSteps := cfg.DefaultMaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxToolSteps
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	sleepFn := cfg.SleepFn
	if sleepFn == nil {
		sleepFn = jitteredSleep
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	var keyCopy []byte
	if len(cfg.MasterKey) > 0 {
		if len(cfg.MasterKey) != 32 {
			return nil, fmt.Errorf("new orchestrator: invalid master key length: %w", ErrInvalidConfig)
		}
		keyCopy = make([]byte, len(cfg.MasterKey))
		copy(keyCopy, cfg.MasterKey)
	}

	provFactory := cfg.ProviderFactory
	if provFactory == nil && cfg.ClientFactory == nil && len(keyCopy) == 32 {
		enc, err := store.NewEncryptor(keyCopy)
		if err != nil {
			return nil, fmt.Errorf("new orchestrator: init encryptor: %w", err)
		}
		defaultFactory, err := providers.NewClientFactory(netguard.Config{Policy: netguard.PolicyBalanced}, enc, nil)
		if err != nil {
			return nil, fmt.Errorf("new orchestrator: init default client factory: %w", err)
		}
		provFactory = defaultFactory
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	autoTitleTimeout := cfg.AutoTitleTimeout
	if autoTitleTimeout <= 0 {
		autoTitleTimeout = DefaultAutoTitleTimeout
	}

	return &Orchestrator{
		store:                cfg.Store,
		dispatcher:           cfg.Dispatcher,
		guard:                cfg.Guard,
		defaultClient:        cfg.LLMClient,
		defaultUnifiedClient: cfg.UnifiedLLMClient,
		clientFactory:        cfg.ClientFactory,
		providerFactory:      provFactory,
		masterKey:            keyCopy,
		truncateCfg:          cfg.TruncateConfig.withDefaults(),
		defaultMaxSteps:      maxSteps,
		nowFn:                nowFn,
		sleepFn:              sleepFn,
		warmingInterval:      cfg.CacheWarmingInterval,
		warmingMaxRefreshes:  cfg.CacheWarmingMaxRefreshes,
		autoTitleTimeout:     autoTitleTimeout,
		breaker:              NewAffinityBreaker(nowFn),
		globalSink:           cfg.EventSink,
		logger:               logger,
		baseCtx:              baseCtx,
		baseCancel:           baseCancel,
		activeRuns:           make(map[string]*activeSessionRun),
		pending:              make(map[string]*pendingEntry),
		autoTimers:           make(map[string]*autoTimerEntry),
		titleInFlight:        make(map[string]struct{}),
		titleAttempted:       make(map[string]struct{}),
	}, nil
}

// Close aborts all active orchestration runs and stops background auto-mode timers.
func (o *Orchestrator) Close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true

	runs := make([]*activeSessionRun, 0, len(o.activeRuns))
	for _, r := range o.activeRuns {
		runs = append(runs, r)
	}
	timers := make([]*time.Timer, 0, len(o.autoTimers))
	for id, t := range o.autoTimers {
		if t.timer != nil {
			timers = append(timers, t.timer)
		}
		delete(o.autoTimers, id)
	}
	o.mu.Unlock()

	for _, t := range timers {
		t.Stop()
	}
	for _, r := range runs {
		r.cancel()
		tasks := r.snapshotTasks()
		for taskID, nodeID := range tasks {
			cancelCtx, cancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
			_ = o.dispatcher.CancelCommand(cancelCtx, nodeID, taskID)
			cancel()
		}
	}
	o.baseCancel()
	o.bgWG.Wait()
	return nil
}

// RunTurn persists a new user message in sessionID and executes the ReAct loop
// until completion, step-limit circuit break, abort, or error.
func (o *Orchestrator) RunTurn(
	ctx context.Context,
	sessionID string,
	userContent string,
	opts RunOptions,
) (*RunResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("run turn: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("run turn: empty session_id: %w", ErrInvalidConfig)
	}
	userContent = strings.TrimSpace(userContent)
	if userContent == "" {
		return nil, fmt.Errorf("run turn: empty user content: %w", ErrInvalidConfig)
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("run turn %q: %w", sessionID, ErrSessionNotFound)
		}
		return nil, fmt.Errorf("run turn load session %q: %w", sessionID, err)
	}

	resolved, err := o.resolveLLMClient(ctx, sess, opts)
	if err != nil {
		return nil, err
	}

	run, runCtx, err := o.acquireSessionRun(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer o.releaseSessionRun(sessionID, run)

	now := o.now()
	userMsg := &store.Message{
		ID:            newID("msg"),
		SessionID:     sessionID,
		Role:          store.RoleUser,
		Content:       userContent,
		ToolCallsJSON: "[]",
		CreatedAt:     now,
	}
	if err := o.store.Messages().Create(runCtx, userMsg); err != nil {
		return nil, fmt.Errorf("persist user message: %w", err)
	}

	sess.UpdatedAt = now
	if err := o.store.Sessions().Update(runCtx, sess); err != nil {
		return nil, fmt.Errorf("touch session updated_at: %w", err)
	}

	maxSteps := o.resolveMaxSteps(opts.MaxSteps, sess, runCtx)
	return o.runLoop(runCtx, run, sessionID, resolved, maxSteps, opts.EventSink)
}

// ContinueTurn resumes a step-limit-paused session for extraSteps (default 10)
// additional tool-calling steps without adding a new user message.
func (o *Orchestrator) ContinueTurn(
	ctx context.Context,
	sessionID string,
	extraSteps int,
	opts RunOptions,
) (*RunResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("continue turn: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("continue turn: empty session_id: %w", ErrInvalidConfig)
	}
	if extraSteps <= 0 {
		extraSteps = DefaultContinueSteps
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("continue turn %q: %w", sessionID, ErrSessionNotFound)
		}
		return nil, fmt.Errorf("continue turn load session %q: %w", sessionID, err)
	}

	resolved, err := o.resolveLLMClient(ctx, sess, opts)
	if err != nil {
		return nil, err
	}

	run, runCtx, err := o.acquireSessionRun(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer o.releaseSessionRun(sessionID, run)

	return o.runLoop(runCtx, run, sessionID, resolved, extraSteps, opts.EventSink)
}

// SummarizeTurn forces a single tool-free LLM completion over existing session
// evidence, typically invoked after reaching the 15-step circuit breaker.
func (o *Orchestrator) SummarizeTurn(
	ctx context.Context,
	sessionID string,
	opts RunOptions,
) (*RunResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("summarize turn: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("summarize turn: empty session_id: %w", ErrInvalidConfig)
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("summarize turn %q: %w", sessionID, ErrSessionNotFound)
		}
		return nil, fmt.Errorf("summarize turn load session %q: %w", sessionID, err)
	}

	resolved, err := o.resolveLLMClient(ctx, sess, opts)
	if err != nil {
		return nil, err
	}

	run, runCtx, err := o.acquireSessionRun(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer o.releaseSessionRun(sessionID, run)

	o.emit(opts.EventSink, Event{
		Type:      EventRunStarted,
		SessionID: sessionID,
		Timestamp: o.now(),
	})

	if err := o.preparePromptState(runCtx, sessionID); err != nil {
		o.emit(opts.EventSink, Event{
			Type:      EventRunError,
			SessionID: sessionID,
			Timestamp: o.now(),
			Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
		})
		return nil, err
	}

	sysPrompt, msgs, ephemeralTail, _, sessNow, err := o.buildPromptMessages(runCtx, sessionID, nil)
	if err != nil {
		o.emit(opts.EventSink, Event{
			Type:      EventRunError,
			SessionID: sessionID,
			Timestamp: o.now(),
			Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
		})
		return nil, err
	}
	msgs = append(msgs, wire.UnifiedMessage{
		Role: wire.RoleSystem,
		Blocks: []wire.ContentBlock{
			{
				Type: wire.BlockTypeText,
				Text: "已达到自动排查步数上限。请勿再调用任何工具，直接基于目前已经收集到的命令输出和证据，用清晰的结构总结当前根因判断、已确认事实及后续人工排查/修复建议。",
			},
		},
	})
	msgs = o.transformMessagesForResolved(msgs, resolved)

	baseReq := wire.ChatRequest{
		SessionID:      sessionID,
		Model:          resolved.modelID,
		SystemPrompt:   sysPrompt,
		EphemeralTail:  ephemeralTail,
		Messages:       msgs,
		Temperature:    resolved.temperature,
		MaxTokens:      resolved.maxTokens,
		ThinkingLevel:  resolved.thinkingLevel,
		ThinkingBudget: resolved.thinkingBudget,
	}
	resp, _, _, _, err := o.streamChatWithAffinityBreaker(runCtx, sessionID, resolved, baseReq, sessNow.AffinityEpoch, 0, opts.EventSink)
	if err != nil {
		if runCtx.Err() != nil {
			o.emit(opts.EventSink, Event{
				Type:      EventRunAborted,
				SessionID: sessionID,
				Timestamp: o.now(),
			})
			return &RunResult{SessionID: sessionID, Status: RunStatusAborted}, ErrAborted
		}
		o.emit(opts.EventSink, Event{
			Type:      EventRunError,
			SessionID: sessionID,
			Timestamp: o.now(),
			Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
		})
		return nil, fmt.Errorf("summarize llm call: %w", err)
	}

	visibleContent := extractVisibleText(resp.Blocks)
	reasoningContent := ExtractReasoningText(resp.Blocks)
	origin := resolveAssistantOrigin(resp, resolved.provider, resolved.modelID)
	blocksJSON, err := marshalMessageBlocks(resp.Blocks, origin)
	if err != nil {
		return nil, fmt.Errorf("marshal summary blocks: %w", err)
	}
	o.logTokenUsage(sessionID, resp, origin)
	o.recordSessionCacheUsage(runCtx, sessionID, resp, origin, resolved, sysPrompt, opts.EventSink)

	assistantMsg := &store.Message{
		ID:            newID("msg"),
		SessionID:     sessionID,
		Role:          store.RoleAssistant,
		Content:       visibleContent,
		ToolCallsJSON: "[]",
		BlocksJSON:    blocksJSON,
		CreatedAt:     o.now(),
	}
	if err := o.store.Messages().Create(runCtx, assistantMsg); err != nil {
		return nil, fmt.Errorf("persist summary message: %w", err)
	}

	o.emit(opts.EventSink, Event{
		Type:             EventAssistantMessage,
		SessionID:        sessionID,
		MessageID:        assistantMsg.ID,
		Timestamp:        o.now(),
		Content:          visibleContent,
		ReasoningContent: reasoningContent,
		Usage:            resp.Usage,
	})
	o.emit(opts.EventSink, Event{
		Type:      EventRunCompleted,
		SessionID: sessionID,
		MessageID: assistantMsg.ID,
		Timestamp: o.now(),
		Content:   visibleContent,
		Usage:     resp.Usage,
	})
	o.maybeTriggerAutoTitle(runCtx, sessionID, resolved, visibleContent, opts.EventSink)

	return &RunResult{
		SessionID:    sessionID,
		Status:       RunStatusCompleted,
		StepsUsed:    0,
		FinalContent: visibleContent,
	}, nil
}

// AbortSession implements one-click abort: cancels the active LLM stream /
// pending approvals for sessionID and dispatches EXEC_CANCEL to all running
// agent tasks in that session.
func (o *Orchestrator) AbortSession(ctx context.Context, sessionID string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("abort session: empty session_id: %w", ErrInvalidConfig)
	}

	o.mu.Lock()
	run, ok := o.activeRuns[sessionID]
	if ok {
		for taskID, entry := range o.pending {
			if entry.info.SessionID == sessionID {
				delete(o.pending, taskID)
			}
		}
	}
	o.mu.Unlock()

	if !ok {
		return fmt.Errorf("abort session %q: %w", sessionID, ErrNoActiveRun)
	}

	run.cancel()
	tasks := run.snapshotTasks()
	var firstErr error
	for taskID, nodeID := range tasks {
		cancelCtx, cancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
		if err := o.dispatcher.CancelCommand(cancelCtx, nodeID, taskID); err != nil && firstErr == nil {
			firstErr = err
		}
		cancel()
	}
	if firstErr != nil {
		return fmt.Errorf("abort session %q cancel commands: %w", sessionID, firstErr)
	}
	return nil
}

// CancelTask dispatches EXEC_CANCEL for a single running task in sessionID.
func (o *Orchestrator) CancelTask(ctx context.Context, sessionID, taskID string) error {
	if ctx == nil {
		return fmt.Errorf("cancel task: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	taskID = strings.TrimSpace(taskID)
	if sessionID == "" || taskID == "" {
		return fmt.Errorf("cancel task: missing session_id or task_id: %w", ErrInvalidConfig)
	}

	o.mu.Lock()
	run, ok := o.activeRuns[sessionID]
	o.mu.Unlock()
	if !ok {
		return fmt.Errorf("cancel task %q: %w", taskID, ErrNoActiveRun)
	}

	tasks := run.snapshotTasks()
	nodeID, running := tasks[taskID]
	if !running {
		return fmt.Errorf("cancel task %q: %w", taskID, hub.ErrTaskNotFound)
	}
	return o.dispatcher.CancelCommand(ctx, nodeID, taskID)
}

// EnableAutoMode activates temporary session-scoped auto-mode for duration
// (default 15 minutes). L2 commands are auto-approved while active; L3 red-line
// commands remain strictly blocked.
func (o *Orchestrator) EnableAutoMode(
	ctx context.Context,
	sessionID string,
	duration time.Duration,
) (time.Time, error) {
	if ctx == nil {
		return time.Time{}, fmt.Errorf("enable auto mode: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return time.Time{}, fmt.Errorf("enable auto mode: empty session_id: %w", ErrInvalidConfig)
	}
	if duration <= 0 {
		duration = DefaultAutoModeDuration
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return time.Time{}, fmt.Errorf("enable auto mode %q: %w", sessionID, ErrSessionNotFound)
		}
		return time.Time{}, fmt.Errorf("enable auto mode load session %q: %w", sessionID, err)
	}

	now := o.now()
	until := now.Add(duration)
	sess.AutoModeUntil = &until
	sess.UpdatedAt = now
	if err := o.store.Sessions().Update(ctx, sess); err != nil {
		return time.Time{}, fmt.Errorf("enable auto mode persist %q: %w", sessionID, err)
	}

	o.scheduleAutoModeTimer(sessionID, until, duration)
	o.emit(nil, Event{
		Type:      EventAutoModeChanged,
		SessionID: sessionID,
		Timestamp: now,
		AutoUntil: &until,
	})

	return until, nil
}

// DisableAutoMode immediately disables temporary auto-mode for sessionID.
func (o *Orchestrator) DisableAutoMode(ctx context.Context, sessionID string) error {
	if ctx == nil {
		return fmt.Errorf("disable auto mode: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("disable auto mode: empty session_id: %w", ErrInvalidConfig)
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("disable auto mode %q: %w", sessionID, ErrSessionNotFound)
		}
		return fmt.Errorf("disable auto mode load session %q: %w", sessionID, err)
	}

	now := o.now()
	sess.AutoModeUntil = nil
	sess.UpdatedAt = now
	if err := o.store.Sessions().Update(ctx, sess); err != nil {
		return fmt.Errorf("disable auto mode persist %q: %w", sessionID, err)
	}

	o.cancelAutoModeTimer(sessionID)
	o.emit(nil, Event{
		Type:      EventAutoModeChanged,
		SessionID: sessionID,
		Timestamp: now,
		AutoUntil: nil,
	})
	return nil
}

// ListPendingApprovals returns a snapshot of pending command approvals, optionally
// filtered by sessionID (empty string returns all).
func (o *Orchestrator) ListPendingApprovals(sessionID string) []PendingApproval {
	o.mu.Lock()
	defer o.mu.Unlock()

	var out []PendingApproval
	for _, entry := range o.pending {
		if sessionID != "" && entry.info.SessionID != sessionID {
			continue
		}
		out = append(out, entry.info)
	}
	return out
}

// SubmitApproval delivers a human decision (approve, modify, or reject) for a
// pending L2/L3 command. Modified commands are re-evaluated by Guard; L3 commands
// always require ConfirmHighRisk=true.
func (o *Orchestrator) SubmitApproval(ctx context.Context, decision ApprovalDecision) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	decision.TaskID = strings.TrimSpace(decision.TaskID)
	if decision.TaskID == "" {
		return fmt.Errorf("submit approval: empty task_id: %w", ErrInvalidApproval)
	}

	o.mu.Lock()
	entry, ok := o.pending[decision.TaskID]
	if !ok {
		o.mu.Unlock()
		return fmt.Errorf("submit approval %q: %w", decision.TaskID, ErrApprovalNotFound)
	}
	info := entry.info
	o.mu.Unlock()

	var reeval *guard.Result
	switch decision.Action {
	case ApprovalActionApprove:
		if info.RiskLevel == guard.RiskLevelL3 && !decision.ConfirmHighRisk {
			return ErrL3ConfirmationRequired
		}
	case ApprovalActionModify:
		decision.ModifiedCommand = strings.TrimSpace(decision.ModifiedCommand)
		if decision.ModifiedCommand == "" {
			return fmt.Errorf("submit approval %q: empty modified_command: %w", decision.TaskID, ErrInvalidApproval)
		}
		res := o.guard.Evaluate(decision.ModifiedCommand)
		if res.Level == guard.RiskLevelL3 && !decision.ConfirmHighRisk {
			return ErrL3ConfirmationRequired
		}
		reeval = &res
	case ApprovalActionReject:
		decision.RejectReason = strings.TrimSpace(decision.RejectReason)
	default:
		return fmt.Errorf("submit approval %q: unknown action %q: %w", decision.TaskID, decision.Action, ErrInvalidApproval)
	}

	o.mu.Lock()
	cur, stillExists := o.pending[decision.TaskID]
	if !stillExists || cur != entry {
		o.mu.Unlock()
		return fmt.Errorf("submit approval %q: %w", decision.TaskID, ErrApprovalNotFound)
	}
	delete(o.pending, decision.TaskID)
	o.mu.Unlock()

	entry.decisionCh <- approvalOutcome{
		decision: decision,
		reeval:   reeval,
	}
	return nil
}

// SubmitBatchApproval approves or rejects all pending approvals in sessionID,
// enforcing PRD Section 5: batch approve applies only to L2 commands and skips
// any L3 red-line commands (which must be confirmed individually).
func (o *Orchestrator) SubmitBatchApproval(
	ctx context.Context,
	sessionID string,
	action ApprovalAction,
	rejectReason string,
) (applied []string, skippedL3 []string, err error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if action != ApprovalActionApprove && action != ApprovalActionReject {
		return nil, nil, fmt.Errorf("batch approval action %q: %w", action, ErrInvalidApproval)
	}

	items := o.ListPendingApprovals(sessionID)
	for _, item := range items {
		if action == ApprovalActionApprove && item.RiskLevel == guard.RiskLevelL3 {
			skippedL3 = append(skippedL3, item.TaskID)
			continue
		}
		dec := ApprovalDecision{
			TaskID:       item.TaskID,
			Action:       action,
			RejectReason: rejectReason,
		}
		if submitErr := o.SubmitApproval(ctx, dec); submitErr != nil {
			if errors.Is(submitErr, ErrApprovalNotFound) {
				continue
			}
			return applied, skippedL3, submitErr
		}
		applied = append(applied, item.TaskID)
	}
	return applied, skippedL3, nil
}

type toolExecOutcome struct {
	text    string
	isError bool
}

func (o *Orchestrator) runLoop(
	runCtx context.Context,
	run *activeSessionRun,
	sessionID string,
	resolved resolvedLLM,
	maxSteps int,
	sink func(Event),
) (*RunResult, error) {
	o.emit(sink, Event{
		Type:      EventRunStarted,
		SessionID: sessionID,
		Timestamp: o.now(),
		MaxSteps:  maxSteps,
	})

	stepsUsed := 0
	turnRotations := 0
	proactiveRollupDone := false
	contextLengthRecovered := false
	var prevNodeStatuses map[string]store.NodeStatus
	for stepsUsed < maxSteps {
		if runCtx.Err() != nil {
			o.emit(sink, Event{
				Type:      EventRunAborted,
				SessionID: sessionID,
				Timestamp: o.now(),
				StepsUsed: stepsUsed,
			})
			return &RunResult{
				SessionID: sessionID,
				Status:    RunStatusAborted,
				StepsUsed: stepsUsed,
			}, ErrAborted
		}

		// Explicit preparation phase (lazy prefix freeze + out-of-band GlobalContext/NodeContext diff).
		// Kept strictly outside the retryable pure-read buildPromptMessages().
		if err := o.preparePromptState(runCtx, sessionID); err != nil {
			o.emit(sink, Event{
				Type:      EventRunError,
				SessionID: sessionID,
				Timestamp: o.now(),
				Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
			})
			return nil, err
		}

		// Proactive high-watermark Rollup (at most once per RunTurn/ContinueTurn to prevent loops).
		if !proactiveRollupDone {
			rolled, rollupErr := o.maybeProactiveRollup(runCtx, sessionID, resolved, sink)
			if rollupErr != nil && runCtx.Err() != nil {
				o.emit(sink, Event{
					Type:      EventRunAborted,
					SessionID: sessionID,
					Timestamp: o.now(),
					StepsUsed: stepsUsed,
				})
				return &RunResult{
					SessionID: sessionID,
					Status:    RunStatusAborted,
					StepsUsed: stepsUsed,
				}, ErrAborted
			}
			if rolled {
				proactiveRollupDone = true
			}
		}

		sysPrompt, msgs, ephemeralTail, nextNodeStatuses, sessNow, err := o.buildPromptMessages(runCtx, sessionID, prevNodeStatuses)
		if err != nil {
			o.emit(sink, Event{
				Type:      EventRunError,
				SessionID: sessionID,
				Timestamp: o.now(),
				Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
			})
			return nil, err
		}
		prevNodeStatuses = nextNodeStatuses
		msgs = o.transformMessagesForResolved(msgs, resolved)

		baseReq := wire.ChatRequest{
			SessionID:      sessionID,
			Model:          resolved.modelID,
			SystemPrompt:   sysPrompt,
			EphemeralTail:  ephemeralTail,
			Messages:       msgs,
			Tools:          []wire.ToolDefinition{ExecuteCommandToolUnified()},
			ToolChoice:     "auto",
			Temperature:    resolved.temperature,
			MaxTokens:      resolved.maxTokens,
			ThinkingLevel:  resolved.thinkingLevel,
			ThinkingBudget: resolved.thinkingBudget,
		}
		resp, finalEpoch, newTurnRotations, emittedStreamData, err := o.streamChatWithAffinityBreaker(
			runCtx, sessionID, resolved, baseReq, sessNow.AffinityEpoch, turnRotations, sink,
		)
		turnRotations = newTurnRotations
		if err != nil {
			if runCtx.Err() != nil {
				o.emit(sink, Event{
					Type:      EventRunAborted,
					SessionID: sessionID,
					Timestamp: o.now(),
					StepsUsed: stepsUsed,
				})
				return &RunResult{
					SessionID: sessionID,
					Status:    RunStatusAborted,
					StepsUsed: stepsUsed,
				}, ErrAborted
			}
			// Passive self-healing: when upstream rejects with ErrContextLength before any
			// streamed output reached the user, perform one forced Rollup (halving keepRecentTokens)
			// and retry the step transparently.
			if !emittedStreamData && errors.Is(err, wire.ErrContextLength) && !contextLengthRecovered {
				contextLengthRecovered = true
				_, _, _, keepRecent := ComputeRollupWatermarks(resolved.effectiveContextWindow(), resolved.maxTokens)
				forcedKeep := keepRecent / 2
				if forcedKeep <= 0 {
					forcedKeep = 512
				}
				if o.logger != nil {
					o.logger.Warn("upstream context length exceeded; attempting passive rollup self-healing",
						slog.String("session_id", sessionID),
						slog.Int("forced_keep_recent_tokens", forcedKeep),
					)
				}
				if _, rollupErr := o.executeRollup(runCtx, sessionID, resolved, forcedKeep, true, sink); rollupErr == nil {
					continue
				} else if o.logger != nil {
					o.logger.Warn("passive rollup self-healing failed",
						slog.String("session_id", sessionID),
						slog.Any("err", rollupErr),
					)
				}
			}
			o.emit(sink, Event{
				Type:      EventRunError,
				SessionID: sessionID,
				Timestamp: o.now(),
				Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
			})
			return nil, fmt.Errorf("llm stream chat step %d: %w", stepsUsed+1, err)
		}

		visibleContent := extractVisibleText(resp.Blocks)
		reasoningContent := ExtractReasoningText(resp.Blocks)
		toolCalls := extractToolCalls(resp.Blocks)
		toolCallsJSON := "[]"
		if len(toolCalls) > 0 {
			rawTC, marshalErr := json.Marshal(toolCalls)
			if marshalErr != nil {
				return nil, fmt.Errorf("marshal assistant tool calls: %w", marshalErr)
			}
			toolCallsJSON = string(rawTC)
		}

		origin := resolveAssistantOrigin(resp, resolved.provider, resolved.modelID)
		blocksJSON, err := marshalMessageBlocks(resp.Blocks, origin)
		if err != nil {
			return nil, fmt.Errorf("marshal assistant blocks: %w", err)
		}
		o.logTokenUsage(sessionID, resp, origin)
		o.recordSessionCacheUsage(runCtx, sessionID, resp, origin, resolved, sysPrompt, sink)

		assistantMsg := &store.Message{
			ID:            newID("msg"),
			SessionID:     sessionID,
			Role:          store.RoleAssistant,
			Content:       visibleContent,
			ToolCallsJSON: toolCallsJSON,
			BlocksJSON:    blocksJSON,
			CreatedAt:     o.now(),
		}
		if err := o.store.Messages().Create(runCtx, assistantMsg); err != nil {
			if runCtx.Err() != nil {
				o.emit(sink, Event{
					Type:      EventRunAborted,
					SessionID: sessionID,
					Timestamp: o.now(),
					StepsUsed: stepsUsed,
				})
				return &RunResult{SessionID: sessionID, Status: RunStatusAborted, StepsUsed: stepsUsed}, ErrAborted
			}
			return nil, fmt.Errorf("persist assistant message: %w", err)
		}

		o.emit(sink, Event{
			Type:             EventAssistantMessage,
			SessionID:        sessionID,
			MessageID:        assistantMsg.ID,
			Timestamp:        o.now(),
			Content:          visibleContent,
			ReasoningContent: reasoningContent,
			Usage:            resp.Usage,
		})

		// If the LLM produced no tool calls, the troubleshooting turn is complete.
		if len(toolCalls) == 0 {
			o.emit(sink, Event{
				Type:      EventRunCompleted,
				SessionID: sessionID,
				MessageID: assistantMsg.ID,
				Timestamp: o.now(),
				StepsUsed: stepsUsed,
				Content:   visibleContent,
				Usage:     resp.Usage,
			})
			o.maybeTriggerAutoTitle(runCtx, sessionID, resolved, visibleContent, sink)
			return &RunResult{
				SessionID:    sessionID,
				Status:       RunStatusCompleted,
				StepsUsed:    stepsUsed,
				FinalContent: visibleContent,
			}, nil
		}

		// Snapshot scoped nodes once for this round of tool calls.
		scopedNodes, err := o.loadScopedNodeSet(runCtx, sessionID)
		if err != nil {
			return nil, err
		}
		run.setAutoTitleHint(resolved, visibleContent)

		// Record exact replay snapshot for optional approval-scoped cache warming.
		// Strictly scoped to this tool round and cleared immediately once tool calls finish.
		lastCtxTokens := 0
		if resp.Usage != nil {
			lastCtxTokens = resp.Usage.TotalInputTokens()
		} else {
			lastCtxTokens = store.ParseSessionCacheStats(sessNow.CacheStatsJSON).LastContextTokens
		}
		executedReq := baseReq
		executedReq.SessionID = sessionID
		executedReq.AffinityKey = wire.DeriveAffinityKey(sessionID, finalEpoch, AffinityMaxKeyRunes)
		run.setWarmingSnapshot(&warmingSnapshot{
			sessionID:         sessionID,
			resolved:          resolved,
			request:           executedReq,
			lastContextTokens: lastCtxTokens,
		})

		// Execute all tool calls in this round concurrently and collect results
		// in their original order.
		results := make([]toolExecOutcome, len(toolCalls))
		var wg sync.WaitGroup
		for i, tc := range toolCalls {
			wg.Add(1)
			go func(idx int, call ToolCall) {
				defer wg.Done()
				text, isErr := o.executeSingleToolCall(runCtx, run, sessionID, assistantMsg.ID, call, scopedNodes, sink)
				results[idx] = toolExecOutcome{text: text, isError: isErr}
			}(i, tc)
		}
		wg.Wait()
		run.stopAllWarmers()

		if runCtx.Err() != nil {
			o.emit(sink, Event{
				Type:      EventRunAborted,
				SessionID: sessionID,
				Timestamp: o.now(),
				StepsUsed: stepsUsed,
			})
			return &RunResult{
				SessionID: sessionID,
				Status:    RunStatusAborted,
				StepsUsed: stepsUsed,
			}, ErrAborted
		}

		for i, tc := range toolCalls {
			toolBlocksJSON, marshalErr := marshalMessageBlocks([]wire.ContentBlock{
				{
					Type:           wire.BlockTypeToolResult,
					ToolCallID:     tc.ID,
					ToolName:       tc.Function.Name,
					ToolResultText: results[i].text,
					IsError:        results[i].isError,
				},
			}, nil)
			if marshalErr != nil {
				return nil, fmt.Errorf("marshal tool result blocks for %q: %w", tc.ID, marshalErr)
			}

			toolMsg := &store.Message{
				ID:            newID("msg"),
				SessionID:     sessionID,
				Role:          store.RoleTool,
				Content:       results[i].text,
				ToolCallsJSON: marshalToolMessageMeta(tc.ID, tc.Function.Name),
				BlocksJSON:    toolBlocksJSON,
				CreatedAt:     o.now(),
			}
			if err := o.store.Messages().Create(runCtx, toolMsg); err != nil {
				return nil, fmt.Errorf("persist tool message for %q: %w", tc.ID, err)
			}
		}

		stepsUsed++
	}

	o.emit(sink, Event{
		Type:      EventStepLimitReached,
		SessionID: sessionID,
		Timestamp: o.now(),
		StepsUsed: stepsUsed,
		MaxSteps:  maxSteps,
	})
	o.maybeTriggerAutoTitle(runCtx, sessionID, resolved, "", sink)
	return &RunResult{
		SessionID: sessionID,
		Status:    RunStatusPausedStepLimit,
		StepsUsed: stepsUsed,
	}, nil
}

func (o *Orchestrator) executeSingleToolCall(
	runCtx context.Context,
	run *activeSessionRun,
	sessionID string,
	assistantMsgID string,
	tc ToolCall,
	scopedNodes map[string]*store.Node,
	sink func(Event),
) (string, bool) {
	if tc.Function.Name != ExecuteCommandToolName {
		return fmt.Sprintf("错误: 不支持的工具 %q，仅允许调用 %s。", tc.Function.Name, ExecuteCommandToolName), true
	}

	args, err := ParseExecuteCommandArgs(tc.Function.Arguments)
	if err != nil {
		return fmt.Sprintf("错误: 工具参数解析失败: %v", err), true
	}

	node, inScope := scopedNodes[args.NodeID]
	if !inScope {
		return fmt.Sprintf("错误: 节点 %q 不在当前会话作用域内，请先在工作台将其加入会话或改选已绑定节点。", args.NodeID), true
	}

	effectiveStatus := node.Status
	var viaRelay string
	if node.ViaRelayNodeID != nil {
		viaRelay = *node.ViaRelayNodeID
	}
	if live, ok := o.dispatcher.GetNodeState(args.NodeID); ok {
		effectiveStatus = live.Status
		if live.ViaRelayNodeID != "" {
			viaRelay = live.ViaRelayNodeID
		}
	}
	if effectiveStatus == store.NodeStatusRelayLost {
		if viaRelay != "" {
			return fmt.Sprintf("错误: 节点 %q 处于中继失联状态 (relay_lost，上游中继 %s 离线)，当前无法下发命令。", args.NodeID, viaRelay), true
		}
		return fmt.Sprintf("错误: 节点 %q 处于中继失联状态 (relay_lost)，当前无法下发命令。", args.NodeID), true
	}
	if effectiveStatus != store.NodeStatusOnline {
		return fmt.Sprintf("错误: 节点 %q 当前处于离线状态 (%s)，无法执行命令，请检查其他在线节点或调整排查策略。", args.NodeID, effectiveStatus), true
	}

	taskID := newID("task")
	createdAt := o.now()
	originalCmd := args.Command
	guardRes := o.guard.Evaluate(originalCmd)
	autoActive := o.checkAutoModeActive(runCtx, sessionID, sink)

	finalCmd := originalCmd
	finalRisk := guardRes.Level
	var trigger store.TriggerType

	if !guardRes.RequiresApproval(autoActive) {
		if guardRes.Level == guard.RiskLevelL1 {
			trigger = store.TriggerL1Auto
		} else {
			trigger = store.TriggerAutoMode
		}
	} else {
		timeoutSec := protocol.ExecReqPayload{TimeoutSec: args.TimeoutSec}.EffectiveTimeoutSec()
		pendingInfo := PendingApproval{
			TaskID:     taskID,
			SessionID:  sessionID,
			MessageID:  assistantMsgID,
			ToolCallID: tc.ID,
			NodeID:     args.NodeID,
			Command:    originalCmd,
			Reason:     args.Reason,
			TimeoutSec: timeoutSec,
			RiskLevel:  guardRes.Level,
			RuleID:     guardRes.RuleID,
			RiskReason: guardRes.Reason,
			CreatedAt:  createdAt,
		}

		outcome, waitErr := o.waitForApproval(runCtx, run, pendingInfo, sink)
		if waitErr != nil {
			return "命令审批已取消（会话中止）。", true
		}

		o.emit(sink, Event{
			Type:      EventApprovalResolved,
			SessionID: sessionID,
			MessageID: assistantMsgID,
			TaskID:    taskID,
			NodeID:    args.NodeID,
			Timestamp: o.now(),
			Action:    outcome.decision.Action,
			Command:   outcome.decision.ModifiedCommand,
			RiskLevel: finalRisk,
		})

		switch outcome.decision.Action {
		case ApprovalActionReject:
			rejectReason := outcome.decision.RejectReason
			execRec := &store.CommandExecution{
				ID:              taskID,
				SessionID:       sessionID,
				MessageID:       &assistantMsgID,
				NodeID:          args.NodeID,
				OriginalCommand: originalCmd,
				FinalCommand:    originalCmd,
				RiskLevel:       store.RiskLevel(guardRes.Level),
				TriggerType:     store.TriggerRejected,
				RejectReason:    rejectReason,
				Status:          "rejected",
				CreatedAt:       createdAt,
			}
			_ = o.store.CommandExecutions().Create(runCtx, execRec)
			o.emit(sink, Event{
				Type:      EventCommandDone,
				SessionID: sessionID,
				MessageID: assistantMsgID,
				TaskID:    taskID,
				NodeID:    args.NodeID,
				Timestamp: o.now(),
				Command:   originalCmd,
				RiskLevel: guardRes.Level,
				Trigger:   store.TriggerRejected,
				Status:    "rejected",
			})
			if rejectReason != "" {
				return fmt.Sprintf("命令已被用户拒绝执行（原因：%s）。请根据用户的拒绝理由调整方案，不要原样重试被拒绝的命令。", rejectReason), true
			}
			return "命令已被用户拒绝执行。请调整方案或向用户确认下一步操作。", true

		case ApprovalActionModify:
			finalCmd = outcome.decision.ModifiedCommand
			if outcome.reeval != nil {
				finalRisk = outcome.reeval.Level
			}
			trigger = store.TriggerModified

		case ApprovalActionApprove:
			trigger = store.TriggerApproved
		}
	}

	req := protocol.ExecReqPayload{
		TaskID:         taskID,
		Command:        finalCmd,
		TimeoutSec:     args.TimeoutSec,
		MaxOutputBytes: protocol.DefaultMaxOutputBytes,
	}
	req.TimeoutSec = req.EffectiveTimeoutSec()
	req.MaxOutputBytes = req.EffectiveMaxOutputBytes()

	startedAt := o.now()
	startedAtVal := startedAt
	execRec := &store.CommandExecution{
		ID:              taskID,
		SessionID:       sessionID,
		MessageID:       &assistantMsgID,
		NodeID:          args.NodeID,
		OriginalCommand: originalCmd,
		FinalCommand:    finalCmd,
		RiskLevel:       store.RiskLevel(finalRisk),
		TriggerType:     trigger,
		Status:          "running",
		StartedAt:       &startedAtVal,
		CreatedAt:       createdAt,
	}
	if err := o.store.CommandExecutions().Create(runCtx, execRec); err != nil {
		return fmt.Sprintf("错误: 持久化命令审计记录失败: %v", err), true
	}

	o.emit(sink, Event{
		Type:      EventCommandStart,
		SessionID: sessionID,
		MessageID: assistantMsgID,
		TaskID:    taskID,
		NodeID:    args.NodeID,
		Timestamp: startedAt,
		Command:   finalCmd,
		RiskLevel: finalRisk,
		Trigger:   trigger,
		Status:    "running",
	})

	acc := NewOutputAccumulator(req.MaxOutputBytes)
	run.addTask(taskID, args.NodeID)
	taskHandle, err := o.dispatcher.DispatchCommand(runCtx, args.NodeID, req, hub.TaskHandler{
		OnStream: func(payload protocol.ExecStreamPayload) {
			acc.WriteChunk(payload.Chunk)
			o.emit(sink, Event{
				Type:      EventCommandStream,
				SessionID: sessionID,
				MessageID: assistantMsgID,
				TaskID:    taskID,
				NodeID:    args.NodeID,
				Timestamp: o.now(),
				Stream:    payload.Stream,
				Chunk:     payload.Chunk,
			})
		},
	})
	if err != nil {
		run.removeTask(taskID)
		errOut := err.Error()
		durationMS := clampNonNegativeMS(o.now().Sub(startedAt).Milliseconds())
		execRec.Status = "error"
		execRec.OutputText = errOut
		execRec.DurationMS = durationMS
		_ = o.store.CommandExecutions().Update(context.Background(), execRec)
		o.emit(sink, Event{
			Type:       EventCommandDone,
			SessionID:  sessionID,
			MessageID:  assistantMsgID,
			TaskID:     taskID,
			NodeID:     args.NodeID,
			Timestamp:  o.now(),
			Command:    finalCmd,
			RiskLevel:  finalRisk,
			Trigger:    trigger,
			Status:     "error",
			DurationMS: durationMS,
			Error:      errOut,
		})
		return fmt.Sprintf("命令下发至节点 %s 失败: %v", args.NodeID, err), true
	}

	res, waitErr := taskHandle.Wait(runCtx)
	run.removeTask(taskID)

	if waitErr != nil {
		cancelCtx, cancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
		_ = o.dispatcher.CancelCommand(cancelCtx, args.NodeID, taskID)
		cancel()

		pair := SanitizeAndTruncate(acc.String(), o.truncateCfg)
		durationMS := clampNonNegativeMS(o.now().Sub(startedAt).Milliseconds())
		execRec.Status = string(protocol.ExecStatusCanceled)
		execRec.OutputText = pair.AuditText
		execRec.Truncated = acc.Truncated() || pair.AuditTruncated
		execRec.DurationMS = durationMS
		updateCtx, updateCancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
		_ = o.store.CommandExecutions().Update(updateCtx, execRec)
		updateCancel()

		o.emit(sink, Event{
			Type:       EventCommandDone,
			SessionID:  sessionID,
			MessageID:  assistantMsgID,
			TaskID:     taskID,
			NodeID:     args.NodeID,
			Timestamp:  o.now(),
			Command:    finalCmd,
			RiskLevel:  finalRisk,
			Trigger:    trigger,
			Status:     execRec.Status,
			Truncated:  execRec.Truncated,
			DurationMS: durationMS,
		})
		return "命令执行已被人工中止。", true
	}

	pair := SanitizeAndTruncate(acc.String(), o.truncateCfg)
	exitCode := res.ExitCode
	truncated := acc.Truncated() || res.Truncated || pair.AuditTruncated
	durationMS := res.DurationMS
	if durationMS <= 0 {
		durationMS = clampNonNegativeMS(o.now().Sub(startedAt).Milliseconds())
	}
	res.DurationMS = durationMS

	execRec.Status = res.Status
	execRec.ExitCode = &exitCode
	execRec.OutputText = pair.AuditText
	execRec.Truncated = truncated
	execRec.DurationMS = durationMS
	if err := o.store.CommandExecutions().Update(runCtx, execRec); err != nil {
		// Fall back to bounded background context only if runCtx just raced with cancellation.
		updateCtx, updateCancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
		_ = o.store.CommandExecutions().Update(updateCtx, execRec)
		updateCancel()
	}

	o.emit(sink, Event{
		Type:       EventCommandDone,
		SessionID:  sessionID,
		MessageID:  assistantMsgID,
		TaskID:     taskID,
		NodeID:     args.NodeID,
		Timestamp:  o.now(),
		Command:    finalCmd,
		RiskLevel:  finalRisk,
		Trigger:    trigger,
		ExitCode:   &exitCode,
		Status:     res.Status,
		Truncated:  truncated,
		DurationMS: durationMS,
		Error:      res.ErrorMsg,
	})

	isErr := res.Status == protocol.TaskStatusConnectionLost || res.Status == "error"
	return formatToolOutputForLLM(args.NodeID, originalCmd, finalCmd, trigger, res, pair.LLMText), isErr
}

func formatToolOutputForLLM(
	nodeID string,
	originalCmd string,
	finalCmd string,
	trigger store.TriggerType,
	res hub.TaskResult,
	llmOutput string,
) string {
	var b strings.Builder

	if trigger == store.TriggerModified && finalCmd != originalCmd {
		fmt.Fprintf(&b, "[注意] 原建议命令 `%s` 已被运维人员修改为实际执行命令 `%s`。\n", originalCmd, finalCmd)
	}

	if res.Status == protocol.TaskStatusConnectionLost {
		warn := res.ErrorMsg
		if strings.TrimSpace(warn) == "" {
			warn = hub.ConnectionLostWarning
		}
		fmt.Fprintf(&b, "[CONNECTION_LOST] %s\n", warn)
	}

	fmt.Fprintf(&b, "node_id: %s\nstatus: %s\nexit_code: %d\nduration_ms: %d",
		nodeID, res.Status, res.ExitCode, res.DurationMS)
	if res.ErrorMsg != "" && res.Status != protocol.TaskStatusConnectionLost {
		fmt.Fprintf(&b, "\nerror: %s", res.ErrorMsg)
	}
	if llmOutput != "" {
		fmt.Fprintf(&b, "\noutput:\n%s", llmOutput)
	} else {
		b.WriteString("\noutput: (empty)")
	}
	return b.String()
}

func (o *Orchestrator) waitForApproval(
	runCtx context.Context,
	run *activeSessionRun,
	info PendingApproval,
	sink func(Event),
) (approvalOutcome, error) {
	entry := &pendingEntry{
		info:       info,
		decisionCh: make(chan approvalOutcome, 1),
	}

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return approvalOutcome{}, ErrAborted
	}
	o.pending[info.TaskID] = entry
	o.mu.Unlock()

	o.emit(sink, Event{
		Type:      EventApprovalRequired,
		SessionID: info.SessionID,
		MessageID: info.MessageID,
		TaskID:    info.TaskID,
		NodeID:    info.NodeID,
		Timestamp: o.now(),
		Approval:  &info,
		Command:   info.Command,
		RiskLevel: info.RiskLevel,
	})

	if titleResolved, hint := run.autoTitleHint(); titleResolved.client != nil {
		o.maybeTriggerAutoTitle(runCtx, info.SessionID, titleResolved, hint, sink)
	}

	stopWarmer := run.acquireApprovalWarmer(func(snap *warmingSnapshot) *approvalWarmer {
		return o.startApprovalWarmer(runCtx, snap, sink)
	})
	defer stopWarmer()

	select {
	case outcome := <-entry.decisionCh:
		return outcome, nil
	case <-runCtx.Done():
		o.mu.Lock()
		if cur, ok := o.pending[info.TaskID]; ok && cur == entry {
			delete(o.pending, info.TaskID)
		}
		o.mu.Unlock()
		return approvalOutcome{}, runCtx.Err()
	}
}

func (o *Orchestrator) checkAutoModeActive(ctx context.Context, sessionID string, sink func(Event)) bool {
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil || sess.AutoModeUntil == nil {
		return false
	}

	now := o.now()
	if now.Before(*sess.AutoModeUntil) {
		return true
	}

	// Expired: clear AutoModeUntil in SQLite and notify listeners.
	sess.AutoModeUntil = nil
	sess.UpdatedAt = now
	if updateErr := o.store.Sessions().Update(ctx, sess); updateErr == nil {
		o.cancelAutoModeTimer(sessionID)
		o.emit(sink, Event{
			Type:      EventAutoModeExpired,
			SessionID: sessionID,
			Timestamp: now,
		})
	}
	return false
}

func (o *Orchestrator) scheduleAutoModeTimer(sessionID string, until time.Time, duration time.Duration) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if prev, ok := o.autoTimers[sessionID]; ok && prev.timer != nil {
		prev.timer.Stop()
	}
	o.timerSeq++
	gen := o.timerSeq
	var t *time.Timer
	t = time.AfterFunc(duration, func() {
		o.onAutoModeTimerFired(sessionID, gen, until)
	})
	o.autoTimers[sessionID] = &autoTimerEntry{
		gen:   gen,
		until: until,
		timer: t,
	}
	o.mu.Unlock()
}

func (o *Orchestrator) cancelAutoModeTimer(sessionID string) {
	o.mu.Lock()
	if entry, ok := o.autoTimers[sessionID]; ok {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(o.autoTimers, sessionID)
	}
	o.mu.Unlock()
}

func (o *Orchestrator) onAutoModeTimerFired(sessionID string, gen uint64, until time.Time) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	entry, ok := o.autoTimers[sessionID]
	if !ok || entry.gen != gen {
		o.mu.Unlock()
		return
	}
	// Guard against premature wall-clock triggers when tests use a deterministic clock.
	now := o.now()
	if now.Before(until) {
		o.mu.Unlock()
		return
	}
	delete(o.autoTimers, sessionID)
	o.mu.Unlock()

	ctx, cancel := context.WithTimeout(o.baseCtx, 5*time.Second)
	defer cancel()

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil || sess.AutoModeUntil == nil {
		return
	}
	if now.Before(*sess.AutoModeUntil) {
		return
	}

	sess.AutoModeUntil = nil
	sess.UpdatedAt = now
	if err := o.store.Sessions().Update(ctx, sess); err != nil {
		return
	}

	o.emit(nil, Event{
		Type:      EventAutoModeExpired,
		SessionID: sessionID,
		Timestamp: now,
	})
}

func (o *Orchestrator) acquireSessionRun(ctx context.Context, sessionID string) (*activeSessionRun, context.Context, error) {
	runCtx, cancel := context.WithCancel(ctx)
	run := &activeSessionRun{
		sessionID: sessionID,
		cancel:    cancel,
		tasks:     make(map[string]string),
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed {
		cancel()
		return nil, nil, ErrAborted
	}
	if _, busy := o.activeRuns[sessionID]; busy {
		cancel()
		return nil, nil, fmt.Errorf("session %q: %w", sessionID, ErrSessionBusy)
	}
	o.activeRuns[sessionID] = run
	return run, runCtx, nil
}

func (o *Orchestrator) releaseSessionRun(sessionID string, run *activeSessionRun) {
	run.cancel()
	run.stopAllWarmers()
	o.mu.Lock()
	if cur, ok := o.activeRuns[sessionID]; ok && cur == run {
		delete(o.activeRuns, sessionID)
	}
	o.mu.Unlock()
}

type resolvedLLM struct {
	client         wire.LLMClient
	provider       *store.LLMProvider
	modelID        string
	temperature    *float64
	maxTokens      int
	thinkingLevel  wire.ThinkingLevel
	thinkingBudget int
	contextWindow  int
}

func (r resolvedLLM) supportsAffinityRouting() bool {
	if capClient, ok := r.client.(wire.AffinityCapable); ok {
		return capClient.SupportsAffinityRouting()
	}
	if r.provider != nil {
		return providers.SupportsAffinityRoutingForProvider(r.provider)
	}
	return false
}

func (r resolvedLLM) providerID() string {
	if r.provider != nil && strings.TrimSpace(r.provider.ID) != "" {
		return strings.TrimSpace(r.provider.ID)
	}
	return "default"
}

func (r resolvedLLM) effectiveContextWindow() int {
	if r.contextWindow > 0 {
		return r.contextWindow
	}
	return 128_000
}

// IsSessionRunning reports whether sessionID currently has an active orchestration turn.
func (o *Orchestrator) IsSessionRunning(sessionID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.activeRuns[strings.TrimSpace(sessionID)]
	return ok
}

// ResetAffinityBreaker clears in-memory 5xx fault counters and cooldown history for sessionID
// (called when switching LLM provider or manually rotating affinity).
func (o *Orchestrator) ResetAffinityBreaker(sessionID string) {
	if o == nil || o.breaker == nil {
		return
	}
	o.breaker.ResetSession(strings.TrimSpace(sessionID))
}

// RotateSessionAffinity manually bumps a session's affinity_epoch when idle and backed
// by a provider that supports affinity routing.
func (o *Orchestrator) RotateSessionAffinity(ctx context.Context, sessionID, reason string) (int, string, error) {
	if ctx == nil {
		return 0, "", fmt.Errorf("rotate session affinity: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, "", fmt.Errorf("rotate session affinity: empty session_id: %w", ErrInvalidConfig)
	}
	if strings.TrimSpace(reason) == "" {
		reason = EpochBumpReasonManualRotate
	}

	if o.IsSessionRunning(sessionID) {
		return 0, "", fmt.Errorf("rotate session affinity %q: %w", sessionID, ErrSessionBusy)
	}

	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return 0, "", fmt.Errorf("rotate session affinity %q: %w", sessionID, ErrSessionNotFound)
		}
		return 0, "", fmt.Errorf("rotate session affinity load session %q: %w", sessionID, err)
	}

	provider, err := o.loadEffectiveProvider(ctx, sess)
	if err != nil {
		return 0, "", err
	}
	if !providers.SupportsAffinityRoutingForProvider(provider) {
		return 0, "", fmt.Errorf("rotate session affinity %q: %w", sessionID, ErrAffinityNotSupported)
	}

	newEpoch, err := o.bumpSessionAffinityEpoch(ctx, sessionID, reason, nil)
	if err != nil {
		return 0, "", err
	}
	o.ResetAffinityBreaker(sessionID)
	return newEpoch, wire.DeriveAffinityKey(sessionID, newEpoch, AffinityMaxKeyRunes), nil
}

func (o *Orchestrator) loadEffectiveProvider(ctx context.Context, sess *store.Session) (*store.LLMProvider, error) {
	if sess != nil && sess.LLMProviderID != nil && strings.TrimSpace(*sess.LLMProviderID) != "" {
		p, err := o.store.LLMProviders().GetByID(ctx, strings.TrimSpace(*sess.LLMProviderID))
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("load session llm provider %q: %w", *sess.LLMProviderID, err)
		}
	}
	p, err := o.store.LLMProviders().GetDefault(ctx)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load default llm provider: %w", err)
	}
	return p, nil
}

func (o *Orchestrator) resolveLLMClient(
	ctx context.Context,
	sess *store.Session,
	opts RunOptions,
) (resolvedLLM, error) {
	var provider *store.LLMProvider
	if sess.LLMProviderID != nil && *sess.LLMProviderID != "" {
		p, err := o.store.LLMProviders().GetByID(ctx, *sess.LLMProviderID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return resolvedLLM{}, fmt.Errorf("load session llm provider %q: %w", *sess.LLMProviderID, err)
		}
		provider = p
	}
	if provider == nil {
		p, err := o.store.LLMProviders().GetDefault(ctx)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return resolvedLLM{}, fmt.Errorf("load default llm provider: %w", err)
		}
		provider = p
	}

	out := resolvedLLM{}
	if provider != nil {
		cp := *provider
		cp.ApplyDefaults()
		out.provider = &cp
		out.modelID = strings.TrimSpace(cp.ModelID)
		t := cp.Temperature
		out.temperature = &t
		if extra, err := providers.ParseExtraConfig(cp.ExtraConfigJSON); err == nil {
			out.maxTokens = extra.MaxTokens
			out.thinkingLevel = extra.ThinkingLevel
			out.thinkingBudget = extra.ThinkingBudget
			out.contextWindow = providers.ResolveContextWindow(cp.ProviderType, out.modelID, extra)
		} else {
			out.contextWindow = providers.ResolveContextWindow(cp.ProviderType, out.modelID, providers.ProviderExtraConfig{})
		}
	}

	if opts.UnifiedLLMClient != nil {
		out.client = opts.UnifiedLLMClient
		return out, nil
	}
	if opts.LLMClient != nil {
		out.client = adaptLegacyLLMClient(opts.LLMClient)
		return out, nil
	}
	if out.provider != nil {
		if out.provider.AuthType == store.AuthTypeOAuthCodex && strings.TrimSpace(out.provider.OAuthTokensEncrypted) == "" {
			return resolvedLLM{}, fmt.Errorf("Codex OAuth 尚未授权，请先前往设置页完成登录: %w", oauth.ErrOAuthNotConnected)
		}
		if o.providerFactory != nil {
			client, err := o.providerFactory.BuildFromProvider(out.provider)
			if err != nil {
				return resolvedLLM{}, fmt.Errorf("build unified llm client: %w", err)
			}
			out.client = client
			return out, nil
		}
		if o.clientFactory != nil {
			client, err := o.clientFactory(ctx, out.provider)
			if err != nil {
				return resolvedLLM{}, fmt.Errorf("build llm client via factory: %w", err)
			}
			out.client = adaptLegacyLLMClient(client)
			return out, nil
		}
	}
	if o.defaultUnifiedClient != nil {
		out.client = o.defaultUnifiedClient
		return out, nil
	}
	if o.defaultClient != nil {
		out.client = adaptLegacyLLMClient(o.defaultClient)
		return out, nil
	}
	return resolvedLLM{}, ErrNoLLMClient
}

func (o *Orchestrator) resolveMaxSteps(override int, sess *store.Session, ctx context.Context) int {
	if override > 0 {
		return override
	}
	if sess.LLMProviderID != nil && *sess.LLMProviderID != "" {
		if p, err := o.store.LLMProviders().GetByID(ctx, *sess.LLMProviderID); err == nil && p.MaxToolSteps > 0 {
			return p.MaxToolSteps
		}
	}
	if p, err := o.store.LLMProviders().GetDefault(ctx); err == nil && p.MaxToolSteps > 0 {
		return p.MaxToolSteps
	}
	return o.defaultMaxSteps
}

// preparePromptState runs strictly BEFORE LLM inference (outside retryable buildPromptMessages)
// to perform lazy initial prefix freezing and emit single minimal persisted system Deltas when
// GlobalContext, NodeContext, or out-of-band session_nodes changed after freezing.
func (o *Orchestrator) preparePromptState(ctx context.Context, sessionID string) error {
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("prepare prompt state load session %q: %w", sessionID, err)
	}
	globalCtx, err := LoadGlobalContext(ctx, o.store)
	if err != nil {
		return err
	}
	nodeCtxs, err := LoadSessionNodeContexts(ctx, o.store, o.dispatcher, sessionID)
	if err != nil {
		return err
	}

	now := o.now()

	// Lazy freeze on first inference (also handles legacy pre-003 sessions seamlessly).
	if strings.TrimSpace(sess.SystemPromptSnapshot) == "" {
		staticPrompt := BuildStaticSystemPrompt(globalCtx, nodeCtxs)
		meta := BuildPromptSnapshotMeta(globalCtx, nodeCtxs)
		if err := o.store.Sessions().FreezePromptSnapshot(ctx, sessionID, staticPrompt, MarshalPromptSnapshotMeta(meta), now); err != nil {
			return fmt.Errorf("freeze prompt snapshot %q: %w", sessionID, err)
		}
		return nil
	}

	// Already frozen: compute minimal diff against prompt_snapshot_meta_json.
	meta := ParsePromptSnapshotMeta(sess.PromptSnapshotMetaJSON)
	var deltaParts []string
	var uiLabels []string
	metaChanged := false

	normGlobal := NormalizePromptText(globalCtx)
	globalHash := sha256Hex(normGlobal)
	if globalHash != meta.GlobalContextHash {
		if normGlobal == "" {
			deltaParts = append(deltaParts, "[全局运维偏好已清空]\n管理员已清空全局运维偏好（Global Context），后续不再应用旧的全局偏好。")
		} else {
			deltaParts = append(deltaParts, "[全局运维偏好已更新]\n请按以下最新全局运维偏好（Global Context）覆盖旧偏好：\n"+normGlobal)
		}
		uiLabels = append(uiLabels, "全局运维偏好已更新")
		meta.GlobalContextHash = globalHash
		metaChanged = true
	}

	currentByID := make(map[string]NodeContextInfo, len(nodeCtxs))
	for _, n := range nodeCtxs {
		currentByID[n.ID] = n
		card := FormatNodeStaticCard(n)
		cardHash := sha256Hex(card)
		prevHash, existed := meta.KnownNodes[n.ID]
		if !existed {
			deltaParts = append(deltaParts, "[作用域节点新增]\n以下节点已加入当前排障会话，现可对其调用 execute_command：\n"+card)
			uiLabels = append(uiLabels, fmt.Sprintf("新增节点 %s", fallbackText(n.Name, n.ID)))
			meta.KnownNodes[n.ID] = cardHash
			metaChanged = true
		} else if prevHash != cardHash {
			deltaParts = append(deltaParts, "[节点环境信息已更新]\n以下节点的静态属性/环境备忘（Node Context）已更新，请以最新信息为准：\n"+card)
			uiLabels = append(uiLabels, fmt.Sprintf("更新节点 %s 环境信息", fallbackText(n.Name, n.ID)))
			meta.KnownNodes[n.ID] = cardHash
			metaChanged = true
		}
	}

	var removedIDs []string
	for knownID := range meta.KnownNodes {
		if _, stillPresent := currentByID[knownID]; !stillPresent {
			removedIDs = append(removedIDs, knownID)
		}
	}
	slices.Sort(removedIDs)
	for _, remID := range removedIDs {
		deltaParts = append(deltaParts, fmt.Sprintf("[作用域节点移出]\n节点 `%s` 已从当前排障会话移出，后续严禁再对其调用 execute_command。", remID))
		uiLabels = append(uiLabels, fmt.Sprintf("移出节点 %s", remID))
		delete(meta.KnownNodes, remID)
		metaChanged = true
	}

	if !metaChanged {
		return nil
	}

	if len(deltaParts) > 0 {
		llmText := strings.Join(deltaParts, "\n\n")
		blocksJSON, err := marshalMessageBlocks([]wire.ContentBlock{
			{Type: wire.BlockTypeText, Text: llmText},
		}, nil)
		if err != nil {
			return fmt.Errorf("marshal prompt delta blocks: %w", err)
		}
		uiContent := "— " + strings.Join(uiLabels, "；") + " —"
		deltaMsg := &store.Message{
			ID:            newID("msg"),
			SessionID:     sessionID,
			Role:          store.RoleSystem,
			Content:       uiContent,
			ToolCallsJSON: "[]",
			BlocksJSON:    blocksJSON,
			CreatedAt:     now,
		}
		if err := o.store.Messages().Create(ctx, deltaMsg); err != nil {
			return fmt.Errorf("persist prompt delta message: %w", err)
		}
	}

	if err := o.store.Sessions().UpdatePromptSnapshotMeta(ctx, sessionID, MarshalPromptSnapshotMeta(meta), now); err != nil {
		return fmt.Errorf("update prompt snapshot meta %q: %w", sessionID, err)
	}
	return nil
}

// buildPromptMessages is strictly PURE READ (zero database write side effects) so it can
// be safely called on retries or inspections without duplicating messages or mutating state.
func (o *Orchestrator) buildPromptMessages(
	ctx context.Context,
	sessionID string,
	prevNodeStatuses map[string]store.NodeStatus,
) (string, []wire.UnifiedMessage, string, map[string]store.NodeStatus, *store.Session, error) {
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return "", nil, "", nil, nil, fmt.Errorf("load session %q: %w", sessionID, err)
	}
	nodeCtxs, err := LoadSessionNodeContexts(ctx, o.store, o.dispatcher, sessionID)
	if err != nil {
		return "", nil, "", nil, nil, err
	}

	sysPrompt := sess.SystemPromptSnapshot
	if strings.TrimSpace(sysPrompt) == "" {
		globalCtx, err := LoadGlobalContext(ctx, o.store)
		if err != nil {
			return "", nil, "", nil, nil, err
		}
		sysPrompt = BuildStaticSystemPrompt(globalCtx, nodeCtxs)
	}

	history, err := o.store.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		return "", nil, "", nil, nil, fmt.Errorf("load session messages %q: %w", sessionID, err)
	}

	activeHistory, anchorActive, anchorMissing := sliceActiveHistory(history, sess.RollupAnchorMessageID)
	if anchorMissing && o.logger != nil {
		o.logger.Warn("rollup anchor missing from session messages; falling back to full history",
			slog.String("session_id", sessionID),
			slog.String("rollup_anchor_message_id", sess.RollupAnchorMessageID),
		)
	}

	msgs := make([]wire.UnifiedMessage, 0, len(activeHistory)+1)
	if anchorActive {
		if checkpoint := FormatRollupCheckpointMessage(sess.RollupSummaryText); checkpoint != "" {
			msgs = append(msgs, wire.UnifiedMessage{
				Role: wire.RoleUser,
				Blocks: []wire.ContentBlock{
					{Type: wire.BlockTypeText, Text: checkpoint},
				},
			})
		}
	}

	seenNonSystem := anchorActive
	for _, m := range activeHistory {
		if m == nil {
			continue
		}
		// Skip leading pre-freeze system scope-change dividers that precede the first
		// user/assistant/tool message: lazy initial freeze has already captured the final
		// bound nodes into the static SystemPromptSnapshot.
		if !seenNonSystem {
			if m.Role == store.RoleSystem {
				continue
			}
			seenNonSystem = true
		}
		if msg, ok := reconstructUnifiedMessageFromBlocks(m); ok {
			msgs = append(msgs, msg)
			continue
		}
		// Backwards-compatible fallback for historical rows where blocks_json == "".
		if msg, ok := reconstructLegacyMessage(m); ok {
			msgs = append(msgs, msg)
		}
	}

	var ephemeralTail string
	var nextStatuses map[string]store.NodeStatus
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == wire.RoleUser {
		// New user turn: attach full L2 live node telemetry once.
		ephemeralTail = BuildEphemeralNodeTelemetry(nodeCtxs)
		_, nextStatuses = BuildEphemeralTopologyAlert(nodeCtxs, nil)
	} else {
		// Consecutive ReAct tool step: skip routine heartbeat jitter; emit only critical topology transitions.
		ephemeralTail, nextStatuses = BuildEphemeralTopologyAlert(nodeCtxs, prevNodeStatuses)
	}

	return sysPrompt, msgs, ephemeralTail, nextStatuses, sess, nil
}

func (o *Orchestrator) streamChatWithAffinityBreaker(
	runCtx context.Context,
	sessionID string,
	resolved resolvedLLM,
	baseReq wire.ChatRequest,
	currentEpoch int,
	turnRotations int,
	sink func(Event),
) (*wire.ChatResponse, int, int, bool, error) {
	supportsAffinity := resolved.supportsAffinityRouting()
	providerID := resolved.providerID()

	for attempt := 0; attempt < 3; attempt++ {
		req := baseReq
		req.SessionID = sessionID
		req.AffinityKey = wire.DeriveAffinityKey(sessionID, currentEpoch, AffinityMaxKeyRunes)

		emittedStreamData := false
		resp, err := resolved.client.StreamChat(runCtx, req, func(ev wire.StreamEvent) {
			if delta, ok := mapStreamEventToDelta(ev); ok {
				emittedStreamData = true
				d := delta
				o.emit(sink, Event{
					Type:      EventAssistantDelta,
					SessionID: sessionID,
					Timestamp: o.now(),
					Delta:     &d,
				})
			}
		})
		if err == nil {
			o.breaker.RecordSuccess(sessionID, providerID)
			return resp, currentEpoch, turnRotations, emittedStreamData, nil
		}

		if runCtx.Err() != nil {
			return nil, currentEpoch, turnRotations, emittedStreamData, err
		}
		if !IsStickyUpstreamFault(err) {
			return nil, currentEpoch, turnRotations, emittedStreamData, err
		}
		if emittedStreamData {
			// Already streamed visible content to the user: never silently retry to prevent duplicated output.
			o.breaker.RecordStickyFailure(sessionID, providerID)
			return nil, currentEpoch, turnRotations, true, err
		}

		o.breaker.RecordStickyFailure(sessionID, providerID)

		if attempt == 0 {
			// Retry 1: same epoch after 500ms backoff to protect warm cache against transient glitches.
			if sleepErr := o.sleepFn(runCtx, AffinityRetryDelaySameEpoch); sleepErr != nil {
				return nil, currentEpoch, turnRotations, false, sleepErr
			}
			continue
		}

		if attempt == 1 {
			if supportsAffinity {
				if !o.breaker.CanRotate(sessionID, providerID, turnRotations) {
					// Cooldown guard active (3 rotations / 5min or 1 rotation / turn): prevent rotation storm.
					if o.logger != nil {
						o.logger.Warn("affinity auto-rotation suppressed by cooldown guard",
							slog.String("session_id", sessionID),
							slog.String("provider_id", providerID),
							slog.Int("affinity_epoch", currentEpoch),
						)
					}
					return nil, currentEpoch, turnRotations, false, err
				}
				if sleepErr := o.sleepFn(runCtx, AffinityRetryDelayRotated); sleepErr != nil {
					return nil, currentEpoch, turnRotations, false, sleepErr
				}
				newEpoch, bumpErr := o.bumpSessionAffinityEpoch(runCtx, sessionID, EpochBumpReasonUpstream5xx, sink)
				if bumpErr != nil {
					return nil, currentEpoch, turnRotations, false, err
				}
				currentEpoch = newEpoch
				turnRotations++
				o.breaker.RecordRotation(sessionID, providerID)
				continue
			}

			// Provider does NOT support affinity routing (e.g. direct Claude/Gemini/Ollama):
			// perform backoff retry with identical configuration; NEVER bump epoch or emit rotation SSE.
			if sleepErr := o.sleepFn(runCtx, AffinityRetryDelayRotated); sleepErr != nil {
				return nil, currentEpoch, turnRotations, false, sleepErr
			}
			continue
		}

		return nil, currentEpoch, turnRotations, false, err
	}

	return nil, currentEpoch, turnRotations, false, ErrAborted
}

func (o *Orchestrator) bumpSessionAffinityEpoch(
	ctx context.Context,
	sessionID string,
	reason string,
	sink func(Event),
) (int, error) {
	now := o.now()
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("bump affinity epoch load session %q: %w", sessionID, err)
	}
	stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	stats.LastEpochBumpReason = reason
	stats.LastEpochBumpedAt = &now

	newEpoch, err := o.store.Sessions().BumpAffinityEpoch(ctx, sessionID, store.MarshalSessionCacheStats(stats), now)
	if err != nil {
		return 0, fmt.Errorf("bump affinity epoch %q: %w", sessionID, err)
	}

	affKey := wire.DeriveAffinityKey(sessionID, newEpoch, AffinityMaxKeyRunes)
	supported := true
	o.emit(sink, Event{
		Type:                    EventSessionAffinityChanged,
		SessionID:               sessionID,
		Timestamp:               now,
		AffinityEpoch:           &newEpoch,
		AffinityKey:             affKey,
		SupportsAffinityRouting: &supported,
		Reason:                  reason,
		CacheStats:              &stats,
	})
	return newEpoch, nil
}

func (o *Orchestrator) recordSessionCacheUsage(
	ctx context.Context,
	sessionID string,
	resp *wire.ChatResponse,
	origin *wire.MessageOrigin,
	resolved resolvedLLM,
	sysPrompt string,
	sink func(Event),
) {
	if resp == nil || resp.Usage == nil {
		return
	}
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return
	}

	u := *resp.Usage
	clamp0 := func(v int) int {
		if v < 0 {
			return 0
		}
		return v
	}

	inTok := clamp0(u.InputTokens)
	cacheRead := clamp0(u.CacheReadTokens)
	cacheWrite := clamp0(u.CacheWriteTokens)
	outTok := clamp0(u.OutputTokens)
	totalIn := u.TotalInputTokens()
	hitRate := u.CacheHitRate()

	stats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	prevRequests := stats.Requests
	prevModel := stats.LastModelID

	stats.Version = 1
	stats.Requests++
	if cacheRead > 0 {
		stats.CacheHitRequests++
	}
	stats.TotalInputTokens += int64(inTok)
	stats.TotalCacheReadTokens += int64(cacheRead)
	stats.TotalCacheWriteTokens += int64(cacheWrite)
	stats.TotalOutputTokens += int64(outTok)
	stats.LastInputTokens = inTok
	stats.LastCacheReadTokens = cacheRead
	stats.LastCacheWriteTokens = cacheWrite
	stats.LastContextTokens = totalIn
	stats.LastHitRate = hitRate

	totalAllIn := stats.TotalInputTokens + stats.TotalCacheReadTokens + stats.TotalCacheWriteTokens
	if totalAllIn > 0 {
		stats.AvgHitRate = float64(stats.TotalCacheReadTokens) / float64(totalAllIn)
	}
	if origin != nil {
		if origin.ProviderType != "" {
			stats.LastProviderType = string(origin.ProviderType)
		}
		if origin.ModelID != "" {
			stats.LastModelID = origin.ModelID
		}
	}
	if stats.LastModelID == "" {
		stats.LastModelID = resolved.modelID
	}

	// Structured diagnostic warning on unexpected cache miss across repeated same-model steps.
	if o.logger != nil && prevRequests > 0 && prevModel != "" && prevModel == stats.LastModelID && cacheRead == 0 && totalIn > 2048 {
		prefixHash := sha256Hex(sysPrompt)
		if len(prefixHash) > 16 {
			prefixHash = prefixHash[:16]
		}
		o.logger.Warn("unexpected prompt cache miss on repeated same-model turn",
			slog.String("session_id", sessionID),
			slog.String("model", stats.LastModelID),
			slog.Int("total_input_tokens", totalIn),
			slog.Int("cache_write_tokens", cacheWrite),
			slog.String("prefix_hash", prefixHash),
		)
	}

	now := o.now()
	if err := o.store.Sessions().UpdateCacheStats(ctx, sessionID, store.MarshalSessionCacheStats(stats), now); err != nil {
		if o.logger != nil {
			o.logger.Warn("persist session cache stats failed", slog.String("session_id", sessionID), slog.Any("err", err))
		}
		return
	}

	ctxWindow := resolved.contextWindow
	if ctxWindow <= 0 {
		ctxWindow = 128_000
	}
	budget := providers.ComputeContextBudget(stats.LastContextTokens, ctxWindow, resolved.maxTokens, sess.RollupAnchorMessageID != "")
	epoch := sess.AffinityEpoch
	supported := resolved.supportsAffinityRouting()

	o.emit(sink, Event{
		Type:                    EventSessionCacheUpdated,
		SessionID:               sessionID,
		Timestamp:               now,
		AffinityEpoch:           &epoch,
		AffinityKey:             wire.DeriveAffinityKey(sessionID, epoch, AffinityMaxKeyRunes),
		SupportsAffinityRouting: &supported,
		CacheStats:              &stats,
		ContextBudget:           &budget,
	})
}

func reconstructUnifiedMessageFromBlocks(m *store.Message) (wire.UnifiedMessage, bool) {
	raw := strings.TrimSpace(m.BlocksJSON)
	if raw == "" {
		return wire.UnifiedMessage{}, false
	}
	var env wire.MessageBlocksEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || len(env.Blocks) == 0 {
		return wire.UnifiedMessage{}, false
	}

	switch m.Role {
	case store.RoleUser:
		return wire.UnifiedMessage{
			Role:   wire.RoleUser,
			Blocks: env.Blocks,
		}, true
	case store.RoleSystem:
		return wire.UnifiedMessage{
			Role:   wire.RoleSystem,
			Blocks: env.Blocks,
		}, true
	case store.RoleAssistant:
		return wire.UnifiedMessage{
			Role:   wire.RoleAssistant,
			Blocks: env.Blocks,
			Origin: env.Origin,
		}, true
	case store.RoleTool:
		return wire.UnifiedMessage{
			Role:   wire.RoleToolResult,
			Blocks: env.Blocks,
		}, true
	default:
		return wire.UnifiedMessage{}, false
	}
}

func reconstructLegacyMessage(m *store.Message) (wire.UnifiedMessage, bool) {
	switch m.Role {
	case store.RoleUser:
		return wire.UnifiedMessage{
			Role: wire.RoleUser,
			Blocks: []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: m.Content},
			},
		}, true
	case store.RoleSystem:
		return wire.UnifiedMessage{
			Role: wire.RoleSystem,
			Blocks: []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: m.Content},
			},
		}, true
	case store.RoleAssistant:
		var tcs []ToolCall
		if trimmed := strings.TrimSpace(m.ToolCallsJSON); trimmed != "" && trimmed != "[]" {
			_ = json.Unmarshal([]byte(trimmed), &tcs)
		}
		blocks := make([]wire.ContentBlock, 0, 1+len(tcs))
		if m.Content != "" || len(tcs) == 0 {
			blocks = append(blocks, wire.ContentBlock{
				Type: wire.BlockTypeText,
				Text: m.Content,
			})
		}
		for _, tc := range tcs {
			blocks = append(blocks, wire.ContentBlock{
				Type:       wire.BlockTypeToolCall,
				ToolCallID: tc.ID,
				ToolName:   tc.Function.Name,
				Arguments:  tc.Function.Arguments,
			})
		}
		return wire.UnifiedMessage{
			Role:   wire.RoleAssistant,
			Blocks: blocks,
		}, true
	case store.RoleTool:
		var meta toolMessageMeta
		if strings.TrimSpace(m.ToolCallsJSON) != "" {
			_ = json.Unmarshal([]byte(m.ToolCallsJSON), &meta)
		}
		return wire.UnifiedMessage{
			Role: wire.RoleToolResult,
			Blocks: []wire.ContentBlock{
				{
					Type:           wire.BlockTypeToolResult,
					ToolCallID:     meta.ToolCallID,
					ToolName:       meta.Name,
					ToolResultText: m.Content,
				},
			},
		}, true
	default:
		return wire.UnifiedMessage{}, false
	}
}

func (o *Orchestrator) transformMessagesForResolved(msgs []wire.UnifiedMessage, resolved resolvedLLM) []wire.UnifiedMessage {
	if resolved.provider == nil || len(msgs) == 0 {
		return msgs
	}
	extra, _ := providers.ParseExtraConfig(resolved.provider.ExtraConfigJSON)
	cfg := providers.BuildDriverConfig(
		resolved.provider.ProviderType,
		resolved.provider.WireAPI,
		resolved.provider.AuthType,
		resolved.provider.BaseURL,
		resolved.modelID,
		resolved.temperature,
		extra,
		nil,
	)
	return wire.TransformMessages(msgs, wire.TransformTarget{
		ProviderType:                          resolved.provider.ProviderType,
		WireAPI:                               resolved.provider.WireAPI,
		ModelID:                               resolved.modelID,
		RequiresReasoningContentOnCurrentTurn: cfg.Compat.RequiresReasoningContentOnCurrentTurn,
		StripReasoningOnHistoricalTurns:       cfg.Compat.StripReasoningOnHistoricalTurns,
	})
}

func extractVisibleText(blocks []wire.ContentBlock) string {
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type == wire.BlockTypeText && blk.Text != "" {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func extractToolCalls(blocks []wire.ContentBlock) []ToolCall {
	var out []ToolCall
	for i, blk := range blocks {
		if blk.Type != wire.BlockTypeToolCall {
			continue
		}
		id := strings.TrimSpace(blk.ToolCallID)
		if id == "" {
			id = fmt.Sprintf("call_%d", i)
		}
		out = append(out, ToolCall{
			ID:   id,
			Type: "function",
			Function: FunctionCall{
				Name:      blk.ToolName,
				Arguments: blk.Arguments,
			},
		})
	}
	return out
}

func resolveAssistantOrigin(resp *wire.ChatResponse, provider *store.LLMProvider, modelID string) *wire.MessageOrigin {
	origin := wire.MessageOrigin{}
	if resp != nil {
		origin = resp.Origin
		if origin.ModelID == "" {
			origin.ModelID = strings.TrimSpace(resp.Model)
		}
		if origin.ResponseID == "" {
			origin.ResponseID = strings.TrimSpace(resp.ID)
		}
	}
	if provider != nil {
		if origin.ProviderType == "" {
			origin.ProviderType = provider.ProviderType
		}
		if origin.WireAPI == "" {
			origin.WireAPI = provider.WireAPI
		}
		if origin.ModelID == "" {
			origin.ModelID = strings.TrimSpace(modelID)
		}
	}
	if origin.ProviderType == "" && origin.WireAPI == "" && origin.ModelID == "" && origin.ResponseID == "" {
		return nil
	}
	return &origin
}

func marshalMessageBlocks(blocks []wire.ContentBlock, origin *wire.MessageOrigin) (string, error) {
	if len(blocks) == 0 && origin == nil {
		return "", nil
	}
	env := wire.MessageBlocksEnvelope{
		Version: blocksEnvelopeVer,
		Origin:  origin,
		Blocks:  blocks,
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (o *Orchestrator) logTokenUsage(sessionID string, resp *wire.ChatResponse, origin *wire.MessageOrigin) {
	if resp == nil || resp.Usage == nil || o.logger == nil {
		return
	}
	var providerType store.ProviderType
	var wireAPI store.WireAPI
	if origin != nil {
		providerType = origin.ProviderType
		wireAPI = origin.WireAPI
	}
	o.logger.Info("llm usage recorded",
		slog.String("session_id", sessionID),
		slog.String("provider_type", string(providerType)),
		slog.String("wire_api", string(wireAPI)),
		slog.String("model", resp.Model),
		slog.String("stop_reason", string(resp.StopReason)),
		slog.Int("uncached_input_tokens", resp.Usage.InputTokens),
		slog.Int("total_input_tokens", resp.Usage.TotalInputTokens()),
		slog.Int("output_tokens", resp.Usage.OutputTokens),
		slog.Int("cache_read_tokens", resp.Usage.CacheReadTokens),
		slog.Int("cache_write_tokens", resp.Usage.CacheWriteTokens),
		slog.Int("reasoning_tokens", resp.Usage.ReasoningTokens),
		slog.Int("total_tokens", resp.Usage.TotalTokens),
	)
}

func (o *Orchestrator) loadScopedNodeSet(ctx context.Context, sessionID string) (map[string]*store.Node, error) {
	sns, err := o.store.Sessions().ListNodes(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list scoped nodes for %q: %w", sessionID, err)
	}
	out := make(map[string]*store.Node, len(sns))
	for _, sn := range sns {
		if sn == nil || sn.NodeID == "" {
			continue
		}
		node, err := o.store.Nodes().GetByID(ctx, sn.NodeID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("load scoped node %q: %w", sn.NodeID, err)
		}
		out[node.ID] = node
	}
	return out, nil
}

func (o *Orchestrator) emit(turnSink func(Event), ev Event) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = o.now()
	}
	if turnSink != nil {
		turnSink(ev)
	}
	if o.globalSink != nil {
		o.globalSink(ev)
	}
}

func (o *Orchestrator) now() time.Time {
	return o.nowFn().UTC()
}

func clampNonNegativeMS(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	return ms
}

func newID(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}
