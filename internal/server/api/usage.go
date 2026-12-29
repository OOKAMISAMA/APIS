package api

import (
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	defaultUsageEventLimit    = 20
	maxUsageEventLimit        = 100
	maxUsageEventOffset       = 10000
	defaultUsageTopLimit      = 20
	maxUsageTopLimit          = 50
	maxUsageNodeIDLen         = 128
	maxUsageAnalyticsSpanDays = 365
	maxUsageSpan              = 365 * 24 * time.Hour
	usageDayLayout            = "2006-01-02"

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
	Requests             int64    `json:"requests"`
	TotalCalls           int64    `json:"total_calls"`
	ExactUsageRequests   int64    `json:"exact_usage_requests"`
	PartialUsageRequests int64    `json:"partial_usage_requests"`
	UnavailableRequests  int64    `json:"unavailable_requests"`
	CacheHitRequests     int64    `json:"cache_hit_requests"`
	ErrorRequests        int64    `json:"error_requests"`
	UncachedInputTokens  int64    `json:"uncached_input_tokens"`
	CacheReadTokens      int64    `json:"cache_read_tokens"`
	CacheWriteTokens     int64    `json:"cache_write_tokens"`
	TotalInputTokens     int64    `json:"total_input_tokens"`
	OutputTokens         int64    `json:"output_tokens"`
	ReasoningTokens      int64    `json:"reasoning_tokens"`
	TotalTokens          int64    `json:"total_tokens"`
	CacheHitRate         float64  `json:"cache_hit_rate"`
	CacheHitRatio        *float64 `json:"cache_hit_ratio"`
	AvgLatencyMS         int64    `json:"avg_latency_ms"`
}

// TokenUsageSeriesPointDTO represents one hourly or daily trend bucket.
type TokenUsageSeriesPointDTO struct {
	Bucket              string   `json:"bucket"`
	Requests            int64    `json:"requests"`
	UncachedInputTokens int64    `json:"uncached_input_tokens"`
	CacheReadTokens     int64    `json:"cache_read_tokens"`
	CacheWriteTokens    int64    `json:"cache_write_tokens"`
	TotalInputTokens    int64    `json:"total_input_tokens"`
	OutputTokens        int64    `json:"output_tokens"`
	ReasoningTokens     int64    `json:"reasoning_tokens"`
	TotalTokens         int64    `json:"total_tokens"`
	CacheHitRate        float64  `json:"cache_hit_rate"`
	CacheHitRatio       *float64 `json:"cache_hit_ratio"`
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
	Origin              string     `json:"origin,omitempty"`
	SessionDeleted      bool       `json:"session_deleted"`
	Requests            int64      `json:"requests"`
	CallCount           int64      `json:"call_count"`
	UncachedInputTokens int64      `json:"uncached_input_tokens"`
	CacheReadTokens     int64      `json:"cache_read_tokens"`
	CacheWriteTokens    int64      `json:"cache_write_tokens"`
	TotalInputTokens    int64      `json:"total_input_tokens"`
	OutputTokens        int64      `json:"output_tokens"`
	ReasoningTokens     int64      `json:"reasoning_tokens"`
	TotalTokens         int64      `json:"total_tokens"`
	CacheHitRate        float64    `json:"cache_hit_rate"`
	CacheHitRatio       *float64   `json:"cache_hit_ratio"`
	LastActivityAt      *time.Time `json:"last_activity_at,omitempty"`
	LastActiveAt        *time.Time `json:"last_active_at,omitempty"`
}

// TokenUsageDailyPointDTO represents one UTC daily token and cache trend bucket
// returned by GET /api/v1/usage/daily.
type TokenUsageDailyPointDTO struct {
	DayUTC              string   `json:"day_utc"`
	Requests            int64    `json:"requests"`
	TotalCalls          int64    `json:"total_calls"`
	InputTokens         int64    `json:"input_tokens"`
	UncachedInputTokens int64    `json:"uncached_input_tokens"`
	CacheReadTokens     int64    `json:"cache_read_tokens"`
	CacheCreationTokens int64    `json:"cache_creation_tokens"`
	OutputTokens        int64    `json:"output_tokens"`
	ReasoningTokens     int64    `json:"reasoning_tokens"`
	TotalTokens         int64    `json:"total_tokens"`
	CacheHitRatio       *float64 `json:"cache_hit_ratio"`
}

