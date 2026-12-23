# APIS 中央端版本显示 & 中央端远程控制 Agent 升级工程设计方案

> **文档状态**：Approved（已定稿，待分阶段实施）  
> **适用仓库**：`github.com/OOKAMISAMA/APIS`（Go 1.26 / React 18 + TypeScript + Vite + Tailwind CSS + shadcn/ui）  
> **前置规范与关联基线**：  
> - 全局硬约束：[AGENTS.md](../../AGENTS.md)  
> - 后端开发规范：[.agents/rules/go-backend.md](../../.agents/rules/go-backend.md)  
> - Agent 执行器与中继规范：[.agents/rules/agent-executor.md](../../.agents/rules/agent-executor.md)  
> - Web 前端开发规范：[.agents/rules/web-frontend.md](../../.agents/rules/web-frontend.md)  
> - 双架构构建 / Docker / 安全回归技能：[agent-cross-build](../../.agents/skills/agent-cross-build/SKILL.md)、[docker-release-build](../../.agents/skills/docker-release-build/SKILL.md)、[security-regression](../../.agents/skills/security-regression/SKILL.md)  
> - 零信任安全基线：[APIS-Agent客户端防非授权中心端控制安全审计报告.md](../audits/APIS-Agent客户端防非授权中心端控制安全审计报告.md)、[APIS-安全加固零信任红队复核报告.md](../audits/APIS-安全加固零信任红队复核报告.md)

---

## 1. 现状摸底与差距分析

本章基于对仓库真实源码的逐行核查，梳理版本构建、分发、协议安全、Agent 运行形态、存储模型与 Web UI 六大维度的现状与结构性缺口，并明确指出历史认知与当前代码实现的差异。

### 1.1 全链路代码现状清单

| 调研维度 | 核心源码路径与关键符号 | 当前真实实现 | 存在的问题与升级缺口 |
| :--- | :--- | :--- | :--- |
| **Server 构建与版本注入** | `cmd/server/main.go:63-102`<br/>`Dockerfile:38-46`<br/>`.github/workflows/release.yml:292-305` | `cmd/server/main.go` 无任何版本变量或 `-version` 参数；`Dockerfile:45` 编译服务端仅传 `-ldflags="-s -w"`，`ARG VERSION=1.0.0` 从未注入 `apis-server`。 | 中央端无法得知自身 `Version`、`GitCommit`、`BuildTime`，无法在 UI/API 展示版本，也无法与节点 Agent 版本形成对照。 |
| **Agent 构建与版本注入** | `cmd/agent/main.go:31-33, 148-151`<br/>`cmd/agent/config.go:239`<br/>`Makefile:32-40`<br/>`.github/workflows/release.yml:88-121` | 仅有 `var defaultAgentVersion = "1.0.0"`，通过 `-X main.defaultAgentVersion=${VERSION}` 注入；无 `GitCommit` / `BuildTime` / `--version` / `--check-config`；`config.yaml` 中 `agent.version` 可覆写上报版本。 | ① 本地 `go run` 默认报 `"1.0.0"`，与正式版混淆；② 缺失 `--version` / `--check-config` 无法做升级前自检；③ `agent.version` 配置覆写会破坏“重连版本号校验”闭环。 |
| **多架构产物托管与下载** | `cmd/server/main.go:43, 55-61, 342-347, 390-489`<br/>`Dockerfile:39, 47-55, 65, 70`<br/>`scripts/embed.go` | `resolveDownloadDirs` 查找 `[APIS_DOWNLOADS_DIR, "/app/downloads"]`；`allowedDownloadAssets` 仅放行 5 个固定文件名；`GET /downloads/{filename}` 命中本地则直出，未命中且配了 `APIS_AGENT_RELEASE_BASE_URL` 则返回 **`302 Found`**。`http.Server` 仅配 `ReadHeaderTimeout: 10s` 与 `IdleTimeout: 120s`（未设全局 `WriteTimeout`）。GHCR 官方镜像默认 `INCLUDE_AGENTS=false`（slim `<30MB`）。 | ① 目录内无版本索引，服务端不知道本地托管的 Agent 二进制版本；② `INCLUDE_AGENTS=true` 与 `Makefile` 仅产出 `SHA256SUMS` 不含 `SHA256SUMS.sig`；③ `302 Found` 与 Agent 零信任禁重定向（F-05）及 Relay 隔离内网完全冲突。 |
| **安装脚本与供应链验签** | `scripts/install-agent.sh:16-17, 314-396, 659-691`<br/>`.github/workflows/release.yml:123-215` | `install-agent.sh` 内置官方 Ed25519 发布公钥（`XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=`），强制先验 `SHA256SUMS.sig` 再校二进制 SHA-256；CI 用 `APIS_RELEASE_SIGNING_KEY` 签名并强制校验与脚本公钥匹配。 | 已有完备的离线发布 Ed25519 密钥体系，但尚未被 Agent 运行时自更新复用；`install-agent.sh` 每次运行均强制要求 `--token` 重新注册节点（会产生新 `node_id`），缺少“保留配置与原运行形态的原地升级二进制”模式。 |
| **协议层与零信任签名** | `internal/protocol/{constants,envelope,messages,auth,exec_sign}.go`<br/>`internal/server/hub/{ws,longpoll,dispatch,replay}.go`<br/>`internal/agent/client/{client,wss,longpoll,dialer,replay}.go` | F-01 ~ F-07 零信任加固已全量落地（红队二轮 GO）：WSS 双向挑战-响应、LongPoll 双向 HMAC-SHA256（禁 Query String）、Ed25519 逐条指令与吊销签名（域分离前缀 + ±120s + 4096 上限 fail-closed 去重缓存）、私有 CA 隔离 + SPKI Pinning、禁 3xx、禁隐式环境变量代理。 | ① `AuthHelloPayload` 虽预留 `Capabilities []string`，但 Client 未填充、Hub 未消费，LongPoll `AuthReqPayload` 无能力位；② 协议仅有 `EXEC_*` 与 `AUTH_*` / `HEARTBEAT*`，无 `UPGRADE_*` 消息类型与签名域。 |
| **节点元数据持久化** | `internal/server/hub/hub.go:436-462`<br/>`internal/server/api/register.go:296-301`<br/>`cmd/agent/metrics_linux.go:173-192`<br/>`internal/server/store/{models,migrations,sqlite_repos}.go` | Agent 已通过 `AgentMeta` 上报 `AgentVersion` 和 `Arch`，但 **`Hub.activateAuthenticatedNode` 完全丢弃二者**；`nodes` 表最新为迁移 v6，无 `agent_version`、`arch`、`os_name`、`capabilities_json` 字段。且 Agent 上线后用无架构后缀的 `PRETTY_NAME` 覆写了注册期拼入的 `os_info`。 | 服务端与前端既不知道节点的真实 `agent_version`，也丢失了节点的真实 `arch`（无法在升级前匹配 `amd64`/`arm64` 二进制）。 |
| **Agent 运行形态与并发任务** | `scripts/install-agent.sh:807-856`<br/>`internal/agent/executor/{executor,process,reaper_linux}.go`<br/>`internal/agent/relay/relay.go:249-285`<br/>`cmd/agent/main.go:209-216` | systemd 存在两种 Unit：① 默认 root 模式下 `/usr/local/bin` 可写，`Restart=always`、`RestartSec=5`、`KillMode=control-group`；② `--user` 非 root 模式下开启了 **`NoNewPrivileges=true` + `ProtectSystem=full`**（`/usr` 只读）。`Executor.RunningTasks()` 精确追踪在途任务；容器 PID 1 有 `orphanReaper`。 | ① 非 root 加固节点无权覆写 `/usr/local/bin/apis-agent`，必须启动期实测探测并明确禁升；② 缺少任务排空门控，直接退出会触发 `exec.Shutdown` 误杀正在执行的排障命令；③ Relay 重启会立刻切断全部下游连接触发 `relay_lost`。 |
| **HTTP API、审计与前端** | `internal/server/api/{server,auth,nodes,settings,audit,sse}.go`<br/>`web/src/layouts/AppShell.tsx`<br/>`web/src/pages/nodes/{NodesPage,nodesApi,installCommand}.tsx`<br/>`web/src/pages/nodes/components/{NodeDrawer,AddNodeModal}.tsx`<br/>`web/src/pages/settings/SettingsPage.tsx`<br/>`web/src/pages/audit/AuditPage.tsx`<br/>`web/src/stores/sseStore.ts` | `/api/v1/health` 与 `/api/v1/auth/status` 免鉴权且不暴露版本；`isPublicAPIPath` 对非 `/api/v1/` 与 `/api/v1/agent/*` 跳过管理员 JWT；`settings.go:1898` 已有 `isSameOriginBaseURL`，`auth.go:582` 已有 `isTrustedProxy`；审计仅查 `command_executions`；SSE 通过硬编码事件白名单 `ALL_SSE_EVENT_TYPES` 广播至 `useSSEStore`。 | ① 无独立升级任务表与通用审计表；② 缺少 Cookie 认证高危变更请求的反代感知同源校验；③ 前端完全无中央端版本展示、节点版本比对、批量选择升级与升级进度展示。 |

### 1.2 历史设计与当前代码实现的明确差异

在实施落地中，必须基于以下 4 项源码实证事实开展开发：

1. **安装脚本与二进制下载不在 `internal/server/api/register.go`**：
   - `register.go` 仅负责 `POST /api/v1/register-tokens`、`POST /api/v1/agent/register`、`POST /api/v1/nodes/offline` 与 `POST /api/v1/nodes/{id}/revoke`。
   - `/install.sh`、`/install-agent.sh` 与 `/downloads/{filename}` 实际注册在 `cmd/server/main.go:410-489`（`registerReleaseAssetRoutes`），并挂在根 mux 下绕过 `AuthMiddleware`（`auth.go:706-708`）。版本索引与资产管理收口至 `internal/server/releases` 领域包，由 `cmd/server/main.go` 注入 `api.Server` 共享。
2. **数据库中当前没有通用 `audit` 表，且最新 Migration 为 v6**：
   - `internal/server/store/migrations.go:146-168` 已合入 `006_session_attachments`（多模态图片附件表）。
   - `GET /api/v1/audit`（`internal/server/api/audit.go:83`）实际查询的是强绑定 `session_id` 的 `command_executions` 表。远程升级不隶属任何 AI 会话，必须拆分为 **Migration v7（`007_node_version_metadata`，扩展 `nodes` 表列）** 与 **Migration v8（`008_agent_upgrades`，新建 `agent_upgrade_batches` 与 `agent_upgrades` 表）** 独立落地，再由 `AuditPage.tsx` 通过双 Tab 视图统一呈现。
3. **非 root 安装（`install-agent.sh --user`）与原地自更新互斥**：
   - `scripts/install-agent.sh:826-831` 为非 root 服务启用了 `NoNewPrivileges=true` 与 `ProtectSystem=full`，使进程对 `/usr/local/bin/apis-agent` 处于只读隔离状态。经架构决策拍板（DP-5），**绝不削弱该安全沙箱**，通过启动期真实写权限探针如实上报禁升原因并引导使用 `--upgrade-only` 手动升级。
4. **`APIS_AGENT_RELEASE_BASE_URL` 的 302 回退不能用于远程升级**：
   - Agent 侧已落地 F-05 铁律（`internal/agent/client/dialer.go:34-57` 阻断所有 3xx 重定向），且 Relay 隔离节点无法直连公网 GitHub。远程升级的二进制拉取严格走**中央端直接流式输出**的 HMAC 认证端点。

---

## 2. 总体架构与端到端数据流

### 2.1 核心架构不变量（Hard Invariants）

以下 8 条架构铁律在实施与代码评审中不可违背：

1. **零 CGO 与双架构静态链接零回归**：`cmd/agent` 与 `internal/agent/...` 全程仅使用 Go 标准库（`crypto/ed25519`、`crypto/sha256`、`crypto/subtle`、`syscall` 等），所有 Linux 专属系统调用通过 `//go:build linux` 与非 Linux stub 隔离，保证 `CGO_ENABLED=0` 交叉编译 `linux/amd64` 与 `linux/arm64` 以及 Windows 本地 `go test ./...` 全部通过。
2. **协议唯一真相源**：所有新增消息类型、能力常量、签名域前缀、载荷 DTO 仅允许定义在 `internal/protocol/`，严禁在 `server` 或 `agent` 中拷贝或分叉。
3. **不破坏 L4 Relay 盲转发红线**：`internal/agent/relay/` 生产代码继续 0 引入 `crypto/tls` 与 `net/http`；经 Relay 接入的下游节点完全通过复用 `internal/agent/client/dialer.go` 的既有传输层透明拉取二进制。
4. **认证与未认证指纹严格隔离**：`GET /api/v1/health` 与 `GET /api/v1/auth/status` 永不暴露版本号、Commit、Go 版本或托管资产清单；所有版本与升级控制接口严格挂在 `/api/v1/` 管理员鉴权下；Agent 二进制下载接口挂在 `/api/v1/agent/upgrades/{upgradeId}/binary` 且强制 `Hub.authenticateHTTPRequest` 双向 HMAC 鉴权 + 禁 Query String。
5. **双层零信任与下载前离线版本闭环**：`UPGRADE_REQ` 经中央端 Ed25519 私钥域分离签名 + ±120s 时间窗 + 有界防重放缓存检验；`strict` 模式下 Agent **下载任何二进制字节之前**必须先用内置离线发布公钥验签 `SHA256SUMS.sig`，并闭环核验 `agent-manifest.json` 中的 `version`/`os`/`arch`/`size_bytes`/`sha256` 与 `SHA256SUMS` 和 `UPGRADE_REQ` 完全一致；严禁接受任意外部 URL 与 3xx 重定向。
6. **状态目录隔离与防循环回滚**：`.tmp` 与 `.bak` 留于 `binDir` 确保同分区原子 `os.Rename`，但状态文件 `.apis-agent-upgrade-state.json` 与 `.apis-agent-rollback-notice.json` 存放于 Agent 配置/状态目录（默认 `filepath.Dir(configPath)`，如 `/etc/apis-agent/`），不污染 `/usr/local/bin`；启动读状态时强制校验 `currentVersion == state.FromVersion` 防止循环回滚。
7. **替换前双预检 + 替换后真实版本收敛**：未通过 `--version-json` 与 `--check-config` 预检的二进制绝不执行 `os.Rename`；任务终态 `succeeded` 仅在 Agent 重启完成双向认证并上报与 `target_version` 一致的编译期真实版本后方能收敛；已下发任务的取消须经 `canceling` 过渡态确认，若新版本已成功重连上线须如实收敛为 `succeeded`。
8. **Relay 节点、非 root 沙箱与活跃任务零妥协**：存在活跃 `executor` 任务时不强杀命令；非 root `ProtectSystem=full` 沙箱红线绝不放宽；批量升级同时包含 Relay 与下游节点时强制执行拓扑分层调度（Wave 1 叶子节点并发 → Wave 2 Relay 串行）。

### 2.2 系统总体架构图

