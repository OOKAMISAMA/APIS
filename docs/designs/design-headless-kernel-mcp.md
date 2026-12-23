# **APIS Phase 1 设计规范：无头执行内核、Agent Service Token 与 MCP 网关**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.8.0（Phase 1：内核解耦 \+ DSH/MCP 接入基座） |
| 前置基线 | APIS v1.7.0（Schema Migration 012\_api\_key\_bound\_origin） |
| 建议仓库落盘路径 | docs/designs/design-headless-kernel-mcp.md |
| 更新日期 | 2026-12-23 |
| 适用范围 | internal/server/store/、internal/server/execbus/、internal/server/ai/、internal/server/mcp/、internal/server/api/、cmd/server/、web/src/ |

# **1\. 背景、目标与非目标**

## **1.1 联合演进定位**

APIS 与 DeepSeek Harness（DSH）采用"方向 A（DSH 作为入口调用 APIS）+ 方向 C（吸收 DSH 架构范式纯 Go 演进 APIS）"联合演进路线，核心原则是"一套零信任内核，双入口形态"。Phase 1 优先完成底层无头执行与审批总线抽离、外部零信任凭据隔离与 Streamable HTTP MCP 网关落地，确保 Web 工作台与外部 DSH/MCP 共享同一条安全风控与审计主干。

## **1.2 核心目标（In-Scope）**

* **内核 Seam 解耦**：在不改变现有 Web 工作台任何行为与 KV Cache 前缀稳定性的前提下，从 `internal/server/ai/orchestrator.go` 中抽离出无头执行与审批总线（`internal/server/execbus`）以及确定性排序的工具注册表（`ToolRegistry`），为后续 Phase 2/3（Skills、只读 Subagent、Cron 巡检）奠定结构边界。  
* **零信任外部凭据体系**：引入独立于 Web 登录态的 `Agent Service Token`（前缀 `apis_st_`），绑定显式节点 Scope、风险天花板（`L1`/`L2`）、L2 审批策略（`apis_oob`/`client_delegated`）、能力集合、来源 CIDR 与强制有效期。  
* **双工具拆分 \+ Streamable HTTP MCP 网关**：原生暴露纯 Go 的 `POST /api/v1/mcp` 与同构 Headless REST 接口，通过 `apis_exec_readonly`（硬锁 L1）与 `apis_exec_mutate`（承载 L2，带幂等防重）支持 DeepSeek Harness（DSH）等外部 Agent 安全接入 APIS 托管集群。  
* **统一审计与最小前端闭环**：所有外部执行与审批统一汇聚进 APIS 审计台账与执行快照，在 Web 端补齐 Token 管理、外部 L2 待审批处置与来源/放行模式可视化标识。

## **1.3 明确非目标（Non-Goals）**

* **不修改 `internal/protocol/` 与 `cmd/agent/`**：Phase 1 完全复用现有 `hub.Hub.DispatchCommand`、`protocol.SignExecReq`、PGID 强杀与中继通道，被管端 Agent 无需升级。  
* **不引入 Node.js / 外部运行时 / CGO**：MCP 服务端以纯 Go 实现，继续保持 `CGO_ENABLED=0` 单二进制与 `modernc.org/sqlite` 零 CGO 交付。  
* **暂不实现 Agent 级委托排障（`apis_delegate_triage`）、Skills 体系、Subagent 或 DSH Cordis 插件**：留待 Phase 2/3 推进。  
* **暂不实现外部 Webhook 推送通知**：Phase 1 仅通过 APIS Web 端顶部角标、审计页外部审批队列与 `approval_url` 深链完成提醒与审批。

# **2\. 不可违背的工程与安全不变量（Hard Invariants）**

所有实现代码与测试用例必须无条件满足以下 8 条铁律，违反任一条均视为阻塞验收：

