package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// ModelSource indicates where the returned model list originated.
type ModelSource string

const (
	ModelSourceRemote         ModelSource = "remote"
	ModelSourcePreset         ModelSource = "preset"
	ModelSourcePresetFallback ModelSource = "preset_fallback"
)

// FetchModelsRequest carries the draft or persisted provider parameters for model discovery.
type FetchModelsRequest struct {
	ProviderID     string             `json:"provider_id,omitempty"`
	ProviderType   store.ProviderType `json:"provider_type,omitempty"`
	WireAPI        store.WireAPI      `json:"wire_api,omitempty"`
	AuthType       store.AuthType     `json:"auth_type,omitempty"`
	BaseURL        string             `json:"base_url,omitempty"`
	APIKey         string             `json:"api_key,omitempty"`
	PendingOAuthID string             `json:"pending_oauth_id,omitempty"`
	ModelID        string             `json:"model_id,omitempty"`
}

// FetchModelsResult is the normalized response returned by ModelFetcher.FetchModels.
type FetchModelsResult struct {
	Source  ModelSource        `json:"source"`
	Models  []RecommendedModel `json:"models"`
	Warning string             `json:"warning,omitempty"`
}

// ModelFetcherOption customizes ModelFetcher construction.
type ModelFetcherOption func(*ModelFetcher)

// WithModelFetcherHTTPClientBuilder overrides how *http.Client is built per ProviderType.
func WithModelFetcherHTTPClientBuilder(fn func(store.ProviderType) (*http.Client, error)) ModelFetcherOption {
	return func(f *ModelFetcher) {
		f.httpClientBuilder = fn
	}
}

// WithModelFetcherTransportPool injects a shared SSRF-isolated netguard.TransportPool so
// ModelFetcher reuses pooled connections instead of allocating per-call http.Transports.
func WithModelFetcherTransportPool(pool *netguard.TransportPool) ModelFetcherOption {
	return func(f *ModelFetcher) {
		if pool != nil {
			f.pool = pool
			f.ownsPool = false
		}
	}
}

// WithModelFetcherTimeout overrides the default 10-second total timeout.
func WithModelFetcherTimeout(timeout time.Duration) ModelFetcherOption {
	return func(f *ModelFetcher) {
		if timeout > 0 {
			f.timeout = timeout
		}
	}
}

// WithModelFetcherStore attaches a provider repository and encryptor so FetchModels
// can resolve stored credentials when ProviderID is passed with an empty APIKey.
func WithModelFetcherStore(repo store.LLMProviderRepository, encryptor *store.Encryptor) ModelFetcherOption {
	return func(f *ModelFetcher) {
		f.repo = repo
		f.encryptor = encryptor
	}
}

// ModelFetcher discovers available models from Ollama (/api/tags), OpenAI-compatible
// gateways (/models), or built-in provider presets, enforcing SSRF protection and a 10s timeout.
type ModelFetcher struct {
	netCfg            netguard.Config
	timeout           time.Duration
	repo              store.LLMProviderRepository
	encryptor         *store.Encryptor
	pool              *netguard.TransportPool
	ownsPool          bool
	httpClientBuilder func(store.ProviderType) (*http.Client, error)
}

