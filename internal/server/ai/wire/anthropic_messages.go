package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	anthDefaultVersion             = "2023-06-01"
	anthDefaultMaxTokens           = 8192
	anthMinThinkingBudget          = 1024
	anthBudgetHeadroomTokens       = 4096
	anthDefaultMaxCacheBreakpoints = 3
	anthInterleavedThinkingBeta    = "interleaved-thinking-2025-05-14"
	anthTestConnectionMaxTokens    = 64
)

var _ Driver = (*AnthropicMessagesDriver)(nil)

// AnthropicMessagesDriver implements the pure-Go Anthropic Messages API
// streaming wire protocol (/v1/messages SSE).
type AnthropicMessagesDriver struct{}

// NewAnthropicMessagesDriver creates a new AnthropicMessagesDriver instance.
func NewAnthropicMessagesDriver() *AnthropicMessagesDriver {
	return &AnthropicMessagesDriver{}
}

// WireAPI returns store.WireAPIAnthropicMessages.
func (d *AnthropicMessagesDriver) WireAPI() store.WireAPI {
	return store.WireAPIAnthropicMessages
}

// --- Outbound request schema (all unexported symbols prefixed with anth) ---

type anthCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

type anthBlock interface {
	anthMarkCacheable(cc *anthCacheControl) bool
}

type anthTextBlock struct {
	Type         string            `json:"type"`
	Text         string            `json:"text"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
	ephemeral    bool
}

func (b *anthTextBlock) anthMarkCacheable(cc *anthCacheControl) bool {
	if b.ephemeral {
		return false
	}
	b.CacheControl = cc
	return true
}

type anthImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthImageBlock struct {
	Type         string            `json:"type"`
	Source       anthImageSource   `json:"source"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

func (b *anthImageBlock) anthMarkCacheable(cc *anthCacheControl) bool {
	b.CacheControl = cc
	return true
}

type anthThinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

func (b *anthThinkingBlock) anthMarkCacheable(_ *anthCacheControl) bool {
	return false
}

type anthRedactedThinkingBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

func (b *anthRedactedThinkingBlock) anthMarkCacheable(_ *anthCacheControl) bool {
	return false
}

type anthToolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func (b *anthToolUseBlock) anthMarkCacheable(_ *anthCacheControl) bool {
	return false
}

type anthToolResultBlock struct {
	Type         string            `json:"type"`
	ToolUseID    string            `json:"tool_use_id"`
	Content      string            `json:"content"`
	IsError      bool              `json:"is_error"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

func (b *anthToolResultBlock) anthMarkCacheable(cc *anthCacheControl) bool {
	b.CacheControl = cc
	return true
}

type anthSystemBlock struct {
	Type         string            `json:"type"`
	Text         string            `json:"text"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthMessage struct {
	Role    string      `json:"role"`
	Content []anthBlock `json:"content"`
}

type anthTool struct {
	Name         string            `json:"name"`
	Description  string            `json:"description,omitempty"`
	InputSchema  any               `json:"input_schema"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthToolChoice struct {
	Type string `json:"type"`
}

type anthThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

type anthOutputConfig struct {
	Effort string `json:"effort"`
}

type anthRequest struct {
	Model        string              `json:"model"`
	MaxTokens    int                 `json:"max_tokens"`
	Stream       bool                `json:"stream"`
	System       []anthSystemBlock   `json:"system,omitempty"`
	Messages     []anthMessage       `json:"messages"`
	Tools        []anthTool          `json:"tools,omitempty"`
	ToolChoice   *anthToolChoice     `json:"tool_choice,omitempty"`
	Temperature  *float64            `json:"temperature,omitempty"`
	Thinking     *anthThinkingConfig `json:"thinking,omitempty"`
	OutputConfig *anthOutputConfig   `json:"output_config,omitempty"`
}

// --- Inbound SSE schema ---

type anthRawUsage struct {
	InputTokens              *int `json:"input_tokens"`
	OutputTokens             *int `json:"output_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
}

type anthRawMessage struct {
	ID         string        `json:"id"`
	Model      string        `json:"model"`
	StopReason string        `json:"stop_reason"`
	Usage      *anthRawUsage `json:"usage"`
}

type anthRawContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type anthRawDelta struct {
	Type         string `json:"type"`
	Text         string `json:"text"`
	Thinking     string `json:"thinking"`
	Signature    string `json:"signature"`
	PartialJSON  string `json:"partial_json"`
	StopReason   string `json:"stop_reason"`
	StopSequence string `json:"stop_sequence"`
}

type anthRawError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthSSEFrame struct {
	Type         string               `json:"type"`
	Index        int                  `json:"index"`
	Message      *anthRawMessage      `json:"message"`
	ContentBlock *anthRawContentBlock `json:"content_block"`
	Delta        *anthRawDelta        `json:"delta"`
	Usage        *anthRawUsage        `json:"usage"`
	Error        *anthRawError        `json:"error"`
}

type anthStreamBlock struct {
	blockIndex   int
	kind         string
	block        ContentBlock
	textBuf      strings.Builder
	thinkBuf     strings.Builder
	sigBuf       strings.Builder
	argsBuf      strings.Builder
	initialInput string
	stopped      bool
}

// StreamChat executes a streaming Anthropic Messages API request and emits
// normalized StreamEvent callbacks while assembling the ordered ChatResponse.
func (d *AnthropicMessagesDriver) StreamChat(
	ctx context.Context,
	cfg DriverConfig,
	req ChatRequest,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("anthropic messages: context canceled: %w", err)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.ModelID)
	}
	if model == "" {
		return nil, fmt.Errorf("anthropic messages: empty model id: %w", ErrInvalidRequest)
	}

	endpoint, err := NormalizeEndpointURL(store.WireAPIAnthropicMessages, cfg.BaseURL, model, false)
	if err != nil {
		return nil, fmt.Errorf("anthropic messages: %w", err)
	}

	payload, useInterleavedBeta := anthBuildRequest(cfg, req, model)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("anthropic messages: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("anthropic messages: build http request: %w", err)
	}

	anthApplyHeaders(httpReq.Header, cfg, req, useInterleavedBeta)

	client := cfg.HTTPClient
	if client == nil {
		return nil, fmt.Errorf("anthropic messages: http client is required: %w", ErrInvalidRequest)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("anthropic messages: execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := ParseAPIError(resp.StatusCode, resp.Body)
		anthEmit(onEvent, StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: apiErr.Error(),
		})
		return nil, fmt.Errorf("anthropic messages: %w", apiErr)
	}

	return anthConsumeSSE(ctx, resp.Body, cfg.ProviderType, model, onEvent)
}

