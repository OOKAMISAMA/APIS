# **APIS 技术架构与通信协议设计文档（Tech Spec v1.0）**

| 文档属性 | 内容 |
| :---- | :---- |
| **项目代号** | APIS |
| **对应文档** | PRD v1.1 / UI/UX v1.0 |
| **文档版本** | v1.0（MVP 研发落地基线） |
| **更新日期** | 2026-11-26 |
| **架构目标** | 极简部署（单容器服务端 \+ 单二进制 Agent）、强穿透、低延迟流式排障、确定性安全风控 |

---

# **1\. 整体技术选型**

针对 APIS"个人开发者管理数十台服务器、极低部署门槛、Agent 内存占用 \< 20MB"的定位，采用 全栈 Go \+ 嵌入式现代前端 的高内聚方案：

| 模块 | 推荐技术栈 | 核心选型理由 |
| :---- | :---- | :---- |
| **中心服务端（Server）** | **Go 1.23+** (Gin / Chi \+ `coder/websocket`) | 原生 goroutine 轻松支撑上百路长连接与并发多机排障；与 Agent 共享 `internal/protocol` 协议结构体，避免双端序列化不一致；支持将前端静态资源通过 `go:embed` 打入单一二进制文件。 |
| **被管端 Agent** | **Go 1.23+** (`CGO_ENABLED=0` 静态编译) | 零运行时依赖，彻底避开不同 Linux 发行版的 glibc 版本冲突；单二进制约 8\~12MB，静默常驻内存 10\~15MB；交叉编译 `linux/amd64` 与 `linux/arm64` 仅需一行命令。 |
| **Web 前端** | **React 18 \+ TypeScript \+ Vite \+ Tailwind CSS \+ shadcn/ui** | 生态成熟、Dark Mode 极客风格落地极快；状态管理采用 Zustand，终端 ANSI 渲染采用轻量解析库（如 `ansi-to-html` 或 `xterm` 轻量只读视图）。 |
| **数据库** | **SQLite（默认，WAL 模式）** \+ 纯 Go 驱动 `modernc.org/sqlite` | 个人部署无需额外起 MySQL/PostgreSQL 容器；WAL 模式完美满足单用户 \+ 百台节点心跳与审计写入并发；数据层抽象 Repository 接口，保留未来无缝切换 PostgreSQL 的能力。 |
| **Shell 安全解析器** | **`mvdan.cc/sh/v3/syntax`（Bash/POSIX AST 解析器）** | **核心安全基石**：绝不用脆弱的正则表达式做命令安全拦截，而是将命令解析为抽象语法树（AST），精确识别管道、重定向、命令替换与子 Shell。 |
| **服务端 ↔ 前端推送** | **SSE（Server-Sent Events）** 或 WebSocket | 排障对话流与终端输出流天然是服务端向浏览器的单向高频推送，SSE 基于标准 HTTP、自动重连、穿透反代零配置，配合普通 REST API 提交审批与发消息即可。 |

---

# **2\. 系统物理与逻辑架构**

t  
\+---------------------------------------------------------------------------------+  
\| 浏览器 (桌面端 / 移动端响应式 Web)                                                 \|  
\|   REST API (发消息/审批/节点管理)  \+  SSE 流 (AI 推理流 / 终端回显流 / 心跳状态)      \|  
\+----------------------------------------+----------------------------------------+  
\| HTTPS (443)  
\+----------------------------------------v----------------------------------------+  
\| APIS 中心服务端 (Single Binary / Single Docker Container)                        \|  
\|  \+------------------+  \+-------------------+  \+------------------------------+  \|  
\|  \| Web / Auth 网关   \|  \| AI 编排引擎 (ReAct)\|  \| Shell AST 安全风控网关(L1/L2/L3)\| \|  
\|  \+------------------+  \+---------+---------+  \+--------------+---------------+  \|  
\|                                  \|                           \|                  \|  
\|  \+------------------+  \+---------v---------------------------v---------------+  \|  
\|  \| SQLite (WAL 加密) \|  \| Agent Hub (连接池 / 心跳检测 / 并发派发 / 中继拓扑)   \|  \|  
\|  \+------------------+  \+-------------------------+---------------------------+  \|  
\+--------------------------------------------------\|------------------------------+  
\| Outbound WSS (TLS 1.3) / HTTPS 降级  
\+----------------------------------------+----------------------------------+  
\| (直连或经由 HTTP/SOCKS5 代理)                                              \| (端到端 TLS 盲转发)  
\+---------v-----------------------+                       \+---------------------------v-------+  
\| 被管节点 A (app-01)              \|                       \| 中继节点 B (gw-01, 开启 Relay)     \|  
\| APIS Agent (Dumb Executor)      \|                       \| APIS Agent \+ 定向 TCP/TLS 转发器   \|  
\| \- 执行受控子进程 / 超时熔断       \|                       \| \- 仅转发至写死的中心端地址          \|  
\+---------------------------------+                       \+---------------------------^-------+  
\| 内网 TCP (端到端 TLS)  
\+---------------------------+-------+  
\| 隔离数据库节点 C (db-01, 无外网)    \|  
\| APIS Agent (Dumb Executor)        \|  
\+-----------------------------------+

