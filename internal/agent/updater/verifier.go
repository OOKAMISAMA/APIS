package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/agent/executor"
	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

const manifestFilename = "agent-manifest.json"

type agentManifest struct {
	SchemaVersion int             `json:"schema_version"`
	Version       string          `json:"version"`
	GitCommit     string          `json:"git_commit,omitempty"`
	BuildTime     string          `json:"build_time,omitempty"`
	Assets        []manifestAsset `json:"assets"`
}

type manifestAsset struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// ParseSHA256SUMS strictly parses a SHA256SUMS file.
//
// Supported formats per non-empty, non-comment line:
//   - "<64-hex>  <filename>" (text mode)
//   - "<64-hex> *<filename>" (binary mode)
//
// Rejects NUL bytes, invalid UTF-8, size > 16 KiB, duplicate filename entries
// (even with matching hashes), path separators ('/' or '\'), "." / "..",
// control characters, and leading/trailing whitespace around filenames.
func ParseSHA256SUMS(raw []byte) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty SHA256SUMS")
	}
	if len(raw) > protocol.MaxReleaseSumsBytes {
		return nil, fmt.Errorf("SHA256SUMS exceeds %d bytes", protocol.MaxReleaseSumsBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, errors.New("SHA256SUMS contains NUL byte")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("SHA256SUMS is not valid UTF-8")
	}

	out := make(map[string]string)
	lines := strings.Split(string(raw), "\n")
	for idx, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) < 67 {
			return nil, fmt.Errorf("SHA256SUMS line %d: malformed entry", idx+1)
		}
		hexPart := line[:64]
		sep := line[64:66]
		name := line[66:]

		if !isHexSHA256AnyCase(hexPart) {
			return nil, fmt.Errorf("SHA256SUMS line %d: invalid sha256 digest", idx+1)
		}
		if sep != "  " && sep != " *" {
			return nil, fmt.Errorf("SHA256SUMS line %d: expected '  ' or ' *' separator", idx+1)
		}
		if err := validateFlatAssetFilename(name); err != nil {
			return nil, fmt.Errorf("SHA256SUMS line %d: %w", idx+1, err)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("SHA256SUMS line %d: duplicate entry for %q", idx+1, name)
		}
		out[name] = strings.ToLower(hexPart)
	}
	if len(out) == 0 {
		return nil, errors.New("SHA256SUMS contains no entries")
	}
	return out, nil
}

func validateFlatAssetFilename(name string) error {
	if name == "" || strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid filename %q", name)
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("path separators or traversal forbidden in filename %q", name)
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return fmt.Errorf("control character in filename %q", name)
		}
	}
	return nil
}

func isHexSHA256AnyCase(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

func isLowerHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func parseStrictAgentManifest(raw []byte) (*agentManifest, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty agent-manifest.json")
	}
	if len(raw) > protocol.MaxReleaseManifestBytes {
		return nil, fmt.Errorf("agent-manifest.json exceeds %d bytes", protocol.MaxReleaseManifestBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, errors.New("agent-manifest.json contains NUL byte or invalid UTF-8")
	}

	var m agentManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode agent-manifest.json: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("agent-manifest.json contains trailing JSON data")
	}
	if m.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported agent-manifest.json schema_version %d", m.SchemaVersion)
	}
	m.Version = buildinfo.NormalizeVersion(m.Version)
	if m.Version == "" {
		return nil, errors.New("agent-manifest.json missing version")
	}
	if len(m.Assets) == 0 {
		return nil, errors.New("agent-manifest.json contains no assets")
	}

	seen := make(map[string]struct{}, len(m.Assets))
	for i := range m.Assets {
		a := &m.Assets[i]
		a.OS = strings.ToLower(strings.TrimSpace(a.OS))
		a.Arch = strings.ToLower(strings.TrimSpace(a.Arch))
		a.Filename = strings.TrimSpace(a.Filename)
		a.SHA256 = strings.ToLower(strings.TrimSpace(a.SHA256))
		if a.OS == "" || a.Arch == "" {
			return nil, fmt.Errorf("manifest asset[%d] missing os/arch", i)
		}
		if err := validateFlatAssetFilename(a.Filename); err != nil {
			return nil, fmt.Errorf("manifest asset[%d]: %w", i, err)
		}
		if a.SizeBytes <= 0 || a.SizeBytes > protocol.MaxUpgradeBinaryBytes {
			return nil, fmt.Errorf("manifest asset[%d]: invalid size_bytes %d", i, a.SizeBytes)
		}
		if !isLowerHexSHA256(a.SHA256) {
			return nil, fmt.Errorf("manifest asset[%d]: invalid sha256", i)
		}
		key := a.OS + "/" + a.Arch
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("manifest duplicate asset %q", key)
		}
		seen[key] = struct{}{}
	}
	return &m, nil
}

