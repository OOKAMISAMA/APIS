# APIS v1.14.0 用量分析（Usage Analytics）独立红队安全审计报告

## 1. 元信息与最终签发裁决

| 项目 | 内容 |
| --- | --- |
| 审计对象 | APIS `HEAD` = `dfa8c62`（`v1.13.0-2-gdfa8c62`，`feat(...): implement v1.14.0 Usage Analytics platform`） |
| 审计范围 | Usage Analytics 全栈改动：Lane A（指纹/存储/Migration 021）、Lane B（异步遥测与三大埋点/H-03 停机）、Lane C（HTTP API 与鉴权）、Lane D（Web 前端与路由） |
| 审计日期 | 2026-12-29（Asia/Shanghai） |
| 审计角色 | 独立零信任红队审计员（DSH Red Team Auditor） |
| 工作树纪律 | 开始前与结束后 `git status --short` 均为空；仅新增本报告，未修改任何源码且已清理全部临时探针文件 |
| 工具链 | Go `go1.27.5 windows/amd64`；Node `v24.15.0`；npm `11.12.1` |
| 最终签发裁决 | **NO-GO — 不可签发 v1.14.0** |

> **最终签发裁决：NO-GO。**
>
> 阻塞项为 **H-01**：MCP 遥测在能力/作用域校验之前，将请求方可控且无长度上限的 `node_id` 写入 `tool_usage_events` 与长期保留的 `tool_usage_daily`。任意有效 Service Token（包括只读、无 `history:search` 能力的 Token）即可通过被拒绝的 `apis_search_history` 调用持续放大 SQLite/WAL 存储并污染排行数据。已通过独立探针实测：被拒绝的调用仍捕获并落库 100,000 字节 `node_id`。
>
> 此外，全量 `go test -race -count=1 ./...` 未全绿：`internal/server/ai/usage` 的 H-03 高并发零丢失停机测试在并行负载下因 5s drain 预算超时失败（单独复跑通过），`internal/agent/relay` 出现一个与本改动无关的偶发超时（单独复跑通过）。详见 M-03 与第 6 节。

---

## 2. 审计方法与基线

### 2.1 实测门禁结果

| 命令 | 结果 | 说明 |
| --- | --- | --- |
| `go test -race -count=1 ./...` | **FAIL（exit 1）** | 27 个包通过，2 个失败：`internal/server/ai/usage`（H-03 停机超时，在范围内）与 `internal/agent/relay`（偶发连接回收超时，范围外，复跑通过） |
| `go test -race -count=1 -run TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown ./internal/server/ai/usage` | PASS（3.44s） | 单独复跑通过；第二次 `-count=2` 亦 PASS（合计 7.276s） |
| 无 race 同测试 | PASS（0.10s） | 生产无 race 开销时 flush 速度远快于 5s |
| `npm test`（`web/`） | **PASS** | 324 tests / 324 pass / 0 fail |
| `npx tsc --noEmit`（`web/`） | PASS（exit 0） | 类型检查通过 |
| `npm run build`（`web/`） | PASS | 需将 `TEMP/TMP` 指向可写目录；首次失败为宿主 esbuild 临时文件 `Access is denied` 环境问题，非代码问题 |
| 全量 race 中安全相关包 | PASS | `cmd/server`、`internal/server/api`（含 SEC-UA-01..04、SEC-TU05）、`store`、`execbus`、`mcp`、`guard/l3` 均通过 |

完整全量 `-race` 失败行：

```text
--- FAIL: TestMaxConnectionsLimit_AndRecovery (2.21s)
    relay_test.go:438: timed out after 2s waiting for: ActiveConnections drops to 2
FAIL    github.com/OOKAMISAMA/APIS/internal/agent/relay  25.530s

--- FAIL: TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown (7.17s)
    tool_recorder_test.go:199: Shutdown failed: token usage recorder shutdown incomplete: tool usage recorder: context deadline exceeded
FAIL    github.com/OOKAMISAMA/APIS/internal/server/ai/usage  25.898s
```

### 2.2 对抗性探针与独立复现

探针采用仓库内临时 `package main` 与临时 API 测试文件执行，验证后已全部删除。关键实测结果：

