# APIS Phase 1（v1.8.0）独立零信任安全复审报告（R2）

- 复审日期：2026-12-23
- 设计基线：[design-headless-kernel-mcp.md](../../designs/design-headless-kernel-mcp.md) 的 8 条硬不变量与 M-01～M-08
- 首轮报告：[security-audit-phase1-v1.8.0.md](./security-audit-phase1-v1.8.0.md)
- 首轮目标基线：`4f03e23700e40b1713e67126d97dfcbf98b6aad6`
- 本轮实际 `HEAD`：`4f03e23700e40b1713e67126d97dfcbf98b6aad6`（仍是首轮被否定的旧 HEAD）
- 本轮实际被审内容：上述基线上的**未提交工作树整改补丁**（12 个已跟踪文件，另有 1 个未跟踪回归测试文件），不是任务语句所称的整改提交 `<FIX_COMMIT_SHA>`
- 复审方式：全量 diff 审阅、逐行调用链核对、既有门禁用例定向实跑、`go test -overlay` 注入外部临时复现用例（未写入工作树）、全量构建/测试
- 只读约束：审计期间未修改生产代码或测试；工作树仅新增本报告。临时 overlay 文件均在系统临时目录并已删除

## 1. 最终结论

## **NO-GO**

**不能签发 Phase 1（v1.8.0）安全验收 GO。**

- **H-01：CLOSED**。`guard.Result.IsUndecidable` 已进入 `ProposeExternal` 的硬阻断分支和 `ApproveExternal` 的事务内复核；新增 MCP/REST 回归与本次独立 12 载荷 × 2 策略 × 2 工具矩阵均为 blocked、Hub 派发为 0。
- **F-03：CLOSED（Medium）**。`blocked` 行保留幂等键；同载荷重放原错误且同 `exec_id`、不新增行；换命令/节点/工具稳定 `409 IDEMPOTENCY_CONFLICT`、0 派发；并发竞争回查走同一错误还原路径。
- **H-02：OPEN（High）**。Migration 014 只能从**升级时仍存在的当前 `session_nodes`** 和**仍存的 `command_executions`** 回填，无法恢复 Migration 014 之前就已经发生的解绑/节点删除事实；`messages`/标题也没有节点归属列。存量 v1.7/v13 数据库升级后，只授权 `node_a` 的 Token 仍可检索到升级前来自 `node_b` 的 assistant 内容。独立复现得到 `total_sessions=1, total_hits=1` 并泄露 `from old node_b` 片段。

此外存在验收对象阻断项 **G-01（非代码漏洞，阻断正式签发）**：本轮 `HEAD` 没有前进，`git diff 4f03e23700e40b1713e67126d97dfcbf98b6aad6..HEAD` 为 **0 个文件**。整改完全停留在未提交工作树，且任务给出的 `<FIX_COMMIT_SHA>` 为空占位符。因此即便忽略 H-02，当前也无法把“通过”签名绑定到一个不可变提交；不得用未提交工作树替代提交验收。

## 2. 复审对象、范围与完整性

### 2.1 工作树确实包含整改，但它不是 HEAD

```text
$ git rev-parse HEAD
4f03e23700e40b1713e67126d97dfcbf98b6aad6
$ git diff --name-only 4f03e23700e40b1713e67126d97dfcbf98b6aad6..HEAD | wc -l
0
$ git status --short
 M internal/server/api/external_approvals.go
 M internal/server/api/security_mcp_sod_test.go
 M internal/server/execbus/bus.go
 M internal/server/execbus/security_execbus_test.go
 M internal/server/execbus/types.go
 M internal/server/guard/guard_test.go
 M internal/server/guard/types.go
 M internal/server/mcp/protocol.go
 M internal/server/mcp/service.go
 M internal/server/store/migrations.go
 M internal/server/store/repository.go
 M internal/server/store/sqlite_repos.go
?? docs/security-audit-phase1-v1.8.0.md
?? internal/server/store/session_node_history_test.go
```

