package netguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

type stubResolver struct {
	mu      sync.Mutex
	records map[string][]netip.Addr
	calls   map[string]int
	onCall  func(host string, callNum int) ([]netip.Addr, error)
}

func (r *stubResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls == nil {
		r.calls = make(map[string]int)
	}
	r.calls[host]++
	callNum := r.calls[host]
	if r.onCall != nil {
		return r.onCall(host, callNum)
	}
	if addrs, ok := r.records[host]; ok {
		out := make([]netip.Addr, len(addrs))
		copy(out, addrs)
		return out, nil
	}
	return nil, fmt.Errorf("stub resolver: no record for %s", host)
}

func (r *stubResolver) callCount(host string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[host]
}

func TestHardDenylistAndIPv4MappedIPv6Bypass(t *testing.T) {
	policies := []Policy{PolicyBalanced, PolicyStrict, PolicyAllowPrivate}
	providers := []store.ProviderType{store.ProviderTypeOpenAI, store.ProviderTypeOllamaPro, store.ProviderTypeClaude}

	// Even if an attacker or misconfiguration adds IMDS entries to AllowedPrivateHosts,
	// Layer 1 Hard Denylist must remain permanently unbypassable.
	maliciousAllowlist := []string{
		"169.254.0.0/16",
		"100.100.100.200/32",
		"fd00:ec2::254/128",
		"fe80::/10",
		"metadata.google.internal",
		"metadata.goog",
		"metadata",
		"instance-data",
	}

	blockedCases := []struct {
		name    string
		rawURL  string
		wantErr error
	}{
		{name: "AWS/GCP/Azure IMDS IPv4", rawURL: "http://169.254.169.254/latest/meta-data/", wantErr: ErrBlockedIP},
		{name: "IPv4 link-local other", rawURL: "http://169.254.170.2/v2/credentials", wantErr: ErrBlockedIP},
		{name: "Alibaba Cloud IMDS", rawURL: "http://100.100.100.200/latest/meta-data/", wantErr: ErrBlockedIP},
		{name: "AWS IPv6 IMDS", rawURL: "http://[fd00:ec2::254]/latest/meta-data/", wantErr: ErrBlockedIP},
		{name: "IPv6 link-local", rawURL: "http://[fe80::1]/test", wantErr: ErrBlockedIP},
		{name: "IPv6 link-local with zone", rawURL: "http://[fe80::1%25eth0]/test", wantErr: ErrBlockedIP},
		{name: "IPv4-mapped IPv6 IMDS dotted", rawURL: "http://[::ffff:169.254.169.254]/latest/meta-data/", wantErr: ErrBlockedIP},
		{name: "IPv4-mapped IPv6 IMDS hex", rawURL: "http://[::ffff:a9fe:a9fe]/latest/meta-data/", wantErr: ErrBlockedIP},
		{name: "IPv4-mapped IPv6 Alibaba IMDS", rawURL: "http://[::ffff:100.100.100.200]/latest/meta-data/", wantErr: ErrBlockedIP},
		{name: "IPv4-mapped IPv6 unspecified", rawURL: "http://[::ffff:0.0.0.0]/test", wantErr: ErrBlockedIP},
		{name: "IPv4 unspecified", rawURL: "http://0.0.0.0:8080/v1", wantErr: ErrBlockedIP},
		{name: "IPv6 unspecified", rawURL: "http://[::]:8080/v1", wantErr: ErrBlockedIP},
		{name: "IPv4 multicast", rawURL: "http://224.0.0.1/test", wantErr: ErrBlockedIP},
		{name: "IPv6 multicast", rawURL: "http://[ff02::1]/test", wantErr: ErrBlockedIP},
		{name: "IPv4 reserved", rawURL: "http://240.0.0.1/test", wantErr: ErrBlockedIP},
		{name: "GCP metadata hostname", rawURL: "http://metadata.google.internal/computeMetadata/v1/", wantErr: ErrBlockedHost},
		{name: "GCP metadata hostname trailing dot uppercase", rawURL: "https://METADATA.GOOGLE.INTERNAL./computeMetadata/v1/", wantErr: ErrBlockedHost},
		{name: "GCP metadata.goog", rawURL: "http://metadata.goog/", wantErr: ErrBlockedHost},
		{name: "metadata short hostname", rawURL: "http://metadata/latest", wantErr: ErrBlockedHost},
		{name: "AWS instance-data hostname", rawURL: "http://instance-data/latest/meta-data/", wantErr: ErrBlockedHost},
		{name: "file scheme", rawURL: "file:///etc/passwd", wantErr: ErrBlockedScheme},
		{name: "gopher scheme", rawURL: "gopher://127.0.0.1:6379/_INFO", wantErr: ErrBlockedScheme},
		{name: "ftp scheme", rawURL: "ftp://example.com/file", wantErr: ErrBlockedScheme},
		{name: "embedded userinfo", rawURL: "https://user:pass@api.openai.com/v1/chat/completions", wantErr: ErrUserinfoNotAllowed},
	}

	for _, policy := range policies {
		for _, provider := range providers {
			client, err := NewSafeHTTPClient(ClientOptions{
				Policy:              policy,
				ProviderType:        provider,
				AllowedPrivateHosts: maliciousAllowlist,
			})
			if err != nil {
				t.Fatalf("NewSafeHTTPClient(%s, %s): %v", policy, provider, err)
			}
			for _, tc := range blockedCases {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, tc.rawURL, nil)
				if err != nil {
					t.Fatalf("NewRequest(%q): %v", tc.rawURL, err)
				}
				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("policy=%s provider=%s case=%q (%s): err = %v, want %v",
						policy, provider, tc.name, tc.rawURL, err, tc.wantErr)
				}
			}
		}
	}
}

func TestPolicyDifferencesAndAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv.URL: %v", err)
	}
	srvHostPort := srvURL.Host // e.g. 127.0.0.1:<port>

	// 1. balanced: ollama_pro and openai can reach local loopback HTTP server.
	for _, pt := range []store.ProviderType{store.ProviderTypeOllamaPro, store.ProviderTypeOpenAI} {
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:       PolicyBalanced,
			ProviderType: pt,
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient(balanced, %s): %v", pt, err)
		}
		resp, err := client.Get(srv.URL + "/api/tags")
		if err != nil {
			t.Fatalf("balanced %s loopback request failed: %v", pt, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("balanced %s status = %d, want 200", pt, resp.StatusCode)
		}
	}

	// 2. balanced: claude/gemini/deepseek/opencode_go/codex are blocked on loopback/RFC1918 and plain HTTP.
	for _, pt := range []store.ProviderType{
		store.ProviderTypeClaude,
		store.ProviderTypeGemini,
		store.ProviderTypeDeepSeek,
		store.ProviderTypeOpenCodeGo,
		store.ProviderTypeCodex,
	} {
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:       PolicyBalanced,
			ProviderType: pt,
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient(balanced, %s): %v", pt, err)
		}
		resp, err := client.Get(srv.URL + "/v1/messages")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrPrivateNetworkNotAllowed) {
			t.Errorf("balanced %s loopback err = %v, want ErrPrivateNetworkNotAllowed", pt, err)
		}

		// Plain HTTP to public domain is also rejected for cloud providers in balanced mode.
		v, err := NewValidator(PolicyBalanced, pt, nil, false)
		if err != nil {
			t.Fatalf("NewValidator: %v", err)
		}
		pubHTTP, _ := url.Parse("http://api.anthropic.com/v1/messages")
		if err := v.ValidateTargetURL(pubHTTP); !errors.Is(err, ErrHTTPSRequired) {
			t.Errorf("balanced %s public http err = %v, want ErrHTTPSRequired", pt, err)
		}
	}

	// 3. strict: even ollama_pro is blocked on loopback without allowlist, including IPv4-mapped ::ffff:127.0.0.1.
	strictClient, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyStrict,
		ProviderType: store.ProviderTypeOllamaPro,
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient(strict): %v", err)
	}
	if resp, err := strictClient.Get(srv.URL); !errors.Is(err, ErrPrivateNetworkNotAllowed) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("strict ollama_pro loopback err = %v, want ErrPrivateNetworkNotAllowed", err)
	}
	mappedLoopbackURL := fmt.Sprintf("http://[::ffff:127.0.0.1]:%s/api/tags", srvURL.Port())
	if resp, err := strictClient.Get(mappedLoopbackURL); !errors.Is(err, ErrPrivateNetworkNotAllowed) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("strict ollama_pro ::ffff:127.0.0.1 err = %v, want ErrPrivateNetworkNotAllowed", err)
	}

	// 4. strict + AllowedPrivateHosts (host:port, CIDR, hostname): exact host:port allowed, wrong port rejected.
	strictAllowed, err := NewSafeHTTPClient(ClientOptions{
		Policy:              PolicyStrict,
		ProviderType:        store.ProviderTypeClaude,
		AllowedPrivateHosts: []string{srvHostPort},
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient(strict allowlist): %v", err)
	}
	resp, err := strictAllowed.Get(srv.URL + "/v1/messages")
	if err != nil {
		t.Fatalf("strict claude with exact host:port allowlist failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("strict allowlisted status = %d, want 200", resp.StatusCode)
	}

	// Wrong port must still be rejected by host:port allowlist.
	al, err := ParseAllowedPrivateHosts("10.0.0.0/8, ollama.internal:11434, *.corp.lan")
	if err != nil {
		t.Fatalf("ParseAllowedPrivateHosts: %v", err)
	}
	vStrict, err := NewValidator(PolicyStrict, store.ProviderTypeClaude, al, false)
	if err != nil {
		t.Fatalf("NewValidator: %v", err)
	}
	if err := vStrict.ValidateResolvedIP("ollama.internal", "11434", netip.MustParseAddr("192.168.1.50")); err != nil {
		t.Errorf("expected allowlisted host:port to pass, got %v", err)
	}
	if err := vStrict.ValidateResolvedIP("ollama.internal", "8080", netip.MustParseAddr("192.168.1.50")); !errors.Is(err, ErrPrivateNetworkNotAllowed) {
		t.Errorf("expected wrong port on host:port allowlist to fail, got %v", err)
	}
	if err := vStrict.ValidateResolvedIP("gateway.corp.lan", "443", netip.MustParseAddr("172.16.0.9")); err != nil {
		t.Errorf("expected wildcard hostname allowlist to pass, got %v", err)
	}
	if err := vStrict.ValidateResolvedIP("internal.svc", "443", netip.MustParseAddr("::ffff:10.1.2.3")); err != nil {
		t.Errorf("expected CIDR 10.0.0.0/8 to match unmapped ::ffff:10.1.2.3, got %v", err)
	}

	// 5. allow_private: claude can reach loopback, while IMDS stays blocked.
	allowPrivClient, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyAllowPrivate,
		ProviderType: store.ProviderTypeClaude,
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient(allow_private): %v", err)
	}
	resp, err = allowPrivClient.Get(srv.URL + "/v1/messages")
	if err != nil {
		t.Fatalf("allow_private claude loopback failed: %v", err)
	}
	_ = resp.Body.Close()
}

