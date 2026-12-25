package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// EnvSSRFPolicy configures the outbound LLM SSRF policy ("balanced", "strict", "allow_private").
	EnvSSRFPolicy = "APIS_LLM_SSRF_POLICY"
	// EnvAllowedPrivateHosts configures a comma-separated allowlist of private CIDRs, IPs, hostnames, or host:port targets.
	EnvAllowedPrivateHosts = "APIS_LLM_ALLOWED_PRIVATE_HOSTS"
)

var (
	ErrInvalidPolicy            = errors.New("netguard: invalid ssrf policy")
	ErrInvalidAllowlistEntry    = errors.New("netguard: invalid allowed private host entry")
	ErrInvalidTargetURL         = errors.New("netguard: invalid target url")
	ErrBlockedScheme            = errors.New("netguard: url scheme is not allowed")
	ErrUserinfoNotAllowed       = errors.New("netguard: url userinfo is not allowed")
	ErrBlockedHost              = errors.New("netguard: target hostname is blocked")
	ErrBlockedIP                = errors.New("netguard: target ip is in hard-blocked range")
	ErrPrivateNetworkNotAllowed = errors.New("netguard: private network target is not allowed by policy")
	ErrHTTPSRequired            = errors.New("netguard: https scheme is required for this provider")
	ErrBlockedProxy             = errors.New("netguard: proxy address is blocked")
)

// Policy controls private/loopback network access for outbound LLM requests.
// Layer 1 hard-blocked destinations (IMDS, link-local, unspecified, multicast, reserved)
// are ALWAYS blocked regardless of Policy.
type Policy string

const (
	// PolicyBalanced allows loopback/RFC1918/ULA for ollama_pro and openai,
	// while requiring public IPs + HTTPS for cloud providers unless explicitly allowlisted.
	PolicyBalanced Policy = "balanced"
	// PolicyStrict denies all loopback/RFC1918/CGNAT/ULA targets for every provider
	// unless explicitly matched by AllowedPrivateHosts.
	PolicyStrict Policy = "strict"
	// PolicyAllowPrivate allows loopback/RFC1918/CGNAT/ULA targets for all providers,
	// while still permanently blocking Layer 1 IMDS/link-local/special ranges.
	PolicyAllowPrivate Policy = "allow_private"
)

// IsValid reports whether p is a recognized Policy value.
func (p Policy) IsValid() bool {
	switch p {
	case PolicyBalanced, PolicyStrict, PolicyAllowPrivate:
		return true
	default:
		return false
	}
}

// ParsePolicy parses raw into a Policy, defaulting empty strings to PolicyBalanced.
func ParsePolicy(raw string) (Policy, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if normalized == "" {
		return PolicyBalanced, nil
	}
	p := Policy(normalized)
	if !p.IsValid() {
		return "", fmt.Errorf("parse policy %q: %w", raw, ErrInvalidPolicy)
	}
	return p, nil
}

// Config captures global netguard policy settings typically loaded from environment variables.
type Config struct {
	Policy              Policy
	AllowedPrivateHosts []string
}

// ConfigFromEnv loads netguard Config from APIS_LLM_SSRF_POLICY and APIS_LLM_ALLOWED_PRIVATE_HOSTS.
func ConfigFromEnv() (Config, error) {
	policy, err := ParsePolicy(os.Getenv(EnvSSRFPolicy))
	if err != nil {
		return Config{}, err
	}
	rawHosts := strings.TrimSpace(os.Getenv(EnvAllowedPrivateHosts))
	var entries []string
	if rawHosts != "" {
		for _, part := range strings.Split(rawHosts, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				entries = append(entries, trimmed)
			}
		}
		if _, err := ParseAllowedPrivateHosts(entries...); err != nil {
			return Config{}, err
		}
	}
	return Config{
		Policy:              policy,
		AllowedPrivateHosts: entries,
	}, nil
}

