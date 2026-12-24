package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	adminUsername             = "admin"
	authCookieName            = "apis_token"
	settingKeyAdminTokenEpoch = "admin_token_epoch"
	minAdminPasswordRunes     = 8
	maxAdminPasswordRunes     = 256
	defaultJWTTTL               = 24 * time.Hour
	defaultLoginRateMax         = 5
	defaultLoginRateWindow      = 1 * time.Minute
	defaultLoginRateMaxBuckets  = 10000
	defaultMaxArgon2Concurrency = 4
	defaultArgon2WaitTimeout    = 5 * time.Second
	defaultAuthCleanupInterval  = 10 * time.Minute
)

var (
	errInvalidToken       = errors.New("api: invalid token")
	errExpiredToken       = errors.New("api: token expired")
	errRevokedToken       = errors.New("api: token revoked")
	errTokenEpochChanged  = errors.New("api: token epoch changed")
	errAuthBusy           = errors.New("api: authentication verifier busy")
	errInvalidContentType = errors.New("api: invalid content type")
	errCrossOriginRequest = errors.New("api: cross-origin mutation forbidden")
)

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

type jwtClaims struct {
	Sub   string `json:"sub"`
	JTI   string `json:"jti"`
	Epoch int64  `json:"epoch"`
	Iat   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
}

type authContextKey struct{}

// AuthStatusResponse is returned by GET /api/v1/auth/status.
type AuthStatusResponse struct {
	Initialized   bool   `json:"initialized"`
	Authenticated bool   `json:"authenticated"`
	Username      string `json:"username"`
}

// AuthUserDTO describes the authenticated administrator account.
type AuthUserDTO struct {
	Username string `json:"username"`
}

// AuthTokenResponse is returned by setup, login, and password change endpoints.
type AuthTokenResponse struct {
	Token     string      `json:"token"`
	ExpiresAt time.Time   `json:"expires_at"`
	User      AuthUserDTO `json:"user"`
}

// AuthMeResponse is returned by GET /api/v1/auth/me.
type AuthMeResponse struct {
	Authenticated bool      `json:"authenticated"`
	Username      string    `json:"username"`
	ExpiresAt     time.Time `json:"expires_at"`
}

type authSetupRequest struct {
	Password string `json:"password"`
	Username string `json:"username,omitempty"`
}

type authLoginRequest struct {
	Password string `json:"password"`
	Username string `json:"username,omitempty"`
}

type authChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

type loginAttemptBucket struct {
	failures []time.Time
	inFlight int
	lastSeen time.Time
}

type loginRateLimiter struct {
	mu         sync.Mutex
	maxFails   int
	window     time.Duration
	maxBuckets int
	lastSweep  time.Time
	buckets    map[string]*loginAttemptBucket
}

func newLoginRateLimiter(maxFails int, window time.Duration) *loginRateLimiter {
	if maxFails <= 0 {
		maxFails = defaultLoginRateMax
	}
	if window <= 0 {
		window = defaultLoginRateWindow
	}
	return &loginRateLimiter{
		maxFails:   maxFails,
		window:     window,
		maxBuckets: defaultLoginRateMaxBuckets,
		buckets:    make(map[string]*loginAttemptBucket),
	}
}

// reserve atomically checks whether ip is within maxFails (counting both recent
// failures and currently in-flight login verifications) and reserves one slot.
// Callers MUST pair every allowed reservation with commitFailure, releaseSuccess,
// or releaseNeutral.
func (l *loginRateLimiter) reserve(ip string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) > 0 && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.window || len(l.buckets) >= l.maxBuckets) {
		l.sweepLocked(now)
	}

	cutoff := now.Add(-l.window)
	b := l.pruneBucketLocked(ip, cutoff)
	if b != nil && len(b.failures)+b.inFlight >= l.maxFails {
		retrySec := 1
		if len(b.failures) > 0 {
			retryDur := b.failures[0].Add(l.window).Sub(now)
			if s := int(math.Ceil(retryDur.Seconds())); s > retrySec {
				retrySec = s
			}
		}
		return false, retrySec
	}

	if b == nil {
		if len(l.buckets) >= l.maxBuckets {
			l.sweepLocked(now)
			if len(l.buckets) >= l.maxBuckets {
				if !l.evictOldestIdleLocked() {
					return false, 1
				}
			}
		}
		b = &loginAttemptBucket{}
		l.buckets[ip] = b
	}
	b.inFlight++
	b.lastSeen = now
	return true, 0
}

func (l *loginRateLimiter) commitFailure(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	b := l.pruneBucketLocked(ip, cutoff)
	if b == nil {
		if len(l.buckets) >= l.maxBuckets {
			l.sweepLocked(now)
			if len(l.buckets) >= l.maxBuckets && !l.evictOldestIdleLocked() {
				return
			}
		}
		b = &loginAttemptBucket{}
		l.buckets[ip] = b
	}
	if b.inFlight > 0 {
		b.inFlight--
	}
	b.failures = append(b.failures, now)
	b.lastSeen = now
}

func (l *loginRateLimiter) releaseSuccess(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[ip]
	if b == nil {
		return
	}
	if b.inFlight > 0 {
		b.inFlight--
	}
	b.failures = nil
	if b.inFlight == 0 {
		delete(l.buckets, ip)
	}
}

func (l *loginRateLimiter) releaseNeutral(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[ip]
	if b == nil {
		return
	}
	if b.inFlight > 0 {
		b.inFlight--
	}
	l.pruneBucketLocked(ip, now.Add(-l.window))
}

func (l *loginRateLimiter) sweep(now time.Time) {
	l.mu.Lock()
	l.sweepLocked(now)
	l.mu.Unlock()
}

func (l *loginRateLimiter) bucketCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (l *loginRateLimiter) sweepLocked(now time.Time) {
	cutoff := now.Add(-l.window)
	for ip := range l.buckets {
		l.pruneBucketLocked(ip, cutoff)
	}
	l.lastSweep = now
}

func (l *loginRateLimiter) evictOldestIdleLocked() bool {
	var (
		victimIP   string
		victimTime time.Time
		found      bool
	)
	for ip, b := range l.buckets {
		if b.inFlight > 0 {
			continue
		}
		if !found || b.lastSeen.Before(victimTime) {
			victimIP = ip
			victimTime = b.lastSeen
			found = true
		}
	}
	if !found {
		return false
	}
	delete(l.buckets, victimIP)
	return true
}

