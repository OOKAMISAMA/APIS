package execbus

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Operational bounds for external command proposals, waiting, approvals, and output capture.
const (
	DefaultExecTimeoutSec = 30
	MaxExecTimeoutSec     = 120

	DefaultWaitMS = 15000
	MaxWaitMS     = 30000

	DefaultApprovalTTL = 600 * time.Second
	MaxApprovalTTL     = 1800 * time.Second

	DefaultReaperInterval = 15 * time.Second

	// MaxOutputBytes caps persisted external execution output at 64 KiB on UTF-8 boundaries.
	MaxOutputBytes = 64 * 1024

	// MaxCommandBytes and MaxReasonBytes bound external execution proposal inputs.
	MaxCommandBytes = 16 * 1024
	MaxReasonBytes  = 1024

	// IdempotencyKeyMinLen and IdempotencyKeyMaxLen bound external idempotency keys.
	IdempotencyKeyMinLen = 16
	IdempotencyKeyMaxLen = 64

	cancelCommandTimeout  = 3 * time.Second
	persistResultTimeout  = 5 * time.Second
	cancelTombstoneMaxAge = 5 * time.Minute
	maxFailureReasonBytes = 512
)

// OriginKind identifies the execution ingress surface.
type OriginKind string

const (
	OriginWebSession   OriginKind = "web_session"
	OriginExternalMCP  OriginKind = OriginKind(store.ExternalOriginMCP)
	OriginExternalREST OriginKind = OriginKind(store.ExternalOriginREST)
)

// ToolKind identifies the tool surface initiating an execution.
type ToolKind string

const (
	ToolExecCommand ToolKind = "execute_command"
	ToolReadonly    ToolKind = ToolKind(store.ExternalToolExecReadonly)
	ToolMutate      ToolKind = ToolKind(store.ExternalToolExecMutate)
	ToolREST        ToolKind = ToolKind(store.ExternalToolREST)
)

// Domain aliases reusing Lane 1 store contracts as the Single Source of Truth.
type (
	ApprovalPolicy  = store.L2ApprovalPolicy
	ApprovalMode    = store.ExternalApprovalMode
	ExecutionStatus = store.ExternalExecutionStatus
)

// Sentinel errors exported by execbus for errors.Is mapping in upper API/MCP layers.
// Store-layer sentinels (store.ErrApprovalNotPending, store.ErrApprovalExpired,
// store.ErrServiceTokenRevoked, store.ErrServiceTokenExpired, store.ErrScopeForbidden,
// store.ErrAlreadyExists, store.ErrNotFound, store.ErrConflict) are preserved via %w.
var (
	ErrInvalidConfig          = errors.New("execbus: invalid configuration")
	ErrInvalidRequest         = errors.New("execbus: invalid request")
	ErrBusClosed              = errors.New("execbus: execution bus closed")
	ErrReadonlyMutationDenied = errors.New("execbus: readonly tool cannot execute non-L1 commands")
	ErrRiskCeilingExceeded    = errors.New("execbus: command risk level exceeds token max_risk_level")
	ErrRedlineBlocked         = errors.New("execbus: L3 red-line command is unconditionally blocked")
	ErrMalformedCommand       = errors.New("execbus: command failed AST parsing or contains illegal/empty input and is blocked")
	ErrIdempotencyConflict    = errors.New("execbus: idempotency key already used with different tool, node, or command")
	ErrCommandTampered        = errors.New("execbus: command payload SHA-256 mismatch during TOCTOU verification")
)

// DispatchedTask abstracts *hub.TaskHandle for unit testing without modifying hub.
type DispatchedTask interface {
	Done() <-chan hub.TaskResult
	Wait(ctx context.Context) (hub.TaskResult, error)
}

// CommandDispatcher abstracts the subset of *hub.Hub required by execbus.
type CommandDispatcher interface {
	DispatchCommand(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error)
	CancelCommand(ctx context.Context, nodeID, taskID string) error
}

type hubDispatcher struct {
	hub *hub.Hub
}

// NewHubDispatcher adapts *hub.Hub to CommandDispatcher.
func NewHubDispatcher(h *hub.Hub) CommandDispatcher {
	if h == nil {
		return nil
	}
	return &hubDispatcher{hub: h}
}

func (d *hubDispatcher) DispatchCommand(
	ctx context.Context,
	nodeID string,
	req protocol.ExecReqPayload,
	handler hub.TaskHandler,
) (DispatchedTask, error) {
	handle, err := d.hub.DispatchCommand(ctx, nodeID, req, handler)
	if err != nil {
		return nil, err
	}
	return handle, nil
}

func (d *hubDispatcher) CancelCommand(ctx context.Context, nodeID, taskID string) error {
	return d.hub.CancelCommand(ctx, nodeID, taskID)
}

// Config configures an execution Bus.
type Config struct {
	Store              store.Store
	Dispatcher         CommandDispatcher
	Guard              guard.Evaluator
	ToolUsageSink      usage.ToolUsageSink
	DefaultApprovalTTL time.Duration
	ReaperInterval     time.Duration
	OnApprovalChanged  func(ctx context.Context, execID string)
	OnApprovalPending  func(ctx context.Context, exec *store.ExternalExecution)
	Now                func() time.Time
	Logger             *slog.Logger
}

// ProposeExternalRequest describes an external MCP or Headless REST command proposal.
type ProposeExternalRequest struct {
	Token          *store.ServiceToken
	Origin         store.ExternalOriginKind
	Tool           store.ExternalToolName
	NodeID         string
	Command        string
	Reason         string
	IdempotencyKey string
	TimeoutSec     int
	WaitMS         *int
	ApprovalTTL    time.Duration
}
