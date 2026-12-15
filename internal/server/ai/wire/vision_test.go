package wire

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func boolPtrTest(v bool) *bool { return &v }

func TestContentBlock_ImageJSONNeverLeaksBinaryOrBase64(t *testing.T) {
	rawBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x01, 0x02, 0x03}
	b64 := base64.StdEncoding.EncodeToString(rawBytes)

	blk := ContentBlock{
		Type:         BlockTypeImage,
		AttachmentID: "att_0123456789abcdef0123456789abcdef",
		MIMEType:     "image/png",
		Width:        1920,
		Height:       1080,
		SizeBytes:    412830,
		Filename:     "grafana-cpu-spike.png",
		ImageDetail:  "high",
		ImageData:    rawBytes,
		ImageBase64:  b64,
	}

	encoded, err := json.Marshal(blk)
	if err != nil {
		t.Fatalf("marshal ContentBlock: %v", err)
	}
	jsonStr := string(encoded)

	if strings.Contains(jsonStr, b64) {
		t.Fatalf("ContentBlock JSON leaked ImageBase64: %s", jsonStr)
	}
	if strings.Contains(jsonStr, "ImageData") || strings.Contains(jsonStr, "image_data") ||
		strings.Contains(jsonStr, "ImageBase64") || strings.Contains(jsonStr, "image_base64") {
		t.Fatalf("ContentBlock JSON must never emit runtime image payload fields: %s", jsonStr)
	}

	var decoded ContentBlock
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal ContentBlock: %v", err)
	}
	if decoded.Type != BlockTypeImage ||
		decoded.AttachmentID != blk.AttachmentID ||
		decoded.MIMEType != "image/png" ||
		decoded.Width != 1920 ||
		decoded.Height != 1080 ||
		decoded.SizeBytes != 412830 ||
		decoded.Filename != "grafana-cpu-spike.png" ||
		decoded.ImageDetail != "high" {
		t.Fatalf("metadata round-trip mismatch: got %+v", decoded)
	}
	if len(decoded.ImageData) != 0 || decoded.ImageBase64 != "" {
		t.Fatalf("expected runtime image payload fields to remain empty after unmarshal")
	}
}

func TestTransformMessages_NonVisionDowngradeDeterministicAndNonMutating(t *testing.T) {
	origBytes := []byte("fake-png-bytes")
	input := []UnifiedMessage{
		{
			Role: RoleUser,
			Blocks: []ContentBlock{
				{
					Type:         BlockTypeImage,
					AttachmentID: "att_1",
					MIMEType:     "image/png",
					Width:        1920,
					Height:       1080,
					Filename:     "grafana-cpu-spike.png",
					ImageData:    origBytes,
				},
				{
					Type:         BlockTypeImage,
					AttachmentID: "att_2",
					MIMEType:     "image/webp",
					Width:        800,
					Height:       600,
					ImageBase64:  "d2VicA==",
				},
				{
					Type: BlockTypeText,
					Text: "帮我看看这两张截图",
				},
			},
		},
	}

	got := TransformMessages(input, TransformTarget{
		ProviderType:   store.ProviderTypeDeepSeek,
		WireAPI:        store.WireAPIOpenAIChat,
		ModelID:        "deepseek-reasoner",
		SupportsVision: false,
	})

	// Caller input must remain untouched.
	if input[0].Blocks[0].Type != BlockTypeImage || input[0].Blocks[1].Type != BlockTypeImage {
		t.Fatalf("TransformMessages mutated caller input blocks")
	}
	if !bytes.Equal(input[0].Blocks[0].ImageData, origBytes) {
		t.Fatalf("TransformMessages mutated caller ImageData")
	}

	if len(got) != 1 || len(got[0].Blocks) != 3 {
		t.Fatalf("unexpected transformed message shape: %+v", got)
	}
	wantWithFile := "[历史图片已省略：当前模型不支持视觉输入 (grafana-cpu-spike.png, image/png, 1920x1080)]"
	wantNoFile := "[历史图片已省略：当前模型不支持视觉输入 (image/webp, 800x600)]"

	if got[0].Blocks[0].Type != BlockTypeText || got[0].Blocks[0].Text != wantWithFile {
		t.Errorf("block[0] = %+v, want text %q", got[0].Blocks[0], wantWithFile)
	}
	if got[0].Blocks[1].Type != BlockTypeText || got[0].Blocks[1].Text != wantNoFile {
		t.Errorf("block[1] = %+v, want text %q", got[0].Blocks[1], wantNoFile)
	}
	if got[0].Blocks[2].Type != BlockTypeText || got[0].Blocks[2].Text != "帮我看看这两张截图" {
		t.Errorf("block[2] = %+v, want original user text", got[0].Blocks[2])
	}
}

