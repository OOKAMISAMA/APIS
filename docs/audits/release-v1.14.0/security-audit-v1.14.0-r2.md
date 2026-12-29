# APIS v1.14.0 用量分析（Usage Analytics）R2 独立复审与 GO/NO-GO 终审报告

## 1. 元信息与最终裁决

| 项目 | 内容 |
| --- | --- |
| 复审对象 | `HEAD` = `e790c59e6c224c4af350ca849b062cd804584127`（`fix(security): remediate v1.14.0 R2 red-team audit findings (H-01, M-01..M-03, L-01..L-02, I-01, I-03)`） |
| 复审父提交 | `dfa8c62dd81a3ffbacd3ea6d05c85cee5bb5eda6`（v1.14.0 Usage Analytics 实现） |
| 前置输入 | `docs/audits/release-v1.14.0/security-audit-v1.14.0.md`（R1 报告，裁决 `NO-GO`） |
| 复审范围 | R2 提交全量差异及受影响路径：MCP 遥测、L3 指纹、SQLite Store/Migration 022、ToolUsageRecorder 停机、Usage API、前端 API 清理与回归测试 |
| 复审日期 | 2026-12-29（Asia/Shanghai） |
| 审计角色 | 独立零信任红队审计员（DSH Red Team Auditor） |
| 宿主 / 内核 | Windows 10.0.26300（Windows 侧）；WSL2 `Linux OOKAMI-ROG 6.18.58.1-microsoft-standard-WSL2 x86_64`（Go 门禁） |
| Go 工具链 | Windows：`go1.27.5 windows/amd64`；WSL2：`go1.27.5-X:nodwarf5 linux/amd64` |
| Node / npm | `v24.15.0` / `11.12.1`（Windows；WSL 未安装 Node，前端门禁在 Windows 执行） |
| 工作树纪律 | 开始前 `git status --short` 为空；全部临时探针与构建临时目录已删除；结束时仅新增本报告文件 |
| 最终签发裁决 | **GO — 可签发 v1.14.0** |

> **最终签发裁决：GO。**
>
> R1 唯一阻塞项 **H-01** 已关闭：未授权/超长 `node_id` 不再进入 MCP 遥测，MCP 与 Store 双层长度/字符白名单均生效，独立探针直查 SQLite 未发现超长或非法节点落库。**M-01、M-02、M-03、L-01、L-02、I-01、I-03** 的 R1 复现用例和验收口径均已关闭。WSL2 下定向 `-race` 与全量 `go test -race -count=1 ./...` 全部通过，未再出现停机排空超时或 relay 偶发超时；前端类型检查、324 项单测和生产构建通过。
>
> 未发现 R2 修复代码新增的高/中危安全漏洞或并发竞态。存在一项既有的、非阻塞的单 token 命令名启发式覆盖残余（见第 3.2 节），不影响本次签发；建议纳入 v1.14.1 防御纵深收口。

---

## 2. R1 发现项逐条复核

### 2.1 复核总表

| 编号 | 级别 | R2 状态 | 复核结论摘要 |
| --- | --- | --- | --- |
| H-01 | High | **CLOSED** | MCP 能力/作用域校验前置、MCP/Store 双层 128 字节白名单；未授权 REST/MCP 100KB `node_id` 请求返回 `403 CAPABILITY_FORBIDDEN`，直查 SQLite `tool_usage_events`/`tool_usage_daily` 无脏节点，`top-nodes` 为空 |
| M-01 | Medium | **CLOSED** | L3 改为按 CLI 显式动词白名单与布尔/带值 flag 表解析，未知 flag 严格 fail-closed；R1 的 6 个泄漏载荷及追加载荷均只输出合法 `<cmd> <verb>` 或 `<cmd>` |
| M-02 | Medium | **CLOSED** | Migration 022 创建 `idx_tool_usage_events_day_duration`；单日查询命中覆盖索引且无临时排序；多日范围虽有 `TEMP B-TREE`，已由 `eventsCount > 50000` 阈值和独立 2s 超时降级为 `nil`，summary 仍返回 `200` |
| M-03 | Medium | **CLOSED** | `DefaultToolShutdownTimeout = 15s`，与 TokenUsage 的 5s 预算解耦；高并发零丢失测试在 `-race -count=2` 及全量 `-race` 下稳定通过，零丢失断言保留 |
| L-01 | Low | **CLOSED** | Store 规范化复用 `l3.SanitizeCommandKey`；四个 R1 对抗命令键在 `RecordToolUsageBatch` 直调路径全部归并为 `other` |
| L-02 | Low | **CLOSED** | API 与 Store 上限统一为 365 天；闰年 366 天时间戳/日期型 `summary` 与 `events` 均返回 `400`，365 天边界返回 `200` |
| I-01 | Info | **CLOSED** | `web/src/lib/api.ts` 已删除 `getTokenUsageSummary`；源码无残留调用，前端 `typecheck`/单测/构建通过 |
| I-03 | Info | **CLOSED** | `SEC-UA-01` 与 `SEC-UA-04` 均覆盖含 `/api/v1/usage/events` 在内的全部 11 个 `/api/v1/usage/*` 路由 |
| L-03 | Low | **DEFERRED to v1.14.1** | Triage/Cron 内部 Shell 命令埋点；按复审边界不作为本轮阻塞项 |
| L-04 | Low | **DEFERRED to v1.14.1** | Reaper 候选快照 >500 的审批过期遥测漏计；按复审边界不作为本轮阻塞项 |
| I-02 | Info | **DEFERRED to v1.14.1** | ToolUsageRecorder 健康度 API/UI；按复审边界不作为本轮阻塞项 |

