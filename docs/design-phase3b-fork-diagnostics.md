# **APIS Phase 3B 设计规范：会话分叉与工作台排障诊断抽屉**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.11.0（Phase 3B：会话分叉 Session Fork \+ 工作台排障诊断抽屉） |
| 前置基线 | APIS v1.10.0（提交 3ef8a063b0a3432c5a6604fffed1af91cdd8c114，Schema Migration 017\_notifications\_and\_cron\_triage） |
| 建议仓库落盘路径 | docs/design-phase3b-fork-diagnostics.md |
| 更新日期 | 2026-12-25 |
| 适用范围 | internal/server/store/、internal/server/ai/、internal/server/api/、web/src/ |

# **1\. 背景、目标与已锁定产品决策**

# **1.1 演进定位**

在 v1.8.0（无头执行总线与双工具 MCP）、v1.8.5（Ops Skills 渐进式披露）、v1.9.0（受控 L1 只读 Subagent、DSH 委托排障与工作台 Handoff 交接）以及 v1.10.0（Webhook 事件通知总线与定时只读巡检）相继交付后，APIS 个人运维 Harness 的后端主动与被动主干已全面成形。Phase 3B（v1.11.0）定位为小而美、零侵入的收官迭代，聚焦补齐工作台两项高价值交互与可观测能力：

* 会话分叉（Session Fork）：允许操作员在复杂多机排障中途，从任意已闭环历史 Turn 一键分叉出独立会话分支验证替代排障路径，既不污染原会话上下文，又可直接继承 L0 冻结快照与历史取证前缀，首轮追问即享上游 Prompt Cache 命中。  
* 工作台排障诊断抽屉（Session Diagnostics Drawer）：零写库开销、基于单次只读快照实时聚合当前会话的 Token 与缓存命中率、命令风险与耗时 Top 10、Subagent 分治消耗以及父子分叉谱系，并支持纯前端一键复制 Markdown 排障复盘简报。

# **1.2 已锁定产品决策（全部采用推荐口径）**

1. 多模态图片附件处理策略（选项 A）：采用独立物理文件安全克隆（事务外预复制到新会话独立路径、事务失败立即清理孤儿文件；删除源会话或分叉会话完全互不影响，彻底规避跨会话引用计数并发缺陷），并对单次 Fork 施加硬上限（最多 50 个附件、总大小不超过 100 MiB）。  
2. 回溯分叉 Rollup 处理口径（选项 A）：支持从任意已闭环历史 Turn 边界发起分叉。若分叉点位于 rollup\_anchor\_message\_id 之后（或源会话尚未发生 Rollup），精确继承 L0 冻结快照、Rollup 摘要并重映射锚点消息 ID 以最大化缓存复用；若分叉点早于 rollup\_anchor\_message\_id，自动清空新分支的 rollup\_anchor\_message\_id、rollup\_summary\_text 及快照元信息中的 RollupCutoffMessageID，保留截至分叉点的原始消息前缀，彻底杜绝未来轮次结论泄露。  
3. 诊断复盘导出与前端触控清理范围（选项 A）：诊断抽屉内置纯前端「一键复制 Markdown 排障复盘简报」（零后端写库开销）；前端触控规范保持高内聚——保证 Phase 3B 所有新增及改动 .tsx 文件 100% 遵守 \<768px 的 md: 断点 min-h-\[44px\] 底线（0 处 sm:min-h），不将无关老页面的存量清理混入本期以严控回归面。

# **1.3 明确非目标（Non-Goals）**

* 不修改 internal/protocol/、cmd/agent/、internal/agent/、internal/guard/l3/ 与 internal/server/ai/prefix\_stability\_test.go：被管端零改动、无需升级，继续保持 CGO\_ENABLED=0 静态编译与 modernc.org/sqlite 零 CGO 交付。  
* go.mod / go.sum 保持零新增第三方依赖。  
* 不向外部 MCP / External REST 暴露会话分叉或诊断接口（本期全部端点严格归属 Web 管理域）。  
* 暂不涉及多用户 RBAC 或 PostgreSQL 迁移（留待后续大版本演进）。

# **2\. 不可违背的工程与安全不变量（Hard Invariants）**

所有实现代码与测试用例必须无条件满足以下 8 条铁律，违反任一条均视为阻塞验收：

1. Turn 边界原子性与运行态互斥（防 LLM 协议 400）：严禁在 assistant(tool\_calls) 与对应 tool(tool\_result) 之间拦腰截断。当源会话正处于活跃流式推理（activeSessionRun）或截至分叉点存在 pending\_approval 未决审批命令时，必须确定性返回 409 Conflict 拒绝分叉；仅允许在已完整闭环的边界消息（普通 user、无未决 tool\_calls 的 assistant、全部 tool\_call\_id 均已闭环的工具批处理末条 tool、或 system 交接消息）发起分叉，且分叉绝不自动触发 AI 推理。  
2. 安全态绝不继承（Zero Auto-Mode Carryover）：无论源会话是否处于有效的 auto\_mode\_until（L2 自动审批放行窗口）内，分叉出的新会话一律强制重置 auto\_mode\_until \= NULL、scope\_generation \= 0；仅继承源会话当前绑定节点中仍存在于 nodes 表的有效节点，绝不继承已删除节点或历史自动放行授权。  
3. 审计账本绝对不可变（Single Source of Truth）：严禁复制、修改或重新归属任何 command\_executions、external\_executions、triage\_runs 或 triage\_executions 记录。历史命令永久归属源会话，分叉消息块中的 exec\_id / triage\_id 仅作只读追溯引用，确保审计台账零翻倍、零伪造。  
4. L0 冻结快照与 Rollup 锚点一致性：  
   * 常规窗口内分叉（无 Rollup 或 up\_to\_message 序号 \>= rollup\_anchor 序号）：原样保留 system\_prompt\_snapshot、rollup\_summary\_text，并将 rollup\_anchor\_message\_id 与 prompt\_snapshot\_meta\_json.rollup\_cutoff\_message\_id 精确重映射为新会话对应消息的新 ID（绝不残留源消息 ID）。  
   * 回溯分叉（up\_to\_message 序号 \< rollup\_anchor 序号）：清空新分支的 rollup\_anchor\_message\_id、rollup\_summary\_text 与 prompt\_snapshot\_meta\_json.rollup\_cutoff\_message\_id，保留原始 L0 静态快照与工具能力标志，杜绝未来轮次摘要污染早期分支。  
   * 新分支强制重置 cache\_stats\_json \= '{}' 与 affinity\_epoch \= 0，使新分支的 Token 与缓存统计独立记账，不重复累加源会话历史消耗。  
