# APIS Token 消耗统计与账本系统设计规格书（Design Doc）

- **文档路径**：`docs/designs/design-token-usage-ledger.md`
- **文档状态**：已完成实现与五泳道回归验证（Ready for Release）
- **代码基线**：`v1.12.0`（commit `0484b548`，Migration `019_log_attachments`）
- **目标版本**：`v1.13.0`（Phase 1 MVP：统一账本 + Diagnostics 联动 + 审计用量看板）
- **关联文档**：
  - `docs/designs/design-llm-providers.md`（多协议 Wire 驱动与 `ClientFactory`）
  - `docs/designs/design-session-cache-affinity.md`（KV-Cache 前缀亲和、Rollup 与 Cache Warming）
  - `docs/designs/design-phase3b-fork-diagnostics.md`（Session Fork 谱系与 `SessionDiagnosticsDrawer`）
  - `docs/designs/design-phase3a-notify-cron.md`（Cron 巡检调度与 `executeOrderedShutdown` H-03 关停不变量）

---

## 1. 背景、目标与非目标

### 1.1 现状痛点与架构缺口

APIS 当前已在多处局部记录 Token 信息，但缺乏统一的持久化账本，导致以下结构性盲区：

* **统计口径碎片化**：`sessions.cache_stats_json`（`store.SessionCacheStats`）仅记录主对话、Rollup、Warmer 的部分累加值，不含 `reasoning_tokens`，且未涵盖自动标题生成（`title.go`）；`triage_runs` 仅存 `prompt_tokens` / `completion_tokens` / `cached_tokens`，缺失 `cache_write_tokens`、`reasoning_tokens` 与 Provider 维度。
* **隐形后台消耗无全局视图**：`cron` 定时巡检、`triage` 并发子代理、`warmer` 审批等待期预热、`rollup` 上下文压缩均在后台触发 LLM 请求，运维人员无法按时间窗、模型或业务来源核查实际消耗分布。
* **生命周期耦合失真**：会话被删除后 `cache_stats_json` 随之消失；会话 Fork 后缺乏严格的“本分支直接消耗”与“父分支历史消耗”边界隔离，易引发重复计数错觉。
* **缓存优化 ROI 不可量化**：虽然 5 套 Wire 驱动已统一解析 `CacheReadTokens` 与 `CacheWriteTokens`，但缺少全局缓存命中率趋势与分业务来源的缓存效率对比。

### 1.2 核心目标（Phase 1）

* **单一事实来源（SSOT）**：建立独立的只追加（Append-Only）事件账本表 `llm_usage_events` 与按日物化汇总表 `llm_usage_daily`（Migration `020`），会话删除或 Fork 绝不影响全局账本精度。
* **统一收口零漏记**：在 `providers.ClientFactory.BuildFromProvider` 出口统一包裹记账装饰器，覆盖全部 6 类业务调用点（主对话、Rollup、Title、Warmer、Triage、Cron），业务层仅通过 `context.Context` 注入归因标签。
* **跨协议正交归一化**：统一 OpenAI Chat、OpenAI Responses、Anthropic Messages、Gemini Generate、Ollama Chat 五协议的 Usage 语义，强制执行防双算代数不变量。
* **无阻塞高可靠**：采用有界异步批写引擎，适配 `SQLiteStore`（`MaxOpenConns(1)` + WAL）单写连接特性，记账故障绝不中断排障主流程，并在进程退出时遵循 H-03 顺序完成优雅刷盘。
* **无缝融入既有交互**：遵循 APIS 严格四模块导航架构（`navConfig.ts`），在 `SessionDiagnosticsDrawer` 中深化单会话用量拆解，并在 `AuditPage` 新增 `Token 用量` Tab 承载全局看板。

### 1.3 明确非目标（Non-Goals）

* **不内置厂商法币价格表与强财务计费**：不维护实时变动的模型单价库，不对 Codex OAuth 订阅、本地 Ollama、错峰阶梯价或中转站强行输出“假精确账单”。（用户自定义参考单价估算归入 Phase 2）
* **首期不做硬熔断式配额网关**：严禁因 Token 预算超限拦截线上紧急交互式排障。（软阈值告警通知归入 Phase 2，复用 `internal/server/notify`）
* **不记录任何 Prompt / 响应内容**：账本表严禁落盘消息正文、工具参数、命令输出或报错堆栈，避免扩大敏感信息暴露面。

---

## 2. 整体架构与六条核心不变量

### 2.1 端到端数据流