// TestConnection runs a minimal streaming probe with a ping tool (MaxTokens=64,
// thinking disabled) to verify credentials, reachability, and tool support.
func (d *AnthropicMessagesDriver) TestConnection(ctx context.Context, cfg DriverConfig) (*ConnectionTestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	model := strings.TrimSpace(cfg.ModelID)
	start := time.Now()

	probeReq := ChatRequest{
		Model:        model,
		SystemPrompt: "You are a connectivity test assistant. Reply briefly or call the ping tool.",
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "Reply with pong or call the ping tool."},
				},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "ping",
				Description: "Connectivity test ping tool.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"message": map[string]any{
							"type":        "string",
							"description": "Optional echo string",
						},
					},
				},
			},
		},
		ToolChoice:    "auto",
		MaxTokens:     anthTestConnectionMaxTokens,
		ThinkingLevel: ThinkingLevelOff,
	}

	chatResp, err := d.StreamChat(ctx, cfg, probeReq, nil)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return &ConnectionTestResult{
			OK:                   false,
			LatencyMS:            latency,
			Model:                model,
			ToolCallingSupported: false,
			Message:              err.Error(),
		}, fmt.Errorf("anthropic messages test connection: %w", err)
	}

	resModel := chatResp.Model
	if resModel == "" {
		resModel = model
	}

	return &ConnectionTestResult{
		OK:                   true,
		LatencyMS:            latency,
		Model:                resModel,
		ToolCallingSupported: true,
		Message:              "connection succeeded",
	}, nil
}

// --- Request construction helpers ---

