---
name: docker-release-build
description: Build, size-audit, and smoke-test the APIS single-container multi-stage Docker image (slim <30MB default and optional all-in-one INCLUDE_AGENTS=true variant).
---

# APIS 单容器生产镜像构建与冒烟验证

用于构建 APIS 多阶段生产镜像（内嵌 `web/dist` 前端与 `install-agent.sh`），核验镜像体积、内置 `-healthcheck` 及 `/install.sh` + `/downloads/` 托管链路。

## 1. 构建镜像

### 默认 Slim 生产镜像（目标 `< 30 MB`）

```bash
docker build \
  --build-arg VERSION=1.0.0 \
  --build-arg INCLUDE_AGENTS=false \
  -t apis-server:1.0.0 \
  -t apis-server:latest \
  .
```

### 纯内网 All-in-One 镜像（两种构建模式）

#### 模式 A：预置 CI 已离线签名发布包（官方 `:vX.Y.Z-allinone` / `:latest-allinone`）

`dist/release/` 需包含 `apis-agent-linux-amd64`、`apis-agent-linux-arm64`、`agent-manifest.json`、`SHA256SUMS`、`SHA256SUMS.sig`（可选 `install-agent.sh`）：

```bash
docker build \
  --build-arg VERSION=1.4.0 \
  --build-arg GIT_COMMIT=$(git rev-parse --short HEAD) \
  --build-arg BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
  --build-arg INCLUDE_AGENTS=false \
  --build-arg PREBUILT_DOWNLOADS_DIR=dist/release \
  -t apis-server:1.4.0-allinone \
  .
```

校验 scratch 镜像内 `/app/downloads` 完整签名资产：

```bash
CID=$(docker create apis-server:1.4.0-allinone)
TMP_DIR=$(mktemp -d)
docker cp "${CID}:/app/downloads" "${TMP_DIR}/downloads"
docker rm -f "${CID}"
(cd "${TMP_DIR}/downloads" && ls -la && sha256sum -c SHA256SUMS)
rm -rf "${TMP_DIR}"
```

#### 模式 B：本地源码自编译 All-in-One（无离线 `.sig`，仅 `server_only` 节点可用）

```bash
docker build \
  --build-arg VERSION=1.4.0 \
  --build-arg INCLUDE_AGENTS=true \
  -t apis-server:1.4.0-local-allinone \
  .
```

## 2. 镜像体积与 Compose 校验

```bash
docker images --format "table {{.Repository}}:{{.Tag}}\t{{.Size}}" apis-server
docker compose config -q && echo "docker-compose.yml OK"
```

验收基线：
- `apis-server:1.0.0`（`INCLUDE_AGENTS=false`）镜像体积应 **`< 30 MB`**。

## 3. 容器启动与全链路冒烟检查

```bash
# 启动临时测试容器（不污染生产 ./data）
docker run -d --rm --name apis-smoke \
  -p 127.0.0.1:18081:8080 \
  -e APIS_COOKIE_SECURE=false \
  apis-server:latest

# 1) 验证内置 -healthcheck 二进制探针
docker exec apis-smoke /usr/local/bin/apis-server -healthcheck

# 2) 验证健康接口、SPA 首页与路由回退
curl -fsS http://127.0.0.1:18081/api/v1/health
curl -fsS http://127.0.0.1:18081/ | grep -qi "<!doctype html>"
curl -fsS http://127.0.0.1:18081/workbench | grep -qi "<!doctype html>"

# 3) 验证内嵌一键安装脚本（LF 换行）
curl -fsS http://127.0.0.1:18081/install.sh | head -n 5

# 4) 清理临时容器
docker stop apis-smoke
```
