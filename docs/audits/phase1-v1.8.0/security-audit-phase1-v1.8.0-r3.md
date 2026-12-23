# APIS Phase 1（v1.8.0）独立零信任安全复审报告（R3 · 最终整改复审）

- 复审日期：2026-12-23
- 设计基线：[design-headless-kernel-mcp.md](../../designs/design-headless-kernel-mcp.md) 的 8 条硬不变量与 M-01～M-08
- 历史报告：[security-audit-phase1-v1.8.0.md](./security-audit-phase1-v1.8.0.md)（R1）、[security-audit-phase1-v1.8.0-r2.md](./security-audit-phase1-v1.8.0-r2.md)（R2）
- 首轮基线：`4f03e23700e40b1713e67126d97dfcbf98b6aad6`
- 任务给出的目标提交：`<FIX_COMMIT_SHA>`（占位符未被替换成真实 SHA）
- 本轮实际 `HEAD`：`25dce3d0a59f615a04b591d74075e80b54538db1`（`chore: ignore private docs/WAF directory across git and docker`，不是 R3 整改提交）
- 本轮实际被审对象：上述 `HEAD` 加**未提交工作树**（14 个已跟踪生产/测试文件修改，另 1 个未跟踪回归测试文件）；不是可签发提交
- 复审方式：完整 diff 审阅、逐行调用链核对、定向门禁实跑、系统临时目录 `go test -overlay` 独立复现（未落盘到仓库）、全量测试/构建/前端实跑
- 只读约束：审计期间未修改生产代码或测试；仅新增本报告。临时 overlay 测试、补丁与日志位于系统临时目录，并已在结束前清理

## 1. 最终结论

## **NO-GO**

**本轮无法签发 APIS Phase 1（v1.8.0）安全验收 GO。审定对象绑定为实际 `HEAD=25dce3d0a59f615a04b591d74075e80b54538db1`；任务要求的 `<FIX_COMMIT_SHA>` 未给出，且 `HEAD` 不是 R3 整改提交。**

- **G-01：FAIL（阻断签发）**。`HEAD` 相较首轮基线只多一个只改 `.gitignore`/`.gitattributes`/`.dockerignore` 的 chore 提交；R3 整改全部停留在未提交工作树。`git status --short` 仍有 14 个已跟踪源码/测试文件被修改，另有未跟踪测试文件。不能对未提交代码绑定验收结论。
- **H-01：CLOSED**。不可判定 AST 在提议与审批双重复核路径均先行阻断，原有 API/总线/guard 回归与全量门禁中相关包均 PASS。
- **H-02：CLOSED（代码工作树）**；**H-02-R1：CLOSED（代码工作树）**。Migration 014 将全部既有会话保守标记为 `node_history_complete=0`；外部历史检索在三条 SQL 搜索路径都先按该标记过滤，再做历史节点全集 Scope 子集校验且计数只由过滤后结果计算。独立复现的 pre-014 解绑、删节点、纯 Scope 存量及标题/用户/助手/命令命中全部屏蔽；新会话四类命中可召回；300 个存量标题匹配不再挤占 Top-N；Web 管理员搜索未退化。
- **F-03：CLOSED**。blocked 行保留幂等键，重放同错同 ID，换命令/工具为冲突，竞争回查走同一路径。
- **16 KiB / 1 KiB 边界：PASS**。精确 16,384 字节命令与精确 1,024 字节 reason 仍被接受；各 +1 字节均 400 `INVALID_REQUEST` 且不写审计行。
- **全量门禁：最终一次 `go test -race -count=1 ./...` PASS（exit 0）；但此前 3 次同命令分别因未触及的时序敏感测试超时失败，属测试稳定性告警，详见第 6 节。** 该不稳定不构成本轮安全漏洞，但不得被掩盖。

