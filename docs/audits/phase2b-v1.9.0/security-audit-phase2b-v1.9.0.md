# APIS Phase 2B（v1.9.0）发版前红队审计与合规终审报告

| 项目 | 内容 |
| --- | --- |
| 审计日期 | 2026-12-24 |
| 审查对象 | `HEAD = b0b0385aa35ecadce9ec7cdb9488bfd4b52f0df0` |
| 对比基线 | `v1.8.5 = f6d1c915f18c2cd6d77a6dc2729ad8db3890e228` |
| 变更规模 | 70 个文件，+18,812 / -278 |
| 增量复核提交 | `b0b0385`（6 个文件，+906 / -113）；已并入本次 v1.9.0 审计 |
| 首轮审计快照 | `0f3ada5`（红队探针与首轮门禁在该快照执行） |
| 仓库版本状态 | 尚无 `v1.9.0` tag，按 `HEAD b0b0385` 审计 |
| 审计角色 | 独立安全审计员、系统架构师 |
| 审计性质 | 只读代码审计、红队对抗分析、Windows/WSL2 实测、构建与前端门禁复核 |
| 最终结论 | **BLOCK：不可签发 v1.9.0，须先整改并复审** |

审计依据：[Phase 2B 设计规范](../../designs/design-phase2b-subagent-triage.md)、[AGENTS.md](../../../AGENTS.md)、[Go 后端规则](../../../.agents/rules/go-backend.md)、[前端规则](../../../.agents/rules/web-frontend.md)。

本次审计未修改业务代码。用于验证竞态的临时探针仅写入 WSL 临时副本，执行后已删除；首轮报告落盘前 `git status --short` 仅显示原先未跟踪的设计文档。

---

## 1. 结论摘要

**结论：BLOCK（不可签发 v1.9.0）。**

- 严重（Critical）：0 项。
- 高危（High）：2 项。
- 中危（Medium）：4 项。
- 低危（Low）：8 项。
- 建议项：5 项。

阻断签发的主要原因：

1. **H-01**：Scope/Token 热校验与 `DispatchCommand` 之间存在真实 TOCTOU，已通过探针复现“节点从会话移除后仍下发 L1 命令”。
2. **H-02**：节点删除后的第二次 `CancelByNode` 因 Hub `revoked` 状态必然失败，在途 triage 任务的远端强杀不保证完成。
3. **M-01**：`CancelRun` 可在“已建库、未登记 activeRun”窗口返回 `canceled`，后台随后仍继续 LLM 调用并下发命令，已复现。
4. **M-02**：槽位获取后、进入 `executeRun` 前发生 panic 会泄漏槽位、active run 和 running 记录，已复现。
5. **M-04**：WSL2 Linux 全量 `-race` 门禁出现一次实际测试失败；同一命令重跑通过，属于偶发不稳定，尚不能给出“确定性 25/25 零抖动”的签发保证。

`L1` 绝对只读、反递归、MCP 能力前置、跨 Token 404、路由域隔离、`triage_url`、Unicode 标签净化和静态 embed 构建均未发现直接阻断攻击面；但上述已确认的授权边界、取消语义和门禁问题必须先关闭。

增量提交 `b0b0385` 已单独复核：其 6 个文件集中在自动会话标题重试、推理预算和 SSE 列表重同步，未修改上述 H-01/H-02/M-01/M-02 的代码路径，未发现新的 High/Critical；新增 L-07（silent 列表刷新卡死 loading）和 L-08（Gemini 2.5 Pro 极小预算低于模型下限）。本次结论仍为 **BLOCK**。

---

## 2. 审计发现

### 2.1 严重（Critical）

无。

---

### 2.2 高危（High）

#### H-01 Scope/Token 热校验与实际下发之间存在 TOCTOU，移除节点后仍可下发 L1 命令

**证据**

