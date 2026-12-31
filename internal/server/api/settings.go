package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/providers"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultLLMTemperature    = 0.1
	defaultLLMMaxSteps       = 15
	maxGlobalContextRunes    = 16000
	maxAutoReviewModelIDRunes = 256

	msgDecryptCredentialsFailed = "failed to decrypt provider credentials"
	msgCodexOAuthNotConnected   = "Codex OAuth 尚未授权，请先前往设置页完成登录"
	msgCrossOriginKeyRefused    = "修改 base_url 后不可复用旧 API Key，请重新输入 API Key"
	msgCrossOriginOAuthRefused  = "修改 base_url 后不可复用已绑定的 OAuth 凭证，请重新授权"
)

// SettingsOverviewResponse is returned by GET /api/v1/settings.
type SettingsOverviewResponse struct {
	GlobalContext                   string              `json:"global_context"`
	L1CustomWhitelist               []string            `json:"l1_custom_whitelist"`
	DisabledBuiltins                []string            `json:"disabled_builtins"`
	BuiltinL1Rules                  []guard.RuleMeta    `json:"builtin_l1_rules"`
	BuiltinL3Rules                  []guard.RuleMeta    `json:"builtin_l3_rules"`
	LLMProvidersCount               int                 `json:"llm_providers_count"`
	HasLLMProvider                  bool                `json:"has_llm_provider"`
	ApprovalCacheWarmingEnabled     bool                `json:"approval_cache_warming_enabled"`
	AgentServerURL                  string              `json:"agent_server_url"`
	EnvDefaultAgentServerURL        string              `json:"env_default_agent_server_url"`
	ConsoleURL                      string              `json:"console_url"`
	AIMaxSteps                      int                 `json:"ai_max_steps"`
	NodeOfflineNotifyGraceSeconds   int                 `json:"node_offline_notify_grace_seconds"`
	AutoReview                      ai.AutoReviewConfig `json:"auto_review"`
}

// LLMProviderResponse is the strictly redacted HTTP representation of an LLMProvider.
// It never exposes plaintext or encrypted API keys, OAuth tokens, or code verifiers.
type LLMProviderResponse struct {
	ID                 string                        `json:"id"`
	Name               string                        `json:"name"`
	ProviderType       store.ProviderType            `json:"provider_type"`
	WireAPI            store.WireAPI                 `json:"wire_api"`
	AuthType           store.AuthType                `json:"auth_type"`
	BaseURL            string                        `json:"base_url"`
	ModelID            string                        `json:"model_id"`
	Temperature        float64                       `json:"temperature"`
	MaxToolSteps       int                           `json:"max_tool_steps"`
	IsDefault          bool                          `json:"is_default"`
	APIKeySet          bool                          `json:"api_key_set"`
	APIKeyMasked       string                        `json:"api_key_masked"`
	OAuthConnected     bool                          `json:"oauth_connected"`
	OAuthAccountMasked string                        `json:"oauth_account_masked"`
	OAuthExpiresAt         *time.Time                    `json:"oauth_expires_at,omitempty"`
	OAuthStatus            oauth.OAuthStatus             `json:"oauth_status"`
	ExtraConfig            providers.ProviderExtraConfig `json:"extra_config"`
	SupportsVision         bool                          `json:"supports_vision"`
	SupportsVisionOverride *bool                         `json:"supports_vision_override"`
	SupportsVisionDetected bool                          `json:"supports_vision_detected"`
}

// triStateBool distinguishes an omitted JSON field from explicit null, true, or false.
type triStateBool struct {
	Set   bool
	Value *bool
}

func (t *triStateBool) UnmarshalJSON(data []byte) error {
	t.Set = true
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" {
		t.Value = nil
		return nil
	}
	var v bool
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	t.Value = &v
	return nil
}

// CodexOAuthExchangeResponse is the strictly redacted HTTP response for OAuth exchange & refresh.
type CodexOAuthExchangeResponse struct {
	OK                 bool              `json:"ok"`
	ProviderID         string            `json:"provider_id,omitempty"`
	PendingOAuthID     string            `json:"pending_oauth_id,omitempty"`
	OAuthConnected     bool              `json:"oauth_connected"`
	OAuthAccountMasked string            `json:"oauth_account_masked"`
	OAuthExpiresAt     time.Time         `json:"oauth_expires_at"`
	OAuthStatus        oauth.OAuthStatus `json:"oauth_status"`
}

type putGlobalContextRequest struct {
	GlobalContext string `json:"global_context"`
}

type putAutoReviewConfigRequest struct {
	Enabled        *bool    `json:"enabled,omitempty"`
	ProviderID     *string  `json:"provider_id,omitempty"`
	ModelID        *string  `json:"model_id,omitempty"`
	TimeoutSec     *int     `json:"timeout_sec,omitempty"`
	MinConfidence  *float64 `json:"min_confidence,omitempty"`
	MaxConcurrency *int     `json:"max_concurrency,omitempty"`
}

type putSettingsRequest struct {
	ApprovalCacheWarmingEnabled   *bool                       `json:"approval_cache_warming_enabled,omitempty"`
	AgentServerURL                *string                     `json:"agent_server_url,omitempty"`
	ConsoleURL                    *string                     `json:"console_url,omitempty"`
	AIMaxSteps                    *int                        `json:"ai_max_steps,omitempty"`
	NodeOfflineNotifyGraceSeconds *int                        `json:"node_offline_notify_grace_seconds,omitempty"`
	AutoReview                    *putAutoReviewConfigRequest `json:"auto_review,omitempty"`
}

type putSecurityPolicyRequest struct {
	CustomCommands    []string `json:"custom_commands"`
	L1CustomWhitelist []string `json:"l1_custom_whitelist,omitempty"`
	CustomWhitelist   []string `json:"custom_whitelist,omitempty"`
	DisabledBuiltins  []string `json:"disabled_builtins"`
	DisabledBuiltin   []string `json:"disabled_builtin,omitempty"`
}

type createLLMProviderRequest struct {
	Name            string                         `json:"name"`
	ProviderType    store.ProviderType             `json:"provider_type,omitempty"`
	WireAPI         store.WireAPI                  `json:"wire_api,omitempty"`
	AuthType        store.AuthType                 `json:"auth_type,omitempty"`
	BaseURL         string                         `json:"base_url,omitempty"`
	APIKey          string                         `json:"api_key,omitempty"`
	PendingOAuthID  string                         `json:"pending_oauth_id,omitempty"`
	ModelID         string                         `json:"model_id"`
	Temperature     *float64                       `json:"temperature,omitempty"`
	MaxToolSteps    int                            `json:"max_tool_steps,omitempty"`
	IsDefault       bool                           `json:"is_default,omitempty"`
	ExtraConfig            *providers.ProviderExtraConfig `json:"extra_config,omitempty"`
	ExtraConfigJSON        string                         `json:"extra_config_json,omitempty"`
	SupportsVision         triStateBool                   `json:"supports_vision"`
	SupportsVisionOverride triStateBool                   `json:"supports_vision_override"`
}

type updateLLMProviderRequest struct {
	Name                   *string                        `json:"name,omitempty"`
	ProviderType           *store.ProviderType            `json:"provider_type,omitempty"`
	WireAPI                *store.WireAPI                 `json:"wire_api,omitempty"`
	AuthType               *store.AuthType                `json:"auth_type,omitempty"`
	BaseURL                *string                        `json:"base_url,omitempty"`
	APIKey                 *string                        `json:"api_key,omitempty"`
	ClearAPIKey            bool                           `json:"clear_api_key,omitempty"`
	PendingOAuthID         *string                        `json:"pending_oauth_id,omitempty"`
	ModelID                *string                        `json:"model_id,omitempty"`
	Temperature            *float64                       `json:"temperature,omitempty"`
	MaxToolSteps           *int                           `json:"max_tool_steps,omitempty"`
	IsDefault              *bool                          `json:"is_default,omitempty"`
	ExtraConfig            *providers.ProviderExtraConfig `json:"extra_config,omitempty"`
	ExtraConfigJSON        *string                        `json:"extra_config_json,omitempty"`
	SupportsVision         triStateBool                   `json:"supports_vision"`
	SupportsVisionOverride triStateBool                   `json:"supports_vision_override"`
}

type testRawLLMProviderRequest struct {
	ProviderID      string                         `json:"provider_id,omitempty"`
	ProviderType    store.ProviderType             `json:"provider_type,omitempty"`
	WireAPI         store.WireAPI                  `json:"wire_api,omitempty"`
	AuthType        store.AuthType                 `json:"auth_type,omitempty"`
	BaseURL         string                         `json:"base_url,omitempty"`
	APIKey          string                         `json:"api_key,omitempty"`
	PendingOAuthID  string                         `json:"pending_oauth_id,omitempty"`
	ModelID         string                         `json:"model_id,omitempty"`
	Temperature     *float64                       `json:"temperature,omitempty"`
	ExtraConfig     *providers.ProviderExtraConfig `json:"extra_config,omitempty"`
	ExtraConfigJSON string                         `json:"extra_config_json,omitempty"`
}

type codexOAuthStartRequest struct {
	ProviderID string `json:"provider_id,omitempty"`
}

type codexOAuthExchangeRequest struct {
	FlowID        string `json:"flow_id"`
	CallbackInput string `json:"callback_input,omitempty"`
	Code          string `json:"code,omitempty"`
	State         string `json:"state,omitempty"`
}

