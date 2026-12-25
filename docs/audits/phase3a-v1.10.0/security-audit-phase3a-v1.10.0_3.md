# APIS Phase 3A（v1.10.0）三轮定点复审与签发裁决

| 项目 | 内容 |
| --- | --- |
| 复审日期 | 2026-12-25 |
| 复审对象 | `HEAD = 3ef8a063b0a3432c5a6604fffed1af91cdd8c114`（`main`，`v1.9.0-8-g3ef8a06`，无 `v1.10.0` tag） |
| 对照基线 | `v1.9.0 = 6050f46cc4ea588f82a3481f90d169ae0da77ed1`；二轮报告 `docs/security-audit-phase3a-v1.10.0_2.md`（基线 `ff9dc692994ab02272fdc2726e39ac9fd6268b03`）；`docs/design-phase3a-notify-cron.md` §11.8 |
| 复审方式 | 只读源码审阅；从 `git archive HEAD` 导出 WSL2 Linux ext4 隔离副本，全量测试、对抗探针与构建均在隔离副本执行 |
| 最终裁决 | **PASS — 可签发 v1.10.0** |

> 本报告落盘前原仓库 `git status --short` 为空。本文件写入后工作树只新增本报告文件本身；本轮未修改任何业务代码，未创建或移动任何 tag。测试、探针与构建均未在原工作树写入产物。

---

## 0. 审计摘要

**当前 `HEAD` 已满足 v1.10.0 签发条件。**

二轮报告仅剩的 3 项 OPEN 已全部闭合，且经三轮同款对抗探针独立复测：

1. **H-03（CLOSED）**：`notify.Dispatcher.Shutdown` 与 `cron.Scheduler.Shutdown` 在 Phase 3 调用 `persistCancel()` 后等待全部后台协程确认退出；WAL 写锁与门控 Mock Store 两条路径均验证通过。`cmd/server/main.go` 的 `executeOrderedShutdown` 在收到 `ErrShutdownIncomplete` 时记录 `logger.Error`、跳过 `st.Close()` 并返回 non-nil 错误。
2. **M-05（CLOSED）**：Phase 3A 改动的全部 9 个 `.tsx` 文件 `sm:min-h` 为 0 命中；Chromium 实测「查看全部任务」按钮在 640px / 767px 视口均为 44px 高，768px 起才降至 `md:min-h-[28px]`。
3. **L-06（CLOSED）**：启动孤儿清理已在同一 SQLite 事务内推进所属 cron job 的 `consecutive_failures`；4→5 时原子置 `enabled=0, next_run_at=NULL, last_error='circuit_breaker_paused'`；`main.go` 在 `notifyDispatcher` 启动后真实派发含受信 Origin `triage_url` 的 `cron_triage.alert`。

**19/19 发现项 CLOSED（C 1/1、H 3/3、M 7/7、L 8/8）；P3A-01～P3A-08 8/8 CLOSED；最终门禁全部 PASS。** 未发现新的阻断项。

---

## 1. 干净签发基线与静态红线

### 1.1 基线核验

| 核验项 | 实测结果 | 判定 |
| --- | --- | --- |
| `git status --short` | 0 行（审计开始及全部测试结束后均复验） | PASS |
| `git rev-parse HEAD` | `3ef8a063b0a3432c5a6604fffed1af91cdd8c114` | 唯一被审对象 |
| `docs/design-phase3a-notify-cron.md` 是否在 `HEAD` | 是；`git cat-file -e HEAD:docs/design-phase3a-notify-cron.md` exit 0；§11.8 位于 L447 | PASS |
| 二轮报告是否在 `HEAD` | 是（`HEAD:docs/security-audit-phase3a-v1.10.0_2.md`） | PASS |
| `git diff --name-only v1.9.0...HEAD -- go.mod go.sum internal/protocol cmd/agent internal/agent internal/guard/l3 internal/server/ai/prefix_stability_test.go` | 0 行 | PASS |
| `migrations.go` 相对二轮基线的变更 | `git diff --name-only ff9dc69..HEAD -- '*migrations.go'` 为 0 行；`ff9dc69:internal/server/store/migrations.go` 与 `HEAD` 的 blob 均为 `dc0acd4f4984f019074d219a3493674b6bd85390` | PASS |
| 静态红线 1：`git grep -n "regexp" -- internal/server/guard/ internal/guard/` | 0 命中 | PASS |
| 静态红线 2：`git grep -n -E '"crypto/tls"\|"net/http"' -- internal/agent/relay/ ':!internal/agent/relay/*_test.go'` | 0 命中 | PASS |
| 静态红线 3：`git grep -n -E 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/` | 0 命中 | PASS |
| `git tag --points-at HEAD` / `git tag -l v1.10.0` | 均为空 | 候选提交，尚未打 tag |

