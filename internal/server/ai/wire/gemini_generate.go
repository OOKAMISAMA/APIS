package wire

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	geminiDefaultTestTimeout = 30 * time.Second
)

// GeminiGenerateDriver implements Driver for the Google Gemini native
// generateContent / streamGenerateContent SSE wire protocol.
type GeminiGenerateDriver struct{}

var _ Driver = (*GeminiGenerateDriver)(nil)

// NewGeminiGenerateDriver returns a stateless GeminiGenerateDriver instance.
func NewGeminiGenerateDriver() *GeminiGenerateDriver {
	return &GeminiGenerateDriver{}
}

// WireAPI returns store.WireAPIGeminiGenerate.
func (d *GeminiGenerateDriver) WireAPI() store.WireAPI {
	return store.WireAPIGeminiGenerate
}

type geminiReqPayload struct {
	SystemInstruction *geminiReqContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiReqContent         `json:"contents"`
	Tools             []geminiReqTool            `json:"tools,omitempty"`
	ToolConfig        *geminiReqToolConfig       `json:"toolConfig,omitempty"`
	GenerationConfig  *geminiReqGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiReqContent struct {
	Role  string          `json:"role,omitempty"`
	Parts []geminiReqPart `json:"parts"`
}

type geminiReqPart struct {
	Text             *string                    `json:"text,omitempty"`
	InlineData       *geminiReqInlineData       `json:"inlineData,omitempty"`
	Thought          bool                       `json:"thought,omitempty"`
	ThoughtSignature string                     `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiReqFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiReqFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiReqInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiReqFunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type geminiReqFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiReqTool struct {
	FunctionDeclarations []geminiReqFunctionDeclaration `json:"functionDeclarations"`
}

type geminiReqFunctionDeclaration struct {
	Name                 string `json:"name"`
	Description          string `json:"description,omitempty"`
	ParametersJSONSchema any    `json:"parametersJsonSchema,omitempty"`
}

type geminiReqToolConfig struct {
	FunctionCallingConfig *geminiReqFunctionCallingConfig `json:"functionCallingConfig,omitempty"`
}

type geminiReqFunctionCallingConfig struct {
	Mode string `json:"mode"`
}

type geminiReqGenerationConfig struct {
	Temperature     *float64               `json:"temperature,omitempty"`
	MaxOutputTokens int                    `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *geminiReqThinkingCfg  `json:"thinkingConfig,omitempty"`
}

type geminiReqThinkingCfg struct {
	IncludeThoughts *bool  `json:"includeThoughts,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	ThinkingBudget  *int   `json:"thinkingBudget,omitempty"`
}

type geminiRespChunk struct {
	ResponseID     string                    `json:"responseId,omitempty"`
	ModelVersion   string                    `json:"modelVersion,omitempty"`
	Candidates     []geminiRespCandidate     `json:"candidates,omitempty"`
	UsageMetadata  *geminiRespUsageMetadata  `json:"usageMetadata,omitempty"`
	PromptFeedback *geminiRespPromptFeedback `json:"promptFeedback,omitempty"`
	Error          *geminiRespWireError      `json:"error,omitempty"`
}

type geminiRespWireError struct {
	Code    any    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Status  string `json:"status,omitempty"`
}

type geminiRespPromptFeedback struct {
	BlockReason        string `json:"blockReason,omitempty"`
	BlockReasonMessage string `json:"blockReasonMessage,omitempty"`
}

type geminiRespCandidate struct {
	Index         int              `json:"index,omitempty"`
	Content       *geminiRespBody  `json:"content,omitempty"`
	FinishReason  string           `json:"finishReason,omitempty"`
	FinishMessage string           `json:"finishMessage,omitempty"`
}

type geminiRespBody struct {
	Role  string           `json:"role,omitempty"`
	Parts []geminiRespPart `json:"parts,omitempty"`
}

type geminiRespPart struct {
	Text             *string                 `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiRespFunctionCall `json:"functionCall,omitempty"`
}

type geminiRespFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiRespUsageMetadata struct {
	PromptTokenCount        int                     `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount    int                     `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount         int                     `json:"totalTokenCount,omitempty"`
	CachedContentTokenCount int                     `json:"cachedContentTokenCount,omitempty"`
	ThoughtsTokenCount      int                     `json:"thoughtsTokenCount,omitempty"`
	CacheTokensDetails      []geminiRespTokenDetail `json:"cacheTokensDetails,omitempty"`
}

type geminiRespTokenDetail struct {
	Modality   string `json:"modality,omitempty"`
	TokenCount int    `json:"tokenCount,omitempty"`
}

// StreamChat executes a streaming Gemini generateContent call over SSE.
func (d *GeminiGenerateDriver) StreamChat(
	ctx context.Context,
	cfg DriverConfig,
	req ChatRequest,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	if ctx == nil {
		return nil, fmt.Errorf("gemini generate: nil context: %w", ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("gemini generate: %w", err)
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.ModelID)
	}

	endpoint, err := NormalizeEndpointURL(store.WireAPIGeminiGenerate, cfg.BaseURL, model, false)
	if err != nil {
		return nil, fmt.Errorf("gemini generate: %w", err)
	}
	endpoint = geminiStripKeyQueryParam(endpoint)

	payload := geminiBuildRequest(model, cfg, req)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("gemini generate: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("gemini generate: build request: %w", err)
	}

	for k, v := range cfg.ExtraHeaders {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		httpReq.Header.Set(key, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if apiKey := strings.TrimSpace(cfg.APIKey); apiKey != "" {
		httpReq.Header.Set("x-goog-api-key", apiKey)
	}
	affinityKey := req.EffectiveAffinityKey()
	if cfg.Compat.InjectOpenCodeSessionHeader && affinityKey != "" {
		httpReq.Header.Set("x-opencode-session", affinityKey)
	}
	if customHeader := strings.TrimSpace(cfg.Compat.SessionAffinityHeader); customHeader != "" && affinityKey != "" {
		httpReq.Header.Set(customHeader, affinityKey)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		return nil, fmt.Errorf("gemini generate: http client is required: %w", ErrInvalidRequest)
	}

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("gemini generate request canceled: %w", ctxErr)
		}
		return nil, fmt.Errorf("gemini generate send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := ParseAPIError(resp.StatusCode, resp.Body)
		return nil, fmt.Errorf("gemini generate upstream error: %w", apiErr)
	}

	return geminiParseSSEStream(ctx, resp.Body, cfg.ProviderType, model, onEvent)
}

// TestConnection runs a minimal streaming probe with a ping tool against the
// configured Gemini endpoint and reports latency and tool-calling support.
func (d *GeminiGenerateDriver) TestConnection(
	ctx context.Context,
	cfg DriverConfig,
) (*ConnectionTestResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("gemini generate test connection: nil context: %w", ErrInvalidRequest)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, geminiDefaultTestTimeout)
		defer cancel()
	}

	model := strings.TrimSpace(cfg.ModelID)
	zeroTemp := 0.0
	pingTool := ToolDefinition{
		Name:        "ping",
		Description: "Connectivity verification tool.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}

	probeReq := ChatRequest{
		Model: model,
		Messages: []UnifiedMessage{
			{
				Role: RoleUser,
				Blocks: []ContentBlock{
					{
						Type: BlockTypeText,
						Text: "Call the `ping` tool once to verify tool calling support. Do not explain.",
					},
				},
			},
		},
		Tools:       []ToolDefinition{pingTool},
		ToolChoice:  "auto",
		Temperature: &zeroTemp,
	}
	if cfg.ThinkingLevel == "" && cfg.ThinkingBudget <= 0 {
		probeReq.MaxTokens = 64
	}

	start := time.Now()
	resp, err := d.StreamChat(ctx, cfg, probeReq, nil)
	if err == nil {
		latency := time.Since(start).Milliseconds()
		toolSupported := false
		for _, b := range resp.Blocks {
			if b.Type == BlockTypeToolCall {
				toolSupported = true
				break
			}
		}
		resModel := resp.Model
		if resModel == "" {
			resModel = model
		}
		msg := "连通成功，支持 Tool Calling"
		if !toolSupported {
			msg = "连通成功，但模型未触发 Tool Calling（可能不支持 Function Calling）"
		}
		return &ConnectionTestResult{
			OK:                   true,
			LatencyMS:            latency,
			Model:                resModel,
			ToolCallingSupported: toolSupported,
			Message:              msg,
		}, nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
		plainStart := time.Now()
		plainReq := ChatRequest{
			Model: model,
			Messages: []UnifiedMessage{
				{
					Role: RoleUser,
					Blocks: []ContentBlock{
						{Type: BlockTypeText, Text: "Reply with OK."},
					},
				},
			},
			Temperature: &zeroTemp,
		}
		if cfg.ThinkingLevel == "" && cfg.ThinkingBudget <= 0 {
			plainReq.MaxTokens = 32
		}
		plainResp, plainErr := d.StreamChat(ctx, cfg, plainReq, nil)
		if plainErr == nil {
			latency := time.Since(plainStart).Milliseconds()
			resModel := plainResp.Model
			if resModel == "" {
				resModel = model
			}
			return &ConnectionTestResult{
				OK:                   true,
				LatencyMS:            latency,
				Model:                resModel,
				ToolCallingSupported: false,
				Message:              fmt.Sprintf("基础对话连通成功，但当前模型/网关拒绝 tools 参数: %s", apiErr.Message),
			}, nil
		}
	}

	return nil, err
}

func geminiBuildRequest(model string, cfg DriverConfig, req ChatRequest) geminiReqPayload {
	isV3Plus := geminiIsV3Plus(model)

	payload := geminiReqPayload{
		Contents: make([]geminiReqContent, 0, len(req.Messages)),
	}

	if strings.TrimSpace(req.SystemPrompt) != "" {
		payload.SystemInstruction = &geminiReqContent{
			Parts: []geminiReqPart{
				{Text: geminiStringPtr(req.SystemPrompt)},
			},
		}
	}

	transformed := TransformMessages(req.Messages, TransformTarget{
		ProviderType:   cfg.ProviderType,
		WireAPI:        store.WireAPIGeminiGenerate,
		ModelID:        model,
		SupportsVision: cfg.transformSupportsVision(),
	})

	for _, msg := range transformed {
		role := "user"
		if msg.Role == RoleAssistant {
			role = "model"
		}

		parts := make([]geminiReqPart, 0, len(msg.Blocks))
		for _, b := range msg.Blocks {
			switch b.Type {
			case BlockTypeThinking:
				validSig := geminiSanitizeThoughtSignature(b.ThinkingSignature)
				if b.Thinking == "" && validSig == "" {
					continue
				}
				parts = append(parts, geminiReqPart{
					Thought:          true,
					Text:             geminiStringPtr(b.Thinking),
					ThoughtSignature: validSig,
				})

			case BlockTypeText:
				validSig := geminiSanitizeThoughtSignature(b.TextSignature)
				if b.Text == "" && validSig == "" {
					continue
				}
				parts = append(parts, geminiReqPart{
					Text:             geminiStringPtr(b.Text),
					ThoughtSignature: validSig,
				})

			case BlockTypeImage:
				b64 := encodeImageBase64(b)
				if b64 == "" {
					continue
				}
				mime := strings.TrimSpace(b.MIMEType)
				if mime == "" {
					mime = "image/png"
				}
				parts = append(parts, geminiReqPart{
					InlineData: &geminiReqInlineData{
						MIMEType: mime,
						Data:     b64,
					},
				})

			case BlockTypeToolCall:
				argsObj := geminiParseArgsObject(b.Arguments)
				validSig := geminiSanitizeThoughtSignature(b.ThoughtSignature)
				fnCall := &geminiReqFunctionCall{
					Name: b.ToolName,
					Args: argsObj,
				}
				if isV3Plus {
					fnCall.ID = strings.TrimSpace(b.ToolCallID)
				}
				parts = append(parts, geminiReqPart{
					FunctionCall:     fnCall,
					ThoughtSignature: validSig,
				})

			case BlockTypeToolResult:
				respObj := map[string]any{"output": b.ToolResultText}
				if b.IsError {
					respObj = map[string]any{"error": b.ToolResultText}
				}
				fnResp := &geminiReqFunctionResponse{
					Name:     b.ToolName,
					Response: respObj,
				}
				if isV3Plus {
					fnResp.ID = strings.TrimSpace(b.ToolCallID)
				}
				parts = append(parts, geminiReqPart{
					FunctionResponse: fnResp,
				})
			}
		}

		if len(parts) == 0 {
			continue
		}
		if n := len(payload.Contents); n > 0 && payload.Contents[n-1].Role == role {
			payload.Contents[n-1].Parts = append(payload.Contents[n-1].Parts, parts...)
		} else {
			payload.Contents = append(payload.Contents, geminiReqContent{
				Role:  role,
				Parts: parts,
			})
		}
	}

	if ephem := strings.TrimSpace(req.EphemeralTail); ephem != "" {
		ephemPart := geminiReqPart{Text: geminiStringPtr(ephem)}
		if n := len(payload.Contents); n > 0 && payload.Contents[n-1].Role == "user" {
			payload.Contents[n-1].Parts = append(payload.Contents[n-1].Parts, ephemPart)
		} else {
			payload.Contents = append(payload.Contents, geminiReqContent{
				Role:  "user",
				Parts: []geminiReqPart{ephemPart},
			})
		}
	}

	if len(req.Tools) > 0 {
		decls := make([]geminiReqFunctionDeclaration, 0, len(req.Tools))
		for _, tool := range req.Tools {
			decls = append(decls, geminiReqFunctionDeclaration{
				Name:                 tool.Name,
				Description:          tool.Description,
				ParametersJSONSchema: geminiRewriteSchemaConst(tool.Parameters),
			})
		}
		payload.Tools = []geminiReqTool{{FunctionDeclarations: decls}}

		if mode := geminiMapToolChoice(req.ToolChoice); mode != "" {
			payload.ToolConfig = &geminiReqToolConfig{
				FunctionCallingConfig: &geminiReqFunctionCallingConfig{
					Mode: mode,
				},
			}
		}
	}

	temp := req.Temperature
	if temp == nil {
		temp = cfg.Temperature
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = cfg.MaxTokens
	}
	thinkingCfg := geminiBuildThinkingConfig(isV3Plus, cfg, req)

	if temp != nil || maxTokens > 0 || thinkingCfg != nil {
		genCfg := &geminiReqGenerationConfig{
			MaxOutputTokens: maxTokens,
			ThinkingConfig:  thinkingCfg,
		}
		if temp != nil {
			t := *temp
			genCfg.Temperature = &t
		}
		payload.GenerationConfig = genCfg
	}

	return payload
}

func geminiBuildThinkingConfig(isV3Plus bool, cfg DriverConfig, req ChatRequest) *geminiReqThinkingCfg {
	if req.OmitThinkingConfig {
		return nil
	}
	effectiveLevel := req.ThinkingLevel
	if effectiveLevel == "" {
		effectiveLevel = cfg.ThinkingLevel
	}

	if isV3Plus {
		if effectiveLevel == ThinkingLevelOff {
			return nil
		}
		if effectiveLevel != "" {
			if mapped := geminiMapThinkingLevelV3(effectiveLevel); mapped != "" {
				return &geminiReqThinkingCfg{
					IncludeThoughts: geminiBoolPtr(true),
					ThinkingLevel:   mapped,
				}
			}
			return nil
		}
		effectiveBudget := req.ThinkingBudget
		if effectiveBudget <= 0 {
			effectiveBudget = cfg.ThinkingBudget
		}
		if effectiveBudget > 0 {
			return &geminiReqThinkingCfg{
				IncludeThoughts: geminiBoolPtr(true),
				ThinkingLevel:   geminiBudgetToThinkingLevelV3(effectiveBudget),
			}
		}
		return nil
	}

	// Gemini 2.5 and earlier budget-based thinking models.
	if effectiveLevel == ThinkingLevelOff {
		zero := 0
		return &geminiReqThinkingCfg{
			ThinkingBudget: &zero,
		}
	}

	budget := 0
	switch {
	case req.ThinkingBudget > 0:
		budget = req.ThinkingBudget
	case req.ThinkingLevel != "":
		budget = geminiDefaultThinkingBudgetV25(req.ThinkingLevel)
	case cfg.ThinkingBudget > 0:
		budget = cfg.ThinkingBudget
	case cfg.ThinkingLevel != "":
		budget = geminiDefaultThinkingBudgetV25(cfg.ThinkingLevel)
	}

	if budget <= 0 {
		return nil
	}
	return &geminiReqThinkingCfg{
		IncludeThoughts: geminiBoolPtr(true),
		ThinkingBudget:  &budget,
	}
}

func geminiMapThinkingLevelV3(level ThinkingLevel) string {
	switch level {
	case ThinkingLevelMinimal:
		return "MINIMAL"
	case ThinkingLevelLow:
		return "LOW"
	case ThinkingLevelMedium:
		return "MEDIUM"
	case ThinkingLevelHigh, ThinkingLevelMax:
		return "HIGH"
	default:
		return ""
	}
}

func geminiBudgetToThinkingLevelV3(budget int) string {
	switch {
	case budget <= 1024:
		return "MINIMAL"
	case budget <= 4096:
		return "LOW"
	case budget <= 12288:
		return "MEDIUM"
	default:
		return "HIGH"
	}
}

func geminiDefaultThinkingBudgetV25(level ThinkingLevel) int {
	switch level {
	case ThinkingLevelMinimal:
		return 1024
	case ThinkingLevelLow:
		return 2048
	case ThinkingLevelMedium:
		return 8192
	case ThinkingLevelHigh:
		return 16384
	case ThinkingLevelMax:
		return 24576
	default:
		return 0
	}
}

func geminiMajorVersion(model string) (int, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "models/")
	idx := strings.Index(m, "gemini-")
	if idx < 0 {
		return 0, false
	}
	rest := m[idx+len("gemini-"):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	major, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return major, true
}

func geminiIsV3Plus(model string) bool {
	major, ok := geminiMajorVersion(model)
	return ok && major >= 3
}

func geminiMapToolChoice(choice string) string {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "auto":
		return "AUTO"
	case "any", "required":
		return "ANY"
	case "none":
		return "NONE"
	default:
		return ""
	}
}