- 实际整改面（`git diff 4f03e23...`）：12 个文件，`+1110/-50`；另新增未跟踪测试 `internal/server/store/session_node_history_test.go`（221 行）。
- 未触碰禁改路径：`internal/protocol/`、`cmd/agent/`、`internal/server/ai/prefix_stability_test.go`、`internal/server/ai/warmer.go` 的 diff 均为空。
- `git diff --check`：退出码 0。
- 报告落盘后，除本 `r2` 报告外，工作树状态仍保持原样，无临时测试/输出残留。

### 2.2 审阅范围

逐一审阅了上述 12 个修改文件及新增测试，重点核对：

1. `guard.Result` 的不可判定规则集合与 Web 端兼容性；
2. `ProposeExternal` 的 L3 → 不可判定 → 只读 → 风险上限/审批策略顺序；
3. `ApproveExternal` 的事务内 `verifyFn`；
4. Migration 014 的表/索引/触发器/回填与级联关系；
5. `SearchHistory` 的历史节点集合、过滤命中及计数；
6. `blocked` 幂等键的保留、重放、竞争回查和 409 语义；
7. 16 KiB `command` / 1 KiB `reason` 边界；
8. 全量测试、构建与前端门禁。

## 3. H-01 复审：CLOSED

### 3.1 修改后的代码证据

