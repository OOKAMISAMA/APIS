# APIS Phase 3A（v1.10.0）发版前红队安全审计报告

| 项目 | 内容 |
| --- | --- |
| 审计日期 | 2026-12-25 |
| 审计对象 | `HEAD = 62d2531fcf5dac9c6072f87e984e33ce3d555671`（`main`，尚无 `v1.10.0` tag） |
| 对照基线 | `v1.9.0`（`v1.9.0...HEAD` 共 64 个文件变更） |
| 审计依据 | `docs/design-phase3a-notify-cron.md`（含 §11 对齐注记）、`AGENTS.md`、`.agents/rules/go-backend.md`、`.agents/rules/web-frontend.md` |
| 审计方式 | 只读源码审阅；在 `git archive HEAD` 的 WSL2 ext4 / Windows 隔离副本中运行测试与自建红队探针 |
| 最终裁决 | **BLOCK — 不可签发 v1.10.0** |

> 本报告写入后，工作树会新增本报告文件本身；所有测试、构建与探针均针对 `git archive HEAD` 导出物，不针对未提交业务代码，也不修改业务代码。

---

## 0. 审计摘要

当前 `HEAD` 不能签发。即使忽略“工作树不干净”和通知单测抖动两项独立门禁失败，仍有以下直接阻断项：

1. **严重 C-01：脱敏函数无限递归。** `notify.RedactText("http://x/%s")` 在 WSL2 探针中触发 Go runtime `fatal error: stack overflow`，`recover()` 无法拦截，可打崩整个服务端进程。
2. **高危 H-01：IPv6/NAT64 元数据地址可绕过“永久硬拦截”。** `64:ff9b::a9fe:a9fe` 在无白名单的 `PolicyStrict` 下直接通过；配置 `fd00::/8` 白名单后 GCP `fd20:ce::254` 与 OCI `fd00:c1::a9fe:a9fe` 均可通过。
3. **高危 H-02：旧快照全列写回。** Cron PUT / 调度器重叠路径可覆盖刚写入的熔断暂停、`last_run_*` 与 `consecutive_failures`，使自动熔断被撤销。
4. **高危 H-03：停机并非严格排空。** `notify.Dispatcher.Shutdown` 取消 worker 而不消费队列；超时后 `main` 仍继续关闭 SQLite，存在 `database is closed` 竞态窗口。
5. **门禁失败：** WSL2 `go test -race -count=1 ./...` 为 26 包通过、1 包失败（`internal/server/notify`，`notify_test.go:627`）；定向 10 次循环 9 次通过、1 次失败。
6. **基线不干净：** 审计开始时 `git status --short` 为 `?? docs/design-phase3a-notify-cron.md`，该设计规范并非 HEAD 已提交内容。

---

## 1. 干净签发基线与静态红线

### 1.1 基线核对结果

| 检查命令 / 项目 | 实测结果 | 判定 |
| --- | --- | --- |
| `git status --short` | 仅 `?? docs/design-phase3a-notify-cron.md` | **FAIL：不满足“为空”** |
| `git diff --stat` / `git diff --cached --stat` | 均为空 | PASS：已跟踪文件与 HEAD 一致 |
| `git diff --name-only v1.9.0...HEAD -- go.mod go.sum internal/protocol cmd/agent internal/agent internal/guard/l3 internal/server/ai/prefix_stability_test.go` | 空 | **PASS：零改动** |
| `git grep -n "regexp" -- internal/server/guard/ internal/guard/` | 0 命中 | PASS |
| `git grep -n -E '"crypto/tls"|"net/http"' -- internal/agent/relay/ ':!internal/agent/relay/*_test.go'` | 0 命中 | PASS |
| `git grep -n -E 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/` | 0 命中 | PASS |
| `git tag --points-at HEAD` | 空（尚无 `v1.10.0` tag） | 仅候选提交 |
| 设计规范 `docs/design-phase3a-notify-cron.md` | 未跟踪，不在 HEAD | §11 只能作为本次提供的规范文本，不能作为已提交契约基线 |

### 1.2 方法与环境

- 使用 `git archive HEAD` 生成源码归档，分别在 WSL2 `/home/ookami/...`（ext4，`df -hT` 为 ext4）与 Windows 临时目录展开；没有在原工作树执行会生成 `web/dist` 的构建。
- WSL2：Go `go1.27.5 linux/amd64`；Node v24.15.0（安装于隔离目录）。Windows：Node v24.15.0。
- 自建探针仅加入隔离副本的 `auditprobe*/` 目录，用 `go run` 运行；未写入原仓库。
- 测试、探针完成后再核对原仓库：`git diff --stat`、`git diff --cached --stat` 仍为空。

---

## 2. 分级审计发现

### 2.1 严重

#### C-01 脱敏函数无限递归，可导致整个 APIS 进程 `fatal error: stack overflow`

**位置**

- `internal/server/notify/redact.go:78-83`：`MaskURL` 在 `url.Parse` 失败或 `u.Host == ""` 时调用 `RedactText(trimmed)`。
- `internal/server/notify/redact.go:148-154`：`RedactText` 用 `https?://...` 正则再次命中同一字符串并回调 `MaskURL`。

**实测证据**

WSL2 Go 探针调用 `notify.RedactText("http://x/%s")`：

```text
runtime: goroutine stack exceeds 1000000000-byte limit
fatal error: stack overflow
```

