# APIS

**面向个人开发者的轻量化 AI 交互式运维排障平台**（Single-Container Server + Static Zero-Dependency Linux Agent）

APIS 将大语言模型的推理与多机联查能力，装进一套**极简部署、确定性安全风控、强网络穿透**的个人运维工作台：单容器中心端内置嵌入式前端与 SQLite（WAL），单二进制静态 Agent 常驻内存 `< 10 MB`，支持直连、HTTP/SOCKS5 代理与端到端 TLS 盲转发中继，覆盖公网云主机与无外网隔离数据库服务器。

---

## 核心特性

- **确定性 Shell AST 安全风控（L1 / L2 / L3）**
  - 基于 `mvdan.cc/sh/v3/syntax` 抽象语法树解析（零正则替代），非法或混淆语法永不降级放行。
  - **L1 只读自动放行**：严格 Allowlist-only 结构门禁，逐段校验管道命令与多面手参数，自动并发采集只读诊断信息。
  - **L2 变更人工审批**：挂起等待运维确认，支持**行内修改后批准（含审计 LCS Diff）**或**附理由拒绝回注 AI**；支持单会话 15/30/60 分钟临时全自动模式。
  - **L3 绝对毁灭性红线**：`rm -rf /`、块设备覆写、电源关机、Fork 炸弹等强制拦截，**任何模式（含全自动模式）下均不可绕过**，禁止批量批准，必须勾选高危确认后单条放行。
- **跨网段强穿透与定向 L4 TLS 盲转发中继**
  - Agent 仅出站单向连接，支持 **WSS（TLS 1.3）**，连续 3 次握手受阻自动降级 **HTTPS 长轮询**。
  - 联网节点可一键开启 **Relay 模式**（仅绑定指定内网 IP，禁 `0.0.0.0`），只做 **L4 原始字节盲转发**至写死的中心端地址，不解密下游 TLS、不解析代理头（彻底杜绝 SSRF），中继掉线毫秒级将下游标为 `relay_lost`。
- **受控非交互执行器与双层输出截断**
  - `stdin=/dev/null` + `Setpgid` 独立进程组超时强杀（`SIGTERM` → 5s → `SIGKILL`，含 Linux PID 1 孤儿僵尸回收器）。
  - 审计与前端保留完整输出（硬上限 1 MiB + 安全 ANSI 渲染）；喂给 LLM 的管道自动剥离 ANSI 与不可打印字符并做 8 KiB / 首尾 80 行截断。
- **Dark Mode First 响应式双端工作台**
  - 桌面三栏多机并发联查（多节点色标胶囊、实时心跳与 Node Context 备忘）与移动端应急审批（`< 768px` 审批按钮 `>= 44px`、命令行独立横向滚动）。

---

## 界面预览

| 桌面端（`1440×900`）多机 AI 排障工作台 | 移动端（`375×812`）节点资产与中继拓扑看板 |
| :---: | :---: |
| ![桌面端排障工作台](docs/assets/m4/m4_desktop_workbench.png) | ![移动端节点资产看板](docs/assets/m4/m4_mobile_nodes.png) |

---

## 架构概览

```mermaid
flowchart LR
    Browser["Web 工作台 (桌面 / 移动)<br/>REST API + Unified SSE"] -->|HTTPS 443| Proxy["Caddy / Nginx 反代"]
    Proxy --> Server["APIS Server (单容器 < 30MB)<br/>go:embed SPA · AST 风控 · ReAct · SQLite WAL"]
    Direct["直连被管节点 (app-01)<br/>apis-agent 静态二进制"] -->|WSS / HTTPS 长轮询| Proxy
    Relay["中继节点 (gw-01)<br/>apis-agent + L4 盲转发"] -->|WSS / TLS 1.3| Proxy
    Isolated["断外网隔离节点 (db-01)<br/>无外网数据库"] -->|内网端到端 TLS 1.3| Relay
```

