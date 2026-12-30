package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func openTokenUsageTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	st, err := OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite(:memory:) failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func assertFloatAlmostEqual(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.8f, want %.8f", label, got, want)
	}
}

func TestTokenUsage_RecordBatchAndDailyUpsertAccumulation(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)
	repo := st.TokenUsage()

	// Empty batch is a clean no-op.
	if err := repo.RecordBatch(ctx, nil); err != nil {
		t.Fatalf("RecordBatch(nil) failed: %v", err)
	}
	if err := repo.RecordBatch(ctx, []*LLMUsageEvent{}); err != nil {
		t.Fatalf("RecordBatch(empty) failed: %v", err)
	}

	base := time.Date(2026, 12, 28, 10, 15, 0, 0, time.UTC)

	// Batch 1: test auto-ID, auto UsageDate, default ActorType, forced TotalTokens & AffinityHit recomputation.
	ev1 := &LLMUsageEvent{
		CreatedAt:           base,
		Purpose:             UsagePurposeChat,
		SessionID:           "sess_1",
		ProviderID:          "prov_openai",
		ProviderName:        "OpenAI Legacy Name",
		ProviderType:        "openai",
		WireAPI:             "openai_chat",
		ModelID:             "gpt-5",
		UncachedInputTokens: 200,
		CacheReadTokens:     800,
		CacheWriteTokens:    100,
		OutputTokens:        300,
		ReasoningTokens:     120,
		TotalTokens:         999999, // must be recomputed to 1400
		UsageStatus:         UsageStatusExact,
		Outcome:             UsageOutcomeCompleted,
		StopReason:          "stop",
		AffinityHit:         false, // must be forced true because CacheReadTokens > 0
		LatencyMS:           1000,
	}
	ev2 := &LLMUsageEvent{
		ID:                  "usg_manual_2",
		CreatedAt:           base.Add(5 * time.Minute),
		Purpose:             UsagePurposeChat,
		SessionID:           "sess_1",
		ActorType:           UsageActorUser,
		ProviderID:          "prov_openai",
		ProviderName:        "OpenAI Renamed",
		ProviderType:        "openai",
		WireAPI:             "openai_chat",
		ModelID:             "gpt-5",
		UncachedInputTokens: 150,
		CacheReadTokens:     0,
		CacheWriteTokens:    50,
		OutputTokens:        100,
		ReasoningTokens:     0,
		UsageStatus:         UsageStatusPartial,
		Outcome:             UsageOutcomeCancelled,
		StopReason:          "aborted",
		LatencyMS:           400,
	}
	if err := repo.RecordBatch(ctx, []*LLMUsageEvent{ev1, ev2}); err != nil {
		t.Fatalf("RecordBatch batch 1 failed: %v", err)
	}

	if !strings.HasPrefix(ev1.ID, "usg_") {
		t.Fatalf("ev1 auto ID = %q, want usg_ prefix", ev1.ID)
	}
	if ev1.UsageDate != "2026-12-28" || ev1.ActorType != UsageActorSystem || ev1.TotalTokens != 1400 || !ev1.AffinityHit {
		t.Fatalf("ev1 normalization mismatch: %+v", ev1)
	}

	// Batch 2: unavailable + error event with empty provider_name (must NOT blank out daily provider_name).
	ev3 := &LLMUsageEvent{
		ID:           "usg_manual_3",
		CreatedAt:    base.Add(10 * time.Minute),
		Purpose:      UsagePurposeChat,
		SessionID:    "sess_1",
		ActorType:    UsageActorUser,
		ProviderID:   "prov_openai",
		ProviderName: "",
		ProviderType: "",
		WireAPI:      "openai_chat",
		ModelID:      "gpt-5",
		UsageStatus:  UsageStatusUnavailable,
		Outcome:      UsageOutcomeError,
		StopReason:   "error",
		LatencyMS:    700,
	}
	if err := repo.RecordBatch(ctx, []*LLMUsageEvent{ev3}); err != nil {
		t.Fatalf("RecordBatch batch 2 failed: %v", err)
	}

	// Verify llm_usage_daily accumulated row directly.
	var (
		providerName     string
		providerType     string
		reqCount         int64
		exactCount       int64
		partialCount     int64
		unavailableCount int64
		cacheHitReqs     int64
		errorCount       int64
		uncachedIn       int64
		cacheRead        int64
		cacheWrite       int64
		outputTok        int64
		reasoningTok     int64
		totalTok         int64
		totalLatency     int64
	)
	if err := st.db.QueryRowContext(
		ctx,
		`SELECT
			provider_name, provider_type,
			request_count, exact_usage_count, partial_usage_count, unavailable_count,
			cache_hit_requests, error_count,
			uncached_input_tokens, cache_read_tokens, cache_write_tokens,
			output_tokens, reasoning_tokens, total_tokens, total_latency_ms
		FROM llm_usage_daily
		WHERE usage_date = '2026-12-28' AND provider_id = 'prov_openai' AND model_id = 'gpt-5' AND purpose = 'chat'`,
	).Scan(
		&providerName, &providerType,
		&reqCount, &exactCount, &partialCount, &unavailableCount,
		&cacheHitReqs, &errorCount,
		&uncachedIn, &cacheRead, &cacheWrite,
		&outputTok, &reasoningTok, &totalTok, &totalLatency,
	); err != nil {
		t.Fatalf("query llm_usage_daily: %v", err)
	}
	if providerName != "OpenAI Renamed" || providerType != "openai" {
		t.Fatalf("daily provider snapshot = (%q, %q), want (OpenAI Renamed, openai)", providerName, providerType)
	}
	if reqCount != 3 || exactCount != 1 || partialCount != 1 || unavailableCount != 1 || cacheHitReqs != 1 || errorCount != 1 {
		t.Fatalf("daily counts mismatch: req=%d exact=%d partial=%d unavail=%d cacheHit=%d err=%d",
			reqCount, exactCount, partialCount, unavailableCount, cacheHitReqs, errorCount)
	}
	if uncachedIn != 350 || cacheRead != 800 || cacheWrite != 150 || outputTok != 400 || reasoningTok != 120 || totalTok != 1700 || totalLatency != 2100 {
		t.Fatalf("daily sums mismatch: uncached=%d cr=%d cw=%d out=%d reason=%d total=%d lat=%d",
			uncachedIn, cacheRead, cacheWrite, outputTok, reasoningTok, totalTok, totalLatency)
	}

	// Verify validation rejects malformed events cleanly with ErrInvalidInput.
	invalidCases := []struct {
		name string
		ev   *LLMUsageEvent
	}{
		{name: "nil_event", ev: nil},
		{name: "invalid_purpose", ev: &LLMUsageEvent{Purpose: "bad", UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted}},
		{name: "invalid_actor", ev: &LLMUsageEvent{Purpose: UsagePurposeChat, ActorType: "ghost", UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted}},
		{name: "invalid_status", ev: &LLMUsageEvent{Purpose: UsagePurposeChat, UsageStatus: "approx", Outcome: UsageOutcomeCompleted}},
		{name: "invalid_outcome", ev: &LLMUsageEvent{Purpose: UsagePurposeChat, UsageStatus: UsageStatusExact, Outcome: "panic"}},
		{name: "negative_input", ev: &LLMUsageEvent{Purpose: UsagePurposeChat, UncachedInputTokens: -1, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted}},
		{name: "negative_latency", ev: &LLMUsageEvent{Purpose: UsagePurposeChat, LatencyMS: -5, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted}},
		{name: "reasoning_gt_output", ev: &LLMUsageEvent{Purpose: UsagePurposeChat, OutputTokens: 50, ReasoningTokens: 60, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted}},
	}
	for _, tc := range invalidCases {
		if err := repo.RecordBatch(ctx, []*LLMUsageEvent{tc.ev}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: expected ErrInvalidInput, got %v", tc.name, err)
		}
	}

	// Verify atomicity: duplicate ID in second element rolls back BOTH events and daily increments.
	dupErr := repo.RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID:                  "usg_tx_rollback_1",
			CreatedAt:           base.Add(20 * time.Minute),
			Purpose:             UsagePurposeChat,
			ProviderID:          "prov_openai",
			ModelID:             "gpt-5",
			UncachedInputTokens: 500,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
		},
		{
			ID:                  "usg_manual_2", // already exists
			CreatedAt:           base.Add(21 * time.Minute),
			Purpose:             UsagePurposeChat,
			ProviderID:          "prov_openai",
			ModelID:             "gpt-5",
			UncachedInputTokens: 500,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
		},
	})
	if !errors.Is(dupErr, ErrAlreadyExists) {
		t.Fatalf("duplicate batch expected ErrAlreadyExists, got %v", dupErr)
	}
	var afterReqCount int64
	if err := st.db.QueryRowContext(
		ctx,
		`SELECT request_count FROM llm_usage_daily WHERE usage_date = '2026-12-28' AND provider_id = 'prov_openai' AND model_id = 'gpt-5' AND purpose = 'chat'`,
	).Scan(&afterReqCount); err != nil {
		t.Fatalf("re-query daily count after rollback: %v", err)
	}
	if afterReqCount != 3 {
		t.Fatalf("daily request_count after rolled-back batch = %d, want 3", afterReqCount)
	}
}

