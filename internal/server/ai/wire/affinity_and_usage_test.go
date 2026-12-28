package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestDeriveAffinityKeyPreservesEpochSuffix(t *testing.T) {
	// Normal length session ID stays verbatim + "-e<epoch>".
	k0 := DeriveAffinityKey("sess_9f8a7b6c5d4e3f2a1b0c9d8e", 0, 64)
	if k0 != "sess_9f8a7b6c5d4e3f2a1b0c9d8e-e0" {
		t.Fatalf("k0 = %q, want sess_9f8a7b6c5d4e3f2a1b0c9d8e-e0", k0)
	}
	k1 := DeriveAffinityKey("sess_9f8a7b6c5d4e3f2a1b0c9d8e", 1, 64)
	if k1 != "sess_9f8a7b6c5d4e3f2a1b0c9d8e-e1" {
		t.Fatalf("k1 = %q, want sess_9f8a7b6c5d4e3f2a1b0c9d8e-e1", k1)
	}

	// Oversized session ID (> 64 runes) must truncate left-side with hash while preserving "-e<epoch>".
	longID := "sess_" + strings.Repeat("abcdefghij", 10) // 105 runes
	seen := make(map[string]struct{})
	for _, epoch := range []int{0, 1, 2, 15, 999} {
		derived := DeriveAffinityKey(longID, epoch, 64)
		wantSuffix := fmt.Sprintf("-e%d", epoch)
		if !strings.HasSuffix(derived, wantSuffix) {
			t.Fatalf("epoch %d: derived %q missing suffix %q", epoch, derived, wantSuffix)
		}
		if r := utf8.RuneCountInString(derived); r > 64 {
			t.Fatalf("epoch %d: derived rune count = %d > 64", epoch, r)
		}
		if _, dup := seen[derived]; dup {
			t.Fatalf("epoch %d: collision on %q", epoch, derived)
		}
		seen[derived] = struct{}{}

		// ClampAffinityKey on an already-overlong derived key must also preserve "-e<epoch>".
		rawOverlong := longID + wantSuffix
		clamped := ClampAffinityKey(rawOverlong, 64)
		if !strings.HasSuffix(clamped, wantSuffix) {
			t.Fatalf("ClampAffinityKey(%q) = %q missing suffix %q", rawOverlong, clamped, wantSuffix)
		}
		if utf8.RuneCountInString(clamped) > 64 {
			t.Fatalf("ClampAffinityKey rune count > 64: %q", clamped)
		}
		if clamped != derived {
			t.Fatalf("ClampAffinityKey = %q, want identical to DeriveAffinityKey = %q", clamped, derived)
		}
	}

	// Multi-byte UTF-8 session ID must be clamped by rune count without corrupting UTF-8.
	utf8ID := "会话_" + strings.Repeat("运维排障节点", 15)
	derivedUTF8 := DeriveAffinityKey(utf8ID, 7, 32)
	if !utf8.ValidString(derivedUTF8) {
		t.Fatalf("derivedUTF8 is invalid UTF-8: %q", derivedUTF8)
	}
	if !strings.HasSuffix(derivedUTF8, "-e7") || utf8.RuneCountInString(derivedUTF8) > 32 {
		t.Fatalf("unexpected derivedUTF8: %q (runes=%d)", derivedUTF8, utf8.RuneCountInString(derivedUTF8))
	}

	// Empty session ID returns empty string; negative epoch clamps to 0.
	if got := DeriveAffinityKey("   ", 2, 64); got != "" {
		t.Fatalf("empty session ID returned %q, want empty", got)
	}
	if got := DeriveAffinityKey("sess_x", -5, 64); got != "sess_x-e0" {
		t.Fatalf("negative epoch returned %q, want sess_x-e0", got)
	}
}