| 探针 | 实测结果 |
| --- | --- |
| `ExtractCommandKey` 混淆/参数泄漏矩阵 | `kubectl -n secret-ns get pods` → `kubectl get`；`kubectl -n secret-ns ... --token sk-live-secret-998877 get pods` → `kubectl get`；`env -S 'AWS_SECRET=... docker logs ...'` → `docker logs`；`$(cat /etc/shadow)` → `unknown`；超长命令 → `docker logs`。**但** `kubectl --v 6 get pods` → `kubectl 6`，`kubectl --profile prod-secret get pods` → `kubectl prod-secret`，`service billing-api status` → `service billing-api`，`git --super-prefix secrets status` → `git secrets` |
| `RecordToolUsageBatch` 二次兜底 | 直接传入 `CommandKey="sk-live-secret-998877"`、`"10.244.12.88"`、`"kubectl secret-ns"` 均被原样接受并可通过 `GetToolTopCommands` 读回；仅含空格/引号/斜杠的原始命令才降级为 `other` |
| 全部 `/api/v1/usage/*` 路由鉴权 | 实际共 **11** 个路由（含既有 `/api/v1/usage/events`）：逐路由验证未认证 → `401`、有效 Service Token → `403`、Web Admin JWT → 非 401/403 |
| 日期跨度边界 | `/api/v1/usage/summary?range=custom&from=2024-01-01T00:00:00Z&to=2025-01-01T00:00:00Z`（闰年精确 366 天）返回 `200`；日期型 9 个端点对 `365d+1d` 返回 `400` |
| SQL 注入 | 既有 `TestSecUA02` 等探针全部通过；所有用户输入均为占位符绑定，`group_by`/`origin`/`tool_category` 严格白名单，`limit` 参数化并 clamp |
| 溢出饱和 | 既有 `TestToolUsage_SaturatingInt64AntiOverflow` 在全量 race 中通过；SQL UPSERT 使用 `MAXINT - excluded` 判定并饱和 |
| P95 查询计划 | SQLite `EXPLAIN QUERY PLAN`：`SEARCH tool_usage_events USING INDEX idx_tool_usage_events_cmd_status (day_utc>? AND day_utc<?)` + **`USE TEMP B-TREE FOR ORDER BY`** |
| MCP 未授权遥测写入 | 无 `history:search` 能力的有效 Service Token 调用 `SearchHistory(NodeID=100000×'A')`：返回 `CAPABILITY_FORBIDDEN`，但事件仍被捕获（`status=error`、`error_code=permission_denied`、`node_id_len=100000`）；经真实 repository 落库后 `GetToolTopNodes` 读回 `node_id_len=100000`、`node_name_len=100000` |
| XSS / 开放重定向 | `web/src` 无 `dangerouslySetInnerHTML` 等危险 sink；`resolveLegacyAuditTokenRedirect` 固定返回 `/usage?...` 并用 `URLSearchParams` 编码；下钻 URL 均为固定相对路径 + 编码参数 |

### 2.3 重点审阅文件

- Lane A：`internal/guard/l3/fingerprint.go`、`fingerprint_test.go`、`internal/server/store/migrations.go`、`sqlite_tool_usage.go`、`sqlite_token_usage.go`、`models.go`、`repository.go`
- Lane B：`internal/server/ai/usage/tool_recorder.go`、`internal/server/execbus/bus.go`、`reaper.go`、`internal/server/ai/tool_registry.go`、`orchestrator.go`、`internal/server/mcp/service.go`、`cmd/server/main.go`
- Lane C：`internal/server/api/usage.go`、`server.go`、`security_usage_analytics_test.go`、`usage_api_test.go`、`usage_tools_api_test.go`
- Lane D：`web/src/api/usage.ts`、`web/src/lib/api.ts`、`web/src/pages/audit/AuditPage.tsx`、`web/src/pages/usage/*`、`web/src/pages/audit/externalApprovalHelpers.ts`

---

## 3. 发现清单（按严重级别）

### Critical

无。

### High

#### H-01 任意 Service Token 可通过未校验的 `node_id` 造成用量表无界持久化写入（资源耗尽 / 遥测投毒）

**位置**

