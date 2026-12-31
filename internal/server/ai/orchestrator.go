package ai

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/attachments"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	cancelCommandTimeout = 3 * time.Second
	blocksEnvelopeVer    = 1

	// DefaultMaxHydrationConcurrency bounds simultaneous active-window image
	// disk-read + base64 encoding operations to avoid container memory spikes.
	DefaultMaxHydrationConcurrency = 4
)

// OrchestratorConfig configures the multi-node ReAct AI orchestration engine.
type OrchestratorConfig struct {
	Store                       store.Store
	Attachments                 attachments.AttachmentStore
	Dispatcher                  CommandDispatcher
	Guard                       guard.Evaluator
	Tools                       *ToolRegistry
	SubagentRunner              SubagentRunner
	LLMClient                   LLMClient
	UnifiedLLMClient            wire.LLMClient
	ClientFactory               LLMClientFactory
	ProviderFactory             ProviderClientBuilder
	MasterKey                   []byte
	TruncateConfig              TruncateConfig
	DefaultMaxSteps             int
	MaxToolCallsPerTurn         int
	MaxConcurrentToolCalls      int
	MaxContinueRuns             int
	MaxCumulativeSteps          int
	MaxHydrationConcurrency     int
	MaxAttachmentsPerMessage    int
	Now                         func() time.Time
	SleepFn                     func(ctx context.Context, d time.Duration) error
	CacheWarmingInterval        time.Duration
	CacheWarmingMaxRefreshes    int
	CacheWarmingMaxPayloadBytes int64
	AutoTitleTimeout            time.Duration
	// ApprovalWaitTimeout optionally bounds how long a pending session approval
	// waits for human decision before auto-expiring. When <= 0 (default),
	// session approvals do not auto-expire and PendingApproval.ExpiresAt is
	// omitted rather than fabricating a fake countdown from command timeout_sec.
	ApprovalWaitTimeout time.Duration
	AutoReviewer        CommandAutoReviewer
	UsageSink           usage.EventSink
	ToolUsageSink       usage.ToolUsageSink
	EventSink           func(Event)
	Logger              *slog.Logger
}

type activeSubagentHandle struct {
	toolCallID string
	triageID   string
	cancel     context.CancelFunc
}

type activeSessionRun struct {
	sessionID string
	cancel    context.CancelFunc

	mu                sync.Mutex
	tasks             map[string]string // taskID -> nodeID
	subagents         map[string]*activeSubagentHandle // toolCallID -> handle
	roundLoadedSkills map[string]struct{}
	warmingSnap       *warmingSnapshot
	approvalWaiters   int
	warmer            *approvalWarmer
	titleResolved     resolvedLLM
	titleHint         string
	userIntent        string
}

func (r *activeSessionRun) setUserIntent(raw string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.userIntent = raw
	r.mu.Unlock()
}

func (r *activeSessionRun) getUserIntent() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.userIntent
}

func (r *activeSessionRun) resetRoundLoadedSkills() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.roundLoadedSkills = nil
	r.mu.Unlock()
}

// claimRoundSkill atomically marks (slug, contentSHA256) as loaded in the
// current tool round. It returns true if already claimed by a concurrent call
// in the same round, or false if this caller claimed it first.
func (r *activeSessionRun) claimRoundSkill(slug, contentSHA256 string) bool {
	if r == nil || slug == "" || contentSHA256 == "" {
		return false
	}
	key := slug + "\x00" + contentSHA256
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.roundLoadedSkills == nil {
		r.roundLoadedSkills = make(map[string]struct{})
	}
	if _, exists := r.roundLoadedSkills[key]; exists {
		return true
	}
	r.roundLoadedSkills[key] = struct{}{}
	return false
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
			if r.approvalWaiters == 0 {
				toStop = r.warmer
				r.warmer = nil
				r.warmingSnap = nil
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

func (r *activeSessionRun) addSubagent(toolCallID string, cancel context.CancelFunc) {
	if r == nil || toolCallID == "" || cancel == nil {
		return
	}
	r.mu.Lock()
	if r.subagents == nil {
		r.subagents = make(map[string]*activeSubagentHandle)
	}
	r.subagents[toolCallID] = &activeSubagentHandle{
		toolCallID: toolCallID,
		cancel:     cancel,
	}
	r.mu.Unlock()
}

func (r *activeSessionRun) setSubagentTriageID(toolCallID, triageID string) {
	if r == nil || toolCallID == "" || triageID == "" {
		return
	}
	r.mu.Lock()
	if h, ok := r.subagents[toolCallID]; ok && h != nil {
		h.triageID = triageID
	}
	r.mu.Unlock()
}

func (r *activeSessionRun) removeSubagent(toolCallID string) {
	if r == nil || toolCallID == "" {
		return
	}
	r.mu.Lock()
	delete(r.subagents, toolCallID)
	r.mu.Unlock()
}

func (r *activeSessionRun) snapshotSubagentCancels() []context.CancelFunc {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.subagents) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(r.subagents))
	for _, h := range r.subagents {
		if h != nil && h.cancel != nil {
			cancels = append(cancels, h.cancel)
		}
	}
	return cancels
}

func (r *activeSessionRun) findSubagentCancel(taskOrTriageID string) (context.CancelFunc, bool) {
	if r == nil || taskOrTriageID == "" {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if h, ok := r.subagents[taskOrTriageID]; ok && h != nil && h.cancel != nil {
		return h.cancel, true
	}
	for _, h := range r.subagents {
		if h != nil && h.triageID != "" && h.triageID == taskOrTriageID && h.cancel != nil {
			return h.cancel, true
		}
	}
	return nil, false
}

type approvalReviewMeta struct {
	source     string
	decision   string
	model      string
	reason     string
	latencyMS  int64
	confidence float64
}

type approvalOutcome struct {
	decision        ApprovalDecision
	reeval          *guard.Result
	scopeRevoked    bool
	revokeReason    string
	approvalExpired bool
	autoReconciled  bool
	autoTrigger     store.TriggerType
	autoModeEpoch   uint64
	autoModeLevel   store.AutoModeLevel
	reviewMeta      approvalReviewMeta
}

type sessionAutoModeState struct {
	initialized bool
	epoch       uint64
	until       *time.Time
	level       store.AutoModeLevel
}

type pendingEntry struct {
	info       PendingApproval
	expiresAt  time.Time
	decisionCh chan approvalOutcome
	userIntent string
	nodeMeta   AutoReviewNodeMeta
	primaryLLM resolvedLLM
	sink       func(Event)
}

type autoTimerEntry struct {
	gen   uint64
	until time.Time
	timer *time.Timer
}

type sessionStepState struct {
	paused          bool
	continueCount   int
	cumulativeSteps int
}

// Orchestrator drives multi-node ReAct troubleshooting loops, deterministic
// Shell AST guard evaluation, human-in-the-loop approvals, temporary session
// auto-mode expiry, step-limit circuit breaking, and one-click abort.
type Orchestrator struct {
	store                    store.Store
	attachments              attachments.AttachmentStore
	hydrationSem             chan struct{}
	maxAttachmentsPerMessage int
	dispatcher               CommandDispatcher
	guard                    guard.Evaluator
	autoReviewer             CommandAutoReviewer
	tools                    *ToolRegistry
	subagentRunner           SubagentRunner
	defaultClient            LLMClient
	defaultUnifiedClient     wire.LLMClient
	clientFactory            LLMClientFactory
	providerFactory          ProviderClientBuilder
	masterKey                []byte
	truncateCfg              TruncateConfig
	defaultMaxSteps          int
	maxToolCallsPerTurn      int
	maxConcurrentToolCalls   int
	maxContinueRuns          int
	maxCumulativeSteps       int
	nowFn                    func() time.Time
	sleepFn                  func(ctx context.Context, d time.Duration) error
	warmingInterval          time.Duration
	warmingMaxRefreshes      int
	warmingMaxPayloadBytes   int64
	autoTitleTimeout         time.Duration
	approvalWaitTimeout      time.Duration
	toolUsage                usage.ToolUsageSink
	breaker                  *AffinityBreaker
	globalSink               func(Event)
	logger                   *slog.Logger

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu                sync.Mutex
	closed            bool
	activeRuns        map[string]*activeSessionRun
	forkingSessions   map[string]int
	pending           map[string]*pendingEntry
	autoTimers        map[string]*autoTimerEntry
	autoModeLocks     map[string]*sync.Mutex
	autoModeStates    map[string]sessionAutoModeState
	// Global lock hierarchy (strictly deadlock-free, NEVER acquire in reverse):
	//   1. autoModeLocks[sessionID]
	//   2. scopeMembershipMu (RLock for single/multi-session scope mutations;
	//      exclusive Lock for global node deletion that enumerates all affected sessions)
	//   3. scopeLocks[sessionID] (acquired in ascending sessionID order; RLock for
	//      live scope checks + atomic dispatch gate, Lock for scope mutations)
	//   4. o.mu (short leaf lock — protects autoModeStates, pending, autoTimers, etc.)
	//   5. autoReviewer.mu (independent leaf lock; never call LLM HTTP while holding any lock)
	//   6. SQLite transactions (innermost; never acquire Go scope locks inside a DB tx)
	scopeMembershipMu sync.RWMutex
	scopeLocks        map[string]*sync.RWMutex
	stepStates     map[string]*sessionStepState
	titleInFlight  map[string]struct{}
	titleAttempts  map[string]int
	titlePending   map[string]*pendingAutoTitleTrigger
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
	if maxSteps > MaxAllowedToolSteps {
		maxSteps = MaxAllowedToolSteps
	}
	maxToolCallsPerTurn := cfg.MaxToolCallsPerTurn
	if maxToolCallsPerTurn <= 0 {
		maxToolCallsPerTurn = DefaultMaxToolCallsPerTurn
	}
	maxConcurrentToolCalls := cfg.MaxConcurrentToolCalls
	if maxConcurrentToolCalls <= 0 {
		maxConcurrentToolCalls = DefaultMaxConcurrentToolCalls
	}
	maxContinueRuns := cfg.MaxContinueRuns
	if maxContinueRuns <= 0 {
		maxContinueRuns = DefaultMaxContinueRuns
	}
	maxCumulativeSteps := cfg.MaxCumulativeSteps
	if maxCumulativeSteps <= 0 {
		maxCumulativeSteps = DefaultMaxCumulativeSteps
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
	hydrationConc := cfg.MaxHydrationConcurrency
	if hydrationConc <= 0 {
		hydrationConc = DefaultMaxHydrationConcurrency
	}
	maxAttPerMsg := cfg.MaxAttachmentsPerMessage
	if maxAttPerMsg <= 0 {
		maxAttPerMsg = attachments.DefaultMaxPerMessage
	}
	warmingMaxPayload := cfg.CacheWarmingMaxPayloadBytes
	if warmingMaxPayload <= 0 {
		warmingMaxPayload = DefaultCacheWarmingMaxPayloadBytes
	}

	autoReviewer := cfg.AutoReviewer
	if autoReviewer == nil {
		autoReviewer = NewAutoReviewer(AutoReviewerConfig{
			Store:           cfg.Store,
			ProviderFactory: provFactory,
			ClientFactory:   cfg.ClientFactory,
			UsageSink:       cfg.UsageSink,
			Now:             nowFn,
			Logger:          logger,
		})
	}

	orch := &Orchestrator{
		store:                    cfg.Store,
		attachments:              cfg.Attachments,
		hydrationSem:             make(chan struct{}, hydrationConc),
		maxAttachmentsPerMessage: maxAttPerMsg,
		dispatcher:               cfg.Dispatcher,
		guard:                    cfg.Guard,
		autoReviewer:             autoReviewer,
		subagentRunner:           cfg.SubagentRunner,
		defaultClient:            cfg.LLMClient,
		defaultUnifiedClient:     cfg.UnifiedLLMClient,
		clientFactory:            cfg.ClientFactory,
		providerFactory:          provFactory,
		masterKey:                keyCopy,
		truncateCfg:              cfg.TruncateConfig.withDefaults(),
		defaultMaxSteps:          maxSteps,
		maxToolCallsPerTurn:      maxToolCallsPerTurn,
		maxConcurrentToolCalls:   maxConcurrentToolCalls,
		maxContinueRuns:          maxContinueRuns,
		maxCumulativeSteps:       maxCumulativeSteps,
		nowFn:                    nowFn,
		sleepFn:                  sleepFn,
		warmingInterval:          cfg.CacheWarmingInterval,
		warmingMaxRefreshes:      cfg.CacheWarmingMaxRefreshes,
		warmingMaxPayloadBytes:   warmingMaxPayload,
		autoTitleTimeout:         autoTitleTimeout,
		approvalWaitTimeout:      cfg.ApprovalWaitTimeout,
		toolUsage:                cfg.ToolUsageSink,
		breaker:                  NewAffinityBreaker(nowFn),
		globalSink:               cfg.EventSink,
		logger:                   logger,
		baseCtx:                  baseCtx,
		baseCancel:               baseCancel,
		activeRuns:               make(map[string]*activeSessionRun),
		forkingSessions:          make(map[string]int),
		pending:                  make(map[string]*pendingEntry),
		autoTimers:               make(map[string]*autoTimerEntry),
		autoModeLocks:            make(map[string]*sync.Mutex),
		autoModeStates:           make(map[string]sessionAutoModeState),
		scopeLocks:               make(map[string]*sync.RWMutex),
		stepStates:               make(map[string]*sessionStepState),
		titleInFlight:            make(map[string]struct{}),
		titleAttempts:            make(map[string]int),
		titlePending:             make(map[string]*pendingAutoTitleTrigger),
	}

	if cfg.Tools != nil {
		orch.tools = cfg.Tools
		if cfg.ToolUsageSink != nil {
			orch.tools.SetToolUsageSink(cfg.ToolUsageSink)
		}
		orch.tools.SetNowFn(nowFn)
	} else {
		defaultTools := []Tool{
			newExecuteCommandTool(orch),
			newLoadSkillTool(orch),
		}
		if cfg.Attachments != nil {
			defaultTools = append(defaultTools, newLogInspectTool(orch))
		}
		if cfg.SubagentRunner != nil {
			defaultTools = append(defaultTools, newSubagentTool(orch))
		}
		reg, regErr := NewToolRegistry(defaultTools...)
		if regErr != nil {
			baseCancel()
			return nil, fmt.Errorf("new orchestrator: init default tool registry: %w", regErr)
		}
		reg.SetToolUsageSink(cfg.ToolUsageSink)
		reg.SetNowFn(nowFn)
		orch.tools = reg
	}

	return orch, nil
}

// AttachmentStore returns the configured AttachmentStore (may be nil in pure-text unit tests).
func (o *Orchestrator) AttachmentStore() attachments.AttachmentStore {
	if o == nil {
		return nil
	}
	return o.attachments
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
	if o.autoReviewer != nil {
		o.autoReviewer.ClearAllCaches()
	}
	for _, r := range runs {
		r.cancel()
		for _, subCancel := range r.snapshotSubagentCancels() {
			subCancel()
		}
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

// SessionRunReservation is an opaque single-use token representing an atomically
// reserved execution slot for a session. Callers MUST either hand it off to
// RunPreparedTurn (which takes ownership and releases it on exit) or release it
// via ReleaseSessionRun if preparation fails before starting the turn.
type SessionRunReservation struct {
	sessionID string
	run       *activeSessionRun
	runCtx    context.Context

	mu       sync.Mutex
	consumed bool
	released bool
}

// ReserveSessionRun atomically reserves the single execution slot for sessionID
// before any database writes occur, eliminating concurrent double-submit races.
func (o *Orchestrator) ReserveSessionRun(sessionID string) (*SessionRunReservation, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("reserve session run: empty session_id: %w", ErrInvalidConfig)
	}
	run, runCtx, err := o.acquireSessionRun(o.baseCtx, sessionID)
	if err != nil {
		return nil, err
	}
	return &SessionRunReservation{
		sessionID: sessionID,
		run:       run,
		runCtx:    runCtx,
	}, nil
}

// ReleaseSessionRun releases an unconsumed SessionRunReservation. It is safe and
// idempotent to call multiple times or on a nil / already-consumed reservation.
func (o *Orchestrator) ReleaseSessionRun(res *SessionRunReservation) {
	if o == nil || res == nil {
		return
	}
	res.mu.Lock()
	if res.consumed || res.released {
		res.mu.Unlock()
		return
	}
	res.released = true
	res.mu.Unlock()

	o.releaseSessionRun(res.sessionID, res.run)
}

// PrepareUserMessage validates optional attachment IDs (count, uniqueness,
// session ownership, unbound draft status, and physical file readability),
// builds the ordered MessageBlocksEnvelope, and persists the user message and
// atomic attachment bindings in a single SQLite transaction.
//
// Plain-text messages (len(attachmentIDs) == 0) preserve BlocksJSON == "" for
// full backwards compatibility. Image-only messages preserve Content == "".
func (o *Orchestrator) PrepareUserMessage(
	ctx context.Context,
	sessionID string,
	userContent string,
	attachmentIDs []string,
	maxPerMessage int,
	attStore attachments.AttachmentStore,
) (*store.Message, []*store.SessionAttachment, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("prepare user message: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil, fmt.Errorf("prepare user message: empty session_id: %w", ErrInvalidConfig)
	}
	content := strings.TrimSpace(userContent)
	if content == "" && len(attachmentIDs) == 0 {
		return nil, nil, fmt.Errorf("prepare user message: empty content and attachments: %w", ErrInvalidConfig)
	}

	if len(attachmentIDs) == 0 {
		if _, err := o.store.Sessions().GetByID(ctx, sessionID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, nil, fmt.Errorf("prepare user message %q: %w", sessionID, ErrSessionNotFound)
			}
			return nil, nil, fmt.Errorf("prepare user message load session %q: %w", sessionID, err)
		}
		now := o.now()
		userMsg := &store.Message{
			ID:            newID("msg"),
			SessionID:     sessionID,
			Role:          store.RoleUser,
			Content:       content,
			ToolCallsJSON: "[]",
			BlocksJSON:    "",
			CreatedAt:     now,
		}
		if err := o.store.Messages().Create(ctx, userMsg); err != nil {
			return nil, nil, fmt.Errorf("persist user message: %w", err)
		}
		if err := o.store.Sessions().TouchUpdatedAt(ctx, sessionID, now); err != nil {
			return nil, nil, fmt.Errorf("touch session updated_at: %w", err)
		}
		return userMsg, nil, nil
	}

	if maxPerMessage <= 0 {
		maxPerMessage = o.maxAttachmentsPerMessage
		if maxPerMessage <= 0 {
			maxPerMessage = attachments.DefaultMaxPerMessage
		}
	}
	if len(attachmentIDs) > maxPerMessage {
		return nil, nil, fmt.Errorf("prepare user message: %d attachments exceeds limit %d: %w", len(attachmentIDs), maxPerMessage, ErrTooManyAttachments)
	}

	seen := make(map[string]struct{}, len(attachmentIDs))
	for _, rawID := range attachmentIDs {
		trimmed := strings.TrimSpace(rawID)
		if trimmed == "" || trimmed != rawID {
			return nil, nil, fmt.Errorf("prepare user message: invalid or empty attachment id %q: %w", rawID, ErrDuplicateAttachmentID)
		}
		if _, dup := seen[rawID]; dup {
			return nil, nil, fmt.Errorf("prepare user message: duplicate attachment id %q: %w", rawID, ErrDuplicateAttachmentID)
		}
		seen[rawID] = struct{}{}
	}

	loaded, err := o.store.Attachments().ListByIDs(ctx, sessionID, attachmentIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare user message list attachments: %w", err)
	}
	byID := make(map[string]*store.SessionAttachment, len(loaded))
	for _, att := range loaded {
		if att != nil {
			byID[att.ID] = att
		}
	}

	ordered := make([]*store.SessionAttachment, 0, len(attachmentIDs))
	for _, id := range attachmentIDs {
		att, ok := byID[id]
		if !ok {
			return nil, nil, fmt.Errorf("prepare user message attachment %q: %w", id, ErrAttachmentNotFound)
		}
		if att.MessageID != nil {
			return nil, nil, fmt.Errorf("prepare user message attachment %q: %w", id, ErrAttachmentAlreadyBound)
		}
		ordered = append(ordered, att)
	}

	blobStore := attStore
	if blobStore == nil {
		blobStore = o.attachments
	}
	if blobStore != nil {
		for _, att := range ordered {
			rc, openErr := blobStore.Open(ctx, att.StorageKey)
			if openErr != nil {
				if errors.Is(openErr, attachments.ErrNotFound) || errors.Is(openErr, os.ErrNotExist) {
					return nil, nil, fmt.Errorf("prepare user message attachment %q file missing: %w", att.ID, ErrAttachmentFileMissing)
				}
				return nil, nil, fmt.Errorf("prepare user message open attachment %q: %w", att.ID, openErr)
			}
			_ = rc.Close()
		}
	}

	blocks := make([]wire.ContentBlock, 0, len(ordered)+1)
	for _, att := range ordered {
		if att.Kind == store.AttachmentKindTextLog {
			blocks = append(blocks, wire.ContentBlock{
				Type:           wire.BlockTypeLogAttachment,
				AttachmentID:   att.ID,
				MIMEType:       att.MIMEType,
				SizeBytes:      att.SizeBytes,
				Filename:       att.OriginalFilename,
				Encoding:       att.Encoding,
				LineCount:      att.LineCount,
				RedactionCount: att.RedactionCount,
				HydrationMode:  determineLogHydrationMode(att.SizeBytes, att.LineCount),
			})
			continue
		}
		blocks = append(blocks, wire.ContentBlock{
			Type:         wire.BlockTypeImage,
			AttachmentID: att.ID,
			MIMEType:     att.MIMEType,
			Width:        att.Width,
			Height:       att.Height,
			SizeBytes:    att.SizeBytes,
			Filename:     att.OriginalFilename,
		})
	}
	if content != "" {
		blocks = append(blocks, wire.ContentBlock{
			Type: wire.BlockTypeText,
			Text: content,
		})
	}
	blocksJSON, err := marshalMessageBlocks(blocks, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare user message marshal blocks: %w", err)
	}

	now := o.now()
	userMsg := &store.Message{
		ID:            newID("msg"),
		SessionID:     sessionID,
		Role:          store.RoleUser,
		Content:       content,
		ToolCallsJSON: "[]",
		BlocksJSON:    blocksJSON,
		CreatedAt:     now,
	}

	bound, err := o.store.Attachments().CreateMessageWithAttachments(ctx, userMsg, attachmentIDs, now)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, nil, fmt.Errorf("prepare user message bind: %w", ErrAttachmentNotFound)
		case errors.Is(err, store.ErrAttachmentBound):
			return nil, nil, fmt.Errorf("prepare user message bind: %w", ErrAttachmentAlreadyBound)
		case errors.Is(err, store.ErrInvalidInput):
			return nil, nil, fmt.Errorf("prepare user message bind: %w", ErrDuplicateAttachmentID)
		default:
			return nil, nil, fmt.Errorf("prepare user message atomic bind: %w", err)
		}
	}
	return userMsg, bound, nil
}