func (l *loginRateLimiter) pruneBucketLocked(ip string, cutoff time.Time) *loginAttemptBucket {
	b := l.buckets[ip]
	if b == nil {
		return nil
	}
	if len(b.failures) > 0 {
		idx := 0
		for idx < len(b.failures) && !b.failures[idx].After(cutoff) {
			idx++
		}
		if idx == len(b.failures) {
			b.failures = nil
		} else if idx > 0 {
			trimmed := make([]time.Time, len(b.failures)-idx)
			copy(trimmed, b.failures[idx:])
			b.failures = trimmed
		}
	}
	if len(b.failures) == 0 && b.inFlight == 0 {
		delete(l.buckets, ip)
		return nil
	}
	return b
}

type authManager struct {
	store            store.Store
	jwtSecret        []byte
	jwtTTL           time.Duration
	cookieSecure     bool
	trustProxy       bool
	trustedProxies   []netip.Prefix
	clientIPHeader   string
	allowedOrigins   []string
	nowFn            func() time.Time
	limiter          *loginRateLimiter
	argon2Sem        chan struct{}
	argon2Wait       time.Duration
	verifyPasswordFn func(password, encodedHash string) (bool, error)

	mu         sync.RWMutex
	tokenEpoch int64
	revokedJTI map[string]time.Time // jti -> expiresAt

	// passwordMu serializes admin password initialization/changes against login
	// (passwordHash, tokenEpoch) snapshots without holding locks during Argon2.
	passwordMu sync.RWMutex
}

func parseTrustedProxyCIDRs(raw []string) ([]netip.Prefix, error) {
	if len(raw) == 0 {
		// Fail-closed: do NOT implicitly trust arbitrary RFC1918/ULA/loopback peers.
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "/") {
			p, err := netip.ParsePrefix(trimmed)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", trimmed, ErrInvalidRequest)
			}
			prefixes = append(prefixes, normalizePrefix(p))
			continue
		}
		addr, err := netip.ParseAddr(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q: %w", trimmed, ErrInvalidRequest)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	return prefixes, nil
}

func normalizePrefix(p netip.Prefix) netip.Prefix {
	addr := p.Addr()
	if addr.Is4In6() && p.Bits() >= 96 {
		return netip.PrefixFrom(addr.Unmap(), p.Bits()-96).Masked()
	}
	return p.Masked()
}

func parseAllowedOrigins(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	origins := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		norm := store.NormalizeBaseURLOrigin(trimmed)
		if norm == "" {
			return nil, fmt.Errorf("invalid allowed origin %q: %w", trimmed, ErrInvalidRequest)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		origins = append(origins, norm)
	}
	if len(origins) == 0 {
		return nil, nil
	}
	return origins, nil
}

func newAuthManager(st store.Store, cfg ServerConfig, nowFn func() time.Time) (*authManager, error) {
	secret, err := resolveJWTSecret(cfg)
	if err != nil {
		return nil, err
	}
	ttl := cfg.JWTTTL
	if ttl <= 0 {
		ttl = defaultJWTTTL
	}

	var trustedProxies []netip.Prefix
	if cfg.TrustProxyHeaders {
		trustedProxies, err = parseTrustedProxyCIDRs(cfg.TrustedProxyCIDRs)
		if err != nil {
			return nil, err
		}
		if len(trustedProxies) == 0 {
			slog.Warn("APIS_TRUST_PROXY_HEADERS is enabled without APIS_TRUSTED_PROXY_CIDRS; ignoring forwarded headers (fail-closed)")
		}
	}

	allowedOrigins, err := parseAllowedOrigins(cfg.AllowedOrigins)
	if err != nil {
		return nil, err
	}

	clientIPHeader := strings.TrimSpace(cfg.TrustedClientIPHeader)
	if clientIPHeader != "" {
		clientIPHeader = http.CanonicalHeaderKey(clientIPHeader)
	}

	argon2Conc := cfg.MaxPasswordVerifyConcurrency
	if argon2Conc <= 0 {
		argon2Conc = defaultMaxArgon2Concurrency
	}

	am := &authManager{
		store:            st,
		jwtSecret:        secret,
		jwtTTL:           ttl,
		cookieSecure:     cfg.CookieSecure,
		trustProxy:       cfg.TrustProxyHeaders,
		trustedProxies:   trustedProxies,
		clientIPHeader:   clientIPHeader,
		allowedOrigins:   allowedOrigins,
		nowFn:            nowFn,
		limiter:          newLoginRateLimiter(cfg.LoginRateLimitMax, cfg.LoginRateLimitWindow),
		argon2Sem:        make(chan struct{}, argon2Conc),
		argon2Wait:       defaultArgon2WaitTimeout,
		verifyPasswordFn: store.VerifyPassword,
		tokenEpoch:       1,
		revokedJTI:       make(map[string]time.Time),
	}

	initCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if epoch, err := am.loadTokenEpoch(initCtx); err == nil && epoch > 0 {
		am.tokenEpoch = epoch
	}

	if st != nil && st.RevokedTokens() != nil {
		now := nowFn().UTC()
		_, _ = st.RevokedTokens().DeleteExpired(initCtx, now)
		activeRevoked, err := st.RevokedTokens().ListActive(initCtx, now)
		if err != nil {
			return nil, fmt.Errorf("load revoked jwt tokens: %w", err)
		}
		for jti, exp := range activeRevoked {
			if exp.After(now) {
				am.revokedJTI[jti] = exp
			}
		}
	}

	if pw := cfg.InitialAdminPassword; pw != "" {
		if err := validatePasswordStrength(pw); err != nil {
			return nil, fmt.Errorf("initial admin password: %w", err)
		}
		if err := am.bootstrapPasswordIfEmpty(initCtx, pw); err != nil {
			return nil, fmt.Errorf("bootstrap initial admin password: %w", err)
		}
	}

	return am, nil
}

func resolveJWTSecret(cfg ServerConfig) ([]byte, error) {
	if len(cfg.JWTSecret) > 0 {
		cp := make([]byte, len(cfg.JWTSecret))
		copy(cp, cfg.JWTSecret)
		return cp, nil
	}
	if len(cfg.MasterKey) > 0 {
		mac := hmac.New(sha256.New, cfg.MasterKey)
		_, _ = mac.Write([]byte("apis-hs256-jwt-signing-key-v1"))
		return mac.Sum(nil), nil
	}
	raw, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate jwt secret: %w", err)
	}
	return []byte(raw), nil
}

