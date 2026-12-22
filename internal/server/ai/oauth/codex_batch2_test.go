package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestSEC07_RevokeCancelsAndWaitsInflightRefresh_NoTokenResurrection(t *testing.T) {
	ctx := context.Background()
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	oldExpires := now.Add(2 * time.Minute) // within 5m refresh margin
	oldAccess := fakeJWT("acct_old_1234567890", "old-access")
	oldBlob, err := enc.Encrypt(`{"access_token":"` + oldAccess + `","refresh_token":"rt_old","account_id":"acct_old_1234567890","expires_at":` +
		jsonNumber(oldExpires.Unix()) + `}`)
	if err != nil {
		t.Fatalf("encrypt old token: %v", err)
	}
	repo.seed(&store.LLMProvider{
		ID:                   "prov_sec07_1",
		Name:                 "Codex",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api/codex",
		OAuthTokensEncrypted: oldBlob,
		OAuthAccountID:       "acct_old_1234567890",
		OAuthExpiresAt:       &oldExpires,
		ModelID:              "gpt-5-codex",
		ExtraConfigJSON:      "{}",
	})

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(refreshStarted)
		select {
		case <-r.Context().Done():
			return
		case <-releaseRefresh:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fakeJWT("acct_old_1234567890", "resurrected-access"),
			"refresh_token": "rt_resurrected",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(
		ctx,
		repo,
		enc,
		srv.Client(),
		slog.Default(),
		withTokenURL(srv.URL),
		withNowFunc(func() time.Time { return now }),
		withRefreshTimeout(5*time.Second),
	)

	refreshDone := make(chan error, 1)
	go func() {
		_, err := mgr.GetValidToken(ctx, "prov_sec07_1")
		refreshDone <- err
	}()

	select {
	case <-refreshStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for refresh request to start")
	}

	revokeDone := make(chan error, 1)
	go func() {
		revokeDone <- mgr.RevokeProvider(ctx, "prov_sec07_1")
	}()

	// Wait briefly to give RevokeProvider a chance to cancel the in-flight request.
	select {
	case err := <-revokeDone:
		if err != nil {
			t.Fatalf("RevokeProvider failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseRefresh)
		t.Fatal("RevokeProvider blocked instead of canceling in-flight refresh")
	}

	// Wait for refresh goroutine to finish; it must have been canceled by RevokeProvider
	// BEFORE releaseRefresh is ever closed!
	refreshErr := <-refreshDone
	close(releaseRefresh)

	if !errors.Is(refreshErr, context.Canceled) {
		t.Fatalf("expected in-flight refresh to be canceled by RevokeProvider, got err=%v", refreshErr)
	}

	got, err := repo.GetByID(ctx, "prov_sec07_1")
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if got.OAuthTokensEncrypted != "" || got.OAuthAccountID != "" || got.OAuthExpiresAt != nil {
		t.Fatalf("revoked OAuth token was resurrected by in-flight refresh: encrypted=%q account=%q expires=%v",
			got.OAuthTokensEncrypted, got.OAuthAccountID, got.OAuthExpiresAt)
	}
	if _, err := mgr.GetValidToken(ctx, "prov_sec07_1"); !errors.Is(err, ErrOAuthNotConnected) {
		t.Fatalf("GetValidToken after revoke err = %v, want ErrOAuthNotConnected", err)
	}
}

func TestSEC07_RevokePurgesProviderPKCEFlows(t *testing.T) {
	ctx := context.Background()
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	repo.seed(&store.LLMProvider{
		ID:              "prov_sec07_flow",
		Name:            "Codex Flow",
		ProviderType:    store.ProviderTypeCodex,
		WireAPI:         store.WireAPIOpenAIResponses,
		AuthType:        store.AuthTypeOAuthCodex,
		BaseURL:         "https://chatgpt.com/backend-api/codex",
		ModelID:         "gpt-5-codex",
		ExtraConfigJSON: "{}",
	})
	repo.seed(&store.LLMProvider{
		ID:              "prov_sec07_other",
		Name:            "Codex Other",
		ProviderType:    store.ProviderTypeCodex,
		WireAPI:         store.WireAPIOpenAIResponses,
		AuthType:        store.AuthTypeOAuthCodex,
		BaseURL:         "https://chatgpt.com/backend-api/codex",
		ModelID:         "gpt-5-codex",
		ExtraConfigJSON: "{}",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fakeJWT("acct_new_1234567890", "new"),
			"refresh_token": "rt_new",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(
		ctx,
		repo,
		enc,
		srv.Client(),
		slog.Default(),
		withTokenURL(srv.URL),
		withNowFunc(func() time.Time { return now }),
	)

	flow1, err := mgr.StartPKCEFlow("prov_sec07_flow")
	if err != nil {
		t.Fatalf("StartPKCEFlow(1): %v", err)
	}
	flow2, err := mgr.StartPKCEFlow("prov_sec07_other")
	if err != nil {
		t.Fatalf("StartPKCEFlow(2): %v", err)
	}

	u1, _ := url.Parse(flow1.AuthorizeURL)
	state1 := u1.Query().Get("state")
	u2, _ := url.Parse(flow2.AuthorizeURL)
	state2 := u2.Query().Get("state")

	if err := mgr.RevokeProvider(ctx, "prov_sec07_flow"); err != nil {
		t.Fatalf("RevokeProvider: %v", err)
	}

	// Flow belonging to revoked provider MUST be purged.
	if _, err := mgr.ExchangeCode(ctx, flow1.FlowID, "code_1", state1); !errors.Is(err, ErrFlowNotFound) {
		t.Fatalf("ExchangeCode on revoked provider flow err = %v, want ErrFlowNotFound", err)
	}

	// Unrelated provider's flow MUST remain usable.
	if _, err := mgr.ExchangeCode(ctx, flow2.FlowID, "code_2", state2); err != nil {
		t.Fatalf("ExchangeCode on unrelated provider flow failed: %v", err)
	}
}

func TestSEC07_ExchangeCodeCancelsInflightRefreshAndWins(t *testing.T) {
	ctx := context.Background()
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	oldExpires := now.Add(2 * time.Minute)
	oldAccess := fakeJWT("acct_old_1234567890", "old")
	oldBlob, err := enc.Encrypt(`{"access_token":"` + oldAccess + `","refresh_token":"rt_old","account_id":"acct_old_1234567890","expires_at":` +
		jsonNumber(oldExpires.Unix()) + `}`)
	if err != nil {
		t.Fatalf("encrypt old: %v", err)
	}
	repo.seed(&store.LLMProvider{
		ID:                   "prov_sec07_exch",
		Name:                 "Codex Exchange",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api/codex",
		OAuthTokensEncrypted: oldBlob,
		OAuthAccountID:       "acct_old_1234567890",
		OAuthExpiresAt:       &oldExpires,
		ModelID:              "gpt-5-codex",
		ExtraConfigJSON:      "{}",
	})

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	newAccess := fakeJWT("acct_fresh_9876543210", "fresh-exchange")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grantType := r.FormValue("grant_type")
		if grantType == "refresh_token" {
			close(refreshStarted)
			select {
			case <-r.Context().Done():
				return
			case <-releaseRefresh:
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  fakeJWT("acct_old_1234567890", "stale-refresh"),
				"refresh_token": "rt_stale",
				"expires_in":    3600,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccess,
			"refresh_token": "rt_fresh",
			"expires_in":    7200,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(
		ctx,
		repo,
		enc,
		srv.Client(),
		slog.Default(),
		withTokenURL(srv.URL),
		withNowFunc(func() time.Time { return now }),
		withRefreshTimeout(5*time.Second),
	)

	flow, err := mgr.StartPKCEFlow("prov_sec07_exch")
	if err != nil {
		t.Fatalf("StartPKCEFlow: %v", err)
	}
	u, _ := url.Parse(flow.AuthorizeURL)
	state := u.Query().Get("state")

	refreshDone := make(chan error, 1)
	go func() {
		_, err := mgr.GetValidToken(ctx, "prov_sec07_exch")
		refreshDone <- err
	}()

	<-refreshStarted

	res, err := mgr.ExchangeCode(ctx, flow.FlowID, "code_fresh", state)
	if err != nil {
		t.Fatalf("ExchangeCode failed: %v", err)
	}
	if !res.Connected {
		t.Fatalf("expected connected exchange result")
	}

	<-refreshDone
	close(releaseRefresh)

	tok, err := mgr.GetValidToken(ctx, "prov_sec07_exch")
	if err != nil {
		t.Fatalf("GetValidToken after exchange failed: %v", err)
	}
	if tok.AccessToken != newAccess || tok.AccountID != "acct_fresh_9876543210" {
		t.Fatalf("expected fresh exchanged token to win, got account=%q token=%q", tok.AccountID, tok.AccessToken)
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
