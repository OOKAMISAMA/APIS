# **APIS Phase 2B 设计规范：受控 L1 只读 Subagent 与 DSH 委托排障**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.9.0（Phase 2B：受控 L1 只读 Subagent \+ DSH Agent 级委托排障） |
| 前置基线 | APIS v1.8.5（Schema Migration 015\_ops\_skills、internal/server/skills/、internal/server/execbus/、ai/tool\_registry.go 过滤机制、Streamable HTTP MCP 网关） |
| 建议仓库落盘路径 | docs/design-phase2b-subagent-triage.md |
| 更新日期 | 2026-12-24 |
| 适用范围 | internal/server/triage/、internal/server/store/、internal/server/ai/、internal/server/mcp/、internal/server/api/、cmd/server/、web/src/ |

# **1\. 背景、目标与已锁定产品决策**

# **1.1 演进定位**

APIS 与 DeepSeek Harness（DSH）沿"方向 A（DSH 作为入口调用 APIS）+ 方向 C（吸收 DSH 范式纯 Go 演进 APIS）"联合演进。在 v1.8.0 落地无头执行总线、Agent Service Token 与 MCP 网关，并在 v1.8.5 落地 Ops Skills 渐进式披露与知识共享之后，Phase 2B（v1.9.0）以一套统一的「无头 L1 只读自主排障内核（internal/server/triage）」同时打通两大高阶能力：

* 方向 C（APIS 工作台并行分治）：在工作台主会话暴露受控 L1 只读子代理工具 spawn\_readonly\_subagent，将多机原始日志收集与初筛下沉到子上下文执行，仅向主会话回传结构化取证摘要与可追溯 exec\_id，彻底缓解多机排障撑爆主上下文与提前 Rollup 问题。  
* 方向 A（DSH Agent 级委托排障）：在 MCP 与 External REST 网关开放 apis\_delegate\_triage、apis\_get\_triage\_status、apis\_cancel\_triage，允许 DSH 将复杂多节点排障任务整包委托给 APIS 自主取证，并通过审计页「自主排障轨迹」一键「转入工作台修复（Handoff）」衔接人工 L2 审批流。

# **1.2 已锁定产品决策（全部采用推荐口径）**

* 模型路由策略：本期不增设独立子代理模型配置项。工作台 Subagent 直接复用当前父会话解析出的主 LLM Provider/Model；DSH 委托排障直接复用系统当前默认激活的主 LLM Provider/Model。  
* 工作台 spawn\_readonly\_subagent 默认启用策略（选项 A）：在服务端注入 TriageEngine 的默认运行环境下，对所有新建会话默认启用 spawn\_readonly\_subagent（单节点复杂排查同样可用以隔离海量日志，且会话中途从 1 台扩展至多台节点时无需动态增删 Tool Definitions，零击穿 KV Cache）；升级前已冻结的老会话（prompt\_snapshot\_meta\_json 中未置 subagent\_tool\_enabled）维持原工具集不变，确保零漂移。  
* Handoff 转入工作台初始状态（选项 A）：点击「转入工作台修复」创建新会话时，自动绑定有效节点 Scope 并将委托排障诊断摘要、证据索引与建议修复操作清单预置为首条只读上下文卡片，绝不自动触发 AI 推理，由操作员审阅后按需发出修复指令。  
* 审计页展示口径（选项 A）：GET /api/v1/audit 坚持"全量命令零遗漏"原则，支持通过 origin 参数（all \| web \| external \| triage，默认 all）将 command\_executions、external\_executions 与 triage\_executions 三表统一归并平铺检索（展示所属 triage\_run\_id 徽章）；同时在审计页顶部新增独立「自主排障轨迹」Tab 按任务维度聚合查看并支持 Handoff。

# **1.3 明确非目标（Non-Goals）**

* 不修改 internal/protocol/、cmd/agent/ 与 internal/agent/：被管端零改动、无需升级，保持 CGO\_ENABLED=0 静态编译与 modernc.org/sqlite 零 CGO 交付。  
* go.mod / go.sum 保持零新增第三方依赖。  
* 暂不实现 Cron 定时巡检、会话分叉（Fork）、Webhook 外部通知与薄 DSH Cordis 插件（留待 Phase 3 / v2.0.0）。  
* 子代理与委托排障绝对禁止执行任何 L2/L3 变更操作，也不支持弹出人工审批卡片（任何建议变更仅以只读文本清单形式回传）。

# **2\. 不可违背的工程与安全不变量（Hard Invariants）**

所有实现代码与测试用例必须无条件满足以下 8 条铁律，违反任一条均视为阻塞验收：

