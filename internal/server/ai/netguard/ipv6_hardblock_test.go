package netguard

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// TestH01_IPv6MetadataAndTransitionPrefixesHardBlocked verifies H-01:
// Cloud IPv6 metadata endpoints (AWS, GCP, OCI) and IPv6 transition/embedded-IPv4
// prefixes (NAT64, 6to4, Teredo, deprecated ::/96 excluding ::1) MUST be
// permanently hard-blocked with ErrBlockedIP regardless of Policy or Allowlist
// (including fd00::/8), while ::1 remains governed by Layer 2 loopback policy.
func TestH01_IPv6MetadataAndTransitionPrefixesHardBlocked(t *testing.T) {
	ulaAllowlist, err := ParseAllowedPrivateHosts("fd00::/8")
	if err != nil {
		t.Fatalf("ParseAllowedPrivateHosts(fd00::/8): %v", err)
	}
	vStrictNoAllow, err := NewValidator(PolicyStrict, store.ProviderTypeOpenAI, nil, false)
	if err != nil {
		t.Fatalf("NewValidator(strict, nil): %v", err)
	}
	vStrictWithULA, err := NewValidator(PolicyStrict, store.ProviderTypeOpenAI, ulaAllowlist, false)
	if err != nil {
		t.Fatalf("NewValidator(strict, fd00::/8): %v", err)
	}
	vAllowPrivate, err := NewValidator(PolicyAllowPrivate, store.ProviderTypeOpenAI, ulaAllowlist, false)
	if err != nil {
		t.Fatalf("NewValidator(allow_private, fd00::/8): %v", err)
	}

	hardBlockedCases := []struct {
		name string
		ip   string
	}{
		{"aws_imds_v4", "169.254.169.254"},
		{"ipv6_link_local", "fe80::1"},
		{"aws_imds_v6", "fd00:ec2::254"},
		{"gcp_imds_v6", "fd20:ce::254"},
		{"oci_imds_v6", "fd00:c1::a9fe:a9fe"},
		{"nat64_well_known_imds", "64:ff9b::a9fe:a9fe"},
		{"nat64_local_use_imds", "64:ff9b:1::a9fe:a9fe"},
		{"6to4_embedded_imds", "2002:a9fe:a9fe::1"},
		{"teredo_prefix", "2001:0000:4136:e378:8000:63bf:3fff:fdd2"},
		{"ipv4_compatible_v6_imds", "::a9fe:a9fe"},
		{"ipv4_compatible_v6_loopback", "::7f00:1"},
		{"ipv6_unspecified", "::"},
	}

	for _, tc := range hardBlockedCases {
		t.Run(tc.name, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.ip)
			if !IsHardBlockedIP(addr) {
				t.Fatalf("IsHardBlockedIP(%s) = false, want true", tc.ip)
			}
			for mode, val := range map[string]*Validator{
				"strict_no_allowlist": vStrictNoAllow,
				"strict_fd00_allow":   vStrictWithULA,
				"allow_private":       vAllowPrivate,
			} {
				err := val.ValidateResolvedIP("example.com", "80", addr)
				if !errors.Is(err, ErrBlockedIP) {
					t.Fatalf("%s: ValidateResolvedIP(%s) = %v, want ErrBlockedIP", mode, tc.ip, err)
				}
			}
		})
	}

	// Verify ::1 loopback is NOT falsely hard-blocked (remains Layer 2 loopback).
	loopbackV6 := netip.MustParseAddr("::1")
	if IsHardBlockedIP(loopbackV6) {
		t.Fatalf("IsHardBlockedIP(::1) = true, want false (::1 is Layer 2 loopback)")
	}
	if err := vStrictNoAllow.ValidateResolvedIP("localhost", "80", loopbackV6); !errors.Is(err, ErrPrivateNetworkNotAllowed) {
		t.Fatalf("strict without allowlist on ::1 = %v, want ErrPrivateNetworkNotAllowed", err)
	}
	loopbackAllow, _ := ParseAllowedPrivateHosts("::1/128")
	vStrictLoopback, _ := NewValidator(PolicyStrict, store.ProviderTypeOpenAI, loopbackAllow, false)
	if err := vStrictLoopback.ValidateResolvedIP("localhost", "80", loopbackV6); err != nil {
		t.Fatalf("strict with ::1/128 allowlist on ::1 = %v, want nil", err)
	}
}