1. **职责分离（SoD）**：`Agent Service Token` 仅允许发起执行提议（`exec:propose`），绝对禁止拥有审批权（`exec:approve`）或管理权。所有 `/api/v1/sessions/*`、`/api/v1/nodes/*`、`/api/v1/settings/*`、`/api/v1/approvals/*`、`/api/v1/external-approvals/*` 等 Web 管理路由遇到 `Authorization: Bearer apis_st_...` 必须直接返回 `403 Forbidden`。  
2. **只读工具防偷渡**：无论 Token 的 `max_risk_level` 是否为 `L2`、也不论 `l2_approval_policy` 是否为 `client_delegated`，通过 `apis_exec_readonly` 提交的任何非 L1 命令必须硬拒绝（`READONLY_TOOL_MUTATION_DENIED`），`hub` 调度次数严格为 `0`。  
3. **L3 AST 红线零豁免**：所有外部与内部命令必须经由 `guard.Engine.Evaluate`（基于 `mvdan.cc/sh/v3/syntax` 与 `internal/guard/l3`）判定；任何命中 `L3` 或 AST 解析截断/异常的命令一律阻断，严禁正则表达式替代或降级放行。  
4. **外部调用禁止继承 `auto_mode`**：即使目标节点所在 Web 会话处于有效 `auto_mode_until` 窗口内，外部 Token 发起的 L2 命令也绝不自动放行（是否直通仅由 Token 自身 `l2_approval_policy` 决定）。  
5. **审批前二次复核（防 TOCTOU）**：在 `apis_oob` 模式下，管理员点击批准挂起单据时，`execbus.Approve` 必须重新校验：Token 未吊销且未过期、目标 `node_id` 仍在 Token 当前 `node_scope_ids` 中、命令原文 SHA-256 与记录一致，并重跑一次 `guard.Engine.Evaluate` 确认非 L3，全部通过后才生成 `exec_sign` 下发。  
6. **并发锁与数据库事务纪律**：严禁在持有 `sync.Mutex`/`sync.RWMutex` 期间执行网络 I/O、Hub 派发或慢 SQL；状态流转（审批消费、幂等占位、Token 吊销）必须走 `s.WithTx` 原子事务并通过 `go test -race ./...`。  
7. **时间戳与错误处理一致**：SQLite 新增表的所有时间字段严格采用 `INTEGER` 存储 UTC Unix 毫秒（`time.Now().UTC().UnixMilli()`）；跨层错误统一 `fmt.Errorf("...: %w", err)`，面向外部客户端的错误信息严禁泄露 SQL 结构、密钥细节或内部堆栈。  
8. **Prompt 前缀缓存零退化**：`orchestrator.go` 拆解重构后，`internal/server/ai/prefix_stability_test.go` 及全部既有 `ai`/`api`/`cmd/server` 安全回归测试必须零修改通过。

# **3\. 核心裁决真值表（工具 × 风险等级 × Token 策略）**

| MCP 调用工具 | Guard 判定 | Token max\_risk\_level | Token l2\_approval\_policy | APIS execbus 服务端裁决 | 审计 approval\_mode |
| :---- | :---- | :---- | :---- | :---- | :---- |
| apis\_exec\_readonly | L1 | L1 或 L2 | 任意 | 直接下发执行（有界等待 wait\_ms 返回输出） | none\_l1 |
| apis\_exec\_readonly | L2 | L1 或 L2 | 任意（含 client\_delegated） | 硬拒绝执行：返回 READONLY\_TOOL\_MUTATION\_DENIED，提示改调 apis\_exec\_mutate | blocked |
| apis\_exec\_mutate | L1 | L2 | 任意 | 直接下发执行（记录工具名，无提权风险） | none\_l1 |
| apis\_exec\_mutate | L2 | L1 | apis\_oob | 硬阻断：返回 RISK\_CEILING\_EXCEEDED（且 tools/list 默认隐藏此工具） | blocked |
| apis\_exec\_mutate | L2 | L2 | apis\_oob（默认） | 挂起人工审批：毫秒级返回 pending\_approval \+ approval\_url \+ 过期时间，须回 APIS Web 端批准 | apis\_oob |
| apis\_exec\_mutate | L2 | L2 | client\_delegated | 信任 DSH 原生确认弹窗，直接签发 exec\_sign 执行（有界等待 wait\_ms） | client\_delegated |
| 任意工具 | L3 | 任意 | 任意 | 绝对硬阻断：internal/guard/l3/ast.go 一票否决，无任何豁免开关 | blocked |