func TestTokenUsage_DeleteSessionAndProviderImmunity(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)

	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	prov := &LLMProvider{
		ID:              "prov_del",
		Name:            "Anthropic Prod",
		ProviderType:    ProviderTypeClaude,
		WireAPI:         WireAPIAnthropicMessages,
		AuthType:        AuthTypeAPIKey,
		BaseURL:         "https://api.anthropic.com",
		APIKeyEncrypted: "enc_dummy",
		ModelID:         "claude-sonnet-4-5",
		ExtraConfigJSON: "{}",
	}
	if err := st.LLMProviders().Create(ctx, prov); err != nil {
		t.Fatalf("create provider: %v", err)
	}

	provID := prov.ID
	if err := st.Sessions().Create(ctx, &Session{
		ID:            "sess_live",
		Title:         "Live Prod Incident",
		TitleSource:   SessionTitleSourceManual,
		LLMProviderID: &provID,
		CreatedAt:     base,
		UpdatedAt:     base,
	}); err != nil {
		t.Fatalf("create sess_live: %v", err)
	}
	if err := st.Sessions().Create(ctx, &Session{
		ID:            "sess_deleted",
		Title:         "Soon Deleted Session",
		TitleSource:   SessionTitleSourceManual,
		LLMProviderID: &provID,
		CreatedAt:     base,
		UpdatedAt:     base,
	}); err != nil {
		t.Fatalf("create sess_deleted: %v", err)
	}

	if err := st.TokenUsage().RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID:                  "usg_del_1",
			CreatedAt:           base.Add(time.Minute),
			Purpose:             UsagePurposeChat,
			SessionID:           "sess_deleted",
			ActorType:           UsageActorUser,
			ProviderID:          prov.ID,
			ProviderName:        prov.Name,
			ProviderType:        string(prov.ProviderType),
			WireAPI:             string(prov.WireAPI),
			ModelID:             prov.ModelID,
			UncachedInputTokens: 1000,
			CacheReadTokens:     4000,
			OutputTokens:        500,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
			LatencyMS:           900,
		},
		{
			ID:                  "usg_live_1",
			CreatedAt:           base.Add(2 * time.Minute),
			Purpose:             UsagePurposeChat,
			SessionID:           "sess_live",
			ActorType:           UsageActorUser,
			ProviderID:          prov.ID,
			ProviderName:        prov.Name,
			ProviderType:        string(prov.ProviderType),
			WireAPI:             string(prov.WireAPI),
			ModelID:             prov.ModelID,
			UncachedInputTokens: 500,
			CacheReadTokens:     500,
			OutputTokens:        200,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
			LatencyMS:           600,
		},
	}); err != nil {
		t.Fatalf("RecordBatch failed: %v", err)
	}

	// Delete both the session and the provider.
	if err := st.Sessions().Delete(ctx, "sess_deleted"); err != nil {
		t.Fatalf("delete sess_deleted: %v", err)
	}
	if err := st.LLMProviders().Delete(ctx, prov.ID); err != nil {
		t.Fatalf("delete provider: %v", err)
	}

	// Verify zero ledger loss in both hot events and daily rollup.
	page, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{})
	if err != nil {
		t.Fatalf("ListEvents after delete: %v", err)
	}
	if page.Total != 2 {
		t.Fatalf("events total after session/provider delete = %d, want 2", page.Total)
	}

	summary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: base.Add(-time.Hour),
		To:   base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("QuerySummary after delete: %v", err)
	}
	if summary.Totals.Requests != 2 || summary.Totals.TotalTokens != 6700 {
		t.Fatalf("totals mismatch after delete: %+v", summary.Totals)
	}
	if len(summary.ByProviderModel) != 1 || summary.ByProviderModel[0].ProviderName != "Anthropic Prod" {
		t.Fatalf("provider snapshot lost after delete: %+v", summary.ByProviderModel)
	}
	if len(summary.TopSessions) != 2 {
		t.Fatalf("TopSessions len = %d, want 2", len(summary.TopSessions))
	}
	// sess_deleted consumed 5500 tokens (rank 1), sess_live consumed 1200 tokens (rank 2).
	top0 := summary.TopSessions[0]
	if top0.SessionID != "sess_deleted" || !top0.SessionDeleted || top0.Title != "" || top0.TotalTokens != 5500 {
		t.Fatalf("top0 (deleted session) mismatch: %+v", top0)
	}
	top1 := summary.TopSessions[1]
	if top1.SessionID != "sess_live" || top1.SessionDeleted || top1.Title != "Live Prod Incident" || top1.TotalTokens != 1200 {
		t.Fatalf("top1 (live session) mismatch: %+v", top1)
	}
}

