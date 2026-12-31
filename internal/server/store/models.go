package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/skills"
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
	TriggerL1Auto            TriggerType = "l1_auto"
	TriggerApproved          TriggerType = "approved"
	TriggerModified          TriggerType = "modified"
	TriggerAutoMode          TriggerType = "auto_mode"
	TriggerAutoModeLLMReview TriggerType = "auto_mode_llm_review"
	TriggerRejected          TriggerType = "rejected"
)

// AutoModeLevel identifies the active Smart Auto Mode risk tier for a session.
type AutoModeLevel string

const (
	AutoModeLevelSmartReadonly AutoModeLevel = "smart_readonly"
	AutoModeLevelSmartOps      AutoModeLevel = "smart_ops"
)

// IsValid reports whether l is a recognized AutoModeLevel.
func (l AutoModeLevel) IsValid() bool {
	return l == AutoModeLevelSmartReadonly || l == AutoModeLevelSmartOps
}

// Well-known setting keys stored in the settings table.
const (
	SettingKeyAdminPasswordHash              = "admin_password_hash"
	SettingKeyL1CustomWhitelist              = "l1_custom_whitelist"
	SettingKeyGlobalContext                  = "global_context"
	SettingKeyApprovalCacheWarmingEnabled    = "approval_cache_warming_enabled"
	SettingKeyAgentServerURL                 = "agent_server_url"
	SettingKeyConsoleURL                     = "console_url"
	SettingKeyAIMaxSteps                     = "ai_max_steps"
	SettingKeyNodeOfflineNotifyGraceSeconds  = "node_offline_notify_grace_seconds"
	SettingKeyAutoReview                     = "auto_review"
)

// Node maps to the `nodes` table (assets, relay topology, version metadata, and node context).
type Node struct {
	ID               string
	Name             string
	SecretHash       string
	Status           NodeStatus
	ConnectMode      protocol.ConnectMode
	ViaRelayNodeID   *string
	RelayListenAddr  string
	InternalIP       string
	PublicIP         string
	OSInfo           string
	AgentVersion     string
	AgentCommit      string
	OSName           string
	Arch             string
	CapabilitiesJSON string
	SelfUpdateJSON   string
	TagsJSON         string
	NodeContext      string
	MetricsJSON      string
	LastHeartbeatAt  *time.Time
	CreatedAt        time.Time
}

// DefaultSessionTitle is the placeholder title assigned to new sessions when no explicit title is provided.
const DefaultSessionTitle = "新排障会话"

// SessionTitleSource tracks the provenance of a session's title so asynchronous
// auto-naming can never overwrite a user-specified or already auto-named title.
type SessionTitleSource string

const (
	SessionTitleSourceDefault SessionTitleSource = "default"
	SessionTitleSourceAuto    SessionTitleSource = "auto"
	SessionTitleSourceManual  SessionTitleSource = "manual"
)

// IsValid reports whether s is a recognized SessionTitleSource.
func (s SessionTitleSource) IsValid() bool {
	switch s {
	case SessionTitleSourceDefault, SessionTitleSourceAuto, SessionTitleSourceManual:
		return true
	default:
		return false
	}
}

// Session maps to the `sessions` table (troubleshooting sessions, temporary auto mode,
// frozen prompt prefix snapshots, channel affinity epoch, cache stats, and rollup anchor).
type Session struct {
	ID                     string
	Title                  string
	TitleSource            SessionTitleSource
	LLMProviderID          *string
	AutoModeUntil          *time.Time
	AutoModeLevel          AutoModeLevel
	SystemPromptSnapshot   string
	PromptSnapshotMetaJSON string
	AffinityEpoch          int
	CacheStatsJSON         string
	RollupAnchorMessageID  string
	RollupSummaryText      string
	ScopeGeneration        int64
	NodeHistoryComplete    bool
	ForkedFromSessionID    string
	ForkedFromMessageID    string
	ForkedFromTitle        string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// SessionCacheStats holds session-scoped prompt cache observability and affinity rotation metadata,
// serialized as JSON inside sessions.cache_stats_json.
type SessionCacheStats struct {
	Version               int        `json:"v"`
	Requests              int        `json:"requests"`
	CacheHitRequests      int        `json:"cache_hit_requests"`
	TotalInputTokens      int64      `json:"total_input_tokens"`       // Uncached prompt input tokens
	TotalCacheReadTokens  int64      `json:"total_cache_read_tokens"`  // Cache hit read tokens
	TotalCacheWriteTokens int64      `json:"total_cache_write_tokens"` // Cache creation write tokens
	TotalOutputTokens     int64      `json:"total_output_tokens"`
	LastInputTokens       int        `json:"last_input_tokens"`       // Last turn uncached input tokens
	LastCacheReadTokens   int        `json:"last_cache_read_tokens"`  // Last turn cache read tokens
	LastCacheWriteTokens  int        `json:"last_cache_write_tokens"` // Last turn cache write tokens
	LastContextTokens     int        `json:"last_context_tokens"`     // Last turn total input context (uncached + read + write)
	LastHitRate           float64    `json:"last_hit_rate"`           // cache_read / total_input
	AvgHitRate            float64    `json:"avg_hit_rate"`            // total_cache_read / (total_input + total_cache_read + total_cache_write)
	LastProviderType      string     `json:"last_provider_type,omitempty"`
	LastModelID           string     `json:"last_model_id,omitempty"`
	LastEpochBumpReason   string     `json:"last_epoch_bump_reason,omitempty"` // "upstream_5xx" | "manual_rotate" | "rollup_reset"
	LastEpochBumpedAt     *time.Time `json:"last_epoch_bumped_at,omitempty"`
	RollupCount           int        `json:"rollup_count,omitempty"`
	LastRollupAt          *time.Time `json:"last_rollup_at,omitempty"`
	WarmingCount          int        `json:"warming_count,omitempty"`
}

// ParseSessionCacheStats decodes sessions.cache_stats_json tolerantly, returning a
// zero-initialized SessionCacheStats (with Version=1) when empty or malformed.
func ParseSessionCacheStats(raw string) SessionCacheStats {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return SessionCacheStats{Version: 1}
	}
	var stats SessionCacheStats
	if err := json.Unmarshal([]byte(trimmed), &stats); err != nil {
		return SessionCacheStats{Version: 1}
	}
	if stats.Version <= 0 {
		stats.Version = 1
	}
	return stats
}

// MarshalSessionCacheStats serializes stats into canonical JSON suitable for storage.
func MarshalSessionCacheStats(stats SessionCacheStats) string {
	if stats.Version <= 0 {
		stats.Version = 1
	}
	raw, err := json.Marshal(stats)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// RollupStateUpdate holds the atomic column updates performed by SessionRepository.UpdateRollupState.
type RollupStateUpdate struct {
	SessionID              string
	RollupAnchorMessageID  string
	RollupSummaryText      string
	SystemPromptSnapshot   string
	PromptSnapshotMetaJSON string
	CacheStatsJSON         string
	BumpAffinityEpoch      bool
	UpdatedAt              time.Time
}

// SessionNode maps to the `session_nodes` table (multi-node scope and color badges).
type SessionNode struct {
	SessionID  string
	NodeID     string
	ColorToken string
	AddedAt    time.Time
}

// SessionNodeHistorySnapshot holds the append-only historical node set for a
// session together with its node_history_complete provenance flag.
// Complete is false for pre-Migration-014 sessions whose prior unbind or
// node-deletion events cannot be reconstructed.
type SessionNodeHistorySnapshot struct {
	NodeIDs  []string
	Complete bool
}

// Message maps to the `messages` table (conversation history and system markers).
type Message struct {
	ID            string
	SessionID     string
	Role          MessageRole
	Content       string
	ToolCallsJSON string
	BlocksJSON    string
	Seq           int64
	CreatedAt     time.Time
}

// AttachmentKind classifies the media type of a session attachment.
type AttachmentKind string

const (
	AttachmentKindImage   AttachmentKind = "image"
	AttachmentKindTextLog AttachmentKind = "text_log"
)

// IsValid reports whether k is a supported AttachmentKind.
func (k AttachmentKind) IsValid() bool {
	return k == AttachmentKindImage || k == AttachmentKindTextLog
}

// SessionAttachment maps to the `session_attachments` table (persisted metadata only;
// raw attachment bytes live on disk under the attachment root directory).
type SessionAttachment struct {
	ID               string
	SessionID        string
	MessageID        *string
	Kind             AttachmentKind
	MIMEType         string
	OriginalFilename string
	StorageKey       string
	SizeBytes        int64
	Width            int
	Height           int
	Encoding         string
	LineCount        int
	RedactionCount   int
	SummaryJSON      string
	SHA256           string
	CreatedAt        time.Time
	BoundAt          *time.Time
}

// AttachmentQuotaLimits defines optional upper bounds enforced atomically on insert.
// Zero or negative values disable the respective limit.
type AttachmentQuotaLimits struct {
	MaxPerSession int
	MaxTotalBytes int64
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
	StartedAt       *time.Time
	CreatedAt       time.Time
	ReviewSource    string
	ReviewDecision  string
	ReviewModel     string
	ReviewReason    string
	ReviewLatencyMS int64
}

// EffectiveStartedAt returns StartedAt when recorded (when execution entered running),
// falling back to CreatedAt for legacy records created before schema v4.
func (c *CommandExecution) EffectiveStartedAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	if c.StartedAt != nil && !c.StartedAt.IsZero() {
		return c.StartedAt.UTC()
	}
	return c.CreatedAt.UTC()
}

