package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	diagnosticsSlowestCommandsLimit = 10
	diagnosticsRecentSubagentsLimit = 20
	diagnosticsChildForksLimit      = 20
)

type diagnosticsPromptSnapshotMeta struct {
	KnownNodes            map[string]string `json:"known_nodes"`
	SkillsToolEnabled     bool              `json:"skills_tool_enabled"`
	SubagentToolEnabled   bool              `json:"subagent_tool_enabled"`
	LogInspectToolEnabled bool              `json:"log_inspect_tool_enabled"`
	RollupCutoffMessageID string            `json:"rollup_cutoff_message_id"`
}

const diagnosticsInspectLogToolName = "inspect_log_attachment"

type diagnosticsToolCallMeta struct {
	Name     string `json:"name"`
	ToolName string `json:"tool_name"`
}

type diagnosticsBlocksEnvelope struct {
	Blocks []struct {
		Type     string `json:"type"`
		ToolName string `json:"tool_name"`
	} `json:"blocks"`
}

func parseDiagnosticsPromptMeta(raw string) diagnosticsPromptSnapshotMeta {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return diagnosticsPromptSnapshotMeta{}
	}
	var meta diagnosticsPromptSnapshotMeta
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return diagnosticsPromptSnapshotMeta{}
	}
	return meta
}

func isFinishedCommandStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	if s == "" || IsRunningExecutionStatus(s) {
		return false
	}
	switch s {
	case "pending_approval", "rejected", "blocked":
		return false
	default:
		return true
	}
}

func computeNearestRankP95(sortedAsc []int64) int64 {
	n := len(sortedAsc)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(0.95*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sortedAsc[idx]
}

// GetSessionDiagnostics aggregates session metadata, cache/context health,
// command execution statistics & Top 10 slowest commands, subagent triage run
// statistics & recent 20 runs, and fork lineage inside a single read-only
// SQLite snapshot transaction (zero writes).
func (r *sqliteSessionRepo) GetSessionDiagnostics(ctx context.Context, sessionID string) (*SessionDiagnostics, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("get session diagnostics: %w", ErrInvalidInput)
	}

	var diag *SessionDiagnostics
	err := r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)

		// 1. Session base metadata, cache stats, snapshot meta, rollup state.
		row := q.QueryRowContext(
			txCtx,
			`SELECT `+sessionSelectColumns+` FROM sessions WHERE id = ?`,
			sessionID,
		)
		sess, err := scanSession(row)
		if err != nil {
			return mapSQLiteErr("get session diagnostics: load session", err)
		}

		var messageCount int
		if err := q.QueryRowContext(
			txCtx,
			`SELECT COUNT(1) FROM messages WHERE session_id = ?`,
			sessionID,
		).Scan(&messageCount); err != nil {
			return fmt.Errorf("get session diagnostics: count messages: %w", err)
		}

		cacheStats := ParseSessionCacheStats(sess.CacheStatsJSON)
		totalPromptTokens := cacheStats.TotalInputTokens + cacheStats.TotalCacheReadTokens + cacheStats.TotalCacheWriteTokens
		avgHitRate := 0.0
		if totalPromptTokens > 0 {
			avgHitRate = float64(cacheStats.TotalCacheReadTokens) / float64(totalPromptTokens)
			cacheStats.AvgHitRate = avgHitRate
		}

		var (
			logAttCount      int
			logAttTotalBytes int64
		)
		if err := q.QueryRowContext(
			txCtx,
			`SELECT COUNT(1), COALESCE(SUM(size_bytes), 0)
			FROM session_attachments
			WHERE session_id = ? AND kind = ?`,
			sessionID,
			string(AttachmentKindTextLog),
		).Scan(&logAttCount, &logAttTotalBytes); err != nil {
			return fmt.Errorf("get session diagnostics: aggregate log attachments: %w", err)
		}

		logInspectCallsCount, err := countSessionLogInspectCalls(txCtx, q, sessionID)
		if err != nil {
			return err
		}

		promptMeta := parseDiagnosticsPromptMeta(sess.PromptSnapshotMetaJSON)
		cacheAndContext := SessionDiagnosticsCacheContext{
			PromptFrozen:             strings.TrimSpace(sess.SystemPromptSnapshot) != "",
			PromptSnapshotMetaJSON:   defaultIfEmpty(sess.PromptSnapshotMetaJSON, "{}"),
			AffinityEpoch:            sess.AffinityEpoch,
			RollupActive:             strings.TrimSpace(sess.RollupAnchorMessageID) != "" || strings.TrimSpace(sess.RollupSummaryText) != "",
			RollupAnchorMessageID:    sess.RollupAnchorMessageID,
			RollupCutoffMessageID:    promptMeta.RollupCutoffMessageID,
			SkillsToolEnabled:        promptMeta.SkillsToolEnabled,
			SubagentToolEnabled:      promptMeta.SubagentToolEnabled,
			LogInspectToolEnabled:    promptMeta.LogInspectToolEnabled,
			KnownNodeCount:           len(promptMeta.KnownNodes),
			LogAttachmentsCount:      logAttCount,
			LogAttachmentsTotalBytes: logAttTotalBytes,
			LogInspectCallsCount:     logInspectCallsCount,
			CacheStats:               cacheStats,
			TotalPromptTokens:        totalPromptTokens,
			AvgHitRate:               avgHitRate,
		}

		// 2. Command executions aggregation & Top 10 slowest commands.
		commands, err := aggregateSessionCommands(txCtx, q, sessionID)
		if err != nil {
			return err
		}

		// 3. Subagent triage runs aggregation & recent 20 runs.
		subagents, err := aggregateSessionSubagents(txCtx, q, sessionID)
		if err != nil {
			return err
		}

		// 4. Fork lineage: parent state (active / deleted / none) + recent 20 child forks.
		lineage, err := r.loadSessionLineage(txCtx, q, sess)
		if err != nil {
			return err
		}

		diag = &SessionDiagnostics{
			SessionID:       sess.ID,
			Title:           sess.Title,
			CreatedAt:       sess.CreatedAt,
			UpdatedAt:       sess.UpdatedAt,
			MessageCount:    messageCount,
			CacheAndContext: cacheAndContext,
			Commands:        commands,
			Subagents:       subagents,
			Lineage:         lineage,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return diag, nil
}

