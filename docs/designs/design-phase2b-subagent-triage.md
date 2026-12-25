# **APIS Phase 2B 设计规范：受控 L1 只读 Subagent 与 DSH 委托排障**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.9.0（Phase 2B：受控 L1 只读 Subagent \+ DSH Agent 级委托排障） |
| 前置基线 | APIS v1.8.5（Schema Migration 015\_ops\_skills、internal/server/skills/、internal/server/execbus/、ai/tool\_registry.go 过滤机制、Streamable HTTP MCP 网关） |
| 建议仓库落盘路径 | docs/designs/design-phase2b-subagent-triage.md |
| 更新日期 | 2026-12-25 |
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
   * 老冻结会话（升级前已落库且 `SubagentToolEnabled == false`）维持原冻结工具集不变，防止中途修改 Tool Definitions 击穿上游 KV Cache；当老会话触发 `rollup.go`（`executeRollupWithCutSelector`）重建快照时，自动按当前 `triageEngine != nil` 激活 `SubagentToolEnabled = true`。手动轮换缓存亲和（`RotateSessionAffinity`）保持仅递增 `affinity_epoch` 的轻量原语义，不重建冻结快照也不改变已冻结的工具集。  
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

## 11. 与 v1.8.5 代码基线对齐注记

以下映射与注记基于当前仓库 v1.8.5 真实代码基线逐项核对得出，供 Lane 1～4 实施时直接对齐符号签名与既有行为，**不改变上文任何业务规则与安全语义**。

### 11.1 SQLite Migration 基线与 DDL 对齐（`internal/server/store/migrations.go`）

* **Migration 版本顺延确认**：现网 `schemaMigrations` 最新项为 `version: 15`（`name: "015_ops_skills"`，带 `afterFn: seedBuiltinSkillsTx`），Phase 2B 紧接其后追加 `version: 16`（`name: "016_triage_runs_and_executions"`）。
* **DDL 幂等风格对齐**：`migrations.go` 中既有建表与建索引语句均统一使用 `CREATE TABLE IF NOT EXISTS` 与 `CREATE INDEX IF NOT EXISTS` / `CREATE UNIQUE INDEX IF NOT EXISTS`；`triage_executions.output_truncated` 建议沿用 `external_executions` 的 `CHECK (output_truncated IN (0, 1))` 约束。
* **启动孤儿清扫挂接点**：`cmd/server/main.go` 启动阶段已调用 `st.CommandExecutions().MarkStaleRunningInterrupted(ctx, time.Now().UTC())`，Phase 2B 在紧邻其后调用 `st.Triage().MarkOrphanedRunningAsFailed(ctx, "server_restarted", time.Now().UTC())`。

### 11.2 AI 编排、工具注册、Rollup 与安全标签净化对齐（`internal/server/ai/`）

