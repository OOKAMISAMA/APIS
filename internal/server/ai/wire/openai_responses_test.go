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
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func oaiRespTestBoolPtr(v bool) *bool {
	return &v
}

func oaiRespTestFloatPtr(v float64) *float64 {
	return &v
}

func oaiRespTestWriteSSE(w io.Writer, event, data string) {
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	for _, line := range strings.Split(data, "\n") {
		_, _ = fmt.Fprintf(w, "data: %s\n", line)
	}
	_, _ = fmt.Fprint(w, "\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestOpenAIResponsesStandardSSEStateMachine(t *testing.T) {
	var capturedPath string
	var capturedHeaders http.Header
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedHeaders = r.Header.Clone()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Errorf("unmarshal request body: %v", err)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_std_1","model":"gpt-5.4-2026-01-01"}}`)
		oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`)
		oaiRespTestWriteSSE(w, "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_1","delta":"Checking CPU load"}`)
		oaiRespTestWriteSSE(w, "response.reasoning_summary_part.done", `{"type":"response.reasoning_summary_part.done","output_index":0,"item_id":"rs_1"}`)
		oaiRespTestWriteSSE(w, "response.reasoning_text.delta", `{"type":"response.reasoning_text.delta","output_index":0,"item_id":"rs_1","delta":"Need uptime command"}`)
		oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"enc_rs_1","summary":[{"type":"summary_text","text":"Checking CPU load"}]}}`)

		oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[]}}`)
		oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"Let me inspect "}`)
		oaiRespTestWriteSSE(w, "response.refusal.delta", `{"type":"response.refusal.delta","output_index":1,"item_id":"msg_1","delta":"node-01."}`)
		oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"Let me inspect node-01."}]}}`)

		oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_item_1","type":"function_call","call_id":"call_abc","name":"execute_command","arguments":""}}`)
		oaiRespTestWriteSSE(w, "response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_item_1","delta":"{\"node_id\":\"n1\","}`)
		oaiRespTestWriteSSE(w, "response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_item_1","arguments":"{\"node_id\":\"n1\",\"cmd\":\"uptime\"}"}`)
		oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_item_1","type":"function_call","call_id":"call_abc","name":"execute_command","arguments":"{\"node_id\":\"n1\",\"cmd\":\"uptime\"}","status":"completed"}}`)

		oaiRespTestWriteSSE(w, "response.completed", `{
			"type":"response.completed",
			"response":{
				"id":"resp_std_1",
				"model":"gpt-5.4-2026-01-01",
				"status":"completed",
				"usage":{
					"input_tokens":1200,
					"output_tokens":300,
					"total_tokens":1500,
					"input_tokens_details":{"cached_tokens":400},
					"output_tokens_details":{"reasoning_tokens":110}
				}
			}
		}`)
	}))
	defer srv.Close()

	driver := NewOpenAIResponsesDriver()
	if driver.WireAPI() != store.WireAPIOpenAIResponses {
		t.Fatalf("expected wire api %q, got %q", store.WireAPIOpenAIResponses, driver.WireAPI())
	}

	cfg := DriverConfig{
		ProviderType:     store.ProviderTypeOpenAI,
		WireAPI:          store.WireAPIOpenAIResponses,
		BaseURL:          srv.URL + "/v1",
		APIKey:           "sk-test-key",
		ModelID:          "gpt-5.4",
		MaxTokens:        8, // below 16 -> clamped to 16
		ThinkingLevel:    ThinkingLevelHigh,
		ReasoningSummary: "concise",
		ExtraHeaders:     map[string]string{"X-Custom-Trace": "trace-42"},
		Compat: CompatFlags{
			SupportsDeveloperRole:       true,
			InjectOpenCodeSessionHeader: true,
		},
		HTTPClient: srv.Client(),
	}

	req := ChatRequest{
		SessionID:    "sess-std-001",
		SystemPrompt: "You are APIS ops assistant.",
		Messages: []UnifiedMessage{
			{
				Role:   RoleUser,
				Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check CPU load"}},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "execute_command",
				Description: "Run shell command",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
			},
		},
		ToolChoice: "any",
	}

	var events []StreamEvent
	resp, err := driver.StreamChat(context.Background(), cfg, req, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("StreamChat returned unexpected error: %v", err)
	}

	if capturedPath != "/v1/responses" {
		t.Fatalf("expected path /v1/responses, got %q", capturedPath)
	}
	if capturedHeaders.Get("Authorization") != "Bearer sk-test-key" {
		t.Fatalf("missing bearer auth header: %q", capturedHeaders.Get("Authorization"))
	}
	if capturedHeaders.Get("x-opencode-session") != "sess-std-001" {
		t.Fatalf("expected x-opencode-session header, got %q", capturedHeaders.Get("x-opencode-session"))
	}
	if capturedHeaders.Get("X-Custom-Trace") != "trace-42" {
		t.Fatalf("expected custom header preserved, got %q", capturedHeaders.Get("X-Custom-Trace"))
	}
	if _, hasInstructions := capturedBody["instructions"]; hasInstructions {
		t.Fatalf("standard responses payload must not send top-level instructions")
	}
	if got := capturedBody["max_output_tokens"]; got != float64(16) {
		t.Fatalf("expected max_output_tokens clamped to 16, got %#v", got)
	}
	if got := capturedBody["tool_choice"]; got != "required" {
		t.Fatalf("expected tool_choice=required for 'any', got %#v", got)
	}
	toolsArr, ok := capturedBody["tools"].([]any)
	if !ok || len(toolsArr) != 1 {
		t.Fatalf("expected 1 flattened tool, got %#v", capturedBody["tools"])
	}
	toolMap := toolsArr[0].(map[string]any)
	if toolMap["type"] != "function" || toolMap["name"] != "execute_command" {
		t.Fatalf("unexpected flattened tool definition: %#v", toolMap)
	}
	if _, hasNestedFunc := toolMap["function"]; hasNestedFunc {
		t.Fatalf("tool definition must be flattened without nested 'function' key")
	}
	reasoningMap, ok := capturedBody["reasoning"].(map[string]any)
	if !ok || reasoningMap["effort"] != "high" || reasoningMap["summary"] != "concise" {
		t.Fatalf("unexpected reasoning config: %#v", capturedBody["reasoning"])
	}

	if resp.ID != "resp_std_1" {
		t.Fatalf("expected resp.ID=resp_std_1, got %q", resp.ID)
	}
	if resp.StopReason != StopReasonToolUse {
		t.Fatalf("expected StopReason=%q, got %q", StopReasonToolUse, resp.StopReason)
	}
	if len(resp.Blocks) != 3 {
		t.Fatalf("expected 3 content blocks, got %d: %#v", len(resp.Blocks), resp.Blocks)
	}

	// Block 0: thinking with \n\n inserted on reasoning_summary_part.done
	if resp.Blocks[0].Type != BlockTypeThinking {
		t.Fatalf("expected block 0 thinking, got %q", resp.Blocks[0].Type)
	}
	wantThink := "Checking CPU load\n\nNeed uptime command"
	if resp.Blocks[0].Thinking != wantThink {
		t.Fatalf("expected thinking %q, got %q", wantThink, resp.Blocks[0].Thinking)
	}
	if !strings.Contains(resp.Blocks[0].ThinkingSignature, `"encrypted_content":"enc_rs_1"`) {
		t.Fatalf("expected ThinkingSignature to hold raw reasoning JSON, got %q", resp.Blocks[0].ThinkingSignature)
	}

	// Block 1: text + refusal + TextSignature
	if resp.Blocks[1].Type != BlockTypeText || resp.Blocks[1].Text != "Let me inspect node-01." {
		t.Fatalf("unexpected text block: %#v", resp.Blocks[1])
	}
	if !strings.Contains(resp.Blocks[1].TextSignature, `"id":"msg_1"`) || !strings.Contains(resp.Blocks[1].TextSignature, `"phase":"commentary"`) {
		t.Fatalf("unexpected TextSignature: %q", resp.Blocks[1].TextSignature)
	}

	// Block 2: function_call with dual-segment ToolCallID
	if resp.Blocks[2].Type != BlockTypeToolCall {
		t.Fatalf("expected block 2 tool_call, got %q", resp.Blocks[2].Type)
	}
	if resp.Blocks[2].ToolCallID != "call_abc|fc_item_1" {
		t.Fatalf("expected dual-segment ToolCallID 'call_abc|fc_item_1', got %q", resp.Blocks[2].ToolCallID)
	}
	if resp.Blocks[2].ToolName != "execute_command" {
		t.Fatalf("expected ToolName execute_command, got %q", resp.Blocks[2].ToolName)
	}
	if resp.Blocks[2].Arguments != `{"node_id":"n1","cmd":"uptime"}` {
		t.Fatalf("unexpected tool arguments: %q", resp.Blocks[2].Arguments)
	}

	// Usage: input_tokens deducted by cached_tokens
	if resp.Usage == nil {
		t.Fatalf("expected non-nil usage")
	}
	if resp.Usage.InputTokens != 800 || resp.Usage.CacheReadTokens != 400 ||
		resp.Usage.OutputTokens != 300 || resp.Usage.ReasoningTokens != 110 || resp.Usage.TotalTokens != 1500 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}

	// Verify key lifecycle events occurred in order.
	wantTypes := []StreamEventType{
		StreamEventStart,
		StreamEventThinkingStart,
		StreamEventThinkingDelta,
		StreamEventThinkingDelta, // \n\n
		StreamEventThinkingDelta,
		StreamEventThinkingEnd,
		StreamEventTextStart,
		StreamEventTextDelta,
		StreamEventTextDelta,
		StreamEventTextEnd,
		StreamEventToolCallStart,
		StreamEventToolCallDelta,
		StreamEventToolCallDelta, // remainder from arguments.done
		StreamEventToolCallEnd,
		StreamEventUsage,
		StreamEventDone,
	}
	if len(events) != len(wantTypes) {
		t.Fatalf("event count mismatch: got %d (%v), want %d (%v)", len(events), oaiRespTestEventTypes(events), len(wantTypes), wantTypes)
	}
	for i, wt := range wantTypes {
		if events[i].Type != wt {
			t.Fatalf("event[%d]: got %q, want %q", i, events[i].Type, wt)
		}
	}
}

func TestOpenAIResponsesIncompleteMaxOutputTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_inc","model":"gpt-5.4"}}`)
		oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_inc","type":"message","role":"assistant"}}`)
		oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_inc","delta":"partial output"}`)
		oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_inc","type":"message","role":"assistant","status":"incomplete"}}`)
		oaiRespTestWriteSSE(w, "response.incomplete", `{"type":"response.incomplete","response":{"id":"resp_inc","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`)
	}))
	defer srv.Close()

	driver := NewOpenAIResponsesDriver()
	resp, err := driver.StreamChat(context.Background(), DriverConfig{
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIResponses,
		BaseURL:      srv.URL + "/v1",
		ModelID:      "gpt-5.4",
		Temperature:  oaiRespTestFloatPtr(0.2),
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Explain Linux scheduling"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StopReason != StopReasonLength {
		t.Fatalf("expected StopReasonLength, got %q", resp.StopReason)
	}
	if resp.RawStopReason != "max_output_tokens" {
		t.Fatalf("expected RawStopReason=max_output_tokens, got %q", resp.RawStopReason)
	}
}

