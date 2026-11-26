package relay

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Default and hard-limit relay configuration values aligned with Tech Spec
// Section 4.2 and internal/server/api.DefaultRelayMaxConnections.
const (
	DefaultMaxConnections = 32
	MaxAllowedConnections = 1024
	DefaultDialTimeout    = 10 * time.Second
	DefaultKeepAlive      = 30 * time.Second
	DefaultHalfCloseWait  = 5 * time.Second
)

// Sentinel errors returned by relay configuration validation and lifecycle methods.
var (
	ErrRelayDisabled         = errors.New("relay: relay mode is not enabled")
	ErrInvalidListenAddr     = errors.New("relay: invalid listen_addr")
	ErrNonInternalListenAddr = errors.New("relay: listen_addr must be an internal/non-public IP")
	ErrInvalidServerAddr     = errors.New("relay: invalid server.addr")
	ErrInvalidMaxConnections = errors.New("relay: invalid max_connections")
	ErrInvalidTimeout        = errors.New("relay: invalid timeout configuration")
	ErrAlreadyStarted        = errors.New("relay: already started")
	ErrClosed                = errors.New("relay: closed")
)

var (
	// RFC 6598 Shared Address Space (CGNAT / Tailscale / WireGuard overlay range).
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

	// IPv4 limited broadcast address.
	ipv4Broadcast = netip.MustParseAddr("255.255.255.255")
)

// Config configures the directional L4 TCP/TLS blind-forwarding relay.
type Config struct {
	// Enabled must be true to start the relay. Disabled relays fail closed.
	Enabled bool

	// ListenAddr is the internal IP:port literal the relay listens on
	// (e.g., "10.0.0.5:9443" or "127.0.0.1:0" for tests). Wildcard addresses,
	// hostnames, multicast/broadcast, and public IPs are rejected.
	ListenAddr string

	// ServerAddr is the immutable upstream central server address ("host:port")
	// hardcoded from config.yaml server.addr. Every accepted connection is
	// forwarded exclusively to this target without inspecting client bytes.
	ServerAddr string

	// MaxConnections limits concurrent active relayed connections.
	// Zero defaults to DefaultMaxConnections (32). Values < 0 or > 1024 fail validation.
	MaxConnections int

	// DialTimeout bounds outbound TCP dials to ServerAddr. Zero defaults to 10s; < 0 fails validation.
	DialTimeout time.Duration

	// KeepAlive sets the TCP keep-alive period on accepted and upstream TCP sockets.
	// Zero defaults to 30s; negative values explicitly disable TCP keep-alive per net.Dialer semantics.
	KeepAlive time.Duration

	// HalfCloseWait bounds how long a half-closed connection waits for the reverse
	// direction to finish before forcefully closing both sides. Zero defaults to 5s; < 0 fails validation.
	HalfCloseWait time.Duration

	// Logger receives structured operational logs. Nil defaults to a discard logger.
	Logger *slog.Logger
}

type serverTarget struct {
	raw  string
	host string
	port uint16
	isIP bool
	ip   netip.Addr // canonical (zone stripped and unmapped) when isIP is true
}

// Validate checks cfg against all relay security and resource invariants
// without mutating cfg.
func (c Config) Validate() error {
	_, _, _, err := c.validateAndNormalize()
	return err
}

func (c Config) validateAndNormalize() (Config, netip.Addr, serverTarget, error) {
	if !c.Enabled {
		return Config{}, netip.Addr{}, serverTarget{}, ErrRelayDisabled
	}

	if c.MaxConnections == 0 {
		c.MaxConnections = DefaultMaxConnections
	} else if c.MaxConnections < 0 || c.MaxConnections > MaxAllowedConnections {
		return Config{}, netip.Addr{}, serverTarget{}, fmt.Errorf(
			"%w: got %d, allowed range is [1, %d]",
			ErrInvalidMaxConnections, c.MaxConnections, MaxAllowedConnections,
		)
	}

	if c.DialTimeout < 0 {
		return Config{}, netip.Addr{}, serverTarget{}, fmt.Errorf(
			"%w: dial_timeout must be >= 0 (got %v)", ErrInvalidTimeout, c.DialTimeout,
		)
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = DefaultDialTimeout
	}

	if c.KeepAlive == 0 {
		c.KeepAlive = DefaultKeepAlive
	}

	if c.HalfCloseWait < 0 {
		return Config{}, netip.Addr{}, serverTarget{}, fmt.Errorf(
			"%w: half_close_wait must be >= 0 (got %v)", ErrInvalidTimeout, c.HalfCloseWait,
		)
	}
	if c.HalfCloseWait == 0 {
		c.HalfCloseWait = DefaultHalfCloseWait
	}

	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	listenIP, listenPort, err := validateListenAddr(c.ListenAddr)
	if err != nil {
		return Config{}, netip.Addr{}, serverTarget{}, err
	}

	target, err := validateServerAddr(c.ServerAddr, listenIP, listenPort)
	if err != nil {
		return Config{}, netip.Addr{}, serverTarget{}, err
	}

	return c, listenIP, target, nil
}

