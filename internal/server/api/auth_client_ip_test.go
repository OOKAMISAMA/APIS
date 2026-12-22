package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func newTestAuthManagerForIP(t *testing.T, cfg ServerConfig) *authManager {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	am, err := newAuthManager(st, cfg, func() time.Time {
		return time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("newAuthManager: %v", err)
	}
	return am
}

func TestClientIP_TrustProxyAndSpoofingPrevention(t *testing.T) {
	t.Run("trust_proxy_disabled_ignores_all_forwarded_headers", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders:     false,
			TrustedClientIPHeader: "CF-Connecting-IP",
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("CF-Connecting-IP", "203.0.113.9")
		req.Header.Set("X-Forwarded-For", "198.51.100.8")
		req.Header.Set("X-Real-IP", "198.51.100.7")

		if got := am.clientIP(req); got != "127.0.0.1" {
			t.Fatalf("expected 127.0.0.1, got %q", got)
		}
	})

	t.Run("untrusted_public_peer_cannot_spoof_headers", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders:     true,
			TrustedProxyCIDRs:     []string{"127.0.0.1/32", "::1/128"},
			TrustedClientIPHeader: "CF-Connecting-IP",
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "198.51.100.42:54321"
		req.Header.Set("CF-Connecting-IP", "203.0.113.9")
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		req.Header.Set("X-Real-IP", "203.0.113.11")

		if got := am.clientIP(req); got != "198.51.100.42" {
			t.Fatalf("expected peer IP 198.51.100.42, got %q", got)
		}
	})

	t.Run("xff_right_to_left_blocks_leftmost_spoofing", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: []string{"127.0.0.1/32", "10.0.0.5/32", "172.18.0.2/32"},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "127.0.0.1:42310"
		// Attacker injected 1.2.3.4; Cloudflare/Caddy/Nginx appended real IP 203.0.113.9
		// and an internal proxy hop appended 172.18.0.2.
		req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9, 10.0.0.5, 172.18.0.2")
		// Unconfigured CF-Connecting-IP must NOT override XFF (prevents spoofing behind plain Nginx/Caddy).
		req.Header.Set("CF-Connecting-IP", "9.9.9.9")

		if got := am.clientIP(req); got != "203.0.113.9" {
			t.Fatalf("expected 203.0.113.9, got %q", got)
		}
	})

	t.Run("xff_multi_header_smuggling_uses_rightmost_untrusted", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: []string{"172.18.0.0/16"},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "172.18.0.3:41000"
		req.Header.Add("X-Forwarded-For", "1.1.1.1, 2.2.2.2")
		req.Header.Add("X-Forwarded-For", "203.0.113.55")

		if got := am.clientIP(req); got != "203.0.113.55" {
			t.Fatalf("expected 203.0.113.55, got %q", got)
		}
	})

	t.Run("malformed_rightmost_xff_does_not_fall_through_to_leftmost_spoof", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: []string{"127.0.0.1/32"},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "127.0.0.1:41000"
		req.Header.Set("X-Forwarded-For", "1.2.3.4, not-an-ip")
		req.Header.Set("X-Real-IP", "203.0.113.77")

		if got := am.clientIP(req); got != "203.0.113.77" {
			t.Fatalf("expected fallback X-Real-IP 203.0.113.77, got %q", got)
		}
	})

	t.Run("all_private_xff_returns_leftmost_lan_client", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: []string{"127.0.0.1/32", "172.18.0.2/32"},
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "127.0.0.1:41000"
		req.Header.Set("X-Forwarded-For", "192.168.1.50, 172.18.0.2")

		if got := am.clientIP(req); got != "192.168.1.50" {
			t.Fatalf("expected 192.168.1.50, got %q", got)
		}
	})

	t.Run("explicit_cf_connecting_ip_header_precedence", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders:     true,
			TrustedProxyCIDRs:     []string{"127.0.0.1/32", "::1/128"},
			TrustedClientIPHeader: "cf-connecting-ip",
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "[::1]:41000"
		req.Header.Set("CF-Connecting-IP", "203.0.113.88")
		req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.88, 172.70.10.1")

		if got := am.clientIP(req); got != "203.0.113.88" {
			t.Fatalf("expected 203.0.113.88, got %q", got)
		}
	})

	t.Run("ipv6_and_ipv4_mapped_canonicalization", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders:     true,
			TrustedProxyCIDRs:     []string{"127.0.0.1/32", "::1/128"},
			TrustedClientIPHeader: "CF-Connecting-IP",
		})

		req1 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req1.RemoteAddr = "127.0.0.1:41000"
		req1.Header.Set("CF-Connecting-IP", "::ffff:203.0.113.9")
		if got := am.clientIP(req1); got != "203.0.113.9" {
			t.Fatalf("expected unmapped IPv4 203.0.113.9, got %q", got)
		}

		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req2.RemoteAddr = "127.0.0.1:41000"
		req2.Header.Set("CF-Connecting-IP", "[2001:0db8:0000::0001]:443")
		if got := am.clientIP(req2); got != "2001:db8::1" {
			t.Fatalf("expected canonical IPv6 2001:db8::1, got %q", got)
		}
	})

	t.Run("custom_trusted_proxy_cidrs_enforced", func(t *testing.T) {
		am := newTestAuthManagerForIP(t, ServerConfig{
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: []string{"127.0.0.1/32", "172.18.0.0/16"},
		})

		// 192.168.1.10 is NOT in custom trusted list -> headers ignored.
		reqUntrusted := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		reqUntrusted.RemoteAddr = "192.168.1.10:50000"
		reqUntrusted.Header.Set("X-Forwarded-For", "203.0.113.5")
		if got := am.clientIP(reqUntrusted); got != "192.168.1.10" {
			t.Fatalf("expected 192.168.1.10, got %q", got)
		}

		// 172.18.0.5 IS in custom trusted list -> XFF accepted.
		reqTrusted := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		reqTrusted.RemoteAddr = "172.18.0.5:50000"
		reqTrusted.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.5")
		if got := am.clientIP(reqTrusted); got != "203.0.113.5" {
			t.Fatalf("expected 203.0.113.5, got %q", got)
		}
	})

	t.Run("invalid_trusted_proxy_cidr_fails_fast", func(t *testing.T) {
		st, err := store.OpenSQLite(context.Background(), ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer st.Close()

		_, err = NewServer(ServerConfig{
			Store:             st,
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: []string{"not-a-cidr"},
		})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("expected ErrInvalidRequest for invalid TrustedProxyCIDRs, got %v", err)
		}
	})
}