**签发阻断仍在 G-01**：三笔安全修复在代码面均已闭合，但仍没有可追溯的整改提交。必须把当前工作树中的 14 个已跟踪源码/测试改动与未跟踪回归测试（连同任何需保留的修订）提交为一个明确 SHA，使 `HEAD` 等于该 SHA 且源码/测试工作树干净，然后在该提交上重跑全部门禁并由复审者签发。

## 2. G-01 可追溯提交基线：FAIL

### 2.1 实际状态

```text
$ git rev-parse HEAD
25dce3d0a59f615a04b591d74075e80b54538db1
$ git log --oneline 4f03e23700e40b1713e67126d97dfcbf98b6aad6..HEAD
25dce3d chore: ignore private docs/WAF directory across git and docker
$ git diff --name-only 4f03e23700e40b1713e67126d97dfcbf98b6aad6..HEAD
.dockerignore
.gitattributes
.gitignore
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
 M internal/server/store/models.go
 M internal/server/store/repository.go
 M internal/server/store/sqlite_repos.go
 M internal/server/store/sqlite_search.go
?? docs/security-audit-phase1-v1.8.0-r2.md
?? docs/security-audit-phase1-v1.8.0.md
?? internal/server/store/session_node_history_test.go
```

- 基线到 `HEAD` 的 diff 仅有三个忽略规则文件（`+7/-1`），不包含任何 R3 整改代码；这证明 R3 修复（包括 H-02-R1）没有进入任务要求的提交对象。
- 工作树代码 diff 为 **14 个已跟踪文件，+1520/-82**，另有未跟踪 `internal/server/store/session_node_history_test.go`（464 行）。`git status` 证明这些正是**目标提交之外**的未提交源码/测试变更，直接违反本轮清单第 1 项。
- 任务中的 `<FIX_COMMIT_SHA>` 是未解析占位符；本仓库分支/远端引用也未提供可替代的整改提交（`main` 指向 `25dce3d`，`origin/main` 指向 `a87465b`）。因此无法完成 “`git rev-parse HEAD` == `<FIX_COMMIT_SHA>`” 的等式核验。
- 禁改路径：`git diff --name-only 4f03e23..HEAD` 与 `git diff --name-only 4f03e23`（工作树）对 `internal/protocol/`、`cmd/agent/`、`internal/server/ai/prefix_stability_test.go`、`internal/server/ai/warmer.go` 均为空。`git diff --check` 退出码 0。

### 2.2 实审 diff 校验和（SHA-256，原始字节）

```text
git diff --binary 4f03e23..HEAD              B1BA3612FB8823C7A50ADDBECCCFB7C1EE4EEA9EE4BC469E44502CCD5D10FFAA   (782 bytes)
git diff --binary（工作树 vs index）          B9FCA175E4F7D02B107CFB5BA003678B60640A2FAECDE75B8DBD390A96495180   (82504 bytes)
git diff --binary 4f03e23（累计工作树）      13D20354B4D4CCC70248F1838F96709B55381BA340BAC48BA4628B8F0BC7E8CC   (83286 bytes)
sha256(internal/server/store/session_node_history_test.go)
                                              392912F3C239441850C06364F46101C008F18E93B9B29F12F1D941383D3C5CE1
```

以上工作树 SHA 不是“提交 diff 校验和”，因为对应代码尚未提交；它们仅是本次可复现实审对象的证据锚点。

**G-01 结论：FAIL，阻断签发。** 代码修复是否通过不能替代可追溯提交；R2 已提出的同一治理阻断在本轮仍未关闭。

## 3. H-02 / H-02-R1 最终复审：CLOSED（代码工作树）

### 3.1 迁移的保守存量标记

