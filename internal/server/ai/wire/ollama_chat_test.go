package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func ollamaFloatPtr(v float64) *float64 {
	return &v
}

func TestOllamaChatMultiFrameStreamAndRequestOptions(t *testing.T) {
	t.Parallel()

	var (
		capturedPath string
		capturedBody map[string]any
		mu           sync.Mutex
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var parsed map[string]any
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Errorf("unmarshal request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		capturedPath = r.URL.Path
		capturedBody = parsed
		mu.Unlock()

		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, _ := w.(http.Flusher)
		frames := []string{
			`{"model":"qwen3-coder","created_at":"2026-04-01T00:00:00Z","message":{"role":"assistant","content":"","thinking":"Checking disk "},"done":false}`,
			``,
			`{"model":"qwen3-coder","created_at":"2026-04-01T00:00:01Z","message":{"role":"assistant","content":"","thinking":"usage first."},"done":false}`,
			`{"model":"qwen3-coder","created_at":"2026-04-01T00:00:02Z","message":{"role":"assistant","content":"Let me inspect "},"done":false}`,
			`{"model":"qwen3-coder","created_at":"2026-04-01T00:00:03Z","message":{"role":"assistant","content":"the node."},"done":false}`,
			`{"model":"qwen3-coder","created_at":"2026-04-01T00:00:04Z","message":{"role":"assistant","content":"","tool_calls":[{"id":"tc_existing_1","function":{"name":"exec_cmd","arguments":{"node_id":"web-01","command":"df -h"}}}]},"done":false}`,
			`{"model":"qwen3-coder","created_at":"2026-04-01T00:00:05Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":128,"eval_count":42}`,
		}
		for _, frame := range frames {
			_, _ = fmt.Fprintln(w, frame)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	driver := NewOllamaChatDriver()
	if driver.WireAPI() != store.WireAPIOllamaChat {
		t.Fatalf("WireAPI() = %q, want %q", driver.WireAPI(), store.WireAPIOllamaChat)
	}

	cfg := DriverConfig{
		ProviderType:  store.ProviderTypeOllamaPro,
		WireAPI:       store.WireAPIOllamaChat,
		BaseURL:       srv.URL + "/v1", // verifies /v1 -> /api/chat normalization
		ModelID:       "default-model",
		Temperature:   ollamaFloatPtr(0.7),
		MaxTokens:     512,
		ThinkingLevel: ThinkingLevelOff,
		NumCtx:        32768,
		HTTPClient:    srv.Client(),
	}

	req := ChatRequest{
		Model:         "qwen3-coder", // overrides cfg.ModelID
		SystemPrompt:  "You are an SRE assistant.",
		Temperature:   ollamaFloatPtr(0.2), // overrides cfg.Temperature
		MaxTokens:     2048,                // overrides cfg.MaxTokens -> options.num_predict
		ThinkingLevel: ThinkingLevelHigh,   // overrides cfg.ThinkingLevel -> think: true
		Messages: []UnifiedMessage{
			{
				Role:   RoleUser,
				Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Disk is full."}},
			},
			{
				Role:   RoleSystem,
				Blocks: []ContentBlock{{Type: BlockTypeText, Text: "— 已将节点 web-01 加入本次排障 —"}},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "exec_cmd",
				Description: "Execute a shell command on a node.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"node_id": map[string]any{"type": "string"},
						"command": map[string]any{"type": "string"},
					},
				},
			},
		},
	}

	var events []StreamEvent
	resp, err := driver.StreamChat(context.Background(), cfg, req, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("StreamChat returned error: %v", err)
	}

	// Verify normalized path and request body fields.
	mu.Lock()
	gotPath := capturedPath
	gotBody := capturedBody
	mu.Unlock()

	if gotPath != "/api/chat" {
		t.Fatalf("request path = %q, want /api/chat", gotPath)
	}
	if gotBody["model"] != "qwen3-coder" {
		t.Errorf("model = %v, want qwen3-coder", gotBody["model"])
	}
	if gotBody["stream"] != true {
		t.Errorf("stream = %v, want true", gotBody["stream"])
	}
	if gotBody["think"] != true {
		t.Errorf("think = %v, want true", gotBody["think"])
	}

	opts, ok := gotBody["options"].(map[string]any)
	if !ok {
		t.Fatalf("options missing or not object: %T", gotBody["options"])
	}
	if opts["temperature"] != 0.2 {
		t.Errorf("options.temperature = %v, want 0.2", opts["temperature"])
	}
	if opts["num_predict"] != float64(2048) {
		t.Errorf("options.num_predict = %v, want 2048", opts["num_predict"])
	}
	if opts["num_ctx"] != float64(32768) {
		t.Errorf("options.num_ctx = %v, want 32768", opts["num_ctx"])
	}

	msgs, ok := gotBody["messages"].([]any)
	if !ok || len(msgs) != 3 {
		t.Fatalf("messages len = %d, want 3 (top system + user + mid system)", len(msgs))
	}
	msg0 := msgs[0].(map[string]any)
	if msg0["role"] != "system" || msg0["content"] != "You are an SRE assistant." {
		t.Errorf("messages[0] = %#v, want top-level system prompt", msg0)
	}
	msg2 := msgs[2].(map[string]any)
	if msg2["role"] != "system" || msg2["content"] != "— 已将节点 web-01 加入本次排障 —" {
		t.Errorf("messages[2] = %#v, want native mid-conversation system message", msg2)
	}

	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v, want 1 tool", gotBody["tools"])
	}
	tool0 := tools[0].(map[string]any)
	if tool0["type"] != "function" {
		t.Errorf("tools[0].type = %v, want function", tool0["type"])
	}
	fn0 := tool0["function"].(map[string]any)
	if fn0["name"] != "exec_cmd" {
		t.Errorf("tools[0].function.name = %v, want exec_cmd", fn0["name"])
	}

	// Verify assembled response blocks and usage.
	if resp.Model != "qwen3-coder" {
		t.Errorf("resp.Model = %q, want qwen3-coder", resp.Model)
	}
	if resp.StopReason != StopReasonToolUse {
		t.Errorf("resp.StopReason = %q, want %q", resp.StopReason, StopReasonToolUse)
	}
	if resp.RawStopReason != "stop" {
		t.Errorf("resp.RawStopReason = %q, want stop", resp.RawStopReason)
	}
	if resp.Usage == nil {
		t.Fatalf("resp.Usage is nil")
	}
	if resp.Usage.InputTokens != 128 || resp.Usage.OutputTokens != 42 || resp.Usage.TotalTokens != 170 {
		t.Errorf("resp.Usage = %+v, want {128, 42, 170}", resp.Usage)
	}

	if len(resp.Blocks) != 3 {
		t.Fatalf("len(resp.Blocks) = %d, want 3 (thinking, text, tool_call): %+v", len(resp.Blocks), resp.Blocks)
	}
	if resp.Blocks[0].Type != BlockTypeThinking || resp.Blocks[0].Thinking != "Checking disk usage first." {
		t.Errorf("block[0] = %+v, want thinking", resp.Blocks[0])
	}
	if resp.Blocks[1].Type != BlockTypeText || resp.Blocks[1].Text != "Let me inspect the node." {
		t.Errorf("block[1] = %+v, want text", resp.Blocks[1])
	}
	if resp.Blocks[2].Type != BlockTypeToolCall ||
		resp.Blocks[2].ToolCallID != "tc_existing_1" ||
		resp.Blocks[2].ToolName != "exec_cmd" ||
		resp.Blocks[2].Arguments != `{"node_id":"web-01","command":"df -h"}` {
		t.Errorf("block[2] = %+v, want tool_call", resp.Blocks[2])
	}

	// Verify event lifecycle sequence.
	wantSeq := []StreamEventType{
		StreamEventStart,
		StreamEventThinkingStart,
		StreamEventThinkingDelta,
		StreamEventThinkingDelta,
		StreamEventThinkingEnd,
		StreamEventTextStart,
		StreamEventTextDelta,
		StreamEventTextDelta,
		StreamEventTextEnd,
		StreamEventToolCallStart,
		StreamEventToolCallDelta,
		StreamEventToolCallEnd,
		StreamEventUsage,
		StreamEventDone,
	}
	if len(events) != len(wantSeq) {
		var gotTypes []StreamEventType
		for _, e := range events {
			gotTypes = append(gotTypes, e.Type)
		}
		t.Fatalf("event sequence = %v, want %v", gotTypes, wantSeq)
	}
	for i, wantType := range wantSeq {
		if events[i].Type != wantType {
			t.Errorf("events[%d].Type = %q, want %q", i, events[i].Type, wantType)
		}
	}
	if events[len(events)-1].StopReason != StopReasonToolUse {
		t.Errorf("done event StopReason = %q, want %q", events[len(events)-1].StopReason, StopReasonToolUse)
	}
}

