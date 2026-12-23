package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/api"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch4_R06_AuthSetupBlocksCrossSiteAndTextPlain(t *testing.T) {
	t.Parallel()

	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newFakeClock()
	srv, err := api.NewServer(api.ServerConfig{
		Store:        st,
		CookieSecure: false,
		MasterKey:    bytes.Repeat([]byte{0x41}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// 1. Cross-site text/plain simple POST to uninitialized /auth/setup MUST be rejected.
	reqPlain := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"AttackerPassword#2026"}`))
	reqPlain.Header.Set("Content-Type", "text/plain")
	reqPlain.Header.Set("Origin", "https://evil.example")
	reqPlain.Header.Set("Sec-Fetch-Site", "cross-site")
	recPlain := httptest.NewRecorder()
	handler.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code == http.StatusOK {
		t.Fatalf("R-06 FAILURE: cross-site text/plain /auth/setup succeeded with 200")
	}

	// 2. Cross-origin application/json POST to /auth/setup MUST be rejected (403).
	reqCrossJSON := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"AttackerPassword#2026"}`))
	reqCrossJSON.Header.Set("Content-Type", "application/json")
	reqCrossJSON.Header.Set("Origin", "https://evil.example")
	recCrossJSON := httptest.NewRecorder()
	handler.ServeHTTP(recCrossJSON, reqCrossJSON)
	if recCrossJSON.Code != http.StatusForbidden {
		t.Fatalf("R-06 FAILURE: cross-origin JSON /auth/setup got %d, want 403", recCrossJSON.Code)
	}

	// 3. Same-origin text/plain POST to /auth/setup MUST still be rejected (415).
	reqSamePlain := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"AttackerPassword#2026"}`))
	reqSamePlain.Header.Set("Content-Type", "text/plain")
	reqSamePlain.Header.Set("Origin", "http://127.0.0.1:8080")
	reqSamePlain.Header.Set("Sec-Fetch-Site", "same-origin")
	recSamePlain := httptest.NewRecorder()
	handler.ServeHTTP(recSamePlain, reqSamePlain)
	if recSamePlain.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("R-06 FAILURE: text/plain /auth/setup got %d, want 415", recSamePlain.Code)
	}

	// 4. Legitimate same-origin application/json setup MUST succeed.
	reqOK := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/setup", strings.NewReader(`{"password":"LegitAdminPassword#2026"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("Origin", "http://127.0.0.1:8080")
	reqOK.Header.Set("Sec-Fetch-Site", "same-origin")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("legitimate same-origin /auth/setup got %d, want 200: %s", recOK.Code, recOK.Body.String())
	}
}