func countSessionLogInspectCalls(ctx context.Context, q dbQueryer, sessionID string) (int, error) {
	rows, err := q.QueryContext(
		ctx,
		`SELECT tool_calls_json, blocks_json
		FROM messages
		WHERE session_id = ? AND role = ?`,
		sessionID,
		string(RoleTool),
	)
	if err != nil {
		return 0, fmt.Errorf("get session diagnostics: query tool messages: %w", err)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var (
			toolCallsJSON string
			blocksJSON    string
		)
		if scanErr := rows.Scan(&toolCallsJSON, &blocksJSON); scanErr != nil {
			return 0, fmt.Errorf("get session diagnostics: scan tool message: %w", scanErr)
		}
		if isLogInspectToolMessage(toolCallsJSON, blocksJSON) {
			count++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("get session diagnostics: iterate tool messages: %w", err)
	}
	return count, nil
}

func isLogInspectToolMessage(toolCallsJSON, blocksJSON string) bool {
	if trimmed := strings.TrimSpace(toolCallsJSON); trimmed != "" && trimmed != "[]" && trimmed != "{}" {
		var meta diagnosticsToolCallMeta
		if err := json.Unmarshal([]byte(trimmed), &meta); err == nil {
			if meta.Name == diagnosticsInspectLogToolName || meta.ToolName == diagnosticsInspectLogToolName {
				return true
			}
		}
	}
	if trimmed := strings.TrimSpace(blocksJSON); trimmed != "" {
		var env diagnosticsBlocksEnvelope
		if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
			for _, blk := range env.Blocks {
				if blk.Type == "tool_result" && blk.ToolName == diagnosticsInspectLogToolName {
					return true
				}
			}
		}
	}
	return false
}

