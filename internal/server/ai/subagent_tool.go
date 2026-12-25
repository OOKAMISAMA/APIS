package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/skills"
)

const (
	// SubagentMinNodes and SubagentMaxNodes bound node_ids per spawn_readonly_subagent call.
	SubagentMinNodes = 1
	SubagentMaxNodes = 5

	// SubagentMaxSkillSlugs bounds optional preloaded Ops Skills per subagent call.
	SubagentMaxSkillSlugs = 3

	// SubagentMinObjectiveRunes and SubagentMaxObjectiveRunes bound objective length in runes.
	SubagentMinObjectiveRunes = 1
	SubagentMaxObjectiveRunes = 500

	// SubagentDefaultMaxSteps, SubagentMinMaxSteps, and SubagentMaxMaxSteps bound max_steps.
	SubagentDefaultMaxSteps = 6
	SubagentMinMaxSteps     = 1
	SubagentMaxMaxSteps     = 10

	// SubagentMaxSummaryBytes caps returned subagent summary_markdown at 8 KiB on UTF-8 boundaries.
	SubagentMaxSummaryBytes = 8 * 1024
)

// Exported sentinel errors for SubagentRunner implementations and callers.
var (
	ErrSubagentConcurrencyLimit  = errors.New("ai: subagent concurrency limit exceeded")
	ErrSubagentSkillNotAvailable = errors.New("ai: requested ops skill does not exist or is disabled")
	ErrSubagentScopeForbidden    = errors.New("ai: subagent target node is outside session scope")
	ErrSubagentDisabled          = errors.New("ai: subagent tool is disabled for this session")
	ErrSubagentUnavailable       = errors.New("ai: subagent runner is not configured")
)

// SubagentSuggestedAction describes a read-only recommended remediation action
// returned by a subagent triage run. Suggested actions are NEVER executed automatically.
type SubagentSuggestedAction struct {
	NodeID   string `json:"node_id"`
	Command  string `json:"command"`
	Reason   string `json:"reason"`
	RiskHint string `json:"risk_hint,omitempty"`
}

// SubagentTokenUsage reports token usage accumulated across a subagent run.
type SubagentTokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
}

// SubagentLLMOverride passes the parent session's already-resolved primary LLM
// client and metadata so the subagent strictly reuses the parent's model.
type SubagentLLMOverride struct {
	Client      wire.LLMClient
	ProviderID  string
	ModelID     string
	Temperature *float64
}

// SubagentProgress reports real-time execution progress emitted as SSE subagent.progress.
type SubagentProgress struct {
	SessionID      string `json:"session_id,omitempty"`
	ToolCallID     string `json:"tool_call_id,omitempty"`
	TriageID       string `json:"triage_id"`
	Status         string `json:"status"`
	StepsUsed      int    `json:"steps_used"`
	MaxSteps       int    `json:"max_steps"`
	ExecCount      int    `json:"exec_count"`
	LatestNodeID   string `json:"latest_node_id,omitempty"`
	LatestCommand  string `json:"latest_command,omitempty"`
	DurationMS     int64  `json:"duration_ms"`
	SummaryPreview string `json:"summary_preview,omitempty"`
}

// SubagentScopeChecker performs live hot scope verification for nodeID right
// before each subagent command evaluation/dispatch.
type SubagentScopeChecker func(ctx context.Context, nodeID string) error

// SubagentDispatchGate atomically wraps final live session-scope membership
// verification and hub.DispatchCommand enqueue under the per-session R-09
// read barrier (scopeMu.RLock), preventing TOCTOU dispatches after node removal.
type SubagentDispatchGate func(ctx context.Context, nodeID string, dispatch func() error) error

// SubagentRunRequest configures a Workbench L1 read-only subagent execution.
// By design it carries NO auto_mode_until or L2/L3 approval fields.
type SubagentRunRequest struct {
	ParentSessionID  string
	ParentToolCallID string
	NodeIDs          []string
	SkillSlugs       []string
	Objective        string
	MaxSteps         int
	TimeoutSec       int
	ScopeChecker     SubagentScopeChecker
	DispatchGate     SubagentDispatchGate
	LLM              *SubagentLLMOverride
	OnProgress       func(SubagentProgress)
	OnRunStarted     func(triageID string)
}

