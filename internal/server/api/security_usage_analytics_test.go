package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	l3guard "github.com/OOKAMISAMA/APIS/internal/guard/l3"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/usage"
	"github.com/OOKAMISAMA/APIS/internal/server/execbus"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/mcp"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

var usageAnalyticsEndpoints = []string{
	"/api/v1/usage/summary",
	"/api/v1/usage/events",
	"/api/v1/usage/daily",
	"/api/v1/usage/breakdown",
	"/api/v1/usage/top-sessions",
	"/api/v1/usage/tools/summary",
	"/api/v1/usage/tools/daily",
	"/api/v1/usage/tools/guard-funnel",
	"/api/v1/usage/tools/top-commands",
	"/api/v1/usage/tools/top-errors",
	"/api/v1/usage/tools/top-nodes",
}

var usageAnalyticsDateWindowEndpoints = []string{
	"/api/v1/usage/daily",
	"/api/v1/usage/breakdown",
	"/api/v1/usage/top-sessions",
	"/api/v1/usage/tools/summary",
	"/api/v1/usage/tools/daily",
	"/api/v1/usage/tools/guard-funnel",
	"/api/v1/usage/tools/top-commands",
	"/api/v1/usage/tools/top-errors",
	"/api/v1/usage/tools/top-nodes",
}

var usageAnalyticsToolEndpoints = []string{
	"/api/v1/usage/tools/summary",
	"/api/v1/usage/tools/daily",
	"/api/v1/usage/tools/guard-funnel",
	"/api/v1/usage/tools/top-commands",
	"/api/v1/usage/tools/top-errors",
	"/api/v1/usage/tools/top-nodes",
}

var usageAnalyticsRankingEndpoints = []string{
	"/api/v1/usage/top-sessions",
	"/api/v1/usage/tools/top-commands",
	"/api/v1/usage/tools/top-errors",
	"/api/v1/usage/tools/top-nodes",
}

// SEC-UA-01: Unauthenticated requests and external Service Tokens (SoD boundary)
// must be blocked with 401/403 across all new and enhanced /api/v1/usage/* routes.
func TestSecUA01_AuthAndServiceTokenIsolation(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)
	svcToken := h.createServiceToken(t)

	for _, ep := range usageAnalyticsEndpoints {
		// 1. Unauthenticated -> 401
		recNoAuth := h.do(http.MethodGet, ep, nil, "")
		if recNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("SEC-UA-01 unauthenticated GET %s = %d, want 401 (body=%s)", ep, recNoAuth.Code, recNoAuth.Body.String())
		}

		// 2. Forged / malformed bearer JWT -> 401
		recBadJWT := h.do(http.MethodGet, ep, nil, "Bearer not.a.valid.jwt")
		if recBadJWT.Code != http.StatusUnauthorized {
			t.Fatalf("SEC-UA-01 invalid JWT GET %s = %d, want 401 (body=%s)", ep, recBadJWT.Code, recBadJWT.Body.String())
		}

		// 3. Valid external Service Token -> 403 Forbidden (Web Admin Domain isolation)
		recSvc := h.do(http.MethodGet, ep, nil, "Bearer "+svcToken)
		if recSvc.Code != http.StatusForbidden {
			t.Fatalf("SEC-UA-01 service token GET %s = %d, want 403 (body=%s)", ep, recSvc.Code, recSvc.Body.String())
		}

		// 4. Valid Web Admin JWT -> 200 OK
		recAdmin := h.doAdmin(http.MethodGet, ep, nil)
		if recAdmin.Code != http.StatusOK {
			t.Fatalf("SEC-UA-01 admin GET %s = %d, want 200 (body=%s)", ep, recAdmin.Code, recAdmin.Body.String())
		}
	}
}