func (s *Server) loadGuardPolicyConfig(ctx context.Context) (guard.Config, error) {
	cfg := guard.Config{
		CustomWhitelist: []string{},
		DisabledBuiltin: []string{},
	}
	setting, err := s.store.Settings().Get(ctx, store.SettingKeyL1CustomWhitelist)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal([]byte(setting.ValueJSON), &cfg); err != nil {
		return guard.Config{
			CustomWhitelist: []string{},
			DisabledBuiltin: []string{},
		}, nil
	}
	if cfg.CustomWhitelist == nil {
		cfg.CustomWhitelist = []string{}
	}
	if cfg.DisabledBuiltin == nil {
		cfg.DisabledBuiltin = []string{}
	}
	return cfg, nil
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	globalCtx, err := ai.LoadGlobalContext(r.Context(), s.store)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load global context")
		return
	}

	guardCfg, err := s.loadGuardPolicyConfig(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load security policy")
		return
	}

	providerList, err := s.store.LLMProviders().List(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load llm providers")
		return
	}

	l1Rules := s.guard.BuiltinL1Rules()
	if l1Rules == nil {
		l1Rules = []guard.RuleMeta{}
	}
	l3Rules := s.guard.BuiltinL3Rules()
	if l3Rules == nil {
		l3Rules = []guard.RuleMeta{}
	}

	warmingEnabled := ai.IsApprovalCacheWarmingEnabled(r.Context(), s.store)
	autoReviewCfg := ai.LoadAutoReviewConfig(r.Context(), s.store)

	agentServerURL, err := loadPersistedAgentServerURL(r.Context(), s.store)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load agent server url")
		return
	}
	envDefaultAgentURL := deriveEnvDefaultAgentServerURL(
		s.cfg.RegisterConfig.DefaultServerURL,
		s.cfg.RegisterConfig.DefaultServerAddr,
	)

	consoleURL, err := loadPersistedConsoleURL(r.Context(), s.store)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load console url")
		return
	}
	aiMaxSteps := ai.LoadAIMaxSteps(r.Context(), s.store)
	offlineGraceSec := notify.LoadNodeOfflineNotifyGraceSeconds(r.Context(), s.store)

	writeAPIJSON(w, http.StatusOK, SettingsOverviewResponse{
		GlobalContext:                 globalCtx,
		L1CustomWhitelist:             guardCfg.CustomWhitelist,
		DisabledBuiltins:              guardCfg.DisabledBuiltin,
		BuiltinL1Rules:                l1Rules,
		BuiltinL3Rules:                l3Rules,
		LLMProvidersCount:             len(providerList),
		HasLLMProvider:                len(providerList) > 0,
		ApprovalCacheWarmingEnabled:   warmingEnabled,
		AgentServerURL:                agentServerURL,
		EnvDefaultAgentServerURL:      envDefaultAgentURL,
		ConsoleURL:                    consoleURL,
		AIMaxSteps:                    aiMaxSteps,
		NodeOfflineNotifyGraceSeconds: offlineGraceSec,
		AutoReview:                    autoReviewCfg,
	})
}

func containsControlOrInvalidUTF8(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if r == 0 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func (s *Server) validateAndBuildAutoReviewConfig(ctx context.Context, req *putAutoReviewConfigRequest) (ai.AutoReviewConfig, int, string) {
	cfg := ai.LoadAutoReviewConfig(ctx, s.store)
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.ProviderID != nil {
		if containsControlOrInvalidUTF8(*req.ProviderID) {
			return ai.AutoReviewConfig{}, http.StatusBadRequest, "auto_review.provider_id contains invalid control characters"
		}
		cfg.ProviderID = strings.TrimSpace(*req.ProviderID)
	}
	if req.ModelID != nil {
		if containsControlOrInvalidUTF8(*req.ModelID) {
			return ai.AutoReviewConfig{}, http.StatusBadRequest, "auto_review.model_id contains invalid control characters"
		}
		trimmedModel := strings.TrimSpace(*req.ModelID)
		if utf8.RuneCountInString(trimmedModel) > maxAutoReviewModelIDRunes {
			return ai.AutoReviewConfig{}, http.StatusBadRequest, fmt.Sprintf("auto_review.model_id exceeds maximum length of %d characters", maxAutoReviewModelIDRunes)
		}
		cfg.ModelID = trimmedModel
	}
	if req.TimeoutSec != nil {
		cfg.TimeoutSec = *req.TimeoutSec
	}
	if req.MinConfidence != nil {
		cfg.MinConfidence = *req.MinConfidence
	}
	if req.MaxConcurrency != nil {
		cfg.MaxConcurrency = *req.MaxConcurrency
	}

	if err := ai.ValidateAutoReviewConfig(cfg); err != nil {
		return ai.AutoReviewConfig{}, http.StatusBadRequest, err.Error()
	}

	if cfg.ProviderID != "" {
		prov, err := s.store.LLMProviders().GetByID(ctx, cfg.ProviderID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return ai.AutoReviewConfig{}, http.StatusBadRequest, "auto_review.provider_id does not reference an existing llm provider"
			}
			return ai.AutoReviewConfig{}, http.StatusInternalServerError, "failed to validate auto_review provider"
		}
		cp := *prov
		cp.ApplyDefaults()
		if err := cp.Validate(); err != nil {
			return ai.AutoReviewConfig{}, http.StatusBadRequest, "auto_review.provider_id references an invalid llm provider"
		}
		if err := validateProviderReadyForSession(&cp); err != nil {
			return ai.AutoReviewConfig{}, http.StatusBadRequest, err.Error()
		}
		if cp.AuthType == store.AuthTypeAPIKey && strings.TrimSpace(cp.APIKeyEncrypted) == "" {
			return ai.AutoReviewConfig{}, http.StatusBadRequest, "auto_review.provider_id does not have an API key configured"
		}
	}

	return ai.NormalizeAutoReviewConfig(cfg), http.StatusOK, ""
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBodyBytes))
	dec.DisallowUnknownFields()

	var req putSettingsRequest
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid settings payload (only whitelisted fields are permitted)")
		return
	}
	if req.ApprovalCacheWarmingEnabled == nil &&
		req.AgentServerURL == nil &&
		req.ConsoleURL == nil &&
		req.AIMaxSteps == nil &&
		req.NodeOfflineNotifyGraceSeconds == nil &&
		req.AutoReview == nil {
		writeAPIError(w, http.StatusBadRequest, "at least one whitelisted setting field is required")
		return
	}

	var normalizedAgentURL string
	if req.AgentServerURL != nil {
		var err error
		normalizedAgentURL, err = normalizeAgentServerURL(*req.AgentServerURL)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	var normalizedConsoleURL string
	if req.ConsoleURL != nil {
		var err error
		normalizedConsoleURL, err = normalizeConsoleURL(*req.ConsoleURL)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if req.AIMaxSteps != nil {
		if err := ai.ValidateAIMaxSteps(*req.AIMaxSteps); err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if req.NodeOfflineNotifyGraceSeconds != nil {
		if err := notify.ValidateNodeOfflineNotifyGraceSeconds(*req.NodeOfflineNotifyGraceSeconds); err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	var normalizedAutoReview ai.AutoReviewConfig
	if req.AutoReview != nil {
		var status int
		var errMsg string
		normalizedAutoReview, status, errMsg = s.validateAndBuildAutoReviewConfig(r.Context(), req.AutoReview)
		if status != http.StatusOK {
			writeAPIError(w, status, errMsg)
			return
		}
	}

	now := s.now()
	resp := map[string]any{
		"ok":         true,
		"updated_at": now,
	}

	if req.ApprovalCacheWarmingEnabled != nil {
		encoded, err := json.Marshal(*req.ApprovalCacheWarmingEnabled)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode setting")
			return
		}
		if err := s.store.Settings().Set(r.Context(), &store.Setting{
			Key:       store.SettingKeyApprovalCacheWarmingEnabled,
			ValueJSON: string(encoded),
			UpdatedAt: now,
		}); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to persist approval_cache_warming_enabled")
			return
		}
		resp["approval_cache_warming_enabled"] = *req.ApprovalCacheWarmingEnabled
	}

	if req.AgentServerURL != nil {
		encoded, err := json.Marshal(normalizedAgentURL)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode agent_server_url")
			return
		}
		if err := s.store.Settings().Set(r.Context(), &store.Setting{
			Key:       store.SettingKeyAgentServerURL,
			ValueJSON: string(encoded),
			UpdatedAt: now,
		}); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to persist agent_server_url")
			return
		}
		resp["agent_server_url"] = normalizedAgentURL
	}

	if req.ConsoleURL != nil {
		encoded, err := json.Marshal(normalizedConsoleURL)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode console_url")
			return
		}
		if err := s.store.Settings().Set(r.Context(), &store.Setting{
			Key:       store.SettingKeyConsoleURL,
			ValueJSON: string(encoded),
			UpdatedAt: now,
		}); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to persist console_url")
			return
		}
		resp["console_url"] = normalizedConsoleURL
	}

	if req.AIMaxSteps != nil {
		encoded, err := json.Marshal(*req.AIMaxSteps)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode ai_max_steps")
			return
		}
		if err := s.store.Settings().Set(r.Context(), &store.Setting{
			Key:       store.SettingKeyAIMaxSteps,
			ValueJSON: string(encoded),
			UpdatedAt: now,
		}); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to persist ai_max_steps")
			return
		}
		resp["ai_max_steps"] = *req.AIMaxSteps
	}

	if req.NodeOfflineNotifyGraceSeconds != nil {
		encoded, err := json.Marshal(*req.NodeOfflineNotifyGraceSeconds)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode node_offline_notify_grace_seconds")
			return
		}
		if err := s.store.Settings().Set(r.Context(), &store.Setting{
			Key:       store.SettingKeyNodeOfflineNotifyGraceSeconds,
			ValueJSON: string(encoded),
			UpdatedAt: now,
		}); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to persist node_offline_notify_grace_seconds")
			return
		}
		resp["node_offline_notify_grace_seconds"] = *req.NodeOfflineNotifyGraceSeconds
	}

	if req.AutoReview != nil {
		encoded, err := json.Marshal(normalizedAutoReview)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode auto_review")
			return
		}
		if err := s.store.Settings().Set(r.Context(), &store.Setting{
			Key:       store.SettingKeyAutoReview,
			ValueJSON: string(encoded),
			UpdatedAt: now,
		}); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to persist auto_review")
			return
		}
		if s.orchestrator != nil {
			s.orchestrator.ClearAutoReviewCaches()
		}
		resp["auto_review"] = normalizedAutoReview
	}

	writeAPIJSON(w, http.StatusOK, resp)
}

