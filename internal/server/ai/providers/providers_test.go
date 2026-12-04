package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestRegistry_All7PresetsCompleteness(t *testing.T) {
	presets := Registry()
	if len(presets) != 7 {
		t.Fatalf("Registry() returned %d presets, want 7", len(presets))
	}

	expectedTypes := []store.ProviderType{
		store.ProviderTypeOpenAI,
		store.ProviderTypeClaude,
		store.ProviderTypeGemini,
		store.ProviderTypeDeepSeek,
		store.ProviderTypeOpenCodeGo,
		store.ProviderTypeOllamaPro,
		store.ProviderTypeCodex,
	}

	seen := make(map[store.ProviderType]bool, len(expectedTypes))
	for _, p := range presets {
		seen[p.ProviderType] = true

		if strings.TrimSpace(p.DisplayName) == "" {
			t.Errorf("preset %q missing DisplayName", p.ProviderType)
		}
		if strings.TrimSpace(p.DefaultBaseURL) == "" {
			t.Errorf("preset %q missing DefaultBaseURL", p.ProviderType)
		}
		if !p.DefaultWireAPI.IsValid() || !p.ProviderType.SupportsWireAPI(p.DefaultWireAPI) {
			t.Errorf("preset %q invalid DefaultWireAPI %q", p.ProviderType, p.DefaultWireAPI)
		}
		if len(p.AllowedWireAPIs) == 0 {
			t.Errorf("preset %q empty AllowedWireAPIs", p.ProviderType)
		}
		for _, w := range p.AllowedWireAPIs {
			if !p.ProviderType.SupportsWireAPI(w) {
				t.Errorf("preset %q lists unsupported wire %q", p.ProviderType, w)
			}
		}
		if !p.DefaultAuthType.IsValid() || !p.ProviderType.SupportsAuthType(p.DefaultAuthType) {
			t.Errorf("preset %q invalid DefaultAuthType %q", p.ProviderType, p.DefaultAuthType)
		}
		if len(p.AllowedAuthTypes) == 0 {
			t.Errorf("preset %q empty AllowedAuthTypes", p.ProviderType)
		}
		for _, a := range p.AllowedAuthTypes {
			if !p.ProviderType.SupportsAuthType(a) {
				t.Errorf("preset %q lists unsupported auth %q", p.ProviderType, a)
			}
		}
		if strings.TrimSpace(p.DefaultModelID) == "" || len(p.RecommendedModels) == 0 {
			t.Errorf("preset %q missing default or recommended models", p.ProviderType)
		}
		if strings.TrimSpace(p.ConfigHint) == "" {
			t.Errorf("preset %q missing ConfigHint", p.ProviderType)
		}
	}

	for _, pt := range expectedTypes {
		if !seen[pt] {
			t.Errorf("Registry() missing required provider_type %q", pt)
		}
		if _, ok := GetPreset(pt); !ok {
			t.Errorf("GetPreset(%q) returned false", pt)
		}
	}

	// Verify Catalog serializes cleanly for GET /presets (including OpenCode Go rules).
	catalog := Catalog()
	raw, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("marshal Catalog: %v", err)
	}
	if !strings.Contains(string(raw), `"opencode_go_rules"`) || !strings.Contains(string(raw), `"claude-"`) {
		t.Fatalf("Catalog JSON missing opencode_go_rules: %s", string(raw))
	}
}

