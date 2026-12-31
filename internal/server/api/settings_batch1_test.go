package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestSettingsBatch1_AIMaxStepsValidation(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("Batch1Pass!2026")

	// 1. Default when unset is 50.
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/settings status=%d body=%s", resp.StatusCode, string(raw))
	}
	var overview api.SettingsOverviewResponse
	if err := json.Unmarshal(raw, &overview); err != nil {
		t.Fatalf("decode settings overview: %v", err)
	}
	if overview.AIMaxSteps != 50 {
		t.Fatalf("default ai_max_steps = %d, want 50", overview.AIMaxSteps)
	}

	// 2. Boundary invalid values: 4 and 201 -> 400 Bad Request.
	for _, invalid := range []int{0, -1, 4, 201, 999} {
		putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"ai_max_steps": invalid,
		})
		if putResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT ai_max_steps=%d status=%d, want 400 (body=%s)", invalid, putResp.StatusCode, string(putRaw))
		}
	}

	// 3. Boundary valid values: 5, 50, 200 -> 200 OK & persisted.
	for _, valid := range []int{5, 50, 200} {
		putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"ai_max_steps": valid,
		})
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("PUT ai_max_steps=%d status=%d, want 200 (body=%s)", valid, putResp.StatusCode, string(putRaw))
		}
		var out map[string]any
		if err := json.Unmarshal(putRaw, &out); err != nil {
			t.Fatalf("decode PUT response: %v", err)
		}
		if int(out["ai_max_steps"].(float64)) != valid {
			t.Fatalf("PUT returned ai_max_steps=%v, want %d", out["ai_max_steps"], valid)
		}

		_, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
		var got api.SettingsOverviewResponse
		_ = json.Unmarshal(getRaw, &got)
		if got.AIMaxSteps != valid {
			t.Fatalf("persisted ai_max_steps = %d, want %d", got.AIMaxSteps, valid)
		}
	}

	// 4. Legacy data compatibility: persisted 0 falls back to 50 at runtime.
	if err := env.store.Settings().Set(context.Background(), &store.Setting{
		Key:       store.SettingKeyAIMaxSteps,
		ValueJSON: "0",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed legacy ai_max_steps=0: %v", err)
	}
	_, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	var legacy api.SettingsOverviewResponse
	_ = json.Unmarshal(getRaw, &legacy)
	if legacy.AIMaxSteps != 50 {
		t.Fatalf("legacy ai_max_steps=0 resolved to %d, want 50", legacy.AIMaxSteps)
	}
}

func TestSettingsBatch1_ConsoleURLValidation(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("Batch1Pass!2026")

	// 1. Default when unset is "".
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/settings status=%d", resp.StatusCode)
	}
	var overview api.SettingsOverviewResponse
	_ = json.Unmarshal(raw, &overview)
	if overview.ConsoleURL != "" {
		t.Fatalf("initial console_url = %q, want empty", overview.ConsoleURL)
	}

	// 2. Valid cases including trailing slash stripping and empty string clear.
	validCases := []struct {
		input string
		want  string
	}{
		{"https://example.com/", "https://example.com"},
		{"https://EXAMPLE.COM///", "https://example.com"},
		{"https://console.example.com:8443/", "https://console.example.com:8443"},
		{"https://console.example.com/apis/", "https://console.example.com/apis"},
		{"http://10.0.0.5:8080/", "http://10.0.0.5:8080"},
		{"http://10.0.0.5:80", "http://10.0.0.5"},
		{"https://[2001:db8::1]:8443/", "https://[2001:db8::1]:8443"},
		{"", ""},
	}
	for _, tc := range validCases {
		putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"console_url": tc.input,
		})
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("PUT console_url=%q status=%d body=%s", tc.input, putResp.StatusCode, string(putRaw))
		}
		var out map[string]any
		_ = json.Unmarshal(putRaw, &out)
		if out["console_url"] != tc.want {
			t.Fatalf("PUT console_url=%q got %v, want %q", tc.input, out["console_url"], tc.want)
		}

		_, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
		var got api.SettingsOverviewResponse
		_ = json.Unmarshal(getRaw, &got)
		if got.ConsoleURL != tc.want {
			t.Fatalf("persisted console_url = %q, want %q", got.ConsoleURL, tc.want)
		}
	}

	// 3. Strictly reject dangerous schemes, missing host, whitespace, newlines, control chars.
	invalidCases := []string{
		"javascript:alert(1)",
		"JAVASCRIPT:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"file:///etc/passwd",
		"ftp://example.com",
		"example.com",
		"https://",
		"https://:8443",
		"https://example.com\n",
		"https://example.com\r\nX-Inject: 1",
		"https://example.com\t",
		"https://example.com/foo bar",
		" https://example.com",
		"https://example.com ",
		"https://example.com\x00",
		"https://user:pass@example.com",
		"https://example.com?a=1",
		"https://example.com#frag",
		"https://example.com:99999",
		"https://-bad.example.com",
	}
	for _, bad := range invalidCases {
		badResp, badRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"console_url": bad,
		})
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT invalid console_url=%q status=%d, want 400 (body=%s)", bad, badResp.StatusCode, string(badRaw))
		}
	}
}