// NewModelFetcher creates a ModelFetcher bound to netCfg with a 10-second total timeout.
func NewModelFetcher(netCfg netguard.Config, opts ...ModelFetcherOption) (*ModelFetcher, error) {
	if netCfg.Policy == "" {
		netCfg.Policy = netguard.PolicyBalanced
	}
	if !netCfg.Policy.IsValid() {
		return nil, fmt.Errorf("new model fetcher: %w", netguard.ErrInvalidPolicy)
	}
	if len(netCfg.AllowedPrivateHosts) > 0 {
		if _, err := netguard.ParseAllowedPrivateHosts(netCfg.AllowedPrivateHosts...); err != nil {
			return nil, fmt.Errorf("new model fetcher: %w", err)
		}
	}

	f := &ModelFetcher{
		netCfg:  netCfg,
		timeout: netguard.DefaultModelsTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	if f.pool == nil && f.httpClientBuilder == nil {
		pool, err := netguard.NewTransportPool(netCfg)
		if err != nil {
			return nil, fmt.Errorf("new model fetcher: init transport pool: %w", err)
		}
		f.pool = pool
		f.ownsPool = true
	}
	return f, nil
}

// Close closes idle connections if ModelFetcher owns its internal TransportPool.
func (f *ModelFetcher) Close() {
	if f == nil {
		return
	}
	if f.ownsPool && f.pool != nil {
		f.pool.Close()
	}
}

// FetchModels resolves available models for req within a 10-second total timeout.
//
// Rules:
//   - claude / gemini / codex -> returns built-in preset models (source="preset").
//   - ollama_pro (ollama_chat) -> GET {base}/api/tags (stripping /v1 or /api/chat),
//     falling back to preset on unreachable/non-200 while surfacing SSRF errors.
//   - openai / deepseek / opencode_go (OpenAI-compatible wire) & ollama_pro (openai_chat) ->
//     GET {base}/models, gracefully falling back to preset_fallback + redacted warning on
//     network error, 404, or unsupported endpoint while surfacing SSRF policy errors.
func (f *ModelFetcher) FetchModels(ctx context.Context, req FetchModelsRequest) (*FetchModelsResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("fetch models: nil context: %w", ErrInvalidProviderSpec)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fetch models: %w", err)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	resolved, err := f.resolveRequest(fetchCtx, req)
	if err != nil {
		return nil, err
	}

	preset, ok := GetPreset(resolved.ProviderType)
	if !ok {
		return nil, fmt.Errorf("fetch models: unsupported provider_type %q: %w", resolved.ProviderType, ErrUnsupportedProvider)
	}

	switch resolved.ProviderType {
	case store.ProviderTypeClaude, store.ProviderTypeGemini, store.ProviderTypeCodex:
		return &FetchModelsResult{
			Source: ModelSourcePreset,
			Models: preset.RecommendedModels,
		}, nil

	case store.ProviderTypeOllamaPro:
		if resolved.WireAPI == store.WireAPIOpenAIChat {
			return f.fetchOpenAICompatModels(fetchCtx, resolved, preset)
		}
		return f.fetchOllamaTagsModels(fetchCtx, resolved, preset)

	case store.ProviderTypeOpenCodeGo:
		if resolved.WireAPI == store.WireAPIAnthropicMessages || resolved.WireAPI == store.WireAPIGeminiGenerate {
			return &FetchModelsResult{
				Source: ModelSourcePreset,
				Models: preset.RecommendedModels,
			}, nil
		}
		return f.fetchOpenAICompatModels(fetchCtx, resolved, preset)

	case store.ProviderTypeOpenAI, store.ProviderTypeDeepSeek:
		return f.fetchOpenAICompatModels(fetchCtx, resolved, preset)

	default:
		return &FetchModelsResult{
			Source: ModelSourcePreset,
			Models: preset.RecommendedModels,
		}, nil
	}
}

func (f *ModelFetcher) resolveRequest(ctx context.Context, req FetchModelsRequest) (FetchModelsRequest, error) {
	out := req
	out.ProviderID = strings.TrimSpace(out.ProviderID)
	out.BaseURL = strings.TrimSpace(out.BaseURL)
	out.APIKey = strings.TrimSpace(out.APIKey)

	if out.ProviderID != "" && f.repo != nil {
		saved, err := f.repo.GetByID(ctx, out.ProviderID)
		if err != nil {
			return FetchModelsRequest{}, fmt.Errorf("fetch models: load provider %q: %w", out.ProviderID, err)
		}
		saved.ApplyDefaults()
		if strings.TrimSpace(string(out.ProviderType)) == "" {
			out.ProviderType = saved.ProviderType
		}
		if strings.TrimSpace(string(out.WireAPI)) == "" {
			out.WireAPI = saved.WireAPI
		}
		if strings.TrimSpace(string(out.AuthType)) == "" {
			out.AuthType = saved.AuthType
		}
		if out.BaseURL == "" {
			out.BaseURL = strings.TrimSpace(saved.BaseURL)
		}
		if out.APIKey == "" && saved.AuthType == store.AuthTypeAPIKey && strings.TrimSpace(saved.APIKeyEncrypted) != "" {
			if err := validateAPIKeyBoundOrigin(saved, out.BaseURL); err != nil {
				return FetchModelsRequest{}, fmt.Errorf("fetch models: %w", err)
			}
			if f.encryptor == nil {
				return FetchModelsRequest{}, fmt.Errorf("fetch models: %w", ErrCredentialDecrypt)
			}
			decrypted, decErr := f.encryptor.Decrypt(saved.APIKeyEncrypted)
			if decErr != nil {
				return FetchModelsRequest{}, fmt.Errorf("failed to decrypt provider credentials: %w", ErrCredentialDecrypt)
			}
			out.APIKey = strings.TrimSpace(decrypted)
		}
	}

	if strings.TrimSpace(string(out.ProviderType)) == "" {
		out.ProviderType = store.ProviderTypeOpenAI
	}
	preset, ok := GetPreset(out.ProviderType)
	if !ok {
		return FetchModelsRequest{}, fmt.Errorf("fetch models: unsupported provider_type %q: %w", out.ProviderType, ErrUnsupportedProvider)
	}

	if out.ProviderType == store.ProviderTypeOpenCodeGo && strings.TrimSpace(out.ModelID) != "" {
		w, b := ResolveOpenCodeGoDefaults(out.ModelID)
		if strings.TrimSpace(string(out.WireAPI)) == "" {
			out.WireAPI = w
		}
		if out.BaseURL == "" {
			out.BaseURL = b
		}
	}
	if strings.TrimSpace(string(out.WireAPI)) == "" {
		out.WireAPI = preset.DefaultWireAPI
	}
	if out.BaseURL == "" {
		out.BaseURL = preset.DefaultBaseURL
	}
	return out, nil
}

func (f *ModelFetcher) httpClientFor(providerType store.ProviderType) (*http.Client, error) {
	if f.httpClientBuilder != nil {
		return f.httpClientBuilder(providerType)
	}
	return f.pool.HTTPClientFor(providerType, f.timeout)
}

func (f *ModelFetcher) fetchOllamaTagsModels(
	ctx context.Context,
	req FetchModelsRequest,
	preset ProviderPreset,
) (*FetchModelsResult, error) {
	endpoint, err := normalizeOllamaTagsURL(req.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("fetch ollama models: %w", err)
	}

	body, statusCode, reqErr := f.doGetJSON(ctx, req.ProviderType, endpoint, req.APIKey)
	if reqErr != nil {
		if isNetguardPolicyError(reqErr) {
			return nil, fmt.Errorf("fetch ollama models: %w", reqErr)
		}
		return presetFallbackResult(preset, fmt.Sprintf("无法连接 Ollama /api/tags（%s），已回退推荐模型列表", sanitizeFetchErr(reqErr))), nil
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return presetFallbackResult(preset, fmt.Sprintf("Ollama /api/tags 返回 HTTP %d，已回退推荐模型列表", statusCode)), nil
	}

	var parsed struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return presetFallbackResult(preset, "解析 Ollama /api/tags 响应失败，已回退推荐模型列表"), nil
	}

	models := make([]RecommendedModel, 0, len(parsed.Models))
	seen := make(map[string]struct{}, len(parsed.Models))
	for _, m := range parsed.Models {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = strings.TrimSpace(m.Model)
		}
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, RecommendedModel{
			ID:             name,
			Label:          name,
			SupportsVision: boolPtr(DetectSupportsVision(string(req.ProviderType), name)),
		})
	}

	if len(models) == 0 {
		return presetFallbackResult(preset, "Ollama 未返回任何已安装模型，已显示推荐模型列表"), nil
	}

	return &FetchModelsResult{
		Source: ModelSourceRemote,
		Models: models,
	}, nil
}

