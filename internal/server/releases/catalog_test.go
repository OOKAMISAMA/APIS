package releases

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	stdbuildinfo "debug/buildinfo"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeTestBundle(
	t *testing.T,
	dir string,
	version string,
	amd64Data []byte,
	arm64Data []byte,
	privKey ed25519.PrivateKey, // nil => unsigned bundle
	includeManifest bool,
) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}

	var manifestAssets []ManifestAsset
	var sumsLines []string

	if amd64Data != nil {
		if err := os.WriteFile(filepath.Join(dir, "apis-agent-linux-amd64"), amd64Data, 0o644); err != nil {
			t.Fatalf("write amd64: %v", err)
		}
		h := sha256HexBytes(amd64Data)
		sumsLines = append(sumsLines, fmt.Sprintf("%s  apis-agent-linux-amd64", h))
		manifestAssets = append(manifestAssets, ManifestAsset{
			OS:        "linux",
			Arch:      "amd64",
			Filename:  "apis-agent-linux-amd64",
			SizeBytes: int64(len(amd64Data)),
			SHA256:    h,
		})
	}
	if arm64Data != nil {
		if err := os.WriteFile(filepath.Join(dir, "apis-agent-linux-arm64"), arm64Data, 0o644); err != nil {
			t.Fatalf("write arm64: %v", err)
		}
		h := sha256HexBytes(arm64Data)
		sumsLines = append(sumsLines, fmt.Sprintf("%s  apis-agent-linux-arm64", h))
		manifestAssets = append(manifestAssets, ManifestAsset{
			OS:        "linux",
			Arch:      "arm64",
			Filename:  "apis-agent-linux-arm64",
			SizeBytes: int64(len(arm64Data)),
			SHA256:    h,
		})
	}

	if includeManifest {
		manifest := AgentManifest{
			SchemaVersion: 1,
			Version:       version,
			GitCommit:     "a1b2c3d",
			BuildTime:     "2026-12-15T10:00:00Z",
			Assets:        manifestAssets,
		}
		rawManifest, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		rawManifest = append(rawManifest, '\n')
		if err := os.WriteFile(filepath.Join(dir, ManifestFilename), rawManifest, 0o644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		sumsLines = append(sumsLines, fmt.Sprintf("%s  %s", sha256HexBytes(rawManifest), ManifestFilename))
	}

	sumsBytes := []byte(strings.Join(sumsLines, "\n") + "\n")
	if err := os.WriteFile(filepath.Join(dir, SumsFilename), sumsBytes, 0o644); err != nil {
		t.Fatalf("write SHA256SUMS: %v", err)
	}

	if privKey != nil {
		sig := ed25519.Sign(privKey, sumsBytes)
		sigB64 := base64.StdEncoding.EncodeToString(sig) + "\n"
		if err := os.WriteFile(filepath.Join(dir, SumsSigFilename), []byte(sigB64), 0o644); err != nil {
			t.Fatalf("write SHA256SUMS.sig: %v", err)
		}
	}
}

func TestCatalog_SignedBundleAndTOCTOUOpen(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	dir := t.TempDir()
	amd64Bytes := []byte("fake-static-elf-amd64-v1.2.0")
	arm64Bytes := []byte("fake-static-elf-arm64-v1.2.0")
	writeTestBundle(t, dir, "1.2.0", amd64Bytes, arm64Bytes, priv, true)

	fixedNow := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	cat := NewCatalog(Config{
		PrimaryDir:       dir,
		ReleasePublicKey: pubB64,
		Now:              func() time.Time { return fixedNow },
	})

	snap := cat.Current()
	if !snap.Ready || !snap.Signed || !snap.SignatureVerified {
		t.Fatalf("expected ready & signed snapshot, got %+v", snap)
	}
	if snap.TargetVersion != "1.2.0" || snap.Source != SourceLocal {
		t.Fatalf("unexpected version/source: %+v", snap)
	}
	if len(snap.Assets) != 2 || len(snap.MissingArches) != 0 || len(snap.Warnings) != 0 {
		t.Fatalf("unexpected assets/missing/warnings: %+v", snap)
	}

	// Verify TOCTOU-safe opening matches expected SHA256.
	amd64Hash := sha256HexBytes(amd64Bytes)
	f, asset, err := cat.OpenVerifiedAsset("linux", "amd64", amd64Hash)
	if err != nil {
		t.Fatalf("OpenVerifiedAsset(valid) failed: %v", err)
	}
	gotContent, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || string(gotContent) != string(amd64Bytes) || asset.SizeBytes != int64(len(amd64Bytes)) {
		t.Fatalf("OpenVerifiedAsset content mismatch: got=%q err=%v", string(gotContent), err)
	}

	// Mutate binary on disk without rescanning -> OpenVerifiedAsset MUST fail with ErrAssetChanged.
	if err := os.WriteFile(filepath.Join(dir, "apis-agent-linux-amd64"), []byte("tampered-same-len-amd64-v9.9"), 0o644); err != nil {
		t.Fatalf("overwrite binary: %v", err)
	}
	if _, _, err := cat.OpenVerifiedAsset("linux", "amd64", amd64Hash); !errors.Is(err, ErrAssetChanged) {
		t.Fatalf("expected ErrAssetChanged after on-disk mutation, got %v", err)
	}

	// Rescan detects checksum mismatch against SHA256SUMS.
	rescanned := cat.Rescan()
	if len(rescanned.Assets) != 1 || rescanned.Assets[0].Arch != "arm64" {
		t.Fatalf("expected only arm64 after amd64 tampered, got %+v", rescanned.Assets)
	}
	if !hasWarningCode(rescanned.Warnings, "checksum_mismatch") {
		t.Fatalf("expected checksum_mismatch warning, got %+v", rescanned.Warnings)
	}
}

