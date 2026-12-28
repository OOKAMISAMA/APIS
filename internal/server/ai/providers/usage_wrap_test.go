package providers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/oauth"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type providersCaptureSink struct {
	mu     sync.Mutex
	events []*store.LLMUsageEvent
}

func (s *providersCaptureSink) Enqueue(ev *store.LLMUsageEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *providersCaptureSink) snapshot() []*store.LLMUsageEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*store.LLMUsageEvent, len(s.events))
	copy(out, s.events)
	return out
}

func TestClientFactory_UsageWrappingPreservesCapabilities(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	enc, err := store.NewEncryptor(key)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	apiKeyEnc, err := enc.Encrypt("sk-test-key")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	mockOAuth := &mockCodexTokenProvider{
		current: oauth.TokenPair{AccessToken: "tok_v1", AccountID: "acct_1"},
	}
	sink := &providersCaptureSink{}

	unwrappedFactory, err := NewClientFactory(
		netguard.Config{Policy: netguard.PolicyBalanced},
		enc,
		mockOAuth,
		WithHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return http.DefaultClient, nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClientFactory(unwrapped): %v", err)
	}

	wrappedFactory, err := NewClientFactory(
		netguard.Config{Policy: netguard.PolicyBalanced},
		enc,
		mockOAuth,
		WithHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return http.DefaultClient, nil
		}),
		WithUsageRecorder(sink),
	)
	if err != nil {
		t.Fatalf("NewClientFactory(wrapped): %v", err)
	}

	testProviders := []*store.LLMProvider{
		{
			ID:                "prov_oai_official",
			Name:              "OpenAI Official",
			ProviderType:      store.ProviderTypeOpenAI,
			WireAPI:           store.WireAPIOpenAIChat,
			AuthType:          store.AuthTypeAPIKey,
			BaseURL:           "https://api.openai.com/v1",
			APIKeyEncrypted:   apiKeyEnc,
			APIKeyBoundOrigin: store.NormalizeBaseURLOrigin("https://api.openai.com/v1"),
			ModelID:           "gpt-4o",
			ExtraConfigJSON:   `{}`,
		},
		{
			ID:                "prov_claude",
			Name:              "Claude Direct",
			ProviderType:      store.ProviderTypeClaude,
			WireAPI:           store.WireAPIAnthropicMessages,
			AuthType:          store.AuthTypeAPIKey,
			BaseURL:           "https://api.anthropic.com",
			APIKeyEncrypted:   apiKeyEnc,
			APIKeyBoundOrigin: store.NormalizeBaseURLOrigin("https://api.anthropic.com"),
			ModelID:           "claude-sonnet-4-6",
			ExtraConfigJSON:   `{}`,
		},
		{
			ID:              "prov_ollama_text",
			Name:            "Ollama Local",
			ProviderType:    store.ProviderTypeOllamaPro,
			WireAPI:         store.WireAPIOllamaChat,
			AuthType:        store.AuthTypeNone,
			BaseURL:         "http://127.0.0.1:11434",
			ModelID:         "qwen3-coder",
			ExtraConfigJSON: `{"supports_vision":false}`,
		},
		{
			ID:              "prov_codex",
			Name:            "Codex OAuth",
			ProviderType:    store.ProviderTypeCodex,
			WireAPI:         store.WireAPIOpenAIResponses,
			AuthType:        store.AuthTypeOAuthCodex,
			BaseURL:         "https://chatgpt.com/backend-api",
			ModelID:         "gpt-5.4",
			ExtraConfigJSON: `{}`,
		},
	}

	for _, p := range testProviders {
		t.Run(p.ID, func(t *testing.T) {
			rawClient, err := unwrappedFactory.BuildFromProvider(p)
			if err != nil {
				t.Fatalf("unwrapped BuildFromProvider: %v", err)
			}
			wrappedClient, err := wrappedFactory.BuildFromProvider(p)
			if err != nil {
				t.Fatalf("wrapped BuildFromProvider: %v", err)
			}

			if _, ok := wrappedClient.(*usage.RecordingClient); !ok {
				t.Fatalf("expected *usage.RecordingClient, got %T", wrappedClient)
			}

			rawAC, ok1 := rawClient.(wire.AffinityCapable)
			wrapAC, ok2 := wrappedClient.(wire.AffinityCapable)
			if !ok1 || !ok2 {
				t.Fatalf("AffinityCapable missing: raw=%v wrapped=%v", ok1, ok2)
			}
			if rawAC.SupportsAffinityRouting() != wrapAC.SupportsAffinityRouting() {
				t.Fatalf("SupportsAffinityRouting drift: raw=%v wrapped=%v",
					rawAC.SupportsAffinityRouting(), wrapAC.SupportsAffinityRouting())
			}

			rawVC, ok3 := rawClient.(wire.VisionCapable)
			wrapVC, ok4 := wrappedClient.(wire.VisionCapable)
			if !ok3 || !ok4 {
				t.Fatalf("VisionCapable missing: raw=%v wrapped=%v", ok3, ok4)
			}
			if rawVC.SupportsVision() != wrapVC.SupportsVision() {
				t.Fatalf("SupportsVision drift: raw=%v wrapped=%v",
					rawVC.SupportsVision(), wrapVC.SupportsVision())
			}
		})
	}
}

