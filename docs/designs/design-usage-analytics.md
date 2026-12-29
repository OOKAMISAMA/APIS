# APIS 用量分析（Usage Analytics）详细设计文档

- **文档状态**：Draft（待评审）
- **目标版本**：v1.14.0
- **关联设计**：`design-token-usage-ledger.md`（v1.13.0）、`design-phase3b-fork-diagnostics.md`、`design-headless-kernel-mcp.md`
- **适用范围**：Go Server（SQLite Store / Telemetry Recorder / HTTP API）、Web Frontend（左侧一级导航与双 Tab 分析视图）

---

## 1. 背景与目标

### 1.1 问题陈述
在 v1.13.0 中，APIS 已经建成了跨协议的 Token 账本底座（`llm_usage_events` + `llm_usage_daily`），但前端展示仍作为子 Tab 嵌套在「审计日志」页面内。随着 APIS 工具链扩展至 Shell 执行、日志附件检索（`inspect_log_attachment`）、Ops Skills、Subagent Triage 以及外部 MCP 调用，现有形态暴露出三类问题：
1. **心智混杂**：「审计日志」面向安全合规与事后追责，而「用量分析」面向成本观测与运维自动化治理，两者混排互相干扰。
2. **效能黑盒**：Prompt Prefix 缓存亲和（Cache Affinity）、Guard Auto-Mode 自动放行策略、Ops Skills 复用等核心能力缺乏全局量化反馈。
3. **工具调用缺乏全局统计层**：非 Shell 工具分散在 `tool_registry`、`execbus`、`mcp` 及会话消息负载中，无法在不扫描全量 `messages` 的前提下提供全局聚合视图。

### 1.2 核心目标与范围边界（MVP）
- **In-Scope（首版交付）**：
  1. 左侧一级导航新增 **「用量分析」**（紧邻「审计日志」），彻底迁移原审计页中的 `TokenUsageTab`（审计页不再保留精简卡片，仅保留路由/查询参数静默重定向）。
  2. **Tab 1：Token 与缓存**：全局 Token 消耗、缓存命中率与节省量趋势、按 Provider / Model / Attribution 分布、Top 消耗会话排行及下钻。
  3. **Tab 2：工具与命令**：全量工具调用趋势与分类分布、Guard 决策漏斗（Auto-Mode / 人工审批 / 拒绝 / 超时 / L1·L3 拦截）、基于 L3 AST 归一化的高频命令指纹榜、高频失败/超时榜、热点节点榜及审计下钻。
  4. **统一遥测底座**：新增 Migration 021（`tool_usage_events` + `tool_usage_daily`）与异步非阻塞采集器，复用 H-03 优雅停机 Drain 机制。
- **Out-of-Scope（后续迭代）**：
  - 模型单价配置与法币（USD/CNY）估算费用计算。
  - 自定义拖拽 BI 看板、任意时间跨度全明细 CSV/JSON 导出。
  - 基于预算阈值的自动告警通知（后续结合 `internal/server/notify` 落地）。

---

## 2. 产品与信息架构（IA）设计

### 2.1 导航与路由迁移
- **新增一级路由**：`/usage`（左侧菜单文案：**用量分析**，图标建议使用轻量柱状/趋势线性 SVG）。
- **子视图参数**：`/usage?tab=tokens`（默认）与 `/usage?tab=tools`。
- **旧入口兼容**：当用户访问原审计页的 Token 子页签（如 `/audit?tab=token-usage`）时，前端路由守卫执行静默 `replace` 重定向至 `/usage?tab=tokens`，并尽可能保留原有时间窗参数；原审计页组件中彻底移除 `TokenUsageTab` 及其数据请求。

### 2.2 全局筛选栏（双 Tab 共享）
位于页面顶部，切换 Tab 时保持状态同步：
- **时间窗口**：`24h`（近 24 小时，按小时或近 2 日聚合）、`7d`（默认）、`30d`、`90d`。
- **入口来源（Origin）**：`All` / `Web` / `MCP` / `Cron` / `Triage`。
- **局部附加筛选**：
  - `Token 与缓存` Tab：Provider、Model。
  - `工具与命令` Tab：Node（节点）、Tool Category（工具分类）。

