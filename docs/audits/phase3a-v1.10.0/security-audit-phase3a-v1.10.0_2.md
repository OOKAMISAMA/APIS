# APIS Phase 3A（v1.10.0）二轮红队复审与签发裁决

| 项目 | 内容 |
| --- | --- |
| 复审日期 | 2026-12-25 |
| 复审对象 | `HEAD = ff9dc692994ab02272fdc2726e39ac9fd6268b03`（`main`，无 `v1.10.0` tag） |
| 对照基线 | `v1.9.0`；一审报告 `docs/security-audit-phase3a-v1.10.0.md`；`docs/design-phase3a-notify-cron.md` §11.7 |
| 复审方式 | 只读源码审阅；对 `git archive HEAD` 导出的 WSL2 Linux ext4 隔离副本运行测试及独立红队探针，探针仅写入隔离副本 |
| 最终裁决 | **BLOCK — 不可签发 v1.10.0** |

> 本报告落盘前，原仓库 `git status --short` 为空。本文件写入后工作树只会新增本报告文件本身；本轮审计未修改任何业务代码。基线、测试与探针均在 `git archive HEAD` 的隔离副本中进行。

---

## 0. 审计摘要

**当前 `HEAD` 不能签发 v1.10.0。**

一轮 19 个具名发现中，16 个 `CLOSED`，3 个仍 `OPEN`：

1. **H-03（高危，OPEN）**：`notify.Dispatcher.Shutdown` 在超时后仍可能在 `runWorker`（含内部 `persistDelivery`）存活时返回错误；`cmd/server/main.go` 只记录 warning 后继续执行 `st.Close()`。独立探针在慢 HTTP + SQLite 写锁及持久化门控两种路径中均确认 `Shutdown` 返回时 worker 仍存活；门控变体随后捕获到 `begin tx: sql: database is closed`。
2. **M-05（中危，OPEN）**：`TriageRunsTab.tsx` 在 Phase 3A 新增的“查看全部任务”按钮仍使用 `sm:min-h-0 md:min-h-[28px]`，在 640–767px 视口下 `min-height` 为 0、实际高度为 32px，违反 `<768px` 44px 触控底线。
3. **L-06（低危，OPEN，部分整改）**：panic 路径已正确计入连续失败；但启动时的 `MarkOrphanedRunningAsFailed` 仍只更新 `triage_runs`/`triage_executions`，不回写所属 cron job 的 `consecutive_failures`，孤儿失败路径仍不推进熔断。

对应门禁：**P3A-01～P3A-04、P3A-06、P3A-07 闭合；P3A-05、P3A-08 未闭合**。测试门禁全绿不能抵消仍未闭合的已知发现。

---

## 1. 干净签发基线与静态红线

### 1.1 基线核验（报告落盘前）

| 检查项 | 实测结果 | 判定 |
| --- | --- | --- |
| `git status --short` | 0 行（空） | PASS |
| `git rev-parse HEAD` | `ff9dc692994ab02272fdc2726e39ac9fd6268b03` | — |
| `docs/design-phase3a-notify-cron.md` 是否在 `HEAD` | 是；`git log -1 -- docs/design-phase3a-notify-cron.md` 为 `c8bb0e6`，§11.7 整改记录位于 L424–L447 | PASS |
| 一审报告是否在 `HEAD` | 是，`ff9dc69 docs(security): archive Phase 3A v1.10.0 round-1 red-team audit report` | PASS |
| `git diff --name-only v1.9.0...HEAD -- go.mod go.sum internal/protocol cmd/agent internal/agent internal/guard/l3 internal/server/ai/prefix_stability_test.go` | 空（0 行） | PASS |
| `git tag --points-at HEAD` / `git tag -l v1.10.0` | 均为空 | 候选提交 |
| 静态红线 1：`git grep -n "regexp" -- internal/server/guard/ internal/guard/` | 0 命中 | PASS |
| 静态红线 2：`git grep -n -E '"crypto/tls"|"net/http"' -- internal/agent/relay/ ':!internal/agent/relay/*_test.go'` | 0 命中 | PASS |
| 静态红线 3：`git grep -n -E 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/` | 0 命中 | PASS |

### 1.2 环境