func anthBuildRequest(cfg DriverConfig, req ChatRequest, model string) (anthRequest, bool) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = cfg.MaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = anthDefaultMaxTokens
	}

	temperature := req.Temperature
	if temperature == nil {
		temperature = cfg.Temperature
	}

	thinkingCfg, outputCfg, useInterleavedBeta, adjustedMaxTokens := anthResolveThinking(cfg, req, model, maxTokens)
	maxTokens = adjustedMaxTokens

	payload := anthRequest{
		Model:        model,
		MaxTokens:    maxTokens,
		Stream:       true,
		Messages:     anthBuildMessages(cfg, req, model),
		Thinking:     thinkingCfg,
		OutputConfig: outputCfg,
	}

	// Hard rule: never send temperature when thinking is enabled.
	if thinkingCfg == nil && temperature != nil {
		t := *temperature
		payload.Temperature = &t
	}

	if strings.TrimSpace(req.SystemPrompt) != "" {
		payload.System = []anthSystemBlock{
			{
				Type: "text",
				Text: req.SystemPrompt,
			},
		}
	}

	if len(req.Tools) > 0 {
		tools := make([]anthTool, 0, len(req.Tools))
		for _, td := range req.Tools {
			schema := td.Parameters
			if schema == nil {
				schema = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
			}
			tools = append(tools, anthTool{
				Name:        td.Name,
				Description: td.Description,
				InputSchema: schema,
			})
		}
		payload.Tools = tools

		switch strings.ToLower(strings.TrimSpace(req.ToolChoice)) {
		case "auto":
			payload.ToolChoice = &anthToolChoice{Type: "auto"}
		case "any":
			payload.ToolChoice = &anthToolChoice{Type: "any"}
		case "none":
			payload.ToolChoice = &anthToolChoice{Type: "none"}
		}
	}

	if req.PromptCaching != nil {
		cfg.PromptCaching = req.PromptCaching
	}
	anthApplyPromptCaching(&payload, cfg)

	return payload, useInterleavedBeta
}

func anthResolveThinking(
	cfg DriverConfig,
	req ChatRequest,
	model string,
	maxTokens int,
) (*anthThinkingConfig, *anthOutputConfig, bool, int) {
	// Determine whether thinking is enabled with req.* overriding cfg.*.
	if req.OmitThinkingConfig || (req.ThinkingLevel == ThinkingLevelOff && req.ThinkingBudget <= 0) {
		return nil, nil, false, maxTokens
	}

	thinkingLevel := req.ThinkingLevel
	if thinkingLevel == "" {
		thinkingLevel = cfg.ThinkingLevel
	}

	thinkingBudget := req.ThinkingBudget
	if thinkingBudget <= 0 && req.ThinkingLevel == "" {
		thinkingBudget = cfg.ThinkingBudget
	} else if thinkingBudget <= 0 && req.ThinkingLevel != "" && req.ThinkingLevel != ThinkingLevelOff {
		// Explicit non-off req.ThinkingLevel can still inherit cfg.ThinkingBudget only if cfg set one
		// and model is not adaptive, or wait: if caller sets req.ThinkingLevel on an adaptive model
		// without req.ThinkingBudget, prefer adaptive mode over cfg.ThinkingBudget.
		if !anthSupportsAdaptiveThinking(model) {
			thinkingBudget = cfg.ThinkingBudget
		}
	}

	enabled := false
	if req.ThinkingBudget > 0 {
		enabled = true
	} else if req.ThinkingLevel != "" && req.ThinkingLevel != ThinkingLevelOff {
		enabled = true
	} else if cfg.ThinkingLevel == ThinkingLevelOff {
		enabled = false
	} else {
		enabled = (cfg.ThinkingLevel != "" && cfg.ThinkingLevel != ThinkingLevelOff) || cfg.ThinkingBudget > 0
	}

	if !enabled {
		return nil, nil, false, maxTokens
	}

	// Adaptive thinking for Claude 4.6+ when no explicit token budget is requested.
	if anthSupportsAdaptiveThinking(model) && thinkingBudget <= 0 {
		thinkingCfg := &anthThinkingConfig{
			Type:    "adaptive",
			Display: "summarized",
		}
		outputCfg := &anthOutputConfig{
			Effort: anthMapThinkingEffort(thinkingLevel),
		}
		return thinkingCfg, outputCfg, false, maxTokens
	}

	// Budgeted thinking: explicit thinkingBudget > 0 or non-4.6+ model with ThinkingLevel.
	budget := thinkingBudget
	if budget <= 0 {
		budget = anthDefaultThinkingBudget(thinkingLevel)
	}
	if budget < anthMinThinkingBudget {
		budget = anthMinThinkingBudget
	}
	if maxTokens <= budget {
		maxTokens = budget + anthBudgetHeadroomTokens
	}

	thinkingCfg := &anthThinkingConfig{
		Type:         "enabled",
		BudgetTokens: budget,
	}
	return thinkingCfg, nil, true, maxTokens
}

