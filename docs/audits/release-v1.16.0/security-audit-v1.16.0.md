# APIS v1.16.0 第三方独立安全与架构审计报告

> 审计执行：DSH 第三方独立安全与架构审计师（Zero-Trust 视角）  
> 审计日期：2026-12-31（Asia/Shanghai）  
> 审计对象：`HEAD = 27d65a709d580920d1ef46ce9e1e187d29e21772`（`git describe`：`v1.15.0-4-g27d65a7`）  
> 审计基线：`v1.15.0`  
> 审计方式：严格只读；Git Diff 核验、生产代码逐行审计、既有单测/竞态测试/类型检查复核。

## 1. 执行摘要与放行结论

**结论：CONDITIONAL PASS（有条件通过）**

- 本次增量未发现 Critical / High 级安全或架构问题；核心安全边界（Agent/协议/Guard/Hub）零改动，Agent Service Token 不能访问新增管理端点，通知深链接不存在回退到 `agent_server_url` 或环境变量的路径。
- 发现 1 项 Medium（节点恢复通知在特定冷却窗口内被错误抑制）与 2 项 Low；均属于功能一致性/纵深防御问题，不构成未授权访问、L3 绕过或边界突破。
- 放行条件：建议在打 `v1.16.0` 标签前修复 F-01（或由发布负责人明确书面接受），并修复 F-02；F-04 建议同批修复。打标签必须以实际修复后的提交为准，而非本报告审计的 `27d65a7`。
- 仓库当前**不存在 `v1.16.0` 标签**，本报告审计的是 `v1.15.0` 之后 4 个提交的 HEAD；发布时须确保标签指向最终验证过的精确 SHA。

### 1.1 问题统计

| 严重级别 | 数量 | 编号 |
|---|---:|---|
| Critical | 0 | - |
| High | 0 | - |
| Medium | 1 | F-01 |
| Low | 2 | F-02、F-04 |
| Info | 2 | F-05、F-06 |

### 1.2 放行条件

1. 修复 F-01，或由发布负责人在发布记录中显式接受“节点恢复提醒可能被渠道冷却抑制”的运维风险。
2. 修复 F-02（显式 AI 重命名覆盖并发人工重命名），至少增加 `updated_at`/乐观锁保护。
3. 建议修复 F-04（队列满导致离线/恢复通知不成对）。
4. 在最终提交上重新执行本报告第 6 节测试，并为 F-01/F-02 补充回归用例后再打标签。

## 2. 基线与边界核验结果

| 检查项 | 结果 | 证据 |
|---|---|---|
| 工作区干净 | 通过 | 审计开始与结束时 `git status --short` 均无输出 |
| 相对 `v1.15.0` 变更文件数 | 51 | `git diff --name-only v1.15.0..HEAD` 共 51 个路径 |
| 变更规模 | +5763 / -311 | `git diff --stat v1.15.0..HEAD` |
| `cmd/agent/` 零改动 | 通过 | `git diff --name-only v1.15.0..HEAD -- cmd/agent` 无输出 |
| `internal/agent/` 零改动 | 通过 | 同上，无输出 |
| `internal/protocol/` 零改动 | 通过 | 同上，无输出 |
| `internal/guard/` 零改动 | 通过 | 同上，无输出 |
| `internal/server/guard/` 零改动 | 通过 | 同上，无输出 |
| `internal/server/hub/hub.go` 零改动 | 通过 | 同上，无输出 |
| 依赖文件 | 未变更 | `go.mod` / `go.sum` / lockfile 不在变更清单；`web/package.json` 仅调整 `test` 脚本 |

增量提交共 4 个：`0e6f3ba`（batch 1）、`9a0d49b`（batch 2）、`33da9ed`（batch 3）、`27d65a7`（修复与回归测试）。变更集中在 `internal/server/notify`、`ai`、`api`、`store`、`cron`、`cmd/server` 与 `web/src`。

## 3. 五大重点切面逐项审计结论

### 3.1 切面 1：`console_url` 严格校验与防回退泄漏（#22-B）

**结论：通过**

