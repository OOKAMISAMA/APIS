// Package oauth implements pure-Go OAuth 2.0 PKCE authorization, encrypted
// credential storage, draft pending credential lifecycle (Peek/Consume), and
// concurrency-safe automatic token refresh for OpenAI Codex (ChatGPT OAuth).
//
// Package boundary rule: internal/server/ai/oauth may only depend on the Go
// standard library, internal/server/store, and internal/server/ai/netguard.
// It must never import internal/server/ai.
package oauth

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Hardcoded official OpenAI Codex public OAuth 2.0 PKCE constants.
// These endpoints and client identifiers must never be overridden by user input or DB rows.
const (
	CodexClientID     = "app_EMoamEEZ73f0CkXaXp7hrann"
	CodexAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	CodexTokenURL     = "https://auth.openai.com/oauth/token"
	CodexRedirectURI  = "http://localhost:1455/auth/callback"
	CodexScope        = "openid profile email offline_access"
	CodexOriginator   = "apis"

	codexJWTAuthClaimKey = "https://api.openai.com/auth"

	DefaultFlowTTL        = 10 * time.Minute
	DefaultFlowLimit      = 64
	DefaultPendingTTL     = 15 * time.Minute
	DefaultPendingLimit   = 32
	DefaultRefreshMargin  = 5 * time.Minute
	DefaultExpiringMargin = 15 * time.Minute
	DefaultRefreshTimeout = 15 * time.Second

	defaultFallbackExpiresInSec = 3600
	maxOAuthErrorCodeBytes      = 96
)

// OAuthStatus represents the sanitized UI status of a provider's OAuth connection.
type OAuthStatus string

const (
	OAuthStatusDisconnected OAuthStatus = "disconnected"
	OAuthStatusValid        OAuthStatus = "valid"
	OAuthStatusExpiringSoon OAuthStatus = "expiring_soon"
	OAuthStatusExpired      OAuthStatus = "expired"
)

// Sentinel errors returned by CodexOAuthManager for errors.Is checks across layers.
var (
	ErrInvalidConfig        = errors.New("oauth: invalid manager configuration")
	ErrInvalidCallbackInput = errors.New("oauth: invalid callback input")
	ErrFlowNotFound         = errors.New("oauth: authorization flow not found or already consumed")
	ErrFlowExpired          = errors.New("oauth: authorization flow expired")
	ErrStateMismatch        = errors.New("oauth: state verification failed")
	ErrPendingNotFound      = errors.New("oauth: pending credentials not found")
	ErrPendingExpired       = errors.New("oauth: pending credentials expired")
	ErrOAuthNotConnected    = errors.New("oauth: provider is not connected via oauth")
	ErrTokenExchange        = errors.New("oauth: token exchange failed")
	ErrTokenRefresh         = errors.New("oauth: token refresh failed")
	ErrInvalidJWT           = errors.New("oauth: invalid access token jwt payload")
	ErrCredentialCrypto     = errors.New("oauth: failed to encrypt or decrypt oauth credentials")
	ErrOAuthOriginMismatch  = errors.New("oauth: provider base_url origin does not match bound oauth credentials")
)

// TokenPair is a validated in-memory access token and ChatGPT account ID ready for API calls.
type TokenPair struct {
	AccessToken string
	AccountID   string
	ExpiresAt   time.Time
	BoundOrigin string
}

// PKCEFlowStartResult is the safe payload returned to the UI when starting a PKCE login.
// It intentionally never includes code_verifier.
type PKCEFlowStartResult struct {
	FlowID       string    `json:"flow_id"`
	AuthorizeURL string    `json:"authorize_url"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// ExchangeResult is the sanitized result returned after completing an OAuth callback exchange.
// It never exposes access_token, refresh_token, id_token, or raw account IDs.
type ExchangeResult struct {
	ProviderID      string      `json:"provider_id,omitempty"`
	PendingOAuthID  string      `json:"pending_oauth_id,omitempty"`
	Connected       bool        `json:"oauth_connected"`
	AccountIDMasked string      `json:"oauth_account_masked"`
	ExpiresAt       time.Time   `json:"oauth_expires_at"`
	Status          OAuthStatus `json:"oauth_status"`
}

// PendingOAuthCredentials holds a decrypted draft OAuth credential set along with
// its AES-256-GCM ciphertext ready for persistence upon provider creation/update.
type PendingOAuthCredentials struct {
	PendingID       string
	TokensEncrypted string
	AccessToken     string
	RefreshToken    string
	AccountID       string
	ExpiresAt       time.Time
}

// storedOAuthTokens is the JSON structure encrypted into llm_providers.oauth_tokens_encrypted
// and pending_oauth memory entries.
type storedOAuthTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id"`
	ExpiresAt    int64  `json:"expires_at"`
	BoundOrigin  string `json:"bound_origin,omitempty"`
}

type pkceFlowEntry struct {
	flowID       string
	providerID   string
	codeVerifier string
	state        string
	createdAt    time.Time
	expiresAt    time.Time
	seq          uint64
	revokeGen    uint64
}

type pendingOAuthEntry struct {
	id               string
	tokensEncrypted  string
	accountID        string
	tokenExpiresAt   time.Time
	pendingExpiresAt time.Time
}

type refreshMode int

const (
	refreshModeIfExpiring refreshMode = iota
	refreshModeForceOnAuthFail
	refreshModeManual
)

type refreshResult struct {
	token TokenPair
	err   error
}

type refreshCall struct {
	done   chan struct{}
	cancel context.CancelFunc
	result refreshResult
}

type providerCoordinator struct {
	mu            sync.Mutex
	inflight      *refreshCall
	exclusive     bool
	exclusiveDone chan struct{}
	revokeGen     uint64
}

// codexOption is unexported so production callers cannot override official OAuth endpoints
// or bypass netguard SafeHTTPClient; tests in package oauth may inject mock servers/clocks.
type codexOption func(*CodexOAuthManager)

func withTokenURL(rawURL string) codexOption {
	return func(m *CodexOAuthManager) {
		m.tokenURL = rawURL
	}
}

func withHTTPClient(client *http.Client) codexOption {
	return func(m *CodexOAuthManager) {
		m.httpClient = client
	}
}

func withNowFunc(fn func() time.Time) codexOption {
	return func(m *CodexOAuthManager) {
		m.now = fn
	}
}

func withFlowTTL(d time.Duration) codexOption {
	return func(m *CodexOAuthManager) {
		m.flowTTL = d
	}
}

func withPendingTTL(d time.Duration) codexOption {
	return func(m *CodexOAuthManager) {
		m.pendingTTL = d
	}
}

func withRefreshTimeout(d time.Duration) codexOption {
	return func(m *CodexOAuthManager) {
		m.refreshTimeout = d
	}
}