// AnthropicSupportsAdaptiveThinking reports whether modelID belongs to Claude 4.6+
// (e.g. claude-opus-4-6, claude-sonnet-4-6, claude-4-6, claude-sonnet-4.6, claude-5-*),
// which supports adaptive thinking without conflicting budget_tokens.
func AnthropicSupportsAdaptiveThinking(modelID string) bool {
	return anthSupportsAdaptiveThinking(modelID)
}

// anthSupportsAdaptiveThinking reports whether modelID belongs to Claude 4.6+
// (e.g. claude-opus-4-6, claude-sonnet-4-6, claude-4-6, claude-sonnet-4.6, claude-5-*).
func anthSupportsAdaptiveThinking(modelID string) bool {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	idx := strings.Index(lower, "claude")
	if idx < 0 {
		return false
	}
	rest := lower[idx+len("claude"):]
	tokens := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '-' || r == '.' || r == '_' || r == '/' || r == ':'
	})

	for i, tok := range tokens {
		major, ok := anthParseShortVersionNumber(tok)
		if !ok {
			continue
		}
		if major >= 5 {
			return true
		}
		if major == 4 {
			if i+1 < len(tokens) {
				if minor, okMinor := anthParseShortVersionNumber(tokens[i+1]); okMinor {
					return minor >= 6
				}
			}
			return false
		}
		return false
	}
	return false
}

func anthParseShortVersionNumber(tok string) (int, bool) {
	if len(tok) == 0 || len(tok) > 2 {
		return 0, false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(tok)
	if err != nil {
		return 0, false
	}
	return n, true
}

func anthMapThinkingEffort(level ThinkingLevel) string {
	switch level {
	case ThinkingLevelMinimal, ThinkingLevelLow:
		return "low"
	case ThinkingLevelMedium:
		return "medium"
	case ThinkingLevelHigh:
		return "high"
	case ThinkingLevelMax:
		return "max"
	default:
		return "medium"
	}
}

func anthDefaultThinkingBudget(level ThinkingLevel) int {
	switch level {
	case ThinkingLevelMinimal:
		return 1024
	case ThinkingLevelLow:
		return 2048
	case ThinkingLevelMedium:
		return 4096
	case ThinkingLevelHigh:
		return 8192
	case ThinkingLevelMax:
		return 16384
	default:
		return 4096
	}
}

func anthBuildMessages(cfg DriverConfig, req ChatRequest, model string) []anthMessage {
	transformed := TransformMessages(req.Messages, TransformTarget{
		ProviderType:   cfg.ProviderType,
		WireAPI:        store.WireAPIAnthropicMessages,
		ModelID:        model,
		SupportsVision: cfg.transformSupportsVision(),
	})

	out := make([]anthMessage, 0, len(transformed))
	for _, msg := range transformed {
		role := msg.Role
		if role != RoleUser && role != RoleAssistant {
			role = RoleUser
		}

		blocks := make([]anthBlock, 0, len(msg.Blocks))
		for _, b := range msg.Blocks {
			switch b.Type {
			case BlockTypeText:
				if strings.TrimSpace(b.Text) == "" {
					continue
				}
				blocks = append(blocks, &anthTextBlock{
					Type: "text",
					Text: b.Text,
				})

			case BlockTypeImage:
				b64 := encodeImageBase64(b)
				if b64 == "" {
					continue
				}
				mediaType := strings.TrimSpace(b.MIMEType)
				if mediaType == "" {
					mediaType = "image/png"
				}
				blocks = append(blocks, &anthImageBlock{
					Type: "image",
					Source: anthImageSource{
						Type:      "base64",
						MediaType: mediaType,
						Data:      b64,
					},
				})

			case BlockTypeThinking:
				if b.Redacted {
					if strings.TrimSpace(b.ThinkingSignature) == "" {
						continue
					}
					blocks = append(blocks, &anthRedactedThinkingBlock{
						Type: "redacted_thinking",
						Data: b.ThinkingSignature,
					})
					continue
				}
				// Never send thinking blocks with missing/empty signature.
				if strings.TrimSpace(b.ThinkingSignature) == "" {
					continue
				}
				blocks = append(blocks, &anthThinkingBlock{
					Type:      "thinking",
					Thinking:  b.Thinking,
					Signature: b.ThinkingSignature,
				})

			case BlockTypeToolCall:
				blocks = append(blocks, &anthToolUseBlock{
					Type:  "tool_use",
					ID:    b.ToolCallID,
					Name:  b.ToolName,
					Input: anthNormalizeToolInput(b.Arguments),
				})

			case BlockTypeToolResult:
				blocks = append(blocks, &anthToolResultBlock{
					Type:      "tool_result",
					ToolUseID: b.ToolCallID,
					Content:   b.ToolResultText,
					IsError:   b.IsError,
				})
			}
		}

		if len(blocks) == 0 {
			continue
		}

		// Preserve strict alternating roles even if an intermediate message had all
		// blocks filtered out (e.g. an assistant message with only unsigned thinking).
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			continue
		}

		out = append(out, anthMessage{
			Role:    role,
			Content: blocks,
		})
	}

	if ephem := strings.TrimSpace(req.EphemeralTail); ephem != "" {
		ephemBlock := &anthTextBlock{
			Type:      "text",
			Text:      ephem,
			ephemeral: true,
		}
		if len(out) > 0 && out[len(out)-1].Role == RoleUser {
			out[len(out)-1].Content = append(out[len(out)-1].Content, ephemBlock)
		} else {
			out = append(out, anthMessage{
				Role:    RoleUser,
				Content: []anthBlock{ephemBlock},
			})
		}
	}

	return out
}

