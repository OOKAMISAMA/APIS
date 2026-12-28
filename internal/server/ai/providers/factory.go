package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	officialOpenAIHost     = "api.openai.com"
	defaultAnthropicVer    = "2023-06-01"
	maxAnthropicCacheBreak = 3
)

// CodexTokenProvider is the minimal interface ClientFactory needs from CodexOAuthManager.
// *oauth.CodexOAuthManager satisfies this interface directly.
type CodexTokenProvider interface {
	GetValidToken(callerCtx context.Context, providerID string) (oauth.TokenPair, error)
	ForceRefresh(callerCtx context.Context, providerID, failedAccessToken string) (oauth.TokenPair, error)
	PeekPendingOAuth(id string) (*oauth.PendingOAuthCredentials, error)
}

var _ CodexTokenProvider = (*oauth.CodexOAuthManager)(nil)

// DraftProviderConfig describes an unsaved provider configuration (e.g. from POST /test).
type DraftProviderConfig struct {
	ProviderID      string
	ProviderType    store.ProviderType
	WireAPI         store.WireAPI
	AuthType        store.AuthType
	BaseURL         string
	APIKey          string // plaintext API key for unsaved drafts
	PendingOAuthID  string // temporary pending_oauth_id for unsaved Codex drafts (Peek only)
	ModelID         string
	Temperature     *float64
	MaxToolSteps    int
	ExtraConfigJSON string
}

// FactoryOption customizes ClientFactory construction (primarily for dependency injection & tests).
type FactoryOption func(*ClientFactory)

// WithHTTPClientBuilder overrides how *http.Client is built per ProviderType.
func WithHTTPClientBuilder(fn func(store.ProviderType) (*http.Client, error)) FactoryOption {
	return func(f *ClientFactory) {
		f.httpClientBuilder = fn
	}
}

// WithTransportPool injects a shared SSRF-isolated netguard.TransportPool so ClientFactory,
// ModelFetcher, and CodexOAuthManager reuse the same bounded connection pools.
func WithTransportPool(pool *netguard.TransportPool) FactoryOption {
	return func(f *ClientFactory) {
		if pool != nil {
			f.pool = pool
			f.ownsPool = false
		}
	}
}

// WithDriver overrides the wire.Driver registered for wireAPI (useful for unit testing).
func WithDriver(wireAPI store.WireAPI, driver wire.Driver) FactoryOption {
	return func(f *ClientFactory) {
		if driver != nil {
			f.drivers[wireAPI] = driver
		}
	}
}

// WithUsageRecorder configures an asynchronous usage.EventSink that wraps every
// client returned by BuildFromProvider (never BuildFromDraft) with usage.RecordingClient.
func WithUsageRecorder(sink usage.EventSink) FactoryOption {
	return func(f *ClientFactory) {
		f.usageRecorder = sink
	}
}

// ClientFactory assembles protocol-agnostic wire.LLMClient instances for all 7 provider
// presets, binding provider-specific CompatFlags, netguard.SafeHTTPClient policies, and
// Codex OAuth dynamic token injection + 401 single-retry wrapping.
type ClientFactory struct {
	netCfg        netguard.Config
	encryptor     *store.Encryptor
	oauthMgr      CodexTokenProvider
	usageRecorder usage.EventSink
	drivers       map[store.WireAPI]wire.Driver

	pool     *netguard.TransportPool
	ownsPool bool

	httpClientBuilder func(store.ProviderType) (*http.Client, error)

	clientsMu   sync.Mutex
	httpClients map[store.ProviderType]*http.Client
}

