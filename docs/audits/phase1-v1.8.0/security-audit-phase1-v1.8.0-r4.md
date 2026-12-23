# APIS Phase 1（v1.8.0）独立零信任安全终审报告（R4 · 锚点核验与最终签发）

- 终审日期：2026-12-23
- 设计基线：[design-headless-kernel-mcp.md](../../designs/design-headless-kernel-mcp.md) 的 8 条硬不变量与 M-01～M-08
- 历史报告：[security-audit-phase1-v1.8.0.md](./security-audit-phase1-v1.8.0.md)（R1）、[security-audit-phase1-v1.8.0-r2.md](./security-audit-phase1-v1.8.0-r2.md)（R2）、[security-audit-phase1-v1.8.0-r3.md](./security-audit-phase1-v1.8.0-r3.md)（R3）
- 首轮基线：`4f03e23700e40b1713e67126d97dfcbf98b6aad6`
- R3 父提交：`25dce3d0a59f615a04b591d74075e80b54538db1`
- **唯一审定提交：`9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7`**
- 审定提交树对象：`115b7774f99a154e369f47d2f96243188c251ce4`
- 审计方式：提交图与原始字节 diff 校验、R3 实审对象的 SHA-256 对照、关键调用链复核，以及在 R4 审定提交上重新实跑定向安全门禁、全量竞态测试、零 CGO 构建和前端测试/构建
- 只读边界：未修改任何生产源码或测试；仅新增本报告。临时测试日志与前端临时目录位于仓库外或已清理的忽略目录，并已在结束前清理

## 1. 最终签发结论

## **GO**

**正式签发 APIS Phase 1（v1.8.0）安全验收 GO，签发对象严格绑定提交 `9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7`。**

该签发仅覆盖上述提交及其树对象 `115b7774f99a154e369f47d2f96243188c251ce4`。任何后续源码/测试修改、新的提交或重新打包的基线均不在本签发范围内，必须重新复审。

R3 唯一签发阻断项 **G-01 已闭环**：当前 `HEAD` 等于唯一审定提交，父提交正是 R3 父提交 `25dce3d0a59f615a04b591d74075e80b54538db1`；目标提交相对父提交恰好是 R3 实审过的 14 个已跟踪修改文件与 1 个新增回归测试，14 个修改文件的提交 diff 与 R3 工作树 diff 的原始字节 SHA-256 完全一致，新增测试文件的提交 blob 与 R3 记录的 SHA-256 完全一致。受控源码/测试工作树无未提交修改，剩余未跟踪文件仅为明确排除的过程审计报告及本报告。

在干净提交上，定向安全门禁、全量 `go test -race -count=1 ./...`、`CGO_ENABLED=0` 构建及前端测试/构建全部通过。**R4 未发现新的签发阻断项。**

## 2. G-01：CLOSED（不可变提交绑定与字节级一致性）

### 2.1 提交身份与干净基线

实跑结果：

```text
$ git rev-parse HEAD
9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7
$ git rev-parse HEAD^
25dce3d0a59f615a04b591d74075e80b54538db1
$ git rev-parse 'HEAD^{tree}'
115b7774f99a154e369f47d2f96243188c251ce4
```

- `HEAD` **严格等于**本轮唯一目标提交，且是 R3 父提交的直接子提交。
- `git diff --name-only HEAD` 为空：所有已跟踪源码/测试与 `HEAD` 字节一致，无未提交修改。
- 撰写本报告前，`git status --short` 仅显示三份过程报告 `docs/security-audit-phase1-v1.8.0.md`、`-r2.md`、`-r3.md` 为 `??`；没有生产源码或测试的未提交/未跟踪文件。新增本报告后，未跟踪项仅增加 `docs/security-audit-phase1-v1.8.0-r4.md`，符合本轮只读与报告新增约定。
- `git diff --check` 退出码 `0`：无空白错误或冲突标记。

### 2.2 目标提交的精确变更集

`git diff --name-status 25dce3d0a59f615a04b591d74075e80b54538db1..9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7` 输出如下，计数为 **15 个文件：14 个修改 + 1 个新增**：

```text
M  internal/server/api/external_approvals.go
M  internal/server/api/security_mcp_sod_test.go
M  internal/server/execbus/bus.go
M  internal/server/execbus/security_execbus_test.go
M  internal/server/execbus/types.go
M  internal/server/guard/guard_test.go
M  internal/server/guard/types.go
M  internal/server/mcp/protocol.go
M  internal/server/mcp/service.go
M  internal/server/store/migrations.go
M  internal/server/store/models.go
M  internal/server/store/repository.go
A  internal/server/store/session_node_history_test.go
M  internal/server/store/sqlite_repos.go
M  internal/server/store/sqlite_search.go
```

