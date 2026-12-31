# APIS v1.16.0 第三方独立增量复审与发版签发报告（R2）

> 审计执行：DSH 第三方独立安全与架构审计师（Zero-Trust 视角）  
> 复审日期：2026-12-31（Asia/Shanghai）  
> 复审对象：`HEAD = b37f52cb9e91c56811c771d4d36722912de56e0b`  
> 复审基线：R1 审计对象 `27d65a709d580920d1ef46ce9e1e187d29e21772`；历史基线 `v1.15.0`  
> 复审方式：严格只读；Git 基线/边界核验、R1 整改增量逐行审阅、回归测试核验、只读命令复核  
> 写入范围：仅新增本报告 `docs/audits/release-v1.16.0/security-audit-v1.16.0-r2.md`，未修改业务代码、测试、配置或依赖。

## 1. 最终签发结论

**结论：PASS（准予发版）**

- **签发绑定 Commit SHA：`b37f52cb9e91c56811c771d4d36722912de56e0b`**。
- 该提交为 `27d65a7..HEAD` 范围内唯一提交：`fix(notify,sessions,workbench): address v1.16.0 DSH audit findings (F-01, F-02, F-04, F-06)`。
- R1 的 4 项整改（F-01、F-02、F-04、F-06）均已按验收要点闭合，未发现新的 Critical / High / Medium 阻断项，亦未发现整改引入的并发、安全或逻辑回归。
- `27d65a7..HEAD` 的增量全部位于 R1 整改涉及的 notify、AI 标题、sessions API、store、前端工作台及对应测试与审计文档，未夹带范围外功能变更。
- 6 个核心冻结路径相对 `v1.15.0` 继续保持 **0 改动**；依赖文件未变更。
- 截至本次复审结束，`git tag --list v1.16.0` 为空。**F-05 需由发布负责人按第 2.5 节要求，在本报告签发的精确 SHA `b37f52cb9e91c56811c771d4d36722912de56e0b` 上打 `v1.16.0` 标签闭环**，不得先修改代码再补标签。

### 1.1 复审范围与总体判断

| 检查维度 | 结果 | 依据摘要 |
|---|---|---|
| 工作区干净 | 通过 | 复审开始、测试完成后两次 `git status --short` 均无输出 |
| HEAD 精确锁定 | 通过 | `b37f52cb9e91c56811c771d4d36722912de56e0b`；`git describe` 为 `v1.15.0-5-gb37f52c` |
| R1 整改增量范围 | 通过 | 16 个文件、+1337 / -32；仅 1 个整改提交 |
| 核心冻结路径 | 通过 | 指定 6 个路径自 `v1.15.0..HEAD` diff 为空 |
| R1 四项整改闭环 | 通过 | F-01 / F-02 / F-04 / F-06 均为 `CLOSED`，详见第 2 节 |
| Go 验证 | 通过 | 指定目标包、竞态测试、定向 auto-title `-race`、全仓库安全回归全部通过 |
| 前端验证 | 通过 | `tsc --noEmit` exit 0；363 tests / 93 suites 全通过、0 失败 |

## 2. R1 Findings 闭环状态表