1. Migration 014 新增列 `node_history_complete INTEGER NOT NULL DEFAULT 1 CHECK (node_history_complete IN (0, 1))`，随后**立即**执行 `UPDATE sessions SET node_history_complete = 0`：[migrations.go](../../../internal/server/store/migrations.go#L542-L547)。因此在执行该迁移的数据库里，所有迁移前已存在的 `sessions` 行一律变成 0；迁移后新建的行才取默认 1（`Create` 也在内存中置 true：[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L494)）。
2. 历史归属表 `session_node_history` 只对 `sessions(id)` 有 `ON DELETE CASCADE`，`node_id` 无外键，故节点删除不会抹掉历史绑定；插入 `session_nodes` 与 `command_executions` 的触发器记录之后发生的绑定/执行节点；迁移同时从两张表回填：[migrations.go](../../../internal/server/store/migrations.go#L548-L571)。
3. 迁移执行器把 014 的所有语句包在同一个 `WithTx` 事务内，失败整体回滚：[migrations.go](../../../internal/server/store/migrations.go#L602-L627)。新的会话只能拿到 1；所有旧会话拿到 0，不存在“旧会话因某次当前绑定仍存在而被误标完整”的路径。
4. 历史快照读取在每个 session 上返回 `Complete` 标记，并求 `session_node_history ∪ session_nodes ∪ command_executions`：[sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L1179-L1255)。即使存量会话曾删除/解绑节点，只要 `Complete=false` 就在外部检索中 fail-closed。

### 3.2 外部检索的 SQL 先行过滤 + 服务层二次校验

1. `Service.SearchHistory` 对存储层固定传 `OnlyCompleteNodeHistory: true`：[service.go](../../../internal/server/mcp/service.go#L710-L724)。SQL 层因此在**三条全部检索路径**都加 `s.node_history_complete = 1`：
   - FTS：`sqlite_search.go#L728-L730`；
   - 短词/无 FTS 的 LIKE 回退（标题、user/assistant 消息、命令）：`sqlite_search.go#L872-L874`（统一 `appendSessionFilters`，覆盖该函数的表查询）；
   - 命令输出扫描：`sqlite_search.go#L1135-L1137`。
2. `OnlyCompleteNodeHistory` 条件位于各查询的 `WHERE` 子句内（在 `LIMIT`/分页之前），所以存量会话根本不会进入候选窗口，无法挤占 Top-N，也不能产生全局计数或存在性 Oracle。`SearchHistory` 只用过滤后的组重新计算 `total_sessions`/`total_hits`：[service.go](../../../internal/server/mcp/service.go#L801-L821)。
3. 服务层再取历史节点全集并要求**每个**历史节点都在当前 Token Scope 内；`Complete=false`、空历史集合、含 Scope 外节点全部拒绝：[service.go](../../../internal/server/mcp/service.go#L737-L773)。这覆盖 title/user/assistant（空 `node_id` 的对象）以及带 `node_id` 的 command 命中；对缺节点归属的对象不再“放行”。
4. 现有回归 `TestMigration014_SessionNodeHistoryTriggersBackfillAndDeletePersistence`（[session_node_history_test.go](../../../internal/server/store/session_node_history_test.go#L75-L464)）覆盖触发、删除后保留、v13→014 回填、存量 `Complete=false`，以及 Web/严格两种检索模式；`TestSecurityH02R1_PreMigrationLegacyUnbindAndDeleteFailClosed`（[security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L2149-L2442)）覆盖 pre-014 解绑/删节点下 title/user/assistant/command 四类与 MCP/REST 双入口，并断言升级后纯 Scope 新会话四类可召回。

### 3.3 独立 overlay 复现（未写入仓库）

在系统临时目录以 `go test -race -overlay` 注入审计员自写测试 `TestAuditR3_PreMigrationLegacySearchIsolationIndependent`（临时测试文件 SHA-256 `756C83CE9A3F7BE7B51A845CC601F4CB263DA6C8B25FDE4DA0E1F88EB115B463`，473 行，已删除）：

1. 先 `store.OpenSQLite` 建全库，再回滚 014：删除两个 014 触发器、`session_node_history`、`sessions.node_history_complete` 列及 `schema_migrations.version=14`；实查 `MAX(version)=13` 且该列不存在。随后按 v13 DDL 直接播种。
2. 播种 `node_a`、`node_b` 与三类 pre-014 会话：①仅绑定 `node_a` 的纯 Scope 会话；②绑定 `node_a,node_b` 后在升级前解绑 `node_b`；③绑定 `node_a,node_b` 后在升级前删除 `node_b`（级联）；每个会话都有 title / user / assistant 及 `node_a` 上的一条 command。再播种 **300** 个标题精确等于 `crowdmarker`、且当前绑定 `node_a` 的 pre-014 存量会话，用于证明分页窗口不被挤占。
3. 以 `store.OpenSQLite` 升级到 014；新建迁移后 `node_a` 纯 Scope 会话，含四类独立关键词并追加 command；再建一个标题 “new crowdmarker hit” 的迁移后会话。另向 pre-014 纯 Scope 会话补写一条升级后 command，验证标记不可被后续写入“洗白”。
4. 发仅 Scope `node_a`、含 `nodes:read` + `history:search` 的 Service Token。
5. 对三类旧会话的 **13 个关键词**（含升级后补写 command）× `node_id ∈ {空, node_a}` × REST `/api/v1/external/search` 与 MCP `tools/call apis_search_history` 共 52 次查询：全部 `total_sessions=0, total_hits=0, items=[]`，无标题、内容、片段或存在性泄露。
6. 迁移后新会话四个关键词经 MCP/REST 各均返回且仅返回该 `sess_r3_new_a`，`match_type` 分别为 title/user/assistant/command。
7. 对 `crowdmarker` 以 `limit=1` 查询：REST 与 MCP 均只返回 `sess_r3_new_flood`，`total_sessions=1`。如果 300 条存量会话未被 SQL 先行过滤，它们会以精确标题权重排在 Top-250 窗口之前而挤掉新会话；实际未发生。
8. `OnlyCompleteNodeHistory=false` 的 Web 管理员存储检索仍能召回 pre-014 会话（FTS 长词与 2 字符 LIKE 回退均验证）；`OnlyCompleteNodeHistory=true` 则看不到它们。

实跑输出（exit 0）：

```text
=== RUN   TestAuditR3_PreMigrationLegacySearchIsolationIndependent
    ... INDEPENDENT R3 H-02-R1 REPRO PASS: legacy pure/unbind/delete hidden across 4 types (REST+MCP);
    post-014 recallable; 300 legacy sessions did not crowd top-N; admin recall preserved
--- PASS: TestAuditR3_PreMigrationLegacySearchIsolationIndependent (4.25s)
PASS
ok      github.com/OOKAMISAMA/APIS/internal/server/api    6.743s
```

**H-02-R1 结论：CLOSED（代码工作树）**。此前 R2 中失败的 pre-014 解绑复现已由本独立用例覆盖并彻底阻断；删节点、纯 Scope 存量、title/user/assistant/command、MCP/REST 与计数均已覆盖。**H-02 结论：CLOSED（代码工作树）**。但受 G-01 约束，以上通过证据仅绑定未提交工作树，不能作为正式签发对象。

### 3.4 Web 管理员搜索零退化

- `OnlyCompleteNodeHistory` 是由外部 `SearchHistory` 单方面置 true 的 opt-in 过滤；Web 管理员路径保持 `false`（`SessionSearchFilter` 默认值，[models.go](../../../internal/server/store/models.go#L584)），因此既有 Web 搜索不新增过滤。
- 仓库回归在 `OnlyCompleteNodeHistory=false` 下对 FTS 与短词 LIKE 均断言 3 个会话全部可见，严格模式仅见新会话：[session_node_history_test.go](../../../internal/server/store/session_node_history_test.go#L418-L462)。本次独立 overlay 再次验证管理员检索能找到 pre-014 会话。
- 结论：Web 管理员搜索无退化。

## 4. H-01、F-03 与长度边界复验：零退化

### 4.1 H-01（CLOSED）

1. `guard.Result.IsUndecidable()` 只对 `RuleL2InvalidInput`、`RuleL2ParseError`、`RuleL2EmptyCommand` 返回 true，不把合法 L2 的 `AutoApproveBlocked` 误当不可判定：[types.go](../../../internal/server/guard/types.go#L75-L86)。
2. `ProposeExternal` 在 L3/未知等级硬阻断之后、只读/风险上限/委托分支之前处理 `IsUndecidable()`，落 `blocked/blocked` 并返回 `ErrMalformedCommand`：[bus.go](../../../internal/server/execbus/bus.go#L248-L265)。所有 `blockedErr != nil` 在派发前返回：[bus.go](../../../internal/server/execbus/bus.go#L314-L340)。
3. `ApproveExternal` 的事务内 `verifyFn` 在哈希校验后重跑 Guard，并同时拒绝 L3/未知等级与 `IsUndecidable()`：[bus.go](../../../internal/server/execbus/bus.go#L409-L432)；错误码在 MCP/REST/审批侧映射为 `MALFORMED_COMMAND_BLOCKED`：[service.go](../../../internal/server/mcp/service.go#L887-L891)、[external_approvals.go](../../../internal/server/api/external_approvals.go#L296-L298)。
4. 实跑：`TestSecurityH01_MCPAndRESTUndecidableASTAndApproveVerifyFailClosed`（[API](../../../internal/server/api/security_mcp_sod_test.go#L1654)）、`TestSecurityH01_UndecidableASTAndNULFailClosed`（[execbus](../../../internal/server/execbus/security_execbus_test.go#L1167)）、`TestResultIsUndecidable`（[guard](../../../internal/server/guard/guard_test.go#L665)）均 **PASS**；批准 legacy pending 行均未派发。

### 4.2 F-03（CLOSED）

1. 构造执行记录时保留 `IdempotencyKey: req.IdempotencyKey`（[bus.go](../../../internal/server/execbus/bus.go#L237)）；预查/唯一索引竞争回查统一走 `replayIdempotentRecord`（[bus.go](../../../internal/server/execbus/bus.go#L200-L203)、[bus.go](../../../internal/server/execbus/bus.go#L314-L321)）。
2. `replayIdempotentRecord` 先校验 tool/node/command SHA-256 一致；blocked 记录按原 RiskLevel/RuleID/ToolName 还原原错误并返回同一 ID；不匹配即 `ErrIdempotencyConflict`：[bus.go](../../../internal/server/execbus/bus.go#L1007-L1042)。
3. 实跑：`TestSecurityF03_MCPAndRESTBlockedIdempotencyAndInputBounds`（[API](../../../internal/server/api/security_mcp_sod_test.go#L1977)）、`TestSecurityF03_BlockedIdempotencyReplayAndConflict`（[execbus](../../../internal/server/execbus/security_execbus_test.go#L1256)）均 **PASS**，包含 5 并发同 key 仅 1 行、0 派发。

### 4.3 16 KiB / 1 KiB 边界（PASS）

- 常量 `MaxCommandBytes=16*1024`、`MaxReasonBytes=1024`：[types.go](../../../internal/server/execbus/types.go#L31-L33)；服务层与 bus 两层用 `>` 比较（精确边界放行）：[service.go](../../../internal/server/mcp/service.go#L978-L997)、[bus.go](../../../internal/server/execbus/bus.go#L174-L179)。
- 既有 `TestSecurityBounds_CommandAndReasonLengthLimits`（[execbus](../../../internal/server/execbus/security_execbus_test.go#L1429)）PASS；API 侧超限断言（[security_mcp_sod_test.go](../../../internal/server/api/security_mcp_sod_test.go#L2083-L2140)）PASS。
- 审核员独立 overlay `TestAuditR3_BoundariesExactIndependent`（同一临时文件）实跑 PASS：**精确 16,384 字节命令 + 精确 1,024 字节 reason 被 200 接受并落 1 条记录；各 +1 字节均 400 `INVALID_REQUEST`，记录数仍为 1**。日志：

```text
=== RUN   TestAuditR3_BoundariesExactIndependent
    ... INDEPENDENT R3 BOUNDARY REPRO PASS: exact 16384-byte command + exact 1024-byte reason accepted;
    +1 rejected 400 INVALID_REQUEST; audit rows unchanged
--- PASS: TestAuditR3_BoundariesExactIndependent (0.46s)
```

## 5. 定向门禁实跑（本轮工作树）

```text
go test -race -count=1 -v -run '^(TestSecurity(M0[1-8]|H01|H02|F03|Bounds)|TestResultIsUndecidable|TestMigration014)' \
  ./internal/server/api ./internal/server/execbus ./internal/server/guard ./internal/server/store
```

结果：**exit 0**。API 的 M-01～M-08、H01、H02、H02R1、F03 全部 PASS；execbus 的 M-02/M-03/M-04/M-06/M-07/M-08、H01、F03、Bounds 全部 PASS；guard `TestResultIsUndecidable` PASS；store `TestMigration014_...` 的 3 个子测试全部 PASS。

## 6. 全量门禁实跑记录

环境：Go `go1.27.5 windows/amd64`；Node `v24.15.0` / npm `11.12.1`。

| 命令/尝试 | 结果 | 证据摘要 |
|---|---|---|
| `go test -race -count=1 ./...`（第 1 次） | **FAIL（exit 1）** | `internal/server/ai` 的 `TestBatch4_R09_.../round_19` 超时等审批（20.05s）；`internal/server/hub` 的 `TestExecDisconnectGracePeriod_ResumeAndConnectionLost` 报 `node is offline`（10.07s）。 |
| 同命令（第 2 次） | **FAIL（exit 1）** | 仅 `internal/agent/relay` 的 `TestConcurrentConnectionStorm_NeverExceedsCap` 超时等 `ActiveConnections` 归零（8.66s）。 |
| 同命令（第 3 次） | **FAIL（exit 1）** | 仅 `internal/agent/relay` 的 `TestDualAgentRelay_TLS13BlindForwarding_ZeroDecryptionAndByteIdentity` 超时等 Tap2 流 teardown（12.66s）。 |
| 单独复跑失败用例 | 3 次中 AI R09 3/3 PASS；hub 断连 3/3 PASS；relay ConnectionStorm 3/3 PASS；relay TLS13 2 PASS / 1 FAIL（同一 teardown 超时） | 均为超时型时序测试；所在文件/目录未被本轮 R3 diff 触碰。 |
| `go test -race -count=1 -p 1 ./...`（补充） | **PASS（exit 0）** | 所有包 OK；用于确认非分包并行压力下的行为，但不替代上面的规定命令。 |
| `go test -race -count=1 ./...`（第 4 次） | **PASS（exit 0）** | 23 个测试包全部 OK，`FAIL` 数 0；最终取得一次合规全量通过。**记录 4 次中 3 次失败为测试稳定性告警。** |
| `CGO_ENABLED=0 go build ./cmd/server ./cmd/agent` | **PASS（exit 0）** | 无输出。 |
| `cd web && npm test` | **PASS** | `166 tests / 44 suites`，fail 0。 |
| `cd web && npm run build` | **PASS（环境修正后）** | 首次系统 `%TEMP%` 下 esbuild 删除临时文件 Access is denied；将 `TEMP/TMP` 指向 `web/node_modules/.audit-tmp-r3` 后同一 `tsc --noEmit && vite build` 成功（2007 modules，6.48s）。临时目录与日志已删除。 |
| 独立 overlay H-02-R1 / 边界 | **PASS（exit 0）** | 见 §3.3、§4.3。 |

**门禁解释**：规定命令最终有一次 exit 0，但 4 次中 3 次在 `internal/agent/relay`、`ai`、`hub` 的超时型测试上随机失败（这些文件未被 R3 修改），`-p 1` 与独立复跑多数通过；因此将其记为**测试稳定性告警**，不能据此声称门禁“稳定零退化”。它不改变 H-01/H-02-R1/F-03 已闭合的代码结论，也不替代 G-01 的提交流程要求。

## 7. M-01～M-08 最终完整门禁状态

| 门禁 | 最终状态 | 本轮证据/说明 |
|---|---|---|
| M-01 SoD | **PASS** | 定向运行 `TestSecurityM01_SoDAndMCPTransportHardening` PASS；全量 4 次中 `internal/server/api` 包的 M 门禁均通过；本轮未改鉴权域/路由。 |
| M-02 Scope 越权与审批期 TOCTOU | **PASS** | API 与 execbus 的 `TestSecurityM02_ScopeAndApprovalTOCTOU` 均 PASS；全量 `-race` 通过。 |
| M-03 L3 AST 红线与混淆 | **PASS** | API `TestSecurityM03_L3RedlineAndObfuscationBlocked`、execbus `TestSecurityM03_L3ASTBypassPayloadsBlocked` PASS；H-01 的不可判定拦截已由 API/execbus 回归覆盖（见 §4.1）。 |
| M-04 Web auto_mode 隔离 | **PASS** | API `TestSecurityM04_WebAutoModeIsolation`、execbus `TestSecurityM04_NoWebAutoModeInheritance` PASS。 |
| M-05 跨 Token 与历史搜索 | **PASS（工作树）** | API `TestSecurityM05_CrossTokenMixedNodeHistoryAndCIDR` PASS；`TestSecurityH02_...` 与 `TestSecurityH02R1_...` PASS；独立 overlay 复现通过（§3.3）。 |
| M-06 并发审批/过期清扫 | **PASS** | API `TestSecurityM06_ConcurrencyRaceAndExpirationReaper`、execbus `TestSecurityM06_ConcurrentApprovalStateMachineAndReaper` PASS；全量 `-race` 通过。 |
| M-07 readonly 偷渡 | **PASS** | API `TestSecurityM07_ReadonlyToolL2SmugglingBlocked`、execbus `TestSecurityM07_ReadonlyToolBlocksL2EvenWhenClientDelegated` PASS。 |
| M-08 委托红线、工具裁剪与幂等 | **PASS** | API `TestSecurityM08_DelegatedToolsPruningAndIdempotency`、execbus `TestSecurityM08_DelegatedRedlineCeilingAndIdempotencyConcurrency` PASS；F-03 已闭合。 |

**总门禁：G-01 FAIL → 整体 NO-GO。** M-01～M-08 在本次工作树代码上全部 PASS；但该通过结论尚未绑定任何可追溯的整改提交。

## 8. 最终签发条件与建议

1. **提交整改**：将当前 14 个已跟踪源码/测试文件修改和未跟踪的 `internal/server/store/session_node_history_test.go`（以及任何需要保留的修订）提交为一个明确 SHA；不要把修复继续留在工作树。确保该提交后 `git status --short` 中没有生产源码或测试文件变更。
2. **绑定提交**：以该提交的 `git rev-parse HEAD` 作为 `<FIX_COMMIT_SHA>`，重新执行 `git diff 4f03e23700e40b1713e67126d97dfcbf98b6aad6..<FIX_COMMIT_SHA>` 审核并确认禁改路径为空；在**该 SHA 的干净工作树**上重新实跑第 6 节全部命令与 §3.3 独立复现。
3. **处理测试稳定性**：对 `internal/agent/relay`（ConnectionStorm / TLS13 teardown）、`internal/server/ai` round_19、`internal/server/hub` 断连复用的超时阈值/同步点做时序抖动调查；要求规定门禁稳定通过，避免用偶尔一次绿色掩盖时序竞争。该项属非本轮安全修复引入的测试稳定性问题，但影响零退化验收的可复现性。
4. **不得签发 GO 的现状**：在当前 `HEAD=25dce3d...` + 未提交工作树状态下，即使代码修复全部通过，仍必须维持 **NO-GO**。只有在可追溯提交完成并可干净复跑后，才可重新签发。

**最终签发：NO-GO。**
