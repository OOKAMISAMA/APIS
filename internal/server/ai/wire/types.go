// Package wire defines the protocol-agnostic LLM message model, streaming event
// contract, Wire Driver interface, deterministic transcript transformer, URL
// normalizer, RFC-compliant SSE decoder, and sanitized upstream API error parser.
//
// Package boundary rule: internal/server/ai/wire may only depend on the Go
// standard library, internal/server/store, and internal/server/ai/netguard.
// It must never import internal/server/ai.
package wire

import (
	"context"
	"net/http"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Canonical role identifiers for UnifiedMessage.
const (
	RoleSystem     = "system"
	RoleUser       = "user"
	RoleAssistant  = "assistant"
	RoleToolResult = "tool_result"
)

// BlockType identifies the kind of content carried by a ContentBlock.
type BlockType string

const (
	BlockTypeText       BlockType = "text"
	BlockTypeThinking   BlockType = "thinking"
	BlockTypeToolCall   BlockType = "tool_call"
	BlockTypeToolResult BlockType = "tool_result"
)

// ContentBlock is the ordered, protocol-agnostic content unit within a UnifiedMessage.
// Blocks preserve exact emission order across text, thinking/reasoning, tool calls,
// and tool results, along with provider-private replay signatures.
type ContentBlock struct {
	Type BlockType `json:"type"`

	// --- BlockTypeText ---
	Text string `json:"text,omitempty"`
	// TextSignature carries provider-private replay metadata for text blocks:
	//   - OpenAI Responses: {"v":1,"id":"msg_xxx","phase":"commentary|final_answer"}
	//   - Gemini: base64 thoughtSignature attached to a text part
	TextSignature string `json:"text_signature,omitempty"`

	// --- BlockTypeThinking ---
	Thinking string `json:"thinking,omitempty"`
	// Redacted indicates thinking content was encrypted/redacted by upstream safety policy
	// (e.g. Anthropic redacted_thinking); the opaque payload lives in ThinkingSignature
	// and must be replayed verbatim on same-origin turns.
	Redacted bool `json:"redacted,omitempty"`
	// ThinkingSignature carries provider-private replay metadata for thinking blocks:
	//   - Anthropic: accumulated signature_delta string or redacted_thinking.data
	//   - Gemini: base64 thoughtSignature on a thought=true part
	//   - OpenAI Responses / Codex: serialized ResponseReasoningItem JSON (including encrypted_content)
	//   - OpenAI Chat compatible gateways: original field name ("reasoning_content"|"reasoning"|"reasoning_text")
	//     or JSON-encoded reasoning_details
	ThinkingSignature string `json:"thinking_signature,omitempty"`

	// --- BlockTypeToolCall ---
	// ToolCallID is the unified tool call identifier (OpenAI Responses uses "{call_id}|{item_id}").
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
	// Arguments always stores a canonical JSON object string (e.g. `{"node_id":"...","command":"..."}`).
	Arguments string `json:"arguments,omitempty"`
	// ThoughtSignature carries the base64 thoughtSignature attached to Gemini functionCall parts
	// (required on multi-turn tool replay for Gemini 2.5/3+).
	ThoughtSignature string `json:"thought_signature,omitempty"`

	// --- BlockTypeToolResult ---
	ToolResultText string `json:"tool_result_text,omitempty"`
	IsError        bool   `json:"is_error,omitempty"`
}

// MessageOrigin identifies which provider, wire protocol, and model generated an
// assistant message so TransformMessages can decide whether private thinking blocks
// and replay signatures are safe to preserve.
type MessageOrigin struct {
	ProviderType store.ProviderType `json:"provider_type,omitempty"`
	WireAPI      store.WireAPI      `json:"wire_api,omitempty"`
	ModelID      string             `json:"model_id,omitempty"`
	ResponseID   string             `json:"response_id,omitempty"`
}

// UnifiedMessage is the single canonical conversation message representation shared
// across the orchestrator, transcript transformer, and all wire drivers.
type UnifiedMessage struct {
	Role   string         `json:"role"` // "system" | "user" | "assistant" | "tool_result"
	Blocks []ContentBlock `json:"blocks"`
	Origin *MessageOrigin `json:"origin,omitempty"` // populated for assistant messages only
}

// MessageBlocksEnvelope is the versioned persistence wrapper stored in messages.blocks_json.
type MessageBlocksEnvelope struct {
	Version int            `json:"v"`
	Origin  *MessageOrigin `json:"origin,omitempty"`
	Blocks  []ContentBlock `json:"blocks"`
}

// ThinkingLevel controls model reasoning intensity across providers that support it.
type ThinkingLevel string

const (
	ThinkingLevelOff     ThinkingLevel = "off"
	ThinkingLevelMinimal ThinkingLevel = "minimal"
	ThinkingLevelLow     ThinkingLevel = "low"
	ThinkingLevelMedium  ThinkingLevel = "medium"
	ThinkingLevelHigh    ThinkingLevel = "high"
	ThinkingLevelMax     ThinkingLevel = "max"
)

// IsValid reports whether l is an empty (unset) or recognized ThinkingLevel.
func (l ThinkingLevel) IsValid() bool {
	switch l {
	case "",
		ThinkingLevelOff,
		ThinkingLevelMinimal,
		ThinkingLevelLow,
		ThinkingLevelMedium,
		ThinkingLevelHigh,
		ThinkingLevelMax:
		return true
	default:
		return false
	}
}

// StopReason is the normalized terminal reason for a model generation turn.
type StopReason string

const (
	StopReasonStop    StopReason = "stop"
	StopReasonToolUse StopReason = "tool_use"
	StopReasonLength  StopReason = "length"
	StopReasonError   StopReason = "error"
	StopReasonAborted StopReason = "aborted"
)

// StreamEventType discriminates incremental events emitted during StreamChat.
type StreamEventType string

const (
	StreamEventStart         StreamEventType = "start"
	StreamEventTextStart     StreamEventType = "text_start"
	StreamEventTextDelta     StreamEventType = "text_delta"
	StreamEventTextEnd       StreamEventType = "text_end"
	StreamEventThinkingStart StreamEventType = "thinking_start"
	StreamEventThinkingDelta StreamEventType = "thinking_delta"
	StreamEventThinkingEnd   StreamEventType = "thinking_end"
	StreamEventToolCallStart StreamEventType = "toolcall_start"
	StreamEventToolCallDelta StreamEventType = "toolcall_delta"
	StreamEventToolCallEnd   StreamEventType = "toolcall_end"
	StreamEventUsage         StreamEventType = "usage"
	StreamEventDone          StreamEventType = "done"
	StreamEventError         StreamEventType = "error"
)

// StreamEvent represents one normalized streaming lifecycle or delta event.
type StreamEvent struct {
	Type         StreamEventType `json:"type"`
	BlockIndex   int             `json:"block_index,omitempty"`
	TextDelta    string          `json:"text_delta,omitempty"`
	ThinkDelta   string          `json:"think_delta,omitempty"`
	ToolCallID   string          `json:"tool_call_id,omitempty"`
	ToolName     string          `json:"tool_name,omitempty"`
	ArgsDelta    string          `json:"args_delta,omitempty"`
	ToolCall     *ContentBlock   `json:"tool_call,omitempty"`
	Usage        *TokenUsage     `json:"usage,omitempty"`
	StopReason   StopReason      `json:"stop_reason,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
}

// TokenUsage reports normalized token consumption across all 5 wire protocols.
type TokenUsage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens"`
}

// ToolDefinition describes a protocol-agnostic callable function tool schema.
// Each wire driver serializes this into its protocol-native tool format.
type ToolDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

// ChatRequest configures a single streaming LLM inference call.
type ChatRequest struct {
	SessionID      string           `json:"session_id,omitempty"` // prompt_cache_key / Codex session-id / x-opencode-session
	Model          string           `json:"model,omitempty"`
	SystemPrompt   string           `json:"system_prompt,omitempty"` // top-level system prompt placed per wire protocol
	Messages       []UnifiedMessage `json:"messages"`
	Tools          []ToolDefinition `json:"tools,omitempty"`
	ToolChoice     string           `json:"tool_choice,omitempty"` // "auto" | "none" | "any"
	Temperature    *float64         `json:"temperature,omitempty"`
	MaxTokens      int              `json:"max_tokens,omitempty"`
	ThinkingLevel  ThinkingLevel    `json:"thinking_level,omitempty"`
	ThinkingBudget int              `json:"thinking_budget,omitempty"`
}

// ChatResponse holds the fully assembled, ordered response of a StreamChat call.
type ChatResponse struct {
	ID            string         `json:"id,omitempty"`
	Model         string         `json:"model,omitempty"`
	Blocks        []ContentBlock `json:"blocks"`
	StopReason    StopReason     `json:"stop_reason,omitempty"`
	RawStopReason string         `json:"raw_stop_reason,omitempty"`
	Usage         *TokenUsage    `json:"usage,omitempty"`
	Origin        MessageOrigin  `json:"origin,omitempty"`
}

// ConnectionTestResult reports provider reachability, latency, and Tool Calling capability.
type ConnectionTestResult struct {
	OK                   bool   `json:"ok"`
	LatencyMS            int64  `json:"latency_ms"`
	Model                string `json:"model"`
	ToolCallingSupported bool   `json:"tool_calling_supported"`
	Message              string `json:"message"`
}

// LLMClient is the unified high-level client interface consumed by the Orchestrator
// and API connection-testing layer.
type LLMClient interface {
	StreamChat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent)) (*ChatResponse, error)
	TestConnection(ctx context.Context) (*ConnectionTestResult, error)
}