```mermaid
flowchart TB
    subgraph Build["构建与发布链路 (Makefile / Dockerfile / GitHub Actions)"]
        BI["internal/buildinfo\nVersion / GitCommit / BuildTime"]
        CI["Release Pipeline\n双架构 Agent + agent-manifest.json\n+ SHA256SUMS + SHA256SUMS.sig\nSlim + All-in-One Docker 镜像"]
    end

    subgraph Server["APIS 中央端 (apis-server)"]
        CAT["internal/server/releases\nReleaseCatalog 本地/内置资产索引\nSHA256SUMS & Ed25519 校验\n(Phase 4: 手动 GitHub 同步)"]
        UM["internal/server/upgrade\nUpgradeManager 状态机\n拓扑感知批量编排 / 210s 超时回收"]
        API["internal/server/api\n/api/v1/system/version\n/api/v1/nodes/{id}/upgrade\n/api/v1/upgrades/*\n反代感知同源 CSRF 校验"]
        HUB["internal/server/hub\nEd25519 签发 UPGRADE_REQ/CANCEL\nWSS & LongPoll 双通道\nHMAC 鉴权下载端点 (180s 写超时)"]
        DB[("SQLite WAL\nv7: nodes 版本/能力扩展\nv8: agent_upgrades &\nagent_upgrade_batches")]
        SSE["SSEBroker\nnode_upgrade_updated\nnode_status"]
        FS[("持久化目录\n/data/downloads\n/app/downloads")]
    end

    subgraph RelayHost["中继节点 (可选 L4 Blind Relay)"]
        RLY["internal/agent/relay\n纯 L4 TCP/TLS 盲转发\n零解密 / 零改动"]
    end

    subgraph Managed["被管节点 (apis-agent)"]
        CLI["internal/agent/client\nWSS / LongPoll + dialer.go\nEd25519 验签 + 防重放"]
        UPD["internal/agent/updater\n双目录探针 / 下载前离线闭环验签\n流式下载(2次重试) / 双预检\n原子替换 / 80s 看门狗自回滚"]
        EXE["internal/agent/executor\n任务排空门控\nRunningTasks"]
        SYS["systemd (Restart=always)\nbinDir: /usr/local/bin/\nstateDir: /etc/apis-agent/"]
    end

    subgraph Web["Web 管理工作台"]
        UI["AppShell / SettingsPage\nNodesPage / NodeDrawer / AuditPage"]
    end

    BI --> Server
    BI --> Managed
    CI --> FS
    FS --> CAT
    CAT --> API
    CAT --> UM
    API --> UM
    UM --> DB
    UM --> HUB
    UM --> SSE
    SSE --> UI
    API <--> UI
    HUB <-->|"WSS / HTTPS LongPoll\n& 签名 HTTPS 二进制流"| RLY
    RLY <-->|"端到端 TLS 透传"| CLI
    HUB <-->|"直连 / 代理 HTTPS"| CLI
    CLI --> UPD
    UPD --> EXE
    UPD --> SYS
```

### 2.3 单节点远程升级端到端时序图

```mermaid
sequenceDiagram
    autonumber
    actor Admin as 管理员 (Web UI)
    participant API as REST API & SSE
    participant UM as UpgradeManager
    participant DB as SQLite (WAL)
    participant Hub as Agent Hub
    participant Agent as Agent (client + updater)
    participant NewBin as 新二进制 (binDir/.tmp)

    Admin->>API: POST /api/v1/nodes/{id}/upgrade {target_version, busy_policy}
    API->>API: Auth + 反代感知同源校验 + Content-Type 校验
    API->>UM: StartNodeUpgrade(ctx, req)
    UM->>UM: 校验在线 / self_update_v1 / 签名策略匹配 / 无活跃任务 / 本地资产匹配 os+arch
    UM->>DB: 事务插入 agent_upgrades (status=pending, 部分唯一索引防并发)
    UM->>Hub: DispatchUpgrade(nodeID, UpgradeReqPayload 含 manifest+sums+sig)
    Hub->>Hub: 生成 Nonce + IssuedAt + ExpiresAt + Ed25519 SignUpgradeReq
    Hub-->>Agent: 下发 UPGRADE_REQ (WSS 帧 或 LongPoll 队列)
    UM->>DB: 更新 status=dispatched
    UM-->>API: 推送 SSE node_upgrade_updated(dispatched)
    API-->>Admin: 202 Accepted (upgrade_id)

    Agent->>Agent: 1) 检查本地未禁用自更新 & 防降级策略\n2) Ed25519 验签 + 时间窗 + 防重放缓存\n3) [下载前闭环] 离线公钥验签 SHA256SUMS.sig\n   -> 校 manifest 哈希 -> 校 version/os/arch/size/sha256 全一致
    Agent-->>Hub: UPGRADE_STATUS(stage=downloading)
    Hub->>UM: 更新 downloading + 推送 SSE

    Agent->>Hub: GET /api/v1/agent/upgrades/{id}/binary (HMAC 签名头, 复用 dialer/Relay/TLS Pinning, 禁 3xx, 网络抖动最多重试 2 次)
    Hub->>Hub: 验签 HMAC + 校验 upgrade_id 归属 + TOCTOU 核验磁盘哈希 == TargetSHA256 (不等则 409 asset_changed) + SetWriteDeadline(180s)
    Hub-->>Agent: 200 OK (流式二进制)
    Agent->>Agent: 流式写入 binDir/.tmp + 计算 SHA-256 + 校验精确字节数

    Agent-->>Hub: UPGRADE_STATUS(stage=verifying)
    Agent->>Agent: 恒定时间校 SHA-256 + ELF 头部与架构检查
    Agent->>NewBin: 执行 tmp --version-json (校验 version/os/arch)
    Agent->>NewBin: 执行 tmp --check-config -config <cfg> (校验现有配置兼容性)

    Agent-->>Hub: UPGRADE_STATUS(stage=applying)
    Agent->>Agent: Executor 冻结门控 (reject 或 drain 等待在途任务完成)
    Agent->>Agent: binDir 备份 .bak + stateDir 落盘 .apis-agent-upgrade-state.json + os.Rename(tmp, realPath) + dir.Sync()

    Agent-->>Hub: UPGRADE_STATUS(stage=restarting)
    Hub->>UM: 更新 restarting + 推送 SSE (服务端 210s 验证计时)
    Agent->>Agent: 优雅关闭 Relay/WSS 连接并 os.Exit(0)
    Note over Agent: systemd Restart=always 在 RestartSec=5 后拉起新二进制

    NewBin->>NewBin: 读 stateDir/.apis-agent-upgrade-state.json (防循环回滚守卫) 启动 80s 健康确认看门狗 (max_boot_attempts=2, deadline=+150s)
    NewBin->>Hub: 双向挑战-响应握手 AUTH_HELLO (携带新编译期 version)
    Hub->>DB: 持久化新 agent_version / arch / capabilities
    Hub->>UM: OnNodeAuthenticated(nodeID, meta)
    UM->>DB: 校验 meta.AgentVersion == target_version -> 更新 status=succeeded
    UM-->>API: 推送 SSE node_upgrade_updated(succeeded)
    Hub-->>NewBin: AUTH_ACK (ok=true)
    NewBin->>NewBin: OnAuthSuccess -> 删除 stateDir/.apis-agent-upgrade-state.json 确认自检通过
```

### 2.4 模块职责边界总览

| 模块 / 目录 | 职责边界（严格遵循 `AGENTS.md` 泳道划分） |
| :--- | :--- |
| `internal/buildinfo/`（新建） | 统一构建元信息（`Version` / `GitCommit` / `BuildTime` / `GoVersion` / `ReleaseSigningPublicKey`）与纯 Go SemVer 规范化/比较器，被 `cmd/server` 与 `cmd/agent` 共同引用，零第三方依赖。 |
| `internal/protocol/` | 唯一协议真相源：新增 `UPGRADE_REQ`（含 `release_manifest_text`、`release_sums_text`、`release_sums_sig_b64`）/ `UPGRADE_CANCEL` / `UPGRADE_STATUS`、`CapSelfUpdateV1`、`AgentMeta` 扩展字段、`SelfUpdateCapability`、`UpgradeStage`、域分离签名函数（`SignUpgradeReq` / `VerifyUpgradeReq` / `SignUpgradeCancel` / `VerifyUpgradeCancel`）。 |
| `internal/server/releases/`（新建） | 本地/内置 Agent 发布资产扫描器与目录缓存（`Catalog`），负责解析 `agent-manifest.json` + `SHA256SUMS` + `SHA256SUMS.sig`、校验文件哈希与 Ed25519 离线签名、按 `os/arch` + `expectedSHA256` 执行 TOCTOU 安全打开只读文件流，以及 Phase 4 手动触发的 GitHub Releases 安全同步缓存。 |
| `internal/server/store/` | 拆分为两步独立迁移：Phase 1 Migration `007_node_version_metadata`（仅扩展 `nodes` 表列）；Phase 2 Migration `008_agent_upgrades`（新建 `agent_upgrade_batches` 与 `agent_upgrades` 表，含 `canceling` 状态与防并发部分唯一索引）；扩展 `Store` 接口新增 `AgentUpgrades() AgentUpgradeRepository`。 |
| `internal/server/hub/` | `activateAuthenticatedNode` 持久化完整 `AgentMeta`（含 `agent_version`/`arch`/`capabilities`）；新增 `DispatchUpgrade` / `CancelUpgrade`、`OnUpgradeStatus` / `OnNodeAuthenticated` 回调、以及 HMAC 鉴权下载端点 `GET /api/v1/agent/upgrades/{upgradeId}/binary`（含 `ResponseController.SetWriteDeadline(180s)` 与 TOCTOU 409 检测）。 |
| `internal/server/upgrade/`（新建） | 升级编排引擎（`Manager`）：维护状态机收敛（含 `canceling` 过渡态与重连如实收敛）、单节点互斥、Relay 拓扑两波次批量调度、启动期孤儿任务恢复、`210s` 验证超时扫描与 SSE 推送触发。 |
| `internal/server/api/` | 新增 `system.go`（`GET /api/v1/system/version`、`POST /api/v1/system/agent-releases/rescan` 及 Phase 4 `POST /api/v1/system/agent-releases/sync`）与 `upgrades.go`（单节点/批量升级、取消、查询列表与详情），在 `auth.go` 复用 `isSameOriginBaseURL` + `isTrustedProxy` 实现反代感知同源校验，扩展 `nodes.go` DTO 与 `sse.go`（`node_upgrade_updated`）。 |
| `internal/agent/updater/`（新建） | Agent 端自更新引擎：启动期双目录（`binDir` + `stateDir`）与运行形态探针、下载前离线签名闭环校验、带 2 次退避重试的流式下载（复用 `client` 传输层）、ELF 头校验、`--version-json`/`--check-config` 预检、Linux 原子替换、80s 看门狗与带防循环守卫的自动回滚。 |
| `internal/agent/client/` & `executor/` & `cmd/agent/` | `client` 接入 `UPGRADE_REQ`/`UPGRADE_CANCEL` 验签防重放与 `UPGRADE_STATUS` 上报、暴露受控下载请求方法；`executor` 增加 `BeginUpgradeDrain` / `AbortUpgradeDrain` 门控；`cmd/agent` 新增 `--version`、`--version-json`、`--check-config`、`--disable-self-update` 与启动看门狗接入。 |
| `scripts/install-agent.sh` | 新增 `--upgrade-only` 模式，保留既有 `/etc/apis-agent/config.yaml`、systemd unit 权限/非 root 属主及二进制权限，仅验签替换二进制并重启服务。 |
| `web/src/` | `AppShell.tsx` 版本标识、`SettingsPage.tsx` 系统与版本 Tab（清晰区分已签名与未签名自编译包）、`NodesPage.tsx` 版本对比与批量升级编排、`NodeDrawer.tsx` 升级控制与复用 `installCommand.ts` 的手动命令引导、`AuditPage.tsx` 升级审计 Tab、`sseStore.ts` 实时升级状态管理。 |

---

## 3. 专题 A：中央端版本显示设计

### 3.1 统一构建元信息包（`internal/buildinfo`）

新建零依赖公共包 `internal/buildinfo`，彻底消除 `cmd/server` 无版本号与 `cmd/agent` 硬编码 `"1.0.0"` 的分裂状态：

```go
package buildinfo

// 以下变量由编译期 -ldflags="-X ..." 注入；本地 go run 时保持安全默认值。
var (
    Version   = "dev"     // 规范化版本号（不带前导 v，如 "1.2.0" 或 "1.2.0-rc.1"，本地默认 "dev"）
    GitCommit = "unknown" // Git 短提交哈希（如 "a1b2c3d"）
    BuildTime = ""        // RFC3339 UTC 构建时间（如 "2026-12-15T10:00:00Z"）

    // 官方发布离线 Ed25519 公钥（与 scripts/install-agent.sh:17 保持严格一致，支持私有构建覆盖）。
    ReleaseSigningPublicKey = "XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340="
)

type Info struct {
    Version   string `json:"version"`
    GitCommit string `json:"git_commit"`
    Dirty     bool   `json:"dirty"`
    BuildTime string `json:"build_time,omitempty"`
    GoVersion string `json:"go_version"`
    OS        string `json:"os"`
    Arch      string `json:"arch"`
    Channel   string `json:"channel"` // "stable" | "prerelease" | "dev"
}
```

#### 构建期注入、兜底策略与存量兼容排查

1. **自动回退 `runtime/debug.ReadBuildInfo()`**：当本地 `go build` / `go run` 未传 `-ldflags` 时，`buildinfo.Current()` 自动从 Go 嵌入的 VCS 元数据读取 `vcs.revision`（截取前 7 位）、`vcs.time` 与 `vcs.modified`（填充 `Dirty`），同时保持 `Version = "dev"`（确保本地开发构建绝不会伪装成正式版 `"1.0.0"`）。
2. **向后兼容 `main.defaultAgentVersion`**：`cmd/agent/main.go` 保留 `var defaultAgentVersion = ""`；解析优先级为 `buildinfo.Version`（若非 `"dev"`） → `defaultAgentVersion`（兼容外部仍使用 `-X main.defaultAgentVersion=...` 的脚本） → `"dev"`。
3. **废弃 `config.yaml` 中 `agent.version` 覆写与存量测试排查**：
   - `cmd/agent/config.go:239` 保留对 YAML `agent.version` 键的语法解析（确保旧配置文件升级后不会因未知/废弃键报错退出），但在 `cmd/agent/main.go:148` 处不再使用 `cfg.Agent.Version` 覆盖上报版本：当 `cfg.Agent.Version != ""` 时输出弃用 `WARN` 审计日志并始终上报真实二进制 `buildinfo.Current().Version`，彻底杜绝静态配置伪造版本号破坏升级闭环。
   - **Phase 1 必查项**：经全仓静态核查，当前 `cmd/agent/*_test.go` 与 `tests/e2e/` 中暂无直接设置 `agent.version` 的用例，但 Phase 1 实施时仍须对全量单测及 `tests/e2e/` 剧本逐一复检（确保无用例依赖默认 `"1.0.0"` 硬编码或 `agent.version` 覆写），并新增单测断言“配置了 `agent.version` 时加载不报错、打 WARN 日志且实际向 Hub 上报编译期版本”。
