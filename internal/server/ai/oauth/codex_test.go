package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// fakeJWT builds an unsigned synthetic JWT carrying payload["https://api.openai.com/auth"].chatgpt_account_id
// strictly for unit tests (never real credentials).
func fakeJWT(accountID, marker string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadObj := map[string]any{
		"sub":    "test-user-" + marker,
		"marker": marker,
		codexJWTAuthClaimKey: map[string]any{
			"chatgpt_account_id": accountID,
		},
	}
	payloadRaw, _ := json.Marshal(payloadObj)
	payload := base64.RawURLEncoding.EncodeToString(payloadRaw)
	sig := base64.RawURLEncoding.EncodeToString([]byte("fake-signature-" + marker))
	return header + "." + payload + "." + sig
}

func newTestEncryptor(t *testing.T) *store.Encryptor {
	t.Helper()
	key := bytes.Repeat([]byte{0x42}, 32)
	enc, err := store.NewEncryptor(key)
	if err != nil {
		t.Fatalf("NewEncryptor failed: %v", err)
	}
	return enc
}

// mockProviderRepo is a thread-safe in-memory store.LLMProviderRepository for testing.
type mockProviderRepo struct {
	mu          sync.RWMutex
	providers   map[string]*store.LLMProvider
	updateCalls int
	onUpdate    func(id string)
}

func newMockProviderRepo() *mockProviderRepo {
	return &mockProviderRepo{
		providers: make(map[string]*store.LLMProvider),
	}
}

func (r *mockProviderRepo) seed(p *store.LLMProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *p
	if p.OAuthExpiresAt != nil {
		ts := *p.OAuthExpiresAt
		cp.OAuthExpiresAt = &ts
	}
	r.providers[p.ID] = &cp
}

func (r *mockProviderRepo) Create(_ context.Context, p *store.LLMProvider) error {
	r.seed(p)
	return nil
}

func (r *mockProviderRepo) GetByID(_ context.Context, id string) (*store.LLMProvider, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *p
	if p.OAuthExpiresAt != nil {
		ts := *p.OAuthExpiresAt
		cp.OAuthExpiresAt = &ts
	}
	return &cp, nil
}

func (r *mockProviderRepo) GetDefault(_ context.Context) (*store.LLMProvider, error) {
	return nil, store.ErrNotFound
}

func (r *mockProviderRepo) List(_ context.Context) ([]*store.LLMProvider, error) {
	return nil, nil
}

func (r *mockProviderRepo) Update(_ context.Context, p *store.LLMProvider) error {
	r.seed(p)
	return nil
}

func (r *mockProviderRepo) UpdateConfig(_ context.Context, p *store.LLMProvider) error {
	return r.UpdateConfigAndOAuth(context.Background(), store.ProviderConfigUpdateParams{
		Provider:      p,
		UpdateBaseURL: true,
		OAuthMutation: store.ProviderOAuthKeep,
	})
}

func (r *mockProviderRepo) UpdateConfigAndOAuth(_ context.Context, params store.ProviderConfigUpdateParams) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := params.Provider
	existing, ok := r.providers[p.ID]
	if !ok {
		return store.ErrNotFound
	}
	if params.ExpectedBaseURL != "" && existing.BaseURL != params.ExpectedBaseURL {
		return store.ErrConflict
	}
	if params.ExpectedOAuthVersion != nil && existing.OAuthVersion != *params.ExpectedOAuthVersion {
		return store.ErrConflict
	}
	cp := *p
	if !params.UpdateBaseURL {
		cp.BaseURL = existing.BaseURL
	}
	switch params.OAuthMutation {
	case store.ProviderOAuthClear:
		cp.OAuthTokensEncrypted = ""
		cp.OAuthAccountID = ""
		cp.OAuthExpiresAt = nil
		cp.OAuthVersion = existing.OAuthVersion + 1
	case store.ProviderOAuthReplace:
		cp.OAuthTokensEncrypted = params.OAuthTokensEncrypted
		cp.OAuthAccountID = params.OAuthAccountID
		cp.OAuthExpiresAt = params.OAuthExpiresAt
		cp.OAuthVersion = existing.OAuthVersion + 1
	default:
		cp.OAuthTokensEncrypted = existing.OAuthTokensEncrypted
		cp.OAuthAccountID = existing.OAuthAccountID
		cp.OAuthExpiresAt = existing.OAuthExpiresAt
		cp.OAuthVersion = existing.OAuthVersion
	}
	r.providers[p.ID] = &cp
	return nil
}