### 1.2 隔离副本与环境

- 源码来自 `git -c core.autocrlf=false -c core.eol=lf archive --format=tar.gz HEAD`，避免 Windows `core.autocrlf` 造成 CRLF 检出转换；归档解出至 WSL2 `/home/ookami/apis-r3-gates-3ef8a06`（ext4）。
- 归档共 **584** 个文件，归档 SHA-256 为 `45ce52a312d450d28945733b4a92941500eb19f549e83601c0b63198a816ed7f`；对 HEAD tree 的 584 条 blob SHA 逐文件比对：`MATCHED_FILES=584 MISMATCH=0`。
- WSL2 Linux，根文件系统 `ext4`；Go `go1.27.5 linux/amd64`；Node `v24.19.0`；npm `11.17.0`。
- 全量 race、notify/cron 20 次重复 race、前端测试与构建、`CGO_ENABLED=0` 构建与内嵌 FS 比对均在该隔离副本执行。
- 三轮独立对抗探针仅写入另一个隔离副本 `/home/ookami/apis-r3-audit-3ef8a06`（临时测试文件），未写入仓库，也不计入 584 个基线文件。内嵌哈希校验用的 `auditprobe/embedhash.go` 仅在 pristine 的门禁测试全部完成后才加入 gate 副本。

---

## 2. 二轮仅剩 3 项的同款对抗探针复测

### 2.1 H-03（CLOSED，高）：Shutdown 强不变量与 SQLite 关闭门控

**代码路径**

- `internal/server/notify/dispatcher.go:186`：`Shutdown` 升级为三阶段——Phase 1 关闭队列、有界等待自然排空；Phase 2 `workerCancel()` 中止慢 HTTP/backoff，并给 2s 宽限；Phase 3 调用 `persistCancel()` 强中断阻塞的 SQLite WAL 写，并等待 `workerDone` 关闭（force wait 6s）。只有 worker 确认退出才返回；否则返回包装 `ErrShutdownIncomplete` 的错误。
- `internal/server/notify/dispatcher.go:699`：`persistDelivery` 使用与 `workerCtx` 解耦、但可被 `persistCancel()` 中断的 `persistCtx`（5s timeout），取代不可被停机强取消的 `context.WithoutCancel`。
- `internal/server/cron/scheduler.go:330`：`Scheduler.Shutdown` 采用同三阶段强约束（force wait 12s）；以 `s.cancelWG.Wait()` 与 `s.wg.Wait()` 确认所有协程退出，仅当协程拒绝退出时返回 `cron.ErrShutdownIncomplete`。
- `cmd/server/main.go:601`：`executeOrderedShutdown` 用 `errors.Is(cerr, cron.ErrShutdownIncomplete)` / `errors.Is(nerr, notify.ErrShutdownIncomplete)` 判定不完整；命中时记录 `logger.Error`、追加到 `incompleteErrs`，在全部后续关闭步骤完成后**不调用 `StoreClose`** 并返回 non-nil 错误。
- `cmd/server/main.go:147`：`run` 的 deferred `executeOrderedShutdown` 将该错误写回 `retErr`；`cmd/server/main.go:123-126` 中 `run` 返回非 nil 时 `os.Exit(1)`。

