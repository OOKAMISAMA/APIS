# APIS 个人生产部署指南（DEPLOY.md）

本文档面向个人开发者与小团队的自托管 Linux 生产环境，涵盖单容器中心端部署、Agent 发行包托管策略、**Caddy / Nginx 生产级反代配置（HTTPS + WSS + SSE 禁用缓冲）**、被管节点在线/离线/中继接入以及数据备份恢复。

---

## 1. 环境准备与主密钥生成

推荐配置：1 vCPU / 512 MB RAM 以上的 Linux 云服务器（`amd64` 或 `arm64`，已安装 Docker Engine 与 Docker Compose v2）及一个已解析的域名（如 `apis.yourdomain.com`）。

若直接拉取 GHCR 预构建多架构镜像（推荐），在 VPS 上**无需克隆完整源码仓库**，仅下载 `docker-compose.yml` 与 `.env.example` 即可：

```bash
mkdir -p apis && cd apis
curl -fsSLO https://raw.githubusercontent.com/OOKAMISAMA/APIS/main/docker-compose.yml
curl -fsSLO https://raw.githubusercontent.com/OOKAMISAMA/APIS/main/.env.example
cp .env.example .env
```

如需本地源码构建或定制 All-in-One 离线镜像，再克隆完整仓库：

```bash
git clone https://github.com/OOKAMISAMA/APIS.git
cd APIS
cp .env.example .env
```

生成 32 字节（64 位十六进制）AES-256-GCM 主密钥并填入 `.env` 的 `APIS_MASTER_KEY`：

```bash
openssl rand -hex 32
```

> [!IMPORTANT]
> `APIS_MASTER_KEY` 用于加密存储在 SQLite 中的所有 LLM API Key，且在未单独设置 `APIS_JWT_SECRET` 时派生管理员 JWT 签名密钥。请务必离线妥善备份 `.env` 或 `/data/.master.key`；一旦丢失主密钥，已加密的 LLM API Key 无法解密恢复。

---

## 2. Docker 镜像部署与启动

### 方式一：直接拉取 GHCR 预构建多架构镜像（推荐）

每次推送 `v*` 标签后，GitHub Actions 会自动向 GHCR 发布支持 `linux/amd64` 与 `linux/arm64` 的**两类官方多架构生产镜像**：

| 镜像变体 | GHCR 标签示例 | 特点与 Agent 资产托管方式 | 推荐场景 |
| :--- | :--- | :--- | :--- |
| **Slim 轻量版（默认，`< 30 MB`）** | `ghcr.io/ookamisama/apis:latest`<br/>`ghcr.io/ookamisama/apis:v1.5.0` | 镜像不含内置 Agent 二进制；可在 Web 端「系统设置 → 系统与版本」点击 **「从 GitHub 同步」** 一键拉取并验签缓存至 `./data/downloads`，或手动拷贝发布包 | 常规公网/可经代理访问 GitHub 的云服务器，镜像体积最小 |
| **All-in-One 官方签名离线版** | `ghcr.io/ookamisama/apis:latest-allinone`<br/>`ghcr.io/ookamisama/apis:v1.5.0-allinone` | 镜像内 `/app/downloads` 预置 CI 离线 Ed25519 签名的双架构静态 Agent + `agent-manifest.json` + `SHA256SUMS` + `SHA256SUMS.sig`，纯离线开箱支持 `strict` 节点远程升级 | 断外网 / 隔离内网 / 中继拓扑开箱即用 |

在 `.env` 中按需选择镜像变体及同步开关：

```dotenv
# 方案 A：Slim 轻量版 + Web 端手动同步 GitHub Releases（支持配置 HTTPS_PROXY）
APIS_IMAGE=ghcr.io/ookamisama/apis:latest
APIS_DISABLE_ONLINE_RELEASE_SYNC=false
# 可选：自定义仓库或配置 Token 提升 GitHub API 限额（仅用于 api.github.com，跨主机重定向自动剥离）
# APIS_GITHUB_REPO=OOKAMISAMA/APIS
# APIS_GITHUB_TOKEN=

# 方案 B：纯离线环境使用官方签名 All-in-One 镜像，并彻底关闭在线同步接口
# APIS_IMAGE=ghcr.io/ookamisama/apis:latest-allinone
# APIS_DISABLE_ONLINE_RELEASE_SYNC=true
```

直接拉取并启动：

```bash
docker compose pull
docker compose up -d
docker compose ps
```

### 方式二：本地源码构建（Slim / All-in-One 离线版）

