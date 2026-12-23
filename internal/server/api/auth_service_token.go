package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	serviceTokenPrefix      = "apis_st_"
	serviceTokenRandomBytes = 32
	serviceTokenPrefixLen   = 14

	defaultServiceTokenRateCapacity  = 30
	defaultServiceTokenRateWindow    = 1 * time.Minute
	defaultServiceTokenLockout       = 5 * time.Minute
	defaultServiceTokenMaxBuckets    = 10000
	defaultServiceTokenBucketIdleTTL = 10 * time.Minute

	defaultServiceTokenTouchInterval = 60 * time.Second
	defaultServiceTokenTouchTimeout  = 3 * time.Second
	defaultServiceTokenTouchIdleTTL  = 10 * time.Minute

	errCodeServiceTokenForbiddenOnAdminRoute  = "SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE"
	errCodeWebSessionForbiddenOnExternalRoute = "WEB_SESSION_FORBIDDEN_ON_EXTERNAL_ROUTE"
	errCodeServiceTokenRequired               = "SERVICE_TOKEN_REQUIRED"
	errCodeInvalidServiceToken                = "INVALID_SERVICE_TOKEN"
	errCodeServiceTokenRevoked                = "SERVICE_TOKEN_REVOKED"
	errCodeServiceTokenExpired                = "SERVICE_TOKEN_EXPIRED"
	errCodeServiceTokenCIDRDenied             = "SERVICE_TOKEN_CIDR_DENIED"
	errCodeServiceTokenRateLimited            = "SERVICE_TOKEN_RATE_LIMITED"
	errCodeMultipleAuthorizationHeaders       = "MULTIPLE_AUTHORIZATION_HEADERS"
	errCodeInvalidRequestPath                 = "INVALID_REQUEST_PATH"
)

type serviceTokenContextKey struct{}
type serviceTokenClientIPContextKey struct{}

// ServiceTokenFromContext returns the authenticated Agent Service Token attached
// by the external Agent domain authentication middleware.
func ServiceTokenFromContext(ctx context.Context) (*store.ServiceToken, bool) {
	tok, ok := ctx.Value(serviceTokenContextKey{}).(*store.ServiceToken)
	return tok, ok && tok != nil
}

// ServiceTokenClientIPFromContext returns the resolved client IP attached by
// the external Agent domain authentication middleware.
func ServiceTokenClientIPFromContext(ctx context.Context) string {
	ip, _ := ctx.Value(serviceTokenClientIPContextKey{}).(string)
	return ip
}

func generateServiceTokenRaw() (rawToken, tokenPrefix, tokenHash string, err error) {
	buf := make([]byte, serviceTokenRandomBytes)
	if _, err = io.ReadFull(rand.Reader, buf); err != nil {
		return "", "", "", fmt.Errorf("generate service token random bytes: %w", err)
	}
	rawToken = serviceTokenPrefix + base64.RawURLEncoding.EncodeToString(buf)
	tokenPrefix = rawToken[:serviceTokenPrefixLen]
	tokenHash = store.HashServiceToken(rawToken)
	return rawToken, tokenPrefix, tokenHash, nil
}

// isAPIV1Target reports whether u targets /api/v1 either directly or after path cleaning.
func isAPIV1Target(u *url.URL) bool {
	if u == nil {
		return false
	}
	p := u.Path
	if p == "/api/v1" || strings.HasPrefix(p, "/api/v1/") {
		return true
	}
	cleaned := path.Clean(p)
	if cleaned == "/api/v1" || strings.HasPrefix(cleaned, "/api/v1/") {
		return true
	}
	if rp := u.RawPath; rp != "" {
		if rp == "/api/v1" || strings.HasPrefix(rp, "/api/v1/") {
			return true
		}
	}
	return false
}

// hasMalformedAPIPath rejects path confusion attacks such as repeated slashes ("//")
// or ".." path traversal segments in either decoded Path or RawPath.
func hasMalformedAPIPath(u *url.URL) bool {
	if u == nil {
		return true
	}
	if checkMalformedPathString(u.Path) {
		return true
	}
	if u.RawPath != "" && checkMalformedPathString(u.RawPath) {
		return true
	}
	return false
}

func checkMalformedPathString(p string) bool {
	if strings.Contains(p, "//") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
		if strings.ContainsRune(seg, '%') {
			if unescaped, err := url.PathUnescape(seg); err == nil {
				if unescaped == ".." || strings.Contains(unescaped, "/") || strings.Contains(unescaped, "\\") {
					return true
				}
			}
		}
	}
	return false
}