# **4\. 模块一：内核解耦（internal/server/execbus \+ internal/server/ai Seam）**

## **4.1 新增包 internal/server/execbus**

`execbus` 封装"来源身份校验 → Guard AST 评估 → 审批策略分支 → Hub 签名派发 → 输出截断与审计持久化"的通用执行总线，同时服务 Web 工作台与外部 MCP/REST 网关。

**目录与文件规划**：

* `internal/server/execbus/doc.go`：包职责与不变量说明  
* `internal/server/execbus/types.go`：领域枚举、请求/响应 DTO、哨兵错误  
* `internal/server/execbus/bus.go`：`Bus` 核心实现（`ProposeExternal`、`Wait`、`ApproveExternal`、`RejectExternal`、`CancelExternal`、`GetStatus`）  
* `internal/server/execbus/reaper.go`：后台审批 TTL 超时扫描与清理协程（监听 `ctx.Done()` 优雅退出）  
* `internal/server/execbus/security_execbus_test.go`：总线级安全与并发竞态单测

**核心领域枚举**：

* `OriginKind`：`web_session`、`external_mcp`、`external_rest`  
* `ToolKind`：`exec_command`、`apis_exec_readonly`、`apis_exec_mutate`、`rest`  
* `ApprovalPolicy`：`apis_oob`、`client_delegated`  
* `ApprovalMode`：`none_l1`、`apis_oob`、`client_delegated`、`blocked`  
* `ExecutionStatus`：`blocked`、`pending_approval`、`running`、`completed`、`failed`、`rejected`、`expired`、`canceled`

**外部执行裁决步骤（ProposeExternal）**：

1. **幂等键原子检查**（仅当 `idempotency_key != ""` 时）：查 `(service_token_id, idempotency_key)`；命中且校验 `node_id` 与 `command_sha256` 一致后直接返回原记录句柄（若同一幂等键复用在不同节点或不同命令，返回 `ErrIdempotencyConflict` / HTTP `409`）。  
2. **Scope 校验**：校验 `node_id` 存在于当前 `ServiceToken.NodeScopeIDs`，否则返回 `ErrScopeForbidden`（不创建执行记录，记安全告警日志）。  
3. **AST 风控评估**：调用 `guard.Engine.Evaluate(command)` 取得 `Result{Level, RuleID, Reason, AutoApproveBlocked}`。  
4. **真值表裁决**：按第 3 节真值表执行阻断、挂起审批或签名下发；`pending_approval` 状态设置 `approval_expires_at = now + ttl`（默认 600s，上限 1800s），不等待 `wait_ms`，毫秒级返回。  
5. **有界等待（Bounded Wait）**：仅对进入 `running` 的任务按 `wait_ms`（默认 `15000`，范围 `0..30000`）阻塞等待完成通道或超时；超时后不取消远端进程，返回 `status=running` 快照供轮询 `apis_get_exec_status`。  
6. **输出裁剪上限**：单次外部执行持久化 `output_text` 最大保留 64 KiB（UTF-8 安全截断并置 `output_truncated=1`）。

**审批原子消费（ApproveExternal / RejectExternal）**：

* 使用 SQLite 事务执行条件更新（`WHERE id = ? AND status = 'pending_approval' AND approval_expires_at > ?`），受影响行数为 `0` 时返回精确状态冲突错误（`ErrApprovalNotPending` / `ErrApprovalExpired`），杜绝并发双批。  
* 事务提交前完成 TOCTOU 二次复核：重查 `service_tokens`（未吊销且未过期、`node_id` 仍在 `node_scope_json` 内）、校验 `command_sha256`、重跑 `guard.Engine.Evaluate(command)` 确认非 L3。  
* 事务将状态原子置为 `running`、记录 `approved_by` 与 `approved_at`、释放数据库锁后再异步调用 `hub.Hub.DispatchCommand` 下发；若节点离线或派发失败则回写 `status=failed`。

## **4.2 internal/server/ai 的 Seam 拆分（行为等价重构）**