// VerifyPreDownload runs the complete pre-download security pipeline BEFORE any
// HTTP binary download is attempted:
//  1. Basic field, target OS/arch, download_path, and payload size/NUL validation;
//  2. In "strict" mode (default): Ed25519 verification of SHA256SUMS.sig using
//     the offline release signing public key -> strict SHA256SUMS parse ->
//     agent-manifest.json hash binding -> full version/os/arch/filename/size/sha256
//     binding across manifest, SHA256SUMS, and UPGRADE_REQ;
//  3. Local + central dual-consent anti-downgrade check.
func VerifyPreDownload(req protocol.UpgradeReqPayload, policy Policy, currentVersion, runtimeOS, runtimeArch string) *CodedError {
	if err := protocol.ValidateUpgradeID(req.UpgradeID); err != nil {
		return newCodedError(ErrCodeInvalidRequest, "invalid upgrade_id", err)
	}
	if req.DownloadPath != protocol.ExpectedUpgradeDownloadPath(req.UpgradeID) {
		return newCodedError(ErrCodeInvalidRequest, fmt.Sprintf("disallowed download_path %q", req.DownloadPath), nil)
	}
	if strings.ToLower(strings.TrimSpace(req.TargetOS)) != strings.ToLower(strings.TrimSpace(runtimeOS)) ||
		strings.ToLower(strings.TrimSpace(req.TargetArch)) != strings.ToLower(strings.TrimSpace(runtimeArch)) {
		return newCodedError(ErrCodeInvalidRequest, fmt.Sprintf("target %s/%s does not match host %s/%s", req.TargetOS, req.TargetArch, runtimeOS, runtimeArch), nil)
	}
	if req.FileSize <= 0 || req.FileSize > protocol.MaxUpgradeBinaryBytes {
		return newCodedError(ErrCodeInvalidRequest, fmt.Sprintf("invalid file_size %d", req.FileSize), nil)
	}
	if !isLowerHexSHA256(req.SHA256) {
		return newCodedError(ErrCodeInvalidRequest, "invalid target sha256", nil)
	}
	if len(req.ReleaseManifestText) > protocol.MaxReleaseManifestBytes ||
		strings.IndexByte(req.ReleaseManifestText, 0) >= 0 ||
		!utf8.ValidString(req.ReleaseManifestText) {
		return newCodedError(ErrCodeInvalidRequest, "release_manifest_text exceeds size cap or contains invalid bytes", nil)
	}
	if len(req.ReleaseSumsText) > protocol.MaxReleaseSumsBytes ||
		strings.IndexByte(req.ReleaseSumsText, 0) >= 0 ||
		!utf8.ValidString(req.ReleaseSumsText) {
		return newCodedError(ErrCodeInvalidRequest, "release_sums_text exceeds size cap or contains invalid bytes", nil)
	}

	targetVersion := buildinfo.NormalizeVersion(req.TargetVersion)
	if targetVersion == "" {
		return newCodedError(ErrCodeInvalidRequest, "empty target_version", nil)
	}

	// Strict offline trust-chain closure (default).
	if policy.EffectiveVerifyPolicy() == protocol.SelfUpdateVerifyStrict {
		if strings.TrimSpace(req.ReleaseSumsText) == "" ||
			strings.TrimSpace(req.ReleaseSumsSigB64) == "" ||
			strings.TrimSpace(req.ReleaseManifestText) == "" {
			return newCodedError(ErrCodeMissingReleaseSig, "strict mode requires SHA256SUMS, SHA256SUMS.sig, and agent-manifest.json", nil)
		}

		pubKeyRaw := strings.TrimSpace(policy.ReleasePublicKey)
		if pubKeyRaw == "" {
			pubKeyRaw = buildinfo.ReleaseSigningPublicKey
		}
		pubKey, err := buildinfo.ParseReleasePublicKey(pubKeyRaw)
		if err != nil {
			return newCodedError(ErrCodeInvalidReleaseSig, "invalid configured release public key", err)
		}
		if err := buildinfo.VerifyReleaseSignature(pubKey, []byte(req.ReleaseSumsText), req.ReleaseSumsSigB64); err != nil {
			return newCodedError(ErrCodeInvalidReleaseSig, "offline Ed25519 verification of SHA256SUMS.sig failed", err)
		}

		sums, err := ParseSHA256SUMS([]byte(req.ReleaseSumsText))
		if err != nil {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("invalid SHA256SUMS: %v", err), err)
		}

		expectedManifestHash, ok := sums[manifestFilename]
		if !ok {
			return newCodedError(ErrCodeManifestMismatch, "SHA256SUMS missing agent-manifest.json entry", nil)
		}
		actualManifestSum := sha256.Sum256([]byte(req.ReleaseManifestText))
		actualManifestHash := hex.EncodeToString(actualManifestSum[:])
		if subtle.ConstantTimeCompare([]byte(actualManifestHash), []byte(expectedManifestHash)) != 1 {
			return newCodedError(ErrCodeManifestMismatch, "agent-manifest.json hash does not match SHA256SUMS", nil)
		}

		manifest, err := parseStrictAgentManifest([]byte(req.ReleaseManifestText))
		if err != nil {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("invalid agent-manifest.json: %v", err), err)
		}
		if manifest.Version != targetVersion {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("manifest version %q != requested target_version %q", manifest.Version, targetVersion), nil)
		}

		expectedFilename := fmt.Sprintf("apis-agent-%s-%s", req.TargetOS, req.TargetArch)
		var matched *manifestAsset
		for i := range manifest.Assets {
			a := &manifest.Assets[i]
			if a.OS == req.TargetOS && a.Arch == req.TargetArch {
				matched = a
				break
			}
		}
		if matched == nil {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("manifest missing asset for %s/%s", req.TargetOS, req.TargetArch), nil)
		}
		if matched.Filename != expectedFilename {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("manifest asset filename %q != expected %q", matched.Filename, expectedFilename), nil)
		}
		if matched.SizeBytes != req.FileSize {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("manifest size_bytes %d != requested file_size %d", matched.SizeBytes, req.FileSize), nil)
		}
		if subtle.ConstantTimeCompare([]byte(matched.SHA256), []byte(req.SHA256)) != 1 {
			return newCodedError(ErrCodeManifestMismatch, "manifest asset sha256 does not match requested sha256", nil)
		}

		sumsAssetHash, ok := sums[expectedFilename]
		if !ok {
			return newCodedError(ErrCodeManifestMismatch, fmt.Sprintf("SHA256SUMS missing entry for %s", expectedFilename), nil)
		}
		if subtle.ConstantTimeCompare([]byte(sumsAssetHash), []byte(req.SHA256)) != 1 {
			return newCodedError(ErrCodeManifestMismatch, "SHA256SUMS asset hash does not match requested sha256", nil)
		}
	}

	// Anti-downgrade check (DP-3) using verified targetVersion.
	if isDowngradeVersion(currentVersion, targetVersion) {
		if !(policy.AllowDowngrade && req.AllowDowngrade) {
			return newCodedError(ErrCodeDowngradeForbidden, fmt.Sprintf("downgrade from %q to %q is forbidden", currentVersion, targetVersion), nil)
		}
	}

	return nil
}