func TestValidateProviderSpec_AndReservedHeaders(t *testing.T) {
	// Valid specs.
	validCases := []struct {
		pt    store.ProviderType
		w     store.WireAPI
		a     store.AuthType
		extra string
	}{
		{store.ProviderTypeOpenAI, store.WireAPIOpenAIChat, store.AuthTypeAPIKey, `{"max_tokens":4096,"custom_headers":{"X-Trace-ID":"abc"}}`},
		{store.ProviderTypeOpenAI, store.WireAPIOpenAIResponses, store.AuthTypeNone, `{}`},
		{store.ProviderTypeClaude, store.WireAPIAnthropicMessages, store.AuthTypeAPIKey, `{"max_tokens":8192,"prompt_caching":true,"thinking_level":"medium"}`},
		{store.ProviderTypeGemini, store.WireAPIGeminiGenerate, store.AuthTypeAPIKey, `{"thinking_level":"high"}`},
		{store.ProviderTypeDeepSeek, store.WireAPIOpenAIChat, store.AuthTypeAPIKey, `{"thinking_level":"low"}`},
		{store.ProviderTypeOpenCodeGo, store.WireAPIAnthropicMessages, store.AuthTypeAPIKey, `{}`},
		{store.ProviderTypeOllamaPro, store.WireAPIOllamaChat, store.AuthTypeNone, `{"num_ctx":32768}`},
		{store.ProviderTypeCodex, store.WireAPIOpenAIResponses, store.AuthTypeOAuthCodex, `{"reasoning_summary":"auto"}`},
	}
	for _, tc := range validCases {
		if err := ValidateProviderSpec(tc.pt, tc.w, tc.a, tc.extra); err != nil {
			t.Errorf("ValidateProviderSpec(%q,%q,%q) unexpected error: %v", tc.pt, tc.w, tc.a, err)
		}
	}

	// Invalid provider/wire/auth combinations.
	if err := ValidateProviderSpec("unknown", store.WireAPIOpenAIChat, store.AuthTypeAPIKey, "{}"); !errors.Is(err, ErrInvalidProviderSpec) {
		t.Errorf("unknown provider err = %v, want ErrInvalidProviderSpec", err)
	}
	if err := ValidateProviderSpec(store.ProviderTypeClaude, store.WireAPIOpenAIChat, store.AuthTypeAPIKey, "{}"); !errors.Is(err, ErrInvalidProviderSpec) {
		t.Errorf("claude+openai_chat err = %v, want ErrInvalidProviderSpec", err)
	}
	if err := ValidateProviderSpec(store.ProviderTypeCodex, store.WireAPIOpenAIResponses, store.AuthTypeAPIKey, "{}"); !errors.Is(err, ErrInvalidProviderSpec) {
		t.Errorf("codex+api_key err = %v, want ErrInvalidProviderSpec", err)
	}
	if err := ValidateProviderSpec(store.ProviderTypeOpenAI, store.WireAPIOpenAIChat, store.AuthTypeAPIKey, `not-json`); !errors.Is(err, ErrInvalidProviderSpec) {
		t.Errorf("invalid extra json err = %v, want ErrInvalidProviderSpec", err)
	}
	if err := ValidateProviderSpec(store.ProviderTypeCodex, store.WireAPIOpenAIResponses, store.AuthTypeOAuthCodex, `{"reasoning_summary":"bogus"}`); !errors.Is(err, ErrInvalidProviderSpec) {
		t.Errorf("invalid reasoning_summary err = %v, want ErrInvalidProviderSpec", err)
	}

	// Reserved security headers must all be rejected regardless of casing.
	reserved := []string{
		"Host",
		"host",
		"Content-Length",
		"Transfer-Encoding",
		"Authorization",
		"authorization",
		"X-Api-Key",
		"x-api-key",
		"X-Goog-Api-Key",
		"Chatgpt-Account-Id",
		"Cookie",
		"COOKIE",
	}
	for _, hdr := range reserved {
		extra := fmt.Sprintf(`{"custom_headers":{%q:"injected"}}`, hdr)
		err := ValidateProviderSpec(store.ProviderTypeOpenAI, store.WireAPIOpenAIChat, store.AuthTypeAPIKey, extra)
		if !errors.Is(err, ErrReservedHeader) {
			t.Errorf("reserved header %q: err = %v, want ErrReservedHeader", hdr, err)
		}
	}
}