// SEC-UA-02: Strict input validation and anti-DoS guardrails across all
// /api/v1/usage/* endpoints: invalid dates, span > 365 days, from > to,
// non-whitelisted origin/group_by/tool_category, oversized node_id, limit > 50,
// and SQL injection probes.
func TestSecUA02_ParameterGuardrailsAndAntiDoS(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	// 1. Date validation & 365-day span cap on all date-window endpoints.
	badDateQueries := []string{
		"from=not-a-date&to=2026-12-28",
		"from=2026-12-22&to=not-a-date",
		"from=2026-1-1&to=2026-12-28",
		"from=2026-02-30&to=2026-12-28",
		"from=2026-12-22T00:00:00Z&to=2026-12-28T00:00:00Z",
		"from=2026-12-28",
		"to=2026-12-28",
		"from=2026-12-29&to=2026-12-28", // from > to
		"from=2025-12-27&to=2026-12-28", // 366 days > 365
		"from=2024-01-01&to=2026-12-28", // > 2 years
	}
	for _, ep := range usageAnalyticsDateWindowEndpoints {
		for _, q := range badDateQueries {
			rec := h.doAdmin(http.MethodGet, ep+"?"+q, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("SEC-UA-02 GET %s?%s = %d, want 400 (body=%s)", ep, q, rec.Code, rec.Body.String())
			}
		}

		// Boundary check: exact 365-day span (2025-12-28..2026-12-28) -> 200 OK.
		okRec := h.doAdmin(http.MethodGet, ep+"?from=2025-12-28&to=2026-12-28", nil)
		if okRec.Code != http.StatusOK {
			t.Fatalf("SEC-UA-02 365-day boundary GET %s = %d, want 200 (body=%s)", ep, okRec.Code, okRec.Body.String())
		}
	}

	// Summary also rejects 366-day YYYY-MM-DD and RFC3339 spans and invalid origin,
	// while accepting exact 365-day spans (L-02).
	for _, q := range []string{
		"/api/v1/usage/summary?from=2025-12-27&to=2026-12-28",
		"/api/v1/usage/summary?from=2025-12-27T00:00:00Z&to=2026-12-28T00:00:00Z",
		"/api/v1/usage/summary?from=2026-12-29&to=2026-12-28",
		"/api/v1/usage/summary?range=7d&origin=invalid",
		"/api/v1/usage/summary?range=7d&origin=WEB",
		"/api/v1/usage/events?from=2025-12-27T00:00:00Z&to=2026-12-28T00:00:00Z",
	} {
		rec := h.doAdmin(http.MethodGet, q, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("SEC-UA-02 GET %s = %d, want 400 (body=%s)", q, rec.Code, rec.Body.String())
		}
	}
	for _, q := range []string{
		"/api/v1/usage/summary?from=2025-12-28&to=2026-12-28",
		"/api/v1/usage/summary?from=2025-12-28T00:00:00Z&to=2026-12-28T00:00:00Z",
		"/api/v1/usage/events?from=2025-12-28T00:00:00Z&to=2026-12-28T00:00:00Z",
	} {
		rec := h.doAdmin(http.MethodGet, q, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("SEC-UA-02 365-day boundary GET %s = %d, want 200 (body=%s)", q, rec.Code, rec.Body.String())
		}
	}

	// 2. Origin whitelist enforcement across all analytics endpoints supporting origin.
	for _, ep := range usageAnalyticsEndpoints {
		if ep == "/api/v1/usage/events" {
			continue
		}
		for _, badOrigin := range []string{"invalid", "WEB", "api", "web' OR '1'='1"} {
			rec := h.doAdmin(http.MethodGet, ep+"?origin="+url.QueryEscape(badOrigin), nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("SEC-UA-02 invalid origin=%q on %s = %d, want 400 (body=%s)", badOrigin, ep, rec.Code, rec.Body.String())
			}
		}
	}

	// 3. group_by whitelist on /api/v1/usage/breakdown.
	for _, badGroup := range []string{"session", "user", "PROVIDER_MODEL", "attribution; DROP TABLE llm_usage_daily;"} {
		rec := h.doAdmin(http.MethodGet, "/api/v1/usage/breakdown?group_by="+url.QueryEscape(badGroup), nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("SEC-UA-02 invalid group_by=%q = %d, want 400 (body=%s)", badGroup, rec.Code, rec.Body.String())
		}
	}

	// 4. tool_category whitelist & node_id length cap on all 6 tool endpoints.
	oversizedNodeID := strings.Repeat("n", maxUsageNodeIDLen+1)
	maxLenNodeID := strings.Repeat("n", maxUsageNodeIDLen)
	for _, ep := range usageAnalyticsToolEndpoints {
		for _, badCat := range []string{"shell", "EXEC", "admin", "exec' OR 1=1--"} {
			rec := h.doAdmin(http.MethodGet, ep+"?tool_category="+url.QueryEscape(badCat), nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("SEC-UA-02 invalid tool_category=%q on %s = %d, want 400 (body=%s)", badCat, ep, rec.Code, rec.Body.String())
			}
		}

		recTooLong := h.doAdmin(http.MethodGet, ep+"?node_id="+oversizedNodeID, nil)
		if recTooLong.Code != http.StatusBadRequest {
			t.Fatalf("SEC-UA-02 oversized node_id on %s = %d, want 400 (body=%s)", ep, recTooLong.Code, recTooLong.Body.String())
		}

		recExactLen := h.doAdmin(http.MethodGet, ep+"?node_id="+maxLenNodeID, nil)
		if recExactLen.Code != http.StatusOK {
			t.Fatalf("SEC-UA-02 exact max-len node_id on %s = %d, want 200 (body=%s)", ep, recExactLen.Code, recExactLen.Body.String())
		}

		// SQLi probe in node_id must execute safely via parameterized query and return 200 with zero matches.
		sqliProbe := url.QueryEscape("' OR 1=1; DROP TABLE tool_usage_daily; --")
		recSQLi := h.doAdmin(http.MethodGet, ep+"?node_id="+sqliProbe, nil)
		if recSQLi.Code != http.StatusOK {
			t.Fatalf("SEC-UA-02 SQLi node_id probe on %s = %d, want safe 200 (body=%s)", ep, recSQLi.Code, recSQLi.Body.String())
		}
	}

	// 5. Ranking limit bounds (1 <= limit <= 50; <=0 or >50 or non-int -> 400).
	for _, ep := range usageAnalyticsRankingEndpoints {
		for _, badLimit := range []string{"0", "-1", "51", "99999", "abc"} {
			rec := h.doAdmin(http.MethodGet, ep+"?limit="+badLimit, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("SEC-UA-02 limit=%s on %s = %d, want 400 (body=%s)", badLimit, ep, rec.Code, rec.Body.String())
			}
		}
		for _, okLimit := range []string{"1", "50"} {
			rec := h.doAdmin(http.MethodGet, ep+"?limit="+okLimit, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("SEC-UA-02 boundary limit=%s on %s = %d, want 200 (body=%s)", okLimit, ep, rec.Code, rec.Body.String())
			}
		}
	}
}