### 2.3 Tab 1：Token 与缓存（Tokens & Cache）

#### 核心 KPI 卡片（4 张）
1. **总 Token 消耗**：总计（Input + Output），副指标展示 Input / Output 拆分。
2. **整体缓存命中率**：计算口径为
   $$\text{Cache Hit Ratio} = \frac{\sum \text{cache\_read\_tokens}}{\sum \text{input\_tokens}} \times 100\%$$
   （当 $\sum \text{input\_tokens} = 0$ 时显示 `—`）。
3. **缓存节省 Input Token**：累计 `cache_read_tokens` 总量，直观反映 Prefix 缓存亲和收益。
4. **LLM 总调用次数**：总请求次数，副指标展示「平均单会话 Token」与「调用错误率」。

#### 图表与榜单
1. **按日 Token 与缓存趋势图**（堆叠柱状图 + 折线叠加）：
   - 柱状堆叠：`Uncached Input`、`Cache Read`、`Cache Creation`、`Output`。
   - 右轴折线：每日 `Cache Hit Ratio (%)`。
2. **归因分布（By Attribution）**：横向条形图展示 `chat` / `triage` / `cron` / `title` / `rollup` / `other` 的 Token 占比与调用次数。
3. **Provider / Model 效能对比表**：列包含 `Provider`、`Model`、`调用次数`、`Total Tokens`、`Cache Read`、`缓存命中率`、`错误数`。
4. **Top 消耗会话排行（Top 20）**：
   - 列：`会话标题`、`来源 Origin`、`调用次数`、`Total Tokens`、`缓存命中率`、`最近活跃时间`。
   - **口径说明**：全局统计严格按实际发生的 `llm_usage_events` 去重聚合，不受会话 Fork 导致的父子共享历史影响，UI 顶部提供 Tooltip 说明。
   - **下钻闭环**：点击会话行可直接跳转至该会话，或直接唤起 `SessionDiagnosticsDrawer`。

### 2.4 Tab 2：工具与命令（Tools & Commands）

#### 核心 KPI 卡片（4 张）
1. **工具总调用次数**：选定窗口内全部工具与命令调用总计。
2. **执行成功率**：
   $$\text{Success Rate} = \frac{\text{status} = \text{ok}}{\text{Total Calls}} \times 100\%$$
3. **Guard 拦截与审批占比**：触发人工审批或被 L1/L3 拦截的调用占全部 Shell 执行的比例，副指标展示 Auto-Mode 自动放行率。
4. **执行与审批耗时**：展示 `Avg / P95 执行耗时 (ms)` 与 `平均审批等待耗时 (s)`。

#### 图表与榜单
1. **按日工具调用趋势与分类分布**：按 `exec`（Shell 命令）、`log_inspect`（日志附件检索）、`skill`（Ops Skills）、`subagent`（子代理分诊）、`mcp`（外部 MCP 工具）堆叠展示。
2. **Guard 决策漏斗（仅针对受 Guard 管控的命令执行）**：
   - 维度：`Auto-Mode 放行` / `人工批准` / `人工拒绝` / `审批超时过期` / `L1·L3 硬拦截`。
3. **高频命令指纹 Top 20**：
   - 展示经 L3 AST 归一化后的 `command_key`（如 `docker logs`、`systemctl status`、`journalctl`、`df`），附带调用次数、成功率、人工审批率与平均耗时。
   - **下钻闭环**：点击任意命令指纹或热点节点，一键携带过滤条件跳转至「审计日志」对应视图。
4. **高频失败/超时榜（Top 10）** & **热点节点榜（Top 10）**：
   - 失败榜按 `(tool_name, command_key, error_code)` 聚合，快速暴露系统性故障或离线节点。
   - 热点节点榜展示节点名称、命令调用量、失败率、平均耗时。

---