// geminiIsValidThoughtSignature enforces ^[A-Za-z0-9+/_-]+={0,2}$ with len > 0 and len%4 == 0.
func geminiIsValidThoughtSignature(sig string) bool {
	n := len(sig)
	if n == 0 || n%4 != 0 {
		return false
	}

	padCount := 0
	for padCount < 2 && padCount < n && sig[n-1-padCount] == '=' {
		padCount++
	}

	bodyLen := n - padCount
	if bodyLen == 0 {
		return false
	}

	for i := 0; i < bodyLen; i++ {
		c := sig[i]
		isValid := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '_' || c == '-'
		if !isValid {
			return false
		}
	}
	return true
}

func geminiSanitizeThoughtSignature(sig string) string {
	if geminiIsValidThoughtSignature(sig) {
		return sig
	}
	return ""
}

// geminiRewriteSchemaConst recursively copies a JSON Schema value without mutating
// the caller's input, rewriting any schema-level "const": V into single-value "enum": [V]
// and removing the "const" keyword.
func geminiRewriteSchemaConst(schema any) any {
	if schema == nil {
		return nil
	}
	normalized := geminiNormalizeSchemaInput(schema)
	return geminiRewriteSchemaNode(normalized)
}

func geminiNormalizeSchemaInput(v any) any {
	switch v.(type) {
	case nil, map[string]any, []any, []string, string, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, json.Number:
		return v
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return v
		}
		var out any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&out); err != nil {
			return v
		}
		return out
	}
}