func (r *mockProviderRepo) UpdateOAuthTokens(_ context.Context, id, tokensEncrypted, accountID string, expiresAt *time.Time) error {
	r.mu.Lock()
	p, ok := r.providers[id]
	if !ok {
		r.mu.Unlock()
		return store.ErrNotFound
	}
	p.OAuthTokensEncrypted = tokensEncrypted
	p.OAuthAccountID = accountID
	if expiresAt != nil {
		ts := *expiresAt
		p.OAuthExpiresAt = &ts
	} else {
		p.OAuthExpiresAt = nil
	}
	p.OAuthVersion++
	r.updateCalls++
	cb := r.onUpdate
	r.mu.Unlock()

	if cb != nil {
		cb(id)
	}
	return nil
}

func (r *mockProviderRepo) UpdateOAuthTokensCAS(_ context.Context, id string, expectedVersion int64, expectedEncrypted, tokensEncrypted, accountID string, expiresAt *time.Time) (int64, error) {
	r.mu.Lock()
	p, ok := r.providers[id]
	if !ok {
		r.mu.Unlock()
		return 0, store.ErrNotFound
	}
	if p.OAuthVersion != expectedVersion || p.OAuthTokensEncrypted != expectedEncrypted {
		r.mu.Unlock()
		return 0, store.ErrConflict
	}
	p.OAuthTokensEncrypted = tokensEncrypted
	p.OAuthAccountID = accountID
	if expiresAt != nil {
		ts := *expiresAt
		p.OAuthExpiresAt = &ts
	} else {
		p.OAuthExpiresAt = nil
	}
	p.OAuthVersion++
	ver := p.OAuthVersion
	r.updateCalls++
	cb := r.onUpdate
	r.mu.Unlock()

	if cb != nil {
		cb(id)
	}
	return ver, nil
}

func (r *mockProviderRepo) SetDefault(_ context.Context, _ string) error { return nil }
func (r *mockProviderRepo) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.providers, id)
	return nil
}