- 校验入口：`internal/server/api/settings.go:723-798`。逐项拒绝：非 UTF-8、所有控制字符（`<=0x1f`、`0x7f`、`unicode.IsControl`）、所有空白（含换行/制表/NBSP）、反斜杠（`:739`）、非 `http/https` scheme（`:749`）、非空 userinfo（`:752`）、查询串与锚点（`:755`）、空/非法主机、非法 IPv4/IPv6、非法或越界端口；仅保留规范化 host、端口与转义路径（`:790-797`）。`javascript:`、`data:`、`file:`、`ftp:`、`user:pass@`、`?`、`#`、反斜杠均被拒绝，已有回归向量见 `internal/server/api/settings_batch1_test.go:138-168`。
- 规范化：末尾 `/` 去除；默认端口 `:443`/`:80` 去除；所有深链接均以单 `/` 开头（`/nodes`、`/audit?...`、`/workbench?...`），因此不会形成双斜杠；深链接参数（执行/会话/Triage ID）均经 `url.QueryEscape`。控制字符与空白已在写入时拒绝，模板渲染前还有 `SanitizeDeepLink`（`internal/server/notify/types.go:340`）兜底。
- 空值降级：`NewConsoleBaseURLResolver`（`internal/server/api/notifications.go:126-139`）只读取持久化 `console_url`；设置缺失、读取失败、JSON 非法或校验失败均返回空串，**不存在**回退到 `agent_server_url`、环境变量、`APIS_DEFAULT_SERVER_URL` 或请求 Host 的分支。生产装配点已全部切换：`cmd/server/main.go:272,301,322,532`、`internal/server/api/server.go:412,503`。
- Cron / 启动期孤儿熔断：`internal/server/cron/scheduler.go:1278-1308` 在解析不到可信 base 时直接返回空串；`cmd/server/main.go` 的 `buildTrustedTriageURL` 同样对空 base 返回空串。模板在 `ev.DeepLink` 为空时不写入 `url` 字段（generic_webhook）、不写入 Bark `url`、不追加飞书/DingTalk Markdown 链接、不追加 Telegram `<a>`（`internal/server/notify/templates.go:284-289,318-321,369-381,458-463,524-529`）。节点离线/恢复、外部审批、Cron 巡检、孤儿熔断四条通知路径均已覆盖。
- 模板注入面：Telegram 使用 `html.EscapeString`（`templates.go:527-528`）；generic_webhook/Bark 以 JSON 字段传递 URL；飞书/DingTalk 将 `DeepLink` 插入 Markdown 链接（`templates.go:379,462`）。经复核 Go `net/url` 源码，`EscapedPath` 对路径中的 `(`、`)`、`[`、`]`、`<`、`>` 等 Markdown 敏感字符执行百分号编码，写入时又拒绝空白/控制字符与反斜杠，剩余未编码的路径字符（`$&+,/:;=@-_.~` 等）不能闭合或重定向 Markdown 链接目标；深链接中的动态 ID 均经 `url.QueryEscape`。因此未发现可实际利用的 Markdown/HTML 注入路径。
- 补充观察：`https://host/?`、`https://host/#` 这类“空查询/空锚点”会被 `url.Parse` 归一化后静默去掉末尾标记，不构成协议绕过或数据泄漏，仅影响严格字符串语义。

### 3.2 切面 2：`offline_grace.go` 并发定时器状态机与停机防风暴（#23）

**结论：存在风险（核心状态机/停机逻辑通过；存在 F-01 Medium 与 F-04 Low）**