func TestTokenUsage_HotVsColdRoutingAndFilters(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)

	// Place all events inside the same 24h UTC window so 24h hot query and 30d cold query
	// must produce strictly identical totals and breakdowns.
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	events := []*LLMUsageEvent{
		{
			ID:                  "usg_r1",
			CreatedAt:           now.Add(-5 * time.Hour), // 11:00Z
			Purpose:             UsagePurposeChat,
			SessionID:           "sess_a",
			ActorType:           UsageActorUser,
			ProviderID:          "p_openai",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			ModelID:             "gpt-5",
			UncachedInputTokens: 400,
			CacheReadTokens:     600,
			CacheWriteTokens:    0,
			OutputTokens:        250,
			ReasoningTokens:     100,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
			LatencyMS:           1200,
		},
		{
			ID:                  "usg_r2",
			CreatedAt:           now.Add(-3 * time.Hour), // 13:00Z
			Purpose:             UsagePurposeCron,
			TriageRunID:         "trg_cron_1",
			CronJobID:           "crn_1",
			ActorType:           UsageActorCron,
			ProviderID:          "p_claude",
			ProviderName:        "Claude",
			ProviderType:        "claude",
			ModelID:             "claude-sonnet-4-5",
			UncachedInputTokens: 200,
			CacheReadTokens:     1000,
			CacheWriteTokens:    300,
			OutputTokens:        400,
			ReasoningTokens:     0,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
			LatencyMS:           1800,
		},
		{
			ID:                  "usg_r3",
			CreatedAt:           now.Add(-3*time.Hour + 15*time.Minute), // 13:15Z (same hour bucket as r2)
			Purpose:             UsagePurposeRollup,
			SessionID:           "sess_a",
			ActorType:           UsageActorSystem,
			ProviderID:          "p_openai",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			ModelID:             "gpt-5",
			UncachedInputTokens: 100,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        50,
			ReasoningTokens:     0,
			UsageStatus:         UsageStatusPartial,
			Outcome:             UsageOutcomeError,
			LatencyMS:           600,
		},
	}
	if err := st.TokenUsage().RecordBatch(ctx, events); err != nil {
		t.Fatalf("RecordBatch failed: %v", err)
	}

	// 1. 24h window -> hot table ("events"), hourly granularity.
	hotSummary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: now.Add(-24 * time.Hour),
		To:   now,
	})
	if err != nil {
		t.Fatalf("QuerySummary 24h failed: %v", err)
	}
	if hotSummary.Source != "events" || hotSummary.Granularity != "hour" {
		t.Fatalf("24h routing = (%s, %s), want (events, hour)", hotSummary.Source, hotSummary.Granularity)
	}
	if len(hotSummary.Series) != 2 ||
		hotSummary.Series[0].Bucket != "2026-12-28T11:00:00Z" ||
		hotSummary.Series[1].Bucket != "2026-12-28T13:00:00Z" {
		t.Fatalf("24h hourly series mismatch: %+v", hotSummary.Series)
	}

	// 2. 30d window -> cold table ("daily_rollup"), daily granularity.
	coldSummary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: now.Add(-30 * 24 * time.Hour),
		To:   now,
	})
	if err != nil {
		t.Fatalf("QuerySummary 30d failed: %v", err)
	}
	if coldSummary.Source != "daily_rollup" || coldSummary.Granularity != "day" {
		t.Fatalf("30d routing = (%s, %s), want (daily_rollup, day)", coldSummary.Source, coldSummary.Granularity)
	}
	if len(coldSummary.Series) != 1 || coldSummary.Series[0].Bucket != "2026-12-28" {
		t.Fatalf("30d daily series mismatch: %+v", coldSummary.Series)
	}

	// 3. Hot vs cold totals and breakdowns must match strictly.
	if hotSummary.Totals != coldSummary.Totals {
		t.Fatalf("hot vs cold totals drift:\nhot = %+v\ncold = %+v", hotSummary.Totals, coldSummary.Totals)
	}
	if hotSummary.Totals.Requests != 3 ||
		hotSummary.Totals.ExactUsageRequests != 2 ||
		hotSummary.Totals.PartialUsageRequests != 1 ||
		hotSummary.Totals.CacheHitRequests != 2 ||
		hotSummary.Totals.ErrorRequests != 1 ||
		hotSummary.Totals.TotalInputTokens != 2600 ||
		hotSummary.Totals.OutputTokens != 700 ||
		hotSummary.Totals.ReasoningTokens != 100 ||
		hotSummary.Totals.TotalTokens != 3300 ||
		hotSummary.Totals.AvgLatencyMS != 1200 {
		t.Fatalf("unexpected totals: %+v", hotSummary.Totals)
	}
	assertFloatAlmostEqual(t, "cache_hit_rate", hotSummary.Totals.CacheHitRate, 1600.0/2600.0)

	if len(hotSummary.ByPurpose) != len(coldSummary.ByPurpose) || len(hotSummary.ByProviderModel) != len(coldSummary.ByProviderModel) {
		t.Fatalf("hot vs cold breakdown lengths differ")
	}
	for i := range hotSummary.ByPurpose {
		if hotSummary.ByPurpose[i] != coldSummary.ByPurpose[i] {
			t.Fatalf("ByPurpose[%d] hot=%+v cold=%+v", i, hotSummary.ByPurpose[i], coldSummary.ByPurpose[i])
		}
	}
	for i := range hotSummary.ByProviderModel {
		if hotSummary.ByProviderModel[i] != coldSummary.ByProviderModel[i] {
			t.Fatalf("ByProviderModel[%d] hot=%+v cold=%+v", i, hotSummary.ByProviderModel[i], coldSummary.ByProviderModel[i])
		}
	}

	// 4. 30d window WITH session_id / cron_job_id routes to hot table with daily granularity.
	sessSummary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From:      now.Add(-30 * 24 * time.Hour),
		To:        now,
		SessionID: "sess_a",
	})
	if err != nil {
		t.Fatalf("QuerySummary by session_id failed: %v", err)
	}
	if sessSummary.Source != "events" || sessSummary.Granularity != "day" {
		t.Fatalf("30d+session_id routing = (%s, %s), want (events, day)", sessSummary.Source, sessSummary.Granularity)
	}
	if sessSummary.Totals.Requests != 2 || sessSummary.Totals.TotalTokens != 1400 {
		t.Fatalf("session_id filtered totals mismatch: %+v", sessSummary.Totals)
	}

	cronSummary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From:      now.Add(-30 * 24 * time.Hour),
		To:        now,
		CronJobID: "crn_1",
	})
	if err != nil {
		t.Fatalf("QuerySummary by cron_job_id failed: %v", err)
	}
	if cronSummary.Source != "events" || cronSummary.Totals.Requests != 1 || cronSummary.Totals.TotalTokens != 1900 {
		t.Fatalf("cron_job_id filtered summary mismatch: %+v", cronSummary)
	}

	// 5. Cold table filtered by provider_id, model_id, purpose.
	filteredCold, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From:       now.Add(-30 * 24 * time.Hour),
		To:         now,
		ProviderID: "p_openai",
		ModelID:    "gpt-5",
		Purpose:    UsagePurposeChat,
	})
	if err != nil {
		t.Fatalf("QuerySummary filtered cold failed: %v", err)
	}
	if filteredCold.Source != "daily_rollup" || filteredCold.Totals.Requests != 1 || filteredCold.Totals.TotalTokens != 1250 {
		t.Fatalf("filtered cold summary mismatch: %+v", filteredCold)
	}

	// 6. Invalid windows must return ErrInvalidInput.
	if _, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: now,
		To:   now.Add(-time.Hour),
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("from > to expected ErrInvalidInput, got %v", err)
	}
	if _, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: now.Add(-366 * 24 * time.Hour),
		To:   now,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("span > 365d (366d) expected ErrInvalidInput, got %v", err)
	}
	if _, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: now.Add(-365 * 24 * time.Hour),
		To:   now,
	}); err != nil {
		t.Fatalf("exact 365d span expected nil error, got %v", err)
	}
	if _, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From:    now.Add(-time.Hour),
		To:      now,
		Purpose: "not_real",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid purpose expected ErrInvalidInput, got %v", err)
	}
}