func validatePasswordStrength(password string) error {
	n := utf8.RuneCountInString(password)
	if n < minAdminPasswordRunes {
		return fmt.Errorf("password must be at least %d characters: %w", minAdminPasswordRunes, ErrInvalidRequest)
	}
	if n > maxAdminPasswordRunes {
		return fmt.Errorf("password exceeds %d characters: %w", maxAdminPasswordRunes, ErrInvalidRequest)
	}
	return nil
}

func (a *authManager) bootstrapPasswordIfEmpty(ctx context.Context, password string) error {
	a.passwordMu.Lock()
	defer a.passwordMu.Unlock()

	_, err := a.getPasswordHash(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	hash, err := store.HashPassword(password)
	if err != nil {
		return fmt.Errorf("hash initial admin password: %w", err)
	}
	return a.savePasswordHash(ctx, hash)
}

func (a *authManager) getPasswordHash(ctx context.Context) (string, error) {
	setting, err := a.store.Settings().Get(ctx, store.SettingKeyAdminPasswordHash)
	if err != nil {
		return "", err
	}
	var hash string
	if err := json.Unmarshal([]byte(setting.ValueJSON), &hash); err == nil && strings.TrimSpace(hash) != "" {
		return hash, nil
	}
	trimmed := strings.TrimSpace(setting.ValueJSON)
	if trimmed == "" || trimmed == "null" {
		return "", store.ErrNotFound
	}
	return trimmed, nil
}

func (a *authManager) savePasswordHash(ctx context.Context, hash string) error {
	raw, err := json.Marshal(hash)
	if err != nil {
		return fmt.Errorf("marshal admin password hash: %w", err)
	}
	return a.store.Settings().Set(ctx, &store.Setting{
		Key:       store.SettingKeyAdminPasswordHash,
		ValueJSON: string(raw),
		UpdatedAt: a.nowFn(),
	})
}

func (a *authManager) loadTokenEpoch(ctx context.Context) (int64, error) {
	setting, err := a.store.Settings().Get(ctx, settingKeyAdminTokenEpoch)
	if err != nil {
		return 0, err
	}
	var epoch int64
	if err := json.Unmarshal([]byte(setting.ValueJSON), &epoch); err != nil {
		return 0, err
	}
	return epoch, nil
}

func (a *authManager) savePasswordHashAndBumpEpoch(ctx context.Context, hash string) (int64, error) {
	a.mu.RLock()
	nextEpoch := a.tokenEpoch + 1
	a.mu.RUnlock()

	hashRaw, err := json.Marshal(hash)
	if err != nil {
		return 0, fmt.Errorf("marshal password hash: %w", err)
	}
	epochRaw, err := json.Marshal(nextEpoch)
	if err != nil {
		return 0, fmt.Errorf("marshal token epoch: %w", err)
	}
	now := a.nowFn()
	if err := a.store.Settings().SetBatch(ctx, []*store.Setting{
		{
			Key:       store.SettingKeyAdminPasswordHash,
			ValueJSON: string(hashRaw),
			UpdatedAt: now,
		},
		{
			Key:       settingKeyAdminTokenEpoch,
			ValueJSON: string(epochRaw),
			UpdatedAt: now,
		},
	}); err != nil {
		return 0, fmt.Errorf("persist password hash and token epoch: %w", err)
	}

	a.mu.Lock()
	if nextEpoch > a.tokenEpoch {
		a.tokenEpoch = nextEpoch
	}
	a.mu.Unlock()
	return nextEpoch, nil
}

func (a *authManager) bumpTokenEpoch(ctx context.Context) (int64, error) {
	a.mu.Lock()
	a.tokenEpoch++
	newEpoch := a.tokenEpoch
	a.mu.Unlock()

	raw, err := json.Marshal(newEpoch)
	if err != nil {
		return 0, fmt.Errorf("marshal token epoch: %w", err)
	}
	if err := a.store.Settings().Set(ctx, &store.Setting{
		Key:       settingKeyAdminTokenEpoch,
		ValueJSON: string(raw),
		UpdatedAt: a.nowFn(),
	}); err != nil {
		return 0, fmt.Errorf("persist token epoch: %w", err)
	}
	return newEpoch, nil
}

func (a *authManager) currentEpoch() int64 {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.tokenEpoch
}

func (a *authManager) acquireArgon2Slot(ctx context.Context) (func(), error) {
	wait := a.argon2Wait
	if wait <= 0 {
		wait = defaultArgon2WaitTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case a.argon2Sem <- struct{}{}:
		return func() { <-a.argon2Sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errAuthBusy
	}
}

func (a *authManager) verifyPassword(password, storedHash string) (bool, error) {
	if a.verifyPasswordFn != nil {
		return a.verifyPasswordFn(password, storedHash)
	}
	return store.VerifyPassword(password, storedHash)
}

func (a *authManager) issueToken() (string, time.Time, error) {
	return a.issueTokenWithExpectedEpoch(nil)
}

func (a *authManager) issueTokenIfEpochUnchanged(expectedEpoch int64) (string, time.Time, error) {
	return a.issueTokenWithExpectedEpoch(&expectedEpoch)
}

func (a *authManager) issueTokenWithExpectedEpoch(expectedEpoch *int64) (string, time.Time, error) {
	jti, err := randomHex(16)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("generate jti: %w", err)
	}
	now := a.nowFn().UTC()
	exp := now.Add(a.jwtTTL)

	a.mu.RLock()
	epoch := a.tokenEpoch
	if expectedEpoch != nil && epoch != *expectedEpoch {
		a.mu.RUnlock()
		return "", time.Time{}, errTokenEpochChanged
	}
	a.mu.RUnlock()

	headerJSON, err := json.Marshal(jwtHeader{Alg: "HS256", Typ: "JWT"})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("marshal jwt header: %w", err)
	}
	claimsJSON, err := json.Marshal(jwtClaims{
		Sub:   adminUsername,
		JTI:   jti,
		Epoch: epoch,
		Iat:   now.Unix(),
		Exp:   exp.Unix(),
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("marshal jwt claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sig := a.signHS256(signingInput)
	token := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	return token, exp, nil
}

func (a *authManager) signHS256(input string) []byte {
	mac := hmac.New(sha256.New, a.jwtSecret)
	_, _ = mac.Write([]byte(input))
	return mac.Sum(nil)
}

func (a *authManager) verifyToken(token string) (*jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errInvalidToken
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errInvalidToken
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return nil, errInvalidToken
	}

	signingInput := parts[0] + "." + parts[1]
	expectedSig := a.signHS256(signingInput)
	actualSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(actualSig) != len(expectedSig) {
		return nil, errInvalidToken
	}
	if subtle.ConstantTimeCompare(actualSig, expectedSig) != 1 {
		return nil, errInvalidToken
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errInvalidToken
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return nil, errInvalidToken
	}
	if claims.Sub != adminUsername || claims.JTI == "" || claims.Exp <= 0 {
		return nil, errInvalidToken
	}

	now := a.nowFn().UTC()
	if now.Unix() >= claims.Exp {
		return nil, errExpiredToken
	}

	a.mu.RLock()
	currentEpoch := a.tokenEpoch
	_, revoked := a.revokedJTI[claims.JTI]
	a.mu.RUnlock()

	if claims.Epoch < currentEpoch || revoked {
		return nil, errRevokedToken
	}
	return &claims, nil
}

func (a *authManager) revokeJTI(ctx context.Context, jti string, expUnix int64) error {
	if jti == "" {
		return nil
	}
	now := a.nowFn().UTC()
	exp := time.Unix(expUnix, 0).UTC()

	// Persist revocation to SQLite FIRST before updating in-memory map so a DB
	// failure never leaves memory and disk diverged (R-15).
	if exp.After(now) && a.store != nil && a.store.RevokedTokens() != nil {
		if err := a.store.RevokedTokens().Revoke(ctx, jti, exp, now); err != nil {
			return fmt.Errorf("persist revoked jti: %w", err)
		}
	}

	a.mu.Lock()
	for id, expAt := range a.revokedJTI {
		if !expAt.After(now) {
			delete(a.revokedJTI, id)
		}
	}
	if exp.After(now) {
		a.revokedJTI[jti] = exp
	}
	a.mu.Unlock()
	return nil
}

func (a *authManager) cleanupExpiredRevocations(ctx context.Context) {
	now := a.nowFn().UTC()
	a.mu.Lock()
	for id, expAt := range a.revokedJTI {
		if !expAt.After(now) {
			delete(a.revokedJTI, id)
		}
	}
	a.mu.Unlock()

	if a.store != nil && a.store.RevokedTokens() != nil {
		if _, err := a.store.RevokedTokens().DeleteExpired(ctx, now); err != nil {
			slog.Warn("cleanup expired revoked jtis failed", "err", err)
		}
	}
}

type authSource uint8

const (
	authSourceNone authSource = iota
	authSourceBearer
	authSourceCookie
)

func (a *authManager) extractTokenWithSource(r *http.Request) (string, authSource, bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) > 1 {
		// Reject duplicate Authorization headers without falling back to cookie.
		return "", authSourceNone, true
	}
	if len(vals) == 1 {
		if authHdr := strings.TrimSpace(vals[0]); authHdr != "" {
			if len(authHdr) > 6 && strings.EqualFold(authHdr[:6], "bearer") && (authHdr[6] == ' ' || authHdr[6] == '\t') {
				return strings.TrimSpace(authHdr[7:]), authSourceBearer, true
			}
			// Explicit non-Bearer Authorization header should not silently fall back to cookie.
			return "", authSourceNone, true
		}
	}
	if c, err := r.Cookie(authCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value), authSourceCookie, true
	}
	return "", authSourceNone, false
}

