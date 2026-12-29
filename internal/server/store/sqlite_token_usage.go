package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	maxTokenUsageSummarySpan         = 366 * 24 * time.Hour
	hotTableSummaryMaxSpan           = 48 * time.Hour
	defaultTokenUsageSummarySpan     = 7 * 24 * time.Hour
	defaultTokenUsageEventLimit      = 20
	maxTokenUsageEventLimit          = 100
	maxTokenUsageEventOffset         = 10000
	tokenUsageTopSessionsLimit       = 10
	defaultTokenUsagePurgeBatchLimit = 1000
	maxTokenUsagePurgeBatchLimit     = 5000
)

type sqliteTokenUsageRepo struct {
	store *SQLiteStore
}

var _ TokenUsageRepository = (*sqliteTokenUsageRepo)(nil)

func generateTokenUsageEventID(createdMS int64) (string, error) {
	var buf [14]byte
	var ts uint64
	if createdMS > 0 {
		ts = uint64(createdMS)
	}
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], ts)
	copy(buf[0:6], tsBuf[2:8])
	if _, err := rand.Read(buf[6:14]); err != nil {
		return "", fmt.Errorf("generate token usage event id: %w", err)
	}
	return "usg_" + hex.EncodeToString(buf[:]), nil
}

func computeTokenCacheHitRate(cacheRead, totalInput int64) float64 {
	if totalInput <= 0 || cacheRead <= 0 {
		return 0
	}
	return float64(cacheRead) / float64(totalInput)
}

func computeTokenAvgLatencyMS(totalLatencyMS, requests int64) int64 {
	if requests <= 0 || totalLatencyMS <= 0 {
		return 0
	}
	return totalLatencyMS / requests
}

func saturatingAddInt64(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// ValidateTokenUsageEvent validates a single LLMUsageEvent before persistence so
// async batch writers can isolate malformed poison events without losing healthy
// peers in the same batch (L-04).
func ValidateTokenUsageEvent(ev *LLMUsageEvent) error {
	_, err := normalizeTokenUsageEvent(ev, 0)
	return err
}

func normalizeTokenUsageEvent(ev *LLMUsageEvent, idx int) (LLMUsageEvent, error) {
	if ev == nil {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] is nil: %w", idx, ErrInvalidInput)
	}
	if !ev.Purpose.IsValid() {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] invalid purpose %q: %w", idx, ev.Purpose, ErrInvalidInput)
	}
	actorType := ev.ActorType
	if actorType == "" {
		actorType = UsageActorSystem
	}
	if !actorType.IsValid() {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] invalid actor_type %q: %w", idx, actorType, ErrInvalidInput)
	}
	if !ev.UsageStatus.IsValid() {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] invalid usage_status %q: %w", idx, ev.UsageStatus, ErrInvalidInput)
	}
	if !ev.Outcome.IsValid() {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] invalid outcome %q: %w", idx, ev.Outcome, ErrInvalidInput)
	}
	if ev.UncachedInputTokens < 0 ||
		ev.CacheReadTokens < 0 ||
		ev.CacheWriteTokens < 0 ||
		ev.OutputTokens < 0 ||
		ev.ReasoningTokens < 0 ||
		ev.TotalTokens < 0 ||
		ev.LatencyMS < 0 {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] negative token or latency metric: %w", idx, ErrInvalidInput)
	}
	if ev.ReasoningTokens > ev.OutputTokens {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] reasoning_tokens (%d) exceeds output_tokens (%d): %w", idx, ev.ReasoningTokens, ev.OutputTokens, ErrInvalidInput)
	}

	createdMS := timeOrNowMillis(ev.CreatedAt)
	createdAt := time.UnixMilli(createdMS).UTC()
	usageDate := createdAt.Format("2006-01-02")

	id := strings.TrimSpace(ev.ID)
	if id == "" {
		var err error
		id, err = generateTokenUsageEventID(createdMS)
		if err != nil {
			return LLMUsageEvent{}, err
		}
	}

	totalTokens := saturatingAddInt64(
		saturatingAddInt64(ev.UncachedInputTokens, ev.CacheReadTokens),
		saturatingAddInt64(ev.CacheWriteTokens, ev.OutputTokens),
	)
	affinityHit := ev.CacheReadTokens > 0

	return LLMUsageEvent{
		ID:                  id,
		CreatedAt:           createdAt,
		UsageDate:           usageDate,
		Purpose:             ev.Purpose,
		SessionID:           strings.TrimSpace(ev.SessionID),
		TriageRunID:         strings.TrimSpace(ev.TriageRunID),
		CronJobID:           strings.TrimSpace(ev.CronJobID),
		ActorType:           actorType,
		ActorID:             strings.TrimSpace(ev.ActorID),
		ProviderID:          strings.TrimSpace(ev.ProviderID),
		ProviderName:        strings.TrimSpace(ev.ProviderName),
		ProviderType:        strings.TrimSpace(ev.ProviderType),
		WireAPI:             strings.TrimSpace(ev.WireAPI),
		ModelID:             strings.TrimSpace(ev.ModelID),
		UncachedInputTokens: ev.UncachedInputTokens,
		CacheReadTokens:     ev.CacheReadTokens,
		CacheWriteTokens:    ev.CacheWriteTokens,
		OutputTokens:        ev.OutputTokens,
		ReasoningTokens:     ev.ReasoningTokens,
		TotalTokens:         totalTokens,
		UsageStatus:         ev.UsageStatus,
		Outcome:             ev.Outcome,
		StopReason:          strings.TrimSpace(ev.StopReason),
		AffinityHit:         affinityHit,
		LatencyMS:           ev.LatencyMS,
	}, nil
}

