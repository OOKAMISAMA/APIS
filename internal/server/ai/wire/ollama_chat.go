package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// ollamaDefaultMaxLineBytes caps a single NDJSON line at 4 MiB to prevent OOM.
	ollamaDefaultMaxLineBytes = 4 * 1024 * 1024
	ollamaReaderBufSize       = 64 * 1024
)

var (
	ollamaErrLineTooLong = errors.New("wire: ollama ndjson line exceeds maximum length")
)

// OllamaChatDriver implements the native Ollama /api/chat NDJSON wire protocol.
type OllamaChatDriver struct {
	maxLineBytes   int
	maxStreamBytes int64
	maxChunks      int
}

var _ Driver = (*OllamaChatDriver)(nil)

// NewOllamaChatDriver constructs a new OllamaChatDriver with default per-line and total-stream caps.
func NewOllamaChatDriver() *OllamaChatDriver {
	return &OllamaChatDriver{
		maxLineBytes:   ollamaDefaultMaxLineBytes,
		maxStreamBytes: DefaultMaxSSEStreamBytes,
		maxChunks:      DefaultMaxSSEEvents,
	}
}

// WireAPI returns store.WireAPIOllamaChat.
func (d *OllamaChatDriver) WireAPI() store.WireAPI {
	return store.WireAPIOllamaChat
}

type ollamaChatRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Tools    []ollamaTool    `json:"tools,omitempty"`
	Stream   bool            `json:"stream"`
	Think    *bool           `json:"think,omitempty"`
	Options  *ollamaOptions  `json:"options,omitempty"`
}

type ollamaOptions struct {
	Temperature *float64 `json:"temperature,omitempty"`
	NumPredict  int      `json:"num_predict,omitempty"`
	NumCtx      int      `json:"num_ctx,omitempty"`
}

type ollamaTool struct {
	Type     string             `json:"type"`
	Function ollamaToolFunction `json:"function"`
}

type ollamaToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type ollamaMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	Images     []string         `json:"images,omitempty"`
	Thinking   string           `json:"thinking,omitempty"`
	ToolCalls  []ollamaToolCall `json:"tool_calls,omitempty"`
	ToolName   string           `json:"tool_name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type ollamaToolCall struct {
	ID       string                 `json:"id,omitempty"`
	Function ollamaToolCallFunction `json:"function"`
}

type ollamaToolCallFunction struct {
	Index     *int            `json:"index,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type ollamaChatChunk struct {
	Model           string              `json:"model"`
	CreatedAt       string              `json:"created_at"`
	Message         *ollamaChunkMessage `json:"message,omitempty"`
	Done            bool                `json:"done"`
	DoneReason      string              `json:"done_reason,omitempty"`
	PromptEvalCount int                 `json:"prompt_eval_count,omitempty"`
	EvalCount       int                 `json:"eval_count,omitempty"`
	Error           string              `json:"error,omitempty"`
}

type ollamaChunkMessage struct {
	Role      string                `json:"role"`
	Content   string                `json:"content"`
	Thinking  string                `json:"thinking,omitempty"`
	ToolCalls []ollamaChunkToolCall `json:"tool_calls,omitempty"`
}

type ollamaChunkToolCall struct {
	ID       string                      `json:"id,omitempty"`
	Function ollamaChunkToolCallFunction `json:"function"`
}