// normalizeAgentServerURL validates and canonicalizes an optional Agent ingress
// base URL. Empty/whitespace-only input returns "" (clears the saved default).
// Non-empty values must be a strict http:// or https:// origin (scheme://host[:port])
// with no path, query, fragment, userinfo, whitespace, or ASCII control characters.
func normalizeAgentServerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}

	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c <= 0x20 || c == 0x7f {
			return "", fmt.Errorf("agent_server_url must not contain whitespace or control characters")
		}
	}

	lower := strings.ToLower(trimmed)
	var scheme string
	var rest string
	switch {
	case strings.HasPrefix(lower, "https://"):
		scheme = "https"
		rest = trimmed[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		scheme = "http"
		rest = trimmed[len("http://"):]
	default:
		return "", fmt.Errorf("agent_server_url must start with https:// or http://")
	}

	// Trim trailing slashes only; any remaining slash indicates an unsupported path.
	rest = strings.TrimRight(rest, "/")
	if rest == "" {
		return "", fmt.Errorf("agent_server_url must include a valid host")
	}
	if strings.ContainsAny(rest, "/?#@\\") {
		return "", fmt.Errorf("agent_server_url must be a pure origin (scheme://host[:port]) without path, query, fragment, or credentials")
	}

	var host, portStr string
	if strings.HasPrefix(rest, "[") {
		closeIdx := strings.IndexByte(rest, ']')
		if closeIdx <= 1 {
			return "", fmt.Errorf("agent_server_url contains an invalid IPv6 host")
		}
		ipStr := rest[1:closeIdx]
		parsedIP := net.ParseIP(ipStr)
		if parsedIP == nil || !strings.Contains(ipStr, ":") {
			return "", fmt.Errorf("agent_server_url contains an invalid IPv6 address")
		}
		host = "[" + strings.ToLower(ipStr) + "]"
		after := rest[closeIdx+1:]
		if after != "" {
			if !strings.HasPrefix(after, ":") {
				return "", fmt.Errorf("agent_server_url contains invalid characters after IPv6 host")
			}
			portStr = after[1:]
			if portStr == "" {
				return "", fmt.Errorf("agent_server_url port must not be empty")
			}
		}
	} else {
		colonCount := strings.Count(rest, ":")
		if colonCount > 1 {
			return "", fmt.Errorf("agent_server_url IPv6 literals must be wrapped in brackets")
		}
		if colonCount == 1 {
			idx := strings.IndexByte(rest, ':')
			host = rest[:idx]
			portStr = rest[idx+1:]
			if portStr == "" {
				return "", fmt.Errorf("agent_server_url port must not be empty")
			}
		} else {
			host = rest
		}
		host = strings.ToLower(host)
		if !isValidAgentHost(host) {
			return "", fmt.Errorf("agent_server_url contains an invalid hostname or IPv4 address")
		}
	}

	if portStr != "" {
		if !isAllASCII(portStr, func(c byte) bool { return c >= '0' && c <= '9' }) {
			return "", fmt.Errorf("agent_server_url port must be a number between 1 and 65535")
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("agent_server_url port must be between 1 and 65535")
		}
		portStr = strconv.Itoa(p)
		if (scheme == "https" && portStr == "443") || (scheme == "http" && portStr == "80") {
			portStr = ""
		}
	}

	if portStr != "" {
		return scheme + "://" + host + ":" + portStr, nil
	}
	return scheme + "://" + host, nil
}

func isValidAgentHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		return true
	}
	// Disallow leading/trailing dot or consecutive dots.
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func isAllASCII(s string, pred func(byte) bool) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !pred(s[i]) {
			return false
		}
	}
	return true
}

func loadPersistedAgentServerURL(ctx context.Context, st store.Store) (string, error) {
	if st == nil {
		return "", nil
	}
	setting, err := st.Settings().Get(ctx, store.SettingKeyAgentServerURL)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	var raw string
	if err := json.Unmarshal([]byte(setting.ValueJSON), &raw); err != nil {
		return "", nil
	}
	normalized, err := normalizeAgentServerURL(raw)
	if err != nil {
		return "", nil
	}
	return normalized, nil
}

// normalizeConsoleURL validates and canonicalizes an optional Web Console base
// URL used exclusively for notification deep links. Empty input returns "".
// Non-empty values must use http:// or https://, contain a valid host, reject
// any whitespace, newlines, control characters, credentials, query, or fragment,
// and strip trailing slashes to avoid double-slash joins.
func normalizeConsoleURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("console_url must be valid UTF-8")
	}
	for _, r := range raw {
		if r <= 0x1f || r == 0x7f || unicode.IsControl(r) {
			return "", fmt.Errorf("console_url must not contain newlines or control characters")
		}
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("console_url must not contain whitespace characters")
		}
	}

	if strings.Contains(raw, "\\") {
		return "", fmt.Errorf("console_url must not contain backslashes")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("console_url is not a valid URL")
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("console_url must start with https:// or http://")
	}
	if u.User != nil {
		return "", fmt.Errorf("console_url must not contain user credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("console_url must not contain query parameters or fragments")
	}

	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("console_url must include a valid host")
	}
	if strings.Contains(host, ":") {
		if ip := net.ParseIP(host); ip == nil {
			return "", fmt.Errorf("console_url contains an invalid IPv6 host")
		}
		host = "[" + host + "]"
	} else if !isValidAgentHost(host) {
		return "", fmt.Errorf("console_url contains an invalid hostname or IPv4 address")
	}

	portStr := u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("console_url port must not be empty")
	}
	if portStr != "" {
		if !isAllASCII(portStr, func(c byte) bool { return c >= '0' && c <= '9' }) {
			return "", fmt.Errorf("console_url port must be a number between 1 and 65535")
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("console_url port must be between 1 and 65535")
		}
		portStr = strconv.Itoa(p)
		if (scheme == "https" && portStr == "443") || (scheme == "http" && portStr == "80") {
			portStr = ""
		}
	}

	cleanPath := strings.TrimRight(u.EscapedPath(), "/")
	base := scheme + "://" + host
	if portStr != "" {
		base += ":" + portStr
	}
	if cleanPath != "" {
		base += cleanPath
	}
	return strings.TrimRight(base, "/"), nil
}

func loadPersistedConsoleURL(ctx context.Context, st store.Store) (string, error) {
	if st == nil || st.Settings() == nil {
		return "", nil
	}
	setting, err := st.Settings().Get(ctx, store.SettingKeyConsoleURL)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	var raw string
	if err := json.Unmarshal([]byte(setting.ValueJSON), &raw); err != nil {
		return "", nil
	}
	normalized, err := normalizeConsoleURL(raw)
	if err != nil {
		return "", nil
	}
	return normalized, nil
}

// deriveEnvDefaultAgentServerURL converts APIS_DEFAULT_SERVER_URL (ws/wss/http/https)
// or APIS_DEFAULT_SERVER_ADDR (host:port) into a canonical http(s)://host[:port] origin.
func deriveEnvDefaultAgentServerURL(defaultServerURL, defaultServerAddr string) string {
	rawURL := strings.TrimSpace(defaultServerURL)
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err == nil && u.Host != "" {
			var httpScheme string
			switch strings.ToLower(u.Scheme) {
			case "https", "wss":
				httpScheme = "https"
			case "http", "ws":
				httpScheme = "http"
			}
			if httpScheme != "" {
				if normalized, nerr := normalizeAgentServerURL(httpScheme + "://" + u.Host); nerr == nil {
					return normalized
				}
			}
		}
	}

	rawAddr := strings.TrimSpace(defaultServerAddr)
	if rawAddr != "" {
		if normalized, err := normalizeAgentServerURL("https://" + rawAddr); err == nil {
			return normalized
		}
	}
	return ""
}

// deriveOfflineEndpointsFromAgentOrigin derives the offline agent server.url (ws(s)://...)
// and server.addr (host:port) from a canonical http(s)://host[:port] origin.
func deriveOfflineEndpointsFromAgentOrigin(origin string) (serverURL, serverAddr string) {
	normalized, err := normalizeAgentServerURL(origin)
	if err != nil || normalized == "" {
		return "", ""
	}
	u, err := url.Parse(normalized)
	if err != nil || u.Host == "" {
		return "", ""
	}
	var wsScheme, defaultPort string
	switch strings.ToLower(u.Scheme) {
	case "https":
		wsScheme = "wss"
		defaultPort = "443"
	case "http":
		wsScheme = "ws"
		defaultPort = "80"
	default:
		return "", ""
	}
	serverURL = wsScheme + "://" + u.Host + "/api/v1/agent/ws"
	if _, _, err := net.SplitHostPort(u.Host); err == nil {
		serverAddr = u.Host
	} else {
		serverAddr = net.JoinHostPort(u.Hostname(), defaultPort)
	}
	return serverURL, serverAddr
}

func (s *Server) handlePutGlobalContext(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req putGlobalContextRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if utf8.RuneCountInString(req.GlobalContext) > maxGlobalContextRunes {
		writeAPIError(w, http.StatusBadRequest, "global_context exceeds maximum length")
		return
	}

	encoded, err := json.Marshal(req.GlobalContext)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode global context")
		return
	}
	now := s.now()
	if err := s.store.Settings().Set(r.Context(), &store.Setting{
		Key:       store.SettingKeyGlobalContext,
		ValueJSON: string(encoded),
		UpdatedAt: now,
	}); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to save global context")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"global_context": req.GlobalContext,
		"updated_at":     now,
	})
}