func TestWireTokenUsageNormalization(t *testing.T) {
	ctx := context.Background()

	assertNear := func(t *testing.T, got, want float64, label string) {
		t.Helper()
		if math.Abs(got-want) > 1e-6 {
			t.Fatalf("%s = %.6f, want %.6f", label, got, want)
		}
	}

	// 1. Anthropic Messages: raw input_tokens is ALREADY uncached; cache_read + cache_creation are additive.
	t.Run("anthropic_messages", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\n"+
				`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":200,"cache_read_input_tokens":8000,"cache_creation_input_tokens":1800,"output_tokens":1}}}`+"\n\n"+
				"event: content_block_start\n"+
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`+"\n\n"+
				"event: content_block_stop\n"+
				`data: {"type":"content_block_stop","index":0}`+"\n\n"+
				"event: message_delta\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":150}}`+"\n\n"+
				"event: message_stop\n"+
				`data: {"type":"message_stop"}`+"\n\n")
		}))
		defer srv.Close()

		resp, err := NewAnthropicMessagesDriver().StreamChat(ctx, DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			WireAPI:      store.WireAPIAnthropicMessages,
			BaseURL:      srv.URL,
			ModelID:      "claude-sonnet-4-6",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("anthropic StreamChat: %v", err)
		}
		u := resp.Usage
		if u == nil || u.InputTokens != 200 || u.CacheReadTokens != 8000 || u.CacheWriteTokens != 1800 || u.OutputTokens != 150 {
			t.Fatalf("unexpected anthropic usage: %+v", u)
		}
		if u.TotalInputTokens() != 10000 {
			t.Fatalf("anthropic TotalInputTokens() = %d, want 10000", u.TotalInputTokens())
		}
		assertNear(t, u.CacheHitRate(), 0.80, "anthropic CacheHitRate")
	})

	// 2. OpenAI Chat (OpenAI cached_tokens + DeepSeek prompt_cache_hit_tokens):
	//    prompt_tokens ALREADY includes cached tokens -> InputTokens must be prompt_tokens - cached.
	t.Run("openai_chat_and_deepseek", func(t *testing.T) {
		cases := []struct {
			name      string
			usageJSON string
		}{
			{
				name:      "openai_cached_tokens",
				usageJSON: `{"prompt_tokens":10000,"completion_tokens":200,"total_tokens":10200,"prompt_tokens_details":{"cached_tokens":7500}}`,
			},
			{
				name:      "deepseek_cache_hit",
				usageJSON: `{"prompt_tokens":10000,"completion_tokens":200,"total_tokens":10200,"prompt_cache_hit_tokens":7500,"prompt_cache_miss_tokens":2500}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"id\":\"chatcmpl_1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
					fmt.Fprintf(w, "data: {\"id\":\"chatcmpl_1\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":%s}\n\n", tc.usageJSON)
					fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				defer srv.Close()

				resp, err := NewOpenAIChatDriver().StreamChat(ctx, DriverConfig{
					ProviderType: store.ProviderTypeOpenAI,
					WireAPI:      store.WireAPIOpenAIChat,
					BaseURL:      srv.URL,
					ModelID:      "gpt-4o",
					HTTPClient:   srv.Client(),
				}, ChatRequest{
					Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				}, nil)
				if err != nil {
					t.Fatalf("%s StreamChat: %v", tc.name, err)
				}
				u := resp.Usage
				if u == nil || u.InputTokens != 2500 || u.CacheReadTokens != 7500 || u.CacheWriteTokens != 0 || u.OutputTokens != 200 {
					t.Fatalf("%s unexpected usage: %+v", tc.name, u)
				}
				if u.TotalInputTokens() != 10000 {
					t.Fatalf("%s TotalInputTokens() = %d, want 10000 (no double count!)", tc.name, u.TotalInputTokens())
				}
				assertNear(t, u.CacheHitRate(), 0.75, tc.name+" CacheHitRate")
			})
		}
	})

	// 3. OpenAI Responses: input_tokens ALREADY includes input_tokens_details.cached_tokens.
	t.Run("openai_responses", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.created\n"+
				`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4","status":"in_progress"}}`+"\n\n"+
				"event: response.output_text.delta\n"+
				`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"ok"}`+"\n\n"+
				"event: response.completed\n"+
				`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.4","status":"completed","output":[],"usage":{"input_tokens":12000,"output_tokens":300,"total_tokens":12300,"input_tokens_details":{"cached_tokens":9600},"output_tokens_details":{"reasoning_tokens":100}}}}`+"\n\n")
		}))
		defer srv.Close()

		resp, err := NewOpenAIResponsesDriver().StreamChat(ctx, DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIResponses,
			BaseURL:      srv.URL,
			ModelID:      "gpt-5.4",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("openai_responses StreamChat: %v", err)
		}
		u := resp.Usage
		if u == nil || u.InputTokens != 2400 || u.CacheReadTokens != 9600 || u.OutputTokens != 300 || u.ReasoningTokens != 100 {
			t.Fatalf("unexpected openai_responses usage: %+v", u)
		}
		if u.TotalInputTokens() != 12000 {
			t.Fatalf("openai_responses TotalInputTokens() = %d, want 12000", u.TotalInputTokens())
		}
		assertNear(t, u.CacheHitRate(), 0.80, "openai_responses CacheHitRate")
	})

	// 4. Gemini Generate: promptTokenCount ALREADY includes cachedContentTokenCount.
	t.Run("gemini_generate", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"responseId":"g_1","modelVersion":"gemini-2.5-pro","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20000,"cachedContentTokenCount":15000,"candidatesTokenCount":120,"thoughtsTokenCount":80,"totalTokenCount":20200}}`+"\n\n")
		}))
		defer srv.Close()

		resp, err := NewGeminiGenerateDriver().StreamChat(ctx, DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL,
			ModelID:      "gemini-2.5-pro",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("gemini StreamChat: %v", err)
		}
		u := resp.Usage
		if u == nil || u.InputTokens != 5000 || u.CacheReadTokens != 15000 || u.OutputTokens != 200 || u.ReasoningTokens != 80 {
			t.Fatalf("unexpected gemini usage: %+v", u)
		}
		if u.TotalInputTokens() != 20000 {
			t.Fatalf("gemini TotalInputTokens() = %d, want 20000", u.TotalInputTokens())
		}
		assertNear(t, u.CacheHitRate(), 0.75, "gemini CacheHitRate")
	})

	// 5. Ollama Chat: prompt_eval_count has no cache split -> CacheReadTokens = 0.
	t.Run("ollama_chat", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop","prompt_eval_count":4200,"eval_count":180}`)
		}))
		defer srv.Close()

		resp, err := NewOllamaChatDriver().StreamChat(ctx, DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("ollama StreamChat: %v", err)
		}
		u := resp.Usage
		if u == nil || u.InputTokens != 4200 || u.CacheReadTokens != 0 || u.CacheWriteTokens != 0 || u.OutputTokens != 180 {
			t.Fatalf("unexpected ollama usage: %+v", u)
		}
		if u.TotalInputTokens() != 4200 {
			t.Fatalf("ollama TotalInputTokens() = %d, want 4200", u.TotalInputTokens())
		}
		assertNear(t, u.CacheHitRate(), 0.0, "ollama CacheHitRate")
	})
}