func (a *authManager) extractTokenFromRequest(r *http.Request) (string, bool) {
	tok, _, present := a.extractTokenWithSource(r)
	return tok, present
}

func (a *authManager) authenticateRequestWithSource(r *http.Request) (*jwtClaims, authSource, bool) {
	tok, source, present := a.extractTokenWithSource(r)
	if !present || tok == "" {
		return nil, authSourceNone, false
	}
	claims, err := a.verifyToken(tok)
	if err != nil {
		return nil, authSourceNone, false
	}
	return claims, source, true
}

func (a *authManager) authenticateRequest(r *http.Request) (*jwtClaims, bool) {
	claims, _, ok := a.authenticateRequestWithSource(r)
	return claims, ok
}

func (a *authManager) setAuthCookie(w http.ResponseWriter, token string, expiresAt time.Time) {
	maxAge := int(time.Until(expiresAt).Seconds())
	if a.nowFn != nil {
		maxAge = int(expiresAt.Sub(a.nowFn().UTC()).Seconds())
	}
	if maxAge < 0 {
		maxAge = 0
	}
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   a.cookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *authManager) clearAuthCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.cookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *authManager) isTrustedProxy(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range a.trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func isSafeHTTPMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func isMultipartAttachmentUploadRoute(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.Path
	return strings.HasPrefix(p, "/api/v1/sessions/") && strings.HasSuffix(p, "/attachments")
}

func (a *authManager) verifyOriginAndFetchSite(r *http.Request) error {
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs != "" && sfs != "same-origin" && sfs != "none" {
		return fmt.Errorf("%w: disallowed Sec-Fetch-Site %q", errCrossOriginRequest, sfs)
	}

	reqOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if reqOrigin == "" {
		if refOrigin := extractOriginFromReferer(r.Header.Get("Referer")); refOrigin != "" {
			reqOrigin = refOrigin
		} else if sfs == "same-origin" {
			return nil
		} else {
			return fmt.Errorf("%w: missing Origin and Referer headers", errCrossOriginRequest)
		}
	}

	candidates := a.allowedMutationOrigins(r)
	for _, candidate := range candidates {
		if isSameOriginBaseURL(reqOrigin, candidate) {
			return nil
		}
	}
	return fmt.Errorf("%w: origin %q does not match allowed origins", errCrossOriginRequest, reqOrigin)
}

// verifyCookieMutationCSRF enforces same-origin CSRF protection globally for
// every Cookie-authenticated non-GET/HEAD/OPTIONS request (including JSON
// mutations, multipart attachment uploads, and bodyless DELETE/POST actions).
func (a *authManager) verifyCookieMutationCSRF(r *http.Request) error {
	if err := a.verifyOriginAndFetchSite(r); err != nil {
		return err
	}

	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if isMultipartAttachmentUploadRoute(r) {
		if ct == "" {
			return errInvalidContentType
		}
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || !strings.EqualFold(strings.TrimSpace(mediaType), "multipart/form-data") {
			return errInvalidContentType
		}
		return nil
	}

	if ct == "" {
		// Allow genuinely bodyless mutations (e.g. DELETE /sessions/{id}, POST /auth/logout)
		// once same-origin Origin/Referer/Sec-Fetch-Site has been verified above;
		// reject requests carrying an unlabeled payload.
		if r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
			return errInvalidContentType
		}
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(strings.TrimSpace(mediaType), "application/json") {
		return errInvalidContentType
	}
	return nil
}

// verifyPublicJSONSetupCSRF protects uninitialized public JSON write endpoints
// (POST /api/v1/auth/setup) against cross-site takeover (R-06):
//   - Requires explicit Content-Type: application/json (rejects text/plain and
//     form-urlencoded simple requests with 415).
//   - Rejects any browser Sec-Fetch-Site other than same-origin/none (403).
//   - Whenever Origin (or Referer) is present, requires it to match allowed
//     same-origin candidates (403); direct headless CLI requests with no browser
//     origin headers and explicit application/json remain allowed.
func (a *authManager) verifyPublicJSONSetupCSRF(r *http.Request) error {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return errInvalidContentType
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(strings.TrimSpace(mediaType), "application/json") {
		return errInvalidContentType
	}

	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs != "" && sfs != "same-origin" && sfs != "none" {
		return fmt.Errorf("%w: disallowed Sec-Fetch-Site %q", errCrossOriginRequest, sfs)
	}

	reqOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if reqOrigin == "" {
		reqOrigin = extractOriginFromReferer(r.Header.Get("Referer"))
	}
	if reqOrigin != "" {
		for _, candidate := range a.allowedMutationOrigins(r) {
			if isSameOriginBaseURL(reqOrigin, candidate) {
				return nil
			}
		}
		return fmt.Errorf("%w: origin %q does not match allowed origins", errCrossOriginRequest, reqOrigin)
	}
	return nil
}

// isDisallowedSimpleMIMEForJSON reports whether ct is a CORS-safelisted simple
// MIME type (text/plain, application/x-www-form-urlencoded, or multipart/form-data
// on a non-attachment route) that must never be accepted by JSON endpoints (R-06).
func isDisallowedSimpleMIMEForJSON(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "text/plain", "application/x-www-form-urlencoded":
		return true
	case "multipart/form-data":
		return !isMultipartAttachmentUploadRoute(r)
	default:
		return false
	}
}