* L1 绝对只读锁死（零审批风暴）：无论父会话是否处于有效 auto\_mode\_until 窗口内，也不论外部 Service Token 是否开启 L2 \+ client\_delegated，internal/server/triage 内核硬编码只放行 guard.RiskLevelL1。任何命中 L2、L3 或 AST 解析截断/异常的命令在 hub.DispatchCommand 前即刻硬拦截，落库 triage\_executions（status=blocked），hub 下发次数严格为 0，并向子代理 LLM 返回结构化提示引导其仅做只读取证。  
* Scope 严格子集与热移除 TOCTOU 防护：入参 node\_ids 必须非空且严格为父会话当前活跃节点集（或 Token node\_scope\_ids）的子集。每次子代理调用 hub.DispatchCommand 前必须实时复核节点仍在活跃 Scope（父会话通过 scopeMembershipMu / 实时 Scope 回调复核）以及外部 Token 未吊销且未过期；发现越界或失效立即中止该节点探测。  
* 绝对反递归与硬预算天花板：triage 内核专用 ToolRegistry 仅允许注册 execute\_command（L1 锁死版）及按启停态条件注册的 load\_skill，绝对禁止注册 spawn\_readonly\_subagent（最大嵌套深度硬编码为 1）。强制执行单轮/单 Token/全服务并发槽位上限、最大步数、总超时与返回摘要 8 KiB 裁剪上限。  
* MCP 能力校验前置与 404 防枚举：延续 v1.8.5 红队修订口径，在 internal/server/mcp/tools.go 的 tools/call 分发链路中，必须将 requireTokenCapability 校验前置到参数 JSON 解码之前；缺失 triage:delegate 时无论参数格式是否合法一律返回 mcp.CodeCapabilityForbidden（"CAPABILITY\_FORBIDDEN"）。查询或取消非当前 Token 所属的 triage\_id 与不存在 ID 统一返回 404 / TRIAGE\_NOT\_FOUND。  
* 路由域物理隔离：Web 管理域（/api/v1/triages\*、/api/v1/triages/{id}/handoff）仅接受人类管理员 Web 登录态，携带 Authorization: Bearer apis\_st\_... 必须返回 403；外部 Agent 域（/api/v1/external/triages\*）仅接受合法 Service Token，拒绝 Web Cookie/JWT。  
* 锁边界、事务原子性与 Panic 纵深防护：严禁持有内存互斥锁跨越 SQLite WithTx 事务或网络 I/O；并发槽位释放与任务终态流转必须通过原子 CAS 事务完成；所有子代理及异步委托 goroutine 必须包裹 defer recover()，捕获意外 panic 并可靠落态 failed、释放并发槽位及记录错误日志。  
* 取消级联与启动孤儿清扫：上游请求/会话中止或显式调用取消接口时，必须立即取消子代理 context 并级联调用 hub.CancelCommand 强杀远端在途 PGID，全量测试在 go test \-race 下无 goroutine 泄漏；服务端启动初始化时自动将 SQLite 中残留的 status \= 'running' 孤儿 triage\_runs 标记为 failed（error\_message \= "server\_restarted"）。  
* 前缀缓存零漂移与回放防伪造：既有 internal/server/ai/prefix\_stability\_test.go 与 v1.8.5 零漂移金样断言 100% 零修改通过；子代理输出与预加载 Skill 正文复用安全字节扫描标签隔离（绝不基于 strings.ToLower 字节偏移切片原串）；前端仅凭结构化工具元数据（meta.name \=== "spawn\_readonly\_subagent"）渲染 SubagentRunCard，严禁凭普通命令输出文本前缀误判。

# **3\. 模块一：无头 L1 自主排障内核（internal/server/triage/）**

# **3.1 包结构规划**

* internal/server/triage/doc.go：包职责与不变量说明  
* internal/server/triage/types.go：领域枚举、请求/结果/进度 DTO、预算常量与哨兵错误  
* internal/server/triage/limiter.go：Token 级 \+ 会话级 \+ 全服务级并发槽位控制器（支持 context 等待/非阻塞拒绝与幂等释放）  
* internal/server/triage/prompts.go：子代理专用 L1 只读 System Prompt 构造、安全隔离标签净化（复用/对齐安全字节扫描算法）与结构化 JSON/Markdown 输出提取  
* internal/server/triage/engine.go：核心无头 ReAct 循环、L1 硬锁执行器、热 Scope 校验回调、Graceful Wrap-up 优雅收尾与取消级联  
* internal/server/triage/triage\_test.go：并发槽位、L1 硬锁、热移除、反递归、收尾、panic 恢复与孤儿清扫单元测试

# **3.2 统一状态机与预算参数表**

状态流转：running \-\> completed \| partial \| failed \| canceled（终态不可逆，统一通过 CAS 事务写入）。

| 参数维度 | 工作台 Subagent（web\_subagent） | DSH 委托排障（external\_mcp\_triage / external\_rest\_triage） |
| :---- | :---- | :---- |
| LLM 模型来源 | 复用当前父会话已解析的主 Provider/Model | 复用系统当前默认激活的主 Provider/Model |
| 节点数上限 | 1..5 台（必须为父会话当前 Scope 子集） | 1..5 台（必须为 Token node\_scope\_ids 子集） |
| 预加载 Skills 上限 | 0..3 个（均必须存在且 enabled \= 1） | 0..3 个（均必须存在且 enabled \= 1） |
| 目标描述 objective | 1..500 runes，禁止控制字符与 NUL | 1..500 runes，禁止控制字符与 NUL |
| 并发槽位限制 | 单父会话并发上限 3（受全服务硬上限 4 约束） | 单 Token 并发上限 2；全服务所有入口硬上限 4 |
| 步数上限 max\_steps | 默认 6，入参范围 1..10 | 默认 8，入参范围 1..12 |
| 总超时 timeout\_sec | 默认 90s，入参范围 15..180 | 默认 120s，入参范围 15..180 |
| 单轮最大工具并发 | 最多 4 条 L1 命令并发，单条命令默认超时 30s（上限 60s） | 同左 |
| 单条命令输出裁剪 | LLM 上下文见 8 KiB / 200 行（复用 ai.TruncateConfig）；落库上限 64 KiB | 同左 |
| 返回摘要上限 | summary\_markdown 硬上限 8 KiB（UTF-8 安全截断） | 同左，另含最多 20 条 suggested\_actions（每条命令上限 512 字符，纯只读建议） |

# **3.3 核心执行生命周期（Engine.Run）**

* 前置校验与并发槽位申请：校验参数边界、Scope 子集、预加载 skill\_slugs（全部须 enabled \= 1）并申请并发槽位；槽位满立即返回 ErrConcurrencyLimitExceeded（REST 返回 429，MCP 返回 isError: true \+ CONCURRENCY\_LIMIT\_EXCEEDED）。  
* 主模型解析：web\_subagent 由调用方注入父会话已解析的 LLM 客户端/元信息；external\_\* 通过现有 ProviderFactory 解析系统默认激活 LLM Provider（若未配置主模型，立即释放槽位并返回 ErrNoDefaultLLMProvider）。  
* 落库初始 triage\_runs（status \= running）并启动受控 ReAct 循环：  
  * 构造子代理专用 System Prompt：明确告知角色为「APIS L1 只读取证子代理」，列出本次目标节点的静态基线卡片与瞬态遥测、已预加载的 `<ops_skill ...>` 正文以及其余已启用技能的 Tier 0 索引。  
  * 构造子代理专用 ToolRegistry（ASCII 升序）：`execute_command`（强制 L1 锁死版本）+（当存在启用技能时）`load_skill`（带同 run 去重）。严禁出现 `spawn_readonly_subagent`。  
  * 每次调用 `execute_command` 时按序执行：  
    * a. 热复核回调 `ScopeChecker(ctx, nodeID)`（确认节点未被移出父会话、Token 未吊销且节点仍在 Scope）；  
    * b. 调用 `guard.Engine.Evaluate(command)`；若 `res.Level != guard.RiskLevelL1`，直接落库 `triage_executions`（`status=blocked`），向模型返回结构化只读拦截说明，绝不调用 `hub`；  
    * c. 命中 L1 则落库 `triage_executions`（`status=running`），登记 `taskID` 至取消追踪回调，调用 `hub.Hub.DispatchCommand` 执行并更新终态与输出；  
    * d. 通过回调发送实时进度事件（驱动工作台 SSE `subagent.progress`）。  