func TestOllamaChatThinkOffAndLengthStopReason(t *testing.T) {
	t.Parallel()

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprintln(w, `{"model":"llama3.3","message":{"role":"assistant","content":"Truncated"},"done":false}`)
		_, _ = fmt.Fprintln(w, `{"model":"llama3.3","message":{"role":"assistant","content":""},"done":true,"done_reason":"length","prompt_eval_count":10,"eval_count":16}`)
	}))
	defer srv.Close()

	driver := NewOllamaChatDriver()
	resp, err := driver.StreamChat(context.Background(), DriverConfig{
		ProviderType:  store.ProviderTypeOllamaPro,
		WireAPI:       store.WireAPIOllamaChat,
		BaseURL:       srv.URL,
		ModelID:       "llama3.3",
		ThinkingLevel: ThinkingLevelOff,
		HTTPClient:    srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Hi"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}

	if capturedBody["think"] != false {
		t.Errorf("think = %v, want false", capturedBody["think"])
	}
	if _, hasOpts := capturedBody["options"]; hasOpts {
		t.Errorf("options should be omitted when no option is set, got %v", capturedBody["options"])
	}
	if resp.StopReason != StopReasonLength {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, StopReasonLength)
	}
}

func TestOllamaChatAuthHeadersModes(t *testing.T) {
	t.Parallel()

	t.Run("no api key omits Authorization header", func(t *testing.T) {
		t.Parallel()
		var gotHeaders http.Header
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`)
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			AuthType:     store.AuthTypeNone,
			BaseURL:      srv.URL,
			APIKey:       "   ",
			ModelID:      "qwen3-coder",
			ExtraHeaders: map[string]string{
				"X-Custom-Trace": "trace-local-1",
				"Authorization":  "Bearer should-be-removed",
				"Content-Type":   "text/plain",
			},
			HTTPClient: srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "ping"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat error: %v", err)
		}

		if authVals := gotHeaders.Values("Authorization"); len(authVals) != 0 {
			t.Errorf("Authorization header = %v, want strictly omitted", authVals)
		}
		if gotHeaders.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", gotHeaders.Get("Content-Type"))
		}
		if gotHeaders.Get("Accept") != "application/x-ndjson" {
			t.Errorf("Accept = %q, want application/x-ndjson", gotHeaders.Get("Accept"))
		}
		if gotHeaders.Get("X-Custom-Trace") != "trace-local-1" {
			t.Errorf("X-Custom-Trace = %q, want trace-local-1", gotHeaders.Get("X-Custom-Trace"))
		}
	})

	t.Run("with api key injects Bearer Authorization header", func(t *testing.T) {
		t.Parallel()
		var gotHeaders http.Header
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`)
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			AuthType:     store.AuthTypeAPIKey,
			BaseURL:      srv.URL,
			APIKey:       "ollama-cloud-secret-token",
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "ping"}}},
			},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat error: %v", err)
		}

		if got := gotHeaders.Get("Authorization"); got != "Bearer ollama-cloud-secret-token" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer ollama-cloud-secret-token")
		}
		if gotHeaders.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", gotHeaders.Get("Content-Type"))
		}
		if gotHeaders.Get("Accept") != "application/x-ndjson" {
			t.Errorf("Accept = %q, want application/x-ndjson", gotHeaders.Get("Accept"))
		}
	})
}