4. **全构建链路统一注入对照表**：

| 构建入口 | 注入来源 | Server 注入目标 | Agent 注入目标 | 默认表现 |
| :--- | :--- | :--- | :--- | :--- |
| 本地 `go run` / `go test` | 无 `-ldflags` | `Version="dev"` + 自动读 `debug.ReadBuildInfo` VCS 信息 | 同左 | 明确标识开发版，不误报 `1.0.0` |
| `Makefile` | `VERSION ?= dev`<br/>`GIT_COMMIT := $(shell git rev-parse --short HEAD)`<br/>`BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)` | 新增 `build-server` 目标，统一 `-X .../internal/buildinfo.*` | 更新 `build-agent` 目标并同步生成 `agent-manifest.json` + `SHA256SUMS` | 本地发布测试与 CI 格式 100% 一致 |
| `Dockerfile` & `docker-compose.build.yml` | 新增 `ARG VERSION=dev`<br/>`ARG GIT_COMMIT=unknown`<br/>`ARG BUILD_TIME=""` | `go build -tags embed_web -ldflags="-s -w -X .../buildinfo.Version=... -X .../buildinfo.GitCommit=... -X .../buildinfo.BuildTime=..."` | `INCLUDE_AGENTS=true` 时用同一组参数编译 `amd64`/`arm64` 并生成 `agent-manifest.json` + `SHA256SUMS`（官方 CI `:allinone` 构建直接复用 `release` Job 的已签名产物） | 镜像内 Server 与内置 Agent 版本严格同步 |
| `.github/workflows/release.yml` | Tag `vX.Y.Z` → `VERSION=X.Y.Z`<br/>`GIT_COMMIT=${GITHUB_SHA::7}`<br/>`BUILD_TIME=$(date -u ...)` | `docker` Job 通过 `build-args` 传入 `VERSION` / `GIT_COMMIT` / `BUILD_TIME`，同时推送 Slim 与 `:vX.Y.Z-allinone` | `release` Job 传入相同 ldflags，生成 `agent-manifest.json` 并纳入 `SHA256SUMS` + `SHA256SUMS.sig` | 正式发版全链路单一版本号真相源 |

#### CLI 标志增强

- `apis-server` 新增：`-version`（输出人类可读单行版本信息后 exit 0）、`-version-json`（输出 `buildinfo.Info` JSON 后 exit 0）。
- `apis-agent` 新增：`-version`、`-version-json`（**供自更新替换前预检精确校验 `version`/`os`/`arch`**）、`-check-config`（加载并完整校验 `-config` 及 TLS/SPKI/Ed25519/Relay 配置后直接 exit 0，不建网连也不监听端口，**供自更新前验证配置兼容性**）。

### 3.2 版本信息 API 与未登录安全边界

#### 安全边界铁律（防未认证信息泄露）

- **`GET /api/v1/health`**（`internal/server/api/auth.go:710, 745`）：**严禁新增任何版本、Commit、Go 版本或操作系统字段**，保持极简 `{"status":"ok"}`，供容器健康检查与外网存活探针使用，避免向未认证扫描器暴露版本指纹。
- **`GET /api/v1/auth/status`**（`internal/server/api/auth.go:711, 749`）：保持 `{initialized, authenticated, username}`；未登录登录页仅展示品牌 `APIS` 而不渲染具体版本号。

#### 新增已认证接口：`GET /api/v1/system/version`

挂载于 `/api/v1/` 前缀下，严格受 `AuthMiddleware`（Admin JWT/Cookie）保护：

```json
{
  "server": {
    "version": "1.2.0",
    "git_commit": "a1b2c3d",
    "dirty": false,
    "build_time": "2026-12-15T10:00:00Z",
    "go_version": "go1.26.0",
    "os": "linux",
    "arch": "amd64",
    "channel": "stable",
    "started_at": "2026-12-15T10:05:00Z",
    "uptime_sec": 3600
  },
  "agent_releases": {
    "ready": true,
    "target_version": "1.2.0",
    "source": "local",
    "signed": true,
    "signature_verified": true,
    "online_sync_enabled": true,
    "release_pubkey_fingerprint": "sha256:9f86d081...",
    "scanned_at": "2026-12-15T11:00:00Z",
    "assets": [
      {
        "os": "linux",
        "arch": "amd64",
        "version": "1.2.0",
        "filename": "apis-agent-linux-amd64",
        "size_bytes": 12320768,
        "sha256": "e3b0c442...",
        "signed": true,
        "source_dir": "/data/downloads"
      },
      {
        "os": "linux",
        "arch": "arm64",
        "version": "1.2.0",
        "filename": "apis-agent-linux-arm64",
        "size_bytes": 11356160,
        "sha256": "8f434346...",
        "signed": true,
        "source_dir": "/data/downloads"
      }
    ],
    "missing_arches": [],
    "warnings": []
  },
  "fleet_summary": {
    "total": 8,
    "up_to_date": 4,
    "upgradable": 2,
    "ahead": 0,
    "legacy_manual": 1,
    "unsupported": 1,
    "unknown": 0,
    "upgrading": 0
  }
}
```

- 当本地目录扫描到**未带离线发布签名的自编译包**（无 `SHA256SUMS.sig`，即 `signed: false`）时，`agent_releases.signed = false`、`signature_verified = false`，并在 `warnings` 中包含结构化告警（`code: "unsigned_release_bundle"`, `message: "当前托管包未带离线发布签名（SHA256SUMS.sig），仅本地配置 verify_release_signature=server_only 的节点可执行远程升级"`），供 Web UI 醒目展示并按节点签名策略精准门控。
- 同步提供 **`POST /api/v1/system/agent-releases/rescan`**（管理员鉴权 + 反代感知同源校验），立即重新扫描 `[APIS_DOWNLOADS_DIR, /app/downloads]` 目录并返回最新 `agent_releases` 对象，支持宿主机热放入新二进制而无需重启 `apis-server` 容器。

### 3.3 版本比对语义规则（`VersionComparison`）

服务端与前端共用一致的确定性比对规则（以**中央端当前可托管的对应架构 `target_version`** 为主基准；若当前无托管包，则以 `server.version` 作为视觉参考基线并标明“未托管升级包”）：

| 状态枚举（`version_status`） | 判定条件 | 默认升级按钮行为 | 语义色系（严格对齐 `semantics.ts`） |
| :--- | :--- | :--- | :--- |
| `up_to_date` | `SemVer(node) == SemVer(target)`（均非 `dev`） | 禁用（显示“已是最新”） | 绿色（Emerald） |
| `upgradable` | `SemVer(node) < SemVer(target)`、目标架构有可用包、节点支持自更新且签名策略兼容（`asset.signed == true` 或节点 `verify_release_sig == "server_only"`） | 启用「升级至 vX.Y.Z」 | 蓝色（Blue） / 可升级高亮 |
| `unsigned_blocked` | `SemVer(node) < SemVer(target)`、目标架构有可用包且节点支持自更新，但本地托管包**无离线发布签名**且节点运行在默认 `strict` 模式 | 禁用远程升级；提示「当前包未带离线发布签名，仅 `server_only` 节点可用；请改用官方签名发布包或切换节点本地策略」 | 琥珀橙（Amber） |
| `ahead` | `SemVer(node) > SemVer(target)` | 列表禁用；仅当节点上报本地 `allow_downgrade=true` 时在抽屉高级区允许二次确认降级 | 中性蓝灰（Slate-Blue） |
| `legacy_manual` | 节点未上报 `self_update_v1` 能力（历史旧版 Agent） | 禁用远程升级；展示「手动升级指引」入口（`--upgrade-only`） | 琥珀橙（Amber） |
| `self_update_disabled` | 节点显式禁用自更新、只读 `/usr`（`ProtectSystem=full`）、状态目录不可写、容器环境或无服务管理器 | 禁用远程升级；悬停/抽屉展示具体原因与手动 `--upgrade-only` 命令 | 灰（Slate） |
| `asset_missing` | 节点版本低于服务端，但中央端未托管该节点 `os/arch` 的有效二进制 | 禁用远程升级；提示放入对应架构二进制到 `/data/downloads` 或执行同步 | 琥珀橙（Amber） |
| `dev_or_unknown` | 节点版本为空/`"dev"` 或目标为 `"dev"` | 仅当显式勾选允许覆盖开发版（且签名策略兼容）时在抽屉高级区允许 | 灰（Slate） |

---

## 4. 专题 B：Agent 升级包来源与分发架构

### 4.1 首要基础能力：中央端本地/内置目录托管（Air-Gapped & Relay First）

严格面向个人开发者与隔离内网运维场景，中央端本地目录托管作为 **Phase 1 基础链路**，完全兼容现有 `docker-compose.yml`（`./data:/data`）与 `Dockerfile`（`/app/downloads`）：

#### 1. 标准化发布资产包结构

在 `APIS_DOWNLOADS_DIR`（默认 `/data/downloads`）与容器内置回退目录 `/app/downloads` 中，支持如下白名单文件集合（扩展 `cmd/server/main.go:55-61` 的 `allowedDownloadAssets`，仅新增 `agent-manifest.json`）：

```text
/data/downloads/
├── apis-agent-linux-amd64     # CGO_ENABLED=0 静态 ELF
├── apis-agent-linux-arm64     # CGO_ENABLED=0 静态 ELF
├── agent-manifest.json        # 新增：版本与架构元数据索引（纳入 SHA256SUMS 校验与签名！）
├── SHA256SUMS                 # 所有二进制 + agent-manifest.json + install-agent.sh 的 SHA-256
└── SHA256SUMS.sig             # 官方发版必备：维护者离线 Ed25519 私钥对 SHA256SUMS 的 Base64 签名
```

`agent-manifest.json` 结构示例（文件体量硬上限 `<= 8 KiB`）：

```json
{
  "schema_version": 1,
  "version": "1.2.0",
  "git_commit": "a1b2c3d",
  "build_time": "2026-12-15T10:00:00Z",
  "assets": [
    {
      "os": "linux",
      "arch": "amd64",
      "filename": "apis-agent-linux-amd64",
      "size_bytes": 12320768,
      "sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
    },
    {
      "os": "linux",
      "arch": "arm64",
      "filename": "apis-agent-linux-arm64",
      "size_bytes": 11356160,
      "sha256": "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"
    }
  ]
}
```

#### 2. `ReleaseCatalog` 扫描、一致性校验与跨架构版本提取

`internal/server/releases/catalog.go` 在服务启动与调用 `Rescan()` 时执行严格扫描流水线（**永不在服务端 `exec` 任何下载目录中的二进制文件**，防止跨架构无法执行或潜在恶意文件执行）：

1. **目录优先级（严格隔离，避免混拼）**：优先检测 `APIS_DOWNLOADS_DIR`（`/data/downloads`），仅当主目录为空或无任何有效 Agent 二进制时才整体回退到 `/app/downloads`（**禁止从 `/data/downloads` 读 `SHA256SUMS` 却从 `/app/downloads` 读二进制**，防止跨版本混配）。
2. **强制路径安全与体量上限**：对目录内每个白名单文件使用 `os.Lstat` 校验必须为普通文件（拒绝符号链接穿越与目录）；二进制体积 `0 < size <= 64 MiB`，`agent-manifest.json <= 8 KiB`，`SHA256SUMS <= 16 KiB`。
3. **强制 `SHA256SUMS` 存在且哈希吻合**：
   - 解析 `SHA256SUMS`，对每个存在的 `apis-agent-linux-{amd64,arm64}` 流式计算真实 SHA-256 并与 `SHA256SUMS` 逐字节核对；不匹配则将对应资产标为不可用并输出清晰 `warnings`，**拒绝用于远程升级**。
4. **验证 `SHA256SUMS.sig`（若存在）**：
   - 使用 `buildinfo.ReleaseSigningPublicKey`（或环境变量 `APIS_RELEASE_SIGNING_PUBLIC_KEY` 指定的企业自定义公钥）通过标准库 `crypto/ed25519` 验证 `SHA256SUMS.sig`；
   - **若存在 `.sig` 文件但验签失败**：直接 Fail-Closed 将整目录标为非法并阻断全部远程升级！
   - **若不存在 `.sig` 文件（本地/自编译包）**：将 `signed = false`、`signature_verified = false`，并附加明确提示「未带离线发布签名，仅 `server_only` 节点可用」；对 `strict` 节点在发起升级时前置拦截返回 `400`（`code: "unsigned_release_for_strict_node"`）。
5. **版本解析优先级**：
   - 优先读取 `agent-manifest.json`（若 `SHA256SUMS` 包含 `agent-manifest.json`，必须先验其哈希一致，且核验每个资产的 `size_bytes`/`sha256` 与磁盘及 `SHA256SUMS` 严格吻合！）；
   - 兼容存量仅放了二进制 + `SHA256SUMS` 而无 `agent-manifest.json` 的目录：使用 Go 标准库 `debug/buildinfo.ReadFile(binPath)`（纯 Go 解析 ELF `.go.buildinfo` 节，完全支持在 amd64 容器上解析 arm64 ELF，零执行风险）提取 `-ldflags` 中的 `buildinfo.Version` / `main.defaultAgentVersion`（注意无 `agent-manifest.json` 时不能满足 `strict` 离线版本闭环，自动标为 `signed = false` 仅 `server_only` 可用）；若仍无法提取版本，则标记 `version_unknown` 并拒绝自动远程升级。

#### 3. Docker 镜像双变体发布策略（已定稿 DP-4）

- **默认 Slim 镜像（`< 30 MB`）不变**：保持 `.agents/skills/docker-release-build/SKILL.md` 的 `< 30 MB` 体积验收红线不变（`INCLUDE_AGENTS=false`），推送 `ghcr.io/<repo>:vX.Y.Z` 与 `:latest`。
- **新增官方 All-in-One 镜像标签**：在 `.github/workflows/release.yml` 中，由于 `release` Job 已完成双架构静态 Agent 编译、`agent-manifest.json` 生成与 `SHA256SUMS.sig` 离线签名，`docker` Job 通过 Actions Artifact 接收 `dist/release/` 已签名资产，在构建 Slim 镜像之外同步构建推送 **`ghcr.io/<repo>:vX.Y.Z-allinone`**（`PREBUILT_DOWNLOADS_DIR=...` 直接 COPY 已签名全套产物至 `/app/downloads`）。纯离线/内网用户拉取 `:allinone` 镜像即可开箱即用，且完整保留维护者离线 Ed25519 签名！

### 4.2 扩展能力规划：Phase 4 中央端手动同步 GitHub Releases（已定稿 DP-4）