// isDowngradeVersion reports whether moving from currentVersion to targetVersion
// constitutes a version downgrade.
//   - Both valid SemVer: target < current => downgrade.
//   - Formal SemVer -> dev/non-SemVer => downgrade.
//   - dev/non-SemVer -> SemVer or dev -> dev => allowed (supports dev -> dev tests).
func isDowngradeVersion(currentVersion, targetVersion string) bool {
	curSV, curErr := buildinfo.ParseSemVer(currentVersion)
	tgtSV, tgtErr := buildinfo.ParseSemVer(targetVersion)
	if curErr == nil && tgtErr == nil {
		return buildinfo.CompareSemVer(tgtSV, curSV) < 0
	}
	if curErr == nil && tgtErr != nil {
		return true
	}
	return false
}

// VerifyELFHeader verifies via stdlib debug/elf that filePath is a valid 64-bit
// Linux ELF executable matching targetArch ("amd64" or "arm64").
func VerifyELFHeader(filePath, targetArch string) error {
	f, err := elf.Open(filePath)
	if err != nil {
		return fmt.Errorf("open ELF: %w", err)
	}
	defer f.Close()

	if f.Class != elf.ELFCLASS64 {
		return fmt.Errorf("unexpected ELF class %v (want ELFCLASS64)", f.Class)
	}
	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return fmt.Errorf("unexpected ELF type %v (want ET_EXEC or ET_DYN)", f.Type)
	}
	var wantMachine elf.Machine
	switch strings.ToLower(strings.TrimSpace(targetArch)) {
	case "amd64":
		wantMachine = elf.EM_X86_64
	case "arm64":
		wantMachine = elf.EM_AARCH64
	default:
		return fmt.Errorf("unsupported target arch %q", targetArch)
	}
	if f.Machine != wantMachine {
		return fmt.Errorf("ELF machine mismatch: got %v, want %v", f.Machine, wantMachine)
	}
	return nil
}