// NewClientFactory initializes a ClientFactory with all 5 pure-Go Wire drivers and
// netguard SSRF policy configuration.
func NewClientFactory(
	netCfg netguard.Config,
	encryptor *store.Encryptor,
	oauthMgr CodexTokenProvider,
	opts ...FactoryOption,
) (*ClientFactory, error) {
	if netCfg.Policy == "" {
		netCfg.Policy = netguard.PolicyBalanced
	}
	if !netCfg.Policy.IsValid() {
		return nil, fmt.Errorf("new client factory: %w", netguard.ErrInvalidPolicy)
	}
	if len(netCfg.AllowedPrivateHosts) > 0 {
		if _, err := netguard.ParseAllowedPrivateHosts(netCfg.AllowedPrivateHosts...); err != nil {
			return nil, fmt.Errorf("new client factory: %w", err)
		}
	}

	f := &ClientFactory{
		netCfg:    netCfg,
		encryptor: encryptor,
		oauthMgr:  oauthMgr,
		drivers: map[store.WireAPI]wire.Driver{
			store.WireAPIOpenAIChat:        wire.NewOpenAIChatDriver(),
			store.WireAPIOpenAIResponses:   wire.NewOpenAIResponsesDriver(),
			store.WireAPIAnthropicMessages: wire.NewAnthropicMessagesDriver(),
			store.WireAPIGeminiGenerate:    wire.NewGeminiGenerateDriver(),
			store.WireAPIOllamaChat:        wire.NewOllamaChatDriver(),
		},
		httpClients: make(map[store.ProviderType]*http.Client),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	if f.pool == nil && f.httpClientBuilder == nil {
		pool, err := netguard.NewTransportPool(netCfg)
		if err != nil {
			return nil, fmt.Errorf("new client factory: init transport pool: %w", err)
		}
		f.pool = pool
		f.ownsPool = true
	}
	return f, nil
}

// Close closes idle HTTP connections when ClientFactory owns its internal TransportPool.
// When a shared TransportPool was injected via WithTransportPool, Close is a no-op so the
// pool owner manages its lifecycle.
func (f *ClientFactory) Close() {
	if f == nil {
		return
	}
	if f.ownsPool && f.pool != nil {
		f.pool.Close()
	}
}

// BuildFromProvider builds a wire.LLMClient from a persisted store.LLMProvider record.
func (f *ClientFactory) BuildFromProvider(provider *store.LLMProvider) (wire.LLMClient, error) {
	if provider == nil {
		return nil, fmt.Errorf("build llm client: nil provider: %w", ErrInvalidProviderSpec)
	}

	cp := *provider
	cp.ApplyDefaults()

	if err := ValidateProviderSpec(cp.ProviderType, cp.WireAPI, cp.AuthType, cp.ExtraConfigJSON); err != nil {
		return nil, fmt.Errorf("build llm client: %w", err)
	}
	extra, err := ParseExtraConfig(cp.ExtraConfigJSON)
	if err != nil {
		return nil, fmt.Errorf("build llm client: %w", err)
	}

	baseURL := strings.TrimSpace(cp.BaseURL)
	if baseURL == "" {
		if preset, ok := GetPreset(cp.ProviderType); ok {
			baseURL = preset.DefaultBaseURL
		}
	}
	modelID := strings.TrimSpace(cp.ModelID)

	driver, ok := f.drivers[cp.WireAPI]
	if !ok || driver == nil {
		return nil, fmt.Errorf("build llm client: wire_api %q: %w", cp.WireAPI, wire.ErrUnsupportedWireAPI)
	}

	httpClient, err := f.httpClientFor(cp.ProviderType)
	if err != nil {
		return nil, fmt.Errorf("build llm client: %w", err)
	}

	temp := cp.Temperature
	cfg := buildDriverConfig(
		cp.ProviderType,
		cp.WireAPI,
		cp.AuthType,
		baseURL,
		modelID,
		&temp,
		extra,
		httpClient,
	)

	var client wire.LLMClient
	switch cp.AuthType {
	case store.AuthTypeAPIKey:
		if strings.TrimSpace(cp.APIKeyEncrypted) != "" {
			if err := validateAPIKeyBoundOrigin(&cp, baseURL); err != nil {
				return nil, fmt.Errorf("build llm client: %w", err)
			}
			if f.encryptor == nil {
				return nil, fmt.Errorf("build llm client: %w", ErrCredentialDecrypt)
			}
			plaintext, decErr := f.encryptor.Decrypt(cp.APIKeyEncrypted)
			if decErr != nil {
				// Never leak ciphertext or master key details.
				return nil, fmt.Errorf("failed to decrypt provider credentials: %w", ErrCredentialDecrypt)
			}
			cfg.APIKey = strings.TrimSpace(plaintext)
		}
		client = &driverLLMClient{driver: driver, cfg: cfg}

	case store.AuthTypeNone:
		cfg.APIKey = ""
		client = &driverLLMClient{driver: driver, cfg: cfg}

	case store.AuthTypeOAuthCodex:
		if f.oauthMgr == nil {
			return nil, fmt.Errorf("build codex llm client: oauth manager not configured: %w", oauth.ErrOAuthNotConnected)
		}
		if strings.TrimSpace(cp.ID) == "" {
			return nil, fmt.Errorf("build codex llm client: missing provider_id: %w", ErrInvalidProviderSpec)
		}
		client = &codexLLMClient{
			driver:     driver,
			baseCfg:    cfg,
			providerID: strings.TrimSpace(cp.ID),
			oauthMgr:   f.oauthMgr,
		}

	default:
		return nil, fmt.Errorf("build llm client: unsupported auth_type %q: %w", cp.AuthType, ErrInvalidProviderSpec)
	}

	if f.usageRecorder != nil {
		return usage.NewRecordingClient(client, usage.ProviderMeta{
			ProviderID:     strings.TrimSpace(cp.ID),
			ProviderName:   strings.TrimSpace(cp.Name),
			ProviderType:   string(cp.ProviderType),
			WireAPI:        string(cp.WireAPI),
			DefaultModelID: modelID,
		}, f.usageRecorder), nil
	}
	return client, nil
}

// validateAPIKeyBoundOrigin enforces B-2 defense-in-depth: before decrypting or
// using a persisted API key, its persisted api_key_bound_origin must match the
// canonical origin of effectiveBaseURL.
func validateAPIKeyBoundOrigin(provider *store.LLMProvider, effectiveBaseURL string) error {
	if provider == nil || strings.TrimSpace(provider.APIKeyEncrypted) == "" {
		return nil
	}
	bound := strings.TrimSpace(provider.APIKeyBoundOrigin)
	if bound == "" {
		return fmt.Errorf("api key missing bound_origin: %w", ErrCredentialOriginMismatch)
	}
	curOrigin := store.NormalizeBaseURLOrigin(effectiveBaseURL)
	if curOrigin == "" || bound != curOrigin {
		return fmt.Errorf("api key bound origin %q does not match provider base_url origin %q: %w",
			bound, curOrigin, ErrCredentialOriginMismatch)
	}
	return nil
}

// BuildFromDraft builds an ephemeral wire.LLMClient for an unsaved configuration
// (e.g. POST /api/v1/settings/llm-providers/test).
//
// For unsaved Codex drafts carrying pending_oauth_id, credentials are borrowed via
// PeekPendingOAuth (read-only, NOT consumed) so administrators can test repeatedly
// before saving.
func (f *ClientFactory) BuildFromDraft(draft DraftProviderConfig) (wire.LLMClient, error) {
	providerType := draft.ProviderType
	if strings.TrimSpace(string(providerType)) == "" {
		providerType = store.ProviderTypeOpenAI
	}
	preset, ok := GetPreset(providerType)
	if !ok {
		return nil, fmt.Errorf("build draft llm client: %q: %w", providerType, ErrUnsupportedProvider)
	}

	modelID := strings.TrimSpace(draft.ModelID)
	if modelID == "" {
		modelID = preset.DefaultModelID
	}

	wireAPI := draft.WireAPI
	baseURL := strings.TrimSpace(draft.BaseURL)
	if providerType == store.ProviderTypeOpenCodeGo {
		resolvedWire, resolvedBase := ResolveOpenCodeGoDefaults(modelID)
		if strings.TrimSpace(string(wireAPI)) == "" {
			wireAPI = resolvedWire
		}
		if baseURL == "" {
			baseURL = resolvedBase
		}
	}
	if strings.TrimSpace(string(wireAPI)) == "" {
		wireAPI = preset.DefaultWireAPI
	}
	if baseURL == "" {
		baseURL = preset.DefaultBaseURL
	}

	authType := draft.AuthType
	if strings.TrimSpace(string(authType)) == "" {
		switch providerType {
		case store.ProviderTypeCodex:
			authType = store.AuthTypeOAuthCodex
		case store.ProviderTypeOpenAI, store.ProviderTypeOllamaPro:
			if strings.TrimSpace(draft.APIKey) == "" {
				authType = store.AuthTypeNone
			} else {
				authType = store.AuthTypeAPIKey
			}
		default:
			authType = preset.DefaultAuthType
		}
	}

	extraJSON := strings.TrimSpace(draft.ExtraConfigJSON)
	if extraJSON == "" {
		extraJSON = "{}"
	}
	if err := ValidateProviderSpec(providerType, wireAPI, authType, extraJSON); err != nil {
		return nil, fmt.Errorf("build draft llm client: %w", err)
	}
	extra, err := ParseExtraConfig(extraJSON)
	if err != nil {
		return nil, fmt.Errorf("build draft llm client: %w", err)
	}

	driver, ok := f.drivers[wireAPI]
	if !ok || driver == nil {
		return nil, fmt.Errorf("build draft llm client: wire_api %q: %w", wireAPI, wire.ErrUnsupportedWireAPI)
	}

	httpClient, err := f.httpClientFor(providerType)
	if err != nil {
		return nil, fmt.Errorf("build draft llm client: %w", err)
	}

	cfg := buildDriverConfig(
		providerType,
		wireAPI,
		authType,
		baseURL,
		modelID,
		draft.Temperature,
		extra,
		httpClient,
	)

	switch authType {
	case store.AuthTypeAPIKey:
		cfg.APIKey = strings.TrimSpace(draft.APIKey)
		return &driverLLMClient{driver: driver, cfg: cfg}, nil

	case store.AuthTypeNone:
		cfg.APIKey = ""
		return &driverLLMClient{driver: driver, cfg: cfg}, nil

	case store.AuthTypeOAuthCodex:
		if f.oauthMgr == nil {
			return nil, fmt.Errorf("build draft codex llm client: oauth manager not configured: %w", oauth.ErrOAuthNotConnected)
		}
		if pendingID := strings.TrimSpace(draft.PendingOAuthID); pendingID != "" {
			creds, peekErr := f.oauthMgr.PeekPendingOAuth(pendingID)
			if peekErr != nil {
				return nil, fmt.Errorf("build draft codex llm client: %w", peekErr)
			}
			cfg.APIKey = creds.AccessToken
			cfg.AccountID = creds.AccountID
			return &driverLLMClient{driver: driver, cfg: cfg}, nil
		}
		if provID := strings.TrimSpace(draft.ProviderID); provID != "" {
			return &codexLLMClient{
				driver:     driver,
				baseCfg:    cfg,
				providerID: provID,
				oauthMgr:   f.oauthMgr,
			}, nil
		}
		return nil, fmt.Errorf("build draft codex llm client: missing oauth credentials: %w", oauth.ErrOAuthNotConnected)

	default:
		return nil, fmt.Errorf("build draft llm client: unsupported auth_type %q: %w", authType, ErrInvalidProviderSpec)
	}
}

// BuildDriverConfig exposes the resolved wire.DriverConfig (CompatFlags + defaults)
// for a given provider specification without requiring credential decryption.
func BuildDriverConfig(
	providerType store.ProviderType,
	wireAPI store.WireAPI,
	authType store.AuthType,
	baseURL, modelID string,
	temperature *float64,
	extra ProviderExtraConfig,
	httpClient *http.Client,
) wire.DriverConfig {
	return buildDriverConfig(providerType, wireAPI, authType, baseURL, modelID, temperature, extra, httpClient)
}

// SupportsVisionForProvider reports whether provider's resolved configuration
// supports vision/image inputs without decrypting secrets or building clients.
func SupportsVisionForProvider(provider *store.LLMProvider) bool {
	if provider == nil {
		return false
	}
	cp := *provider
	cp.ApplyDefaults()
	extra, _ := ParseExtraConfig(cp.ExtraConfigJSON)
	return ResolveSupportsVision(string(cp.ProviderType), strings.TrimSpace(cp.ModelID), &extra)
}

// SupportsAffinityRoutingForProvider reports whether provider's resolved configuration
// actually transmits an affinity key/header upstream without decrypting secrets or building clients.
func SupportsAffinityRoutingForProvider(provider *store.LLMProvider) bool {
	if provider == nil {
		return false
	}
	cp := *provider
	cp.ApplyDefaults()
	extra, err := ParseExtraConfig(cp.ExtraConfigJSON)
	if err != nil {
		return false
	}
	baseURL := strings.TrimSpace(cp.BaseURL)
	if baseURL == "" {
		if preset, ok := GetPreset(cp.ProviderType); ok {
			baseURL = preset.DefaultBaseURL
		}
	}
	cfg := buildDriverConfig(
		cp.ProviderType,
		cp.WireAPI,
		cp.AuthType,
		baseURL,
		strings.TrimSpace(cp.ModelID),
		nil,
		extra,
		nil,
	)
	return cfg.SupportsAffinityRouting()
}

func (f *ClientFactory) httpClientFor(providerType store.ProviderType) (*http.Client, error) {
	if f.httpClientBuilder != nil {
		return f.httpClientBuilder(providerType)
	}

	f.clientsMu.Lock()
	if client, ok := f.httpClients[providerType]; ok {
		f.clientsMu.Unlock()
		return client, nil
	}
	f.clientsMu.Unlock()

	if f.pool == nil {
		pool, err := netguard.NewTransportPool(f.netCfg)
		if err != nil {
			return nil, fmt.Errorf("create transport pool for %q: %w", providerType, err)
		}
		f.clientsMu.Lock()
		if f.pool == nil {
			f.pool = pool
			f.ownsPool = true
		} else {
			pool.Close()
		}
		f.clientsMu.Unlock()
	}

	client, err := f.pool.HTTPClientFor(providerType, 0)
	if err != nil {
		return nil, fmt.Errorf("create safe http client for %q: %w", providerType, err)
	}

	f.clientsMu.Lock()
	if existing, ok := f.httpClients[providerType]; ok {
		f.clientsMu.Unlock()
		return existing, nil
	}
	f.httpClients[providerType] = client
	f.clientsMu.Unlock()
	return client, nil
}

// buildDriverConfig constructs a wire.DriverConfig with all 7 provider-specific
// CompatFlags and default parameters per docs/designs/design-llm-providers.md Section 3.3.
func buildDriverConfig(
	providerType store.ProviderType,
	wireAPI store.WireAPI,
	authType store.AuthType,
	baseURL, modelID string,
	temperature *float64,
	extra ProviderExtraConfig,
	httpClient *http.Client,
) wire.DriverConfig {
	var tempCopy *float64
	if temperature != nil {
		v := *temperature
		tempCopy = &v
	}

	var promptCachingCopy *bool
	if extra.PromptCaching != nil {
		v := *extra.PromptCaching
		promptCachingCopy = &v
	}

	var headersCopy map[string]string
	if len(extra.CustomHeaders) > 0 {
		headersCopy = make(map[string]string, len(extra.CustomHeaders))
		for k, v := range extra.CustomHeaders {
			headersCopy[strings.TrimSpace(k)] = v
		}
	}

	resolvedVision := ResolveSupportsVision(string(providerType), strings.TrimSpace(modelID), &extra)

	cfg := wire.DriverConfig{
		ProviderType:     providerType,
		WireAPI:          wireAPI,
		AuthType:         authType,
		BaseURL:          strings.TrimSpace(baseURL),
		ModelID:          strings.TrimSpace(modelID),
		Temperature:      tempCopy,
		MaxTokens:        extra.MaxTokens,
		ThinkingLevel:    extra.ThinkingLevel,
		ThinkingBudget:   extra.ThinkingBudget,
		NumCtx:           extra.NumCtx,
		PromptCaching:    promptCachingCopy,
		SupportsVision:   boolPtr(resolvedVision),
		ReasoningSummary: strings.TrimSpace(extra.ReasoningSummary),
		ExtraHeaders:     headersCopy,
		HTTPClient:       httpClient,
	}
	cfg.Compat.CacheTTL = extra.CacheTTL
	cfg.Compat.PromptCacheKeyMode = extra.PromptCacheKeyMode
	cfg.Compat.SessionAffinityHeader = strings.TrimSpace(extra.SessionAffinityHeader)

	switch providerType {
	case store.ProviderTypeOpenAI:
		official := isOfficialOpenAIHost(cfg.BaseURL)
		if wireAPI == store.WireAPIOpenAIResponses {
			// In openai_responses, SupportsStore=false/nil sends `store: false`.
			cfg.Compat.SupportsStore = boolPtr(false)
			cfg.Compat.SupportsDeveloperRole = true
		} else {
			cfg.Compat.SupportsUsageInStream = true
			cfg.Compat.ThinkingFormat = wire.ThinkingFormatReasoningEffort
			if official {
				cfg.Compat.MaxTokensField = wire.MaxTokensFieldCompletion
				// In openai_chat, SupportsStore=true explicitly emits `store: false`.
				cfg.Compat.SupportsStore = boolPtr(true)
				cfg.Compat.SupportsDeveloperRole = true
			} else {
				// Conservative defaults for third-party OpenAI-compatible gateways.
				cfg.Compat.MaxTokensField = wire.MaxTokensFieldLegacy
				cfg.Compat.SupportsStore = boolPtr(false)
				cfg.Compat.SupportsDeveloperRole = false
			}
		}

	case store.ProviderTypeClaude:
		if cfg.MaxTokens <= 0 {
			cfg.MaxTokens = DefaultClaudeMaxTokens
		}
		if cfg.PromptCaching == nil {
			cfg.PromptCaching = boolPtr(true)
		}
		cfg.Compat.AnthropicVersion = defaultAnthropicVer
		cfg.Compat.MaxCacheControlBreakpoints = maxAnthropicCacheBreak

	case store.ProviderTypeGemini:
		// GeminiGenerateDriver natively distinguishes Gemini 3+/4+ (thinkingLevel & explicit
		// functionCall.id) vs Gemini 2.5 (thinkingBudget) by inspecting cfg.ModelID / req.Model.

	case store.ProviderTypeDeepSeek:
		cfg.Compat.MaxTokensField = wire.MaxTokensFieldLegacy
		cfg.Compat.SupportsStore = boolPtr(false)
		cfg.Compat.SupportsUsageInStream = true
		cfg.Compat.ThinkingFormat = wire.ThinkingFormatDeepSeek
		cfg.Compat.RequiresReasoningContentOnCurrentTurn = true
		cfg.Compat.StripReasoningOnHistoricalTurns = true

	case store.ProviderTypeOpenCodeGo:
		cfg.Compat.InjectOpenCodeSessionHeader = true
		cfg.Compat.DisablePromptCacheRetention = true
		switch wireAPI {
		case store.WireAPIOpenAIChat:
			cfg.Compat.MaxTokensField = wire.MaxTokensFieldLegacy
			cfg.Compat.SupportsStore = boolPtr(false)
			cfg.Compat.SupportsUsageInStream = true
			cfg.Compat.NormalizeReasoningField = "reasoning_content"
			lowerModel := strings.ToLower(cfg.ModelID)
			switch {
			case isOpenCodeQwenThinkingModel(lowerModel):
				cfg.Compat.ThinkingFormat = wire.ThinkingFormatQwen
			case strings.HasPrefix(lowerModel, "deepseek-"):
				cfg.Compat.ThinkingFormat = wire.ThinkingFormatDeepSeek
				cfg.Compat.RequiresReasoningContentOnCurrentTurn = true
				cfg.Compat.StripReasoningOnHistoricalTurns = true
			}
		case store.WireAPIOpenAIResponses:
			cfg.Compat.SupportsStore = boolPtr(false)
			cfg.Compat.SupportsDeveloperRole = true
		case store.WireAPIAnthropicMessages:
			if cfg.MaxTokens <= 0 {
				cfg.MaxTokens = DefaultClaudeMaxTokens
			}
			if cfg.PromptCaching == nil {
				cfg.PromptCaching = boolPtr(true)
			}
			cfg.Compat.AnthropicVersion = defaultAnthropicVer
			cfg.Compat.MaxCacheControlBreakpoints = maxAnthropicCacheBreak
		}

	case store.ProviderTypeOllamaPro:
		if cfg.NumCtx <= 0 {
			cfg.NumCtx = DefaultOllamaNumCtx
		}
		if wireAPI == store.WireAPIOpenAIChat {
			cfg.Compat.MaxTokensField = wire.MaxTokensFieldLegacy
			cfg.Compat.SupportsStore = boolPtr(false)
			cfg.Compat.SupportsUsageInStream = true
		}

	case store.ProviderTypeCodex:
		cfg.Compat.CodexMode = true
		cfg.Compat.SupportsStore = boolPtr(false)
		cfg.Compat.SupportsDeveloperRole = true
		if cfg.ReasoningSummary == "" {
			cfg.ReasoningSummary = "auto"
		}
	}

	return cfg
}

func isOfficialOpenAIHost(rawBaseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimRight(u.Hostname(), "."), officialOpenAIHost)
}

