// Package providers defines the single source of truth for APIS's 7 LLM provider
// presets, OpenCode Go model-prefix routing rules, unified ClientFactory assembling
// wire drivers with netguard SafeHTTPClient and Codex OAuth retry logic, and the
// remote/preset ModelFetcher.
//
// Package boundary rule: internal/server/ai/providers may only depend on the Go
// standard library, internal/server/store, internal/server/ai/netguard,
// internal/server/ai/wire, and internal/server/ai/oauth. It must never import
// internal/server/ai.
package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	DefaultClaudeMaxTokens      = 8192
	DefaultOllamaNumCtx         = 32768
	DefaultProviderTemperature  = 0.1
	DefaultProviderMaxToolSteps = 15

	OpenCodeGoBaseURLDefault   = "https://opencode.ai/zen/go/v1"
	OpenCodeGoBaseURLAnthropic = "https://opencode.ai/zen/go/anthropic"
	OpenCodeGoBaseURLOpenAI    = "https://opencode.ai/zen/go/openai/v1"
	OpenCodeGoBaseURLGemini    = "https://opencode.ai/zen/go/google/v1beta"
)

// Sentinel errors for provider spec validation and factory operations.
var (
	ErrInvalidProviderSpec      = errors.New("providers: invalid provider specification")
	ErrReservedHeader           = errors.New("providers: custom header uses a reserved security header name")
	ErrUnsupportedProvider      = errors.New("providers: unsupported provider type")
	ErrCredentialDecrypt        = errors.New("providers: failed to decrypt provider credentials")
	ErrCredentialOriginMismatch = errors.New("providers: api key bound origin does not match provider base_url")
)

// reservedCustomHeaders lists HTTP header names (lowercase) that custom_headers must
// never set or override to prevent credential spoofing, host smuggling, or framing issues.
var reservedCustomHeaders = map[string]struct{}{
	"host":               {},
	"content-length":     {},
	"transfer-encoding":  {},
	"authorization":      {},
	"x-api-key":          {},
	"x-goog-api-key":     {},
	"chatgpt-account-id": {},
	"cookie":             {},
}

// ProviderExtraConfig is the structured schema persisted inside llm_providers.extra_config_json.
type ProviderExtraConfig struct {
	MaxTokens             int                     `json:"max_tokens,omitempty"`
	ThinkingLevel         wire.ThinkingLevel      `json:"thinking_level,omitempty"`
	ThinkingBudget        int                     `json:"thinking_budget,omitempty"`
	NumCtx                int                     `json:"num_ctx,omitempty"`
	PromptCaching         *bool                   `json:"prompt_caching,omitempty"`
	CacheTTL              wire.CacheTTL           `json:"cache_ttl,omitempty"`
	PromptCacheKeyMode    wire.PromptCacheKeyMode `json:"prompt_cache_key_mode,omitempty"`
	SessionAffinityHeader string                  `json:"session_affinity_header,omitempty"`
	ContextWindow         int                     `json:"context_window,omitempty"`
	ReasoningSummary      string                  `json:"reasoning_summary,omitempty"`
	SupportsVision        *bool                   `json:"supports_vision,omitempty"` // nil=auto-detect; true/false=manual override
	CustomHeaders         map[string]string       `json:"custom_headers,omitempty"`
}

// ContextBudget reports the estimated token consumption and adaptive dual-watermark thresholds
// for a session's active model (for observability in SessionResponse & SSE).
type ContextBudget struct {
	EstimatedTokens     int     `json:"estimated_tokens"`
	ContextWindow       int     `json:"context_window"`
	HighWatermarkTokens int     `json:"high_watermark_tokens"`
	KeepRecentTokens    int     `json:"keep_recent_tokens"`
	UsageRatio          float64 `json:"usage_ratio"`
	HasRollup           bool    `json:"has_rollup"`
	AutoRollupEligible  bool    `json:"auto_rollup_eligible"`
}

