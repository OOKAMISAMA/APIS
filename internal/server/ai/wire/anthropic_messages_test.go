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
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func anthPtrFloat64(v float64) *float64 { return &v }
func anthPtrBool(v bool) *bool          { return &v }

func anthWriteSSEEvent(w io.Writer, event, data string) {
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}

func anthCountCacheControls(v any) int {
	switch x := v.(type) {
	case map[string]any:
		count := 0
		if _, ok := x["cache_control"]; ok {
			count++
		}
		for _, val := range x {
			count += anthCountCacheControls(val)
		}
		return count
	case []any:
		count := 0
		for _, item := range x {
			count += anthCountCacheControls(item)
		}
		return count
	default:
		return 0
	}
}

func anthBasicTextStream(w http.ResponseWriter, model, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	anthWriteSSEEvent(w, "message_start", fmt.Sprintf(
		`{"type":"message_start","message":{"id":"msg_basic_1","type":"message","role":"assistant","model":%q,"content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`,
		model,
	))
	anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	anthWriteSSEEvent(w, "content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text))
	anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
	anthWriteSSEEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`)
	anthWriteSSEEvent(w, "message_stop", `{"type":"message_stop"}`)
}

func TestAnthropicMessagesWireAPIAndHeaders(t *testing.T) {
	driver := NewAnthropicMessagesDriver()
	if got := driver.WireAPI(); got != store.WireAPIAnthropicMessages {
		t.Fatalf("WireAPI() = %q, want %q", got, store.WireAPIAnthropicMessages)
	}

	var gotPath string
	var gotHeaders http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		anthBasicTextStream(w, "claude-sonnet-4-6", "ok")
	}))
	defer srv.Close()

	cfg := DriverConfig{
		ProviderType: store.ProviderTypeOpenCodeGo,
		WireAPI:      store.WireAPIAnthropicMessages,
		BaseURL:      srv.URL + "/anthropic/v1",
		APIKey:       "sk-ant-test-key",
		ModelID:      "claude-sonnet-4-6",
		ExtraHeaders: map[string]string{
			"X-Custom-Trace": "trace-42",
			"anthropic-beta": "custom-beta-1",
		},
		Compat: CompatFlags{
			AnthropicVersion:            "2024-01-01",
			InjectOpenCodeSessionHeader: true,
		},
		HTTPClient: srv.Client(),
	}

	req := ChatRequest{
		SessionID: "sess-abc-123",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}},
		},
	}

	resp, err := driver.StreamChat(context.Background(), cfg, req, nil)
	if err != nil {
		t.Fatalf("StreamChat() error = %v", err)
	}
	if resp == nil || len(resp.Blocks) != 1 || resp.Blocks[0].Text != "ok" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	if gotPath != "/anthropic/v1/messages" {
		t.Errorf("request path = %q, want /anthropic/v1/messages", gotPath)
	}
	if got := gotHeaders.Get("x-api-key"); got != "sk-ant-test-key" {
		t.Errorf("x-api-key = %q, want sk-ant-test-key", got)
	}
	if got := gotHeaders.Get("anthropic-version"); got != "2024-01-01" {
		t.Errorf("anthropic-version = %q, want 2024-01-01", got)
	}
	if got := gotHeaders.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := gotHeaders.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q, want text/event-stream", got)
	}
	if got := gotHeaders.Get("X-Custom-Trace"); got != "trace-42" {
		t.Errorf("X-Custom-Trace = %q, want trace-42", got)
	}
	if got := gotHeaders.Get("anthropic-beta"); got != "custom-beta-1" {
		t.Errorf("anthropic-beta = %q, want custom-beta-1", got)
	}
	if got := gotHeaders.Get("x-opencode-session"); got != "sess-abc-123" {
		t.Errorf("x-opencode-session = %q, want sess-abc-123", got)
	}
}

func TestAnthropicMessagesThinkingAndSameOriginReplay(t *testing.T) {
	driver := NewAnthropicMessagesDriver()

	var mu sync.Mutex
	turn := 0
	var turn2Body map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		mu.Lock()
		turn++
		curTurn := turn
		mu.Unlock()

		if curTurn == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			anthWriteSSEEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_turn1","type":"message","role":"assistant","model":"claude-sonnet-4-6-20260205","content":[],"usage":{"input_tokens":50,"output_tokens":1}}}`)
			anthWriteSSEEvent(w, "ping", `{"type":"ping"}`)
			// Block 0: thinking with signature_delta split across chunks.
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Step 1: "}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"check nginx"}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part_A_"}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part_B"}}`)
			anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			// Block 1: redacted_thinking.
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"ENC_OPAQUE_BLOB_=="}}`)
			anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
			// Block 2: text.
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Nginx is healthy."}}`)
			anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":2}`)
			anthWriteSSEEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":32}}`)
			anthWriteSSEEvent(w, "message_stop", `{"type":"message_stop"}`)
			return
		}

		var decoded map[string]any
		if err := json.Unmarshal(rawBody, &decoded); err != nil {
			t.Errorf("unmarshal turn 2 body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		turn2Body = decoded
		mu.Unlock()

		anthBasicTextStream(w, "claude-sonnet-4-6", "Done.")
	}))
	defer srv.Close()

	cfg := DriverConfig{
		ProviderType:  store.ProviderTypeClaude,
		WireAPI:       store.WireAPIAnthropicMessages,
		BaseURL:       srv.URL,
		APIKey:        "sk-ant-replay",
		ModelID:       "claude-sonnet-4-6",
		ThinkingLevel: ThinkingLevelHigh,
		HTTPClient:    srv.Client(),
	}

	var events []StreamEvent
	turn1Resp, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		SystemPrompt: "You are an SRE assistant.",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check nginx"}}},
		},
	}, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("Turn 1 StreamChat() error = %v", err)
	}

	// Verify assembled Turn 1 response blocks.
	if len(turn1Resp.Blocks) != 3 {
		t.Fatalf("Turn 1 blocks len = %d, want 3: %+v", len(turn1Resp.Blocks), turn1Resp.Blocks)
	}
	b0 := turn1Resp.Blocks[0]
	if b0.Type != BlockTypeThinking || b0.Redacted || b0.Thinking != "Step 1: check nginx" || b0.ThinkingSignature != "sig_part_A_sig_part_B" {
		t.Fatalf("block 0 mismatch: %+v", b0)
	}
	b1 := turn1Resp.Blocks[1]
	if b1.Type != BlockTypeThinking || !b1.Redacted || b1.ThinkingSignature != "ENC_OPAQUE_BLOB_==" {
		t.Fatalf("block 1 mismatch: %+v", b1)
	}
	b2 := turn1Resp.Blocks[2]
	if b2.Type != BlockTypeText || b2.Text != "Nginx is healthy." {
		t.Fatalf("block 2 mismatch: %+v", b2)
	}
	if turn1Resp.StopReason != StopReasonStop || turn1Resp.RawStopReason != "end_turn" {
		t.Fatalf("stop reason = (%q, %q), want (stop, end_turn)", turn1Resp.StopReason, turn1Resp.RawStopReason)
	}
	if turn1Resp.Origin.ModelID != "claude-sonnet-4-6" || turn1Resp.Origin.WireAPI != store.WireAPIAnthropicMessages {
		t.Fatalf("origin mismatch: %+v", turn1Resp.Origin)
	}

	// Verify key lifecycle events were emitted in order.
	wantTypes := []StreamEventType{
		StreamEventStart,
		StreamEventThinkingStart,
		StreamEventThinkingDelta,
		StreamEventThinkingDelta,
		StreamEventThinkingEnd,
		StreamEventThinkingStart,
		StreamEventThinkingEnd,
		StreamEventTextStart,
		StreamEventTextDelta,
		StreamEventTextEnd,
		StreamEventUsage,
		StreamEventDone,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("emitted %d events, want %d: %+v", len(events), len(wantTypes), events)
	}
	for i, wt := range wantTypes {
		if events[i].Type != wt {
			t.Errorf("event[%d].Type = %q, want %q", i, events[i].Type, wt)
		}
	}

	// Turn 2: replay Turn 1 same-origin assistant message + an unsigned thinking block + a cross-origin thinking block.
	originCopy := turn1Resp.Origin
	turn2Messages := []UnifiedMessage{
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check nginx"}}},
		{
			Role:   RoleAssistant,
			Origin: &originCopy,
			Blocks: append(append([]ContentBlock(nil), turn1Resp.Blocks...), ContentBlock{
				Type:              BlockTypeThinking,
				Thinking:          "unsigned thought that must be skipped",
				ThinkingSignature: "",
			}),
		},
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "What about disk?"}}},
		{
			Role: RoleAssistant,
			Origin: &MessageOrigin{
				ProviderType: store.ProviderTypeGemini,
				WireAPI:      store.WireAPIGeminiGenerate,
				ModelID:      "gemini-2.5-pro",
			},
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "foreign thought", ThinkingSignature: "foreign_sig"},
				{Type: BlockTypeText, Text: "Disk is fine."},
			},
		},
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Summary please"}}},
	}

	if _, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		Messages: turn2Messages,
	}, nil); err != nil {
		t.Fatalf("Turn 2 StreamChat() error = %v", err)
	}

	mu.Lock()
	body := turn2Body
	mu.Unlock()

	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) != 5 {
		t.Fatalf("turn 2 messages len = %d, want 5: %#v", len(msgs), body["messages"])
	}

	// Inspect Turn 1 assistant message replayed at index 1.
	asst1 := msgs[1].(map[string]any)
	content1 := asst1["content"].([]any)
	if len(content1) != 3 {
		t.Fatalf("asst1 content len = %d, want 3 (unsigned thinking must be omitted): %#v", len(content1), content1)
	}

	c0 := content1[0].(map[string]any)
	if c0["type"] != "thinking" || c0["thinking"] != "Step 1: check nginx" || c0["signature"] != "sig_part_A_sig_part_B" {
		t.Errorf("replayed thinking block mismatch: %#v", c0)
	}
	c1 := content1[1].(map[string]any)
	if c1["type"] != "redacted_thinking" || c1["data"] != "ENC_OPAQUE_BLOB_==" {
		t.Errorf("replayed redacted_thinking block mismatch: %#v", c1)
	}
	c2 := content1[2].(map[string]any)
	if c2["type"] != "text" || c2["text"] != "Nginx is healthy." {
		t.Errorf("replayed text block mismatch: %#v", c2)
	}

	// Inspect cross-origin assistant message at index 3: foreign thinking must be stripped.
	asst2 := msgs[3].(map[string]any)
	content2 := asst2["content"].([]any)
	if len(content2) != 1 {
		t.Fatalf("cross-origin assistant content len = %d, want 1: %#v", len(content2), content2)
	}
	if content2[0].(map[string]any)["type"] != "text" {
		t.Errorf("cross-origin block type = %v, want text", content2[0])
	}
}