// Layer 1 Hard Denylist IP ranges (always checked after addr = addr.Unmap().WithZone("")).
var hardBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),      // IPv4 link-local & AWS/GCP/Azure/DigitalOcean IMDS
	netip.MustParsePrefix("100.100.100.200/32"),  // Alibaba Cloud ECS IMDS
	netip.MustParsePrefix("fe80::/10"),           // IPv6 link-local
	netip.MustParsePrefix("fd00:ec2::254/128"),   // AWS IPv6 IMDS
	netip.MustParsePrefix("fd20:ce::254/128"),    // GCP IPv6 metadata
	netip.MustParsePrefix("fd00:c1::a9fe:a9fe/128"), // OCI IPv6 metadata
	netip.MustParsePrefix("64:ff9b::/96"),        // NAT64 Well-Known Prefix (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"),      // NAT64 Local-Use Prefix (RFC 8215)
	netip.MustParsePrefix("2002::/16"),           // 6to4 IPv6 transition prefix (RFC 3056)
	netip.MustParsePrefix("2001::/32"),           // Teredo IPv6 transition prefix (RFC 4380)
	netip.MustParsePrefix("0.0.0.0/8"),           // IPv4 unspecified / "this network"
	netip.MustParsePrefix("::/128"),              // IPv6 unspecified
	netip.MustParsePrefix("224.0.0.0/4"),         // IPv4 multicast
	netip.MustParsePrefix("ff00::/8"),            // IPv6 multicast
	netip.MustParsePrefix("240.0.0.0/4"),         // IPv4 reserved / limited broadcast
}

// Deprecated IPv4-compatible IPv6 prefix (::/96) — hard-blocked for all addresses
// except ::1 (loopback), which is governed by Layer 2 loopback policy.
var (
	ipv4CompatibleV6Prefix = netip.MustParsePrefix("::/96")
	ipv6LoopbackAddr       = netip.MustParseAddr("::1")
)

// Private / internal network ranges governed by Layer 2 Policy.
var (
	loopbackPrefixes = []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
	}
	rfc1918AndULAPrefixes = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("fc00::/7"),
	}
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
)

var hardBlockedHostnames = map[string]struct{}{
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"metadata.azure.internal":    {},
	"metadata.aws.internal":      {},
	"metadata.tencentyun.com":    {},
	"metadata.packet.net":        {},
	"metadata.platformequinix.com": {},
	"metadata":                   {},
	"instance-data":              {},
}

// NormalizeAddr canonicalizes addr by unmapping IPv4-mapped IPv6 addresses
// (e.g., ::ffff:169.254.169.254 -> 169.254.169.254) and clearing any IPv6 zone ID.
func NormalizeAddr(addr netip.Addr) netip.Addr {
	if !addr.IsValid() {
		return addr
	}
	return addr.Unmap().WithZone("")
}

// IsHardBlockedHostname reports whether host is a permanently blocked cloud metadata hostname.
func IsHardBlockedHostname(host string) bool {
	h := normalizeHostname(host)
	if h == "" {
		return false
	}
	if _, blocked := hardBlockedHostnames[h]; blocked {
		return true
	}
	for _, suffix := range []string{
		".metadata.google.internal",
		".metadata.goog",
		".metadata.azure.internal",
		".metadata.aws.internal",
		".metadata.tencentyun.com",
	} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// isNonCanonicalIPLiteral detects non-canonical numeric IP representations
// (decimal integer like 2852039166, hex like 0xa9fea9fe, octal like 0251.0376.0251.0376,
// 2/3-part shorthand like 169.254.43518, or trailing-dot numeric IPs like 169.254.169.254.)
// that raw netip.ParseAddr rejects as non-IP hostnames but upstream HTTP proxies / resolvers
// may still parse into Layer 1 / private IPs (R-05 / B-3).
func isNonCanonicalIPLiteral(host string) bool {
	trimmed := strings.TrimSpace(host)
	h := normalizeHostname(trimmed)
	if h == "" {
		return false
	}
	if _, err := netip.ParseAddr(h); err == nil {
		// Reject trailing-dot IP literals such as "169.254.169.254." or "127.0.0.1.".
		return strings.HasSuffix(trimmed, ".")
	}
	parts := strings.Split(h, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.ParseUint(p, 0, 64); err != nil {
			return false
		}
	}
	return true
}

// IsHardBlockedIP reports whether addr falls in the unbypassable Layer 1 denylist.
// It always executes addr = addr.Unmap() before range checks to defeat IPv4-mapped IPv6 bypasses.
func IsHardBlockedIP(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return true
	}
	if ipv4CompatibleV6Prefix.Contains(addr) && addr != ipv6LoopbackAddr {
		return true
	}
	for _, prefix := range hardBlockedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// IsPrivateOrSpecialIP reports whether addr is a loopback, RFC1918, ULA, or CGNAT address.
// It always executes addr = addr.Unmap() before range checks.
func IsPrivateOrSpecialIP(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return true
	}
	if isLoopbackOrRFC1918OrULA(addr) {
		return true
	}
	return cgnatPrefix.Contains(addr)
}