5. 多模态附件安全隔离与零孤儿清理：附件物理克隆必须在 SQLite 事务外执行；复制前必须校验源路径经 filepath.Clean 与符号链接检查后严格位于受控附件根目录内（严禁 .. 穿越与符号链接逃逸），且强制受限于单次最多 50 个附件与 100 MiB 总字节上限。若后续校验或数据库事务失败，defer 必须 100% 清理已创建的新物理文件，零磁盘孤儿残留；若源附件物理文件已丢失，跳过创建坏附件记录并将克隆消息中的对应图片引用优雅降级为只读文本缺失提示，避免后续 LLM 请求因 ENOENT 崩溃。  
6. 单事务原子化与单连接 SQLite 纪律：新会话建表记录、有效 session\_nodes、重编号 messages（保持 seq 连续单调递增）、克隆的 session\_attachments 与 session\_search\_index（FTS5）必须在单次 WithTx 写事务内原子提交；事务内需二次校验源会话与分叉点消息仍存在且无并发状态漂移。诊断聚合接口必须在单次 WithReadTx 只读一致快照内执行，零写库开销。  
7. 路由域物理隔离与输入防注入：POST /api/v1/sessions/{id}/fork 与 GET /api/v1/sessions/{id}/diagnostics 仅接受人类管理员 Web 登录态，携带 Authorization: Bearer apis\_st\_... 必须返回 403；新会话标题强制校验 1..120 runes 且禁止 NUL 与控制字符，新会话 title\_source 置为 'manual' 避免触发自动标题覆盖用户命名；Markdown 复盘简报仅在前端纯文本拼接并安全转义，绝不引入 dangerouslySetInnerHTML 或泄露敏感凭据。  
8. 前端异步竞态防覆写与 \<768px 44px 触控底线：分叉提交与诊断抽屉加载严格使用 createLatestRequestGuard（永久 dispose() latch）、防双击锁与 currentSessionIdRef 双校验；Phase 3B 新增及改动 .tsx 文件 100% 对齐 md: 断点 min-h-\[44px\]（0 处 sm:min-h），浅深色同等高对比度；既有 prefix\_stability\_test.go 与 v1.10.0 全量测试零修改通过。

# **3\. 模块一：SQLite Migration 018 与 Store 扩展（internal/server/store/）**

# **3.1 Migration 018\_session\_fork\_lineage（零表重建轻量升级）**

紧接 version: 17（017\_notifications\_and\_cron\_triage）追加 version: 18（018\_session\_fork\_lineage）。由于仅对 sessions 追加带可空/安全默认值的列，完全无需 PRAGMA foreign\_keys \= OFF 或 12 步表重建，保持毫秒级零风险升级：

```
ALTER TABLE sessions ADD COLUMN forked_from_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL;
ALTER TABLE sessions ADD COLUMN forked_from_message_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN forked_from_title TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_sessions_forked_from
    ON sessions(forked_from_session_id, created_at DESC)
    WHERE forked_from_session_id IS NOT NULL;
```

说明：当源会话被管理员删除时，SQLite 外键 ON DELETE SET NULL 自动将子分支的 forked\_from\_session\_id 置为 NULL，同时保留冗余快照 forked\_from\_title 与 forked\_from\_message\_id，确保子分支依然完整展示「分叉自 · 原标题（已删除）」。

# **3.2 Store 模型与仓储接口扩展**

1. Session 模型（internal/server/store/models.go）新增字段：  
   * ForkedFromSessionID string（对应数据库可空列，空串存 NULL）  
   * ForkedFromMessageID string  
   * ForkedFromTitle string  
   * 同步核对全部 sessions 查询（GetByID、List、Search）完整扫描并投影上述 3 个字段。  
2. 新增原子分叉与谱系仓储方法（internal/server/store/repository.go & sqlite\_session\_fork.go）：  
   * ForkSession(ctx context.Context, params ForkSessionParams) (\*ForkSessionResult, error)：  
     * 在单次 WithTx 内二次校验源会话与分叉点消息仍存在、且截至分叉点消息集合未发生并发变更；  
     * 插入新 sessions 行（auto\_mode\_until \= NULL、scope\_generation \= 0、affinity\_epoch \= 0、cache\_stats\_json \= '{}'、title\_source \= 'manual'、写入 forked\_from\_\* 及计算好的 L0 快照/Rollup 字段）；  
     * 过滤现存有效节点并写入 session\_nodes，返回 retained\_node\_ids 与 dropped\_node\_ids；  
     * 按原顺序批量插入新消息（重新分配 msg\_ ID、保持连续 seq 1..N、重映射 blocks\_json 中的附件 ID 引用），并同步将消息文本写入 session\_search\_index（FTS5）；  
     * 插入新 session\_attachments 行（指向事务外已安全拷贝完成的独立物理路径）。  
   * ListChildForks(ctx context.Context, parentSessionID string, limit int) (\[\]SessionForkSummary, int, error)：按 created\_at DESC, id DESC 返回最近子分支列表（默认上限 20）与总子分支数。  