func geminiRewriteSchemaNode(node any) any {
	node = geminiNormalizeSchemaInput(node)
	switch typed := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		hasConst := false
		var constVal any

		for k, v := range typed {
			if k == "const" {
				hasConst = true
				constVal = geminiCloneJSONValue(v)
				continue
			}
			switch k {
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				out[k] = geminiRewriteSchemaMapContainer(v)
			case "enum", "default", "examples":
				out[k] = geminiCloneJSONValue(v)
			default:
				out[k] = geminiRewriteSchemaNode(v)
			}
		}

		if hasConst {
			out["enum"] = []any{constVal}
		}
		return out

	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = geminiRewriteSchemaNode(item)
		}
		return out

	case []string:
		out := make([]string, len(typed))
		copy(out, typed)
		return out

	default:
		return typed
	}
}

func geminiRewriteSchemaMapContainer(v any) any {
	v = geminiNormalizeSchemaInput(v)
	m, ok := v.(map[string]any)
	if !ok {
		return geminiRewriteSchemaNode(v)
	}
	out := make(map[string]any, len(m))
	for propName, propSchema := range m {
		out[propName] = geminiRewriteSchemaNode(propSchema)
	}
	return out
}

func geminiCloneJSONValue(v any) any {
	v = geminiNormalizeSchemaInput(v)
	switch typed := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[k] = geminiCloneJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = geminiCloneJSONValue(item)
		}
		return out
	case []string:
		out := make([]string, len(typed))
		copy(out, typed)
		return out
	default:
		return typed
	}
}