func TestCatalog_UnsignedBundleMarksServerOnlyWarning(t *testing.T) {
	dir := t.TempDir()
	writeTestBundle(t, dir, "1.3.0", []byte("self-built-amd64"), nil, nil, true)

	cat := NewCatalog(Config{PrimaryDir: dir})
	snap := cat.Current()
	if !snap.Ready {
		t.Fatalf("expected unsigned self-built bundle to be ready for server_only nodes, got %+v", snap)
	}
	if snap.Signed || snap.SignatureVerified {
		t.Fatalf("expected Signed=false & SignatureVerified=false, got %+v", snap)
	}
	if len(snap.Assets) != 1 || snap.Assets[0].Signed {
		t.Fatalf("expected single unsigned amd64 asset, got %+v", snap.Assets)
	}
	if len(snap.MissingArches) != 1 || snap.MissingArches[0] != "linux/arm64" {
		t.Fatalf("expected missing linux/arm64, got %+v", snap.MissingArches)
	}
	if !hasWarningCode(snap.Warnings, "unsigned_release_bundle") {
		t.Fatalf("expected unsigned_release_bundle warning, got %+v", snap.Warnings)
	}
}

func TestCatalog_CorruptSignatureFailsClosed(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(other): %v", err)
	}

	dir := t.TempDir()
	writeTestBundle(t, dir, "1.2.0", []byte("bin-amd64"), []byte("bin-arm64"), priv, true)

	// Verify with wrong public key -> MUST Fail-Closed across entire directory.
	cat := NewCatalog(Config{
		PrimaryDir:       dir,
		ReleasePublicKey: base64.StdEncoding.EncodeToString(otherPub),
	})
	snap := cat.Current()
	if snap.Ready || snap.Signed || snap.SignatureVerified || len(snap.Assets) != 0 {
		t.Fatalf("SECURITY FAILURE: invalid signature must fail closed, got %+v", snap)
	}
	if !hasWarningCode(snap.Warnings, "invalid_release_signature") {
		t.Fatalf("expected invalid_release_signature warning, got %+v", snap.Warnings)
	}

	// Tamper SHA256SUMS after signing -> MUST Fail-Closed with real public key too.
	sumsPath := filepath.Join(dir, SumsFilename)
	rawSums, _ := os.ReadFile(sumsPath)
	if err := os.WriteFile(sumsPath, append(rawSums, []byte("# tampered\n")...), 0o644); err != nil {
		t.Fatalf("tamper SHA256SUMS: %v", err)
	}
	cat2 := NewCatalog(Config{
		PrimaryDir:       dir,
		ReleasePublicKey: base64.StdEncoding.EncodeToString(pub),
	})
	snap2 := cat2.Current()
	if snap2.Ready || len(snap2.Assets) != 0 || !hasWarningCode(snap2.Warnings, "invalid_release_signature") {
		t.Fatalf("SECURITY FAILURE: tampered SHA256SUMS must fail closed, got %+v", snap2)
	}
}

