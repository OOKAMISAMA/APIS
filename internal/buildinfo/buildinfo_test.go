package buildinfo

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"runtime/debug"
	"strings"
	"testing"
)

func TestParseSemVer_ValidAndInvalid(t *testing.T) {
	valid := []struct {
		raw     string
		wantStr string
		channel string
	}{
		{"1.0.0", "1.0.0", ChannelStable},
		{"v1.2.3", "1.2.3", ChannelStable},
		{"V0.0.1", "0.0.1", ChannelStable},
		{"  v2.10.4  ", "2.10.4", ChannelStable},
		{"1.2.0-rc.1", "1.2.0-rc.1", ChannelPrerelease},
		{"v1.2.0-alpha.0.beta", "1.2.0-alpha.0.beta", ChannelPrerelease},
		{"1.2.0+build.20261215", "1.2.0+build.20261215", ChannelStable},
		{"1.2.0-rc.1+sha.a1b2c3d", "1.2.0-rc.1+sha.a1b2c3d", ChannelPrerelease},
		{"1.0.0-0a", "1.0.0-0a", ChannelPrerelease},
	}

	for _, tc := range valid {
		sv, err := ParseSemVer(tc.raw)
		if err != nil {
			t.Fatalf("ParseSemVer(%q) unexpected error: %v", tc.raw, err)
		}
		if sv.String() != tc.wantStr {
			t.Fatalf("ParseSemVer(%q).String() = %q, want %q", tc.raw, sv.String(), tc.wantStr)
		}
		if ch := ChannelForVersion(tc.raw); ch != tc.channel {
			t.Fatalf("ChannelForVersion(%q) = %q, want %q", tc.raw, ch, tc.channel)
		}
		if IsDevVersion(tc.raw) {
			t.Fatalf("IsDevVersion(%q) = true, want false", tc.raw)
		}
	}

	invalid := []string{
		"",
		"   ",
		"dev",
		"vdev",
		"1",
		"1.2",
		"1.2.3.4",
		"01.2.3",
		"1.02.3",
		"1.2.03",
		"1.2.3-",
		"1.2.3+",
		"1.2.3-rc..1",
		"1.2.3-01",
		"1.2.3-rc.01",
		"1.2.3+build..1",
		"1.2.3-rc_1",
		"vv1.2.3",
		"not-a-version",
	}

	for _, raw := range invalid {
		if _, err := ParseSemVer(raw); !errors.Is(err, ErrInvalidSemVer) {
			t.Fatalf("ParseSemVer(%q) err = %v, want ErrInvalidSemVer", raw, err)
		}
		if ch := ChannelForVersion(raw); ch != ChannelDev {
			t.Fatalf("ChannelForVersion(%q) = %q, want %q", raw, ch, ChannelDev)
		}
		if !IsDevVersion(raw) {
			t.Fatalf("IsDevVersion(%q) = false, want true", raw)
		}
	}
}

func TestCompareVersions_SemVerPrecedenceAndAntiDowngrade(t *testing.T) {
	// Official SemVer 2.0.0 §11 ordering sequence.
	ordered := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
		"1.0.1",
		"1.1.0-alpha.1",
		"1.1.0",
		"1.2.0",
		"2.0.0",
	}

	for i := 0; i < len(ordered); i++ {
		for j := 0; j < len(ordered); j++ {
			got, err := CompareVersions(ordered[i], ordered[j])
			if err != nil {
				t.Fatalf("CompareVersions(%q, %q) unexpected error: %v", ordered[i], ordered[j], err)
			}
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got != want {
				t.Fatalf("CompareVersions(%q, %q) = %d, want %d", ordered[i], ordered[j], got, want)
			}

			down, derr := IsDowngrade(ordered[i], ordered[j])
			if derr != nil {
				t.Fatalf("IsDowngrade(%q, %q) err: %v", ordered[i], ordered[j], derr)
			}
			wantDown := j < i
			if down != wantDown {
				t.Fatalf("IsDowngrade(cur=%q, target=%q) = %v, want %v", ordered[i], ordered[j], down, wantDown)
			}
		}
	}

	// Build metadata must be ignored and leading "v" normalized.
	if cmp, err := CompareVersions("v1.2.0+build1", "1.2.0+build2"); err != nil || cmp != 0 {
		t.Fatalf("expected build metadata equality, got cmp=%d err=%v", cmp, err)
	}

	// Comparing against "dev" fails with ErrInvalidSemVer.
	if _, err := CompareVersions("dev", "1.2.0"); !errors.Is(err, ErrInvalidSemVer) {
		t.Fatalf("expected ErrInvalidSemVer for dev comparison, got %v", err)
	}
	if _, err := IsDowngrade("1.2.0", "dev"); !errors.Is(err, ErrInvalidSemVer) {
		t.Fatalf("expected ErrInvalidSemVer for IsDowngrade with dev, got %v", err)
	}
}