func (o *Orchestrator) attachmentIDsContainImage(ctx context.Context, sessionID string, attachmentIDs []string) (bool, error) {
	if len(attachmentIDs) == 0 || o == nil || o.store == nil || o.store.Attachments() == nil {
		return false, nil
	}
	loaded, err := o.store.Attachments().ListByIDs(ctx, sessionID, attachmentIDs)
	if err != nil {
		return false, fmt.Errorf("check attachment kinds: %w", err)
	}
	for _, att := range loaded {
		if att == nil {
			continue
		}
		if att.Kind == store.AttachmentKindImage || att.Kind == "" {
			return true, nil
		}
	}
	return false, nil
}

// RunPreparedTurn takes ownership of an already-reserved session execution slot
// (after PrepareUserMessage has synchronously persisted the user message and
// bound any attachments) and runs the ReAct loop until completion, pause, abort,
// or error, always releasing the slot before returning.
func (o *Orchestrator) RunPreparedTurn(
	ctx context.Context,
	reservation *SessionRunReservation,
	sessionID string,
	userMessageID string,
	opts RunOptions,
) (*RunResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("run prepared turn: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("run prepared turn: empty session_id: %w", ErrInvalidConfig)
	}
	if reservation == nil {
		return nil, fmt.Errorf("run prepared turn: nil reservation: %w", ErrInvalidConfig)
	}

	reservation.mu.Lock()
	if reservation.sessionID != sessionID || reservation.consumed || reservation.released {
		reservation.mu.Unlock()
		return nil, fmt.Errorf("run prepared turn: invalid or already consumed reservation: %w", ErrInvalidConfig)
	}
	reservation.consumed = true
	reservation.mu.Unlock()

	defer o.releaseSessionRun(sessionID, reservation.run)

	stopWatch := context.AfterFunc(ctx, reservation.run.cancel)
	defer stopWatch()

	runCtx := reservation.runCtx
	if runCtx.Err() != nil {
		o.emit(opts.EventSink, Event{
			Type:      EventRunAborted,
			SessionID: sessionID,
			MessageID: userMessageID,
			Timestamp: o.now(),
		})
		return &RunResult{SessionID: sessionID, Status: RunStatusAborted}, ErrAborted
	}

	sess, err := o.store.Sessions().GetByID(runCtx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("run prepared turn %q: %w", sessionID, ErrSessionNotFound)
		}
		return nil, fmt.Errorf("run prepared turn load session %q: %w", sessionID, err)
	}

	resolved, err := o.resolveLLMClient(runCtx, sess, opts)
	if err != nil {
		return nil, err
	}

	maxSteps := o.resolveMaxSteps(opts.MaxSteps, sess, runCtx)
	o.resetStepState(sessionID)
	return o.runLoop(runCtx, reservation.run, sessionID, resolved, maxSteps, opts.EventSink)
}

// RunTurn persists a new user message (with optional attachment bindings) in
// sessionID and executes the ReAct loop until completion, step-limit circuit
// break, abort, or error.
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
	if userContent == "" && len(opts.AttachmentIDs) == 0 {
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

	if len(opts.AttachmentIDs) > 0 && !resolved.supportsVision() {
		hasImage, checkErr := o.attachmentIDsContainImage(ctx, sessionID, opts.AttachmentIDs)
		if checkErr != nil {
			return nil, checkErr
		}
		if hasImage {
			return nil, fmt.Errorf("run turn %q: %w", sessionID, ErrVisionNotSupported)
		}
	}

	run, runCtx, err := o.acquireSessionRun(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer o.releaseSessionRun(sessionID, run)

	if _, _, err := o.PrepareUserMessage(runCtx, sessionID, userContent, opts.AttachmentIDs, o.maxAttachmentsPerMessage, o.attachments); err != nil {
		return nil, err
	}

	maxSteps := o.resolveMaxSteps(opts.MaxSteps, sess, runCtx)
	o.resetStepState(sessionID)
	return o.runLoop(runCtx, run, sessionID, resolved, maxSteps, opts.EventSink)
}

// ValidateContinueEligible reports whether sessionID is currently paused at its
// step limit and still has remaining continuation budget.
func (o *Orchestrator) ValidateContinueEligible(sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("validate continue: empty session_id: %w", ErrInvalidConfig)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	st, ok := o.stepStates[sessionID]
	if !ok || !st.paused {
		return fmt.Errorf("session %q: %w", sessionID, ErrSessionNotPaused)
	}
	if st.continueCount >= o.maxContinueRuns || st.cumulativeSteps >= o.maxCumulativeSteps {
		return fmt.Errorf("session %q: %w", sessionID, ErrContinueLimitExceeded)
	}
	return nil
}

func (o *Orchestrator) resetStepState(sessionID string) {
	o.mu.Lock()
	o.stepStates[sessionID] = &sessionStepState{}
	o.mu.Unlock()
}

func (o *Orchestrator) clearSessionStepState(sessionID string) {
	o.mu.Lock()
	delete(o.stepStates, sessionID)
	o.mu.Unlock()
}

func (o *Orchestrator) markSessionPausedStepLimit(sessionID string, stepsUsed int) {
	o.mu.Lock()
	st, ok := o.stepStates[sessionID]
	if !ok {
		st = &sessionStepState{}
		o.stepStates[sessionID] = st
	}
	st.paused = true
	st.cumulativeSteps += stepsUsed
	o.mu.Unlock()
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

	// Atomically verify paused_step_limit state and claim a continuation slot.
	var remainingBudget int
	o.mu.Lock()
	st, ok := o.stepStates[sessionID]
	if !ok || !st.paused {
		o.mu.Unlock()
		return nil, fmt.Errorf("continue turn %q: %w", sessionID, ErrSessionNotPaused)
	}
	if st.continueCount >= o.maxContinueRuns || st.cumulativeSteps >= o.maxCumulativeSteps {
		o.mu.Unlock()
		return nil, fmt.Errorf("continue turn %q: %w", sessionID, ErrContinueLimitExceeded)
	}
	st.paused = false
	st.continueCount++
	remainingBudget = o.maxCumulativeSteps - st.cumulativeSteps
	o.mu.Unlock()

	providerLimit := o.resolveMaxSteps(0, sess, runCtx)
	effectiveSteps := extraSteps
	if effectiveSteps > providerLimit {
		effectiveSteps = providerLimit
	}
	if effectiveSteps > MaxAllowedToolSteps {
		effectiveSteps = MaxAllowedToolSteps
	}
	if remainingBudget > 0 && effectiveSteps > remainingBudget {
		effectiveSteps = remainingBudget
	}
	if effectiveSteps <= 0 {
		effectiveSteps = 1
	}

	return o.runLoop(runCtx, run, sessionID, resolved, effectiveSteps, opts.EventSink)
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
	// SummarizeTurn NEVER hydrates or uploads historical image bytes; downgrade
	// all historical image blocks to deterministic text placeholders.
	msgs = o.transformMessagesForResolvedWithVision(msgs, resolved, false)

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
	for _, subCancel := range run.snapshotSubagentCancels() {
		subCancel()
	}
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

// CancelTask dispatches EXEC_CANCEL for a single running command task or cancels
// a single in-flight subagent (by tool_call_id or triage_id) in sessionID.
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
	if nodeID, running := tasks[taskID]; running {
		return o.dispatcher.CancelCommand(ctx, nodeID, taskID)
	}
	if subCancel, found := run.findSubagentCancel(taskID); found {
		subCancel()
		return nil
	}
	return fmt.Errorf("cancel task %q: %w", taskID, hub.ErrTaskNotFound)
}

func (o *Orchestrator) getAutoModeLock(sessionID string) *sync.Mutex {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, ok := o.autoModeLocks[sessionID]
	if !ok {
		m = &sync.Mutex{}
		o.autoModeLocks[sessionID] = m
	}
	return m
}

// EnableAutoMode activates temporary session-scoped auto-mode for duration
// (default 15 minutes) under the default smart_readonly tier. Retained for
// backwards compatibility with callers that do not pass an explicit tier.
func (o *Orchestrator) EnableAutoMode(
	ctx context.Context,
	sessionID string,
	duration time.Duration,
) (time.Time, error) {
	until, _, _, err := o.EnableAutoModeWithLevel(ctx, sessionID, duration, store.AutoModeLevelSmartReadonly)
	return until, err
}

// EnableAutoModeWithLevel activates temporary session-scoped Smart Auto Mode
// for duration (default 15 minutes) at the specified risk tier
// (`smart_readonly` or `smart_ops`), clears stale session review caches, and
// reconciles any currently pending approvals under the R-09 scope barrier.
func (o *Orchestrator) EnableAutoModeWithLevel(
	ctx context.Context,
	sessionID string,
	duration time.Duration,
	level store.AutoModeLevel,
) (time.Time, store.AutoModeLevel, int, error) {
	if ctx == nil {
		return time.Time{}, "", 0, fmt.Errorf("enable auto mode: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return time.Time{}, "", 0, fmt.Errorf("enable auto mode: empty session_id: %w", ErrInvalidConfig)
	}
	if strings.TrimSpace(string(level)) == "" {
		level = store.AutoModeLevelSmartReadonly
	}
	if !level.IsValid() {
		return time.Time{}, "", 0, fmt.Errorf("enable auto mode: invalid level %q: %w", level, ErrInvalidConfig)
	}
	if duration <= 0 {
		duration = DefaultAutoModeDuration
	}

	autoMu := o.getAutoModeLock(sessionID)
	autoMu.Lock()
	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.Lock()
	now := o.now()
	until := now.Add(duration)
	if err := o.store.Sessions().SetAutoMode(ctx, sessionID, &until, level, now); err != nil {
		scopeMu.Unlock()
		autoMu.Unlock()
		if errors.Is(err, store.ErrNotFound) {
			return time.Time{}, "", 0, fmt.Errorf("enable auto mode %q: %w", sessionID, ErrSessionNotFound)
		}
		return time.Time{}, "", 0, fmt.Errorf("enable auto mode persist %q: %w", sessionID, err)
	}
	capturedEpoch := o.setAutoModeMirror(sessionID, &until, level)
	if o.autoReviewer != nil {
		o.autoReviewer.ClearSessionCache(sessionID)
	}
	o.scheduleAutoModeTimer(sessionID, until, duration)
	scopeMu.Unlock()
	autoMu.Unlock()

	enabled := true
	serverTime := now
	o.emit(nil, Event{
		Type:          EventAutoModeChanged,
		SessionID:     sessionID,
		Timestamp:     now,
		Enabled:       &enabled,
		AutoUntil:     &until,
		AutoModeLevel: level,
		ServerTime:    &serverTime,
	})

	reconciled := o.reconcilePendingApprovalsForAutoMode(ctx, sessionID, level, capturedEpoch)
	return until, level, reconciled, nil
}

// ClearAutoReviewCaches invalidates all cached Layer 2 LLM semantic review
// entries across sessions (invoked when auto_review settings or LLM providers change).
func (o *Orchestrator) ClearAutoReviewCaches() {
	if o != nil && o.autoReviewer != nil {
		o.autoReviewer.ClearAllCaches()
	}
}

func (o *Orchestrator) setAutoModeMirror(sessionID string, until *time.Time, level store.AutoModeLevel) uint64 {
	normLevel := normalizeAutoModeLevelEnum(level)
	var untilCopy *time.Time
	if until != nil {
		u := until.UTC()
		untilCopy = &u
	}
	o.mu.Lock()
	if o.autoModeStates == nil {
		o.autoModeStates = make(map[string]sessionAutoModeState)
	}
	st := o.autoModeStates[sessionID]
	st.epoch++
	st.initialized = true
	st.until = untilCopy
	st.level = normLevel
	o.autoModeStates[sessionID] = st
	o.mu.Unlock()
	return st.epoch
}

func (o *Orchestrator) syncAutoModeMirrorFromDB(sessionID string, until *time.Time, level store.AutoModeLevel) uint64 {
	normLevel := normalizeAutoModeLevelEnum(level)
	var untilCopy *time.Time
	if until != nil {
		u := until.UTC()
		untilCopy = &u
	}
	o.mu.Lock()
	if o.autoModeStates == nil {
		o.autoModeStates = make(map[string]sessionAutoModeState)
	}
	st := o.autoModeStates[sessionID]
	changed := !st.initialized || st.level != normLevel || !timePtrEqual(st.until, untilCopy)
	if changed {
		st.epoch++
		st.initialized = true
		st.until = untilCopy
		st.level = normLevel
		o.autoModeStates[sessionID] = st
	}
	o.mu.Unlock()
	return st.epoch
}

func (o *Orchestrator) isAutoModeMirrorValidLocked(
	sessionID string,
	expectedEpoch uint64,
	expectedLevel store.AutoModeLevel,
	now time.Time,
) bool {
	if o == nil || o.autoModeStates == nil {
		return false
	}
	st, ok := o.autoModeStates[sessionID]
	if !ok || !st.initialized {
		return false
	}
	return st.epoch == expectedEpoch &&
		st.until != nil &&
		now.Before(*st.until) &&
		st.level == normalizeAutoModeLevelEnum(expectedLevel)
}

func (o *Orchestrator) verifyAutoModeMirror(
	sessionID string,
	expectedEpoch uint64,
	expectedLevel store.AutoModeLevel,
) bool {
	now := o.now()
	o.mu.Lock()
	ok := o.isAutoModeMirrorValidLocked(sessionID, expectedEpoch, expectedLevel, now)
	o.mu.Unlock()
	return ok
}

func timePtrEqual(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Equal(*b)
}

// DisableAutoMode immediately disables temporary auto-mode for sessionID,
// resets auto_mode_level to smart_readonly, bumps the session auto-mode epoch,
// and clears session review caches.
func (o *Orchestrator) DisableAutoMode(ctx context.Context, sessionID string) error {
	if ctx == nil {
		return fmt.Errorf("disable auto mode: nil context: %w", ErrInvalidConfig)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("disable auto mode: empty session_id: %w", ErrInvalidConfig)
	}

	autoMu := o.getAutoModeLock(sessionID)
	autoMu.Lock()
	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.Lock()
	now := o.now()
	if err := o.store.Sessions().SetAutoMode(ctx, sessionID, nil, store.AutoModeLevelSmartReadonly, now); err != nil {
		scopeMu.Unlock()
		autoMu.Unlock()
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("disable auto mode %q: %w", sessionID, ErrSessionNotFound)
		}
		return fmt.Errorf("disable auto mode persist %q: %w", sessionID, err)
	}
	o.setAutoModeMirror(sessionID, nil, store.AutoModeLevelSmartReadonly)
	o.cancelAutoModeTimer(sessionID)
	if o.autoReviewer != nil {
		o.autoReviewer.ClearSessionCache(sessionID)
	}
	scopeMu.Unlock()
	autoMu.Unlock()

	enabled := false
	serverTime := now
	o.emit(nil, Event{
		Type:          EventAutoModeChanged,
		SessionID:     sessionID,
		Timestamp:     now,
		Enabled:       &enabled,
		AutoUntil:     nil,
		AutoModeLevel: store.AutoModeLevelSmartReadonly,
		ServerTime:    &serverTime,
	})
	return nil
}

type pendingReconcileSnapshot struct {
	entry      *pendingEntry
	info       PendingApproval
	userIntent string
	nodeMeta   AutoReviewNodeMeta
	primaryLLM resolvedLLM
	sink       func(Event)
}

func (o *Orchestrator) reconcilePendingApprovalsForAutoMode(
	ctx context.Context,
	sessionID string,
	level store.AutoModeLevel,
	capturedEpoch uint64,
) int {
	// Step 1: Snapshot all pending entries for sessionID under leaf lock o.mu,
	// then immediately release o.mu before any DB/LLM I/O.
	o.mu.Lock()
	var snapshots []pendingReconcileSnapshot
	for _, entry := range o.pending {
		if entry == nil || entry.info.SessionID != sessionID {
			continue
		}
		snapshots = append(snapshots, pendingReconcileSnapshot{
			entry:      entry,
			info:       entry.info,
			userIntent: entry.userIntent,
			nodeMeta:   entry.nodeMeta,
			primaryLLM: entry.primaryLLM,
			sink:       entry.sink,
		})
	}
	o.mu.Unlock()

	if len(snapshots) == 0 {
		return 0
	}

	reviewCfg := LoadAutoReviewConfig(ctx, o.store)
	var fallbackPrimary resolvedLLM
	var fallbackPrimaryOnce sync.Once
	resolveFallbackPrimary := func() resolvedLLM {
		fallbackPrimaryOnce.Do(func() {
			if sess, err := o.store.Sessions().GetByID(ctx, sessionID); err == nil && sess != nil {
				if r, rErr := o.resolveLLMClient(ctx, sess, RunOptions{}); rErr == nil {
					fallbackPrimary = r
				}
			}
		})
		return fallbackPrimary
	}

	semCap := reviewCfg.MaxConcurrency
	if semCap < MinAutoReviewMaxConcurrency {
		semCap = MinAutoReviewMaxConcurrency
	}
	sem := make(chan struct{}, semCap)

	var reconciled atomic.Int32
	var wg sync.WaitGroup

	for _, snap := range snapshots {
		wg.Add(1)
		go func(s pendingReconcileSnapshot) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			if !o.verifyAutoModeMirror(sessionID, capturedEpoch, level) {
				return
			}

			guardRes := o.evaluateGuardForAutoMode(s.info.Command, level)

			// Layer 0 hard block (including L3): NEVER call LLM; refresh block reason on pending card.
			if guardRes.Layer0HardBlocked || guardRes.Level == guard.RiskLevelL3 {
				o.updatePendingApprovalReviewMeta(
					s.entry,
					s.sink,
					true,
					guardRes.AutoApproveBlockCode,
					guardRes.AutoApproveBlockReason,
					ReviewSourceStaticGuard,
					"",
					0,
				)
				return
			}

			// Layer 1A / Layer 1B deterministic static fast-path.
			if guardRes.Level == guard.RiskLevelL1 || (!guardRes.AutoApproveBlocked && !guardRes.LLMReviewEligible) {
				trigger := store.TriggerAutoMode
				meta := approvalReviewMeta{
					source:   ReviewSourceStaticGuard,
					decision: "allow",
				}
				if guardRes.Level == guard.RiskLevelL1 {
					trigger = store.TriggerL1Auto
					meta.source = ReviewSourceNone
				}
				if o.tryReconcileApprovePending(ctx, sessionID, level, capturedEpoch, s.entry, s.info, trigger, meta) {
					reconciled.Add(1)
				}
				return
			}

			// Grey-zone L2 eligible for Layer 2 LLM semantic review.
			if guardRes.LLMReviewEligible {
				if !reviewCfg.Enabled || o.autoReviewer == nil {
					// LLM review disabled: never emit approval_reviewing or LLM_REVIEW_ERROR.
					o.updatePendingApprovalReviewMeta(
						s.entry,
						s.sink,
						true,
						guardRes.AutoApproveBlockCode,
						guardRes.AutoApproveBlockReason,
						ReviewSourceStaticGuard,
						"",
						0,
					)
					return
				}

				primary := s.primaryLLM
				if primary.client == nil {
					primary = resolveFallbackPrimary()
				}
				userIntent := s.userIntent
				if userIntent == "" {
					userIntent = o.loadCurrentTurnRawUserIntent(ctx, sessionID, nil)
				}
				nodeMeta := s.nodeMeta
				if nodeMeta.NodeID == "" && nodeMeta.Hostname == "" {
					if n, nErr := o.store.Nodes().GetByID(ctx, s.info.NodeID); nErr == nil && n != nil {
						nodeMeta = buildAutoReviewNodeMeta(n, s.info.NodeID)
					} else {
						nodeMeta = buildAutoReviewNodeMeta(nil, s.info.NodeID)
					}
				}

				// L-03: Re-verify live auto-mode mirror right before emitting approval_reviewing
				// so a concurrent DisableAutoMode / expiry never leaves a stale reviewing badge.
				if !o.verifyAutoModeMirror(sessionID, capturedEpoch, level) {
					return
				}

				// Emit lightweight approval_reviewing before entering Layer 2 LLM review.
				o.emit(s.sink, Event{
					Type:          EventApprovalReviewing,
					SessionID:     sessionID,
					MessageID:     s.info.MessageID,
					TaskID:        s.info.TaskID,
					ToolCallID:    s.info.ToolCallID,
					NodeID:        s.info.NodeID,
					Command:       s.info.Command,
					AutoModeLevel: level,
					ReviewModel:   o.autoReviewer.PreviewModel(ctx, primary),
					Timestamp:     o.now(),
				})

				reviewRes := o.autoReviewer.Review(ctx, AutoReviewInput{
					SessionID:     sessionID,
					NodeID:        s.info.NodeID,
					AutoModeLevel: level,
					UserIntent:    userIntent,
					NodeMeta:      nodeMeta,
					CommandRaw:    s.info.Command,
					ASTSummary:    guardRes.ASTSummary,
					PrimaryLLM:    primary,
				})
				if !reviewRes.Allowed {
					o.updatePendingApprovalReviewMeta(
						s.entry,
						s.sink,
						true,
						reviewRes.BlockCode,
						reviewRes.BlockReason,
						ReviewSourceLLMReviewer,
						reviewRes.ReviewModel,
						reviewRes.LatencyMS,
					)
					return
				}

				meta := approvalReviewMeta{
					source:     ReviewSourceLLMReviewer,
					decision:   reviewRes.Decision,
					model:      reviewRes.ReviewModel,
					reason:     reviewRes.Reason,
					latencyMS:  reviewRes.LatencyMS,
					confidence: reviewRes.Confidence,
				}
				if o.tryReconcileApprovePending(ctx, sessionID, level, capturedEpoch, s.entry, s.info, store.TriggerAutoModeLLMReview, meta) {
					reconciled.Add(1)
				} else {
					// L-03: Reconcile was aborted (e.g. auto-mode disabled/downgraded/expired
					// or config tightened while in flight) -> emit refreshed approval_required
					// so frontend immediately clears any lingering reviewing indicator.
					o.refreshPendingApprovalEvent(s.entry, s.sink)
				}
				return
			}

			// Fallback static block (e.g. non-AutoModeEvaluator mock).
			o.updatePendingApprovalReviewMeta(
				s.entry,
				s.sink,
				true,
				guardRes.AutoApproveBlockCode,
				guardRes.AutoApproveBlockReason,
				ReviewSourceStaticGuard,
				"",
				0,
			)
		}(snap)
	}

	wg.Wait()
	return int(reconciled.Load())
}

