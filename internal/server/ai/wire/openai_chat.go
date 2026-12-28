package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

var _ Driver = (*OpenAIChatDriver)(nil)

const (
	oaiChatReasoningFieldContent = "reasoning_content"
	oaiChatReasoningFieldPlain   = "reasoning"
	oaiChatReasoningFieldText    = "reasoning_text"
)

// OpenAIChatDriver implements Driver for the OpenAI Chat Completions SSE wire
// protocol (`POST /chat/completions`), supporting standard OpenAI, DeepSeek,
// Qwen, OpenCode Go, and OpenAI-compatible gateways.
type OpenAIChatDriver struct{}

// NewOpenAIChatDriver constructs a stateless OpenAIChatDriver.
func NewOpenAIChatDriver() *OpenAIChatDriver {
	return &OpenAIChatDriver{}
}

// WireAPI returns store.WireAPIOpenAIChat.
func (d *OpenAIChatDriver) WireAPI() store.WireAPI {
	return store.WireAPIOpenAIChat
}

type oaiChatTool struct {
	Type     string          `json:"type"`
	Function oaiChatFunction `json:"function"`
}

type oaiChatFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type oaiChatWireToolCall struct {
	ID       string                  `json:"id"`
	Type     string                  `json:"type"`
	Function oaiChatWireToolCallFunc `json:"function"`
}

type oaiChatWireToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaiChatTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type oaiChatImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type oaiChatImagePart struct {
	Type     string          `json:"type"`
	ImageURL oaiChatImageURL `json:"image_url"`
}

type oaiChatStreamChunk struct {
	ID      string              `json:"id"`
	Model   string              `json:"model"`
	Choices []oaiChatChoice     `json:"choices"`
	Usage   *oaiChatStreamUsage `json:"usage"`
	Error   json.RawMessage     `json:"error"`
}

type oaiChatChoice struct {
	Index        int           `json:"index"`
	Delta        oaiChatDelta  `json:"delta"`
	FinishReason *string       `json:"finish_reason"`
}

type oaiChatDelta struct {
	Role             string                   `json:"role"`
	Content          string                   `json:"content"`
	ReasoningContent string                   `json:"reasoning_content"`
	Reasoning        string                   `json:"reasoning"`
	ReasoningText    string                   `json:"reasoning_text"`
	ToolCalls        []oaiChatToolCallDelta   `json:"tool_calls"`
}

type oaiChatToolCallDelta struct {
	Index    *int                     `json:"index"`
	ID       string                   `json:"id"`
	Type     string                   `json:"type"`
	Function *oaiChatToolCallFuncDelta `json:"function"`
}