func TestResolveOpenCodeGoDefaults_FullMatrix(t *testing.T) {
	cases := []struct {
		model    string
		wantWire store.WireAPI
		wantBase string
	}{
		{"claude-sonnet-4-6", store.WireAPIAnthropicMessages, OpenCodeGoBaseURLAnthropic},
		{"CLAUDE-OPUS-4-6", store.WireAPIAnthropicMessages, OpenCodeGoBaseURLAnthropic},
		{"gpt-5.4", store.WireAPIOpenAIResponses, OpenCodeGoBaseURLOpenAI},
		{"gpt-5.3-codex", store.WireAPIOpenAIResponses, OpenCodeGoBaseURLOpenAI},
		{"gpt-6-sol", store.WireAPIOpenAIResponses, OpenCodeGoBaseURLOpenAI},
		{"o3-mini", store.WireAPIOpenAIResponses, OpenCodeGoBaseURLOpenAI},
		{"O4-mini", store.WireAPIOpenAIResponses, OpenCodeGoBaseURLOpenAI},
		{"gemini-2.5-pro", store.WireAPIGeminiGenerate, OpenCodeGoBaseURLGemini},
		{"Gemini-3-Flash-Preview", store.WireAPIGeminiGenerate, OpenCodeGoBaseURLGemini},
		{"deepseek-v4.1-flash", store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault},
		{"qwen3.5-plus", store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault},
		{"qwen3.6-plus", store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault},
		{"glm-4.5", store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault},
		{"kimi-k2", store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault},
		{"", store.WireAPIOpenAIChat, OpenCodeGoBaseURLDefault},
	}

	for _, tc := range cases {
		gotWire, gotBase := ResolveOpenCodeGoDefaults(tc.model)
		if gotWire != tc.wantWire || gotBase != tc.wantBase {
			t.Errorf("ResolveOpenCodeGoDefaults(%q) = (%q, %q), want (%q, %q)",
				tc.model, gotWire, gotBase, tc.wantWire, tc.wantBase)
		}
	}
}