1. **Phase 4 纳入：管理员手动触发中央端在线同步并缓存至 `/data/downloads`**
   - **定位**：为使用默认 Slim 镜像且中央端可联网/配置了系统代理的个人开发者提供一键拉取当前对应版本（或指定发布 Tag）Agent 升级包的能力，无需 SSH 登录中央端宿主机手动下载拷贝。目标节点依然 **100% 仅从中央端拉取**，不要求目标节点联网。
   - **强制安全约束**：
     - 仅允许管理员通过 `POST /api/v1/system/agent-releases/sync` 手动触发，**绝不后台静默自动外联**；提供环境变量 `APIS_DISABLE_ONLINE_RELEASE_SYNC=true` 完全关闭该功能；
     - 全部出站请求走 `internal/server/ai/netguard` 复用防 SSRF 传输池（强制 HTTPS、Layer 1 IMDS/私网硬阻断、尊重 `HTTPS_PROXY`/`NO_PROXY`），并叠加**严格域名白名单**（仅放行 `api.github.com`、`github.com`、`objects.githubusercontent.com`、`release-assets.githubusercontent.com`，每跳重定向均重新核验白名单与 `netguard`）；
     - 全部文件先下载至 `/data/downloads/.sync-tmp-<rand>`，**强制使用内置官方 Ed25519 公钥验证 `SHA256SUMS.sig`** → 校 `agent-manifest.json` 与双架构二进制全部 SHA-256 及体量上限 → 全部通过后原子替换正式文件并触发 `ReleaseCatalog.Rescan()`；任一步失败整体回滚并清理临时目录。
2. **vNext 保留（非本期范围）**：Web UI 手动上传离线升级包（`.tar.gz` / 单二进制）因涉及大文件上传突破 Nginx 默认 `client_max_body_size 8m` 与复杂解压防护，留待 vNext 按需评估。

### 4.3 全拓扑统一安全下载通道、超时控制与 TOCTOU 防护

严禁任何节点通过公网直连 GitHub 或跟随 `GET /downloads/` 的 `302 Found` 重定向。所有被管节点统一通过中央端认证下载端点拉取二进制：

- **下载端点**：`GET /api/v1/agent/upgrades/{upgradeId}/binary`（严格零 Query String）。
- **认证机制**：复用 `internal/server/hub/longpoll.go:136-202` 的 `Hub.authenticateHTTPRequest(r, nil)`（强制校验 `X-APIS-Node-ID`、`X-APIS-Timestamp`、`X-APIS-Nonce`、`X-APIS-Signature` + ±5m 时钟窗 + Nonce 防重放）。
- **授权、状态与 TOCTOU 资产一致性校验**：
  1. 查询 `upgradeId` 对应的升级任务，严格校验 `task.NodeID == authCtx.node.ID`（防跨节点 IDOR 下载，不匹配返回 `404`）；
  2. 校验任务状态处于 `dispatched` 或 `downloading`（若已 `canceling`/`canceled`/终态返回 `409 Conflict`）且 `now <= task.ExpiresAt`；
  3. **TOCTOU 资产变更契约**：从 `ReleaseCatalog` 定位目标 `(task.TargetOS, task.TargetArch)` 物理文件并核验其当前真实哈希严格等于 `task.TargetSHA256`（通过打开固定文件描述符 `fd` 后基于 `Stat` + 目录快照校验，若文件已替换、哈希不等于 `task.TargetSHA256` 或已被删除），**立即拒绝传输并返回 `409 Conflict`**：
     ```json
     {
       "error": "release asset changed on disk since upgrade was dispatched",
       "code": "asset_changed"
     }
     ```
     Agent 收到 HTTP `409`（`asset_changed`）后**不重试**，立即清理临时文件并上报 `UPGRADE_STATUS(stage="failed", error_code="asset_changed")`，防止在无效资产上浪费重传或引发无意义的哈希错误。
- **服务端写超时显式放宽（核查 `cmd/server/main.go:342-347`）**：
  - 核查 `cmd/server/main.go:342-347` 确认当前 `http.Server` 仅设置 `ReadHeaderTimeout: 10s` 与 `IdleTimeout: 120s`（未设置全局 `WriteTimeout` 以免截断 SSE 与 LongPoll）。
  - 为防止未来外层引入 `WriteTimeout` 截断大二进制流、同时防范 slow-loris 长期占满连接，本下载 Handler 在写出响应体前显式调用：
    ```go
    rc := http.NewResponseController(w)
    _ = rc.SetWriteDeadline(time.Now().Add(180 * time.Second))
    ```
  - 设置响应头：`Content-Type: application/octet-stream`、`Content-Length: <task.FileSize>`、`X-Content-Type-Options: nosniff`、`Cache-Control: no-store`，使用 `io.CopyN` 精确输出 `task.FileSize` 字节。
- **Agent 侧下载传输复用与弱网抖动重试**：
  - Agent 严格复用 `client.lpHTTPClient` 的底层 `baseTransport`（**自动继承 `RelayViaAddr` 隧道拨号 + `ServerName` SNI + 隔离私有 CA + SPKI Pinning + 显式 `ProxyURL` + 禁隐式环境变量代理 + 禁全部 `3xx` 重定向**），单次下载上下文超时 `120s`（且不超过 `req.ExpiresAt` 剩余时间）。
  - **可恢复网络错误有限退避重试**：`updater/downloader.go` 仅对可恢复传输错误（临时 TCP 断连/重置、`io.ErrUnexpectedEOF`、单次请求超时、HTTP `502`/`503`/`504`）在当前任务未取消且未过期的前提下，执行**最多 2 次退避重试**（退避 `2s` → `5s`，每次重试重新签发新 `Nonce` + `Timestamp` + HMAC 请求头并截断重写 `.tmp`）；遇到任意确定性错误（HTTP `401`/`403`/`404`/`409 asset_changed`、3xx 重定向阻断、字节数超限、SHA-256 校验失败）**立即中止不重试**。
- **三种接入拓扑穿透保障**：直连节点、HTTP/SOCKS5 代理节点、**单跳 L4 盲转 Relay 隔离内网节点** 100% 共享该签名 HTTPS 流式下载端点，无需目标节点访问公网，且 `internal/agent/relay/` 零改动！

---

## 5. 专题 C：零信任安全模型（高危红线专项审查）

远程自更新本质上是**远程替换宿主机持久化可执行二进制**，危害等级高于单次 `EXEC_REQ`（后者受本地 L3 AST 护栏约束且不篡改 Agent 自身）。本方案沿用并强化 APIS 零信任红队基线，建立六层纵深防线。

### 5.1 威胁模型与缓解措施对照表

| 威胁编号 | 攻击面 / 威胁场景 | 潜在危害 | 纵深缓解措施 |
| :--- | :--- | :--- | :--- |
| **T-01** | **非授权/伪造中心端或失陷反代下发恶意升级指令** | 攻击者推送恶意木马 Agent 永久接管节点。 | `UPGRADE_REQ` 强制绑定独立域分离前缀 `apis-upgrade-v1` 的中央端 Ed25519 签名（本地钉扎 1..2 公钥验签）+ ±120s 时间窗 + 有界 `(upgrade_id, nonce)` 去重缓存；反代无法伪造私钥签名。 |
| **T-02** | **中央端服务器失陷（`.server-signing.key` 泄露）后推送木马或谎报版本号绕过检查** | 攻击者用窃取的中央端私钥签发合法 `UPGRADE_REQ` 植入后门，或将含 CVE 的旧版官方包谎报成高版本号绕过下载前防降级检查。 | **默认 `strict` 双层信任锚 + 下载前离线版本闭环（已定稿 DP-1）**：Agent 在发起任何下载之前，先用内置维护者离线 Ed25519 发布公钥验签 `SHA256SUMS.sig` → 校 `agent-manifest.json` 哈希 → 校 manifest 内 `version`/`os`/`arch`/`size_bytes`/`sha256` 与 `SHA256SUMS` 和 `UPGRADE_REQ` 全一致。即使中央端完全失陷，攻击者既无法伪造木马，也无法谎报版本号。 |
| **T-03** | **任意 URL 注入 / SSRF / 3xx 跨站重定向劫持下载** | 诱导 Agent 连接外部恶意站点或内网敏感服务下载二进制，或泄露认证头。 | `UPGRADE_REQ` 严禁传递完整 URL，仅接收白名单相对路径 `/api/v1/agent/upgrades/<id>/binary`；Agent 强制拼接本地 `config.yaml` 绑定的可信 Origin；复用 `dialer.go` 阻断全部 `3xx` 重定向（`ErrRedirectBlocked`）与隐式系统代理。 |
| **T-04** | **版本降级攻击（Rollback-to-Vulnerable）** | 攻击者重放历史旧版官方已签名合法二进制（存在已知 CVE），削弱 Agent 防护。 | ① `UPGRADE_REQ` 签名绑定 `expires_at`（最长 15 分钟）与单次 `nonce`，禁止重放；② **双端默认禁止降级（已定稿 DP-3）**：Agent 本地基于离线验签后的可信 `version` 与当前编译期版本做 SemVer 比对，仅当节点本地 `upgrade.allow_downgrade: true` **且** 中央端签名载荷显式 `allow_downgrade=1` 时方允许降级。 |
| **T-05** | **超大响应体 OOM / 磁盘写满 / 恶意超大载荷 DoS** | 恶意载荷耗尽低配 VPS 内存或撑爆 `/` 分区导致宿主机故障。 | `release_manifest_text <= 8 KiB`、`release_sums_text <= 16 KiB` 硬上限；下载前 `Statfs` 预检要求 `binDir` 空闲磁盘 `>= 3 * file_size + 16 MiB`；下载强制 `MaxUpgradeBinaryBytes = 64 MiB` 与 `io.LimitReader(body, req.FileSize + 1)` 流式落盘，内存占用恒定 O(32 KiB)。 |
| **T-06** | **低权限/加固/容器节点误升级或提权越界** | 破坏非 root `ProtectSystem=full` 沙箱，或导致容器 PID 1 意外退出死机。 | 严守非 root `ProtectSystem=full` 沙箱红线（已定稿 DP-5）；Agent 启动期实测探测 `binDir` 与 `stateDir` 可写性及容器/systemd 形态；支持 CLI `--disable-self-update` / `config.yaml` / 单向禁用环境变量 `APIS_DISABLE_SELF_UPDATE=true`；中央端无权远程覆盖 Agent 本地策略。 |
| **T-07** | **Web 端 CSRF / 越权触发升级与无痕操作** | 诱导管理员浏览器跨站发起静默升级或降级。 | 接口严格位于 `/api/v1/` 管理员鉴权下；Cookie 认证变更请求强制 `Content-Type: application/json` + 反代感知同源校验（兼容 Nginx / Caddy / Cloudflare Tunnel）；全生命周期操作人/来源 IP/目标哈希写入 `agent_upgrades` 审计持久化表。 |

### 5.2 指令签名、防重放与下载前离线版本闭环（扩展 `internal/protocol/exec_sign.go`）

在 `internal/protocol/exec_sign.go` 中新增严格域隔离常量与签验函数（纯 Go 标准库 `crypto/ed25519`）：

```go
const (
    DomainUpgradeReqV1    = "apis-upgrade-v1"
    DomainUpgradeCancelV1 = "apis-upgrade-cancel-v1"

    MaxReleaseManifestBytes = 8 * 1024  // 8 KiB hard cap for agent-manifest.json
    MaxReleaseSumsBytes     = 16 * 1024 // 16 KiB hard cap for SHA256SUMS
)
```

- **`UPGRADE_REQ` 规范化签名输入**：
  ```text
  "apis-upgrade-v1|" + node_id + "|" + upgrade_id + "|" + issued_at + "|" + expires_at + "|" + nonce + "|" + target_version + "|" + target_os + "|" + target_arch + "|" + sha256 + "|" + file_size + "|" + download_path + "|" + allow_downgrade + "|" + release_manifest_sha256 + "|" + release_sums_sha256 + "|" + release_sig_b64
  ```
  - 所有字符串字段须通过 `ValidateCanonicalField`（非空且不含 `|`、`\r`、`\n`）；
  - `sha256` 必须为 64 位小写 hex；`file_size` 必须满足 `0 < file_size <= 64*1024*1024`；
  - `download_path` 必须严格等于 `"/api/v1/agent/upgrades/" + upgrade_id + "/binary"`（由 Agent 端本地二次构造校验，杜绝任何路径穿越或编码绕过）；
  - `allow_downgrade` 规范化为 `"0"` 或 `"1"`；
  - `release_manifest_sha256` 为 `hex(SHA256(release_manifest_text))`（无 manifest 时为空串 `""`），`release_sums_sha256` 为 `hex(SHA256(release_sums_text))`（无 sums 时为空串 `""`），`release_sig_b64` 为 `SHA256SUMS.sig` Base64 原文（无签名时为空串 `""`）。
- **`UPGRADE_CANCEL` 规范化签名输入**：
  ```text
  "apis-upgrade-cancel-v1|" + node_id + "|" + upgrade_id + "|" + issued_at + "|" + nonce
  ```
- **Agent 收到 `UPGRADE_REQ` 后的下载前 6 步强制校验流水线（任一失败直接拒收，0 字节网络下载）**：
  1. 检查本地是否禁用自更新或探针不可升级；
  2. 校验 `len(ReleaseManifestText) <= 8 KiB`、`len(ReleaseSumsText) <= 16 KiB` 且不含 NUL 字节；
  3. 验证中央端 Ed25519 `ServerSig`（对照本地钉扎的 1..2 个 `server_public_key`）；
  4. 校验 `IssuedAt` 在 ±120s 内、`IssuedAt < ExpiresAt <= IssuedAt + 15m`、`Now <= ExpiresAt`，并在有界防重放缓存（前缀 `"upgrade:" + upgrade_id`，4096 上限 fail-closed）中核验并记录 `(upgrade_id, nonce)`；
  5. 校验 `TargetOS == runtime.GOOS`、`TargetArch == runtime.GOARCH`、`DownloadPath == "/api/v1/agent/upgrades/" + UpgradeID + "/binary"`；
  6. **下载前离线版本绑定闭环（`verify_release_signature == "strict"` 默认必选）**：
     - 要求 `ReleaseSumsText`、`ReleaseSumsSigB64`、`ReleaseManifestText` 均非空；
     - 用本地离线发布 Ed25519 公钥验证 `ReleaseSumsSigB64` 对 `ReleaseSumsText` 的签名；
     - 在 `ReleaseSumsText` 中查找 `agent-manifest.json` 的期望哈希，并与 `SHA256(ReleaseManifestText)` 恒定时间比对；
     - 解析 `ReleaseManifestText` JSON（校验 `schema_version == 1`），核验 `manifest.version == req.TargetVersion`；查找匹配 `(req.TargetOS, req.TargetArch)` 的资产条目，核验 `asset.filename == "apis-agent-" + req.TargetOS + "-" + req.TargetArch`、`asset.size_bytes == req.FileSize`、`asset.sha256 == req.SHA256`；
     - 同时核验 `ReleaseSumsText` 中 `asset.filename` 对应的哈希亦等于 `req.SHA256`；
  7. **防降级校验**：基于经步骤 6 绑定确认的可信 `TargetVersion` 与当前编译期 `buildinfo.Current().Version` 执行 SemVer 比对；若为降级且 `!(localAllowDowngrade && req.AllowDowngrade)`，立即拒绝并回报 `failed(code="downgrade_forbidden")`。

### 5.3 Agent 本地升级策略配置（已定稿 DP-1 & DP-3）

Agent `config.yaml` 新增 `upgrade:` 配置节（全部可选，保持最小 YAML 解析器零第三方依赖）：