- `internal/server/mcp/service.go:802-812`：`SearchHistory` 在 `defer`（第 808 行）中先记录 `strings.TrimSpace(in.NodeID)`，第 810 行才执行 `requireTokenCapability`。
- `internal/server/mcp/service.go:1157-1174`：`DelegateTriage` 同样在能力校验前（第 1164-1170 行）将 `in.NodeIDs[0]` 写入遥测。
- `internal/server/api/external.go:196-200`：REST handler 将查询参数 `node_id` 原样传入 Service，无长度/字符集限制。
- `internal/server/store/sqlite_tool_usage.go:95-213`：`normalizeToolUsageEvent` 仅对 `ToolName` 截断 64 字节，对 `NodeID`（第 200 行）与 `SessionID`（第 199 行）只做 `TrimSpace`，无上限。
- `internal/server/store/migrations.go:947-964`、`974-990`：`tool_usage_daily` 的 PRIMARY KEY 包含 `node_id`，且 `PruneToolUsageEvents`（`sqlite_tool_usage.go:408-440`）只清理 `tool_usage_events`，日聚合表永久保留。
- 生产装配：`cmd/server/main.go:348,499` 将真实 `ToolUsageRecorder` 传入 ExecBus；`mcp/service.go:374-377` 自动继承。

**根因**

遥测记录的 `node_id` 字段来自请求输入，且在鉴权/能力校验和输入校验之前就生成事件；存储层又未对该字段执行长度与字符集约束。任意有效 Service Token 都能让被拒绝的请求产生真实落盘写入。

**复现路径**

1. 使用任意有效 Service Token（仅含 `nodes:read`、无 `history:search` 即可）。
2. 发送（HTTP 请求行上限约 1 MiB，100 KB 可稳定通过）：

```http
GET /api/v1/external/search?q=x&node_id=AAAAAAAA...（100000 个 A） HTTP/1.1
Host: <apis>
Authorization: Bearer apis_st_...
```

3. 接口返回 `403 CAPABILITY_FORBIDDEN`，但 `defer` 仍将 `node_id_len=100000` 的事件写入 `tool_usage_events` 与 `tool_usage_daily`。
4. 通过 JSON-RPC `/api/v1/mcp` 调用 `apis_search_history`（请求体上限 1 MiB），或用只读 Token 调用 `apis_delegate_triage` 传入单个超长 `node_ids[0]`，效果相同。
5. 每次换用不同 `node_id` 即新增一个永久日聚合主键行；有效 Token 无每 Token 速率限制（`auth_service_token.go:451-558` 仅对无效尝试限流）。

**实测证据**

临时探针输出：

```text
MCP SearchHistory (token lacking history:search) err = CAPABILITY_FORBIDDEN: service token lacks required capability "history:search"
CAPTURED MCP EVENT: tool=apis_search_history status=error error_code=permission_denied node_id_len=100000
STORED TOP NODE: node_id_len=100000 node_name_len=100000 calls=1 deleted=true
```

**影响**

- 可用重复请求持续放大 SQLite 数据库、WAL 与索引体积；`tool_usage_daily` 不随 30 天 TTL 清理，属于永久性存储消耗，最终可耗尽磁盘并导致服务不可用。
- 污染 `top-nodes` 等排行（返回超大字符串），并绕过 Service Token 能力边界产生写副作用；被拒绝的调用本不应携带用户输入进入长期分析表。

**严重级别理由**

持有低权限/只读有效 Service Token 即可远程、低复杂度、无交互持续写入持久化存储，可用性影响高；同时跨越 `history:search`/`triage:delegate` 能力校验边界。评为 **High**。

**修复建议**

1. `recordMCPToolUsage` 仅接收已校验的节点标识（或与 `parseUsageNodeID` 一致的 128 字节上限），对拒绝/非法请求记录空 `node_id`。
2. 在 `normalizeToolUsageEvent` 对 `NodeID`、`SessionID` 强制长度上限（如 128 字节）和字符集白名单；超限事件拒绝或截断。
3. 将能力/作用域校验前移到任何携带请求输入的遥测字段生成之前。
4. 为有效 Service Token 增加按 Token 的速率限制与请求体/URL 长度限制。
5. 增加回归测试：超长 `node_id` 即使请求被 403，也不得使 `tool_usage_events` / `tool_usage_daily` 产生超限字段或新增长期主键行。

---

### Medium

#### M-01 L3 命令指纹在未登记“带值 flag”与 `service` 场景下泄漏参数/凭据

**位置**