func anthNormalizeToolInput(raw string) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage("{}")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(trimmed)
}

func anthApplyPromptCaching(payload *anthRequest, cfg DriverConfig) {
	if cfg.PromptCaching != nil && !*cfg.PromptCaching {
		return
	}

	maxBP := cfg.Compat.MaxCacheControlBreakpoints
	if maxBP <= 0 || maxBP > anthDefaultMaxCacheBreakpoints {
		maxBP = anthDefaultMaxCacheBreakpoints
	}

	newCC := func() *anthCacheControl {
		cc := &anthCacheControl{Type: "ephemeral"}
		if cfg.Compat.CacheTTL == CacheTTL1h {
			cc.TTL = string(CacheTTL1h)
		}
		return cc
	}

	used := 0
	// 1. Last block of system prompt.
	if used < maxBP && len(payload.System) > 0 {
		payload.System[len(payload.System)-1].CacheControl = newCC()
		used++
	}

	// 2. Last tool definition.
	if used < maxBP && len(payload.Tools) > 0 {
		payload.Tools[len(payload.Tools)-1].CacheControl = newCC()
		used++
	}

	// 3. Last persisted cacheable block (text, image, or tool_result, skipping ephemeral tail blocks)
	// of the LAST role=="user" message only.
	if used < maxBP {
		for i := len(payload.Messages) - 1; i >= 0; i-- {
			if payload.Messages[i].Role != RoleUser {
				continue
			}
			content := payload.Messages[i].Content
			for j := len(content) - 1; j >= 0; j-- {
				if content[j].anthMarkCacheable(newCC()) {
					used++
					break
				}
			}
			// Never mark earlier historical user messages.
			break
		}
	}
}

func anthApplyHeaders(header http.Header, cfg DriverConfig, req ChatRequest, useInterleavedBeta bool) {
	// 1. Apply caller ExtraHeaders first so protocol headers take precedence
	// (while anthropic-beta merges without clobbering user values).
	for k, v := range cfg.ExtraHeaders {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		header.Set(key, v)
	}

	// 2. Set Anthropic Messages protocol headers.
	header.Set("Content-Type", "application/json")
	header.Set("Accept", "text/event-stream")

	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		header.Set("x-api-key", apiKey)
	}

	version := strings.TrimSpace(cfg.Compat.AnthropicVersion)
	if version == "" {
		version = anthDefaultVersion
	}
	header.Set("anthropic-version", version)

	if useInterleavedBeta {
		merged := anthMergeBetaHeader(header.Get("anthropic-beta"), anthInterleavedThinkingBeta)
		if merged != "" {
			header.Set("anthropic-beta", merged)
		}
	}

	affinityKey := req.EffectiveAffinityKey()
	if cfg.Compat.InjectOpenCodeSessionHeader && affinityKey != "" {
		header.Set("x-opencode-session", affinityKey)
	}
	if customHeader := strings.TrimSpace(cfg.Compat.SessionAffinityHeader); customHeader != "" && affinityKey != "" {
		header.Set(customHeader, affinityKey)
	}
}