- WSL2 Linux，根文件系统 `ext4`；Go `go1.27.5 linux/amd64`；Node v24.15.0。
- 源码来自 `git archive HEAD`，而非可能被修改的工作树。
- 全量测试、`notify` 20 次重复、前端测试/构建、`CGO_ENABLED=0` 构建均在该隔离副本执行。
- 自建探针（`auditprobe`、`r3audit_h03_test.go`）只写入隔离副本，未写入原仓库。

---

## 2. 未闭合项详述

### 2.1 H-03（OPEN，高）：慢 HTTP 超时后的 worker / `persistDelivery` 退出仍无保证

**代码位置与机制**

- `internal/server/notify/dispatcher.go:141-198`：`Shutdown` 第一阶段关闭队列等待 `d.wg`；ctx 到期后调用 `cancel()`，随后只等待固定 `shutdownAbortGrace`（2s）。若 worker 尚未退出，返回：

  ```text
  notify dispatcher drain timed out and worker did not exit within 2s: context deadline exceeded
  ```

- `cmd/server/main.go:256-263`：通知 dispatcher 的关闭在 defer 中执行，`Shutdown` 返回错误时只 `logger.Warn(...)`。
- `cmd/server/main.go:177-181`：更早注册的 `defer st.Close()` 位于该 defer 之后（LIFO），即 warning 之后仍会关闭 SQLite。
- `cmd/server/main.go:559-574` 为 HTTP、Cron 设置了独立的 8s 预算，但没有在 notify `Shutdown` 超时后阻止 SQLite 关闭。
- `internal/server/cron/scheduler.go:305-357` 同样在 `ctx.Done()` 时直接返回 `ctx.Err()`，不会强制等待全部 goroutine 退出。主程序依然仅记录 warning 后继续关闭。

**独立探针 1：慢 HTTP + SQLite WAL 写锁**

在隔离副本内新增 `TestR3AuditH03_SlowHTTPTimeoutStillLeavesWorkerAliveBeyondGrace`：

1. 启动一个挂起的本地 HTTP 上游；
2. 订阅渠道，触发 `cron_triage.alert`，等待上游收到请求；
3. 用第二个 SQLite 连接持有 WAL 写事务（`BEGIN IMMEDIATE`），使取消后的 `persistDelivery` 阻塞；
4. 以 100ms ctx 调用 `Shutdown`，保留生产默认 2s grace。

实测输出：

```text
R3_H03_PHASE slow_http_persist_blocked shutdownErr=notify dispatcher drain timed out and worker did not exit within 2s: context deadline exceeded elapsed=2.102...
R3_H03_PHASE worker_alive_after_shutdown_return=true
R3_H03_PHASE stClose_returned_while_worker_still_in_persist=true closeErr=<nil>
```

即 `Shutdown` 返回错误时 worker 仍存活，而随后 `st.Close()` 已在 worker 尚未退出时返回。该次探针在释放写锁后，已经进入事务的 in-flight 查询仍完成了；但这只说明该次连接的偶然结果，不能证明“先退出再关闭”的不变量成立。

**独立探针 2：持久化门控到 `st.Close()` 之后**

在隔离副本内新增 `TestR3AuditH03_GatedPersistAfterShutdownCapturesDatabaseClosed`，用测试 store 包装在 `RecordDeliveryResult` 真正进入 SQLite 前设置门控，模拟 `persistDelivery` 起点超过 2s grace：

```text
R3_H03_GATE shutdownErr=notify dispatcher drain timed out and worker did not exit within 2s: context deadline exceeded elapsed=2.102...
R3_H03_GATE worker_in_persist_before_stClose=true
R3_H03_GATE worker_alive_after_shutdown_return=true
R3_H03_GATE stClose_returned_while_worker_in_persist err=<nil>
R3_H03_GATE persist_error_after_stClose="begin tx: sql: database is closed"
```

**结论**：修复后的实现只改善了正常耗尽路径和两阶段排空，但没有建立“超时后 worker 必已彻底退出，才执行 `st.Close()`”的强不变量。慢 HTTP 触发超时并 `workerCancel()` 后，如果 `persistDelivery` 慢于 grace，worker 仍在关闭流程中继续运行；`database is closed` 竞态仍然存在。现有 `TestH03_TwoPhaseBoundedDrainAndTimeoutAbort` 只覆盖了取消后立即退出/persist 很快完成的路径，不能证明该缺口已闭合。**H-03 仍 OPEN。**