## 3. 系统架构与数据流

### 3.1 总体架构图

```text
+-----------------------------------------------------------------------------+
|                              API / Execution Paths                          |
|  +------------------+   +------------------+   +-------------------------+  |
|  | ai/tool_registry |   |  execbus/bus.go  |   |   mcp/service.go        |  |
|  | (log_inspect,    |   |  (Shell Exec,    |   |   (External MCP Tools)  |  |
|  |  skill, subagent)|   |   Guard, Approve)|   |                         |  |
|  +--------+---------+   +--------+---------+   +------------+------------+  |
|           |                      |                          |               |
|           +----------------------+--------------------------+               |
|                                  v                                          |
|                  +-------------------------------+                          |
|                  |  L3 AST Command Fingerprinter | (exec 专用：低基数脱敏)   |
|                  +---------------+---------------+                          |
|                                  v                                          |
|                  +-------------------------------+                          |
|                  |  telemetry.ToolUsageRecorder  | (有界队列 + 批量刷盘      |
|                  |  (Async Non-Blocking + Drain) |  + H-03 优雅停机排空)     |
|                  +---------------+---------------+                          |
+----------------------------------|------------------------------------------+
                                   v (Single Tx Batch Upsert)
+-----------------------------------------------------------------------------+
|                              SQLite (WAL Mode)                              |
|  +---------------------+   +--------------------+   +--------------------+  |
|  | llm_usage_events    |   | tool_usage_events  |   | tool_usage_daily   |  |
|  | llm_usage_daily     |   | (TTL Retention GC) |   | (Long-term Rollup) |  |
|  +----------+----------+   +---------+----------+   +---------+----------+  |
+-------------|------------------------|------------------------|-------------+
              +------------------------+------------------------+
                                       v
                     +-----------------------------------+
                     |   internal/server/api/usage.go    |
                     |   /api/v1/usage/* (Read-Only API) |
                     +-----------------+-----------------+
                                       v
                     +-----------------------------------+
                     |     Web Frontend (/usage)         |
                     |  Tokens & Cache | Tools & Commands|
                     +-----------------------------------+
```

### 3.2 三大采集收敛点（防重复计数约定）
为避免同一调用在编排层与执行层被重复记录，明确采集归属边界：
1. **`internal/server/execbus/bus.go`（Shell 命令唯一采集点）**：
   - 所有经由 Agent 执行或被 Guard 拦截/审批拒绝/超时的 Shell 命令，统一在 `execbus` 状态机进入终态（`completed` / `failed` / `timeout` / `canceled` / `rejected` / `expired` / `blocked`）时上报 1 条 `tool_category = "exec"` 事件。
   - 同步记录 `guard_tier`、`decision`、`exit_code`、`duration_ms` 及 `approval_wait_ms`。
2. **`internal/server/ai/tool_registry.go`（非 Shell 内建工具统一采集点）**：
   - 在 `ToolRegistry` 的统一 `Execute` 包装层拦截非 Shell 工具（`inspect_log_attachment`、`load_skill` / `skill_*`、`subagent_triage` 等），执行完毕后上报 1 条事件；明确跳过已由 `execbus` 负责的 Shell 执行工具，避免双计。
3. **`internal/server/mcp/service.go`（外部 MCP 工具采集点）**：
   - 外部通过 MCP 调用的只读/查询类工具在 `mcp/service.go` 终态上报 `origin = "mcp"`、`tool_category = "mcp"`；若 MCP 触发了底层 `execbus` 执行，则在 `execbus` 侧标注 `origin = "mcp"`，不重复记账。