- `internal/guard/l3/fingerprint.go:61-175`：`subcommandWhitelist` 的带值 flag 集合不完整；第 77-85 行为 `kubectl`，第 163 行为 `service`。
- `internal/guard/l3/fingerprint.go:228-232`：命中白名单后直接按“第一个非 `-` 参数”拼装 `<cmd> <subcmd>`。
- `internal/guard/l3/fingerprint.go:240-258`：`extractSubcommand` 对未知选项不做 fail-closed 处理。
- 写入路径：`internal/server/execbus/bus.go:1359-1390`（`l3.ExtractCommandKey(exec.Command)` 位于 1383）与 `internal/server/ai/orchestrator.go:2920-2944`。

**复现路径与实测输出**

```text
kubectl --v 6 get pods                  => "kubectl 6"
kubectl --profile prod-secret get pods  => "kubectl prod-secret"
kubectl -o json get pods                => "kubectl json"
service billing-api status              => "service billing-api"
git --super-prefix secrets status       => "git secrets"
```

对于任何未登记在 `longVal`/`shortVal` 中的带值全局 flag（例如某些版本接受 `--username`/`--password` 或 `--selector`），后续参数同样会被当作子命令小写写入 `command_key`；若该值由可读字符集组成，即进入 `tool_usage_daily` 的长期聚合行。既有安全测试仅覆盖了登记过的 `--token`/`-n`/`-u` 等 flag，未覆盖未登记的值参数。

**影响**

违反设计文档“绝不将任何参数/凭据写入统计表”的零敏感信息承诺；造成参数泄漏、高基数指标污染与长期留存（`tool_usage_daily` 不清理）。

**修复建议**

- 为每个白名单 CLI 维护“子命令动词白名单”（如 kubectl: get/describe/logs/exec/apply/delete/...），只有命中动词白名单才扩展为两段指纹。
- 补全常见值参数（`kubectl`：`-o/--output`、`--username`、`--password`、`--profile`、`--profile-output`、`--selector`、`--field-selector`、`--v`、`--vmodule`、`--tls-server-name`；`git`：`--super-prefix` 等）。
- 对无法判定是否带值的未知选项采取 fail-closed：仅返回 `<cmd>`，不要把后继参数当子命令。
- `service` 改为动词白名单（start/stop/restart/status/...），不要把服务名当 subcommand。
- 增加以 `sk_live_...`/`prod-secret`/IP/路径为参数的对抗用例，断言输出仅含白名单动词。

#### M-02 P95 明细查询使用临时 B-Tree 全排序，且占用单连接、无请求超时，可阻塞全局 SQLite

**位置**

- `internal/server/store/sqlite_tool_usage.go:495-535`：先 `COUNT(1)`，再 `ORDER BY duration_ms ASC LIMIT 1 OFFSET ?`。
- `internal/server/store/migrations.go:965-973`：无 `duration_ms` 相关索引。
- `internal/server/store/sqlite.go:50-53`：`db.SetMaxOpenConns(1)`，全局读写共享唯一连接。
- `internal/server/store/sqlite.go:200-220`：`WithReadTx` 在整段查询期间持有该连接上的只读事务。
- `internal/server/api/usage.go:1175-1188`：直接传入 `r.Context()`，无查询超时中间件；全仓库未发现 `TimeoutHandler`/`r.Context()` deadline 包装。

**实测证据**

```text
P95 QUERY PLAN:
  SEARCH tool_usage_events USING INDEX idx_tool_usage_events_cmd_status (day_utc>? AND day_utc<?)
  USE TEMP B-TREE FOR ORDER BY
```

**影响**

- 对 30 天窗口内大量事件（或新部署不满 30 天时 90 天窗口命中全部事件）执行 `ORDER BY duration_ms` 需将全部匹配行排序；在 `MaxOpenConns(1)` 下会阻塞同一连接上的所有其他查询与遥测批量写入，造成 API 停顿、collector 写超时/丢弃，并拉长 WAL 快照生命周期。
- 该查询可由已认证 Web Admin 的普通 `GET /api/v1/usage/tools/summary` 触发，页面默认 90d/30d 切换即可触发（仅在事件数不低于日汇总总数时不降级）。
- 不是跨租户/未认证 DoS，但属于可被低复杂度远程触发的资源耗尽面，评为 **Medium**。

**修复建议**

- 增加覆盖索引（如 `(day_utc, duration_ms)`，视筛选维度增加 `origin/tool_category`），避免临时 B-Tree 排序。
- 或在写入时维护 P95 桶/直方图/近似分位，避免每次 summary 扫描明细表。
- 增加显式 `context.WithTimeout`（如 2-3s）并设定 `eventsCount` 阈值，超过则优雅降级为 `null`。
- 考虑为读查询使用独立只读连接池（单写连接 + 多读连接）以避免长读阻塞写入。