| 规范提及符号 / 位置 | v1.8.5 真实导出/内部签名与对齐说明 |
| :---- | :---- |
| `PromptSnapshotMeta`（5.1 节、`context.go`） | 现网结构体已包含 `RollupCutoffMessageID string` (`json:"rollup_cutoff_message_id,omitempty"`) 字段；新增 `SubagentToolEnabled bool` (`json:"subagent_tool_enabled,omitempty"`) 时**必须完整保留** `RollupCutoffMessageID`，严禁删漏。 |
| `tool_registry.go` 过滤接口（5.1 节） | 真实导出签名完全吻合：`(*ToolRegistry).DefinitionsFiltered(allow func(name string) bool) []wire.ToolDefinition`、`(*ToolRegistry).NamesFiltered(allow func(name string) bool) []string`、`(*ToolRegistry).LookupFiltered(name string, allow func(name string) bool) (Tool, bool)`。`ToolExecutionOutcome` 现已有未导出 `skillMeta *skillToolMeta`，可按同模式扩展子代理元数据以写入结构化 `tool_calls_json`。 |
| `rollup.go` 与亲和轮换（5.1 节） | 真实切入点为未导出方法 `(*Orchestrator).executeRollupWithCutSelector`（`rollup.go`），该方法重建 `BuildStaticSystemPromptWithSkills` 与 `BuildPromptSnapshotMetaWithSkills` 并回填 `newMeta.RollupCutoffMessageID`，老会话在 Rollup 重建快照时自动激活 `SubagentToolEnabled`。`(*Orchestrator).RotateSessionAffinity(ctx, sessionID, reason)`（`orchestrator.go`）明确保持**仅递增 `affinity_epoch` 的轻量原语义**，不重建 `system_prompt_snapshot` / `prompt_snapshot_meta_json`，也不变更老会话的工具集，确保前缀零漂移。 |
| `skill_tool.go` 安全字节扫描与去重（第 2、3.1、5.1 节） | 安全字节扫描标签净化为包内未导出函数 `sanitizeSkillBodyTagBreakout(body string) string` 与 `matchOpsSkillTagStart(body string, start int) bool`（直接按原串 UTF-8 字节索引扫描，绝不基于 `strings.ToLower` 偏移切片）；活跃窗口与同轮去重为未导出 `(*Orchestrator).isSkillLoadedInActiveWindow(ctx, sessionID, slug, contentSHA256)` 与 `(*activeSessionRun).claimRoundSkill(slug, contentSHA256)`。跨包（`internal/server/triage` 与 `internal/server/ai`）复用 `<ops_skill>` / `<subagent_report>` 隔离净化时，应抽取为按标签名参数化的共享 helper，避免复制分叉。 |
| `ProviderFactory`（3.3 节） | 现网接口名为 `ai.ProviderClientBuilder`（`internal/server/ai/unified.go`，方法 `BuildFromProvider(provider *store.LLMProvider) (wire.LLMClient, error)`），由 `*providers.ClientFactory` 实现并挂载于 `OrchestratorConfig.ProviderFactory`；`triage` 内核复用同一接口契约即可。 |
| `guard.Engine.Evaluate`（3.3 节） | 现网已有抽象接口 `guard.Evaluator`（`*guard.Engine` 实现 `Evaluate(command string) guard.Result`），`triage` 内核配置字段应优先使用 `guard.Evaluator` 接口以方便单测替身注入。 |
| `hub.Hub.DispatchCommand` / `hub.CancelCommand`（第 2、3.3 节） | `*hub.Hub` 真实签名为 `DispatchCommand(ctx context.Context, nodeID string, req protocol.ExecReqPayload, handler hub.TaskHandler) (*hub.TaskHandle, error)` 与 `CancelCommand(ctx context.Context, nodeID, taskID string) error`；建议沿用 `ai.CommandDispatcher` / `execbus.CommandDispatcher` + `NewHubDispatcher(*hub.Hub)` 适配模式，不侵入 `internal/server/hub`。 |
| `ai.TruncateConfig`（3.2 节） | 现网双路裁剪函数为 `ai.SanitizeAndTruncate(raw string, cfg ai.TruncateConfig) ai.OutputPair`、`ai.TruncateUTF8(s string, maxBytes int) (string, bool)` 与 `ai.StripANSI(s string) string`。注意 `TruncateConfig.MaxAuditBytes` 默认值为 `protocol.DefaultMaxOutputBytes`（1 MiB），`triage_executions` 落库需显式将 `MaxAuditBytes` 设为 `64 * 1024`。 |
| `activeSessionRun` 与 SSE `subagent.progress`（5.1 节） | `activeSessionRun`、`scopeMembershipMu`、`scopeLocks` 均为 `ai` 包内未导出字段；取消入口已存在 `(*Orchestrator).AbortSession(ctx, sessionID)` 与 `(*Orchestrator).CancelTask(ctx, sessionID, taskID)`（对应既有路由 `POST /api/v1/sessions/{id}/abort` 与 `POST /api/v1/sessions/{id}/tasks/{taskId}/cancel`）。在 `internal/server/ai/types.go` 新增 `EventSubagentProgress EventType = "subagent.progress"` 后，经由现有 `(*api.SSEBroker).PublishAIEvent(ev ai.Event)` 即可直接以 `event: subagent.progress` 按 `session_id` 推送（与现网 `external_approval.changed` 点分命名一致）。 |

### 11.3 Service Token 能力模型与 MCP 网关对齐（`internal/server/store/models.go`、`internal/server/mcp/`）

* **`internal/server/store/models.go`**：
  * 真实导出校验函数：`func IsValidServiceTokenCapability(cap string) bool`，现有 5 个能力常量为 `ServiceTokenCapNodesRead`、`ServiceTokenCapExecPropose`、`ServiceTokenCapAuditRead`、`ServiceTokenCapHistorySearch`、`ServiceTokenCapSkillsRead`。Phase 2B 顺延追加 `ServiceTokenCapTriageDelegate = "triage:delegate"`。
  * 既有资源 ID 前缀常量为 `ServiceTokenIDPrefix = "st_"`、`ExternalExecutionIDPrefix = "ext_"`、`SkillIDPrefix = "skill_"`；Phase 2B 同风格补充 `TriageRunIDPrefix = "trg_"` 与 `TriageExecutionIDPrefix = "tex_"`。