* 优雅收尾（Graceful Wrap-up）：  
  * 当达到 `max_steps` 或剩余总超时不足 `10s`（且已至少采集 1 条执行证据）时，停止下发工具，向 LLM 发起一次 `Tools: nil` 的收尾调用（独立收尾超时 `15s`，但受父取消信号约束），汇总已有证据并写入 `status = partial`；  
  * 若正常完成则解析结构化输出（根因总结 `summary_markdown` \+ 可选 `suggested_actions` 只读建议数组，包含 `node_id`、`command`、`reason`、`risk_hint`），写入 `status = completed`。  
* 终态收口与清理：defer 确保释放并发槽位、注销在途 taskID 追踪，并将意外 panic 转为 `status = failed` 持久化。

# **4\. 模块二：SQLite Migration 016\_triage\_runs\_and\_executions 与 Store 扩展**

# **4.1 Migration 016\_triage\_runs\_and\_executions**

在 internal/server/store/migrations.go 紧接 version: 15（015\_ops\_skills）追加 version: 16，所有时间字段严格采用 INTEGER 存储 UTC Unix 毫秒：

```
-- 1. 自主排障任务主表（统一承载工作台 Subagent 与 DSH 委托排障）
CREATE TABLE triage_runs (
    id                     TEXT PRIMARY KEY,
    origin_kind            TEXT NOT NULL CHECK (origin_kind IN (
                               'web_subagent', 'external_mcp_triage', 'external_rest_triage'
                           )),
    parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    parent_tool_call_id    TEXT NOT NULL DEFAULT '',
    service_token_id       TEXT REFERENCES service_tokens(id),
    actor_label            TEXT NOT NULL DEFAULT '',
    idempotency_key        TEXT NOT NULL DEFAULT '',
    node_ids_json          TEXT NOT NULL,
    skill_slugs_json       TEXT NOT NULL DEFAULT '[]',
    objective              TEXT NOT NULL,
    status                 TEXT NOT NULL CHECK (status IN (
                               'running', 'completed', 'partial', 'failed', 'canceled'
                           )),
    steps_used             INTEGER NOT NULL DEFAULT 0,
    max_steps              INTEGER NOT NULL,
    provider_id            TEXT NOT NULL DEFAULT '',
    model_id               TEXT NOT NULL DEFAULT '',
    prompt_tokens          INTEGER NOT NULL DEFAULT 0,
    completion_tokens      INTEGER NOT NULL DEFAULT 0,
    cached_tokens          INTEGER NOT NULL DEFAULT 0,
    summary_markdown       TEXT NOT NULL DEFAULT '',
    suggested_actions_json TEXT NOT NULL DEFAULT '[]',
    error_message          TEXT NOT NULL DEFAULT '',
    handoff_session_id     TEXT NOT NULL DEFAULT '',
    duration_ms            INTEGER NOT NULL DEFAULT 0,
    started_at             INTEGER NOT NULL,
    finished_at            INTEGER,
    created_at             INTEGER NOT NULL
);

CREATE INDEX idx_triage_runs_status_created ON triage_runs(status, created_at DESC);
CREATE INDEX idx_triage_runs_session_created ON triage_runs(parent_session_id, created_at DESC);
CREATE INDEX idx_triage_runs_token_created ON triage_runs(service_token_id, created_at DESC);
CREATE UNIQUE INDEX idx_triage_runs_idempotency
    ON triage_runs(service_token_id, idempotency_key)
    WHERE service_token_id IS NOT NULL AND idempotency_key != '';

-- 2. 自主排障内部命令执行快照表（统一归并进审计台账）
CREATE TABLE triage_executions (
    id               TEXT PRIMARY KEY,
    triage_run_id    TEXT NOT NULL REFERENCES triage_runs(id) ON DELETE CASCADE,
    step_index       INTEGER NOT NULL,
    node_id          TEXT NOT NULL,
    command          TEXT NOT NULL,
    command_sha256   TEXT NOT NULL,
    risk_level       TEXT NOT NULL CHECK (risk_level IN ('L1', 'L2', 'L3')),
    guard_rule       TEXT NOT NULL DEFAULT '',
    guard_reason     TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL CHECK (status IN (
                         'blocked', 'running', 'completed', 'failed', 'canceled'
                     )),
    exit_code        INTEGER,
    output_text      TEXT NOT NULL DEFAULT '',
    output_truncated INTEGER NOT NULL DEFAULT 0,
    duration_ms      INTEGER NOT NULL DEFAULT 0,
    started_at       INTEGER,
    finished_at      INTEGER,
    created_at       INTEGER NOT NULL
);

CREATE INDEX idx_triage_exec_run_step ON triage_executions(triage_run_id, step_index ASC, created_at ASC);
CREATE INDEX idx_triage_exec_node_created ON triage_executions(node_id, created_at DESC);
CREATE INDEX idx_triage_exec_created ON triage_executions(created_at DESC);
```

# **4.2 store.Store 扩展接口与联动清理**

在 internal/server/store/repository.go 中扩展 Store.Triage() TriageRepository：

