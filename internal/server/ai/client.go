package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultHTTPTimeout    = 120 * time.Second
	defaultTestTimeout    = 30 * time.Second
	maxErrorBodyBytes     = 64 * 1024
	sseInitialBufferBytes = 64 * 1024
	sseMaxTokenBytes      = 4 * 1024 * 1024
)

// ExecuteCommandArgs holds the parsed arguments for the execute_command tool.
type ExecuteCommandArgs struct {
	NodeID     string `json:"node_id"`
	Command    string `json:"command"`
	Reason     string `json:"reason"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// ExecuteCommandTool returns the canonical OpenAI function tool schema defined in
// docs/APIS-tech-spec-v1.0.md Section 6.1.
func ExecuteCommandTool() ToolDefinition {
	return ToolDefinition{
		Type: "function",
		Function: FunctionDefinition{
			Name:        ExecuteCommandToolName,
			Description: "在指定的在线 Linux 节点上执行一条非交互式 Shell 命令并获取输出。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id": map[string]any{
						"type":        "string",
						"description": "目标节点的 ID，必须属于当前会话作用域",
					},
					"command": map[string]any{
						"type":        "string",
						"description": "要执行的单行非交互式 Linux 命令",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "向运维人员解释执行此命令的目的（简短中文）",
					},
					"timeout_sec": map[string]any{
						"type":        "integer",
						"description": "可选超时秒数，默认 60，最大 300",
					},
				},
				"required": []string{"node_id", "command", "reason"},
			},
		},
	}
}

// ParseExecuteCommandArgs decodes and validates execute_command JSON arguments.
func ParseExecuteCommandArgs(raw string) (ExecuteCommandArgs, error) {
	var args ExecuteCommandArgs
	if strings.TrimSpace(raw) == "" {
		return args, fmt.Errorf("empty execute_command arguments: %w", ErrInvalidConfig)
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return args, fmt.Errorf("decode execute_command arguments: %w", err)
	}
	args.NodeID = strings.TrimSpace(args.NodeID)
	args.Command = strings.TrimSpace(args.Command)
	args.Reason = strings.TrimSpace(args.Reason)
	if args.NodeID == "" {
		return args, fmt.Errorf("execute_command missing node_id: %w", ErrInvalidConfig)
	}
	if args.Command == "" {
		return args, fmt.Errorf("execute_command missing command: %w", ErrInvalidConfig)
	}
	return args, nil
}

// ClientConfig configures an OpenAI Chat Completions compatible client.
type ClientConfig struct {
	BaseURL      string
	APIKey       string
	ModelID      string
	Temperature  *float64
	HTTPClient   *http.Client
	ExtraHeaders map[string]string
}

// APIError represents an error payload returned by an OpenAI-compatible HTTP endpoint.
type APIError struct {
	StatusCode int
	Type       string
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("llm api error (status=%d, code=%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Type != "" {
		return fmt.Sprintf("llm api error (status=%d, type=%s): %s", e.StatusCode, e.Type, e.Message)
	}
	return fmt.Sprintf("llm api error (status=%d): %s", e.StatusCode, e.Message)
}

// OpenAIClient implements LLMClient over the OpenAI Chat Completions HTTP+SSE protocol.
type OpenAIClient struct {
	endpoint     string
	apiKey       string
	modelID      string
	temperature  *float64
	httpClient   *http.Client
	extraHeaders map[string]string
}

var _ LLMClient = (*OpenAIClient)(nil)

// NewOpenAIClient validates cfg and initializes an OpenAIClient.
func NewOpenAIClient(cfg ClientConfig) (*OpenAIClient, error) {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("new openai client: empty base_url: %w", ErrInvalidConfig)
	}
	modelID := strings.TrimSpace(cfg.ModelID)
	if modelID == "" {
		return nil, fmt.Errorf("new openai client: empty model_id: %w", ErrInvalidConfig)
	}

	endpoint := normalizeChatCompletionsURL(baseURL)
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}

	var tempCopy *float64
	if cfg.Temperature != nil {
		v := *cfg.Temperature
		tempCopy = &v
	}

	var headersCopy map[string]string
	if len(cfg.ExtraHeaders) > 0 {
		headersCopy = make(map[string]string, len(cfg.ExtraHeaders))
		for k, v := range cfg.ExtraHeaders {
			headersCopy[k] = v
		}
	}

	return &OpenAIClient{
		endpoint:     endpoint,
		apiKey:       strings.TrimSpace(cfg.APIKey),
		modelID:      modelID,
		temperature:  tempCopy,
		httpClient:   httpClient,
		extraHeaders: headersCopy,
	}, nil
}

func normalizeChatCompletionsURL(baseURL string) string {
	trimmed := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return trimmed
	}
	return trimmed + "/chat/completions"
}

type wireChatRequest struct {
	Model       string           `json:"model"`
	Messages    []ChatMessage    `json:"messages"`
	Tools       []ToolDefinition `json:"tools,omitempty"`
	ToolChoice  any              `json:"tool_choice,omitempty"`
	Temperature *float64         `json:"temperature,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
	Stream      bool             `json:"stream"`
}

