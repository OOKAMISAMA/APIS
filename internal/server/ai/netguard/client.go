package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	DefaultDialTimeout           = 10 * time.Second
	DefaultTLSHandshakeTimeout   = 10 * time.Second
	DefaultResponseHeaderTimeout = 120 * time.Second
	DefaultIdleConnTimeout       = 90 * time.Second
	DefaultExpectContinueTimeout = 1 * time.Second
	DefaultModelsTimeout         = 10 * time.Second
	DefaultMaxIdleConns          = 100
	DefaultMaxIdleConnsPerHost   = 16
	DefaultMaxConnsPerHost       = 64
)

// Resolver abstracts DNS lookup so SafeRoundTripper can be tested deterministically
// against DNS rebinding and private-IP resolution scenarios.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// ClientOptions configures a SafeHTTPClient / SafeRoundTripper.
type ClientOptions struct {
	Policy                Policy
	ProviderType          store.ProviderType
	AllowedPrivateHosts   []string
	Allowlist             *Allowlist // optional pre-parsed allowlist; takes precedence over AllowedPrivateHosts if non-nil
	RequireHTTPS          bool
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	MaxConnsPerHost       int
	Timeout               time.Duration // optional overall client timeout; 0 disables client-wide timeout for streaming
	TLSClientConfig       *tls.Config
	ProxyFunc             func(*http.Request) (*url.URL, error) // defaults to ProxyFromEnvironment
	Resolver              Resolver                              // defaults to net.DefaultResolver
}

// DisableRedirects is a CheckRedirect hook that rejects all 3xx redirects so
// credentials are never forwarded to redirect targets and redirects cannot pivot to IMDS.
func DisableRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

type resolvedProxyCtxKey struct{}

// SafeRoundTripper enforces SSRF validation on every outbound request while preserving
// compatibility with host system proxies (HTTP_PROXY / HTTPS_PROXY / NO_PROXY).
//
// It splits traffic across two dedicated http.Transport pools:
//   - directTransport (Proxy: nil + SafeDialContext validating every resolved IP via addr.Unmap())
//   - proxyTransport (connecting to trusted host proxy with Layer 1 IMDS/link-local blocking)
type SafeRoundTripper struct {
	validator       *Validator
	proxyFunc       func(*http.Request) (*url.URL, error)
	resolver        Resolver
	dialer          *net.Dialer
	directTransport *http.Transport
	proxyTransport  *http.Transport
}

// NewSafeRoundTripper builds a SafeRoundTripper enforcing Layer 1-4 SSRF protections.
func NewSafeRoundTripper(opts ClientOptions) (*SafeRoundTripper, error) {
	policy := opts.Policy
	if policy == "" {
		policy = PolicyBalanced
	}

	al := opts.Allowlist
	if al == nil && len(opts.AllowedPrivateHosts) > 0 {
		var err error
		al, err = ParseAllowedPrivateHosts(opts.AllowedPrivateHosts...)
		if err != nil {
			return nil, fmt.Errorf("new safe round tripper: %w", err)
		}
	}

	validator, err := NewValidator(policy, opts.ProviderType, al, opts.RequireHTTPS)
	if err != nil {
		return nil, fmt.Errorf("new safe round tripper: %w", err)
	}

	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = DefaultTLSHandshakeTimeout
	}
	respHeaderTimeout := opts.ResponseHeaderTimeout
	if respHeaderTimeout <= 0 {
		respHeaderTimeout = DefaultResponseHeaderTimeout
	}
	maxIdleConns := opts.MaxIdleConns
	if maxIdleConns <= 0 {
		maxIdleConns = DefaultMaxIdleConns
	}
	maxIdleConnsPerHost := opts.MaxIdleConnsPerHost
	if maxIdleConnsPerHost <= 0 {
		maxIdleConnsPerHost = DefaultMaxIdleConnsPerHost
	}
	maxConnsPerHost := opts.MaxConnsPerHost
	if maxConnsPerHost <= 0 {
		maxConnsPerHost = DefaultMaxConnsPerHost
	}

	proxyFunc := opts.ProxyFunc
	if proxyFunc == nil {
		proxyFunc = ProxyFromEnvironment
	}
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	rt := &SafeRoundTripper{
		validator: validator,
		proxyFunc: proxyFunc,
		resolver:  resolver,
		dialer: &net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		},
	}

	var tlsCfgDirect *tls.Config
	var tlsCfgProxy *tls.Config
	if opts.TLSClientConfig != nil {
		tlsCfgDirect = opts.TLSClientConfig.Clone()
		tlsCfgProxy = opts.TLSClientConfig.Clone()
	}

	rt.directTransport = &http.Transport{
		Proxy:                 nil,
		DialContext:           rt.SafeDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		MaxConnsPerHost:       maxConnsPerHost,
		IdleConnTimeout:       DefaultIdleConnTimeout,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: respHeaderTimeout,
		ExpectContinueTimeout: DefaultExpectContinueTimeout,
		TLSClientConfig:       tlsCfgDirect,
	}

	rt.proxyTransport = &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if u, ok := req.Context().Value(resolvedProxyCtxKey{}).(*url.URL); ok {
				return u, nil
			}
			return rt.proxyFunc(req)
		},
		DialContext:           rt.safeProxyDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		MaxConnsPerHost:       maxConnsPerHost,
		IdleConnTimeout:       DefaultIdleConnTimeout,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: respHeaderTimeout,
		ExpectContinueTimeout: DefaultExpectContinueTimeout,
		TLSClientConfig:       tlsCfgProxy,
	}

	return rt, nil
}

