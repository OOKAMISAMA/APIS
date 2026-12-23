package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch5_B3_TrailingDotIPv4BlockedInDirectAndProxyPaths(t *testing.T) {
	t.Parallel()

	var proxyHits atomic.Int32
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(mockProxy.Close)

	proxyURL, err := url.Parse(mockProxy.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	alwaysProxy := func(*http.Request) (*url.URL, error) { return proxyURL, nil }

	targets := []struct {
		name         string
		policy       Policy
		providerType store.ProviderType
		allowlist    []string
		rawURL       string
	}{
		{
			name:         "imds_trailing_dot_allow_private",
			policy:       PolicyAllowPrivate,
			providerType: store.ProviderTypeOllamaPro,
			rawURL:       "http://169.254.169.254./latest/meta-data/",
		},
		{
			name:         "imds_trailing_dot_allowlisted",
			policy:       PolicyStrict,
			providerType: store.ProviderTypeOpenAI,
			allowlist:    []string{"169.254.169.254:80", "169.254.169.254.:80"},
			rawURL:       "http://169.254.169.254./latest/meta-data/",
		},
		{
			name:         "imds_multiple_trailing_dots",
			policy:       PolicyBalanced,
			providerType: store.ProviderTypeOllamaPro,
			rawURL:       "http://169.254.169.254../latest/meta-data/",
		},
		{
			name:         "loopback_trailing_dot_strict",
			policy:       PolicyStrict,
			providerType: store.ProviderTypeOpenAI,
			rawURL:       "http://127.0.0.1./",
		},
		{
			name:         "loopback_trailing_dot_balanced_cloud",
			policy:       PolicyBalanced,
			providerType: store.ProviderTypeClaude,
			rawURL:       "https://127.0.0.1./v1/messages",
		},
	}

	for _, tc := range targets {
		t.Run("Direct_"+tc.name, func(t *testing.T) {
			var al *Allowlist
			if len(tc.allowlist) > 0 {
				var err error
				al, err = ParseAllowedPrivateHosts(tc.allowlist...)
				if err != nil {
					t.Fatalf("ParseAllowedPrivateHosts: %v", err)
				}
			}
			v, err := NewValidator(tc.policy, tc.providerType, al, false)
			if err != nil {
				t.Fatalf("NewValidator: %v", err)
			}
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("url.Parse: %v", err)
			}
			if err := v.ValidateTargetURL(u); err == nil {
				t.Fatalf("B-3 SECURITY FAILURE: ValidateTargetURL(%q) returned nil, want blocked error", tc.rawURL)
			} else if !errors.Is(err, ErrBlockedHost) && !errors.Is(err, ErrBlockedIP) && !errors.Is(err, ErrPrivateNetworkNotAllowed) {
				t.Fatalf("ValidateTargetURL(%q) unexpected err=%v", tc.rawURL, err)
			}
		})

		t.Run("ProxyEmptyDNS_"+tc.name, func(t *testing.T) {
			hitsBefore := proxyHits.Load()
			client, err := NewSafeHTTPClient(ClientOptions{
				Policy:              tc.policy,
				ProviderType:        tc.providerType,
				AllowedPrivateHosts: tc.allowlist,
				ProxyFunc:           alwaysProxy,
				Resolver:            &stubResolver{},
			})
			if err != nil {
				t.Fatalf("NewSafeHTTPClient: %v", err)
			}
			resp, err := client.Get(tc.rawURL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("B-3 SECURITY FAILURE: proxied Get(%q) succeeded with empty DNS stub", tc.rawURL)
			}
			if proxyHits.Load() != hitsBefore {
				t.Fatalf("B-3 SECURITY FAILURE: mock proxy was contacted for %q despite Layer 1 block", tc.rawURL)
			}
		})
	}
}