func anthMergeBetaHeader(existing, feature string) string {
	seen := make(map[string]struct{})
	var parts []string

	for _, raw := range strings.Split(existing, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		parts = append(parts, item)
	}

	feat := strings.TrimSpace(feature)
	if feat != "" {
		if _, ok := seen[feat]; !ok {
			parts = append(parts, feat)
		}
	}

	return strings.Join(parts, ",")
}

// --- SSE stream consumer ---

func anthConsumeSSE(
	ctx context.Context,
	body io.Reader,
	providerType store.ProviderType,
	requestedModel string,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	decoder := NewSSEDecoder(body)

	var (
		respID         string
		respModel      string
		rawStopReason  string
		stopReason     StopReason
		usage          TokenUsage
		hasUsage       bool
		sawMessageStop bool

		streamBlocks []*anthStreamBlock
		wireIdxToPos = make(map[int]int)
	)

	for {
		ev, err := decoder.Next(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			anthEmit(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: err.Error(),
			})
			return nil, fmt.Errorf("anthropic messages: read sse: %w", err)
		}

		data := strings.TrimSpace(ev.Data)
		if strings.EqualFold(strings.TrimSpace(ev.Event), "ping") {
			continue
		}
		if data == "" {
			continue
		}

		var frame anthSSEFrame
		if err := json.Unmarshal([]byte(data), &frame); err != nil {
			anthEmit(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: "malformed sse json frame",
			})
			return nil, fmt.Errorf("anthropic messages: decode sse json: %w", err)
		}

		eventType := strings.TrimSpace(frame.Type)
		if eventType == "" {
			eventType = strings.TrimSpace(ev.Event)
		}

		switch eventType {
		case "ping":
			continue

		case "message_start":
			if frame.Message != nil {
				if frame.Message.ID != "" {
					respID = frame.Message.ID
				}
				if frame.Message.Model != "" {
					respModel = frame.Message.Model
				}
				if anthMergeUsage(&usage, frame.Message.Usage) {
					hasUsage = true
				}
			}
			anthEmit(onEvent, StreamEvent{Type: StreamEventStart})

		case "content_block_start":
			if frame.ContentBlock == nil {
				continue
			}
			cb := frame.ContentBlock
			pos := len(streamBlocks)

			switch cb.Type {
			case "text":
				sb := &anthStreamBlock{
					blockIndex: pos,
					kind:       "text",
					block:      ContentBlock{Type: BlockTypeText},
				}
				if cb.Text != "" {
					sb.textBuf.WriteString(cb.Text)
				}
				streamBlocks = append(streamBlocks, sb)
				wireIdxToPos[frame.Index] = pos
				anthEmit(onEvent, StreamEvent{
					Type:       StreamEventTextStart,
					BlockIndex: pos,
				})
				if cb.Text != "" {
					anthEmit(onEvent, StreamEvent{
						Type:       StreamEventTextDelta,
						BlockIndex: pos,
						TextDelta:  cb.Text,
					})
				}

			case "thinking":
				sb := &anthStreamBlock{
					blockIndex: pos,
					kind:       "thinking",
					block:      ContentBlock{Type: BlockTypeThinking},
				}
				if cb.Thinking != "" {
					sb.thinkBuf.WriteString(cb.Thinking)
				}
				if cb.Signature != "" {
					sb.sigBuf.WriteString(cb.Signature)
				}
				streamBlocks = append(streamBlocks, sb)
				wireIdxToPos[frame.Index] = pos
				anthEmit(onEvent, StreamEvent{
					Type:       StreamEventThinkingStart,
					BlockIndex: pos,
				})
				if cb.Thinking != "" {
					anthEmit(onEvent, StreamEvent{
						Type:       StreamEventThinkingDelta,
						BlockIndex: pos,
						ThinkDelta: cb.Thinking,
					})
				}

			case "redacted_thinking":
				sb := &anthStreamBlock{
					blockIndex: pos,
					kind:       "redacted_thinking",
					block: ContentBlock{
						Type:              BlockTypeThinking,
						Redacted:          true,
						ThinkingSignature: cb.Data,
					},
				}
				streamBlocks = append(streamBlocks, sb)
				wireIdxToPos[frame.Index] = pos
				anthEmit(onEvent, StreamEvent{
					Type:       StreamEventThinkingStart,
					BlockIndex: pos,
				})

			case "tool_use":
				initInput := ""
				if trimmed := bytes.TrimSpace(cb.Input); len(trimmed) > 0 && string(trimmed) != "{}" && string(trimmed) != "null" {
					initInput = string(trimmed)
				}
				sb := &anthStreamBlock{
					blockIndex:   pos,
					kind:         "tool_use",
					initialInput: initInput,
					block: ContentBlock{
						Type:       BlockTypeToolCall,
						ToolCallID: cb.ID,
						ToolName:   cb.Name,
					},
				}
				streamBlocks = append(streamBlocks, sb)
				wireIdxToPos[frame.Index] = pos
				anthEmit(onEvent, StreamEvent{
					Type:       StreamEventToolCallStart,
					BlockIndex: pos,
					ToolCallID: cb.ID,
					ToolName:   cb.Name,
				})
			}

		case "content_block_delta":
			if frame.Delta == nil {
				continue
			}
			pos, ok := wireIdxToPos[frame.Index]
			if !ok || pos < 0 || pos >= len(streamBlocks) {
				continue
			}
			sb := streamBlocks[pos]

			switch frame.Delta.Type {
			case "text_delta":
				if frame.Delta.Text != "" {
					sb.textBuf.WriteString(frame.Delta.Text)
					anthEmit(onEvent, StreamEvent{
						Type:       StreamEventTextDelta,
						BlockIndex: sb.blockIndex,
						TextDelta:  frame.Delta.Text,
					})
				}

			case "thinking_delta":
				if frame.Delta.Thinking != "" {
					sb.thinkBuf.WriteString(frame.Delta.Thinking)
					anthEmit(onEvent, StreamEvent{
						Type:       StreamEventThinkingDelta,
						BlockIndex: sb.blockIndex,
						ThinkDelta: frame.Delta.Thinking,
					})
				}

			case "signature_delta":
				if frame.Delta.Signature != "" {
					sb.sigBuf.WriteString(frame.Delta.Signature)
				}

			case "input_json_delta":
				if frame.Delta.PartialJSON != "" {
					sb.argsBuf.WriteString(frame.Delta.PartialJSON)
					anthEmit(onEvent, StreamEvent{
						Type:       StreamEventToolCallDelta,
						BlockIndex: sb.blockIndex,
						ToolCallID: sb.block.ToolCallID,
						ToolName:   sb.block.ToolName,
						ArgsDelta:  frame.Delta.PartialJSON,
					})
				}
			}

		case "content_block_stop":
			pos, ok := wireIdxToPos[frame.Index]
			if !ok || pos < 0 || pos >= len(streamBlocks) {
				continue
			}
			anthFinalizeStreamBlock(streamBlocks[pos], onEvent)

		case "message_delta":
			if frame.Delta != nil && frame.Delta.StopReason != "" {
				rawStopReason = frame.Delta.StopReason
				stopReason = anthMapStopReason(rawStopReason)
			}
			if anthMergeUsage(&usage, frame.Usage) {
				hasUsage = true
				uCopy := usage
				anthEmit(onEvent, StreamEvent{
					Type:  StreamEventUsage,
					Usage: &uCopy,
				})
			}

		case "message_stop":
			sawMessageStop = true

		case "error":
			errType := ""
			errMsg := ""
			if frame.Error != nil {
				errType = frame.Error.Type
				errMsg = frame.Error.Message
			}
			apiErr := NewAPIError(anthErrorStatusCode(errType), errType, "", errMsg)
			anthEmit(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: apiErr.Error(),
			})
			return nil, fmt.Errorf("anthropic messages stream error: %w", apiErr)
		}

		if sawMessageStop {
			break
		}
	}

	if !sawMessageStop {
		const msg = "anthropic messages stream terminated without message_stop"
		anthEmit(onEvent, StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: msg,
		})
		return nil, fmt.Errorf("%s: %w", msg, ErrUpstream)
	}

	blocks := make([]ContentBlock, 0, len(streamBlocks))
	hasToolCall := false
	for _, sb := range streamBlocks {
		if !sb.stopped {
			anthFinalizeStreamBlock(sb, onEvent)
		}
		if sb.block.Type == BlockTypeToolCall {
			hasToolCall = true
		}
		blocks = append(blocks, sb.block)
	}

	if stopReason == "" {
		if hasToolCall {
			stopReason = StopReasonToolUse
		} else {
			stopReason = StopReasonStop
		}
	}

	var finalUsage *TokenUsage
	var doneUsage *TokenUsage
	if hasUsage {
		u1 := usage
		u2 := usage
		finalUsage = &u1
		doneUsage = &u2
	}

	if respModel == "" {
		respModel = requestedModel
	}

	anthEmit(onEvent, StreamEvent{
		Type:       StreamEventDone,
		StopReason: stopReason,
		Usage:      doneUsage,
	})

	return &ChatResponse{
		ID:            respID,
		Model:         respModel,
		Blocks:        blocks,
		StopReason:    stopReason,
		RawStopReason: rawStopReason,
		Usage:         finalUsage,
		Origin: MessageOrigin{
			ProviderType: providerType,
			WireAPI:      store.WireAPIAnthropicMessages,
			ModelID:      requestedModel,
			ResponseID:   respID,
		},
	}, nil
}