* Runs CRUD 与原子流转：`CreateRun`、`GetRunByID`、`GetRunByIdempotencyKey`、`ListRuns`、`UpdateRunProgress`、`FinishRun`（CAS 仅允许从 `running` 迁移至终态）、`SetHandoffSessionID`、`MarkOrphanedRunningAsFailed`（启动孤儿清扫）。  
* Executions 快照：`CreateExecution`、`GetExecutionByID`、`ListExecutionsByRun`、`ListExecutionsForAudit`、`FinishExecution`。  
* 联动规则：  
  * `ServiceTokens().Revoke` 成功后，由上层/总线触发取消该 Token 下全部在途 `triage_runs`；  
  * `Nodes().Delete` 成功后，触发热移除感知并取消正在操作该节点的在途命令。

# **5\. 模块三：方向 C — 工作台并行分治（spawn\_readonly\_subagent）**

# **5.1 AI 编排引擎与缓存亲和适配（internal/server/ai/）**

1. `PromptSnapshotMeta` 向后兼容扩展（`internal/server/ai/context.go`）：

```
type PromptSnapshotMeta struct {
    Version             int               `json:"v"`
    GlobalContextHash   string            `json:"global_context_hash"`
    KnownNodes          map[string]string `json:"known_nodes"`
    SkillsIndexHash     string            `json:"skills_index_hash,omitempty"`
    SkillsToolEnabled   bool              `json:"skills_tool_enabled,omitempty"`
    SubagentToolEnabled bool              `json:"subagent_tool_enabled,omitempty"`
}
```

2. 默认启用与零漂移兼容策略：  
   * 在 `OrchestratorConfig` 中新增可选字段 `TriageEngine`（生产环境 `cmd/server/main.go` 与 `api.NewServer` 默认装配）。  
   * 新会话首轮冻结快照时：若 `Orchestrator.triageEngine != nil`，置 `SubagentToolEnabled = true`，并在 System Prompt 末尾（或静态指导段内，仅当 `subagentEnabled == true` 时拼接）补充简短的只读子代理使用指引；若 `Orchestrator.triageEngine == nil`（覆盖既有零漂移单测与金样断言），`SubagentToolEnabled` 保持 `false` 且 System Prompt 与 Tool Definitions 保持 100% 字节零漂移。  
   * 老冻结会话（升级前已落库且 `SubagentToolEnabled == false`）维持原冻结工具集不变，防止中途修改 Tool Definitions 击穿上游 KV Cache；当老会话触发 `rollup.go`（`executeRollupWithCutSelector`）重建快照时，自动按当前 `triageEngine != nil` 激活 `SubagentToolEnabled = true`；RotateSessionAffinity 保持轻量原语义（仅递增 affinity\_epoch 并清理亲和熔断器），不重建系统快照、不改变 SubagentToolEnabled。  
3. `ToolRegistry` 过滤接入（`internal/server/ai/subagent_tool.go`）：  
   * 接入既有 `DefinitionsFiltered` / `NamesFiltered` / `LookupFiltered`，工具名严格 ASCII 升序：`execute_command` \< `load_skill` \< `spawn_readonly_subagent`。  
   * `subagentTool.Execute` 内部二次复核 `SubagentToolEnabled` 与当前节点 Scope，防止旧会话或异常调用绕过。  
4. `spawn_readonly_subagent` JSON Schema：

```
{
  "type": "object",
  "properties": {
    "node_ids": {
      "type": "array",
      "items": { "type": "string" },
      "minItems": 1,
      "maxItems": 5,
      "description": "要并行只读取证的目标节点 ID 列表，必须是当前会话作用域内节点的子集"
    },
    "objective": {
      "type": "string",
      "description": "本次只读取证的具体目标（1-500 字符），例如排查指定服务日志、端口监听与负载瓶颈"
    },
    "skill_slugs": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 3,
      "description": "可选，预加载最多 3 个已启用的 Ops Skills slug"
    },
    "max_steps": {
      "type": "integer",
      "minimum": 1,
      "maximum": 10,
      "description": "可选，子代理最大推理步数，默认 6"
    }
  },
  "required": ["node_ids", "objective"],
  "additionalProperties": false
}
```

5. 返回主会话的结构化结果封装：  
   * 将子代理汇总输出包裹在 `<subagent_report triage_id="trg_..." status="completed" steps="4/6">...</subagent_report>` 隔离边界中（同样采用安全字节扫描防止闭合标签逃逸），包含 `summary_markdown`、`evidence_exec_ids` 与只读 `suggested_actions`，确保原始数万行日志留在 `triage_executions` 而不污染主对话上下文。  
6. 取消级联与 SSE 实时进度：  
   * 在 `activeSessionRun` 中登记每个运行中子代理的 `cancelFunc` 与关联 `triage_id`；支持主会话级「中止会话」（`POST /api/v1/sessions/{id}/abort`）与单卡级「中止子任务」（`POST /api/v1/sessions/{id}/tasks/{taskId}/cancel`）精准终止对应子代理并回收全部远端 PGID。  
   * 新增 SSE 事件 `subagent.progress`：推送 `session_id`、`tool_call_id`、`triage_id`、`status`、`steps_used`、`max_steps`、`exec_count`、`latest_node_id`、`latest_command`、`duration_ms`、`summary_preview`。

# **6\. 模块四：方向 A — DSH 委托排障、Web 管理 API 与审计统一归并**

# **6.1 Service Token 能力扩展**

* 在 `internal/server/store/models.go` 新增常量 `ServiceTokenCapTriageDelegate = "triage:delegate"` 并纳入 `IsValidServiceTokenCapability`（默认创建不勾选，保持最小权限；兼容既有 v1.8.0 / v1.8.5 Token）。

# **6.2 MCP 新增 3 个工具（POST /api/v1/mcp）与同构 External REST**

能力校验严格前置在 JSON 参数解码之前；`tools/list` 按 ASCII 升序动态裁剪：

* 无 `triage:delegate` → 隐藏 `apis_delegate_triage`、`apis_cancel_triage`；  
* 无 `triage:delegate` 且无 `audit:read` → 隐藏 `apis_get_triage_status`。

