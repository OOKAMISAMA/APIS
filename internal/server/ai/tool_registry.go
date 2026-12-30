package ai

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// ToolCallContext carries the scoped runtime context for a single tool invocation
// executed within an Orchestrator ReAct turn.
type ToolCallContext struct {
	SessionID      string
	AssistantMsgID string
	ToolCallID     string
	ToolName       string
	RawArguments   string
	ScopedNodes    map[string]*store.Node
	EventSink      func(Event)

	// run holds the orchestrator-internal session run handle (used by native tools
	// such as execute_command for approval-scoped cache warming and task tracking).
	run *activeSessionRun

	// resolved carries the parent turn's already-resolved primary LLM client and
	// model metadata so spawn_readonly_subagent strictly reuses the parent model.
	resolved resolvedLLM
}

type skillToolMeta struct {
	Slug          string
	Name          string
	ContentSHA256 string
	AlreadyLoaded bool
}

type subagentToolMeta struct {
	TriageID         string
	Status           string
	Objective        string
	NodeIDs          []string
	SkillSlugs       []string
	StepsUsed        int
	MaxSteps         int
	ExecCount        int
	EvidenceExecIDs  []string
	SuggestedActions []SubagentSuggestedAction
	TokenUsage       *SubagentTokenUsage
	DurationMS       int64
	Error            string
}

type logInspectToolMeta struct {
	AttachmentID    string
	Filename        string
	Action          string
	Query           string
	FixedString     bool
	CaseInsensitive bool
	StartLine       int
	EndLine         int
	TotalLines      int
	MatchCount      int
	ReturnedLines   int
	Truncated       bool
	DurationMS      int64
	Error           string
}

func (m *logInspectToolMeta) toEventMeta() *LogInspectEventMeta {
	if m == nil {
		return nil
	}
	return &LogInspectEventMeta{
		AttachmentID:    m.AttachmentID,
		Filename:        m.Filename,
		Action:          m.Action,
		Query:           m.Query,
		FixedString:     m.FixedString,
		CaseInsensitive: m.CaseInsensitive,
		StartLine:       m.StartLine,
		EndLine:         m.EndLine,
		TotalLines:      m.TotalLines,
		MatchCount:      m.MatchCount,
		ReturnedLines:   m.ReturnedLines,
		Truncated:       m.Truncated,
		DurationMS:      m.DurationMS,
	}
}

// ToolExecutionOutcome holds the textual tool result returned to the LLM and
// whether the tool call ended in an error state.
type ToolExecutionOutcome struct {
	Text    string
	IsError bool

	skillMeta      *skillToolMeta
	subagentMeta   *subagentToolMeta
	logInspectMeta *logInspectToolMeta
}

// Tool defines a pluggable LLM tool registered with ToolRegistry.
type Tool interface {
	Name() string
	Definition() wire.ToolDefinition
	Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error)
}

// ToolRegistry maintains registered LLM tools and guarantees deterministic
// ASCII-sorted tool definitions so KV-cache prompt prefixes remain byte-stable.
// It also serves as the unified telemetry collection point for non-Shell built-in
// tools while explicitly skipping Shell execution tools to prevent double counting.
type ToolRegistry struct {
	mu            sync.RWMutex
	tools         map[string]Tool
	toolUsageSink usage.ToolUsageSink
	nowFn         func() time.Time
}