func TestTokenUsage_GetSessionBreakdownAndForkIsolation(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)

	if _, err := st.TokenUsage().GetSessionBreakdown(ctx, "   "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty session_id expected ErrInvalidInput, got %v", err)
	}

	// Legacy / empty session with zero ledger events.
	emptyBreakdown, err := st.TokenUsage().GetSessionBreakdown(ctx, "sess_legacy_empty")
	if err != nil {
		t.Fatalf("GetSessionBreakdown empty failed: %v", err)
	}
	if emptyBreakdown.LedgerBacked || emptyBreakdown.TotalRequests != 0 ||
		emptyBreakdown.ByPurpose == nil || emptyBreakdown.ByModel == nil {
		t.Fatalf("empty breakdown mismatch: %+v", emptyBreakdown)
	}

	base := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	if err := st.Sessions().Create(ctx, &Session{
		ID:        "sess_parent",
		Title:     "Parent Session",
		CreatedAt: base,
		UpdatedAt: base,
	}); err != nil {
		t.Fatalf("create parent session: %v", err)
	}
	if err := st.Messages().Create(ctx, &Message{
		ID:        "msg_p1",
		SessionID: "sess_parent",
		Role:      RoleUser,
		Content:   "Investigate CPU spike",
		CreatedAt: base,
	}); err != nil {
		t.Fatalf("create parent message: %v", err)
	}

	// Record diverse purposes on parent session.
	if err := st.TokenUsage().RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID: "usg_p_chat", CreatedAt: base.Add(time.Second), Purpose: UsagePurposeChat,
			SessionID: "sess_parent", ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 300, CacheReadTokens: 700, OutputTokens: 200, ReasoningTokens: 50,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 800,
		},
		{
			ID: "usg_p_rollup", CreatedAt: base.Add(2 * time.Second), Purpose: UsagePurposeRollup,
			SessionID: "sess_parent", ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 100, CacheReadTokens: 0, OutputTokens: 50,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 300,
		},
		{
			ID: "usg_p_warmer", CreatedAt: base.Add(3 * time.Second), Purpose: UsagePurposeWarmer,
			SessionID: "sess_parent", ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 50, CacheReadTokens: 450, OutputTokens: 10,
			UsageStatus: UsageStatusPartial, Outcome: UsageOutcomeCompleted, LatencyMS: 200,
		},
		{
			ID: "usg_p_title", CreatedAt: base.Add(4 * time.Second), Purpose: UsagePurposeTitle,
			SessionID: "sess_parent", ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5-mini",
			UncachedInputTokens: 80, OutputTokens: 20,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 150,
		},
		{
			ID: "usg_p_subagent", CreatedAt: base.Add(5 * time.Second), Purpose: UsagePurposeTriageSubagent,
			SessionID: "sess_parent", TriageRunID: "trg_sub_1", ProviderID: "p2", ProviderName: "Claude", ProviderType: "claude", ModelID: "claude-sonnet-4-5",
			UncachedInputTokens: 400, CacheReadTokens: 600, CacheWriteTokens: 200, OutputTokens: 300,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 1100,
		},
		{
			ID: "usg_p_unavail", CreatedAt: base.Add(6 * time.Second), Purpose: UsagePurposeChat,
			SessionID: "sess_parent", ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UsageStatus: UsageStatusUnavailable, Outcome: UsageOutcomeError, LatencyMS: 500,
		},
	}); err != nil {
		t.Fatalf("record parent usage: %v", err)
	}

	// Fork parent into child session and record 1 independent event on child.
	if _, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:          "sess_parent",
		UpToMessageID:            "msg_p1",
		ExpectedMessageCount:     1,
		ExpectedSourceMessageIDs: []string{"msg_p1"},
		NewSession: &Session{
			ID:        "sess_child",
			Title:     "Child Fork",
			CreatedAt: base.Add(time.Minute),
			UpdatedAt: base.Add(time.Minute),
		},
		Messages: []*Message{
			{ID: "msg_c1", Role: RoleUser, Content: "Investigate CPU spike"},
		},
	}); err != nil {
		t.Fatalf("ForkSession failed: %v", err)
	}

	// Before child runs any LLM calls, child breakdown must be zero & LedgerBacked=false.
	childBefore, err := st.TokenUsage().GetSessionBreakdown(ctx, "sess_child")
	if err != nil {
		t.Fatalf("GetSessionBreakdown child before call: %v", err)
	}
	if childBefore.LedgerBacked || childBefore.TotalTokens != 0 {
		t.Fatalf("fork child inherited parent usage: %+v", childBefore)
	}

	if err := st.TokenUsage().RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID: "usg_c_chat", CreatedAt: base.Add(2 * time.Minute), Purpose: UsagePurposeChat,
			SessionID: "sess_child", ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 100, OutputTokens: 50,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 400,
		},
	}); err != nil {
		t.Fatalf("record child usage: %v", err)
	}

	// Verify parent breakdown:
	// DirectBranchTokens = chat(1200+0) + rollup(150) + warmer(510) + title(100) = 1960
	// SubagentTokens     = triage_subagent(1500)
	// TotalTokens        = 3460
	// TotalInputTokens   = uncached(930) + cache_read(1750) + cache_write(200) = 2880
	parentBD, err := st.TokenUsage().GetSessionBreakdown(ctx, "sess_parent")
	if err != nil {
		t.Fatalf("GetSessionBreakdown parent failed: %v", err)
	}
	if !parentBD.LedgerBacked ||
		parentBD.TotalRequests != 6 ||
		parentBD.ExactUsageRequests != 4 ||
		parentBD.PartialUsageRequests != 1 ||
		parentBD.UnavailableRequests != 1 ||
		parentBD.ErrorRequests != 1 ||
		parentBD.DirectBranchTokens != 1960 ||
		parentBD.SubagentTokens != 1500 ||
		parentBD.TotalTokens != 3460 ||
		parentBD.TotalInputTokens != 2880 ||
		parentBD.OutputTokens != 580 ||
		parentBD.ReasoningTokens != 50 {
		t.Fatalf("parent breakdown mismatch: %+v", parentBD)
	}
	assertFloatAlmostEqual(t, "parent cache_hit_rate", parentBD.CacheHitRate, 1750.0/2880.0)
	if len(parentBD.ByPurpose) != 5 {
		t.Fatalf("parent ByPurpose len = %d, want 5", len(parentBD.ByPurpose))
	}
	if len(parentBD.ByModel) != 3 {
		t.Fatalf("parent ByModel len = %d, want 3", len(parentBD.ByModel))
	}

	// Verify child breakdown only contains its own 150 tokens.
	childAfter, err := st.TokenUsage().GetSessionBreakdown(ctx, "sess_child")
	if err != nil {
		t.Fatalf("GetSessionBreakdown child after call: %v", err)
	}
	if !childAfter.LedgerBacked || childAfter.TotalRequests != 1 || childAfter.DirectBranchTokens != 150 || childAfter.SubagentTokens != 0 || childAfter.TotalTokens != 150 {
		t.Fatalf("child breakdown mismatch: %+v", childAfter)
	}
}

func TestTokenUsage_ListEventsPaginationClampingAndFilters(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)

	base := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	batch := make([]*LLMUsageEvent, 0, 25)
	for i := 0; i < 25; i++ {
		purpose := UsagePurposeChat
		status := UsageStatusExact
		outcome := UsageOutcomeCompleted
		sessID := "sess_list_1"
		triageID := ""
		cronID := ""
		if i%5 == 0 {
			purpose = UsagePurposeCron
			sessID = ""
			triageID = "trg_list_1"
			cronID = "crn_list_1"
		}
		if i%7 == 0 {
			status = UsageStatusPartial
			outcome = UsageOutcomeCancelled
		}
		batch = append(batch, &LLMUsageEvent{
			ID:                  fmt.Sprintf("usg_list_%02d", i),
			CreatedAt:           base.Add(time.Duration(i) * time.Minute),
			Purpose:             purpose,
			SessionID:           sessID,
			TriageRunID:         triageID,
			CronJobID:           cronID,
			ProviderID:          "prov_list",
			ProviderName:        "Provider List",
			ModelID:             "model_a",
			UncachedInputTokens: int64(100 + i),
			OutputTokens:        50,
			UsageStatus:         status,
			Outcome:             outcome,
			LatencyMS:           200,
		})
	}
	if err := st.TokenUsage().RecordBatch(ctx, batch); err != nil {
		t.Fatalf("RecordBatch 25 events failed: %v", err)
	}

	// Default limit (<=0 -> 20) and negative offset (-> 0).
	p1, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{Limit: 0, Offset: -10})
	if err != nil {
		t.Fatalf("ListEvents default failed: %v", err)
	}
	if p1.Total != 25 || p1.Limit != 20 || p1.Offset != 0 || len(p1.Items) != 20 {
		t.Fatalf("default page mismatch: total=%d limit=%d offset=%d len=%d", p1.Total, p1.Limit, p1.Offset, len(p1.Items))
	}
	// Must be ordered created_at DESC.
	if p1.Items[0].ID != "usg_list_24" || p1.Items[19].ID != "usg_list_05" {
		t.Fatalf("order mismatch: first=%s last=%s", p1.Items[0].ID, p1.Items[19].ID)
	}

	// Second page.
	p2, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{Limit: 20, Offset: 20})
	if err != nil {
		t.Fatalf("ListEvents page 2 failed: %v", err)
	}
	if p2.Total != 25 || len(p2.Items) != 5 || p2.Items[0].ID != "usg_list_04" || p2.Items[4].ID != "usg_list_00" {
		t.Fatalf("page 2 mismatch: total=%d len=%d", p2.Total, len(p2.Items))
	}

	// Clamping upper bounds: Limit > 100 -> 100, Offset > 10000 -> 10000.
	pClamped, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{Limit: 9999, Offset: 50000})
	if err != nil {
		t.Fatalf("ListEvents clamped failed: %v", err)
	}
	if pClamped.Limit != 100 || pClamped.Offset != 10000 || pClamped.Total != 25 || len(pClamped.Items) != 0 {
		t.Fatalf("clamped bounds mismatch: %+v", pClamped)
	}

	// Multi-dimensional filter.
	from := base.Add(5 * time.Minute)
	to := base.Add(20 * time.Minute)
	pFiltered, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{
		From:        &from,
		To:          &to,
		ProviderID:  "prov_list",
		ModelID:     "model_a",
		Purpose:     UsagePurposeCron,
		TriageRunID: "trg_list_1",
		CronJobID:   "crn_list_1",
		UsageStatus: UsageStatusExact,
		Outcome:     UsageOutcomeCompleted,
	})
	if err != nil {
		t.Fatalf("ListEvents filtered failed: %v", err)
	}
	// Indices in [5, 20] divisible by 5 are 5, 10, 15, 20 (none divisible by 7) -> 4 items.
	if pFiltered.Total != 4 || len(pFiltered.Items) != 4 {
		t.Fatalf("filtered events mismatch: total=%d len=%d", pFiltered.Total, len(pFiltered.Items))
	}

	// Invalid enum filters rejected.
	if _, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{UsageStatus: "bogus"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid usage_status expected ErrInvalidInput, got %v", err)
	}
	if _, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{Outcome: "bogus"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid outcome expected ErrInvalidInput, got %v", err)
	}
	if _, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{From: &to, To: &from}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("from > to expected ErrInvalidInput, got %v", err)
	}
}