func (s *Server) handlePutSecurityPolicy(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req putSecurityPolicyRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	custom := req.CustomCommands
	if custom == nil {
		if req.L1CustomWhitelist != nil {
			custom = req.L1CustomWhitelist
		} else if req.CustomWhitelist != nil {
			custom = req.CustomWhitelist
		} else {
			custom = []string{}
		}
	}
	disabled := req.DisabledBuiltins
	if disabled == nil {
		if req.DisabledBuiltin != nil {
			disabled = req.DisabledBuiltin
		} else {
			disabled = []string{}
		}
	}

	custom = normalizeTags(custom)
	disabled = normalizeTags(disabled)

	guardCfg := guard.Config{
		CustomWhitelist: custom,
		DisabledBuiltin: disabled,
	}
	if err := s.guard.UpdatePolicy(guardCfg); err != nil {
		switch {
		case errors.Is(err, guard.ErrForbiddenCustomCommand):
			writeAPIError(w, http.StatusBadRequest, "forbidden command cannot be added to L1 whitelist")
		case errors.Is(err, guard.ErrInvalidCustomCommand):
			writeAPIError(w, http.StatusBadRequest, "invalid custom whitelist command name")
		default:
			writeAPIError(w, http.StatusBadRequest, "invalid security policy")
		}
		return
	}

	encoded, err := json.Marshal(guardCfg)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode security policy")
		return
	}
	now := s.now()
	if err := s.store.Settings().Set(r.Context(), &store.Setting{
		Key:       store.SettingKeyL1CustomWhitelist,
		ValueJSON: string(encoded),
		UpdatedAt: now,
	}); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to persist security policy")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"custom_commands":     guardCfg.CustomWhitelist,
		"l1_custom_whitelist": guardCfg.CustomWhitelist,
		"disabled_builtins":   guardCfg.DisabledBuiltin,
		"updated_at":          now,
	})
}

// --- LLM Providers: Presets, Model Discovery & Codex OAuth ---

func (s *Server) handleGetLLMProviderPresets(w http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(w, http.StatusOK, providers.Catalog())
}

func (s *Server) handleFetchLLMProviderModels(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if s.modelFetcher == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "model fetcher is not configured")
		return
	}

	var req providers.FetchModelsRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	req.ProviderID = strings.TrimSpace(req.ProviderID)
	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.APIKey = strings.TrimSpace(req.APIKey)
	req.ModelID = strings.TrimSpace(req.ModelID)

	if req.ProviderID != "" {
		saved, err := s.store.LLMProviders().GetByID(r.Context(), req.ProviderID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
			return
		}
		saved.ApplyDefaults()

		if strings.TrimSpace(string(req.ProviderType)) == "" {
			req.ProviderType = saved.ProviderType
		}
		if strings.TrimSpace(string(req.WireAPI)) == "" {
			req.WireAPI = saved.WireAPI
		}
		if strings.TrimSpace(string(req.AuthType)) == "" {
			req.AuthType = saved.AuthType
		}
		if req.BaseURL == "" {
			req.BaseURL = strings.TrimSpace(saved.BaseURL)
		}
		if req.ModelID == "" {
			req.ModelID = strings.TrimSpace(saved.ModelID)
		}

		// Anti-exfiltration rule: only borrow the saved encrypted API key when the
		// requested base_url shares the exact same origin (scheme + normalized host + port)
		// as BOTH the persisted provider's base_url AND its api_key_bound_origin.
		if req.APIKey == "" && strings.TrimSpace(saved.APIKeyEncrypted) != "" && req.AuthType != store.AuthTypeNone {
			reqOrigin := store.NormalizeBaseURLOrigin(req.BaseURL)
			boundOrigin := strings.TrimSpace(saved.APIKeyBoundOrigin)
			if !isSameOriginBaseURL(req.BaseURL, saved.BaseURL) || reqOrigin == "" || boundOrigin == "" || boundOrigin != reqOrigin {
				writeAPIError(w, http.StatusBadRequest, msgCrossOriginKeyRefused)
				return
			}
			decrypted, decErr := s.decryptAPIKey(saved.APIKeyEncrypted)
			if decErr != nil {
				writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
				return
			}
			req.APIKey = decrypted
		}

		// Clear ProviderID before invoking ModelFetcher so all credential resolution
		// stays governed by our same-origin check above.
		req.ProviderID = ""
	}

	res, err := s.modelFetcher.FetchModels(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, providers.ErrCredentialDecrypt):
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
		case errors.Is(err, providers.ErrUnsupportedProvider),
			errors.Is(err, providers.ErrInvalidProviderSpec),
			isNetguardError(err):
			writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		default:
			writeAPIError(w, http.StatusBadGateway, sanitizeLLMTestError(err))
		}
		return
	}

	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleCodexOAuthStart(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if s.oauthMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "codex oauth manager is not configured")
		return
	}

	var req codexOAuthStartRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	providerID := strings.TrimSpace(req.ProviderID)
	if providerID != "" {
		if _, err := s.store.LLMProviders().GetByID(r.Context(), providerID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
			return
		}
	}

	res, err := s.oauthMgr.StartPKCEFlow(providerID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to initialize codex oauth flow")
		return
	}

	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleCodexOAuthExchange(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if s.oauthMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "codex oauth manager is not configured")
		return
	}

	var req codexOAuthExchangeRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var (
		res *oauth.ExchangeResult
		err error
	)
	if strings.TrimSpace(req.CallbackInput) != "" {
		res, err = s.oauthMgr.ExchangeCallback(r.Context(), req.FlowID, req.CallbackInput)
	} else {
		res, err = s.oauthMgr.ExchangeCode(r.Context(), req.FlowID, req.Code, req.State)
	}
	if err != nil {
		s.writeCodexOAuthError(w, err)
		return
	}

	writeAPIJSON(w, http.StatusOK, CodexOAuthExchangeResponse{
		OK:                 true,
		ProviderID:         res.ProviderID,
		PendingOAuthID:     res.PendingOAuthID,
		OAuthConnected:     res.Connected,
		OAuthAccountMasked: res.AccountIDMasked,
		OAuthExpiresAt:     res.ExpiresAt,
		OAuthStatus:        res.Status,
	})
}

func (s *Server) handleRefreshLLMProviderOAuth(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "provider id is required")
		return
	}
	if s.oauthMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "codex oauth manager is not configured")
		return
	}

	provider, err := s.store.LLMProviders().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
		return
	}
	provider.ApplyDefaults()
	if provider.AuthType != store.AuthTypeOAuthCodex {
		writeAPIError(w, http.StatusBadRequest, "provider does not use codex oauth authentication")
		return
	}

	res, err := s.oauthMgr.ManualRefresh(r.Context(), id)
	if err != nil {
		s.writeCodexOAuthError(w, err)
		return
	}

	writeAPIJSON(w, http.StatusOK, CodexOAuthExchangeResponse{
		OK:                 true,
		ProviderID:         res.ProviderID,
		OAuthConnected:     res.Connected,
		OAuthAccountMasked: res.AccountIDMasked,
		OAuthExpiresAt:     res.ExpiresAt,
		OAuthStatus:        res.Status,
	})
}

func (s *Server) handleRevokeLLMProviderOAuth(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "provider id is required")
		return
	}

	if _, err := s.store.LLMProviders().GetByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
		return
	}

	if s.oauthMgr != nil {
		if err := s.oauthMgr.RevokeProvider(r.Context(), id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to revoke oauth credentials")
			return
		}
	} else {
		if err := s.store.LLMProviders().UpdateOAuthTokens(r.Context(), id, "", "", nil); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to revoke oauth credentials")
			return
		}
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"id":              id,
		"oauth_connected": false,
		"oauth_status":    oauth.OAuthStatusDisconnected,
	})
}

func (s *Server) writeCodexOAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "llm provider not found")
	case errors.Is(err, oauth.ErrInvalidCallbackInput):
		writeAPIError(w, http.StatusBadRequest, netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes))
	case errors.Is(err, oauth.ErrStateMismatch):
		writeAPIError(w, http.StatusBadRequest, "OAuth state 校验失败，请重新发起登录授权")
	case errors.Is(err, oauth.ErrFlowNotFound), errors.Is(err, oauth.ErrFlowExpired):
		writeAPIError(w, http.StatusBadRequest, "OAuth 登录会话不存在或已过期，请重新发起登录授权")
	case errors.Is(err, oauth.ErrPendingNotFound), errors.Is(err, oauth.ErrPendingExpired):
		writeAPIError(w, http.StatusBadRequest, "OAuth 临时授权凭证不存在或已过期，请重新完成登录")
	case errors.Is(err, oauth.ErrOAuthNotConnected):
		writeAPIError(w, http.StatusBadRequest, msgCodexOAuthNotConnected)
	case errors.Is(err, oauth.ErrCredentialCrypto):
		writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
	case errors.Is(err, oauth.ErrTokenExchange):
		writeAPIError(w, http.StatusBadGateway, "Codex OAuth 授权码换取令牌失败，请重新发起登录授权")
	case errors.Is(err, oauth.ErrTokenRefresh):
		writeAPIError(w, http.StatusBadGateway, "Codex OAuth 令牌刷新失败，请前往设置页重新授权")
	case errors.Is(err, oauth.ErrInvalidJWT):
		writeAPIError(w, http.StatusBadGateway, "Codex OAuth 返回的令牌格式无效")
	default:
		writeAPIError(w, http.StatusBadGateway, "Codex OAuth 处理失败，请稍后重试")
	}
}

// --- LLM Providers CRUD ---