func geminiParseArgsObject(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return map[string]any{}
	}
	return obj
}

func geminiNormalizeArgsJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "{}"
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err == nil {
			return compact.String()
		}
		if encoded, err := json.Marshal(obj); err == nil {
			return string(encoded)
		}
	}
	return "{}"
}

func geminiStripKeyQueryParam(endpoint string) string {
	if !strings.Contains(strings.ToLower(endpoint), "key=") {
		return endpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	q := parsed.Query()
	changed := false
	for k := range q {
		if strings.EqualFold(k, "key") {
			q.Del(k)
			changed = true
		}
	}
	if !changed {
		return endpoint
	}
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func geminiParseSSEStream(
	ctx context.Context,
	body io.Reader,
	providerType store.ProviderType,
	model string,
	onEvent func(StreamEvent),
) (*ChatResponse, error) {
	decoder := NewSSEDecoder(body)

	var (
		blocks          []ContentBlock
		openBlockIdx    = -1
		openBlockBuf    strings.Builder
		hasToolCall     bool
		toolCallSeq     int
		responseID      string
		respModel       = model
		rawFinishReason string
		hasFinishReason bool
		blockReason     string
		blockReasonMsg  string
		finalUsage      *TokenUsage
	)

	closeOpenBlock := func() {
		if openBlockIdx < 0 {
			return
		}
		switch blocks[openBlockIdx].Type {
		case BlockTypeText:
			blocks[openBlockIdx].Text = openBlockBuf.String()
			openBlockBuf.Reset()
			geminiEmitEvent(onEvent, StreamEvent{
				Type:       StreamEventTextEnd,
				BlockIndex: openBlockIdx,
			})
		case BlockTypeThinking:
			blocks[openBlockIdx].Thinking = openBlockBuf.String()
			openBlockBuf.Reset()
			geminiEmitEvent(onEvent, StreamEvent{
				Type:       StreamEventThinkingEnd,
				BlockIndex: openBlockIdx,
			})
		}
		openBlockIdx = -1
	}

	geminiEmitEvent(onEvent, StreamEvent{Type: StreamEventStart})

	for {
		ev, err := decoder.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("gemini generate stream canceled: %w", ctxErr)
			}
			msg := netguard.RedactAndTruncate(err.Error(), maxErrorMessageBytes)
			geminiEmitEvent(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: msg,
			})
			return nil, fmt.Errorf("gemini generate read sse: %w", err)
		}

		data := strings.TrimSpace(ev.Data)
		if data == "" || data == "[DONE]" {
			continue
		}

		var chunk geminiRespChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			msg := netguard.RedactAndTruncate(fmt.Sprintf("decode sse chunk: %v", err), maxErrorMessageBytes)
			geminiEmitEvent(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: msg,
			})
			return nil, fmt.Errorf("gemini generate decode sse chunk: %w", err)
		}

		if chunk.Error != nil {
			apiErr := geminiErrorFromWire(chunk.Error)
			geminiEmitEvent(onEvent, StreamEvent{
				Type:         StreamEventError,
				ErrorMessage: apiErr.Error(),
			})
			return nil, fmt.Errorf("gemini generate stream error: %w", apiErr)
		}

		if id := strings.TrimSpace(chunk.ResponseID); id != "" {
			responseID = id
		}
		if mv := strings.TrimSpace(chunk.ModelVersion); mv != "" {
			respModel = mv
		}

		if chunk.PromptFeedback != nil {
			if br := strings.TrimSpace(chunk.PromptFeedback.BlockReason); br != "" &&
				!strings.EqualFold(br, "BLOCK_REASON_UNSPECIFIED") {
				blockReason = br
				blockReasonMsg = strings.TrimSpace(chunk.PromptFeedback.BlockReasonMessage)
			}
		}

		if len(chunk.Candidates) > 0 {
			cand := chunk.Candidates[0]
			if cand.Content != nil {
				for _, part := range cand.Content.Parts {
					switch {
					case part.Thought:
						thinkText := ""
						if part.Text != nil {
							thinkText = *part.Text
						}
						if openBlockIdx < 0 || blocks[openBlockIdx].Type != BlockTypeThinking {
							closeOpenBlock()
							blocks = append(blocks, ContentBlock{Type: BlockTypeThinking})
							openBlockIdx = len(blocks) - 1
							geminiEmitEvent(onEvent, StreamEvent{
								Type:       StreamEventThinkingStart,
								BlockIndex: openBlockIdx,
							})
						}
						if thinkText != "" {
							openBlockBuf.WriteString(thinkText)
							geminiEmitEvent(onEvent, StreamEvent{
								Type:       StreamEventThinkingDelta,
								BlockIndex: openBlockIdx,
								ThinkDelta: thinkText,
							})
						}
						if part.ThoughtSignature != "" {
							blocks[openBlockIdx].ThinkingSignature = part.ThoughtSignature
						}

					case part.FunctionCall != nil:
						closeOpenBlock()
						toolCallSeq++
						callID := strings.TrimSpace(part.FunctionCall.ID)
						if callID == "" {
							callID = geminiSynthToolCallID(toolCallSeq)
						}
						toolName := strings.TrimSpace(part.FunctionCall.Name)
						argsJSON := geminiNormalizeArgsJSON(part.FunctionCall.Args)

						block := ContentBlock{
							Type:             BlockTypeToolCall,
							ToolCallID:       callID,
							ToolName:         toolName,
							Arguments:        argsJSON,
							ThoughtSignature: part.ThoughtSignature,
						}
						blocks = append(blocks, block)
						idx := len(blocks) - 1
						hasToolCall = true

						geminiEmitEvent(onEvent, StreamEvent{
							Type:       StreamEventToolCallStart,
							BlockIndex: idx,
							ToolCallID: callID,
							ToolName:   toolName,
						})
						geminiEmitEvent(onEvent, StreamEvent{
							Type:       StreamEventToolCallDelta,
							BlockIndex: idx,
							ToolCallID: callID,
							ToolName:   toolName,
							ArgsDelta:  argsJSON,
						})
						blockCopy := block
						geminiEmitEvent(onEvent, StreamEvent{
							Type:       StreamEventToolCallEnd,
							BlockIndex: idx,
							ToolCallID: callID,
							ToolName:   toolName,
							ToolCall:   &blockCopy,
						})

					default:
						text := ""
						if part.Text != nil {
							text = *part.Text
						}
						sig := part.ThoughtSignature

						if text != "" {
							if openBlockIdx < 0 || blocks[openBlockIdx].Type != BlockTypeText {
								closeOpenBlock()
								blocks = append(blocks, ContentBlock{Type: BlockTypeText})
								openBlockIdx = len(blocks) - 1
								geminiEmitEvent(onEvent, StreamEvent{
									Type:       StreamEventTextStart,
									BlockIndex: openBlockIdx,
								})
							}
							openBlockBuf.WriteString(text)
							if sig != "" {
								blocks[openBlockIdx].TextSignature = sig
							}
							geminiEmitEvent(onEvent, StreamEvent{
								Type:       StreamEventTextDelta,
								BlockIndex: openBlockIdx,
								TextDelta:  text,
							})
						} else if sig != "" {
							// Preserve standalone empty text parts carrying a thoughtSignature
							// verbatim for lossless multi-turn replay.
							closeOpenBlock()
							blocks = append(blocks, ContentBlock{
								Type:          BlockTypeText,
								Text:          "",
								TextSignature: sig,
							})
						}
					}
				}
			}

			if fr := strings.TrimSpace(cand.FinishReason); fr != "" &&
				!strings.EqualFold(fr, "FINISH_REASON_UNSPECIFIED") {
				rawFinishReason = fr
				hasFinishReason = true
			}
		}

		if chunk.UsageMetadata != nil {
			usage := geminiConvertUsage(chunk.UsageMetadata)
			finalUsage = &usage
			usageCopy := usage
			geminiEmitEvent(onEvent, StreamEvent{
				Type:  StreamEventUsage,
				Usage: &usageCopy,
			})
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("gemini generate stream canceled: %w", ctxErr)
	}

	closeOpenBlock()

	if blockReason != "" && (!hasFinishReason || len(blocks) == 0) {
		msg := fmt.Sprintf("prompt blocked by Gemini safety filter (blockReason=%s)", blockReason)
		if blockReasonMsg != "" {
			msg = fmt.Sprintf("%s: %s", msg, blockReasonMsg)
		}
		apiErr := NewAPIError(http.StatusBadRequest, "prompt_blocked", blockReason, msg)
		geminiEmitEvent(onEvent, StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: apiErr.Error(),
		})
		return nil, fmt.Errorf("gemini generate prompt blocked: %w", apiErr)
	}

	if !hasFinishReason {
		msg := "gemini generate stream ended before receiving finishReason"
		geminiEmitEvent(onEvent, StreamEvent{
			Type:         StreamEventError,
			ErrorMessage: msg,
		})
		return nil, fmt.Errorf("%s: %w", msg, ErrUpstream)
	}

	stopReason := geminiMapFinishReason(rawFinishReason, hasToolCall)
	geminiEmitEvent(onEvent, StreamEvent{
		Type:       StreamEventDone,
		StopReason: stopReason,
	})

	return &ChatResponse{
		ID:            responseID,
		Model:         respModel,
		Blocks:        blocks,
		StopReason:    stopReason,
		RawStopReason: rawFinishReason,
		Usage:         finalUsage,
		Origin: MessageOrigin{
			ProviderType: providerType,
			WireAPI:      store.WireAPIGeminiGenerate,
			ModelID:      model,
			ResponseID:   responseID,
		},
	}, nil
}