### 2.2 H-01 — MCP 未授权/超长 `node_id` 持久化写入与遥测投毒

**状态：CLOSED**

**代码复核**

- `internal/server/mcp/service.go:809-810,862-871`：`SearchHistory` 初始化 `telemetryNodeID := ""`，仅在能力校验通过且节点通过 token 范围校验后才赋值；`requireTokenCapability` 失败或 `CodeScopeForbidden` 时 defer 记录空节点。`DelegateTriage`（`:1167-1170,1250-1253`）仅在成功返回 DTO 后提取并清洗单节点 ID。
- `internal/server/mcp/service.go:1958-1971`：`sanitizeMCPTelemetryNodeID` 强制 128 字节上限和 `^[a-zA-Z0-9._:-]{1,128}$` 白名单；`recordMCPToolUsage`（`:1994-2005`）对 capability/scope/risk/revoked/expired/invalid 等拒绝错误强制清空节点，再对传入值二次清洗。
- `internal/server/store/sqlite_tool_usage.go:31-42,141-144,206-211`：Store 的 `normalizeToolUsageEvent` 对 `NodeID`、`SessionID` 使用相同 128 字节/字符白名单，非法或超长值归一化为 `""`；`RecordToolUsageBatch`（`:317-418`）在写 `tool_usage_events` 与 `tool_usage_daily` 前统一使用归一化事件。
- REST 外部 triage 与 MCP 工具分发还存在路由层前置能力检查（`internal/server/api/external.go:260-272`、`internal/server/mcp/tools.go:481-543`），进一步避免未授权请求进入携带输入的业务分支。

**实测证据**

- R2 新增测试全部通过：`TestMCPService_ToolUsage_H01_RejectsUnauthorizedAndOversizedNodeID`、`TestSecUA05_H01_ExternalRESTAndMCPOversizedNodeIDBlocked`、`TestToolUsage_H01AndM01_IdentifierAndCommandKeySanitization`。
- 独立 API 探针向 `/api/v1/external/search`、`/api/v1/external/triages` 与 `/api/v1/mcp` 的 `apis_search_history`、`apis_delegate_triage` 传入 100,000 字节 `node_id`/`node_ids[0]`，使用仅含 `nodes:read` 的有效 Service Token：REST 返回 `403` 且含 `CAPABILITY_FORBIDDEN`，MCP JSON-RPC 返回 HTTP `200` 且响应体含 `CAPABILITY_FORBIDDEN`（R2 回归测试进一步解析并校验 StructuredContent）。
- 关闭/排空真实 ToolUsageRecorder 后直查 SQLite：`tool_usage_events` 共 1 条事件（只有 REST search 进入 Service 遥测路径，其余 3 条被路由/工具层前置能力检查直接短路），该事件 `node_id = ""`；`tool_usage_daily` 中 `node_id != '' OR length(node_id) > 128` 计数为 **0**；`tool_usage_events` 同类脏行计数为 **0**；`GET /api/v1/usage/tools/top-nodes` 返回 `items: []`。
- 独立 MCP 探针用同时具备 `history:search` 且作用域内包含 100KB 超长 ID 的 token 调用 `SearchHistory`，捕获事件 `NodeID` 长度为 0；合法 `node_valid:01` 仍被保留；128 字节合法值通过，129 字节、内部空格、换行、单引号、控制字符、斜杠均被拒绝。首尾空白按设计先 `TrimSpace` 后校验（`"  node_trim  "` 归一化为 `"node_trim"`），不会原样持久化空白或控制字符。
- Store 独立探针向 `RecordToolUsageBatch` 写入 100,000 字节、129 字节、含空格/换行/引号/控制字符/斜杠等 `NodeID` 与 `SessionID`：`tool_usage_events` 11 行、`tool_usage_daily` 2 行，非法 ID 计数均为 **0**，最大 ID 长度为 13（合法 `node_probe:01`/`sess_probe_1`），事件中只有合法节点和合法会话非空。

