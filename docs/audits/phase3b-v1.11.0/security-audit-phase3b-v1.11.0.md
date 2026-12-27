# APIS Phase 3B（v1.11.0）发版前红队安全审计报告

| 项目 | 内容 |
|---|---|
| 审计日期 | 2026-12-27 |
| 审计对象 | `HEAD` = `9952e9fe084b37a1bb2dc2b547fd8d4dff662370` |
| 目标版本 | v1.11.0（Session Fork 与工作台诊断抽屉） |
| 审计依据 | [design-phase3b-fork-diagnostics.md](../../designs/design-phase3b-fork-diagnostics.md)（含 §9 基线对齐注记）、[AGENTS.md](../../../AGENTS.md)、[.agents/rules/go-backend.md](../../../.agents/rules/go-backend.md)、[.agents/rules/web-frontend.md](../../../.agents/rules/web-frontend.md) |
| 审计方式 | 只读审计 + `git archive HEAD` 导出至 WSL2 Linux ext4 隔离副本执行门禁与红队探针 |
| 写入报告前工作树 | `git status --short` 为空（0 行） |
| **签发裁决** | **BLOCK — 不可签发 v1.11.0** |

> 既有自动化门禁全部通过，但隔离红队探针确认 **P3B-01（原子边界与运行态互斥）** 与 **P3B-08（前端生命周期与简报脱敏）** 仍有可复现缺陷，其中两项为高危阻断项。

## 1. 审计范围与方法

- 审计对象仅为已提交的干净 `HEAD`，未审查未提交工作树。
- 通过 `git archive HEAD` 将完整提交树导出到 WSL2 Linux 隔离副本 `/home/ookami/apis-audit-9952e9f`，根文件系统类型为 ext4。
- 所有 Go 竞态测试、前端测试/构建、静态二进制构建、内嵌资源哈希比对、隔离红队探针和 Chromium 浏览器实测均在隔离副本执行；原仓库仅新增本报告文档。
- 门禁工具链：WSL2 Arch Linux；Go `go1.27.5 linux/amd64`；Node `v22.24.0` / npm `10.9.9`；Chromium Headless + Playwright `1.55.0`。
- 全量门禁在注入补充探针前执行；补充探针仅存在于隔离副本，未回写仓库。

## 2. 基线对齐与静态红线

