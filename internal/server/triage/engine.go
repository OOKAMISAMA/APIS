package triage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	aiusage "github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/skills"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// subagentExecCommandSchemaBytes is a pre-encoded immutable JSON Schema for
// the subagent's L1-locked execute_command tool.
var subagentExecCommandSchemaBytes = json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string","description":"目标节点 ID，必须位于本次排障任务的目标节点列表中"},"command":{"type":"string","description":"要执行的非交互式单行 Linux 只读诊断命令（L1），严禁变更系统状态"},"reason":{"type":"string","description":"执行该只读命令的排查目的（可选）"},"timeout_sec":{"type":"integer","minimum":1,"maximum":60,"description":"单条命令超时时间（秒），默认 30，上限 60"}},"required":["node_id","command"],"additionalProperties":false}`)

// ToolDefinitions returns the exact wire.ToolDefinition list exposed to the
// triage subagent in strict ASCII ascending order. It NEVER exposes
// spawn_readonly_subagent (anti-recursion depth = 1).
func ToolDefinitions(hasEnabledSkills bool) []wire.ToolDefinition {
	defs := make([]wire.ToolDefinition, 0, 2)
	defs = append(defs, wire.ToolDefinition{
		Name:        ExecuteCommandToolName,
		Description: "在指定目标节点上执行一条非交互式 L1 只读 Linux 诊断命令。所有 L2/L3 变更命令都会被硬拦截，不会下发至节点。",
		Parameters:  subagentExecCommandSchemaBytes,
	})
	if hasEnabledSkills {
		defs = append(defs, ai.LoadSkillToolUnified())
	}
	slices.SortFunc(defs, func(a, b wire.ToolDefinition) int {
		return strings.Compare(a.Name, b.Name)
	})
	return defs
}

type idemFlight struct {
	done  chan struct{}
	runID string
	err   error
}

type activeTriageRun struct {
	runID           string
	origin          OriginKind
	parentSessionID string
	serviceTokenID  string
	nodeIDs         []string
	objective       string
	cancel          context.CancelFunc
	doneCh          chan struct{}

	mu            sync.Mutex
	inflightTasks map[string]string // execID (taskID) -> nodeID
	loadedSkills  map[string]struct{}
	finalResult   *RunResult
}

func (r *activeTriageRun) registerTask(taskID, nodeID string) {
	r.mu.Lock()
	if r.inflightTasks == nil {
		r.inflightTasks = make(map[string]string)
	}
	r.inflightTasks[taskID] = nodeID
	r.mu.Unlock()
}

func (r *activeTriageRun) unregisterTask(taskID string) {
	r.mu.Lock()
	delete(r.inflightTasks, taskID)
	r.mu.Unlock()
}

func (r *activeTriageRun) snapshotTasks() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.inflightTasks))
	for k, v := range r.inflightTasks {
		out[k] = v
	}
	return out
}

func (r *activeTriageRun) claimSkill(slug, contentSHA256 string) bool {
	key := slug + "\x00" + contentSHA256
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadedSkills == nil {
		r.loadedSkills = make(map[string]struct{})
	}
	if _, exists := r.loadedSkills[key]; exists {
		return true
	}
	r.loadedSkills[key] = struct{}{}
	return false
}

func (r *activeTriageRun) setFinalResult(res *RunResult) {
	r.mu.Lock()
	r.finalResult = cloneRunResult(res)
	r.mu.Unlock()
}

func (r *activeTriageRun) getFinalResult() *RunResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneRunResult(r.finalResult)
}

type fenceEntry struct {
	fenced   int           // >0 blocks new dispatches for this node/token
	inFlight int           // count of dispatches currently between fence-pass and enqueue-done
	drained  chan struct{} // closed when inFlight drops to 0
}

// Engine executes headless L1-only autonomous triage runs for both Workbench
// subagents and external MCP/REST delegation.
type Engine struct {
	store           store.Store
	dispatcher      CommandDispatcher
	guard           guard.Evaluator
	providerFactory ai.ProviderClientBuilder
	limiter         *ConcurrencyLimiter
	nowFn           func() time.Time
	logger          *slog.Logger

	wrapUpRemainingThreshold time.Duration
	wrapUpTimeout            time.Duration

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu          sync.Mutex
	closed      bool
	activeRuns  map[string]*activeTriageRun
	pendingIdem map[string]*idemFlight
	bgWG        sync.WaitGroup

	fenceMu     sync.Mutex
	nodeFences  map[string]*fenceEntry
	tokenFences map[string]*fenceEntry
}

// NewEngine constructs a headless triage Engine after validating required dependencies.
func NewEngine(cfg Config) (*Engine, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new triage engine: nil store: %w", ErrInvalidConfig)
	}
	if cfg.Dispatcher == nil {
		return nil, fmt.Errorf("new triage engine: nil dispatcher: %w", ErrInvalidConfig)
	}
	if cfg.Guard == nil {
		return nil, fmt.Errorf("new triage engine: nil guard: %w", ErrInvalidConfig)
	}

	limiter := cfg.Limiter
	if limiter == nil {
		limiter = NewConcurrencyLimiter(MaxConcurrentPerSession, MaxConcurrentPerToken, MaxConcurrentGlobal)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	wrapThreshold := cfg.WrapUpRemainingThreshold
	if wrapThreshold <= 0 {
		wrapThreshold = WrapUpRemainingThreshold
	}
	wrapTimeout := cfg.WrapUpTimeout
	if wrapTimeout <= 0 {
		wrapTimeout = WrapUpTimeout
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	return &Engine{
		store:                    cfg.Store,
		dispatcher:               cfg.Dispatcher,
		guard:                    cfg.Guard,
		providerFactory:          cfg.ProviderFactory,
		limiter:                  limiter,
		nowFn:                    nowFn,
		logger:                   logger,
		wrapUpRemainingThreshold: wrapThreshold,
		wrapUpTimeout:            wrapTimeout,
		baseCtx:                  baseCtx,
		baseCancel:               baseCancel,
		activeRuns:               make(map[string]*activeTriageRun),
		pendingIdem:              make(map[string]*idemFlight),
		nodeFences:               make(map[string]*fenceEntry),
		tokenFences:              make(map[string]*fenceEntry),
	}, nil
}

// Limiter returns the engine's ConcurrencyLimiter for observability and tests.
func (e *Engine) Limiter() *ConcurrencyLimiter {
	if e == nil {
		return nil
	}
	return e.limiter
}

// Close stops new runs, cancels all active runs and their in-flight remote
// commands, and waits for all background goroutines to exit cleanly.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	runs := make([]*activeTriageRun, 0, len(e.activeRuns))
	for _, r := range e.activeRuns {
		runs = append(runs, r)
	}
	e.mu.Unlock()

	e.baseCancel()
	for _, r := range runs {
		if r.cancel != nil {
			r.cancel()
		}
		for taskID, nodeID := range r.snapshotTasks() {
			_, _ = e.cancelRemoteTask(context.Background(), nodeID, taskID)
		}
	}
	e.bgWG.Wait()
	return nil
}

// FenceNode blocks all new triage command dispatches targeting nodeID and waits
// for any already-authorized microsecond enqueue on nodeID to finish before
// returning, strictly without holding any mutex across Hub or DB I/O (H-02).
// Callers must invoke the returned unfence function if the subsequent node
// deletion fails and the node should resume accepting triage commands.
func (e *Engine) FenceNode(nodeID string) (unfence func()) {
	nodeID = strings.TrimSpace(nodeID)
	if e == nil || nodeID == "" {
		return func() {}
	}
	return e.acquireFence(e.nodeFences, nodeID)
}

// FenceToken blocks all new triage command dispatches owned by tokenID and
// waits for any already-authorized enqueue on tokenID to finish before
// returning, strictly without holding any mutex across Hub or DB I/O (H-01/H-02).
// Callers must invoke the returned unfence function if token revocation fails.
func (e *Engine) FenceToken(tokenID string) (unfence func()) {
	tokenID = strings.TrimSpace(tokenID)
	if e == nil || tokenID == "" {
		return func() {}
	}
	return e.acquireFence(e.tokenFences, tokenID)
}

func (e *Engine) acquireFence(table map[string]*fenceEntry, key string) func() {
	e.fenceMu.Lock()
	entry := table[key]
	if entry == nil {
		entry = &fenceEntry{}
		table[key] = entry
	}
	entry.fenced++
	for entry.inFlight > 0 {
		if entry.drained == nil {
			entry.drained = make(chan struct{})
		}
		ch := entry.drained
		e.fenceMu.Unlock()
		<-ch
		e.fenceMu.Lock()
	}
	e.fenceMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			e.fenceMu.Lock()
			if cur := table[key]; cur == entry {
				cur.fenced--
				if cur.fenced <= 0 && cur.inFlight <= 0 {
					delete(table, key)
				}
			}
			e.fenceMu.Unlock()
		})
	}
}

func (e *Engine) beginDispatch(nodeID, tokenID string) (func(), error) {
	if e.isClosed() {
		return nil, ErrEngineClosed
	}

	e.fenceMu.Lock()
	if nf := e.nodeFences[nodeID]; nf != nil && nf.fenced > 0 {
		e.fenceMu.Unlock()
		return nil, fmt.Errorf("node %q is fenced: %w: %w", nodeID, ErrNodeFenced, ErrScopeForbidden)
	}
	if tokenID != "" {
		if tf := e.tokenFences[tokenID]; tf != nil && tf.fenced > 0 {
			e.fenceMu.Unlock()
			return nil, fmt.Errorf("service token %q is fenced: %w", tokenID, store.ErrServiceTokenRevoked)
		}
	}

	nf := e.nodeFences[nodeID]
	if nf == nil {
		nf = &fenceEntry{}
		e.nodeFences[nodeID] = nf
	}
	nf.inFlight++

	var tf *fenceEntry
	if tokenID != "" {
		tf = e.tokenFences[tokenID]
		if tf == nil {
			tf = &fenceEntry{}
			e.tokenFences[tokenID] = tf
		}
		tf.inFlight++
	}
	e.fenceMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			e.fenceMu.Lock()
			nf.inFlight--
			if nf.inFlight <= 0 {
				if nf.drained != nil {
					close(nf.drained)
					nf.drained = nil
				}
				if nf.fenced <= 0 && e.nodeFences[nodeID] == nf {
					delete(e.nodeFences, nodeID)
				}
			}
			if tf != nil {
				tf.inFlight--
				if tf.inFlight <= 0 {
					if tf.drained != nil {
						close(tf.drained)
						tf.drained = nil
					}
					if tf.fenced <= 0 && e.tokenFences[tokenID] == tf {
						delete(e.tokenFences, tokenID)
					}
				}
			}
			e.fenceMu.Unlock()
		})
	}, nil
}

func (e *Engine) now() time.Time {
	return e.nowFn().UTC()
}

func (e *Engine) isClosed() bool {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	return closed
}

type normalizedRequest struct {
	origin           OriginKind
	parentSessionID  string
	parentToolCallID string
	serviceTokenID   string
	cronJobID        string
	actorLabel       string
	idempotencyKey   string
	nodeIDs          []string
	nodeIDSet        map[string]struct{}
	skillSlugs       []string
	objective        string
	maxSteps         int
	timeoutSec       int
	scopeChecker     ScopeChecker
	dispatchGate     DispatchGate
	llmOverride      *LLMOverride
	onProgress       ProgressCallback
	onRunStarted     func(string)
}