### 2.3 M-01 — L3 命令指纹参数/凭据泄漏

**状态：CLOSED**

**代码复核**

- `internal/guard/l3/fingerprint.go:53-491`：每个白名单 CLI 增加显式 `shortBool`/`shortVal`/`longBool`/`longVal` 与 `verbs` 表；`SanitizeCommandKey` 对两段式 key 强制校验 CLI 与动词白名单，单 token 也拒绝 IPv4/IPv6、常见密钥前缀、纯数字、长 hex 与高熵串。
- `internal/guard/l3/fingerprint.go:554-629`：`extractSubcommand` 对未知 `--flag`、未知短 flag、未知 `--flag=value`、`--`、动态词/通配/参数展开全部 fail-closed，返回 `<cmd>`；两段式仅在首位置的合法动词命中白名单后生成。
- `internal/guard/l3/fingerprint_test.go` 与 R2 新增 `TestExtractCommandKey_SanitizeCommandKeyDirect` 覆盖 R1 对抗用例及额外 fail-closed 用例。

**实测输出（独立探针）**

| 载荷 | 实测 `ExtractCommandKey` |
| --- | --- |
| `kubectl --v 6 get pods` | `kubectl get` |
| `kubectl --profile prod-secret get pods` | `kubectl get` |
| `kubectl -o json get pods` | `kubectl get` |
| `kubectl --unknown-flag secret-val get pods` | `kubectl` |
| `service billing-api status` | `service` |
| `git --super-prefix secrets status` | `git status` |

追加对抗载荷均通过：`--profile=prod-secret`、`--v=6`、`--password=prod-secret`、`--selector=app=secret`、`-nprod-secret`、`--unknown-flag=secret-val`、`-Z secret-val`、`kubectl -- get pods`、`service --status-all status`、`service restart billing-api`、`git --super-prefix=secrets status`、`env -S 'AWS_SECRET=... docker logs ...'`、未闭合引号及命令替换。失败闭合结果仅包含 `kubectl`、`docker logs`、`git status`、`service` 等合法指纹，未出现 secret、服务名或 flag 值。L3 定向 `-race` 共 106 个 PASS 子测试。

### 2.4 L-01 — Store 二次兜底仍持久化凭据/IP/参数

**状态：CLOSED（按 R1 复现与验收口径）**

**代码与实测**

- `internal/server/store/sqlite_tool_usage.go:13,141-144` 直接导入并调用 `l3.SanitizeCommandKey`，不再保留 Store 私有正则副本，命令指纹规则单一真相源成立。
- 独立探针直接调用 `RecordToolUsageBatch` 传入 `sk-live-secret-998877`、`10.244.12.88`、`kubectl secret-ns`、`service billing-api`，同时混入合法 `docker logs` 作对照；`GetToolTopCommands` 实测仅返回 `other`（10 次对抗事件聚合）与 `docker logs`（1 次合法对照），四个对抗值均未落库。
- R2 回归 `TestToolUsage_H01AndM01_IdentifierAndCommandKeySanitization` 通过，覆盖四个指定键与合法节点/合法命令对照。
- 残余硬化观察见第 3.2 节：该观察不是 R1 指定复现、也无现有生产参数提取路径可达，不改变本项按 R1 验收口径的关闭结论，不构成发版阻塞。

### 2.5 M-02 — P95 临时排序、单连接阻塞与大样本降级

**状态：CLOSED**

**迁移与索引**