func anthFinalizeStreamBlock(sb *anthStreamBlock, onEvent func(StreamEvent)) {
	if sb == nil || sb.stopped {
		return
	}
	sb.stopped = true

	switch sb.kind {
	case "text":
		sb.block.Text = sb.textBuf.String()
		anthEmit(onEvent, StreamEvent{
			Type:       StreamEventTextEnd,
			BlockIndex: sb.blockIndex,
		})

	case "thinking":
		sb.block.Thinking = sb.thinkBuf.String()
		sb.block.ThinkingSignature = sb.sigBuf.String()
		anthEmit(onEvent, StreamEvent{
			Type:       StreamEventThinkingEnd,
			BlockIndex: sb.blockIndex,
		})

	case "redacted_thinking":
		sb.block.Redacted = true
		anthEmit(onEvent, StreamEvent{
			Type:       StreamEventThinkingEnd,
			BlockIndex: sb.blockIndex,
		})

	case "tool_use":
		rawArgs := strings.TrimSpace(sb.argsBuf.String())
		if rawArgs == "" {
			if sb.initialInput != "" {
				rawArgs = sb.initialInput
			} else {
				rawArgs = "{}"
			}
		}
		sb.block.Arguments = rawArgs
		tcCopy := sb.block
		anthEmit(onEvent, StreamEvent{
			Type:       StreamEventToolCallEnd,
			BlockIndex: sb.blockIndex,
			ToolCallID: sb.block.ToolCallID,
			ToolName:   sb.block.ToolName,
			ToolCall:   &tcCopy,
		})
	}
}