// refreshPendingApprovalEvent re-emits EventApprovalRequired for a still-pending
// entry to clear stale frontend reviewing badges after an aborted B2 reconcile (L-03).
func (o *Orchestrator) refreshPendingApprovalEvent(entry *pendingEntry, sink func(Event)) {
	if entry == nil {
		return
	}
	o.mu.Lock()
	cur, ok := o.pending[entry.info.TaskID]
	if !ok || cur != entry {
		o.mu.Unlock()
		return
	}
	infoCopy := entry.info
	o.mu.Unlock()
	o.emit(sink, buildApprovalRequiredEvent(infoCopy, o.now()))
}

// updatePendingApprovalReviewMeta updates entry.info under o.mu, makes a value
// copy inside the lock to avoid data races, and emits a refreshed EventApprovalRequired.
func (o *Orchestrator) updatePendingApprovalReviewMeta(
	entry *pendingEntry,
	sink func(Event),
	blocked bool,
	blockCode string,
	blockReason string,
	reviewSource string,
	reviewModel string,
	reviewLatencyMS int64,
) {
	if entry == nil {
		return
	}
	o.mu.Lock()
	cur, ok := o.pending[entry.info.TaskID]
	if !ok || cur != entry {
		o.mu.Unlock()
		return
	}
	entry.info.AutoApproveBlocked = blocked
	entry.info.AutoApproveBlockCode = blockCode
	entry.info.AutoApproveBlockReason = blockReason
	entry.info.ReviewSource = reviewSource
	entry.info.ReviewModel = reviewModel
	entry.info.ReviewLatencyMS = reviewLatencyMS
	updatedCopy := entry.info
	o.mu.Unlock()

	o.emit(sink, buildApprovalRequiredEvent(updatedCopy, o.now()))
}

// tryReconcileApprovePending re-acquires the per-session R-09 scope RLock,
// verifies node membership, ScopeGeneration, live DB + o.mu epoch mirror for
// AutoModeUntil+AutoModeLevel (strict lock order: scopeLocks -> o.mu), and live
// auto_review config, atomically claims the pending entry, and delivers a
// non-blocking autoReconciled outcome on entry.decisionCh.
func (o *Orchestrator) tryReconcileApprovePending(
	ctx context.Context,
	sessionID string,
	expectedLevel store.AutoModeLevel,
	expectedEpoch uint64,
	entry *pendingEntry,
	snapInfo PendingApproval,
	trigger store.TriggerType,
	meta approvalReviewMeta,
) bool {
	if entry == nil {
		return false
	}
	checkCtx := ctx
	if checkCtx == nil || checkCtx.Err() != nil {
		checkCtx = o.baseCtx
	}

	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.RLock()

	inScope, scopeErr := o.isNodeInSessionScope(checkCtx, sessionID, snapInfo.NodeID)
	curSess, sessErr := o.store.Sessions().GetByID(checkCtx, sessionID)
	if scopeErr != nil || sessErr != nil {
		scopeMu.RUnlock()
		return false
	}

	if !inScope || curSess == nil || curSess.ScopeGeneration != snapInfo.ScopeGeneration {
		scopeMu.RUnlock()
		o.mu.Lock()
		if cur, ok := o.pending[snapInfo.TaskID]; ok && cur == entry {
			delete(o.pending, snapInfo.TaskID)
			o.mu.Unlock()
			select {
			case entry.decisionCh <- approvalOutcome{
				scopeRevoked: true,
				revokeReason: "节点已移出当前会话作用域或会话作用域已变更，待审批命令已自动作废",
			}:
			default:
			}
		} else {
			o.mu.Unlock()
		}
		return false
	}

	// TOCTOU guard: re-verify auto mode is still active AND tier still matches
	// the exact level used during evaluation/review.
	now := o.now()
	if curSess.AutoModeUntil == nil || !now.Before(*curSess.AutoModeUntil) ||
		normalizeAutoModeLevelEnum(curSess.AutoModeLevel) != normalizeAutoModeLevelEnum(expectedLevel) {
		scopeMu.RUnlock()
		return false
	}

	// Detail #5: For LLM-reviewed auto-approvals, re-verify current auto_review
	// config is still enabled and MinConfidence threshold is still satisfied.
	if trigger == store.TriggerAutoModeLLMReview {
		curReviewCfg := LoadAutoReviewConfig(checkCtx, o.store)
		if !curReviewCfg.Enabled || meta.confidence < curReviewCfg.MinConfidence {
			scopeMu.RUnlock()
			return false
		}
	}

	// Strict lock order: scopeLocks[sessionID] -> o.mu (leaf lock).
	o.mu.Lock()
	if !o.isAutoModeMirrorValidLocked(sessionID, expectedEpoch, expectedLevel, now) {
		o.mu.Unlock()
		scopeMu.RUnlock()
		return false
	}
	cur, ok := o.pending[snapInfo.TaskID]
	if !ok || cur != entry {
		o.mu.Unlock()
		scopeMu.RUnlock()
		return false
	}
	if !entry.expiresAt.IsZero() && !entry.expiresAt.After(now) {
		delete(o.pending, snapInfo.TaskID)
		o.mu.Unlock()
		scopeMu.RUnlock()
		select {
		case entry.decisionCh <- approvalOutcome{approvalExpired: true}:
		default:
		}
		return false
	}
	delete(o.pending, snapInfo.TaskID)
	o.mu.Unlock()
	scopeMu.RUnlock()

	select {
	case entry.decisionCh <- approvalOutcome{
		autoReconciled: true,
		autoTrigger:    trigger,
		autoModeEpoch:  expectedEpoch,
		autoModeLevel:  expectedLevel,
		reviewMeta:     meta,
	}:
		return true
	default:
		return false
	}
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

func (o *Orchestrator) getSessionScopeLock(sessionID string) *sync.RWMutex {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.scopeLocks == nil {
		o.scopeLocks = make(map[string]*sync.RWMutex)
	}
	lk, ok := o.scopeLocks[sessionID]
	if !ok {
		lk = &sync.RWMutex{}
		o.scopeLocks[sessionID] = lk
	}
	return lk
}

// MutateSessionScope executes mutateFn (e.g. AddNode, RemoveNode, or ReplaceNodes)
// under the per-session write barrier and revokes pending approvals for
// removedNodeIDs before releasing the lock. Concurrent command dispatches
// acquire the read lock across their live scope/ScopeGeneration check and
// hub.DispatchCommand, eliminating the TOCTOU window (R-09).
func (o *Orchestrator) MutateSessionScope(
	ctx context.Context,
	sessionID string,
	removedNodeIDs []string,
	mutateFn func(ctx context.Context) error,
) error {
	return o.MutateSessionScopeDynamic(ctx, sessionID, func(ctx context.Context) ([]string, error) {
		if mutateFn != nil {
			if err := mutateFn(ctx); err != nil {
				return nil, err
			}
		}
		return removedNodeIDs, nil
	})
}

// MutateSessionScopeDynamic acquires the shared global scope-membership lock
// (scopeMembershipMu.RLock) followed by the per-session write barrier BEFORE
// reading current session bindings and computing removedNodeIDs inside mutateFn,
// ensuring neither stale snapshots, concurrent node deletions, nor concurrent
// command dispatches can race with scope mutations (R-09).
func (o *Orchestrator) MutateSessionScopeDynamic(
	ctx context.Context,
	sessionID string,
	mutateFn func(ctx context.Context) (removedNodeIDs []string, err error),
) error {
	sessionID = strings.TrimSpace(sessionID)
	if o == nil || sessionID == "" {
		if mutateFn != nil {
			_, err := mutateFn(ctx)
			return err
		}
		return nil
	}
	o.scopeMembershipMu.RLock()
	defer o.scopeMembershipMu.RUnlock()

	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.Lock()
	defer scopeMu.Unlock()

	var removedNodeIDs []string
	if mutateFn != nil {
		var err error
		removedNodeIDs, err = mutateFn(ctx)
		if err != nil {
			return err
		}
	}
	if len(removedNodeIDs) > 0 {
		o.RevokePendingApprovalsForNodes(ctx, sessionID, removedNodeIDs)
	}
	return nil
}

// MutateMultiSessionScope acquires scopeMembershipMu.RLock and per-session write
// barriers for all affected sessionIDs in canonical ascending order (deadlock-free),
// executes mutateFn, and revokes any pending approvals targeting removedNodeIDs
// across all locked sessions before releasing the barriers (R-09).
func (o *Orchestrator) MutateMultiSessionScope(
	ctx context.Context,
	sessionIDs []string,
	removedNodeIDs []string,
	mutateFn func(ctx context.Context) error,
) error {
	if o == nil {
		if mutateFn != nil {
			return mutateFn(ctx)
		}
		return nil
	}

	o.scopeMembershipMu.RLock()
	defer o.scopeMembershipMu.RUnlock()

	sortedIDs := canonicalizeSessionIDs(sessionIDs)

	locks := make([]*sync.RWMutex, 0, len(sortedIDs))
	for _, sid := range sortedIDs {
		lk := o.getSessionScopeLock(sid)
		lk.Lock()
		locks = append(locks, lk)
	}
	defer func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].Unlock()
		}
	}()

	if mutateFn != nil {
		if err := mutateFn(ctx); err != nil {
			return err
		}
	}
	if len(removedNodeIDs) > 0 {
		for _, sid := range sortedIDs {
			o.RevokePendingApprovalsForNodes(ctx, sid, removedNodeIDs)
		}
	}
	return nil
}

// MutateGlobalNodeDeleteScope acquires the exclusive global scope-membership
// lock (scopeMembershipMu.Lock) BEFORE calling listAffectedFn to enumerate every
// session bound to nodeID, blocking any concurrent session-node binding changes
// during enumeration. It then acquires all affected per-session scope write locks
// in canonical ascending order, executes mutateFn (deleting the node), and revokes
// pending approvals targeting nodeID across all affected sessions before releasing
// the locks in reverse order (R-09).
func (o *Orchestrator) MutateGlobalNodeDeleteScope(
	ctx context.Context,
	nodeID string,
	listAffectedFn func(ctx context.Context) ([]string, error),
	mutateFn func(ctx context.Context) error,
) error {
	if o == nil {
		if mutateFn != nil {
			return mutateFn(ctx)
		}
		return nil
	}

	o.scopeMembershipMu.Lock()
	defer o.scopeMembershipMu.Unlock()

	var affectedIDs []string
	if listAffectedFn != nil {
		var err error
		affectedIDs, err = listAffectedFn(ctx)
		if err != nil {
			return err
		}
	}
	sortedIDs := canonicalizeSessionIDs(affectedIDs)

	locks := make([]*sync.RWMutex, 0, len(sortedIDs))
	for _, sid := range sortedIDs {
		lk := o.getSessionScopeLock(sid)
		lk.Lock()
		locks = append(locks, lk)
	}
	defer func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].Unlock()
		}
	}()

	if mutateFn != nil {
		if err := mutateFn(ctx); err != nil {
			return err
		}
	}
	if cleanNodeID := strings.TrimSpace(nodeID); cleanNodeID != "" {
		removed := []string{cleanNodeID}
		for _, sid := range sortedIDs {
			o.RevokePendingApprovalsForNodes(ctx, sid, removed)
		}
	}
	return nil
}

func canonicalizeSessionIDs(sessionIDs []string) []string {
	seen := make(map[string]struct{}, len(sessionIDs))
	sortedIDs := make([]string, 0, len(sessionIDs))
	for _, raw := range sessionIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" {
			continue
		}
		if _, ok := seen[sid]; ok {
			continue
		}
		seen[sid] = struct{}{}
		sortedIDs = append(sortedIDs, sid)
	}
	slices.Sort(sortedIDs)
	return sortedIDs
}