```text
┌────────────────────────────────────────────────────────────────────────────┐
│ 业务调用层（仅通过 context.Context 注入 UsageAttribution，零存储耦合）          │
│  orchestrator.go (chat)     rollup.go (rollup)       title.go (title)      │
│  warmer.go (warmer)         triage/engine.go (triage_subagent / external / │
│                             cron)                    settings.go (test)    │
└────────────────────────────────────┬───────────────────────────────────────┘
                                     │ ctx = usage.WithAttribution(ctx, attr)
                                     ▼
┌────────────────────────────────────────────────────────────────────────────┐
│ 统一收口层：providers.ClientFactory.BuildFromProvider()                     │
│  返回 usage.NewRecordingClient(innerClient, providerMeta, recorder)         │
│  ├─ 拦截 onEvent：捕获流中最后一次 StreamEventUsage（应对中断/取消）          │
│  ├─ 计时 latency_ms + 判定 outcome (completed / cancelled / error)          │
│  ├─ 执行 NormalizeUsage() 强制正交归一化 + 判定 exact / partial / unavailable│
│  └─ 非阻塞 Enqueue(UsageEvent) -> AsyncUsageRecorder                       │
└────────────────────────────────────┬───────────────────────────────────────┘
                                     │ chan (bounded=1024, drop-on-full + metric)
                                     ▼
┌────────────────────────────────────────────────────────────────────────────┐
│ 异步批写引擎：internal/server/ai/usage.AsyncRecorder                        │
│  - 聚合批次（maxBatch=32 或 flushInterval=500ms）                           │
│  - 单一短事务：BATCH INSERT llm_usage_events + UPSERT llm_usage_daily       │
│  - 优雅关停：纳入 executeOrderedShutdown（Cron 之后、StoreClose 之前刷盘）    │
│  - 每日定时 GC：清理超期明细事件（默认 90 天），永久保留 llm_usage_daily      │
└───────────────────────────────┬────────────────────────────────────────────┘
                                │
                 ┌──────────────┴──────────────┐
                 ▼                             ▼
┌─────────────────────────────────┐  ┌───────────────────────────────────────┐
│ GET /api/v1/sessions/{id}/      │  │ GET /api/v1/usage/summary             │
│     diagnostics                 │  │ GET /api/v1/usage/events              │
│  -> SessionDiagnosticsDrawer    │  │  -> AuditPage (?tab=token_usage)      │
│  (本分支消耗 vs Subagent 消耗)    │  │  (热/冷表智能路由 + 多维下钻)           │
└─────────────────────────────────┘  └───────────────────────────────────────┘
```

### 2.2 六条核心架构不变量

1. **Append-Only 独立账本不变量（Fork 与删除免疫）**：`llm_usage_events` 与 `llm_usage_daily` 仅记录真实发生的上游 LLM HTTP 请求往返。`session_id` / `provider_id` / `triage_run_id` / `cron_job_id` 均为**逻辑关联列（不建 `ON DELETE CASCADE`）**；Session Fork 绝不复制历史事件，删除 Session 或 Provider 绝不扣减或级联抹除历史统计。
2. **正交归一化防双算不变量**：入库前强制满足：
   $$\text{TotalInput} = \text{UncachedInput} + \text{CacheRead} + \text{CacheWrite}$$
   $$0 \le \text{Reasoning} \le \text{Output}$$
   $$\text{TotalTokens} = \text{TotalInput} + \text{Output}$$
   严禁将 `Reasoning` 与 `Output` 相加，也严禁直接信任上游可能漂移的 `total_tokens`。
3. **单点强制收口不变量**：除未保存草稿测试（`BuildFromDraft`）外，所有生产 LLM 调用必须经由 `ClientFactory.BuildFromProvider` 返回的受包裹客户端执行；业务代码中禁止直接调用 `store.TokenUsage().RecordBatch(...)`。
4. **热路径零阻塞不变量**：记账绝不阻塞 SSE 输出、绝不因写盘失败返回给用户报错。队列满时丢弃新事件、累加原子计数器 `dropped_events` 并按限频输出 `slog.Warn`；进程退出时必须在 `CronShutdown` 完成后、`StoreClose` 之前执行 `UsageRecorder.Shutdown(ctx)`，延续 `cmd/server/main.go` 的 H-03 关停不变量。
5. **诚实覆盖率不变量**：严禁将字符数估算值混入精确账本列。上游未返回 Usage 或流式中断未拿到终帧时，明确标记 `usage_status = 'unavailable'` 或 `'partial'`，所有数值列归零或记末帧值，并在 UI 显式呈现统计覆盖率。
6. **零信任隐私与 PG 前向兼容不变量**：账本仅存 ID、枚举、时间戳与整数指标；DDL 仅使用标准 SQL 兼容类型与索引，并预留 `actor_type` / `actor_id` 列，确保未来多用户 RBAC 与 PostgreSQL 迁移零破坏。

---

## 3. SQLite Migration `020_token_usage_ledger` 与存储层设计

### 3.1 数据库表结构（Migration 020）

新增迁移版本 `20`（`name: "020_token_usage_ledger"`），追加至 `internal/server/store/migrations.go` 末尾，采用纯新增表设计（无需重建旧表、`disableForeignKeys: false`）。