func TestStartPKCEFlow_AuthorizeURLAndLimits(t *testing.T) {
	enc := newTestEncryptor(t)
	mgr := newCodexOAuthManager(context.Background(), newMockProviderRepo(), enc, http.DefaultClient, nil)

	res, err := mgr.StartPKCEFlow("llm_codex_1")
	if err != nil {
		t.Fatalf("StartPKCEFlow failed: %v", err)
	}
	if !strings.HasPrefix(res.FlowID, "oauth_") {
		t.Fatalf("unexpected flow_id format: %q", res.FlowID)
	}
	if time.Until(res.ExpiresAt) < 9*time.Minute || time.Until(res.ExpiresAt) > 11*time.Minute {
		t.Fatalf("unexpected expires_at: %v", res.ExpiresAt)
	}

	u, err := url.Parse(res.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse authorize_url: %v", err)
	}
	if u.Scheme != "https" || u.Host != "auth.openai.com" || u.Path != "/oauth/authorize" {
		t.Fatalf("unexpected authorize base url: %s", res.AuthorizeURL)
	}
	q := u.Query()
	if q.Get("response_type") != "code" {
		t.Errorf("response_type = %q, want code", q.Get("response_type"))
	}
	if q.Get("client_id") != CodexClientID {
		t.Errorf("client_id = %q, want %q", q.Get("client_id"), CodexClientID)
	}
	if q.Get("redirect_uri") != CodexRedirectURI {
		t.Errorf("redirect_uri = %q, want %q", q.Get("redirect_uri"), CodexRedirectURI)
	}
	if q.Get("scope") != CodexScope {
		t.Errorf("scope = %q, want %q", q.Get("scope"), CodexScope)
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method = %q, want S256", q.Get("code_challenge_method"))
	}
	if q.Get("originator") != "apis" {
		t.Errorf("originator = %q, want apis", q.Get("originator"))
	}
	if q.Get("state") == "" {
		t.Errorf("expected non-empty state")
	}

	// Verify code_challenge matches SHA256(stored code_verifier) and code_verifier is not in URL.
	mgr.flowsMu.Lock()
	entry := mgr.flows[res.FlowID]
	mgr.flowsMu.Unlock()
	if entry == nil {
		t.Fatalf("expected flow stored in memory")
	}
	if strings.Contains(res.AuthorizeURL, entry.codeVerifier) {
		t.Fatalf("authorize_url must never leak code_verifier")
	}
	sum := sha256.Sum256([]byte(entry.codeVerifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if q.Get("code_challenge") != wantChallenge {
		t.Errorf("code_challenge = %q, want %q", q.Get("code_challenge"), wantChallenge)
	}

	// Verify flow table cap (64) evicts oldest entries.
	firstFlowID := res.FlowID
	for i := 0; i < DefaultFlowLimit; i++ {
		if _, err := mgr.StartPKCEFlow(""); err != nil {
			t.Fatalf("StartPKCEFlow #%d failed: %v", i, err)
		}
	}
	mgr.flowsMu.Lock()
	count := len(mgr.flows)
	_, firstExists := mgr.flows[firstFlowID]
	mgr.flowsMu.Unlock()
	if count != DefaultFlowLimit {
		t.Fatalf("flows count = %d, want %d", count, DefaultFlowLimit)
	}
	if firstExists {
		t.Fatalf("oldest flow %q should have been evicted", firstFlowID)
	}
}

func TestExchangeCallback_AllBranches(t *testing.T) {
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()
	repo.seed(&store.LLMProvider{
		ID:           "llm_existing",
		Name:         "Codex Prod",
		ProviderType: store.ProviderTypeCodex,
		WireAPI:      store.WireAPIOpenAIResponses,
		AuthType:     store.AuthTypeOAuthCodex,
		BaseURL:      "https://chatgpt.com/backend-api",
		ModelID:      "gpt-5.4",
	})

	var lastForm url.Values
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		lastForm = r.PostForm
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fakeJWT("acct_1234567890abcd", "exch"),
			"refresh_token": "rt_test_fake_refresh_0001",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(
		context.Background(),
		repo,
		enc,
		srv.Client(),
		nil,
		withTokenURL(srv.URL+"/oauth/token"),
	)

	// 1. Bare code missing state -> rejected with Chinese hint, AND flow_id MUST remain usable.
	start1, err := mgr.StartPKCEFlow("llm_existing")
	if err != nil {
		t.Fatalf("StartPKCEFlow failed: %v", err)
	}
	parsedAuth1, _ := url.Parse(start1.AuthorizeURL)
	state1 := parsedAuth1.Query().Get("state")

	_, err = mgr.ExchangeCallback(context.Background(), start1.FlowID, "bare_code_without_state")
	if !errors.Is(err, ErrInvalidCallbackInput) {
		t.Fatalf("bare code error = %v, want ErrInvalidCallbackInput", err)
	}
	if !strings.Contains(err.Error(), "state") {
		t.Errorf("expected helpful Chinese hint mentioning state, got: %v", err)
	}

	// Truncated URL missing code -> also preserves flow_id.
	_, err = mgr.ExchangeCallback(context.Background(), start1.FlowID, "http://localhost:1455/auth/callback?state="+state1)
	if !errors.Is(err, ErrInvalidCallbackInput) {
		t.Fatalf("missing code error = %v, want ErrInvalidCallbackInput", err)
	}

	// Now paste the full valid callback URL with the SAME flow_id -> must succeed!
	fullCallback := fmt.Sprintf("http://localhost:1455/auth/callback?code=authcode_full_01&state=%s", state1)
	exch1, err := mgr.ExchangeCallback(context.Background(), start1.FlowID, fullCallback)
	if err != nil {
		t.Fatalf("valid full URL exchange after syntax error failed: %v", err)
	}
	if !exch1.Connected || exch1.ProviderID != "llm_existing" || exch1.PendingOAuthID != "" {
		t.Fatalf("unexpected exchange result: %+v", exch1)
	}
	if exch1.AccountIDMasked != "acct***abcd" {
		t.Errorf("AccountIDMasked = %q, want acct***abcd", exch1.AccountIDMasked)
	}
	if exch1.Status != OAuthStatusValid {
		t.Errorf("Status = %q, want valid", exch1.Status)
	}

	// Verify form parameters sent to OpenAI token endpoint.
	mu.Lock()
	gotGrant := lastForm.Get("grant_type")
	gotClient := lastForm.Get("client_id")
	gotCode := lastForm.Get("code")
	gotVerifier := lastForm.Get("code_verifier")
	gotRedirect := lastForm.Get("redirect_uri")
	mu.Unlock()
	if gotGrant != "authorization_code" || gotClient != CodexClientID || gotCode != "authcode_full_01" || gotVerifier == "" || gotRedirect != CodexRedirectURI {
		t.Fatalf("unexpected token exchange form: grant=%q client=%q code=%q verifier_len=%d redirect=%q",
			gotGrant, gotClient, gotCode, len(gotVerifier), gotRedirect)
	}

	// Verify encrypted tokens persisted to repo.
	saved, err := repo.GetByID(context.Background(), "llm_existing")
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	if !strings.HasPrefix(saved.OAuthTokensEncrypted, "v1:") {
		t.Fatalf("expected v1: AES-GCM ciphertext, got %q", saved.OAuthTokensEncrypted)
	}
	if saved.OAuthAccountID != "acct_1234567890abcd" {
		t.Fatalf("saved account_id = %q", saved.OAuthAccountID)
	}

	// 2. Replay consumed flow_id -> must fail with ErrFlowNotFound.
	_, err = mgr.ExchangeCallback(context.Background(), start1.FlowID, fullCallback)
	if !errors.Is(err, ErrFlowNotFound) {
		t.Fatalf("replay error = %v, want ErrFlowNotFound", err)
	}

	// 3. code#state format for new draft provider (providerID == "").
	start2, err := mgr.StartPKCEFlow("")
	if err != nil {
		t.Fatalf("StartPKCEFlow draft failed: %v", err)
	}
	parsedAuth2, _ := url.Parse(start2.AuthorizeURL)
	state2 := parsedAuth2.Query().Get("state")

	exch2, err := mgr.ExchangeCallback(context.Background(), start2.FlowID, "authcode_hash_02#"+state2)
	if err != nil {
		t.Fatalf("code#state exchange failed: %v", err)
	}
	if !strings.HasPrefix(exch2.PendingOAuthID, "poauth_") || exch2.ProviderID != "" {
		t.Fatalf("unexpected draft exchange result: %+v", exch2)
	}

	// 4. code=...&state=... query format.
	start3, err := mgr.StartPKCEFlow("")
	if err != nil {
		t.Fatalf("StartPKCEFlow query failed: %v", err)
	}
	parsedAuth3, _ := url.Parse(start3.AuthorizeURL)
	state3 := parsedAuth3.Query().Get("state")
	if _, err := mgr.ExchangeCallback(context.Background(), start3.FlowID, "code=authcode_q_03&state="+state3); err != nil {
		t.Fatalf("query format exchange failed: %v", err)
	}

	// 5. Tampered state -> rejected with ErrStateMismatch AND destroys flow_id!
	start4, err := mgr.StartPKCEFlow("llm_existing")
	if err != nil {
		t.Fatalf("StartPKCEFlow tamper failed: %v", err)
	}
	parsedAuth4, _ := url.Parse(start4.AuthorizeURL)
	realState4 := parsedAuth4.Query().Get("state")

	_, err = mgr.ExchangeCallback(context.Background(), start4.FlowID, "authcode_tamper#tampered_state_xyz")
	if !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("tampered state error = %v, want ErrStateMismatch", err)
	}
	// Attempting again with the REAL state must now fail because flow_id was destroyed!
	_, err = mgr.ExchangeCallback(context.Background(), start4.FlowID, "authcode_tamper#"+realState4)
	if !errors.Is(err, ErrFlowNotFound) {
		t.Fatalf("flow after state mismatch should be destroyed, got: %v", err)
	}
}

func TestPendingOAuth_PeekMultipleTimesThenConsume(t *testing.T) {
	enc := newTestEncryptor(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fakeJWT("acct_pending_998877", "pending"),
			"refresh_token": "rt_test_fake_pending_01",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(context.Background(), newMockProviderRepo(), enc, srv.Client(), nil, withTokenURL(srv.URL))

	start, err := mgr.StartPKCEFlow("")
	if err != nil {
		t.Fatalf("StartPKCEFlow: %v", err)
	}
	u, _ := url.Parse(start.AuthorizeURL)
	exch, err := mgr.ExchangeCallback(context.Background(), start.FlowID, "code_ok#"+u.Query().Get("state"))
	if err != nil {
		t.Fatalf("ExchangeCallback: %v", err)
	}
	pendingID := exch.PendingOAuthID

	// Peek 3 consecutive times -> all must succeed and return decrypted tokens + encrypted ciphertext.
	for i := 1; i <= 3; i++ {
		creds, err := mgr.PeekPendingOAuth(pendingID)
		if err != nil {
			t.Fatalf("PeekPendingOAuth #%d failed: %v", i, err)
		}
		if creds.AccountID != "acct_pending_998877" || creds.RefreshToken != "rt_test_fake_pending_01" {
			t.Fatalf("Peek #%d unexpected creds: account=%q", i, creds.AccountID)
		}
		if !strings.HasPrefix(creds.TokensEncrypted, "v1:") {
			t.Fatalf("Peek #%d expected encrypted payload", i)
		}
	}

	// Consume once -> succeeds.
	consumed, err := mgr.ConsumePendingOAuth(pendingID)
	if err != nil {
		t.Fatalf("ConsumePendingOAuth failed: %v", err)
	}
	if consumed.AccountID != "acct_pending_998877" {
		t.Fatalf("unexpected consumed account: %q", consumed.AccountID)
	}

	// Subsequent Peek and Consume -> must fail with ErrPendingNotFound.
	if _, err := mgr.PeekPendingOAuth(pendingID); !errors.Is(err, ErrPendingNotFound) {
		t.Fatalf("Peek after Consume = %v, want ErrPendingNotFound", err)
	}
	if _, err := mgr.ConsumePendingOAuth(pendingID); !errors.Is(err, ErrPendingNotFound) {
		t.Fatalf("second Consume = %v, want ErrPendingNotFound", err)
	}
}

func TestGetValidToken_Concurrent20GoroutinesSingleRefresh(t *testing.T) {
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()

	expiredAt := time.Now().UTC().Add(-1 * time.Minute)
	initialPayload, _ := json.Marshal(storedOAuthTokens{
		AccessToken:  fakeJWT("acct_race_12345678", "old"),
		RefreshToken: "rt_test_fake_old_0001",
		AccountID:    "acct_race_12345678",
		ExpiresAt:    expiredAt.Unix(),
	})
	initialEncrypted, err := enc.Encrypt(string(initialPayload))
	if err != nil {
		t.Fatalf("encrypt initial: %v", err)
	}
	repo.seed(&store.LLMProvider{
		ID:                   "llm_race",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		OAuthTokensEncrypted: initialEncrypted,
		OAuthAccountID:       "acct_race_12345678",
		OAuthExpiresAt:       &expiredAt,
	})

	newAccessToken := fakeJWT("acct_race_12345678", "refreshed-v2")
	const newRefreshToken = "rt_test_fake_rotated_0002"

	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		// Artificial delay so all 20 goroutines pile onto the same in-flight refresh.
		time.Sleep(40 * time.Millisecond)
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != "rt_test_fake_old_0001" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  newAccessToken,
			"refresh_token": newRefreshToken,
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(context.Background(), repo, enc, srv.Client(), nil, withTokenURL(srv.URL))

	const workers = 20
	startBarrier := make(chan struct{})
	results := make([]TokenPair, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			tok, callErr := mgr.GetValidToken(context.Background(), "llm_race")
			results[idx] = tok
			errs[idx] = callErr
		}(i)
	}
	close(startBarrier)
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("mock OAuth server received %d refresh requests, want exactly 1", got)
	}

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if results[i].AccessToken != newAccessToken {
			t.Fatalf("goroutine %d got wrong access_token", i)
		}
		if results[i].AccountID != "acct_race_12345678" {
			t.Fatalf("goroutine %d got wrong account_id: %q", i, results[i].AccountID)
		}
	}

	// Verify rotated refresh token is encrypted and saved in mock repo.
	saved, err := repo.GetByID(context.Background(), "llm_race")
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	plaintext, err := enc.Decrypt(saved.OAuthTokensEncrypted)
	if err != nil {
		t.Fatalf("decrypt saved tokens: %v", err)
	}
	var stored storedOAuthTokens
	if err := json.Unmarshal([]byte(plaintext), &stored); err != nil {
		t.Fatalf("unmarshal saved tokens: %v", err)
	}
	if stored.AccessToken != newAccessToken || stored.RefreshToken != newRefreshToken {
		t.Fatalf("persisted tokens mismatch: got refresh=%q", stored.RefreshToken)
	}
}

