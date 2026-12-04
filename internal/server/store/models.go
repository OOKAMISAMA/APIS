package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// ProviderType identifies the configured LLM provider preset/mode.
type ProviderType string

const (
	ProviderTypeOpenAI     ProviderType = "openai"
	ProviderTypeClaude     ProviderType = "claude"
	ProviderTypeGemini     ProviderType = "gemini"
	ProviderTypeDeepSeek   ProviderType = "deepseek"
	ProviderTypeOpenCodeGo ProviderType = "opencode_go"
	ProviderTypeOllamaPro  ProviderType = "ollama_pro"
	ProviderTypeCodex      ProviderType = "codex"
)

// IsValid reports whether p is one of the 7 supported provider types.
func (p ProviderType) IsValid() bool {
	switch p {
	case ProviderTypeOpenAI,
		ProviderTypeClaude,
		ProviderTypeGemini,
		ProviderTypeDeepSeek,
		ProviderTypeOpenCodeGo,
		ProviderTypeOllamaPro,
		ProviderTypeCodex:
		return true
	default:
		return false
	}
}

// DefaultWireAPI returns the default wire protocol for the provider type.
func (p ProviderType) DefaultWireAPI() WireAPI {
	switch p {
	case ProviderTypeClaude:
		return WireAPIAnthropicMessages
	case ProviderTypeGemini:
		return WireAPIGeminiGenerate
	case ProviderTypeOllamaPro:
		return WireAPIOllamaChat
	case ProviderTypeCodex:
		return WireAPIOpenAIResponses
	case ProviderTypeOpenAI, ProviderTypeDeepSeek, ProviderTypeOpenCodeGo:
		return WireAPIOpenAIChat
	default:
		return ""
	}
}

// SupportsWireAPI reports whether wire is allowed for this provider type.
func (p ProviderType) SupportsWireAPI(wire WireAPI) bool {
	switch p {
	case ProviderTypeOpenAI:
		return wire == WireAPIOpenAIChat || wire == WireAPIOpenAIResponses
	case ProviderTypeClaude:
		return wire == WireAPIAnthropicMessages
	case ProviderTypeGemini:
		return wire == WireAPIGeminiGenerate
	case ProviderTypeDeepSeek:
		return wire == WireAPIOpenAIChat
	case ProviderTypeOpenCodeGo:
		return wire == WireAPIOpenAIChat ||
			wire == WireAPIOpenAIResponses ||
			wire == WireAPIAnthropicMessages ||
			wire == WireAPIGeminiGenerate
	case ProviderTypeOllamaPro:
		return wire == WireAPIOllamaChat || wire == WireAPIOpenAIChat
	case ProviderTypeCodex:
		return wire == WireAPIOpenAIResponses
	default:
		return false
	}
}

// SupportsAuthType reports whether auth is allowed for this provider type.
func (p ProviderType) SupportsAuthType(auth AuthType) bool {
	switch p {
	case ProviderTypeOpenAI, ProviderTypeOllamaPro:
		return auth == AuthTypeAPIKey || auth == AuthTypeNone
	case ProviderTypeClaude, ProviderTypeGemini, ProviderTypeDeepSeek, ProviderTypeOpenCodeGo:
		return auth == AuthTypeAPIKey
	case ProviderTypeCodex:
		return auth == AuthTypeOAuthCodex
	default:
		return false
	}
}

// WireAPI identifies the underlying wire protocol driver used to communicate with an LLM provider.
type WireAPI string

const (
	WireAPIOpenAIChat        WireAPI = "openai_chat"
	WireAPIOpenAIResponses   WireAPI = "openai_responses"
	WireAPIAnthropicMessages WireAPI = "anthropic_messages"
	WireAPIGeminiGenerate    WireAPI = "gemini_generate"
	WireAPIOllamaChat        WireAPI = "ollama_chat"
)

