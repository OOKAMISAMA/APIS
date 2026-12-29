package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// SessionDiagnosticsCacheContextDTO exposes prompt cache efficiency, affinity
// epoch, rollup status, and frozen L0 capability flags for the diagnostics drawer.
type SessionDiagnosticsCacheContextDTO struct {
	PromptFrozen             bool                    `json:"prompt_frozen"`
	AffinityEpoch            int                     `json:"affinity_epoch"`
	RollupActive             bool                    `json:"rollup_active"`
	RollupAnchorMessageID    string                  `json:"rollup_anchor_message_id,omitempty"`
	RollupCutoffMessageID    string                  `json:"rollup_cutoff_message_id,omitempty"`
	SkillsToolEnabled        bool                    `json:"skills_tool_enabled"`
	SubagentToolEnabled      bool                    `json:"subagent_tool_enabled"`
	LogInspectToolEnabled    bool                    `json:"log_inspect_tool_enabled"`
	KnownNodeCount           int                     `json:"known_node_count"`
	LogAttachmentsCount      int                     `json:"log_attachments_count"`
	LogAttachmentsTotalBytes int64                   `json:"log_attachments_total_bytes"`
	LogInspectCallsCount     int                     `json:"log_inspect_calls_count"`
	Requests                 int                     `json:"requests"`
	CacheHitRequests      int                     `json:"cache_hit_requests"`
	TotalInputTokens      int64                   `json:"total_input_tokens"`
	TotalCacheReadTokens  int64                   `json:"total_cache_read_tokens"`
	TotalCacheWriteTokens int64                   `json:"total_cache_write_tokens"`
	TotalOutputTokens     int64                   `json:"total_output_tokens"`
	TotalPromptTokens     int64                   `json:"total_prompt_tokens"`
	CacheHitRate          float64                 `json:"cache_hit_rate"`
	LastHitRate           float64                 `json:"last_hit_rate"`
	LastContextTokens     int                     `json:"last_context_tokens"`
	RollupCount           int                     `json:"rollup_count"`
	WarmingCount          int                     `json:"warming_count"`
	LastProviderType      string                  `json:"last_provider_type,omitempty"`
	LastModelID           string                  `json:"last_model_id,omitempty"`
	CacheStats            store.SessionCacheStats `json:"cache_stats"`
}

// SessionDiagnosticsSlowCommandDTO describes one entry in the Top 10 slowest commands list.
type SessionDiagnosticsSlowCommandDTO struct {
	ID              string            `json:"id"`
	NodeID          string            `json:"node_id"`
	OriginalCommand string            `json:"original_command"`
	FinalCommand    string            `json:"final_command"`
	RiskLevel       store.RiskLevel   `json:"risk_level"`
	TriggerType     store.TriggerType `json:"trigger_type"`
	Status          string            `json:"status"`
	ExitCode        *int              `json:"exit_code,omitempty"`
	DurationMS      int64             `json:"duration_ms"`
	CreatedAt       time.Time         `json:"created_at"`
}

// SessionDiagnosticsCommandsDTO summarizes command risk, status, latency, and Top 10 slowest commands.
type SessionDiagnosticsCommandsDTO struct {
	TotalCount      int                                `json:"total_count"`
	L1Count         int                                `json:"l1_count"`
	L2Count         int                                `json:"l2_count"`
	L3Count         int                                `json:"l3_count"`
	ByStatus        map[string]int                     `json:"by_status"`
	FinishedCount   int                                `json:"finished_count"`
	TotalDurationMS int64                              `json:"total_duration_ms"`
	AvgDurationMS   int64                              `json:"avg_duration_ms"`
	P95DurationMS   int64                              `json:"p95_duration_ms"`
	SlowestCommands []SessionDiagnosticsSlowCommandDTO `json:"slowest_commands"`
}

