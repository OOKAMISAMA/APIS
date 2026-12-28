package wire

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	oaiRespMinMaxOutputTokens = 16
	oaiRespPromptCacheKeyMax  = 64
	oaiRespToolItemIDMax      = 64
	oaiRespCodexBetaHeader    = "responses=experimental"
	oaiRespCodexOriginator    = "apis"
)

// OpenAIResponsesDriver implements the OpenAI Responses API (/responses) and
// ChatGPT Codex Responses (/codex/responses) pure-Go streaming wire protocol.
type OpenAIResponsesDriver struct{}

var _ Driver = (*OpenAIResponsesDriver)(nil)

// NewOpenAIResponsesDriver creates a stateless OpenAI Responses wire driver.
func NewOpenAIResponsesDriver() *OpenAIResponsesDriver {
	return &OpenAIResponsesDriver{}
}

// WireAPI returns store.WireAPIOpenAIResponses.
func (d *OpenAIResponsesDriver) WireAPI() store.WireAPI {
	return store.WireAPIOpenAIResponses
}

// --- Request wire DTOs (oaiResp prefix to prevent package symbol collisions) ---

type oaiRespRequest struct {
	Model             string            `json:"model"`
	Input             []any             `json:"input"`
	Stream            bool              `json:"stream"`
	Store             bool              `json:"store"`
	Include           []string          `json:"include,omitempty"`
	ParallelToolCalls *bool             `json:"parallel_tool_calls,omitempty"`
	Text              *oaiRespTextCfg   `json:"text,omitempty"`
	Tools             []oaiRespToolDef  `json:"tools,omitempty"`
	ToolChoice        string            `json:"tool_choice,omitempty"`
	MaxOutputTokens   *int              `json:"max_output_tokens,omitempty"`
	Temperature       *float64          `json:"temperature,omitempty"`
	Reasoning         *oaiRespReasoning `json:"reasoning,omitempty"`
	PromptCacheKey    string            `json:"prompt_cache_key,omitempty"`
}

type oaiRespTextCfg struct {
	Verbosity string `json:"verbosity,omitempty"`
}

type oaiRespReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type oaiRespToolDef struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type oaiRespSystemMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type oaiRespUserMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type oaiRespInputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type oaiRespInputImage struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
	Detail   string `json:"detail,omitempty"`
}

type oaiRespAssistantMessage struct {
	Type    string              `json:"type"`
	ID      string              `json:"id,omitempty"`
	Phase   string              `json:"phase,omitempty"`
	Role    string              `json:"role"`
	Status  string              `json:"status"`
	Content []oaiRespOutputText `json:"content"`
}

type oaiRespOutputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type oaiRespFunctionCallItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaiRespFunctionCallOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

type oaiRespTextSignature struct {
	Version int    `json:"v"`
	ID      string `json:"id"`
	Phase   string `json:"phase,omitempty"`
}

// --- Response / SSE wire DTOs ---

type oaiRespSSEPayload struct {
	Type        string            `json:"type"`
	OutputIndex int               `json:"output_index"`
	ItemID      string            `json:"item_id"`
	Delta       string            `json:"delta"`
	Arguments   string            `json:"arguments"`
	Item        json.RawMessage   `json:"item"`
	Response    *oaiRespResponse  `json:"response"`
	Error       *oaiRespErrorBody `json:"error"`
	Code        any               `json:"code"`
	Message     string            `json:"message"`
	PlanType    string            `json:"plan_type"`
	ResetsAt    int64             `json:"resets_at"`
}

type oaiRespResponse struct {
	ID                string                    `json:"id"`
	Model             string                    `json:"model"`
	Status            string                    `json:"status"`
	Output            []json.RawMessage         `json:"output"`
	Usage             *oaiRespUsage             `json:"usage"`
	Error             *oaiRespErrorBody         `json:"error"`
	IncompleteDetails *oaiRespIncompleteDetails `json:"incomplete_details"`
}

type oaiRespIncompleteDetails struct {
	Reason string `json:"reason"`
}

type oaiRespUsage struct {
	InputTokens         int                        `json:"input_tokens"`
	OutputTokens        int                        `json:"output_tokens"`
	TotalTokens         int                        `json:"total_tokens"`
	InputTokensDetails  oaiRespInputTokensDetails  `json:"input_tokens_details"`
	OutputTokensDetails oaiRespOutputTokensDetails `json:"output_tokens_details"`
}

type oaiRespInputTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

type oaiRespOutputTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

type oaiRespErrorBody struct {
	Type     string `json:"type"`
	Code     any    `json:"code"`
	Message  string `json:"message"`
	Status   int    `json:"status"`
	PlanType string `json:"plan_type"`
	ResetsAt int64  `json:"resets_at"`
}

type oaiRespOutputItem struct {
	Type             string                   `json:"type"`
	ID               string                   `json:"id"`
	Status           string                   `json:"status"`
	Phase            string                   `json:"phase"`
	CallID           string                   `json:"call_id"`
	Name             string                   `json:"name"`
	Arguments        string                   `json:"arguments"`
	EncryptedContent string                   `json:"encrypted_content"`
	Summary          []oaiRespReasoningPart   `json:"summary"`
	Content          []oaiRespMessagePart     `json:"content"`
}

type oaiRespReasoningPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type oaiRespMessagePart struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

type oaiRespActiveItem struct {
	outputIndex int
	itemType    string
	itemID      string
	callID      string
	name        string
	blockIndex  int
	started     bool
	completed   bool
}

