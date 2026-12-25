# APIS Phase 2B（v1.9.0）二轮红队复审与签发裁决

| 项目 | 结论 |
| --- | --- |
| 审计日期 | 2026-12-25 |
| 仓库 `HEAD` | `b0b0385aa35ecadce9ec7cdb9488bfd4b52f0df0`（`main`，无 v1.9.0 tag） |
| 审计对象 | 当前未提交 Phase 2B 整改工作树（28 个已跟踪文件修改 + 整改新增测试） |
| 首轮报告 | `docs/security-audit-phase2b-v1.9.0.md` |
| 终审结论 | **BLOCK — 不可签发 v1.9.0** |
| 严重/高危/中危/低危（残留） | Critical 0 / High 1（H-02 未闭）/ Medium 0 新增 / Low 3（L-04、L-05、L-08 未完全闭） |

> 基线说明：本次要求的 `security-audit-phase2b-v1.9.0_2.md` 审计前并不存在，故以仓库内唯一首轮报告和当前整改工作树为对照，并生成本二轮报告。工作树整改尚未提交，`HEAD` 本身仍是首轮已裁定 BLOCK 的 `b0b0385`；严格按字面 HEAD 审计同样为 **BLOCK**。即使按整改后的工作树评价，仍有阻断项。

本次审计未修改任何业务源码或已跟踪文件。对抗探针只写入 WSL2 ext4 临时副本，未写回仓库；仓库中仅新增本报告。

---

## 1. 终审裁决

**BLOCK。不得签发 v1.9.0，也不得将当前工作树标记为签发候选。**

阻断依据：

1. **H-02 未闭（High，沿用首轮）**：取消顺序表面已改为 `FenceNode → CancelByNode → RevokeNode → DB Delete`，但 `CancelByNode` 仅代表 Hub 把 `EXEC_CANCEL` 放入异步发送队列，不保证发出；且 `nodes.go` 丢弃其返回错误，继续撤销连接并删除节点、返回 HTTP 200。临时探针注入 `CancelCommand` 失败后实际得到 `HTTP 200 {"id":"node_h02_failcancel","ok":true}`。此外，`POST /api/v1/nodes/{id}/revoke` 仍完全绕过 triage fence/取消。
2. **L-08 仍有残留（Low）**：当 provider 级配置了 `thinking_level=low` 或 `thinking_budget` 时，清空请求字段会让 Gemini driver 回退到 provider 配置。临时探针实际序列化得到 `maxOutputTokens:128, thinkingBudget:2048` 和 `maxOutputTokens:64, thinkingBudget:2048`，未达到“防止回退 2048”。
3. 工作树整改未提交为新的 `HEAD`，没有可签发的 v1.9.0 提交或 tag。即使只看代码，H-02 与 L-08 也不满足签发条件。

未发现本轮整改新引入的 Critical/High/Medium 缺陷；H-02 是首轮高危未真正关闭，不是新发现的新类型。Low 残留见 L-04/L-05 备注。

---

## 2. 14 项逐项闭合矩阵