| 编号 | 级别 | R2 状态 | 代码核验依据 | 测试核验依据 |
|---|---|---|---|---|
| **F-01** 恢复通知跳过渠道冷却窗口 | Medium | **CLOSED** | `internal/server/notify/dispatcher.go:645-654,742-748`：仅非 online 节点状态告警进入冷却判定并写入冷却键；恢复事件（`NewStatus == online`）同时跳过 `isDebounced` 与 `markDebounced`；原冷却键仍含 `newStatus`，未改变离线键语义 | `TestF01_RecoveryNotificationBypassesChannelDebounce`（`offline_grace_test.go:293`）：两轮 offline/online，第二轮恢复落在首轮恢复冷却窗内，断言 4 条成功、0 条 suppressed，并验证恢复后紧接着的第二轮离线未被反向抑制 |
| **F-02** 显式 AI 重命名的标题+来源乐观锁与前端防回退 | Low | **CLOSED** | `sqlite_repos.go:964-1011`：`UPDATE ... WHERE id = ? AND title = ? AND title_source = ?`，不锁 `updated_at`；0 行时查询存在性，区分 `ErrNotFound` / `ErrConflict`。`title.go:1084-1087,1154-1161` 快照标题与来源，冲突直接返回且不执行 SSE；`sessions.go:855-856` 映射 409。前端 `sessionTitle.ts:49-63` 仅忽略 `force:true` 且时间戳严格早于本地的事件；`SessionSidebar.tsx:180-194,530-532,569-572,673-681` 在 Loading 态退出编辑、拦截双击与行内重命名并禁用按钮 | `sqlite_test.go:1591+` 覆盖 title/source 失配冲突、匹配成功、缺失 ID；`ai/title_test.go:1859` 与 `api/session_title_api_test.go:668` 覆盖并发人工重命名 409、人工标题保留、无过期 SSE、仅 `updated_at` 刷新仍 200；`sessionTitle.test.ts:324` 覆盖严格陈旧 force 被忽略；`batch2SessionUI.test.tsx:77` 覆盖 Loading 态行内重命名按钮禁用 |
| **F-04** 满队列丢弃离线告警按同代际回滚 `alertedOffline` | Low | **CLOSED** | `offline_grace.go:64-90` 锁内占位并返回代际；`dispatcher.go:411-424` 与 `offline_grace.go:238-265` 仅在锁外 `Emit` 返回 false 后回滚；`offline_grace.go:204-221` 仅当 `st.gen == gen` 时清除 `alertedOffline`，无 pending 时删除空条目。未改变「锁内占位 + 锁外 Emit」模型，没有新增跨组件锁序 | `TestF04_FullQueueOfflineDropRollsBackAlertedOfflinePreventsOrphanRecovery`（`offline_grace_test.go:465`）以容量 1 的满队列分别覆盖 `grace == 0` 与 `grace > 0`；断言离线入队失败/定时器路径回滚后，随后 online 不再发出孤立恢复告警；`go test -count=1 -race ./internal/server/notify/...` 通过 |
| **F-06** `auto-title` ServiceToken 403 与 Cookie CSRF 回归测试 | Info | **CLOSED** | `internal/server/api/session_title_api_test.go:906` 构造真实 Server Handler；通过 Admin API 创建有效 `apis_st_` ServiceToken（断言前缀）；用真实 Bearer JWT 登录取得 `apis_token` Cookie | 同测试三个子用例（`:1019-1086`）：有效 ServiceToken → 403 且 0 次 LLM；跨源 `Origin` Cookie POST → 403 且 0 次 LLM；缺失 Origin/Referer/Sec-Fetch-Site 安全头 Cookie POST → 403 且 0 次 LLM |

### 2.1 F-01（Medium）核验结论：CLOSED

- 代码在 `deliverToChannel` 入口构造 `isNodeStatusDebounceCandidate`，条件明确排除 `NewStatus == online` 的恢复事件；随后冷却查询与成功后的冷却写入均只对该候选生效。
- 离线/中继丢失事件仍沿用原 `(channelID, nodeID, newStatus)` 冷却键；恢复通知既不读、也不写冷却表，因此不会占用或清除离线冷却键，不存在「刚发恢复告警反而抑制紧跟的真实离线告警」的反向误抑制。
- 回归测试以 `DebounceSec=300` 驱动真实 dispatcher 与 Webhook 接收端，按 `t=0s offline → t=60s online → t=305s offline → t=315s online` 执行；修复前第二条恢复会被首条恢复写入的 online 冷却键抑制，当前实现与测试均验证其直接送达。
- 该测试还断言第二轮离线（距首轮恢复仅 245 秒）成功送达，能够同时证明恢复事件未污染离线冷却键。

### 2.2 F-02（Low）核验结论：CLOSED