// StreamChat executes a streaming inference call against OpenAI Responses or ChatGPT Codex.
func (d *OpenAIResponsesDriver) StreamChat(
	ctx context.Context,
	cfg DriverConfig,
	req ChatRequest,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("openai_responses stream chat canceled: %w", err)
	}

	emit := func(ev StreamEvent) {
		if onEvent != nil {
			onEvent(ev)
		}
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.ModelID)
	}
	if model == "" {
		return nil, fmt.Errorf("openai_responses: empty model_id: %w", ErrInvalidRequest)
	}

	codexMode := cfg.Compat.CodexMode || cfg.ProviderType == store.ProviderTypeCodex
	endpoint, err := NormalizeEndpointURL(store.WireAPIOpenAIResponses, cfg.BaseURL, model, codexMode)
	if err != nil {
		return nil, fmt.Errorf("openai_responses: %w", err)
	}

	payload, clampedSessionID, promptCachingEnabled := oaiRespBuildRequest(cfg, req, model, codexMode)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("openai_responses: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("openai_responses: build http request: %w", err)
	}
	oaiRespApplyHeaders(httpReq.Header, cfg, req, codexMode, clampedSessionID, promptCachingEnabled)

	client, err := oaiRespResolveHTTPClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("openai_responses: resolve http client: %w", err)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("openai_responses: request canceled: %w", ctx.Err())
		}
		return nil, fmt.Errorf("openai_responses: http request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := oaiRespParseHTTPError(resp.StatusCode, resp.Body)
		emit(StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: oaiRespErrorMessage(apiErr),
		})
		return nil, apiErr
	}

	return oaiRespConsumeSSEStream(ctx, resp.Body, cfg, model, emit)
}

// TestConnection verifies provider connectivity and Tool Calling capability using
// a streaming probe (required by Codex and standard Responses endpoints alike).
func (d *OpenAIResponsesDriver) TestConnection(ctx context.Context, cfg DriverConfig) (*ConnectionTestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()

	model := strings.TrimSpace(cfg.ModelID)
	codexMode := cfg.Compat.CodexMode || cfg.ProviderType == store.ProviderTypeCodex

	probeReq := ChatRequest{
		Model:        model,
		SystemPrompt: "You are a connectivity test assistant. Keep responses concise.",
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{Type: BlockTypeText, Text: "Call the ping tool or reply pong."},
				},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:        "ping",
				Description: "Connectivity health check probe.",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
		},
		ToolChoice: "auto",
	}
	if !codexMode {
		probeReq.MaxTokens = 32
	}

	resp, err := d.StreamChat(ctx, cfg, probeReq, nil)
	if err == nil {
		resolvedModel := resp.Model
		if resolvedModel == "" {
			resolvedModel = model
		}
		return &ConnectionTestResult{
			OK:                   true,
			LatencyMS:            time.Since(start).Milliseconds(),
			Model:                resolvedModel,
			ToolCallingSupported: true,
			Message:              "connection verified",
		}, nil
	}

	// Non-Codex endpoints that reject tools with HTTP 400 fall back to a plain-text streaming probe.
	var apiErr *APIError
	if !codexMode && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
		fallbackReq := ChatRequest{
			Model:        model,
			SystemPrompt: "You are a connectivity test assistant.",
			Messages: []UnifiedMessage{
				{
					Role: RoleUser,
					Blocks: []ContentBlock{
						{Type: BlockTypeText, Text: "Reply pong."},
					},
				},
			},
			MaxTokens: 32,
		}
		fbResp, fbErr := d.StreamChat(ctx, cfg, fallbackReq, nil)
		if fbErr == nil {
			resolvedModel := fbResp.Model
			if resolvedModel == "" {
				resolvedModel = model
			}
			return &ConnectionTestResult{
				OK:                   true,
				LatencyMS:            time.Since(start).Milliseconds(),
				Model:                resolvedModel,
				ToolCallingSupported: false,
				Message:              "connection verified (tool calling not supported)",
			}, nil
		}
		return nil, fbErr
	}

	return nil, err
}

func oaiRespResolveHTTPClient(cfg DriverConfig) (*http.Client, error) {
	if cfg.HTTPClient == nil {
		return nil, fmt.Errorf("http client is required: %w", ErrInvalidRequest)
	}
	return cfg.HTTPClient, nil
}

func oaiRespApplyHeaders(
	headers http.Header,
	cfg DriverConfig,
	req ChatRequest,
	codexMode bool,
	clampedSessionID string,
	promptCachingEnabled bool,
) {
	for k, v := range cfg.ExtraHeaders {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		headers.Set(key, strings.TrimSpace(v))
	}

	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")

	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		headers.Set("Authorization", "Bearer "+apiKey)
	}

	affinityKey := req.EffectiveAffinityKey()
	if cfg.Compat.InjectOpenCodeSessionHeader && affinityKey != "" {
		headers.Set("x-opencode-session", affinityKey)
	}
	if customHeader := strings.TrimSpace(cfg.Compat.SessionAffinityHeader); customHeader != "" && affinityKey != "" {
		headers.Set(customHeader, affinityKey)
	}

	if codexMode {
		if accountID := strings.TrimSpace(cfg.AccountID); accountID != "" {
			headers.Set("chatgpt-account-id", accountID)
		}
		headers.Set("OpenAI-Beta", oaiRespCodexBetaHeader)
		headers.Set("originator", oaiRespCodexOriginator)
		// Strictly prevent underscore session_id header in Codex mode.
		headers.Del("session_id")
		if clampedSessionID != "" && promptCachingEnabled {
			headers.Set("session-id", clampedSessionID)
			headers.Set("x-client-request-id", clampedSessionID)
		}
	}
}