func TestGetValidToken_CallerCancelDoesNotLoseRotatedRefreshToken(t *testing.T) {
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()
	persistedCh := make(chan struct{}, 1)
	repo.onUpdate = func(_ string) {
		select {
		case persistedCh <- struct{}{}:
		default:
		}
	}

	expiredAt := time.Now().UTC().Add(-1 * time.Minute)
	initialPayload, _ := json.Marshal(storedOAuthTokens{
		AccessToken:  fakeJWT("acct_cancel_123456", "before-cancel"),
		RefreshToken: "rt_test_fake_before_cancel",
		AccountID:    "acct_cancel_123456",
		ExpiresAt:    expiredAt.Unix(),
	})
	initialEncrypted, _ := enc.Encrypt(string(initialPayload))
	repo.seed(&store.LLMProvider{
		ID:                   "llm_cancel",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		OAuthTokensEncrypted: initialEncrypted,
		OAuthAccountID:       "acct_cancel_123456",
		OAuthExpiresAt:       &expiredAt,
	})

	rotatedAccess := fakeJWT("acct_cancel_123456", "rotated-after-cancel")
	const rotatedRefresh = "rt_test_fake_rotated_persisted_999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  rotatedAccess,
			"refresh_token": rotatedRefresh,
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(context.Background(), repo, enc, srv.Client(), nil, withTokenURL(srv.URL))

	callerCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := mgr.GetValidToken(callerCtx, "llm_cancel")
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller cancel/deadline error, got: %v", err)
	}
	if elapsed >= 90*time.Millisecond {
		t.Fatalf("caller should return promptly on cancel, took %v", elapsed)
	}

	// Background 15s refresh task must STILL complete and persist the rotated refresh_token!
	select {
	case <-persistedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for background refresh to persist rotated refresh_token")
	}

	saved, err := repo.GetByID(context.Background(), "llm_cancel")
	if err != nil {
		t.Fatalf("GetByID failed: %v", err)
	}
	plaintext, err := enc.Decrypt(saved.OAuthTokensEncrypted)
	if err != nil {
		t.Fatalf("decrypt saved tokens: %v", err)
	}
	var stored storedOAuthTokens
	if err := json.Unmarshal([]byte(plaintext), &stored); err != nil {
		t.Fatalf("unmarshal saved tokens: %v", err)
	}
	if stored.RefreshToken != rotatedRefresh || stored.AccessToken != rotatedAccess {
		t.Fatalf("rotated refresh token was lost! got refresh=%q", stored.RefreshToken)
	}
}

