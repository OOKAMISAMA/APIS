package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai"
	"github.com/OOKAMISAMA/APIS/internal/server/guard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func loginR1BTestAdmin(t *testing.T, baseURL, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": password,
	})
	resp, err := http.Post(baseURL+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status=%d, want 200", resp.StatusCode)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	return out.Token
}

// TestR1B_M03_SettingsPutAndProviderMutationClearsAutoReviewCache verifies M-03:
// PUT /api/v1/settings (auto_review), PUT /api/v1/settings/llm-providers/{id},
// and DELETE /api/v1/settings/llm-providers/{id} all invoke ClearAutoReviewCaches.
func TestR1B_M03_SettingsPutAndProviderMutationClearsAutoReviewCache(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	var clearAllCount atomic.Int32
	reviewer := &spyClearAllAutoReviewer{
		onClearAll: func() {
			clearAllCount.Add(1)
		},
	}

	g := guard.NewDefault()
	disp := &smartAutoSecAIDispatcher{tracker: &smartAutoSecDispatchTracker{}}
	orch, err := ai.NewOrchestrator(ai.OrchestratorConfig{
		Store:        st,
		Dispatcher:   disp,
		Guard:        g,
		AutoReviewer: reviewer,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Close()

	const adminPass = "R1BAudit!2026"
	srv, err := NewServer(ServerConfig{
		Store:                st,
		Guard:                g,
		Orchestrator:         orch,
		MasterKey:            bytes.Repeat([]byte{0x5A}, 32),
		JWTSecret:            []byte("r1b-audit-test-jwt-secret-32byte"),
		InitialAdminPassword: adminPass,
		Attachments:          AttachmentConfig{DisableBackgroundGC: true},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginR1BTestAdmin(t, ts.URL, adminPass)

	// Seed an LLM provider for update/delete tests.
	prov := &store.LLMProvider{
		ID:              "prov_r1b_cache",
		Name:            "R1B Provider",
		ProviderType:    store.ProviderTypeOpenAI,
		WireAPI:         store.WireAPIOpenAIChat,
		AuthType:        store.AuthTypeNone,
		BaseURL:         "https://api.example.com/v1",
		ModelID:         "gpt-4o-mini",
		ExtraConfigJSON: "{}",
		IsDefault:       true,
	}
	if err := st.LLMProviders().Create(ctx, prov); err != nil {
		t.Fatalf("create provider: %v", err)
	}

	doAuthReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, path, err)
		}
		return resp
	}

	// 1. PUT /api/v1/settings saving auto_review clears cache.
	resp1 := doAuthReq(http.MethodPut, "/api/v1/settings", map[string]any{
		"auto_review": map[string]any{
			"enabled":         true,
			"timeout_sec":     10,
			"min_confidence":  0.90,
			"max_concurrency": 3,
		},
	})
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/settings status=%d, want 200", resp1.StatusCode)
	}
	if clearAllCount.Load() != 1 {
		t.Fatalf("M-03 expected ClearAllCaches count=1 after PUT /api/v1/settings, got %d", clearAllCount.Load())
	}

	// 2. PUT /api/v1/settings/llm-providers/{id} clears cache.
	resp2 := doAuthReq(http.MethodPut, "/api/v1/settings/llm-providers/"+prov.ID, map[string]any{
		"name":     "R1B Provider Updated",
		"model_id": "gpt-4.1",
	})
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("PUT llm-provider status=%d, want 200", resp2.StatusCode)
	}
	if clearAllCount.Load() != 2 {
		t.Fatalf("M-03 expected ClearAllCaches count=2 after PUT llm-provider, got %d", clearAllCount.Load())
	}

	// 3. DELETE /api/v1/settings/llm-providers/{id} clears cache.
	resp3 := doAuthReq(http.MethodDelete, "/api/v1/settings/llm-providers/"+prov.ID, nil)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("DELETE llm-provider status=%d, want 200", resp3.StatusCode)
	}
	if clearAllCount.Load() != 3 {
		t.Fatalf("M-03 expected ClearAllCaches count=3 after DELETE llm-provider, got %d", clearAllCount.Load())
	}
}