// RevokePendingApprovalsForNodes invalidates all pending command approvals in
// sessionID whose target node is in removedNodeIDs, immediately unblocking waiters
// so they emit rejection/revocation events and never dispatch to removed nodes.
func (o *Orchestrator) RevokePendingApprovalsForNodes(
	ctx context.Context,
	sessionID string,
	removedNodeIDs []string,
) int {
	sessionID = strings.TrimSpace(sessionID)
	if o == nil || sessionID == "" || len(removedNodeIDs) == 0 {
		return 0
	}
	removedSet := make(map[string]struct{}, len(removedNodeIDs))
	for _, nid := range removedNodeIDs {
		if clean := strings.TrimSpace(nid); clean != "" {
			removedSet[clean] = struct{}{}
		}
	}
	if len(removedSet) == 0 {
		return 0
	}

	var revoked []*pendingEntry
	o.mu.Lock()
	for taskID, entry := range o.pending {
		if entry.info.SessionID != sessionID {
			continue
		}
		if _, match := removedSet[entry.info.NodeID]; match {
			delete(o.pending, taskID)
			revoked = append(revoked, entry)
		}
	}
	o.mu.Unlock()

	for _, entry := range revoked {
		entry.decisionCh <- approvalOutcome{
			scopeRevoked: true,
			revokeReason: "节点已移出当前会话作用域，待审批命令已自动作废",
		}
	}
	return len(revoked)
}

func (o *Orchestrator) isNodeInSessionScope(ctx context.Context, sessionID, nodeID string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bindings, err := o.store.Sessions().ListNodes(ctx, sessionID)
	if err != nil {
		return false, err
	}
	for _, b := range bindings {
		if b != nil && b.NodeID == nodeID {
			return true, nil
		}
	}
	return false, nil
}

// makeSubagentScopeChecker returns a live hot scope verification callback for
// sessionID. It synchronizes against concurrent scope mutations and global node
// deletions without holding scopeMembershipMu or activeSessionRun.mu across DB
// or Hub I/O.
func (o *Orchestrator) makeSubagentScopeChecker(sessionID string) SubagentScopeChecker {
	sessionID = strings.TrimSpace(sessionID)
	return func(checkCtx context.Context, nodeID string) error {
		nodeID = strings.TrimSpace(nodeID)
		if sessionID == "" || nodeID == "" {
			return fmt.Errorf("subagent scope check: empty session_id or node_id: %w", ErrNodeRemovedFromScope)
		}
		if checkCtx == nil {
			checkCtx = o.baseCtx
		}
		if err := checkCtx.Err(); err != nil {
			return err
		}

		// Zero-I/O barrier ensuring any in-flight global node deletion has
		// committed before we inspect live session bindings.
		o.scopeMembershipMu.RLock()
		o.scopeMembershipMu.RUnlock()

		scopeMu := o.getSessionScopeLock(sessionID)
		scopeMu.RLock()
		inScope, err := o.isNodeInSessionScope(checkCtx, sessionID, nodeID)
		scopeMu.RUnlock()
		if err != nil {
			return fmt.Errorf("subagent scope check session %q node %q: %w", sessionID, nodeID, err)
		}
		if !inScope {
			return fmt.Errorf("subagent scope check session %q node %q: %w", sessionID, nodeID, ErrNodeRemovedFromScope)
		}
		return nil
	}
}

// makeSubagentDispatchGate returns an atomic dispatch barrier for sessionID
// aligned with the R-09 normal-command barrier: it holds per-session
// scopeMu.RLock() across final live membership verification and the
// microsecond hub.DispatchCommand enqueue so MutateSessionScope /
// MutateGlobalNodeDeleteScope write locks can never race between check and
// dispatch (H-01).
func (o *Orchestrator) makeSubagentDispatchGate(sessionID string) SubagentDispatchGate {
	sessionID = strings.TrimSpace(sessionID)
	return func(gateCtx context.Context, nodeID string, dispatch func() error) error {
		nodeID = strings.TrimSpace(nodeID)
		if sessionID == "" || nodeID == "" {
			return fmt.Errorf("subagent dispatch gate: empty session_id or node_id: %w", ErrNodeRemovedFromScope)
		}
		if gateCtx == nil {
			gateCtx = o.baseCtx
		}
		if err := gateCtx.Err(); err != nil {
			return err
		}

		// Mirror R-09: hold per-session scopeMu.RLock across final live scope
		// verification and hub.DispatchCommand enqueue.
		scopeMu := o.getSessionScopeLock(sessionID)
		scopeMu.RLock()
		defer scopeMu.RUnlock()

		if err := gateCtx.Err(); err != nil {
			return err
		}
		inScope, err := o.isNodeInSessionScope(gateCtx, sessionID, nodeID)
		if err != nil {
			return fmt.Errorf("subagent dispatch gate session %q node %q: %w", sessionID, nodeID, err)
		}
		if !inScope {
			return fmt.Errorf("subagent dispatch gate session %q node %q: %w", sessionID, nodeID, ErrNodeRemovedFromScope)
		}
		if dispatch != nil {
			return dispatch()
		}
		return nil
	}
}

// SubmitApproval delivers a human decision (approve, modify, or reject) for a
// pending L2/L3 command. Modified commands are re-evaluated by Guard; L3 commands
// always require ConfirmHighRisk=true. Live session node scope is re-verified
// before accepting any decision so removed nodes can never receive commands.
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
	if !entry.expiresAt.IsZero() && !entry.expiresAt.After(o.now()) {
		delete(o.pending, decision.TaskID)
		o.mu.Unlock()
		entry.decisionCh <- approvalOutcome{approvalExpired: true}
		return fmt.Errorf("submit approval %q expired: %w", decision.TaskID, ErrApprovalNotFound)
	}
	info := entry.info
	o.mu.Unlock()

	// Live scope verification under per-session read lock (BUG-04, R-09):
	// ensure the target node is still bound to the session and ScopeGeneration
	// has not invalidated this pending approval.
	checkCtx := ctx
	if checkCtx == nil {
		checkCtx = o.baseCtx
	}
	scopeMu := o.getSessionScopeLock(info.SessionID)
	scopeMu.RLock()
	inScope, scopeErr := o.isNodeInSessionScope(checkCtx, info.SessionID, info.NodeID)
	scopeGenMismatch := false
	if scopeErr == nil && inScope {
		if curSess, sErr := o.store.Sessions().GetByID(checkCtx, info.SessionID); sErr != nil {
			scopeErr = sErr
		} else if curSess == nil || curSess.ScopeGeneration != info.ScopeGeneration {
			scopeGenMismatch = true
		}
	}
	scopeMu.RUnlock()
	if scopeErr != nil {
		return fmt.Errorf("submit approval %q verify scope: %w", decision.TaskID, scopeErr)
	}
	if !inScope || scopeGenMismatch {
		o.mu.Lock()
		cur, stillExists := o.pending[decision.TaskID]
		if stillExists && cur == entry {
			delete(o.pending, decision.TaskID)
			o.mu.Unlock()
			entry.decisionCh <- approvalOutcome{
				scopeRevoked: true,
				revokeReason: "节点已移出当前会话作用域或会话作用域已变更，待审批命令已自动作废",
			}
		} else {
			o.mu.Unlock()
		}
		return fmt.Errorf("submit approval %q node %q: %w", decision.TaskID, info.NodeID, ErrNodeRemovedFromScope)
	}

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
			if errors.Is(submitErr, ErrApprovalNotFound) || errors.Is(submitErr, ErrNodeRemovedFromScope) {
				continue
			}
			return applied, skippedL3, submitErr
		}
		applied = append(applied, item.TaskID)
	}
	return applied, skippedL3, nil
}

type toolExecOutcome struct {
	text           string
	isError        bool
	skillMeta      *skillToolMeta
	subagentMeta   *subagentToolMeta
	logInspectMeta *logInspectToolMeta
}

func sessionToolFilter(skillsToolEnabled, subagentToolEnabled, logInspectToolEnabled bool) func(string) bool {
	return func(name string) bool {
		if name == LoadSkillToolName && !skillsToolEnabled {
			return false
		}
		if name == SpawnReadonlySubagentToolName && !subagentToolEnabled {
			return false
		}
		if name == InspectLogAttachmentToolName && !logInspectToolEnabled {
			return false
		}
		return true
	}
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

	// Capture the current turn's raw user intent strictly from persisted user
	// text BEFORE any log/image attachment hydration for Layer 2 zero-trust isolation.
	if rawHistory, hErr := o.store.Messages().ListBySession(runCtx, sessionID); hErr == nil {
		run.setUserIntent(extractCurrentTurnRawUserIntent(rawHistory))
	}

	stepsUsed := 0
	turnRotations := 0
	proactiveRollupDone := false
	contextLengthRecovered := false
	payloadTooLargeRecovered := false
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

		sessMeta := ParsePromptSnapshotMeta(sessNow.PromptSnapshotMetaJSON)
		subagentAllowed := sessMeta.SubagentToolEnabled && o.subagentRunner != nil
		logInspectAllowed := sessMeta.LogInspectToolEnabled && o.attachments != nil
		toolFilter := sessionToolFilter(sessMeta.SkillsToolEnabled, subagentAllowed, logInspectAllowed)

		supportsVision := resolved.supportsVision()
		if err := o.hydrateActiveImages(runCtx, sessionID, msgs, supportsVision); err != nil {
			if runCtx.Err() != nil {
				o.emit(sink, Event{
					Type:      EventRunAborted,
					SessionID: sessionID,
					Timestamp: o.now(),
					StepsUsed: stepsUsed,
				})
				if stepsUsed > 0 {
					o.maybeTriggerAutoTitle(o.baseCtx, sessionID, resolved, "", sink)
				}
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
			return nil, fmt.Errorf("hydrate active images step %d: %w", stepsUsed+1, err)
		}
		if err := o.hydrateActiveLogAttachments(runCtx, sessionID, msgs, logInspectAllowed); err != nil {
			if runCtx.Err() != nil {
				o.emit(sink, Event{
					Type:      EventRunAborted,
					SessionID: sessionID,
					Timestamp: o.now(),
					StepsUsed: stepsUsed,
				})
				if stepsUsed > 0 {
					o.maybeTriggerAutoTitle(o.baseCtx, sessionID, resolved, "", sink)
				}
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
			return nil, fmt.Errorf("hydrate active log attachments step %d: %w", stepsUsed+1, err)
		}
		msgs = o.transformMessagesForResolvedWithVision(msgs, resolved, supportsVision)

		baseReq := wire.ChatRequest{
			SessionID:      sessionID,
			Model:          resolved.modelID,
			SystemPrompt:   sysPrompt,
			EphemeralTail:  ephemeralTail,
			Messages:       msgs,
			Tools:          o.tools.DefinitionsFiltered(toolFilter),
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
				if stepsUsed > 0 {
					o.maybeTriggerAutoTitle(o.baseCtx, sessionID, resolved, "", sink)
				}
				return &RunResult{
					SessionID: sessionID,
					Status:    RunStatusAborted,
					StepsUsed: stepsUsed,
				}, ErrAborted
			}
			// Vision unsupported: fail immediately with clear guidance, NEVER trigger Rollup.
			if errors.Is(err, wire.ErrVisionNotSupported) {
				o.emit(sink, Event{
					Type:      EventRunError,
					SessionID: sessionID,
					Timestamp: o.now(),
					Error:     "当前模型不支持图片/视觉输入，请切换支持视觉的模型或在设置页开启视觉能力后重试。",
				})
				return nil, fmt.Errorf("llm stream chat step %d: %w", stepsUsed+1, err)
			}
			// Payload too large (e.g. HTTP 413 / image payload cap): only allow a single
			// passive image-offload Rollup if the archivable range (between rollup anchor
			// and the protected current turn) actually contains at least 1 older image.
			if errors.Is(err, wire.ErrPayloadTooLarge) {
				if !emittedStreamData && !payloadTooLargeRecovered {
					payloadTooLargeRecovered = true
					hasArchivable, archErr := o.hasArchivableImagesForRollup(runCtx, sessionID, 1)
					if archErr == nil && hasArchivable {
						if o.logger != nil {
							o.logger.Warn("upstream payload too large; attempting passive image-offload rollup",
								slog.String("session_id", sessionID),
							)
						}
						if _, rollupErr := o.executeImageRollup(runCtx, sessionID, resolved, 1, sink); rollupErr == nil {
							continue
						} else if o.logger != nil {
							o.logger.Warn("passive image-offload rollup failed",
								slog.String("session_id", sessionID),
								slog.Any("err", rollupErr),
							)
						}
					}
				}
				o.emit(sink, Event{
					Type:      EventRunError,
					SessionID: sessionID,
					Timestamp: o.now(),
					Error:     "请求图片总体积或张数超出上游模型限制，请减小图片体积或减少单次上传张数后重试。",
				})
				return nil, fmt.Errorf("llm stream chat step %d: %w", stepsUsed+1, err)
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
		if len(toolCalls) > o.maxToolCallsPerTurn {
			o.clearSessionStepState(sessionID)
			msg := fmt.Sprintf("模型单轮返回了 %d 个工具调用，超过系统上限（%d），已拦截本次响应，请重试或缩小排查范围。", len(toolCalls), o.maxToolCallsPerTurn)
			o.emit(sink, Event{
				Type:      EventRunError,
				SessionID: sessionID,
				Timestamp: o.now(),
				Error:     msg,
			})
			return nil, fmt.Errorf("step %d: %d tool calls exceeds limit %d: %w", stepsUsed+1, len(toolCalls), o.maxToolCallsPerTurn, ErrTooManyToolCalls)
		}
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
			o.clearSessionStepState(sessionID)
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
		// Drop local references to hydrated ImageBase64 payloads so releasing
		// warmingSnap after approval wait allows immediate garbage collection.
		baseReq.Messages = nil
		msgs = nil

		// Execute all tool calls in this round with bounded concurrency and collect
		// results in their original order (BUG-05).
		run.resetRoundLoadedSkills()
		results := make([]toolExecOutcome, len(toolCalls))
		sem := make(chan struct{}, o.maxConcurrentToolCalls)
		var wg sync.WaitGroup
		for i, tc := range toolCalls {
			wg.Add(1)
			go func(idx int, call ToolCall) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						if o.logger != nil {
							o.logger.Error("tool call goroutine panicked",
								slog.String("session_id", sessionID),
								slog.String("assistant_msg_id", assistantMsg.ID),
								slog.String("tool_call_id", call.ID),
								slog.String("tool_name", call.Function.Name),
								slog.Any("panic", r),
								slog.String("stack", string(debug.Stack())),
							)
						}
						results[idx] = toolExecOutcome{
							text:    fmt.Sprintf("错误: 工具 %q 执行发生内部异常，已安全拦截。", call.Function.Name),
							isError: true,
						}
					}
				}()
				select {
				case sem <- struct{}{}:
				case <-runCtx.Done():
					results[idx] = toolExecOutcome{text: "命令执行已被中止。", isError: true}
					return
				}
				defer func() { <-sem }()
				results[idx] = o.executeSingleToolCall(runCtx, run, sessionID, assistantMsg.ID, call, scopedNodes, resolved, toolFilter, sink)
			}(i, tc)
		}
		wg.Wait()
		run.resetRoundLoadedSkills()
		run.stopAllWarmers()

		if runCtx.Err() != nil {
			o.clearSessionStepState(sessionID)
			o.emit(sink, Event{
				Type:      EventRunAborted,
				SessionID: sessionID,
				Timestamp: o.now(),
				StepsUsed: stepsUsed,
			})
			o.maybeTriggerAutoTitle(o.baseCtx, sessionID, resolved, visibleContent, sink)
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

			toolCreatedAt := o.now()
			if toolCreatedAt.Before(assistantMsg.CreatedAt) {
				toolCreatedAt = assistantMsg.CreatedAt
			}
			toolCallsMeta := marshalToolMessageMeta(tc.ID, tc.Function.Name)
			if results[i].skillMeta != nil {
				toolCallsMeta = marshalSkillToolMessageMeta(tc.ID, tc.Function.Name, results[i].skillMeta)
			} else if results[i].subagentMeta != nil {
				toolCallsMeta = marshalSubagentToolMessageMeta(tc.ID, tc.Function.Name, results[i].subagentMeta)
			} else if results[i].logInspectMeta != nil {
				toolCallsMeta = marshalLogInspectToolMessageMeta(tc.ID, tc.Function.Name, results[i].logInspectMeta)
			}
			toolMsg := &store.Message{
				ID:            newID("msg"),
				SessionID:     sessionID,
				Role:          store.RoleTool,
				Content:       results[i].text,
				ToolCallsJSON: toolCallsMeta,
				BlocksJSON:    toolBlocksJSON,
				CreatedAt:     toolCreatedAt,
			}
			if err := o.store.Messages().Create(runCtx, toolMsg); err != nil {
				return nil, fmt.Errorf("persist tool message for %q: %w", tc.ID, err)
			}
		}

		stepsUsed++
	}

	o.markSessionPausedStepLimit(sessionID, stepsUsed)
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
	resolved resolvedLLM,
	toolFilter func(string) bool,
	sink func(Event),
) toolExecOutcome {
	tool, ok := o.tools.LookupFiltered(tc.Function.Name, toolFilter)
	if !ok {
		names := o.tools.NamesFiltered(toolFilter)
		if len(names) == 0 {
			return toolExecOutcome{
				text:    fmt.Sprintf("错误: 不支持的工具 %q，当前未注册任何可用工具。", tc.Function.Name),
				isError: true,
			}
		}
		return toolExecOutcome{
			text:    fmt.Sprintf("错误: 不支持的工具 %q，仅允许调用 %s。", tc.Function.Name, strings.Join(names, ", ")),
			isError: true,
		}
	}

	outcome, err := o.tools.ExecuteTool(runCtx, tool, ToolCallContext{
		SessionID:      sessionID,
		AssistantMsgID: assistantMsgID,
		ToolCallID:     tc.ID,
		ToolName:       tc.Function.Name,
		RawArguments:   tc.Function.Arguments,
		ScopedNodes:    scopedNodes,
		EventSink:      sink,
		run:            run,
		resolved:       resolved,
	})
	if err != nil {
		if outcome.Text != "" {
			return toolExecOutcome{
				text:           outcome.Text,
				isError:        true,
				subagentMeta:   outcome.subagentMeta,
				logInspectMeta: outcome.logInspectMeta,
			}
		}
		return toolExecOutcome{
			text:    fmt.Sprintf("错误: 工具 %q 执行失败: %v", tc.Function.Name, err),
			isError: true,
		}
	}
	return toolExecOutcome{
		text:           outcome.Text,
		isError:        outcome.IsError,
		skillMeta:      outcome.skillMeta,
		subagentMeta:   outcome.subagentMeta,
		logInspectMeta: outcome.logInspectMeta,
	}
}

func (o *Orchestrator) evaluateGuardForAutoMode(cmd string, level store.AutoModeLevel) guard.Result {
	if ame, ok := o.guard.(guard.AutoModeEvaluator); ok {
		return ame.EvaluateForAutoMode(cmd, string(normalizeAutoModeLevelEnum(level)))
	}
	return o.guard.Evaluate(cmd)
}