func (s *Server) toLLMProviderResponse(p *store.LLMProvider) LLMProviderResponse {
	cp := *p
	cp.ApplyDefaults()

	apiKeySet := strings.TrimSpace(cp.APIKeyEncrypted) != ""
	masked := ""
	if apiKeySet {
		masked = "********"
		if s.encryptor != nil {
			if plain, err := s.encryptor.Decrypt(cp.APIKeyEncrypted); err == nil {
				masked = maskSecret(plain)
			}
		}
	}

	oauthConnected := strings.TrimSpace(cp.OAuthTokensEncrypted) != ""
	var oauthExpiresAt *time.Time
	oauthAccountMasked := ""
	if oauthConnected {
		oauthAccountMasked = oauth.MaskAccountID(cp.OAuthAccountID)
		if cp.OAuthExpiresAt != nil && !cp.OAuthExpiresAt.IsZero() {
			t := cp.OAuthExpiresAt.UTC()
			oauthExpiresAt = &t
		}
	}
	oauthStatus := computeOAuthStatusAt(s.now(), oauthExpiresAt, oauthConnected)

	extraCfg, _ := providers.ParseExtraConfig(cp.ExtraConfigJSON)
	detectedVision := providers.DetectSupportsVision(string(cp.ProviderType), cp.ModelID)
	effectiveVision := providers.ResolveSupportsVision(string(cp.ProviderType), cp.ModelID, &extraCfg)
	var visionOverride *bool
	if extraCfg.SupportsVision != nil {
		v := *extraCfg.SupportsVision
		visionOverride = &v
	}

	return LLMProviderResponse{
		ID:                     cp.ID,
		Name:                   cp.Name,
		ProviderType:           cp.ProviderType,
		WireAPI:                cp.WireAPI,
		AuthType:               cp.AuthType,
		BaseURL:                cp.BaseURL,
		ModelID:                cp.ModelID,
		Temperature:            cp.Temperature,
		MaxToolSteps:           cp.MaxToolSteps,
		IsDefault:              cp.IsDefault,
		APIKeySet:              apiKeySet,
		APIKeyMasked:           masked,
		OAuthConnected:         oauthConnected,
		OAuthAccountMasked:     oauthAccountMasked,
		OAuthExpiresAt:         oauthExpiresAt,
		OAuthStatus:            oauthStatus,
		ExtraConfig:            extraCfg,
		SupportsVision:         effectiveVision,
		SupportsVisionOverride: visionOverride,
		SupportsVisionDetected: detectedVision,
	}
}

func computeOAuthStatusAt(now time.Time, expiresAt *time.Time, connected bool) oauth.OAuthStatus {
	if !connected || expiresAt == nil || expiresAt.IsZero() {
		return oauth.OAuthStatusDisconnected
	}
	remaining := expiresAt.Sub(now)
	if remaining <= 0 {
		return oauth.OAuthStatusExpired
	}
	if remaining < oauth.DefaultExpiringMargin {
		return oauth.OAuthStatusExpiringSoon
	}
	return oauth.OAuthStatusValid
}

func maskSecret(plain string) string {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return ""
	}
	runes := []rune(plain)
	if len(runes) < 10 {
		return "********"
	}
	return string(runes[:3]) + "***" + string(runes[len(runes)-4:])
}

func (s *Server) encryptAPIKey(plain string) (string, error) {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return "", nil
	}
	if s.encryptor == nil {
		return "", store.ErrInvalidKey
	}
	return s.encryptor.Encrypt(plain)
}

func (s *Server) decryptAPIKey(encrypted string) (string, error) {
	encrypted = strings.TrimSpace(encrypted)
	if encrypted == "" {
		return "", nil
	}
	if s.encryptor == nil {
		return "", store.ErrInvalidKey
	}
	return s.encryptor.Decrypt(encrypted)
}

func encodeExtraConfigInput(cfg *providers.ProviderExtraConfig, rawJSON string) (string, error) {
	if cfg != nil {
		encoded, err := json.Marshal(cfg)
		if err != nil {
			return "", fmt.Errorf("encode extra_config: %w", providers.ErrInvalidProviderSpec)
		}
		return string(encoded), nil
	}
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		return "{}", nil
	}
	return trimmed, nil
}

func applyVisionOverrideToExtraConfigJSON(rawJSON string, override, fallback triStateBool) (string, error) {
	var selected *triStateBool
	if override.Set {
		selected = &override
	} else if fallback.Set {
		selected = &fallback
	}
	if selected == nil {
		return rawJSON, nil
	}
	cfg, err := providers.ParseExtraConfig(rawJSON)
	if err != nil {
		return "", err
	}
	if selected.Value == nil {
		cfg.SupportsVision = nil
	} else {
		v := *selected.Value
		cfg.SupportsVision = &v
	}
	return encodeExtraConfigInput(&cfg, "")
}

func (s *Server) handleListLLMProviders(w http.ResponseWriter, r *http.Request) {
	providerList, err := s.store.LLMProviders().List(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list llm providers")
		return
	}

	out := make([]LLMProviderResponse, 0, len(providerList))
	for _, p := range providerList {
		if p == nil {
			continue
		}
		out = append(out, s.toLLMProviderResponse(p))
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"providers": out,
	})
}

func (s *Server) handleCreateLLMProvider(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req createLLMProviderRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	explicitProviderType := strings.TrimSpace(string(req.ProviderType))
	providerType := store.ProviderType(explicitProviderType)
	if providerType == "" {
		providerType = store.ProviderTypeOpenAI
	}
	preset, ok := providers.GetPreset(providerType)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("unsupported provider_type %q", providerType))
		return
	}

	name := strings.TrimSpace(req.Name)
	modelID := strings.TrimSpace(req.ModelID)
	baseURL := strings.TrimSpace(req.BaseURL)
	wireAPI := store.WireAPI(strings.TrimSpace(string(req.WireAPI)))

	if providerType == store.ProviderTypeOpenCodeGo {
		resolvedWire, resolvedBase := providers.ResolveOpenCodeGoDefaults(modelID)
		if wireAPI == "" {
			wireAPI = resolvedWire
		}
		if baseURL == "" {
			baseURL = resolvedBase
		}
	}
	if wireAPI == "" {
		wireAPI = preset.DefaultWireAPI
	}
	if baseURL == "" && explicitProviderType != "" {
		baseURL = preset.DefaultBaseURL
	}

	if name == "" || baseURL == "" || modelID == "" {
		writeAPIError(w, http.StatusBadRequest, "name, base_url, and model_id are required")
		return
	}

	authType := store.AuthType(strings.TrimSpace(string(req.AuthType)))
	if authType == "" {
		switch providerType {
		case store.ProviderTypeCodex:
			authType = store.AuthTypeOAuthCodex
		case store.ProviderTypeOpenAI, store.ProviderTypeOllamaPro:
			if strings.TrimSpace(req.APIKey) == "" {
				authType = store.AuthTypeNone
			} else {
				authType = store.AuthTypeAPIKey
			}
		default:
			authType = preset.DefaultAuthType
		}
	}

	extraConfigJSON, err := encodeExtraConfigInput(req.ExtraConfig, req.ExtraConfigJSON)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		return
	}
	extraConfigJSON, err = applyVisionOverrideToExtraConfigJSON(extraConfigJSON, req.SupportsVisionOverride, req.SupportsVision)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		return
	}
	if err := providers.ValidateProviderSpec(providerType, wireAPI, authType, extraConfigJSON); err != nil {
		writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		return
	}

	temp := defaultLLMTemperature
	if req.Temperature != nil {
		if *req.Temperature < 0 || *req.Temperature > 2 {
			writeAPIError(w, http.StatusBadRequest, "temperature must be between 0 and 2")
			return
		}
		temp = *req.Temperature
	}

	maxSteps := req.MaxToolSteps
	if maxSteps <= 0 {
		maxSteps = defaultLLMMaxSteps
	}
	if maxSteps > 100 {
		writeAPIError(w, http.StatusBadRequest, "max_tool_steps must be at most 100")
		return
	}

	var (
		encryptedKey     string
		oauthEncrypted   string
		oauthAccountID   string
		oauthExpiresAt   *time.Time
		pendingToConsume string
	)

	switch authType {
	case store.AuthTypeAPIKey:
		encryptedKey, err = s.encryptAPIKey(req.APIKey)
		if err != nil {
			if errors.Is(err, store.ErrInvalidKey) {
				writeAPIError(w, http.StatusInternalServerError, "server encryption key is not configured")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to encrypt api key")
			return
		}

	case store.AuthTypeNone:
		encryptedKey = ""

	case store.AuthTypeOAuthCodex:
		if pendingID := strings.TrimSpace(req.PendingOAuthID); pendingID != "" {
			if s.oauthMgr == nil {
				writeAPIError(w, http.StatusServiceUnavailable, "codex oauth manager is not configured")
				return
			}
			// Peek first (do NOT consume yet) so validation or DB errors do not destroy draft credentials.
			creds, peekErr := s.oauthMgr.PeekPendingOAuth(pendingID)
			if peekErr != nil {
				s.writeCodexOAuthError(w, peekErr)
				return
			}
			reboundEnc, bindErr := s.oauthMgr.RebindPendingCredentialsForOrigin(creds, baseURL)
			if bindErr != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to bind oauth credentials to provider origin")
				return
			}
			oauthEncrypted = reboundEnc
			oauthAccountID = creds.AccountID
			exp := creds.ExpiresAt.UTC()
			oauthExpiresAt = &exp
			pendingToConsume = pendingID
		}
	}

	// Automatically promote the first configured provider to default.
	isDefault := req.IsDefault
	if !isDefault {
		if existing, listErr := s.store.LLMProviders().List(r.Context()); listErr == nil && len(existing) == 0 {
			isDefault = true
		}
	}

	id, err := generateResourceID("llm")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate provider id")
		return
	}

	apiKeyBoundOrigin := ""
	if strings.TrimSpace(encryptedKey) != "" {
		apiKeyBoundOrigin = store.NormalizeBaseURLOrigin(baseURL)
	}
	provider := &store.LLMProvider{
		ID:                   id,
		Name:                 name,
		ProviderType:         providerType,
		WireAPI:              wireAPI,
		AuthType:             authType,
		BaseURL:              baseURL,
		APIKeyEncrypted:      encryptedKey,
		APIKeyBoundOrigin:    apiKeyBoundOrigin,
		OAuthTokensEncrypted: oauthEncrypted,
		OAuthAccountID:       oauthAccountID,
		OAuthExpiresAt:       oauthExpiresAt,
		ModelID:              modelID,
		Temperature:          temp,
		MaxToolSteps:         maxSteps,
		ExtraConfigJSON:      extraConfigJSON,
		IsDefault:            isDefault,
	}
	if err := s.store.LLMProviders().Create(r.Context(), provider); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create llm provider")
		return
	}

	// Only consume draft pending_oauth_id AFTER SQLite persistence succeeded.
	if pendingToConsume != "" && s.oauthMgr != nil {
		_, _ = s.oauthMgr.ConsumePendingOAuth(pendingToConsume)
	}

	writeAPIJSON(w, http.StatusCreated, s.toLLMProviderResponse(provider))
}

