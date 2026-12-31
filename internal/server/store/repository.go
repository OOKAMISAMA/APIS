package store

import (
	"context"
	"time"
)

// Store aggregates all persistence repositories and lifecycle management.
type Store interface {
	Nodes() NodeRepository
	Sessions() SessionRepository
	Messages() MessageRepository
	Attachments() AttachmentRepository
	CommandExecutions() CommandExecutionRepository
	LLMProviders() LLMProviderRepository
	Settings() SettingRepository
	AgentUpgrades() AgentUpgradeRepository
	RevokedTokens() RevokedTokenRepository
	ServiceTokens() ServiceTokenRepository
	ExternalExecutions() ExternalExecutionRepository
	Skills() SkillRepository
	Triage() TriageRepository
	Notifications() NotificationRepository
	CronJobs() CronJobRepository
	TokenUsage() TokenUsageRepository
	TokenUsageAnalytics() TokenUsageAnalyticsRepository
	ToolUsage() ToolUsageRepository
	WithReadTx(ctx context.Context, fn func(ctx context.Context) error) error
	Close() error
}

// NodeRepository manages managed server records and relay topology state.
type NodeRepository interface {
	Create(ctx context.Context, node *Node) error
	GetByID(ctx context.Context, id string) (*Node, error)
	ListByIDs(ctx context.Context, ids []string) ([]*Node, error)
	List(ctx context.Context, filter NodeFilter) ([]*Node, error)
	Update(ctx context.Context, node *Node) error
	UpdateSecretHash(ctx context.Context, id, secretHash string) error
	UpdateHeartbeat(ctx context.Context, id string, status NodeStatus, metricsJSON string, heartbeatAt time.Time) error
	UpdateStatusByRelay(ctx context.Context, relayNodeID string, status NodeStatus) (int64, error)
	Delete(ctx context.Context, id string) error
}

// SessionRepository manages troubleshooting sessions and their active node scopes.
type SessionRepository interface {
	Create(ctx context.Context, session *Session) error
	GetByID(ctx context.Context, id string) (*Session, error)
	List(ctx context.Context) ([]*Session, error)
	ListFiltered(ctx context.Context, filter SessionFilter) ([]*SessionListRow, int, error)
	Search(ctx context.Context, filter SessionSearchFilter) (*SessionSearchPage, error)
	Update(ctx context.Context, session *Session) error
	SetAutoModeUntil(ctx context.Context, id string, until *time.Time, updatedAt time.Time) error
	SetAutoMode(ctx context.Context, id string, until *time.Time, level AutoModeLevel, updatedAt time.Time) error
	ClearAutoModeIfExpired(ctx context.Context, id string, now time.Time) (bool, error)
	ClearAllExpiredAutoModes(ctx context.Context, now time.Time) (int64, error)
	TouchUpdatedAt(ctx context.Context, id string, updatedAt time.Time) error
	UpdateAutoTitle(ctx context.Context, id, title string, updatedAt time.Time) (bool, error)
	ForceUpdateAutoTitle(ctx context.Context, id, expectedTitle string, expectedTitleSource SessionTitleSource, title string, updatedAt time.Time) error
	FreezePromptSnapshot(ctx context.Context, id, snapshot, metaJSON string, updatedAt time.Time) error
	UpdatePromptSnapshotMeta(ctx context.Context, id, metaJSON string, updatedAt time.Time) error
	BumpAffinityEpoch(ctx context.Context, id, cacheStatsJSON string, updatedAt time.Time) (int, error)
	UpdateCacheStats(ctx context.Context, id, cacheStatsJSON string, updatedAt time.Time) error
	UpdateRollupState(ctx context.Context, params RollupStateUpdate) (int, error)
	Delete(ctx context.Context, id string) error
	AddNode(ctx context.Context, sn *SessionNode) error
	RemoveNode(ctx context.Context, sessionID, nodeID string) error
	ListNodes(ctx context.Context, sessionID string) ([]*SessionNode, error)
	ListNodesBySessionIDs(ctx context.Context, sessionIDs []string) (map[string][]*SessionNode, error)
	ListHistoricalNodeIDsBySessionIDs(ctx context.Context, sessionIDs []string) (map[string]SessionNodeHistorySnapshot, error)
	ListIDsByNode(ctx context.Context, nodeID string) ([]string, error)
	ReplaceNodes(ctx context.Context, sessionID string, nodes []*SessionNode) error
	ForkSession(ctx context.Context, params ForkSessionParams) (*ForkSessionResult, error)
	ListChildForks(ctx context.Context, parentSessionID string, limit int) ([]SessionForkSummary, int, error)
	GetSessionDiagnostics(ctx context.Context, sessionID string) (*SessionDiagnostics, error)
}