func TestForceRefresh_Concurrent401AntiStampede(t *testing.T) {
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()

	// Token appears valid by expiry timestamp, but upstream rejected it with 401.
	futureExpiry := time.Now().UTC().Add(30 * time.Minute)
	failedAccess := fakeJWT("acct_401_12345678", "revoked-at-edge")
	initialPayload, _ := json.Marshal(storedOAuthTokens{
		AccessToken:  failedAccess,
		RefreshToken: "rt_test_fake_401_old",
		AccountID:    "acct_401_12345678",
		ExpiresAt:    futureExpiry.Unix(),
	})
	initialEncrypted, _ := enc.Encrypt(string(initialPayload))
	repo.seed(&store.LLMProvider{
		ID:                   "llm_401",
		ProviderType:         store.ProviderTypeCodex,
		WireAPI:              store.WireAPIOpenAIResponses,
		AuthType:             store.AuthTypeOAuthCodex,
		OAuthTokensEncrypted: initialEncrypted,
		OAuthAccountID:       "acct_401_12345678",
		OAuthExpiresAt:       &futureExpiry,
	})

	freshAccess := fakeJWT("acct_401_12345678", "fresh-after-401")
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  freshAccess,
			"refresh_token": "rt_test_fake_401_new",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(context.Background(), repo, enc, srv.Client(), nil, withTokenURL(srv.URL))

	const workers = 10
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-barrier
			tok, err := mgr.ForceRefresh(context.Background(), "llm_401", failedAccess)
			if err != nil {
				t.Errorf("ForceRefresh failed: %v", err)
				return
			}
			if tok.AccessToken != freshAccess {
				t.Errorf("ForceRefresh returned stale token")
			}
		}()
	}
	close(barrier)
	wg.Wait()

	// A late straggler reporting the SAME failedAccessToken must also NOT trigger another refresh.
	lateTok, err := mgr.ForceRefresh(context.Background(), "llm_401", failedAccess)
	if err != nil {
		t.Fatalf("late ForceRefresh failed: %v", err)
	}
	if lateTok.AccessToken != freshAccess {
		t.Fatalf("late ForceRefresh did not return refreshed token")
	}

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("ForceRefresh triggered %d upstream refresh calls, want exactly 1", got)
	}
}