func (f *ModelFetcher) fetchOpenAICompatModels(
	ctx context.Context,
	req FetchModelsRequest,
	preset ProviderPreset,
) (*FetchModelsResult, error) {
	endpoint, err := normalizeOpenAIModelsURL(req.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("fetch models: %w", err)
	}

	body, statusCode, reqErr := f.doGetJSON(ctx, req.ProviderType, endpoint, req.APIKey)
	if reqErr != nil {
		if isNetguardPolicyError(reqErr) {
			return nil, fmt.Errorf("fetch models: %w", reqErr)
		}
		return presetFallbackResult(preset, fmt.Sprintf("远端 /models 接口不可达（%s），已自动降级为预设推荐模型列表", sanitizeFetchErr(reqErr))), nil
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		return presetFallbackResult(preset, fmt.Sprintf("远端 /models 返回 HTTP %d，已自动降级为预设推荐模型列表", statusCode)), nil
	}

	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return presetFallbackResult(preset, "远端 /models 返回非标准 JSON，已自动降级为预设推荐模型列表"), nil
	}

	models := make([]RecommendedModel, 0, len(parsed.Data))
	seen := make(map[string]struct{}, len(parsed.Data))
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		models = append(models, RecommendedModel{
			ID:             id,
			Label:          id,
			SupportsVision: boolPtr(DetectSupportsVision(string(req.ProviderType), id)),
		})
	}

	if len(models) == 0 {
		return presetFallbackResult(preset, "远端 /models 未返回可用模型，已自动降级为预设推荐模型列表"), nil
	}

	return &FetchModelsResult{
		Source: ModelSourceRemote,
		Models: models,
	}, nil
}