**探针 1：慢 HTTP + 外部 SQLite 连接持有 WAL `BEGIN IMMEDIATE` 写锁**

在隔离副本执行（Go `-race -count=1 -v`）：

| 测试 | 实测 | 结论 |
| --- | --- | --- |
| notify `TestH03_Round2_SlowHTTPWithSQLiteWALWriteLockInterruptsPersistAndExitsBeforeClose` | **PASS（6.14s）** | Shutdown 返回前 `workerDone` 已关闭（workerAlive=false）；`st.Close()` 成功；`database is closed` 观测 0 次；错误含 `DeadlineExceeded` 但不含 `ErrShutdownIncomplete`（已在 Phase 3 被中断并确认退出） |
| cron `TestH03_Round2_CronWALWriteLockInterruptsPersistAndExitsBeforeClose` | **PASS（10.41s）** | Shutdown 返回时 `InFlightCount=0`；`st.Close()` 成功；cron 侧记录的 `database is closed` 为 0 次 |

两个测试均保留生产默认 force wait；notify 测试复用二轮同款慢上游请求与第二 SQLite 连接 `BEGIN IMMEDIATE` 持有 WAL 写锁，cron 测试使用在途慢 LLM 任务 + 同款外部 WAL 写锁。写锁在 Phase 3 被 `persistCancel()` 中断，worker 先退出，随后才关闭 store。

**探针 2：忽略 `ctx` 取消的门控 Mock Store**

| 测试 | 实测 | 结论 |
| --- | --- | --- |
| notify `TestH03_Round2_GatedMockStoreIgnoringCancelReturnsErrShutdownIncomplete` | **PASS（0.83s）** | 返回 `ErrShutdownIncomplete`（同时仍包装原 `DeadlineExceeded`）；worker 在放行门控前保持存活 |
| cron `TestH03_Round2_CronGatedMockStoreIgnoringCancelReturnsErrShutdownIncomplete` | **PASS（0.67s）** | 返回 `ErrShutdownIncomplete`；`RecordRunCanceled` 拒绝 ctx 取消时不误报干净退出 |
| `cmd/server` `TestH03_Round2_MainShutdownGuardSkipsStoreCloseOnGatedNotifyWorker` | **PASS（8.72s）** | 真实 notify Dispatcher + 门控 store 接入 `executeOrderedShutdown`：返回 `notify.ErrShutdownIncomplete`，`st.Close()` 未被调用；放行门控后写入无 `database is closed` |
| `cmd/server` `TestH03_ExecuteOrderedShutdown_StrictOrderAndStoreCloseGuard` | **PASS** | 严格依赖顺序 `HTTP → Cron → api/execbus/upgrade/releaseSyncer/orch/triage → Notify → Hub/Broker → SQLite`；Cron/Notify 任一 incomplete 均跳过 StoreClose；仅在确认为普通 timeout 且 worker 已退出时允许 close |

**本轮独立日志/错误探针（仅隔离副本）**

通过独立 `executeOrderedShutdown` 调用，并用 `slog.TextHandler` 捕获输出：

```text
notify_gated_worker:  level=ERROR 记录 2 条, storeClosed=false, err 非 nil 且 errors.Is(notify.ErrShutdownIncomplete)
cron_gated_worker:    level=ERROR 记录 2 条, storeClosed=false, err 非 nil 且 errors.Is(cron.ErrShutdownIncomplete)
both_gated_workers:   level=ERROR 记录 3 条, storeClosed=false, err 同时包装两个 sentinel 与 DeadlineExceeded
```

并确认 `errors.Is` 仍保留原始 `DeadlineExceeded`、`logger.Error` 消息为对应的 `... shutdown incomplete; background writer still active` 与 `skipping sqlite store close because background writers did not exit cleanly`。返回错误非空，`main` 的 `if err != nil` 分支调用 `os.Exit(1)`。