// MessageRepository manages conversation messages within sessions.
type MessageRepository interface {
	Create(ctx context.Context, msg *Message) error
	GetByID(ctx context.Context, id string) (*Message, error)
	ListBySession(ctx context.Context, sessionID string) ([]*Message, error)
	DeleteBySession(ctx context.Context, sessionID string) error
}

// AttachmentRepository manages session attachment metadata and atomic message bindings.
type AttachmentRepository interface {
	Create(ctx context.Context, att *SessionAttachment) error
	CreateWithQuota(ctx context.Context, att *SessionAttachment, limits AttachmentQuotaLimits) error
	GetByID(ctx context.Context, id string) (*SessionAttachment, error)
	ListBySession(ctx context.Context, sessionID string) ([]*SessionAttachment, error)
	ListByIDs(ctx context.Context, sessionID string, ids []string) ([]*SessionAttachment, error)
	CreateMessageWithAttachments(ctx context.Context, msg *Message, attachmentIDs []string, boundAt time.Time) ([]*SessionAttachment, error)
	DeleteDraft(ctx context.Context, sessionID, id string) (*SessionAttachment, error)
	DeleteDraftByID(ctx context.Context, id string) (bool, error)
	ListExpiredDrafts(ctx context.Context, cutoff time.Time, limit int) ([]*SessionAttachment, error)
	DeleteByIDs(ctx context.Context, ids []string) (int64, error)
	SessionStats(ctx context.Context, sessionID string) (count int, totalBytes int64, err error)
	GlobalTotalBytes(ctx context.Context) (int64, error)
}

// CommandExecutionRepository manages command state transitions and audit queries.
type CommandExecutionRepository interface {
	Create(ctx context.Context, exec *CommandExecution) error
	GetByID(ctx context.Context, id string) (*CommandExecution, error)
	Update(ctx context.Context, exec *CommandExecution) error
	ListBySession(ctx context.Context, sessionID string) ([]*CommandExecution, error)
	ListAudit(ctx context.Context, filter AuditFilter) ([]*CommandExecution, error)
	MarkStaleRunningInterrupted(ctx context.Context, now time.Time) (int64, error)
}

// LLMProviderRepository manages encrypted LLM provider configurations.
type LLMProviderRepository interface {
	Create(ctx context.Context, provider *LLMProvider) error
	GetByID(ctx context.Context, id string) (*LLMProvider, error)
	GetDefault(ctx context.Context) (*LLMProvider, error)
	List(ctx context.Context) ([]*LLMProvider, error)
	Update(ctx context.Context, provider *LLMProvider) error
	UpdateConfig(ctx context.Context, provider *LLMProvider) error
	UpdateConfigAndOAuth(ctx context.Context, params ProviderConfigUpdateParams) error
	UpdateOAuthTokens(ctx context.Context, id, tokensEncrypted, accountID string, expiresAt *time.Time) error
	UpdateOAuthTokensCAS(ctx context.Context, id string, expectedVersion int64, expectedEncrypted, tokensEncrypted, accountID string, expiresAt *time.Time) (int64, error)
	SetDefault(ctx context.Context, id string) error
	Delete(ctx context.Context, id string) error
}

// SettingRepository manages key-value JSON settings.
type SettingRepository interface {
	Get(ctx context.Context, key string) (*Setting, error)
	Set(ctx context.Context, setting *Setting) error
	SetBatch(ctx context.Context, settings []*Setting) error
	List(ctx context.Context) ([]*Setting, error)
	Delete(ctx context.Context, key string) error
}