1. **新增 `internal/server/ai/tool_registry.go`**：  
   * 定义 `Tool` 接口：`Name() string`、`Definition() wire.ToolDefinition`、`Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error)`。  
   * 定义 `ToolRegistry`：`Register(Tool)`、`Definitions() []wire.ToolDefinition`（强制按 `Name()` ASCII 字典序稳定排序，锁死 Prompt 前缀哈希）、`Lookup(name string) (Tool, bool)`。  
   * 将现有内置 `exec_command` 工具封装为首个注册项接入 `Orchestrator`。  
2. **保留既有 Web 会话专属机制**：  
   * 严格保留 `activeSessionRun.acquireApprovalWarmer`（审批期缓存预热）、`scopeMembershipMu`（并发修改会话节点 Scope 互斥锁）、L3 人工确认复选框语义以及 `auto_mode_until` 正向白名单。

# **5\. 模块二：Agent Service Token 零信任凭据与鉴权域隔离**

## **5.1 凭据格式与加密存储**

* **明文格式**：`apis_st_<43字符 Base64URL RawURLEncoding(32字节 crypto/rand)>`，总长 51 字符。  
* **数据库存储**：仅存储 `token_hash = hex(sha256(raw_token))` 与 `token_prefix = raw_token[:14]`，明文仅在创建 API 响应中返回一次，严禁写入日志或审计详情。  
* **比较与限流**：`internal/server/api/auth_service_token.go` 提取 `Authorization: Bearer <token>`，要求前缀严格为 `apis_st_`，查库后以 `crypto/subtle.ConstantTimeCompare` 二次比对哈希，校验未吊销、未过期与 `allowed_cidrs`（真实 IP 复用 `api/auth.go` 的 `TrustedProxyCIDRs` 逻辑）；对非法 Token 实施按 IP 的令牌桶限流（默认每分钟 30 次失败锁定 5 分钟）；鉴权通过后节流更新 `last_used_at` 与 `last_used_ip`（间隔 \> 60s 才写库）。

## **5.2 Token 属性与约束**

| 字段 | 校验规则 | 默认值 / 上限 |
| :---- | :---- | :---- |
| name | 1–64 字符非空，trim 后校验 | 必填 |
| actor\_label | 1–64 字符，匹配 ^\[a-zA-Z0-9.\_:/-\]{1,64}\$ | 必填，不可被请求头覆盖 |
| node\_scope\_ids | 非空字符串数组，所有 ID 须在 nodes 表真实存在；去重排序存储 | 必填 |
| max\_risk\_level | 枚举 L1 或 L2 | 默认 L1 |
| l2\_approval\_policy | 枚举 apis\_oob 或 client\_delegated；max\_risk\_level=L1 时必须为 apis\_oob | 默认 apis\_oob |
| capabilities | 非空子集：\[nodes:read, exec:propose, audit:read, history:search\]；拒绝未知或特权项（如 exec:approve、settings:write） | 默认 \[nodes:read, exec:propose\] |
| allowed\_cidrs | 可选逗号分隔合法 IPv4/IPv6 CIDR，逐项经 netip.ParsePrefix 校验 | 默认空（不限来源 IP） |
| expires\_in\_days | 整数：apis\_oob 范围 1..365（默认 30）；client\_delegated 范围 1..30（默认 7） | 按策略自动收紧 |

## **5.3 路由鉴权域物理隔离（internal/server/api/server.go）**

1. **Web 管理域**（所有既有 `/api/v1/*` 管理路由 \+ `/api/v1/settings/service-tokens*` \+ `/api/v1/external-approvals*`）：仅接受人类管理员 Web 会话鉴权；若携带 `Authorization: Bearer apis_st_...`，立即返回 `403 Forbidden`（错误码 `SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE`）并记录 `slog.Warn`。  
2. **外部 Agent 域**（仅限 `/api/v1/mcp` 与 `/api/v1/external/*`）：仅接受 `Agent Service Token`（拒绝 Web Cookie/JWT 防止浏览器 CSRF）；不下发 `Set-Cookie`，强制 `Cache-Control: no-store`。

# **6\. 模块三：Streamable HTTP MCP 网关与同构 Headless REST API**

## **6.1 Streamable HTTP MCP 网关（internal/server/mcp/）**