// IsValid reports whether w is one of the 5 supported wire protocols.
func (w WireAPI) IsValid() bool {
	switch w {
	case WireAPIOpenAIChat,
		WireAPIOpenAIResponses,
		WireAPIAnthropicMessages,
		WireAPIGeminiGenerate,
		WireAPIOllamaChat:
		return true
	default:
		return false
	}
}

// AuthType identifies the credential mechanism used to authenticate with an LLM provider.
type AuthType string

const (
	AuthTypeAPIKey     AuthType = "api_key"
	AuthTypeOAuthCodex AuthType = "oauth_codex"
	AuthTypeNone       AuthType = "none"
)

// IsValid reports whether a is one of the supported authentication types.
func (a AuthType) IsValid() bool {
	switch a {
	case AuthTypeAPIKey, AuthTypeOAuthCodex, AuthTypeNone:
		return true
	default:
		return false
	}
}

// NodeStatus represents the persisted availability state of a managed node.
type NodeStatus string

const (
	NodeStatusOnline    NodeStatus = "online"
	NodeStatusOffline   NodeStatus = "offline"
	NodeStatusRelayLost NodeStatus = "relay_lost"
)

// MessageRole identifies the speaker/origin of a persisted chat message.
type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleTool      MessageRole = "tool"
	RoleSystem    MessageRole = "system"
)

// RiskLevel represents the deterministic Shell AST classification assigned by guard.
type RiskLevel string

const (
	RiskLevelL1 RiskLevel = "L1"
	RiskLevelL2 RiskLevel = "L2"
	RiskLevelL3 RiskLevel = "L3"
)

// TriggerType describes how a command execution was approved or rejected.
type TriggerType string

const (
	TriggerL1Auto   TriggerType = "l1_auto"
	TriggerApproved TriggerType = "approved"
	TriggerModified TriggerType = "modified"
	TriggerAutoMode TriggerType = "auto_mode"
	TriggerRejected TriggerType = "rejected"
)

// Well-known setting keys stored in the settings table.
const (
	SettingKeyAdminPasswordHash = "admin_password_hash"
	SettingKeyL1CustomWhitelist = "l1_custom_whitelist"
	SettingKeyGlobalContext     = "global_context"
)

// Node maps to the `nodes` table (assets, relay topology, and node context).
type Node struct {
	ID              string
	Name            string
	SecretHash      string
	Status          NodeStatus
	ConnectMode     protocol.ConnectMode
	ViaRelayNodeID  *string
	RelayListenAddr string
	InternalIP      string
	PublicIP        string
	OSInfo          string
	TagsJSON        string
	NodeContext     string
	MetricsJSON     string
	LastHeartbeatAt *time.Time
	CreatedAt       time.Time
}