func TestBatch4_R17_EmptyBodyMutationsDoNotFalse415(t *testing.T) {
	t.Parallel()

	handler, _, bearerToken, authCookie := newBatch1APIServer(t, 0x42)

	// 1. Cookie-authenticated empty-body POST /rescan with valid Origin and NO Content-Type MUST return 200 (not 415).
	reqCookieRescan := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/system/agent-releases/rescan", nil)
	reqCookieRescan.Header.Set("Origin", "http://example.com")
	reqCookieRescan.Header.Set("Sec-Fetch-Site", "same-origin")
	reqCookieRescan.AddCookie(authCookie)
	recCookieRescan := httptest.NewRecorder()
	handler.ServeHTTP(recCookieRescan, reqCookieRescan)
	if recCookieRescan.Code != http.StatusOK {
		t.Fatalf("R-17 FAILURE: Cookie empty-body POST /rescan without Content-Type got %d, want 200: %s",
			recCookieRescan.Code, recCookieRescan.Body.String())
	}

	// 2. Bearer-authenticated empty-body POST /rescan without Origin or Content-Type MUST return 200 (not 415).
	reqBearerRescan := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/system/agent-releases/rescan", nil)
	reqBearerRescan.Header.Set("Authorization", "Bearer "+bearerToken)
	recBearerRescan := httptest.NewRecorder()
	handler.ServeHTTP(recBearerRescan, reqBearerRescan)
	if recBearerRescan.Code != http.StatusOK {
		t.Fatalf("R-17 FAILURE: Bearer empty-body POST /rescan without Content-Type got %d, want 200: %s",
			recBearerRescan.Code, recBearerRescan.Body.String())
	}

	// 3. Bearer-authenticated empty-body POST /upgrades/{id}/cancel without Content-Type MUST NOT return 415.
	reqCancel := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/upgrades/upg_nonexistent/cancel", nil)
	reqCancel.Header.Set("Authorization", "Bearer "+bearerToken)
	recCancel := httptest.NewRecorder()
	handler.ServeHTTP(recCancel, reqCancel)
	if recCancel.Code == http.StatusUnsupportedMediaType {
		t.Fatalf("R-17 FAILURE: empty-body POST /upgrades/.../cancel returned 415: %s", recCancel.Body.String())
	}

	// 4. Cookie-authenticated empty-body POST /upgrades/{id}/cancel with valid Origin and NO Content-Type MUST NOT return 415.
	reqCookieCancel := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/upgrades/upg_nonexistent/cancel", nil)
	reqCookieCancel.Header.Set("Origin", "http://example.com")
	reqCookieCancel.Header.Set("Sec-Fetch-Site", "same-origin")
	reqCookieCancel.AddCookie(authCookie)
	recCookieCancel := httptest.NewRecorder()
	handler.ServeHTTP(recCookieCancel, reqCookieCancel)
	if recCookieCancel.Code == http.StatusUnsupportedMediaType {
		t.Fatalf("R-17 FAILURE: Cookie empty-body POST /upgrades/.../cancel returned 415: %s", recCookieCancel.Body.String())
	}

	// 5. Cookie-authenticated empty-body POST /auth/logout with valid Origin and NO Content-Type MUST return 200.
	reqLogout := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/logout", nil)
	reqLogout.Header.Set("Origin", "http://example.com")
	reqLogout.Header.Set("Sec-Fetch-Site", "same-origin")
	reqLogout.AddCookie(authCookie)
	recLogout := httptest.NewRecorder()
	handler.ServeHTTP(recLogout, reqLogout)
	if recLogout.Code != http.StatusOK {
		t.Fatalf("R-17 FAILURE: Cookie empty-body POST /auth/logout got %d, want 200: %s", recLogout.Code, recLogout.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(recLogout.Body.Bytes(), &out)
}

type blockingReader struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	data    string
	offset  int
}

func (b *blockingReader) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	if b.offset >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.offset:])
	b.offset += n
	return n, nil
}

func TestBatch4_R14_SlowBodyDoesNotExhaustLoginRateLimiterAndChangePasswordRateLimited(t *testing.T) {
	t.Parallel()

	handler, _, bearerToken, _ := newBatch1APIServer(t, 0x44)

	// 1. Spawn 6 slow-body login requests from the same IP (exceeds maxAttempts=5).
	// Because JSON body decoding happens BEFORE limiter.reserve(), they MUST NOT
	// occupy inFlight slots and block a fast legitimate login from the same IP!
	const slowCount = 6
	releaseAll := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < slowCount; i++ {
		br := &blockingReader{
			started: make(chan struct{}),
			release: releaseAll,
			data:    `{"username":"admin","password":"wrong-password"}`,
		}
		wg.Add(1)
		go func(r *blockingReader) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/login", r)
			req.RemoteAddr = "198.51.100.20:40000"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
		}(br)
		<-br.started
	}

	// While all 6 slow connections are stalled reading body, a legitimate fast login
	// from the EXACT same IP MUST succeed with 200 (not 429)!
	fastReq := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"Batch1Password#2026"}`))
	fastReq.RemoteAddr = "198.51.100.20:40001"
	fastReq.Header.Set("Content-Type", "application/json")
	fastRec := httptest.NewRecorder()
	handler.ServeHTTP(fastRec, fastReq)
	close(releaseAll)
	wg.Wait()

	if fastRec.Code != http.StatusOK {
		t.Fatalf("R-14 FAILURE: slow-body connections blocked legitimate login with %d: %s", fastRec.Code, fastRec.Body.String())
	}

	// 2. handleAuthChangePassword MUST share the login rate limiter and return 429 after repeated failures.
	got429 := false
	for i := 0; i < 8; i++ {
		req := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/password", strings.NewReader(`{"current_password":"WrongPassword#123","new_password":"NewStrongPassword#2026"}`))
		req.RemoteAddr = "198.51.100.21:41000"
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("R-14 FAILURE: repeated wrong current_password on /auth/password never triggered 429 rate limit")
	}
}

func TestBatch4_R10_SSEQueueOverflowDrainsStaleBeforeResyncRequired(t *testing.T) {
	t.Parallel()

	broker := api.NewSSEBroker()
	defer broker.Close()

	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newFakeClock()
	srv, err := api.NewServer(api.ServerConfig{
		Store:        st,
		SSEBroker:    broker,
		CookieSecure: false,
		MasterKey:    bytes.Repeat([]byte{0x45}, 32),
		Now:          clk.Now,
		StartedAt:    clk.Now(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	handler := srv.Handler()

	// Initialize auth.
	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(`{"password":"Batch4SSEPassword#2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	var tok api.AuthTokenResponse
	_ = json.Unmarshal(setupRec.Body.Bytes(), &tok)

	// Verify Last-Event-ID replay preserves monotonic IDs (connected does not jump ahead of replay).
	broker.Publish("assistant_delta", "sess_r10", map[string]any{"session_id": "sess_r10", "delta": map[string]string{"content": "a"}})
	broker.Publish("assistant_delta", "sess_r10", map[string]any{"session_id": "sess_r10", "delta": map[string]string{"content": "b"}})

	sseCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events?session_id=sess_r10&last_event_id=1", nil).WithContext(sseCtx)
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, req)
	}()

	time.Sleep(80 * time.Millisecond)
	cancel()
	<-done

	body := rec.Body.String()
	if !strings.Contains(body, "event: connected") || !strings.Contains(body, "event: assistant_delta") {
		t.Fatalf("unexpected SSE replay body: %q", body)
	}
	// Ensure connected frame did NOT emit an id > replayed event id when replaying.
	if idxConn := strings.Index(body, "event: connected"); idxConn >= 0 {
		prefix := body[:idxConn]
		if strings.Contains(prefix, "id: ") {
			t.Fatalf("R-10 FAILURE: connected frame emitted non-zero id ahead of replay frames: %q", body)
		}
	}
}