func TestTokenUsage_PurgeEventsBeforePreservesDailyRollup(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)

	if _, err := st.TokenUsage().PurgeEventsBefore(ctx, time.Time{}, 100); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("zero cutoff expected ErrInvalidInput, got %v", err)
	}

	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	events := []*LLMUsageEvent{
		// 5 expired events before cutoff
		{ID: "usg_old_1", CreatedAt: cutoff.Add(-5 * 24 * time.Hour), Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 100, OutputTokens: 50, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
		{ID: "usg_old_2", CreatedAt: cutoff.Add(-4 * 24 * time.Hour), Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 100, OutputTokens: 50, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
		{ID: "usg_old_3", CreatedAt: cutoff.Add(-3 * 24 * time.Hour), Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 100, OutputTokens: 50, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
		{ID: "usg_old_4", CreatedAt: cutoff.Add(-2 * 24 * time.Hour), Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 100, OutputTokens: 50, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
		{ID: "usg_old_5", CreatedAt: cutoff.Add(-1 * time.Hour), Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 100, OutputTokens: 50, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
		// 2 fresh events at/after cutoff (must survive)
		{ID: "usg_new_1", CreatedAt: cutoff, Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 200, OutputTokens: 100, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
		{ID: "usg_new_2", CreatedAt: cutoff.Add(24 * time.Hour), Purpose: UsagePurposeChat, ProviderID: "p1", ModelID: "m1", UncachedInputTokens: 200, OutputTokens: 100, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted},
	}
	if err := st.TokenUsage().RecordBatch(ctx, events); err != nil {
		t.Fatalf("RecordBatch failed: %v", err)
	}

	// Purge in batches of 2: expect 2, 2, 1, 0.
	wantDeleted := []int64{2, 2, 1, 0}
	for i, want := range wantDeleted {
		deleted, err := st.TokenUsage().PurgeEventsBefore(ctx, cutoff, 2)
		if err != nil {
			t.Fatalf("PurgeEventsBefore pass %d failed: %v", i+1, err)
		}
		if deleted != want {
			t.Fatalf("PurgeEventsBefore pass %d deleted = %d, want %d", i+1, deleted, want)
		}
	}

	// Verify only the 2 fresh events remain in llm_usage_events.
	remaining, err := st.TokenUsage().ListEvents(ctx, TokenUsageEventFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents after purge: %v", err)
	}
	if remaining.Total != 2 || remaining.Items[0].ID != "usg_new_2" || remaining.Items[1].ID != "usg_new_1" {
		t.Fatalf("unexpected remaining events after purge: total=%d items=%+v", remaining.Total, remaining.Items)
	}

	// Verify llm_usage_daily still holds ALL 7 events' aggregated totals untouched!
	dailySummary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From: cutoff.Add(-10 * 24 * time.Hour),
		To:   cutoff.Add(5 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("QuerySummary after purge: %v", err)
	}
	if dailySummary.Source != "daily_rollup" {
		t.Fatalf("summary source = %q, want daily_rollup", dailySummary.Source)
	}
	// 5 * 150 + 2 * 300 = 1350 total tokens across 7 requests.
	if dailySummary.Totals.Requests != 7 || dailySummary.Totals.TotalTokens != 1350 {
		t.Fatalf("llm_usage_daily was affected by purge: %+v", dailySummary.Totals)
	}
}

// TestM01_M12_DailyRollupUTCDayBoundaryAlignmentAndTopSessionsPartial verifies:
//   - M-01: When QuerySummary routes to daily_rollup (>48h), effective From/To are aligned
//     to UTC day boundaries [00:00:00Z .. 23:59:59.999Z] and queryTopSessionsFromEvents
//     uses the exact same effective window, eliminating totals vs top_sessions divergence.
//   - M-12: TopSessionsPartial is true when effective From precedes now - RetentionDays
//     (with RetentionDays > 0), and false when within retention or retention disabled.
func TestM01_M12_DailyRollupUTCDayBoundaryAlignmentAndTopSessionsPartial(t *testing.T) {
	ctx := context.Background()
	st := openTestSQLite(t)

	sessID := "sess_m01_boundary"
	if err := st.Sessions().Create(ctx, &Session{
		ID:        sessID,
		Title:     "Boundary Session",
		CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	// Event on boundary start date BEFORE 09:00Z (at 02:00Z), event inside [09:00Z..], and event on end date AFTER 09:00Z (at 18:00Z).
	events := []*LLMUsageEvent{
		{
			ID: "usg_m01_early", CreatedAt: time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC),
			Purpose: UsagePurposeChat, SessionID: sessID, ActorType: UsageActorUser,
			ProviderID: "p1", ProviderName: "P1", ProviderType: "openai", WireAPI: "chat", ModelID: "gpt-4o",
			UncachedInputTokens: 700, OutputTokens: 300, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
		{
			ID: "usg_m01_mid", CreatedAt: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			Purpose: UsagePurposeChat, SessionID: sessID, ActorType: UsageActorUser,
			ProviderID: "p1", ProviderName: "P1", ProviderType: "openai", WireAPI: "chat", ModelID: "gpt-4o",
			UncachedInputTokens: 70, OutputTokens: 30, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
		{
			ID: "usg_m01_late", CreatedAt: time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC),
			Purpose: UsagePurposeChat, SessionID: sessID, ActorType: UsageActorUser,
			ProviderID: "p1", ProviderName: "P1", ProviderType: "openai", WireAPI: "chat", ModelID: "gpt-4o",
			UncachedInputTokens: 7, OutputTokens: 3, UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
	}
	if err := st.TokenUsage().RecordBatch(ctx, events); err != nil {
		t.Fatalf("RecordBatch: %v", err)
	}

	summary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From:          time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC),
		To:            time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC),
		RetentionDays: 3,
	})
	if err != nil {
		t.Fatalf("QuerySummary: %v", err)
	}
	if summary.Source != "daily_rollup" {
		t.Fatalf("Source = %q, want daily_rollup", summary.Source)
	}
	wantFrom := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 12, 27, 23, 59, 59, 999_000_000, time.UTC)
	if !summary.From.Equal(wantFrom) || !summary.To.Equal(wantTo) {
		t.Fatalf("M-01 aligned range = [%s, %s], want [%s, %s]",
			summary.From.Format(time.RFC3339Nano), summary.To.Format(time.RFC3339Nano),
			wantFrom.Format(time.RFC3339Nano), wantTo.Format(time.RFC3339Nano))
	}
	if summary.Totals.Requests != 3 || summary.Totals.TotalTokens != 1110 {
		t.Fatalf("M-01 totals = %+v, want requests=3 total_tokens=1110", summary.Totals)
	}
	if len(summary.TopSessions) != 1 || summary.TopSessions[0].Requests != 3 || summary.TopSessions[0].TotalTokens != 1110 {
		t.Fatalf("M-01 top_sessions diverged from totals: %+v", summary.TopSessions)
	}
	// M-12: RetentionDays=3 -> From (2026-12-20) is before now-3d -> TopSessionsPartial must be true.
	if !summary.TopSessionsPartial {
		t.Fatalf("M-12: expected TopSessionsPartial=true when From precedes now - RetentionDays")
	}

	// M-12: When RetentionDays=0 (disabled), TopSessionsPartial must be false.
	noRetentionSummary, err := st.TokenUsage().QuerySummary(ctx, TokenUsageSummaryFilter{
		From:          time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC),
		To:            time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC),
		RetentionDays: 0,
	})
	if err != nil {
		t.Fatalf("QuerySummary(RetentionDays=0): %v", err)
	}
	if noRetentionSummary.TopSessionsPartial {
		t.Fatalf("M-12: expected TopSessionsPartial=false when RetentionDays=0")
	}
}

// TestR2M03_SingleEventCapDailySaturationAndOverflowSafeSummary verifies all three
// defense-in-depth layers for R2-M-03:
//  1. Single-event token/latency caps reject extreme values with ErrInvalidInput.
//  2. Daily rollup UPSERT saturates at math.MaxInt64 without promoting to REAL or overflowing.
//  3. QuerySummary (hot events & cold daily) and GetSessionBreakdown safely scan extreme
//     legacy rows without SQLite "integer overflow" or float64 Scan errors.
func TestR2M03_SingleEventCapDailySaturationAndOverflowSafeSummary(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)
	repo := st.TokenUsage()

	// Layer 1: Single-event cap rejects math.MaxInt64 and > MaxSingleEventTokens.
	overCapCases := []struct {
		name string
		ev   *LLMUsageEvent
	}{
		{
			name: "max_int64_uncached",
			ev: &LLMUsageEvent{
				Purpose: UsagePurposeChat, UncachedInputTokens: math.MaxInt64,
				UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
			},
		},
		{
			name: "over_cap_cache_read",
			ev: &LLMUsageEvent{
				Purpose: UsagePurposeChat, CacheReadTokens: MaxSingleEventTokens + 1,
				UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
			},
		},
		{
			name: "over_cap_output",
			ev: &LLMUsageEvent{
				Purpose: UsagePurposeChat, OutputTokens: MaxSingleEventTokens + 1,
				UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
			},
		},
		{
			name: "over_cap_latency",
			ev: &LLMUsageEvent{
				Purpose: UsagePurposeChat, LatencyMS: MaxSingleEventLatencyMS + 1,
				UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
			},
		},
	}
	for _, tc := range overCapCases {
		if err := ValidateTokenUsageEvent(tc.ev); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ValidateTokenUsageEvent(%s) = %v, want ErrInvalidInput", tc.name, err)
		}
		if err := repo.RecordBatch(ctx, []*LLMUsageEvent{tc.ev}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("RecordBatch(%s) = %v, want ErrInvalidInput", tc.name, err)
		}
	}

	// Layer 2: Daily rollup UPSERT saturates cleanly at math.MaxInt64.
	now := time.Now().UTC().Truncate(time.Second)
	usageDate := now.Format("2006-01-02")
	nearMax := int64(math.MaxInt64) - 50
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO llm_usage_daily (
			usage_date, provider_id, provider_name, provider_type, model_id, purpose,
			request_count, exact_usage_count, partial_usage_count, unavailable_count,
			cache_hit_requests, error_count,
			uncached_input_tokens, cache_read_tokens, cache_write_tokens,
			output_tokens, reasoning_tokens, total_tokens, total_latency_ms, updated_at
		) VALUES (?, 'prov_sat', 'Sat', 'openai', 'gpt-5', 'chat', 1, 1, 0, 0, 0, 0, ?, 0, 0, 0, 0, ?, ?, ?)`,
		usageDate, nearMax, nearMax, nearMax, now.UnixMilli(),
	); err != nil {
		t.Fatalf("seed near-max daily row: %v", err)
	}

	if err := repo.RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID: "usg_r2m03_sat_1", CreatedAt: now, Purpose: UsagePurposeChat,
			SessionID: "sess_r2m03_sat", ActorType: UsageActorUser,
			ProviderID: "prov_sat", ProviderName: "Sat", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 200, OutputTokens: 50,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 100,
		},
	}); err != nil {
		t.Fatalf("RecordBatch into near-max daily row failed: %v", err)
	}

	var storedType string
	var storedUncached, storedTotal int64
	if err := st.db.QueryRowContext(ctx, `
		SELECT typeof(uncached_input_tokens), uncached_input_tokens, total_tokens
		FROM llm_usage_daily
		WHERE usage_date = ? AND provider_id = 'prov_sat' AND model_id = 'gpt-5' AND purpose = 'chat'`,
		usageDate,
	).Scan(&storedType, &storedUncached, &storedTotal); err != nil {
		t.Fatalf("query saturated daily row: %v", err)
	}
	if storedType != "integer" || storedUncached != math.MaxInt64 || storedTotal != math.MaxInt64 {
		t.Fatalf("daily UPSERT saturation failed: typeof=%q uncached=%d total=%d, want integer/MaxInt64",
			storedType, storedUncached, storedTotal)
	}

	// Layer 3: Legacy MaxInt64 rows in BOTH events and daily tables must never trigger
	// SQLite "integer overflow" or float64 Scan errors during QuerySummary / GetSessionBreakdown.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO llm_usage_events (
			id, created_at, usage_date, purpose, session_id, triage_run_id, cron_job_id,
			actor_type, actor_id, provider_id, provider_name, provider_type, wire_api, model_id,
			uncached_input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reasoning_tokens, total_tokens,
			usage_status, outcome, stop_reason, affinity_hit, latency_ms
		) VALUES ('usg_r2m03_legacy_max', ?, ?, 'chat', 'sess_r2m03_sat', '', '',
			'user', '', 'prov_sat', 'Sat', 'openai', 'openai_chat', 'gpt-5',
			?, 0, 0, 0, 0, ?, 'exact', 'completed', 'stop', 0, ?)`,
		now.Add(-time.Minute).UnixMilli(), usageDate, int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64),
	); err != nil {
		t.Fatalf("seed legacy MaxInt64 event row: %v", err)
	}

	hotSum, err := repo.QuerySummary(ctx, TokenUsageSummaryFilter{From: now.Add(-24 * time.Hour), To: now.Add(time.Minute)})
	if err != nil {
		t.Fatalf("QuerySummary(hot) failed on legacy MaxInt64 rows: %v", err)
	}
	if hotSum.Totals.UncachedInputTokens != math.MaxInt64 || hotSum.Totals.TotalTokens != math.MaxInt64 {
		t.Fatalf("QuerySummary(hot) saturation mismatch: %+v", hotSum.Totals)
	}

	coldSum, err := repo.QuerySummary(ctx, TokenUsageSummaryFilter{From: now.Add(-30 * 24 * time.Hour), To: now.Add(time.Minute)})
	if err != nil {
		t.Fatalf("QuerySummary(cold) failed on saturated daily rows: %v", err)
	}
	if coldSum.Totals.UncachedInputTokens != math.MaxInt64 || coldSum.Totals.TotalTokens != math.MaxInt64 {
		t.Fatalf("QuerySummary(cold) saturation mismatch: %+v", coldSum.Totals)
	}

	bd, err := repo.GetSessionBreakdown(ctx, "sess_r2m03_sat")
	if err != nil {
		t.Fatalf("GetSessionBreakdown failed on legacy MaxInt64 rows: %v", err)
	}
	if bd.UncachedInputTokens != math.MaxInt64 || bd.TotalTokens != math.MaxInt64 {
		t.Fatalf("GetSessionBreakdown saturation mismatch: %+v", bd)
	}
}