func validateAndNormalizeRequest(req RunRequest) (*normalizedRequest, error) {
	if !req.Origin.IsValid() {
		return nil, fmt.Errorf("invalid origin_kind %q: %w", req.Origin, ErrInvalidRequest)
	}

	// Validate node_ids: 1..5 unique non-empty IDs.
	if len(req.NodeIDs) < MinNodes || len(req.NodeIDs) > MaxNodes {
		return nil, fmt.Errorf("node_ids length must be between %d and %d: %w", MinNodes, MaxNodes, ErrInvalidRequest)
	}
	nodeIDs := make([]string, 0, len(req.NodeIDs))
	nodeSet := make(map[string]struct{}, len(req.NodeIDs))
	for _, raw := range req.NodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("empty node_id in node_ids: %w", ErrInvalidRequest)
		}
		if _, dup := nodeSet[id]; dup {
			continue
		}
		nodeSet[id] = struct{}{}
		nodeIDs = append(nodeIDs, id)
	}
	if len(nodeIDs) < MinNodes || len(nodeIDs) > MaxNodes {
		return nil, fmt.Errorf("unique node_ids length must be between %d and %d: %w", MinNodes, MaxNodes, ErrInvalidRequest)
	}

	// Validate skill_slugs: 0..3 unique valid slugs.
	if len(req.SkillSlugs) > MaxPreloadedSkills {
		return nil, fmt.Errorf("skill_slugs exceeds maximum %d: %w", MaxPreloadedSkills, ErrInvalidRequest)
	}
	skillSlugs := make([]string, 0, len(req.SkillSlugs))
	seenSlugs := make(map[string]struct{}, len(req.SkillSlugs))
	for _, raw := range req.SkillSlugs {
		slug := strings.TrimSpace(raw)
		if err := skills.ValidateSlug(slug); err != nil {
			return nil, fmt.Errorf("invalid skill slug %q: %w", slug, ErrInvalidRequest)
		}
		if _, dup := seenSlugs[slug]; dup {
			continue
		}
		seenSlugs[slug] = struct{}{}
		skillSlugs = append(skillSlugs, slug)
	}

	// Validate objective: 1..500 runes, no NUL or control characters.
	objective := strings.TrimSpace(req.Objective)
	objRunes := utf8.RuneCountInString(objective)
	if objRunes < MinObjectiveRunes || objRunes > MaxObjectiveRunes {
		return nil, fmt.Errorf("objective length must be %d..%d runes: %w", MinObjectiveRunes, MaxObjectiveRunes, ErrInvalidRequest)
	}
	for _, r := range objective {
		if r == 0 || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return nil, fmt.Errorf("objective contains forbidden control character: %w", ErrInvalidRequest)
		}
	}

	// Validate idempotency_key when provided.
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey != "" {
		if len(idemKey) < IdempotencyKeyMinLen || len(idemKey) > IdempotencyKeyMaxLen {
			return nil, fmt.Errorf("idempotency_key must be %d..%d ASCII characters: %w", IdempotencyKeyMinLen, IdempotencyKeyMaxLen, ErrInvalidRequest)
		}
		for i := 0; i < len(idemKey); i++ {
			if idemKey[i] < 0x21 || idemKey[i] > 0x7e {
				return nil, fmt.Errorf("idempotency_key must contain only printable ASCII characters: %w", ErrInvalidRequest)
			}
		}
	}

	// Validate max_steps and timeout_sec by origin.
	var maxSteps, timeoutSec int
	switch req.Origin {
	case OriginWebSubagent:
		if req.MaxSteps == 0 {
			maxSteps = DefaultWebMaxSteps
		} else if req.MaxSteps < MinWebMaxSteps || req.MaxSteps > MaxWebMaxSteps {
			return nil, fmt.Errorf("max_steps for web_subagent must be %d..%d: %w", MinWebMaxSteps, MaxWebMaxSteps, ErrInvalidRequest)
		} else {
			maxSteps = req.MaxSteps
		}
		if req.TimeoutSec == 0 {
			timeoutSec = DefaultWebTimeoutSec
		} else if req.TimeoutSec < MinTimeoutSec || req.TimeoutSec > MaxTimeoutSec {
			return nil, fmt.Errorf("timeout_sec must be %d..%d: %w", MinTimeoutSec, MaxTimeoutSec, ErrInvalidRequest)
		} else {
			timeoutSec = req.TimeoutSec
		}
	case OriginCronTriage:
		if req.MaxSteps == 0 {
			maxSteps = DefaultCronMaxSteps
		} else if req.MaxSteps < MinCronMaxSteps || req.MaxSteps > MaxCronMaxSteps {
			return nil, fmt.Errorf("max_steps for cron_triage must be %d..%d: %w", MinCronMaxSteps, MaxCronMaxSteps, ErrInvalidRequest)
		} else {
			maxSteps = req.MaxSteps
		}
		if req.TimeoutSec == 0 {
			timeoutSec = DefaultCronTimeoutSec
		} else if req.TimeoutSec < MinTimeoutSec || req.TimeoutSec > MaxTimeoutSec {
			return nil, fmt.Errorf("timeout_sec must be %d..%d: %w", MinTimeoutSec, MaxTimeoutSec, ErrInvalidRequest)
		} else {
			timeoutSec = req.TimeoutSec
		}
	default:
		if req.MaxSteps == 0 {
			maxSteps = DefaultExternalMaxSteps
		} else if req.MaxSteps < MinExternalMaxSteps || req.MaxSteps > MaxExternalMaxSteps {
			return nil, fmt.Errorf("max_steps for external triage must be %d..%d: %w", MinExternalMaxSteps, MaxExternalMaxSteps, ErrInvalidRequest)
		} else {
			maxSteps = req.MaxSteps
		}
		if req.TimeoutSec == 0 {
			timeoutSec = DefaultExternalTimeoutSec
		} else if req.TimeoutSec < MinTimeoutSec || req.TimeoutSec > MaxTimeoutSec {
			return nil, fmt.Errorf("timeout_sec must be %d..%d: %w", MinTimeoutSec, MaxTimeoutSec, ErrInvalidRequest)
		} else {
			timeoutSec = req.TimeoutSec
		}
	}

	return &normalizedRequest{
		origin:           req.Origin,
		parentSessionID:  strings.TrimSpace(req.ParentSessionID),
		parentToolCallID: strings.TrimSpace(req.ParentToolCallID),
		serviceTokenID:   strings.TrimSpace(req.ServiceTokenID),
		cronJobID:        strings.TrimSpace(req.CronJobID),
		actorLabel:       strings.TrimSpace(req.ActorLabel),
		idempotencyKey:   idemKey,
		nodeIDs:          nodeIDs,
		nodeIDSet:        nodeSet,
		skillSlugs:       skillSlugs,
		objective:        objective,
		maxSteps:         maxSteps,
		timeoutSec:       timeoutSec,
		scopeChecker:     req.ScopeChecker,
		dispatchGate:     req.DispatchGate,
		llmOverride:      req.LLM,
		onProgress:       req.OnProgress,
		onRunStarted:     req.OnRunStarted,
	}, nil
}

type resolvedModel struct {
	client      wire.LLMClient
	providerID  string
	modelID     string
	temperature *float64
}

func (e *Engine) resolveModel(ctx context.Context, override *LLMOverride) (*resolvedModel, error) {
	if override != nil && override.Client != nil {
		return &resolvedModel{
			client:      override.Client,
			providerID:  strings.TrimSpace(override.ProviderID),
			modelID:     strings.TrimSpace(override.ModelID),
			temperature: override.Temperature,
		}, nil
	}
	if e.providerFactory == nil {
		return nil, ErrNoDefaultLLMProvider
	}
	provider, err := e.store.LLMProviders().GetDefault(ctx)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNoDefaultLLMProvider
		}
		return nil, fmt.Errorf("load default llm provider: %w", err)
	}
	if provider == nil {
		return nil, ErrNoDefaultLLMProvider
	}
	client, err := e.providerFactory.BuildFromProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("build default llm client: %w", err)
	}
	temp := provider.Temperature
	return &resolvedModel{
		client:      client,
		providerID:  provider.ID,
		modelID:     provider.ModelID,
		temperature: &temp,
	}, nil
}

type preparedRun struct {
	isReplay        bool
	existingRun     *store.TriageRun
	active          *activeTriageRun
	releaseSlot     func()
	parentCancelCtx context.Context
	parentCancel    context.CancelFunc
	model           *resolvedModel
	preloadedSkills []*store.Skill
	remainingSkills []skills.Skill
	hasEnabledSkill bool
	targetNodes     []ai.NodeContextInfo
	globalContext   string
	startedAt       time.Time
}

func canonicalNodeIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func matchesIdempotencyFingerprint(existing *store.TriageRun, norm *normalizedRequest) bool {
	if existing == nil || norm == nil {
		return false
	}
	if strings.TrimSpace(existing.Objective) != norm.objective {
		return false
	}
	existingNodes := canonicalNodeIDs(existing.NodeIDs())
	reqNodes := canonicalNodeIDs(norm.nodeIDs)
	return slices.Equal(existingNodes, reqNodes)
}

func (e *Engine) lookupIdempotentReplay(ctx context.Context, norm *normalizedRequest) (*preparedRun, bool, error) {
	existing, err := e.store.Triage().GetRunByIdempotencyKey(ctx, norm.serviceTokenID, norm.idempotencyKey)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lookup triage idempotency key: %w", err)
	}
	// L-01: Expired terminal records (created_at < now - IdempotencyWindow) fall
	// outside the 10-minute dedup window; let CreateRunWithIdempotencyWindow
	// atomically release the key while preserving the historical audit record.
	if existing.Status != StatusRunning && existing.CreatedAt.UTC().UnixMilli() < e.now().Add(-IdempotencyWindow).UnixMilli() {
		return nil, false, nil
	}
	if !matchesIdempotencyFingerprint(existing, norm) {
		return nil, false, ErrIdempotencyConflict
	}
	e.mu.Lock()
	active := e.activeRuns[existing.ID]
	e.mu.Unlock()
	return &preparedRun{
		isReplay:    true,
		existingRun: existing,
		active:      active,
	}, true, nil
}