- 并发模型：`internal/server/notify/offline_grace.go` 以 `sync.Mutex` + 每节点单调 `gen` 保护 `pending/alertedOffline/timer/payload`；`scheduleOffline` 先停旧 timer、自增 `gen` 再创建新 timer（`:93-122`）；`recordOnline` 在同一把锁内停 timer、自增 `gen`、清除 pending 并删除状态（`:129-152`）；`closeAll` 置 `closed`、自增 `gen`、停止并清空全部 timer（`:34-49`）。
- 回调时序：`onOfflineGraceExpired` 先在锁内校验 `pending && gen`（`:218-224`），锁外调用 `IsNodeOnline`（`:227`），再通过 `commitExpiredOffline` 在锁内二次校验 `pending && gen`（`:184-201`）。锁外在线检查不会造成死锁；若期间恢复事件已由 `recordOnline` 推进 `gen`，commit 失败、不会误报。
- 边缘状态：`online -> offline -> relay_lost` 中的 `offline -> relay_lost` 在 `internal/server/api/notifications.go:224-246` 被过滤，不会误判恢复，也不会重置 `gen` 或延期已有 timer；`online -> relay_lost` 与 `relay_lost -> online` 被正常处理。未发现“连续非在线状态变化导致 timer 无限重置而永不告警”的路径。
- 闪断与配对：宽限期内恢复由 `recordOnline` 返回 `wasAlerted=false`，静默取消（0 离线 + 0 恢复）；超期后首次恢复返回 `wasAlerted=true`，补发 1 次恢复告警并删除状态（`offline_grace_test.go` 覆盖；`-race` 通过）。但恢复事件随后仍会经过通知渠道级冷却判定，特定窗口下会被抑制，见 F-01。
- 停机：`Dispatcher.Start` 注册 `context.AfterFunc(workerCtx, closeAll)`；`Shutdown` 入口先调用 `closeAll` 再关闭队列（`dispatcher.go:200-218`）。`closed` 在 schedule/commit/record 中均被检查，停机后 timer 即使已触发也无法提交或入队；单测覆盖上下文取消后 0 告警风暴，`-race` 通过。未发现 goroutine 泄漏或停机告警风暴路径。
- 残留风险：渠道冷却对恢复通知的抑制（F-01）；离线状态在入队前被置为 `alertedOffline`，队列满时会出现“未发离线、后发恢复”（F-04）。

### 3.3 切面 3：`POST /api/v1/sessions/{id}/auto-title` 鉴权、单飞锁与上下文脱敏（#19）

**结论：通过（带 Low 级并发覆盖一致性项 F-02）**

- 鉴权：路由注册于 `internal/server/api/server.go:840`；`Handler()` 统一套 `AuthMiddleware`（`server.go:969-983`），`middlewareWithServiceToken` 在 `/api/v1/mcp`、`/api/v1/external/*` 之外的 Web Admin 域先硬拒绝 `apis_st_` Service Token（`auth.go:1503-1515`，`auth_service_token.go:180-188`），再要求 JWT/Cookie 管理员认证并执行 Cookie CSRF 校验（`auth.go:1517-1532`）。该路径不属于 external 白名单，未认证请求 401、ServiceToken 请求 403；处理器内无绕过分支。已有测试验证未认证 401、404、空会话 400、并发 409、LLM 错误 502 与 SSE force（`session_title_api_test.go:88-524`）。
- 单飞锁：`titleInFlight` 在 `o.mu` 下原子置位（`title.go:1114`），紧接 `defer` 无条件删除（`:1118-1122`）；其后所有分支（LLM 错误、空输出、限流、请求取消、上游超时、持久化失败、SSE 失败）均通过 return 触发 defer。`titleCtx` 由请求上下文派生并叠加默认 45s 超时（`:1128`），同时监听 `baseCtx` 以支持停机取消。未发现会永久卡在 409 的代码路径。
- 空会话与脱敏：`GenerateSessionTitle` 在加载会话与消息后即判定 `hasConversation`，空会话在解析/调用 LLM 前返回 `ErrSessionEmptyForTitle`（`title.go:1063-1108`），`sessions.go:851` 映射为 400；测试断言 0 次 LLM 调用。显式标题提示词仅取 user/assistant 消息，跳过 `RoleTool`/`RoleSystem`，图片只计数不读取字节，日志附件只读取文件名、行数与脱敏后的摘要片段；片段统一经 `sanitizeTitlePromptFragment` 做 ANSI 剥离、`netguard.RedactSecrets`、空白折叠与 rune 截断（`title.go:577-592`；提示词构造见 `:424-575`），最终标题经 `SanitizeSessionTitle` 清洗并限制 40 rune。
- 并发与覆盖：`ForceUpdateAutoTitle` 使用参数化 SQL，`WHERE id = ?`（`internal/server/store/sqlite_repos.go:962-981`），不存在跨会话覆盖或 SQL 注入；显式操作会覆盖 `default/auto/manual` 并广播 `force:true` SSE（`title.go:1149,1165`）。前端使用 React 文本渲染，未发现 XSS。并发覆盖一致性风险见 F-02。
- 说明：当前端点测试未单独覆盖“ServiceToken 403”和“Cookie CSRF 拒绝”，但这两项由全局中间件统一保证，代码路径可核验（F-06 建议补测试）。

