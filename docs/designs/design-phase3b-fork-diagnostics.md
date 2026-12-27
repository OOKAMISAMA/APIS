# **APIS Phase 3B 设计规范：会话分叉与工作台排障诊断抽屉**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.11.0（Phase 3B：会话分叉 Session Fork \+ 工作台排障诊断抽屉） |
| 前置基线 | APIS v1.10.0（提交 3ef8a063b0a3432c5a6604fffed1af91cdd8c114，Schema Migration 017\_notifications\_and\_cron\_triage） |
| 建议仓库落盘路径 | docs/designs/design-phase3b-fork-diagnostics.md |
| 更新日期 | 2026-12-27 |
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

# **9\. 与 v1.10.0 代码基线对齐注记**

本节记录 Phase 3B（v1.11.0）在落地前与 v1.10.0（签发标的 3ef8a063b0a3432c5a6604fffed1af91cdd8c114；基线对齐提交 f8d951361579f8f7c2cef4bb1b468c4ad419fbed，仅含 Phase 3A 文档整理与发版说明差异，业务代码一致）真实代码基线核对产生的符号与接口映射。凡与第 1～8 节原始描述存在细微口径之处，以本节及第 10 节最终锁定口径为准。

* Schema 迁移与既有触发器联动（internal/server/store/migrations.go）：  
  * 紧接 version: 17（017\_notifications\_and\_cron\_triage）追加 version: 18（018\_session\_fork\_lineage），经 ensureSessionForkLineageSchemaTx 在单事务内幂等新增 forked\_from\_session\_id、forked\_from\_message\_id、forked\_from\_title 三列及局部索引 idx\_sessions\_forked\_from（兼顾历史迁移回滚重跑测试，version 1..17 零改动）。  
  * FTS5 真实表名为 search\_documents 与 search\_documents\_fts，并已由触发器 trg\_sessions\_search\_ai / trg\_messages\_search\_ai 自动维护；session\_node\_history 已由触发器 trg\_session\_nodes\_history\_ai 自动维护。ForkSession 插入新会话时显式置 node\_history\_complete \= 1、空 ForkedFromSessionID 写 SQL NULL，严禁手动重复写入 FTS 或节点历史表。  
  * messages 真实排序为 ORDER BY created\_at ASC, seq ASC, rowid ASC（对应 idx\_messages\_session\_created\_seq）；session\_attachments 物理路径列名为 storage\_key（格式 \<sessionID\>/\<attachmentID\>\<ext\>）。  
* Store 全路径列投影与单快照只读聚合（models.go、sqlite\_repos.go、sqlite\_session\_fork.go、sqlite\_session\_diagnostics.go）：  
  * Session 扩展 ForkedFromSessionID、ForkedFromMessageID、ForkedFromTitle，同步更新 sessionSelectColumns/scanSession（GetByID、List）与 sessionListSelectColumns/scanSessionListRow（分页 ListFiltered）。  
  * GetSessionDiagnostics 在单次 WithReadTx 内统一通过 r.store.queryer(txCtx) 执行全部多表聚合查询（无 r.store.db 逃逸、零写库副作用），严格对齐 SessionCacheStats 真实字段（v、requests、cache\_hit\_requests、total\_input\_tokens、total\_cache\_read\_tokens、total\_cache\_write\_tokens、total\_output\_tokens、last\_context\_tokens、last\_hit\_rate、avg\_hit\_rate、rollup\_count 等）、nearest-rank P95 耗时及 Top 10 慢命令榜。  
* AI 运行态、未决审批与消息块映射（orchestrator.go、context.go、types.go）：  
  * 直接复用现网 (\*Orchestrator).IsSessionRunning(sessionID)、(\*Server).isAsyncSessionRunning(sessionID) 与 ListPendingApprovals(sessionID)。Web 会话待审批命令驻留于 Orchestrator 内存 o.pending（并防御性兼容 DB pending\_approval 行），冲突判定顺序严格先查 ListPendingApprovals（409 / SESSION\_PENDING\_APPROVAL\_CANNOT\_FORK）再查活跃运行态（409 / SESSION\_RUNNING\_CANNOT\_FORK）。  
  * messages.blocks\_json 采用 wire.MessageBlocksEnvelope，图片块为 wire.BlockTypeImage（"image"）+ attachment\_id，磁盘源附件缺失时优雅降级为只读 wire.BlockTypeText 占位块。  