type wireErrorEnvelope struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

type wireStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *TokenUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

type wireCompletionResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string     `json:"role"`
			Content          string     `json:"content"`
			ReasoningContent string     `json:"reasoning_content"`
			ToolCalls        []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *TokenUsage `json:"usage"`
}

// StreamChat performs a streaming Chat Completions request, invoking onDelta
// for each incremental text/tool-call fragment and returning the assembled response.
func (c *OpenAIClient) StreamChat(
	ctx context.Context,
	req ChatRequest,
	onDelta func(StreamDelta),
) (*ChatResponse, error) {
	if ctx == nil {
		return nil, fmt.Errorf("stream chat: nil context: %w", ErrInvalidConfig)
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("stream chat: empty messages: %w", ErrInvalidConfig)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.modelID
	}
	temp := req.Temperature
	if temp == nil {
		temp = c.temperature
	}

	payload := wireChatRequest{
		Model:       model,
		Messages:    req.Messages,
		Tools:       req.Tools,
		ToolChoice:  req.ToolChoice,
		Temperature: temp,
		MaxTokens:   req.MaxTokens,
		Stream:      true,
	}

	resp, err := c.doPost(ctx, payload, "text/event-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAPIError(resp.StatusCode, resp.Body)
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "text/event-stream") {
		out, err := decodeNonStreamResponse(resp.Body, model)
		if err != nil {
			return nil, err
		}
		if onDelta != nil && (out.Content != "" || out.ReasoningContent != "" || len(out.ToolCalls) > 0 || out.FinishReason != "") {
			delta := StreamDelta{
				Content:          out.Content,
				ReasoningContent: out.ReasoningContent,
				FinishReason:     out.FinishReason,
			}
			for i, tc := range out.ToolCalls {
				delta.ToolCallDeltas = append(delta.ToolCallDeltas, ToolCallDelta{
					Index:     i,
					ID:        tc.ID,
					Type:      tc.Type,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
			}
			onDelta(delta)
		}
		return out, nil
	}

	return parseSSEStream(ctx, resp.Body, model, onDelta)
}

// TestConnection verifies provider connectivity, credentials, and Tool Calling
// capability (PRD Section 3.4).
func (c *OpenAIClient) TestConnection(ctx context.Context) (*ConnectionTestResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("test connection: nil context: %w", ErrInvalidConfig)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTestTimeout)
		defer cancel()
	}

	zeroTemp := 0.0
	pingTool := ToolDefinition{
		Type: "function",
		Function: FunctionDefinition{
			Name:        "ping",
			Description: "Connectivity verification tool.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}

	start := time.Now()
	probeReq := wireChatRequest{
		Model: c.modelID,
		Messages: []ChatMessage{
			{
				Role:    "user",
				Content: "Call the `ping` tool once to verify tool calling support. Do not explain.",
			},
		},
		Tools:       []ToolDefinition{pingTool},
		ToolChoice:  "auto",
		Temperature: &zeroTemp,
		MaxTokens:   64,
		Stream:      false,
	}

	resp, err := c.doPost(ctx, probeReq, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		latency := time.Since(start).Milliseconds()
		parsed, err := decodeNonStreamResponse(resp.Body, c.modelID)
		if err != nil {
			return nil, err
		}
		toolSupported := len(parsed.ToolCalls) > 0
		msg := "连通成功，支持 Tool Calling"
		if !toolSupported {
			msg = "连通成功，但模型未触发 Tool Calling（可能不支持 Function Calling）"
		}
		return &ConnectionTestResult{
			OK:                   true,
			LatencyMS:            latency,
			Model:                parsed.Model,
			ToolCallingSupported: toolSupported,
			Message:              msg,
		}, nil
	}

	apiErr := parseAPIError(resp.StatusCode, resp.Body)
	var typedErr *APIError
	if errors.As(apiErr, &typedErr) && typedErr.StatusCode == http.StatusBadRequest {
		// Some OpenAI-compatible gateways/models reject `tools` with 400.
		// Retry a plain text ping so we can still report reachability accurately.
		plainStart := time.Now()
		plainReq := wireChatRequest{
			Model: c.modelID,
			Messages: []ChatMessage{
				{Role: "user", Content: "Reply with OK."},
			},
			Temperature: &zeroTemp,
			MaxTokens:   16,
			Stream:      false,
		}
		plainResp, plainErr := c.doPost(ctx, plainReq, "application/json")
		if plainErr == nil {
			defer plainResp.Body.Close()
			if plainResp.StatusCode >= 200 && plainResp.StatusCode < 300 {
				latency := time.Since(plainStart).Milliseconds()
				parsed, decodeErr := decodeNonStreamResponse(plainResp.Body, c.modelID)
				if decodeErr != nil {
					return nil, decodeErr
				}
				return &ConnectionTestResult{
					OK:                   true,
					LatencyMS:            latency,
					Model:                parsed.Model,
					ToolCallingSupported: false,
					Message:              fmt.Sprintf("基础对话连通成功，但当前模型/网关拒绝 tools 参数: %s", typedErr.Message),
				}, nil
			}
		}
	}

	return nil, apiErr
}

func (c *OpenAIClient) doPost(ctx context.Context, payload wireChatRequest, accept string) (*http.Response, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	for k, v := range c.extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send chat request: %w", err)
	}
	return resp, nil
}

func parseAPIError(statusCode int, body io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes))
	if err != nil {
		return &APIError{
			StatusCode: statusCode,
			Message:    fmt.Sprintf("failed to read error body: %v", err),
		}
	}

	var env wireErrorEnvelope
	if json.Unmarshal(raw, &env) == nil && env.Error != nil && env.Error.Message != "" {
		codeStr := ""
		if env.Error.Code != nil {
			codeStr = fmt.Sprint(env.Error.Code)
		}
		return &APIError{
			StatusCode: statusCode,
			Type:       env.Error.Type,
			Code:       codeStr,
			Message:    env.Error.Message,
		}
	}

	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = http.StatusText(statusCode)
	}
	return &APIError{
		StatusCode: statusCode,
		Message:    msg,
	}
}

