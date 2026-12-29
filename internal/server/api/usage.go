package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultUsageEventLimit = 20
	maxUsageEventLimit     = 100
	maxUsageEventOffset    = 10000
	maxUsageSpan           = 366 * 24 * time.Hour

	usageRange24h    = "24h"
	usageRange7d     = "7d"
	usageRange30d    = "30d"
	usageRange90d    = "90d"
	usageRangeCustom = "custom"
)

// TokenUsageRangeDTO describes the effective time window, bucket granularity,
// and backing data source ("events" or "daily_rollup") for a usage summary query.
type TokenUsageRangeDTO struct {
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	Granularity string    `json:"granularity"`
	Source      string    `json:"source"`
}

// TokenUsageTotalsDTO exposes aggregated KPI totals and usage coverage counters.
type TokenUsageTotalsDTO struct {
	Requests             int64   `json:"requests"`
	ExactUsageRequests   int64   `json:"exact_usage_requests"`
	PartialUsageRequests int64   `json:"partial_usage_requests"`
	UnavailableRequests  int64   `json:"unavailable_requests"`
	CacheHitRequests     int64   `json:"cache_hit_requests"`
	ErrorRequests        int64   `json:"error_requests"`
	UncachedInputTokens  int64   `json:"uncached_input_tokens"`
	CacheReadTokens      int64   `json:"cache_read_tokens"`
	CacheWriteTokens     int64   `json:"cache_write_tokens"`
	TotalInputTokens     int64   `json:"total_input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	ReasoningTokens      int64   `json:"reasoning_tokens"`
	TotalTokens          int64   `json:"total_tokens"`
	CacheHitRate         float64 `json:"cache_hit_rate"`
	AvgLatencyMS         int64   `json:"avg_latency_ms"`
}

// TokenUsageSeriesPointDTO represents one hourly or daily trend bucket.
type TokenUsageSeriesPointDTO struct {
	Bucket              string  `json:"bucket"`
	Requests            int64   `json:"requests"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheWriteTokens    int64   `json:"cache_write_tokens"`
	TotalInputTokens    int64   `json:"total_input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	ReasoningTokens     int64   `json:"reasoning_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	CacheHitRate        float64 `json:"cache_hit_rate"`
}

// TokenUsagePurposeBreakdownDTO exposes aggregated metrics grouped by UsagePurpose.
type TokenUsagePurposeBreakdownDTO struct {
	Purpose              store.UsagePurpose `json:"purpose"`
	Requests             int64              `json:"requests"`
	ExactUsageRequests   int64              `json:"exact_usage_requests"`
	PartialUsageRequests int64              `json:"partial_usage_requests"`
	UnavailableRequests  int64              `json:"unavailable_requests"`
	CacheHitRequests     int64              `json:"cache_hit_requests"`
	ErrorRequests        int64              `json:"error_requests"`
	UncachedInputTokens  int64              `json:"uncached_input_tokens"`
	CacheReadTokens      int64              `json:"cache_read_tokens"`
	CacheWriteTokens     int64              `json:"cache_write_tokens"`
	TotalInputTokens     int64              `json:"total_input_tokens"`
	OutputTokens         int64              `json:"output_tokens"`
	ReasoningTokens      int64              `json:"reasoning_tokens"`
	TotalTokens          int64              `json:"total_tokens"`
	CacheHitRate         float64            `json:"cache_hit_rate"`
	AvgLatencyMS         int64              `json:"avg_latency_ms"`
}