func TestTransformMessages_ImageOnlyUserPromptAndLastNonEmptyUserIdx(t *testing.T) {
	// 1. Vision-capable target injects DefaultImageOnlyUserPrompt for image-only user messages (and is idempotent).
	imgOnly := []UnifiedMessage{
		{
			Role: RoleUser,
			Blocks: []ContentBlock{
				{
					Type:        BlockTypeImage,
					MIMEType:    "image/png",
					ImageBase64: "AQID",
				},
			},
		},
	}

	got1 := TransformMessages(imgOnly, TransformTarget{
		ProviderType:   store.ProviderTypeClaude,
		WireAPI:        store.WireAPIAnthropicMessages,
		ModelID:        "claude-sonnet-4-6",
		SupportsVision: true,
	})
	if len(got1) != 1 || len(got1[0].Blocks) != 2 {
		t.Fatalf("expected 2 blocks (guide text + image), got %+v", got1)
	}
	if got1[0].Blocks[0].Type != BlockTypeText || got1[0].Blocks[0].Text != DefaultImageOnlyUserPrompt {
		t.Fatalf("expected guide text block first, got %+v", got1[0].Blocks[0])
	}
	if got1[0].Blocks[1].Type != BlockTypeImage {
		t.Fatalf("expected image block preserved after guide text, got %+v", got1[0].Blocks[1])
	}

	// Idempotent second pass must not duplicate DefaultImageOnlyUserPrompt.
	got2 := TransformMessages(got1, TransformTarget{
		ProviderType:   store.ProviderTypeClaude,
		WireAPI:        store.WireAPIAnthropicMessages,
		ModelID:        "claude-sonnet-4-6",
		SupportsVision: true,
	})
	if len(got2[0].Blocks) != 2 {
		t.Fatalf("second TransformMessages pass duplicated guiding text: %+v", got2[0].Blocks)
	}

	// 2. findLastNonEmptyUserIdx treats image-only user turn as non-empty (critical for DeepSeek turn boundary).
	dsOrigin := &MessageOrigin{
		ProviderType: store.ProviderTypeDeepSeek,
		WireAPI:      store.WireAPIOpenAIChat,
		ModelID:      "deepseek-reasoner",
	}
	history := []UnifiedMessage{
		{Role: RoleUser, Blocks: []ContentBlock{{Type: BlockTypeText, Text: "turn 1"}}},
		{
			Role:   RoleAssistant,
			Origin: dsOrigin,
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "historical reasoning", ThinkingSignature: DeepSeekReasoningSignature},
				{Type: BlockTypeText, Text: "turn 1 answer"},
			},
		},
		{
			Role: RoleUser,
			Blocks: []ContentBlock{
				{Type: BlockTypeImage, MIMEType: "image/png", Width: 640, Height: 480, ImageBase64: "AQID"},
			},
		},
		{
			Role:   RoleAssistant,
			Origin: dsOrigin,
			Blocks: []ContentBlock{
				{Type: BlockTypeThinking, Thinking: "current turn reasoning", ThinkingSignature: DeepSeekReasoningSignature},
				{Type: BlockTypeToolCall, ToolCallID: "call_1", ToolName: "execute_command", Arguments: `{"command":"uptime"}`},
			},
		},
		{
			Role: RoleToolResult,
			Blocks: []ContentBlock{
				{Type: BlockTypeToolResult, ToolCallID: "call_1", ToolName: "execute_command", ToolResultText: "up 10 days"},
			},
		},
	}

	if idx := findLastNonEmptyUserIdx(history); idx != 2 {
		t.Fatalf("findLastNonEmptyUserIdx() = %d, want 2 (image-only user turn)", idx)
	}

	transformedDS := TransformMessages(history, TransformTarget{
		ProviderType:                          store.ProviderTypeDeepSeek,
		WireAPI:                               store.WireAPIOpenAIChat,
		ModelID:                               "deepseek-reasoner",
		SupportsVision:                        false,
		RequiresReasoningContentOnCurrentTurn: true,
		StripReasoningOnHistoricalTurns:       true,
	})
	// Turn 1 assistant (before image-only turn 2) must have historical reasoning stripped.
	for _, b := range transformedDS[1].Blocks {
		if b.Type == BlockTypeThinking {
			t.Fatalf("expected historical assistant reasoning before image-only user turn to be stripped")
		}
	}
	// Turn 2 assistant (after image-only turn 2) must keep current-turn reasoning.
	foundCurrentThinking := false
	for _, b := range transformedDS[3].Blocks {
		if b.Type == BlockTypeThinking && b.Thinking == "current turn reasoning" {
			foundCurrentThinking = true
		}
	}
	if !foundCurrentThinking {
		t.Fatalf("expected current-turn assistant reasoning after image-only user turn to be preserved")
	}
}