func (s *Server) handleUpdateLLMProvider(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "provider id is required")
		return
	}

	var req updateLLMProviderRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	existing, err := s.store.LLMProviders().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
		return
	}
	existing.ApplyDefaults()
	prevProviderType := existing.ProviderType
	prevAuthType := existing.AuthType
	prevBaseURL := strings.TrimSpace(existing.BaseURL)
	prevAPIKeyEncrypted := existing.APIKeyEncrypted
	prevOAuthVersion := existing.OAuthVersion
	hadAPIKey := strings.TrimSpace(existing.APIKeyEncrypted) != ""
	hadOAuthTokens := strings.TrimSpace(existing.OAuthTokensEncrypted) != ""
	updateBaseURL := false
	updateAPIKey := false

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			writeAPIError(w, http.StatusBadRequest, "name cannot be empty")
			return
		}
		existing.Name = name
	}
	if req.BaseURL != nil {
		baseURL := strings.TrimSpace(*req.BaseURL)
		if baseURL == "" {
			writeAPIError(w, http.StatusBadRequest, "base_url cannot be empty")
			return
		}
		if baseURL != prevBaseURL {
			updateBaseURL = true
			existing.BaseURL = baseURL
		}
	}
	if req.ModelID != nil {
		modelID := strings.TrimSpace(*req.ModelID)
		if modelID == "" {
			writeAPIError(w, http.StatusBadRequest, "model_id cannot be empty")
			return
		}
		existing.ModelID = modelID
	}
	if req.Temperature != nil {
		if *req.Temperature < 0 || *req.Temperature > 2 {
			writeAPIError(w, http.StatusBadRequest, "temperature must be between 0 and 2")
			return
		}
		existing.Temperature = *req.Temperature
	}
	if req.MaxToolSteps != nil {
		if *req.MaxToolSteps <= 0 || *req.MaxToolSteps > 100 {
			writeAPIError(w, http.StatusBadRequest, "max_tool_steps must be between 1 and 100")
			return
		}
		existing.MaxToolSteps = *req.MaxToolSteps
	}
	if req.IsDefault != nil {
		existing.IsDefault = *req.IsDefault
	}

	if req.ProviderType != nil {
		pt := store.ProviderType(strings.TrimSpace(string(*req.ProviderType)))
		preset, ok := providers.GetPreset(pt)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("unsupported provider_type %q", pt))
			return
		}
		existing.ProviderType = pt
		if pt != prevProviderType {
			if req.WireAPI == nil && !pt.SupportsWireAPI(existing.WireAPI) {
				if pt == store.ProviderTypeOpenCodeGo {
					resolvedWire, _ := providers.ResolveOpenCodeGoDefaults(existing.ModelID)
					existing.WireAPI = resolvedWire
				} else {
					existing.WireAPI = preset.DefaultWireAPI
				}
			}
			if req.AuthType == nil && !pt.SupportsAuthType(existing.AuthType) {
				existing.AuthType = preset.DefaultAuthType
			}
		}
	}

	if req.WireAPI != nil {
		wa := store.WireAPI(strings.TrimSpace(string(*req.WireAPI)))
		if wa == "" {
			if existing.ProviderType == store.ProviderTypeOpenCodeGo {
				wa, _ = providers.ResolveOpenCodeGoDefaults(existing.ModelID)
			} else if preset, ok := providers.GetPreset(existing.ProviderType); ok {
				wa = preset.DefaultWireAPI
			}
		}
		existing.WireAPI = wa
	}

	if req.AuthType != nil {
		at := store.AuthType(strings.TrimSpace(string(*req.AuthType)))
		if at == "" {
			writeAPIError(w, http.StatusBadRequest, "auth_type cannot be empty")
			return
		}
		existing.AuthType = at
	} else {
		// Convenience for legacy callers updating api_key / clear_api_key without sending auth_type.
		if req.ClearAPIKey && existing.AuthType == store.AuthTypeAPIKey && existing.ProviderType.SupportsAuthType(store.AuthTypeNone) {
			existing.AuthType = store.AuthTypeNone
		} else if !req.ClearAPIKey && req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" &&
			existing.AuthType == store.AuthTypeNone && existing.ProviderType.SupportsAuthType(store.AuthTypeAPIKey) {
			existing.AuthType = store.AuthTypeAPIKey
		}
	}

	if req.ExtraConfig != nil {
		encoded, encErr := encodeExtraConfigInput(req.ExtraConfig, "")
		if encErr != nil {
			writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(encErr))
			return
		}
		existing.ExtraConfigJSON = encoded
	} else if req.ExtraConfigJSON != nil {
		trimmed := strings.TrimSpace(*req.ExtraConfigJSON)
		if trimmed == "" {
			trimmed = "{}"
		}
		existing.ExtraConfigJSON = trimmed
	}
	if updatedExtra, vErr := applyVisionOverrideToExtraConfigJSON(existing.ExtraConfigJSON, req.SupportsVisionOverride, req.SupportsVision); vErr != nil {
		writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(vErr))
		return
	} else {
		existing.ExtraConfigJSON = updatedExtra
	}

	if err := providers.ValidateProviderSpec(existing.ProviderType, existing.WireAPI, existing.AuthType, existing.ExtraConfigJSON); err != nil {
		writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		return
	}

	// Anti-exfiltration rule (SEC-06): if base_url changes origin (scheme / normalized host /
	// effective port), unconditionally clear previously persisted credentials and require
	// explicit new credentials whenever staying on or switching to an authenticated mode.
	baseURLChangedOrigin := prevBaseURL != "" && !isSameOriginBaseURL(existing.BaseURL, prevBaseURL)
	if baseURLChangedOrigin {
		existing.APIKeyEncrypted = ""
		existing.APIKeyBoundOrigin = ""
		existing.OAuthTokensEncrypted = ""
		existing.OAuthAccountID = ""
		existing.OAuthExpiresAt = nil
		updateAPIKey = true

		switch existing.AuthType {
		case store.AuthTypeAPIKey:
			hasNewKey := !req.ClearAPIKey && req.APIKey != nil && strings.TrimSpace(*req.APIKey) != ""
			if !hasNewKey && (hadAPIKey || prevAuthType == store.AuthTypeAPIKey) {
				writeAPIError(w, http.StatusBadRequest, msgCrossOriginKeyRefused)
				return
			}
		case store.AuthTypeOAuthCodex:
			hasNewOAuth := req.PendingOAuthID != nil && strings.TrimSpace(*req.PendingOAuthID) != ""
			if !hasNewOAuth && (hadOAuthTokens || prevAuthType == store.AuthTypeOAuthCodex) {
				writeAPIError(w, http.StatusBadRequest, msgCrossOriginOAuthRefused)
				return
			}
		}
	}

	// Clean up residual encrypted credentials whenever auth_type changes.
	if existing.AuthType != prevAuthType {
		if prevAuthType == store.AuthTypeAPIKey {
			existing.APIKeyEncrypted = ""
			existing.APIKeyBoundOrigin = ""
			updateAPIKey = true
		}
		if prevAuthType == store.AuthTypeOAuthCodex {
			existing.OAuthTokensEncrypted = ""
			existing.OAuthAccountID = ""
			existing.OAuthExpiresAt = nil
		}
	}

	// Track whether this edit intentionally mutates OAuth credentials.
	// Editing normal provider metadata (name, model, temperature, etc.) MUST use
	// column-level updates so stale snapshots never overwrite concurrent
	// API key updates, base_url origin changes, or OAuth token refreshes/revocations (R-04 / B-2).
	clearOAuth := false
	var pendingOAuthCreds *oauth.PendingOAuthCredentials
	var pendingToConsume string

	if baseURLChangedOrigin && (prevAuthType == store.AuthTypeOAuthCodex || hadOAuthTokens) {
		clearOAuth = true
	}
	if existing.AuthType != prevAuthType && prevAuthType == store.AuthTypeOAuthCodex {
		clearOAuth = true
	}

	switch existing.AuthType {
	case store.AuthTypeAPIKey:
		if prevAuthType == store.AuthTypeOAuthCodex || hadOAuthTokens {
			clearOAuth = true
		}

		if req.ClearAPIKey {
			existing.APIKeyEncrypted = ""
			existing.APIKeyBoundOrigin = ""
			updateAPIKey = true
		} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
			encryptedKey, encErr := s.encryptAPIKey(*req.APIKey)
			if encErr != nil {
				if errors.Is(encErr, store.ErrInvalidKey) {
					writeAPIError(w, http.StatusInternalServerError, "server encryption key is not configured")
					return
				}
				writeAPIError(w, http.StatusInternalServerError, "failed to encrypt api key")
				return
			}
			existing.APIKeyEncrypted = encryptedKey
			existing.APIKeyBoundOrigin = store.NormalizeBaseURLOrigin(existing.BaseURL)
			updateAPIKey = true
		}

	case store.AuthTypeNone:
		if hadAPIKey || existing.AuthType != prevAuthType {
			existing.APIKeyEncrypted = ""
			existing.APIKeyBoundOrigin = ""
			updateAPIKey = true
		}
		if prevAuthType == store.AuthTypeOAuthCodex || hadOAuthTokens {
			clearOAuth = true
		}

	case store.AuthTypeOAuthCodex:
		if hadAPIKey || existing.AuthType != prevAuthType {
			existing.APIKeyEncrypted = ""
			existing.APIKeyBoundOrigin = ""
			updateAPIKey = true
		}
		if req.PendingOAuthID != nil && strings.TrimSpace(*req.PendingOAuthID) != "" {
			pendingID := strings.TrimSpace(*req.PendingOAuthID)
			if s.oauthMgr == nil {
				writeAPIError(w, http.StatusServiceUnavailable, "codex oauth manager is not configured")
				return
			}
			// Peek first; only Consume after DB persistence succeeds.
			creds, peekErr := s.oauthMgr.PeekPendingOAuth(pendingID)
			if peekErr != nil {
				s.writeCodexOAuthError(w, peekErr)
				return
			}
			pendingOAuthCreds = creds
			pendingToConsume = pendingID
			clearOAuth = false
		}
	}

	// Persist provider config, base_url (only when explicitly changed), api_key (only
	// when explicitly set/cleared or origin-changed), and any OAuth clear/replace inside
	// ONE atomic SQLite transaction with CAS guards (R-04 / B-2).
	updateParams := store.ProviderConfigUpdateParams{
		Provider:      existing,
		UpdateBaseURL: updateBaseURL,
		UpdateAPIKey:  updateAPIKey,
		OAuthMutation: store.ProviderOAuthKeep,
	}
	if updateBaseURL || updateAPIKey {
		updateParams.ExpectedBaseURL = prevBaseURL
		ver := prevOAuthVersion
		updateParams.ExpectedOAuthVersion = &ver
		prevKey := prevAPIKeyEncrypted
		updateParams.ExpectedAPIKeyEncrypted = &prevKey
	}

	if pendingOAuthCreds != nil {
		reboundEnc := pendingOAuthCreds.TokensEncrypted
		if s.oauthMgr != nil {
			var bindErr error
			reboundEnc, bindErr = s.oauthMgr.RebindPendingCredentialsForOrigin(pendingOAuthCreds, existing.BaseURL)
			if bindErr != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to bind oauth credentials to provider origin")
				return
			}
		}
		exp := pendingOAuthCreds.ExpiresAt.UTC()
		updateParams.OAuthMutation = store.ProviderOAuthReplace
		updateParams.OAuthTokensEncrypted = reboundEnc
		updateParams.OAuthAccountID = pendingOAuthCreds.AccountID
		updateParams.OAuthExpiresAt = &exp
	} else if clearOAuth {
		updateParams.OAuthMutation = store.ProviderOAuthClear
	}

	commitUpdate := func() error {
		return s.store.LLMProviders().UpdateConfigAndOAuth(r.Context(), updateParams)
	}

	var updateErr error
	if s.oauthMgr != nil && (updateParams.OAuthMutation != store.ProviderOAuthKeep || updateBaseURL) {
		updateErr = s.oauthMgr.RunExclusive(r.Context(), existing.ID, updateParams.OAuthMutation == store.ProviderOAuthClear, commitUpdate)
	} else {
		updateErr = commitUpdate()
	}
	if updateErr != nil {
		if errors.Is(updateErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		if errors.Is(updateErr, store.ErrConflict) {
			writeAPIError(w, http.StatusConflict, "provider configuration or oauth state changed concurrently; please refresh and retry")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update llm provider")
		return
	}

	if pendingToConsume != "" && s.oauthMgr != nil {
		_, _ = s.oauthMgr.ConsumePendingOAuth(pendingToConsume)
	}
	if s.orchestrator != nil {
		s.orchestrator.ClearAutoReviewCaches()
	}

	if fresh, loadErr := s.store.LLMProviders().GetByID(r.Context(), existing.ID); loadErr == nil && fresh != nil {
		existing = fresh
	}

	writeAPIJSON(w, http.StatusOK, s.toLLMProviderResponse(existing))
}

func (s *Server) handleSetDefaultLLMProvider(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "provider id is required")
		return
	}

	if err := s.store.LLMProviders().SetDefault(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to set default llm provider")
		return
	}
	if s.orchestrator != nil {
		s.orchestrator.ClearAutoReviewCaches()
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func (s *Server) handleDeleteLLMProvider(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "provider id is required")
		return
	}

	if err := s.store.LLMProviders().Delete(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to delete llm provider")
		return
	}

	if s.oauthMgr != nil {
		s.oauthMgr.CleanupProvider(id)
	}
	if s.orchestrator != nil {
		s.orchestrator.ClearAutoReviewCaches()
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

// --- LLM Provider Connectivity Testing ---

func (s *Server) handleTestSavedLLMProvider(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIError(w, http.StatusBadRequest, "provider id is required")
		return
	}

	provider, err := s.store.LLMProviders().GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
		return
	}
	provider.ApplyDefaults()

	start := time.Now()

	// Preserve legacy test hook override when explicitly injected in tests.
	if s.cfg.LLMTestFunc != nil {
		if strings.TrimSpace(provider.APIKeyEncrypted) != "" {
			curOrigin := store.NormalizeBaseURLOrigin(provider.BaseURL)
			boundOrigin := strings.TrimSpace(provider.APIKeyBoundOrigin)
			if curOrigin == "" || boundOrigin == "" || boundOrigin != curOrigin {
				writeAPIError(w, http.StatusBadRequest, msgCrossOriginKeyRefused)
				return
			}
		}
		apiKey, decErr := s.decryptAPIKey(provider.APIKeyEncrypted)
		if decErr != nil {
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
			return
		}
		temp := provider.Temperature
		res, testErr := s.cfg.LLMTestFunc(r.Context(), ai.ClientConfig{
			BaseURL:     provider.BaseURL,
			APIKey:      apiKey,
			ModelID:     provider.ModelID,
			Temperature: &temp,
		})
		if testErr != nil {
			writeAPIJSON(w, http.StatusOK, wire.ConnectionTestResult{
				OK:                   false,
				LatencyMS:            time.Since(start).Milliseconds(),
				Model:                provider.ModelID,
				ToolCallingSupported: false,
				Message:              sanitizeLLMTestError(testErr),
			})
			return
		}
		writeAPIJSON(w, http.StatusOK, res)
		return
	}

	if s.clientFactory == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "llm client factory is not configured")
		return
	}

	client, err := s.clientFactory.BuildFromProvider(provider)
	if err != nil {
		if errors.Is(err, providers.ErrCredentialDecrypt) || errors.Is(err, oauth.ErrCredentialCrypto) {
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
			return
		}
		writeAPIJSON(w, http.StatusOK, wire.ConnectionTestResult{
			OK:                   false,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                provider.ModelID,
			ToolCallingSupported: false,
			Message:              sanitizeLLMTestError(err),
		})
		return
	}

	testCtx := usage.WithAttribution(r.Context(), usage.Attribution{
		Purpose:   store.UsagePurposeConnectionTest,
		ActorType: store.UsageActorUser,
	})
	res, err := client.TestConnection(testCtx)
	if err != nil {
		if errors.Is(err, providers.ErrCredentialDecrypt) || errors.Is(err, oauth.ErrCredentialCrypto) {
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
			return
		}
		writeAPIJSON(w, http.StatusOK, wire.ConnectionTestResult{
			OK:                   false,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                provider.ModelID,
			ToolCallingSupported: false,
			Message:              sanitizeLLMTestError(err),
		})
		return
	}

	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleTestRawLLMProvider(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req testRawLLMProviderRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	providerID := strings.TrimSpace(req.ProviderID)
	explicitProviderType := strings.TrimSpace(string(req.ProviderType))
	providerType := store.ProviderType(explicitProviderType)
	wireAPI := store.WireAPI(strings.TrimSpace(string(req.WireAPI)))
	authType := store.AuthType(strings.TrimSpace(string(req.AuthType)))
	baseURL := strings.TrimSpace(req.BaseURL)
	modelID := strings.TrimSpace(req.ModelID)
	apiKey := strings.TrimSpace(req.APIKey)
	pendingOAuthID := strings.TrimSpace(req.PendingOAuthID)
	temp := req.Temperature

	extraConfigJSON := ""
	hasExplicitExtra := req.ExtraConfig != nil || strings.TrimSpace(req.ExtraConfigJSON) != ""
	if hasExplicitExtra {
		var encErr error
		extraConfigJSON, encErr = encodeExtraConfigInput(req.ExtraConfig, req.ExtraConfigJSON)
		if encErr != nil {
			writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(encErr))
			return
		}
	}

	if providerID != "" {
		saved, err := s.store.LLMProviders().GetByID(r.Context(), providerID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
			return
		}
		saved.ApplyDefaults()

		if providerType == "" {
			providerType = saved.ProviderType
			explicitProviderType = string(saved.ProviderType)
		}
		if wireAPI == "" {
			wireAPI = saved.WireAPI
		}
		if authType == "" {
			authType = saved.AuthType
		}
		if baseURL == "" {
			baseURL = strings.TrimSpace(saved.BaseURL)
		}
		if modelID == "" {
			modelID = strings.TrimSpace(saved.ModelID)
		}
		if temp == nil {
			t := saved.Temperature
			temp = &t
		}
		if !hasExplicitExtra {
			extraConfigJSON = saved.ExtraConfigJSON
		}

		sameOrigin := isSameOriginBaseURL(baseURL, saved.BaseURL)

		// Anti-exfiltration rule: only reuse stored credentials when the draft base_url
		// has the exact same origin (scheme + normalized host + port) as BOTH the saved
		// provider's base_url AND its api_key_bound_origin.
		if apiKey == "" && strings.TrimSpace(saved.APIKeyEncrypted) != "" &&
			authType != store.AuthTypeNone && authType != store.AuthTypeOAuthCodex {
			draftOrigin := store.NormalizeBaseURLOrigin(baseURL)
			boundOrigin := strings.TrimSpace(saved.APIKeyBoundOrigin)
			if !sameOrigin || draftOrigin == "" || boundOrigin == "" || boundOrigin != draftOrigin {
				writeAPIError(w, http.StatusBadRequest, msgCrossOriginKeyRefused)
				return
			}
			decrypted, decErr := s.decryptAPIKey(saved.APIKeyEncrypted)
			if decErr != nil {
				writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
				return
			}
			apiKey = decrypted
		}

		if authType == store.AuthTypeOAuthCodex && pendingOAuthID == "" && strings.TrimSpace(saved.OAuthTokensEncrypted) != "" {
			if !sameOrigin {
				writeAPIError(w, http.StatusBadRequest, msgCrossOriginOAuthRefused)
				return
			}
		}

		if !sameOrigin {
			providerID = ""
		}
	}

	if providerType == "" {
		providerType = store.ProviderTypeOpenAI
	}
	preset, ok := providers.GetPreset(providerType)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("unsupported provider_type %q", providerType))
		return
	}

	if providerType == store.ProviderTypeOpenCodeGo {
		resolvedWire, resolvedBase := providers.ResolveOpenCodeGoDefaults(modelID)
		if wireAPI == "" {
			wireAPI = resolvedWire
		}
		if baseURL == "" {
			baseURL = resolvedBase
		}
	}
	if wireAPI == "" {
		wireAPI = preset.DefaultWireAPI
	}
	if baseURL == "" && explicitProviderType != "" {
		baseURL = preset.DefaultBaseURL
	}
	if baseURL == "" || modelID == "" {
		writeAPIError(w, http.StatusBadRequest, "base_url and model_id are required")
		return
	}

	if authType == "" {
		switch providerType {
		case store.ProviderTypeCodex:
			authType = store.AuthTypeOAuthCodex
		case store.ProviderTypeOpenAI, store.ProviderTypeOllamaPro:
			if apiKey == "" {
				authType = store.AuthTypeNone
			} else {
				authType = store.AuthTypeAPIKey
			}
		default:
			authType = preset.DefaultAuthType
		}
	}

	if strings.TrimSpace(extraConfigJSON) == "" {
		extraConfigJSON = "{}"
	}
	if err := providers.ValidateProviderSpec(providerType, wireAPI, authType, extraConfigJSON); err != nil {
		writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		return
	}

	start := time.Now()

	// Preserve legacy test hook override when explicitly injected in tests.
	if s.cfg.LLMTestFunc != nil {
		res, err := s.cfg.LLMTestFunc(r.Context(), ai.ClientConfig{
			BaseURL:     baseURL,
			APIKey:      apiKey,
			ModelID:     modelID,
			Temperature: temp,
		})
		if err != nil {
			writeAPIJSON(w, http.StatusOK, wire.ConnectionTestResult{
				OK:                   false,
				LatencyMS:            time.Since(start).Milliseconds(),
				Model:                modelID,
				ToolCallingSupported: false,
				Message:              sanitizeLLMTestError(err),
			})
			return
		}
		writeAPIJSON(w, http.StatusOK, res)
		return
	}

	if s.clientFactory == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "llm client factory is not configured")
		return
	}

	// BuildFromDraft uses PeekPendingOAuth (read-only) so repeated draft tests never consume pending_oauth_id.
	client, err := s.clientFactory.BuildFromDraft(providers.DraftProviderConfig{
		ProviderID:      providerID,
		ProviderType:    providerType,
		WireAPI:         wireAPI,
		AuthType:        authType,
		BaseURL:         baseURL,
		APIKey:          apiKey,
		PendingOAuthID:  pendingOAuthID,
		ModelID:         modelID,
		Temperature:     temp,
		ExtraConfigJSON: extraConfigJSON,
	})
	if err != nil {
		switch {
		case errors.Is(err, providers.ErrCredentialDecrypt), errors.Is(err, oauth.ErrCredentialCrypto):
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
		case errors.Is(err, providers.ErrInvalidProviderSpec),
			errors.Is(err, providers.ErrReservedHeader),
			errors.Is(err, providers.ErrUnsupportedProvider):
			writeAPIError(w, http.StatusBadRequest, sanitizeProviderSpecError(err))
		default:
			writeAPIJSON(w, http.StatusOK, wire.ConnectionTestResult{
				OK:                   false,
				LatencyMS:            time.Since(start).Milliseconds(),
				Model:                modelID,
				ToolCallingSupported: false,
				Message:              sanitizeLLMTestError(err),
			})
		}
		return
	}

	res, err := client.TestConnection(r.Context())
	if err != nil {
		if errors.Is(err, providers.ErrCredentialDecrypt) || errors.Is(err, oauth.ErrCredentialCrypto) {
			writeAPIError(w, http.StatusInternalServerError, msgDecryptCredentialsFailed)
			return
		}
		writeAPIJSON(w, http.StatusOK, wire.ConnectionTestResult{
			OK:                   false,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                modelID,
			ToolCallingSupported: false,
			Message:              sanitizeLLMTestError(err),
		})
		return
	}

	writeAPIJSON(w, http.StatusOK, res)
}