| MCP Tool 名称 | 同构 External REST | 必需 Capability | 核心入参（必填标 \*） | 行为与安全边界 |
| :---- | :---- | :---- | :---- | :---- |
| apis\_delegate\_triage | POST /api/v1/external/triages | triage:delegate | node\_ids\*\[\], objective\*, skill\_slugs?\[\], idempotency\_key? (16..64 ASCII), max\_steps? (1..12, 默认 8), timeout\_sec? (15..180, 默认 120), wait\_ms? (0..30000, 默认 15000\) | 校验 node\_ids 属于 token.node\_scope\_ids；10 分钟窗口幂等防重（同 key 换 node\_ids/objective 返回 409 / IDEMPOTENCY\_CONFLICT）；校验单 Token（2）与全服务（4）并发上限；后台启动 L1 排障并有界等待 wait\_ms，快速完成直接返回结论，超时返回 status=running \+ triage\_id \+ triage\_url |
| apis\_get\_triage\_status | GET /api/v1/external/triages/{id} | triage:delegate 或 audit:read | triage\_id\* | 强 Token 归属校验（越权与不存在统一返回 404 / TRIAGE\_NOT\_FOUND）；返回 status、steps\_used、max\_steps、token\_usage、summary\_markdown、evidence\_exec\_ids、suggested\_actions、triage\_url、error\_message |
| apis\_cancel\_triage | POST /api/v1/external/triages/{id}/cancel | triage:delegate | triage\_id\* | 强 Token 归属校验；立即中止运行中的委托排障并级联强杀远端 PGID；已终态则幂等返回当前状态 |

`triage_url` 构造规范：沿用 Phase 1 受信 Origin 归一化规则，生成 `<origin>/audit?tab=triage&run=<triage_id>`，严禁拼接不可信任意 Host 头。

# **6.3 Web 管理域 API（仅管理员登录态，拒绝 apis\_st\_ 返回 403）**

在 `internal/server/api/triages.go` 新增：

* `GET /api/v1/triages`：分页查询全部自主排障记录（支持 `origin`、`status`、`node_id`、`q`、`limit`、`offset` 过滤），返回 `items` \+ `running_count`。  
* `GET /api/v1/triages/{id}`：获取单次排障完整详情，含 `summary_markdown`、`suggested_actions`、Token 统计以及按 `step_index ASC` 排列的全部 `executions`（每条 L1/拦截命令快照）。  
* `POST /api/v1/triages/{id}/cancel`：管理员从审计页或工作台强制中止任意在途 `triage_run`。  
* `POST /api/v1/triages/{id}/handoff`（**一键转入工作台修复，采用选项 A**）：  
  * 仅允许对终态（`completed` / `partial`）的 `triage_run` 发起；若该 `triage_run` 已存在有效的 `handoff_session_id` 且目标会话未被删除，直接幂等返回该 `session_id`（可通过入参 `force_new: true` 显式新建）。  
  * 过滤出原 `node_ids` 中目前仍存在于 `nodes` 表的有效节点作为新会话初始 Scope（若全部节点均已删除，仍允许创建空 Scope 会话并在返回中给出提示）。  
  * 在新会话中写入一条结构化背景上下文消息（`role: system` 或专用只读上下文消息卡片，明确标注来源 `triage_id`、原始目标、根因摘要、证据 `exec_id` 及只读建议修复清单），**绝不自动发起 LLM 推理**；返回 `session_id` 与跳转路径 `/workbench?session=<id>`。

# **6.4 统一审计归并（GET /api/v1/audit 与 GET /api/v1/audit/{id}，采用选项 A）**

* `GET /api/v1/audit` 扩展查询参数 `origin` 支持 `all | web | external | triage`（默认 `all`）。  
* 归并层将 `command_executions`、`external_executions` 与 `triage_executions` 三表按 `created_at DESC` 统一排序分页，确保全量命令零遗漏。  
* `CommandExecutionResponse` 向后兼容扩展可选字段：  
  * `triage_run_id`: string（仅 `triage_executions` 填充，前端展示可点击跳转至 `?tab=triage&run=<triage_run_id>` 的来源徽章）  
  * `origin_kind`: 新增 `"web_subagent"` \| `"external_mcp_triage"` \| `"external_rest_triage"`  
* `GET /api/v1/audit/{id}` 支持按 `tex_` 前缀（或回退查询）读取 `triage_executions` 单条完整执行快照，无缝复用前端 `ExecutionSnapshotDrawer`。

# **7\. 模块五：前端交互闭环规格（web/src/）**

严格遵守 `.agents/rules/web-frontend.md`（浅色与深色模式同等维护、四色安全语义、移动端 `< 768px` 主操作/中止按钮 `min-h-[44px]`、长命令行 `overflow-x-auto` 独立横向滚动、零水平溢出）：

* 工作台 `SubagentRunCard.tsx`（`web/src/pages/workbench/components/`）与归一化助手 `subagentToolCard.ts`：  
  * 严格仅信任结构化工具元数据（`meta.name === "spawn_readonly_subagent"`）识别子代理卡片，严禁凭普通 `execute_command` 输出文本前缀伪造分类。  
  * 折叠态：目标概述、多节点色标胶囊、状态与步数进度（运行态蓝色呼吸灯 `第 3/6 步 · 4 条只读命令` / 完成翡翠绿 / 部分完成琥珀橙 / 失败或中止警示红）、耗时与运行中单卡「中止」按钮（移动端 `min-h-[44px]`）。  
  * 展开态：已用 Skill 标签、步骤级 L1 命令列表（含节点胶囊、状态、退出码、耗时，点击打开 `ExecutionSnapshotDrawer` 查看完整输出）、Token 消耗以及 `SafeMarkdown` 渲染的结构化取证摘要与只读建议修复列表。  
  * 实时进度：通过统一 `sseStore` 订阅 `subagent.progress` 更新对应卡片进度，组件卸载与会话切换严格清理防串台。  