// SEC-UA-03: Forking a session must never double-count parent ancestor token
// usage in GET /api/v1/usage/top-sessions, /summary, /daily, or /breakdown.
func TestSecUA03_ForkSessionDeduplication(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	h.seedSession(t, "sess_ua03_parent", "SEC-UA-03 Parent", "{}")
	if err := h.store.Messages().Create(context.Background(), &store.Message{
		ID:        "msg_ua03_1",
		SessionID: "sess_ua03_parent",
		Role:      store.RoleUser,
		Content:   "diagnose high CPU",
		Seq:       1,
		CreatedAt: h.now.Add(-40 * time.Minute),
	}); err != nil {
		t.Fatalf("seed parent message: %v", err)
	}

	// Record 2 events on parent (total = 1500 + 1000 = 2500).
	h.recordEvents(t,
		&store.LLMUsageEvent{
			ID:                  "usg_ua03_p1",
			CreatedAt:           h.now.Add(-35 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_ua03_parent",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_ua03",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 600,
			CacheReadTokens:     600,
			OutputTokens:        300,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           400,
		},
		&store.LLMUsageEvent{
			ID:                  "usg_ua03_p2",
			CreatedAt:           h.now.Add(-30 * time.Minute),
			Purpose:             store.UsagePurposeChat,
			SessionID:           "sess_ua03_parent",
			ActorType:           store.UsageActorUser,
			ProviderID:          "prov_ua03",
			ProviderName:        "OpenAI",
			ProviderType:        "openai",
			WireAPI:             "openai_chat",
			ModelID:             "gpt-4o",
			UncachedInputTokens: 200,
			CacheReadTokens:     600,
			OutputTokens:        200,
			UsageStatus:         store.UsageStatusExact,
			Outcome:             store.UsageOutcomeCompleted,
			LatencyMS:           350,
		},
	)

	// Fork parent into child via HTTP API.
	forkRec := h.doAdmin(http.MethodPost, "/api/v1/sessions/sess_ua03_parent/fork", map[string]any{
		"up_to_message_id": "msg_ua03_1",
		"title":            "SEC-UA-03 Child Fork",
	})
	if forkRec.Code != http.StatusCreated {
		t.Fatalf("POST fork = %d %s, want 201", forkRec.Code, forkRec.Body.String())
	}
	var forkResp ForkSessionResponse
	if err := json.Unmarshal(forkRec.Body.Bytes(), &forkResp); err != nil {
		t.Fatalf("decode fork response: %v", err)
	}
	childID := forkResp.Session.ID

	// Record 1 event on child (total = 800).
	h.recordEvents(t, &store.LLMUsageEvent{
		ID:                  "usg_ua03_c1",
		CreatedAt:           h.now.Add(-15 * time.Minute),
		Purpose:             store.UsagePurposeChat,
		SessionID:           childID,
		ActorType:           store.UsageActorUser,
		ProviderID:          "prov_ua03",
		ProviderName:        "OpenAI",
		ProviderType:        "openai",
		WireAPI:             "openai_chat",
		ModelID:             "gpt-4o",
		UncachedInputTokens: 100,
		CacheReadTokens:     500,
		OutputTokens:        200,
		UsageStatus:         store.UsageStatusExact,
		Outcome:             store.UsageOutcomeCompleted,
		LatencyMS:           300,
	})

	// 1. GET /api/v1/usage/top-sessions: parent=2500 (2 calls), child=800 (1 call).
	topRec := h.doAdmin(http.MethodGet, "/api/v1/usage/top-sessions?from=2026-12-22&to=2026-12-28&provider_id=prov_ua03", nil)
	if topRec.Code != http.StatusOK {
		t.Fatalf("GET top-sessions = %d %s", topRec.Code, topRec.Body.String())
	}
	var topResp TokenUsageTopSessionsResponse
	if err := json.Unmarshal(topRec.Body.Bytes(), &topResp); err != nil {
		t.Fatalf("decode top-sessions: %v", err)
	}
	if len(topResp.Items) != 2 {
		t.Fatalf("expected 2 sessions in top-sessions, got %d: %+v", len(topResp.Items), topResp.Items)
	}
	if topResp.Items[0].SessionID != "sess_ua03_parent" || topResp.Items[0].CallCount != 2 || topResp.Items[0].TotalTokens != 2500 {
		t.Fatalf("parent row inflated or wrong: %+v", topResp.Items[0])
	}
	if topResp.Items[1].SessionID != childID || topResp.Items[1].CallCount != 1 || topResp.Items[1].TotalTokens != 800 {
		t.Fatalf("child row must not inherit parent tokens: %+v", topResp.Items[1])
	}

	// 2. GET /api/v1/usage/summary: exact sum = 3 calls, 3300 tokens (not 5800).
	sumRec := h.doAdmin(http.MethodGet, "/api/v1/usage/summary?range=24h&provider_id=prov_ua03", nil)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET summary = %d %s", sumRec.Code, sumRec.Body.String())
	}
	var sumResp TokenUsageSummaryResponse
	if err := json.Unmarshal(sumRec.Body.Bytes(), &sumResp); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if sumResp.Totals.TotalCalls != 3 || sumResp.Totals.TotalTokens != 3300 {
		t.Fatalf("summary double-counted fork history: calls=%d total=%d, want (3, 3300)",
			sumResp.Totals.TotalCalls, sumResp.Totals.TotalTokens)
	}

	// 3. GET /api/v1/usage/daily & /breakdown: exact sum = 3 calls, 3300 tokens.
	dailyRec := h.doAdmin(http.MethodGet, "/api/v1/usage/daily?from=2026-12-28&to=2026-12-28&provider_id=prov_ua03", nil)
	if dailyRec.Code != http.StatusOK {
		t.Fatalf("GET daily = %d %s", dailyRec.Code, dailyRec.Body.String())
	}
	var dailyResp TokenUsageDailyResponse
	if err := json.Unmarshal(dailyRec.Body.Bytes(), &dailyResp); err != nil {
		t.Fatalf("decode daily: %v", err)
	}
	if len(dailyResp.Items) != 1 || dailyResp.Items[0].TotalCalls != 3 || dailyResp.Items[0].TotalTokens != 3300 {
		t.Fatalf("daily double-counted fork history: %+v", dailyResp.Items)
	}

	bdRec := h.doAdmin(http.MethodGet, "/api/v1/usage/breakdown?from=2026-12-22&to=2026-12-28&group_by=attribution&provider_id=prov_ua03", nil)
	if bdRec.Code != http.StatusOK {
		t.Fatalf("GET breakdown = %d %s", bdRec.Code, bdRec.Body.String())
	}
	var bdResp TokenUsageBreakdownResponse
	if err := json.Unmarshal(bdRec.Body.Bytes(), &bdResp); err != nil {
		t.Fatalf("decode breakdown: %v", err)
	}
	if len(bdResp.Items) != 1 || bdResp.Items[0].CallCount != 3 || bdResp.Items[0].TotalTokens != 3300 {
		t.Fatalf("breakdown double-counted fork history: %+v", bdResp.Items)
	}
}