3. 新增单快照只读诊断聚合方法（internal/server/store/sqlite\_session\_diagnostics.go）：  
   * GetSessionDiagnostics(ctx context.Context, sessionID string) (\*SessionDiagnostics, error)：  
     * 在单次 WithReadTx 内完成全部读取：  
       1. 读取目标会话元信息、cache\_stats\_json、prompt\_snapshot\_meta\_json、affinity\_epoch、rollup 状态及消息总数；  
       2. 聚合 command\_executions（WHERE session\_id \= ?）：总数、按 risk\_level（L1/L2/L3）计数、按 status 计数、已完结命令总耗时/平均耗时/P95 耗时，以及按 duration\_ms DESC, created\_at DESC 取 Top 10 慢命令；  
       3. 聚合 triage\_runs（WHERE parent\_session\_id \= ?）：总派生次数、按 status 计数、总步数、总耗时、Token 汇总（prompt/completion/cached）以及按 created\_at DESC 取最近 20 条子代理运行概要；  
       4. 查询分叉谱系：父会话存在性（若 forked\_from\_session\_id 非空检查仍在 sessions 表）与最近 20 条子分支及总子分支数。

# **4\. 模块二：分叉边界校验、附件安全克隆与 Web 管理 API**

# **4.1 Turn 边界原子校验与快照计算（internal/server/ai/fork.go）**

在 internal/server/ai/ 新增纯函数与编排器只读查询辅助（不修改任何既有 Prompt 构造与 prefix\_stability\_test.go）：

1. Orchestrator.IsSessionRunning(sessionID string) bool：无锁竞态安全检查目标会话当前是否有活跃运行中的 activeSessionRun（若运行中，分叉端点直接返回 409 Conflict / SESSION\_RUNNING\_CANNOT\_FORK）。  
2. ValidateForkBoundary(messages \[\]store.Message, upToMessageID string) (\*ForkSlicePlan, error)：  
   * 定位 upToMessageID 在按 (seq ASC, created\_at ASC, id ASC) 排序后的消息切片中的位置；未找到返回 store.ErrNotFound。  
   * 检查截至该消息（含）的工具调用配对状态：  
     * 追踪所有 assistant 消息中声明的 tool\_calls ID 集合与后续 tool 消息的 tool\_call\_id 集合；  
     * 若存在任意已声明但截至 upToMessageID 尚未收到对应 tool 结果的 tool\_call\_id（包括直接选中包含 tool\_calls 的 assistant 消息，或选中多工具并发批处理中非最后一条 tool 消息），确定性返回 ErrInvalidForkBoundary（映射 HTTP 409 / INVALID\_FORK\_BOUNDARY）；  
     * 同样校验截至分叉点该会话关联的 command\_executions 不存在 status \= 'pending\_approval' 的未决审批记录（否则返回 409 / SESSION\_PENDING\_APPROVAL\_CANNOT\_FORK）。  
3. ComputeForkSnapshotState(src \*store.Session, slice \[\]store.Message, oldToNewMsgID map\[string\]string) ForkSnapshotState：  
   * 若 src.RollupAnchorMessageID \!= "" 且在 slice 中存在对应旧消息 ID（即常规窗口内分叉）：  
     * 保留 SystemPromptSnapshot 与 RollupSummaryText；  
     * 将 RollupAnchorMessageID 重映射为 oldToNewMsgID\[src.RollupAnchorMessageID\]；  
     * 解析 PromptSnapshotMeta，若 RollupCutoffMessageID 非空且在 oldToNewMsgID 中存在则同步重映射，序列化写回新 PromptSnapshotMetaJSON。  
   * 若 src.RollupAnchorMessageID \!= "" 但不在 slice 中（即回溯分叉到压缩锚点之前）：  
     * 保留原始 L0 SystemPromptSnapshot 与工具能力标志（SkillsToolEnabled / SubagentToolEnabled / KnownNodes / GlobalContextHash）；  
     * 清空 RollupAnchorMessageID \= ""、RollupSummaryText \= ""，并将 PromptSnapshotMeta.RollupCutoffMessageID 置空重新序列化，确保无未来上下文泄露；  
     * 标记 rollup\_preserved \= false。

# **4.2 多模态附件安全克隆（internal/server/api/session\_fork.go）**

1. 附件硬上限常量：MaxForkAttachments \= 50，MaxForkAttachmentTotalBytes \= 100 \* 1024 \* 1024（100 MiB）。  
2. 两阶段克隆流程（严禁在 SQLite 事务内做文件拷贝）：  
   * 阶段 A（预检与克隆）：只读查询截至分叉点消息引用的 session\_attachments；校验数量与总字节不超限；对每个附件先以 os.Lstat 拒绝符号链接，再通过 filepath.Abs / filepath.Rel 验证其严格位于受控附件根目录之下（防路径穿越）；若磁盘源文件缺失，记入 omittedAttachments 并记录降级映射（不复制也不报错崩溃）；有效文件采用 io.Copy（配合 io.LimitReader 防单文件超额）流式拷贝至新会话专属目录并使用新 attachment\_id，路径加入 createdFiles 列表。  
   * 阶段 B（原子落库与失败清理）：注册 defer 在提交未成功时强制 os.RemoveAll / os.Remove 清理所有 createdFiles；调用 store.Sessions().ForkSession 在单次 WithTx 内原子入库（并在事务内把消息 blocks\_json 中旧 attachment\_id 替换为新 attachment\_id，或将缺失附件 block 降级为只读文本占位）；提交成功后解除清理标记。

# **4.3 Web 管理域 API 契约（仅管理员登录态，拒绝 apis\_st\_ 返回 403）**

