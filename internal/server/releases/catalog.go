package releases

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	stdbuildinfo "debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
)

// Hard size caps and filenames for local/builtin Agent release bundles.
const (
	MaxBinaryBytes   int64 = 64 * 1024 * 1024 // 64 MiB
	MaxManifestBytes int64 = 8 * 1024         // 8 KiB
	MaxSumsBytes     int64 = 16 * 1024        // 16 KiB
	MaxSigBytes      int64 = 4 * 1024         // 4 KiB

	ManifestFilename = "agent-manifest.json"
	SumsFilename     = "SHA256SUMS"
	SumsSigFilename  = "SHA256SUMS.sig"

	SourceLocal   = "local"
	SourceBuiltin = "builtin"
	SourceNone    = "none"
)

// Sentinel errors returned by release asset lookup and TOCTOU-verified opening.
var (
	ErrAssetNotFound = errors.New("releases: asset not found")
	ErrAssetChanged  = errors.New("releases: asset changed on disk")
)

type supportedTarget struct {
	OS       string
	Arch     string
	Filename string
}

var supportedTargets = []supportedTarget{
	{OS: "linux", Arch: "amd64", Filename: "apis-agent-linux-amd64"},
	{OS: "linux", Arch: "arm64", Filename: "apis-agent-linux-arm64"},
}

// Config configures a local ReleaseCatalog scanner.
type Config struct {
	// PrimaryDir is typically APIS_DOWNLOADS_DIR (e.g. /data/downloads).
	PrimaryDir string
	// FallbackDir is typically the container-embedded directory (/app/downloads).
	// Strict directory isolation is enforced: FallbackDir is used as a whole
	// only when PrimaryDir has no candidate agent binaries.
	FallbackDir string
	// ReleasePublicKey overrides buildinfo.ReleaseSigningPublicKey when non-empty.
	ReleasePublicKey string
	// OnlineSyncEnabled reports whether Phase 4 manual GitHub Releases sync is active.
	OnlineSyncEnabled bool
	// GitHubRepo is the validated owner/repo hint surfaced in system version metadata.
	GitHubRepo string
	// Now overrides clock in tests.
	Now func() time.Time
}