- `internal/server/store/migrations.go:998-1004`：Migration 022（`022_tool_usage_p95_index`）创建 `idx_tool_usage_events_day_duration ON tool_usage_events(day_utc, duration_ms)`。
- 全新库：schema_migrations 最高版本为 22，索引存在；V20→V22：`TestMigration021_V20ToV21UpgradeAndCheckConstraints` 现在检查包含新索引在内的完整索引集合；V21→V22：`TestMigration021_V21ToV22UpgradeAddsP95CoveringIndex` 验证版本 22、迁移名和索引创建。三个场景的 store `-race` 回归均 PASS。

**查询计划（独立探针实测）**

```text
single_day:
  SEARCH tool_usage_events USING COVERING INDEX idx_tool_usage_events_day_duration (day_utc=?)
single_day_origin_filter:
  SEARCH tool_usage_events USING INDEX idx_tool_usage_events_day_duration (day_utc=?)
multi_day_range:
  SEARCH tool_usage_events USING COVERING INDEX idx_tool_usage_events_day_duration (day_utc>? AND day_utc<?)
  USE TEMP B-TREE FOR ORDER BY
```

- `internal/server/store/sqlite_tool_usage.go:275-287` 将单日 `from == to` 从范围条件收敛为 `day_utc = ?`；单日无过滤场景命中覆盖索引且无临时 B-Tree，带 `origin` 过滤仍使用该索引提供 `duration_ms` 顺序（非 covering，但无排序）。
- 多日范围仍可能出现 `USE TEMP B-TREE FOR ORDER BY`，与 R1 判断一致；`GetToolUsageSummary`（`:519-558`）在 `eventsCount > 50000` 时直接令 `P95DurationMS = nil`，否则在子查询上设置独立的 2s `p95Ctx`（`:540-555`）。仅当父请求上下文仍存活而 P95 子查询自身超时时吞掉超时并降级；父上下文取消仍返回错误，不会伪造成功。
- 实测 50,001 条 `2026-12-28` 事件后调用 `GET /api/v1/usage/tools/summary?from=2026-12-28&to=2026-12-28`：HTTP **200**，`total_calls=50001`，`p95_duration_ms=null`。Store 探针在阈值命中与子查询超时两条分支均返回 `total=11, p95=<nil>`，主 summary 统计未受影响。

### 2.6 M-03 — H-03 停机预算解耦与 `-race` 稳定性

**状态：CLOSED**

**代码与测试**

- `internal/server/ai/usage/tool_recorder.go:16-25` 新增 `DefaultToolShutdownTimeout = 15 * time.Second`；`cmd/server/main.go:137-145,635-641,660-665,724-745` 新增独立 `ToolUsage` 预算字段，生产装配使用 `usage.DefaultToolShutdownTimeout`，默认回退同为 15s；`UsageShutdown` 仍使用原 `budgets.Usage`（默认 5s），两条路径互不占用预算。
- `cmd/server/main.go` 仍保持 H-03 顺序：HTTP→Cron→API/ExecBus 等→TokenUsageShutdown→ToolUsageShutdown→Notify→Hub/Broker→StoreClose；任一 `ErrShutdownIncomplete` 仍跳过 `StoreClose`。
- R2 高并发测试 `TestToolUsageRecorder_HighConcurrencyBatchFlushAndZeroLossShutdown` 将测试等待上下文设为 20s，生产默认预算为 15s；测试仍断言 `DroppedCount()==0`、`WriteErrors==0`、`WriteFailedEvents==0`、`TotalCalls/OKCalls==800` 的零丢失条件（`tool_recorder_test.go:202-218`）。
- 门禁结果：`go test -race -count=2 -v ./internal/server/ai/usage -run TestToolUsageRecorder` **PASS**（包耗时 8.088s，14 个 PASS 子测试）；`cmd/server` 的 `TestUsageShutdown|TestH03` **PASS**（14 个 PASS 子测试，14.115s）；全量 `-race` 中 `internal/server/ai/usage`、`internal/agent/relay`、`cmd/server` 均 PASS，无超时/flake。

### 2.7 L-02 — 365 天上限一致性

**状态：CLOSED**