### 3.3 L3 AST 命令指纹归一化器（Command Fingerprinter）
Shell 命令直接按原文聚合会导致基数爆炸与敏感参数（Token、密码、内网 IP、文件路径）泄漏。新增轻量函数 `ExtractCommandKey(rawCmd string) string`，复用 `internal/guard/l3/ast.go` 的 Shell AST 解析能力：
- **提取规则**：
  1. 解析首个有效命令节点（剥离 `sudo`、`env`、`timeout` 等常见前缀包装器）。
  2. 提取可执行程序 basename（如 `/usr/bin/docker` -> `docker`）。
  3. 对具备标准子命令语义的常用运维工具（白名单：`docker`、`kubectl`、`systemctl`、`journalctl`、`git`、`ip`、`ss`、`apt`、`yum`、`dnf`、`helm`、`crictl`、`podman`、`service`、`ufw`），提取首个非 `-` 开头的子命令，拼装为 `<cmd> <subcmd>`（如 `docker logs`、`systemctl status`）。
  4. 其余命令仅保留 `<cmd>`（如 `df`、`ps`、`grep`、`awk`、`tail`）。
  5. 若包含管道或复合命令，最多记录主命令加 `+pipe` / `+chain` 标记（可选，首版建议仅取主命令名以保持低基数）；若 AST 解析失败或为空，统一归类为 `unknown`。
- **安全保障**：提取结果强制校验正则 `^[a-zA-Z0-9._-]{1,32}( [a-zA-Z0-9._-]{1,32})?$`，不匹配则降级为 `other`，从根源杜绝任何参数或凭据进入统计表。

### 3.4 异步采集器与 H-03 优雅停机
在 `internal/server/ai/usage/` 下新增 `tool_recorder.go`（或独立包 `internal/server/telemetry`），完全复用 `recorder.go` 已验证的并发模型：
- **有界缓冲队列**：默认容量 `2048`（可配置），`Record(ev)` 永不阻塞调用方；队列满时丢弃事件并原子递增 `dropped_tool_usage_events` 诊断计数器。
- **批量事务刷盘**：每 `500ms` 或满 `64` 条触发一次 SQLite 单事务写入，同时写入 `tool_usage_events` 并增量 `UPSERT` 至 `tool_usage_daily`。
- **优雅停机（H-03）**：在 `cmd/server/main.go` 停机序列中，于 HTTP Server 与 ExecBus 停止后、SQLite DB 关闭前调用 `toolRecorder.Shutdown(ctx)`，确保内存队列排空落盘。

---

## 4. 数据库设计（Migration 021）

严格遵循 APIS SQLite 单库 WAL 模式规范，采用 **「带 TTL 的事件明细表 + 长期保留的日级预聚合表」** 双表结构。

### 4.1 DDL 定义