// SubagentRunResult holds the structured diagnosis and audit references returned
// by a completed, partial, failed, or canceled subagent run.
type SubagentRunResult struct {
	TriageID         string                    `json:"triage_id"`
	Status           string                    `json:"status"`
	StepsUsed        int                       `json:"steps_used"`
	MaxSteps         int                       `json:"max_steps"`
	ExecCount        int                       `json:"exec_count"`
	EvidenceExecIDs  []string                  `json:"evidence_exec_ids"`
	SummaryMarkdown  string                    `json:"summary_markdown"`
	SuggestedActions []SubagentSuggestedAction `json:"suggested_actions"`
	Usage            SubagentTokenUsage        `json:"token_usage"`
	ProviderID       string                    `json:"provider_id,omitempty"`
	ModelID          string                    `json:"model_id,omitempty"`
	DurationMS       int64                     `json:"duration_ms"`
	ErrorMessage     string                    `json:"error_message,omitempty"`
}

// SubagentRunner abstracts the headless L1 read-only triage engine (adapted from
// *triage.Engine in upper layers) without introducing a circular import on
// internal/server/triage.
type SubagentRunner interface {
	RunSubagent(ctx context.Context, req SubagentRunRequest) (*SubagentRunResult, error)
}

// SpawnSubagentArgs holds the strictly validated arguments for spawn_readonly_subagent.
type SpawnSubagentArgs struct {
	NodeIDs    []string `json:"node_ids"`
	Objective  string   `json:"objective"`
	SkillSlugs []string `json:"skill_slugs,omitempty"`
	MaxSteps   int      `json:"max_steps,omitempty"`
}

// spawnReadonlySubagentSchemaBytes is a pre-encoded immutable JSON Schema for
// spawn_readonly_subagent so every Wire driver serializes identical bytes with
// zero map-iteration drift.
var spawnReadonlySubagentSchemaBytes = json.RawMessage(`{"type":"object","properties":{"node_ids":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":5,"description":"要并行只读取证的目标节点 ID 列表，必须是当前会话作用域内节点的子集"},"objective":{"type":"string","description":"本次只读取证的具体目标（1-500 字符），例如排查指定服务日志、端口监听与负载瓶颈"},"skill_slugs":{"type":"array","items":{"type":"string"},"maxItems":3,"description":"可选，预加载最多 3 个已启用的 Ops Skills slug"},"max_steps":{"type":"integer","minimum":1,"maximum":10,"description":"可选，子代理最大推理步数，默认 6"}},"required":["node_ids","objective"],"additionalProperties":false}`)

// SpawnReadonlySubagentToolUnified returns the protocol-agnostic
// spawn_readonly_subagent tool definition consumed by all 5 Wire drivers.
func SpawnReadonlySubagentToolUnified() wire.ToolDefinition {
	return wire.ToolDefinition{
		Name:        SpawnReadonlySubagentToolName,
		Description: "启动受控 L1 只读取证子代理，对当前会话作用域内的 1..5 台节点并行采集日志与诊断信息，并返回精炼的结构化排障摘要与只读建议（绝不执行任何 L2/L3 变更）。",
		Parameters:  spawnReadonlySubagentSchemaBytes,
	}
}