````

---

## 3. Agent 与中心服务端通信协议设计

### 3.1 传输层选型：为什么选择 WSS + HTTPS 长轮询兜底？

* **WSS 胜出原因**：个人运维环境常在中心端前挂载 Nginx、Caddy、Cloudflare Tunnel 或企业 HTTP 代理。WSS 在所有常规反向代理与 HTTP/SOCKS5 代理中穿透性最好，无需特殊 HTTP/2 透传配置，且抓包调试直观。
* **降级兜底机制**：当 Agent 连续 3 次 WSS Upgrade 握手失败（如被严格防火墙剥离 `Upgrade` 头），自动切换至 **HTTPS Long Polling**（`GET /api/v1/agent/poll` 挂起 30 秒拉取指令 + `POST /api/v1/agent/report` 分块上报输出），保证极端网络下的可用性。

### 3.2 统一消息信封结构（Envelope）

所有 WSS 文本帧采用紧凑 JSON 编码（MVP 优先可读性与调试效率，单帧硬上限 2MB）：

```json
{
  "msg_id": "01JDM8X9K2P4V7Q8W9E0R1T2Y3",
  "type": "EXEC_REQ",
  "ts": 1764118297123,
  "payload": { ... }
}
````

## **3.3 核心消息类型清单**

| 消息类型 (type) | 方向 | 触发时机与核心字段 |
| :---- | :---- | :---- |
| **`AUTH_REQ`** | Agent → Server | WSS 建连后首帧（5 秒内未认证强制断开）。携带：`node_id`, `node_secret`, `agent_version`, `os_info`, `arch`, `internal_ip`, `connect_mode` (`direct` / `proxy` / `relay`), `via_relay_node_id`（可选，标记上游中继节点 ID）, `relay_listen_addr`（可选，若本机开启中继则上报）。 |
| **`AUTH_ACK`** | Server → Agent | 认证结果。携带：`ok` (bool), `error`, `heartbeat_interval_sec` (默认 15), `server_time`。若凭证已被吊销，返回特定错误码 `ERR_REVOKED`，Agent 收到后停止重连并记录日志退出。 |
| **`HEARTBEAT`** | Agent → Server | 每 15 秒发送一次。携带：`cpu_pct`, `mem_pct`, `disk_pct`, `load_1m`, `uptime_sec`, `running_tasks` (当前执行中的 task\_id 列表)。 |
| **`HEARTBEAT_ACK`** | Server → Agent | 中心端回执，用于检测半开连接（Half-open TCP）。若连续 2 个周期未收到 ACK，Agent 主动关闭连接并触发重连。 |
| **`EXEC_REQ`** | Server → Agent | 下发命令执行任务。携带：`task_id`, `command`, `timeout_sec` (默认 60，上限 300), `max_output_bytes` (默认 1048576 / 1MB), `env` (额外非交互环境变量)。 |
| **`EXEC_STREAM`** | Agent → Server | 命令执行过程中的实时分片回显（每 100ms 或缓冲区满 4KB 刷出一次，避免高频小包风暴）。携带：`task_id`, `seq` (递增序号), `stream` (`stdout` / `stderr`), `chunk` (UTF-8 安全截断文本)。 |
| **`EXEC_DONE`** | Agent → Server | 命令执行结束终态包。携带：`task_id`, `exit_code`, `status` (`completed` / `timeout` / `canceled` / `error`), `truncated` (bool), `duration_ms`, `error_msg`。 |
| **`EXEC_CANCEL`** | Server → Agent | 用户点击"中止"或"紧急中止"时下发。携带：`task_id`。Agent 收到后立即向对应进程组发送 `SIGTERM`（5 秒后 `SIGKILL`）。 |

## **3.4 断线重连与执行中途断网处理**

1. **指数退避重连**：Agent 断线后按 `1s → 2s → 4s → 8s → 16s → 30s`（上限 30 秒）重连，并叠加 `±20%` 随机 Jitter，避免中心端重启时几十台 Agent 同时涌入造成惊群。  
2. **心跳超时判定**：中心端内存维护每个节点的 `last_heartbeat_at`，超过 45 秒（3 个周期）未更新则标记为 `offline` 并广播至前端。  
3. **命令执行中途断网**：  
   * 若 Agent 正在跑某个 `task_id` 时连接断开，中心端开启 **15 秒重连宽限期**。  
   * 15 秒内若 Agent 重连，中心端核对 `HEARTBEAT` 中的 `running_tasks`；若仍未恢复，则将该任务标记为 `CONNECTION_LOST`（执行结果未知），并明确向 LLM 注入系统提示："目标节点在执行期间断联，无法确认该命令是否已生效，切勿盲目重复执行非幂等写操作"。

---

# **4\. 内网代理与定向中继（Proxy & Relay Mode）实现规范**

## **4.1 标准代理客户端（Proxy Client）**

Agent 配置文件支持 `proxy_url` 字段（如 `http://user:pass@10.0.0.2:3128` 或 `socks5://10.0.0.2:1080`），直接复用 Go 标准库 `http.ProxyURL` 与 `golang.org/x/net/proxy` 建立底层 Dialer，随后在其上发起标准 WSS 握手。