| 项 | 判定 | 关键事实与证据 |
| --- | --- | --- |
| **H-01** | **CLOSED** | Web 子代理、外部 token 两条新派发路径均能在节点移除/Token 吊销后阻断入队，`dispatch_count == 0` 的回归通过；`fenceMu` 内无 Hub/DB I/O。已完成的在途取消保障仍受 H-02 的“未确认送达”问题影响，单列 H-02。 |
| **H-02** | **OPEN（High）** | 顺序虽正确但只是“入队成功”；节点删除继续忽略 `CancelByNode` 错误并返回 200；WSS 异步 `sendCh`/长轮询队列在 `RevokeNode` 的 `CloseNow`/`pollQueue=nil` 前没有 drain/ack；另外 `/nodes/{id}/revoke` 旁路未接入 fence/cancel。详见 §3.1。 |
| **M-01** | **CLOSED** | `activeRuns` 在 `CreateRun` 之前预登记，`executeRun` 首轮前复核 `parentCancelCtx`；回归测试在 `CreateRun` 钩子内并发 `CancelRun`，最终 `llm_calls=0`、`dispatch_count=0`、槽位全零，`-race` 通过。 |
| **M-02** | **CLOSED** | `TryAcquire` 后立即安装统一 `defer/recover`，`OnRunStarted` panic 后槽位与 `activeRuns` 清零、DB 状态为 `failed/internal_panic`；回归通过。 |
| **M-03** | **CLOSED** | `HandoffRun` 同一 `WithTx` 内完成状态校验、有效会话复核、创建/绑定/消息/指针回写；5 并发仅 1 个会话，删除后下一次可重建新会话，`-race` 通过。 |
| **M-04** | **CLOSED** | 受限路径相对 v1.8.5 仅有特批单测 `internal/agent/executor/process_linux_test.go`；`internal/agent` 非测试生产代码零改动。WSL2 ext4 全量 `go test -race -count=1 ./...` 退出 0（25 个测试包 ok、2 个无测试包）；相关竞态测试再 `-count=50` 退出 0（45.748s），未复现原偶发 `ECHILD`。 |
| **L-01** | **CLOSED** | `CreateRunWithIdempotencyWindow` 在插入同事务内只清空 `status != 'running' AND created_at < now-10m` 的旧 key，原行其余字段与状态保留；引擎过期判断一致；Migration 16 工作树无改动，10 分钟回放/冲突/复用回归通过。 |
| **L-02** | **CLOSED** | 设计文档 §5.1、§11.2、§11.6 已统一说明 `RotateSessionAffinity` 保持轻量原语义：只 bump `affinity_epoch`（另清 breaker），不重建系统快照/元数据、不改变 `SubagentToolEnabled`；与现行代码及既有单测一致。 |
| **L-03** | **CLOSED（含非阻断观察）** | `ExternalExecutions().List` 已统一 `created_at DESC, id DESC`；三表 `origin=all` 在单次只读快照 `WithReadTx` 内查询，三个仓储读取都走该事务的 `queryer`，offset/need 语义一致、无同毫秒截断。**观察**：SQLite 池设 `MaxOpenConns(1)`，该读事务会持有唯一连接至整个归并结束，期间并发 DB 读写排队；属结构性单连接争用，不造成漏行/越权，建议后续评估，不据此提升为 Medium。 |
| **L-04** | **OPEN（Low，部分闭合）** | `accepted` 判定、终态锁定、100 条终态淘汰、缺失 `session_id` 拒绝均已实现并通过单测。但 `handleCancelRun` 在 `await api.triages.cancel(oldID)` 后仍无条件 `loadDetail(oldID)`；若 A 取消请求未返回时关闭并打开 B，旧回调会启动一个递增后的“最新”请求，覆盖 B 的 detail 并清错 loading。守卫只解决普通 `loadDetail` 切换，未绑定当前 `triageId`。另 `tool_name` 仍只在“存在时”校验，缺失仍被接受。 |
| **L-05** | **OPEN（Low，部分闭合）** | 步骤命令池已改为独立 `overflow-x-auto`（`SubagentRunCard.tsx`）；主要复制/刷新/证据/步骤按钮已加移动端 44px，终端容量上限已加。但 `SubagentRunCard.tsx` 约 572–578 行的“重试”按钮仍无 44px `min-h`，移动端触控面积仍偏小；其余核心审批按钮不受影响。 |
| **L-06** | **CLOSED** | `Makefile:42` 新增 `build-server-embed`，使用 `CGO_ENABLED=0 go build -tags embed_web`；WSL 副本实际执行退出 0；Windows 指定命令退出 0。 |
| **L-07** | **CLOSED** | 新的 `createSessionListFetchCoordinator.finish` 对最新序号（含 silent SSE resync）统一复位两种 loading；被替代旧请求的 `finish` 不会清掉新用户请求 loading；3 个单测及全量前端测试通过。 |
| **L-08** | **OPEN（Low，部分闭合）** | 只在 provider 配置为空时能省略 `thinkingConfig`；当 provider 有 `thinking_level=low` 或 `thinking_budget` 时，清空后的请求触发 `geminiBuildThinkingConfig` 的 cfg 回退。实测 JSON 仍发送 `thinkingBudget:2048` 覆盖 `maxOutputTokens:64/128`。详见 §3.2。 |

---

## 3. 阻断项与残留的低危对抗证据