// verifySameOriginMutation protects JSON mutating endpoints against cross-site
// request forgery (CSRF) using the exact same policy as AuthMiddleware (R-17):
//   - Pure Authorization: Bearer calls are exempt from Cookie-CSRF origin checks
//     (only rejecting explicit simple non-JSON MIME types such as text/plain).
//   - Cookie-authenticated mutations require same-origin Origin/Referer/Sec-Fetch-Site
//     and either application/json or a genuinely empty body (ContentLength == 0
//     and no Transfer-Encoding) so bodyless DELETE/cancel/rescan/logout never 415.
func (a *authManager) verifySameOriginMutation(r *http.Request) error {
	// Explicit Authorization: Bearer calls (CLI / automation) do not rely on
	// ambient browser cookies and are exempt from Cookie-CSRF origin checks.
	if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); len(authHdr) > 7 &&
		strings.EqualFold(authHdr[:7], "Bearer ") && strings.TrimSpace(authHdr[7:]) != "" {
		if isDisallowedSimpleMIMEForJSON(r) {
			return errInvalidContentType
		}
		return nil
	}

	return a.verifyCookieMutationCSRF(r)
}

func (a *authManager) isRequestFromTrustedProxy(r *http.Request) bool {
	peerAddr, peerValid := parseClientAddr(r.RemoteAddr)
	return a.trustProxy && peerValid && a.isTrustedProxy(peerAddr)
}

func isLoopbackHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	host = strings.ToLower(strings.TrimRight(host, "."))
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func (a *authManager) allowedMutationOrigins(r *http.Request) []string {
	trustedProxy := a.isRequestFromTrustedProxy(r)

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if trustedProxy {
		if p := extractTrustedForwardedProto(r); p != "" {
			scheme = p
		} else if a.cookieSecure {
			scheme = "https"
		}
	} else if a.cookieSecure {
		// APIS_COOKIE_SECURE=true is a static server-side declaration that cookies are
		// served over HTTPS (e.g. behind a TLS reverse proxy without proxy-header trust).
		// Untrusted X-Forwarded-* headers remain ignored; only r.Host over https is used.
		scheme = "https"
	}

	var hosts []string
	seenHosts := make(map[string]struct{}, 4)
	addHost := func(raw string) {
		h, ok := sanitizeHostHeader(raw)
		if !ok {
			return
		}
		key := strings.ToLower(h)
		if _, dup := seenHosts[key]; dup {
			return
		}
		seenHosts[key] = struct{}{}
		hosts = append(hosts, h)
	}

	addHost(r.Host)
	if trustedProxy {
		if fwdHost := firstCommaHeaderToken(r.Header.Values("X-Forwarded-Host")); fwdHost != "" {
			addHost(fwdHost)
		}
		if rfcHost := extractRFC7239Param(r.Header.Values("Forwarded"), "host"); rfcHost != "" {
			addHost(rfcHost)
		}
		if fwdPort := extractValidPort(firstCommaHeaderToken(r.Header.Values("X-Forwarded-Port"))); fwdPort != "" {
			// Support reverse proxies that strip non-standard external ports from Host
			// (e.g. Nginx `proxy_set_header Host $host; proxy_set_header X-Forwarded-Port $server_port;`).
			baseHosts := append([]string(nil), hosts...)
			for _, h := range baseHosts {
				if _, _, err := net.SplitHostPort(h); err != nil {
					bare := strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
					addHost(net.JoinHostPort(bare, fwdPort))
				}
			}
		}
	}

	origins := make([]string, 0, len(hosts)+len(a.allowedOrigins)+1)
	seenOrigins := make(map[string]struct{}, len(hosts)+len(a.allowedOrigins)+1)
	addOrigin := func(raw string) {
		norm := store.NormalizeBaseURLOrigin(raw)
		if norm == "" {
			return
		}
		if _, dup := seenOrigins[norm]; dup {
			return
		}
		seenOrigins[norm] = struct{}{}
		origins = append(origins, raw)
	}

	for _, h := range hosts {
		addOrigin(scheme + "://" + h)
		// Browsers treat loopback (localhost / 127.0.0.1 / ::1) as a Secure Context over
		// plain HTTP and still send Secure cookies; allow http:// for loopback r.Host
		// when cookieSecure=true without TLS so default docker-compose local access works.
		if r.TLS == nil && !trustedProxy && a.cookieSecure && scheme == "https" && isLoopbackHost(h) {
			addOrigin("http://" + h)
		}
	}
	for _, allowed := range a.allowedOrigins {
		addOrigin(allowed)
	}
	return origins
}