func oaiRespBuildRequest(
	cfg DriverConfig,
	req ChatRequest,
	model string,
	codexMode bool,
) (oaiRespRequest, string, bool) {
	transformed := TransformMessages(req.Messages, TransformTarget{
		ProviderType:   cfg.ProviderType,
		WireAPI:        store.WireAPIOpenAIResponses,
		ModelID:        model,
		SupportsVision: cfg.transformSupportsVision(),
	})

	sysRole := "system"
	if codexMode || cfg.Compat.SupportsDeveloperRole {
		sysRole = "developer"
	}

	input := make([]any, 0, len(transformed)+1)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		input = append(input, oaiRespSystemMessage{
			Role:    sysRole,
			Content: req.SystemPrompt,
		})
	}

	hasEncryptedReasoning := false
	toolCallSeq := 0

	for _, msg := range transformed {
		switch msg.Role {
		case RoleSystem:
			text := oaiRespJoinTextBlocks(msg.Blocks)
			if strings.TrimSpace(text) != "" {
				input = append(input, oaiRespSystemMessage{
					Role:    sysRole,
					Content: text,
				})
			}

		case RoleUser:
			var parts []any
			for _, b := range msg.Blocks {
				switch b.Type {
				case BlockTypeText:
					if b.Text != "" {
						parts = append(parts, oaiRespInputText{
							Type: "input_text",
							Text: b.Text,
						})
					}
				case BlockTypeImage:
					if uri := imageDataURI(b); uri != "" {
						parts = append(parts, oaiRespInputImage{
							Type:     "input_image",
							ImageURL: uri,
							Detail:   imageDetailOrDefault(b),
						})
					}
				case BlockTypeToolResult:
					callID := oaiRespExtractCallID(b.ToolCallID)
					input = append(input, oaiRespFunctionCallOutputItem{
						Type:   "function_call_output",
						CallID: callID,
						Output: b.ToolResultText,
					})
				}
			}
			if len(parts) > 0 {
				input = append(input, oaiRespUserMessage{
					Role:    "user",
					Content: parts,
				})
			}

		case RoleAssistant:
			for _, b := range msg.Blocks {
				switch b.Type {
				case BlockTypeThinking:
					sig := strings.TrimSpace(b.ThinkingSignature)
					if oaiRespIsJSONObject(sig) {
						hasEncryptedReasoning = true
						input = append(input, json.RawMessage(sig))
					}

				case BlockTypeText:
					var id, phase string
					if sig := strings.TrimSpace(b.TextSignature); sig != "" {
						var parsed oaiRespTextSignature
						if json.Unmarshal([]byte(sig), &parsed) == nil && parsed.ID != "" {
							id = parsed.ID
							phase = parsed.Phase
						}
					}
					if b.Text == "" && id == "" {
						continue
					}
					input = append(input, oaiRespAssistantMessage{
						Type:   "message",
						ID:     id,
						Phase:  phase,
						Role:   "assistant",
						Status: "completed",
						Content: []oaiRespOutputText{
							{Type: "output_text", Text: b.Text},
						},
					})

				case BlockTypeToolCall:
					toolCallSeq++
					callID, itemID := oaiRespNormalizeReplayToolIDs(b.ToolCallID, b.ToolName, toolCallSeq)
					args := strings.TrimSpace(b.Arguments)
					if args == "" {
						args = "{}"
					}
					input = append(input, oaiRespFunctionCallItem{
						Type:      "function_call",
						ID:        itemID,
						CallID:    callID,
						Name:      b.ToolName,
						Arguments: args,
					})
				}
			}

		case RoleToolResult:
			for _, b := range msg.Blocks {
				if b.Type != BlockTypeToolResult {
					continue
				}
				callID := oaiRespExtractCallID(b.ToolCallID)
				input = append(input, oaiRespFunctionCallOutputItem{
					Type:   "function_call_output",
					CallID: callID,
					Output: b.ToolResultText,
				})
			}
		}
	}

	// Attach EphemeralTail strictly AFTER TransformMessages without inventing a trailing user message
	// after function_call_output items.
	if ephem := strings.TrimSpace(req.EphemeralTail); ephem != "" {
		if len(input) > 0 {
			switch last := input[len(input)-1].(type) {
			case oaiRespUserMessage:
				last.Content = append(last.Content, oaiRespInputText{
					Type: "input_text",
					Text: ephem,
				})
				input[len(input)-1] = last
			case oaiRespFunctionCallOutputItem:
				if last.Output != "" {
					last.Output = last.Output + "\n\n" + ephem
				} else {
					last.Output = ephem
				}
				input[len(input)-1] = last
			default:
				input = append(input, oaiRespSystemMessage{
					Role:    sysRole,
					Content: ephem,
				})
			}
		} else {
			input = append(input, oaiRespSystemMessage{
				Role:    sysRole,
				Content: ephem,
			})
		}
	}

	thinkingLevel := req.ThinkingLevel
	if req.OmitThinkingConfig {
		thinkingLevel = ""
	} else if thinkingLevel == "" {
		thinkingLevel = cfg.ThinkingLevel
	}
	thinkingEnabled := !req.OmitThinkingConfig && thinkingLevel != "" && thinkingLevel != ThinkingLevelOff

	promptCachingEnabled := cfg.PromptCaching == nil || *cfg.PromptCaching
	if req.PromptCaching != nil {
		promptCachingEnabled = *req.PromptCaching
	}
	clampedSessionID := ClampAffinityKey(req.EffectiveAffinityKey(), oaiRespPromptCacheKeyMax)

	payload := oaiRespRequest{
		Model:  model,
		Input:  input,
		Stream: true,
		Store:  false,
	}

	if codexMode {
		parallel := true
		payload.Store = false
		payload.Include = []string{"reasoning.encrypted_content"}
		payload.ParallelToolCalls = &parallel
		payload.Text = &oaiRespTextCfg{Verbosity: "low"}
		if clampedSessionID != "" && promptCachingEnabled {
			payload.PromptCacheKey = clampedSessionID
		}
	} else {
		if cfg.Compat.SupportsStore != nil && *cfg.Compat.SupportsStore {
			payload.Store = true
		}
		if thinkingEnabled || hasEncryptedReasoning {
			payload.Include = []string{"reasoning.encrypted_content"}
		}
		maxTokens := req.MaxTokens
		if maxTokens <= 0 {
			maxTokens = cfg.MaxTokens
		}
		if maxTokens > 0 {
			if maxTokens < oaiRespMinMaxOutputTokens {
				maxTokens = oaiRespMinMaxOutputTokens
			}
			payload.MaxOutputTokens = &maxTokens
		}
		temp := req.Temperature
		if temp == nil {
			temp = cfg.Temperature
		}
		if temp != nil && !thinkingEnabled {
			t := *temp
			payload.Temperature = &t
		}
		if clampedSessionID != "" && promptCachingEnabled && !cfg.Compat.DisablePromptCacheRetention {
			payload.PromptCacheKey = clampedSessionID
		}
	}

	if thinkingEnabled {
		summary := strings.TrimSpace(cfg.ReasoningSummary)
		if summary == "" {
			summary = "auto"
		}
		payload.Reasoning = &oaiRespReasoning{
			Effort:  oaiRespMapReasoningEffort(thinkingLevel),
			Summary: summary,
		}
	}

	if len(req.Tools) > 0 {
		tools := make([]oaiRespToolDef, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
			}
			tools = append(tools, oaiRespToolDef{
				Type:        "function",
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			})
		}
		payload.Tools = tools

		switch strings.ToLower(strings.TrimSpace(req.ToolChoice)) {
		case "auto":
			payload.ToolChoice = "auto"
		case "none":
			payload.ToolChoice = "none"
		case "any", "required":
			payload.ToolChoice = "required"
		}
	}

	return payload, clampedSessionID, promptCachingEnabled
}