```sql
-- Migration 021: Tool & Command Usage Analytics Ledger

CREATE TABLE IF NOT EXISTS tool_usage_events (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    occurred_at       INTEGER NOT NULL, -- Unix timestamp (milliseconds, UTC)
    day_utc           TEXT    NOT NULL, -- 'YYYY-MM-DD' (UTC)
    session_id        TEXT    NOT NULL DEFAULT '',
    node_id           TEXT    NOT NULL DEFAULT '',
    origin            TEXT    NOT NULL DEFAULT 'web', -- web | mcp | cron | triage
    tool_category     TEXT    NOT NULL, -- exec | log_inspect | skill | subagent | mcp | other
    tool_name         TEXT    NOT NULL, -- e.g. 'run_command', 'inspect_log_attachment', 'load_skill'
    command_key       TEXT    NOT NULL DEFAULT '', -- Normalized L3 AST fingerprint (exec only)
    guard_tier        TEXT    NOT NULL DEFAULT 'none', -- none | l1 | l2 | l3
    decision          TEXT    NOT NULL DEFAULT 'direct', -- direct | auto_allow | approved | rejected | expired | blocked
    status            TEXT    NOT NULL, -- ok | error | timeout | canceled | blocked
    error_code        TEXT    NOT NULL DEFAULT '', -- Fixed enum: exit_nonzero | timeout | agent_offline | blocked_l1 | ...
    exit_code         INTEGER,          -- Nullable, exec only
    duration_ms       INTEGER NOT NULL DEFAULT 0, -- Saturated >= 0
    approval_wait_ms  INTEGER NOT NULL DEFAULT 0  -- Saturated >= 0
);

CREATE INDEX IF NOT EXISTS idx_tool_usage_events_day_origin
    ON tool_usage_events(day_utc, origin);

CREATE INDEX IF NOT EXISTS idx_tool_usage_events_occurred_at
    ON tool_usage_events(occurred_at);

CREATE INDEX IF NOT EXISTS idx_tool_usage_events_session
    ON tool_usage_events(session_id, occurred_at)
    WHERE session_id != '';

CREATE INDEX IF NOT EXISTS idx_tool_usage_events_cmd_status
    ON tool_usage_events(day_utc, tool_category, command_key, status);

CREATE TABLE IF NOT EXISTS tool_usage_daily (
    day_utc                TEXT    NOT NULL, -- 'YYYY-MM-DD' (UTC)
    origin                 TEXT    NOT NULL, -- web | mcp | cron | triage
    tool_category          TEXT    NOT NULL, -- exec | log_inspect | skill | subagent | mcp | other
    tool_name              TEXT    NOT NULL,
    command_key            TEXT    NOT NULL DEFAULT '',
    node_id                TEXT    NOT NULL DEFAULT '',
    decision               TEXT    NOT NULL DEFAULT 'direct',
    status                 TEXT    NOT NULL,
    call_count             INTEGER NOT NULL DEFAULT 0,
    error_count            INTEGER NOT NULL DEFAULT 0,
    total_duration_ms      INTEGER NOT NULL DEFAULT 0,
    max_duration_ms        INTEGER NOT NULL DEFAULT 0,
    total_approval_wait_ms INTEGER NOT NULL DEFAULT 0,
    approval_wait_count    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day_utc, origin, tool_category, tool_name, command_key, node_id, decision, status)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_tool_usage_daily_day_cat
    ON tool_usage_daily(day_utc, tool_category);

CREATE INDEX IF NOT EXISTS idx_tool_usage_daily_node
    ON tool_usage_daily(day_utc, node_id)
    WHERE node_id != '';
```

### 4.2 数据治理与防溢出策略
- **Retention GC**：`tool_usage_events` 与 `llm_usage_events` 共用现有的明细保留策略（默认保留 30 天，每日后台分批 `DELETE` 清理，避免长事务锁表）；`tool_usage_daily` 长期保留，支撑 `90d` 甚至 `365d` 趋势的毫秒级查询。
- **饱和运算（Saturated `int64`）**：在 Go 聚合层及 SQL `UPSERT` 前，对 `duration_ms`、`approval_wait_ms` 做非负钳制（`clamp >= 0`）与防溢出保护，与 v1.13.0 Token 账本审计标准保持一致。
- **P95 耗时计算策略**：`tool_usage_daily` 提供精确的 `Avg` 与 `Max` 耗时；`P95` 耗时仅在 `24h / 7d / 30d` 窗口内基于 `tool_usage_events` 的受限窗口采样或排序分位计算（若超出明细保留期则优雅降级为 `null`，前端显示 `—`）。

---

## 5. 后端 API 契约

统一挂载于 `/api/v1/usage/*` 路由组（在 `internal/server/api/usage.go` 中扩展），保持与现有 Token 用量接口风格完全一致。

### 5.1 公共查询参数与校验护栏
所有接口均强制执行以下边界校验（超限返回 `400 Bad Request`）：
- `from` / `to`：`YYYY-MM-DD` 格式，跨度上限 **365 天**，且 `from <= to`。
- `origin`：可选，枚举 `web | mcp | cron | triage`。
- `limit`：榜单类接口默认 `20`，最大 `50`。