* **`internal/server/mcp/tools.go` & `service.go` & `protocol.go`**：
  * 能力校验前置已实现在 `(*Handler).invokeTool` 中（位于 `decodeToolArgs` 之前），分发层实际辅助函数名为包内未导出 `requireToolCapability(tok *store.ServiceToken, toolName string) error`（单能力场景委托给 `service.go` 中的未导出 `requireTokenCapability(tok *store.ServiceToken, capName string) error`，多能力 `OR` 场景如 `apis_get_exec_status` / `apis_get_triage_status` 在 `requireToolCapability` 内直接判定并返回 `mcp.CodeCapabilityForbidden`）。
  * 现网导出错误码常量：`mcp.CodeCapabilityForbidden = "CAPABILITY_FORBIDDEN"`、`mcp.CodeIdempotencyConflict = "IDEMPOTENCY_CONFLICT"`、`mcp.CodeScopeForbidden = "SCOPE_FORBIDDEN"`、`mcp.CodeNotFound = "NOT_FOUND"`、`mcp.CodeSkillNotFound = "SKILL_NOT_FOUND"`、`mcp.CodeInvalidRequest = "INVALID_REQUEST"`、`mcp.CodeServiceUnavailable = "SERVICE_UNAVAILABLE"`。Phase 2B 同风格补充 `CodeTriageNotFound = "TRIAGE_NOT_FOUND"`、`CodeConcurrencyLimitExceeded = "CONCURRENCY_LIMIT_EXCEEDED"` 等常量。
  * `triage_url` 构造复用 `mcp.ServiceConfig.ApprovalBaseURL`（由 `api.(*Server).deriveExternalBaseURL` 注入，参见 `(*Service).BuildApprovalURL`），严禁拼接任意请求 `Host` 头。
* **联动取消挂接点**：
  * `ServiceTokens().Revoke` 在 `internal/server/api/service_tokens.go:handleRevokeServiceToken` 中调用，可在此联动取消该 Token 关联的在途 `triage_runs`。
  * `Nodes().Delete` 在 `internal/server/api/nodes.go:handleDeleteNode` 中经 `orchestrator.MutateGlobalNodeDeleteScope` 屏障执行，可在此联动取消涉及该节点的在途 `triage` 命令。

### 11.4 统一审计归并与路由域隔离对齐（`internal/server/api/`）

* **`internal/server/api/audit.go`**：
  * 导出类型为 `AuditListResponse`；路由处理器 `handleListAudit`、`handleGetAudit` 及来源常量 `auditOriginAll`、`auditOriginWeb`、`auditOriginExternal` 均为包内未导出符号（Phase 2B 追加 `auditOriginTriage = "triage"`）。
  * 现网归并顺序为 `CreatedAt.UTC().UnixMilli()` 降序、`ID` 降序 tie-break，且 `listExternalExecutionsForAudit` 已实现针对边界毫秒的 tie-drain（`maxAuditTieDrainRows = 1000`）。接入第三路 `triage_executions` 时，应确保 `ListExecutionsForAudit` 直接按 `created_at DESC, id DESC` 排序或复刻同等边界毫秒 tie-drain 逻辑，防止跨页重复或漏行。
  * `handleGetAudit` 现网通过 `strings.HasPrefix(id, store.ExternalExecutionIDPrefix)` 优先路由至 `ExternalExecutions().GetByID`；Phase 2B 同理按 `store.TriageExecutionIDPrefix`（`"tex_"`）优先路由至 `Triage().GetExecutionByID` 并保留回退查询。
* **`CommandExecutionResponse` 所在文件**：该导出结构体实际定义于 **`internal/server/api/sessions.go`**（而非 `audit.go`），已包含 `OriginKind`、`ActorLabel`、`ToolName`、`ApprovalMode` 字段，Phase 2B 只需向后兼容追加 `TriageRunID string` (`json:"triage_run_id,omitempty"`)。
* **路由域物理隔离复核**：`internal/server/api/auth_service_token.go` 中 `isExternalAgentAPIPath` 严格仅将 `/api/v1/mcp`、`/api/v1/mcp/*` 与 `/api/v1/external/*` 划入 External Agent 域，其余 `/api/v1/*` 均属 Web 管理域。因此新增 `/api/v1/triages*` 天然拒绝 `apis_st_`（返回 403），新增 `/api/v1/external/triages*` 天然拒绝 Web Cookie/JWT。

### 11.5 前端文件位置对齐（`web/src/`）