func oaiRespConsumeSSEStream(
	ctx context.Context,
	body io.Reader,
	cfg DriverConfig,
	requestedModel string,
	emit func(StreamEvent),
) (*ChatResponse, error) {
	decoder := NewSSEDecoder(body)

	var (
		responseID       string
		responseModel    string
		started          bool
		completed        bool
		incomplete       bool
		incompleteReason string
		usage            *TokenUsage
		respBlocks       []ContentBlock
		thinkBufs        = make(map[int]*strings.Builder)
		textBufs         = make(map[int]*strings.Builder)
		argBufs          = make(map[int]*strings.Builder)

		itemsByOutputIndex = make(map[int]*oaiRespActiveItem)
		itemsByID          = make(map[string]*oaiRespActiveItem)
		allItems           []*oaiRespActiveItem
		reasoningItems     []*oaiRespActiveItem

		currentReasoning *oaiRespActiveItem
		currentMessage   *oaiRespActiveItem
		currentFuncCall  *oaiRespActiveItem
	)

	ensureStarted := func() {
		if !started {
			started = true
			emit(StreamEvent{Type: StreamEventStart})
		}
	}

	registerItem := func(item *oaiRespActiveItem) {
		allItems = append(allItems, item)
		itemsByOutputIndex[item.outputIndex] = item
		if item.itemID != "" {
			itemsByID[item.itemID] = item
		}
		switch item.itemType {
		case "reasoning":
			reasoningItems = append(reasoningItems, item)
			currentReasoning = item
		case "message":
			currentMessage = item
		case "function_call":
			currentFuncCall = item
		}
	}

	lookupItem := func(itemType string, itemID string, outputIndex int) *oaiRespActiveItem {
		if itemID != "" {
			if it, ok := itemsByID[itemID]; ok {
				return it
			}
		}
		if it, ok := itemsByOutputIndex[outputIndex]; ok && (itemType == "" || it.itemType == itemType) {
			return it
		}
		switch itemType {
		case "reasoning":
			return currentReasoning
		case "message":
			return currentMessage
		case "function_call":
			return currentFuncCall
		default:
			return nil
		}
	}

	ensureThinkingBlock := func(active *oaiRespActiveItem) int {
		if active.blockIndex >= 0 {
			return active.blockIndex
		}
		ensureStarted()
		idx := len(respBlocks)
		respBlocks = append(respBlocks, ContentBlock{Type: BlockTypeThinking})
		active.blockIndex = idx
		active.started = true
		emit(StreamEvent{
			Type:       StreamEventThinkingStart,
			BlockIndex: idx,
		})
		return idx
	}

	ensureTextBlock := func(active *oaiRespActiveItem) int {
		if active.blockIndex >= 0 {
			return active.blockIndex
		}
		ensureStarted()
		idx := len(respBlocks)
		respBlocks = append(respBlocks, ContentBlock{Type: BlockTypeText})
		active.blockIndex = idx
		active.started = true
		emit(StreamEvent{
			Type:       StreamEventTextStart,
			BlockIndex: idx,
		})
		return idx
	}

	writeThinkBuf := func(idx int, s string) {
		b := thinkBufs[idx]
		if b == nil {
			b = &strings.Builder{}
			if respBlocks[idx].Thinking != "" {
				b.WriteString(respBlocks[idx].Thinking)
			}
			thinkBufs[idx] = b
		}
		b.WriteString(s)
	}
	flushThinkBuf := func(idx int) string {
		if b, ok := thinkBufs[idx]; ok {
			// Retain builder in map so repeated done/delta events stay O(1) without
			// re-copying the full accumulated string into a fresh Builder (R-12).
			respBlocks[idx].Thinking = b.String()
		}
		return respBlocks[idx].Thinking
	}
	writeTextBuf := func(idx int, s string) {
		b := textBufs[idx]
		if b == nil {
			b = &strings.Builder{}
			if respBlocks[idx].Text != "" {
				b.WriteString(respBlocks[idx].Text)
			}
			textBufs[idx] = b
		}
		b.WriteString(s)
	}
	flushTextBuf := func(idx int) string {
		if b, ok := textBufs[idx]; ok {
			// Retain builder in map to prevent quadratic reallocation on repeated output_item.done (R-12).
			respBlocks[idx].Text = b.String()
		}
		return respBlocks[idx].Text
	}
	writeArgBuf := func(idx int, s string) {
		b := argBufs[idx]
		if b == nil {
			b = &strings.Builder{}
			if respBlocks[idx].Arguments != "" {
				b.WriteString(respBlocks[idx].Arguments)
			}
			argBufs[idx] = b
		}
		b.WriteString(s)
	}
	flushArgBuf := func(idx int) string {
		if b, ok := argBufs[idx]; ok {
			// Retain builder in map to prevent quadratic reallocation on repeated output_item.done (R-12).
			respBlocks[idx].Arguments = b.String()
		}
		return respBlocks[idx].Arguments
	}
	flushAllBufs := func() {
		for idx := range thinkBufs {
			flushThinkBuf(idx)
		}
		for idx := range textBufs {
			flushTextBuf(idx)
		}
		for idx := range argBufs {
			flushArgBuf(idx)
		}
	}

	for {
		ev, err := decoder.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("openai_responses: stream canceled: %w", ctx.Err())
			}
			streamErr := fmt.Errorf("openai_responses: decode sse: %w", err)
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: netguard.RedactAndTruncate(streamErr.Error(), maxErrorMessageBytes),
			})
			return nil, streamErr
		}

		data := strings.TrimSpace(ev.Data)
		if data == "" || data == "[DONE]" {
			continue
		}

		var payload oaiRespSSEPayload
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			parseErr := fmt.Errorf("openai_responses: invalid sse json payload: %w", err)
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: netguard.RedactAndTruncate(parseErr.Error(), maxErrorMessageBytes),
			})
			return nil, parseErr
		}

		eventType := strings.TrimSpace(payload.Type)
		if eventType == "" {
			eventType = strings.TrimSpace(ev.Event)
		}

		switch eventType {
		case "response.created":
			if payload.Response != nil {
				if payload.Response.ID != "" {
					responseID = payload.Response.ID
				}
				if payload.Response.Model != "" {
					responseModel = payload.Response.Model
				}
			}
			ensureStarted()

		case "response.output_item.added":
			ensureStarted()
			var item oaiRespOutputItem
			if len(payload.Item) > 0 {
				if err := json.Unmarshal(payload.Item, &item); err != nil {
					continue
				}
			}
			active := &oaiRespActiveItem{
				outputIndex: payload.OutputIndex,
				itemType:    item.Type,
				itemID:      strings.TrimSpace(item.ID),
				callID:      strings.TrimSpace(item.CallID),
				name:        strings.TrimSpace(item.Name),
				blockIndex:  -1,
			}
			registerItem(active)

			if item.Type == "function_call" {
				fullID := oaiRespComposeToolCallID(active.callID, active.itemID)
				idx := len(respBlocks)
				respBlocks = append(respBlocks, ContentBlock{
					Type:       BlockTypeToolCall,
					ToolCallID: fullID,
					ToolName:   active.name,
					Arguments:  item.Arguments,
				})
				active.blockIndex = idx
				active.started = true
				emit(StreamEvent{
					Type:       StreamEventToolCallStart,
					BlockIndex: idx,
					ToolCallID: fullID,
					ToolName:   active.name,
				})
			}

		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if payload.Delta == "" {
				continue
			}
			active := lookupItem("reasoning", strings.TrimSpace(payload.ItemID), payload.OutputIndex)
			if active == nil {
				active = &oaiRespActiveItem{
					outputIndex: payload.OutputIndex,
					itemType:    "reasoning",
					itemID:      strings.TrimSpace(payload.ItemID),
					blockIndex:  -1,
				}
				registerItem(active)
			}
			idx := ensureThinkingBlock(active)
			writeThinkBuf(idx, payload.Delta)
			emit(StreamEvent{
				Type:       StreamEventThinkingDelta,
				BlockIndex: idx,
				ThinkDelta: payload.Delta,
			})

		case "response.reasoning_summary_part.done":
			active := lookupItem("reasoning", strings.TrimSpace(payload.ItemID), payload.OutputIndex)
			if active != nil && active.blockIndex >= 0 {
				b := thinkBufs[active.blockIndex]
				var hasContent, hasDoubleNL bool
				if b != nil {
					s := b.String()
					hasContent = s != ""
					hasDoubleNL = strings.HasSuffix(s, "\n\n")
				} else {
					cur := respBlocks[active.blockIndex].Thinking
					hasContent = cur != ""
					hasDoubleNL = strings.HasSuffix(cur, "\n\n")
				}
				if hasContent && !hasDoubleNL {
					writeThinkBuf(active.blockIndex, "\n\n")
					emit(StreamEvent{
						Type:       StreamEventThinkingDelta,
						BlockIndex: active.blockIndex,
						ThinkDelta: "\n\n",
					})
				}
			}

		case "response.output_text.delta", "response.refusal.delta":
			if payload.Delta == "" {
				continue
			}
			active := lookupItem("message", strings.TrimSpace(payload.ItemID), payload.OutputIndex)
			if active == nil {
				active = &oaiRespActiveItem{
					outputIndex: payload.OutputIndex,
					itemType:    "message",
					itemID:      strings.TrimSpace(payload.ItemID),
					blockIndex:  -1,
				}
				registerItem(active)
			}
			idx := ensureTextBlock(active)
			writeTextBuf(idx, payload.Delta)
			emit(StreamEvent{
				Type:       StreamEventTextDelta,
				BlockIndex: idx,
				TextDelta:  payload.Delta,
			})

		case "response.function_call_arguments.delta":
			if payload.Delta == "" {
				continue
			}
			active := lookupItem("function_call", strings.TrimSpace(payload.ItemID), payload.OutputIndex)
			if active == nil || active.blockIndex < 0 {
				continue
			}
			blk := &respBlocks[active.blockIndex]
			writeArgBuf(active.blockIndex, payload.Delta)
			emit(StreamEvent{
				Type:       StreamEventToolCallDelta,
				BlockIndex: active.blockIndex,
				ToolCallID: blk.ToolCallID,
				ToolName:   blk.ToolName,
				ArgsDelta:  payload.Delta,
			})

		case "response.function_call_arguments.done":
			active := lookupItem("function_call", strings.TrimSpace(payload.ItemID), payload.OutputIndex)
			if active == nil || active.blockIndex < 0 {
				continue
			}
			flushArgBuf(active.blockIndex)
			if payload.Arguments != "" {
				blk := &respBlocks[active.blockIndex]
				if blk.Arguments != payload.Arguments {
					if strings.HasPrefix(payload.Arguments, blk.Arguments) {
						rem := payload.Arguments[len(blk.Arguments):]
						blk.Arguments = payload.Arguments
						if rem != "" {
							emit(StreamEvent{
								Type:       StreamEventToolCallDelta,
								BlockIndex: active.blockIndex,
								ToolCallID: blk.ToolCallID,
								ToolName:   blk.ToolName,
								ArgsDelta:  rem,
							})
						}
					} else {
						wasEmpty := blk.Arguments == ""
						blk.Arguments = payload.Arguments
						if wasEmpty {
							emit(StreamEvent{
								Type:       StreamEventToolCallDelta,
								BlockIndex: active.blockIndex,
								ToolCallID: blk.ToolCallID,
								ToolName:   blk.ToolName,
								ArgsDelta:  payload.Arguments,
							})
						}
					}
				}
			}

		case "response.output_item.done":
			var item oaiRespOutputItem
			if len(payload.Item) > 0 {
				if err := json.Unmarshal(payload.Item, &item); err != nil {
					continue
				}
			}
			rawItem := oaiRespCompactJSON(payload.Item)

			switch item.Type {
			case "reasoning":
				active := lookupItem("reasoning", strings.TrimSpace(item.ID), payload.OutputIndex)
				if active == nil {
					active = &oaiRespActiveItem{
						outputIndex: payload.OutputIndex,
						itemType:    "reasoning",
						itemID:      strings.TrimSpace(item.ID),
						blockIndex:  -1,
					}
					registerItem(active)
				}
				summaryText := oaiRespJoinReasoningSummary(item.Summary)
				if active.blockIndex < 0 {
					if item.EncryptedContent != "" || summaryText != "" {
						idx := ensureThinkingBlock(active)
						if summaryText != "" {
							respBlocks[idx].Thinking = summaryText
							emit(StreamEvent{
								Type:       StreamEventThinkingDelta,
								BlockIndex: idx,
								ThinkDelta: summaryText,
							})
						}
						if rawItem != "" {
							respBlocks[idx].ThinkingSignature = rawItem
						}
					}
				} else {
					flushThinkBuf(active.blockIndex)
					if respBlocks[active.blockIndex].Thinking == "" && summaryText != "" {
						respBlocks[active.blockIndex].Thinking = summaryText
					}
					if rawItem != "" {
						respBlocks[active.blockIndex].ThinkingSignature = rawItem
					}
				}
				active.completed = true
				if active.started {
					emit(StreamEvent{
						Type:       StreamEventThinkingEnd,
						BlockIndex: active.blockIndex,
					})
				}

			case "message":
				active := lookupItem("message", strings.TrimSpace(item.ID), payload.OutputIndex)
				if active == nil {
					active = &oaiRespActiveItem{
						outputIndex: payload.OutputIndex,
						itemType:    "message",
						itemID:      strings.TrimSpace(item.ID),
						blockIndex:  -1,
					}
					registerItem(active)
				}
				if active.blockIndex < 0 {
					fullText := oaiRespJoinMessageParts(item.Content)
					if fullText != "" {
						idx := ensureTextBlock(active)
						respBlocks[idx].Text = fullText
						emit(StreamEvent{
							Type:       StreamEventTextDelta,
							BlockIndex: idx,
							TextDelta:  fullText,
						})
					}
				}
				if active.blockIndex >= 0 {
					flushTextBuf(active.blockIndex)
				}
				if active.blockIndex >= 0 && strings.TrimSpace(item.ID) != "" {
					if sigBytes, err := json.Marshal(oaiRespTextSignature{
						Version: 1,
						ID:      strings.TrimSpace(item.ID),
						Phase:   strings.TrimSpace(item.Phase),
					}); err == nil {
						respBlocks[active.blockIndex].TextSignature = string(sigBytes)
					}
				}
				active.completed = true
				if active.started {
					emit(StreamEvent{
						Type:       StreamEventTextEnd,
						BlockIndex: active.blockIndex,
					})
				}

			case "function_call":
				active := lookupItem("function_call", strings.TrimSpace(item.ID), payload.OutputIndex)
				if active == nil {
					active = &oaiRespActiveItem{
						outputIndex: payload.OutputIndex,
						itemType:    "function_call",
						itemID:      strings.TrimSpace(item.ID),
						callID:      strings.TrimSpace(item.CallID),
						name:        strings.TrimSpace(item.Name),
						blockIndex:  -1,
					}
					registerItem(active)
				}
				if active.itemID == "" && strings.TrimSpace(item.ID) != "" {
					active.itemID = strings.TrimSpace(item.ID)
					itemsByID[active.itemID] = active
				}
				if active.callID == "" && strings.TrimSpace(item.CallID) != "" {
					active.callID = strings.TrimSpace(item.CallID)
				}
				if active.name == "" && strings.TrimSpace(item.Name) != "" {
					active.name = strings.TrimSpace(item.Name)
				}
				fullID := oaiRespComposeToolCallID(active.callID, active.itemID)
				if active.blockIndex < 0 {
					ensureStarted()
					idx := len(respBlocks)
					respBlocks = append(respBlocks, ContentBlock{
						Type:       BlockTypeToolCall,
						ToolCallID: fullID,
						ToolName:   active.name,
						Arguments:  item.Arguments,
					})
					active.blockIndex = idx
					active.started = true
					emit(StreamEvent{
						Type:       StreamEventToolCallStart,
						BlockIndex: idx,
						ToolCallID: fullID,
						ToolName:   active.name,
					})
				}
				flushArgBuf(active.blockIndex)
				blk := &respBlocks[active.blockIndex]
				if fullID != "" {
					blk.ToolCallID = fullID
				}
				if active.name != "" {
					blk.ToolName = active.name
				}
				if item.Arguments != "" {
					if b, ok := argBufs[active.blockIndex]; !ok || b.String() != item.Arguments {
						nb := &strings.Builder{}
						nb.WriteString(item.Arguments)
						argBufs[active.blockIndex] = nb
						blk.Arguments = nb.String()
					}
				}
				if strings.TrimSpace(blk.Arguments) == "" {
					blk.Arguments = "{}"
				}
				active.completed = true
				blkCopy := *blk
				emit(StreamEvent{
					Type:       StreamEventToolCallEnd,
					BlockIndex: active.blockIndex,
					ToolCallID: blk.ToolCallID,
					ToolName:   blk.ToolName,
					ToolCall:   &blkCopy,
				})
			}

		case "response.completed", "response.incomplete":
			if eventType == "response.completed" {
				completed = true
			} else {
				incomplete = true
			}
			if payload.Response != nil {
				if payload.Response.ID != "" {
					responseID = payload.Response.ID
				}
				if payload.Response.Model != "" {
					responseModel = payload.Response.Model
				}
				if payload.Response.IncompleteDetails != nil {
					incompleteReason = strings.TrimSpace(payload.Response.IncompleteDetails.Reason)
				}

				// Backfill encrypted reasoning items (and completed function calls if needed) from response.output.
				reasoningPos := 0
				for _, rawOut := range payload.Response.Output {
					var outItem oaiRespOutputItem
					if err := json.Unmarshal(rawOut, &outItem); err != nil {
						continue
					}
					switch outItem.Type {
					case "reasoning":
						compact := oaiRespCompactJSON(rawOut)
						var target *oaiRespActiveItem
						if id := strings.TrimSpace(outItem.ID); id != "" {
							target = itemsByID[id]
						}
						if target == nil && reasoningPos < len(reasoningItems) {
							target = reasoningItems[reasoningPos]
						}
						reasoningPos++

						summaryText := oaiRespJoinReasoningSummary(outItem.Summary)
						if target != nil {
							if target.blockIndex < 0 && (outItem.EncryptedContent != "" || summaryText != "") {
								idx := ensureThinkingBlock(target)
								if summaryText != "" {
									respBlocks[idx].Thinking = summaryText
									emit(StreamEvent{
										Type:       StreamEventThinkingDelta,
										BlockIndex: idx,
										ThinkDelta: summaryText,
									})
								}
								respBlocks[idx].ThinkingSignature = compact
								emit(StreamEvent{
									Type:       StreamEventThinkingEnd,
									BlockIndex: idx,
								})
							} else if target.blockIndex >= 0 && compact != "" {
								if outItem.EncryptedContent != "" || respBlocks[target.blockIndex].ThinkingSignature == "" {
									respBlocks[target.blockIndex].ThinkingSignature = compact
								}
							}
						} else if outItem.EncryptedContent != "" || summaryText != "" {
							ensureStarted()
							idx := len(respBlocks)
							respBlocks = append(respBlocks, ContentBlock{
								Type:              BlockTypeThinking,
								Thinking:          summaryText,
								ThinkingSignature: compact,
							})
							emit(StreamEvent{Type: StreamEventThinkingStart, BlockIndex: idx})
							if summaryText != "" {
								emit(StreamEvent{Type: StreamEventThinkingDelta, BlockIndex: idx, ThinkDelta: summaryText})
							}
							emit(StreamEvent{Type: StreamEventThinkingEnd, BlockIndex: idx})
						}

					case "function_call":
						if outItem.Status != "completed" {
							continue
						}
						var target *oaiRespActiveItem
						if id := strings.TrimSpace(outItem.ID); id != "" {
							target = itemsByID[id]
						}
						if target == nil && strings.TrimSpace(outItem.CallID) != "" {
							for _, it := range allItems {
								if it.itemType == "function_call" && it.callID == strings.TrimSpace(outItem.CallID) {
									target = it
									break
								}
							}
						}
						if target != nil && !target.completed && target.blockIndex >= 0 {
							blk := &respBlocks[target.blockIndex]
							if outItem.Arguments != "" && strings.TrimSpace(blk.Arguments) == "" {
								blk.Arguments = outItem.Arguments
							}
							if strings.TrimSpace(blk.Arguments) == "" {
								blk.Arguments = "{}"
							}
							target.completed = true
							blkCopy := *blk
							emit(StreamEvent{
								Type:       StreamEventToolCallEnd,
								BlockIndex: target.blockIndex,
								ToolCallID: blk.ToolCallID,
								ToolName:   blk.ToolName,
								ToolCall:   &blkCopy,
							})
						}
					}
				}

				if payload.Response.Usage != nil {
					u := payload.Response.Usage
					cached := u.InputTokensDetails.CachedTokens
					if cached < 0 {
						cached = 0
					}
					inputTokens := u.InputTokens - cached
					if inputTokens < 0 {
						inputTokens = 0
					}
					outputTokens := u.OutputTokens
					if outputTokens < 0 {
						outputTokens = 0
					}
					reasoningTokens := u.OutputTokensDetails.ReasoningTokens
					if reasoningTokens < 0 {
						reasoningTokens = 0
					}
					totalTokens := u.TotalTokens
					if totalTokens <= 0 {
						totalTokens = inputTokens + outputTokens + cached
					}
					usage = &TokenUsage{
						InputTokens:     inputTokens,
						OutputTokens:    outputTokens,
						CacheReadTokens: cached,
						ReasoningTokens: reasoningTokens,
						TotalTokens:     totalTokens,
					}
					usageCopy := *usage
					emit(StreamEvent{
						Type:  StreamEventUsage,
						Usage: &usageCopy,
					})
				}
			}

		case "response.failed", "error":
			apiErr := oaiRespExtractStreamError(payload)
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: apiErr.Message,
			})
			return nil, apiErr
		}
	}

	// Terminal integrity checks.
	if !completed && !incomplete {
		truncErr := fmt.Errorf("openai_responses: stream ended unexpectedly before response.completed or response.incomplete: %w", ErrUpstream)
		emit(StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: netguard.RedactAndTruncate(truncErr.Error(), maxErrorMessageBytes),
		})
		return nil, truncErr
	}

	for _, it := range allItems {
		if it.itemType == "function_call" && !it.completed {
			incErr := fmt.Errorf("openai_responses: stream ended with incomplete function_call %q: %w", it.name, ErrUpstream)
			emit(StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: netguard.RedactAndTruncate(incErr.Error(), maxErrorMessageBytes),
			})
			return nil, incErr
		}
	}

	flushAllBufs()

	hasToolCalls := false
	for _, b := range respBlocks {
		if b.Type == BlockTypeToolCall {
			hasToolCalls = true
			break
		}
	}

	stopReason := StopReasonStop
	rawStopReason := "completed"
	if incomplete {
		rawStopReason = "incomplete"
		if incompleteReason != "" {
			rawStopReason = incompleteReason
		}
		if incompleteReason == "max_output_tokens" {
			stopReason = StopReasonLength
		} else if hasToolCalls {
			stopReason = StopReasonToolUse
		}
	} else if hasToolCalls {
		stopReason = StopReasonToolUse
	}

	finalModel := responseModel
	if finalModel == "" {
		finalModel = requestedModel
	}

	ensureStarted()
	emit(StreamEvent{
		Type:       StreamEventDone,
		StopReason: stopReason,
	})

	return &ChatResponse{
		ID:            responseID,
		Model:         finalModel,
		Blocks:        respBlocks,
		StopReason:    stopReason,
		RawStopReason: rawStopReason,
		Usage:         usage,
		Origin: MessageOrigin{
			ProviderType: cfg.ProviderType,
			WireAPI:      store.WireAPIOpenAIResponses,
			ModelID:      requestedModel,
			ResponseID:   responseID,
		},
	}, nil
}