func (e *Engine) prepareRun(
	ctx context.Context,
	norm *normalizedRequest,
	parentCtxForCancel context.Context,
) (prep *preparedRun, retErr error) {
	if e.isClosed() {
		return nil, ErrEngineClosed
	}

	// Upfront Scope verification across every requested node before reserving slots.
	if norm.scopeChecker != nil {
		for _, nodeID := range norm.nodeIDs {
			if err := norm.scopeChecker(ctx, nodeID); err != nil {
				return nil, wrapScopeError(nodeID, err)
			}
		}
	}

	// Coalesce concurrent requests sharing the exact same (service_token_id, idempotency_key)
	// so N concurrent identical calls acquire only 1 concurrency slot and create 1 run.
	var (
		idemMapKey string
		leader     *idemFlight
	)
	if norm.serviceTokenID != "" && norm.idempotencyKey != "" {
		idemMapKey = norm.serviceTokenID + "\x00" + norm.idempotencyKey
		for {
			e.mu.Lock()
			if e.closed {
				e.mu.Unlock()
				return nil, ErrEngineClosed
			}
			existingFlight, inProgress := e.pendingIdem[idemMapKey]
			if !inProgress {
				leader = &idemFlight{done: make(chan struct{})}
				e.pendingIdem[idemMapKey] = leader
				e.mu.Unlock()
				break
			}
			e.mu.Unlock()

			select {
			case <-existingFlight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			// Leader finished; check DB for the created record and verify fingerprint.
			if replayPrep, found, err := e.lookupIdempotentReplay(ctx, norm); err != nil {
				return nil, err
			} else if found {
				return replayPrep, nil
			}
			// If leader failed before creating a DB row (e.g. validation/provider error), retry loop.
			if existingFlight.err != nil {
				return nil, existingFlight.err
			}
		}
	}

	var leaderErr error
	var leaderRunID string
	if leader != nil {
		defer func() {
			leader.runID = leaderRunID
			leader.err = leaderErr
			e.mu.Lock()
			if e.pendingIdem[idemMapKey] == leader {
				delete(e.pendingIdem, idemMapKey)
			}
			e.mu.Unlock()
			close(leader.done)
		}()
	}

	// Fast path: check existing idempotency record in SQLite BEFORE acquiring concurrency slot.
	if norm.serviceTokenID != "" && norm.idempotencyKey != "" {
		if replayPrep, found, err := e.lookupIdempotentReplay(ctx, norm); err != nil {
			leaderErr = err
			return nil, err
		} else if found {
			leaderRunID = replayPrep.existingRun.ID
			return replayPrep, nil
		}
	}

	// Validate preloaded Ops Skills (all requested slugs must exist and be enabled=1).
	preloadedSkills, remainingSkills, hasEnabledSkill, err := e.loadSkillsForRun(ctx, norm.skillSlugs)
	if err != nil {
		leaderErr = err
		return nil, err
	}

	// Load target node static baselines & live Hub telemetry.
	targetNodes, err := e.loadTargetNodeContexts(ctx, norm.nodeIDs)
	if err != nil {
		leaderErr = err
		return nil, err
	}
	globalContext, err := ai.LoadGlobalContext(ctx, e.store)
	if err != nil {
		e.logger.Warn("triage load global context failed; continuing with empty global context", "err", err)
		globalContext = ""
	}

	// Non-blocking atomic concurrency slot acquisition (single short lock).
	// Cron triage runs strictly use TryAcquireCron so interactive/DSH triage
	// always retains dedicated emergency headroom (globalUsed < 3 && cronUsed < 1).
	var (
		releaseSlot func()
		slotErr     error
	)
	if norm.origin == OriginCronTriage {
		releaseSlot, slotErr = e.limiter.TryAcquireCron()
	} else {
		releaseSlot, slotErr = e.limiter.TryAcquire(SlotKey{
			SessionID:      norm.parentSessionID,
			ServiceTokenID: norm.serviceTokenID,
		})
	}
	if slotErr != nil {
		leaderErr = slotErr
		return nil, slotErr
	}

	// M-02: Install unified panic-safe cleanup guard IMMEDIATELY after acquiring
	// the concurrency slot so any error or panic during prepareRun (including
	// OnRunStarted) reliably returns the slot, clears activeRuns, closes doneCh,
	// and persists failed status if the DB row was already created.
	handedOff := false
	dbCreated := false
	var (
		runID        string
		active       *activeTriageRun
		parentCancel context.CancelFunc
	)
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("panic recovered in triage prepareRun",
				"triage_id", runID,
				"panic", r,
				"stack", string(debug.Stack()),
			)
			if dbCreated && runID != "" {
				pCtx, pCancel := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
				_, _ = e.store.Triage().FinishRun(pCtx, runID, store.TriageRunFinishParams{
					Status:       StatusFailed,
					ErrorMessage: "internal_panic",
					FinishedAt:   e.now(),
				})
				pCancel()
			}
			leaderErr = fmt.Errorf("triage prepare internal panic: %v", r)
			prep = nil
			retErr = leaderErr
		}
		if !handedOff {
			if parentCancel != nil {
				parentCancel()
			}
			if active != nil {
				e.removeActiveRun(active)
				close(active.doneCh)
			}
			releaseSlot()
		}
	}()

	// Resolve LLM client (unified defer releases slot if no default provider exists).
	model, err := e.resolveModel(ctx, norm.llmOverride)
	if err != nil {
		leaderErr = err
		return nil, err
	}

	runID, err = newTriageRunID()
	if err != nil {
		leaderErr = err
		return nil, fmt.Errorf("generate triage run id: %w", err)
	}

	nodeIDsRaw, err := json.Marshal(norm.nodeIDs)
	if err != nil {
		leaderErr = err
		return nil, fmt.Errorf("marshal node_ids: %w", err)
	}
	skillSlugsRaw, err := json.Marshal(norm.skillSlugs)
	if err != nil {
		leaderErr = err
		return nil, fmt.Errorf("marshal skill_slugs: %w", err)
	}

	// M-01: Pre-register active run (with runCtx/cancel & doneCh) in e.activeRuns
	// BEFORE CreateRun so any concurrent CancelRun / CancelByToken during the
	// DB insert window hits activeRuns, cancels runCtx immediately, and waits on
	// doneCh for deterministic convergence with 0 LLM calls and 0 dispatches.
	var parentCancelCtx context.Context
	parentCancelCtx, parentCancel = context.WithCancel(parentCtxForCancel)
	active = &activeTriageRun{
		runID:           runID,
		origin:          norm.origin,
		parentSessionID: norm.parentSessionID,
		serviceTokenID:  norm.serviceTokenID,
		nodeIDs:         append([]string(nil), norm.nodeIDs...),
		objective:       norm.objective,
		cancel:          parentCancel,
		doneCh:          make(chan struct{}),
		inflightTasks:   make(map[string]string),
		loadedSkills:    make(map[string]struct{}),
	}
	for _, sk := range preloadedSkills {
		if sk != nil {
			active.claimSkill(sk.Slug, sk.ContentSHA256)
		}
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		leaderErr = ErrEngineClosed
		return nil, ErrEngineClosed
	}
	e.activeRuns[runID] = active
	e.mu.Unlock()

	now := e.now()
	var parentSessPtr, serviceTokenPtr *string
	if norm.parentSessionID != "" {
		v := norm.parentSessionID
		parentSessPtr = &v
	}
	if norm.serviceTokenID != "" {
		v := norm.serviceTokenID
		serviceTokenPtr = &v
	}

	runRec := &store.TriageRun{
		ID:                   runID,
		OriginKind:           norm.origin,
		ParentSessionID:      parentSessPtr,
		ParentToolCallID:     norm.parentToolCallID,
		ServiceTokenID:       serviceTokenPtr,
		ActorLabel:           norm.actorLabel,
		IdempotencyKey:       norm.idempotencyKey,
		CronJobID:            norm.cronJobID,
		NodeIDsJSON:          string(nodeIDsRaw),
		SkillSlugsJSON:       string(skillSlugsRaw),
		Objective:            norm.objective,
		Status:               StatusRunning,
		MaxSteps:             norm.maxSteps,
		ProviderID:           model.providerID,
		ModelID:              model.modelID,
		SuggestedActionsJSON: "[]",
		StartedAt:            now,
		CreatedAt:            now,
	}

	if err := e.store.Triage().CreateRunWithIdempotencyWindow(ctx, runRec, IdempotencyWindow, now); err != nil {
		if errors.Is(err, store.ErrIdempotencyKeyExists) && norm.serviceTokenID != "" && norm.idempotencyKey != "" {
			if replayPrep, found, lookupErr := e.lookupIdempotentReplay(ctx, norm); lookupErr != nil {
				leaderErr = lookupErr
				return nil, lookupErr
			} else if found {
				leaderRunID = replayPrep.existingRun.ID
				// handedOff remains false so defer cleans up our pre-registered active & slot.
				return replayPrep, nil
			}
		}
		leaderErr = err
		return nil, fmt.Errorf("create triage run: %w", err)
	}
	dbCreated = true
	leaderRunID = runID

	if norm.onRunStarted != nil {
		norm.onRunStarted(runID)
	}

	handedOff = true
	return &preparedRun{
		isReplay:        false,
		existingRun:     runRec,
		active:          active,
		releaseSlot:     releaseSlot,
		parentCancelCtx: parentCancelCtx,
		parentCancel:    parentCancel,
		model:           model,
		preloadedSkills: preloadedSkills,
		remainingSkills: remainingSkills,
		hasEnabledSkill: hasEnabledSkill,
		targetNodes:     targetNodes,
		globalContext:   globalContext,
		startedAt:       now,
	}, nil
}

// Run executes an autonomous L1 triage run synchronously until completion,
// graceful partial wrap-up, failure, or cancellation. Intended for Workbench
// spawn_readonly_subagent and direct callers.
func (e *Engine) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("triage run: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := validateAndNormalizeRequest(req)
	if err != nil {
		return nil, err
	}

	prep, err := e.prepareRun(ctx, norm, ctx)
	if err != nil {
		return nil, err
	}
	if prep.isReplay {
		return e.waitReplayResult(ctx, prep.existingRun, prep.active)
	}

	return e.executeRun(prep, norm), nil
}