// ParseSpawnSubagentArgs strictly decodes and validates spawn_readonly_subagent
// JSON arguments enforcing required fields, bounds, and additionalProperties: false.
func ParseSpawnSubagentArgs(raw string) (SpawnSubagentArgs, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return SpawnSubagentArgs{}, fmt.Errorf("empty spawn_readonly_subagent arguments: %w", ErrInvalidConfig)
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	var rawObj map[string]json.RawMessage
	if err := dec.Decode(&rawObj); err != nil {
		return SpawnSubagentArgs{}, fmt.Errorf("decode spawn_readonly_subagent arguments: %w", ErrInvalidConfig)
	}
	if rawObj == nil {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent arguments must be a JSON object: %w", ErrInvalidConfig)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent arguments contain trailing data: %w", ErrInvalidConfig)
	}

	for k := range rawObj {
		switch k {
		case "node_ids", "objective", "skill_slugs", "max_steps":
		default:
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent unexpected argument %q (additionalProperties is false): %w", k, ErrInvalidConfig)
		}
	}

	// 1. node_ids (required, 1..5 non-empty strings)
	rawNodeIDs, hasNodeIDs := rawObj["node_ids"]
	if !hasNodeIDs {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent missing required field \"node_ids\": %w", ErrInvalidConfig)
	}
	nodeIDsToken := bytes.TrimSpace(rawNodeIDs)
	if len(nodeIDsToken) == 0 || nodeIDsToken[0] != '[' {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent field \"node_ids\" must be a string array: %w", ErrInvalidConfig)
	}
	var rawNodes []json.RawMessage
	if err := json.Unmarshal(nodeIDsToken, &rawNodes); err != nil {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid \"node_ids\" array: %w", ErrInvalidConfig)
	}
	if len(rawNodes) < SubagentMinNodes || len(rawNodes) > SubagentMaxNodes {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"node_ids\" length must be %d..%d: %w", SubagentMinNodes, SubagentMaxNodes, ErrInvalidConfig)
	}
	nodeIDs := make([]string, 0, len(rawNodes))
	seenNodes := make(map[string]struct{}, len(rawNodes))
	for _, elem := range rawNodes {
		tok := bytes.TrimSpace(elem)
		if len(tok) == 0 || tok[0] != '"' {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"node_ids\" elements must be strings: %w", ErrInvalidConfig)
		}
		var s string
		if err := json.Unmarshal(tok, &s); err != nil {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid \"node_ids\" string element: %w", ErrInvalidConfig)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"node_ids\" contains empty node_id: %w", ErrInvalidConfig)
		}
		if _, dup := seenNodes[s]; dup {
			continue
		}
		seenNodes[s] = struct{}{}
		nodeIDs = append(nodeIDs, s)
	}
	if len(nodeIDs) < SubagentMinNodes || len(nodeIDs) > SubagentMaxNodes {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent unique \"node_ids\" length must be %d..%d: %w", SubagentMinNodes, SubagentMaxNodes, ErrInvalidConfig)
	}

	// 2. objective (required, 1..500 runes, no NUL or disallowed control chars)
	rawObjective, hasObjective := rawObj["objective"]
	if !hasObjective {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent missing required field \"objective\": %w", ErrInvalidConfig)
	}
	objToken := bytes.TrimSpace(rawObjective)
	if len(objToken) == 0 || objToken[0] != '"' {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent field \"objective\" must be a string: %w", ErrInvalidConfig)
	}
	var objective string
	if err := json.Unmarshal(objToken, &objective); err != nil {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid \"objective\" string: %w", ErrInvalidConfig)
	}
	objective = strings.TrimSpace(objective)
	objRunes := utf8.RuneCountInString(objective)
	if objRunes < SubagentMinObjectiveRunes || objRunes > SubagentMaxObjectiveRunes {
		return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"objective\" must be %d..%d runes: %w", SubagentMinObjectiveRunes, SubagentMaxObjectiveRunes, ErrInvalidConfig)
	}
	for _, r := range objective {
		if r == 0 || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"objective\" contains forbidden control character: %w", ErrInvalidConfig)
		}
	}

	// 3. skill_slugs (optional, 0..3 valid slugs)
	var skillSlugs []string
	if rawSlugsField, hasSlugs := rawObj["skill_slugs"]; hasSlugs {
		slugsToken := bytes.TrimSpace(rawSlugsField)
		if len(slugsToken) == 0 || slugsToken[0] != '[' {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent field \"skill_slugs\" must be a string array: %w", ErrInvalidConfig)
		}
		var rawSlugs []json.RawMessage
		if err := json.Unmarshal(slugsToken, &rawSlugs); err != nil {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid \"skill_slugs\" array: %w", ErrInvalidConfig)
		}
		if len(rawSlugs) > SubagentMaxSkillSlugs {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"skill_slugs\" exceeds maximum %d: %w", SubagentMaxSkillSlugs, ErrInvalidConfig)
		}
		seenSlugs := make(map[string]struct{}, len(rawSlugs))
		for _, elem := range rawSlugs {
			tok := bytes.TrimSpace(elem)
			if len(tok) == 0 || tok[0] != '"' {
				return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"skill_slugs\" elements must be strings: %w", ErrInvalidConfig)
			}
			var slug string
			if err := json.Unmarshal(tok, &slug); err != nil {
				return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid \"skill_slugs\" element: %w", ErrInvalidConfig)
			}
			slug = strings.TrimSpace(slug)
			if err := skills.ValidateSlug(slug); err != nil {
				return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid skill slug %q: %w", slug, ErrInvalidConfig)
			}
			if _, dup := seenSlugs[slug]; dup {
				continue
			}
			seenSlugs[slug] = struct{}{}
			skillSlugs = append(skillSlugs, slug)
		}
	}

	// 4. max_steps (optional integer 1..10, default 6)
	maxSteps := SubagentDefaultMaxSteps
	if rawMaxSteps, hasMaxSteps := rawObj["max_steps"]; hasMaxSteps {
		tok := bytes.TrimSpace(rawMaxSteps)
		if len(tok) == 0 || bytes.ContainsAny(tok, ".eE\"truefalsn[{") {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent field \"max_steps\" must be an integer: %w", ErrInvalidConfig)
		}
		var parsed int
		if err := json.Unmarshal(tok, &parsed); err != nil {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent invalid \"max_steps\" integer: %w", ErrInvalidConfig)
		}
		if parsed < SubagentMinMaxSteps || parsed > SubagentMaxMaxSteps {
			return SpawnSubagentArgs{}, fmt.Errorf("spawn_readonly_subagent \"max_steps\" must be %d..%d: %w", SubagentMinMaxSteps, SubagentMaxMaxSteps, ErrInvalidConfig)
		}
		maxSteps = parsed
	}

	return SpawnSubagentArgs{
		NodeIDs:    nodeIDs,
		Objective:  objective,
		SkillSlugs: skillSlugs,
		MaxSteps:   maxSteps,
	}, nil
}