func oaiRespParseHTTPError(statusCode int, body io.Reader) error {
	parsed := ParseAPIError(statusCode, body)
	var apiErr *APIError
	if errors.As(parsed, &apiErr) {
		oaiRespEnrichRateLimitMessage(apiErr)
	}
	return parsed
}

func oaiRespExtractStreamError(payload oaiRespSSEPayload) *APIError {
	var (
		errType  string
		errCode  string
		errMsg   string
		planType string
		resetsAt int64
		status   int
	)

	if payload.Response != nil && payload.Response.Error != nil {
		eb := payload.Response.Error
		errType = eb.Type
		errCode = oaiRespStringifyCode(eb.Code)
		errMsg = eb.Message
		planType = eb.PlanType
		resetsAt = eb.ResetsAt
		status = eb.Status
	} else if payload.Error != nil {
		eb := payload.Error
		errType = eb.Type
		errCode = oaiRespStringifyCode(eb.Code)
		errMsg = eb.Message
		planType = eb.PlanType
		resetsAt = eb.ResetsAt
		status = eb.Status
	} else {
		errCode = oaiRespStringifyCode(payload.Code)
		errMsg = payload.Message
		planType = payload.PlanType
		resetsAt = payload.ResetsAt
	}

	if status == 0 {
		if ClassifyAPIError(0, errType, errCode, errMsg) == ErrRateLimit {
			status = http.StatusTooManyRequests
		} else {
			status = http.StatusBadGateway
		}
	}

	apiErr := NewAPIError(status, errType, errCode, errMsg)
	apiErr.PlanType = netguard.RedactAndTruncate(strings.TrimSpace(planType), maxErrorMetaFieldSize)
	apiErr.ResetsAt = resetsAt
	oaiRespEnrichRateLimitMessage(apiErr)
	return apiErr
}

