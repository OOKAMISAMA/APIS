package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxSingleEventTokens caps any single token dimension for one LLM invocation
	// (1 billion tokens) so malformed extreme upstream values are rejected as poison
	// events instead of poisoning rollup tables or overflowing aggregations (R2-M-03).
	MaxSingleEventTokens int64 = 1_000_000_000
	// MaxSingleEventTotalTokens caps the orthogonal sum of a single LLM invocation.
	MaxSingleEventTotalTokens int64 = 4 * MaxSingleEventTokens
	// MaxSingleEventLatencyMS caps single invocation latency (~30 days in ms).
	MaxSingleEventLatencyMS int64 = 30 * 24 * 60 * 60 * 1000

	maxSafeFloat64ToInt64 = float64(1 << 63)

	maxTokenUsageSummarySpan         = 365 * 24 * time.Hour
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

var (
	_ TokenUsageRepository          = (*sqliteTokenUsageRepo)(nil)
	_ TokenUsageAnalyticsRepository = (*sqliteTokenUsageRepo)(nil)
)

// TokenUsageAnalytics returns the TokenUsageAnalyticsRepository.
func (s *SQLiteStore) TokenUsageAnalytics() TokenUsageAnalyticsRepository {
	if s == nil {
		return nil
	}
	if s.tokenUsage != nil {
		return s.tokenUsage
	}
	return &sqliteTokenUsageRepo{store: s}
}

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

// SaturatingAddInt64 adds two non-negative int64 counters, saturating at
// math.MaxInt64 instead of overflowing/wrapping around to negative values.
func SaturatingAddInt64(a, b int64) int64 {
	if a <= 0 {
		if b < 0 {
			return 0
		}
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

// SaturatingAdd3Int64 adds three non-negative int64 counters with saturation at math.MaxInt64.
func SaturatingAdd3Int64(a, b, c int64) int64 {
	return SaturatingAddInt64(SaturatingAddInt64(a, b), c)
}

// saturatingInt64 implements sql.Scanner for SQLite aggregate columns (SUM / TOTAL)
// so that int64, float64 (SQLite TOTAL or promoted REAL on legacy extreme rows),
// or numeric text values are safely clamped into [0, math.MaxInt64] without Scan errors (R2-M-03).
type saturatingInt64 int64

func (s *saturatingInt64) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*s = 0
		return nil
	case int64:
		if v < 0 {
			*s = 0
		} else {
			*s = saturatingInt64(v)
		}
		return nil
	case float64:
		*s = clampFloat64ToSaturatingInt64(v)
		return nil
	case []byte:
		return s.scanString(string(v))
	case string:
		return s.scanString(v)
	default:
		return fmt.Errorf("scan saturating int64: unsupported driver value type %T", src)
	}
}

func (s *saturatingInt64) scanString(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		*s = 0
		return nil
	}
	if iv, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if iv < 0 {
			*s = 0
		} else {
			*s = saturatingInt64(iv)
		}
		return nil
	}
	fv, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return fmt.Errorf("scan saturating int64 from %q: %w", raw, err)
	}
	*s = clampFloat64ToSaturatingInt64(fv)
	return nil
}