### 3.1 H-02：取消“入队成功”被误当成“真实送达”，且错误仍被吞

**顺序本身**

`internal/server/api/nodes.go` 446–507 的删除顺序已经是 `FenceNode → CancelByNode → hub.RevokeNode → MutateGlobalNodeDeleteScope + DB Delete`；`service_tokens.go` 306–332 是 `FenceToken → DB Revoke → CancelByToken`。`engine.go` 255–372 的 `acquireFence` 在等待 `inFlight` 时释放 `fenceMu`，`beginDispatch` 只做短临界区 map 操作；`CancelByNode` / `CancelBySessionNode` 在复制任务目标后已释放 `e.mu` 再做 I/O。未发现 fence 路径内持锁等待 I/O 或死锁。

**阻断残留 A：错误被静默丢弃**

- `handleDeleteNode` 第 457 行 `_, _ = s.triageEngine.CancelByNode(...)` 丢弃 `delivered` 与 `err`，之后仍调用 `RevokeNode`、删除 DB 并返回 `200/ok:true`。
- `handleRemoveSessionNode` 第 1169 行、`handleReplaceSessionNodes` 第 948 行同样忽略 `CancelBySessionNode` 错误。
- `CancelByToken` 只返回匹配到的 run 数，投递错误只写日志；`handleRevokeServiceToken` 仍返回 200 并将“信号数”作为 `canceled_triage_runs`，不能证明远端已取消。
- 临时 WSL 探针（仅临时副本）让 `CancelCommand` 返回注入错误，DELETE 删除活动 triage 节点后得到：`HTTP 200 {"id":"node_h02_failcancel","ok":true}`，`cancel_calls=1`。即错误未影响响应和删除提交。

**阻断残留 B：即便 `CancelCommand` 返回 nil，也不等于 EXEC_CANCEL 已送达**

- `hub.CancelCommand` 在 `dispatch.go:178–183` 只调用 `enqueueOutboundLocked` 后返回 nil。
- WSS 下 `wsSession.enqueue`（`ws.go:41–55`）只是把 envelope 放入 buffered `sendCh`；实际写 socket 在异步 `wsWriteLoop`（`ws.go:307–327`）。
- `RevokeNode`（`hub.go:372–420`）立刻设置 `revoked`、清空连接并调用 `oldConn.close`；`wsSession.close`（`ws.go:32–38`）关闭 `done` 并 `CloseNow()`。写 pump 与删除之间没有排空、flush 或确认机制，`sendCh` 中刚入队的 `EXEC_CANCEL` 可能在写出前被丢弃。
- Long-poll 更直接：`CancelCommand` 追加到 `sess.pollQueue`，随后 `RevokeNode` 的 `sess.pollQueue = nil` 会丢弃它。
- 因此 `CancelByNode` 的 `delivered` 实际只是“成功放入内存队列”的数量，不是实际发送成功。`TestSecurityRegression_H02_*` 使用 fake dispatcher 只验证调用次序和 `CancelCount()`，不覆盖真实 Hub 写入/撤销竞态。
- 另存在未覆盖的同类旁路：`POST /api/v1/nodes/{id}/revoke` 的 `RegistrationService.RevokeNode`（`register.go:517–541`）只改 secretHash 并 `RevokeNode` 踢连接，没有 triage `FenceNode` / `CancelByNode`；也不会在断开前取消在途任务。

**判定**：H-02 **OPEN / High**。需让取消在撤销连接前有真实的发送完成/确认路径（或同步 drain），API 不再丢弃投递错误；同时把注册域 revoke 旁路统一纳入取消屏障。

### 3.2 L-08：清空请求参数触发 provider 级配置回退

临时 WSL 探针直接调用真实 `geminiBuildRequest` 生成实际 JSON。`resolveAutoTitleRequestParams` 在 `maxTokens <= 128` 时返回的请求级 `ThinkingLevel=""`、`ThinkingBudget=0`，但 `geminiBuildThinkingConfig`（`gemini_generate.go:532–590`）在请求字段为空时回退到 `cfg.ThinkingLevel` / `cfg.ThinkingBudget`（由 `ProviderExtraConfig` 构建）。实测：

