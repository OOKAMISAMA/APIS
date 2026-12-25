package triage

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Domain aliases reusing store types as the Single Source of Truth.
type (
	OriginKind        = store.TriageOriginKind
	RunStatus         = store.TriageRunStatus
	Severity          = store.TriageSeverity
	CommandDispatcher = ai.CommandDispatcher
	DispatchedTask    = ai.DispatchedTask
)

// NewHubDispatcher adapts *hub.Hub to CommandDispatcher.
func NewHubDispatcher(h *hub.Hub) CommandDispatcher {
	if h == nil {
		return nil
	}
	return ai.NewHubDispatcher(h)
}

// Re-exported origin, severity, and status constants for caller convenience.
const (
	OriginWebSubagent  OriginKind = store.TriageOriginWebSubagent
	OriginExternalMCP  OriginKind = store.TriageOriginExternalMCP
	OriginExternalREST OriginKind = store.TriageOriginExternalREST
	OriginCronTriage   OriginKind = store.TriageOriginCron

	SeverityNone     Severity = store.TriageSeverityNone
	SeverityHealthy  Severity = store.TriageSeverityHealthy
	SeverityWarning  Severity = store.TriageSeverityWarning
	SeverityCritical Severity = store.TriageSeverityCritical

	StatusRunning   RunStatus = store.TriageRunStatusRunning
	StatusCompleted RunStatus = store.TriageRunStatusCompleted
	StatusPartial   RunStatus = store.TriageRunStatusPartial
	StatusFailed    RunStatus = store.TriageRunStatusFailed
	StatusCanceled  RunStatus = store.TriageRunStatusCanceled
)

// Hard budget and safety constants defined by Phase 2B Section 3.2.
const (
	ExecuteCommandToolName = ai.ExecuteCommandToolName
	LoadSkillToolName      = ai.LoadSkillToolName

	MinNodes           = 1
	MaxNodes           = 5
	MaxPreloadedSkills = 3

	MinObjectiveRunes = 1
	MaxObjectiveRunes = 500

	MaxConcurrentPerSession = 3
	MaxConcurrentPerToken   = 2
	MaxConcurrentGlobal     = 4
	DefaultMaxCronRuns      = 1
	CronReserveGlobalMargin = 1

	DefaultWebMaxSteps      = 6
	MinWebMaxSteps          = 1
	MaxWebMaxSteps          = 10
	DefaultExternalMaxSteps = 8
	MinExternalMaxSteps     = 1
	MaxExternalMaxSteps     = 12
	DefaultCronMaxSteps     = 6
	MinCronMaxSteps         = 1
	MaxCronMaxSteps         = 10

	DefaultWebTimeoutSec      = 90
	DefaultExternalTimeoutSec = 120
	DefaultCronTimeoutSec     = 120
	MinTimeoutSec             = 15
	MaxTimeoutSec             = 180

	MaxConcurrentToolCalls   = 4
	MaxToolCallsPerTurn      = 16
	DefaultCommandTimeoutSec = 30
	MaxCommandTimeoutSec     = 60

	// MaxAuditOutputBytes caps persisted triage_executions.output_text at 64 KiB.
	MaxAuditOutputBytes = 64 * 1024

	// MaxSummaryBytes caps returned summary_markdown at 8 KiB on UTF-8 rune boundaries.
	MaxSummaryBytes = 8 * 1024

	MaxSuggestedActions            = 20
	MaxSuggestedActionCommandRunes = 512
	MaxSuggestedActionReasonRunes  = 512

	WrapUpRemainingThreshold = 10 * time.Second
	WrapUpTimeout            = 15 * time.Second

	IdempotencyWindow    = 10 * time.Minute
	IdempotencyKeyMinLen = 16
	IdempotencyKeyMaxLen = 64

	DefaultExternalWaitMS = 15000
	MaxExternalWaitMS     = 30000

	cancelCommandTimeout = 3 * time.Second
	persistResultTimeout = 5 * time.Second
	maxErrorMessageBytes = 512
	maxSummaryPreviewBytes = 320
)

// Exported sentinel errors for errors.Is classification in upper layers.
var (
	ErrInvalidConfig            = errors.New("triage: invalid configuration")
	ErrInvalidRequest           = errors.New("triage: invalid request")
	ErrEngineClosed             = errors.New("triage: engine closed")
	ErrConcurrencyLimitExceeded = errors.New("triage: concurrency limit exceeded")
	ErrCronConcurrencyDeferred  = errors.New("triage: cron concurrency slot deferred")
	ErrScopeForbidden           = errors.New("triage: target node is outside active scope")
	ErrNodeFenced               = errors.New("triage: target node is fenced for deletion")
	ErrNoDefaultLLMProvider     = errors.New("triage: no default LLM provider configured")
	ErrIdempotencyConflict      = errors.New("triage: idempotency key already used with different node_ids or objective")
	ErrTriageNotFound           = errors.New("triage: triage run not found")
	ErrSkillNotAvailable        = errors.New("triage: requested ops skill does not exist or is disabled")
	ErrCanceled                 = errors.New("triage: triage run canceled")
)