原因是 `url.Parse("http://x/%s")` 返回非法 URL 转义错误，`MaskURL` 回退到 `RedactText`，而 `RedactText` 的正则再次匹配同一 URL，形成无限互递归。该错误是 Go runtime fatal，`recover()` 无法拦截。

**可达路径**

1. `internal/server/notify/sender.go:177-182`：任意上游 4xx/5xx 响应体经 `strings.TrimSpace(string(bodyBytes))` 送入 `RedactText`。Webhook 返回正文 `http://x/%s` 即触发。
2. `internal/server/api/notifications.go:188-196`：`NewExternalApprovalPendingNotifyHandler` 在入队前执行 `notify.RedactText(exec.Command)`（第 193 行）。`internal/server/execbus/bus.go:332-339` 对任意 `pending_approval` 调用该钩子，**不要求已配置任何订阅通知渠道**。
3. 自建探针用 `guard.NewDefault().Evaluate("systemctl restart nginx # http://x/%s")` 得到 `LEVEL=L2, RULE=L2_ARG_NOT_ALLOWED`。具备 `exec:propose` 的 Service Token 提交 L2 `apis_oob` 审批即可在审批通知阶段触发服务端崩溃。
4. `internal/server/notify/templates.go:133` 在模板渲染时还会再次对命令预览调用 `RedactText`，扩大触发面。

**影响**

服务端整进程退出（DoS），不依赖任何已启用的通知渠道；现有 `safeHandleEvent` 的 `recover` 对 runtime stack overflow 无效。

**测试缺口**

现有 P3A-01 脱敏用例只覆盖格式正常的 URL（`internal/server/notify/notify_test.go:280-382`），没有畸形 URL 递归用例，因此该回归测试为 PASS 并不能证明脱敏安全。

**修复建议**

彻底切断 `MaskURL ↔ RedactText` 互递归：解析失败时返回固定占位符，不再把原串送回 `RedactText`；增加 `http://x/%s`、`http:///x`、`http://x:abc/` 等进入 sender 与审批钩子的回归测试。

---

### 2.2 高危

#### H-01 IPv6 云元数据与 NAT64 映射地址仍可绕过“永久硬拦截”

**位置**

- `internal/server/ai/netguard/policy.go:107-117`：`hardBlockedPrefixes` 只含 `169.254.0.0/16`、`100.100.100.200/32`、`fe80::/10`、`fd00:ec2::254/128` 等，缺少 GCP/OCI 的 IPv6 元数据地址。
- `internal/server/ai/netguard/policy.go:225-234`：`IsPrivateOrSpecialIP` 只认 loopback、RFC1918、ULA、CGNAT。
- `internal/server/ai/netguard/policy.go:576-604`：`ValidateResolvedIP` 先检查硬黑名单，再检查私网/白名单。
- `internal/server/notify/sender.go:88-100`：通知 Sender 以 `PolicyStrict`、`ProviderTypeOpenAI` 使用该 netguard。

**实测证据**

用 `netguard.NewValidator(netguard.PolicyStrict, store.ProviderTypeOpenAI, ...)` 调用 `ValidateResolvedIP`：

| 地址 | `IsHardBlockedIP` | Strict 无白名单 | 白名单 `fd00::/8` |
| --- | --- | --- | --- |
| `169.254.169.254` | true | blocked（ErrBlockedIP） | blocked |
| `fe80::1` | true | blocked（ErrBlockedIP） | blocked |
| `fd20:ce::254`（GCP IPv6 metadata） | false | blocked（私网不允许） | **allowed** |
| `fd00:c1::a9fe:a9fe`（OCI IPv6 metadata） | false | blocked（私网不允许） | **allowed** |
| `64:ff9b::a9fe:a9fe`（NAT64 → 169.254.169.254） | false | **allowed（`strictErr=<nil>`）** | allowed |
| `2002:a9fe:a9fe::1`（6to4 内嵌 IMDS） | false | **allowed（`strictErr=<nil>`）** | allowed |

地址来源已核对官方文档：

- GCP metadata IPv6 endpoint：<https://docs.cloud.google.com/compute/docs/metadata/overview>（`http://[fd20:ce::254]/computeMetadata/v1`）
- OCI metadata IPv6 endpoint：<https://docs.oracle.com/en-us/iaas/Content/Compute/Tasks/gettingmetadata.htm>（`fd00:c1::a9fe:a9fe`）

**影响**

在启用 NAT64/6to4 或允许 ULA IPv6 白名单的宿主机上，通知 Webhook 可访问云元数据服务，获取实例凭据。`PolicyStrict` 无白名单时 `64:ff9b::a9fe:a9fe` 直接放行，违反“IMDS/link-local 永久硬拦截不可豁免”的核心不变量。

`netguard` 属于 v1.9.0 已有代码（不在本次 diff 的禁改/变更清单中），但 P3A-01 的硬拦截断言直接依赖它，新通知出站路径继承该缺口，发版前必须修复。

**修复建议**

将 GCP/OCI IPv6 元数据地址加入 Layer 1 永久硬黑名单；对 NAT64（`64:ff9b::/96`）、6to4（`2002::/16`）等内嵌 IPv4 的 IPv6 前缀做拒绝，或解嵌 IPv4 后重新过完整策略；补对应单测。禁止仅在 IPv4 上做严格校验。