// ResolveContextWindow returns the effective context window for a provider+model,
// honoring explicit extra.ContextWindow (or Ollama extra.NumCtx) before falling back
// to conservative built-in model defaults (128,000 for unknown models).
func ResolveContextWindow(providerType store.ProviderType, modelID string, extra ProviderExtraConfig) int {
	if extra.ContextWindow > 0 {
		return extra.ContextWindow
	}
	if providerType == store.ProviderTypeOllamaPro {
		if extra.NumCtx > 0 {
			return extra.NumCtx
		}
		return DefaultOllamaNumCtx
	}

	lower := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.Contains(lower, "gemini"):
		return 1_000_000
	case strings.Contains(lower, "claude"):
		return 200_000
	case strings.Contains(lower, "gpt-5"), strings.Contains(lower, "gpt-6"):
		return 400_000
	case strings.Contains(lower, "gpt-4.1"):
		return 1_000_000
	case strings.Contains(lower, "o3"), strings.Contains(lower, "o4"):
		return 200_000
	case strings.Contains(lower, "gpt-4o"):
		return 128_000
	case strings.Contains(lower, "deepseek"):
		return 128_000
	case strings.Contains(lower, "qwen"):
		return 128_000
	default:
		return 128_000
	}
}

// ComputeContextBudget calculates adaptive dual-watermark thresholds preserving the hard invariant:
// for any ContextWindow >= 8192, 0 < KeepRecentTokens < HighWatermarkTokens < ContextWindow.
func ComputeContextBudget(estimatedTokens, contextWindow, maxTokens int, hasRollup bool) ContextBudget {
	if contextWindow <= 0 {
		contextWindow = 128_000
	}
	if estimatedTokens < 0 {
		estimatedTokens = 0
	}
	if maxTokens < 0 {
		maxTokens = 0
	}

	budget := ContextBudget{
		EstimatedTokens:    estimatedTokens,
		ContextWindow:      contextWindow,
		HasRollup:          hasRollup,
		AutoRollupEligible: contextWindow >= 8192,
	}

	if contextWindow >= 8192 {
		reserve := maxTokens + 2048
		if reserve < 4096 {
			reserve = 4096
		}
		if capReserve := contextWindow / 4; reserve > capReserve {
			reserve = capReserve
		}

		hw := contextWindow * 75 / 100
		if maxHW := contextWindow - reserve; hw > maxHW {
			hw = maxHW
		}

		keep := contextWindow * 35 / 100
		if keep < 4096 {
			keep = 4096
		}
		if keep > 48000 {
			keep = 48000
		}
		if halfHW := hw / 2; keep > halfHW {
			keep = halfHW
		}

		budget.HighWatermarkTokens = hw
		budget.KeepRecentTokens = keep
	} else {
		budget.HighWatermarkTokens = contextWindow * 75 / 100
	}

	if contextWindow > 0 {
		budget.UsageRatio = float64(estimatedTokens) / float64(contextWindow)
	}
	return budget
}

// RecommendedModel describes a suggested or remotely discovered model option.
type RecommendedModel struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	SupportsVision *bool  `json:"supports_vision,omitempty"`
}

// OpenCodeGoPrefixRule describes one model-family prefix rule for OpenCode Go
// automatic wire_api + base_url selection, serializable for GET /presets.
type OpenCodeGoPrefixRule struct {
	Prefixes []string      `json:"prefixes"` // empty means default fallback rule
	WireAPI  store.WireAPI `json:"wire_api"`
	BaseURL  string        `json:"base_url"`
	Note     string        `json:"note,omitempty"`
}

// ProviderPreset is the authoritative backend metadata for one of the 7 supported provider modes.
type ProviderPreset struct {
	ProviderType       store.ProviderType     `json:"provider_type"`
	DisplayName        string                 `json:"display_name"`
	Description        string                 `json:"description"`
	DefaultBaseURL     string                 `json:"default_base_url"`
	DefaultWireAPI     store.WireAPI          `json:"default_wire_api"`
	AllowedWireAPIs    []store.WireAPI        `json:"allowed_wire_apis"`
	DefaultAuthType    store.AuthType         `json:"default_auth_type"`
	AllowedAuthTypes   []store.AuthType       `json:"allowed_auth_types"`
	DefaultModelID     string                 `json:"default_model_id"`
	RecommendedModels  []RecommendedModel     `json:"recommended_models"`
	DefaultTemperature float64                `json:"default_temperature"`
	DefaultMaxSteps    int                    `json:"default_max_tool_steps"`
	DefaultExtraConfig ProviderExtraConfig    `json:"default_extra_config"`
	ConfigHint         string                 `json:"config_hint"`
	ModelPrefixRules   []OpenCodeGoPrefixRule `json:"model_prefix_rules,omitempty"`
}