**结论：H-03 CLOSED。** 超时后 worker 必已彻底退出才允许成功返回/关库；对无视 ctx 的 store，worker 存活时一定以 `ErrShutdownIncomplete` 阻止 `st.Close()`。二轮 `database is closed` 竞态不再成立。

### 2.2 M-05（CLOSED，中）：<768px 的 44px 触控底线

**静态核查**

- `web/src/pages/audit/TriageRunsTab.tsx:279`「查看全部任务」按钮当前类名为
  `min-h-[44px] gap-1 border-blue-500/40 text-xs md:min-h-[28px]`：已移除 `sm:min-h-0`。
- `git diff --name-only v1.9.0...HEAD -- '*.tsx'` 共 **9** 个 Phase 3A 改动文件：`SafeMarkdown.tsx`、`AuditPage.tsx`、`CronJobsTab.tsx`、`TriageRunDrawer.tsx`、`TriageRunsTab.tsx`、`NotificationChannelsSection.tsx`、`ServiceTokensSection.tsx`、`SettingsPage.tsx`、`TriageHandoffCard.tsx`。
- 对上述 9 个文件在 `HEAD` 执行 `git grep -n 'sm:min-h'`：**0 命中**。`ServiceTokensSection.tsx` 4 处与 `TriageHandoffCard.tsx` 2 处存量均已改为 `md:` 断点。9 个 Phase 3A 改动文件中 `min-h-[44px]` 仍为 93 处（Phase 3A 原修复保留），不存在会撤销它的 `sm:min-h`。

**构建 CSS 与真实视口量测**

- 对 `web/dist/assets/index-DUrMM-hR.css` 用 PostCSS 解析：`.min-h-[44px] { min-height:44px }` 位于基础规则；`.md:min-h-[28px]` 仅位于 `@media (min-width:768px)`。
- 在隔离副本中用构建出的 CSS 与 `TriageRunsTab.tsx:279` 的完整按钮类名（含 Button `size="sm"` 的 `h-8` 基准）制作最小量测页，Chromium 1217 headless 取得 `getBoundingClientRect()` 与 `getComputedStyle()`：

| 视口宽度 | `height` | `minHeight` | 结论 |
| --- | --- | --- | --- |
| 640px | 44px | 44px | PASS（≥44px） |
| 767px | 44px | 44px | PASS（≥44px） |
| 768px | 32px | 28px | 进入 `md:` 断点，允许降为 28px |

**口径说明**：全 `web/src` 仍可搜到 96 处历史 `sm:min-h`，均位于 Phase 3A 未改动的文件；二轮报告已明确其为存量、不属 Phase 3A 新缺陷。本轮按用户指定的“Phase 3A 改动 `.tsx` 文件”口径复测，9/9 文件 0 命中；该存量不改变 M-05 的 CLOSED 判定。

**结论：M-05 CLOSED。** 640–767px 下目标按钮及 Phase 3A 改动文件所涉修复点保持 44px 热区。

### 2.3 L-06（CLOSED，低）：启动孤儿清理推进连续失败与熔断告警

**代码路径**

- `internal/server/store/sqlite_triage.go:873`：新增 `MarkOrphanedRunningAsFailedDetailed(ctx, reason, now, circuitBreakerThreshold)`。方法体全程位于单个 `WithTx`：
  1. 先查询 `status='running' AND origin_kind='cron_triage' AND cron_job_id != ''` 的孤儿 run（按 `created_at ASC, id ASC`）；
  2. 更新孤儿 `triage_executions` / `triage_runs` 为 `failed`；
  3. 按 `cron_job_id` 聚合，在同一事务读取当前 `consecutive_failures` 后 `newFailures = curFailures + agg.count`，原子写回 `consecutive_failures`、`last_run_id`、`last_run_status='failed'`、`last_run_at`、`last_error`；
  4. `newFailures >= 5` 时同一 UPDATE 置 `enabled=0, next_run_at=NULL, last_error='circuit_breaker_paused'`，并返回 `OrphanedCronBreakEvent{CircuitBroken:true}`。