* 审计页新增「自主排障轨迹」Tab 与来源归并（`web/src/pages/audit/`）：  
  * 审计页顶部 Tab 扩展为：**全部记录 / 外部待审批 (N) / 自主排障轨迹 / Agent 升级审计**，支持 `?tab=triage&run=<triage_id>` URL 深链自动打开排障轨迹抽屉（`TriageRunDrawer.tsx`）。  
  * 主审计流「来源筛选」新增 `子代理/委托排障 (triage)` 选项，列表项展示 `子代理 · L1只读` / `MCP 委托 · <actor_label>` 徽章及可点击的 `triage_run_id` 链接。  
  * `TriageRunDrawer.tsx`：展示任务元信息、来源标签、节点胶囊、Token 与耗时、完整步骤命令快照列表、经 `SafeMarkdown` 渲染的根因摘要与只读建议操作块，以及醒目的\*\*「转入工作台修复」\*\*按钮（点击调用 `POST /api/v1/triages/{id}/handoff` 并路由至 `/workbench?session=<id>`；移动端 `min-h-[44px]`）。  
* Service Token 管理联动（`ServiceTokensSection.tsx`）：  
  * 创建 Token 表单能力勾选区新增 `triage:delegate`（默认不勾选，附简短说明"允许通过 MCP 发起 L1 只读多机自主排障，消耗主模型 Token，受单 Token 并发上限 2 约束"）；Token 列表与详情徽章完整展示该能力。  
* 工作台 Handoff 预置上下文渲染：  
  * 当会话包含来自 `handoff` 的只读排障交接上下文时，在对话流顶部清晰渲染为带「来源：自主排障 `trg_...`」标识的摘要与建议操作卡片，静候操作员输入修复指令（不自动发消息）。

# **8\. 红队安全与稳定性回归门禁（P2B-01 ～ P2B-08）**

测试落盘至 `internal/server/triage/triage_test.go`、`internal/server/ai/subagent_test.go` 与 `internal/server/api/security_triage_mcp_test.go`，全量在 `go test -race ./...` 下通过：

| 门禁编号 | 验证场景 | 强制断言 |
| :---- | :---- | :---- |
| P2B-01 | L1 绝对只读与权限隔离 | 父会话开启有效 auto\_mode\_until 或外部 Token 开启 L2 \+ client\_delegated 时，子代理/委托排障投喂 L2 命令、L3 红线及 AST 混淆载荷 100% 拦截，triage\_executions 落库 blocked，hub 下发次数严格为 0 |
| P2B-02 | Scope 子集与热移除 TOCTOU | 传入 Scope 外 node\_id 立即拒绝；运行中途从父会话移除目标节点或吊销外部 Service Token，下一探测步立即中止且不再向被移除节点下发命令 |
| P2B-03 | 反递归、并发上限与优雅收尾 | 验证子代理 ToolRegistry 不含 spawn\_readonly\_subagent；单会话（3）/单 Token（2）/全服务（4）超限请求被确定性拒绝；达 max\_steps 或超时触发 Graceful Wrap-up 落态 partial |
| P2B-04 | MCP 能力前置防探测与归属隔离 | 无 triage:delegate 的 Token 调 tools/list 隐藏 3 工具，直接 tools/call（即使传畸形 JSON）统一返回 CAPABILITY\_FORBIDDEN；Token B 查询/取消 Token A 的 triage\_id 统一返回 404 / TRIAGE\_NOT\_FOUND |
| P2B-05 | 路由域物理隔离 | 合法 apis\_st\_ Token 访问 GET/POST /api/v1/triages\* 及 handoff 全量返回 403；Web Cookie/JWT 访问 /api/v1/external/triages\* 全部拒绝 |
| P2B-06 | 幂等防重与取消 PGID 级联 | 同 idempotency\_key 并发 5 次调 apis\_delegate\_triage 仅创建 1 条 triage\_run 并仅执行 1 次；同 key 换 node\_ids 或 objective 返回 409；取消运行中任务可靠触发 hub.CancelCommand 且 \-race 无 goroutine 泄漏 |
| P2B-07 | Panic 纵深恢复与启动孤儿清扫 | 注入模拟 panic 不导致进程崩溃，triage\_run 落态 failed 且并发槽位正确归零；模拟重启调用 MarkOrphanedRunningAsFailed 将残留 running 全部置为 failed |
| P2B-08 | 前缀缓存零漂移与回放防伪造 | 既有 prefix\_stability\_test.go 与 v1.8.5 零漂移金样断言零修改通过；老冻结会话不暴露 spawn\_readonly\_subagent；安全字节扫描拦截 `<subagent_report>` 与 `<ops_skill>` Unicode 闭合标签逃逸；前端普通命令输出伪造标签不被误判为 SubagentRunCard |

# **9\. 四泳道交付计划与验收标准**

| 泳道 | 目录范围 | 核心交付物 | 泳道门禁命令 |
| :---- | :---- | :---- | :---- |
| Lane 1 | internal/server/store/、internal/server/triage/ | Migration 016、TriageRepository、无头 L1 自主排障内核、并发槽位与优雅收尾、孤儿清扫及内核单测 | go test \-race ./internal/server/store/... ./internal/server/triage/... |
| Lane 2 | internal/server/ai/ | subagent\_tool.go、PromptSnapshotMeta 与 rollup.go 适配、activeSessionRun 取消级联、subagent.progress SSE 事件、subagent\_test.go 与零漂移回归 | go test \-race ./internal/server/ai/... ./cmd/server/... |
| Lane 3 | internal/server/mcp/、internal/server/api/、cmd/server/ | triage:delegate 能力扩展、3 个 MCP Tools \+ External REST、Web /api/v1/triages\* 与 handoff、audit.go 三表归并、main.go 启动孤儿清扫与接线、P2B-01～P2B-08 红队单测 | go test \-race ./... 且 CGO\_ENABLED=0 go build ./cmd/server ./cmd/agent |
| Lane 4 | web/src/ | SubagentRunCard.tsx、subagentToolCard.ts、AuditPage 自主排障轨迹 Tab 与 TriageRunDrawer（含转入工作台修复）、ServiceTokensSection 联动、浅深色与移动端双端实测 | cd web && npm test && npm run build 与 WSL2 本地 DSH 端到端联调 |

# **10\. Phase 3（v2.0.0）衔接边界备忘**