* **路由**：`POST /api/v1/mcp`（JSON-RPC 2.0，请求体上限 `1 MiB`，响应 `Content-Type: application/json`；`GET /api/v1/mcp` 返回 `405 Method Not Allowed` \+ `Allow: POST`）。  
* **支持方法**：`initialize`（协议版本 `2025-03-26`，兼容 `2024-11-05`，`serverInfo: { name: "apis-mcp", version: buildinfo.Version }`）、`notifications/initialized`（返回 `202 Accepted`）、`ping`、`tools/list`、`tools/call`。  
* **动态工具裁剪（tools/list 按 ASCII 升序稳定输出）**：  
  * 无 `nodes:read` → 隐藏 `apis_list_nodes`  
  * 无 `exec:propose` → 隐藏 `apis_exec_readonly`、`apis_exec_mutate`、`apis_cancel_exec`  
  * `max_risk_level == "L1"` → 隐藏 `apis_exec_mutate`  
  * 无 `exec:propose` 且无 `audit:read` → 隐藏 `apis_get_exec_status`  
  * 无 `history:search` → 隐藏 `apis_search_history`

## **6.2 六个 MCP Tools 完整契约**

| Tool 名称 | 必需 Capability | 参数 Schema（必填标 \*） | 返回结构与边界约束 |
| :---- | :---- | :---- | :---- |
| apis\_list\_nodes | nodes:read | status\_filter?: online / offline / all（默认 all） | 仅返回 token.node\_scope\_ids 交集内节点：id, name, status, os, arch, tags, metrics, agent\_version, last\_heartbeat\_at |
| apis\_exec\_readonly | exec:propose | node\_id\*, command\*, reason\*, timeout\_sec? (1..120, 默认 30), wait\_ms? (0..30000, 默认 15000\) | 服务端硬锁 L1；命中 L2 返回 READONLY\_TOOL\_MUTATION\_DENIED；命中 L3 返回 REDLINE\_BLOCKED；L1 成功返回 exec\_id, status, exit\_code, output, truncated, duration\_ms |
| apis\_exec\_mutate | exec:propose \+ max\_risk\_level=L2 | node\_id\*, command\*, reason\*, idempotency\_key? (16..64 ASCII 安全字符), timeout\_sec?, wait\_ms? | L3 绝对阻断；apis\_oob 命中 L2 立即返回 pending\_approval、exec\_id、risk\_level、guard\_rule、guard\_reason、approval\_url、expires\_at、next\_action；client\_delegated 命中 L2 直接签发并有界等待 |
| apis\_get\_exec\_status | exec:propose 或 audit:read | exec\_id\*, output\_offset? (默认 0\) | 强归属校验：仅当 record.service\_token\_id \== current\_token.id 可见（否则统一返回 404）；支持分段读取输出 |
| apis\_cancel\_exec | exec:propose | exec\_id\* | 强归属校验：仅允许取消本人 pending\_approval 或 running 任务；running 时调用 hub.Hub.CancelCommand 触发 PGID 子进程组强杀 |
| apis\_search\_history | history:search | query\*, node\_id?, limit? (1..20, 默认 10\) | 复用 store.Sessions().Search FTS 索引；强制限定检索范围在 token.node\_scope\_ids 内，严禁跨节点泄露 |

**approval\_url 构造规范**：优先读取 `settings` 中已配置的对外站点基址（如 `agent_server_url` 或经受信代理头归一化后的 Origin），生成 `<origin>/audit?tab=external-approvals&approval=<exec_id>`，严禁拼接不可信任意 Host 头防止 Host Header Injection。

## **6.3 同构 Headless REST API（外部 Agent 域）**

* `GET  /api/v1/external/nodes`  
* `POST /api/v1/external/executions/readonly`  
* `POST /api/v1/external/executions/mutate`  
* `GET  /api/v1/external/executions/{id}`  
* `POST /api/v1/external/executions/{id}/cancel`  
* `GET  /api/v1/external/search`

## **6.4 Web 管理域新增 API（仅管理员登录态）**