- 旧的 `MarkOrphanedRunningAsFailed` 委托该 Detailed 方法（阈值 5），保持兼容。
- `cmd/server/main.go:209` 启动调用 `MarkOrphanedRunningAsFailedDetailed(ctx, "server_restarted", now, cron.DefaultCircuitBreakerThreshold)`（常量 `DefaultCircuitBreakerThreshold = 5`，位于 `internal/server/cron/scheduler.go:31`）。
- `cmd/server/main.go:277` 启动 `notifyDispatcher.Start(context.Background())`；`cmd/server/main.go:285` 在 dispatcher 就绪后调用 `emitOrphanedCronCircuitBreakerAlerts`；实现位于 `cmd/server/main.go:694`，`buildTrustedTriageURL` 位于 `cmd/server/main.go:776`，使用 `api.NewTrustedBaseURLResolver(st, registerCfg)` 产出的受信 Origin，不读取不可信请求头。

**探针实测**

| 验证 | 实测 | 结论 |
| --- | --- | --- |
| `internal/server/store/triage_test.go:539` `TestL06_MarkOrphanedRunningAsFailedDetailed_AdvancesCronFailuresAndCircuitBreaker` | **PASS（0.55s）** | 0→1 后 `enabled=true, last_error='server_restarted'`；4→5 后 `enabled=false, consecutive_failures=5, next_run_at=nil, last_error='circuit_breaker_paused'`、`CircuitBroken=true`；二次调用幂等返回 0 |
| 本轮独立触发器回滚探针（隔离副本，仅测试） | **PASS（0.60s）** | 用 SQLite `BEFORE UPDATE ... RAISE(ABORT)` 强制事务中第二个 job 的更新失败：`triage_runs` / `triage_executions` 均仍为 running，job A 计数仍为 0，job B 仍为 4 且 enabled，证明单次 `WithTx` 的全部更新原子回滚；移除触发器后重跑得到 A=1（未熔断）、B=5（`CircuitBroken`），job B `enabled=false, failures=5, nextRunNil=true, lastError=circuit_breaker_paused` |
| `cmd/server/phase3a_h03_l06_test.go:295` `TestL06_StartupOrphanCircuitBreakerEmitsCronTriageAlert` | **PASS（0.52s）** | 真实派发 `cron_triage.alert`：`event_type=cron_triage.alert`；顶层 `url` 与 `payload.triage_url` 均为 `https://apis.example.com/audit?tab=triage&run=trg_startup_orphan_5`；`payload.circuit_breaker_paused=true`、`payload.reason=circuit_breaker_paused`；`Notifications().ListDeliveries` 有 1 条成功投递审计行 |
| `internal/server/cron` `TestL06_ExecuteJobPanicCountsTowardCircuitBreaker` | **PASS（0.56s）** | 二轮已修 panic 路径保持闭合，未回归 |

**结论：L-06 CLOSED。** 启动孤儿清理与熔断/告警路径在最新 `HEAD` 上已形成完整闭环。

---

## 3. 19/19 发现项全量闭合矩阵

> 除 H-03 / M-05 / L-06 外，其余 16 项在二轮已以独立探针/测试 CLOSED；本轮在最新 `HEAD` 上运行完整 race suite（包含对应回归测试）并在前端 223 测试 / 构建中确认无回归。`3ef8a06` 未改动这些修复逻辑（仅动到共用 scheduler / notify 的停机上下文路径）。H-03、M-05、L-06 为三轮重新探针并经上节详述。