- **仓储层**：`ForceUpdateAutoTitle` 使用参数化条件 UPDATE，条件为 `id = ? AND title = ? AND title_source = ?`，不比较 `updated_at`；因此消息追加、节点绑定变化等仅刷新 `updated_at` 的活动不会误触冲突。
- **错误区分**：0 行更新后以独立存在性查询区分「会话已删除」与「标题/来源已变化」，分别返回 `ErrNotFound` 与 `ErrConflict`；AI 层将冲突包装为 `ErrAutoTitleConflict`，API 层在 `sessions.go:855-856` 返回 `409 Conflict`。
- **不覆盖人工标题**：冲突分支在 `ForceUpdateAutoTitle` 返回错误后立即 return，不执行后续 `markTitleDone`、SSE 发布或成功响应；新增 AI 包与 API 端到端测试均断言人工标题和 `title_source=manual` 保留、过期的 `session_title_updated` 未广播。
- **不误伤正常刷新**：AI 包与 API 测试均在 LLM 阻塞期间仅调用 `TouchUpdatedAt` 推进 `updated_at`，断言 auto-title 仍返回成功并产生 1 次 forced SSE；数据库层测试也覆盖 title/source 同时匹配时更新成功。
- **前端时间戳保护**：`applySessionTitleUpdate` 对 `force:true` 取 `updated_at`（缺省回退 `timestamp`），仅在双方时间戳均可解析且 `incomingMs < currentMs` 时忽略事件；相等或更新则允许应用，符合「仅忽略严格早于本地时间的陈旧事件」。非 force 分支保留原有来源优先级保护。
- **侧边栏 Loading 防护**：`isAutoTitling` 为真时禁用铅笔重命名按钮、在点击处理与双击处理中显式早退，并通过 effect 在 AI 开始生成时退出正在进行的行内编辑；非 Loading 态仍可正常重命名。
- **测试覆盖**：数据库测试覆盖 title 失配、source 失配、匹配成功、缺失 ID；AI 层覆盖冲突无覆盖/无 SSE 与 `updated_at` 容忍；API 层覆盖真实 PATCH 并发 409 及仅刷新时间戳仍 200；前端覆盖严格陈旧 force 忽略与 Loading 态重命名按钮禁用。

### 2.3 F-04（Low）核验结论：CLOSED

- 保持既有并发模型：`offlineGraceDebouncer.mu` 仅保护状态与 timer；占位/提交/回滚均在短临界区内完成，`Emit` 与队列锁 `Dispatcher.stateMu` 始终在锁外执行，未形成跨组件锁嵌套，未引入锁序反转。
- `recordImmediateOffline` 与 `commitExpiredOffline` 现在返回代际 token；两处 `enqueueNodeStatusAlert` 返回 false 后均调用 `rollbackFailedOfflineEnqueue(nodeID, gen)`。
- 回滚仅在当前状态存在且 `st.gen == gen` 时清零 `alertedOffline`；若期间已发生新一代事件，则不会错误回滚新一代状态；无 pending 时删除空 map 条目，避免状态泄漏。
- 满队列单测通过容量 1 的工作队列构造确定性饱和场景，分别覆盖 `grace == 0`（立即离线路径）与 `grace > 0`（定时器到期路径）；断言队列排空后再次收到 online 时不会产生恢复告警，并检查节点告警捕获列表为 0。
- 指定 `-race` 测试通过，无数据竞争报告。

### 2.4 F-06（Info）核验结论：CLOSED

- 测试使用真实 `Server.Handler()`，而非直接调用处理器，能够实际经过统一认证中间件与 CSRF 中间件。
- 通过管理 API 创建有效、绑定节点范围的 `apis_st_` ServiceToken，断言响应为 201 且原始 token 前缀正确；用它调用 `POST /api/v1/sessions/{id}/auto-title`，断言 `403 Forbidden`，并断言 mock LLM 调用计数为 0。
- 以真实登录返回的 `apis_token` Cookie 发起跨源 `Origin: https://evil.example` 的 POST，以及不带 Origin/Referer/Sec-Fetch-Site 安全头的 POST，均断言 `403 Forbidden` 且 0 次 LLM 调用。
- 测试对错误响应体中的 ServiceToken 禁止错误码做额外核验，且会话预置真实对话内容，确保鉴权若被绕过会实际触达 LLM，用例具备回归检出能力。