// PresetsCatalog bundles all 7 provider presets and OpenCode Go prefix rules for GET /presets.
type PresetsCatalog struct {
	Presets         []ProviderPreset       `json:"presets"`
	OpenCodeGoRules []OpenCodeGoPrefixRule `json:"opencode_go_rules"`
}

func boolPtr(v bool) *bool {
	return &v
}

var openCodeGoPrefixRules = []OpenCodeGoPrefixRule{
	{
		Prefixes: []string{"claude-"},
		WireAPI:  store.WireAPIAnthropicMessages,
		BaseURL:  OpenCodeGoBaseURLAnthropic,
		Note:     "Claude 系列自动匹配 Anthropic Messages 协议子端点",
	},
	{
		Prefixes: []string{"gpt-5", "gpt-6", "o3", "o4"},
		WireAPI:  store.WireAPIOpenAIResponses,
		BaseURL:  OpenCodeGoBaseURLOpenAI,
		Note:     "GPT-5/6 与 o3/o4 系列自动匹配 OpenAI Responses 协议子端点",
	},
	{
		Prefixes: []string{"gemini-"},
		WireAPI:  store.WireAPIGeminiGenerate,
		BaseURL:  OpenCodeGoBaseURLGemini,
		Note:     "Gemini 系列自动匹配 Google Gemini 原生协议子端点",
	},
	{
		Prefixes: []string{},
		WireAPI:  store.WireAPIOpenAIChat,
		BaseURL:  OpenCodeGoBaseURLDefault,
		Note:     "DeepSeek / Qwen / GLM / Kimi 等其他模型默认走 OpenAI Chat 兼容子端点",
	},
}

// OpenCodeGoRules returns a defensive copy of the serializable OpenCode Go model-prefix rules.
func OpenCodeGoRules() []OpenCodeGoPrefixRule {
	out := make([]OpenCodeGoPrefixRule, len(openCodeGoPrefixRules))
	for i, r := range openCodeGoPrefixRules {
		cp := r
		cp.Prefixes = append([]string(nil), r.Prefixes...)
		out[i] = cp
	}
	return out
}

// ResolveOpenCodeGoDefaults resolves the default (wire_api, base_url) pair for an OpenCode Go
// model ID according to docs/designs/design-llm-providers.md Section 3.3 (case-insensitive prefix match).
func ResolveOpenCodeGoDefaults(modelID string) (store.WireAPI, string) {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	for _, rule := range openCodeGoPrefixRules {
		if len(rule.Prefixes) == 0 {
			continue
		}
		for _, prefix := range rule.Prefixes {
			if strings.HasPrefix(lower, prefix) {
				return rule.WireAPI, rule.BaseURL
			}
		}
	}
	return store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault
}