// NewToolRegistry constructs an empty ToolRegistry and registers any provided tools.
func NewToolRegistry(tools ...Tool) (*ToolRegistry, error) {
	r := &ToolRegistry{
		tools: make(map[string]Tool, len(tools)),
		nowFn: func() time.Time { return time.Now().UTC() },
	}
	for _, t := range tools {
		if err := r.Register(t); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// SetToolUsageSink configures the optional asynchronous telemetry sink for
// non-Shell built-in tool executions. Passing nil disables recording.
func (r *ToolRegistry) SetToolUsageSink(sink usage.ToolUsageSink) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.toolUsageSink = sink
	r.mu.Unlock()
}

// SetNowFn overrides the clock used for tool duration and event timestamps.
func (r *ToolRegistry) SetNowFn(nowFn func() time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if nowFn == nil {
		r.nowFn = func() time.Time { return time.Now().UTC() }
	} else {
		r.nowFn = nowFn
	}
	r.mu.Unlock()
}

func (r *ToolRegistry) getToolUsageSinkAndNow() (usage.ToolUsageSink, func() time.Time) {
	if r == nil {
		return nil, func() time.Time { return time.Now().UTC() }
	}
	r.mu.RLock()
	sink := r.toolUsageSink
	nowFn := r.nowFn
	r.mu.RUnlock()
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return sink, nowFn
}

// Execute looks up tool name in the registry and executes it through the unified
// telemetry-instrumented execution path. Shell execution tools are explicitly
// skipped from ToolRegistry recording to prevent double-counting.
func (r *ToolRegistry) Execute(ctx context.Context, name string, call ToolCallContext) (ToolExecutionOutcome, error) {
	tool, ok := r.Lookup(name)
	if !ok {
		return ToolExecutionOutcome{IsError: true}, fmt.Errorf("execute tool %q: tool not registered: %w", name, ErrInvalidConfig)
	}
	if strings.TrimSpace(call.ToolName) == "" {
		call.ToolName = tool.Name()
	}
	return r.ExecuteTool(ctx, tool, call)
}

// ExecuteTool runs a resolved Tool and emits a non-blocking ToolUsageEvent for
// non-Shell built-in tools. Shell execution tools (execute_command, run_command,
// exec_command) are explicitly skipped so shell commands are never double-counted.
func (r *ToolRegistry) ExecuteTool(ctx context.Context, tool Tool, call ToolCallContext) (ToolExecutionOutcome, error) {
	if tool == nil {
		return ToolExecutionOutcome{IsError: true}, fmt.Errorf("execute tool: nil tool: %w", ErrInvalidConfig)
	}
	toolName := strings.TrimSpace(call.ToolName)
	if toolName == "" {
		toolName = strings.TrimSpace(tool.Name())
	}

	// Anti-double-counting redline: Shell execution tools are recorded exclusively
	// at the shell execution convergence point (execbus / executeCommandToolCall).
	if isShellExecToolName(toolName) {
		return tool.Execute(ctx, call)
	}

	sink, nowFn := r.getToolUsageSinkAndNow()
	start := nowFn().UTC()
	outcome, err := tool.Execute(ctx, call)
	if sink != nil {
		end := nowFn().UTC()
		durationMS := end.Sub(start).Milliseconds()
		if durationMS < 0 {
			durationMS = 0
		}
		status, errCode := classifyRegistryToolOutcome(ctx, outcome, err)
		sink.Record(store.ToolUsageEvent{
			OccurredAt:   end.UnixMilli(),
			DayUTC:       end.Format("2006-01-02"),
			SessionID:    strings.TrimSpace(call.SessionID),
			Origin:       resolveRegistryToolOrigin(ctx),
			ToolCategory: classifyRegistryToolCategory(toolName),
			ToolName:     toolName,
			GuardTier:    store.ToolGuardTierNone,
			Decision:     store.ToolDecisionDirect,
			Status:       status,
			ErrorCode:    errCode,
			DurationMS:   durationMS,
		})
	}
	return outcome, err
}

func isShellExecToolName(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case ExecuteCommandToolName, "run_command", "exec_command":
		return true
	default:
		return false
	}
}

func classifyRegistryToolCategory(toolName string) string {
	name := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case name == InspectLogAttachmentToolName || strings.HasPrefix(name, "inspect_log") || strings.HasPrefix(name, "log_inspect"):
		return store.ToolCategoryLogInspect
	case name == LoadSkillToolName || strings.HasPrefix(name, "skill_"):
		return store.ToolCategorySkill
	case name == SpawnReadonlySubagentToolName || name == "subagent_triage" || strings.HasPrefix(name, "subagent_"):
		return store.ToolCategorySubagent
	default:
		return store.ToolCategoryOther
	}
}

func resolveRegistryToolOrigin(ctx context.Context) string {
	attr := usage.AttributionFromContext(ctx)
	switch attr.Purpose {
	case store.UsagePurposeCron:
		return store.ToolUsageOriginCron
	case store.UsagePurposeTriageSubagent, store.UsagePurposeTriageExternal:
		return store.ToolUsageOriginTriage
	default:
		return store.ToolUsageOriginWeb
	}
}

func classifyRegistryToolOutcome(ctx context.Context, outcome ToolExecutionOutcome, err error) (status, errorCode string) {
	if err == nil && !outcome.IsError {
		return store.ToolStatusOK, ""
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return store.ToolStatusTimeout, store.ToolErrorCodeTimeout
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrAborted) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return store.ToolStatusCanceled, store.ToolErrorCodeCanceled
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidConfig), errors.Is(err, ErrInvalidApproval):
			return store.ToolStatusError, store.ToolErrorCodeInvalidInput
		case errors.Is(err, ErrAttachmentNotFound), errors.Is(err, ErrSessionNotFound), errors.Is(err, store.ErrNotFound):
			return store.ToolStatusError, store.ToolErrorCodeNotFound
		case errors.Is(err, ErrSubagentScopeForbidden), errors.Is(err, ErrNodeRemovedFromScope), errors.Is(err, ErrSubagentDisabled), errors.Is(err, store.ErrScopeForbidden):
			return store.ToolStatusError, store.ToolErrorCodePermissionDenied
		default:
			return store.ToolStatusError, store.ToolErrorCodeToolInternal
		}
	}
	if outcome.subagentMeta != nil {
		switch strings.ToLower(strings.TrimSpace(outcome.subagentMeta.Status)) {
		case "canceled", "cancelled":
			return store.ToolStatusCanceled, store.ToolErrorCodeCanceled
		case "timeout":
			return store.ToolStatusTimeout, store.ToolErrorCodeTimeout
		}
	}
	return store.ToolStatusError, store.ToolErrorCodeToolInternal
}