func extractCurrentTurnRawUserIntent(history []*store.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m == nil || m.Role != store.RoleUser {
			continue
		}
		// Strictly take only raw user-entered text; never hydrate or include
		// image payloads or log attachment file bodies.
		if raw := strings.TrimSpace(m.Content); raw != "" {
			return sanitizeAutoReviewUserIntent(raw)
		}
		if strings.TrimSpace(m.BlocksJSON) != "" {
			if msg, ok := reconstructUnifiedMessageFromBlocks(m); ok {
				var parts []string
				for _, blk := range msg.Blocks {
					if blk.Type == wire.BlockTypeText {
						if t := strings.TrimSpace(blk.Text); t != "" {
							parts = append(parts, t)
						}
					}
				}
				if len(parts) > 0 {
					return sanitizeAutoReviewUserIntent(strings.Join(parts, "\n"))
				}
			}
		}
		return ""
	}
	return ""
}

func (o *Orchestrator) loadCurrentTurnRawUserIntent(ctx context.Context, sessionID string, run *activeSessionRun) string {
	if run != nil {
		if cached := run.getUserIntent(); cached != "" {
			return cached
		}
	}
	if o == nil || o.store == nil || o.store.Messages() == nil {
		return ""
	}
	history, err := o.store.Messages().ListBySession(ctx, sessionID)
	if err != nil {
		return ""
	}
	return extractCurrentTurnRawUserIntent(history)
}

func (o *Orchestrator) verifyAutoModeStillActiveForLevel(
	ctx context.Context,
	sessionID string,
	expectedLevel store.AutoModeLevel,
) (bool, error) {
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if sess == nil || sess.AutoModeUntil == nil {
		return false, nil
	}
	if !o.now().Before(*sess.AutoModeUntil) {
		return false, nil
	}
	return normalizeAutoModeLevelEnum(sess.AutoModeLevel) == normalizeAutoModeLevelEnum(expectedLevel), nil
}

func nonEmptyReviewSource(source string) string {
	if strings.TrimSpace(source) == "" {
		return ReviewSourceNone
	}
	return source
}

func buildApprovalRequiredEvent(info PendingApproval, ts time.Time) Event {
	infoCopy := info
	return Event{
		Type:                   EventApprovalRequired,
		SessionID:              infoCopy.SessionID,
		MessageID:              infoCopy.MessageID,
		TaskID:                 infoCopy.TaskID,
		ToolCallID:             infoCopy.ToolCallID,
		NodeID:                 infoCopy.NodeID,
		Timestamp:              ts,
		Approval:               &infoCopy,
		Command:                infoCopy.Command,
		RiskLevel:              infoCopy.RiskLevel,
		AutoApproveBlocked:     infoCopy.AutoApproveBlocked,
		AutoApproveBlockCode:   infoCopy.AutoApproveBlockCode,
		AutoApproveBlockReason: infoCopy.AutoApproveBlockReason,
		ReviewSource:           infoCopy.ReviewSource,
		ReviewModel:            infoCopy.ReviewModel,
		ReviewLatencyMS:        infoCopy.ReviewLatencyMS,
	}
}