func TestClientFactory_Codex401RetryRecordsSingleUsageEvent_AndDraftSkipsRecording(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":{"message":"expired token","type":"auth_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.created\n"+
			`data: {"type":"response.created","response":{"id":"resp_ok","model":"gpt-5.4","status":"in_progress"}}`+"\n\n"+
			"event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"retry ok"}`+"\n\n"+
			"event: response.completed\n"+
			`data: {"type":"response.completed","response":{"id":"resp_ok","model":"gpt-5.4","status":"completed","output":[],"usage":{"input_tokens":1000,"output_tokens":120,"total_tokens":1120,"input_tokens_details":{"cached_tokens":600},"output_tokens_details":{"reasoning_tokens":40}}}}`+"\n\n")
	}))
	defer srv.Close()

	mockOAuth := &mockCodexTokenProvider{
		current: oauth.TokenPair{
			AccessToken: "tok_expired_1",
			AccountID:   "acct_1",
		},
		refreshed: oauth.TokenPair{
			AccessToken: "tok_fresh_2",
			AccountID:   "acct_2",
		},
		pending: map[string]*oauth.PendingOAuthCredentials{
			"poauth_1": {AccessToken: "tok_draft_3", AccountID: "acct_draft"},
		},
	}

	sink := &providersCaptureSink{}
	factory, err := NewClientFactory(
		netguard.Config{Policy: netguard.PolicyAllowPrivate},
		nil,
		mockOAuth,
		WithHTTPClientBuilder(func(_ store.ProviderType) (*http.Client, error) {
			return srv.Client(), nil
		}),
		WithUsageRecorder(sink),
	)
	if err != nil {
		t.Fatalf("NewClientFactory: %v", err)
	}

	client, err := factory.BuildFromProvider(&store.LLMProvider{
		ID:           "prov_codex_retry",
		Name:         "Codex Main",
		ProviderType: store.ProviderTypeCodex,
		WireAPI:      store.WireAPIOpenAIResponses,
		AuthType:     store.AuthTypeOAuthCodex,
		BaseURL:      srv.URL + "/backend-api",
		ModelID:      "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("BuildFromProvider: %v", err)
	}

	ctx := usage.WithAttribution(context.Background(), usage.Attribution{
		Purpose:   store.UsagePurposeChat,
		SessionID: "sess_codex_retry",
		ActorType: store.UsageActorUser,
	})
	resp, err := client.StreamChat(ctx, wire.ChatRequest{
		SessionID: "sess_codex_retry",
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "check"}}},
		},
	}, nil)
	if err != nil || resp == nil {
		t.Fatalf("StreamChat codex 401 retry failed: resp=%+v err=%v", resp, err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 upstream attempts (401 + retry), got %d", attempts.Load())
	}

	evs := sink.snapshot()
	if len(evs) != 1 {
		t.Fatalf("Codex 401 retry MUST record exactly 1 usage event, got %d", len(evs))
	}
	ev := evs[0]
	if ev.ProviderID != "prov_codex_retry" || ev.ProviderName != "Codex Main" || ev.Purpose != store.UsagePurposeChat || ev.SessionID != "sess_codex_retry" {
		t.Fatalf("unexpected metadata/attribution: %+v", ev)
	}
	if ev.UsageStatus != store.UsageStatusExact || ev.Outcome != store.UsageOutcomeCompleted {
		t.Fatalf("unexpected status/outcome: %+v", ev)
	}
	if ev.UncachedInputTokens != 400 || ev.CacheReadTokens != 600 || ev.OutputTokens != 120 || ev.ReasoningTokens != 40 || ev.TotalTokens != 1120 {
		t.Fatalf("unexpected normalized codex tokens: %+v", ev)
	}

	// BuildFromDraft MUST NOT wrap with RecordingClient and MUST record zero events.
	draftClient, err := factory.BuildFromDraft(DraftProviderConfig{
		ProviderType:   store.ProviderTypeCodex,
		BaseURL:        srv.URL + "/backend-api",
		ModelID:        "gpt-5.4",
		PendingOAuthID: "poauth_1",
	})
	if err != nil {
		t.Fatalf("BuildFromDraft: %v", err)
	}
	if _, ok := draftClient.(*usage.RecordingClient); ok {
		t.Fatalf("BuildFromDraft must NOT return *usage.RecordingClient")
	}
	if _, err := draftClient.StreamChat(ctx, wire.ChatRequest{
		Messages: []wire.UnifiedMessage{
			{Role: wire.RoleUser, Blocks: []wire.ContentBlock{{Type: wire.BlockTypeText, Text: "draft"}}},
		},
	}, nil); err != nil {
		t.Fatalf("draft StreamChat: %v", err)
	}
	if got := len(sink.snapshot()); got != 1 {
		t.Fatalf("BuildFromDraft must NOT emit usage events: total events = %d, want 1", got)
	}
}
