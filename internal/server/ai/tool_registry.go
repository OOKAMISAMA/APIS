package ai

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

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
type ToolRegistry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewToolRegistry constructs an empty ToolRegistry and registers any provided tools.
func NewToolRegistry(tools ...Tool) (*ToolRegistry, error) {
	r := &ToolRegistry{
		tools: make(map[string]Tool, len(tools)),
	}
	for _, t := range tools {
		if err := r.Register(t); err != nil {
			return nil, err
		}
	}
	return r, nil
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
		call.EventSink,
	)
	return ToolExecutionOutcome{
		Text:    text,
		IsError: isErr,
	}, nil
}
