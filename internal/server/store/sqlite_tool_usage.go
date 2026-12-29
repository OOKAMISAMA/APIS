package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	l3guard "github.com/OOKAMISAMA/APIS/internal/guard/l3"
)

const (
	defaultAnalyticsTopLimit      = 20
	maxAnalyticsTopLimit          = 50
	defaultToolUsagePruneBatch    = 1000
	maxToolUsagePruneBatch        = 5000
	maxToolUsageToolNameLen       = 64
	maxToolUsageIdentifierLen     = 128
	maxToolUsageQuerySpan         = 365 * 24 * time.Hour
	defaultToolUsageP95MaxEvents  = 50000
	defaultToolUsageP95Timeout    = 2 * time.Second
	toolUsageDayLayout            = "2006-01-02"
	toolUsageCommandKeyFallback   = "other"
	toolUsageDefaultToolName      = "unknown"
)

var toolUsageIdentifierRegex = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)

func sanitizeToolUsageIdentifier(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxToolUsageIdentifierLen {
		return ""
	}
	if !toolUsageIdentifierRegex.MatchString(trimmed) {
		return ""
	}
	return trimmed
}

var validToolErrorCodes = map[string]bool{
	ToolErrorCodeExitNonZero:      true,
	ToolErrorCodeExecTimeout:      true,
	ToolErrorCodeTimeout:          true,
	ToolErrorCodeAgentOffline:     true,
	ToolErrorCodeBlockedL1:        true,
	ToolErrorCodeBlockedL2:        true,
	ToolErrorCodeBlockedL3:        true,
	ToolErrorCodeApprovalRejected: true,
	ToolErrorCodeApprovalExpired:  true,
	ToolErrorCodeCanceled:         true,
	ToolErrorCodeToolInternal:     true,
	ToolErrorCodeInvalidInput:     true,
	ToolErrorCodePermissionDenied: true,
	ToolErrorCodeNotFound:         true,
	ToolErrorCodeUnknown:          true,
}

type sqliteToolUsageRepo struct {
	store *SQLiteStore
}

var _ ToolUsageRepository = (*sqliteToolUsageRepo)(nil)

// ToolUsage returns the ToolUsageRepository.
func (s *SQLiteStore) ToolUsage() ToolUsageRepository {
	if s == nil {
		return nil
	}
	return &sqliteToolUsageRepo{store: s}
}

func clampAnalyticsTopLimit(limit int) int {
	if limit <= 0 {
		return defaultAnalyticsTopLimit
	}
	if limit > maxAnalyticsTopLimit {
		return maxAnalyticsTopLimit
	}
	return limit
}

func computeRatio(numerator, denominator int64) float64 {
	if denominator <= 0 || numerator <= 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func computeAvgMS(totalMS, count int64) int64 {
	if count <= 0 || totalMS <= 0 {
		return 0
	}
	return totalMS / count
}

func parseToolUsageDay(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != len(toolUsageDayLayout) {
		return time.Time{}, fmt.Errorf("invalid day_utc %q (expected YYYY-MM-DD): %w", raw, ErrInvalidInput)
	}
	parsed, err := time.Parse(toolUsageDayLayout, trimmed)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid day_utc %q (expected YYYY-MM-DD): %w", raw, ErrInvalidInput)
	}
	return parsed.UTC(), nil
}