// FormatSubagentReport wraps a SubagentRunResult inside an isolated
// `<subagent_report>` envelope after normalizing line endings, enforcing 8 KiB
// UTF-8 safe truncation on summary_markdown, and performing original-string
// byte-scanning tag breakout sanitization (immune to Unicode variable-length
// case folding such as U+023A / U+212A).
func FormatSubagentReport(res *SubagentRunResult) string {
	if res == nil {
		return "<subagent_report triage_id=\"\" status=\"failed\" steps=\"0/0\">\n子代理返回空结果。\n</subagent_report>"
	}

	var inner strings.Builder
	summary, _ := TruncateUTF8(strings.TrimSpace(res.SummaryMarkdown), SubagentMaxSummaryBytes)
	if summary == "" && strings.TrimSpace(res.ErrorMessage) != "" {
		summary = "执行异常：" + strings.TrimSpace(res.ErrorMessage)
	}
	if summary == "" {
		summary = "子代理未生成额外摘要。"
	}
	inner.WriteString(summary)

	if len(res.EvidenceExecIDs) > 0 {
		inner.WriteString("\n\n### 证据索引 (evidence_exec_ids)\n")
		for _, id := range res.EvidenceExecIDs {
			cleanID := strings.TrimSpace(id)
			if cleanID == "" {
				continue
			}
			inner.WriteString("- `")
			inner.WriteString(cleanID)
			inner.WriteString("`\n")
		}
	}

	if len(res.SuggestedActions) > 0 {
		inner.WriteString("\n### 只读建议修复操作 (suggested_actions，未自动执行)\n")
		for _, act := range res.SuggestedActions {
			inner.WriteString("- 节点 `")
			inner.WriteString(act.NodeID)
			inner.WriteString("` | `")
			inner.WriteString(act.Command)
			inner.WriteString("`")
			if strings.TrimSpace(act.RiskHint) != "" {
				inner.WriteString(" [")
				inner.WriteString(strings.TrimSpace(act.RiskHint))
				inner.WriteString("]")
			}
			if strings.TrimSpace(act.Reason) != "" {
				inner.WriteString(" — ")
				inner.WriteString(strings.TrimSpace(act.Reason))
			}
			inner.WriteByte('\n')
		}
	}

	normalizedInner := skills.NormalizeLineEndings(strings.TrimSpace(inner.String()))
	safeInner := SanitizeTagBreakout(normalizedInner, "subagent_report")
	status := strings.TrimSpace(res.Status)
	if status == "" {
		status = "completed"
	}
	return fmt.Sprintf(
		"<subagent_report triage_id=\"%s\" status=\"%s\" steps=\"%d/%d\">\n%s\n</subagent_report>",
		xmlAttrEscaper.Replace(res.TriageID),
		xmlAttrEscaper.Replace(status),
		res.StepsUsed,
		res.MaxSteps,
		safeInner,
	)
}

type subagentErrorPayload struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Note   string `json:"note"`
}

func marshalSubagentJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return `{"status":"error","error":"MARSHAL_FAILED","note":"内部序列化失败"}`
	}
	return string(raw)
}