APIS 通过多阶段 `Dockerfile`（`scratch` 运行基底 + `-trimpath -ldflags="-s -w"` + 内置 `-healthcheck`）提供两种本地构建档位，通过叠加 `docker-compose.build.yml` 启用源码构建：

| 构建档位 | `.env` 设置 | 实测镜像体积 | Agent 发行包托管方式 | 推荐场景 |
| :--- | :--- | :---: | :--- | :--- |
| **Slim 生产默认** | `INCLUDE_AGENTS=false` | **21.1 MB**（`< 30 MB`） | 挂载 `./data/downloads` 本地文件，或配置 `APIS_AGENT_RELEASE_BASE_URL` 自动 302 跳转 | 常规公网云服务器，升级 Agent 无需重建中心端镜像 |
| **All-in-One 离线版** | `INCLUDE_AGENTS=true` | **40.3 MB** | 镜像内 `/app/downloads` 预置 `amd64` + `arm64` 静态 Agent 与 `SHA256SUMS` | 断外网 / 纯内网单镜像开箱即用 |

```bash
docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
docker compose ps
```

### 启动后健康检查

确认健康检查状态变为 `healthy`：

```bash
curl -fsS http://127.0.0.1:8080/api/v1/health
# 预期输出: {"status":"ok"}
```

---

## 3. Agent 发行包托管与 GitHub Releases 手动同步策略

中心端自动暴露以下公开下载端点（严格文件名白名单，禁止路径穿越）：

- `GET /install.sh`（别名 `/install-agent.sh`、`/downloads/install-agent.sh`）：优先返回 `APIS_DOWNLOADS_DIR/install-agent.sh`，默认直接下发编译期内嵌脚本。
- `GET /downloads/{filename}`（允许 `apis-agent-linux-amd64`、`apis-agent-linux-arm64`、`agent-manifest.json`、`SHA256SUMS`、`SHA256SUMS.sig`、`install-agent.sh`）：
  1. **本地持久化目录（第一优先级）**：`APIS_DOWNLOADS_DIR`（宿主机 `./data/downloads`，容器内 `/data/downloads`）。仅当主目录无候选 Agent 二进制时，才整体回退到容器内置 `/app/downloads`（严格隔离，绝不跨目录混拼版本）。
  2. **上游 302 跳转（仅用于人工首次安装兜底）**：本地未命中时，若设置了 `APIS_AGENT_RELEASE_BASE_URL`，返回 `302 Found`。注意：**Agent 远程自更新绝不跟随 3xx 重定向**，始终经由中央端双向 HMAC 认证端点流式分发本地/内置目录中的已校验资产。

### 方式 A：Web 端手动一键同步 GitHub Releases（推荐 Slim 镜像用户）

1. 管理员登录 Web 工作台，进入 **系统设置 → 系统与版本**，在「托管 Agent 发布资产矩阵」卡片点击 **「从 GitHub 同步」**（默认拉取与当前中央端版本匹配的 `vX.Y.Z`，也可展开「指定 Tag」拉取指定版本）。
2. 安全保障：
   - **仅允许管理员手动触发**，严禁后台定时或启动静默自动外联；纯离线环境可通过 `APIS_DISABLE_ONLINE_RELEASE_SYNC=true` 彻底关闭该接口（接口返回 `403`，前端自动隐藏同步按钮）。
   - 全部出站请求复用 `netguard` 严格 SSRF 防护（强制 HTTPS、永久封禁云元数据 IMDS/私网/回环 IP、原生遵循 `HTTPS_PROXY`/`NO_PROXY`），并叠加严格 4 域名白名单（`api.github.com`、`github.com`、`objects.githubusercontent.com`、`release-assets.githubusercontent.com`）；跨主机重定向自动剥离 `Authorization` 请求头。
   - **Fail-Closed 离线验签**：文件先下载至隐藏临时目录 `.sync-tmp-*`，强制使用内置/配置的 Ed25519 公钥（`APIS_RELEASE_SIGNING_PUBLIC_KEY`）验证 `SHA256SUMS.sig` → 校 `agent-manifest.json` 版本与哈希 → 校双架构二进制精确字节数与 SHA-256；全部通过后才原子替换正式文件并热刷新目录索引，任一步骤失败自动清理临时目录且**绝不破坏原目录可用资产**。

### 方式 B：离线使用 `:vX.Y.Z-allinone` 镜像或手动放入本地托管包