```yaml
upgrade:
  enabled: true                         # false 时完全拒绝所有远程升级指令
  verify_release_signature: "strict"    # 默认 "strict"（强验离线发布公钥闭环）；私有自编译可显式设为 "server_only"
  release_public_key: ""                # 可选覆盖内置官方 Ed25519 发布公钥（供企业私有构建自签）
  allow_downgrade: false                # 默认 false（双端禁止降级；须本地显式 true 且中央端二次确认方允许降级）
  state_dir: ""                         # 可选覆盖升级状态文件目录（默认与 config.yaml 同目录，如 /etc/apis-agent）
```

> **零信任原则**：上述字段**仅由被管节点本地配置文件或 CLI 标志决定**，中央端不可通过任何协议消息远程放宽；环境变量 `APIS_DISABLE_SELF_UPDATE=true` 仅允许单向收紧（强制禁用升级），绝不能覆写开启。

### 5.4 Agent 端双目录与运行形态探针（已定稿 DP-5）

Agent 启动时运行 `updater.ProbeEnvironment(cfg, effectiveConfigPath)` 并通过 `AgentMeta.SelfUpdate` 上报精准状态：

| 探测顺序 | 检测条件 | `Supported` | `Reason` 错误码 | 前端解释与引导 |
| :---: | :--- | :---: | :--- | :--- |
| 1 | CLI `--disable-self-update` 或 `upgrade.enabled: false` 或 `APIS_DISABLE_SELF_UPDATE=true` | `false` | `disabled_by_config` | 节点已在本地显式关闭远程自更新 |
| 2 | `runtime.GOOS != "linux"` | `false` | `unsupported_os` | 当前仅支持 Linux 节点远程自更新 |
| 3 | 检测到容器环境（`/.dockerenv`、`/run/.containerenv`、`/proc/1/cgroup` 含容器特征或 `PID == 1` 且无 systemd） | `false` | `container_environment` | 容器化节点请通过更新容器镜像升级 |
| 4 | 未检测到 systemd 托管环境（无 `INVOCATION_ID` 或 `/run/systemd/system` 不存在） | `false` | `no_service_manager` | 节点非 systemd 托管，避免退出后无法自动拉起 |
| 5 | `binDir`（`filepath.Dir(EvalSymlinks(os.Executable()))`）实测创建/删除隐藏探针文件失败（如 `EACCES` / `EROFS`） | `false` | `binary_dir_not_writable` | 二进制目录不可写（例如非 root `--user` 模式启用了 `ProtectSystem=full`），请使用 `--upgrade-only` 手动升级 |
| 6 | `stateDir`（默认 `filepath.Dir(effectiveConfigPath)`，或 `upgrade.state_dir`）实测创建/删除隐藏探针文件失败 | `false` | `state_dir_not_writable` | Agent 状态/配置目录不可写，无法持久化防变砖回滚状态 |
| 7 | 全部通过 | `true` | `""` | 支持中央端一键远程升级 |

### 5.5 Web 端反代感知同源 CSRF 防护（兼容 Nginx / Caddy / Cloudflare Tunnel）

针对 Cookie 认证（`apis_token`，`SameSite=Lax`）下的高危变更端点（发起单节点/批量升级、取消升级、重新扫描、在线同步），复用 `internal/server/api/settings.go:1898` 的 `isSameOriginBaseURL` 与 `internal/server/api/auth.go:582` 的 `authManager.trustProxy` / `isTrustedProxy(peerAddr)` 机制，在 `internal/server/api/auth.go` 新增通用辅助 `verifySameOriginMutation(r *http.Request) error`：

1. **Bearer Token 请求豁免 Cookie-CSRF**：若请求携带 `Authorization: Bearer ...`（CLI/自动化调用），跳过 Cookie-CSRF 校验，但仍强制校验 `Content-Type` 媒体类型为 `application/json`（`mime.ParseMediaType`）。
2. **Cookie 认证变更请求强制门控**：
   - 必须具备 `Content-Type: application/json`（直接阻断 HTML `<form>` 简单请求 CSRF）；
   - 若请求头含 `Sec-Fetch-Site`：仅放行 `same-origin` 或 `none`，遇到 `cross-site` / `same-site` 直接返回 `403 Forbidden`；
   - 提取 `Origin` 请求头（若缺失且无 `Sec-Fetch-Site: same-origin` 则回退提取 `Referer` 的 origin；两者皆缺则拒绝返回 `403`），使用 `isSameOriginBaseURL(reqOrigin, candidate)` 与服务端合法候选 Origin 集合比对：
     - **候选 Scheme 推导**：`r.TLS != nil` 时为 `https`；否则若 `a.trustProxy && a.isTrustedProxy(peerAddr)`（反代/Cloudflare Tunnel 位于受信任内网/回环 CIDR），取 `X-Forwarded-Proto` 首个合法值（`https`/`http`），若无该头则按 `a.cookieSecure` 推导（`true -> https`，`false -> http`）；直连非受信任 peer 时固定为 `http`（严禁信任未认证外部客户端伪造的 `X-Forwarded-*`！）。
     - **候选 Host 集合**：始终包含规范化的 `r.Host`（Nginx `proxy_set_header Host $host`、Caddy 与 Cloudflare Tunnel 均透传外网域名）；当 `a.trustProxy && a.isTrustedProxy(peerAddr)` 且 `X-Forwarded-Host` 非空时，同步提取首个合法 `host[:port]` 加入候选集合。
   - 任一合法候选通过 `isSameOriginBaseURL` 匹配即放行，否则返回 `403 Forbidden`（`code: "cross_origin_forbidden"`）并记告警日志。

---

## 6. 专题 D：Agent 原子替换、重启拉起与防失联自愈

### 6.1 运行中任务冲突与排空策略

在 `internal/agent/executor/executor.go` 增加轻量门控（实施前按 `AGENTS.md` 第 6 节先提交高危模块 Implementation Plan 评审）：

- 新增 `Executor.BeginUpgradeDrain(ctx context.Context, policy string, timeout time.Duration) error` 与 `Executor.AbortUpgradeDrain()`：
  1. 在 `e.mu.Lock()` 下检查 `len(e.tasks)`：
     - 当 `policy == "reject"`（默认）且 `len(e.tasks) > 0`：立即返回 `ErrExecutorBusy`（附当前活跃任务数），不修改状态，升级安全中止并回报 `failed(code="node_busy")`。
     - 当 `policy == "drain"`：置位 `e.upgradeDraining = true`（此后新到达的 `EXEC_REQ` 在进入 `e.tasks` 前立即返回 `ExecStatusError: "executor: node is draining for upgrade"`），快照当前所有活跃 `task.doneCh`，释放 `e.mu` 后等待全部 `doneCh` 关闭或 `timeout`（默认 120s）超时。
     - 若排空超时仍有任务未完成：自动调用 `AbortUpgradeDrain()` 清除 `upgradeDraining` 标志恢复正常接收任务，升级安全中止并回报 `failed(code="drain_timeout")`，**绝不强杀执行中的运维命令**。
  2. 下载与预检阶段（`downloading`、`verifying`）**不冻结 `Executor`**，仅在即将执行原子替换（`applying`）前获取排空门控，将不可执行窗口压缩至最低。

### 6.2 Linux 原子替换流水线（根治 `ETXTBSY` 与跨分区失败）

```mermaid
flowchart TD
    S1["1. 解析真实路径与目录\nos.Executable() -> EvalSymlinks()\n获取 binDir, origMode, origUid/Gid\n确认 stateDir (默认 config.yaml 同目录)"]
    S2["2. 同分区磁盘预检\nsyscall.Statfs(binDir)\n要求可用空间 >= 3*FileSize + 16MiB"]
    S3["3. 同目录流式下载 (可恢复网络错误最多重试 2 次)\n创建 binDir/.apis-agent.upgrade.<id>.tmp (0700)\nLimitReader(FileSize+1) + TeeReader(SHA256)\n遇 HTTP 409 asset_changed 立即失败不重试"]
    S4["4. 完整性与格式校验\n恒定时间核验 SHA-256 == req.SHA256\n校验 ELF 魔数与目标架构机器头"]
    S5["5. 启动前双重预检 (旧进程仍在运行)\nA) tmp --version-json -> 匹配 target_version/os/arch\nB) tmp --check-config -config <cfg> -> 退出码 0"]
    S6["6. 排空冻结 Executor\nreject 模式遇忙拒绝 / drain 模式等待活跃任务结束"]
    S7["7. 备份与原子切换\nbinDir: os.Link(realPath, realPath+'.bak') (失败回退 copy+fsync)\nstateDir: 原子写 .apis-agent-upgrade-state.json + fsync\nbinDir: os.Rename(tmpPath, realPath) + dirFD.Sync()"]
    S8["8. 状态回报与优雅重启\n上报 UPGRADE_STATUS(restarting)\n关闭 Relay 与 WSS/LongPoll 连接\nos.Exit(0) 由 systemd Restart=always 拉起"]
    FAIL["清理 binDir/.tmp (绝不触碰原 realPath)\n解冻 Executor\n上报 UPGRADE_STATUS(failed, error_code)"]

    S1 --> S2 --> S3 --> S4 --> S5
    S5 -->|"任一失败"| FAIL
    S5 -->|"全部通过"| S6
    S6 -->|"遇忙/超时"| FAIL
    S6 -->|"已排空"| S7 --> S8
```

关键工程细节：
- **目录职责清晰分离**：`.tmp` 与 `.bak` 严格留在 `binDir`（保证同挂载点原子 `os.Rename` 零 `EXDEV` 与零 `ETXTBSY`），而状态文件 `.apis-agent-upgrade-state.json` 与 `.apis-agent-rollback-notice.json` 放在 `stateDir`（默认 `/etc/apis-agent/`，`0700` 权限），彻底不污染 `/usr/local/bin/`。
- **无空白期备份**：优先对原 `realPath` 执行 `os.Link(realPath, bakPath)`（仅增加旧 inode 硬链接计数，零数据拷贝、原路径瞬间不断档）；若底层文件系统不支持硬链接，回退至同目录写 `.bak.tmp` + `fsync` + `os.Rename` 至 `.bak`。
- **残留临时文件清理**：Agent 每次正常启动时自动清理 `binDir` 下超过 1 小时的残留 `.apis-agent.upgrade.*.tmp` 文件。

### 6.3 跨运行形态重启策略（已定稿 DP-2 & DP-5）

结合 `scripts/install-agent.sh:808-856` 的真实 Unit 定义（`Type=simple`、`Restart=always`、`RestartSec=5`、`KillMode=control-group`）：

| 重启方式 | 架构评审与选型结论 |
| :--- | :--- |
| **优雅退出（`os.Exit(0)`）依赖 systemd `Restart=always`** | **【最终采纳 — DP-2】** 无需 `systemctl` / root 提权；彻底释放全部 FD、内存、goroutine 与 Relay 监听端口，由 systemd 干净重建 cgroup/PID 并享受原生重启限频保护；固定停顿约 `RestartSec=5` 秒，完全在可接受范围内。 |
| **Linux `syscall.Exec`（`execve` 原地热替换）** | **【本期不采用，保留作未来非 systemd 扩展评估】** 虽可缩短重启停顿，但需严苛审计所有 FD/端口释放且偏离 systemd 原生生命周期管理语义。 |
| **调用 `systemctl restart apis-agent`** | **【明确否决】** 依赖硬编码服务名与提权，`KillMode=control-group` 下会与自身状态回报产生自杀竞态。 |

非 systemd 运行形态处理策略：
- **Docker / 容器环境**：启动探针识别为 `container_environment`，默认禁用远程自更新，引导更新容器镜像。
- **独立前台进程（无 systemd）**：启动探针识别为 `no_service_manager`，禁用远程自更新，避免退出后无人拉起导致失联。
- **非 root `--user`（`ProtectSystem=full`）**：维持沙箱红线不妥协（DP-5），启动探针识别为 `binary_dir_not_writable`，禁用远程自更新并引导使用 `install-agent.sh --upgrade-only`。

### 6.4 防变砖自愈与回滚机制（超时全链路对齐与防循环守卫）

1. **第一道防线（零停机预检，拦截 99% 风险）**：
   - 在触碰线上二进制之前，由**旧进程**以子进程形式实跑新二进制的 `--version-json` 与 `--check-config`（超时 `5s`，隔离环境），拦截损坏 ELF、错误架构、动态链接库缺失（防误编 CGO）、YAML 解析回归与 TLS/SPKI/Ed25519 配置不兼容。
2. **第二道防线（重启后启动期看门狗与自动回滚）**：
   - 旧进程在 `os.Rename` 前原子写入 `stateDir/.apis-agent-upgrade-state.json`（权限 `0600`）：
     ```json
     {
       "upgrade_id": "upg_01abc...",
       "from_version": "1.1.0",
       "target_version": "1.2.0",
       "bin_path": "/usr/local/bin/apis-agent",
       "bak_path": "/usr/local/bin/apis-agent.bak",
       "deadline_unix_ms": 1765794270000,
       "max_boot_attempts": 2,
       "boot_attempts": 0
     }
     ```
     其中关键参数严格对齐全链路时间预算：
     - **`deadline_unix_ms`**：`now + 150s`（总回滚硬截止窗口 150 秒）；
     - **`max_boot_attempts`**：`2`（最多允许新进程尝试启动 2 次）；
     - **单次启动健康确认看门狗窗**：**`80s`**（位于 `75s~90s` 区间，充分容纳 `RestartSec=5` + WSS 3 次建连失败退避并自动降级至 HTTPS LongPoll 完成首轮双向认证的时间！）；
     - **服务端验证总超时 `DefaultUpgradeVerifySec`**：**`210s`**（完整覆盖：`RestartSec(5s)` + 新进程最多 `150s` 窗口 + 回滚触发退出 + `RestartSec(5s)` + 旧进程重连上报与网络抖动缓冲 `~50s`，确保服务端绝不抢在自动回滚完成前误判 `timeout`！）。
   - **新进程启动期处理与防循环回滚守卫**：
     1. **防循环回滚守卫（强制最先执行）**：读取 `stateDir/.apis-agent-upgrade-state.json` 后，立即比对 **`buildinfo.Current().Version == state.FromVersion`**。若相等，说明当前运行的已是回滚前的旧版本（例如回滚已成功完成但状态文件清理前断电，或切换前异常退出），**严禁再次触发回滚**，直接删除状态文件并正常启动，彻底杜绝无限回滚循环！
     2. **启动计数与超期判定**：递增 `boot_attempts` 并原子回写；若 `boot_attempts > max_boot_attempts` 或 `now > deadline_unix_ms`，立即执行回滚！
     3. **80s 健康确认看门狗**：一旦在 `min(80s, deadline - now)` 内触发 `client.OnAuthSuccess`（证明新二进制完成 TLS/Relay + 双向挑战-响应认证），立即删除 `stateDir/.apis-agent-upgrade-state.json` 宣布自检通过（保留 `.bak` 一份供紧急手工恢复）。
     4. **执行自动回滚**：若初始化失败或 80s 内未能完成 `OnAuthSuccess`（且未收到合法签名的 `ERR_REVOKED`），校验 `bak_path` 存在且 `bak_path --version-json` 返回 `state.FromVersion` → 原子 `os.Rename(bakPath, binPath)` + `dir.Sync()` → 写入 `stateDir/.apis-agent-rollback-notice.json`（含 `upgrade_id`、`from_version`、`target_version`、`reason`）→ 删除 `upgrade-state.json` → `os.Exit(1)` 触发 systemd 拉起旧版二进制。旧版启动连回中央端时读取 `rollback-notice.json` 并随 `AgentMeta` 上报 `rolled_back_upgrade_id` 后删除通知文件，中央端即时收敛为 `rolled_back`！