func (f *ModelFetcher) doGetJSON(
	ctx context.Context,
	providerType store.ProviderType,
	endpoint string,
	apiKey string,
) ([]byte, int, error) {
	client, err := f.httpClientFor(providerType)
	if err != nil {
		return nil, 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build get request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	if key := strings.TrimSpace(apiKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	body, _, readErr := netguard.ReadLimitedBody(resp.Body, netguard.DefaultMaxResponseBodyBytes)
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	return body, resp.StatusCode, nil
}

func normalizeOllamaTagsURL(baseURL string) (string, error) {
	cleaned, err := validateBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	base := strings.TrimRight(cleaned, "/")
	if strings.HasSuffix(base, "/api/tags") {
		return base, nil
	}
	if strings.HasSuffix(base, "/api/chat") {
		base = strings.TrimSuffix(base, "/api/chat")
	} else if strings.HasSuffix(base, "/v1") {
		base = strings.TrimSuffix(base, "/v1")
	} else if strings.HasSuffix(base, "/v1/chat/completions") {
		base = strings.TrimSuffix(base, "/v1/chat/completions")
	}
	return strings.TrimRight(base, "/") + "/api/tags", nil
}

func normalizeOpenAIModelsURL(baseURL string) (string, error) {
	cleaned, err := validateBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	base := strings.TrimRight(cleaned, "/")
	if strings.HasSuffix(base, "/models") {
		return base, nil
	}
	if strings.HasSuffix(base, "/chat/completions") {
		base = strings.TrimSuffix(base, "/chat/completions")
	} else if strings.HasSuffix(base, "/responses") {
		base = strings.TrimSuffix(base, "/responses")
	}
	return strings.TrimRight(base, "/") + "/models", nil
}

func validateBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("empty base_url: %w", ErrInvalidProviderSpec)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse base_url: %w", ErrInvalidProviderSpec)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q: %w", u.Scheme, netguard.ErrBlockedScheme)
	}
	if u.User != nil {
		return "", fmt.Errorf("base_url userinfo forbidden: %w", netguard.ErrUserinfoNotAllowed)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("empty host in base_url: %w", ErrInvalidProviderSpec)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func isNetguardPolicyError(err error) bool {
	return errors.Is(err, netguard.ErrBlockedIP) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrBlockedScheme) ||
		errors.Is(err, netguard.ErrUserinfoNotAllowed) ||
		errors.Is(err, netguard.ErrPrivateNetworkNotAllowed) ||
		errors.Is(err, netguard.ErrHTTPSRequired) ||
		errors.Is(err, netguard.ErrBlockedProxy)
}

func presetFallbackResult(preset ProviderPreset, warning string) *FetchModelsResult {
	return &FetchModelsResult{
		Source:  ModelSourcePresetFallback,
		Models:  preset.RecommendedModels,
		Warning: netguard.RedactAndTruncate(warning, netguard.DefaultMaxErrorMessageBytes),
	}
}

func sanitizeFetchErr(err error) string {
	if err == nil {
		return ""
	}
	return netguard.RedactAndTruncate(err.Error(), 180)
}

// ResolveSupportsVision resolves the effective vision capability for a provider+model
// using strict priority:
//  1. User manual override (extra != nil && extra.SupportsVision != nil)
//  2. Built-in deterministic provider/model catalog (DetectSupportsVision)
//  3. Conservative fallback false for unrecognized models.
func ResolveSupportsVision(providerType, modelID string, extra *ProviderExtraConfig) bool {
	if extra != nil && extra.SupportsVision != nil {
		return *extra.SupportsVision
	}
	return DetectSupportsVision(providerType, modelID)
}

