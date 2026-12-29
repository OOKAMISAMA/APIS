package api

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type stubUsageHealthProvider struct {
	snap usage.HealthSnapshot
}

func (p stubUsageHealthProvider) Health() usage.HealthSnapshot {
	return p.snap
}

type usageAPITestHarness struct {
	t          *testing.T
	store      *store.SQLiteStore
	server     *Server
	handler    http.Handler
	adminToken string
	now        time.Time
}

func newUsageAPITestHarness(t *testing.T, healthProvider UsageHealthProvider) *usageAPITestHarness {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	srv, err := NewServer(ServerConfig{
		Store:               st,
		JWTSecret:           []byte("usage-api-test-jwt-secret-32-bytes!"),
		UsageHealthProvider: healthProvider,
		Now:                 func() time.Time { return now },
		Attachments: AttachmentConfig{
			DisableBackgroundGC: true,
		},
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewServer: %v", err)
	}

	tok, _, err := srv.auth.issueToken()
	if err != nil {
		_ = srv.Close()
		_ = st.Close()
		t.Fatalf("issue admin token: %v", err)
	}

	t.Cleanup(func() {
		_ = srv.Close()
		_ = st.Close()
	})

	return &usageAPITestHarness{
		t:          t,
		store:      st,
		server:     srv,
		handler:    srv.Handler(),
		adminToken: tok,
		now:        now,
	}
}

func (h *usageAPITestHarness) do(method, target string, body any, authHeader string) *httptest.ResponseRecorder {
	h.t.Helper()
	var rBody *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		rBody = bytes.NewReader(raw)
	} else {
		rBody = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, rBody)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *usageAPITestHarness) doAdmin(method, target string, body any) *httptest.ResponseRecorder {
	return h.do(method, target, body, "Bearer "+h.adminToken)
}

func (h *usageAPITestHarness) createServiceToken(t *testing.T) string {
	t.Helper()
	if err := h.store.Nodes().Create(context.Background(), &store.Node{
		ID:         "node_usage_authz",
		Name:       "Usage AuthZ Node",
		SecretHash: store.HashNodeSecret("secret-usage-authz"),
		Status:     store.NodeStatusOnline,
		CreatedAt:  h.now,
	}); err != nil {
		t.Fatalf("seed node for service token: %v", err)
	}
	rec := h.doAdmin(http.MethodPost, "/api/v1/settings/service-tokens", map[string]any{
		"name":               "Usage AuthZ Agent",
		"actor_label":        "agent:usage-authz",
		"node_scope_ids":     []string{"node_usage_authz"},
		"max_risk_level":     "L1",
		"l2_approval_policy": "apis_oob",
		"capabilities":       []string{"nodes:read"},
	})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create service token failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp CreateServiceTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode service token response: %v", err)
	}
	if resp.RawToken == "" {
		t.Fatalf("expected non-empty raw_token, body=%s", rec.Body.String())
	}
	return resp.RawToken
}

func (h *usageAPITestHarness) seedSession(t *testing.T, id, title string, cacheStatsJSON string) {
	t.Helper()
	if err := h.store.Sessions().Create(context.Background(), &store.Session{
		ID:             id,
		Title:          title,
		TitleSource:    store.SessionTitleSourceManual,
		CacheStatsJSON: cacheStatsJSON,
		CreatedAt:      h.now.Add(-2 * time.Hour),
		UpdatedAt:      h.now.Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("seed session %s: %v", id, err)
	}
}

func (h *usageAPITestHarness) recordEvents(t *testing.T, events ...*store.LLMUsageEvent) {
	t.Helper()
	if err := h.store.TokenUsage().RecordBatch(context.Background(), events); err != nil {
		t.Fatalf("RecordBatch: %v", err)
	}
}

func assertRateClose(t *testing.T, got, want float64, label string) {
	t.Helper()
	if math.IsNaN(got) || math.IsInf(got, 0) {
		t.Fatalf("%s is NaN/Inf: %v", label, got)
	}
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.8f, want %.8f", label, got, want)
	}
}

func TestTokenUsageAPIAuthAndIsolation(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)
	svcToken := h.createServiceToken(t)

	endpoints := []string{
		"/api/v1/usage/summary",
		"/api/v1/usage/events",
	}

	for _, ep := range endpoints {
		// 1. Unauthenticated -> 401
		rec := h.do(http.MethodGet, ep, nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401 (body=%s)", ep, rec.Code, rec.Body.String())
		}

		// 2. Valid external Service Token -> rejected (403 on admin route)
		rec = h.do(http.MethodGet, ep, nil, "Bearer "+svcToken)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("service-token GET %s = %d, want 403 (body=%s)", ep, rec.Code, rec.Body.String())
		}

		// 3. Valid Admin JWT -> 200
		rec = h.doAdmin(http.MethodGet, ep, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin GET %s = %d, want 200 (body=%s)", ep, rec.Code, rec.Body.String())
		}
	}

	// Verify empty arrays serialize as [] rather than null, and nil UsageHealthProvider falls back safely.
	sumRec := h.doAdmin(http.MethodGet, "/api/v1/usage/summary", nil)
	var rawSum map[string]any
	if err := json.Unmarshal(sumRec.Body.Bytes(), &rawSum); err != nil {
		t.Fatalf("decode raw summary: %v", err)
	}
	for _, field := range []string{"series", "by_purpose", "by_provider_model", "top_sessions"} {
		arr, ok := rawSum[field].([]any)
		if !ok {
			t.Fatalf("summary.%s expected JSON array [], got %T (%v)", field, rawSum[field], rawSum[field])
		}
		if len(arr) != 0 {
			t.Fatalf("summary.%s expected empty array, got %d items", field, len(arr))
		}
	}

	var sumResp TokenUsageSummaryResponse
	if err := json.Unmarshal(sumRec.Body.Bytes(), &sumResp); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if sumResp.RecorderHealth.DroppedEvents != 0 ||
		sumResp.RecorderHealth.WriteErrors != 0 ||
		sumResp.RecorderHealth.RetentionDays != usage.DefaultRetentionDays {
		t.Fatalf("unexpected fallback recorder_health: %+v", sumResp.RecorderHealth)
	}

	evRec := h.doAdmin(http.MethodGet, "/api/v1/usage/events", nil)
	var rawEv map[string]any
	if err := json.Unmarshal(evRec.Body.Bytes(), &rawEv); err != nil {
		t.Fatalf("decode raw events: %v", err)
	}
	if arr, ok := rawEv["items"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("events.items expected empty JSON array [], got %T (%v)", rawEv["items"], rawEv["items"])
	}
}