#### H-02 陈旧快照全列写回，可撤销熔断、覆盖 `last_run_*` 与失败计数

**位置与机制**

- Cron PUT 在 `internal/server/api/cron.go:332` 先读取 `existing`，随后才解析、校验请求；`internal/server/api/cron.go:429-440` 以旧 `existing.Enabled` / `existing.ConsecutiveFailures` / `existing.LastError` 构造写回记录；`internal/server/api/cron.go:448-472` 调 `Update`；`internal/server/store/sqlite_cron.go:234-269` 无条件写回 `enabled`、`consecutive_failures`、`last_error`、`next_run_at`。注释声称 `*bool` 防止并发覆盖，但它只解决“未传 enabled 被解析成 false”，不能解决旧快照丢失更新。
- `internal/server/cron/scheduler.go:425` 一次 `ListDue` 返回 `job` 快照；`internal/server/cron/scheduler.go:470-485` 在发现 in-flight 后用快照中的旧 `ConsecutiveFailures` / `LastRunID` / `LastSeverity` / `LastError` 写 `skipped_overlap`；`internal/server/cron/scheduler.go:496-505` 正常推进 `next_run_at` 时同样写回旧状态；`internal/server/store/sqlite_cron.go:353-381` 的 `UpdateRunState` 无条件覆盖所有运行态列。
- 完成路径 `internal/server/cron/scheduler.go:789-797` 写入 `ConsecutiveFailures=0` / 新的 `LastRunID`、`LastRunStatus`、`LastSeverity` 后，`internal/server/cron/scheduler.go:803-815` 的 optional handoff / 告警可能持续数秒；`internal/server/cron/scheduler.go:689` 的 `finishRunningJob` defer 才移除 in-flight。该窗口足以出现“完成写回之后又被旧快照覆盖”。

**可构造时序**

1. PUT / Tick 在 `:332` / `:425` 读到 `enabled=true, consecutive_failures=4`（或旧的 `LastRunID`、`LastSeverity`）。
2. 调度器第 5 次失败写入 `enabled=false, consecutive_failures=5, last_error=circuit_breaker_paused`，或旧轮次完成写入 `consecutive_failures=0, completed, healthy`。
3. PUT / `skipped_overlap` 使用旧快照整列写回，恢复 `enabled=true` 或回退计数、丢失新 status/severity。

**影响**

自动熔断暂停可被并发编辑撤销；刚完成清零的失败计数被回退；成功完成被记为 `skipped_overlap`；critical/warning 的 `last_severity` 丢失。`go test -race` 检测不到这种逻辑丢失更新，现有测试也没有覆盖并发交错。它是 P3A-05 熔断保证不成立的原因之一。

**修复建议**

将“配置字段更新”与“运行态更新”拆为不同 SQL 方法；PUT 不得写回 `enabled`（除非显式状态迁移）、`consecutive_failures`、`last_error`、`next_run_at`、`last_run_*`；使用字段级 UPDATE、版本号/CAS，或单条带条件的原子状态迁移；`skipped_overlap` / 推进 `next_run_at` 只能更新对应字段。补并发交错测试。

#### H-03 停机并非“严格完全排空”：Dispatcher 取消而非排空，超时后仍继续关闭 SQLite

**位置与机制**

- `internal/server/notify/dispatcher.go:139-160`：`Shutdown` 置 `stopped=true` 后立即调用 `cancel()`，只等 worker 退出。
- `internal/server/notify/dispatcher.go:358-381`：`runWorker` 在 `ctx.Done()` 时直接 `return`，不消费 `d.queue`。
- `internal/server/notify/dispatcher.go:412-415`、`497-522`：处理中事件、重试 backoff 遇到 ctx 取消直接返回。
- `internal/server/notify/dispatcher.go:169-180`：`Emit` 释放 `stateMu` 后再发送；与 Shutdown 并发时可能在 stopped 置位后仍返回 true，但 worker 已退出。
- `internal/server/notify/dispatcher.go:579-581`：`persistDelivery` 使用 `context.WithoutCancel` + 5 秒，可在 worker ctx 取消后继续写 SQLite。
- `cmd/server/main.go:251-258`：`notifyDispatcher.Shutdown(shutCtx)` 超时只记录 warning，不中止关闭流程；`cmd/server/main.go:177-181` 的 `st.Close()` 之后仍会执行，形成 `database is closed` 竞态窗口。
- `internal/server/cron/scheduler.go:272-316`：逐个 in-flight 任务调用 `engine.CancelRun`，每次上限 5 秒，循环内部不检查总 ctx；`cmd/server/main.go:557-564` 让 HTTP drain 与 Scheduler Shutdown 共用同一个 10 秒 ctx，随后 `cmd/server/main.go:469-475` 的 defer 另有一个 5 秒上下文再次调用 Shutdown。
- `internal/server/api/security_notify_cron_test.go:1571-1605` 只是手工复制正常顺序，未覆盖超时、慢发送、多 in-flight 或真实 `main.run()` 的 defer 链。

**影响**

正常快路径顺序正确（HTTP Shutdown → Cron Shutdown → apiSrv → execBus → triageEngine → Dispatcher → Hub → SQLite），但严格语义不成立：