// isSameOriginBaseURL reports whether two HTTP(S) base URLs have the exact same
// scheme, normalized lowercase host (without trailing dot), and effective port.
func isSameOriginBaseURL(rawA, rawB string) bool {
	return store.IsSameOriginBaseURL(rawA, rawB)
}

func isNetguardError(err error) bool {
	return errors.Is(err, netguard.ErrBlockedIP) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrBlockedScheme) ||
		errors.Is(err, netguard.ErrUserinfoNotAllowed) ||
		errors.Is(err, netguard.ErrPrivateNetworkNotAllowed) ||
		errors.Is(err, netguard.ErrHTTPSRequired) ||
		errors.Is(err, netguard.ErrBlockedProxy) ||
		errors.Is(err, netguard.ErrInvalidTargetURL)
}

func sanitizeProviderSpecError(err error) string {
	if err == nil {
		return "invalid provider configuration"
	}
	switch {
	case errors.Is(err, providers.ErrReservedHeader):
		return "custom_headers contains a reserved security header name"
	case errors.Is(err, netguard.ErrBlockedIP), errors.Is(err, netguard.ErrBlockedHost):
		return "target base_url is blocked by server SSRF security policy"
	case errors.Is(err, netguard.ErrPrivateNetworkNotAllowed):
		return "private network target is not allowed by current SSRF policy"
	case errors.Is(err, netguard.ErrHTTPSRequired):
		return "https scheme is required for this provider"
	case errors.Is(err, netguard.ErrBlockedScheme):
		return "only http and https schemes are allowed for base_url"
	case errors.Is(err, netguard.ErrUserinfoNotAllowed):
		return "base_url must not contain embedded credentials"
	case errors.Is(err, netguard.ErrBlockedProxy):
		return "configured proxy address is blocked by security policy"
	default:
		return netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes)
	}
}