func TestOpenAIResponsesCodexModeRequestAndHeaders(t *testing.T) {
	var capturedPath string
	var capturedHeaders http.Header
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedHeaders = r.Header.Clone()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		capturedBody = nil
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Errorf("unmarshal body: %v", err)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_codex_1","model":"gpt-5.3-codex"}}`)
		oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_c1","type":"message","role":"assistant"}}`)
		oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_c1","delta":"ok"}`)
		oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c1","type":"message","role":"assistant","status":"completed"}}`)
		oaiRespTestWriteSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_codex_1","status":"completed"}}`)
	}))
	defer srv.Close()

	// Construct a >64 rune multi-byte Unicode session ID (Chinese + ASCII + emoji).
	longUnicodeSessionID := "会话-🚀-" + strings.Repeat("运维节点排障αβγ", 10)
	if utf8.RuneCountInString(longUnicodeSessionID) <= 64 {
		t.Fatalf("test fixture must exceed 64 runes, got %d", utf8.RuneCountInString(longUnicodeSessionID))
	}
	wantClamped := string([]rune(longUnicodeSessionID)[:64])

	driver := NewOpenAIResponsesDriver()
	cfg := DriverConfig{
		ProviderType: store.ProviderTypeCodex,
		WireAPI:      store.WireAPIOpenAIResponses,
		BaseURL:      srv.URL + "/backend-api",
		APIKey:       "eyJhbGciOiJSUzI1NiJ9.payload.sig",
		AccountID:    "acct_chatgpt_999",
		ModelID:      "gpt-5.3-codex",
		ExtraHeaders: map[string]string{
			"session_id": "must-never-be-sent",
		},
		HTTPClient: srv.Client(),
	}

	req := ChatRequest{
		SessionID:    longUnicodeSessionID,
		SystemPrompt: "Codex system prompt must go into input[0] as developer.",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hello"}}},
		},
	}

	if _, err := driver.StreamChat(context.Background(), cfg, req, nil); err != nil {
		t.Fatalf("Codex StreamChat failed: %v", err)
	}

	// 1. URL normalized to /codex/responses
	if capturedPath != "/backend-api/codex/responses" {
		t.Fatalf("expected /backend-api/codex/responses, got %q", capturedPath)
	}

	// 2. No top-level instructions field
	if _, hasInstructions := capturedBody["instructions"]; hasInstructions {
		t.Fatalf("Codex payload must NOT contain top-level 'instructions' key, got: %#v", capturedBody["instructions"])
	}

	// 3. input[0] is developer role with SystemPrompt
	inputSlice, ok := capturedBody["input"].([]any)
	if !ok || len(inputSlice) != 2 {
		t.Fatalf("expected 2 input items (developer + user), got %#v", capturedBody["input"])
	}
	firstItem := inputSlice[0].(map[string]any)
	if firstItem["role"] != "developer" || firstItem["content"] != req.SystemPrompt {
		t.Fatalf("expected input[0] role=developer with system prompt, got %#v", firstItem)
	}

	// 4. Mandatory Codex request body fields
	if capturedBody["stream"] != true {
		t.Fatalf("expected stream=true, got %#v", capturedBody["stream"])
	}
	if storeVal, exists := capturedBody["store"]; !exists || storeVal != false {
		t.Fatalf("expected store=false explicitly present, got exists=%v val=%#v", exists, storeVal)
	}
	includeArr, ok := capturedBody["include"].([]any)
	if !ok || len(includeArr) != 1 || includeArr[0] != "reasoning.encrypted_content" {
		t.Fatalf("expected include=[reasoning.encrypted_content], got %#v", capturedBody["include"])
	}
	if capturedBody["parallel_tool_calls"] != true {
		t.Fatalf("expected parallel_tool_calls=true, got %#v", capturedBody["parallel_tool_calls"])
	}
	textMap, ok := capturedBody["text"].(map[string]any)
	if !ok || textMap["verbosity"] != "low" {
		t.Fatalf("expected text.verbosity=low, got %#v", capturedBody["text"])
	}

	// 5. Mandatory Codex headers & exact 64-rune clamping
	if capturedHeaders.Get("Authorization") != "Bearer "+cfg.APIKey {
		t.Fatalf("unexpected Authorization header: %q", capturedHeaders.Get("Authorization"))
	}
	if capturedHeaders.Get("chatgpt-account-id") != "acct_chatgpt_999" {
		t.Fatalf("unexpected chatgpt-account-id header: %q", capturedHeaders.Get("chatgpt-account-id"))
	}
	if capturedHeaders.Get("OpenAI-Beta") != "responses=experimental" {
		t.Fatalf("unexpected OpenAI-Beta header: %q", capturedHeaders.Get("OpenAI-Beta"))
	}
	if capturedHeaders.Get("originator") != "apis" {
		t.Fatalf("unexpected originator header: %q", capturedHeaders.Get("originator"))
	}
	if got := capturedHeaders.Get("session-id"); got != wantClamped {
		t.Fatalf("session-id header mismatch: got %q (%d runes), want %q (%d runes)",
			got, utf8.RuneCountInString(got), wantClamped, utf8.RuneCountInString(wantClamped))
	}
	if got := capturedHeaders.Get("x-client-request-id"); got != wantClamped {
		t.Fatalf("x-client-request-id header mismatch: got %q, want %q", got, wantClamped)
	}
	if got := capturedBody["prompt_cache_key"]; got != wantClamped {
		t.Fatalf("prompt_cache_key mismatch: got %#v, want %q", got, wantClamped)
	}
	if !utf8.ValidString(wantClamped) || utf8.RuneCountInString(wantClamped) != 64 {
		t.Fatalf("clamped session ID must be valid UTF-8 with exactly 64 runes")
	}

	// Explicitly assert NO underscore session_id header exists in any casing.
	for k := range capturedHeaders {
		if strings.EqualFold(k, "session_id") {
			t.Fatalf("Codex request must NEVER include underscore header %q", k)
		}
	}

	// Sub-check: when PromptCaching is false and SystemPrompt is empty, omit developer item & cache headers/key.
	cfgNoCache := cfg
	cfgNoCache.PromptCaching = oaiRespTestBoolPtr(false)
	if _, err := driver.StreamChat(context.Background(), cfgNoCache, ChatRequest{
		SessionID: longUnicodeSessionID,
		Messages:  []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
	}, nil); err != nil {
		t.Fatalf("Codex no-cache StreamChat failed: %v", err)
	}
	if capturedHeaders.Get("session-id") != "" || capturedHeaders.Get("x-client-request-id") != "" {
		t.Fatalf("expected session-id and x-client-request-id omitted when prompt caching disabled")
	}
	if _, hasKey := capturedBody["prompt_cache_key"]; hasKey {
		t.Fatalf("expected prompt_cache_key omitted when prompt caching disabled")
	}
	noSysInputs := capturedBody["input"].([]any)
	if len(noSysInputs) != 1 || noSysInputs[0].(map[string]any)["role"] != "user" {
		t.Fatalf("expected no synthetic developer entry when SystemPrompt is empty, got %#v", noSysInputs)
	}
}