- 已接受但队列中的通知（cron alert、node-offline、approval-pending）会被丢弃，与 `cmd/server/main.go:247-249` 注释及设计“完全排空”不符；
- Shutdown 超时或取消后 worker 仍可能存活并写库，随后 store 被关闭，出现 `database is closed` 或写入失败竞态；
- Cron 多 in-flight 时逐个 Cancel 可消耗超过停机预算，共享 ctx 被 HTTP drain 用尽后只剩补救窗口。

**修复建议**

先停止接收新事件，再在总时间预算内等待队列/在途 worker 退出，最后取消；Shutdown 超时不得继续关闭 SQLite（阻塞等待或进程级终止）。Cron Shutdown 应使用单独的剩余预算、循环中检查 ctx，并并发取消多个 in-flight，避免逐个串行等待 5 秒。补慢发送、超时、多 in-flight 测试。

---

### 2.3 中危

#### M-01 系统代理路径存在 DNS 重绑定 TOCTOU

- `internal/server/ai/netguard/client.go:125-128` 默认 `proxyFunc = ProxyFromEnvironment`；通知 Sender 未覆盖 `ProxyFunc`（`internal/server/notify/sender.go:88-100`）。
- `internal/server/ai/netguard/client.go:258-284` 代理路径仅做本地 DNS 预检，随后把域名交给代理重新解析；本地预检 → 代理实际解析之间可发生 DNS 重绑定。
- 直连路径（`client.go:298-330` 解析后拨号已校验的字面量 IP）是安全的；但通知测试在 `internal/server/notify/notify_test.go:153`、`:420` 等均把 `ProxyFunc` 设为 `nil,nil`，代理路径零覆盖。
- 影响：部署环境设置 `HTTP(S)_PROXY` 时，SSRF 域名可先解析为公网通过本地校验，再由代理解析到 IMDS/私网。

**建议**：通知出站禁用隐式系统代理，或在代理路径同样固定已校验 IP / 由可信代理代做并校验。补 `HTTP_PROXY` 存在时的 DNS 重绑定测试。

#### M-02 `debounce_sec=0` 可关闭强制节点防抖

- `internal/server/api/notifications.go:816-824` 显式允许 `sec == 0` 并返回 nil。
- `internal/server/notify/dispatcher.go:440` 仅在 `ch.DebounceSec > 0` 时检查防抖。
- `docs/design-phase3a-notify-cron.md:43` 将节点状态告警 300 秒防抖列为强制不变量，§3.2 规定范围 60..3600 秒。
- 影响：管理员可把渠道防抖完全关闭，与“节点状态告警强制启用防抖”冲突。

**建议**：API 拒绝 `debounce_sec=0`（或修改规范明确允许），并补默认值/边界测试。

#### M-03 P3A-07 Scope 收窄后仍泄露隐藏运行的 `last_run_*` 元数据

- `internal/server/mcp/service.go:1316-1330`：`ListCronJobs` 只检查**当前** `job.NodeIDs()` 是否 scope 子集，随后原样输出 `LastRunStatus` / `LastSeverity` / `LastRunAt`（DTO 字段定义见 `service.go:303-305`）。
- `internal/server/api/cron.go:462-464`：管理员把 job 的 `node_ids` 从 `[node_a,node_b]` 收窄为 `[node_a]` 时保留旧 `LastRun*`。
- `internal/server/mcp/service.go:1427-1430`：`ListCronRuns` 却按单次 run 的 `NodeIDsJSON` 过滤；跨节点历史运行会被隐藏。
- 自建探针（`:memory:` store，先创建 `[node_a,node_b]` 任务再收窄到 `[node_a]`，token scope 为 `[node_a]`）输出：

```text
visibleJobs=1 job=crn_scope_leak last_run_status=completed last_severity=critical last_run_at_zero=false visibleRuns=0
```

**影响**：已隐藏的跨 Scope 运行仍通过任务的 `last_run_*` 泄露严重度、状态、时间（无 summary/命令输出）。需要管理员先收窄节点集合才会出现，属于 Scope 边界残留。

**修复**：从外部 DTO 去除 `LastRun*`，或返回前校验 `LastRunID` 对应 run 的 `NodeIDsJSON ⊆ scope`；或改节点集合时清理这些字段。补收窄后读取测试。

#### M-04 前端写入/触发动作 await 后普遍无 guard/卸载防护

- `web/src/pages/settings/NotificationChannelsSection.tsx:270-413`：create/update/toggle/test/delete 的 `await` 后直接 `setChannels` / `setFeedback` / `setModalMode` / `setSubmitting`；没有任何 seq、AbortSignal、mounted 或 ref 检查。`handleTestChannel` 成功后 `:371` 还执行 `void loadChannels()`。
- `web/src/pages/audit/CronJobsTab.tsx:292-423` 同类；trigger 成功后 `:384` 调用 `void loadJobs()`。
- 读取路径有 guard（`NotificationChannelsSection.tsx:122-146`、`CronJobsTab.tsx:136-161`），但 mutation 不推进 seq。时序：先点刷新发出旧 GET → 再点启停 PATCH 成功并 set 新状态 → 旧 GET 返回，`guard.isCurrent` 仍为 true，把旧 DTO 写回导致开关弹回。
- `createLatestRequestGuard.cancelAll`（`web/src/pages/audit/triageHelpers.ts:309-313`）只递增一次 seq，不是永久 latch；组件卸载后成功返回的 mutation 仍能启动新的 `loadChannels()` / `loadJobs()` 请求并写卸载组件的 state。
- `web/src/pages/audit/TriageRunDrawer.tsx:162-199` 新 run 首帧仍可能显示旧 detail（旧 detail 优先于新 initialRun）；`:302-310` 复制 await 后不校验当前 run/open 状态；`:215`、`:263` 的 `onRunMutated` 在 `shouldApplyTriageDrawerMutation` 判定前调用。
- 组件级竞态测试为零：现有 `notificationHelpers.test.ts` / `cronHelpers.test.ts` 只测纯 helper。