func isLoopbackOrRFC1918OrULA(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	for _, prefix := range loopbackPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	for _, prefix := range rfc1918AndULAPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func normalizeHostname(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.ToLower(h)
	h = strings.TrimRight(h, ".")
	return h
}

type allowlistHostPort struct {
	host     string
	wildcard bool // true if pattern was "*.domain"
	addr     netip.Addr
	port     string // empty means any port
}

// Allowlist matches explicitly permitted private network targets (CIDRs, IPs, hostnames, and host:port).
// Entries in an Allowlist can NEVER bypass Layer 1 hard-blocked hostnames or IP ranges.
type Allowlist struct {
	prefixes []netip.Prefix
	entries  []allowlistHostPort
}

// ParseAllowedPrivateHostsCSV parses a comma-separated list of allowed private hosts.
func ParseAllowedPrivateHostsCSV(raw string) (*Allowlist, error) {
	if strings.TrimSpace(raw) == "" {
		return &Allowlist{}, nil
	}
	return ParseAllowedPrivateHosts(strings.Split(raw, ",")...)
}

// ParseAllowedPrivateHosts parses CIDR ranges, bare IPs, hostnames, and host:port entries.
func ParseAllowedPrivateHosts(rawEntries ...string) (*Allowlist, error) {
	al := &Allowlist{}
	for _, raw := range rawEntries {
		// Also split comma-separated elements if a caller passes combined strings.
		for _, part := range strings.Split(raw, ",") {
			entry := strings.TrimSpace(part)
			if entry == "" {
				continue
			}
			if err := al.addEntry(entry); err != nil {
				return nil, err
			}
		}
	}
	return al, nil
}

func (a *Allowlist) addEntry(entry string) error {
	if strings.Contains(entry, "://") {
		return fmt.Errorf("entry %q must not include scheme: %w", entry, ErrInvalidAllowlistEntry)
	}

	// 1. CIDR prefix (e.g., 10.0.0.0/8, 192.168.1.0/24, fd00::/8)
	if strings.Contains(entry, "/") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return fmt.Errorf("invalid cidr %q: %w", entry, ErrInvalidAllowlistEntry)
		}
		// Canonicalize IPv4-mapped IPv6 prefixes when possible.
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		a.prefixes = append(a.prefixes, prefix.Masked())
		return nil
	}

	// 2. Bare IP literal (IPv4 or IPv6, with or without brackets)
	trimmedBrackets := strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]")
	if addr, err := netip.ParseAddr(trimmedBrackets); err == nil {
		addr = addr.Unmap().WithZone("")
		a.prefixes = append(a.prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		return nil
	}

	// 3. host:port (supports IPv4:port, [IPv6]:port, hostname:port, *.domain:port)
	if host, port, err := net.SplitHostPort(entry); err == nil {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("invalid port in %q: %w", entry, ErrInvalidAllowlistEntry)
		}
		return a.addHostEntry(host, strconv.Itoa(portNum), entry)
	}

	// 4. Bare hostname (e.g., ollama.internal, host.docker.internal, *.corp.local)
	if strings.Contains(entry, ":") {
		// Unbracketed colon that failed both ParseAddr and SplitHostPort is malformed.
		return fmt.Errorf("malformed host:port %q: %w", entry, ErrInvalidAllowlistEntry)
	}
	return a.addHostEntry(entry, "", entry)
}

func (a *Allowlist) addHostEntry(host, port, original string) error {
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap().WithZone("")
		a.entries = append(a.entries, allowlistHostPort{
			addr: addr,
			port: port,
		})
		return nil
	}

	norm := normalizeHostname(host)
	if norm == "" || strings.ContainsAny(norm, " \t\r\n/@?#") {
		return fmt.Errorf("invalid hostname %q: %w", original, ErrInvalidAllowlistEntry)
	}

	wildcard := false
	if strings.HasPrefix(norm, "*.") {
		norm = strings.TrimPrefix(norm, "*.")
		if norm == "" || strings.Contains(norm, "*") {
			return fmt.Errorf("invalid wildcard hostname %q: %w", original, ErrInvalidAllowlistEntry)
		}
		wildcard = true
	} else if strings.Contains(norm, "*") {
		return fmt.Errorf("invalid wildcard hostname %q: %w", original, ErrInvalidAllowlistEntry)
	}

	a.entries = append(a.entries, allowlistHostPort{
		host:     norm,
		wildcard: wildcard,
		port:     port,
	})
	return nil
}

// IsEmpty reports whether the allowlist contains no rules.
func (a *Allowlist) IsEmpty() bool {
	return a == nil || (len(a.prefixes) == 0 && len(a.entries) == 0)
}

