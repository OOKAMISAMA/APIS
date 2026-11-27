package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultLLMTemperature = 0.1
	defaultLLMMaxSteps    = 15
	maxGlobalContextRunes = 16000
)

// SettingsOverviewResponse is returned by GET /api/v1/settings.
type SettingsOverviewResponse struct {
	GlobalContext     string           `json:"global_context"`
	L1CustomWhitelist []string         `json:"l1_custom_whitelist"`
	DisabledBuiltins  []string         `json:"disabled_builtins"`
	BuiltinL1Rules    []guard.RuleMeta `json:"builtin_l1_rules"`
	BuiltinL3Rules    []guard.RuleMeta `json:"builtin_l3_rules"`
	LLMProvidersCount int              `json:"llm_providers_count"`
	HasLLMProvider    bool             `json:"has_llm_provider"`
}

// LLMProviderResponse is the strictly redacted HTTP representation of an LLMProvider.
// It never exposes plaintext or encrypted API keys.
type LLMProviderResponse struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	BaseURL      string  `json:"base_url"`
	ModelID      string  `json:"model_id"`
	Temperature  float64 `json:"temperature"`
	MaxToolSteps int     `json:"max_tool_steps"`
	IsDefault    bool    `json:"is_default"`
	APIKeySet    bool    `json:"api_key_set"`
	APIKeyMasked string  `json:"api_key_masked"`
}

type putGlobalContextRequest struct {
	GlobalContext string `json:"global_context"`
}

type putSecurityPolicyRequest struct {
	CustomCommands    []string `json:"custom_commands"`
	L1CustomWhitelist []string `json:"l1_custom_whitelist,omitempty"`
	CustomWhitelist   []string `json:"custom_whitelist,omitempty"`
	DisabledBuiltins  []string `json:"disabled_builtins"`
	DisabledBuiltin   []string `json:"disabled_builtin,omitempty"`
}

type createLLMProviderRequest struct {
	Name         string   `json:"name"`
	BaseURL      string   `json:"base_url"`
	APIKey       string   `json:"api_key,omitempty"`
	ModelID      string   `json:"model_id"`
	Temperature  *float64 `json:"temperature,omitempty"`
	MaxToolSteps int      `json:"max_tool_steps,omitempty"`
	IsDefault    bool     `json:"is_default,omitempty"`
}

type updateLLMProviderRequest struct {
	Name         *string  `json:"name,omitempty"`
	BaseURL      *string  `json:"base_url,omitempty"`
	APIKey       *string  `json:"api_key,omitempty"`
	ClearAPIKey  bool     `json:"clear_api_key,omitempty"`
	ModelID      *string  `json:"model_id,omitempty"`
	Temperature  *float64 `json:"temperature,omitempty"`
	MaxToolSteps *int     `json:"max_tool_steps,omitempty"`
	IsDefault    *bool    `json:"is_default,omitempty"`
}