## **4.2 定向中继模式（Relay Mode）—— 端到端 TLS 盲转发**

为满足数据库等无外网隔离节点的安全接入，中继节点（如已联网的 gw-01）在 `config.yaml` 中显式开启 `relay` 模块：

```
# 中继节点 gw-01 的配置示例（/etc/apis-agent/config.yaml，权限 0600）
server:
  addr: "apis.yourdomain.com:443"
  url: "wss://apis.yourdomain.com/api/v1/agent/ws"

auth:
  node_id: "node_gw01"
  node_secret: "sec_xxxxxxxxxxxxxxxx"

relay:
  enabled: true
  listen_addr: "10.0.0.5:9443"   # 仅绑定内网网卡 IP，严禁默认 0.0.0.0 暴露公网
  max_connections: 32            # 单中继最大承载下游连接数保护
```

**中继转发工作原理（L4 盲转发）**：

1. 隔离节点（如 `db-01`）的 `config.yaml` 中配置：  
   * `server.url: "wss://apis.yourdomain.com/api/v1/agent/ws"`（保留真实域名用于 TLS SNI 与证书校验）  
   * `relay_via.addr: "10.0.0.5:9443"`（实际 TCP 拨号目标指向中继节点内网地址）  
   * `relay_via.node_id: "node_gw01"`（在 `AUTH_REQ` 中上报，供中心端维护拓扑）  
2. `db-01` 建立到 `10.0.0.5:9443` 的 TCP 连接后，**直接在其上发起面向 `apis.yourdomain.com` 的 TLS 1.3 握手**。  
3. 中继节点 `gw-01` 收到内网 TCP 连接后，**只向自己配置中写死的 `server.addr`（`apis.yourdomain.com:443`）发起出站 TCP 连接**，然后做双向原始字节流转发（`io.Copy`）。  
4. **安全收益**：  
   * 即使中继节点被攻破，攻击者也**无法解密** `db-01` 与中心端之间的凭证、指令和数据库输出（因为 TLS 终结在 `db-01` 和中心端）。  
   * 中继节点写死目标地址，**绝不解析任何代理协议中的目标主机头**，彻底杜绝 SSRF 和开放跳板风险。  
5. **中继失联状态联动**：中心端通过 `AUTH_REQ` 中的 `via_relay_node_id` 记录 `gw-01 → [db-01, db-02]` 的映射关系。一旦 `gw-01` 心跳超时离线，中心端瞬间将其关联的下游节点状态置为 `relay_lost`（中继失联），而非普通 `offline`，防止误判数据库宕机。

---

# **5\. 节点注册与鉴权安全体系**

1. **在线一键注册流程**：  
   * 用户在 Web 端点击生成安装命令 → 中心端生成 32 字节随机 `register_token`（有效期 15 分钟，内存中标记一次性消费）。  
   * 目标机运行安装脚本 → 下载对应架构二进制 → 调用 `POST /api/v1/agent/register`（携带 `register_token` 与基础主机信息）。  
   * 中心端校验并**立即作废**该 Token → 生成唯一 `node_id` 与 32 字节随机 `node_secret` → 将 `SHA-256(node_secret)` 存入数据库，明文仅本次响应返回给安装脚本 → 脚本写入 `/etc/apis-agent/config.yaml` 并强制 `chmod 0600` → 启动 `systemd` 服务。  