func TestAnthropicMessagesParallelToolUseAndStrictAlternatingMessages(t *testing.T) {
	driver := NewAnthropicMessagesDriver()

	var mu sync.Mutex
	turn := 0
	var turn2Body map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)

		mu.Lock()
		turn++
		curTurn := turn
		mu.Unlock()

		if curTurn == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			anthWriteSSEEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_tools","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":80,"output_tokens":1}}}`)
			// Tool 0 with chunked input_json_delta
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01","name":"exec_command","input":{}}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"node_id\":\"web-01\","}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"cmd\":\"uptime\"}"}}`)
			anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			// Tool 1 with empty input -> fallback "{}"
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_02","name":"list_nodes","input":{}}}`)
			anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":1}`)
			anthWriteSSEEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}`)
			anthWriteSSEEvent(w, "message_stop", `{"type":"message_stop"}`)
			return
		}

		var decoded map[string]any
		_ = json.Unmarshal(rawBody, &decoded)
		mu.Lock()
		turn2Body = decoded
		mu.Unlock()

		anthBasicTextStream(w, "claude-sonnet-4-6", "All checked.")
	}))
	defer srv.Close()

	cfg := DriverConfig{
		ProviderType: store.ProviderTypeClaude,
		WireAPI:      store.WireAPIAnthropicMessages,
		BaseURL:      srv.URL,
		APIKey:       "sk-ant-tools",
		ModelID:      "claude-sonnet-4-6",
		HTTPClient:   srv.Client(),
	}

	var toolEndEvents []StreamEvent
	turn1Resp, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check cluster"}}},
		},
		Tools: []ToolDefinition{
			{
				Name:        "exec_command",
				Description: "Run shell command on node",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"node_id": map[string]any{"type": "string"},
						"cmd":     map[string]any{"type": "string"},
					},
				},
			},
			{
				Name:        "list_nodes",
				Description: "List nodes",
				Parameters:  nil, // should default to {"type":"object","properties":{}}
			},
		},
		ToolChoice: "auto",
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventToolCallEnd {
			toolEndEvents = append(toolEndEvents, ev)
		}
	})
	if err != nil {
		t.Fatalf("Turn 1 StreamChat() error = %v", err)
	}

	if turn1Resp.StopReason != StopReasonToolUse {
		t.Fatalf("StopReason = %q, want tool_use", turn1Resp.StopReason)
	}
	if len(turn1Resp.Blocks) != 2 {
		t.Fatalf("Blocks len = %d, want 2", len(turn1Resp.Blocks))
	}
	if turn1Resp.Blocks[0].ToolCallID != "toolu_01" || turn1Resp.Blocks[0].Arguments != `{"node_id":"web-01","cmd":"uptime"}` {
		t.Errorf("tool 0 mismatch: %+v", turn1Resp.Blocks[0])
	}
	if turn1Resp.Blocks[1].ToolCallID != "toolu_02" || turn1Resp.Blocks[1].Arguments != `{}` {
		t.Errorf("tool 1 mismatch: %+v", turn1Resp.Blocks[1])
	}
	if len(toolEndEvents) != 2 || toolEndEvents[0].ToolCall == nil || toolEndEvents[1].ToolCall == nil {
		t.Fatalf("expected 2 StreamEventToolCallEnd with ToolCall payload, got %+v", toolEndEvents)
	}

	// Turn 2: send two consecutive RoleToolResult messages + mid-conversation RoleSystem + RoleUser.
	originCopy := turn1Resp.Origin
	_, err = driver.StreamChat(context.Background(), cfg, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check cluster"}}},
			{Role: RoleAssistant, Origin: &originCopy, Blocks: turn1Resp.Blocks},
			{Role: RoleToolResult, Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "toolu_01", ToolResultText: "load average: 0.10", IsError: false}}},
			{Role: RoleToolResult, Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "toolu_02", ToolResultText: "node unreachable", IsError: true}}},
			{Role: RoleSystem, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "— 已将节点 web-02 加入本次排障 —"}}},
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Continue with web-02"}}},
		},
		Tools: []ToolDefinition{
			{Name: "list_nodes", Description: "List nodes", Parameters: nil},
		},
		ToolChoice: "any",
	}, nil)
	if err != nil {
		t.Fatalf("Turn 2 StreamChat() error = %v", err)
	}

	mu.Lock()
	body := turn2Body
	mu.Unlock()

	// Verify tool schema default & tool_choice.
	tools := body["tools"].([]any)
	t0 := tools[0].(map[string]any)
	schema := t0["input_schema"].(map[string]any)
	if schema["type"] != "object" {
		t.Errorf("default input_schema.type = %v, want object", schema["type"])
	}
	tc := body["tool_choice"].(map[string]any)
	if tc["type"] != "any" {
		t.Errorf("tool_choice.type = %v, want any", tc["type"])
	}

	// Verify strictly alternating user -> assistant -> user roles.
	msgs := body["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("merged messages len = %d, want 3 (strict user/assistant/user): %#v", len(msgs), msgs)
	}
	wantRoles := []string{"user", "assistant", "user"}
	for i, wr := range wantRoles {
		if gotRole := msgs[i].(map[string]any)["role"]; gotRole != wr {
			t.Errorf("messages[%d].role = %v, want %q", i, gotRole, wr)
		}
	}

	// Inspect merged final user turn blocks.
	finalUserContent := msgs[2].(map[string]any)["content"].([]any)
	if len(finalUserContent) != 4 {
		t.Fatalf("final user content len = %d, want 4: %#v", len(finalUserContent), finalUserContent)
	}
	tr0 := finalUserContent[0].(map[string]any)
	if tr0["type"] != "tool_result" || tr0["tool_use_id"] != "toolu_01" || tr0["content"] != "load average: 0.10" || tr0["is_error"] != false {
		t.Errorf("tool_result 0 mismatch: %#v", tr0)
	}
	tr1 := finalUserContent[1].(map[string]any)
	if tr1["type"] != "tool_result" || tr1["tool_use_id"] != "toolu_02" || tr1["content"] != "node unreachable" || tr1["is_error"] != true {
		t.Errorf("tool_result 1 mismatch: %#v", tr1)
	}
	sysConverted := finalUserContent[2].(map[string]any)
	if sysConverted["type"] != "text" || !strings.HasPrefix(sysConverted["text"].(string), SystemContextUpdatePrefix) {
		t.Errorf("mid-conversation system conversion mismatch: %#v", sysConverted)
	}
	userFollowup := finalUserContent[3].(map[string]any)
	if userFollowup["type"] != "text" || userFollowup["text"] != "Continue with web-02" {
		t.Errorf("user follow-up block mismatch: %#v", userFollowup)
	}
}

func TestAnthropicMessagesThinkingModesAndTemperatureOmission(t *testing.T) {
	driver := NewAnthropicMessagesDriver()

	t.Run("adaptive_4_6_omits_temperature", func(t *testing.T) {
		var capturedBody map[string]any
		var capturedHeaders http.Header

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedHeaders = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-opus-4-6", "ok")
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType:  store.ProviderTypeClaude,
			WireAPI:       store.WireAPIAnthropicMessages,
			BaseURL:       srv.URL,
			APIKey:        "sk-ant-key",
			ModelID:       "claude-opus-4-6",
			Temperature:   anthPtrFloat64(0.7),
			ThinkingLevel: ThinkingLevelHigh,
			HTTPClient:    srv.Client(),
		}

		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			Temperature: anthPtrFloat64(0.9), // must STILL be omitted!
			Messages:    []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "analyze"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		if _, hasTemp := capturedBody["temperature"]; hasTemp {
			t.Fatalf("temperature MUST be omitted when adaptive thinking is enabled, got body: %#v", capturedBody)
		}
		thinking, ok := capturedBody["thinking"].(map[string]any)
		if !ok || thinking["type"] != "adaptive" || thinking["display"] != "summarized" {
			t.Fatalf("unexpected thinking config: %#v", capturedBody["thinking"])
		}
		outCfg, ok := capturedBody["output_config"].(map[string]any)
		if !ok || outCfg["effort"] != "high" {
			t.Fatalf("unexpected output_config: %#v", capturedBody["output_config"])
		}
		if beta := capturedHeaders.Get("anthropic-beta"); strings.Contains(beta, anthInterleavedThinkingBeta) {
			t.Errorf("adaptive mode should not force interleaved beta header, got %q", beta)
		}
	})

	t.Run("budgeted_explicit_and_interleaved_beta_merge_omits_temperature", func(t *testing.T) {
		var capturedBody map[string]any
		var capturedHeaders http.Header

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedHeaders = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-3-7-sonnet-20250219", "ok")
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			WireAPI:      store.WireAPIAnthropicMessages,
			BaseURL:      srv.URL,
			APIKey:       "sk-ant-key",
			ModelID:      "claude-3-7-sonnet-20250219",
			Temperature:  anthPtrFloat64(0.5),
			MaxTokens:    4096,
			ExtraHeaders: map[string]string{
				"anthropic-beta": "prompt-caching-2024-07-31, interleaved-thinking-2025-05-14",
			},
			Compat: CompatFlags{
				AnthropicInterleavedThinking: true,
			},
			HTTPClient: srv.Client(),
		}

		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			ThinkingBudget: 6000,
			Messages:       []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "debug"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		if _, hasTemp := capturedBody["temperature"]; hasTemp {
			t.Fatalf("temperature MUST be omitted when budgeted thinking is enabled")
		}
		if _, hasOut := capturedBody["output_config"]; hasOut {
			t.Fatalf("output_config should not be sent in budgeted thinking mode")
		}
		thinking := capturedBody["thinking"].(map[string]any)
		if thinking["type"] != "enabled" || int(thinking["budget_tokens"].(float64)) != 6000 {
			t.Fatalf("unexpected budgeted thinking config: %#v", thinking)
		}
		if gotMax := int(capturedBody["max_tokens"].(float64)); gotMax != 6000+anthBudgetHeadroomTokens {
			t.Fatalf("max_tokens = %d, want auto-bumped %d", gotMax, 6000+anthBudgetHeadroomTokens)
		}
		if gotBeta := capturedHeaders.Get("anthropic-beta"); gotBeta != "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14" {
			t.Fatalf("anthropic-beta = %q, want deduplicated merged header", gotBeta)
		}
	})

	t.Run("non_4_6_level_maps_to_budget_and_beta", func(t *testing.T) {
		var capturedBody map[string]any
		var capturedHeaders http.Header

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedHeaders = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-sonnet-4-5-20250929", "ok")
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType:  store.ProviderTypeClaude,
			WireAPI:       store.WireAPIAnthropicMessages,
			BaseURL:       srv.URL,
			APIKey:        "sk-ant-key",
			ModelID:       "claude-sonnet-4-5-20250929",
			Temperature:   anthPtrFloat64(0.3),
			ThinkingLevel: ThinkingLevelHigh,
			HTTPClient:    srv.Client(),
		}

		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "plan"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		if _, hasTemp := capturedBody["temperature"]; hasTemp {
			t.Fatalf("temperature MUST be omitted")
		}
		thinking := capturedBody["thinking"].(map[string]any)
		if thinking["type"] != "enabled" || int(thinking["budget_tokens"].(float64)) != 8192 {
			t.Fatalf("unexpected thinking: %#v", thinking)
		}
		if gotMax := int(capturedBody["max_tokens"].(float64)); gotMax <= 8192 {
			t.Fatalf("max_tokens = %d, must be > budget_tokens (8192)", gotMax)
		}
		if gotBeta := capturedHeaders.Get("anthropic-beta"); gotBeta != anthInterleavedThinkingBeta {
			t.Fatalf("anthropic-beta = %q, want %q", gotBeta, anthInterleavedThinkingBeta)
		}
	})

	t.Run("thinking_off_preserves_temperature", func(t *testing.T) {
		var capturedBody map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-sonnet-4-6", "ok")
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType:  store.ProviderTypeClaude,
			WireAPI:       store.WireAPIAnthropicMessages,
			BaseURL:       srv.URL,
			APIKey:        "sk-ant-key",
			ModelID:       "claude-sonnet-4-6",
			Temperature:   anthPtrFloat64(0.25),
			ThinkingLevel: ThinkingLevelHigh, // overridden by req ThinkingLevelOff
			HTTPClient:    srv.Client(),
		}

		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			ThinkingLevel: ThinkingLevelOff,
			Messages:      []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hello"}}}},
		}, nil)
		if err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		temp, hasTemp := capturedBody["temperature"].(float64)
		if !hasTemp || temp != 0.25 {
			t.Fatalf("temperature = (%v, %v), want 0.25 when thinking is off", temp, hasTemp)
		}
		if _, hasThinking := capturedBody["thinking"]; hasThinking {
			t.Fatalf("thinking should be omitted when off")
		}
		if _, hasOut := capturedBody["output_config"]; hasOut {
			t.Fatalf("output_config should be omitted when off")
		}
	})
}

func TestAnthropicMessagesPromptCachingBreakpoints(t *testing.T) {
	driver := NewAnthropicMessagesDriver()

	buildMultiTurnReq := func() ChatRequest {
		return ChatRequest{
			SystemPrompt: "You are APIS ops assistant.",
			Tools: []ToolDefinition{
				{Name: "tool_a", Description: "first"},
				{Name: "tool_b", Description: "second"},
			},
			Messages: []UnifiedMessage{
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Historical question 1"}}},
				{Role: RoleAssistant, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Historical answer 1"}}},
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Historical question 2"}}},
				{Role: RoleAssistant, Blocks: []ContentBlock{{Type: BlockTypeToolCall, ToolCallID: "toolu_1", ToolName: "tool_a", Arguments: `{"a":1}`}}},
				{Role: RoleToolResult, Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "toolu_1", ToolResultText: "ok output", IsError: false}}},
				{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Final user prompt"}}},
			},
		}
	}

	t.Run("enabled_default_places_exact_3_breakpoints", func(t *testing.T) {
		var capturedBody map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-sonnet-4-6", "ok")
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			WireAPI:      store.WireAPIAnthropicMessages,
			BaseURL:      srv.URL,
			APIKey:       "sk-ant-cache",
			ModelID:      "claude-sonnet-4-6",
			Compat: CompatFlags{
				MaxCacheControlBreakpoints: 99, // must clamp to <= 3
			},
			HTTPClient: srv.Client(),
		}

		if _, err := driver.StreamChat(context.Background(), cfg, buildMultiTurnReq(), nil); err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		total := anthCountCacheControls(capturedBody)
		if total != 3 {
			t.Fatalf("total cache_control breakpoints = %d, want 3 (<= 3): %#v", total, capturedBody)
		}

		// 1. system last block
		sysBlocks := capturedBody["system"].([]any)
		if _, ok := sysBlocks[len(sysBlocks)-1].(map[string]any)["cache_control"]; !ok {
			t.Errorf("expected cache_control on system last block")
		}

		// 2. tools last item only
		tools := capturedBody["tools"].([]any)
		if _, ok := tools[0].(map[string]any)["cache_control"]; ok {
			t.Errorf("tools[0] should not have cache_control")
		}
		if _, ok := tools[1].(map[string]any)["cache_control"]; !ok {
			t.Errorf("expected cache_control on tools[last]")
		}

		// 3. last user message's last block only; zero breakpoints on historical messages
		msgs := capturedBody["messages"].([]any)
		for i := 0; i < len(msgs)-1; i++ {
			if cnt := anthCountCacheControls(msgs[i]); cnt != 0 {
				t.Errorf("historical messages[%d] must have 0 cache_control breakpoints, got %d", i, cnt)
			}
		}
		lastMsgContent := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
		if _, ok := lastMsgContent[0].(map[string]any)["cache_control"]; ok {
			t.Errorf("last user message non-final block should not have cache_control")
		}
		cc, ok := lastMsgContent[len(lastMsgContent)-1].(map[string]any)["cache_control"].(map[string]any)
		if !ok || cc["type"] != "ephemeral" {
			t.Errorf("expected ephemeral cache_control on last user message's last block, got %#v", lastMsgContent[len(lastMsgContent)-1])
		}
	})

	t.Run("disabled_places_zero_breakpoints", func(t *testing.T) {
		var capturedBody map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-sonnet-4-6", "ok")
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType:  store.ProviderTypeClaude,
			WireAPI:       store.WireAPIAnthropicMessages,
			BaseURL:       srv.URL,
			APIKey:        "sk-ant-nocache",
			ModelID:       "claude-sonnet-4-6",
			PromptCaching: anthPtrBool(false),
			HTTPClient:    srv.Client(),
		}

		if _, err := driver.StreamChat(context.Background(), cfg, buildMultiTurnReq(), nil); err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		if total := anthCountCacheControls(capturedBody); total != 0 {
			t.Fatalf("total cache_control breakpoints = %d, want 0 when PromptCaching=false", total)
		}
	})
}

func TestAnthropicMessagesErrorsTruncationUsageCancelAndTestConnection(t *testing.T) {
	driver := NewAnthropicMessagesDriver()

	t.Run("missing_message_stop_returns_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			anthWriteSSEEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_trunc","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`)
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			anthWriteSSEEvent(w, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`)
			// Deliberately close connection without message_stop!
		}))
		defer srv.Close()

		var sawErrEvent bool
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			BaseURL:      srv.URL,
			APIKey:       "sk-ant-key",
			ModelID:      "claude-sonnet-4-6",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				sawErrEvent = true
			}
		})

		if err == nil {
			t.Fatalf("expected error on truncated stream without message_stop")
		}
		if !errors.Is(err, ErrUpstream) {
			t.Errorf("expected ErrUpstream, got %v", err)
		}
		if !sawErrEvent {
			t.Errorf("expected StreamEventError callback")
		}
	})

	t.Run("sse_error_event_returns_classified_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			anthWriteSSEEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_err","model":"claude-sonnet-4-6"}}`)
			anthWriteSSEEvent(w, "error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded while using key sk-ant-api03-secret1234567890"}}`)
		}))
		defer srv.Close()

		var errEventMsg string
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			BaseURL:      srv.URL,
			APIKey:       "sk-ant-key",
			ModelID:      "claude-sonnet-4-6",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				errEventMsg = ev.ErrorMessage
			}
		})

		if err == nil {
			t.Fatalf("expected error on SSE error event")
		}
		if !errors.Is(err, ErrUpstream) {
			t.Errorf("expected ErrUpstream for overloaded_error, got %v", err)
		}
		if strings.Contains(err.Error(), "secret1234567890") || strings.Contains(errEventMsg, "secret1234567890") {
			t.Errorf("secret leaked in error message: err=%q event=%q", err.Error(), errEventMsg)
		}
	})

	t.Run("http_401_429_529_redacted_errors", func(t *testing.T) {
		cases := []struct {
			name       string
			statusCode int
			body       string
			wantErr    error
		}{
			{
				name:       "401_auth",
				statusCode: http.StatusUnauthorized,
				body:       `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key sk-ant-api03-leakedtoken99999999"}}`,
				wantErr:    ErrAuth,
			},
			{
				name:       "429_rate_limit",
				statusCode: http.StatusTooManyRequests,
				body:       `{"type":"error","error":{"type":"rate_limit_error","message":"rate limit exceeded for Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig"}}`,
				wantErr:    ErrRateLimit,
			},
			{
				name:       "529_overloaded",
				statusCode: 529,
				body:       `{"type":"error","error":{"type":"overloaded_error","message":"Anthropic API is temporarily overloaded"}}`,
				wantErr:    ErrUpstream,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				_, err := driver.StreamChat(context.Background(), DriverConfig{
					ProviderType: store.ProviderTypeClaude,
					BaseURL:      srv.URL,
					APIKey:       "sk-ant-key",
					ModelID:      "claude-sonnet-4-6",
					HTTPClient:   srv.Client(),
				}, ChatRequest{
					Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				}, nil)

				if err == nil {
					t.Fatalf("expected error for status %d", tc.statusCode)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("status %d: got err %v, want %v", tc.statusCode, err, tc.wantErr)
				}
				if strings.Contains(err.Error(), "leakedtoken99999999") || strings.Contains(err.Error(), "eyJhbGciOiJIUzI1NiJ9") {
					t.Errorf("secret leaked in redacted error: %q", err.Error())
				}
			})
		}
	})

	t.Run("usage_incremental_merge", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			anthWriteSSEEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_u1","model":"claude-sonnet-4-6","usage":{"input_tokens":120,"cache_read_input_tokens":300,"cache_creation_input_tokens":50,"output_tokens":2}}}`)
			anthWriteSSEEvent(w, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Hi"}}`)
			anthWriteSSEEvent(w, "content_block_stop", `{"type":"content_block_stop","index":0}`)
			anthWriteSSEEvent(w, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":48}}`)
			anthWriteSSEEvent(w, "message_stop", `{"type":"message_stop"}`)
		}))
		defer srv.Close()

		var usageEvent *TokenUsage
		resp, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			BaseURL:      srv.URL,
			APIKey:       "sk-ant-key",
			ModelID:      "claude-sonnet-4-6",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventUsage && ev.Usage != nil {
				u := *ev.Usage
				usageEvent = &u
			}
		})
		if err != nil {
			t.Fatalf("StreamChat() error = %v", err)
		}

		want := TokenUsage{
			InputTokens:      120,
			OutputTokens:     48,
			CacheReadTokens:  300,
			CacheWriteTokens: 50,
			TotalTokens:      518,
		}
		if resp.Usage == nil || *resp.Usage != want {
			t.Fatalf("resp.Usage = %+v, want %+v", resp.Usage, want)
		}
		if usageEvent == nil || *usageEvent != want {
			t.Fatalf("StreamEventUsage = %+v, want %+v", usageEvent, want)
		}
	})

	t.Run("context_cancellation_unblocks_cleanly", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			anthWriteSSEEvent(w, "message_start", `{"type":"message_start","message":{"id":"msg_cancel","model":"claude-sonnet-4-6"}}`)
			if flusher != nil {
				flusher.Flush()
			}
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := driver.StreamChat(ctx, DriverConfig{
				ProviderType: store.ProviderTypeClaude,
				BaseURL:      srv.URL,
				APIKey:       "sk-ant-key",
				ModelID:      "claude-sonnet-4-6",
				HTTPClient:   srv.Client(),
			}, ChatRequest{
				Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "wait"}}}},
			}, nil)
			errCh <- err
		}()

		<-started
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("StreamChat did not return promptly after context cancel")
		}
	})

	t.Run("test_connection_probe_success_and_failure", func(t *testing.T) {
		var capturedBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			anthBasicTextStream(w, "claude-sonnet-4-6", "pong")
		}))
		defer srv.Close()

		res, err := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType:  store.ProviderTypeClaude,
			BaseURL:       srv.URL,
			APIKey:        "sk-ant-key",
			ModelID:       "claude-sonnet-4-6",
			ThinkingLevel: ThinkingLevelHigh, // TestConnection must disable thinking
			HTTPClient:    srv.Client(),
		})
		if err != nil {
			t.Fatalf("TestConnection() error = %v", err)
		}
		if !res.OK || !res.ToolCallingSupported || res.Model != "claude-sonnet-4-6" {
			t.Fatalf("unexpected TestConnection result: %+v", res)
		}
		if gotMax := int(capturedBody["max_tokens"].(float64)); gotMax != anthTestConnectionMaxTokens {
			t.Errorf("probe max_tokens = %d, want %d", gotMax, anthTestConnectionMaxTokens)
		}
		if _, hasThinking := capturedBody["thinking"]; hasThinking {
			t.Errorf("probe should disable thinking, got %#v", capturedBody["thinking"])
		}
		tools, ok := capturedBody["tools"].([]any)
		if !ok || len(tools) != 1 || tools[0].(map[string]any)["name"] != "ping" {
			t.Errorf("probe should include ping tool, got %#v", capturedBody["tools"])
		}

		// Failure probe (401).
		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`))
		}))
		defer failSrv.Close()

		failRes, failErr := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeClaude,
			BaseURL:      failSrv.URL,
			APIKey:       "sk-bad",
			ModelID:      "claude-sonnet-4-6",
			HTTPClient:   failSrv.Client(),
		})
		if failErr == nil || !errors.Is(failErr, ErrAuth) {
			t.Fatalf("expected ErrAuth on failed TestConnection, got %v", failErr)
		}
		if failRes == nil || failRes.OK || failRes.ToolCallingSupported {
			t.Fatalf("expected OK=false on failed TestConnection, got %+v", failRes)
		}
	})
}