// TestR1B_L01_ExpiredAutoModeNormalizedOnReadAndStartupBatchClear verifies L-01:
//  1. GET /api/v1/sessions/{id} normalizes expired auto_mode_until + smart_ops
//     to auto_mode_until=null & auto_mode_level="smart_readonly".
//  2. store.Sessions().ClearAllExpiredAutoModes batch-clears expired rows while
//     preserving active future auto-mode sessions.
func TestR1B_L01_ExpiredAutoModeNormalizedOnReadAndStartupBatchClear(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, ":memory:")
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	past := now.Add(-5 * time.Minute)
	future := now.Add(15 * time.Minute)

	expiredSess := &store.Session{
		ID:            "sess_l01_expired",
		Title:         "Expired SmartOps",
		AutoModeUntil: &past,
		AutoModeLevel: store.AutoModeLevelSmartOps,
		CreatedAt:     past,
		UpdatedAt:     past,
	}
	activeSess := &store.Session{
		ID:            "sess_l01_active",
		Title:         "Active SmartOps",
		AutoModeUntil: &future,
		AutoModeLevel: store.AutoModeLevelSmartOps,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := st.Sessions().Create(ctx, expiredSess); err != nil {
		t.Fatalf("create expired session: %v", err)
	}
	if err := st.Sessions().Create(ctx, activeSess); err != nil {
		t.Fatalf("create active session: %v", err)
	}

	const adminPass = "R1BAudit!2026"
	srv, err := NewServer(ServerConfig{
		Store:                st,
		Guard:                guard.NewDefault(),
		MasterKey:            bytes.Repeat([]byte{0x5A}, 32),
		JWTSecret:            []byte("r1b-audit-test-jwt-secret-32byte"),
		InitialAdminPassword: adminPass,
		Attachments:          AttachmentConfig{DisableBackgroundGC: true},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginR1BTestAdmin(t, ts.URL, adminPass)

	// 1. GET /api/v1/sessions/{expired} normalizes expired state on read.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/sessions/"+expiredSess.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET session: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET session status=%d, want 200", resp.StatusCode)
	}
	var detail struct {
		Session SessionResponse `json:"session"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	if detail.Session.AutoModeUntil != nil || detail.Session.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("L-01 FAILURE: expired session not normalized in API response: until=%v level=%q",
			detail.Session.AutoModeUntil, detail.Session.AutoModeLevel)
	}

	// 2. Startup batch cleanup clears expired row and preserves active row.
	cleared, err := st.Sessions().ClearAllExpiredAutoModes(ctx, now)
	if err != nil {
		t.Fatalf("ClearAllExpiredAutoModes: %v", err)
	}
	if cleared != 1 {
		t.Fatalf("L-01 expected cleared=1, got %d", cleared)
	}
	expAfter, err := st.Sessions().GetByID(ctx, expiredSess.ID)
	if err != nil {
		t.Fatalf("GetByID expired: %v", err)
	}
	if expAfter.AutoModeUntil != nil || expAfter.AutoModeLevel != store.AutoModeLevelSmartReadonly {
		t.Fatalf("L-01 expired DB row not cleared: until=%v level=%q", expAfter.AutoModeUntil, expAfter.AutoModeLevel)
	}
	actAfter, err := st.Sessions().GetByID(ctx, activeSess.ID)
	if err != nil {
		t.Fatalf("GetByID active: %v", err)
	}
	if actAfter.AutoModeUntil == nil || actAfter.AutoModeLevel != store.AutoModeLevelSmartOps {
		t.Fatalf("L-01 active DB row was unexpectedly cleared: until=%v level=%q", actAfter.AutoModeUntil, actAfter.AutoModeLevel)
	}
}

type spyClearAllAutoReviewer struct {
	ai.AutoReviewer
	onClearAll func()
}

func (s *spyClearAllAutoReviewer) ClearAllCaches() {
	if s.onClearAll != nil {
		s.onClearAll()
	}
}

var _ ai.CommandAutoReviewer = (*spyClearAllAutoReviewer)(nil)
