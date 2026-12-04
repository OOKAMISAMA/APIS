package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	Now              func() time.Time
	EventSink        func(Event)
	Logger           *slog.Logger
}

type activeSessionRun struct {
	sessionID string
	cancel    context.CancelFunc

	mu    sync.Mutex
	tasks map[string]string // taskID -> nodeID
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
	globalSink           func(Event)
	logger               *slog.Logger

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu         sync.Mutex
	closed     bool
	activeRuns map[string]*activeSessionRun
	pending    map[string]*pendingEntry
	autoTimers map[string]*autoTimerEntry
	timerSeq   uint64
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
		globalSink:           cfg.EventSink,
		logger:               logger,
		baseCtx:              baseCtx,
		baseCancel:           baseCancel,
		activeRuns:           make(map[string]*activeSessionRun),
		pending:              make(map[string]*pendingEntry),
		autoTimers:           make(map[string]*autoTimerEntry),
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

	sysPrompt, msgs, err := o.buildPromptMessages(runCtx, sessionID)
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

	resp, err := resolved.client.StreamChat(runCtx, wire.ChatRequest{
		SessionID:      sessionID,
		Model:          resolved.modelID,
		SystemPrompt:   sysPrompt,
		Messages:       msgs,
		Temperature:    resolved.temperature,
		MaxTokens:      resolved.maxTokens,
		ThinkingLevel:  resolved.thinkingLevel,
		ThinkingBudget: resolved.thinkingBudget,
	}, func(ev wire.StreamEvent) {
		if delta, ok := mapStreamEventToDelta(ev); ok {
			d := delta
			o.emit(opts.EventSink, Event{
				Type:      EventAssistantDelta,
				SessionID: sessionID,
				Timestamp: o.now(),
				Delta:     &d,
			})
		}
	})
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
	origin := resolveAssistantOrigin(resp, resolved.provider, resolved.modelID)
	blocksJSON, err := marshalMessageBlocks(resp.Blocks, origin)
	if err != nil {
		return nil, fmt.Errorf("marshal summary blocks: %w", err)
	}
	o.logTokenUsage(sessionID, resp, origin)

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
		Type:      EventAssistantMessage,
		SessionID: sessionID,
		MessageID: assistantMsg.ID,
		Timestamp: o.now(),
		Content:   visibleContent,
		Usage:     resp.Usage,
	})
	o.emit(opts.EventSink, Event{
		Type:      EventRunCompleted,
		SessionID: sessionID,
		MessageID: assistantMsg.ID,
		Timestamp: o.now(),
		Content:   visibleContent,
		Usage:     resp.Usage,
	})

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

		sysPrompt, msgs, err := o.buildPromptMessages(runCtx, sessionID)
		if err != nil {
			o.emit(sink, Event{
				Type:      EventRunError,
				SessionID: sessionID,
				Timestamp: o.now(),
				Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
			})
			return nil, err
		}
		msgs = o.transformMessagesForResolved(msgs, resolved)

		resp, err := resolved.client.StreamChat(runCtx, wire.ChatRequest{
			SessionID:      sessionID,
			Model:          resolved.modelID,
			SystemPrompt:   sysPrompt,
			Messages:       msgs,
			Tools:          []wire.ToolDefinition{ExecuteCommandToolUnified()},
			ToolChoice:     "auto",
			Temperature:    resolved.temperature,
			MaxTokens:      resolved.maxTokens,
			ThinkingLevel:  resolved.thinkingLevel,
			ThinkingBudget: resolved.thinkingBudget,
		}, func(ev wire.StreamEvent) {
			if delta, ok := mapStreamEventToDelta(ev); ok {
				d := delta
				o.emit(sink, Event{
					Type:      EventAssistantDelta,
					SessionID: sessionID,
					Timestamp: o.now(),
					Delta:     &d,
				})
			}
		})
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
			o.emit(sink, Event{
				Type:      EventRunError,
				SessionID: sessionID,
				Timestamp: o.now(),
				Error:     netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes),
			})
			return nil, fmt.Errorf("llm stream chat step %d: %w", stepsUsed+1, err)
		}

		visibleContent := extractVisibleText(resp.Blocks)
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
			Type:      EventAssistantMessage,
			SessionID: sessionID,
			MessageID: assistantMsg.ID,
			Timestamp: o.now(),
			Content:   visibleContent,
			Usage:     resp.Usage,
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
			CreatedAt:  o.now(),
		}

		outcome, waitErr := o.waitForApproval(runCtx, pendingInfo, sink)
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
				CreatedAt:       o.now(),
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
		CreatedAt:       o.now(),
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
		Timestamp: o.now(),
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
		execRec.Status = "error"
		execRec.OutputText = errOut
		_ = o.store.CommandExecutions().Update(context.Background(), execRec)
		o.emit(sink, Event{
			Type:      EventCommandDone,
			SessionID: sessionID,
			MessageID: assistantMsgID,
			TaskID:    taskID,
			NodeID:    args.NodeID,
			Timestamp: o.now(),
			Command:   finalCmd,
			RiskLevel: finalRisk,
			Trigger:   trigger,
			Status:    "error",
			Error:     errOut,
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
		execRec.Status = string(protocol.ExecStatusCanceled)
		execRec.OutputText = pair.AuditText
		execRec.Truncated = acc.Truncated() || pair.AuditTruncated
		updateCtx, updateCancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
		_ = o.store.CommandExecutions().Update(updateCtx, execRec)
		updateCancel()

		o.emit(sink, Event{
			Type:      EventCommandDone,
			SessionID: sessionID,
			MessageID: assistantMsgID,
			TaskID:    taskID,
			NodeID:    args.NodeID,
			Timestamp: o.now(),
			Command:   finalCmd,
			RiskLevel: finalRisk,
			Trigger:   trigger,
			Status:    execRec.Status,
			Truncated: execRec.Truncated,
		})
		return "命令执行已被人工中止。", true
	}

	pair := SanitizeAndTruncate(acc.String(), o.truncateCfg)
	exitCode := res.ExitCode
	truncated := acc.Truncated() || res.Truncated || pair.AuditTruncated

	execRec.Status = res.Status
	execRec.ExitCode = &exitCode
	execRec.OutputText = pair.AuditText
	execRec.Truncated = truncated
	execRec.DurationMS = res.DurationMS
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
		DurationMS: res.DurationMS,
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

func (o *Orchestrator) buildPromptMessages(ctx context.Context, sessionID string) (string, []wire.UnifiedMessage, error) {
	globalCtx, err := LoadGlobalContext(ctx, o.store)
	if err != nil {
		return "", nil, err
	}
	nodeCtxs, err := LoadSessionNodeContexts(ctx, o.store, o.dispatcher, sessionID)
	if err != nil {
		return "", nil, err
	}
	sysPrompt := BuildSystemPrompt(globalCtx, nodeCtxs)

	history, err := o.store.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		return "", nil, fmt.Errorf("load session messages %q: %w", sessionID, err)
	}

	msgs := make([]wire.UnifiedMessage, 0, len(history))
	for _, m := range history {
		if m == nil {
			continue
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

	return sysPrompt, msgs, nil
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
		slog.Int("input_tokens", resp.Usage.InputTokens),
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

func newID(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}