type oaiChatToolCallFuncDelta struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaiChatStreamUsage struct {
	PromptTokens         int `json:"prompt_tokens"`
	CompletionTokens     int `json:"completion_tokens"`
	TotalTokens          int `json:"total_tokens"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type oaiChatToolCallState struct {
	upstreamIdx int
	blockIdx    int
	id          string
	name        string
	argsBuf     strings.Builder
}

// StreamChat executes a streaming OpenAI Chat Completions request, emitting
// normalized StreamEvent callbacks and returning the ordered assembled response.
func (d *OpenAIChatDriver) StreamChat(
	ctx context.Context,
	cfg DriverConfig,
	req ChatRequest,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	model := oaiChatResolveModel(cfg, req)
	if model == "" {
		return nil, fmt.Errorf("openai_chat: empty model_id: %w", ErrInvalidRequest)
	}

	endpointURL, err := NormalizeEndpointURL(store.WireAPIOpenAIChat, cfg.BaseURL, model, false)
	if err != nil {
		return nil, fmt.Errorf("openai_chat: %w", err)
	}

	payload := oaiChatBuildRequestPayload(cfg, req, model)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("openai_chat: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("openai_chat: build http request: %w", err)
	}
	oaiChatApplyHeaders(httpReq, cfg, req)

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		return nil, fmt.Errorf("openai_chat: http client is required: %w", ErrInvalidRequest)
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai_chat: send request: %w", err)
	}

	closeBody := sync.OnceFunc(func() {
		_ = resp.Body.Close()
	})
	defer closeBody()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		apiErr := ParseAPIError(resp.StatusCode, resp.Body)
		return nil, fmt.Errorf("openai_chat: %w", apiErr)
	}

	// Ensure context cancellation immediately unblocks any pending Read on resp.Body
	// without leaking goroutines or file descriptors when the stream completes normally.
	streamDone := make(chan struct{})
	defer close(streamDone)
	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				closeBody()
			case <-streamDone:
			}
		}()
	}

	emit := func(ev StreamEvent) {
		if onEvent != nil {
			onEvent(ev)
		}
	}

	emit(StreamEvent{Type: StreamEventStart})

	var (
		blocks           []ContentBlock
		thinkingBlockIdx = -1
		textBlockIdx     = -1
		thinkingBuf      strings.Builder
		textBuf          strings.Builder
		toolCallMap      = make(map[int]*oaiChatToolCallState)
		toolCallOrder    []int

		respID          string
		respModel       string
		rawStopReason   string
		sawFinishReason bool
		sawDone         bool
		usage           *TokenUsage
	)

	closeThinking := func() {
		if thinkingBlockIdx >= 0 {
			blocks[thinkingBlockIdx].Thinking = thinkingBuf.String()
			thinkingBuf.Reset()
			emit(StreamEvent{
				Type:       StreamEventThinkingEnd,
				BlockIndex: thinkingBlockIdx,
			})
			thinkingBlockIdx = -1
		}
	}

	closeText := func() {
		if textBlockIdx >= 0 {
			blocks[textBlockIdx].Text = textBuf.String()
			textBuf.Reset()
			emit(StreamEvent{
				Type:       StreamEventTextEnd,
				BlockIndex: textBlockIdx,
			})
			textBlockIdx = -1
		}
	}

	decoder := NewSSEDecoder(resp.Body)
	for {
		sseEv, nextErr := decoder.Next(ctx)
		if nextErr != nil {
			if errors.Is(nextErr, io.EOF) {
				break
			}
			if ctx != nil && ctx.Err() != nil {
				return nil, fmt.Errorf("openai_chat: stream canceled: %w", ctx.Err())
			}
			return nil, fmt.Errorf("openai_chat: read sse stream: %w", nextErr)
		}

		data := strings.TrimSpace(sseEv.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}

		if strings.EqualFold(strings.TrimSpace(sseEv.Event), "error") {
			apiErr := oaiChatParseInBandError(data)
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: apiErr.Message,
			})
			return nil, fmt.Errorf("openai_chat: stream error: %w", apiErr)
		}

		var chunk oaiChatStreamChunk
		if unmarshalErr := json.Unmarshal([]byte(data), &chunk); unmarshalErr != nil {
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: "malformed SSE JSON chunk",
			})
			return nil, fmt.Errorf("openai_chat: decode sse chunk: %w", unmarshalErr)
		}

		if oaiChatHasJSONError(chunk.Error) {
			apiErr := oaiChatParseInBandError(data)
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: apiErr.Message,
			})
			return nil, fmt.Errorf("openai_chat: stream error: %w", apiErr)
		}

		if respID == "" && strings.TrimSpace(chunk.ID) != "" {
			respID = strings.TrimSpace(chunk.ID)
		}
		if respModel == "" && strings.TrimSpace(chunk.Model) != "" {
			respModel = strings.TrimSpace(chunk.Model)
		}

		if parsedUsage := oaiChatParseUsage(chunk.Usage); parsedUsage != nil {
			usage = parsedUsage
			usageCopy := *parsedUsage
			emit(StreamEvent{
				Type:  StreamEventUsage,
				Usage: &usageCopy,
			})
		}

		if len(chunk.Choices) == 0 {
			continue
		}

		choice := chunk.Choices[0]
		delta := choice.Delta

		// 1. Reasoning / thinking deltas (strict priority, never double-count aliases in one frame).
		if thinkDelta, fieldName := oaiChatExtractReasoningDelta(delta); thinkDelta != "" {
			closeText()
			if thinkingBlockIdx < 0 {
				sig := fieldName
				if norm := strings.TrimSpace(cfg.Compat.NormalizeReasoningField); norm != "" {
					sig = norm
				}
				blocks = append(blocks, ContentBlock{
					Type:              BlockTypeThinking,
					ThinkingSignature: sig,
				})
				thinkingBlockIdx = len(blocks) - 1
				emit(StreamEvent{
					Type:       StreamEventThinkingStart,
					BlockIndex: thinkingBlockIdx,
				})
			}
			thinkingBuf.WriteString(thinkDelta)
			emit(StreamEvent{
				Type:       StreamEventThinkingDelta,
				BlockIndex: thinkingBlockIdx,
				ThinkDelta: thinkDelta,
			})
		}

		// 2. Text content deltas.
		if delta.Content != "" {
			closeThinking()
			if textBlockIdx < 0 {
				blocks = append(blocks, ContentBlock{
					Type: BlockTypeText,
				})
				textBlockIdx = len(blocks) - 1
				emit(StreamEvent{
					Type:       StreamEventTextStart,
					BlockIndex: textBlockIdx,
				})
			}
			textBuf.WriteString(delta.Content)
			emit(StreamEvent{
				Type:       StreamEventTextDelta,
				BlockIndex: textBlockIdx,
				TextDelta:  delta.Content,
			})
		}

		// 3. Tool call deltas (track multiple concurrent indices).
		if len(delta.ToolCalls) > 0 {
			closeThinking()
			closeText()
			for pos, tcDelta := range delta.ToolCalls {
				idx := pos
				if tcDelta.Index != nil {
					idx = *tcDelta.Index
				}
				state, exists := toolCallMap[idx]
				if !exists {
					blocks = append(blocks, ContentBlock{
						Type: BlockTypeToolCall,
					})
					blockIdx := len(blocks) - 1
					state = &oaiChatToolCallState{
						upstreamIdx: idx,
						blockIdx:    blockIdx,
					}
					if tcDelta.ID != "" {
						state.id = tcDelta.ID
					}
					if tcDelta.Function != nil && tcDelta.Function.Name != "" {
						state.name = tcDelta.Function.Name
					}
					toolCallMap[idx] = state
					toolCallOrder = append(toolCallOrder, idx)
					emit(StreamEvent{
						Type:       StreamEventToolCallStart,
						BlockIndex: state.blockIdx,
						ToolCallID: state.id,
						ToolName:   state.name,
					})
				} else {
					if state.id == "" && tcDelta.ID != "" {
						state.id = tcDelta.ID
					}
					if state.name == "" && tcDelta.Function != nil && tcDelta.Function.Name != "" {
						state.name = tcDelta.Function.Name
					}
				}

				if tcDelta.Function != nil && tcDelta.Function.Arguments != "" {
					state.argsBuf.WriteString(tcDelta.Function.Arguments)
					emit(StreamEvent{
						Type:       StreamEventToolCallDelta,
						BlockIndex: state.blockIdx,
						ToolCallID: state.id,
						ToolName:   state.name,
						ArgsDelta:  tcDelta.Function.Arguments,
					})
				}
			}
		}

		if choice.FinishReason != nil {
			if fr := strings.TrimSpace(*choice.FinishReason); fr != "" {
				rawStopReason = fr
				sawFinishReason = true
			}
		}
	}

	if ctx != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("openai_chat: stream canceled: %w", ctx.Err())
	}

	if !sawDone && !sawFinishReason {
		emit(StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: "stream ended unexpectedly before finish_reason or [DONE]",
		})
		return nil, fmt.Errorf("openai_chat: premature EOF without finish_reason or [DONE]: %w", ErrUpstream)
	}

	closeThinking()
	closeText()

	for _, idx := range toolCallOrder {
		state := toolCallMap[idx]
		if state.id == "" {
			state.id = fmt.Sprintf("call_%d", state.upstreamIdx)
		}
		args := strings.TrimSpace(state.argsBuf.String())
		if args == "" {
			args = "{}"
		}
		blocks[state.blockIdx] = ContentBlock{
			Type:       BlockTypeToolCall,
			ToolCallID: state.id,
			ToolName:   state.name,
			Arguments:  args,
		}
		tcCopy := blocks[state.blockIdx]
		emit(StreamEvent{
			Type:       StreamEventToolCallEnd,
			BlockIndex: state.blockIdx,
			ToolCallID: tcCopy.ToolCallID,
			ToolName:   tcCopy.ToolName,
			ToolCall:   &tcCopy,
		})
	}

	stopReason := oaiChatMapFinishReason(rawStopReason, len(toolCallOrder) > 0)
	emit(StreamEvent{
		Type:       StreamEventDone,
		StopReason: stopReason,
	})

	finalModel := respModel
	if finalModel == "" {
		finalModel = model
	}

	return &ChatResponse{
		ID:            respID,
		Model:         finalModel,
		Blocks:        blocks,
		StopReason:    stopReason,
		RawStopReason: rawStopReason,
		Usage:         usage,
		Origin: MessageOrigin{
			ProviderType: cfg.ProviderType,
			WireAPI:      store.WireAPIOpenAIChat,
			ModelID:      model,
			ResponseID:   respID,
		},
	}, nil
}

// TestConnection verifies endpoint reachability and tool-calling support via a
// minimal streaming probe, falling back to a plain-text probe when the endpoint
// rejects `tools` with HTTP 400.
func (d *OpenAIChatDriver) TestConnection(ctx context.Context, cfg DriverConfig) (*ConnectionTestResult, error) {
	start := time.Now()
	model := strings.TrimSpace(cfg.ModelID)

	probeReq := ChatRequest{
		Model:     model,
		MaxTokens: 32,
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "Reply with OK."},
				},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "ping",
				Description: "Connectivity probe tool.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"echo": map[string]any{
							"type":        "string",
							"description": "Echo text",
						},
					},
				},
			},
		},
		ToolChoice: "auto",
	}

	resp, err := d.StreamChat(ctx, cfg, probeReq, nil)
	if err == nil {
		resolvedModel := model
		if resp != nil && strings.TrimSpace(resp.Model) != "" {
			resolvedModel = resp.Model
		}
		return &ConnectionTestResult{
			OK:                   true,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                resolvedModel,
			ToolCallingSupported: true,
			Message:              "connection succeeded with tool calling support",
		}, nil
	}

	if oaiChatIsUnsupportedToolsError(err) {
		fallbackReq := probeReq
		fallbackReq.Tools = nil
		fallbackReq.ToolChoice = ""

		fallbackResp, fallbackErr := d.StreamChat(ctx, cfg, fallbackReq, nil)
		if fallbackErr != nil {
			return nil, fmt.Errorf("openai_chat: test connection fallback: %w", fallbackErr)
		}

		resolvedModel := model
		if fallbackResp != nil && strings.TrimSpace(fallbackResp.Model) != "" {
			resolvedModel = fallbackResp.Model
		}
		return &ConnectionTestResult{
			OK:                   true,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                resolvedModel,
			ToolCallingSupported: false,
			Message:              "connection succeeded without tool calling support",
		}, nil
	}

	return nil, fmt.Errorf("openai_chat: test connection: %w", err)
}

func oaiChatResolveModel(cfg DriverConfig, req ChatRequest) string {
	if m := strings.TrimSpace(req.Model); m != "" {
		return m
	}
	return strings.TrimSpace(cfg.ModelID)
}

func oaiChatApplyHeaders(httpReq *http.Request, cfg DriverConfig, req ChatRequest) {
	for k, v := range cfg.ExtraHeaders {
		if strings.TrimSpace(k) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")

	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	} else {
		httpReq.Header.Del("Authorization")
	}

	affinityKey := req.EffectiveAffinityKey()
	if cfg.Compat.InjectOpenCodeSessionHeader && affinityKey != "" {
		httpReq.Header.Set("x-opencode-session", affinityKey)
	}
	if customHeader := strings.TrimSpace(cfg.Compat.SessionAffinityHeader); customHeader != "" && affinityKey != "" {
		httpReq.Header.Set(customHeader, affinityKey)
	}
}

func oaiChatBuildRequestPayload(cfg DriverConfig, req ChatRequest, model string) map[string]any {
	payload := map[string]any{
		"model":    model,
		"messages": oaiChatBuildWireMessages(cfg, req, model),
		"stream":   true,
	}

	if cfg.Compat.SupportsUsageInStream {
		payload["stream_options"] = map[string]any{
			"include_usage": true,
		}
	}

	temperature := cfg.Temperature
	if req.Temperature != nil {
		temperature = req.Temperature
	}
	if temperature != nil {
		payload["temperature"] = *temperature
	}

	maxTokens := cfg.MaxTokens
	if req.MaxTokens > 0 {
		maxTokens = req.MaxTokens
	}
	if maxTokens > 0 {
		if cfg.Compat.MaxTokensField == MaxTokensFieldCompletion {
			payload["max_completion_tokens"] = maxTokens
		} else {
			payload["max_tokens"] = maxTokens
		}
	}

	// Only emit `store: false` when the endpoint explicitly supports `store`.
	// Omit `store` when SupportsStore is nil or false (e.g. DeepSeek / OpenCode Go).
	if cfg.Compat.SupportsStore != nil && *cfg.Compat.SupportsStore {
		payload["store"] = false
	}

	if req.PromptCaching != nil {
		cfg.PromptCaching = req.PromptCaching
	}
	if cfg.ShouldSendOpenAIChatPromptCacheKey() {
		if cacheKey := ClampAffinityKey(req.EffectiveAffinityKey(), oaiRespPromptCacheKeyMax); cacheKey != "" {
			payload["prompt_cache_key"] = cacheKey
		}
	}

	if !req.OmitThinkingConfig {
		thinkingLevel := cfg.ThinkingLevel
		if req.ThinkingLevel != "" {
			thinkingLevel = req.ThinkingLevel
		}
		oaiChatApplyThinkingParams(payload, cfg.Compat.ThinkingFormat, thinkingLevel)
	}

	if len(req.Tools) > 0 {
		wireTools := make([]oaiChatTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			wireTools = append(wireTools, oaiChatTool{
				Type: "function",
				Function: oaiChatFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
		payload["tools"] = wireTools

		if tc := oaiChatMapToolChoice(req.ToolChoice); tc != "" {
			payload["tool_choice"] = tc
		}
	}

	return payload
}

func oaiChatApplyThinkingParams(payload map[string]any, format ThinkingFormat, level ThinkingLevel) {
	if level == "" {
		return
	}
	switch format {
	case ThinkingFormatReasoningEffort:
		if level == ThinkingLevelOff {
			return
		}
		effort := string(level)
		if level == ThinkingLevelMax {
			effort = string(ThinkingLevelHigh)
		}
		payload["reasoning_effort"] = effort

	case ThinkingFormatDeepSeek:
		if level == ThinkingLevelOff {
			payload["thinking"] = map[string]any{"type": "disabled"}
		} else {
			payload["thinking"] = map[string]any{"type": "enabled"}
		}

	case ThinkingFormatQwen:
		if level == ThinkingLevelOff {
			payload["enable_thinking"] = false
		} else {
			payload["enable_thinking"] = true
		}
	}
}

func oaiChatMapToolChoice(choice string) string {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "auto":
		return "auto"
	case "none":
		return "none"
	case "any":
		return "required"
	default:
		return ""
	}
}

func oaiChatBuildWireMessages(cfg DriverConfig, req ChatRequest, model string) []map[string]any {
	transformed := TransformMessages(req.Messages, TransformTarget{
		ProviderType:                          cfg.ProviderType,
		WireAPI:                               store.WireAPIOpenAIChat,
		ModelID:                               model,
		SupportsVision:                        cfg.transformSupportsVision(),
		RequiresReasoningContentOnCurrentTurn: cfg.Compat.RequiresReasoningContentOnCurrentTurn,
		StripReasoningOnHistoricalTurns:       cfg.Compat.StripReasoningOnHistoricalTurns,
	})

	systemRole := "system"
	if cfg.Compat.SupportsDeveloperRole {
		systemRole = "developer"
	}

	out := make([]map[string]any, 0, len(transformed)+1)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		out = append(out, map[string]any{
			"role":    systemRole,
			"content": req.SystemPrompt,
		})
	}

	for _, msg := range transformed {
		switch msg.Role {
		case RoleSystem:
			text := oaiChatJoinTextBlocks(msg.Blocks, "\n")
			if strings.TrimSpace(text) != "" {
				out = append(out, map[string]any{
					"role":    systemRole,
					"content": text,
				})
			}

		case RoleUser:
			var (
				textParts   []string
				toolResults []ContentBlock
				hasImages   bool
			)
			for _, b := range msg.Blocks {
				switch b.Type {
				case BlockTypeText:
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case BlockTypeImage:
					if imageDataURI(b) != "" {
						hasImages = true
					}
				case BlockTypeToolResult:
					toolResults = append(toolResults, b)
				}
			}
			for _, tr := range toolResults {
				out = append(out, map[string]any{
					"role":         "tool",
					"tool_call_id": tr.ToolCallID,
					"content":      tr.ToolResultText,
				})
			}
			if hasImages {
				parts := make([]any, 0, len(msg.Blocks))
				for _, b := range msg.Blocks {
					switch b.Type {
					case BlockTypeImage:
						if uri := imageDataURI(b); uri != "" {
							parts = append(parts, oaiChatImagePart{
								Type: "image_url",
								ImageURL: oaiChatImageURL{
									URL:    uri,
									Detail: imageDetailOrDefault(b),
								},
							})
						}
					case BlockTypeText:
						if b.Text != "" {
							parts = append(parts, oaiChatTextPart{
								Type: "text",
								Text: b.Text,
							})
						}
					}
				}
				if len(parts) > 0 {
					out = append(out, map[string]any{
						"role":    "user",
						"content": parts,
					})
				}
			} else if len(textParts) > 0 || len(toolResults) == 0 {
				out = append(out, map[string]any{
					"role":    "user",
					"content": strings.Join(textParts, "\n"),
				})
			}

		case RoleAssistant:
			if wireMsg := oaiChatSerializeAssistantMessage(cfg, msg); wireMsg != nil {
				out = append(out, wireMsg)
			}

		case RoleToolResult:
			for _, b := range msg.Blocks {
				if b.Type != BlockTypeToolResult {
					continue
				}
				out = append(out, map[string]any{
					"role":         "tool",
					"tool_call_id": b.ToolCallID,
					"content":      b.ToolResultText,
				})
			}

		default:
			text := oaiChatJoinTextBlocks(msg.Blocks, "\n")
			if text != "" {
				out = append(out, map[string]any{
					"role":    msg.Role,
					"content": text,
				})
			}
		}
	}

	// Attach EphemeralTail strictly AFTER TransformMessages so DeepSeek lastUserIdx
	// and same-turn reasoning_content preservation are never perturbed.
	// Never synthesize a new trailing role="user" message after tool results.
	if ephem := strings.TrimSpace(req.EphemeralTail); ephem != "" {
		if len(out) > 0 {
			last := out[len(out)-1]
			lastRole, _ := last["role"].(string)
			if lastRole == "user" || lastRole == "tool" {
				switch content := last["content"].(type) {
				case []any:
					last["content"] = append(content, oaiChatTextPart{
						Type: "text",
						Text: ephem,
					})
				case string:
					if content != "" {
						last["content"] = content + "\n\n" + ephem
					} else {
						last["content"] = ephem
					}
				default:
					last["content"] = ephem
				}
			} else {
				out = append(out, map[string]any{
					"role":    systemRole,
					"content": ephem,
				})
			}
		} else {
			out = append(out, map[string]any{
				"role":    systemRole,
				"content": ephem,
			})
		}
	}

	return out
}

func oaiChatSerializeAssistantMessage(cfg DriverConfig, msg UnifiedMessage) map[string]any {
	var (
		textBuf       strings.Builder
		thinkBuf      strings.Builder
		hasThinking   bool
		firstThinkSig string
		toolCalls     []oaiChatWireToolCall
	)

	for _, b := range msg.Blocks {
		switch b.Type {
		case BlockTypeText:
			textBuf.WriteString(b.Text)
		case BlockTypeThinking:
			hasThinking = true
			thinkBuf.WriteString(b.Thinking)
			if firstThinkSig == "" && strings.TrimSpace(b.ThinkingSignature) != "" {
				firstThinkSig = strings.TrimSpace(b.ThinkingSignature)
			}
		case BlockTypeToolCall:
			args := strings.TrimSpace(b.Arguments)
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, oaiChatWireToolCall{
				ID:   b.ToolCallID,
				Type: "function",
				Function: oaiChatWireToolCallFunc{
					Name:      b.ToolName,
					Arguments: args,
				},
			})
		}
	}

	if textBuf.Len() == 0 && len(toolCalls) == 0 && !hasThinking {
		return nil
	}

	wireMsg := map[string]any{
		"role": "assistant",
	}

	if textBuf.Len() > 0 {
		wireMsg["content"] = textBuf.String()
	} else if len(toolCalls) == 0 {
		wireMsg["content"] = ""
	}

	if len(toolCalls) > 0 {
		wireMsg["tool_calls"] = toolCalls
	}

	if hasThinking {
		fieldName := oaiChatResolveReasoningReplayField(cfg, firstThinkSig)
		// Emit the reasoning field even if empty ("") so DeepSeek current-turn rules are satisfied.
		wireMsg[fieldName] = thinkBuf.String()
	}

	return wireMsg
}

func oaiChatResolveReasoningReplayField(cfg DriverConfig, blockSignature string) string {
	if norm := strings.TrimSpace(cfg.Compat.NormalizeReasoningField); norm != "" {
		return norm
	}
	if cfg.Compat.RequiresReasoningContentOnCurrentTurn || cfg.ProviderType == store.ProviderTypeDeepSeek {
		return oaiChatReasoningFieldContent
	}
	switch blockSignature {
	case oaiChatReasoningFieldContent, oaiChatReasoningFieldPlain, oaiChatReasoningFieldText:
		return blockSignature
	default:
		return oaiChatReasoningFieldContent
	}
}

func oaiChatJoinTextBlocks(blocks []ContentBlock, sep string) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == BlockTypeText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, sep)
}

func oaiChatExtractReasoningDelta(delta oaiChatDelta) (string, string) {
	if delta.ReasoningContent != "" {
		return delta.ReasoningContent, oaiChatReasoningFieldContent
	}
	if delta.Reasoning != "" {
		return delta.Reasoning, oaiChatReasoningFieldPlain
	}
	if delta.ReasoningText != "" {
		return delta.ReasoningText, oaiChatReasoningFieldText
	}
	return "", ""
}

func oaiChatParseUsage(u *oaiChatStreamUsage) *TokenUsage {
	if u == nil {
		return nil
	}

	cacheRead := 0
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cacheRead = u.PromptTokensDetails.CachedTokens
	} else if u.PromptCacheHitTokens > 0 {
		cacheRead = u.PromptCacheHitTokens
	}

	reasoningTokens := 0
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		reasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}

	if u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0 && cacheRead == 0 && reasoningTokens == 0 {
		return nil
	}

	inputTokens := u.PromptTokens - cacheRead
	if inputTokens < 0 {
		inputTokens = 0
	}
	outputTokens := u.CompletionTokens
	if outputTokens < 0 {
		outputTokens = 0
	}

	totalTokens := u.TotalTokens
	if totalTokens <= 0 {
		totalTokens = inputTokens + outputTokens + cacheRead
	}

	return &TokenUsage{
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		CacheReadTokens: cacheRead,
		ReasoningTokens: reasoningTokens,
		TotalTokens:     totalTokens,
	}
}

func oaiChatMapFinishReason(raw string, hasToolCalls bool) StopReason {
	var reason StopReason
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop":
		reason = StopReasonStop
	case "tool_calls", "function_call":
		reason = StopReasonToolUse
	case "length":
		reason = StopReasonLength
	case "content_filter":
		reason = StopReasonError
	default:
		reason = StopReasonStop
	}

	if hasToolCalls && reason == StopReasonStop {
		return StopReasonToolUse
	}
	return reason
}

func oaiChatHasJSONError(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func oaiChatParseInBandError(rawJSON string) *APIError {
	statusCode := 0
	var probe struct {
		Error struct {
			Code any `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(rawJSON), &probe) == nil {
		if f, ok := probe.Error.Code.(float64); ok {
			codeInt := int(f)
			if codeInt >= 400 && codeInt <= 599 {
				statusCode = codeInt
			}
		}
	}

	err := ParseAPIError(statusCode, strings.NewReader(rawJSON))
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return NewAPIError(statusCode, "", "", err.Error())
}

func oaiChatIsUnsupportedToolsError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		return false
	}

	combined := strings.ToLower(apiErr.Message + " " + apiErr.Code + " " + apiErr.Type)
	hints := []string{
		"tool",
		"function calling",
		"function_call",
		"functions are not supported",
		"does not support functions",
	}
	for _, hint := range hints {
		if strings.Contains(combined, hint) {
			return true
		}
	}
	return false
}
