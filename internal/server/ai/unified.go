package ai

import (
	"context"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Type aliases exposing the protocol-agnostic wire contract from package ai
// while retaining backwards compatibility with legacy OpenAI-only symbols in
// types.go/client.go for existing tests and callers.
type (
	BlockType             = wire.BlockType
	ContentBlock          = wire.ContentBlock
	MessageOrigin         = wire.MessageOrigin
	UnifiedMessage        = wire.UnifiedMessage
	MessageBlocksEnvelope = wire.MessageBlocksEnvelope
	ThinkingLevel         = wire.ThinkingLevel
	StopReason            = wire.StopReason
	StreamEventType       = wire.StreamEventType
	StreamEvent           = wire.StreamEvent
	TransformTarget       = wire.TransformTarget
	WireDriver            = wire.Driver
	DriverConfig          = wire.DriverConfig
	CompatFlags           = wire.CompatFlags
	ThinkingFormat        = wire.ThinkingFormat
	MaxTokensField        = wire.MaxTokensField

	UnifiedLLMClient            = wire.LLMClient
	UnifiedChatRequest          = wire.ChatRequest
	UnifiedChatResponse         = wire.ChatResponse
	UnifiedTokenUsage           = wire.TokenUsage
	UnifiedToolDefinition       = wire.ToolDefinition
	UnifiedConnectionTestResult = wire.ConnectionTestResult
	WireAPIError                = wire.APIError
)

// ProviderClientBuilder builds a protocol-agnostic wire.LLMClient from a persisted
// store.LLMProvider. *providers.ClientFactory implements this interface directly.
type ProviderClientBuilder interface {
	BuildFromProvider(provider *store.LLMProvider) (wire.LLMClient, error)
}

// Canonical content block types.
const (
	BlockTypeText       = wire.BlockTypeText
	BlockTypeThinking   = wire.BlockTypeThinking
	BlockTypeToolCall   = wire.BlockTypeToolCall
	BlockTypeToolResult = wire.BlockTypeToolResult
	BlockTypeImage      = wire.BlockTypeImage
)

// Canonical unified message roles.
const (
	UnifiedRoleSystem     = wire.RoleSystem
	UnifiedRoleUser       = wire.RoleUser
	UnifiedRoleAssistant  = wire.RoleAssistant
	UnifiedRoleToolResult = wire.RoleToolResult
)

// Canonical thinking levels.
const (
	ThinkingLevelOff     = wire.ThinkingLevelOff
	ThinkingLevelMinimal = wire.ThinkingLevelMinimal
	ThinkingLevelLow     = wire.ThinkingLevelLow
	ThinkingLevelMedium  = wire.ThinkingLevelMedium
	ThinkingLevelHigh    = wire.ThinkingLevelHigh
	ThinkingLevelMax     = wire.ThinkingLevelMax
)

// Canonical stop reasons.
const (
	StopReasonStop    = wire.StopReasonStop
	StopReasonToolUse = wire.StopReasonToolUse
	StopReasonLength  = wire.StopReasonLength
	StopReasonError   = wire.StopReasonError
	StopReasonAborted = wire.StopReasonAborted
)

// Canonical stream event types.
const (
	StreamEventStart         = wire.StreamEventStart
	StreamEventTextStart     = wire.StreamEventTextStart
	StreamEventTextDelta     = wire.StreamEventTextDelta
	StreamEventTextEnd       = wire.StreamEventTextEnd
	StreamEventThinkingStart = wire.StreamEventThinkingStart
	StreamEventThinkingDelta = wire.StreamEventThinkingDelta
	StreamEventThinkingEnd   = wire.StreamEventThinkingEnd
	StreamEventToolCallStart = wire.StreamEventToolCallStart
	StreamEventToolCallDelta = wire.StreamEventToolCallDelta
	StreamEventToolCallEnd   = wire.StreamEventToolCallEnd
	StreamEventUsage         = wire.StreamEventUsage
	StreamEventDone          = wire.StreamEventDone
	StreamEventError         = wire.StreamEventError
)

// ExecuteCommandToolUnified returns the protocol-agnostic execute_command tool
// definition consumed by all 5 Wire protocol drivers.
func ExecuteCommandToolUnified() wire.ToolDefinition {
	legacy := ExecuteCommandTool()
	return wire.ToolDefinition{
		Name:        legacy.Function.Name,
		Description: legacy.Function.Description,
		Parameters:  legacy.Function.Parameters,
	}
}

// mapStreamEventToDelta translates a unified wire.StreamEvent into the existing
// StreamDelta structure so the frontend SSE contract remains 100% compatible.
func mapStreamEventToDelta(ev wire.StreamEvent) (StreamDelta, bool) {
	switch ev.Type {
	case wire.StreamEventTextDelta:
		if ev.TextDelta == "" {
			return StreamDelta{}, false
		}
		return StreamDelta{Content: ev.TextDelta}, true

	case wire.StreamEventThinkingDelta:
		if ev.ThinkDelta == "" {
			return StreamDelta{}, false
		}
		return StreamDelta{ReasoningContent: ev.ThinkDelta}, true

	case wire.StreamEventToolCallStart:
		return StreamDelta{
			ToolCallDeltas: []ToolCallDelta{
				{
					Index: ev.BlockIndex,
					ID:    ev.ToolCallID,
					Type:  "function",
					Name:  ev.ToolName,
				},
			},
		}, true

	case wire.StreamEventToolCallDelta:
		if ev.ArgsDelta == "" && ev.ToolName == "" && ev.ToolCallID == "" {
			return StreamDelta{}, false
		}
		return StreamDelta{
			ToolCallDeltas: []ToolCallDelta{
				{
					Index:     ev.BlockIndex,
					ID:        ev.ToolCallID,
					Name:      ev.ToolName,
					Arguments: ev.ArgsDelta,
				},
			},
		}, true

	case wire.StreamEventDone:
		if ev.StopReason == "" {
			return StreamDelta{}, false
		}
		return StreamDelta{FinishReason: string(ev.StopReason)}, true

	default:
		return StreamDelta{}, false
	}
}

// legacyLLMClientAdapter adapts a legacy OpenAI-only LLMClient (used in existing
// unit tests and callers) to the unified wire.LLMClient interface.
type legacyLLMClientAdapter struct {
	client LLMClient
}

var _ wire.LLMClient = (*legacyLLMClientAdapter)(nil)

func adaptLegacyLLMClient(c LLMClient) wire.LLMClient {
	if c == nil {
		return nil
	}
	return &legacyLLMClientAdapter{client: c}
}

func (a *legacyLLMClientAdapter) StreamChat(
	ctx context.Context,
	req wire.ChatRequest,
	onEvent func(wire.StreamEvent),
) (*wire.ChatResponse, error) {
	legacyMsgs := make([]ChatMessage, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		legacyMsgs = append(legacyMsgs, ChatMessage{
			Role:    "system",
			Content: req.SystemPrompt,
		})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case wire.RoleSystem, wire.RoleUser:
			var textBuf strings.Builder
			for _, b := range m.Blocks {
				if b.Type == wire.BlockTypeText {
					textBuf.WriteString(b.Text)
				}
			}
			legacyMsgs = append(legacyMsgs, ChatMessage{
				Role:    m.Role,
				Content: textBuf.String(),
			})
		case wire.RoleAssistant:
			var textBuf strings.Builder
			var tcs []ToolCall
			for _, b := range m.Blocks {
				switch b.Type {
				case wire.BlockTypeText:
					textBuf.WriteString(b.Text)
				case wire.BlockTypeToolCall:
					tcs = append(tcs, ToolCall{
						ID:   b.ToolCallID,
						Type: "function",
						Function: FunctionCall{
							Name:      b.ToolName,
							Arguments: b.Arguments,
						},
					})
				}
			}
			legacyMsgs = append(legacyMsgs, ChatMessage{
				Role:      "assistant",
				Content:   textBuf.String(),
				ToolCalls: tcs,
			})
		case wire.RoleToolResult:
			for _, b := range m.Blocks {
				if b.Type != wire.BlockTypeToolResult {
					continue
				}
				legacyMsgs = append(legacyMsgs, ChatMessage{
					Role:       "tool",
					ToolCallID: b.ToolCallID,
					Name:       b.ToolName,
					Content:    b.ToolResultText,
				})
			}
		}
	}

	var legacyTools []ToolDefinition
	if len(req.Tools) > 0 {
		legacyTools = make([]ToolDefinition, 0, len(req.Tools))
		for _, t := range req.Tools {
			legacyTools = append(legacyTools, ToolDefinition{
				Type: "function",
				Function: FunctionDefinition{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		}
	}

	var toolChoice any
	if req.ToolChoice != "" {
		toolChoice = req.ToolChoice
	}

	legacyReq := ChatRequest{
		Model:       req.Model,
		Messages:    legacyMsgs,
		Tools:       legacyTools,
		ToolChoice:  toolChoice,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}

	resp, err := a.client.StreamChat(ctx, legacyReq, func(delta StreamDelta) {
		if onEvent == nil {
			return
		}
		if delta.ReasoningContent != "" {
			onEvent(wire.StreamEvent{
				Type:       wire.StreamEventThinkingDelta,
				ThinkDelta: delta.ReasoningContent,
			})
		}
		if delta.Content != "" {
			onEvent(wire.StreamEvent{
				Type:      wire.StreamEventTextDelta,
				TextDelta: delta.Content,
			})
		}
		for _, tcd := range delta.ToolCallDeltas {
			if tcd.ID != "" || (tcd.Name != "" && tcd.Arguments == "") {
				onEvent(wire.StreamEvent{
					Type:       wire.StreamEventToolCallStart,
					BlockIndex: tcd.Index,
					ToolCallID: tcd.ID,
					ToolName:   tcd.Name,
				})
			}
			if tcd.Arguments != "" {
				onEvent(wire.StreamEvent{
					Type:       wire.StreamEventToolCallDelta,
					BlockIndex: tcd.Index,
					ToolCallID: tcd.ID,
					ToolName:   tcd.Name,
					ArgsDelta:  tcd.Arguments,
				})
			}
		}
		if delta.FinishReason != "" {
			onEvent(wire.StreamEvent{
				Type:       wire.StreamEventDone,
				StopReason: mapLegacyFinishReason(delta.FinishReason),
			})
		}
	})
	if err != nil {
		return nil, err
	}

	blocks := make([]wire.ContentBlock, 0, 1+len(resp.ToolCalls))
	if resp.ReasoningContent != "" {
		blocks = append(blocks, wire.ContentBlock{
			Type:     wire.BlockTypeThinking,
			Thinking: resp.ReasoningContent,
		})
	}
	if resp.Content != "" {
		blocks = append(blocks, wire.ContentBlock{
			Type: wire.BlockTypeText,
			Text: resp.Content,
		})
	}
	for _, tc := range resp.ToolCalls {
		blocks = append(blocks, wire.ContentBlock{
			Type:       wire.BlockTypeToolCall,
			ToolCallID: tc.ID,
			ToolName:   tc.Function.Name,
			Arguments:  tc.Function.Arguments,
		})
	}

	var usage *wire.TokenUsage
	if resp.Usage != nil {
		usage = &wire.TokenUsage{
			InputTokens:  resp.Usage.PromptTokens,
			OutputTokens: resp.Usage.CompletionTokens,
			TotalTokens:  resp.Usage.TotalTokens,
		}
	}

	stopReason := mapLegacyFinishReason(resp.FinishReason)
	if stopReason == "" && len(resp.ToolCalls) > 0 {
		stopReason = wire.StopReasonToolUse
	}
	if stopReason == "" {
		stopReason = wire.StopReasonStop
	}

	return &wire.ChatResponse{
		ID:            resp.ID,
		Model:         resp.Model,
		Blocks:        blocks,
		StopReason:    stopReason,
		RawStopReason: resp.FinishReason,
		Usage:         usage,
	}, nil
}

func (a *legacyLLMClientAdapter) TestConnection(ctx context.Context) (*wire.ConnectionTestResult, error) {
	res, err := a.client.TestConnection(ctx)
	if err != nil {
		return nil, err
	}
	return &wire.ConnectionTestResult{
		OK:                   res.OK,
		LatencyMS:            res.LatencyMS,
		Model:                res.Model,
		ToolCallingSupported: res.ToolCallingSupported,
		Message:              res.Message,
	}, nil
}

func mapLegacyFinishReason(reason string) wire.StopReason {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "":
		return ""
	case "tool_calls", "tool_use", "function_call":
		return wire.StopReasonToolUse
	case "length", "max_tokens":
		return wire.StopReasonLength
	case "error":
		return wire.StopReasonError
	case "aborted", "cancelled", "canceled":
		return wire.StopReasonAborted
	default:
		return wire.StopReasonStop
	}
}
