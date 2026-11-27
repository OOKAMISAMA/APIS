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
	"math"
	"net"
	"net/http"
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
	defaultJWTTTL             = 24 * time.Hour
	defaultLoginRateMax       = 5
	defaultLoginRateWindow    = 1 * time.Minute
)

var (
	errInvalidToken = errors.New("api: invalid token")
	errExpiredToken = errors.New("api: token expired")
	errRevokedToken = errors.New("api: token revoked")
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

type loginRateLimiter struct {
	mu       sync.Mutex
	maxFails int
	window   time.Duration
	attempts map[string][]time.Time
}

func newLoginRateLimiter(maxFails int, window time.Duration) *loginRateLimiter {
	if maxFails <= 0 {
		maxFails = defaultLoginRateMax
	}
	if window <= 0 {
		window = defaultLoginRateWindow
	}
	return &loginRateLimiter{
		maxFails: maxFails,
		window:   window,
		attempts: make(map[string][]time.Time),
	}
}

// allow checks whether ip is currently allowed to attempt login.
// If blocked, returns (false, retryAfterSeconds).
func (l *loginRateLimiter) allow(ip string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	list := l.pruneLocked(ip, cutoff)
	if len(list) < l.maxFails {
		return true, 0
	}

	oldest := list[0]
	retryDur := oldest.Add(l.window).Sub(now)
	retrySec := int(math.Ceil(retryDur.Seconds()))
	if retrySec < 1 {
		retrySec = 1
	}
	return false, retrySec
}

func (l *loginRateLimiter) recordFailure(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	list := l.pruneLocked(ip, cutoff)
	l.attempts[ip] = append(list, now)
}

func (l *loginRateLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.attempts, ip)
	l.mu.Unlock()
}

func (l *loginRateLimiter) pruneLocked(ip string, cutoff time.Time) []time.Time {
	list := l.attempts[ip]
	if len(list) == 0 {
		return nil
	}
	idx := 0
	for idx < len(list) && !list[idx].After(cutoff) {
		idx++
	}
	if idx == len(list) {
		delete(l.attempts, ip)
		return nil
	}
	if idx > 0 {
		trimmed := make([]time.Time, len(list)-idx)
		copy(trimmed, list[idx:])
		l.attempts[ip] = trimmed
		return trimmed
	}
	return list
}

type authManager struct {
	store        store.Store
	jwtSecret    []byte
	jwtTTL       time.Duration
	cookieSecure bool
	trustProxy   bool
	nowFn        func() time.Time
	limiter      *loginRateLimiter

	mu         sync.RWMutex
	tokenEpoch int64
	revokedJTI map[string]time.Time // jti -> expiresAt

	// passwordMu serializes admin password initialization and changes.
	passwordMu sync.Mutex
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

	am := &authManager{
		store:        st,
		jwtSecret:    secret,
		jwtTTL:       ttl,
		cookieSecure: cfg.CookieSecure,
		trustProxy:   cfg.TrustProxyHeaders,
		nowFn:        nowFn,
		limiter:      newLoginRateLimiter(cfg.LoginRateLimitMax, cfg.LoginRateLimitWindow),
		tokenEpoch:   1,
		revokedJTI:   make(map[string]time.Time),
	}

	initCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if epoch, err := am.loadTokenEpoch(initCtx); err == nil && epoch > 0 {
		am.tokenEpoch = epoch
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

func (a *authManager) issueToken() (string, time.Time, error) {
	jti, err := randomHex(16)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("generate jti: %w", err)
	}
	now := a.nowFn().UTC()
	exp := now.Add(a.jwtTTL)

	a.mu.RLock()
	epoch := a.tokenEpoch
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

func (a *authManager) revokeJTI(jti string, expUnix int64) {
	if jti == "" {
		return
	}
	now := a.nowFn().UTC()
	exp := time.Unix(expUnix, 0).UTC()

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
}

func (a *authManager) extractTokenFromRequest(r *http.Request) (string, bool) {
	if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); authHdr != "" {
		if len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ") {
			return strings.TrimSpace(authHdr[7:]), true
		}
		// Explicit non-Bearer Authorization header should not silently fall back to cookie.
		return "", true
	}
	if c, err := r.Cookie(authCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value), true
	}
	return "", false
}

func (a *authManager) authenticateRequest(r *http.Request) (*jwtClaims, bool) {
	tok, present := a.extractTokenFromRequest(r)
	if !present || tok == "" {
		return nil, false
	}
	claims, err := a.verifyToken(tok)
	if err != nil {
		return nil, false
	}
	return claims, true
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

func (a *authManager) clientIP(r *http.Request) string {
	if a.trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if first, _, ok := strings.Cut(xff, ","); ok {
				if ip := strings.TrimSpace(first); ip != "" {
					return ip
				}
			} else {
				return xff
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return strings.TrimSpace(r.RemoteAddr)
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		claims, ok := a.authenticateRequest(r)
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized")
			return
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

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	ip := s.auth.clientIP(r)
	now := s.now()
	if allowed, retryAfter := s.auth.limiter.allow(ip, now); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeAPIJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "too many login attempts, please try again later",
			"retry_after_seconds": retryAfter,
		})
		return
	}

	var req authLoginRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	storedHash, err := s.auth.getPasswordHash(r.Context())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusConflict, "admin password is not initialized")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to verify credentials")
		return
	}

	if u := strings.TrimSpace(req.Username); u != "" && u != adminUsername {
		s.auth.limiter.recordFailure(ip, now)
		writeAPIError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	ok, err := store.VerifyPassword(req.Password, storedHash)
	if err != nil || !ok {
		s.auth.limiter.recordFailure(ip, now)
		writeAPIError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	s.auth.limiter.reset(ip)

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

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if claims, ok := claimsFromContext(r.Context()); ok {
		s.auth.revokeJTI(claims.JTI, claims.Exp)
	}
	s.auth.clearAuthCookie(w)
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
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := validatePasswordStrength(req.NewPassword); err != nil {
		writeAPIError(w, http.StatusBadRequest, "new password must be at least 8 characters")
		return
	}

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

	ok, err := store.VerifyPassword(req.CurrentPassword, storedHash)
	if err != nil || !ok {
		writeAPIError(w, http.StatusBadRequest, "current password is incorrect")
		return
	}

	newHash, err := store.HashPassword(req.NewPassword)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to hash new password")
		return
	}
	if err := s.auth.savePasswordHash(r.Context(), newHash); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to update password")
		return
	}
	if _, err := s.auth.bumpTokenEpoch(r.Context()); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to rotate session tokens")
		return
	}

	token, exp, err := s.auth.issueToken()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to issue new token")
		return
	}
	s.auth.setAuthCookie(w, token, exp)
	writeAPIJSON(w, http.StatusOK, AuthTokenResponse{
		Token:     token,
		ExpiresAt: exp,
		User:      AuthUserDTO{Username: adminUsername},
	})
}