#### M-05 `<768px` 下 44px 触控底线在 640–767px 被撤销

- `web/tailwind.config.ts` 未自定义 `sm`（Tailwind 默认 640px）。
- 代表性位置：`web/src/pages/settings/NotificationChannelsSection.tsx:452`、`:714`、`:741`、`:757`、`:814`、`:1540`；`web/src/pages/audit/CronJobsTab.tsx:478`、`:518`、`:831`、`:860`、`:1367`、`:1429` 等处使用 `min-h-[44px] ... sm:min-h-0 md:min-h-[36px]` 或 `sm:min-h-[34px]`，在 640–767px 将 44px 撤销。`CronJobsTab.tsx:1142` 节点行全程仅 40px；`TriageRunDrawer.tsx:645`、`:787` 同样 `sm:min-h-0`。
- 反馈关闭按钮仅 14px 图标无额外热区（如 `NotificationChannelsSection.tsx:487-494`、`CronJobsTab.tsx:523-530`）；`SafeMarkdown.tsx:90-96` 复制按钮固定 `h-6`（24px）；`AuditPage.tsx:1165-1176` 移动端跳转无 `min-height`。
- 违反 `.agents/rules/web-frontend.md:30-33` 的 `<768px` 底线。

#### M-06 重复 PATCH 可清零失败计数；DELETE 与调度存在 TOCTOU

- `internal/server/api/cron.go:516-529`：只要请求 `enabled=true` 就设 `resetFailures=true`，不再判断 `existing.Enabled` 是否由 false 变 true；`internal/server/store/sqlite_cron.go:295-310` 随即将 `consecutive_failures=0`、`last_error=''`。已有 `consecutive_failures=4` 的启用任务重复 PATCH `{"enabled":true}` 即可清空失败链。
- `internal/server/api/cron.go:551-567`：删除流程先 `GetByID` → `CancelJob` → `Delete`。`internal/server/cron/scheduler.go:588-612`（TriggerAsync）可先读到 job、在 `CancelJob` 看不到 in-flight 后才注册 in-flight；`internal/server/cron/scheduler.go:425-437` 的 Tick 可先取得 `dueJobs`，随后再注册并启动。删除返回 200 后仍可能执行已删除 job 的巡检、LLM、命令派发、handoff 与告警；`canceled_in_flight=false` 不可信。
- 现有测试只覆盖“先明确 in-flight 再 DELETE”的顺序场景，未覆盖该并发交错。

#### M-07 severity Fail-Safe 在重复键/大小写键与无取证 healthy 上不封闭

- `internal/server/triage/prompts.go:390-403`、`:436-441` 直接用 Go `json.Unmarshal` 解码 `structuredReportEnvelope`；Go 对重复 JSON key 采用后者覆盖，匹配结构体字段时同时接受大小写不敏感键。
- 自建探针调用 `triage.ExtractStructuredReportWithSeverity(raw, store.TriageOriginCron)`：

```text
raw={"severity":"critical","severity":"healthy"} parsed=healthy
raw={"SEVERITY":"healthy"} parsed=healthy
raw={"severity":"healthy"} parsed=healthy
```

- `internal/server/triage/engine.go:1726-1733`：本轮 LLM 没有工具调用也可直接 `finalize(StatusCompleted, ..., healthy, ...)`；`prompts.go:389-402` 允许只含 `{"severity":"healthy"}` 的整段 JSON envelope 并合成默认 summary。上下文提示允许 `severity` 为中队值大小写（`cron_extension_test.go:122-126`），但重复键/键大小写未被拒绝。
- 影响：冲突或畸形模型输出可静默成为 healthy，重置失败计数且不告警；零工具取证的巡检也可以产出健康结论，削弱巡检安全价值。

**建议**：使用严格 JSON 解码（拒绝重复键、明确键名大小写、拒绝未知字段）；对 cron completed+healthy 增加至少一条成功执行证据门禁，否则降级 warning；补测试。

---

### 2.4 低危