func normalizeToolUsageEvent(ev ToolUsageEvent) ToolUsageEvent {
	occurredAt := ev.OccurredAt
	if occurredAt <= 0 {
		occurredAt = time.Now().UTC().UnixMilli()
	}

	dayUTC := strings.TrimSpace(ev.DayUTC)
	if _, err := parseToolUsageDay(dayUTC); err != nil {
		dayUTC = time.UnixMilli(occurredAt).UTC().Format(toolUsageDayLayout)
	}

	origin := strings.ToLower(strings.TrimSpace(ev.Origin))
	if !IsValidToolUsageOrigin(origin) {
		origin = ToolUsageOriginWeb
	}

	category := strings.ToLower(strings.TrimSpace(ev.ToolCategory))
	if !IsValidToolCategory(category) {
		category = ToolCategoryOther
	}

	toolName := strings.TrimSpace(ev.ToolName)
	if toolName == "" {
		toolName = toolUsageDefaultToolName
	}
	if len(toolName) > maxToolUsageToolNameLen {
		toolName = toolName[:maxToolUsageToolNameLen]
	}

	commandKey := ""
	if category == ToolCategoryExec {
		commandKey = l3guard.SanitizeCommandKey(ev.CommandKey)
	}

	guardTier := strings.ToLower(strings.TrimSpace(ev.GuardTier))
	switch guardTier {
	case ToolGuardTierNone, ToolGuardTierL1, ToolGuardTierL2, ToolGuardTierL3:
	default:
		guardTier = ToolGuardTierNone
	}

	decision := strings.ToLower(strings.TrimSpace(ev.Decision))
	switch decision {
	case ToolDecisionDirect,
		ToolDecisionAutoAllow,
		ToolDecisionApproved,
		ToolDecisionRejected,
		ToolDecisionExpired,
		ToolDecisionBlocked:
	default:
		decision = ToolDecisionDirect
	}

	rawErrCode := strings.ToLower(strings.TrimSpace(ev.ErrorCode))
	status := strings.ToLower(strings.TrimSpace(ev.Status))
	if status == "cancelled" {
		status = ToolStatusCanceled
	}
	switch status {
	case ToolStatusOK, ToolStatusError, ToolStatusTimeout, ToolStatusCanceled, ToolStatusBlocked:
	case "":
		if rawErrCode == "" {
			status = ToolStatusOK
		} else {
			status = ToolStatusError
		}
	default:
		status = ToolStatusError
	}

	errorCode := ""
	if status != ToolStatusOK {
		if validToolErrorCodes[rawErrCode] {
			errorCode = rawErrCode
		} else {
			errorCode = ToolErrorCodeUnknown
		}
	}

	var exitCode *int
	if category == ToolCategoryExec && ev.ExitCode != nil {
		v := *ev.ExitCode
		exitCode = &v
	}

	durationMS := ev.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	approvalWaitMS := ev.ApprovalWaitMS
	if approvalWaitMS < 0 {
		approvalWaitMS = 0
	}

	return ToolUsageEvent{
		OccurredAt:     occurredAt,
		DayUTC:         dayUTC,
		SessionID:      sanitizeToolUsageIdentifier(ev.SessionID),
		NodeID:         sanitizeToolUsageIdentifier(ev.NodeID),
		Origin:         origin,
		ToolCategory:   category,
		ToolName:       toolName,
		CommandKey:     commandKey,
		GuardTier:      guardTier,
		Decision:       decision,
		Status:         status,
		ErrorCode:      errorCode,
		ExitCode:       exitCode,
		DurationMS:     durationMS,
		ApprovalWaitMS: approvalWaitMS,
	}
}

func buildToolUsageWhere(prefix string, filter ToolUsageFilter) (string, []any, error) {
	col := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + "." + name
	}

	var (
		fromTime, toTime time.Time
		hasFrom, hasTo   bool
		err              error
	)
	if trimmed := strings.TrimSpace(filter.FromDay); trimmed != "" {
		fromTime, err = parseToolUsageDay(trimmed)
		if err != nil {
			return "", nil, err
		}
		hasFrom = true
	}
	if trimmed := strings.TrimSpace(filter.ToDay); trimmed != "" {
		toTime, err = parseToolUsageDay(trimmed)
		if err != nil {
			return "", nil, err
		}
		hasTo = true
	}
	if hasFrom && hasTo {
		if fromTime.After(toTime) {
			return "", nil, fmt.Errorf("tool usage filter: from_day (%s) is after to_day (%s): %w", filter.FromDay, filter.ToDay, ErrInvalidInput)
		}
		if toTime.Sub(fromTime) > maxToolUsageQuerySpan {
			return "", nil, fmt.Errorf("tool usage filter: day span exceeds maximum 365 days: %w", ErrInvalidInput)
		}
	}

	origin := strings.ToLower(strings.TrimSpace(filter.Origin))
	if origin != "" && !IsValidToolUsageOrigin(origin) {
		return "", nil, fmt.Errorf("tool usage filter: invalid origin %q: %w", filter.Origin, ErrInvalidInput)
	}

	category := strings.ToLower(strings.TrimSpace(filter.ToolCategory))
	if category != "" && !IsValidToolCategory(category) {
		return "", nil, fmt.Errorf("tool usage filter: invalid tool_category %q: %w", filter.ToolCategory, ErrInvalidInput)
	}

	var (
		clauses []string
		args    []any
	)
	if hasFrom && hasTo && fromTime.Equal(toTime) {
		clauses = append(clauses, col("day_utc")+" = ?")
		args = append(args, fromTime.Format(toolUsageDayLayout))
	} else {
		if hasFrom {
			clauses = append(clauses, col("day_utc")+" >= ?")
			args = append(args, fromTime.Format(toolUsageDayLayout))
		}
		if hasTo {
			clauses = append(clauses, col("day_utc")+" <= ?")
			args = append(args, toTime.Format(toolUsageDayLayout))
		}
	}
	if origin != "" {
		clauses = append(clauses, col("origin")+" = ?")
		args = append(args, origin)
	}
	if nodeID := strings.TrimSpace(filter.NodeID); nodeID != "" {
		clauses = append(clauses, col("node_id")+" = ?")
		args = append(args, nodeID)
	}
	if category != "" {
		clauses = append(clauses, col("tool_category")+" = ?")
		args = append(args, category)
	}

	if len(clauses) == 0 {
		return "", args, nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args, nil
}