// RunPreflight executes the downloaded candidate binary in a tightly bounded
// subprocess (5s timeout, sanitized env, stdin=/dev/null, capped stdout/stderr)
// to verify --version-json and --check-config before touching the live binary.
func RunPreflight(ctx context.Context, binPath string, req protocol.UpgradeReqPayload, configPath string, allowInsecure bool, timeout time.Duration) *CodedError {
	if timeout <= 0 {
		timeout = DefaultPreflightTimeout
	}
	if err := os.Chmod(binPath, 0o700); err != nil {
		return newCodedError(ErrCodePreflightVersionFailed, fmt.Sprintf("chmod preflight binary: %v", err), err)
	}

	// Preflight A: <tmp> --version-json
	stdout, stderr, err := runSanitizedSubprocess(ctx, timeout, binPath, "--version-json")
	if err != nil {
		return newCodedError(ErrCodePreflightVersionFailed, fmt.Sprintf("preflight --version-json failed: %v (stderr=%q)", err, strings.TrimSpace(string(stderr))), err)
	}
	var info buildinfo.Info
	if jerr := json.Unmarshal(stdout, &info); jerr != nil {
		return newCodedError(ErrCodePreflightVersionFailed, fmt.Sprintf("decode --version-json output: %v", jerr), jerr)
	}
	if buildinfo.NormalizeVersion(info.Version) != buildinfo.NormalizeVersion(req.TargetVersion) {
		return newCodedError(ErrCodePreflightVersionFailed, fmt.Sprintf("preflight version %q != target %q", info.Version, req.TargetVersion), nil)
	}
	if !strings.EqualFold(strings.TrimSpace(info.OS), strings.TrimSpace(req.TargetOS)) ||
		!strings.EqualFold(strings.TrimSpace(info.Arch), strings.TrimSpace(req.TargetArch)) {
		return newCodedError(ErrCodePreflightVersionFailed, fmt.Sprintf("preflight os/arch %s/%s != target %s/%s", info.OS, info.Arch, req.TargetOS, req.TargetArch), nil)
	}

	// Preflight B: <tmp> --check-config -config <effectiveConfigPath>
	if strings.TrimSpace(configPath) != "" {
		args := []string{"--check-config", "-config", configPath}
		if allowInsecure {
			args = append(args, "--allow-insecure-transport")
		}
		_, cfgStderr, cerr := runSanitizedSubprocess(ctx, timeout, binPath, args...)
		if cerr != nil {
			return newCodedError(ErrCodePreflightConfigFailed, fmt.Sprintf("preflight --check-config failed: %v (stderr=%q)", cerr, strings.TrimSpace(string(cfgStderr))), cerr)
		}
	}
	return nil
}

// runSanitizedSubprocess executes binPath with a strict timeout, minimal clean
// environment, nil stdin, bounded output buffers, and process-group kill on timeout.
func runSanitizedSubprocess(parentCtx context.Context, timeout time.Duration, binPath string, args ...string) ([]byte, []byte, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if timeout <= 0 {
		timeout = DefaultPreflightTimeout
	}
	subCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	cmd := exec.Command(binPath, args...)
	cmd.Stdin = nil
	cmd.Env = sanitizedSubprocessEnv()
	configurePreflightCmd(cmd)

	outBuf := newLimitedBuffer(MaxPreflightStdoutBytes)
	errBuf := newLimitedBuffer(MaxPreflightStderrBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	releaseSubprocess, err := executor.StartProtectedSubprocess(cmd)
	if err != nil {
		return nil, nil, err
	}
	defer releaseSubprocess()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		return outBuf.Bytes(), errBuf.Bytes(), err
	case <-subCtx.Done():
		killPreflightCmd(cmd)
		<-waitCh
		return outBuf.Bytes(), errBuf.Bytes(), subCtx.Err()
	}
}

func sanitizedSubprocessEnv() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/tmp",
		"LANG=C",
	}
}

type limitedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newLimitedBuffer(max int) *limitedBuffer {
	return &limitedBuffer{max: max}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	// Always report len(p) written so the child process never blocks on SIGPIPE.
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out
}

func sha256FileHex(path string, maxBytes int64) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	var r io.Reader = f
	if maxBytes > 0 {
		r = io.LimitReader(f, maxBytes+1)
	}
	n, err := io.Copy(h, r)
	if err != nil {
		return "", 0, err
	}
	if maxBytes > 0 && n > maxBytes {
		return "", n, fmt.Errorf("file %q exceeds max limit %d bytes", path, maxBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