---

## 快速开始（Docker Compose）

### 1. 准备配置并启动中心端（直接拉取 GHCR 多架构镜像）

在服务器仅需准备 `docker-compose.yml` 与 `.env`（支持 `linux/amd64` 与 `linux/arm64`）：

```bash
cp .env.example .env
# 生成 32 字节主密钥写入 .env 中的 APIS_MASTER_KEY（用于加密 LLM API Key）
openssl rand -hex 32

# 默认拉取 ghcr.io/ookamisama/apis:latest（可在 .env 中将 APIS_IMAGE 锁定为 :v1.0.0）
# 建议同时在 .env 中设置 APIS_AGENT_RELEASE_BASE_URL=https://github.com/OOKAMISAMA/APIS/releases/latest/download
docker compose up -d
```

> 如需从本地源码构建或打入双架构静态 Agent 制作纯内网 All-in-One 镜像（`.env` 中设 `INCLUDE_AGENTS=true`），使用构建覆写文件启动：
> ```bash
> docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
> ```

服务默认监听 `127.0.0.1:8080`，建议前置 **Caddy** 或 **Nginx** 开启 HTTPS（完整配置模板见 [DEPLOY.md](DEPLOY.md)）。首次访问 Web 端设置管理员密码并配置任意 OpenAI 兼容 LLM Provider 即可使用。

### 2. 1 分钟接入 Linux 被管节点

1. 在 Web 端进入 **节点管理 (`/nodes`) → 添加节点 → 在线一键安装**，点击「生成安装命令」（签发 15 分钟一次性 `register_token`）。
2. 在目标 Linux 服务器（`amd64` / `arm64`）执行复制的命令：
   ```bash
   curl -fsSL "https://apis.yourdomain.com/install.sh" | sudo sh -s -- \
     --server "https://apis.yourdomain.com" \
     --token "<ONE_TIME_TOKEN>"
   ```
   脚本将自动识别架构、下载并校验 `SHA256SUMS`、注册节点并落盘 `0600` 权限的 `/etc/apis-agent/config.yaml`、创建并启动 `apis-agent.service`。
3. 如需卸载被管端：
   ```bash
   curl -fsSL "https://apis.yourdomain.com/install.sh" | sudo sh -s -- --uninstall
   ```

> 隔离内网 / 代理 / 中继节点的离线部署指南、双档 Docker 镜像选型与反代模板请参阅 **[DEPLOY.md](DEPLOY.md)**。

---

## 本地开发与构建

- **依赖基线**：Go `1.23+`（仓库 `go.mod` 使用 `1.26.0`）、Node.js `20/22+`
- **全量后端竞态测试**（未构建前端亦可直接运行）：
  ```bash
  go test -race -count=1 ./...
  ```
- **前端构建与单二进制 `go:embed` 打包**：
  ```bash
  cd web && npm ci && npm run build && cd ..
  go build -tags embed_web -trimpath -ldflags="-s -w" -o dist/apis-server ./cmd/server
  ```
- **双架构静态 Agent 编译**：
  ```bash
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/downloads/apis-agent-linux-amd64 ./cmd/agent
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/downloads/apis-agent-linux-arm64 ./cmd/agent
  ```

---

## 文档与工程规范

- 生产部署与 Caddy/Nginx 反代指南：[DEPLOY.md](DEPLOY.md)
- 产品需求基线（PRD v1.1）：[docs/APIS-prd-v1.1.md](docs/APIS-prd-v1.1.md)
- 技术架构与通信协议（Tech Spec v1.0）：[docs/APIS-tech-spec-v1.0.md](docs/APIS-tech-spec-v1.0.md)
- M4 端到端与红队验收报告：[docs/APIS-M4-验收测试报告.md](docs/APIS-M4-验收测试报告.md)
- 全局工程硬约束：[AGENTS.md](AGENTS.md)

## License

[LICENSE](LICENSE)