func TestTokenUsageSummaryRoutingValidationHealthAndDeletedSessions(t *testing.T) {
	health := stubUsageHealthProvider{
		snap: usage.HealthSnapshot{
			DroppedEvents: 3,
			WriteErrors:   1,
			RetentionDays: 60,
		},
	}
	h := newUsageAPITestHarness(t, health)

	h.seedSession(t, "sess_live", "Live Session", "{}")
	h.seedSession(t, "sess_deleted", "Soon Deleted Session", "{}")

	// Seed events within last 24h on 2026-12-28 (now = 2026-12-28T12:00:00Z).
	h.recordEvents(t,
		&store.LLMUsageEvent{
			ID:                  "usg_s1",
			CreatedAt:           time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_live",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI Main",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 300,
			CacheReadTokens:     700,
			CacheWriteTokens:    0,
			OutputTokens:        200,
			ReasoningTokens:     50,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           1000,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_s2",
			CreatedAt:           time.Date(2026, 12, 28, 10, 30, 0, 0, time.UTC),
			Purpose:             store.UsagePurposeCron,
			SessionID:           "sess_deleted",
			CronJobID:           "cron_1",
			ActorType:           store.UsageActorCron,
			ProviderID:          "prov_claude",
			ProviderName:        "Anthropic Prod",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 500,
			CacheReadTokens:     1500,
			CacheWriteTokens:    500,
			OutputTokens:        400,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusPartial,
			Outcome:             store.UsageOutcomeError,
			LatencyMS:           2000,
		},
		// Late-night event on 2026-12-28 to verify YYYY-MM-DD end-of-day inclusive boundary.
		&store.LLMUsageEvent{
			ID:                  "usg_s3_late",
			CreatedAt:           time.Date(2026, 12, 28, 23, 59, 59, 500_000_000, time.UTC),
			Purpose:             store.UsagePurposeTitle,
			SessionID:           "sess_live",
			ActorType:           store.UsageActorSystem,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI Main",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o-mini",
			UncachedInputTokens: 100,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        20,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           300,
		},
	)

	// Delete sess_deleted AFTER recording events — ledger must remain intact with session_deleted=true.
	if err := h.store.Sessions().Delete(context.Background(), "sess_deleted"); err != nil {
		t.Fatalf("delete session: %v", err)
	}

	// 1. range=24h -> hot table (source="events", granularity="hour"), covers [2026-12-27T12:00Z, 2026-12-28T12:00Z] (usg_s1 + usg_s2).
	rec24h := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h", nil)
	if rec24h.Code != http.StatusOK {
		t.Fatalf("GET summary 24h = %d, body=%s", rec24h.Code, rec24h.Body.String())
	}
	var sum24h TokenUsageSummaryResponse
	if err := json.Unmarshal(rec24h.Body.Bytes(), &sum24h); err != nil {
		t.Fatalf("decode summary 24h: %v", err)
	}
	if sum24h.Range.Source != "events" || sum24h.Range.Granularity != "hour" {
		t.Fatalf("24h range routing = (%q, %q), want (events, hour)", sum24h.Range.Source, sum24h.Range.Granularity)
	}
	if sum24h.Totals.Requests != 2 ||
		sum24h.Totals.ExactUsageRequests != 1 ||
		sum24h.Totals.PartialUsageRequests != 1 ||
		sum24h.Totals.CacheHitRequests != 2 ||
		sum24h.Totals.ErrorRequests != 1 ||
		sum24h.Totals.UncachedInputTokens != 800 ||
		sum24h.Totals.CacheReadTokens != 2200 ||
		sum24h.Totals.CacheWriteTokens != 500 ||
		sum24h.Totals.TotalInputTokens != 3500 ||
		sum24h.Totals.OutputTokens != 600 ||
		sum24h.Totals.ReasoningTokens != 50 ||
		sum24h.Totals.TotalTokens != 4100 ||
		sum24h.Totals.AvgLatencyMS != 1500 {
		t.Fatalf("unexpected 24h totals: %+v", sum24h.Totals)
	}
	assertRateClose(t, sum24h.Totals.CacheHitRate, 2200.0/3500.0, "24h cache_hit_rate")

	// Verify injected UsageHealthProvider is surfaced verbatim.
	if sum24h.RecorderHealth.DroppedEvents != 3 ||
		sum24h.RecorderHealth.WriteErrors != 1 ||
		sum24h.RecorderHealth.RetentionDays != 60 {
		t.Fatalf("unexpected recorder_health: %+v", sum24h.RecorderHealth)
	}

	// Verify deleted session is still present in top_sessions with session_deleted == true.
	if len(sum24h.TopSessions) != 2 {
		t.Fatalf("expected 2 top_sessions, got %d: %+v", len(sum24h.TopSessions), sum24h.TopSessions)
	}
	if sum24h.TopSessions[0].SessionID != "sess_deleted" ||
		!sum24h.TopSessions[0].SessionDeleted ||
		sum24h.TopSessions[0].Title != "" ||
		sum24h.TopSessions[0].TotalTokens != 2900 ||
		sum24h.TopSessions[0].Requests != 1 {
		t.Fatalf("expected sess_deleted first in top_sessions with session_deleted=true, got %+v", sum24h.TopSessions[0])
	}
	if sum24h.TopSessions[1].SessionID != "sess_live" ||
		sum24h.TopSessions[1].SessionDeleted ||
		sum24h.TopSessions[1].Title != "Live Session" ||
		sum24h.TopSessions[1].TotalTokens != 1200 {
		t.Fatalf("expected sess_live second in top_sessions, got %+v", sum24h.TopSessions[1])
	}

	// 2. range=30d -> cold rollup table (source="daily_rollup", granularity="day").
	// Note: daily_rollup aggregates by UTC usage_date (2026-12-28), which includes all 3 events on 2026-12-28.
	rec30d := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=30d", nil)
	if rec30d.Code != http.StatusOK {
		t.Fatalf("GET summary 30d = %d, body=%s", rec30d.Code, rec30d.Body.String())
	}
	var sum30d TokenUsageSummaryResponse
	if err := json.Unmarshal(rec30d.Body.Bytes(), &sum30d); err != nil {
		t.Fatalf("decode summary 30d: %v", err)
	}
	if sum30d.Range.Source != "daily_rollup" || sum30d.Range.Granularity != "day" {
		t.Fatalf("30d range routing = (%q, %q), want (daily_rollup, day)", sum30d.Range.Source, sum30d.Range.Granularity)
	}
	if sum30d.Totals.Requests != 3 || sum30d.Totals.TotalTokens != 4220 {
		t.Fatalf("unexpected 30d totals: %+v", sum30d.Totals)
	}

	// 3. range=custom with pure date YYYY-MM-DD covering entire UTC day (00:00:00Z .. 23:59:59.999Z)
	// must match the 30d daily_rollup totals for that single day (all 3 events including 00:00:00Z and 23:59:59.500Z).
	recDay := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=custom&from=2026-12-28&to=2026-12-28", nil)
	if recDay.Code != http.StatusOK {
		t.Fatalf("GET summary custom same-day = %d, body=%s", recDay.Code, recDay.Body.String())
	}
	var sumDay TokenUsageSummaryResponse
	if err := json.Unmarshal(recDay.Body.Bytes(), &sumDay); err != nil {
		t.Fatalf("decode summary same-day: %v", err)
	}
	if sumDay.Range.Source != "events" || sumDay.Range.Granularity != "hour" {
		t.Fatalf("same-day range routing = (%q, %q), want (events, hour)", sumDay.Range.Source, sumDay.Range.Granularity)
	}
	if sumDay.Totals.Requests != sum30d.Totals.Requests ||
		sumDay.Totals.TotalTokens != sum30d.Totals.TotalTokens ||
		sumDay.Totals.CacheReadTokens != sum30d.Totals.CacheReadTokens ||
		sumDay.Totals.ReasoningTokens != sum30d.Totals.ReasoningTokens {
		t.Fatalf("hot-table full-day totals (%+v) != daily_rollup totals (%+v)", sumDay.Totals, sum30d.Totals)
	}

	// Also verify omitting `range` when `from` & `to` are given implies `custom`.
	recImplicitCustom := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?from=2026-12-28&to=2026-12-28&purpose=chat", nil)
	if recImplicitCustom.Code != http.StatusOK {
		t.Fatalf("GET summary implicit custom = %d, body=%s", recImplicitCustom.Code, recImplicitCustom.Body.String())
	}
	var sumImplicit TokenUsageSummaryResponse
	if err := json.Unmarshal(recImplicitCustom.Body.Bytes(), &sumImplicit); err != nil {
		t.Fatalf("decode implicit custom: %v", err)
	}
	if sumImplicit.Totals.Requests != 1 || sumImplicit.Totals.TotalTokens != 1200 {
		t.Fatalf("unexpected implicit custom chat-filtered totals: %+v", sumImplicit.Totals)
	}

	// 4. Invalid query parameter validation -> all 400.
	badQueries := []string{
		"/api/v1/usage/summary?range=10y",
		"/api/v1/usage/summary?range=custom",
		"/api/v1/usage/summary?range=custom&from=2026-12-28",
		"/api/v1/usage/summary?range=custom&to=2026-12-28",
		"/api/v1/usage/summary?from=2026-12-28",
		"/api/v1/usage/summary?range=custom&from=2026-12-29&to=2026-12-28",
		"/api/v1/usage/summary?range=custom&from=2025-12-20&to=2026-12-28",
		"/api/v1/usage/summary?range=custom&from=not-a-date&to=2026-12-28",
		"/api/v1/usage/summary?range=7d&purpose=bogus_purpose",
	}
	for _, q := range badQueries {
		rec := h.doAdmin(http.MethodGet, q, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400 (body=%s)", q, rec.Code, rec.Body.String())
		}
	}
}