func clampFloat64ToSaturatingInt64(v float64) saturatingInt64 {
	switch {
	case math.IsNaN(v) || v <= 0:
		return 0
	case math.IsInf(v, 1) || v >= maxSafeFloat64ToInt64:
		return saturatingInt64(math.MaxInt64)
	default:
		return saturatingInt64(int64(v))
	}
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
	if ev.UncachedInputTokens > MaxSingleEventTokens ||
		ev.CacheReadTokens > MaxSingleEventTokens ||
		ev.CacheWriteTokens > MaxSingleEventTokens ||
		ev.OutputTokens > MaxSingleEventTokens ||
		ev.ReasoningTokens > MaxSingleEventTokens {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] token metric exceeds single-event cap (%d): %w", idx, MaxSingleEventTokens, ErrInvalidInput)
	}
	if ev.LatencyMS > MaxSingleEventLatencyMS {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] latency_ms (%d) exceeds single-event cap (%d): %w", idx, ev.LatencyMS, MaxSingleEventLatencyMS, ErrInvalidInput)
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

	totalTokens := SaturatingAddInt64(
		SaturatingAddInt64(ev.UncachedInputTokens, ev.CacheReadTokens),
		SaturatingAddInt64(ev.CacheWriteTokens, ev.OutputTokens),
	)
	if totalTokens > MaxSingleEventTotalTokens {
		return LLMUsageEvent{}, fmt.Errorf("record token usage batch: event[%d] total_tokens (%d) exceeds single-event cap (%d): %w", idx, totalTokens, MaxSingleEventTotalTokens, ErrInvalidInput)
	}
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
				request_count         = CASE WHEN llm_usage_daily.request_count >= 9223372036854775807 - excluded.request_count THEN 9223372036854775807 ELSE llm_usage_daily.request_count + excluded.request_count END,
				exact_usage_count     = CASE WHEN llm_usage_daily.exact_usage_count >= 9223372036854775807 - excluded.exact_usage_count THEN 9223372036854775807 ELSE llm_usage_daily.exact_usage_count + excluded.exact_usage_count END,
				partial_usage_count   = CASE WHEN llm_usage_daily.partial_usage_count >= 9223372036854775807 - excluded.partial_usage_count THEN 9223372036854775807 ELSE llm_usage_daily.partial_usage_count + excluded.partial_usage_count END,
				unavailable_count     = CASE WHEN llm_usage_daily.unavailable_count >= 9223372036854775807 - excluded.unavailable_count THEN 9223372036854775807 ELSE llm_usage_daily.unavailable_count + excluded.unavailable_count END,
				cache_hit_requests    = CASE WHEN llm_usage_daily.cache_hit_requests >= 9223372036854775807 - excluded.cache_hit_requests THEN 9223372036854775807 ELSE llm_usage_daily.cache_hit_requests + excluded.cache_hit_requests END,
				error_count           = CASE WHEN llm_usage_daily.error_count >= 9223372036854775807 - excluded.error_count THEN 9223372036854775807 ELSE llm_usage_daily.error_count + excluded.error_count END,
				uncached_input_tokens = CASE WHEN llm_usage_daily.uncached_input_tokens >= 9223372036854775807 - excluded.uncached_input_tokens THEN 9223372036854775807 ELSE llm_usage_daily.uncached_input_tokens + excluded.uncached_input_tokens END,
				cache_read_tokens     = CASE WHEN llm_usage_daily.cache_read_tokens >= 9223372036854775807 - excluded.cache_read_tokens THEN 9223372036854775807 ELSE llm_usage_daily.cache_read_tokens + excluded.cache_read_tokens END,
				cache_write_tokens    = CASE WHEN llm_usage_daily.cache_write_tokens >= 9223372036854775807 - excluded.cache_write_tokens THEN 9223372036854775807 ELSE llm_usage_daily.cache_write_tokens + excluded.cache_write_tokens END,
				output_tokens         = CASE WHEN llm_usage_daily.output_tokens >= 9223372036854775807 - excluded.output_tokens THEN 9223372036854775807 ELSE llm_usage_daily.output_tokens + excluded.output_tokens END,
				reasoning_tokens      = CASE WHEN llm_usage_daily.reasoning_tokens >= 9223372036854775807 - excluded.reasoning_tokens THEN 9223372036854775807 ELSE llm_usage_daily.reasoning_tokens + excluded.reasoning_tokens END,
				total_tokens          = CASE WHEN llm_usage_daily.total_tokens >= 9223372036854775807 - excluded.total_tokens THEN 9223372036854775807 ELSE llm_usage_daily.total_tokens + excluded.total_tokens END,
				total_latency_ms      = CASE WHEN llm_usage_daily.total_latency_ms >= 9223372036854775807 - excluded.total_latency_ms THEN 9223372036854775807 ELSE llm_usage_daily.total_latency_ms + excluded.total_latency_ms END,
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