// SEC-UA-04: Zero sensitive information leakage — top-commands and top-errors
// must only return sanitized L3 AST fingerprints and whitelisted error codes,
// never raw CLI arguments, secrets, stderr bodies, or internal SQL errors.
func TestSecUA04_ZeroSensitiveLeakage(t *testing.T) {
	h := newUsageAPITestHarness(t, nil)

	seedToolUsageNode(t, h.store, "node_sec04", "Sec04 Node", h.now)

	rawCmd1 := "curl -H 'Authorization: Bearer sk-live-secret-9999' https://10.9.8.7/internal?token=abc"
	rawCmd2 := "DB_PASS=SuperSecretPass! docker logs --tail 50 my-secret-container | grep hunter2"
	fp1 := l3guard.ExtractCommandKey(rawCmd1)
	fp2 := l3guard.ExtractCommandKey(rawCmd2)

	ts := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()
	recordToolUsageEvents(t, h.store,
		// Event normalized via L3 fingerprinter.
		store.ToolUsageEvent{
			OccurredAt:   ts,
			NodeID:       "node_sec04",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   fp1,
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusError,
			ErrorCode:    store.ToolErrorCodeExitNonZero,
			DurationMS:   120,
		},
		store.ToolUsageEvent{
			OccurredAt:   ts + 1000,
			NodeID:       "node_sec04",
			Origin:       store.ToolUsageOriginWeb,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   fp2,
			GuardTier:    store.ToolGuardTierL1,
			Decision:     store.ToolDecisionAutoAllow,
			Status:       store.ToolStatusOK,
			DurationMS:   80,
		},
		// Defense-in-depth: even if a caller tries to pass raw command args + stderr text directly.
		store.ToolUsageEvent{
			OccurredAt:   ts + 2000,
			NodeID:       "node_sec04",
			Origin:       store.ToolUsageOriginMCP,
			ToolCategory: store.ToolCategoryExec,
			ToolName:     "run_command",
			CommandKey:   "cat /etc/shadow --password=hunter2 Bearer sk-live-secret-9999",
			GuardTier:    store.ToolGuardTierL3,
			Decision:     store.ToolDecisionBlocked,
			Status:       store.ToolStatusBlocked,
			ErrorCode:    "stderr: permission denied DB_PASS=SuperSecretPass! /etc/shadow",
			DurationMS:   15,
		},
	)

	forbiddenSubstrings := []string{
		"sk-live-secret-9999",
		"SuperSecretPass!",
		"hunter2",
		"/etc/shadow",
		"Authorization",
		"10.9.8.7",
		"my-secret-container",
		"stderr:",
		"DB_PASS",
	}

	fingerprintRE := regexp.MustCompile(`^([a-z0-9._-]{1,32}( [a-z0-9._-]{1,32})?)?$`)
	allowedErrorCodes := map[string]bool{
		store.ToolErrorCodeExitNonZero:      true,
		store.ToolErrorCodeExecTimeout:      true,
		store.ToolErrorCodeTimeout:          true,
		store.ToolErrorCodeAgentOffline:     true,
		store.ToolErrorCodeBlockedL1:        true,
		store.ToolErrorCodeBlockedL2:        true,
		store.ToolErrorCodeBlockedL3:        true,
		store.ToolErrorCodeApprovalRejected: true,
		store.ToolErrorCodeApprovalExpired:  true,
		store.ToolErrorCodeCanceled:         true,
		store.ToolErrorCodeToolInternal:     true,
		store.ToolErrorCodeInvalidInput:     true,
		store.ToolErrorCodePermissionDenied: true,
		store.ToolErrorCodeNotFound:         true,
		store.ToolErrorCodeUnknown:          true,
	}

	// Scan all 6 tool endpoints for any secret canary leakage.
	for _, ep := range usageAnalyticsToolEndpoints {
		rec := h.doAdmin(http.MethodGet, ep+"?from=2026-12-22&to=2026-12-28", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("SEC-UA-04 GET %s = %d %s", ep, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, secret := range forbiddenSubstrings {
			if strings.Contains(body, secret) {
				t.Fatalf("SEC-UA-04 sensitive substring %q leaked in %s response: %s", secret, ep, body)
			}
		}
	}

	// Strictly validate top-commands fingerprint format.
	cmdRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/top-commands?from=2026-12-22&to=2026-12-28", nil)
	var cmdResp ToolTopCommandsResponse
	if err := json.Unmarshal(cmdRec.Body.Bytes(), &cmdResp); err != nil {
		t.Fatalf("decode top-commands: %v", err)
	}
	if len(cmdResp.Items) != 3 {
		t.Fatalf("expected 3 sanitized command keys (curl, docker logs, other), got %+v", cmdResp.Items)
	}
	for _, it := range cmdResp.Items {
		if it.CommandKey == "" || !fingerprintRE.MatchString(it.CommandKey) {
			t.Fatalf("SEC-UA-04 unsanitized command_key %q in top-commands", it.CommandKey)
		}
	}

	// Strictly validate top-errors fingerprint + whitelisted error_code enum.
	errRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/top-errors?from=2026-12-22&to=2026-12-28", nil)
	var errResp ToolTopErrorsResponse
	if err := json.Unmarshal(errRec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode top-errors: %v", err)
	}
	if len(errResp.Items) != 2 {
		t.Fatalf("expected 2 top-error groups, got %+v", errResp.Items)
	}
	for _, it := range errResp.Items {
		if !fingerprintRE.MatchString(it.CommandKey) {
			t.Fatalf("SEC-UA-04 unsanitized command_key %q in top-errors", it.CommandKey)
		}
		if !allowedErrorCodes[it.ErrorCode] {
			t.Fatalf("SEC-UA-04 non-whitelisted error_code %q in top-errors", it.ErrorCode)
		}
	}

	// Internal 500 error responses must never leak raw SQL / SQLite details.
	if err := h.store.Close(); err != nil {
		t.Fatalf("close store to trigger 500: %v", err)
	}
	for _, ep := range usageAnalyticsEndpoints {
		rec := h.doAdmin(http.MethodGet, ep, nil)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("SEC-UA-04 closed-db GET %s = %d, want 500 (body=%s)", ep, rec.Code, rec.Body.String())
		}
		lower := strings.ToLower(rec.Body.String())
		for _, sqlLeak := range []string{"sql:", "sqlite", "tool_usage_", "llm_usage_", "select ", "from "} {
			if strings.Contains(lower, sqlLeak) {
				t.Fatalf("SEC-UA-04 internal SQL detail %q leaked in 500 response for %s: %s", sqlLeak, ep, rec.Body.String())
			}
		}
	}
}

type noopSecUAExecDispatcher struct{}

func (noopSecUAExecDispatcher) DispatchCommand(context.Context, string, protocol.ExecReqPayload, hub.TaskHandler) (execbus.DispatchedTask, error) {
	return nil, nil
}

func (noopSecUAExecDispatcher) CancelCommand(context.Context, string, string) error {
	return nil
}

// TestSecUA05_H01_ExternalRESTAndMCPOversizedNodeIDBlocked verifies end-to-end
// across both Headless REST and MCP JSON-RPC routes that a read-only Service Token
// lacking history:search / triage:delegate cannot poison tool_usage_events or
// tool_usage_daily with a 100,000-byte node_id.
func TestSecUA05_H01_ExternalRESTAndMCPOversizedNodeIDBlocked(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	toolRec := usage.NewToolUsageRecorder(st.ToolUsage(), usage.ToolRecorderConfig{
		QueueCapacity: 64,
		MaxBatchSize:  8,
		FlushInterval: 10 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
		RetentionDays: 0,
		Now:           func() time.Time { return now },
	})

	bus, err := execbus.New(execbus.Config{
		Store:         st,
		Dispatcher:    noopSecUAExecDispatcher{},
		Guard:         guard.NewDefault(),
		ToolUsageSink: toolRec,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("execbus.New: %v", err)
	}
	defer func() { _ = bus.Close() }()

	srv, err := NewServer(ServerConfig{
		Store:     st,
		ExecBus:   bus,
		JWTSecret: []byte("usage-h01-api-test-jwt-secret-32b!!"),
		Now:       func() time.Time { return now },
		Attachments: AttachmentConfig{
			DisableBackgroundGC: true,
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	adminTok, _, err := srv.auth.issueToken()
	if err != nil {
		t.Fatalf("issue admin token: %v", err)
	}
	h := &usageAPITestHarness{
		t:          t,
		store:      st,
		server:     srv,
		handler:    srv.Handler(),
		adminToken: adminTok,
		now:        now,
	}

	// Read-only Service Token with ONLY nodes:read (no history:search, no triage:delegate).
	svcToken := h.createServiceToken(t)
	oversizedNodeID := strings.Repeat("Z", 100_000)

	// 1. REST GET /api/v1/external/search with 100KB node_id -> 403 CAPABILITY_FORBIDDEN.
	restSearch := h.do(
		http.MethodGet,
		"/api/v1/external/search?q=nginx&node_id="+oversizedNodeID,
		nil,
		"Bearer "+svcToken,
	)
	if restSearch.Code != http.StatusForbidden || !strings.Contains(restSearch.Body.String(), mcp.CodeCapabilityForbidden) {
		t.Fatalf("REST external search = %d %s, want 403/%s", restSearch.Code, restSearch.Body.String(), mcp.CodeCapabilityForbidden)
	}

	// 2. REST POST /api/v1/external/triages with 100KB node_id -> 403 CAPABILITY_FORBIDDEN.
	restTriage := h.do(
		http.MethodPost,
		"/api/v1/external/triages",
		map[string]any{
			"node_ids":  []string{oversizedNodeID},
			"objective": "check disk",
		},
		"Bearer "+svcToken,
	)
	if restTriage.Code != http.StatusForbidden || !strings.Contains(restTriage.Body.String(), mcp.CodeCapabilityForbidden) {
		t.Fatalf("REST external triage = %d %s, want 403/%s", restTriage.Code, restTriage.Body.String(), mcp.CodeCapabilityForbidden)
	}

	// 3. MCP tools/call apis_search_history & apis_delegate_triage with 100KB node_id -> CAPABILITY_FORBIDDEN.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: mcp.ToolNameSearchHistory, args: map[string]any{"query": "nginx", "node_id": oversizedNodeID}},
		{name: mcp.ToolNameDelegateTriage, args: map[string]any{"node_ids": []string{oversizedNodeID}, "objective": "check cpu"}},
	} {
		mcpRec := h.do(http.MethodPost, "/api/v1/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      tc.name,
				"arguments": tc.args,
			},
		}, "Bearer "+svcToken)
		if mcpRec.Code != http.StatusOK || !strings.Contains(mcpRec.Body.String(), mcp.CodeCapabilityForbidden) {
			t.Fatalf("MCP %s = %d %s, want 200 with %s", tc.name, mcpRec.Code, mcpRec.Body.String(), mcp.CodeCapabilityForbidden)
		}
	}

	// Flush telemetry recorder cleanly.
	shutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := toolRec.Shutdown(shutCtx); err != nil {
		t.Fatalf("toolRec.Shutdown: %v", err)
	}

	// Verify GetToolTopNodes & /api/v1/usage/tools/top-nodes return zero dirty nodes.
	nodes, err := st.ToolUsage().GetToolTopNodes(ctx, store.ToolUsageFilter{FromDay: "2026-12-28", ToDay: "2026-12-28"}, 20)
	if err != nil {
		t.Fatalf("GetToolTopNodes: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("H-01 VIOLATION: GetToolTopNodes returned dirty nodes: %+v", nodes)
	}

	topNodesRec := h.doAdmin(http.MethodGet, "/api/v1/usage/tools/top-nodes?from=2026-12-28&to=2026-12-28", nil)
	if topNodesRec.Code != http.StatusOK {
		t.Fatalf("GET top-nodes = %d %s", topNodesRec.Code, topNodesRec.Body.String())
	}
	var topResp ToolTopNodesResponse
	if err := json.Unmarshal(topNodesRec.Body.Bytes(), &topResp); err != nil {
		t.Fatalf("decode top-nodes: %v", err)
	}
	if len(topResp.Items) != 0 {
		t.Fatalf("H-01 VIOLATION: /api/v1/usage/tools/top-nodes returned dirty items: %+v", topResp.Items)
	}
}