2. **离线 / 手动注册流程**：  
   * 用户在 Web 端"离线创建节点" → 中心端直接生成 `node_id` \+ `node_secret`（同样只存哈希），前端渲染完整 `config.yaml` 供用户复制/下载（关闭弹窗后明文不再展示，丢失需重置凭证）。  
3. **凭证吊销（Revoke）**：  
   * 用户在节点看板点击"吊销凭证" → 中心端删除/替换数据库中的哈希值，并立即在 `Agent Hub` 中调用该节点对应 WSS 连接的 `Close()` 强制踢下线。

---

# **6\. 中心端 AI 编排引擎与安全风控网关**

## **6.1 LLM Tool Calling 协议定义**

中心端向 LLM 注册唯一且高度收敛的核心工具 `execute_command`（降低模型选错工具的概率）：

```
{
  "type": "function",
  "function": {
    "name": "execute_command",
    "description": "在指定的在线 Linux 节点上执行一条非交互式 Shell 命令并获取输出。",
    "parameters": {
      "type": "object",
      "properties": {
        "node_id": { "type": "string", "description": "目标节点的 ID，必须属于当前会话作用域" },
        "command": { "type": "string", "description": "要执行的单行非交互式 Linux 命令" },
        "reason": { "type": "string", "description": "向运维人员解释执行此命令的目的（简短中文）" },
        "timeout_sec": { "type": "integer", "description": "可选超时秒数，默认 60，最大 300" }
      },
      "required": ["node_id", "command", "reason"]
    }
  }
}
```

## **6.2 Shell AST 确定性安全风控引擎（核心防线）**

每当 LLM 生成一条 execute\_command 调用，必须经过中心端风控网关的三步判定：

1. **AST 解析**：使用 `mvdan.cc/sh/v3/syntax` 将 `command` 解析为语法树。若语法解析失败（非法/混淆语法），直接判定为 **L2 拦截**。  
2. **L3 绝对毁灭性红线检查（最高优先级，全自动模式亦不可豁免）**：  
   * 遍历 AST 中所有命令节点，命中以下模式立即触发 L3 红色拦截：  
     * `rm` 命令包含递归删除参数且目标路径解析后指向 `/`、`/*`、`/etc`、`/var`、`/usr`、`/boot` 或变量未展开路径；  
     * 块设备与文件系统破坏命令：`mkfs*`, `fdisk`, `parted`, `wipefs`, `dd`（含 `of=/dev/...`）；  
     * 系统电源与核心权限破坏：`shutdown`, `reboot`, `poweroff`, `halt`, `init 0/6`, `chmod/chown -R ... /`；  
     * Fork 炸弹特征或向 `/dev/sd*`、`/dev/nvme*` 重定向写入。  
3. **L1 只读白名单检查**：  
   * 仅当 AST 满足**全部**以下条件时，才判定为 L1 自动放行：  
     * 不包含任何文件写入重定向（`>`, `>>`, `<>`, `&>`）；  
     * 不包含命令替换（`$(...)`, `` `...` ``）、进程替换（`<(...)`）或子 Shell 嵌套；  
     * 不包含分号 `;`、逻辑运算符 `&&`/`||` 连接的非白名单命令；  
     * 管道 `|` 串联的**每一段**子命令的根命令均在 L1 白名单内（例如 `ps aux | grep nginx | wc -l` 全部命中白名单 → L1 放行；而 `ps aux | xargs kill` 因 `xargs`/`kill` 不在白名单 → 自动降级为 L2 拦截）；  
     * 针对特定多面手命令的参数校验（如 `systemctl` 仅放行 `status`/`is-active`/`list-units`；`docker` 仅放行 `ps`/`logs`/`stats`/`inspect`；`curl` 仅放行 `-I`/`--head` 且禁止 `-o`/`-O` 写文件；`sed`/`awk` 默认不进白名单防止 `-i` 原地写文件或 `system()` 逃逸）。  
4. **兜底判定**：其余所有命令一律归类为 **L2 普通变更**（默认弹出审批卡片；若会话处于临时全自动有效期内则自动放行并标记 `auto_approved`）。

## **6.3 输出脱敏与上下文截断管道**

Agent 回传的原始输出经两路处理：