func TestBuildDriverConfig_CompatFlagsAll7Modes(t *testing.T) {
	// 1. OpenAI official vs third-party.
	oaiOfficialChat := BuildDriverConfig(store.ProviderTypeOpenAI, store.WireAPIOpenAIChat, store.AuthTypeAPIKey,
		"https://api.openai.com/v1", "gpt-5.4", nil, ProviderExtraConfig{}, nil)
	if oaiOfficialChat.Compat.MaxTokensField != wire.MaxTokensFieldCompletion {
		t.Errorf("openai official chat MaxTokensField = %q, want max_completion_tokens", oaiOfficialChat.Compat.MaxTokensField)
	}
	if oaiOfficialChat.Compat.SupportsStore == nil || !*oaiOfficialChat.Compat.SupportsStore {
		t.Errorf("openai official chat expected SupportsStore=true")
	}

	oaiOfficialResp := BuildDriverConfig(store.ProviderTypeOpenAI, store.WireAPIOpenAIResponses, store.AuthTypeAPIKey,
		"https://api.openai.com/v1", "gpt-5.4", nil, ProviderExtraConfig{}, nil)
	if oaiOfficialResp.Compat.SupportsStore == nil || *oaiOfficialResp.Compat.SupportsStore {
		t.Errorf("openai official responses expected SupportsStore=false (emits store:false)")
	}

	oaiThirdParty := BuildDriverConfig(store.ProviderTypeOpenAI, store.WireAPIOpenAIChat, store.AuthTypeAPIKey,
		"https://gateway.example.com/v1", "gpt-4o", nil, ProviderExtraConfig{}, nil)
	if oaiThirdParty.Compat.MaxTokensField != wire.MaxTokensFieldLegacy {
		t.Errorf("openai third-party MaxTokensField = %q, want max_tokens", oaiThirdParty.Compat.MaxTokensField)
	}

	// 2. Claude defaults.
	claudeCfg := BuildDriverConfig(store.ProviderTypeClaude, store.WireAPIAnthropicMessages, store.AuthTypeAPIKey,
		"https://api.anthropic.com", "claude-sonnet-4-6", nil, ProviderExtraConfig{}, nil)
	if claudeCfg.MaxTokens != DefaultClaudeMaxTokens {
		t.Errorf("claude MaxTokens = %d, want %d", claudeCfg.MaxTokens, DefaultClaudeMaxTokens)
	}
	if claudeCfg.PromptCaching == nil || !*claudeCfg.PromptCaching {
		t.Errorf("claude PromptCaching should default to true")
	}
	if claudeCfg.Compat.MaxCacheControlBreakpoints != 3 {
		t.Errorf("claude MaxCacheControlBreakpoints = %d, want 3", claudeCfg.Compat.MaxCacheControlBreakpoints)
	}

	// 3. DeepSeek.
	dsCfg := BuildDriverConfig(store.ProviderTypeDeepSeek, store.WireAPIOpenAIChat, store.AuthTypeAPIKey,
		"https://api.deepseek.com", "deepseek-reasoner", nil, ProviderExtraConfig{}, nil)
	if dsCfg.Compat.MaxTokensField != wire.MaxTokensFieldLegacy ||
		dsCfg.Compat.ThinkingFormat != wire.ThinkingFormatDeepSeek ||
		!dsCfg.Compat.RequiresReasoningContentOnCurrentTurn ||
		!dsCfg.Compat.StripReasoningOnHistoricalTurns ||
		dsCfg.Compat.SupportsStore == nil || *dsCfg.Compat.SupportsStore {
		t.Errorf("unexpected deepseek CompatFlags: %+v", dsCfg.Compat)
	}

	// 4. OpenCode Go (Qwen 3.5/3.6 + reasoning normalization + session header).
	ocQwen := BuildDriverConfig(store.ProviderTypeOpenCodeGo, store.WireAPIOpenAIChat, store.AuthTypeAPIKey,
		OpenCodeGoBaseURLDefault, "qwen3.5-plus", nil, ProviderExtraConfig{}, nil)
	if !ocQwen.Compat.InjectOpenCodeSessionHeader ||
		!ocQwen.Compat.DisablePromptCacheRetention ||
		ocQwen.Compat.ThinkingFormat != wire.ThinkingFormatQwen ||
		ocQwen.Compat.NormalizeReasoningField != "reasoning_content" {
		t.Errorf("unexpected opencode_go qwen CompatFlags: %+v", ocQwen.Compat)
	}

	// 5. Ollama Pro default num_ctx=32768.
	ollamaCfg := BuildDriverConfig(store.ProviderTypeOllamaPro, store.WireAPIOllamaChat, store.AuthTypeNone,
		"http://127.0.0.1:11434", "qwen3-coder", nil, ProviderExtraConfig{}, nil)
	if ollamaCfg.NumCtx != DefaultOllamaNumCtx {
		t.Errorf("ollama default NumCtx = %d, want %d", ollamaCfg.NumCtx, DefaultOllamaNumCtx)
	}
	ollamaCustom := BuildDriverConfig(store.ProviderTypeOllamaPro, store.WireAPIOllamaChat, store.AuthTypeNone,
		"http://127.0.0.1:11434", "qwen3-coder", nil, ProviderExtraConfig{NumCtx: 65536}, nil)
	if ollamaCustom.NumCtx != 65536 {
		t.Errorf("ollama explicit NumCtx = %d, want 65536", ollamaCustom.NumCtx)
	}

	// 6. Codex.
	codexCfg := BuildDriverConfig(store.ProviderTypeCodex, store.WireAPIOpenAIResponses, store.AuthTypeOAuthCodex,
		"https://chatgpt.com/backend-api", "gpt-5.4", nil, ProviderExtraConfig{}, nil)
	if !codexCfg.Compat.CodexMode || codexCfg.ReasoningSummary != "auto" {
		t.Errorf("unexpected codex config: compat=%+v summary=%q", codexCfg.Compat, codexCfg.ReasoningSummary)
	}
}

type mockCodexTokenProvider struct {
	mu           sync.Mutex
	current      oauth.TokenPair
	refreshed    oauth.TokenPair
	pending      map[string]*oauth.PendingOAuthCredentials
	getCalls     int
	forceCalls   int
	lastFailed   string
	peekCalls    int
	forceErr     error
}

func (m *mockCodexTokenProvider) GetValidToken(_ context.Context, _ string) (oauth.TokenPair, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls++
	return m.current, nil
}

func (m *mockCodexTokenProvider) ForceRefresh(_ context.Context, _ string, failedAccessToken string) (oauth.TokenPair, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forceCalls++
	m.lastFailed = failedAccessToken
	if m.forceErr != nil {
		return oauth.TokenPair{}, m.forceErr
	}
	m.current = m.refreshed
	return m.refreshed, nil
}