// ThinkingFormat identifies how an OpenAI Chat-compatible endpoint toggles thinking mode.
type ThinkingFormat string

const (
	ThinkingFormatNone            ThinkingFormat = ""
	ThinkingFormatReasoningEffort ThinkingFormat = "reasoning_effort"
	ThinkingFormatDeepSeek        ThinkingFormat = "deepseek"
	ThinkingFormatQwen            ThinkingFormat = "qwen"
)

// MaxTokensField identifies which token-cap field name an OpenAI Chat-compatible endpoint expects.
type MaxTokensField string

const (
	MaxTokensFieldDefault    MaxTokensField = ""
	MaxTokensFieldLegacy     MaxTokensField = "max_tokens"
	MaxTokensFieldCompletion MaxTokensField = "max_completion_tokens"
)

// CompatFlags holds provider-preset-specific protocol behavior overrides shared
// across the 5 Wire drivers and 7 Provider presets.
type CompatFlags struct {
	// OpenAI Chat / compatible gateway knobs.
	ThinkingFormat                        ThinkingFormat
	MaxTokensField                        MaxTokensField
	SupportsStore                         *bool
	SupportsDeveloperRole                 bool
	SupportsUsageInStream                 bool
	RequiresReasoningContentOnCurrentTurn bool
	StripReasoningOnHistoricalTurns       bool
	NormalizeReasoningField               string // e.g. "reasoning_content" for OpenCode Go

	// OpenAI Responses / Codex knobs.
	CodexMode bool

	// OpenCode Go knobs.
	InjectOpenCodeSessionHeader bool
	DisablePromptCacheRetention bool

	// Anthropic Messages knobs.
	AnthropicVersion             string // defaults to "2023-06-01"
	AnthropicInterleavedThinking bool
	MaxCacheControlBreakpoints   int // defaults to 3, strictly capped at <= 3
}