* API DTO、附件存储与路由域隔离（sessions.go、session\_fork.go、session\_diagnostics.go、server.go、auth\_service\_token.go）：  
  * 后端会话 DTO 真实类型为 api.SessionResponse（统一覆盖分页列表项、详情、创建、更新与分叉响应），向后兼容输出谱系字段。  
  * 附件由 Server.attachments（\*attachments.LocalStore）管理，失败路径通过 defer DeleteSessionDir 确保零磁盘孤儿。  
  * middlewareWithServiceToken 通过 isExternalAgentAPIPath 自动将 POST /api/v1/sessions/{id}/fork 与 GET /api/v1/sessions/{id}/diagnostics 归入 Web 管理域，携带 apis\_st\_ 统一返回 403 / SERVICE\_TOKEN\_FORBIDDEN\_ON\_ADMIN\_ROUTE。  
* 前端工作台消息归组与抽屉分层（web/src/pages/workbench/）：  
  * tool 角色消息在前端归入 ToolCallGroup，分叉入口同步挂载于 ChatStream（普通边界消息气泡）与已闭环 ToolCallGroup 底部。  
  * SessionDiagnosticsDrawer（z-40）通过 isChildDrawerOpen 检测顶层 ExecutionSnapshotDrawer（z-50）打开态，确保第 1 次按 Esc 仅关闭快照抽屉、第 2 次按 Esc 才关闭诊断抽屉。

# **10\. 两轮红队安全审计修订与终审签发注记**

本节记录 Phase 3B（v1.11.0）发版前两轮 DSH 独立红队审计的完整闭环记录。一轮审计（对象 HEAD \= 9952e9fe084b37a1bb2dc2b547fd8d4dff662370，裁决 BLOCK）共发现 6 项问题（Critical 0 / High 2 / Medium 2 / Low 2）；整改提交后经二轮定点复审（对象 main 分支 HEAD \= d41dca69509955341eb473b45b6bd9206da88379，审计日期 2026-12-27），6/6 发现项与 P3B-01～P3B-08（8/8）全部 CLOSED，二轮新增缺陷 0 项，终审裁决 PASS — 正式签发 v1.11.0。

## **10.1 一轮 6 项发现全量闭环修订（9952e9f \-\> d41dca6）**

* H-01（高危，CLOSED — 全前缀工具调用边界完整性）：internal/server/ai/fork.go 的 ValidateForkBoundary 取消仅检查边界消息的限制，改为对前缀 0..boundaryIdx 内每一条 assistant 与 tool 消息无条件校验：拒绝 assistant 重复声明相同 tool\_call\_id、拒绝任意 tool 消息空 ID（含 blocks\_json 中空 ID tool\_result 块）、未声明 ID 或对已闭环 ID 重复提交结果；一旦前缀污染，该消息及之后所有边界均确定性返回 ErrInvalidForkBoundary（409 / INVALID\_FORK\_BOUNDARY）。前端 analyzeForkBoundaries 同步引入单调污染态 prefixTainted。  
* H-02（高危，CLOSED — 双层原子分叉围栏消除运行态 TOCTOU）：  
  * Orchestrator 在 o.mu 短锁下新增 forkingSessions map\[string\]int、导出哨兵错误（ErrSessionForking / ErrSessionPendingApproval / ErrSessionRunning）及 AcquireForkGuard(sessionID)（按「o.pending 待审批优先 \-\> activeRuns 活跃运行」原子校验并递增计数后立即释锁，返回 sync.Once 保护的幂等 release()）；acquireSessionRun 在围栏激活期间确定性返回 ErrSessionForking。  
  * api.Server 在 runsMu 短锁下同步新增 forkingSessions 与 acquireSessionForkFence，拦截围栏激活期内的 tryStartAsyncSessionRun / reserveAsyncSessionSlot / ReserveSessionRun（HTTP 409）。  
  * handleForkSession 在事务外磁盘克隆附件完成后、调用 ForkSession 之前获取 API \+ Orchestrator 双层围栏并复核 DB pending\_approval，严禁持锁跨越磁盘 I/O 或 SQLite WithTx；经正反向并发竞态探针实测，提交窗口内并发 RunTurn 与 POST /messages 均被确定性拦截且 LLM 0 调用，失败路径 defer DeleteSessionDir 保证 0 孤儿，释锁后正常 RunTurn 即刻恢复。  