| 路由 | 方法 | 请求 / 查询参数 | 响应与错误码 |
| :---- | :---- | :---- | :---- |
| /api/v1/sessions/{id}/fork | POST | JSON { up\_to\_message\_id (必填), title? (可选 1..120 runes，禁控制字符/NUL) } | 201 Created：返回 { session, redirect\_url, copied\_message\_count, copied\_attachment\_count, omitted\_attachment\_count, retained\_node\_ids, dropped\_node\_ids, rollup\_preserved }；错误码：400 INVALID\_REQUEST、403 SERVICE\_TOKEN\_FORBIDDEN\_ON\_ADMIN\_ROUTE、404 NOT\_FOUND、409 SESSION\_RUNNING\_CANNOT\_FORK / SESSION\_PENDING\_APPROVAL\_CANNOT\_FORK / INVALID\_FORK\_BOUNDARY、422 FORK\_ATTACHMENT\_LIMIT\_EXCEEDED |
| /api/v1/sessions/{id}/diagnostics | GET | 无 | 200 OK：返回 { session\_id, title, created\_at, updated\_at, message\_count, cache\_and\_context, commands, subagents, lineage }；错误码：403 SERVICE\_TOKEN\_FORBIDDEN\_ON\_ADMIN\_ROUTE、404 NOT\_FOUND |

补充：既有 SessionDTO（GET /api/v1/sessions 与 GET /api/v1/sessions/{id}）向后兼容扩展可选字段 forked\_from\_session\_id、forked\_from\_message\_id、forked\_from\_title。

# **5\. 模块三：前端工作台分叉与排障诊断闭环（web/src/）**

严格遵守 .agents/rules/web-frontend.md（浅色与深色模式同等高对比度、四色安全语义、Phase 3B 改动 .tsx 文件 \<768px 全部使用 md: 断点保持 min-h-\[44px\] 且 0 处 sm:min-h、长表格与长命令独立横向滚动、零水平溢出）：

1. API 封装与纯辅助模块：  
   * web/src/lib/api.ts：扩展 SessionDTO 谱系字段；新增 api.sessions.fork 与 api.sessions.diagnostics 及完整 TypeScript DTO。  
   * web/src/pages/workbench/sessionForkHelpers.ts（新增纯模块）：  
     * getForkableMessageIds(messages)：前端实时计算合法可分叉边界消息 ID 集合（精确匹配后端 Turn 闭环语义，对不完整工具调用组自动禁用/隐藏分叉按钮）。  
     * buildDefaultForkTitle(sourceTitle)：生成默认分支标题并安全截断。  
     * buildDiagnosticsMarkdownReport(diag)：纯前端生成结构化、无敏感信息的 Markdown 排障复盘简报（含时间、缓存命中率、风险分布、Top 慢命令、Subagent 统计与分叉谱系）。  
2. 会话分叉 UI 闭环：  
   * 对话流消息操作栏：在合法边界消息底部/头部轻量展示「从此处分叉」按钮（当前会话运行中自动禁用并给 tooltip 提示；移动端 \<768px 保持 min-h-\[44px\] md:min-h-0）。  
   * ForkSessionModal.tsx（新增）：展示分叉锚点预览、分支标题输入框（1..120 字符实时校验）、明确提示「新分支将重置 L2 自动审批且不自动触发 AI 推理」；提交按钮防双击且受永久 dispose() latch 守卫；成功后刷新侧边栏列表并跳转 /workbench?session=\<new\_id\>，若存在 dropped\_node\_ids 或 omitted\_attachment\_count 则给出温和提示条。  
   * 侧边栏与顶栏谱系标识：侧边栏会话卡片在 forked\_from\_session\_id / forked\_from\_title 存在时渲染轻量分支徽章；工作台顶栏展示「分叉自 · 原标题」溯源胶囊（原会话存活可一键跳转，原会话已删置灰标注「已删除」）。  
3. 工作台排障诊断抽屉（SessionDiagnosticsDrawer.tsx，新增）：  
   * 工作台顶栏新增「诊断」按钮打开抽屉（z-40）；接入 createLatestRequestGuard（永久 dispose() latch）与 currentSessionIdRef，切换会话时首帧立即清空旧诊断数据杜绝跨会话闪现。  
   * 四维面板：  
     * 上下文与缓存效能：主会话 Prompt/Completion/Cached Token、缓存命中率进度条、Affinity Epoch、Skills/Subagent/Rollup 启用徽章，以及与 Subagent Token 消耗对比；  
     * 命令执行画像：L1（绿）/ L2（琥珀）/ L3（红）风险分布、状态分布、平均与 P95 耗时、Top 10 慢命令表（独立 overflow-x-auto，点击单行打开顶层 ExecutionSnapshotDrawer z-50，按 Esc 仅关闭顶层快照抽屉不误关诊断抽屉）；  
     * Subagent 分治汇总：派生次数、总步数、耗时与状态分布，点击单条记录跳转 /audit?tab=triage\&run=\<id\>；  
     * 分叉谱系（Lineage）：父会话与子分支双向跳转列表。  
   * 抽屉头部提供「一键复制复盘简报」按钮（复制动作与成功提示 timer 严格绑定当前 sessionId \+ open \+ mounted 守卫）与「刷新」按钮，移动端均满足 min-h-\[44px\]。

# **6\. 红队安全与稳定性回归门禁（P3B-01 ～ P3B-08）**

测试落盘至 internal/server/store/migration\_018\_test.go、internal/server/ai/fork\_test.go、internal/server/api/security\_fork\_diagnostics\_test.go 及 web/src/pages/workbench/sessionForkHelpers.test.ts，全量在 go test \-race \-count=1 ./... 与 npm test 下通过：