func isOpenCodeQwenThinkingModel(lowerModel string) bool {
	return strings.HasPrefix(lowerModel, "qwen3.5-plus") || strings.HasPrefix(lowerModel, "qwen3.6-plus")
}

// driverLLMClient adapts a stateless wire.Driver + static DriverConfig to wire.LLMClient.
type driverLLMClient struct {
	driver wire.Driver
	cfg    wire.DriverConfig
}

var (
	_ wire.LLMClient       = (*driverLLMClient)(nil)
	_ wire.AffinityCapable = (*driverLLMClient)(nil)
	_ wire.VisionCapable   = (*driverLLMClient)(nil)
)

func (c *driverLLMClient) SupportsAffinityRouting() bool {
	return c.cfg.SupportsAffinityRouting()
}

func (c *driverLLMClient) SupportsVision() bool {
	return c.cfg.SupportsVisionEnabled()
}

func (c *driverLLMClient) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	return c.driver.StreamChat(ctx, c.cfg, req, onEvent)
}

func (c *driverLLMClient) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	return c.driver.TestConnection(ctx, c.cfg)
}

// codexLLMClient wraps a Codex wire.Driver with dynamic OAuth token injection and
// one-shot automatic 401 refresh + retry (only before any streaming events are emitted).
type codexLLMClient struct {
	driver     wire.Driver
	baseCfg    wire.DriverConfig
	providerID string
	oauthMgr   CodexTokenProvider
}