### 2.2 M-05（OPEN，中）：新 `TriageRunsTab` 清除筛选按钮在 640–767px 不达 44px

`web/src/pages/audit/TriageRunsTab.tsx:270-280`（由 Phase 3A 提交 `62d2531` 新增）的“查看全部任务”按钮：

```text
className="min-h-[44px] gap-1 border-blue-500/40 text-xs sm:min-h-0 md:min-h-[28px]"
```

- `web/src/components/ui/button.tsx:23`：`size="sm"` 的基准高度为 `h-8`（32px）。
- 构建产物确认 `.sm\:min-h-0{min-height:0}` 位于 `@media(min-width:640px)`；`md:min-h-[28px]` 只在 768px 及以上生效。
- 因此在 **640–767px** 区间，`min-h-[44px]` 被 `sm:min-h-0` 撤销，按钮实际只有 32px。
- `git diff v1.9.0...HEAD -- 'web/src/**/*.tsx'` 新增行中仅此一处 `sm:min-h` 残留。

补充：`ServiceTokensSection`（4 处）与 `TriageHandoffCard`（2 处）等 Phase 3A 触碰文件里还有 v1.9.0 就已存在的同类 `sm:min-h` 存量（`git blame` 均早于 v1.9.0）。它们不是 Phase 3A 新增回归，不计入上述新缺陷；但如果按“Phase 3A 改动组件全量”口径，同样未清理干净。

**M-05 仍 OPEN。**

### 2.3 L-06（OPEN，低，部分整改）：启动孤儿清理仍不计入连续失败

- `internal/server/store/sqlite_triage.go:868-922` 的 `MarkOrphanedRunningAsFailed` 仍只执行：
  - `UPDATE triage_executions ... WHERE status='running'`
  - `UPDATE triage_runs ... WHERE status='running'`
- 没有更新 `cron_triage_jobs.consecutive_failures`、`last_error` 或熔断状态。
- `cmd/server/main.go:189-193` 在启动时调用该函数；之后没有补记失败。
- 本轮改动仅将 panic 恢复路径接入 `handleJobFailure`，未修改孤儿清理 SQL。

独立探针（创建 running 的 cron run，调用孤儿清理后读取所属 job）：

```text
L06.ORPHAN_AFTER_CLEANUP consecutive_failures=0 last_error="" enabled=true
```

即由服务器崩溃中断的巡检仍不会推进“连续 5 次失败自动暂停”的熔断门槛。**L-06 仍 OPEN（残余）**；`handleJobFailure`/panic 子项已修复不改变该裁决。

---

## 3. 全量闭合矩阵（C / H / M / L）