Diff 汇总为 `15 files changed, 1984 insertions(+), 82 deletions(-)`。没有变更集之外的文件，也没有删除文件。

### 2.3 与 R3 实审对象的原始字节一致性

以 PowerShell 原生 stdout 重定向保存 `git diff --binary` 原始字节后计算 SHA-256（分支读取、无文本编码转换）：

| 校验对象 | SHA-256 | 字节数 | 与 R3 锚点关系 |
|---|---|---:|---|
| `git diff --binary 25dce3d..9c001f8`（全部 15 个文件） | `F64CC39E3863CB135697DE89DE31E9F482A5A356170516E90056A9931773A7F6` | 100891 | 本次提交的完整增量锚点 |
| 同上，限定为 R3 的 14 个已跟踪修改文件 | `B9FCA175E4F7D02B107CFB5BA003678B60640A2FAECDE75B8DBD390A96495180` | 82504 | **与 R3 记录的“工作树 vs index”实审 diff SHA-256 完全一致** |
| `internal/server/store/session_node_history_test.go`（提交 blob 与工作树文件分别计算） | `392912F3C239441850C06364F46101C008F18E93B9B29F12F1D941383D3C5CE1` | 17673 | **与 R3 记录值及本轮工作树文件值完全一致** |

- 14 个已跟踪修改文件的 `diff --binary` 原始字节数与 SHA-256 均与 R3 的工作树实审哈希相同，不是“同名文件”或人工摘要比对。
- 新增测试文件的提交 blob 与工作树文件分别计算均得到上述 SHA-256；该文件为 464 行，并且已由提交跟踪，不再是 R3 时的未跟踪工作树文件。
- 因此本次签发提交不是对 R3 工作树的重新整理或近似等价副本，而是同一实审字节内容的可追溯提交。R3 对工作树的完整调用链审查与独立 overlay 证据可对应到该提交。

### 2.4 禁改路径与未触及范围

```text
$ git diff --exit-code v1.7.0..9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7 -- \
    internal/server/ai/prefix_stability_test.go internal/server/ai/warmer.go \
    internal/protocol cmd/agent
（无输出，退出码 0）
```

另外，`git diff --name-only 25dce3d..9c001f8 -- internal/agent/relay internal/server/ai internal/server/hub` 为空：本轮 R3→R4 整改未触碰这三个目录。`internal/server/ai` 的全量竞态测试本轮通过；禁改路径相对 `v1.7.0` 零改动。

**G-01 结论：CLOSED / PASS。** R3 的唯一签发阻断项已由可复现的不可变提交闭环。

## 3. 最终闭合状态表

### 3.1 缺陷与边界项

| 项目 | 最终状态 | R4 核验依据 |
|---|---|---|
| **G-01** 可追溯基线与干净工作树 | **CLOSED / PASS** | HEAD、父提交、树对象和 15 文件精确 diff 已绑定；14 文件 diff 哈希与新增测试 SHA-256 均与 R3 实审对象一致；已跟踪工作树相对 HEAD 无差异 |
| **H-01** 不可判定 AST 在外部提议/审批路径 fail-open | **CLOSED** | `Result.IsUndecidable()` 覆盖 `L2_INVALID_INPUT`、`L2_PARSE_ERROR`、`L2_EMPTY_COMMAND`；`ProposeExternal` 在委派/只读分支前阻断，`ApproveExternal` 在事务内复核；MCP/REST/审批错误码一致映射。定向 API 与 execbus 回归均 PASS |
| **H-02** 历史会话在解绑/删节点后泄露 Scope 外内容 | **CLOSED** | 外部检索强制 `OnlyCompleteNodeHistory=true`，FTS、LIKE 回退、命令输出扫描三条 SQL 路径均先行过滤；服务层再校验历史节点全集为 Token Scope 的非空子集，计数仅由过滤后结果计算。API H-02 回归 PASS |
| **H-02-R1** pre-014 存量会话无法可靠重建历史归属 | **CLOSED** | Migration 014 将全部存量会话保守标记为 `node_history_complete=0`；仅迁移后新会话默认完整；触发器与回填持久化历史节点。API H-02R1 回归与 store `TestMigration014_...` 三个子测试均 PASS |
| **F-03** blocked 记录清空幂等键 | **CLOSED** | `ExternalExecution` 保留幂等键；`replayIdempotentRecord` 按原阻塞类别恢复错误，参数不同返回冲突；唯一索引竞争回查走同一路径。API/execbus 回归 PASS，并发同键仅 1 行、0 派发 |
| **输入边界** 16 KiB 命令 / 1 KiB reason | **PASS** | 常量分别 `16*1024`、`1024`，服务层与总线均用 `>` 判断；精确边界接受、各 +1 拒绝的 R3 独立边界复现与本轮 `TestSecurityBounds_...` 均通过 |
| **空串/纯空白命令** | **预期设计，非缺陷** | 入口层返回 `400 INVALID_REQUEST`，0 派发、不落 `blocked` 审计行；本轮门禁通过，不改变该已确认行为 |

