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
- **多协议原生 LLM 供应商引擎（纯 Go 零 Node/TS 运行时）**
  - 原生支持 **7 种 LLM 供应商模式**：**OpenAI**（Chat Completions / Responses）、**Claude**（Anthropic Messages + Prompt Caching）、**Gemini**（Google GenerateContent + `thoughtSignature`）、**DeepSeek**（多轮推理思维链边界规整）、**OpenCode Go**（按模型系列自动联动多协议子端点）、**Ollama Pro / 自托管 Ollama**（原生 `/api/chat` NDJSON 或 OpenAI 兼容）以及 **OpenAI Codex**（ChatGPT Plus/Pro OAuth 2.0 PKCE 两步手动粘贴回调授权与自动刷新）。
  - 所有 API Key 与 OAuth Token 均采用 `AES-256-GCM` 加密落盘，内置分层 SSRF 防护（`APIS_LLM_SSRF_POLICY`）、信任域分池 HTTP 连接复用与系统代理（`HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`）兼容。
- **高命中会话缓存、弹性渠道亲和与长会话非破坏归档**
  - 静态前缀字节级冻结 + 后置瞬时遥测 Delta，杜绝节点心跳与中途增删节点击穿上游 Prompt Cache；支持版本化亲和键（`<session_id>-e<epoch>`）、上游 5xx 粘性熔断自动换路与工作台手动换路。
  - 支持自适应双水位批量 Rollup 非破坏性上下文归档（零删除原始消息与审计记录）、Anthropic `1h` 缓存 TTL 与可选的审批期轻量 Cache Warming，并在工作台顶栏实时展示缓存命中率与上下文水位。
- **端到端多模态视觉排查（截图直传 + 5 协议适配）**
  - 支持在工作台粘贴（`Ctrl+V`）、拖拽或选图上传静态 PNG / JPEG / WebP 报错截图与监控面板，支持图文混发与纯图提问，无缝联动 Agent 节点实证核查。
  - 全 5 套原生 Wire 协议统一适配并自动探测模型视觉能力（支持三态手动覆写与纯文本模型自动降级），图片本地卷持久化存储并内置魔数/像素炸弹校验、配额管控与孤儿 GC，零污染 SQLite 与 SSE 文本流。
- **响应式双端工作台（默认跟随系统主题 · 三态切换）**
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

服务默认监听 `127.0.0.1:8080`，建议前置 **Caddy** 或 **Nginx** 开启 HTTPS（完整配置模板见 [DEPLOY.md](DEPLOY.md)）。首次访问 Web 端设置管理员密码，在 **系统设置 → LLM 模型配置** 中选择上述任意 7 种供应商模式即可开始排障：

- **OpenAI Codex（远程 Docker / 反向代理两步粘贴 OAuth）**：新建 Provider 选择 `OpenAI Codex`，点击「发起 ChatGPT OAuth 登录」并在新标签页完成授权；浏览器跳转到 `http://localhost:1455/auth/callback?code=...&state=...` 提示无法连接属正常现象，直接复制地址栏完整回调 URL 粘贴回 APIS 弹窗即可完成换票与自动刷新。
- **Ollama Pro 云端与本机/局域网自托管切换**：在 `Ollama Pro / 自托管 Ollama` 模式中，云端默认使用 `https://ollama.com` + API Key；自托管直接改为 `http://127.0.0.1:11434`、`http://host.docker.internal:11434` 或局域网 IP 并切为无密钥模式。默认 `APIS_LLM_SSRF_POLICY=balanced` 已自动放行 `ollama_pro` / `openai` 访问本机与内网地址；若在公网高安全环境开启 `APIS_LLM_SSRF_POLICY=strict`，可通过 `APIS_LLM_ALLOWED_PRIVATE_HOSTS` 精确放行内网地址（详见 [DEPLOY.md](DEPLOY.md)）。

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
- 文档总索引：[docs/README.md](docs/README.md)
- 产品需求基线（PRD v1.1）：[docs/specs/APIS-prd-v1.1.md](docs/specs/APIS-prd-v1.1.md)
- 技术架构与通信协议（Tech Spec v1.0）：[docs/specs/APIS-tech-spec-v1.0.md](docs/specs/APIS-tech-spec-v1.0.md)
- M4 端到端与红队验收报告：[docs/audits/APIS-M4-验收测试报告.md](docs/audits/APIS-M4-验收测试报告.md)
- 全局工程硬约束：[AGENTS.md](AGENTS.md)

## License

[LICENSE](LICENSE)