| 发现项 | 三轮判定 | 复测/复核依据 |
| --- | --- | --- |
| **C-01** | **CLOSED** | `MaskURL` 对非法 URL 返回 `[REDACTED_INVALID_URL]`；畸形 URL 无递归崩溃；sender 错误体、`RenderTemplate`、审批 hook、短 secret 路径回归测试 PASS（全量 race 中） |
| **H-01** | **CLOSED** | `fd20:ce::254`、`fd00:c1::a9fe:a9fe`、`64:ff9b::a9fe:a9fe`、`2002:a9fe:a9fe::1`、`2001::1`：均 `IsHardBlockedIP=true` / `ValidateResolvedIP → ErrBlockedIP`，无白名单绕过 |
| **H-02** | **CLOSED** | `CronJobs.Update` 仅更新配置；陈旧快照不覆盖 `enabled` / `consecutive_failures` / `last_error` / `last_run_*`；`RecordSkippedRun` 保留旧 `LastRunID` / `LastSeverity`；字段级原子写回通过 |
| **H-03** | **CLOSED** | 三轮 WAL 锁 + gated Mock 双路径 PASS；worker 必先退出后才允许关库；incomplete 时 `logger.Error`、跳过 `StoreClose`、返回非零错误（详 §2.1） |
| **M-01** | **CLOSED** | 通知 Sender 显式 `ProxyFunc` 返回 nil；`HTTP_PROXY` 设置下直连且 `proxyHits=0`；DNS 重绑定至 `169.254.169.254` 得 `ErrBlockedIP` |
| **M-02** | **CLOSED** | POST/PUT `debounce_sec` `0/-1/59/3601` 均 400；省略默认 300；`60..3600` 范围强校验 |
| **M-03** | **CLOSED** | `ListCronJobs` 解析 `LastRunID` 对应 run 的 `node_ids`；Out-of-scope 清空 `last_run_*`；节点收窄后 API 红队测试通过 |
| **M-04** | **CLOSED** | `createLatestRequestGuard.dispose()` 永久 latch；mutation 成功前 `cancelAll()`；mounted 检查；A→B drawer 旧 detail 防护；`onRunMutated` 守卫；复制 timer 当前 run 校验；223 前端测试 PASS |
| **M-05** | **CLOSED** | 9 个 Phase 3A 改动 `.tsx` 的 `sm:min-h` = 0；Chromium 640 / 767px = 44px，768px 起为 28px 最小值（详 §2.2） |
| **M-06** | **CLOSED** | `SetEnabled` 仅 SQL 看到 `enabled 0→1` 时清零失败；重复 `enabled=true` 保留 `failures=4`；`FenceJob → CancelJob → Delete → unfence` 与 `tryStartJob` 二次 DB/fence 校验封住 Tick/Trigger 删除 TOCTOU |
| **M-07** | **CLOSED** | 重复 JSON key、大小写键严格拒绝并降级；`OriginCronTriage` completed+healthy 且 0 条成功 L1 证据降级 `warning`；越界 `suggested_actions` 过滤；`TestEngine_M07...` PASS |
| **L-01** | **CLOSED** | `0.0.0.0/0`、`::/0`、公网段、过宽私网段均 `ErrInvalidCIDR`；仅接受合法私网 / 回环 / CGNAT / ULA 且掩码满足约束 |
| **L-02** | **CLOSED** | 短显式 secret（`qx`、`zy`、`wv`）与短 query 凭据（`token=q`、`secret=xy`、`sig=s` 等）均 `[REDACTED]`；POST/PUT 非空 secret 小于 8 字节 400 |
| **L-03** | **CLOSED** | `ListCronRuns` 的 Scope 过滤已下推为 SQLite `json_each` 子集 SQL（`json_valid`、`json_type='array'`、非空/类型检查）；520 条越权记录后仍返回 2 条历史合法运行 |
| **L-04** | **CLOSED** | 引擎 `filterSuggestedActionsByAllowedNodes` 与 MCP `filterSuggestedActionsByScope` 双重过滤；越界 `node_b` 已从 `suggested_actions` 移除 |
| **L-05** | **CLOSED** | `0 0 1 * */1` Vixie 语义下一次为 2 月 1 日；`5,55 1 * * *` DST 回拨日 10 分钟间隔被 `ErrIntervalTooShort` 拒绝；`*/15` 通过；运行时重解析失败自动禁用并发送 `cron_triage.alert` |
| **L-06** | **CLOSED** | 三轮同事务原子递增；4→5 原子 `enabled=0 / next_run_at=NULL / last_error='circuit_breaker_paused'`；启动后真实派发受信 `triage_url` 的 `cron_triage.alert`（详 §2.3） |
| **L-07** | **CLOSED** | PUT 修改 `channel_type` 时缺失新 `target` 直接 400；未提供新 secret 时清空旧 secret，不沿用旧类型凭据 |
| **L-08** | **CLOSED** | `TriggerAsync` 等待窗口结束仍未绑定 `triage_id` 时返回 `status:"queued"`；API 将 running/queued 映射为 202 |