// IsRunningExecutionStatus reports whether status represents an in-flight execution.
func IsRunningExecutionStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "dispatched", "executing":
		return true
	default:
		return false
	}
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
	APIKeyBoundOrigin    string
	OAuthTokensEncrypted string
	OAuthAccountID       string
	OAuthExpiresAt       *time.Time
	OAuthVersion         int64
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

// SessionFilter specifies optional filtering and pagination for SessionRepository.ListFiltered.
type SessionFilter struct {
	TitleQuery        string
	NodeID            string
	From              *time.Time
	To                *time.Time
	RequireSessionIDs bool
	IncludeSessionIDs []string
	ExcludeSessionIDs []string
	Limit             int
	Offset            int
}

// SessionListRow pairs a Session summary with a precomputed PromptFrozen flag so
// list queries avoid reading large system_prompt_snapshot payloads from SQLite.
type SessionListRow struct {
	*Session
	PromptFrozen bool
}

// SearchMatchType identifies the source entity of a session search hit.
type SearchMatchType string

const (
	SearchMatchTitle     SearchMatchType = "title"
	SearchMatchUser      SearchMatchType = "user"
	SearchMatchAssistant SearchMatchType = "assistant"
	SearchMatchCommand   SearchMatchType = "command"
	SearchMatchOutput    SearchMatchType = "output"
)

// SearchSortMode controls ordering of session search result groups.
type SearchSortMode string

const (
	SearchSortRelevance SearchSortMode = "relevance"
	SearchSortUpdatedAt SearchSortMode = "updated_at"
)

// IsValid reports whether m is a supported SearchSortMode.
func (m SearchSortMode) IsValid() bool {
	return m == SearchSortRelevance || m == SearchSortUpdatedAt
}

// SnippetSegment represents a safe plain-text run inside a search snippet,
// eliminating raw HTML injection and UTF-8/UTF-16 index drift across Go and JS.
type SnippetSegment struct {
	Text  string `json:"text"`
	Match bool   `json:"match"`
}

// SessionSearchFilter specifies cross-session full-text search criteria and budgets.
type SessionSearchFilter struct {
	Query                   string
	Terms                   []string
	IncludeCommands         bool
	IncludeOutput           bool
	OnlyCompleteNodeHistory bool
	SessionID               string
	NodeID             string
	From               *time.Time
	To                 *time.Time
	Sort               SearchSortMode
	Limit              int
	Offset             int
	HitsPerSession     int
	Now                time.Time
	SanitizeOutput     func(string) string
	MaxOutputScanRows  int
	MaxOutputScanBytes int64
	MaxOutputHits      int
	OutputScanTimeout  time.Duration
	MaxFTSCandidates   int
	MaxLikePerTable    int
}

// SessionSearchHit represents a single matched item within a session.
type SessionSearchHit struct {
	MatchType       SearchMatchType
	CommandField    string // "original" | "final" | "both" (only for command hits)
	SessionID       string
	MessageID       *string
	ExecutionID     *string
	NodeID          string
	Snippet         string
	SnippetSegments []SnippetSegment
	CreatedAt       time.Time
	Score           float64
}

// SessionSearchGroup aggregates matched hits belonging to one troubleshooting session.
type SessionSearchGroup struct {
	SessionID        string
	SessionTitle     string
	SessionUpdatedAt time.Time
	MatchCount       int
	BestScore        float64
	Matches          []SessionSearchHit
}