// DriverConfig carries resolved endpoint, credentials, defaults, compatibility flags,
// and an injectable HTTP client for a single Wire Driver invocation.
type DriverConfig struct {
	ProviderType     store.ProviderType
	WireAPI          store.WireAPI
	AuthType         store.AuthType
	BaseURL          string
	APIKey           string // API Key or OAuth Bearer access token
	AccountID        string // Codex chatgpt-account-id header value
	ModelID          string
	Temperature      *float64
	MaxTokens        int
	ThinkingLevel    ThinkingLevel
	ThinkingBudget   int
	NumCtx           int               // Ollama options.num_ctx
	PromptCaching    *bool             // default true for Claude/OpenAI when nil
	ReasoningSummary string            // OpenAI Responses: "auto"|"concise"|"detailed"
	ExtraHeaders     map[string]string // sanitized custom headers
	Compat           CompatFlags
	HTTPClient       *http.Client // injectable HTTP client (SafeHTTPClient in prod, httptest in tests)
}

// Driver is the low-level protocol contract implemented by each of the 5 pure-Go
// Wire protocol drivers (openai_chat, openai_responses, anthropic_messages,
// gemini_generate, ollama_chat).
type Driver interface {
	WireAPI() store.WireAPI
	StreamChat(ctx context.Context, cfg DriverConfig, req ChatRequest, onEvent func(StreamEvent)) (*ChatResponse, error)
	TestConnection(ctx context.Context, cfg DriverConfig) (*ConnectionTestResult, error)
}