// CodexOAuthManager manages OpenAI Codex OAuth 2.0 PKCE flows, draft pending credentials,
// and concurrency-safe token refreshes for persisted LLM providers.
type CodexOAuthManager struct {
	baseCtx        context.Context
	repo           store.LLMProviderRepository
	encryptor      *store.Encryptor
	httpClient     *http.Client
	logger         *slog.Logger
	now            func() time.Time
	authorizeURL   string
	tokenURL       string
	clientID       string
	redirectURI    string
	scope          string
	flowTTL        time.Duration
	flowLimit      int
	pendingTTL     time.Duration
	pendingLimit   int
	refreshMargin  time.Duration
	refreshTimeout time.Duration

	flowsMu sync.Mutex
	flows   map[string]*pkceFlowEntry
	flowSeq uint64

	pendingMu    sync.Mutex
	pendingMap   map[string]*list.Element
	pendingOrder *list.List // front = MRU, back = LRU

	locksMu       sync.Mutex
	providerLocks map[string]*providerCoordinator
}

// CodexManagerOption configures production CodexOAuthManager construction.
type CodexManagerOption func(*codexManagerBuildCfg)

type codexManagerBuildCfg struct {
	transportPool *netguard.TransportPool
}

// WithTransportPool injects a shared SSRF-isolated netguard.TransportPool so OAuth token
// requests reuse pooled connections while still unconditionally enforcing HTTPS.
func WithTransportPool(pool *netguard.TransportPool) CodexManagerOption {
	return func(c *codexManagerBuildCfg) {
		c.transportPool = pool
	}
}