func isFullUTCDayRange(from, to time.Time) bool {
	f, t := from.UTC(), to.UTC()
	return f.Hour() == 0 && f.Minute() == 0 && f.Second() == 0 && f.Nanosecond() == 0 &&
		t.Hour() == 23 && t.Minute() == 59 && t.Second() == 59 && t.Nanosecond() == 999_000_000
}

func exceedsTokenUsageSummarySpan(from, to time.Time) bool {
	if isFullUTCDayRange(from, to) {
		fromDay := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		toDay := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
		return toDay.Sub(fromDay) > maxTokenUsageSummarySpan
	}
	return to.Sub(from) > maxTokenUsageSummarySpan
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
	if exceedsTokenUsageSummarySpan(from, to) {
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: window exceeds maximum 365 days: %w", ErrInvalidInput)
	}
	if filter.Purpose != "" && !filter.Purpose.IsValid() {
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: invalid purpose %q: %w", filter.Purpose, ErrInvalidInput)
	}
	if origin := strings.ToLower(strings.TrimSpace(filter.Origin)); origin != "" && !IsValidToolUsageOrigin(origin) {
		return time.Time{}, time.Time{}, fmt.Errorf("query token usage summary: invalid origin %q: %w", filter.Origin, ErrInvalidInput)
	}
	return from, to, nil
}