type ollamaChunkToolCallFunction struct {
	Index     *int            `json:"index,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// StreamChat executes a streaming Ollama /api/chat NDJSON inference request.
func (d *OllamaChatDriver) StreamChat(
	ctx context.Context,
	cfg DriverConfig,
	req ChatRequest,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ollama_chat: context canceled: %w", err)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.ModelID)
	}
	if model == "" {
		return nil, fmt.Errorf("ollama_chat: empty model: %w", ErrInvalidRequest)
	}

	endpoint, err := NormalizeEndpointURL(store.WireAPIOllamaChat, cfg.BaseURL, model, false)
	if err != nil {
		return nil, fmt.Errorf("ollama_chat: %w", err)
	}

	bodyPayload := ollamaBuildRequest(cfg, req, model)
	bodyBytes, err := json.Marshal(bodyPayload)
	if err != nil {
		return nil, fmt.Errorf("ollama_chat: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("ollama_chat: build http request: %w", err)
	}

	// Inject custom headers first, then set mandatory protocol and auth headers.
	for k, v := range cfg.ExtraHeaders {
		if strings.TrimSpace(k) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/x-ndjson")
	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	} else {
		httpReq.Header.Del("Authorization")
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		return nil, fmt.Errorf("ollama_chat: http client is required: %w", ErrInvalidRequest)
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ollama_chat: request canceled: %w", ctx.Err())
		}
		return nil, fmt.Errorf("ollama_chat: do http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := ParseAPIError(resp.StatusCode, resp.Body)
		ollamaEmit(onEvent, StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: apiErr.Error(),
		})
		return nil, apiErr
	}

	ollamaEmit(onEvent, StreamEvent{Type: StreamEventStart})

	maxLineBytes := ollamaDefaultMaxLineBytes
	maxStreamBytes := int64(DefaultMaxSSEStreamBytes)
	maxChunks := DefaultMaxSSEEvents
	if d != nil {
		if d.maxLineBytes > 0 {
			maxLineBytes = d.maxLineBytes
		}
		if d.maxStreamBytes > 0 {
			maxStreamBytes = d.maxStreamBytes
		}
		if d.maxChunks > 0 {
			maxChunks = d.maxChunks
		}
	}
	reader := ollamaNewLineReaderWithLimit(resp.Body, maxLineBytes, maxStreamBytes)
	chunkCount := 0

	var (
		blocks          []ContentBlock
		openThinkingIdx = -1
		openTextIdx     = -1
		toolCallCount   = 0
		sawDone         = false
		rawDoneReason   string
		respModel       = model
		usage           *TokenUsage
		thinkingBuf     strings.Builder
		textBuf         strings.Builder
	)

	closeThinking := func() {
		if openThinkingIdx >= 0 {
			blocks[openThinkingIdx].Thinking = thinkingBuf.String()
			thinkingBuf.Reset()
			ollamaEmit(onEvent, StreamEvent{
				Type:       StreamEventThinkingEnd,
				BlockIndex: openThinkingIdx,
			})
			openThinkingIdx = -1
		}
	}

	closeText := func() {
		if openTextIdx >= 0 {
			blocks[openTextIdx].Text = textBuf.String()
			textBuf.Reset()
			ollamaEmit(onEvent, StreamEvent{
				Type:       StreamEventTextEnd,
				BlockIndex: openTextIdx,
			})
			openTextIdx = -1
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ollama_chat: stream canceled: %w", err)
		}

		line, eof, err := reader.ollamaReadLine(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("ollama_chat: stream canceled: %w", ctx.Err())
			}
			wrapped := fmt.Errorf("ollama_chat: read ndjson stream: %w", err)
			ollamaEmit(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: wrapped.Error(),
			})
			return nil, wrapped
		}

		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ollama_chat: stream canceled: %w", err)
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			chunkCount++
			if maxChunks > 0 && chunkCount > maxChunks {
				wrapped := fmt.Errorf("ollama_chat: stream chunk count %d exceeds limit %d: %w", chunkCount, maxChunks, ErrSSEStreamTooLarge)
				ollamaEmit(onEvent, StreamEvent{
					Type:         StreamEventError,
					ErrorMessage: wrapped.Error(),
				})
				return nil, wrapped
			}
			var chunk ollamaChatChunk
			if err := json.Unmarshal(trimmed, &chunk); err != nil {
				wrapped := fmt.Errorf("ollama_chat: decode ndjson frame: %w", err)
				ollamaEmit(onEvent, StreamEvent{
					Type:         StreamEventError,
					ErrorMessage: wrapped.Error(),
				})
				return nil, wrapped
			}

			if strings.TrimSpace(chunk.Error) != "" {
				apiErr := NewAPIError(http.StatusBadGateway, "ollama_error", "", chunk.Error)
				ollamaEmit(onEvent, StreamEvent{
					Type:         StreamEventError,
					ErrorMessage: apiErr.Message,
				})
				return nil, apiErr
			}

			if strings.TrimSpace(chunk.Model) != "" {
				respModel = strings.TrimSpace(chunk.Model)
			}

			if chunk.Message != nil {
				if chunk.Message.Thinking != "" {
					closeText()
					if openThinkingIdx < 0 {
						openThinkingIdx = len(blocks)
						blocks = append(blocks, ContentBlock{Type: BlockTypeThinking})
						ollamaEmit(onEvent, StreamEvent{
							Type:       StreamEventThinkingStart,
							BlockIndex: openThinkingIdx,
						})
					}
					thinkingBuf.WriteString(chunk.Message.Thinking)
					ollamaEmit(onEvent, StreamEvent{
						Type:       StreamEventThinkingDelta,
						BlockIndex: openThinkingIdx,
						ThinkDelta: chunk.Message.Thinking,
					})
				}

				if chunk.Message.Content != "" {
					closeThinking()
					if openTextIdx < 0 {
						openTextIdx = len(blocks)
						blocks = append(blocks, ContentBlock{Type: BlockTypeText})
						ollamaEmit(onEvent, StreamEvent{
							Type:       StreamEventTextStart,
							BlockIndex: openTextIdx,
						})
					}
					textBuf.WriteString(chunk.Message.Content)
					ollamaEmit(onEvent, StreamEvent{
						Type:       StreamEventTextDelta,
						BlockIndex: openTextIdx,
						TextDelta:  chunk.Message.Content,
					})
				}

				if len(chunk.Message.ToolCalls) > 0 {
					closeThinking()
					closeText()
					for _, tc := range chunk.Message.ToolCalls {
						callID := strings.TrimSpace(tc.ID)
						if callID == "" {
							callID, err = ollamaGenerateToolCallID(toolCallCount)
							if err != nil {
								return nil, fmt.Errorf("ollama_chat: generate tool call id: %w", err)
							}
						}
						argsJSON := ollamaNormalizeIncomingArgs(tc.Function.Arguments)
						blockIdx := len(blocks)
						tcBlock := ContentBlock{
							Type:       BlockTypeToolCall,
							ToolCallID: callID,
							ToolName:   tc.Function.Name,
							Arguments:  argsJSON,
						}
						blocks = append(blocks, tcBlock)
						toolCallCount++

						ollamaEmit(onEvent, StreamEvent{
							Type:       StreamEventToolCallStart,
							BlockIndex: blockIdx,
							ToolCallID: tcBlock.ToolCallID,
							ToolName:   tcBlock.ToolName,
						})
						ollamaEmit(onEvent, StreamEvent{
							Type:       StreamEventToolCallDelta,
							BlockIndex: blockIdx,
							ToolCallID: tcBlock.ToolCallID,
							ToolName:   tcBlock.ToolName,
							ArgsDelta:  tcBlock.Arguments,
						})
						tcCopy := tcBlock
						ollamaEmit(onEvent, StreamEvent{
							Type:       StreamEventToolCallEnd,
							BlockIndex: blockIdx,
							ToolCallID: tcBlock.ToolCallID,
							ToolName:   tcBlock.ToolName,
							ToolCall:   &tcCopy,
						})
					}
				}
			}

			if chunk.Done {
				sawDone = true
				rawDoneReason = chunk.DoneReason
				inTok := chunk.PromptEvalCount
				if inTok < 0 {
					inTok = 0
				}
				outTok := chunk.EvalCount
				if outTok < 0 {
					outTok = 0
				}
				usage = &TokenUsage{
					InputTokens:  inTok,
					OutputTokens: outTok,
					TotalTokens:  inTok + outTok,
				}
				break
			}
		}

		if eof {
			break
		}
	}

	if !sawDone {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ollama_chat: stream canceled: %w", err)
		}
		err := fmt.Errorf("ollama_chat: premature EOF before done frame: %w", io.ErrUnexpectedEOF)
		ollamaEmit(onEvent, StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: err.Error(),
		})
		return nil, err
	}

	closeThinking()
	closeText()

	stopReason := ollamaResolveStopReason(rawDoneReason, toolCallCount > 0)

	if usage != nil {
		usageCopy := *usage
		ollamaEmit(onEvent, StreamEvent{
			Type:  StreamEventUsage,
			Usage: &usageCopy,
		})
	}

	ollamaEmit(onEvent, StreamEvent{
		Type:       StreamEventDone,
		StopReason: stopReason,
	})

	providerType := cfg.ProviderType
	if providerType == "" {
		providerType = store.ProviderTypeOllamaPro
	}

	return &ChatResponse{
		Model:         respModel,
		Blocks:        blocks,
		StopReason:    stopReason,
		RawStopReason: rawDoneReason,
		Usage:         usage,
		Origin: MessageOrigin{
			ProviderType: providerType,
			WireAPI:      store.WireAPIOllamaChat,
			ModelID:      model,
		},
	}, nil
}

// TestConnection probes Ollama /api/chat reachability and tool calling support.
func (d *OllamaChatDriver) TestConnection(ctx context.Context, cfg DriverConfig) (*ConnectionTestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	model := strings.TrimSpace(cfg.ModelID)
	if model == "" {
		return nil, fmt.Errorf("ollama_chat: test connection: empty model_id: %w", ErrInvalidRequest)
	}

	start := time.Now()
	probeReq := ChatRequest{
		Model: model,
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "Reply with ok."},
				},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "ping",
				Description: "Connectivity probe tool.",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
		},
		MaxTokens: 16,
	}

	resp, err := d.StreamChat(ctx, cfg, probeReq, nil)
	if err == nil {
		resolvedModel := model
		if resp != nil && resp.Model != "" {
			resolvedModel = resp.Model
		}
		return &ConnectionTestResult{
			OK:                   true,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                resolvedModel,
			ToolCallingSupported: true,
			Message:              "连接成功，模型支持工具调用",
		}, nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if ollamaIsModelNotFoundError(apiErr) {
			return nil, fmt.Errorf("未找到 Ollama 模型 %q，请先执行 `ollama pull %s` 拉取模型后重试: %w", model, model, err)
		}

		if ollamaIsToolsUnsupportedError(apiErr) {
			fallbackReq := probeReq
			fallbackReq.Tools = nil
			fallbackResp, fallbackErr := d.StreamChat(ctx, cfg, fallbackReq, nil)
			if fallbackErr != nil {
				var fbAPIErr *APIError
				if errors.As(fallbackErr, &fbAPIErr) && ollamaIsModelNotFoundError(fbAPIErr) {
					return nil, fmt.Errorf("未找到 Ollama 模型 %q，请先执行 `ollama pull %s` 拉取模型后重试: %w", model, model, fallbackErr)
				}
				return nil, fmt.Errorf("ollama_chat: test connection fallback: %w", fallbackErr)
			}
			resolvedModel := model
			if fallbackResp != nil && fallbackResp.Model != "" {
				resolvedModel = fallbackResp.Model
			}
			return &ConnectionTestResult{
				OK:                   true,
				LatencyMS:            time.Since(start).Milliseconds(),
				Model:                resolvedModel,
				ToolCallingSupported: false,
				Message:              "连接成功，但该模型不支持工具调用（已自动降级为纯文本连接测试）",
			}, nil
		}
	}

	return nil, fmt.Errorf("ollama_chat: test connection: %w", err)
}

func ollamaBuildRequest(cfg DriverConfig, req ChatRequest, model string) ollamaChatRequest {
	payload := ollamaChatRequest{
		Model:    model,
		Messages: ollamaSerializeMessages(cfg, req, model),
		Stream:   true,
	}

	if !req.OmitThinkingConfig {
		thinkingLevel := req.ThinkingLevel
		if thinkingLevel == "" {
			thinkingLevel = cfg.ThinkingLevel
		}
		if thinkingLevel != "" {
			think := thinkingLevel != ThinkingLevelOff
			payload.Think = &think
		}
	}

	var temp *float64
	if req.Temperature != nil {
		v := *req.Temperature
		temp = &v
	} else if cfg.Temperature != nil {
		v := *cfg.Temperature
		temp = &v
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = cfg.MaxTokens
	}

	if temp != nil || maxTokens > 0 || cfg.NumCtx > 0 {
		opts := &ollamaOptions{
			Temperature: temp,
		}
		if maxTokens > 0 {
			opts.NumPredict = maxTokens
		}
		if cfg.NumCtx > 0 {
			opts.NumCtx = cfg.NumCtx
		}
		payload.Options = opts
	}

	if len(req.Tools) > 0 {
		tools := make([]ollamaTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, ollamaTool{
				Type: "function",
				Function: ollamaToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
		payload.Tools = tools
	}

	return payload
}

func ollamaSerializeMessages(cfg DriverConfig, req ChatRequest, model string) []ollamaMessage {
	transformed := TransformMessages(req.Messages, TransformTarget{
		ProviderType:   cfg.ProviderType,
		WireAPI:        store.WireAPIOllamaChat,
		ModelID:        model,
		SupportsVision: cfg.transformSupportsVision(),
	})

	out := make([]ollamaMessage, 0, len(transformed)+1)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		out = append(out, ollamaMessage{
			Role:    "system",
			Content: req.SystemPrompt,
		})
	}

	for _, msg := range transformed {
		switch msg.Role {
		case RoleSystem:
			text := ollamaJoinTextBlocks(msg.Blocks, "\n")
			if strings.TrimSpace(text) != "" {
				out = append(out, ollamaMessage{
					Role:    "system",
					Content: text,
				})
			}

		case RoleUser:
			text := ollamaJoinTextBlocks(msg.Blocks, "\n")
			images := ollamaCollectImageBlocks(msg.Blocks)
			if n := len(out); n > 0 && out[n-1].Role == "user" {
				if text != "" {
					if out[n-1].Content != "" {
						out[n-1].Content += "\n" + text
					} else {
						out[n-1].Content = text
					}
				}
				if len(images) > 0 {
					out[n-1].Images = append(out[n-1].Images, images...)
				}
			} else {
				out = append(out, ollamaMessage{
					Role:    "user",
					Content: text,
					Images:  images,
				})
			}

		case RoleAssistant:
			var (
				textBuf     strings.Builder
				thinkingBuf strings.Builder
				toolCalls   []ollamaToolCall
			)
			for _, b := range msg.Blocks {
				switch b.Type {
				case BlockTypeText:
					textBuf.WriteString(b.Text)
				case BlockTypeThinking:
					if !b.Redacted && b.Thinking != "" {
						thinkingBuf.WriteString(b.Thinking)
					}
				case BlockTypeToolCall:
					toolCalls = append(toolCalls, ollamaToolCall{
						ID: b.ToolCallID,
						Function: ollamaToolCallFunction{
							Name:      b.ToolName,
							Arguments: ollamaArgsToJSONObject(b.Arguments),
						},
					})
				}
			}
			out = append(out, ollamaMessage{
				Role:      "assistant",
				Content:   textBuf.String(),
				Thinking:  thinkingBuf.String(),
				ToolCalls: toolCalls,
			})

		case RoleToolResult:
			for _, b := range msg.Blocks {
				if b.Type != BlockTypeToolResult {
					continue
				}
				out = append(out, ollamaMessage{
					Role:       "tool",
					Content:    b.ToolResultText,
					ToolName:   b.ToolName,
					ToolCallID: b.ToolCallID,
				})
			}

		default:
			text := ollamaJoinTextBlocks(msg.Blocks, "\n")
			out = append(out, ollamaMessage{
				Role:    msg.Role,
				Content: text,
			})
		}
	}

	if ephem := strings.TrimSpace(req.EphemeralTail); ephem != "" {
		if n := len(out); n > 0 && (out[n-1].Role == "user" || out[n-1].Role == "tool") {
			if out[n-1].Content != "" {
				out[n-1].Content = out[n-1].Content + "\n\n" + ephem
			} else {
				out[n-1].Content = ephem
			}
		} else {
			out = append(out, ollamaMessage{
				Role:    "system",
				Content: ephem,
			})
		}
	}

	return out
}

func ollamaJoinTextBlocks(blocks []ContentBlock, sep string) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == BlockTypeText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, sep)
}

func ollamaCollectImageBlocks(blocks []ContentBlock) []string {
	var images []string
	for _, b := range blocks {
		if b.Type != BlockTypeImage {
			continue
		}
		if b64 := encodeImageBase64(b); b64 != "" {
			images = append(images, b64)
		}
	}
	return images
}

// ollamaArgsToJSONObject converts a ContentBlock.Arguments string into a canonical
// compact JSON object RawMessage, falling back to "{}" if empty or not a JSON object.
func ollamaArgsToJSONObject(raw string) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage("{}")
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return json.RawMessage("{}")
	}

	var compacted bytes.Buffer
	if err := json.Compact(&compacted, []byte(trimmed)); err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(compacted.Bytes())
}

// ollamaNormalizeIncomingArgs normalizes Ollama tool_calls[].function.arguments
// from either a JSON Object or a JSON String into a compact JSON object string.
func ollamaNormalizeIncomingArgs(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}"
	}

	switch trimmed[0] {
	case '{':
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return "{}"
		}
		var compacted bytes.Buffer
		if err := json.Compact(&compacted, trimmed); err != nil {
			return "{}"
		}
		return compacted.String()

	case '"':
		var unwrapped string
		if err := json.Unmarshal(trimmed, &unwrapped); err != nil {
			return "{}"
		}
		return string(ollamaArgsToJSONObject(unwrapped))

	default:
		return "{}"
	}
}

func ollamaGenerateToolCallID(idx int) (string, error) {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("ocall_%s_%d", hex.EncodeToString(buf[:]), idx), nil
}

func ollamaResolveStopReason(doneReason string, hasToolCalls bool) StopReason {
	if strings.EqualFold(strings.TrimSpace(doneReason), "length") {
		return StopReasonLength
	}
	if hasToolCalls {
		return StopReasonToolUse
	}
	return StopReasonStop
}

func ollamaEmit(onEvent func(StreamEvent), ev StreamEvent) {
	if onEvent != nil {
		onEvent(ev)
	}
}

func ollamaIsModelNotFoundError(apiErr *APIError) bool {
	if apiErr == nil || apiErr.StatusCode != http.StatusNotFound {
		return false
	}
	lower := strings.ToLower(apiErr.Message)
	return strings.Contains(lower, "model") && strings.Contains(lower, "not found")
}

func ollamaIsToolsUnsupportedError(apiErr *APIError) bool {
	if apiErr == nil || apiErr.StatusCode != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(apiErr.Message)
	return strings.Contains(lower, "does not support tools") ||
		strings.Contains(lower, "not support tools") ||
		strings.Contains(lower, "tools are not supported") ||
		strings.Contains(lower, "tool calling is not supported")
}

type ollamaLineReader struct {
	reader         *bufio.Reader
	maxLineBytes   int
	maxStreamBytes int64
	totalBytes     int64
	firstLine      bool
}

func ollamaNewLineReader(r io.Reader, maxLineBytes int) *ollamaLineReader {
	return ollamaNewLineReaderWithLimit(r, maxLineBytes, DefaultMaxSSEStreamBytes)
}

func ollamaNewLineReaderWithLimit(r io.Reader, maxLineBytes int, maxStreamBytes int64) *ollamaLineReader {
	if maxLineBytes <= 0 {
		maxLineBytes = ollamaDefaultMaxLineBytes
	}
	if maxStreamBytes <= 0 {
		maxStreamBytes = DefaultMaxSSEStreamBytes
	}
	bufSize := ollamaReaderBufSize
	if maxLineBytes+2 < bufSize {
		bufSize = maxLineBytes + 2
	}
	if bufSize < 16 {
		bufSize = 16
	}
	return &ollamaLineReader{
		reader:         bufio.NewReaderSize(r, bufSize),
		maxLineBytes:   maxLineBytes,
		maxStreamBytes: maxStreamBytes,
		firstLine:      true,
	}
}

// ollamaReadLine reads a single '\n'-delimited line while strictly bounding
// memory to maxLineBytes so streams without newlines cannot trigger OOM.
func (r *ollamaLineReader) ollamaReadLine(ctx context.Context) ([]byte, bool, error) {
	var acc []byte

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}

		frag, err := r.reader.ReadSlice('\n')
		if len(frag) > 0 {
			r.totalBytes += int64(len(frag))
			if r.maxStreamBytes > 0 && r.totalBytes > r.maxStreamBytes {
				return nil, false, fmt.Errorf("stream bytes %d exceeds limit %d: %w", r.totalBytes, r.maxStreamBytes, ErrSSEStreamTooLarge)
			}
		}
		if err == nil {
			var raw []byte
			if len(acc) == 0 {
				raw = append([]byte(nil), frag...)
			} else {
				raw = append(acc, frag...)
			}
			trimmed := ollamaTrimLineEnding(raw)
			if r.firstLine {
				r.firstLine = false
				trimmed = bytes.TrimPrefix(trimmed, []byte("\xef\xbb\xbf"))
			}
			if len(trimmed) > r.maxLineBytes {
				return nil, false, fmt.Errorf("line length %d exceeds limit %d: %w", len(trimmed), r.maxLineBytes, ollamaErrLineTooLong)
			}
			return trimmed, false, nil
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			// Allow +1 temporarily for a trailing '\r' right before '\n'.
			if len(acc)+len(frag) > r.maxLineBytes+1 {
				return nil, false, fmt.Errorf("line exceeds limit %d: %w", r.maxLineBytes, ollamaErrLineTooLong)
			}
			acc = append(acc, frag...)
			continue
		}

		if errors.Is(err, io.EOF) {
			if len(acc) == 0 && len(frag) == 0 {
				return nil, true, nil
			}
			var raw []byte
			if len(acc) == 0 {
				raw = append([]byte(nil), frag...)
			} else {
				raw = append(acc, frag...)
			}
			trimmed := ollamaTrimLineEnding(raw)
			if r.firstLine {
				r.firstLine = false
				trimmed = bytes.TrimPrefix(trimmed, []byte("\xef\xbb\xbf"))
			}
			if len(trimmed) > r.maxLineBytes {
				return nil, false, fmt.Errorf("line length %d exceeds limit %d: %w", len(trimmed), r.maxLineBytes, ollamaErrLineTooLong)
			}
			return trimmed, true, nil
		}

		if ctx != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, err
	}
}

func ollamaTrimLineEnding(line []byte) []byte {
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return line
}