func TestCurrentAndVCSFallback(t *testing.T) {
	origVersion, origCommit, origBuildTime := Version, GitCommit, BuildTime
	origRead := readBuildInfo
	t.Cleanup(func() {
		Version = origVersion
		GitCommit = origCommit
		BuildTime = origBuildTime
		readBuildInfo = origRead
	})

	t.Run("local dev build reads VCS metadata without masquerading as release", func(t *testing.T) {
		Version = "dev"
		GitCommit = "unknown"
		BuildTime = ""
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "a1b2c3d4e5f6070809"},
					{Key: "vcs.time", Value: "2026-12-15T10:00:00Z"},
					{Key: "vcs.modified", Value: "true"},
				},
			}, true
		}

		info := Current()
		if info.Version != "dev" || info.Channel != ChannelDev {
			t.Fatalf("unexpected dev info: %+v", info)
		}
		if info.GitCommit != "a1b2c3d" {
			t.Fatalf("GitCommit = %q, want a1b2c3d", info.GitCommit)
		}
		if info.BuildTime != "2026-12-15T10:00:00Z" {
			t.Fatalf("BuildTime = %q", info.BuildTime)
		}
		if !info.Dirty {
			t.Fatal("expected Dirty=true")
		}
		line := FormatLine("apis-server", info)
		if !strings.Contains(line, "apis-server dev (commit=a1b2c3d-dirty") {
			t.Fatalf("unexpected FormatLine: %q", line)
		}
	})

	t.Run("ldflags take precedence over fallback and VCS", func(t *testing.T) {
		Version = "v1.4.2-rc.1"
		GitCommit = "deadbee"
		BuildTime = "2026-12-16T00:00:00Z"
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "11111112222222"},
					{Key: "vcs.time", Value: "2020-01-01T00:00:00Z"},
					{Key: "vcs.modified", Value: "false"},
				},
			}, true
		}

		info := CurrentWithFallback("0.9.0")
		if info.Version != "1.4.2-rc.1" || info.Channel != ChannelPrerelease {
			t.Fatalf("unexpected ldflags info: %+v", info)
		}
		if info.GitCommit != "deadbee" || info.BuildTime != "2026-12-16T00:00:00Z" || info.Dirty {
			t.Fatalf("unexpected ldflags metadata: %+v", info)
		}
		line := FormatLine("apis-agent", info)
		if !strings.HasPrefix(line, "apis-agent v1.4.2-rc.1 (commit=deadbee, built=2026-12-16T00:00:00Z,") {
			t.Fatalf("unexpected FormatLine: %q", line)
		}
	})

	t.Run("legacy main.defaultAgentVersion fallback applies when Version is dev", func(t *testing.T) {
		Version = "dev"
		GitCommit = "unknown"
		BuildTime = ""
		readBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }

		info := CurrentWithFallback("v1.1.0")
		if info.Version != "1.1.0" || info.Channel != ChannelStable {
			t.Fatalf("expected fallback 1.1.0, got %+v", info)
		}
	})
}

func TestReleasePublicKeyAndSignatureVerification(t *testing.T) {
	// Default built-in key must parse cleanly and produce a sha256 fingerprint.
	defaultPub, err := ParseReleasePublicKey(ReleaseSigningPublicKey)
	if err != nil {
		t.Fatalf("ParseReleasePublicKey(default) failed: %v", err)
	}
	if len(defaultPub) != ed25519.PublicKeySize {
		t.Fatalf("defaultPub len = %d", len(defaultPub))
	}
	fp := ReleasePublicKeyFingerprint(ReleaseSigningPublicKey)
	if !strings.HasPrefix(fp, "sha256:") || len(fp) != len("sha256:")+64 {
		t.Fatalf("unexpected fingerprint %q", fp)
	}

	// Sign and verify with a test keypair.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	parsedPub, err := ParseReleasePublicKey(pubB64)
	if err != nil {
		t.Fatalf("ParseReleasePublicKey: %v", err)
	}
	msg := []byte("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  apis-agent-linux-amd64\n")
	sig := ed25519.Sign(priv, msg)
	sigB64 := base64.StdEncoding.EncodeToString(sig) + "\r\n"

	if err := VerifyReleaseSignature(parsedPub, msg, sigB64); err != nil {
		t.Fatalf("VerifyReleaseSignature valid failed: %v", err)
	}
	if err := VerifyReleaseSignature(parsedPub, append(msg, 'x'), sigB64); err == nil {
		t.Fatal("expected signature verification failure on modified message")
	}
	if err := VerifyReleaseSignature(defaultPub, msg, sigB64); err == nil {
		t.Fatal("expected signature verification failure with wrong public key")
	}
	if err := VerifyReleaseSignature(parsedPub, msg, "not-valid-base64!!!"); err == nil {
		t.Fatal("expected failure on invalid base64 signature")
	}
}
