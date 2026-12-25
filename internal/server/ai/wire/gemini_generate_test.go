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

func geminiTestFloatPtr(v float64) *float64 {
	return &v
}

func geminiWriteSSEFrame(w io.Writer, payload string) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestGeminiGenerateDriverWireAPIAndAuthSecurity(t *testing.T) {
	t.Parallel()

	driver := NewGeminiGenerateDriver()
	if got := driver.WireAPI(); got != store.WireAPIGeminiGenerate {
		t.Fatalf("WireAPI() = %q, want %q", got, store.WireAPIGeminiGenerate)
	}

	const secretKey = "AIzaSySecretKey1234567890ABCDEF"
	var (
		capturedPath    string
		capturedRawQ    string
		capturedAPIKey  string
		capturedAccept  string
		capturedCT      string
		capturedCustom  string
		capturedSession string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedRawQ = r.URL.RawQuery
		capturedAPIKey = r.Header.Get("x-goog-api-key")
		capturedAccept = r.Header.Get("Accept")
		capturedCT = r.Header.Get("Content-Type")
		capturedCustom = r.Header.Get("X-Custom-Header")
		capturedSession = r.Header.Get("x-opencode-session")

		w.Header().Set("Content-Type", "text/event-stream")
		geminiWriteSSEFrame(w, `{"responseId":"resp_auth_1","modelVersion":"gemini-2.5-pro-001","candidates":[{"content":{"role":"model","parts":[{"text":"pong"}]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()

	// Intentionally include a stray ?key= in BaseURL to verify the driver strips it
	// and never puts API keys in query parameters.
	cfg := DriverConfig{
		ProviderType: store.ProviderTypeGemini,
		WireAPI:      store.WireAPIGeminiGenerate,
		AuthType:     store.AuthTypeAPIKey,
		BaseURL:      srv.URL + "/v1beta?key=should-be-stripped",
		APIKey:       secretKey,
		ModelID:      "gemini-2.5-pro",
		ExtraHeaders: map[string]string{
			"X-Custom-Header": "custom-val",
			"x-goog-api-key":  "should-be-overwritten",
		},
		Compat: CompatFlags{
			InjectOpenCodeSessionHeader: true,
		},
		HTTPClient: srv.Client(),
	}

	resp, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		SessionID: "sess-oc-99",
		Messages: []UnifiedMessage{
			{
				Role:   RoleUser,
				Blocks: []ContentBlock{{Type: BlockTypeText, Text: "ping"}},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat() unexpected error: %v", err)
	}

	if capturedPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" {
		t.Fatalf("request path = %q, want /v1beta/models/gemini-2.5-pro:streamGenerateContent", capturedPath)
	}
	if strings.Contains(strings.ToLower(capturedRawQ), "key=") {
		t.Fatalf("request query leaked key param: %q", capturedRawQ)
	}
	if !strings.Contains(capturedRawQ, "alt=sse") {
		t.Fatalf("request query = %q, expected alt=sse", capturedRawQ)
	}
	if capturedAPIKey != secretKey {
		t.Fatalf("x-goog-api-key = %q, want %q", capturedAPIKey, secretKey)
	}
	if capturedAccept != "text/event-stream" {
		t.Fatalf("Accept = %q, want text/event-stream", capturedAccept)
	}
	if capturedCT != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", capturedCT)
	}
	if capturedCustom != "custom-val" {
		t.Fatalf("X-Custom-Header = %q, want custom-val", capturedCustom)
	}
	if capturedSession != "sess-oc-99" {
		t.Fatalf("x-opencode-session = %q, want sess-oc-99", capturedSession)
	}
	if resp.StopReason != StopReasonStop || len(resp.Blocks) != 1 || resp.Blocks[0].Text != "pong" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestGeminiGenerateSchemaConstRewriteRecursive(t *testing.T) {
	t.Parallel()

	driver := NewGeminiGenerateDriver()

	originalSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":  "string",
				"const": "inspect",
			},
			"const": map[string]any{
				"type":        "string",
				"description": "a property literally named const",
			},
			"nested": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"version": map[string]any{
						"type":  "integer",
						"const": 2,
					},
				},
			},
			"items_list": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":  "string",
					"const": "fixed-item",
				},
			},
			"union_field": map[string]any{
				"anyOf": []any{
					map[string]any{"type": "string", "const": "alpha"},
					map[string]any{"type": "string", "const": "beta"},
				},
			},
		},
		"required": []string{"action"},
	}

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		geminiWriteSSEFrame(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()

	cfg := DriverConfig{
		ProviderType: store.ProviderTypeGemini,
		WireAPI:      store.WireAPIGeminiGenerate,
		BaseURL:      srv.URL + "/v1beta",
		APIKey:       "test-key",
		ModelID:      "gemini-2.5-pro",
		HTTPClient:   srv.Client(),
	}

	_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "run"}}},
		},
		Tools: []ToolDefinition{
			{
				Name:        "inspect_node",
				Description: "Inspect target node",
				Parameters:  originalSchema,
			},
		},
		ToolChoice: "any",
	}, nil)
	if err != nil {
		t.Fatalf("StreamChat() error: %v", err)
	}

	// Verify caller's original map was NOT mutated.
	origProps := originalSchema["properties"].(map[string]any)
	origAction := origProps["action"].(map[string]any)
	if origAction["const"] != "inspect" {
		t.Fatalf("caller original schema mutated: action.const = %v", origAction["const"])
	}
	if _, hasEnum := origAction["enum"]; hasEnum {
		t.Fatalf("caller original schema mutated: unexpected enum on original map")
	}

	// Inspect serialized tools[0].functionDeclarations[0].parametersJsonSchema.
	tools := capturedBody["tools"].([]any)
	fnDecls := tools[0].(map[string]any)["functionDeclarations"].([]any)
	decl := fnDecls[0].(map[string]any)
	schema := decl["parametersJsonSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)

	// 1. Top-level property const -> enum
	action := props["action"].(map[string]any)
	if _, exists := action["const"]; exists {
		t.Fatalf("action still contains const: %+v", action)
	}
	actionEnum := action["enum"].([]any)
	if len(actionEnum) != 1 || actionEnum[0] != "inspect" {
		t.Fatalf("action.enum = %+v, want [inspect]", actionEnum)
	}

	// 2. Property literally named "const" must be preserved
	literalConstProp, ok := props["const"].(map[string]any)
	if !ok || literalConstProp["type"] != "string" {
		t.Fatalf("literal property named 'const' lost or corrupted: %+v", props["const"])
	}

	// 3. Nested object property const -> enum
	nestedVer := props["nested"].(map[string]any)["properties"].(map[string]any)["version"].(map[string]any)
	if _, exists := nestedVer["const"]; exists {
		t.Fatalf("nested.version still contains const: %+v", nestedVer)
	}
	verEnum := nestedVer["enum"].([]any)
	if len(verEnum) != 1 || verEnum[0] != float64(2) {
		t.Fatalf("nested.version.enum = %+v, want [2]", verEnum)
	}

	// 4. Array items const -> enum
	items := props["items_list"].(map[string]any)["items"].(map[string]any)
	if _, exists := items["const"]; exists {
		t.Fatalf("items_list.items still contains const: %+v", items)
	}
	itemsEnum := items["enum"].([]any)
	if len(itemsEnum) != 1 || itemsEnum[0] != "fixed-item" {
		t.Fatalf("items_list.items.enum = %+v, want [fixed-item]", itemsEnum)
	}

	// 5. anyOf branches const -> enum
	anyOf := props["union_field"].(map[string]any)["anyOf"].([]any)
	for i, want := range []string{"alpha", "beta"} {
		branch := anyOf[i].(map[string]any)
		if _, exists := branch["const"]; exists {
			t.Fatalf("anyOf[%d] still contains const: %+v", i, branch)
		}
		bEnum := branch["enum"].([]any)
		if len(bEnum) != 1 || bEnum[0] != want {
			t.Fatalf("anyOf[%d].enum = %+v, want [%s]", i, bEnum, want)
		}
	}

	// 6. toolConfig mode mapping
	toolCfg := capturedBody["toolConfig"].(map[string]any)
	fnCfg := toolCfg["functionCallingConfig"].(map[string]any)
	if fnCfg["mode"] != "ANY" {
		t.Fatalf("toolConfig.functionCallingConfig.mode = %v, want ANY", fnCfg["mode"])
	}
}

func TestGeminiGenerateThinkingAndMultiTurnReplayV3AndV25(t *testing.T) {
	t.Parallel()

	driver := NewGeminiGenerateDriver()

	const (
		validThinkSig = "dGhpbmtzaWcx" // base64("thinksig1"), len 12
		validTextSig  = "dGV4dHNpZzEy" // base64("textsig12"), len 12
		validEmptySig = "ZW1wdHlzaWc=" // base64("emptysig"), len 12
		validCallSig  = "Y2FsbHNpZzEy" // base64("callsig12"), len 12
		invalidSig    = "not-valid-sig!"
	)

	var (
		mu             sync.Mutex
		capturedBodies []map[string]any
		turn           int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		turn++
		curTurn := turn
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch curTurn {
		case 1:
			// Gemini 3+ Turn 1: thinking + text with thoughtSignature + empty text with thoughtSignature + functionCall with thoughtSignature and explicit id.
			geminiWriteSSEFrame(w, fmt.Sprintf(`{"responseId":"resp_v3_1","modelVersion":"gemini-3-flash-preview","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"checking disk","thoughtSignature":"%s"}]}}]}`, validThinkSig))
			geminiWriteSSEFrame(w, fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Running check.","thoughtSignature":"%s"}]}}]}`, validTextSig))
			geminiWriteSSEFrame(w, fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"%s"}]}}]}`, validEmptySig))
			geminiWriteSSEFrame(w, fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"fc_v3_001","name":"execute_command","args":{"command":"df -h"}},"thoughtSignature":"%s"}]},"finishReason":"STOP"}]}`, validCallSig))
		case 2:
			// Gemini 3+ Turn 2: reply after tool result.
			geminiWriteSSEFrame(w, `{"responseId":"resp_v3_2","modelVersion":"gemini-3-flash-preview","candidates":[{"content":{"role":"model","parts":[{"text":"Disk usage is 42%."}]},"finishReason":"STOP"}]}`)
		case 3:
			// Gemini 2.5 Turn 1: functionCall WITHOUT id -> driver synthesizes globally unique valid id.
			geminiWriteSSEFrame(w, `{"responseId":"resp_v25_1","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"execute_command","args":{"command":"uptime"}}}]},"finishReason":"STOP"}]}`)
		case 4:
			// Gemini 2.5 Turn 2 (with ThinkingLevelOff -> thinkingBudget: 0).
			geminiWriteSSEFrame(w, `{"responseId":"resp_v25_2","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"Load average 0.1"}]},"finishReason":"STOP"}]}`)
		}
	}))
	defer srv.Close()

	// --- Gemini 3+ Turn 1 ---
	cfgV3 := DriverConfig{
		ProviderType:  store.ProviderTypeGemini,
		WireAPI:       store.WireAPIGeminiGenerate,
		BaseURL:       srv.URL + "/v1beta",
		APIKey:        "test-key",
		ModelID:       "gemini-3-flash-preview",
		ThinkingLevel: ThinkingLevelHigh,
		Temperature:   geminiTestFloatPtr(0.2),
		MaxTokens:     2048,
		HTTPClient:    srv.Client(),
	}

	var events []StreamEvent
	turn1Resp, err := driver.StreamChat(context.Background(), cfgV3, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "check disk"}}},
		},
	}, func(ev StreamEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("Gemini 3 Turn 1 error: %v", err)
	}

	if turn1Resp.StopReason != StopReasonToolUse {
		t.Fatalf("Turn 1 StopReason = %q, want %q", turn1Resp.StopReason, StopReasonToolUse)
	}
	if len(turn1Resp.Blocks) != 4 {
		t.Fatalf("Turn 1 blocks len = %d, want 4; blocks=%+v", len(turn1Resp.Blocks), turn1Resp.Blocks)
	}

	// Strictly verify thought:true vs thoughtSignature classification.
	if turn1Resp.Blocks[0].Type != BlockTypeThinking || turn1Resp.Blocks[0].Thinking != "checking disk" || turn1Resp.Blocks[0].ThinkingSignature != validThinkSig {
		t.Fatalf("Block[0] mismatch: %+v", turn1Resp.Blocks[0])
	}
	if turn1Resp.Blocks[1].Type != BlockTypeText || turn1Resp.Blocks[1].Text != "Running check." || turn1Resp.Blocks[1].TextSignature != validTextSig {
		t.Fatalf("Block[1] mismatch (text with thoughtSignature must NOT be thinking): %+v", turn1Resp.Blocks[1])
	}
	if turn1Resp.Blocks[2].Type != BlockTypeText || turn1Resp.Blocks[2].Text != "" || turn1Resp.Blocks[2].TextSignature != validEmptySig {
		t.Fatalf("Block[2] mismatch (empty text with thoughtSignature must be preserved): %+v", turn1Resp.Blocks[2])
	}
	if turn1Resp.Blocks[3].Type != BlockTypeToolCall || turn1Resp.Blocks[3].ToolCallID != "fc_v3_001" || turn1Resp.Blocks[3].ThoughtSignature != validCallSig {
		t.Fatalf("Block[3] mismatch (functionCall with thoughtSignature must NOT be thinking): %+v", turn1Resp.Blocks[3])
	}

	// Verify Gemini 3+ thinkingConfig used thinkingLevel (not thinkingBudget).
	turn1GenCfg := capturedBodies[0]["generationConfig"].(map[string]any)
	turn1ThinkCfg := turn1GenCfg["thinkingConfig"].(map[string]any)
	if turn1ThinkCfg["includeThoughts"] != true || turn1ThinkCfg["thinkingLevel"] != "HIGH" {
		t.Fatalf("Gemini 3+ thinkingConfig = %+v, want includeThoughts=true thinkingLevel=HIGH", turn1ThinkCfg)
	}
	if _, hasBudget := turn1ThinkCfg["thinkingBudget"]; hasBudget {
		t.Fatalf("Gemini 3+ thinkingConfig must not send thinkingBudget: %+v", turn1ThinkCfg)
	}

	// Verify event stream sequence emitted thinking, text, and toolcall lifecycle events.
	hasThinkingDelta, hasTextDelta, hasToolCallEnd, hasDone := false, false, false, false
	for _, ev := range events {
		switch ev.Type {
		case StreamEventThinkingDelta:
			hasThinkingDelta = true
		case StreamEventTextDelta:
			hasTextDelta = true
		case StreamEventToolCallEnd:
			hasToolCallEnd = true
		case StreamEventDone:
			hasDone = true
		}
	}
	if !hasThinkingDelta || !hasTextDelta || !hasToolCallEnd || !hasDone {
		t.Fatalf("missing expected stream events: thinking=%v text=%v toolEnd=%v done=%v",
			hasThinkingDelta, hasTextDelta, hasToolCallEnd, hasDone)
	}

	// --- Gemini 3+ Turn 2: Replay Turn 1 blocks + inject an extra block with invalid base64 signature ---
	replayBlocks := append([]ContentBlock(nil), turn1Resp.Blocks...)
	replayBlocks = append(replayBlocks, ContentBlock{
		Type:          BlockTypeText,
		Text:          "extra",
		TextSignature: invalidSig,
	})
	originCopy := turn1Resp.Origin

	_, err = driver.StreamChat(context.Background(), cfgV3, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "check disk"}}},
			{Role: RoleAssistant, Blocks: replayBlocks, Origin: &originCopy},
			{Role: RoleToolResult, Blocks: []ContentBlock{{
				Type:           BlockTypeToolResult,
				ToolCallID:     "fc_v3_001",
				ToolName:       "execute_command",
				ToolResultText: "/dev/sda1 42%",
			}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Gemini 3 Turn 2 error: %v", err)
	}

	turn2Contents := capturedBodies[1]["contents"].([]any)
	if len(turn2Contents) != 3 {
		t.Fatalf("Turn 2 contents len = %d, want 3", len(turn2Contents))
	}
	modelParts := turn2Contents[1].(map[string]any)["parts"].([]any)
	if len(modelParts) != 5 {
		t.Fatalf("Turn 2 model parts len = %d, want 5; parts=%+v", len(modelParts), modelParts)
	}

	// Part 0: thought with valid signature
	p0 := modelParts[0].(map[string]any)
	if p0["thought"] != true || p0["text"] != "checking disk" || p0["thoughtSignature"] != validThinkSig {
		t.Fatalf("replay part[0] mismatch: %+v", p0)
	}
	// Part 1: text with valid signature
	p1 := modelParts[1].(map[string]any)
	if _, isThought := p1["thought"]; isThought || p1["text"] != "Running check." || p1["thoughtSignature"] != validTextSig {
		t.Fatalf("replay part[1] mismatch: %+v", p1)
	}
	// Part 2: empty text with explicit "text": "" key AND valid thoughtSignature!
	p2 := modelParts[2].(map[string]any)
	textVal, hasTextKey := p2["text"]
	if !hasTextKey || textVal != "" || p2["thoughtSignature"] != validEmptySig {
		t.Fatalf("replay part[2] empty text signature not preserved verbatim: %+v", p2)
	}
	// Part 3: functionCall with explicit id AND valid thoughtSignature
	p3 := modelParts[3].(map[string]any)
	fc3 := p3["functionCall"].(map[string]any)
	if fc3["id"] != "fc_v3_001" || fc3["name"] != "execute_command" || p3["thoughtSignature"] != validCallSig {
		t.Fatalf("replay part[3] functionCall mismatch: %+v", p3)
	}
	// Part 4: extra text whose invalid base64 thoughtSignature MUST be dropped
	p4 := modelParts[4].(map[string]any)
	if p4["text"] != "extra" {
		t.Fatalf("replay part[4] text mismatch: %+v", p4)
	}
	if _, hasSig := p4["thoughtSignature"]; hasSig {
		t.Fatalf("replay part[4] invalid base64 thoughtSignature must be filtered out: %+v", p4)
	}

	// User tool result turn: Gemini 3+ MUST carry functionResponse.id
	respParts := turn2Contents[2].(map[string]any)["parts"].([]any)
	fnResp := respParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if fnResp["id"] != "fc_v3_001" || fnResp["name"] != "execute_command" {
		t.Fatalf("Turn 2 functionResponse mismatch: %+v", fnResp)
	}

	// --- Gemini 2.5 Turn 1: thinkingBudget + synthesized unique tool call ID ---
	cfgV25 := DriverConfig{
		ProviderType:   store.ProviderTypeGemini,
		WireAPI:        store.WireAPIGeminiGenerate,
		BaseURL:        srv.URL + "/v1beta",
		APIKey:         "test-key",
		ModelID:        "gemini-2.5-pro",
		ThinkingBudget: 4096,
		HTTPClient:     srv.Client(),
	}

	v25Resp1, err := driver.StreamChat(context.Background(), cfgV25, ChatRequest{
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "uptime"}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Gemini 2.5 Turn 1 error: %v", err)
	}

	v25GenCfg1 := capturedBodies[2]["generationConfig"].(map[string]any)
	v25ThinkCfg1 := v25GenCfg1["thinkingConfig"].(map[string]any)
	if v25ThinkCfg1["includeThoughts"] != true || v25ThinkCfg1["thinkingBudget"] != float64(4096) {
		t.Fatalf("Gemini 2.5 thinkingConfig = %+v, want includeThoughts=true thinkingBudget=4096", v25ThinkCfg1)
	}
	if _, hasLevel := v25ThinkCfg1["thinkingLevel"]; hasLevel {
		t.Fatalf("Gemini 2.5 thinkingConfig must not send thinkingLevel: %+v", v25ThinkCfg1)
	}

	if len(v25Resp1.Blocks) != 1 || v25Resp1.Blocks[0].Type != BlockTypeToolCall {
		t.Fatalf("Gemini 2.5 Turn 1 blocks mismatch: %+v", v25Resp1.Blocks)
	}
	synthID := v25Resp1.Blocks[0].ToolCallID
	validIDRe := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	if !validIDRe.MatchString(synthID) {
		t.Fatalf("synthesized tool call ID %q does not match ^[a-zA-Z0-9_-]{1,64}$", synthID)
	}

	// --- Gemini 2.5 Turn 2: ThinkingLevelOff -> thinkingBudget: 0, and omit id on functionCall/functionResponse ---
	v25Origin := v25Resp1.Origin
	_, err = driver.StreamChat(context.Background(), cfgV25, ChatRequest{
		ThinkingLevel: ThinkingLevelOff,
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "uptime"}}},
			{Role: RoleAssistant, Blocks: v25Resp1.Blocks, Origin: &v25Origin},
			{Role: RoleToolResult, Blocks: []ContentBlock{{
				Type:           BlockTypeToolResult,
				ToolCallID:     synthID,
				ToolName:       "execute_command",
				ToolResultText: "up 10 days",
			}}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("Gemini 2.5 Turn 2 error: %v", err)
	}

	v25GenCfg2 := capturedBodies[3]["generationConfig"].(map[string]any)
	v25ThinkCfg2 := v25GenCfg2["thinkingConfig"].(map[string]any)
	if v25ThinkCfg2["thinkingBudget"] != float64(0) {
		t.Fatalf("Gemini 2.5 ThinkingLevelOff thinkingConfig = %+v, want thinkingBudget=0", v25ThinkCfg2)
	}
	v25Contents2 := capturedBodies[3]["contents"].([]any)
	v25FC := v25Contents2[1].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionCall"].(map[string]any)
	v25FR := v25Contents2[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
	if _, hasID := v25FC["id"]; hasID {
		t.Fatalf("Gemini 2.5 functionCall should omit id, got %+v", v25FC)
	}
	if _, hasID := v25FR["id"]; hasID {
		t.Fatalf("Gemini 2.5 functionResponse should omit id, got %+v", v25FR)
	}
}