**合计：19/19 CLOSED —— C 1/1、H 3/3、M 7/7、L 8/8。**

---

## 4. P3A-01 ～ P3A-08 门禁矩阵

| 门禁 | 判定 | 主要依据 |
| --- | --- | --- |
| **P3A-01** | **CLOSED** | C-01、H-01、M-01、L-01、L-02、L-07 全部 CLOSED；SSRF 跳转 / 私网白名单 / 脱敏 P3A-01 测试 PASS（全量 race） |
| **P3A-02** | **CLOSED** | HMAC、队列非阻塞、防抖 `60..3600`、4xx/5xx 重试通过；notify `-race -count=20` 233.405s PASS，0 FAIL / 0 DATA RACE |
| **P3A-03** | **CLOSED** | Migration 017 零丢数、外键检查/恢复与节点删除事务测试 PASS；禁改路径 diff 为空；`migrations.go` 相对二轮基线 blob 一致 |
| **P3A-04** | **CLOSED** | 15 分钟下限、单飞防重入、全离线零 LLM、Vixie/DST 校验及运行时重解析告警测试 PASS；H-02 / M-06 / L-05 CLOSED |
| **P3A-05** | **CLOSED** | L1 硬锁、低优先级槽位、5 次失败熔断主路径通过；L-06 已补齐启动孤儿失败路径，熔断全路径闭合 |
| **P3A-06** | **CLOSED** | M-07 severity Fail-Safe、critical-only Handoff、健康 GC 测试 PASS |
| **P3A-07** | **CLOSED** | 路由域隔离、能力前置、Scope 严滤、`suggested_actions` 过滤测试 PASS；M-03 / L-03 / L-04 CLOSED |
| **P3A-08** | **CLOSED** | H-03 三阶段停机强不变量、`ErrShutdownIncomplete` 门控、worker 退出后才关 SQLite；notify + cron `-race -count=20` 均 PASS |

**P3A 门禁：8/8 CLOSED。**

---

## 5. 最终门禁复测（`git archive HEAD` 隔离副本）

### 5.1 环境与副本

- WSL2 Linux ext4；Go `go1.27.5 linux/amd64`；Node `v24.19.0`；npm `11.17.0`。
- 源码为 `git archive HEAD` 导出的 `/home/ookami/apis-r3-gates-3ef8a06`，584 个文件，归档内 584/584 文件 blob SHA 与 HEAD tree 一致（`MISMATCH=0`）。全量 `go test -race -count=1 ./...` 与 notify/cron `-count=20` 均在该 pristine 副本（尚未加入任何 probe 文件）上执行；两者完成后才向该副本加入仅用于内嵌 FS 哈希校验的 `auditprobe/embedhash.go`。
- 前端依赖在 `web/` 下以 `npm ci --no-audit --no-fund` 安装（251 packages，exit 0）；随后运行 `npm test` 与 `npm run build`。

### 5.2 门禁结果