```sql
-- 1. 热明细表：只追加事件账本（默认保留 90 天，由 Retention GC 滚动清理）
CREATE TABLE IF NOT EXISTS llm_usage_events (
    id                    TEXT    PRIMARY KEY,                           -- UUIDv7 / ULID（时间有序）
    created_at            INTEGER NOT NULL,                              -- Unix 毫秒时间戳（UTC）
    usage_date            TEXT    NOT NULL,                              -- 'YYYY-MM-DD'（按服务端 UTC 日期切分，便于对齐日表）

    -- 业务归因维度（逻辑外键，严禁 ON DELETE CASCADE）
    purpose               TEXT    NOT NULL CHECK (purpose IN (
                              'chat', 'rollup', 'title', 'warmer',
                              'triage_subagent', 'triage_external', 'cron',
                              'connection_test', 'unknown'
                          )),
    session_id            TEXT    NOT NULL DEFAULT '',                   -- 主会话 ID（含 subagent 挂载的父会话）
    triage_run_id         TEXT    NOT NULL DEFAULT '',                   -- Triage / Cron 运行 ID
    cron_job_id           TEXT    NOT NULL DEFAULT '',                   -- Cron 定时任务 ID
    actor_type            TEXT    NOT NULL DEFAULT 'system' CHECK (actor_type IN (
                              'user', 'service_token', 'cron', 'system'
                          )),
    actor_id              TEXT    NOT NULL DEFAULT '',                   -- 预留：用户 ID / Service Token ID

    -- 上游模型与协议维度（冗余快照名称，防止 Provider 删除/改名后历史不可读）
    provider_id           TEXT    NOT NULL DEFAULT '',
    provider_name         TEXT    NOT NULL DEFAULT '',
    provider_type         TEXT    NOT NULL DEFAULT '',                   -- openai / anthropic / gemini / deepseek / codex / ...
    wire_api              TEXT    NOT NULL DEFAULT '',                   -- openai_chat / openai_responses / anthropic_messages / ...
    model_id              TEXT    NOT NULL DEFAULT '',                   -- 实际生效或请求的 Model ID

    -- 归一化正交 Token 指标（全非负）
    uncached_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (uncached_input_tokens >= 0),
    cache_read_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens    INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens         INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),      -- 含 reasoning_tokens
    reasoning_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0 AND reasoning_tokens <= output_tokens),
    total_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),       -- = uncached + cache_read + cache_write + output

    -- 质量、执行状态与性能指标
    usage_status          TEXT    NOT NULL CHECK (usage_status IN ('exact', 'partial', 'unavailable')),
    outcome               TEXT    NOT NULL CHECK (outcome IN ('completed', 'cancelled', 'error')),
    stop_reason           TEXT    NOT NULL DEFAULT '',                   -- stop / tool_use / length / aborted / error
    affinity_hit          INTEGER NOT NULL DEFAULT 0 CHECK (affinity_hit IN (0, 1)),  -- cache_read_tokens > 0
    latency_ms            INTEGER NOT NULL DEFAULT 0 CHECK (latency_ms >= 0)
);

-- 热表核心查询索引
CREATE INDEX IF NOT EXISTS idx_llm_usage_events_created_at
    ON llm_usage_events(created_at DESC);

CREATE INDEX IF NOT EXISTS idx_llm_usage_events_session
    ON llm_usage_events(session_id, created_at DESC)
    WHERE session_id != '';

CREATE INDEX IF NOT EXISTS idx_llm_usage_events_triage
    ON llm_usage_events(triage_run_id)
    WHERE triage_run_id != '';

CREATE INDEX IF NOT EXISTS idx_llm_usage_events_cron
    ON llm_usage_events(cron_job_id, created_at DESC)
    WHERE cron_job_id != '';

CREATE INDEX IF NOT EXISTS idx_llm_usage_events_date_dims
    ON llm_usage_events(usage_date, provider_id, model_id, purpose);


-- 2. 冷聚合表：按日物化汇总（永久保留，毫秒级支撑月/年趋势与多维分析）
CREATE TABLE IF NOT EXISTS llm_usage_daily (
    usage_date            TEXT    NOT NULL,                              -- 'YYYY-MM-DD' (UTC)
    provider_id           TEXT    NOT NULL DEFAULT '',
    provider_name         TEXT    NOT NULL DEFAULT '',                   -- 最新快照名，UPSERT 时刷新
    provider_type         TEXT    NOT NULL DEFAULT '',
    model_id              TEXT    NOT NULL DEFAULT '',
    purpose               TEXT    NOT NULL,

    request_count         INTEGER NOT NULL DEFAULT 0 CHECK (request_count >= 0),
    exact_usage_count     INTEGER NOT NULL DEFAULT 0 CHECK (exact_usage_count >= 0),
    partial_usage_count   INTEGER NOT NULL DEFAULT 0 CHECK (partial_usage_count >= 0),
    unavailable_count     INTEGER NOT NULL DEFAULT 0 CHECK (unavailable_count >= 0),
    cache_hit_requests    INTEGER NOT NULL DEFAULT 0 CHECK (cache_hit_requests >= 0),
    error_count           INTEGER NOT NULL DEFAULT 0 CHECK (error_count >= 0),

    uncached_input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (uncached_input_tokens >= 0),
    cache_read_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens    INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens         INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    reasoning_tokens      INTEGER NOT NULL DEFAULT 0 CHECK (reasoning_tokens >= 0),
    total_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),
    total_latency_ms      INTEGER NOT NULL DEFAULT 0 CHECK (total_latency_ms >= 0),

    updated_at            INTEGER NOT NULL,
    PRIMARY KEY (usage_date, provider_id, model_id, purpose)
);

CREATE INDEX IF NOT EXISTS idx_llm_usage_daily_provider
    ON llm_usage_daily(provider_id, usage_date);

CREATE INDEX IF NOT EXISTS idx_llm_usage_daily_purpose
    ON llm_usage_daily(purpose, usage_date);
```

### 3.2 设计考量说明

* **为什么主时间维度采用 UTC 日期 `usage_date`**：SQLite 单机部署且跨时区浏览器访问时，存储层以 UTC `YYYY-MM-DD` 归一化主键可确保跨环境迁移与日表 `UPSERT` 绝对确定；前端查询若按本地 24h / 7d / 30d 展示，在**近 48 小时内**直查热表，**超过 48 小时**自动路由日表 `llm_usage_daily`，兼顾精度与性能。
* **为什么 `llm_usage_daily` 与 `llm_usage_events` 在同一事务中双写**：一次批写事务内完成明细插入 + 日表 `ON CONFLICT DO UPDATE` 累加，避免异步离线聚合任务宕机导致口径漂移；且 Retention GC 删除超期明细时**绝不动 `llm_usage_daily`**，实现长期历史永久可查。
* **存储体积估算**：单条 `llm_usage_events` 约 280 Bytes（含索引约 450 Bytes）。即便重度使用每天产生 2,000 次 LLM 调用，90 天明细仅约 80 MB，GC 后稳定在恒定水位；`llm_usage_daily` 每年仅数千行（小于 2 MB）。

### 3.3 `Store` 与 Repository 契约扩展

在 `internal/server/store/repository.go` 的 `Store` 接口新增 `TokenUsage() TokenUsageRepository`，并在 `internal/server/store/sqlite_token_usage.go` 实现：