func TestOpenAIResponsesEncryptedReasoningBackfillAndMultiTurnReplay(t *testing.T) {
	var round atomic.Int32
	var round2Body map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		curRound := round.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if curRound == 2 {
			if err := json.Unmarshal(raw, &round2Body); err != nil {
				t.Errorf("unmarshal round 2 body: %v", err)
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if curRound == 1 {
			// Round 1: output_item.done omits encrypted_content; response.completed.response.output backfills it!
			// Also include a silent reasoning item (no delta, only encrypted_content in response.completed.response.output).
			oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_r1","model":"gpt-5.4"}}`)
			oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_vis","type":"reasoning"}}`)
			oaiRespTestWriteSSE(w, "response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_vis","delta":"Analyze disk"}`)
			oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_vis","type":"reasoning","summary":[{"type":"summary_text","text":"Analyze disk"}]}}`)

			oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_r1","type":"message","role":"assistant"}}`)
			oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_r1","delta":"Checking df -h"}`)
			oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_r1","type":"message","role":"assistant","phase":"commentary","status":"completed"}}`)

			// Deliberately use an invalid/overlong item_id (>64 chars, no fc_ prefix) to verify replay normalization.
			badItemID := "bad_item_" + strings.Repeat("x", 70)
			oaiRespTestWriteSSE(w, "response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","output_index":2,"item":{"id":%q,"type":"function_call","call_id":"call_disk_1","name":"run_cmd","arguments":""}}`, badItemID))
			oaiRespTestWriteSSE(w, "response.output_item.done", fmt.Sprintf(`{"type":"response.output_item.done","output_index":2,"item":{"id":%q,"type":"function_call","call_id":"call_disk_1","name":"run_cmd","arguments":"","status":"completed"}}`, badItemID))

			oaiRespTestWriteSSE(w, "response.completed", `{
				"type":"response.completed",
				"response":{
					"id":"resp_r1",
					"model":"gpt-5.4",
					"status":"completed",
					"output":[
						{"id":"rs_vis","type":"reasoning","encrypted_content":"gAAAA_encrypted_visible_1","summary":[{"type":"summary_text","text":"Analyze disk"}]},
						{"id":"rs_silent","type":"reasoning","encrypted_content":"gAAAA_encrypted_silent_2","summary":[]}
					]
				}
			}`)
			return
		}

		// Round 2 response
		oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_r2","model":"gpt-5.4"}}`)
		oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_r2","type":"message","role":"assistant"}}`)
		oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_r2","delta":"Disk is 42% full."}`)
		oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_r2","type":"message","role":"assistant","status":"completed"}}`)
		oaiRespTestWriteSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_r2","status":"completed"}}`)
	}))
	defer srv.Close()

	driver := NewOpenAIResponsesDriver()
	cfg := DriverConfig{
		ProviderType: store.ProviderTypeCodex,
		WireAPI:      store.WireAPIOpenAIResponses,
		BaseURL:      srv.URL + "/backend-api",
		APIKey:       "tok-1",
		AccountID:    "acct-1",
		ModelID:      "gpt-5.4",
		HTTPClient:   srv.Client(),
	}

	// Execute Round 1
	r1Resp, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		SystemPrompt: "Ops assistant",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check disk"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Round 1 failed: %v", err)
	}

	// Verify both encrypted reasoning items were captured from response.completed.response.output.
	var foundVisEnc, foundSilentEnc bool
	var toolCallID string
	for _, b := range r1Resp.Blocks {
		if b.Type == BlockTypeThinking {
			if strings.Contains(b.ThinkingSignature, "gAAAA_encrypted_visible_1") {
				foundVisEnc = true
			}
			if strings.Contains(b.ThinkingSignature, "gAAAA_encrypted_silent_2") {
				foundSilentEnc = true
			}
		}
		if b.Type == BlockTypeToolCall {
			toolCallID = b.ToolCallID
		}
	}
	if !foundVisEnc || !foundSilentEnc {
		t.Fatalf("expected both encrypted reasoning items backfilled, got blocks: %#v", r1Resp.Blocks)
	}
	if !strings.HasPrefix(toolCallID, "call_disk_1|") {
		t.Fatalf("expected dual-segment toolCallID starting with call_disk_1|, got %q", toolCallID)
	}

	// Execute Round 2 replaying Round 1 assistant blocks + tool_result
	originCopy := r1Resp.Origin
	_, err = driver.StreamChat(context.Background(), cfg, ChatRequest{
		SystemPrompt: "Ops assistant",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "Check disk"}}},
			{Role: RoleAssistant, Blocks: r1Resp.Blocks, Origin: &originCopy},
			{
				Role: RoleToolResult,
				Blocks: []ContentBlock{
					{
						Type:           BlockTypeToolResult,
						ToolCallID:     toolCallID,
						ToolName:       "run_cmd",
						ToolResultText: "/dev/sda1 42% /",
					},
				},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Round 2 failed: %v", err)
	}

	// Inspect Round 2 input[]
	inputs, ok := round2Body["input"].([]any)
	if !ok {
		t.Fatalf("round 2 missing input array: %#v", round2Body)
	}

	var replayedReasoningEncs []string
	var replayedMsg map[string]any
	var replayedFuncCall map[string]any
	var replayedFuncOutput map[string]any

	for _, rawItem := range inputs {
		m, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		switch m["type"] {
		case "reasoning":
			if enc, ok := m["encrypted_content"].(string); ok {
				replayedReasoningEncs = append(replayedReasoningEncs, enc)
			}
		case "message":
			if m["role"] == "assistant" {
				replayedMsg = m
			}
		case "function_call":
			replayedFuncCall = m
		case "function_call_output":
			replayedFuncOutput = m
		}
	}

	if len(replayedReasoningEncs) != 2 ||
		replayedReasoningEncs[0] != "gAAAA_encrypted_visible_1" ||
		replayedReasoningEncs[1] != "gAAAA_encrypted_silent_2" {
		t.Fatalf("expected both reasoning items replayed verbatim with encrypted_content, got %#v", replayedReasoningEncs)
	}
	if replayedMsg == nil || replayedMsg["id"] != "msg_r1" || replayedMsg["phase"] != "commentary" {
		t.Fatalf("expected assistant message id/phase restored, got %#v", replayedMsg)
	}
	if replayedFuncCall == nil {
		t.Fatalf("missing replayed function_call item")
	}
	fcID, _ := replayedFuncCall["id"].(string)
	if !strings.HasPrefix(fcID, "fc_") || len(fcID) > 64 {
		t.Fatalf("replayed function_call id must start with fc_ and be <= 64 chars, got %q (len=%d)", fcID, len(fcID))
	}
	if replayedFuncCall["call_id"] != "call_disk_1" {
		t.Fatalf("expected replayed function_call.call_id=call_disk_1, got %#v", replayedFuncCall["call_id"])
	}
	if replayedFuncCall["arguments"] != "{}" {
		t.Fatalf("expected empty arguments defaulted to {}, got %#v", replayedFuncCall["arguments"])
	}
	if replayedFuncOutput == nil {
		t.Fatalf("missing replayed function_call_output item")
	}
	if replayedFuncOutput["call_id"] != "call_disk_1" {
		t.Fatalf("expected function_call_output.call_id unwrapped to 'call_disk_1', got %#v", replayedFuncOutput["call_id"])
	}
	if replayedFuncOutput["output"] != "/dev/sda1 42% /" {
		t.Fatalf("unexpected function_call_output.output: %#v", replayedFuncOutput["output"])
	}
}