func sanitizeLLMTestError(err error) string {
	if err == nil {
		return "failed to connect to upstream LLM provider"
	}
	switch {
	case errors.Is(err, oauth.ErrOAuthNotConnected):
		return msgCodexOAuthNotConnected
	case errors.Is(err, oauth.ErrPendingNotFound), errors.Is(err, oauth.ErrPendingExpired):
		return "OAuth 临时授权凭证不存在或已过期，请重新完成登录"
	case errors.Is(err, oauth.ErrTokenRefresh):
		return "Codex OAuth 令牌刷新失败，请前往设置页重新登录"
	case errors.Is(err, providers.ErrCredentialDecrypt), errors.Is(err, oauth.ErrCredentialCrypto):
		return msgDecryptCredentialsFailed
	case isNetguardError(err):
		return sanitizeProviderSpecError(err)
	case errors.Is(err, wire.ErrInvalidEndpoint):
		return "invalid base_url: only http and https URLs without embedded credentials are allowed"
	}

	var wireErr *wire.APIError
	if errors.As(err, &wireErr) {
		if wireErr.StatusCode == http.StatusUnauthorized || wireErr.StatusCode == http.StatusForbidden {
			return "authentication failed with upstream LLM provider"
		}
		if wireErr.StatusCode == http.StatusTooManyRequests && wireErr.PlanType != "" {
			if wireErr.ResetsAt > 0 {
				resetTime := time.Unix(wireErr.ResetsAt, 0).UTC().Format(time.RFC3339)
				return netguard.RedactAndTruncate(
					fmt.Sprintf("Codex 配额已达上限（plan=%s，重置时间 %s）", wireErr.PlanType, resetTime),
					netguard.DefaultMaxErrorMessageBytes,
				)
			}
			return netguard.RedactAndTruncate(
				fmt.Sprintf("Codex 配额已达上限（plan=%s）", wireErr.PlanType),
				netguard.DefaultMaxErrorMessageBytes,
			)
		}
		if wireErr.Message != "" {
			return netguard.RedactAndTruncate(wireErr.Message, netguard.DefaultMaxErrorMessageBytes)
		}
		return http.StatusText(wireErr.StatusCode)
	}

	var legacyErr *ai.APIError
	if errors.As(err, &legacyErr) {
		if legacyErr.StatusCode == http.StatusUnauthorized || legacyErr.StatusCode == http.StatusForbidden {
			return "authentication failed with upstream LLM provider"
		}
		if legacyErr.Message != "" {
			return netguard.RedactAndTruncate(legacyErr.Message, netguard.DefaultMaxErrorMessageBytes)
		}
		return http.StatusText(legacyErr.StatusCode)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "connection to upstream LLM provider timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "connection test canceled"
	}
	return "failed to connect to upstream LLM provider"
}
