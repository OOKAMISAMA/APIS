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
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"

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
	BlockTypeText          BlockType = "text"
	BlockTypeThinking      BlockType = "thinking"
	BlockTypeToolCall      BlockType = "tool_call"
	BlockTypeToolResult    BlockType = "tool_result"
	BlockTypeImage         BlockType = "image"
	BlockTypeLogAttachment BlockType = "log_attachment"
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

	// --- BlockTypeImage & BlockTypeLogAttachment ---
	// Persisted metadata written to messages.blocks_json.
	AttachmentID   string `json:"attachment_id,omitempty"`
	MIMEType       string `json:"mime_type,omitempty"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
	SizeBytes      int64  `json:"size_bytes,omitempty"`
	Filename       string `json:"filename,omitempty"`
	ImageDetail    string `json:"image_detail,omitempty"` // optional; empty defaults to "auto"
	Encoding       string `json:"encoding,omitempty"`
	LineCount      int    `json:"line_count,omitempty"`
	RedactionCount int    `json:"redaction_count,omitempty"`
	HydrationMode  string `json:"hydration_mode,omitempty"`

	// Runtime hydrated payloads (strictly excluded from JSON serialization to prevent
	// binary or base64 blobs from ever leaking into SQLite or structured logs).
	ImageData   []byte `json:"-"`
	ImageBase64 string `json:"-"`
}

// encodeImageBase64 returns the raw base64 payload for a BlockTypeImage block.
// It reuses ImageBase64 when already populated; otherwise it deterministically
// encodes ImageData using standard base64 encoding.
func encodeImageBase64(blk ContentBlock) string {
	if blk.ImageBase64 != "" {
		return blk.ImageBase64
	}
	if len(blk.ImageData) > 0 {
		return base64.StdEncoding.EncodeToString(blk.ImageData)
	}
	return ""
}

// imageDataURI returns a deterministic data URI ("data:<mime>;base64,<b64>")
// for a BlockTypeImage block, or "" when no image payload is hydrated.
func imageDataURI(blk ContentBlock) string {
	b64 := encodeImageBase64(blk)
	if b64 == "" {
		return ""
	}
	mime := strings.TrimSpace(blk.MIMEType)
	if mime == "" {
		mime = "image/png"
	}
	return "data:" + mime + ";base64," + b64
}

// imageDetailOrDefault returns blk.ImageDetail if set, otherwise "auto".
func imageDetailOrDefault(blk ContentBlock) string {
	if d := strings.TrimSpace(blk.ImageDetail); d != "" {
		return d
	}
	return "auto"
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
//
// Unified semantic contract (strictly enforced by every Wire driver):
//   - InputTokens: UNCAChed prompt input tokens ONLY (excludes CacheReadTokens and CacheWriteTokens).
//     Drivers whose upstream API reports total prompt tokens including cached tokens
//     (OpenAI Chat, OpenAI Responses, DeepSeek, Gemini) MUST subtract CacheReadTokens
//     before assigning InputTokens.
//   - CacheReadTokens: prompt input tokens served from upstream cache.
//   - CacheWriteTokens: prompt input tokens written to upstream cache (Anthropic cache creation).
//   - OutputTokens: generated output tokens (includes Gemini thoughtsTokenCount).
//   - TotalInputTokens() = max(0, InputTokens) + max(0, CacheReadTokens) + max(0, CacheWriteTokens).
type TokenUsage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens"`
}

// TotalInputTokens returns the total input context size (uncached + cache_read + cache_write),
// clamping any negative component to zero so CacheReadTokens is never double-counted.
func (u TokenUsage) TotalInputTokens() int {
	in := u.InputTokens
	if in < 0 {
		in = 0
	}
	cr := u.CacheReadTokens
	if cr < 0 {
		cr = 0
	}
	cw := u.CacheWriteTokens
	if cw < 0 {
		cw = 0
	}
	return in + cr + cw
}