### 5.2 Tab 1：Token 与缓存接口（扩展现有）
| 方法与路径 | 说明 | 数据源 |
| :--- | :--- | :--- |
| `GET /api/v1/usage/summary` | *(已有，增强)* 返回总 Token、Input/Output、Cache Read/Creation、整体 `cache_hit_ratio`、总调用数、活跃会话数、平均单会话 Token | `llm_usage_daily` |
| `GET /api/v1/usage/daily` | *(已有，增强)* 按日返回 `uncached_input_tokens`、`cache_read_tokens`、`cache_creation_tokens`、`output_tokens`、`cache_hit_ratio` | `llm_usage_daily` |
| `GET /api/v1/usage/breakdown` | *(新增/整合)* 支持 `group_by=provider_model \| attribution`，返回各维度 Token、调用量、错误数与缓存命中率 | `llm_usage_daily` |
| `GET /api/v1/usage/top-sessions` | *(新增)* 返回 Top-N 消耗会话（关联 `sessions` 表补全标题与 `origin`，按 `llm_usage_events` 实际事件聚合，不受 Fork 放大） | `llm_usage_events` + `sessions` |

### 5.3 Tab 2：工具与命令接口（新增）
| 方法与路径 | 说明 | 数据源 |
| :--- | :--- | :--- |
| `GET /api/v1/usage/tools/summary` | 返回总调用量、成功率、Auto-Mode 放行率、Guard 拦截/审批占比、Avg/P95 执行耗时、平均审批等待耗时 | `tool_usage_daily` (+ `tool_usage_events` P95) |
| `GET /api/v1/usage/tools/daily` | 按日 + `tool_category` 返回调用量与错误数趋势 | `tool_usage_daily` |
| `GET /api/v1/usage/tools/guard-funnel` | 返回 Guard 决策漏斗计数：`auto_allow`、`approved`、`rejected`、`expired`、`blocked` | `tool_usage_daily` |
| `GET /api/v1/usage/tools/top-commands` | 返回高频 `command_key` Top-N（含调用数、成功率、人工审批率、平均耗时） | `tool_usage_daily` |
| `GET /api/v1/usage/tools/top-errors` | 返回高频失败/超时组合 Top-N（`tool_name`、`command_key`、`error_code`、`count`） | `tool_usage_events` |
| `GET /api/v1/usage/tools/top-nodes` | 返回热点节点 Top-N（关联 `nodes` 表补全节点展示名，含调用数、失败率、平均耗时） | `tool_usage_daily` + `nodes` |

#### 示例响应：`GET /api/v1/usage/tools/summary`
```json
{
  "from": "2026-12-22",
  "to": "2026-12-28",
  "total_calls": 1842,
  "ok_calls": 1730,
  "error_calls": 112,
  "success_rate": 0.9392,
  "exec_calls": 1120,
  "auto_allow_rate": 0.7857,
  "guard_intervention_rate": 0.2143,
  "avg_duration_ms": 642,
  "p95_duration_ms": 3180,
  "avg_approval_wait_ms": 14500
}
```

---

## 6. 安全、隐私与性能设计

1. **鉴权与 SoD 隔离**：
   - `/api/v1/usage/*` 默认仅对已认证的 Web 管理会话开放。
   - Service Token 访问须显式校验只读权限范围，遵循 `security_token_usage_test.go` 与 `security_mcp_sod_test.go` 既定红线，严禁通过分析接口越权获取其他会话的原始对话或命令参数。
2. **零敏感信息落库**：
   - `tool_usage_events` 与 `tool_usage_daily` 不存储任何原始命令行参数、环境变量、stdout/stderr 文本。
   - `error_code` 严格使用预定义白名单枚举（如 `exit_nonzero`、`exec_timeout`、`agent_offline`、`blocked_l1`、`blocked_l3`、`approval_rejected`、`approval_expired`、`tool_internal_error`），未命中一律归为 `unknown_error`。
3. **防 DoS 与 SQLite WAL 保护**：
   - 所有图表与大盘接口优先命中 `*_daily` 预聚合表，避免扫描大表。
   - 严禁在任何 SQL 中对 `messages` 表执行 `json_extract` 聚合。
   - 所有查询绑定请求 `ctx` 超时控制，强制限制 `limit <= 50` 与日期跨度 `<= 365d`。
4. **前端单二进制体积控制**：
   - 趋势图、堆叠柱状图与漏斗图采用轻量级 SVG 组件实现（或复用项目现有极简图表封装），**禁止引入全量 ECharts 等重型依赖**，避免 `go:embed` 导致服务端二进制体积膨胀。

