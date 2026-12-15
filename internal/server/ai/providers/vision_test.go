package providers

import (
	"encoding/json"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestDetectSupportsVision_AllProvidersAndRules(t *testing.T) {
	tests := []struct {
		name         string
		providerType string
		modelID      string
		want         bool
	}{
		// OpenAI / OpenAI Responses / OpenAI-compatible
		{"openai gpt-4o", "openai", "gpt-4o", true},
		{"openai gpt-4o-mini", "openai", "gpt-4o-mini", true},
		{"openai gpt-4.1", "openai_responses", "gpt-4.1-mini", true},
		{"openai gpt-4.5", "openai", "gpt-4.5-preview", true},
		{"openai gpt-5.4", "openai", "gpt-5.4", true},
		{"openai o1", "openai", "o1", true},
		{"openai o1 dated", "openai", "o1-2024-12-17", true},
		{"openai o3", "openai", "o3-mini", true},
		{"openai o4-mini", "openai", "o4-mini", true},
		{"openai chatgpt-4o", "openai", "chatgpt-4o-latest", true},
		{"openai gpt-4-turbo", "openai", "gpt-4-turbo", true},
		{"openai gpt-4-vision", "openai", "gpt-4-vision-preview", true},
		{"openai_compatible claude-sonnet-4", "openai_compatible", "anthropic/claude-sonnet-4-6", true},
		{"openai_compatible gemini-2.5", "openai_compatible", "google/gemini-2.5-pro", true},
		{"openai_compatible qwen2.5-vl", "openai_compatible", "qwen/qwen2.5-vl-72b-instruct", true},
		{"openai_compatible qwen3-vl", "openai_compatible", "qwen3-vl-32b", true},
		{"openai_compatible glm-4.5v", "openai_compatible", "glm-4.5v", true},
		{"openai_compatible kimi-vl", "openai_compatible", "kimi-vl-a3b-thinking", true},
		{"openai_compatible internvl", "openai_compatible", "internvl2.5-78b", true},
		{"openai_compatible llama-3.2 vision", "openai_compatible", "meta-llama/llama-3.2-11b-vision-instruct", true},
		{"openai_compatible llama-4", "openai_compatible", "llama-4-scout", true},
		{"openai_compatible pixtral", "openai_compatible", "pixtral-large-latest", true},
		{"openai_compatible gemma-3", "openai_compatible", "gemma-3-27b-it", true},
		{"openai_compatible minicpm-v", "openai_compatible", "minicpm-v-2.6", true},
		{"openai gpt-3.5 text only", "openai", "gpt-3.5-turbo", false},
		{"openai o1-mini text only", "openai", "o1-mini", false},
		{"openai o1-preview text only", "openai", "o1-preview", false},
		{"openai deepseek-chat via compat", "openai_compatible", "deepseek-chat", false},
		{"openai deepseek-reasoner via compat", "openai_compatible", "deepseek-reasoner", false},
		{"openai qwen3-coder via compat", "openai_compatible", "qwen3-coder", false},
		{"openai embedding rejected", "openai", "text-embedding-3-large", false},
		{"openai unknown custom model conservative false", "openai_compatible", "my-custom-internal-model-v1", false},

		// Codex / openai_codex
		{"codex gpt-5", "codex", "gpt-5", true},
		{"codex gpt-5-codex", "openai_codex", "gpt-5-codex", true},
		{"codex gpt-5.3-codex", "codex", "gpt-5.3-codex", true},
		{"codex gpt-5.4", "openai_codex", "gpt-5.4", true},
		{"codex gpt-6-sol", "codex", "gpt-6-sol", true},
		{"codex codex-mini", "openai_codex", "codex-mini-latest", true},
		{"codex legacy non-vision", "openai_codex", "code-davinci-002", false},
		{"codex o1-mini", "codex", "o1-mini", false},

		// Anthropic / claude
		{"anthropic claude-3-opus", "anthropic", "claude-3-opus-20240229", true},
		{"anthropic claude-3.5-sonnet", "claude", "claude-3.5-sonnet", true},
		{"anthropic claude-3-7-sonnet", "claude", "claude-3-7-sonnet-latest", true},
		{"anthropic claude-4", "anthropic", "claude-4-sonnet", true},
		{"anthropic claude-sonnet-4-6", "claude", "claude-sonnet-4-6", true},
		{"anthropic claude-opus-4-6", "claude", "claude-opus-4-6", true},
		{"anthropic claude-haiku-4-5", "anthropic", "claude-haiku-4-5", true},
		{"anthropic claude-2.1 text only", "anthropic", "claude-2.1", false},
		{"anthropic claude-instant text only", "claude", "claude-instant-1.2", false},

		// Gemini
		{"gemini 1.5 pro", "gemini", "gemini-1.5-pro", true},
		{"gemini 2.5 pro", "gemini", "gemini-2.5-pro", true},
		{"gemini 2.5 flash with prefix", "gemini", "models/gemini-2.5-flash", true},
		{"gemini 3 flash preview", "gemini", "gemini-3-flash-preview", true},
		{"gemini 3.0 pro", "gemini", "gemini-3.0-pro", true},
		{"gemini pro vision", "gemini", "gemini-pro-vision", true},
		{"gemini text-embedding", "gemini", "text-embedding-004", false},
		{"gemini embedding", "gemini", "gemini-embedding-001", false},

		// DeepSeek
		{"deepseek chat", "deepseek", "deepseek-chat", false},
		{"deepseek reasoner", "deepseek", "deepseek-reasoner", false},

		// OpenCode Go
		{"opencode_go kimi-k2.5", "opencode_go", "kimi-k2.5", true},
		{"opencode_go claude-sonnet-4-6", "opencode_go", "claude-sonnet-4-6", true},
		{"opencode_go gpt-5.4", "opencode_go", "gpt-5.4", true},
		{"opencode_go gemini-2.5-pro", "opencode_go", "gemini-2.5-pro", true},
		{"opencode_go glm-5 conservative false", "opencode_go", "glm-5", false},
		{"opencode_go minimax-m2.5 false", "opencode_go", "minimax-m2.5", false},
		{"opencode_go minimax-m2.7 false", "opencode_go", "minimax-m2.7", false},
		{"opencode_go mimo-v2-pro false", "opencode_go", "mimo-v2-pro", false},
		{"opencode_go deepseek-v4.1-flash false", "opencode_go", "deepseek-v4.1-flash", false},
		{"opencode_go qwen3.5-plus false", "opencode_go", "qwen3.5-plus", false},

		// Ollama / ollama_pro
		{"ollama qwen2.5vl:7b", "ollama", "qwen2.5vl:7b", true},
		{"ollama qwen3-vl:8b", "ollama_pro", "qwen3-vl:8b", true},
		{"ollama llava:13b", "ollama", "llava:13b", true},
		{"ollama bakllava", "ollama", "bakllava:latest", true},
		{"ollama moondream", "ollama", "moondream:1.8b", true},
		{"ollama minicpm-v", "ollama", "minicpm-v:8b", true},
		{"ollama llama3.2-vision", "ollama", "llama3.2-vision:11b", true},
		{"ollama llama4", "ollama_pro", "llama4:scout", true},
		{"ollama gemma3", "ollama", "gemma3:27b", true},
		{"ollama pixtral", "ollama", "pixtral:12b", true},
		{"ollama mistral-small3.1", "ollama", "mistral-small3.1:24b", true},
		{"ollama qwen2.5 text only", "ollama", "qwen2.5:14b", false},
		{"ollama qwen3-coder text only", "ollama_pro", "qwen3-coder", false},
		{"ollama deepseek-r1 text only", "ollama_pro", "deepseek-r1:32b", false},
		{"ollama llama3.1 text only", "ollama", "llama3.1:8b", false},
		{"ollama unknown local model", "ollama", "my-local-finetune:latest", false},

		// Edge cases
		{"empty model", "openai", "   ", false},
		{"unknown provider", "unknown_vendor", "gpt-4o", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectSupportsVision(tc.providerType, tc.modelID)
			if got != tc.want {
				t.Errorf("DetectSupportsVision(%q, %q) = %v, want %v", tc.providerType, tc.modelID, got, tc.want)
			}
		})
	}
}