// CacheHitRate returns CacheReadTokens / TotalInputTokens(), or 0 when TotalInputTokens() == 0.
func (u TokenUsage) CacheHitRate() float64 {
	totalIn := u.TotalInputTokens()
	if totalIn <= 0 {
		return 0
	}
	cr := u.CacheReadTokens
	if cr < 0 {
		cr = 0
	}
	return float64(cr) / float64(totalIn)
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
	SessionID      string           `json:"session_id,omitempty"`   // fallback when AffinityKey is empty
	AffinityKey    string           `json:"affinity_key,omitempty"` // derived <session_id>-e<epoch> routing/cache key
	Model          string           `json:"model,omitempty"`
	SystemPrompt   string           `json:"system_prompt,omitempty"`  // frozen top-level static system prompt
	EphemeralTail  string           `json:"ephemeral_tail,omitempty"` // transient tail telemetry/alert; never persisted, placed after cache breakpoints
	Messages       []UnifiedMessage `json:"messages"`
	Tools          []ToolDefinition `json:"tools,omitempty"`
	ToolChoice     string           `json:"tool_choice,omitempty"` // "auto" | "none" | "any"
	Temperature    *float64         `json:"temperature,omitempty"`
	MaxTokens      int              `json:"max_tokens,omitempty"`
	ThinkingLevel      ThinkingLevel `json:"thinking_level,omitempty"`
	ThinkingBudget     int           `json:"thinking_budget,omitempty"`
	OmitThinkingConfig bool          `json:"omit_thinking_config,omitempty"` // explicitly suppress provider-level thinkingConfig fallback (e.g. Gemini 2.5 Pro low maxTokens)
	PromptCaching      *bool         `json:"prompt_caching,omitempty"`       // optional per-request override (e.g. false for rollup summarization)
}