func TestCatalog_StrictDualDirectoryIsolation(t *testing.T) {
	primary := t.TempDir()
	fallback := t.TempDir()

	// Populate valid bundle in fallback.
	writeTestBundle(t, fallback, "1.1.0", []byte("fallback-amd64"), []byte("fallback-arm64"), nil, true)

	// Case 1: Empty primary falls back cleanly to fallback as a whole.
	cat := NewCatalog(Config{PrimaryDir: primary, FallbackDir: fallback})
	snap := cat.Current()
	if !snap.Ready || snap.TargetVersion != "1.1.0" || snap.Source != SourceBuiltin || len(snap.Assets) != 2 {
		t.Fatalf("expected wholesale fallback to builtin dir, got %+v", snap)
	}

	// Case 2: Primary has a binary (without SHA256SUMS) -> MUST NOT mix fallback's SHA256SUMS or arm64 binary!
	if err := os.WriteFile(filepath.Join(primary, "apis-agent-linux-amd64"), []byte("primary-only-amd64"), 0o644); err != nil {
		t.Fatalf("write primary binary: %v", err)
	}
	snap2 := cat.Rescan()
	if snap2.Ready || snap2.Source != SourceLocal || len(snap2.Assets) != 0 {
		t.Fatalf("SECURITY FAILURE: primary and fallback directories must never be mixed, got %+v", snap2)
	}
	if !hasWarningCode(snap2.Warnings, "missing_sha256sums") {
		t.Fatalf("expected missing_sha256sums on primary dir, got %+v", snap2.Warnings)
	}
}

func TestCatalog_RejectsSymlinkAndOversizedManifest(t *testing.T) {
	t.Run("oversized manifest rejected", func(t *testing.T) {
		dir := t.TempDir()
		bin := []byte("agent-bin")
		if err := os.WriteFile(filepath.Join(dir, "apis-agent-linux-amd64"), bin, 0o644); err != nil {
			t.Fatalf("write bin: %v", err)
		}
		bigManifest := make([]byte, MaxManifestBytes+10)
		for i := range bigManifest {
			bigManifest[i] = 'a'
		}
		if err := os.WriteFile(filepath.Join(dir, ManifestFilename), bigManifest, 0o644); err != nil {
			t.Fatalf("write big manifest: %v", err)
		}
		sums := fmt.Sprintf("%s  apis-agent-linux-amd64\n", sha256HexBytes(bin))
		if err := os.WriteFile(filepath.Join(dir, SumsFilename), []byte(sums), 0o644); err != nil {
			t.Fatalf("write sums: %v", err)
		}

		cat := NewCatalog(Config{PrimaryDir: dir})
		snap := cat.Current()
		if snap.Ready || !hasWarningCode(snap.Warnings, "invalid_agent_manifest") {
			t.Fatalf("expected invalid_agent_manifest for oversized manifest, got %+v", snap)
		}
	})

	t.Run("symlink binary rejected", func(t *testing.T) {
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "secret-file")
		secretData := []byte("outside-secret-data")
		if err := os.WriteFile(outside, secretData, 0o600); err != nil {
			t.Fatalf("write outside: %v", err)
		}
		linkPath := filepath.Join(dir, "apis-agent-linux-amd64")
		if err := os.Symlink(outside, linkPath); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation requires elevated privilege on Windows: %v", err)
			}
			t.Fatalf("symlink: %v", err)
		}
		sums := fmt.Sprintf("%s  apis-agent-linux-amd64\n", sha256HexBytes(secretData))
		if err := os.WriteFile(filepath.Join(dir, SumsFilename), []byte(sums), 0o644); err != nil {
			t.Fatalf("write sums: %v", err)
		}

		cat := NewCatalog(Config{PrimaryDir: dir})
		snap := cat.Current()
		if snap.Ready || len(snap.Assets) != 0 || !hasWarningCode(snap.Warnings, "symlink_rejected") {
			t.Fatalf("SECURITY FAILURE: symlink binary must be rejected, got %+v", snap)
		}
	})
}

