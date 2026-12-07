package netguard

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TrustClass partitions outbound LLM HTTP transports strictly by SSRF trust domain
// so private-capable providers never share idle sockets with public-strict cloud providers.
type TrustClass string

const (
	// TrustClassPrivateCapable permits loopback/RFC1918/ULA targets (and HTTP) per policy,
	// while still permanently blocking Layer 1 IMDS/link-local/special ranges.
	TrustClassPrivateCapable TrustClass = "private_capable"

	// TrustClassPublicStrict enforces public IPs and HTTPS (unless explicitly allowlisted).
	TrustClassPublicStrict TrustClass = "public_strict"
)

// TrustClassFor returns the SSRF trust domain for (policy, providerType).
// Under PolicyBalanced, at most two domains exist; under PolicyStrict or PolicyAllowPrivate,
// all providers converge onto a single domain.
func TrustClassFor(policy Policy, providerType store.ProviderType) TrustClass {
	if policy == "" {
		policy = PolicyBalanced
	}
	switch policy {
	case PolicyAllowPrivate:
		return TrustClassPrivateCapable
	case PolicyStrict:
		return TrustClassPublicStrict
	default: // PolicyBalanced
		if providerType == store.ProviderTypeOpenAI || providerType == store.ProviderTypeOllamaPro {
			return TrustClassPrivateCapable
		}
		return TrustClassPublicStrict
	}
}

// PoolOption customizes TransportPool construction (primarily for tuning and deterministic tests).
type PoolOption func(*TransportPool)

// WithPoolResolver injects a custom DNS resolver into pooled SafeRoundTrippers.
func WithPoolResolver(r Resolver) PoolOption {
	return func(p *TransportPool) {
		p.resolver = r
	}
}

// WithPoolProxyFunc injects a custom proxy resolver into pooled SafeRoundTrippers.
func WithPoolProxyFunc(fn func(*http.Request) (*url.URL, error)) PoolOption {
	return func(p *TransportPool) {
		p.proxyFunc = fn
	}
}

// WithPoolTLSClientConfig injects a custom TLS configuration into pooled SafeRoundTrippers.
func WithPoolTLSClientConfig(cfg *tls.Config) PoolOption {
	return func(p *TransportPool) {
		if cfg != nil {
			p.tlsCfg = cfg.Clone()
		}
	}
}

// WithPoolResponseHeaderTimeout overrides the default 120s ResponseHeaderTimeout.
func WithPoolResponseHeaderTimeout(d time.Duration) PoolOption {
	return func(p *TransportPool) {
		if d > 0 {
			p.responseHeaderTimeout = d
		}
	}
}

// TransportPool converges outbound LLM HTTP connections into at most two SSRF-isolated
// SafeRoundTripper instances (TrustClassPrivateCapable and TrustClassPublicStrict),
// shared across ClientFactory, ModelFetcher, and CodexOAuthManager.
type TransportPool struct {
	policy                Policy
	allowlist             *Allowlist
	resolver              Resolver
	proxyFunc             func(*http.Request) (*url.URL, error)
	tlsCfg                *tls.Config
	responseHeaderTimeout time.Duration

	mu          sync.Mutex
	transports  map[TrustClass]*SafeRoundTripper
	closed      bool
}

// NewTransportPool validates cfg and creates a shared SSRF-isolated TransportPool.
func NewTransportPool(cfg Config, opts ...PoolOption) (*TransportPool, error) {
	policy := cfg.Policy
	if policy == "" {
		policy = PolicyBalanced
	}
	if !policy.IsValid() {
		return nil, fmt.Errorf("new transport pool: %w", ErrInvalidPolicy)
	}

	var al *Allowlist
	if len(cfg.AllowedPrivateHosts) > 0 {
		var err error
		al, err = ParseAllowedPrivateHosts(cfg.AllowedPrivateHosts...)
		if err != nil {
			return nil, fmt.Errorf("new transport pool: %w", err)
		}
	}

	p := &TransportPool{
		policy:     policy,
		allowlist:  al,
		transports: make(map[TrustClass]*SafeRoundTripper, 2),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p, nil
}

// RoundTripperFor returns the shared SafeRoundTripper for providerType's SSRF trust class,
// creating it lazily on first access.
func (p *TransportPool) RoundTripperFor(providerType store.ProviderType) (*SafeRoundTripper, error) {
	if p == nil {
		return nil, fmt.Errorf("transport pool: nil pool")
	}

	tc := TrustClassFor(p.policy, providerType)

	p.mu.Lock()
	defer p.mu.Unlock()

	if rt, ok := p.transports[tc]; ok {
		return rt, nil
	}

	repProvider := store.ProviderTypeClaude
	if tc == TrustClassPrivateCapable {
		repProvider = store.ProviderTypeOpenAI
	}

	rt, err := NewSafeRoundTripper(ClientOptions{
		Policy:                p.policy,
		ProviderType:          repProvider,
		Allowlist:             p.allowlist,
		Resolver:              p.resolver,
		ProxyFunc:             p.proxyFunc,
		TLSClientConfig:       p.tlsCfg,
		ResponseHeaderTimeout: p.responseHeaderTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("transport pool create round tripper (%s): %w", tc, err)
	}
	p.transports[tc] = rt
	return rt, nil
}

// HTTPClientFor returns a lightweight *http.Client wrapper sharing the pooled SafeRoundTripper
// for providerType, with redirects strictly disabled and the specified overall timeout.
func (p *TransportPool) HTTPClientFor(providerType store.ProviderType, timeout time.Duration) (*http.Client, error) {
	rt, err := p.RoundTripperFor(providerType)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     rt,
		Timeout:       timeout,
		CheckRedirect: DisableRedirects,
	}, nil
}

// HTTPClientForHTTPS returns a lightweight *http.Client sharing the pooled SafeRoundTripper
// while unconditionally enforcing HTTPS (e.g. for OAuth token endpoints even under PolicyAllowPrivate).
func (p *TransportPool) HTTPClientForHTTPS(providerType store.ProviderType, timeout time.Duration) (*http.Client, error) {
	rt, err := p.RoundTripperFor(providerType)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     &httpsEnforcingRoundTripper{base: rt},
		Timeout:       timeout,
		CheckRedirect: DisableRedirects,
	}, nil
}

// PoolSize returns the number of instantiated SafeRoundTripper pools (always <= 2).
func (p *TransportPool) PoolSize() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.transports)
}

// Close closes idle connections on all pooled SafeRoundTrippers.
func (p *TransportPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	rts := make([]*SafeRoundTripper, 0, len(p.transports))
	for _, rt := range p.transports {
		rts = append(rts, rt)
	}
	p.mu.Unlock()

	for _, rt := range rts {
		rt.CloseIdleConnections()
	}
}

type httpsEnforcingRoundTripper struct {
	base *SafeRoundTripper
}

func (r *httpsEnforcingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("https enforcing round trip: %w", ErrInvalidTargetURL)
	}
	if !strings.EqualFold(strings.TrimSpace(req.URL.Scheme), "https") {
		return nil, fmt.Errorf("https enforcing round trip: %w", ErrHTTPSRequired)
	}
	return r.base.RoundTrip(req)
}