// Delegate starts an autonomous L1 triage run asynchronously in the background
// (bounded by the engine lifecycle, not the caller's HTTP request context) and
// waits up to waitMS milliseconds for fast completion before returning the
// latest persisted TriageRun snapshot. Intended for MCP/External REST delegation.
func (e *Engine) Delegate(ctx context.Context, req RunRequest, waitMS int) (*store.TriageRun, error) {
	if ctx == nil {
		return nil, fmt.Errorf("triage delegate: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := validateAndNormalizeRequest(req)
	if err != nil {
		return nil, err
	}
	if waitMS < 0 {
		waitMS = 0
	}
	if waitMS > MaxExternalWaitMS {
		waitMS = MaxExternalWaitMS
	}

	// Background runs inherit e.baseCtx so HTTP disconnect does not kill async delegation.
	prep, err := e.prepareRun(ctx, norm, e.baseCtx)
	if err != nil {
		return nil, err
	}

	if prep.isReplay {
		return e.waitRunSnapshot(ctx, prep.existingRun, prep.active, waitMS)
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		pCtx, pCancel := context.WithTimeout(context.Background(), persistResultTimeout)
		_, _ = e.store.Triage().FinishRun(pCtx, prep.active.runID, store.TriageRunFinishParams{
			Status:       StatusCanceled,
			ErrorMessage: "engine closed",
			FinishedAt:   e.now(),
		})
		pCancel()
		prep.parentCancel()
		e.removeActiveRun(prep.active)
		prep.releaseSlot()
		close(prep.active.doneCh)
		return nil, ErrEngineClosed
	}
	e.bgWG.Add(1)
	e.mu.Unlock()

	go func() {
		defer e.bgWG.Done()
		_ = e.executeRun(prep, norm)
	}()

	return e.waitRunSnapshot(ctx, prep.existingRun, prep.active, waitMS)
}

func (e *Engine) waitReplayResult(ctx context.Context, existing *store.TriageRun, active *activeTriageRun) (*RunResult, error) {
	if active != nil {
		select {
		case <-active.doneCh:
			if res := active.getFinalResult(); res != nil {
				return res, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	latest, err := e.store.Triage().GetRunByID(ctx, existing.ID)
	if err != nil {
		return nil, fmt.Errorf("reload replayed triage run %q: %w", existing.ID, err)
	}
	return e.runRecordToResult(ctx, latest), nil
}

func (e *Engine) waitRunSnapshot(
	ctx context.Context,
	fallback *store.TriageRun,
	active *activeTriageRun,
	waitMS int,
) (*store.TriageRun, error) {
	if active != nil && waitMS > 0 {
		timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-active.doneCh:
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	latest, err := e.store.Triage().GetRunByID(ctx, fallback.ID)
	if err != nil {
		return fallback, nil
	}
	return latest, nil
}

// CancelRun cancels a running triage run, immediately cascading Hub CancelCommand
// to all in-flight remote PGIDs without holding any mutex across I/O, and
// ensures the database row transitions atomically to canceled (or returns
// idempotently if already terminal).
func (e *Engine) CancelRun(ctx context.Context, triageID string) (*store.TriageRun, error) {
	run, _, _, _, cancelErr, err := e.cancelRunInternal(ctx, triageID)
	if cancelErr != nil {
		e.logger.Warn("cancel triage run encountered remote cancel delivery errors",
			"triage_id", strings.TrimSpace(triageID),
			"err", cancelErr,
		)
	}
	return run, err
}

func (e *Engine) cancelRunInternal(ctx context.Context, triageID string) (run *store.TriageRun, delivered int, failed int, warnings []string, cancelErr error, err error) {
	triageID = strings.TrimSpace(triageID)
	if triageID == "" {
		return nil, 0, 0, nil, nil, fmt.Errorf("cancel triage run: empty id: %w", ErrInvalidRequest)
	}

	e.mu.Lock()
	active := e.activeRuns[triageID]
	e.mu.Unlock()

	if active != nil {
		tasks := active.snapshotTasks()
		if active.cancel != nil {
			active.cancel()
		}
		var errs []error
		for taskID, nodeID := range tasks {
			ok, cErr := e.cancelRemoteTask(ctx, nodeID, taskID)
			if ok {
				delivered++
			} else if cErr != nil {
				failed++
				msg := fmt.Sprintf("triage %s node %s task %s: %v", triageID, nodeID, taskID, cErr)
				warnings = append(warnings, msg)
				errs = append(errs, fmt.Errorf("node %s task %s: %w", nodeID, taskID, cErr))
			}
		}
		cancelErr = errors.Join(errs...)
		// Wait briefly for the run loop (or pre-registered prepareRun) to complete its terminal DB commit.
		waitTimer := time.NewTimer(2 * time.Second)
		select {
		case <-active.doneCh:
			waitTimer.Stop()
		case <-waitTimer.C:
		case <-ctx.Done():
			waitTimer.Stop()
		}
	}

	// Ensure DB state is terminal (CAS running -> canceled) if not already updated.
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
	defer cancel()

	updated, finishErr := e.store.Triage().FinishRun(persistCtx, triageID, store.TriageRunFinishParams{
		Status:       StatusCanceled,
		ErrorMessage: "canceled",
		FinishedAt:   e.now(),
	})
	if finishErr == nil {
		return updated, delivered, failed, warnings, cancelErr, nil
	}
	if errors.Is(finishErr, store.ErrNotFound) {
		return nil, delivered, failed, warnings, cancelErr, ErrTriageNotFound
	}
	if errors.Is(finishErr, store.ErrConflict) {
		// Already terminal; return idempotently.
		cur, getErr := e.store.Triage().GetRunByID(persistCtx, triageID)
		if getErr != nil {
			if errors.Is(getErr, store.ErrNotFound) {
				return nil, delivered, failed, warnings, cancelErr, ErrTriageNotFound
			}
			return nil, delivered, failed, warnings, cancelErr, fmt.Errorf("reload canceled triage run %q: %w", triageID, getErr)
		}
		return cur, delivered, failed, warnings, cancelErr, nil
	}
	return nil, delivered, failed, warnings, cancelErr, fmt.Errorf("cancel triage run %q: %w", triageID, finishErr)
}

// CancelByToken cancels all active triage runs owned by serviceTokenID without
// holding locks across I/O. Logs delivered vs failed remote cancel counts and
// returns the number of active runs signaled.
func (e *Engine) CancelByToken(ctx context.Context, serviceTokenID string) int {
	return e.CancelByTokenDetailed(ctx, serviceTokenID).SignaledRuns
}

// CancelByTokenDetailed cancels all active triage runs owned by serviceTokenID
// without holding locks across I/O and returns detailed delivery metrics (H-02).
func (e *Engine) CancelByTokenDetailed(ctx context.Context, serviceTokenID string) TokenCancelReport {
	serviceTokenID = strings.TrimSpace(serviceTokenID)
	if serviceTokenID == "" {
		return TokenCancelReport{}
	}

	e.mu.Lock()
	matchedIDs := make([]string, 0)
	for id, r := range e.activeRuns {
		if r.serviceTokenID == serviceTokenID {
			matchedIDs = append(matchedIDs, id)
		}
	}
	e.mu.Unlock()

	report := TokenCancelReport{
		SignaledRuns: len(matchedIDs),
	}
	var cancelErrs []error
	for _, id := range matchedIDs {
		_, deliv, failed, warns, cErr, err := e.cancelRunInternal(ctx, id)
		report.DeliveredCancels += deliv
		report.FailedCancels += failed
		report.Warnings = append(report.Warnings, warns...)
		if cErr != nil {
			cancelErrs = append(cancelErrs, fmt.Errorf("triage %s remote cancel: %w", id, cErr))
		}
		if err != nil && !errors.Is(err, ErrTriageNotFound) {
			report.Warnings = append(report.Warnings, fmt.Sprintf("triage %s cancel: %v", id, err))
			cancelErrs = append(cancelErrs, fmt.Errorf("triage %s cancel: %w", id, err))
		}
	}
	report.Err = errors.Join(cancelErrs...)
	if report.Err != nil {
		e.logger.Warn("cancel triage runs by token completed with errors",
			"service_token_id", serviceTokenID,
			"runs_signaled", report.SignaledRuns,
			"commands_delivered", report.DeliveredCancels,
			"commands_failed", report.FailedCancels,
			"err", report.Err,
		)
	}
	return report
}

// CancelByNode immediately sends synchronous Hub CancelCommand for all in-flight
// triage commands executing on nodeID (e.g. when a node is deleted or revoked)
// without holding any mutex across Hub I/O. Returns the count of commands whose
// EXEC_CANCEL was genuinely written (err == nil) and any joined delivery errors (H-02).
func (e *Engine) CancelByNode(ctx context.Context, nodeID string) (int, error) {
	report := e.CancelByNodeDetailed(ctx, nodeID)
	return report.Delivered, report.Err
}

// CancelByNodeDetailed sends synchronous EXEC_CANCEL for all in-flight triage
// commands on nodeID and classifies offline skips vs real delivery failures (H-02).
func (e *Engine) CancelByNodeDetailed(ctx context.Context, nodeID string) NodeCancelReport {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return NodeCancelReport{}
	}

	type taskTarget struct {
		taskID string
		nodeID string
	}
	e.mu.Lock()
	runs := make([]*activeTriageRun, 0, len(e.activeRuns))
	for _, r := range e.activeRuns {
		runs = append(runs, r)
	}
	e.mu.Unlock()

	var targets []taskTarget
	for _, r := range runs {
		for taskID, nID := range r.snapshotTasks() {
			if nID == nodeID {
				targets = append(targets, taskTarget{taskID: taskID, nodeID: nID})
			}
		}
	}

	report := NodeCancelReport{
		Attempted: len(targets),
	}
	var allErrs []error
	var undeliveredErrs []error
	for _, t := range targets {
		ok, err := e.cancelRemoteTask(ctx, t.nodeID, t.taskID)
		if ok {
			report.Delivered++
			continue
		}
		if err != nil {
			wrapped := fmt.Errorf("node %s task %s: %w", t.nodeID, t.taskID, err)
			allErrs = append(allErrs, wrapped)
			if errors.Is(err, hub.ErrNodeOffline) {
				report.OfflineSkipped++
			} else {
				report.Undelivered++
				report.Warnings = append(report.Warnings, wrapped.Error())
				undeliveredErrs = append(undeliveredErrs, wrapped)
			}
		}
	}
	report.Err = errors.Join(allErrs...)
	report.UndeliveredErr = errors.Join(undeliveredErrs...)
	if report.Err != nil {
		e.logger.Warn("cancel triage commands by node encountered delivery failures",
			"node_id", nodeID,
			"attempted", report.Attempted,
			"delivered", report.Delivered,
			"offline_skipped", report.OfflineSkipped,
			"undelivered", report.Undelivered,
			"err", report.Err,
		)
	}
	return report
}

// CancelBySessionNode immediately sends Hub CancelCommand for all in-flight
// triage commands belonging to parent sessionID targeting nodeID without
// holding any mutex across Hub I/O (H-01). Returns the count of actually
// delivered cancels and any joined delivery errors.
func (e *Engine) CancelBySessionNode(ctx context.Context, sessionID, nodeID string) (int, error) {
	sessionID = strings.TrimSpace(sessionID)
	nodeID = strings.TrimSpace(nodeID)
	if sessionID == "" || nodeID == "" {
		return 0, nil
	}

	type taskTarget struct {
		taskID string
		nodeID string
	}
	e.mu.Lock()
	runs := make([]*activeTriageRun, 0, len(e.activeRuns))
	for _, r := range e.activeRuns {
		if r.parentSessionID == sessionID {
			runs = append(runs, r)
		}
	}
	e.mu.Unlock()

	var targets []taskTarget
	for _, r := range runs {
		for taskID, nID := range r.snapshotTasks() {
			if nID == nodeID {
				targets = append(targets, taskTarget{taskID: taskID, nodeID: nID})
			}
		}
	}

	delivered := 0
	var errs []error
	for _, t := range targets {
		ok, err := e.cancelRemoteTask(ctx, t.nodeID, t.taskID)
		if ok {
			delivered++
		} else if err != nil {
			errs = append(errs, fmt.Errorf("session %s node %s task %s: %w", sessionID, t.nodeID, t.taskID, err))
		}
	}
	joinedErr := errors.Join(errs...)
	if joinedErr != nil {
		e.logger.Warn("cancel triage commands by session+node encountered delivery failures",
			"session_id", sessionID,
			"node_id", nodeID,
			"attempted", len(targets),
			"delivered", delivered,
			"failed", len(errs),
			"err", joinedErr,
		)
	}
	return delivered, joinedErr
}

func (e *Engine) removeActiveRun(active *activeTriageRun) {
	if active == nil {
		return
	}
	e.mu.Lock()
	if e.activeRuns[active.runID] == active {
		delete(e.activeRuns, active.runID)
	}
	e.mu.Unlock()
}

func filterSuggestedActionsByAllowedNodes(actions []SuggestedAction, allowedNodeIDs []string) []SuggestedAction {
	if len(actions) == 0 {
		return []SuggestedAction{}
	}
	allowed := make(map[string]struct{}, len(allowedNodeIDs))
	for _, raw := range allowedNodeIDs {
		if id := strings.TrimSpace(raw); id != "" {
			allowed[id] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return []SuggestedAction{}
	}
	filtered := make([]SuggestedAction, 0, len(actions))
	for _, act := range actions {
		id := strings.TrimSpace(act.NodeID)
		if id == "" {
			continue
		}
		if _, ok := allowed[id]; !ok {
			continue
		}
		act.NodeID = id
		filtered = append(filtered, act)
	}
	return filtered
}

func (e *Engine) executeRun(prep *preparedRun, norm *normalizedRequest) (finalRes *RunResult) {
	active := prep.active
	parentCancelCtx := prep.parentCancelCtx
	timeoutDur := time.Duration(norm.timeoutSec) * time.Second
	deadline := prep.startedAt.Add(timeoutDur)
	runCtx, runCancel := context.WithTimeout(parentCancelCtx, timeoutDur)

	var (
		stateMu          sync.Mutex
		stepsUsed        int
		execCount        int
		completedL1Count int
		evidenceExecIDs  []string
		usage            TokenUsage
		latestNodeID     string
		latestCommand    string
		scopeRevokedNode = make(map[string]bool)
		fatalTokenErr    error
	)

	recordExec := func(execID, nodeID, cmd string, completedL1 bool) int {
		stateMu.Lock()
		execCount++
		if completedL1 {
			completedL1Count++
		}
		if execID != "" {
			evidenceExecIDs = append(evidenceExecIDs, execID)
		}
		latestNodeID = nodeID
		latestCommand = cmd
		cnt := execCount
		stateMu.Unlock()
		return cnt
	}

	getExecCount := func() int {
		stateMu.Lock()
		defer stateMu.Unlock()
		return execCount
	}

	snapshotEvidence := func() []string {
		stateMu.Lock()
		defer stateMu.Unlock()
		out := make([]string, len(evidenceExecIDs))
		copy(out, evidenceExecIDs)
		return out
	}

	emitProgress := func(status RunStatus, summaryPreview string) {
		if norm.onProgress == nil {
			return
		}
		stateMu.Lock()
		ev := ProgressEvent{
			SessionID:      norm.parentSessionID,
			ToolCallID:     norm.parentToolCallID,
			TriageID:       active.runID,
			Status:         status,
			StepsUsed:      stepsUsed,
			MaxSteps:       norm.maxSteps,
			ExecCount:      execCount,
			LatestNodeID:   latestNodeID,
			LatestCommand:  latestCommand,
			DurationMS:     clampNonNegativeMS(e.now().Sub(prep.startedAt).Milliseconds()),
			SummaryPreview: summaryPreview,
		}
		stateMu.Unlock()
		func() {
			defer func() {
				if r := recover(); r != nil {
					e.logger.Error("triage progress callback panicked", "triage_id", active.runID, "panic", r)
				}
			}()
			norm.onProgress(ev)
		}()
	}

	finalize := func(status RunStatus, summary string, actions []SuggestedAction, severity Severity, errMsg string) *RunResult {
		summary, _ = ai.TruncateUTF8(strings.TrimSpace(summary), MaxSummaryBytes)
		// L-04: Filter out suggested_actions targeting node_ids outside this run's allowed node_ids.
		actions = filterSuggestedActionsByAllowedNodes(sanitizeSuggestedActions(actions), norm.nodeIDs)
		actionsRaw, err := json.Marshal(actions)
		if err != nil {
			actionsRaw = []byte("[]")
		}
		errMsg = sanitizeErrorMessage(errMsg)

		finishedAt := e.now()
		durationMS := clampNonNegativeMS(finishedAt.Sub(prep.startedAt).Milliseconds())

		stateMu.Lock()
		curSteps := stepsUsed
		curUsage := usage
		curExecCount := execCount
		curCompletedL1Count := completedL1Count
		curEvidence := make([]string, len(evidenceExecIDs))
		copy(curEvidence, evidenceExecIDs)
		stateMu.Unlock()

		// Enforce Fail-Safe severity invariant for completed/partial cron_triage runs:
		// 1) missing or invalid severity conservatively degrades to warning (never healthy).
		// 2) M-07: completed+healthy with 0 successful L1 evidence executions degrades to warning.
		if norm.origin == OriginCronTriage {
			if status == StatusCompleted || status == StatusPartial {
				if !severity.IsNonEmptyValid() {
					severity = SeverityWarning
				}
				if status == StatusCompleted && severity == SeverityHealthy && curCompletedL1Count == 0 {
					severity = SeverityWarning
				}
			} else {
				severity = SeverityNone
			}
		} else {
			severity = SeverityNone
		}

		// Terminal persistence ALWAYS uses a detached context with a 5s timeout so
		// canceled/timed-out runs never leave orphaned 'running' records in SQLite.
		persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(parentCancelCtx), persistResultTimeout)
		persisted, finishErr := e.store.Triage().FinishRun(persistCtx, active.runID, store.TriageRunFinishParams{
			Status:               status,
			Severity:             severity,
			StepsUsed:            curSteps,
			PromptTokens:         curUsage.PromptTokens,
			CompletionTokens:     curUsage.CompletionTokens,
			CachedTokens:         curUsage.CachedTokens,
			ProviderID:           prep.model.providerID,
			ModelID:              prep.model.modelID,
			SummaryMarkdown:      summary,
			SuggestedActionsJSON: string(actionsRaw),
			ErrorMessage:         errMsg,
			DurationMS:           durationMS,
			FinishedAt:           finishedAt,
		})
		persistCancel()

		res := &RunResult{
			TriageID:         active.runID,
			Status:           status,
			Severity:         severity,
			StepsUsed:        curSteps,
			MaxSteps:         norm.maxSteps,
			ExecCount:        curExecCount,
			EvidenceExecIDs:  curEvidence,
			SummaryMarkdown:  summary,
			SuggestedActions: actions,
			Usage:            curUsage,
			ProviderID:       prep.model.providerID,
			ModelID:          prep.model.modelID,
			DurationMS:       durationMS,
			ErrorMessage:     errMsg,
		}
		if finishErr != nil {
			if errors.Is(finishErr, store.ErrConflict) {
				// Already finalized concurrently (e.g. CancelRun beat us to CAS).
				reloadCtx, reloadCancel := context.WithTimeout(context.WithoutCancel(parentCancelCtx), persistResultTimeout)
				if cur, getErr := e.store.Triage().GetRunByID(reloadCtx, active.runID); getErr == nil {
					res.Status = cur.Status
					res.Severity = cur.Severity
					if cur.ErrorMessage != "" {
						res.ErrorMessage = cur.ErrorMessage
					}
					if cur.SummaryMarkdown != "" {
						res.SummaryMarkdown = cur.SummaryMarkdown
					}
				}
				reloadCancel()
			} else {
				e.logger.Error("failed to persist terminal triage run status", "triage_id", active.runID, "status", status, "err", finishErr)
			}
		} else if persisted != nil {
			res.Status = persisted.Status
			res.Severity = persisted.Severity
			res.DurationMS = persisted.DurationMS
		}

		preview, _ := ai.TruncateUTF8(res.SummaryMarkdown, maxSummaryPreviewBytes)
		emitProgress(res.Status, preview)
		return res
	}

	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("panic recovered in triage execution loop",
				"triage_id", active.runID,
				"panic", r,
				"stack", string(debug.Stack()),
			)
			for taskID, nodeID := range active.snapshotTasks() {
				_, _ = e.cancelRemoteTask(context.Background(), nodeID, taskID)
			}
			finalRes = finalize(StatusFailed, "", nil, SeverityNone, fmt.Sprintf("internal panic recovered: %v", r))
		}
		if finalRes == nil {
			finalRes = finalize(StatusFailed, "", nil, SeverityNone, "triage run terminated without result")
		}
		active.setFinalResult(finalRes)
		runCancel()
		prep.parentCancel()
		e.removeActiveRun(active)
		prep.releaseSlot()
		close(active.doneCh)
	}()

	// M-01: Immediate pre-loop cancellation check before emitting running progress
	// or invoking the LLM, guaranteeing 0 LLM calls and 0 dispatches if CancelRun
	// arrived during the prepareRun/CreateRun window.
	if parentCancelCtx.Err() != nil || runCtx.Err() != nil {
		return finalize(StatusCanceled, "", nil, SeverityNone, "canceled")
	}

	// Watch parentCancelCtx so external cancellation kills all in-flight remote PGIDs promptly.
	cancelWatchStop := make(chan struct{})
	cancelWatchDone := make(chan struct{})
	go func() {
		defer close(cancelWatchDone)
		select {
		case <-parentCancelCtx.Done():
			for taskID, nodeID := range active.snapshotTasks() {
				_, _ = e.cancelRemoteTask(context.Background(), nodeID, taskID)
			}
		case <-cancelWatchStop:
		}
	}()
	defer func() {
		close(cancelWatchStop)
		<-cancelWatchDone
	}()

	systemPrompt := BuildSubagentSystemPromptForOrigin(
		norm.origin,
		prep.globalContext,
		prep.targetNodes,
		prep.preloadedSkills,
		prep.remainingSkills,
	)
	toolDefs := ToolDefinitions(prep.hasEnabledSkill)

	messages := []wire.UnifiedMessage{
		{
			Role: wire.RoleUser,
			Blocks: []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: norm.objective},
			},
		},
	}

	emitProgress(StatusRunning, "")

	usageAttr := triageUsageAttribution(norm, active.runID)

	runWrapUp := func(reason string) *RunResult {
		// Independent 15s wrap-up timeout derived ONLY from parentCancelCtx (never the expiring runCtx).
		wrapCtx, wrapCancel := context.WithTimeout(parentCancelCtx, e.wrapUpTimeout)
		defer wrapCancel()

		wrapMsgs := append(append([]wire.UnifiedMessage(nil), messages...), wire.UnifiedMessage{
			Role: wire.RoleUser,
			Blocks: []wire.ContentBlock{
				{Type: wire.BlockTypeText, Text: BuildWrapUpPromptForOrigin(norm.origin, reason)},
			},
		})
		resp, err := prep.model.client.StreamChat(aiusage.WithAttribution(wrapCtx, usageAttr), wire.ChatRequest{
			Model:        prep.model.modelID,
			SystemPrompt: systemPrompt,
			Messages:     wrapMsgs,
			Tools:        nil,
			ToolChoice:   "none",
			Temperature:  prep.model.temperature,
		}, nil)
		if err != nil {
			if parentCancelCtx.Err() != nil {
				return finalize(StatusCanceled, "", nil, SeverityNone, "canceled during graceful wrap-up")
			}
			fallback := fmt.Sprintf("达到排障预算上限（%s），收尾摘要调用失败，已保留 %d 条只读取证记录供人工查看。", reason, getExecCount())
			return finalize(StatusPartial, fallback, nil, SeverityNone, sanitizeErrorMessage(err.Error()))
		}
		if resp != nil && resp.Usage != nil {
			stateMu.Lock()
			usage.PromptTokens += resp.Usage.TotalInputTokens()
			usage.CompletionTokens += resp.Usage.OutputTokens
			usage.CachedTokens += resp.Usage.CacheReadTokens
			stateMu.Unlock()
		}
		summary, actions, sev := ExtractStructuredReportWithSeverity(extractAssistantText(resp), norm.origin)
		if summary == "" {
			summary = fmt.Sprintf("达到排障预算上限（%s），已完成阶段性只读取证。", reason)
		}
		return finalize(StatusPartial, summary, actions, sev, "")
	}

	for {
		if parentCancelCtx.Err() != nil {
			stateMu.Lock()
			fErr := fatalTokenErr
			stateMu.Unlock()
			if fErr != nil {
				return finalize(StatusFailed, "", nil, SeverityNone, fErr.Error())
			}
			return finalize(StatusCanceled, "", nil, SeverityNone, "canceled")
		}

		remaining := deadline.Sub(e.now())
		stateMu.Lock()
		curSteps := stepsUsed
		stateMu.Unlock()

		if curSteps >= norm.maxSteps {
			if getExecCount() > 0 {
				return runWrapUp(fmt.Sprintf("已达到最大推理步数上限 %d/%d", curSteps, norm.maxSteps))
			}
			return finalize(StatusFailed, "", nil, SeverityNone, "step_limit_reached_without_evidence")
		}
		if remaining < e.wrapUpRemainingThreshold {
			if getExecCount() > 0 {
				return runWrapUp("剩余排障总超时不足 10 秒")
			}
			if remaining <= 0 {
				return finalize(StatusFailed, "", nil, SeverityNone, "triage timed out before collecting evidence")
			}
		}

		resp, err := prep.model.client.StreamChat(aiusage.WithAttribution(runCtx, usageAttr), wire.ChatRequest{
			Model:        prep.model.modelID,
			SystemPrompt: systemPrompt,
			Messages:     messages,
			Tools:        toolDefs,
			ToolChoice:   "auto",
			Temperature:  prep.model.temperature,
		}, nil)
		if err != nil {
			if parentCancelCtx.Err() != nil {
				stateMu.Lock()
				fErr := fatalTokenErr
				stateMu.Unlock()
				if fErr != nil {
					return finalize(StatusFailed, "", nil, SeverityNone, fErr.Error())
				}
				return finalize(StatusCanceled, "", nil, SeverityNone, "canceled")
			}
			if errors.Is(err, context.DeadlineExceeded) || runCtx.Err() == context.DeadlineExceeded {
				if getExecCount() > 0 {
					return runWrapUp("达到排障总超时上限")
				}
				return finalize(StatusFailed, "", nil, SeverityNone, "triage timed out")
			}
			return finalize(StatusFailed, "", nil, SeverityNone, err.Error())
		}

		stateMu.Lock()
		stepsUsed++
		stepNum := stepsUsed
		if resp != nil && resp.Usage != nil {
			usage.PromptTokens += resp.Usage.TotalInputTokens()
			usage.CompletionTokens += resp.Usage.OutputTokens
			usage.CachedTokens += resp.Usage.CacheReadTokens
		}
		progUpdate := store.TriageRunProgressUpdate{
			StepsUsed:        stepsUsed,
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			CachedTokens:     usage.CachedTokens,
			ProviderID:       prep.model.providerID,
			ModelID:          prep.model.modelID,
		}
		stateMu.Unlock()

		if err := e.store.Triage().UpdateRunProgress(runCtx, active.runID, progUpdate); err != nil && !errors.Is(err, store.ErrConflict) {
			e.logger.Warn("triage update progress failed", "triage_id", active.runID, "err", err)
		}

		toolCalls := extractToolCalls(resp)
		if len(toolCalls) == 0 {
			summary, actions, sev := ExtractStructuredReportWithSeverity(extractAssistantText(resp), norm.origin)
			if summary == "" && len(snapshotEvidence()) > 0 {
				summary = "已完成只读取证，详见证据索引。"
			}
			return finalize(StatusCompleted, summary, actions, sev, "")
		}

		if len(toolCalls) > MaxToolCallsPerTurn {
			toolCalls = toolCalls[:MaxToolCallsPerTurn]
		}

		messages = append(messages, wire.UnifiedMessage{
			Role:   wire.RoleAssistant,
			Blocks: resp.Blocks,
			Origin: &resp.Origin,
		})

		// Execute tool calls in bounded parallel (max 4 concurrent) while preserving order.
		results := make([]wire.ContentBlock, len(toolCalls))
		sem := make(chan struct{}, MaxConcurrentToolCalls)
		var wg sync.WaitGroup

		for idx, tc := range toolCalls {
			wg.Add(1)
			go func(i int, call wire.ContentBlock) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						e.logger.Error("panic recovered in triage tool goroutine",
							"triage_id", active.runID,
							"tool", call.ToolName,
							"panic", r,
							"stack", string(debug.Stack()),
						)
						results[i] = wire.ContentBlock{
							Type:           wire.BlockTypeToolResult,
							ToolCallID:     call.ToolCallID,
							ToolName:       call.ToolName,
							ToolResultText: marshalToolJSON(map[string]any{"status": "error", "error": "INTERNAL_TOOL_PANIC", "note": "工具执行发生内部异常，已安全拦截。"}),
							IsError:        true,
						}
					}
				}()

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-runCtx.Done():
					results[i] = wire.ContentBlock{
						Type:           wire.BlockTypeToolResult,
						ToolCallID:     call.ToolCallID,
						ToolName:       call.ToolName,
						ToolResultText: marshalToolJSON(map[string]any{"status": "canceled", "note": "排障任务已取消或超时。"}),
						IsError:        true,
					}
					return
				}

				switch call.ToolName {
				case ExecuteCommandToolName:
					text, isErr, execID, nodeID, cmd, tokenFatal, scopeRevoked := e.executeReadonlyCommand(
						runCtx,
						parentCancelCtx,
						active,
						norm,
						stepNum,
						call.Arguments,
					)
					if execID != "" {
						recordExec(execID, nodeID, cmd, !isErr)
					}
					if tokenFatal != nil {
						stateMu.Lock()
						if fatalTokenErr == nil {
							fatalTokenErr = tokenFatal
						}
						stateMu.Unlock()
						active.cancel()
					} else if scopeRevoked && nodeID != "" {
						stateMu.Lock()
						scopeRevokedNode[nodeID] = true
						allRevoked := len(scopeRevokedNode) >= len(norm.nodeIDs)
						stateMu.Unlock()
						if allRevoked {
							// Every target node has been removed from scope; no further probing possible.
							stateMu.Lock()
							if fatalTokenErr == nil {
								fatalTokenErr = ErrScopeForbidden
							}
							stateMu.Unlock()
							active.cancel()
						}
					}
					results[i] = wire.ContentBlock{
						Type:           wire.BlockTypeToolResult,
						ToolCallID:     call.ToolCallID,
						ToolName:       call.ToolName,
						ToolResultText: text,
						IsError:        isErr,
					}

				case LoadSkillToolName:
					if !prep.hasEnabledSkill {
						results[i] = wire.ContentBlock{
							Type:           wire.BlockTypeToolResult,
							ToolCallID:     call.ToolCallID,
							ToolName:       call.ToolName,
							ToolResultText: marshalToolJSON(map[string]any{"status": "disabled", "error": "SKILLS_TOOL_DISABLED", "note": "当前未启用任何运维技能。"}),
							IsError:        true,
						}
						return
					}
					text, isErr := e.executeLoadSkill(runCtx, active, call.Arguments)
					results[i] = wire.ContentBlock{
						Type:           wire.BlockTypeToolResult,
						ToolCallID:     call.ToolCallID,
						ToolName:       call.ToolName,
						ToolResultText: text,
						IsError:        isErr,
					}

				default:
					// Anti-recursion & unknown tool rejection (including hallucinated spawn_readonly_subagent).
					results[i] = wire.ContentBlock{
						Type:           wire.BlockTypeToolResult,
						ToolCallID:     call.ToolCallID,
						ToolName:       call.ToolName,
						ToolResultText: marshalToolJSON(map[string]any{"status": "error", "error": "TOOL_NOT_ALLOWED", "note": fmt.Sprintf("子代理禁止调用工具 %q，仅可使用 execute_command（L1 只读）与已启用的 load_skill。", call.ToolName)}),
						IsError:        true,
					}
				}
			}(idx, tc)
		}
		wg.Wait()

		messages = append(messages, wire.UnifiedMessage{
			Role:   wire.RoleToolResult,
			Blocks: results,
		})
		emitProgress(StatusRunning, "")

		// Check if fatal token revocation or total scope loss fired during tool execution.
		stateMu.Lock()
		fErr := fatalTokenErr
		stateMu.Unlock()
		if fErr != nil {
			return finalize(StatusFailed, "", nil, SeverityNone, fErr.Error())
		}
		if parentCancelCtx.Err() != nil {
			return finalize(StatusCanceled, "", nil, SeverityNone, "canceled")
		}
	}
}