func anthMergeUsage(dst *TokenUsage, src *anthRawUsage) bool {
	if dst == nil || src == nil {
		return false
	}
	clamp0 := func(v int) int {
		if v < 0 {
			return 0
		}
		return v
	}
	updated := false
	if src.InputTokens != nil {
		v := clamp0(*src.InputTokens)
		if v > 0 || dst.InputTokens == 0 {
			dst.InputTokens = v
			updated = true
		}
	}
	if src.OutputTokens != nil {
		v := clamp0(*src.OutputTokens)
		if v > 0 || dst.OutputTokens == 0 {
			dst.OutputTokens = v
			updated = true
		}
	}
	if src.CacheReadInputTokens != nil {
		v := clamp0(*src.CacheReadInputTokens)
		if v > 0 || dst.CacheReadTokens == 0 {
			dst.CacheReadTokens = v
			updated = true
		}
	}
	if src.CacheCreationInputTokens != nil {
		v := clamp0(*src.CacheCreationInputTokens)
		if v > 0 || dst.CacheWriteTokens == 0 {
			dst.CacheWriteTokens = v
			updated = true
		}
	}
	if updated {
		dst.TotalTokens = dst.TotalInputTokens() + dst.OutputTokens
	}
	return updated
}

func anthMapStopReason(raw string) StopReason {
	switch strings.TrimSpace(raw) {
	case "end_turn", "stop_sequence":
		return StopReasonStop
	case "tool_use":
		return StopReasonToolUse
	case "max_tokens":
		return StopReasonLength
	default:
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		return StopReasonStop
	}
}

func anthErrorStatusCode(errType string) int {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "invalid_request_error":
		return http.StatusBadRequest
	case "not_found_error":
		return http.StatusNotFound
	case "request_too_large":
		return http.StatusRequestEntityTooLarge
	case "overloaded_error":
		return 529
	default:
		return http.StatusBadGateway
	}
}

func anthEmit(onEvent func(StreamEvent), ev StreamEvent) {
	if onEvent != nil {
		onEvent(ev)
	}
}