* 工作台工具卡片纯逻辑归一化模块遵循 v1.8.5 既有约定放置于 **`web/src/pages/workbench/subagentToolCard.ts`**（与现有 `web/src/pages/workbench/skillToolCard.ts` 同级，保持零 Vite `@/` 运行时导入以兼容 `node --test`），React 组件放置于 **`web/src/pages/workbench/components/SubagentRunCard.tsx`**（与 `SkillLoadCard.tsx` 同级）。
* 既有复用组件/Store 实际路径：`web/src/components/SafeMarkdown.tsx`、`web/src/pages/audit/ExecutionSnapshotDrawer.tsx`、`web/src/pages/settings/ServiceTokensSection.tsx`、`web/src/stores/sseStore.ts`。

### 11.6 安全审计整改修订记录（Phase 2B v1.9.0 审计闭环）

针对合并审计报告（基线 `HEAD = b0b0385`）中识别的全部阻断项与低危项，统一落实以下工程修订并固化自动化回归测试：

1. **H-01 + H-02（可撤销派发屏障与节点/Token 删除围栏）**：在 `internal/server/triage` 引入 `DispatchGate`、`FenceNode`、`FenceToken` 与 `CancelBySessionNode`，Web 子代理沿用 `scopeMu.RLock()` R-09 屏障包裹最终成员复核与 `hub.DispatchCommand` 入队；删除节点严格按 `FenceNode -> CancelByNode -> RevokeNode -> DB Delete`（失败回退 `unfence()`）顺序执行，吊销 Token 严格按 `FenceToken -> DB Revoke -> CancelByToken` 顺序执行，移除会话节点后立即级联 `CancelBySessionNode`，并区分记录实际送达 `EXEC_CANCEL` 数量与失败错误。
2. **M-01 + M-02（先占位后建库与统一槽位清理守卫）**：`prepareRun` 在 `TryAcquire` 成功后立即安装带 `recover()` 与 `handedOff` 的统一清理 `defer`，并在 `CreateRun` 前预登记 `activeRuns`（含 `cancel` 与 `doneCh`），彻底消除 `CreateRun` 取消竞态及回调 panic 槽位泄漏。
3. **M-03 + L-01 + L-03（存储与审计事务收口，零新增 Migration）**：`HandoffRun` 收口为单次 `WithTx` 写事务防并发双建与复用已删会话；利用既有 `idx_triage_runs_idempotency` 的 `WHERE idempotency_key != ''` 实现 10 分钟幂等窗口（超时终态旧记录清空 `idempotency_key` 且保留完整审计行）；`ExternalExecutions().List` 排序统一为 `ORDER BY created_at DESC, id DESC`，三表 `origin=all` 审计归并在单次 `WithReadTx` 只读快照中执行。
4. **M-04（人工特批单测修复留痕）**：仅修改存量测试文件 `internal/agent/executor/process_linux_test.go`（零修改 `internal/agent/` 任何生产代码），在 `TestLinuxWaitExitFallsBackToReapOnWaitidErrors` 中改用 `startManagedCmd` + `setReaperRegistration` 纳入 `managedPIDs`，消除前序测试 SIGCHLD 孤儿回收器抢收导致的偶发 `ECHILD`。
5. **L-02 + L-06 + L-08**：本文档 §5.1 与 §11.2 统一 `RotateSessionAffinity` 轻量原语义口径；`Makefile` 增补 `build-server-embed` 目标；`internal/server/ai/title.go` 在 `maxTokens <= 128` 时省略 Gemini 2.5 Pro 显式 `thinkingBudget`（不再生成低于官方下限 128 的值）。
6. **L-04 + L-05 + L-07（前端状态机与移动端规范）**：`sseSubagentProgress` 增加终态条目上限淘汰（100 条）与接受判定输出，`useWorkbenchController` 严格校验 `session_id`、`tool_name` 与 reducer 接受结果后再更新 `isRunning`；`TriageRunDrawer` 为 `loadDetail` 增加序号与 `AbortController` 竞态守卫；`fetchSessionsPage` 在 `finally` 匹配当前序号时兜底复位 `sessionsLoadingList`/`sessionsLoadingMore`；补齐移动端 `<768px` 长命令横向滚动与 `>= 44px` 触控热区。

#### 二轮复审收口修订（H-02 / L-08 / L-04 / L-05）

针对二轮红队复审报告（`docs/audits/phase2b-v1.9.0/security-audit-phase2b-v1.9.0_2.md`）中仅剩的 1 项 High 阻断项（H-02）与 3 项 Low 残留项（L-08、L-04、L-05），完成以下精准微补丁收口并固化端到端自动化回归：