type testRawLLMProviderRequest struct {
	ProviderID  string   `json:"provider_id,omitempty"`
	BaseURL     string   `json:"base_url"`
	APIKey      string   `json:"api_key,omitempty"`
	ModelID     string   `json:"model_id"`
	Temperature *float64 `json:"temperature,omitempty"`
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

	providers, err := s.store.LLMProviders().List(r.Context())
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

	writeAPIJSON(w, http.StatusOK, SettingsOverviewResponse{
		GlobalContext:     globalCtx,
		L1CustomWhitelist: guardCfg.CustomWhitelist,
		DisabledBuiltins:  guardCfg.DisabledBuiltin,
		BuiltinL1Rules:    l1Rules,
		BuiltinL3Rules:    l3Rules,
		LLMProvidersCount: len(providers),
		HasLLMProvider:    len(providers) > 0,
	})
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

// --- LLM Providers ---

func (s *Server) toLLMProviderResponse(p *store.LLMProvider) LLMProviderResponse {
	apiKeySet := strings.TrimSpace(p.APIKeyEncrypted) != ""
	masked := ""
	if apiKeySet {
		masked = "********"
		if s.encryptor != nil {
			if plain, err := s.encryptor.Decrypt(p.APIKeyEncrypted); err == nil {
				masked = maskSecret(plain)
			}
		}
	}
	return LLMProviderResponse{
		ID:           p.ID,
		Name:         p.Name,
		BaseURL:      p.BaseURL,
		ModelID:      p.ModelID,
		Temperature:  p.Temperature,
		MaxToolSteps: p.MaxToolSteps,
		IsDefault:    p.IsDefault,
		APIKeySet:    apiKeySet,
		APIKeyMasked: masked,
	}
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

func (s *Server) handleListLLMProviders(w http.ResponseWriter, r *http.Request) {
	providers, err := s.store.LLMProviders().List(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list llm providers")
		return
	}

	out := make([]LLMProviderResponse, 0, len(providers))
	for _, p := range providers {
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

	name := strings.TrimSpace(req.Name)
	baseURL := strings.TrimSpace(req.BaseURL)
	modelID := strings.TrimSpace(req.ModelID)
	if name == "" || baseURL == "" || modelID == "" {
		writeAPIError(w, http.StatusBadRequest, "name, base_url, and model_id are required")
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

	encryptedKey, err := s.encryptAPIKey(req.APIKey)
	if err != nil {
		if errors.Is(err, store.ErrInvalidKey) {
			writeAPIError(w, http.StatusInternalServerError, "server encryption key is not configured")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to encrypt api key")
		return
	}

	// Automatically promote the first configured provider to default.
	isDefault := req.IsDefault
	if !isDefault {
		if existing, err := s.store.LLMProviders().List(r.Context()); err == nil && len(existing) == 0 {
			isDefault = true
		}
	}

	id, err := generateResourceID("llm")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate provider id")
		return
	}

	provider := &store.LLMProvider{
		ID:              id,
		Name:            name,
		BaseURL:         baseURL,
		APIKeyEncrypted: encryptedKey,
		ModelID:         modelID,
		Temperature:     temp,
		MaxToolSteps:    maxSteps,
		IsDefault:       isDefault,
	}
	if err := s.store.LLMProviders().Create(r.Context(), provider); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create llm provider")
		return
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
		existing.BaseURL = baseURL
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

	if req.ClearAPIKey {
		existing.APIKeyEncrypted = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		encryptedKey, err := s.encryptAPIKey(*req.APIKey)
		if err != nil {
			if errors.Is(err, store.ErrInvalidKey) {
				writeAPIError(w, http.StatusInternalServerError, "server encryption key is not configured")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to encrypt api key")
			return
		}
		existing.APIKeyEncrypted = encryptedKey
	}

	if err := s.store.LLMProviders().Update(r.Context(), existing); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "llm provider not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update llm provider")
		return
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

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func (s *Server) runLLMConnectionTest(ctx context.Context, clientCfg ai.ClientConfig) (*ai.ConnectionTestResult, error) {
	if s.cfg.LLMTestFunc != nil {
		return s.cfg.LLMTestFunc(ctx, clientCfg)
	}
	if clientCfg.HTTPClient == nil && s.cfg.LLMTestHTTPClient != nil {
		clientCfg.HTTPClient = s.cfg.LLMTestHTTPClient
	}
	client, err := ai.NewOpenAIClient(clientCfg)
	if err != nil {
		return nil, err
	}
	return client.TestConnection(ctx)
}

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

	apiKey, err := s.decryptAPIKey(provider.APIKeyEncrypted)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to decrypt provider credentials")
		return
	}

	temp := provider.Temperature
	start := time.Now()
	res, err := s.runLLMConnectionTest(r.Context(), ai.ClientConfig{
		BaseURL:     provider.BaseURL,
		APIKey:      apiKey,
		ModelID:     provider.ModelID,
		Temperature: &temp,
	})
	if err != nil {
		writeAPIJSON(w, http.StatusOK, ai.ConnectionTestResult{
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

	baseURL := strings.TrimSpace(req.BaseURL)
	modelID := strings.TrimSpace(req.ModelID)
	apiKey := strings.TrimSpace(req.APIKey)

	if pid := strings.TrimSpace(req.ProviderID); pid != "" {
		provider, err := s.store.LLMProviders().GetByID(r.Context(), pid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "llm provider not found")
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "failed to load llm provider")
			return
		}
		if baseURL == "" {
			baseURL = provider.BaseURL
		}
		if modelID == "" {
			modelID = provider.ModelID
		}
		if apiKey == "" && provider.APIKeyEncrypted != "" {
			decrypted, err := s.decryptAPIKey(provider.APIKeyEncrypted)
			if err != nil {
				writeAPIError(w, http.StatusInternalServerError, "failed to decrypt provider credentials")
				return
			}
			apiKey = decrypted
		}
	}

	if baseURL == "" || modelID == "" {
		writeAPIError(w, http.StatusBadRequest, "base_url and model_id are required")
		return
	}

	start := time.Now()
	res, err := s.runLLMConnectionTest(r.Context(), ai.ClientConfig{
		BaseURL:     baseURL,
		APIKey:      apiKey,
		ModelID:     modelID,
		Temperature: req.Temperature,
	})
	if err != nil {
		writeAPIJSON(w, http.StatusOK, ai.ConnectionTestResult{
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

func sanitizeLLMTestError(err error) string {
	var apiErr *ai.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden {
			return "authentication failed with upstream LLM provider"
		}
		if apiErr.Message != "" {
			return apiErr.Message
		}
		return http.StatusText(apiErr.StatusCode)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "connection to upstream LLM provider timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "connection test canceled"
	}
	return "failed to connect to upstream LLM provider"
}