func appendWhereClause(whereSQL, extra string) string {
	if whereSQL == "" {
		return " WHERE " + extra
	}
	return whereSQL + " AND " + extra
}

// RecordToolUsageBatch normalizes and atomically persists a batch of tool usage
// events into `tool_usage_events` and incrementally upserts `tool_usage_daily`
// with saturating int64 counters inside a single SQLite transaction.
func (r *sqliteToolUsageRepo) RecordToolUsageBatch(ctx context.Context, events []ToolUsageEvent) error {
	if len(events) == 0 {
		return nil
	}

	normalized := make([]ToolUsageEvent, len(events))
	for i, ev := range events {
		normalized[i] = normalizeToolUsageEvent(ev)
	}

	return r.store.WithTx(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		insertEventStmt, err := tx.PrepareContext(txCtx, `
			INSERT INTO tool_usage_events (
				occurred_at, day_utc, session_id, node_id, origin,
				tool_category, tool_name, command_key, guard_tier,
				decision, status, error_code, exit_code,
				duration_ms, approval_wait_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("record tool usage batch: prepare event insert: %w", err)
		}
		defer func() { _ = insertEventStmt.Close() }()

		upsertDailyStmt, err := tx.PrepareContext(txCtx, `
			INSERT INTO tool_usage_daily (
				day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status,
				call_count, error_count, total_duration_ms, max_duration_ms,
				total_approval_wait_ms, approval_wait_count
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status) DO UPDATE SET
				call_count             = CASE WHEN tool_usage_daily.call_count >= 9223372036854775807 - excluded.call_count THEN 9223372036854775807 ELSE tool_usage_daily.call_count + excluded.call_count END,
				error_count            = CASE WHEN tool_usage_daily.error_count >= 9223372036854775807 - excluded.error_count THEN 9223372036854775807 ELSE tool_usage_daily.error_count + excluded.error_count END,
				total_duration_ms      = CASE WHEN tool_usage_daily.total_duration_ms >= 9223372036854775807 - excluded.total_duration_ms THEN 9223372036854775807 ELSE tool_usage_daily.total_duration_ms + excluded.total_duration_ms END,
				max_duration_ms        = MAX(tool_usage_daily.max_duration_ms, excluded.max_duration_ms),
				total_approval_wait_ms = CASE WHEN tool_usage_daily.total_approval_wait_ms >= 9223372036854775807 - excluded.total_approval_wait_ms THEN 9223372036854775807 ELSE tool_usage_daily.total_approval_wait_ms + excluded.total_approval_wait_ms END,
				approval_wait_count    = CASE WHEN tool_usage_daily.approval_wait_count >= 9223372036854775807 - excluded.approval_wait_count THEN 9223372036854775807 ELSE tool_usage_daily.approval_wait_count + excluded.approval_wait_count END`)
		if err != nil {
			return fmt.Errorf("record tool usage batch: prepare daily upsert: %w", err)
		}
		defer func() { _ = upsertDailyStmt.Close() }()

		for i := range normalized {
			ev := &normalized[i]
			var exitCodeVal any
			if ev.ExitCode != nil {
				exitCodeVal = *ev.ExitCode
			}
			if _, err := insertEventStmt.ExecContext(
				txCtx,
				ev.OccurredAt,
				ev.DayUTC,
				ev.SessionID,
				ev.NodeID,
				ev.Origin,
				ev.ToolCategory,
				ev.ToolName,
				ev.CommandKey,
				ev.GuardTier,
				ev.Decision,
				ev.Status,
				ev.ErrorCode,
				exitCodeVal,
				ev.DurationMS,
				ev.ApprovalWaitMS,
			); err != nil {
				return mapSQLiteErr("record tool usage event", err)
			}

			var errorCount int64
			if ev.Status != ToolStatusOK {
				errorCount = 1
			}
			var approvalWaitCount int64
			if ev.ApprovalWaitMS > 0 ||
				ev.Decision == ToolDecisionApproved ||
				ev.Decision == ToolDecisionRejected ||
				ev.Decision == ToolDecisionExpired {
				approvalWaitCount = 1
			}

			if _, err := upsertDailyStmt.ExecContext(
				txCtx,
				ev.DayUTC,
				ev.Origin,
				ev.ToolCategory,
				ev.ToolName,
				ev.CommandKey,
				ev.NodeID,
				ev.Decision,
				ev.Status,
				int64(1),
				errorCount,
				ev.DurationMS,
				ev.DurationMS,
				ev.ApprovalWaitMS,
				approvalWaitCount,
			); err != nil {
				return fmt.Errorf("record tool usage batch: upsert daily rollup: %w", err)
			}
		}
		return nil
	})
}

// PruneToolUsageEvents deletes up to batchLimit oldest rows strictly before
// cutoffUnixMs from `tool_usage_events`, leaving `tool_usage_daily` untouched.
func (r *sqliteToolUsageRepo) PruneToolUsageEvents(ctx context.Context, cutoffUnixMs int64, batchLimit int) (int64, error) {
	if cutoffUnixMs <= 0 {
		return 0, fmt.Errorf("prune tool usage events: non-positive cutoff %d: %w", cutoffUnixMs, ErrInvalidInput)
	}
	if batchLimit <= 0 {
		batchLimit = defaultToolUsagePruneBatch
	}
	if batchLimit > maxToolUsagePruneBatch {
		batchLimit = maxToolUsagePruneBatch
	}

	res, err := r.store.db.ExecContext(
		ctx,
		`DELETE FROM tool_usage_events
		WHERE id IN (
			SELECT id
			FROM tool_usage_events
			WHERE occurred_at < ?
			ORDER BY occurred_at ASC, id ASC
			LIMIT ?
		)`,
		cutoffUnixMs,
		batchLimit,
	)
	if err != nil {
		return 0, fmt.Errorf("prune tool usage events before %d: %w", cutoffUnixMs, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune tool usage events rows affected: %w", err)
	}
	return affected, nil
}

// GetToolUsageSummary aggregates KPI totals from `tool_usage_daily` and computes
// nearest-rank P95 execution duration from `tool_usage_events` when complete
// detail events are retained for the queried window (gracefully returning nil
// P95DurationMS when detail events are empty or partially pruned).
func (r *sqliteToolUsageRepo) GetToolUsageSummary(ctx context.Context, filter ToolUsageFilter) (*ToolUsageSummary, error) {
	whereSQL, args, err := buildToolUsageWhere("", filter)
	if err != nil {
		return nil, err
	}

	out := &ToolUsageSummary{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)

		var (
			totalDurationMS     int64
			totalApprovalWaitMS int64
			approvalWaitCount   int64
		)
		if err := q.QueryRowContext(
			txCtx,
			`SELECT
				TOTAL(call_count),
				TOTAL(CASE WHEN status = 'ok' THEN call_count ELSE 0 END),
				TOTAL(error_count),
				TOTAL(CASE WHEN tool_category = 'exec' THEN call_count ELSE 0 END),
				TOTAL(CASE WHEN tool_category = 'exec' AND decision = 'auto_allow' THEN call_count ELSE 0 END),
				TOTAL(CASE WHEN tool_category = 'exec' AND decision IN ('approved', 'rejected', 'expired', 'blocked') THEN call_count ELSE 0 END),
				TOTAL(total_duration_ms),
				TOTAL(total_approval_wait_ms),
				TOTAL(approval_wait_count)
			FROM tool_usage_daily`+whereSQL,
			args...,
		).Scan(
			(*saturatingInt64)(&out.TotalCalls),
			(*saturatingInt64)(&out.OKCalls),
			(*saturatingInt64)(&out.ErrorCalls),
			(*saturatingInt64)(&out.ExecCalls),
			(*saturatingInt64)(&out.AutoAllowCount),
			(*saturatingInt64)(&out.GuardInterventionCount),
			(*saturatingInt64)(&totalDurationMS),
			(*saturatingInt64)(&totalApprovalWaitMS),
			(*saturatingInt64)(&approvalWaitCount),
		); err != nil {
			return fmt.Errorf("get tool usage summary: daily totals: %w", err)
		}

		out.SuccessRate = computeRatio(out.OKCalls, out.TotalCalls)
		out.AutoAllowRate = computeRatio(out.AutoAllowCount, out.ExecCalls)
		out.GuardInterventionRate = computeRatio(out.GuardInterventionCount, out.ExecCalls)
		out.AvgDurationMS = computeAvgMS(totalDurationMS, out.TotalCalls)
		out.AvgApprovalWaitMS = computeAvgMS(totalApprovalWaitMS, approvalWaitCount)

		var eventsCount int64
		if err := q.QueryRowContext(
			txCtx,
			`SELECT COUNT(1) FROM tool_usage_events`+whereSQL,
			args...,
		).Scan(&eventsCount); err != nil {
			return fmt.Errorf("get tool usage summary: count detail events: %w", err)
		}

		maxP95Events := r.store.toolUsageP95MaxEvents
		if maxP95Events <= 0 {
			maxP95Events = defaultToolUsageP95MaxEvents
		}

		// Gracefully degrade P95DurationMS to nil when no detail rows exist,
		// when the requested window extends beyond retained detail events, or
		// when the sample size exceeds the anti-blocking threshold (50,000).
		if eventsCount == 0 || (out.TotalCalls > 0 && eventsCount < out.TotalCalls) || eventsCount > maxP95Events {
			out.P95DurationMS = nil
			return nil
		}

		offset := int64(math.Ceil(0.95*float64(eventsCount))) - 1
		if offset < 0 {
			offset = 0
		}
		if offset >= eventsCount {
			offset = eventsCount - 1
		}

		p95Timeout := r.store.toolUsageP95Timeout
		if p95Timeout == 0 {
			p95Timeout = defaultToolUsageP95Timeout
		}
		p95Ctx, p95Cancel := context.WithTimeout(txCtx, p95Timeout)
		defer p95Cancel()

		p95Args := append(append([]any(nil), args...), offset)
		var p95 int64
		if err := q.QueryRowContext(
			p95Ctx,
			`SELECT duration_ms
			FROM tool_usage_events`+whereSQL+`
			ORDER BY duration_ms ASC
			LIMIT 1 OFFSET ?`,
			p95Args...,
		).Scan((*saturatingInt64)(&p95)); err != nil {
			if errors.Is(err, sql.ErrNoRows) ||
				(ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(p95Ctx.Err(), context.DeadlineExceeded))) {
				out.P95DurationMS = nil
				return nil
			}
			return fmt.Errorf("get tool usage summary: query p95 duration: %w", err)
		}
		out.P95DurationMS = &p95
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetToolUsageDaily returns daily call and error counts grouped by (day_utc, tool_category).
func (r *sqliteToolUsageRepo) GetToolUsageDaily(ctx context.Context, filter ToolUsageFilter) ([]ToolUsageDailyPoint, error) {
	whereSQL, args, err := buildToolUsageWhere("", filter)
	if err != nil {
		return nil, err
	}

	result := []ToolUsageDailyPoint{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		rows, err := q.QueryContext(
			txCtx,
			`SELECT
				day_utc,
				tool_category,
				TOTAL(call_count),
				TOTAL(error_count)
			FROM tool_usage_daily`+whereSQL+`
			GROUP BY day_utc, tool_category
			ORDER BY day_utc ASC, tool_category ASC`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("get tool usage daily: query: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var pt ToolUsageDailyPoint
			if scanErr := rows.Scan(
				&pt.DayUTC,
				&pt.ToolCategory,
				(*saturatingInt64)(&pt.CallCount),
				(*saturatingInt64)(&pt.ErrorCount),
			); scanErr != nil {
				return fmt.Errorf("get tool usage daily: scan: %w", scanErr)
			}
			result = append(result, pt)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("get tool usage daily: iterate: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetToolGuardFunnel returns Guard decision counts strictly for tool_category='exec'.
func (r *sqliteToolUsageRepo) GetToolGuardFunnel(ctx context.Context, filter ToolUsageFilter) (*ToolGuardFunnel, error) {
	// Validate full filter first (including ToolCategory if supplied).
	whereSQL, args, err := buildToolUsageWhere("", filter)
	if err != nil {
		return nil, err
	}
	if cat := strings.ToLower(strings.TrimSpace(filter.ToolCategory)); cat != "" && cat != ToolCategoryExec {
		return &ToolGuardFunnel{}, nil
	}
	if strings.TrimSpace(filter.ToolCategory) == "" {
		whereSQL = appendWhereClause(whereSQL, "tool_category = ?")
		args = append(args, ToolCategoryExec)
	}

	out := &ToolGuardFunnel{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		if err := q.QueryRowContext(
			txCtx,
			`SELECT
				TOTAL(CASE WHEN decision = 'auto_allow' THEN call_count ELSE 0 END),
				TOTAL(CASE WHEN decision = 'approved' THEN call_count ELSE 0 END),
				TOTAL(CASE WHEN decision = 'rejected' THEN call_count ELSE 0 END),
				TOTAL(CASE WHEN decision = 'expired' THEN call_count ELSE 0 END),
				TOTAL(CASE WHEN decision = 'blocked' THEN call_count ELSE 0 END)
			FROM tool_usage_daily`+whereSQL,
			args...,
		).Scan(
			(*saturatingInt64)(&out.AutoAllow),
			(*saturatingInt64)(&out.Approved),
			(*saturatingInt64)(&out.Rejected),
			(*saturatingInt64)(&out.Expired),
			(*saturatingInt64)(&out.Blocked),
		); err != nil {
			return fmt.Errorf("get tool guard funnel: query: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetToolTopCommands aggregates call count, success rate, manual approval rate,
// and average duration by normalized non-empty command_key from `tool_usage_daily`.
func (r *sqliteToolUsageRepo) GetToolTopCommands(ctx context.Context, filter ToolUsageFilter, limit int) ([]ToolTopCommand, error) {
	whereSQL, args, err := buildToolUsageWhere("", filter)
	if err != nil {
		return nil, err
	}
	whereSQL = appendWhereClause(whereSQL, "command_key != ''")
	clampedLimit := clampAnalyticsTopLimit(limit)
	args = append(args, clampedLimit)

	result := []ToolTopCommand{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		rows, err := q.QueryContext(
			txCtx,
			`SELECT
				command_key,
				TOTAL(call_count),
				TOTAL(CASE WHEN status = 'ok' THEN call_count ELSE 0 END),
				TOTAL(error_count),
				TOTAL(CASE WHEN decision IN ('approved', 'rejected', 'expired') THEN call_count ELSE 0 END),
				TOTAL(total_duration_ms)
			FROM tool_usage_daily`+whereSQL+`
			GROUP BY command_key
			ORDER BY TOTAL(call_count) DESC, command_key ASC
			LIMIT ?`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("get tool top commands: query: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				item            ToolTopCommand
				totalDurationMS int64
			)
			if scanErr := rows.Scan(
				&item.CommandKey,
				(*saturatingInt64)(&item.CallCount),
				(*saturatingInt64)(&item.OKCount),
				(*saturatingInt64)(&item.ErrorCount),
				(*saturatingInt64)(&item.ApprovalCount),
				(*saturatingInt64)(&totalDurationMS),
			); scanErr != nil {
				return fmt.Errorf("get tool top commands: scan: %w", scanErr)
			}
			item.SuccessRate = computeRatio(item.OKCount, item.CallCount)
			item.ApprovalRate = computeRatio(item.ApprovalCount, item.CallCount)
			item.AvgDurationMS = computeAvgMS(totalDurationMS, item.CallCount)
			result = append(result, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("get tool top commands: iterate: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetToolTopErrors aggregates top non-ok events from `tool_usage_events` grouped
// by (tool_name, command_key, error_code).
func (r *sqliteToolUsageRepo) GetToolTopErrors(ctx context.Context, filter ToolUsageFilter, limit int) ([]ToolTopError, error) {
	whereSQL, args, err := buildToolUsageWhere("", filter)
	if err != nil {
		return nil, err
	}
	whereSQL = appendWhereClause(whereSQL, "status != 'ok'")
	clampedLimit := clampAnalyticsTopLimit(limit)
	args = append(args, clampedLimit)

	result := []ToolTopError{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		rows, err := q.QueryContext(
			txCtx,
			`SELECT
				MAX(tool_category),
				tool_name,
				command_key,
				error_code,
				COUNT(1)
			FROM tool_usage_events`+whereSQL+`
			GROUP BY tool_name, command_key, error_code
			ORDER BY COUNT(1) DESC, tool_name ASC, command_key ASC, error_code ASC
			LIMIT ?`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("get tool top errors: query: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var item ToolTopError
			if scanErr := rows.Scan(
				&item.ToolCategory,
				&item.ToolName,
				&item.CommandKey,
				&item.ErrorCode,
				(*saturatingInt64)(&item.Count),
			); scanErr != nil {
				return fmt.Errorf("get tool top errors: scan: %w", scanErr)
			}
			result = append(result, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("get tool top errors: iterate: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetToolTopNodes aggregates tool/command usage per non-empty node_id from
// `tool_usage_daily` and LEFT JOINs `nodes` to enrich display names (gracefully
// falling back to node_id when a node has been deleted).
func (r *sqliteToolUsageRepo) GetToolTopNodes(ctx context.Context, filter ToolUsageFilter, limit int) ([]ToolTopNode, error) {
	whereSQL, args, err := buildToolUsageWhere("d", filter)
	if err != nil {
		return nil, err
	}
	whereSQL = appendWhereClause(whereSQL, "d.node_id != ''")
	clampedLimit := clampAnalyticsTopLimit(limit)
	args = append(args, clampedLimit)

	result := []ToolTopNode{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		rows, err := q.QueryContext(
			txCtx,
			`SELECT
				d.node_id,
				n.id,
				COALESCE(n.name, ''),
				TOTAL(d.call_count),
				TOTAL(d.error_count),
				TOTAL(d.total_duration_ms)
			FROM tool_usage_daily d
			LEFT JOIN nodes n ON n.id = d.node_id`+whereSQL+`
			GROUP BY d.node_id
			ORDER BY TOTAL(d.call_count) DESC, d.node_id ASC
			LIMIT ?`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("get tool top nodes: query: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				item            ToolTopNode
				liveNodeID      sql.NullString
				liveNodeName    string
				totalDurationMS int64
			)
			if scanErr := rows.Scan(
				&item.NodeID,
				&liveNodeID,
				&liveNodeName,
				(*saturatingInt64)(&item.CallCount),
				(*saturatingInt64)(&item.ErrorCount),
				(*saturatingInt64)(&totalDurationMS),
			); scanErr != nil {
				return fmt.Errorf("get tool top nodes: scan: %w", scanErr)
			}
			if !liveNodeID.Valid {
				item.NodeDeleted = true
				item.NodeName = item.NodeID
			} else {
				item.NodeDeleted = false
				if strings.TrimSpace(liveNodeName) != "" {
					item.NodeName = liveNodeName
				} else {
					item.NodeName = item.NodeID
				}
			}
			item.ErrorRate = computeRatio(item.ErrorCount, item.CallCount)
			item.AvgDurationMS = computeAvgMS(totalDurationMS, item.CallCount)
			result = append(result, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("get tool top nodes: iterate: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
