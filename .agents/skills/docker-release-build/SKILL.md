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

### 纯内网 All-in-One 镜像（内嵌 `amd64` + `arm64` Agent 与 `SHA256SUMS`）

```bash
docker build \
  --build-arg VERSION=1.0.0 \
  --build-arg INCLUDE_AGENTS=true \
  -t apis-server:1.0.0-allinone \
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
