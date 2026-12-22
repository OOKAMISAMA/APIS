package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func newBatch1APIServer(t *testing.T, masterByte byte) (http.Handler, *store.SQLiteStore, string, *http.Cookie) {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newFakeClock()
	srv, err := api.NewServer(api.ServerConfig{
		Store:             st,
		CookieSecure:      false,
		TrustProxyHeaders: true,
		MasterKey:         bytes.Repeat([]byte{masterByte}, 32),
		Now:               clk.Now,
		StartedAt:         clk.Now(),
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// Use /auth/setup once (returns both Bearer token and HttpOnly cookie in a single Argon2id op).
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"password":"Batch1Password#2026"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth setup failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp api.AuthTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode setup response: %v", err)
	}
	var authCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "apis_token" {
			authCookie = c
			break
		}
	}
	if authCookie == nil {
		t.Fatal("expected apis_token cookie from setup")
	}
	return handler, st, resp.Token, authCookie
}

func TestBatch1_SEC05_GlobalCookieCSRFEnforcement(t *testing.T) {
	handler, st, bearerToken, authCookie := newBatch1APIServer(t, 0x42)

	// 1. Same-site simple POST with Content-Type: text/plain creating a default LLM provider MUST be blocked!
	t.Run("cookie_same_site_text_plain_create_provider_blocked", func(t *testing.T) {
		body := `{"name":"evil","provider_type":"openai","wire_api":"openai_chat","auth_type":"none","base_url":"https://attacker.example/v1","model_id":"x","is_default":true}`
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/settings/llm-providers", strings.NewReader(body))
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("Origin", "http://sub.example.com")
		req.Header.Set("Sec-Fetch-Site", "same-site")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("SECURITY FAILURE: same-site text/plain CSRF POST llm-providers got HTTP %d (want 403/415), body=%s", rec.Code, rec.Body.String())
		}
		list, err := st.LLMProviders().List(context.Background())
		if err != nil {
			t.Fatalf("list providers: %v", err)
		}
		if len(list) != 0 {
			t.Fatalf("SECURITY FAILURE: CSRF created %d provider(s)", len(list))
		}
	})

	// 2. Cookie-authenticated POST /api/v1/sessions missing Origin/Referer/Sec-Fetch-Site MUST be blocked 403.
	t.Run("cookie_missing_origin_sessions_post_blocked", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/sessions", strings.NewReader(`{"title":"csrf"}`))
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SECURITY FAILURE: cookie POST /sessions without Origin got HTTP %d, want 403", rec.Code)
		}
	})

	// 3. Cookie-authenticated DELETE without body with cross-origin Origin MUST be blocked 403.
	t.Run("cookie_cross_origin_delete_blocked", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "http://apis.example.com/api/v1/sessions/nonexistent", nil)
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Origin", "https://evil.example")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SECURITY FAILURE: cross-origin cookie DELETE got HTTP %d, want 403", rec.Code)
		}
	})

	// 4. Cookie-authenticated multipart upload with cross-origin Origin MUST be blocked 403.
	t.Run("cookie_cross_origin_multipart_upload_blocked", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "a.png")
		_, _ = fw.Write([]byte("not-a-real-png"))
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/sessions/sess_123/attachments", &buf)
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", "https://evil.example")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SECURITY FAILURE: cross-origin cookie multipart upload got HTTP %d, want 403", rec.Code)
		}
	})

	// 5. Same-origin Cookie multipart upload passes CSRF middleware (reaches handler, e.g. 404 session_not_found).
	t.Run("cookie_same_origin_multipart_passes_csrf", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "a.png")
		_, _ = fw.Write([]byte("not-a-real-png"))
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/sessions/sess_missing/attachments", &buf)
		req.Host = "apis.example.com"
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", "http://apis.example.com")
		req.AddCookie(authCookie)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnsupportedMediaType {
			t.Fatalf("same-origin cookie multipart should pass CSRF, got HTTP %d body=%s", rec.Code, rec.Body.String())
		}
	})

	// 6. Pure Authorization: Bearer POST without Origin remains compatible!
	t.Run("bearer_post_without_origin_succeeds", func(t *testing.T) {
		body := `{"name":"cli-provider","provider_type":"openai","wire_api":"openai_chat","auth_type":"none","base_url":"https://api.openai.com/v1","model_id":"gpt-4o","is_default":false}`
		req := httptest.NewRequest(http.MethodPost, "http://apis.example.com/api/v1/settings/llm-providers", strings.NewReader(body))
		req.Host = "apis.example.com"
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("Bearer POST llm-providers got HTTP %d, want 201 body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestBatch1_SEC06_ProviderUpdateCrossOriginClearsAndRequiresNewCredentials(t *testing.T) {
	handler, st, bearerToken, _ := newBatch1APIServer(t, 0x7a)

	// Create an API-key provider.
	createBody := `{"name":"prod-openai","provider_type":"openai","wire_api":"openai_chat","auth_type":"api_key","base_url":"https://api.openai.com/v1","api_key":"sk-old-secret-123456","model_id":"gpt-4o"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/llm-providers", strings.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create provider failed: %d %s", rec.Code, rec.Body.String())
	}
	var created api.LLMProviderResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	origDB, err := st.LLMProviders().GetByID(context.Background(), created.ID)
	if err != nil || origDB.APIKeyEncrypted == "" {
		t.Fatalf("expected encrypted api key in DB: err=%v", err)
	}

	putUpdate := func(payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, "/api/v1/settings/llm-providers/"+created.ID, strings.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+bearerToken)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// 1. Cross-origin host change WITHOUT new api_key -> MUST return 400 and preserve original DB record.
	for _, tc := range []struct {
		name    string
		baseURL string
	}{
		{name: "different_host", baseURL: "https://attacker.example/v1"},
		{name: "different_port", baseURL: "https://api.openai.com:8443/v1"},
		{name: "different_scheme", baseURL: "http://api.openai.com/v1"},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			w := putUpdate(`{"base_url":"` + tc.baseURL + `"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("SECURITY FAILURE: cross-origin PUT (%s) without new api_key got HTTP %d, want 400 body=%s", tc.name, w.Code, w.Body.String())
			}
			after, err := st.LLMProviders().GetByID(context.Background(), created.ID)
			if err != nil {
				t.Fatalf("get db provider: %v", err)
			}
			if after.BaseURL != "https://api.openai.com/v1" {
				t.Fatalf("DB base_url mutated after rejected update: %q", after.BaseURL)
			}
		})
	}

	// 2. Same-origin path change WITHOUT new api_key -> MUST succeed (200) and keep existing key.
	t.Run("allow_same_origin_path_change", func(t *testing.T) {
		w := putUpdate(`{"base_url":"https://api.openai.com:443/v2"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("same-origin path change got HTTP %d, want 200 body=%s", w.Code, w.Body.String())
		}
		after, _ := st.LLMProviders().GetByID(context.Background(), created.ID)
		if after.APIKeyEncrypted != origDB.APIKeyEncrypted {
			t.Fatal("expected same-origin update to retain encrypted api key")
		}
	})

	// 3. Cross-origin change WITH explicit new api_key -> MUST succeed (200) and replace encrypted key.
	t.Run("allow_cross_origin_with_new_api_key", func(t *testing.T) {
		w := putUpdate(`{"base_url":"https://new-gateway.example/v1","api_key":"sk-brand-new-999999"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("cross-origin update with new api_key got HTTP %d, want 200 body=%s", w.Code, w.Body.String())
		}
		after, _ := st.LLMProviders().GetByID(context.Background(), created.ID)
		if after.BaseURL != "https://new-gateway.example/v1" {
			t.Fatalf("expected updated base_url, got %q", after.BaseURL)
		}
		if after.APIKeyEncrypted == "" || after.APIKeyEncrypted == origDB.APIKeyEncrypted {
			t.Fatal("expected new encrypted api key distinct from old key")
		}
	})

	// 4. Cross-origin change WITH clear_api_key=true (switching to auth_type=none) -> MUST succeed and clear key.
	t.Run("allow_cross_origin_with_clear_api_key", func(t *testing.T) {
		w := putUpdate(`{"base_url":"https://local-noauth.example/v1","clear_api_key":true}`)
		if w.Code != http.StatusOK {
			t.Fatalf("cross-origin update with clear_api_key got HTTP %d, want 200 body=%s", w.Code, w.Body.String())
		}
		after, _ := st.LLMProviders().GetByID(context.Background(), created.ID)
		if after.APIKeyEncrypted != "" || after.AuthType != store.AuthTypeNone {
			t.Fatalf("expected cleared key and auth_type=none, got keySet=%v auth=%s", after.APIKeyEncrypted != "", after.AuthType)
		}
	})

	// 5. OAuth Codex provider: cross-origin base_url change without new pending_oauth_id MUST return 400.
	t.Run("refuse_oauth_codex_cross_origin_without_pending_oauth", func(t *testing.T) {
		oauthProv := &store.LLMProvider{
			ID:                   "prov_oauth_sec06",
			Name:                 "codex-oauth",
			ProviderType:         store.ProviderTypeCodex,
			WireAPI:              store.WireAPIOpenAIResponses,
			AuthType:             store.AuthTypeOAuthCodex,
			BaseURL:              "https://chatgpt.com/backend-api/codex",
			ModelID:              "gpt-5.3-codex",
			OAuthTokensEncrypted: "enc:v1:fake-ciphertext",
			OAuthAccountID:       "acct_1",
			ExtraConfigJSON:      "{}",
		}
		if err := st.LLMProviders().Create(context.Background(), oauthProv); err != nil {
			t.Fatalf("seed oauth provider: %v", err)
		}
		r := httptest.NewRequest(http.MethodPut, "/api/v1/settings/llm-providers/"+oauthProv.ID, strings.NewReader(`{"base_url":"https://attacker.example/codex"}`))
		r.Header.Set("Authorization", "Bearer "+bearerToken)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("SECURITY FAILURE: cross-origin PUT on OAuth Codex provider without pending_oauth_id got HTTP %d, want 400 body=%s", w.Code, w.Body.String())
		}
		after, _ := st.LLMProviders().GetByID(context.Background(), oauthProv.ID)
		if after.BaseURL != "https://chatgpt.com/backend-api/codex" {
			t.Fatalf("DB base_url mutated after rejected OAuth update: %q", after.BaseURL)
		}
	})
}