// NewCodexOAuthManager constructs a production CodexOAuthManager locked to the official
// OpenAI Codex OAuth endpoints and protected by netguard.SafeHTTPClient (HTTPS enforced,
// redirects disabled, SSRF checked).
func NewCodexOAuthManager(
	baseCtx context.Context,
	repo store.LLMProviderRepository,
	encryptor *store.Encryptor,
	netCfg netguard.Config,
	logger *slog.Logger,
	opts ...CodexManagerOption,
) (*CodexOAuthManager, error) {
	if encryptor == nil {
		return nil, fmt.Errorf("new codex oauth manager: nil encryptor: %w", ErrInvalidConfig)
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}

	var buildCfg codexManagerBuildCfg
	for _, opt := range opts {
		if opt != nil {
			opt(&buildCfg)
		}
	}

	var (
		httpClient *http.Client
		err        error
	)
	if buildCfg.transportPool != nil {
		httpClient, err = buildCfg.transportPool.HTTPClientForHTTPS(store.ProviderTypeCodex, DefaultRefreshTimeout)
	} else {
		httpClient, err = netguard.NewSafeHTTPClient(netguard.ClientOptions{
			Policy:              netCfg.Policy,
			ProviderType:        store.ProviderTypeCodex,
			AllowedPrivateHosts: netCfg.AllowedPrivateHosts,
			RequireHTTPS:        true,
			Timeout:             DefaultRefreshTimeout,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("new codex oauth manager: build safe http client: %w", err)
	}

	return newCodexOAuthManager(baseCtx, repo, encryptor, httpClient, logger), nil
}

func newCodexOAuthManager(
	baseCtx context.Context,
	repo store.LLMProviderRepository,
	encryptor *store.Encryptor,
	httpClient *http.Client,
	logger *slog.Logger,
	opts ...codexOption,
) *CodexOAuthManager {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}

	m := &CodexOAuthManager{
		baseCtx:        baseCtx,
		repo:           repo,
		encryptor:      encryptor,
		httpClient:     httpClient,
		logger:         logger,
		now:            time.Now,
		authorizeURL:   CodexAuthorizeURL,
		tokenURL:       CodexTokenURL,
		clientID:       CodexClientID,
		redirectURI:    CodexRedirectURI,
		scope:          CodexScope,
		flowTTL:        DefaultFlowTTL,
		flowLimit:      DefaultFlowLimit,
		pendingTTL:     DefaultPendingTTL,
		pendingLimit:   DefaultPendingLimit,
		refreshMargin:  DefaultRefreshMargin,
		refreshTimeout: DefaultRefreshTimeout,
		flows:          make(map[string]*pkceFlowEntry),
		pendingMap:     make(map[string]*list.Element),
		pendingOrder:   list.New(),
		providerLocks:  make(map[string]*providerCoordinator),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// StartPKCEFlow initializes a new OAuth 2.0 PKCE (S256) authorization flow stored strictly
// in server memory (max 64 entries, 10-minute TTL). code_verifier is never returned.
func (m *CodexOAuthManager) StartPKCEFlow(providerID string) (*PKCEFlowStartResult, error) {
	verifierBytes, err := randomBytes(32)
	if err != nil {
		return nil, fmt.Errorf("start pkce flow: generate verifier: %w", err)
	}
	stateBytes, err := randomBytes(16)
	if err != nil {
		return nil, fmt.Errorf("start pkce flow: generate state: %w", err)
	}
	flowIDBytes, err := randomBytes(16)
	if err != nil {
		return nil, fmt.Errorf("start pkce flow: generate flow id: %w", err)
	}

	codeVerifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	challengeSum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])
	state := hex.EncodeToString(stateBytes)
	flowID := "oauth_" + hex.EncodeToString(flowIDBytes)

	u, err := url.Parse(m.authorizeURL)
	if err != nil {
		return nil, fmt.Errorf("start pkce flow: parse authorize url: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", m.clientID)
	q.Set("redirect_uri", m.redirectURI)
	q.Set("scope", m.scope)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("originator", CodexOriginator)
	u.RawQuery = q.Encode()

	now := m.now().UTC()
	expiresAt := now.Add(m.flowTTL)
	cleanProviderID := strings.TrimSpace(providerID)
	var revokeGen uint64
	if cleanProviderID != "" {
		coord := m.getCoordinator(cleanProviderID)
		coord.mu.Lock()
		revokeGen = coord.revokeGen
		coord.mu.Unlock()
	}
	entry := &pkceFlowEntry{
		flowID:       flowID,
		providerID:   cleanProviderID,
		codeVerifier: codeVerifier,
		state:        state,
		createdAt:    now,
		expiresAt:    expiresAt,
		revokeGen:    revokeGen,
	}

	m.flowsMu.Lock()
	m.evictExpiredFlowsLocked(now)
	for len(m.flows) >= m.flowLimit {
		m.evictOldestFlowLocked()
	}
	m.flowSeq++
	entry.seq = m.flowSeq
	m.flows[flowID] = entry
	m.flowsMu.Unlock()

	return &PKCEFlowStartResult{
		FlowID:       flowID,
		AuthorizeURL: u.String(),
		ExpiresAt:    expiresAt,
	}, nil
}

// ExchangeCallback parses user-pasted callbackInput (full redirect URL, code#state, or
// code=...&state=...), validates state in constant time, exchanges the authorization code
// for OAuth tokens, and either persists them (existing provider) or stores them in the
// draft pending table (new provider).
//
// If callbackInput fails syntax parsing (e.g. missing code or missing state), flowID is
// NOT consumed so the administrator can re-paste the complete callback URL without restarting.
func (m *CodexOAuthManager) ExchangeCallback(ctx context.Context, flowID, callbackInput string) (*ExchangeResult, error) {
	code, state, err := parseCallbackInput(callbackInput)
	if err != nil {
		return nil, err
	}
	return m.ExchangeCode(ctx, flowID, code, state)
}

// ExchangeCode validates explicit code and state inputs, consumes flowID atomically,
// verifies state in constant time, and exchanges the authorization code with OpenAI.
//
// If code or state is empty, flowID is NOT consumed.
func (m *CodexOAuthManager) ExchangeCode(ctx context.Context, flowID, code, state string) (*ExchangeResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("exchange oauth code: nil context: %w", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("exchange oauth code: %w", err)
	}

	cleanFlowID := strings.TrimSpace(flowID)
	cleanCode := strings.TrimSpace(code)
	cleanState := strings.TrimSpace(state)

	if cleanCode == "" {
		return nil, fmt.Errorf("回调内容缺少授权码 code，请从浏览器地址栏复制完整的回调 URL（包含 code 与 state）后重试: %w", ErrInvalidCallbackInput)
	}
	if cleanState == "" {
		return nil, fmt.Errorf("回调内容缺少 state 校验参数，请复制浏览器地址栏中的完整回调 URL（而非仅复制裸 code）后重试: %w", ErrInvalidCallbackInput)
	}
	if cleanFlowID == "" {
		return nil, fmt.Errorf("缺少 flow_id，请重新发起 OAuth 登录: %w", ErrFlowNotFound)
	}

	// Atomically pop & delete flowID to prevent replay attacks.
	flow, err := m.popFlow(cleanFlowID)
	if err != nil {
		return nil, err
	}

	// Constant-time state verification (anti-CSRF). Flow has already been destroyed.
	if len(cleanState) != len(flow.state) || subtle.ConstantTimeCompare([]byte(cleanState), []byte(flow.state)) != 1 {
		m.logger.Warn("codex oauth state mismatch", slog.String("provider_id", flow.providerID))
		return nil, fmt.Errorf("OAuth state 校验失败，请重新发起登录授权: %w", ErrStateMismatch)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", m.clientID)
	form.Set("code", cleanCode)
	form.Set("code_verifier", flow.codeVerifier)
	form.Set("redirect_uri", m.redirectURI)

	tokResp, err := m.requestTokenEndpoint(ctx, form, ErrTokenExchange)
	if err != nil {
		return nil, err
	}

	accountID, err := extractChatGPTAccountID(tokResp.AccessToken)
	if err != nil {
		return nil, err
	}

	now := m.now().UTC()
	expiresIn := tokResp.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultFallbackExpiresInSec
	}
	expiresAt := now.Add(time.Duration(expiresIn) * time.Second).UTC()

	encrypted, err := m.encryptStoredTokens(storedOAuthTokens{
		AccessToken:  tokResp.AccessToken,
		RefreshToken: tokResp.RefreshToken,
		AccountID:    accountID,
		ExpiresAt:    expiresAt.Unix(),
	})
	if err != nil {
		return nil, err
	}

	maskedAccount := MaskAccountID(accountID)
	status := computeOAuthStatusAt(now, &expiresAt, true)

	if flow.providerID != "" {
		if m.repo == nil {
			return nil, fmt.Errorf("persist oauth tokens: nil provider repository: %w", ErrInvalidConfig)
		}
		coord := m.getCoordinator(flow.providerID)
		release, acqErr := m.acquireProviderExclusive(ctx, coord)
		if acqErr != nil {
			return nil, fmt.Errorf("persist oauth tokens: %w", acqErr)
		}
		defer release()

		coord.mu.Lock()
		revoked := coord.revokeGen != flow.revokeGen
		coord.mu.Unlock()
		if revoked {
			return nil, fmt.Errorf("授权会话已被撤销，请重新发起 OAuth 登录: %w", ErrFlowNotFound)
		}

		// Stamp the provider's current normalized origin into the encrypted token
		// payload for defense-in-depth origin binding (R-04).
		boundOrigin := ""
		if curProv, loadErr := m.repo.GetByID(ctx, flow.providerID); loadErr == nil && curProv != nil {
			boundOrigin = store.NormalizeBaseURLOrigin(curProv.BaseURL)
		}
		if boundOrigin != "" {
			reEnc, encErr := m.encryptStoredTokens(storedOAuthTokens{
				AccessToken:  tokResp.AccessToken,
				RefreshToken: tokResp.RefreshToken,
				AccountID:    accountID,
				ExpiresAt:    expiresAt.Unix(),
				BoundOrigin:  boundOrigin,
			})
			if encErr != nil {
				return nil, encErr
			}
			encrypted = reEnc
		}

		if err := m.repo.UpdateOAuthTokens(ctx, flow.providerID, encrypted, accountID, &expiresAt); err != nil {
			return nil, fmt.Errorf("persist oauth tokens: %w", err)
		}
		m.logger.Info("codex oauth connected for provider",
			slog.String("provider_id", flow.providerID),
			slog.String("account_masked", maskedAccount),
		)
		return &ExchangeResult{
			ProviderID:      flow.providerID,
			Connected:       true,
			AccountIDMasked: maskedAccount,
			ExpiresAt:       expiresAt,
			Status:          status,
		}, nil
	}

	pendingID, err := m.putPendingOAuth(encrypted, accountID, expiresAt, now)
	if err != nil {
		return nil, err
	}
	m.logger.Info("codex oauth stored in pending draft",
		slog.String("account_masked", maskedAccount),
	)
	return &ExchangeResult{
		PendingOAuthID:  pendingID,
		Connected:       true,
		AccountIDMasked: maskedAccount,
		ExpiresAt:       expiresAt,
		Status:          status,
	}, nil
}

// PeekPendingOAuth borrows a draft pending OAuth credential set for read-only use
// (e.g. repeated draft connectivity tests or model fetches) WITHOUT deleting it.
func (m *CodexOAuthManager) PeekPendingOAuth(id string) (*PendingOAuthCredentials, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return nil, fmt.Errorf("peek pending oauth: empty id: %w", ErrPendingNotFound)
	}

	now := m.now().UTC()

	m.pendingMu.Lock()
	elem, ok := m.pendingMap[cleanID]
	if !ok {
		m.pendingMu.Unlock()
		return nil, fmt.Errorf("peek pending oauth: %w", ErrPendingNotFound)
	}
	entry := elem.Value.(*pendingOAuthEntry)
	if now.After(entry.pendingExpiresAt) {
		m.pendingOrder.Remove(elem)
		delete(m.pendingMap, cleanID)
		m.pendingMu.Unlock()
		return nil, fmt.Errorf("peek pending oauth: %w", ErrPendingExpired)
	}
	m.pendingOrder.MoveToFront(elem)
	snapshot := *entry
	m.pendingMu.Unlock()

	return m.decryptPendingSnapshot(snapshot)
}

// ConsumePendingOAuth atomically deletes and returns a draft pending OAuth credential set.
// Call this only after provider creation/update validation and DB persistence succeed.
func (m *CodexOAuthManager) ConsumePendingOAuth(id string) (*PendingOAuthCredentials, error) {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return nil, fmt.Errorf("consume pending oauth: empty id: %w", ErrPendingNotFound)
	}

	now := m.now().UTC()

	m.pendingMu.Lock()
	elem, ok := m.pendingMap[cleanID]
	if !ok {
		m.pendingMu.Unlock()
		return nil, fmt.Errorf("consume pending oauth: %w", ErrPendingNotFound)
	}
	entry := elem.Value.(*pendingOAuthEntry)
	m.pendingOrder.Remove(elem)
	delete(m.pendingMap, cleanID)
	snapshot := *entry
	m.pendingMu.Unlock()

	if now.After(snapshot.pendingExpiresAt) {
		return nil, fmt.Errorf("consume pending oauth: %w", ErrPendingExpired)
	}
	return m.decryptPendingSnapshot(snapshot)
}