* M-01（中危，CLOSED — React StrictMode 生命周期兼容）：sessionForkHelpers.ts 新增 mountLatestRequestGuard，将 ForkSessionModal.tsx 与 SessionDiagnosticsDrawer.tsx 的 createLatestRequestGuard() 生命周期绑定至 useEffect（每次 setup 新建独立活跃 guard 并恢复 mountedRef / isOpenRef / currentSessionIdRef，cleanup 仅 dispose() 当次局部 guard），100% 兼容 React StrictMode 双挂载并保留真实卸载后的永久 dispose() 防回写语义。  
* M-02（中危，CLOSED — 排障复盘简报凭据全量脱敏）：sessionForkHelpers.ts 新增纯函数 redactDiagnosticsSensitiveText，在 buildDiagnosticsMarkdownReport 执行 Markdown 转义与截断之前对慢命令、Subagent objective、会话标题与父子分支标题全量脱敏（覆盖 Authorization: Bearer/Basic、独立 Bearer/Basic、apis\_st\_、sk-、gh\[pousr\]\_、glpat-、AIza、AKIA、xox\[baprs\]-、JWT、URL userinfo 与敏感 query 参数、CLI 敏感参数、环境变量键值赋值及 PEM 私钥片段）。独立探针测试 21 组合成敏感明文 0 泄露，且保留完整 HTML/Markdown 安全转义。  
* L-01（低危，CLOSED — 前后端 blocks\_json 解析对齐）：ForkableMessageLike 扩展 blocks\_json 与 tool\_call\_id，前端 analyzeForkBoundaries 对齐后端优先解析 blocks\_json 中的 tool\_call / tool\_result 块，仅缺失或无对应块时回退解析 tool\_calls\_json / tool\_call\_id。  
* L-02（低危，CLOSED — 内核级附件防跟随）：依托现网 go.mod（go 1.26.0，零改动 go.mod），openSafeLocalSourceAttachment 升级为标准库 os.OpenRoot(realRoot) 受控根目录句柄 \+ 逐级 root.Lstat 拒绝符号链接与非常规文件 \+ root.Open(relPath) \+ f.Stat().Mode().IsRegular() \+ os.SameFile(lstatInfo, fstatInfo)，在内核层闭合打开期符号链接替换 TOCTOU；web/package.json 补充 "engines": { "node": "\>=22.18.0" }（无依赖与 lockfile 变更）。

## **10.2 二轮终审门禁实测留痕（HEAD \= d41dca69509955341eb473b45b6bd9206da88379）**

* 干净基线与禁改核验：报告落盘前 git status \--short 为空；相对 v1.10.0，go.mod、go.sum、internal/protocol/、cmd/agent/、internal/agent/、internal/guard/l3/、internal/server/ai/prefix\_stability\_test.go 全部 0 改动；migrations.go 相对一轮基线 9952e9f 0 改动；AGENTS.md 三项静态红线 0 命中；Phase 3B 改动全部 7 个 .tsx 文件 sm:min-h 为 0 命中。  
* 双端实测门禁（基于 git archive HEAD 600 个文件导出的 WSL2 Linux ext4 隔离副本）：  
  * go test \-race \-count=1 ./...：27 个测试包 PASS，0 FAIL / 0 DATA RACE；  
  * 定向竞态压测（-race \-count=10，覆盖边界校验、快照计算、P3B、H-01 与 H-02）：internal/server/ai（1.313s）与 internal/server/api（147.640s）全部 PASS，0 FAIL / 0 DATA RACE；  
  * cd web && npm test && npm run build（Node v22.24.0）：235/235 tests（61 suites）PASS，tsc \--noEmit && vite build 通过；  
  * Chromium 159 Headless \+ Playwright 真实浏览器实测：Vite dev（StrictMode 开启）诊断抽屉 4 区块与分叉弹窗提交跳转正常、0 报错；生产构建 640px 与 767px 视口 0 水平溢出、核心控件全部 \>= 44px、2 步 Esc 分层退栈正常；  
  * CGO\_ENABLED=0 go build \-tags embed\_web ./cmd/server & CGO\_ENABLED=0 go build ./cmd/agent（含 linux/amd64 与 linux/arm64）：全静态 ELF 通过，web/dist 与内嵌 FS 逐文件 SHA-256 校验 DIST\_FILES=3 EMBED\_FILES=3 MISMATCH=0。  
* 终审签发裁决：6/6 发现项全量 CLOSED，P3B-01～P3B-08（8/8）全量 CLOSED，正式签发 v1.11.0。