| 门禁编号 | 验证场景 | 强制断言 |
| :---- | :---- | :---- |
| P3B-01 | Turn 边界原子性与运行态互斥 | 对运行中会话、含未决待审批命令会话、assistant(tool\_calls) 本身、以及多工具批处理中间 tool 消息发起 Fork 全部返回 409；对合法 user / 闭环 assistant / 末条 tool 正常返回 201 且绝不触发 AI 推理 |
| P3B-02 | 安全态绝不继承与审计账本零污染 | 源会话开启有效 auto\_mode\_until 并含已删除节点时，分叉后新会话 auto\_mode\_until \== nil、scope\_generation \== 0、dropped\_node\_ids 准确过滤已删节点；command\_executions / triage\_runs / triage\_executions 记录数严格为 0 新增 |
| P3B-03 | L0 快照缓存亲和与回溯防未来泄露 | Rollup 锚点后分叉：原样保留 system\_prompt\_snapshot 与 rollup\_summary\_text，精确重映射 rollup\_anchor\_message\_id 与 RollupCutoffMessageID 至新消息 ID；Rollup 锚点前回溯分叉：自动清空 rollup\_summary\_text 与锚点且 rollup\_preserved \== false；新分支 cache\_stats\_json 为 '{}' 且 affinity\_epoch \== 0 |
| P3B-04 | 多模态附件安全隔离与零孤儿 | 克隆后删除源会话，分叉会话附件仍可正常读取；构造 ../ 路径穿越或符号链接源附件被安全拦截；超 50 附件或超 100 MiB 返回 422；注入事务提交失败错误后，已拷贝的临时/新物理文件 100% 清理（0 残留）；磁盘源文件丢失时优雅降级为文本占位且不创建坏附件行 |
| P3B-05 | Migration 018 零丢数与谱系防孤儿 | v17 预置多条会话与消息升级至 v18 零丢数；删除源会话触发 ON DELETE SET NULL，子分支仍完整可读并保留 forked\_from\_title；FTS5 全文检索可命中新分叉会话消息 |
| P3B-06 | 诊断聚合一致快照与指标准确 | 单次 WithReadTx 聚合主会话缓存命中率、Subagent Token、L1/L2/L3 风险计数、P95 耗时、Top 10 慢命令排序与父子分叉谱系，断言计算精确且零写库副作用 |
| P3B-07 | 路由域物理隔离与输入校验 | 合法 apis\_st\_ Service Token 访问 POST /api/v1/sessions/{id}/fork 与 GET /api/v1/sessions/{id}/diagnostics 全部返回 403；超长（\>120 runes）或含 NUL/控制字符标题返回 400；不存在会话返回 404 |
| P3B-08 | 前端防覆写、44px 触控底线与全量零回归 | 切换会话/卸载组件不出现旧诊断响应覆写或复制 timer 错乱；Phase 3B 改动 .tsx 文件 sm:min-h 0 命中；既有 prefix\_stability\_test.go 与 v1.10.0 全量测试零修改通过，WSL2 ext4 go test \-race \-count=1 ./... 全绿 |

# **7\. 三泳道交付计划与验收标准**

| 泳道 | 目录范围 | 核心交付物 | 泳道门禁命令 |
| :---- | :---- | :---- | :---- |
| Lane 1 | internal/server/store/ | Migration 018\_session\_fork\_lineage、Session 模型扩展、原子 ForkSession / ListChildForks / GetSessionDiagnostics 实现与 migration\_018\_test.go | go test \-race \-count=1 ./internal/server/store/... |
| Lane 2 | internal/server/ai/、internal/server/api/ | fork.go（Turn 边界校验、快照/Rollup 锚点计算、IsSessionRunning）、session\_fork.go（两阶段安全附件克隆 \+ POST /fork）、session\_diagnostics.go（GET /diagnostics）、security\_fork\_diagnostics\_test.go（P3B-01～P3B-07） | WSL2 & Windows go test \-race \-count=1 ./... 且 CGO\_ENABLED=0 go build \-tags embed\_web ./cmd/server ./cmd/agent |
| Lane 3 | web/src/ | sessionForkHelpers.ts、ForkSessionModal.tsx、SessionDiagnosticsDrawer.tsx、工作台对话流分叉入口、侧边栏/顶栏谱系标识、单测及桌面/移动端浅深色浏览器实测 | cd web && npm test && npm run build 与浏览器双端实测 |

# **8\. 后续演进衔接备忘（v2.0.0）**

完成 Phase 3B（v1.11.0）后，APIS 个人单租户 AI Ops Harness 的全部核心演进路线（Phase 1～3）即告圆满收官。下一阶段大版本（v2.0.0）将在零技术债基线上平滑切入多用户 / 分组 RBAC 权限模型与 PostgreSQL 双引擎兼容演进。

## 9. 与 v1.10.0 代码基线对齐注记

本节记录 Phase 3B（v1.11.0）落盘前对仓库真实 v1.10.0 基线的只读符号核对结果（当前 `HEAD` 为 `f8d951361579f8f7c2cef4bb1b468c4ad419fbed`，其父提交即为代码基线 `3ef8a063b0a3432c5a6604fffed1af91cdd8c114`，两者之间仅包含 Phase 3A 文档整理与发版说明，Go/TS 业务代码完全一致）。以下映射仅明确真实代码标识符、表名、列名与挂载点，**不改变第 1～8 节的任何业务与安全语义**，作为 Lane 1～3 的统一实现基准：

### 9.1 SQLite Schema、迁移与 FTS5 索引（`internal/server/store/migrations.go`）