// SessionDiagnosticsSubagentSummaryDTO summarizes one recent subagent triage run.
type SessionDiagnosticsSubagentSummaryDTO struct {
	ID               string                 `json:"id"`
	OriginKind       store.TriageOriginKind `json:"origin_kind"`
	Objective        string                 `json:"objective"`
	Status           store.TriageRunStatus  `json:"status"`
	StepsUsed        int                    `json:"steps_used"`
	MaxSteps         int                    `json:"max_steps"`
	NodeIDs          []string               `json:"node_ids"`
	ModelID          string                 `json:"model_id,omitempty"`
	PromptTokens     int                    `json:"prompt_tokens"`
	CompletionTokens int                    `json:"completion_tokens"`
	CachedTokens     int                    `json:"cached_tokens"`
	DurationMS       int64                  `json:"duration_ms"`
	StartedAt        time.Time              `json:"started_at"`
	FinishedAt       *time.Time             `json:"finished_at,omitempty"`
	CreatedAt        time.Time              `json:"created_at"`
}

// SessionDiagnosticsSubagentsDTO summarizes subagent triage usage for a session.
type SessionDiagnosticsSubagentsDTO struct {
	TotalRuns             int                                    `json:"total_runs"`
	ByStatus              map[string]int                         `json:"by_status"`
	TotalSteps            int                                    `json:"total_steps"`
	TotalDurationMS       int64                                  `json:"total_duration_ms"`
	TotalPromptTokens     int64                                  `json:"total_prompt_tokens"`
	TotalCompletionTokens int64                                  `json:"total_completion_tokens"`
	TotalCachedTokens     int64                                  `json:"total_cached_tokens"`
	CacheHitRate          float64                                `json:"cache_hit_rate"`
	RecentRuns            []SessionDiagnosticsSubagentSummaryDTO `json:"recent_runs"`
}