func TestTokenUsageEventsFilteringAndPagination(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	base := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	h.recordEvents(t,
		&store.LLMUsageEvent{
			ID:                  "usg_ev_1",
			CreatedAt:           base.Add(1 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_a",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_1",
			ProviderName:        "Provider 1",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 100,
			CacheReadTokens:     50,
			OutputTokens:        40,
			ReasoningTokens:     10,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			StopReason:          "stop",
			LatencyMS:           250,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_ev_2",
			CreatedAt:           base.Add(2 * time.Minute),
			Purpose:             store.UsagePurposeTriageSubagent,
			SessionID:           "sess_a",
			TriageRunID:         "trg_100",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_1",
			ProviderName:        "Provider 1",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o-mini",
			UncachedInputTokens: 200,
			CacheReadTokens:     0,
			OutputTokens:        80,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusPartial,
			Outcome:             store.UsageOutcomeCancelled,
			StopReason:          "aborted",
			LatencyMS:           400,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_ev_3",
			CreatedAt:           base.Add(3 * time.Minute),
			Purpose:             store.UsagePurposeCron,
			TriageRunID:         "trg_200",
			CronJobID:           "cron_nightly",
			ActorType:           store.UsageActorCron,
			ProviderID:          "prov_2",
			ProviderName:        "Provider 2",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 0,
			CacheReadTokens:     0,
			OutputTokens:        0,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusUnavailable,
			Outcome:             store.UsageOutcomeError,
			StopReason:          "error",
			LatencyMS:           900,
		},
	)

	// Multi-dimensional filters
	cases := []struct {
		name      string
		query     string
		wantIDs   []string
		wantTotal int
	}{
		{
			name:      "session_id",
			query:     "session_id=sess_a",
			wantIDs:   []string{"usg_ev_2", "usg_ev_1"},
			wantTotal: 2,
		},
		{
			name:      "triage_run_id",
			query:     "triage_run_id=trg_100",
			wantIDs:   []string{"usg_ev_2"},
			wantTotal: 1,
		},
		{
			name:      "cron_job_id",
			query:     "cron_job_id=cron_nightly",
			wantIDs:   []string{"usg_ev_3"},
			wantTotal: 1,
		},
		{
			name:      "purpose_and_status",
			query:     "purpose=triage_subagent&usage_status=partial&outcome=cancelled",
			wantIDs:   []string{"usg_ev_2"},
			wantTotal: 1,
		},
		{
			name:      "unavailable_error",
			query:     "usage_status=unavailable&outcome=error&provider_id=prov_2&model_id=claude-sonnet-4",
			wantIDs:   []string{"usg_ev_3"},
			wantTotal: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doAdmin(http.MethodGet, "/api/v1/usage/events?"+tc.query, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET events?%s = %d, body=%s", tc.query, rec.Code, rec.Body.String())
			}
			var resp TokenUsageEventsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode events: %v", err)
			}
			if resp.Total != tc.wantTotal || len(resp.Items) != len(tc.wantIDs) {
				t.Fatalf("events?%s got total=%d len=%d, want total=%d len=%d", tc.query, resp.Total, len(resp.Items), tc.wantTotal, len(tc.wantIDs))
			}
			for i, wantID := range tc.wantIDs {
				if resp.Items[i].ID != wantID {
					t.Fatalf("events?%s item[%d].id = %q, want %q", tc.query, i, resp.Items[i].ID, wantID)
				}
			}
		})
	}

	// Verify limit=500 is clamped to 100.
	recClamp := h.doAdmin(http.MethodGet, "/api/v1/usage/events?limit=500&offset=1", nil)
	if recClamp.Code != http.StatusOK {
		t.Fatalf("GET events clamp = %d, body=%s", recClamp.Code, recClamp.Body.String())
	}
	var clampResp TokenUsageEventsResponse
	if err := json.Unmarshal(recClamp.Body.Bytes(), &clampResp); err != nil {
		t.Fatalf("decode clamp resp: %v", err)
	}
	if clampResp.Limit != 100 || clampResp.Offset != 1 || clampResp.Total != 3 || len(clampResp.Items) != 2 {
		t.Fatalf("unexpected clamped pagination: limit=%d offset=%d total=%d items=%d",
			clampResp.Limit, clampResp.Offset, clampResp.Total, len(clampResp.Items))
	}

	// Verify invalid pagination, timestamps, and enum values return 400.
	badQueries := []string{
		"/api/v1/usage/events?limit=0",
		"/api/v1/usage/events?limit=-1",
		"/api/v1/usage/events?limit=abc",
		"/api/v1/usage/events?offset=-1",
		"/api/v1/usage/events?offset=10001",
		"/api/v1/usage/events?offset=abc",
		"/api/v1/usage/events?purpose=invalid",
		"/api/v1/usage/events?usage_status=invalid",
		"/api/v1/usage/events?outcome=invalid",
		"/api/v1/usage/events?from=2026-12-29&to=2026-12-28",
		"/api/v1/usage/events?from=2025-12-20&to=2026-12-28",
		"/api/v1/usage/events?from=bad-time",
		"/api/v1/usage/events?to=bad-time",
	}
	for _, q := range badQueries {
		rec := h.doAdmin(http.MethodGet, q, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400 (body=%s)", q, rec.Code, rec.Body.String())
		}
	}
}

