package oauth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch4_R04_BoundOriginMismatchRefusesTokenRelease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	mgr := newCodexOAuthManager(ctx, repo, enc, http.DefaultClient, nil, withNowFunc(func() time.Time { return now }))

	exp := now.Add(time.Hour)
	boundEnc, err := mgr.encryptStoredTokens(storedOAuthTokens{
		AccessToken:  "eyJ.valid.token",
		RefreshToken: "rt_valid",
		AccountID:    "acct_origin_bound_01",
		ExpiresAt:    exp.Unix(),
		BoundOrigin:  store.NormalizeBaseURLOrigin("https://chatgpt.com/backend-api/codex"),
	})
	if err != nil {
		t.Fatalf("encryptStoredTokens: %v", err)
	}

	// Seed provider with matching origin: GetValidToken succeeds and exposes BoundOrigin.
	repo.seed(&store.LLMProvider{
		ID:                   "prov_origin_1",
		Name:                 "Codex",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		BaseURL:              "https://chatgpt.com/backend-api/codex",
		OAuthTokensEncrypted: boundEnc,
		OAuthAccountID:       "acct_origin_bound_01",
		OAuthExpiresAt:       &exp,
		ModelID:              "gpt-5-codex",
		ExtraConfigJSON:      "{}",
	})

	tok, err := mgr.GetValidToken(ctx, "prov_origin_1")
	if err != nil {
		t.Fatalf("GetValidToken on matching origin failed: %v", err)
	}
	if tok.BoundOrigin != "https://chatgpt.com:443" {
		t.Fatalf("BoundOrigin = %q, want https://chatgpt.com:443", tok.BoundOrigin)
	}

	// Mutate DB row BaseURL directly to an attacker origin without rotating tokens:
	// defense-in-depth MUST refuse to release the token with ErrOAuthOriginMismatch.
	repo.mu.Lock()
	repo.providers["prov_origin_1"].BaseURL = "https://attacker.example/v1"
	repo.mu.Unlock()

	if _, err := mgr.GetValidToken(ctx, "prov_origin_1"); !errors.Is(err, ErrOAuthOriginMismatch) {
		t.Fatalf("GetValidToken on mismatched origin err = %v, want ErrOAuthOriginMismatch", err)
	}
}
