package ai

import "github.com/OOKAMISAMA/APIS/internal/server/ai/wire"

// Phase 2A type aliases exposing the protocol-agnostic wire contract from package ai
// without causing circular imports or disturbing legacy Phase 1 types in types.go/client.go.
//
// Note: Names that currently collide with legacy OpenAI-only symbols in types.go/client.go
// (LLMClient, ChatRequest, ChatResponse, TokenUsage, ToolDefinition, ConnectionTestResult,
// APIError) are temporarily aliased with Unified/Wire prefixes until Phase 4 switches the
// Orchestrator and API layer over to the unified contract.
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

// Canonical content block types.
const (
	BlockTypeText       = wire.BlockTypeText
	BlockTypeThinking   = wire.BlockTypeThinking
	BlockTypeToolCall   = wire.BlockTypeToolCall
	BlockTypeToolResult = wire.BlockTypeToolResult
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
