package execbus

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type pendingTimeoutEntry struct {
	timeoutSec int
	expiresAt  time.Time
}

type inflightExecution struct {
	execID     string
	nodeID     string
	startedAt  time.Time
	acc        *boundedUTF8Buffer
	doneCh     chan struct{}
	canceled   bool
	canceledAt time.Time
	dispatched bool
	done       bool
	finalExec  *store.ExternalExecution
}

// Bus is APIS's headless external execution and out-of-band approval bus.
type Bus struct {
	store              store.Store
	dispatcher         CommandDispatcher
	guard              guard.Evaluator
	toolUsage          usage.ToolUsageSink
	defaultApprovalTTL time.Duration
	reaperInterval     time.Duration
	onApprovalChanged  func(ctx context.Context, execID string)
	onApprovalPending  func(ctx context.Context, exec *store.ExternalExecution)
	nowFn              func() time.Time
	logger             *slog.Logger

	baseCtx    context.Context
	baseCancel context.CancelFunc

	reapMu          sync.Mutex
	mu              sync.Mutex
	closed          bool
	reaperStarted   bool
	inflight        map[string]*inflightExecution
	pendingTimeouts map[string]pendingTimeoutEntry
	bgWG            sync.WaitGroup
}

// New constructs a Bus after validating required dependencies.
func New(cfg Config) (*Bus, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("new execbus: nil store: %w", ErrInvalidConfig)
	}
	if cfg.Dispatcher == nil {
		return nil, fmt.Errorf("new execbus: nil dispatcher: %w", ErrInvalidConfig)
	}
	if cfg.Guard == nil {
		return nil, fmt.Errorf("new execbus: nil guard: %w", ErrInvalidConfig)
	}

	approvalTTL := cfg.DefaultApprovalTTL
	if approvalTTL <= 0 {
		approvalTTL = DefaultApprovalTTL
	}
	if approvalTTL > MaxApprovalTTL {
		approvalTTL = MaxApprovalTTL
	}

	reaperInterval := cfg.ReaperInterval
	if reaperInterval <= 0 {
		reaperInterval = DefaultReaperInterval
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	return &Bus{
		store:              cfg.Store,
		dispatcher:         cfg.Dispatcher,
		guard:              cfg.Guard,
		toolUsage:          cfg.ToolUsageSink,
		defaultApprovalTTL: approvalTTL,
		reaperInterval:     reaperInterval,
		onApprovalChanged:  cfg.OnApprovalChanged,
		onApprovalPending:  cfg.OnApprovalPending,
		nowFn:              nowFn,
		logger:             logger,
		baseCtx:            baseCtx,
		baseCancel:         baseCancel,
		inflight:           make(map[string]*inflightExecution),
		pendingTimeouts:    make(map[string]pendingTimeoutEntry),
	}, nil
}

// ToolUsageSink returns the configured ToolUsageSink (may be nil).
func (b *Bus) ToolUsageSink() usage.ToolUsageSink {
	if b == nil {
		return nil
	}
	return b.toolUsage
}

// Close stops new executions, signals background collectors and the reaper to
// exit, and waits for all tracked goroutines to finish without WaitGroup races.
func (b *Bus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()

	b.baseCancel()
	b.bgWG.Wait()
	return nil
}

func (b *Bus) now() time.Time {
	return b.nowFn().UTC()
}

func (b *Bus) isClosed() bool {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	return closed
}