```go
type TokenUsageRepository interface {
    // RecordBatch 在单个事务内批量插入 llm_usage_events 并同步 UPSERT llm_usage_daily。
    RecordBatch(ctx context.Context, events []*LLMUsageEvent) error

    // QuerySummary 返回指定时间范围与筛选条件下的总览 KPI、趋势序列及按 Provider/Model/Purpose 分组统计。
    // 自动策略：带 session_id/triage_run_id/cron_job_id 过滤或时间跨度 <= 48h 走热表；其余走日聚合表。
    QuerySummary(ctx context.Context, filter TokenUsageSummaryFilter) (*TokenUsageSummary, error)

    // ListEvents 分页查询明细事件流水（按 created_at DESC 排序，硬上限 limit <= 100）。
    ListEvents(ctx context.Context, filter TokenUsageEventFilter) (*TokenUsageEventPage, error)

    // GetSessionBreakdown 专供 Session Diagnostics 抽屉使用：聚合指定 session_id 的分来源、分模型统计与覆盖率。
    GetSessionBreakdown(ctx context.Context, sessionID string) (*SessionTokenUsageBreakdown, error)

    // PurgeEventsBefore 删除早于 cutoffUnixMS 的明细记录（分批限流删除，避免长事务阻塞主写入），返回删除行数。
    PurgeEventsBefore(ctx context.Context, cutoffUnixMS int64, batchLimit int) (int64, error)
}
```

---

## 4. 统一记账中间件架构

### 4.1 包划分与依赖方向

新建纯内聚包 `internal/server/ai/usage`（零循环依赖）：
* `attribution.go`：`UsagePurpose`、`ActorType`、`UsageAttribution` 及 `Context` 读写函数。
* `normalize.go`：`NormalizeUsage()` 与正交校验函数。
* `client.go`：`RecordingClient`（实现 `wire.LLMClient` 接口）。
* `recorder.go`：`AsyncRecorder`（异步批写 + Retention GC + 优雅关停 + 丢弃指标）。

### 4.2 Context 归因契约

```go
type Purpose string

const (
    PurposeChat           Purpose = "chat"
    PurposeRollup         Purpose = "rollup"
    PurposeTitle          Purpose = "title"
    PurposeWarmer         Purpose = "warmer"
    PurposeTriageSubagent Purpose = "triage_subagent"
    PurposeTriageExternal Purpose = "triage_external"
    PurposeCron           Purpose = "cron"
    PurposeConnectionTest Purpose = "connection_test"
    PurposeUnknown        Purpose = "unknown"
)

type Attribution struct {
    Purpose     Purpose
    SessionID   string
    TriageRunID string
    CronJobID   string
    ActorType   store.UsageActorType // "user" | "service_token" | "cron" | "system"
    ActorID     string
}

func WithAttribution(ctx context.Context, attr Attribution) context.Context
func AttributionFromContext(ctx context.Context) Attribution // 缺失时默认 PurposeUnknown + ActorSystem
```

### 4.3 `ClientFactory` 单点包裹机制

在 `internal/server/ai/providers/factory.go` 新增 `FactoryOption`：

```go
func WithUsageRecorder(rec usage.EventSink) FactoryOption
```

在 `ClientFactory.BuildFromProvider(provider *store.LLMProvider)` 返回最终 `wire.LLMClient`（无论是 `driverLLMClient` 还是 `codexLLMClient`）之前：
* 若 `f.usageRecorder != nil`，统一包裹一层 `usage.NewRecordingClient(client, meta, f.usageRecorder)`，其中 `meta` 携带不可变快照 `{ProviderID, ProviderName, ProviderType, WireAPI, DefaultModelID}`。
* **特别注意 `codexLLMClient` 的 401 重试语义**：装饰器包裹在 `codexLLMClient` **外层**，因此单次 401 token 刷新重试对业务表现为一次请求，不会产生无效的 401 幽灵账单；若重试后成功则按最终有效响应计一次。
* **`TestConnection` 处理**：MVP 阶段跳过 `BuildFromDraft` 未保存草稿测试；已保存 Provider 的 `TestConnection` 可按需记为 `connection_test` 或排除在主看板默认视图外。

### 4.4 全量调用点归因注入清单

核查当前代码库全部非测试 `StreamChat` 调用点，共需注入以下 **6 处**：

| 调用位置 | 归因 `Purpose` | 关联 ID 注入 | `ActorType` | 备注 |
| :--- | :--- | :--- | :--- | :--- |
| `internal/server/ai/orchestrator.go:3730` | `chat` | `SessionID` | `user` | 交互式排障主回合（含多轮工具调用每一步独立入账） |
| `internal/server/ai/rollup.go:1047` | `rollup` | `SessionID` | `system` | 上下文滚动压缩摘要请求 |
| `internal/server/ai/title.go:922` | `title` | `SessionID` | `system` | 异步会话自动标题生成（含失败/重跑） |
| `internal/server/ai/warmer.go:329` | `warmer` | `SessionID` | `system` | 审批等待期 KV-Cache 保活预热请求 |
| `internal/server/triage/engine.go:1655, 1715` | 按 `run.OriginKind` 映射：<br>• `web_subagent` → `triage_subagent`<br>• `cron_triage` → `cron`<br>• `external_mcp_triage` / `external_rest_triage` → `triage_external` | `TriageRunID`；若有父会话则带 `SessionID`；若来自 Cron 则带 `CronJobID` | `user` / `cron` / `service_token`（取 `ServiceTokenID` 写入 `ActorID`） | 同时覆盖 Triage 循环步与最终 Wrap-up 总结步 |
| `internal/server/api/settings.go:1766` | `connection_test` | 无 | `user` | 已保存 Provider 连通性探测（`BuildFromDraft` 不入账） |