// SessionForkSummaryDTO represents a direct child fork in a session's lineage graph.
type SessionForkSummaryDTO struct {
	ID                  string    `json:"id"`
	Title               string    `json:"title"`
	ForkedFromMessageID string    `json:"forked_from_message_id"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// SessionDiagnosticsLineageDTO describes parent ancestry and child fork branches.
type SessionDiagnosticsLineageDTO struct {
	HasParent           bool                    `json:"has_parent"`
	ParentExists        bool                    `json:"parent_exists"`
	ParentDeleted       bool                    `json:"parent_deleted"`
	ParentSessionID     string                  `json:"parent_session_id,omitempty"`
	ParentTitle         string                  `json:"parent_title,omitempty"`
	ForkedFromMessageID string                  `json:"forked_from_message_id,omitempty"`
	ForkedFromTitle     string                  `json:"forked_from_title,omitempty"`
	ChildForks          []SessionForkSummaryDTO `json:"child_forks"`
	TotalChildForks     int                     `json:"total_child_forks"`
}

// SessionDiagnosticsTokenUsageDTO exposes ledger-backed per-session token usage
// breakdowns isolated to the queried session branch (without ancestor double-counting).
type SessionDiagnosticsTokenUsageDTO struct {
	TotalRequests        int64                                 `json:"total_requests"`
	ExactUsageRequests   int64                                 `json:"exact_usage_requests"`
	PartialUsageRequests int64                                 `json:"partial_usage_requests"`
	UnavailableRequests  int64                                 `json:"unavailable_requests"`
	CacheHitRequests     int64                                 `json:"cache_hit_requests"`
	ErrorRequests        int64                                 `json:"error_requests"`
	UncachedInputTokens  int64                                 `json:"uncached_input_tokens"`
	CacheReadTokens      int64                                 `json:"cache_read_tokens"`
	CacheWriteTokens     int64                                 `json:"cache_write_tokens"`
	TotalInputTokens     int64                                 `json:"total_input_tokens"`
	OutputTokens         int64                                 `json:"output_tokens"`
	ReasoningTokens      int64                                 `json:"reasoning_tokens"`
	TotalTokens          int64                                 `json:"total_tokens"`
	CacheHitRate         float64                               `json:"cache_hit_rate"`
	DirectBranchTokens   int64                                 `json:"direct_branch_tokens"`
	SubagentTokens       int64                                 `json:"subagent_tokens"`
	ByPurpose            []TokenUsagePurposeBreakdownDTO       `json:"by_purpose"`
	ByModel              []TokenUsageProviderModelBreakdownDTO `json:"by_model"`
	LedgerBacked         bool                                  `json:"ledger_backed"`
}

// SessionDiagnosticsResponse is returned by GET /api/v1/sessions/{id}/diagnostics.
type SessionDiagnosticsResponse struct {
	SessionID       string                            `json:"session_id"`
	Title           string                            `json:"title"`
	CreatedAt       time.Time                         `json:"created_at"`
	UpdatedAt       time.Time                         `json:"updated_at"`
	MessageCount    int                               `json:"message_count"`
	CacheAndContext SessionDiagnosticsCacheContextDTO `json:"cache_and_context"`
	Commands        SessionDiagnosticsCommandsDTO     `json:"commands"`
	Subagents       SessionDiagnosticsSubagentsDTO    `json:"subagents"`
	Lineage         SessionDiagnosticsLineageDTO      `json:"lineage"`
	TokenUsage      SessionDiagnosticsTokenUsageDTO   `json:"token_usage"`
}

func computeRateClamped(numerator, denominator int64) float64 {
	if denominator <= 0 || numerator <= 0 {
		return 0
	}
	rate := float64(numerator) / float64(denominator)
	if rate < 0 {
		return 0
	}
	if rate > 1 {
		return 1
	}
	return rate
}

func toSessionDiagnosticsTokenUsageDTO(b *store.SessionTokenUsageBreakdown) SessionDiagnosticsTokenUsageDTO {
	if b == nil {
		return SessionDiagnosticsTokenUsageDTO{
			ByPurpose: []TokenUsagePurposeBreakdownDTO{},
			ByModel:   []TokenUsageProviderModelBreakdownDTO{},
		}
	}
	totalInput := resolveTotalInputTokens(b.TotalInputTokens, b.UncachedInputTokens, b.CacheReadTokens, b.CacheWriteTokens)
	return SessionDiagnosticsTokenUsageDTO{
		TotalRequests:        b.TotalRequests,
		ExactUsageRequests:   b.ExactUsageRequests,
		PartialUsageRequests: b.PartialUsageRequests,
		UnavailableRequests:  b.UnavailableRequests,
		CacheHitRequests:     b.CacheHitRequests,
		ErrorRequests:        b.ErrorRequests,
		UncachedInputTokens:  b.UncachedInputTokens,
		CacheReadTokens:      b.CacheReadTokens,
		CacheWriteTokens:     b.CacheWriteTokens,
		TotalInputTokens:     totalInput,
		OutputTokens:         b.OutputTokens,
		ReasoningTokens:      b.ReasoningTokens,
		TotalTokens:          b.TotalTokens,
		CacheHitRate:         computeRateClamped(b.CacheReadTokens, totalInput),
		DirectBranchTokens:   b.DirectBranchTokens,
		SubagentTokens:       b.SubagentTokens,
		ByPurpose:            toTokenUsagePurposeBreakdownDTOs(b.ByPurpose),
		ByModel:              toTokenUsageProviderModelBreakdownDTOs(b.ByModel),
		LedgerBacked:         b.LedgerBacked,
	}
}

func toSessionDiagnosticsResponse(diag *store.SessionDiagnostics, breakdown *store.SessionTokenUsageBreakdown) SessionDiagnosticsResponse {
	cc := diag.CacheAndContext
	cacheHitRate := computeRateClamped(cc.CacheStats.TotalCacheReadTokens, cc.TotalPromptTokens)

	cmdByStatus := make(map[string]int, len(diag.Commands.ByStatus))
	for k, v := range diag.Commands.ByStatus {
		cmdByStatus[k] = v
	}
	slowCmds := make([]SessionDiagnosticsSlowCommandDTO, 0, len(diag.Commands.SlowestCommands))
	for _, sc := range diag.Commands.SlowestCommands {
		dur := sc.DurationMS
		if dur < 0 {
			dur = 0
		}
		slowCmds = append(slowCmds, SessionDiagnosticsSlowCommandDTO{
			ID:              sc.ID,
			NodeID:          sc.NodeID,
			OriginalCommand: sc.OriginalCommand,
			FinalCommand:    sc.FinalCommand,
			RiskLevel:       sc.RiskLevel,
			TriggerType:     sc.TriggerType,
			Status:          sc.Status,
			ExitCode:        sc.ExitCode,
			DurationMS:      dur,
			CreatedAt:       sc.CreatedAt,
		})
	}

	subByStatus := make(map[string]int, len(diag.Subagents.ByStatus))
	for k, v := range diag.Subagents.ByStatus {
		subByStatus[k] = v
	}
	recentRuns := make([]SessionDiagnosticsSubagentSummaryDTO, 0, len(diag.Subagents.RecentRuns))
	for _, rr := range diag.Subagents.RecentRuns {
		nodeIDs := rr.NodeIDs
		if nodeIDs == nil {
			nodeIDs = []string{}
		}
		dur := rr.DurationMS
		if dur < 0 {
			dur = 0
		}
		recentRuns = append(recentRuns, SessionDiagnosticsSubagentSummaryDTO{
			ID:               rr.ID,
			OriginKind:       rr.OriginKind,
			Objective:        rr.Objective,
			Status:           rr.Status,
			StepsUsed:        rr.StepsUsed,
			MaxSteps:         rr.MaxSteps,
			NodeIDs:          nodeIDs,
			ModelID:          rr.ModelID,
			PromptTokens:     rr.PromptTokens,
			CompletionTokens: rr.CompletionTokens,
			CachedTokens:     rr.CachedTokens,
			DurationMS:       dur,
			StartedAt:        rr.StartedAt,
			FinishedAt:       rr.FinishedAt,
			CreatedAt:        rr.CreatedAt,
		})
	}

	childForks := make([]SessionForkSummaryDTO, 0, len(diag.Lineage.ChildForks))
	for _, cf := range diag.Lineage.ChildForks {
		childForks = append(childForks, SessionForkSummaryDTO{
			ID:                  cf.ID,
			Title:               cf.Title,
			ForkedFromMessageID: cf.ForkedFromMessageID,
			CreatedAt:           cf.CreatedAt,
			UpdatedAt:           cf.UpdatedAt,
		})
	}

	return SessionDiagnosticsResponse{
		SessionID:    diag.SessionID,
		Title:        diag.Title,
		CreatedAt:    diag.CreatedAt,
		UpdatedAt:    diag.UpdatedAt,
		MessageCount: diag.MessageCount,
		CacheAndContext: SessionDiagnosticsCacheContextDTO{
			PromptFrozen:             cc.PromptFrozen,
			AffinityEpoch:            cc.AffinityEpoch,
			RollupActive:             cc.RollupActive,
			RollupAnchorMessageID:    cc.RollupAnchorMessageID,
			RollupCutoffMessageID:    cc.RollupCutoffMessageID,
			SkillsToolEnabled:        cc.SkillsToolEnabled,
			SubagentToolEnabled:      cc.SubagentToolEnabled,
			LogInspectToolEnabled:    cc.LogInspectToolEnabled,
			KnownNodeCount:           cc.KnownNodeCount,
			LogAttachmentsCount:      cc.LogAttachmentsCount,
			LogAttachmentsTotalBytes: cc.LogAttachmentsTotalBytes,
			LogInspectCallsCount:     cc.LogInspectCallsCount,
			Requests:                 cc.CacheStats.Requests,
			CacheHitRequests:      cc.CacheStats.CacheHitRequests,
			TotalInputTokens:      cc.CacheStats.TotalInputTokens,
			TotalCacheReadTokens:  cc.CacheStats.TotalCacheReadTokens,
			TotalCacheWriteTokens: cc.CacheStats.TotalCacheWriteTokens,
			TotalOutputTokens:     cc.CacheStats.TotalOutputTokens,
			TotalPromptTokens:     cc.TotalPromptTokens,
			CacheHitRate:          cacheHitRate,
			LastHitRate:           cc.CacheStats.LastHitRate,
			LastContextTokens:     cc.CacheStats.LastContextTokens,
			RollupCount:           cc.CacheStats.RollupCount,
			WarmingCount:          cc.CacheStats.WarmingCount,
			LastProviderType:      cc.CacheStats.LastProviderType,
			LastModelID:           cc.CacheStats.LastModelID,
			CacheStats:            cc.CacheStats,
		},
		Commands: SessionDiagnosticsCommandsDTO{
			TotalCount:      diag.Commands.TotalCount,
			L1Count:         diag.Commands.L1Count,
			L2Count:         diag.Commands.L2Count,
			L3Count:         diag.Commands.L3Count,
			ByStatus:        cmdByStatus,
			FinishedCount:   diag.Commands.FinishedCount,
			TotalDurationMS: diag.Commands.TotalDurationMS,
			AvgDurationMS:   diag.Commands.AvgDurationMS,
			P95DurationMS:   diag.Commands.P95DurationMS,
			SlowestCommands: slowCmds,
		},
		Subagents: SessionDiagnosticsSubagentsDTO{
			TotalRuns:             diag.Subagents.TotalRuns,
			ByStatus:              subByStatus,
			TotalSteps:            diag.Subagents.TotalSteps,
			TotalDurationMS:       diag.Subagents.TotalDurationMS,
			TotalPromptTokens:     diag.Subagents.TotalPromptTokens,
			TotalCompletionTokens: diag.Subagents.TotalCompletionTokens,
			TotalCachedTokens:     diag.Subagents.TotalCachedTokens,
			CacheHitRate:          computeRateClamped(diag.Subagents.TotalCachedTokens, diag.Subagents.TotalPromptTokens),
			RecentRuns:            recentRuns,
		},
		Lineage: SessionDiagnosticsLineageDTO{
			HasParent:           diag.Lineage.HasParent,
			ParentExists:        diag.Lineage.ParentExists,
			ParentDeleted:       diag.Lineage.ParentDeleted,
			ParentSessionID:     diag.Lineage.ParentSessionID,
			ParentTitle:         diag.Lineage.ParentTitle,
			ForkedFromMessageID: diag.Lineage.ForkedFromMessageID,
			ForkedFromTitle:     diag.Lineage.ForkedFromTitle,
			ChildForks:          childForks,
			TotalChildForks:     diag.Lineage.TotalChildForks,
		},
		TokenUsage: toSessionDiagnosticsTokenUsageDTO(breakdown),
	}
}

func (s *Server) handleGetSessionDiagnostics(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.PathValue("id"))
	if sessionID == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "session id is required")
		return
	}

	var (
		diag      *store.SessionDiagnostics
		breakdown *store.SessionTokenUsageBreakdown
	)
	err := s.store.WithReadTx(r.Context(), func(txCtx context.Context) error {
		var txErr error
		diag, txErr = s.store.Sessions().GetSessionDiagnostics(txCtx, sessionID)
		if txErr != nil {
			return txErr
		}
		if s.store.TokenUsage() != nil {
			breakdown, txErr = s.store.TokenUsage().GetSessionBreakdown(txCtx, sessionID)
			if txErr != nil {
				return txErr
			}
		}
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotFound, "session not found")
		case errors.Is(err, store.ErrInvalidInput):
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid session id")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to load session diagnostics")
		}
		return
	}

	writeAPIJSON(w, http.StatusOK, toSessionDiagnosticsResponse(diag, breakdown))
}