func TestOllamaChatArgumentsDualCompatAndSecondTurnReplay(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		turn           int
		turn2RawBody   []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		turn++
		curTurn := turn
		if curTurn == 2 {
			turn2RawBody = body
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/x-ndjson")
		if curTurn == 1 {
			// Emit 3 tool calls: JSON Object arguments, JSON String arguments, and null arguments.
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"","thinking":"Inspecting hosts"},"done":false}`)
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_obj","function":{"name":"exec_cmd","arguments":{"node_id":"web-01","command":"df -h"}}},{"id":"call_str","function":{"name":"exec_cmd","arguments":"{\"node_id\": \"web-02\", \"command\": \"free -m\"}"}},{"id":"call_null","function":{"name":"ping","arguments":null}}]},"done":false}`)
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":50,"eval_count":20}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"All nodes healthy."},"done":true,"done_reason":"stop","prompt_eval_count":90,"eval_count":10}`)
	}))
	defer srv.Close()

	driver := NewOllamaChatDriver()
	cfg := DriverConfig{
		ProviderType: store.ProviderTypeOllamaPro,
		WireAPI:      store.WireAPIOllamaChat,
		BaseURL:      srv.URL,
		ModelID:      "qwen3-coder",
		HTTPClient:   srv.Client(),
	}

	// Turn 1: receive mixed Object / String / null tool call arguments.
	resp1, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check nodes"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 1 StreamChat error: %v", err)
	}

	if len(resp1.Blocks) != 4 {
		t.Fatalf("Turn 1 len(Blocks) = %d, want 4: %+v", len(resp1.Blocks), resp1.Blocks)
	}
	if resp1.Blocks[1].Arguments != `{"node_id":"web-01","command":"df -h"}` {
		t.Errorf("JSON Object args normalized = %q", resp1.Blocks[1].Arguments)
	}
	if resp1.Blocks[2].Arguments != `{"node_id":"web-02","command":"free -m"}` {
		t.Errorf("JSON String args normalized = %q", resp1.Blocks[2].Arguments)
	}
	if resp1.Blocks[3].Arguments != `{}` {
		t.Errorf("null args normalized = %q, want {}", resp1.Blocks[3].Arguments)
	}

	// Turn 2: replay assistant history + tool_result messages (plus an invalid-args fallback check).
	assistantHistoryBlocks := append([]ContentBlock(nil), resp1.Blocks...)
	assistantHistoryBlocks = append(assistantHistoryBlocks, ContentBlock{
		Type:       BlockTypeToolCall,
		ToolCallID: "call_bad",
		ToolName:   "ping",
		Arguments:  "not-a-json-object",
	})
	originCopy := resp1.Origin
	_, err = driver.StreamChat(context.Background(), cfg, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check nodes"}}},
			{Role: RoleAssistant, Blocks: assistantHistoryBlocks, Origin: &originCopy},
			{
				Role: RoleToolResult,
				Blocks: []ContentBlock{
					{Type: BlockTypeToolResult, ToolCallID: "call_obj", ToolName: "exec_cmd", ToolResultText: "10% used"},
					{Type: BlockTypeToolResult, ToolCallID: "call_str", ToolName: "exec_cmd", ToolResultText: "2GB free"},
					{Type: BlockTypeToolResult, ToolCallID: "call_null", ToolName: "ping", ToolResultText: "pong"},
					{Type: BlockTypeToolResult, ToolCallID: "call_bad", ToolName: "ping", ToolResultText: "pong"},
				},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 2 StreamChat error: %v", err)
	}

	// Parse turn 2 raw wire payload to ensure arguments are serialized as JSON Objects (NOT strings!).
	mu.Lock()
	raw2 := append([]byte(nil), turn2RawBody...)
	mu.Unlock()

	var wireReq struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			Thinking   string `json:"thinking"`
			ToolName   string `json:"tool_name"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw2, &wireReq); err != nil {
		t.Fatalf("unmarshal turn 2 body: %v", err)
	}

	// Expect: 1 user + 1 assistant + 4 tool messages = 6 messages.
	if len(wireReq.Messages) != 6 {
		t.Fatalf("turn 2 messages len = %d, want 6", len(wireReq.Messages))
	}

	assistantMsg := wireReq.Messages[1]
	if assistantMsg.Role != "assistant" {
		t.Fatalf("messages[1].role = %q, want assistant", assistantMsg.Role)
	}
	if assistantMsg.Thinking != "Inspecting hosts" {
		t.Errorf("messages[1].thinking = %q, want %q", assistantMsg.Thinking, "Inspecting hosts")
	}
	if len(assistantMsg.ToolCalls) != 4 {
		t.Fatalf("assistant tool_calls len = %d, want 4", len(assistantMsg.ToolCalls))
	}

	for i, tc := range assistantMsg.ToolCalls {
		rawArg := strings.TrimSpace(string(tc.Function.Arguments))
		if !strings.HasPrefix(rawArg, "{") || !strings.HasSuffix(rawArg, "}") {
			t.Errorf("tool_calls[%d].function.arguments = %s, want JSON Object (not string)", i, rawArg)
		}
		var obj map[string]any
		if err := json.Unmarshal(tc.Function.Arguments, &obj); err != nil {
			t.Errorf("tool_calls[%d].function.arguments failed to unmarshal as map[string]any: %v", i, err)
		}
	}

	// Verify exact replayed object contents for the string-origin tool call and invalid fallback.
	var obj1 map[string]any
	_ = json.Unmarshal(assistantMsg.ToolCalls[1].Function.Arguments, &obj1)
	if obj1["node_id"] != "web-02" || obj1["command"] != "free -m" {
		t.Errorf("replayed tool_calls[1].arguments = %#v, want {node_id:web-02, command:free -m}", obj1)
	}
	if string(assistantMsg.ToolCalls[3].Function.Arguments) != "{}" {
		t.Errorf("replayed invalid tool_calls[3].arguments = %s, want {}", string(assistantMsg.ToolCalls[3].Function.Arguments))
	}

	// Verify tool_result serialization includes role="tool", tool_name, content, tool_call_id.
	toolMsg := wireReq.Messages[2]
	if toolMsg.Role != "tool" || toolMsg.ToolName != "exec_cmd" || toolMsg.Content != "10% used" || toolMsg.ToolCallID != "call_obj" {
		t.Errorf("messages[2] = %+v, want role=tool, tool_name=exec_cmd, content='10%% used', tool_call_id=call_obj", toolMsg)
	}
}

func TestOllamaChatSyntheticToolCallIDCrossTurnUniqueness(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		// Upstream omits tool_call.id on both tool calls.
		_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"exec_cmd","arguments":{"cmd":"ls"}}},{"function":{"name":"exec_cmd","arguments":{"cmd":"pwd"}}}]},"done":false}`)
		_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}`)
	}))
	defer srv.Close()

	driver := NewOllamaChatDriver()
	cfg := DriverConfig{
		ProviderType: store.ProviderTypeOllamaPro,
		WireAPI:      store.WireAPIOllamaChat,
		BaseURL:      srv.URL,
		ModelID:      "qwen3-coder",
		HTTPClient:   srv.Client(),
	}
	req := ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Run two tools"}}},
		},
	}

	resp1, err := driver.StreamChat(context.Background(), cfg, req, nil)
	if err != nil {
		t.Fatalf("call 1 error: %v", err)
	}
	resp2, err := driver.StreamChat(context.Background(), cfg, req, nil)
	if err != nil {
		t.Fatalf("call 2 error: %v", err)
	}

	idPattern := regexp.MustCompile(`^ocall_[0-9a-f]{8}_[0-9]+$`)
	seen := make(map[string]struct{})

	for turnIdx, resp := range []*ChatResponse{resp1, resp2} {
		if len(resp.Blocks) != 2 {
			t.Fatalf("turn %d blocks len = %d, want 2", turnIdx+1, len(resp.Blocks))
		}
		for callIdx, b := range resp.Blocks {
			if !idPattern.MatchString(b.ToolCallID) {
				t.Errorf("turn %d call %d ID = %q, does not match %s", turnIdx+1, callIdx, b.ToolCallID, idPattern.String())
			}
			wantSuffix := fmt.Sprintf("_%d", callIdx)
			if !strings.HasSuffix(b.ToolCallID, wantSuffix) {
				t.Errorf("turn %d call %d ID = %q, want suffix %q", turnIdx+1, callIdx, b.ToolCallID, wantSuffix)
			}
			if _, dup := seen[b.ToolCallID]; dup {
				t.Errorf("duplicate synthetic tool_call_id across turns: %q", b.ToolCallID)
			}
			seen[b.ToolCallID] = struct{}{}
		}
	}
	if len(seen) != 4 {
		t.Errorf("unique synthetic IDs = %d, want 4", len(seen))
	}
}

func TestOllamaChatTestConnection404ModelNotFoundAnd400Fallback(t *testing.T) {
	t.Parallel()

	t.Run("success with tools", func(t *testing.T) {
		t.Parallel()
		var gotToolsCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []any `json:"tools"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotToolsCount = len(body.Tools)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`)
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		res, err := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("TestConnection error: %v", err)
		}
		if gotToolsCount != 1 {
			t.Errorf("probe tools count = %d, want 1", gotToolsCount)
		}
		if !res.OK || !res.ToolCallingSupported || res.Model != "qwen3-coder" {
			t.Errorf("unexpected TestConnection result: %+v", res)
		}
	})

	t.Run("404 model not found gives actionable ollama pull hint and preserves APIError chain", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": "model 'qwen3-coder' not found"}`))
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		res, err := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		})
		if err == nil {
			t.Fatalf("expected error for 404 model not found, got result %+v", res)
		}

		msg := err.Error()
		if !strings.Contains(msg, "ollama pull qwen3-coder") {
			t.Errorf("error message %q missing actionable 'ollama pull qwen3-coder' hint", msg)
		}
		if !strings.Contains(msg, "未找到") {
			t.Errorf("error message %q missing Chinese actionable prompt", msg)
		}

		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("errors.As(*APIError) failed on %v", err)
		}
		if apiErr.StatusCode != http.StatusNotFound {
			t.Errorf("apiErr.StatusCode = %d, want 404", apiErr.StatusCode)
		}
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("errors.Is(err, ErrInvalidRequest) = false, want true")
		}
	})

	t.Run("400 does not support tools degrades to plain text probe", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
			sawTools []bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []any `json:"tools"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			hasTools := len(body.Tools) > 0

			mu.Lock()
			requests++
			sawTools = append(sawTools, hasTools)
			mu.Unlock()

			if hasTools {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error": "registry.ollama.ai/library/deepseek-r1:7b does not support tools"}`))
				return
			}

			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"model":"deepseek-r1:7b","message":{"role":"assistant","content":"ok"},"done":true,"done_reason":"stop"}`)
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		res, err := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "deepseek-r1:7b",
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("TestConnection fallback error: %v", err)
		}

		mu.Lock()
		gotReqs := requests
		gotSawTools := append([]bool(nil), sawTools...)
		mu.Unlock()

		if gotReqs != 2 || len(gotSawTools) != 2 || !gotSawTools[0] || gotSawTools[1] {
			t.Fatalf("expected 2 requests [with tools, without tools], got count=%d sawTools=%v", gotReqs, gotSawTools)
		}
		if !res.OK {
			t.Errorf("res.OK = false, want true")
		}
		if res.ToolCallingSupported {
			t.Errorf("res.ToolCallingSupported = true, want false")
		}
		if res.Model != "deepseek-r1:7b" {
			t.Errorf("res.Model = %q, want deepseek-r1:7b", res.Model)
		}
	})
}

func TestOllamaChatPrematureEOFInBandErrorLineLimitAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("premature EOF without done=true returns error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"partial output"},"done":false}`)
			// Close connection without emitting a done:true frame.
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		var gotErrEvent bool
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Hello"}}},
			},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				gotErrEvent = true
			}
		})
		if err == nil {
			t.Fatalf("expected error on premature EOF without done:true")
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("expected io.ErrUnexpectedEOF in error chain, got: %v", err)
		}
		if !gotErrEvent {
			t.Errorf("expected StreamEventError to be emitted on premature EOF")
		}
	})

	t.Run("in-band error frame returns APIError and emits StreamEventError", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintln(w, `{"error":"runner process has terminated: Bearer secret-token-123"}`)
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		var errEventMsg string
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Hello"}}},
			},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				errEventMsg = ev.ErrorMessage
			}
		})
		if err == nil {
			t.Fatalf("expected error on in-band error frame")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T: %v", err, err)
		}
		if strings.Contains(apiErr.Message, "secret-token-123") || strings.Contains(errEventMsg, "secret-token-123") {
			t.Errorf("secret leaked in error: apiErr=%q event=%q", apiErr.Message, errEventMsg)
		}
		if errEventMsg == "" {
			t.Errorf("expected StreamEventError to be emitted")
		}
	})

	t.Run("single line exceeding 4 MiB is rejected to prevent OOM", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			// Write > 4 MiB without any newline.
			chunk := []byte(strings.Repeat("a", 64*1024))
			written := 0
			target := ollamaDefaultMaxLineBytes + 256*1024
			for written < target {
				n, err := w.Write(chunk)
				if err != nil {
					return
				}
				written += n
			}
			_, _ = w.Write([]byte("\n"))
		}))
		defer srv.Close()

		driver := NewOllamaChatDriver()
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOllamaPro,
			WireAPI:      store.WireAPIOllamaChat,
			BaseURL:      srv.URL,
			ModelID:      "qwen3-coder",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Hello"}}},
			},
		}, nil)
		if err == nil {
			t.Fatalf("expected error when single NDJSON line exceeds 4 MiB")
		}
		if !errors.Is(err, ollamaErrLineTooLong) {
			t.Errorf("expected ollamaErrLineTooLong in error chain, got: %v", err)
		}
	})

	t.Run("context cancellation aborts stream promptly without leak", func(t *testing.T) {
		t.Parallel()
		serverDone := make(chan struct{})
		firstFrameSent := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(serverDone)
			w.Header().Set("Content-Type", "application/x-ndjson")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprintln(w, `{"model":"qwen3-coder","message":{"role":"assistant","content":"hi"},"done":false}`)
			if flusher != nil {
				flusher.Flush()
			}
			close(firstFrameSent)
			// Hold connection open until client cancels.
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		driver := NewOllamaChatDriver()
		errCh := make(chan error, 1)
		go func() {
			_, err := driver.StreamChat(ctx, DriverConfig{
				ProviderType: store.ProviderTypeOllamaPro,
				WireAPI:      store.WireAPIOllamaChat,
				BaseURL:      srv.URL,
				ModelID:      "qwen3-coder",
				HTTPClient:   srv.Client(),
			}, ChatRequest{
				Messages: []UnifiedMessage{
					{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Hello"}}},
				},
			}, nil)
			errCh <- err
		}()

		select {
		case <-firstFrameSent:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for first frame")
		}

		cancel()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatalf("expected context cancellation error, got nil")
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("expected context.Canceled in error chain, got: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("StreamChat did not return promptly after context cancellation")
		}

		select {
		case <-serverDone:
		case <-time.After(3 * time.Second):
			t.Fatal("server handler did not observe client disconnect after cancellation")
		}
	})
}
