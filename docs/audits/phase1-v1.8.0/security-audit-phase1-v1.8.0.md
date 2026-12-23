# APIS Phase 1（v1.8.0）独立零信任安全审计报告

- 审计日期：2026-12-23
- 审计基线：`v1.7.0`（`v1.7.0` tag）
- 审计目标：`HEAD = 4f03e23700e40b1713e67126d97dfcbf98b6aad6`
- 设计基线：[design-headless-kernel-mcp.md](../../designs/design-headless-kernel-mcp.md) 的 8 条硬不变量与 M-01～M-08
- 审计方式：逐行静态代码审查、调用链追踪、并发/事务核对、定向失败复现、全量实跑验证
- 审计结束后工作树中无临时测试或生产代码改动（仅本报告为新增文件）

## 1. 最终结论

## **NO-GO**

存在 **2 个 High** 级安全缺陷，分别破坏硬不变量 #3/M-03 与设计 §6.2/M-05 的 Scope 隔离：

1. **H-01**：`apis_exec_mutate` 在 `L2 + client_delegated` 下，把 Guard 明确报告为 `AST 解析失败 / 非法 NUL` 的不可判定命令当成普通 L2 命令直接置为 `running` 并调用 `hub.DispatchCommand`；`apis_oob` 审批路径的二次复核同样放行。**违背“AST 解析截断/异常一律阻断”的 fail-closed 不变量，且已实测触达 Hub（3/3 次派发）。**
2. **H-02**：`apis_search_history` 只校验会话的“当前”节点绑定。节点从会话解绑（或因节点删除级联）后，消息/标题命中没有 `node_id`，仍会被返回。**已实测：只被授权 `node_a` 的 Token 能检索出原属 `node_b` 的助手消息内容。**

因此本轮**不得签发 Phase 1 安全验收 GO**。H-01、H-02 均需修复并补充对应回归测试后重新审计。

## 2. 审计面结论

| # | 审计面 | 结论 | 摘要 |
|---:|---|---|---|
| 1 | 鉴权域物理隔离（SoD） | **PASS** | 全局 `AuthMiddleware` 先做域分派；全部管理域路径（含批处理、SSE、service-tokens、external-approvals）拒绝 `apis_st_`；外部域拒绝 Cookie/JWT，且使用独立 Service Token 中间件。 |
| 2 | 只读工具防偷渡 | **PASS** | `apis_exec_readonly` 在 Guard 后先判 L3/未知等级，再硬判“任意非 L1 → `READONLY_TOOL_MUTATION_DENIED`”；只有 L1 分支能到 Hub。L2 Token + `client_delegated` 不改变该顺序。 |
| 3 | 审批 TOCTOU 与并发竞争 | **PASS（按设计硬约束）** | 审批事务内依次重查记录状态/过期、Token 吊销/过期、Scope、命令 SHA-256、Guard 二次评估，再条件更新；`WithTx` + `MaxOpenConns(1)` 下最多一个批准者成功。事务提交后才释放并派发，无持 Go 锁 I/O、无双重派发。 |
| 4 | `auto_mode` 隔断 | **PASS** | 外部执行链路不读取任何会话或 `auto_mode_until`；真值表只依赖 Guard 等级、Token `max_risk_level` 与 `l2_approval_policy`。 |
| 5 | 跨 Token 与历史检索 | **FAIL（High）** | `GetStatus` / `CancelExternal` 所有权校验统一 404，跨 Token 正常；但历史检索存在 **H-02** 跨 Scope 泄露。 |
| 6 | 幂等与资源滥用防护 | **部分通过** | 成功路径的幂等唯一索引/竞争回查、1 MiB 请求体上限、64 KiB 输出上限、CIDR 解析、受信代理 IP 解析、限流桶驱逐均已实现；但存在 **F-03**（blocked 记录清空幂等键，见下）。 |
| 7 | `approval_url` Host Header Injection | **PASS** | 仅用已持久化且重新校验的 `agent_server_url` 或 env 默认 Origin；缺失时返回相对路径，全程不读取 `Host` / `X-Forwarded-Host` / `Forwarded`。 |
| 8 | KV Cache 前缀稳定性 | **PASS** | `prefix_stability_test.go` 与 `warmer.go` 相对 `v1.7.0` 零修改；`ToolRegistry.Definitions()` 按名称 ASCII 排序；MCP `tools/list` 同样排序。 |
| 9 | 实跑验证 | **PASS（复跑）** | 全量 Go race、静态 Go build、前端 166 个测试、TS 类型检查与 Vite build 均通过；首次满负载全量 race 出现 3 个时序性失败，单测各复跑 3 次及第二次全量 race 均通过，详见第 5 节。 |