// Session maps to the `sessions` table (troubleshooting sessions and temporary auto mode).
type Session struct {
	ID            string
	Title         string
	LLMProviderID *string
	AutoModeUntil *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// SessionNode maps to the `session_nodes` table (multi-node scope and color badges).
type SessionNode struct {
	SessionID  string
	NodeID     string
	ColorToken string
	AddedAt    time.Time
}

// Message maps to the `messages` table (conversation history and system markers).
type Message struct {
	ID            string
	SessionID     string
	Role          MessageRole
	Content       string
	ToolCallsJSON string
	BlocksJSON    string
	CreatedAt     time.Time
}

// CommandExecution maps to the `command_executions` table (execution state and audit log).
type CommandExecution struct {
	ID              string
	SessionID       string
	MessageID       *string
	NodeID          string
	OriginalCommand string
	FinalCommand    string
	RiskLevel       RiskLevel
	TriggerType     TriggerType
	RejectReason    string
	Status          string
	ExitCode        *int
	OutputText      string
	Truncated       bool
	DurationMS      int64
	CreatedAt       time.Time
}

// LLMProvider maps to the `llm_providers` table (multi-protocol encrypted provider configs).
type LLMProvider struct {
	ID                   string
	Name                 string
	ProviderType         ProviderType
	WireAPI              WireAPI
	AuthType             AuthType
	BaseURL              string
	APIKeyEncrypted      string
	OAuthTokensEncrypted string
	OAuthAccountID       string
	OAuthExpiresAt       *time.Time
	ModelID              string
	Temperature          float64
	MaxToolSteps         int
	ExtraConfigJSON      string
	IsDefault            bool
}

// ApplyDefaults fills omitted multi-protocol fields with backwards-compatible defaults
// without overwriting explicitly provided values.
func (p *LLMProvider) ApplyDefaults() {
	if p == nil {
		return
	}
	if strings.TrimSpace(string(p.ProviderType)) == "" {
		p.ProviderType = ProviderTypeOpenAI
	}
	if strings.TrimSpace(string(p.WireAPI)) == "" {
		if def := p.ProviderType.DefaultWireAPI(); def != "" {
			p.WireAPI = def
		}
	}
	if strings.TrimSpace(string(p.AuthType)) == "" {
		switch p.ProviderType {
		case ProviderTypeCodex:
			p.AuthType = AuthTypeOAuthCodex
		case ProviderTypeOpenAI, ProviderTypeOllamaPro:
			if strings.TrimSpace(p.APIKeyEncrypted) == "" {
				p.AuthType = AuthTypeNone
			} else {
				p.AuthType = AuthTypeAPIKey
			}
		default:
			p.AuthType = AuthTypeAPIKey
		}
	}
	if strings.TrimSpace(p.ExtraConfigJSON) == "" {
		p.ExtraConfigJSON = "{}"
	}
}

// Validate checks that ProviderType, WireAPI, AuthType, their combinations,
// and ExtraConfigJSON are valid according to APIS multi-protocol rules.
func (p *LLMProvider) Validate() error {
	if p == nil {
		return fmt.Errorf("validate llm provider: nil provider: %w", ErrInvalidInput)
	}
	if !p.ProviderType.IsValid() {
		return fmt.Errorf("validate llm provider: unsupported provider_type %q: %w", p.ProviderType, ErrInvalidInput)
	}
	if !p.WireAPI.IsValid() {
		return fmt.Errorf("validate llm provider: unsupported wire_api %q: %w", p.WireAPI, ErrInvalidInput)
	}
	if !p.AuthType.IsValid() {
		return fmt.Errorf("validate llm provider: unsupported auth_type %q: %w", p.AuthType, ErrInvalidInput)
	}
	if !p.ProviderType.SupportsWireAPI(p.WireAPI) {
		return fmt.Errorf("validate llm provider: provider_type %q does not support wire_api %q: %w", p.ProviderType, p.WireAPI, ErrInvalidInput)
	}
	if !p.ProviderType.SupportsAuthType(p.AuthType) {
		return fmt.Errorf("validate llm provider: provider_type %q does not support auth_type %q: %w", p.ProviderType, p.AuthType, ErrInvalidInput)
	}
	trimmedExtra := strings.TrimSpace(p.ExtraConfigJSON)
	if trimmedExtra == "" {
		return fmt.Errorf("validate llm provider: empty extra_config_json: %w", ErrInvalidInput)
	}
	if !strings.HasPrefix(trimmedExtra, "{") || !json.Valid([]byte(trimmedExtra)) {
		return fmt.Errorf("validate llm provider: extra_config_json must be a valid JSON object: %w", ErrInvalidInput)
	}
	return nil
}

// Setting maps to the `settings` table (key-value JSON configuration).
type Setting struct {
	Key       string
	ValueJSON string
	UpdatedAt time.Time
}

// NodeFilter specifies optional filtering criteria for NodeRepository.List.
type NodeFilter struct {
	Status         NodeStatus
	Search         string
	Tag            string
	ViaRelayNodeID string
}

// AuditFilter specifies optional filtering and pagination for CommandExecutionRepository.ListAudit.
type AuditFilter struct {
	SessionID    string
	NodeID       string
	RiskLevel    RiskLevel
	TriggerType  TriggerType
	Status       string
	CommandQuery string
	From         *time.Time
	To           *time.Time
	Limit        int
	Offset       int
}