func TestDNSRebindingAndSingleLookupProtection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("connected"))
	}))
	t.Cleanup(srv.Close)

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv.URL: %v", err)
	}

	// Case 1: Hostname resolves to IPv4-mapped IMDS -> must be blocked at dial time.
	imdsResolver := &stubResolver{
		records: map[string][]netip.Addr{
			"rebind.example.com": {netip.MustParseAddr("::ffff:169.254.169.254")},
		},
	}
	client, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyAllowPrivate,
		ProviderType: store.ProviderTypeOpenAI,
		Resolver:     imdsResolver,
		ProxyFunc:    func(*http.Request) (*url.URL, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient: %v", err)
	}
	if resp, err := client.Get("http://rebind.example.com:" + srvURL.Port() + "/v1"); !errors.Is(err, ErrBlockedIP) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("DNS resolving to ::ffff:169.254.169.254 err = %v, want ErrBlockedIP", err)
	}

	// Case 2: Mixed DNS answers (one public + one IMDS) -> reject entire resolution.
	mixedResolver := &stubResolver{
		records: map[string][]netip.Addr{
			"mixed.example.com": {
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("169.254.169.254"),
			},
		},
	}
	clientMixed, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyBalanced,
		ProviderType: store.ProviderTypeOpenAI,
		Resolver:     mixedResolver,
		ProxyFunc:    func(*http.Request) (*url.URL, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient(mixed): %v", err)
	}
	if resp, err := clientMixed.Get("http://mixed.example.com:" + srvURL.Port() + "/v1"); !errors.Is(err, ErrBlockedIP) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("mixed DNS answers err = %v, want ErrBlockedIP", err)
	}

	// Case 3: Single DNS lookup proof — resolver returns 127.0.0.1 on call 1 and IMDS on call 2.
	// SafeDialContext must resolve once and connect to the validated literal IP directly.
	rebindFlipResolver := &stubResolver{
		onCall: func(host string, callNum int) ([]netip.Addr, error) {
			if callNum == 1 {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		},
	}
	clientFlip, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyBalanced,
		ProviderType: store.ProviderTypeOllamaPro,
		Resolver:     rebindFlipResolver,
		ProxyFunc:    func(*http.Request) (*url.URL, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient(flip): %v", err)
	}
	resp, err := clientFlip.Get("http://ollama.localtest:" + srvURL.Port() + "/api/chat")
	if err != nil {
		t.Fatalf("single-lookup dial failed: %v", err)
	}
	_ = resp.Body.Close()
	if gotCalls := rebindFlipResolver.callCount("ollama.localtest"); gotCalls != 1 {
		t.Fatalf("DNS lookup count = %d, want 1 (must dial validated literal IP without re-resolving)", gotCalls)
	}
}