关键调用链复核位置：

- H-01：[guard/types.go](../../../internal/server/guard/types.go#L75-L86)、[execbus/bus.go](../../../internal/server/execbus/bus.go#L248-L267)、[execbus/bus.go](../../../internal/server/execbus/bus.go#L409-L430)、[mcp/service.go](../../../internal/server/mcp/service.go#L878-L897)、[api/external_approvals.go](../../../internal/server/api/external_approvals.go#L286-L303)
- H-02 / H-02-R1：[store/migrations.go](../../../internal/server/store/migrations.go#L542-L571)、[store/sqlite_repos.go](../../../internal/server/store/sqlite_repos.go#L1172-L1258)、[store/sqlite_search.go](../../../internal/server/store/sqlite_search.go#L726-L731)、[store/sqlite_search.go](../../../internal/server/store/sqlite_search.go#L872-L873)、[store/sqlite_search.go](../../../internal/server/store/sqlite_search.go#L1135-L1136)、[mcp/service.go](../../../internal/server/mcp/service.go#L705-L749)
- F-03：[execbus/bus.go](../../../internal/server/execbus/bus.go#L1007-L1043)、[execbus/bus.go](../../../internal/server/execbus/bus.go#L235-L239)、[execbus/bus.go](../../../internal/server/execbus/bus.go#L314-L322)

注：H-01、H-02、H-02-R1、F-03 的 R3 独立 overlay 验证所依据的代码字节已由 §2.3 的两个 SHA-256 锚点证明与本提交一致，因此其结论随提交重新绑定；本轮另在干净提交上重跑了正式回归与全量门禁。

### 3.2 M-01～M-08 强制红队门禁

| 门禁 | 最终状态 | 本轮实跑/审计要点 |
|---|---|---|
| **M-01** SoD 与鉴权域隔离 | **PASS** | `TestSecurityM01_SoDAndMCPTransportHardening` PASS；外部 Token 访问管理/审批路由被拒，Web 凭据访问外部域被隔离 |
| **M-02** Scope 越权与审批期 TOCTOU | **PASS** | API 与 execbus 的 `TestSecurityM02_ScopeAndApprovalTOCTOU` 均 PASS；`-race` 通过 |
| **M-03** L3 AST 红线与混淆 | **PASS** | API `TestSecurityM03_L3RedlineAndObfuscationBlocked` 与 execbus `TestSecurityM03_L3ASTBypassPayloadsBlocked` 均 PASS；H-01 不可判定输入已额外 fail-closed |
| **M-04** Web `auto_mode` 隔离 | **PASS** | API `TestSecurityM04_WebAutoModeIsolation` 与 execbus `TestSecurityM04_NoWebAutoModeInheritance` 均 PASS |
| **M-05** 跨 Token 与历史搜索 | **PASS** | API `TestSecurityM05_CrossTokenMixedNodeHistoryAndCIDR`、`TestSecurityH02_...`、`TestSecurityH02R1_...` 均 PASS |
| **M-06** 并发审批竞争与过期清扫 | **PASS** | API 与 execbus 的 `TestSecurityM06_...` 均 PASS；全量 `-race` 无数据竞争失败 |
| **M-07** 只读工具 L2 偷渡 | **PASS** | API `TestSecurityM07_ReadonlyToolL2SmugglingBlocked` 与 execbus `TestSecurityM07_ReadonlyToolBlocksL2EvenWhenClientDelegated` 均 PASS |
| **M-08** 委托红线、工具裁剪与幂等 | **PASS** | API `TestSecurityM08_...` 与 execbus `TestSecurityM08_...` 均 PASS；F-03 的 blocked 幂等重放/冲突及并发单行亦通过 |

**M-01～M-08 总状态：全部 PASS。**

### 3.3 八条硬不变量

| 不变量 | 状态 | 证据摘要 |
|---|---|---|
| 1 SoD | **PASS** | M-01 定向通过；本轮未改鉴权域/路由 |
| 2 只读工具防偷渡 | **PASS** | M-07 与 H-01 定向通过 |
| 3 L3 AST 红线零豁免 | **PASS** | M-03/H-01 定向通过；AST 解析失败与 NUL/空 AST 均阻断 |
| 4 外部调用不继承 `auto_mode` | **PASS** | M-04 定向通过 |
| 5 审批前二次复核 | **PASS** | M-02 与 H-01 定向通过；事务内校验 Token/Scope/哈希/Guard |
| 6 并发锁与事务纪律 | **PASS** | `go test -race` 全量通过，M-06/M-08 及 F-03 并发回归通过 |
| 7 时间戳与错误处理一致 | **PASS** | Migration 014 使用 `INTEGER` UTC 毫秒；新增错误均 `%w` 包装并映射为稳定外部错误码；R3 审查无退化 |
| 8 Prompt 前缀缓存零退化 | **PASS** | 禁改路径相对 `v1.7.0` 零 diff；`internal/server/ai` 全量竞态测试通过 |

## 4. 干净提交上的门禁实跑证据

环境：Go `go1.27.5 windows/amd64`；Node `v24.15.0`；npm `11.12.1`。以下命令均在 `HEAD=9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7` 上执行。

### 4.1 定向安全门禁

```text
go test -race -count=1 -v -run '^(TestSecurity(M0[1-8]|H01|H02|F03|Bounds)|TestResultIsUndecidable|TestMigration014)' \
  ./internal/server/api ./internal/server/execbus ./internal/server/guard ./internal/server/store
```

结果：**exit 0，wall time 16.93s**。

- `internal/server/api`：M-01～M-08、H-01、H-02、H-02-R1、F-03 全部 PASS（包用时 9.909s）。
- `internal/server/execbus`：M-02/M-03/M-04/M-06/M-07/M-08、H-01、F-03（4 个子测试）、Bounds 全部 PASS（包用时 6.701s）。
- `internal/server/guard`：`TestResultIsUndecidable` PASS（包用时 1.111s）。
- `internal/server/store`：`TestMigration014_SessionNodeHistoryTriggersBackfillAndDeletePersistence` 的全部 3 个子测试 PASS（包用时 3.186s）。

### 4.2 全量 Go 竞态测试

```text
go test -race -count=1 ./...
```

结果：**首次执行 exit 0，wall time 92.57s**。**23 个有测试的包全部 `ok`**（另 `scripts`、`web` 为 `[no test files]`），无 `FAIL`、无数据竞争报告。

R3 曾记录未触及网络/时序包的随机调度超时；本轮干净提交上的首次全量执行未复现，因此不构成本轮阻断或新增回归证据，`-p 1` 补充复跑非必需。该历史稳定性观察项仍保留为非阻断提示，不改变代码面闭合与提交绑定结论。

### 4.3 零 CGO 构建

```text
CGO_ENABLED=0 go build ./cmd/server ./cmd/agent
```

结果：**exit 0，wall time 2.46s，无错误输出**。

### 4.4 前端测试与生产构建

先以独立临时目录运行 `npm test` 与 `npm run build`：

- `npm test`：**166 tests / 44 suites，166 pass、0 fail、0 skipped**，exit 0。
- `npm run build`（首次）：Vite 已转换 2007 modules，但 esbuild 删除 `%TEMP%` 下临时文件时出现 Windows `Access is denied`，构建退出 1；这是临时文件权限环境问题，非编译或测试失败。

按 R3 同法改用仓库忽略目录中的独立可写临时目录后重跑 `npm test && npm run build`：

```text
TEMP/TMP = D:\GitHub\APIS\web\node_modules\.audit-tmp-r4-9c001f8
cd web
npm test
npm run build
```

最终结果：

- `npm test`：**166 tests / 44 suites，166 pass、0 fail**，exit 0。
- `npm run build`：**exit 0**，`tsc --noEmit && vite build` 成功，2007 modules，5.65s，生成 `web/dist`；仅有既有的 chunk 超过 500 kB 的非阻断提示。

前端临时目录已在结束后清理，`web/node_modules`、`web/dist` 均为原有忽略目录，不改变受控源码/测试工作树。

## 5. 非阻断说明、签发边界与最终签署

1. **无剩余签发阻断项。** G-01、H-01、H-02 / H-02-R1、F-03 均已闭合；16 KiB / 1 KiB 精确边界、M-01～M-08 与八条硬不变量均通过。
2. **过程报告不入代码提交**属本轮既定治理安排：本次只新增本 R4 报告；R1～R3 过程报告保持 `??`，不视为生产源码/测试脏状态。R4 报告同样不进入被签发提交的树对象，签发绑定仍严格以 `9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7` 为准。
3. **空串/纯空白命令**入口 `400 INVALID_REQUEST`、0 派发且不落 `blocked` 审计行为既定设计，非安全缺陷。
4. **主机临时目录 esbuild 权限异常**及 R3 的历史时序测试抖动均仅作环境/稳定性观察项，不构成代码安全阻断；本轮已在可行临时目录与干净提交上取得最终绿色门禁结果。
5. **GO 仅对唯一提交有效**。审计人员未修改源码、测试或提交历史。任何后续对其源码/测试的修改，或更换 HEAD/树对象，均须重新签发。

**最终签发：APIS Phase 1（v1.8.0）安全验收 GO，绑定提交 `9c001f8781cae9a09d43aa3043f7cd2e45ee7ad7`。**