#### M-03 H-03 停机排空固定 5s 预算在全量 `-race` 并行负载下超时（已实测失败）

**位置**

- `internal/server/ai/usage/tool_recorder.go:16-25`（`DefaultToolWriteTimeout = 5s` 等）、`261-313`（`Shutdown`）、`389-405`（写事务超时）。
- `cmd/server/main.go:718-740`：`ToolUsageShutdown` 使用共享 `budgets.Usage`（默认 5s）；超时返回 `ErrShutdownIncomplete` 后跳过 `StoreClose`。
- `internal/server/ai/usage/tool_recorder_test.go:147-219`：800 条事件 + 5s 停机预算。

**实测证据**

全量 `go test -race -count=1 ./...` 中：

```text
--- FAIL: TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown (7.17s)
    tool_recorder_test.go:199: Shutdown failed: token usage recorder shutdown incomplete: tool usage recorder: context deadline exceeded
```

单独复跑：

```text
go test -race -count=1 -run TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown ./internal/server/ai/usage
PASS (3.44s)

go test -race -count=2 同测试
PASS (两次均通过，总 7.276s)

无 race：PASS (0.10s)
```

**影响**

- 并发模型本身未发现 send-on-closed-channel 或死锁（`Record` 持 `RLock` 发送、`Shutdown` 持 `Lock` 关闭队列；探针与既有竞态测试均通过）。
- 但 5s 固定 drain 预算在 race/低算力或 SQLite 负载下会提前耗尽：只排空 800 条事件即超时，触发 `ErrShutdownIncomplete`，主流程跳过 `StoreClose` 并以错误退出；排队中的工具用量事件可能丢失，H-03“零丢失”并非确定性成立。
- 由于 `tool_usage_daily` 属于分析遥测（非审计日志），且生产无 race 开销下 flush 仅 0.10s，评为 **Medium**（主要阻塞“全量 race 必须全绿”的发布验证，并存在慢机器停机丢数风险）。

**修复建议**

- 提高并独立配置 ToolUsage 停机预算（如 15-30s），或至少不与 TokenUsage 共用同一 5s 预算。
- 测试中放宽 `shutCtx`（避免对 race 构建施加 5s 硬时限），并保留零丢失断言。
- 优化批量写入（单事务多行 INSERT/UPSERT 或更小批提交频率），确保队列上限 2048 条在目标硬件上可于预算内排空。
- 在 CI 中单独复跑该测试并消除与 `-race` 并行包调度的抖动。

---

### Low

#### L-01 `RecordToolUsageBatch` 的“二次兜底”仅校验字符集，仍会持久化凭据/IP/参数

**位置**

- `internal/server/store/sqlite_tool_usage.go:25`：`toolUsageCommandKeyRegex = ^[a-z0-9._-]{1,32}( [a-z0-9._-]{1,32})?$`
- `internal/server/store/sqlite_tool_usage.go:124-134`：仅正则匹配即接受，否则降级 `other`。

**复现与实测**

直接调用 `RecordToolUsageBatch` 传入：

```text
CommandKey="sk-live-secret-998877"  -> 存储 "sk-live-secret-998877"
CommandKey="10.244.12.88"           -> 存储 "10.244.12.88"
CommandKey="kubectl secret-ns"      -> 存储 "kubectl secret-ns"
CommandKey="service billing-api"    -> 存储 "service billing-api"
```

随后 `GetToolTopCommands` 原样返回上述值。现有测试只验证含空格/引号/斜杠的原始命令行被降级，未覆盖“字符集合法但语义敏感”的值。

**影响**

第二道防线未实现“绝不存储凭据/IP/参数”的承诺；与 M-01 组合时，M-01 产出的参数值会被此层放行并长期保留。当前可见调用点均经由 `ExtractCommandKey`，故单独利用价值有限，评为 **Low**（防御纵深缺口）。

**修复建议**

- 在存储规范化层引入严格允许集（命令名/动词白名单）或复用 L3 指纹校验器；拒绝 IP 字面量、疑似云密钥/令牌形态（如 `sk-` 前缀）与未知两段组合。
- 将 `ExtractCommandKey` 的输出校验提升为公共函数，供 store 复用以保证单一真相源。
- 增加回归测试：字符集合法的凭据/IP 输入不得落库。