func (o *Orchestrator) executeCommandToolCall(
	runCtx context.Context,
	run *activeSessionRun,
	sessionID string,
	assistantMsgID string,
	tc ToolCall,
	scopedNodes map[string]*store.Node,
	resolved resolvedLLM,
	sink func(Event),
) (string, bool) {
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
		o.recordWebCommandUsage(sessionID, args.NodeID, args.Command, guard.RiskLevel(""), store.ToolDecisionDirect, store.ToolStatusError, store.ToolErrorCodeAgentOffline, nil, 0, 0)
		if viaRelay != "" {
			return fmt.Sprintf("错误: 节点 %q 处于中继失联状态 (relay_lost，上游中继 %s 离线)，当前无法下发命令。", args.NodeID, viaRelay), true
		}
		return fmt.Sprintf("错误: 节点 %q 处于中继失联状态 (relay_lost)，当前无法下发命令。", args.NodeID), true
	}
	if effectiveStatus != store.NodeStatusOnline {
		o.recordWebCommandUsage(sessionID, args.NodeID, args.Command, guard.RiskLevel(""), store.ToolDecisionDirect, store.ToolStatusError, store.ToolErrorCodeAgentOffline, nil, 0, 0)
		return fmt.Sprintf("错误: 节点 %q 当前处于离线状态 (%s)，无法执行命令，请检查其他在线节点或调整排查策略。", args.NodeID, effectiveStatus), true
	}

	taskID := newID("task")
	createdAt := o.now()
	originalCmd := args.Command

	// H-05 (R-09): Unconditionally snapshot ScopeGeneration BEFORE guard evaluation
	// and LLM review across ALL paths (L1A, L1B, LLM auto, manual pending).
	initSess, initSessErr := o.store.Sessions().GetByID(runCtx, sessionID)
	if initSessErr != nil || initSess == nil {
		return fmt.Sprintf("错误: 读取会话作用域状态失败: %v", initSessErr), true
	}
	expectedScopeGen := initSess.ScopeGeneration

	autoActive, activeLevel, capturedAutoEpoch := o.getActiveAutoMode(runCtx, sessionID, sink)
	evalLevel := store.AutoModeLevelSmartReadonly
	if autoActive {
		evalLevel = activeLevel
	}
	guardRes := o.evaluateGuardForAutoMode(originalCmd, evalLevel)

	finalCmd := originalCmd
	finalRisk := guardRes.Level
	var trigger store.TriggerType
	var approvalWaitMS int64
	reviewMeta := approvalReviewMeta{source: ReviewSourceNone}

	// H-06 atomic auto-mode dispatch barrier state (verified under scopeMu.RLock -> o.mu).
	requireAutoModeBarrier := false
	barrierAutoEpoch := uint64(0)
	barrierAutoLevel := store.AutoModeLevelSmartReadonly
	barrierRequireLLMReviewCfg := false
	barrierReviewConfidence := 0.0

	nodeMeta := buildAutoReviewNodeMeta(node, args.NodeID)
	userIntent := o.loadCurrentTurnRawUserIntent(runCtx, sessionID, run)

	needApproval := false
	var (
		pendingAutoBlocked     bool
		pendingBlockCode       string
		pendingBlockReason     string
		pendingReviewSource    string
		pendingReviewModel     string
		pendingReviewLatencyMS int64
	)

	switch {
	case guardRes.Layer0HardBlocked || guardRes.Level == guard.RiskLevelL3:
		// Layer 0 hard block: NEVER invoke AutoReviewer.
		needApproval = true
		if autoActive {
			pendingAutoBlocked = true
			pendingBlockCode = guardRes.AutoApproveBlockCode
			pendingBlockReason = guardRes.AutoApproveBlockReason
			pendingReviewSource = ReviewSourceStaticGuard
		} else {
			pendingReviewSource = ReviewSourceNone
		}

	case guardRes.Level == guard.RiskLevelL1:
		// Layer 1A: read-only allowlist (0ms / 0 tokens).
		trigger = store.TriggerL1Auto
		reviewMeta = approvalReviewMeta{source: ReviewSourceNone}

	case !autoActive:
		// Auto-mode inactive: standard L2 manual approval.
		needApproval = true
		pendingReviewSource = ReviewSourceNone

	case guardRes.Level == guard.RiskLevelL2 && !guardRes.AutoApproveBlocked && !guardRes.LLMReviewEligible:
		// Layer 1B: extended safe operational L2 static allowlist (smart_ops only).
		trigger = store.TriggerAutoMode
		requireAutoModeBarrier = true
		barrierAutoEpoch = capturedAutoEpoch
		barrierAutoLevel = activeLevel
		reviewMeta = approvalReviewMeta{
			source:   ReviewSourceStaticGuard,
			decision: "allow",
		}

	case guardRes.Level == guard.RiskLevelL2 && guardRes.LLMReviewEligible:
		// Grey-zone L2: bounded Layer 2 LLM semantic review when enabled.
		reviewCfg := LoadAutoReviewConfig(runCtx, o.store)
		if !reviewCfg.Enabled || o.autoReviewer == nil {
			needApproval = true
			pendingAutoBlocked = true
			pendingBlockCode = guardRes.AutoApproveBlockCode
			pendingBlockReason = guardRes.AutoApproveBlockReason
			pendingReviewSource = ReviewSourceStaticGuard
		} else {
			o.emit(sink, Event{
				Type:          EventApprovalReviewing,
				SessionID:     sessionID,
				MessageID:     assistantMsgID,
				TaskID:        taskID,
				ToolCallID:    tc.ID,
				NodeID:        args.NodeID,
				Command:       originalCmd,
				AutoModeLevel: activeLevel,
				ReviewModel:   o.autoReviewer.PreviewModel(runCtx, resolved),
				Timestamp:     o.now(),
			})

			reviewRes := o.autoReviewer.Review(runCtx, AutoReviewInput{
				SessionID:     sessionID,
				NodeID:        args.NodeID,
				AutoModeLevel: activeLevel,
				UserIntent:    userIntent,
				NodeMeta:      nodeMeta,
				CommandRaw:    originalCmd,
				ASTSummary:    guardRes.ASTSummary,
				PrimaryLLM:    resolved,
			})

			if reviewRes.Allowed {
				// H-05 + H-06 + Detail #5 secondary verification before emitting approval_resolved:
				// confirm auto-mode epoch/until/level, live auto_review config/MinConfidence,
				// AND ScopeGeneration have not changed while LLM review was in flight.
				curReviewCfg := LoadAutoReviewConfig(runCtx, o.store)
				cfgStillValid := curReviewCfg.Enabled && reviewRes.Confidence >= curReviewCfg.MinConfidence
				mirrorValid := o.verifyAutoModeMirror(sessionID, capturedAutoEpoch, activeLevel)
				stillValid, checkErr := o.verifyAutoModeStillActiveForLevel(runCtx, sessionID, activeLevel)
				scopeStillSame := false
				if curSessAfterReview, sErr := o.store.Sessions().GetByID(runCtx, sessionID); sErr == nil && curSessAfterReview != nil {
					scopeStillSame = curSessAfterReview.ScopeGeneration == expectedScopeGen
				}

				if !scopeStillSame {
					// Scope mutated during review (H-05): skip emitting approval_resolved
					// and let the final scopeMu.RLock() barrier reject cleanly with dispatch=0.
					trigger = store.TriggerAutoModeLLMReview
					reviewMeta = approvalReviewMeta{
						source:     ReviewSourceLLMReviewer,
						decision:   reviewRes.Decision,
						model:      reviewRes.ReviewModel,
						reason:     reviewRes.Reason,
						latencyMS:  reviewRes.LatencyMS,
						confidence: reviewRes.Confidence,
					}
				} else if checkErr == nil && stillValid && mirrorValid && cfgStillValid {
					trigger = store.TriggerAutoModeLLMReview
					requireAutoModeBarrier = true
					barrierAutoEpoch = capturedAutoEpoch
					barrierAutoLevel = activeLevel
					barrierRequireLLMReviewCfg = true
					barrierReviewConfidence = reviewRes.Confidence
					reviewMeta = approvalReviewMeta{
						source:     ReviewSourceLLMReviewer,
						decision:   reviewRes.Decision,
						model:      reviewRes.ReviewModel,
						reason:     reviewRes.Reason,
						latencyMS:  reviewRes.LatencyMS,
						confidence: reviewRes.Confidence,
					}
					o.emit(sink, Event{
						Type:            EventApprovalResolved,
						SessionID:       sessionID,
						MessageID:       assistantMsgID,
						TaskID:          taskID,
						ToolCallID:      tc.ID,
						NodeID:          args.NodeID,
						Timestamp:       o.now(),
						Action:          ApprovalActionApprove,
						Command:         originalCmd,
						RiskLevel:       guardRes.Level,
						Trigger:         trigger,
						ReviewSource:    reviewMeta.source,
						ReviewDecision:  reviewMeta.decision,
						ReviewModel:     reviewMeta.model,
						ReviewReason:    reviewMeta.reason,
						ReviewLatencyMS: reviewMeta.latencyMS,
					})
				} else {
					needApproval = true
					pendingAutoBlocked = true
					pendingBlockCode = BlockCodeLLMReviewRejected
					pendingBlockReason = "自动模式状态、档位或审查配置在审查期间已变更，已自动转入人工审批"
					pendingReviewSource = ReviewSourceLLMReviewer
					pendingReviewModel = reviewRes.ReviewModel
					pendingReviewLatencyMS = reviewRes.LatencyMS
				}
			} else {
				needApproval = true
				pendingAutoBlocked = true
				pendingBlockCode = reviewRes.BlockCode
				pendingBlockReason = reviewRes.BlockReason
				pendingReviewSource = ReviewSourceLLMReviewer
				pendingReviewModel = reviewRes.ReviewModel
				pendingReviewLatencyMS = reviewRes.LatencyMS
			}
		}

	default:
		// Defensive fallback (e.g., custom test Evaluator not implementing AutoModeEvaluator).
		if guardRes.RequiresApproval(autoActive) {
			needApproval = true
			if autoActive {
				pendingAutoBlocked = true
				pendingBlockCode = guardRes.AutoApproveBlockCode
				pendingBlockReason = guardRes.AutoApproveBlockReason
				pendingReviewSource = ReviewSourceStaticGuard
			} else {
				pendingReviewSource = ReviewSourceNone
			}
		} else {
			trigger = store.TriggerAutoMode
			requireAutoModeBarrier = true
			barrierAutoEpoch = capturedAutoEpoch
			barrierAutoLevel = activeLevel
			reviewMeta = approvalReviewMeta{
				source:   ReviewSourceStaticGuard,
				decision: "allow",
			}
		}
	}

	if needApproval {
		timeoutSec := protocol.ExecReqPayload{TimeoutSec: args.TimeoutSec}.EffectiveTimeoutSec()
		scopeGen := expectedScopeGen
		if curSess, sessErr := o.store.Sessions().GetByID(runCtx, sessionID); sessErr == nil && curSess != nil {
			scopeGen = curSess.ScopeGeneration
		}
		expectedScopeGen = scopeGen
		pendingInfo := PendingApproval{
			TaskID:                 taskID,
			SessionID:              sessionID,
			MessageID:              assistantMsgID,
			ToolCallID:             tc.ID,
			NodeID:                 args.NodeID,
			Command:                originalCmd,
			Reason:                 args.Reason,
			TimeoutSec:             timeoutSec,
			RiskLevel:              guardRes.Level,
			RuleID:                 guardRes.RuleID,
			RiskReason:             guardRes.Reason,
			ScopeGeneration:        scopeGen,
			CreatedAt:              createdAt,
			AutoApproveBlocked:     pendingAutoBlocked,
			AutoApproveBlockCode:   pendingBlockCode,
			AutoApproveBlockReason: pendingBlockReason,
			ReviewSource:           pendingReviewSource,
			ReviewModel:            pendingReviewModel,
			ReviewLatencyMS:        pendingReviewLatencyMS,
		}
		var approvalExpiresAt time.Time
		if o.approvalWaitTimeout > 0 {
			approvalExpiresAt = createdAt.Add(o.approvalWaitTimeout).UTC()
			pendingInfo.ExpiresAt = approvalExpiresAt.Format(time.RFC3339Nano)
		}

		outcome, waitErr := o.waitForApproval(runCtx, run, pendingInfo, approvalExpiresAt, userIntent, nodeMeta, resolved, sink)
		approvalWaitMS = clampNonNegativeMS(o.now().Sub(createdAt).Milliseconds())
		if waitErr != nil {
			o.recordWebCommandUsage(sessionID, args.NodeID, originalCmd, guardRes.Level, store.ToolDecisionDirect, store.ToolStatusCanceled, store.ToolErrorCodeCanceled, nil, 0, approvalWaitMS)
			return "命令审批已取消（会话中止）。", true
		}

		if outcome.approvalExpired {
			expireReason := "审批等待超时，待审批命令已自动取消"
			o.emit(sink, Event{
				Type:      EventApprovalResolved,
				SessionID: sessionID,
				MessageID: assistantMsgID,
				TaskID:    taskID,
				NodeID:    args.NodeID,
				Timestamp: o.now(),
				Action:    ApprovalActionReject,
				Trigger:   store.TriggerRejected,
				Content:   expireReason,
				RiskLevel: finalRisk,
			})
			execRec := &store.CommandExecution{
				ID:              taskID,
				SessionID:       sessionID,
				MessageID:       &assistantMsgID,
				NodeID:          args.NodeID,
				OriginalCommand: originalCmd,
				FinalCommand:    originalCmd,
				RiskLevel:       store.RiskLevel(guardRes.Level),
				TriggerType:     store.TriggerRejected,
				RejectReason:    expireReason,
				Status:          "rejected",
				CreatedAt:       createdAt,
				ReviewSource:    nonEmptyReviewSource(pendingReviewSource),
				ReviewModel:     pendingReviewModel,
				ReviewReason:    pendingBlockReason,
				ReviewLatencyMS: pendingReviewLatencyMS,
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
			o.recordWebCommandUsage(sessionID, args.NodeID, originalCmd, guardRes.Level, store.ToolDecisionExpired, store.ToolStatusBlocked, store.ToolErrorCodeApprovalExpired, nil, 0, approvalWaitMS)
			return "命令审批等待超时已自动取消，未执行。如需继续操作请向用户确认或重新发起。", true
		}

		if outcome.scopeRevoked {
			revokeReason := outcome.revokeReason
			if revokeReason == "" {
				revokeReason = "节点已移出当前会话作用域，待审批命令已自动作废"
			}
			o.emit(sink, Event{
				Type:      EventApprovalResolved,
				SessionID: sessionID,
				MessageID: assistantMsgID,
				TaskID:    taskID,
				NodeID:    args.NodeID,
				Timestamp: o.now(),
				Action:    ApprovalActionReject,
				Trigger:   store.TriggerRejected,
				Content:   revokeReason,
				RiskLevel: finalRisk,
			})
			execRec := &store.CommandExecution{
				ID:              taskID,
				SessionID:       sessionID,
				MessageID:       &assistantMsgID,
				NodeID:          args.NodeID,
				OriginalCommand: originalCmd,
				FinalCommand:    originalCmd,
				RiskLevel:       store.RiskLevel(guardRes.Level),
				TriggerType:     store.TriggerRejected,
				RejectReason:    revokeReason,
				Status:          "rejected",
				CreatedAt:       createdAt,
				ReviewSource:    nonEmptyReviewSource(pendingReviewSource),
				ReviewModel:     pendingReviewModel,
				ReviewReason:    pendingBlockReason,
				ReviewLatencyMS: pendingReviewLatencyMS,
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
			o.recordWebCommandUsage(sessionID, args.NodeID, originalCmd, guardRes.Level, store.ToolDecisionRejected, store.ToolStatusBlocked, store.ToolErrorCodePermissionDenied, nil, 0, approvalWaitMS)
			return fmt.Sprintf("错误: 节点 %q 已从当前会话作用域移出，待审批命令已作废且未执行。", args.NodeID), true
		}

		if outcome.autoReconciled {
			trigger = outcome.autoTrigger
			reviewMeta = outcome.reviewMeta
			if trigger != store.TriggerL1Auto {
				requireAutoModeBarrier = true
				barrierAutoEpoch = outcome.autoModeEpoch
				barrierAutoLevel = outcome.autoModeLevel
				if trigger == store.TriggerAutoModeLLMReview {
					barrierRequireLLMReviewCfg = true
					barrierReviewConfidence = reviewMeta.confidence
				}
			}
			o.emit(sink, Event{
				Type:            EventApprovalResolved,
				SessionID:       sessionID,
				MessageID:       assistantMsgID,
				TaskID:          taskID,
				ToolCallID:      tc.ID,
				NodeID:          args.NodeID,
				Timestamp:       o.now(),
				Action:          ApprovalActionApprove,
				Command:         originalCmd,
				RiskLevel:       finalRisk,
				Trigger:         trigger,
				ReviewSource:    reviewMeta.source,
				ReviewDecision:  reviewMeta.decision,
				ReviewModel:     reviewMeta.model,
				ReviewReason:    reviewMeta.reason,
				ReviewLatencyMS: reviewMeta.latencyMS,
			})
		} else {
			var resolvedTrigger store.TriggerType
			switch outcome.decision.Action {
			case ApprovalActionReject:
				resolvedTrigger = store.TriggerRejected
			case ApprovalActionModify:
				resolvedTrigger = store.TriggerModified
			case ApprovalActionApprove:
				resolvedTrigger = store.TriggerApproved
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
				Trigger:   resolvedTrigger,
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
					ReviewSource:    nonEmptyReviewSource(pendingReviewSource),
					ReviewModel:     pendingReviewModel,
					ReviewReason:    pendingBlockReason,
					ReviewLatencyMS: pendingReviewLatencyMS,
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
				o.recordWebCommandUsage(sessionID, args.NodeID, originalCmd, guardRes.Level, store.ToolDecisionRejected, store.ToolStatusBlocked, store.ToolErrorCodeApprovalRejected, nil, 0, approvalWaitMS)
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
	}

	req := protocol.ExecReqPayload{
		TaskID:         taskID,
		Command:        finalCmd,
		TimeoutSec:     args.TimeoutSec,
		MaxOutputBytes: protocol.DefaultMaxOutputBytes,
	}
	req.TimeoutSec = req.EffectiveTimeoutSec()
	req.MaxOutputBytes = req.EffectiveMaxOutputBytes()

	// Atomically hold per-session scope RLock across live scope check,
	// unconditional ScopeGeneration validation (H-05), leaf-lock autoModeEpoch
	// linearizability gate (H-06), live auto_review config gate (Detail #5),
	// execution persistence, and hub.DispatchCommand.
	// Strict lock order: scopeLocks[sessionID] -> o.mu (NEVER acquire autoModeLocks here).
	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.RLock()

	stillInScope, scopeErr := o.isNodeInSessionScope(runCtx, sessionID, args.NodeID)
	var curSess *store.Session
	scopeGenMismatch := false
	if scopeErr == nil && stillInScope {
		var sErr error
		curSess, sErr = o.store.Sessions().GetByID(runCtx, sessionID)
		if sErr != nil {
			scopeErr = sErr
		} else if curSess == nil || curSess.ScopeGeneration != expectedScopeGen {
			scopeGenMismatch = true
		}
	}
	if scopeErr != nil || !stillInScope || scopeGenMismatch {
		scopeMu.RUnlock()
		revokeReason := "节点已移出当前会话作用域，拒绝下发命令"
		if scopeGenMismatch {
			revokeReason = "会话节点作用域已在审批/审查后发生变更，拒绝下发旧决策命令"
		}
		if trigger == store.TriggerApproved || trigger == store.TriggerModified ||
			trigger == store.TriggerAutoMode || trigger == store.TriggerAutoModeLLMReview {
			execRec := &store.CommandExecution{
				ID:              taskID,
				SessionID:       sessionID,
				MessageID:       &assistantMsgID,
				NodeID:          args.NodeID,
				OriginalCommand: originalCmd,
				FinalCommand:    finalCmd,
				RiskLevel:       store.RiskLevel(finalRisk),
				TriggerType:     store.TriggerRejected,
				RejectReason:    revokeReason,
				Status:          "rejected",
				CreatedAt:       createdAt,
				ReviewSource:    nonEmptyReviewSource(reviewMeta.source),
				ReviewDecision:  reviewMeta.decision,
				ReviewModel:     reviewMeta.model,
				ReviewReason:    reviewMeta.reason,
				ReviewLatencyMS: reviewMeta.latencyMS,
			}
			_ = o.store.CommandExecutions().Create(runCtx, execRec)
			o.emit(sink, Event{
				Type:      EventCommandDone,
				SessionID: sessionID,
				MessageID: assistantMsgID,
				TaskID:    taskID,
				NodeID:    args.NodeID,
				Timestamp: o.now(),
				Command:   finalCmd,
				RiskLevel: finalRisk,
				Trigger:   store.TriggerRejected,
				Status:    "rejected",
				Error:     revokeReason,
			})
		}
		o.recordWebCommandUsage(sessionID, args.NodeID, finalCmd, finalRisk, store.ToolDecisionRejected, store.ToolStatusBlocked, store.ToolErrorCodePermissionDenied, nil, 0, approvalWaitMS)
		return fmt.Sprintf("错误: 节点 %q 已从当前会话作用域移出或作用域已变更，拒绝下发命令。", args.NodeID), true
	}

	// H-06 + Detail #5 atomic auto-mode gate inside dispatch critical section:
	// intercepts DisableAutoMode / downgrade / expiry / config tightening even
	// when invoked synchronously inside an EventApprovalResolved callback.
	if requireAutoModeBarrier {
		nowCheck := o.now()
		dbAutoOK := curSess != nil &&
			curSess.AutoModeUntil != nil &&
			nowCheck.Before(*curSess.AutoModeUntil) &&
			normalizeAutoModeLevelEnum(curSess.AutoModeLevel) == normalizeAutoModeLevelEnum(barrierAutoLevel)

		cfgOK := true
		if barrierRequireLLMReviewCfg {
			curCfg := LoadAutoReviewConfig(runCtx, o.store)
			cfgOK = curCfg.Enabled && barrierReviewConfidence >= curCfg.MinConfidence
		}

		o.mu.Lock()
		mirrorOK := o.isAutoModeMirrorValidLocked(sessionID, barrierAutoEpoch, barrierAutoLevel, nowCheck)
		o.mu.Unlock()

		if !dbAutoOK || !mirrorOK || !cfgOK {
			scopeMu.RUnlock()
			const abortReason = "自动模式在命令派发前已关闭、降档、到期或审查策略已收紧，已中止自动执行"
			execRec := &store.CommandExecution{
				ID:              taskID,
				SessionID:       sessionID,
				MessageID:       &assistantMsgID,
				NodeID:          args.NodeID,
				OriginalCommand: originalCmd,
				FinalCommand:    finalCmd,
				RiskLevel:       store.RiskLevel(finalRisk),
				TriggerType:     store.TriggerRejected,
				RejectReason:    abortReason,
				Status:          "rejected",
				CreatedAt:       createdAt,
				ReviewSource:    nonEmptyReviewSource(reviewMeta.source),
				ReviewDecision:  reviewMeta.decision,
				ReviewModel:     reviewMeta.model,
				ReviewReason:    reviewMeta.reason,
				ReviewLatencyMS: reviewMeta.latencyMS,
			}
			_ = o.store.CommandExecutions().Create(runCtx, execRec)
			o.emit(sink, Event{
				Type:      EventCommandDone,
				SessionID: sessionID,
				MessageID: assistantMsgID,
				TaskID:    taskID,
				NodeID:    args.NodeID,
				Timestamp: o.now(),
				Command:   finalCmd,
				RiskLevel: finalRisk,
				Trigger:   store.TriggerRejected,
				Status:    "rejected",
				Error:     abortReason,
			})
			o.recordWebCommandUsage(sessionID, args.NodeID, finalCmd, finalRisk, store.ToolDecisionRejected, store.ToolStatusBlocked, store.ToolErrorCodePermissionDenied, nil, 0, approvalWaitMS)
			return fmt.Sprintf("错误: %s（命令未下发）。如需继续请重新发起并经人工审批。", abortReason), true
		}
	}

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
		ReviewSource:    nonEmptyReviewSource(reviewMeta.source),
		ReviewDecision:  reviewMeta.decision,
		ReviewModel:     reviewMeta.model,
		ReviewReason:    reviewMeta.reason,
		ReviewLatencyMS: reviewMeta.latencyMS,
	}
	if err := o.store.CommandExecutions().Create(runCtx, execRec); err != nil {
		scopeMu.RUnlock()
		o.recordWebCommandUsage(sessionID, args.NodeID, finalCmd, finalRisk, mapWebTriggerDecision(trigger), store.ToolStatusError, store.ToolErrorCodeToolInternal, nil, 0, approvalWaitMS)
		return fmt.Sprintf("错误: 持久化命令审计记录失败: %v", err), true
	}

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
	scopeMu.RUnlock()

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
		st, ec := classifyWebDispatchError(err)
		o.recordWebCommandUsage(sessionID, args.NodeID, finalCmd, finalRisk, mapWebTriggerDecision(trigger), st, ec, nil, durationMS, approvalWaitMS)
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
		o.recordWebCommandUsage(sessionID, args.NodeID, finalCmd, finalRisk, mapWebTriggerDecision(trigger), store.ToolStatusCanceled, store.ToolErrorCodeCanceled, nil, durationMS, approvalWaitMS)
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
	st, ec := classifyWebTaskResult(res)
	o.recordWebCommandUsage(sessionID, args.NodeID, finalCmd, finalRisk, mapWebTriggerDecision(trigger), st, ec, &exitCode, durationMS, approvalWaitMS)

	isErr := res.Status == protocol.TaskStatusConnectionLost || res.Status == "error"
	return formatToolOutputForLLM(args.NodeID, originalCmd, finalCmd, trigger, res, pair.LLMText), isErr
}

func (o *Orchestrator) recordWebCommandUsage(
	sessionID string,
	nodeID string,
	rawCommand string,
	risk guard.RiskLevel,
	decision string,
	status string,
	errorCode string,
	exitCode *int,
	durationMS int64,
	approvalWaitMS int64,
) {
	if o == nil || o.toolUsage == nil {
		return
	}
	now := o.now().UTC()
	o.toolUsage.Record(store.ToolUsageEvent{
		OccurredAt:     now.UnixMilli(),
		DayUTC:         now.Format("2006-01-02"),
		SessionID:      strings.TrimSpace(sessionID),
		NodeID:         strings.TrimSpace(nodeID),
		Origin:         store.ToolUsageOriginWeb,
		ToolCategory:   store.ToolCategoryExec,
		ToolName:       ExecuteCommandToolName,
		CommandKey:     l3.ExtractCommandKey(rawCommand),
		GuardTier:      mapWebGuardTier(risk),
		Decision:       decision,
		Status:         status,
		ErrorCode:      errorCode,
		ExitCode:       exitCode,
		DurationMS:     clampNonNegativeMS(durationMS),
		ApprovalWaitMS: clampNonNegativeMS(approvalWaitMS),
	})
}

func mapWebGuardTier(level guard.RiskLevel) string {
	switch level {
	case guard.RiskLevelL1:
		return store.ToolGuardTierL1
	case guard.RiskLevelL2:
		return store.ToolGuardTierL2
	case guard.RiskLevelL3:
		return store.ToolGuardTierL3
	default:
		return store.ToolGuardTierNone
	}
}

func mapWebTriggerDecision(trigger store.TriggerType) string {
	switch trigger {
	case store.TriggerL1Auto, store.TriggerAutoMode, store.TriggerAutoModeLLMReview:
		return store.ToolDecisionAutoAllow
	case store.TriggerApproved, store.TriggerModified:
		return store.ToolDecisionApproved
	case store.TriggerRejected:
		return store.ToolDecisionRejected
	default:
		return store.ToolDecisionDirect
	}
}

func classifyWebDispatchError(err error) (status, errorCode string) {
	switch {
	case errors.Is(err, hub.ErrNodeOffline), errors.Is(err, hub.ErrNodeRevoked):
		return store.ToolStatusError, store.ToolErrorCodeAgentOffline
	case errors.Is(err, context.DeadlineExceeded):
		return store.ToolStatusTimeout, store.ToolErrorCodeExecTimeout
	case errors.Is(err, context.Canceled):
		return store.ToolStatusCanceled, store.ToolErrorCodeCanceled
	default:
		return store.ToolStatusError, store.ToolErrorCodeToolInternal
	}
}

func classifyWebTaskResult(res hub.TaskResult) (status, errorCode string) {
	switch res.Status {
	case string(protocol.ExecStatusCompleted):
		if res.ExitCode == 0 {
			return store.ToolStatusOK, ""
		}
		return store.ToolStatusError, store.ToolErrorCodeExitNonZero
	case string(protocol.ExecStatusTimeout):
		return store.ToolStatusTimeout, store.ToolErrorCodeExecTimeout
	case string(protocol.ExecStatusCanceled):
		return store.ToolStatusCanceled, store.ToolErrorCodeCanceled
	case protocol.TaskStatusConnectionLost:
		return store.ToolStatusError, store.ToolErrorCodeAgentOffline
	default:
		return store.ToolStatusError, store.ToolErrorCodeToolInternal
	}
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
	expiresAt time.Time,
	userIntent string,
	nodeMeta AutoReviewNodeMeta,
	primaryLLM resolvedLLM,
	sink func(Event),
) (approvalOutcome, error) {
	entry := &pendingEntry{
		info:       info,
		expiresAt:  expiresAt,
		decisionCh: make(chan approvalOutcome, 1),
		userIntent: userIntent,
		nodeMeta:   nodeMeta,
		primaryLLM: primaryLLM,
		sink:       sink,
	}

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return approvalOutcome{}, ErrAborted
	}
	o.pending[info.TaskID] = entry
	o.mu.Unlock()

	o.emit(sink, buildApprovalRequiredEvent(info, o.now()))

	if titleResolved, hint := run.autoTitleHint(); titleResolved.client != nil {
		o.maybeTriggerAutoTitle(runCtx, info.SessionID, titleResolved, hint, sink)
	}

	stopWarmer := run.acquireApprovalWarmer(func(snap *warmingSnapshot) *approvalWarmer {
		return o.startApprovalWarmer(runCtx, snap, sink)
	})
	defer stopWarmer()

	var timeoutCh <-chan time.Time
	if !expiresAt.IsZero() {
		waitDur := expiresAt.Sub(o.now())
		if waitDur < 0 {
			waitDur = 0
		}
		timer := time.NewTimer(waitDur)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	select {
	case outcome := <-entry.decisionCh:
		return outcome, nil
	case <-timeoutCh:
		o.mu.Lock()
		if cur, ok := o.pending[info.TaskID]; ok && cur == entry {
			delete(o.pending, info.TaskID)
			o.mu.Unlock()
			return approvalOutcome{approvalExpired: true}, nil
		}
		o.mu.Unlock()
		// A concurrent SubmitApproval or scope revocation already removed the entry
		// and delivered (or is about to deliver) an outcome on entry.decisionCh.
		select {
		case outcome := <-entry.decisionCh:
			return outcome, nil
		case <-runCtx.Done():
			return approvalOutcome{}, runCtx.Err()
		}
	case <-runCtx.Done():
		o.mu.Lock()
		if cur, ok := o.pending[info.TaskID]; ok && cur == entry {
			delete(o.pending, info.TaskID)
		}
		o.mu.Unlock()
		return approvalOutcome{}, runCtx.Err()
	}
}

func (o *Orchestrator) getActiveAutoMode(ctx context.Context, sessionID string, sink func(Event)) (bool, store.AutoModeLevel, uint64) {
	autoMu := o.getAutoModeLock(sessionID)
	autoMu.Lock()
	sess, err := o.store.Sessions().GetByID(ctx, sessionID)
	if err != nil || sess.AutoModeUntil == nil {
		o.syncAutoModeMirrorFromDB(sessionID, nil, store.AutoModeLevelSmartReadonly)
		autoMu.Unlock()
		return false, store.AutoModeLevelSmartReadonly, 0
	}

	now := o.now()
	if now.Before(*sess.AutoModeUntil) {
		level := normalizeAutoModeLevelEnum(sess.AutoModeLevel)
		epoch := o.syncAutoModeMirrorFromDB(sessionID, sess.AutoModeUntil, level)
		autoMu.Unlock()
		return true, level, epoch
	}

	// Expired: atomically clear AutoModeUntil & reset level in SQLite under
	// per-session scope write lock so concurrent dispatch barriers linearize
	// cleanly with lazy expiry (strict lock order: autoModeLocks -> scopeLocks -> o.mu).
	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.Lock()
	cleared, clearErr := o.store.Sessions().ClearAutoModeIfExpired(ctx, sessionID, now)
	if clearErr == nil && cleared {
		o.setAutoModeMirror(sessionID, nil, store.AutoModeLevelSmartReadonly)
		o.cancelAutoModeTimer(sessionID)
		if o.autoReviewer != nil {
			o.autoReviewer.ClearSessionCache(sessionID)
		}
	} else {
		o.syncAutoModeMirrorFromDB(sessionID, nil, store.AutoModeLevelSmartReadonly)
	}
	scopeMu.Unlock()
	autoMu.Unlock()

	if clearErr == nil && cleared {
		serverTime := now
		o.emit(sink, Event{
			Type:          EventAutoModeExpired,
			SessionID:     sessionID,
			Timestamp:     now,
			AutoModeLevel: store.AutoModeLevelSmartReadonly,
			ServerTime:    &serverTime,
		})
	}
	return false, store.AutoModeLevelSmartReadonly, 0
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
	autoMu := o.getAutoModeLock(sessionID)
	autoMu.Lock()

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		autoMu.Unlock()
		return
	}
	entry, ok := o.autoTimers[sessionID]
	if !ok || entry.gen != gen {
		o.mu.Unlock()
		autoMu.Unlock()
		return
	}
	// Guard against premature wall-clock triggers when tests use a deterministic clock.
	now := o.now()
	if now.Before(until) {
		o.mu.Unlock()
		autoMu.Unlock()
		return
	}
	delete(o.autoTimers, sessionID)
	o.mu.Unlock()

	ctx, cancel := context.WithTimeout(o.baseCtx, 5*time.Second)
	defer cancel()

	// R2-04: Acquire per-session scope write lock inside autoMu so expiry
	// linearizes cleanly with executeCommandToolCall's scopeMu.RLock dispatch
	// critical section (strict lock order: autoModeLocks -> scopeLocks -> o.mu).
	scopeMu := o.getSessionScopeLock(sessionID)
	scopeMu.Lock()
	cleared, err := o.store.Sessions().ClearAutoModeIfExpired(ctx, sessionID, now)
	if err == nil && cleared {
		o.setAutoModeMirror(sessionID, nil, store.AutoModeLevelSmartReadonly)
		if o.autoReviewer != nil {
			o.autoReviewer.ClearSessionCache(sessionID)
		}
	}
	scopeMu.Unlock()
	autoMu.Unlock()
	if err != nil || !cleared {
		return
	}

	serverTime := now
	o.emit(nil, Event{
		Type:          EventAutoModeExpired,
		SessionID:     sessionID,
		Timestamp:     now,
		AutoModeLevel: store.AutoModeLevelSmartReadonly,
		ServerTime:    &serverTime,
	})
}

// AcquireForkGuard atomically verifies under the orchestrator's short leaf lock
// that sessionID has neither pending command approvals nor an active run, then
// increments the session's fork fence counter and immediately releases the lock
// (never holding o.mu across SQLite transactions or disk I/O). While the fence
// is active, acquireSessionRun deterministically rejects new turns with
// ErrSessionForking.
//
// Pending approvals are always checked before active runs to preserve exact 409
// error-code precedence (Design §9.3). The returned release callback is
// idempotent and safe to invoke via defer.
func (o *Orchestrator) AcquireForkGuard(sessionID string) (func(), error) {
	if o == nil {
		return func() {}, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("acquire fork guard: empty session_id: %w", ErrInvalidConfig)
	}

	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil, ErrAborted
	}
	for _, entry := range o.pending {
		if entry != nil && entry.info.SessionID == sessionID {
			o.mu.Unlock()
			return nil, fmt.Errorf("session %q: %w", sessionID, ErrSessionPendingApproval)
		}
	}
	if _, busy := o.activeRuns[sessionID]; busy {
		o.mu.Unlock()
		return nil, fmt.Errorf("session %q: %w", sessionID, ErrSessionRunning)
	}
	if o.forkingSessions == nil {
		o.forkingSessions = make(map[string]int)
	}
	o.forkingSessions[sessionID]++
	o.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			o.mu.Lock()
			if o.forkingSessions[sessionID] <= 1 {
				delete(o.forkingSessions, sessionID)
			} else {
				o.forkingSessions[sessionID]--
			}
			o.mu.Unlock()
		})
	}, nil
}