func TestLoginRateLimit_CannotBypassWithSpoofedLeftmostXFF(t *testing.T) {
	st, err := store.OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	srv, err := NewServer(ServerConfig{
		Store:                st,
		InitialAdminPassword: "StrongPassword!2026",
		TrustProxyHeaders:    true,
		TrustedProxyCIDRs:    []string{"127.0.0.1/32"},
		LoginRateLimitMax:    5,
		LoginRateLimitWindow: time.Minute,
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	handler := srv.Handler()
	spoofedLeft := []string{"1.1.1.1", "2.2.2.2", "3.3.3.3", "4.4.4.4", "5.5.5.5", "6.6.6.6"}

	for i, fake := range spoofedLeft {
		body, _ := json.Marshal(map[string]string{
			"username": "admin",
			"password": "wrong-password",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("Content-Type", "application/json")
		// Simulate Cloudflare/Nginx appending real attacker IP 203.0.113.99 after spoofed XFF.
		req.Header.Set("X-Forwarded-For", fake+", 203.0.113.99")

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if i < 5 {
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d: expected 401, got %d (%s)", i+1, rec.Code, rec.Body.String())
			}
		} else {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("attempt %d: expected 429 rate limit despite spoofed XFF, got %d (%s)", i+1, rec.Code, rec.Body.String())
			}
		}
	}
}