- 纯内网用户可直接拉取 `ghcr.io/ookamisama/apis:vX.Y.Z-allinone`（或 `:latest-allinone`），镜像内 `/app/downloads` 已完整内置官方 Ed25519 签名的双架构资产，启动即就绪；
- 如需手动自编译（自编译包无官方 `SHA256SUMS.sig`，仅限本地配置 `verify_release_signature: server_only` 的节点）：

```bash
make build-agent VERSION=1.5.0 AGENT_OUT_DIR=./data/downloads
# 放入后可在 Web 端「系统设置 → 系统与版本」点击「重新扫描目录」热生效，无需重启容器
```

---

## 4. 反向代理配置模板（HTTPS + WSS + SSE 禁用缓冲）

> [!WARNING]
> APIS 的 Web 工作台依赖 **SSE（`GET /api/v1/events`）** 实时推送 AI 推理与终端流，被管端依赖 **WSS（`GET /api/v1/agent/ws`）** 保持长连接。反代必须显式**禁用响应缓冲**并放宽长连接读取超时，否则会出现终端输出卡顿或 Agent 频繁断连。

> [!IMPORTANT]
> **反代请求头可信边界（Fail-Closed）**：`APIS_TRUST_PROXY_HEADERS` 默认为 `false`，且当 `APIS_TRUSTED_PROXY_CIDRS` 为空时默认**不信任任何私有网段**（避免局域网客户端伪造 `X-Forwarded-For` 绕过登录限速）。部署在反代后时，请在 `.env` 中显式配置最小可信代理地址：
> - 宿主机同机 Caddy / Nginx（直连宿主机进程，转发至 `127.0.0.1:8080`）：
>   ```dotenv
>   APIS_COOKIE_SECURE=true
>   APIS_TRUST_PROXY_HEADERS=true
>   APIS_TRUSTED_PROXY_CIDRS=127.0.0.1/32,::1/128
>   ```
> - Docker 容器化部署（宿主机反代经端口映射进入容器，或同网络 Docker 反代容器如 `172.18.0.2`）：
>   **注意**：在 Docker 桥接网络场景下，APIS 容器内看到的实际 TCP peer IP 通常是 **Docker bridge 网关或反代容器所在网段**（如 `172.17.0.1/32`、`172.18.0.2/32` 或对应 Compose bridge CIDR），而非 `127.0.0.1`。请通过 `docker network inspect` 或服务端日志确认实际 peer IP 后填入最小精确 CIDR：
>   ```dotenv
>   APIS_COOKIE_SECURE=true
>   APIS_TRUST_PROXY_HEADERS=true
>   APIS_TRUSTED_PROXY_CIDRS=172.18.0.2/32
>   ```
> - Cloudflare Tunnel（`cloudflared` 运行于同机或专用容器）：同步设置 `APIS_CLIENT_IP_HEADER=CF-Connecting-IP`。

### 方案 A：Caddy（推荐，自动签发 Let's Encrypt 证书）

创建 `/etc/caddy/Caddyfile`：

```caddyfile
apis.yourdomain.com {
    encode zstd gzip

    # SSE 实时事件流：强制立即刷出（禁用缓冲）
    handle /api/v1/events* {
        reverse_proxy 127.0.0.1:8080 {
            flush_interval -1
            transport http {
                read_timeout 0
                write_timeout 0
            }
        }
    }

    # Agent WSS 与 HTTPS 长轮询通道：透传 Upgrade 并关闭读取超时
    handle /api/v1/agent/* {
        reverse_proxy 127.0.0.1:8080 {
            flush_interval -1
            transport http {
                read_timeout 0
                write_timeout 0
            }
        }
    }

    # Web SPA、REST API 与发行包下载
    handle {
        reverse_proxy 127.0.0.1:8080
    }
}
```

重载生效：`sudo systemctl reload caddy`。

### 方案 B：Nginx（TLS 1.2/1.3 + WSS Upgrade + SSE 禁用缓冲）

创建 `/etc/nginx/conf.d/apis.conf`：

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

upstream apis_backend {
    server 127.0.0.1:8080;
    keepalive 32;
}

