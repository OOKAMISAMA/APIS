package ai

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// ExecuteCommandToolName is the built-in shell execution tool registered to the LLM
	// (Tech Spec Section 6.1).
	ExecuteCommandToolName = "execute_command"

	// LoadSkillToolName is the built-in read-only Tier 1 Ops Skill hydration tool
	// exposed to sessions with enabled Ops Skills (Phase 2A Section 5.2).
	LoadSkillToolName = "load_skill"

	// SpawnReadonlySubagentToolName is the built-in L1 read-only autonomous
	// triage subagent tool exposed to Workbench sessions when a SubagentRunner
	// is configured (Phase 2B Section 5.1).
	SpawnReadonlySubagentToolName = "spawn_readonly_subagent"

	// InspectLogAttachmentToolName is the built-in server-side read-only log
	// attachment inspection tool exposed to sessions when AttachmentStore is configured.
	InspectLogAttachmentToolName = "inspect_log_attachment"

	// DefaultAIMaxSteps, MinAIMaxSteps, and MaxAIMaxSteps define the configurable
	// main interactive session step limit (settings key: ai_max_steps).
	DefaultAIMaxSteps = 50
	MinAIMaxSteps     = 5
	MaxAIMaxSteps     = 200

	// DefaultMaxToolSteps bounds consecutive automatic ReAct tool-calling turns
	// before pausing for user confirmation when no provider/setting override exists.
	DefaultMaxToolSteps = DefaultAIMaxSteps

	// DefaultContinueSteps is the default number of additional steps granted when
	// resuming a step-limit-paused session.
	DefaultContinueSteps = 10

	// MaxAllowedToolSteps is the global hard ceiling for per-turn tool steps and
	// client-supplied max_steps/extra_steps overrides.
	MaxAllowedToolSteps = MaxAIMaxSteps

	// DefaultMaxContinueRuns bounds how many times ContinueTurn may resume a single
	// troubleshooting turn chain before requiring a new user prompt.
	DefaultMaxContinueRuns = 5

	// DefaultMaxCumulativeSteps bounds total tool-calling steps accumulated across
	// a single user turn and all of its ContinueTurn continuations.
	DefaultMaxCumulativeSteps = MaxAIMaxSteps * 2

	// DefaultMaxToolCallsPerTurn caps the maximum number of tool_calls accepted
	// from a single assistant response to prevent unbounded fan-out per step.
	DefaultMaxToolCallsPerTurn = 16

	// DefaultMaxConcurrentToolCalls bounds how many tool_calls execute concurrently
	// within a single assistant turn.
	DefaultMaxConcurrentToolCalls = 4

	// DefaultAutoModeDuration is the default temporary session auto-mode window
	// (PRD Section 3.3.3).
	DefaultAutoModeDuration = 15 * time.Minute

	// MaxNodeContextRunes caps injected per-node Markdown context (PRD Section 3.1.3).
	MaxNodeContextRunes = 4000

	// Default output truncation thresholds (Tech Spec Section 6.3).
	DefaultLLMMaxBytes  = 8 * 1024
	DefaultLLMMaxLines  = 200
	DefaultLLMHeadLines = 80
	DefaultLLMTailLines = 80
	DefaultLLMHardBytes = 32 * 1024
)