func TestResolveSupportsVision_OverridePriorityAndLegacyExtraConfig(t *testing.T) {
	// 1. Manual override true beats text-only model detection.
	if !ResolveSupportsVision("deepseek", "deepseek-chat", &ProviderExtraConfig{SupportsVision: boolPtr(true)}) {
		t.Fatalf("expected manual override true to beat deepseek-chat auto-detection")
	}

	// 2. Manual override false beats vision model detection.
	if ResolveSupportsVision("openai", "gpt-4o", &ProviderExtraConfig{SupportsVision: boolPtr(false)}) {
		t.Fatalf("expected manual override false to beat gpt-4o auto-detection")
	}

	// 3. Nil extra or nil SupportsVision falls back to DetectSupportsVision.
	if !ResolveSupportsVision("claude", "claude-sonnet-4-6", nil) {
		t.Fatalf("expected nil extra to auto-detect claude-sonnet-4-6 as vision=true")
	}
	if ResolveSupportsVision("deepseek", "deepseek-reasoner", &ProviderExtraConfig{}) {
		t.Fatalf("expected nil SupportsVision override to auto-detect deepseek-reasoner as vision=false")
	}

	// 4. Legacy extra_config_json rows (without supports_vision field) decode with SupportsVision == nil.
	legacyRows := []string{
		"",
		"{}",
		`{"max_tokens":4096,"prompt_caching":true,"thinking_level":"medium"}`,
	}
	for _, raw := range legacyRows {
		cfg, err := ParseExtraConfig(raw)
		if err != nil {
			t.Fatalf("ParseExtraConfig(%q) unexpected error: %v", raw, err)
		}
		if cfg.SupportsVision != nil {
			t.Fatalf("ParseExtraConfig(%q) expected SupportsVision=nil, got %v", raw, *cfg.SupportsVision)
		}
	}

	// 5. Tri-state persistence round-trip (true, false, null/omitted).
	for _, tc := range []struct {
		raw      string
		wantNil  bool
		wantVal  bool
	}{
		{`{"supports_vision":true}`, false, true},
		{`{"supports_vision":false}`, false, false},
		{`{"supports_vision":null}`, true, false},
	} {
		cfg, err := ParseExtraConfig(tc.raw)
		if err != nil {
			t.Fatalf("ParseExtraConfig(%q) failed: %v", tc.raw, err)
		}
		if tc.wantNil {
			if cfg.SupportsVision != nil {
				t.Fatalf("ParseExtraConfig(%q) expected nil, got %v", tc.raw, *cfg.SupportsVision)
			}
			continue
		}
		if cfg.SupportsVision == nil || *cfg.SupportsVision != tc.wantVal {
			t.Fatalf("ParseExtraConfig(%q) got %v, want %v", tc.raw, cfg.SupportsVision, tc.wantVal)
		}
		reencoded, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal %+v: %v", cfg, err)
		}
		roundTrip, err := ParseExtraConfig(string(reencoded))
		if err != nil {
			t.Fatalf("re-parse %s: %v", string(reencoded), err)
		}
		if roundTrip.SupportsVision == nil || *roundTrip.SupportsVision != tc.wantVal {
			t.Fatalf("round-trip %s lost SupportsVision=%v", string(reencoded), tc.wantVal)
		}
	}
}