// NewSafeHTTPClient builds an *http.Client using SafeRoundTripper with redirects disabled.
func NewSafeHTTPClient(opts ClientOptions) (*http.Client, error) {
	rt, err := NewSafeRoundTripper(opts)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     rt,
		Timeout:       opts.Timeout,
		CheckRedirect: DisableRedirects,
	}, nil
}

// CloseIdleConnections closes idle connections on both direct and proxy transports.
func (rt *SafeRoundTripper) CloseIdleConnections() {
	if rt == nil {
		return
	}
	if rt.directTransport != nil {
		rt.directTransport.CloseIdleConnections()
	}
	if rt.proxyTransport != nil {
		rt.proxyTransport.CloseIdleConnections()
	}
}

// RoundTrip validates the target URL, checks ProxyFromEnvironment, and dispatches
// to either the direct transport (with DNS-rebinding-safe dialer) or the proxy transport.
func (rt *SafeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("safe round trip: %w", ErrInvalidTargetURL)
	}

	// Step 1: Always validate target URL before touching direct or proxy transport.
	if err := rt.validator.ValidateTargetURL(req.URL); err != nil {
		return nil, err
	}

	// Step 2: Determine whether a system proxy applies to this request.
	proxyURL, err := rt.proxyFunc(req)
	if err != nil {
		return nil, fmt.Errorf("resolve proxy: %w", err)
	}

	if proxyURL == nil {
		// Direct path: SafeDialContext performs DNS resolution + addr.Unmap() + validation + literal IP connect.
		return rt.directTransport.RoundTrip(req)
	}

	// Proxy path: validate the proxy URL itself (allow loopback/RFC1918, block IMDS/link-local).
	if err := rt.validator.ValidateProxyURL(proxyURL); err != nil {
		return nil, err
	}

	// Secondary local DNS check for non-IP target hostnames when proxying (SEC-14):
	//   - Whenever local DNS resolves the hostname, enforce the full Layer 1 + Layer 2
	//     policy (ValidateResolvedIP) across ALL policies, including PolicyBalanced cloud
	//     providers so private targets cannot bypass SSRF policy via a system proxy.
	//   - When local DNS fails or returns empty, fail closed for PolicyStrict and for
	//     cloud (non-local-capable) providers under PolicyBalanced unless host:port is
	//     explicitly allowlisted.
	host := strings.TrimSpace(req.URL.Hostname())
	normalizedHost := normalizeHostname(host)
	port := effectivePort(strings.ToLower(req.URL.Scheme), req.URL.Port())
	if IsHardBlockedHostname(host) || isNonCanonicalIPLiteral(host) {
		return nil, fmt.Errorf("validate proxied target %q: %w", host, ErrBlockedHost)
	}
	if addr, parseErr := netip.ParseAddr(normalizedHost); parseErr == nil {
		if err := rt.validator.ValidateResolvedIP(normalizedHost, port, addr); err != nil {
			return nil, fmt.Errorf("validate proxied target %q (%s): %w", host, addr.String(), err)
		}
	} else {
		addrs, lookupErr := rt.resolver.LookupNetIP(req.Context(), "ip", host)
		if lookupErr == nil && len(addrs) > 0 {
			for _, addr := range addrs {
				addr = addr.Unmap().WithZone("")
				if err := rt.validator.ValidateResolvedIP(normalizedHost, port, addr); err != nil {
					return nil, fmt.Errorf("validate proxied target %q (%s): %w", host, addr.String(), err)
				}
			}
		} else {
			// R-05 / B-3: Local DNS failure on the proxy path must NEVER bypass Layer 1 hard blocks
			// (cloud metadata hostnames or non-canonical/trailing-dot numeric IP literals), regardless
			// of allowlist entries or local-capable provider mode.
			if IsHardBlockedHostname(host) || isNonCanonicalIPLiteral(host) {
				return nil, fmt.Errorf("validate proxied target %q: %w", host, ErrBlockedHost)
			}
			mustFailClosed := rt.validator.Policy() == PolicyStrict ||
				(rt.validator.Policy() == PolicyBalanced && !rt.validator.IsLocalCapableProvider())
			if mustFailClosed && !rt.validator.AllowsHostPortByAllowlist(normalizedHost, port) {
				return nil, fmt.Errorf("validate proxied target %q: local dns lookup failed (%v): %w", host, lookupErr, ErrPrivateNetworkNotAllowed)
			}
		}
	}

	// Pin the validated proxyURL on the request context to prevent TOCTOU double evaluation.
	proxiedReq := req.Clone(context.WithValue(req.Context(), resolvedProxyCtxKey{}, proxyURL))
	return rt.proxyTransport.RoundTrip(proxiedReq)
}