- **L-01 白名单可配置 `0.0.0.0/0` / `::/0`。** `internal/server/notify/types.go:102-124` 只校验是合法 CIDR。硬拦截仍会挡 IPv4 IMDS，但会放大误配与 H-01 IPv6 缺口的风险。
- **L-02 短 secret 不脱敏。** `internal/server/notify/redact.go:174-177` 跳过长度 `<3` 的 secret；`collectURLSecrets` 查询值阈值 `<4`（`:216-220`）。API 未禁止短 secret，上游回显时可能残留。
- **L-03 P3A-07 历史运行扫描上限 500。** `internal/server/mcp/service.go:27-28` 定义页大小 50 / 最多 10 页；`:1405-1452` 在 SQL `LIMIT/OFFSET` 后才做 Scope 过滤。前 500 条匹配运行全越权时会静默漏掉更旧的在 scope 内运行，且无截断标志；越权与未知 `cron_job_id` 耗时路径仍不同。
- **L-04 `suggested_actions[].node_id` 未按 token/run 节点约束。** `internal/server/triage/prompts.go:487-515` 与 `internal/server/mcp/service.go:1431-1444` 原样返回模型生成的 `node_id`；它不会被执行，但可包含 Scope 外节点 ID。
- **L-05 Cron DOM/DOW 通配语义与 DST 边界。** `internal/server/cron/schedule.go:248-249` 只在字段等于字面 `*` 时置 `domWildcard`/`dowWildcard`；`0 0 1 * */1` 在代码里按 OR 变成每天，Vixie 语义下 DOW star 应为 AND（仅每月 1 日）。`schedule.go:139-161` 仅抽样 next-10，DST 回拨可让之前通过校验的计划在后续产生不足 15 分钟间隔；调度时重解析失败会静默禁用（`scheduler.go:443-458`），且无告警。
- **L-06 部分失败路径不计入连续失败熔断。** 启动孤儿清理（`cmd/server/main.go:189`、`internal/server/store/sqlite_triage.go:863-887`）仅改 `triage_runs` 状态，不回写 `cron_triage_jobs.consecutive_failures`；`internal/server/cron/scheduler.go:517-520` 丢弃 `executeJob` 返回的 error；`:690-700` 的 panic recover 也只设 `retErr`/`res=nil`。只有 `handleJobFailure`（`:1084-1112`）会递增并触发熔断。
- **L-07 修改渠道类型可沿用旧 target/secret。** `web/src/pages/settings/notificationHelpers.ts:290-308` 编辑态不预填凭据但允许改类型；`internal/server/api/notifications.go:535-550` 会解密旧 target 按新类型重验，`:553-566` 留空 secret 保留旧值。不同渠道协议的 URL/secret 含义不同，管理员改 type 未重填时可能沿用错误凭据（不是直接越权）。
- **L-08 `TriggerAsync` 5 秒超时可能返回 202 且 `triage_id` 为空。** `internal/server/api/cron.go:594-616` 使用 5 秒等待；`internal/server/cron/scheduler.go:627-639` 在 ctx 到期时直接返回 `Status: running` 加当前 `getTriageRunID()`。若 CreateRun 尚未完成、`OnRunStarted` 尚未回调，`triage_id` 为空、响应既无 ID 也无 skip reason。

### 2.5 建议项

1. 修复 C-01 后，把畸形 URL 纳入 sender、审批 hook、模板渲染三条路径的回归测试；把 H-01 的地址表变成参数化单测；补真正连续两次不同 DNS 解析结果的重绑定测试与 `HTTP_PROXY` 代理路径测试。
2. 为所有并发状态写回引入显式版本/CAS，并加并发交错测试：PUT 与第 5 次失败并发、ListDue 后完成写回、PATCH true 与失败写回并发、DELETE 与 Tick/Trigger 并发。
3. 补 `Dispatcher` 有界排空/超时与 SQLite 关闭顺序测试，覆盖慢 upstream、慢 DNS、持久化 >5 秒、Cron 多 in-flight。`main.run()` 的 defer 链应用实际启动测试而非手工复制顺序。
4. 前端补组件级测试：旧 GET 晚于 PATCH、切 tab 卸载后 await 完成、A→B drawer 首帧、复制 timer 跨 run、双击 submit 防重入；用 640–767px 视口矩阵验证 44px 热区。
5. 修正 `notify_test.go:590-631` 的假时钟同步：先等防抖时间戳写入或投递记录落库，再推进时钟，避免在 HTTP handler 捕获请求后立刻拨表。
6. `VerifyWebhookSignature` 仅验证签名，未检查 timestamp 新鲜度（`notify/templates.go:49-55`）；若接收方照用需在接入文档或 helper 中明确时间窗与重放防护。
7. 将设计规范 `docs/design-phase3a-notify-cron.md` 纳入最终提交；以干净工作树重新跑完整门禁后再创建 `v1.10.0` tag。

---

## 3. 已核实通过的关键项

### 3.1 P3A-03 Migration 017 与节点删除

- `internal/server/store/migrations.go:917-1000`：`PRAGMA foreign_keys = OFF` 在 `conn.BeginTx` 前执行（928 vs 939）；恢复 defer（931-937）使用 `context.WithoutCancel` + 5 秒 timeout；defer 注册顺序确保 LIFO 执行 `tx.Rollback → PRAGMA foreign_keys=ON → conn.Close`（922-945）；`PRAGMA foreign_key_check` 在事务内（958），有违例即返回错误并回滚；写入 `schema_migrations` 后提交。
- 定向测试 `TestMigration017_P3A03_ZeroDataLossAndForeignKeySafety` PASS（1.21s）：v16 种子库预置 3 条 `triage_runs`、4 条关联 `triage_executions`，升级后记录全保留、0 FK 违例、`PRAGMA foreign_keys==1`、可写入 `cron_triage`/`severity`；第二次 `Migrate` 幂等。
- `TestNodeDelete_PrunesCronTriageJobsTransactionally` PASS（1.44s）：`(*sqliteNodeRepo).Delete` 在 `sqlite_repos.go:397-428` 的同一 `WithTx` 内执行 DELETE、scope 清理、`pruneNodeFromCronTriageJobsTx`（`sqlite_cron.go:423-509`）与取消 pending approvals；剩余节点清空时置 `enabled=0, last_error='all_nodes_deleted'`。