server {
    listen 80;
    listen [::]:80;
    server_name apis.yourdomain.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl http2;
    listen [::]:443 ssl http2;
    server_name apis.yourdomain.com;

    ssl_certificate     /etc/letsencrypt/live/apis.yourdomain.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/apis.yourdomain.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;
    ssl_prefer_server_ciphers off;

    # 默认 8m 满足单图 5 MiB 上传上限（含 multipart 开销）；若调大 APIS_ATTACHMENT_MAX_BYTES，请同步调大此处（至少 单图上限 + 2m）
    client_max_body_size 8m;

    # 1. Agent WSS 长连接入口
    location = /api/v1/agent/ws {
        proxy_pass http://apis_backend;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Port $server_port;
        proxy_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }

    # 2. Web 统一 SSE 事件流（必须关闭缓冲与 gzip，确保逐 Token/逐行实时回显）
    location = /api/v1/events {
        proxy_pass http://apis_backend;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Port $server_port;
        proxy_buffering off;
        proxy_cache off;
        gzip off;
        chunked_transfer_encoding on;
        add_header X-Accel-Buffering no always;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }

    # 3. Agent HTTPS 长轮询兜底通道（支持 30s 挂起）
    location ^~ /api/v1/agent/ {
        proxy_pass http://apis_backend;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Port $server_port;
        proxy_buffering off;
        proxy_read_timeout 120s;
    }

    # 4. Web 前端静态资源、REST API 与 Agent 发行包下载
    location / {
        proxy_pass http://apis_backend;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Port $server_port;
    }
}
```

校验并重载：`sudo nginx -t && sudo systemctl reload nginx`。

---

## 5. 被管节点接入与运维管理

### 5.1 在线一键安装（推荐）

在 Web 端 `/nodes` → **添加节点** → **在线一键安装** 生成 15 分钟一次性命令并执行：

```bash
curl -fsSL "https://apis.yourdomain.com/install.sh" | sudo sh -s -- \
  --server "https://apis.yourdomain.com" \
  --token "<REGISTER_TOKEN>" \
  --tags "prod,web"
```

安装脚本常用可选参数：
- `--arch amd64|arm64`：显式指定架构（默认根据 `uname -m` 自动识别）
- `--name <node_name>`：自定义节点名称（默认取主机 `hostname`）
- `--download-base <url>`：覆盖二进制与 `SHA256SUMS` 下载基址
- `--ca-file /path/to/ca.pem`：自签名 CA 环境下指定信任证书（同步写入 `config.yaml`）
- `--enable-relay --relay-listen <IP:PORT> [--relay-max-connections <1-1024>]`：在联网节点上开启定向 L4 TCP/TLS 盲转发中继模式（`--relay-listen` 必须绑定具体内网网卡 IP 与 `1-65535` 端口，严禁 `0.0.0.0`、`::` 或公网 IP；最大连接数默认 `32`；与 `--upgrade-only` / `--uninstall` 互斥；L4 中继不含源 IP 鉴权，建议在宿主机防火墙/安全组仅放行下游内网 IP）
- `--uninstall`：停止并移除 `apis-agent.service`、`/usr/local/bin/apis-agent` 与 `/etc/apis-agent`

### 5.2 离线 / 中继 / 代理节点部署

1. 在 Web 端 `/nodes` → **添加节点** → **离线 / 手动配置** 中填写节点名称、接入方式（直连 / HTTP·SOCKS5 代理 / 经由中继）及可选 Relay 监听地址（须绑定具体内网网卡 IP，如 `10.0.1.10:9443`，严禁 `0.0.0.0`）。
2. 按弹窗 3 步引导下载 `apis-agent-linux-<arch>` 与 `SHA256SUMS` 校验安装，落盘 `/etc/apis-agent/config.yaml` 并强制 `sudo chmod 600 /etc/apis-agent/config.yaml`，随后注册并启动 `apis-agent.service`。

### 5.3 远程升级前置条件、手动原地升级与 `.bak` 应急恢复

1. **远程自更新前置条件与签名版本过渡策略**：
   - 被管端需由 **systemd 托管且配置 `Restart=always`**（标准 `install-agent.sh` 默认已配置 `Restart=always` + `RestartSec=5`），并且运行用户对二进制所在目录（`/usr/local/bin`）与状态目录（默认 `/etc/apis-agent/`）具备写权限。
   - **升级指令签名 v2 严格模式（`APIS_ALLOW_LEGACY_UPGRADE_SIG_V1`）**：新版本 Agent 默认协商 `apis-upgrade-v2` 签名（覆盖 `busy_policy` 与 `drain_timeout_sec`）。为支持旧版 Agent 平滑滚动升级，服务端默认 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1=true` 并在触发 v1 回退时记录 `upgrade_req_legacy_v1_sig_fallback` 告警日志；当全部节点升级完毕后，请在 `.env` 中设置 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1=false` 彻底关闭 v1 兼容回退（仅允许 v2 签名，旧节点需改用 `--upgrade-only` 手动原地升级）。
   - **非 root `--user` 加固节点**：`install-agent.sh --user` 启用了 `NoNewPrivileges=true` 与 `ProtectSystem=full`（`/usr` 只读），Agent 会自动探测并上报 `binary_dir_not_writable` 禁用远程自更新；请保持该沙箱不放宽，使用 `--upgrade-only` 原地升级（保留既有 `config.yaml`、非 root 属主与 systemd unit）：
     ```bash
     curl -fsSL "https://apis.yourdomain.com/install.sh" | sudo sh -s -- \
       --upgrade-only \
       --server "https://apis.yourdomain.com"
     ```
2. **防变砖看门狗与 `.bak` 应急手动恢复**：
   - 原子替换新二进制前，Agent 会在同目录保留上一版本为 `/usr/local/bin/apis-agent.bak`，并在重启后启动 80 秒健康确认看门狗；若新版本无法完成中央端双向认证，看门狗会自动还原 `.bak` 并回滚。
   - 极端场景下（例如节点升级后超过 210 秒仍未恢复在线），可 SSH 登录目标主机执行以下命令手动回滚：
     ```bash
     sudo systemctl stop apis-agent
     sudo mv -f /usr/local/bin/apis-agent.bak /usr/local/bin/apis-agent
     sudo chmod 0755 /usr/local/bin/apis-agent
     sudo systemctl start apis-agent
     sudo systemctl status apis-agent --no-pager
     ```

### 5.4 查看日志与卸载

```bash
# 查看 Agent 实时日志
sudo journalctl -u apis-agent -f