func TestDeepSeekMultiStepReActNoLastUserShift(t *testing.T) {
	ctx := context.Background()
	var capturedBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		capturedBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"ds_1","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	origin := &MessageOrigin{
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		ModelID:      "deepseek-reasoner",
	}

	req := ChatRequest{
		SessionID:    "sess_ds",
		AffinityKey:  "sess_ds-e0",
		Model:        "deepseek-reasoner",
		SystemPrompt: "STATIC_SYSTEM",
		// Simulate critical topology alert arriving during a multi-step ReAct tool loop.
		EphemeralTail: "<live_node_alert>node_db01 transitioned to offline</live_node_alert>",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "old turn question"}}},
			{
				Role:   RoleAssistant,
				Origin: origin,
				Blocks: []ContentBlock{
					{Type: BlockTypeThinking, Thinking: "old turn reasoning", ThinkingSignature: "reasoning_content"},
					{Type: BlockTypeText, Text: "old turn answer"},
				},
			},
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "investigate db cpu spike"}}},
			{
				Role:   RoleAssistant,
				Origin: origin,
				Blocks: []ContentBlock{
					{Type: BlockTypeThinking, Thinking: "step 1 current-turn reasoning", ThinkingSignature: "reasoning_content"},
					{Type: BlockTypeToolCall, ToolCallID: "call_1", ToolName: "execute_command", Arguments: `{"node_id":"node_db01","command":"uptime"}`},
				},
			},
			{
				Role: RoleToolResult,
				Blocks: []ContentBlock{
					{Type: BlockTypeToolResult, ToolCallID: "call_1", ToolName: "execute_command", ToolResultText: "load average: 8.50"},
				},
			},
		},
	}

	cfg := DriverConfig{
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		BaseURL:      srv.URL,
		ModelID:      "deepseek-reasoner",
		HTTPClient:   srv.Client(),
		Compat: CompatFlags{
			RequiresReasoningContentOnCurrentTurn: true,
			StripReasoningOnHistoricalTurns:       true,
			ThinkingFormat:                        ThinkingFormatDeepSeek,
		},
	}

	if _, err := NewOpenAIChatDriver().StreamChat(ctx, cfg, req, nil); err != nil {
		t.Fatalf("StreamChat deepseek: %v", err)
	}

	var parsed struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(capturedBody, &parsed); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}

	// Expected wire messages: [system, user(old), assistant(old), user(current), assistant(current), tool(call_1)]
	if len(parsed.Messages) != 6 {
		t.Fatalf("len(messages) = %d, want 6; body=%s", len(parsed.Messages), string(capturedBody))
	}

	// Historical assistant must have reasoning_content stripped.
	if _, hasOldReasoning := parsed.Messages[2]["reasoning_content"]; hasOldReasoning {
		t.Fatalf("historical assistant message must strip reasoning_content, got: %v", parsed.Messages[2])
	}

	// Current-turn assistant MUST retain reasoning_content (proving lastUserIdx did NOT shift!).
	if gotRC, _ := parsed.Messages[4]["reasoning_content"].(string); gotRC != "step 1 current-turn reasoning" {
		t.Fatalf("current-turn assistant reasoning_content = %q, want %q", gotRC, "step 1 current-turn reasoning")
	}

	// Last message MUST remain role="tool" (never a synthesized trailing role="user" message!)
	// and carry the ephemeral alert without mutating req.Messages.
	lastMsg := parsed.Messages[5]
	if lastMsg["role"] != "tool" {
		t.Fatalf("last message role = %v, want tool (must NOT synthesize trailing user message)", lastMsg["role"])
	}
	lastContent, _ := lastMsg["content"].(string)
	if !strings.Contains(lastContent, "load average: 8.50") || !strings.Contains(lastContent, "node_db01 transitioned to offline") {
		t.Fatalf("last tool message missing tool output or ephemeral alert: %q", lastContent)
	}

	// Caller's req.Messages must remain untouched (no persistence pollution).
	if req.Messages[4].Blocks[0].ToolResultText != "load average: 8.50" {
		t.Fatalf("caller req.Messages mutated: %q", req.Messages[4].Blocks[0].ToolResultText)
	}
}