// GetValidToken returns a valid access token and account ID for providerID.
// Fast Path: when remaining TTL > 5 minutes, returns immediately with no mutex contention.
// Slow Path: coordinates per-provider refresh with double-check and an independent 15s
// background refresh context so caller cancellation never drops a rotated refresh_token.
func (m *CodexOAuthManager) GetValidToken(callerCtx context.Context, providerID string) (TokenPair, error) {
	if callerCtx == nil {
		return TokenPair{}, fmt.Errorf("get valid oauth token: nil context: %w", ErrInvalidConfig)
	}
	if err := callerCtx.Err(); err != nil {
		return TokenPair{}, fmt.Errorf("get valid oauth token: %w", err)
	}
	if m.repo == nil {
		return TokenPair{}, fmt.Errorf("get valid oauth token: nil provider repository: %w", ErrInvalidConfig)
	}

	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return TokenPair{}, fmt.Errorf("get valid oauth token: empty provider_id: %w", ErrInvalidConfig)
	}

	// Fast Path (lock-free): read current encrypted credentials from DB.
	stored, err := m.loadStoredTokens(callerCtx, cleanID)
	if err != nil {
		return TokenPair{}, err
	}
	expiresAt := time.Unix(stored.ExpiresAt, 0).UTC()
	if m.now().UTC().Add(m.refreshMargin).Before(expiresAt) && strings.TrimSpace(stored.AccessToken) != "" {
		return TokenPair{
			AccessToken: stored.AccessToken,
			AccountID:   stored.AccountID,
			ExpiresAt:   expiresAt,
			BoundOrigin: stored.BoundOrigin,
		}, nil
	}

	return m.coordinateRefresh(callerCtx, cleanID, refreshModeIfExpiring, "")
}

// ForceRefresh triggers a coordinated refresh after an upstream 401 Unauthorized response.
// Under the per-provider coordinator it re-reads the DB and ONLY contacts OpenAI if the
// currently stored access_token still equals failedAccessToken, preventing concurrent 401 storms.
func (m *CodexOAuthManager) ForceRefresh(callerCtx context.Context, providerID, failedAccessToken string) (TokenPair, error) {
	if callerCtx == nil {
		return TokenPair{}, fmt.Errorf("force refresh oauth token: nil context: %w", ErrInvalidConfig)
	}
	if err := callerCtx.Err(); err != nil {
		return TokenPair{}, fmt.Errorf("force refresh oauth token: %w", err)
	}
	if m.repo == nil {
		return TokenPair{}, fmt.Errorf("force refresh oauth token: nil provider repository: %w", ErrInvalidConfig)
	}
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return TokenPair{}, fmt.Errorf("force refresh oauth token: empty provider_id: %w", ErrInvalidConfig)
	}

	tok, err := m.coordinateRefresh(callerCtx, cleanID, refreshModeForceOnAuthFail, failedAccessToken)
	if err != nil {
		return TokenPair{}, err
	}
	// Edge case: if we joined an in-flight non-force refresh whose double-check returned
	// the exact same failedAccessToken, issue one dedicated force refresh.
	if failedAccessToken != "" && tok.AccessToken == failedAccessToken {
		return m.coordinateRefresh(callerCtx, cleanID, refreshModeForceOnAuthFail, failedAccessToken)
	}
	return tok, nil
}

// ManualRefresh explicitly refreshes the stored OAuth token for providerID (admin action)
// and returns the sanitized status metadata.
func (m *CodexOAuthManager) ManualRefresh(ctx context.Context, providerID string) (*ExchangeResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("manual refresh oauth token: nil context: %w", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("manual refresh oauth token: %w", err)
	}
	if m.repo == nil {
		return nil, fmt.Errorf("manual refresh oauth token: nil provider repository: %w", ErrInvalidConfig)
	}
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return nil, fmt.Errorf("manual refresh oauth token: empty provider_id: %w", ErrInvalidConfig)
	}

	tok, err := m.coordinateRefresh(ctx, cleanID, refreshModeManual, "")
	if err != nil {
		return nil, err
	}
	now := m.now().UTC()
	return &ExchangeResult{
		ProviderID:      cleanID,
		Connected:       true,
		AccountIDMasked: MaskAccountID(tok.AccountID),
		ExpiresAt:       tok.ExpiresAt,
		Status:          computeOAuthStatusAt(now, &tok.ExpiresAt, true),
	}, nil
}

// RevokeProvider cancels and awaits any in-flight refresh for providerID, purges
// any pending PKCE flows bound to providerID, and clears stored OAuth credentials
// under the per-provider exclusive coordination domain.
func (m *CodexOAuthManager) RevokeProvider(ctx context.Context, providerID string) error {
	if ctx == nil {
		return fmt.Errorf("revoke oauth provider: nil context: %w", ErrInvalidConfig)
	}
	if m.repo == nil {
		return fmt.Errorf("revoke oauth provider: nil provider repository: %w", ErrInvalidConfig)
	}
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return fmt.Errorf("revoke oauth provider: empty provider_id: %w", ErrInvalidConfig)
	}

	m.deleteFlowsForProvider(cleanID)

	coord := m.getCoordinator(cleanID)
	release, err := m.acquireProviderExclusive(ctx, coord)
	if err != nil {
		return fmt.Errorf("revoke oauth provider: %w", err)
	}
	defer release()

	coord.mu.Lock()
	coord.revokeGen++
	coord.mu.Unlock()

	// Purge again in case a PKCE flow was started concurrently before revokeGen incremented.
	m.deleteFlowsForProvider(cleanID)

	if err := m.repo.UpdateOAuthTokens(ctx, cleanID, "", "", nil); err != nil {
		return fmt.Errorf("revoke oauth provider: %w", err)
	}
	m.logger.Info("codex oauth revoked for provider", slog.String("provider_id", cleanID))
	return nil
}