- `internal/server/api/usage.go:394-410,802-804,1499-1500`：`maxUsageSpan` 调整为 365 天，`exceedsMaxUsageSpan` 识别完整 UTC 日窗口并按日历日差判定；`/summary` 与 `/events` 两条时间戳路径共用该判断，错误信息统一为 “365 days”。
- `internal/server/store/sqlite_token_usage.go:28,427-466` 与 `internal/server/store/sqlite_tool_usage.go:23,252-258` 同步为 365 天，Store 层对 366 天窗口返回 `ErrInvalidInput`。
- 独立 API 探针实测：`GET /api/v1/usage/summary?range=custom&from=2024-01-01T00:00:00Z&to=2025-01-01T00:00:00Z`（闰年 366 天）→ **400**；日期型 `summary?from=2024-01-01&to=2025-01-01` → **400**；`/events` 的时间戳型与日期型 366 天均 → **400**；`2025-12-28..2026-12-28` 的 365 天时间戳型/日期型 `summary` 与 `events` 均 → **200**。
- Store 的 `TokenUsage|ToolUsage` 365 天边界测试随 R2 回归通过；R2 修改未引入 366 天旁路。

### 2.8 I-01 — 前端遗留死方法清理

**状态：CLOSED**

- `web/src/lib/api.ts` 中旧 `getTokenUsageSummary` 已删除；`git grep` 仅在 `web/src/pages/usage/UsagePage.test.tsx` 的反向断言中出现同名文本，业务源码无调用方。
- `web/src/lib/api.ts` 保留 `api.usage.*` 与单独的 `listTokenUsageEvents`；`usageApi` 薄封装仍按既有设计工作。前端 `npm run typecheck` PASS，`npm test` 324/324 PASS，生产构建 PASS，未发现死代码导致的类型或构建回归。

### 2.9 I-03 — 11 路由鉴权矩阵补齐

**状态：CLOSED**

- `internal/server/api/server.go:861-871` 实际注册 11 个 `/api/v1/usage/*` 路由（含 `GET /api/v1/usage/events`）；`internal/server/api/security_usage_analytics_test.go:23-35` 的 `usageAnalyticsEndpoints` 精确列出这 11 个路由，并将 `/events` 加入。
- `SEC-UA-01` 对全部 11 个路由逐项验证：未认证 `401`、伪造 JWT `401`、有效 Service Token `403`、有效 Web Admin JWT `200`；R2 定向 API `-race` 中该测试 PASS。
- `SEC-UA-04` 的敏感信息泄漏扫描覆盖全部 11 个路由（工具 6 路由检查秘密串、全部 11 路由检查关闭数据库后的 500 响应不泄漏 SQL 细节），测试 PASS。

### 2.10 延后项边界确认

`L-03`（Triage/Cron 内部命令埋点）、`L-04`（Reaper >500 快照）、`I-02`（ToolUsageRecorder 健康度 API/UI）在 R2 提交中没有被改动，仍按计划 **DEFERRED to v1.14.1**；本轮只读复核未将它们作为阻塞项。全量 `-race` 中 `internal/server/triage`、`internal/server/execbus`、`internal/server/notify` 等其余模块通过，未观察到 R2 修复对其引入回归。

---

## 3. 新增风险排查结论

### 3.1 R2 修复代码本身的风险与竞态

**结论：未发现 R2 修复引入新的高/中危漏洞或并发竞态。**

- **单一真相源与依赖方向**：Store 复用 `internal/guard/l3.SanitizeCommandKey`，未复制/分叉规则；`store → guard/l3` 依赖未形成 import cycle。L3 仍基于 `mvdan.cc/sh/v3/syntax` AST 与显式白名单，不引入正则替代 AST 的绕过；Store 仅在归一化层复用同一纯 Go 校验器，不新增 CGO，不影响 `cmd/agent` 的 `CGO_ENABLED=0` 构建边界。
- **遥测双层防御**：MCP 层 `sanitizeMCPTelemetryNodeID` 与 Store 层 `sanitizeToolUsageIdentifier` 对长度和字符集执行同向约束；MCP 层还按拒绝错误码强制清空节点。独立探针验证了“即使 token 有权限且作用域包含超长 ID，MCP 层仍清空”的路径，未发现仅靠 Store 单层兜底的缺口。
- **P95 超时与连接安全**：`p95Ctx` 是 `WithReadTx` 事务内子上下文，2s 超时只作用于 P95 查询；内部超时降级时仍返回主 summary，父请求取消继续返回错误。`toolUsageP95MaxEvents`/`toolUsageP95Timeout` 在 `OpenSQLite` 后由生产代码只读，测试中的字段写入发生在无并发调用时，不构成生产竞态。50,001 条大样本探针未出现连接挂死或 500。
- **停机与锁顺序**：R2 只新增独立预算常量和字段，未改变 `ToolUsageRecorder.Record/Shutdown` 的锁顺序、队列关闭逻辑或 `StoreClose` 门控；全量 `-race` 通过验证无新竞态。
- **前端与 API 面**：R2 前端变更仅删除无调用方的 `getTokenUsageSummary`；未新增 `dangerouslySetInnerHTML`、重定向或用户可控 HTML 面。日期边界修改收敛了输入范围，未放开 365 天上限。
- **对抗性探针纪律**：新增的 4 个临时 `*_test.go` 探针均以 `-race` 运行验证后删除，临时构建目录已清理；未修改任何业务源码或业务测试。