### 3.2 L1 硬锁、低优先级槽位、防重入、全离线、Handoff、GC

- `internal/server/triage/engine.go:1977-1991`：cron 与其他 triage 共用 AST 守卫，只有 `RiskLevelL1` 能进入 dispatch；L2/L3 只写 blocked 记录，不调用 Hub。
- `internal/server/triage/limiter.go:140-175`：`TryAcquireCron` 在同一把锁内检查 `global < maxGlobal - reserveMargin && cron < maxCron` 后同时递增；release 使用 `sync.Once` 幂等。
- `internal/server/cron/scheduler.go:461-462`：`nextRun := sched.Next(now)`，停机期间漏过的 slot 不补跑；`scheduler.go:464-492` 单飞防重入。
- `internal/server/cron/scheduler.go:916-1010`：全离线短路不调用 `Engine.Run`，写 `origin_kind=cron_triage`、`severity=critical`、`status=completed`、`StepsUsed=0`，清失败计数并发告警。
- `internal/server/cron/scheduler.go:1180-1186`：critical 自动 Handoff 复用 `triage.NewHandoffPayloadBuilder`，无 AI 推理；`maybeAutoHandoff` 只在 `AutoHandoffOnCritical && severity == critical` 时执行（`:1137-1175`）。
- `internal/server/store/sqlite_triage.go:897-957`：健康 GC 限定 `origin_kind='cron_triage' AND severity='healthy' AND status!='running' AND handoff_session_id=''`，删除超 7 天和每 job 超 50 条；warning/critical/handoff/running 永不删除。
- 定向 `TestP3A04_*`、`TestP3A05_*`、`TestP3A06_*` 全部 PASS（8.195s）。

### 3.3 路由域与 MCP 主路径

- `internal/server/api/auth_service_token.go:135-157`：外部域分类为 `/api/v1/mcp*` 与 `/api/v1/external/*`；`internal/server/api/auth.go:1488-1514` 先按域分流，服务令牌在 admin 域 403。
- `internal/server/api/security_notify_cron_test.go:1285-1330`：正常请求下 `apis_st_` 访问 `/api/v1/notifications/*`、`/api/v1/cron-jobs/*` 返回 403；Web Cookie/JWT 访问 `/api/v1/external/cron-*` 返回 403。
- `internal/server/mcp/tools.go:528-543`：`invokeTool` 在 typed JSON arguments 解码前先 `requireToolCapability`；缺失 `cron:read` 且无 `audit:read` 时畸形参数仍得 `CAPABILITY_FORBIDDEN`（处理有理有据，`tools.go:513-521`）。`VisibleToolsForToken` 按能力裁剪工具列表，没有新增 Cron/Webhook 写或触发工具。
- `internal/server/mcp/service.go:1297-1333`、`:1345-1453`：基础 `node_ids ⊆ token.node_scope_ids` 非空严格子集过滤、只返回 `cron_triage` runs；`isNonEmptySubsetOfScope` 为空/含空元素/越界均拒绝（`:1482-1496`）；越权 `cron_job_id` 返回空列表。
- `TestP3A07_RouteDomainIsolationMCPCapabilityPrecheckAndScopeFilter` PASS（2.60s）。

### 3.4 前端已满足的安全语义

- `web/src/pages/settings/notificationHelpers.ts:290-308`：编辑 draft 从不回填 `target_masked` 到 `target`，也不预填 secret。
- `notificationHelpers.ts:469-484`：编辑 PUT 严格省略 `enabled`、空 `target`、空 `secret`；`web/src/pages/audit/cronHelpers.ts:746-764` 编辑 PUT 同样省略 `enabled`；启停走独立 PATCH。
- `web/src/components/safeMarkdownCore.ts` 路径的 `SafeMarkdown` 分词/HTML 转文本与危险协议防护测试通过；`summary_markdown` 使用 `SafeMarkdown`（例如 `TriageRunDrawer.tsx:722`），`dangerouslySetInnerHTML` 全局 0 命中。

---

## 4. P3A-01～P3A-08 闭合矩阵

| 门禁 | 结论 | 主要依据 |
| --- | --- | --- |
| **P3A-01** | ❌ **未闭合** | 既有 `TestP3A01_*` PASS，但未覆盖畸形 URL；C-01 触发整进程 stack overflow；H-01 IPv6/NAT64 硬拦截缺口；M-01 代理 DNS 重绑定缺口 |
| **P3A-02** | ❌ **门禁未绿** | HMAC、队列 256 非阻塞、防抖、4xx/5xx 重试次数核心逻辑通过；全量 race 首跑和定向重复测试在 `notify_test.go:627` 失败；M-02 允许 `debounce_sec=0` |
| **P3A-03** | ✅ **闭合** | Migration 017 定向测试 PASS；PRAGMA 开关/恢复顺序、`WithoutCancel`、事务内 `foreign_key_check`、v16 存量零丢失；节点删除事务测试 PASS |
| **P3A-04** | ◐ **部分闭合** | 15m 校验、单飞、`Next(now)` 不补跑、全离线 0 LLM 测试 PASS；H-02 旧快照覆盖重叠/完成状态；M-06 DELETE 与 Tick/Trigger 的 TOCTOU；L-05 DOM/DOW/DST 边界 |
| **P3A-05** | ◐ **部分闭合** | L1 硬锁、低优先级槽位、第 4 应急槽位、5 次失败熔断测试 PASS；H-02 可撤销熔断/覆盖状态；M-06 重复 PATCH 可清零失败计数 |
| **P3A-06** | ◐ **部分闭合** | 缺失/非法 severity 降级、critical-only 自动 Handoff、GC 测试 PASS；M-07 重复 JSON 键/大小写键可作为 healthy，零工具取证也可 healthy |
| **P3A-07** | ◐ **部分闭合** | 路由域隔离、能力前置、基础 Scope 严滤、越权 `cron_job_id` 空列表测试 PASS；M-03 收窄节点后 `last_run_*` 元数据残留；L-03 500 条扫描截断 |
| **P3A-08** | ❌ **未闭合** | 正常路径顺序与正常退出测试 PASS（0 DATA RACE）；H-03 Dispatcher 不排空、超时后仍关闭 SQLite；Cron 共用 shutdown ctx、逐个 Cancel 可超时；正常路径不能证明严格排空 |

