package buildinfo

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

// Build-time variables injected via -ldflags="-X github.com/OOKAMISAMA/APIS/internal/buildinfo.<Var>=...".
// Local `go run` / `go test` builds intentionally default to Version="dev" so
// development binaries never masquerade as formal releases.
var (
	Version   = "dev"
	GitCommit = "unknown"
	BuildTime = ""

	// ReleaseSigningPublicKey is the official APIS offline Ed25519 release
	// signing public key (44-char standard Base64 of raw 32-byte public key).
	// Must stay strictly identical to scripts/install-agent.sh.
	// Private builds may override it via -ldflags.
	ReleaseSigningPublicKey = "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340="
)

// Info describes the build metadata of an APIS binary.
type Info struct {
	Version   string `json:"version"`
	GitCommit string `json:"git_commit"`
	Dirty     bool   `json:"dirty"`
	BuildTime string `json:"build_time,omitempty"`
	GoVersion string `json:"go_version"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Channel   string `json:"channel"` // "stable" | "prerelease" | "dev"
}

// readBuildInfo is a test hook around runtime/debug.ReadBuildInfo.
var readBuildInfo = debug.ReadBuildInfo

// Current returns the build metadata of the running binary, automatically
// falling back to Go's embedded VCS metadata when ldflags were not provided.
func Current() Info {
	return CurrentWithFallback("")
}

// CurrentWithFallback returns the build metadata of the running binary,
// falling back to fallbackVersion if Version is unset or "dev".
// This preserves compatibility with legacy `-X main.defaultAgentVersion=...` builds.
func CurrentWithFallback(fallbackVersion string) Info {
	version := ResolveVersion(Version, fallbackVersion)
	commit := strings.TrimSpace(GitCommit)
	buildTime := strings.TrimSpace(BuildTime)
	dirty := false

	if bi, ok := readBuildInfo(); ok && bi != nil {
		var vcsRev, vcsTime string
		var vcsModified bool
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				vcsRev = strings.TrimSpace(s.Value)
			case "vcs.time":
				vcsTime = strings.TrimSpace(s.Value)
			case "vcs.modified":
				vcsModified = strings.EqualFold(strings.TrimSpace(s.Value), "true")
			}
		}
		if (commit == "" || commit == "unknown") && vcsRev != "" {
			if len(vcsRev) > 7 {
				commit = vcsRev[:7]
			} else {
				commit = vcsRev
			}
		}
		if buildTime == "" && vcsTime != "" {
			buildTime = vcsTime
		}
		dirty = vcsModified
	}

	if commit == "" {
		commit = "unknown"
	}

	return Info{
		Version:   version,
		GitCommit: commit,
		Dirty:     dirty,
		BuildTime: buildTime,
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Channel:   ChannelForVersion(version),
	}
}

// FormatLine formats Info into a concise, single-line human-readable banner
// suitable for `-version` CLI output.
func FormatLine(binaryName string, info Info) string {
	verDisplay := info.Version
	if info.Channel != ChannelDev && verDisplay != "" && !strings.HasPrefix(verDisplay, "v") {
		verDisplay = "v" + verDisplay
	}
	if verDisplay == "" {
		verDisplay = "dev"
	}

	commitDisplay := info.GitCommit
	if commitDisplay == "" {
		commitDisplay = "unknown"
	}
	if info.Dirty && commitDisplay != "unknown" {
		commitDisplay += "-dirty"
	}

	parts := []string{
		"commit=" + commitDisplay,
	}
	if info.BuildTime != "" {
		parts = append(parts, "built="+info.BuildTime)
	}
	if info.GoVersion != "" {
		parts = append(parts, "go="+info.GoVersion)
	}
	if info.OS != "" || info.Arch != "" {
		parts = append(parts, info.OS+"/"+info.Arch)
	}

	name := strings.TrimSpace(binaryName)
	if name == "" {
		return fmt.Sprintf("%s (%s)", verDisplay, strings.Join(parts, ", "))
	}
	return fmt.Sprintf("%s %s (%s)", name, verDisplay, strings.Join(parts, ", "))
}

// ParseReleasePublicKey decodes a Base64-encoded raw 32-byte Ed25519 release
// signing public key (matching scripts/install-agent.sh).
func ParseReleasePublicKey(rawB64 string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(rawB64)
	if trimmed == "" {
		return nil, errors.New("buildinfo: empty release signing public key")
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("buildinfo: decode release signing public key: %w", err)
	}
	if len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("buildinfo: invalid release signing public key length %d (want %d)", len(decoded), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(decoded), nil
}

// ReleasePublicKeyFingerprint returns the canonical "sha256:<hex>" fingerprint
// of a Base64-encoded 32-byte Ed25519 public key, or "" if invalid.
func ReleasePublicKeyFingerprint(rawB64 string) string {
	pub, err := ParseReleasePublicKey(rawB64)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(pub)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyReleaseSignature verifies a Base64-encoded Ed25519 signature (such as
// SHA256SUMS.sig) over message bytes using pub.
func VerifyReleaseSignature(pub ed25519.PublicKey, message []byte, sigB64 string) error {
	if len(pub) != ed25519.PublicKeySize {
		return errors.New("buildinfo: invalid Ed25519 public key length")
	}
	cleaned := strings.NewReplacer("\r", "", "\n", "").Replace(strings.TrimSpace(sigB64))
	if cleaned == "" {
		return errors.New("buildinfo: empty release signature")
	}
	sig, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return fmt.Errorf("buildinfo: decode release signature: %w", err)
	}
	if len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("buildinfo: invalid Ed25519 signature length %d (want %d)", len(sig), ed25519.SignatureSize)
	}
	if !ed25519.Verify(pub, message, sig) {
		return errors.New("buildinfo: Ed25519 release signature verification failed")
	}
	return nil
}