// SafeDialContext resolves address, validates every resolved IP via addr.Unmap() +
// Layer 1/Layer 2 policy, and connects directly to the validated literal IP to defeat DNS rebinding.
func (rt *SafeRoundTripper) SafeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("safe dial split host/port %q: %w", address, err)
	}
	if IsHardBlockedHostname(host) || isNonCanonicalIPLiteral(host) {
		return nil, fmt.Errorf("safe dial host %q: %w", host, ErrBlockedHost)
	}

	validatedAddrs, err := rt.resolveAndValidateTarget(ctx, host, port)
	if err != nil {
		return nil, err
	}
	return rt.dialValidatedAddrs(ctx, network, port, validatedAddrs)
}

func (rt *SafeRoundTripper) resolveAndValidateTarget(ctx context.Context, host, port string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap().WithZone("")
		if err := rt.validator.ValidateResolvedIP(host, port, addr); err != nil {
			return nil, err
		}
		return []netip.Addr{addr}, nil
	}

	addrs, err := rt.resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("resolve host %q: no ip addresses returned", host)
	}

	validated := make([]netip.Addr, 0, len(addrs))
	for _, rawAddr := range addrs {
		addr := rawAddr.Unmap().WithZone("")
		if err := rt.validator.ValidateResolvedIP(host, port, addr); err != nil {
			return nil, err
		}
		validated = append(validated, addr)
	}
	return validated, nil
}

// safeProxyDialContext dials the configured system proxy server after verifying
// that none of its resolved IPs fall into Layer 1 hard-blocked ranges (IMDS/link-local).
// Loopback and RFC1918 addresses are explicitly permitted for the trusted system proxy itself.
func (rt *SafeRoundTripper) safeProxyDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("proxy dial split host/port %q: %w", address, err)
	}
	if IsHardBlockedHostname(host) {
		return nil, fmt.Errorf("proxy dial host %q: %w", host, ErrBlockedProxy)
	}

	var validated []netip.Addr
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		addr = addr.Unmap().WithZone("")
		if err := rt.validator.ValidateProxyIP(addr); err != nil {
			return nil, err
		}
		validated = []netip.Addr{addr}
	} else {
		addrs, lookupErr := rt.resolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, fmt.Errorf("resolve proxy host %q: %w", host, lookupErr)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("resolve proxy host %q: no ip addresses returned", host)
		}
		validated = make([]netip.Addr, 0, len(addrs))
		for _, rawAddr := range addrs {
			addr := rawAddr.Unmap().WithZone("")
			if err := rt.validator.ValidateProxyIP(addr); err != nil {
				return nil, err
			}
			validated = append(validated, addr)
		}
	}

	return rt.dialValidatedAddrs(ctx, network, port, validated)
}