func TestOpenAIResponsesTruncatedAndIncompleteStreams(t *testing.T) {
	t.Run("truncated_before_completed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_trunc"}}`)
			oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_t","type":"message","role":"assistant"}}`)
			oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_t","delta":"cut off"}`)
			// EOF without response.completed or response.incomplete
		}))
		defer srv.Close()

		driver := NewOpenAIResponsesDriver()
		var sawErrorEvent bool
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIResponses,
			BaseURL:      srv.URL + "/v1",
			ModelID:      "gpt-5.4",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				sawErrorEvent = true
			}
		})
		if err == nil {
			t.Fatalf("expected error on truncated stream, got nil")
		}
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("expected ErrUpstream on truncated stream, got %v", err)
		}
		if !sawErrorEvent {
			t.Fatalf("expected StreamEventError emitted on truncated stream")
		}
	})

	t.Run("unclosed_function_call", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_badfc"}}`)
			oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_open","type":"function_call","call_id":"call_open","name":"execute_command","arguments":""}}`)
			oaiRespTestWriteSSE(w, "response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_open","delta":"{\"cmd\":"}`)
			// response.completed arrives without closing function_call
			oaiRespTestWriteSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_badfc","status":"completed","output":[{"id":"fc_open","type":"function_call","status":"in_progress"}]}}`)
		}))
		defer srv.Close()

		driver := NewOpenAIResponsesDriver()
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIResponses,
			BaseURL:      srv.URL + "/v1",
			ModelID:      "gpt-5.4",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "run"}}}},
		}, nil)
		if err == nil {
			t.Fatalf("expected error when function_call never completed")
		}
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("expected ErrUpstream for unclosed function_call, got %v", err)
		}
	})

	t.Run("sse_response_failed_event", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_fail"}}`)
			oaiRespTestWriteSSE(w, "response.failed", `{"type":"response.failed","response":{"id":"resp_fail","status":"failed","error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"Quota reached for Bearer secret_abc_123","plan_type":"pro","resets_at":1735689600}}}`)
		}))
		defer srv.Close()

		driver := NewOpenAIResponsesDriver()
		_, err := driver.StreamChat(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeCodex,
			WireAPI:      store.WireAPIOpenAIResponses,
			BaseURL:      srv.URL + "/backend-api",
			ModelID:      "gpt-5.4",
			HTTPClient:   srv.Client(),
		}, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if !errors.Is(err, ErrRateLimit) {
			t.Fatalf("expected ErrRateLimit from response.failed, got %v", err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T", err)
		}
		if apiErr.PlanType != "pro" || apiErr.ResetsAt != 1735689600 {
			t.Fatalf("expected plan_type=pro resets_at=1735689600, got %+v", apiErr)
		}
		if strings.Contains(apiErr.Message, "secret_abc_123") {
			t.Fatalf("expected secret redacted in SSE error message, got %q", apiErr.Message)
		}
	})
}