---

## 5. 最终门禁实测

| 命令 / 验证 | 结果 |
| --- | --- |
| WSL2 ext4 `go test -race -count=1 ./...` | **失败**：26 包 `ok`、1 包失败（`internal/server/notify`）；0 `WARNING: DATA RACE`、0 panic。失败：`notify_test.go:627: condition not met within 2s`。全量开始 14:24:25、结束 14:31:37（+08:00） |
| 定向重复 `TestP3A02_TemplatesHMACQueueOverflowDebounceAndRetry` | `-count=5` 批次失败；10 次循环 9 pass、1 fail（ITER=5，同一 `notify_test.go:627`）。测试在 HTTP handler 捕获请求后立刻拨快假时钟，而生产代码要等响应完成才写防抖时间戳，见 `notify_test.go:590-620` 与 `dispatcher.go:528-534` |
| 定向 `TestMigration017_P3A03_ZeroDataLossAndForeignKeySafety`、`TestNodeDelete_PrunesCronTriageJobsTransactionally` | 两项均 PASS（`store`） |
| 定向 `TestP3A04_*`、`TestP3A05_*`、`TestP3A06_*` | 全部 PASS（`cron`，8.195s） |
| 定向 `TestP3A07_*` | PASS（`api`，2.60s） |
| WSL2（ext4）`cd web && npm test` | **220 tests / 58 suites：220 pass、0 fail** |
| WSL2（ext4）`cd web && npm run build` | **PASS**：`tsc --noEmit` + Vite 构建成功，`web/dist` 共 3 个文件（`dist/index.html` 与 2 个 assets） |
| `CGO_ENABLED=0 go build -tags embed_web ./cmd/server` | **PASS**：静态 ELF 服务器二进制 |
| `CGO_ENABLED=0 go build ./cmd/agent` | **PASS**：静态 ELF；`ldd` 为 `not a dynamic executable` |
| `web/dist` ↔ 内嵌 FS 逐文件 SHA-256 | `EMBEDDED_FILES=3 DIST_FILES=3 MISMATCH=0` |

环境备注：Windows 主机直接执行 `npm run build` 时，esbuild 删除临时文件持续报 `Access is denied`（3 次，临时目录 ACL/环境问题）；同一 HEAD 在 WSL2 ext4 中用 Linux Node 24.15.0 + 干净 `npm ci` 执行同一脚本完全成功，未将该环境故障计入源码阻断。

---

## 6. 复签前必须完成

1. **修复 C-01**：阻断 `MaskURL ↔ RedactText` 递归；对畸形 URL 在 sender / approval hook / template 三条入口做回归测试。
2. **补齐硬拦截**：加入 GCP `fd20:ce::254/128`、OCI `fd00:c1::a9fe:a9fe/128`；拒绝或解嵌 NAT64/6to4 等 IPv6 过渡前缀；补实际 DNS 重绑定和系统代理路径测试。
3. **消除状态丢失更新**：Cron PUT/PATCH 与调度器状态更新改为字段级/条件写/CAS；不允许旧快照写回 `enabled`、`consecutive_failures`、`last_error`、`last_run_*`、`next_run_at`；修 DELETE 与 Tick/Trigger 的 TOCTOU。
4. **停机真正有界排空**：停止接收新事件后等待队列/在途 worker；Shutdown 超时不得继续关闭 SQLite；Cron Shutdown 使用独立总预算，不在 HTTP 共用 ctx 里逐个串行等 5 秒。
5. **前端修复**：所有 mutation 的 await 后加永久卸载 latch/当前请求 guard；修 `<768px` 44px 触控命中范围、关闭按钮热区；补组件级竞态与视口测试。
6. **门禁与基线**：修 `notify_test.go` 假时钟同步；将设计规范纳入提交、打 tag 前确保 `git status --short` 为空；重新执行全量 `go test -race -count=1 ./...` 并达到 **0 FAIL / 0 DATA RACE**。

---

## 7. 最终结论

**BLOCK — 当前 HEAD（`62d2531fcf5dac9c6072f87e984e33ce3d555671`）不具备签发 v1.10.0 的条件。**

最优先阻断原因：C-01（可由畸形 URL 触发整进程 stack overflow）、H-01（IPv6/NAT64 云元数据硬拦截缺口）、H-02（旧快照覆盖熔断与运行状态）、H-03（停机排空与 SQLite 关闭竞态），叠加基线与全量 race 测试门禁未通过。