func validateListenAddr(addr string) (netip.Addr, uint16, error) {
	if addr == "" || containsWhitespaceOrControl(addr) {
		return netip.Addr{}, 0, fmt.Errorf("%w: must be a non-empty ip:port literal without whitespace", ErrInvalidListenAddr)
	}
	if strings.ContainsAny(addr, "/?#@\\") {
		return netip.Addr{}, 0, fmt.Errorf("%w: URL delimiters are not allowed (%q)", ErrInvalidListenAddr, addr)
	}

	bracketed := strings.HasPrefix(addr, "[")
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("%w: %v", ErrInvalidListenAddr, err)
	}
	if host == "" {
		return netip.Addr{}, 0, fmt.Errorf("%w: missing IP address", ErrInvalidListenAddr)
	}

	port, err := parseStrictPort(portStr, true)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("%w: %v", ErrInvalidListenAddr, err)
	}

	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("%w: host %q must be an IP literal, not a hostname or wildcard", ErrInvalidListenAddr, host)
	}
	if bracketed && !ip.Is6() {
		return netip.Addr{}, 0, fmt.Errorf("%w: brackets are only valid around IPv6 literals (%q)", ErrInvalidListenAddr, addr)
	}

	// Strip zone BEFORE Unmap so zoned unspecified addresses (e.g. "::%eth0")
	// and IPv4-mapped IPv6 addresses (e.g. "::ffff:0.0.0.0") cannot bypass checks.
	canonical := ip.WithZone("").Unmap()

	if ip.Zone() != "" {
		if !(ip.Is6() && !ip.Is4In6() && canonical.IsLinkLocalUnicast()) {
			return netip.Addr{}, 0, fmt.Errorf("%w: zone identifier is only allowed on IPv6 link-local unicast addresses (%q)", ErrInvalidListenAddr, host)
		}
	}

	if canonical.IsUnspecified() {
		return netip.Addr{}, 0, fmt.Errorf("%w: wildcard/unspecified address %q is forbidden", ErrInvalidListenAddr, host)
	}
	if isMulticastOrBroadcast(canonical) {
		return netip.Addr{}, 0, fmt.Errorf("%w: multicast or broadcast address %q is forbidden", ErrInvalidListenAddr, host)
	}
	if !isAllowedInternalIP(canonical) {
		return netip.Addr{}, 0, fmt.Errorf("%w: %w (%s)", ErrInvalidListenAddr, ErrNonInternalListenAddr, ip)
	}

	return ip, port, nil
}