```text
cfg=thinking_level:low, maxOutputTokens:128
=> {"generationConfig":{"maxOutputTokens":128,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":2048}}}

cfg=thinking_level:low, maxOutputTokens:64
=> {"generationConfig":{"maxOutputTokens":64,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":2048}}}

cfg=thinking_budget:128, maxOutputTokens:64
=> {"generationConfig":{"maxOutputTokens":64,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":128}}}
```

当 provider 无 thinking 配置时，实测确实只发送 `{"maxOutputTokens":128}`，但这不是所有配置的保证。L-08 **OPEN（Low）**。

### 3.3 L-04 的残余交叠

`TriageRunDrawer.tsx` 126–166 的 `loadDetail` 用 `createLatestRequestGuard` 控制 stale response 已成立，普通 A→B 切换能被丢弃。但 `handleCancelRun` 195–215 在 await 后重新调用 `loadDetail(triageId)`，没有核对当前 prop 是否仍为该 `triageId`；父组件 `AuditPage.tsx:1204–1212` 始终挂载 drawer、只改 `triageId`。因此 A 的取消返回可与重新打开 B 交错，旧回调会发起新的最新请求并把 detail 覆盖为 A，属于同类的低危异步覆盖残留。另 controller 对缺失 `tool_name` 仍接受（`if evtToolName && ...`），只拒绝了存在但错误的 tool_name。

### 3.4 L-05 的残余热区

长命令独立滚动与主要按钮已满足移动端要求；但 `SubagentRunCard.tsx` 的“重试”按钮（约 572–578 行）仍是 `className="shrink-0 font-medium underline"`，没有 `min-h-[44px]`。非命令审批按钮，故只记 Low，不构成新 Medium。

---

## 4. 已核验通过项的关键证据

- **H-01 屏障**：`Orchestrator.makeSubagentDispatchGate`（`orchestrator.go:1641–1682`）持 per-session `scopeMu.RLock` 跨越 `isNodeInSessionScope` 与 `innerDispatch`，和 `MutateSessionScopeDynamic` / `MutateGlobalNodeDeleteScope` 的写锁互斥；`subagent_tool.go:491–566` 已将 gate 传入每次工具执行。外部路径 `innerDispatch` 在 `beginDispatch` 的 `inFlight` 内再次调用实时 token/node `ScopeChecker`。`FenceNode/FenceToken` 的 fencing 覆盖已放行入队的微秒窗口；新请求不会再进入 `DispatchCommand`。无锁内 I/O 指 `fenceMu`：`acquireFence` 等待时已解锁，`beginDispatch`/`endDispatch` 只做 map 操作。`scopeMu.RLock` 跨越最终复核与 Hub 入队是设计所需的屏障（并非在 `fenceMu` 内 I/O）。
- **M-01**：`engine.go:826–857` 在 `CreateRunWithIdempotencyWindow`（890 行）前把带 `cancel`/`doneCh` 的 active 放入 `activeRuns`；`CancelRun` 1080–1116 能立即取消并等待；`executeRun` 1476–1501 首轮前复核。`TestSecurityRegression_M01_CancelDuringCreateRunZeroLLMZeroDispatch` 在全量 `-race` 下通过。
- **M-02**：`TryAcquire` 后（750）创建统一 defer（770–800），recover 将已建行 FinishRun(failed/internal_panic)，未 handedOff 时移除 active、关闭 doneCh、释放槽位；`TestSecurityRegression_M02_OnRunStartedPanicReleasesSlotAndFailsRun` 通过。
- **M-03**：`sqlite_triage.go:562–817` 的 HandoffRun 在单一 `WithTx` 内查 run 状态、校验复用 session、取节点/证据、插 session/session_nodes/messages、更新 handoff 指针；`TestSecurityRegression_M03_ConcurrentHandoffAtomicSingleSessionAndRecreate` 通过。
- **L-01**：`sqlite_triage.go:195–267` 同事务先清理超窗旧 key 再插新行；`lookupIdempotentReplay` 626–631 同口径过期判定；旧行仍可由 ID 读取，除 `idempotency_key` 清空外字段保留。`git diff HEAD -- migrations.go` 为空。
- **L-02**：`docs/design-phase2b-subagent-triage.md` 199、349、392 行已与 `RotateSessionAffinity`（`orchestrator.go:3035–3075`，仅 bump epoch/清 breaker）一致；未改代码。
- **L-03**：`audit.go:186–255` 仅对 `origin=all` 在外层开启一个 `WithReadTx`；`CommandExecutions.ListAudit`（`sqlite_repos.go:1680`）、`Triage.ListExecutionsForAudit`（`sqlite_triage.go:1041`）、`ExternalExecutions.List`（`sqlite_repos.go:3479`）均走 `queryer(ctx)`。`listExternalExecutionsForAudit`（`audit.go:291–330`）在一致快照内 offset 取 `need` 行，顺序与内存归并相同。无旧 1000 tie 截断。单连接约束见矩阵备注。
- **L-06**：`Makefile:42` 目标已实测，输出 `/tmp/apis-audit-make-server` 成功。Windows `CGO_ENABLED=0` 服务端（含 embed）与 Agent 构建也退出 0。
- **L-07**：`sessionListFetch.ts:86–95` 对当前序号统一 emit 复位，`useWorkbenchController.ts` 的 `fetchSessionsPage` 在 `finally` 调 `finish`；3 个新单测通过整个 207 项前端测试。