3. **诚实的物理边界说明**：
   - 若新二进制通过了双预检，但在正式启动读取状态文件**之前**即触发内核级 `SIGSEGV`/`SIGILL` 崩溃（`KillMode=control-group` 不允许独立遗留外部 watchdog），或替换瞬间断电/磁盘损坏，或宿主机网络策略恰在此时阻断全部出站，则进程内自动回滚无法触达。
   - 中央端在 `restarting` 超过 **`210s`** 仍未见重连时将任务收敛为 `timeout`，并在 Web UI 明确给出手动回滚命令：
     ```bash
     sudo mv /usr/local/bin/apis-agent.bak /usr/local/bin/apis-agent && sudo systemctl restart apis-agent
     ```

### 6.5 Relay 中继节点升级专项保护

1. **单节点升级前联查下游状态**：升级任何 Relay 节点（`len(Hub.DownstreamNodes(id)) > 0`）前，检查其所有在线下游节点是否存在正在执行的命令（`h.nodeTasks[childID]` 非空）或活跃升级任务（`agent_upgrades` 非终态）；若存在，直接拦截并返回 `409 Conflict`（`code: "relay_downstream_busy"`，附阻塞的下游节点列表）。
2. **前端强风险确认**：单节点或批量升级包含 Relay 节点时，确认弹窗使用琥珀橙警戒区块明确列出受影响的下游节点名称与台数，要求勾选确认知晓下游将短暂进入 `relay_lost` 约 5~15 秒并自动恢复。
3. **批量升级两波次拓扑感知调度**：
   - **Wave 1（并发度 `max_concurrency`，默认 3）**：优先调度所有直连节点、代理节点及**通过 Relay 接入的下游叶子节点**；
   - **Wave 2（严格串行，并发度 = 1）**：仅当某个 Relay 对应的全部被选下游节点均进入终态且下游无活跃任务时，才逐台调度 Relay 节点升级，待上一台 Relay 完成重连收敛（或进入终态）后再启动下一台 Relay。

---

## 7. 专题 E：协议设计、状态机、数据库 Schema 与批量编排

### 7.1 `internal/protocol` 扩展草案（唯一真相源）

#### 1. 新增常量（`internal/protocol/constants.go`）

```go
const (
    TypeUpgradeReq    MessageType = "UPGRADE_REQ"
    TypeUpgradeCancel MessageType = "UPGRADE_CANCEL"
    TypeUpgradeStatus MessageType = "UPGRADE_STATUS"

    CapSelfUpdateV1 = "self_update_v1"

    MaxUpgradeBinaryBytes       = 64 * 1024 * 1024 // 64 MiB hard cap
    MaxReleaseManifestBytes     = 8 * 1024         // 8 KiB hard cap for agent-manifest.json
    MaxReleaseSumsBytes         = 16 * 1024        // 16 KiB hard cap for SHA256SUMS
    DefaultUpgradeExpireSec     = 900              // 15 minutes overall ticket validity
    DefaultUpgradeVerifySec     = 210              // 210s server post-restart verify timeout (aligned with 80s watchdog + 150s deadline + RestartSec)
    DefaultUpgradeDrainSec      = 120              // 2 minutes max drain wait
    DefaultUpgradeBootWatchSec  = 80               // 80s single-boot health confirmation window
    DefaultUpgradeStateDeadSec  = 150              // 150s total rollback deadline
    DefaultUpgradeMaxBootTries  = 2                // max boot attempts before auto-rollback
    DefaultUpgradeDownloadRetry = 2                // max transient network retries per upgrade
)

type UpgradeStage string

const (
    UpgradeStageDownloading UpgradeStage = "downloading"
    UpgradeStageVerifying   UpgradeStage = "verifying"
    UpgradeStageApplying    UpgradeStage = "applying"
    UpgradeStageRestarting  UpgradeStage = "restarting"
    UpgradeStageFailed      UpgradeStage = "failed"
    UpgradeStageCanceled    UpgradeStage = "canceled"
    UpgradeStageRolledBack  UpgradeStage = "rolled_back"
)
```

#### 2. 扩展 `AgentMeta` 与新增升级载荷（`internal/protocol/messages.go`）

```go
type SelfUpdateCapability struct {
    Supported        bool   `json:"supported"`
    Reason           string `json:"reason,omitempty"`       // disabled_by_config | binary_dir_not_writable | state_dir_not_writable | container_environment | no_service_manager | unsupported_os
    RuntimeMode      string `json:"runtime_mode,omitempty"` // systemd | container | standalone
    VerifyReleaseSig string `json:"verify_release_sig,omitempty"` // "strict" (default) | "server_only"
    AllowDowngrade   bool   `json:"allow_downgrade,omitempty"`
}

type AgentMeta struct {
    AgentVersion        string                `json:"agent_version"`
    GitCommit           string                `json:"git_commit,omitempty"`
    OS                  string                `json:"os,omitempty"`   // runtime.GOOS, e.g. "linux"
    OSInfo              string                `json:"os_info"`
    Arch                string                `json:"arch"`           // runtime.GOARCH, e.g. "amd64" | "arm64"
    InternalIP          string                `json:"internal_ip"`
    ConnectMode         ConnectMode           `json:"connect_mode"`
    ViaRelayNodeID      string                `json:"via_relay_node_id,omitempty"`
    RelayListenAddr     string                `json:"relay_listen_addr,omitempty"`
    Capabilities        []string              `json:"capabilities,omitempty"`
    SelfUpdate          *SelfUpdateCapability `json:"self_update,omitempty"`
    RolledBackUpgradeID string                `json:"rolled_back_upgrade_id,omitempty"`
    RolledBackReason    string                `json:"rolled_back_reason,omitempty"`
}

type UpgradeReqPayload struct {
    UpgradeID           string `json:"upgrade_id"`
    TargetVersion       string `json:"target_version"`
    TargetOS            string `json:"target_os"`
    TargetArch          string `json:"target_arch"`
    SHA256              string `json:"sha256"`
    FileSize            int64  `json:"file_size"`
    DownloadPath        string `json:"download_path"` // 仅相对路径 "/api/v1/agent/upgrades/{id}/binary"
    BusyPolicy          string `json:"busy_policy,omitempty"` // "reject" (default) | "drain"
    DrainTimeoutSec     int    `json:"drain_timeout_sec,omitempty"`
    AllowDowngrade      bool   `json:"allow_downgrade,omitempty"`
    ReleaseManifestText string `json:"release_manifest_text,omitempty"` // agent-manifest.json 原文 (<= 8 KiB)
    ReleaseSumsText     string `json:"release_sums_text,omitempty"`     // SHA256SUMS 原文 (<= 16 KiB)
    ReleaseSumsSigB64   string `json:"release_sums_sig_b64,omitempty"`  // SHA256SUMS.sig Base64
    IssuedAt            int64  `json:"issued_at"`
    ExpiresAt           int64  `json:"expires_at"`
    Nonce               string `json:"nonce"`
    ServerSig           string `json:"server_sig"`
}

type UpgradeCancelPayload struct {
    UpgradeID string `json:"upgrade_id"`
    IssuedAt  int64  `json:"issued_at"`
    Nonce     string `json:"nonce"`
    ServerSig string `json:"server_sig"`
}

type UpgradeStatusPayload struct {
    UpgradeID       string       `json:"upgrade_id"`
    Stage           UpgradeStage `json:"stage"`
    ProgressPct     int          `json:"progress_pct,omitempty"`
    BytesDownloaded int64        `json:"bytes_downloaded,omitempty"`
    TotalBytes      int64        `json:"total_bytes,omitempty"`
    CurrentVersion  string       `json:"current_version,omitempty"`
    ErrorCode       string       `json:"error_code,omitempty"`
    ErrorMsg        string       `json:"error_msg,omitempty"`
}
```

> **双通道一致性保障**：将 `Capabilities`、`SelfUpdate` 与 `RolledBackUpgradeID` 全部放在 `AgentMeta` 内，使 WSS（`AUTH_HELLO.AgentMeta`）与 Long-Poll（`AUTH_REQ.AgentMeta`）上报字段 100% 统一；下行 `UPGRADE_REQ` / `UPGRADE_CANCEL` 复用 `Hub.enqueueOutboundLocked`；上行 `UPGRADE_STATUS` 复用 `client.sendOutbound`（WSS 帧 / LongPoll 签名 `POST /api/v1/agent/report`），下载进度节流上报（变化 >= 10% 或间隔 >= 1s，阶段切换必发）。

### 7.2 升级任务状态机与取消竞态收敛闭环

为消除“管理员取消请求与 Agent 进入 `applying`/`restarting` 之间产生竞态覆盖”的风险，引入 **`canceling` 过渡态**（共 12 态：7 个活跃态 `pending`/`dispatched`/`downloading`/`verifying`/`applying`/`restarting`/`canceling` + 5 个终态 `succeeded`/`failed`/`rolled_back`/`timeout`/`canceled`）：

```mermaid
stateDiagram-v2
    [*] --> pending: 创建单节点/批量任务\n(DB 占位互斥锁)
    pending --> dispatched: 获取并发槽位\nEd25519 签发 UPGRADE_REQ
    pending --> canceled: 管理员取消 (未下发直接终态)

    dispatched --> downloading: 收到 UPGRADE_STATUS(downloading)
    dispatched --> canceling: 管理员请求取消\n下发 UPGRADE_CANCEL
    dispatched --> failed: Agent 拒收/验签失败/下发失败
    dispatched --> timeout: 60s 未收到 Agent 响应

    downloading --> verifying: 下载与流式 SHA-256 完成
    downloading --> canceling: 管理员请求取消\n下发 UPGRADE_CANCEL
    downloading --> failed: 网络/409 asset_changed/大小或哈希失败/磁盘不足
    downloading --> timeout: 下载超时无进度

    verifying --> applying: 双预检通过并进入替换
    verifying --> canceling: 管理员请求取消\n下发 UPGRADE_CANCEL
    verifying --> failed: 验签/ELF/预检失败

    canceling --> canceled: 收到 UPGRADE_STATUS(canceled)
    canceling --> applying: 取消到达过晚，Agent 已进入 applying
    canceling --> restarting: 取消到达过晚，Agent 已进入 restarting
    canceling --> succeeded: 竞态中节点以 target_version 重连\n(以真实状态如实收敛!)
    canceling --> failed: Agent 回报 failed
    canceling --> timeout: 取消确认超时未响应

    applying --> restarting: 排空 + .bak 备份 + os.Rename 成功
    applying --> failed: 排空超时 / 权限错误

    restarting --> succeeded: 重连握手\nmeta.AgentVersion == target_version
    restarting --> rolled_back: 重连握手带 rolled_back_upgrade_id\n或回退至 from_version
    restarting --> timeout: 超过 210s 未重连 (提示手动恢复 .bak)

    succeeded --> [*]
    failed --> [*]
    rolled_back --> [*]
    timeout --> [*]
    canceled --> [*]
```

#### 取消竞态处理铁律
1. **仅 `pending` 直接置 `canceled`**；已进入 `dispatched`/`downloading`/`verifying` 时，服务端只将状态切换为 `canceling`（记录 `cancel_requested_at`）并下发签名的 `UPGRADE_CANCEL`，**不提前释放单节点互斥锁**，防止管理员立即重发第二条重叠升级指令。
2. **已进入 `applying`/`restarting` 拒绝取消**：调用 `POST /api/v1/upgrades/{id}/cancel` 直接返回 `409 Conflict`（`code: "upgrade_not_cancelable"`）。
3. **如实收敛**：若处于 `canceling` 期间，Agent 因网络延迟已在收到 `UPGRADE_CANCEL` 前跨入 `applying`/`restarting` 并最终以 `target_version` 重连上线，服务端**必须以节点真实运行版本为准如实收敛为 `succeeded`**（在 `stage_history_json` 中保留 `cancel_requested` 与 `cancel_missed_already_applied` 审计记录），绝不制造“节点已升新版却标为已取消”的状态分裂。

### 7.3 SQLite 数据库 Schema 变更草案（严格拆分为 Migration v7 & v8）

严格遵循 `modernc.org/sqlite`、`WAL`、`foreign_keys=ON` 与 Unix 毫秒时间戳约定，按实施阶段拆分为两个独立递增迁移（绝不回改已有版本号）：

#### Phase 1 — Migration `007_node_version_metadata`（v7）

```sql
-- Migration 7: 007_node_version_metadata
ALTER TABLE nodes ADD COLUMN agent_version TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN agent_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN os_name TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN arch TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN capabilities_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE nodes ADD COLUMN self_update_json TEXT NOT NULL DEFAULT '{}';
```

#### Phase 2 — Migration `008_agent_upgrades`（v8）