func TestManualRefreshRevokeAndHelpers(t *testing.T) {
	now := time.Now().UTC()
	expSoon := now.Add(10 * time.Minute)
	expValid := now.Add(30 * time.Minute)
	expPast := now.Add(-1 * time.Minute)

	if s := ComputeOAuthStatus(nil, false); s != OAuthStatusDisconnected {
		t.Errorf("disconnected status = %q", s)
	}
	if s := ComputeOAuthStatus(&expValid, false); s != OAuthStatusDisconnected {
		t.Errorf("unconnected status = %q", s)
	}
	if s := ComputeOAuthStatus(&expPast, true); s != OAuthStatusExpired {
		t.Errorf("expired status = %q", s)
	}
	if s := ComputeOAuthStatus(&expSoon, true); s != OAuthStatusExpiringSoon {
		t.Errorf("expiring_soon status = %q", s)
	}
	if s := ComputeOAuthStatus(&expValid, true); s != OAuthStatusValid {
		t.Errorf("valid status = %q", s)
	}

	if got := MaskAccountID(""); got != "" {
		t.Errorf("MaskAccountID('') = %q, want ''", got)
	}
	if got := MaskAccountID("short123"); got != "acct_***" {
		t.Errorf("MaskAccountID('short123') = %q, want acct_***", got)
	}
	if got := MaskAccountID("acct_1234568f2a"); got != "acct***8f2a" {
		t.Errorf("MaskAccountID long = %q, want acct***8f2a", got)
	}

	// Test ManualRefresh & RevokeProvider.
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()
	future := now.Add(45 * time.Minute)
	payload, _ := json.Marshal(storedOAuthTokens{
		AccessToken:  fakeJWT("acct_manual_12345", "m1"),
		RefreshToken: "rt_test_fake_manual_1",
		AccountID:    "acct_manual_12345",
		ExpiresAt:    future.Unix(),
	})
	encrypted, _ := enc.Encrypt(string(payload))
	repo.seed(&store.LLMProvider{
		ID:                   "llm_manual",
		OAuthTokensEncrypted: encrypted,
		OAuthAccountID:       "acct_manual_12345",
		OAuthExpiresAt:       &future,
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fakeJWT("acct_manual_12345", "m2"),
			"refresh_token": "rt_test_fake_manual_2",
			"expires_in":    7200,
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(context.Background(), repo, enc, srv.Client(), nil, withTokenURL(srv.URL))
	res, err := mgr.ManualRefresh(context.Background(), "llm_manual")
	if err != nil {
		t.Fatalf("ManualRefresh failed: %v", err)
	}
	if !res.Connected || res.Status != OAuthStatusValid || res.AccountIDMasked != "acct***2345" {
		t.Fatalf("unexpected ManualRefresh result: %+v", res)
	}

	if err := mgr.RevokeProvider(context.Background(), "llm_manual"); err != nil {
		t.Fatalf("RevokeProvider failed: %v", err)
	}
	afterRevoke, _ := repo.GetByID(context.Background(), "llm_manual")
	if afterRevoke.OAuthTokensEncrypted != "" || afterRevoke.OAuthAccountID != "" || afterRevoke.OAuthExpiresAt != nil {
		t.Fatalf("expected oauth fields cleared after revoke: %+v", afterRevoke)
	}
	if _, err := mgr.GetValidToken(context.Background(), "llm_manual"); !errors.Is(err, ErrOAuthNotConnected) {
		t.Fatalf("GetValidToken after revoke = %v, want ErrOAuthNotConnected", err)
	}
}

func TestRedaction_NoSecretsInErrorsOrLogs(t *testing.T) {
	enc := newTestEncryptor(t)
	repo := newMockProviderRepo()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	secretAccess := fakeJWT("acct_secret_999999", "ultra-secret-jwt")
	const (
		secretRefresh = "rt_test_fake_ultra_secret_refresh_token_987654321"
		secretCode    = "auth_code_ultra_secret_value_123456"
		secretIDToken = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJpZF90b2tlbl9zZWNyZXQifQ.sig_id_secret"
	)

	var capturedVerifier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if v := r.PostForm.Get("code_verifier"); v != "" {
			capturedVerifier = v
		}
		// Malicious/misconfigured upstream echoing back secrets in error body.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": "invalid_grant",
			"error_description": fmt.Sprintf(
				"echo verifier=%s code=%s access=%s refresh=%s id_token=%s",
				capturedVerifier, secretCode, secretAccess, secretRefresh, secretIDToken,
			),
		})
	}))
	defer srv.Close()

	mgr := newCodexOAuthManager(context.Background(), repo, enc, srv.Client(), logger, withTokenURL(srv.URL))

	// 1. Exchange error path.
	start, err := mgr.StartPKCEFlow("")
	if err != nil {
		t.Fatalf("StartPKCEFlow: %v", err)
	}
	u, _ := url.Parse(start.AuthorizeURL)
	state := u.Query().Get("state")

	_, exchErr := mgr.ExchangeCallback(context.Background(), start.FlowID, secretCode+"#"+state)
	if !errors.Is(exchErr, ErrTokenExchange) {
		t.Fatalf("expected ErrTokenExchange, got: %v", exchErr)
	}

	// 2. Refresh error path.
	expiredAt := time.Now().UTC().Add(-5 * time.Minute)
	storedRaw, _ := json.Marshal(storedOAuthTokens{
		AccessToken:  secretAccess,
		RefreshToken: secretRefresh,
		AccountID:    "acct_secret_999999",
		ExpiresAt:    expiredAt.Unix(),
	})
	encrypted, _ := enc.Encrypt(string(storedRaw))
	repo.seed(&store.LLMProvider{
		ID:                   "llm_redact",
		OAuthTokensEncrypted: encrypted,
		OAuthAccountID:       "acct_secret_999999",
		OAuthExpiresAt:       &expiredAt,
	})
	_, refErr := mgr.GetValidToken(context.Background(), "llm_redact")
	if !errors.Is(refErr, ErrTokenRefresh) {
		t.Fatalf("expected ErrTokenRefresh, got: %v", refErr)
	}

	// 3. Invalid callback input error path.
	_, parseErr := mgr.ExchangeCallback(context.Background(), "oauth_any", secretCode)
	if !errors.Is(parseErr, ErrInvalidCallbackInput) {
		t.Fatalf("expected ErrInvalidCallbackInput, got: %v", parseErr)
	}

	combined := exchErr.Error() + "\n" + refErr.Error() + "\n" + parseErr.Error() + "\n" + logBuf.String()
	forbidden := []string{
		capturedVerifier,
		secretCode,
		secretAccess,
		secretRefresh,
		secretIDToken,
		"error_description",
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(combined, secret) {
			t.Errorf("secret leaked in error/log output! leaked=%q output=%q", secret, combined)
		}
	}
}