// MatchesHostPort reports whether (host, port) matches a hostname or literal-IP allowlist rule.
// Layer 1 hard-blocked hostnames, non-canonical numeric IP literals, and hard-blocked IPs
// are NEVER matched by an allowlist.
func (a *Allowlist) MatchesHostPort(host, port string) bool {
	if a.IsEmpty() {
		return false
	}
	if IsHardBlockedHostname(host) || isNonCanonicalIPLiteral(host) {
		return false
	}
	if addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")); err == nil {
		if IsHardBlockedIP(addr) {
			return false
		}
		return a.MatchesIPPort(addr, port)
	}
	norm := normalizeHostname(host)
	if norm == "" {
		return false
	}
	for _, entry := range a.entries {
		if entry.addr.IsValid() {
			continue
		}
		if entry.port != "" && entry.port != port {
			continue
		}
		if entry.wildcard {
			if strings.HasSuffix(norm, "."+entry.host) {
				return true
			}
		} else if norm == entry.host {
			return true
		}
	}
	return false
}

// MatchesIPPort reports whether (addr, port) matches a CIDR, IP, or IP:port allowlist rule.
func (a *Allowlist) MatchesIPPort(addr netip.Addr, port string) bool {
	if a.IsEmpty() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	for _, prefix := range a.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	for _, entry := range a.entries {
		if !entry.addr.IsValid() {
			continue
		}
		if entry.port != "" && entry.port != port {
			continue
		}
		if entry.addr == addr {
			return true
		}
	}
	return false
}

// Matches reports whether either the hostname or resolved IP matches the allowlist for port.
func (a *Allowlist) Matches(host string, addr netip.Addr, port string) bool {
	if a.IsEmpty() {
		return false
	}
	if addr.IsValid() && a.MatchesIPPort(addr, port) {
		return true
	}
	if host != "" && a.MatchesHostPort(host, port) {
		return true
	}
	return false
}

// Validator evaluates target URLs, resolved IPs, and proxy addresses against
// Layer 1 Hard Denylist and Layer 2 SSRF Policy.
type Validator struct {
	policy       Policy
	providerType store.ProviderType
	allowlist    *Allowlist
	requireHTTPS bool
}

// NewValidator creates a Validator for the given policy, provider type, and allowlist.
func NewValidator(policy Policy, providerType store.ProviderType, allowlist *Allowlist, requireHTTPS bool) (*Validator, error) {
	if policy == "" {
		policy = PolicyBalanced
	}
	if !policy.IsValid() {
		return nil, fmt.Errorf("new validator: %q: %w", policy, ErrInvalidPolicy)
	}
	return &Validator{
		policy:       policy,
		providerType: providerType,
		allowlist:    allowlist,
		requireHTTPS: requireHTTPS,
	}, nil
}

// Policy returns the configured SSRF policy.
func (v *Validator) Policy() Policy {
	return v.policy
}

// ValidateTargetURL validates scheme, userinfo, metadata hostnames, HTTPS requirements,
// and (for literal IP hosts) IP ranges before any network connection or proxy forwarding.
func (v *Validator) ValidateTargetURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("validate target url: nil url: %w", ErrInvalidTargetURL)
	}

	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("validate target url: scheme %q: %w", u.Scheme, ErrBlockedScheme)
	}
	if u.User != nil {
		return fmt.Errorf("validate target url: %w", ErrUserinfoNotAllowed)
	}

	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("validate target url: empty host: %w", ErrInvalidTargetURL)
	}
	normalizedHost := normalizeHostname(host)
	if normalizedHost == "" {
		return fmt.Errorf("validate target url: empty host: %w", ErrInvalidTargetURL)
	}
	if IsHardBlockedHostname(host) || isNonCanonicalIPLiteral(host) {
		return fmt.Errorf("validate target url: host %q: %w", host, ErrBlockedHost)
	}

	port := effectivePort(scheme, u.Port())

	// If host (after trailing-dot normalization) is an IP literal, enforce both Layer 1 and Layer 2 immediately.
	if addr, err := netip.ParseAddr(normalizedHost); err == nil {
		if err := v.ValidateResolvedIP(normalizedHost, port, addr); err != nil {
			return err
		}
	}

	// Enforce HTTPS when required by explicit option or cloud provider policy.
	if scheme != "https" {
		if v.requireHTTPS {
			return fmt.Errorf("validate target url: %w", ErrHTTPSRequired)
		}
		if v.requiresHTTPSByPolicy(host, port) {
			return fmt.Errorf("validate target url: provider %q requires https: %w", v.providerType, ErrHTTPSRequired)
		}
	}

	return nil
}

