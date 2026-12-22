package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch3_SEC11_ConcurrentLoginCannotBypassRateLimit(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	srv, err := NewServer(ServerConfig{
		Store:                st,
		LoginRateLimitMax:    5,
		LoginRateLimitWindow: time.Minute,
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	if err := srv.auth.savePasswordHash(context.Background(), "dummy-argon2-hash"); err != nil {
		t.Fatalf("seed dummy hash: %v", err)
	}
	// Simulate Argon2 latency without allocating 5x64MiB concurrently under Windows TSan.
	srv.auth.verifyPasswordFn = func(pw, _ string) (bool, error) {
		time.Sleep(25 * time.Millisecond)
		return pw == "StrongPassword!2026", nil
	}
	handler := srv.Handler()

	const total = 15
	var (
		wg        sync.WaitGroup
		startCh   = make(chan struct{})
		got401    atomic.Int32
		got429    atomic.Int32
		gotOther  atomic.Int32
	)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			body := []byte(`{"username":"admin","password":"wrong-password"}`)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
			req.RemoteAddr = "203.0.113.10:50000"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusUnauthorized:
				got401.Add(1)
			case http.StatusTooManyRequests:
				got429.Add(1)
			default:
				gotOther.Add(1)
			}
		}()
	}
	close(startCh)
	wg.Wait()

	if gotOther.Load() != 0 {
		t.Fatalf("unexpected HTTP status count=%d (401=%d, 429=%d)", gotOther.Load(), got401.Load(), got429.Load())
	}
	if got401.Load() > 5 {
		t.Fatalf("SECURITY FAILURE (SEC-11): concurrent burst bypassed maxFails=5: got %d 401s and %d 429s", got401.Load(), got429.Load())
	}
	if got429.Load() < total-5 {
		t.Fatalf("expected at least %d 429 responses, got %d (401=%d)", total-5, got429.Load(), got401.Load())
	}
}

func TestBatch3_SEC11_EmptyTrustedProxyCIDRsFailClosed(t *testing.T) {
	am := newTestAuthManagerForIP(t, ServerConfig{
		TrustProxyHeaders: true,
		TrustedProxyCIDRs: nil,
	})

	for _, peer := range []string{"127.0.0.1:43210", "192.168.1.50:43210", "10.0.0.8:43210", "172.18.0.2:43210"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-Forwarded-For", "198.51.100.77")
		req.Header.Set("X-Real-IP", "198.51.100.78")

		got := am.clientIP(req)
		want, _ := parseClientAddr(peer)
		if got != want.String() {
			t.Fatalf("SECURITY FAILURE (SEC-11): empty TrustedProxyCIDRs trusted peer %s and returned %q instead of %q", peer, got, want.String())
		}
	}
}