func extractTrustedForwardedProto(r *http.Request) string {
	if proto := normalizeProto(firstCommaHeaderToken(r.Header.Values("X-Forwarded-Proto"))); proto != "" {
		return proto
	}
	if proto := normalizeProto(extractRFC7239Param(r.Header.Values("Forwarded"), "proto")); proto != "" {
		return proto
	}
	if rawCF := strings.TrimSpace(r.Header.Get("CF-Visitor")); rawCF != "" {
		var cf struct {
			Scheme string `json:"scheme"`
		}
		if err := json.Unmarshal([]byte(rawCF), &cf); err == nil {
			if proto := normalizeProto(cf.Scheme); proto != "" {
				return proto
			}
		}
	}
	return ""
}

func normalizeProto(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "https":
		return "https"
	case "http":
		return "http"
	default:
		return ""
	}
}

func firstCommaHeaderToken(values []string) string {
	for _, line := range values {
		for _, part := range strings.Split(line, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func extractRFC7239Param(values []string, paramName string) string {
	firstElem := firstCommaHeaderToken(values)
	if firstElem == "" {
		return ""
	}
	for _, pair := range strings.Split(firstElem, ";") {
		kv := strings.SplitN(strings.TrimSpace(pair), "=", 2)
		if len(kv) != 2 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(kv[0]), paramName) {
			continue
		}
		val := strings.TrimSpace(kv[1])
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = strings.TrimSpace(val[1 : len(val)-1])
		}
		return val
	}
	return ""
}

func extractValidPort(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return ""
	}
	return strconv.Itoa(n)
}

func sanitizeHostHeader(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n/@?#\\") {
		return "", false
	}
	u, err := url.Parse("http://" + s)
	if err != nil || u == nil || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return "", false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return u.Host, true
}

func extractOriginFromReferer(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.Host == "" {
		return ""
	}
	scheme := normalizeProto(u.Scheme)
	if scheme == "" {
		return ""
	}
	return scheme + "://" + u.Host
}

func (a *authManager) writeMutationCSRFError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errInvalidContentType) {
		msg := "Content-Type must be application/json"
		if isMultipartAttachmentUploadRoute(r) {
			msg = "Content-Type must be multipart/form-data"
		}
		writeAPIJSON(w, http.StatusUnsupportedMediaType, map[string]string{
			"error": msg,
			"code":  "invalid_content_type",
		})
		return
	}
	slog.Warn("blocked cross-origin mutation request",
		"audit_event", "cross_origin_mutation_blocked",
		"method", r.Method,
		"path", r.URL.Path,
		"host", r.Host,
		"origin", r.Header.Get("Origin"),
		"sec_fetch_site", r.Header.Get("Sec-Fetch-Site"),
		"remote_addr", r.RemoteAddr,
		"trusted_proxy", a.isRequestFromTrustedProxy(r),
		"cookie_secure", a.cookieSecure,
		"allowed_origins", a.allowedMutationOrigins(r),
		"client_ip", a.clientIP(r),
		"err", err,
	)
	writeAPIJSON(w, http.StatusForbidden, map[string]string{
		"error": "cross-origin request forbidden",
		"code":  "cross_origin_forbidden",
	})
}

func (s *Server) requireSameOriginMutation(w http.ResponseWriter, r *http.Request) bool {
	if err := s.auth.verifySameOriginMutation(r); err != nil {
		s.auth.writeMutationCSRFError(w, r, err)
		return false
	}
	return true
}