// TokenUsageProviderModelBreakdownDTO exposes aggregated metrics grouped by (provider_id, model_id).
type TokenUsageProviderModelBreakdownDTO struct {
	ProviderID           string  `json:"provider_id"`
	ProviderName         string  `json:"provider_name"`
	ProviderType         string  `json:"provider_type"`
	ModelID              string  `json:"model_id"`
	Requests             int64   `json:"requests"`
	ExactUsageRequests   int64   `json:"exact_usage_requests"`
	PartialUsageRequests int64   `json:"partial_usage_requests"`
	UnavailableRequests  int64   `json:"unavailable_requests"`
	CacheHitRequests     int64   `json:"cache_hit_requests"`
	ErrorRequests        int64   `json:"error_requests"`
	UncachedInputTokens  int64   `json:"uncached_input_tokens"`
	CacheReadTokens      int64   `json:"cache_read_tokens"`
	CacheWriteTokens     int64   `json:"cache_write_tokens"`
	TotalInputTokens     int64   `json:"total_input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	ReasoningTokens      int64   `json:"reasoning_tokens"`
	TotalTokens          int64   `json:"total_tokens"`
	CacheHitRate         float64 `json:"cache_hit_rate"`
	AvgLatencyMS         int64   `json:"avg_latency_ms"`
}

// TokenUsageTopSessionDTO describes a top token-consuming session in the queried window.
type TokenUsageTopSessionDTO struct {
	SessionID           string     `json:"session_id"`
	Title               string     `json:"title"`
	SessionDeleted      bool       `json:"session_deleted"`
	Requests            int64      `json:"requests"`
	UncachedInputTokens int64      `json:"uncached_input_tokens"`
	CacheReadTokens     int64      `json:"cache_read_tokens"`
	CacheWriteTokens    int64      `json:"cache_write_tokens"`
	TotalInputTokens    int64      `json:"total_input_tokens"`
	OutputTokens        int64      `json:"output_tokens"`
	ReasoningTokens     int64      `json:"reasoning_tokens"`
	TotalTokens         int64      `json:"total_tokens"`
	CacheHitRate        float64    `json:"cache_hit_rate"`
	LastActivityAt      *time.Time `json:"last_activity_at,omitempty"`
}

// TokenUsageRecorderHealthDTO reports asynchronous usage recorder drop/error
// counters and event retention policy.
type TokenUsageRecorderHealthDTO struct {
	DroppedEvents     int64 `json:"dropped_events"`
	WriteErrors       int64 `json:"write_errors"`
	WriteFailedEvents int64 `json:"write_failed_events"`
	RetentionDays     int   `json:"retention_days"`
}

// TokenUsageSummaryResponse is returned by GET /api/v1/usage/summary.
type TokenUsageSummaryResponse struct {
	Range              TokenUsageRangeDTO                    `json:"range"`
	Totals             TokenUsageTotalsDTO                   `json:"totals"`
	Series             []TokenUsageSeriesPointDTO            `json:"series"`
	ByPurpose          []TokenUsagePurposeBreakdownDTO       `json:"by_purpose"`
	ByProviderModel    []TokenUsageProviderModelBreakdownDTO `json:"by_provider_model"`
	TopSessions        []TokenUsageTopSessionDTO             `json:"top_sessions"`
	TopSessionsPartial bool                                  `json:"top_sessions_partial"`
	RecorderHealth     TokenUsageRecorderHealthDTO           `json:"recorder_health"`
	ServerTime         time.Time                             `json:"server_time"`
}

// TokenUsageEventDTO represents one metadata-only append-only LLM usage event
// (strictly free of prompt/response/error bodies).
type TokenUsageEventDTO struct {
	ID                  string               `json:"id"`
	CreatedAt           time.Time            `json:"created_at"`
	UsageDate           string               `json:"usage_date"`
	Purpose             store.UsagePurpose   `json:"purpose"`
	SessionID           string               `json:"session_id,omitempty"`
	TriageRunID         string               `json:"triage_run_id,omitempty"`
	CronJobID           string               `json:"cron_job_id,omitempty"`
	ActorType           store.UsageActorType `json:"actor_type"`
	ActorID             string               `json:"actor_id,omitempty"`
	ProviderID          string               `json:"provider_id"`
	ProviderName        string               `json:"provider_name"`
	ProviderType        string               `json:"provider_type"`
	WireAPI             string               `json:"wire_api"`
	ModelID             string               `json:"model_id"`
	UncachedInputTokens int64                `json:"uncached_input_tokens"`
	CacheReadTokens     int64                `json:"cache_read_tokens"`
	CacheWriteTokens    int64                `json:"cache_write_tokens"`
	TotalInputTokens    int64                `json:"total_input_tokens"`
	OutputTokens        int64                `json:"output_tokens"`
	ReasoningTokens     int64                `json:"reasoning_tokens"`
	TotalTokens         int64                `json:"total_tokens"`
	UsageStatus         store.UsageStatus    `json:"usage_status"`
	Outcome             store.UsageOutcome   `json:"outcome"`
	StopReason          string               `json:"stop_reason,omitempty"`
	AffinityHit         bool                 `json:"affinity_hit"`
	LatencyMS           int64                `json:"latency_ms"`
}

// TokenUsageEventsResponse is returned by GET /api/v1/usage/events.
type TokenUsageEventsResponse struct {
	Items      []TokenUsageEventDTO `json:"items"`
	Total      int                  `json:"total"`
	Limit      int                  `json:"limit"`
	Offset     int                  `json:"offset"`
	ServerTime time.Time            `json:"server_time"`
}

// parseUsageTime parses RFC3339/RFC3339Nano, Unix seconds/milliseconds (via
// parseFlexibleTime), and pure UTC date strings (`YYYY-MM-DD`).
// When endOfDay is true, pure dates expand to 23:59:59.999Z so same-day
// ranges (`from=2026-12-28&to=2026-12-28`) cover the full UTC day.
func parseUsageTime(raw string, endOfDay bool) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, ErrInvalidRequest
	}
	if len(trimmed) == len("2006-01-02") {
		if d, err := time.Parse("2006-01-02", trimmed); err == nil {
			d = d.UTC()
			if endOfDay {
				return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 999_000_000, time.UTC), nil
			}
			return d, nil
		}
	}
	return parseFlexibleTime(trimmed)
}

func (s *Server) usageRecorderHealth() TokenUsageRecorderHealthDTO {
	if s.usageHealth == nil {
		return TokenUsageRecorderHealthDTO{
			DroppedEvents:     0,
			WriteErrors:       0,
			WriteFailedEvents: 0,
			RetentionDays:     usage.DefaultRetentionDays,
		}
	}
	snap := s.usageHealth.Health()
	return TokenUsageRecorderHealthDTO{
		DroppedEvents:     snap.DroppedEvents,
		WriteErrors:       snap.WriteErrors,
		WriteFailedEvents: snap.WriteFailedEvents,
		RetentionDays:     snap.RetentionDays,
	}
}

func resolveTotalInputTokens(precomputed, uncached, cacheRead, cacheWrite int64) int64 {
	if precomputed > 0 {
		return precomputed
	}
	return store.SaturatingAdd3Int64(uncached, cacheRead, cacheWrite)
}

func toTokenUsageSeriesDTOs(items []store.TokenUsageSeriesPoint) []TokenUsageSeriesPointDTO {
	out := make([]TokenUsageSeriesPointDTO, 0, len(items))
	for _, pt := range items {
		totalInput := resolveTotalInputTokens(pt.TotalInputTokens, pt.UncachedInputTokens, pt.CacheReadTokens, pt.CacheWriteTokens)
		out = append(out, TokenUsageSeriesPointDTO{
			Bucket:              pt.Bucket,
			Requests:            pt.Requests,
			UncachedInputTokens: pt.UncachedInputTokens,
			CacheReadTokens:     pt.CacheReadTokens,
			CacheWriteTokens:    pt.CacheWriteTokens,
			TotalInputTokens:    totalInput,
			OutputTokens:        pt.OutputTokens,
			ReasoningTokens:     pt.ReasoningTokens,
			TotalTokens:         pt.TotalTokens,
			CacheHitRate:        computeRateClamped(pt.CacheReadTokens, totalInput),
		})
	}
	return out
}

func toTokenUsagePurposeBreakdownDTOs(items []store.TokenUsagePurposeBreakdown) []TokenUsagePurposeBreakdownDTO {
	out := make([]TokenUsagePurposeBreakdownDTO, 0, len(items))
	for _, item := range items {
		totalInput := resolveTotalInputTokens(item.TotalInputTokens, item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
		out = append(out, TokenUsagePurposeBreakdownDTO{
			Purpose:              item.Purpose,
			Requests:             item.Requests,
			ExactUsageRequests:   item.ExactUsageRequests,
			PartialUsageRequests: item.PartialUsageRequests,
			UnavailableRequests:  item.UnavailableRequests,
			CacheHitRequests:     item.CacheHitRequests,
			ErrorRequests:        item.ErrorRequests,
			UncachedInputTokens:  item.UncachedInputTokens,
			CacheReadTokens:      item.CacheReadTokens,
			CacheWriteTokens:     item.CacheWriteTokens,
			TotalInputTokens:     totalInput,
			OutputTokens:         item.OutputTokens,
			ReasoningTokens:      item.ReasoningTokens,
			TotalTokens:          item.TotalTokens,
			CacheHitRate:         computeRateClamped(item.CacheReadTokens, totalInput),
			AvgLatencyMS:         item.AvgLatencyMS,
		})
	}
	return out
}

func toTokenUsageProviderModelBreakdownDTOs(items []store.TokenUsageProviderModelBreakdown) []TokenUsageProviderModelBreakdownDTO {
	out := make([]TokenUsageProviderModelBreakdownDTO, 0, len(items))
	for _, item := range items {
		totalInput := resolveTotalInputTokens(item.TotalInputTokens, item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
		out = append(out, TokenUsageProviderModelBreakdownDTO{
			ProviderID:           item.ProviderID,
			ProviderName:         item.ProviderName,
			ProviderType:         item.ProviderType,
			ModelID:              item.ModelID,
			Requests:             item.Requests,
			ExactUsageRequests:   item.ExactUsageRequests,
			PartialUsageRequests: item.PartialUsageRequests,
			UnavailableRequests:  item.UnavailableRequests,
			CacheHitRequests:     item.CacheHitRequests,
			ErrorRequests:        item.ErrorRequests,
			UncachedInputTokens:  item.UncachedInputTokens,
			CacheReadTokens:      item.CacheReadTokens,
			CacheWriteTokens:     item.CacheWriteTokens,
			TotalInputTokens:     totalInput,
			OutputTokens:         item.OutputTokens,
			ReasoningTokens:      item.ReasoningTokens,
			TotalTokens:          item.TotalTokens,
			CacheHitRate:         computeRateClamped(item.CacheReadTokens, totalInput),
			AvgLatencyMS:         item.AvgLatencyMS,
		})
	}
	return out
}

func toTokenUsageTopSessionDTOs(items []store.TokenUsageTopSession) []TokenUsageTopSessionDTO {
	out := make([]TokenUsageTopSessionDTO, 0, len(items))
	for _, item := range items {
		totalInput := resolveTotalInputTokens(item.TotalInputTokens, item.UncachedInputTokens, item.CacheReadTokens, item.CacheWriteTokens)
		var lastActivityAt *time.Time
		if !item.LastActivityAt.IsZero() {
			t := item.LastActivityAt.UTC()
			lastActivityAt = &t
		}
		out = append(out, TokenUsageTopSessionDTO{
			SessionID:           item.SessionID,
			Title:               item.Title,
			SessionDeleted:      item.SessionDeleted,
			Requests:            item.Requests,
			UncachedInputTokens: item.UncachedInputTokens,
			CacheReadTokens:     item.CacheReadTokens,
			CacheWriteTokens:    item.CacheWriteTokens,
			TotalInputTokens:    totalInput,
			OutputTokens:        item.OutputTokens,
			ReasoningTokens:     item.ReasoningTokens,
			TotalTokens:         item.TotalTokens,
			CacheHitRate:        computeRateClamped(item.CacheReadTokens, totalInput),
			LastActivityAt:      lastActivityAt,
		})
	}
	return out
}

func toTokenUsageEventDTO(ev *store.LLMUsageEvent) TokenUsageEventDTO {
	totalInput := store.SaturatingAdd3Int64(ev.UncachedInputTokens, ev.CacheReadTokens, ev.CacheWriteTokens)
	return TokenUsageEventDTO{
		ID:                  ev.ID,
		CreatedAt:           ev.CreatedAt.UTC(),
		UsageDate:           ev.UsageDate,
		Purpose:             ev.Purpose,
		SessionID:           ev.SessionID,
		TriageRunID:         ev.TriageRunID,
		CronJobID:           ev.CronJobID,
		ActorType:           ev.ActorType,
		ActorID:             ev.ActorID,
		ProviderID:          ev.ProviderID,
		ProviderName:        ev.ProviderName,
		ProviderType:        ev.ProviderType,
		WireAPI:             ev.WireAPI,
		ModelID:             ev.ModelID,
		UncachedInputTokens: ev.UncachedInputTokens,
		CacheReadTokens:     ev.CacheReadTokens,
		CacheWriteTokens:    ev.CacheWriteTokens,
		TotalInputTokens:    totalInput,
		OutputTokens:        ev.OutputTokens,
		ReasoningTokens:     ev.ReasoningTokens,
		TotalTokens:         ev.TotalTokens,
		UsageStatus:         ev.UsageStatus,
		Outcome:             ev.Outcome,
		StopReason:          ev.StopReason,
		AffinityHit:         ev.AffinityHit,
		LatencyMS:           ev.LatencyMS,
	}
}

func (s *Server) handleGetTokenUsageSummary(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.TokenUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "token usage repository is unavailable")
		return
	}

	q := r.URL.Query()
	rawRange := strings.ToLower(strings.TrimSpace(q.Get("range")))
	rawFrom := strings.TrimSpace(q.Get("from"))
	rawTo := strings.TrimSpace(q.Get("to"))

	if rawRange == "" {
		if rawFrom != "" || rawTo != "" {
			rawRange = usageRangeCustom
		} else {
			rawRange = usageRange7d
		}
	}

	now := s.now()
	var fromTime, toTime time.Time

	switch rawRange {
	case usageRange24h:
		toTime = now
		fromTime = toTime.Add(-24 * time.Hour)
	case usageRange7d:
		toTime = now
		fromTime = toTime.Add(-7 * 24 * time.Hour)
	case usageRange30d:
		toTime = now
		fromTime = toTime.Add(-30 * 24 * time.Hour)
	case usageRange90d:
		toTime = now
		fromTime = toTime.Add(-90 * 24 * time.Hour)
	case usageRangeCustom:
		if rawFrom == "" || rawTo == "" {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "from and to parameters are required for custom range")
			return
		}
		var err error
		fromTime, err = parseUsageTime(rawFrom, false)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid from timestamp")
			return
		}
		toTime, err = parseUsageTime(rawTo, true)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid to timestamp")
			return
		}
		if fromTime.After(toTime) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "from timestamp must not be after to timestamp")
			return
		}
		if toTime.Sub(fromTime) > maxUsageSpan {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "time range exceeds maximum supported window of 366 days")
			return
		}
	default:
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid range parameter; must be 24h, 7d, 30d, 90d, or custom")
		return
	}

	var purpose store.UsagePurpose
	if rawPurpose := strings.TrimSpace(q.Get("purpose")); rawPurpose != "" {
		cand := store.UsagePurpose(rawPurpose)
		if !cand.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid purpose parameter")
			return
		}
		purpose = cand
	}

	health := s.usageRecorderHealth()
	summary, err := s.store.TokenUsage().QuerySummary(r.Context(), store.TokenUsageSummaryFilter{
		From:          fromTime,
		To:            toTime,
		ProviderID:    strings.TrimSpace(q.Get("provider_id")),
		ModelID:       strings.TrimSpace(q.Get("model_id")),
		Purpose:       purpose,
		SessionID:     strings.TrimSpace(q.Get("session_id")),
		TriageRunID:   strings.TrimSpace(q.Get("triage_run_id")),
		CronJobID:     strings.TrimSpace(q.Get("cron_job_id")),
		RetentionDays: health.RetentionDays,
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid usage summary query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query token usage summary")
		return
	}

	topSessionsPartial := summary.TopSessionsPartial
	if !topSessionsPartial && health.RetentionDays > 0 {
		if summary.From.Before(now.UTC().AddDate(0, 0, -health.RetentionDays)) {
			topSessionsPartial = true
		}
	}

	t := summary.Totals
	totalInput := resolveTotalInputTokens(t.TotalInputTokens, t.UncachedInputTokens, t.CacheReadTokens, t.CacheWriteTokens)

	writeAPIJSON(w, http.StatusOK, TokenUsageSummaryResponse{
		Range: TokenUsageRangeDTO{
			From:        summary.From.UTC(),
			To:          summary.To.UTC(),
			Granularity: summary.Granularity,
			Source:      summary.Source,
		},
		Totals: TokenUsageTotalsDTO{
			Requests:             t.Requests,
			ExactUsageRequests:   t.ExactUsageRequests,
			PartialUsageRequests: t.PartialUsageRequests,
			UnavailableRequests:  t.UnavailableRequests,
			CacheHitRequests:     t.CacheHitRequests,
			ErrorRequests:        t.ErrorRequests,
			UncachedInputTokens:  t.UncachedInputTokens,
			CacheReadTokens:      t.CacheReadTokens,
			CacheWriteTokens:     t.CacheWriteTokens,
			TotalInputTokens:     totalInput,
			OutputTokens:         t.OutputTokens,
			ReasoningTokens:      t.ReasoningTokens,
			TotalTokens:          t.TotalTokens,
			CacheHitRate:         computeRateClamped(t.CacheReadTokens, totalInput),
			AvgLatencyMS:         t.AvgLatencyMS,
		},
		Series:             toTokenUsageSeriesDTOs(summary.Series),
		ByPurpose:          toTokenUsagePurposeBreakdownDTOs(summary.ByPurpose),
		ByProviderModel:    toTokenUsageProviderModelBreakdownDTOs(summary.ByProviderModel),
		TopSessions:        toTokenUsageTopSessionDTOs(summary.TopSessions),
		TopSessionsPartial: topSessionsPartial,
		RecorderHealth:     health,
		ServerTime:         now,
	})
}

func (s *Server) handleListTokenUsageEvents(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.TokenUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "token usage repository is unavailable")
		return
	}

	q := r.URL.Query()

	var fromTime, toTime *time.Time
	if rawFrom := strings.TrimSpace(q.Get("from")); rawFrom != "" {
		t, err := parseUsageTime(rawFrom, false)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid from timestamp")
			return
		}
		fromTime = &t
	}
	if rawTo := strings.TrimSpace(q.Get("to")); rawTo != "" {
		t, err := parseUsageTime(rawTo, true)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid to timestamp")
			return
		}
		toTime = &t
	}
	if fromTime != nil && toTime != nil {
		if fromTime.After(*toTime) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "from timestamp must not be after to timestamp")
			return
		}
		if toTime.Sub(*fromTime) > maxUsageSpan {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "time range exceeds maximum supported window of 366 days")
			return
		}
	}

	var purpose store.UsagePurpose
	if rawPurpose := strings.TrimSpace(q.Get("purpose")); rawPurpose != "" {
		cand := store.UsagePurpose(rawPurpose)
		if !cand.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid purpose parameter")
			return
		}
		purpose = cand
	}

	var usageStatus store.UsageStatus
	if rawStatus := strings.TrimSpace(q.Get("usage_status")); rawStatus != "" {
		cand := store.UsageStatus(rawStatus)
		if !cand.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid usage_status parameter")
			return
		}
		usageStatus = cand
	}

	var outcome store.UsageOutcome
	if rawOutcome := strings.TrimSpace(q.Get("outcome")); rawOutcome != "" {
		cand := store.UsageOutcome(rawOutcome)
		if !cand.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid outcome parameter")
			return
		}
		outcome = cand
	}

	limit := defaultUsageEventLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid limit parameter")
			return
		}
		if parsed > maxUsageEventLimit {
			parsed = maxUsageEventLimit
		}
		limit = parsed
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid offset parameter")
			return
		}
		if parsed > maxUsageEventOffset {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "offset exceeds maximum supported pagination window")
			return
		}
		offset = parsed
	}

	page, err := s.store.TokenUsage().ListEvents(r.Context(), store.TokenUsageEventFilter{
		From:        fromTime,
		To:          toTime,
		ProviderID:  strings.TrimSpace(q.Get("provider_id")),
		ModelID:     strings.TrimSpace(q.Get("model_id")),
		Purpose:     purpose,
		SessionID:   strings.TrimSpace(q.Get("session_id")),
		TriageRunID: strings.TrimSpace(q.Get("triage_run_id")),
		CronJobID:   strings.TrimSpace(q.Get("cron_job_id")),
		UsageStatus: usageStatus,
		Outcome:     outcome,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid usage events query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query token usage events")
		return
	}

	items := make([]TokenUsageEventDTO, 0, len(page.Items))
	for _, ev := range page.Items {
		if ev == nil {
			continue
		}
		items = append(items, toTokenUsageEventDTO(ev))
	}

	writeAPIJSON(w, http.StatusOK, TokenUsageEventsResponse{
		Items:      items,
		Total:      page.Total,
		Limit:      page.Limit,
		Offset:     page.Offset,
		ServerTime: s.now(),
	})
}