func TestPresetsRecommendedModels_HaveConsistentSupportsVision(t *testing.T) {
	presets := Registry()
	for _, preset := range presets {
		for _, rm := range preset.RecommendedModels {
			if rm.SupportsVision == nil {
				t.Errorf("preset %q model %q missing SupportsVision annotation", preset.ProviderType, rm.ID)
				continue
			}
			want := DetectSupportsVision(string(preset.ProviderType), rm.ID)
			if *rm.SupportsVision != want {
				t.Errorf("preset %q model %q SupportsVision=%v disagrees with DetectSupportsVision=%v",
					preset.ProviderType, rm.ID, *rm.SupportsVision, want)
			}
		}
	}

	// Verify defensive clone does not share RecommendedModel.SupportsVision pointers.
	p1, _ := GetPreset(store.ProviderTypeOpenAI)
	p2, _ := GetPreset(store.ProviderTypeOpenAI)
	*p1.RecommendedModels[0].SupportsVision = false
	if !*p2.RecommendedModels[0].SupportsVision {
		t.Fatalf("GetPreset aliased RecommendedModel.SupportsVision pointer across calls")
	}
}

func TestClientFactory_ExposesVisionCapability(t *testing.T) {
	factory, err := NewClientFactory(netguard.Config{Policy: netguard.PolicyBalanced}, nil, nil)
	if err != nil {
		t.Fatalf("NewClientFactory: %v", err)
	}
	defer factory.Close()

	// Vision-capable provider (auto-detected).
	gptProv := &store.LLMProvider{
		ID:           "llm_gpt4o",
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		AuthType:     store.AuthTypeNone,
		BaseURL:      "https://api.openai.com/v1",
		ModelID:      "gpt-4o",
	}
	if !SupportsVisionForProvider(gptProv) {
		t.Fatalf("expected SupportsVisionForProvider(gpt-4o) = true")
	}
	client, err := factory.BuildFromProvider(gptProv)
	if err != nil {
		t.Fatalf("BuildFromProvider(gpt-4o): %v", err)
	}
	vc, ok := client.(wire.VisionCapable)
	if !ok {
		t.Fatalf("expected client to implement wire.VisionCapable")
	}
	if !vc.SupportsVision() {
		t.Fatalf("expected gpt-4o client.SupportsVision() = true")
	}

	// Vision-capable provider overridden to false.
	gptProvDisabled := *gptProv
	gptProvDisabled.ExtraConfigJSON = `{"supports_vision":false}`
	if SupportsVisionForProvider(&gptProvDisabled) {
		t.Fatalf("expected SupportsVisionForProvider with override=false to be false")
	}
	clientDisabled, err := factory.BuildFromProvider(&gptProvDisabled)
	if err != nil {
		t.Fatalf("BuildFromProvider(gpt-4o disabled): %v", err)
	}
	if clientDisabled.(wire.VisionCapable).SupportsVision() {
		t.Fatalf("expected overridden client.SupportsVision() = false")
	}

	// Text-only provider overridden to true via draft.
	draftClient, err := factory.BuildFromDraft(DraftProviderConfig{
		ProviderType:    store.ProviderTypeDeepSeek,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeAPIKey,
		APIKey:          "sk-test",
		ModelID:         "deepseek-chat",
		ExtraConfigJSON: `{"supports_vision":true}`,
	})
	if err != nil {
		t.Fatalf("BuildFromDraft: %v", err)
	}
	if !draftClient.(wire.VisionCapable).SupportsVision() {
		t.Fatalf("expected overridden deepseek draft client.SupportsVision() = true")
	}

	// BuildDriverConfig sets explicit SupportsVision pointer.
	cfg := BuildDriverConfig(
		store.ProviderTypeDeepSeek,
		store.WireAPIOpenAIChat,
		store.AuthTypeAPIKey,
		"https://api.deepseek.com",
		"deepseek-chat",
		nil,
		ProviderExtraConfig{},
		nil,
	)
	if cfg.SupportsVision == nil || *cfg.SupportsVision {
		t.Fatalf("expected BuildDriverConfig for deepseek-chat to set SupportsVision=false, got %v", cfg.SupportsVision)
	}
}