// AgentUpgradeRepository manages single-node upgrade tasks, batch records,
// atomic state transitions, and upgrade audit queries.
type AgentUpgradeRepository interface {
	CreateBatch(ctx context.Context, batch *AgentUpgradeBatch) error
	CreateBatchWithUpgrades(ctx context.Context, batch *AgentUpgradeBatch, upgrades []*AgentUpgrade) error
	GetBatchByID(ctx context.Context, id string) (*AgentUpgradeBatch, error)
	ListIncompleteBatches(ctx context.Context) ([]*AgentUpgradeBatch, error)
	UpdateBatch(ctx context.Context, batch *AgentUpgradeBatch) error
	Create(ctx context.Context, upg *AgentUpgrade) error
	GetByID(ctx context.Context, id string) (*AgentUpgrade, error)
	GetActiveByNodeID(ctx context.Context, nodeID string) (*AgentUpgrade, error)
	ListActive(ctx context.Context) ([]*AgentUpgrade, error)
	ListByBatch(ctx context.Context, batchID string) ([]*AgentUpgrade, error)
	List(ctx context.Context, filter AgentUpgradeFilter) ([]*AgentUpgrade, int, error)
	Transition(ctx context.Context, id string, mutate func(upg *AgentUpgrade) (changed bool, err error)) (*AgentUpgrade, error)
	UpdateProgress(ctx context.Context, id string, expectedStatus AgentUpgradeStatus, progressPct int) error
}

// RevokedTokenRepository persists logged-out JWT JTIs until expiration so
// revoked tokens remain invalid across server restarts.
type RevokedTokenRepository interface {
	Revoke(ctx context.Context, jti string, expiresAt, revokedAt time.Time) error
	ListActive(ctx context.Context, now time.Time) (map[string]time.Time, error)
	DeleteExpired(ctx context.Context, now time.Time) (int64, error)
}

// ServiceTokenRepository manages zero-trust external Agent Service Tokens.
type ServiceTokenRepository interface {
	Create(ctx context.Context, token *ServiceToken) error
	GetByID(ctx context.Context, id string) (*ServiceToken, error)
	GetByHash(ctx context.Context, tokenHash string) (*ServiceToken, error)
	List(ctx context.Context) ([]*ServiceToken, error)
	Revoke(ctx context.Context, id string, revokedAt time.Time) (int64, error)
	TouchLastUsed(ctx context.Context, id string, usedAt time.Time, ip string) error
	RemoveNodeFromScopes(ctx context.Context, nodeID string) (int64, error)
}

// ExternalExecutionRepository manages external MCP/REST execution audit records
// and atomic approval/execution state transitions.
type ExternalExecutionRepository interface {
	Create(ctx context.Context, exec *ExternalExecution) error
	GetByID(ctx context.Context, id string) (*ExternalExecution, error)
	GetByIdempotencyKey(ctx context.Context, serviceTokenID, idempotencyKey string) (*ExternalExecution, error)
	List(ctx context.Context, filter ExternalExecutionFilter) ([]*ExternalExecution, int, error)
	CountPendingApprovals(ctx context.Context, now time.Time) (int, error)
	TransitionPendingToRunning(
		ctx context.Context,
		id, approvedBy string,
		now time.Time,
		verifyFn func(exec *ExternalExecution, token *ServiceToken) error,
	) (*ExternalExecution, error)
	TransitionPendingToRejected(ctx context.Context, id, reason string, now time.Time) (*ExternalExecution, error)
	TransitionToCanceled(ctx context.Context, id, reason string, now time.Time) (*ExternalExecution, ExternalExecutionStatus, error)
	MarkRunningResult(ctx context.Context, id string, result ExternalExecutionResult) (*ExternalExecution, error)
	ExpirePendingBefore(ctx context.Context, cutoff time.Time) (int64, error)
}