// DetectSupportsVision deterministically classifies whether a known provider+model
// accepts image inputs based on built-in model family rules (docs/designs/design-multimodal-vision.md §5.1).
// Unrecognized models conservatively return false.
func DetectSupportsVision(providerType, modelID string) bool {
	pt := strings.ToLower(strings.TrimSpace(providerType))
	rawModel := strings.ToLower(strings.TrimSpace(modelID))
	if rawModel == "" {
		return false
	}

	// Normalize common prefixes such as "models/gemini-2.5-pro" or gateway vendor prefixes
	// like "openai/gpt-4o", "anthropic/claude-sonnet-4-6", "google/gemini-2.5-pro".
	baseModel := rawModel
	if idx := strings.LastIndex(baseModel, "/"); idx >= 0 && idx+1 < len(baseModel) {
		baseModel = baseModel[idx+1:]
	}

	// Reject non-chat / non-vision specialized model classes regardless of provider.
	if isNonVisionSpecializedModel(baseModel) {
		return false
	}

	switch pt {
	case string(store.ProviderTypeOpenAI), "openai_responses", "openai_compatible", "openai_chat":
		return detectOpenAICompatVision(baseModel)

	case string(store.ProviderTypeCodex), "openai_codex":
		return detectCodexVision(baseModel)

	case string(store.ProviderTypeClaude), "anthropic", "anthropic_messages":
		return detectAnthropicVision(baseModel)

	case string(store.ProviderTypeGemini), "gemini_generate":
		return detectGeminiVision(baseModel)

	case string(store.ProviderTypeDeepSeek):
		// Official DeepSeek primary API models (deepseek-chat, deepseek-reasoner) default to false.
		return false

	case string(store.ProviderTypeOpenCodeGo):
		return detectOpenCodeGoVision(baseModel)

	case string(store.ProviderTypeOllamaPro), "ollama", "ollama_chat":
		return detectOllamaVision(rawModel, baseModel)

	default:
		return false
	}
}

func isNonVisionSpecializedModel(m string) bool {
	return strings.Contains(m, "embedding") ||
		strings.Contains(m, "embed-") ||
		strings.HasPrefix(m, "whisper") ||
		strings.HasPrefix(m, "tts-") ||
		strings.Contains(m, "moderation") ||
		strings.HasPrefix(m, "dall-e") ||
		strings.HasPrefix(m, "aqa")
}

func detectOpenAICompatVision(m string) bool {
	// Explicit non-vision exclusions.
	if strings.HasPrefix(m, "gpt-3.5") ||
		m == "o1-mini" || strings.HasPrefix(m, "o1-mini-") ||
		m == "o1-preview" || strings.HasPrefix(m, "o1-preview-") ||
		strings.HasPrefix(m, "deepseek-") ||
		strings.HasPrefix(m, "qwen3-coder") {
		return false
	}

	// OpenAI native vision families.
	if strings.HasPrefix(m, "gpt-4o") ||
		strings.HasPrefix(m, "chatgpt-4o") ||
		strings.HasPrefix(m, "gpt-4.1") ||
		strings.HasPrefix(m, "gpt-4.5") ||
		strings.HasPrefix(m, "gpt-5") ||
		strings.HasPrefix(m, "gpt-6") ||
		m == "o1" || strings.HasPrefix(m, "o1-") ||
		m == "o3" || strings.HasPrefix(m, "o3-") ||
		m == "o4-mini" || strings.HasPrefix(m, "o4-mini-") ||
		strings.HasPrefix(m, "gpt-4-turbo") ||
		strings.HasPrefix(m, "gpt-4-vision") ||
		strings.HasPrefix(m, "gpt-4-1106-vision") {
		return true
	}

	// Multi-vendor vision families accessed via OpenAI-compatible gateways (OpenRouter / OneAPI / vLLM).
	if detectAnthropicVision(m) || detectGeminiVision(m) {
		return true
	}

	return detectOpenSourceVLModel(m)
}

func detectCodexVision(m string) bool {
	if strings.HasPrefix(m, "gpt-3.5") ||
		m == "o1-mini" || strings.HasPrefix(m, "o1-mini-") ||
		m == "o1-preview" || strings.HasPrefix(m, "o1-preview-") ||
		strings.HasPrefix(m, "code-davinci") ||
		strings.HasPrefix(m, "text-davinci") {
		return false
	}
	return strings.HasPrefix(m, "gpt-5") ||
		strings.HasPrefix(m, "gpt-6") ||
		strings.HasPrefix(m, "codex-mini")
}

func detectAnthropicVision(m string) bool {
	if strings.HasPrefix(m, "claude-2") ||
		strings.HasPrefix(m, "claude-instant") ||
		strings.HasPrefix(m, "claude-1") {
		return false
	}
	return strings.HasPrefix(m, "claude-3-") ||
		strings.HasPrefix(m, "claude-3.5-") ||
		strings.HasPrefix(m, "claude-3.7-") ||
		strings.HasPrefix(m, "claude-4") ||
		strings.HasPrefix(m, "claude-5") ||
		strings.HasPrefix(m, "claude-sonnet-") ||
		strings.HasPrefix(m, "claude-opus-") ||
		strings.HasPrefix(m, "claude-haiku-")
}