### 4.5 流式拦截与异常/中断状态机

`RecordingClient.StreamChat(ctx, req, onEvent)` 执行逻辑如下：

1. 记录起始时间 `start := time.Now()`，声明 `var lastStreamUsage *wire.TokenUsage`。
2. 构造透传回调 `wrappedOnEvent`：每当收到 `ev.Type == wire.StreamEventUsage && ev.Usage != nil` 时深拷贝覆盖 `lastStreamUsage`，随即原样透传给下游 `onEvent`（零额外分配热点、不改变任何事件顺序）。
3. 调用 `resp, err := c.inner.StreamChat(ctx, req, wrappedOnEvent)`。
4. 判定终态：
   * **Usage 来源与 `usage_status`**：
     * `err == nil && resp != nil && resp.Usage != nil` → 采用 `resp.Usage`，`usage_status = "exact"`。
     * `err == nil && (resp == nil || resp.Usage == nil)` 且 `lastStreamUsage != nil` → 采用 `lastStreamUsage`，`usage_status = "exact"`。
     * `err != nil && lastStreamUsage != nil`（例如 Anthropic 在 `message_start` 已返回输入 Usage，但流中途被用户取消或断连）→ 采用 `lastStreamUsage`，`usage_status = "partial"`。
     * 其余情况（无任何 Usage 帧）→ 全零值，`usage_status = "unavailable"`。
   * **执行结果 `outcome`**：
     * `err == nil` → `"completed"`。
     * `errors.Is(err, context.Canceled)` → `"cancelled"`。
     * 其余 `err != nil` → `"error"`。
   * **生效模型 `model_id`**：优先取 `resp.Model`，为空回退 `req.Model`，再为空回退 `meta.DefaultModelID`。
5. 调用 `NormalizeUsage` 后非阻塞投递给 `AsyncRecorder.Enqueue(event)`，原样返回 `resp, err`。

### 4.6 异步批写引擎与 H-03 有序关停

针对 `SQLiteStore` 的单连接池（`MaxOpenConns=1`），`AsyncRecorder` 采用**单消费者协程批写模型**：

* **缓冲与刷盘参数**：
  * `QueueCapacity = 1024`（非阻塞 `select { case ch <- ev: default: dropped.Add(1) }`）。
  * `MaxBatchSize = 32`，`FlushInterval = 500 * time.Millisecond`。
  * 写库超时单批 `5 * time.Second`；失败时记录 `slog.Error` 并递增 `writeErrors` 原子计数，不无限重试以防积压内存。
* **Retention GC**：内置低频定时器（每 24 小时执行一次，并在启动后延迟 10 分钟跑首轮），默认保留 `90` 天明细（可通过环境变量 `APIS_TOKEN_USAGE_RETENTION_DAYS` 配置，范围 `7..365`，设为 `0` 关闭清理），每批 `DELETE` 限 `1000` 行直至清空，防止单次大删除阻塞 WAL 写入。
* **嵌入 `cmd/server/main.go` 关停链（H-03 严格顺序）**：
  新增 `UsageShutdown`（预算 `5 * time.Second`），严格插入在 **`CronShutdown` 之后、`StoreClose` 之前**：
  ```text
  HTTPServer -> CronShutdown -> UsageShutdown (drain & flush) -> NotifyShutdown -> BrokerClose -> StoreClose
  ```
  若 `UsageShutdown` 超时未完成刷盘，返回 `usage.ErrShutdownIncomplete`，触发与 H-03 一致的告警日志并在 `StoreClose` 前保障句柄安全。

---

## 5. 跨协议 Usage 归一化规则与防双算护栏

### 5.1 五大 Wire 协议现状审计与归一化矩阵

| Wire 协议驱动 | 上游原始输入字段 | 上游原始缓存字段 | 上游原始输出与推理字段 | 现有驱动映射行为 | 归一化层补强规则 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `openai_chat.go` | `prompt_tokens`（含缓存） | `prompt_tokens_details.cached_tokens` 或 DeepSeek `prompt_cache_hit_tokens` | `completion_tokens`（含 `reasoning_tokens`）；`completion_tokens_details.reasoning_tokens` | `InputTokens = max(0, prompt - cached)`；`OutputTokens = completion`；`CacheWriteTokens = 0` | 确认流式请求在 `Compat.SupportsUsageInStreaming` 为真时强制携带 `stream_options.include_usage=true`；若中转站回传 `reasoning > output`，钳位 `reasoning = output` |
| `openai_responses.go` | `input_tokens`（含缓存） | `input_tokens_details.cached_tokens` | `output_tokens`（含 `reasoning_tokens`）；`output_tokens_details.reasoning_tokens` | `InputTokens = max(0, input - cached)`；`OutputTokens = output` | 钳位 `reasoning <= output`；无视上游可能不自洽的 `total_tokens`，重新自算 |
| `anthropic_messages.go` | `input_tokens`（**天然不含缓存**） | `cache_read_input_tokens`、`cache_creation_input_tokens` | `output_tokens`（含 extended thinking，无独立推理拆分子段） | `InputTokens = input`；`CacheRead` / `CacheWrite` 分别独立赋值；`ReasoningTokens = 0` | 流中断场景保留 `message_start` 的输入与缓存字段，标 `usage_status = partial` |
| `gemini_generate.go` | `promptTokenCount`（含缓存） | `cachedContentTokenCount`（回退累加 `cacheTokensDetails`） | `candidatesTokenCount`（**不含**思考）+ `thoughtsTokenCount` | 驱动已显式统一为 `OutputTokens = candidates + thoughts`、`ReasoningTokens = thoughts` | 保持统一口径：`output_tokens` 始终包含 `reasoning_tokens`，校验 `reasoning <= output` |
| `ollama_chat.go` | `prompt_eval_count` | 无（0） | `eval_count`（含思考） | `InputTokens = prompt_eval_count`；`OutputTokens = eval_count` | 若响应缺少 `done: true` 帧导致 `usage == nil`，标 `unavailable` |