func TestGeminiGenerateToolResultAndSystemMergeAndUsage(t *testing.T) {
	t.Parallel()

	driver := NewGeminiGenerateDriver()

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		geminiWriteSSEFrame(w, `{"responseId":"resp_usage_1","candidates":[{"content":{"role":"model","parts":[{"text":"summary"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000,"cachedContentTokenCount":350,"candidatesTokenCount":120,"thoughtsTokenCount":80,"totalTokenCount":1200}}`)
	}))
	defer srv.Close()

	cfg := DriverConfig{
		ProviderType: store.ProviderTypeGemini,
		WireAPI:      store.WireAPIGeminiGenerate,
		BaseURL:      srv.URL + "/v1beta",
		APIKey:       "test-key",
		ModelID:      "gemini-3-pro",
		HTTPClient:   srv.Client(),
	}

	origin := &MessageOrigin{
		ProviderType: store.ProviderTypeGemini,
		WireAPI:      store.WireAPIGeminiGenerate,
		ModelID:      "gemini-3-pro",
	}

	var usageEvents []*TokenUsage
	resp, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
		SystemPrompt: "You are an SRE assistant.",
		Messages: []UnifiedMessage{
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "check two nodes"}}},
			{
				Role:   RoleAssistant,
				Origin: origin,
				Blocks: []ContentBlock{
					{Type: BlockTypeToolCall, ToolCallID: "call_a", ToolName: "execute_command", Arguments: `{"node":"n1"}`},
					{Type: BlockTypeToolCall, ToolCallID: "call_b", ToolName: "execute_command", Arguments: `{"node":"n2"}`},
				},
			},
			{Role: RoleToolResult, Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "call_a", ToolName: "execute_command", ToolResultText: "ok-1"}}},
			{Role: RoleToolResult, Blocks: []ContentBlock{{Type: BlockTypeToolResult, ToolCallID: "call_b", ToolName: "execute_command", ToolResultText: "permission denied", IsError: true}}},
			{Role: RoleSystem, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "node n3 added to scope"}}},
			{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "summarize"}}},
		},
	}, func(ev StreamEvent) {
		if ev.Type == StreamEventUsage && ev.Usage != nil {
			u := *ev.Usage
			usageEvents = append(usageEvents, &u)
		}
	})
	if err != nil {
		t.Fatalf("StreamChat() error: %v", err)
	}

	// Verify top-level systemInstruction.
	sysInst := capturedBody["systemInstruction"].(map[string]any)
	sysParts := sysInst["parts"].([]any)
	if sysParts[0].(map[string]any)["text"] != "You are an SRE assistant." {
		t.Fatalf("systemInstruction mismatch: %+v", sysInst)
	}

	// Verify consecutive tool_results + mid-conversation system + follow-up user merged into ONE user entry.
	contents := capturedBody["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("contents len = %d, want 3 (strict user/model/user alternation); contents=%+v", len(contents), contents)
	}
	if contents[0].(map[string]any)["role"] != "user" ||
		contents[1].(map[string]any)["role"] != "model" ||
		contents[2].(map[string]any)["role"] != "user" {
		t.Fatalf("roles do not strictly alternate: %+v", contents)
	}

	mergedParts := contents[2].(map[string]any)["parts"].([]any)
	if len(mergedParts) != 4 {
		t.Fatalf("merged user parts len = %d, want 4; parts=%+v", len(mergedParts), mergedParts)
	}

	fr0 := mergedParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if fr0["id"] != "call_a" || fr0["response"].(map[string]any)["output"] != "ok-1" {
		t.Fatalf("merged part[0] mismatch: %+v", fr0)
	}
	fr1 := mergedParts[1].(map[string]any)["functionResponse"].(map[string]any)
	if fr1["id"] != "call_b" || fr1["response"].(map[string]any)["error"] != "permission denied" {
		t.Fatalf("merged part[1] error tool result mismatch: %+v", fr1)
	}
	sysPart := mergedParts[2].(map[string]any)
	if sysPart["text"] != SystemContextUpdatePrefix+"node n3 added to scope" {
		t.Fatalf("merged part[2] mid-system text = %v", sysPart["text"])
	}
	userPart := mergedParts[3].(map[string]any)
	if userPart["text"] != "summarize" {
		t.Fatalf("merged part[3] user text = %v", userPart["text"])
	}

	// Verify usageMetadata calculation: input = prompt - cached, output = candidates + thoughts.
	if resp.Usage == nil {
		t.Fatalf("expected non-nil Usage")
	}
	if resp.Usage.InputTokens != 650 ||
		resp.Usage.CacheReadTokens != 350 ||
		resp.Usage.OutputTokens != 200 ||
		resp.Usage.ReasoningTokens != 80 ||
		resp.Usage.TotalTokens != 1200 {
		t.Fatalf("Usage = %+v, want input=650 cache=350 output=200 reasoning=80 total=1200", resp.Usage)
	}
	if len(usageEvents) != 1 || *usageEvents[0] != *resp.Usage {
		t.Fatalf("usage events mismatch: %+v", usageEvents)
	}
}