func (m *mockCodexTokenProvider) PeekPendingOAuth(id string) (*oauth.PendingOAuthCredentials, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.peekCalls++
	creds, ok := m.pending[id]
	if !ok {
		return nil, oauth.ErrPendingNotFound
	}
	return creds, nil
}

func TestCodexClientFactory_AutoForceRefreshOn401AndStreamSuccess(t *testing.T) {
	var attempts atomic.Int32
	var seenAuths []string
	var seenAccounts []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		mu.Lock()
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		seenAccounts = append(seenAccounts, r.Header.Get("chatgpt-account-id"))
		mu.Unlock()

		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","code":"invalid_token","message":"token expired"}}`))
			return
		}

		if r.Header.Get("Authorization") != "Bearer tok_fresh_v2" || r.Header.Get("chatgpt-account-id") != "acct_fresh_v2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		events := []string{
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"Hello from Codex retry!"}` + "\n\n",
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"resp_retry_1","model":"gpt-5.4","status":"completed","usage":{"input_tokens":12,"output_tokens":5,"total_tokens":17}}}` + "\n\n",
		}
		for _, ev := range events {
			_, _ = w.Write([]byte(ev))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	mockOAuth := &mockCodexTokenProvider{
		current: oauth.TokenPair{
			AccessToken: "tok_expired_v1",
			AccountID:   "acct_old_v1",
			ExpiresAt:   time.Now().Add(10 * time.Minute),
		},
		refreshed: oauth.TokenPair{
			AccessToken: "tok_fresh_v2",
			AccountID:   "acct_fresh_v2",
			ExpiresAt:   time.Now().Add(60 * time.Minute),
		},
		pending: map[string]*oauth.PendingOAuthCredentials{
			"poauth_draft_1": {
				PendingID:   "poauth_draft_1",
				AccessToken: "tok_fresh_v2",
				AccountID:   "acct_fresh_v2",
				ExpiresAt:   time.Now().Add(60 * time.Minute),
			},
		},
	}

	enc, err := store.NewEncryptor(bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}

	factory, err := NewClientFactory(
		netguard.Config{Policy: netguard.PolicyAllowPrivate},
		enc,
		mockOAuth,
		WithHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return srv.Client(), nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClientFactory: %v", err)
	}

	client, err := factory.BuildFromProvider(&store.LLMProvider{
		ID:           "llm_codex_retry",
		Name:         "Codex Test",
		ProviderType: store.ProviderTypeCodex,
		WireAPI:      store.WireAPIOpenAIResponses,
		AuthType:     store.AuthTypeOAuthCodex,
		BaseURL:      srv.URL + "/backend-api",
		ModelID:      "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("BuildFromProvider: %v", err)
	}

	var streamed strings.Builder
	var sawErrorEvent bool
	resp, err := client.StreamChat(context.Background(), wire.ChatRequest{
		SessionID: "sess_codex_1",
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "ping"}}},
		},
	}, func(ev wire.StreamEvent) {
		if ev.Type == wire.StreamEventTextDelta {
			streamed.WriteString(ev.TextDelta)
		}
		if ev.Type == wire.StreamEventError {
			sawErrorEvent = true
		}
	})
	if err != nil {
		t.Fatalf("Codex StreamChat with 401 retry failed: %v", err)
	}
	if sawErrorEvent {
		t.Errorf("caller should not receive premature StreamEventError when 401 retry succeeds")
	}

	if streamed.String() != "Hello from Codex retry!" {
		t.Errorf("streamed text = %q, want %q", streamed.String(), "Hello from Codex retry!")
	}
	if resp == nil || resp.ID != "resp_retry_1" {
		t.Errorf("unexpected ChatResponse: %+v", resp)
	}
	if attempts.Load() != 2 {
		t.Fatalf("upstream attempts = %d, want 2", attempts.Load())
	}

	mockOAuth.mu.Lock()
	forceCalls := mockOAuth.forceCalls
	lastFailed := mockOAuth.lastFailed
	mockOAuth.mu.Unlock()
	if forceCalls != 1 || lastFailed != "tok_expired_v1" {
		t.Fatalf("ForceRefresh calls=%d lastFailed=%q, want 1 & tok_expired_v1", forceCalls, lastFailed)
	}

	mu.Lock()
	gotAuths := append([]string(nil), seenAuths...)
	gotAccounts := append([]string(nil), seenAccounts...)
	mu.Unlock()
	if len(gotAuths) != 2 || gotAuths[0] != "Bearer tok_expired_v1" || gotAuths[1] != "Bearer tok_fresh_v2" {
		t.Errorf("unexpected auth headers across attempts: %v", gotAuths)
	}
	if len(gotAccounts) != 2 || gotAccounts[0] != "acct_old_v1" || gotAccounts[1] != "acct_fresh_v2" {
		t.Errorf("unexpected account headers across attempts: %v", gotAccounts)
	}

	// Verify BuildFromDraft with pending_oauth_id uses PeekPendingOAuth (non-destructive).
	draftClient, err := factory.BuildFromDraft(DraftProviderConfig{
		ProviderType:   store.ProviderTypeCodex,
		BaseURL:        srv.URL + "/backend-api",
		ModelID:        "gpt-5.4",
		PendingOAuthID: "poauth_draft_1",
	})
	if err != nil {
		t.Fatalf("BuildFromDraft codex pending failed: %v", err)
	}
	if _, err := draftClient.StreamChat(context.Background(), wire.ChatRequest{
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "hi"}}},
		},
	}, nil); err != nil {
		t.Fatalf("draft Codex StreamChat failed: %v", err)
	}
	mockOAuth.mu.Lock()
	peekCalls := mockOAuth.peekCalls
	mockOAuth.mu.Unlock()
	if peekCalls != 1 {
		t.Errorf("expected PeekPendingOAuth called once, got %d", peekCalls)
	}
}