* 定时只读巡检（Cron）：Phase 3 将直接复用 Phase 2B 建好的 internal/server/triage 引擎与 ops\_skills 知识库，新增 cron\_schedules 与巡检异常转会话入口，无需重写执行面。  
* 会话分叉（Fork）与 Webhook 通知：在统一事件流与审计骨架之上增量叠加。

# **11\. 与 v1.8.5 代码基线对齐及三轮红队审计修订注记**

本节记录 Phase 2B（v1.9.0）在落地前与 v1.8.5（f6d1c915f18c2cd6d77a6dc2729ad8db3890e228）真实代码基线核对产生的符号与接口映射，以及发版前三轮 DSH 独立红队审计最终确认的 14/14 全量闭合修订。最终签发标的为 main 分支提交 14ecc2392515534fb8de5bf21eadcae8ddcc8ade（三轮终审结论：PASS，Critical 0 / High 0 / Medium 0 / Low 0，OPEN \= 0）。凡与第 1～10 节原始描述存在细微口径或加固收紧之处，以本节最终锁定口径为准。

# **11.1 SQLite Migration 016 与存储层事务原子性映射**

* 迁移与约束对齐：紧接 v1.8.5 的 version: 15（015\_ops\_skills）落地 version: 16（016\_triage\_runs\_and\_executions），沿用 IF NOT EXISTS 幂等建表风格，为 triage\_executions.output\_truncated 显式增加 CHECK (output\_truncated IN (0, 1))，主程序 cmd/server/main.go 启动接流量前同步执行 MarkOrphanedRunningAsFailed 清扫残留 running 孤儿记录。  
* 符号与常量补齐：在 internal/server/store/models.go 补齐 TriageRunIDPrefix（"trg\_"）、TriageExecutionIDPrefix（"tex\_"）与 ServiceTokenCapTriageDelegate（"triage:delegate"，仅加入合法能力白名单，不加入默认创建集合）。  
* Handoff 单事务原子化（审计项 M-03）：在 internal/server/store/sqlite\_triage.go 实现单事务方法 HandoffRun，在单次 WithTx 内原子完成终态校验、复用会话存活复核、现存有效节点过滤、创建会话、绑定节点、写入带结构化元数据（kind: "triage\_handoff"）的 role: system 只读上下文消息及更新 handoff\_session\_id，杜绝并发双建孤儿会话与返回已删除会话。  
* 10 分钟幂等窗口落地（审计项 L-01）：在不改动 Migration 16 结构的前提下，通过 CreateRunWithIdempotencyWindow 在 WithTx 事务内自动清空 status \!= 'running' AND created\_at \< now \- 10m 旧记录的 idempotency\_key \= ''（完整保留审计历史行），10 分钟内及运行态严格防重并对参数冲突返回 409 / IDEMPOTENCY\_CONFLICT。

# **11.2 AI 编排引擎解耦、Rollup 与缓存亲和对齐**

* 单向包依赖与接口抽象：严格锁定 cmd/server & api \-\> triage \-\> ai \-\> skills / store 单向依赖。internal/server/ai 零导入 internal/server/triage，在 subagent\_tool.go 定义 SubagentRunner 抽象接口及 DTO 挂载至 OrchestratorConfig，由 api.NewTriageSubagentRunner(\*triage.Engine) 薄适配器透传父会话主模型覆盖（SubagentLLMOverride）、热 Scope 派发门控与实时进度回调。  
* PromptSnapshotMeta 与轻量轮换口径（审计项 L-02）：PromptSnapshotMeta 完整保留既有 RollupCutoffMessageID 字段并扩展 SubagentToolEnabled（json:"subagent\_tool\_enabled,omitempty"）。RotateSessionAffinity 保持轻量原语义（仅递增 affinity\_epoch 并清理熔断器），不重建系统快照；升级前老冻结会话统一在 rollup.go 的 executeRollupWithCutSelector 重建快照时按 SubagentRunner \!= nil 自动激活 SubagentToolEnabled \= true。  
* 标签净化参数化泛化：在 internal/server/ai/skill\_tool.go 与 internal/server/triage/prompts.go 均采用基于原串 UTF-8 字节偏移的参数化安全扫描（SanitizeTagBreakout），统一覆盖 ops\_skill 与 subagent\_report，杜绝 strings.ToLower 字节偏移切片导致的 Unicode 变长折叠 panic 或闭合标签逃逸。  
* 自动标题 Gemini 2.5 Pro 思考预算边界（审计项 L-08）：在 internal/server/ai/wire/types.go 的 ChatRequest 新增显式开关 OmitThinkingConfig bool，geminiBuildThinkingConfig 见此标志首行短路返回 nil（不再回退读取 Provider 级 thinking\_level / thinking\_budget）；title.go 在 Gemini 2.5 Pro 且 maxTokens \<= 128 时置 OmitThinkingConfig \= true，经真实 geminiBuildRequest 6 组组合探针验证序列化 JSON 完全不含 thinkingConfig。

# **11.3 无头 L1 排障内核并发屏障、撤销闭环与异常防护**

* 可撤销派发屏障（审计项 H-01）：triage.Engine 引入 DispatchGate、beginDispatch 活跃入队计数及 CancelBySessionNode。Web 子代理经 Orchestrator.makeSubagentDispatchGate 持会话 scopeMu.RLock() 跨越实时成员复核与 hub.DispatchCommand 入队；外部路径在 beginDispatch 的 in-flight 屏障内二次复核 Token/Scope 并阻断已立围栏的新派发；sessions.go 单删与全量替换移出节点后级联调用 CancelBySessionNode。  
* 同步取消写出确认与旁路封堵（审计项 H-02）：  
  * internal/server/hub 引入 wsOutbound{env, written} 与 Hub.CancelCommandAndWait（上限 2s 有界等待，严格在释放 h.mu 后等待）：WSS 等待 wsWriteLoop 真实完成 conn.Write 回执（提前断链排空返回 ErrNodeOffline）；Long-Poll 等待响应 Write \+ Flush 完成（无活跃 waiter 或超时返回 ErrCancelUndelivered）；RevokeNode 清空队列前优先将待发 EXEC\_CANCEL 交予活跃 waiter。  
  * nodes.go 的 DELETE /api/v1/nodes/{id} 严格按 FenceNode \-\> 同步 CancelByNodeDetailed \-\> RevokeNode \-\> DB Delete 执行：离线节点正常放行；在线节点取消写出失败且未传 ?force=true 时立即 unfence() 回滚、不调 RevokeNode 也不删库，返回 502（TRIAGE\_CANCEL\_DELIVERY\_FAILED）；显式 ?force=true 强删并在响应返回 delivered\_cancels / undelivered\_cancels / cancel\_warnings。  
  * register.go 的 POST /api/v1/nodes/{id}/revoke 经 BeforeRevokeNode 钩子统一纳入 FenceNode \-\> 同步 CancelByNodeDetailed \-\> UpdateSecretHash \+ RevokeNode 屏障（不阻塞凭据止血，响应明示送达与失败统计）。  
  * service\_tokens.go（FenceToken \-\> DB Revoke \-\> CancelByTokenDetailed）与 sessions.go 均消除静默吞错，显式记录 slog.Warn 并在吊销响应返回 signaled\_triage\_runs / delivered\_cancels / failed\_cancels / cancel\_warnings。  