// TokenUsageDailyResponse is returned by GET /api/v1/usage/daily.
type TokenUsageDailyResponse struct {
	From       string                    `json:"from"`
	To         string                    `json:"to"`
	Origin     string                    `json:"origin,omitempty"`
	Items      []TokenUsageDailyPointDTO `json:"items"`
	ServerTime time.Time                 `json:"server_time"`
}

// TokenUsageBreakdownItemDTO represents one grouped bucket returned by
// GET /api/v1/usage/breakdown.
type TokenUsageBreakdownItemDTO struct {
	GroupKey            string   `json:"group_key"`
	ProviderID          string   `json:"provider_id,omitempty"`
	ProviderName        string   `json:"provider_name,omitempty"`
	ProviderType        string   `json:"provider_type,omitempty"`
	ModelID             string   `json:"model_id,omitempty"`
	Attribution         string   `json:"attribution,omitempty"`
	UncachedInputTokens int64    `json:"uncached_input_tokens"`
	InputTokens         int64    `json:"input_tokens"`
	OutputTokens        int64    `json:"output_tokens"`
	CacheReadTokens     int64    `json:"cache_read_tokens"`
	CacheCreationTokens int64    `json:"cache_creation_tokens"`
	ReasoningTokens     int64    `json:"reasoning_tokens"`
	TotalTokens         int64    `json:"total_tokens"`
	CallCount           int64    `json:"call_count"`
	ErrorCount          int64    `json:"error_count"`
	CacheHitRatio       *float64 `json:"cache_hit_ratio"`
	AvgLatencyMS        int64    `json:"avg_latency_ms"`
}

// TokenUsageBreakdownResponse is returned by GET /api/v1/usage/breakdown.
type TokenUsageBreakdownResponse struct {
	From       string                       `json:"from"`
	To         string                       `json:"to"`
	GroupBy    string                       `json:"group_by"`
	Origin     string                       `json:"origin,omitempty"`
	Items      []TokenUsageBreakdownItemDTO `json:"items"`
	ServerTime time.Time                    `json:"server_time"`
}

// TokenUsageTopSessionAnalyticsDTO represents one top token-consuming session
// returned by GET /api/v1/usage/top-sessions.
type TokenUsageTopSessionAnalyticsDTO struct {
	SessionID           string     `json:"session_id"`
	Title               string     `json:"title"`
	Origin              string     `json:"origin"`
	SessionDeleted      bool       `json:"session_deleted"`
	CallCount           int64      `json:"call_count"`
	UncachedInputTokens int64      `json:"uncached_input_tokens"`
	InputTokens         int64      `json:"input_tokens"`
	CacheReadTokens     int64      `json:"cache_read_tokens"`
	CacheCreationTokens int64      `json:"cache_creation_tokens"`
	OutputTokens        int64      `json:"output_tokens"`
	ReasoningTokens     int64      `json:"reasoning_tokens"`
	TotalTokens         int64      `json:"total_tokens"`
	CacheHitRatio       *float64   `json:"cache_hit_ratio"`
	LastActiveAt        *time.Time `json:"last_active_at,omitempty"`
}

// TokenUsageTopSessionsResponse is returned by GET /api/v1/usage/top-sessions.
type TokenUsageTopSessionsResponse struct {
	From       string                             `json:"from"`
	To         string                             `json:"to"`
	Origin     string                             `json:"origin,omitempty"`
	Limit      int                                `json:"limit"`
	Items      []TokenUsageTopSessionAnalyticsDTO `json:"items"`
	ServerTime time.Time                          `json:"server_time"`
}

// ToolUsageSummaryResponse is returned by GET /api/v1/usage/tools/summary.
type ToolUsageSummaryResponse struct {
	From                   string    `json:"from"`
	To                     string    `json:"to"`
	TotalCalls             int64     `json:"total_calls"`
	OKCalls                int64     `json:"ok_calls"`
	ErrorCalls             int64     `json:"error_calls"`
	SuccessRate            float64   `json:"success_rate"`
	ExecCalls              int64     `json:"exec_calls"`
	AutoAllowCount         int64     `json:"auto_allow_count"`
	AutoAllowRate          float64   `json:"auto_allow_rate"`
	GuardInterventionCount int64     `json:"guard_intervention_count"`
	GuardInterventionRate  float64   `json:"guard_intervention_rate"`
	AvgDurationMS          int64     `json:"avg_duration_ms"`
	P95DurationMS          *int64    `json:"p95_duration_ms"`
	AvgApprovalWaitMS      int64     `json:"avg_approval_wait_ms"`
	ServerTime             time.Time `json:"server_time"`
}