// ApplyOAuthCredentials persists explicitly supplied OAuth credentials (e.g. from a
// pending draft during provider update) under the per-provider exclusive coordinator,
// canceling and awaiting any in-flight refresh first so stale refreshes cannot overwrite.
func (m *CodexOAuthManager) ApplyOAuthCredentials(
	ctx context.Context,
	providerID string,
	tokensEncrypted string,
	accountID string,
	expiresAt *time.Time,
) error {
	if ctx == nil {
		return fmt.Errorf("apply oauth credentials: nil context: %w", ErrInvalidConfig)
	}
	if m.repo == nil {
		return fmt.Errorf("apply oauth credentials: nil provider repository: %w", ErrInvalidConfig)
	}
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return fmt.Errorf("apply oauth credentials: empty provider_id: %w", ErrInvalidConfig)
	}

	coord := m.getCoordinator(cleanID)
	release, err := m.acquireProviderExclusive(ctx, coord)
	if err != nil {
		return fmt.Errorf("apply oauth credentials: %w", err)
	}
	defer release()

	if err := m.repo.UpdateOAuthTokens(ctx, cleanID, tokensEncrypted, accountID, expiresAt); err != nil {
		return fmt.Errorf("apply oauth credentials: %w", err)
	}
	return nil
}

// RebindPendingCredentialsForOrigin re-encrypts a pending OAuth credential set
// with bound_origin stamped to the normalized origin of baseURL so downstream
// token consumers can enforce defense-in-depth origin matching (R-04).
func (m *CodexOAuthManager) RebindPendingCredentialsForOrigin(creds *PendingOAuthCredentials, baseURL string) (string, error) {
	if creds == nil {
		return "", fmt.Errorf("rebind pending oauth credentials: nil credentials: %w", ErrPendingNotFound)
	}
	boundOrigin := store.NormalizeBaseURLOrigin(baseURL)
	if boundOrigin == "" {
		return creds.TokensEncrypted, nil
	}
	return m.encryptStoredTokens(storedOAuthTokens{
		AccessToken:  creds.AccessToken,
		RefreshToken: creds.RefreshToken,
		AccountID:    creds.AccountID,
		ExpiresAt:    creds.ExpiresAt.UTC().Unix(),
		BoundOrigin:  boundOrigin,
	})
}

// RunExclusive executes fn under providerID's exclusive OAuth coordination lock
// (canceling and awaiting any in-flight refresh goroutine first). When
// revokeFlows is true, active PKCE flows bound to providerID are purged and
// revokeGen is incremented so concurrent callbacks cannot resurrect old state.
func (m *CodexOAuthManager) RunExclusive(ctx context.Context, providerID string, revokeFlows bool, fn func() error) error {
	if ctx == nil {
		return fmt.Errorf("run exclusive oauth op: nil context: %w", ErrInvalidConfig)
	}
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return fmt.Errorf("run exclusive oauth op: empty provider_id: %w", ErrInvalidConfig)
	}
	if revokeFlows {
		m.deleteFlowsForProvider(cleanID)
	}
	coord := m.getCoordinator(cleanID)
	release, err := m.acquireProviderExclusive(ctx, coord)
	if err != nil {
		return fmt.Errorf("run exclusive oauth op: %w", err)
	}
	defer release()

	if revokeFlows {
		coord.mu.Lock()
		coord.revokeGen++
		coord.mu.Unlock()
		m.deleteFlowsForProvider(cleanID)
	}
	return fn()
}

// CleanupProvider cancels any in-flight refresh, purges PKCE flows bound to providerID,
// and removes the per-provider coordinator entry when a provider is deleted.
func (m *CodexOAuthManager) CleanupProvider(providerID string) {
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return
	}
	m.deleteFlowsForProvider(cleanID)

	m.locksMu.Lock()
	coord, ok := m.providerLocks[cleanID]
	if ok {
		delete(m.providerLocks, cleanID)
	}
	m.locksMu.Unlock()

	if ok && coord != nil {
		coord.mu.Lock()
		coord.revokeGen++
		if coord.inflight != nil && coord.inflight.cancel != nil {
			coord.inflight.cancel()
		}
		coord.mu.Unlock()
	}
}

// ComputeOAuthStatus returns the UI status enum ("disconnected", "valid", "expiring_soon", "expired").
func ComputeOAuthStatus(expiresAt *time.Time, connected bool) OAuthStatus {
	return computeOAuthStatusAt(time.Now().UTC(), expiresAt, connected)
}

func computeOAuthStatusAt(now time.Time, expiresAt *time.Time, connected bool) OAuthStatus {
	if !connected || expiresAt == nil || expiresAt.IsZero() {
		return OAuthStatusDisconnected
	}
	remaining := expiresAt.Sub(now)
	if remaining <= 0 {
		return OAuthStatusExpired
	}
	if remaining < DefaultExpiringMargin {
		return OAuthStatusExpiringSoon
	}
	return OAuthStatusValid
}

// MaskAccountID formats a ChatGPT account ID as first 4 runes + "***" + last 4 runes.
// Empty IDs return ""; non-empty IDs shorter than 10 runes return "acct_***".
func MaskAccountID(accountID string) string {
	trimmed := strings.TrimSpace(accountID)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) < 10 {
		return "acct_***"
	}
	return string(runes[:4]) + "***" + string(runes[len(runes)-4:])
}

// --- Internal helpers ---

func (m *CodexOAuthManager) getCoordinator(providerID string) *providerCoordinator {
	m.locksMu.Lock()
	defer m.locksMu.Unlock()
	coord, ok := m.providerLocks[providerID]
	if !ok {
		coord = &providerCoordinator{}
		m.providerLocks[providerID] = coord
	}
	return coord
}

// acquireProviderExclusive serializes exclusive OAuth mutations (RevokeProvider,
// ExchangeCode, ApplyOAuthCredentials) for a single provider, canceling and waiting
// for any in-flight refresh goroutine to fully terminate before returning.
func (m *CodexOAuthManager) acquireProviderExclusive(ctx context.Context, coord *providerCoordinator) (func(), error) {
	for {
		coord.mu.Lock()
		if !coord.exclusive {
			coord.exclusive = true
			coord.exclusiveDone = make(chan struct{})
			break
		}
		waitCh := coord.exclusiveDone
		coord.mu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// Cancel and wait for any in-flight refresh to exit completely while holding exclusive.
	for {
		call := coord.inflight
		if call == nil {
			coord.mu.Unlock()
			break
		}
		if call.cancel != nil {
			call.cancel()
		}
		coord.mu.Unlock()

		// Always wait for the in-flight refresh goroutine to finish so it cannot
		// perform any trailing DB write after this exclusive operation starts.
		<-call.done

		coord.mu.Lock()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			coord.mu.Lock()
			done := coord.exclusiveDone
			coord.exclusive = false
			coord.exclusiveDone = nil
			coord.mu.Unlock()
			if done != nil {
				close(done)
			}
		})
	}, nil
}