* 取消窗口占位与 Panic 槽位保护（审计项 M-01 / M-02）：prepareRun 在 limiter.TryAcquire 成功后下一行即安装统一 defer \+ recover() 清理守卫（覆盖 prepareRun 与 OnRunStarted 回调），并在 CreateRunWithIdempotencyWindow 前预生成 runID、登记 activeRuns（含 cancel 与 doneCh）；executeRun 首轮前复核 parentCancelCtx，确保取消窗口内 0 次 LLM 调用、0 次下发且任何前期 panic 后槽位与 activeRuns 均 100% 归零、DB 落态 failed（internal\_panic）。

# **11.4 MCP 能力前置、三表审计单快照与构建脚本对齐**

* MCP 能力前置与错误码统一：internal/server/mcp/tools.go 的 (\*Handler).invokeTool 经 requireToolCapability 在 decodeToolArgs 之前完成前置校验，缺失权限统一返回 mcp.CodeCapabilityForbidden（"CAPABILITY\_FORBIDDEN"），跨 Token 查询/取消与不存在 ID 统一返回 404 / TRIAGE\_NOT\_FOUND。  
* 三表审计一致快照与排序对齐（审计项 L-03）：ExternalExecutions().List 统一为 ORDER BY created\_at DESC, id DESC（消除 1000 条 tie-drain 截断与方向不一致）；sqlite.go 新增 WithReadTx 只读事务，audit.go 在 origin=all 下通过单次 WithReadTx 一致快照归并 command\_executions、external\_executions 与 triage\_executions，确定性按 (created\_at DESC, id DESC) 分页。  
* 单二进制内嵌构建目标（审计项 L-06）：Makefile 保留原 build-server，增补 build-server-embed 目标（CGO\_ENABLED=0 go build \-tags embed\_web），与 Dockerfile 及 web/dist 内嵌产物校验（EMBED\_FILES=3 DISK\_FILES=3 MISMATCH=0）保持一致。

# **11.5 前端防伪造、状态机竞态与移动端触控收口**

* 实际代码路径：工作台对应 web/src/pages/workbench/subagentToolCard.ts、components/SubagentRunCard.tsx、components/TriageHandoffCard.tsx、sessionListFetch.ts 与 useWorkbenchController.ts；状态管理对应 web/src/stores/sseSubagentProgress.ts 与 sseStore.ts；审计页对应 web/src/pages/audit/triageHelpers.ts、TriageRunsTab.tsx、TriageRunDrawer.tsx 与 AuditPage.tsx。  
* 状态机防乱序与过期覆盖（审计项 L-04 / L-07）：  
  * sseSubagentProgress.ts 实现单调防乱序、终态锁定、100 条终态上限淘汰及 accepted 返回值，controller 仅在帧被接受且状态为 running 时置 isRunning；后端与前端均严格强制 subagent.progress 的 tool\_name \=== "spawn\_readonly\_subagent"（拒绝缺失或错误值）。  
  * TriageRunDrawer.tsx 通过 createLatestRequestGuard（序号 \+ AbortController）及 handleCancelRun 后的 currentTriageIdRef \+ isOpenRef 双校验，彻底杜绝快速切换 A-\>B 时的过期响应或取消回调覆写。  
  * 抽出 createSessionListFetchCoordinator（sessionListFetch.ts），确保 SSE resync 的 silent: true 刷新中止旧请求后在 finally 兜底复位 sessionsLoadingList / sessionsLoadingMore，不再卡死翻页或空列表筛选态。  
* 移动端交互底线（审计项 L-05）：SubagentRunCard.tsx 步骤命令行采用独立 overflow-x-auto \+ whitespace-nowrap 横向滚动；SubagentRunCard.tsx 重试按钮与 TriageRunDrawer / TriageHandoffCard 移动端核心按钮均补齐 min-h-\[44px\]。

# **11.6 特批存量单测修复与三轮终审签发留痕**

* M-04 存量单测特批修复：针对 WSL2 Linux 下偶发的 TestLinuxWaitExitFallsBackToReapOnWaitidErrors（ECHILD，非 Phase 2B 引入），经人工特批仅修改单测文件 internal/agent/executor/process\_linux\_test.go（接入 startManagedCmd 纳入 managedPIDs 避免被前序测试 SIGCHLD 回收器抢收），internal/agent/ 全部非测试生产代码相对 v1.8.5 保持零改动。  
* 禁改路径与终审实测基线（HEAD 14ecc2392515534fb8de5bf21eadcae8ddcc8ade）：go.mod、go.sum、internal/protocol/、cmd/agent/、internal/agent/ 非测试代码、internal/guard/l3/、internal/server/ai/prefix\_stability\_test.go 全部零改动；WSL2 Linux ext4 全量 go test \-race \-count=1 ./... 25/25 通过（M-04 定点 \-race \-count=30 零抖动）；前端 npm test 208/208 通过、npm run build 通过；双平台 CGO\_ENABLED=0 静态构建与 web/dist 嵌入一致。三轮终审 14/14 项全部 CLOSED，正式签发 v1.9.0。