func TestOpenAIResponsesRateLimit429ErrorParsing(t *testing.T) {
	const rawSecretKey = "sk-proj-supersecretkey987654321"
	const rawBearer = "Bearer topsecret_oauth_token_xyz"
	const resetsAt int64 = 1735689600

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprintf(w, `{
			"error": {
				"type": "usage_limit_reached",
				"code": "usage_limit_reached",
				"message": "The usage limit has been reached for %s using %s",
				"plan_type": "plus",
				"resets_at": %d
			}
		}`, rawSecretKey, rawBearer, resetsAt)
	}))
	defer srv.Close()

	driver := NewOpenAIResponsesDriver()
	var emittedErrMsg string
	_, err := driver.StreamChat(context.Background(), DriverConfig{
		ProviderType: store.ProviderTypeCodex,
		WireAPI:      store.WireAPIOpenAIResponses,
		BaseURL:      srv.URL + "/backend-api",
		APIKey:       "eyJhbGciOiJSUzI1NiJ9.aaa.bbb",
		AccountID:    "acct-429",
		ModelID:      "gpt-5.3-codex",
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventError {
			emittedErrMsg = ev.ErrorMessage
		}
	})

	if err == nil {
		t.Fatalf("expected 429 error, got nil")
	}
	if !errors.Is(err, ErrRateLimit) {
		t.Fatalf("expected errors.Is(err, ErrRateLimit), got %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T", err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected StatusCode=429, got %d", apiErr.StatusCode)
	}
	if apiErr.PlanType != "plus" {
		t.Fatalf("expected PlanType=plus, got %q", apiErr.PlanType)
	}
	if apiErr.ResetsAt != resetsAt {
		t.Fatalf("expected ResetsAt=%d, got %d", resetsAt, apiErr.ResetsAt)
	}
	if !strings.Contains(apiErr.Message, "plan=plus") || !strings.Contains(apiErr.Message, "2025-01-01T00:00:00Z") {
		t.Fatalf("expected enriched rate limit details in message, got %q", apiErr.Message)
	}
	if strings.Contains(apiErr.Message, rawSecretKey) || strings.Contains(apiErr.Message, "topsecret_oauth_token_xyz") {
		t.Fatalf("expected secrets redacted from error message, got %q", apiErr.Message)
	}
	if strings.Contains(emittedErrMsg, rawSecretKey) || strings.Contains(emittedErrMsg, "topsecret_oauth_token_xyz") {
		t.Fatalf("expected secrets redacted from emitted SSE error message, got %q", emittedErrMsg)
	}
}