---

## 5. 双端门禁实测

| 门禁 | 结果 |
| --- | --- |
| `cd web && npm test` | **exit 0**；207 tests / 207 pass / 0 fail；54 suites |
| `cd web && npm run build` | **exit 0**；2019 modules；`index-Dce1NI6y.css`、`index-Dux5TLZX.js` |
| WSL2 Arch、ext4 临时副本 `go test -race -count=1 ./...` | **exit 0**；25 个测试包 `ok`，2 个无测试包；无 `FAIL` / `DATA RACE` |
| WSL2 竞态复测（B4 + waitExit fallback，`-count=50 -race`） | **exit 0**；45.748s |
| Windows `CGO_ENABLED=0 go build -tags embed_web ./cmd/server` | **exit 0**；27,476,480 字节 |
| Windows `CGO_ENABLED=0 go build ./cmd/agent` | **exit 0**；13,298,176 字节 |
| WSL `make build-server-embed` | **exit 0**（Makefile 目标实际可执行） |
| 嵌入 FS vs `web/dist` | `EMBED_FILES=3 DISK_FILES=3 MISMATCH=0 EXACT_MATCH=true` |
| `git diff --name-only v1.8.5...HEAD -- <禁改路径>` | **空**（HEAD 仍首轮版本） |
| `git diff --name-only v1.8.5 -- <禁改路径>`（含工作树） | 仅 `internal/agent/executor/process_linux_test.go` |
| `internal/agent` 非测试生产代码相对 v1.8.5 | **空** |
| `git diff HEAD -- internal/server/store/migrations.go` | **空**，Migration 16 未改 |
| 仓库业务文件 | 未修改；仅新增本报告；临时验证文件均在 WSL ext4 临时副本或 Windows TEMP |

产物哈希（npm build 后 `web/dist`）：

```text
0A402321E5A6CDE58BDD924E3DFFC884C0699BD4FD3C00EF7BF862D6872034C6  web/dist/index.html
556E66FDDE3F4E271ABD67B8FF5763A559BA4C71CFB37FE127AFE9D1172958A8  web/dist/assets/index-Dce1NI6y.css
66319D72A2E6CF13D3D80C9CE1D0388E90F58FACD65FC0F73DB0E6A57FE0828A  web/dist/assets/index-Dux5TLZX.js
```

---

## 6. 签发判断

- 初轮 4 个阻断项中，H-01、M-01、M-02 已实质性关闭，H-02 仍有 High 级“未确认送达/静默吞错/旁路未接入”缺口。
- 未发现本轮整改新引入的 High/Critical/Medium 缺陷。
- 低危项 L-04、L-05、L-08 仍有非阻断残留；L-08 的 provider 配置回退与其余项均不足以单独解释放行，但在 H-02 已阻断的前提下应一并修正。
- 当前 `HEAD` 没有更新、没有 v1.9.0 tag；工作树整改也未提交为可审计的签发提交。

**最终裁决：BLOCK。在修复 H-02 的取消送达/错误处理并冻结为新的可审计提交（建议同时修 L-04/L-05/L-08）前，不得签发 v1.9.0。**