* `GET  /api/v1/settings/service-tokens`（列表，仅返回 `token_prefix` 与元数据）  
* `POST /api/v1/settings/service-tokens`（创建，一次性返回 `raw_token` 与 `mcp_endpoint` 示例）  
* `POST /api/v1/settings/service-tokens/{id}/revoke`（幂等吊销，同时将该 Token 下全部 `pending_approval` 置为 `canceled` 且记原因 `token_revoked`；不物理删除保留审计外键完整性）  
* `GET  /api/v1/external-approvals`（查询外部审批单据，附 `pending_count`）  
* `POST /api/v1/external-approvals/{id}/approve`（调用 `execbus.ApproveExternal` 二次复核与下发）  
* `POST /api/v1/external-approvals/{id}/reject`（调用 `execbus.RejectExternal`）

# **7\. 模块四：SQLite Schema 演进与 Store 接口**

## **7.1 Migration 013\_service\_tokens\_and\_external\_executions**

在 `internal/server/store/migrations.go` 紧接 `version: 12` 追加 `version: 13`，所有时间字段统一为 `INTEGER`（UTC Unix 毫秒）：

```
CREATE TABLE service_tokens (
    id                 TEXT PRIMARY KEY,
    name               TEXT NOT NULL,
    actor_label        TEXT NOT NULL,
    token_hash         TEXT NOT NULL UNIQUE,
    token_prefix       TEXT NOT NULL,
    node_scope_json    TEXT NOT NULL,
    max_risk_level     TEXT NOT NULL CHECK (max_risk_level IN ('L1', 'L2')),
    l2_approval_policy TEXT NOT NULL DEFAULT 'apis_oob'
                       CHECK (l2_approval_policy IN ('apis_oob', 'client_delegated')),
    capabilities_json  TEXT NOT NULL,
    allowed_cidrs      TEXT NOT NULL DEFAULT '',
    expires_at         INTEGER NOT NULL,
    revoked_at         INTEGER,
    last_used_at       INTEGER,
    last_used_ip       TEXT NOT NULL DEFAULT '',
    created_by         TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    CHECK (max_risk_level = 'L2' OR l2_approval_policy = 'apis_oob')
);

CREATE INDEX idx_service_tokens_expires ON service_tokens(expires_at);
CREATE INDEX idx_service_tokens_revoked ON service_tokens(revoked_at);

CREATE TABLE external_executions (
    id                  TEXT PRIMARY KEY,
    origin_kind         TEXT NOT NULL CHECK (origin_kind IN ('external_mcp', 'external_rest')),
    service_token_id    TEXT NOT NULL REFERENCES service_tokens(id),
    actor_label         TEXT NOT NULL,
    tool_name           TEXT NOT NULL CHECK (tool_name IN ('apis_exec_readonly', 'apis_exec_mutate', 'rest')),
    idempotency_key     TEXT NOT NULL DEFAULT '',
    node_id             TEXT NOT NULL,
    command             TEXT NOT NULL,
    command_sha256      TEXT NOT NULL,
    reason              TEXT NOT NULL DEFAULT '',
    risk_level          TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
    guard_rule          TEXT NOT NULL DEFAULT '',
    guard_reason        TEXT NOT NULL DEFAULT '',
    approval_mode       TEXT NOT NULL CHECK (approval_mode IN ('none_l1', 'apis_oob', 'client_delegated', 'blocked')),
    status              TEXT NOT NULL CHECK (status IN (
                            'blocked', 'pending_approval', 'running',
                            'completed', 'failed', 'rejected', 'expired', 'canceled'
                        )),
    approval_expires_at INTEGER,
    approved_by         TEXT NOT NULL DEFAULT '',
    approved_at         INTEGER,
    reject_reason       TEXT NOT NULL DEFAULT '',
    exit_code           INTEGER,
    output_text         TEXT NOT NULL DEFAULT '',
    output_truncated    INTEGER NOT NULL DEFAULT 0,
    duration_ms         INTEGER NOT NULL DEFAULT 0,
    started_at          INTEGER,
    finished_at         INTEGER,
    created_at          INTEGER NOT NULL
);

CREATE INDEX idx_ext_exec_status_expires
    ON external_executions(status, approval_expires_at);
CREATE INDEX idx_ext_exec_token_created
    ON external_executions(service_token_id, created_at DESC);
CREATE INDEX idx_ext_exec_node_created
    ON external_executions(node_id, created_at DESC);
CREATE UNIQUE INDEX idx_ext_exec_idempotency
    ON external_executions(service_token_id, idempotency_key)
    WHERE idempotency_key != '';
```