type execCommandArgs struct {
	NodeID     string `json:"node_id"`
	Command    string `json:"command"`
	Reason     string `json:"reason,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

func parseExecCommandArgs(raw string) (execCommandArgs, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return execCommandArgs{}, fmt.Errorf("empty execute_command arguments")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var rawObj map[string]json.RawMessage
	if err := dec.Decode(&rawObj); err != nil || rawObj == nil {
		return execCommandArgs{}, fmt.Errorf("execute_command arguments must be a valid JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return execCommandArgs{}, fmt.Errorf("execute_command arguments contain trailing data")
	}
	for k := range rawObj {
		switch k {
		case "node_id", "command", "reason", "timeout_sec":
		default:
			return execCommandArgs{}, fmt.Errorf("unexpected argument %q", k)
		}
	}
	var args execCommandArgs
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return execCommandArgs{}, fmt.Errorf("decode execute_command arguments: %w", err)
	}
	args.NodeID = strings.TrimSpace(args.NodeID)
	args.Command = strings.TrimSpace(args.Command)
	if args.NodeID == "" || args.Command == "" {
		return execCommandArgs{}, fmt.Errorf("node_id and command are required")
	}
	if args.TimeoutSec <= 0 {
		args.TimeoutSec = DefaultCommandTimeoutSec
	}
	if args.TimeoutSec > MaxCommandTimeoutSec {
		args.TimeoutSec = MaxCommandTimeoutSec
	}
	return args, nil
}

func (e *Engine) executeReadonlyCommand(
	runCtx context.Context,
	parentCancelCtx context.Context,
	active *activeTriageRun,
	norm *normalizedRequest,
	stepIndex int,
	rawArgs string,
) (toolText string, isErr bool, execID string, nodeID string, command string, tokenFatal error, scopeRevoked bool) {
	args, err := parseExecCommandArgs(rawArgs)
	if err != nil {
		return marshalToolJSON(map[string]any{
			"status": "invalid_arguments",
			"error":  "INVALID_ARGUMENTS",
			"note":   "execute_command 参数错误：" + err.Error(),
		}), true, "", "", "", nil, false
	}
	nodeID = args.NodeID
	command = args.Command

	// 1. Target node subset check.
	if _, ok := norm.nodeIDSet[nodeID]; !ok {
		return marshalToolJSON(map[string]any{
			"status":  "scope_forbidden",
			"node_id": nodeID,
			"error":   "SCOPE_FORBIDDEN",
			"note":    fmt.Sprintf("节点 %q 不在本次排障任务的目标节点列表中，严禁访问越界节点。", nodeID),
		}), true, "", nodeID, command, nil, false
	}

	// 2. Hot Scope & Token liveness re-check immediately prior to evaluation/dispatch.
	if norm.scopeChecker != nil {
		if scopeErr := norm.scopeChecker(runCtx, nodeID); scopeErr != nil {
			if errors.Is(scopeErr, store.ErrServiceTokenRevoked) || errors.Is(scopeErr, store.ErrServiceTokenExpired) {
				return marshalToolJSON(map[string]any{
					"status":  "aborted",
					"node_id": nodeID,
					"error":   "TOKEN_INVALID",
					"note":    "调用凭证已被吊销或已过期，排障任务已立即中止。",
				}), true, "", nodeID, command, scopeErr, true
			}
			return marshalToolJSON(map[string]any{
				"status":  "scope_revoked",
				"node_id": nodeID,
				"error":   "SCOPE_REVOKED",
				"note":    fmt.Sprintf("节点 %q 已被移出活跃作用域，立即停止对该节点的探测，请勿再次向其下发命令。", nodeID),
			}), true, "", nodeID, command, nil, true
		}
	}

	// 3. Deterministic L1-ONLY HARD LOCK via Shell AST guard (ignores auto_mode_until & token L2 policies).
	guardRes := e.guard.Evaluate(command)
	cmdHash := sha256Hex(command)
	id, idErr := newTriageExecutionID()
	if idErr != nil {
		return marshalToolJSON(map[string]any{
			"status": "error",
			"error":  "ID_GENERATION_FAILED",
			"note":   "内部执行 ID 生成失败。",
		}), true, "", nodeID, command, nil, false
	}
	execID = id

	now := e.now()
	if guardRes.Level != guard.RiskLevelL1 {
		risk := mapGuardRiskLevel(guardRes.Level)
		blockedRec := &store.TriageExecution{
			ID:            execID,
			TriageRunID:   active.runID,
			StepIndex:     stepIndex,
			NodeID:        nodeID,
			Command:       command,
			CommandSHA256: cmdHash,
			RiskLevel:     risk,
			GuardRule:     string(guardRes.RuleID),
			GuardReason:   guardRes.Reason,
			Status:        store.TriageExecStatusBlocked,
			CreatedAt:     now,
		}
		persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(parentCancelCtx), persistResultTimeout)
		if createErr := e.store.Triage().CreateExecution(persistCtx, blockedRec); createErr != nil {
			e.logger.Warn("failed to persist blocked triage execution", "triage_id", active.runID, "exec_id", execID, "err", createErr)
		}
		persistCancel()

		return marshalToolJSON(map[string]any{
			"exec_id":      execID,
			"node_id":      nodeID,
			"status":       "blocked",
			"risk_level":   string(risk),
			"guard_rule":   string(guardRes.RuleID),
			"guard_reason": guardRes.Reason,
			"note":         "子代理仅允许执行 L1 只读命令，该命令已被安全风控硬拦截且未下发至目标节点。请改用 L1 只读命令取证，如需修复操作请写入最终报告的 suggested_actions 中由人工审批执行。",
		}), true, execID, nodeID, command, nil, false
	}

	// 4. Persist running L1 execution snapshot before dispatch.
	if err := runCtx.Err(); err != nil {
		return marshalToolJSON(map[string]any{
			"status": "canceled",
			"note":   "排障任务已取消或超时。",
		}), true, "", nodeID, command, nil, false
	}

	startedAt := now
	runningRec := &store.TriageExecution{
		ID:            execID,
		TriageRunID:   active.runID,
		StepIndex:     stepIndex,
		NodeID:        nodeID,
		Command:       command,
		CommandSHA256: cmdHash,
		RiskLevel:     store.RiskLevelL1,
		GuardRule:     string(guardRes.RuleID),
		GuardReason:   guardRes.Reason,
		Status:        store.TriageExecStatusRunning,
		StartedAt:     &startedAt,
		CreatedAt:     startedAt,
	}
	if createErr := e.store.Triage().CreateExecution(runCtx, runningRec); createErr != nil {
		return marshalToolJSON(map[string]any{
			"status": "error",
			"error":  "PERSIST_EXECUTION_FAILED",
			"note":   "创建只读执行审计记录失败，未下发命令。",
		}), true, "", nodeID, command, nil, false
	}

	acc := ai.NewOutputAccumulator(MaxAuditOutputBytes)
	execReq := protocol.ExecReqPayload{
		TaskID:         execID,
		Command:        command,
		TimeoutSec:     args.TimeoutSec,
		MaxOutputBytes: MaxAuditOutputBytes,
	}

	// 5. H-01 / H-02 atomic dispatch barrier:
	// Keep fast ScopeChecker -> AST Guard L1 -> CreateExecution outside the
	// barrier, then atomically re-verify runCtx liveness, node/token fences, and
	// live scope/token validity right before registering inflightTask and calling
	// hub.DispatchCommand. If rejected, mark the persisted execution canceled/failed
	// immediately and NEVER invoke hub.DispatchCommand.
	var (
		handle         DispatchedTask
		dispatchCalled bool
		registeredTask bool
	)
	innerDispatch := func() error {
		if err := runCtx.Err(); err != nil {
			return err
		}
		endDispatch, fenceErr := e.beginDispatch(nodeID, norm.serviceTokenID)
		if fenceErr != nil {
			return fenceErr
		}
		defer endDispatch()

		if err := runCtx.Err(); err != nil {
			return err
		}
		// When no external DispatchGate already re-verified scope under a barrier
		// (e.g. external MCP/REST token path), re-verify live token/scope right
		// before enqueue while the fence inFlight counter is held (no mutex held).
		if norm.dispatchGate == nil && norm.scopeChecker != nil {
			if scopeErr := norm.scopeChecker(runCtx, nodeID); scopeErr != nil {
				return scopeErr
			}
		}
		if err := runCtx.Err(); err != nil {
			return err
		}

		active.registerTask(execID, nodeID)
		registeredTask = true
		dispatchCalled = true

		h, dErr := e.dispatcher.DispatchCommand(runCtx, nodeID, execReq, hub.TaskHandler{
			OnStream: func(payload protocol.ExecStreamPayload) {
				acc.WriteChunk(payload.Chunk)
			},
		})
		if dErr != nil {
			active.unregisterTask(execID)
			registeredTask = false
			return dErr
		}
		handle = h
		return nil
	}

	var dispatchErr error
	if norm.dispatchGate != nil {
		dispatchErr = norm.dispatchGate(runCtx, nodeID, innerDispatch)
	} else {
		dispatchErr = innerDispatch()
	}

	if registeredTask {
		defer active.unregisterTask(execID)
	}

	if dispatchErr != nil {
		finishedAt := e.now()
		durationMS := clampNonNegativeMS(finishedAt.Sub(startedAt).Milliseconds())
		persistTerm := func(st store.TriageExecutionStatus, out string) {
			persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(parentCancelCtx), persistResultTimeout)
			_, _ = e.store.Triage().FinishExecution(persistCtx, execID, store.TriageExecutionFinishParams{
				Status:     st,
				OutputText: sanitizeErrorMessage(out),
				DurationMS: durationMS,
				FinishedAt: finishedAt,
			})
			persistCancel()
		}

		// Gate / fence / pre-dispatch rejection: hub.DispatchCommand was NEVER invoked.
		if !dispatchCalled {
			if errors.Is(dispatchErr, store.ErrServiceTokenRevoked) || errors.Is(dispatchErr, store.ErrServiceTokenExpired) {
				persistTerm(store.TriageExecStatusCanceled, dispatchErr.Error())
				return marshalToolJSON(map[string]any{
					"exec_id": execID,
					"node_id": nodeID,
					"status":  "aborted",
					"error":   "TOKEN_INVALID",
					"note":    "调用凭证已被吊销或已过期，排障任务已立即中止，命令未下发。",
				}), true, execID, nodeID, command, dispatchErr, true
			}
			if errors.Is(dispatchErr, ErrScopeForbidden) || errors.Is(dispatchErr, ai.ErrNodeRemovedFromScope) || errors.Is(dispatchErr, ErrNodeFenced) {
				persistTerm(store.TriageExecStatusCanceled, dispatchErr.Error())
				return marshalToolJSON(map[string]any{
					"exec_id": execID,
					"node_id": nodeID,
					"status":  "scope_revoked",
					"error":   "SCOPE_REVOKED",
					"note":    fmt.Sprintf("节点 %q 已被移出活跃作用域或正在删除，命令在派发前已被拦截。", nodeID),
				}), true, execID, nodeID, command, nil, true
			}
			if parentCancelCtx.Err() != nil || runCtx.Err() != nil || errors.Is(dispatchErr, context.Canceled) || errors.Is(dispatchErr, context.DeadlineExceeded) {
				persistTerm(store.TriageExecStatusCanceled, dispatchErr.Error())
				return marshalToolJSON(map[string]any{
					"exec_id": execID,
					"node_id": nodeID,
					"status":  "canceled",
					"note":    "排障任务已取消或超时，命令未下发。",
				}), true, execID, nodeID, command, nil, false
			}
			persistTerm(store.TriageExecStatusFailed, dispatchErr.Error())
			return marshalToolJSON(map[string]any{
				"exec_id": execID,
				"node_id": nodeID,
				"status":  "failed",
				"error":   sanitizeErrorMessage(dispatchErr.Error()),
				"note":    "命令在派发门控阶段被拒绝，未下发至目标节点。",
			}), true, execID, nodeID, command, nil, false
		}

		// hub.DispatchCommand itself returned an error (e.g. node offline/revoked).
		termStatus := store.TriageExecStatusFailed
		if parentCancelCtx.Err() != nil {
			termStatus = store.TriageExecStatusCanceled
		}
		persistTerm(termStatus, dispatchErr.Error())
		return marshalToolJSON(map[string]any{
			"exec_id": execID,
			"node_id": nodeID,
			"status":  string(termStatus),
			"error":   sanitizeErrorMessage(dispatchErr.Error()),
			"note":    "命令下发失败（节点可能离线或已断联）。",
		}), true, execID, nodeID, command, nil, false
	}

	// Wait for remote command completion or runCtx cancellation/timeout.
	var (
		taskRes hub.TaskResult
		ok      bool
	)
	select {
	case taskRes, ok = <-handle.Done():
		if !ok {
			taskRes = hub.TaskResult{
				TaskID:   execID,
				NodeID:   nodeID,
				Status:   string(protocol.ExecStatusError),
				ExitCode: -1,
				ErrorMsg: "execution result channel closed unexpectedly",
			}
		}
	case <-runCtx.Done():
		_, _ = e.cancelRemoteTask(context.Background(), nodeID, execID)
		finishedAt := e.now()
		outPair := ai.SanitizeAndTruncate(acc.String(), ai.TruncateConfig{MaxAuditBytes: MaxAuditOutputBytes})
		persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(parentCancelCtx), persistResultTimeout)
		_, _ = e.store.Triage().FinishExecution(persistCtx, execID, store.TriageExecutionFinishParams{
			Status:          store.TriageExecStatusCanceled,
			OutputText:      outPair.AuditText,
			OutputTruncated: outPair.AuditTruncated || acc.Truncated(),
			DurationMS:      clampNonNegativeMS(finishedAt.Sub(startedAt).Milliseconds()),
			FinishedAt:      finishedAt,
		})
		persistCancel()
		return marshalToolJSON(map[string]any{
			"exec_id": execID,
			"node_id": nodeID,
			"status":  "canceled",
			"note":    "命令因排障任务取消或超时已下发强杀指令。",
		}), true, execID, nodeID, command, nil, false
	}

	finishedAt := e.now()
	durationMS := taskRes.DurationMS
	if durationMS <= 0 {
		durationMS = clampNonNegativeMS(finishedAt.Sub(startedAt).Milliseconds())
	}

	rawOutput := acc.String()
	if rawOutput == "" && strings.TrimSpace(taskRes.ErrorMsg) != "" {
		rawOutput = taskRes.ErrorMsg
	}
	outPair := ai.SanitizeAndTruncate(rawOutput, ai.TruncateConfig{
		MaxAuditBytes: MaxAuditOutputBytes,
	})
	auditTrunc := outPair.AuditTruncated || acc.Truncated() || taskRes.Truncated

	termStatus := mapTaskStatusToTriageExec(taskRes.Status)
	exitCode := taskRes.ExitCode

	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(parentCancelCtx), persistResultTimeout)
	_, finishErr := e.store.Triage().FinishExecution(persistCtx, execID, store.TriageExecutionFinishParams{
		Status:          termStatus,
		ExitCode:        &exitCode,
		OutputText:      outPair.AuditText,
		OutputTruncated: auditTrunc,
		DurationMS:      durationMS,
		FinishedAt:      finishedAt,
	})
	persistCancel()
	if finishErr != nil && !errors.Is(finishErr, store.ErrConflict) {
		e.logger.Warn("failed to persist finished triage execution", "triage_id", active.runID, "exec_id", execID, "err", finishErr)
	}

	payload := map[string]any{
		"exec_id":       execID,
		"node_id":       nodeID,
		"status":        string(termStatus),
		"exit_code":     exitCode,
		"duration_ms":   durationMS,
		"llm_truncated": outPair.LLMTruncated,
		"output":        outPair.LLMText,
	}
	if taskRes.ErrorMsg != "" {
		payload["error_msg"] = taskRes.ErrorMsg
	}
	return marshalToolJSON(payload), termStatus != store.TriageExecStatusCompleted, execID, nodeID, command, nil, false
}

func (e *Engine) executeLoadSkill(ctx context.Context, active *activeTriageRun, rawArgs string) (string, bool) {
	args, err := ai.ParseLoadSkillArgs(rawArgs)
	if err != nil {
		return marshalToolJSON(map[string]any{
			"status": "invalid_arguments",
			"error":  "INVALID_ARGUMENTS",
			"note":   "load_skill 参数校验失败，仅接受 {\"slug\":\"<string>\"}。",
		}), true
	}

	sk, err := e.store.Skills().GetBySlug(ctx, args.Slug)
	if err != nil || sk == nil || !sk.Enabled {
		return marshalToolJSON(map[string]any{
			"slug":   args.Slug,
			"status": "not_available",
			"error":  "SKILL_NOT_AVAILABLE",
			"note":   "该运维技能不存在或未启用。",
		}), true
	}

	if active.claimSkill(sk.Slug, sk.ContentSHA256) {
		return marshalToolJSON(map[string]any{
			"slug":   sk.Slug,
			"status": "already_loaded",
			"note":   "此技能内容已在本次排障上下文中（预加载或前序步骤已加载），请直接参考前文。",
		}), false
	}

	return FormatIsolatedSkillBody(sk.Slug, sk.Name, sk.BodyMarkdown), false
}

func (e *Engine) loadSkillsForRun(ctx context.Context, slugs []string) ([]*store.Skill, []skills.Skill, bool, error) {
	skillRepo := e.store.Skills()
	if skillRepo == nil {
		if len(slugs) > 0 {
			return nil, nil, false, ErrSkillNotAvailable
		}
		return nil, nil, false, nil
	}

	preloaded := make([]*store.Skill, 0, len(slugs))
	preloadedSet := make(map[string]struct{}, len(slugs))
	for _, slug := range slugs {
		rec, err := skillRepo.GetBySlug(ctx, slug)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
				return nil, nil, false, fmt.Errorf("skill %q: %w", slug, ErrSkillNotAvailable)
			}
			return nil, nil, false, fmt.Errorf("load preloaded skill %q: %w", slug, err)
		}
		if rec == nil || !rec.Enabled {
			return nil, nil, false, fmt.Errorf("skill %q is disabled: %w", slug, ErrSkillNotAvailable)
		}
		preloaded = append(preloaded, rec)
		preloadedSet[rec.Slug] = struct{}{}
	}

	allEnabled, err := skillRepo.List(ctx, store.SkillFilter{EnabledOnly: true})
	if err != nil {
		return nil, nil, false, fmt.Errorf("list enabled skills: %w", err)
	}
	remaining := make([]skills.Skill, 0, len(allEnabled))
	for _, rec := range allEnabled {
		if rec == nil || !rec.Enabled {
			continue
		}
		if _, already := preloadedSet[rec.Slug]; already {
			continue
		}
		remaining = append(remaining, rec.ToDomain())
	}
	return preloaded, remaining, len(allEnabled) > 0, nil
}

func (e *Engine) loadTargetNodeContexts(ctx context.Context, nodeIDs []string) ([]ai.NodeContextInfo, error) {
	nodes, err := e.store.Nodes().ListByIDs(ctx, nodeIDs)
	if err != nil {
		return nil, fmt.Errorf("load target nodes: %w", err)
	}
	byID := make(map[string]*store.Node, len(nodes))
	for _, n := range nodes {
		if n != nil {
			byID[n.ID] = n
		}
	}

	out := make([]ai.NodeContextInfo, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		var info ai.NodeContextInfo
		if n, ok := byID[id]; ok {
			info = ai.NodeContextFromStore(n)
		} else {
			info = ai.NodeContextInfo{
				ID:     id,
				Name:   id,
				Status: store.NodeStatusOffline,
			}
		}
		if e.dispatcher != nil {
			if live, ok := e.dispatcher.GetNodeState(id); ok {
				info.Status = live.Status
				if live.ConnectMode != "" {
					info.ConnectMode = live.ConnectMode
				}
				if live.ViaRelayNodeID != "" {
					info.ViaRelayNodeID = live.ViaRelayNodeID
				}
				if live.Metrics != nil {
					info.Metrics = live.Metrics
				}
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func (e *Engine) cancelRemoteTask(parentCtx context.Context, nodeID, taskID string) (bool, error) {
	if e.dispatcher == nil || nodeID == "" || taskID == "" {
		return false, nil
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cancelCtx, cancel := context.WithTimeout(parentCtx, cancelCommandTimeout)
	defer cancel()
	if err := e.dispatcher.CancelCommand(cancelCtx, nodeID, taskID); err != nil {
		if errors.Is(err, hub.ErrTaskNotFound) || errors.Is(err, hub.ErrNodeOffline) {
			e.logger.Debug("triage remote cancel command not delivered", "node_id", nodeID, "task_id", taskID, "err", err)
		} else {
			e.logger.Warn("triage remote cancel command failed", "node_id", nodeID, "task_id", taskID, "err", err)
		}
		return false, err
	}
	return true, nil
}

func (e *Engine) runRecordToResult(ctx context.Context, run *store.TriageRun) *RunResult {
	if run == nil {
		return nil
	}
	execs, _ := e.store.Triage().ListExecutionsByRun(ctx, run.ID)
	evidence := make([]string, 0, len(execs))
	for _, ex := range execs {
		if ex != nil {
			evidence = append(evidence, ex.ID)
		}
	}
	var actions []SuggestedAction
	if err := json.Unmarshal([]byte(run.SuggestedActionsJSON), &actions); err != nil || actions == nil {
		actions = []SuggestedAction{}
	}
	return &RunResult{
		TriageID:         run.ID,
		Status:           run.Status,
		Severity:         run.Severity,
		StepsUsed:        run.StepsUsed,
		MaxSteps:         run.MaxSteps,
		ExecCount:        len(execs),
		EvidenceExecIDs:  evidence,
		SummaryMarkdown:  run.SummaryMarkdown,
		SuggestedActions: actions,
		Usage: TokenUsage{
			PromptTokens:     run.PromptTokens,
			CompletionTokens: run.CompletionTokens,
			CachedTokens:     run.CachedTokens,
		},
		ProviderID:   run.ProviderID,
		ModelID:      run.ModelID,
		DurationMS:   run.DurationMS,
		ErrorMessage: run.ErrorMessage,
	}
}

func wrapScopeError(nodeID string, err error) error {
	if errors.Is(err, store.ErrServiceTokenRevoked) ||
		errors.Is(err, store.ErrServiceTokenExpired) ||
		errors.Is(err, ErrScopeForbidden) {
		return err
	}
	return fmt.Errorf("node %q scope check failed (%v): %w", nodeID, err, ErrScopeForbidden)
}

func mapGuardRiskLevel(lvl guard.RiskLevel) store.RiskLevel {
	switch lvl {
	case guard.RiskLevelL1:
		return store.RiskLevelL1
	case guard.RiskLevelL2:
		return store.RiskLevelL2
	default:
		// Fail closed: L3 and any unknown level map to L3.
		return store.RiskLevelL3
	}
}

func mapTaskStatusToTriageExec(status string) store.TriageExecutionStatus {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case string(protocol.ExecStatusCompleted), "success":
		return store.TriageExecStatusCompleted
	case string(protocol.ExecStatusCanceled), "cancelled":
		return store.TriageExecStatusCanceled
	default:
		return store.TriageExecStatusFailed
	}
}

func extractToolCalls(resp *wire.ChatResponse) []wire.ContentBlock {
	if resp == nil {
		return nil
	}
	var out []wire.ContentBlock
	for _, blk := range resp.Blocks {
		if blk.Type == wire.BlockTypeToolCall {
			out = append(out, blk)
		}
	}
	return out
}

func extractAssistantText(resp *wire.ChatResponse) string {
	if resp == nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range resp.Blocks {
		if blk.Type == wire.BlockTypeText && blk.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(blk.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

func marshalToolJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return `{"status":"error","error":"MARSHAL_FAILED"}`
	}
	return string(raw)
}

func sanitizeErrorMessage(msg string) string {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return ""
	}
	out, _ := ai.TruncateUTF8(trimmed, maxErrorMessageBytes)
	return out
}

func clampNonNegativeMS(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	return ms
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newTriageRunID() (string, error) {
	return newPrefixedRandomID(store.TriageRunIDPrefix)
}

func newTriageExecutionID() (string, error) {
	return newPrefixedRandomID(store.TriageExecutionIDPrefix)
}

func newPrefixedRandomID(prefix string) (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf[:]), nil
}

func cloneRunResult(res *RunResult) *RunResult {
	if res == nil {
		return nil
	}
	cp := *res
	if res.EvidenceExecIDs != nil {
		cp.EvidenceExecIDs = append([]string(nil), res.EvidenceExecIDs...)
	}
	if res.SuggestedActions != nil {
		cp.SuggestedActions = append([]SuggestedAction(nil), res.SuggestedActions...)
	}
	return &cp
}

func triageUsageAttribution(norm *normalizedRequest, runID string) aiusage.Attribution {
	attr := aiusage.Attribution{
		Purpose:     store.UsagePurposeUnknown,
		TriageRunID: runID,
		ActorType:   store.UsageActorSystem,
	}
	if norm == nil {
		return attr
	}
	attr.SessionID = norm.parentSessionID
	attr.CronJobID = norm.cronJobID

	switch norm.origin {
	case OriginWebSubagent:
		attr.Purpose = store.UsagePurposeTriageSubagent
		attr.ActorType = store.UsageActorUser
	case OriginCronTriage:
		attr.Purpose = store.UsagePurposeCron
		attr.ActorType = store.UsageActorCron
	case OriginExternalMCP, OriginExternalREST:
		attr.Purpose = store.UsagePurposeTriageExternal
		attr.ActorType = store.UsageActorServiceToken
		attr.ActorID = norm.serviceTokenID
	}
	return attr
}