// Register adds tool to the registry. Nil tools, empty names, or duplicate names
// are rejected with ErrInvalidConfig.
func (r *ToolRegistry) Register(tool Tool) error {
	if r == nil {
		return fmt.Errorf("register tool: nil registry: %w", ErrInvalidConfig)
	}
	if tool == nil {
		return fmt.Errorf("register tool: nil tool: %w", ErrInvalidConfig)
	}
	name := strings.TrimSpace(tool.Name())
	if name == "" {
		return fmt.Errorf("register tool: empty tool name: %w", ErrInvalidConfig)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = make(map[string]Tool)
	}
	if _, exists := r.tools[name]; exists {
		return fmt.Errorf("register tool %q: duplicate tool name: %w", name, ErrInvalidConfig)
	}
	r.tools[name] = tool
	return nil
}

// Lookup retrieves a registered tool by exact name.
func (r *ToolRegistry) Lookup(name string) (Tool, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	return t, ok
}

// LookupFiltered retrieves a registered tool by exact name only when allow is
// nil or allow(name) returns true.
func (r *ToolRegistry) LookupFiltered(name string, allow func(name string) bool) (Tool, bool) {
	if allow != nil && !allow(name) {
		return nil, false
	}
	return r.Lookup(name)
}

// Names returns all registered tool names sorted in strict ASCII lexicographical order.
func (r *ToolRegistry) Names() []string {
	return r.NamesFiltered(nil)
}

// NamesFiltered returns registered tool names matching allow (or all names if
// allow is nil), sorted in strict ASCII lexicographical order.
func (r *ToolRegistry) NamesFiltered(allow func(name string) bool) []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		if allow != nil && !allow(name) {
			continue
		}
		names = append(names, name)
	}
	r.mu.RUnlock()

	slices.Sort(names)
	return names
}

// Definitions returns all registered wire.ToolDefinition schemas strictly sorted
// by Name() in ASCII lexicographical order to guarantee byte-identical prompt
// prefixes across turns and server restarts.
func (r *ToolRegistry) Definitions() []wire.ToolDefinition {
	return r.DefinitionsFiltered(nil)
}

// DefinitionsFiltered returns registered wire.ToolDefinition schemas matching
// allow (or all definitions if allow is nil), strictly sorted by Name() in
// ASCII lexicographical order.
func (r *ToolRegistry) DefinitionsFiltered(allow func(name string) bool) []wire.ToolDefinition {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	if len(r.tools) == 0 {
		r.mu.RUnlock()
		return nil
	}
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		if allow != nil && !allow(name) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	defs := make([]wire.ToolDefinition, 0, len(names))
	for _, name := range names {
		defs = append(defs, r.tools[name].Definition())
	}
	r.mu.RUnlock()
	return defs
}

// executeCommandTool wraps the Orchestrator's built-in execute_command pipeline
// behind the Tool interface with 100% behavior equivalence.
type executeCommandTool struct {
	orch *Orchestrator
}

var _ Tool = (*executeCommandTool)(nil)

func newExecuteCommandTool(orch *Orchestrator) Tool {
	return &executeCommandTool{orch: orch}
}

func (t *executeCommandTool) Name() string {
	return ExecuteCommandToolName
}

func (t *executeCommandTool) Definition() wire.ToolDefinition {
	return ExecuteCommandToolUnified()
}

func (t *executeCommandTool) Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
	tc := ToolCall{
		ID:   call.ToolCallID,
		Type: "function",
		Function: FunctionCall{
			Name:      call.ToolName,
			Arguments: call.RawArguments,
		},
	}
	text, isErr := t.orch.executeCommandToolCall(
		ctx,
		call.run,
		call.SessionID,
		call.AssistantMsgID,
		tc,
		call.ScopedNodes,
		call.resolved,
		call.EventSink,
	)
	return ToolExecutionOutcome{
		Text:    text,
		IsError: isErr,
	}, nil
}