// ProposeExternal evaluates an external command proposal through idempotency,
// token scope, AST risk classification, and the 4-dimensional truth table.
func (b *Bus) ProposeExternal(ctx context.Context, req ProposeExternalRequest) (*store.ExternalExecution, error) {
	if ctx == nil {
		return nil, fmt.Errorf("propose external: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.isClosed() {
		return nil, ErrBusClosed
	}

	if req.Token == nil || strings.TrimSpace(req.Token.ID) == "" || strings.TrimSpace(req.Token.ActorLabel) == "" {
		return nil, fmt.Errorf("propose external: missing service token: %w", ErrInvalidRequest)
	}
	if !req.Origin.IsValid() {
		return nil, fmt.Errorf("propose external: invalid origin %q: %w", req.Origin, ErrInvalidRequest)
	}
	if !req.Tool.IsValid() {
		return nil, fmt.Errorf("propose external: invalid tool %q: %w", req.Tool, ErrInvalidRequest)
	}

	nodeID := strings.TrimSpace(req.NodeID)
	if nodeID == "" {
		return nil, fmt.Errorf("propose external: missing node_id: %w", ErrInvalidRequest)
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, fmt.Errorf("propose external: missing command: %w", ErrInvalidRequest)
	}
	if len(req.Command) > MaxCommandBytes {
		return nil, fmt.Errorf("propose external: command exceeds %d bytes: %w", MaxCommandBytes, ErrInvalidRequest)
	}
	if len(req.Reason) > MaxReasonBytes {
		return nil, fmt.Errorf("propose external: reason exceeds %d bytes: %w", MaxReasonBytes, ErrInvalidRequest)
	}
	if req.IdempotencyKey != "" {
		if err := validateIdempotencyKey(req.IdempotencyKey); err != nil {
			return nil, fmt.Errorf("propose external: %w", err)
		}
	}

	now := b.now()
	if req.Token.RevokedAt != nil {
		return nil, fmt.Errorf("propose external (token=%s): %w", req.Token.ID, store.ErrServiceTokenRevoked)
	}
	if !req.Token.ExpiresAt.IsZero() && !req.Token.ExpiresAt.After(now) {
		return nil, fmt.Errorf("propose external (token=%s): %w", req.Token.ID, store.ErrServiceTokenExpired)
	}

	cmdSHA256 := sha256Hex(req.Command)
	timeoutSec := clampExecTimeoutSec(req.TimeoutSec)
	waitMS := resolveWaitMS(req.WaitMS)
	approvalTTL := b.resolveApprovalTTL(req.ApprovalTTL)

	// Step 1: Idempotency pre-check (when idempotency_key != "").
	if req.IdempotencyKey != "" {
		existing, err := b.store.ExternalExecutions().GetByIdempotencyKey(ctx, req.Token.ID, req.IdempotencyKey)
		if err == nil {
			return b.replayIdempotentRecord(existing, req.Tool, nodeID, cmdSHA256)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("propose external idempotency lookup: %w", err)
		}
	}

	// Step 2: Token scope check (never create an execution record on scope violation).
	if !req.Token.HasNodeInScope(nodeID) {
		b.logger.Warn("blocked external execution outside service token node scope",
			"audit_event", "external_exec_scope_forbidden",
			"service_token_id", req.Token.ID,
			"actor_label", req.Token.ActorLabel,
			"node_id", nodeID,
			"tool", req.Tool,
		)
		return nil, fmt.Errorf("propose external node %q outside token %q scope: %w", nodeID, req.Token.ID, store.ErrScopeForbidden)
	}

	// Step 3: Deterministic Shell AST risk evaluation (never reads Web session auto_mode_until).
	guardRes := b.guard.Evaluate(req.Command)

	// Step 4: 4-dimensional truth table verdict (fail-closed by default).
	execID, err := newExternalExecutionID()
	if err != nil {
		return nil, fmt.Errorf("propose external generate id: %w", err)
	}

	execRec := &store.ExternalExecution{
		ID:             execID,
		OriginKind:     req.Origin,
		ServiceTokenID: req.Token.ID,
		ActorLabel:     req.Token.ActorLabel,
		ToolName:       req.Tool,
		IdempotencyKey: req.IdempotencyKey,
		NodeID:         nodeID,
		Command:        req.Command,
		CommandSHA256:  cmdSHA256,
		Reason:         strings.TrimSpace(req.Reason),
		RiskLevel:      mapGuardRiskLevel(guardRes.Level),
		GuardRule:      string(guardRes.RuleID),
		GuardReason:    guardRes.Reason,
		CreatedAt:      now,
	}

	var blockedErr error
	switch {
	case guardRes.Level == guard.RiskLevelL3 || (guardRes.Level != guard.RiskLevelL1 && guardRes.Level != guard.RiskLevelL2):
		// Absolute L3 red-line (and unknown level fail-closed): zero exemptions.
		execRec.RiskLevel = store.RiskLevelL3
		execRec.ApprovalMode = store.ExternalApprovalModeBlocked
		execRec.Status = store.ExternalExecStatusBlocked
		finishedAt := now
		execRec.FinishedAt = &finishedAt
		blockedErr = ErrRedlineBlocked

	case guardRes.IsUndecidable():
		// Fail-closed on undecidable AST / NUL / comment-only input across all tools and policies.
		execRec.ApprovalMode = store.ExternalApprovalModeBlocked
		execRec.Status = store.ExternalExecStatusBlocked
		finishedAt := now
		execRec.FinishedAt = &finishedAt
		blockedErr = ErrMalformedCommand

	case req.Tool == store.ExternalToolExecReadonly && guardRes.Level != guard.RiskLevelL1:
		// Hard-lock apis_exec_readonly to L1 regardless of token policy or risk ceiling.
		execRec.ApprovalMode = store.ExternalApprovalModeBlocked
		execRec.Status = store.ExternalExecStatusBlocked
		finishedAt := now
		execRec.FinishedAt = &finishedAt
		blockedErr = ErrReadonlyMutationDenied

	case guardRes.Level == guard.RiskLevelL2 && req.Token.MaxRiskLevel == store.RiskLevelL1:
		// Exceeds token max_risk_level=L1 ceiling.
		execRec.ApprovalMode = store.ExternalApprovalModeBlocked
		execRec.Status = store.ExternalExecStatusBlocked
		finishedAt := now
		execRec.FinishedAt = &finishedAt
		blockedErr = ErrRiskCeilingExceeded

	case guardRes.Level == guard.RiskLevelL1:
		execRec.ApprovalMode = store.ExternalApprovalModeNoneL1
		execRec.Status = store.ExternalExecStatusRunning
		startedAt := now
		execRec.StartedAt = &startedAt

	case guardRes.Level == guard.RiskLevelL2 &&
		req.Token.MaxRiskLevel == store.RiskLevelL2 &&
		req.Token.L2ApprovalPolicy == store.L2ApprovalPolicyClientDelegated:
		execRec.ApprovalMode = store.ExternalApprovalModeClientDelegated
		execRec.Status = store.ExternalExecStatusRunning
		startedAt := now
		execRec.StartedAt = &startedAt

	case guardRes.Level == guard.RiskLevelL2 &&
		req.Token.MaxRiskLevel == store.RiskLevelL2 &&
		req.Token.L2ApprovalPolicy == store.L2ApprovalPolicyAPISOOB:
		execRec.ApprovalMode = store.ExternalApprovalModeAPISOOB
		execRec.Status = store.ExternalExecStatusPendingApproval
		expiresAt := now.Add(approvalTTL)
		execRec.ApprovalExpiresAt = &expiresAt

	default:
		// Fail closed on unrecognized token risk/policy combination.
		execRec.ApprovalMode = store.ExternalApprovalModeBlocked
		execRec.Status = store.ExternalExecStatusBlocked
		finishedAt := now
		execRec.FinishedAt = &finishedAt
		blockedErr = ErrRiskCeilingExceeded
	}

	if err := b.store.ExternalExecutions().Create(ctx, execRec); err != nil {
		// Concurrent idempotency race: re-query winner on unique index collision.
		if req.IdempotencyKey != "" && errors.Is(err, store.ErrAlreadyExists) {
			existing, getErr := b.store.ExternalExecutions().GetByIdempotencyKey(ctx, req.Token.ID, req.IdempotencyKey)
			if getErr != nil {
				return nil, fmt.Errorf("propose external idempotency conflict re-query: %w", getErr)
			}
			return b.replayIdempotentRecord(existing, req.Tool, nodeID, cmdSHA256)
		}
		return nil, fmt.Errorf("propose external persist record: %w", err)
	}

	if blockedErr != nil {
		b.recordToolUsage(buildToolUsageEvent(
			execRec,
			now,
			store.ToolDecisionBlocked,
			store.ToolStatusBlocked,
			classifyBlockedErrorCode(execRec, blockedErr),
			nil,
			0,
			0,
		))
		return execRec, fmt.Errorf("propose external %q blocked: %w", execRec.ID, blockedErr)
	}

	// Out-of-band approval path: notify and return immediately without waiting for wait_ms.
	if execRec.Status == store.ExternalExecStatusPendingApproval {
		if execRec.ApprovalExpiresAt != nil {
			b.recordPendingTimeout(execRec.ID, timeoutSec, *execRec.ApprovalExpiresAt)
		}
		b.notifyApprovalChanged(ctx, execRec.ID)
		b.notifyApprovalPending(ctx, execRec)
		return execRec, nil
	}

	// Running path: dispatch to Hub (outside all locks/DB tx), then perform bounded wait.
	dispatchedExec, inf, dispatchErr := b.dispatchRunning(execRec, timeoutSec)
	if dispatchErr != nil {
		return dispatchedExec, dispatchErr
	}
	if inf == nil || waitMS == 0 {
		return b.enrichRunningSnapshot(dispatchedExec), nil
	}

	return b.waitInflight(ctx, inf, dispatchedExec, waitMS)
}

// Wait performs a bounded wait (0..30000ms) for an in-flight execution to reach
// a terminal state. Timing out never cancels the remote command.
func (b *Bus) Wait(ctx context.Context, execID string, waitMS int) (*store.ExternalExecution, error) {
	if ctx == nil {
		return nil, fmt.Errorf("wait external execution: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	execID = strings.TrimSpace(execID)
	if execID == "" {
		return nil, fmt.Errorf("wait external execution: empty exec_id: %w", ErrInvalidRequest)
	}
	waitMS = clampWaitMS(waitMS)

	b.mu.Lock()
	inf := b.inflight[execID]
	b.mu.Unlock()

	if inf == nil {
		cur, err := b.store.ExternalExecutions().GetByID(ctx, execID)
		if err != nil {
			return nil, fmt.Errorf("wait external execution %q: %w", execID, err)
		}
		return cur, nil
	}

	if waitMS == 0 {
		cur, err := b.store.ExternalExecutions().GetByID(ctx, execID)
		if err != nil {
			return nil, fmt.Errorf("wait external execution %q: %w", execID, err)
		}
		return b.enrichRunningSnapshot(cur), nil
	}

	return b.waitInflight(ctx, inf, nil, waitMS)
}

// ApproveExternal atomically approves a pending external execution with pure-CPU
// TOCTOU re-verification inside SQLite WithTx, releases all locks, notifies
// listeners, and then dispatches the command to the Hub.
func (b *Bus) ApproveExternal(ctx context.Context, execID, approverUserID, comment string) (*store.ExternalExecution, error) {
	if ctx == nil {
		return nil, fmt.Errorf("approve external execution: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.isClosed() {
		return nil, ErrBusClosed
	}

	execID = strings.TrimSpace(execID)
	approverUserID = strings.TrimSpace(approverUserID)
	if execID == "" || approverUserID == "" {
		return nil, fmt.Errorf("approve external execution: missing exec_id or approver: %w", ErrInvalidRequest)
	}

	// Pure-CPU TOCTOU verification executed inside store's SQLite transaction.
	// Token revocation, expiry, and node scope are already verified atomically by store.
	verifyFn := func(exec *store.ExternalExecution, token *store.ServiceToken) error {
		computedHash := sha256Hex(exec.Command)
		expectedHash := strings.ToLower(strings.TrimSpace(exec.CommandSHA256))
		if subtle.ConstantTimeCompare([]byte(computedHash), []byte(expectedHash)) != 1 {
			return fmt.Errorf("approve external %q command integrity check failed: %w", exec.ID, ErrCommandTampered)
		}

		guardRes := b.guard.Evaluate(exec.Command)
		if guardRes.Level == guard.RiskLevelL3 || (guardRes.Level != guard.RiskLevelL1 && guardRes.Level != guard.RiskLevelL2) {
			return fmt.Errorf("approve external %q blocked by L3 AST re-evaluation: %w", exec.ID, ErrRedlineBlocked)
		}
		if guardRes.IsUndecidable() {
			return fmt.Errorf("approve external %q blocked by undecidable AST re-evaluation: %w", exec.ID, ErrMalformedCommand)
		}
		if exec.ToolName == store.ExternalToolExecReadonly && guardRes.Level != guard.RiskLevelL1 {
			return fmt.Errorf("approve external %q readonly tool mutation denied: %w", exec.ID, ErrReadonlyMutationDenied)
		}
		if guardRes.Level == guard.RiskLevelL2 && token.MaxRiskLevel == store.RiskLevelL1 {
			return fmt.Errorf("approve external %q risk ceiling exceeded: %w", exec.ID, ErrRiskCeilingExceeded)
		}
		return nil
	}

	runningExec, err := b.store.ExternalExecutions().TransitionPendingToRunning(ctx, execID, approverUserID, b.now(), verifyFn)
	if err != nil {
		return nil, err
	}

	timeoutSec := b.consumePendingTimeout(execID)

	b.logger.Info("approved external execution",
		"audit_event", "external_exec_approved",
		"exec_id", runningExec.ID,
		"node_id", runningExec.NodeID,
		"approved_by", approverUserID,
		"comment", strings.TrimSpace(comment),
	)

	// Notify strictly after DB transaction commits and all locks are released.
	b.notifyApprovalChanged(ctx, runningExec.ID)

	// Dispatch to Hub strictly after DB transaction commits and all locks are released.
	dispatchedExec, _, dispatchErr := b.dispatchRunning(runningExec, timeoutSec)
	if dispatchErr != nil {
		return dispatchedExec, dispatchErr
	}
	return dispatchedExec, nil
}

// RejectExternal atomically transitions a pending external execution to rejected.
func (b *Bus) RejectExternal(ctx context.Context, execID, rejecterUserID, reason string) (*store.ExternalExecution, error) {
	if ctx == nil {
		return nil, fmt.Errorf("reject external execution: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	execID = strings.TrimSpace(execID)
	if execID == "" {
		return nil, fmt.Errorf("reject external execution: missing exec_id: %w", ErrInvalidRequest)
	}

	rejected, err := b.store.ExternalExecutions().TransitionPendingToRejected(ctx, execID, reason, b.now())
	if err != nil {
		return nil, err
	}

	b.deletePendingTimeout(execID)
	finishedAt := b.now()
	if rejected.FinishedAt != nil && !rejected.FinishedAt.IsZero() {
		finishedAt = rejected.FinishedAt.UTC()
	}
	b.recordToolUsage(buildToolUsageEvent(
		rejected,
		finishedAt,
		store.ToolDecisionRejected,
		store.ToolStatusBlocked,
		store.ToolErrorCodeApprovalRejected,
		nil,
		0,
		clampNonNegativeMS(finishedAt.Sub(rejected.CreatedAt).Milliseconds()),
	))
	b.logger.Info("rejected external execution",
		"audit_event", "external_exec_rejected",
		"exec_id", rejected.ID,
		"node_id", rejected.NodeID,
		"rejected_by", strings.TrimSpace(rejecterUserID),
	)

	b.notifyApprovalChanged(ctx, rejected.ID)
	return rejected, nil
}

// CancelExternal cancels a pending_approval or running external execution owned
// by callerTokenID. Non-matching token ownership always returns store.ErrNotFound
// to prevent cross-token execution ID enumeration.
func (b *Bus) CancelExternal(ctx context.Context, execID, callerTokenID, reason string) (*store.ExternalExecution, error) {
	if ctx == nil {
		return nil, fmt.Errorf("cancel external execution: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	execID = strings.TrimSpace(execID)
	callerTokenID = strings.TrimSpace(callerTokenID)
	if execID == "" {
		return nil, fmt.Errorf("cancel external execution: missing exec_id: %w", ErrInvalidRequest)
	}
	if callerTokenID == "" {
		return nil, fmt.Errorf("cancel external execution %q: %w", execID, store.ErrNotFound)
	}

	cur, err := b.store.ExternalExecutions().GetByID(ctx, execID)
	if err != nil {
		return nil, fmt.Errorf("cancel external execution %q: %w", execID, err)
	}
	if cur.ServiceTokenID != callerTokenID {
		return nil, fmt.Errorf("cancel external execution %q: %w", execID, store.ErrNotFound)
	}

	canceled, prevStatus, err := b.store.ExternalExecutions().TransitionToCanceled(ctx, execID, reason, b.now())
	if err != nil {
		return nil, err
	}

	b.deletePendingTimeout(execID)

	finishedAt := b.now()
	if canceled.FinishedAt != nil && !canceled.FinishedAt.IsZero() {
		finishedAt = canceled.FinishedAt.UTC()
	}
	if prevStatus == store.ExternalExecStatusPendingApproval {
		b.recordToolUsage(buildToolUsageEvent(
			canceled,
			finishedAt,
			store.ToolDecisionDirect,
			store.ToolStatusCanceled,
			store.ToolErrorCodeCanceled,
			nil,
			0,
			clampNonNegativeMS(finishedAt.Sub(canceled.CreatedAt).Milliseconds()),
		))
		b.notifyApprovalChanged(ctx, canceled.ID)
		return canceled, nil
	}

	if prevStatus == store.ExternalExecStatusRunning {
		var runDurationMS int64
		if canceled.StartedAt != nil && !canceled.StartedAt.IsZero() {
			runDurationMS = clampNonNegativeMS(finishedAt.Sub(*canceled.StartedAt).Milliseconds())
		}
		b.recordToolUsage(buildToolUsageEvent(
			canceled,
			finishedAt,
			mapExternalExecutionDecision(canceled),
			store.ToolStatusCanceled,
			store.ToolErrorCodeCanceled,
			nil,
			runDurationMS,
			calcApprovalWaitMS(canceled),
		))
		// Two-phase cancel coordination under b.mu:
		// 1. If dispatchRunning hasn't registered inflight yet, leave a canceled tombstone
		//    so dispatchRunning aborts before touching hub.DispatchCommand (0 dispatches).
		// 2. If dispatchRunning is currently inside DispatchCommand (dispatched == false),
		//    mark inf.canceled = true so dispatchRunning immediately follows up with CancelCommand.
		// 3. If already dispatched (or unknown locally, e.g. post-restart), send CancelCommand now.
		shouldCancelHub := false
		now := b.now()

		b.mu.Lock()
		inf, ok := b.inflight[execID]
		if !ok {
			b.inflight[execID] = &inflightExecution{
				execID:     execID,
				nodeID:     canceled.NodeID,
				canceled:   true,
				canceledAt: now,
				doneCh:     make(chan struct{}),
			}
			// Also dispatch CancelCommand in case this running task predates a server restart;
			// if dispatchRunning has not started yet, it will observe the canceled tombstone and skip dispatch.
			shouldCancelHub = true
		} else {
			inf.canceled = true
			inf.canceledAt = now
			if inf.dispatched {
				shouldCancelHub = true
			}
		}
		b.mu.Unlock()

		if shouldCancelHub {
			b.sendCancelCommand(canceled.NodeID, canceled.ID)
		}
	}

	return canceled, nil
}

// GetStatus returns the external execution snapshot if and only if it belongs
// to callerTokenID; otherwise returns store.ErrNotFound to prevent enumeration.
func (b *Bus) GetStatus(ctx context.Context, execID, callerTokenID string) (*store.ExternalExecution, error) {
	if ctx == nil {
		return nil, fmt.Errorf("get external execution status: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	execID = strings.TrimSpace(execID)
	callerTokenID = strings.TrimSpace(callerTokenID)
	if execID == "" {
		return nil, fmt.Errorf("get external execution status: missing exec_id: %w", ErrInvalidRequest)
	}
	if callerTokenID == "" {
		return nil, fmt.Errorf("get external execution status %q: %w", execID, store.ErrNotFound)
	}

	exec, err := b.store.ExternalExecutions().GetByID(ctx, execID)
	if err != nil {
		return nil, fmt.Errorf("get external execution status %q: %w", execID, err)
	}
	if exec.ServiceTokenID != callerTokenID {
		return nil, fmt.Errorf("get external execution status %q: %w", execID, store.ErrNotFound)
	}
	return b.enrichRunningSnapshot(exec), nil
}

// dispatchRunning executes two-phase cancel-checked Hub dispatch outside all DB
// transactions and memory locks, persisting failed status on dispatch errors.
func (b *Bus) dispatchRunning(exec *store.ExternalExecution, timeoutSec int) (*store.ExternalExecution, *inflightExecution, error) {
	startedAt := b.now()
	if exec.StartedAt != nil && !exec.StartedAt.IsZero() {
		startedAt = exec.StartedAt.UTC()
	}

	// Phase 1: Register inflight entry under b.mu or abort if canceled before dispatch.
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		failed := b.markDispatchFailed(exec, startedAt, ErrBusClosed)
		return failed, nil, ErrBusClosed
	}
	if existing, ok := b.inflight[exec.ID]; ok && existing.canceled {
		delete(b.inflight, exec.ID)
		if !existing.done {
			existing.done = true
			close(existing.doneCh)
		}
		b.mu.Unlock()
		return b.reloadOrFallback(exec), nil, nil
	}

	inf := &inflightExecution{
		execID:    exec.ID,
		nodeID:    exec.NodeID,
		startedAt: startedAt,
		acc:       newBoundedUTF8Buffer(MaxOutputBytes),
		doneCh:    make(chan struct{}),
	}
	b.inflight[exec.ID] = inf
	b.mu.Unlock()

	execReq := protocol.ExecReqPayload{
		TaskID:         exec.ID,
		Command:        exec.Command,
		TimeoutSec:     clampExecTimeoutSec(timeoutSec),
		MaxOutputBytes: MaxOutputBytes,
	}

	dispatchCtx, dispatchCancel := context.WithTimeout(b.baseCtx, persistResultTimeout)
	handle, err := b.dispatcher.DispatchCommand(dispatchCtx, exec.NodeID, execReq, hub.TaskHandler{
		OnStream: func(payload protocol.ExecStreamPayload) {
			inf.acc.WriteChunk(payload.Chunk)
		},
	})
	dispatchCancel()

	if err != nil {
		b.mu.Lock()
		wasCanceled := inf.canceled
		if b.inflight[exec.ID] == inf {
			delete(b.inflight, exec.ID)
		}
		b.mu.Unlock()

		if wasCanceled {
			cur := b.reloadOrFallback(exec)
			b.finishInflight(inf, cur)
			return cur, nil, nil
		}

		failed := b.markDispatchFailed(exec, startedAt, err)
		b.finishInflight(inf, failed)
		return failed, nil, fmt.Errorf("dispatch external execution %q: %w", exec.ID, err)
	}

	// Phase 2: Re-check canceled & closed under b.mu, and register bgWG.Add(1)
	// in the same critical section while !b.closed.
	b.mu.Lock()
	inf.dispatched = true
	wasCanceled := inf.canceled
	busClosed := b.closed
	if !busClosed {
		b.bgWG.Add(1)
	} else {
		if b.inflight[exec.ID] == inf {
			delete(b.inflight, exec.ID)
		}
	}
	b.mu.Unlock()

	if busClosed {
		b.sendCancelCommand(exec.NodeID, exec.ID)
		cur := b.reloadOrFallback(exec)
		b.finishInflight(inf, cur)
		return cur, nil, ErrBusClosed
	}

	go b.collectTaskResult(inf, exec, handle)

	if wasCanceled {
		// CancelExternal ran while DispatchCommand was in flight; send follow-up PGID kill.
		b.sendCancelCommand(exec.NodeID, exec.ID)
	}

	return exec, inf, nil
}

func (b *Bus) collectTaskResult(inf *inflightExecution, orig *store.ExternalExecution, handle DispatchedTask) {
	defer b.bgWG.Done()

	var (
		res hub.TaskResult
		ok  bool
	)
	select {
	case res, ok = <-handle.Done():
		if !ok {
			res = hub.TaskResult{
				TaskID:   inf.execID,
				NodeID:   inf.nodeID,
				Status:   string(protocol.ExecStatusError),
				ExitCode: -1,
				ErrorMsg: "execution result channel closed unexpectedly",
			}
		}
	case <-b.baseCtx.Done():
		b.removeInflight(inf)
		b.finishInflight(inf, nil)
		return
	}

	finishedAt := b.now()
	durationMS := res.DurationMS
	if durationMS <= 0 {
		durationMS = clampNonNegativeMS(finishedAt.Sub(inf.startedAt).Milliseconds())
	}

	outText, outTrunc := inf.acc.Snapshot()
	truncated := outTrunc || res.Truncated

	persistRes := mapTaskResultToExternal(res, outText, truncated, durationMS, finishedAt)

	persistCtx, cancel := context.WithTimeout(context.Background(), persistResultTimeout)
	updated, err := b.store.ExternalExecutions().MarkRunningResult(persistCtx, inf.execID, persistRes)
	cancel()

	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Already transitioned to a terminal state (e.g. canceled by CancelExternal).
			updated = b.reloadOrFallback(orig)
		} else {
			b.logger.Warn("failed to persist external execution result",
				"exec_id", inf.execID,
				"node_id", inf.nodeID,
				"err", err,
			)
			updated = b.reloadOrFallback(orig)
		}
	} else if updated != nil {
		status, errCode := classifyTaskResultStatus(res)
		exitCode := res.ExitCode
		b.recordToolUsage(buildToolUsageEvent(
			updated,
			finishedAt,
			mapExternalExecutionDecision(updated),
			status,
			errCode,
			&exitCode,
			durationMS,
			calcApprovalWaitMS(updated),
		))
	}

	b.removeInflight(inf)
	b.finishInflight(inf, updated)
}

func (b *Bus) waitInflight(
	ctx context.Context,
	inf *inflightExecution,
	fallback *store.ExternalExecution,
	waitMS int,
) (*store.ExternalExecution, error) {
	timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
	defer timer.Stop()

	select {
	case <-inf.doneCh:
		b.mu.Lock()
		final := inf.finalExec
		b.mu.Unlock()
		if final != nil {
			return cloneExternalExecution(final), nil
		}
		cur, err := b.store.ExternalExecutions().GetByID(ctx, inf.execID)
		if err != nil {
			if fallback != nil {
				return b.enrichRunningSnapshot(fallback), nil
			}
			return nil, fmt.Errorf("reload completed external execution %q: %w", inf.execID, err)
		}
		return cur, nil

	case <-timer.C:
		// Bounded wait timed out: never cancel the remote command; return current snapshot.
		cur, err := b.store.ExternalExecutions().GetByID(ctx, inf.execID)
		if err != nil {
			if fallback != nil {
				return b.enrichRunningSnapshot(fallback), nil
			}
			return nil, fmt.Errorf("reload running external execution %q: %w", inf.execID, err)
		}
		return b.enrichRunningSnapshot(cur), nil

	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Bus) markDispatchFailed(exec *store.ExternalExecution, startedAt time.Time, dispatchErr error) *store.ExternalExecution {
	finishedAt := b.now()
	durationMS := clampNonNegativeMS(finishedAt.Sub(startedAt).Milliseconds())
	result := store.ExternalExecutionResult{
		Status:       store.ExternalExecStatusFailed,
		OutputText:   "",
		DurationMS:   durationMS,
		RejectReason: sanitizeDispatchError(dispatchErr),
		FinishedAt:   finishedAt,
	}

	persistCtx, cancel := context.WithTimeout(context.Background(), persistResultTimeout)
	updated, err := b.store.ExternalExecutions().MarkRunningResult(persistCtx, exec.ID, result)
	cancel()
	if err == nil && updated != nil {
		status, errCode := classifyDispatchFailure(dispatchErr)
		b.recordToolUsage(buildToolUsageEvent(
			updated,
			finishedAt,
			mapExternalExecutionDecision(updated),
			status,
			errCode,
			nil,
			durationMS,
			calcApprovalWaitMS(updated),
		))
		return updated
	}
	if errors.Is(err, store.ErrConflict) {
		return b.reloadOrFallback(exec)
	}
	cp := cloneExternalExecution(exec)
	cp.Status = store.ExternalExecStatusFailed
	cp.RejectReason = result.RejectReason
	cp.DurationMS = durationMS
	cp.FinishedAt = &finishedAt
	return cp
}

func (b *Bus) reloadOrFallback(fallback *store.ExternalExecution) *store.ExternalExecution {
	reloadCtx, cancel := context.WithTimeout(context.Background(), persistResultTimeout)
	cur, err := b.store.ExternalExecutions().GetByID(reloadCtx, fallback.ID)
	cancel()
	if err == nil && cur != nil {
		return cur
	}
	return cloneExternalExecution(fallback)
}

func (b *Bus) finishInflight(inf *inflightExecution, final *store.ExternalExecution) {
	b.mu.Lock()
	if !inf.done {
		inf.done = true
		if final != nil {
			inf.finalExec = cloneExternalExecution(final)
		}
		close(inf.doneCh)
	}
	b.mu.Unlock()
}

func (b *Bus) removeInflight(inf *inflightExecution) {
	b.mu.Lock()
	if b.inflight[inf.execID] == inf {
		delete(b.inflight, inf.execID)
	}
	b.mu.Unlock()
}

func (b *Bus) enrichRunningSnapshot(exec *store.ExternalExecution) *store.ExternalExecution {
	if exec == nil {
		return nil
	}
	cp := cloneExternalExecution(exec)
	if cp.Status != store.ExternalExecStatusRunning {
		return cp
	}
	b.mu.Lock()
	inf := b.inflight[cp.ID]
	b.mu.Unlock()
	if inf != nil && inf.acc != nil {
		out, trunc := inf.acc.Snapshot()
		cp.OutputText = out
		cp.OutputTruncated = cp.OutputTruncated || trunc
	}
	return cp
}

func (b *Bus) sendCancelCommand(nodeID, taskID string) {
	cancelCtx, cancel := context.WithTimeout(context.Background(), cancelCommandTimeout)
	defer cancel()
	if err := b.dispatcher.CancelCommand(cancelCtx, nodeID, taskID); err != nil {
		b.logger.Warn("failed to dispatch EXEC_CANCEL for external execution",
			"exec_id", taskID,
			"node_id", nodeID,
			"err", err,
		)
	}
}

func (b *Bus) notifyApprovalChanged(ctx context.Context, execID string) {
	if b.onApprovalChanged == nil {
		return
	}
	if ctx == nil {
		ctx = b.baseCtx
	}
	b.onApprovalChanged(ctx, execID)
}

func (b *Bus) notifyApprovalPending(ctx context.Context, exec *store.ExternalExecution) {
	if b.onApprovalPending == nil || exec == nil {
		return
	}
	if ctx == nil {
		ctx = b.baseCtx
	}
	defer func() {
		if r := recover(); r != nil {
			b.logger.Error("panic recovered in execbus OnApprovalPending hook",
				"exec_id", exec.ID,
				"panic", r,
			)
		}
	}()
	b.onApprovalPending(ctx, cloneExternalExecution(exec))
}

func (b *Bus) recordPendingTimeout(execID string, timeoutSec int, expiresAt time.Time) {
	b.mu.Lock()
	b.pendingTimeouts[execID] = pendingTimeoutEntry{
		timeoutSec: timeoutSec,
		expiresAt:  expiresAt.UTC(),
	}
	b.mu.Unlock()
}

func (b *Bus) consumePendingTimeout(execID string) int {
	b.mu.Lock()
	entry, ok := b.pendingTimeouts[execID]
	delete(b.pendingTimeouts, execID)
	b.mu.Unlock()
	if !ok {
		return DefaultExecTimeoutSec
	}
	return clampExecTimeoutSec(entry.timeoutSec)
}

func (b *Bus) deletePendingTimeout(execID string) {
	b.mu.Lock()
	delete(b.pendingTimeouts, execID)
	b.mu.Unlock()
}

func (b *Bus) pruneInMemoryCaches(now time.Time) {
	cutoffTombstone := now.Add(-cancelTombstoneMaxAge)
	b.mu.Lock()
	for id, entry := range b.pendingTimeouts {
		if !entry.expiresAt.After(now) {
			delete(b.pendingTimeouts, id)
		}
	}
	for id, inf := range b.inflight {
		if inf.canceled && !inf.dispatched && inf.acc == nil && !inf.canceledAt.IsZero() && !inf.canceledAt.After(cutoffTombstone) {
			delete(b.inflight, id)
			if !inf.done {
				inf.done = true
				close(inf.doneCh)
			}
		}
	}
	b.mu.Unlock()
}

func (b *Bus) resolveApprovalTTL(requested time.Duration) time.Duration {
	ttl := requested
	if ttl <= 0 {
		ttl = b.defaultApprovalTTL
	}
	if ttl <= 0 {
		ttl = DefaultApprovalTTL
	}
	if ttl > MaxApprovalTTL {
		ttl = MaxApprovalTTL
	}
	return ttl
}

func clampExecTimeoutSec(timeoutSec int) int {
	if timeoutSec <= 0 {
		return DefaultExecTimeoutSec
	}
	if timeoutSec > MaxExecTimeoutSec {
		return MaxExecTimeoutSec
	}
	return timeoutSec
}

func resolveWaitMS(waitMS *int) int {
	if waitMS == nil {
		return DefaultWaitMS
	}
	return clampWaitMS(*waitMS)
}

func clampWaitMS(waitMS int) int {
	if waitMS < 0 {
		return 0
	}
	if waitMS > MaxWaitMS {
		return MaxWaitMS
	}
	return waitMS
}

func clampNonNegativeMS(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	return ms
}

func validateIdempotencyKey(key string) error {
	if len(key) < IdempotencyKeyMinLen || len(key) > IdempotencyKeyMaxLen {
		return fmt.Errorf("idempotency_key length must be %d..%d: %w", IdempotencyKeyMinLen, IdempotencyKeyMaxLen, ErrInvalidRequest)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isValid := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == ':' || c == '-'
		if !isValid {
			return fmt.Errorf("idempotency_key contains disallowed character: %w", ErrInvalidRequest)
		}
	}
	return nil
}

func (b *Bus) replayIdempotentRecord(
	existing *store.ExternalExecution,
	tool store.ExternalToolName,
	nodeID, cmdSHA256 string,
) (*store.ExternalExecution, error) {
	if err := verifyIdempotencyMatch(existing, tool, nodeID, cmdSHA256); err != nil {
		return nil, err
	}
	if existing.Status == store.ExternalExecStatusBlocked {
		return existing, fmt.Errorf("propose external %q blocked: %w", existing.ID, replayBlockedError(existing))
	}
	return b.enrichRunningSnapshot(existing), nil
}

func replayBlockedError(rec *store.ExternalExecution) error {
	if rec == nil || rec.RiskLevel == store.RiskLevelL3 ||
		(rec.RiskLevel != store.RiskLevelL1 && rec.RiskLevel != store.RiskLevelL2) {
		return ErrRedlineBlocked
	}
	if (guard.Result{RuleID: guard.RuleID(rec.GuardRule)}).IsUndecidable() {
		return ErrMalformedCommand
	}
	if rec.ToolName == store.ExternalToolExecReadonly {
		return ErrReadonlyMutationDenied
	}
	return ErrRiskCeilingExceeded
}

func verifyIdempotencyMatch(existing *store.ExternalExecution, tool store.ExternalToolName, nodeID, cmdSHA256 string) error {
	if existing == nil {
		return fmt.Errorf("idempotency record missing: %w", ErrIdempotencyConflict)
	}
	if existing.ToolName != tool || existing.NodeID != nodeID || !strings.EqualFold(existing.CommandSHA256, cmdSHA256) {
		return fmt.Errorf("idempotency key %q reused with conflicting parameters: %w", existing.IdempotencyKey, ErrIdempotencyConflict)
	}
	return nil
}

func mapGuardRiskLevel(level guard.RiskLevel) store.RiskLevel {
	switch level {
	case guard.RiskLevelL1:
		return store.RiskLevelL1
	case guard.RiskLevelL2:
		return store.RiskLevelL2
	default:
		return store.RiskLevelL3
	}
}

func mapTaskResultToExternal(
	res hub.TaskResult,
	output string,
	truncated bool,
	durationMS int64,
	finishedAt time.Time,
) store.ExternalExecutionResult {
	exitCode := res.ExitCode
	out := store.ExternalExecutionResult{
		ExitCode:        &exitCode,
		OutputText:      output,
		OutputTruncated: truncated,
		DurationMS:      durationMS,
		FinishedAt:      finishedAt,
	}

	switch res.Status {
	case string(protocol.ExecStatusCompleted):
		out.Status = store.ExternalExecStatusCompleted
	case string(protocol.ExecStatusCanceled):
		out.Status = store.ExternalExecStatusCanceled
		out.RejectReason = sanitizeFailureReason(res.ErrorMsg, "execution canceled")
	case string(protocol.ExecStatusTimeout):
		out.Status = store.ExternalExecStatusFailed
		out.RejectReason = sanitizeFailureReason(res.ErrorMsg, "execution timed out")
	case protocol.TaskStatusConnectionLost:
		out.Status = store.ExternalExecStatusFailed
		out.RejectReason = sanitizeFailureReason(res.ErrorMsg, hub.ConnectionLostWarning)
	case string(protocol.ExecStatusError):
		out.Status = store.ExternalExecStatusFailed
		out.RejectReason = sanitizeFailureReason(res.ErrorMsg, "execution failed")
	default:
		out.Status = store.ExternalExecStatusFailed
		out.RejectReason = sanitizeFailureReason(res.ErrorMsg, "execution failed")
	}
	return out
}

func sanitizeDispatchError(err error) string {
	switch {
	case errors.Is(err, hub.ErrNodeOffline):
		return "target node is offline"
	case errors.Is(err, hub.ErrNodeRevoked):
		return "target node credentials revoked"
	case errors.Is(err, hub.ErrSendQueueFull):
		return "target node outbound queue is full"
	case errors.Is(err, hub.ErrHubClosed), errors.Is(err, ErrBusClosed):
		return "execution service unavailable"
	case errors.Is(err, hub.ErrTaskExists):
		return "execution task already active on hub"
	case errors.Is(err, context.DeadlineExceeded):
		return "command dispatch timed out"
	case errors.Is(err, context.Canceled):
		return "command dispatch canceled"
	default:
		return "failed to dispatch command to target node"
	}
}

func sanitizeFailureReason(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" {
		return fallback
	}
	clean, _ = truncateUTF8(clean, maxFailureReasonBytes)
	return clean
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newExternalExecutionID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return store.ExternalExecutionIDPrefix + hex.EncodeToString(raw[:]), nil
}

func cloneExternalExecution(src *store.ExternalExecution) *store.ExternalExecution {
	if src == nil {
		return nil
	}
	cp := *src
	if src.ApprovalExpiresAt != nil {
		t := *src.ApprovalExpiresAt
		cp.ApprovalExpiresAt = &t
	}
	if src.ApprovedAt != nil {
		t := *src.ApprovedAt
		cp.ApprovedAt = &t
	}
	if src.ExitCode != nil {
		v := *src.ExitCode
		cp.ExitCode = &v
	}
	if src.StartedAt != nil {
		t := *src.StartedAt
		cp.StartedAt = &t
	}
	if src.FinishedAt != nil {
		t := *src.FinishedAt
		cp.FinishedAt = &t
	}
	return &cp
}

// boundedUTF8Buffer accumulates streaming command output up to maxBytes without
// splitting multi-byte UTF-8 runes.
type boundedUTF8Buffer struct {
	mu        sync.Mutex
	buf       strings.Builder
	maxBytes  int
	truncated bool
}

func newBoundedUTF8Buffer(maxBytes int) *boundedUTF8Buffer {
	if maxBytes <= 0 {
		maxBytes = MaxOutputBytes
	}
	return &boundedUTF8Buffer{maxBytes: maxBytes}
}

func (b *boundedUTF8Buffer) WriteChunk(chunk string) {
	if chunk == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.truncated {
		return
	}
	remaining := b.maxBytes - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return
	}
	if len(chunk) <= remaining {
		b.buf.WriteString(chunk)
		return
	}
	part, _ := truncateUTF8(chunk, remaining)
	b.buf.WriteString(part)
	b.truncated = true
}

func (b *boundedUTF8Buffer) Snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}

// truncateUTF8 caps s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func (b *Bus) recordToolUsage(ev store.ToolUsageEvent) {
	if b == nil || b.toolUsage == nil {
		return
	}
	b.toolUsage.Record(ev)
}

func buildToolUsageEvent(
	exec *store.ExternalExecution,
	occurredAt time.Time,
	decision string,
	status string,
	errorCode string,
	exitCode *int,
	durationMS int64,
	approvalWaitMS int64,
) store.ToolUsageEvent {
	ts := occurredAt.UTC()
	var (
		nodeID    string
		origin    = store.ToolUsageOriginWeb
		toolName  = string(ToolExecCommand)
		cmdKey    = l3.CommandKeyUnknown
		guardTier = store.ToolGuardTierNone
	)
	if exec != nil {
		nodeID = exec.NodeID
		origin = mapExternalOriginToToolOrigin(exec.OriginKind)
		if name := strings.TrimSpace(string(exec.ToolName)); name != "" {
			toolName = name
		}
		cmdKey = l3.ExtractCommandKey(exec.Command)
		guardTier = mapRiskLevelToGuardTier(exec.RiskLevel)
	}
	return store.ToolUsageEvent{
		OccurredAt:     ts.UnixMilli(),
		DayUTC:         ts.Format("2006-01-02"),
		NodeID:         nodeID,
		Origin:         origin,
		ToolCategory:   store.ToolCategoryExec,
		ToolName:       toolName,
		CommandKey:     cmdKey,
		GuardTier:      guardTier,
		Decision:       decision,
		Status:         status,
		ErrorCode:      errorCode,
		ExitCode:       exitCode,
		DurationMS:     clampNonNegativeMS(durationMS),
		ApprovalWaitMS: clampNonNegativeMS(approvalWaitMS),
	}
}

func mapExternalOriginToToolOrigin(origin store.ExternalOriginKind) string {
	switch origin {
	case store.ExternalOriginMCP, store.ExternalOriginREST:
		return store.ToolUsageOriginMCP
	default:
		return store.ToolUsageOriginWeb
	}
}

func mapRiskLevelToGuardTier(level store.RiskLevel) string {
	switch level {
	case store.RiskLevelL1:
		return store.ToolGuardTierL1
	case store.RiskLevelL2:
		return store.ToolGuardTierL2
	case store.RiskLevelL3:
		return store.ToolGuardTierL3
	default:
		return store.ToolGuardTierNone
	}
}

func mapExternalExecutionDecision(exec *store.ExternalExecution) string {
	if exec == nil {
		return store.ToolDecisionDirect
	}
	switch exec.ApprovalMode {
	case store.ExternalApprovalModeNoneL1, store.ExternalApprovalModeClientDelegated:
		return store.ToolDecisionAutoAllow
	case store.ExternalApprovalModeAPISOOB:
		if exec.ApprovedAt != nil {
			return store.ToolDecisionApproved
		}
		return store.ToolDecisionDirect
	case store.ExternalApprovalModeBlocked:
		return store.ToolDecisionBlocked
	default:
		return store.ToolDecisionDirect
	}
}

func calcApprovalWaitMS(exec *store.ExternalExecution) int64 {
	if exec == nil || exec.ApprovedAt == nil || exec.ApprovedAt.IsZero() {
		return 0
	}
	return clampNonNegativeMS(exec.ApprovedAt.Sub(exec.CreatedAt).Milliseconds())
}

func classifyBlockedErrorCode(exec *store.ExternalExecution, err error) string {
	switch {
	case errors.Is(err, ErrRedlineBlocked):
		return store.ToolErrorCodeBlockedL3
	case errors.Is(err, ErrReadonlyMutationDenied):
		return store.ToolErrorCodeBlockedL1
	case errors.Is(err, ErrRiskCeilingExceeded):
		return store.ToolErrorCodeBlockedL1
	case errors.Is(err, ErrMalformedCommand):
		if exec != nil && exec.RiskLevel == store.RiskLevelL3 {
			return store.ToolErrorCodeBlockedL3
		}
		return store.ToolErrorCodeInvalidInput
	default:
		if exec != nil && exec.RiskLevel == store.RiskLevelL3 {
			return store.ToolErrorCodeBlockedL3
		}
		return store.ToolErrorCodeBlockedL2
	}
}

func classifyDispatchFailure(err error) (status, errorCode string) {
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

func classifyTaskResultStatus(res hub.TaskResult) (status, errorCode string) {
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