1. **不可判定分类是显式且只读的**：`Result.IsUndecidable()` 仅对 `RuleL2InvalidInput`、`RuleL2ParseError`、`RuleL2EmptyCommand` 返回 true，不把 `AutoApproveBlocked` 整体视为不可判定：[types.go](../../../internal/server/guard/types.go#L75-L86)。
2. **Web 既有 guard 仍保持原风险等级**：`Engine.Evaluate` 对 NUL / ParseError / 空注释仍返回 `RiskLevelL2`（含 `AutoApproveBlocked=true`），只是新增 `IsUndecidable` 供外部执行面 fail-closed；Web `RequiresApproval` 语义未被改变：[engine.go](../../../internal/server/guard/engine.go#L77-L110)、[types.go](../../../internal/server/guard/types.go#L88-L106)。
3. **外部提议的拦截顺序正确**：`ProposeExternal` 在评估后首先硬阻断 L3/未知等级，随后在只读、风险上限、`client_delegated` 和 `apis_oob` 分支之前检查 `IsUndecidable()`，置 `blocked/blocked` 并返回 `ErrMalformedCommand`：[bus.go](../../../internal/server/execbus/bus.go#L248-L273)。协议层的真值表分支只检查 Level、Tool、Token 属性和 `IsUndecidable`，**没有检查 `AutoApproveBlocked`**，因此合法的动态 L2 在 `client_delegated` 下不会被误伤：[bus.go](../../../internal/server/execbus/bus.go#L275-L311)。
4. **blocked 不会进入派发路径**：持久化成功后先执行 `if blockedErr != nil { return ... }`，只有非阻断记录才会继续到 `dispatchRunning`；唯一派发点在 blocked 提前返回之后：[bus.go](../../../internal/server/execbus/bus.go#L314-L348)。
5. **人工批准复核在事务内再次 fail-closed**：`verifyFn` 校验命令哈希后重新 `guard.Evaluate`，先拒绝 L3/未知等级，再拒绝 `IsUndecidable()`，然后才检查只读和 risk ceiling：[bus.go](../../../internal/server/execbus/bus.go#L411-L434)。`TransitionPendingToRunning` 在 SQLite 事务内调用该 `verifyFn`，失败回滚，不派发。
6. **错误码映射覆盖 MCP 与 REST/审批 API**：共享 service 将 `ErrMalformedCommand` 映射为 403 `MALFORMED_COMMAND_BLOCKED`：[service.go](../../../internal/server/mcp/service.go#L883-L888)；审批 API 同样映射 403：[external_approvals.go](../../../internal/server/api/external_approvals.go#L294-L300)；常量定义在 [protocol.go](../../../internal/server/mcp/protocol.go#L25-L30)。

### 3.2 实跑验证

- 既有门禁用例：
  - `TestSecurityH01_MCPAndRESTUndecidableASTAndApproveVerifyFailClosed`（[API 回归](../../../internal/server/api/security_mcp_sod_test.go#L1648-L1786)）**PASS**。该用例覆盖 `L2 + client_delegated` / `L2 + apis_oob`、`apis_exec_mutate` / `apis_exec_readonly`、MCP 与 REST、`uptime (`、未闭合双引号、含 NUL、纯注释、L3 恢复解析，并直接插入 legacy pending 行调用 `POST /external-approvals/{id}/approve`，全量断言 `dispatch=0`。
  - `TestSecurityH01_UndecidableASTAndNULFailClosed`（[execbus 回归](../../../internal/server/execbus/security_execbus_test.go#L1167-L1254)）**PASS**，并检查 legacy pending 行批准失败后仍保持 `pending_approval`（事务回滚）。
  - `TestResultIsUndecidable`（[guard 回归](../../../internal/server/guard/guard_test.go#L665-L711)）**PASS**；明确断言 NUL/ParseError/空注释为不可判定，同时合法 L2（动态命令、inline interpreter）为 false，且既有 Level 仍为 L2。
- **本次独立 overlay 复现**：`TestAuditR2_H01ParseEdgeMatrix`，12 个载荷 × `{client_delegated, apis_oob}` × `{apis_exec_mutate, apis_exec_readonly}` = 48 次提议。载荷额外包含嵌套/未闭合 subshell、`if/for/case` 缺结束符、反引号、`${` 半截展开、`uptime && (`、独立 NUL 等。结果：**48/48 均为 `blocked/blocked`，`hub.DispatchCommand == 0`，PASS（exit 0）**。输出中的 `RuleID` 均为 `L2_PARSE_ERROR`、`L2_INVALID_INPUT` 或 `L2_EMPTY_COMMAND`；`rm -rf / && (` 等 L3 恢复解析仍由既有 H-01 API/execbus 回归验证为 `REDLINE_BLOCKED`。
- 对 `l3.Inspect` 的状态枚举核对：L3/`StatusAnalysisTruncated` 已在 Engine 映射为 L3；其余失败状态只有 `StatusInvalidNUL`、`StatusParseError`，成功后零语句才是 `RuleL2EmptyCommand`；`RuleL2EmptyCommand` 也会被不可判定判定覆盖。未发现遗漏的解析失败 `RuleID`。

### 3.3 边界说明与结论

- **空字符串/纯空白**在 `validateCommonExecInput`（[service.go](../../../internal/server/mcp/service.go#L967-L973)）及 `ProposeExternal`（[bus.go](../../../internal/server/execbus/bus.go#L171-L179)）入口就以 `400 INVALID_REQUEST` 拒绝，**不会进入 Guard、不会落 blocked 审计行，但也不派发**；纯注释命令则进入 Guard 并得到 `L2_EMPTY_COMMAND`/`MALFORMED_COMMAND_BLOCKED`。这是更早的输入校验失败闭合，不是安全放行；若验收措辞把“空字符串也必须落 blocked 行”作为字面要求，则这一点需要另行记录，但不构成本轮的安全阻断。
- **结论：H-01 CLOSED**。fail-open 根因已修复，合法 L2 与既有 Web guard 行为未被破坏。

## 4. H-02 复审：OPEN（High）

### 4.1 已修复部分

- Migration 014 建立 `session_node_history(session_id, node_id)`：`session_id` 指向 `sessions(id) ON DELETE CASCADE`；**`node_id` 没有外键，更没有 `ON DELETE CASCADE`**，因此节点删除不会清除历史归属：[migrations.go](../../../internal/server/store/migrations.go#L543-L551)。
- 新增 `session_nodes` 插入触发器与 `command_executions` 插入触发器，迁移时还从当前 `session_nodes` 与 `command_executions` 回填：[migrations.go](../../../internal/server/store/migrations.go#L552-L570)。
- `SearchHistory` 取每个候选会话的 H（[service.go](../../../internal/server/mcp/service.go#L729-L737)），要求 H 非空且每个节点都落在 Token Scope 内，并做命中节点二次过滤；`total_sessions`/`total_hits` 只累计过滤后的结果，不再使用全局计数：[service.go](../../../internal/server/mcp/service.go#L743-L818)。
- 节点历史读取是 `session_node_history UNION session_nodes UNION command_executions`：[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L1196-L1204)。
- 对 **Migration 014 安装之后**的“先有触发器再解绑/删除”场景，修复有效：`TestSecurityH02_SearchHistoryBlocksUnboundAndDeletedNodes`（[API 回归](../../../internal/server/api/security_mcp_sod_test.go#L1791-L1967)）与 `TestMigration014_SessionNodeHistoryTriggersBackfillAndDeletePersistence`（[store 回归](../../../internal/server/store/session_node_history_test.go#L12-L221)）均 PASS；API 用例的 MCP/REST 双路径、title/user/assistant/command 与纯 `node_a` 可召回断言均通过。

### 4.2 未修复的存量升级分支（High）

**根因：Migration 014 之前的历史解绑/删除无法从现有表恢复，而修复没有把这类既有会话标记为不可信。**

- 升级前 `session_nodes` 上的节点绑定是**会删除的当前状态**（[migrations.go](../../../internal/server/store/migrations.go#L61-L63)）；`command_executions.node_id` 同样 `ON DELETE CASCADE`（[migrations.go](../../../internal/server/store/migrations.go#L78-L82)）；`messages` 只有 `session_id/role/content/...`，**没有 node_id 或绑定快照**（[migrations.go](../../../internal/server/store/migrations.go#L69-L75)）。
- Migration 014 的表和触发器只能在升级时安装，回填只取**当时的** `session_nodes` 和**当时仍存在的** `command_executions`（[migrations.go](../../../internal/server/store/migrations.go#L552-L569)）。因此 v1.7 存量库里在升级前已解绑或删除 node_b 的会话，H 会缺少 node_b。
- `ListHistoricalNodeIDsBySessionIDs` 只 union 这三张表，不检查 messages 的隐藏历史（[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L1196-L1204)）；`SearchHistory` 于是把缺失 node_b 的会话误认为 H 完整且是 Scope 内子集，返回其 title/user/assistant 命中。

**独立复现（未修改仓库，使用 `go test -overlay`）：**

1. 取已含 Migration 014 的内存库，删除 014 表/触发器并把 `schema_migrations.version=14` 删除，恢复为 v13 形态；
2. 创建 `node_a`、`node_b` 与 `sess_premigration`，把两会话节点都绑定；
3. 写入 assistant 消息 `legacy_r2_marker_assistant from old node_b`（没有 command_executions 行）；
4. 在 v14 触发器不存在时执行 `RemoveNode("sess_premigration", "node_b")`；
5. 重新运行 `Migrate()`，以模拟升级安装 Migration 014；
6. 创建仅 Scope `node_a`、具备 `history:search` 的 Token，请求 REST `/api/v1/external/search?q=legacy_r2_marker_assistant`。

实跑输出：

```text
reconstructed H=[node_a] (lost pre-migration node_b)
search result: total_sessions=1 total_hits=1
body={"query":"legacy_r2_marker_assistant","items":[{... "node_ids":["node_a"],
      "matches":[{"match_type":"assistant",
      "snippet":"legacy_r2_marker_assistant from old node_b",...}]}],
      "total_sessions":1,"total_hits":1}
--- FAIL: TestAuditR2_PreMigrationUnbindLeak ... 
H-02 REMAINS OPEN for pre-migration unbind: node_a-only token retrieved legacy content
INDEPENDENT_REPRO_EXIT=1
```

该漏洞在 MCP 与 REST 上等价：MCP `tools/call` 与 REST `/external/search` 都调用同一个 `Service.SearchHistory`（[tools.go](../../../internal/server/mcp/tools.go#L335)、[external.go](../../../internal/server/api/external.go#L196)）。当前 `TestMigration014...backfill_from_v13` 只预置了“仍存在的 `session_nodes` + 一条仍存在的 command_executions 行”，因此不会发现这个漏洞；全量 suite 的绿色也不能证明本条闭合。

**阻断判定：High，H-02 仍 OPEN。** 需要在升级迁移中保守处理无法证明归属的存量会话（例如新增 legacy provenance 标记并让 `SearchHistory` 对这类会话仅接受有明确 `node_id` 的 command 命中，或直接 fail-closed 拒绝），并新增“v13 数据库先解绑/删节点、再升级到 014、再建 Token 搜索”的 MCP/REST 回归。仅以“升级后新触发器会记录”不能修复升级前已经丢失的归属事实。

## 5. F-03 复审：CLOSED

### 5.1 修改后的代码证据

1. `ProposeExternal` 构造记录时直接保留 `IdempotencyKey: req.IdempotencyKey`：[bus.go](../../../internal/server/execbus/bus.go#L231-L245)；旧代码在创建前对 blocked 清空 key 的逻辑已不存在，从构建记录到 `Create`（[bus.go](../../../internal/server/execbus/bus.go#L314-L323)）前没有任何清空操作。
2. 幂等预查命中 `blocked` 时，统一进入 `replayIdempotentRecord`：先 `verifyIdempotencyMatch` 检查 tool/node/CommandSHA256，再按原始 RiskLevel/RuleID/ToolName 还原 `REDLINE_BLOCKED` / `MALFORMED_COMMAND_BLOCKED` / `READONLY_TOOL_MUTATION_DENIED` / `RISK_CEILING_EXCEEDED`，返回原 `exec_id`：[bus.go](../../../internal/server/execbus/bus.go#L1007-L1033)。唯一索引竞争回查走同一 helper：[bus.go](../../../internal/server/execbus/bus.go#L314-L321)。
3. 唯一索引仍为 `(service_token_id, idempotency_key) WHERE idempotency_key != ''`：[migrations.go](../../../internal/server/store/migrations.go#L537-L539)。同 key 换工具/节点/命令在 `verifyIdempotencyMatch` 返回 `ErrIdempotencyConflict`，上层映射 409 `IDEMPOTENCY_CONFLICT`：[service.go](../../../internal/server/mcp/service.go#L897-L902)。
4. Scope 外请求在 Step 2 返回 `ErrScopeForbidden`，按设计**不创建执行记录**（[bus.go](../../../internal/server/execbus/bus.go#L210-L220)），所以该 key 此前未被占用；之后在 Scope 内合法使用它不是绕过。若 key 已先落在 blocked 行，再改 Scope 外节点/工具，预查会先返回 conflict，不会新增记录也不会派发。

### 5.2 实跑验证

- `TestSecurityF03_BlockedIdempotencyReplayAndConflict`（[execbus 回归](../../../internal/server/execbus/security_execbus_test.go#L1256-L1425)）**PASS**：覆盖 L3、malformed、readonly 阻断、L1 risk ceiling 四类 blocked；同载荷重放同错误/同 ID、1 行；换命令/工具冲突；5 并发同 key 仅 1 行、全部 `ErrMalformedCommand`、0 派发；`TestSecurityM07...` 还验证 readonly 阻断后换 mutate 同 key 为冲突、换新 key 才成功。
- `TestSecurityF03_MCPAndRESTBlockedIdempotencyAndInputBounds`（[API 回归](../../../internal/server/api/security_mcp_sod_test.go#L1971-L2136)）**PASS**：MCP/REST 均有 L3 重放、409 冲突、malformed 重放并断言 `exec_id` 稳定及数据行数不增长；`dispatch=0`。
- **本次独立 overlay 测试** `TestAuditR2_F03IdempotencyMatrix` **PASS**：验证 Scope 外首次请求不落行/不派发，随后同一 key 在 Scope 内合法成功（1 次 L1 派发）；readonly blocked 原错误重放、换 mutate 为 conflict；malformed 换命令、换节点为 conflict。最终仅 3 条记录、只有合法 L1 的 1 次派发。
- 结论：**F-03 CLOSED（Medium）**，无幂等键清空/冲突遗漏。

## 6. 增量 diff 与长度边界回归检查

- 已全量审阅 12 个修改文件与新增测试，改动集中在 H-01/H-02/F-03 及长度边界和对应测试；没有修改 `internal/protocol/`、`cmd/agent/`、`prefix_stability_test.go`、`warmer.go`。
- 新增常量 `MaxCommandBytes=16*1024`、`MaxReasonBytes=1024`：[types.go](../../../internal/server/execbus/types.go#L31-L33)。
- API service 与 bus 两层都先于 Guard/数据库执行严格 `>` 比较：[service.go](../../../internal/server/mcp/service.go#L974-L993)、[bus.go](../../../internal/server/execbus/bus.go#L171-L179)。因此 `len == Max` 仍允许，不存在“边界值被截断”路径；超限直接 `INVALID_REQUEST`，不写审计行、不派发。
- 已有 `TestSecurityBounds_CommandAndReasonLengthLimits`（[回归](../../../internal/server/execbus/security_execbus_test.go#L1429-L1477)）覆盖 command 16 KiB+1、reason 1 KiB+1 拒绝以及精确 1 KiB reason 成功；API 侧用例覆盖 MCP/REST 双工具超限并断言行数不变、dispatch=0：[security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L2077-L2136)。
- 未发现长度边界导致的新 High/Medium；无边界截断漏洞。

## 7. 全量实跑记录

| 命令 | 结果 | 证据摘要 |
|---|---|---|
| `go test -race -count=1 ./...` | **PASS**（exit 0） | Go `1.27.5 windows/amd64`；所有包 `ok`，包括 `internal/server/api`、`execbus`、`store`、`guard`、`mcp`、`hub`、`ai`、`cmd/server`、`cmd/agent` |
| `CGO_ENABLED=0 go build ./cmd/server ./cmd/agent` | **PASS**（exit 0） | 无输出，退出码 0 |
| `cd web && npm test` | **PASS** | `166 tests / 44 suites` 全部通过 |
| `cd web && npm run build` | **PASS**（环境修正后） | 首次使用系统 `TEMP` 时 esbuild 删除临时文件 `Access is denied`；将 `TEMP/TMP` 指向 `web/node_modules/.audit-tmp-r2` 后同一 `tsc --noEmit && vite build` 成功，2007 modules、Vite build 完成；临时目录已清理 |
| 定向门禁：`go test -race -count=1 -v -run '^(TestSecurity(M0[1-8]\|H01\|H02\|F03\|Bounds)\|TestResultIsUndecidable\|TestMigration014)' ./internal/server/api ./internal/server/execbus ./internal/server/guard ./internal/server/store` | **PASS**（exit 0） | 所有列出的 M/H/F/边界/迁移用例 PASS；未发现针对既有套件回归 |
| 独立 H-01 overlay 矩阵 | **PASS**（exit 0） | 48 个组合全部 blocked，0 dispatch |
| 独立 F-03 overlay 矩阵 | **PASS**（exit 0） | 重放/冲突/Scope 首次行为符合契约，仅合法 L1 派发 1 次 |
| 独立 H-02 pre-migration overlay | **FAIL（预期发现漏洞，exit 1）** | `total_sessions=1, total_hits=1`，泄露 `legacy_r2_marker_assistant from old node_b`；见 §4.2 |

**门禁解释**：全量 `go test -race`、构建与前端构建通过，只说明仓库现有测试覆盖的面通过；独立 H-02 存量升级用例不在现有 suite 中，且该用例失败，故不能以全量绿色签发 GO。

## 8. M-01～M-08 更新后的完整门禁状态

| 门禁 | 状态 | 更新后的证据/说明 |
|---|---|---|
| M-01 SoD | **PASS** | `TestSecurityM01_SoDAndMCPTransportHardening` 通过；本轮 diff 未触碰鉴权域/路由；整包 race 通过 |
| M-02 Scope 越权与审批期 TOCTOU | **PASS** | API 与 execbus 的 `TestSecurityM02...` 均通过；scope 外不落行、吊销/删节点/篡改/过期后批准失败、0 派发无退化 |
| M-03 L3 AST 红线与混淆 | **PASS** | API/execbus `TestSecurityM03...` 通过；H-01 修复及本次 48 组合独立矩阵覆盖 ParseError/NUL/空注释/嵌套未闭合语法并全部 blocked、0 dispatch |
| M-04 Web auto_mode 隔离 | **PASS** | API/execbus `TestSecurityM04...` 通过；外部路径仍不读取 `auto_mode_until`，OOB L2 仍挂起 |
| M-05 跨 Token 与历史搜索 | **FAIL** | 常规 MCP/REST 解绑/删除用例通过，跨 Token 404 未退化；但 §4.2 的预迁移存量解绑分支仍可跨 Scope 泄露，`TestAuditR2_PreMigrationUnbindLeak` 失败。H-02 未闭合 |
| M-06 并发审批/过期清扫 | **PASS** | API/execbus `TestSecurityM06...` 及全量 `-race` 通过；本轮 F-03 改动未引入锁内 I/O/双重派发 |
| M-07 readonly 偷渡 | **PASS** | API/execbus `TestSecurityM07...` 通过；L2 + delegated 的只读工具仍硬拒绝、0 派发；blocked 保留 key 并导致后续 mutate 同 key 冲突 |
| M-08 委托红线、工具裁剪与幂等 | **PASS** | API/execbus `TestSecurityM08...` 通过；L3 阻断、工具裁剪、5 并发幂等、同 key 冲突均通过；F-03 的 blocked 键保留/重放已补测并通过 |

**总门禁：NO-GO（M-05 FAIL）。**

## 9. 新问题/阻断项汇总与签发条件

### H-02-R1（High，H-02 的存量升级残余，直接阻断）

- 复现步骤：见 §4.2；在 v13→014 的升级测试里，必须把“014 之前已解绑/删除 node”作为独立场景，不能只验证“升级后触发器存在时解绑”。
- 阻断判定：允许 `node_a`-only Token 返回含 `node_b` 历史内容的 assistant 命中，破坏设计 §6.2 和 M-05 的跨 Scope 机密性要求，**必须修复并复审**。
- 修复方向：为 pre-014 会话/消息建立不可默认放行的 provenance 标记；无可靠节点归属时 `SearchHistory` fail-closed（至少拒绝非 command 命中/拒绝该会话），并补充升级前解绑、升级前节点删除、标题/用户/助手/命令命中的 MCP/REST 回归。

### G-01（验收治理阻断，非代码漏洞）

- `HEAD` 仍为 `4f03e23...`，不是整改提交；`git diff <base>..HEAD` 为空。整改改动未提交，`<FIX_COMMIT_SHA>` 未解析。
- 阻断判定：不能对未提交工作树签发可追溯的 GO。修复 H-02-R1 后，必须把整改（含回归测试）提交为明确 SHA，重跑全量命令，再以该 SHA 重新复审。

### 非阻断观察

- 空字符串/纯空白在入口返回 `INVALID_REQUEST`，不落 `blocked` 审计行（但仍 0 派发）；纯注释命令会落 `blocked`。若验收字面要求空串也必须落审计行，应单独修正；当前无安全放行。
- 本次未发现除 H-02-R1 之外的新的 High/Medium 代码问题；F-03 已关闭，H-01 已关闭。

**最终签发：NO-GO。** 在 H-02-R1 修复并完成 G-01 的可追溯提交与全量复跑之前，不得签发 APIS Phase 1（v1.8.0）安全验收 GO。