| 项 | 判定 | 二轮复测证据 |
| --- | --- | --- |
| **C-01** | **CLOSED** | `MaskURL` 对非法 URL 直接返回 `[REDACTED_INVALID_URL]`；`RedactText("http://x/%s")`、`http:///x`、`http://x:abc/`、`http://[::1` 探针均无递归崩溃；上游 502 错误体、`RenderTemplate`、`NewExternalApprovalPendingNotifyHandler` 应试均无崩溃且安全脱敏。 |
| **H-01** | **CLOSED** | 探针实测 `fd20:ce::254`、`fd00:c1::a9fe:a9fe`、`64:ff9b::a9fe:a9fe`、`2002:a9fe:a9fe::1`、`2001::1`：Strict 无白名单与 `fd00::/8` 白名单下均 `IsHardBlockedIP=true`、`ValidateResolvedIP → ErrBlockedIP`。 |
| **H-02** | **CLOSED** | `CronJobs.Update` 仅更新配置；陈旧快照更新后探针仍为 `enabled=false, failures=5, last_error=circuit_breaker_paused`；`RecordSkippedRun` 保留上次 `LastRunID/LastSeverity`；运行态写回已改为字段级原子 SQL，`UpdateRunState` 无非测试调用方。 |
| **H-03** | **OPEN** | 见 §2.1：`Shutdown` 超时返回时 worker 仍存活，`st.Close()` 已在 worker 退出前返回；门控变体捕获 `database is closed`。 |
| **M-01** | **CLOSED** | 先设置 `HTTP_PROXY/HTTPS_PROXY/ALL_PROXY`；通知 Sender 直连成功且 `proxyHits=0`；解析到 `169.254.169.254` 的 DNS 重绑定尝试返回 `ErrBlockedIP`。 |
| **M-02** | **CLOSED** | POST/PUT 对 `debounce_sec=0/-1/59/3601` 均返回 400；省略时默认 300；`60..3600` 范围由 `validateNotificationDebounceSec` 强制。 |
| **M-03** | **CLOSED** | `ListCronJobs` 解析 `LastRunID` 对应 run 的 `node_ids`，Out-of-scope 时清空 `last_run_*`；收窄节点后的 API 红队测试通过。 |
| **M-04** | **CLOSED** | `createLatestRequestGuard.dispose()` 为永久 latch；mutation 成功后写入状态前 `cancelAll()`，并补齐 mounted 检查；`resolveDrawerActiveDetail` 防 A→B 首帧脏 detail；`onRunMutated` 在 `shouldApplyTriageDrawerMutation` 之后调用；复制定时器也校验当前 run；前端 223 tests 通过。 |
| **M-05** | **OPEN** | `TriageRunsTab` 新增“查看全部任务”按钮在 640–767px 被 `sm:min-h-0` 撤销至 32px；见 §2.2。 |
| **M-06** | **CLOSED** | `SetEnabled` 仅在 SQL 看到 `enabled 0→1` 时清零失败；探针重复 `enabled=true` 保持 `failures=4`；`FenceJob → CancelJob → Delete → unfence` 加 `tryStartJob` 二次 DB/fence 校验，封住 Tick/TriggerAsync 删除 TOCTOU；相关测试 PASS。 |
| **M-07** | **CLOSED** | `{"severity":"critical","severity":"healthy"}`、`{"SEVERITY":"healthy"}`、`{"Severity":"healthy"}` 均解析为 `warning`；`OriginCronTriage` 在 completed+healthy 且 0 条成功 L1 证据时降级 `warning`；越界 `suggested_actions` 被过滤，`TestEngine_M07...` PASS。单字段 `{"severity":"healthy"}` 在解析层仍为 healthy 属预期，最终由引擎证据门禁降级。 |
| **L-01** | **CLOSED** | `0.0.0.0/0`、`::/0`、公网段、过宽私网段均 `ErrInvalidCIDR`；仅接受合法私网/回环/CGNAT/ULA（且掩码满足约束）。 |
| **L-02** | **CLOSED** | 短显式 secret（如 `qx`、`zy`、`wv`）与 `token=q`、`secret=xy`、`sig=s` 等短 query 凭据均替换为 `[REDACTED]`；Sender 502 体经 `RenderTemplate` 产生的 `RedactSecrets` 后同样脱敏；POST/PUT 非空 secret 小于 8 字节均 400。 |
| **L-03** | **CLOSED** | `ListCronRuns` 的 Scope 过滤已下推为 SQLite `json_each` 子集 SQL（`json_valid`、`json_type='array'`、非空及类型检查）；520 条更新越权记录后仍准确返回 2 条历史合法运行。 |
| **L-04** | **CLOSED** | 引擎 `filterSuggestedActionsByAllowedNodes` 与 MCP `filterSuggestedActionsByScope` 双重过滤；越界 `node_b` 已从 `suggested_actions` 移除。 |
| **L-05** | **CLOSED** | `0 0 1 * */1` 按 Vixie 语义下一次为 2 月 1 日；`5,55 1 * * *` 在 America/New_York DST 回拨日产生 10 分钟间隔被 `ErrIntervalTooShort` 拒绝；`*/15` 通过；运行时重解析失败自动禁用并发送 `cron_triage.alert` 的测试 PASS。 |
| **L-06** | **OPEN** | panic 路径已计入熔断；启动孤儿清理仍只改 run 状态，不增加 cron job 的 `consecutive_failures`；探针结果为 `consecutive_failures=0, last_error=""`。 |
| **L-07** | **CLOSED** | PUT 变更 `channel_type` 时缺失新 `target` 直接 400；未提供新 secret 时清空旧 secret，不沿用旧类型凭据；相关 API 测试 PASS。 |
| **L-08** | **CLOSED** | `TriggerAsync` 在等待窗口结束仍未绑定 `triage_id` 时返回 `status:"queued"`；API 将 running/queued 映射为 202；相关定向测试 PASS。 |