func (m *CodexOAuthManager) deleteFlowsForProvider(providerID string) {
	cleanID := strings.TrimSpace(providerID)
	if cleanID == "" {
		return
	}
	m.flowsMu.Lock()
	for id, entry := range m.flows {
		if entry.providerID == cleanID {
			delete(m.flows, id)
		}
	}
	m.flowsMu.Unlock()
}

// coordinateRefresh deduplicates concurrent refreshes per providerID without holding any mutex
// across network or database I/O. The actual refresh + DB write runs in a detached goroutine
// with an independent timeout derived from m.baseCtx so caller cancellation cannot lose a
// newly rotated refresh_token, while still being cancelable by RevokeProvider/ExchangeCode.
func (m *CodexOAuthManager) coordinateRefresh(
	callerCtx context.Context,
	providerID string,
	mode refreshMode,
	failedAccessToken string,
) (TokenPair, error) {
	coord := m.getCoordinator(providerID)

	for {
		coord.mu.Lock()
		if coord.exclusive {
			waitCh := coord.exclusiveDone
			coord.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-callerCtx.Done():
				return TokenPair{}, fmt.Errorf("await oauth exclusive op: %w", callerCtx.Err())
			}
		}
		if coord.inflight != nil {
			call := coord.inflight
			coord.mu.Unlock()
			return awaitRefreshCall(callerCtx, call)
		}

		refreshCtx, cancel := context.WithTimeout(m.baseCtx, m.refreshTimeout)
		call := &refreshCall{
			done:   make(chan struct{}),
			cancel: cancel,
		}
		coord.inflight = call
		coord.mu.Unlock()

		go func() {
			defer cancel()
			defer func() {
				coord.mu.Lock()
				if coord.inflight == call {
					coord.inflight = nil
				}
				coord.mu.Unlock()
				close(call.done)
			}()

			tok, err := m.executeRefreshWithDoubleCheck(refreshCtx, providerID, mode, failedAccessToken)
			call.result = refreshResult{token: tok, err: err}
		}()

		return awaitRefreshCall(callerCtx, call)
	}
}

func awaitRefreshCall(callerCtx context.Context, call *refreshCall) (TokenPair, error) {
	select {
	case <-call.done:
		return call.result.token, call.result.err
	case <-callerCtx.Done():
		return TokenPair{}, fmt.Errorf("await oauth token refresh: %w", callerCtx.Err())
	}
}

func (m *CodexOAuthManager) executeRefreshWithDoubleCheck(
	ctx context.Context,
	providerID string,
	mode refreshMode,
	failedAccessToken string,
) (TokenPair, error) {
	// Double-check latest persisted credentials and CAS snapshot from SQLite.
	stored, expectedVersion, expectedEncrypted, err := m.loadStoredTokensWithMeta(ctx, providerID)
	if err != nil {
		return TokenPair{}, err
	}
	currentExpiresAt := time.Unix(stored.ExpiresAt, 0).UTC()
	now := m.now().UTC()

	switch mode {
	case refreshModeIfExpiring:
		if now.Add(m.refreshMargin).Before(currentExpiresAt) && strings.TrimSpace(stored.AccessToken) != "" {
			return TokenPair{
				AccessToken: stored.AccessToken,
				AccountID:   stored.AccountID,
				ExpiresAt:   currentExpiresAt,
				BoundOrigin: stored.BoundOrigin,
			}, nil
		}
	case refreshModeForceOnAuthFail:
		if failedAccessToken != "" &&
			strings.TrimSpace(stored.AccessToken) != "" &&
			subtle.ConstantTimeCompare([]byte(stored.AccessToken), []byte(failedAccessToken)) != 1 {
			return TokenPair{
				AccessToken: stored.AccessToken,
				AccountID:   stored.AccountID,
				ExpiresAt:   currentExpiresAt,
				BoundOrigin: stored.BoundOrigin,
			}, nil
		}
	case refreshModeManual:
		// Always proceed to refresh.
	}

	if strings.TrimSpace(stored.RefreshToken) == "" {
		return TokenPair{}, fmt.Errorf("refresh oauth token: missing refresh_token: %w", ErrOAuthNotConnected)
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", stored.RefreshToken)
	form.Set("client_id", m.clientID)

	tokResp, err := m.requestTokenEndpoint(ctx, form, ErrTokenRefresh)
	if err != nil {
		return TokenPair{}, err
	}

	newRefreshToken := strings.TrimSpace(tokResp.RefreshToken)
	if newRefreshToken == "" {
		newRefreshToken = stored.RefreshToken
	}

	accountID, err := extractChatGPTAccountID(tokResp.AccessToken)
	if err != nil {
		if stored.AccountID != "" {
			accountID = stored.AccountID
		} else {
			return TokenPair{}, err
		}
	}

	expiresIn := tokResp.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultFallbackExpiresInSec
	}
	newExpiresAt := m.now().UTC().Add(time.Duration(expiresIn) * time.Second).UTC()

	encrypted, err := m.encryptStoredTokens(storedOAuthTokens{
		AccessToken:  tokResp.AccessToken,
		RefreshToken: newRefreshToken,
		AccountID:    accountID,
		ExpiresAt:    newExpiresAt.Unix(),
		BoundOrigin:  stored.BoundOrigin,
	})
	if err != nil {
		return TokenPair{}, err
	}

	if err := ctx.Err(); err != nil {
		return TokenPair{}, fmt.Errorf("persist refreshed oauth tokens canceled: %w", err)
	}
	if _, err := m.repo.UpdateOAuthTokensCAS(ctx, providerID, expectedVersion, expectedEncrypted, encrypted, accountID, &newExpiresAt); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return TokenPair{}, fmt.Errorf("persist refreshed oauth tokens superseded by concurrent change: %w", ErrOAuthNotConnected)
		}
		return TokenPair{}, fmt.Errorf("persist refreshed oauth tokens: %w", err)
	}

	m.logger.Info("codex oauth token refreshed",
		slog.String("provider_id", providerID),
		slog.String("account_masked", MaskAccountID(accountID)),
	)

	return TokenPair{
		AccessToken: tokResp.AccessToken,
		AccountID:   accountID,
		ExpiresAt:   newExpiresAt,
		BoundOrigin: stored.BoundOrigin,
	}, nil
}

func (m *CodexOAuthManager) loadStoredTokens(ctx context.Context, providerID string) (storedOAuthTokens, error) {
	stored, _, _, err := m.loadStoredTokensWithMeta(ctx, providerID)
	return stored, err
}