func TestWireDriversRejectNilHTTPClient(t *testing.T) {
	ctx := context.Background()
	req := ChatRequest{
		Model:    "test-model",
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "ping"}}}},
	}

	drivers := []struct {
		name    string
		driver  Driver
		wireAPI store.WireAPI
		baseURL string
	}{
		{"anthropic_messages", NewAnthropicMessagesDriver(), store.WireAPIAnthropicMessages, "https://api.anthropic.com"},
		{"openai_chat", NewOpenAIChatDriver(), store.WireAPIOpenAIChat, "https://api.openai.com/v1"},
		{"openai_responses", NewOpenAIResponsesDriver(), store.WireAPIOpenAIResponses, "https://api.openai.com/v1"},
		{"gemini_generate", NewGeminiGenerateDriver(), store.WireAPIGeminiGenerate, "https://generativelanguage.googleapis.com/v1beta"},
		{"ollama_chat", NewOllamaChatDriver(), store.WireAPIOllamaChat, "http://127.0.0.1:11434"},
	}

	for _, tc := range drivers {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.driver.StreamChat(ctx, DriverConfig{
				WireAPI:    tc.wireAPI,
				BaseURL:    tc.baseURL,
				ModelID:    "test-model",
				HTTPClient: nil,
			}, req, nil)
			if err == nil {
				t.Fatalf("%s: expected error when HTTPClient is nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("%s: err = %v, want ErrInvalidRequest", tc.name, err)
			}
		})
	}
}

