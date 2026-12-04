package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func oaiChatBoolPtr(v bool) *bool {
	return &v
}

func oaiChatFloat64Ptr(v float64) *float64 {
	return &v
}

func oaiChatWriteSSE(w http.ResponseWriter, flusher http.Flusher, payload string) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	if flusher != nil {
		flusher.Flush()
	}
}

func TestOpenAIChatDriverWireAPI(t *testing.T) {
	drv := NewOpenAIChatDriver()
	if got := drv.WireAPI(); got != store.WireAPIOpenAIChat {
		t.Fatalf("WireAPI() = %q, want %q", got, store.WireAPIOpenAIChat)
	}
}

func TestOpenAIChatStreamTextAndUsage(t *testing.T) {
	t.Run("openai prompt_tokens_details cached_tokens and headers", func(t *testing.T) {
		var (
			gotPath        string
			gotAuth        string
			gotContentType string
			gotAccept      string
			gotSessionHdr  string
			gotCustomHdr   string
			gotBody        map[string]any
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotContentType = r.Header.Get("Content-Type")
			gotAccept = r.Header.Get("Accept")
			gotSessionHdr = r.Header.Get("x-opencode-session")
			gotCustomHdr = r.Header.Get("X-Custom-Trace")

			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)

			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, `{"id":"chatcmpl-100","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "}}]}`)
			oaiChatWriteSSE(w, flusher, `{"id":"chatcmpl-100","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{"content":"APIS!"}}]}`)
			oaiChatWriteSSE(w, flusher, `{"id":"chatcmpl-100","model":"gpt-4o-2024-08-06","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
			oaiChatWriteSSE(w, flusher, `{"id":"chatcmpl-100","model":"gpt-4o-2024-08-06","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":12}}}`)
			oaiChatWriteSSE(w, flusher, `[DONE]`)
		}))
		defer srv.Close()

		drv := NewOpenAIChatDriver()
		cfg := DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL + "/v1",
			APIKey:       "sk-test-token-1234567890",
			ModelID:      "gpt-4o",
			Temperature:  oaiChatFloat64Ptr(0.2),
			MaxTokens:    256,
			ExtraHeaders: map[string]string{
				"X-Custom-Trace": "trace-abc",
				"Content-Type":   "text/plain", // must be overridden by protocol header
			},
			Compat: CompatFlags{
				SupportsUsageInStream:       true,
				InjectOpenCodeSessionHeader: true,
			},
			HTTPClient: srv.Client(),
		}

		req := ChatRequest{
			SessionID:    "sess-opencode-42",
			SystemPrompt: "You are an SRE assistant.",
			Messages: []UnifiedMessage{
				{
					Role:   RoleUser,
					Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Say hello."}},
				},
			},
		}

		var events []StreamEvent
		resp, err := drv.StreamChat(context.Background(), cfg, req, func(ev StreamEvent) {
			events = append(events, ev)
		})
		if err != nil {
			t.Fatalf("StreamChat() unexpected error: %v", err)
		}

		if gotPath != "/v1/chat/completions" {
			t.Errorf("path = %q, want /v1/chat/completions", gotPath)
		}
		if gotAuth != "Bearer sk-test-token-1234567890" {
			t.Errorf("Authorization = %q, want Bearer token", gotAuth)
		}
		if gotContentType != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", gotContentType)
		}
		if gotAccept != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", gotAccept)
		}
		if gotSessionHdr != "sess-opencode-42" {
			t.Errorf("x-opencode-session = %q, want sess-opencode-42", gotSessionHdr)
		}
		if gotCustomHdr != "trace-abc" {
			t.Errorf("X-Custom-Trace = %q, want trace-abc", gotCustomHdr)
		}

		streamOpts, ok := gotBody["stream_options"].(map[string]any)
		if !ok || streamOpts["include_usage"] != true {
			t.Errorf("expected stream_options.include_usage=true, got %#v", gotBody["stream_options"])
		}

		if resp.ID != "chatcmpl-100" {
			t.Errorf("resp.ID = %q, want chatcmpl-100", resp.ID)
		}
		if resp.Model != "gpt-4o-2024-08-06" {
			t.Errorf("resp.Model = %q, want gpt-4o-2024-08-06", resp.Model)
		}
		if resp.Origin.ModelID != "gpt-4o" || resp.Origin.WireAPI != store.WireAPIOpenAIChat || resp.Origin.ProviderType != store.ProviderTypeOpenAI {
			t.Errorf("unexpected resp.Origin: %+v", resp.Origin)
		}
		if resp.StopReason != StopReasonStop || resp.RawStopReason != "stop" {
			t.Errorf("StopReason=%q RawStopReason=%q, want stop/stop", resp.StopReason, resp.RawStopReason)
		}
		if len(resp.Blocks) != 1 || resp.Blocks[0].Type != BlockTypeText || resp.Blocks[0].Text != "Hello APIS!" {
			t.Fatalf("unexpected blocks: %+v", resp.Blocks)
		}
		if resp.Usage == nil {
			t.Fatalf("expected non-nil Usage")
		}
		if resp.Usage.InputTokens != 80 || resp.Usage.OutputTokens != 30 || resp.Usage.CacheReadTokens != 40 || resp.Usage.ReasoningTokens != 12 || resp.Usage.TotalTokens != 150 {
			t.Errorf("unexpected usage: %+v", *resp.Usage)
		}

		wantSeq := []StreamEventType{
			StreamEventStart,
			StreamEventTextStart,
			StreamEventTextDelta,
			StreamEventTextDelta,
			StreamEventUsage,
			StreamEventTextEnd,
			StreamEventDone,
		}
		if len(events) != len(wantSeq) {
			t.Fatalf("event count = %d, want %d; events=%+v", len(events), len(wantSeq), events)
		}
		for i, want := range wantSeq {
			if events[i].Type != want {
				t.Errorf("events[%d].Type = %q, want %q", i, events[i].Type, want)
			}
		}
		if events[2].TextDelta != "Hello " || events[3].TextDelta != "APIS!" {
			t.Errorf("unexpected text deltas: %q, %q", events[2].TextDelta, events[3].TextDelta)
		}
	})

	t.Run("deepseek prompt_cache_hit_tokens and omit Authorization when no APIKey", func(t *testing.T) {
		var hasAuthHeader bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, hasAuthHeader = r.Header["Authorization"]
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, `{"id":"ds-1","model":"deepseek-chat","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":200,"completion_tokens":50,"total_tokens":0,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":75}}`)
			oaiChatWriteSSE(w, flusher, `[DONE]`)
		}))
		defer srv.Close()

		drv := NewOpenAIChatDriver()
		cfg := DriverConfig{
			ProviderType: store.ProviderTypeDeepSeek,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			APIKey:       "   ",
			ModelID:      "deepseek-chat",
			HTTPClient:   srv.Client(),
		}

		resp, err := drv.StreamChat(context.Background(), cfg, ChatRequest{
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "ping"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat() unexpected error: %v", err)
		}
		if hasAuthHeader {
			t.Errorf("Authorization header must be strictly omitted when APIKey is empty")
		}
		if resp.Usage == nil {
			t.Fatalf("expected non-nil Usage")
		}
		if resp.Usage.InputTokens != 125 || resp.Usage.CacheReadTokens != 75 || resp.Usage.OutputTokens != 50 || resp.Usage.TotalTokens != 250 {
			t.Errorf("unexpected DeepSeek usage: %+v", *resp.Usage)
		}
	})
}

func TestOpenAIChatConcurrentInterleavedToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		// Interleaved fragments across 3 tool call indices (index 0, 1, and 2 with empty args).
		oaiChatWriteSSE(w, flusher, `{"id":"tc-1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_node_a","type":"function","function":{"name":"exec_cmd","arguments":"{\"node\":"}}]}}]}`)
		oaiChatWriteSSE(w, flusher, `{"id":"tc-1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_node_b","type":"function","function":{"name":"read_log","arguments":"{\"path\":"}}]}}]}`)
		oaiChatWriteSSE(w, flusher, `{"id":"tc-1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"web-01\",\"cmd\":\"df -h\"}"}}]}}]}`)
		oaiChatWriteSSE(w, flusher, `{"id":"tc-1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_status","type":"function","function":{"name":"cluster_status","arguments":""}}]}}]}`)
		oaiChatWriteSSE(w, flusher, `{"id":"tc-1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"/var/log/syslog\"}"}}]}}]}`)
		// Upstream returns finish_reason="stop" even though tool calls were emitted; must normalize to StopReasonToolUse.
		oaiChatWriteSSE(w, flusher, `{"id":"tc-1","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		oaiChatWriteSSE(w, flusher, `[DONE]`)
	}))
	defer srv.Close()

	drv := NewOpenAIChatDriver()
	var endEvents []StreamEvent
	resp, err := drv.StreamChat(context.Background(), DriverConfig{
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		BaseURL:      srv.URL,
		APIKey:       "sk-tools",
		ModelID:      "gpt-4o",
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "check cluster"}}},
		},
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventToolCallEnd {
			endEvents = append(endEvents, ev)
		}
	})
	if err != nil {
		t.Fatalf("StreamChat() error: %v", err)
	}

	if resp.StopReason != StopReasonToolUse {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, StopReasonToolUse)
	}
	if resp.RawStopReason != "stop" {
		t.Errorf("RawStopReason = %q, want stop", resp.RawStopReason)
	}

	if len(resp.Blocks) != 3 {
		t.Fatalf("len(Blocks) = %d, want 3; blocks=%+v", len(resp.Blocks), resp.Blocks)
	}

	want := []struct {
		id   string
		name string
		args string
	}{
		{id: "call_node_a", name: "exec_cmd", args: `{"node":"web-01","cmd":"df -h"}`},
		{id: "call_node_b", name: "read_log", args: `{"path":"/var/log/syslog"}`},
		{id: "call_status", name: "cluster_status", args: `{}`},
	}
	for i, w := range want {
		b := resp.Blocks[i]
		if b.Type != BlockTypeToolCall || b.ToolCallID != w.id || b.ToolName != w.name || b.Arguments != w.args {
			t.Errorf("block[%d] = %+v, want id=%q name=%q args=%q", i, b, w.id, w.name, w.args)
		}
	}

	if len(endEvents) != 3 {
		t.Fatalf("len(endEvents) = %d, want 3", len(endEvents))
	}
	for i, ev := range endEvents {
		if ev.BlockIndex != i {
			t.Errorf("endEvents[%d].BlockIndex = %d, want %d", i, ev.BlockIndex, i)
		}
		if ev.ToolCall == nil || ev.ToolCall.Arguments != want[i].args || ev.ToolCall.ToolCallID != want[i].id {
			t.Errorf("endEvents[%d].ToolCall = %+v, want %+v", i, ev.ToolCall, want[i])
		}
	}
}

func TestOpenAIChatDeepSeekReasoningReplayAndCompatKnobs(t *testing.T) {
	t.Run("DeepSeek current turn reasoning_content replay, empty synthesis, and historical strip", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, `{"id":"ds-2","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`)
			oaiChatWriteSSE(w, flusher, `[DONE]`)
		}))
		defer srv.Close()

		origin := &MessageOrigin{
			ProviderType: store.ProviderTypeDeepSeek,
			WireAPI:      store.WireAPIOpenAIChat,
			ModelID:      "deepseek-reasoner",
		}

		drv := NewOpenAIChatDriver()
		cfg := DriverConfig{
			ProviderType: store.ProviderTypeDeepSeek,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			APIKey:       "sk-ds",
			ModelID:      "deepseek-reasoner",
			MaxTokens:    1024,
			Compat: CompatFlags{
				ThinkingFormat:                        ThinkingFormatDeepSeek,
				MaxTokensField:                        MaxTokensFieldLegacy,
				SupportsStore:                         oaiChatBoolPtr(false),
				RequiresReasoningContentOnCurrentTurn: true,
				StripReasoningOnHistoricalTurns:       true,
			},
			HTTPClient: srv.Client(),
		}

		req := ChatRequest{
			SystemPrompt:  "System rule",
			ThinkingLevel: ThinkingLevelHigh,
			Messages: []UnifiedMessage{
				// Historical turn (index < lastUserIdx)
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "old question"}}},
				{
					Role:   RoleAssistant,
					Origin: origin,
					Blocks: []ContentBlock{
						{Type: BlockTypeThinking, Thinking: "old secret chain", ThinkingSignature: "reasoning_content"},
						{Type: BlockTypeText, Text: "old answer"},
					},
				},
				// Current turn anchor (lastUserIdx = 2)
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "new question"}}},
				// Current-turn assistant #1: has reasoning + tool call
				{
					Role:   RoleAssistant,
					Origin: origin,
					Blocks: []ContentBlock{
						{Type: BlockTypeThinking, Thinking: "need to run uptime", ThinkingSignature: "reasoning_content"},
						{Type: BlockTypeToolCall, ToolCallID: "call_1", ToolName: "exec", Arguments: `{"cmd":"uptime"}`},
					},
				},
				{
					Role: RoleToolResult,
					Blocks: []ContentBlock{
						{Type: BlockTypeToolResult, ToolCallID: "call_1", ToolResultText: "up 10 days"},
					},
				},
				// Current-turn assistant #2: missing thinking -> must synthesize reasoning_content: ""
				{
					Role:   RoleAssistant,
					Origin: origin,
					Blocks: []ContentBlock{
						{Type: BlockTypeToolCall, ToolCallID: "call_2", ToolName: "exec", Arguments: ""},
					},
				},
				{
					Role: RoleToolResult,
					Blocks: []ContentBlock{
						{Type: BlockTypeToolResult, ToolCallID: "call_2", ToolResultText: "ok"},
					},
				},
			},
		}

		if _, err := drv.StreamChat(context.Background(), cfg, req, nil); err != nil {
			t.Fatalf("StreamChat() error: %v", err)
		}

		if _, hasStore := captured["store"]; hasStore {
			t.Errorf("expected `store` field to be omitted when SupportsStore=false, got %#v", captured["store"])
		}
		if captured["max_tokens"] != float64(1024) {
			t.Errorf("max_tokens = %#v, want 1024", captured["max_tokens"])
		}
		if _, hasCompletionMax := captured["max_completion_tokens"]; hasCompletionMax {
			t.Errorf("max_completion_tokens should not be set for MaxTokensFieldLegacy")
		}
		thinkingObj, ok := captured["thinking"].(map[string]any)
		if !ok || thinkingObj["type"] != "enabled" {
			t.Errorf("thinking = %#v, want {type: enabled}", captured["thinking"])
		}

		msgs, ok := captured["messages"].([]any)
		if !ok || len(msgs) != 8 {
			t.Fatalf("expected 8 wire messages (1 system + 7 conversation), got %d: %#v", len(msgs), captured["messages"])
		}

		// msgs[0]: system
		m0 := msgs[0].(map[string]any)
		if m0["role"] != "system" || m0["content"] != "System rule" {
			t.Errorf("msgs[0] = %#v", m0)
		}
		// msgs[2]: historical assistant -> reasoning_content MUST be completely absent
		mHist := msgs[2].(map[string]any)
		if mHist["role"] != "assistant" || mHist["content"] != "old answer" {
			t.Errorf("msgs[2] = %#v", mHist)
		}
		if _, exists := mHist["reasoning_content"]; exists {
			t.Errorf("historical assistant must NOT contain reasoning_content, got %#v", mHist)
		}

		// msgs[4]: current-turn assistant #1 -> reasoning_content preserved, content omitted when only tool_calls
		mCur1 := msgs[4].(map[string]any)
		if mCur1["reasoning_content"] != "need to run uptime" {
			t.Errorf("msgs[4].reasoning_content = %#v, want 'need to run uptime'", mCur1["reasoning_content"])
		}
		if _, hasContent := mCur1["content"]; hasContent {
			t.Errorf("msgs[4] should omit empty content when tool_calls present, got %#v", mCur1["content"])
		}

		// msgs[5]: tool result
		mTool1 := msgs[5].(map[string]any)
		if mTool1["role"] != "tool" || mTool1["tool_call_id"] != "call_1" || mTool1["content"] != "up 10 days" {
			t.Errorf("msgs[5] = %#v", mTool1)
		}

		// msgs[6]: current-turn assistant #2 -> synthesized empty reasoning_content: "" MUST be present, empty args -> "{}"
		mCur2 := msgs[6].(map[string]any)
		rcVal, rcExists := mCur2["reasoning_content"]
		if !rcExists || rcVal != "" {
			t.Errorf("msgs[6] must explicitly include reasoning_content=\"\", got exists=%v val=%#v", rcExists, rcVal)
		}
		tcs := mCur2["tool_calls"].([]any)
		tcFn := tcs[0].(map[string]any)["function"].(map[string]any)
		if tcFn["arguments"] != "{}" {
			t.Errorf("empty tool call arguments should default to \"{}\", got %#v", tcFn["arguments"])
		}
	})

	t.Run("thinking formats, max_completion_tokens, developer role, store, tool_choice", func(t *testing.T) {
		cases := []struct {
			name   string
			compat CompatFlags
			req    ChatRequest
			verify func(t *testing.T, body map[string]any)
		}{
			{
				name: "reasoning_effort max maps to high + developer role + max_completion_tokens + store false + tool_choice any->required",
				compat: CompatFlags{
					ThinkingFormat:        ThinkingFormatReasoningEffort,
					MaxTokensField:        MaxTokensFieldCompletion,
					SupportsStore:         oaiChatBoolPtr(true),
					SupportsDeveloperRole: true,
				},
				req: ChatRequest{
					SystemPrompt:  "Top prompt",
					MaxTokens:     512,
					ThinkingLevel: ThinkingLevelMax,
					Tools:         []ToolDefinition{{Name: "ping", Parameters: map[string]any{"type": "object"}}},
					ToolChoice:    "any",
					Messages: []UnifiedMessage{
						{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}},
						{Role: RoleSystem, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "node added"}}},
					},
				},
				verify: func(t *testing.T, body map[string]any) {
					if body["reasoning_effort"] != "high" {
						t.Errorf("reasoning_effort = %#v, want high", body["reasoning_effort"])
					}
					if body["max_completion_tokens"] != float64(512) {
						t.Errorf("max_completion_tokens = %#v, want 512", body["max_completion_tokens"])
					}
					if _, hasLegacy := body["max_tokens"]; hasLegacy {
						t.Errorf("max_tokens should not be emitted")
					}
					if body["store"] != false {
						t.Errorf("store = %#v, want false", body["store"])
					}
					if body["tool_choice"] != "required" {
						t.Errorf("tool_choice = %#v, want required", body["tool_choice"])
					}
					msgs := body["messages"].([]any)
					if msgs[0].(map[string]any)["role"] != "developer" {
						t.Errorf("msgs[0].role = %#v, want developer", msgs[0])
					}
					if msgs[2].(map[string]any)["role"] != "developer" {
						t.Errorf("mid-conversation system role = %#v, want developer", msgs[2])
					}
				},
			},
			{
				name: "reasoning_effort off omits field",
				compat: CompatFlags{
					ThinkingFormat: ThinkingFormatReasoningEffort,
				},
				req: ChatRequest{
					ThinkingLevel: ThinkingLevelOff,
					Messages:      []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				},
				verify: func(t *testing.T, body map[string]any) {
					if _, exists := body["reasoning_effort"]; exists {
						t.Errorf("reasoning_effort should be omitted when off, got %#v", body["reasoning_effort"])
					}
				},
			},
			{
				name: "deepseek thinking off sends disabled",
				compat: CompatFlags{
					ThinkingFormat: ThinkingFormatDeepSeek,
				},
				req: ChatRequest{
					ThinkingLevel: ThinkingLevelOff,
					Messages:      []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				},
				verify: func(t *testing.T, body map[string]any) {
					th, ok := body["thinking"].(map[string]any)
					if !ok || th["type"] != "disabled" {
						t.Errorf("thinking = %#v, want {type: disabled}", body["thinking"])
					}
				},
			},
			{
				name: "qwen thinking on and off",
				compat: CompatFlags{
					ThinkingFormat: ThinkingFormatQwen,
				},
				req: ChatRequest{
					ThinkingLevel: ThinkingLevelMedium,
					Messages:      []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				},
				verify: func(t *testing.T, body map[string]any) {
					if body["enable_thinking"] != true {
						t.Errorf("enable_thinking = %#v, want true", body["enable_thinking"])
					}
				},
			},
			{
				name: "qwen thinking off sends false",
				compat: CompatFlags{
					ThinkingFormat: ThinkingFormatQwen,
				},
				req: ChatRequest{
					ThinkingLevel: ThinkingLevelOff,
					Messages:      []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				},
				verify: func(t *testing.T, body map[string]any) {
					if body["enable_thinking"] != false {
						t.Errorf("enable_thinking = %#v, want false", body["enable_thinking"])
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var captured map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &captured)
					w.Header().Set("Content-Type", "text/event-stream")
					flusher, _ := w.(http.Flusher)
					oaiChatWriteSSE(w, flusher, `{"id":"c1","model":"m1","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
					oaiChatWriteSSE(w, flusher, `[DONE]`)
				}))
				defer srv.Close()

				drv := NewOpenAIChatDriver()
				_, err := drv.StreamChat(context.Background(), DriverConfig{
					ProviderType: store.ProviderTypeOpenAI,
					WireAPI:      store.WireAPIOpenAIChat,
					BaseURL:      srv.URL,
					ModelID:      "m1",
					Compat:       tc.compat,
					HTTPClient:   srv.Client(),
				}, tc.req, nil)
				if err != nil {
					t.Fatalf("StreamChat() error: %v", err)
				}
				tc.verify(t, captured)
			})
		}
	})
}

func TestOpenAIChatReasoningAliasDeduplication(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		// Frame 1: proxy duplicates all 3 aliases simultaneously; only reasoning_content must be taken.
		oaiChatWriteSSE(w, flusher, `{"id":"r1","model":"deepseek-r1","choices":[{"index":0,"delta":{"reasoning_content":"step1 ","reasoning":"step1 ","reasoning_text":"step1 "}}]}`)
		// Frame 2: only reasoning + reasoning_text populated; only reasoning must be taken.
		oaiChatWriteSSE(w, flusher, `{"id":"r1","model":"deepseek-r1","choices":[{"index":0,"delta":{"reasoning":"step2 ","reasoning_text":"step2 "}}]}`)
		// Frame 3: only reasoning_text populated.
		oaiChatWriteSSE(w, flusher, `{"id":"r1","model":"deepseek-r1","choices":[{"index":0,"delta":{"reasoning_text":"step3"}}]}`)
		// Frame 4: final answer text.
		oaiChatWriteSSE(w, flusher, `{"id":"r1","model":"deepseek-r1","choices":[{"index":0,"delta":{"content":"final answer"},"finish_reason":"stop"}]}`)
		oaiChatWriteSSE(w, flusher, `[DONE]`)
	}))
	defer srv.Close()

	drv := NewOpenAIChatDriver()
	var thinkDeltas []string
	resp, err := drv.StreamChat(context.Background(), DriverConfig{
		ProviderType: store.ProviderTypeOpenCodeGo,
		WireAPI:      store.WireAPIOpenAIChat,
		BaseURL:      srv.URL,
		ModelID:      "deepseek-r1",
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "think"}}},
		},
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventThinkingDelta {
			thinkDeltas = append(thinkDeltas, ev.ThinkDelta)
		}
	})
	if err != nil {
		t.Fatalf("StreamChat() error: %v", err)
	}

	if len(resp.Blocks) != 2 {
		t.Fatalf("len(Blocks) = %d, want 2; blocks=%+v", len(resp.Blocks), resp.Blocks)
	}
	if resp.Blocks[0].Type != BlockTypeThinking {
		t.Fatalf("Blocks[0].Type = %q, want thinking", resp.Blocks[0].Type)
	}
	if resp.Blocks[0].Thinking != "step1 step2 step3" {
		t.Errorf("Thinking = %q, want %q (must not duplicate aliases)", resp.Blocks[0].Thinking, "step1 step2 step3")
	}
	if resp.Blocks[0].ThinkingSignature != "reasoning_content" {
		t.Errorf("ThinkingSignature = %q, want reasoning_content", resp.Blocks[0].ThinkingSignature)
	}
	if strings.Join(thinkDeltas, "") != "step1 step2 step3" {
		t.Errorf("thinkDeltas joined = %q, want 'step1 step2 step3'", strings.Join(thinkDeltas, ""))
	}
	if resp.Blocks[1].Type != BlockTypeText || resp.Blocks[1].Text != "final answer" {
		t.Errorf("Blocks[1] = %+v, want text 'final answer'", resp.Blocks[1])
	}

	// Also verify NormalizeReasoningField overrides ThinkingSignature when upstream sends `reasoning`.
	srvNorm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		oaiChatWriteSSE(w, flusher, `{"id":"r2","model":"qwen3","choices":[{"index":0,"delta":{"reasoning":"hmm","reasoning_text":"hmm"}}]}`)
		oaiChatWriteSSE(w, flusher, `{"id":"r2","model":"qwen3","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
		oaiChatWriteSSE(w, flusher, `[DONE]`)
	}))
	defer srvNorm.Close()

	respNorm, err := drv.StreamChat(context.Background(), DriverConfig{
		ProviderType: store.ProviderTypeOpenCodeGo,
		WireAPI:      store.WireAPIOpenAIChat,
		BaseURL:      srvNorm.URL,
		ModelID:      "qwen3",
		Compat: CompatFlags{
			NormalizeReasoningField: "reasoning_content",
		},
		HTTPClient: srvNorm.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat() normalized error: %v", err)
	}
	if respNorm.Blocks[0].Thinking != "hmm" || respNorm.Blocks[0].ThinkingSignature != "reasoning_content" {
		t.Errorf("normalized thinking block = %+v, want thinking='hmm' sig='reasoning_content'", respNorm.Blocks[0])
	}
}

func TestOpenAIChatErrorRedactionAndClassification(t *testing.T) {
	leakedKey := "sk-proj-supersecretkeyvalue9999999999"
	leakedBearer := "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturepart12345"

	cases := []struct {
		name       string
		statusCode int
		body       string
		wantErr    error
	}{
		{
			name:       "401 auth error redacts sk- and Bearer secrets",
			statusCode: http.StatusUnauthorized,
			body:       fmt.Sprintf(`{"error":{"message":"Incorrect API key provided: %s (%s)","type":"authentication_error","code":"invalid_api_key"}}`, leakedKey, leakedBearer),
			wantErr:    ErrAuth,
		},
		{
			name:       "429 rate limit",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"message":"Rate limit reached for requests","type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
			wantErr:    ErrRateLimit,
		},
		{
			name:       "500 upstream error redacts leaked secret",
			statusCode: http.StatusInternalServerError,
			body:       fmt.Sprintf(`{"error":{"message":"internal gateway crash with %s"}}`, leakedKey),
			wantErr:    ErrUpstream,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			drv := NewOpenAIChatDriver()
			_, err := drv.StreamChat(context.Background(), DriverConfig{
				ProviderType: store.ProviderTypeOpenAI,
				WireAPI:      store.WireAPIOpenAIChat,
				BaseURL:      srv.URL,
				APIKey:       leakedKey,
				ModelID:      "gpt-4o",
				HTTPClient:   srv.Client(),
			}, ChatRequest{
				Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
			}, nil)
			if err == nil {
				t.Fatalf("expected error for HTTP %d, got nil", tc.statusCode)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("errors.Is(%v, %v) = false", err, tc.wantErr)
			}
			errStr := err.Error()
			if strings.Contains(errStr, leakedKey) || strings.Contains(errStr, "sk-proj-") || strings.Contains(errStr, "eyJhbGciOiJIUzI1NiJ9") {
				t.Errorf("error string leaked secret: %q", errStr)
			}
		})
	}

	t.Run("in-band SSE error emits StreamEventError and redacts", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, fmt.Sprintf(`{"error":{"message":"quota exceeded for %s","type":"rate_limit_error","code":429}}`, leakedKey))
		}))
		defer srv.Close()

		var sawErrEvent bool
		var errEventMsg string
		drv := NewOpenAIChatDriver()
		_, err := drv.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			ModelID:      "gpt-4o",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				sawErrEvent = true
				errEventMsg = ev.ErrorMessage
			}
		})
		if err == nil {
			t.Fatalf("expected in-band stream error, got nil")
		}
		if !errors.Is(err, ErrRateLimit) {
			t.Errorf("expected ErrRateLimit, got %v", err)
		}
		if !sawErrEvent {
			t.Errorf("expected StreamEventError callback")
		}
		if strings.Contains(err.Error(), leakedKey) || strings.Contains(errEventMsg, leakedKey) {
			t.Errorf("secret leaked in in-band error: err=%q event=%q", err.Error(), errEventMsg)
		}
	})

	t.Run("premature EOF without finish_reason or DONE returns error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, `{"id":"cut-1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"partial"}}]}`)
			// Close abruptly without finish_reason or [DONE].
		}))
		defer srv.Close()

		drv := NewOpenAIChatDriver()
		_, err := drv.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			ModelID:      "gpt-4o",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if err == nil {
			t.Fatalf("expected premature EOF error, got nil")
		}
		if !errors.Is(err, ErrUpstream) {
			t.Errorf("expected ErrUpstream, got %v", err)
		}
	})
}

func TestOpenAIChatContextCancelNoLeak(t *testing.T) {
	serverCanceled := make(chan struct{})
	var closeOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		oaiChatWriteSSE(w, flusher, `{"id":"hang-1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hello"}}]}`)
		// Hang until client cancels and closes connection.
		<-r.Context().Done()
		closeOnce.Do(func() { close(serverCanceled) })
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	drv := NewOpenAIChatDriver()
	start := time.Now()
	_, err := drv.StreamChat(ctx, DriverConfig{
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIChat,
		BaseURL:      srv.URL,
		ModelID:      "gpt-4o",
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "stream forever"}}}},
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventTextDelta {
			cancel()
		}
	})

	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("StreamChat took too long to cancel: %v", elapsed)
	}

	select {
	case <-serverCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("server handler did not observe connection close after context cancel")
	}
}

func TestOpenAIChatTestConnection(t *testing.T) {
	t.Run("supports tools directly", func(t *testing.T) {
		var reqCount atomic.Int32
		var sawPingTool atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			if tools, ok := body["tools"].([]any); ok && len(tools) == 1 {
				fn := tools[0].(map[string]any)["function"].(map[string]any)
				if fn["name"] == "ping" {
					sawPingTool.Store(true)
				}
			}

			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, `{"id":"probe-1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}]}`)
			oaiChatWriteSSE(w, flusher, `[DONE]`)
		}))
		defer srv.Close()

		drv := NewOpenAIChatDriver()
		res, err := drv.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			APIKey:       "sk-ok",
			ModelID:      "gpt-4o",
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("TestConnection() error: %v", err)
		}
		if !res.OK || !res.ToolCallingSupported || res.Model != "gpt-4o" || res.LatencyMS < 0 {
			t.Errorf("unexpected ConnectionTestResult: %+v", res)
		}
		if reqCount.Load() != 1 || !sawPingTool.Load() {
			t.Errorf("reqCount=%d sawPingTool=%v, want 1 and true", reqCount.Load(), sawPingTool.Load())
		}
	})

	t.Run("fallback to plain text on HTTP 400 unsupported tools", func(t *testing.T) {
		var reqCount atomic.Int32
		var secondHasTools atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)

			if n == 1 {
				if _, ok := body["tools"]; !ok {
					t.Errorf("first probe expected tools field")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"This model does not support tools / function calling","type":"invalid_request_error"}}`)
				return
			}

			if _, ok := body["tools"]; ok {
				secondHasTools.Store(true)
			}
			if _, ok := body["tool_choice"]; ok {
				secondHasTools.Store(true)
			}

			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			oaiChatWriteSSE(w, flusher, `{"id":"probe-2","model":"legacy-chat","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}]}`)
			oaiChatWriteSSE(w, flusher, `[DONE]`)
		}))
		defer srv.Close()

		drv := NewOpenAIChatDriver()
		res, err := drv.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			ModelID:      "legacy-chat",
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("TestConnection() fallback error: %v", err)
		}
		if !res.OK || res.ToolCallingSupported || res.Model != "legacy-chat" {
			t.Errorf("unexpected fallback ConnectionTestResult: %+v", res)
		}
		if reqCount.Load() != 2 || secondHasTools.Load() {
			t.Errorf("reqCount=%d secondHasTools=%v, want 2 and false", reqCount.Load(), secondHasTools.Load())
		}
	})

	t.Run("non-tools 401 error fails immediately without fallback", func(t *testing.T) {
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid api key","code":"invalid_api_key"}}`)
		}))
		defer srv.Close()

		drv := NewOpenAIChatDriver()
		_, err := drv.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIChat,
			BaseURL:      srv.URL,
			ModelID:      "gpt-4o",
			HTTPClient:   srv.Client(),
		})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if !errors.Is(err, ErrAuth) {
			t.Errorf("expected ErrAuth, got %v", err)
		}
		if reqCount.Load() != 1 {
			t.Errorf("reqCount = %d, want 1", reqCount.Load())
		}
	})
}