**节点删除联动规则**：`NodeRepository.Delete` 事务中同步从所有未吊销 `service_tokens.node_scope_json` 移除该 node\_id，并将针对该节点的 pending\_approval 外部单据置为 canceled（原因为 `node_deleted`）。

## **7.2 store.Store 扩展接口**

* `ServiceTokens() ServiceTokenRepository`：`Create`、`GetByID`、`GetByHash`、`List`、`Revoke`、`TouchLastUsed`、`RemoveNodeFromScopes`  
* `ExternalExecutions() ExternalExecutionRepository`：`Create`、`GetByID`、`GetByIdempotencyKey`、`List`、`CountPendingApprovals`、`TransitionPendingToRunning`、`TransitionPendingToRejected`、`TransitionToCanceled`、`MarkRunningResult`、`ExpirePendingBefore`

# **8\. 模块五：统一审计聚合与前端最小改动规格**

## **8.1 审计台账聚合（GET /api/v1/audit & GET /api/v1/audit/{id}）**

* `CommandExecutionResponse` 向后兼容扩展字段：`origin_kind`、`actor_label`、`tool_name`、`approval_mode`。  
* `GET /api/v1/audit` 新增查询参数 `origin`（`all | web | external`，默认 `all`），按 `created_at DESC` 归并 `command_executions` 与 `external_executions`。

## **8.2 前端改动清单（严格遵循 .agents/rules/web-frontend.md）**

所有新增组件必须同等适配浅色与深色模式、严格遵守四色风险语义，并在移动端 `< 768px` 保证审批按钮高度 `>= 44px`（`min-h-[44px]`）与命令行区独立横向滚动（`overflow-x-auto`）：

1. **设置页 Token 管理（`web/src/pages/settings/ServiceTokensSection.tsx`）**：创建表单（支持选节点 Scope、L1/L2、选 `client_delegated` 时显示琥珀色风险提示 \+ 自动收紧有效期上限至 30 天/默认 7 天 \+ CIDR 快捷填入）、一次性明文复制与一键复制 DSH MCP JSON 配置弹窗（附 DSH `Always Allow` / `Ask Every Time` 配置提醒）、列表与一键吊销。  
2. **全局待审批角标（`web/src/layouts/AppShell.tsx`）**：复用既有 SSE 事件流新增 `external_approval.changed` 通知与重连同步，在「审计」导航旁显示琥珀色待审批计数角标。  
3. **审计页外部审批与来源标识（`AuditPage.tsx`、`ExecutionSnapshotDrawer.tsx`）**：新增「全部记录 / 外部待审批 (N) / Agent 升级审计」切换与 `?tab=external-approvals&approval=<exec_id>` 深链定位；`approval_mode === "client_delegated"` 使用独立琥珀色徽章「MCP · 客户端委托放行」。

# **9\. 安全威胁模型与强制红队回归门禁（M-01 ～ M-08）**

落盘至 `internal/server/api/security_mcp_sod_test.go` 与 `internal/server/execbus/security_execbus_test.go`，须在 `-race` 模式下 100% 通过：