func TestModelFetcher_OllamaOpenAIFallbackAndPreset(t *testing.T) {
	// 1. Ollama /api/tags success (verifies /v1 and /api/chat stripping).
	var ollamaPath string
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ollamaPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"name": "qwen3-coder:latest"},
				{"name": "deepseek-r1:32b"},
				{"name": "qwen3-coder:latest"}, // duplicate should be deduplicated
			},
		})
	}))
	defer ollamaSrv.Close()

	fetcher, err := NewModelFetcher(
		netguard.Config{Policy: netguard.PolicyBalanced},
		WithModelFetcherHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return ollamaSrv.Client(), nil
		}),
	)
	if err != nil {
		t.Fatalf("NewModelFetcher: %v", err)
	}

	ollamaRes, err := fetcher.FetchModels(context.Background(), FetchModelsRequest{
		ProviderType: store.ProviderTypeOllamaPro,
		WireAPI:      store.WireAPIOllamaChat,
		BaseURL:      ollamaSrv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("FetchModels ollama failed: %v", err)
	}
	if ollamaPath != "/api/tags" {
		t.Errorf("ollama request path = %q, want /api/tags", ollamaPath)
	}
	if ollamaRes.Source != ModelSourceRemote || len(ollamaRes.Models) != 2 || ollamaRes.Models[0].ID != "qwen3-coder:latest" {
		t.Fatalf("unexpected ollama FetchModelsResult: %+v", ollamaRes)
	}

	// Verify /api/chat suffix stripping too.
	if _, err := fetcher.FetchModels(context.Background(), FetchModelsRequest{
		ProviderType: store.ProviderTypeOllamaPro,
		WireAPI:      store.WireAPIOllamaChat,
		BaseURL:      ollamaSrv.URL + "/api/chat",
	}); err != nil {
		t.Fatalf("FetchModels ollama /api/chat failed: %v", err)
	}
	if ollamaPath != "/api/tags" {
		t.Errorf("ollama /api/chat stripped path = %q, want /api/tags", ollamaPath)
	}

	// 2. OpenAI /models success.
	var oaiAuth, oaiPath string
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaiPath = r.URL.Path
		oaiAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "gpt-5.4"},
				{"id": "gpt-4o"},
			},
		})
	}))
	defer oaiSrv.Close()

	oaiFetcher, err := NewModelFetcher(
		netguard.Config{Policy: netguard.PolicyBalanced},
		WithModelFetcherHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return oaiSrv.Client(), nil
		}),
	)
	if err != nil {
		t.Fatalf("NewModelFetcher openai: %v", err)
	}

	oaiRes, err := oaiFetcher.FetchModels(context.Background(), FetchModelsRequest{
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		BaseURL:      oaiSrv.URL + "/v1/chat/completions",
		APIKey:       "sk-test-fake-00001111",
	})
	if err != nil {
		t.Fatalf("FetchModels openai failed: %v", err)
	}
	if oaiPath != "/v1/models" {
		t.Errorf("openai path = %q, want /v1/models", oaiPath)
	}
	if oaiAuth != "Bearer sk-test-fake-00001111" {
		t.Errorf("openai auth header = %q", oaiAuth)
	}
	if oaiRes.Source != ModelSourceRemote || len(oaiRes.Models) != 2 {
		t.Fatalf("unexpected openai FetchModelsResult: %+v", oaiRes)
	}

	// 3. Remote 404 gracefully falls back to preset_fallback with redacted warning.
	notFoundSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found sk-test-fake-secret-9999"}`))
	}))
	defer notFoundSrv.Close()

	fbFetcher, err := NewModelFetcher(
		netguard.Config{Policy: netguard.PolicyBalanced},
		WithModelFetcherHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return notFoundSrv.Client(), nil
		}),
	)
	if err != nil {
		t.Fatalf("NewModelFetcher fallback: %v", err)
	}
	fbRes, err := fbFetcher.FetchModels(context.Background(), FetchModelsRequest{
		ProviderType: store.ProviderTypeDeepSeek,
		BaseURL:      notFoundSrv.URL,
		APIKey:       "sk-test-fake-secret-9999",
	})
	if err != nil {
		t.Fatalf("FetchModels 404 fallback should not error: %v", err)
	}
	if fbRes.Source != ModelSourcePresetFallback {
		t.Errorf("404 source = %q, want preset_fallback", fbRes.Source)
	}
	if len(fbRes.Models) == 0 || fbRes.Warning == "" {
		t.Errorf("expected preset models and warning on fallback: %+v", fbRes)
	}
	if strings.Contains(fbRes.Warning, "sk-test-fake-secret-9999") {
		t.Errorf("warning leaked API key: %q", fbRes.Warning)
	}

	// 4. Claude / Gemini / Codex directly return preset without making any HTTP call.
	var unexpectedCalls atomic.Int32
	presetFetcher, err := NewModelFetcher(
		netguard.Config{Policy: netguard.PolicyBalanced},
		WithModelFetcherHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			unexpectedCalls.Add(1)
			return nil, errors.New("should not build http client for preset-only provider")
		}),
	)
	if err != nil {
		t.Fatalf("NewModelFetcher preset: %v", err)
	}
	for _, pt := range []store.ProviderType{store.ProviderTypeClaude, store.ProviderTypeGemini, store.ProviderTypeCodex} {
		res, err := presetFetcher.FetchModels(context.Background(), FetchModelsRequest{ProviderType: pt})
		if err != nil {
			t.Fatalf("FetchModels(%q) failed: %v", pt, err)
		}
		if res.Source != ModelSourcePreset || len(res.Models) == 0 {
			t.Errorf("FetchModels(%q) = %+v, want source=preset with models", pt, res)
		}
	}
	if unexpectedCalls.Load() != 0 {
		t.Errorf("expected 0 HTTP client builds for preset-only providers, got %d", unexpectedCalls.Load())
	}

	// 5. Real netguard SafeHTTPClient blocks IMDS SSRF instead of silently falling back.
	realFetcher, err := NewModelFetcher(netguard.Config{Policy: netguard.PolicyBalanced})
	if err != nil {
		t.Fatalf("NewModelFetcher real: %v", err)
	}
	_, ssrfErr := realFetcher.FetchModels(context.Background(), FetchModelsRequest{
		ProviderType: store.ProviderTypeOpenAI,
		BaseURL:      "http://169.254.169.254/latest",
	})
	if !errors.Is(ssrfErr, netguard.ErrBlockedIP) {
		t.Fatalf("IMDS SSRF error = %v, want netguard.ErrBlockedIP", ssrfErr)
	}
}