# 彻底卸载 Agent
curl -fsSL "https://apis.yourdomain.com/install.sh" | sudo sh -s -- --uninstall
```

---

## 6. 多协议 LLM 供应商配置、Codex OAuth 与 SSRF 策略

APIS 服务端采用纯 Go 实现（零 CGO、零 Node/TS 运行时），在 **系统设置 → LLM 模型配置** 中原生支持 **7 种 LLM 供应商模式**：

| 供应商模式 | 默认协议 (`wire_api`) | 认证方式 | 适用场景 |
| :--- | :--- | :--- | :--- |
| **OpenAI** | `openai_chat`（可选 `openai_responses`） | API Key / 无密钥（本地兼容网关） | 官方 OpenAI、OneAPI、LiteLLM、vLLM 等兼容接口 |
| **Claude** | `anthropic_messages` | API Key（`x-api-key`） | Anthropic 官方 Claude 系列（内置 Prompt Caching 与思考块重放） |
| **Gemini** | `gemini_generate` | API Key（`x-goog-api-key` Header） | Google Gemini 2.5 / 3+ 系列（保留 `thoughtSignature`） |
| **DeepSeek** | `openai_chat` | API Key（Bearer） | DeepSeek Chat / Reasoner（自动处理多轮 `reasoning_content` 边界） |
| **OpenCode Go** | 按模型前缀自动联动（可手动覆盖） | API Key | 统一接入 OpenCode Go 旗下 Claude / GPT / Gemini / DeepSeek / Qwen |
| **Ollama Pro / 自托管 Ollama** | `ollama_chat`（可选 `openai_chat`） | API Key（云端）/ 无密钥（自托管） | Ollama Cloud（`https://ollama.com`）与本机/局域网自托管 Ollama |
| **OpenAI Codex** | `openai_responses`（固定） | ChatGPT OAuth 2.0 PKCE | ChatGPT Plus/Pro 订阅账号接入 Codex Responses API |

### 6.1 远程 Docker / 反向代理部署下的 Codex OAuth 两步粘贴操作指引

OpenAI Codex 公共 OAuth 客户端仅允许回调至 `http://localhost:1455/auth/callback`，因此在远程云主机、Docker 容器或 Caddy/Nginx 反向代理部署下，浏览器无法直接回调远程服务端。请按以下两步完成授权（`code_verifier` 与 Token 全程仅驻留服务端内存与 `AES-256-GCM` 加密 SQLite，绝不下发前端）：