type subagentTool struct {
	orch *Orchestrator
}

var _ Tool = (*subagentTool)(nil)

func newSubagentTool(orch *Orchestrator) Tool {
	return &subagentTool{orch: orch}
}

func (t *subagentTool) Name() string {
	return SpawnReadonlySubagentToolName
}

func (t *subagentTool) Definition() wire.ToolDefinition {
	return SpawnReadonlySubagentToolUnified()
}

func (t *subagentTool) Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
	if ctx.Err() != nil {
		return ToolExecutionOutcome{Text: "子代理排障已取消。", IsError: true}, ctx.Err()
	}

	failOutcome := func(errCode, note string, args *SpawnSubagentArgs) ToolExecutionOutcome {
		text := marshalSubagentJSON(subagentErrorPayload{
			Status: "error",
			Error:  errCode,
			Note:   note,
		})
		meta := &subagentToolMeta{
			Status: "failed",
			Error:  errCode,
		}
		if args != nil {
			meta.Objective = args.Objective
			meta.NodeIDs = args.NodeIDs
			meta.SkillSlugs = args.SkillSlugs
			meta.MaxSteps = args.MaxSteps
		}
		if t.orch != nil {
			t.orch.emit(call.EventSink, Event{
				Type:       EventToolResult,
				SessionID:  call.SessionID,
				MessageID:  call.AssistantMsgID,
				ToolCallID: call.ToolCallID,
				ToolName:   SpawnReadonlySubagentToolName,
				Status:     "error",
				Error:      errCode,
				Timestamp:  t.orch.now(),
			})
		}
		return ToolExecutionOutcome{
			Text:         text,
			IsError:      true,
			subagentMeta: meta,
		}
	}

	if t.orch == nil || t.orch.subagentRunner == nil || t.orch.store == nil || t.orch.store.Sessions() == nil {
		return failOutcome("SUBAGENT_UNAVAILABLE", "只读排障子代理服务当前不可用，请直接使用 execute_command 排查。", nil), nil
	}

	// Defense in depth: verify the session actually enabled SubagentToolEnabled
	// even if spawn_readonly_subagent is invoked directly through ToolRegistry.
	sessionID := strings.TrimSpace(call.SessionID)
	if sessionID == "" {
		return failOutcome("SUBAGENT_TOOL_DISABLED", "当前会话未启用只读排障子代理工具。", nil), nil
	}
	sess, err := t.orch.store.Sessions().GetByID(ctx, sessionID)
	if err != nil {
		if t.orch.logger != nil {
			t.orch.logger.Warn("spawn_readonly_subagent session gate check failed",
				slog.String("session_id", sessionID),
				slog.Any("err", err),
			)
		}
		return failOutcome("SUBAGENT_SESSION_CHECK_FAILED", "校验会话子代理启用状态失败，请直接使用 execute_command 排查。", nil), nil
	}
	if !ParsePromptSnapshotMeta(sess.PromptSnapshotMetaJSON).SubagentToolEnabled {
		return failOutcome("SUBAGENT_TOOL_DISABLED", "当前会话未启用只读排障子代理工具（老会话在上下文压缩前维持原工具集）。", nil), nil
	}

	args, err := ParseSpawnSubagentArgs(call.RawArguments)
	if err != nil {
		return failOutcome("INVALID_ARGUMENTS", "spawn_readonly_subagent 参数校验失败：需要 node_ids(1..5)、objective(1..500字)，可选 skill_slugs(0..3)、max_steps(1..10)，且不允许额外字段。", nil), nil
	}

	// Live hot scope checker (fast pre-check outside the dispatch barrier) and
	// atomic DispatchGate (holds per-session scopeMu.RLock across final live
	// membership verification and hub.DispatchCommand enqueue, aligning with R-09).
	scopeChecker := t.orch.makeSubagentScopeChecker(sessionID)
	dispatchGate := t.orch.makeSubagentDispatchGate(sessionID)

	// Upfront live subset verification before starting the subagent.
	for _, nid := range args.NodeIDs {
		if scopeErr := scopeChecker(ctx, nid); scopeErr != nil {
			return failOutcome(
				"SCOPE_FORBIDDEN",
				fmt.Sprintf("节点 %q 不在当前会话活跃作用域内，拒绝启动只读子代理。", nid),
				&args,
			), nil
		}
	}

	// Strictly reuse the parent session's already-resolved primary LLM Provider/Model.
	// Never introduce a separate model configuration and NEVER pass auto_mode_until.
	var llmOverride *SubagentLLMOverride
	if call.resolved.client != nil {
		provID := ""
		if call.resolved.provider != nil {
			provID = strings.TrimSpace(call.resolved.provider.ID)
		}
		llmOverride = &SubagentLLMOverride{
			Client:      call.resolved.client,
			ProviderID:  provID,
			ModelID:     call.resolved.modelID,
			Temperature: call.resolved.temperature,
		}
	}

	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()

	if call.run != nil {
		call.run.addSubagent(call.ToolCallID, subCancel)
		defer call.run.removeSubagent(call.ToolCallID)
	}

	var (
		triageIDMu          sync.Mutex
		capturedTriageID    string
		sawTerminalProgress atomic.Bool
	)
	recordTriageID := func(id string) {
		clean := strings.TrimSpace(id)
		if clean == "" {
			return
		}
		triageIDMu.Lock()
		if capturedTriageID == "" {
			capturedTriageID = clean
		}
		triageIDMu.Unlock()
		if call.run != nil {
			call.run.setSubagentTriageID(call.ToolCallID, clean)
		}
	}
	getCapturedTriageID := func() string {
		triageIDMu.Lock()
		defer triageIDMu.Unlock()
		return capturedTriageID
	}

	startedAt := t.orch.now()
	req := SubagentRunRequest{
		ParentSessionID:  sessionID,
		ParentToolCallID: call.ToolCallID,
		NodeIDs:          append([]string(nil), args.NodeIDs...),
		SkillSlugs:       append([]string(nil), args.SkillSlugs...),
		Objective:        args.Objective,
		MaxSteps:         args.MaxSteps,
		ScopeChecker:     scopeChecker,
		DispatchGate:     dispatchGate,
		LLM:              llmOverride,
		OnRunStarted: func(triageID string) {
			recordTriageID(triageID)
		},
		OnProgress: func(p SubagentProgress) {
			if p.TriageID != "" {
				recordTriageID(p.TriageID)
			}
			status := strings.TrimSpace(p.Status)
			if isTerminalSubagentStatus(status) {
				sawTerminalProgress.Store(true)
			}
			maxSteps := p.MaxSteps
			if maxSteps <= 0 {
				maxSteps = args.MaxSteps
			}
			t.orch.emit(call.EventSink, Event{
				Type:           EventSubagentProgress,
				SessionID:      sessionID,
				MessageID:      call.AssistantMsgID,
				ToolCallID:     call.ToolCallID,
				ToolName:       SpawnReadonlySubagentToolName,
				TriageID:       p.TriageID,
				Status:         status,
				StepsUsed:      p.StepsUsed,
				MaxSteps:       maxSteps,
				ExecCount:      p.ExecCount,
				LatestNodeID:   p.LatestNodeID,
				LatestCommand:  p.LatestCommand,
				DurationMS:     p.DurationMS,
				SummaryPreview: p.SummaryPreview,
				Timestamp:      t.orch.now(),
			})
		},
	}

	// Execute SubagentRunner strictly outside all orchestrator locks.
	res, runErr := t.orch.subagentRunner.RunSubagent(subCtx, req)

	// Parent session aborted -> propagate parent cancellation to runLoop.
	if ctx.Err() != nil {
		return ToolExecutionOutcome{Text: "子代理排障已取消（会话中止）。", IsError: true}, ctx.Err()
	}

	// Single-card cancellation via CancelTask while parent session stays alive.
	if runErr != nil && subCtx.Err() != nil {
		if res == nil {
			res = &SubagentRunResult{
				TriageID:     getCapturedTriageID(),
				Status:       "canceled",
				MaxSteps:     args.MaxSteps,
				DurationMS:   clampNonNegativeMS(t.orch.now().Sub(startedAt).Milliseconds()),
				ErrorMessage: "子代理排障已被人工中止",
			}
		}
		if res.Status == "" || res.Status == "running" {
			res.Status = "canceled"
		}
		runErr = nil
	}

	if runErr != nil {
		errCode, note := classifySubagentRunError(runErr)
		return failOutcome(errCode, note, &args), nil
	}

	if res == nil {
		return failOutcome("SUBAGENT_EMPTY_RESULT", "只读子代理未返回有效结果。", &args), nil
	}

	if res.TriageID == "" {
		res.TriageID = getCapturedTriageID()
	}
	if res.MaxSteps <= 0 {
		res.MaxSteps = args.MaxSteps
	}
	if res.Status == "" {
		res.Status = "completed"
	}
	if res.DurationMS <= 0 {
		res.DurationMS = clampNonNegativeMS(t.orch.now().Sub(startedAt).Milliseconds())
	}

	if !sawTerminalProgress.Load() {
		preview, _ := TruncateUTF8(strings.TrimSpace(res.SummaryMarkdown), 320)
		t.orch.emit(call.EventSink, Event{
			Type:           EventSubagentProgress,
			SessionID:      sessionID,
			MessageID:      call.AssistantMsgID,
			ToolCallID:     call.ToolCallID,
			ToolName:       SpawnReadonlySubagentToolName,
			TriageID:       res.TriageID,
			Status:         res.Status,
			StepsUsed:      res.StepsUsed,
			MaxSteps:       res.MaxSteps,
			ExecCount:      res.ExecCount,
			DurationMS:     res.DurationMS,
			SummaryPreview: preview,
			Timestamp:      t.orch.now(),
		})
	}

	reportText := FormatSubagentReport(res)
	isErr := res.Status == "failed" || res.Status == "canceled"

	var usagePtr *SubagentTokenUsage
	if res.Usage.PromptTokens > 0 || res.Usage.CompletionTokens > 0 || res.Usage.CachedTokens > 0 {
		u := res.Usage
		usagePtr = &u
	}

	t.orch.emit(call.EventSink, Event{
		Type:       EventToolResult,
		SessionID:  sessionID,
		MessageID:  call.AssistantMsgID,
		ToolCallID: call.ToolCallID,
		ToolName:   SpawnReadonlySubagentToolName,
		TriageID:   res.TriageID,
		Status:     res.Status,
		StepsUsed:  res.StepsUsed,
		MaxSteps:   res.MaxSteps,
		ExecCount:  res.ExecCount,
		DurationMS: res.DurationMS,
		Content:    reportText,
		Error:      res.ErrorMessage,
		Timestamp:  t.orch.now(),
	})

	return ToolExecutionOutcome{
		Text:    reportText,
		IsError: isErr,
		subagentMeta: &subagentToolMeta{
			TriageID:         res.TriageID,
			Status:           res.Status,
			Objective:        args.Objective,
			NodeIDs:          append([]string(nil), args.NodeIDs...),
			SkillSlugs:       append([]string(nil), args.SkillSlugs...),
			StepsUsed:        res.StepsUsed,
			MaxSteps:         res.MaxSteps,
			ExecCount:        res.ExecCount,
			EvidenceExecIDs:  append([]string(nil), res.EvidenceExecIDs...),
			SuggestedActions: append([]SubagentSuggestedAction(nil), res.SuggestedActions...),
			TokenUsage:       usagePtr,
			DurationMS:       res.DurationMS,
			Error:            res.ErrorMessage,
		},
	}, nil
}

