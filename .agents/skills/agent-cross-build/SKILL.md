---
name: agent-cross-build
description: Cross-compile static CGO_ENABLED=0 APIS Agent binaries for linux/amd64 and linux/arm64, generate SHA256SUMS, and verify checksums and static linking.
---

# APIS 双架构 Agent 静态交叉编译与校验

用于将 `cmd/agent` 严格按 `AGENTS.md` 硬约束（`CGO_ENABLED=0`，零外部依赖）交叉编译为 `linux/amd64` 与 `linux/arm64` 静态二进制，并生成 `SHA256SUMS` 供 `apis-server`（`APIS_DOWNLOADS_DIR`）或 GitHub Releases 托管。

## 1. 静态交叉编译命令

### Linux / macOS / WSL (Bash)

```bash
VERSION="${VERSION:-1.0.0}"
OUT_DIR="${OUT_DIR:-./dist/downloads}"
mkdir -p "$OUT_DIR"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=${VERSION}" \
  -o "${OUT_DIR}/apis-agent-linux-amd64" ./cmd/agent

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=${VERSION}" \
  -o "${OUT_DIR}/apis-agent-linux-arm64" ./cmd/agent

(cd "$OUT_DIR" && sha256sum apis-agent-linux-amd64 apis-agent-linux-arm64 > SHA256SUMS)
```

### Windows (PowerShell)

```powershell
$Version = "1.0.0"
$OutDir = ".\dist\downloads"
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$env:CGO_ENABLED = "0"; $env:GOOS = "linux"; $env:GOARCH = "amd64"
go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=$Version" -o "$OutDir\apis-agent-linux-amd64" ./cmd/agent

$env:CGO_ENABLED = "0"; $env:GOOS = "linux"; $env:GOARCH = "arm64"
go build -trimpath -ldflags="-s -w -X main.defaultAgentVersion=$Version" -o "$OutDir\apis-agent-linux-arm64" ./cmd/agent

Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue

$lines = @("apis-agent-linux-amd64", "apis-agent-linux-arm64") | ForEach-Object {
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
3. **部署到服务端托管目录**（如使用 Docker Compose 持久化目录 `./data/downloads`）：
   ```bash
   mkdir -p ./data/downloads
   cp "${OUT_DIR}/apis-agent-linux-amd64" "${OUT_DIR}/apis-agent-linux-arm64" "${OUT_DIR}/SHA256SUMS" ./data/downloads/
   ```