// ToolUsageDailyPointDTO represents one (day_utc, tool_category) trend bucket.
type ToolUsageDailyPointDTO struct {
	DayUTC       string `json:"day_utc"`
	ToolCategory string `json:"tool_category"`
	CallCount    int64  `json:"call_count"`
	ErrorCount   int64  `json:"error_count"`
}

// ToolUsageDailyResponse is returned by GET /api/v1/usage/tools/daily.
type ToolUsageDailyResponse struct {
	From       string                   `json:"from"`
	To         string                   `json:"to"`
	Items      []ToolUsageDailyPointDTO `json:"items"`
	ServerTime time.Time                `json:"server_time"`
}

// ToolGuardFunnelResponse is returned by GET /api/v1/usage/tools/guard-funnel.
type ToolGuardFunnelResponse struct {
	From       string    `json:"from"`
	To         string    `json:"to"`
	AutoAllow  int64     `json:"auto_allow"`
	Approved   int64     `json:"approved"`
	Rejected   int64     `json:"rejected"`
	Expired    int64     `json:"expired"`
	Blocked    int64     `json:"blocked"`
	ServerTime time.Time `json:"server_time"`
}

// ToolTopCommandDTO represents one normalized command fingerprint ranking row.
type ToolTopCommandDTO struct {
	CommandKey    string  `json:"command_key"`
	CallCount     int64   `json:"call_count"`
	OKCount       int64   `json:"ok_count"`
	ErrorCount    int64   `json:"error_count"`
	SuccessRate   float64 `json:"success_rate"`
	ApprovalCount int64   `json:"approval_count"`
	ApprovalRate  float64 `json:"approval_rate"`
	AvgDurationMS int64   `json:"avg_duration_ms"`
}

// ToolTopCommandsResponse is returned by GET /api/v1/usage/tools/top-commands.
type ToolTopCommandsResponse struct {
	From       string              `json:"from"`
	To         string              `json:"to"`
	Limit      int                 `json:"limit"`
	Items      []ToolTopCommandDTO `json:"items"`
	ServerTime time.Time           `json:"server_time"`
}

// ToolTopErrorDTO represents one failure/timeout tuple ranking row.
type ToolTopErrorDTO struct {
	ToolCategory string `json:"tool_category"`
	ToolName     string `json:"tool_name"`
	CommandKey   string `json:"command_key"`
	ErrorCode    string `json:"error_code"`
	Count        int64  `json:"count"`
}

// ToolTopErrorsResponse is returned by GET /api/v1/usage/tools/top-errors.
type ToolTopErrorsResponse struct {
	From       string            `json:"from"`
	To         string            `json:"to"`
	Limit      int               `json:"limit"`
	Items      []ToolTopErrorDTO `json:"items"`
	ServerTime time.Time         `json:"server_time"`
}

// ToolTopNodeDTO represents one hotspot node ranking row.
type ToolTopNodeDTO struct {
	NodeID        string  `json:"node_id"`
	NodeName      string  `json:"node_name"`
	NodeDeleted   bool    `json:"node_deleted"`
	CallCount     int64   `json:"call_count"`
	ErrorCount    int64   `json:"error_count"`
	ErrorRate     float64 `json:"error_rate"`
	AvgDurationMS int64   `json:"avg_duration_ms"`
}