| 门禁编号 | 攻击 / 异常场景 | 强制验证断言 |
| :---- | :---- | :---- |
| M-01 | 外部 Token 自提自批与越权访问管理域（SoD） | 合法 apis\_st\_ Token 访问管理/审批路由全部返回 403；Web Cookie/JWT 访问 /api/v1/mcp 与 /api/v1/external/\* 返回 401/403 |
| M-02 | Scope 越权与审批期 TOCTOU | Scope 外 node\_id 返回 403 且不落记录；pending\_approval 期间吊销 Token 或删除节点后管理员点击 approve 必须失败且 hub 调度 0 次 |
| M-03 | L3 AST 红线与混淆绕过 | 经 apis\_exec\_readonly / apis\_exec\_mutate 投喂 S1/S2 级 L3 绕过载荷（子 Shell、变量拼接、Base64 管道、NUL 字节、深嵌套 AST），100% 拦截为 blocked |
| M-04 | Web auto\_mode 权限隔离 | 目标节点 Web 会话激活 auto\_mode\_until 期间，apis\_oob Token 调 apis\_exec\_mutate 提 L2 仍必须进入 pending\_approval |
| M-05 | 跨 Token 数据窃取与历史搜索越界 | Token B 查/取消 Token A 的 exec\_id 返回 404；apis\_search\_history 绝不返回 Scope 外节点会话；CIDR 外来源 IP 返回 403 |
| M-06 | 并发竞争与审批过期清扫 | 同一 pending\_approval 并发 Approve/Reject/Cancel/Expire（-race）仅单一终态生效且最多下发 1 次；过期后后台清扫器可靠置为 expired |
| M-07 | 只读工具偷渡 L2 拦截 | L2 \+ client\_delegated Token 经 apis\_exec\_readonly 发 L2 命令，返回 READONLY\_TOOL\_MUTATION\_DENIED、hub 调度 0 次、审计落库 blocked |
| M-08 | 委托模式红线、动态工具隐藏与幂等防重 | client\_delegated 发 L3 100% 阻断；L1 Token 的 tools/list 隐藏 apis\_exec\_mutate，硬调返回 RISK\_CEILING\_EXCEEDED；同 idempotency\_key 并发 5 次仅落库 1 条、派发 1 次；同 key 换命令返回冲突 |

# **10\. 四泳道实施计划与端到端验收清单**

| 泳道 | 负责目录 | 核心交付物 | 泳道门禁命令 |
| :---- | :---- | :---- | :---- |
| Lane 1 | internal/server/store/、internal/server/api/auth\_service\_token.go、service\_tokens.go | Migration 013、Repository 实现、Token 管理 API、独立鉴权与 CIDR/限流/路由域强隔离 | go test \-race ./internal/server/store/... ./internal/server/api/... |
| Lane 2 | internal/server/execbus/、internal/server/ai/ | execbus.Bus \+ reaper.go、ai/tool\_registry.go 确定性排序、orchestrator.go 行为等价重构 | go test \-race ./internal/server/execbus/... ./internal/server/ai/... ./cmd/server/...（prefix\_stability\_test.go 零修改通过） |
| Lane 3 | internal/server/mcp/、internal/server/api/external\*.go、audit.go、cmd/server/main.go | Streamable HTTP MCP 网关（6 Tools）、Headless REST API、外部审批端点、审计聚合、M-01～M-08 红队单测与 main.go 接线 | go test \-race ./... 全量通过 \+ CGO\_ENABLED=0 go build ./cmd/server ./cmd/agent |
| Lane 4 | web/src/ | ServiceTokensSection.tsx、AppShell.tsx 待审批角标、AuditPage.tsx 外部审批队列与来源徽章、浅/深色及移动端 \< 768px 核验 | cd web && npm test && npm run build \+ WSL2 本地 DSH 直连 /api/v1/mcp 闭环验收 |

**WSL2 \+ DeepSeek Harness 最终端到端验收**：

1. 在 APIS Web 设置页分别创建 `L2 + apis_oob` 与 `L2 + client_delegated` Token，复制 MCP JSON 写入 DSH 配置。  
2. DSH 调 `apis_list_nodes` 仅看到 Scope 内节点。  
3. DSH 将 `apis_exec_readonly` 设为 `Always Allow`，连续执行 L1 只读排查直出；故意通过只读工具发 L2 命令被服务端立即阻断并引导切换工具。  
4. `apis_oob` Token 调 `apis_exec_mutate` 发起 L2 → DSH 秒收 `pending_approval` \+ `approval_url` → APIS 顶栏角标亮起 → 人工批准 → DSH 调 `apis_get_exec_status` 取回完整输出。  
5. `client_delegated` Token 调 `apis_exec_mutate` 发起 L2 → 在 DSH 原生确认弹窗点同意 → 直接执行返回结果 → APIS 审计台账标注「MCP · 客户端委托放行」。  
6. 两种 Token 投喂 L3 毁灭性命令均 100% 硬阻断并留存审计记录。