func tokenUsageOriginClause(colExpr, origin string) string {
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case ToolUsageOriginWeb:
		return colExpr + " IN ('chat', 'rollup', 'title', 'warmer', 'connection_test', 'auto_review')"
	case ToolUsageOriginMCP:
		return colExpr + " = 'triage_external'"
	case ToolUsageOriginCron:
		return colExpr + " = 'cron'"
	case ToolUsageOriginTriage:
		return colExpr + " IN ('triage_subagent', 'triage_external')"
	default:
		return ""
	}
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
	if clause := tokenUsageOriginClause(col("purpose"), filter.Origin); clause != "" {
		clauses = append(clauses, clause)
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
	if clause := tokenUsageOriginClause("purpose", filter.Origin); clause != "" {
		clauses = append(clauses, clause)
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

		topSessions, err := queryTopSessionsFromEvents(txCtx, q, fromMS, toMS, filter, tokenUsageTopSessionsLimit)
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
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(latency_ms)
		FROM llm_usage_events`+whereSQL,
		args...,
	).Scan(
		(*saturatingInt64)(&t.Requests),
		(*saturatingInt64)(&t.ExactUsageRequests),
		(*saturatingInt64)(&t.PartialUsageRequests),
		(*saturatingInt64)(&t.UnavailableRequests),
		(*saturatingInt64)(&t.CacheHitRequests),
		(*saturatingInt64)(&t.ErrorRequests),
		(*saturatingInt64)(&t.UncachedInputTokens),
		(*saturatingInt64)(&t.CacheReadTokens),
		(*saturatingInt64)(&t.CacheWriteTokens),
		(*saturatingInt64)(&t.OutputTokens),
		(*saturatingInt64)(&t.ReasoningTokens),
		(*saturatingInt64)(&t.TotalTokens),
		(*saturatingInt64)(&t.TotalLatencyMS),
	); err != nil {
		return fmt.Errorf("query token usage summary (events totals): %w", err)
	}
	t.TotalInputTokens = SaturatingAdd3Int64(t.UncachedInputTokens, t.CacheReadTokens, t.CacheWriteTokens)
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
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens)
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
			(*saturatingInt64)(&pt.Requests),
			(*saturatingInt64)(&pt.UncachedInputTokens),
			(*saturatingInt64)(&pt.CacheReadTokens),
			(*saturatingInt64)(&pt.CacheWriteTokens),
			(*saturatingInt64)(&pt.OutputTokens),
			(*saturatingInt64)(&pt.ReasoningTokens),
			(*saturatingInt64)(&pt.TotalTokens),
		); scanErr != nil {
			_ = seriesRows.Close()
			return fmt.Errorf("scan token usage series (events): %w", scanErr)
		}
		pt.TotalInputTokens = SaturatingAdd3Int64(pt.UncachedInputTokens, pt.CacheReadTokens, pt.CacheWriteTokens)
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
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(latency_ms)
		FROM llm_usage_events`+whereSQL+`
		GROUP BY purpose
		ORDER BY TOTAL(total_tokens) DESC, COUNT(1) DESC, purpose ASC`,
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
			(*saturatingInt64)(&item.Requests),
			(*saturatingInt64)(&item.ExactUsageRequests),
			(*saturatingInt64)(&item.PartialUsageRequests),
			(*saturatingInt64)(&item.UnavailableRequests),
			(*saturatingInt64)(&item.CacheHitRequests),
			(*saturatingInt64)(&item.ErrorRequests),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheWriteTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by purpose (events): %w", scanErr)
		}
		item.Purpose = UsagePurpose(purpose)
		item.TotalInputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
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
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(latency_ms)
		FROM llm_usage_events`+whereSQL+`
		GROUP BY provider_id, model_id
		ORDER BY TOTAL(total_tokens) DESC, COUNT(1) DESC, provider_id ASC, model_id ASC`,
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
			(*saturatingInt64)(&item.Requests),
			(*saturatingInt64)(&item.ExactUsageRequests),
			(*saturatingInt64)(&item.PartialUsageRequests),
			(*saturatingInt64)(&item.UnavailableRequests),
			(*saturatingInt64)(&item.CacheHitRequests),
			(*saturatingInt64)(&item.ErrorRequests),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheWriteTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by provider/model (events): %w", scanErr)
		}
		item.TotalInputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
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
			TOTAL(request_count),
			TOTAL(exact_usage_count),
			TOTAL(partial_usage_count),
			TOTAL(unavailable_count),
			TOTAL(cache_hit_requests),
			TOTAL(error_count),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(total_latency_ms)
		FROM llm_usage_daily`+whereSQL,
		args...,
	).Scan(
		(*saturatingInt64)(&t.Requests),
		(*saturatingInt64)(&t.ExactUsageRequests),
		(*saturatingInt64)(&t.PartialUsageRequests),
		(*saturatingInt64)(&t.UnavailableRequests),
		(*saturatingInt64)(&t.CacheHitRequests),
		(*saturatingInt64)(&t.ErrorRequests),
		(*saturatingInt64)(&t.UncachedInputTokens),
		(*saturatingInt64)(&t.CacheReadTokens),
		(*saturatingInt64)(&t.CacheWriteTokens),
		(*saturatingInt64)(&t.OutputTokens),
		(*saturatingInt64)(&t.ReasoningTokens),
		(*saturatingInt64)(&t.TotalTokens),
		(*saturatingInt64)(&t.TotalLatencyMS),
	); err != nil {
		return fmt.Errorf("query token usage summary (daily totals): %w", err)
	}
	t.TotalInputTokens = SaturatingAdd3Int64(t.UncachedInputTokens, t.CacheReadTokens, t.CacheWriteTokens)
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
			TOTAL(request_count),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens)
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
			(*saturatingInt64)(&pt.Requests),
			(*saturatingInt64)(&pt.UncachedInputTokens),
			(*saturatingInt64)(&pt.CacheReadTokens),
			(*saturatingInt64)(&pt.CacheWriteTokens),
			(*saturatingInt64)(&pt.OutputTokens),
			(*saturatingInt64)(&pt.ReasoningTokens),
			(*saturatingInt64)(&pt.TotalTokens),
		); scanErr != nil {
			_ = seriesRows.Close()
			return fmt.Errorf("scan token usage series (daily): %w", scanErr)
		}
		pt.TotalInputTokens = SaturatingAdd3Int64(pt.UncachedInputTokens, pt.CacheReadTokens, pt.CacheWriteTokens)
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
			TOTAL(request_count),
			TOTAL(exact_usage_count),
			TOTAL(partial_usage_count),
			TOTAL(unavailable_count),
			TOTAL(cache_hit_requests),
			TOTAL(error_count),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(total_latency_ms)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY purpose
		ORDER BY TOTAL(total_tokens) DESC, TOTAL(request_count) DESC, purpose ASC`,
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
			(*saturatingInt64)(&item.Requests),
			(*saturatingInt64)(&item.ExactUsageRequests),
			(*saturatingInt64)(&item.PartialUsageRequests),
			(*saturatingInt64)(&item.UnavailableRequests),
			(*saturatingInt64)(&item.CacheHitRequests),
			(*saturatingInt64)(&item.ErrorRequests),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheWriteTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			_ = purposeRows.Close()
			return fmt.Errorf("scan token usage by purpose (daily): %w", scanErr)
		}
		item.Purpose = UsagePurpose(purpose)
		item.TotalInputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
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
			TOTAL(request_count),
			TOTAL(exact_usage_count),
			TOTAL(partial_usage_count),
			TOTAL(unavailable_count),
			TOTAL(cache_hit_requests),
			TOTAL(error_count),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(total_latency_ms)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY provider_id, model_id
		ORDER BY TOTAL(total_tokens) DESC, TOTAL(request_count) DESC, provider_id ASC, model_id ASC`,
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
			(*saturatingInt64)(&item.Requests),
			(*saturatingInt64)(&item.ExactUsageRequests),
			(*saturatingInt64)(&item.PartialUsageRequests),
			(*saturatingInt64)(&item.UnavailableRequests),
			(*saturatingInt64)(&item.CacheHitRequests),
			(*saturatingInt64)(&item.ErrorRequests),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheWriteTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			return fmt.Errorf("scan token usage by provider/model (daily): %w", scanErr)
		}
		item.TotalInputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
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
	limit int,
) ([]TokenUsageTopSession, error) {
	whereSQL, args := buildUsageEventsSummaryWhere("e", fromMS, toMS, filter)
	whereSQL += " AND e.session_id != ''"
	args = append(args, limit)

	rows, err := q.QueryContext(
		ctx,
		`SELECT
			e.session_id,
			s.id,
			COALESCE(s.title, ''),
			CASE
				WHEN SUM(CASE WHEN e.purpose IN ('chat', 'auto_review') THEN 1 ELSE 0 END) > 0 THEN 'web'
				WHEN SUM(CASE WHEN e.actor_type = 'service_token' OR e.purpose = 'triage_external' THEN 1 ELSE 0 END) > 0 THEN 'mcp'
				WHEN SUM(CASE WHEN e.purpose = 'cron' THEN 1 ELSE 0 END) > 0 THEN 'cron'
				WHEN SUM(CASE WHEN e.purpose = 'triage_subagent' THEN 1 ELSE 0 END) > 0 THEN 'triage'
				ELSE 'web'
			END,
			COUNT(1),
			TOTAL(e.uncached_input_tokens),
			TOTAL(e.cache_read_tokens),
			TOTAL(e.cache_write_tokens),
			TOTAL(e.output_tokens),
			TOTAL(e.reasoning_tokens),
			TOTAL(e.total_tokens),
			COALESCE(MAX(e.created_at), 0)
		FROM llm_usage_events e
		LEFT JOIN sessions s ON s.id = e.session_id`+whereSQL+`
		GROUP BY e.session_id
		ORDER BY TOTAL(e.total_tokens) DESC, COUNT(1) DESC, e.session_id ASC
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
			&item.Origin,
			(*saturatingInt64)(&item.Requests),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheWriteTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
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
		item.TotalInputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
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

// GetTokenUsageTopSessions returns the Top-N token-consuming sessions aggregated
// directly from actual `llm_usage_events` (excluding empty session_id), ensuring
// fork child sessions never double-count parent ancestor token history.
// Limit is clamped to [1, 50] (default 20).
func (r *sqliteTokenUsageRepo) GetTokenUsageTopSessions(ctx context.Context, filter TokenUsageSummaryFilter, limit int) ([]TokenUsageTopSession, error) {
	from, to, err := resolveSummaryWindow(filter)
	if err != nil {
		return nil, err
	}
	clampedLimit := clampAnalyticsTopLimit(limit)

	var result []TokenUsageTopSession
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		items, qErr := queryTopSessionsFromEvents(txCtx, q, from.UnixMilli(), to.UnixMilli(), filter, clampedLimit)
		if qErr != nil {
			return qErr
		}
		result = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

const tokenUsageAttributionSQL = `CASE purpose
	WHEN 'chat' THEN 'chat'
	WHEN 'triage_subagent' THEN 'triage'
	WHEN 'triage_external' THEN 'triage'
	WHEN 'cron' THEN 'cron'
	WHEN 'title' THEN 'title'
	WHEN 'rollup' THEN 'rollup'
	WHEN 'auto_review' THEN 'auto_review'
	ELSE 'other'
END`

// GetTokenUsageBreakdown aggregates token consumption, call/error counts, and
// cache_hit_ratio grouped by either "provider_model" or "attribution".
func (r *sqliteTokenUsageRepo) GetTokenUsageBreakdown(ctx context.Context, filter TokenUsageSummaryFilter, groupBy string) ([]TokenUsageBreakdownItem, error) {
	groupKey := strings.ToLower(strings.TrimSpace(groupBy))
	switch groupKey {
	case TokenUsageBreakdownGroupProviderModel, TokenUsageBreakdownGroupAttribution:
	default:
		return nil, fmt.Errorf("get token usage breakdown: unsupported group_by %q: %w", groupBy, ErrInvalidInput)
	}

	from, to, err := resolveSummaryWindow(filter)
	if err != nil {
		return nil, err
	}

	span := to.Sub(from)
	hasFineFilter := strings.TrimSpace(filter.SessionID) != "" ||
		strings.TrimSpace(filter.TriageRunID) != "" ||
		strings.TrimSpace(filter.CronJobID) != ""
	useEvents := hasFineFilter || span <= hotTableSummaryMaxSpan
	if !useEvents {
		nowUTC := time.Now().UTC()
		effectiveFrom := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		effectiveTo := time.Date(to.Year(), to.Month(), to.Day(), 23, 59, 59, 999_000_000, time.UTC)
		if !to.After(nowUTC) && effectiveTo.After(nowUTC) {
			effectiveTo = nowUTC
		}
		from = effectiveFrom
		to = effectiveTo
	}

	result := []TokenUsageBreakdownItem{}
	err = r.store.WithReadTx(ctx, func(txCtx context.Context) error {
		q := r.store.queryer(txCtx)
		switch groupKey {
		case TokenUsageBreakdownGroupProviderModel:
			var (
				rows []TokenUsageProviderModelBreakdown
				qErr error
			)
			if useEvents {
				whereSQL, args := buildUsageEventsSummaryWhere("", from.UnixMilli(), to.UnixMilli(), filter)
				rows, qErr = queryProviderModelBreakdownFromEvents(txCtx, q, whereSQL, args)
			} else {
				whereSQL, args := buildUsageDailySummaryWhere(from.Format("2006-01-02"), to.Format("2006-01-02"), filter)
				rows, qErr = queryProviderModelBreakdownFromDaily(txCtx, q, whereSQL, args)
			}
			if qErr != nil {
				return qErr
			}
			for _, pm := range rows {
				result = append(result, TokenUsageBreakdownItem{
					GroupKey:            pm.ProviderID + ":" + pm.ModelID,
					ProviderID:          pm.ProviderID,
					ProviderName:        pm.ProviderName,
					ProviderType:        pm.ProviderType,
					ModelID:             pm.ModelID,
					UncachedInputTokens: pm.UncachedInputTokens,
					InputTokens:         pm.TotalInputTokens,
					OutputTokens:        pm.OutputTokens,
					CacheReadTokens:     pm.CacheReadTokens,
					CacheCreationTokens: pm.CacheWriteTokens,
					ReasoningTokens:     pm.ReasoningTokens,
					TotalTokens:         pm.TotalTokens,
					CallCount:           pm.Requests,
					ErrorCount:          pm.ErrorRequests,
					CacheHitRatio:       pm.CacheHitRate,
					AvgLatencyMS:        pm.AvgLatencyMS,
				})
			}
			return nil

		case TokenUsageBreakdownGroupAttribution:
			var (
				items []TokenUsageBreakdownItem
				qErr  error
			)
			if useEvents {
				whereSQL, args := buildUsageEventsSummaryWhere("", from.UnixMilli(), to.UnixMilli(), filter)
				items, qErr = queryAttributionBreakdownFromEvents(txCtx, q, whereSQL, args)
			} else {
				whereSQL, args := buildUsageDailySummaryWhere(from.Format("2006-01-02"), to.Format("2006-01-02"), filter)
				items, qErr = queryAttributionBreakdownFromDaily(txCtx, q, whereSQL, args)
			}
			if qErr != nil {
				return qErr
			}
			result = items
			return nil
		default:
			return fmt.Errorf("get token usage breakdown: unsupported group_by %q: %w", groupBy, ErrInvalidInput)
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func queryProviderModelBreakdownFromDaily(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
) ([]TokenUsageProviderModelBreakdown, error) {
	modelRows, err := q.QueryContext(
		ctx,
		`SELECT
			provider_id,
			COALESCE(substr(MAX(CASE WHEN provider_name != '' THEN usage_date || printf('%020d', updated_at) || provider_name END), 31), ''),
			COALESCE(substr(MAX(CASE WHEN provider_type != '' THEN usage_date || printf('%020d', updated_at) || provider_type END), 31), ''),
			model_id,
			TOTAL(request_count),
			TOTAL(exact_usage_count),
			TOTAL(partial_usage_count),
			TOTAL(unavailable_count),
			TOTAL(cache_hit_requests),
			TOTAL(error_count),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(total_latency_ms)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY provider_id, model_id
		ORDER BY TOTAL(total_tokens) DESC, TOTAL(request_count) DESC, provider_id ASC, model_id ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query token usage by provider/model (daily): %w", err)
	}
	defer func() { _ = modelRows.Close() }()

	result := []TokenUsageProviderModelBreakdown{}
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
			(*saturatingInt64)(&item.Requests),
			(*saturatingInt64)(&item.ExactUsageRequests),
			(*saturatingInt64)(&item.PartialUsageRequests),
			(*saturatingInt64)(&item.UnavailableRequests),
			(*saturatingInt64)(&item.CacheHitRequests),
			(*saturatingInt64)(&item.ErrorRequests),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheWriteTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by provider/model (daily): %w", scanErr)
		}
		item.TotalInputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
		item.CacheHitRate = computeTokenCacheHitRate(item.CacheReadTokens, item.TotalInputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.Requests)
		result = append(result, item)
	}
	if err := modelRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage by provider/model (daily): %w", err)
	}
	return result, nil
}