var (
	_ wire.LLMClient       = (*codexLLMClient)(nil)
	_ wire.AffinityCapable = (*codexLLMClient)(nil)
	_ wire.VisionCapable   = (*codexLLMClient)(nil)
)

func (c *codexLLMClient) SupportsAffinityRouting() bool {
	return c.baseCfg.SupportsAffinityRouting()
}

func (c *codexLLMClient) SupportsVision() bool {
	return c.baseCfg.SupportsVisionEnabled()
}

func validateTokenBoundOrigin(tok oauth.TokenPair, baseURL string) error {
	if tok.BoundOrigin == "" {
		return nil
	}
	curOrigin := store.NormalizeBaseURLOrigin(baseURL)
	if curOrigin == "" || curOrigin != tok.BoundOrigin {
		return fmt.Errorf("codex client base_url origin mismatch: %w", oauth.ErrOAuthOriginMismatch)
	}
	return nil
}

func (c *codexLLMClient) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	tok, err := c.oauthMgr.GetValidToken(ctx, c.providerID)
	if err != nil {
		return nil, fmt.Errorf("codex stream chat get token: %w", err)
	}
	if err := validateTokenBoundOrigin(tok, c.baseCfg.BaseURL); err != nil {
		return nil, err
	}

	cfg := c.baseCfg
	cfg.APIKey = tok.AccessToken
	cfg.AccountID = tok.AccountID

	emittedStreamData := false
	var deferredErrorEvent *wire.StreamEvent
	wrappedOnEvent := func(ev wire.StreamEvent) {
		if ev.Type == wire.StreamEventError && !emittedStreamData {
			evCopy := ev
			deferredErrorEvent = &evCopy
			return
		}
		emittedStreamData = true
		if onEvent != nil {
			onEvent(ev)
		}
	}

	resp, err := c.driver.StreamChat(ctx, cfg, req, wrappedOnEvent)
	if err == nil {
		return resp, nil
	}
	if emittedStreamData || !isRetryableCodexAuthError(err) {
		if deferredErrorEvent != nil && onEvent != nil {
			onEvent(*deferredErrorEvent)
		}
		return resp, err
	}

	refreshed, refreshErr := c.oauthMgr.ForceRefresh(ctx, c.providerID, tok.AccessToken)
	if refreshErr != nil {
		if deferredErrorEvent != nil && onEvent != nil {
			onEvent(*deferredErrorEvent)
		}
		return nil, fmt.Errorf("codex stream chat refresh after 401: %w", refreshErr)
	}
	if err := validateTokenBoundOrigin(refreshed, c.baseCfg.BaseURL); err != nil {
		return nil, err
	}

	cfg.APIKey = refreshed.AccessToken
	cfg.AccountID = refreshed.AccountID
	return c.driver.StreamChat(ctx, cfg, req, onEvent)
}

