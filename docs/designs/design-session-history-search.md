# APIS 历史会话查询（History Session Search & Deep-Link Navigation）技术设计方案

> **文档状态**：Approved（已审阅通过并合入 4 项修订，按 Phase 1 → Phase 4 实施）  
> **适用仓库**：`github.com/OOKAMISAMA/APIS`（Go 1.26 / `modernc.org/sqlite v1.50.1` (SQLite 3.53.1) / React 18 + TypeScript + Vite + Tailwind CSS + shadcn/ui）  
> **前置规范与关联基线**：  
> - 全局硬约束：[AGENTS.md](../../AGENTS.md)  
> - Go 服务端规范：[.agents/rules/go-backend.md](../../.agents/rules/go-backend.md)  
> - Web 前端规范：[.agents/rules/web-frontend.md](../../.agents/rules/web-frontend.md)  
> - 关联设计参考：[design-session-cache-affinity.md](./design-session-cache-affinity.md)、[design-multimodal-vision.md](./design-multimodal-vision.md)、[design-version-and-agent-upgrade.md](./design-version-and-agent-upgrade.md)

---

## 0. 目标与边界

### 0.1 目标功能范围

1. **会话列表分页与基础筛选**：支持按标题关键词（`q`）、关联节点（`node_id`）、更新时间范围（`from` / `to`）、是否存在待审批命令（`has_pending_approvals`）筛选与分页加载；同步消除 `handleListSessions` 的 N+1 查询瓶颈，保持向后兼容。
2. **跨会话内容全文检索**：支持按关键词（含中文 1~2 字、多词 `AND`、大小写不敏感 ASCII、特殊符号转义）检索会话标题、`messages.content`（仅 `role IN ('user', 'assistant')`），以及两个可选范围开关：执行的命令（`command_executions.original_command` / `final_command`）与终端输出（`command_executions.output_text`）。返回按会话分组的结构化命中摘要片段（防 XSS）、命中类型标签、精准定位 ID（`session_id` / `message_id` / `execution_id`）及匹配计数，支持按相关性或更新时间排序。
3. **L3 精准跳转与高亮定位**：侧边栏提供快捷筛选与分页加载，全局/工作台提供快速检索弹窗（`Ctrl/Cmd+K`，键盘上下键选择与回车跳转）。点击命中项支持 URL 深链（`?session=<id>&msg=<id>` 或 `?session=<id>&exec=<id>`），等待目标会话异步数据加载与 DOM 渲染稳定后自动展开折叠的 `ToolCallGroup`（及按需展开长输出），平滑滚动定位并触发安全语义一致的高亮动效。

### 0.2 不可违背的工程与安全边界

- **严禁触碰的模块**：`internal/protocol/`、`internal/agent/`、`internal/server/guard/`、`internal/server/hub/`。
- **严禁读取或改动的目录/文件**：严格遵守 `.gitignore`，不触碰 `private/`、`.env`、`pi/`、`PromptReference/`。
- **纯 Go 存储与错误规范**：仅使用 `modernc.org/sqlite`（`CGO_ENABLED=0`），保持 `WAL`、`foreign_keys=ON`、`busy_timeout=5000`；跨层错误统一 `fmt.Errorf("...: %w", err)`；HTTP 错误响应严格脱敏，不得泄露 SQL 片段、表结构、内部堆栈或加密信息。
- **数据检索白名单隔离**：严禁索引或返回 `role='system'`/`'tool'` 消息、`messages.blocks_json`（含 Provider 签名、加密推理块与 redacted block）、`sessions.system_prompt_snapshot`、`llm_providers.api_key_encrypted` / `oauth_tokens_encrypted`、`nodes.secret_hash`、`session_attachments.storage_key` 等敏感或噪声字段。
- **前端安全与体验底线**：浅色/深色模式同等维护；遵循四色安全语义体系（避免健康 L1 命令高亮误用琥珀橙）；移动端（`< 768px`）核心交互按钮高度 `>= 44px`；完全兼容 `?demo=1` 演示模式；**严禁使用 `dangerouslySetInnerHTML`** 渲染搜索高亮片段。

### 0.3 明确非目标（Out of Scope / 后续演进）

- 暂不检索 `messages.blocks_json` 中 `thinking` 推理文本（待 v2 确认需求后，可经 `ai.ExtractReasoningFromBlocksJSON` 在写入期提取脱敏纯文本到独立 `entity_type='reasoning'`，绝不直接索引原始 JSON）。
- 暂不检索内存态尚未落库的待审批命令文本（历史命令以 `command_executions` 表为准；待审批会话可通过 `has_pending_approvals=true` 筛选）。
- 暂不修改 `AppShell.tsx` 在 `/nodes`、`/audit`、`/settings` 路由弹出全局搜索弹窗（本期聚焦工作台 `WorkbenchPage`，设计上保持 `SessionSearchModal` 独立无耦合，后续可直接提升至 `AppShell`）。
- 暂不拆分 `SQLiteStore` 的读写双连接池（见第 2.5 节风险与演进说明）。

---

## 1. 现状代码调研结论

本章基于仓库当前源码逐文件核查结果整理，所有文件路径与行号均为实测基线。

### 1.1 后端存储层与 API 现状