// EffectiveAffinityKey returns AffinityKey when set, falling back to SessionID.
func (r ChatRequest) EffectiveAffinityKey() string {
	if k := strings.TrimSpace(r.AffinityKey); k != "" {
		return k
	}
	return strings.TrimSpace(r.SessionID)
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

// AffinityCapable is an optional capability interface implemented by wire.LLMClient
// wrappers to declare whether the underlying provider instance actually transmits
// an affinity routing key/header upstream (preventing no-op "fake" epoch rotations).
type AffinityCapable interface {
	SupportsAffinityRouting() bool
}

// VisionCapable is an optional capability interface implemented by wire.LLMClient
// wrappers to report whether the resolved provider+model accepts image inputs.
type VisionCapable interface {
	SupportsVision() bool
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

// CacheTTL configures optional Anthropic ephemeral cache TTL tier ("5m" default or "1h").
type CacheTTL string

const (
	CacheTTLDefault CacheTTL = ""
	CacheTTL5m      CacheTTL = "5m"
	CacheTTL1h      CacheTTL = "1h"
)

// IsValid reports whether t is empty, "5m", or "1h".
func (t CacheTTL) IsValid() bool {
	switch t {
	case CacheTTLDefault, CacheTTL5m, CacheTTL1h:
		return true
	default:
		return false
	}
}

// PromptCacheKeyMode controls whether OpenAI Chat sends prompt_cache_key.
type PromptCacheKeyMode string

const (
	PromptCacheKeyModeAuto     PromptCacheKeyMode = "auto"
	PromptCacheKeyModeEnabled  PromptCacheKeyMode = "enabled"
	PromptCacheKeyModeDisabled PromptCacheKeyMode = "disabled"
)

// IsValid reports whether m is empty, "auto", "enabled", or "disabled".
func (m PromptCacheKeyMode) IsValid() bool {
	switch m {
	case "", PromptCacheKeyModeAuto, PromptCacheKeyModeEnabled, PromptCacheKeyModeDisabled:
		return true
	default:
		return false
	}
}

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
	PromptCacheKeyMode                    PromptCacheKeyMode

	// OpenAI Responses / Codex knobs.
	CodexMode bool

	// OpenCode Go & compatible gateway affinity knobs.
	InjectOpenCodeSessionHeader bool
	DisablePromptCacheRetention bool
	SessionAffinityHeader       string // optional custom header name (e.g. "x-session-affinity")

	// Anthropic Messages knobs.
	AnthropicVersion             string // defaults to "2023-06-01"
	AnthropicInterleavedThinking bool
	MaxCacheControlBreakpoints   int      // defaults to 3, strictly capped at <= 3
	CacheTTL                     CacheTTL // "5m" (default) or "1h"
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
	SupportsVision   *bool             // nil=unspecified (drivers preserve images); non-nil=resolved model vision capability
	ReasoningSummary string            // OpenAI Responses: "auto"|"concise"|"detailed"
	ExtraHeaders     map[string]string // sanitized custom headers
	Compat           CompatFlags
	HTTPClient       *http.Client // injectable HTTP client (SafeHTTPClient in prod, httptest in tests)
}

// transformSupportsVision reports whether a driver's internal TransformMessages call
// should preserve BlockTypeImage blocks. When SupportsVision is explicitly configured
// (always true for ClientFactory-built configs), its resolved value is strictly enforced;
// when nil (direct low-level driver calls), image blocks are preserved.
func (cfg DriverConfig) transformSupportsVision() bool {
	if cfg.SupportsVision != nil {
		return *cfg.SupportsVision
	}
	return true
}

// SupportsVisionEnabled reports whether this resolved DriverConfig explicitly supports vision.
func (cfg DriverConfig) SupportsVisionEnabled() bool {
	return cfg.SupportsVision != nil && *cfg.SupportsVision
}

// SupportsAffinityRouting reports whether this resolved DriverConfig actually writes
// an affinity key into the outbound HTTP body or headers. Direct providers that do not
// consume routing keys (official Claude/Gemini without custom affinity header, Ollama)
// return false so the breaker never performs no-op epoch bumps.
func (cfg DriverConfig) SupportsAffinityRouting() bool {
	if cfg.WireAPI == store.WireAPIOllamaChat {
		return false
	}
	if strings.TrimSpace(cfg.Compat.SessionAffinityHeader) != "" {
		return true
	}
	if cfg.Compat.InjectOpenCodeSessionHeader {
		return true
	}

	promptCachingEnabled := cfg.PromptCaching == nil || *cfg.PromptCaching

	switch cfg.WireAPI {
	case store.WireAPIOpenAIResponses:
		if cfg.Compat.CodexMode || cfg.ProviderType == store.ProviderTypeCodex {
			return promptCachingEnabled
		}
		return promptCachingEnabled && !cfg.Compat.DisablePromptCacheRetention
	case store.WireAPIOpenAIChat:
		return cfg.ShouldSendOpenAIChatPromptCacheKey()
	default:
		return false
	}
}

// ShouldSendOpenAIChatPromptCacheKey reports whether OpenAI Chat should emit
// `prompt_cache_key` in the request JSON body under the current config.
func (cfg DriverConfig) ShouldSendOpenAIChatPromptCacheKey() bool {
	if cfg.PromptCaching != nil && !*cfg.PromptCaching {
		return false
	}
	switch cfg.Compat.PromptCacheKeyMode {
	case PromptCacheKeyModeDisabled:
		return false
	case PromptCacheKeyModeEnabled:
		return true
	default: // "" or PromptCacheKeyModeAuto
		return isOfficialOpenAIEndpoint(cfg.BaseURL)
	}
}

func isOfficialOpenAIEndpoint(rawBaseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimRight(u.Hostname(), "."), "api.openai.com")
}

// Driver is the low-level protocol contract implemented by each of the 5 pure-Go
// Wire protocol drivers (openai_chat, openai_responses, anthropic_messages,
// gemini_generate, ollama_chat).
type Driver interface {
	WireAPI() store.WireAPI
	StreamChat(ctx context.Context, cfg DriverConfig, req ChatRequest, onEvent func(StreamEvent)) (*ChatResponse, error)
	TestConnection(ctx context.Context, cfg DriverConfig) (*ConnectionTestResult, error)
}