// SuggestedAction describes a read-only recommended remediation step returned
// by a triage run. Suggested actions are NEVER executed automatically by triage.
type SuggestedAction struct {
	NodeID   string `json:"node_id"`
	Command  string `json:"command"`
	Reason   string `json:"reason"`
	RiskHint string `json:"risk_hint,omitempty"`
}

// TokenUsage tracks accumulated LLM token usage across all steps of a triage run.
type TokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
}

// ProgressEvent reports real-time triage execution progress for SSE streaming
// (e.g. Workbench subagent.progress events).
type ProgressEvent struct {
	SessionID      string    `json:"session_id,omitempty"`
	ToolCallID     string    `json:"tool_call_id,omitempty"`
	TriageID       string    `json:"triage_id"`
	Status         RunStatus `json:"status"`
	StepsUsed      int       `json:"steps_used"`
	MaxSteps       int       `json:"max_steps"`
	ExecCount      int       `json:"exec_count"`
	LatestNodeID   string    `json:"latest_node_id,omitempty"`
	LatestCommand  string    `json:"latest_command,omitempty"`
	DurationMS     int64     `json:"duration_ms"`
	SummaryPreview string    `json:"summary_preview,omitempty"`
}

// ScopeChecker performs live hot scope verification right before each command
// dispatch (and during upfront request validation). Returning an error denies
// execution on nodeID; returning store.ErrServiceTokenRevoked or
// store.ErrServiceTokenExpired aborts the entire run immediately.
type ScopeChecker func(ctx context.Context, nodeID string) error

// DispatchGate atomically wraps final live scope/token verification and remote
// command enqueue (e.g. holding per-session scopeMu.RLock across live scope
// re-check and hub.DispatchCommand, aligning with R-09). Returning an error
// prevents dispatch from executing and marks the persisted execution canceled/failed.
type DispatchGate func(ctx context.Context, nodeID string, dispatch func() error) error

// ProgressCallback receives real-time progress events during a triage run.
type ProgressCallback func(ProgressEvent)

// LLMOverride allows Workbench subagents to reuse the parent session's already
// resolved LLM client and provider metadata without re-resolving the default provider.
type LLMOverride struct {
	Client      wire.LLMClient
	ProviderID  string
	ModelID     string
	Temperature *float64
}

// RunRequest specifies the parameters for launching a single autonomous L1 triage run.
type RunRequest struct {
	Origin           OriginKind
	ParentSessionID  string
	ParentToolCallID string
	ServiceTokenID   string
	CronJobID        string
	ActorLabel       string
	IdempotencyKey   string
	NodeIDs          []string
	SkillSlugs       []string
	Objective        string
	MaxSteps         int
	TimeoutSec       int
	ScopeChecker     ScopeChecker
	DispatchGate     DispatchGate
	LLM              *LLMOverride
	OnProgress       ProgressCallback
	OnRunStarted     func(triageID string)
}

// RunResult holds the final structured diagnosis and audit evidence of a triage run.
type RunResult struct {
	TriageID         string            `json:"triage_id"`
	Status           RunStatus         `json:"status"`
	Severity         Severity          `json:"severity,omitempty"`
	StepsUsed        int               `json:"steps_used"`
	MaxSteps         int               `json:"max_steps"`
	ExecCount        int               `json:"exec_count"`
	EvidenceExecIDs  []string          `json:"evidence_exec_ids"`
	SummaryMarkdown  string            `json:"summary_markdown"`
	SuggestedActions []SuggestedAction `json:"suggested_actions"`
	Usage            TokenUsage        `json:"token_usage"`
	ProviderID       string            `json:"provider_id,omitempty"`
	ModelID          string            `json:"model_id,omitempty"`
	DurationMS       int64             `json:"duration_ms"`
	ErrorMessage     string            `json:"error_message,omitempty"`
}

// NodeCancelReport summarizes synchronous EXEC_CANCEL delivery outcomes for
// all in-flight triage commands executing on a specific node (H-02).
type NodeCancelReport struct {
	Attempted      int
	Delivered      int
	OfflineSkipped int
	Undelivered    int
	Warnings       []string
	Err            error
	UndeliveredErr error
}

// TokenCancelReport summarizes the outcome of canceling all active triage runs
// owned by a revoked Service Token (H-02).
type TokenCancelReport struct {
	SignaledRuns     int
	DeliveredCancels int
	FailedCancels    int
	Warnings         []string
	Err              error
}

// Config configures a headless triage Engine.
type Config struct {
	Store                    store.Store
	Dispatcher               CommandDispatcher
	Guard                    guard.Evaluator
	ProviderFactory          ai.ProviderClientBuilder
	Limiter                  *ConcurrencyLimiter
	Now                      func() time.Time
	Logger                   *slog.Logger
	WrapUpRemainingThreshold time.Duration
	WrapUpTimeout            time.Duration
}