- 设计规范要求每次 `hub.DispatchCommand` 前实时复核活跃 Scope 与 Token 状态：[design-phase2b-subagent-triage.md:40](../../designs/design-phase2b-subagent-triage.md#L40)。
- [engine.go:1566–1584](../../../internal/server/triage/engine.go#L1566-L1584) 确实调用 `ScopeChecker`，但之后还要执行 Guard 评估、执行记录落库、`registerTask`，直到 [engine.go:1674](../../../internal/server/triage/engine.go#L1674) 才调用 `DispatchCommand`；中间没有第二次复核。
- Web 路径的校验器 [orchestrator.go:1627–1630](../../../internal/server/ai/orchestrator.go#L1627-L1630) 在查询会话节点绑定后**立即释放** `scopeMu.RLock()`。随后 [sessions.go:1140–1148](../../../internal/server/api/sessions.go#L1140-L1148) 的节点移除不需要等待该锁，也没有取消相关 triage run。
- 对比既有普通命令路径：[orchestrator.go:2490–2495](../../../internal/server/ai/orchestrator.go#L2490-L2495) 将 `scopeMu.RLock()` 保持到实际 `hub.DispatchCommand` 完成。子代理路径没有保持该保护。
- Token 吊销/过期校验同样只是在 [service.go:1101–1124](../../../internal/server/mcp/service.go#L1101-L1124) 返回前读取一次数据库；`CancelByToken` 只能兜底取消已经登记到 `activeRuns`/`inflightTasks` 的任务，不能原子覆盖检查返回到下发入队之间的窗口。

**实测证据**

在 WSL2 ext4 临时副本中编写探针：`ScopeChecker` 返回后，在 `guard.Evaluate` 内暂停；暂停期间执行 `Sessions().RemoveNode("audit_probe_sess", "node_a")`；随后继续运行。执行：

```text
go test -race -count=1 -v -run TestAuditProbe ./internal/server/triage
```

输出：

```text
res=&{TriageID:trg_... Status:completed StepsUsed:2 MaxSteps:2 ExecCount:1 ... SummaryMarkdown:done}
dispatch_count=1
```

即：**节点已经从会话作用域移除，引擎仍然向该节点下发了一条命令**。

**影响**

被移出父会话 Scope、已删除或 Token 已吊销的节点，在检查与下发之间的窗口内仍可能收到 L1 只读命令。命令虽然只读，仍可读取已撤销授权主机上的日志、进程和环境信息，直接违反 Scope 严格子集与实时撤销约束。

**建议**

将最终 Scope/Token 复核、任务登记与 Hub 入队纳入同一个可撤销临界区，或引入能被 `MutateSessionScope`、节点删除和 Token 吊销统一触发的原子取消屏障。不能仅依赖“检查一次 + 异步 `CancelBy*` 兜底”。

---

#### H-02 节点删除后的第二次 `CancelByNode` 必然失效，在途 triage 命令不保证被强杀

**证据**

- [nodes.go:446–450](../../../internal/server/api/nodes.go#L446-L450) 先调用一次 `CancelByNode`，然后在 [nodes.go:452–463](../../../internal/server/api/nodes.go#L452-L463) 调用 `hub.RevokeNode`，最后在 [nodes.go:492–495](../../../internal/server/api/nodes.go#L492-L495) 再次调用 `CancelByNode`，意图清扫删除窗口内新下发的任务。
- [hub.go:372–377](../../../internal/server/hub/hub.go#L372-L377) 已将 `sess.revoked=true` 并清空连接；此后 [dispatch.go:160–177](../../../internal/server/hub/dispatch.go#L160-L177) 的 `CancelCommand` 会直接返回 `ErrNodeRevoked`，**不会发送 `EXEC_CANCEL`**。
- 若任务在第一次 `CancelByNode` 的快照之后才登记，随后在 `RevokeNode` 前完成入队，它会同时错过删除前的取消扫描和删除后的“清扫”。[engine.go:1663–1674](../../../internal/server/triage/engine.go#L1663-L1674) 的登记到真正下发之间正存在该窗口。
- Agent 侧收到 `EXEC_REQ` 后使用外层运行 Context 执行，不会随传输连接断开而取消：[client.go:450–475](../../../internal/agent/client/client.go#L450-L475)。

**影响**

节点删除接口可能返回成功，但已下发给该节点的 triage 命令仍继续执行直至完成或超时；`CancelByNode` 返回的计数也不代表远端确实收到了取消。该问题与 H-01 同源，但即使已有任务登记，删除后的清扫路径本身也是无效的。

**建议**

在 `RevokeNode` 清除连接之前完成可确认的在途任务取消；或让节点删除直接取消相关 triage run/task，并在 Hub 连接撤销临界区内部再次验证并投递取消。评估 `CancelCommand` 对 `revoked` 节点是否应允许仅发送取消消息。

---

### 2.3 中危（Medium）

#### M-01 `CancelRun` 在“已建库、未登记 activeRun”窗口返回成功，但任务随后仍继续执行并下发命令

**证据**

- [engine.go:673–686](../../../internal/server/triage/engine.go#L673-L686) 先创建 `triage_runs` 的 `running` 记录，直到 [engine.go:708–725](../../../internal/server/triage/engine.go#L708-L725) 才加入 `activeRuns`。
- [engine.go:878–880](../../../internal/server/triage/engine.go#L878-L880) 的 `CancelRun` 此时查不到 active run，会跳过取消信号；随后 [engine.go:905–911](../../../internal/server/triage/engine.go#L905-L911) 直接用 CAS 把数据库记录改为 `canceled` 并返回成功。
- `Run` 在 `prepareRun` 返回后直接进入 `executeRun`：[engine.go:765–773](../../../internal/server/triage/engine.go#L765-L773)、[engine.go:1000](../../../internal/server/triage/engine.go#L1000)。执行循环没有重新读取数据库状态，也没有收到取消信号。

**实测证据**

探针在 `TriageRepository.CreateRun` 完成 DB 插入后暂停，模拟该窗口；调用 `CancelRun` 后再放行：

```text
cancel_returned_status=canceled final_res_status=canceled llm_calls=2 dispatch_count=1
```

即 **取消接口已返回 `canceled`，后台仍完成两次 LLM 调用并下发一条命令**。

**影响**

操作员或故障响应流程认为任务已经中止，但后台继续消耗模型配额并执行只读命令；最终审计状态仍显示 `canceled`，却可能包含取消后的执行快照。属于明确的中止语义绕过。

**建议**

在 `CreateRun` 前建立可取消的 active 占位、把“登记 active + 状态检查”做成原子步骤，或在 `executeRun` 启动前重新检查数据库终态并立即退出。取消接口应等待所有已登记任务真正终止后再返回成功。

---

#### M-02 进入 `executeRun` 之前发生 panic 时，槽位、activeRun 与 running 记录全部泄漏

**证据**

- 槽位在 [engine.go:604–608](../../../internal/server/triage/engine.go#L604-L608) 获取。
- `OnRunStarted` 回调在 [engine.go:729–731](../../../internal/server/triage/engine.go#L729-L731) 同步调用。
- 清理槽位、关闭 `doneCh` 的 defer 直到 [engine.go:1155–1175](../../../internal/server/triage/engine.go#L1155-L1175) 才建立；`prepareRun` 自身没有对槽位获取之后的 panic 做 recover/defer 清理。

**实测证据**

注入 `OnRunStarted` panic 后：

```text
limiter={Global:1 PerSession:map[] PerToken:map[]} active_runs=1 dispatch_count=0
```

全局限额为 4；重复命中即可耗尽全部 triage 槽位，直到进程重启。

**影响**

这是明确的 panic 纵深防护缺口；触发需本地回调或依赖组件 panic，不是远端直接可达，但违反“异常/panic 路径 100% 归还槽位”的硬约束。

**建议**

在成功获取槽位后立即安装统一的清理 defer，覆盖 `prepareRun` 整个生命周期；或将 `OnRunStarted` 纳入带 recover 的安全回调包装，并持久化 `failed` 终态。

---

#### M-03 Handoff 的查找—创建—回写不是原子操作，并发时会重复建会话或返回已删除会话

**证据**

- [triages.go:617–641](../../../internal/server/api/triages.go#L617-L641) 读取 `handoff_session_id` 并检查目标会话；[triages.go:683–719](../../../internal/server/api/triages.go#L683-L719) 分步创建会话、绑定节点；[triages.go:766–784](../../../internal/server/api/triages.go#L766-L784) 最后才写回指针。
- [sqlite_triage.go:502–520](../../../internal/server/store/sqlite_triage.go#L502-L520) 的 `SetHandoffSessionID` 是无条件 UPDATE，没有 `WHERE handoff_session_id = ''` 或期望旧值 CAS。
- 两个并发 `POST /handoff` 都可看到空指针并各自创建会话，最终只有一个会话被记录为当前 handoff，另一个成为孤儿；复用检查成功后若旧会话被并发删除，也可能返回一个已删除的 `session_id`。

**影响**

不造成跨权限访问，但破坏 Handoff 幂等承诺与审计链确定性，并可能在节点删除后的重建路径留下孤儿会话。

**建议**

将 handoff 指针认领、会话创建、绑定与消息写入放入同一事务，使用条件更新或唯一约束；复用分支在提交时重新验证目标会话仍有效。

---

#### M-04 WSL2 Linux 全量竞态门禁出现一次真实失败，不能确认“无抖动 25/25”

**实测结果**

第一次在 WSL2 Arch Linux、ext4 上执行 `go test -race -count=1 ./...`：

```text
--- FAIL: TestLinuxWaitExitFallsBackToReapOnWaitidErrors (0.01s)
    process_linux_test.go:156: waitExit fallback on function not implemented returned error: waitid: no child processes
FAIL
FAIL github.com/OOKAMISAMA/APIS/internal/agent/executor 40.668s
```

随后用同一条命令重跑，**25 个有测试的包全部通过**；单包重跑通过；两个相关测试 `-count=50` 也通过。首次失败不是持续失败，但已经证明该门禁存在偶发不稳定，不能据此声称“确定性零抖动”。纳入 `b0b0385` 后再次在 WSL2 ext4 执行全量 `-race`，25 个有测试的包也全部通过；由于相关 executor 代码与测试未在该提交中修改，这只能说明“多次重跑通过”，不能消除已观察到的存量抖动事实。

**根因方向**

该问题位于未在本次 diff 中修改的 [process_linux_test.go:140–164](../../../internal/agent/executor/process_linux_test.go#L140-L164)。测试直接用 `cmd.Start()` 启动子进程，然后 `attachProcessGroup` 将 PGID 登记给孤儿回收器；前序测试已经通过 [batch5_b4_linux_test.go:27](../../../internal/agent/executor/batch5_b4_linux_test.go#L27) 启动了 SIGCHLD 回收器。测试中的直接子进程不在 `managedPIDs`，却会因 `knownTaskPGIDs` 命中而被 [reaper_linux.go:425–450](../../../internal/agent/executor/reaper_linux.go#L425-L450) 的 `wait4(WNOHANG)` 抢走，之后 `cmd.Wait()` 收到 `ECHILD`。这解释了为何单测和重跑可以偶然通过。

**影响**

这是存量测试稳定性缺陷，**不是本次 Phase 2B 新增改动引入**，也不是生产竞态报告；但要求的 Linux 全量发版门禁目前无法被可靠复现为一次通过，因此仍阻塞签发。

**建议**

修复测试使用受管的 `startManagedCmd` / `StartAndRegister`，或确保被测试的直接子进程先进入 `managedPIDs`；将 Linux 全量 `-race` 重跑纳入 CI，而不是将一次通过作为发版依据。

---

### 2.4 低危（Low）

#### L-01 10 分钟幂等窗口没有实现，幂等 key 永久占用

[设计规范:259](../../designs/design-phase2b-subagent-triage.md#L259) 要求 10 分钟窗口；但 [types.go:91](../../../internal/server/triage/types.go#L91) 的 `IdempotencyWindow` 全仓未使用，[engine.go:479–497](../../../internal/server/triage/engine.go#L479-L497) 查询没有时间过滤，[migrations.go:640–642](../../../internal/server/store/migrations.go#L640-L642) 的唯一索引也无过期条件。同一 Token 的同一 key 永久冲突或永久重放旧任务。不构成跨 Token 越权。

#### L-02 老会话轮换亲和时没有按设计启用子代理工具

设计明确要求老会话在 rollup 或用户轮换缓存亲和时启用 `SubagentToolEnabled`；但 [orchestrator.go:2994–3031](../../../internal/server/ai/orchestrator.go#L2994-L3031) 只递增 `affinity_epoch`，并且 [subagent_test.go:1378–1409](../../../internal/server/ai/subagent_test.go#L1378-L1409) 明确断言轮换后仍保持禁用。功能上需要等 rollup 才能启用，属于契约偏差，不是安全回归。

#### L-03 审计三表归并的 External tie-drain 仍有截断和并发快照缺口

[audit.go:20](../../../internal/server/api/audit.go#L20) 将同毫秒 tie 排空硬限制为 1000 条，[audit.go:295–361](../../../internal/server/api/audit.go#L295-L361) 达到上限即停止；External 的 SQL 仍按 `id ASC` 取数，而最终归并按 `id DESC`，极端同毫秒批量可达 1000 条以上时会漏记录。同时多批 `OFFSET` 查询之间没有一致性快照，活跃写入时会重复或漏行。该路径在 v1.8.5 已存在，并非本次 Phase 2B 引入，但会削弱“全量命令零遗漏”的审计完整性。

#### L-04 前端实时 UI 存在低风险乱序与异步覆盖问题

- [useWorkbenchController.ts:1597–1610](../../../web/src/pages/workbench/useWorkbenchController.ts#L1597-L1610) 对晚到的 `subagent.progress(status=running)` 无条件 `setIsRunning(true)`；store 虽会拒绝该帧，但 UI 已被切回运行态，可能持续禁用输入框。[sseSubagentProgress.ts:220–245](../../../web/src/stores/sseSubagentProgress.ts#L220-L245) 的丢弃结果应在更新 `isRunning` 之前使用。
- [TriageRunDrawer.tsx:122–144](../../../web/src/pages/audit/TriageRunDrawer.tsx#L122-L144) 的 `loadDetail` 没有校验返回的 triageId 是否仍是当前对象，快速切换 A→B 时 A 的摘要和 executions 可能覆盖 B 的内容。
- 控制器订阅回调 [useWorkbenchController.ts:1367–1369](../../../web/src/pages/workbench/useWorkbenchController.ts#L1367-L1369) 当前接受缺失 `session_id` 的事件；服务端目前总会带该字段，建议作为纵深防护改为必须相等。
- 实时 `subagent.progress` 分支没有校验 `tool_name === "spawn_readonly_subagent"`；目前该事件仅由子代理路径产生，但建议与 `tool_result` 分支保持一致。

#### L-05 部分移动端与资源上限未完全满足前端规范

- [SubagentRunCard.tsx:626–628](../../../web/src/pages/workbench/components/SubagentRunCard.tsx#L626-L628) 的步骤命令行使用 `truncate`，没有 `overflow-x-auto` 独立横向滚动；在 `<768px` 下长命令会被截断，只能打开快照查看。
- 部分新增复制/刷新/证据按钮未达到 44px 热区，例如 [TriageRunDrawer.tsx:688](../../../web/src/pages/audit/TriageRunDrawer.tsx#L688)、[TriageHandoffCard.tsx:266](../../../web/src/pages/workbench/components/TriageHandoffCard.tsx#L266)。核心中止按钮已满足 44px。
- `subagentProgressByKey` 中的终态条目不淘汰，只在切换会话/登出时清空；长活会话反复运行子代理会持续增长。属于资源上限优化，不是残留泄漏。

#### L-06 `make build-server` 不传 `embed_web`，不能产出前端内嵌的单二进制

[Dockerfile:50–52](../../../Dockerfile#L50-L52) 使用 `CGO_ENABLED=0` 与 `-tags embed_web`，该路径验证通过；但 [Makefile:37–39](../../../Makefile#L37-L39) 的 `build-server` 没有 `-tags embed_web`，因此生成的是无内嵌前端、需要 `-web-dir` 或外部 `web/dist` 的服务器。该问题为存量构建入口不一致；正式发布若走 Dockerfile 不受影响，若走 Makefile 则与单二进制目标不符。

#### L-07 `b0b0385` 的 SSE resync silent 刷新会中止用户列表请求，却不清除 loading，可能卡死“加载更多”

[useWorkbenchController.ts:1041–1052](../../../web/src/pages/workbench/useWorkbenchController.ts#L1041-L1052) 的 `fetchSessionsPage` 无论 `silent` 与否都会先 `abort()` 现有列表请求并递增 `listSeqRef`；`silent` 为真时既不会设置也不会清除 `sessionsLoadingList` / `sessionsLoadingMore`（[1100–1103](../../../web/src/pages/workbench/useWorkbenchController.ts#L1100-L1103)）。SSE 重连/resync 效果在 [1310–1323](../../../web/src/pages/workbench/useWorkbenchController.ts#L1310-L1323) 以 `silent: true` 调用它。

若一次用户触发的普通筛选请求或“加载更多”仍在途，silent 刷新会先 abort 它：旧请求的 `finally` 因序号已变化而不清理 loading，silent 请求自身按设计不清理 loading，于是 `sessionsLoadingList` 或 `sessionsLoadingMore` 可能保持 `true`。[loadMoreSessions:1129–1136](../../../web/src/pages/workbench/useWorkbenchController.ts#L1129-L1136) 会因此拒绝后续翻页；当列表为空时 [SessionSidebar.tsx:452–457](../../../web/src/pages/workbench/components/SessionSidebar.tsx#L452-L457) 还会持续显示“正在筛选会话…”。可通过下一次非 silent 请求或重载恢复，属于新提交引入的 UI 状态缺陷，不涉及权限或数据泄露；新增的 [sessionTitle.test.ts](../../../web/src/pages/workbench/sessionTitle.test.ts) 只覆盖纯 helper，未覆盖此 effect/loading 交错。

#### L-08 `b0b0385` 在极小 `max_tokens` 下会把 Gemini 2.5 Pro 的 thinkingBudget 压到注释所称最低值 128 以下

[title.go:330–355](../../../internal/server/ai/title.go#L330-L355) 将 Gemini 2.5 Pro 的预算设为 128，并在 `thinkingBudget >= maxTokens` 时改成 `maxTokens/2`；当输入配置 `maxTokens=64` 时得到 32。[title_test.go:193–201](../../../internal/server/ai/title_test.go#L193-L201) 还把该值 32 固定为预期。按代码自身注释“official minimum is 128”，[gemini_generate.go:572–590](../../../internal/server/ai/wire/gemini_generate.go#L572-L590) 会把这一预算发往实际请求；模型可能因此拒绝请求，自动标题只能依赖后续重试/确定性 fallback。该问题只影响极小上限配置下的标题可用性，不构成权限问题；应在无法容纳 128 时跳过显式 thinking budget 或提高最小上限，而不是生成低于下限的值。

---

## 3. 已核查通过的关键控制

- **禁改路径与依赖漂移**：`git diff --name-only v1.8.5...HEAD -- go.mod go.sum internal/protocol cmd/agent internal/agent internal/guard/l3 internal/server/ai/prefix_stability_test.go` **无输出**；`prefix_stability_test.go` 在 v1.8.5 与 HEAD 的 blob 均为 `8c93b6ecb7f48797cf271e00c3698be62130757a`。
- **增量提交 b0b0385 范围与并发约束**：仅改 6 个文件（[title.go](../../../internal/server/ai/title.go)、[title_test.go](../../../internal/server/ai/title_test.go)、[orchestrator.go](../../../internal/server/ai/orchestrator.go) 及 3 个前端标题/控制器文件），无禁改路径或依赖变更。自动标题重试有硬上限 `autoTitleMaxAttempts=3`、每次生成最多 2 次 in-flight 尝试、25 秒独立超时；`titleAttempts`/`titleInFlight` 的读写均在 `o.mu` 下，正常/取消路径未发现新数据竞态或无限重试。新增前端 helper 是纯函数，不引入 HTML 注入；但 hook 级 silent 刷新问题见 L-07。
- **L1 硬锁**：[engine.go:1587–1630](../../../internal/server/triage/engine.go#L1587-L1630) 仅 `guard.RiskLevelL1` 可进入下发分支；L2/L3/AST 解析异常均落 `blocked` 并直接返回。请求契约中没有 `auto_mode_until` 或 L2 授权字段，入口适配器只传 Scope、LLM 和 L1 锁死工具。未发现自动模式或 `L2 + client_delegated` 绕过 L1 的路径。
- **反递归**：[engine.go:37–51](../../../internal/server/triage/engine.go#L37-L51) 只发布 `execute_command`（及可选的 `load_skill`）；运行时未知工具包括 `spawn_readonly_subagent` 在 [engine.go:1458–1466](../../../internal/server/triage/engine.go#L1458-L1466) 被拒绝。
- **并发上限与清理**：[limiter.go:64–125](../../../internal/server/triage/limiter.go#L64-L125) 的全局/会话/Token 槽位在同一短锁内原子获取，释放 `sync.Once` 幂等；正常、超时、取消、executeRun 内 panic 路径均能经 `defer` 释放。缺口仅是 M-02 的进入 executeRun 前 panic 窗口。
- **MCP 能力前置与防枚举**：[tools.go:480–485](../../../internal/server/mcp/tools.go#L480-L485) 在 JSON 解码前调用 `requireToolCapability`；lacking capability 的畸形参数返回 `CAPABILITY_FORBIDDEN`。跨 Token 查询/取消在 [service.go:1170–1211](../../../internal/server/mcp/service.go#L1170-L1211) 统一 404 / `TRIAGE_NOT_FOUND`。
- **`triage_url` 防 Host Header Injection**：[service.go:343–352](../../../internal/server/mcp/service.go#L343-L352) 只使用注入的受信 `ApprovalBaseURL`；来源为持久化或环境变量归一化 origin，不读取请求 Host。现有安全测试同时覆盖了伪造 Host 头。
- **路由域物理隔离**：[auth_service_token.go:153–157](../../../internal/server/api/auth_service_token.go#L153-L157) 和 [auth.go:1487–1515](../../../internal/server/api/auth.go#L1487-L1515) 对 Web/External 域做了物理分流；`apis_st_` 访问 `/api/v1/triages*` 返回 403，Web Cookie/JWT 访问 `/api/v1/external/*` 被拒绝。
- **Handoff 禁止自动推理**：[triages.go:611–615](../../../internal/server/api/triages.go#L611-L615) 仅允许 completed/partial；handler 只创建会话、绑定仍存在节点、写入 system 只读上下文，没有调用 LLM 或 orchestrator 推理。删除节点过滤在 [triages.go:643–668](../../../internal/server/api/triages.go#L643-L668) 正确实现；并发原子性是 M-03。
- **Unicode 标签净化**：[prompts.go:46–136](../../../internal/server/triage/prompts.go#L46-L136) 在原 UTF-8 字节串上扫描，`strings.ToLower` 只用于固定 tagName，不存在对 `ToLower(body)` 派生偏移的切片；前端新增 Markdown 均走 `SafeMarkdown`，历史卡片严格依赖 `meta.name === "spawn_readonly_subagent"`，未发现普通 stdout 前缀伪造。
- **取消函数锁纪律**：`CancelRun`、`CancelByToken`、`CancelByNode` 均在执行 Hub/DB I/O 前复制并释放 `e.mu`；`FinishRun`/`FinishExecution` 通过 `WHERE status='running'` CAS 防双写。但取消竞态和节点删除扫描缺口见 H-01/H-02/M-01。
- **启动孤儿清扫**：[main.go:180–190](../../../cmd/server/main.go#L180-L190) 在启动时调用 `MarkOrphanedRunningAsFailed`；[sqlite_triage.go:523–577](../../../internal/server/store/sqlite_triage.go#L523-L577) 在事务中把残留 running 执行和运行置为 failed。

---

## 4. 实测门禁摘要

| 检查 | 首轮 `0f3ada5` | 增量复核 `b0b0385` |
| --- | --- | --- |
| Windows `go test -race -count=1 ./...` | **exit 0**；25 个测试包 `ok`，2 个无测试包；0 个 `FAIL` / `DATA RACE`；138.3 秒 | **exit 0**；25 个测试包 `ok`，2 个无测试包；0 个 `FAIL` / `DATA RACE`；184.4 秒 |
| WSL2 Linux、ext4 `go test -race -count=1 ./...` | 第一次：`TestLinuxWaitExitFallsBackToReapOnWaitidErrors` FAIL（见 M-04）；第二次：25 个测试包全部 `ok`；无 `DATA RACE` | 25 个测试包全部 `ok`；无 `DATA RACE`；不能消除已观察到的存量偶发失败（M-04） |
| WSL2 相关测试 `-count=50` | **exit 0**，47.516 秒 | 未重跑（executor 代码与测试未在该提交中变更） |
| `CGO_ENABLED=0 go build ./cmd/server ./cmd/agent` | **exit 0** | **exit 0**；7.1 秒 |
| `npm test`（web） | **199 tests / 199 pass / 0 fail**，53 suites | **201 tests / 201 pass / 0 fail**，53 suites |
| `npm run build`（web） | `tsc --noEmit && vite build` **exit 0**；2018 modules；3 个 dist 文件 | **exit 0**；2018 modules；3 个 dist 文件；JS 更新为 `index-DdVgRWDo.js` |
| Embed Windows/Linux 构建 | 双平台 **exit 0**；`CGO_ENABLED=0`、`GOOS=linux GOARCH=amd64` | 双平台 **exit 0**；`CGO_ENABLED=0`、`GOOS=linux GOARCH=amd64` |
| `web/dist` 与 embed 对齐 | `EMBED_FILES=3 DISK_FILES=3 MISMATCH=0 EXACT_MATCH=true` | `EMBED_FILES=3 DISK_FILES=3 MISMATCH=0 EXACT_MATCH=true` |
| 内嵌服务器冒烟 | `source=embedded:web/dist`；健康接口与 JS 均 200 | `source=embedded:web/dist`；`/api/v1/health` 200；`/` 200 且引用 `index-DdVgRWDo.js`；JS 200（1,434,582 字节） |
| `git diff --name-only v1.8.5...HEAD`（禁改路径） | **空** | **空** |
| `git status --short` | 仅原先未跟踪的设计文档；无业务文件修改、无遗留审计临时文件 | 报告与设计文档为未跟踪文件；无业务文件修改、无遗留业务改动 |

### 4.1 前端构建备注

首轮 `npm run build` 曾因 Windows 临时目录中 `esbuild` 文件删除遇到 `Access is denied` 失败；将 `TEMP`/`TMP` 指向工作区可写临时目录后重跑，`b0b0385` 增量复核也直接从该可写临时目录启动，均得到相同成功结果。`b0b0385` 构建输出：

```text
✓ 2018 modules transformed.
dist/index.html                     1.47 kB │ gzip:   0.67 kB
dist/assets/index-BWqb6llg.css     84.31 kB │ gzip:  14.99 kB
dist/assets/index-DdVgRWDo.js   1,434.58 kB │ gzip: 388.38 kB
✓ built in 6.86s
```

该失败归类为执行环境临时目录问题，不构成前端代码门禁失败。`b0b0385` 下 `npm test`（201/201）与 `npm run build`（exit 0）均通过。

---

## 5. 建议项

1. **建立撤销屏障，而非继续增加 best-effort 清扫**：将 Scope 变更、节点删除、Token 吊销与 triage 的最终复核/入队纳入同一可撤销机制；为 `CancelByNode` 验证实际 `EXEC_CANCEL` 发送结果，而不是只统计匹配任务数。
2. **补齐三类竞态回归测试**：将本报告中的三个探针场景（Scope 移除后下发、Cancel-before-active、prepare panic 泄漏）固化为仓库测试，并在 `-race` 下长期运行；同时修复 M-04 的测试级 reaper 抢 reap 问题。
3. **统一 Handoff 幂等写入**：对 `handoff_session_id` 增加条件更新/唯一约束并将会话、绑定、消息和指针写入放入同一事务。
4. **收敛前端状态更新与可访问性**：SSE `isRunning` 只在 reducer 接受帧后更新；抽屉 detail 按请求序号丢弃过期响应；补齐移动端长命令横向滚动、非审批交互控件 44px 热区和部分模态焦点管理。
5. **修复 silent 列表刷新与 Gemini 预算边界**：silent 刷新不得让在途普通请求遗留 loading 状态，必要时统一在请求序列结束时清理 loading；Gemini 2.5 Pro 在 `max_tokens` 过小时不要发送低于 128 的 thinkingBudget，并为其补充请求级回归测试和 hook 级并发回归测试。

---

## 6. 签发判断

本次审计确认：

- 未发现 `L1` 硬锁、反递归工具集、MCP 能力前置、跨 Token 404、路由隔离、`triage_url`、Unicode 净化和静态单二进制 embed 构建的直接阻断漏洞。
- 但 **H-01/H-02 是明确的 Scope/撤销边界绕过；M-01/M-02 已被确定性复现**；WSL2 全量竞态门禁还存在已实际观察到的偶发失败（M-04）。
- 增量提交 `b0b0385` 重试上限、单飞和 `-race` 门禁通过，未引入新的 High/Critical；新增 L-07/L-08 是功能与兼容性低危问题，但它没有修复任何此前 High/Medium 阻断项。

因此，在 H-01、H-02、M-01、M-02 关闭并重新执行 Windows/WSL2 全量门禁之前，不具备签发 v1.9.0 的条件。

**最终结论：BLOCK。**