func (m *CodexOAuthManager) loadStoredTokensWithMeta(ctx context.Context, providerID string) (storedOAuthTokens, int64, string, error) {
	provider, err := m.repo.GetByID(ctx, providerID)
	if err != nil {
		return storedOAuthTokens{}, 0, "", fmt.Errorf("load oauth provider: %w", err)
	}
	if provider == nil || strings.TrimSpace(provider.OAuthTokensEncrypted) == "" {
		return storedOAuthTokens{}, 0, "", fmt.Errorf("load oauth provider: %w", ErrOAuthNotConnected)
	}

	stored, err := m.decryptStoredTokens(provider.OAuthTokensEncrypted)
	if err != nil {
		return storedOAuthTokens{}, 0, "", err
	}
	// Defense-in-depth (R-04): verify the encrypted credential's bound_origin
	// matches the provider's current BaseURL origin before ever releasing or
	// refreshing the token.
	if stored.BoundOrigin != "" {
		curOrigin := store.NormalizeBaseURLOrigin(provider.BaseURL)
		if curOrigin == "" || curOrigin != stored.BoundOrigin {
			return storedOAuthTokens{}, 0, "", fmt.Errorf("oauth token bound_origin mismatch: %w", ErrOAuthOriginMismatch)
		}
	}
	if stored.AccountID == "" {
		stored.AccountID = strings.TrimSpace(provider.OAuthAccountID)
	}
	if stored.ExpiresAt == 0 && provider.OAuthExpiresAt != nil {
		stored.ExpiresAt = provider.OAuthExpiresAt.UTC().Unix()
	}
	return stored, provider.OAuthVersion, provider.OAuthTokensEncrypted, nil
}

func (m *CodexOAuthManager) encryptStoredTokens(tokens storedOAuthTokens) (string, error) {
	raw, err := json.Marshal(tokens)
	if err != nil {
		return "", fmt.Errorf("marshal oauth tokens: %w", ErrCredentialCrypto)
	}
	encrypted, err := m.encryptor.Encrypt(string(raw))
	if err != nil {
		return "", fmt.Errorf("encrypt oauth tokens: %w", ErrCredentialCrypto)
	}
	return encrypted, nil
}

func (m *CodexOAuthManager) decryptStoredTokens(ciphertext string) (storedOAuthTokens, error) {
	plaintext, err := m.encryptor.Decrypt(ciphertext)
	if err != nil {
		return storedOAuthTokens{}, fmt.Errorf("decrypt oauth tokens: %w", ErrCredentialCrypto)
	}
	var stored storedOAuthTokens
	if err := json.Unmarshal([]byte(plaintext), &stored); err != nil {
		return storedOAuthTokens{}, fmt.Errorf("decode oauth tokens: %w", ErrCredentialCrypto)
	}
	return stored, nil
}

func (m *CodexOAuthManager) decryptPendingSnapshot(snapshot pendingOAuthEntry) (*PendingOAuthCredentials, error) {
	stored, err := m.decryptStoredTokens(snapshot.tokensEncrypted)
	if err != nil {
		return nil, err
	}
	accountID := stored.AccountID
	if accountID == "" {
		accountID = snapshot.accountID
	}
	expiresAt := snapshot.tokenExpiresAt
	if expiresAt.IsZero() && stored.ExpiresAt > 0 {
		expiresAt = time.Unix(stored.ExpiresAt, 0).UTC()
	}
	return &PendingOAuthCredentials{
		PendingID:       snapshot.id,
		TokensEncrypted: snapshot.tokensEncrypted,
		AccessToken:     stored.AccessToken,
		RefreshToken:    stored.RefreshToken,
		AccountID:       accountID,
		ExpiresAt:       expiresAt,
	}, nil
}

func (m *CodexOAuthManager) putPendingOAuth(encrypted, accountID string, tokenExpiresAt, now time.Time) (string, error) {
	idBytes, err := randomBytes(16)
	if err != nil {
		return "", fmt.Errorf("generate pending oauth id: %w", err)
	}
	pendingID := "poauth_" + hex.EncodeToString(idBytes)

	entry := &pendingOAuthEntry{
		id:               pendingID,
		tokensEncrypted:  encrypted,
		accountID:        accountID,
		tokenExpiresAt:   tokenExpiresAt,
		pendingExpiresAt: now.Add(m.pendingTTL),
	}

	m.pendingMu.Lock()
	m.evictExpiredPendingLocked(now)
	for m.pendingOrder.Len() >= m.pendingLimit {
		back := m.pendingOrder.Back()
		if back == nil {
			break
		}
		old := back.Value.(*pendingOAuthEntry)
		m.pendingOrder.Remove(back)
		delete(m.pendingMap, old.id)
	}
	elem := m.pendingOrder.PushFront(entry)
	m.pendingMap[pendingID] = elem
	m.pendingMu.Unlock()

	return pendingID, nil
}

func (m *CodexOAuthManager) evictExpiredPendingLocked(now time.Time) {
	for elem := m.pendingOrder.Back(); elem != nil; {
		prev := elem.Prev()
		entry := elem.Value.(*pendingOAuthEntry)
		if now.After(entry.pendingExpiresAt) {
			m.pendingOrder.Remove(elem)
			delete(m.pendingMap, entry.id)
		}
		elem = prev
	}
}

func (m *CodexOAuthManager) popFlow(flowID string) (*pkceFlowEntry, error) {
	now := m.now().UTC()
	m.flowsMu.Lock()
	entry, ok := m.flows[flowID]
	if ok {
		delete(m.flows, flowID)
	}
	m.flowsMu.Unlock()

	if !ok {
		return nil, fmt.Errorf("授权会话不存在或已失效，请重新发起 OAuth 登录: %w", ErrFlowNotFound)
	}
	if now.After(entry.expiresAt) {
		return nil, fmt.Errorf("授权会话已过期（超过 10 分钟），请重新发起 OAuth 登录: %w", ErrFlowExpired)
	}
	return entry, nil
}

func (m *CodexOAuthManager) evictExpiredFlowsLocked(now time.Time) {
	for id, entry := range m.flows {
		if now.After(entry.expiresAt) {
			delete(m.flows, id)
		}
	}
}

func (m *CodexOAuthManager) evictOldestFlowLocked() {
	var oldestID string
	var oldestSeq uint64
	first := true
	for id, entry := range m.flows {
		if first || entry.seq < oldestSeq {
			first = false
			oldestID = id
			oldestSeq = entry.seq
		}
	}
	if oldestID != "" {
		delete(m.flows, oldestID)
	}
}

type tokenEndpointResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

type tokenEndpointError struct {
	Error string `json:"error"`
}