func geminiConvertUsage(u *geminiRespUsageMetadata) TokenUsage {
	cached := u.CachedContentTokenCount
	if cached == 0 && len(u.CacheTokensDetails) > 0 {
		for _, detail := range u.CacheTokensDetails {
			cached += detail.TokenCount
		}
	}
	if cached < 0 {
		cached = 0
	}

	input := u.PromptTokenCount - cached
	if input < 0 {
		input = 0
	}

	output := u.CandidatesTokenCount + u.ThoughtsTokenCount
	if output < 0 {
		output = 0
	}

	reasoning := u.ThoughtsTokenCount
	if reasoning < 0 {
		reasoning = 0
	}

	total := u.TotalTokenCount
	if total <= 0 {
		total = input + output + cached
	}

	return TokenUsage{
		InputTokens:     input,
		OutputTokens:    output,
		CacheReadTokens: cached,
		ReasoningTokens: reasoning,
		TotalTokens:     total,
	}
}

func geminiMapFinishReason(raw string, hasToolCall bool) StopReason {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "STOP":
		if hasToolCall {
			return StopReasonToolUse
		}
		return StopReasonStop
	case "MAX_TOKENS":
		return StopReasonLength
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST",
		"SPII", "MALFORMED_FUNCTION_CALL", "IMAGE_SAFETY", "LANGUAGE", "OTHER":
		return StopReasonError
	default:
		if hasToolCall {
			return StopReasonToolUse
		}
		return StopReasonError
	}
}