### 5.2 强制归一化函数（单一校验入口）

```go
type NormalizedUsage struct {
    UncachedInput int
    CacheRead     int
    CacheWrite    int
    Output        int // 始终包含 Reasoning（全协议统一口径）
    Reasoning     int // Output 的子集，恒满足 0 <= Reasoning <= Output
    TotalInput    int // = UncachedInput + CacheRead + CacheWrite
    TotalTokens   int // = TotalInput + Output
    AffinityHit   bool
}

func NormalizeUsage(raw *wire.TokenUsage) NormalizedUsage {
    if raw == nil {
        return NormalizedUsage{}
    }
    clamp0 := func(v int) int {
        if v < 0 {
            return 0
        }
        return v
    }
    uncached := clamp0(raw.InputTokens)
    cacheRead := clamp0(raw.CacheReadTokens)
    cacheWrite := clamp0(raw.CacheWriteTokens)
    output := clamp0(raw.OutputTokens)
    reasoning := clamp0(raw.ReasoningTokens)
    if reasoning > output {
        // 防御畸形第三方兼容中转站：reasoning 是 output 的子集，严禁破坏 CHECK 约束
        reasoning = output
    }
    totalInput := uncached + cacheRead + cacheWrite
    return NormalizedUsage{
        UncachedInput: uncached,
        CacheRead:     cacheRead,
        CacheWrite:    cacheWrite,
        Output:        output,
        Reasoning:     reasoning,
        TotalInput:    totalInput,
        TotalTokens:   totalInput + output,
        AffinityHit:   cacheRead > 0,
    }
}
```

**前后端统一派生公式**：
* $\text{TotalInputTokens} = \text{UncachedInputTokens} + \text{CacheReadTokens} + \text{CacheWriteTokens}$
* $\text{CacheHitRate} = \frac{\text{CacheReadTokens}}{\text{TotalInputTokens}}$（当 $\text{TotalInputTokens} = 0$ 时为 $0$）
* $\text{VisibleOutputTokens} = \text{OutputTokens} - \text{ReasoningTokens}$（仅在 UI 堆叠柱状图展示“可见输出 vs 思考推理”时派生计算，数据库不重复存派生列）

---

## 6. API 契约、Session Diagnostics 联动与前端集成

### 6.1 联动扩展：`GET /api/v1/sessions/{id}/diagnostics`

保留 `SessionDiagnosticsResponse` 全部既有字段（`cache_and_context`、`commands`、`subagents`、`lineage`）100% 向后兼容，新增顶层字段 `token_usage`：

```go
type SessionDiagnosticsTokenUsageDTO struct {
    // 1. 本会话聚合总览（仅含本 session_id 直接关联的事件，Fork 子会话独立从 0 计）
    TotalRequests         int     `json:"total_requests"`
    ExactUsageRequests    int     `json:"exact_usage_requests"`
    PartialUsageRequests  int     `json:"partial_usage_requests"`
    UnavailableRequests   int     `json:"unavailable_requests"`
    UncachedInputTokens   int64   `json:"uncached_input_tokens"`
    CacheReadTokens       int64   `json:"cache_read_tokens"`
    CacheWriteTokens      int64   `json:"cache_write_tokens"`
    TotalInputTokens      int64   `json:"total_input_tokens"`
    OutputTokens          int64   `json:"output_tokens"`
    ReasoningTokens       int64   `json:"reasoning_tokens"`
    TotalTokens           int64   `json:"total_tokens"`
    CacheHitRate          float64 `json:"cache_hit_rate"`

    // 2. 口径隔离：明确拆出“本分支直接交互消耗”与“子代理分诊消耗”
    DirectBranchTokens    int64   `json:"direct_branch_tokens"`   // chat + rollup + warmer + title
    SubagentTokens        int64   `json:"subagent_tokens"`        // triage_subagent

    // 3. 维度下钻
    ByPurpose             []TokenUsageBreakdownItemDTO `json:"by_purpose"`
    ByModel               []TokenUsageBreakdownItemDTO `json:"by_model"`

    // 4. 历史提示（针对升级前老会话无账本事件时的友好降级标识）
    LedgerBacked          bool    `json:"ledger_backed"`
}
```

**与既有 `SessionCacheStats` 的关系说明**：
* `cache_and_context.last_context_tokens` 继续作为“**当前上下文窗口占用**（Context Fill）”展示，并在 UI 明确区分“上下文占用（瞬时）”与“累计 Token 消耗（账本累计）”。
* 针对升级前已存在但尚无 `llm_usage_events` 记录的存量会话，`ledger_backed = false`，前端平滑回退展示 `cache_and_context` 历史缓存数据并提示“账本记录自 v1.13.0 起生效”。
* 若当前会话是 Fork 产物（`lineage.has_parent == true`），UI 在 `Token 消耗` 区块顶部展示轻量提示条：“仅统计当前分支实际产生的上游调用，不含父会话历史消耗”。

### 6.2 新增全局统计与明细 API

所有端点注册在 `internal/server/api/server.go`，复用与 `/api/v1/audit` 相同的 JWT 登录鉴权中间件（不支持未鉴权访问、不支持外部 Service Token 越权读取）：

#### 1) `GET /api/v1/usage/summary`

查询参数：
* `range`：`24h` | `7d` | `30d` | `90d` | `custom`（默认 `7d`）
* `from` / `to`：RFC3339 或 `YYYY-MM-DD`（`range=custom` 时必填，最大跨度硬限制 **366 天**，超限返回 `400`）
* `provider_id`、`model_id`、`purpose`、`session_id`、`cron_job_id`：可选精准过滤