func parseClientAddr(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	// Strip optional enclosing quotes (some proxies quote IPv6 values).
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		s = host
	} else if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		s = s[1 : len(s)-1]
	}
	// Strip optional IPv6 zone identifier before parsing/canonicalizing.
	if idx := strings.IndexByte(s, '%'); idx >= 0 {
		s = s[:idx]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || !addr.IsValid() {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func (a *authManager) extractForwardedForIP(r *http.Request) (netip.Addr, bool) {
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return netip.Addr{}, false
	}

	// Flatten all X-Forwarded-For header lines in wire order to prevent
	// multi-header smuggling, then walk strictly right-to-left (nearest proxy first).
	var parts []string
	for _, line := range values {
		for _, part := range strings.Split(line, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	if len(parts) == 0 {
		return netip.Addr{}, false
	}

	// Walk right-to-left: return the first valid IP that is not itself a trusted
	// proxy hop. Stop immediately if an unparseable token is encountered so
	// malformed hops cannot expose spoofed leftmost entries.
	var lastTrusted netip.Addr
	for i := len(parts) - 1; i >= 0; i-- {
		addr, ok := parseClientAddr(parts[i])
		if !ok {
			if lastTrusted.IsValid() {
				return lastTrusted, true
			}
			return netip.Addr{}, false
		}
		if !a.isTrustedProxy(addr) {
			return addr, true
		}
		lastTrusted = addr
	}
	// If every hop in X-Forwarded-For is within trusted private ranges (e.g.
	// internal LAN client behind a local reverse proxy), return the leftmost hop.
	if lastTrusted.IsValid() {
		return lastTrusted, true
	}
	return netip.Addr{}, false
}

func extractHeaderIP(r *http.Request, headerName string) (netip.Addr, bool) {
	vals := r.Header.Values(headerName)
	for i := len(vals) - 1; i >= 0; i-- {
		if addr, ok := parseClientAddr(vals[i]); ok {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func (a *authManager) clientIP(r *http.Request) string {
	peerAddr, peerValid := parseClientAddr(r.RemoteAddr)

	if a.trustProxy && peerValid && a.isTrustedProxy(peerAddr) {
		if a.clientIPHeader != "" {
			if addr, ok := extractHeaderIP(r, a.clientIPHeader); ok {
				return addr.String()
			}
		}
		if addr, ok := a.extractForwardedForIP(r); ok {
			return addr.String()
		}
		if addr, ok := extractHeaderIP(r, "X-Real-IP"); ok {
			return addr.String()
		}
	}

	if peerValid {
		return peerAddr.String()
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if trimmed := strings.TrimSpace(r.RemoteAddr); trimmed != "" {
		return trimmed
	}
	return "unknown"
}

func isPublicAPIPath(path string) bool {
	if !strings.HasPrefix(path, "/api/v1/") {
		return true
	}
	switch path {
	case "/api/v1/health",
		"/api/v1/auth/status",
		"/api/v1/auth/setup",
		"/api/v1/auth/login":
		return true
	}
	if strings.HasPrefix(path, "/api/v1/agent/") {
		return true
	}
	return false
}

func (a *authManager) middleware(next http.Handler) http.Handler {
	return a.middlewareWithServiceToken(nil, next)
}

func (a *authManager) middlewareWithServiceToken(stAuth *serviceTokenAuth, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1. Path normalization anti-confusion gate for all /api/v1/* requests.
		if isAPIV1Target(r.URL) && hasMalformedAPIPath(r.URL) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequestPath, "invalid request path")
			return
		}
		canonPath := canonicalAPIPath(r.URL)

		// 2. Reject CORS-safelisted simple MIME types (text/plain, form-urlencoded)
		// on all JSON API mutating routes globally (R-06 defense-in-depth, covering
		// both Web Admin and External Agent routes).
		if strings.HasPrefix(canonPath, "/api/v1/") &&
			!strings.HasPrefix(canonPath, "/api/v1/agent/") &&
			!isSafeHTTPMethod(r.Method) &&
			isDisallowedSimpleMIMEForJSON(r) {
			if isExternalAgentAPIPath(canonPath) {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Pragma", "no-cache")
			}
			a.writeMutationCSRFError(w, r, errInvalidContentType)
			return
		}

		// 3. Reject multiple Authorization headers across API routes to prevent header smuggling.
		if strings.HasPrefix(canonPath, "/api/v1/") &&
			!strings.HasPrefix(canonPath, "/api/v1/agent/") &&
			len(r.Header.Values("Authorization")) > 1 {
			if isExternalAgentAPIPath(canonPath) {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Pragma", "no-cache")
				if stAuth != nil {
					stAuth.limiter.recordFailure(a.clientIP(r), a.nowFn().UTC())
				}
			}
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeMultipleAuthorizationHeaders, "multiple Authorization headers are not allowed")
			return
		}

		// 4. External Agent Domain physical dispatch (/api/v1/mcp and /api/v1/external/*).
		if isExternalAgentAPIPath(canonPath) {
			if stAuth == nil {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Pragma", "no-cache")
				writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
				return
			}
			stAuth.middleware(next).ServeHTTP(w, r)
			return
		}

		// 5. Public and Agent-protocol routes.
		if isPublicAPIPath(canonPath) {
			next.ServeHTTP(w, r)
			return
		}

		// 6. Web Admin Domain hard-reject: Agent Service Tokens are strictly forbidden.
		if isServiceTokenBearer(r) {
			slog.Warn("blocked service token on admin route",
				"audit_event", "service_token_forbidden_on_admin_route",
				"method", r.Method,
				"path", canonPath,
				"client_ip", a.clientIP(r),
			)
			writeAPIErrorCode(w, http.StatusForbidden, errCodeServiceTokenForbiddenOnAdminRoute, "service token is forbidden on admin routes")
			return
		}

		// 7. Web Admin JWT / Cookie authentication and Cookie CSRF protection.
		claims, source, ok := a.authenticateRequestWithSource(r)
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if source == authSourceCookie && !isSafeHTTPMethod(r.Method) {
			if err := a.verifyCookieMutationCSRF(r); err != nil {
				a.writeMutationCSRFError(w, r, err)
				return
			}
		}
		ctx := context.WithValue(r.Context(), authContextKey{}, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func claimsFromContext(ctx context.Context) (*jwtClaims, bool) {
	claims, ok := ctx.Value(authContextKey{}).(*jwtClaims)
	return claims, ok && claims != nil
}

// --- Auth HTTP Handlers ---

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	_, err := s.auth.getPasswordHash(r.Context())
	initialized := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusInternalServerError, "failed to check auth status")
		return
	}

	_, authed := s.auth.authenticateRequest(r)
	username := ""
	if authed {
		username = adminUsername
	}
	writeAPIJSON(w, http.StatusOK, AuthStatusResponse{
		Initialized:   initialized,
		Authenticated: authed,
		Username:      username,
	})
}

func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if err := s.auth.verifyPublicJSONSetupCSRF(r); err != nil {
		s.auth.writeMutationCSRFError(w, r, err)
		return
	}

	var req authSetupRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := validatePasswordStrength(req.Password); err != nil {
		writeAPIError(w, http.StatusBadRequest, "password must be at least 8 characters")
		return
	}

	s.auth.passwordMu.Lock()
	defer s.auth.passwordMu.Unlock()

	_, err := s.auth.getPasswordHash(r.Context())
	if err == nil {
		writeAPIError(w, http.StatusConflict, "admin password already initialized")
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusInternalServerError, "failed to check initialization state")
		return
	}

	hash, err := store.HashPassword(req.Password)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}
	if err := s.auth.savePasswordHash(r.Context(), hash); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to save admin password")
		return
	}

	token, exp, err := s.auth.issueToken()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to issue token")
		return
	}
	s.auth.setAuthCookie(w, token, exp)
	writeAPIJSON(w, http.StatusOK, AuthTokenResponse{
		Token:     token,
		ExpiresAt: exp,
		User:      AuthUserDTO{Username: adminUsername},
	})
}

type loginOutcome uint8

const (
	loginOutcomeNeutral loginOutcome = iota
	loginOutcomeFailure
	loginOutcomeSuccess
)

const authBodyReadTimeout = 5 * time.Second

func decodeAuthJSONBodyWithDeadline(w http.ResponseWriter, r *http.Request, dst any) error {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(authBodyReadTimeout)); err == nil {
		defer func() {
			_ = rc.SetReadDeadline(time.Time{})
		}()
	}
	return decodeJSONBody(r.Body, dst)
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	// R-14: Read and validate the bounded JSON body with a short read deadline
	// BEFORE reserving an in-flight rate-limiter slot so slow-body connections
	// cannot occupy inFlight slots and lock out legitimate administrators.
	var req authLoginRequest
	if err := decodeAuthJSONBodyWithDeadline(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Password == "" {
		writeAPIError(w, http.StatusBadRequest, "password is required")
		return
	}

	ip := s.auth.clientIP(r)
	now := s.now()
	if allowed, retryAfter := s.auth.limiter.reserve(ip, now); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeAPIJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "too many login attempts, please try again later",
			"retry_after_seconds": retryAfter,
		})
		return
	}

	outcome := loginOutcomeNeutral
	defer func() {
		switch outcome {
		case loginOutcomeFailure:
			s.auth.limiter.commitFailure(ip, s.now())
		case loginOutcomeSuccess:
			s.auth.limiter.releaseSuccess(ip)
		default:
			s.auth.limiter.releaseNeutral(ip, s.now())
		}
	}()

	// Atomically snapshot (storedHash, tokenEpoch) under passwordMu.RLock so a
	// concurrent password change cannot allow an old password to mint a token
	// carrying the post-change epoch (SEC-12).
	s.auth.passwordMu.RLock()
	storedHash, err := s.auth.getPasswordHash(r.Context())
	startEpoch := s.auth.currentEpoch()
	s.auth.passwordMu.RUnlock()
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusConflict, "admin password is not initialized")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to verify credentials")
		return
	}

	if u := strings.TrimSpace(req.Username); u != "" && u != adminUsername {
		outcome = loginOutcomeFailure
		writeAPIError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	releaseSlot, err := s.auth.acquireArgon2Slot(r.Context())
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "authentication service busy, please retry")
		return
	}
	ok, err := s.auth.verifyPassword(req.Password, storedHash)
	releaseSlot()
	if err != nil || !ok {
		outcome = loginOutcomeFailure
		writeAPIError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	token, exp, err := s.auth.issueTokenIfEpochUnchanged(startEpoch)
	if err != nil {
		if errors.Is(err, errTokenEpochChanged) {
			writeAPIError(w, http.StatusUnauthorized, "credentials changed, please sign in again")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to issue token")
		return
	}
	outcome = loginOutcomeSuccess
	s.auth.setAuthCookie(w, token, exp)
	writeAPIJSON(w, http.StatusOK, AuthTokenResponse{
		Token:     token,
		ExpiresAt: exp,
		User:      AuthUserDTO{Username: adminUsername},
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// Always clear the browser auth cookie even if DB revocation fails (R-15).
	s.auth.clearAuthCookie(w)
	if claims, ok := claimsFromContext(r.Context()); ok {
		if err := s.auth.revokeJTI(r.Context(), claims.JTI, claims.Exp); err != nil {
			slog.Error("failed to persist revoked jwt on logout", "err", err)
			writeAPIError(w, http.StatusInternalServerError, "failed to revoke session")
			return
		}
	}
	writeAPIJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	claims, ok := claimsFromContext(r.Context())
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	writeAPIJSON(w, http.StatusOK, AuthMeResponse{
		Authenticated: true,
		Username:      claims.Sub,
		ExpiresAt:     time.Unix(claims.Exp, 0).UTC(),
	})
}

func (s *Server) handleAuthChangePassword(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req authChangePasswordRequest
	if err := decodeAuthJSONBodyWithDeadline(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := validatePasswordStrength(req.NewPassword); err != nil {
		writeAPIError(w, http.StatusBadRequest, "new password must be at least 8 characters")
		return
	}

	// R-14: Reuse login rate limiter on password change to throttle brute-force
	// guesses against current_password and Argon2id CPU/memory exhaustion.
	ip := s.auth.clientIP(r)
	if allowed, retryAfter := s.auth.limiter.reserve(ip, s.now()); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeAPIJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "too many authentication attempts, please try again later",
			"retry_after_seconds": retryAfter,
		})
		return
	}
	outcome := loginOutcomeNeutral
	defer func() {
		switch outcome {
		case loginOutcomeFailure:
			s.auth.limiter.commitFailure(ip, s.now())
		case loginOutcomeSuccess:
			s.auth.limiter.releaseSuccess(ip)
		default:
			s.auth.limiter.releaseNeutral(ip, s.now())
		}
	}()

	s.auth.passwordMu.Lock()
	defer s.auth.passwordMu.Unlock()

	storedHash, err := s.auth.getPasswordHash(r.Context())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusConflict, "admin password is not initialized")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to verify current password")
		return
	}

	releaseVerify, err := s.auth.acquireArgon2Slot(r.Context())
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "authentication service busy, please retry")
		return
	}
	ok, err := s.auth.verifyPassword(req.CurrentPassword, storedHash)
	releaseVerify()
	if err != nil || !ok {
		outcome = loginOutcomeFailure
		writeAPIError(w, http.StatusBadRequest, "current password is incorrect")
		return
	}

	releaseHash, err := s.auth.acquireArgon2Slot(r.Context())
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "authentication service busy, please retry")
		return
	}
	newHash, err := store.HashPassword(req.NewPassword)
	releaseHash()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to hash new password")
		return
	}
	// R-15: Persist new password_hash and bumped token_epoch atomically in one SQLite transaction.
	if _, err := s.auth.savePasswordHashAndBumpEpoch(r.Context(), newHash); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to update password and rotate session tokens")
		return
	}

	token, exp, err := s.auth.issueToken()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to issue new token")
		return
	}
	outcome = loginOutcomeSuccess
	s.auth.setAuthCookie(w, token, exp)
	writeAPIJSON(w, http.StatusOK, AuthTokenResponse{
		Token:     token,
		ExpiresAt: exp,
		User:      AuthUserDTO{Username: adminUsername},
	})
}