var canonicalPresets = []ProviderPreset{
	{
		ProviderType:     store.ProviderTypeOpenAI,
		DisplayName:      "OpenAI / OpenAI 兼容",
		Description:      "官方 OpenAI API 或任意 OpenAI 兼容中转 / OneAPI / vLLM 网关",
		DefaultBaseURL:   "https://api.openai.com/v1",
		DefaultWireAPI:   store.WireAPIOpenAIChat,
		AllowedWireAPIs:  []store.WireAPI{store.WireAPIOpenAIChat, store.WireAPIOpenAIResponses},
		DefaultAuthType:  store.AuthTypeAPIKey,
		AllowedAuthTypes: []store.AuthType{store.AuthTypeAPIKey, store.AuthTypeNone},
		DefaultModelID:   "gpt-4o",
		RecommendedModels: []RecommendedModel{
			{ID: "gpt-4o", Label: "gpt-4o", SupportsVision: boolPtr(true)},
			{ID: "gpt-5.4", Label: "gpt-5.4", SupportsVision: boolPtr(true)},
			{ID: "gpt-4.1", Label: "gpt-4.1", SupportsVision: boolPtr(true)},
			{ID: "o4-mini", Label: "o4-mini", SupportsVision: boolPtr(true)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{},
		ConfigHint:         "官方 api.openai.com 自动启用 max_completion_tokens 与 store:false；第三方兼容网关保守使用 max_tokens，本地无鉴权网关可选无需密钥。",
	},
	{
		ProviderType:     store.ProviderTypeClaude,
		DisplayName:      "Anthropic Claude",
		Description:      "Anthropic 官方 Messages API（原生思考签名与 Prompt Caching）",
		DefaultBaseURL:   "https://api.anthropic.com",
		DefaultWireAPI:   store.WireAPIAnthropicMessages,
		AllowedWireAPIs:  []store.WireAPI{store.WireAPIAnthropicMessages},
		DefaultAuthType:  store.AuthTypeAPIKey,
		AllowedAuthTypes: []store.AuthType{store.AuthTypeAPIKey},
		DefaultModelID:   "claude-sonnet-4-6",
		RecommendedModels: []RecommendedModel{
			{ID: "claude-sonnet-4-6", Label: "claude-sonnet-4-6", SupportsVision: boolPtr(true)},
			{ID: "claude-opus-4-6", Label: "claude-opus-4-6", SupportsVision: boolPtr(true)},
			{ID: "claude-3-7-sonnet-latest", Label: "claude-3-7-sonnet-latest", SupportsVision: boolPtr(true)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{
			MaxTokens:     DefaultClaudeMaxTokens,
			PromptCaching: boolPtr(true),
		},
		ConfigHint: "使用 x-api-key 鉴权并默认开启 ephemeral Prompt Caching（严格 <= 3 断点）；开启思考时自动省略 temperature。",
	},
	{
		ProviderType:     store.ProviderTypeGemini,
		DisplayName:      "Google Gemini",
		Description:      "Google Gemini 原生 streamGenerateContent SSE 协议",
		DefaultBaseURL:   "https://generativelanguage.googleapis.com/v1beta",
		DefaultWireAPI:   store.WireAPIGeminiGenerate,
		AllowedWireAPIs:  []store.WireAPI{store.WireAPIGeminiGenerate},
		DefaultAuthType:  store.AuthTypeAPIKey,
		AllowedAuthTypes: []store.AuthType{store.AuthTypeAPIKey},
		DefaultModelID:   "gemini-2.5-pro",
		RecommendedModels: []RecommendedModel{
			{ID: "gemini-2.5-pro", Label: "gemini-2.5-pro", SupportsVision: boolPtr(true)},
			{ID: "gemini-3-flash-preview", Label: "gemini-3-flash-preview", SupportsVision: boolPtr(true)},
			{ID: "gemini-2.5-flash", Label: "gemini-2.5-flash", SupportsVision: boolPtr(true)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{},
		ConfigHint:         "通过 x-goog-api-key 请求头鉴权（严禁 URL 传参）；自动按模型代数切换 thinkingLevel / thinkingBudget 并保真重放 thoughtSignature。",
	},
	{
		ProviderType:     store.ProviderTypeDeepSeek,
		DisplayName:      "DeepSeek",
		Description:      "DeepSeek 官方推理与对话模型（支持多轮工具调用思维链边界管理）",
		DefaultBaseURL:   "https://api.deepseek.com",
		DefaultWireAPI:   store.WireAPIOpenAIChat,
		AllowedWireAPIs:  []store.WireAPI{store.WireAPIOpenAIChat},
		DefaultAuthType:  store.AuthTypeAPIKey,
		AllowedAuthTypes: []store.AuthType{store.AuthTypeAPIKey},
		DefaultModelID:   "deepseek-chat",
		RecommendedModels: []RecommendedModel{
			{ID: "deepseek-chat", Label: "deepseek-chat", SupportsVision: boolPtr(false)},
			{ID: "deepseek-reasoner", Label: "deepseek-reasoner", SupportsVision: boolPtr(false)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{},
		ConfigHint:         "当前排查轮次自动回传 reasoning_content，历史轮次自动剥离，兼容 prompt_cache_hit_tokens 统计。",
	},
	{
		ProviderType:    store.ProviderTypeOpenCodeGo,
		DisplayName:     "OpenCode Go",
		Description:     "OpenCode Go 多模型聚合网关（按模型前缀自动联动原生协议子端点）",
		DefaultBaseURL:  OpenCodeGoBaseURLDefault,
		DefaultWireAPI:  store.WireAPIOpenAIChat,
		AllowedWireAPIs: []store.WireAPI{store.WireAPIOpenAIChat, store.WireAPIOpenAIResponses, store.WireAPIAnthropicMessages, store.WireAPIGeminiGenerate},
		DefaultAuthType: store.AuthTypeAPIKey,
		AllowedAuthTypes: []store.AuthType{
			store.AuthTypeAPIKey,
		},
		DefaultModelID: "deepseek-v4.1-flash",
		RecommendedModels: []RecommendedModel{
			{ID: "deepseek-v4.1-flash", Label: "deepseek-v4.1-flash", SupportsVision: boolPtr(false)},
			{ID: "qwen3.5-plus", Label: "qwen3.5-plus", SupportsVision: boolPtr(false)},
			{ID: "qwen3.6-plus", Label: "qwen3.6-plus", SupportsVision: boolPtr(false)},
			{ID: "claude-sonnet-4-6", Label: "claude-sonnet-4-6", SupportsVision: boolPtr(true)},
			{ID: "gpt-5.4", Label: "gpt-5.4", SupportsVision: boolPtr(true)},
			{ID: "gemini-2.5-pro", Label: "gemini-2.5-pro", SupportsVision: boolPtr(true)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{},
		ConfigHint:         "根据模型前缀自动匹配协议与子端点（可在高级设置手动覆盖），并自动注入 x-opencode-session 头。",
	},
	{
		ProviderType:     store.ProviderTypeOllamaPro,
		DisplayName:      "Ollama Pro / 自托管 Ollama",
		Description:      "Ollama Cloud/Pro 或本机/局域网自托管 Ollama 原生 /api/chat 协议",
		DefaultBaseURL:   "https://ollama.com",
		DefaultWireAPI:   store.WireAPIOllamaChat,
		AllowedWireAPIs:  []store.WireAPI{store.WireAPIOllamaChat, store.WireAPIOpenAIChat},
		DefaultAuthType:  store.AuthTypeAPIKey,
		AllowedAuthTypes: []store.AuthType{store.AuthTypeAPIKey, store.AuthTypeNone},
		DefaultModelID:   "qwen3-coder",
		RecommendedModels: []RecommendedModel{
			{ID: "qwen3-coder", Label: "qwen3-coder", SupportsVision: boolPtr(false)},
			{ID: "deepseek-r1", Label: "deepseek-r1", SupportsVision: boolPtr(false)},
			{ID: "llama3.3", Label: "llama3.3", SupportsVision: boolPtr(false)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{
			NumCtx: DefaultOllamaNumCtx,
		},
		ConfigHint: "本地/内网自托管可填写 http://127.0.0.1:11434 并将认证设为无需密钥；默认设置 num_ctx=32768 避免长上下文截断。",
	},
	{
		ProviderType:     store.ProviderTypeCodex,
		DisplayName:      "OpenAI Codex (ChatGPT OAuth)",
		Description:      "基于 ChatGPT Plus/Pro 账号的 OAuth 2.0 PKCE 授权与 Codex Responses 协议",
		DefaultBaseURL:   "https://chatgpt.com/backend-api",
		DefaultWireAPI:   store.WireAPIOpenAIResponses,
		AllowedWireAPIs:  []store.WireAPI{store.WireAPIOpenAIResponses},
		DefaultAuthType:  store.AuthTypeOAuthCodex,
		AllowedAuthTypes: []store.AuthType{store.AuthTypeOAuthCodex},
		DefaultModelID:   "gpt-5.4",
		RecommendedModels: []RecommendedModel{
			{ID: "gpt-5.4", Label: "gpt-5.4", SupportsVision: boolPtr(true)},
			{ID: "gpt-5.3-codex", Label: "gpt-5.3-codex", SupportsVision: boolPtr(true)},
			{ID: "gpt-6-sol", Label: "gpt-6-sol", SupportsVision: boolPtr(true)},
		},
		DefaultTemperature: DefaultProviderTemperature,
		DefaultMaxSteps:    DefaultProviderMaxToolSteps,
		DefaultExtraConfig: ProviderExtraConfig{
			ReasoningSummary: "auto",
		},
		ConfigHint: "通过两步手动粘贴回调 URL 完成 PKCE 授权，凭证加密存于服务端并支持并发安全自动刷新。",
	},
}

// Registry returns a defensive copy of all 7 authoritative provider presets in canonical order.
func Registry() []ProviderPreset {
	out := make([]ProviderPreset, len(canonicalPresets))
	for i, p := range canonicalPresets {
		out[i] = clonePreset(p)
	}
	return out
}

// Catalog returns the full GET /presets payload containing all 7 presets and OpenCode Go rules.
func Catalog() PresetsCatalog {
	return PresetsCatalog{
		Presets:         Registry(),
		OpenCodeGoRules: OpenCodeGoRules(),
	}
}

// GetPreset returns the authoritative preset for providerType, if supported.
func GetPreset(providerType store.ProviderType) (ProviderPreset, bool) {
	for _, p := range canonicalPresets {
		if p.ProviderType == providerType {
			return clonePreset(p), true
		}
	}
	return ProviderPreset{}, false
}

func clonePreset(p ProviderPreset) ProviderPreset {
	cp := p
	cp.AllowedWireAPIs = append([]store.WireAPI(nil), p.AllowedWireAPIs...)
	cp.AllowedAuthTypes = append([]store.AuthType(nil), p.AllowedAuthTypes...)
	if len(p.RecommendedModels) > 0 {
		cp.RecommendedModels = make([]RecommendedModel, len(p.RecommendedModels))
		for i, rm := range p.RecommendedModels {
			if rm.SupportsVision != nil {
				v := *rm.SupportsVision
				rm.SupportsVision = &v
			}
			cp.RecommendedModels[i] = rm
		}
	}
	if p.DefaultExtraConfig.PromptCaching != nil {
		v := *p.DefaultExtraConfig.PromptCaching
		cp.DefaultExtraConfig.PromptCaching = &v
	}
	if p.DefaultExtraConfig.SupportsVision != nil {
		v := *p.DefaultExtraConfig.SupportsVision
		cp.DefaultExtraConfig.SupportsVision = &v
	}
	if len(p.DefaultExtraConfig.CustomHeaders) > 0 {
		cp.DefaultExtraConfig.CustomHeaders = make(map[string]string, len(p.DefaultExtraConfig.CustomHeaders))
		for k, v := range p.DefaultExtraConfig.CustomHeaders {
			cp.DefaultExtraConfig.CustomHeaders[k] = v
		}
	}
	if p.ProviderType == store.ProviderTypeOpenCodeGo {
		cp.ModelPrefixRules = OpenCodeGoRules()
	}
	return cp
}

// IsReservedCustomHeader reports whether headerName is forbidden in extra_config.custom_headers.
func IsReservedCustomHeader(headerName string) bool {
	_, blocked := reservedCustomHeaders[strings.ToLower(strings.TrimSpace(headerName))]
	return blocked
}

// ParseExtraConfig decodes and validates extra_config_json into ProviderExtraConfig.
// Empty or "{}" input yields a zero-value ProviderExtraConfig with nil error.
func ParseExtraConfig(rawJSON string) (ProviderExtraConfig, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "{}" {
		return ProviderExtraConfig{}, nil
	}
	if !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return ProviderExtraConfig{}, fmt.Errorf("extra_config_json must be a valid JSON object: %w", ErrInvalidProviderSpec)
	}

	var cfg ProviderExtraConfig
	if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
		return ProviderExtraConfig{}, fmt.Errorf("decode extra_config_json: %w", ErrInvalidProviderSpec)
	}
	if err := validateExtraConfig(cfg); err != nil {
		return ProviderExtraConfig{}, err
	}
	return cfg, nil
}

func validateExtraConfig(cfg ProviderExtraConfig) error {
	if !cfg.ThinkingLevel.IsValid() {
		return fmt.Errorf("unsupported thinking_level %q: %w", cfg.ThinkingLevel, ErrInvalidProviderSpec)
	}
	if cfg.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must be >= 0: %w", ErrInvalidProviderSpec)
	}
	if cfg.ThinkingBudget < 0 {
		return fmt.Errorf("thinking_budget must be >= 0: %w", ErrInvalidProviderSpec)
	}
	if cfg.NumCtx < 0 {
		return fmt.Errorf("num_ctx must be >= 0: %w", ErrInvalidProviderSpec)
	}
	if cfg.ContextWindow < 0 {
		return fmt.Errorf("context_window must be >= 0: %w", ErrInvalidProviderSpec)
	}
	if !cfg.CacheTTL.IsValid() {
		return fmt.Errorf("unsupported cache_ttl %q: %w", cfg.CacheTTL, ErrInvalidProviderSpec)
	}
	if !cfg.PromptCacheKeyMode.IsValid() {
		return fmt.Errorf("unsupported prompt_cache_key_mode %q: %w", cfg.PromptCacheKeyMode, ErrInvalidProviderSpec)
	}
	if affHeader := strings.TrimSpace(cfg.SessionAffinityHeader); affHeader != "" {
		if strings.ContainsAny(affHeader, " \t\r\n:") {
			return fmt.Errorf("session_affinity_header contains invalid characters %q: %w", affHeader, ErrInvalidProviderSpec)
		}
		if IsReservedCustomHeader(affHeader) {
			return fmt.Errorf("session_affinity_header %q is reserved and cannot be used: %w", affHeader, ErrReservedHeader)
		}
	}
	if summary := strings.ToLower(strings.TrimSpace(cfg.ReasoningSummary)); summary != "" {
		switch summary {
		case "auto", "concise", "detailed":
		default:
			return fmt.Errorf("unsupported reasoning_summary %q: %w", cfg.ReasoningSummary, ErrInvalidProviderSpec)
		}
	}
	for k, v := range cfg.CustomHeaders {
		name := strings.TrimSpace(k)
		if name == "" {
			return fmt.Errorf("custom_headers contains empty header name: %w", ErrInvalidProviderSpec)
		}
		if strings.ContainsAny(name, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("custom_headers contains invalid characters in header %q: %w", name, ErrInvalidProviderSpec)
		}
		if IsReservedCustomHeader(name) {
			return fmt.Errorf("header %q is reserved and cannot be overridden: %w", name, ErrReservedHeader)
		}
	}
	return nil
}

// ValidateProviderSpec validates provider_type, wire_api, auth_type, their allowed
// combination matrix, and extra_config_json (including rejecting reserved security headers).
func ValidateProviderSpec(
	providerType store.ProviderType,
	wireAPI store.WireAPI,
	authType store.AuthType,
	extraConfigJSON string,
) error {
	if !providerType.IsValid() {
		return fmt.Errorf("unsupported provider_type %q: %w", providerType, ErrInvalidProviderSpec)
	}
	if !wireAPI.IsValid() {
		return fmt.Errorf("unsupported wire_api %q: %w", wireAPI, ErrInvalidProviderSpec)
	}
	if !authType.IsValid() {
		return fmt.Errorf("unsupported auth_type %q: %w", authType, ErrInvalidProviderSpec)
	}
	if !providerType.SupportsWireAPI(wireAPI) {
		return fmt.Errorf("provider_type %q does not support wire_api %q: %w", providerType, wireAPI, ErrInvalidProviderSpec)
	}
	if !providerType.SupportsAuthType(authType) {
		return fmt.Errorf("provider_type %q does not support auth_type %q: %w", providerType, authType, ErrInvalidProviderSpec)
	}
	if _, err := ParseExtraConfig(extraConfigJSON); err != nil {
		return err
	}
	return nil
}