func TestCatalog_CrossArchDebugBuildinfoVersionFallback(t *testing.T) {
	// Cross-compile a tiny Go binary for linux/arm64 (or linux/amd64) with buildinfo.Version ldflag
	// to prove debug/buildinfo.ReadFile extracts the version cross-architecture without executing it.
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not found in PATH")
	}

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "apis-agent-linux-arm64")
	// Omit -trimpath here so Go preserves -ldflags in .go.buildinfo (under -trimpath
	// Go intentionally strips -ldflags and falls back to clean VCS tag in Main.Version
	// or agent-manifest.json).
	buildCmd := exec.Command(
		goBin, "build",
		"-ldflags=-s -w -X github.com/OOKAMISAMA/APIS/internal/buildinfo.Version=2.4.1-rc.2",
		"-o", binPath,
		"../../../cmd/agent",
	)
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64")
	if out, berr := buildCmd.CombinedOutput(); berr != nil {
		t.Fatalf("cross-build linux/arm64 agent failed: %v\n%s", berr, string(out))
	}

	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read compiled arm64 binary: %v", err)
	}
	sums := fmt.Sprintf("%s  apis-agent-linux-arm64\n", sha256HexBytes(binBytes))
	if err := os.WriteFile(filepath.Join(tmpDir, SumsFilename), []byte(sums), 0o644); err != nil {
		t.Fatalf("write SHA256SUMS: %v", err)
	}

	// No agent-manifest.json present -> must extract 2.4.1-rc.2 via debug/buildinfo,
	// mark Signed=false (server_only), and expose arm64 asset.
	cat := NewCatalog(Config{PrimaryDir: tmpDir})
	snap := cat.Current()
	if !snap.Ready {
		t.Fatalf("expected Ready=true from debug/buildinfo fallback, got %+v", snap)
	}
	if snap.TargetVersion != "2.4.1-rc.2" {
		t.Fatalf("TargetVersion = %q, want 2.4.1-rc.2", snap.TargetVersion)
	}
	if snap.Signed {
		t.Fatalf("expected Signed=false without agent-manifest.json & .sig")
	}
	if len(snap.Assets) != 1 || snap.Assets[0].Arch != "arm64" || snap.Assets[0].Version != "2.4.1-rc.2" {
		t.Fatalf("unexpected assets: %+v", snap.Assets)
	}
}

func TestExtractVersionFromLDFlags(t *testing.T) {
	cases := []struct {
		flags string
		want  string
	}{
		{`-s -w -X github.com/OOKAMISAMA/APIS/internal/buildinfo.Version=1.2.3 -X github.com/OOKAMISAMA/APIS/internal/buildinfo.GitCommit=abc1234`, "1.2.3"},
		{`-s -w -X "github.com/OOKAMISAMA/APIS/internal/buildinfo.Version=v1.5.0-beta.1"`, "1.5.0-beta.1"},
		{`-s -w -X main.defaultAgentVersion=v1.0.9`, "1.0.9"},
		{`-X github.com/OOKAMISAMA/APIS/internal/buildinfo.Version=dev -X main.defaultAgentVersion=1.1.0`, "1.1.0"},
		{`-s -w`, ""},
	}
	for _, tc := range cases {
		if got := extractVersionFromLDFlags(tc.flags); got != tc.want {
			t.Fatalf("extractVersionFromLDFlags(%q) = %q, want %q", tc.flags, got, tc.want)
		}
	}
}

func TestExtractVersionFromBuildInfo_MainVersionFallback(t *testing.T) {
	// Clean release tag in Main.Version is accepted when -ldflags is absent (e.g. -trimpath on tag).
	biTag := &stdbuildinfo.BuildInfo{}
	biTag.Main.Version = "v1.4.0"
	if got, err := extractVersionFromBuildInfo(biTag); err != nil || got != "1.4.0" {
		t.Fatalf("expected clean Main.Version 1.4.0, got %q err=%v", got, err)
	}

	// Prerelease tag in Main.Version is accepted.
	biPre := &stdbuildinfo.BuildInfo{}
	biPre.Main.Version = "v1.5.0-rc.1"
	if got, err := extractVersionFromBuildInfo(biPre); err != nil || got != "1.5.0-rc.1" {
		t.Fatalf("expected clean prerelease 1.5.0-rc.1, got %q err=%v", got, err)
	}

	// Dirty or VCS pseudo-versions must be rejected so dev builds don't masquerade as releases.
	for _, bad := range []string{
		"",
		"(devel)",
		"v1.4.1-0.20261215091600-a92ad02d1e27+dirty",
		"v1.4.1-0.20261215091600-a92ad02d1e27",
		"v1.4.0+dirty",
	} {
		bi := &stdbuildinfo.BuildInfo{}
		bi.Main.Version = bad
		if got, err := extractVersionFromBuildInfo(bi); err == nil {
			t.Fatalf("expected error for non-release Main.Version %q, got %q", bad, got)
		}
	}
}

func hasWarningCode(warnings []Warning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}