* **最新迁移版本**：`schemaMigrations` 当前最新为 `version: 17`（`017_notifications_and_cron_triage`），Phase 3B 追加 `version: 18`（`018_session_fork_lineage`）无缝衔接；且 `internal/guard/l3/` 与 `internal/server/ai/prefix_stability_test.go` 真实路径与 §1.3 禁改清单完全一致。
* **FTS5 真实表名与触发器自动同步**：规范 §2.6、§3.2 中提及的 `session_search_index（FTS5）` 在代码中对应 Migration 009 名称 `009_session_search_index`，其真实表名为 **`search_documents`**（`doc_id`, `entity_type`, `entity_id`, `session_id`, `node_id`, `created_at`，具 `UNIQUE(entity_type, entity_id)`）与 **`search_documents_fts`**（FTS5 虚表 `body`，`tokenize='trigram case_sensitive 0'`）。Migration 009 已建 `AFTER INSERT` 触发器 **`trg_sessions_search_ai`** 与 **`trg_messages_search_ai`**，因此 `ForkSession` 在 `WithTx` 内正常 `INSERT INTO sessions` 与 `INSERT INTO messages` 即可自动完成 FTS5 索引写入，**切勿手动重复插入 `search_documents` / `search_documents_fts`**。
* **`sessions` 与 `session_node_history` 联动**：`sessions` 当前已有列为 `id`, `title`, `llm_provider_id`, `auto_mode_until`, `created_at`, `updated_at`, `system_prompt_snapshot`, `prompt_snapshot_meta_json`, `affinity_epoch`, `cache_stats_json`, `rollup_anchor_message_id`, `rollup_summary_text`, `title_source`, `scope_generation`, `node_history_complete`。新分叉会话写入时应保持 `node_history_complete = 1`；插入有效 `session_nodes` 时，Migration 014 触发器 **`trg_session_nodes_history_ai`** 会自动同步写入 `session_node_history`。
* **`messages` 真实排序与索引**：`sqliteMessageRepo.ListBySession` 实际排序为 `ORDER BY created_at ASC, seq ASC, rowid ASC`（对应索引 `idx_messages_session_created_seq ON messages(session_id, created_at ASC, seq ASC)`）。Lane 1/Lane 2 处理分叉消息切片时应遵循 `ListBySession` 既有顺序，并在新会话落库时按切片顺序分配单调连续 `seq = 1..N`（保留原 `created_at` 或保持非递减时间戳），保证前后端与重放顺序完全一致。
* **`session_attachments` 真实存储路径字段**：表内真实列名为 **`storage_key`**（`TEXT NOT NULL UNIQUE`，格式 `<sessionID>/<attachmentID><ext>`，其余列为 `id`, `session_id`, `message_id`, `kind`, `mime_type`, `original_filename`, `size_bytes`, `width`, `height`, `sha256`, `created_at`, `bound_at`）。分叉克隆必须为每个附件生成全新 `att_...` ID 及独立 `storage_key`（`<newSessionID>/<newAttID><ext>`）。

### 9.2 Store 模型、仓储接口与只读快照事务（`models.go`、`repository.go`、`sqlite.go`、`sqlite_repos.go`）

* **`Session` 结构体与全部投影查询点**：`Session` 新增 `ForkedFromSessionID`（空串入库须写 `NULL`，避免违反自引用外键 `REFERENCES sessions(id) ON DELETE SET NULL`）、`ForkedFromMessageID`、`ForkedFromTitle` 后，需同步更新：
  1. `sessionSelectColumns` + `scanSession`（覆盖 `GetByID`、`List`）；
  2. **`sessionListSelectColumns` + `scanSessionListRow`**（覆盖分页列表方法 **`ListFiltered`**，返回 `[]*SessionListRow`；注：`Search` 返回 `SessionSearchPage` 聚合结构而非 `Session` 行）。
* **`WithReadTx` 只读快照纪律**：`Store` 接口已暴露 `WithReadTx(ctx, func(ctx context.Context) error)`，内部通过 `s.queryer(ctx)` 复用同一只读 `*sql.Tx`。因 `sqliteSessionRepo` 与 `sqliteCommandExecutionRepo.ListBySession` 等既有方法默认使用 `r.store.db`，`GetSessionDiagnostics`（`sqlite_session_diagnostics.go`）在 `WithReadTx` 内执行多表聚合查询时，必须统一通过 `r.store.queryer(txCtx)`（避免混用 `r.store.db` 跳出快照事务）。
* **`cache_stats_json` 真实 JSON 结构**：由 `store.SessionCacheStats`（`models.go`）定义：`v`, `requests`, `cache_hit_requests`, `total_input_tokens`（非缓存输入）, `total_cache_read_tokens`, `total_cache_write_tokens`, `total_output_tokens`, `last_input_tokens`, `last_cache_read_tokens`, `last_cache_write_tokens`, `last_context_tokens`, `last_hit_rate`, `avg_hit_rate`, `last_provider_type`, `last_model_id`, `last_epoch_bump_reason`, `last_epoch_bumped_at`, `rollup_count`, `last_rollup_at`, `warming_count`。主会话总输入口径为 `total_input_tokens + total_cache_read_tokens + total_cache_write_tokens`。

### 9.3 AI 编排运行态、未决审批与块结构（`context.go`、`orchestrator.go`、`rollup.go`、`wire/types.go`）