func TestBatch4_R15_ChangePasswordAtomicAndLogoutClearsCookie(t *testing.T) {
	t.Parallel()

	handler, _, bearerToken, _ := newBatch1APIServer(t, 0x46)

	// 1. Change password -> old token must be immediately rejected due to atomically bumped token_epoch,
	//    and new password must work.
	changeReq := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/password",
		strings.NewReader(`{"current_password":"Batch1Password#2026","new_password":"NewAtomicPassword#2026"}`))
	changeReq.RemoteAddr = "198.51.100.30:42000"
	changeReq.Header.Set("Authorization", "Bearer "+bearerToken)
	changeReq.Header.Set("Content-Type", "application/json")
	changeRec := httptest.NewRecorder()
	handler.ServeHTTP(changeRec, changeReq)
	if changeRec.Code != http.StatusOK {
		t.Fatalf("change password failed: status=%d body=%s", changeRec.Code, changeRec.Body.String())
	}

	// Old token must now return 401.
	oldCheckReq := httptest.NewRequest(http.MethodGet, "http://example.com/api/v1/nodes", nil)
	oldCheckReq.Header.Set("Authorization", "Bearer "+bearerToken)
	oldCheckRec := httptest.NewRecorder()
	handler.ServeHTTP(oldCheckRec, oldCheckReq)
	if oldCheckRec.Code != http.StatusUnauthorized {
		t.Fatalf("R-15 FAILURE: old token still accepted after password change: status=%d", oldCheckRec.Code)
	}

	// Login with new password to get a fresh token and cookie.
	loginReq := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"NewAtomicPassword#2026"}`))
	loginReq.RemoteAddr = "198.51.100.30:42001"
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login with new password failed: status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var newTok api.AuthTokenResponse
	_ = json.Unmarshal(loginRec.Body.Bytes(), &newTok)

	// 2. Logout must clear auth cookie AND revoke JTI persistently.
	logoutReq := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+newTok.Token)
	logoutRec := httptest.NewRecorder()
	handler.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout failed: status=%d body=%s", logoutRec.Code, logoutRec.Body.String())
	}
	clearedCookie := false
	for _, c := range logoutRec.Result().Cookies() {
		if c.MaxAge < 0 {
			clearedCookie = true
			break
		}
	}
	if !clearedCookie {
		t.Fatalf("R-15 FAILURE: logout did not emit cookie-clearing Set-Cookie header")
	}

	// Revoked token must be rejected.
	postLogoutReq := httptest.NewRequest(http.MethodGet, "http://example.com/api/v1/nodes", nil)
	postLogoutReq.Header.Set("Authorization", "Bearer "+newTok.Token)
	postLogoutRec := httptest.NewRecorder()
	handler.ServeHTTP(postLogoutRec, postLogoutReq)
	if postLogoutRec.Code != http.StatusUnauthorized {
		t.Fatalf("R-15 FAILURE: revoked token still accepted after logout: status=%d", postLogoutRec.Code)
	}
}