func aggregateSessionCommands(ctx context.Context, q dbQueryer, sessionID string) (SessionDiagnosticsCommands, error) {
	out := SessionDiagnosticsCommands{
		ByStatus:        make(map[string]int),
		SlowestCommands: make([]SessionDiagnosticsSlowCommand, 0),
	}

	rows, err := q.QueryContext(
		ctx,
		`SELECT risk_level, status, duration_ms
		FROM command_executions
		WHERE session_id = ?`,
		sessionID,
	)
	if err != nil {
		return out, fmt.Errorf("get session diagnostics: query command executions: %w", err)
	}
	var finishedDurations []int64
	for rows.Next() {
		var (
			riskLevel  string
			status     string
			durationMS int64
		)
		if scanErr := rows.Scan(&riskLevel, &status, &durationMS); scanErr != nil {
			_ = rows.Close()
			return out, fmt.Errorf("get session diagnostics: scan command execution stats: %w", scanErr)
		}
		out.TotalCount++
		switch RiskLevel(riskLevel) {
		case RiskLevelL1:
			out.L1Count++
		case RiskLevelL2:
			out.L2Count++
		case RiskLevelL3:
			out.L3Count++
		}
		out.ByStatus[status]++
		if isFinishedCommandStatus(status) {
			if durationMS < 0 {
				durationMS = 0
			}
			finishedDurations = append(finishedDurations, durationMS)
			out.TotalDurationMS += durationMS
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return out, fmt.Errorf("get session diagnostics: iterate command execution stats: %w", err)
	}
	if err := rows.Close(); err != nil {
		return out, fmt.Errorf("get session diagnostics: close command execution stats rows: %w", err)
	}

	if n := len(finishedDurations); n > 0 {
		slices.Sort(finishedDurations)
		out.FinishedCount = n
		out.AvgDurationMS = int64(math.Round(float64(out.TotalDurationMS) / float64(n)))
		out.P95DurationMS = computeNearestRankP95(finishedDurations)
	}

	if out.TotalCount == 0 {
		return out, nil
	}

	slowRows, err := q.QueryContext(
		ctx,
		`SELECT id, node_id, original_command, final_command,
			risk_level, trigger_type, status, exit_code, duration_ms, created_at
		FROM command_executions
		WHERE session_id = ?
		ORDER BY duration_ms DESC, created_at DESC, id DESC
		LIMIT ?`,
		sessionID,
		diagnosticsSlowestCommandsLimit,
	)
	if err != nil {
		return out, fmt.Errorf("get session diagnostics: query slowest commands: %w", err)
	}
	defer slowRows.Close()

	for slowRows.Next() {
		var (
			item        SessionDiagnosticsSlowCommand
			riskLevel   string
			triggerType string
			exitCode    sql.NullInt64
			createdMS   int64
		)
		if scanErr := slowRows.Scan(
			&item.ID,
			&item.NodeID,
			&item.OriginalCommand,
			&item.FinalCommand,
			&riskLevel,
			&triggerType,
			&item.Status,
			&exitCode,
			&item.DurationMS,
			&createdMS,
		); scanErr != nil {
			return out, fmt.Errorf("get session diagnostics: scan slowest command: %w", scanErr)
		}
		item.RiskLevel = RiskLevel(riskLevel)
		item.TriggerType = TriggerType(triggerType)
		item.ExitCode = nullableIntFromSQL(exitCode)
		item.CreatedAt = time.UnixMilli(createdMS).UTC()
		out.SlowestCommands = append(out.SlowestCommands, item)
	}
	if err := slowRows.Err(); err != nil {
		return out, fmt.Errorf("get session diagnostics: iterate slowest commands: %w", err)
	}

	return out, nil
}

func aggregateSessionSubagents(ctx context.Context, q dbQueryer, sessionID string) (SessionDiagnosticsSubagents, error) {
	out := SessionDiagnosticsSubagents{
		ByStatus:   make(map[string]int),
		RecentRuns: make([]SessionDiagnosticsSubagentSummary, 0),
	}

	if err := q.QueryRowContext(
		ctx,
		`SELECT
			COUNT(1),
			COALESCE(SUM(steps_used), 0),
			COALESCE(SUM(duration_ms), 0),
			COALESCE(SUM(prompt_tokens), 0),
			COALESCE(SUM(completion_tokens), 0),
			COALESCE(SUM(cached_tokens), 0)
		FROM triage_runs
		WHERE parent_session_id = ?`,
		sessionID,
	).Scan(
		&out.TotalRuns,
		&out.TotalSteps,
		&out.TotalDurationMS,
		&out.TotalPromptTokens,
		&out.TotalCompletionTokens,
		&out.TotalCachedTokens,
	); err != nil {
		return out, fmt.Errorf("get session diagnostics: aggregate triage runs: %w", err)
	}

	if out.TotalRuns == 0 {
		return out, nil
	}

	statusRows, err := q.QueryContext(
		ctx,
		`SELECT status, COUNT(1)
		FROM triage_runs
		WHERE parent_session_id = ?
		GROUP BY status`,
		sessionID,
	)
	if err != nil {
		return out, fmt.Errorf("get session diagnostics: query triage run statuses: %w", err)
	}
	for statusRows.Next() {
		var (
			status string
			cnt    int
		)
		if scanErr := statusRows.Scan(&status, &cnt); scanErr != nil {
			_ = statusRows.Close()
			return out, fmt.Errorf("get session diagnostics: scan triage run status: %w", scanErr)
		}
		out.ByStatus[status] = cnt
	}
	if err := statusRows.Err(); err != nil {
		_ = statusRows.Close()
		return out, fmt.Errorf("get session diagnostics: iterate triage run statuses: %w", err)
	}
	if err := statusRows.Close(); err != nil {
		return out, fmt.Errorf("get session diagnostics: close triage run status rows: %w", err)
	}

	recentRows, err := q.QueryContext(
		ctx,
		`SELECT
			id, origin_kind, objective, status, steps_used, max_steps,
			node_ids_json, model_id, prompt_tokens, completion_tokens, cached_tokens,
			duration_ms, started_at, finished_at, created_at
		FROM triage_runs
		WHERE parent_session_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?`,
		sessionID,
		diagnosticsRecentSubagentsLimit,
	)
	if err != nil {
		return out, fmt.Errorf("get session diagnostics: query recent triage runs: %w", err)
	}
	defer recentRows.Close()

	for recentRows.Next() {
		var (
			item        SessionDiagnosticsSubagentSummary
			originKind  string
			status      string
			nodeIDsJSON string
			startedMS   int64
			finishedMS  sql.NullInt64
			createdMS   int64
		)
		if scanErr := recentRows.Scan(
			&item.ID,
			&originKind,
			&item.Objective,
			&status,
			&item.StepsUsed,
			&item.MaxSteps,
			&nodeIDsJSON,
			&item.ModelID,
			&item.PromptTokens,
			&item.CompletionTokens,
			&item.CachedTokens,
			&item.DurationMS,
			&startedMS,
			&finishedMS,
			&createdMS,
		); scanErr != nil {
			return out, fmt.Errorf("get session diagnostics: scan recent triage run: %w", scanErr)
		}
		item.OriginKind = TriageOriginKind(originKind)
		item.Status = TriageRunStatus(status)
		item.NodeIDs = decodeStringSliceJSON(nodeIDsJSON)
		item.StartedAt = time.UnixMilli(startedMS).UTC()
		item.FinishedAt = nullableTimeFromSQL(finishedMS)
		item.CreatedAt = time.UnixMilli(createdMS).UTC()
		out.RecentRuns = append(out.RecentRuns, item)
	}
	if err := recentRows.Err(); err != nil {
		return out, fmt.Errorf("get session diagnostics: iterate recent triage runs: %w", err)
	}

	return out, nil
}

func (r *sqliteSessionRepo) loadSessionLineage(ctx context.Context, q dbQueryer, sess *Session) (SessionDiagnosticsLineage, error) {
	lineage := SessionDiagnosticsLineage{
		ForkedFromMessageID: sess.ForkedFromMessageID,
		ForkedFromTitle:     sess.ForkedFromTitle,
		ChildForks:          make([]SessionForkSummary, 0),
	}

	parentID := strings.TrimSpace(sess.ForkedFromSessionID)
	if parentID != "" {
		lineage.HasParent = true
		var liveParentTitle string
		err := q.QueryRowContext(
			ctx,
			`SELECT title FROM sessions WHERE id = ?`,
			parentID,
		).Scan(&liveParentTitle)
		if err == nil {
			lineage.ParentExists = true
			lineage.ParentSessionID = parentID
			lineage.ParentTitle = liveParentTitle
		} else if errors.Is(err, sql.ErrNoRows) {
			lineage.ParentDeleted = true
			lineage.ParentTitle = sess.ForkedFromTitle
		} else {
			return lineage, fmt.Errorf("get session diagnostics: check parent session: %w", err)
		}
	} else if strings.TrimSpace(sess.ForkedFromMessageID) != "" || strings.TrimSpace(sess.ForkedFromTitle) != "" {
		// Parent session was deleted and SQLite ON DELETE SET NULL cleared
		// forked_from_session_id while preserving forked_from_title & forked_from_message_id.
		lineage.HasParent = true
		lineage.ParentDeleted = true
		lineage.ParentTitle = sess.ForkedFromTitle
	}

	childForks, totalChildForks, err := r.listChildForksWithQueryer(ctx, q, sess.ID, diagnosticsChildForksLimit)
	if err != nil {
		return lineage, fmt.Errorf("get session diagnostics: %w", err)
	}
	lineage.ChildForks = childForks
	lineage.TotalChildForks = totalChildForks

	return lineage, nil
}