#### L-02 `/usage/summary` 自定义时间戳范围仍允许精确 366 天（设计上限 365 天）

**位置**

- `internal/server/api/usage.go:24`：`maxUsageSpan = 366 * 24 * time.Hour`
- `internal/server/api/usage.go:787-789`、`1484-1486`：`toTime.Sub(fromTime) > maxUsageSpan`
- `internal/server/store/sqlite_token_usage.go:28,449-451`：同为 366 天

**复现**

```http
GET /api/v1/usage/summary?range=custom&from=2024-01-01T00:00:00Z&to=2025-01-01T00:00:00Z
```

实测返回 `200`（闰年 366 天）；而 9 个日期窗口端点对 `from=2025-12-27&to=2026-12-28`（366 天）返回 `400`。

**影响**

与设计/验收口径“跨度上限 365 天”及 `TestSecUA02` 的语义不一致，属于边界校验偏差；影响仅为多查询 1 天数据，评为 **Low**。

**修复建议**

统一为 365 天上限（例如 `maxUsageAnalyticsSpanDays` 常量同时用于时间戳路径），或在设计文档中明确 366 天并补齐对应测试。

#### L-03 自主 Triage/Cron 引擎中的 Shell 命令未纳入工具用量遥测（覆盖盲区）

**位置**

- `internal/server/triage/engine.go:2143`：直接调用 `e.dispatcher.DispatchCommand(...)`，整个 `internal/server/triage` 包无任何 `ToolUsage`/`ExtractCommandKey` 引用。
- `internal/server/ai/orchestrator.go:2920-2944`：`recordWebCommandUsage` 仅在 Orchestrator 路径记录，且硬编码 `Origin = web`。
- `internal/server/ai/tool_registry.go:197-238`：仅对非 Shell 工具统一包装；`spawn_readonly_subagent` 只记录外层 subagent 事件。

**影响**

Web 对话、外部 ExecBus、非 Shell 内建工具与 MCP 已覆盖，但由 Triage 引擎（含 Cron、外部委托、子代理内部）直接下发的 L1 `execute_command` 不会出现在 `tool_usage_*` 中，导致“全量工具调用趋势”“按 Origin=triage/cron 的 exec”存在系统性漏计。属于可观测性/数据完整性缺口，无直接提权或数据泄露，评为 **Low**。

**修复建议**

在 Triage 引擎命令终态统一埋点（复用 `buildToolUsageEvent` 或抽出公共 Shell 遥测函数），并确保与 Orchestrator/subagent 外层事件不重复计数；增加 triage/cron 路径的直方测试与 Origin 断言。

#### L-04 审批过期回收的遥测存在候选快照上限与静默漏记

**位置**

- `internal/server/execbus/reaper.go:27-39`：仅取 `Limit: 500` 的 pending 快照，且 `List` 错误被静默忽略。
- `internal/server/execbus/reaper.go:41-70`：`ExpirePendingBefore` 实际过期全部超时记录，但只对快照内且 `GetByID` 为 `expired` 的记录发事件。

**影响**

pending 超过 500 条或 `List` 临时失败时，超过快照的过期记录永久缺失审批过期事件（不会重复，但会漏计）。属于遥测完整性细节，评为 **Low**。无安全绕过影响（过期状态本身仍由存储层原子落定）。

**修复建议**

按过期记录 ID 分批查询/回填（或让 `ExpirePendingBefore` 返回已过期 ID 列表），处理 `List` 错误并暴露失败指标；增加 >500 过期记录测试。

---

### Info

#### I-01 前端存在重复 API 封装与遗留死方法

- `web/src/lib/api.ts:3242-3332` 新增 `api.usage.*`，但第 3334 行仍保留旧的 `api.getTokenUsageSummary`（与 `api.usage.getSummary` 指向同一 `/api/v1/usage/summary`），已无调用方；`listTokenUsageEvents` 为 `/usage/events` 独立方法，不算重复。
- `web/src/api/usage.ts:69-137` 又为 10 个端点各写 `fetch*` 薄封装，并在第 139-150 行导出 `usageApi` 别名对象；页面通过 `usageApi → fetch* → api.usage → request` 四层调用。
- 无安全缺陷，但存在契约漂移（改一端点需改多处）与死代码风险。建议统一为 `api.usage.*` 或 `web/src/api/usage.ts` 单一封装层，删除遗留 `getTokenUsageSummary`。