// RecordBatch validates and atomically persists a batch of LLMUsageEvents into
// both `llm_usage_events` and `llm_usage_daily` inside a single SQLite transaction.
func (r *sqliteTokenUsageRepo) RecordBatch(ctx context.Context, events []*LLMUsageEvent) error {
	if len(events) == 0 {
		return nil
	}

	normalized := make([]LLMUsageEvent, len(events))
	for i, ev := range events {
		norm, err := normalizeTokenUsageEvent(ev, i)
		if err != nil {
			return err
		}
		normalized[i] = norm
	}

	nowMS := time.Now().UTC().UnixMilli()
	err := r.store.WithTx(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		insertEventStmt, err := tx.PrepareContext(txCtx, `
			INSERT INTO llm_usage_events (
				id, created_at, usage_date,
				purpose, session_id, triage_run_id, cron_job_id, actor_type, actor_id,
				provider_id, provider_name, provider_type, wire_api, model_id,
				uncached_input_tokens, cache_read_tokens, cache_write_tokens,
				output_tokens, reasoning_tokens, total_tokens,
				usage_status, outcome, stop_reason, affinity_hit, latency_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("record token usage batch: prepare event insert: %w", err)
		}
		defer func() { _ = insertEventStmt.Close() }()

		upsertDailyStmt, err := tx.PrepareContext(txCtx, `
			INSERT INTO llm_usage_daily (
				usage_date, provider_id, provider_name, provider_type, model_id, purpose,
				request_count, exact_usage_count, partial_usage_count, unavailable_count,
				cache_hit_requests, error_count,
				uncached_input_tokens, cache_read_tokens, cache_write_tokens,
				output_tokens, reasoning_tokens, total_tokens, total_latency_ms,
				updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(usage_date, provider_id, model_id, purpose) DO UPDATE SET
				provider_name         = CASE WHEN excluded.provider_name != '' THEN excluded.provider_name ELSE llm_usage_daily.provider_name END,
				provider_type         = CASE WHEN excluded.provider_type != '' THEN excluded.provider_type ELSE llm_usage_daily.provider_type END,
				request_count         = llm_usage_daily.request_count + excluded.request_count,
				exact_usage_count     = llm_usage_daily.exact_usage_count + excluded.exact_usage_count,
				partial_usage_count   = llm_usage_daily.partial_usage_count + excluded.partial_usage_count,
				unavailable_count     = llm_usage_daily.unavailable_count + excluded.unavailable_count,
				cache_hit_requests    = llm_usage_daily.cache_hit_requests + excluded.cache_hit_requests,
				error_count           = llm_usage_daily.error_count + excluded.error_count,
				uncached_input_tokens = llm_usage_daily.uncached_input_tokens + excluded.uncached_input_tokens,
				cache_read_tokens     = llm_usage_daily.cache_read_tokens + excluded.cache_read_tokens,
				cache_write_tokens    = llm_usage_daily.cache_write_tokens + excluded.cache_write_tokens,
				output_tokens         = llm_usage_daily.output_tokens + excluded.output_tokens,
				reasoning_tokens      = llm_usage_daily.reasoning_tokens + excluded.reasoning_tokens,
				total_tokens          = llm_usage_daily.total_tokens + excluded.total_tokens,
				total_latency_ms      = llm_usage_daily.total_latency_ms + excluded.total_latency_ms,
				updated_at            = MAX(llm_usage_daily.updated_at, excluded.updated_at)`)
		if err != nil {
			return fmt.Errorf("record token usage batch: prepare daily upsert: %w", err)
		}
		defer func() { _ = upsertDailyStmt.Close() }()

		for i := range normalized {
			ev := &normalized[i]
			if _, err := insertEventStmt.ExecContext(
				txCtx,
				ev.ID,
				ev.CreatedAt.UnixMilli(),
				ev.UsageDate,
				string(ev.Purpose),
				ev.SessionID,
				ev.TriageRunID,
				ev.CronJobID,
				string(ev.ActorType),
				ev.ActorID,
				ev.ProviderID,
				ev.ProviderName,
				ev.ProviderType,
				ev.WireAPI,
				ev.ModelID,
				ev.UncachedInputTokens,
				ev.CacheReadTokens,
				ev.CacheWriteTokens,
				ev.OutputTokens,
				ev.ReasoningTokens,
				ev.TotalTokens,
				string(ev.UsageStatus),
				string(ev.Outcome),
				ev.StopReason,
				boolToSQL(ev.AffinityHit),
				ev.LatencyMS,
			); err != nil {
				return mapSQLiteErr("record token usage event", err)
			}

			var exactCnt, partialCnt, unavailableCnt, cacheHitCnt, errorCnt int64
			switch ev.UsageStatus {
			case UsageStatusExact:
				exactCnt = 1
			case UsageStatusPartial:
				partialCnt = 1
			case UsageStatusUnavailable:
				unavailableCnt = 1
			}
			if ev.AffinityHit {
				cacheHitCnt = 1
			}
			if ev.Outcome == UsageOutcomeError {
				errorCnt = 1
			}

			if _, err := upsertDailyStmt.ExecContext(
				txCtx,
				ev.UsageDate,
				ev.ProviderID,
				ev.ProviderName,
				ev.ProviderType,
				ev.ModelID,
				string(ev.Purpose),
				int64(1),
				exactCnt,
				partialCnt,
				unavailableCnt,
				cacheHitCnt,
				errorCnt,
				ev.UncachedInputTokens,
				ev.CacheReadTokens,
				ev.CacheWriteTokens,
				ev.OutputTokens,
				ev.ReasoningTokens,
				ev.TotalTokens,
				ev.LatencyMS,
				nowMS,
			); err != nil {
				return fmt.Errorf("record token usage batch: upsert daily rollup: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	for i := range normalized {
		events[i].ID = normalized[i].ID
		events[i].CreatedAt = normalized[i].CreatedAt
		events[i].UsageDate = normalized[i].UsageDate
		events[i].ActorType = normalized[i].ActorType
		events[i].TotalTokens = normalized[i].TotalTokens
		events[i].AffinityHit = normalized[i].AffinityHit
	}
	return nil
}

func resolveSummaryWindow(filter TokenUsageSummaryFilter) (time.Time, time.Time, error) {
	var from, to time.Time
	switch {
	case filter.From.IsZero() && filter.To.IsZero():
		to = time.Now().UTC()
		from = to.Add(-defaultTokenUsageSummarySpan)
	case !filter.From.IsZero() && filter.To.IsZero():
		from = filter.From.UTC()
		to = time.Now().UTC()
	case filter.From.IsZero() && !filter.To.IsZero():
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: from is required when to is set: %w", ErrInvalidInput)
	default:
		from = filter.From.UTC()
		to = filter.To.UTC()
	}

	if from.After(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: from (%s) is after to (%s): %w", from.Format(time.RFC3339), to.Format(time.RFC3339), ErrInvalidInput)
	}
	if to.Sub(from) > maxTokenUsageSummarySpan {
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: window exceeds maximum 366 days: %w", ErrInvalidInput)
	}
	if filter.Purpose != "" && !filter.Purpose.IsValid() {
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: invalid purpose %q: %w", filter.Purpose, ErrInvalidInput)
	}
	return from, to, nil
}

func buildUsageEventsSummaryWhere(prefix string, fromMS, toMS int64, filter TokenUsageSummaryFilter) (string, []any) {
	col := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + "." + name
	}
	clauses := []string{
		col("created_at") + " >= ?",
		col("created_at") + " <= ?",
	}
	args := []any{fromMS, toMS}

	if v := strings.TrimSpace(filter.ProviderID); v != "" {
		clauses = append(clauses, col("provider_id")+" = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.ModelID); v != "" {
		clauses = append(clauses, col("model_id")+" = ?")
		args = append(args, v)
	}
	if filter.Purpose != "" {
		clauses = append(clauses, col("purpose")+" = ?")
		args = append(args, string(filter.Purpose))
	}
	if v := strings.TrimSpace(filter.SessionID); v != "" {
		clauses = append(clauses, col("session_id")+" = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.TriageRunID); v != "" {
		clauses = append(clauses, col("triage_run_id")+" = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.CronJobID); v != "" {
		clauses = append(clauses, col("cron_job_id")+" = ?")
		args = append(args, v)
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func buildUsageDailySummaryWhere(fromDate, toDate string, filter TokenUsageSummaryFilter) (string, []any) {
	clauses := []string{
		"usage_date >= ?",
		"usage_date <= ?",
	}
	args := []any{fromDate, toDate}

	if v := strings.TrimSpace(filter.ProviderID); v != "" {
		clauses = append(clauses, "provider_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.ModelID); v != "" {
		clauses = append(clauses, "model_id = ?")
		args = append(args, v)
	}
	if filter.Purpose != "" {
		clauses = append(clauses, "purpose = ?")
		args = append(args, string(filter.Purpose))
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// QuerySummary aggregates KPI totals, trend series, purpose breakdown,
// provider/model breakdown, and top sessions inside a single read-only snapshot.
func (r *sqliteTokenUsageRepo) QuerySummary(ctx context.Context, filter TokenUsageSummaryFilter) (*TokenUsageSummary, error) {
	from, to, err := resolveSummaryWindow(filter)
	if err != nil {
		return nil, err
	}

	span := to.Sub(from)
	hasFineFilter := strings.TrimSpace(filter.SessionID) != "" ||
		strings.TrimSpace(filter.TriageRunID) != "" ||
		strings.TrimSpace(filter.CronJobID) != ""

	useEvents := hasFineFilter || span <= hotTableSummaryMaxSpan
	granularity := "day"
	if span <= hotTableSummaryMaxSpan {
		granularity = "hour"
	}
	source := "daily_rollup"
	if useEvents {
		source = "events"
	} else {
		// M-01 Option A: When routing to daily_rollup, explicitly align the effective
		// window to full UTC day boundaries [00:00:00Z .. 23:59:59.999Z] (capped at now
		// when to <= now) so summary.From/To, daily totals, and queryTopSessionsFromEvents
		// share one consistent window without boundary-day overcounting.
		nowUTC := time.Now().UTC()
		effectiveFrom := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		effectiveTo := time.Date(to.Year(), to.Month(), to.Day(), 23, 59, 59, 999_000_000, time.UTC)
		if !to.After(nowUTC) && effectiveTo.After(nowUTC) {
			effectiveTo = nowUTC
		}
		from = effectiveFrom
		to = effectiveTo
	}

	topSessionsPartial := false
	if filter.RetentionDays > 0 {
		retentionCutoff := time.Now().UTC().AddDate(0, 0, -filter.RetentionDays)
		if from.Before(retentionCutoff) {
			topSessionsPartial = true
		}
	}

	summary := &TokenUsageSummary{
		From:               from,
		To:                 to,
		Granularity:        granularity,
		Source:             source,
		TopSessionsPartial: topSessionsPartial,
		Series:             []TokenUsageSeriesPoint{},
		ByPurpose:          []TokenUsagePurposeBreakdown{},
		ByProviderModel:    []TokenUsageProviderModelBreakdown{},
		TopSessions:        []TokenUsageTopSession{},
	}

	fromMS := from.UnixMilli()
	toMS := to.UnixMilli()

	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)

		if useEvents {
			whereSQL, args := buildUsageEventsSummaryWhere("", fromMS, toMS, filter)
			if err := querySummaryFromEvents(txCtx, q, whereSQL, args, granularity, summary); err != nil {
				return err
			}
		} else {
			fromDate := from.Format("2006-01-02")
			toDate := to.Format("2006-01-02")
			whereSQL, args := buildUsageDailySummaryWhere(fromDate, toDate, filter)
			if err := querySummaryFromDaily(txCtx, q, whereSQL, args, summary); err != nil {
				return err
			}
		}

		topSessions, err := queryTopSessionsFromEvents(txCtx, q, fromMS, toMS, filter)
		if err != nil {
			return err
		}
		summary.TopSessions = topSessions
		return nil
	})
	if err != nil {
		return nil, err
	}
	return summary, nil
}

func querySummaryFromEvents(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
	granularity string,
	out *TokenUsageSummary,
) error {
	var t TokenUsageTotals
	if err := q.QueryRowContext(
		ctx,
		`SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN usage_status = 'exact' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN usage_status = 'partial' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN usage_status = 'unavailable' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN affinity_hit = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(latency_ms), 0)
		FROM llm_usage_events`+whereSQL,
		args...,
	).Scan(
		&t.Requests,
		&t.ExactUsageRequests,
		&t.PartialUsageRequests,
		&t.UnavailableRequests,
		&t.CacheHitRequests,
		&t.ErrorRequests,
		&t.UncachedInputTokens,
		&t.CacheReadTokens,
		&t.CacheWriteTokens,
		&t.OutputTokens,
		&t.ReasoningTokens,
		&t.TotalTokens,
		&t.TotalLatencyMS,
	); err != nil {
		return fmt.Errorf("query token usage summary (events totals): %w", err)
	}
	t.TotalInputTokens = t.UncachedInputTokens + t.CacheReadTokens + t.CacheWriteTokens
	t.CacheHitRate = computeTokenCacheHitRate(t.CacheReadTokens, t.TotalInputTokens)
	t.AvgLatencyMS = computeTokenAvgLatencyMS(t.TotalLatencyMS, t.Requests)
	out.Totals = t

	if t.Requests == 0 {
		return nil
	}

	bucketExpr := "usage_date"
	if granularity == "hour" {
		bucketExpr = "strftime('%Y-%m-%dT%H:00:00Z', created_at / 1000, 'unixepoch')"
	}
	seriesRows, err := q.QueryContext(
		ctx,
		`SELECT
			`+bucketExpr+` AS bucket,
			COUNT(1),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0)
		FROM llm_usage_events`+whereSQL+`
		GROUP BY bucket
		ORDER BY bucket ASC`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("query token usage summary (events series): %w", err)
	}
	for seriesRows.Next() {
		var pt TokenUsageSeriesPoint
		if scanErr := seriesRows.Scan(
			&pt.Bucket,
			&pt.Requests,
			&pt.UncachedInputTokens,
			&pt.CacheReadTokens,
			&pt.CacheWriteTokens,
			&pt.OutputTokens,
			&pt.ReasoningTokens,
			&pt.TotalTokens,
		); scanErr != nil {
			_ = seriesRows.Close()
			return fmt.Errorf("scan token usage series (events): %w", scanErr)
		}
		pt.TotalInputTokens = pt.UncachedInputTokens + pt.CacheReadTokens + pt.CacheWriteTokens
		pt.CacheHitRate = computeTokenCacheHitRate(pt.CacheReadTokens, pt.TotalInputTokens)
		out.Series = append(out.Series, pt)
	}
	if err := seriesRows.Err(); err != nil {
		_ = seriesRows.Close()
		return fmt.Errorf("iterate token usage series (events): %w", err)
	}
	if err := seriesRows.Close(); err != nil {
		return fmt.Errorf("close token usage series rows (events): %w", err)
	}

	byPurpose, err := queryPurposeBreakdownFromEvents(ctx, q, whereSQL, args)
	if err != nil {
		return err
	}
	out.ByPurpose = byPurpose

	byModel, err := queryProviderModelBreakdownFromEvents(ctx, q, whereSQL, args)
	if err != nil {
		return err
	}
	out.ByProviderModel = byModel
	return nil
}

func queryPurposeBreakdownFromEvents(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
) ([]TokenUsagePurposeBreakdown, error) {
	rows, err := q.QueryContext(
		ctx,
		`SELECT
			purpose,
			COUNT(1),
			COALESCE(SUM(CASE WHEN usage_status = 'exact' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN usage_status = 'partial' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN usage_status = 'unavailable' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN affinity_hit = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(latency_ms), 0)
		FROM llm_usage_events`+whereSQL+`
		GROUP BY purpose
		ORDER BY SUM(total_tokens) DESC, COUNT(1) DESC, purpose ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query token usage by purpose (events): %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := []TokenUsagePurposeBreakdown{}
	for rows.Next() {
		var (
			item           TokenUsagePurposeBreakdown
			purpose        string
			totalLatencyMS int64
		)
		if scanErr := rows.Scan(
			&purpose,
			&item.Requests,
			&item.ExactUsageRequests,
			&item.PartialUsageRequests,
			&item.UnavailableRequests,
			&item.CacheHitRequests,
			&item.ErrorRequests,
			&item.UncachedInputTokens,
			&item.CacheReadTokens,
			&item.CacheWriteTokens,
			&item.OutputTokens,
			&item.ReasoningTokens,
			&item.TotalTokens,
			&totalLatencyMS,
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by purpose (events): %w", scanErr)
		}
		item.Purpose = UsagePurpose(purpose)
		item.TotalInputTokens = item.UncachedInputTokens + item.CacheReadTokens + item.CacheWriteTokens
		item.CacheHitRate = computeTokenCacheHitRate(item.CacheReadTokens, item.TotalInputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.Requests)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage by purpose (events): %w", err)
	}
	return result, nil
}

func queryProviderModelBreakdownFromEvents(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
) ([]TokenUsageProviderModelBreakdown, error) {
	rows, err := q.QueryContext(
		ctx,
		`SELECT
			provider_id,
			COALESCE(substr(MAX(CASE WHEN provider_name != '' THEN printf('%020d', created_at) || provider_name END), 21), ''),
			COALESCE(substr(MAX(CASE WHEN provider_type != '' THEN printf('%020d', created_at) || provider_type END), 21), ''),
			model_id,
			COUNT(1),
			COALESCE(SUM(CASE WHEN usage_status = 'exact' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN usage_status = 'partial' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN usage_status = 'unavailable' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN affinity_hit = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(latency_ms), 0)
		FROM llm_usage_events`+whereSQL+`
		GROUP BY provider_id, model_id
		ORDER BY SUM(total_tokens) DESC, COUNT(1) DESC, provider_id ASC, model_id ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query token usage by provider/model (events): %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := []TokenUsageProviderModelBreakdown{}
	for rows.Next() {
		var (
			item           TokenUsageProviderModelBreakdown
			totalLatencyMS int64
		)
		if scanErr := rows.Scan(
			&item.ProviderID,
			&item.ProviderName,
			&item.ProviderType,
			&item.ModelID,
			&item.Requests,
			&item.ExactUsageRequests,
			&item.PartialUsageRequests,
			&item.UnavailableRequests,
			&item.CacheHitRequests,
			&item.ErrorRequests,
			&item.UncachedInputTokens,
			&item.CacheReadTokens,
			&item.CacheWriteTokens,
			&item.OutputTokens,
			&item.ReasoningTokens,
			&item.TotalTokens,
			&totalLatencyMS,
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by provider/model (events): %w", scanErr)
		}
		item.TotalInputTokens = item.UncachedInputTokens + item.CacheReadTokens + item.CacheWriteTokens
		item.CacheHitRate = computeTokenCacheHitRate(item.CacheReadTokens, item.TotalInputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.Requests)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage by provider/model (events): %w", err)
	}
	return result, nil
}

func querySummaryFromDaily(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
	out *TokenUsageSummary,
) error {
	var t TokenUsageTotals
	if err := q.QueryRowContext(
		ctx,
		`SELECT
			COALESCE(SUM(request_count), 0),
			COALESCE(SUM(exact_usage_count), 0),
			COALESCE(SUM(partial_usage_count), 0),
			COALESCE(SUM(unavailable_count), 0),
			COALESCE(SUM(cache_hit_requests), 0),
			COALESCE(SUM(error_count), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(total_latency_ms), 0)
		FROM llm_usage_daily`+whereSQL,
		args...,
	).Scan(
		&t.Requests,
		&t.ExactUsageRequests,
		&t.PartialUsageRequests,
		&t.UnavailableRequests,
		&t.CacheHitRequests,
		&t.ErrorRequests,
		&t.UncachedInputTokens,
		&t.CacheReadTokens,
		&t.CacheWriteTokens,
		&t.OutputTokens,
		&t.ReasoningTokens,
		&t.TotalTokens,
		&t.TotalLatencyMS,
	); err != nil {
		return fmt.Errorf("query token usage summary (daily totals): %w", err)
	}
	t.TotalInputTokens = t.UncachedInputTokens + t.CacheReadTokens + t.CacheWriteTokens
	t.CacheHitRate = computeTokenCacheHitRate(t.CacheReadTokens, t.TotalInputTokens)
	t.AvgLatencyMS = computeTokenAvgLatencyMS(t.TotalLatencyMS, t.Requests)
	out.Totals = t

	if t.Requests == 0 {
		return nil
	}

	seriesRows, err := q.QueryContext(
		ctx,
		`SELECT
			usage_date,
			COALESCE(SUM(request_count), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY usage_date
		ORDER BY usage_date ASC`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("query token usage summary (daily series): %w", err)
	}
	for seriesRows.Next() {
		var pt TokenUsageSeriesPoint
		if scanErr := seriesRows.Scan(
			&pt.Bucket,
			&pt.Requests,
			&pt.UncachedInputTokens,
			&pt.CacheReadTokens,
			&pt.CacheWriteTokens,
			&pt.OutputTokens,
			&pt.ReasoningTokens,
			&pt.TotalTokens,
		); scanErr != nil {
			_ = seriesRows.Close()
			return fmt.Errorf("scan token usage series (daily): %w", scanErr)
		}
		pt.TotalInputTokens = pt.UncachedInputTokens + pt.CacheReadTokens + pt.CacheWriteTokens
		pt.CacheHitRate = computeTokenCacheHitRate(pt.CacheReadTokens, pt.TotalInputTokens)
		out.Series = append(out.Series, pt)
	}
	if err := seriesRows.Err(); err != nil {
		_ = seriesRows.Close()
		return fmt.Errorf("iterate token usage series (daily): %w", err)
	}
	if err := seriesRows.Close(); err != nil {
		return fmt.Errorf("close token usage series rows (daily): %w", err)
	}

	purposeRows, err := q.QueryContext(
		ctx,
		`SELECT
			purpose,
			COALESCE(SUM(request_count), 0),
			COALESCE(SUM(exact_usage_count), 0),
			COALESCE(SUM(partial_usage_count), 0),
			COALESCE(SUM(unavailable_count), 0),
			COALESCE(SUM(cache_hit_requests), 0),
			COALESCE(SUM(error_count), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(total_latency_ms), 0)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY purpose
		ORDER BY SUM(total_tokens) DESC, SUM(request_count) DESC, purpose ASC`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("query token usage by purpose (daily): %w", err)
	}
	for purposeRows.Next() {
		var (
			item           TokenUsagePurposeBreakdown
			purpose        string
			totalLatencyMS int64
		)
		if scanErr := purposeRows.Scan(
			&purpose,
			&item.Requests,
			&item.ExactUsageRequests,
			&item.PartialUsageRequests,
			&item.UnavailableRequests,
			&item.CacheHitRequests,
			&item.ErrorRequests,
			&item.UncachedInputTokens,
			&item.CacheReadTokens,
			&item.CacheWriteTokens,
			&item.OutputTokens,
			&item.ReasoningTokens,
			&item.TotalTokens,
			&totalLatencyMS,
		); scanErr != nil {
			_ = purposeRows.Close()
			return fmt.Errorf("scan token usage by purpose (daily): %w", scanErr)
		}
		item.Purpose = UsagePurpose(purpose)
		item.TotalInputTokens = item.UncachedInputTokens + item.CacheReadTokens + item.CacheWriteTokens
		item.CacheHitRate = computeTokenCacheHitRate(item.CacheReadTokens, item.TotalInputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.Requests)
		out.ByPurpose = append(out.ByPurpose, item)
	}
	if err := purposeRows.Err(); err != nil {
		_ = purposeRows.Close()
		return fmt.Errorf("iterate token usage by purpose (daily): %w", err)
	}
	if err := purposeRows.Close(); err != nil {
		return fmt.Errorf("close token usage by purpose rows (daily): %w", err)
	}

	modelRows, err := q.QueryContext(
		ctx,
		`SELECT
			provider_id,
			COALESCE(substr(MAX(CASE WHEN provider_name != '' THEN usage_date || printf('%020d', updated_at) || provider_name END), 31), ''),
			COALESCE(substr(MAX(CASE WHEN provider_type != '' THEN usage_date || printf('%020d', updated_at) || provider_type END), 31), ''),
			model_id,
			COALESCE(SUM(request_count), 0),
			COALESCE(SUM(exact_usage_count), 0),
			COALESCE(SUM(partial_usage_count), 0),
			COALESCE(SUM(unavailable_count), 0),
			COALESCE(SUM(cache_hit_requests), 0),
			COALESCE(SUM(error_count), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(cache_write_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(total_tokens), 0),
			COALESCE(SUM(total_latency_ms), 0)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY provider_id, model_id
		ORDER BY SUM(total_tokens) DESC, SUM(request_count) DESC, provider_id ASC, model_id ASC`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("query token usage by provider/model (daily): %w", err)
	}
	defer func() { _ = modelRows.Close() }()

	for modelRows.Next() {
		var (
			item           TokenUsageProviderModelBreakdown
			totalLatencyMS int64
		)
		if scanErr := modelRows.Scan(
			&item.ProviderID,
			&item.ProviderName,
			&item.ProviderType,
			&item.ModelID,
			&item.Requests,
			&item.ExactUsageRequests,
			&item.PartialUsageRequests,
			&item.UnavailableRequests,
			&item.CacheHitRequests,
			&item.ErrorRequests,
			&item.UncachedInputTokens,
			&item.CacheReadTokens,
			&item.CacheWriteTokens,
			&item.OutputTokens,
			&item.ReasoningTokens,
			&item.TotalTokens,
			&totalLatencyMS,
		); scanErr != nil {
			return fmt.Errorf("scan token usage by provider/model (daily): %w", scanErr)
		}
		item.TotalInputTokens = item.UncachedInputTokens + item.CacheReadTokens + item.CacheWriteTokens
		item.CacheHitRate = computeTokenCacheHitRate(item.CacheReadTokens, item.TotalInputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.Requests)
		out.ByProviderModel = append(out.ByProviderModel, item)
	}
	if err := modelRows.Err(); err != nil {
		return fmt.Errorf("iterate token usage by provider/model (daily): %w", err)
	}
	return nil
}

func queryTopSessionsFromEvents(
	ctx context.Context,
	q dbQueryer,
	fromMS, toMS int64,
	filter TokenUsageSummaryFilter,
) ([]TokenUsageTopSession, error) {
	whereSQL, args := buildUsageEventsSummaryWhere("e", fromMS, toMS, filter)
	whereSQL += " AND e.session_id != ''"
	args = append(args, tokenUsageTopSessionsLimit)

	rows, err := q.QueryContext(
		ctx,
		`SELECT
			e.session_id,
			s.id,
			COALESCE(s.title, ''),
			COUNT(1),
			COALESCE(SUM(e.uncached_input_tokens), 0),
			COALESCE(SUM(e.cache_read_tokens), 0),
			COALESCE(SUM(e.cache_write_tokens), 0),
			COALESCE(SUM(e.output_tokens), 0),
			COALESCE(SUM(e.reasoning_tokens), 0),
			COALESCE(SUM(e.total_tokens), 0),
			COALESCE(MAX(e.created_at), 0)
		FROM llm_usage_events e
		LEFT JOIN sessions s ON s.id = e.session_id`+whereSQL+`
		GROUP BY e.session_id
		ORDER BY SUM(e.total_tokens) DESC, COUNT(1) DESC, e.session_id ASC
		LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query token usage top sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := []TokenUsageTopSession{}
	for rows.Next() {
		var (
			item           TokenUsageTopSession
			liveSessionID  sql.NullString
			liveTitle      string
			lastActivityMS int64
		)
		if scanErr := rows.Scan(
			&item.SessionID,
			&liveSessionID,
			&liveTitle,
			&item.Requests,
			&item.UncachedInputTokens,
			&item.CacheReadTokens,
			&item.CacheWriteTokens,
			&item.OutputTokens,
			&item.ReasoningTokens,
			&item.TotalTokens,
			&lastActivityMS,
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage top session: %w", scanErr)
		}
		if !liveSessionID.Valid {
			item.SessionDeleted = true
			item.Title = ""
		} else {
			item.SessionDeleted = false
			item.Title = liveTitle
		}
		item.TotalInputTokens = item.UncachedInputTokens + item.CacheReadTokens + item.CacheWriteTokens
		item.CacheHitRate = computeTokenCacheHitRate(item.CacheReadTokens, item.TotalInputTokens)
		if lastActivityMS > 0 {
			item.LastActivityAt = time.UnixMilli(lastActivityMS).UTC()
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage top sessions: %w", err)
	}
	return result, nil
}

const tokenUsageEventSelectColumns = `
	id, created_at, usage_date,
	purpose, session_id, triage_run_id, cron_job_id, actor_type, actor_id,
	provider_id, provider_name, provider_type, wire_api, model_id,
	uncached_input_tokens, cache_read_tokens, cache_write_tokens,
	output_tokens, reasoning_tokens, total_tokens,
	usage_status, outcome, stop_reason, affinity_hit, latency_ms`

func scanLLMUsageEvent(scanner rowScanner) (*LLMUsageEvent, error) {
	var (
		ev          LLMUsageEvent
		createdMS   int64
		purpose     string
		actorType   string
		usageStatus string
		outcome     string
		affinityHit int
	)
	if err := scanner.Scan(
		&ev.ID,
		&createdMS,
		&ev.UsageDate,
		&purpose,
		&ev.SessionID,
		&ev.TriageRunID,
		&ev.CronJobID,
		&actorType,
		&ev.ActorID,
		&ev.ProviderID,
		&ev.ProviderName,
		&ev.ProviderType,
		&ev.WireAPI,
		&ev.ModelID,
		&ev.UncachedInputTokens,
		&ev.CacheReadTokens,
		&ev.CacheWriteTokens,
		&ev.OutputTokens,
		&ev.ReasoningTokens,
		&ev.TotalTokens,
		&usageStatus,
		&outcome,
		&ev.StopReason,
		&affinityHit,
		&ev.LatencyMS,
	); err != nil {
		return nil, err
	}
	ev.CreatedAt = time.UnixMilli(createdMS).UTC()
	ev.Purpose = UsagePurpose(purpose)
	ev.ActorType = UsageActorType(actorType)
	ev.UsageStatus = UsageStatus(usageStatus)
	ev.Outcome = UsageOutcome(outcome)
	ev.AffinityHit = affinityHit != 0
	return &ev, nil
}

// ListEvents returns a paginated slice of append-only usage events ordered by
// created_at DESC, id DESC with parameterized filtering and hard bounds clamping.
func (r *sqliteTokenUsageRepo) ListEvents(ctx context.Context, filter TokenUsageEventFilter) (*TokenUsageEventPage, error) {
	if filter.Purpose != "" && !filter.Purpose.IsValid() {
		return nil, fmt.Errorf("list token usage events: invalid purpose %q: %w", filter.Purpose, ErrInvalidInput)
	}
	if filter.UsageStatus != "" && !filter.UsageStatus.IsValid() {
		return nil, fmt.Errorf("list token usage events: invalid usage_status %q: %w", filter.UsageStatus, ErrInvalidInput)
	}
	if filter.Outcome != "" && !filter.Outcome.IsValid() {
		return nil, fmt.Errorf("list token usage events: invalid outcome %q: %w", filter.Outcome, ErrInvalidInput)
	}
	if filter.From != nil && filter.To != nil && filter.From.After(*filter.To) {
		return nil, fmt.Errorf("list token usage events: from is after to: %w", ErrInvalidInput)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultTokenUsageEventLimit
	}
	if limit > maxTokenUsageEventLimit {
		limit = maxTokenUsageEventLimit
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > maxTokenUsageEventOffset {
		offset = maxTokenUsageEventOffset
	}

	var (
		clauses []string
		args    []any
	)
	if filter.From != nil {
		clauses = append(clauses, "created_at >= ?")
		args = append(args, filter.From.UTC().UnixMilli())
	}
	if filter.To != nil {
		clauses = append(clauses, "created_at <= ?")
		args = append(args, filter.To.UTC().UnixMilli())
	}
	if v := strings.TrimSpace(filter.ProviderID); v != "" {
		clauses = append(clauses, "provider_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.ModelID); v != "" {
		clauses = append(clauses, "model_id = ?")
		args = append(args, v)
	}
	if filter.Purpose != "" {
		clauses = append(clauses, "purpose = ?")
		args = append(args, string(filter.Purpose))
	}
	if v := strings.TrimSpace(filter.SessionID); v != "" {
		clauses = append(clauses, "session_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.TriageRunID); v != "" {
		clauses = append(clauses, "triage_run_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(filter.CronJobID); v != "" {
		clauses = append(clauses, "cron_job_id = ?")
		args = append(args, v)
	}
	if filter.UsageStatus != "" {
		clauses = append(clauses, "usage_status = ?")
		args = append(args, string(filter.UsageStatus))
	}
	if filter.Outcome != "" {
		clauses = append(clauses, "outcome = ?")
		args = append(args, string(filter.Outcome))
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	page := &TokenUsageEventPage{
		Items:  []*LLMUsageEvent{},
		Limit:  limit,
		Offset: offset,
	}

	err := r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)

		if err := q.QueryRowContext(
			txCtx,
			`SELECT COUNT(1) FROM llm_usage_events`+whereSQL,
			args...,
		).Scan(&page.Total); err != nil {
			return fmt.Errorf("list token usage events: count: %w", err)
		}
		if page.Total == 0 || offset >= page.Total {
			return nil
		}

		queryArgs := append(append([]any(nil), args...), limit, offset)
		rows, err := q.QueryContext(
			txCtx,
			`SELECT `+tokenUsageEventSelectColumns+` FROM llm_usage_events`+whereSQL+`
			ORDER BY created_at DESC, id DESC
			LIMIT ? OFFSET ?`,
			queryArgs...,
		)
		if err != nil {
			return fmt.Errorf("list token usage events: query: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			ev, scanErr := scanLLMUsageEvent(rows)
			if scanErr != nil {
				return fmt.Errorf("list token usage events: scan: %w", scanErr)
			}
			page.Items = append(page.Items, ev)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list token usage events: iterate: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

// GetSessionBreakdown aggregates token consumption solely for events associated
// with sessionID (naturally isolating forked child branches from ancestors).
func (r *sqliteTokenUsageRepo) GetSessionBreakdown(ctx context.Context, sessionID string) (*SessionTokenUsageBreakdown, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("get session token usage breakdown: empty session_id: %w", ErrInvalidInput)
	}

	out := &SessionTokenUsageBreakdown{
		ByPurpose: []TokenUsagePurposeBreakdown{},
		ByModel:   []TokenUsageProviderModelBreakdown{},
	}

	err := r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)

		if err := q.QueryRowContext(
			txCtx,
			`SELECT
				COUNT(1),
				COALESCE(SUM(CASE WHEN usage_status = 'exact' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN usage_status = 'partial' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN usage_status = 'unavailable' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN affinity_hit = 1 THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(uncached_input_tokens), 0),
				COALESCE(SUM(cache_read_tokens), 0),
				COALESCE(SUM(cache_write_tokens), 0),
				COALESCE(SUM(output_tokens), 0),
				COALESCE(SUM(reasoning_tokens), 0),
				COALESCE(SUM(total_tokens), 0),
				COALESCE(SUM(CASE WHEN purpose IN ('chat', 'rollup', 'warmer', 'title') THEN total_tokens ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN purpose = 'triage_subagent' THEN total_tokens ELSE 0 END), 0)
			FROM llm_usage_events
			WHERE session_id = ?`,
			sessionID,
		).Scan(
			&out.TotalRequests,
			&out.ExactUsageRequests,
			&out.PartialUsageRequests,
			&out.UnavailableRequests,
			&out.CacheHitRequests,
			&out.ErrorRequests,
			&out.UncachedInputTokens,
			&out.CacheReadTokens,
			&out.CacheWriteTokens,
			&out.OutputTokens,
			&out.ReasoningTokens,
			&out.TotalTokens,
			&out.DirectBranchTokens,
			&out.SubagentTokens,
		); err != nil {
			return fmt.Errorf("get session token usage breakdown: aggregate: %w", err)
		}

		if out.TotalRequests == 0 {
			out.LedgerBacked = false
			return nil
		}

		out.LedgerBacked = true
		out.TotalInputTokens = out.UncachedInputTokens + out.CacheReadTokens + out.CacheWriteTokens
		out.CacheHitRate = computeTokenCacheHitRate(out.CacheReadTokens, out.TotalInputTokens)

		whereSQL := " WHERE session_id = ?"
		args := []any{sessionID}

		byPurpose, err := queryPurposeBreakdownFromEvents(txCtx, q, whereSQL, args)
		if err != nil {
			return err
		}
		out.ByPurpose = byPurpose

		byModel, err := queryProviderModelBreakdownFromEvents(txCtx, q, whereSQL, args)
		if err != nil {
			return err
		}
		out.ByModel = byModel
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PurgeEventsBefore deletes up to batchLimit oldest events strictly older than
// cutoff from `llm_usage_events`, leaving `llm_usage_daily` completely untouched.
func (r *sqliteTokenUsageRepo) PurgeEventsBefore(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
	if cutoff.IsZero() {
		return 0, fmt.Errorf("purge token usage events: zero cutoff: %w", ErrInvalidInput)
	}
	if batchLimit <= 0 {
		batchLimit = defaultTokenUsagePurgeBatchLimit
	}
	if batchLimit > maxTokenUsagePurgeBatchLimit {
		batchLimit = maxTokenUsagePurgeBatchLimit
	}

	res, err := r.store.db.ExecContext(
		ctx,
		`DELETE FROM llm_usage_events
		WHERE id IN (
			SELECT id
			FROM llm_usage_events
			WHERE created_at < ?
			ORDER BY created_at ASC, id ASC
			LIMIT ?
		)`,
		cutoff.UTC().UnixMilli(),
		batchLimit,
	)
	if err != nil {
		return 0, fmt.Errorf("purge token usage events before %s: %w", cutoff.UTC().Format(time.RFC3339), err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("purge token usage events rows affected: %w", err)
	}
	return affected, nil
}