func (m *CodexOAuthManager) requestTokenEndpoint(
	ctx context.Context,
	form url.Values,
	sentinel error,
) (*tokenEndpointResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build oauth token request: %w", sentinel)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("oauth token request canceled: %w", ctx.Err())
		}
		sanitized := netguard.RedactAndTruncate(err.Error(), netguard.DefaultMaxErrorMessageBytes)
		m.logger.Warn("codex oauth token endpoint network error",
			slog.String("endpoint", netguard.SanitizeURL(m.tokenURL)),
			slog.String("error", sanitized),
		)
		return nil, fmt.Errorf("oauth token request failed: %s: %w", sanitized, sentinel)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	body, _, readErr := netguard.ReadLimitedBody(resp.Body, netguard.DefaultMaxErrorBodyBytes)
	if readErr != nil {
		return nil, fmt.Errorf("read oauth token response: %w", sentinel)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// Never include raw response body or form secrets in errors or logs;
		// extract only the structured OAuth `error` code (e.g. "invalid_grant").
		var errPayload tokenEndpointError
		var errCode string
		if json.Unmarshal(body, &errPayload) == nil {
			errCode = netguard.RedactAndTruncate(strings.TrimSpace(errPayload.Error), maxOAuthErrorCodeBytes)
		}
		m.logger.Warn("codex oauth token endpoint rejected request",
			slog.Int("status_code", resp.StatusCode),
			slog.String("error_code", errCode),
		)
		if errCode != "" {
			return nil, fmt.Errorf("oauth token endpoint rejected (status=%d, code=%s): %w", resp.StatusCode, errCode, sentinel)
		}
		return nil, fmt.Errorf("oauth token endpoint rejected (status=%d): %w", resp.StatusCode, sentinel)
	}

	var parsed tokenEndpointResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode oauth token response: %w", sentinel)
	}
	parsed.AccessToken = strings.TrimSpace(parsed.AccessToken)
	parsed.RefreshToken = strings.TrimSpace(parsed.RefreshToken)
	if parsed.AccessToken == "" {
		return nil, fmt.Errorf("oauth token response missing access_token: %w", sentinel)
	}
	return &parsed, nil
}

// parseCallbackInput extracts (code, state) from any supported user-pasted format:
//   - Full redirect URL: http://localhost:1455/auth/callback?code=...&state=...
//   - Relative callback URL: /auth/callback?code=...&state=...
//   - Query string: code=...&state=... (with or without leading '?')
//   - Hash tuple: code#state
//
// It never echoes the raw callbackInput back into error messages so secrets are never leaked.
func parseCallbackInput(raw string) (code, state string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("请粘贴完整的回调 URL（包含 code 与 state 参数）: %w", ErrInvalidCallbackInput)
	}

	var upstreamErrCode string

	switch {
	case strings.Contains(trimmed, "://") || strings.HasPrefix(trimmed, "/"):
		u, parseErr := url.Parse(trimmed)
		if parseErr != nil {
			return "", "", fmt.Errorf("无法解析回调 URL 格式，请从浏览器地址栏重新复制完整链接: %w", ErrInvalidCallbackInput)
		}
		q := u.Query()
		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
		upstreamErrCode = strings.TrimSpace(q.Get("error"))
		if (code == "" || state == "") && strings.Contains(u.Fragment, "=") {
			if fq, fqErr := url.ParseQuery(u.Fragment); fqErr == nil {
				if code == "" {
					code = strings.TrimSpace(fq.Get("code"))
				}
				if state == "" {
					state = strings.TrimSpace(fq.Get("state"))
				}
				if upstreamErrCode == "" {
					upstreamErrCode = strings.TrimSpace(fq.Get("error"))
				}
			}
		}

	case strings.HasPrefix(trimmed, "?") || strings.Contains(trimmed, "code=") || strings.Contains(trimmed, "state="):
		queryPart := strings.TrimPrefix(trimmed, "?")
		if idx := strings.IndexByte(queryPart, '?'); idx >= 0 {
			queryPart = queryPart[idx+1:]
		}
		vals, parseErr := url.ParseQuery(queryPart)
		if parseErr != nil {
			return "", "", fmt.Errorf("无法解析回调参数，请复制完整的回调 URL（含 code 与 state）: %w", ErrInvalidCallbackInput)
		}
		code = strings.TrimSpace(vals.Get("code"))
		state = strings.TrimSpace(vals.Get("state"))
		upstreamErrCode = strings.TrimSpace(vals.Get("error"))

	case strings.Contains(trimmed, "#"):
		left, right, _ := strings.Cut(trimmed, "#")
		code = strings.TrimSpace(left)
		state = strings.TrimSpace(right)

	default:
		// Bare authorization code without state is explicitly rejected per CSRF rules.
		return "", "", fmt.Errorf("回调内容缺少 state 校验参数，请勿仅粘贴裸授权码，请复制浏览器地址栏中的完整回调 URL（包含 code 与 state）后重试: %w", ErrInvalidCallbackInput)
	}

	if code == "" && upstreamErrCode != "" {
		safeCode := netguard.RedactAndTruncate(upstreamErrCode, maxOAuthErrorCodeBytes)
		return "", "", fmt.Errorf("OpenAI 授权未完成（error=%s），请重新完成登录授权后粘贴完整回调 URL: %w", safeCode, ErrInvalidCallbackInput)
	}
	if code == "" {
		return "", "", fmt.Errorf("回调内容缺少授权码 code，请确认已复制完整的回调 URL 后重试: %w", ErrInvalidCallbackInput)
	}
	if state == "" {
		return "", "", fmt.Errorf("回调内容缺少 state 校验参数，请确认回调 URL 未被截断后重新粘贴: %w", ErrInvalidCallbackInput)
	}
	return code, state, nil
}

// extractChatGPTAccountID decodes the JWT payload segment (without echoing token bytes
// on error) and extracts payload["https://api.openai.com/auth"].chatgpt_account_id.
func extractChatGPTAccountID(accessToken string) (string, error) {
	parts := strings.Split(strings.TrimSpace(accessToken), ".")
	if len(parts) != 3 || parts[1] == "" {
		return "", fmt.Errorf("access token is not a 3-part jwt: %w", ErrInvalidJWT)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Fallback in case padding was included.
		payloadBytes, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return "", fmt.Errorf("decode jwt payload base64: %w", ErrInvalidJWT)
		}
	}

	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", fmt.Errorf("decode jwt payload json: %w", ErrInvalidJWT)
	}

	authClaimRaw, ok := claims[codexJWTAuthClaimKey]
	if !ok || len(authClaimRaw) == 0 {
		return "", fmt.Errorf("jwt missing openai auth claim: %w", ErrInvalidJWT)
	}

	var authClaim struct {
		ChatGPTAccountID string `json:"chatgpt_account_id"`
	}
	if err := json.Unmarshal(authClaimRaw, &authClaim); err != nil {
		return "", fmt.Errorf("decode openai auth claim: %w", ErrInvalidJWT)
	}

	accountID := strings.TrimSpace(authClaim.ChatGPTAccountID)
	if accountID == "" {
		return "", fmt.Errorf("jwt missing chatgpt_account_id: %w", ErrInvalidJWT)
	}
	return accountID, nil
}

func randomBytes(n int) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