func (c *codexLLMClient) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	tok, err := c.oauthMgr.GetValidToken(ctx, c.providerID)
	if err != nil {
		return nil, fmt.Errorf("codex test connection get token: %w", err)
	}
	if err := validateTokenBoundOrigin(tok, c.baseCfg.BaseURL); err != nil {
		return nil, err
	}

	cfg := c.baseCfg
	cfg.APIKey = tok.AccessToken
	cfg.AccountID = tok.AccountID

	res, err := c.driver.TestConnection(ctx, cfg)
	if err == nil || !isRetryableCodexAuthError(err) {
		return res, err
	}

	refreshed, refreshErr := c.oauthMgr.ForceRefresh(ctx, c.providerID, tok.AccessToken)
	if refreshErr != nil {
		return nil, fmt.Errorf("codex test connection refresh after 401: %w", refreshErr)
	}
	if err := validateTokenBoundOrigin(refreshed, c.baseCfg.BaseURL); err != nil {
		return nil, err
	}

	cfg.APIKey = refreshed.AccessToken
	cfg.AccountID = refreshed.AccountID
	return c.driver.TestConnection(ctx, cfg)
}

func isRetryableCodexAuthError(err error) bool {
	if err == nil || !errors.Is(err, wire.ErrAuth) {
		return false
	}
	var apiErr *wire.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusUnauthorized
	}
	return true
}