func TestSupportsAffinityRoutingMatrixAndHeaders(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	cases := []struct {
		name string
		cfg  DriverConfig
		want bool
	}{
		{
			name: "codex_default",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeCodex, WireAPI: store.WireAPIOpenAIResponses, Compat: CompatFlags{CodexMode: true}},
			want: true,
		},
		{
			name: "opencode_go_claude",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeOpenCodeGo, WireAPI: store.WireAPIAnthropicMessages, Compat: CompatFlags{InjectOpenCodeSessionHeader: true}},
			want: true,
		},
		{
			name: "openai_official_chat_auto",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat, BaseURL: "https://api.openai.com/v1"},
			want: true,
		},
		{
			name: "openai_official_chat_disabled",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat, BaseURL: "https://api.openai.com/v1", Compat: CompatFlags{PromptCacheKeyMode: PromptCacheKeyModeDisabled}},
			want: false,
		},
		{
			name: "openai_third_party_chat_auto",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat, BaseURL: "https://proxy.example.com/v1"},
			want: false,
		},
		{
			name: "openai_third_party_chat_enabled",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeOpenAI, WireAPI: store.WireAPIOpenAIChat, BaseURL: "https://proxy.example.com/v1", Compat: CompatFlags{PromptCacheKeyMode: PromptCacheKeyModeEnabled}},
			want: true,
		},
		{
			name: "claude_official_direct",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages, BaseURL: "https://api.anthropic.com", PromptCaching: boolPtr(true)},
			want: false,
		},
		{
			name: "claude_with_custom_affinity_header",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeClaude, WireAPI: store.WireAPIAnthropicMessages, BaseURL: "https://proxy.example.com", Compat: CompatFlags{SessionAffinityHeader: "x-session-affinity"}},
			want: true,
		},
		{
			name: "gemini_official_direct",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeGemini, WireAPI: store.WireAPIGeminiGenerate, BaseURL: "https://generativelanguage.googleapis.com/v1beta"},
			want: false,
		},
		{
			name: "ollama_pro",
			cfg:  DriverConfig{ProviderType: store.ProviderTypeOllamaPro, WireAPI: store.WireAPIOllamaChat, BaseURL: "http://127.0.0.1:11434", Compat: CompatFlags{SessionAffinityHeader: "x-ignored"}},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.SupportsAffinityRouting(); got != tc.want {
				t.Fatalf("SupportsAffinityRouting() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenAIChatStreamOptionsIncludeUsageAndOllamaMissingDone(t *testing.T) {
	ctx := context.Background()

	t.Run("openai_chat_sends_include_usage_when_supported", func(t *testing.T) {
		var body []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"cmpl_u","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"cmpl_u","model":"gpt-4o","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130,"completion_tokens_details":{"reasoning_tokens":10}}}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		resp, err := NewOpenAIChatDriver().StreamChat(ctx, DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			ModelID:      "gpt-4o",
			HTTPClient:   srv.Client(),
			Compat:       CompatFlags{SupportsUsageInStream: true},
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat: %v", err)
		}
		var parsed struct {
			StreamOptions *struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if parsed.StreamOptions == nil || !parsed.StreamOptions.IncludeUsage {
			t.Fatalf("expected stream_options.include_usage=true, got body=%s", string(body))
		}
		if resp.Usage == nil || resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 30 || resp.Usage.ReasoningTokens != 10 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
	})

	t.Run("ollama_missing_done_frame_returns_eof_without_usage", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"partial"},"done":false}`)
		}))
		defer srv.Close()

		var sawUsageEvent bool
		resp, err := NewOllamaChatDriver().StreamChat(ctx, DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventUsage {
				sawUsageEvent = true
			}
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("ollama StreamChat err = %v, want io.ErrUnexpectedEOF", err)
		}
		if resp != nil || sawUsageEvent {
			t.Fatalf("expected nil resp and no StreamEventUsage when Ollama lacks done:true, got resp=%+v sawUsage=%v", resp, sawUsageEvent)
		}
	})
}
