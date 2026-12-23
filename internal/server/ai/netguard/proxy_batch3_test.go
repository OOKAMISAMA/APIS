package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

func TestBatch3_SEC14_ProxyPathEnforcesBalancedCloudAndStrictDNSFailClosed(t *testing.T) {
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

	t.Run("balanced_cloud_provider_blocks_private_dns_over_proxy", func(t *testing.T) {
		hitsBefore := proxyHits.Load()
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:       PolicyBalanced,
			ProviderType: store.ProviderTypeClaude,
			ProxyFunc:    alwaysProxy,
			Resolver: &stubResolver{
				records: map[string][]netip.Addr{
					"internal.corp": {netip.MustParseAddr("192.168.10.20")},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient: %v", err)
		}
		resp, err := client.Get("https://internal.corp/v1/messages")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrPrivateNetworkNotAllowed) {
			t.Fatalf("SECURITY FAILURE (SEC-14): balanced cloud provider via proxy resolved private IP and got err=%v, want ErrPrivateNetworkNotAllowed", err)
		}
		if proxyHits.Load() != hitsBefore {
			t.Fatalf("proxy was contacted despite private IP block")
		}
	})

	t.Run("balanced_cloud_provider_dns_failure_fails_closed_without_allowlist", func(t *testing.T) {
		hitsBefore := proxyHits.Load()
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:       PolicyBalanced,
			ProviderType: store.ProviderTypeClaude,
			ProxyFunc:    alwaysProxy,
			Resolver: &stubResolver{},
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient: %v", err)
		}
		resp, err := client.Get("https://proxy-only.internal/v1/messages")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrPrivateNetworkNotAllowed) {
			t.Fatalf("SECURITY FAILURE (SEC-14): balanced cloud provider DNS failure via proxy got err=%v, want ErrPrivateNetworkNotAllowed", err)
		}
		if proxyHits.Load() != hitsBefore {
			t.Fatalf("proxy was contacted despite DNS fail-closed")
		}
	})

	t.Run("strict_policy_dns_failure_fails_closed_without_allowlist", func(t *testing.T) {
		hitsBefore := proxyHits.Load()
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:       PolicyStrict,
			ProviderType: store.ProviderTypeOpenAI,
			ProxyFunc:    alwaysProxy,
			Resolver: &stubResolver{},
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient: %v", err)
		}
		resp, err := client.Get("http://proxy-only.internal/v1/chat/completions")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrPrivateNetworkNotAllowed) {
			t.Fatalf("SECURITY FAILURE (SEC-14): strict policy DNS failure via proxy got err=%v, want ErrPrivateNetworkNotAllowed", err)
		}
		if proxyHits.Load() != hitsBefore {
			t.Fatalf("proxy was contacted despite strict DNS fail-closed")
		}
	})

	t.Run("strict_policy_dns_failure_allowed_when_explicitly_allowlisted", func(t *testing.T) {
		hitsBefore := proxyHits.Load()
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:              PolicyStrict,
			ProviderType:        store.ProviderTypeOpenAI,
			AllowedPrivateHosts: []string{"proxy-only.internal:80"},
			ProxyFunc:           alwaysProxy,
			Resolver: &stubResolver{},
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient: %v", err)
		}
		resp, err := client.Get("http://proxy-only.internal/v1/chat/completions")
		if err != nil {
			t.Fatalf("allowlisted host via proxy should succeed even when local DNS fails, got err=%v", err)
		}
		_ = resp.Body.Close()
		if proxyHits.Load() != hitsBefore+1 {
			t.Fatalf("expected proxy to be contacted for allowlisted host")
		}
	})

	t.Run("balanced_local_capable_provider_allows_private_dns_over_proxy", func(t *testing.T) {
		hitsBefore := proxyHits.Load()
		client, err := NewSafeHTTPClient(ClientOptions{
			Policy:       PolicyBalanced,
			ProviderType: store.ProviderTypeOllamaPro,
			ProxyFunc:    alwaysProxy,
			Resolver: &stubResolver{
				records: map[string][]netip.Addr{
					"ollama.lan": {netip.MustParseAddr("192.168.1.50")},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewSafeHTTPClient: %v", err)
		}
		resp, err := client.Get("http://ollama.lan/api/tags")
		if err != nil {
			t.Fatalf("balanced ollama_pro private target via proxy should succeed, got err=%v", err)
		}
		_ = resp.Body.Close()
		if proxyHits.Load() != hitsBefore+1 {
			t.Fatalf("expected proxy to be contacted for balanced ollama_pro")
		}
	})
}

func TestBatch4_R05_ProxyDNSFailureNeverBypassesLayer1HardBlocks(t *testing.T) {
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

	cases := []struct {
		name         string
		policy       Policy
		providerType store.ProviderType
		allowlist    []string
		targetURL    string
	}{
		{
			name:         "allowlisted_wildcard_cannot_bypass_gcp_imds_on_dns_fail",
			policy:       PolicyStrict,
			providerType: store.ProviderTypeOpenAI,
			allowlist:    []string{"*.google.internal", "*.internal"},
			targetURL:    "http://metadata.google.internal/computeMetadata/v1/",
		},
		{
			name:         "allowlisted_wildcard_cannot_bypass_azure_imds_on_dns_fail",
			policy:       PolicyStrict,
			providerType: store.ProviderTypeOpenAI,
			allowlist:    []string{"*.azure.internal", "*.internal"},
			targetURL:    "http://metadata.azure.internal/metadata/instance",
		},
		{
			name:         "local_capable_cannot_bypass_decimal_imds_ip_on_dns_fail",
			policy:       PolicyBalanced,
			providerType: store.ProviderTypeOllamaPro,
			targetURL:    "http://2852039166/latest/meta-data/",
		},
		{
			name:         "allowlisted_cannot_bypass_hex_imds_ip_on_dns_fail",
			policy:       PolicyAllowPrivate,
			providerType: store.ProviderTypeOpenAI,
			allowlist:    []string{"0xa9fea9fe:80"},
			targetURL:    "http://0xa9fea9fe/latest/meta-data/",
		},
		{
			name:         "local_capable_cannot_bypass_octal_imds_ip_on_dns_fail",
			policy:       PolicyBalanced,
			providerType: store.ProviderTypeOllamaPro,
			targetURL:    "http://0251.0376.0251.0376/latest/meta-data/",
		},
		{
			name:         "local_capable_cannot_bypass_short_ipv4_imds_on_dns_fail",
			policy:       PolicyBalanced,
			providerType: store.ProviderTypeOllamaPro,
			targetURL:    "http://169.254.43518/latest/meta-data/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hitsBefore := proxyHits.Load()
			client, err := NewSafeHTTPClient(ClientOptions{
				Policy:              tc.policy,
				ProviderType:        tc.providerType,
				AllowedPrivateHosts: tc.allowlist,
				ProxyFunc:           alwaysProxy,
				Resolver:            &stubResolver{}, // local DNS always fails
			})
			if err != nil {
				t.Fatalf("NewSafeHTTPClient: %v", err)
			}
			resp, err := client.Get(tc.targetURL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("R-05 FAILURE: %s unexpectedly succeeded over proxy", tc.targetURL)
			}
			if !errors.Is(err, ErrBlockedHost) && !errors.Is(err, ErrBlockedIP) {
				t.Fatalf("R-05 FAILURE: %s got err=%v, want ErrBlockedHost or ErrBlockedIP", tc.targetURL, err)
			}
			if proxyHits.Load() != hitsBefore {
				t.Fatalf("R-05 FAILURE: proxy was contacted for hard-blocked target %s", tc.targetURL)
			}
		})
	}
}