#### I-02 工具用量采集器的丢事件/写失败健康指标未暴露到 API/UI

- `ToolUsageRecorder.Health()`（`internal/server/ai/usage/tool_recorder.go:243-253`）已统计 `DroppedEvents`/`WriteErrors`/`WriteFailedEvents`，但 `cmd/server/main.go:529-560` 仅把 TokenUsage 的 `usageRecorder` 作为 `UsageHealthProvider` 注入 API Server；`/api/v1/usage/tools/summary` 响应（`internal/server/api/usage.go:229-246`）无 `recorder_health` 字段。
- 队列满或写入失败时，管理界面无法察觉工具分析数据缺失。建议将 ToolUsageRecorder 健康快照接入 summary/专属健康接口。

#### I-03 SEC-UA-01 回归清单未包含 `/api/v1/usage/events`

- `internal/server/api/security_usage_analytics_test.go:17-28` 的 `usageAnalyticsEndpoints` 列出 10 个路由，未含既有 `/api/v1/usage/events`；该路由由 `security_token_usage_test.go:1102-1153`（SEC-TU05）覆盖（允许 403/401）。
- 本次独立探针已实测 `/usage/events` 为未认证 `401`、Service Token `403`、Admin 可访问，当前无漏洞；建议将 11 个路由统一纳入 SEC-UA-01 矩阵，避免后续回归遗漏。

---

## 4. 必查对抗性攻击面逐项结论

| # | 攻击面 | 结论 | 关键证据 / 发现 |
| --- | --- | --- | --- |
| 1 | 命令指纹凭据/参数泄漏 | **FAIL（部分）** | 环境变量前缀、子 shell、管道、换行、畸形引号、超长命令均安全；但 `kubectl --v/--profile/-o`、`service <name>`、`git --super-prefix` 等未登记值参数会泄漏参数/凭据（M-01）；store 二次兜底接受合法字符集凭据/IP（L-01） |
| 2 | 鉴权绕过与 SoD 越权 | **PASS（读路径）** | 11 个 `/api/v1/usage/*` 路由全部位于 Web Admin 域：未认证 401、任意有效 Service Token 403；`group_by`/`origin`/`tool_category`/日期/`node_id` 均校验并参数化，无租户/会话越权读通道。注意 Service Token 可通过 MCP 遥测写脏数据（H-01） |
| 3 | SQL 注入 / 整数溢出 / 查询 DoS | **PARTIAL** | SQLi 全部参数化/白名单，无拼接注入；`int64` 饱和与 `TOTAL()` 浮点钳制通过；但 P95 明细全排序占用单 SQLite 连接且无超时（M-02），自定义时间戳可到 366 天（L-02），NodeID 可造成存储放大（H-01） |
| 4 | 并发竞态、队列打满、H-03 停机丢失 | **PARTIAL** | `Record`/`Shutdown` 锁顺序正确，无 send-on-closed-channel/死锁；队列满非阻塞丢弃计数正确；但全量 race 下 H-03 零丢失测试超时（M-03）；Triage 命令漏埋点（L-03）；Reaper 快照漏计（L-04）；Orchestrator/ExecBus/MCP 未发现重复记账路径 |
| 5 | 前端 XSS 与开放重定向 | **PASS** | 无 `dangerouslySetInnerHTML`/`innerHTML`；React 文本转义；SVG 仅使用固定颜色与数值；`resolveLegacyAuditTokenRedirect` 固定站内 `/usage?` 并编码，无外部跳转；下钻 URL 固定 `/audit`、`/workbench` 相对路径 |
| 6 | 全量 `-race` 与前端测试实测 | **FAIL（全量）** | 全量 race 两处失败（M-03 在范围内 + relay 偶发复跑通过）；前端 324/324 通过、tsc/build 通过；安全相关包与既有 SEC-UA 测试通过 |

---

## 5. 发版门禁结论

### 最终判定：**NO-GO（不可签发 v1.14.0）**

**阻塞项清单**

1. **H-01（High）**：MCP 遥测在能力/作用域校验前写入无长度限制的请求方 `node_id`，任意有效 Service Token 可导致 `tool_usage_events`/`tool_usage_daily` 无界持久化增长与遥测投毒。必须修复并补充超长/未授权输入的回归测试后方可复审。