func TestDisableRedirects302(t *testing.T) {
	var leakedAuth atomic.Bool
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leakedAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(targetSrv.Close)

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(redirectSrv.Close)

	client, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyBalanced,
		ProviderType: store.ProviderTypeOpenAI,
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient: %v", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, redirectSrv.URL+"/v1/chat/completions", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer sk-test-fake-0000")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("expected 302 response via ErrUseLastResponse without error, got: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Fatalf("StatusCode = %d, want 302 Found", resp.StatusCode)
	}
	if leakedAuth.Load() {
		t.Fatalf("redirect target was contacted and received Authorization header!")
	}
}

func TestLocalMockHTTPProxyAndTargetSeparation(t *testing.T) {
	var proxyHits atomic.Int32
	var lastProxiedURL atomic.Value

	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		lastProxiedURL.Store(r.URL.String())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"proxied":true}`))
	}))
	t.Cleanup(mockProxy.Close)

	// Point host HTTP_PROXY to our local loopback mock proxy.
	// Note: Windows environment variables are case-insensitive, so clear lowercase aliases first if needed.
	t.Setenv("http_proxy", "")
	t.Setenv("HTTP_PROXY", mockProxy.URL)
	t.Setenv("no_proxy", "")
	t.Setenv("NO_PROXY", "")

	// Public target domain resolves to public IP (or offline DNS error); proxy is on 127.0.0.1.
	resolver := &stubResolver{
		records: map[string][]netip.Addr{
			"api.example.com": {netip.MustParseAddr("93.184.216.34")},
		},
	}

	// Even in PolicyStrict, connecting to the trusted loopback HTTP_PROXY must succeed for a public target!
	client, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyStrict,
		ProviderType: store.ProviderTypeOpenAI,
		Resolver:     resolver,
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient: %v", err)
	}

	resp, err := client.Get("http://api.example.com/v1/chat/completions")
	if err != nil {
		t.Fatalf("proxied request through local HTTP_PROXY failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || string(body) != `{"proxied":true}` {
		t.Fatalf("unexpected proxied response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxyHits = %d, want 1", proxyHits.Load())
	}
	if gotURL, _ := lastProxiedURL.Load().(string); gotURL != "http://api.example.com/v1/chat/completions" {
		t.Fatalf("proxy received URL %q, want http://api.example.com/v1/chat/completions", gotURL)
	}

	// IMDS and IPv4-mapped IMDS targets must be blocked BEFORE reaching the proxy!
	for _, blockedURL := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		resp, err := client.Get(blockedURL)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Errorf("expected %s to be blocked even with HTTP_PROXY set", blockedURL)
		}
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy was unexpectedly contacted for blocked target URLs: proxyHits = %d", proxyHits.Load())
	}

	// If HTTP_PROXY itself points to an IMDS address (including IPv4-mapped IPv6), it must be blocked.
	for _, badProxy := range []string{
		"http://169.254.169.254:8080",
		"http://[::ffff:169.254.169.254]:8080",
		"http://metadata.google.internal:8080",
	} {
		t.Setenv("HTTP_PROXY", badProxy)
		resp, err := client.Get("http://api.example.com/v1/chat/completions")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrBlockedProxy) {
			t.Errorf("bad HTTP_PROXY=%q err = %v, want ErrBlockedProxy", badProxy, err)
		}
	}

	// Concurrent requests across direct and proxy paths must pass -race cleanly.
	t.Setenv("HTTP_PROXY", mockProxy.URL)
	t.Setenv("NO_PROXY", "direct.local")
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(directSrv.Close)
	directURL, _ := url.Parse(directSrv.URL)

	raceResolver := &stubResolver{
		records: map[string][]netip.Addr{
			"api.example.com": {netip.MustParseAddr("93.184.216.34")},
			"direct.local":    {netip.MustParseAddr("127.0.0.1")},
		},
	}
	raceClient, err := NewSafeHTTPClient(ClientOptions{
		Policy:       PolicyBalanced,
		ProviderType: store.ProviderTypeOpenAI,
		Resolver:     raceResolver,
	})
	if err != nil {
		t.Fatalf("NewSafeHTTPClient(race): %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			r, err := raceClient.Get("http://api.example.com/v1/models")
			if err != nil {
				errCh <- err
				return
			}
			_ = r.Body.Close()
		}()
		go func() {
			defer wg.Done()
			r, err := raceClient.Get("http://direct.local:" + directURL.Port() + "/v1/models")
			if err != nil {
				errCh <- err
				return
			}
			_ = r.Body.Close()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent request error: %v", err)
	}
}

func TestRedactSecretsAndSafeTruncation(t *testing.T) {
	fakeJWT := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyXzEyMyJ9.fakeSignaturePayload0000"
	fakeOpenAI := "sk-proj-testFakeOpenAIKey00001111"
	fakeAnthropic := "sk-ant-api03-testFakeClaudeKey00001111"
	fakeGemini := "AIzaSyFakeGeminiKey0000111122223333"
	fakeCipher := "v1:YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo="
	fakeBearer := "tok_fake_bearer_secret_9999"

	input := fmt.Sprintf(
		`upstream error: Authorization: Bearer %s, openai=%s, claude=%s, gemini=%s, jwt=%s, cipher=%s, path=/v1/chat/completions`,
		fakeBearer, fakeOpenAI, fakeAnthropic, fakeGemini, fakeJWT, fakeCipher,
	)

	redacted := RedactSecrets(input)

	for _, secret := range []string{fakeBearer, fakeOpenAI, fakeAnthropic, fakeGemini, fakeJWT, fakeCipher} {
		if strings.Contains(redacted, secret) {
			t.Errorf("RedactSecrets leaked secret %q in output: %s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "Bearer [REDACTED]") {
		t.Errorf("expected Bearer [REDACTED] in output: %s", redacted)
	}
	if !strings.Contains(redacted, "path=/v1/chat/completions") {
		t.Errorf("expected non-secret path /v1/chat/completions to remain intact: %s", redacted)
	}

	// Redaction must be idempotent.
	if twice := RedactSecrets(redacted); twice != redacted {
		t.Errorf("RedactSecrets is not idempotent:\nonce:  %s\ntwice: %s", redacted, twice)
	}

	// RedactAndTruncate must redact BEFORE truncating so a boundary-straddling key never leaks its prefix.
	boundaryInput := "prefix " + fakeOpenAI + " trailing"
	truncated := RedactAndTruncate(boundaryInput, 14)
	if strings.Contains(truncated, "sk-") {
		t.Errorf("RedactAndTruncate leaked partial key prefix: %q", truncated)
	}
	if len(truncated) > 14 || !utf8.ValidString(truncated) {
		t.Errorf("RedactAndTruncate violated byte cap or UTF-8 validity: %q (len=%d)", truncated, len(truncated))
	}

	// Multi-byte CJK truncation must never split a UTF-8 rune.
	cjk := "上游接口返回错误：密钥无效且连接被拒绝"
	cjkTrunc := TruncateUTF8(cjk, 16)
	if len(cjkTrunc) > 16 || !utf8.ValidString(cjkTrunc) || !strings.HasSuffix(cjkTrunc, "...") {
		t.Errorf("TruncateUTF8(CJK) invalid: %q (len=%d)", cjkTrunc, len(cjkTrunc))
	}

	// SanitizeURL strips userinfo and query parameters.
	cleanURL := SanitizeURL("https://admin:secret@generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse&key=" + fakeGemini)
	if strings.Contains(cleanURL, "secret") || strings.Contains(cleanURL, fakeGemini) || strings.Contains(cleanURL, "?") {
		t.Errorf("SanitizeURL leaked sensitive info: %q", cleanURL)
	}

	// ReadLimitedBody enforces cap cleanly.
	data, wasTruncated, err := ReadLimitedBody(strings.NewReader("0123456789abcdef"), 10)
	if err != nil || !wasTruncated || string(data) != "0123456789" {
		t.Errorf("ReadLimitedBody = (%q, %v, %v), want (\"0123456789\", true, nil)", string(data), wasTruncated, err)
	}
}

func TestParsePolicyAndAllowlistErrors(t *testing.T) {
	if p, err := ParsePolicy(""); err != nil || p != PolicyBalanced {
		t.Fatalf("ParsePolicy(\"\") = (%q, %v), want (balanced, nil)", p, err)
	}
	if p, err := ParsePolicy("STRICT"); err != nil || p != PolicyStrict {
		t.Fatalf("ParsePolicy(\"STRICT\") = (%q, %v), want (strict, nil)", p, err)
	}
	if _, err := ParsePolicy("unknown_mode"); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("ParsePolicy(invalid) err = %v, want ErrInvalidPolicy", err)
	}

	for _, bad := range []string{
		"http://10.0.0.1",
		"10.0.0.0/99",
		"host.lan:99999",
		"host.lan:0",
		"bad.*.wildcard.lan",
	} {
		if _, err := ParseAllowedPrivateHosts(bad); !errors.Is(err, ErrInvalidAllowlistEntry) {
			t.Errorf("ParseAllowedPrivateHosts(%q) err = %v, want ErrInvalidAllowlistEntry", bad, err)
		}
	}
}