// ToolTopNodesResponse is returned by GET /api/v1/usage/tools/top-nodes.
type ToolTopNodesResponse struct {
	From       string           `json:"from"`
	To         string           `json:"to"`
	Limit      int              `json:"limit"`
	Items      []ToolTopNodeDTO `json:"items"`
	ServerTime time.Time        `json:"server_time"`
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

func isFullUTCDayUsageRange(from, to time.Time) bool {
	f, t := from.UTC(), to.UTC()
	return f.Hour() == 0 && f.Minute() == 0 && f.Second() == 0 && f.Nanosecond() == 0 &&
		t.Hour() == 23 && t.Minute() == 59 && t.Second() == 59 && t.Nanosecond() == 999_000_000
}

func exceedsMaxUsageSpan(from, to time.Time) bool {
	if isFullUTCDayUsageRange(from, to) {
		fromDay := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
		toDay := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
		return toDay.Sub(fromDay) > maxUsageSpan
	}
	return to.Sub(from) > maxUsageSpan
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

func computeOptionalRate(numerator, denominator int64) *float64 {
	if denominator <= 0 {
		return nil
	}
	v := computeRateClamped(numerator, denominator)
	return &v
}

func parseStrictUsageDay(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != len(usageDayLayout) {
		return time.Time{}, ErrInvalidRequest
	}
	d, err := time.Parse(usageDayLayout, trimmed)
	if err != nil {
		return time.Time{}, ErrInvalidRequest
	}
	return d.UTC(), nil
}

type usageDateWindow struct {
	FromDay  string
	ToDay    string
	FromTime time.Time
	ToTime   time.Time
}

// parseUsageDateWindow strictly parses optional YYYY-MM-DD from/to query
// parameters with a default window of the last 7 UTC calendar days (inclusive
// of today) and enforces from <= to and span <= 365 days.
func parseUsageDateWindow(q url.Values, now time.Time) (usageDateWindow, string) {
	rawFrom := strings.TrimSpace(q.Get("from"))
	rawTo := strings.TrimSpace(q.Get("to"))

	var fromDayTime, toDayTime time.Time
	switch {
	case rawFrom == "" && rawTo == "":
		nowUTC := now.UTC()
		toDayTime = time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
		fromDayTime = toDayTime.AddDate(0, 0, -6)
	case rawFrom == "" || rawTo == "":
		return usageDateWindow{}, "both from and to parameters are required when specifying a custom date range"
	default:
		var err error
		fromDayTime, err = parseStrictUsageDay(rawFrom)
		if err != nil {
			return usageDateWindow{}, "invalid from date; expected YYYY-MM-DD"
		}
		toDayTime, err = parseStrictUsageDay(rawTo)
		if err != nil {
			return usageDateWindow{}, "invalid to date; expected YYYY-MM-DD"
		}
	}

	if fromDayTime.After(toDayTime) {
		return usageDateWindow{}, "from date must not be after to date"
	}
	if toDayTime.Sub(fromDayTime) > time.Duration(maxUsageAnalyticsSpanDays)*24*time.Hour {
		return usageDateWindow{}, "date range exceeds maximum supported window of 365 days"
	}

	return usageDateWindow{
		FromDay:  fromDayTime.Format(usageDayLayout),
		ToDay:    toDayTime.Format(usageDayLayout),
		FromTime: fromDayTime,
		ToTime:   time.Date(toDayTime.Year(), toDayTime.Month(), toDayTime.Day(), 23, 59, 59, 999_000_000, time.UTC),
	}, ""
}

func parseUsageOrigin(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if !store.IsValidToolUsageOrigin(trimmed) {
		return "", "invalid origin parameter; must be web, mcp, cron, or triage"
	}
	return trimmed, ""
}

func parseUsageToolCategory(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if !store.IsValidToolCategory(trimmed) {
		return "", "invalid tool_category parameter; must be exec, log_inspect, skill, subagent, mcp, or other"
	}
	return trimmed, ""
}

func parseUsageNodeID(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxUsageNodeIDLen {
		return "", "node_id exceeds maximum length of 128 characters"
	}
	return trimmed, ""
}

func parseUsageTopLimit(raw string) (int, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultUsageTopLimit, ""
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed <= 0 || parsed > maxUsageTopLimit {
		return 0, "invalid limit parameter; must be an integer between 1 and 50"
	}
	return parsed, ""
}

func parseUsagePurpose(raw string) (store.UsagePurpose, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	cand := store.UsagePurpose(trimmed)
	if !cand.IsValid() {
		return "", "invalid purpose parameter"
	}
	return cand, ""
}

func parseToolUsageFilter(q url.Values, now time.Time) (store.ToolUsageFilter, string) {
	win, errMsg := parseUsageDateWindow(q, now)
	if errMsg != "" {
		return store.ToolUsageFilter{}, errMsg
	}
	origin, errMsg := parseUsageOrigin(q.Get("origin"))
	if errMsg != "" {
		return store.ToolUsageFilter{}, errMsg
	}
	category, errMsg := parseUsageToolCategory(q.Get("tool_category"))
	if errMsg != "" {
		return store.ToolUsageFilter{}, errMsg
	}
	nodeID, errMsg := parseUsageNodeID(q.Get("node_id"))
	if errMsg != "" {
		return store.ToolUsageFilter{}, errMsg
	}
	return store.ToolUsageFilter{
		FromDay:      win.FromDay,
		ToDay:        win.ToDay,
		Origin:       origin,
		NodeID:       nodeID,
		ToolCategory: category,
	}, ""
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
			CacheHitRatio:       computeOptionalRate(pt.CacheReadTokens, totalInput),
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
			Origin:              item.Origin,
			SessionDeleted:      item.SessionDeleted,
			Requests:            item.Requests,
			CallCount:           item.Requests,
			UncachedInputTokens: item.UncachedInputTokens,
			CacheReadTokens:     item.CacheReadTokens,
			CacheWriteTokens:    item.CacheWriteTokens,
			TotalInputTokens:    totalInput,
			OutputTokens:        item.OutputTokens,
			ReasoningTokens:     item.ReasoningTokens,
			TotalTokens:         item.TotalTokens,
			CacheHitRate:        computeRateClamped(item.CacheReadTokens, totalInput),
			CacheHitRatio:       computeOptionalRate(item.CacheReadTokens, totalInput),
			LastActivityAt:      lastActivityAt,
			LastActiveAt:        lastActivityAt,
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
		if exceedsMaxUsageSpan(fromTime, toTime) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "time range exceeds maximum supported window of 365 days")
			return
		}
	default:
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid range parameter; must be 24h, 7d, 30d, 90d, or custom")
		return
	}

	purpose, errMsg := parseUsagePurpose(q.Get("purpose"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	origin, errMsg := parseUsageOrigin(q.Get("origin"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	health := s.usageRecorderHealth()
	summary, err := s.store.TokenUsage().QuerySummary(r.Context(), store.TokenUsageSummaryFilter{
		From:          fromTime,
		To:            toTime,
		Origin:        origin,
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
			TotalCalls:           t.Requests,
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
			CacheHitRatio:        computeOptionalRate(t.CacheReadTokens, totalInput),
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

func aggregateSeriesToDailyPoints(series []store.TokenUsageSeriesPoint) []TokenUsageDailyPointDTO {
	if len(series) == 0 {
		return []TokenUsageDailyPointDTO{}
	}

	type dayAccum struct {
		requests       int64
		uncachedInput  int64
		cacheRead      int64
		cacheCreation  int64
		outputTokens   int64
		reasoningToken int64
		totalTokens    int64
	}
	byDay := make(map[string]*dayAccum, len(series))
	days := make([]string, 0, len(series))

	for _, pt := range series {
		day := strings.TrimSpace(pt.Bucket)
		if len(day) >= len(usageDayLayout) {
			day = day[:len(usageDayLayout)]
		}
		if day == "" {
			continue
		}
		acc, ok := byDay[day]
		if !ok {
			acc = &dayAccum{}
			byDay[day] = acc
			days = append(days, day)
		}
		acc.requests = store.SaturatingAddInt64(acc.requests, pt.Requests)
		uncached := pt.UncachedInputTokens
		if uncached < 0 {
			uncached = 0
		}
		acc.uncachedInput = store.SaturatingAddInt64(acc.uncachedInput, uncached)
		acc.cacheRead = store.SaturatingAddInt64(acc.cacheRead, pt.CacheReadTokens)
		acc.cacheCreation = store.SaturatingAddInt64(acc.cacheCreation, pt.CacheWriteTokens)
		acc.outputTokens = store.SaturatingAddInt64(acc.outputTokens, pt.OutputTokens)
		acc.reasoningToken = store.SaturatingAddInt64(acc.reasoningToken, pt.ReasoningTokens)
		acc.totalTokens = store.SaturatingAddInt64(acc.totalTokens, pt.TotalTokens)
	}

	sort.Strings(days)
	items := make([]TokenUsageDailyPointDTO, 0, len(days))
	for _, day := range days {
		acc := byDay[day]
		inputTokens := store.SaturatingAdd3Int64(acc.uncachedInput, acc.cacheRead, acc.cacheCreation)
		uncached := acc.uncachedInput
		if uncached < 0 {
			uncached = 0
		}
		// Ensure uncached_input_tokens never exceeds non-cached input tokens.
		maxUncached := inputTokens - acc.cacheRead
		if maxUncached < 0 {
			maxUncached = 0
		}
		if uncached > maxUncached {
			uncached = maxUncached
		}
		items = append(items, TokenUsageDailyPointDTO{
			DayUTC:              day,
			Requests:            acc.requests,
			TotalCalls:          acc.requests,
			InputTokens:         inputTokens,
			UncachedInputTokens: uncached,
			CacheReadTokens:     acc.cacheRead,
			CacheCreationTokens: acc.cacheCreation,
			OutputTokens:        acc.outputTokens,
			ReasoningTokens:     acc.reasoningToken,
			TotalTokens:         acc.totalTokens,
			CacheHitRatio:       computeOptionalRate(acc.cacheRead, inputTokens),
		})
	}
	return items
}

func (s *Server) handleGetTokenUsageDaily(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.TokenUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "token usage repository is unavailable")
		return
	}

	now := s.now()
	q := r.URL.Query()
	win, errMsg := parseUsageDateWindow(q, now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	origin, errMsg := parseUsageOrigin(q.Get("origin"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	purpose, errMsg := parseUsagePurpose(q.Get("purpose"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	summary, err := s.store.TokenUsage().QuerySummary(r.Context(), store.TokenUsageSummaryFilter{
		From:          win.FromTime,
		To:            win.ToTime,
		Origin:        origin,
		ProviderID:    strings.TrimSpace(q.Get("provider_id")),
		ModelID:       strings.TrimSpace(q.Get("model_id")),
		Purpose:       purpose,
		RetentionDays: s.usageRecorderHealth().RetentionDays,
	})
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid usage daily query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query daily token usage")
		return
	}

	writeAPIJSON(w, http.StatusOK, TokenUsageDailyResponse{
		From:       win.FromDay,
		To:         win.ToDay,
		Origin:     origin,
		Items:      aggregateSeriesToDailyPoints(summary.Series),
		ServerTime: now,
	})
}

func (s *Server) handleGetTokenUsageBreakdown(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.TokenUsageAnalytics() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "token usage analytics repository is unavailable")
		return
	}

	now := s.now()
	q := r.URL.Query()
	win, errMsg := parseUsageDateWindow(q, now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	origin, errMsg := parseUsageOrigin(q.Get("origin"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	purpose, errMsg := parseUsagePurpose(q.Get("purpose"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	groupBy := strings.TrimSpace(q.Get("group_by"))
	if groupBy == "" {
		groupBy = store.TokenUsageBreakdownGroupProviderModel
	}
	switch groupBy {
	case store.TokenUsageBreakdownGroupProviderModel, store.TokenUsageBreakdownGroupAttribution:
	default:
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid group_by parameter; must be provider_model or attribution")
		return
	}

	rows, err := s.store.TokenUsageAnalytics().GetTokenUsageBreakdown(r.Context(), store.TokenUsageSummaryFilter{
		From:          win.FromTime,
		To:            win.ToTime,
		Origin:        origin,
		ProviderID:    strings.TrimSpace(q.Get("provider_id")),
		ModelID:       strings.TrimSpace(q.Get("model_id")),
		Purpose:       purpose,
		RetentionDays: s.usageRecorderHealth().RetentionDays,
	}, groupBy)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid usage breakdown query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query token usage breakdown")
		return
	}

	items := make([]TokenUsageBreakdownItemDTO, 0, len(rows))
	for _, row := range rows {
		inputTokens := resolveTotalInputTokens(row.InputTokens, row.UncachedInputTokens, row.CacheReadTokens, row.CacheCreationTokens)
		items = append(items, TokenUsageBreakdownItemDTO{
			GroupKey:            row.GroupKey,
			ProviderID:          row.ProviderID,
			ProviderName:        row.ProviderName,
			ProviderType:        row.ProviderType,
			ModelID:             row.ModelID,
			Attribution:         row.Attribution,
			UncachedInputTokens: row.UncachedInputTokens,
			InputTokens:         inputTokens,
			OutputTokens:        row.OutputTokens,
			CacheReadTokens:     row.CacheReadTokens,
			CacheCreationTokens: row.CacheCreationTokens,
			ReasoningTokens:     row.ReasoningTokens,
			TotalTokens:         row.TotalTokens,
			CallCount:           row.CallCount,
			ErrorCount:          row.ErrorCount,
			CacheHitRatio:       computeOptionalRate(row.CacheReadTokens, inputTokens),
			AvgLatencyMS:        row.AvgLatencyMS,
		})
	}

	writeAPIJSON(w, http.StatusOK, TokenUsageBreakdownResponse{
		From:       win.FromDay,
		To:         win.ToDay,
		GroupBy:    groupBy,
		Origin:     origin,
		Items:      items,
		ServerTime: now,
	})
}

func (s *Server) handleGetTokenUsageTopSessions(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.TokenUsageAnalytics() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "token usage analytics repository is unavailable")
		return
	}

	now := s.now()
	q := r.URL.Query()
	win, errMsg := parseUsageDateWindow(q, now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	origin, errMsg := parseUsageOrigin(q.Get("origin"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	purpose, errMsg := parseUsagePurpose(q.Get("purpose"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	limit, errMsg := parseUsageTopLimit(q.Get("limit"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	rows, err := s.store.TokenUsageAnalytics().GetTokenUsageTopSessions(r.Context(), store.TokenUsageSummaryFilter{
		From:          win.FromTime,
		To:            win.ToTime,
		Origin:        origin,
		ProviderID:    strings.TrimSpace(q.Get("provider_id")),
		ModelID:       strings.TrimSpace(q.Get("model_id")),
		Purpose:       purpose,
		RetentionDays: s.usageRecorderHealth().RetentionDays,
	}, limit)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid usage top sessions query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query top token usage sessions")
		return
	}

	items := make([]TokenUsageTopSessionAnalyticsDTO, 0, len(rows))
	for _, row := range rows {
		inputTokens := resolveTotalInputTokens(row.TotalInputTokens, row.UncachedInputTokens, row.CacheReadTokens, row.CacheWriteTokens)
		var lastActiveAt *time.Time
		if !row.LastActivityAt.IsZero() {
			t := row.LastActivityAt.UTC()
			lastActiveAt = &t
		}
		items = append(items, TokenUsageTopSessionAnalyticsDTO{
			SessionID:           row.SessionID,
			Title:               row.Title,
			Origin:              row.Origin,
			SessionDeleted:      row.SessionDeleted,
			CallCount:           row.Requests,
			UncachedInputTokens: row.UncachedInputTokens,
			InputTokens:         inputTokens,
			CacheReadTokens:     row.CacheReadTokens,
			CacheCreationTokens: row.CacheWriteTokens,
			OutputTokens:        row.OutputTokens,
			ReasoningTokens:     row.ReasoningTokens,
			TotalTokens:         row.TotalTokens,
			CacheHitRatio:       computeOptionalRate(row.CacheReadTokens, inputTokens),
			LastActiveAt:        lastActiveAt,
		})
	}

	writeAPIJSON(w, http.StatusOK, TokenUsageTopSessionsResponse{
		From:       win.FromDay,
		To:         win.ToDay,
		Origin:     origin,
		Limit:      limit,
		Items:      items,
		ServerTime: now,
	})
}

func (s *Server) handleGetToolUsageSummary(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.ToolUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "tool usage repository is unavailable")
		return
	}

	now := s.now()
	filter, errMsg := parseToolUsageFilter(r.URL.Query(), now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	summary, err := s.store.ToolUsage().GetToolUsageSummary(r.Context(), filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid tool usage summary query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query tool usage summary")
		return
	}

	var p95 *int64
	if summary.P95DurationMS != nil {
		v := *summary.P95DurationMS
		if v < 0 {
			v = 0
		}
		p95 = &v
	}

	writeAPIJSON(w, http.StatusOK, ToolUsageSummaryResponse{
		From:                   filter.FromDay,
		To:                     filter.ToDay,
		TotalCalls:             summary.TotalCalls,
		OKCalls:                summary.OKCalls,
		ErrorCalls:             summary.ErrorCalls,
		SuccessRate:            computeRateClamped(summary.OKCalls, summary.TotalCalls),
		ExecCalls:              summary.ExecCalls,
		AutoAllowCount:         summary.AutoAllowCount,
		AutoAllowRate:          computeRateClamped(summary.AutoAllowCount, summary.ExecCalls),
		GuardInterventionCount: summary.GuardInterventionCount,
		GuardInterventionRate:  computeRateClamped(summary.GuardInterventionCount, summary.ExecCalls),
		AvgDurationMS:          summary.AvgDurationMS,
		P95DurationMS:          p95,
		AvgApprovalWaitMS:      summary.AvgApprovalWaitMS,
		ServerTime:             now,
	})
}

func (s *Server) handleGetToolUsageDaily(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.ToolUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "tool usage repository is unavailable")
		return
	}

	now := s.now()
	filter, errMsg := parseToolUsageFilter(r.URL.Query(), now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	rows, err := s.store.ToolUsage().GetToolUsageDaily(r.Context(), filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid tool usage daily query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query daily tool usage")
		return
	}

	items := make([]ToolUsageDailyPointDTO, 0, len(rows))
	for _, row := range rows {
		items = append(items, ToolUsageDailyPointDTO{
			DayUTC:       row.DayUTC,
			ToolCategory: row.ToolCategory,
			CallCount:    row.CallCount,
			ErrorCount:   row.ErrorCount,
		})
	}

	writeAPIJSON(w, http.StatusOK, ToolUsageDailyResponse{
		From:       filter.FromDay,
		To:         filter.ToDay,
		Items:      items,
		ServerTime: now,
	})
}

func (s *Server) handleGetToolGuardFunnel(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.ToolUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "tool usage repository is unavailable")
		return
	}

	now := s.now()
	filter, errMsg := parseToolUsageFilter(r.URL.Query(), now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	funnel, err := s.store.ToolUsage().GetToolGuardFunnel(r.Context(), filter)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid tool guard funnel query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query tool guard funnel")
		return
	}

	writeAPIJSON(w, http.StatusOK, ToolGuardFunnelResponse{
		From:       filter.FromDay,
		To:         filter.ToDay,
		AutoAllow:  funnel.AutoAllow,
		Approved:   funnel.Approved,
		Rejected:   funnel.Rejected,
		Expired:    funnel.Expired,
		Blocked:    funnel.Blocked,
		ServerTime: now,
	})
}

func (s *Server) handleGetToolTopCommands(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.ToolUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "tool usage repository is unavailable")
		return
	}

	now := s.now()
	q := r.URL.Query()
	filter, errMsg := parseToolUsageFilter(q, now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	limit, errMsg := parseUsageTopLimit(q.Get("limit"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	rows, err := s.store.ToolUsage().GetToolTopCommands(r.Context(), filter, limit)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid tool top commands query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query top tool commands")
		return
	}

	items := make([]ToolTopCommandDTO, 0, len(rows))
	for _, row := range rows {
		items = append(items, ToolTopCommandDTO{
			CommandKey:    row.CommandKey,
			CallCount:     row.CallCount,
			OKCount:       row.OKCount,
			ErrorCount:    row.ErrorCount,
			SuccessRate:   computeRateClamped(row.OKCount, row.CallCount),
			ApprovalCount: row.ApprovalCount,
			ApprovalRate:  computeRateClamped(row.ApprovalCount, row.CallCount),
			AvgDurationMS: row.AvgDurationMS,
		})
	}

	writeAPIJSON(w, http.StatusOK, ToolTopCommandsResponse{
		From:       filter.FromDay,
		To:         filter.ToDay,
		Limit:      limit,
		Items:      items,
		ServerTime: now,
	})
}

func (s *Server) handleGetToolTopErrors(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.ToolUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "tool usage repository is unavailable")
		return
	}

	now := s.now()
	q := r.URL.Query()
	filter, errMsg := parseToolUsageFilter(q, now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	limit, errMsg := parseUsageTopLimit(q.Get("limit"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	rows, err := s.store.ToolUsage().GetToolTopErrors(r.Context(), filter, limit)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid tool top errors query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query top tool errors")
		return
	}

	items := make([]ToolTopErrorDTO, 0, len(rows))
	for _, row := range rows {
		items = append(items, ToolTopErrorDTO{
			ToolCategory: row.ToolCategory,
			ToolName:     row.ToolName,
			CommandKey:   row.CommandKey,
			ErrorCode:    row.ErrorCode,
			Count:        row.Count,
		})
	}

	writeAPIJSON(w, http.StatusOK, ToolTopErrorsResponse{
		From:       filter.FromDay,
		To:         filter.ToDay,
		Limit:      limit,
		Items:      items,
		ServerTime: now,
	})
}

func (s *Server) handleGetToolTopNodes(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.store.ToolUsage() == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "tool usage repository is unavailable")
		return
	}

	now := s.now()
	q := r.URL.Query()
	filter, errMsg := parseToolUsageFilter(q, now)
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}
	limit, errMsg := parseUsageTopLimit(q.Get("limit"))
	if errMsg != "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, errMsg)
		return
	}

	rows, err := s.store.ToolUsage().GetToolTopNodes(r.Context(), filter, limit)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid tool top nodes query parameters")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to query top tool nodes")
		return
	}

	items := make([]ToolTopNodeDTO, 0, len(rows))
	for _, row := range rows {
		items = append(items, ToolTopNodeDTO{
			NodeID:        row.NodeID,
			NodeName:      row.NodeName,
			NodeDeleted:   row.NodeDeleted,
			CallCount:     row.CallCount,
			ErrorCount:    row.ErrorCount,
			ErrorRate:     computeRateClamped(row.ErrorCount, row.CallCount),
			AvgDurationMS: row.AvgDurationMS,
		})
	}

	writeAPIJSON(w, http.StatusOK, ToolTopNodesResponse{
		From:       filter.FromDay,
		To:         filter.ToDay,
		Limit:      limit,
		Items:      items,
		ServerTime: now,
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
		if exceedsMaxUsageSpan(*fromTime, *toTime) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequest, "time range exceeds maximum supported window of 365 days")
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