// Sentinel errors returned by the AI client and orchestration engine.
var (
	ErrInvalidConfig          = errors.New("ai: invalid configuration")
	ErrSessionNotFound        = errors.New("ai: session not found")
	ErrSessionBusy            = errors.New("ai: session already has an active run")
	ErrSessionForking         = errors.New("ai: session is currently being forked")
	ErrSessionPendingApproval = errors.New("ai: session has pending approval commands")
	ErrSessionRunning         = errors.New("ai: session is currently running")
	ErrNoActiveRun            = errors.New("ai: session has no active run")
	ErrApprovalNotFound       = errors.New("ai: pending approval not found")
	ErrNodeRemovedFromScope   = errors.New("ai: target node is no longer in session scope")
	ErrInvalidApproval        = errors.New("ai: invalid approval decision")
	ErrL3ConfirmationRequired = errors.New("ai: L3 red-line command requires explicit high-risk confirmation")
	ErrNoLLMClient            = errors.New("ai: no LLM client or provider configured")
	ErrAborted                = errors.New("ai: orchestration run aborted")
	ErrSessionNotPaused       = errors.New("ai: session is not paused at step limit")
	ErrContinueLimitExceeded  = errors.New("ai: session continue limit exceeded")
	ErrTooManyToolCalls       = errors.New("ai: assistant response exceeded maximum tool calls per turn")
	ErrAffinityNotSupported   = errors.New("ai: active provider does not support affinity routing")
	ErrNoSafeRollupCut        = errors.New("ai: no safe rollup cut point found")
	ErrRollupNotEligible      = errors.New("ai: context window too small or insufficient history for rollup")
	ErrTooManyAttachments     = errors.New("ai: too many attachments for a single message")
	ErrDuplicateAttachmentID  = errors.New("ai: empty or duplicate attachment id")
	ErrVisionNotSupported     = errors.New("ai: active model does not support vision or image input")
	ErrAttachmentNotFound        = errors.New("ai: attachment not found")
	ErrAttachmentAlreadyBound    = errors.New("ai: attachment already bound to a message")
	ErrAttachmentFileMissing     = errors.New("ai: attachment file is missing on storage")
	ErrSessionEmptyForTitle      = errors.New("ai: session has no conversation messages for title generation")
	ErrAutoTitleInProgress       = errors.New("ai: session auto-title generation is already in progress")
	ErrAutoTitleConflict         = errors.New("ai: session title was modified concurrently during auto-title generation")
	ErrAutoTitleGenerationFailed = errors.New("ai: failed to generate valid session title")
)

// ChatMessage represents a message in the OpenAI Chat Completions protocol.
type ChatMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// ToolCall represents a single function call emitted by the LLM.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall carries the function name and JSON-encoded argument string.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolDefinition describes an OpenAI-compatible function tool schema.
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

// FunctionDefinition defines a callable function's name, description, and JSON Schema.
type FunctionDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

// ToolCallDelta represents an incremental tool call fragment received over SSE.
type ToolCallDelta struct {
	Index     int    `json:"index"`
	ID        string `json:"id,omitempty"`
	Type      string `json:"type,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// StreamDelta represents one incremental chunk yielded during StreamChat.
type StreamDelta struct {
	Content          string          `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCallDeltas   []ToolCallDelta `json:"tool_call_deltas,omitempty"`
	FinishReason     string          `json:"finish_reason,omitempty"`
}

// TokenUsage reports token consumption returned by an OpenAI-compatible provider.
type TokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatRequest configures a Chat Completions request.
type ChatRequest struct {
	Model       string           `json:"model,omitempty"`
	Messages    []ChatMessage    `json:"messages"`
	Tools       []ToolDefinition `json:"tools,omitempty"`
	ToolChoice  any              `json:"tool_choice,omitempty"`
	Temperature *float64         `json:"temperature,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
}

// ChatResponse holds the fully assembled response from StreamChat.
type ChatResponse struct {
	ID               string      `json:"id,omitempty"`
	Model            string      `json:"model,omitempty"`
	Content          string      `json:"content"`
	ReasoningContent string      `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall  `json:"tool_calls,omitempty"`
	FinishReason     string      `json:"finish_reason,omitempty"`
	Usage            *TokenUsage `json:"usage,omitempty"`
}

// ConnectionTestResult reports provider reachability and Tool Calling support.
type ConnectionTestResult struct {
	OK                   bool   `json:"ok"`
	LatencyMS            int64  `json:"latency_ms"`
	Model                string `json:"model"`
	ToolCallingSupported bool   `json:"tool_calling_supported"`
	Message              string `json:"message"`
}