func TestOpenAIChat_MultimodalSerializationDeterminismAndEphemeralTail(t *testing.T) {
	imgBytes := []byte("png-pixel-data")
	wantB64 := base64.StdEncoding.EncodeToString(imgBytes)
	wantURI := "data:image/png;base64," + wantB64

	// 1. Plain-text user message (including downgraded multi-text) stays string content.
	downgradedPayload := oaiChatBuildRequestPayload(DriverConfig{
		ProviderType:   store.ProviderTypeDeepSeek,
		ModelID:        "deepseek-chat",
		SupportsVision: boolPtrTest(false),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeImage, MIMEType: "image/png", Width: 100, Height: 200, Filename: "err.png", ImageData: imgBytes},
					{Type: BlockTypeText, Text: "分析报错"},
				},
			},
		},
		EphemeralTail: "[实时快照] node=web-01",
	}, "deepseek-chat")

	msgs := downgradedPayload["messages"].([]map[string]any)
	contentStr, ok := msgs[0]["content"].(string)
	if !ok {
		t.Fatalf("expected downgraded openai_chat user content to be string, got %T", msgs[0]["content"])
	}
	wantPlain := "[历史图片已省略：当前模型不支持视觉输入 (err.png, image/png, 100x200)]\n分析报错\n\n[实时快照] node=web-01"
	if contentStr != wantPlain {
		t.Fatalf("downgraded openai_chat content = %q, want %q", contentStr, wantPlain)
	}

	// 2. Multimodal user message serializes deterministic struct array AND preserves array with EphemeralTail.
	req := ChatRequest{
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeImage, MIMEType: "image/png", ImageData: imgBytes}, // tests lazy base64 encoding + default detail="auto"
					{Type: BlockTypeText, Text: "帮我查一下 OOM 原因"},
				},
			},
		},
		EphemeralTail: "[实时快照] cpu=95%",
	}
	cfg := DriverConfig{
		ProviderType:   store.ProviderTypeOpenAI,
		ModelID:        "gpt-4o",
		SupportsVision: boolPtrTest(true),
	}

	raw1, err := json.Marshal(oaiChatBuildRequestPayload(cfg, req, "gpt-4o"))
	if err != nil {
		t.Fatalf("marshal payload 1: %v", err)
	}
	raw2, err := json.Marshal(oaiChatBuildRequestPayload(cfg, req, "gpt-4o"))
	if err != nil {
		t.Fatalf("marshal payload 2: %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("openai_chat multimodal serialization is not byte-deterministic")
	}

	wantImagePartJSON := `{"type":"image_url","image_url":{"url":"` + wantURI + `","detail":"auto"}}`
	wantUserTextJSON := `{"type":"text","text":"帮我查一下 OOM 原因"}`
	wantEphemTextJSON := `{"type":"text","text":"[实时快照] cpu=95%"}`
	wantContentArray := `[` + wantImagePartJSON + `,` + wantUserTextJSON + `,` + wantEphemTextJSON + `]`

	if !strings.Contains(string(raw1), `"content":`+wantContentArray) {
		t.Fatalf("openai_chat multimodal content JSON mismatch.\ngot:  %s\nwant substring: %s", string(raw1), `"content":`+wantContentArray)
	}
}