* **`PromptSnapshotMeta` 对齐**：`internal/server/ai/context.go` 中字段 `Version`, `GlobalContextHash`, `KnownNodes`, `SkillsIndexHash`, `SkillsToolEnabled`, `SubagentToolEnabled`, `RollupCutoffMessageID` 与规范完全一致；`rollup.go` 在 Rollup 完成后会将 `RollupCutoffMessageID` 置为保留尾段最后一条消息 ID，常规窗口分叉时按 `oldToNewMsgID` 重映射，回溯分叉时清零。
* **活跃运行态检查已存在**：`internal/server/ai/orchestrator.go` **已导出** `(*Orchestrator).IsSessionRunning(sessionID string) bool`（加 `o.mu` 锁查 `o.activeRuns`），同时 `internal/server/api/sessions.go` 提供 `(*Server).isAsyncSessionRunning(sessionID string) bool`（联合检查 `s.sessionRuns` 与 `s.orchestrator.IsSessionRunning`）。Lane 2 分叉端点应直接复用 `s.isAsyncSessionRunning(id)`，无需在 `ai` 包重复定义同名方法。
* **未决审批真实判定点（重要）**：v1.10.0 中 Web 会话的待审批命令驻留在 Orchestrator 内存 **`o.pending`**，通过 **`o.ListPendingApprovals(sessionID)`** 查询（`command_executions` 表仅在批准后写入 `running` 或拒绝后写入 `rejected`，`'pending_approval'` 状态目前仅用于 `external_executions`）。因此分叉端点拦截未决审批（`409 / SESSION_PENDING_APPROVAL_CANNOT_FORK`）必须优先检查 `s.orchestrator != nil && len(s.orchestrator.ListPendingApprovals(sessionID)) > 0`，并同时防御性检查 `command_executions` 中是否存在 `status = 'pending_approval'` 记录；且先于 `SESSION_RUNNING_CANNOT_FORK` 判定，保证两类 409 错误码均可稳定区分。
* **消息附件块结构**：`messages.blocks_json` 使用 `wire.MessageBlocksEnvelope` 包装 `[]wire.ContentBlock`；图片块为 `Type == wire.BlockTypeImage`（`"image"`），引用字段为 `AttachmentID`（JSON 键 `"attachment_id"`）。附件克隆落库时按此结构重映射 `AttachmentID`；源物理文件缺失时将对应 `BlockTypeImage` 降级替换为 `BlockTypeText` 只读缺失提示块。

### 9.4 API DTO、附件存储抽象与路由域隔离（`sessions.go`、`attachments.go`、`auth.go`、`auth_service_token.go`、`internal/server/attachments/store.go`）

* **HTTP DTO 真实命名**：后端 Go 会话响应结构体名为 **`api.SessionResponse`**（`internal/server/api/sessions.go`，非 `SessionDTO`）；前端 TypeScript 类型名为 **`SessionDTO`**（`web/src/lib/api.ts`），工作台状态模型为 **`WorkbenchSessionItem`**（`web/src/pages/workbench/types.ts`）。三处同步向后兼容扩展 `forked_from_session_id`、`forked_from_message_id`、`forked_from_title`。
* **附件存储目录与符号链接安全校验**：附件目录由 `ServerConfig.Attachments.Dir` / `ServerConfig.Attachments.Store` 配置，经 `Server.attachments`（`attachments.AttachmentStore` 接口，默认 `*attachments.LocalStore`，提供 `RootDir()`、`Save`、`Open`、`Delete`、`DeleteSessionDir`）管理。因 `LocalStore.Open` 当前仅做 `resolveSafeKey` 路径规范化与 `filepath.Rel` 校验、尚未显式调用 `os.Lstat` 拦截符号链接，Lane 2 附件预检克隆阶段应对 `*attachments.LocalStore`（或其安全克隆辅助）显式补充父目录与目标文件的 `os.Lstat`（拒绝 `os.ModeSymlink`）及根路径包含校验，流式拷贝复用 `Save` + `io.LimitReader`，失败 `defer` 调用 `DeleteSessionDir(context.Background(), newSessionID)` 保证零孤儿残留。
* **路由域物理隔离**：`internal/server/api/auth.go` 的 `middlewareWithServiceToken` 经 `isExternalAgentAPIPath` 仅放行 `/api/v1/mcp*` 与 `/api/v1/external/*` 至 Service Token 鉴权域；新增 `POST /api/v1/sessions/{id}/fork` 与 `GET /api/v1/sessions/{id}/diagnostics` 归属 `/api/v1/sessions/*` Web 管理域，携带 `Authorization: Bearer apis_st_...` 会自动命中 `isServiceTokenBearer(r)` 并返回 `403` + `errCodeServiceTokenForbiddenOnAdminRoute`（`"SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE"`）。

### 9.5 前端工作台组件与复盘抽屉复用（`web/src/pages/workbench/`、`web/src/pages/audit/`）

* **消息流渲染组件与工具组边界**：消息流主组件为 `web/src/pages/workbench/components/ChatStream.tsx`（`ChatMessageBubble` 渲染 `user`/`assistant`/`system`，`ToolCallGroup` 渲染 `kind: "tool_group"`）。由于 `tool` 角色消息在前端归入 `ToolCallGroup`，对于工具批处理末条 `tool` 消息的合法分叉点，前端需同时在 `ChatMessageBubble` 与 `ToolCallGroup` 底部挂载「从此处分叉」入口（统一由 `sessionForkHelpers.ts` 的 `getForkableMessageIds` 判定），移动端 `<768px` 严格遵守 `min-h-[44px] md:min-h-0`（0 处 `sm:min-h`）。
* **`createLatestRequestGuard` 签名**：位于 `web/src/pages/audit/triageHelpers.ts`，导出 `LatestRequestGuard`（`start()`、`isCurrent(seq, signal)`、`cancelAll()`、`dispose()`、`isDisposed()`），与规范完全一致，可直接导入复用。
* **`ExecutionSnapshotDrawer` 复用与 `Esc` 层级协调**：位于 `web/src/pages/audit/ExecutionSnapshotDrawer.tsx`（`z-50`，已在 `WorkbenchPage.tsx` 挂载），Props 为 `{ executionId, initialItem, nodesMap, onClose, onNavigateToTriageRun? }`。因该抽屉内部监听 `window` 的 `Escape` 事件关闭自身，新建 `SessionDiagnosticsDrawer`（`z-40`）监听 `Escape` 时必须判断顶层 `ExecutionSnapshotDrawer` 当前未打开，确保按 `Esc` 仅关闭顶层快照抽屉而不误关诊断抽屉。

## 10. 一轮红队审计整改修订注记