func detectGeminiVision(m string) bool {
	if strings.HasPrefix(m, "text-embedding") || strings.Contains(m, "embedding") {
		return false
	}
	return strings.HasPrefix(m, "gemini-1.5-") ||
		strings.HasPrefix(m, "gemini-2.") ||
		strings.HasPrefix(m, "gemini-2-") ||
		strings.HasPrefix(m, "gemini-3.") ||
		strings.HasPrefix(m, "gemini-3-") ||
		strings.HasPrefix(m, "gemini-4.") ||
		strings.HasPrefix(m, "gemini-4-") ||
		strings.HasPrefix(m, "gemini-pro-vision")
}

func detectOpenCodeGoVision(m string) bool {
	// Explicit text-only or conservative-false catalog entries on OpenCode Go.
	if strings.HasPrefix(m, "deepseek-") ||
		strings.HasPrefix(m, "glm-5") ||
		strings.HasPrefix(m, "minimax-m2.") ||
		strings.HasPrefix(m, "mimo-v2-") ||
		strings.HasPrefix(m, "qwen3.5-plus") ||
		strings.HasPrefix(m, "qwen3.6-plus") {
		return false
	}
	if m == "kimi-k2.5" || strings.HasPrefix(m, "kimi-k2.5-") {
		return true
	}
	// Models routed by OpenCode Go to Claude / OpenAI / Gemini native sub-endpoints or VL families.
	if detectAnthropicVision(m) || detectGeminiVision(m) {
		return true
	}
	if strings.HasPrefix(m, "gpt-4o") ||
		strings.HasPrefix(m, "gpt-4.1") ||
		strings.HasPrefix(m, "gpt-4.5") ||
		strings.HasPrefix(m, "gpt-5") ||
		strings.HasPrefix(m, "gpt-6") ||
		m == "o3" || strings.HasPrefix(m, "o3-") ||
		m == "o4-mini" || strings.HasPrefix(m, "o4-mini-") {
		return true
	}
	return detectOpenSourceVLModel(m)
}

func detectOpenSourceVLModel(m string) bool {
	if strings.HasPrefix(m, "qwen") && (strings.Contains(m, "-vl") || strings.Contains(m, "2.5vl") || strings.Contains(m, "3vl") || strings.Contains(m, "2vl")) {
		return true
	}
	if strings.HasPrefix(m, "glm-4v") ||
		strings.HasPrefix(m, "glm-4.5v") ||
		strings.HasPrefix(m, "glm-4.6v") ||
		strings.HasPrefix(m, "kimi-vl") ||
		strings.HasPrefix(m, "kimi-k2.5") ||
		strings.HasPrefix(m, "internvl") ||
		strings.HasPrefix(m, "pixtral") ||
		strings.HasPrefix(m, "gemma-3") ||
		strings.HasPrefix(m, "gemma3") ||
		strings.HasPrefix(m, "minicpm-v") ||
		strings.HasPrefix(m, "llama-4") ||
		strings.HasPrefix(m, "llama4") {
		return true
	}
	if (strings.HasPrefix(m, "llama-3.2") || strings.HasPrefix(m, "llama3.2")) && strings.Contains(m, "vision") {
		return true
	}
	return false
}

func detectOllamaVision(rawModel, baseModel string) bool {
	// Strip tag suffix (e.g. ":7b", ":latest") when checking prefixes, while also inspecting baseModel.
	nameOnly := baseModel
	if idx := strings.IndexByte(nameOnly, ':'); idx >= 0 {
		nameOnly = nameOnly[:idx]
	}

	visionSubstrings := []string{
		"-vl",
		"qwen2.5vl",
		"qwen3vl",
		"qwen2vl",
		"llava",
		"bakllava",
		"moondream",
		"minicpm-v",
		"llama3.2-vision",
		"llama-3.2-vision",
		"llama4",
		"llama-4",
		"gemma3",
		"gemma-3",
		"pixtral",
		"mistral-small3.1",
		"mistral-small-3.1",
		"internvl",
	}
	for _, sub := range visionSubstrings {
		if strings.Contains(nameOnly, sub) || strings.Contains(rawModel, sub) {
			return true
		}
	}
	return false
}
