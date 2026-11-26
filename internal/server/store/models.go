package store

import (
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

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

// LLMProvider maps to the `llm_providers` table (encrypted OpenAI-compatible provider configs).
type LLMProvider struct {
	ID              string
	Name            string
	BaseURL         string
	APIKeyEncrypted string
	ModelID         string
	Temperature     float64
	MaxToolSteps    int
	IsDefault       bool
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