func (rt *SafeRoundTripper) dialValidatedAddrs(ctx context.Context, network, port string, addrs []netip.Addr) (net.Conn, error) {
	var lastErr error
	for _, addr := range addrs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		conn, err := rt.dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		return nil, errors.New("netguard: no address available to dial")
	}
	return nil, lastErr
}

// ProxyFromEnvironment resolves the proxy URL for req from the current process environment
// (HTTP_PROXY / HTTPS_PROXY / NO_PROXY and lowercase equivalents).
//
// Unlike net/http.ProxyFromEnvironment, this helper evaluates the current environment
// dynamically rather than caching once via sync.Once, making runtime overrides and tests
// deterministic while following standard Go httpproxy semantics.
func ProxyFromEnvironment(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	scheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, nil
	}

	host := strings.TrimSpace(req.URL.Hostname())
	if host == "" {
		return nil, nil
	}
	port := effectivePort(scheme, req.URL.Port())

	// Standard Go httpproxy never proxies localhost or loopback addresses.
	normHost := normalizeHostname(host)
	if normHost == "localhost" {
		return nil, nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap().WithZone("")
		if addr.IsLoopback() {
			return nil, nil
		}
	}

	if matchesNoProxy(normHost, port, getEnvAny("NO_PROXY", "no_proxy")) {
		return nil, nil
	}

	var proxyRaw string
	if scheme == "https" {
		proxyRaw = getEnvAny("HTTPS_PROXY", "https_proxy")
	} else {
		proxyRaw = getEnvAny("HTTP_PROXY", "http_proxy")
	}
	proxyRaw = strings.TrimSpace(proxyRaw)
	if proxyRaw == "" {
		return nil, nil
	}
	if !strings.Contains(proxyRaw, "://") {
		proxyRaw = "http://" + proxyRaw
	}
	u, err := url.Parse(proxyRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url %q: %w", proxyRaw, err)
	}
	return u, nil
}

func getEnvAny(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

func matchesNoProxy(host, port, noProxy string) bool {
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	hostAddr, isIP := parseNormalizedAddr(host)

	for _, raw := range strings.Split(noProxy, ",") {
		entry := strings.ToLower(strings.TrimSpace(raw))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}

		// CIDR match
		if strings.Contains(entry, "/") {
			if isIP {
				if prefix, err := netip.ParsePrefix(entry); err == nil {
					if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
						prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
					}
					if prefix.Contains(hostAddr) {
						return true
					}
				}
			}
			continue
		}

		// Optional host:port match
		entryHost := entry
		entryPort := ""
		if h, p, err := net.SplitHostPort(entry); err == nil {
			entryHost = h
			entryPort = p
		}
		if entryPort != "" && entryPort != port {
			continue
		}

		if entryAddr, ok := parseNormalizedAddr(entryHost); ok {
			if isIP && hostAddr == entryAddr {
				return true
			}
			continue
		}

		entryHost = strings.TrimRight(entryHost, ".")
		if entryHost == "" {
			continue
		}
		if strings.HasPrefix(entryHost, ".") {
			suffix := entryHost
			bare := strings.TrimPrefix(entryHost, ".")
			if host == bare || strings.HasSuffix(host, suffix) {
				return true
			}
		} else if host == entryHost || strings.HasSuffix(host, "."+entryHost) {
			return true
		}
	}
	return false
}

func parseNormalizedAddr(raw string) (netip.Addr, bool) {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(raw), "["), "]")
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap().WithZone(""), true
}