响应示例：

```json
{
  "range": { "from": "2026-12-21T00:00:00Z", "to": "2026-12-28T00:00:00Z", "granularity": "day", "source": "daily_rollup" },
  "totals": {
    "requests": 428,
    "exact_usage_requests": 420,
    "partial_usage_requests": 3,
    "unavailable_requests": 5,
    "error_requests": 4,
    "uncached_input_tokens": 1820400,
    "cache_read_tokens": 6490200,
    "cache_write_tokens": 310500,
    "total_input_tokens": 8621100,
    "output_tokens": 412800,
    "reasoning_tokens": 148200,
    "total_tokens": 9033900,
    "cache_hit_rate": 0.7528,
    "avg_latency_ms": 2340
  },
  "series": [
    {
      "bucket": "2026-12-27",
      "requests": 74,
      "uncached_input_tokens": 240100,
      "cache_read_tokens": 980000,
      "cache_write_tokens": 41000,
      "output_tokens": 62000,
      "reasoning_tokens": 21000,
      "total_tokens": 1323100,
      "cache_hit_rate": 0.7771
    }
  ],
  "by_purpose": [],
  "by_provider_model": [],
  "top_sessions": [],
  "recorder_health": {
    "dropped_events": 0,
    "retention_days": 90
  }
}
```

#### 2) `GET /api/v1/usage/events`

查询参数：
* `from` / `to`、`provider_id`、`model_id`、`purpose`、`session_id`、`triage_run_id`、`cron_job_id`、`usage_status`、`outcome`
* `limit`（默认 `20`，最大 `100`）、`offset`（最大 `10000`）

响应：分页事件列表 + `total` 计数。所有字段仅含数值与 ID/名称快照，零正文数据。

### 6.3 Web 前端集成方案

严格恪守 `web/src/layouts/navConfig.ts` 的四模块导航不变量（`workbench` / `nodes` / `audit` / `settings`）：

1. **审计日志新增 `Token 用量` Tab（`web/src/pages/audit/TokenUsageTab.tsx`）**：
   * 在 `AuditPage.tsx` 的 `AuditTabKey` 中新增 `"token_usage"`（URL 参数 `?tab=token_usage`），与现有“命令执行 / 外部审批 / Triage 分诊 / 定时巡检 / Agent 升级”并列。
   * **视图布局（紧凑实用、拒绝重型 BI）**：
     * 顶部筛选条：时间范围（24h / 7d / 30d / 90d）、Provider 下拉、业务来源下拉、刷新按钮。
     * 4 张核心 KPI 卡片：总 Token（含 Input/Output 占比）、缓存命中率（含 Cache Read 节省量）、请求总数（含精确统计覆盖率徽章，如 `98.1% 精确`）、推理思考 Token 占比。
     * 轻量 SVG/CSS 堆叠趋势图（不引入 ECharts 等重型图表库，保持前端 bundle 轻量）：按日展示 `Cache Read` / `Uncached Input` / `Cache Write` / `Output` 堆叠条形图。
     * 双栏分布表：左栏“按业务来源拆解（Chat / Triage / Cron / Rollup / Warmer / Title）”，右栏“按 Provider & 模型拆解”。
     * 底部可折叠“调用明细流水”表格：支持点击 `SessionID` 跳回工作台，点击 `TriageRunID` 联动打开现有 `TriageRunDrawer`。
2. **会话诊断抽屉升级（`web/src/pages/workbench/components/SessionDiagnosticsDrawer.tsx`）**：
   * 在抽屉内增强 Token 消耗卡片：区分“本分支直接消耗（Chat / Rollup / Warmer / Title）”与“子代理消耗（Subagent）”，补齐 `Reasoning Tokens` 展示与统计覆盖率提示。
   * 提供快捷入口按钮“在审计中查看完整流水 →”，直达 `/audit?tab=token_usage&session_id={id}`。

---

## 7. 安全、隐私与性能审计清单