**发版前必须消除的验证问题**

- **M-03（Medium）**：修复全量 `-race` 下 `TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown` 超时，确保要求的全量 race 命令干净全绿；同时评估生产停机预算，避免慢主机排空丢事件。

**强烈建议同批修复（非门禁阻塞但属安全/稳定性缺陷）**

- M-01（命令指纹参数/凭据泄漏）与 L-01（store 二次兜底）应一起收口，重构子命令提取为动词白名单并完善带值 flag 表。
- M-02（P95 全排序与单连接阻塞）应增加索引/近似分位与查询超时，避免生产库被大盘查询卡住。
- L-02/L-03/L-04 以及 I-01/I-02/I-03 可随后续迭代修复，但建议在 v1.14.0 内至少补齐测试与上限校验。

**复审通过条件**

1. H-01 修复，且新增测试证明：任意 Service Token（含无能力/只读 Token）调用 `apis_search_history`、`apis_delegate_triage`（REST 与 MCP）传入超长 `node_id/node_ids` 时，即使接口被拒绝，落库的 `NodeID`/`SessionID`/`CommandKey` 均受严格长度与字符集约束，且不会产生无界永久日聚合行。
2. 全量 `go test -race -count=1 ./...` 干净通过（至少范围内包零失败、无新增 flake）。
3. 重新执行本报告第 2 节的对抗探针，确认 M-01/M-02 修复后新增的凭据/flag 用例与游标/索引验证通过。

---

## 6. 附录：关键证据摘要

### 6.1 命令指纹探针（节选）

```text
kubectl -n secret-ns get pods                                 => "kubectl get"
kubectl --namespace secret-ns --token sk-live-secret-998877 get pods => "kubectl get"
kubectl --v 6 get pods                                        => "kubectl 6"
kubectl --profile prod-secret get pods                        => "kubectl prod-secret"
service billing-api status                                    => "service billing-api"
git --super-prefix secrets status                             => "git secrets"
journalctl -u secret-unit --no-pager                          => "journalctl"
helm --kube-token sk-live-secret-998877 list                  => "helm list"
AWS_SECRET=sk-live-secret-998877 docker logs -f secret-container => "docker logs"
$(cat /etc/shadow)                                            => "unknown"
echo $(cat /etc/shadow)                                       => "echo"
FOO=bar\nkubectl get pods                                     => "kubectl get"
docker logs "unterminated sk-live-secret-998877               => "unknown"
env -S 'AWS_SECRET=sk-live-secret-998877 docker logs secret-container' => "docker logs"
```

### 6.2 存储二次兜底探针

```text
STORED COMMAND KEYS (RecordToolUsageBatch second guard):
  "10.244.12.88" count=1
  "kubectl secret-ns" count=1
  "other" count=1
  "service billing-api" count=1
  "sk-live-secret-998877" count=1
```

### 6.3 鉴权探针与 366 天边界

```text
auth OK: /api/v1/usage/summary -> 401 unauth, 403 service-token
...（共 11 个 /api/v1/usage/* 路由全部 401/403/Admin 可访问）
custom 366-day summary status=200 body={"range":{"from":"2024-01-01T00:00:00Z","to":"2025-01-01T23:59:59.999Z",...}}
```

### 6.4 关键代码索引

| 主题 | 位置 |
| --- | --- |
| 命令指纹提取/子命令白名单 | `internal/guard/l3/fingerprint.go:61-175, 188-258` |
| 存储规范化与 P95 查询 | `internal/server/store/sqlite_tool_usage.go:95-213, 446-542` |
| Migration 021 | `internal/server/store/migrations.go:943-997` |
| ToolUsageRecorder 并发/停机 | `internal/server/ai/usage/tool_recorder.go:84-313` |
| MCP 未校验 NodeID 遥测 | `internal/server/mcp/service.go:802-812, 1157-1174` |
| 外部 REST NodeID 传入 | `internal/server/api/external.go:196-200` |
| 单 SQLite 连接 | `internal/server/store/sqlite.go:50-53` |
| H-03 停机顺序 | `cmd/server/main.go:640-775` |
| 鉴权域划分 | `internal/server/api/auth.go:1427-1532` |
| 旧路由重定向 | `web/src/pages/usage/usageHelpers.ts:435-479` |
| 前端用量 API 封装 | `web/src/api/usage.ts:69-150`、`web/src/lib/api.ts:3242-3347` |