// SkillRepository manages declarative Ops Skills with transactional enablement
// budget enforcement and built-in delete protection.
type SkillRepository interface {
	Create(ctx context.Context, skill *Skill) error
	GetByID(ctx context.Context, id string) (*Skill, error)
	GetBySlug(ctx context.Context, slug string) (*Skill, error)
	List(ctx context.Context, filter SkillFilter) ([]*Skill, error)
	Update(ctx context.Context, skill *Skill) error
	UpdatePartial(ctx context.Context, params SkillUpdateParams) (*Skill, error)
	Import(ctx context.Context, params SkillImportParams) (rec *Skill, overwritten bool, err error)
	ResetBuiltin(ctx context.Context, id string, now time.Time) (*Skill, error)
	SetEnabled(ctx context.Context, id string, enabled bool, updatedAt time.Time) error
	CountEnabled(ctx context.Context) (int, error)
	Delete(ctx context.Context, id string) error
}

// TriageRepository manages autonomous L1 triage runs and their inner read-only
// command execution snapshots with atomic CAS state transitions.
type TriageRepository interface {
	CreateRun(ctx context.Context, run *TriageRun) error
	CreateRunWithIdempotencyWindow(ctx context.Context, run *TriageRun, window time.Duration, now time.Time) error
	GetRunByID(ctx context.Context, id string) (*TriageRun, error)
	GetRunByIdempotencyKey(ctx context.Context, serviceTokenID, idempotencyKey string) (*TriageRun, error)
	ListRuns(ctx context.Context, filter TriageRunFilter) ([]*TriageRun, int, error)
	UpdateRunProgress(ctx context.Context, id string, update TriageRunProgressUpdate) error
	FinishRun(ctx context.Context, id string, params TriageRunFinishParams) (*TriageRun, error)
	SetHandoffSessionID(ctx context.Context, id, handoffSessionID string) error
	HandoffRun(ctx context.Context, params TriageHandoffParams) (*TriageHandoffResult, error)
	MarkOrphanedRunningAsFailed(ctx context.Context, reason string, now time.Time) (int64, error)
	MarkOrphanedRunningAsFailedDetailed(ctx context.Context, reason string, now time.Time, circuitBreakerThreshold int) (int64, []OrphanedCronBreakEvent, error)
	PruneHealthyCronRuns(ctx context.Context, olderThan time.Time, maxKeepPerJob int) (int64, error)

	CreateExecution(ctx context.Context, exec *TriageExecution) error
	GetExecutionByID(ctx context.Context, id string) (*TriageExecution, error)
	ListExecutionsByRun(ctx context.Context, triageRunID string) ([]*TriageExecution, error)
	ListExecutionsForAudit(ctx context.Context, filter TriageExecutionAuditFilter) ([]*TriageExecution, error)
	FinishExecution(ctx context.Context, id string, params TriageExecutionFinishParams) (*TriageExecution, error)
}

// NotificationRepository manages encrypted notification channel configurations and
// sanitized delivery audit logs.
type NotificationRepository interface {
	CreateChannel(ctx context.Context, ch *NotificationChannel) error
	GetChannelByID(ctx context.Context, id string) (*NotificationChannel, error)
	ListChannels(ctx context.Context) ([]*NotificationChannel, error)
	ListEnabledChannelsByEvent(ctx context.Context, eventType string) ([]*NotificationChannel, error)
	UpdateChannel(ctx context.Context, ch *NotificationChannel) error
	SetChannelEnabled(ctx context.Context, id string, enabled bool, updatedAt time.Time) error
	UpdateChannelDeliveryStatus(ctx context.Context, id string, status NotificationDeliveryStatus, deliveredAt time.Time, errMsg string) error
	DeleteChannel(ctx context.Context, id string) error

	CreateDelivery(ctx context.Context, delivery *NotificationDelivery) error
	RecordDeliveryResult(ctx context.Context, delivery *NotificationDelivery) error
	ListDeliveries(ctx context.Context, filter NotificationDeliveryFilter) ([]*NotificationDelivery, int, error)
	PruneDeliveries(ctx context.Context, olderThan time.Time, keepMax int) (int64, error)
}