func TestSessionDiagnosticsTokenUsageLegacyBreakdownAndForkIsolation(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	// 1. Legacy session with cache_stats_json but zero ledger events -> ledger_backed=false, non-nil empty arrays, cache_and_context intact.
	legacyStats := store.MarshalSessionCacheStats(store.SessionCacheStats{
		Version:               1,
		Requests:              4,
		CacheHitRequests:      3,
		TotalInputTokens:      1000,
		TotalCacheReadTokens:  3000,
		TotalCacheWriteTokens: 0,
		TotalOutputTokens:     500,
		LastContextTokens:     2400,
		LastProviderType:      "openai",
		LastModelID:           "gpt-4o",
	})
	h.seedSession(t, "sess_legacy", "Legacy Session", legacyStats)

	recLegacy := h.doAdmin(http.MethodGet, "/api/v1/sessions/sess_legacy/diagnostics", nil)
	if recLegacy.Code != http.StatusOK {
		t.Fatalf("GET legacy diagnostics = %d, body=%s", recLegacy.Code, recLegacy.Body.String())
	}

	var rawLegacy map[string]any
	if err := json.Unmarshal(recLegacy.Body.Bytes(), &rawLegacy); err != nil {
		t.Fatalf("decode raw legacy diagnostics: %v", err)
	}
	rawTU, ok := rawLegacy["token_usage"].(map[string]any)
	if !ok {
		t.Fatalf("expected token_usage object in diagnostics response, got %T", rawLegacy["token_usage"])
	}
	for _, arrField := range []string{"by_purpose", "by_model"} {
		if arr, ok := rawTU[arrField].([]any); !ok || len(arr) != 0 {
			t.Fatalf("token_usage.%s expected empty JSON array [], got %T (%v)", arrField, rawTU[arrField], rawTU[arrField])
		}
	}

	var legacyDiag SessionDiagnosticsResponse
	if err := json.Unmarshal(recLegacy.Body.Bytes(), &legacyDiag); err != nil {
		t.Fatalf("decode legacy diagnostics: %v", err)
	}
	if legacyDiag.TokenUsage.LedgerBacked {
		t.Fatalf("expected legacy session ledger_backed=false")
	}
	if legacyDiag.TokenUsage.TotalRequests != 0 || legacyDiag.TokenUsage.TotalTokens != 0 {
		t.Fatalf("expected zero token_usage counters for legacy session, got %+v", legacyDiag.TokenUsage)
	}
	if legacyDiag.CacheAndContext.Requests != 4 ||
		legacyDiag.CacheAndContext.LastContextTokens != 2400 ||
		legacyDiag.CacheAndContext.TotalCacheReadTokens != 3000 {
		t.Fatalf("legacy cache_and_context regressed: %+v", legacyDiag.CacheAndContext)
	}

	// Non-existent session -> 404.
	rec404 := h.doAdmin(http.MethodGet, "/api/v1/sessions/sess_missing/diagnostics", nil)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("GET missing session diagnostics = %d, want 404", rec404.Code)
	}

	// 2. Rich session with direct branch purposes (chat + rollup + warmer + title) and triage_subagent.
	h.seedSession(t, "sess_rich", "Rich Session", "{}")
	t0 := h.now.Add(-30 * time.Minute)
	h.recordEvents(t,
		&store.LLMUsageEvent{
			ID:                  "usg_r1",
			CreatedAt:           t0,
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_rich",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_responses",
			ModelID:             "o3-mini",
			UncachedInputTokens: 400,
			CacheReadTokens:     600,
			CacheWriteTokens:    0,
			OutputTokens:        300,
			ReasoningTokens:     120,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           800,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_r2",
			CreatedAt:           t0.Add(1 * time.Minute),
			Purpose:             store.UsagePurposeRollup,
			SessionID:           "sess_rich",
			ActorType:           store.UsageActorSystem,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_responses",
			ModelID:             "o3-mini",
			UncachedInputTokens: 200,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        100,
			ReasoningTokens:     30,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           500,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_r3",
			CreatedAt:           t0.Add(2 * time.Minute),
			Purpose:             store.UsagePurposeWarmer,
			SessionID:           "sess_rich",
			ActorType:           store.UsageActorSystem,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_responses",
			ModelID:             "o3-mini",
			UncachedInputTokens: 50,
			CacheReadTokens:     450,
			CacheWriteTokens:    0,
			OutputTokens:        10,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           200,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_r4",
			CreatedAt:           t0.Add(3 * time.Minute),
			Purpose:             store.UsagePurposeTitle,
			SessionID:           "sess_rich",
			ActorType:           store.UsageActorSystem,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_responses",
			ModelID:             "o3-mini",
			UncachedInputTokens: 80,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        20,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           150,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_r5",
			CreatedAt:           t0.Add(4 * time.Minute),
			Purpose:             store.UsagePurposeTriageSubagent,
			SessionID:           "sess_rich",
			TriageRunID:         "trg_rich_1",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_claude",
			ProviderName:        "Claude",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 300,
			CacheReadTokens:     700,
			CacheWriteTokens:    200,
			OutputTokens:        250,
			ReasoningTokens:     0,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           1100,
		},
	)

	recRich := h.doAdmin(http.MethodGet, "/api/v1/sessions/sess_rich/diagnostics", nil)
	if recRich.Code != http.StatusOK {
		t.Fatalf("GET rich diagnostics = %d, body=%s", recRich.Code, recRich.Body.String())
	}
	var richDiag SessionDiagnosticsResponse
	if err := json.Unmarshal(recRich.Body.Bytes(), &richDiag); err != nil {
		t.Fatalf("decode rich diagnostics: %v", err)
	}
	tu := richDiag.TokenUsage
	// direct = (400+600+300) + (200+100) + (50+450+10) + (80+20) = 1300 + 300 + 510 + 100 = 2210
	// subagent = 300+700+200+250 = 1450
	// total = 3660, total_input = 1030 + 1750 + 200 = 2980, output = 680, reasoning = 150
	if !tu.LedgerBacked ||
		tu.TotalRequests != 5 ||
		tu.ExactUsageRequests != 5 ||
		tu.CacheHitRequests != 3 ||
		tu.UncachedInputTokens != 1030 ||
		tu.CacheReadTokens != 1750 ||
		tu.CacheWriteTokens != 200 ||
		tu.TotalInputTokens != 2980 ||
		tu.OutputTokens != 680 ||
		tu.ReasoningTokens != 150 ||
		tu.TotalTokens != 3660 ||
		tu.DirectBranchTokens != 2210 ||
		tu.SubagentTokens != 1450 {
		t.Fatalf("unexpected rich token_usage breakdown: %+v", tu)
	}
	assertRateClose(t, tu.CacheHitRate, 1750.0/2980.0, "rich session cache_hit_rate")
	if len(tu.ByPurpose) != 5 {
		t.Fatalf("expected 5 purposes in by_purpose, got %d: %+v", len(tu.ByPurpose), tu.ByPurpose)
	}
	if len(tu.ByModel) != 2 {
		t.Fatalf("expected 2 models in by_model, got %d: %+v", len(tu.ByModel), tu.ByModel)
	}

	// 3. Fork parent/child isolation & global summary zero double-counting.
	h.seedSession(t, "sess_parent", "Parent Fork Session", "{}")
	if err := h.store.Messages().Create(context.Background(), &store.Message{
		ID:        "msg_p1",
		SessionID: "sess_parent",
		Role:      store.RoleUser,
		Content:   "check load average",
		Seq:       1,
		CreatedAt: h.now.Add(-20 * time.Minute),
	}); err != nil {
		t.Fatalf("seed parent message: %v", err)
	}

	// Fork parent into child via HTTP POST /api/v1/sessions/{id}/fork.
	forkRec := h.doAdmin(http.MethodPost, "/api/v1/sessions/sess_parent/fork", map[string]any{
		"up_to_message_id": "msg_p1",
		"title":            "Child Fork Session",
	})
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("POST fork session = %d, body=%s", forkRec.Code, forkRec.Body.String())
	}
	var forkResp ForkSessionResponse
	if err := json.Unmarshal(forkRec.Body.Bytes(), &forkResp); err != nil {
		t.Fatalf("decode fork response: %v", err)
	}
	childID := forkResp.Session.ID

	// Record 2 events for parent and 1 event for child using a distinct provider_id for isolated global sum check.
	h.recordEvents(t,
		&store.LLMUsageEvent{
			ID:                  "usg_fork_p1",
			CreatedAt:           h.now.Add(-18 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_parent",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_fork",
			ProviderName:        "Fork Provider",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 500,
			CacheReadTokens:     0,
			OutputTokens:        100,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           300,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_fork_p2",
			CreatedAt:           h.now.Add(-16 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_parent",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_fork",
			ProviderName:        "Fork Provider",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 200,
			CacheReadTokens:     400,
			OutputTokens:        150,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           320,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_fork_c1",
			CreatedAt:           h.now.Add(-10 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           childID,
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_fork",
			ProviderName:        "Fork Provider",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 300,
			CacheReadTokens:     500,
			OutputTokens:        200,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           280,
		},
	)

	recParent := h.doAdmin(http.MethodGet, "/api/v1/sessions/sess_parent/diagnostics", nil)
	if recParent.Code != http.StatusOK {
		t.Fatalf("GET parent diagnostics = %d, body=%s", recParent.Code, recParent.Body.String())
	}
	var parentDiag SessionDiagnosticsResponse
	if err := json.Unmarshal(recParent.Body.Bytes(), &parentDiag); err != nil {
		t.Fatalf("decode parent diagnostics: %v", err)
	}
	if !parentDiag.TokenUsage.LedgerBacked ||
		parentDiag.TokenUsage.TotalRequests != 2 ||
		parentDiag.TokenUsage.TotalTokens != 1350 ||
		parentDiag.TokenUsage.DirectBranchTokens != 1350 ||
		parentDiag.TokenUsage.SubagentTokens != 0 {
		t.Fatalf("parent diagnostics token_usage mismatch: %+v", parentDiag.TokenUsage)
	}

	recChild := h.doAdmin(http.MethodGet, "/api/v1/sessions/"+childID+"/diagnostics", nil)
	if recChild.Code != http.StatusOK {
		t.Fatalf("GET child diagnostics = %d, body=%s", recChild.Code, recChild.Body.String())
	}
	var childDiag SessionDiagnosticsResponse
	if err := json.Unmarshal(recChild.Body.Bytes(), &childDiag); err != nil {
		t.Fatalf("decode child diagnostics: %v", err)
	}
	if !childDiag.Lineage.HasParent || childDiag.Lineage.ParentSessionID != "sess_parent" {
		t.Fatalf("expected child lineage to link to sess_parent, got %+v", childDiag.Lineage)
	}
	if !childDiag.TokenUsage.LedgerBacked ||
		childDiag.TokenUsage.TotalRequests != 1 ||
		childDiag.TokenUsage.TotalTokens != 1000 ||
		childDiag.TokenUsage.DirectBranchTokens != 1000 ||
		childDiag.TokenUsage.SubagentTokens != 0 {
		t.Fatalf("child diagnostics token_usage mismatch (must be isolated from parent): %+v", childDiag.TokenUsage)
	}

	// Global summary filtered to prov_fork must report exactly 3 requests and 2350 total tokens (zero double-counting).
	recForkSum := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h&provider_id=prov_fork", nil)
	if recForkSum.Code != http.StatusOK {
		t.Fatalf("GET fork summary = %d, body=%s", recForkSum.Code, recForkSum.Body.String())
	}
	var forkSum TokenUsageSummaryResponse
	if err := json.Unmarshal(recForkSum.Body.Bytes(), &forkSum); err != nil {
		t.Fatalf("decode fork summary: %v", err)
	}
	if forkSum.Totals.Requests != 3 || forkSum.Totals.TotalTokens != 2350 {
		t.Fatalf("global fork summary = (requests=%d, total_tokens=%d), want (3, 2350)",
			forkSum.Totals.Requests, forkSum.Totals.TotalTokens)
	}
}

func TestUsageSummaryOriginFilterAndCacheHitRatio(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	// 1. Empty store: totals.cache_hit_ratio must serialize as JSON null, total_calls == 0.
	emptyRec := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=7d", nil)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("GET empty summary = %d %s", emptyRec.Code, emptyRec.Body.String())
	}
	var rawEmpty map[string]any
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &rawEmpty); err != nil {
		t.Fatalf("decode raw empty summary: %v", err)
	}
	totalsMap, ok := rawEmpty["totals"].(map[string]any)
	if !ok {
		t.Fatalf("expected totals object, got %T", rawEmpty["totals"])
	}
	if _, exists := totalsMap["cache_hit_ratio"]; !exists {
		t.Fatalf("expected totals.cache_hit_ratio key in response")
	}
	if totalsMap["cache_hit_ratio"] != nil {
		t.Fatalf("expected totals.cache_hit_ratio == null when input_tokens == 0, got %v", totalsMap["cache_hit_ratio"])
	}
	if totalsMap["total_calls"] != float64(0) {
		t.Fatalf("expected totals.total_calls == 0, got %v", totalsMap["total_calls"])
	}

	// 2. Seed events across web, mcp, cron, triage origins on 2026-12-28.
	ts := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	h.recordEvents(t,
		&store.LLMUsageEvent{
			ID:                  "usg_orig_web",
			CreatedAt:           ts,
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_web",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_1",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 200,
			CacheReadTokens:     800,
			OutputTokens:        100,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           400,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_orig_mcp",
			CreatedAt:           ts.Add(1 * time.Minute),
			Purpose:             store.UsagePurposeTriageExternal,
			TriageRunID:         "trg_ext_1",
			ActorType:           store.UsageActorServiceToken,
			ProviderID:          "prov_1",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 500,
			CacheReadTokens:     0,
			OutputTokens:        100,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           500,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_orig_cron",
			CreatedAt:           ts.Add(2 * time.Minute),
			Purpose:             store.UsagePurposeCron,
			CronJobID:           "cron_1",
			ActorType:           store.UsageActorCron,
			ProviderID:          "prov_2",
			ProviderName:        "Claude",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 300,
			CacheReadTokens:     300,
			OutputTokens:        50,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           600,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_orig_triage_sub",
			CreatedAt:           ts.Add(3 * time.Minute),
			Purpose:             store.UsagePurposeTriageSubagent,
			SessionID:           "sess_web",
			TriageRunID:         "trg_sub_1",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_2",
			ProviderName:        "Claude",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 100,
			CacheReadTokens:     300,
			OutputTokens:        100,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           700,
		},
	)

	cases := []struct {
		origin    string
		wantCalls int64
		wantTotal int64
		wantRatio float64
	}{
		{origin: "web", wantCalls: 1, wantTotal: 1100, wantRatio: 0.8},
		{origin: "mcp", wantCalls: 1, wantTotal: 600, wantRatio: 0.0},
		{origin: "cron", wantCalls: 1, wantTotal: 650, wantRatio: 0.5},
		{origin: "triage", wantCalls: 2, wantTotal: 1100, wantRatio: 300.0 / 900.0},
	}

	for _, tc := range cases {
		t.Run("origin_"+tc.origin, func(t *testing.T) {
			rec := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=7d&origin="+tc.origin, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET summary origin=%s got %d %s", tc.origin, rec.Code, rec.Body.String())
			}
			var resp TokenUsageSummaryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode summary: %v", err)
			}
			if resp.Totals.Requests != tc.wantCalls ||
				resp.Totals.TotalCalls != tc.wantCalls ||
				resp.Totals.TotalTokens != tc.wantTotal {
				t.Fatalf("origin=%s totals = (req=%d calls=%d total=%d), want (%d, %d, %d)",
					tc.origin, resp.Totals.Requests, resp.Totals.TotalCalls, resp.Totals.TotalTokens,
					tc.wantCalls, tc.wantCalls, tc.wantTotal)
			}
			if resp.Totals.CacheHitRatio == nil {
				t.Fatalf("origin=%s expected non-nil cache_hit_ratio", tc.origin)
			}
			assertRateClose(t, *resp.Totals.CacheHitRatio, tc.wantRatio, "cache_hit_ratio")
			assertRateClose(t, resp.Totals.CacheHitRate, tc.wantRatio, "cache_hit_rate")
		})
	}

	// Invalid origin -> 400.
	badRec := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=7d&origin=invalid", nil)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid origin on summary got %d, want 400", badRec.Code)
	}
}