### 3.2 非阻塞残余硬化观察

在追加的 L3/Store 对抗测试中发现一项 **既有设计的单 token 命令名覆盖残余**（不是 R2 新引入的漏洞，不改变 GO 裁决）：

- `subcommandWhitelist` 对单 token 未知命令按“可执行文件名”允许保留，只通过 `isSuspiciousCommandToken` 做启发式阻断。实测 `SanitizeCommandKey("sk_live_secret_998877")` 返回原值：该 Stripe 风格下划线密钥不匹配当前 `sk-`（连字符）前缀列表，且长度 21 的 Shannon 熵约 3.559，低于 `hasDigit && hasLetter` 分支的 3.6 阈值。
- 该输入不是 R1 要求的 `sk-live-secret-998877` 载荷，也不能由现有 L3 参数提取路径产生（参数、flag 值和服务名不会成为单 token 命令名；两段式 `service billing-api`、`kubectl secret-ns` 已 fail-closed）。生产可见调用点均先经 `ExtractCommandKey`，因此不构成当前可达的凭据泄漏或持久化写放大。
- 建议在 v1.14.1 将单 token 进一步收紧为显式命令名允许集，或至少补充 `sk_live_`/`sk_test_` 等下划线密钥形态与云密钥模式；同时保留对常见合法命令名的兼容。该残余为防御纵深建议，不阻塞 v1.14.0 签发。

---

## 4. 门禁命令实测结果

### 4.1 Go 门禁（WSL2，`/mnt/d/GitHub/APIS`）

执行环境：`Linux OOKAMI-ROG 6.18.58.1-microsoft-standard-WSL2 x86_64`，`go1.27.5-X:nodwarf5 linux/amd64`；被测 `HEAD=e790c59e6c224c4af350ca849b062cd804584127`。

| # | 命令 | 结果 | 实测摘要 |
| --- | --- | --- | --- |
| 1 | `go test -race -count=1 -v ./internal/guard/l3 -run TestExtractCommandKey` | **PASS（exit 0）** | 106 个 PASS 子测试；包耗时 1.064s |
| 2 | `go test -race -count=1 -v ./internal/server/store -run "TestMigration021\|TestToolUsage\|TestTokenUsage"` | **PASS（exit 0）** | 18 个 PASS 测试；包耗时 16.497s |
| 3 | `go test -race -count=1 -v ./internal/server/mcp -run "TestMCPService_ToolUsage"` | **PASS（exit 0）** | 2 个 PASS 测试；包耗时 2.622s |
| 4 | `go test -race -count=2 -v ./internal/server/ai/usage -run TestToolUsageRecorder` | **PASS（exit 0）** | 14 个 PASS 测试（两轮）；包耗时 8.088s |
| 5 | `go test -race -count=1 -v ./cmd/server -run "TestUsageShutdown\|TestH03"` | **PASS（exit 0）** | 14 个 PASS 测试；包耗时 14.115s |
| 6 | `go test -race -count=1 -v ./internal/server/api -run "TestUsage\|TestToolUsage\|TestSecUA\|TestSecurityTokenUsage"` | **PASS（exit 0）** | 14 个 PASS 测试；包耗时 8.942s |
| 7 | `go test -race -count=1 ./...` | **PASS（exit 0）** | **29 个包 `ok`，0 个 FAIL，2 个无测试文件（`scripts`/`web`）**；总耗时约 **343s**；`internal/server/ai/usage`、`internal/agent/relay`、`cmd/server` 均无失败/超时 |

