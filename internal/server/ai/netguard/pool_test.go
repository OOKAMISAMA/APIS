package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestTransportPoolSSRFIsolationAndReuse(t *testing.T) {
	// 1. PolicyBalanced: must split into at most 2 SafeRoundTripper pools:
	//    private_capable (openai, ollama_pro) vs public_strict (claude, gemini, deepseek, opencode_go, codex).
	pool, err := NewTransportPool(Config{Policy: PolicyBalanced})
	if err != nil {
		t.Fatalf("NewTransportPool(balanced): %v", err)
	}
	defer pool.Close()

	rtOpenAI, err := pool.RoundTripperFor(store.ProviderTypeOpenAI)
	if err != nil {
		t.Fatalf("RoundTripperFor(openai): %v", err)
	}
	rtOllama, err := pool.RoundTripperFor(store.ProviderTypeOllamaPro)
	if err != nil {
		t.Fatalf("RoundTripperFor(ollama_pro): %v", err)
	}
	rtClaude, err := pool.RoundTripperFor(store.ProviderTypeClaude)
	if err != nil {
		t.Fatalf("RoundTripperFor(claude): %v", err)
	}
	rtGemini, err := pool.RoundTripperFor(store.ProviderTypeGemini)
	if err != nil {
		t.Fatalf("RoundTripperFor(gemini): %v", err)
	}
	rtDeepSeek, err := pool.RoundTripperFor(store.ProviderTypeDeepSeek)
	if err != nil {
		t.Fatalf("RoundTripperFor(deepseek): %v", err)
	}
	rtOpenCode, err := pool.RoundTripperFor(store.ProviderTypeOpenCodeGo)
	if err != nil {
		t.Fatalf("RoundTripperFor(opencode_go): %v", err)
	}
	rtCodex, err := pool.RoundTripperFor(store.ProviderTypeCodex)
	if err != nil {
		t.Fatalf("RoundTripperFor(codex): %v", err)
	}

	if rtOpenAI != rtOllama {
		t.Fatalf("expected openai and ollama_pro to share private_capable SafeRoundTripper")
	}
	if rtClaude != rtGemini || rtClaude != rtDeepSeek || rtClaude != rtOpenCode || rtClaude != rtCodex {
		t.Fatalf("expected cloud providers to share public_strict SafeRoundTripper")
	}
	if rtOpenAI == rtClaude {
		t.Fatalf("SSRF violation: private_capable and public_strict MUST NOT share a SafeRoundTripper")
	}
	if got := pool.PoolSize(); got != 2 {
		t.Fatalf("PoolSize() = %d, want 2 under PolicyBalanced", got)
	}

	// Verify tuned transport parameters on both direct and proxy transports.
	for name, rt := range map[string]*SafeRoundTripper{
		"private_capable": rtOpenAI,
		"public_strict":   rtClaude,
	} {
		for _, tr := range []*http.Transport{rt.directTransport, rt.proxyTransport} {
			if tr.MaxIdleConnsPerHost != DefaultMaxIdleConnsPerHost {
				t.Fatalf("%s MaxIdleConnsPerHost = %d, want %d", name, tr.MaxIdleConnsPerHost, DefaultMaxIdleConnsPerHost)
			}
			if tr.MaxConnsPerHost != DefaultMaxConnsPerHost {
				t.Fatalf("%s MaxConnsPerHost = %d, want %d", name, tr.MaxConnsPerHost, DefaultMaxConnsPerHost)
			}
			if tr.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
				t.Fatalf("%s ResponseHeaderTimeout = %v, want %v", name, tr.ResponseHeaderTimeout, DefaultResponseHeaderTimeout)
			}
			if tr.IdleConnTimeout != DefaultIdleConnTimeout {
				t.Fatalf("%s IdleConnTimeout = %v, want %v", name, tr.IdleConnTimeout, DefaultIdleConnTimeout)
			}
			if !tr.ForceAttemptHTTP2 {
				t.Fatalf("%s ForceAttemptHTTP2 = false, want true", name)
			}
		}
	}

	// 2. Verify SSRF isolation: loopback server is reachable by openai (private_capable)
	//    and blocked for claude (public_strict), while IMDS is blocked for BOTH.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	openaiClient, err := pool.HTTPClientFor(store.ProviderTypeOpenAI, 5*time.Second)
	if err != nil {
		t.Fatalf("HTTPClientFor(openai): %v", err)
	}
	resp, err := openaiClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("openai loopback request failed unexpectedly: %v", err)
	}
	_ = resp.Body.Close()

	// Second request reuses the exact same underlying SafeRoundTripper without leaks.
	openaiClient2, err := pool.HTTPClientFor(store.ProviderTypeOllamaPro, 10*time.Second)
	if err != nil {
		t.Fatalf("HTTPClientFor(ollama_pro): %v", err)
	}
	if openaiClient.Transport != openaiClient2.Transport {
		t.Fatalf("expected HTTPClientFor to share underlying SafeRoundTripper within same trust class")
	}
	resp2, err := openaiClient2.Get(srv.URL)
	if err != nil {
		t.Fatalf("ollama_pro loopback request failed unexpectedly: %v", err)
	}
	_ = resp2.Body.Close()

	// Cloud provider (claude) must still be blocked from hitting loopback even after openai succeeded!
	claudeClient, err := pool.HTTPClientFor(store.ProviderTypeClaude, 5*time.Second)
	if err != nil {
		t.Fatalf("HTTPClientFor(claude): %v", err)
	}
	if _, err := claudeClient.Get(srv.URL); err == nil {
		t.Fatalf("expected claude (public_strict) to block loopback target %s", srv.URL)
	} else if !errors.Is(err, ErrPrivateNetworkNotAllowed) && !errors.Is(err, ErrHTTPSRequired) {
		t.Fatalf("unexpected error for claude loopback: %v", err)
	}

	// IMDS must remain blocked even for private_capable providers.
	if _, err := openaiClient.Get("http://169.254.169.254/latest/meta-data/"); !errors.Is(err, ErrBlockedIP) {
		t.Fatalf("expected ErrBlockedIP for IMDS on private_capable pool, got: %v", err)
	}

	// 3. PolicyStrict and PolicyAllowPrivate must each converge to 1 pool.
	for _, pol := range []Policy{PolicyStrict, PolicyAllowPrivate} {
		p2, err := NewTransportPool(Config{Policy: pol})
		if err != nil {
			t.Fatalf("NewTransportPool(%s): %v", pol, err)
		}
		rt1, err := p2.RoundTripperFor(store.ProviderTypeOpenAI)
		if err != nil {
			t.Fatalf("RoundTripperFor(openai, %s): %v", pol, err)
		}
		rt2, err := p2.RoundTripperFor(store.ProviderTypeClaude)
		if err != nil {
			t.Fatalf("RoundTripperFor(claude, %s): %v", pol, err)
		}
		if rt1 != rt2 || p2.PoolSize() != 1 {
			t.Fatalf("policy %s expected 1 converged pool, got PoolSize=%d", pol, p2.PoolSize())
		}
		// HTTPClientForHTTPS must reject plain http even under PolicyAllowPrivate.
		if pol == PolicyAllowPrivate {
			httpsOnly, err := p2.HTTPClientForHTTPS(store.ProviderTypeCodex, 5*time.Second)
			if err != nil {
				t.Fatalf("HTTPClientForHTTPS: %v", err)
			}
			if _, err := httpsOnly.Get(srv.URL); !errors.Is(err, ErrHTTPSRequired) {
				t.Fatalf("expected ErrHTTPSRequired for HTTPClientForHTTPS under allow_private, got: %v", err)
			}
		}
		p2.Close()
	}
}