func queryAttributionBreakdownFromEvents(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
) ([]TokenUsageBreakdownItem, error) {
	rows, err := q.QueryContext(
		ctx,
		`SELECT
			`+tokenUsageAttributionSQL+` AS attribution,
			COUNT(1),
			COALESCE(SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END), 0),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(latency_ms)
		FROM llm_usage_events`+whereSQL+`
		GROUP BY attribution
		ORDER BY TOTAL(total_tokens) DESC, COUNT(1) DESC, attribution ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query token usage by attribution (events): %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := []TokenUsageBreakdownItem{}
	for rows.Next() {
		var (
			item           TokenUsageBreakdownItem
			totalLatencyMS int64
		)
		if scanErr := rows.Scan(
			&item.Attribution,
			(*saturatingInt64)(&item.CallCount),
			(*saturatingInt64)(&item.ErrorCount),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheCreationTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by attribution (events): %w", scanErr)
		}
		item.GroupKey = item.Attribution
		item.InputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheCreationTokens)
		item.CacheHitRatio = computeTokenCacheHitRate(item.CacheReadTokens, item.InputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.CallCount)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage by attribution (events): %w", err)
	}
	return result, nil
}

func queryAttributionBreakdownFromDaily(
	ctx context.Context,
	q dbQueryer,
	whereSQL string,
	args []any,
) ([]TokenUsageBreakdownItem, error) {
	rows, err := q.QueryContext(
		ctx,
		`SELECT
			`+tokenUsageAttributionSQL+` AS attribution,
			TOTAL(request_count),
			TOTAL(error_count),
			TOTAL(uncached_input_tokens),
			TOTAL(cache_read_tokens),
			TOTAL(cache_write_tokens),
			TOTAL(output_tokens),
			TOTAL(reasoning_tokens),
			TOTAL(total_tokens),
			TOTAL(total_latency_ms)
		FROM llm_usage_daily`+whereSQL+`
		GROUP BY attribution
		ORDER BY TOTAL(total_tokens) DESC, TOTAL(request_count) DESC, attribution ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query token usage by attribution (daily): %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := []TokenUsageBreakdownItem{}
	for rows.Next() {
		var (
			item           TokenUsageBreakdownItem
			totalLatencyMS int64
		)
		if scanErr := rows.Scan(
			&item.Attribution,
			(*saturatingInt64)(&item.CallCount),
			(*saturatingInt64)(&item.ErrorCount),
			(*saturatingInt64)(&item.UncachedInputTokens),
			(*saturatingInt64)(&item.CacheReadTokens),
			(*saturatingInt64)(&item.CacheCreationTokens),
			(*saturatingInt64)(&item.OutputTokens),
			(*saturatingInt64)(&item.ReasoningTokens),
			(*saturatingInt64)(&item.TotalTokens),
			(*saturatingInt64)(&totalLatencyMS),
		); scanErr != nil {
			return nil, fmt.Errorf("scan token usage by attribution (daily): %w", scanErr)
		}
		item.GroupKey = item.Attribution
		item.InputTokens = SaturatingAdd3Int64(item.UncachedInputTokens, item.CacheReadTokens, item.CacheCreationTokens)
		item.CacheHitRatio = computeTokenCacheHitRate(item.CacheReadTokens, item.InputTokens)
		item.AvgLatencyMS = computeTokenAvgLatencyMS(totalLatencyMS, item.CallCount)
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage by attribution (daily): %w", err)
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
				TOTAL(uncached_input_tokens),
				TOTAL(cache_read_tokens),
				TOTAL(cache_write_tokens),
				TOTAL(output_tokens),
				TOTAL(reasoning_tokens),
				TOTAL(total_tokens),
				TOTAL(CASE WHEN purpose IN ('chat', 'rollup', 'warmer', 'title', 'auto_review') THEN total_tokens ELSE 0 END),
				TOTAL(CASE WHEN purpose = 'triage_subagent' THEN total_tokens ELSE 0 END)
			FROM llm_usage_events
			WHERE session_id = ?`,
			sessionID,
		).Scan(
			(*saturatingInt64)(&out.TotalRequests),
			(*saturatingInt64)(&out.ExactUsageRequests),
			(*saturatingInt64)(&out.PartialUsageRequests),
			(*saturatingInt64)(&out.UnavailableRequests),
			(*saturatingInt64)(&out.CacheHitRequests),
			(*saturatingInt64)(&out.ErrorRequests),
			(*saturatingInt64)(&out.UncachedInputTokens),
			(*saturatingInt64)(&out.CacheReadTokens),
			(*saturatingInt64)(&out.CacheWriteTokens),
			(*saturatingInt64)(&out.OutputTokens),
			(*saturatingInt64)(&out.ReasoningTokens),
			(*saturatingInt64)(&out.TotalTokens),
			(*saturatingInt64)(&out.DirectBranchTokens),
			(*saturatingInt64)(&out.SubagentTokens),
		); err != nil {
			return fmt.Errorf("get session token usage breakdown: aggregate: %w", err)
		}

		if out.TotalRequests == 0 {
			out.LedgerBacked = false
			return nil
		}

		out.LedgerBacked = true
		out.TotalInputTokens = SaturatingAdd3Int64(out.UncachedInputTokens, out.CacheReadTokens, out.CacheWriteTokens)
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