func TestOpenAIResponses_MultimodalSerializationAndEphemeralTail(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("jpeg-bytes"))
	wantURI := "data:image/jpeg;base64," + b64

	for _, codexMode := range []bool{false, true} {
		payload, _, _ := oaiRespBuildRequest(DriverConfig{
			ProviderType:   store.ProviderTypeCodex,
			ModelID:        "gpt-5.4",
			SupportsVision: boolPtrTest(true),
			Compat:         CompatFlags{CodexMode: codexMode},
		}, ChatRequest{
			Messages: []UnifiedMessage{
				{
					Role: RoleUser,
					Blocks: []ContentBlock{
						{Type: BlockTypeImage, MIMEType: "image/jpeg", ImageDetail: "high", ImageBase64: b64},
						{Type: BlockTypeText, Text: "检查负载曲线"},
					},
				},
			},
			EphemeralTail: "[实时状态] load=12.4",
		}, "gpt-5.4", codexMode)

		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("codex=%v marshal payload: %v", codexMode, err)
		}

		wantContent := `[{"type":"input_image","image_url":"` + wantURI + `","detail":"high"},{"type":"input_text","text":"检查负载曲线"},{"type":"input_text","text":"[实时状态] load=12.4"}]`
		if !strings.Contains(string(raw), `"content":`+wantContent) {
			t.Fatalf("codex=%v openai_responses content mismatch.\ngot:  %s\nwant substring: %s", codexMode, string(raw), `"content":`+wantContent)
		}
	}
}

func TestAnthropicMessages_MultimodalRawBase64AndBP3OnImageBlock(t *testing.T) {
	imgBytes := []byte("anthropic-png-bytes")
	wantB64 := base64.StdEncoding.EncodeToString(imgBytes)

	payload, _ := anthBuildRequest(DriverConfig{
		ProviderType:   store.ProviderTypeClaude,
		ModelID:        "claude-sonnet-4-6",
		PromptCaching:  boolPtrTest(true),
		SupportsVision: boolPtrTest(true),
	}, ChatRequest{
		SystemPrompt: "You are an SRE assistant.",
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					// Pure-image user message (no user text) followed by EphemeralTail.
					{Type: BlockTypeImage, MIMEType: "image/png", ImageData: imgBytes},
				},
			},
		},
		EphemeralTail: "[实时集群状态快照] cpu=99%",
	}, "claude-sonnet-4-6")

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal anthropic payload: %v", err)
	}
	rawStr := string(raw)

	// Anthropic must use raw Base64 (NEVER data: URI prefix).
	if strings.Contains(rawStr, "data:image/png;base64,") {
		t.Fatalf("anthropic payload must not contain data: URI prefix: %s", rawStr)
	}

	// Verify BP3 cache_control is anchored on the static image block, NOT on EphemeralTail.
	wantImageBlock := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + wantB64 + `"},"cache_control":{"type":"ephemeral"}}`
	if !strings.Contains(rawStr, wantImageBlock) {
		t.Fatalf("expected BP3 cache_control anchored on anthImageBlock.\ngot:  %s\nwant substring: %s", rawStr, wantImageBlock)
	}

	wantEphemWithoutCC := `{"type":"text","text":"[实时集群状态快照] cpu=99%"}`
	if !strings.Contains(rawStr, wantEphemWithoutCC) {
		t.Fatalf("expected ephemeral tail block without cache_control.\ngot:  %s\nwant substring: %s", rawStr, wantEphemWithoutCC)
	}
}

func TestGeminiGenerate_MultimodalInlineDataRawBase64(t *testing.T) {
	imgBytes := []byte("gemini-webp-bytes")
	wantB64 := base64.StdEncoding.EncodeToString(imgBytes)

	payload := geminiBuildRequest("gemini-2.5-pro", DriverConfig{
		ProviderType:   store.ProviderTypeGemini,
		ModelID:        "gemini-2.5-pro",
		SupportsVision: boolPtrTest(true),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "请分析截图"},
					{Type: BlockTypeImage, MIMEType: "image/webp", ImageData: imgBytes},
				},
			},
		},
	})

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal gemini payload: %v", err)
	}
	rawStr := string(raw)

	if strings.Contains(rawStr, "data:image/webp;base64,") {
		t.Fatalf("gemini payload must not contain data: URI prefix: %s", rawStr)
	}

	wantParts := `[{"text":"请分析截图"},{"inlineData":{"mimeType":"image/webp","data":"` + wantB64 + `"}}]`
	if !strings.Contains(rawStr, `"parts":`+wantParts) {
		t.Fatalf("gemini inlineData mismatch.\ngot:  %s\nwant substring: %s", rawStr, `"parts":`+wantParts)
	}
}