| 维度 | 风险点 | 本设计防御措施 |
| :--- | :--- | :--- |
| **信息泄露** | 账本误存 Prompt/命令输出/API Key | DDL 无任何文本正文列；`provider_name` 与 `model_id` 仅存非敏感元数据；`settings.go` 测试失败时不把错误消息正文写入账本 |
| **越权访问（AuthZ）** | 未登录或外部 MCP Service Token 读取全局用量 | `/api/v1/usage/*` 强制绑定管理员会话鉴权，拒绝 Service Token 访问；`/api/v1/sessions/{id}/diagnostics` 沿用既有会话鉴权与存在性校验 |
| **DoS / 慢查询** | 恶意构造 10 年跨度或 `limit=100000` 拖垮 SQLite | 服务端硬校验：时间跨度 $\le 366\text{d}$，`limit` 钳位 $[1, 100]$，`offset \le 10000$；长跨度强制走 `llm_usage_daily` 聚合表 |
| **写锁竞争** | 并发 Triage 扇出与主对话同时写 SQLite | `AsyncRecorder` 单协程批写 + 500ms/32条合并短事务 + 队列满非阻塞丢弃，彻底保护主排障链路 |
| **关停丢数 / DB 竞争** | 进程退出时后台协程仍在写已关闭的 SQLite | 严格接入 `executeOrderedShutdown`（`CronShutdown` → `UsageShutdown` → `StoreClose`），延续 H-03 关停不变量 |
| **Fork 双重计数** | Fork 会话复制历史 Token 导致全局翻倍 | 账本事件完全独立于 `messages` 表，Fork 逻辑零触碰 `llm_usage_events`；Diagnostics 明确标注“仅本分支” |

---

## 8. 分泳道实施计划（5-Lane Execution Plan）

### Lane 1：存储层与迁移底座（`internal/server/store`）
* **交付物**：
  * `migrations.go` 新增 Migration `020_token_usage_ledger`（`llm_usage_events` + `llm_usage_daily` 及全部索引）。
  * `models.go` 新增 `LLMUsageEvent`、`UsagePurpose`、`UsageActorType`、`UsageStatus`、`UsageOutcome` 及汇总/分页结构体。
  * `repository.go` 扩展 `Store.TokenUsage()` 与 `TokenUsageRepository` 接口。
  * 新增 `sqlite_token_usage.go` 实现 `RecordBatch`（单事务双写）、`QuerySummary`（热/冷表智能路由）、`ListEvents`、`GetSessionBreakdown`、`PurgeEventsBefore`。
* **单测门禁**：`migration_020_test.go`（空库迁移 + 从 v19 升级 + 幂等性）、`token_usage_test.go`（CHECK 约束拦截负值/越界 reasoning、UPSERT 累加幂等、删除 Session 不丢账本、GC 仅删热表不动日表）。

### Lane 2：跨协议归一化与统一记账中间件（`internal/server/ai/usage` + `providers` + 调用点 + `cmd/server`）
* **交付物**：
  * 新建 `internal/server/ai/usage`（`attribution.go`、`normalize.go`、`client.go`、`recorder.go`）。
  * 核查并补强 `wire/openai_chat.go` 流式 `include_usage` 边界测试（覆盖全部 5 协议归一化黄金用例）。
  * `providers/factory.go` 新增 `WithUsageRecorder`，在 `BuildFromProvider` 统一包裹 `RecordingClient`（外包 `codexLLMClient` 防止 401 重试双记）。
  * 在 `orchestrator.go`、`rollup.go`、`title.go`、`warmer.go`、`triage/engine.go`、`api/settings.go` 注入 `usage.WithAttribution`。
  * `cmd/server/main.go` 装配 `AsyncRecorder`、读取 `APIS_TOKEN_USAGE_RETENTION_DAYS`、接入 `executeOrderedShutdown`（`CronShutdown` 之后、`StoreClose` 之前）并启动 Retention GC。
* **单测门禁**：`usage_test.go`（5 协议正交归一化矩阵、流中断 `partial`、上游缺失 `unavailable`、Codex 401 单次重试不双算、队列满非阻塞降级、`Shutdown` 刷盘完整率 100%，全量通过 `go test -race`）。

### Lane 3：API 契约与 Session Diagnostics 联动（`internal/server/api`）
* **交付物**：
  * 新增 `internal/server/api/usage.go` 实现 `GET /api/v1/usage/summary` 与 `GET /api/v1/usage/events`（参数严格校验 + `recorder_health` 透出）。
  * 扩展 `internal/server/api/session_diagnostics.go` 与 `store/sqlite_session_diagnostics.go`，在 `SessionDiagnosticsResponse` 注入 `token_usage` 区块（老会话 `ledger_backed=false` 平滑兼容）。
  * `api/server.go` 注册路由并绑定鉴权中间件。
* **单测门禁**：`usage_api_test.go`（时间跨度越界 400、limit 钳位、Service Token 401/403 拦截、热表/日表路由一致性、Fork 后父子会话独立 Diagnostics 统计校验）。

### Lane 4：Web 前端看板与 Diagnostics 抽屉升级（`web/src`）
* **交付物**：
  * `web/src/lib/api.ts` 新增 `TokenUsageSummaryDTO`、`TokenUsageEventDTO`、`SessionDiagnosticsTokenUsageDTO` 及请求方法。
  * `web/src/pages/audit/externalApprovalHelpers.ts` 与 `AuditPage.tsx` 扩展 `AuditTabKey` 新增 `token_usage` Tab。
  * 新增 `web/src/pages/audit/TokenUsageTab.tsx` 与 `tokenUsageHelpers.ts`（KPI 卡片、轻量堆叠趋势图、按来源/模型双栏拆解、明细流水与下钻联动）。
  * 升级 `web/src/pages/workbench/components/SessionDiagnosticsDrawer.tsx`：新增本分支 vs 子代理 Token 拆解、Reasoning 占比、覆盖率徽章、Fork 隔离提示及跳转审计流水按钮。
* **单测门禁**：`tokenUsageHelpers.test.ts`（百分比格式化、覆盖率计算、空态/降级态渲染），`pnpm typecheck`、`pnpm test`、`pnpm build` 全量通过。

### Lane 5：集成验证与安全回归（`security_token_usage_test.go` + 放行门禁）
* **回归验证项**：
  1. **Fork 双重计数压测**：父会话执行 3 轮对话 → Fork 子会话执行 1 轮对话 → 验证父 Diagnostics = 3 轮、子 Diagnostics = 1 轮、全局 Summary = 4 轮（零重复、零漏记）。
  2. **并发扇出锁竞态验证**：模拟 8 并发 Triage + 主对话 + Warmer 同时完成，运行 `go test -race ./...` 验证零 `SQLITE_BUSY`、零数据竞争。
  3. **H-03 关停完整性验证**：向 `AsyncRecorder` 瞬时写入 200 条事件后立即触发 `executeOrderedShutdown`，断言 200/200 全部落盘且 `StoreClose` 无竞态错误。
  4. **隐私红线验证**：扫描落盘行确保不存在测试注入的敏感字符串 / Prompt 片段。
  5. **全量构建门禁**：`go vet ./...`、`go test -race ./...`、`CGO_ENABLED=0` 静态二进制交叉编译验证、前端全量单测与生产构建零告警。