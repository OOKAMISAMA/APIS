package hub

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
)

// Sentinel errors returned by relay listen address validation.
var (
	ErrInvalidRelayListenAddr     = errors.New("hub: invalid relay listen_addr")
	ErrNonInternalRelayListenAddr = errors.New("hub: relay listen_addr must be an internal/non-public IP")
	ErrRelaySelfLoop              = errors.New("hub: relay listen_addr loops back to server.addr")
)

var (
	relayCGNATPrefix   = netip.MustParsePrefix("100.64.0.0/10")
	relayIPv4Broadcast = netip.MustParseAddr("255.255.255.255")
)

// ValidateRelayListenAddr enforces the Relay Security Rule (AGENTS.md Section 4)
// aligned with internal/agent/relay/config.go, while requiring a non-zero
// production port in [1, 65535].
func ValidateRelayListenAddr(addr string) error {
	_, _, err := parseRelayListenAddr(addr)
	return err
}

// ValidateRelayNotSelfLoop verifies that listenAddr does not point back to the
// relay's immutable upstream serverAddr target.
func ValidateRelayNotSelfLoop(listenAddr, serverAddr string) error {
	listenIP, listenPort, err := parseRelayListenAddr(listenAddr)
	if err != nil {
		return err
	}

	serverAddr = strings.TrimSpace(serverAddr)
	if serverAddr == "" {
		return nil
	}
	srvHost, srvPortStr, err := net.SplitHostPort(serverAddr)
	if err != nil {
		return nil
	}
	srvPort, err := parseStrictRelayPort(srvPortStr)
	if err != nil || srvPort != listenPort {
		return nil
	}

	listenCanonical := listenIP.WithZone("").Unmap()
	if srvIP, err := netip.ParseAddr(srvHost); err == nil {
		if srvIP.WithZone("").Unmap() == listenCanonical {
			return fmt.Errorf("%w: listen_addr %q matches server.addr %q", ErrRelaySelfLoop, listenAddr, serverAddr)
		}
		return nil
	}
	if listenCanonical.IsLoopback() {
		trimmed := strings.ToLower(strings.TrimSuffix(srvHost, "."))
		if trimmed == "localhost" || strings.HasSuffix(trimmed, ".localhost") {
			return fmt.Errorf("%w: loopback listen_addr %q loops back to %q", ErrRelaySelfLoop, listenAddr, serverAddr)
		}
	}
	return nil
}

func parseRelayListenAddr(addr string) (netip.Addr, uint16, error) {
	if addr == "" || containsRelayWhitespaceOrControl(addr) {
		return netip.Addr{}, 0, fmt.Errorf("%w: must be a non-empty ip:port literal without whitespace", ErrInvalidRelayListenAddr)
	}
	if strings.ContainsAny(addr, "/?#@\\") {
		return netip.Addr{}, 0, fmt.Errorf("%w: URL delimiters are not allowed (%q)", ErrInvalidRelayListenAddr, addr)
	}

	bracketed := strings.HasPrefix(addr, "[")
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("%w: %v", ErrInvalidRelayListenAddr, err)
	}
	if host == "" {
		return netip.Addr{}, 0, fmt.Errorf("%w: missing IP address", ErrInvalidRelayListenAddr)
	}

	port, err := parseStrictRelayPort(portStr)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("%w: %v", ErrInvalidRelayListenAddr, err)
	}

	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("%w: host %q must be an IP literal, not a hostname or wildcard", ErrInvalidRelayListenAddr, host)
	}
	if bracketed && !ip.Is6() {
		return netip.Addr{}, 0, fmt.Errorf("%w: brackets are only valid around IPv6 literals (%q)", ErrInvalidRelayListenAddr, addr)
	}

	// Strip zone BEFORE Unmap so zoned unspecified addresses (e.g. "::%eth0")
	// and IPv4-mapped IPv6 addresses (e.g. "::ffff:0.0.0.0") cannot bypass checks.
	canonical := ip.WithZone("").Unmap()

	if ip.Zone() != "" {
		if !(ip.Is6() && !ip.Is4In6() && canonical.IsLinkLocalUnicast()) {
			return netip.Addr{}, 0, fmt.Errorf("%w: zone identifier is only allowed on IPv6 link-local unicast addresses (%q)", ErrInvalidRelayListenAddr, host)
		}
	}

	if canonical.IsUnspecified() {
		return netip.Addr{}, 0, fmt.Errorf("%w: wildcard/unspecified address %q is forbidden", ErrInvalidRelayListenAddr, host)
	}
	if isRelayMulticastOrBroadcast(canonical) {
		return netip.Addr{}, 0, fmt.Errorf("%w: multicast or broadcast address %q is forbidden", ErrInvalidRelayListenAddr, host)
	}
	if !isAllowedInternalRelayIP(canonical) {
		return netip.Addr{}, 0, fmt.Errorf("%w: %w (%s)", ErrInvalidRelayListenAddr, ErrNonInternalRelayListenAddr, ip)
	}

	return ip, port, nil
}

func isAllowedInternalRelayIP(canonical netip.Addr) bool {
	return canonical.IsPrivate() ||
		canonical.IsLoopback() ||
		canonical.IsLinkLocalUnicast() ||
		relayCGNATPrefix.Contains(canonical)
}

func isRelayMulticastOrBroadcast(canonical netip.Addr) bool {
	return canonical.IsMulticast() ||
		canonical.IsInterfaceLocalMulticast() ||
		canonical.IsLinkLocalMulticast() ||
		canonical == relayIPv4Broadcast
}

func parseStrictRelayPort(raw string) (uint16, error) {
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
	if v == 0 {
		return 0, errors.New("port 0 is not allowed")
	}
	return uint16(v), nil
}

func containsRelayWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