| 命令 / 验证 | 实测结果 |
| --- | --- |
| `go test -race -count=1 ./...` | **PASS**：29 个包中 27 个有测试包 `ok`（2 个 `[no test files]`）；**0 FAIL、0 DATA RACE**；196s，exit 0 |
| `go test -race -count=20 ./internal/server/notify/... ./internal/server/cron/...` | **PASS**：`notify 233.405s`、`cron 421.227s`；2/2 `ok`；**0 FAIL、0 DATA RACE**；总 422s，exit 0 |
| `cd web && npm test` | **PASS**：223 tests / 58 suites / 223 pass / 0 fail |
| `cd web && npm run build` | **PASS**：`tsc --noEmit` + Vite build 成功；2023 modules transformed；`web/dist` 3 个文件 |
| `CGO_ENABLED=0 go build -tags embed_web ./cmd/server` | **PASS**：静态 ELF，`ldd` → `not a dynamic executable` |
| `CGO_ENABLED=0 go build ./cmd/agent` | **PASS**：静态 ELF，`ldd` → `not a dynamic executable` |
| `web/dist` ↔ 内嵌 FS 逐文件 SHA-256 | **`EMBEDDED_FILES=3 DIST_FILES=3 MISMATCH=0`** |
| 内嵌哈希明细 | `assets/index-0OgYPM4T.js` `c00f003d236aff56c9285c2b983c64ac9b4d45ae763d15efbe57ae0565e70cda`；`assets/index-DUrMM-hR.css` `7e1a31baac535f12d3c9bb397e446562f372134cbfe22c2ee0890fb63cba885e`；`index.html` `0ee8e55b93c321c9614f6a5db8e013d09593ed5ccadbeb434f0279782cb7bf31` |
| 测试后原仓库状态（报告落盘前） | `git status --short` 0 行；`git diff --stat` 为空；HEAD 仍为 `3ef8a063…` |

### 5.3 原始摘要

```text
GO_FULL_RC=0 ELAPSED_SEC=196
TOTAL_PACKAGES=29
OK_LINES=27
FAIL_LINES=0
DATA_RACE_LINES=0

GO_COUNT20_RC=0 ELAPSED_SEC=422
OK_LINES=2
FAIL_LINES=0
DATA_RACE_LINES=0

tests 223 / suites 58 / pass 223 / fail 0
EMBEDDED_FILES=3 DIST_FILES=3 MISMATCH=0
```

---

## 6. 终审签发裁决

### **PASS — 可签发 v1.10.0**

- 二轮 OPEN 的 **H-03、M-05、L-06** 均已闭环，并以三轮同款对抗探针独立复测通过；
- **19/19 发现项 CLOSED**，**P3A-01～P3A-08 8/8 CLOSED**；
- 干净签发基线（`git status --short` 为空、§11.8 在 HEAD、禁改路径与 `migrations.go` 零变更、三条静态红线 0 命中）满足；
- WSL2 ext4 全量 `go test -race -count=1 ./...` 27/27 有测试包通过，0 FAIL / 0 DATA RACE；
- notify / cron `-race -count=20` 通过；`npm test` 223/223 与 `npm run build` 通过；
- 两个 `CGO_ENABLED=0` 构建均为静态 ELF；`web/dist` ↔ 内嵌 FS `EMBEDDED_FILES=3 DIST_FILES=3 MISMATCH=0`。

**未发现新的阻断项。** 本轮只读审计未修改业务代码，未创建 `v1.10.0` tag；可由发布流程在 `HEAD = 3ef8a063b0a3432c5a6604fffed1af91cdd8c114` 上签发。

---

## 附：本轮定向命令

```text
go test -race -count=1 -v -run 'TestH03_Round2|TestH03_ExecuteOrderedShutdown|TestL06_' \
  ./internal/server/notify ./internal/server/cron ./internal/server/store ./cmd/server
# PASS；notify 7.999s / cron 12.674s / store 1.585s / cmd/server 10.262s

go test -race -count=1 -v -run 'TestAuditR3_' ./cmd/server ./internal/server/store
# 本轮独立探针 PASS；exit 0
```
