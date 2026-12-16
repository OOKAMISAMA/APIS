package releases

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// DefaultGitHubRepo is the default upstream repository used for manual release sync.
	DefaultGitHubRepo = "OOKAMISAMA/APIS"

	// InstallScriptFilename is an optional release asset synced when covered by SHA256SUMS.
	InstallScriptFilename = "install-agent.sh"

	// Hard body caps for GitHub release API metadata and optional install script.
	MaxReleaseMetaBytes   int64 = 1 * 1024 * 1024 // 1 MiB
	MaxInstallScriptBytes int64 = 1 * 1024 * 1024 // 1 MiB

	maxSyncRedirects = 5

	defaultMetadataTimeout = 20 * time.Second
	defaultSmallTimeout    = 30 * time.Second
	defaultBinaryTimeout   = 120 * time.Second
	defaultOverallTimeout  = 5 * time.Minute
	defaultGitHubAPIBase   = "https://api.github.com"
)

var (
	reGitHubRepo  = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	reReleaseTag  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	allowedGHHost = map[string]struct{}{
		"api.github.com":                       {},
		"github.com":                           {},
		"objects.githubusercontent.com":        {},
		"release-assets.githubusercontent.com": {},
	}
)

// SyncError is a structured domain error returned by GitHubSyncer with HTTP status and machine code.
type SyncError struct {
	HTTPStatus int
	Code       string
	Message    string
	Err        error
}

func (e *SyncError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *SyncError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AsSyncError extracts a structured *SyncError if present in err's chain.
func AsSyncError(err error) (*SyncError, bool) {
	var se *SyncError
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}

// ValidateGitHubRepo validates an "owner/repo" string strictly against path traversal.
func ValidateGitHubRepo(raw string) (string, error) {
	if raw == "" {
		return DefaultGitHubRepo, nil
	}
	if raw != strings.TrimSpace(raw) || !reGitHubRepo.MatchString(raw) {
		return "", fmt.Errorf("invalid APIS_GITHUB_REPO %q: must match owner/repo", raw)
	}
	parts := strings.Split(raw, "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid APIS_GITHUB_REPO %q: must match owner/repo", raw)
	}
	for _, seg := range parts {
		if seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return "", fmt.Errorf("invalid APIS_GITHUB_REPO %q: path traversal segment rejected", raw)
		}
	}
	return raw, nil
}

// ValidateReleaseTag validates a requested GitHub Release tag strictly.
// Rejects path separators, "..", query/fragment delimiters, whitespace, and control chars.
func ValidateReleaseTag(tag string) error {
	if tag == "" {
		return &SyncError{
			HTTPStatus: http.StatusBadRequest,
			Code:       "invalid_release_tag",
			Message:    "发布版本 Tag 不能为空",
		}
	}
	if strings.Contains(tag, "..") || !reReleaseTag.MatchString(tag) {
		return &SyncError{
			HTTPStatus: http.StatusBadRequest,
			Code:       "invalid_release_tag",
			Message:    "发布版本 Tag 格式非法（仅允许字母、数字及 . _ -，禁止路径符号、..、?、# 与空白）",
		}
	}
	return nil
}

// GitHubSyncConfig configures manual GitHub Releases synchronization into APIS_DOWNLOADS_DIR.
type GitHubSyncConfig struct {
	// Enabled controls whether online sync is allowed (inverse of APIS_DISABLE_ONLINE_RELEASE_SYNC).
	Enabled bool
	// Catalog is rescanned after atomic replacement; also supplies default TargetDir & ReleasePublicKey.
	Catalog *Catalog
	// TargetDir is the persistent downloads directory (defaults to Catalog.primaryDir).
	TargetDir string
	// GitHubRepo defaults to DefaultGitHubRepo ("OOKAMISAMA/APIS").
	GitHubRepo string
	// GitHubToken is an optional bearer token for api.github.com only (never logged, stripped on cross-host redirects).
	GitHubToken string
	// ReleasePublicKey overrides buildinfo.ReleaseSigningPublicKey when non-empty.
	ReleasePublicKey string

	// Optional timeout & clock overrides (primarily for deterministic tests).
	MetadataTimeout time.Duration
	SmallTimeout    time.Duration
	BinaryTimeout   time.Duration
	OverallTimeout  time.Duration
	Now             func() time.Time
	ServerVersionFn func() string

	// Optional netguard Resolver / ProxyFunc overrides for tests.
	Resolver  netguard.Resolver
	ProxyFunc func(*http.Request) (*url.URL, error)

	// testTransport overrides the underlying RoundTripper in unit tests ONLY.
	// Production callers leave this nil so netguard.SafeRoundTripper (PolicyStrict + RequireHTTPS) is always used.
	testTransport http.RoundTripper
}