### 2.5 F-05（Info）标签闭环安排

- R1 的 F-05 为「尚无 `v1.16.0` 标签」，不是代码缺陷；本次审计开始与结束时 `git tag --list v1.16.0` 均无输出，`HEAD` 的 `git describe` 为 `v1.15.0-5-gb37f52c`。
- 本次签发对代码提交 `b37f52cb9e91c56811c771d4d36722912de56e0b` 给出 PASS。发布负责人必须在**该精确 SHA** 上打 `v1.16.0` 标签（建议附注标签），并复核 `git rev-parse v1.16.0^{}` 等于该 SHA，以闭环 F-05。
- 在打标签前不得再向代码提交中夹带任何变更；若后续必须修改代码，则本次签发失效，需对新的精确 SHA 重新执行回归验证并再次签发。

## 3. 增量风险与冻结边界复核

### 3.1 R1 整改增量范围

`git diff --stat 27d65a7..HEAD` 结果：

```text
 .../release-v1.16.0/security-audit-v1.16.0.md      | 179 +++++++++
 internal/server/ai/title.go                        |  10 +-
 internal/server/ai/title_test.go                   | 159 ++++++++
 internal/server/ai/types.go                        |   1 +
 internal/server/api/session_title_api_test.go      | 421 +++++++++++++++++++++
 internal/server/api/sessions.go                    |   2 +
 internal/server/notify/dispatcher.go               |  21 +-
 internal/server/notify/offline_grace.go            |  46 ++-
 internal/server/notify/offline_grace_test.go       | 342 +++++++++++++++++
 internal/server/store/repository.go                |   2 +-
 internal/server/store/sqlite_repos.go              |  40 +-
 internal/server/store/sqlite_test.go               |  53 +++
 .../pages/workbench/components/SessionSidebar.tsx  |  30 +-
 .../workbench/components/batch2SessionUI.test.tsx  |  10 +
 web/src/pages/workbench/sessionTitle.test.ts       |  36 ++
 web/src/pages/workbench/sessionTitle.ts            |  17 +-
 16 files changed, 1337 insertions(+), 32 deletions(-)
```

- 增量共 1 个提交 `b37f52c`，16 个变更路径全部属于 R1 四项 finding 的生产修复、回归测试或 R1 审计报告本身；未发现范围外功能、依赖、构建配置或发布脚本变更。
- 未修改 `go.mod`、`go.sum`、`web/package.json`、lockfile 或任何依赖文件。
- 新增的 `ErrAutoTitleConflict` 仅位于 AI 领域错误变量，未改动协议 DTO、消息信封、错误码常量或 Server ↔ Agent 协议定义。
- 并发方面：标题乐观锁仅依赖 SQLite 条件 UPDATE，无新增共享内存锁；离线宽限期继续采用短锁保护状态、锁外入队，回滚只使用代际比较；前端仅增加状态判断与按钮禁用，未引入异步竞态写入。
- 安全方面：标题冲突路径不广播 SSE、不覆盖人工标题；ServiceToken 403 与 CSRF 防护由既有统一中间件继续保证且新增端到端断言；恢复通知绕过渠道冷却不放宽任何鉴权或网络边界。
- 综合判断：`27d65a7..HEAD` **未引入新的安全、并发或逻辑风险**。

### 3.2 核心冻结路径复核

执行：

```text
git diff --name-only v1.15.0..HEAD -- cmd/agent internal/agent internal/protocol internal/guard internal/server/guard internal/server/hub/hub.go
```

结果：**无输出（0 改动）**。

| 核心冻结路径 | 相对 v1.15.0 改动 |
|---|---|
| `cmd/agent/` | 0 |
| `internal/agent/` | 0 |
| `internal/protocol/` | 0 |
| `internal/guard/` | 0 |
| `internal/server/guard/` | 0 |
| `internal/server/hub/hub.go` | 0 |

### 3.3 基线完整性