func TestOllamaChat_MultimodalRawBase64MultiTextAndAdjacentMerge(t *testing.T) {
	b64One := base64.StdEncoding.EncodeToString([]byte("img-one"))
	b64Two := base64.StdEncoding.EncodeToString([]byte("img-two"))

	payload := ollamaBuildRequest(DriverConfig{
		ProviderType:   store.ProviderTypeOllamaPro,
		ModelID:        "qwen2.5vl:7b",
		SupportsVision: boolPtrTest(true),
	}, ChatRequest{
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "第一段说明"},
					{Type: BlockTypeText, Text: "第二段说明"},
					{Type: BlockTypeImage, MIMEType: "image/png", ImageBase64: b64One},
				},
			},
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "补充截图"},
					{Type: BlockTypeImage, MIMEType: "image/jpeg", ImageData: []byte("img-two")},
				},
			},
		},
	}, "qwen2.5vl:7b")

	if len(payload.Messages) != 1 {
		t.Fatalf("expected adjacent user messages to merge into 1 ollamaMessage, got %d: %+v", len(payload.Messages), payload.Messages)
	}
	msg := payload.Messages[0]
	wantContent := "第一段说明\n第二段说明\n补充截图"
	if msg.Content != wantContent {
		t.Errorf("ollama merged content = %q, want %q", msg.Content, wantContent)
	}
	if len(msg.Images) != 2 || msg.Images[0] != b64One || msg.Images[1] != b64Two {
		t.Errorf("ollama merged images = %+v, want [%q, %q]", msg.Images, b64One, b64Two)
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal ollama payload: %v", err)
	}
	if strings.Contains(string(raw), "data:image/") {
		t.Fatalf("ollama images must be raw base64 without data: prefix: %s", string(raw))
	}
}

func TestClassifyAPIError_VisionPayloadTooLargeAndContextLength(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantKind   error
	}{
		{
			name:       "openai 400 does not support image",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"Model deepseek-chat does not support image input.","type":"invalid_request_error"}}`,
			wantKind:   ErrVisionNotSupported,
		},
		{
			name:       "gateway 400 vision not supported",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"vision not supported for this deployment","code":"vision_not_supported"}}`,
			wantKind:   ErrVisionNotSupported,
		},
		{
			name:       "openai_compat 400 image_url unsupported",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"Invalid content type: image_url is not supported by this model"}}`,
			wantKind:   ErrVisionNotSupported,
		},
		{
			name:       "ollama 400 multimodal unsupported",
			statusCode: http.StatusBadRequest,
			body:       `{"error":"model does not support multimodal inputs"}`,
			wantKind:   ErrVisionNotSupported,
		},
		{
			name:       "gateway 400 chinese vision unsupported",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"当前所选模型不支持图片输入"}}`,
			wantKind:   ErrVisionNotSupported,
		},
		{
			name:       "anthropic 400 image exceeds 5MB",
			statusCode: http.StatusBadRequest,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"messages.0.content.0.image.source.base64.data: image exceeds 5 MB maximum: 6200000 bytes > 5242880 bytes"}}`,
			wantKind:   ErrPayloadTooLarge,
		},
		{
			name:       "http 413 payload too large",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"type":"request_too_large","message":"Request exceeds the maximum size"}}`,
			wantKind:   ErrPayloadTooLarge,
		},
		{
			name:       "http 413 reverse proxy html/plain",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       `413 Request Entity Too Large`,
			wantKind:   ErrPayloadTooLarge,
		},
		{
			name:       "gemini 400 payload size exceeds limit",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"Request payload size exceeds the limit: 20971520 bytes.","status":"INVALID_ARGUMENT"}}`,
			wantKind:   ErrPayloadTooLarge,
		},
		{
			name:       "openai 400 pure context length still ErrContextLength",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"This model's maximum context length is 128000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			wantKind:   ErrContextLength,
		},
		{
			name:       "anthropic 400 prompt too long still ErrContextLength",
			statusCode: http.StatusBadRequest,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
			wantKind:   ErrContextLength,
		},
		{
			name:       "http 413 explicit token context length still ErrContextLength",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       `{"error":{"message":"Input token count exceeds the maximum context length of 128000 tokens"}}`,
			wantKind:   ErrContextLength,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ParseAPIError(tc.statusCode, strings.NewReader(tc.body))
			if !errors.Is(err, tc.wantKind) {
				t.Fatalf("ParseAPIError(%d, %s) got %v, want errors.Is(_, %v)", tc.statusCode, tc.body, err, tc.wantKind)
			}
		})
	}
}