// canonicalAPIPath returns the cleaned path for route-domain classification.
func canonicalAPIPath(u *url.URL) string {
	if u == nil {
		return ""
	}
	p := u.Path
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		return cleaned + "/"
	}
	return cleaned
}

// isExternalAgentAPIPath reports whether canonicalPath belongs strictly to the
// External Agent Domain (/api/v1/mcp and /api/v1/external/*).
// Note: /api/v1/external-approvals* has a hyphen, not a slash, so it stays in the Web Admin Domain.
func isExternalAgentAPIPath(canonicalPath string) bool {
	return canonicalPath == "/api/v1/mcp" ||
		strings.HasPrefix(canonicalPath, "/api/v1/mcp/") ||
		strings.HasPrefix(canonicalPath, "/api/v1/external/")
}

// parseAuthorizationHeader extracts a single Authorization header and checks for
// duplicate Authorization headers (which must be rejected to prevent header smuggling).
func parseAuthorizationHeader(r *http.Request) (token string, present bool, isBearer bool, multiple bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) == 0 {
		return "", false, false, false
	}
	if len(vals) > 1 {
		return "", true, false, true
	}
	raw := strings.TrimSpace(vals[0])
	if raw == "" {
		return "", false, false, false
	}
	if len(raw) > 6 && strings.EqualFold(raw[:6], "bearer") && (raw[6] == ' ' || raw[6] == '\t') {
		tok := strings.TrimSpace(raw[7:])
		return tok, true, true, false
	}
	return "", true, false, false
}

// isServiceTokenBearer reports whether the request carries an Authorization: Bearer
// credential with the apis_st_ prefix (case-insensitive scheme and prefix detection after TrimSpace).
func isServiceTokenBearer(r *http.Request) bool {
	tok, present, isBearer, multiple := parseAuthorizationHeader(r)
	if multiple || !present || !isBearer || tok == "" {
		return false
	}
	return len(tok) >= len(serviceTokenPrefix) &&
		strings.EqualFold(tok[:len(serviceTokenPrefix)], serviceTokenPrefix)
}

func clientIPMatchesAllowedCIDRs(clientIP string, allowedCIDRs string) bool {
	trimmedList := strings.TrimSpace(allowedCIDRs)
	if trimmedList == "" {
		return true
	}
	clientAddr, ok := parseClientAddr(clientIP)
	if !ok {
		return false
	}
	clientAddr = clientAddr.Unmap()

	for _, entry := range strings.Split(trimmedList, ",") {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(trimmed)
		if err != nil {
			// Fail-closed on corrupted persisted CIDR entry.
			return false
		}
		if normalizePrefix(prefix).Contains(clientAddr) {
			return true
		}
	}
	return false
}

type serviceTokenBucket struct {
	tokens      float64
	lastRefill  time.Time
	lockedUntil time.Time
	lastSeen    time.Time
}

type serviceTokenRateLimiter struct {
	mu           sync.Mutex
	capacity     float64
	refillPerSec float64
	lockout      time.Duration
	idleTTL      time.Duration
	maxBuckets   int
	lastSweep    time.Time
	buckets      map[string]*serviceTokenBucket
}

func newServiceTokenRateLimiter(capacity int, window, lockout time.Duration) *serviceTokenRateLimiter {
	if capacity <= 0 {
		capacity = defaultServiceTokenRateCapacity
	}
	if window <= 0 {
		window = defaultServiceTokenRateWindow
	}
	if lockout <= 0 {
		lockout = defaultServiceTokenLockout
	}
	return &serviceTokenRateLimiter{
		capacity:     float64(capacity),
		refillPerSec: float64(capacity) / window.Seconds(),
		lockout:      lockout,
		idleTTL:      defaultServiceTokenBucketIdleTTL,
		maxBuckets:   defaultServiceTokenMaxBuckets,
		buckets:      make(map[string]*serviceTokenBucket),
	}
}

func (l *serviceTokenRateLimiter) isLocked(ip string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[ip]
	if b == nil {
		return false, 0
	}
	if !b.lockedUntil.IsZero() {
		if now.Before(b.lockedUntil) {
			retrySec := int(math.Ceil(b.lockedUntil.Sub(now).Seconds()))
			if retrySec < 1 {
				retrySec = 1
			}
			return true, retrySec
		}
		// Lockout window elapsed; reset bucket to full capacity.
		b.lockedUntil = time.Time{}
		b.tokens = l.capacity
		b.lastRefill = now
	}
	return false, 0
}