func TestSettingsBatch1_NodeOfflineNotifyGraceSecondsValidation(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("Batch1Pass!2026")

	// 1. Default when unset is 120.
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/settings status=%d", resp.StatusCode)
	}
	var overview api.SettingsOverviewResponse
	_ = json.Unmarshal(raw, &overview)
	if overview.NodeOfflineNotifyGraceSeconds != 120 {
		t.Fatalf("default node_offline_notify_grace_seconds = %d, want 120", overview.NodeOfflineNotifyGraceSeconds)
	}

	// 2. Boundary invalid values: -1 and 1801 -> 400.
	for _, invalid := range []int{-100, -1, 1801, 3600} {
		putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"node_offline_notify_grace_seconds": invalid,
		})
		if putResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT grace=%d status=%d, want 400 (body=%s)", invalid, putResp.StatusCode, string(putRaw))
		}
	}

	// 3. Boundary valid values: 0, 120, 1800 -> 200 & persisted.
	for _, valid := range []int{0, 120, 1800} {
		putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"node_offline_notify_grace_seconds": valid,
		})
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("PUT grace=%d status=%d, want 200 (body=%s)", valid, putResp.StatusCode, string(putRaw))
		}
		var out map[string]any
		_ = json.Unmarshal(putRaw, &out)
		if int(out["node_offline_notify_grace_seconds"].(float64)) != valid {
			t.Fatalf("PUT returned grace=%v, want %d", out["node_offline_notify_grace_seconds"], valid)
		}

		_, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
		var got api.SettingsOverviewResponse
		_ = json.Unmarshal(getRaw, &got)
		if got.NodeOfflineNotifyGraceSeconds != valid {
			t.Fatalf("persisted grace = %d, want %d", got.NodeOfflineNotifyGraceSeconds, valid)
		}
	}
}