1. **第一步（发起授权）**：在 Web 设置页新建或编辑 LLM Provider，选择 **OpenAI Codex**，点击 **「发起 ChatGPT OAuth 登录」**，在新标签页打开生成的 OpenAI 授权链接并登录确认。
2. **第二步（复制并粘贴完整回调 URL）**：授权完成后浏览器会重定向至 `http://localhost:1455/auth/callback?code=...&state=...` 并显示“无法访问此网站 / 连接被拒绝”——**这是正常现象**。直接复制浏览器地址栏中的**完整回调 URL**（必须同时包含 `code` 与 `state`，不支持仅粘贴裸 `code`），粘贴到 APIS 弹窗的回调输入框并提交，即可完成校验、加密落盘与后续自动 Refresh。

> 若服务端宿主机需通过代理访问 `auth.openai.com` 或海外云端 API，在 `.env` / 容器环境中配置标准 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` 即可开箱生效。

### 6.2 Ollama Pro 云端与本机/局域网自托管切换及 `APIS_LLM_SSRF_POLICY` 配置

- **Ollama Pro（云端）**：选择 `Ollama Pro / 自托管 Ollama` 模式，保持默认 Base URL `https://ollama.com`，认证方式选 **API Key** 并填入密钥，点击「拉取模型」或输入目标 Model ID（推荐 `num_ctx=32768`）。
- **本机 / 局域网自托管 Ollama**：将 Base URL 改为 `http://127.0.0.1:11434`（宿主机直连）、`http://host.docker.internal:11434`（容器访问宿主机，Linux Docker 需配合 `extra_hosts: ["host.docker.internal:host-gateway"]`）或局域网地址如 `http://192.168.1.50:11434`，认证方式切为 **无密钥（None）**；点击「拉取模型」可直接读取 `/api/tags` 已拉取模型列表。
- **出站 SSRF 安全策略（`.env`）**：
  - `APIS_LLM_SSRF_POLICY=balanced`（**默认**）：云元数据服务（`169.254.0.0/16`、`100.100.100.200`、`metadata.google.internal`、IPv4-mapped IPv6 等）永久拦截；放行 `ollama_pro` 与 `openai` 访问本机环回与 RFC1918 内网；`claude`/`gemini`/`deepseek`/`opencode_go`/`codex` 默认要求公网 HTTPS。
  - `APIS_LLM_SSRF_POLICY=strict`（**公网高安全推荐**）：所有供应商默认禁止访问环回、RFC1918、CGNAT 与 ULA，仅放行在 `APIS_LLM_ALLOWED_PRIVATE_HOSTS` 中显式列出的内网 CIDR / IP / `host:port`（例如 `APIS_LLM_ALLOWED_PRIVATE_HOSTS=192.168.1.50:11434,host.docker.internal:11434`）。
  - `APIS_LLM_SSRF_POLICY=allow_private`（**隔离内网环境**）：放行所有供应商访问内网与环回地址，但云元数据（IMDS）与链路本地禁区依然永久不可绕过。
  - **系统代理（`HTTP_PROXY` / `HTTPS_PROXY`）信任边界说明**：当启用系统代理访问上游 LLM 或 OAuth 服务时，代理服务器位于受信任的出口边界内；APIS 会在本地强制拦截云元数据（IMDS）/链路本地及非规范数字 IP 编码，但对于放行白名单或允许私有网络的域名，防止代理侧发生 DNS 重绑定需由代理服务器自身的出口访问控制策略协同保障。

---

## 7. 数据备份、恢复与安全加固

1. **在线热备份 SQLite（WAL 模式）**：
   ```bash
   # 建议使用 sqlite3 .backup 或停机拷贝 data/apis.db* 与 .env
   mkdir -p ./backups
   cp ./data/apis.db ./data/apis.db-wal ./data/apis.db-shm ./backups/ 2>/dev/null || cp ./data/apis.db ./backups/
   ```
   务必同时备份 `.env`（含 `APIS_MASTER_KEY`）或 `./data/.master.key`；若会话包含上传的图片附件，建议一并备份 `./data/attachments`（直接备份整个 `./data` 目录即可同时包含 SQLite、密钥与附件）。
2. **安全检查清单**：
   - 保持 `APIS_BIND_ADDR=127.0.0.1:8080` 与 `APIS_COOKIE_SECURE=true`，仅通过 TLS 反代对外暴露。
   - 被管端确认 `stat -c '%a' /etc/apis-agent/config.yaml` 输出 `600`。
   - 中继节点确认 `ss -tlnp | grep apis-agent` 仅监听私有内网 IP，无 `0.0.0.0` / `[::]` 暴露。
   - 若某台节点主机疑似泄露，立即在 `/nodes` 点击**吊销凭证（Revoke）**，中心端将瞬间断开其 WSS/长轮询会话并永久作废密钥。