func (o *Orchestrator) acquireSessionRun(ctx context.Context, sessionID string) (*activeSessionRun, context.Context, error) {
	runCtx, cancel := context.WithCancel(ctx)
	run := &activeSessionRun{
		sessionID: sessionID,
		cancel:    cancel,
		tasks:     make(map[string]string),
		subagents: make(map[string]*activeSubagentHandle),
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed {
		cancel()
		return nil, nil, ErrAborted
	}
	if o.forkingSessions[sessionID] > 0 {
		cancel()
		return nil, nil, fmt.Errorf("session %q: %w", sessionID, ErrSessionForking)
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
	for _, subCancel := range run.snapshotSubagentCancels() {
		subCancel()
	}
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

func (r resolvedLLM) supportsVision() bool {
	if capClient, ok := r.client.(wire.VisionCapable); ok {
		return capClient.SupportsVision()
	}
	if r.provider != nil {
		return providers.SupportsVisionForProvider(r.provider)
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

// ValidateAIMaxSteps validates the main interactive session step limit (5..200).
func ValidateAIMaxSteps(steps int) error {
	if steps < MinAIMaxSteps || steps > MaxAIMaxSteps {
		return fmt.Errorf("ai_max_steps must be between %d and %d", MinAIMaxSteps, MaxAIMaxSteps)
	}
	return nil
}

// LoadAIMaxStepsConfigured reads the persisted `ai_max_steps` setting from st.
// It returns (value, true) when a setting row exists (with 0 or invalid legacy
// values falling back to DefaultAIMaxSteps=50), or (DefaultAIMaxSteps, false)
// when no `ai_max_steps` setting is persisted.
func LoadAIMaxStepsConfigured(ctx context.Context, st store.Store) (int, bool) {
	if st == nil || st.Settings() == nil {
		return DefaultAIMaxSteps, false
	}
	setting, err := st.Settings().Get(ctx, store.SettingKeyAIMaxSteps)
	if err != nil {
		return DefaultAIMaxSteps, false
	}
	raw := strings.TrimSpace(setting.ValueJSON)
	if raw == "" || raw == "null" {
		return DefaultAIMaxSteps, true
	}
	var parsed int
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return DefaultAIMaxSteps, true
	}
	if parsed == 0 {
		return DefaultAIMaxSteps, true
	}
	if err := ValidateAIMaxSteps(parsed); err != nil {
		return DefaultAIMaxSteps, true
	}
	return parsed, true
}

// LoadAIMaxSteps returns the effective `ai_max_steps` setting, falling back to
// DefaultAIMaxSteps (50) when unset, 0, or malformed.
func LoadAIMaxSteps(ctx context.Context, st store.Store) int {
	val, _ := LoadAIMaxStepsConfigured(ctx, st)
	return val
}

func (o *Orchestrator) resolveMaxSteps(override int, sess *store.Session, ctx context.Context) int {
	effectiveLimit := 0
	if configuredSteps, ok := LoadAIMaxStepsConfigured(ctx, o.store); ok {
		effectiveLimit = configuredSteps
	}
	if effectiveLimit <= 0 && sess != nil && sess.LLMProviderID != nil && *sess.LLMProviderID != "" {
		if p, err := o.store.LLMProviders().GetByID(ctx, *sess.LLMProviderID); err == nil && p.MaxToolSteps > 0 {
			effectiveLimit = p.MaxToolSteps
		}
	}
	if effectiveLimit <= 0 {
		if p, err := o.store.LLMProviders().GetDefault(ctx); err == nil && p.MaxToolSteps > 0 {
			effectiveLimit = p.MaxToolSteps
		}
	}
	if effectiveLimit <= 0 {
		effectiveLimit = o.defaultMaxSteps
	}
	if effectiveLimit <= 0 {
		effectiveLimit = DefaultAIMaxSteps
	}
	if effectiveLimit > MaxAllowedToolSteps {
		effectiveLimit = MaxAllowedToolSteps
	}
	if override > 0 && override < effectiveLimit {
		return override
	}
	return effectiveLimit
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
	skillsIdx, skillsHash, err := LoadEnabledSkillsIndex(ctx, o.store)
	if err != nil {
		return err
	}

	now := o.now()

	// Lazy freeze on first inference (also handles legacy pre-003 sessions seamlessly).
	if strings.TrimSpace(sess.SystemPromptSnapshot) == "" {
		buildOpts := PromptBuildOptions{
			SkillsIndex:       skillsIdx,
			SubagentEnabled:   o.subagentRunner != nil,
			LogInspectEnabled: o.attachments != nil,
		}
		staticPrompt := BuildStaticSystemPromptWithBuildOptions(globalCtx, nodeCtxs, buildOpts)
		meta := BuildPromptSnapshotMetaWithBuildOptions(globalCtx, nodeCtxs, buildOpts)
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

	if meta.SkillsToolEnabled && skillsHash != meta.SkillsIndexHash {
		deltaParts = append(deltaParts, formatSkillsIndexDeltaText(skillsIdx))
		uiLabels = append(uiLabels, "运维技能索引已更新")
		meta.SkillsIndexHash = skillsHash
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
		skillsIdx, _, err := LoadEnabledSkillsIndex(ctx, o.store)
		if err != nil {
			return "", nil, "", nil, nil, err
		}
		sysPrompt = BuildStaticSystemPromptWithBuildOptions(globalCtx, nodeCtxs, PromptBuildOptions{
			SkillsIndex:       skillsIdx,
			SubagentEnabled:   o.subagentRunner != nil,
			LogInspectEnabled: o.attachments != nil,
		})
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

	sessMeta := ParsePromptSnapshotMeta(sess.PromptSnapshotMetaJSON)
	cacheStats := store.ParseSessionCacheStats(sess.CacheStatsJSON)
	rollupCutoffIdx := -1
	if anchorActive && sessMeta.RollupCutoffMessageID != "" {
		for idx, m := range activeHistory {
			if m != nil && m.ID == sessMeta.RollupCutoffMessageID {
				rollupCutoffIdx = idx
				break
			}
		}
	}

	seenFullSkillVersions := make(map[string]struct{})
	seenNonSystem := anchorActive
	for idx, m := range activeHistory {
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

		msg, ok := parseStoredMessageBlocks(m)
		if !ok {
			continue
		}

		if anchorActive && m.Role == store.RoleSystem {
			isPreRollup := false
			if rollupCutoffIdx >= 0 {
				isPreRollup = idx <= rollupCutoffIdx
			} else if cacheStats.LastRollupAt != nil {
				isPreRollup = !m.CreatedAt.After(*cacheStats.LastRollupAt)
			}
			if isPreRollup {
				sanitized, keep := stripStaleSkillsDeltaFromMessage(msg)
				if !keep {
					continue
				}
				msg = sanitized
			}
		}

		if m.Role == store.RoleTool && strings.TrimSpace(m.ToolCallsJSON) != "" {
			var tmeta toolMessageMeta
			if json.Unmarshal([]byte(m.ToolCallsJSON), &tmeta) == nil && tmeta.Name == LoadSkillToolName {
				skillKey := tmeta.SkillSlug + "\x00" + tmeta.SkillContentSHA256
				if !tmeta.AlreadyLoaded && tmeta.SkillSlug != "" && tmeta.SkillContentSHA256 != "" {
					seenFullSkillVersions[skillKey] = struct{}{}
				} else if anchorActive && tmeta.AlreadyLoaded {
					if _, hasFull := seenFullSkillVersions[skillKey]; !hasFull {
						msg = rewriteArchivedAlreadyLoadedSkillMsg(msg, tmeta.SkillSlug)
					}
				}
			}
		}

		msgs = append(msgs, msg)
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
		callCtx := usage.WithAttribution(runCtx, usage.Attribution{
			Purpose:   store.UsagePurposeChat,
			SessionID: sessionID,
			ActorType: store.UsageActorUser,
		})
		resp, err := resolved.client.StreamChat(callCtx, req, func(ev wire.StreamEvent) {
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

// parseStoredMessageBlocks reconstructs a canonical wire.UnifiedMessage from a
// persisted store.Message. Legacy plain-text rows (blocks_json == "") map 100%
// identically to BlockTypeText; multimodal user rows (blocks_json != "") preserve
// the exact ordered [BlockTypeImage..., BlockTypeText?] sequence.
func parseStoredMessageBlocks(m *store.Message) (wire.UnifiedMessage, bool) {
	if m == nil {
		return wire.UnifiedMessage{}, false
	}
	if msg, ok := reconstructUnifiedMessageFromBlocks(m); ok {
		return msg, true
	}
	return reconstructLegacyMessage(m)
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
		blocks := env.Blocks
		// Defensive guard: if a stored user envelope holds only image blocks while
		// m.Content is non-empty, append the text block without mutating order.
		if strings.TrimSpace(m.Content) != "" {
			hasText := false
			for _, blk := range blocks {
				if blk.Type == wire.BlockTypeText && strings.TrimSpace(blk.Text) != "" {
					hasText = true
					break
				}
			}
			if !hasText {
				blocks = append(append([]wire.ContentBlock(nil), blocks...), wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: m.Content,
				})
			}
		}
		return wire.UnifiedMessage{
			Role:   wire.RoleUser,
			Blocks: blocks,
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

// hydrateActiveImages streams base64 payloads directly from AttachmentStore into
// active-window BlockTypeImage blocks (post rollup anchor) when supportsVision is true.
//
// Invariants:
//   - supportsVision == false: skips all DB attachment lookups and disk I/O.
//   - Single-pass streaming base64 into strings.Builder (never holds both raw []byte and base64).
//   - Deduplicates repeated attachment_id reads within a single prompt build.
//   - Bounded by o.hydrationSem (default 4 concurrent hydrations) to avoid OOM spikes.
//   - Missing physical files degrade safely to a text placeholder without crashing the session.
//   - Never logs ImageBase64 or raw image bytes.
func (o *Orchestrator) hydrateActiveImages(
	ctx context.Context,
	sessionID string,
	msgs []wire.UnifiedMessage,
	supportsVision bool,
) error {
	if !supportsVision || len(msgs) == 0 {
		return nil
	}

	var uniqueIDs []string
	seenIDs := make(map[string]struct{})
	for i := range msgs {
		for j := range msgs[i].Blocks {
			blk := &msgs[i].Blocks[j]
			if blk.Type != wire.BlockTypeImage {
				continue
			}
			if blk.ImageBase64 != "" || len(blk.ImageData) > 0 {
				continue
			}
			id := strings.TrimSpace(blk.AttachmentID)
			if id == "" {
				continue
			}
			if _, ok := seenIDs[id]; !ok {
				seenIDs[id] = struct{}{}
				uniqueIDs = append(uniqueIDs, id)
			}
		}
	}
	if len(uniqueIDs) == 0 {
		return nil
	}

	if o.hydrationSem != nil {
		select {
		case o.hydrationSem <- struct{}{}:
			defer func() { <-o.hydrationSem }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	attByID := make(map[string]*store.SessionAttachment, len(uniqueIDs))
	if o.store != nil && o.store.Attachments() != nil {
		records, err := o.store.Attachments().ListByIDs(ctx, sessionID, uniqueIDs)
		if err != nil {
			return fmt.Errorf("hydrate active images load metadata: %w", err)
		}
		for _, rec := range records {
			if rec != nil {
				attByID[rec.ID] = rec
			}
		}
	}

	b64Cache := make(map[string]string, len(uniqueIDs))
	missingCache := make(map[string]bool)

	for i := range msgs {
		for j := range msgs[i].Blocks {
			blk := &msgs[i].Blocks[j]
			if blk.Type != wire.BlockTypeImage {
				continue
			}
			if blk.ImageBase64 != "" {
				blk.ImageData = nil
				continue
			}
			if len(blk.ImageData) > 0 {
				continue
			}

			attID := strings.TrimSpace(blk.AttachmentID)
			if attID == "" {
				msgs[i].Blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: formatMissingImagePlaceholder(*blk),
				}
				continue
			}

			if missingCache[attID] {
				msgs[i].Blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: formatMissingImagePlaceholder(*blk),
				}
				continue
			}
			if cachedB64, ok := b64Cache[attID]; ok {
				blk.ImageBase64 = cachedB64
				blk.ImageData = nil
				continue
			}

			att := attByID[attID]
			if att == nil || o.attachments == nil {
				missingCache[attID] = true
				o.logMissingImageWarning(sessionID, *blk)
				msgs[i].Blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: formatMissingImagePlaceholder(*blk),
				}
				continue
			}

			rc, err := o.attachments.Open(ctx, att.StorageKey)
			if err != nil {
				if errors.Is(err, attachments.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
					missingCache[attID] = true
					o.logMissingImageWarning(sessionID, *blk)
					msgs[i].Blocks[j] = wire.ContentBlock{
						Type: wire.BlockTypeText,
						Text: formatMissingImagePlaceholder(*blk),
					}
					continue
				}
				return fmt.Errorf("hydrate active image %q open: %w", attID, err)
			}

			b64, encErr := streamEncodeBase64(rc, att.SizeBytes)
			_ = rc.Close()
			if encErr != nil {
				if errors.Is(encErr, os.ErrNotExist) || errors.Is(encErr, attachments.ErrNotFound) {
					missingCache[attID] = true
					o.logMissingImageWarning(sessionID, *blk)
					msgs[i].Blocks[j] = wire.ContentBlock{
						Type: wire.BlockTypeText,
						Text: formatMissingImagePlaceholder(*blk),
					}
					continue
				}
				return fmt.Errorf("hydrate active image %q encode: %w", attID, encErr)
			}

			b64Cache[attID] = b64
			blk.ImageBase64 = b64
			blk.ImageData = nil
		}
	}

	return nil
}

func (o *Orchestrator) logMissingImageWarning(sessionID string, blk wire.ContentBlock) {
	if o.logger == nil {
		return
	}
	o.logger.Warn("active image attachment file missing; downgrading to text placeholder",
		slog.String("session_id", sessionID),
		slog.String("attachment_id", blk.AttachmentID),
		slog.String("mime_type", blk.MIMEType),
		slog.Int("width", blk.Width),
		slog.Int("height", blk.Height),
		slog.Int64("size_bytes", blk.SizeBytes),
	)
}

func streamEncodeBase64(r io.Reader, sizeHint int64) (string, error) {
	var sb strings.Builder
	if sizeHint > 0 {
		encodedLen := base64.StdEncoding.EncodedLen(int(sizeHint))
		if encodedLen > 0 {
			sb.Grow(encodedLen)
		}
	}
	enc := base64.NewEncoder(base64.StdEncoding, &sb)
	if _, err := io.Copy(enc, r); err != nil {
		_ = enc.Close()
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return sb.String(), nil
}

func formatMissingImagePlaceholder(blk wire.ContentBlock) string {
	fn := strings.TrimSpace(blk.Filename)
	if fn != "" {
		return fmt.Sprintf("[历史图片文件已丢失 (%s, %dx%d)]", fn, blk.Width, blk.Height)
	}
	return fmt.Sprintf("[历史图片文件已丢失 (%dx%d)]", blk.Width, blk.Height)
}

const (
	logDigestHeadLines    = 40
	logDigestTailLines    = 60
	logLegacyHeadLines    = 60
	logLegacyTailLines    = 80
	logLegacyMaxAnchors   = 5
	logLegacyAnchorRadius = 2
	logLegacyHardMaxBytes = 24 * 1024
)

// hydrateActiveLogAttachments transforms active-window BlockTypeLogAttachment
// blocks into deterministic BlockTypeText payloads wrapped in
// <untrusted_log_attachment> fences, sharing o.hydrationSem with image hydration.
//
// Modes:
//   - Track 1 (size<=32KiB && lines<=400): deterministic full numbered inline (mode="inline_full").
//   - Track 2 (large log && logInspectAllowed): deterministic SummaryJSON digest +
//     head 40 + tail 60 + inspect_log_attachment drill-down hint (mode="digest_tool").
//   - Legacy session compatibility (large log && !logInspectAllowed): deterministic
//     summary + head 60 + TopErrors anchor contexts + tail 80 capped strictly at
//     24 KiB without prompting unavailable tools (mode="inline_excerpt").
//   - Missing files degrade cleanly to deterministic text placeholders.
func (o *Orchestrator) hydrateActiveLogAttachments(
	ctx context.Context,
	sessionID string,
	msgs []wire.UnifiedMessage,
	logInspectAllowed bool,
) error {
	if len(msgs) == 0 {
		return nil
	}

	var uniqueIDs []string
	seenIDs := make(map[string]struct{})
	for i := range msgs {
		for j := range msgs[i].Blocks {
			blk := &msgs[i].Blocks[j]
			if blk.Type != wire.BlockTypeLogAttachment {
				continue
			}
			id := strings.TrimSpace(blk.AttachmentID)
			if id == "" {
				continue
			}
			if _, ok := seenIDs[id]; !ok {
				seenIDs[id] = struct{}{}
				uniqueIDs = append(uniqueIDs, id)
			}
		}
	}
	if len(uniqueIDs) == 0 {
		// Still downgrade any malformed log block lacking attachment_id.
		for i := range msgs {
			for j := range msgs[i].Blocks {
				if msgs[i].Blocks[j].Type == wire.BlockTypeLogAttachment {
					msgs[i].Blocks[j] = wire.ContentBlock{
						Type: wire.BlockTypeText,
						Text: formatMissingLogAttachmentPlaceholder(msgs[i].Blocks[j]),
					}
				}
			}
		}
		return nil
	}

	if o.hydrationSem != nil {
		select {
		case o.hydrationSem <- struct{}{}:
			defer func() { <-o.hydrationSem }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	attByID := make(map[string]*store.SessionAttachment, len(uniqueIDs))
	if o.store != nil && o.store.Attachments() != nil {
		records, err := o.store.Attachments().ListByIDs(ctx, sessionID, uniqueIDs)
		if err != nil {
			return fmt.Errorf("hydrate active log attachments load metadata: %w", err)
		}
		for _, rec := range records {
			if rec != nil {
				attByID[rec.ID] = rec
			}
		}
	}

	hydratedCache := make(map[string]string, len(uniqueIDs))

	for i := range msgs {
		for j := range msgs[i].Blocks {
			blk := msgs[i].Blocks[j]
			if blk.Type != wire.BlockTypeLogAttachment {
				continue
			}
			attID := strings.TrimSpace(blk.AttachmentID)
			if attID == "" {
				msgs[i].Blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: formatMissingLogAttachmentPlaceholder(blk),
				}
				continue
			}
			if cached, ok := hydratedCache[attID]; ok {
				msgs[i].Blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: cached,
				}
				continue
			}

			att := attByID[attID]
			if att == nil || att.Kind != store.AttachmentKindTextLog || o.attachments == nil {
				o.logMissingLogAttachmentWarning(sessionID, blk)
				placeholder := formatMissingLogAttachmentPlaceholder(blk)
				hydratedCache[attID] = placeholder
				msgs[i].Blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: placeholder,
				}
				continue
			}

			rc, err := o.attachments.Open(ctx, att.StorageKey)
			if err != nil {
				if errors.Is(err, attachments.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
					o.logMissingLogAttachmentWarning(sessionID, blk)
					placeholder := formatMissingLogAttachmentPlaceholder(blk)
					hydratedCache[attID] = placeholder
					msgs[i].Blocks[j] = wire.ContentBlock{
						Type: wire.BlockTypeText,
						Text: placeholder,
					}
					continue
				}
				return fmt.Errorf("hydrate active log attachment %q open: %w", attID, err)
			}

			var text string
			var hydrateErr error
			if isInlineFullLog(att.SizeBytes, att.LineCount) {
				text, hydrateErr = hydrateLogInlineFull(ctx, att, rc)
			} else if logInspectAllowed {
				text, hydrateErr = hydrateLogDigestTool(ctx, att, rc)
			} else {
				text, hydrateErr = hydrateLogLegacyExcerpt(ctx, att, rc)
			}
			_ = rc.Close()

			if hydrateErr != nil {
				if errors.Is(hydrateErr, os.ErrNotExist) || errors.Is(hydrateErr, attachments.ErrNotFound) {
					o.logMissingLogAttachmentWarning(sessionID, blk)
					placeholder := formatMissingLogAttachmentPlaceholder(blk)
					hydratedCache[attID] = placeholder
					msgs[i].Blocks[j] = wire.ContentBlock{
						Type: wire.BlockTypeText,
						Text: placeholder,
					}
					continue
				}
				return fmt.Errorf("hydrate active log attachment %q read: %w", attID, hydrateErr)
			}

			hydratedCache[attID] = text
			msgs[i].Blocks[j] = wire.ContentBlock{
				Type: wire.BlockTypeText,
				Text: text,
			}
		}
	}

	return nil
}

func (o *Orchestrator) logMissingLogAttachmentWarning(sessionID string, blk wire.ContentBlock) {
	if o.logger == nil {
		return
	}
	o.logger.Warn("active log attachment file missing; downgrading to text placeholder",
		slog.String("session_id", sessionID),
		slog.String("attachment_id", blk.AttachmentID),
		slog.String("filename", blk.Filename),
		slog.Int64("size_bytes", blk.SizeBytes),
		slog.Int("line_count", blk.LineCount),
	)
}

func formatMissingLogAttachmentPlaceholder(blk wire.ContentBlock) string {
	fn := fallbackText(blk.Filename, "unknown.log")
	id := strings.TrimSpace(blk.AttachmentID)
	if id != "" {
		return fmt.Sprintf("[历史日志文件已丢失 (id=%s, filename=%s, lines=%d)]", id, fn, blk.LineCount)
	}
	return fmt.Sprintf("[历史日志文件已丢失 (filename=%s, lines=%d)]", fn, blk.LineCount)
}

func formatUntrustedLogAttachmentOpenTag(att *store.SessionAttachment, lineAttrKey, lineAttrVal, mode string) string {
	fn := fallbackText(att.OriginalFilename, "unknown.log")
	enc := fallbackText(att.Encoding, "utf-8")
	return fmt.Sprintf(
		`<untrusted_log_attachment id="%s" filename="%s" %s="%s" size_bytes="%d" encoding="%s" redactions="%d" mode="%s">`,
		xmlAttrEscaper.Replace(att.ID),
		xmlAttrEscaper.Replace(fn),
		lineAttrKey,
		xmlAttrEscaper.Replace(lineAttrVal),
		att.SizeBytes,
		xmlAttrEscaper.Replace(enc),
		att.RedactionCount,
		xmlAttrEscaper.Replace(mode),
	)
}

func hydrateLogInlineFull(ctx context.Context, att *store.SessionAttachment, r io.Reader) (string, error) {
	br := bufio.NewReaderSize(r, 32*1024)
	var body strings.Builder
	lineNum := 0
	for {
		if lineNum&127 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawLine, extraBytes, hasLine, err := readStreamLine(br, logInspectMaxScanLineBytes)
		if !hasLine {
			if err != nil && !errors.Is(err, io.EOF) {
				return "", err
			}
			break
		}
		lineNum++
		if lineNum > 1 {
			body.WriteByte('\n')
		}
		disp := truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes)
		fmt.Fprintf(&body, "%d| %s", lineNum, escapeUntrustedLogContent(disp))
	}
	totalLines := lineNum
	if totalLines == 0 && att.LineCount > 0 {
		totalLines = att.LineCount
	}
	lineRange := "0-0"
	if totalLines > 0 {
		lineRange = fmt.Sprintf("1-%d", totalLines)
	} else {
		body.WriteString("(empty log)")
	}
	openTag := formatUntrustedLogAttachmentOpenTag(att, "lines", lineRange, logHydrationModeInlineFull)
	return openTag + "\n" + body.String() + "\n</untrusted_log_attachment>", nil
}

func hydrateLogDigestTool(ctx context.Context, att *store.SessionAttachment, r io.Reader) (string, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	head := make([]numberedDisplayLine, 0, logDigestHeadLines)
	tail := make([]numberedDisplayLine, 0, logDigestTailLines)
	lineNum := 0

	for {
		if lineNum&127 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawLine, extraBytes, hasLine, err := readStreamLine(br, logInspectMaxScanLineBytes)
		if !hasLine {
			if err != nil && !errors.Is(err, io.EOF) {
				return "", err
			}
			break
		}
		lineNum++
		if lineNum <= logDigestHeadLines {
			disp := escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))
			head = append(head, numberedDisplayLine{num: lineNum, display: disp})
			continue
		}
		disp := escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))
		if len(tail) < logDigestTailLines {
			tail = append(tail, numberedDisplayLine{num: lineNum, display: disp})
		} else {
			copy(tail, tail[1:])
			tail[len(tail)-1] = numberedDisplayLine{num: lineNum, display: disp}
		}
	}

	totalLines := att.LineCount
	if lineNum > totalLines {
		totalLines = lineNum
	}

	var b strings.Builder
	b.WriteString(formatLogSummaryBody(att, false))

	if len(head) > 0 {
		fmt.Fprintf(&b, "\n\n[前 %d 行预览]", len(head))
		for _, item := range head {
			fmt.Fprintf(&b, "\n%d| %s", item.num, item.display)
		}
	}

	if len(tail) > 0 {
		lastHead := 0
		if len(head) > 0 {
			lastHead = head[len(head)-1].num
		}
		firstTail := tail[0].num
		if firstTail > lastHead+1 {
			fmt.Fprintf(&b, "\n\n[... 中间省略第 %d-%d 行（共 %d 行）...]",
				lastHead+1, firstTail-1, firstTail-lastHead-1)
		}
		fmt.Fprintf(&b, "\n\n[末 %d 行预览]", len(tail))
		for _, item := range tail {
			fmt.Fprintf(&b, "\n%d| %s", item.num, item.display)
		}
	}

	fmt.Fprintf(&b, "\n\n[检索指引] 完整日志未内联，请调用 inspect_log_attachment(attachment_id=%q, action=\"stats\"|\"search\"|\"slice\", ...) 按需检索错误关键字或精读上下文行区间。", att.ID)

	openTag := formatUntrustedLogAttachmentOpenTag(att, "total_lines", fmt.Sprintf("%d", totalLines), logHydrationModeDigestTool)
	return openTag + "\n" + b.String() + "\n</untrusted_log_attachment>", nil
}

type lineInterval struct {
	start int
	end   int
}

func buildLegacyAnchorIntervals(att *store.SessionAttachment) []lineInterval {
	sum, ok := parseLogSummary(att.SummaryJSON)
	if !ok || len(sum.TopErrors) == 0 {
		return nil
	}
	limit := len(sum.TopErrors)
	if limit > logLegacyMaxAnchors {
		limit = logLegacyMaxAnchors
	}
	raw := make([]lineInterval, 0, limit)
	for i := 0; i < limit; i++ {
		ln := sum.TopErrors[i].FirstLine
		if ln <= 0 {
			continue
		}
		s := ln - logLegacyAnchorRadius
		if s < 1 {
			s = 1
		}
		raw = append(raw, lineInterval{start: s, end: ln + logLegacyAnchorRadius})
	}
	if len(raw) == 0 {
		return nil
	}
	slices.SortFunc(raw, func(a, b lineInterval) int {
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		if a.end < b.end {
			return -1
		}
		if a.end > b.end {
			return 1
		}
		return 0
	})
	merged := make([]lineInterval, 0, len(raw))
	for _, iv := range raw {
		if len(merged) == 0 || iv.start > merged[len(merged)-1].end+1 {
			merged = append(merged, iv)
		} else if iv.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = iv.end
		}
	}
	return merged
}

func hydrateLogLegacyExcerpt(ctx context.Context, att *store.SessionAttachment, r io.Reader) (string, error) {
	anchors := buildLegacyAnchorIntervals(att)
	br := bufio.NewReaderSize(r, 64*1024)

	head := make([]numberedDisplayLine, 0, logLegacyHeadLines)
	anchorLines := make([]numberedDisplayLine, 0, 32)
	tail := make([]numberedDisplayLine, 0, logLegacyTailLines)

	anchorIdx := 0
	lineNum := 0
	for {
		if lineNum&127 == 0 && ctx.Err() != nil {
			return "", ctx.Err()
		}
		rawLine, extraBytes, hasLine, err := readStreamLine(br, logInspectMaxScanLineBytes)
		if !hasLine {
			if err != nil && !errors.Is(err, io.EOF) {
				return "", err
			}
			break
		}
		lineNum++
		for anchorIdx < len(anchors) && anchors[anchorIdx].end < lineNum {
			anchorIdx++
		}
		inAnchor := anchorIdx < len(anchors) && lineNum >= anchors[anchorIdx].start && lineNum <= anchors[anchorIdx].end

		var disp string
		formatted := false
		getDisp := func() string {
			if !formatted {
				disp = escapeUntrustedLogContent(truncateLogDisplayLine(rawLine, extraBytes, LogInspectMaxLineBytes))
				formatted = true
			}
			return disp
		}

		if lineNum <= logLegacyHeadLines {
			head = append(head, numberedDisplayLine{num: lineNum, display: getDisp()})
			continue
		}
		if inAnchor {
			anchorLines = append(anchorLines, numberedDisplayLine{num: lineNum, display: getDisp()})
		}
		d := getDisp()
		if len(tail) < logLegacyTailLines {
			tail = append(tail, numberedDisplayLine{num: lineNum, display: d})
		} else {
			copy(tail, tail[1:])
			tail[len(tail)-1] = numberedDisplayLine{num: lineNum, display: d}
		}
	}

	totalLines := att.LineCount
	if lineNum > totalLines {
		totalLines = lineNum
	}

	// Exclude anchor lines that already fall inside tail to avoid duplicate lines.
	if len(tail) > 0 && len(anchorLines) > 0 {
		tailStart := tail[0].num
		filtered := anchorLines[:0]
		for _, al := range anchorLines {
			if al.num < tailStart {
				filtered = append(filtered, al)
			}
		}
		anchorLines = filtered
	}

	openTag := formatUntrustedLogAttachmentOpenTag(att, "total_lines", fmt.Sprintf("%d", totalLines), logHydrationModeInlineExcerpt)
	const closeTag = "</untrusted_log_attachment>"
	innerBudget := logLegacyHardMaxBytes - len(openTag) - len(closeTag) - 2 // two '\n'
	if innerBudget < 256 {
		innerBudget = 256
	}

	summaryText := formatLogSummaryBody(att, false)
	if maxSummary := innerBudget / 3; len(summaryText) > maxSummary {
		summaryText = truncateUTF8BytesLog(summaryText, maxSummary)
	}

	rem := innerBudget - len(summaryText)
	headShare := rem * 40 / 100
	anchorShare := rem * 25 / 100

	var headBuf strings.Builder
	lastEmitted := 0
	if len(head) > 0 && headShare > 64 {
		hdr := fmt.Sprintf("\n\n[前 %d 行预览]", len(head))
		if len(hdr) < headShare {
			headBuf.WriteString(hdr)
			for _, item := range head {
				lineStr := fmt.Sprintf("\n%d| %s", item.num, item.display)
				if headBuf.Len()+len(lineStr) > headShare {
					break
				}
				headBuf.WriteString(lineStr)
				lastEmitted = item.num
			}
		}
	}
	unusedHead := headShare - headBuf.Len()
	if unusedHead < 0 {
		unusedHead = 0
	}

	anchorBudget := anchorShare + unusedHead
	var anchorBuf strings.Builder
	if len(anchorLines) > 0 && anchorBudget > 64 {
		hdr := "\n\n[关键错误锚点上下文]"
		if len(hdr) < anchorBudget {
			anchorBuf.WriteString(hdr)
			prevAnchorLine := lastEmitted
			for _, item := range anchorLines {
				var sep string
				if prevAnchorLine > 0 && item.num > prevAnchorLine+1 {
					sep = fmt.Sprintf("\n[... 省略第 %d-%d 行 ...]", prevAnchorLine+1, item.num-1)
				}
				lineStr := sep + fmt.Sprintf("\n%d| %s", item.num, item.display)
				if anchorBuf.Len()+len(lineStr) > anchorBudget {
					break
				}
				anchorBuf.WriteString(lineStr)
				prevAnchorLine = item.num
				lastEmitted = item.num
			}
		}
	}

	tailBudget := innerBudget - len(summaryText) - headBuf.Len() - anchorBuf.Len()
	var tailBuf strings.Builder
	if len(tail) > 0 && tailBudget > 64 {
		// Select the suffix of tail that fits cleanly inside tailBudget so the very
		// latest log lines are always preserved.
		hdr := fmt.Sprintf("\n\n[末 %d 行预览]", len(tail))
		// Reserve room for optional gap marker before the first kept tail line.
		const gapReserve = 48
		avail := tailBudget - len(hdr) - gapReserve
		if avail > 0 {
			selected := make([]string, 0, len(tail))
			used := 0
			firstKeptTailNum := 0
			for idx := len(tail) - 1; idx >= 0; idx-- {
				item := tail[idx]
				if item.num <= lastEmitted {
					break
				}
				lineStr := fmt.Sprintf("\n%d| %s", item.num, item.display)
				if used+len(lineStr) > avail {
					break
				}
				selected = append(selected, lineStr)
				used += len(lineStr)
				firstKeptTailNum = item.num
			}
			if len(selected) > 0 {
				if lastEmitted > 0 && firstKeptTailNum > lastEmitted+1 {
					fmt.Fprintf(&tailBuf, "\n\n[... 省略第 %d-%d 行 ...]", lastEmitted+1, firstKeptTailNum-1)
				}
				tailBuf.WriteString(hdr)
				for idx := len(selected) - 1; idx >= 0; idx-- {
					tailBuf.WriteString(selected[idx])
				}
			}
		}
	}

	inner := summaryText + headBuf.String() + anchorBuf.String() + tailBuf.String()
	if len(inner) > innerBudget {
		inner = truncateUTF8BytesLog(inner, innerBudget)
	}
	return openTag + "\n" + inner + "\n" + closeTag, nil
}

func formatDowngradedImagePlaceholder(blk wire.ContentBlock) string {
	mime := strings.TrimSpace(blk.MIMEType)
	if mime == "" {
		mime = "image/*"
	}
	fn := strings.TrimSpace(blk.Filename)
	if fn != "" {
		return fmt.Sprintf("[历史图片已省略：当前模型不支持视觉输入 (%s, %s, %dx%d)]", fn, mime, blk.Width, blk.Height)
	}
	return fmt.Sprintf("[历史图片已省略：当前模型不支持视觉输入 (%s, %dx%d)]", mime, blk.Width, blk.Height)
}

func downgradeImageBlocksOnly(msgs []wire.UnifiedMessage) []wire.UnifiedMessage {
	hasMedia := false
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == wire.BlockTypeImage || b.Type == wire.BlockTypeLogAttachment {
				hasMedia = true
				break
			}
		}
		if hasMedia {
			break
		}
	}
	if !hasMedia {
		return msgs
	}
	out := make([]wire.UnifiedMessage, len(msgs))
	for i, m := range msgs {
		cloned := m
		blocks := make([]wire.ContentBlock, len(m.Blocks))
		for j, b := range m.Blocks {
			switch b.Type {
			case wire.BlockTypeImage:
				blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: formatDowngradedImagePlaceholder(b),
				}
			case wire.BlockTypeLogAttachment:
				blocks[j] = wire.ContentBlock{
					Type: wire.BlockTypeText,
					Text: formatRollupLogAttachmentPlaceholder(b),
				}
			default:
				blocks[j] = b
			}
		}
		cloned.Blocks = blocks
		out[i] = cloned
	}
	return out
}

func (o *Orchestrator) transformMessagesForResolved(msgs []wire.UnifiedMessage, resolved resolvedLLM) []wire.UnifiedMessage {
	return o.transformMessagesForResolvedWithVision(msgs, resolved, resolved.supportsVision())
}

func (o *Orchestrator) transformMessagesForResolvedWithVision(
	msgs []wire.UnifiedMessage,
	resolved resolvedLLM,
	allowVision bool,
) []wire.UnifiedMessage {
	if len(msgs) == 0 {
		return msgs
	}
	if resolved.provider == nil {
		if !allowVision {
			return downgradeImageBlocksOnly(msgs)
		}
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
		SupportsVision:                        allowVision,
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