```sql
-- Migration 8: 008_agent_upgrades

-- 1. 批量升级编排批次表
CREATE TABLE IF NOT EXISTS agent_upgrade_batches (
    id              TEXT PRIMARY KEY,
    target_version  TEXT NOT NULL,
    max_concurrency INTEGER NOT NULL DEFAULT 3 CHECK (max_concurrency >= 1 AND max_concurrency <= 10),
    failure_policy  TEXT NOT NULL DEFAULT 'continue' CHECK (failure_policy IN ('continue', 'pause_on_error')),
    busy_policy     TEXT NOT NULL DEFAULT 'reject' CHECK (busy_policy IN ('reject', 'drain')),
    allow_downgrade INTEGER NOT NULL DEFAULT 0 CHECK (allow_downgrade IN (0, 1)),
    status          TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'completed', 'partial_failed', 'paused', 'canceled')),
    total_count     INTEGER NOT NULL DEFAULT 0,
    succeeded_count INTEGER NOT NULL DEFAULT 0,
    failed_count    INTEGER NOT NULL DEFAULT 0,
    canceled_count  INTEGER NOT NULL DEFAULT 0,
    initiated_by    TEXT NOT NULL DEFAULT 'admin',
    client_ip       TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    finished_at     INTEGER
);
CREATE INDEX IF NOT EXISTS idx_upgrade_batches_created ON agent_upgrade_batches(created_at DESC);

-- 2. 单节点升级任务与完整审计表
CREATE TABLE IF NOT EXISTS agent_upgrades (
    id                  TEXT PRIMARY KEY,
    batch_id            TEXT REFERENCES agent_upgrade_batches(id) ON DELETE SET NULL,
    node_id             TEXT REFERENCES nodes(id) ON DELETE SET NULL, -- 删除节点后保留审计快照
    node_name_snapshot  TEXT NOT NULL DEFAULT '',
    is_relay            INTEGER NOT NULL DEFAULT 0 CHECK (is_relay IN (0, 1)),
    wave                INTEGER NOT NULL DEFAULT 1 CHECK (wave IN (1, 2)),
    from_version        TEXT NOT NULL DEFAULT '',
    target_version      TEXT NOT NULL,
    target_os           TEXT NOT NULL,
    target_arch         TEXT NOT NULL,
    target_sha256       TEXT NOT NULL,
    file_size           INTEGER NOT NULL CHECK (file_size > 0),
    busy_policy         TEXT NOT NULL DEFAULT 'reject' CHECK (busy_policy IN ('reject', 'drain')),
    allow_downgrade     INTEGER NOT NULL DEFAULT 0 CHECK (allow_downgrade IN (0, 1)),
    status              TEXT NOT NULL CHECK (status IN (
        'pending', 'dispatched', 'downloading', 'verifying',
        'applying', 'restarting', 'canceling',
        'succeeded', 'failed', 'rolled_back', 'timeout', 'canceled'
    )),
    progress_pct        INTEGER NOT NULL DEFAULT 0 CHECK (progress_pct >= 0 AND progress_pct <= 100),
    error_code          TEXT NOT NULL DEFAULT '',
    error_message       TEXT NOT NULL DEFAULT '',
    stage_history_json  TEXT NOT NULL DEFAULT '[]', -- [{stage, ts_ms, detail}]
    initiated_by        TEXT NOT NULL DEFAULT 'admin',
    client_ip           TEXT NOT NULL DEFAULT '',
    expires_at          INTEGER NOT NULL,
    created_at          INTEGER NOT NULL,
    started_at          INTEGER,
    finished_at         INTEGER
);

-- 硬防并发升级互斥锁：同一节点同一时刻最多只能有一条非终态升级记录（含 canceling）
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_upgrades_active_node
    ON agent_upgrades(node_id)
    WHERE node_id IS NOT NULL AND status IN (
        'pending', 'dispatched', 'downloading', 'verifying',
        'applying', 'restarting', 'canceling'
    );

CREATE INDEX IF NOT EXISTS idx_agent_upgrades_node_created ON agent_upgrades(node_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_upgrades_batch ON agent_upgrades(batch_id, wave ASC, created_at ASC) WHERE batch_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_agent_upgrades_status ON agent_upgrades(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_upgrades_created ON agent_upgrades(created_at DESC);
```

### 7.4 REST API 与 SSE 契约总览

| Method | Path | 鉴权 | 说明 |
| :--- | :--- | :--- | :--- |
| `GET` | `/api/v1/system/version` | Admin JWT/Cookie | 获取中央端构建版本、托管 Agent 资产矩阵（含签名状态与未签名告警）及全网版本统计 |
| `POST` | `/api/v1/system/agent-releases/rescan` | Admin JWT/Cookie + 反代感知同源校验 | 热扫描 `/data/downloads` & `/app/downloads` 更新版本索引 |
| `POST` | `/api/v1/system/agent-releases/sync` | Admin JWT/Cookie + 反代感知同源校验 | **Phase 4**：管理员手动触发从 GitHub Releases 同步并校验缓存至 `/data/downloads` |
| `POST` | `/api/v1/nodes/{id}/upgrade` | Admin JWT/Cookie + 反代感知同源校验 | 发起单节点升级（Body：`{target_version?, busy_policy?, allow_downgrade?, confirm_downgrade?, confirm_relay_impact?}`），返回 `202 Accepted` |
| `POST` | `/api/v1/upgrades/batch` | Admin JWT/Cookie + 反代感知同源校验 | 发起拓扑感知批量升级（Body：`{node_ids, target_version?, max_concurrency?, failure_policy?, busy_policy?, allow_downgrade?, confirm_downgrade?, confirm_relay_impact?}`），返回 `202 Accepted` |
| `GET` | `/api/v1/upgrades` | Admin JWT/Cookie | 分页检索升级任务与审计流水（支持 `node_id`、`batch_id`、`status`、`from`、`to`、`q`、`limit`、`offset`） |
| `GET` | `/api/v1/upgrades/{id}` | Admin JWT/Cookie | 查询单条升级任务详情与完整 `stage_history` |
| `POST` | `/api/v1/upgrades/{id}/cancel` | Admin JWT/Cookie + 反代感知同源校验 | 取消升级：`pending` 直接置 `canceled`；`dispatched`/`downloading`/`verifying` 转 `canceling` 并下发 `UPGRADE_CANCEL`；`applying`/`restarting` 返回 `409 Conflict` |
| `POST` | `/api/v1/upgrades/batches/{batchId}/cancel` | Admin JWT/Cookie + 反代感知同源校验 | 取消批次内所有 `pending` 与可取消活跃任务 |
| `GET` | `/api/v1/agent/upgrades/{upgradeId}/binary` | **Agent HMAC-SHA256** | Agent 拉取升级包原始二进制流（禁 Query、禁 3xx、强绑 `node_id`、`SetWriteDeadline(180s)`、磁盘哈希不匹配返回 `409 asset_changed`） |

#### 扩展现有 DTO 与 SSE 事件

- **`NodeResponse`**（`internal/server/api/nodes.go`）新增字段：`agent_version`、`agent_commit`、`os_name`、`arch`、`capabilities`、`self_update`、`active_upgrade`。
- **`SSEBroker`**（`internal/server/api/sse.go`）新增全局事件 **`event: node_upgrade_updated`**（`sessionID == ""`）：
  ```json
  {
    "upgrade_id": "upg_01abc...",
    "batch_id": "bat_99xyz...",
    "node_id": "node_1234",
    "from_version": "1.1.0",
    "target_version": "1.2.0",
    "status": "downloading",
    "progress_pct": 64,
    "error_code": "",
    "error_message": "",
    "updated_at": "2026-12-15T11:10:02Z"
  }
  ```

### 7.5 旧版与非 root 加固节点兼容：`install-agent.sh --upgrade-only`

对于未实现 `self_update_v1` 的存量旧版 Agent，或启用了 `ProtectSystem=full` 的非 root `--user` 加固节点：

1. **脚本原地升级契约（`scripts/install-agent.sh --upgrade-only`）**：
   - 支持 `--upgrade-only --server <URL> [--arch ...] [--download-base ...] [--ca-file ...] [--signing-pubkey ...] [--allow-http] [--skip-sig-verify] [--skip-systemd]`，**不要求 `--token`**；
   - **严格保留原安装形态**：
     - 绝不修改、覆写或触碰 `/etc/apis-agent/config.yaml` 与 `/etc/systemd/system/apis-agent.service`（完整保留原 `node_id`/`node_secret`、原非 root `User=`/`Group=`、`ProtectSystem=full` 加固指令与自定义 `ExecStart` 参数）；
     - 验签 `SHA256SUMS.sig` 与二进制 `SHA256SUMS`（与全新安装同安全基线）后，先探测原 `/usr/local/bin/apis-agent` 的文件权限与属主（如存在），停服（`systemctl stop apis-agent`）→ 同目录原子替换二进制并还原原模式/属主（默认 `0755` `0:0`）→ 启动原服务（`systemctl start apis-agent`）并校验 `systemctl is-active`！
2. **前端命令生成复用 `installCommand.ts`**：
   - 在 `web/src/pages/nodes/installCommand.ts` 中新增纯函数 `buildManualUpgradeCommand(options)`，直接复用既有的 `validateAgentServerUrl`、`resolveDefaultAgentServerUrl`（严格按 `已保存 agent_server_url > 环境变量 APIS_DEFAULT_SERVER_URL > 当前浏览器 Origin` 解析）与 `posixShellQuote`（防 Shell 注入），确保手动升级命令与 `AddNodeModal` 100% 同源一致：
     ```sh
     curl -fsSL 'https://agent.example.com/install.sh' | sudo sh -s -- --upgrade-only --server 'https://agent.example.com'
     ```

---

## 8. 专题 F：Web UI/UX 交互与移动端适配设计

所有新增界面严格遵守 `.agents/rules/web-frontend.md`：浅色/深色模式同等维护（所有彩字附 `dark:` 适配）、四色安全语义不混用、命令行区域 `font-mono` + 独立横向滚动（`overflow-x-auto`）、移动端 `< 768px` 所有操作与确认按钮 `min-h-[44px]`、统一经由 `useSSEStore` 消费实时事件。

### 8.1 中央端版本展示（`AppShell.tsx` & `SettingsPage.tsx`）

1. **全局轻量入口（`AppShell.tsx`）**：
   - 桌面侧边栏底部（`SSEStatusPill` 下方、`ThemeModeSelector` 上方）展示一行低干扰版本胶囊：`APIS v1.2.0`（收起态显示精简图标 + tooltip），点击直达 `/settings?tab=system`。
   - 移动端抽屉底部同步展示完整版本胶囊，点击自动关闭抽屉并跳转。
2. **系统设置页新增「系统与版本（`tab=system`）」分栏（`SettingsPage.tsx`）**：
   - **中央端构建信息卡片**：版本、构建渠道（Stable / Prerelease / Dev）、Git Commit（可点击复制）、构建时间、Go 版本、运行架构与 Uptime。
   - **Agent 升级包托管状态卡片**：列出 `linux/amd64` 与 `linux/arm64` 的托管状态（版本号、文件大小、SHA-256 截断+一键复制、Ed25519 离线签名认证状态徽标、来源目录）；
     - **未签名自编译包醒目标注（DP-1）**：当 `agent_releases.signed == false` 时，展示琥珀橙状态条明确标出「**未带离线发布签名，仅 `server_only` 节点可用**」，并解释 `strict` 节点无法使用未签名包进行远程升级；
     - 右上角提供「重新扫描目录」按钮（Phase 4 新增「从 GitHub Releases 同步」按钮，当 `online_sync_enabled == false` 时隐藏或标为已禁用）；缺失架构时内联给出部署指引。

### 8.2 节点资产页与详情抽屉（`NodesPage.tsx` & `NodeDrawer.tsx`）

1. **顶部版本对照概览条（`NodesPage.tsx`）**：
   - 展示 `中央端 v1.2.0` · `可分发 Agent v1.2.0 (amd64 / arm64)` · 签名状态徽标（未签名时显示琥珀橙徽标 `未签名 · 仅 server_only`）· `N 台可升级`；
   - 提供一键「筛选可升级 (N)」与「批量升级全部可升级」。
2. **节点列表与移动端卡片改造**：
   - 桌面表格左侧新增复选框列（支持全选当前筛选结果中“可升级节点”），并新增「Agent 版本」列（展示等宽版本号 + 架构小标如 `amd64` + 语义版本状态徽标）；
   - **行内实时升级态**：节点处于非终态（`pending` ~ `restarting` / `canceling`）时，该列平滑切换为蓝色呼吸阶段徽章 + 紧凑进度条（如 `下载中 62%` / `验签预检中` / `重启恢复中...` / `正在取消...`），右侧操作区提供「取消」按钮（`applying`/`restarting`/`canceling` 自动禁用）；
   - **行内操作**：可升级节点展示「升级至 vX.Y.Z」；旧版/只读/`unsigned_blocked` 节点展示具体禁用原因或「手动升级指引」。
3. **批量选择浮动工具栏与确认弹窗（`UpgradeNodesModal`）**：
   - 勾选 >= 1 台节点后展示悬浮批量操作栏（桌面端表格上方吸顶，移动端底部吸底且按钮 `min-h-[44px]`），汇总：`已选 X 台（可升级 Y 台 · 跳过 Z 台）`。
   - 升级确认弹窗展示目标版本、SHA-256 摘要、离线发布签名状态（未签名时琥珀橙强提示「仅 `server_only` 节点生效」）；按 **Wave 1（直连/叶子节点，并发度 1~5 默认 3）** 与 **Wave 2（Relay 节点，强制串行）** 分组预览；含 Relay 节点或降级操作时须勾选风险确认复选框才解锁提交按钮。
4. **节点详情抽屉（`NodeDrawer.tsx`）**：
   - 「概览与拓扑」Tab 新增**「Agent 版本与远程升级」区块**：展示当前版本、Commit、OS/Arch、运行形态（`systemd`/`container`/`standalone`）、本地验签策略（`strict`/`server_only`）与自更新状态；
   - 支持一键升级、取消升级、失败/超时/回滚错误诊断（含 `.bak` 手动回滚命令块）以及复用 `installCommand.ts` 生成的一键复制 `--upgrade-only` 命令块（独立 `overflow-x-auto`）。

### 8.3 审计日志页扩展（`AuditPage.tsx`）

- 顶部增加分段切换器（`命令执行审计` | `Agent 升级审计`，移动端 `min-h-[44px]`），支持 `?tab=upgrades` 深链；
- 支持按时间范围、目标节点、状态（成功 / 失败 / 已回滚 / 超时 / 已取消 / 取消中 / 进行中）与版本筛选；
- 点击行打开侧滑抽屉展示完整 `stage_history` 时间轴（含 `cancel_requested` / `cancel_missed` 记录）、目标 SHA-256、强制降级标记、来源 IP 与错误详情。

---

## 9. 分阶段实施路线图（Phase 1 ~ Phase 4）

> [!IMPORTANT]
> **高危模块纪律提醒**：涉及 `internal/agent/executor/` 的排空门控改动与核心零信任安全更新模块 `internal/agent/updater/`，在进入编码阶段前须按 `AGENTS.md` 第 6 节要求单独产出细粒度 Implementation Plan 并经人工确认后再落代码。

### Phase 1：统一版本底座与中央端/节点版本可视化
- **目标**：全链路统一注入 `Version/GitCommit/BuildTime`，修复节点版本与架构丢失缺陷，落库 Migration **v7**，上线中央端版本展示、本地升级包目录索引（含签名/未签名区分）与节点版本对照。
- **改动文件清单**：
  - 新建：`internal/buildinfo/{buildinfo,semver,buildinfo_test}.go`
  - 新建：`internal/server/releases/{catalog,catalog_test}.go`
  - 修改：`Makefile`、`Dockerfile`、`docker-compose.build.yml`、`.github/workflows/release.yml`（先接入版本 ldflags 与 `agent-manifest.json` 纳入 `SHA256SUMS.sig`）、`.agents/skills/agent-cross-build/SKILL.md`
  - 修改：`cmd/server/main.go`、`cmd/agent/{main,config}.go`（新增 `-version`、`-version-json`、`-check-config`；废弃 `agent.version` 覆写并排查全库单测及 `tests/e2e/` 兼容性）
  - 修改：`internal/protocol/{constants,messages}.go`（扩展 `AgentMeta` 与 `SelfUpdateCapability`）
  - 修改：`internal/server/store/{models,migrations,sqlite_repos}.go`（仅 Migration **`007_node_version_metadata`** 扩展 `nodes` 表列）
  - 修改：`internal/server/hub/hub.go`（`activateAuthenticatedNode` 持久化完整 `AgentMeta`）、`internal/server/api/{server,auth,nodes,system}.go`（含反代感知同源校验辅助 `verifySameOriginMutation`）
  - 修改：`web/src/layouts/AppShell.tsx`、`web/src/pages/settings/{SettingsPage,SystemVersionSection}.tsx`、`web/src/pages/nodes/{NodesPage,nodesApi,installCommand,components/NodeDrawer}.tsx`、`web/src/lib/api.ts`
- **依赖关系**：无外部依赖；作为 Phase 2 的强前置。