func TestSettingsBatch1_ConsoleURLDecoupledFromAgentServerURL(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	enc, err := store.NewEncryptor(bytes.Repeat([]byte{0x33}, 32))
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}

	// Configure non-empty agent_server_url, leave console_url EMPTY.
	const forbiddenAgentURL = "https://agent-ingress-secret.internal.example:9443"
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAgentServerURL,
		ValueJSON: `"` + forbiddenAgentURL + `"`,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed agent_server_url: %v", err)
	}
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyNodeOfflineNotifyGraceSeconds,
		ValueJSON: "0",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed grace=0: %v", err)
	}

	resolver := api.NewConsoleBaseURLResolver(st)
	if got := resolver(ctx); got != "" {
		t.Fatalf("NewConsoleBaseURLResolver returned %q when console_url is empty (must never fall back to agent_server_url)", got)
	}

	var (
		mu       sync.Mutex
		payloads []string
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		payloads = append(payloads, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()

	targetEnc, err := enc.Encrypt(webhookSrv.URL + "/hook")
	if err != nil {
		t.Fatalf("encrypt target: %v", err)
	}
	if err := st.Notifications().CreateChannel(ctx, &store.NotificationChannel{
		ID:                  "nch_decouple",
		Name:                "Decouple Hook",
		ChannelType:         store.NotificationChannelGenericWebhook,
		TargetEncrypted:     targetEnc,
		TargetMasked:        "http://127.0.0.1/***",
		ExtraConfigJSON:     "{}",
		EventsJSON:          `["external_approval.pending","cron_triage.alert","node.status_alert"]`,
		AllowedPrivateCIDRs: "127.0.0.0/8",
		DebounceSec:         0,
		Enabled:             true,
		CreatedAt:           time.Now().UTC(),
		UpdatedAt:           time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	disp, err := notify.NewDispatcher(notify.DispatcherConfig{
		Store:           st,
		Encryptor:       enc,
		BaseURLResolver: resolver,
		RetryDelays:     []time.Duration{5 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	disp.Start(ctx)
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	}()

	// Emit all 3 notification types while console_url is empty.
	disp.EmitExternalApprovalPending(ctx, notify.ExternalApprovalPayload{
		ExecID:         "ext_decouple_1",
		ActorLabel:     "bot",
		NodeID:         "n1",
		NodeName:       "web-1",
		CommandPreview: "systemctl restart nginx",
	})
	disp.EmitCronTriageAlert(ctx, notify.CronTriageAlertPayload{
		TriageID:       "trg_decouple_1",
		CronJobID:      "crn_1",
		CronJobName:    "daily-check",
		Severity:       "critical",
		SummaryPreview: "high load",
	})
	nodeHandler := api.NewNodeStatusNotifyHandler(st, disp)
	nodeHandler(hub.NodeStatusEvent{
		NodeID:    "n1",
		OldStatus: store.NodeStatusOnline,
		NewStatus: store.NodeStatusOffline,
		Reason:    "heartbeat_timeout",
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	if len(payloads) < 3 {
		mu.Unlock()
		t.Fatalf("expected 3 delivered webhooks, got %d", len(payloads))
	}
	for i, body := range payloads[:3] {
		if strings.Contains(body, forbiddenAgentURL) || strings.Contains(body, "agent-ingress-secret.internal.example") {
			mu.Unlock()
			t.Fatalf("webhook #%d leaked agent_server_url when console_url is empty: %s", i, body)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			mu.Unlock()
			t.Fatalf("decode webhook #%d: %v", i, err)
		}
		if u, exists := parsed["url"]; exists && u != "" {
			mu.Unlock()
			t.Fatalf("webhook #%d unexpectedly included url=%v when console_url is empty", i, u)
		}
	}
	mu.Unlock()

	// Now configure console_url with trailing slash -> deep links MUST use console_url without double slashes.
	if err := st.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyConsoleURL,
		ValueJSON: `"https://console.ops.example/"`,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed console_url: %v", err)
	}
	if got := resolver(ctx); got != "https://console.ops.example" {
		t.Fatalf("resolver with trailing slash = %q, want %q", got, "https://console.ops.example")
	}

	nodeHandler(hub.NodeStatusEvent{
		NodeID:    "n1",
		OldStatus: store.NodeStatusOffline,
		NewStatus: store.NodeStatusOnline,
		Reason:    "reconnected",
	})
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) < 4 {
		t.Fatalf("expected 4th webhook (node recovery with console_url), got %d", len(payloads))
	}
	recoveryBody := payloads[3]
	if !strings.Contains(recoveryBody, `"https://console.ops.example/nodes"`) {
		t.Fatalf("recovery webhook missing clean console_url link: %s", recoveryBody)
	}
	if strings.Contains(recoveryBody, "console.ops.example//") || strings.Contains(recoveryBody, forbiddenAgentURL) {
		t.Fatalf("recovery webhook contains double slash or agent_server_url: %s", recoveryBody)
	}
}

func TestSettingsBatch1_AIMaxStepsOverridesLegacyProviderLimitOnSessionMessage(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("Batch1Pass!2026")
	ctx := context.Background()

	// Seed a legacy provider with max_tool_steps = 15.
	prov := &store.LLMProvider{
		ID:              "llm_legacy_15",
		Name:            "Legacy 15 Provider",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.com/v1",
		ModelID:         "gpt-4o",
		Temperature:     0.1,
		MaxToolSteps:    15,
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}
	if err := env.store.LLMProviders().Create(ctx, prov); err != nil {
		t.Fatalf("create legacy provider: %v", err)
	}

	// Set global ai_max_steps = 120 via API.
	putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"ai_max_steps": 120,
	})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT ai_max_steps=120 status=%d body=%s", putResp.StatusCode, string(putRaw))
	}

	// Create an empty-node session bound to the legacy provider.
	createResp, createRaw := env.doJSON(http.MethodPost, "/api/v1/sessions", token, map[string]any{
		"title":           "Max Steps Priority Check",
		"llm_provider_id": prov.ID,
		"node_ids":        []string{},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions status=%d body=%s", createResp.StatusCode, string(createRaw))
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createRaw, &created); err != nil || created.ID == "" {
		t.Fatalf("decode created session: %v body=%s", err, string(createRaw))
	}

	// 1. max_steps=121 MUST be rejected by the global 120 ceiling (not 15).
	overResp, overRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/messages", token, map[string]any{
		"content":   "check limit over",
		"max_steps": 121,
	})
	if overResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST messages max_steps=121 status=%d, want 400 (body=%s)", overResp.StatusCode, string(overRaw))
	}
	if !strings.Contains(string(overRaw), "(120)") {
		t.Fatalf("expected error referencing global limit (120), got: %s", string(overRaw))
	}

	// 2. max_steps=120 MUST NOT be rejected by legacy provider's 15 cap.
	okResp, okRaw := env.doJSON(http.MethodPost, "/api/v1/sessions/"+created.ID+"/messages", token, map[string]any{
		"content":   "check limit 120",
		"max_steps": 120,
	})
	if okResp.StatusCode == http.StatusBadRequest && strings.Contains(string(okRaw), "max_steps") {
		t.Fatalf("POST messages max_steps=120 was wrongly blocked by legacy provider limit: %s", string(okRaw))
	}
}