func isTerminalSubagentStatus(status string) bool {
	switch status {
	case "completed", "partial", "failed", "canceled":
		return true
	default:
		return false
	}
}

func classifySubagentRunError(err error) (code string, note string) {
	switch {
	case errors.Is(err, ErrSubagentConcurrencyLimit):
		return "CONCURRENCY_LIMIT_EXCEEDED", "当前会话或服务并发子代理槽位已满，请等待在途子代理完成后重试或直接使用 execute_command。"
	case errors.Is(err, ErrSubagentSkillNotAvailable):
		return "SKILL_NOT_AVAILABLE", "指定的预加载 Ops Skill 不存在或未启用，请改用已启用技能或不指定 skill_slugs。"
	case errors.Is(err, ErrSubagentScopeForbidden) || errors.Is(err, ErrNodeRemovedFromScope):
		return "SCOPE_FORBIDDEN", "目标节点不在当前会话活跃作用域内，拒绝执行。"
	case errors.Is(err, ErrNoLLMClient):
		return "NO_LLM_PROVIDER", "当前未配置可用的主模型 Provider，无法启动只读子代理。"
	case errors.Is(err, ErrInvalidConfig):
		return "INVALID_ARGUMENTS", "子代理启动参数不合法，请检查入参后重试。"
	default:
		return "SUBAGENT_RUN_FAILED", "只读排障子代理执行失败，请重试或改用 execute_command 分步排查。"
	}
}