### Phase 2：零信任协议、Agent 原子自更新器与单节点远程升级闭环
- **目标**：落库 Migration **v8**，实现单节点端到端零信任远程升级（含下载前离线版本闭环、`409 asset_changed` TOCTOU 契约、`SetWriteDeadline(180s)`、弱网 2 次重试、`canceling` 过渡态、双目录隔离与 80s 看门狗防循环回滚）与 `install-agent.sh --upgrade-only`。
- **改动文件清单**：
  - 修改：`internal/protocol/{constants,messages,exec_sign}.go`（`UPGRADE_*` 消息与 Ed25519 域分离签验，绑定 `manifest` + `sums` + `sig`）
  - 修改：`internal/agent/executor/executor.go`（`BeginUpgradeDrain` / `AbortUpgradeDrain`，**先审 Plan**）
  - 新建：`internal/agent/updater/`（`probe_linux.go`、`probe_other.go`、`downloader.go`、`verifier.go`、`apply_linux.go`、`apply_other.go`、`watchdog.go`、`updater.go`，**先审 Plan**）
  - 修改：`internal/agent/client/{client,config,wss,longpoll,dialer}.go`、`cmd/agent/{main,config}.go`
  - 修改：`internal/server/store/{models,migrations,repository,sqlite_repos}.go`（仅新增 Migration **`008_agent_upgrades`**）
  - 修改：`internal/server/hub/{hub,dispatch,ws,longpoll,upgrade_download}.go`
  - 新建：`internal/server/upgrade/manager.go`（状态机收敛、210s 验证超时、启动恢复）
  - 新建：`internal/server/api/upgrades.go`；修改 `internal/server/api/sse.go`
  - 修改：`scripts/install-agent.sh`（新增保留配置与原运行形态的 `--upgrade-only` 模式）
- **依赖关系**：依赖 Phase 1 完成版本索引与 `AgentMeta` 上报。

### Phase 3：批量拓扑编排、实时 SSE UI 闭环与升级审计中心
- **目标**：上线拓扑感知批量滚动升级（Wave 1 叶子并发 → Wave 2 Relay 串行）、前端批量操作/确认弹窗/实时进度条与审计页面「Agent 升级审计」Tab。
- **改动文件清单**：
  - 扩展：`internal/server/upgrade/batch.go`、`internal/server/api/upgrades.go`
  - 修改：`web/src/lib/sse.ts`、`web/src/stores/sseStore.ts`（接入 `node_upgrade_updated`）
  - 新建：`web/src/pages/nodes/components/{UpgradeNodesModal,ManualUpgradeModal,UpgradeProgressBadge}.tsx`
  - 修改：`web/src/pages/nodes/{NodesPage,components/NodeDrawer}.tsx`
  - 新建：`web/src/pages/audit/UpgradeAuditTab.tsx`；修改 `web/src/pages/audit/AuditPage.tsx`
- **依赖关系**：依赖 Phase 2 单节点升级与 SSE 事件就绪。

### Phase 4：All-in-One 官方镜像与中央端手动同步 GitHub Releases（已定稿 DP-4）
- **目标**：在 `release.yml` 增加 `:vX.Y.Z-allinone` 官方多架构镜像（复用 `release` Job 已签名双架构 Agent 产物），并为 Slim 镜像用户提供管理员手动触发的中央端 GitHub Releases 同步缓存能力（走 `netguard` + 域名白名单 + 强制 `SHA256SUMS.sig` 验签）。
- **改动文件清单**：
  - 新建：`internal/server/releases/github_sync.go`、`internal/server/releases/github_sync_test.go`
  - 修改：`internal/server/api/system.go`、`cmd/server/main.go`、`.env.example`、`DEPLOY.md`、`Dockerfile`、`.github/workflows/release.yml`
  - 修改：`web/src/pages/settings/SystemVersionSection.tsx`
- **依赖关系**：依赖 Phase 1 `ReleaseCatalog` 稳定运行。

---

## 10. 测试、安全红队回归与验收清单

### 10.1 单元测试与竞态检查（`go test -race -count=1 ./...`）

1. **`internal/buildinfo`**：SemVer 解析与排序（含 `v` 前缀、prerelease、`"dev"`、非法串），防降级判定矩阵；`cmd/agent` 配置加载单测验证旧 `agent.version` 键仅打 WARN 不覆盖上报版本。
2. **`internal/protocol`**：`SignUpgradeReq` / `VerifyUpgradeReq` / `SignUpgradeCancel` / `VerifyUpgradeCancel` 字段篡改单测（篡改 `node_id`/`sha256`/`file_size`/`download_path`/`allow_downgrade`/`expires_at`/`release_manifest_text`/`release_sums_text`/`release_sums_sig_b64` 任一位均必失败）、载荷超限拒绝（manifest `> 8 KiB`、sums `> 16 KiB`）、跨协议域隔离测试。
3. **`internal/server/releases`**：双目录隔离不混拼、符号链接穿越拒绝、`SHA256SUMS` 不匹配拒绝、损坏 `SHA256SUMS.sig` 拒绝、未签名自编译包标出 `signed=false` 与告警、`debug/buildinfo` 跨架构 ELF 版本提取、TOCTOU 哈希比对与 `Rescan` 热更新。
4. **`internal/server/upgrade` & `store`**：Migration v7 与 v8 独立幂等升级测试、状态机合法/非法迁移、部分唯一索引并发双发起只成功 1 次、`canceling` 过渡态在竞态下收到新版本重连如实收敛为 `succeeded`、重连带 `rolled_back_upgrade_id` 自动收敛 `rolled_back`、`210s` 超时收敛 `timeout`、Relay + 下游混合批量升级严格按 Wave 1 → Wave 2 顺序执行。
5. **`internal/server/api`**：反代感知同源 CSRF 单测（覆盖直连 HTTPS、Nginx/Caddy `X-Forwarded-Proto` + `Host`、Cloudflare Tunnel、受信任与非受信任 peer 伪造 `X-Forwarded-*` 拦截、跨站 `Origin` / `Sec-Fetch-Site: cross-site` 拒绝、Bearer Token 放行）。
6. **`internal/agent/updater` & `executor`**：双目录探针矩阵（`binDir` 只读 / `stateDir` 只读 / 容器 / 非 systemd / 禁用配置）、下载前离线闭环校验（谎报版本/篡改 manifest/缺失签名拒绝且 0 HTTP 请求）、弱网临时错误重试 2 次成功、HTTP `409 asset_changed` 立即失败不重试、`Executor` 排空拒绝与排空等待、预检失败自动清理临时文件、80s 看门狗超期回滚 `.bak` 以及 `currentVersion == state.FromVersion` 防循环回滚守卫。
7. **前端纯逻辑单测（`npm test`）**：版本比对状态映射（含 `unsigned_blocked`）、批量选中过滤与 Wave 分组预览、`buildManualUpgradeCommand`（复用 `installCommand.ts` 与 `agent_server_url`）POSIX 转义校验、`sseStore` `node_upgrade_updated` 状态合并。

### 10.2 安全红队回归扩展（纳入 `TestSecurityRegression` 与 `make security-regression`）

在现有 F-01 ~ F-07 基础上新增 6 项升级专属红线回归用例：

| 编号 | 自动化红队测试用例 | 验证目标 |
| :--- | :--- | :--- |
| **F-08** | `TestSecurityRegression_F08_UpgradeSignatureAndAntiReplay` | 伪造/无签名 `UPGRADE_REQ`、篡改 `sha256`/`file_size`/`manifest`/`sums`、过期 `expires_at`、跨节点 `node_id` 签名、重放同 `(upgrade_id, nonce)` 全部在 Agent 端被拒且 0 下载请求发出。 |
| **F-09** | `TestSecurityRegression_F09_UpgradeArbitraryURLAndRedirectBlocked` | 注入完整外部 URL（`https://evil.test/bin`）、路径穿越（`/../../etc/passwd`）、Query 参数、以及服务端返回 `302` 重定向至捕获端，验证 Agent 全部阻断且捕获端收到 0 请求。 |
| **F-10** | `TestSecurityRegression_F10_UpgradeOfflineManifestBindingAndAntiDowngrade` | 模拟中央端私钥泄露（持有合法 Server Ed25519 私钥）下发未通过离线发布公钥签名的二进制，或使用旧版官方已签名包却在 `UPGRADE_REQ` 中谎报高版本号，验证 `strict` 模式下下载前即拦截（0 字节下载）；验证默认情况下降级指令被双端拒绝。 |
| **F-11** | `TestSecurityRegression_F11_UpgradeDisabledAndEnvLockdown` | 验证 `--disable-self-update` 与 `APIS_DISABLE_SELF_UPDATE=true` 无法被远程绕过，且无法通过环境变量反向开启已禁用的自更新。 |
| **F-12** | `TestSecurityRegression_F12_UnauthVersionFingerprintAndOriginCSRF` | 验证未登录访问 `/api/v1/health`、`/api/v1/auth/status` 响应中 0 版本/Commit/Go 信息泄露；未登录访问 `/api/v1/system/version` 与 `/api/v1/upgrades` 严格返回 `401`；Cookie 跨站 `Origin` 与伪造 `X-Forwarded-Proto`/`X-Forwarded-Host`（非信任 peer）调用升级接口严格返回 `403`。 |
| **F-13** | `TestSecurityRegression_F13_UpgradeDownloadIDORTOCTOUAndRelayRedline` | 验证节点 B 尝试下载节点 A 的 `upgradeId` 返回 `404`；验证磁盘资产中途被替换时返回 `409 asset_changed` 且 Agent 立即终止不重试；复核 `make redline-audit`（`guard` 0 `regexp`、`relay` 0 `crypto/tls` & `net/http`、`web/src` 0 `dangerouslySetInnerHTML`）、`install-agent.sh` POSIX `sh`/`dash`/`bash` 语法与 `CGO_ENABLED=0` 双架构静态编译全部通过。 |

### 10.3 多容器 E2E 与 Web 浏览器联调验收清单

1. **真实 Linux 容器（systemd + Relay 隔离拓扑）E2E 联调**：
   - **直连节点升级**：构造 `v1.1.0` Agent 容器连入 `v1.2.0` Server，点击一键升级，验证全程 `dispatched → downloading → verifying → applying → restarting → succeeded`，重启后节点版本变为 `v1.2.0` 且 `stateDir` 清理干净、`/usr/local/bin` 无状态文件残留。
   - **Relay 隔离内网节点穿透升级**：下游节点置于无外网的纯内网 Docker 网络，仅通过 L4 Relay 接入中央端，验证下游节点通过 Relay 隧道完成 `12MB` 二进制拉取、校验、原子替换与重连收敛。
   - **Relay 节点本身与下游混合批量升级**：同时勾选 1 台 Relay + 2 台下游，验证调度器先并行升完 2 台下游，再串行升 Relay；Relay 重启期间下游短时显示 `relay_lost` 并在 ~10s 内全部自动恢复 `online`。
   - **防变砖自愈回滚与防循环演练**：下发通过双预检但模拟认证挂死的故障新二进制，验证 80s 看门狗（`max_boot_attempts=2` / `deadline=150s`）自动还原 `.bak` 并重连上报 `rolled_back`（在服务端 `210s` 超时前收敛），且旧版重启后触发防循环守卫正常稳定运行。
   - **取消竞态演练**：在 `downloading` 阶段取消验证收敛为 `canceled`；在接近 `applying` 时取消验证若节点已切换新版本则如实收敛为 `succeeded`。
   - **Long-Poll 降级通道升级**：在反代屏蔽 WebSocket Upgrade 强制 Agent 运行在 HTTPS Long-Poll 模式，验证升级下发、进度上报与完成收敛 100% 一致。
   - **非 root `--user` (`ProtectSystem=full`) 节点与 `--upgrade-only`**：验证启动期自动上报 `binary_dir_not_writable`，前端禁升并展示 `--upgrade-only` 命令；实测运行 `install-agent.sh --upgrade-only` 后二进制更新为新版本且原非 root `User=`、`/etc/apis-agent/config.yaml` 与 `ProtectSystem=full` 完整保留。
2. **Web UI 浏览器验收（桌面端 + `< 768px` 移动端 + 浅/深双主题）**：
   - 登录页与未认证请求零版本信息泄露；
   - 登录后侧边栏、设置页「系统与版本」（含未签名自编译包醒目标注）、节点列表、节点抽屉、审计页「Agent 升级审计」在浅色与深色模式下对比度清晰无错位；
   - 升级过程中不刷新页面，SSE 实时驱动阶段与百分比平滑推进直至 `已最新`；
   - 移动端（375px 视口）所有升级/取消/批量确认按钮高度 `>= 44px`，手动升级命令区支持独立横向滚动无页面溢出。

---

## 11. 已定稿架构决策记录（ADR / Decision Log）

以下 5 项核心架构决策已于设计评审会正式拍板定稿，作为全阶段实施的强制约束：

| 决策编号 | 决策主题 | 最终定稿方案 | 关键约束与补充要求 |
| :---: | :--- | :--- | :--- |
| **DP-1** | 离线发布公钥验签（`SHA256SUMS.sig`） | **默认 `strict` 强验离线发布公钥，支持节点本地 `config.yaml` 设为 `server_only`** | 服务端扫描到未签名自编译包时，API 与 Web UI 须清晰标注「未带离线发布签名，仅 `server_only` 节点可用」，并对 `strict` 节点前置拦截禁升；下载前强制完成 `SHA256SUMS.sig → agent-manifest.json → version/os/arch/size/sha256` 离线闭环校验。 |
| **DP-2** | systemd 托管节点重启机制 | **优雅退出（`os.Exit(0)`）依赖 systemd `Restart=always`** | 充分利用现有 unit `Restart=always` + `RestartSec=5`，零提权、干净重建进程与 FD；本期不引入 `syscall.Exec`。 |
| **DP-3** | 版本降级（Downgrade）策略 | **双端默认禁止降级** | 仅当节点本地显式配置 `upgrade.allow_downgrade: true` **且** 中央端管理员二次确认（写入高危审计）时方允许降级；新版本故障由启动期自动回滚 `.bak` 兜底。 |
| **DP-4** | Docker 镜像变体与在线发布同步 | **保留 Slim 镜像（`< 30 MB`）+ `release.yml` 新增 `:vX.Y.Z-allinone` + Phase 4 管理员手动触发 GitHub Releases 同步缓存** | `:allinone` 复用 `release` Job 已签名产物打入 `/app/downloads`；Phase 4 在线同步仅手动触发、走 `netguard` + 域名白名单 + 强制 `SHA256SUMS.sig` 验签，支持 `APIS_DISABLE_ONLINE_RELEASE_SYNC=true` 完全关闭。 |
| **DP-5** | 非 root `--user`（`ProtectSystem=full`）升级边界 | **严守非 root 沙箱红线不妥协** | 保持 `NoNewPrivileges=true` + `ProtectSystem=full` 绝不放宽；节点自动探测为 `binary_dir_not_writable` 后禁用远程自更新，前端复用 `installCommand.ts` 展示一键 `install-agent.sh --upgrade-only` 手动升级命令，保留原非 root 属主、配置与 systemd unit。 |