### 3.4 切面 4：主会话最大执行步数、续跑路径与作用域隔离（#22-A）

**结论：通过**

- 边界：`ValidateAIMaxSteps` 严格限制 `[5,200]`（`internal/server/ai/orchestrator.go:4605-4611`）；`handlePutSettings` 在写入前校验（`settings.go:414-418`）。`LoadAIMaxStepsConfigured`（`orchestrator.go:4616-4640`）对设置缺失返回 `(50,false)`，对历史 `0`、`null`、空串或非法 JSON 返回 `(50,true)`，不产生截断或异常放大。
- 生效与一致性：`Orchestrator.resolveMaxSteps` 优先使用已持久化的 `ai_max_steps`，仅在没有设置行时才回落到 Provider `MaxToolSteps`/默认值（`orchestrator.go:4648-4677`）；API 的 `resolveSessionMaxStepsLimit` 采用同一优先级（`sessions.go:1504-1518`）。因此数据库存在历史 `max_tool_steps=15` 的 Provider 时，只要全局设置存在（含 50/180/200），主会话与 API 上限都稳定按全局值生效，不会被 15 静默截断；既有回归 `TestSettingsBatch1_AIMaxStepsOverridesLegacyProviderLimitOnSessionMessage` 与 `max_steps_isolation_test.go` 通过。注意这是对 Provider 历史字段的**有意取代**，Provider 的原字段在主会话中不再作为硬上限，发布说明应明确。
- 续跑闭环：`handleContinueSession` 校验 `0 <= extra_steps <= 200` 且不超过当前生效上限（`sessions.go:1727-1734`），随后 `ValidateContinueEligible` 校验暂停态/续跑次数/累计步数（`orchestrator.go:1047-1050`）；`ContinueTurn` 在锁内原子消费 `paused` 与 `continueCount`，并取 `min(extraSteps, providerLimit, 200, maxCumulativeSteps-cumulativeSteps)` 作为本轮步数（`:1123-1143`）。循环达到上限时 `markSessionPausedStepLimit` 累加 `cumulativeSteps`（`:1065-1075, 2979-2983`）。默认 `MaxContinueRuns=5`、`DefaultMaxCumulativeSteps=400`（`types.go:51-58`）；当 `ai_max_steps=200` 时，单次续跑最多 200，累计达到 400 后拒绝，无法通过反复续跑绕过上限。默认 `extra_steps=10` 时 5 次续跑共 250，先触发的是续跑次数上限而非累计上限，两者均按设计生效。
- 作用域隔离：只读子代理固定 `SubagentDefaultMaxSteps=6`、允许范围 `1..10`（`internal/server/ai/subagent_tool.go:33-36,295-309`）；Cron/Triage 使用独立常量 `DefaultCronMaxSteps=6`、范围 `1..10`（`internal/server/triage/types.go:76-78`，`engine.go:478-516`）；二者均不读取 `ai_max_steps`。`internal/server/ai/max_steps_isolation_test.go` 与 `internal/server/cron/max_steps_isolation_test.go` 验证了隔离，测试通过。MCP/外部 Triage 走独立 `DefaultExternalMaxSteps=8`、上限 12，同样不受主会话设置影响。

### 3.5 切面 5：前端布局、拖拽调宽与空节点交互健壮性（#17/#20/#21）

**结论：通过（带与 F-02 相关的前端一致性观察）**