1. **H-02 彻底闭合（同步写出确认 + 禁止静默吞错 + 封堵 `/nodes/{id}/revoke` 旁路）**：
   * **Hub 层同步写出确认**（`internal/server/hub/ws.go`、`dispatch.go`、`hub.go`、`longpoll.go`、`types.go`）：`wsSession` 出站消息队列升级为 `wsOutbound{env, written}`，`wsWriteLoop` 在 `conn.Write` 完成后立即回传写结果，`wsSession.close()` 提前终止时排空队列返回 `ErrNodeOffline`；新增 `Hub.CancelCommandAndWait(ctx, nodeID, taskID)`（`CancelCommand` 保持兼容签名并委托其实现），严格在 `h.mu` 外执行上限 2s 有界等待。WSS 模式等待真实 `conn.Write` 完成，Long-Poll 模式在 `RevokeNode` 清空 `pollQueue` 前优先向活跃 `pollWaiters` 投递待发 `EXEC_CANCEL`，无活跃 waiter 或超时返回 `ErrCancelUndelivered`。
   * **API 诚实错误处理与差异化响应**（`nodes.go`、`service_tokens.go`、`sessions.go`）：`DELETE /api/v1/nodes/{id}` 不再静默吞错——离线节点（`hub.ErrNodeOffline`）正常放行删除；在线节点取消写出失败且未传 `?force=true` 时立即 `unfence()` 回滚，绝不调用 `RevokeNode` 或删除 DB，返回 `502 Bad Gateway`（`TRIAGE_CANCEL_DELIVERY_FAILED`）；显式传入 `?force=true` 时允许强删并返回 `cancel_warnings` 与 `undelivered_cancels`。`POST /api/v1/settings/service-tokens/{id}/revoke` 保持凭据止血必成功，同时诚实返回 `signaled_triage_runs`（兼容 `canceled_triage_runs`）、`delivered_cancels`、`failed_cancels` 与 `cancel_warnings` 并记录 `slog.Warn`。`handleRemoveSessionNode` / `handleReplaceSessionNodes` 保留作用域移除必成功语义并记录结构化 `slog.Warn`。
   * **封堵 `POST /api/v1/nodes/{id}/revoke` 旁路**（`register.go`、`server.go`）：`RegistrationService` 新增可选前置钩子 `BeforeRevokeNode`（由 `api/server.go` 接线至 `triageEngine.FenceNode` + 同步 `CancelByNodeDetailed`），确保在 `hub.RevokeNode` 切断连接前完成真实 `EXEC_CANCEL` 写出，同时不阻塞凭据吊销止血，并在响应中明示取消送达/未送达统计。
   * **真实 Hub/WSS 回归测试**（`internal/server/hub/cancel_sync_test.go`、`internal/server/api/security_audit_phase2b_r2_test.go`）：覆盖真实 `hub.Hub` + WSS 连接下 `DELETE` 与 `revoke` 均先收到 `EXEC_CANCEL` 后断链、Long-Poll 活跃/无 waiter 分支、以及注入取消失败下的 `502` 回滚、`?force=true`、离线节点放行与 Token 吊销统计。
2. **L-08 彻底闭合（阻断 Gemini Provider 级 `thinkingConfig` 回退）**：在 `wire.ChatRequest` 新增 `OmitThinkingConfig bool`；`geminiBuildThinkingConfig` 入口检测到 `req.OmitThinkingConfig == true` 直接返回 `nil`，阻断回退至 Provider 级 `cfg.ThinkingLevel` / `cfg.ThinkingBudget`；`resolveAutoTitleRequestParams` 在 Gemini 2.5 Pro 且 `maxTokens <= 128` 时设置 `OmitThinkingConfig: true`；并在 `gemini_generate_test.go` 与 `title_test.go` 补充真实序列化 JSON 回归测试。
3. **L-04 + L-05 彻底闭合（前端竞态与移动端热区）**：`TriageRunDrawer.tsx` 引入 `currentTriageIdRef` 与 `isOpenRef` 守卫 `handleCancelRun` 异步回调，杜绝取消 A 后切到 B 触发旧 `loadDetail(A)` 覆盖；后端 `ai.Event.MarshalJSON` 与 `api/sse.go` 保证 `subagent.progress` 恒定输出 `tool_name: "spawn_readonly_subagent"`，前端 `useWorkbenchController.ts` 与 `sseSubagentProgress.ts` 严格校验 `tool_name === "spawn_readonly_subagent"` 并更新单测；`SubagentRunCard.tsx` 重试按钮补齐 `inline-flex min-h-[44px] items-center sm:min-h-0`。