func TestGeminiGenerateErrorHandlingPromptBlockTruncationAndCancel(t *testing.T) {
	t.Parallel()

	driver := NewGeminiGenerateDriver()

	t.Run("promptFeedback blockReason without candidates", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			geminiWriteSSEFrame(w, `{"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"Blocked due to unsafe prompt"}}`)
		}))
		defer srv.Close()

		var gotErrEvent string
		cfg := DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL + "/v1beta",
			APIKey:       "test-key",
			ModelID:      "gemini-2.5-pro",
			HTTPClient:   srv.Client(),
		}
		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "bad"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				gotErrEvent = ev.ErrorMessage
			}
		})
		if err == nil {
			t.Fatalf("expected error on promptFeedback.blockReason")
		}
		if !strings.Contains(err.Error(), "SAFETY") {
			t.Fatalf("error = %q, expected to contain blockReason SAFETY", err.Error())
		}
		if gotErrEvent == "" || !strings.Contains(gotErrEvent, "SAFETY") {
			t.Fatalf("expected StreamEventError containing SAFETY, got %q", gotErrEvent)
		}
	})

	t.Run("truncated stream missing finishReason", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			geminiWriteSSEFrame(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}`)
		}))
		defer srv.Close()

		var gotErrEvent string
		cfg := DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL + "/v1beta",
			APIKey:       "test-key",
			ModelID:      "gemini-2.5-pro",
			HTTPClient:   srv.Client(),
		}
		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, func(ev StreamEvent) {
			if ev.Type == StreamEventError {
				gotErrEvent = ev.ErrorMessage
			}
		})
		if err == nil {
			t.Fatalf("expected error on truncated SSE stream")
		}
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("expected errors.Is(err, ErrUpstream), got %v", err)
		}
		if gotErrEvent == "" {
			t.Fatalf("expected StreamEventError on truncated stream")
		}
	})

	t.Run("HTTP 401 and 429 redacted errors", func(t *testing.T) {
		t.Parallel()
		const leakedKey = "AIzaSyLeakedSecretValue9876543210"
		for _, tc := range []struct {
			name     string
			status   int
			body     string
			wantKind error
		}{
			{
				name:     "401 auth redacted",
				status:   http.StatusUnauthorized,
				body:     fmt.Sprintf(`{"error":{"code":401,"message":"API key not valid: %s","status":"UNAUTHENTICATED"}}`, leakedKey),
				wantKind: ErrAuth,
			},
			{
				name:     "429 rate limit",
				status:   http.StatusTooManyRequests,
				body:     `[{"error":{"code":429,"message":"Quota exceeded for model","status":"RESOURCE_EXHAUSTED"}}]`,
				wantKind: ErrRateLimit,
			},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				cfg := DriverConfig{
					ProviderType: store.ProviderTypeGemini,
					WireAPI:      store.WireAPIGeminiGenerate,
					BaseURL:      srv.URL + "/v1beta",
					APIKey:       leakedKey,
					ModelID:      "gemini-2.5-pro",
					HTTPClient:   srv.Client(),
				}
				_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
					Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
				}, nil)
				if err == nil {
					t.Fatalf("expected error for status %d", tc.status)
				}
				if !errors.Is(err, tc.wantKind) {
					t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantKind)
				}
				if strings.Contains(err.Error(), leakedKey) {
					t.Fatalf("error leaked raw API key: %s", err.Error())
				}
			})
		}
	})

	t.Run("in-band SSE error object", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			geminiWriteSSEFrame(w, `{"error":{"code":429,"message":"Rate limit hit mid-stream","status":"RESOURCE_EXHAUSTED"}}`)
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL + "/v1beta",
			APIKey:       "test-key",
			ModelID:      "gemini-2.5-pro",
			HTTPClient:   srv.Client(),
		}
		_, err := driver.StreamChat(context.Background(), cfg, ChatRequest{
			Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hi"}}}},
		}, nil)
		if !errors.Is(err, ErrRateLimit) {
			t.Fatalf("expected ErrRateLimit for in-band 429 error, got %v", err)
		}
	})

	t.Run("context cancel stops hanging stream without goroutine leak", func(t *testing.T) {
		started := make(chan struct{})
		serverObservedCancel := make(chan struct{})
		releaseSrv := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			geminiWriteSSEFrame(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"start"}]}}]}`)
			close(started)
			select {
			case <-r.Context().Done():
				close(serverObservedCancel)
			case <-releaseSrv:
			}
		}))
		defer func() {
			close(releaseSrv)
			srv.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cancelDone := make(chan struct{})
		go func() {
			defer close(cancelDone)
			<-started
			cancel()
		}()

		cfg := DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL + "/v1beta",
			APIKey:       "test-key",
			ModelID:      "gemini-2.5-pro",
			HTTPClient:   srv.Client(),
		}
		errCh := make(chan error, 1)
		go func() {
			_, err := driver.StreamChat(ctx, cfg, ChatRequest{
				Messages: []UnifiedMessage{{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "hang"}}}},
			}, nil)
			errCh <- err
		}()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("StreamChat did not abort promptly on context cancellation")
		}

		select {
		case <-cancelDone:
		case <-time.After(time.Second):
			t.Fatal("cancel goroutine did not exit")
		}

		select {
		case <-serverObservedCancel:
		case <-time.After(3 * time.Second):
			t.Fatal("server did not observe connection close after client context cancel")
		}
	})
}