func validateServerAddr(addr string, listenIP netip.Addr, listenPort uint16) (serverTarget, error) {
	if addr == "" || containsWhitespaceOrControl(addr) {
		return serverTarget{}, fmt.Errorf("%w: must be a non-empty host:port without whitespace", ErrInvalidServerAddr)
	}
	if strings.Contains(addr, "://") {
		return serverTarget{}, fmt.Errorf("%w: URL scheme is not allowed (%q)", ErrInvalidServerAddr, addr)
	}
	if strings.ContainsAny(addr, "/?#@\\") {
		return serverTarget{}, fmt.Errorf("%w: URL path, query, fragment, or userinfo delimiters are not allowed (%q)", ErrInvalidServerAddr, addr)
	}

	bracketed := strings.HasPrefix(addr, "[")
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return serverTarget{}, fmt.Errorf("%w: %v", ErrInvalidServerAddr, err)
	}
	if host == "" {
		return serverTarget{}, fmt.Errorf("%w: missing host", ErrInvalidServerAddr)
	}

	port, err := parseStrictPort(portStr, false)
	if err != nil {
		return serverTarget{}, fmt.Errorf("%w: %v", ErrInvalidServerAddr, err)
	}

	target := serverTarget{
		raw:  addr,
		host: host,
		port: port,
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		if bracketed && !ip.Is6() {
			return serverTarget{}, fmt.Errorf("%w: brackets are only valid around IPv6 literals (%q)", ErrInvalidServerAddr, addr)
		}
		canonical := ip.WithZone("").Unmap()
		if ip.Zone() != "" {
			if !(ip.Is6() && !ip.Is4In6() && canonical.IsLinkLocalUnicast()) {
				return serverTarget{}, fmt.Errorf("%w: zone identifier is only allowed on IPv6 link-local unicast addresses (%q)", ErrInvalidServerAddr, host)
			}
		}
		if canonical.IsUnspecified() {
			return serverTarget{}, fmt.Errorf("%w: unspecified target IP %q is forbidden", ErrInvalidServerAddr, host)
		}
		if isMulticastOrBroadcast(canonical) {
			return serverTarget{}, fmt.Errorf("%w: multicast or broadcast target IP %q is forbidden", ErrInvalidServerAddr, host)
		}
		target.isIP = true
		target.ip = canonical
	} else {
		if bracketed {
			return serverTarget{}, fmt.Errorf("%w: brackets are only valid around IPv6 literals (%q)", ErrInvalidServerAddr, addr)
		}
		if err := validateDNSHostname(host); err != nil {
			return serverTarget{}, fmt.Errorf("%w: %v", ErrInvalidServerAddr, err)
		}
	}

	if isSelfLoop(target, listenIP, listenPort) {
		return serverTarget{}, fmt.Errorf("%w: server.addr %q points to relay listen_addr", ErrInvalidServerAddr, addr)
	}

	return target, nil
}

func isSelfLoop(target serverTarget, listenIP netip.Addr, listenPort uint16) bool {
	if listenPort == 0 || target.port != listenPort {
		return false
	}
	listenCanonical := listenIP.WithZone("").Unmap()
	if target.isIP {
		return target.ip == listenCanonical
	}
	if listenCanonical.IsLoopback() {
		trimmed := strings.ToLower(strings.TrimSuffix(target.host, "."))
		if trimmed == "localhost" || strings.HasSuffix(trimmed, ".localhost") {
			return true
		}
	}
	return false
}

func isAllowedInternalIP(canonical netip.Addr) bool {
	return canonical.IsPrivate() ||
		canonical.IsLoopback() ||
		canonical.IsLinkLocalUnicast() ||
		cgnatPrefix.Contains(canonical)
}

func isMulticastOrBroadcast(canonical netip.Addr) bool {
	return canonical.IsMulticast() ||
		canonical.IsInterfaceLocalMulticast() ||
		canonical.IsLinkLocalMulticast() ||
		canonical == ipv4Broadcast
}

func parseStrictPort(raw string, allowZero bool) (uint16, error) {
	if raw == "" {
		return 0, errors.New("empty port")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, fmt.Errorf("invalid port %q: must contain only ASCII digits", raw)
		}
	}
	if len(raw) > 1 && raw[0] == '0' {
		return 0, fmt.Errorf("invalid port %q: leading zeros are not allowed", raw)
	}
	v, err := strconv.ParseUint(raw, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid port %q: %w", raw, err)
	}
	if v == 0 && !allowZero {
		return 0, errors.New("port 0 is not allowed")
	}
	return uint16(v), nil
}

func validateDNSHostname(host string) error {
	name := strings.TrimSuffix(host, ".")
	if name == "" || len(name) > 253 {
		return fmt.Errorf("invalid hostname %q", host)
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("invalid hostname label %q in %q", label, host)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("invalid hostname label %q in %q: cannot start or end with '-'", label, host)
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-') {
				return fmt.Errorf("invalid character %q in hostname %q", ch, host)
			}
		}
	}
	// Reject all-numeric or hex-literal final labels (prevents octal/decimal/hex
	// IPv4 bypasses such as "00.0.0.0", "0177.0.0.1", "2130706433", "0", "0x0",
	// or "0x0.0x0.0x0.0x0" that some OS resolvers interpret as IPv4 literals).
	last := labels[len(labels)-1]
	if isAllDigits(last) || isHexLiteral(last) {
		return fmt.Errorf("invalid hostname %q: top-level label cannot be numeric", host)
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexLiteral(s string) bool {
	if len(s) < 3 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return false
	}
	for i := 2; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

func containsWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