本节记录针对一轮红队安全审计报告（[`docs/security-audit-phase3b-v1.11.0.md`](security-audit-phase3b-v1.11.0.md)，基线 `HEAD = 9952e9fe084b37a1bb2dc2b547fd8d4dff662370`）中全部 6 项发现（**H-01、H-02、M-01、M-02、L-01、L-02**）的精准收口修订与自动化回归固化：

* **H-01（全前缀工具调用严苛校验，P3B-01）**：
  * 后端 `internal/server/ai/fork.go#ValidateForkBoundary` 取消 `i == boundaryIdx` 局部校验限制，改为对 `0..boundaryIdx` 范围内的**每一条** `assistant`/`tool` 消息执行无条件校验：禁止 `assistant` 重复声明相同 `tool_call_id`；禁止 `tool` 消息缺失 `tool_call_id`（含 `blocks_json` 中空 ID 的 `tool_result` 块）、引用未声明 `tool_call_id` 或对已闭环 `tool_call_id` 重复提交结果；一旦前缀任意位置出现污染，该消息及之后所有 `user`/`assistant`/`tool`/`system` 消息均确定性返回 `ErrInvalidForkBoundary`（HTTP `409 INVALID_FORK_BOUNDARY`）。
  * 前端 `web/src/pages/workbench/sessionForkHelpers.ts#analyzeForkBoundaries` 同步引入单调不可逆污染状态 `prefixTainted`，确保 UI 边界判定与后端完全一致。
* **L-01（前后端 `blocks_json` 解析对齐，P3B-01）**：
  * `sessionForkHelpers.ts` 扩展 `ForkableMessageLike`（支持 `blocks_json` 与 `tool_call_id`），提取工具调用与结果 ID 时与后端保持一致，优先解析 `blocks_json`（`MessageBlocksEnvelope` 中的 `tool_call` / `tool_result` 块），仅在缺失或无对应块时回退解析 `tool_calls_json` / `tool_call_id`。
* **H-02（会话级双层原子分叉围栏消除运行态 TOCTOU，P3B-01）**：
  * 编排层 `internal/server/ai/types.go` 与 `internal/server/ai/orchestrator.go` 新增哨兵错误 `ErrSessionForking` / `ErrSessionPendingApproval` / `ErrSessionRunning`、短锁计数表 `forkingSessions map[string]int` 与 `AcquireForkGuard(sessionID)`（在 `o.mu` 短锁内按「待审批优先 → 活跃运行态」原子判定并递增计数后立即释锁，返回 `sync.Once` 保护的幂等 `release()`）；`acquireSessionRun` 在同一短锁内检查 `forkingSessions[sessionID] > 0` 并以 `ErrSessionForking` 确定性拒绝分叉窗口内的新 Turn 启动。
  * API 层 `internal/server/api/server.go`、`sessions.go` 与 `session_fork.go` 在 `runsMu` 短锁下同步维护 `forkingSessions map[string]int` 与 `acquireSessionForkFence(sessionID)`：`tryStartAsyncSessionRun` / `reserveAsyncSessionSlot` 在注册 `sessionRuns` 前检查分叉围栏并映射 `409 Conflict`；`handleForkSession` 保持「附件克隆前快速预检 → 事务外磁盘克隆 → **双层原子围栏（API `acquireSessionForkFence` + Orchestrator `AcquireForkGuard`） + DB `pending_approval` 复核 + `ForkSession` 原子提交**」流程，任何冲突均自动释锁并通过 `defer DeleteSessionDir` 保障 0 孤儿附件。
* **M-01（React `StrictMode` 生命周期完整兼容，P3B-08）**：
  * 新增 `mountLatestRequestGuard`（`sessionForkHelpers.ts`）并在 `ForkSessionModal.tsx` 与 `SessionDiagnosticsDrawer.tsx` 的 `useEffect` 中按次创建全新活跃 guard 写入 ref（同步恢复 `mountedRef` / `isOpenRef` / `currentSessionIdRef`），cleanup 仅 `dispose()` 当次 setup 创建的局部 guard 实例，确保开发态 `StrictMode`（`setup → cleanup → setup`）下诊断加载与分叉提交 100% 正常，真实卸载后仍永久阻断过期回调。
* **M-02（排障复盘简报凭据全量脱敏，P3B-08 / §2.7）**：
  * `sessionForkHelpers.ts` 新增纯函数 `redactDiagnosticsSensitiveText`，在 `buildDiagnosticsMarkdownReport` 执行 Markdown 转义与截断前对慢命令、Subagent `objective`、会话与父子分支标题全量脱敏（覆盖 `Authorization: Bearer/Basic`、独立 `Bearer`/`Basic`、`apis_st_`、`sk-`、`gh[pousr]_`、`glpat-`、`AIza`、`AKIA`、`xox[baprs]-`、JWT、URL `user:pass@` 与敏感 query 参数、CLI 敏感参数、环境变量键值赋值及 PEM 私钥片段），并保持既有 Markdown / HTML 转义不退化。
* **L-02（本机附件安全打开消除符号链接 TOCTOU，P3B-04 加固）**：
  * 基于 `go.mod` 基线 `go 1.26.0`（零改动 `go.mod`），`internal/server/api/session_fork.go#openSafeLocalSourceAttachment` 升级为标准库 `os.OpenRoot(realRoot)` 受控根目录句柄打开，逐级 `root.Lstat` 校验非符号链接与常规文件后经 `root.Open(relPath)` 打开，并复核 `f.Stat().Mode().IsRegular()` 与 `os.SameFile(lstatInfo, fstatInfo)`，在内核层阻断路径穿越与打开期符号链接替换。
  * 顺手在 `web/package.json` 补充 `"engines": { "node": ">=22.18.0" }`（不改动依赖与 lockfile）。