func geminiErrorFromWire(e *geminiRespWireError) *APIError {
	statusCode := http.StatusBadGateway
	codeStr := ""

	switch v := e.Code.(type) {
	case float64:
		n := int(v)
		if n >= 400 && n <= 599 {
			statusCode = n
		}
		codeStr = strconv.Itoa(n)
	case int:
		if v >= 400 && v <= 599 {
			statusCode = v
		}
		codeStr = strconv.Itoa(v)
	case string:
		codeStr = strings.TrimSpace(v)
		if n, err := strconv.Atoi(codeStr); err == nil && n >= 400 && n <= 599 {
			statusCode = n
		}
	default:
		if v != nil {
			codeStr = strings.TrimSpace(fmt.Sprint(v))
		}
	}

	errType := strings.TrimSpace(e.Status)
	if codeStr == "" {
		codeStr = errType
	}
	return NewAPIError(statusCode, errType, codeStr, e.Message)
}

func geminiSynthToolCallID(seq int) string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("gcall_%s_%d", hex.EncodeToString(buf[:]), seq)
	}
	return fmt.Sprintf("gcall_%d_%d", time.Now().UnixNano(), seq)
}

func geminiEmitEvent(onEvent func(StreamEvent), ev StreamEvent) {
	if onEvent != nil {
		onEvent(ev)
	}
}

func geminiStringPtr(s string) *string {
	return &s
}

func geminiBoolPtr(b bool) *bool {
	return &b
}