// SessionSearchPage holds a paginated cross-session search response from Store.
type SessionSearchPage struct {
	Query                 string
	Terms                 []string
	Sort                  SearchSortMode
	IncludeCommands       bool
	IncludeOutput         bool
	Items                 []SessionSearchGroup
	TotalSessions         int
	TotalHits             int
	Limit                 int
	Offset                int
	HasMore               bool
	CandidatesCapped      bool
	OutputScanTruncated   bool
	OutputScanLimitReason string // "", "row_limit", "byte_limit", "timeout"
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

// AgentUpgradeStatus represents the 12-state lifecycle of a node upgrade task.
type AgentUpgradeStatus string

const (
	UpgradeStatusPending     AgentUpgradeStatus = "pending"
	UpgradeStatusDispatched  AgentUpgradeStatus = "dispatched"
	UpgradeStatusDownloading AgentUpgradeStatus = "downloading"
	UpgradeStatusVerifying   AgentUpgradeStatus = "verifying"
	UpgradeStatusApplying    AgentUpgradeStatus = "applying"
	UpgradeStatusRestarting  AgentUpgradeStatus = "restarting"
	UpgradeStatusCanceling   AgentUpgradeStatus = "canceling"
	UpgradeStatusSucceeded   AgentUpgradeStatus = "succeeded"
	UpgradeStatusFailed      AgentUpgradeStatus = "failed"
	UpgradeStatusRolledBack  AgentUpgradeStatus = "rolled_back"
	UpgradeStatusTimeout     AgentUpgradeStatus = "timeout"
	UpgradeStatusCanceled    AgentUpgradeStatus = "canceled"
)

// IsValid reports whether s is one of the 12 supported upgrade statuses.
func (s AgentUpgradeStatus) IsValid() bool {
	switch s {
	case UpgradeStatusPending,
		UpgradeStatusDispatched,
		UpgradeStatusDownloading,
		UpgradeStatusVerifying,
		UpgradeStatusApplying,
		UpgradeStatusRestarting,
		UpgradeStatusCanceling,
		UpgradeStatusSucceeded,
		UpgradeStatusFailed,
		UpgradeStatusRolledBack,
		UpgradeStatusTimeout,
		UpgradeStatusCanceled:
		return true
	default:
		return false
	}
}

// IsActive reports whether s is one of the 7 non-terminal upgrade statuses
// covered by the partial unique mutex index idx_agent_upgrades_active_node.
func (s AgentUpgradeStatus) IsActive() bool {
	switch s {
	case UpgradeStatusPending,
		UpgradeStatusDispatched,
		UpgradeStatusDownloading,
		UpgradeStatusVerifying,
		UpgradeStatusApplying,
		UpgradeStatusRestarting,
		UpgradeStatusCanceling:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is one of the 5 terminal upgrade statuses.
func (s AgentUpgradeStatus) IsTerminal() bool {
	return s.IsValid() && !s.IsActive()
}

// AgentUpgradeBatchStatus represents the lifecycle state of a batch upgrade job.
type AgentUpgradeBatchStatus string

const (
	UpgradeBatchRunning       AgentUpgradeBatchStatus = "running"
	UpgradeBatchCompleted     AgentUpgradeBatchStatus = "completed"
	UpgradeBatchPartialFailed AgentUpgradeBatchStatus = "partial_failed"
	UpgradeBatchPaused        AgentUpgradeBatchStatus = "paused"
	UpgradeBatchCanceled      AgentUpgradeBatchStatus = "canceled"
)

// UpgradeStageHistoryEntry records one discrete lifecycle transition in
// agent_upgrades.stage_history_json (never appended on download percentage ticks).
type UpgradeStageHistoryEntry struct {
	Stage  string `json:"stage"`
	TsMs   int64  `json:"ts_ms"`
	Detail string `json:"detail,omitempty"`
}

// ParseUpgradeStageHistory tolerantly decodes stage_history_json.
func ParseUpgradeStageHistory(raw string) []UpgradeStageHistoryEntry {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return []UpgradeStageHistoryEntry{}
	}
	var entries []UpgradeStageHistoryEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil || entries == nil {
		return []UpgradeStageHistoryEntry{}
	}
	return entries
}

// MarshalUpgradeStageHistory serializes stage history entries into canonical JSON.
func MarshalUpgradeStageHistory(entries []UpgradeStageHistoryEntry) string {
	if len(entries) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// AgentUpgradeBatch maps to the `agent_upgrade_batches` table.
type AgentUpgradeBatch struct {
	ID             string
	TargetVersion  string
	MaxConcurrency int
	FailurePolicy  string
	BusyPolicy     string
	AllowDowngrade bool
	Status         AgentUpgradeBatchStatus
	TotalCount     int
	SucceededCount int
	FailedCount    int
	CanceledCount  int
	InitiatedBy    string
	ClientIP       string
	CreatedAt      time.Time
	FinishedAt     *time.Time
}

// AgentUpgrade maps to the `agent_upgrades` table.
type AgentUpgrade struct {
	ID               string
	BatchID          *string
	NodeID           *string
	NodeNameSnapshot string
	IsRelay          bool
	Wave             int
	FromVersion      string
	TargetVersion    string
	TargetOS         string
	TargetArch       string
	TargetSHA256     string
	FileSize         int64
	BusyPolicy       string
	AllowDowngrade   bool
	Status           AgentUpgradeStatus
	ProgressPct      int
	ErrorCode        string
	ErrorMessage     string
	StageHistoryJSON string
	InitiatedBy      string
	ClientIP         string
	ExpiresAt        time.Time
	CreatedAt        time.Time
	StartedAt        *time.Time
	FinishedAt       *time.Time
}

// AgentUpgradeFilter specifies filtering and pagination for AgentUpgradeRepository.List.
type AgentUpgradeFilter struct {
	NodeID  string
	BatchID string
	Status  AgentUpgradeStatus
	Query   string
	From    *time.Time
	To      *time.Time
	Limit   int
	Offset  int
}

// Resource ID prefixes for external service tokens, executions, triage records,
// notification channels/deliveries, and cron triage jobs.
const (
	ServiceTokenIDPrefix         = "st_"
	ExternalExecutionIDPrefix    = "ext_"
	TriageRunIDPrefix            = "trg_"
	TriageExecutionIDPrefix      = "tex_"
	NotificationChannelIDPrefix  = "nch_"
	NotificationDeliveryIDPrefix = "ndl_"
	CronJobIDPrefix              = "crn_"
)

// Well-known capabilities permitted on Agent Service Tokens.
// Privileged administrative capabilities (e.g. exec:approve, settings:write) are strictly disallowed.
const (
	ServiceTokenCapNodesRead      = "nodes:read"
	ServiceTokenCapExecPropose    = "exec:propose"
	ServiceTokenCapAuditRead      = "audit:read"
	ServiceTokenCapHistorySearch  = "history:search"
	ServiceTokenCapSkillsRead     = "skills:read"
	ServiceTokenCapTriageDelegate = "triage:delegate"
	ServiceTokenCapCronRead       = "cron:read"
)

// IsValidServiceTokenCapability reports whether cap is in the strict allowlist of
// capabilities permitted for Agent Service Tokens.
func IsValidServiceTokenCapability(cap string) bool {
	switch cap {
	case ServiceTokenCapNodesRead,
		ServiceTokenCapExecPropose,
		ServiceTokenCapAuditRead,
		ServiceTokenCapHistorySearch,
		ServiceTokenCapSkillsRead,
		ServiceTokenCapTriageDelegate,
		ServiceTokenCapCronRead:
		return true
	default:
		return false
	}
}

// L2ApprovalPolicy controls how L2 mutation proposals from an Agent Service Token are approved.
type L2ApprovalPolicy string

const (
	L2ApprovalPolicyAPISOOB         L2ApprovalPolicy = "apis_oob"
	L2ApprovalPolicyClientDelegated L2ApprovalPolicy = "client_delegated"
)

// IsValid reports whether p is a recognized L2ApprovalPolicy.
func (p L2ApprovalPolicy) IsValid() bool {
	return p == L2ApprovalPolicyAPISOOB || p == L2ApprovalPolicyClientDelegated
}

// ExternalOriginKind identifies the external ingress surface that created an execution.
type ExternalOriginKind string

const (
	ExternalOriginMCP  ExternalOriginKind = "external_mcp"
	ExternalOriginREST ExternalOriginKind = "external_rest"
)

// IsValid reports whether o is a recognized ExternalOriginKind.
func (o ExternalOriginKind) IsValid() bool {
	return o == ExternalOriginMCP || o == ExternalOriginREST
}

// ExternalToolName identifies the external tool or REST endpoint invoked.
type ExternalToolName string

const (
	ExternalToolExecReadonly ExternalToolName = "apis_exec_readonly"
	ExternalToolExecMutate   ExternalToolName = "apis_exec_mutate"
	ExternalToolREST         ExternalToolName = "rest"
)

// IsValid reports whether t is a recognized ExternalToolName.
func (t ExternalToolName) IsValid() bool {
	switch t {
	case ExternalToolExecReadonly, ExternalToolExecMutate, ExternalToolREST:
		return true
	default:
		return false
	}
}

// ExternalApprovalMode records the audit approval mode of an external execution.
type ExternalApprovalMode string

const (
	ExternalApprovalModeNoneL1          ExternalApprovalMode = "none_l1"
	ExternalApprovalModeAPISOOB         ExternalApprovalMode = "apis_oob"
	ExternalApprovalModeClientDelegated ExternalApprovalMode = "client_delegated"
	ExternalApprovalModeBlocked         ExternalApprovalMode = "blocked"
)

// IsValid reports whether m is a recognized ExternalApprovalMode.
func (m ExternalApprovalMode) IsValid() bool {
	switch m {
	case ExternalApprovalModeNoneL1,
		ExternalApprovalModeAPISOOB,
		ExternalApprovalModeClientDelegated,
		ExternalApprovalModeBlocked:
		return true
	default:
		return false
	}
}

// ExternalExecutionStatus represents the 8-state lifecycle of an external execution.
type ExternalExecutionStatus string

const (
	ExternalExecStatusBlocked         ExternalExecutionStatus = "blocked"
	ExternalExecStatusPendingApproval ExternalExecutionStatus = "pending_approval"
	ExternalExecStatusRunning         ExternalExecutionStatus = "running"
	ExternalExecStatusCompleted       ExternalExecutionStatus = "completed"
	ExternalExecStatusFailed          ExternalExecutionStatus = "failed"
	ExternalExecStatusRejected        ExternalExecutionStatus = "rejected"
	ExternalExecStatusExpired         ExternalExecutionStatus = "expired"
	ExternalExecStatusCanceled        ExternalExecutionStatus = "canceled"
)

// IsValid reports whether s is one of the 8 supported ExternalExecutionStatus values.
func (s ExternalExecutionStatus) IsValid() bool {
	switch s {
	case ExternalExecStatusBlocked,
		ExternalExecStatusPendingApproval,
		ExternalExecStatusRunning,
		ExternalExecStatusCompleted,
		ExternalExecStatusFailed,
		ExternalExecStatusRejected,
		ExternalExecStatusExpired,
		ExternalExecStatusCanceled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal external execution state.
func (s ExternalExecutionStatus) IsTerminal() bool {
	switch s {
	case ExternalExecStatusBlocked,
		ExternalExecStatusCompleted,
		ExternalExecStatusFailed,
		ExternalExecStatusRejected,
		ExternalExecStatusExpired,
		ExternalExecStatusCanceled:
		return true
	default:
		return false
	}
}

// ServiceToken maps to the `service_tokens` table.
type ServiceToken struct {
	ID               string
	Name             string
	ActorLabel       string
	TokenHash        string
	TokenPrefix      string
	NodeScopeJSON    string
	MaxRiskLevel     RiskLevel
	L2ApprovalPolicy L2ApprovalPolicy
	CapabilitiesJSON string
	AllowedCIDRs     string
	ExpiresAt        time.Time
	RevokedAt        *time.Time
	LastUsedAt       *time.Time
	LastUsedIP       string
	CreatedBy        string
	CreatedAt        time.Time
}

// NodeScopeIDs decodes NodeScopeJSON into a slice of node IDs.
func (t *ServiceToken) NodeScopeIDs() []string {
	if t == nil {
		return []string{}
	}
	return decodeStringSliceJSON(t.NodeScopeJSON)
}

// HasNodeInScope reports whether nodeID is present in the token's node_scope_json.
func (t *ServiceToken) HasNodeInScope(nodeID string) bool {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return false
	}
	for _, id := range t.NodeScopeIDs() {
		if id == nodeID {
			return true
		}
	}
	return false
}

// Capabilities decodes CapabilitiesJSON into a slice of capability names.
func (t *ServiceToken) Capabilities() []string {
	if t == nil {
		return []string{}
	}
	return decodeStringSliceJSON(t.CapabilitiesJSON)
}

// HasCapability reports whether cap is granted by the token's capabilities_json.
func (t *ServiceToken) HasCapability(cap string) bool {
	for _, c := range t.Capabilities() {
		if c == cap {
			return true
		}
	}
	return false
}

// AllowedCIDRList splits comma-separated AllowedCIDRs into a clean slice.
func (t *ServiceToken) AllowedCIDRList() []string {
	if t == nil || strings.TrimSpace(t.AllowedCIDRs) == "" {
		return []string{}
	}
	parts := strings.Split(t.AllowedCIDRs, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func decodeStringSliceJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

// ExternalExecution maps to the `external_executions` table.
type ExternalExecution struct {
	ID                string
	OriginKind        ExternalOriginKind
	ServiceTokenID    string
	ActorLabel        string
	ToolName          ExternalToolName
	IdempotencyKey    string
	NodeID            string
	Command           string
	CommandSHA256     string
	Reason            string
	RiskLevel         RiskLevel
	GuardRule         string
	GuardReason       string
	ApprovalMode      ExternalApprovalMode
	Status            ExternalExecutionStatus
	ApprovalExpiresAt *time.Time
	ApprovedBy        string
	ApprovedAt        *time.Time
	RejectReason      string
	ExitCode          *int
	OutputText        string
	OutputTruncated   bool
	DurationMS        int64
	StartedAt         *time.Time
	FinishedAt        *time.Time
	CreatedAt         time.Time
}

// ExternalExecutionFilter specifies filtering and pagination for ExternalExecutionRepository.List.
type ExternalExecutionFilter struct {
	ServiceTokenID string
	NodeID         string
	Status         ExternalExecutionStatus
	Statuses       []ExternalExecutionStatus
	RiskLevel      RiskLevel
	ApprovalMode   ExternalApprovalMode
	OriginKind     ExternalOriginKind
	ToolName       ExternalToolName
	CommandQuery   string
	From           *time.Time
	To             *time.Time
	Limit          int
	Offset         int
}

// ExternalExecutionResult carries terminal execution output persisted by MarkRunningResult.
type ExternalExecutionResult struct {
	Status          ExternalExecutionStatus
	ExitCode        *int
	OutputText      string
	OutputTruncated bool
	DurationMS      int64
	RejectReason    string
	FinishedAt      time.Time
}

// SkillSource aliases skills.Source so store and domain share the exact same type.
type SkillSource = skills.Source

// SkillIDPrefix is the resource ID prefix for custom/imported Ops Skills.
const SkillIDPrefix = "skill_"

// Skill maps to the `ops_skills` table (declarative troubleshooting SOP library).
type Skill struct {
	ID            string
	Slug          string
	Name          string
	Description   string
	Tags          []string
	BodyMarkdown  string
	Source        SkillSource
	Enabled       bool
	ContentSHA256 string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ToDomain converts a persisted store.Skill record into a skills.Skill domain value.
func (s *Skill) ToDomain() skills.Skill {
	if s == nil {
		return skills.Skill{Tags: []string{}}
	}
	tags := make([]string, len(s.Tags))
	copy(tags, s.Tags)
	return skills.Skill{
		ID:            s.ID,
		Slug:          s.Slug,
		Name:          s.Name,
		Description:   s.Description,
		Tags:          tags,
		BodyMarkdown:  s.BodyMarkdown,
		Source:        s.Source,
		Enabled:       s.Enabled,
		ContentSHA256: s.ContentSHA256,
		CreatedAt:     s.CreatedAt,
		UpdatedAt:     s.UpdatedAt,
	}
}

// SkillFilter specifies optional filtering criteria for SkillRepository.List.
// Results are always returned in deterministic `slug ASC` order.
type SkillFilter struct {
	EnabledOnly bool
	Enabled     *bool
	Source      SkillSource
	Tag         string
	Query       string
}

// SkillUpdateParams describes an atomic read-validate-update mutation for an
// existing Ops Skill. When Slug or Enabled is nil, the persisted database value
// is preserved inside the write transaction without risking lost updates.
type SkillUpdateParams struct {
	ID           string
	Slug         *string
	Name         string
	Description  string
	Tags         []string
	BodyMarkdown string
	Enabled      *bool
	UpdatedAt    time.Time
}

// SkillImportParams describes an atomic SKILL.md import operation (create or
// optional overwrite by slug) executed inside a single SQLite transaction.
type SkillImportParams struct {
	ID            string
	Skill         skills.Skill
	OverwriteSlug bool
	Now           time.Time
}

// TriageOriginKind identifies the ingress surface that initiated an autonomous L1 triage run.
type TriageOriginKind string

const (
	TriageOriginWebSubagent  TriageOriginKind = "web_subagent"
	TriageOriginExternalMCP  TriageOriginKind = "external_mcp_triage"
	TriageOriginExternalREST TriageOriginKind = "external_rest_triage"
	TriageOriginCron         TriageOriginKind = "cron_triage"
)

// IsValid reports whether o is one of the recognized TriageOriginKind values.
func (o TriageOriginKind) IsValid() bool {
	switch o {
	case TriageOriginWebSubagent, TriageOriginExternalMCP, TriageOriginExternalREST, TriageOriginCron:
		return true
	default:
		return false
	}
}

// TriageSeverity classifies the outcome severity of a scheduled cron triage run.
type TriageSeverity string

const (
	TriageSeverityNone     TriageSeverity = ""
	TriageSeverityHealthy  TriageSeverity = "healthy"
	TriageSeverityWarning  TriageSeverity = "warning"
	TriageSeverityCritical TriageSeverity = "critical"
)

// IsValid reports whether s is allowed in triage_runs.severity (including empty for non-cron runs).
func (s TriageSeverity) IsValid() bool {
	switch s {
	case TriageSeverityNone, TriageSeverityHealthy, TriageSeverityWarning, TriageSeverityCritical:
		return true
	default:
		return false
	}
}

// IsNonEmptyValid reports whether s is one of healthy, warning, or critical.
func (s TriageSeverity) IsNonEmptyValid() bool {
	switch s {
	case TriageSeverityHealthy, TriageSeverityWarning, TriageSeverityCritical:
		return true
	default:
		return false
	}
}

// TriageRunStatus represents the 5-state lifecycle of a triage_runs record.
type TriageRunStatus string

const (
	TriageRunStatusRunning   TriageRunStatus = "running"
	TriageRunStatusCompleted TriageRunStatus = "completed"
	TriageRunStatusPartial   TriageRunStatus = "partial"
	TriageRunStatusFailed    TriageRunStatus = "failed"
	TriageRunStatusCanceled  TriageRunStatus = "canceled"
)

// IsValid reports whether s is one of the 5 supported TriageRunStatus values.
func (s TriageRunStatus) IsValid() bool {
	switch s {
	case TriageRunStatusRunning,
		TriageRunStatusCompleted,
		TriageRunStatusPartial,
		TriageRunStatusFailed,
		TriageRunStatusCanceled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is an irreversible terminal triage run status.
func (s TriageRunStatus) IsTerminal() bool {
	switch s {
	case TriageRunStatusCompleted,
		TriageRunStatusPartial,
		TriageRunStatusFailed,
		TriageRunStatusCanceled:
		return true
	default:
		return false
	}
}

// TriageExecutionStatus represents the 5-state lifecycle of a triage_executions record.
type TriageExecutionStatus string

const (
	TriageExecStatusBlocked   TriageExecutionStatus = "blocked"
	TriageExecStatusRunning   TriageExecutionStatus = "running"
	TriageExecStatusCompleted TriageExecutionStatus = "completed"
	TriageExecStatusFailed    TriageExecutionStatus = "failed"
	TriageExecStatusCanceled  TriageExecutionStatus = "canceled"
)

// IsValid reports whether s is one of the 5 supported TriageExecutionStatus values.
func (s TriageExecutionStatus) IsValid() bool {
	switch s {
	case TriageExecStatusBlocked,
		TriageExecStatusRunning,
		TriageExecStatusCompleted,
		TriageExecStatusFailed,
		TriageExecStatusCanceled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal triage execution state.
func (s TriageExecutionStatus) IsTerminal() bool {
	switch s {
	case TriageExecStatusBlocked,
		TriageExecStatusCompleted,
		TriageExecStatusFailed,
		TriageExecStatusCanceled:
		return true
	default:
		return false
	}
}

// TriageRun maps to the `triage_runs` table (autonomous L1 subagent and delegated triage runs).
type TriageRun struct {
	ID                   string
	OriginKind           TriageOriginKind
	ParentSessionID      *string
	ParentToolCallID     string
	ServiceTokenID       *string
	ActorLabel           string
	IdempotencyKey       string
	CronJobID            string
	Severity             TriageSeverity
	NodeIDsJSON          string
	SkillSlugsJSON       string
	Objective            string
	Status               TriageRunStatus
	StepsUsed            int
	MaxSteps             int
	ProviderID           string
	ModelID              string
	PromptTokens         int
	CompletionTokens     int
	CachedTokens         int
	SummaryMarkdown      string
	SuggestedActionsJSON string
	ErrorMessage         string
	HandoffSessionID     string
	DurationMS           int64
	StartedAt            time.Time
	FinishedAt           *time.Time
	CreatedAt            time.Time
}

// NodeIDs decodes NodeIDsJSON into a slice of node IDs.
func (r *TriageRun) NodeIDs() []string {
	if r == nil {
		return []string{}
	}
	return decodeStringSliceJSON(r.NodeIDsJSON)
}

// SkillSlugs decodes SkillSlugsJSON into a slice of preloaded Ops Skill slugs.
func (r *TriageRun) SkillSlugs() []string {
	if r == nil {
		return []string{}
	}
	return decodeStringSliceJSON(r.SkillSlugsJSON)
}

// TriageRunFilter specifies optional filtering and pagination for TriageRepository.ListRuns.
type TriageRunFilter struct {
	OriginKind      TriageOriginKind
	Status          TriageRunStatus
	Statuses        []TriageRunStatus
	ParentSessionID string
	ServiceTokenID  string
	CronJobID       string
	Severity        TriageSeverity
	NodeID          string
	AllowedNodeIDs  []string // When non-empty, restricts to runs whose non-empty node_ids_json is a strict subset.
	Query           string
	From            *time.Time
	To              *time.Time
	Limit           int
	Offset          int
}

// TriageRunProgressUpdate carries incremental progress updates persisted while a
// triage run is still in the running state.
type TriageRunProgressUpdate struct {
	StepsUsed        int
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	ProviderID       string
	ModelID          string
}

// TriageRunFinishParams carries the terminal payload atomically persisted by
// TriageRepository.FinishRun (CAS running -> terminal).
type TriageRunFinishParams struct {
	Status               TriageRunStatus
	Severity             TriageSeverity
	StepsUsed            int
	PromptTokens         int
	CompletionTokens     int
	CachedTokens         int
	ProviderID           string
	ModelID              string
	SummaryMarkdown      string
	SuggestedActionsJSON string
	ErrorMessage         string
	DurationMS           int64
	FinishedAt           time.Time
}

// TriageExecution maps to the `triage_executions` table with parent run provenance
// projected via SQL JOIN on triage_runs to avoid N+1 lookups in audit views.
type TriageExecution struct {
	ID              string
	TriageRunID     string
	StepIndex       int
	NodeID          string
	Command         string
	CommandSHA256   string
	RiskLevel       RiskLevel
	GuardRule       string
	GuardReason     string
	Status          TriageExecutionStatus
	ExitCode        *int
	OutputText      string
	OutputTruncated bool
	DurationMS      int64
	StartedAt       *time.Time
	FinishedAt      *time.Time
	CreatedAt       time.Time

	// Projected from parent triage_runs row by GetExecutionByID, ListExecutionsByRun,
	// and ListExecutionsForAudit.
	OriginKind      TriageOriginKind
	ActorLabel      string
	ParentSessionID *string
	ServiceTokenID  *string
}

// TriageExecutionAuditFilter aligns with AuditFilter for unified multi-table audit queries.
type TriageExecutionAuditFilter struct {
	SessionID      string
	TriageRunID    string
	ServiceTokenID string
	OriginKind     TriageOriginKind
	NodeID         string
	RiskLevel      RiskLevel
	Status         TriageExecutionStatus
	CommandQuery   string
	From           *time.Time
	To             *time.Time
	Limit          int
	Offset         int
}

// TriageExecutionFinishParams carries terminal output persisted by
// TriageRepository.FinishExecution (CAS running -> terminal).
type TriageExecutionFinishParams struct {
	Status          TriageExecutionStatus
	ExitCode        *int
	OutputText      string
	OutputTruncated bool
	DurationMS      int64
	FinishedAt      time.Time
}

// TriageHandoffBuildPayload is a pure in-memory builder invoked inside the
// atomic HandoffRun transaction only when a new handoff session must be created.
// Callers must NOT perform DB or network I/O inside this callback.
type TriageHandoffBuildPayload func(
	run *TriageRun,
	origNodeIDs []string,
	validNodeIDs []string,
	missingNodeIDs []string,
	evidenceExecIDs []string,
) (session *Session, bindings []*SessionNode, message *Message, err error)

// TriageHandoffParams configures atomic handoff session creation or reuse for a
// completed/partial triage run inside a single SQLite write transaction (M-03).
type TriageHandoffParams struct {
	TriageRunID     string
	ForceNew        bool
	MaxSessionNodes int
	BuildPayload    TriageHandoffBuildPayload
}

// TriageHandoffResult summarizes the committed outcome of TriageRepository.HandoffRun.
type TriageHandoffResult struct {
	SessionID      string
	Reused         bool
	OrigNodeIDs    []string
	BoundNodeIDs   []string
	MissingNodeIDs []string
}

// OrphanedCronBreakEvent summarizes a cron triage job whose consecutive failure
// counter (and optional circuit breaker pause state) was updated during startup
// orphan cleanup (L-06).
type OrphanedCronBreakEvent struct {
	JobID               string
	JobName             string
	LastRunID           string
	ConsecutiveFailures int
	CircuitBroken       bool
	NodeIDs             []string
	Objective           string
}

// NotificationChannelType identifies one of the 5 built-in SDK-free notification channel templates.
type NotificationChannelType string

const (
	NotificationChannelGenericWebhook NotificationChannelType = "generic_webhook"
	NotificationChannelBark           NotificationChannelType = "bark"
	NotificationChannelFeishu         NotificationChannelType = "feishu"
	NotificationChannelDingTalk       NotificationChannelType = "dingtalk"
	NotificationChannelTelegram       NotificationChannelType = "telegram"
)

// IsValid reports whether t is one of the 5 supported NotificationChannelType values.
func (t NotificationChannelType) IsValid() bool {
	switch t {
	case NotificationChannelGenericWebhook,
		NotificationChannelBark,
		NotificationChannelFeishu,
		NotificationChannelDingTalk,
		NotificationChannelTelegram:
		return true
	default:
		return false
	}
}

// NotificationDeliveryStatus classifies the outcome of a notification delivery attempt.
type NotificationDeliveryStatus string

const (
	NotificationDeliverySuccess    NotificationDeliveryStatus = "success"
	NotificationDeliveryFailed     NotificationDeliveryStatus = "failed"
	NotificationDeliverySuppressed NotificationDeliveryStatus = "suppressed"
)

// IsValid reports whether s is one of the 3 supported NotificationDeliveryStatus values.
func (s NotificationDeliveryStatus) IsValid() bool {
	switch s {
	case NotificationDeliverySuccess, NotificationDeliveryFailed, NotificationDeliverySuppressed:
		return true
	default:
		return false
	}
}

// NotificationChannel maps to the `notification_channels` table.
// TargetEncrypted and SecretEncrypted hold AES-256-GCM ciphertexts with "v1:" prefix.
type NotificationChannel struct {
	ID                  string
	Name                string
	ChannelType         NotificationChannelType
	TargetEncrypted     string
	TargetMasked        string
	SecretEncrypted     string
	HasSecret           bool
	ExtraConfigJSON     string
	EventsJSON          string
	AllowedPrivateCIDRs string
	DebounceSec         int
	Enabled             bool
	LastDeliveryStatus  string
	LastDeliveryAt      *time.Time
	LastDeliveryError   string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// Events decodes EventsJSON into a slice of subscribed event type strings.
func (c *NotificationChannel) Events() []string {
	if c == nil {
		return []string{}
	}
	return decodeStringSliceJSON(c.EventsJSON)
}

// SubscribesTo reports whether the channel is subscribed to eventType.
func (c *NotificationChannel) SubscribesTo(eventType string) bool {
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return false
	}
	for _, ev := range c.Events() {
		if ev == eventType {
			return true
		}
	}
	return false
}

// AllowedPrivateCIDRList splits comma-separated AllowedPrivateCIDRs into a clean slice.
func (c *NotificationChannel) AllowedPrivateCIDRList() []string {
	if c == nil || strings.TrimSpace(c.AllowedPrivateCIDRs) == "" {
		return []string{}
	}
	parts := strings.Split(c.AllowedPrivateCIDRs, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// NotificationDelivery maps to the `notification_deliveries` audit table.
type NotificationDelivery struct {
	ID           string
	ChannelID    string
	ChannelName  string
	EventType    string
	EntityID     string
	Status       NotificationDeliveryStatus
	Attempts     int
	HTTPStatus   int
	ErrorMessage string
	DurationMS   int64
	CreatedAt    time.Time
}

// NotificationDeliveryFilter specifies filtering and pagination for NotificationRepository.ListDeliveries.
type NotificationDeliveryFilter struct {
	ChannelID string
	EventType string
	Status    NotificationDeliveryStatus
	Limit     int
	Offset    int
}

// CronNotifyMinSeverity controls the minimum cron triage severity that triggers alert notifications.
type CronNotifyMinSeverity string

const (
	CronNotifyMinWarning  CronNotifyMinSeverity = "warning"
	CronNotifyMinCritical CronNotifyMinSeverity = "critical"
	CronNotifyMinNone     CronNotifyMinSeverity = "none"
)

// IsValid reports whether s is a valid notify_min_severity value.
func (s CronNotifyMinSeverity) IsValid() bool {
	switch s {
	case CronNotifyMinWarning, CronNotifyMinCritical, CronNotifyMinNone:
		return true
	default:
		return false
	}
}

// CronTriageJob maps to the `cron_triage_jobs` table.
type CronTriageJob struct {
	ID                    string
	Name                  string
	CronExpr              string
	Timezone              string
	NodeIDsJSON           string
	SkillSlugsJSON        string
	Objective             string
	MaxSteps              int
	TimeoutSec            int
	NotifyMinSeverity     CronNotifyMinSeverity
	AutoHandoffOnCritical bool
	Enabled               bool
	ConsecutiveFailures   int
	LastRunID             string
	LastRunStatus         string
	LastSeverity          string
	LastError             string
	LastRunAt             *time.Time
	NextRunAt             *time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// NodeIDs decodes NodeIDsJSON into a slice of target node IDs.
func (j *CronTriageJob) NodeIDs() []string {
	if j == nil {
		return []string{}
	}
	return decodeStringSliceJSON(j.NodeIDsJSON)
}

// SkillSlugs decodes SkillSlugsJSON into a slice of preloaded Ops Skill slugs.
func (j *CronTriageJob) SkillSlugs() []string {
	if j == nil {
		return []string{}
	}
	return decodeStringSliceJSON(j.SkillSlugsJSON)
}

// CronJobRunStateUpdate carries scheduler state transitions persisted after a cron tick or run.
type CronJobRunStateUpdate struct {
	Enabled             *bool
	ConsecutiveFailures int
	LastRunID           string
	LastRunStatus       string
	LastSeverity        string
	LastError           string
	LastRunAt           *time.Time
	NextRunAt           *time.Time
	UpdateNextRunAt     bool
	UpdatedAt           time.Time
}

// ForkSessionParams carries all inputs required by SessionRepository.ForkSession
// to atomically persist a forked session, its valid node bindings, renumbered
// message prefix, and cloned attachment metadata inside a single SQLite write
// transaction.
type ForkSessionParams struct {
	SourceSessionID          string
	UpToMessageID            string
	ExpectedMessageCount     int
	ExpectedSourceMessageIDs []string
	NewSession               *Session
	// SourceNodes optionally supplies candidate node bindings to filter against
	// the live nodes table. When nil/empty, ForkSession reads the source
	// session's current session_nodes bindings inside the transaction and also
	// reports any previously bound nodes deleted from nodes (via session_node_history)
	// in DroppedNodeIDs.
	SourceNodes              []*SessionNode
	Messages                 []*Message
	Attachments              []*SessionAttachment
	MaxAttachmentsPerSession int
	MaxAttachmentTotalBytes  int64
}

// ForkSessionResult summarizes the committed result of SessionRepository.ForkSession.
type ForkSessionResult struct {
	Session               *Session
	CopiedMessageCount    int
	CopiedAttachmentCount int
	RetainedNodeIDs       []string
	DroppedNodeIDs        []string
}

// SessionForkSummary is a compact lineage record for a child fork session.
type SessionForkSummary struct {
	ID                  string
	Title               string
	ForkedFromMessageID string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// SessionDiagnosticsCacheContext summarizes prompt snapshot, rollup, affinity
// epoch, and token/cache accounting for a single session.
type SessionDiagnosticsCacheContext struct {
	PromptFrozen             bool
	PromptSnapshotMetaJSON   string
	AffinityEpoch            int
	RollupActive             bool
	RollupAnchorMessageID    string
	RollupCutoffMessageID    string
	SkillsToolEnabled        bool
	SubagentToolEnabled      bool
	LogInspectToolEnabled    bool
	KnownNodeCount           int
	LogAttachmentsCount      int
	LogAttachmentsTotalBytes int64
	LogInspectCallsCount     int
	CacheStats               SessionCacheStats
	TotalPromptTokens        int64
	AvgHitRate               float64
}

// SessionDiagnosticsSlowCommand captures one entry in a session's Top 10
// slowest command executions.
type SessionDiagnosticsSlowCommand struct {
	ID              string
	NodeID          string
	OriginalCommand string
	FinalCommand    string
	RiskLevel       RiskLevel
	TriggerType     TriggerType
	Status          string
	ExitCode        *int
	DurationMS      int64
	CreatedAt       time.Time
}

// SessionDiagnosticsCommands summarizes command_executions metrics for a session.
type SessionDiagnosticsCommands struct {
	TotalCount      int
	L1Count         int
	L2Count         int
	L3Count         int
	ByStatus        map[string]int
	FinishedCount   int
	TotalDurationMS int64
	AvgDurationMS   int64
	P95DurationMS   int64
	SlowestCommands []SessionDiagnosticsSlowCommand
}

// SessionDiagnosticsSubagentSummary captures one recent subagent triage run
// spawned from a parent troubleshooting session.
type SessionDiagnosticsSubagentSummary struct {
	ID               string
	OriginKind       TriageOriginKind
	Objective        string
	Status           TriageRunStatus
	StepsUsed        int
	MaxSteps         int
	NodeIDs          []string
	ModelID          string
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	DurationMS       int64
	StartedAt        time.Time
	FinishedAt       *time.Time
	CreatedAt        time.Time
}

// SessionDiagnosticsSubagents summarizes triage_runs spawned by a session.
type SessionDiagnosticsSubagents struct {
	TotalRuns             int
	ByStatus              map[string]int
	TotalSteps            int
	TotalDurationMS       int64
	TotalPromptTokens     int64
	TotalCompletionTokens int64
	TotalCachedTokens     int64
	RecentRuns            []SessionDiagnosticsSubagentSummary
}

// SessionDiagnosticsLineage describes the fork ancestry (parent existence state)
// and child forks of a session.
type SessionDiagnosticsLineage struct {
	HasParent           bool
	ParentExists        bool
	ParentDeleted       bool
	ParentSessionID     string
	ParentTitle         string
	ForkedFromMessageID string
	ForkedFromTitle     string
	ChildForks          []SessionForkSummary
	TotalChildForks     int
}

// SessionDiagnostics aggregates a consistent read-only point-in-time snapshot
// of a session's context/cache health, command profile, subagent usage, and
// fork lineage.
type SessionDiagnostics struct {
	SessionID       string
	Title           string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	MessageCount    int
	CacheAndContext SessionDiagnosticsCacheContext
	Commands        SessionDiagnosticsCommands
	Subagents       SessionDiagnosticsSubagents
	Lineage         SessionDiagnosticsLineage
}

// UsagePurpose classifies the business origin of an upstream LLM invocation.
type UsagePurpose string

const (
	UsagePurposeChat           UsagePurpose = "chat"
	UsagePurposeRollup         UsagePurpose = "rollup"
	UsagePurposeTitle          UsagePurpose = "title"
	UsagePurposeWarmer         UsagePurpose = "warmer"
	UsagePurposeTriageSubagent UsagePurpose = "triage_subagent"
	UsagePurposeTriageExternal UsagePurpose = "triage_external"
	UsagePurposeCron           UsagePurpose = "cron"
	UsagePurposeConnectionTest UsagePurpose = "connection_test"
	UsagePurposeAutoReview     UsagePurpose = "auto_review"
	UsagePurposeUnknown        UsagePurpose = "unknown"
)

// IsValid reports whether p is one of the supported UsagePurpose values.
func (p UsagePurpose) IsValid() bool {
	switch p {
	case UsagePurposeChat,
		UsagePurposeRollup,
		UsagePurposeTitle,
		UsagePurposeWarmer,
		UsagePurposeTriageSubagent,
		UsagePurposeTriageExternal,
		UsagePurposeCron,
		UsagePurposeConnectionTest,
		UsagePurposeAutoReview,
		UsagePurposeUnknown:
		return true
	default:
		return false
	}
}

// UsageActorType identifies the actor category that initiated an LLM request.
type UsageActorType string

const (
	UsageActorUser         UsageActorType = "user"
	UsageActorServiceToken UsageActorType = "service_token"
	UsageActorCron         UsageActorType = "cron"
	UsageActorSystem       UsageActorType = "system"
)

// IsValid reports whether a is one of the supported UsageActorType values.
func (a UsageActorType) IsValid() bool {
	switch a {
	case UsageActorUser,
		UsageActorServiceToken,
		UsageActorCron,
		UsageActorSystem:
		return true
	default:
		return false
	}
}

// UsageStatus indicates the fidelity of token usage metrics reported by the upstream provider.
type UsageStatus string

const (
	UsageStatusExact       UsageStatus = "exact"
	UsageStatusPartial     UsageStatus = "partial"
	UsageStatusUnavailable UsageStatus = "unavailable"
)

// IsValid reports whether s is one of the supported UsageStatus values.
func (s UsageStatus) IsValid() bool {
	switch s {
	case UsageStatusExact, UsageStatusPartial, UsageStatusUnavailable:
		return true
	default:
		return false
	}
}

// UsageOutcome records the execution result of an upstream LLM request.
type UsageOutcome string

const (
	UsageOutcomeCompleted UsageOutcome = "completed"
	UsageOutcomeCancelled UsageOutcome = "cancelled"
	UsageOutcomeError     UsageOutcome = "error"
)

// IsValid reports whether o is one of the supported UsageOutcome values.
func (o UsageOutcome) IsValid() bool {
	switch o {
	case UsageOutcomeCompleted, UsageOutcomeCancelled, UsageOutcomeError:
		return true
	default:
		return false
	}
}

// LLMUsageEvent maps to one append-only ledger entry in `llm_usage_events`.
type LLMUsageEvent struct {
	ID                  string
	CreatedAt           time.Time
	UsageDate           string
	Purpose             UsagePurpose
	SessionID           string
	TriageRunID         string
	CronJobID           string
	ActorType           UsageActorType
	ActorID             string
	ProviderID          string
	ProviderName        string
	ProviderType        string
	WireAPI             string
	ModelID             string
	UncachedInputTokens int64
	CacheReadTokens     int64
	CacheWriteTokens    int64
	OutputTokens        int64
	ReasoningTokens     int64
	TotalTokens         int64
	UsageStatus         UsageStatus
	Outcome             UsageOutcome
	StopReason          string
	AffinityHit         bool
	LatencyMS           int64
}

// TokenUsageSummaryFilter specifies the time window and dimension filters for
// TokenUsageRepository.QuerySummary, GetTokenUsageTopSessions, and GetTokenUsageBreakdown.
type TokenUsageSummaryFilter struct {
	From          time.Time
	To            time.Time
	Origin        string // optional: web | mcp | cron | triage
	ProviderID    string
	ModelID       string
	Purpose       UsagePurpose
	SessionID     string
	TriageRunID   string
	CronJobID     string
	RetentionDays int
}

// TokenUsageTotals holds aggregated KPI metrics and coverage counters.
type TokenUsageTotals struct {
	Requests             int64
	ExactUsageRequests   int64
	PartialUsageRequests int64
	UnavailableRequests  int64
	CacheHitRequests     int64
	ErrorRequests        int64
	UncachedInputTokens  int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	TotalInputTokens     int64
	OutputTokens         int64
	ReasoningTokens      int64
	TotalTokens          int64
	CacheHitRate         float64
	TotalLatencyMS       int64
	AvgLatencyMS         int64
}

// TokenUsageSeriesPoint represents one hourly or daily bucket in a usage trend series.
type TokenUsageSeriesPoint struct {
	Bucket              string
	Requests            int64
	UncachedInputTokens int64
	CacheReadTokens     int64
	CacheWriteTokens    int64
	TotalInputTokens    int64
	OutputTokens        int64
	ReasoningTokens     int64
	TotalTokens         int64
	CacheHitRate        float64
}

// TokenUsagePurposeBreakdown aggregates token usage metrics for a single UsagePurpose.
type TokenUsagePurposeBreakdown struct {
	Purpose              UsagePurpose
	Requests             int64
	ExactUsageRequests   int64
	PartialUsageRequests int64
	UnavailableRequests  int64
	CacheHitRequests     int64
	ErrorRequests        int64
	UncachedInputTokens  int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	TotalInputTokens     int64
	OutputTokens         int64
	ReasoningTokens      int64
	TotalTokens          int64
	CacheHitRate         float64
	AvgLatencyMS         int64
}

// TokenUsageProviderModelBreakdown aggregates token usage metrics for a (ProviderID, ModelID) pair.
type TokenUsageProviderModelBreakdown struct {
	ProviderID           string
	ProviderName         string
	ProviderType         string
	ModelID              string
	Requests             int64
	ExactUsageRequests   int64
	PartialUsageRequests int64
	UnavailableRequests  int64
	CacheHitRequests     int64
	ErrorRequests        int64
	UncachedInputTokens  int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	TotalInputTokens     int64
	OutputTokens         int64
	ReasoningTokens      int64
	TotalTokens          int64
	CacheHitRate         float64
	AvgLatencyMS         int64
}

// TokenUsageTopSession summarizes a top-consuming session in the queried window.
type TokenUsageTopSession struct {
	SessionID           string
	Title               string
	Origin              string
	SessionDeleted      bool
	Requests            int64
	UncachedInputTokens int64
	CacheReadTokens     int64
	CacheWriteTokens    int64
	TotalInputTokens    int64
	OutputTokens        int64
	ReasoningTokens     int64
	TotalTokens         int64
	CacheHitRate        float64
	LastActivityAt      time.Time
}

// TokenUsageSummary is the composite result returned by TokenUsageRepository.QuerySummary.
type TokenUsageSummary struct {
	From               time.Time
	To                 time.Time
	Granularity        string // "hour" | "day"
	Source             string // "events" | "daily_rollup"
	TopSessionsPartial bool
	Totals             TokenUsageTotals
	Series             []TokenUsageSeriesPoint
	ByPurpose          []TokenUsagePurposeBreakdown
	ByProviderModel    []TokenUsageProviderModelBreakdown
	TopSessions        []TokenUsageTopSession
}

// TokenUsageEventFilter specifies filtering and pagination for TokenUsageRepository.ListEvents.
type TokenUsageEventFilter struct {
	From        *time.Time
	To          *time.Time
	ProviderID  string
	ModelID     string
	Purpose     UsagePurpose
	SessionID   string
	TriageRunID string
	CronJobID   string
	UsageStatus UsageStatus
	Outcome     UsageOutcome
	Limit       int
	Offset      int
}

// TokenUsageEventPage holds one page of append-only usage events and total match count.
type TokenUsageEventPage struct {
	Items  []*LLMUsageEvent
	Total  int
	Limit  int
	Offset int
}

// SessionTokenUsageBreakdown summarizes direct-branch vs subagent token consumption
// and dimension breakdowns for a single session (isolated from fork ancestors).
type SessionTokenUsageBreakdown struct {
	TotalRequests        int64
	ExactUsageRequests   int64
	PartialUsageRequests int64
	UnavailableRequests  int64
	CacheHitRequests     int64
	ErrorRequests        int64
	UncachedInputTokens  int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	TotalInputTokens     int64
	OutputTokens         int64
	ReasoningTokens      int64
	TotalTokens          int64
	CacheHitRate         float64
	DirectBranchTokens   int64
	SubagentTokens       int64
	ByPurpose            []TokenUsagePurposeBreakdown
	ByModel              []TokenUsageProviderModelBreakdown
	LedgerBacked         bool
}

// Supported groupBy dimensions for TokenUsageRepository.GetTokenUsageBreakdown.
const (
	TokenUsageBreakdownGroupProviderModel = "provider_model"
	TokenUsageBreakdownGroupAttribution   = "attribution"
)

// TokenUsageBreakdownItem holds aggregated token usage metrics for a single
// breakdown bucket ("provider_model" or "attribution").
type TokenUsageBreakdownItem struct {
	GroupKey            string
	ProviderID          string
	ProviderName        string
	ProviderType        string
	ModelID             string
	Attribution         string
	UncachedInputTokens int64
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	ReasoningTokens     int64
	TotalTokens         int64
	CallCount           int64
	ErrorCount          int64
	CacheHitRatio       float64
	AvgLatencyMS        int64
}

// Canonical enum values for tool_usage_events and tool_usage_daily.
const (
	ToolUsageOriginWeb    = "web"
	ToolUsageOriginMCP    = "mcp"
	ToolUsageOriginCron   = "cron"
	ToolUsageOriginTriage = "triage"

	ToolCategoryExec       = "exec"
	ToolCategoryLogInspect = "log_inspect"
	ToolCategorySkill      = "skill"
	ToolCategorySubagent   = "subagent"
	ToolCategoryMCP        = "mcp"
	ToolCategoryOther      = "other"

	ToolGuardTierNone = "none"
	ToolGuardTierL1   = "l1"
	ToolGuardTierL2   = "l2"
	ToolGuardTierL3   = "l3"

	ToolDecisionDirect    = "direct"
	ToolDecisionAutoAllow = "auto_allow"
	ToolDecisionApproved  = "approved"
	ToolDecisionRejected  = "rejected"
	ToolDecisionExpired   = "expired"
	ToolDecisionBlocked   = "blocked"

	ToolStatusOK       = "ok"
	ToolStatusError    = "error"
	ToolStatusTimeout  = "timeout"
	ToolStatusCanceled = "canceled"
	ToolStatusBlocked  = "blocked"

	ToolErrorCodeExitNonZero      = "exit_nonzero"
	ToolErrorCodeExecTimeout      = "exec_timeout"
	ToolErrorCodeTimeout          = "timeout"
	ToolErrorCodeAgentOffline     = "agent_offline"
	ToolErrorCodeBlockedL1        = "blocked_l1"
	ToolErrorCodeBlockedL2        = "blocked_l2"
	ToolErrorCodeBlockedL3        = "blocked_l3"
	ToolErrorCodeApprovalRejected = "approval_rejected"
	ToolErrorCodeApprovalExpired  = "approval_expired"
	ToolErrorCodeCanceled         = "canceled"
	ToolErrorCodeToolInternal     = "tool_internal_error"
	ToolErrorCodeInvalidInput     = "invalid_input"
	ToolErrorCodePermissionDenied = "permission_denied"
	ToolErrorCodeNotFound         = "not_found"
	ToolErrorCodeUnknown          = "unknown_error"
)

// IsValidToolUsageOrigin reports whether v is a valid tool/token analytics origin.
func IsValidToolUsageOrigin(v string) bool {
	switch v {
	case ToolUsageOriginWeb, ToolUsageOriginMCP, ToolUsageOriginCron, ToolUsageOriginTriage:
		return true
	default:
		return false
	}
}

// IsValidToolCategory reports whether v is a valid tool_category value.
func IsValidToolCategory(v string) bool {
	switch v {
	case ToolCategoryExec,
		ToolCategoryLogInspect,
		ToolCategorySkill,
		ToolCategorySubagent,
		ToolCategoryMCP,
		ToolCategoryOther:
		return true
	default:
		return false
	}
}

// ToolUsageEvent maps to one append-only metadata entry in `tool_usage_events`.
// Strictly free of raw command arguments, environment variables, or stdout/stderr.
type ToolUsageEvent struct {
	ID             int64
	OccurredAt     int64  // Unix timestamp in milliseconds (UTC); <=0 defaults to now
	DayUTC         string // 'YYYY-MM-DD' (UTC); derived from OccurredAt if empty
	SessionID      string
	NodeID         string
	Origin         string // web | mcp | cron | triage
	ToolCategory   string // exec | log_inspect | skill | subagent | mcp | other
	ToolName       string
	CommandKey     string // normalized L3 AST fingerprint (exec only)
	GuardTier      string // none | l1 | l2 | l3
	Decision       string // direct | auto_allow | approved | rejected | expired | blocked
	Status         string // ok | error | timeout | canceled | blocked
	ErrorCode      string // fixed enum whitelist
	ExitCode       *int   // nullable, exec only
	DurationMS     int64  // saturated >= 0
	ApprovalWaitMS int64  // saturated >= 0
}

// ToolUsageDailyRow maps to one pre-aggregated row in `tool_usage_daily`.
type ToolUsageDailyRow struct {
	DayUTC              string
	Origin              string
	ToolCategory        string
	ToolName            string
	CommandKey          string
	NodeID              string
	Decision            string
	Status              string
	CallCount           int64
	ErrorCount          int64
	TotalDurationMS     int64
	MaxDurationMS       int64
	TotalApprovalWaitMS int64
	ApprovalWaitCount   int64
}

// ToolUsageFilter specifies optional day range and dimension filters for tool usage queries.
type ToolUsageFilter struct {
	FromDay      string // 'YYYY-MM-DD' UTC (inclusive); optional
	ToDay        string // 'YYYY-MM-DD' UTC (inclusive); optional
	Origin       string // optional: web | mcp | cron | triage
	NodeID       string // optional
	ToolCategory string // optional: exec | log_inspect | skill | subagent | mcp | other
}

// ToolUsageSummary holds high-level KPI metrics returned by GetToolUsageSummary.
type ToolUsageSummary struct {
	TotalCalls             int64
	OKCalls                int64
	ErrorCalls             int64
	SuccessRate            float64
	ExecCalls              int64
	AutoAllowCount         int64
	AutoAllowRate          float64
	GuardInterventionCount int64
	GuardInterventionRate  float64
	AvgDurationMS          int64
	P95DurationMS          *int64 // nil when detail window is empty or partially pruned
	AvgApprovalWaitMS      int64
}

// ToolUsageDailyPoint holds daily call and error counts for one (day_utc, tool_category) bucket.
type ToolUsageDailyPoint struct {
	DayUTC       string
	ToolCategory string
	CallCount    int64
	ErrorCount   int64
}

// ToolGuardFunnel holds Shell Guard decision counts for tool_category='exec'.
type ToolGuardFunnel struct {
	AutoAllow int64
	Approved  int64
	Rejected  int64
	Expired   int64
	Blocked   int64
}

// ToolTopCommand holds aggregated metrics for one normalized command_key.
type ToolTopCommand struct {
	CommandKey    string
	CallCount     int64
	OKCount       int64
	ErrorCount    int64
	SuccessRate   float64
	ApprovalCount int64
	ApprovalRate  float64
	AvgDurationMS int64
}

// ToolTopError holds aggregated failure/timeout counts for one (tool_name, command_key, error_code) tuple.
type ToolTopError struct {
	ToolCategory string
	ToolName     string
	CommandKey   string
	ErrorCode    string
	Count        int64
}

// ToolTopNode holds aggregated tool/command usage metrics per node with node name enrichment.
type ToolTopNode struct {
	NodeID        string
	NodeName      string
	NodeDeleted   bool
	CallCount     int64
	ErrorCount    int64
	ErrorRate     float64
	AvgDurationMS int64
}