func (l *serviceTokenRateLimiter) recordFailure(ip string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) > 0 && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.idleTTL || len(l.buckets) >= l.maxBuckets) {
		l.sweepLocked(now)
	}

	b := l.buckets[ip]
	if b == nil {
		if len(l.buckets) >= l.maxBuckets {
			l.sweepLocked(now)
			if len(l.buckets) >= l.maxBuckets {
				l.evictOldestLocked()
			}
		}
		b = &serviceTokenBucket{
			tokens:     l.capacity,
			lastRefill: now,
			lastSeen:   now,
		}
		l.buckets[ip] = b
	} else if !b.lockedUntil.IsZero() && !now.Before(b.lockedUntil) {
		b.lockedUntil = time.Time{}
		b.tokens = l.capacity
		b.lastRefill = now
	}

	if elapsed := now.Sub(b.lastRefill); elapsed > 0 {
		b.tokens = math.Min(l.capacity, b.tokens+elapsed.Seconds()*l.refillPerSec)
		b.lastRefill = now
	}

	b.tokens -= 1.0
	b.lastSeen = now
	if b.tokens <= 0 {
		b.tokens = 0
		b.lockedUntil = now.Add(l.lockout)
		retrySec := int(math.Ceil(l.lockout.Seconds()))
		if retrySec < 1 {
			retrySec = 1
		}
		return true, retrySec
	}
	return false, 0
}

func (l *serviceTokenRateLimiter) sweep(now time.Time) {
	l.mu.Lock()
	l.sweepLocked(now)
	l.mu.Unlock()
}

func (l *serviceTokenRateLimiter) bucketCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (l *serviceTokenRateLimiter) sweepLocked(now time.Time) {
	for ip, b := range l.buckets {
		if !b.lockedUntil.IsZero() && now.Before(b.lockedUntil) {
			continue
		}
		if now.Sub(b.lastSeen) >= l.idleTTL {
			delete(l.buckets, ip)
		}
	}
	l.lastSweep = now
}

func (l *serviceTokenRateLimiter) evictOldestLocked() {
	var (
		victimIP   string
		victimTime time.Time
		found      bool
	)
	for ip, b := range l.buckets {
		if !found || b.lastSeen.Before(victimTime) {
			victimIP = ip
			victimTime = b.lastSeen
			found = true
		}
	}
	if found {
		delete(l.buckets, victimIP)
	}
}

type serviceTokenAuth struct {
	store         store.Store
	auth          *authManager
	nowFn         func() time.Time
	limiter       *serviceTokenRateLimiter
	touchInterval time.Duration
	touchIdleTTL  time.Duration

	stopCtx    context.Context
	stopCancel context.CancelFunc

	touchMu     sync.Mutex
	closing     bool
	lastTouched map[string]time.Time
	wg          sync.WaitGroup
}

func newServiceTokenAuth(st store.Store, am *authManager, cfg ServerConfig, nowFn func() time.Time) *serviceTokenAuth {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	return &serviceTokenAuth{
		store:         st,
		auth:          am,
		nowFn:         nowFn,
		limiter:       newServiceTokenRateLimiter(cfg.ServiceTokenRateLimitMax, cfg.ServiceTokenRateLimitWindow, cfg.ServiceTokenRateLimitLockout),
		touchInterval: defaultServiceTokenTouchInterval,
		touchIdleTTL:  defaultServiceTokenTouchIdleTTL,
		stopCtx:       stopCtx,
		stopCancel:    stopCancel,
		lastTouched:   make(map[string]time.Time),
	}
}

func (s *serviceTokenAuth) sweep(now time.Time) {
	s.limiter.sweep(now)

	s.touchMu.Lock()
	for id, ts := range s.lastTouched {
		if now.Sub(ts) >= s.touchIdleTTL {
			delete(s.lastTouched, id)
		}
	}
	s.touchMu.Unlock()
}

func (s *serviceTokenAuth) close() {
	s.touchMu.Lock()
	s.closing = true
	s.touchMu.Unlock()

	s.stopCancel()
	s.wg.Wait()
}

func (s *serviceTokenAuth) touchAsync(tokenID string, usedAt time.Time, ip string) {
	if s.store == nil || s.store.ServiceTokens() == nil {
		return
	}

	s.touchMu.Lock()
	if s.closing {
		s.touchMu.Unlock()
		return
	}
	if prev, ok := s.lastTouched[tokenID]; ok && usedAt.Sub(prev) <= s.touchInterval {
		s.touchMu.Unlock()
		return
	}
	s.lastTouched[tokenID] = usedAt
	s.wg.Add(1)
	s.touchMu.Unlock()

	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.stopCtx, defaultServiceTokenTouchTimeout)
		defer cancel()
		if err := s.store.ServiceTokens().TouchLastUsed(ctx, tokenID, usedAt, ip); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("failed to update service token last_used", "token_id", tokenID, "err", err)
		}
	}()
}