func TestTokenUsage_GetTopSessionsForkIsolationOriginAndLimitClamping(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)
	repo := st.TokenUsageAnalytics()

	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	// Create parent session, fork child session, plus a triage-only session.
	for _, s := range []*Session{
		{ID: "sess_parent_top", Title: "Parent Incident", CreatedAt: base, UpdatedAt: base},
		{ID: "sess_triage_only", Title: "Subagent Only", CreatedAt: base, UpdatedAt: base},
		{ID: "sess_deleted_top", Title: "Will Be Deleted", CreatedAt: base, UpdatedAt: base},
	} {
		if err := st.Sessions().Create(ctx, s); err != nil {
			t.Fatalf("create session %s: %v", s.ID, err)
		}
	}
	if err := st.Messages().Create(ctx, &Message{
		ID:        "msg_top_p1",
		SessionID: "sess_parent_top",
		Role:      RoleUser,
		Content:   "Check memory pressure",
		CreatedAt: base,
	}); err != nil {
		t.Fatalf("create parent message: %v", err)
	}

	if _, err := st.Sessions().ForkSession(ctx, ForkSessionParams{
		SourceSessionID:          "sess_parent_top",
		UpToMessageID:            "msg_top_p1",
		ExpectedMessageCount:     1,
		ExpectedSourceMessageIDs: []string{"msg_top_p1"},
		NewSession: &Session{
			ID:        "sess_fork_child",
			Title:     "Child Fork",
			CreatedAt: base.Add(time.Minute),
			UpdatedAt: base.Add(time.Minute),
		},
		Messages: []*Message{
			{ID: "msg_top_c1", Role: RoleUser, Content: "Check memory pressure"},
		},
	}); err != nil {
		t.Fatalf("ForkSession failed: %v", err)
	}

	if err := repo.RecordBatch(ctx, []*LLMUsageEvent{
		{
			ID: "usg_ts_parent", CreatedAt: base.Add(2 * time.Minute), Purpose: UsagePurposeChat,
			SessionID: "sess_parent_top", ActorType: UsageActorUser,
			ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 1000, CacheReadTokens: 3000, OutputTokens: 1000,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
		{
			ID: "usg_ts_child", CreatedAt: base.Add(3 * time.Minute), Purpose: UsagePurposeChat,
			SessionID: "sess_fork_child", ActorType: UsageActorUser,
			ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 100, CacheReadTokens: 100, OutputTokens: 50,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
		{
			ID: "usg_ts_triage", CreatedAt: base.Add(4 * time.Minute), Purpose: UsagePurposeTriageSubagent,
			SessionID: "sess_triage_only", TriageRunID: "trg_1", ActorType: UsageActorSystem,
			ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 400, CacheReadTokens: 600, OutputTokens: 200,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
		{
			ID: "usg_ts_deleted", CreatedAt: base.Add(5 * time.Minute), Purpose: UsagePurposeTriageExternal,
			SessionID: "sess_deleted_top", ActorType: UsageActorServiceToken,
			ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 500, CacheReadTokens: 1500, OutputTokens: 500,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
		{
			// Empty session_id (e.g. standalone cron) MUST be excluded from TopSessions.
			ID: "usg_ts_empty_sess", CreatedAt: base.Add(6 * time.Minute), Purpose: UsagePurposeCron,
			SessionID: "", CronJobID: "crn_bg", ActorType: UsageActorCron,
			ProviderID: "p1", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 99999, OutputTokens: 1000,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted,
		},
	}); err != nil {
		t.Fatalf("RecordBatch failed: %v", err)
	}

	if err := st.Sessions().Delete(ctx, "sess_deleted_top"); err != nil {
		t.Fatalf("delete sess_deleted_top: %v", err)
	}

	filter := TokenUsageSummaryFilter{From: base.Add(-time.Hour), To: base.Add(time.Hour)}
	top, err := repo.GetTokenUsageTopSessions(ctx, filter, 10)
	if err != nil {
		t.Fatalf("GetTokenUsageTopSessions failed: %v", err)
	}
	if len(top) != 4 {
		t.Fatalf("top sessions len = %d, want 4: %+v", len(top), top)
	}

	// Ranked by actual per-session TotalTokens DESC (child fork is 250, NOT 5000+250).
	if top[0].SessionID != "sess_parent_top" || top[0].TotalTokens != 5000 || top[0].Origin != ToolUsageOriginWeb || top[0].Title != "Parent Incident" {
		t.Fatalf("top[0] mismatch: %+v", top[0])
	}
	if top[1].SessionID != "sess_deleted_top" || top[1].TotalTokens != 2500 || top[1].Origin != ToolUsageOriginMCP || !top[1].SessionDeleted {
		t.Fatalf("top[1] mismatch: %+v", top[1])
	}
	if top[2].SessionID != "sess_triage_only" || top[2].TotalTokens != 1200 || top[2].Origin != ToolUsageOriginTriage {
		t.Fatalf("top[2] mismatch: %+v", top[2])
	}
	if top[3].SessionID != "sess_fork_child" || top[3].TotalTokens != 250 || top[3].Origin != ToolUsageOriginWeb {
		t.Fatalf("top[3] (fork child) mismatch: %+v", top[3])
	}

	// Origin filter: triage returns sess_triage_only and sess_deleted_top (triage_subagent + triage_external).
	triageTop, err := repo.GetTokenUsageTopSessions(ctx, TokenUsageSummaryFilter{
		From:   base.Add(-time.Hour),
		To:     base.Add(time.Hour),
		Origin: ToolUsageOriginTriage,
	}, 10)
	if err != nil {
		t.Fatalf("GetTokenUsageTopSessions(origin=triage) failed: %v", err)
	}
	if len(triageTop) != 2 {
		t.Fatalf("triage top sessions len = %d, want 2: %+v", len(triageTop), triageTop)
	}

	// Limit clamping: seed 60 distinct sessions, verify limit=0 -> 20 and limit=200 -> 50.
	many := make([]*LLMUsageEvent, 0, 60)
	for i := 0; i < 60; i++ {
		many = append(many, &LLMUsageEvent{
			ID:                  fmt.Sprintf("usg_ts_many_%02d", i),
			CreatedAt:           base.Add(10 * time.Minute),
			Purpose:             UsagePurposeChat,
			SessionID:           fmt.Sprintf("sess_many_%02d", i),
			ActorType:           UsageActorUser,
			ProviderID:          "p1",
			ModelID:             "gpt-5",
			UncachedInputTokens: int64(10 + i),
			OutputTokens:        10,
			UsageStatus:         UsageStatusExact,
			Outcome:             UsageOutcomeCompleted,
		})
	}
	if err := repo.RecordBatch(ctx, many); err != nil {
		t.Fatalf("RecordBatch 60 sessions failed: %v", err)
	}
	if got, err := repo.GetTokenUsageTopSessions(ctx, filter, 0); err != nil || len(got) != 20 {
		t.Fatalf("limit=0 expected default 20, got len=%d err=%v", len(got), err)
	}
	if got, err := repo.GetTokenUsageTopSessions(ctx, filter, 200); err != nil || len(got) != 50 {
		t.Fatalf("limit=200 expected clamped 50, got len=%d err=%v", len(got), err)
	}
	if got, err := repo.GetTokenUsageTopSessions(ctx, filter, 3); err != nil || len(got) != 3 {
		t.Fatalf("limit=3 expected 3, got len=%d err=%v", len(got), err)
	}
}

func TestTokenUsage_GetBreakdownProviderModelAndAttribution(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)
	repo := st.TokenUsageAnalytics()

	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	events := []*LLMUsageEvent{
		{
			ID: "usg_bd_1", CreatedAt: now.Add(-2 * time.Hour), Purpose: UsagePurposeChat,
			SessionID: "sess_1", ActorType: UsageActorUser,
			ProviderID: "p_openai", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 300, CacheReadTokens: 700, CacheWriteTokens: 0, OutputTokens: 200,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 600,
		},
		{
			ID: "usg_bd_2", CreatedAt: now.Add(-90 * time.Minute), Purpose: UsagePurposeTriageSubagent,
			SessionID: "sess_1", TriageRunID: "trg_1", ActorType: UsageActorSystem,
			ProviderID: "p_claude", ProviderName: "Claude", ProviderType: "claude", ModelID: "claude-sonnet-4-5",
			UncachedInputTokens: 200, CacheReadTokens: 600, CacheWriteTokens: 200, OutputTokens: 300,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 900,
		},
		{
			ID: "usg_bd_3", CreatedAt: now.Add(-60 * time.Minute), Purpose: UsagePurposeTriageExternal,
			TriageRunID: "trg_2", ActorType: UsageActorServiceToken,
			ProviderID: "p_claude", ProviderName: "Claude", ProviderType: "claude", ModelID: "claude-sonnet-4-5",
			UncachedInputTokens: 100, CacheReadTokens: 400, CacheWriteTokens: 0, OutputTokens: 100,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeError, LatencyMS: 300,
		},
		{
			ID: "usg_bd_4", CreatedAt: now.Add(-30 * time.Minute), Purpose: UsagePurposeWarmer,
			SessionID: "sess_1", ActorType: UsageActorSystem,
			ProviderID: "p_openai", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 50, CacheReadTokens: 150, CacheWriteTokens: 0, OutputTokens: 10,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 200,
		},
		{
			ID: "usg_bd_5", CreatedAt: now.Add(-15 * time.Minute), Purpose: UsagePurposeCron,
			CronJobID: "crn_1", ActorType: UsageActorCron,
			ProviderID: "p_openai", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-5",
			UncachedInputTokens: 100, CacheReadTokens: 0, CacheWriteTokens: 0, OutputTokens: 50,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 400,
		},
	}
	if err := repo.RecordBatch(ctx, events); err != nil {
		t.Fatalf("RecordBatch failed: %v", err)
	}

	hotFilter := TokenUsageSummaryFilter{From: now.Add(-24 * time.Hour), To: now}
	coldFilter := TokenUsageSummaryFilter{From: now.Add(-30 * 24 * time.Hour), To: now}

	// 1. groupBy = "provider_model" (hot vs cold must match strictly).
	pmHot, err := repo.GetTokenUsageBreakdown(ctx, hotFilter, TokenUsageBreakdownGroupProviderModel)
	if err != nil {
		t.Fatalf("GetTokenUsageBreakdown(provider_model, hot) failed: %v", err)
	}
	pmCold, err := repo.GetTokenUsageBreakdown(ctx, coldFilter, TokenUsageBreakdownGroupProviderModel)
	if err != nil {
		t.Fatalf("GetTokenUsageBreakdown(provider_model, cold) failed: %v", err)
	}
	if len(pmHot) != 2 || len(pmCold) != 2 {
		t.Fatalf("provider_model len mismatch: hot=%d cold=%d", len(pmHot), len(pmCold))
	}
	for i := range pmHot {
		if pmHot[i] != pmCold[i] {
			t.Fatalf("provider_model[%d] hot vs cold drift:\nhot = %+v\ncold = %+v", i, pmHot[i], pmCold[i])
		}
	}
	// Claude has total=1300+600=1900, input=1500, cache_read=1000, cache_creation=200, calls=2, errors=1.
	if pmHot[0].ProviderID != "p_claude" || pmHot[0].ModelID != "claude-sonnet-4-5" ||
		pmHot[0].InputTokens != 1500 || pmHot[0].OutputTokens != 400 ||
		pmHot[0].CacheReadTokens != 1000 || pmHot[0].CacheCreationTokens != 200 ||
		pmHot[0].CallCount != 2 || pmHot[0].ErrorCount != 1 {
		t.Fatalf("provider_model[0] mismatch: %+v", pmHot[0])
	}
	assertFloatAlmostEqual(t, "claude cache_hit_ratio", pmHot[0].CacheHitRatio, 1000.0/1500.0)

	// 2. groupBy = "attribution" (triage merges triage_subagent + triage_external; warmer maps to other).
	attrHot, err := repo.GetTokenUsageBreakdown(ctx, hotFilter, TokenUsageBreakdownGroupAttribution)
	if err != nil {
		t.Fatalf("GetTokenUsageBreakdown(attribution, hot) failed: %v", err)
	}
	attrCold, err := repo.GetTokenUsageBreakdown(ctx, coldFilter, TokenUsageBreakdownGroupAttribution)
	if err != nil {
		t.Fatalf("GetTokenUsageBreakdown(attribution, cold) failed: %v", err)
	}
	if len(attrHot) != 4 || len(attrCold) != 4 {
		t.Fatalf("attribution len mismatch: hot=%+v cold=%+v", attrHot, attrCold)
	}
	for i := range attrHot {
		if attrHot[i] != attrCold[i] {
			t.Fatalf("attribution[%d] hot vs cold drift:\nhot = %+v\ncold = %+v", i, attrHot[i], attrCold[i])
		}
	}
	// Ranked DESC by total tokens: triage(1900), chat(1200), other(210), cron(150).
	if attrHot[0].Attribution != "triage" || attrHot[0].CallCount != 2 || attrHot[0].ErrorCount != 1 || attrHot[0].CacheCreationTokens != 200 {
		t.Fatalf("attribution[0] (triage) mismatch: %+v", attrHot[0])
	}
	if attrHot[1].Attribution != "chat" || attrHot[1].CallCount != 1 {
		t.Fatalf("attribution[1] (chat) mismatch: %+v", attrHot[1])
	}
	if attrHot[2].Attribution != "other" || attrHot[2].CallCount != 1 {
		t.Fatalf("attribution[2] (other) mismatch: %+v", attrHot[2])
	}
	if attrHot[3].Attribution != "cron" || attrHot[3].CallCount != 1 {
		t.Fatalf("attribution[3] (cron) mismatch: %+v", attrHot[3])
	}

	// 3. Invalid groupBy or invalid Origin strictly rejected with ErrInvalidInput.
	if _, err := repo.GetTokenUsageBreakdown(ctx, hotFilter, "purpose; DROP TABLE llm_usage_daily"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid groupBy expected ErrInvalidInput, got %v", err)
	}
	if _, err := repo.GetTokenUsageBreakdown(ctx, TokenUsageSummaryFilter{
		From:   now.Add(-24 * time.Hour),
		To:     now,
		Origin: "bogus",
	}, TokenUsageBreakdownGroupAttribution); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid origin expected ErrInvalidInput, got %v", err)
	}
}

func TestTokenUsage_AutoReview_WebOriginAndAttribution(t *testing.T) {
	ctx := context.Background()
	st := openTokenUsageTestStore(t)
	repo := st.TokenUsageAnalytics()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if err := st.Sessions().Create(ctx, &Session{
		ID:        "sess_ar_store",
		Title:     "Auto Review Store Session",
		CreatedAt: now.Add(-2 * time.Hour),
		UpdatedAt: now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	events := []*LLMUsageEvent{
		{
			ID: "usg_ar_store_1", CreatedAt: now.Add(-20 * time.Minute), Purpose: UsagePurposeAutoReview,
			SessionID: "sess_ar_store", ActorType: UsageActorSystem,
			ProviderID: "p_openai", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-4o-mini",
			UncachedInputTokens: 320, CacheReadTokens: 0, CacheWriteTokens: 0, OutputTokens: 80,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 180,
		},
		{
			ID: "usg_ar_store_2", CreatedAt: now.Add(-15 * time.Minute), Purpose: UsagePurposeChat,
			SessionID: "sess_ar_store", ActorType: UsageActorUser,
			ProviderID: "p_openai", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-4o",
			UncachedInputTokens: 800, CacheReadTokens: 200, CacheWriteTokens: 0, OutputTokens: 200,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 450,
		},
		{
			ID: "usg_ar_store_3", CreatedAt: now.Add(-10 * time.Minute), Purpose: UsagePurposeCron,
			CronJobID: "crn_ar_1", ActorType: UsageActorCron,
			ProviderID: "p_openai", ProviderName: "OpenAI", ProviderType: "openai", ModelID: "gpt-4o",
			UncachedInputTokens: 500, CacheReadTokens: 0, CacheWriteTokens: 0, OutputTokens: 100,
			UsageStatus: UsageStatusExact, Outcome: UsageOutcomeCompleted, LatencyMS: 300,
		},
	}
	if err := repo.RecordBatch(ctx, events); err != nil {
		t.Fatalf("RecordBatch failed: %v", err)
	}

	hotWeb := TokenUsageSummaryFilter{From: now.Add(-24 * time.Hour), To: now, Origin: ToolUsageOriginWeb}
	coldWeb := TokenUsageSummaryFilter{From: now.Add(-30 * 24 * time.Hour), To: now, Origin: ToolUsageOriginWeb}

	// 1. Both hot (events) and cold (daily_rollup) paths include auto_review under origin=web
	// and expose an explicit "auto_review" attribution bucket.
	attrHot, err := repo.GetTokenUsageBreakdown(ctx, hotWeb, TokenUsageBreakdownGroupAttribution)
	if err != nil {
		t.Fatalf("GetTokenUsageBreakdown(web, hot) failed: %v", err)
	}
	attrCold, err := repo.GetTokenUsageBreakdown(ctx, coldWeb, TokenUsageBreakdownGroupAttribution)
	if err != nil {
		t.Fatalf("GetTokenUsageBreakdown(web, cold) failed: %v", err)
	}
	if len(attrHot) != 2 || len(attrCold) != 2 {
		t.Fatalf("web attribution len mismatch: hot=%+v cold=%+v", attrHot, attrCold)
	}
	for i := range attrHot {
		if attrHot[i] != attrCold[i] {
			t.Fatalf("web attribution[%d] hot vs cold drift:\nhot = %+v\ncold = %+v", i, attrHot[i], attrCold[i])
		}
	}
	if attrHot[0].Attribution != "chat" || attrHot[0].TotalTokens != 1200 {
		t.Fatalf("expected chat bucket first, got %+v", attrHot[0])
	}
	if attrHot[1].Attribution != "auto_review" || attrHot[1].TotalTokens != 400 || attrHot[1].CallCount != 1 {
		t.Fatalf("expected auto_review bucket second (400 tokens, 1 call), got %+v", attrHot[1])
	}

	// 2. Top sessions filtered strictly to purpose=auto_review attributes session origin as "web".
	top, err := repo.GetTokenUsageTopSessions(ctx, TokenUsageSummaryFilter{
		From:    now.Add(-24 * time.Hour),
		To:      now,
		Purpose: UsagePurposeAutoReview,
	}, 10)
	if err != nil {
		t.Fatalf("GetTokenUsageTopSessions(auto_review) failed: %v", err)
	}
	if len(top) != 1 || top[0].SessionID != "sess_ar_store" || top[0].Origin != ToolUsageOriginWeb || top[0].TotalTokens != 400 {
		t.Fatalf("top sessions(auto_review) mismatch: %+v", top)
	}

	// 3. Session breakdown counts auto_review inside DirectBranchTokens and ByPurpose.
	sessBD, err := st.TokenUsage().GetSessionBreakdown(ctx, "sess_ar_store")
	if err != nil {
		t.Fatalf("GetSessionBreakdown failed: %v", err)
	}
	if sessBD.DirectBranchTokens != 1600 || sessBD.SubagentTokens != 0 {
		t.Fatalf("session breakdown direct=%d subagent=%d, want 1600/0", sessBD.DirectBranchTokens, sessBD.SubagentTokens)
	}
}