- 存储健壮性：`web/src/pages/workbench/sessionSidebarWidth.ts:29-142` 对非数值、空串、NaN、越界值回落默认宽度并 clamp；`getDefaultBrowserStorage` 与 `readSessionListWidth`/`writeSessionListWidth` 均以 try/catch 捕获无痕模式/禁用存储导致的 SecurityError/QuotaExceeded；`ResizeObserver` 不存在时降级为 window resize。
- 拖拽生命周期：`useSessionSidebarResize.ts:61-177` 的 drag 在 window 上注册 `pointermove/pointerup/pointercancel/blur`，`cleanup` 幂等移除全部监听、恢复 body 的 `select-none` 与光标、释放 pointer capture；组件卸载 effect（`:237-241`）会主动 abort 活跃拖拽；`ResizeObserver` 在 effect 清理中 disconnect（`:223-231`），window resize 监听同样移除。`pointercancel`/blur/卸载均不会遗留监听。
- 次要非安全观察：卸载发生在拖拽中途时 `cleanup(false)` 不持久化最后一次宽度；持久化使用绝对上限 460，容器变窄时下一次 mount/sync 会重新 clamp。两者不影响安全，仅影响极端交互体验。
- 标题更新：`sessionTitle.ts:34-118` 对非法 `session_id`/空标题直接丢弃；`force:true` 只跳过来源优先级保护（`:51-55`），仍要求会话 ID 与标题；React 渲染均为文本/属性，不存在 `dangerouslySetInnerHTML` 或其他 XSS sink（静态扫描无命中）。来源优先级、草稿保护、陈旧 GET 合并与缓存合并均有单测覆盖。残留 F-02 为时间戳/并发覆盖一致性，不是 XSS。
- 空节点新建会话：`useWorkbenchController.ts:2562` 将默认 `node_ids` 改为空数组；节点资产页快捷排障仍显式传入 `node_ids: [node.id]`（`web/src/pages/nodes/NodesPage.tsx:949`）；Cron/Triage/MCP 由服务端按各自契约创建/绑定作用域，不依赖前端默认值。`session_title_api_test.go:525+` 覆盖空数组与省略字段创建零节点会话、GET/PATCH/纯对话 POST，以及显式节点绑定兼容。新会话展示“未关联节点（纯对话模式）”提示并提供“添加节点”入口；未发现破坏既有节点快捷排障或后端契约的问题。

## 4. 问题清单（Findings）

### F-01（Medium）恢复通知会被渠道冷却窗口错误抑制

- **位置**：`internal/server/notify/dispatcher.go:641-650`（冷却检查，key 含 `newStatus`）、`internal/server/notify/dispatcher.go:729-736`（成功投递后按 `newStatus` 记录冷却）、`internal/server/api/notifications.go:391`（渠道默认 `DebounceSec=300`）。
- **问题描述**：节点状态通知的冷却键为 `(channelID, nodeID, newStatus)`，且恢复事件（`NewStatus=online`）与离线事件（`offline/relay_lost`）一样经过冷却。离线与恢复各自独立记录“上次成功投递时间”。当同一节点先发生“离线告警→恢复告警”，随后在“离线冷却已过期、但恢复冷却尚未过期”的时间窗内再次离线并告警、再恢复时，第二次恢复事件会被判定为冷却中而写入 `suppressed`，不会发送恢复通知。状态机本身已清除 `alertedOffline`，但对外通知不成对。
- **触发路径**：渠道 `DebounceSec > 0`（新建渠道默认 300s）→ 节点离线超过宽限期并成功投递离线告警（冷却键 offline 记录）→ 恢复并成功投递恢复告警（冷却键 online 记录）→ 冷却窗口边界后再次离线，成功投递离线告警 → 对应恢复事件在 online 冷却期内到达 → 被 `isDebounced` 抑制。
- **潜在影响**：运维人员可能只看到新的离线告警而永远收不到恢复通知，形成“节点仍处于故障”的错误认知；属通知可靠性与状态一致性缺陷，不构成权限/数据边界突破。
- **最小化修复建议**：恢复事件不参与冷却（对 `payload.NewStatus == string(store.NodeStatusOnline)` 跳过 debounce）；或将冷却键改为不区分 `newStatus` 的 `(channelID, nodeID)`，并在离线告警成功投递时清除/刷新 online 冷却；补充“两轮离线-恢复、第二轮恢复落在冷却窗内仍应送达”的回归测试。

### F-02（Low）显式 AI 重命名可覆盖并发发生的较新人工重命名