func oaiRespEnrichRateLimitMessage(apiErr *APIError) {
	if apiErr == nil {
		return
	}
	if apiErr.StatusCode != http.StatusTooManyRequests && !errors.Is(apiErr, ErrRateLimit) {
		return
	}
	if apiErr.PlanType == "" && apiErr.ResetsAt <= 0 {
		return
	}

	var details []string
	if apiErr.PlanType != "" {
		details = append(details, fmt.Sprintf("plan=%s", apiErr.PlanType))
	}
	if apiErr.ResetsAt > 0 {
		resetStr := time.Unix(apiErr.ResetsAt, 0).UTC().Format(time.RFC3339)
		details = append(details, fmt.Sprintf("resets_at=%s", resetStr))
	}

	base := strings.TrimSpace(apiErr.Message)
	if base == "" {
		base = "rate limit or usage quota exceeded"
	}
	enriched := fmt.Sprintf("%s (%s)", base, strings.Join(details, ", "))
	apiErr.Message = netguard.RedactAndTruncate(enriched, maxErrorMessageBytes)
}

func oaiRespErrorMessage(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Message
	}
	return netguard.RedactAndTruncate(err.Error(), maxErrorMessageBytes)
}

func oaiRespStringifyCode(code any) string {
	if code == nil {
		return ""
	}
	switch v := code.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return fmt.Sprintf("%g", v)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func oaiRespMapReasoningEffort(level ThinkingLevel) string {
	switch level {
	case ThinkingLevelMinimal:
		return "minimal"
	case ThinkingLevelLow:
		return "low"
	case ThinkingLevelMedium:
		return "medium"
	case ThinkingLevelHigh, ThinkingLevelMax:
		return "high"
	default:
		return string(level)
	}
}

func oaiRespJoinTextBlocks(blocks []ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == BlockTypeText && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func oaiRespJoinReasoningSummary(parts []oaiRespReasoningPart) string {
	var texts []string
	for _, p := range parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

func oaiRespJoinMessageParts(parts []oaiRespMessagePart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Text != "" {
			b.WriteString(p.Text)
		} else if p.Refusal != "" {
			b.WriteString(p.Refusal)
		}
	}
	return b.String()
}

func oaiRespIsJSONObject(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	if !json.Valid([]byte(trimmed)) {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal([]byte(trimmed), &obj) == nil && obj != nil
}

func oaiRespCompactJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return string(trimmed)
	}
	return buf.String()
}

func oaiRespComposeToolCallID(callID, itemID string) string {
	c := strings.TrimSpace(callID)
	i := strings.TrimSpace(itemID)
	if c != "" && i != "" {
		return c + "|" + i
	}
	if c != "" {
		return c
	}
	return i
}

func oaiRespExtractCallID(toolCallID string) string {
	trimmed := strings.TrimSpace(toolCallID)
	if idx := strings.IndexByte(trimmed, '|'); idx >= 0 {
		return strings.TrimSpace(trimmed[:idx])
	}
	return trimmed
}

func oaiRespNormalizeReplayToolIDs(toolCallID, toolName string, seq int) (string, string) {
	trimmed := strings.TrimSpace(toolCallID)
	callPart := trimmed
	itemPart := ""
	if idx := strings.IndexByte(trimmed, '|'); idx >= 0 {
		callPart = strings.TrimSpace(trimmed[:idx])
		itemPart = strings.TrimSpace(trimmed[idx+1:])
	}

	if callPart == "" {
		callPart = fmt.Sprintf("call_%s", oaiRespShortHash(fmt.Sprintf("%s:%d", toolName, seq), 16))
	}

	if !strings.HasPrefix(itemPart, "fc_") || len(itemPart) > oaiRespToolItemIDMax || !oaiRespIsValidIDChars(itemPart) {
		seed := callPart + "|" + itemPart
		if itemPart == "" {
			seed = fmt.Sprintf("%s|%s|%d", callPart, toolName, seq)
		}
		itemPart = "fc_" + oaiRespShortHash(seed, 16)
	}

	return callPart, itemPart
}

func oaiRespIsValidIDChars(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		valid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-'
		if !valid {
			return false
		}
	}
	return true
}

func oaiRespShortHash(input string, hexLen int) string {
	sum := sha256.Sum256([]byte(input))
	encoded := hex.EncodeToString(sum[:])
	if hexLen >= len(encoded) {
		return encoded
	}
	return encoded[:hexLen]
}