func (s *serviceTokenAuth) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")

		if hasMalformedAPIPath(r.URL) {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeInvalidRequestPath, "invalid request path")
			return
		}
		if !isSafeHTTPMethod(r.Method) && isDisallowedSimpleMIMEForJSON(r) {
			s.auth.writeMutationCSRFError(w, r, errInvalidContentType)
			return
		}

		clientIP := s.auth.clientIP(r)
		now := s.nowFn().UTC()

		if locked, retryAfter := s.limiter.isLocked(clientIP, now); locked {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeAPIJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "too many invalid service token attempts, please try again later",
				"code":                errCodeServiceTokenRateLimited,
				"retry_after_seconds": retryAfter,
			})
			return
		}

		rawToken, present, isBearer, multiple := parseAuthorizationHeader(r)
		if multiple {
			s.limiter.recordFailure(clientIP, now)
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeMultipleAuthorizationHeaders, "multiple Authorization headers are not allowed")
			return
		}
		if !present {
			if c, err := r.Cookie(authCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
				writeAPIErrorCode(w, http.StatusForbidden, errCodeWebSessionForbiddenOnExternalRoute, "web session authentication is forbidden on external agent routes")
				return
			}
			writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRequired, "service token authentication is required")
			return
		}
		if !isBearer || rawToken == "" {
			s.limiter.recordFailure(clientIP, now)
			writeAPIErrorCode(w, http.StatusUnauthorized, errCodeInvalidServiceToken, "invalid service token")
			return
		}

		if !strings.HasPrefix(rawToken, serviceTokenPrefix) {
			s.limiter.recordFailure(clientIP, now)
			if isLikelyAdminJWT(rawToken, s.auth) {
				writeAPIErrorCode(w, http.StatusForbidden, errCodeWebSessionForbiddenOnExternalRoute, "web session authentication is forbidden on external agent routes")
				return
			}
			writeAPIErrorCode(w, http.StatusUnauthorized, errCodeInvalidServiceToken, "invalid service token")
			return
		}

		computedHash := store.HashServiceToken(rawToken)
		tok, err := s.store.ServiceTokens().GetByHash(r.Context(), computedHash)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				s.limiter.recordFailure(clientIP, now)
				writeAPIErrorCode(w, http.StatusUnauthorized, errCodeInvalidServiceToken, "invalid service token")
				return
			}
			slog.Error("lookup service token by hash failed", "err", err)
			writeAPIErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to authenticate service token")
			return
		}

		if !store.VerifyServiceTokenHash(computedHash, tok.TokenHash) {
			s.limiter.recordFailure(clientIP, now)
			writeAPIErrorCode(w, http.StatusUnauthorized, errCodeInvalidServiceToken, "invalid service token")
			return
		}

		if tok.RevokedAt != nil {
			s.limiter.recordFailure(clientIP, now)
			writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenRevoked, "service token has been revoked")
			return
		}
		if !tok.ExpiresAt.After(now) {
			s.limiter.recordFailure(clientIP, now)
			writeAPIErrorCode(w, http.StatusUnauthorized, errCodeServiceTokenExpired, "service token has expired")
			return
		}

		if !clientIPMatchesAllowedCIDRs(clientIP, tok.AllowedCIDRs) {
			s.limiter.recordFailure(clientIP, now)
			slog.Warn("blocked service token request from disallowed CIDR",
				"audit_event", "service_token_cidr_denied",
				"token_id", tok.ID,
				"token_prefix", tok.TokenPrefix,
				"actor_label", tok.ActorLabel,
				"client_ip", clientIP,
				"path", r.URL.Path,
			)
			writeAPIErrorCode(w, http.StatusForbidden, errCodeServiceTokenCIDRDenied, "client ip is not allowed for this service token")
			return
		}

		s.touchAsync(tok.ID, now, clientIP)

		ctx := context.WithValue(r.Context(), serviceTokenContextKey{}, tok)
		ctx = context.WithValue(ctx, serviceTokenClientIPContextKey{}, clientIP)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isLikelyAdminJWT(raw string, am *authManager) bool {
	if am != nil {
		if _, err := am.verifyToken(raw); err == nil {
			return true
		}
	}
	parts := strings.Split(raw, ".")
	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
}