补充：R1 中曾在全量 `-race` 失败的两个包（`internal/agent/relay` 与 `internal/server/ai/usage`）本轮均通过；全量日志无 `WARNING: DATA RACE`、无测试失败行。

### 4.2 前端门禁（Windows，`D:\GitHub\APIS\web`）

| 命令 | 结果 | 实测摘要 |
| --- | --- | --- |
| `npm run typecheck` | **PASS（exit 0）** | `tsc --noEmit` 通过 |
| `npm test` | **PASS（exit 0）** | 324 tests / 324 pass / 0 fail；81 suites；无跳过/取消 |
| `npm run build` | **PASS（exit 0，重试成功）** | 首次因宿主 esbuild 临时文件 `remove ...Temp\esbuild-...: Access is denied` 失败（环境 ACL，非编译错误）；将 `TEMP/TMP` 指向 `D:\GitHub\APIS\.audit-r2-tmp` 重跑后 2042 modules transformed、`✓ built in 7.01s`；临时目录已删除 |

构建产物提示存在 >500kB 的 chunk 警告，属于既有打包体积提示，不是安全/编译失败，且不影响本轮安全裁决。

### 4.3 对抗性探针结果索引

以下探针均为临时测试文件/临时脚本，运行后已删除，未留在工作树：

| 探针 | 关键实测结果 |
| --- | --- |
| `TestAuditR2Probe_CommandFingerprintAdversarial` | R1 六个载荷与追加的 `=value`、短 flag 附加值、未知 flag、`--`、服务名、命令替换等全部 PASS；无凭据泄漏 |
| `TestAuditR2Probe_StoreSanitizationIndexAndP95` | fresh schema=22；事件 11 行/日聚合 2 行，badIDs=0、oversizedIDs=0、maxIDLen=13；TopCommands=`other`(10)+`docker logs`(1)；单日 plan 为 covering index 无 TEMP B-TREE；阈值/超时均 `p95=nil` |
| `TestAuditR2Probe_MCPTelemetryNodeIDSanitization` | 100KB/129 字节/内部空格/换行/引号/控制字符/斜杠均归空；128 字节与 `node:prod.01` 保留；授权且作用域超长的 SearchHistory 捕获 `node_id=""` |
| `TestAuditR2Probe_L02SpanBoundary` | 366 天时间戳/日期型 `summary` 与 `events` 均 400；365 天边界均 200 |
| `TestAuditR2Probe_P95LargeSampleStillReturns200` | 50,001 条样本：HTTP 200，`total_calls=50001`，`p95_duration_ms=null`，耗时 126.87s（race 全量构建开销） |
| `TestAuditR2Probe_H01ExternalAndMCPDirectSQLite` | 4 个 100KB 拒绝请求：REST 403 / MCP HTTP 200 内 `CAPABILITY_FORBIDDEN`；SQLite 事件 1 条（其余 3 条前置短路），`node_id=""`；events/daily 脏节点 0；top-nodes 0 |

---

## 5. 签发意见

### 最终判定：**GO（可签发 v1.14.0）**

1. **R1 阻塞项已消除**：H-01 的能力/作用域前置、MCP 层清洗与 Store 层统一归一化均经源码复核、专项 `-race` 与独立 SQLite 直查验证；任意 Service Token 的 100,000 字节节点输入不再造成持久化脏数据或长期聚合表放大。
2. **R1 其他验证问题已消除**：M-02 的索引/降级、M-03 的独立 15s 停机预算与 race 稳定性、L-02 的 365 天一致性均有独立实测；M-01/L-01 的指定泄漏与 Store 二次兜底用例全部通过。
3. **发布门禁全绿**：WSL2 全量 `go test -race -count=1 ./...` 29 包通过、0 失败；前端 `typecheck`、324 项单测和重试成功后的生产构建通过。未新增业务源码、临时探针或构建临时目录，最终工作树只包含本 R2 复审报告。
4. **延后项明确且不阻塞**：L-03、L-04、I-02 继续 **DEFERRED to v1.14.1**；R2 未在这些模块引入回归。第 3.2 节的单 token 启发式残余为既有 Low 防御纵深建议，不构成当前可达漏洞或发版阻塞，建议在 v1.14.1 与延后项一并收口。

**签发：DSH Red Team Auditor — 2026-12-29**