| 检查 | 结果 |
|---|---|
| 复审开始 `git status --short` | 无输出，工作区干净 |
| 复审开始 `git rev-parse HEAD` | `b37f52cb9e91c56811c771d4d36722912de56e0b` |
| 全部验证完成后 `git status --short` | 仍无输出 |
| 全部验证完成后 `git rev-parse HEAD` | 仍为 `b37f52cb9e91c56811c771d4d36722912de56e0b` |
| `git tag --list v1.16.0` | 无输出（标签尚未创建，F-05 待闭环） |

## 4. 只读验证命令执行结果

以下命令均在本报告写入前、对 `HEAD = b37f52cb9e91c56811c771d4d36722912de56e0b` 的干净工作区执行；未修改任何代码、测试、配置或依赖。

### 4.1 Git 只读核验

| 命令 | 退出码 | 结果 |
|---|---:|---|
| `git status --short` | 0 | 无输出；复审前后均干净 |
| `git diff --stat 27d65a7..HEAD` | 0 | 16 files changed, 1337 insertions(+), 32 deletions(-) |
| `git diff --name-only v1.15.0..HEAD -- cmd/agent internal/agent internal/protocol internal/guard internal/server/guard internal/server/hub/hub.go` | 0 | 无输出；6 个核心冻结路径 0 改动 |
| `git rev-parse HEAD` | 0 | `b37f52cb9e91c56811c771d4d36722912de56e0b` |
| `git tag --list v1.16.0` | 0 | 无输出 |

### 4.2 Go 测试

| 命令 | 退出码 | 结果 |
|---|---:|---|
| `go test -count=1 ./internal/server/store ./internal/server/notify ./internal/server/ai ./internal/server/api ./internal/server/cron` | 0 | 5 个包全部 `ok`：store 10.948s、notify 11.627s、ai 21.605s、api 40.196s、cron 11.453s |
| `go test -count=1 -race ./internal/server/notify/...` | 0 | `ok github.com/OOKAMISAMA/APIS/internal/server/notify 34.055s`；无竞态报告 |
| `go test -count=1 -race -run "TestGenerateSessionTitle|TestSessionAutoTitle" ./internal/server/ai ./internal/server/api` | 0 | ai `ok` 5.727s、api `ok` 7.988s；无竞态报告 |
| `go test -count=1 -run TestSecurityRegression ./...` | 0 | 全仓库相关包全部 `ok`（含 cmd/agent、cmd/server、agent/client、agent/executor、agent/updater、server/api、server/hub、server/ai、server/notify、server/store、server/triage、server/releases 等）；无测试的包显示 `[no tests to run]` 或 `[no test files]`，非失败 |

补充说明：`TestSecurityRegression` 输出中 `internal/agent/relay`、`internal/guard/l3`、`internal/protocol`、`internal/server/guard` 等包为 `[no tests to run]`，这是 `-run` 过滤后的正常结果，不是测试失败；这些包均正常编译并通过测试命令返回。

### 4.3 前端测试与类型检查

| 命令 | 退出码 | 结果 |
|---|---:|---|
| `npm --prefix web run typecheck` | 0 | `tsc --noEmit` 通过，无 TypeScript 错误 |
| `npm --prefix web test` | 0 | `tests 363`、`suites 93`、`pass 363`、`fail 0`、`cancelled 0`、`skipped 0`、`todo 0`；仅有既有 React SSR `useLayoutEffect` 警告，无测试失败 |

## 5. 签发意见与后续动作

1. **准予在 `b37f52cb9e91c56811c771d4d36722912de56e0b` 上发布 v1.16.0**。该精确 SHA 已通过本次全部代码核验与回归验证。
2. 发布负责人应在该精确 SHA 上创建 `v1.16.0` 标签并核验标签解引用 SHA，以闭环 F-05（Info）。
3. 标签闭环后应保留本报告作为 R2 签发记录；若标签前需要任何额外代码提交，本签发结论不自动延续，须对新 SHA 重新验证并重新签发。
4. 本次复审未发现需要退回整改的 Critical / High / Medium 问题，最终结论为 **PASS**。