| 核查项 | 实测结果 |
|---|---|
| 报告落盘前 `git status --short` | **0 行** |
| 设计文档已纳入 `HEAD` | `git cat-file -e HEAD:docs/design-phase3b-fork-diagnostics.md` 退出码 **0** |
| 禁改路径 diff | `git diff --name-only v1.10.0...HEAD -- go.mod go.sum internal/protocol cmd/agent internal/agent internal/guard/l3 internal/server/ai/prefix_stability_test.go` 输出 **0 行** |
| 历史迁移 version 1..17 | [migrations.go](../../../internal/server/store/migrations.go#L808-L879) 相对 v1.10.0 为 **71 行新增、0 行删除**；仅追加 version 18 与 `ensureSessionForkLineageSchemaTx`，历史 version 1..17 零改动 |
| `guard` 禁 `regexp` | `git grep -n regexp HEAD -- internal/server/guard/ internal/guard/` **0 命中** |
| `relay` 非测试代码禁 `crypto/tls` / `net/http` | 指定路径与 `:!internal/agent/relay/*_test.go` **0 命中** |
| `web/src` 禁 `dangerouslySetInnerHTML` | **0 命中** |
| 改动 `.tsx` 文件 `sm:min-h` | 7 个 Phase 3B 改动 `.tsx` 文件合计 **0 命中** |

## 3. 分级审计发现

### 3.1 严重

无。

### 3.2 高危

#### H-01｜孤立或重复的 `tool` 结果可穿透分叉边界校验（P3B-01）

**位置：**

- [internal/server/ai/fork.go:96–121](../../../internal/server/ai/fork.go#L96-L121)
- [web/src/pages/workbench/sessionForkHelpers.ts:284–312](../../../web/src/pages/workbench/sessionForkHelpers.ts#L284-L312)
- 既有测试只覆盖“孤立消息恰好作为边界”的情况：[internal/server/ai/fork_test.go:224–255](../../../internal/server/ai/fork_test.go#L224-L255)

**缺陷原因：**

1. 后端对孤立/非法 `tool_call_id` 的校验被 `if i == boundaryIdx` 限制，只检查“当前边界消息”，没有把更早前缀中未被声明的 tool result 标记为污染。
2. 处理 tool result 时仅判断 `openToolCalls[id] > 0`，对“已声明但已经闭环”的重复结果静默忽略；边界处又只检查 `declaredCalls[id]`，未检查该调用在消费此消息前是否仍然处于 open 状态。
3. 前端 `analyzeForkBoundaries` 同样只检查 `allDeclared` 与是否还有 open call，未拒绝“前缀中已存在的孤立结果”及“重复闭环”。

**隔离探针实测：**

```text
ORPHAN_AT_BOUNDARY status=409 code=INVALID_FORK_BOUNDARY
ORPHAN_BEFORE_LATER_BOUNDARY status=201 code= copied_message_count=3
VALID_SINGLE_CLOSING_TOOL status=201
DUPLICATE_ALREADY_CLOSED_TOOL_AT_BOUNDARY status=201
```

- 请求直接分叉孤立 tool 消息本身时返回 409；
- 在孤立 tool 消息之后追加一条普通 user 消息，再以该 user 消息为分叉边界，返回 **201**，且新会话复制了包含孤立 `call_ghost` 的 3 条消息；
- 同一 `tool_call_id` 已被闭环后，再以第二条重复 tool result 为边界，也返回 **201**。

**安全影响：**

分叉会话可能携带非法工具调用历史，后续 LLM 请求可能因 tool-call/tool-result 协议不配对直接返回 400；违反设计 §2.1 与 P3B-01 的“仅允许已完整闭环边界”铁律。

**修复建议：**

- 对前缀中的**每一条** tool result，校验每个 `tool_call_id` 必须对应此前尚未闭环的 declared call；任何未声明、重复闭环或缺失 ID 均立即返回 `ErrInvalidForkBoundary`；
- 将孤立前缀污染状态延续到后续消息，禁止在污染前缀之后继续分叉；
- 同步修复前端 `analyzeForkBoundaries`，并为“孤立 tool 后的后续 user 边界”“重复闭环 tool 边界”增加回归测试。

#### H-02｜第二次冲突复核与 `ForkSession` 提交之间仍可启动活跃运行（P3B-01）

**位置：**

- [internal/server/api/session_fork.go:127–151](../../../internal/server/api/session_fork.go#L127-L151)
- [internal/server/api/session_fork.go:684–717](../../../internal/server/api/session_fork.go#L684-L717)
- [internal/server/store/sqlite_session_fork.go:53–130](../../../internal/server/store/sqlite_session_fork.go#L53-L130)
- 运行态获取点：[internal/server/ai/orchestrator.go:2936–2958](../../../internal/server/ai/orchestrator.go#L2936-L2958)、[internal/server/api/sessions.go:1797–1808](../../../internal/server/api/sessions.go#L1797-L1808)

**缺陷原因：**

`checkForkRuntimeConflict` 检查内存 `activeRuns`、`sessionRuns` 与 DB `pending_approval`，随后才调用 `ForkSession`；两次检查均是无锁的 check-then-act。`ForkSession` 的事务只重新校验 DB 中的前缀长度/ID 与 `command_executions` 的 `pending_approval`，无法看到或阻塞在第二次检查之后新启动的 `activeSessionRun`。

**隔离探针实测：**

在真实 `ForkSession` 调用前通过测试钩子启动并发 `RunTurn`，并等待其已经进入 LLM 流式调用后再继续真实事务：

```text
RUN_ACTIVE_AT_FORK_COMMIT status=201
copied_message_count=1
```

即在 `ForkSession` 执行时源会话已存在活跃 LLM run，接口仍返回 **201 Created**，没有返回 `409 / SESSION_RUNNING_CANNOT_FORK`。

**需要区分：** 既有 P3B-01 测试验证的“请求进入时已经运行”场景正确返回 409；事务内并发前缀插入/删除也已被长度/ID 二次校验封死（探针分别得到 `ErrConflict` / `ErrNotFound`）。问题在于**运行态互斥本身不是原子屏障**，第二次检查与提交之间存在真实 TOCTOU 窗口。

**安全影响：**

明确违反了“源会话处于活跃流式推理时必须确定性拒绝分叉”的硬不变量；并发启动的挂起审批或未完成 Turn 可能与新分支创建竞态，导致状态机互斥失效。

**修复建议：**

- 为每个 session 引入与 `acquireSessionRun` 共享的互斥/租约机制：分叉在创建前获取 session 级 fork guard，在 `RunTurn` 获得 active run 时能够阻塞或拒绝；
- 或在同一把 session 锁下完成“二次检查 + 事务提交”，并在分叉期间阻止新的 run 注册；
- 将 in-memory pending approvals 纳入同一 guard，而不是仅在事务中检查 DB `command_executions`；
- 增加“检查通过后并发启动 RunTurn”的确定性回归测试。

### 3.3 中危

#### M-01｜React StrictMode 下永久 `dispose()` latch 导致开发态分叉与诊断功能失效（P3B-08）

**位置：**

- [web/src/main.tsx:6–9](../../../web/src/main.tsx#L6-L9)：应用启用了 `StrictMode`
- [ForkSessionModal.tsx:73–86](../../../web/src/pages/workbench/components/ForkSessionModal.tsx#L73-L86)、[ForkSessionModal.tsx:134–146](../../../web/src/pages/workbench/components/ForkSessionModal.tsx#L134-L146)
- [SessionDiagnosticsDrawer.tsx:95–130](../../../web/src/pages/workbench/components/SessionDiagnosticsDrawer.tsx#L95-L130)、[SessionDiagnosticsDrawer.tsx:172–192](../../../web/src/pages/workbench/components/SessionDiagnosticsDrawer.tsx#L172-L192)

**缺陷原因：**

`createLatestRequestGuard()` 只在 `useRef` 初始化时创建一次；StrictMode 开发态会执行 effect setup → cleanup → setup。cleanup 对同一个 guard 调用永久 `dispose()`，第二次 setup 没有重新创建 guard；同时 drawer 的 cleanup 把 `currentSessionIdRef` 置空、`isOpenRef` 置 false，而第二次 setup 未恢复它们。后续请求被 `guard.isDisposed()` 直接拦截。

**隔离浏览器实测（Vite dev server，Chromium Headless）：**

```text
diagnostics.loadingVisible=false
diagnostics.cacheSectionVisible=false
drawerText="会话排障诊断应用 A 连不上 DB 排查复制复盘简报刷新"

fork.modalStillOpen=true
fork.urlBefore=http://127.0.0.1:5173/workbench?demo=1&session=sess_demo_nginx
fork.urlAfter =http://127.0.0.1:5173/workbench?demo=1&session=sess_demo_nginx
fork.submitDisabled=false
fork.errorText=""
```

诊断抽屉打开后只有页头、无数据也无加载态；分叉弹窗填写标题并点击提交后弹窗仍停留、URL 未变化、无错误提示。**生产构建不受 StrictMode 双 effect 影响，实测正常**；因此这是开发/测试环境的功能阻断与生命周期缺陷，但会使任何 StrictMode 组件测试失效。

**修复建议：**

- 将 guard 的创建放入 effect，使每次 effect setup 拥有独立 guard，cleanup 只 dispose 本次 guard；
- 将“永久 unmount 后禁止再启动”与 StrictMode 模拟 remount 解耦，或在第二次 setup 重建 guard 并恢复 live refs；
- 增加基于 React StrictMode 的组件集成测试，而不是只测试纯 helper。

#### M-02｜排障复盘简报未对命令/目标文本做凭据脱敏（P3B-08 / 设计 §2.7）

**位置：**

- [sessionForkHelpers.ts:583–596](../../../web/src/pages/workbench/sessionForkHelpers.ts#L583-L596)：慢命令原文进入 Markdown 表格
- [sessionForkHelpers.ts:611–616](../../../web/src/pages/workbench/sessionForkHelpers.ts#L611-L616)：Subagent objective 进入 Markdown 表格
- 硬不变量：[design-phase3b-fork-diagnostics.md:47](../../designs/design-phase3b-fork-diagnostics.md#L47)

**实测证据：**

隔离 Node 探针构造含合成敏感文本的诊断数据后调用 `buildDiagnosticsMarkdownReport`：

```text
... `curl -H "Authorization: Bearer apis_st_SECRET_PROBE_123" https://example.invalid` ...
... debug with API\_KEY=sk-live-SECRET\_OBJECTIVE\_456 ...
SERVICE_TOKEN_SECRET_IN_REPORT=true
```

Markdown 转义本身有效（`<img ...>` 被转义，不会形成原始 HTML；现有 XSS 转义测试也 PASS），但**未做任何凭据识别、掩码或最小化处理**：命令中完整 Bearer Token 原样进入简报；带下划线的 API key 虽被 Markdown 转义下划线，仍可直接还原阅读。

**安全影响：**

管理员点击“复制复盘简报”后，若命令或 Subagent 目标中曾包含 `Authorization`、`apis_st_`、API Key、密码参数等，敏感凭据会被复制到剪贴板，可能被粘贴到工单、聊天或外部文档中，违反“绝不泄露敏感凭据”的硬不变量。该问题依赖命令/目标文本中存在敏感值，但不需要攻击者拥有额外权限。

**修复建议：**

- 在拼接前对命令与 objective 执行凭据脱敏（至少覆盖 Bearer/Basic 认证头、`apis_st_`、常见 API Key 前缀、`password=`/`token=` 等键值）；
- 对脱敏后的内容保留 Markdown 转义；
- 增加含敏感 token 的简报回归测试，断言明文凭据不出现在输出中。

### 3.4 低危

#### L-01｜前端分叉边界计算未解析 `blocks_json`，与后端判定不完全一致

**位置：**

- 前端仅解析 `tool_calls_json`：[sessionForkHelpers.ts:169–198](../../../web/src/pages/workbench/sessionForkHelpers.ts#L169-L198)
- 后端优先解析 `blocks_json`：[internal/server/ai/fork.go:230–251](../../../internal/server/ai/fork.go#L230-L251)

当历史消息的 tool call 仅存在于 `blocks_json` 而 `tool_calls_json` 为空时，前端可能展示“从此处分叉”，后端会返回 409。后端是最终 fail-closed 防线，因此不构成本次阻断，但会造成 UI 与 API 语义不一致。

**建议：** 前端同步解析 `blocks_json`，或由服务端返回合法边界集合，避免双端算法漂移。

#### L-02｜本机附件路径检查与 `os.Open` 之间仍存在理论上的符号链接替换窗口

**位置：** [internal/server/api/session_fork.go:255–300](../../../internal/server/api/session_fork.go#L255-L300)

静态检查确认 `os.Lstat` 逐段拒绝符号链接、`EvalSymlinks + filepath.Rel` 做包含校验，且隔离探针实测文件符号链接、目录符号链接与 `../` 均被阻断。但 `Lstat/EvalSymlinks` 与最终 `os.Open(realTarget)` 之间仍是路径字符串检查，若本机攻击者可在检查后、打开前替换目标文件为符号链接，存在 TOCTOU 加固空间。此利用需要本地附件目录写权限，未在本次动态探针中复现。

**建议：** 在支持平台改用目录描述符配合 `openat`/`O_NOFOLLOW`，并在打开后确认 inode 与预期一致。

### 3.5 建议项

1. **锁定 Node 工具链版本**：`npm test` 直接运行 `.ts` 测试文件，Node 22.16.0 因未默认启用 TypeScript type stripping 导致 34 个测试文件全部报 `ERR_UNKNOWN_FILE_EXTENSION`；Node **22.24.0** 则 231/231 PASS。建议在 [web/package.json](../../../web/package.json) 增加 `engines` 或 CI 固定 Node >=22.18，避免发版门禁因环境差异误判。
2. **把新组件测试提升为真实 React StrictMode 集成测试**：当前 P3B-08 的前端测试主要覆盖纯 helper，未覆盖 modal/drawer 的 effect 生命周期，导致 M-01 未被现有 231 个测试捕获。

## 4. P3B-01 ～ P3B-08 闭合矩阵

| 门禁 | 状态 | 实测结论与关键证据 |
|---|---|---|
| **P3B-01** 边界原子性与运行态互斥 | **未闭合（阻断）** | 已确认：直接分叉 `assistant(tool_calls)`、多工具中间 tool、孤立 tool 本身均 409；pending 优先于 running；普通分叉 0 次 LLM 调用；事务内并发插入/删除前缀分别返回 `ErrConflict`/`ErrNotFound`；前缀长度/ID 校验通过。**未闭合：H-01 孤立/重复 tool 结果穿透；H-02 二次复核后启动活跃运行仍 201。** 证据：[fork.go](../../../internal/server/ai/fork.go#L54-L141)、[session_fork.go](../../../internal/server/api/session_fork.go#L684-L717)、[security_fork_diagnostics_test.go](../../../internal/server/api/security_fork_diagnostics_test.go#L410-L692) |
| **P3B-02** 安全态不继承与审计账本零污染 | **闭合** | 新会话强制 `auto_mode_until=NULL`、`scope_generation=0`、`affinity_epoch=0`、`cache_stats_json='{}'`、`title_source='manual'`、`node_history_complete=1`；已删除节点进入 `dropped_node_ids`；`command_executions`、`external_executions`、`triage_runs`、`triage_executions` 零新增。测试 PASS。证据：[sqlite_session_fork.go](../../../internal/server/store/sqlite_session_fork.go#L157-L278)、[migration_018_test.go](../../../internal/server/store/migration_018_test.go#L332-L662) |
| **P3B-03** Rollup 一致性与回溯防泄露 | **闭合** | Rollup 锚点后分叉精确重映射 `rollup_anchor_message_id` 与 `RollupCutoffMessageID`，不残留源消息 ID，`rollup_preserved=true`；回溯至锚点前清空锚点、摘要与 cutoff，`rollup_preserved=false`；同时重置缓存统计与 affinity。测试 PASS。证据：[fork.go](../../../internal/server/ai/fork.go#L161-L223)、[security_fork_diagnostics_test.go](../../../internal/server/api/security_fork_diagnostics_test.go#L843-L976) |
| **P3B-04** 附件两阶段克隆与零孤儿 | **闭合** | 克隆在 SQLite 写事务外；目录/文件符号链接与 `../` 阻断，实测目录符号链接 `400 INVALID_ATTACHMENT_PATH` 且附件根目录条目前后一致；51 个附件及伪造 DB 小尺寸但磁盘 102 MiB 均 `422` 且 0 孤儿；事务失败清理、源文件缺失降级、删源后分叉图片可读均 PASS。证据：[session_fork.go](../../../internal/server/api/session_fork.go#L498-L717)、[security_fork_diagnostics_test.go](../../../internal/server/api/security_fork_diagnostics_test.go#L986-L1409) |
| **P3B-05** Migration 018、谱系与 FTS5 | **闭合** | v17 预置数据升级零丢数；强制删掉 migration 18 记录后重跑迁移：`sessions 2->2`、`messages 4->4`、`search_documents 6->6`、`fts 6->6`；空 `ForkedFromSessionID` 写 SQL `NULL`；删源触发 `ON DELETE SET NULL` 且保留标题；FTS 计数 `title_docs=1 message_docs=2 fts_rows=3`，无重复写入并可命中新分支。证据：[migrations.go](../../../internal/server/store/migrations.go#L808-L879)、[migration_018_test.go](../../../internal/server/store/migration_018_test.go#L79-L321) |
| **P3B-06** 单快照只读诊断 | **闭合** | `GetSessionDiagnostics` 在单次只读 `WithReadTx` 内执行，全部查询经 `r.store.queryer(txCtx)`，无直接 `r.store.db` 逃逸；主会话/Subagent 命中率、L1/L2/L3、P95、Top 10、`parent_deleted`、最近 20 条子分支限额及总计数均 PASS；零写库副作用。证据：[sqlite_session_diagnostics.go](../../../internal/server/store/sqlite_session_diagnostics.go#L72-L160)、[sqlite.go](../../../internal/server/store/sqlite.go#L198-L224)、[migration_018_test.go](../../../internal/server/store/migration_018_test.go#L669-L1013) |
| **P3B-07** 路由域隔离与输入校验 | **闭合** | `apis_st_` 访问 `POST /sessions/{id}/fork` 与 `GET /sessions/{id}/diagnostics` 均 `403 SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE`；超 120 runes、空白、NUL、控制字符均 `400`；省略 title 时超长中文源标题截断后仍为合法 UTF-8 且带 ` (分支)` 后缀；不存在会话 `404`。测试 PASS。证据：[server.go](../../../internal/server/api/server.go#L829-L833)、[auth.go](../../../internal/server/api/auth.go#L1506-L1513)、[security_fork_diagnostics_test.go](../../../internal/server/api/security_fork_diagnostics_test.go#L1681-L1795) |
| **P3B-08** 前端竞态、触控底线与安全转义 | **未闭合（阻断）** | 生产构建下 640px/767px 实测核心控件均为 **44px**（诊断、复制、刷新、关闭、慢命令、Subagent、分叉标题/提交/取消/关闭），页面无水平溢出；Esc 首次仅关闭 z-50 快照并保留诊断抽屉，再次 Esc 关闭诊断抽屉；7 个改动 `.tsx` 中 `sm:min-h` **0 命中**；XSS 转义测试通过。**未闭合：M-01 StrictMode 下新组件失效；M-02 简报凭据未脱敏。** 证据：[main.tsx](../../../web/src/main.tsx#L6-L9)、[SessionDiagnosticsDrawer.tsx](../../../web/src/pages/workbench/components/SessionDiagnosticsDrawer.tsx#L194-L213)、[sessionForkHelpers.ts](../../../web/src/pages/workbench/sessionForkHelpers.ts#L531-L652) |

## 5. 双端最终门禁复测

| 门禁 | 结果 |
|---|---|
| WSL2 ext4 `go test -race -count=1 ./...` | **全包 PASS，0 FAIL / 0 DATA RACE**（在注入补充探针前的干净 `HEAD` 隔离副本执行） |
| `cd web && npm test` | Node 22.24.0：**231/231 PASS，0 FAIL** |
| `cd web && npm run build` | `tsc --noEmit && vite build` **PASS**，202 modules transformed，`web/dist` 产出 3 个文件 |
| `CGO_ENABLED=0 go build -tags embed_web ./cmd/server` | **PASS**，静态 ELF，`ldd` = not a dynamic executable |
| `CGO_ENABLED=0 go build ./cmd/agent` | **PASS**，静态 ELF；补充交叉编译 linux/amd64 与 linux/arm64 均 **PASS** |
| `web/dist` 与内嵌 FS 逐文件 SHA-256 | `DIST_FILES=3 EMBED_FILES=3 MISMATCH=0 EMBED_OK=true` |

## 6. 补充红队探针摘要

- **P3B-01 前缀并发插入/删除**：插入旧边界前消息返回 `ErrConflict`；同长度位置替换消息 ID 返回 `ErrConflict`；删除边界消息返回 `ErrNotFound`；失败尝试均未持久化新会话。
- **P3B-01 孤立/重复 tool 结果**：孤立 tool 后追加 user 边界返回 201；重复闭环 tool 作为边界返回 201（阻断项 H-01）。
- **P3B-01 运行态 TOCTOU**：第二次检查后启动并进入 LLM 的并发 `RunTurn` 未阻止真实 `ForkSession` 提交，返回 201（阻断项 H-02）。
- **P3B-04 目录符号链接**：返回 `400 INVALID_ATTACHMENT_PATH`，附件根目录条目前后均为 `[outside_dir_link sess_probe_dirlink]`，无孤儿目录。
- **P3B-05 迁移重跑与 FTS**：`schema_migrations` version 18 删除后重跑成功，记录恢复 1 条，业务表和 FTS 计数不变，`sessions` 表列数为 18。
- **P3B-08 生产浏览器实测**：`640px`、`767px` 下核心控件高度均为 44px；`document.scrollWidth` 与视口宽度一致；Esc 分层退栈符合设计。
- **P3B-08 Vite dev 浏览器实测**：StrictMode 下诊断抽屉无数据、分叉提交无响应（阻断项 M-01）。

## 7. 最终结论与放行条件

**BLOCK — 不可签发 v1.11.0。**

既有自动化测试全部通过，但不能覆盖本次新增的关键缺口：

1. **P3B-01 边界完整性**：孤立/重复 tool result 可在后续边界或重复边界上获得 201，产生非法 LLM 工具历史前缀；
2. **P3B-01 运行态原子互斥**：二次复核与事务提交之间仍可启动活跃 LLM run，分叉仍返回 201；
3. **P3B-08 前端生命周期与凭据安全**：StrictMode 开发态下永久 guard latch 导致分叉/诊断不可用，复盘简报会将命令/目标中的敏感凭据带入剪贴板。

只有在修复 **H-01、H-02**，并完成 **M-01、M-02**（或对 M-01/M-02 形成经确认的发布豁免方案）后，重新执行 WSL2 ext4 隔离红队复测与双端门禁，才可重新申请签发。