- **位置**：`internal/server/ai/title.go:1114-1167`（请求期间不校验版本，完成后无条件 `ForceUpdateAutoTitle` 并广播 `force:true`）、`internal/server/store/sqlite_repos.go:962-981`（`UPDATE sessions SET title=?, title_source='auto' ... WHERE id=?` 无版本条件）、`web/src/pages/workbench/sessionTitle.ts:34-55,150-175`（`force` 跳过来源优先级且不比较 `updated_at`）。
- **问题描述**：`GenerateSessionTitle` 在发起最多 45 秒的 LLM 调用前读取会话，但持久化时不校验标题/`updated_at` 是否已变化。若期间另一标签页或管理员通过 `PATCH /api/v1/sessions/{id}` 完成人工命名，AI 返回后会以 `force` 覆盖刚提交的人工标题；前端 `applySessionTitleUpdate` 对 `force:true` 也不做时间戳新旧判断，陈旧 force 事件可能覆盖更新的本地状态。SQL 以 `id` 限定且参数化，只影响目标会话，不存在越权覆盖其他会话或注入。
- **触发路径**：管理员对含对话的会话发起 `POST .../auto-title` → LLM 尚未返回期间，另一处以 `PATCH` 将标题改为人工值并返回 200 → auto-title 返回并执行 `ForceUpdateAutoTitle` → 数据库与所有 SSE 客户端标题回退为 AI 值。
- **潜在影响**：丢失人工重命名、客户端/服务端标题短时不一致；标题最长 40 rune 且经清洗、React 文本渲染，不构成 XSS。
- **最小化修复建议**：在请求开始时快照 `updated_at`/`title_source` 并传入仓储层，使用 `WHERE id=? AND updated_at=?`（或单调 revision）条件更新，`RowsAffected=0` 返回 409；或对显式 AI 重命名也仅在当前标题未被更新时写入。前端 `applySessionTitleUpdate` 对 `force` 增加 `updated_at` 不小于当前 `updatedAt` 的判断，并在前端请求期间禁用同一会话的人工重命名入口。

### F-04（Low）队列满时离线告警丢弃会造成后续“恢复告警”不成对

- **位置**：`internal/server/notify/offline_grace.go:66-88`（`recordImmediateOffline` 先置 `alertedOffline=true`）、`:184-201`（`commitExpiredOffline` 先置 `alertedOffline=true`）、`dispatcher.go:433-447`（`enqueueNodeStatusAlert` 调用 `Emit`，队列满返回 false 被忽略）；`Emit` 满队列丢弃逻辑在 `dispatcher.go:307-333`。
- **问题描述**：离线状态在真正入队之前就被标记为“已告警”。若此时通知队列已满（容量默认 256），`Emit` 丢弃离线事件，但 debouncer 保留 `alertedOffline=true`；节点后续恢复时 `recordOnline` 返回 true，从而发送一条没有对应离线告警的恢复通知。该路径仅在队列饱和时出现，但会造成通知配对失真。
- **触发路径**：慢渠道/大量事件使队列持续满 → 节点宽限期到期，`commitExpiredOffline` 置位 → `enqueueNodeStatusAlert` 的 `Emit` 返回 false → 离线告警丢失 → 节点恢复 → 恢复告警成功入队并发送。
- **潜在影响**：告警缺失/状态反转，运维误判；不涉及权限或注入。
- **最小化修复建议**：让 `enqueueNodeStatusAlert` 返回 `Emit` 结果，仅在成功入队后置 `alertedOffline=true`；或在 `Emit` 失败时回滚 `pending/alertedOffline` 并保留重试/重新调度状态。增加满队列场景单测。

### F-05（Info）审计对象尚无 `v1.16.0` 标签

- **位置**：Git 引用（仓库根）。
- **问题描述**：`git tag` 仅到 `v1.15.0`；当前 `HEAD=27d65a709d580920d1ef46ce9e1e187d29e21772`，`git describe` 为 `v1.15.0-4-g27d65a7`。本报告对 4 个增量提交审计，但无法核验发布标签或制品摘要。
- **建议**：在采用本报告结论并完成条件项后，对最终提交打 `v1.16.0` 标签，并以该精确 SHA 重新执行测试、记录构建产物摘要；不要将本报告直接视为对未验证标签的背书。

