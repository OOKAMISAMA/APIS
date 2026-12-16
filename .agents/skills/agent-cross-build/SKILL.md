---
name: agent-cross-build
description: Cross-compile static CGO_ENABLED=0 APIS Agent binaries for linux/amd64 and linux/arm64, generate SHA256SUMS, and verify checksums and static linking.
---

# APIS 双架构 Agent 静态交叉编译与校验

用于将 `cmd/agent` 严格按 `AGENTS.md` 硬约束（`CGO_ENABLED=0`，零外部依赖）交叉编译为 `linux/amd64` 与 `linux/arm64` 静态二进制，通过 `internal/buildinfo` 注入统一构建元信息，并生成 `agent-manifest.json` 与 `SHA256SUMS` 供 `apis-server`（`APIS_DOWNLOADS_DIR`）或 GitHub Releases 托管。

## 1. 静态交叉编译命令

### Linux / macOS / WSL (Bash)

```bash
VERSION="${VERSION:-dev}"
CLEAN_VERSION="${VERSION#v}"
GIT_COMMIT="${GIT_COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || echo unknown)}"
BUILD_TIME="${BUILD_TIME:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
OUT_DIR="${OUT_DIR:-./dist/downloads}"
BUILDINFO_PKG="github.com/OOKAMISAMA/APIS/internal/buildinfo"
BUILD_LDFLAGS="-s -w -X ${BUILDINFO_PKG}.Version=${CLEAN_VERSION} -X ${BUILDINFO_PKG}.GitCommit=${GIT_COMMIT} -X ${BUILDINFO_PKG}.BuildTime=${BUILD_TIME}"
mkdir -p "$OUT_DIR"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="${BUILD_LDFLAGS}" \
  -o "${OUT_DIR}/apis-agent-linux-amd64" ./cmd/agent

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="${BUILD_LDFLAGS}" \
  -o "${OUT_DIR}/apis-agent-linux-arm64" ./cmd/agent

(
  cd "$OUT_DIR"
  AMD64_SHA="$(sha256sum apis-agent-linux-amd64 | awk '{print $1}')"
  ARM64_SHA="$(sha256sum apis-agent-linux-arm64 | awk '{print $1}')"
  AMD64_SIZE="$(wc -c < apis-agent-linux-amd64 | tr -d '[:space:]')"
  ARM64_SIZE="$(wc -c < apis-agent-linux-arm64 | tr -d '[:space:]')"
  printf '{\n  "schema_version": 1,\n  "version": "%s",\n  "git_commit": "%s",\n  "build_time": "%s",\n  "assets": [\n    {\n      "os": "linux",\n      "arch": "amd64",\n      "filename": "apis-agent-linux-amd64",\n      "size_bytes": %s,\n      "sha256": "%s"\n    },\n    {\n      "os": "linux",\n      "arch": "arm64",\n      "filename": "apis-agent-linux-arm64",\n      "size_bytes": %s,\n      "sha256": "%s"\n    }\n  ]\n}\n' \
    "${CLEAN_VERSION}" "${GIT_COMMIT}" "${BUILD_TIME}" "${AMD64_SIZE}" "${AMD64_SHA}" "${ARM64_SIZE}" "${ARM64_SHA}" > agent-manifest.json
  sha256sum apis-agent-linux-amd64 apis-agent-linux-arm64 agent-manifest.json > SHA256SUMS
)
```

### Windows (PowerShell)

```powershell
$Version = "dev"
$CleanVersion = $Version -replace '^v(?=\d)', ''
$GitCommit = (git rev-parse --short HEAD 2>$null); if (-not $GitCommit) { $GitCommit = "unknown" }
$BuildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$OutDir = ".\dist\downloads"
$Pkg = "github.com/OOKAMISAMA/APIS/internal/buildinfo"
$Ldflags = "-s -w -X $Pkg.Version=$CleanVersion -X $Pkg.GitCommit=$GitCommit -X $Pkg.BuildTime=$BuildTime"
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$env:CGO_ENABLED = "0"; $env:GOOS = "linux"; $env:GOARCH = "amd64"
go build -trimpath -ldflags="$Ldflags" -o "$OutDir\apis-agent-linux-amd64" ./cmd/agent

$env:CGO_ENABLED = "0"; $env:GOOS = "linux"; $env:GOARCH = "arm64"
go build -trimpath -ldflags="$Ldflags" -o "$OutDir\apis-agent-linux-arm64" ./cmd/agent

Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue

$amd64Path = Join-Path $OutDir "apis-agent-linux-amd64"
$arm64Path = Join-Path $OutDir "apis-agent-linux-arm64"
$amd64Sha = (Get-FileHash -Algorithm SHA256 $amd64Path).Hash.ToLowerInvariant()
$arm64Sha = (Get-FileHash -Algorithm SHA256 $arm64Path).Hash.ToLowerInvariant()
$manifest = [ordered]@{
  schema_version = 1
  version        = $CleanVersion
  git_commit     = $GitCommit
  build_time     = $BuildTime
  assets         = @(
    [ordered]@{ os = "linux"; arch = "amd64"; filename = "apis-agent-linux-amd64"; size_bytes = (Get-Item $amd64Path).Length; sha256 = $amd64Sha },
    [ordered]@{ os = "linux"; arch = "arm64"; filename = "apis-agent-linux-arm64"; size_bytes = (Get-Item $arm64Path).Length; sha256 = $arm64Sha }
  )
} | ConvertTo-Json -Depth 4
[System.IO.File]::WriteAllText((Join-Path $OutDir "agent-manifest.json"), $manifest + "`n", (New-Object System.Text.UTF8Encoding($false)))

$lines = @("apis-agent-linux-amd64", "apis-agent-linux-arm64", "agent-manifest.json") | ForEach-Object {
  $h = (Get-FileHash -Algorithm SHA256 (Join-Path $OutDir $_)).Hash.ToLowerInvariant()
  "$h  $_"
}
[System.IO.File]::WriteAllText((Join-Path $OutDir "SHA256SUMS"), ($lines -join "`n") + "`n", (New-Object System.Text.UTF8Encoding($false)))
```

## 2. 强制验收校验

1. **校验 `SHA256SUMS` 完整性**（Linux/WSL）：
   ```bash
   (cd "$OUT_DIR" && sha256sum -c SHA256SUMS)
   ```
2. **确认 ELF 纯静态链接（无 glibc 动态依赖）**（Linux/WSL）：
   ```bash
   file "${OUT_DIR}/apis-agent-linux-amd64" "${OUT_DIR}/apis-agent-linux-arm64"
   # 预期包含: statically linked
   ```
3. **部署到服务端托管目录**（如使用 Docker Compose 持久化目录 `./data/downloads`；注意无 `SHA256SUMS.sig` 的本地自编译包仅 `verify_release_signature: server_only` 节点可用）：
   ```bash
   mkdir -p ./data/downloads
   cp "${OUT_DIR}/apis-agent-linux-amd64" "${OUT_DIR}/apis-agent-linux-arm64" "${OUT_DIR}/agent-manifest.json" "${OUT_DIR}/SHA256SUMS" ./data/downloads/
   ```