**合计：19 项中 16 项 CLOSED，3 项 OPEN（H-03、M-05、L-06）。**

---

## 4. P3A-01 ～ P3A-08 门禁矩阵

| 门禁 | 判定 | 主要依据 |
| --- | --- | --- |
| **P3A-01** | **CLOSED** | C-01、H-01、M-01、L-01、L-02、L-07 已闭合；SSRF 跳转/私网白名单/脱敏 P3A-01 测试 PASS。 |
| **P3A-02** | **CLOSED** | HMAC、队列非阻塞、防抖 `60..3600`、4xx/5xx 重试通过；`go test -race -count=20 ./internal/server/notify/...` 20/20 通过。 |
| **P3A-03** | **CLOSED** | Migration 017 零丢数、外键检查/恢复与节点删除事务测试 PASS；禁改路径 diff 为空。 |
| **P3A-04** | **CLOSED** | 15 分钟下限、单飞防重入、全离线零 LLM、Vixie/DST 校验及运行时重解析告警测试 PASS。 |
| **P3A-05** | **OPEN** | L1 硬锁、低优先级槽位、熔断主路径通过；但 L-06 启动孤儿失败路径仍未计入连续失败，熔断门禁未全路径闭合。 |
| **P3A-06** | **CLOSED** | M-07 严重度 Fail-Safe、critical-only Handoff、健康 GC 测试 PASS。 |
| **P3A-07** | **CLOSED** | 路由域隔离、能力前置、Scope 严滤、`suggested_actions` 过滤测试 PASS；M-03/L-03/L-04 已闭合。 |
| **P3A-08** | **OPEN** | `Shutdown` 超时后 worker 仍可存活，随后 `st.Close()` 仍执行；H-03 未闭合。 |

注：M-05 是跨门禁的 Lane 4 前端验收项，不改变上述 P3A-01～08 文本定义，但其本身是独立发布阻断项。

---

## 5. 最终门禁实测

均在 WSL2 Linux ext4 的干净导出副本上执行：

| 命令 / 验证 | 结果 |
| --- | --- |
| `go test -race -count=1 ./...` | **PASS**：27/27 有测试的包 `ok`，0 FAIL，0 DATA RACE，exit 0 |
| `go test -race -count=20 ./internal/server/notify/...` | **PASS**：`ok ... 98.636s`，exit 0，0 DATA RACE；`notify_test.go:627` 20/20 零抖动 |
| 定向复测 31 个 P3A/整改用例 | **31 PASS / 0 FAIL** |
| `cd web && npm test` | **PASS**：223/223 tests、58 suites、0 fail |
| `cd web && npm run build` | **PASS**：`tsc --noEmit` + Vite 构建成功 |
| `CGO_ENABLED=0 go build -tags embed_web ./cmd/server` | **PASS**：静态 ELF，`ldd` = not a dynamic executable |
| `CGO_ENABLED=0 go build ./cmd/agent` | **PASS**：静态 ELF，`ldd` = not a dynamic executable |
| `web/dist` ↔ 内嵌 FS 逐文件 SHA-256 | **`EMBEDDED_FILES=3 DIST_FILES=3 MISMATCH=0`** |
| 原仓库工作树复查（报告写入前） | `git status --short` 仍为空 |

---

## 6. 最终结论与签发条件

**最终裁决：BLOCK — 当前 `HEAD=ff9dc69…` 不具备签发 v1.10.0 的条件。**

全部门禁命令虽为绿色，但测试集未覆盖上述三个缺口；不能用“测试全绿”替代闭合判断。复签前至少须完成：

1. **H-03**：`Shutdown` 超时后必须确保 worker（含 `persistDelivery`）彻底退出才允许 `st.Close()`；超时后应阻塞等待或进程级终止，而不能仅 warning 后继续关闭存储。Cron `Shutdown` 应采用同等强约束。
2. **M-05**：清理 `TriageRunsTab` 新增按钮的 `sm:min-h-0`，统一改为 `md:` 断点并在 `<768px` 保持 44px 热区；建议同时清理改动文件中的同类存量。
3. **L-06**：启动孤儿清理必须回写所属 cron job 的连续失败计数并触发熔断/告警；补充对应回归测试。

修复上述事项后须重新执行本轮全部门禁与针对 H-03 超时路径的探针，再行签发。在此之前不得创建 `v1.10.0` tag。