func TestBatch3_SEC11_ExplicitProxyDoesNotTrustArbitraryPrivateXFFHop(t *testing.T) {
	am := newTestAuthManagerForIP(t, ServerConfig{
		TrustProxyHeaders: true,
		TrustedProxyCIDRs: []string{"127.0.0.1/32"},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	// Spoofed leftmost public IP + real LAN client IP appended by local reverse proxy.
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 192.168.1.50")

	if got := am.clientIP(req); got != "192.168.1.50" {
		t.Fatalf("expected real LAN client IP 192.168.1.50 (not spoofed 1.2.3.4), got %q", got)
	}
}

func TestBatch3_SEC12_PasswordChangeInvalidatesConcurrentOldLogin(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	srv, err := NewServer(ServerConfig{
		Store:                st,
		InitialAdminPassword: "OldPassword!2026",
		MasterKey:            bytes.Repeat([]byte{0x55}, 32),
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	// Bound concurrent Argon2 memory in test while preserving the exact race window.
	srv.auth.verifyPasswordFn = func(pw, encodedHash string) (bool, error) {
		time.Sleep(20 * time.Millisecond)
		return store.VerifyPassword(pw, encodedHash)
	}
	srv.auth.argon2Sem = make(chan struct{}, 2)
	handler := srv.Handler()

	// Get a valid token first so we can call /auth/password.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"admin","password":"OldPassword!2026"}`)))
	loginReq.RemoteAddr = "127.0.0.1:40001"
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("initial login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var initResp AuthTokenResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}

	// Simulate an attacker verifying the old password in parallel with password change.
	// Use hook-free deterministic check: capture epoch before bump, bump epoch, then verify issuing with stale epoch fails.
	// Also test real concurrent race via HTTP handler.
	const attackers = 4
	var (
		wg          sync.WaitGroup
		startCh     = make(chan struct{})
		issuedToks  = make(chan string, attackers)
		changeReady = make(chan struct{})
	)
	for i := 0; i < attackers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"admin","password":"OldPassword!2026"}`)))
			req.RemoteAddr = "198.51.100." + string(rune('1'+idx)) + ":40000"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				var r AuthTokenResponse
				if json.Unmarshal(rec.Body.Bytes(), &r) == nil && r.Token != "" {
					issuedToks <- r.Token
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(changeReady)
		<-startCh
		body := []byte(`{"current_password":"OldPassword!2026","new_password":"NewPassword!2026"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+initResp.Token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("password change failed: %d %s", rec.Code, rec.Body.String())
		}
	}()
	<-changeReady
	close(startCh)
	wg.Wait()
	close(issuedToks)

	// Any token issued from an old-password login MUST NOT be valid after password change completes!
	for tok := range issuedToks {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("SECURITY FAILURE (SEC-12): old-password login racing with password change yielded a token STILL valid after password change")
		}
	}
}

func TestBatch3_SEC17_RevokedJTIPersistsAcrossServerRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "apis.db")
	masterKey := bytes.Repeat([]byte{0x77}, 32)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	st1, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open sqlite #1: %v", err)
	}
	srv1, err := NewServer(ServerConfig{
		Store:                st1,
		InitialAdminPassword: "StrongPassword!2026",
		MasterKey:            masterKey,
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		_ = st1.Close()
		t.Fatalf("NewServer #1: %v", err)
	}
	h1 := srv1.Handler()

	// 1. Login
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"admin","password":"StrongPassword!2026"}`)))
	loginReq.RemoteAddr = "127.0.0.1:41000"
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	h1.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var tokResp AuthTokenResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode login: %v", err)
	}

	// 2. Logout
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+tokResp.Token)
	logoutRec := httptest.NewRecorder()
	h1.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout failed: %d %s", logoutRec.Code, logoutRec.Body.String())
	}

	// Shutdown server #1 and SQLite #1
	_ = srv1.Close()
	_ = st1.Close()

	// 3. Restart server #2 on same SQLite DB & MasterKey
	st2, err := store.OpenSQLite(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open sqlite #2: %v", err)
	}
	defer st2.Close()
	srv2, err := NewServer(ServerConfig{
		Store:     st2,
		MasterKey: masterKey,
		Now:       func() time.Time { return now.Add(5 * time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewServer #2: %v", err)
	}
	defer srv2.Close()
	h2 := srv2.Handler()

	// 4. Logged-out JWT MUST remain rejected after restart
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+tokResp.Token)
	meRec := httptest.NewRecorder()
	h2.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY FAILURE (SEC-17): logged-out JWT resurrected after restart! got HTTP %d, want 401", meRec.Code)
	}
}

func TestBatch3_SEC12_DeterministicEpochChangeDuringVerifyRejectsLogin(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	srv, err := NewServer(ServerConfig{
		Store:                st,
		InitialAdminPassword: "OldPassword!2026",
		MasterKey:            bytes.Repeat([]byte{0x66}, 32),
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	enteredVerify := make(chan struct{})
	resumeVerify := make(chan struct{})
	origVerify := srv.auth.verifyPasswordFn
	var hooked atomic.Bool
	srv.auth.verifyPasswordFn = func(pw, encodedHash string) (bool, error) {
		if hooked.CompareAndSwap(false, true) {
			close(enteredVerify)
			<-resumeVerify
		}
		return origVerify(pw, encodedHash)
	}

	handler := srv.Handler()
	loginDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"admin","password":"OldPassword!2026"}`)))
		req.RemoteAddr = "203.0.113.55:41234"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		loginDone <- rec
	}()

	// Wait until old-password login has snapshotted epoch=1 & oldHash and entered VerifyPassword.
	<-enteredVerify

	// Simulate concurrent password change updating hash and bumping tokenEpoch to 2.
	srv.auth.passwordMu.Lock()
	newHash, err := store.HashPassword("NewPassword!2026")
	if err != nil {
		srv.auth.passwordMu.Unlock()
		t.Fatalf("hash new password: %v", err)
	}
	if err := srv.auth.savePasswordHash(context.Background(), newHash); err != nil {
		srv.auth.passwordMu.Unlock()
		t.Fatalf("save new password: %v", err)
	}
	if _, err := srv.auth.bumpTokenEpoch(context.Background()); err != nil {
		srv.auth.passwordMu.Unlock()
		t.Fatalf("bump token epoch: %v", err)
	}
	srv.auth.passwordMu.Unlock()

	close(resumeVerify)
	rec := <-loginDone
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY FAILURE (SEC-12): stale-epoch login succeeded with HTTP %d (%s); want 401", rec.Code, rec.Body.String())
	}
}

func TestBatch3_SEC11_RateLimiterMapCapAndTTLSweep(t *testing.T) {
	limiter := newLoginRateLimiter(5, time.Minute)
	limiter.maxBuckets = 32
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	for i := 0; i < 100; i++ {
		ip := "198.51.100." + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
		ok, _ := limiter.reserve(ip, base.Add(time.Duration(i)*time.Millisecond))
		if !ok {
			t.Fatalf("unexpected rejection at i=%d", i)
		}
		limiter.commitFailure(ip, base.Add(time.Duration(i)*time.Millisecond))
	}
	if got := limiter.bucketCount(); got > 32 {
		t.Fatalf("SECURITY FAILURE (SEC-11): limiter buckets grew unbounded to %d (cap=32)", got)
	}

	// After window elapses, sweep clears all expired buckets.
	limiter.sweep(base.Add(2 * time.Minute))
	if got := limiter.bucketCount(); got != 0 {
		t.Fatalf("expected 0 buckets after TTL sweep, got %d", got)
	}
}

func TestBatch3_SEC11_Argon2ConcurrencyBounded(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	srv, err := NewServer(ServerConfig{
		Store:                        st,
		MaxPasswordVerifyConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	if err := srv.auth.savePasswordHash(context.Background(), "dummy-argon2-hash"); err != nil {
		t.Fatalf("seed dummy hash: %v", err)
	}

	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
	)
	srv.auth.verifyPasswordFn = func(pw, encodedHash string) (bool, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		inFlight.Add(-1)
		return false, nil
	}

	handler := srv.Handler()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"admin","password":"wrong"}`)))
			req.RemoteAddr = "203.0.113." + string(rune('1'+idx)) + ":40000"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
		}(i)
	}
	wg.Wait()

	if got := maxSeen.Load(); got > 2 {
		t.Fatalf("SECURITY FAILURE (SEC-11): Argon2 concurrent verifications reached %d (cap=2)", got)
	}
}