func TestUsageDailyBreakdownAndTopSessions(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	// Empty responses must serialize items as JSON [] (not null) with default 7-day UTC window (2026-12-22..2026-12-28).
	for _, ep := range []string{
		"/api/v1/usage/daily",
		"/api/v1/usage/breakdown",
		"/api/v1/usage/top-sessions",
	} {
		rec := h.doAdmin(http.MethodGet, ep, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s empty got %d %s", ep, rec.Code, rec.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode %s: %v", ep, err)
		}
		if raw["from"] != "2026-12-22" || raw["to"] != "2026-12-28" {
			t.Fatalf("%s default window = (%v, %v), want (2026-12-22, 2026-12-28)", ep, raw["from"], raw["to"])
		}
		items, ok := raw["items"].([]any)
		if !ok || len(items) != 0 {
			t.Fatalf("%s empty items = %T (%v), want []", ep, raw["items"], raw["items"])
		}
	}

	// Seed sessions and multi-day events.
	h.seedSession(t, "sess_top_1", "High Traffic Session", "{}")
	h.seedSession(t, "sess_top_2", "Deleted Top Session", "{}")
	h.seedSession(t, "sess_top_3", "Small Session", "{}")

	h.recordEvents(t,
		// Day 2026-12-26: chat (web)
		&store.LLMUsageEvent{
			ID:                  "usg_d1",
			CreatedAt:           time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_top_1",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI Main",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 400,
			CacheReadTokens:     600,
			CacheWriteTokens:    0,
			OutputTokens:        200,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           400,
		},
		// Day 2026-12-27: unavailable (0 input tokens) to verify cache_hit_ratio == null
		&store.LLMUsageEvent{
			ID:                  "usg_d2_zero_input",
			CreatedAt:           time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC),
			Purpose:             store.UsagePurposeCron,
			CronJobID:           "cron_zero",
			ActorType:           store.UsageActorCron,
			ProviderID:          "prov_claude",
			ProviderName:        "Anthropic",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 0,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        0,
			UsageStatus:         store.UsageStatusUnavailable,
			Outcome:             store.UsageOutcomeError,
			LatencyMS:           900,
		},
		// Day 2026-12-28 (two different hours on same day to test hourly->daily aggregation when querying 1 day)
		&store.LLMUsageEvent{
			ID:                  "usg_d3_h1",
			CreatedAt:           time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_top_2",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_claude",
			ProviderName:        "Anthropic",
			ProviderType:        "claude",
			WireAPI:             "anthropic_messages",
			ModelID:             "claude-sonnet-4",
			UncachedInputTokens: 500,
			CacheReadTokens:     1500,
			CacheWriteTokens:    500,
			OutputTokens:        500,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           800,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_d3_h2",
			CreatedAt:           time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC),
			Purpose:             store.UsagePurposeTitle,
			SessionID:           "sess_top_3",
			ActorType:           store.UsageActorSystem,
			ProviderID:          "prov_openai",
			ProviderName:        "OpenAI Main",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o-mini",
			UncachedInputTokens: 100,
			CacheReadTokens:     0,
			CacheWriteTokens:    0,
			OutputTokens:        20,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           150,
		},
	)

	// Delete sess_top_2 to verify session_deleted=true in top-sessions.
	if err := h.store.Sessions().Delete(context.Background(), "sess_top_2"); err != nil {
		t.Fatalf("delete sess_top_2: %v", err)
	}

	// 1. GET /api/v1/usage/daily across default 7d window -> 3 daily buckets (26, 27, 28).
	dailyRec := h.doAdmin(http.MethodGet, "/api/v1/usage/daily", nil)
	if dailyRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/usage/daily = %d %s", dailyRec.Code, dailyRec.Body.String())
	}
	var dailyResp TokenUsageDailyResponse
	if err := json.Unmarshal(dailyRec.Body.Bytes(), &dailyResp); err != nil {
		t.Fatalf("decode daily: %v", err)
	}
	if len(dailyResp.Items) != 3 {
		t.Fatalf("expected 3 daily items, got %d: %+v", len(dailyResp.Items), dailyResp.Items)
	}
	// Day 2026-12-26: uncached=400, cache_read=600, input=1000, ratio=0.6
	if dailyResp.Items[0].DayUTC != "2026-12-26" ||
		dailyResp.Items[0].UncachedInputTokens != 400 ||
		dailyResp.Items[0].CacheReadTokens != 600 ||
		dailyResp.Items[0].InputTokens != 1000 ||
		dailyResp.Items[0].CacheHitRatio == nil {
		t.Fatalf("unexpected day[0]: %+v", dailyResp.Items[0])
	}
	assertRateClose(t, *dailyResp.Items[0].CacheHitRatio, 0.6, "day0 cache_hit_ratio")
	// Day 2026-12-27: input=0 -> cache_hit_ratio == nil
	if dailyResp.Items[1].DayUTC != "2026-12-27" || dailyResp.Items[1].CacheHitRatio != nil {
		t.Fatalf("expected day[1] cache_hit_ratio == nil, got %+v", dailyResp.Items[1])
	}

	// Single-day query (2026-12-28..2026-12-28) merges both hourly events into 1 daily point.
	singleDayRec := h.doAdmin(http.MethodGet, "/api/v1/usage/daily?from=2026-12-28&to=2026-12-28", nil)
	if singleDayRec.Code != http.StatusOK {
		t.Fatalf("GET single day = %d %s", singleDayRec.Code, singleDayRec.Body.String())
	}
	var singleDayResp TokenUsageDailyResponse
	if err := json.Unmarshal(singleDayRec.Body.Bytes(), &singleDayResp); err != nil {
		t.Fatalf("decode single day: %v", err)
	}
	if len(singleDayResp.Items) != 1 {
		t.Fatalf("expected 1 merged daily point for single day, got %d: %+v", len(singleDayResp.Items), singleDayResp.Items)
	}
	if singleDayResp.Items[0].DayUTC != "2026-12-28" ||
		singleDayResp.Items[0].TotalCalls != 2 ||
		singleDayResp.Items[0].UncachedInputTokens != 600 ||
		singleDayResp.Items[0].CacheReadTokens != 1500 ||
		singleDayResp.Items[0].CacheCreationTokens != 500 ||
		singleDayResp.Items[0].OutputTokens != 520 ||
		singleDayResp.Items[0].TotalTokens != 3120 {
		t.Fatalf("unexpected merged single day point: %+v", singleDayResp.Items[0])
	}
	assertRateClose(t, *singleDayResp.Items[0].CacheHitRatio, 1500.0/2600.0, "single day cache_hit_ratio")

	// Origin filter on daily: origin=cron returns only 2026-12-27.
	cronDailyRec := h.doAdmin(http.MethodGet, "/api/v1/usage/daily?origin=cron", nil)
	if cronDailyRec.Code != http.StatusOK {
		t.Fatalf("GET daily origin=cron = %d %s", cronDailyRec.Code, cronDailyRec.Body.String())
	}
	var cronDailyResp TokenUsageDailyResponse
	if err := json.Unmarshal(cronDailyRec.Body.Bytes(), &cronDailyResp); err != nil {
		t.Fatalf("decode cron daily: %v", err)
	}
	if len(cronDailyResp.Items) != 1 || cronDailyResp.Items[0].DayUTC != "2026-12-27" {
		t.Fatalf("expected only 2026-12-27 for origin=cron, got %+v", cronDailyResp.Items)
	}

	// 2. GET /api/v1/usage/breakdown (default group_by=provider_model).
	pmRec := h.doAdmin(http.MethodGet, "/api/v1/usage/breakdown", nil)
	if pmRec.Code != http.StatusOK {
		t.Fatalf("GET breakdown default = %d %s", pmRec.Code, pmRec.Body.String())
	}
	var pmResp TokenUsageBreakdownResponse
	if err := json.Unmarshal(pmRec.Body.Bytes(), &pmResp); err != nil {
		t.Fatalf("decode breakdown provider_model: %v", err)
	}
	if pmResp.GroupBy != "provider_model" || len(pmResp.Items) != 3 {
		t.Fatalf("expected group_by=provider_model with 3 items, got group_by=%q items=%+v", pmResp.GroupBy, pmResp.Items)
	}
	if pmResp.Items[0].ModelID != "claude-sonnet-4" ||
		pmResp.Items[0].TotalTokens != 3000 ||
		pmResp.Items[0].CallCount != 2 ||
		pmResp.Items[0].ErrorCount != 1 {
		t.Fatalf("unexpected top provider_model breakdown row: %+v", pmResp.Items[0])
	}

	// GET /api/v1/usage/breakdown?group_by=attribution
	attrRec := h.doAdmin(http.MethodGet, "/api/v1/usage/breakdown?group_by=attribution", nil)
	if attrRec.Code != http.StatusOK {
		t.Fatalf("GET breakdown attribution = %d %s", attrRec.Code, attrRec.Body.String())
	}
	var attrResp TokenUsageBreakdownResponse
	if err := json.Unmarshal(attrRec.Body.Bytes(), &attrResp); err != nil {
		t.Fatalf("decode breakdown attribution: %v", err)
	}
	if attrResp.GroupBy != "attribution" || len(attrResp.Items) != 3 {
		t.Fatalf("expected 3 attribution buckets (chat, title, cron), got %+v", attrResp.Items)
	}
	if attrResp.Items[0].Attribution != "chat" || attrResp.Items[0].TotalTokens != 4200 || attrResp.Items[0].CallCount != 2 {
		t.Fatalf("unexpected top attribution bucket: %+v", attrResp.Items[0])
	}
	// cron bucket has 0 input tokens -> cache_hit_ratio must be nil.
	foundCronNil := false
	for _, it := range attrResp.Items {
		if it.Attribution == "cron" {
			foundCronNil = it.CacheHitRatio == nil && it.ErrorCount == 1
		}
	}
	if !foundCronNil {
		t.Fatalf("expected cron attribution bucket with nil cache_hit_ratio and error_count=1: %+v", attrResp.Items)
	}

	// 3. GET /api/v1/usage/top-sessions with limit=2.
	topRec := h.doAdmin(http.MethodGet, "/api/v1/usage/top-sessions?limit=2", nil)
	if topRec.Code != http.StatusOK {
		t.Fatalf("GET top-sessions = %d %s", topRec.Code, topRec.Body.String())
	}
	var topResp TokenUsageTopSessionsResponse
	if err := json.Unmarshal(topRec.Body.Bytes(), &topResp); err != nil {
		t.Fatalf("decode top-sessions: %v", err)
	}
	if topResp.Limit != 2 || len(topResp.Items) != 2 {
		t.Fatalf("expected limit=2 with 2 items, got limit=%d len=%d", topResp.Limit, len(topResp.Items))
	}
	// First: sess_top_2 (3000 tokens, deleted)
	if topResp.Items[0].SessionID != "sess_top_2" ||
		!topResp.Items[0].SessionDeleted ||
		topResp.Items[0].Origin != "web" ||
		topResp.Items[0].CallCount != 1 ||
		topResp.Items[0].TotalTokens != 3000 ||
		topResp.Items[0].CacheReadTokens != 1500 ||
		topResp.Items[0].LastActiveAt == nil ||
		topResp.Items[0].CacheHitRatio == nil {
		t.Fatalf("unexpected top-sessions[0]: %+v", topResp.Items[0])
	}
	assertRateClose(t, *topResp.Items[0].CacheHitRatio, 1500.0/2500.0, "top-sessions[0] cache_hit_ratio")
	// Second: sess_top_1 (1200 tokens, live)
	if topResp.Items[1].SessionID != "sess_top_1" ||
		topResp.Items[1].SessionDeleted ||
		topResp.Items[1].Title != "High Traffic Session" ||
		topResp.Items[1].TotalTokens != 1200 {
		t.Fatalf("unexpected top-sessions[1]: %+v", topResp.Items[1])
	}

	// Bad parameters -> 400.
	badQueries := []string{
		"/api/v1/usage/breakdown?group_by=invalid",
		"/api/v1/usage/top-sessions?limit=0",
		"/api/v1/usage/top-sessions?limit=51",
		"/api/v1/usage/daily?origin=bogus",
		"/api/v1/usage/daily?from=2026-12-28",
	}
	for _, q := range badQueries {
		rec := h.doAdmin(http.MethodGet, q, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400 (body=%s)", q, rec.Code, rec.Body.String())
		}
	}
}