* **前端与审计落盘路**：完整保留（最高 1MB）供用户展开查看与事后审计。  
* **LLM 上下文回填路**：先剥离 ANSI 颜色控制符与不可打印二进制字符；若超过 8KB（或 200 行），保留**头部 80 行 \+ 尾部 80 行**，中间插入 `[... 已省略中间 N 行日志，完整输出已展示给用户 ...]`，既保住报错尾部，又防止单条日志撑爆上下文窗口。

---

# **7\. 核心数据模型（SQLite Schema 概览）**

| 表名 | 核心字段 | 说明 |
| :---- | :---- | :---- |
| **`nodes`** | `id`, `name`, `secret_hash`, `status` (`online`/`offline`/`relay_lost`), `connect_mode`, `via_relay_node_id`, `relay_listen_addr`, `internal_ip`, `public_ip`, `os_info`, `tags_json`, `node_context`, `metrics_json`, `last_heartbeat_at`, `created_at` | 节点资产、中继拓扑关系与环境备忘主表 |
| **`sessions`** | `id`, `title`, `llm_provider_id`, `auto_mode_until` (nullable timestamp), `created_at`, `updated_at` | 排障会话主表；`auto_mode_until` 控制单会话临时全自动模式自动过期 |
| **`session_nodes`** | `session_id`, `node_id`, `color_token`, `added_at` | 多节点会话作用域关联表，持久化节点色标 |
| **`messages`** | `id`, `session_id`, `role` (`user`/`assistant`/`tool`/`system`), `content`, `tool_calls_json`, `created_at` | 完整对话历史与系统分割线记录 |
| **`command_executions`** | `id` (`task_id`), `session_id`, `message_id`, `node_id`, `original_command`, `final_command`, `risk_level` (`L1`/`L2`/`L3`), `trigger_type` (`l1_auto`/`approved`/`modified`/`auto_mode`/`rejected`), `reject_reason`, `status`, `exit_code`, `output_text`, `truncated`, `duration_ms`, `created_at` | 既是执行状态机持久化表，也是**全量审计日志表** |
| **`llm_providers`** | `id`, `name`, `base_url`, `api_key_encrypted`, `model_id`, `temperature`, `max_tool_steps`, `is_default` | 中心端模型配置（API Key 经 AES-256-GCM 加密） |
| **`settings`** | `key`, `value_json`, `updated_at` | 存放管理员密码哈希（Argon2id）、自定义 L1 白名单、Global Context |

---

# **8\. 代码仓库结构与部署方案**

## **8.1 推荐 Monorepo 目录结构**

```
apis/
├── cmd/
│   ├── server/          # 中心服务端入口（内嵌 web/dist）
│   └── agent/           # 被管端 Agent 入口（静态编译）
├── internal/
│   ├── protocol/        # 中心端与 Agent 共享的消息信封、常量与 DTO
│   ├── server/
│   │   ├── hub/         # Agent 长连接池、心跳检测、并发指令派发、中继拓扑
│   │   ├── ai/          # OpenAI 协议客户端、ReAct 编排循环、上下文截断
│   │   ├── guard/       # 基于 mvdan.cc/sh 的 AST 安全风控引擎 (L1/L2/L3)
│   │   ├── api/         # REST API + SSE 推送 + Auth 中间件
│   │   └── store/       # SQLite (WAL) Repository + 加密工具
│   └── agent/
│       ├── client/      # WSS 长连接 + HTTPS 长轮询降级 + 指数退避重连
│       ├── executor/    # 非交互子进程执行、进程组超时强杀、1MB 输出限流
│       └── relay/       # 定向 L4 TCP/TLS 盲转发中继模块
├── web/                 # React + TypeScript + Tailwind 前端工程
├── Dockerfile           # 多阶段构建：前端构建 -> Go 编译 -> Alpine 极简镜像 (< 30MB)
└── docker-compose.yml   # 个人单容器一键部署模板
```

## **8.2 个人生产部署建议**

* **服务端**：通过单个 `docker-compose.yml` 启动，挂载 `/data` 持久化 SQLite 文件与加密主密钥（`APIS_MASTER_KEY`），前端挂 Caddy / Nginx 自动签发 Let's Encrypt HTTPS 证书并开启 WebSocket 代理转发。  
* **安全基线**：中心端 Web 端口建议配合 Cloudflare Access / Tailscale 或强密码 \+ Fail2ban 防护；Agent 二进制发布时同步附带 `SHA256SUMS` 供一键安装脚本自动校验完整性。