### F-06（Info）新增 auto-title 端点的 ServiceToken 403 / Cookie CSRF 回归测试缺失

- **位置**：`internal/server/api/session_title_api_test.go:88-524`；鉴权实现见 `internal/server/api/auth.go:1448-1532`、`server.go:969-983`。
- **问题描述**：代码路径确认该端点落在 Web Admin 域，ServiceToken 会被统一拒绝且 Cookie 写请求需通过 CSRF 校验，但新增端点测试仅覆盖 401/404/400/409/502，没有对带 `apis_st_` 前缀 Bearer 的 403 与跨源 Cookie POST 的拒绝做端到端断言。后续若误把该路径加入 external 白名单，现有测试不会报警。
- **建议**：增加“使用有效 ServiceToken 调用 auto-title 返回 403”与“跨源 Cookie POST 返回 403”的回归用例，并在路由白名单变更评审中设为必跑项。

## 5. 发版门禁建议

**不建议在未处理 F-01/F-02 的情况下无条件直接发版。** 最终意见为 **CONDITIONAL PASS**：

- **不存在 Critical/High 阻断项**，核心零信任边界（Agent、协议、AST Guard、Hub、ServiceToken 隔离、无回退的深链接配置）均保持或通过验证；冻结目录零改动。
- F-01 是唯一 Medium，属于新功能的可观测性缺陷，修复局部且风险低；建议作为 v1.16.0 的发布前修复（或由发布负责人显式接受）。
- F-02 为数据一致性/并发覆盖问题，建议同批以乐观并发方式修复。F-04 属于高负载边界，建议纳入同一补丁。
- 修复后必须重跑：`go test -count=1 ./internal/server/notify ./internal/server/ai ./internal/server/api ./internal/server/cron`、`go test -count=1 -race ./internal/server/notify/...`、`go test -count=1 -run TestSecurityRegression ./...`、`npm test`、`npm run typecheck`，并在最终 SHA 上打 `v1.16.0` 标签。

## 6. 只读验证记录与审计局限

### 6.1 实际执行的验证

| 命令 | 结果 |
|---|---|
| `git status --short` | 无输出（工作区干净；审计前后一致） |
| `git diff --name-only v1.15.0..HEAD` | 51 个文件 |
| `git diff --name-only v1.15.0..HEAD -- cmd/agent internal/agent internal/protocol internal/guard internal/server/guard internal/server/hub/hub.go` | 无输出（0 改动） |
| `go test -count=1 ./internal/server/notify ./internal/server/ai ./internal/server/api ./internal/server/cron` | 4 个包全部 `ok` |
| `go test -count=1 -race ./internal/server/notify/...` | `ok`（无竞态报告） |
| `go test -count=1 -run TestSecurityRegression ./...` | 全仓库相关包 `ok`（含 cmd/agent、cmd/server、agent/client、agent/executor、server/api、server/hub、server/ai、store、triage、notify 等） |
| `go test -run '^$' ./cmd/server` | `ok`（生产入口可编译） |
| `npm test`（web） | 362 tests / 93 suites，全部通过，0 fail |
| `npm run typecheck`（web） | `tsc --noEmit` 通过，exit 0 |
| 静态红线：`git grep -n regexp -- internal/server/guard/ internal/guard/` | 仅命中既有字符串参数/测试注释（如 `--regexp`），非 regexp 引擎替代；且相关目录本次 0 改动 |
| 静态红线：relay 目录 `crypto/tls` / `net/http` 引入检查 | 无命中 |
| 静态红线：`web/src` 中 `dangerouslySetInnerHTML` | 无命中 |

### 6.2 局限

- 未发起真实外部 LLM、真实飞书/DingTalk/Telegram/Bark 请求；模板行为以单测与代码审查为准。
- 未执行 Docker/多容器 E2E 红队脚本与 Agent 交叉编译（本轮范围内 Agent 目录零改动，且只读红线不允许生成构建产物）；全仓库 `TestSecurityRegression` 已覆盖核心安全回归。
- F-02/F-04 为基于代码路径的静态推演；修复后应按建议补充可复现的回归用例。