func (v *Validator) requiresHTTPSByPolicy(host, port string) bool {
	if v.policy == PolicyAllowPrivate {
		return false
	}
	if v.isLocalCapableProvider() {
		return false
	}
	// Cloud providers in balanced/strict mode require HTTPS unless explicitly allowlisted
	// (e.g., an internal corporate reverse proxy on HTTP).
	if v.allowlist != nil && v.allowlist.MatchesHostPort(host, port) {
		return false
	}
	return true
}

func (v *Validator) isLocalCapableProvider() bool {
	return v.providerType == store.ProviderTypeOllamaPro || v.providerType == store.ProviderTypeOpenAI
}

// IsLocalCapableProvider reports whether the configured provider type is allowed
// to access loopback/RFC1918/ULA targets under PolicyBalanced.
func (v *Validator) IsLocalCapableProvider() bool {
	return v.isLocalCapableProvider()
}

// AllowsHostPortByAllowlist reports whether host:port explicitly matches the
// configured private-host allowlist.
func (v *Validator) AllowsHostPortByAllowlist(host, port string) bool {
	return v.allowlist != nil && v.allowlist.MatchesHostPort(host, port)
}

// ValidateResolvedIP validates a target IP (from literal URL or DNS resolution) against
// Layer 1 Hard Denylist and Layer 2 Policy/Allowlist.
// It always executes addr = addr.Unmap() first to prevent IPv4-mapped IPv6 bypasses.
func (v *Validator) ValidateResolvedIP(host, port string, addr netip.Addr) error {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() || IsHardBlockedIP(addr) {
		return fmt.Errorf("validate ip %s: %w", addr.String(), ErrBlockedIP)
	}

	if !IsPrivateOrSpecialIP(addr) {
		return nil
	}

	// Explicit allowlist permits private targets (Layer 1 hard denylist already ran above).
	if v.allowlist != nil && v.allowlist.Matches(host, addr, port) {
		return nil
	}

	switch v.policy {
	case PolicyAllowPrivate:
		return nil
	case PolicyBalanced:
		if v.isLocalCapableProvider() && isLoopbackOrRFC1918OrULA(addr) {
			return nil
		}
		return fmt.Errorf("validate ip %s for provider %q (policy=%s): %w", addr.String(), v.providerType, v.policy, ErrPrivateNetworkNotAllowed)
	case PolicyStrict:
		return fmt.Errorf("validate ip %s (policy=%s): %w", addr.String(), v.policy, ErrPrivateNetworkNotAllowed)
	default:
		return fmt.Errorf("validate ip %s: %w", addr.String(), ErrInvalidPolicy)
	}
}

// ValidateProxyURL validates the configured system proxy URL itself.
// Trusted host proxies are allowed to reside on loopback/RFC1918, but IMDS/link-local
// and metadata hostnames remain permanently blocked.
func (v *Validator) ValidateProxyURL(proxyURL *url.URL) error {
	if proxyURL == nil {
		return nil
	}
	scheme := strings.ToLower(strings.TrimSpace(proxyURL.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("validate proxy url: unsupported scheme %q: %w", proxyURL.Scheme, ErrBlockedProxy)
	}
	host := strings.TrimSpace(proxyURL.Hostname())
	normalizedHost := normalizeHostname(host)
	if host == "" || normalizedHost == "" {
		return fmt.Errorf("validate proxy url: empty host: %w", ErrBlockedProxy)
	}
	if IsHardBlockedHostname(host) || isNonCanonicalIPLiteral(host) {
		return fmt.Errorf("validate proxy url: host %q: %w", host, ErrBlockedProxy)
	}
	if addr, err := netip.ParseAddr(normalizedHost); err == nil {
		return v.ValidateProxyIP(addr)
	}
	return nil
}

// ValidateProxyIP validates a resolved IP of the system proxy server.
// Loopback and RFC1918 are permitted for trusted local/LAN proxies, while Layer 1
// hard-blocked ranges (IMDS, link-local, unspecified, multicast, reserved) are blocked.
func (v *Validator) ValidateProxyIP(addr netip.Addr) error {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() || IsHardBlockedIP(addr) {
		return fmt.Errorf("validate proxy ip %s: %w", addr.String(), ErrBlockedProxy)
	}
	return nil
}

func effectivePort(scheme, rawPort string) string {
	if rawPort != "" {
		return rawPort
	}
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}