func TestOpenAIResponsesTestConnection(t *testing.T) {
	t.Run("codex_streaming_probe", func(t *testing.T) {
		var gotPath string
		var gotBody map[string]any
		var gotHeaders http.Header

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotHeaders = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)

			w.Header().Set("Content-Type", "text/event-stream")
			oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_probe_c","model":"gpt-5.4"}}`)
			oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_ping","type":"function_call","call_id":"call_ping","name":"ping","arguments":"{}"}}`)
			oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_ping","type":"function_call","call_id":"call_ping","name":"ping","arguments":"{}","status":"completed"}}`)
			oaiRespTestWriteSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_probe_c","model":"gpt-5.4","status":"completed"}}`)
		}))
		defer srv.Close()

		driver := NewOpenAIResponsesDriver()
		res, err := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeCodex,
			WireAPI:      store.WireAPIOpenAIResponses,
			BaseURL:      srv.URL + "/backend-api",
			APIKey:       "codex-token",
			AccountID:    "acct-codex",
			ModelID:      "gpt-5.4",
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("Codex TestConnection failed: %v", err)
		}
		if !res.OK || !res.ToolCallingSupported || res.Model != "gpt-5.4" {
			t.Fatalf("unexpected TestConnection result: %+v", res)
		}
		if gotPath != "/backend-api/codex/responses" {
			t.Fatalf("expected /backend-api/codex/responses, got %q", gotPath)
		}
		if gotBody["stream"] != true || gotBody["store"] != false {
			t.Fatalf("Codex probe must use stream=true and store=false: %#v", gotBody)
		}
		if _, hasInst := gotBody["instructions"]; hasInst {
			t.Fatalf("Codex probe must not include instructions")
		}
		if gotHeaders.Get("originator") != "apis" || gotHeaders.Get("OpenAI-Beta") != "responses=experimental" {
			t.Fatalf("missing mandatory Codex probe headers: %#v", gotHeaders)
		}
	})

	t.Run("standard_fallback_when_tools_unsupported", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)

			if n == 1 {
				if _, hasTools := body["tools"]; !hasTools {
					t.Errorf("first probe should include ping tool")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"tools are not supported by this model"}}`))
				return
			}

			if _, hasTools := body["tools"]; hasTools {
				t.Errorf("fallback probe must omit tools")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_fb","model":"custom-model"}}`)
			oaiRespTestWriteSSE(w, "response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_fb","type":"message","role":"assistant"}}`)
			oaiRespTestWriteSSE(w, "response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"item_id":"msg_fb","delta":"pong"}`)
			oaiRespTestWriteSSE(w, "response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_fb","type":"message","role":"assistant","status":"completed"}}`)
			oaiRespTestWriteSSE(w, "response.completed", `{"type":"response.completed","response":{"id":"resp_fb","model":"custom-model","status":"completed"}}`)
		}))
		defer srv.Close()

		driver := NewOpenAIResponsesDriver()
		res, err := driver.TestConnection(context.Background(), DriverConfig{
			ProviderType: store.ProviderTypeOpenAI,
			WireAPI:      store.WireAPIOpenAIResponses,
			BaseURL:      srv.URL + "/v1",
			APIKey:       "sk-123",
			ModelID:      "custom-model",
			HTTPClient:   srv.Client(),
		})
		if err != nil {
			t.Fatalf("fallback TestConnection failed: %v", err)
		}
		if !res.OK || res.ToolCallingSupported {
			t.Fatalf("expected OK=true ToolCallingSupported=false, got %+v", res)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 requests (tool probe + fallback), got %d", calls.Load())
		}
	})
}

func TestOpenAIResponsesContextCancelNoLeak(t *testing.T) {
	handlerExited := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerExited)
		w.Header().Set("Content-Type", "text/event-stream")
		oaiRespTestWriteSSE(w, "response.created", `{"type":"response.created","response":{"id":"resp_cancel","model":"gpt-5.4"}}`)
		// Block until client cancels context
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	driver := NewOpenAIResponsesDriver()
	start := time.Now()
	_, err := driver.StreamChat(ctx, DriverConfig{
		ProviderType: store.ProviderTypeOpenAI,
		WireAPI:      store.WireAPIOpenAIResponses,
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-cancel",
		ModelID:      "gpt-5.4",
		HTTPClient:   srv.Client(),
	}, ChatRequest{
		Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "wait"}}}},
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventStart {
			cancel()
		}
	})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("StreamChat took too long to abort on cancel: %v", elapsed)
	}

	select {
	case <-handlerExited:
	case <-time.After(3 * time.Second):
		t.Fatalf("server handler did not exit after client context cancellation (possible leak)")
	}
}

func oaiRespTestEventTypes(events []StreamEvent) []StreamEventType {
	out := make([]StreamEventType, len(events))
	for i, ev := range events {
		out[i] = ev.Type
	}
	return out
}