// CronJobRepository manages scheduled read-only L1 cron triage job definitions and runtime state.
type CronJobRepository interface {
	Create(ctx context.Context, job *CronTriageJob) error
	GetByID(ctx context.Context, id string) (*CronTriageJob, error)
	List(ctx context.Context, enabledOnly bool) ([]*CronTriageJob, error)
	ListDue(ctx context.Context, now time.Time) ([]*CronTriageJob, error)
	Update(ctx context.Context, job *CronTriageJob) error
	SetEnabled(ctx context.Context, id string, enabled bool, nextRunAt *time.Time, resetFailures bool, updatedAt time.Time) (*CronTriageJob, error)
	UpdateRunState(ctx context.Context, id string, state CronJobRunStateUpdate) (*CronTriageJob, error)
	AdvanceNextRun(ctx context.Context, id string, nextRunAt time.Time, updatedAt time.Time) error
	RecordSkippedRun(ctx context.Context, id string, status string, nextRunAt *time.Time, updatedAt time.Time) error
	RecordRunCompleted(ctx context.Context, id, runID, status, severity string, runAt time.Time, nextRunAt *time.Time) error
	RecordRunFailureAndMaybeBreak(ctx context.Context, id, runID, errMsg string, runAt time.Time, nextRunAt *time.Time, threshold int) (consecutiveFailures int, tripped bool, err error)
	RecordRunCanceled(ctx context.Context, id, runID string, runAt time.Time) error
	DisableJobWithError(ctx context.Context, id, status, errCode string, updatedAt time.Time) error
	Delete(ctx context.Context, id string) error
}

// TokenUsageRepository manages the append-only LLM token usage ledger
// (`llm_usage_events`) and its daily materialized rollup (`llm_usage_daily`).
type TokenUsageRepository interface {
	RecordBatch(ctx context.Context, events []*LLMUsageEvent) error
	QuerySummary(ctx context.Context, filter TokenUsageSummaryFilter) (*TokenUsageSummary, error)
	ListEvents(ctx context.Context, filter TokenUsageEventFilter) (*TokenUsageEventPage, error)
	GetSessionBreakdown(ctx context.Context, sessionID string) (*SessionTokenUsageBreakdown, error)
	PurgeEventsBefore(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error)
}

// TokenUsageAnalyticsRepository extends TokenUsageRepository with v1.14.0
// analytics aggregation queries (TopSessions and Breakdown) without breaking
// existing TokenUsageRepository mocks or implementations.
type TokenUsageAnalyticsRepository interface {
	TokenUsageRepository
	GetTokenUsageTopSessions(ctx context.Context, filter TokenUsageSummaryFilter, limit int) ([]TokenUsageTopSession, error)
	GetTokenUsageBreakdown(ctx context.Context, filter TokenUsageSummaryFilter, groupBy string) ([]TokenUsageBreakdownItem, error)
}

// ToolUsageRepository manages the append-only tool & command usage ledger
// (`tool_usage_events`) and its daily materialized rollup (`tool_usage_daily`).
type ToolUsageRepository interface {
	RecordToolUsageBatch(ctx context.Context, events []ToolUsageEvent) error
	PruneToolUsageEvents(ctx context.Context, cutoffUnixMs int64, batchLimit int) (int64, error)
	GetToolUsageSummary(ctx context.Context, filter ToolUsageFilter) (*ToolUsageSummary, error)
	GetToolUsageDaily(ctx context.Context, filter ToolUsageFilter) ([]ToolUsageDailyPoint, error)
	GetToolGuardFunnel(ctx context.Context, filter ToolUsageFilter) (*ToolGuardFunnel, error)
	GetToolTopCommands(ctx context.Context, filter ToolUsageFilter, limit int) ([]ToolTopCommand, error)
	GetToolTopErrors(ctx context.Context, filter ToolUsageFilter, limit int) ([]ToolTopError, error)
	GetToolTopNodes(ctx context.Context, filter ToolUsageFilter, limit int) ([]ToolTopNode, error)
}