func TestGeminiGenerateTestConnection(t *testing.T) {
	t.Parallel()

	driver := NewGeminiGenerateDriver()

	t.Run("ping tool supported", func(t *testing.T) {
		t.Parallel()
		var gotTools bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, gotTools = body["tools"]
			w.Header().Set("Content-Type", "text/event-stream")
			geminiWriteSSEFrame(w, `{"modelVersion":"gemini-3-flash-preview","candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"ping_1","name":"ping","args":{}}}]},"finishReason":"STOP"}]}`)
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL + "/v1beta",
			APIKey:       "test-key",
			ModelID:      "gemini-3-flash-preview",
			HTTPClient:   srv.Client(),
		}
		res, err := driver.TestConnection(context.Background(), cfg)
		if err != nil {
			t.Fatalf("TestConnection() error: %v", err)
		}
		if !gotTools {
			t.Fatalf("expected ping tool in probe request")
		}
		if !res.OK || !res.ToolCallingSupported || res.Model != "gemini-3-flash-preview" {
			t.Fatalf("unexpected ConnectionTestResult: %+v", res)
		}
	})

	t.Run("fallback when tools rejected with 400", func(t *testing.T) {
		t.Parallel()
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			attempts++
			if _, hasTools := body["tools"]; hasTools {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Function calling is not enabled for this model","status":"INVALID_ARGUMENT"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			geminiWriteSSEFrame(w, `{"modelVersion":"gemini-2.5-flash","candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}]}`)
		}))
		defer srv.Close()

		cfg := DriverConfig{
			ProviderType: store.ProviderTypeGemini,
			WireAPI:      store.WireAPIGeminiGenerate,
			BaseURL:      srv.URL + "/v1beta",
			APIKey:       "test-key",
			ModelID:      "gemini-2.5-flash",
			HTTPClient:   srv.Client(),
		}
		res, err := driver.TestConnection(context.Background(), cfg)
		if err != nil {
			t.Fatalf("TestConnection() fallback error: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2", attempts)
		}
		if !res.OK || res.ToolCallingSupported {
			t.Fatalf("unexpected fallback result: %+v", res)
		}
	})
}

func TestGeminiGenerateThoughtSignatureValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		sig  string
		want bool
	}{
		{"YWJj", true},
		{"YWJ=", true},
		{"YQ==", true},
		{"abc_def-1234", true},
		{"", false},
		{"abc", false},         // len % 4 != 0
		{"Y===", false},        // 3 trailing '='
		{"====", false},        // only '='
		{"YWJ=YWJ=", false},    // '=' in middle
		{"YWJ!==", false},      // illegal character
		{"YWJj\n", false},      // trailing newline
		{" YWJj", false},       // leading space
	}

	for _, tc := range cases {
		if got := geminiIsValidThoughtSignature(tc.sig); got != tc.want {
			t.Errorf("geminiIsValidThoughtSignature(%q) = %v, want %v", tc.sig, got, tc.want)
		}
	}
}

func TestGeminiGenerateOmitThinkingConfigBlocksProviderFallback(t *testing.T) {
	t.Parallel()

	providerConfigs := []struct {
		name           string
		thinkingLevel  ThinkingLevel
		thinkingBudget int
	}{
		{
			name:          "provider thinking_level=low",
			thinkingLevel: ThinkingLevelLow,
		},
		{
			name:           "provider thinking_budget=128",
			thinkingBudget: 128,
		},
		{
			name:           "provider thinking_level=low and thinking_budget=128",
			thinkingLevel:  ThinkingLevelLow,
			thinkingBudget: 128,
		},
	}

	for _, pc := range providerConfigs {
		for _, maxTok := range []int{64, 128} {
			t.Run(fmt.Sprintf("%s_maxTokens_%d", pc.name, maxTok), func(t *testing.T) {
				cfg := DriverConfig{
					ProviderType:   store.ProviderTypeGemini,
					WireAPI:        store.WireAPIGeminiGenerate,
					ModelID:        "gemini-2.5-pro",
					ThinkingLevel:  pc.thinkingLevel,
					ThinkingBudget: pc.thinkingBudget,
				}
				req := ChatRequest{
					Model:              "gemini-2.5-pro",
					MaxTokens:          maxTok,
					ThinkingLevel:      "",
					ThinkingBudget:     0,
					OmitThinkingConfig: true,
					Messages: []UnifiedMessage{
						{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "generate title"}}},
					},
				}

				payload := geminiBuildRequest("gemini-2.5-pro", cfg, req)
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Fatalf("json.Marshal(payload): %v", err)
				}
				rawStr := string(raw)
				if strings.Contains(rawStr, "thinkingConfig") || strings.Contains(rawStr, "thinkingBudget") || strings.Contains(rawStr, "2048") {
					t.Fatalf("L-08 FAILURE: serialized JSON must completely omit thinkingConfig, got: %s", rawStr)
				}

				var decoded map[string]any
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("json.Unmarshal: %v", err)
				}
				genCfg, ok := decoded["generationConfig"].(map[string]any)
				if !ok {
					t.Fatalf("expected generationConfig in JSON: %s", rawStr)
				}
				if gotMax, _ := genCfg["maxOutputTokens"].(float64); int(gotMax) != maxTok {
					t.Fatalf("maxOutputTokens = %v, want %d (json=%s)", genCfg["maxOutputTokens"], maxTok, rawStr)
				}
				if _, exists := genCfg["thinkingConfig"]; exists {
					t.Fatalf("L-08 FAILURE: thinkingConfig key must not exist in generationConfig: %s", rawStr)
				}
			})
		}
	}
}