// Warning describes a structured diagnostic emitted during release scanning.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Asset describes a single verified hosted Agent binary.
type Asset struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Version   string `json:"version"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Signed    bool   `json:"signed"`
	SourceDir string `json:"source_dir"`

	fullPath string
}

// Snapshot is an immutable point-in-time inventory of hosted Agent release assets.
type Snapshot struct {
	Ready                    bool      `json:"ready"`
	TargetVersion            string    `json:"target_version"`
	Source                   string    `json:"source"`
	Signed                   bool      `json:"signed"`
	SignatureVerified        bool      `json:"signature_verified"`
	OnlineSyncEnabled        bool      `json:"online_sync_enabled"`
	GitHubRepo               string    `json:"github_repo,omitempty"`
	ReleasePubkeyFingerprint string    `json:"release_pubkey_fingerprint"`
	ScannedAt                time.Time `json:"scanned_at"`
	Assets                   []Asset   `json:"assets"`
	MissingArches            []string  `json:"missing_arches"`
	Warnings                 []Warning `json:"warnings"`

	// Raw bundle texts kept in memory for UPGRADE_REQ offline trust-chain binding.
	ManifestText string `json:"-"`
	SumsText     string `json:"-"`
	SumsSigB64   string `json:"-"`
}

// AgentManifest represents agent-manifest.json (schema_version=1).
type AgentManifest struct {
	SchemaVersion int             `json:"schema_version"`
	Version       string          `json:"version"`
	GitCommit     string          `json:"git_commit,omitempty"`
	BuildTime     string          `json:"build_time,omitempty"`
	Assets        []ManifestAsset `json:"assets"`
}

// ManifestAsset describes a binary entry inside agent-manifest.json.
type ManifestAsset struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// Catalog scans and caches verified local/builtin Agent release assets.
// It never executes any binary from the downloads directories.
type Catalog struct {
	primaryDir        string
	fallbackDir       string
	pubKeyB64         string
	pubKey            ed25519.PublicKey
	pubKeyErr         error
	pubKeyFingerprint string
	onlineSyncEnabled bool
	githubRepo        string
	nowFn             func() time.Time

	mu       sync.RWMutex
	snapshot Snapshot
}

// NewCatalog initializes a Catalog and performs an initial directory scan.
func NewCatalog(cfg Config) *Catalog {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	pubKeyB64 := strings.TrimSpace(cfg.ReleasePublicKey)
	if pubKeyB64 == "" {
		pubKeyB64 = buildinfo.ReleaseSigningPublicKey
	}
	pubKey, pubErr := buildinfo.ParseReleasePublicKey(pubKeyB64)
	fp := ""
	if pubErr == nil {
		fp = buildinfo.ReleasePublicKeyFingerprint(pubKeyB64)
	}

	primary := cleanDir(cfg.PrimaryDir)
	fallback := cleanDir(cfg.FallbackDir)
	if fallback == primary {
		fallback = ""
	}

	c := &Catalog{
		primaryDir:        primary,
		fallbackDir:       fallback,
		pubKeyB64:         pubKeyB64,
		pubKey:            pubKey,
		pubKeyErr:         pubErr,
		pubKeyFingerprint: fp,
		onlineSyncEnabled: cfg.OnlineSyncEnabled,
		githubRepo:        strings.TrimSpace(cfg.GitHubRepo),
		nowFn:             nowFn,
	}
	c.Rescan()
	return c
}

// Current returns a deep-copied snapshot of the last catalog scan.
func (c *Catalog) Current() Snapshot {
	c.mu.RLock()
	snap := cloneSnapshot(c.snapshot)
	c.mu.RUnlock()
	return snap
}

// Rescan scans the configured download directories (without holding locks across
// disk I/O), atomically replaces the cached snapshot, and returns a copy.
func (c *Catalog) Rescan() Snapshot {
	snap := c.scan()
	c.mu.Lock()
	c.snapshot = snap
	c.mu.Unlock()
	return cloneSnapshot(snap)
}

// FindAsset returns the verified asset for (osName, arch) from the cached snapshot.
func (c *Catalog) FindAsset(osName, arch string) (Asset, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, a := range c.snapshot.Assets {
		if a.OS == osName && a.Arch == arch {
			return a, true
		}
	}
	return Asset{}, false
}

// OpenVerifiedAsset opens the hosted binary for (osName, arch) and verifies via
// Lstat + SameFile + full streaming SHA-256 that the on-disk file has not been
// swapped or mutated since expectedSHA256 was captured. Returns ErrAssetChanged
// on any TOCTOU mismatch and ErrAssetNotFound if no asset exists for the target.
func (c *Catalog) OpenVerifiedAsset(osName, arch, expectedSHA256 string) (*os.File, Asset, error) {
	expected := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if !isValidSHA256Hex(expected) {
		return nil, Asset{}, fmt.Errorf("%w: invalid expected sha256", ErrAssetChanged)
	}

	asset, ok := c.FindAsset(osName, arch)
	if !ok {
		return nil, Asset{}, ErrAssetNotFound
	}
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(asset.SHA256)), []byte(expected)) != 1 {
		return nil, Asset{}, ErrAssetChanged
	}
	if asset.fullPath == "" {
		return nil, Asset{}, ErrAssetNotFound
	}

	linfo, err := os.Lstat(asset.fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, Asset{}, ErrAssetChanged
		}
		return nil, Asset{}, fmt.Errorf("lstat release asset: %w", err)
	}
	if !linfo.Mode().IsRegular() || linfo.Mode()&os.ModeSymlink != 0 {
		return nil, Asset{}, fmt.Errorf("%w: asset is not a regular file", ErrAssetChanged)
	}

	f, err := os.Open(asset.fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, Asset{}, ErrAssetChanged
		}
		return nil, Asset{}, fmt.Errorf("open release asset: %w", err)
	}

	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, Asset{}, fmt.Errorf("stat open release asset: %w", err)
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, Asset{}, fmt.Errorf("%w: file swapped during open", ErrAssetChanged)
	}
	if finfo.Size() <= 0 || finfo.Size() > MaxBinaryBytes || finfo.Size() != asset.SizeBytes {
		_ = f.Close()
		return nil, Asset{}, fmt.Errorf("%w: file size mismatch", ErrAssetChanged)
	}

	actualHash, n, err := hashStreamBounded(f, MaxBinaryBytes)
	if err != nil {
		_ = f.Close()
		return nil, Asset{}, fmt.Errorf("%w: %v", ErrAssetChanged, err)
	}
	if n != asset.SizeBytes || subtle.ConstantTimeCompare([]byte(actualHash), []byte(expected)) != 1 {
		_ = f.Close()
		return nil, Asset{}, ErrAssetChanged
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, Asset{}, fmt.Errorf("rewind verified release asset: %w", err)
	}
	return f, asset, nil
}

func (c *Catalog) scan() Snapshot {
	snap := Snapshot{
		Ready:                    false,
		Source:                   SourceNone,
		OnlineSyncEnabled:        c.onlineSyncEnabled,
		GitHubRepo:               c.githubRepo,
		ReleasePubkeyFingerprint: c.pubKeyFingerprint,
		ScannedAt:                c.nowFn().UTC(),
		Assets:                   []Asset{},
		MissingArches:            allMissingArches(),
		Warnings:                 []Warning{},
	}

	selectedDir, source := c.selectBundleDir()
	if selectedDir == "" {
		return snap
	}
	snap.Source = source

	// 1. Read and parse SHA256SUMS (mandatory for remote upgrades).
	sumsRaw, err := readRegularFileBounded(filepath.Join(selectedDir, SumsFilename), MaxSumsBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "missing_sha256sums",
				Message: fmt.Sprintf("目录 %s 缺少 SHA256SUMS 校验文件，无法用于远程升级", selectedDir),
			})
		} else {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_sha256sums",
				Message: fmt.Sprintf("读取 SHA256SUMS 失败: %v", err),
			})
		}
		return snap
	}
	sumsMap, err := parseSHA256SUMS(sumsRaw)
	if err != nil {
		snap.Warnings = append(snap.Warnings, Warning{
			Code:    "invalid_sha256sums",
			Message: fmt.Sprintf("解析 SHA256SUMS 失败: %v", err),
		})
		return snap
	}
	snap.SumsText = string(sumsRaw)

	// 2. Verify SHA256SUMS.sig if present (Fail-Closed on invalid signature!).
	sigPath := filepath.Join(selectedDir, SumsSigFilename)
	sigVerified := false
	if _, lerr := os.Lstat(sigPath); lerr == nil {
		if c.pubKeyErr != nil {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_release_pubkey",
				Message: fmt.Sprintf("内置或配置的离线发布公钥无效，已拒绝整个目录: %v", c.pubKeyErr),
			})
			return snap
		}
		sigRaw, serr := readRegularFileBounded(sigPath, MaxSigBytes)
		if serr != nil {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_release_signature",
				Message: fmt.Sprintf("读取 SHA256SUMS.sig 失败，已 Fail-Closed 阻断远程升级: %v", serr),
			})
			return snap
		}
		if verr := buildinfo.VerifyReleaseSignature(c.pubKey, sumsRaw, string(sigRaw)); verr != nil {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_release_signature",
				Message: "SHA256SUMS.sig 离线 Ed25519 验签失败，已 Fail-Closed 拒绝当前目录的全部远程升级资产",
			})
			return snap
		}
		sigVerified = true
		snap.SignatureVerified = true
		snap.SumsSigB64 = strings.TrimSpace(string(sigRaw))
	} else if !errors.Is(lerr, os.ErrNotExist) {
		snap.Warnings = append(snap.Warnings, Warning{
			Code:    "invalid_release_signature",
			Message: fmt.Sprintf("检查 SHA256SUMS.sig 失败: %v", lerr),
		})
		return snap
	}

	// 3. Parse agent-manifest.json if present and verify against SHA256SUMS.
	var (
		manifest            *AgentManifest
		manifestByKey       map[string]ManifestAsset
		manifestInSums      bool
		hasManifestFile     bool
	)
	manifestPath := filepath.Join(selectedDir, ManifestFilename)
	if _, lerr := os.Lstat(manifestPath); lerr == nil {
		hasManifestFile = true
		manifestRaw, merr := readRegularFileBounded(manifestPath, MaxManifestBytes)
		if merr != nil {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_agent_manifest",
				Message: fmt.Sprintf("读取 agent-manifest.json 失败: %v", merr),
			})
			return snap
		}
		if bytes.IndexByte(manifestRaw, 0) >= 0 || !utf8.Valid(manifestRaw) {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_agent_manifest",
				Message: "agent-manifest.json 包含非法字符或 NUL 字节",
			})
			return snap
		}

		if expectedManifestHash, ok := sumsMap[ManifestFilename]; ok {
			manifestInSums = true
			actualSum := sha256.Sum256(manifestRaw)
			actualHex := hex.EncodeToString(actualSum[:])
			if subtle.ConstantTimeCompare([]byte(actualHex), []byte(expectedManifestHash)) != 1 {
				snap.Warnings = append(snap.Warnings, Warning{
					Code:    "manifest_checksum_mismatch",
					Message: "agent-manifest.json 哈希与 SHA256SUMS 不一致，已拒绝当前目录资产",
				})
				return snap
			}
		}

		parsed, perr := parseAgentManifest(manifestRaw)
		if perr != nil {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "invalid_agent_manifest",
				Message: fmt.Sprintf("解析 agent-manifest.json 失败: %v", perr),
			})
			return snap
		}
		manifest = parsed
		snap.ManifestText = string(manifestRaw)
		manifestByKey = make(map[string]ManifestAsset, len(parsed.Assets))
		for _, ma := range parsed.Assets {
			key := ma.OS + "/" + ma.Arch
			manifestByKey[key] = ma
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		snap.Warnings = append(snap.Warnings, Warning{
			Code:    "invalid_agent_manifest",
			Message: fmt.Sprintf("检查 agent-manifest.json 失败: %v", lerr),
		})
		return snap
	}

	// Determine bundle-level strict offline signing eligibility.
	// Strict mode requires SHA256SUMS.sig verified AND agent-manifest.json covered by SHA256SUMS.
	bundleSigned := sigVerified && hasManifestFile && manifestInSums
	if !sigVerified {
		snap.Warnings = append(snap.Warnings, Warning{
			Code:    "unsigned_release_bundle",
			Message: "当前托管包未带离线发布签名（SHA256SUMS.sig），仅本地配置 verify_release_signature=server_only 的节点可执行远程升级",
		})
	} else if !hasManifestFile {
		snap.Warnings = append(snap.Warnings, Warning{
			Code:    "missing_agent_manifest",
			Message: "当前目录缺少 agent-manifest.json，无法完成 strict 模式离线版本闭环，仅 server_only 节点可用",
		})
	} else if !manifestInSums {
		snap.Warnings = append(snap.Warnings, Warning{
			Code:    "manifest_not_in_sha256sums",
			Message: "agent-manifest.json 未纳入 SHA256SUMS 签名校验，无法满足 strict 模式离线闭环，仅 server_only 节点可用",
		})
	}

	// 4. Inspect each supported target binary strictly inside selectedDir.
	verifiedAssets := make([]Asset, 0, len(supportedTargets))
	missingArches := make([]string, 0, len(supportedTargets))

	for _, target := range supportedTargets {
		archKey := target.OS + "/" + target.Arch
		binPath := filepath.Join(selectedDir, target.Filename)
		linfo, lerr := os.Lstat(binPath)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				missingArches = append(missingArches, archKey)
				continue
			}
			missingArches = append(missingArches, archKey)
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "asset_read_error",
				Message: fmt.Sprintf("检查 %s 失败: %v", target.Filename, lerr),
			})
			continue
		}
		if !linfo.Mode().IsRegular() || linfo.Mode()&os.ModeSymlink != 0 {
			missingArches = append(missingArches, archKey)
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "symlink_rejected",
				Message: fmt.Sprintf("拒绝符号链接或非常规文件 %s", target.Filename),
			})
			continue
		}
		if linfo.Size() <= 0 || linfo.Size() > MaxBinaryBytes {
			missingArches = append(missingArches, archKey)
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "asset_size_exceeded",
				Message: fmt.Sprintf("%s 体积 %d 字节超出允许范围 (1B..%dB)", target.Filename, linfo.Size(), MaxBinaryBytes),
			})
			continue
		}

		expectedHash, inSums := sumsMap[target.Filename]
		if !inSums {
			missingArches = append(missingArches, archKey)
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "checksum_missing",
				Message: fmt.Sprintf("SHA256SUMS 中缺少 %s 的哈希条目", target.Filename),
			})
			continue
		}

		actualHash, actualSize, herr := hashRegularFile(binPath, linfo, MaxBinaryBytes)
		if herr != nil {
			missingArches = append(missingArches, archKey)
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "asset_read_error",
				Message: fmt.Sprintf("计算 %s SHA-256 失败: %v", target.Filename, herr),
			})
			continue
		}
		if subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedHash)) != 1 {
			missingArches = append(missingArches, archKey)
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "checksum_mismatch",
				Message: fmt.Sprintf("%s 的实际 SHA-256 与 SHA256SUMS 不匹配，已拒绝使用", target.Filename),
			})
			continue
		}

		var version string
		if manifest != nil {
			ma, ok := manifestByKey[archKey]
			if !ok {
				missingArches = append(missingArches, archKey)
				snap.Warnings = append(snap.Warnings, Warning{
					Code:    "manifest_asset_missing",
					Message: fmt.Sprintf("agent-manifest.json 中缺少 %s 资产条目", archKey),
				})
				continue
			}
			if ma.Filename != target.Filename ||
				ma.SizeBytes != actualSize ||
				subtle.ConstantTimeCompare([]byte(strings.ToLower(ma.SHA256)), []byte(actualHash)) != 1 {
				missingArches = append(missingArches, archKey)
				snap.Warnings = append(snap.Warnings, Warning{
					Code:    "manifest_asset_mismatch",
					Message: fmt.Sprintf("%s 与 agent-manifest.json 元数据（文件名/体积/哈希）不一致，已拒绝使用", target.Filename),
				})
				continue
			}
			version = manifest.Version
		} else {
			extracted, err := extractVersionFromBinary(binPath)
			if err != nil || extracted == "" {
				missingArches = append(missingArches, archKey)
				snap.Warnings = append(snap.Warnings, Warning{
					Code:    "version_unknown",
					Message: fmt.Sprintf("无法从 %s 提取有效版本号（缺少 agent-manifest.json 且二进制未嵌入版本 ldflags），已拒绝自动远程升级", target.Filename),
				})
				continue
			}
			version = extracted
		}

		verifiedAssets = append(verifiedAssets, Asset{
			OS:        target.OS,
			Arch:      target.Arch,
			Version:   version,
			Filename:  target.Filename,
			SizeBytes: actualSize,
			SHA256:    actualHash,
			Signed:    bundleSigned,
			SourceDir: selectedDir,
			fullPath:  binPath,
		})
	}

	// Ensure all verified assets share a single consistent target version.
	if len(verifiedAssets) > 0 {
		targetVer := verifiedAssets[0].Version
		consistent := true
		for _, a := range verifiedAssets[1:] {
			if a.Version != targetVer {
				consistent = false
				break
			}
		}
		if !consistent {
			snap.Warnings = append(snap.Warnings, Warning{
				Code:    "mixed_asset_versions",
				Message: "目录内不同架构的 Agent 二进制版本号不一致，已拒绝用于远程升级",
			})
			snap.MissingArches = allMissingArches()
			return snap
		}
		snap.Ready = true
		snap.TargetVersion = targetVer
		snap.Signed = bundleSigned
		snap.Assets = verifiedAssets
		snap.MissingArches = missingArches
	} else {
		snap.MissingArches = allMissingArches()
	}

	return snap
}

// selectBundleDir enforces strict directory isolation: PrimaryDir is chosen if
// it contains any candidate agent binary file (or a SHA256SUMS.sig tampering
// marker alongside release files). Only when PrimaryDir has no candidate agent
// binaries does Catalog fall back wholesale to FallbackDir.
func (c *Catalog) selectBundleDir() (string, string) {
	if c.primaryDir != "" && dirHasAnyAgentBinary(c.primaryDir) {
		return c.primaryDir, SourceLocal
	}
	if c.fallbackDir != "" && dirHasAnyAgentBinary(c.fallbackDir) {
		return c.fallbackDir, SourceBuiltin
	}
	return "", SourceNone
}

func dirHasAnyAgentBinary(dir string) bool {
	for _, target := range supportedTargets {
		if _, err := os.Lstat(filepath.Join(dir, target.Filename)); err == nil {
			return true
		}
	}
	return false
}

func readRegularFileBounded(filePath string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(filePath)
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() || linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("path %q is not a regular file (symlinks/directories forbidden)", filepath.Base(filePath))
	}
	if linfo.Size() > maxBytes {
		return nil, fmt.Errorf("file %q size %d exceeds max limit %d", filepath.Base(filePath), linfo.Size(), maxBytes)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q changed during open", filepath.Base(filePath))
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds max limit %d bytes", filepath.Base(filePath), maxBytes)
	}
	return raw, nil
}

func hashRegularFile(filePath string, linfo os.FileInfo, maxBytes int64) (string, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() {
		return "", 0, errors.New("file changed or replaced during read")
	}
	return hashStreamBounded(f, maxBytes)
}

func hashStreamBounded(r io.Reader, maxBytes int64) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, maxBytes+1))
	if err != nil {
		return "", 0, err
	}
	if n == 0 {
		return "", 0, errors.New("empty file")
	}
	if n > maxBytes {
		return "", n, fmt.Errorf("file exceeds max limit %d bytes", maxBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func parseSHA256SUMS(raw []byte) (map[string]string, error) {
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, errors.New("contains NUL byte")
	}
	out := make(map[string]string)
	lines := strings.Split(string(raw), "\n")
	for idx, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) != 2 {
			return nil, fmt.Errorf("line %d: malformed entry", idx+1)
		}
		digest := strings.ToLower(fields[0])
		if !isValidSHA256Hex(digest) {
			return nil, fmt.Errorf("line %d: invalid sha256 hex", idx+1)
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
			return nil, fmt.Errorf("line %d: invalid filename %q", idx+1, fields[1])
		}
		if prev, dup := out[name]; dup && prev != digest {
			return nil, fmt.Errorf("line %d: conflicting duplicate entry for %q", idx+1, name)
		}
		out[name] = digest
	}
	if len(out) == 0 {
		return nil, errors.New("empty SHA256SUMS")
	}
	return out, nil
}

func parseAgentManifest(raw []byte) (*AgentManifest, error) {
	var m AgentManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported schema_version %d (want 1)", m.SchemaVersion)
	}
	m.Version = buildinfo.NormalizeVersion(m.Version)
	if m.Version == "" {
		return nil, errors.New("empty manifest version")
	}
	if len(m.Assets) == 0 {
		return nil, errors.New("manifest contains no assets")
	}
	seen := make(map[string]struct{}, len(m.Assets))
	for i := range m.Assets {
		a := &m.Assets[i]
		a.OS = strings.ToLower(strings.TrimSpace(a.OS))
		a.Arch = strings.ToLower(strings.TrimSpace(a.Arch))
		a.Filename = strings.TrimSpace(a.Filename)
		a.SHA256 = strings.ToLower(strings.TrimSpace(a.SHA256))
		if a.OS == "" || a.Arch == "" || a.Filename == "" {
			return nil, fmt.Errorf("asset[%d]: missing os/arch/filename", i)
		}
		if strings.ContainsAny(a.Filename, `/\`) || a.Filename == "." || a.Filename == ".." {
			return nil, fmt.Errorf("asset[%d]: invalid filename %q", i, a.Filename)
		}
		if a.SizeBytes <= 0 || a.SizeBytes > MaxBinaryBytes {
			return nil, fmt.Errorf("asset[%d]: invalid size_bytes %d", i, a.SizeBytes)
		}
		if !isValidSHA256Hex(a.SHA256) {
			return nil, fmt.Errorf("asset[%d]: invalid sha256", i)
		}
		key := a.OS + "/" + a.Arch
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("duplicate asset entry for %s", key)
		}
		seen[key] = struct{}{}
	}
	return &m, nil
}

// extractVersionFromBinary reads Go's embedded `.go.buildinfo` metadata using
// stdlib debug/buildinfo.ReadFile (pure Go, cross-arch safe, zero execution).
func extractVersionFromBinary(binPath string) (string, error) {
	bi, err := stdbuildinfo.ReadFile(binPath)
	if err != nil {
		return "", err
	}
	return extractVersionFromBuildInfo(bi)
}

func extractVersionFromBuildInfo(bi *stdbuildinfo.BuildInfo) (string, error) {
	if bi == nil {
		return "", errors.New("nil buildinfo")
	}
	for _, s := range bi.Settings {
		if s.Key == "-ldflags" {
			if v := extractVersionFromLDFlags(s.Value); v != "" {
				return v, nil
			}
		}
	}
	// Go 1.24+ embeds the VCS tag into Main.Version even when -trimpath strips
	// -ldflags from BuildInfo.Settings. Accept only clean, non-dirty, non-pseudo
	// SemVer tags so untagged dev builds never masquerade as formal releases.
	if v := extractCleanMainVersion(bi.Main.Version); v != "" {
		return v, nil
	}
	return "", errors.New("no embedded buildinfo version found in binary")
}

func extractCleanMainVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "(devel)" || strings.Contains(strings.ToLower(s), "dirty") {
		return ""
	}
	sv, err := buildinfo.ParseSemVer(s)
	if err != nil {
		return ""
	}
	if sv.Build != "" || isGoPseudoPrerelease(sv.Prerelease) {
		return ""
	}
	return sv.String()
}

// isGoPseudoPrerelease detects Go module VCS pseudo-version prerelease segments
// such as "0.20261215091600-a92ad02d1e27" or "20261215091600-a92ad02d1e27".
func isGoPseudoPrerelease(parts []string) bool {
	if len(parts) == 0 {
		return false
	}
	last := parts[len(parts)-1]
	dashIdx := strings.IndexByte(last, '-')
	if dashIdx != 14 {
		return false
	}
	tsPart := last[:dashIdx]
	revPart := last[dashIdx+1:]
	if len(revPart) < 12 {
		return false
	}
	for i := 0; i < len(tsPart); i++ {
		if tsPart[i] < '0' || tsPart[i] > '9' {
			return false
		}
	}
	for i := 0; i < len(revPart); i++ {
		ch := revPart[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}

// extractVersionFromLDFlags parses Go linker `-X` flags to recover injected
// `internal/buildinfo.Version` (preferred) or `main.defaultAgentVersion` (legacy).
func extractVersionFromLDFlags(ldflags string) string {
	tokens := splitShellWords(ldflags)
	var primary, legacy string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		var arg string
		switch {
		case tok == "-X" && i+1 < len(tokens):
			i++
			arg = tokens[i]
		case strings.HasPrefix(tok, "-X="):
			arg = strings.TrimPrefix(tok, "-X=")
		case strings.HasPrefix(tok, "-X") && len(tok) > 2:
			arg = tok[2:]
		default:
			continue
		}

		eqIdx := strings.IndexByte(arg, '=')
		var key, val string
		if eqIdx > 0 {
			key = arg[:eqIdx]
			val = arg[eqIdx+1:]
		} else if i+1 < len(tokens) {
			key = arg
			i++
			val = tokens[i]
		} else {
			continue
		}

		val = buildinfo.NormalizeVersion(val)
		if val == "" {
			continue
		}
		if key == "github.com/OOKAMISAMA/APIS/internal/buildinfo.Version" ||
			strings.HasSuffix(key, "/internal/buildinfo.Version") {
			primary = val
		} else if key == "main.defaultAgentVersion" {
			legacy = val
		}
	}
	if primary != "" && !strings.EqualFold(primary, buildinfo.ChannelDev) {
		return primary
	}
	if legacy != "" && !strings.EqualFold(legacy, buildinfo.ChannelDev) {
		return legacy
	}
	if primary != "" {
		return primary
	}
	return legacy
}

func splitShellWords(s string) []string {
	var words []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			hasToken = true
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		if inDouble {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			} else {
				cur.WriteByte(ch)
			}
			hasToken = true
			continue
		}
		switch ch {
		case '\\':
			escaped = true
			hasToken = true
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case ' ', '\t', '\r', '\n':
			if hasToken {
				words = append(words, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if hasToken {
		words = append(words, cur.String())
	}
	return words
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}

func cleanDir(d string) string {
	trimmed := strings.TrimSpace(d)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

func allMissingArches() []string {
	out := make([]string, 0, len(supportedTargets))
	for _, t := range supportedTargets {
		out = append(out, t.OS+"/"+t.Arch)
	}
	sort.Strings(out)
	return out
}

func cloneSnapshot(src Snapshot) Snapshot {
	cp := src
	cp.Assets = make([]Asset, len(src.Assets))
	copy(cp.Assets, src.Assets)
	cp.MissingArches = make([]string, len(src.MissingArches))
	copy(cp.MissingArches, src.MissingArches)
	cp.Warnings = make([]Warning, len(src.Warnings))
	copy(cp.Warnings, src.Warnings)
	return cp
}
