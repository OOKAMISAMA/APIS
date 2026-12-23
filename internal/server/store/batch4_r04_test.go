package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBatch4_R04_UpdateConfigCannotLeaveCrossOriginOAuthMismatch(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)

	exp := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	p := &LLMProvider{
		ID:                   "llm_r04_1",
		Name:                 "Codex Origin Guard",
		ProviderType:         ProviderTypeCodex,
		WireAPI:              WireAPIOpenAIResponses,
		AuthType:             AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api/codex",
		OAuthTokensEncrypted: "v1:tok-old",
		OAuthAccountID:       "acct_old_0001",
		OAuthExpiresAt:       &exp,
		ModelID:              "gpt-5-codex",
		Temperature:          0.1,
		MaxToolSteps:         15,
		ExtraConfigJSON:      "{}",
	}
	if err := s.LLMProviders().Create(ctx, p); err != nil {
		t.Fatalf("Create provider: %v", err)
	}

	// Path 1: Changing BaseURL cross-origin via UpdateConfig while old OAuth tokens exist
	// MUST be rejected (cannot leave new origin + old token).
	crossOrigin := *p
	crossOrigin.BaseURL = "https://evil.example/v1"
	if err := s.LLMProviders().UpdateConfig(ctx, &crossOrigin); !errors.Is(err, ErrConflict) {
		t.Fatalf("R-04 FAILURE: cross-origin UpdateConfig with active OAuth err=%v, want ErrConflict", err)
	}
	got, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.BaseURL != "https://chatgpt.com/backend-api/codex" || got.OAuthTokensEncrypted != "v1:tok-old" {
		t.Fatalf("provider mutated on rejected cross-origin UpdateConfig: base_url=%q token=%q", got.BaseURL, got.OAuthTokensEncrypted)
	}

	// Path 2: Stale snapshot with old BaseURL trying to edit Name after a concurrent
	// cross-origin BaseURL + new OAuth update MUST NOT revert BaseURL to old origin with new token.
	staleSnap, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID staleSnap: %v", err)
	}

	// Simulate concurrent migration to new origin + new OAuth token.
	migrated := *staleSnap
	migrated.BaseURL = "https://new.example/backend-api/codex"
	migrated.OAuthTokensEncrypted = "v1:tok-new"
	migrated.OAuthAccountID = "acct_new_0002"
	if err := s.LLMProviders().Update(ctx, &migrated); err != nil {
		t.Fatalf("concurrent full Update: %v", err)
	}
	if err := s.LLMProviders().UpdateOAuthTokens(ctx, p.ID, "v1:tok-new", "acct_new_0002", &exp); err != nil {
		t.Fatalf("UpdateOAuthTokens: %v", err)
	}

	staleSnap.Name = "Renamed Stale"
	if err := s.LLMProviders().UpdateConfig(ctx, staleSnap); !errors.Is(err, ErrConflict) {
		t.Fatalf("R-04 FAILURE: stale UpdateConfig reverting BaseURL err=%v, want ErrConflict", err)
	}
	afterStale, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID afterStale: %v", err)
	}
	if afterStale.BaseURL != "https://new.example/backend-api/codex" {
		t.Fatalf("R-04 FAILURE: stale UpdateConfig reverted base_url to %q while keeping new token %q",
			afterStale.BaseURL, afterStale.OAuthTokensEncrypted)
	}

	// Path 3: Metadata-only edit via UpdateConfigAndOAuth(UpdateBaseURL=false) succeeds
	// WITHOUT overwriting the concurrently updated BaseURL or OAuth token.
	staleNameOnly := *staleSnap
	staleNameOnly.Name = "Renamed Safely"
	if err := s.LLMProviders().UpdateConfigAndOAuth(ctx, ProviderConfigUpdateParams{
		Provider:      &staleNameOnly,
		UpdateBaseURL: false,
		OAuthMutation: ProviderOAuthKeep,
	}); err != nil {
		t.Fatalf("UpdateConfigAndOAuth metadata-only edit failed: %v", err)
	}
	afterSafe, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID afterSafe: %v", err)
	}
	if afterSafe.Name != "Renamed Safely" || afterSafe.BaseURL != "https://new.example/backend-api/codex" || afterSafe.OAuthTokensEncrypted != "v1:tok-new" {
		t.Fatalf("unexpected state after metadata-only edit: %+v", afterSafe)
	}

	// Path 4: Atomic cross-origin BaseURL change + OAuth replace succeeds in one transaction.
	ver := afterSafe.OAuthVersion
	expNext := exp.Add(2 * time.Hour)
	atomicNext := *afterSafe
	atomicNext.BaseURL = "https://third.example/codex"
	if err := s.LLMProviders().UpdateConfigAndOAuth(ctx, ProviderConfigUpdateParams{
		Provider:             &atomicNext,
		UpdateBaseURL:        true,
		ExpectedBaseURL:      afterSafe.BaseURL,
		ExpectedOAuthVersion: &ver,
		OAuthMutation:        ProviderOAuthReplace,
		OAuthTokensEncrypted: "v1:tok-third",
		OAuthAccountID:       "acct_third_0003",
		OAuthExpiresAt:       &expNext,
	}); err != nil {
		t.Fatalf("atomic cross-origin replace failed: %v", err)
	}
	afterThird, err := s.LLMProviders().GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID afterThird: %v", err)
	}
	if afterThird.BaseURL != "https://third.example/codex" || afterThird.OAuthTokensEncrypted != "v1:tok-third" || afterThird.OAuthVersion != ver+1 {
		t.Fatalf("unexpected state after atomic replace: %+v", afterThird)
	}
}