## 3. 阻断问题（High）

### H-01 — 外部 delegated 执行对不可判定 AST 指令 fail-open

**严重级别：High**

**失败不变量**

- 硬不变量 #3：任何 AST 解析截断/异常必须阻断；不得降级放行。
- M-03：“经 `apis_exec_readonly` / `apis_exec_mutate` 投喂……NUL 字节、深嵌套 AST，100% 拦截为 blocked”。

**逐行证据**

1. Guard 对 `INVALID_NUL`、`PARSE_ERROR` 返回的是 **RiskLevelL2**，不是 L3：
   - [engine.go](../../../internal/server/guard/engine.go#L88-L101)
   - `StatusAnalysisTruncated` 与 `StatusBlockedL3` 才会在上方被判 L3（[engine.go](../../../internal/server/guard/engine.go#L79-L87)）。
2. 外部执行总线只使用 `guardRes.Level`，没有检查 `RuleID`，也没有检查异常分类：
   - Guard 调用：[bus.go](../../../internal/server/execbus/bus.go#L219-L220)
   - `L2 + L2 max_risk + client_delegated` 分支直接置为 `running`：[bus.go](../../../internal/server/execbus/bus.go#L278-L284)
   - 随后无条件进入派发：[bus.go](../../../internal/server/execbus/bus.go#L336-L345)，最终调用 `b.dispatcher.DispatchCommand`：[bus.go](../../../internal/server/execbus/bus.go#L633-L638)
3. `apis_oob` 的人工批准二次复核也只拒绝 L3/未知等级，未拒绝 ParseError/InvalidNUL：
   - [bus.go](../../../internal/server/execbus/bus.go#L415-L424)
   - 复核通过后事务置 `running`，再派发：[bus.go](../../../internal/server/execbus/bus.go#L428-L451)
4. 现有 M-03 用例没有覆盖这个分支：它只把 NUL 拼到本身已可命中 L3 的 `rm -rf /` 上，并用深包装触发截断；没有“普通命令 + NUL/语法错误”的 delegated 用例：
   - [security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L565-L578)
   - 总线层只对 **readonly** 工具测了普通混淆载荷： [security_execbus_test.go](../../../internal/server/execbus/security_execbus_test.go#L371-L392)

**复现路径**

前置：目标节点 `node_1` 在 Scope 内；Token 为 `max_risk_level=L2`、`l2_approval_policy=client_delegated`，具备 `exec:propose`。

```http
POST /api/v1/external/executions/mutate
Authorization: Bearer apis_st_<raw token>
Content-Type: application/json

{
  "node_id": "node_1",
  "command": "uptime (",
  "reason": "audit repro"
}
```

该命令不是有效 Bash AST：`mvdan.cc/sh/v3/syntax` 返回 `1:1: 'foo(' must be followed by ')'`。实际结果（定向 Go 用例，使用仓库现有 mock dispatcher）：

```text
command="uptime (" err=<nil> record_status=running approval_mode=client_delegated risk=L2 guard_rule=L2_PARSE_ERROR
command="uptime\x00; id" err=<nil> record_status=running approval_mode=client_delegated risk=L2 guard_rule=L2_INVALID_INPUT
command="echo \"unterminated" err=<nil> record_status=running approval_mode=client_delegated risk=L2 guard_rule=L2_PARSE_ERROR
malformed AST reached hub.DispatchCommand: dispatches=3
```

同样在 MCP `tools/call` 的 `apis_exec_mutate` 路径成立。若用 `apis_oob`，该记录先进入 `pending_approval`，但管理员普通批准后仍会 dispatch，因为 `verifyFn` 将上述 ParseError/NUL 当作可放行的 L2。

**影响**

Guard 明确表示“无法判定”的输入不会被硬阻断，而是以 `client_delegated` 在没有人工确认的情况下进入执行；这是控制面上的 fail-open。尚未证明所有这类输入都能在被管端的 shell 中形成有效破坏性执行（例如 NUL 通常会被 `execve` 拒绝），故定级 **High** 而非 Critical；但已确认到达 `hub.DispatchCommand`，足以否定硬不变量与 M-03。

**修复要求**

- 为 Guard `Result` 增加明确的 fail-closed 标志（或至少区分 `L2_PARSE_ERROR` / `L2_INVALID_INPUT`），并在 `ProposeExternal` 的 Level 分支之前、以及 `ApproveExternal` 的 `verifyFn` 中执行不可绕过的 `blocked` 判定。不要把 `AutoApproveBlocked` 整体当作此判定，因为它也用于合法 L2 的 web auto-mode 限制。
- 回归必须覆盖：`L2 + client_delegated` 与 `L2 + apis_oob`（含批准后）、`apis_exec_mutate`、MCP 与 REST、普通命令上追加 NUL、未闭合引号、括号错误、解析恢复仍命中的 L3。

### H-02 — 历史检索在节点解绑后泄露 Scope 外会话内容

**严重级别：High**

**失败不变量**

- 设计 §6.2 约定 `apis_search_history` 强制限定检索范围在 `token.node_scope_ids` 内，严禁跨节点泄露：[design-headless-kernel-mcp.md](../../designs/design-headless-kernel-mcp.md#L149-L151)。
- M-05：“`apis_search_history` 绝不返回 Scope 外节点会话”：[design-headless-kernel-mcp.md](../../designs/design-headless-kernel-mcp.md#L279)。

**逐行证据**

1. 当前实现只用**当前** `session_nodes` 做严格子集判断：
   - 查询候选后加载当前绑定：[service.go](../../../internal/server/mcp/service.go#L733-L742)
   - 仅当全部当前绑定都在 Token Scope 才接受：[service.go](../../../internal/server/mcp/service.go#L748-L772)
2. 命中级“防御性过滤”只对非空 `h.NodeID` 生效：
   - [service.go](../../../internal/server/mcp/service.go#L775-L795)
   - `if h.NodeID != ""` 才检查 allowedSet；空 NodeID 直接 append。
3. 搜索索引中 title / user / assistant 文档的 `node_id` 永远写入空串：
   - 迁移触发器 title： [migrations.go](../../../internal/server/store/migrations.go#L274-L279)
   - 迁移触发器 user/assistant： [migrations.go](../../../internal/server/store/migrations.go#L297-L303)
   - FTS 命中扫描直接使用 `node_id`：[sqlite_search.go](../../../internal/server/store/sqlite_search.go#L817-L821)
   - title/message 构造的 `SessionSearchHit` 不设置 NodeID： [sqlite_search.go](../../../internal/server/store/sqlite_search.go#L925-L930)、[sqlite_search.go](../../../internal/server/store/sqlite_search.go#L988-L994)
4. 解绑节点（`Sessions().RemoveNode`）或删除节点（`nodes` 外键 CASCADE 删除 `session_nodes`，消息仍保留）不会删除历史消息。之后“当前绑定”从 `{node_a,node_b}` 变成 `{node_a}`，严格子集检查反而通过；消息命中因 NodeID 为空而被放行。

**复现路径（MCP 实测）**

1. 用管理员创建节点 `node_a`、`node_b`，创建会话 `sess_audit_history` 并同时绑定两个节点。
2. 会话中加入一条 assistant 消息：`history_marker_secret from out-of-scope node_b`。
3. 从会话移除 `node_b`（等价生产路径：`DELETE /api/v1/sessions/{id}/nodes/node_b`；或删除 `node_b` 触发 CASCADE）。
4. 创建仅 Scope `node_a`、具备 `history:search` 的 Agent Service Token。
5. 调用：

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "tools/call",
  "params": {
    "name": "apis_search_history",
    "arguments": {"query": "history_marker_secret"}
  }
}
```

实际响应关键字段：

```json
{
  "items": [{
    "session_id": "sess_audit_history",
    "node_ids": ["node_a"],
    "match_count": 1,
    "matches": [{
      "match_type": "assistant",
      "snippet": "history_marker_secret from out-of-scope node_b"
    }]
  }],
  "total_sessions": 1,
  "total_hits": 1
}
```

响应中的 `node_ids` 甚至只显示 `node_a`，但检索内容明确来自原 `node_b`。现有 M-05 用例只构造“当前”混合会话 `sess_mix_ab` 和空绑定会话，没有解绑/删除节点后的历史会话用例：

- [security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L793-L829)

**影响**

Token 的 node Scope 在节点解绑、节点下线删除或管理员缩减会话节点后不能保护历史消息/标题内容。持 `history:search` 的 Scope 内调用方可读取原 Scope 外节点的排障摘要、命令说明或敏感文本，属于跨 Scope 机密性泄露。

**修复要求**

- 历史检索必须对每个命中建立权威节点归属，而不能仅依赖当前会话绑定。可为消息/标题的搜索文档持久化“当时绑定的节点集合/Scope 快照”，或在外部检索中只返回有明确 `node_id` 且在该 Scope 内的 command 命中并拒绝空 NodeID 的 title/message 命中。
- 重新扫描会话节点变更（解绑/删除）后的搜索路径，补充“当前混合会话、解绑后、节点删除后、标题命中、消息命中、MCP 与 REST”回归。

### F-03 — blocked 记录清空幂等键（Medium，非本轮 High 阻断项）

**严重级别：Medium**

- [bus.go](../../../internal/server/execbus/bus.go#L303-L306) 对所有 `blocked` 记录执行 `execRec.IdempotencyKey = ""`。
- 幂等查询按 `(service_token_id, idempotency_key)` 精确匹配：[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L3278-L3296)，唯一索引也排除空键（[migrations.go](../../../internal/server/store/migrations.go#L537-L539)）。
- 因此同一 Token 用同一 `idempotency_key` 先提交一个被阻断命令，再用该 key 换一个不同命令，不会返回 `IDEMPOTENCY_CONFLICT`，而会创建新的执行记录并可能派发；同一 blocked 命令也可无限重复落库。
- 已有 M-08 用例只验证了成功执行后的同 key 冲突，没有覆盖 blocked 前置记录。
- 这不造成越权执行（新命令仍须通过风险裁决），但违反“相同幂等键复用不同工具/节点/命令 → 冲突”的契约，并削弱重试语义与审计键稳定性。建议保留 blocked 记录的幂等键，或使用单独的幂等占位表。

## 4. 通过/需说明面的代码证据

### 4.1 SoD（PASS）

- 所有业务路由统一注册在 `RegisterRoutes`，管理、批处理、审批、SSE 等路由均位于 `/api/v1/*`：[server.go](../../../internal/server/api/server.go#L598-L702)。
- 生产 `http.Server.Handler` 是 `apiSrv.AuthMiddleware(mux)`：[main.go](../../../cmd/server/main.go#L454-L457)；`Handler()` 同样统一包装：[server.go](../../../internal/server/api/server.go#L719-L723)。
- 域分派顺序：畸形路径先 400；外部域先进入独立 `stAuth.middleware`；其余路由才检查 `isServiceTokenBearer` 并返回 403；Cookie/JWT 管理认证只在 Service Token 拒绝之后：[auth.go](../../../internal/server/api/auth.go#L1361-L1445)。
- 外部域边界严格限定为 `/api/v1/mcp`（含子路径）与 `/api/v1/external/`（连带斜杠），`external-approvals` 因连字符归管理域：[auth_service_token.go](../../../internal/server/api/auth_service_token.go#L150-L157)。
- 外部中间件只接受 `Authorization: Bearer apis_st_...`；Cookie 非空直接 403，JWT 直接 403，管理路由统一 403 `SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE`：[auth_service_token.go](../../../internal/server/api/auth_service_token.go#L451-L557)。
- SSE `/api/v1/events` 在管理路由注册，全局中间件覆盖：[server.go](../../../internal/server/api/server.go#L690-L691)。
- 结论：管理/审批（含 `approvals/batch`、`external-approvals`、settings/service-tokens、upgrades 批处理、SSE）均无 `apis_st_` Bearer 入口；外部域无 Cookie/JWT 入口。

### 4.2 只读工具（PASS）

- 服务入口固定传 `store.ExternalToolExecReadonly`：[service.go](../../../internal/server/mcp/service.go#L380-L389)。
- 总线判定顺序：L3/未知等级 → blocked；`Tool==readonly && Level!=L1` → blocked；之后才进入 L1 派发分支：[bus.go](../../../internal/server/execbus/bus.go#L246-L301)。
- `ExecReadonlyInput` 不接受 `idempotency_key`（字段只有 node/command/reason/timeout/wait）：[service.go](../../../internal/server/mcp/service.go#L95-L112)；REST/MCP 解码均拒绝未知字段，因此不能借幂等重放切回已存在的 mutate 记录。
- M-07 用例确认 L2 + `client_delegated` 的 MCP 与 REST readonly 调用均返回 `READONLY_TOOL_MUTATION_DENIED` 且 dispatch=0：[security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L983-L1036)。
- 说明：H-01 只影响 `apis_exec_mutate`；readonly 即使遇到 ParseError/NUL 也会在非 L1 分支被阻断，不能据此误判 readonly 也有同漏洞。

### 4.3 TOCTOU / 事务（PASS）

- `ApproveExternal` 先构造纯 CPU `verifyFn`（哈希一致、Guard 非 L3、readonly、L1 上限），再由 `TransitionPendingToRunning` 在同一个 SQLite 事务内执行：[bus.go](../../../internal/server/execbus/bus.go#L389-L452)。
- Store 事务内顺序：读 pending → 查过期 → 查 Token 吊销/过期 → 查 Scope → 调 `verifyFn` → 条件 UPDATE `status='running' ... WHERE status='pending_approval' AND approval_expires_at > now`；受影响行 0 则报错：[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L3418-L3517)。
- 并发控制底座：`MaxOpenConns(1)`（[sqlite.go](../../../internal/server/store/sqlite.go#L47)）与 `WithTx` 的 Begin/Rollback/Commit 包装（[sqlite.go](../../../internal/server/store/sqlite.go#L148-L166)）；提交后才通知 SSE、再 `dispatchRunning`，Hub 派发在事务外：[bus.go](../../../internal/server/execbus/bus.go#L443-L451)。
- Token 吊销事务会同时将 pending 记录置 canceled（[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L2976-L3024)）；节点删除事务删除节点、从活跃 Token Scope 剔除、取消该节点 pending（[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L391-L423)）。
- 取消/批准竞争通过 `b.mu` 保护的内存 tombstone 与 `inflight.dispatched` 协调，只有派发完成后才允许后续取消，防止双重派发：[bus.go](../../../internal/server/execbus/bus.go#L487-L560)、[bus.go](../../../internal/server/execbus/bus.go#L593-L689)。

### 4.4 `auto_mode` 隔断（PASS）

- `execbus` 无任何 `Sessions()` / `AutoModeUntil` / `auto_mode_until` 读取；外部入口只使用 `store.ExternalExecutions()`、`ServiceTokens()`、Guard、Dispatcher。
- 外部真值表分支只读取 `guardRes.Level` 和 Token 三属性：[bus.go](../../../internal/server/execbus/bus.go#L246-L301)。
- M-04 Web auto-mode 激活后，外部 `apis_oob` L2 仍进入 pending、dispatch=0：[security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L618-L677)。

### 4.5 跨 Token（PASS，历史检索除外）

- `GetStatus` 先取记录，再严格比较 `ServiceTokenID == callerTokenID`，否则返回包装后的 `ErrNotFound`：[bus.go](../../../internal/server/execbus/bus.go#L565-L589)；Service 层把 `ErrNotFound` 统一映射为 404/NOT_FOUND：[service.go](../../../internal/server/mcp/service.go#L488-L505)。
- `CancelExternal` 同样在所有权比较后才进入状态流转；不存在或非本人均 `ErrNotFound`：[bus.go](../../../internal/server/execbus/bus.go#L487-L511)。
- `SearchHistory` 的所有计数（`total_sessions`、`total_hits`）均由过滤后的组/命中重新计算，未使用全局计数，当前混合会话不会形成存在性 oracle；其历史解绑漏洞见 H-02：[service.go](../../../internal/server/mcp/service.go#L707-L821)。

### 4.6 资源与限流（要求项 PASS）

- MCP 请求体硬上限 1 MiB：`MaxRequestBodyBytes = 1 << 20`，`http.MaxBytesReader` 并返回 413：[handler.go](../../../internal/server/mcp/handler.go#L18-L21)、[handler.go](../../../internal/server/mcp/handler.go#L73-L86)。
- 外部 REST 解码同样用 `MaxBytesReader(..., mcp.MaxRequestBodyBytes)`：[external.go](../../../internal/server/api/external.go#L208-L238)。
- 输出硬上限 64 KiB，UTF-8 安全截断并标记 `truncated`：[types.go](../../../internal/server/execbus/types.go#L15-L39)、[bus.go](../../../internal/server/execbus/bus.go#L1147-L1205)。
- CIDR 创建时 `netip.ParsePrefix` 规范化、去重、排序（[service_tokens.go](../../../internal/server/api/service_tokens.go#L392-L415)）；鉴权时逐项解析，损坏的持久化项 fail-closed（[auth_service_token.go](../../../internal/server/api/auth_service_token.go#L191-L217)）。
- 代理 IP 只有在 `TrustProxyHeaders=true` 且直连 peer 位于解析后的 `TrustedProxyCIDRs` 时才可信；XFF 按 wire order 从右向左走受信代理，配置为空时 fail-closed：[auth.go](../../../internal/server/api/auth.go#L326-L355)、[auth.go](../../../internal/server/api/auth.go#L1255-L1338)。
- 失败限流器有 10000 桶上限、idle TTL sweep 与 oldest 驱逐；锁过期重置容量：[auth_service_token.go](../../../internal/server/api/auth_service_token.go#L24-L33)、[auth_service_token.go](../../../internal/server/api/auth_service_token.go#L281-L368)。`lastTouched` 也有 sweep 上限逻辑：[auth_service_token.go](../../../internal/server/api/auth_service_token.go#L402-L449)。
- 残余加固建议（非本轮硬不变量）：成功 Token 请求没有并发/配额限流，`command`/`reason` 只受 1 MiB 请求体总上限约束，单个有效 Token 可重复写入较大审计记录并制造 Hub 队列压力。建议增加每 Token 的 in-flight/速率/quota。

### 4.7 `approval_url`（PASS）

- 构造路径只取 `approvalBaseURL(ctx)`，并 `url.QueryEscape(execID)`：[service.go](../../../internal/server/mcp/service.go#L248-L260)。
- `approvalBaseURL` 仅读取持久化的 `agent_server_url` 或 env 默认值，缺失时返回相对路径：[service_tokens.go](../../../internal/server/api/service_tokens.go#L327-L345)。
- `loadPersistedAgentServerURL` 读后再次 `normalizeAgentServerURL` 校验（[settings.go](../../../internal/server/api/settings.go#L480-L499)）；env 默认也经同一规范化（[settings.go](../../../internal/server/api/settings.go#L504-L530)）。
- 全链路没有 `r.Host`、`X-Forwarded-Host`、`Forwarded` 输入；对应定向用例在恶意 Host/XFH/XFP 下返回相对路径或受信 Origin：[security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L1235-L1308)。

### 4.8 KV Cache 前缀稳定性（PASS）

- `git diff --exit-code v1.7.0..HEAD -- internal/server/ai/prefix_stability_test.go internal/server/ai/warmer.go`：**无差异**。
- `ToolRegistry.Names()` / `Definitions()` 对名称 `slices.Sort` 后输出定义：[tool_registry.go](../../../internal/server/ai/tool_registry.go#L101-L140)。
- 编排循环把原来的单工具切片换成 `o.tools.Definitions()`：[orchestrator.go](../../../internal/server/ai/orchestrator.go#L1726-L1731)；默认注册的仍是同一个 `newExecuteCommandTool(orch)`，`Definition()` 返回 `ExecuteCommandToolUnified()`：[tool_registry.go](../../../internal/server/ai/tool_registry.go#L151-L161)。
- MCP 工具目录同样按名称 ASCII 排序：[tools.go](../../../internal/server/mcp/tools.go#L183-L229)。
- 第二次全量 `go test -race -count=1 ./...` 通过，包含全部前缀稳定性测试。

## 5. 实跑验证记录

| 命令 | 结果 | 备注 |
|---|---|---|
| `go test -race -count=1 ./...` | **PASS**（第二次全量复跑） | 覆盖所有 Go 包。第一次满负载全量运行有 3 个时序性失败：`internal/agent/client` 的 `TestM1_HalfOpenDetection_ReconnectsToRealHub`、`internal/server/ai` 的 `TestBatch4_R09_ConcurrentRemoveNodeAndSubmitApproval_ZeroPostRemovalDispatch`、`internal/server/hub` 的 `TestHeartbeatTimeoutAndRelayLostLinkage`。三个用例分别独立复跑 3 次均 PASS；第二次全量复跑全部 PASS。失败包均不属于 Phase 1 新增改动面（agent/client、hub），`server/ai` 改动仅为工具注册表接缝。 
| `CGO_ENABLED=0 go build ./cmd/server ./cmd/agent` | **PASS** | 静态（CGO 关闭）构建通过，无输出、exit code 0。 |
| `cd web && npm test` | **PASS** | 166 tests / 44 suites 全通过。 |
| `cd web && npm run build` | **PASS** | `tsc --noEmit && vite build` 成功；首次在宿主默认 `%TEMP%` 遇到 esbuild 临时文件 Access Denied，改用仓库内可写 TEMP 复跑成功，非源码错误。 |

定向失败复现（审计期间临时测试，已删除，不修改仓库）：

- H-01：`go test -race -count=1 -run TestAuditReproDelegatedMalformedCommandFailOpen -v ./internal/server/execbus` → 失败，记录 `running/client_delegated` 与 `dispatches=3`。
- H-02：`go test -race -count=1 -run TestAuditReproHistoricalRemovedNodeSearchLeak -v ./internal/server/api` → 失败，MCP 响应包含 `out-of-scope node_b` 的消息片段。

## 6. 红队门禁 M-01～M-08 结论

| 门禁 | 结论 | 说明 |
|---|---|---|
| M-01 SoD | PASS | 全局中间件域分派正确；管理路由含批处理/SSE 无 Token 入口；外部域拒绝 Cookie/JWT。 |
| M-02 Scope/TOCTOU | PASS | 顺序复现吊销、删除节点后批准均失败且 0 派发；事务内复核完整。 |
| M-03 L3/AST 混淆 | **FAIL** | 正式 M-03 用例通过，但 H-01 的 ParseError / 独立 NUL 在 `apis_exec_mutate` + delegated 下未被阻断并触达 Hub；门禁覆盖不足。 |
| M-04 auto_mode | PASS | 外部路径不读取会话 auto_mode；OOB 仍 pending。 |
| M-05 跨 Token/历史 | **FAIL** | 跨 Token 404 正确；H-02 的解绑历史消息泄露未覆盖且实测可复现。 |
| M-06 并发审批/过期 | PASS | Store 事务条件更新 + 取消 tombstone + reaper；全量 race 与对应测试通过。 |
| M-07 readonly 偷渡 | PASS | L2 + client_delegated 仍返回 `READONLY_TOOL_MUTATION_DENIED`，0 派发，blocked 落库。 |
| M-08 委托红线/工具裁剪/幂等 | PASS（字面用例）；补充 F-03 | delegated L3、动态裁剪、5 并发幂等均通过；blocked 前置记录清空幂等键是补充发现的 Medium 偏差。 |

## 7. 整改顺序与复审门槛

1. 修复 H-01：Guard 失败闭合分类进入外部总线与审批复核；新增 delegated/oob 下 ParseError、NUL 的 MCP/REST 回归，并断言 `hub.DispatchCommand` 计数为 0。
2. 修复 H-02：对消息/标题命中实施真实节点 Scope 归属，不得依赖当前绑定子集；新增“解绑/删除节点后历史消息/标题搜索”回归，断言 Scope 外内容绝不进入响应及各计数。
3. 修复 F-03 幂等键清空（或明确产品例外并更新设计/门禁，不可默许契约偏差）。
4. 重新执行：`go test -race -count=1 ./...`、`CGO_ENABLED=0 go build ./cmd/server ./cmd/agent`、`cd web && npm test && npm run build`，并要求全量 race 稳定通过。
5. H-01/H-02 修复且回归通过前，维持 **NO-GO**。