---

## 7. 测试与验收计划

### 7.1 后端自动化测试
- **Migration 与 Store 测试**（`internal/server/store/migration_021_test.go`、`tool_usage_test.go`）：
  - 验证 Migration 021 幂等升级、`WITHOUT ROWID` 主键增量 `UPSERT` 正确性、饱和 `int64` 防溢出、Retention GC 分批清理。
- **采集器与停机测试**（`internal/server/ai/usage/tool_recorder_test.go`、`cmd/server/usage_shutdown_test.go`）：
  - 验证高并发写入无竞态（`go test -race`）、满队列非阻塞降级、H-03 优雅停机排空零丢失。
- **命令指纹安全测试**（`internal/guard/l3/fingerprint_test.go`）：
  - 验证含密码/Token/路径/管道/子 shell 的复杂命令仅提取低基数指纹，绝不泄漏参数。
- **API 与安全回归测试**（`internal/server/api/usage_tools_api_test.go`、`security_usage_analytics_test.go`）：
  - `SEC-UA-01`：未认证请求与无权限 Service Token 均返回 `401/403`。
  - `SEC-UA-02`：非法日期格式、跨度超过 365 天、`limit > 50` 均返回 `400`。
  - `SEC-UA-03`：验证 Fork 会话不导致 `top-sessions` 与全局 Token 翻倍。

### 7.2 前端验收清单
- 左侧一级导航正常显示「用量分析」，桌面端与移动端响应式布局无错位。
- 访问旧路由 `/audit?tab=token-usage` 自动静默跳转至 `/usage?tab=tokens`，且「审计日志」页不再发起 `/api/v1/usage/*` 请求。
- 切换时间窗与 Origin 时，双 Tab 数据联动刷新；空数据状态（新部署环境）展示友好占位而非 NaN / 报错。
- 点击 Top 会话可正常跳转/打开诊断抽屉；点击热点节点与高频命令指纹可带参跳转至审计日志。

---

## 8. 分 Lane 并行实施计划（适配 Antigravity 协同开发）

各 Lane 接口契约已在本设计文档中冻结，可按以下依赖关系并行推进：

| Lane | 负责模块 | 核心交付物 | 依赖关系 |
| :--- | :--- | :--- | :--- |
| **Lane A：存储与异步采集底座** | `store/` + `ai/usage/` | 1. Migration 021 DDL 与 `sqlite_tool_usage.go`<br>2. `ToolUsageRecorder`（队列 + 批量刷盘 + H-03 Shutdown）<br>3. Retention GC 接入与 `token_usage` 扩展查询方法 | 无前置依赖，优先启动 |
| **Lane B：埋点接入与 L3 指纹** | `guard/l3/` + `execbus/` + `ai/tool_registry.go` + `mcp/` | 1. `ExtractCommandKey` AST 指纹提取与单测<br>2. 三大收敛点接入 `ToolUsageRecorder` 接口（防双计） | 仅依赖 Lane A 定义的 `ToolUsageEvent` 结构体与接口 |
| **Lane C：API 契约与安全回归** | `api/usage.go` + `cmd/server/main.go` | 1. 扩展 Token 聚合接口 + 新增 6 个 `/api/v1/usage/tools/*` 接口<br>2. `main.go` 装配与优雅停机挂钩<br>3. `usage_tools_api_test.go` 与 `SEC-UA*` 安全回归测试 | 依赖 Lane A 的 Store 方法 |
| **Lane D：前端一级栏目与迁移** | `web/` | 1. 左侧导航新增「用量分析」一级菜单与 `/usage` 路由<br>2. 彻底迁移审计页 `TokenUsageTab` 并添加旧路由静默重定向<br>3. 实现「Token 与缓存」与「工具与命令」双 Tab 视图及审计/诊断下钻 | 可基于第 5 节 API 契约 Mock 并行开发，联调依赖 Lane C |