| 调研维度 | 文件路径与关键符号 | 当前真实实现 | 性能 / 结构瓶颈与缺口 |
| :--- | :--- | :--- | :--- |
| **SQLite 连接池与 PRAGMA** | `internal/server/store/sqlite.go:31-81, 44, 83-96` (`OpenSQLite`, `buildSQLiteDSN`) | 启用 `journal_mode=WAL`、`foreign_keys=ON`、`busy_timeout=5000`、`synchronous=NORMAL`；**显式设置 `db.SetMaxOpenConns(1)` 与 `db.SetMaxIdleConns(1)`**。 | **关键制约**：尽管 WAL 支持并发读，但 Go 侧单连接池会将所有 SQL 读写串行化。若 `output_text` 全表扫描耗时 1~2s，会直接阻塞心跳、消息写入、命令状态更新与审批操作（Head-of-Line Blocking）。 |
| **Schema 与现有索引** | `internal/server/store/migrations.go:16-246, 249-298` (`schemaMigrations`, `Migrate`) | 当前最新迁移为 **v8（`008_agent_upgrades`）**。`Migrate` 按版本号在 `WithTx` 事务中幂等执行。已有索引：`idx_sessions_updated_at(updated_at DESC)`（L58）、`idx_session_nodes_node_id(node_id)`（L66）、`idx_messages_session_created(session_id, created_at ASC)`（L75）、`idx_cmd_exec_session_created`（L93）、`idx_cmd_exec_node_created`（L94）、`idx_cmd_exec_created_at(created_at DESC)`（L95）。 | ① 所有业务表主键均为 `TEXT PRIMARY KEY`（无显式 `INTEGER PRIMARY KEY`），**其隐式 `rowid` 在执行 `VACUUM` 后可能重排**；② 无任何 FTS5 索引或 `messages(role, created_at)` 索引；③ `idx_session_nodes_node_id` 不包含 `session_id`（非覆盖索引，需回表查 `session_nodes`）。 |
| **Session 查询与投影** | `internal/server/store/repository.go:34-50` (`SessionRepository`)<br/>`internal/server/store/sqlite_repos.go:356-360, 470-493` (`sessionSelectColumns`, `List`) | `List(ctx)` 无过滤、无分页，按 `updated_at DESC, id ASC` 全量返回 `[]*Session`，且 `sessionSelectColumns` 每次均读取 `system_prompt_snapshot` 原文。 | 缺少 `ListFiltered(ctx, SessionFilter)` 与批量节点绑定查询 `ListNodesBySessionIDs(ctx, []string)`；`SessionResponse` 仅需 `prompt_frozen` 布尔值，却每次反序列化完整 `system_prompt_snapshot`。 |
| **节点与 Provider 仓库** | `internal/server/store/repository.go:22-31, 87-96`<br/>`internal/server/store/sqlite_repos.go:201-247, 1324-1346` | `NodeRepository` 有 `GetByID` 与 `List(ctx, NodeFilter)`，无 `ListByIDs`；`LLMProviderRepository` 已有 `List(ctx)`（通常 1~10 行）。 | 现有 `sqliteNodeRepo.List`（L214）、`sqliteCommandExecutionRepo.ListAudit`（L1119）、`sqliteAgentUpgradeRepo.List`（L513）的 `LIKE` **均未对 `%` / `_` / `\` 做 `ESCAPE` 转义**（新功能必须严格转义；历史接口不越界改动）。 |
| **`handleListSessions` N+1 问题** | `internal/server/api/sessions.go:312-404, 449-469` (`buildSessionNodes`, `resolveSessionProvider`, `buildSessionResponse`, `handleListSessions`) | 先全量查 `Sessions().List`，随后循环每个会话调用 `buildSessionResponse`：① 查 `Sessions().ListNodes`；② 循环每个绑定节点查 `Nodes().GetByID`；③ 调 `orchestrator.ListPendingApprovals(sess.ID)`；④ 查 `LLMProviders().GetByID`（缺失再回退 `GetDefault`）；⑤ 调 `isAsyncSessionRunning`。 | 设总会话数 `N`、平均绑定节点 `K`（上限 10），单次请求执行 **`1 + N × (2 + K)` 次 SQL**（Provider 缺失回退时 `1 + N × (3 + K)`）及 **`2N` 次互斥锁获取**。例：`N=200, K=3` 时触发 **1,001 次 SQL**，且全部在单连接上串行排队。响应仅返回 `{"sessions": [...]}`，无分页元数据。 |
| **待审批状态存储位置** | `internal/server/ai/orchestrator.go:1056-1068` (`ListPendingApprovals`)<br/>`internal/server/api/sessions.go:1821-1832` (`handleListApprovals`) | 待审批队列 `o.pending` 仅驻留内存（受 `o.mu` 保护），`sessions` 表无持久化待审批列。传空 `sessionID` 可一次快照获取全部待审批。 | 按 `has_pending_approvals` 筛选无法纯靠 SQL 查 `sessions` 表，须在 API 层**先一次性快照 `ListPendingApprovals("")`**，再将 `pendingSessionIDs` 传入存储层做 `IN` / `NOT IN` 过滤（或空集短路）。 |
| **消息敏感字段与命令输出** | `internal/server/ai/reasoning.go:13-65` (`ExtractReasoningFromBlocksJSON`)<br/>`internal/server/ai/sanitize.go:23-32, 60-100` (`OutputPair`, `StripANSI`)<br/>`internal/protocol/constants.go:15` (`DefaultMaxOutputBytes`) | `messages.blocks_json` 存有多协议内容块（含 Provider `signature`、加密推理载荷、`redacted` 标记与图片元数据）；`command_executions.output_text` 最大 **1 MiB（1,048,576 字节）** 且**保留原始 ANSI 转义序列**；`ai.StripANSI` 已封装完整的 ANSI/VT 与控制字符清洗能力。 | ① 绝不可直接索引或扫描 `blocks_json`；② `output_text` 体量大且含 ANSI 码，摘要生成必须复用 `ai.StripANSI` 清洗，并避免在摘要中展示原始 `\x1b[...m` 或把 ANSI 码本身当成有效命中。 |
| **分页 / 时间解析 / 错误码范式** | `internal/server/api/audit.go:14-15, 19-24, 118-133` (`parseFlexibleTime`)<br/>`internal/server/api/upgrades.go:95-100, 252-321, 508-516` (`parseQueryTime`)<br/>`internal/server/api/register.go:772-780` (`writeAPIJSON`, `writeAPIError`)<br/>`internal/server/api/attachments.go:56-61` (`writeAPIErrorCode`) | `audit.go` 默认 `limit=50, max=200`，`parseFlexibleTime` 兼容 RFC3339Nano / RFC3339 / Unix 秒 / Unix 毫秒（`>= 1e12`）；`upgrades.go` 额外重复定义了 `parseQueryTime`（仅支持 RFC3339 与 ms）并返回 `{upgrades, total, limit, offset}`；`writeAPIErrorCode` 返回 `{"error", "code"}`。 | 应复用 `parseFlexibleTime`（避免再造时间解析函数）与 `writeAPIError` / `writeAPIErrorCode`；列表响应沿用 `limit/offset/total/server_time` 风格并补充 `has_more`。 |
| **路由与鉴权** | `internal/server/api/server.go:505-524` (`RegisterRoutes`)<br/>`internal/server/api/auth.go:948-963` (`isPublicAPIPath`) | 使用 Go 1.22+ `http.ServeMux` 方法+路径模式；`isPublicAPIPath` 仅放行 `/api/v1/health`、`/api/v1/auth/{status,setup,login}` 与 `/api/v1/agent/*`。 | 新增 `GET /api/v1/sessions/search` 自动受管理员 JWT/Cookie `AuthMiddleware` 保护；静态段 `search` 优先级严格高于 `{id}`（且会话 ID 均带 `sess_` 前缀），无路由冲突。 |

### 1.2 前端工作台现状

| 调研维度 | 文件路径与关键符号 | 当前真实实现 | 发现的结构瓶颈与隐患 |
| :--- | :--- | :--- | :--- |
| **API 客户端** | `web/src/lib/api.ts:61-203, 654-656, 1176-1189` (`request`, `buildURL`, `api.sessions.list`, `api.sessions.get`) | `request` 已原生支持 `AbortSignal` 并在中止时原样抛出 `AbortError`（L133-135），`buildURL` 自动跳过 `undefined/null/""`。但 `api.sessions.list` 签名为 `(signal?: AbortSignal)`，与 `nodes.list(query?, signal?)`、`audit.list(query?, signal?)`、`upgrades.list(query?, signal?)` 不一致。全仓唯一调用点为 `useWorkbenchController.ts:706`。 | 需统一为 `api.sessions.list(query?: ListSessionsQuery, signal?: AbortSignal)`（并更新 `ListSessionsResponse`），新增 `api.sessions.search(query, signal?)`。 |
| **侧边栏布局** | `web/src/pages/workbench/components/SessionSidebar.tsx:30-59, 61-274, 292, 305-344` (`groupSessionsByDate`, `SidebarContent`, `SessionSidebar`) | 桌面端宽度仅 **`220px`（`2xl` 为 `240px`）**；移动端 `< 1024px` 为 `z-50` 滑出抽屉（`w-[280px] max-w-[85vw]`）。无搜索入口、无筛选控件、无“加载更多”。现有新建/会话项按钮为 `min-h-[40px]`。 | `220px` 窄列无法横排多筛选器，需采用“搜索触发条 + 筛选折叠面板/角标 + 已选条件摘要”设计；所有新增交互按钮在 `< 768px` 须保证 `min-h-[44px]`；搜索弹窗需用 `z-[60]` 覆盖移动端抽屉。 |
| **控制器与 URL 深链隐患** | `web/src/pages/workbench/useWorkbenchController.ts:118, 235-273, 399-402, 570-691, 694-736, 756-759, 832-875, 1176-1185` | ① L118 仅解构 `[searchParams]`，未写回 URL；② **L736 `bootstrap` 依赖数组包含 `searchParams`**，一旦调用 `setSearchParams` 会重新全量拉取 `nodes/providers/sessions` 并触发整页 loading 闪烁；③ **L718-724 仅在首页 `list` 中查找 `requestedSession`**，分页后深链到历史页会话会被静默丢弃并回退到 `list[0]`；④ **L399-402 `activeSession` 仅在 `sessions` 数组中查找**，若当前会话不在当前分页/筛选结果内，顶栏标题、模型、缓存与压缩状态全部变空；⑤ **L235-273 Demo 模式初始化忽略 URL `?session=`**；⑥ L609 `loadSessionDetail` 未传 `AbortSignal`；⑦ L756-875 SSE 未同步更新 `sessions` 中的 `pendingApprovalsCount`。 | 必须：① `bootstrap` 与 `searchParams` 解耦；② 引入 `detachedActiveSession` 兜底（`sessions.find(...) ?? detachedActiveSession`）；③ 分页外深链会话直接调用 `api.sessions.get(requestedSession)` 并区分 404 与 5xx；④ Demo 模式首屏读取 `?session=`；⑤ `loadSessionDetail` 补齐 `AbortController` + 序列号双保险；⑥ SSE 同步更新 `detachedActiveSession` 标题与活跃会话 `pendingApprovalsCount`。 |
| **滚动导航竞态** | `web/src/pages/workbench/useWorkbenchScrollNavigation.ts:83-94, 300-353, 494-562, 564-629`<br/>`web/src/pages/workbench/chatNavigation.ts:3-11, 219-228, 260-268, 591-626` | ① L300-343 会话加载完成时，在 `rAF` 中**无条件调用 `scrollInstantToBottom()` 与 `clearHighlight()`**，并重置 `isFollowingBottom: true`；② L494-562 `ResizeObserver` 在 `isFollowingBottom === true` 时也会强行拉回底部；③ `findTurnElement` / `handleSelectTurn` 仅识别用户轮次 `[data-turn-id]`。 | 若不介入，深链跳转刚滚动到目标就会被“回底初始化”或 `ResizeObserver` 拉回底部并清空高亮。须新增 `hasPendingDeepLink` 门控并扩展统一锚点跳转/高亮能力，充分复用 `chatNavigation.ts` 纯函数（`computeTurnScrollTargetTop`、`reduceScrollFollowOnTurnJump`、`createScrollSpyLock`）。 |
| **消息气泡与高亮样式** | `web/src/pages/workbench/components/ChatStream.tsx:79-212, 299-310, 361-387, 579-581`<br/>`web/src/index.css:103-116, 160-162` | ① 用户气泡有 `data-turn-id`、`scroll-mt-5` 与 `.apis-turn-highlight`，但**无 `data-message-id`**；② 助手气泡有 `data-message-id`，但**无 `scroll-mt-5` 且完全忽略 `isHighlighted`**（L579 硬编码 `item.role === "user"`）；③ `.apis-turn-highlight` 动画结束时将背景设回 `hsl(var(--primary) / 0.15)`，直接复用在 `bg-card/85` 助手气泡上会造成背景色跳变；④ `AttachmentTile` 已使用显式 `aspectRatio`（Zero-CLS，有利于深链位置稳定）。 | 为用户与助手气泡统一补齐 `data-message-id` 与 `scroll-mt-5`；新增 `.apis-message-highlight`（仅脉冲 `box-shadow` / 边框，兼容浅暗色与 `prefers-reduced-motion`）。 |
| **命令卡片折叠与非受控状态** | `web/src/pages/workbench/components/ToolCallGroup.tsx:50-60, 72, 180-289`<br/>`web/src/pages/workbench/components/ToolCallCard.tsx:122-142, 296-306, 854-887`<br/>`web/src/pages/workbench/WorkbenchPage.tsx:32-35, 148-162, 300-305` | ① `cards.length >= 4` 时进入 `isCompactList`，非 `pending`/`failed` 卡片默认折叠为 `<button data-testid="compact-tool-row-${taskId}">`，**`<ToolCallCard>` 根本未挂载在 DOM 中**；`expandedRowIds` 是非受控本地 `useState`；② `ToolCallCard` 对 `Exit 0` 且 `> 10` 行输出默认折叠（`outputExpanded` 本地 `useState`），展开态有 `max-h-80 overflow-y-auto`；③ `ToolCallCard` 高亮固定使用 `ring-amber-400`；④ `WorkbenchPage.tsx:300` 在 `loading \|\| sessionLoading` 期间会卸载整个 `ChatStream`；⑤ `handleJumpToPending` 直接调 `scrollIntoView` 且维护独立 `highlightedTaskId` 定时器（1800ms）。 | 需向 `ToolCallGroup` 传入一次性展开信号 `forceExpandTask`（展开后用户仍可手动折叠），向 `ToolCallCard` 传入 `forceExpandOutputNonce`（仅当 `match_type === "output"` 时展开长输出）、`data-execution-id={card.taskId}` 与 `highlightTone`（搜索跳转用 `primary`，待审批跳转沿用 `amber`）。统一收口高亮状态与定时器到 `useWorkbenchScrollNavigation`。 |
| **隐藏消息与时间线拼装** | `web/src/pages/workbench/timelineHelpers.ts:131-148, 155-236` (`shouldRenderHistoryMessage`, `assembleWorkbenchTimeline`) | `role='tool'` 及 `content` 与 `reasoningContent` 均为空的 `assistant` 消息（纯 tool-call 轮次）不会被渲染为气泡，但挂在其 `msg.id` 下的 `toolCards` 仍会被渲染为 `tool_group`（`groupKey = msg.id`）。 | 索引层跳过 `TRIM(content) = ''` 的助手消息即可避免搜到空气泡；深链若指向被隐藏的 `msg.id`，前端可回退定位至同 `groupKey` 的 `tool_group` 首卡，否则弹 Toast 提示未找到。 |
| **依赖与测试约束** | `web/package.json:10, 12-26` | 未安装 `cmdk` 或 `@radix-ui/react-dialog`；单元测试通过 `node --test <file list>` 运行纯 TS 模块（无 DOM/Vitest）。 | 搜索弹窗直接用 `createPortal` + Tailwind 参照 `ImageLightbox.tsx` 实现，**不引入新 npm 依赖**；将搜索高亮分段、Demo 检索、深链目标解析、过滤器序列化拆为纯 `.ts` 模块并加入 `package.json` `test` 列表。 |
| **Demo 数据与跨页既有深链** | `web/src/pages/workbench/demoFixtures.ts:202-306, 309-610`<br/>`web/src/pages/audit/ExecutionSnapshotDrawer.tsx:240`<br/>`web/src/pages/nodes/components/NodeDrawer.tsx:1623` | `demoFixtures` 含 4 个会话（`sess_demo_db` 含 10 轮用户提问、1 条 `system` 分割线、3 条待审批、`msg_a2` 下 4 卡并发组 `exec_demo_4..7` 且 `5/6/7` 默认折叠、多段含 ANSI 码的长日志）。`sessions[i].nodes` 未填充，节点绑定存放在 `sessionNodesBySession`。审计页抽屉已跳往 `/workbench?session=...`。 | 非常适合端到端验证深链展开 4 卡折叠组（如 `exec_demo_6`）与 ANSI 摘要清洗；`ExecutionSnapshotDrawer` 可顺带补 `&exec=`（可选 1 行改动）。注意 Demo 模式下需叠加当前活跃会话的内存变更（新建/删除/重命名/发消息/审批）。 |

---

## 2. 数据库索引与检索策略选型

### 2.1 运行时实测环境基线

基于仓库当前 `go.mod` 中的 **`modernc.org/sqlite v1.50.1`**，通过独立探测脚本在本地实测确认以下事实（零猜测）：

- **内嵌 SQLite 版本**：`3.53.1`
- **关键编译选项**：`ENABLE_FTS5`（默认开启）、`LIKE_DOESNT_MATCH_BLOBS`、`MAX_LIKE_PATTERN_LENGTH=50000`（无 ICU）。
- **`trigram` 分词器验证**：
  - `tokenize='trigram case_sensitive 0'` 可正常建表，ASCII 大小写不敏感；
  - 3 字及以上中文（如 `MATCH '"数据库"'`）与含特殊字符子串（如 `MATCH '"pg_hba.conf"'`、`MATCH '"failed_check"'`）均可精确命中；
  - 1~2 字中文（如 `MATCH '"数据"'`）返回 `0`（FTS5 `trigram` 固有 ≥3 字符限制）；
  - **关键踩坑 1（`detail='none'` 不可用）**：在 `trigram` 上设置 `detail='none'` 后，任何 `>3` 字符短语查询（如 `"OOMKilled"`）都会报错：`SQL logic error: fts5: phrase queries are not supported (detail!=full)`。因此 `trigram` **必须使用默认 `detail='full'`**；
  - **关键踩坑 2（外部内容表 `rebuild` 污染）**：若在外部内容 FTS5 表（`content='messages'`）上通过 `WHEN new.role IN ('user','assistant')` 过滤触发器，执行 `VALUES('rebuild')` 会直接全扫 `messages` 把 `system`/`tool` 行重新写入索引；
  - **关键踩坑 3（`VACUUM` 导致 `rowid` 漂移）**：APIS 所有业务表均使用 `TEXT PRIMARY KEY`（无 `INTEGER PRIMARY KEY`），执行 `VACUUM` 会重排隐式 `rowid`，直接以 `content_rowid='rowid'` 绑定会造成外部内容 FTS5 静默错位。
- **实测基准数据**（Windows 本地 Go 1.26 / 内存库 / `modernc.org/sqlite v1.50.1`）：

| 测试场景 | 耗时 / 空间 |
| :--- | :--- |
| `messages` 10,000 行（~4.5 MB）`LIKE` 3 字中文 / 2 字中文 | `13.2 ms` / `9.0 ms` |
| `messages` 10,000 行 FTS5 `trigram` 建索引（`rebuild`） | `239.2 ms` |
| `messages` 10,000 行 FTS5 `trigram` 3 字中文 / ASCII | `< 0.1 ms` / `0.53 ms` |
| `command_executions` 550 行（含 ~82 MB `output_text`）**仅查命令列** `LIKE` | `2.34 ms`（因命令列位于 `output_text` 之前，SQLite 跳过尾部 overflow 页） |
| `command_executions` ~82 MB `output_text` 全表 `LIKE`（未命中） | `185.8 ms`（纯内存；无索引 `ORDER BY created_at DESC LIMIT 100` 触发大列排序飙升至 `1.32 s`） |
| `command_executions` ~23 MB 高熵多样 `output_text`（200×64KB + 20×512KB）全表 `LIKE` / 索引近 50 行 `LIKE` | `48.2 ms` / `22.9 ms` |
| `command_executions` ~23 MB（表实际占 `26.0 MB`）建 FTS5 `trigram`（`detail='full'`） | 耗时 `2.01 s`，索引占 `34.4 MB`（**体积放大 `1.32×`**） |
| `command_executions` FTS5 `trigram` 查询（未命中 / `OOMKilled` / `内存溢`） | `1.00 ms` / `< 0.1 ms` / `0.52 ms` |
| 单行 `~836 KB` `output_text` 带 FTS5 `trigram` 触发器写入 | `75.5 ms` |

### 2.2 候选方案权衡

| 维度 | 方案 A：纯参数化 `LIKE + ESCAPE '\'` | 方案 B：全量字段（含 `output_text`）FTS5 `trigram` + `<3` 字 `LIKE` 回退 | **方案 C（推荐）：分层混合检索**<br/>热文本 FTS5 `trigram` + `<3` 字 `LIKE` + `output_text` 有界分批 `LIKE` |
| :--- | :--- | :--- | :--- |
| **热文本（标题/消息/命令）延迟** | 中（10k 消息 ~10ms；50k 消息 ~60~150ms，随体量线性增长） | 极快（`≥3` 字 `< 1ms`） | **极快（`≥3` 字 `< 1ms`）** |
| **大输出 `output_text` 延迟与单连接阻塞** | 差（500MB 输出全扫内存 ~1.1s，冷盘 3~10s，严重阻塞 `MaxOpenConns(1)`） | `≥3` 字极快（~1ms）；但单次 1MB 写入阻塞 ~75~90ms | **可控**：默认不扫描输出；开启后按 `created_at DESC` 分批（50 行/批）+ 预算上限（`500` 行 / `32 MiB` / `1500ms`），每批仅占连接 ~10~25ms 并让出给待写请求 |
| **磁盘体积膨胀** | 0（仅 B-tree 索引） | **极高**：500MB `output_text` 额外膨胀 **~660MB**（`1.32×`，且需 `detail='full'`），含大量无用 ANSI 字节与重复时间戳 | **极低**：仅索引标题/消息/命令（通常占库总大小 `< 5%`；10k 消息约 +12MB） |
| **迁移 v9 启动耗时** | `< 10 ms` | **极高**：500MB 历史库迁移约 **40~50s**，拖慢容器启动/健康检查 | **极快**：10k 消息回填约 `240 ms` |
| **中文 1~2 字 & 特殊符号** | 原生精确支持 | 需回退 `LIKE` | **原生精确支持**（见 2.4 路由规则） |
| **写入放大** | 无 | `command_executions.Update` 落盘 1MB 输出时显著卡顿 | 极低；且 `trg_cmd_exec_search_au` 仅监听 `UPDATE OF original_command, final_command`，**输出流式更新不触发索引写入** |
| **`VACUUM` 与级联删除安全** | 天然安全 | 若直接 `content='messages'` 存在 `rowid` 漂移与 `rebuild` 污染风险 | 引入 `search_documents(doc_id INTEGER PRIMARY KEY AUTOINCREMENT)` + 独立 contentful `search_documents_fts`，**彻底免疫 `VACUUM` 漂移与 `rebuild` 污染** |
| **BM25 相关性排序** | 不支持（仅启发式） | 支持 | **热文本支持 BM25 + 字段权重 + 时间衰减**；`LIKE` / 输出路径使用字段权重 + 时间衰减 |

**结论**：采用 **方案 C（分层混合检索）**。它精准匹配 APIS “个人开发者轻量化运维平台 + `MaxOpenConns(1)` 单连接 + 1 MiB 终端输出默认不参与检索”的真实负载特征，兼顾毫秒级检索、低磁盘占用、零写放大卡顿与 `VACUUM` 安全性。

> **关于 `search_documents` + `search_documents_fts` 结构说明**：  
> `search_documents` 仅保存轻量元数据与稳定 `doc_id INTEGER PRIMARY KEY AUTOINCREMENT`（**不重复存储正文 `body`**），正文统一存入默认 contentful 的 `search_documents_fts`（以 `rowid = doc_id` 关联）。因为 `search_documents.doc_id` 与 FTS5 内部影子表 `%_content.id` 均为显式 `INTEGER PRIMARY KEY`，**执行 `VACUUM` 绝不会改变二者映射**；同时通过 `UNIQUE(entity_type, entity_id)` 索引，任何 `UPDATE`/`DELETE` 均为 `O(log N)` 查找。  
> **实测验证**：完整 Migration v9 DDL 已在 `modernc.org/sqlite v1.50.1` 上实测通过——包含存量回填、`system`/`tool`/`blocks_json` 零泄漏、标题/命令修改同步、`DELETE FROM sessions` 级联清理、`VACUUM` 后映射一致以及 `fts5('integrity-check')` 零错误。

### 2.3 字段白名单 / 黑名单（安全隔离）

| 分类 | 数据表与列 | 策略 |
| :--- | :--- | :--- |
| **允许检索（白名单）** | `sessions.title` | 写入 `search_documents_fts`（`entity_type='title'`）；列表接口同步支持 `LIKE` 筛选 |
| | `messages.content`（**仅 `role IN ('user', 'assistant')` 且 `TRIM(content) != ''`**） | 写入 `search_documents_fts`（`entity_type='user'` / `'assistant'`） |
| | `command_executions.original_command`、`final_command` | 写入 `search_documents_fts`（`entity_type='command'`）；二者不同时以 `\n` 拼接同时保留修改前后命令；仅当 `include_commands=true` 参与检索 |
| | `command_executions.output_text` | **不入 FTS5**；仅当 `include_output=true` 时走有界分批 `LIKE + ESCAPE '\'` 扫描，摘要经 `ai.StripANSI` 清洗 |
| **严禁检索/返回（黑名单）** | `messages.role IN ('system', 'tool')` | 触发器 `WHEN` 拦截 + 回填 `WHERE` 拦截 + 查询 `WHERE` 纵深防御 |
| | `messages.blocks_json` | 含 Provider 签名、加密推理块（`encrypted_content`）、`redacted_thinking` 及附件内部元数据，**绝不读取/索引** |
| | `messages.tool_calls_json` | 内部结构化调用 JSON，避免噪声与重复（命令已由 `command_executions` 覆盖） |
| | `sessions.system_prompt_snapshot`、`prompt_snapshot_meta_json`、`rollup_summary_text` | 提示词快照体量大且含全局/节点上下文快照，**绝不索引**（列表查询亦不读取快照原文） |
| | `llm_providers.api_key_encrypted`、`oauth_tokens_encrypted`、`extra_config_json` | 加密凭证，**绝不触碰** |
| | `nodes.secret_hash`、`session_attachments.storage_key`、`settings.value_json` | 节点密钥哈希、内部磁盘存储路径、管理员密码哈希，**绝不触碰** |

### 2.4 关键词解析、转义与查询路由规则

1. **规范化与限流**：
   - `raw := strings.TrimSpace(q)`；为空返回 `400 (empty_query)`。
   - `utf8.RuneCountInString(raw) > 200` 返回 `400 (query_too_long)`。
   - 按空白拆词 `terms := strings.Fields(raw)`，按 `strings.ToLower` 去重（保留首次原始顺序）；`len(terms) > 8` 返回 `400 (too_many_terms)`。
   - 多词语义为**单文档内 `AND`**（即同一条标题/消息/命令/输出需同时包含全部词项，不限顺序），保证命中片段与定位语义明确。
2. **严格转义函数**（位于 `internal/server/store/search.go`，必须有单元测试）：
   - `escapeLikePattern(term string) string`：**先**替换 `\` → `\\`，再替换 `%` → `\%`、`_` → `\_`，外层拼接 `"%" + escaped + "%"` 并配合 SQL `ESCAPE '\'`。
   - `quoteFTS5Phrase(term string) string`：将所有 `"` 替换为 `""`，外层包裹 `"`。彻底禁用 FTS5 的 `AND/OR/NOT/NEAR/*/^/:/()` 语法操作符，确保搜索 `nginx -t`、`10.0.0.10:5432`、`NOT found`、`100%`、`a"b` 等运维文本永不报语法错误或发生操作符注入。
3. **大小写与 Unicode 行为**：
   - FTS5 `trigram case_sensitive 0` 对 ASCII 及常见 Unicode 折叠不敏感；SQLite `LIKE` 对 ASCII（`A-Z` ↔ `a-z`）不敏感，CJK 无大小写。
4. **分流路由矩阵**（将 `terms` 分为 `ftsTerms`（`runeCount >= 3`）与 `likeTerms`（`runeCount < 3`））：

| 词项组合示例 | 分类 | 热文本（标题/消息/命令）执行路径 | `output_text`（开启 `include_output` 时） |
| :--- | :--- | :--- | :--- |
| `nginx`、`数据库`、`pg_hba.conf`、`502` | `len(ftsTerms) > 0, len(likeTerms) == 0` | `search_documents_fts MATCH '"term1" "term2"'`（`JOIN search_documents JOIN sessions`），**带显式排序截断 `LIMIT 1001`**（`sort=relevance` 按 `bm25(search_documents_fts) ASC, d.created_at DESC`；`sort=updated_at` 按 `s.updated_at DESC, d.created_at DESC`；超过 1000 条标记 `candidates_capped=true` 并截断至 1000） | 有界分批 `LIKE + ESCAPE '\'`（全部词项 `AND`） |
| `慢`、`磁盘`、`DB`、`磁盘 告警` | `len(ftsTerms) == 0, len(likeTerms) > 0` | **回退直查基表**（`sessions`、`messages WHERE role IN ('user','assistant') AND TRIM(content)!=''`、`command_executions` 不读 `output_text`，且对 `command_executions` 使用与 FTS5 完全一致的 `original_command`/`final_command` 拼接表达式做多词 `AND`，并复用同一 `classifyCommandFieldMatch` 辅助函数判定 `original`/`final`/`both`），使用参数化 `LIKE ? ESCAPE '\'` + `AND`；每表按 `created_at DESC` / `updated_at DESC` 设置上限 `500` 条命中（超过记 `candidates_capped=true`） | 同上 |
| `nginx 慢`、`pg_hba 54` | `len(ftsTerms) > 0, len(likeTerms) > 0` | **混合**：先用 `FTS5 MATCH` 过滤 `ftsTerms` 缩小候选集，再在同一 SQL 中附加 `AND f.body LIKE ? ESCAPE '\'` 过滤 `likeTerms`，同样按 `sort` 显式排序后 `LIMIT 1001` | 同上 |

5. **`output_text` 有界分批扫描算法（防单连接阻塞 + 防 ANSI 误报）**：
   - 使用键集游标 `(c.created_at, c.id) < (?, ?)` 按 `ORDER BY c.created_at DESC, c.id DESC LIMIT 50` 走索引 `idx_cmd_exec_created_at_id`（若指定 `session_id` / `node_id` 则先走对应复合索引并附加 `from`/`to` 与 `session_nodes` 过滤），**绝不对 `output_text` 列做外部排序**。
   - 每批 SQL 仅返回 `(c.id, c.session_id, c.node_id, c.created_at, LENGTH(CAST(c.output_text AS BLOB)) AS byte_len, matched, CASE WHEN matched THEN c.output_text ELSE '' END AS output_text)`，未命中行不将 1 MiB 文本拷贝到 Go 堆内存；`matched` 在 SQL 内用全部 `terms` 的 `c.output_text LIKE ? ESCAPE '\'` `AND` 判定。
   - **ANSI 误报剔除与就地裁剪防内存峰值**：对 `matched == 1` 的行，在批次循环内当场调用 `ai.StripANSI`（经由 `SanitizeOutput` 回调注入，保持 `store` 与 `ai` 零循环依赖）清洗并二次校验是否仍包含全部词项（不区分 ASCII 大小写），过滤掉仅命中 `\x1b[31m` 等转义序列内部的伪命中；校验通过后**当场生成 rune 安全的 `snippet` 与 `snippet_segments` 并立即丢弃原始 `output_text`**，避免将最多 `200 × 1 MiB` 原始大文本留存至分组/排序阶段。
   - **单次请求硬预算**：`maxOutputScanRows = 500`、`maxOutputScanBytes = 32 MiB`、`maxOutputHits = 200`、查询子上下文 `context.WithTimeout(ctx, 1500*time.Millisecond)`。每批结束立即 `rows.Close()` 归还连接到池中（让等待中的心跳/消息写入插入执行）并检查 `ctx.Err()` 与预算；若触发任一上限且游标仍有剩余行，标记 `output_scan_truncated = true` 及 `output_scan_limit_reason`（`"row_limit" | "byte_limit" | "timeout"`）并返回已收集到的部分结果（**超时降级而非整体 500**；若上游 HTTP 客户端取消 `r.Context().Err() == context.Canceled` 则直接中止返回）。
   - **已知局限声明**：若原始输出中被 ANSI 颜色码从词中间切断（例如 `\x1b[31mERR\x1b[0mOR`），`output_text LIKE '%ERROR%'` 不会命中；鉴于运维终端通常按整词/整行着色，且不值得为该极端情况翻倍存储一份清洗版 1 MiB 文本，本期接受该权衡并在文档中明示。

### 2.5 大输出与高并发性能压测预期

| 数据规模 | 场景 | 预期 P50 / P95（热页缓存） | 备注 |
| :--- | :--- | :--- | :--- |
| **中小规模**（200 会话 / 5k 消息 / 2k 命令 / 50MB 输出） | `GET /sessions?limit=30` | `1~3 ms` / `8 ms` | 5 次 SQL（重构前 ~1,001 次 SQL） |
| | `GET /sessions/search?q=pg_hba`（FTS5） | `1~2 ms` / `6 ms` | 候选 `< 100` |
| | `GET /sessions/search?q=磁盘`（2 字 LIKE） | `4~6 ms` / `15 ms` | 直查 `sessions` + `messages` |
| | `GET /sessions/search?q=OOMKilled&include_output=true` | `15~45 ms` / `120 ms` | 分批扫描，命中即停 |
| **大规模**（2,000 会话 / 50k 消息 / 20k 命令 / 500MB 输出） | `GET /sessions?limit=30&node_id=n1` | `2~5 ms` / `12 ms` | 走 `idx_session_nodes_node_session` 覆盖索引 |
| | `GET /sessions/search?q=postgresql`（FTS5） | `2~5 ms` / `15 ms` | 候选上限 1,000 |
| | `GET /sessions/search?q=慢`（1 字 LIKE） | `40~80 ms` / `180 ms` | 线性扫描 ~50MB 消息 |
| | `GET /sessions/search?q=rare_err&include_output=true` | `80~180 ms` / `400~800 ms` | 受 `32 MiB` / `500` 行 / `1.5s` 预算截断，单批占锁 `< 30ms`，冷盘极端场景触发 `timeout` 降级 |

> **后续演进预留**：若未来单实例 `output_text` 超过 1 GB 且出现多标签页高频并发检索，可在 `SQLiteStore` 中为**非 `:memory:` 文件库**增加独立只读连接池（`mode=ro&query_only=ON`，`MaxOpenConns(4)`）专供 `ListFiltered` 与 `Search` 使用，彻底利用 WAL 并发读能力（本期无需改动 `OpenSQLite`）。

### 2.6 Migration v9 完整 DDL 与兼容性/回滚说明

新增至 `internal/server/store/migrations.go` 的 `schemaMigrations` 切片末尾（`version: 9, name: "009_session_search_index"`）：

```sql
-- 1. 辅助 B-tree 覆盖/复合索引（加速列表筛选、2 字 LIKE 回退与输出键集分页）
CREATE INDEX IF NOT EXISTS idx_session_nodes_node_session
	ON session_nodes(node_id, session_id);

CREATE INDEX IF NOT EXISTS idx_messages_role_created
	ON messages(role, created_at DESC, id DESC)
	WHERE role IN ('user', 'assistant');

CREATE INDEX IF NOT EXISTS idx_cmd_exec_created_id
	ON command_executions(created_at DESC, id DESC);

-- 2. 稳定整数主键映射表（免疫 VACUUM rowid 重排，且 via FK CASCADE 自动跟随会话删除）
CREATE TABLE IF NOT EXISTS search_documents (
	doc_id      INTEGER PRIMARY KEY AUTOINCREMENT,
	entity_type TEXT NOT NULL CHECK (entity_type IN ('title', 'user', 'assistant', 'command')),
	entity_id   TEXT NOT NULL,
	session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	node_id     TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	UNIQUE(entity_type, entity_id)
);

CREATE INDEX IF NOT EXISTS idx_search_documents_session
	ON search_documents(session_id);

CREATE INDEX IF NOT EXISTS idx_search_documents_type_created
	ON search_documents(entity_type, created_at DESC);

-- 3. 独立 contentful FTS5 虚表（rowid 与 search_documents.doc_id 一一对应，仅存白名单正文）
CREATE VIRTUAL TABLE IF NOT EXISTS search_documents_fts USING fts5(
	body,
	tokenize='trigram case_sensitive 0'
);

-- 4. search_documents 删除同步触发器（覆盖主动删除与 sessions/nodes 外键 CASCADE 删除）
CREATE TRIGGER IF NOT EXISTS trg_search_documents_ad
AFTER DELETE ON search_documents BEGIN
	DELETE FROM search_documents_fts WHERE rowid = old.doc_id;
END;

-- 5. sessions 标题同步触发器（仅监听 title 变更，UpdateCacheStats/affinity 等高频更新零开销）
CREATE TRIGGER IF NOT EXISTS trg_sessions_search_ai
AFTER INSERT ON sessions BEGIN
	INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
	VALUES ('title', new.id, new.id, '', new.updated_at);
	INSERT INTO search_documents_fts(rowid, body)
	VALUES (last_insert_rowid(), new.title);
END;

CREATE TRIGGER IF NOT EXISTS trg_sessions_search_au
AFTER UPDATE OF title ON sessions
WHEN old.title IS NOT new.title BEGIN
	UPDATE search_documents
		SET created_at = new.updated_at
		WHERE entity_type = 'title' AND entity_id = new.id;
	DELETE FROM search_documents_fts
		WHERE rowid = (
			SELECT doc_id FROM search_documents
			WHERE entity_type = 'title' AND entity_id = new.id
		);
	INSERT INTO search_documents_fts(rowid, body)
		SELECT doc_id, new.title
		FROM search_documents
		WHERE entity_type = 'title' AND entity_id = new.id;
END;

-- 6. messages 同步触发器（严格仅索引 user/assistant 非空 content，跳过 system/tool/空气泡/blocks_json）
CREATE TRIGGER IF NOT EXISTS trg_messages_search_ai
AFTER INSERT ON messages
WHEN new.role IN ('user', 'assistant') AND TRIM(new.content) != '' BEGIN
	INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
	VALUES (new.role, new.id, new.session_id, '', new.created_at);
	INSERT INTO search_documents_fts(rowid, body)
	VALUES (last_insert_rowid(), new.content);
END;

CREATE TRIGGER IF NOT EXISTS trg_messages_search_au
AFTER UPDATE OF content, role ON messages
WHEN old.content IS NOT new.content OR old.role IS NOT new.role BEGIN
	DELETE FROM search_documents
		WHERE entity_type IN ('user', 'assistant') AND entity_id = old.id;
	INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
		SELECT new.role, new.id, new.session_id, '', new.created_at
		WHERE new.role IN ('user', 'assistant') AND TRIM(new.content) != '';
	INSERT INTO search_documents_fts(rowid, body)
		SELECT doc_id, new.content
		FROM search_documents
		WHERE entity_type = new.role AND entity_id = new.id
		  AND new.role IN ('user', 'assistant') AND TRIM(new.content) != '';
END;

CREATE TRIGGER IF NOT EXISTS trg_messages_search_ad
AFTER DELETE ON messages BEGIN
	DELETE FROM search_documents
		WHERE entity_type IN ('user', 'assistant') AND entity_id = old.id;
END;

-- 7. command_executions 同步触发器（仅索引 original_command/final_command，忽略 output_text 与状态更新）
CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_ai
AFTER INSERT ON command_executions BEGIN
	INSERT INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
	VALUES ('command', new.id, new.session_id, new.node_id, new.created_at);
	INSERT INTO search_documents_fts(rowid, body)
	VALUES (
		last_insert_rowid(),
		CASE
			WHEN new.final_command != '' AND new.final_command != new.original_command
			THEN new.original_command || char(10) || new.final_command
			ELSE COALESCE(NULLIF(new.final_command, ''), new.original_command)
		END
	);
END;

CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_au
AFTER UPDATE OF original_command, final_command ON command_executions
WHEN old.original_command IS NOT new.original_command
  OR old.final_command IS NOT new.final_command BEGIN
	DELETE FROM search_documents_fts
		WHERE rowid = (
			SELECT doc_id FROM search_documents
			WHERE entity_type = 'command' AND entity_id = new.id
		);
	INSERT INTO search_documents_fts(rowid, body)
		SELECT doc_id,
			CASE
				WHEN new.final_command != '' AND new.final_command != new.original_command
				THEN new.original_command || char(10) || new.final_command
				ELSE COALESCE(NULLIF(new.final_command, ''), new.original_command)
			END
		FROM search_documents
		WHERE entity_type = 'command' AND entity_id = new.id;
END;

CREATE TRIGGER IF NOT EXISTS trg_cmd_exec_search_ad
AFTER DELETE ON command_executions BEGIN
	DELETE FROM search_documents
		WHERE entity_type = 'command' AND entity_id = old.id;
END;

-- 8. 存量历史数据一次性幂等回填（绝不使用 FTS5 'rebuild' 命令）
INSERT OR IGNORE INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
	SELECT 'title', id, id, '', updated_at FROM sessions;

INSERT OR IGNORE INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
	SELECT role, id, session_id, '', created_at
	FROM messages
	WHERE role IN ('user', 'assistant') AND TRIM(content) != '';

INSERT OR IGNORE INTO search_documents(entity_type, entity_id, session_id, node_id, created_at)
	SELECT 'command', id, session_id, node_id, created_at FROM command_executions;

INSERT INTO search_documents_fts(rowid, body)
	SELECT d.doc_id, s.title
	FROM search_documents d
	JOIN sessions s ON d.entity_type = 'title' AND d.entity_id = s.id
	WHERE NOT EXISTS (SELECT 1 FROM search_documents_fts f WHERE f.rowid = d.doc_id);

INSERT INTO search_documents_fts(rowid, body)
	SELECT d.doc_id, m.content
	FROM search_documents d
	JOIN messages m ON d.entity_type IN ('user', 'assistant') AND d.entity_id = m.id
	WHERE NOT EXISTS (SELECT 1 FROM search_documents_fts f WHERE f.rowid = d.doc_id);

INSERT INTO search_documents_fts(rowid, body)
	SELECT d.doc_id,
		CASE
			WHEN c.final_command != '' AND c.final_command != c.original_command
			THEN c.original_command || char(10) || c.final_command
			ELSE COALESCE(NULLIF(c.final_command, ''), c.original_command)
		END
	FROM search_documents d
	JOIN command_executions c ON d.entity_type = 'command' AND d.entity_id = c.id
	WHERE NOT EXISTS (SELECT 1 FROM search_documents_fts f WHERE f.rowid = d.doc_id);
```

- **事务与兼容性说明**：
  - `Migrate`（`migrations.go:274`）在单个 `WithTx` 内执行全部语句，任一语句失败整批自动回滚，不会留下半成品索引。
  - **向前兼容**：旧版 v8 数据库升级至新版自动执行 v9 迁移，不修改任何既有业务表的列定义或数据；`DELETE` 节点时经 `command_executions.node_id ON DELETE CASCADE` 自动清理对应 `command` 索引；`DELETE` 会话时自动级联清理全部关联索引。
  - **向后/降级兼容性**：若需将二进制回退到 v8 版本且**保留已升级数据库**，v8 的 `Migrate` 仅检查 `version <= 8` 不会报错，但建议在降级前先执行下方回滚脚本清理触发器（避免旧版 `modernc.org/sqlite` 若无 FTS5 时写失败；不过同为 `modernc.org/sqlite` 且未改主表列，保留触发器亦可正常运行）。
- **手工回滚脚本**（APIS 当前迁移框架与 `v1~v8` 一致为前向迁移；以下脚本供运维应急回滚，**无任何业务数据丢失**）：

```sql
BEGIN IMMEDIATE;
DROP TRIGGER IF EXISTS trg_cmd_exec_search_ad;
DROP TRIGGER IF EXISTS trg_cmd_exec_search_au;
DROP TRIGGER IF EXISTS trg_cmd_exec_search_ai;
DROP TRIGGER IF EXISTS trg_messages_search_ad;
DROP TRIGGER IF EXISTS trg_messages_search_au;
DROP TRIGGER IF EXISTS trg_messages_search_ai;
DROP TRIGGER IF EXISTS trg_sessions_search_au;
DROP TRIGGER IF EXISTS trg_sessions_search_ai;
DROP TRIGGER IF EXISTS trg_search_documents_ad;
DROP TABLE   IF EXISTS search_documents_fts;
DROP TABLE   IF EXISTS search_documents;
DROP INDEX   IF EXISTS idx_cmd_exec_created_id;
DROP INDEX   IF EXISTS idx_messages_role_created;
DROP INDEX   IF EXISTS idx_session_nodes_node_session;
DELETE FROM schema_migrations WHERE version = 9;
COMMIT;
```

- **Store 层新增接口与模型**（不破坏既有方法签名）：
  - `SessionRepository`：保留 `List(ctx)` 不变（避免破坏既有单测与调用方），新增：
    - `ListFiltered(ctx context.Context, filter SessionFilter) ([]*SessionListRow, int, error)`（其中 `SessionListRow` 嵌入 `*Session` 并附带 `PromptFrozen bool`，SQL 用 `CASE WHEN TRIM(s.system_prompt_snapshot) != '' THEN 1 ELSE 0 END` 避免读取大文本快照）。
    - `ListNodesBySessionIDs(ctx context.Context, sessionIDs []string) (map[string][]*SessionNode, error)`。
    - `Search(ctx context.Context, filter SessionSearchFilter) (*SessionSearchPage, error)`（或挂在 `SessionRepository` 上，与 `CommandExecutionRepository.ListAudit` 风格一致）。
  - `NodeRepository`：新增 `ListByIDs(ctx context.Context, ids []string) ([]*Node, error)`（供 `handleListSessions` 与 `handleSearchSessions` 批量拉取关联节点；空切片返回 `nil, nil`；按 500 分块防 SQLite 参数上限）。

---

## 3. HTTP API 契约定义

所有接口均挂载在 `/api/v1/` 管理员鉴权中间件（`Server.AuthMiddleware`）之下；未认证返回 `401 Unauthorized`。时间参数统一复用 `internal/server/api/audit.go:118` 的 `parseFlexibleTime`（支持 `RFC3339Nano`、`RFC3339`、Unix 秒、Unix 毫秒）。错误响应统一复用 `writeAPIErrorCode`（`{"error": "...", "code": "..."}`，与 `attachments.go:56` / `upgrades.go:181` 保持一致）。

### 3.1 会话列表分页与筛选：`GET /api/v1/sessions`（增强，向后兼容）

#### Query 参数（全部可选）

| 参数名 | 类型 | 默认值 / 范围 | 语义说明 |
| :--- | :--- | :--- | :--- |
| `q` | `string` | `""`（最大 200 runes） | 按**会话标题**模糊匹配（参数化 `LIKE + ESCAPE '\'`，多词按空白拆分为 `AND`，支持 1 字中文与 `%`/`_`/`\`）。不检索消息正文。 |
| `node_id` | `string` | `""` | 仅返回当前绑定了指定 `node_id` 的会话（`EXISTS` 查 `session_nodes`）。 |
| `from` | `string` | `""` | `sessions.updated_at >= from`（闭区间）。 |
| `to` | `string` | `""` | `sessions.updated_at <= to`（闭区间）。若同时传入 `from` 且 `from > to`，返回 `400`。 |
| `has_pending_approvals` | `bool` | 省略（不筛选） | 仅接受 `true` / `false`（经 `strings.ToLower` 严格校验，拒绝 `"1"`/`"yes"`/`"2"`）。基于请求开始时 `orchestrator.ListPendingApprovals("")` 的一次性内存快照过滤。 |
| `limit` | `int` | 默认 `50`，最大 `200` | 必须 `> 0`；超过 `200` 自动 clamp 至 `200`（与 `audit.go:36`、`upgrades.go:276` 一致）。 |
| `offset` | `int` | 默认 `0` | 必须 `>= 0`。 |

排序固定为 `updated_at DESC, id ASC`（与现有 `sqlite_repos.go:474` 一致）。

#### 响应体（`200 OK`，`SessionListResponse`）

```json
{
  "sessions": [
    {
      "id": "sess_a1b2c3d4e5f60718293a",
      "title": "应用 A 连不上 DB 排查",
      "title_source": "manual",
      "llm_provider_id": "llm_deepseek_v3",
      "auto_mode_until": null,
      "affinity_epoch": 1,
      "affinity_key": "sess_a1b2c3d4e5f60718293a-e1",
      "supports_affinity_routing": true,
      "prompt_frozen": true,
      "cache_stats": { "v": 1, "requests": 4 },
      "context_budget": { "estimated_tokens": 12400, "context_window": 128000 },
      "rollup_state": { "rollup_count": 0 },
      "created_at": "2026-12-17T05:10:00Z",
      "updated_at": "2026-12-17T05:45:12Z",
      "nodes": [
        {
          "session_id": "sess_a1b2c3d4e5f60718293a",
          "node_id": "node_app01",
          "name": "app-01",
          "status": "online",
          "connect_mode": "direct",
          "color_token": "blue",
          "added_at": "2026-12-17T05:10:00Z"
        }
      ],
      "pending_approvals_count": 2,
      "is_running": false
    }
  ],
  "total": 42,
  "limit": 30,
  "offset": 0,
  "has_more": true,
  "server_time": "2026-12-17T05:56:20Z"
}
```

#### 向后兼容性与 N+1 消除

- **向后兼容**：保留顶层 `sessions` 数组（空结果序列化为 `[]` 而非 `null`）及每个 `SessionResponse` 的全部既有字段名与语义；新增的 `total`、`limit`、`offset`、`has_more`、`server_time` 均为增量字段。无参数调用 `GET /api/v1/sessions` 默认返回最新 50 条（既有测试与单测库均 `< 50` 条；前端工作台显式传 `limit=30` 并通过 `has_more` 加载后续页）。
- **N+1 消除后查询链路**（无论会话数 `N` 或每会话绑定节点数 `K`，均收敛为 **`O(1)` = 最多 5 次 SQL + 2 次锁快照**）：
  1. `orchestrator.ListPendingApprovals("")`（1 次锁）→ `pendingCounts map[string]int` 与 `pendingIDs`；
  2. `s.snapshotRunningSessions()`（1 次 `runsMu` 锁）→ `runningSet map[string]struct{}`；
  3. 若 `has_pending_approvals=true` 且 `len(pendingIDs) == 0`，直接返回空响应（**0 次 SQL**）；
  4. `Sessions().ListFiltered(ctx, filter)`（2 次 SQL：`COUNT(1)` + 分页 `SELECT`，不读 `system_prompt_snapshot` 原文）；
  5. 若当前页非空：`Sessions().ListNodesBySessionIDs`（1 次 SQL）→ 收集去重 `nodeIDs` → `Nodes().ListByIDs`（1 次 SQL，合并 `hub.GetNodeState` 至 `map[string]NodeResponse`）→ `LLMProviders().List`（1 次 SQL，构建 `providerByID` 与 `defaultProvider`）；
  6. 通过提取的公共函数 `buildSessionResponseWithLookups(row, lookups)` 组装 DTO（单会话 `buildSessionResponse` 亦可复用该函数，避免逻辑分叉）。

---

### 3.2 跨会话全文检索：`GET /api/v1/sessions/search`（新增）

#### Query 参数

| 参数名 | 类型 | 必填 | 默认值 / 范围 | 语义说明 |
| :--- | :--- | :--- | :--- | :--- |
| `q` | `string` | **是** | 1~200 runes，最多 8 个空白分词 | 检索关键词（支持 1~2 字中文、多词单文档 `AND`、自动转义 `%`/`_`/`\` 及 FTS5 符号）。 |
| `include_commands` | `bool` | 否 | `false` | 是否包含 `command_executions.original_command` 与 `final_command`。 |
| `include_output` | `bool` | 否 | `false` | 是否包含 `command_executions.output_text`（走有界分批 `LIKE` 扫描，摘要经 ANSI 清洗）。 |
| `session_id` | `string` | 否 | `""` | 可选限定在单个会话内检索。 |
| `node_id` | `string` | 否 | `""` | 仅返回**会话绑定了该节点**的结果；对 `command`/`output` 命中，**同时要求** `command_executions.node_id = node_id`（避免跨节点噪声）。 |
| `from` | `string` | 否 | `""` | 按**会话 `updated_at >= from`** 过滤（闭区间），与 `GET /sessions` 口径保持一致。 |
| `to` | `string` | 否 | `""` | 按**会话 `updated_at <= to`** 过滤（闭区间）；`from > to` 返回 `400`。 |
| `sort` | `string` | 否 | `"relevance"` | `"relevance"`（相关性优先）或 `"updated_at"`（按会话最新更新时间倒序）。 |
| `limit` | `int` | 否 | 默认 `20`，最大 `50` | 每页返回的**命中会话组数**（超过 50 clamp 至 50）。 |
| `offset` | `int` | 否 | 默认 `0` | 会话组分页偏移量（`>= 0`）。 |
| `hits_per_session` | `int` | 否 | 默认 `3`，最大 `10` | 每个会话组内最多展开返回的代表性命中条数（超过 10 clamp 至 10）；`match_count` 始终反映该会话在扫描范围内的真实命中总数。 |

#### 相关性排序公式（`sort=relevance`）

- 单条命中得分：`hitScore = fieldWeight + bm25Boost + exactBonus + recencyBoost`
  - `fieldWeight`：`title = 10.0`、`user = 4.0`、`command = 3.0`、`assistant = 2.5`、`output = 1.5`；
  - `bm25Boost`：FTS5 命中时 SQLite `bm25()` 返回负值（越小越相关），取 `2.0 * (1.0 - 1.0 / (1.0 + math.Max(0, -bm25Val)))`（平滑映射至 `[0, 2.0)`）；`LIKE` 命中时为 `0`；
  - `exactBonus`：仅 `title` 完全等于或前缀匹配规范化 `q` 时 `+3.0` / `+1.5`；
  - `recencyBoost`：`1.0 / (1.0 + ageDays / 30.0)`（`[0, 1.0]`，作为柔和的新鲜度加权）；其中 **`entity_type='title'` 命中的 `created_at` 与 `recencyBoost` 均直接取 `JOIN` 后的 `sessions.updated_at`**，不依赖 `search_documents.created_at`。
- 会话组得分：`groupScore = maxHitScore + 0.35 * math.Log1p(float64(matchCount - 1))`，平局按 `session_updated_at DESC, session_id ASC`。
- `sort=updated_at` 时按 `session_updated_at DESC, groupScore DESC, session_id ASC`。
- 单会话组内 `matches` 按 `score DESC, created_at DESC` 排序取前 `hits_per_session` 条。

#### 响应体（`200 OK`，`SessionSearchResponse`）

```json
{
  "query": "pg_hba",
  "terms": ["pg_hba"],
  "sort": "relevance",
  "include_commands": true,
  "include_output": false,
  "items": [
    {
      "session_id": "sess_a1b2c3d4e5f60718293a",
      "session_title": "应用 A 连不上 DB 排查",
      "session_updated_at": "2026-12-17T05:45:12Z",
      "nodes": [
        {
          "session_id": "sess_a1b2c3d4e5f60718293a",
          "node_id": "node_db01",
          "name": "db-01",
          "status": "online",
          "connect_mode": "relay",
          "color_token": "purple",
          "added_at": "2026-12-17T05:10:00Z"
        }
      ],
      "pending_approvals_count": 2,
      "match_count": 5,
      "matches": [
        {
          "match_type": "user",
          "session_id": "sess_a1b2c3d4e5f60718293a",
          "message_id": "msg_u3",
          "execution_id": null,
          "snippet": "请检查 db-01 的 pg_hba.conf 规则顺序 顺便确认 app_rw 用户的加密方式…",
          "snippet_segments": [
            { "text": "请检查 db-01 的 ", "match": false },
            { "text": "pg_hba", "match": true },
            { "text": ".conf 规则顺序 顺便确认 app_rw 用户的加密方式…", "match": false }
          ],
          "created_at": "2026-12-17T05:12:00Z",
          "score": 5.84
        },
        {
          "match_type": "command",
          "command_field": "final",
          "session_id": "sess_a1b2c3d4e5f60718293a",
          "message_id": null,
          "execution_id": "exec_demo_5",
          "node_id": "node_db01",
          "node_name": "db-01",
          "snippet": "cp -p /etc/postgresql/16/main/pg_hba.conf /etc/postgresql/16/main/pg_hba.conf.bak…",
          "snippet_segments": [
            { "text": "cp -p /etc/postgresql/16/main/", "match": false },
            { "text": "pg_hba", "match": true },
            { "text": ".conf /etc/postgresql/16/main/", "match": false },
            { "text": "pg_hba", "match": true },
            { "text": ".conf.bak…", "match": false }
          ],
          "created_at": "2026-12-17T05:42:00Z",
          "score": 4.72
        }
      ]
    }
  ],
  "total_sessions": 1,
  "total_hits": 5,
  "limit": 20,
  "offset": 0,
  "has_more": false,
  "candidates_capped": false,
  "output_scan_truncated": false,
  "server_time": "2026-12-17T05:56:20Z"
}
```

#### 字段约束与摘要分段设计（防 XSS & 消除 UTF-8/UTF-16 偏移漂移）

- **`match_type` 枚举**：`"title"`（标题）| `"user"`（提问）| `"assistant"`（回复）| `"command"`（命令）| `"output"`（输出）。
- **定位 ID 约定**：
  - `title`：`message_id = null`、`execution_id = null`；
  - `user` / `assistant`：`message_id = "<id>"`、`execution_id = null`；
  - `command` / `output`：`message_id = null`、`execution_id = "<id>"`（附带 `node_id`、`node_name`；`command` 额外附带 `command_field: "original" | "final" | "both"`，解释为何被人工修改过的命令命中）。
- **为何返回 `snippet_segments` 而非 HTML 或字符偏移**：
  - 绝不在服务端拼接 `<mark>` HTML，从根源杜绝 XSS；
  - Go 字符串按 UTF-8 字节/Unicode rune 索引，而 JS `String.prototype.slice` 按 UTF-16 码元索引，若正文含非 BMP Emoji（如 `🔥`）会导致偏移错位或截断代理对。服务端在 **rune 切片**上截取以首个命中为中心、总长 `<= 160` runes（首尾折叠空白并加 `…`）的窗口，再用纯字符串不区分大小写扫描合并重叠区间，直接输出 `[]SnippetSegment{{Text, Match}}` 与等价纯文本 `snippet`。
  - 性能保护：对热文本（标题/消息/命令），**仅对当前页最终返回的 `limit × hits_per_session` 条命中**（最多 `50 × 10 = 500` 条）执行摘要裁剪与分段；对 `output` 命中，在扫描批次循环内经 `ai.StripANSI` 二次校验后**当场生成 `snippet` / `snippet_segments` 并立即释放原始 `output_text`**，彻底杜绝大输出留存导致的内存峰值。
  - `output_scan_limit_reason` 仅在 `output_scan_truncated == true` 时输出（`"row_limit" | "byte_limit" | "timeout"`）。
  - `candidates_capped` 当热文本候选数达到上限（FTS5 `1000` 或 `<3` 字回退单表 `500`）时为 `true`，提示用户可进一步细化关键词。
- **单页聚合后的批量补全**：对当前页命中的 `session_id` 与 `node_id`，复用 `ListNodesBySessionIDs`、`Nodes().ListByIDs` 与 `orchestrator.ListPendingApprovals("")` 一次批量回填，零 N+1。

### 3.3 错误码规范（脱敏）

| HTTP Status | `code` | `error`（面向客户端脱敏文案） | 触发场景 |
| :--- | :--- | :--- | :--- |
| `400` | `empty_query` | `search query q is required` | `/sessions/search` 缺失 `q` 或全为空白 |
| `400` | `query_too_long` | `search query exceeds 200 characters` | `q` 超过 200 runes |
| `400` | `too_many_terms` | `search query contains too many terms (max 8)` | 空白分词去重后超过 8 个 |
| `400` | `invalid_limit` | `invalid limit parameter` | `limit` 非整数或 `<= 0` |
| `400` | `invalid_offset` | `invalid offset parameter` | `offset` 非整数或 `< 0` |
| `400` | `invalid_hits_per_session` | `invalid hits_per_session parameter` | `hits_per_session` 非整数或 `<= 0` |
| `400` | `invalid_from` | `invalid from timestamp` | `from` 无法被 `parseFlexibleTime` 解析 |
| `400` | `invalid_to` | `invalid to timestamp` | `to` 无法被 `parseFlexibleTime` 解析 |
| `400` | `invalid_time_range` | `from timestamp must not be after to timestamp` | `from > to` |
| `400` | `invalid_boolean` | `invalid boolean parameter` | `has_pending_approvals` / `include_commands` / `include_output` 非 `true`/`false` |
| `400` | `invalid_sort` | `sort must be relevance or updated_at` | `sort` 非法枚举 |
| `401` | （沿用 `auth.go`） | `unauthorized` | 缺少或无效管理员凭证 |
| `500` | `sessions_query_failed` | `failed to list sessions` / `failed to search sessions` | 数据库异常（详细错误仅记录服务端日志） |

> 注：客户端主动中止请求（`errors.Is(err, context.Canceled)`）时不记录 `ERROR` 级别告警，避免用户快速输入触发 `AbortController` 产生日志风暴。

---

## 4. 前端交互与状态机设计

### 4.1 URL 深链契约与路由同步

- **支持的参数**：`/workbench?session=<id>[&msg=<id> | &exec=<id>][&demo=1][&node=<id>]`
  - 若 URL 同时出现 `msg` 与 `exec`，**`exec` 优先**（粒度更细）；
  - 保留既有 `&demo=1` 与 `&node=<id>`（`NodesPage.tsx:953`）参数不丢失。
- **历史记录策略**：
  - 点击搜索命中项跳转到**不同会话或不同目标**：使用 `setSearchParams(next, { replace: false })` 压入历史栈，支持浏览器**前进/后退**；
  - 仅在 `bootstrap` 补全默认会话或目标 404 清理无效参数、或用户切换会话/新建/删除/手动点击时间线清除 `msg`/`exec` 时：使用 `{ replace: true }`；
  - 重复点击同一命中项（URL 未变）：递增内存 `nonce`，仍触发重新滚动与高亮脉冲。
- **解除 `bootstrap` 对 `searchParams` 的依赖**：
  - 在 `useWorkbenchController.ts` 中用 `initialSearchParamsRef` 仅在首次挂载读取 URL；`bootstrap` 依赖数组移除 `searchParams`（仅保留 `isDemoMode` 等稳定引用），彻底避免 `setSearchParams` 触发整页重载闪烁。
  - 新增独立的 `useEffect` 监听 `searchParams.toString()`，当检测到**外部导航**（浏览器后退/前进，区别于自身 `setSearchParams` 标记的 `lastSyncedSearchRef`）时，同步切换 `activeSessionId` 并触发 `pendingDeepLink`。
- **分页外会话兜底（`detachedActiveSession`）**：
  - `bootstrap` 若发现 URL 中 `requestedSession` 不在首页 `sessions` 列表中，不再静默回退，而是直接调用 `loadSessionDetail(requestedSession)`：
    - 成功：将其规范化存入 `detachedActiveSession`，`activeSession` 计算为 `sessions.find((s) => s.id === activeSessionId) ?? detachedActiveSession`（顶栏标题、模型、缓存、压缩、SSE 标题更新与重命名均同步维护该对象）；**当用户位于 `detachedActiveSession` 并发送新消息或收到该会话新消息推进 `updated_at` 时，若当前侧边栏无激活筛选条件，自动将其置顶合入 `sessions`（按 `id` 去重）并清空 `detachedActiveSession`**；
    - `404`：弹出 warning Toast `"目标会话不存在或已被删除"`，用 `{ replace: true }` 清理无效参数并回退至 `list[0]?.id ?? null`；
    - 5xx / 网络错误：展示错误横幅并保留 URL 以便重试。

### 4.2 侧边栏筛选与分页交互（`SessionSidebar.tsx`）

适配桌面端 `220px`（`2xl: 240px`）窄列与移动端 `280px` 抽屉：

1. **顶部操作区**（位于 `新建排障会话` 按钮正下方）：
   - 一行紧凑控件：左侧 **快速搜索触发按钮**（`Search` 图标 + `搜索…` + 桌面端 `<kbd>Ctrl K</kbd>` / `<kbd>⌘K</kbd>`，点击打开 `SessionSearchModal`）+ 右侧 **筛选展开按钮**（`SlidersHorizontal` 图标，存在激活筛选条件时显示主色数字角标）。
   - **移动端（`< 768px`）**：上述按钮与 `新建排障会话` 统一 `min-h-[44px] md:min-h-[36px]`；同时在 `WorkbenchTopBar.tsx` Row 1 的历史抽屉按钮右侧增设快捷 `Search` 图标按钮（`min-h-[44px] min-w-[44px] lg:hidden`），手机端无需先拉出抽屉即可一键检索。
2. **可折叠筛选面板**（内联展开，避免窄侧边栏叠加多层 Portal 弹窗）：
   - 标题筛选输入框（`按标题筛选…`，防抖 `220ms`，支持 IME 组合态守卫与一键清空 `×`）；
   - 关联节点下拉选择（`全部节点` + `allNodes` 列表，显示节点名称与状态）；
   - 时间范围快捷胶囊（`全部` / `今天` / `近 7 天` / `近 30 天` / `自定义`，`自定义` 展开起止 `input[type="date"]`，按本地时区当日起始/次日 0 点转 ISO 8601）；
   - `仅待审批` 开关按钮（带琥珀橙圆点指示，激活时传 `has_pending_approvals=true`）；
   - `重置筛选` 按钮（任一条件激活时显示）。
   - 收起面板但存在激活条件时，展示 1 行摘要条（如 `已筛选 · 3 / 42` + `清除`）。
3. **分页与空态**：
   - 默认每页 `SESSION_PAGE_SIZE = 30`；底部在 `hasMore` 为 `true` 时渲染 `加载更多（已显示 X / Y）` 按钮（`min-h-[44px] md:min-h-[34px]`），加载中展示 `Loader2` 且禁用防连点；
   - `offset` 始终传 `sessions.length`，并在追加时按 `session.id` 去重（防止翻页期间有新会话产生导致重复行或删会话导致漏行）；
   - 空态区分：无筛选条件 → 保持现有 `"暂无历史排障会话"`；有筛选条件 → `"未找到符合条件的会话"` + `清空筛选` 按钮 + `去全文搜索` 按钮（若标题框有内容则直接带入 `SessionSearchModal`）。
   - 会话新建/删除联动：无筛选时新建前置并 `total + 1`；有筛选时新建自动清空筛选并刷新首页（避免用户看不到刚建的会话）；删除时从 `sessions` 移除并 `total = Math.max(0, total - 1)`。

### 4.3 全局快速检索弹窗状态机（`SessionSearchModal.tsx`）

采用 `createPortal(..., document.body)` 渲染（`z-[60]` 覆盖移动端抽屉 `z-50`），**零新增 npm 依赖**。

#### 状态模型

```ts
export interface SessionSearchState {
  query: string;
  includeCommands: boolean;       // 默认 false
  includeOutput: boolean;         // 默认 false
  nodeId: string;                 // "" 表示全部
  timePreset: "all" | "today" | "7d" | "30d";
  sort: "relevance" | "updated_at";
  status: "idle" | "debouncing" | "loading" | "success" | "empty" | "error";
  results: SessionSearchGroupDTO[];
  totalSessions: number;
  totalHits: number;
  hasMore: boolean;
  loadingMore: boolean;
  outputScanTruncated: boolean;
  candidatesCapped: boolean;
  errorMessage: string | null;
  activeFlatIndex: number;        // 键盘高亮索引，指向扁平化后的可跳转命中项
}
```

#### 防抖、IME 与请求竞态取消（`AbortController`）

```mermaid
sequenceDiagram
    participant U as 用户输入 / 键盘
    participant M as SessionSearchModal
    participant AC as AbortController / seqRef
    participant API as GET /api/v1/sessions/search

    U->>M: 输入 "pg"（非 IME 组合态）
    M->>M: 清除旧 timer，设置 220ms debounce（status=debouncing）
    U->>M: 100ms 后继续输入 "pg_hba"
    M->>M: 重置 220ms timer（"pg" 请求未发出）
    M->>AC: 220ms 到期：abort(prev)，seq = ++seqRef
    M->>API: fetch(?q=pg_hba..., signal)（status=loading）
    U->>M: 50ms 后勾选"包含命令"（0ms 立即触发）
    M->>AC: abort(req#1)，seq = ++seqRef (req#2)
    API-->>M: req#1 reject(AbortError) → 静默忽略，不改 loading
    M->>API: fetch(?q=pg_hba&include_commands=true, signal)
    API-->>M: req#2 200 OK（校验 seq === seqRef）
    M->>M: 渲染分组结果，重置 activeFlatIndex = 0
```

- **IME 组合态保护**：监听 `onCompositionStart` / `onCompositionEnd`，中文拼音输入过程中 `isComposingRef.current = true` 时不启动防抖定时器，`compositionend` 后立即以最终 `e.currentTarget.value` 调度防抖。
- **快捷键与无障碍**：
  - `Ctrl+K` / `Cmd+K`（排除 `altKey`、`shiftKey`、`isComposing`，且 `ImageLightbox` 未打开时）切换弹窗开关；允许在 `ChatComposer` 聚焦时触发并 `e.preventDefault()`；打开后自动聚焦并全选输入框，关闭时恢复焦点至 `previousFocusRef`。
  - `ArrowDown` / `ArrowUp` 在扁平化命中列表 `flatHits` 中循环移动（列表项用 `scrollIntoView({ block: "nearest" })` 随动）；`Home` / `End` 跳首尾；`Enter` 跳转当前 `activeFlatIndex` 项并关闭弹窗（若尚在 `debouncing` 则立即触发查询）；`Escape` 关闭弹窗。
  - 仅监听 `onMouseMove`（非 `onMouseEnter`）同步鼠标悬停索引，防止键盘滚动时鼠标静止误抢焦点。
  - 无障碍属性：`role="dialog" aria-modal="true"`、输入框 `role="combobox" aria-expanded aria-controls aria-activedescendant`、结果区 `role="listbox"` / `role="option"`。
- **高亮安全渲染与语义标签（浅/暗色同等维护）**：
  - 严格遍历 `hit.snippet_segments` 渲染 React 文本节点：
    ```tsx
    {hit.snippet_segments.map((seg, i) =>
      seg.match ? (
        <mark key={i} className="rounded-sm bg-primary/20 px-0.5 font-medium text-foreground dark:bg-primary/35 dark:text-blue-100">
          {seg.text}
        </mark>
      ) : (
        <React.Fragment key={i}>{seg.text}</React.Fragment>
      )
    )}
    ```
  - 命中类型标签配色（符合四色语义体系，不将普通输出误标为琥珀橙审批警告）：
    - `title`（标题）：`border-border bg-muted text-foreground`
    - `user`（提问）：`border-primary/30 bg-primary/10 text-primary dark:bg-primary/20 dark:text-blue-200`
    - `assistant`（回复）：`border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:bg-indigo-500/20 dark:text-indigo-200`
    - `command`（命令）：`border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:bg-emerald-500/20 dark:text-emerald-200`（等宽 `font-mono` 展示 snippet）
    - `output`（输出）：`border-slate-500/30 bg-slate-500/10 text-slate-700 dark:bg-slate-800 dark:text-slate-200`（等宽 `font-mono` 展示 snippet）
  - 当 `candidates_capped || outputScanTruncated` 为 `true` 时，结果头部统计明确展示近似上限文案（如 `N+ 个会话 · M+ 条命中`），并保留截断提示条（`bg-amber-500/10 text-amber-800 dark:text-amber-200`）引导缩小节点或时间范围。
- **移动端弹窗布局（`< 768px`）**：
  - `< 640px` 全屏呈现（`inset-0 h-[100dvh] rounded-none`），`>= 640px` 居中悬浮（`sm:inset-x-auto sm:top-[10vh] sm:mx-auto sm:max-h-[78dvh] sm:w-full sm:max-w-2xl sm:rounded-2xl`），使用 `100dvh` 兼容移动端虚拟键盘弹出。
  - 顶部搜索框、关闭按钮、范围切换胶囊、每条命中行与弹窗内“加载更多”在 `< 768px` 均 `min-h-[44px]`；筛选胶囊区支持横向滚动（`overflow-x-auto apis-scrollbar-none`）不撑破宽度。

### 4.4 切换会话异步定位与 `ToolCallGroup` 展开时序

#### 深链状态机

```mermaid
stateDiagram-v2
    [*] --> idle
    idle --> switching_session: navigateToDeepLink(target)<br/>sessionId != activeSessionId
    idle --> resolving_timeline: navigateToDeepLink(target)<br/>sessionId == activeSessionId && ready
    switching_session --> resolving_timeline: loadSessionDetail 完成<br/>!loading && !sessionLoading && loadedSessionId == target.sessionId
    switching_session --> failed: 404 / 请求失败 → Toast 提示
    resolving_timeline --> expanding_group: 目标为折叠的 execution<br/>(group.cards.length >= 4)
    resolving_timeline --> waiting_dom: 目标已在 timeline 中且无需展开组
    resolving_timeline --> failed: 目标不存在 → Toast 提示
    expanding_group --> waiting_dom: 触发 forceExpandTask(taskId, expandOutput, nonce)
    waiting_dom --> scrolling: DOM 元素挂载且 offsetHeight > 0<br/>等待 double-rAF 布局稳定
    waiting_dom --> failed: 超时 1500ms → Toast 提示
    scrolling --> idle: scrollTo + 触发高亮(1800ms) + 清空 pendingDeepLink
    switching_session --> cancelled: 用户切换会话 / 手动滚动 / 新 target
    waiting_dom --> cancelled: 用户切换会话 / 手动滚动 / 新 target
    cancelled --> idle
    failed --> idle
```

#### 关键防竞态细节

1. **抑制自动回底与 `title` 命中区分**：`useWorkbenchScrollNavigation` 新增入参 `hasPendingDeepLink: boolean`。**点击 `match_type === "title"`（无 `msg`/`exec`）时走普通切换会话流程，不置 `hasPendingDeepLink = true`，保持正常回底**；仅当存在 `msg`/`exec` 深链目标时置 `hasPendingDeepLink = true`，在会话加载完成（`useWorkbenchScrollNavigation.ts:300-343`）时**跳过 `scrollInstantToBottom()` 与 `clearHighlight()`**，并立即调用 `commitFollowState({ isFollowingBottom: false, showScrollToBottom: false, hasUnreadUpdate: false })`，同步阻断 `ResizeObserver`（L494-562）在内容撑开时将页面拉回底部。
2. **确认数据归属**：`useWorkbenchController` 维护 `loadedSessionId: string | null`（仅在 `loadSessionDetail` 成功写入 `messages`/`toolCards` 时更新为对应 `sessionId`），防止切换会话后、`setSessionLoading(true)` 生效前的 1 帧间隙误在旧会话 `timeline` 中查找目标。
3. **一次性展开信号（不剥夺用户折叠权）**：
   - `ToolCallGroup` 新增可选 prop `forceExpandTask?: { taskId: string; expandOutput: boolean; nonce: number } | null`。内部 `useEffect` 监听 `nonce`，若组内包含该 `taskId`，则将其写入 `expandedRowIds[taskId] = true`；用户之后仍可正常点击“折叠该卡片”。
   - `ToolCallCard` 新增可选 prop `forceExpandOutputNonce?: number`。仅当搜索命中 `match_type === "output"` 时传入递增 `nonce`，触发 `setOutputExpanded(true)`（避免命中短命令却不必要地渲染数千行 Exit-0 输出）。
4. **安全 DOM 查找与统一高亮**：
   - `ChatStream.tsx`：为用户与助手气泡统一添加 `data-message-id={id}` 与 `scroll-mt-5`（用户气泡保留 `data-turn-id={id}`）；`ToolCallCard.tsx` 添加 `data-execution-id={card.taskId}` 与 `scroll-mt-5`（保留 `id="approval-card-${card.taskId}"`）。
   - DOM 查找统一复用 `querySelectorAll("[data-message-id]")` + `getAttribute(...) === id` 精确比对（沿用 `useWorkbenchScrollNavigation.ts:83-94` 范式），避免 CSS 选择器注入与 `CSS.escape` 兼容问题。
   - **Double-rAF + 漂移微调**：元素出现且 `offsetHeight > 0` 后，再等 1 帧 `rAF` 读坐标；复用 `computeTurnScrollTargetTop`（`chatNavigation.ts:260`）与 `reduceScrollFollowOnTurnJump`（L591），设置 `scrollSpyLockRef` 与 `programmaticScrollUntilRef`（持续 `SCROLL_SPY_LOCK_MAX_MS`）。若目标为助手消息或命令卡片，通过纯函数 `findEnclosingTurnId(timeline, target)` 找到其所属的前置用户轮次 ID 同步给右侧 `ConversationTimeline`。若 `prefers-reduced-motion: reduce` 生效，则用 `behavior: "auto"`。滚动发出 `180ms` 后若用户未手动介入且目标偏移超过 `24px`（如字体或代码块重排），执行一次轻量校准。
   - **高亮收口**：在 `useWorkbenchScrollNavigation` 中统一管理 `highlightedTarget: { kind: "turn" | "message" | "task"; id: string; tone: "primary" | "amber" } | null`（移除 `WorkbenchPage.tsx:32-35` 的重复 `highlightedTaskId` 定时器）。`DEEP_LINK_HIGHLIGHT_DURATION_MS = 1800`；`index.css` 新增 `.apis-message-highlight`（纯 `box-shadow` 脉冲，不覆写 `bg-card/85` 或错误红底），搜索命中的命令卡片使用 `tone="primary"`，`MobilePendingBar` 跳转待审批继续使用 `tone="amber"`。
5. **隐藏消息回退**：若深链 `msg` 指向被 `shouldRenderHistoryMessage` 隐藏的纯 tool-call 助手消息，回退定位至同 `groupKey === messageId` 的 `tool_group` 首张卡片；若仍不存在，弹出非阻塞 warning Toast。

### 4.5 Demo 模式兼容（`?demo=1`）

- 新增纯函数模块 `web/src/pages/workbench/demoSearch.ts`：
  - `filterDemoSessions(dataset, liveSessions, activeSessionId, query)`：模拟 `GET /api/v1/sessions`（支持标题 `q`、基于 `dataset.sessionNodesBySession` 的 `node_id`、`from`/`to`、`has_pending_approvals`、分页 `limit`/`offset`/`total`/`has_more`）。
  - `searchDemoSessions(dataset, liveState, query)`：模拟 `GET /api/v1/sessions/search`（合并 `liveState` 中当前活跃会话的实时 `messages`/`toolCards` 变更，复用 `demoSearch.ts` 内 ANSI 剥离与 `buildSnippetSegments` 纯函数，排除 `role === "system"` / `"tool"`，支持 `include_commands` / `include_output` / `sort` / 分组与 `hits_per_session` / 分页）。
- 在 `useWorkbenchController.ts` 中，`?demo=1` 首屏初始化读取 `searchParams.get("session")`（存在则选中，不存在则弹 Toast 并回退 `sess_demo_db`），并同样消费 `&msg=` / `&exec=`（例如 `?demo=1&session=sess_demo_db&exec=exec_demo_6` 可直接演示自动展开 `msg_a2` 下 4 卡折叠组）。

---

## 5. 分阶段实施清单与验收测试矩阵

### 5.1 分阶段实施清单

| 阶段 | 泳道 / 涉及文件 | 核心改动要点 | 预估风险与依赖 |
| :--- | :--- | :--- | :--- |
| **Phase 1：Store 层** | `internal/server/store/migrations.go`<br/>`internal/server/store/models.go`<br/>`internal/server/store/repository.go`<br/>`internal/server/store/sqlite_repos.go`<br/>`internal/server/store/sqlite_search.go`（新增） | ① 添加 Migration v9（索引 + `search_documents` + `search_documents_fts` + 触发器 + 幂等回填）；<br/>② 定义 `SessionFilter`、`SessionListRow`、`SessionSearchFilter`、`SessionSearchPage`、`SessionSearchHit` 等结构体；<br/>③ 扩展 `SessionRepository`（`ListFiltered`、`ListNodesBySessionIDs`、`Search`）与 `NodeRepository`（`ListByIDs`）；<br/>④ 实现 `escapeLikePattern`、`quoteFTS5Phrase`、热文本 FTS5/LIKE 混合路由与 `output_text` 有界分批键集扫描（含 `ctx` 超时与截断标记）。 | 无上游依赖。须确保 `CGO_ENABLED=0` 与 `WAL` / `foreign_keys=ON` 兼容；`output_text` 扫描每批及时 `rows.Close()`。 |
| **Phase 2：API 层** | `internal/server/api/sessions.go`<br/>`internal/server/api/sessions_search.go`（新增）<br/>`internal/server/api/server.go` | ① 提取 `buildSessionResponseWithLookups`、`snapshotRunningSessions`，重构 `handleListSessions` 支持筛选/分页并消除 N+1（复用 `parseFlexibleTime` 与 `writeAPIErrorCode`）；<br/>② 注册 `GET /api/v1/sessions/search`（位于 `/{id}` 之前）；<br/>③ 实现 `handleSearchSessions`：参数校验、批量补全节点与待审批计数、复用 `ai.StripANSI` 剔除 ANSI 伪命中、生成 rune 安全 `snippet_segments`、按相关性/时间排序分页、错误脱敏。 | 依赖 Phase 1。注意客户端取消 `context.Canceled` 静默处理，不打错误日志。 |
| **Phase 3：Frontend 层** | `web/src/lib/api.ts`<br/>`web/src/index.css`<br/>`web/src/pages/workbench/types.ts`<br/>`web/src/pages/workbench/chatNavigation.ts`<br/>`web/src/pages/workbench/searchHelpers.ts`（新增）<br/>`web/src/pages/workbench/demoSearch.ts`（新增）<br/>`web/src/pages/workbench/useWorkbenchController.ts`<br/>`web/src/pages/workbench/useWorkbenchScrollNavigation.ts`<br/>`web/src/pages/workbench/components/SessionSidebar.tsx`<br/>`web/src/pages/workbench/components/SessionSearchModal.tsx`（新增）<br/>`web/src/pages/workbench/components/WorkbenchTopBar.tsx`<br/>`web/src/pages/workbench/components/ChatStream.tsx`<br/>`web/src/pages/workbench/components/ToolCallGroup.tsx`<br/>`web/src/pages/workbench/components/ToolCallCard.tsx`<br/>`web/src/pages/workbench/WorkbenchPage.tsx`<br/>*（可选）* `web/src/pages/audit/ExecutionSnapshotDrawer.tsx` | ① 更新 `api.sessions.list` 签名与 `ListSessionsResponse`，新增 `api.sessions.search`；<br/>② 编写纯函数 `searchHelpers.ts`（时间预设转换、摘要分段、深链解析/序列化、Demo ANSI 清洗）与 `demoSearch.ts`；<br/>③ 解耦 `bootstrap` 与 `searchParams`，新增 `detachedActiveSession`、`loadedSessionId`、分页/筛选状态、`loadSessionDetail` `AbortController`、Demo 深链初始化与 SSE 同步；<br/>④ 扩展 `chatNavigation.ts` 与 `useWorkbenchScrollNavigation.ts`：抑制深链自动回底、double-rAF 定位、统一高亮与 `prefers-reduced-motion`；<br/>⑤ 气泡补 `data-message-id` / `scroll-mt-5` / `.apis-message-highlight`；`ToolCallGroup` / `ToolCallCard` 支持一次性展开信号与 `highlightTone`；<br/>⑥ 实现 `SessionSidebar` 筛选面板 + 分页按钮、`WorkbenchTopBar` 移动端搜索按钮、`SessionSearchModal`（Portal `z-[60]`、`Ctrl/Cmd+K`、IME、防抖、`AbortController`、键盘导航、移动端 `100dvh` & `min-h-[44px]`）。 | 依赖 Phase 2（Demo 模式可先行联调）。严禁使用 `dangerouslySetInnerHTML` 与新增 npm 依赖。 |
| **Phase 4：Tests & 验收** | `internal/server/store/search_test.go`（新增）<br/>`internal/server/api/sessions_search_test.go`（新增）<br/>`web/src/pages/workbench/searchHelpers.test.ts`（新增）<br/>`web/src/pages/workbench/chatNavigation.test.ts`<br/>`web/package.json`（`test` 脚本注册新单测） | 补齐下方 5.2 节全部自动化单元测试与集成测试，运行全量回归门禁：<br/>- `go test -race ./internal/server/store/... ./internal/server/api/...`<br/>- `go vet ./...`<br/>- `npm --prefix web test`<br/>- `npm --prefix web run build`（`tsc --noEmit && vite build`）<br/>- 可选在 `?demo=1` 与真实服务下执行手工/Playwright 交互验收（桌面 + 375px 移动端 + 浅/暗色）。 | 依赖 Phase 1~3。 |

### 5.2 验收测试矩阵

| 编号 | 类别 | 测试场景 / 输入 | 预期结果 | 验证层级 |
| :--- | :--- | :--- | :--- | :--- |
| **T-01** | Migration & 安全 | v8 库含 `user`/`assistant`/`system`/`tool`/空 `assistant`/`blocks_json`（含伪造签名 `sig_secret`）/命令，升级到 v9 | 回填行数仅包含 `title` + 非空 `user`/`assistant` + `command`；搜 `system`/`tool`/`sig_secret` 返回 0 | Store 单测 |
| **T-02** | 触发器 & `VACUUM` | 插入/重命名会话、修改 `final_command`、仅更新 `output_text`、删除单节点、删除会话，随后执行 `VACUUM` 与 `integrity-check` | 旧标题不再命中；修改前后命令均可命中；级联删除后 `search_documents` 与 `search_documents_fts` 无残留；`VACUUM` 后命中仍精确映射且 `integrity-check` 无错误 | Store 单测 |
| **T-03** | 中文 1~2 字 & 混合词 | 分别检索 `慢`（1 字）、`磁盘`（2 字）、`数据库`（3 字）、`nginx 慢`（混合）、`磁盘 告警`（双 2 字） | 均精确命中对应单文档同时包含全部词项的记录，无漏检、无报错 | Store 单测 |
| **T-04** | 特殊字符 & 注入 | 检索 `100%`、`failed_check`、`a\b`、`nginx -t`、`NOT found`、`foo*`、`a"b`、`10.0.0.10:5432`、`' OR 1=1 --` | 按字面子串精确匹配（`%`/`_` 不充当通配符），无 FTS5 语法错误、无 SQL 注入 | Store + API 测试 |
| **T-05** | 大输出预算 & ANSI | 构造 600 条含 100KB 输出的记录 + 含 `\x1b[31mERROR\x1b[0m` 的记录，开启 `include_output=true` 检索 `31m` 与不存在词 | 搜 `31m` 返回 0（ANSI 伪命中被剔除）；摘要不含 `\x1b`；触发预算返回 `200` + `output_scan_truncated=true` + 合法 `limit_reason` | Store + API 测试 |
| **T-06** | 列表筛选与分页 | `GET /api/v1/sessions` 组合 `q`（含 `%`/`_`）、`node_id`、`from`/`to`（RFC3339 & Unix ms）、`has_pending_approvals=true/false`、`limit=2&offset=0/2` | `total`/`has_more` 准确，无重复/遗漏，空 `pending` 正常返回 `sessions: []` | API 测试 |
| **T-07** | N+1 回归验证 | 创建 50 个会话（每会话绑定 3 个节点）并注入/统计 SQL 查询次数或基准耗时 | `GET /api/v1/sessions?limit=50` 仅执行 `<= 5` 次 SQL（常数级，不随会话数增长）；`SessionResponse` 与单查字段完全一致 | Store/API 测试 |
| **T-08** | 参数校验与鉴权 | 未登录调用 `/sessions/search`；空 `q`、`>200` runes、`>8` 词、`limit=0`、`offset=-1`、`from>to`、`sort=bad`、`include_output=yes` | 未登录 `401`；非法参数返回 `400` 及对应脱敏 `code`，无 SQL/堆栈泄露；`limit=999` 自动 clamp | API 测试 |
| **T-09** | 摘要分段 & Emoji & XSS | 正文含 `<img src=x onerror=alert(1)>`、`🔥数据库🔥`、多处重复命中 | `snippet_segments` 拼接精确还原纯文本且不拆断 Emoji 代理对；前端以文本节点渲染无脚本执行 | API + 前端单测 |
| **T-10** | 搜索竞态 & IME & 键盘 | 快速连续输入不同词、切换范围开关、IME 拼音输入中、按 `ArrowDown`/`ArrowUp`/`Enter`/`Escape` | 旧请求被 `AbortController` 中止且不覆盖新结果；IME 未结束不发请求；键盘循环高亮并精确跳转 | 前端单测 + E2E/手测 |
| **T-11** | 深链跨页 & 折叠展开 | ① 直接打开 `?session=<第3页ID>&msg=<助手消息ID>`；② `?session=<deleted>&msg=m1`；③ `?demo=1&session=sess_demo_db&exec=exec_demo_6`（4 卡折叠组）；④ 命中 `output` 跳转长 Exit-0 卡片 | ① 不触发 `bootstrap` 闪烁，顶栏完整显示，跳过回底并高亮助手气泡；② Toast 提示并回退首页首会话；③ 自动展开 `exec_demo_6` 并高亮 `primary`；④ 自动展开输出区，之后仍可手动折叠 | 前端单测 + E2E/手测 |
| **T-12** | 主题 & 移动端（`< 768px`） | 375×812 视口下切换浅色/深色主题，打开顶栏搜索、侧边栏筛选与搜索弹窗（含虚拟键盘高度） | 无横向溢出；浅/暗色文本与 `<mark>` 高对比度；所有新增按钮与命中行高度 `>= 44px` | 手测 / Playwright |