func decodeNonStreamResponse(body io.Reader, fallbackModel string) (*ChatResponse, error) {
	raw, err := io.ReadAll(io.LimitReader(body, sseMaxTokenBytes))
	if err != nil {
		return nil, fmt.Errorf("read completion response: %w", err)
	}

	var wire wireCompletionResponse
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode completion response: %w", err)
	}

	out := &ChatResponse{
		ID:    wire.ID,
		Model: wire.Model,
		Usage: wire.Usage,
	}
	if out.Model == "" {
		out.Model = fallbackModel
	}
	if len(wire.Choices) > 0 {
		ch := wire.Choices[0]
		out.Content = ch.Message.Content
		out.ReasoningContent = ch.Message.ReasoningContent
		out.FinishReason = ch.FinishReason
		if len(ch.Message.ToolCalls) > 0 {
			out.ToolCalls = make([]ToolCall, len(ch.Message.ToolCalls))
			for i, tc := range ch.Message.ToolCalls {
				if tc.Type == "" {
					tc.Type = "function"
				}
				if tc.ID == "" {
					tc.ID = fmt.Sprintf("call_%d", i)
				}
				out.ToolCalls[i] = tc
			}
		}
	}
	return out, nil
}

func parseSSEStream(
	ctx context.Context,
	body io.Reader,
	fallbackModel string,
	onDelta func(StreamDelta),
) (*ChatResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, sseInitialBufferBytes), sseMaxTokenBytes)

	var (
		contentBuf   strings.Builder
		reasoningBuf strings.Builder
		toolCalls    []ToolCall
		resp         = &ChatResponse{Model: fallbackModel}
	)

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("stream chat canceled: %w", err)
		}

		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		data := strings.TrimPrefix(line, "data:")
		data = strings.TrimPrefix(data, " ")
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var chunk wireStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil, fmt.Errorf("decode stream chunk: %w", err)
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			codeStr := ""
			if chunk.Error.Code != nil {
				codeStr = fmt.Sprint(chunk.Error.Code)
			}
			return nil, &APIError{
				StatusCode: http.StatusOK,
				Type:       chunk.Error.Type,
				Code:       codeStr,
				Message:    chunk.Error.Message,
			}
		}

		if chunk.ID != "" {
			resp.ID = chunk.ID
		}
		if chunk.Model != "" {
			resp.Model = chunk.Model
		}
		if chunk.Usage != nil {
			resp.Usage = chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			continue
		}

		choice := chunk.Choices[0]
		var delta StreamDelta
		hasDelta := false

		if choice.Delta.Content != "" {
			contentBuf.WriteString(choice.Delta.Content)
			delta.Content = choice.Delta.Content
			hasDelta = true
		}
		if choice.Delta.ReasoningContent != "" {
			reasoningBuf.WriteString(choice.Delta.ReasoningContent)
			delta.ReasoningContent = choice.Delta.ReasoningContent
			hasDelta = true
		}
		if len(choice.Delta.ToolCalls) > 0 {
			for _, tcDelta := range choice.Delta.ToolCalls {
				idx := tcDelta.Index
				if idx < 0 {
					idx = 0
				}
				for len(toolCalls) <= idx {
					toolCalls = append(toolCalls, ToolCall{Type: "function"})
				}
				if tcDelta.ID != "" {
					toolCalls[idx].ID = tcDelta.ID
				}
				if tcDelta.Type != "" {
					toolCalls[idx].Type = tcDelta.Type
				}
				if tcDelta.Function.Name != "" {
					toolCalls[idx].Function.Name += tcDelta.Function.Name
				}
				if tcDelta.Function.Arguments != "" {
					toolCalls[idx].Function.Arguments += tcDelta.Function.Arguments
				}
				delta.ToolCallDeltas = append(delta.ToolCallDeltas, ToolCallDelta{
					Index:     idx,
					ID:        tcDelta.ID,
					Type:      tcDelta.Type,
					Name:      tcDelta.Function.Name,
					Arguments: tcDelta.Function.Arguments,
				})
				hasDelta = true
			}
		}
		if choice.FinishReason != "" {
			resp.FinishReason = choice.FinishReason
			delta.FinishReason = choice.FinishReason
			hasDelta = true
		}

		if hasDelta && onDelta != nil {
			onDelta(delta)
		}
	}

	if err := scanner.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("stream chat canceled: %w", ctxErr)
		}
		return nil, fmt.Errorf("read sse stream: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("stream chat canceled: %w", err)
	}

	for i := range toolCalls {
		if toolCalls[i].Type == "" {
			toolCalls[i].Type = "function"
		}
		if toolCalls[i].ID == "" {
			toolCalls[i].ID = fmt.Sprintf("call_%d", i)
		}
	}

	resp.Content = contentBuf.String()
	resp.ReasoningContent = reasoningBuf.String()
	resp.ToolCalls = toolCalls
	return resp, nil
}