// LLMClient abstracts an OpenAI-compatible Chat Completions client.
type LLMClient interface {
	StreamChat(ctx context.Context, req ChatRequest, onDelta func(StreamDelta)) (*ChatResponse, error)
	TestConnection(ctx context.Context) (*ConnectionTestResult, error)
}

// LLMClientFactory constructs an LLMClient from a persisted store.LLMProvider.
type LLMClientFactory func(ctx context.Context, provider *store.LLMProvider) (LLMClient, error)

// DispatchedTask abstracts *hub.TaskHandle so the orchestrator can be tested
// with a lightweight mock dispatcher without touching internal/server/hub.
type DispatchedTask interface {
	Done() <-chan hub.TaskResult
	Wait(ctx context.Context) (hub.TaskResult, error)
}

// CommandDispatcher abstracts the subset of *hub.Hub needed by the AI orchestrator.
type CommandDispatcher interface {
	DispatchCommand(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (DispatchedTask, error)
	CancelCommand(ctx context.Context, nodeID, taskID string) error
	GetNodeState(nodeID string) (hub.NodeState, bool)
}

type hubDispatcher struct {
	hub *hub.Hub
}

// NewHubDispatcher adapts *hub.Hub to CommandDispatcher.
func NewHubDispatcher(h *hub.Hub) CommandDispatcher {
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
	return d.hub.CancelCommandAndWait(ctx, nodeID, taskID)
}

func (d *hubDispatcher) GetNodeState(nodeID string) (hub.NodeState, bool) {
	return d.hub.GetNodeState(nodeID)
}

// ApprovalAction identifies a human reviewer's decision on a gated command.
type ApprovalAction string

const (
	ApprovalActionApprove ApprovalAction = "approve"
	ApprovalActionModify  ApprovalAction = "modify"
	ApprovalActionReject  ApprovalAction = "reject"
)

// ApprovalDecision represents a user's resolution for a pending L2/L3 command.
type ApprovalDecision struct {
	TaskID          string         `json:"task_id"`
	Action          ApprovalAction `json:"action"`
	ModifiedCommand string         `json:"modified_command,omitempty"`
	RejectReason    string         `json:"reject_reason,omitempty"`
	ConfirmHighRisk bool           `json:"confirm_high_risk,omitempty"`
}

// PendingApproval describes a command execution suspended awaiting human review.
//
// TimeoutSec is the post-approval command execution timeout on the target Agent
// (NOT the approval waiting deadline). ExpiresAt is the optional UTC RFC3339
// deadline for human approval decision; it is omitted when session approvals do
// not auto-expire.
type PendingApproval struct {
	TaskID                 string          `json:"task_id"`
	SessionID              string          `json:"session_id"`
	MessageID              string          `json:"message_id"`
	ToolCallID             string          `json:"tool_call_id"`
	NodeID                 string          `json:"node_id"`
	Command                string          `json:"command"`
	Reason                 string          `json:"reason"`
	TimeoutSec             int             `json:"timeout_sec"`
	RiskLevel              guard.RiskLevel `json:"risk_level"`
	RuleID                 guard.RuleID    `json:"rule_id"`
	RiskReason             string          `json:"risk_reason"`
	ScopeGeneration        int64           `json:"scope_generation,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	ExpiresAt              string          `json:"expires_at,omitempty"`
	AutoApproveBlocked     bool            `json:"auto_approve_blocked,omitempty"`
	AutoApproveBlockCode   string          `json:"auto_approve_block_code,omitempty"`
	AutoApproveBlockReason string          `json:"auto_approve_block_reason,omitempty"`
	ReviewSource           string          `json:"review_source,omitempty"`
	ReviewModel            string          `json:"review_model,omitempty"`
	ReviewLatencyMS        int64           `json:"review_latency_ms,omitempty"`
}

// RunStatus identifies the terminal state of a RunTurn/ContinueTurn/SummarizeTurn call.
type RunStatus string

const (
	RunStatusCompleted       RunStatus = "completed"
	RunStatusPausedStepLimit RunStatus = "paused_step_limit"
	RunStatusAborted         RunStatus = "aborted"
	RunStatusError           RunStatus = "error"
)

// RunResult summarizes the outcome of an orchestration run.
type RunResult struct {
	SessionID        string            `json:"session_id"`
	Status           RunStatus         `json:"status"`
	StepsUsed        int               `json:"steps_used"`
	FinalContent     string            `json:"final_content,omitempty"`
	PendingApprovals []PendingApproval `json:"pending_approvals,omitempty"`
}

// RunOptions overrides per-turn execution settings.
type RunOptions struct {
	MaxSteps         int
	AttachmentIDs    []string
	EventSink        func(Event)
	LLMClient        LLMClient
	UnifiedLLMClient UnifiedLLMClient
}

// EventType identifies real-time orchestration events suitable for SSE streaming.
type EventType string

const (
	EventRunStarted        EventType = "run_started"
	EventAssistantDelta    EventType = "assistant_delta"
	EventAssistantMessage  EventType = "assistant_message"
	EventApprovalReviewing EventType = "approval_reviewing"
	EventApprovalRequired  EventType = "approval_required"
	EventApprovalResolved  EventType = "approval_resolved"
	EventCommandStart     EventType = "command_start"
	EventCommandStream    EventType = "command_stream"
	EventCommandDone      EventType = "command_done"
	EventToolResult       EventType = "tool_result"
	EventAutoModeChanged  EventType = "auto_mode_changed"
	EventAutoModeExpired  EventType = "auto_mode_expired"
	EventStepLimitReached       EventType = "step_limit_reached"
	EventRunCompleted           EventType = "run_completed"
	EventRunAborted             EventType = "run_aborted"
	EventRunError               EventType = "run_error"
	EventSessionCacheUpdated    EventType = "session_cache_updated"
	EventSessionAffinityChanged EventType = "session_affinity_changed"
	EventSessionRollupCompleted EventType = "session_rollup_completed"
	EventSessionTitleUpdated    EventType = "session_title_updated"
	EventSubagentProgress       EventType = "subagent.progress"
)

// Event represents a structured real-time update emitted by the Orchestrator.
type Event struct {
	Type       EventType       `json:"type"`
	SessionID  string          `json:"session_id"`
	MessageID  string          `json:"message_id,omitempty"`
	TaskID     string          `json:"task_id,omitempty"`
	NodeID     string          `json:"node_id,omitempty"`
	Timestamp  time.Time       `json:"timestamp"`
	Delta      *StreamDelta    `json:"delta,omitempty"`
	Approval   *PendingApproval `json:"approval,omitempty"`
	Action     ApprovalAction  `json:"action,omitempty"`
	Command    string          `json:"command,omitempty"`
	RiskLevel  guard.RiskLevel `json:"risk_level,omitempty"`
	Trigger    store.TriggerType `json:"trigger_type,omitempty"`
	Stream     protocol.StreamType `json:"stream,omitempty"`
	Chunk      string          `json:"chunk,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	Status     string          `json:"status,omitempty"`
	Truncated  bool            `json:"truncated,omitempty"`
	DurationMS int64           `json:"duration_ms,omitempty"`
	StepsUsed  int             `json:"steps_used,omitempty"`
	MaxSteps   int             `json:"max_steps,omitempty"`
	Enabled    *bool           `json:"enabled,omitempty"`
	AutoUntil  *time.Time      `json:"auto_mode_until,omitempty"`
	AutoModeLevel           store.AutoModeLevel      `json:"auto_mode_level,omitempty"`
	ServerTime              *time.Time               `json:"server_time,omitempty"`
	AutoApproveBlocked      bool                     `json:"auto_approve_blocked,omitempty"`
	AutoApproveBlockCode    string                   `json:"auto_approve_block_code,omitempty"`
	AutoApproveBlockReason  string                   `json:"auto_approve_block_reason,omitempty"`
	ReviewSource            string                   `json:"review_source,omitempty"`
	ReviewDecision          string                   `json:"review_decision,omitempty"`
	ReviewModel             string                   `json:"review_model,omitempty"`
	ReviewReason            string                   `json:"review_reason,omitempty"`
	ReviewLatencyMS         int64                    `json:"review_latency_ms,omitempty"`
	Content                 string                   `json:"content,omitempty"`
	ReasoningContent        string                   `json:"reasoning_content,omitempty"`
	Usage                   *UnifiedTokenUsage       `json:"usage,omitempty"`
	AffinityEpoch           *int                     `json:"affinity_epoch,omitempty"`
	AffinityKey             string                   `json:"affinity_key,omitempty"`
	SupportsAffinityRouting *bool                    `json:"supports_affinity_routing,omitempty"`
	Reason                  string                   `json:"reason,omitempty"`
	CacheStats              *store.SessionCacheStats `json:"cache_stats,omitempty"`
	ContextBudget           *providers.ContextBudget `json:"context_budget,omitempty"`
	RollupCount             int                      `json:"rollup_count,omitempty"`
	RollupAnchorMessageID   string                   `json:"anchor_message_id,omitempty"`
	SavedTokens             int                      `json:"saved_tokens,omitempty"`
	Title                   string                   `json:"title,omitempty"`
	TitleSource             store.SessionTitleSource `json:"title_source,omitempty"`
	Force                   bool                     `json:"force,omitempty"`
	UpdatedAt               *time.Time               `json:"updated_at,omitempty"`
	ToolCallID              string                   `json:"tool_call_id,omitempty"`
	ToolName                string                   `json:"tool_name,omitempty"`
	TriageID                string                   `json:"triage_id,omitempty"`
	ExecCount               int                      `json:"exec_count,omitempty"`
	LatestNodeID            string                   `json:"latest_node_id,omitempty"`
	LatestCommand           string                   `json:"latest_command,omitempty"`
	SummaryPreview          string                   `json:"summary_preview,omitempty"`
	Slug                    string                   `json:"slug,omitempty"`
	Name                    string                   `json:"name,omitempty"`
	AlreadyLoaded           bool                     `json:"already_loaded,omitempty"`
	LogInspect              *LogInspectEventMeta     `json:"log_inspect,omitempty"`
	Error                   string                   `json:"error,omitempty"`
}

// LogInspectEventMeta carries lightweight structured metadata for SSE
// EventToolResult notifications emitted by inspect_log_attachment.
// Raw log content MUST NEVER be placed in this structure.
type LogInspectEventMeta struct {
	AttachmentID    string `json:"attachment_id,omitempty"`
	Filename        string `json:"filename,omitempty"`
	Action          string `json:"action,omitempty"`
	Query           string `json:"query,omitempty"`
	FixedString     bool   `json:"fixed_string,omitempty"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty"`
	StartLine       int    `json:"start_line,omitempty"`
	EndLine         int    `json:"end_line,omitempty"`
	TotalLines      int    `json:"total_lines,omitempty"`
	MatchCount      int    `json:"match_count,omitempty"`
	ReturnedLines   int    `json:"returned_lines,omitempty"`
	Truncated       bool   `json:"truncated,omitempty"`
	DurationMS      int64  `json:"duration_ms,omitempty"`
}

// MarshalJSON guarantees subagent.progress events always emit
// tool_name="spawn_readonly_subagent" on the wire (L-04).
func (e Event) MarshalJSON() ([]byte, error) {
	type eventAlias Event
	alias := eventAlias(e)
	if alias.Type == EventSubagentProgress && alias.ToolName == "" {
		alias.ToolName = SpawnReadonlySubagentToolName
	}
	return json.Marshal(alias)
}

type toolMessageMeta struct {
	ToolCallID         string                    `json:"tool_call_id"`
	Name               string                    `json:"name,omitempty"`
	ToolName           string                    `json:"tool_name,omitempty"`
	SkillSlug          string                    `json:"skill_slug,omitempty"`
	SkillName          string                    `json:"skill_name,omitempty"`
	SkillContentSHA256 string                    `json:"skill_content_sha256,omitempty"`
	AlreadyLoaded      bool                      `json:"already_loaded,omitempty"`
	TriageID           string                    `json:"triage_id,omitempty"`
	Status             string                    `json:"status,omitempty"`
	Objective          string                    `json:"objective,omitempty"`
	NodeIDs            []string                  `json:"node_ids,omitempty"`
	SkillSlugs         []string                  `json:"skill_slugs,omitempty"`
	StepsUsed          int                       `json:"steps_used,omitempty"`
	MaxSteps           int                       `json:"max_steps,omitempty"`
	ExecCount          int                       `json:"exec_count,omitempty"`
	EvidenceExecIDs    []string                  `json:"evidence_exec_ids,omitempty"`
	SuggestedActions   []SubagentSuggestedAction `json:"suggested_actions,omitempty"`
	TokenUsage         *SubagentTokenUsage       `json:"token_usage,omitempty"`
	DurationMS         int64                     `json:"duration_ms,omitempty"`
	LogInspect         *LogInspectEventMeta      `json:"log_inspect,omitempty"`
	Error              string                    `json:"error,omitempty"`
}

func marshalToolMessageMeta(toolCallID, name string) string {
	raw, err := json.Marshal(toolMessageMeta{
		ToolCallID: toolCallID,
		Name:       name,
	})
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func marshalSkillToolMessageMeta(toolCallID, name string, meta *skillToolMeta) string {
	if meta == nil {
		return marshalToolMessageMeta(toolCallID, name)
	}
	raw, err := json.Marshal(toolMessageMeta{
		ToolCallID:         toolCallID,
		Name:               name,
		SkillSlug:          meta.Slug,
		SkillName:          meta.Name,
		SkillContentSHA256: meta.ContentSHA256,
		AlreadyLoaded:      meta.AlreadyLoaded,
	})
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func marshalSubagentToolMessageMeta(toolCallID, name string, meta *subagentToolMeta) string {
	if meta == nil {
		return marshalToolMessageMeta(toolCallID, name)
	}
	raw, err := json.Marshal(toolMessageMeta{
		ToolCallID:       toolCallID,
		Name:             name,
		ToolName:         name,
		TriageID:         meta.TriageID,
		Status:           meta.Status,
		Objective:        meta.Objective,
		NodeIDs:          meta.NodeIDs,
		SkillSlugs:       meta.SkillSlugs,
		StepsUsed:        meta.StepsUsed,
		MaxSteps:         meta.MaxSteps,
		ExecCount:        meta.ExecCount,
		EvidenceExecIDs:  meta.EvidenceExecIDs,
		SuggestedActions: meta.SuggestedActions,
		TokenUsage:       meta.TokenUsage,
		DurationMS:       meta.DurationMS,
		Error:            meta.Error,
	})
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func marshalLogInspectToolMessageMeta(toolCallID, name string, meta *logInspectToolMeta) string {
	if meta == nil {
		return marshalToolMessageMeta(toolCallID, name)
	}
	raw, err := json.Marshal(toolMessageMeta{
		ToolCallID: toolCallID,
		Name:       name,
		ToolName:   name,
		DurationMS: meta.DurationMS,
		LogInspect: meta.toEventMeta(),
		Error:      meta.Error,
	})
	if err != nil {
		return "{}"
	}
	return string(raw)
}