// SyncResult describes a completed, offline-verified GitHub Releases synchronization.
type SyncResult struct {
	AgentReleases Snapshot  `json:"agent_releases"`
	SyncedTag     string    `json:"synced_tag"`
	SyncedAt      time.Time `json:"synced_at"`
	GitHubRepo    string    `json:"github_repo"`
}

// GitHubSyncer performs on-demand, admin-triggered synchronization of signed Agent
// release bundles from GitHub Releases into TargetDir. It never runs in the background.
type GitHubSyncer struct {
	enabled         bool
	catalog         *Catalog
	targetDir       string
	githubRepo      string
	githubToken     string
	pubKey          ed25519.PublicKey
	pubKeyErr       error
	metadataTimeout time.Duration
	smallTimeout    time.Duration
	binaryTimeout   time.Duration
	overallTimeout  time.Duration
	nowFn           func() time.Time
	serverVersionFn func() string

	safeRT     *netguard.SafeRoundTripper
	httpClient *http.Client

	mu sync.Mutex // single-flight lock via TryLock
}

// NewGitHubSyncer validates cfg and constructs a GitHubSyncer without making any network calls.
func NewGitHubSyncer(cfg GitHubSyncConfig) (*GitHubSyncer, error) {
	repo, err := ValidateGitHubRepo(cfg.GitHubRepo)
	if err != nil {
		return nil, err
	}

	targetDir := cleanDir(cfg.TargetDir)
	if targetDir == "" && cfg.Catalog != nil {
		targetDir = cfg.Catalog.primaryDir
	}

	pubKeyB64 := strings.TrimSpace(cfg.ReleasePublicKey)
	if pubKeyB64 == "" && cfg.Catalog != nil {
		pubKeyB64 = cfg.Catalog.pubKeyB64
	}
	if pubKeyB64 == "" {
		pubKeyB64 = buildinfo.ReleaseSigningPublicKey
	}
	pubKey, pubErr := buildinfo.ParseReleasePublicKey(pubKeyB64)

	metadataTimeout := cfg.MetadataTimeout
	if metadataTimeout <= 0 {
		metadataTimeout = defaultMetadataTimeout
	}
	smallTimeout := cfg.SmallTimeout
	if smallTimeout <= 0 {
		smallTimeout = defaultSmallTimeout
	}
	binaryTimeout := cfg.BinaryTimeout
	if binaryTimeout <= 0 {
		binaryTimeout = defaultBinaryTimeout
	}
	overallTimeout := cfg.OverallTimeout
	if overallTimeout <= 0 {
		overallTimeout = defaultOverallTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	serverVersionFn := cfg.ServerVersionFn
	if serverVersionFn == nil {
		serverVersionFn = func() string { return buildinfo.Current().Version }
	}

	var (
		safeRT    *netguard.SafeRoundTripper
		transport http.RoundTripper
	)
	if cfg.testTransport != nil {
		transport = cfg.testTransport
	} else {
		// Always enforce PolicyStrict + RequireHTTPS + empty private allowlist so GitHub sync
		// cannot pivot to loopback, RFC1918, ULA, CGNAT, or Layer 1 cloud IMDS endpoints,
		// while still honoring HTTPS_PROXY / NO_PROXY via netguard.ProxyFromEnvironment.
		safeRT, err = netguard.NewSafeRoundTripper(netguard.ClientOptions{
			Policy:                netguard.PolicyStrict,
			ProviderType:          store.ProviderTypeClaude,
			RequireHTTPS:          true,
			ResponseHeaderTimeout: 30 * time.Second,
			ProxyFunc:             cfg.ProxyFunc,
			Resolver:              cfg.Resolver,
		})
		if err != nil {
			return nil, fmt.Errorf("init github release sync netguard transport: %w", err)
		}
		transport = safeRT
	}

	httpClient := &http.Client{
		Transport:     transport,
		CheckRedirect: netguard.DisableRedirects,
	}

	return &GitHubSyncer{
		enabled:         cfg.Enabled,
		catalog:         cfg.Catalog,
		targetDir:       targetDir,
		githubRepo:      repo,
		githubToken:     strings.TrimSpace(cfg.GitHubToken),
		pubKey:          pubKey,
		pubKeyErr:       pubErr,
		metadataTimeout: metadataTimeout,
		smallTimeout:    smallTimeout,
		binaryTimeout:   binaryTimeout,
		overallTimeout:  overallTimeout,
		nowFn:           nowFn,
		serverVersionFn: serverVersionFn,
		safeRT:          safeRT,
		httpClient:      httpClient,
	}, nil
}

// Enabled reports whether manual online release sync is enabled.
func (s *GitHubSyncer) Enabled() bool {
	return s != nil && s.enabled
}

// GitHubRepo returns the validated owner/repo string (never contains any credentials).
func (s *GitHubSyncer) GitHubRepo() string {
	if s == nil {
		return DefaultGitHubRepo
	}
	return s.githubRepo
}

// Close releases idle HTTP connections held by the underlying netguard transport.
func (s *GitHubSyncer) Close() {
	if s != nil && s.safeRT != nil {
		s.safeRT.CloseIdleConnections()
	}
}

type githubReleaseDTO struct {
	TagName    string                  `json:"tag_name"`
	Draft      bool                    `json:"draft"`
	Prerelease bool                    `json:"prerelease"`
	Assets     []githubReleaseAssetDTO `json:"assets"`
}

type githubReleaseAssetDTO struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	URL                string `json:"url"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// Sync manually fetches a signed Agent release bundle from GitHub Releases, verifies
// SHA256SUMS.sig with the trusted Ed25519 public key, verifies agent-manifest.json and
// both Linux architectures against SHA256SUMS, atomically commits them into TargetDir,
// and rescans Catalog. Existing assets in TargetDir remain untouched on any error.
func (s *GitHubSyncer) Sync(ctx context.Context, requestedTag string) (*SyncResult, error) {
	if s == nil || !s.enabled {
		return nil, &SyncError{
			HTTPStatus: http.StatusForbidden,
			Code:       "online_release_sync_disabled",
			Message:    "已通过环境变量 APIS_DISABLE_ONLINE_RELEASE_SYNC 关闭在线同步",
		}
	}

	if requestedTag != "" {
		if err := ValidateReleaseTag(requestedTag); err != nil {
			return nil, err
		}
	}

	if !s.mu.TryLock() {
		return nil, &SyncError{
			HTTPStatus: http.StatusConflict,
			Code:       "release_sync_in_progress",
			Message:    "已有同步任务正在执行，请等待当前同步完成后重试",
		}
	}
	defer s.mu.Unlock()

	if s.pubKeyErr != nil || len(s.pubKey) != ed25519.PublicKeySize {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "invalid_release_pubkey",
			Message:    "内置或配置的离线 Ed25519 发布公钥无效，已拒绝在线同步",
			Err:        s.pubKeyErr,
		}
	}
	if s.targetDir == "" {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    "未配置有效的 APIS_DOWNLOADS_DIR 下载目录",
		}
	}

	syncCtx, cancel := context.WithTimeout(ctx, s.overallTimeout)
	defer cancel()

	// Ensure target downloads directory exists and create an isolated hidden temp workspace inside it.
	if err := os.MkdirAll(s.targetDir, 0o755); err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("无法创建下载目录 %s: %v", s.targetDir, s.sanitizeErr(err)),
			Err:        err,
		}
	}
	tmpDir, err := os.MkdirTemp(s.targetDir, ".sync-tmp-*")
	if err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("下载目录 %s 不可写，无法创建临时同步目录: %v", s.targetDir, s.sanitizeErr(err)),
			Err:        err,
		}
	}
	defer os.RemoveAll(tmpDir)

	// 1. Resolve target GitHub Release metadata.
	metaURL, expectedTag := s.resolveReleaseMetadataURL(requestedTag)
	rel, err := s.fetchReleaseMetadata(syncCtx, metaURL)
	if err != nil {
		return nil, err
	}

	resolvedTag := strings.TrimSpace(rel.TagName)
	if err := ValidateReleaseTag(resolvedTag); err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "invalid_release_tag",
			Message:    "上游 GitHub Release 返回了非法的 tag_name",
			Err:        err,
		}
	}
	if expectedTag != "" && resolvedTag != expectedTag {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_tag_mismatch",
			Message:    fmt.Sprintf("GitHub Release 返回的标签 %q 与请求版本 %q 不一致", resolvedTag, expectedTag),
		}
	}

	assetsByName := make(map[string]githubReleaseAssetDTO, len(rel.Assets))
	for _, a := range rel.Assets {
		name := strings.TrimSpace(a.Name)
		if name != "" {
			assetsByName[name] = a
		}
	}

	// Ensure all mandatory signed-release assets exist in the release before downloading.
	requiredAssets := []string{
		SumsFilename,
		SumsSigFilename,
		ManifestFilename,
		"apis-agent-linux-amd64",
		"apis-agent-linux-arm64",
	}
	for _, reqName := range requiredAssets {
		if _, ok := assetsByName[reqName]; !ok {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_asset_missing",
				Message:    fmt.Sprintf("GitHub Release %s 缺少必需发布资产 %s（在线同步要求完整官方签名发布包）", resolvedTag, reqName),
			}
		}
	}

	// 2. Download SHA256SUMS & SHA256SUMS.sig first and verify Ed25519 signature BEFORE fetching binaries.
	sumsPath := filepath.Join(tmpDir, SumsFilename)
	sumsRaw, err := s.downloadSmallAsset(syncCtx, assetsByName[SumsFilename], sumsPath, MaxSumsBytes)
	if err != nil {
		return nil, err
	}
	sigPath := filepath.Join(tmpDir, SumsSigFilename)
	sigRaw, err := s.downloadSmallAsset(syncCtx, assetsByName[SumsSigFilename], sigPath, MaxSigBytes)
	if err != nil {
		return nil, err
	}

	if verr := buildinfo.VerifyReleaseSignature(s.pubKey, sumsRaw, string(sigRaw)); verr != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_signature_invalid",
			Message:    "SHA256SUMS.sig 离线 Ed25519 验签失败，已中止同步且未修改本地现有资产",
			Err:        verr,
		}
	}

	sumsMap, err := parseSHA256SUMS(sumsRaw)
	if err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "invalid_sha256sums",
			Message:    fmt.Sprintf("解析 SHA256SUMS 失败: %v", err),
			Err:        err,
		}
	}

	expectedManifestHash, ok := sumsMap[ManifestFilename]
	if !ok {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "manifest_not_in_sha256sums",
			Message:    "SHA256SUMS 中缺少 agent-manifest.json 哈希条目，已拒绝同步",
		}
	}
	for _, target := range supportedTargets {
		if _, exists := sumsMap[target.Filename]; !exists {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "checksum_missing",
				Message:    fmt.Sprintf("SHA256SUMS 中缺少 %s 的哈希条目，已拒绝同步", target.Filename),
			}
		}
	}

	// 3. Download and verify agent-manifest.json against SHA256SUMS, schema, and target release version.
	manifestPath := filepath.Join(tmpDir, ManifestFilename)
	manifestRaw, err := s.downloadSmallAsset(syncCtx, assetsByName[ManifestFilename], manifestPath, MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(manifestRaw, 0) >= 0 || !utf8.Valid(manifestRaw) {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "invalid_agent_manifest",
			Message:    "agent-manifest.json 包含非法字符或非 UTF-8 字节",
		}
	}
	manifestSum := sha256.Sum256(manifestRaw)
	manifestHex := hex.EncodeToString(manifestSum[:])
	if subtle.ConstantTimeCompare([]byte(manifestHex), []byte(expectedManifestHash)) != 1 {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_checksum_mismatch",
			Message:    "agent-manifest.json SHA-256 与已签名的 SHA256SUMS 不一致，已中止同步",
		}
	}

	manifest, err := parseAgentManifest(manifestRaw)
	if err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "invalid_agent_manifest",
			Message:    fmt.Sprintf("agent-manifest.json 校验失败: %v", err),
			Err:        err,
		}
	}

	expectedVersion := buildinfo.NormalizeVersion(resolvedTag)
	if manifest.Version != expectedVersion {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "manifest_version_mismatch",
			Message:    fmt.Sprintf("agent-manifest.json 版本号 %q 与目标 Release %q 不匹配，已中止同步", manifest.Version, resolvedTag),
		}
	}

	manifestByKey := make(map[string]ManifestAsset, len(manifest.Assets))
	for _, ma := range manifest.Assets {
		manifestByKey[ma.OS+"/"+ma.Arch] = ma
	}
	for _, target := range supportedTargets {
		archKey := target.OS + "/" + target.Arch
		ma, ok := manifestByKey[archKey]
		if !ok || ma.Filename != target.Filename {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "invalid_agent_manifest",
				Message:    fmt.Sprintf("agent-manifest.json 缺少合法的 %s 资产声明", archKey),
			}
		}
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(ma.SHA256)), []byte(sumsMap[target.Filename])) != 1 {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_checksum_mismatch",
				Message:    fmt.Sprintf("agent-manifest.json 中 %s 的 SHA-256 与 SHA256SUMS 不一致", target.Filename),
			}
		}
	}

	// 4. Download both Linux architecture binaries and verify exact byte size + SHA-256.
	filesToCommit := make([]commitEntry, 0, 6)
	for _, target := range supportedTargets {
		archKey := target.OS + "/" + target.Arch
		ma := manifestByKey[archKey]
		dstTmp := filepath.Join(tmpDir, target.Filename)
		actualHash, actualSize, derr := s.downloadAssetToFile(syncCtx, assetsByName[target.Filename], dstTmp, MaxBinaryBytes, s.binaryTimeout, 0o755)
		if derr != nil {
			return nil, derr
		}
		if actualSize != ma.SizeBytes {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_checksum_mismatch",
				Message:    fmt.Sprintf("%s 下载体积 (%d B) 与 manifest 声明 (%d B) 不一致", target.Filename, actualSize, ma.SizeBytes),
			}
		}
		if subtle.ConstantTimeCompare([]byte(actualHash), []byte(sumsMap[target.Filename])) != 1 {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_checksum_mismatch",
				Message:    fmt.Sprintf("%s SHA-256 与 SHA256SUMS 不一致，已中止同步", target.Filename),
			}
		}
		filesToCommit = append(filesToCommit, commitEntry{name: target.Filename, perm: 0o755})
	}

	// 5. Optionally sync install-agent.sh ONLY when present in the Release AND covered by signed SHA256SUMS.
	if scriptAsset, hasAsset := assetsByName[InstallScriptFilename]; hasAsset {
		if expectedScriptHash, inSums := sumsMap[InstallScriptFilename]; inSums {
			dstTmp := filepath.Join(tmpDir, InstallScriptFilename)
			actualHash, _, derr := s.downloadAssetToFile(syncCtx, scriptAsset, dstTmp, MaxInstallScriptBytes, s.smallTimeout, 0o755)
			if derr != nil {
				return nil, derr
			}
			if subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedScriptHash)) != 1 {
				return nil, &SyncError{
					HTTPStatus: http.StatusBadGateway,
					Code:       "release_checksum_mismatch",
					Message:    "install-agent.sh SHA-256 与 SHA256SUMS 不一致，已中止同步",
				}
			}
			filesToCommit = append(filesToCommit, commitEntry{name: InstallScriptFilename, perm: 0o755})
		}
	}

	filesToCommit = append(filesToCommit,
		commitEntry{name: ManifestFilename, perm: 0o644},
		commitEntry{name: SumsFilename, perm: 0o644},
		commitEntry{name: SumsSigFilename, perm: 0o644},
	)

	// 6. Atomically swap verified files into TargetDir with rollback on any filesystem error.
	if err := commitStagedFilesAtomic(tmpDir, s.targetDir, filesToCommit); err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("原子写入下载目录失败（已保留原有资产）: %v", s.sanitizeErr(err)),
			Err:        err,
		}
	}

	// Remove temp directory proactively (defer also cleans on early returns).
	_ = os.RemoveAll(tmpDir)

	var snap Snapshot
	if s.catalog != nil {
		snap = s.catalog.Rescan()
	}
	if s.catalog != nil && (!snap.Ready || !snap.Signed) {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "release_rescan_failed",
			Message:    "同步文件落盘后目录自检未通过，请检查下载目录状态",
		}
	}

	return &SyncResult{
		AgentReleases: snap,
		SyncedTag:     resolvedTag,
		SyncedAt:      s.nowFn().UTC(),
		GitHubRepo:    s.githubRepo,
	}, nil
}

func (s *GitHubSyncer) resolveReleaseMetadataURL(requestedTag string) (string, string) {
	if requestedTag != "" {
		return fmt.Sprintf("%s/repos/%s/releases/tags/%s", defaultGitHubAPIBase, s.githubRepo, url.PathEscape(requestedTag)), requestedTag
	}
	serverVer := strings.TrimSpace(s.serverVersionFn())
	if !buildinfo.IsDevVersion(serverVer) {
		tag := "v" + buildinfo.NormalizeVersion(serverVer)
		return fmt.Sprintf("%s/repos/%s/releases/tags/%s", defaultGitHubAPIBase, s.githubRepo, url.PathEscape(tag)), tag
	}
	return fmt.Sprintf("%s/repos/%s/releases/latest", defaultGitHubAPIBase, s.githubRepo), ""
}

func (s *GitHubSyncer) fetchReleaseMetadata(ctx context.Context, metaURL string) (*githubReleaseDTO, error) {
	reqCtx, cancel := context.WithTimeout(ctx, s.metadataTimeout)
	defer cancel()

	resp, err := s.doSafeGET(reqCtx, metaURL, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, s.classifyUpstreamHTTPStatus(resp, "查询 GitHub Release 元数据")
	}

	raw, truncated, err := netguard.ReadLimitedBody(resp.Body, MaxReleaseMetaBytes)
	if err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_sync_network_error",
			Message:    fmt.Sprintf("读取 GitHub Release 元数据失败: %s", s.sanitizeErr(err)),
			Err:        err,
		}
	}
	if truncated {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_asset_too_large",
			Message:    "GitHub Release 元数据响应超过大小上限",
		}
	}

	var dto githubReleaseDTO
	if err := json.Unmarshal(raw, &dto); err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "invalid_github_response",
			Message:    "解析 GitHub Release 元数据 JSON 失败",
			Err:        err,
		}
	}
	return &dto, nil
}

func (s *GitHubSyncer) downloadSmallAsset(ctx context.Context, asset githubReleaseAssetDTO, dstPath string, maxBytes int64) ([]byte, error) {
	_, _, err := s.downloadAssetToFile(ctx, asset, dstPath, maxBytes, s.smallTimeout, 0o644)
	if err != nil {
		return nil, err
	}
	raw, rerr := readRegularFileBounded(dstPath, maxBytes)
	if rerr != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("读取临时文件 %s 失败: %s", asset.Name, s.sanitizeErr(rerr)),
			Err:        rerr,
		}
	}
	return raw, nil
}

func (s *GitHubSyncer) downloadAssetToFile(
	ctx context.Context,
	asset githubReleaseAssetDTO,
	dstPath string,
	maxBytes int64,
	timeout time.Duration,
	perm os.FileMode,
) (string, int64, error) {
	if asset.Size > maxBytes {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_asset_too_large",
			Message:    fmt.Sprintf("资产 %s 体积 (%d B) 超过安全上限 (%d B)", asset.Name, asset.Size, maxBytes),
		}
	}

	downloadURL := strings.TrimSpace(asset.URL)
	accept := "application/octet-stream"
	if downloadURL == "" {
		downloadURL = strings.TrimSpace(asset.BrowserDownloadURL)
	}
	if downloadURL == "" {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_asset_missing",
			Message:    fmt.Sprintf("资产 %s 缺少下载地址", asset.Name),
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := s.doSafeGET(reqCtx, downloadURL, accept)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", 0, s.classifyUpstreamHTTPStatus(resp, fmt.Sprintf("下载 %s", asset.Name))
	}
	if resp.ContentLength > maxBytes {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_asset_too_large",
			Message:    fmt.Sprintf("资产 %s Content-Length (%d B) 超过安全上限 (%d B)", asset.Name, resp.ContentLength, maxBytes),
		}
	}

	f, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("创建临时文件 %s 失败: %s", asset.Name, s.sanitizeErr(err)),
			Err:        err,
		}
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), io.LimitReader(resp.Body, maxBytes+1))
	if copyErr != nil {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_sync_network_error",
			Message:    fmt.Sprintf("下载资产 %s 中断: %s", asset.Name, s.sanitizeErr(copyErr)),
			Err:        copyErr,
		}
	}
	if written == 0 {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_asset_empty",
			Message:    fmt.Sprintf("下载资产 %s 为空文件", asset.Name),
		}
	}
	if written > maxBytes {
		return "", written, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_asset_too_large",
			Message:    fmt.Sprintf("资产 %s 实际体积超过安全上限 (%d B)", asset.Name, maxBytes),
		}
	}

	if err := f.Sync(); err != nil {
		return "", 0, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("刷新临时文件 %s 失败: %s", asset.Name, s.sanitizeErr(err)),
			Err:        err,
		}
	}
	if err := f.Close(); err != nil {
		closed = true
		return "", 0, &SyncError{
			HTTPStatus: http.StatusInternalServerError,
			Code:       "downloads_dir_unwritable",
			Message:    fmt.Sprintf("关闭临时文件 %s 失败: %s", asset.Name, s.sanitizeErr(err)),
			Err:        err,
		}
	}
	closed = true
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dstPath, perm)
	}
	return hex.EncodeToString(hasher.Sum(nil)), written, nil
}

// doSafeGET executes an HTTPS GET request enforcing the strict GitHub domain allowlist
// and netguard SSRF protections on the initial request and every 3xx redirect (up to 5 hops).
// The Authorization header is ONLY attached for api.github.com and is permanently stripped
// on any cross-host redirect.
func (s *GitHubSyncer) doSafeGET(ctx context.Context, rawURL, accept string) (*http.Response, error) {
	currentURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    "GitHub 发布下载地址格式无效",
			Err:        err,
		}
	}
	if err := validateGitHubURL(currentURL); err != nil {
		return nil, err
	}

	// Only attach APIS_GITHUB_TOKEN to api.github.com; strip permanently upon any cross-host redirect.
	sendAuth := s.githubToken != "" && strings.EqualFold(currentURL.Hostname(), "api.github.com")

	for hop := 0; hop <= maxSyncRedirects; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_sync_network_error",
				Message:    fmt.Sprintf("构造出站请求失败: %s", s.sanitizeErr(err)),
				Err:        err,
			}
		}
		req.Header.Set("User-Agent", "APIS-Server/"+buildinfo.Current().Version)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if strings.EqualFold(currentURL.Hostname(), "api.github.com") {
			req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		}
		if sendAuth {
			req.Header.Set("Authorization", "Bearer "+s.githubToken)
		}

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return nil, s.classifyTransportError(err)
		}

		if !isRedirectStatus(resp.StatusCode) {
			return resp, nil
		}

		location := strings.TrimSpace(resp.Header.Get("Location"))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if hop >= maxSyncRedirects {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_too_many_redirects",
				Message:    fmt.Sprintf("GitHub 下载重定向次数超过上限（最多 %d 跳）", maxSyncRedirects),
			}
		}
		if location == "" {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_invalid_redirect",
				Message:    "GitHub 返回了缺少 Location 头的重定向响应",
			}
		}

		nextURL, perr := currentURL.Parse(location)
		if perr != nil {
			return nil, &SyncError{
				HTTPStatus: http.StatusBadGateway,
				Code:       "release_host_not_allowed",
				Message:    "GitHub 重定向目标 URL 格式非法",
				Err:        perr,
			}
		}
		if verr := validateGitHubURL(nextURL); verr != nil {
			return nil, verr
		}

		// Strip Authorization permanently whenever host or port changes across redirects.
		if !sameHostAndPort(currentURL, nextURL) {
			sendAuth = false
		}
		currentURL = nextURL
	}

	return nil, &SyncError{
		HTTPStatus: http.StatusBadGateway,
		Code:       "release_too_many_redirects",
		Message:    fmt.Sprintf("GitHub 下载重定向次数超过上限（最多 %d 跳）", maxSyncRedirects),
	}
}

func validateGitHubURL(u *url.URL) error {
	if u == nil {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    "出站目标 URL 为空",
		}
	}
	if !strings.EqualFold(strings.TrimSpace(u.Scheme), "https") {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_https_required",
			Message:    fmt.Sprintf("拒绝非 HTTPS 出站协议 %q（仅允许 HTTPS）", u.Scheme),
		}
	}
	if u.User != nil {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    "出站 URL 不允许包含 userinfo",
		}
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    "出站 URL 缺少主机名",
		}
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    fmt.Sprintf("拒绝直接访问 IP 地址 %q（仅允许 GitHub 官方域名白名单）", host),
		}
	}
	lowerHost := strings.ToLower(host)
	if _, ok := allowedGHHost[lowerHost]; !ok {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    fmt.Sprintf("拒绝访问非白名单域名 %q（仅放行 GitHub Releases 官方域名）", lowerHost),
		}
	}
	if port := strings.TrimSpace(u.Port()); port != "" && port != "443" {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_host_not_allowed",
			Message:    fmt.Sprintf("拒绝访问非标准 HTTPS 端口 %q", port),
		}
	}
	return nil
}

func sameHostAndPort(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	pa := strings.TrimSpace(a.Port())
	if pa == "" {
		pa = "443"
	}
	pb := strings.TrimSpace(b.Port())
	if pb == "" {
		pb = "443"
	}
	return strings.EqualFold(a.Hostname(), b.Hostname()) && pa == pb
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func (s *GitHubSyncer) classifyTransportError(err error) error {
	if errors.Is(err, netguard.ErrBlockedIP) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrPrivateNetworkNotAllowed) ||
		errors.Is(err, netguard.ErrBlockedProxy) {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_ssrf_blocked",
			Message:    "出站连接被 SSRF 防护拦截（禁止访问私网、回环或云元数据地址）",
			Err:        err,
		}
	}
	if errors.Is(err, netguard.ErrHTTPSRequired) || errors.Is(err, netguard.ErrBlockedScheme) {
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "release_https_required",
			Message:    "仅允许通过 HTTPS 访问 GitHub Releases",
			Err:        err,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &SyncError{
			HTTPStatus: http.StatusGatewayTimeout,
			Code:       "release_sync_timeout",
			Message:    "连接 GitHub Releases 超时，请检查网络或配置 HTTPS_PROXY 后重试",
			Err:        err,
		}
	}
	return &SyncError{
		HTTPStatus: http.StatusBadGateway,
		Code:       "release_sync_network_error",
		Message:    fmt.Sprintf("连接 GitHub Releases 失败: %s", s.sanitizeErr(err)),
		Err:        err,
	}
}

func (s *GitHubSyncer) classifyUpstreamHTTPStatus(resp *http.Response, action string) error {
	bodyBytes, _, _ := netguard.ReadLimitedBody(resp.Body, 4096)
	bodySnippet := s.sanitizeText(strings.TrimSpace(string(bodyBytes)))

	switch resp.StatusCode {
	case http.StatusNotFound:
		return &SyncError{
			HTTPStatus: http.StatusNotFound,
			Code:       "release_not_found",
			Message:    fmt.Sprintf("在仓库 %s 中未找到目标 GitHub Release（HTTP 404）", s.githubRepo),
		}
	case http.StatusTooManyRequests:
		return &SyncError{
			HTTPStatus: http.StatusTooManyRequests,
			Code:       "github_rate_limited",
			Message:    "GitHub API 触发访问限流（HTTP 429），建议稍后重试或配置 APIS_GITHUB_TOKEN 提升限额",
		}
	case http.StatusForbidden:
		if strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
			strings.Contains(strings.ToLower(bodySnippet), "rate limit") {
			return &SyncError{
				HTTPStatus: http.StatusTooManyRequests,
				Code:       "github_rate_limited",
				Message:    "GitHub API 触发访问限流（HTTP 403），建议稍后重试或配置 APIS_GITHUB_TOKEN 提升限额",
			}
		}
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "github_upstream_error",
			Message:    fmt.Sprintf("%s 被 GitHub 拒绝（HTTP 403）", action),
		}
	case http.StatusUnauthorized:
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "github_auth_failed",
			Message:    "GitHub 鉴权失败（HTTP 401），请检查 APIS_GITHUB_TOKEN 是否有效",
		}
	default:
		return &SyncError{
			HTTPStatus: http.StatusBadGateway,
			Code:       "github_upstream_error",
			Message:    fmt.Sprintf("%s 失败（GitHub 返回 HTTP %d）", action, resp.StatusCode),
		}
	}
}

func (s *GitHubSyncer) sanitizeErr(err error) string {
	if err == nil {
		return ""
	}
	return s.sanitizeText(err.Error())
}

func (s *GitHubSyncer) sanitizeText(raw string) string {
	out := raw
	if s != nil && s.githubToken != "" {
		out = strings.ReplaceAll(out, s.githubToken, "[REDACTED]")
	}
	return netguard.RedactAndTruncate(out, netguard.DefaultMaxErrorMessageBytes)
}

type commitEntry struct {
	name string
	perm os.FileMode
}

// commitStagedFilesAtomic replaces verified files from tmpDir into targetDir.
// Existing target files are moved to a backup directory inside tmpDir first so that
// any mid-commit rename error cleanly rolls back and leaves prior assets intact.
func commitStagedFilesAtomic(tmpDir, targetDir string, entries []commitEntry) error {
	backupDir := filepath.Join(tmpDir, ".backup")
	if err := os.Mkdir(backupDir, 0o700); err != nil {
		return fmt.Errorf("create backup staging dir: %w", err)
	}

	backedUp := make([]string, 0, len(entries))
	installed := make([]string, 0, len(entries))

	rollback := func() {
		for _, name := range installed {
			_ = os.Remove(filepath.Join(targetDir, name))
		}
		for _, name := range backedUp {
			_ = os.Rename(filepath.Join(backupDir, name), filepath.Join(targetDir, name))
		}
	}

	for _, entry := range entries {
		src := filepath.Join(tmpDir, entry.name)
		dst := filepath.Join(targetDir, entry.name)
		bak := filepath.Join(backupDir, entry.name)

		if _, err := os.Lstat(dst); err == nil {
			if err := os.Rename(dst, bak); err != nil {
				rollback()
				return fmt.Errorf("backup existing %s: %w", entry.name, err)
			}
			backedUp = append(backedUp, entry.name)
		} else if !errors.Is(err, os.ErrNotExist) {
			rollback()
			return fmt.Errorf("stat existing %s: %w", entry.name, err)
		}

		if err := os.Rename(src, dst); err != nil {
			rollback()
			return fmt.Errorf("install %s: %w", entry.name, err)
		}
		installed = append(installed, entry.name)
		if runtime.GOOS != "windows" {
			_ = os.Chmod(dst, entry.perm)
		}
	}

	_ = syncDirBestEffort(targetDir)
	return nil
}

func syncDirBestEffort(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
