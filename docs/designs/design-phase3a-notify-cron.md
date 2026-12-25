# **APIS Phase 3A 设计规范：事件通知总线与定时只读巡检**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.10.0（Phase 3A：Webhook 事件通知总线 \+ Cron 定时只读巡检 \+ MCP 巡检只读洞察） |
| 前置基线 | APIS v1.9.0（提交 14ecc2392515534fb8de5bf21eadcae8ddcc8ade，Schema Migration 016\_triage\_runs\_and\_executions） |
| 建议仓库落盘路径 | docs/designs/design-phase3a-notify-cron.md |
| 更新日期 | 2026-12-25 |
| 适用范围 | internal/server/notify/、internal/server/cron/、internal/server/store/、internal/server/triage/、internal/server/mcp/、internal/server/api/、cmd/server/、web/src/ |

# **1\. 背景、目标与已锁定产品决策**

# **1.1 演进定位与拆版决策**

在 v1.8.0（无头执行总线与双工具 MCP）、v1.8.5（Ops Skills 渐进式披露）与 v1.9.0（受控 L1 只读 Subagent、DSH 委托排障与工作台 Handoff 交接）全部落地之后，APIS 已具备完整的"被动排障"底座。Phase 3 拆分为两个独立小版本控制单次交付与审计复杂度：

* Phase 3A（v1.10.0，本期）：交付「事件通知总线（Webhook）+ 定时只读巡检（Cron Triage）+ MCP 巡检只读洞察」，打通手机秒批 L2 变更、无人值守只读巡检与告警主动触达。  
* Phase 3B（v1.11.0，后续）：交付「会话分叉（Session Fork）+ 工作台排障耗时与缓存诊断抽屉」（Migration 018）。

# **1.2 已锁定产品决策（全部采用推荐口径）**

1. 拆版交付（选项 A）：v1.10.0 聚焦通知总线、定时巡检与 MCP 只读洞察；Session Fork 与诊断抽屉留待 v1.11.0。  
2. Webhook 内置渠道与内网策略（选项 A）：首期内置 5 套纯 Go 免 SDK 模板——Generic JSON（含 HMAC-SHA256 签名头）、Bark、飞书、钉钉、Telegram；出站安全默认复用 netguard.PolicyStrict 严格拦截私网与元数据地址，同时支持显式配置「允许自定义内网 CIDR 白名单」以兼容局域网或 Tailscale 自托管推送服务（Layer 1 IMDS/链路本地/多播等地址永久硬拦截，不可豁免）。  
3. 巡检异常默认动作（选项 A）：巡检检出 warning / critical 时发送 Webhook 通知并长期保留排障轨迹，默认不在后台自动批量创建工作台会话（保持侧边栏清爽），操作员点开通知中的 triage\_url 后按需点击「转入工作台修复」手动 Handoff；同时在单条 Cron 任务上提供默认关闭的可选开关 auto\_handoff\_on\_critical（开启后仅在 critical 异常时原子预建一条只读 Handoff 会话，绝不自动触发 AI 推理）。

# **1.3 明确非目标（Non-Goals）**

* 不修改 internal/protocol/、cmd/agent/、internal/agent/、internal/guard/l3/ 与 internal/server/ai/prefix\_stability\_test.go：被管端零改动、无需升级，继续保持 CGO\_ENABLED=0 静态编译与 modernc.org/sqlite 零 CGO 交付。  
* go.mod / go.sum 保持零新增第三方依赖（纯 Go 5 字段 Cron 解析、纯 Go Webhook 模板与标准库 time/tzdata 嵌入时区数据）。  
* 暂不实现会话分叉（Fork）、工作台诊断抽屉、多用户 RBAC 或 PostgreSQL 迁移。  
* 严禁向外部 MCP / External REST 暴露任何 Cron 或 Webhook 的增删改、启停或手动触发权限（外部 Agent 仅可按 Scope 只读查看巡检任务与结果）。

# **2\. 不可违背的工程与安全不变量（Hard Invariants）**

所有实现代码与测试用例必须无条件满足以下 8 条铁律，违反任一条均视为阻塞验收：

1. 巡检绝对只读锁死（L1 Hard Lock）：cron\_triage 直接复用 internal/server/triage 的 L1 硬锁执行内核，100% 禁止 L2/L3 变更、永不触发审批弹窗、永不自动执行修复命令；auto\_handoff\_on\_critical 仅调用单事务 store.Triage().HandoffRun 预置上下文卡片，绝不自动调用 LLM 推理。  
2. 低优先级并发槽位隔离：在 triage.Limiter 中为 cron\_triage 施加独立低优先级配额——定时巡检全服务最多同时占用 1 个槽位，且仅当全服务当前活跃总槽位小于 3（硬上限为 4）时才允许启动，确保定时巡检永远不会挤占人工工作台或 DSH 应急排障名额。  
3. 凭据加密与 SSRF 纵深防护：Webhook 目标 URL 与签名 Secret 必须经 store.Encryptor（AES-256-GCM）加密落库，列表接口与投递日志严禁回显或记录完整 URL/Secret/Token；所有出站投递强制经由 netguard.SafeRoundTripper（含 DisableRedirects 禁止 3xx 跳转、DNS 重绑定校验、Layer 1 IMDS/link-local 永久硬阻断、单次 10s 超时与 4 KiB 响应体硬上限）。  
4. 异步解耦与 SQLite 单连接纪律：严禁在持有内存互斥锁或 SQLite 事务期间执行任何出站 Webhook HTTP 请求或 Hub I/O；通知投递通过有界内存队列（上限 256）+ 独立后台 worker 异步执行，队列满时有界丢弃并记录告警日志，绝不阻塞审批接口、Hub 心跳或 Triage 主链路。  
5. SQLite Migration 017 外键安全重建铁律：由于 Migration 016 在 triage\_runs.origin\_kind 上设有 CHECK 约束且 triage\_executions 设有 REFERENCES triage\_runs(id) ON DELETE CASCADE，在 SQLite 事务内执行 PRAGMA foreign\_keys \= OFF 无效；Migration 017 必须在单条 sql.Conn 上于事务外执行 PRAGMA foreign\_keys \= OFF，在事务内完成 triage\_runs 12 步表重建（追加 cron\_triage 枚举、cron\_job\_id 与 severity 列），执行 PRAGMA foreign\_key\_check 确认 0 违例后提交，并在 defer 中强制恢复 PRAGMA foreign\_keys \= ON。必须配套 v16-\>v17 存量数据零丢失回归测试。  
6. 防刷、防重入与熔断护栏：Cron 最小调度间隔硬限制 \>= 15 分钟（校验连续 10 次触发间隔）；同一任务上一轮未结束时跳过本轮（记录 skipped\_overlap）；触发前目标节点全部离线时 0 次调用 LLM 直接产出离线告警；连续失败达到 5 次自动暂停任务并发送熔断通知；节点状态告警强制启用防抖静默窗口（默认 300 秒）。  
7. 路由域物理隔离与 MCP 能力前置防探测：Web 管理域（/api/v1/notifications/*、/api/v1/cron-jobs/*）仅接受人类管理员 Web 登录态，携带 Authorization: Bearer apis\_st\_... 必须返回 403；MCP 新增的 apis\_list\_cron\_jobs 与 apis\_list\_cron\_runs 必须在 JSON 参数解码前先执行 requireToolCapability（缺失 cron:read 且缺失 audit:read 返回 mcp.CodeCapabilityForbidden），且仅返回目标节点集合完全属于当前 token.node\_scope\_ids 子集的任务与运行记录，防止跨节点信息泄露。  
8. 优雅停机、Panic 兜底与前缀缓存零漂移：通知 worker、Cron 调度协程与巡检执行器均须包裹 defer recover() 并监听 \<-ctx.Done() 优雅退出，在 go test \-race 下无 goroutine 泄漏；现有 prefix\_stability\_test.go 与 v1.8.5/v1.9.0 零漂移金样测试 100% 零修改通过。

# **3\. 模块一：事件通知总线（internal/server/notify/）**

# **3.1 包结构规划**

* internal/server/notify/doc.go：包职责与不变量说明  
* internal/server/notify/types.go：事件枚举、渠道类型、事件载荷 DTO、限制常量与哨兵错误  
* internal/server/notify/templates.go：5 种纯 Go 免 SDK 渠道消息模板渲染与 HMAC-SHA256 签名构造  
* internal/server/notify/redact.go：URL/Token/Secret 脱敏函数（确保设置页回显与投递错误日志绝不泄露凭据）  
* internal/server/notify/sender.go：基于 netguard.SafeRoundTripper 的安全出站投递器（单次 10s 超时、DisableRedirects、响应体限 4 KiB）  
* internal/server/notify/dispatcher.go：异步有界队列（256）、独立 worker、指数退避重试（2s / 8s / 20s，最多 3 次）、节点告警防抖表与投递记录落库及定期清理  
* internal/server/notify/notify\_test.go：SSRF/跳转拦截、HMAC 验签、5 模板渲染、防抖、脱敏、队列满非阻塞与优雅退出测试

# **3.2 支持的事件类型与触发钩子**

| 事件类型（event\_type） | 触发源 | 核心载荷字段 | 默认防抖 / 过滤规则 |
| :---- | :---- | :---- | :---- |
| external\_approval.pending | execbus（MCP/REST 命中 L2 apis\_oob 挂起） | exec\_id、actor\_label、node\_id、node\_name、command\_preview（脱敏截断 240 runes）、guard\_rule、expires\_at、approval\_url | 不防抖，每次待审批即时推送 |
| cron\_triage.alert | cron.Scheduler（巡检完成且 severity \>= notify\_min\_severity，或任务连续失败熔断暂停） | triage\_id、cron\_job\_id、cron\_job\_name、severity（warning / critical）、node\_names、summary\_preview（500 runes）、handoff\_url（可选）、triage\_url | healthy 静默不推送；支持按任务配置 notify\_min\_severity（warning 或 critical） |
| node.status\_alert | hub.Hub（NodeStatusEvent 回调：online \-\> offline / relay\_lost，可选恢复） | node\_id、node\_name、old\_status、new\_status、via\_relay\_node\_id、reason、nodes\_url | 按 (channel\_id, node\_id, new\_status) 启用防抖窗口（默认 300s，可配置 60..3600s） |

# **3.3 五种内置免 SDK 渠道预设**

| 渠道类型（channel\_type） | 目标 URL 与凭据配置 | 请求格式与安全特性 |
| :---- | :---- | :---- |
| generic\_webhook | 必填加密 target\_url；可选加密 signing\_secret | POST application/json；附带标准头 X-APIS-Event、X-APIS-Delivery、X-APIS-Timestamp（Unix 秒）、及（配置 secret 时）X-APIS-Signature: sha256=\<hex(HMAC-SHA256(timestamp \+ "." \+ body))\> |
| bark | 必填加密 target\_url（如 https\://api.day.app/\<device\_key\> 或自托管 Bark 根地址） | POST JSON {title, body, group:"APIS", url:\<deep\_link\>, level:\<active/timeSensitive\>}，点击通知直达移动端审批或轨迹页 |
| feishu | 必填加密 target\_url（飞书机器人 Webhook）；可选加密 signing\_secret | POST 飞书交互卡片/富文本 JSON，配置 secret 时按飞书规范计算 timestamp \+ "\\n" \+ secret 的 Base64 HMAC-SHA256 签名 |
| dingtalk | 必填加密 target\_url（钉钉机器人 Webhook）；可选加密 signing\_secret | POST 钉钉 Markdown 消息，配置 secret 时按钉钉规范计算毫秒时间戳 \+ 签名 query 参数（签名串绝不写入日志） |
| telegram | 必填加密 bot\_token（或完整 API 基址）与 chat\_id | POST https\://api.telegram.org/bot\<token\>/sendMessage（纯文本/HTML 安全转义，含直达深链），投递日志强制脱敏 bot token |

# **3.4 出站安全、重试与日志留存策略**

* SSRF 策略：每个渠道构造独立的 netguard.ClientOptions{Policy: netguard.PolicyStrict, AllowedPrivateHosts: parsedCIDRs, RequireHTTPS: false（默认仅允许 http/https，推荐 https，若允许内网 CIDR 则允许内网 http）, Timeout: 10\*time.Second}，始终启用 DisableRedirects 与 Layer 1 硬拦截。  
* 重试判定：网络超时、连接错误、HTTP 408、HTTP 429、HTTP 5xx 触发指数退避重试（最多 3 次：2s → 8s → 20s）；HTTP 4xx（除 408/429）判定为配置错误直接失败不重试。  
* 渠道测试接口（POST /api/v1/notifications/channels/{id}/test）：同步执行单次测试投递（不重试、超时 10s），直接返回脱敏后的 HTTP 状态码、耗时与错误摘要，便于管理员即时验证配置与 CIDR 白名单。  
* 投递日志 GC：notification\_deliveries 定期清理超过 14 天或超出最近 2,000 条的历史记录，防止 SQLite 膨胀。

# **4\. 模块二：定时只读巡检（internal/server/cron/ \+ triage 扩展）**

# **4.1 包结构规划**

* internal/server/cron/doc.go：包职责说明  
* internal/server/cron/schedule.go：纯 Go 标准 5 字段 Cron 解析器（minute hour dom month dow，支持 *、*/n、a-b、a,b,c）、时区处理（引入标准库 \_ "time/tzdata" 保证静态单二进制无 OS tzdata 也能解析 Asia/Shanghai 等 IANA 时区）及最小间隔 \>= 15 分钟校验器  
* internal/server/cron/scheduler.go：后台 15s tick 调度器、单飞防重入、全离线短路、调用 triage.Engine、连续失败熔断、自动 Critical Handoff、通知触发与健康记录 GC  
* internal/server/cron/cron\_test.go：Cron 解析边界、15 分钟下限、时区/DST、重叠跳过、全离线 0 LLM 调用、低优先级槽位让路、熔断自动暂停与 GC 单元测试

# **4.2 triage 内核最小扩展（internal/server/triage/）**

1. 新增 OriginCronTriage \= "cron\_triage" 与 Severity 枚举（healthy \| warning \| critical）。  
2. 低优先级并发槽位（limiter.go）：  
   * 新增常量 DefaultMaxCronRuns \= 1 与 CronReserveGlobalMargin \= 1（当全服务硬上限 MaxGlobalRuns \= 4 时，TryAcquireCron 仅在 globalUsed \< 3 且 cronUsed \< 1 时放行，否则立即返回 ErrCronConcurrencyDeferred，调度器记录 skipped\_busy 不计入失败熔断）。  
3. 巡检专用提示与严重度解析（prompts.go）：  
   * 当 OriginKind \== OriginCronTriage 时，提示词要求子代理在结构化输出中显式给出 severity（healthy \| warning \| critical）；  
   * Fail-safe 解析规则：若模型输出缺失或无法解析合法 severity，默认保守降级为 warning（绝不静默误判为 healthy 吞掉告警）。  
4. 预算边界：单次定时巡检目标节点 1..5 台、预加载 Skills 0..3 个（均须 enabled \= 1）、max\_steps 默认 6（上限 10）、timeout\_sec 默认 120s（上限 180s），模型直接复用系统默认激活的主 LLM Provider（与 DSH 委托排障一致，不增设独立模型配置）。

# **4.3 定时任务执行全生命周期**

1. 调度器每 15 秒扫描 enabled \= 1 AND next\_run\_at \<= now 的任务（单服务内由单调度协程顺序检查、异步派生受控执行协程）。  
2. 单飞防重入：内存运行集合若该 cron\_job\_id 已在途，立即跳过本轮，推进 next\_run\_at 并更新 last\_run\_status \= 'skipped\_overlap'。  
3. 节点有效性 & 全离线短路：  
   * 过滤仍存在于 nodes 表的有效节点；若全部节点均已删除，自动暂停任务并记录配置异常。  
   * 查询 Hub 实时在线态：若所有有效目标节点均处于 offline / relay\_lost，**0 次调用 LLM**，直接写入一条 status \= 'completed', severity \= 'critical', origin\_kind \= 'cron\_triage' 的离线巡检记录（含各节点离线详情），立即触发 cron\_triage.alert 通知，不触发模型失败熔断。  
4. 槽位与执行：通过 TryAcquireCron 申请低优先级槽位；若被人工/DSH 应急排障占满则记录 skipped\_busy 并跳过（不计入连续失败）；否则启动 L1 只读 triage.Engine 执行。  
5. 结果收口与熔断：  
   * 若任务终态为 failed（如主模型不可用或上游报错），递增 consecutive\_failures；达到阈值（默认 5）自动将任务 enabled 置 0、记录 last\_error \= 'circuit\_breaker\_paused' 并向通知总线发送熔断告警。  
   * 若终态为 completed 或 partial：清零 consecutive\_failures；若 severity \== 'critical' 且任务开启 auto\_handoff\_on\_critical \= 1，原子调用 store.Triage().HandoffRun（不触发 AI 推理）并将生成的 handoff\_url 附带在通知载荷中；若 severity 达到任务的 notify\_min\_severity（warning 或 critical），向 notify.Dispatcher 投递 cron\_triage.alert。  
6. 健康记录自动 GC：后台每小时执行一次清理，对每个 Cron 任务仅保留最近 7 天内且最多 50 条 severity \= 'healthy' 的历史 triage\_runs（级联清理对应 triage\_executions）；所有 warning、critical 与含 handoff\_session\_id 的记录永久免 GC 保留。

# **5\. 模块三：SQLite Migration 017 与 Store 扩展**

# **5.1 Migration 017\_notifications\_and\_cron\_triage（外键安全重建规范）**

在 internal/server/store/migrations.go 中为 migration 结构新增可选标志 disableForeignKeys bool：当某条迁移设置了 disableForeignKeys: true 时，Migrate 在获取独立单连接 conn, err := s.db.Conn(ctx) 后：

1. 在事务外执行 PRAGMA foreign\_keys \= OFF;（并 defer 在函数返回前强制执行 PRAGMA foreign\_keys \= ON;）；  
2. 开启 conn.BeginTx(ctx, nil)，执行迁移 SQL；  
3. 在事务内执行 PRAGMA foreign\_key\_check;，若返回任意违例行则立即 Rollback 并报错；  
4. 写入 schema\_migrations 并 Commit。

Migration 017 SQL 核心结构（所有时间字段维持 INTEGER UTC Unix 毫秒）：

```
-- 1. 安全重建 triage_runs：扩展 origin_kind 支持 cron_triage，新增 cron_job_id 与 severity
CREATE TABLE triage_runs_new (
    id                     TEXT PRIMARY KEY,
    origin_kind            TEXT NOT NULL CHECK (origin_kind IN (
                               'web_subagent', 'external_mcp_triage', 'external_rest_triage', 'cron_triage'
                           )),
    parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    parent_tool_call_id    TEXT NOT NULL DEFAULT '',
    service_token_id       TEXT REFERENCES service_tokens(id),
    actor_label            TEXT NOT NULL DEFAULT '',
    idempotency_key        TEXT NOT NULL DEFAULT '',
    cron_job_id            TEXT NOT NULL DEFAULT '',
    severity               TEXT NOT NULL DEFAULT '' CHECK (severity IN ('', 'healthy', 'warning', 'critical')),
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

INSERT INTO triage_runs_new (
    id, origin_kind, parent_session_id, parent_tool_call_id, service_token_id,
    actor_label, idempotency_key, cron_job_id, severity,
    node_ids_json, skill_slugs_json, objective, status, steps_used, max_steps,
    provider_id, model_id, prompt_tokens, completion_tokens, cached_tokens,
    summary_markdown, suggested_actions_json, error_message, handoff_session_id,
    duration_ms, started_at, finished_at, created_at
)
SELECT
    id, origin_kind, parent_session_id, parent_tool_call_id, service_token_id,
    actor_label, idempotency_key, '', '',
    node_ids_json, skill_slugs_json, objective, status, steps_used, max_steps,
    provider_id, model_id, prompt_tokens, completion_tokens, cached_tokens,
    summary_markdown, suggested_actions_json, error_message, handoff_session_id,
    duration_ms, started_at, finished_at, created_at
FROM triage_runs;

DROP TABLE triage_runs;
ALTER TABLE triage_runs_new RENAME TO triage_runs;

CREATE INDEX IF NOT EXISTS idx_triage_runs_status_created ON triage_runs(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_triage_runs_session_created ON triage_runs(parent_session_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_triage_runs_token_created ON triage_runs(service_token_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_triage_runs_cron_created ON triage_runs(cron_job_id, created_at DESC) WHERE cron_job_id != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_triage_runs_idempotency
    ON triage_runs(service_token_id, idempotency_key)
    WHERE service_token_id IS NOT NULL AND idempotency_key != '';

-- 2. 通知渠道配置表（URL 与 Secret 均经 AES-256-GCM 加密存储）
CREATE TABLE IF NOT EXISTS notification_channels (
    id                        TEXT PRIMARY KEY,
    name                      TEXT NOT NULL,
    channel_type              TEXT NOT NULL CHECK (channel_type IN (
                                  'generic_webhook', 'bark', 'feishu', 'dingtalk', 'telegram'
                              )),
    target_encrypted          TEXT NOT NULL,
    target_masked             TEXT NOT NULL DEFAULT '',
    secret_encrypted          TEXT NOT NULL DEFAULT '',
    has_secret                INTEGER NOT NULL DEFAULT 0 CHECK (has_secret IN (0, 1)),
    extra_config_json         TEXT NOT NULL DEFAULT '{}',
    events_json               TEXT NOT NULL DEFAULT '[]',
    allowed_private_cidrs     TEXT NOT NULL DEFAULT '',
    debounce_sec              INTEGER NOT NULL DEFAULT 300 CHECK (debounce_sec >= 0),
    enabled                   INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    last_delivery_status      TEXT NOT NULL DEFAULT '',
    last_delivery_at          INTEGER,
    last_delivery_error       TEXT NOT NULL DEFAULT '',
    created_at                INTEGER NOT NULL,
    updated_at                INTEGER NOT NULL
);

-- 3. 通知投递审计日志表
CREATE TABLE IF NOT EXISTS notification_deliveries (
    id              TEXT PRIMARY KEY,
    channel_id      TEXT NOT NULL REFERENCES notification_channels(id) ON DELETE CASCADE,
    channel_name    TEXT NOT NULL DEFAULT '',
    event_type      TEXT NOT NULL,
    entity_id       TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL CHECK (status IN ('success', 'failed', 'suppressed')),
    attempts        INTEGER NOT NULL DEFAULT 1,
    http_status     INTEGER NOT NULL DEFAULT 0,
    error_message   TEXT NOT NULL DEFAULT '',
    duration_ms     INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notify_deliveries_created ON notification_deliveries(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notify_deliveries_channel_created ON notification_deliveries(channel_id, created_at DESC);

-- 4. 定时只读巡检任务表
CREATE TABLE IF NOT EXISTS cron_triage_jobs (
    id                       TEXT PRIMARY KEY,
    name                     TEXT NOT NULL,
    cron_expr                TEXT NOT NULL,
    timezone                 TEXT NOT NULL DEFAULT 'Asia/Shanghai',
    node_ids_json            TEXT NOT NULL,
    skill_slugs_json         TEXT NOT NULL DEFAULT '[]',
    objective                TEXT NOT NULL,
    max_steps                INTEGER NOT NULL DEFAULT 6 CHECK (max_steps BETWEEN 1 AND 10),
    timeout_sec              INTEGER NOT NULL DEFAULT 120 CHECK (timeout_sec BETWEEN 15 AND 180),
    notify_min_severity      TEXT NOT NULL DEFAULT 'warning' CHECK (notify_min_severity IN ('warning', 'critical', 'none')),
    auto_handoff_on_critical INTEGER NOT NULL DEFAULT 0 CHECK (auto_handoff_on_critical IN (0, 1)),
    enabled                  INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    consecutive_failures     INTEGER NOT NULL DEFAULT 0,
    last_run_id              TEXT NOT NULL DEFAULT '',
    last_run_status          TEXT NOT NULL DEFAULT '',
    last_severity            TEXT NOT NULL DEFAULT '',
    last_error               TEXT NOT NULL DEFAULT '',
    last_run_at              INTEGER,
    next_run_at              INTEGER,
    created_at               INTEGER NOT NULL,
    updated_at               INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_cron_jobs_enabled_next ON cron_triage_jobs(enabled, next_run_at);
```

# **5.2 Store 接口扩展与联动规则**

* 在 store.Store 新增 Notifications() NotificationRepository 与 CronJobs() CronJobRepository。  
* 在 store.Models 新增前缀常量：NotificationChannelIDPrefix \= "nch\_"、NotificationDeliveryIDPrefix \= "ndl\_"、CronJobIDPrefix \= "crn\_"，以及合法 Service Token 能力枚举 ServiceTokenCapCronRead \= "cron:read"（默认创建不勾选）。  
* 节点删除联动：NodeRepository.Delete 事务同步清理 cron\_triage\_jobs.node\_ids\_json 中被删除的 node\_id；若某启用中的 Cron 任务剩余节点为空，则自动将 enabled 置 0 并写明 last\_error \= "all\_nodes\_deleted"。

# **6\. 模块四：Web 管理 API 与 MCP 巡检只读洞察**

# **6.1 Web 管理域 API（仅管理员登录态，携带 apis\_st\_ 统一返回 403）**

通知渠道管理（internal/server/api/notifications.go）：

* GET /api/v1/notifications/channels（仅返回脱敏 target\_masked 与 has\_secret，绝不返回加密密文或明文 URL/Secret）  
* POST /api/v1/notifications/channels（校验 URL、渠道类型、CIDR、订阅事件，加密入库）  
* PUT /api/v1/notifications/channels/{id}（支持留空 target/secret 时保留原加密值，编辑不影响其他字段；enabled 采用可选指针 \*bool 防并发覆盖）  
* PATCH /api/v1/notifications/channels/{id}/enabled  
* DELETE /api/v1/notifications/channels/{id}  
* POST /api/v1/notifications/channels/{id}/test（同步单次测试投递，返回脱敏结果）  
* GET /api/v1/notifications/deliveries（支持 channel\_id、event\_type、status、limit、offset 分页检索）

定时只读巡检管理（internal/server/api/cron.go）：

* GET /api/v1/cron-jobs（列表，含每个任务的 next\_run\_at、最近状态与严重度、全局调度器状态）  
* GET /api/v1/cron-jobs/{id}  
* POST /api/v1/cron-jobs（严格校验 5 字段 Cron 表达式、\>= 15m 间隔、合法时区、目标节点存在且 1..5 台、Skills 存在且启用、默认 auto\_handoff\_on\_critical \= false）  
* PUT /api/v1/cron-jobs/{id}（更新并重算 next\_run\_at，enabled 采用可选指针 \*bool；手动重新启用时清零 consecutive\_failures）  
* PATCH /api/v1/cron-jobs/{id}/enabled（重新启用时清零 consecutive\_failures 并重算 next\_run\_at）  
* DELETE /api/v1/cron-jobs/{id}（取消该任务在途巡检并删除配置，保留历史 triage\_runs 审计轨迹）  
* POST /api/v1/cron-jobs/{id}/trigger（管理员手动立即触发一次只读巡检，同样遵循 L1 硬锁与单飞防重入，返回 triage\_id 或跳过原因）  
* GET /api/v1/cron-jobs/{id}/runs（按 created\_at DESC 返回该任务的巡检历史）

既有审计与轨迹接口兼容扩展：

* GET /api/v1/triages 新增支持 origin=cron\_triage、cron\_job\_id、severity 筛选；  
* GET /api/v1/audit 在 origin=all 与 origin=triage 下自动包含 cron\_triage 的所有 L1/拦截命令快照，零遗漏。

# **6.2 MCP 巡检只读洞察（外部 Agent 域，仅接受 Service Token）**

严格遵循能力校验前置（JSON 参数解码前先查 requireToolCapability，缺失权限统一返回 mcp.CodeCapabilityForbidden）与 tools/list ASCII 升序动态裁剪：

| MCP Tool 名称 | 同构 External REST | 必需 Capability | 核心入参 | 安全边界与返回值 |
| :---- | :---- | :---- | :---- | :---- |
| apis\_list\_cron\_jobs | GET /api/v1/external/cron-jobs | cron:read 或 audit:read | enabled\_only? (bool) | 仅返回 node\_ids 为当前 token.node\_scope\_ids 严格子集的巡检任务元数据（id、name、cron\_expr、timezone、node\_ids、enabled、last\_run\_status、last\_severity、last\_run\_at、next\_run\_at），绝不暴露 Scope 外节点与任务 |
| apis\_list\_cron\_runs | GET /api/v1/external/cron-runs | cron:read 或 audit:read | cron\_job\_id?、severity? (healthy/warning/critical)、limit? (1..20, 默认 10\) | 仅返回全部 node\_ids 属于 token.node\_scope\_ids 子集的 cron\_triage 运行记录（triage\_id、cron\_job\_id、status、severity、summary\_markdown、suggested\_actions、triage\_url、created\_at）；越权指定 cron\_job\_id 返回空或 404 防枚举 |

# **7\. 模块五：前端完整交互闭环（web/src/）**

严格遵守 .agents/rules/web-frontend.md（浅色与深色模式同等维护、四色安全语义、移动端 \< 768px 主操作按钮 min-h-\[44px\]、命令行与表格独立横向滚动、零水平溢出）：

1. 设置页新增「消息通知」Tab（web/src/pages/settings/NotificationChannelsSection.tsx）：  
   * 挂载到 SettingsPage.tsx（位于「运维技能库」之后，键名 notifications）。  
   * 渠道列表卡片：展示名称、渠道类型徽章（Generic Webhook / Bark / 飞书 / 钉钉 / Telegram）、脱敏目标地址、已订阅事件胶囊、最近投递状态与耗时、启停开关、测试发送按钮、编辑与删除。  
   * 创建/编辑弹窗：按所选渠道动态展示对应配置表单与签名指引；提供折叠的「高级内网安全（允许自定义内网 CIDR）」区域并附琥珀色安全提示（说明 IMDS/链路本地段永久禁止）；编辑时 target/secret 留空保留原值不覆盖。  
   * 底部「近期投递记录」面板：展示状态（成功绿 / 失败红 / 防抖抑制灰）、事件类型、重试次数、HTTP 状态码与脱敏错误，便于排障。  
2. 审计页新增「定时巡检」Tab（web/src/pages/audit/CronJobsTab.tsx）与轨迹联动：  
   * 审计页顶部 Tab 扩展为：全部记录 / 外部待审批 (N) / 自主排障轨迹 / 定时巡检 / Agent 升级审计，支持 ?tab=cron 深链。  
   * 巡检任务卡片/列表：展示名称、Cron 表达式与人类可读周期（如「每小时整点 · Asia/Shanghai」）、目标节点色标胶囊、已关联 Skills 徽章、下次运行倒计时、最近严重度徽章（健康绿 / 警告琥珀 / 严重红）、连续失败熔断提示、启停开关、「立即巡检」按钮、查看历史（直达 ?tab=triage\&cron\_job\_id=...）、编辑与删除。  
   * 新建/编辑弹窗：提供常用快捷周期预设（每 15 分钟 / 每 30 分钟 / 每小时 / 每天 08:00 / 自定义 5 字段，前端实时校验 \>= 15 分钟下限）、时区选择、节点多选（1..5 台）、已启用 Skills 多选（0..3 个）、巡检目标描述、通知最低严重度（warning / critical / none）、以及默认关闭的「仅严重（critical）异常时自动预建只读 Handoff 会话（不触发 AI 推理）」勾选框。  
3. 轨迹与 Token 联动更新：  
   * TriageRunsTab.tsx 与 TriageRunDrawer.tsx：支持按 origin=cron\_triage 与 severity 筛选；渲染「定时巡检」来源徽章与严重度语义徽章（healthy 翡翠绿 / warning 琥珀橙 / critical 警示红）；可直接一键「转入工作台修复」。  
   * ServiceTokensSection.tsx：能力勾选区新增 cron:read（默认不勾选，说明"只读查看 Scope 内节点的定时巡检任务与结果"）。

# **8\. 红队安全与稳定性回归门禁（P3A-01 ～ P3A-08）**

测试落盘至 internal/server/notify/notify\_test.go、internal/server/cron/cron\_test.go、internal/server/store/migration\_017\_test.go 与 internal/server/api/security\_notify\_cron\_test.go，全量在 go test \-race ./... 下通过：

| 门禁编号 | 验证场景 | 强制断言 |
| :---- | :---- | :---- |
| P3A-01 | SSRF、DNS 重绑定、3xx 跳转与凭据脱敏 | 投递目标指向 169.254.169.254、127.0.0.1（未加白名单）、RFC1918 私网、或公网 302 跳转至内网/IMDS 时 100% 被 netguard 阻断；配置合法内网 CIDR 白名单后允许私网目标但仍硬阻断 IMDS/link-local；数据库密文为 v1: AES-GCM，API 响应与错误日志绝不泄露明文 URL Token 或 Secret |
| P3A-02 | HMAC 签名验真、队列满非阻塞与防抖 | 验证 generic\_webhook 的 X-APIS-Signature 可用密文严格验真；队列塞满 256 后新增事件毫秒级非阻塞返回；同节点 300s 防抖窗口内重复 offline 仅发 1 次；4xx（非 408/429）不重试、5xx 最多重试 3 次 |
| P3A-03 | Migration 017 外键安全重建零丢数 | 在 schema v16 库中预置多条 triage\_runs 与关联 triage\_executions 记录，运行 Migrate 至 v17，断言 100% 原记录完整保留（0 条被级联误删）、PRAGMA foreign\_key\_check 返回 0 行、PRAGMA foreign\_keys 恢复为 1，且可正常写入 origin\_kind \= 'cron\_triage' 记录 |
| P3A-04 | Cron 15 分钟下限、单飞防重入与全离线短路 | \* \* \* \* *、*/5 \* \* \* \* 均被确定性拒绝；在途任务未结束时再次触发跳过记 skipped\_overlap；全部目标节点离线时 LLM 调用次数严格为 0 且直接产出 critical 离线记录并推送告警 |
| P3A-05 | 巡检 L1 绝对只读与低优先级槽位让路 | 定时巡检投喂 L2/L3 与 AST 混淆载荷 100% 阻断（hub 调度 0 次）；当人工/DSH 已占用 3 个全局槽位时，Cron 申请被延迟跳过（skipped\_busy），人工第 4 槽位仍可立即获取；连续 5 次失败自动暂停并推送熔断通知 |
| P3A-06 | 严重度 Fail-Safe、Critical 自动 Handoff 与健康 GC | 模型输出缺失/畸形 severity 时保守落态 warning；开启 auto\_handoff\_on\_critical 后仅 critical 触发单事务 HandoffRun 且 0 次自动 AI 推理，warning 不建会话；GC 仅清理超龄/超量 healthy 记录，warning/critical/已 Handoff 记录 100% 保留 |
| P3A-07 | 路由域物理隔离与 MCP 能力前置/Scope 严滤 | apis\_st\_ 访问 /api/v1/notifications/\* 与 /api/v1/cron-jobs/\* 全量返回 403；Web Cookie 访问 /api/v1/external/cron-\* 全部拒绝；无 cron:read 且无 audit:read 的 Token 调 tools/list 隐藏 2 工具，硬调（含畸形 JSON）前置返回 CAPABILITY\_FORBIDDEN；跨 Scope 节点任务与运行记录对外部 Token 100% 不可见 |
| P3A-08 | 优雅退出、Panic 恢复与零回归 | 注入回调/调度 panic 不崩溃且不漏槽位；Server Shutdown 时 worker 与调度器优雅退出且 \-race 无 goroutine 泄漏；既有 prefix\_stability\_test.go 与 v1.9.0 全量测试零修改通过 |

# **9\. 四泳道交付计划与验收标准**

| 泳道 | 目录范围 | 核心交付物 | 泳道门禁命令 |
| :---- | :---- | :---- | :---- |
| Lane 1 | internal/server/store/、internal/server/notify/ | Migration 017 外键安全重建与存量保数测试、Notification/Cron 仓储、internal/server/notify 全套 5 渠道/HMAC/SSRF/防抖/脱敏与异步 worker | go test \-race \-count=1 ./internal/server/store/... ./internal/server/notify/... |
| Lane 2 | internal/server/triage/、internal/server/cron/ | triage 低优先级槽位与 severity 扩展、纯 Go 5 字段 Cron 解析（含 time/tzdata）与 \>=15m 校验、Scheduler 调度/全离线短路/熔断/Critical Handoff/健康 GC | go test \-race \-count=1 ./internal/server/triage/... ./internal/server/cron/... |
| Lane 3 | internal/server/mcp/、internal/server/api/、cmd/server/ | 通知与 Cron Web 管理 API、Hub 节点状态与 execbus 审批通知接线、2 个 MCP 只读工具 \+ External REST、main.go 生命周期启动/优雅停机、P3A-01～P3A-08 红队单测 | WSL2 & Windows go test \-race \-count=1 ./... 且 CGO\_ENABLED=0 go build \-tags embed\_web ./cmd/server ./cmd/agent |
| Lane 4 | web/src/ | NotificationChannelsSection.tsx（设置页新 Tab）、CronJobsTab.tsx（审计页新 Tab）、TriageRunsTab/Drawer 严重度与定时巡检适配、ServiceTokensSection cron:read 联动、浅深色与移动端双端核验 | cd web && npm test && npm run build 与浏览器双端实测 |

# **10\. Phase 3B（v1.11.0）衔接边界备忘**

* 数据库演进：紧接 Migration 017 新增 Migration 018\_session\_fork\_lineage（为 sessions 新增 forked\_from\_session\_id 与 forked\_from\_message\_id，并处理跨分叉会话的附件引用计数保护，防止删除源会话触发附件 GC 误删分叉图片）。  
* 会话分叉（Session Fork）：POST /api/v1/sessions/{id}/fork 单事务复制 L0 冻结快照、消息前缀与有效节点 Scope，严禁复制或篡改 command\_executions 审计账本。  
* 工作台诊断抽屉：复用既有 cache\_stats\_json、command\_executions.duration\_ms 与 triage\_runs 统计，零额外写库开销。

# **11\. 与 v1.9.0 代码基线对齐及三轮红队审计修订注记**

本节记录 Phase 3A（v1.10.0）在落地前与 v1.9.0（标签提交 6050f46cc4ea588f82a3481f90d169ae0da77ed1，代码基线 14ecc2392515534fb8de5bf21eadcae8ddcc8ade）真实代码基线核对产生的符号与接口映射，以及发版前三轮 DSH 独立红队审计最终确认的 19/19 发现项与 P3A-01～P3A-08（8/8）全量闭合修订。最终签发标的为 main 分支提交 3ef8a063b0a3432c5a6604fffed1af91cdd8c114（三轮终审结论：PASS，Critical 0 / High 0 / Medium 0 / Low 0，OPEN \= 0）。凡与第 1～10 节原始描述存在细微口径或加固收紧之处，以本节最终锁定口径为准。

# **11.1 与 v1.9.0 代码基线符号对齐**

* SQLite Migration 017 外键安全通道（internal/server/store/migrations.go）：紧接 version: 16（016\_triage\_runs\_and\_executions）落地 version: 17（017\_notifications\_and\_cron\_triage）。因 OpenSQLite 固定 MaxOpenConns(1) / MaxIdleConns(1)，新增 applyMigrationWithoutForeignKeys 单连接通道：先 defer conn.Close()，事务外执行 PRAGMA foreign\_keys \= OFF;，随即 defer 使用 context.WithoutCancel(ctx) \+ 5s 短超时强制恢复 PRAGMA foreign\_keys \= ON;（LIFO 确保归还连接前外键必恢复），事务内完成 12 步表重建与 PRAGMA foreign\_key\_check; 0 违例校验后提交。(\*sqliteNodeRepo).Delete 既有 WithTx 内同步追加 pruneNodeFromCronTriageJobsTx。  
* netguard 与 3xx 重定向对齐：PolicyStrict 下零值 ProviderType 会强制 HTTPS，通知出站采用 PolicyStrict \+ ProviderType: store.ProviderTypeOpenAI \+ RequireHTTPS: false \+ Allowlist \+ DisableRedirects；因 DisableRedirects 返回 http.ErrUseLastResponse 使 http.Client.Do 返回 (resp, nil)，sender.go 对 300 \<= resp.StatusCode \< 400 显式判为 SSRF 重定向拦截失败且 0 重试。  
* Hub 与 execbus 事件挂钩点：hub.Config.OnNodeStatus 在释锁后回调，消费侧先过滤 ev.OldStatus \== ev.NewStatus 避免元数据变更引发 online \-\> online 误报；execbus.Config 保留 OnApprovalChanged 不变，新增专用可选钩子 OnApprovalPending(ctx, \*store.ExternalExecution) 在 ProposeExternal 落库释锁后以 cloneExternalExecution \+ recover() 精准触发 external\_approval.pending。  
* Triage 符号与防循环依赖：槽位控制器实际类型为 triage.ConcurrencyLimiter（全服务上限 triage.MaxConcurrentGlobal \= 4），由 Engine.prepareRun 在 OriginCronTriage 路径统一调用 TryAcquireCron()（单一真相源）；保留 BuildSubagentSystemPrompt / ExtractStructuredReport 既有签名零破坏兼容，新增 ForOrigin / WithSeverity 扩展函数；抽离纯内存 triage.NewHandoffPayloadBuilder 供 Web 手动 Handoff 与 Cron Critical 自动 Handoff 共用，彻底消除 cron \-\> api 循环依赖。  
* MCP 前置校验与深链：(\*Handler).invokeTool 严格按 isKnownToolName \-\> requireToolCapability \-\> decodeToolArgs 执行并返回 mcp.CodeCapabilityForbidden；通知与巡检深链统一复用 api.NewTrustedBaseURLResolver（deriveExternalBaseURL 受信 Origin 归一化规则），严禁读取不可信 Host 头。

# **11.2 一轮红队审计闭环（19 项发现中的核心安全与并发加固）**

* 脱敏防无限递归与短密钥脱敏（C-01 / L-02）：notify/redact.go 中 MaskURL 在 url.Parse 失败或 u.Host \== "" 直接返回固定占位符 "\[REDACTED\_INVALID\_URL\]"，彻底切断 MaskURL \<-\> RedactText 互递归（消除 stack overflow 整进程崩溃风险）；敏感 query 键无论值长度一律脱敏，显式 secret 不再对 \< 3 字节静默跳过；POST/PUT /api/v1/notifications/channels 强制非空 signing\_secret 最小长度 8 字节。  
* IPv6/过渡前缀硬拦截与禁用隐式代理（H-01 / M-01 / L-01 / M-02 / L-07）：  
  * internal/server/ai/netguard/policy.go 的 Layer 1 hardBlockedPrefixes 新增 GCP IPv6 元数据（fd20:ce::254/128）、OCI IPv6 元数据（fd00:c1::a9fe:a9fe/128）、NAT64（64:ff9b::/96、64:ff9b:1::/48）、6to4（2002::/16）、Teredo（2001::/32）及非 ::1 的 IPv4-compatible IPv6（::/96），在无白名单与 fd00::/8 白名单下均 100% 返回 ErrBlockedIP。  
  * notify/sender.go 显式设置 ProxyFunc 返回 (nil, nil)，禁用隐式 HTTP\_PROXY/HTTPS\_PROXY 代理，阻断代理路径 DNS 重绑定 TOCTOU。  
  * allowed\_private\_cidrs 严格拒绝 0.0.0.0/0、::/0 与公网段（仅允许合法私网/回环/CGNAT/ULA 且掩码满足约束）；debounce\_sec 省略默认 300，显式传入严格校验 60..3600（拒绝 0）；PUT 修改 channel\_type 强制要求新非空 target 且未提供新 secret 时清空旧 secret。  
* Cron 原子状态机、删除围栏与严重度门禁（H-02 / M-06 / M-07 / L-04 / L-05 / L-08）：  
  * store.CronJobs().Update 改造为纯配置更新，不回写 enabled / consecutive\_failures / last\_error / last\_run\_\*（仅 cron\_expr/timezone 变化重算 next\_run\_at，node\_ids\_json 变化清理陈旧 last\_run\_\*）；新增字段级原子方法 AdvanceNextRun、RecordSkippedRun、RecordRunCompleted、RecordRunFailureAndMaybeBreak、RecordRunCanceled、DisableJobWithError。  
  * SetEnabled 仅在 SQL 检测到 enabled 由 0 \-\> 1 跃迁时清零失败计数（重复 PATCH enabled=true 不清零）；Scheduler 新增 FenceJob(id)，DELETE 严格按 FenceJob \-\> CancelJob \-\> Delete \-\> unfence 执行并配合 tryStartJob 二次校验，封堵 Tick/TriggerAsync TOCTOU。  
  * triage/prompts.go 改用严格 json.NewDecoder token 扫描拒绝重复键（如双 severity）与非精确小写 "severity"；OriginCronTriage 在 completed 且成功 L1 命令数为 0 时 Fail-Safe 降级 warning；引擎与 MCP 双重过滤越界 suggested\_actions\[\].node\_id。  
  * schedule.go 按 Vixie 语义判定以 \* 开头的 DOM/DOW 通配，最小间隔校验扩大至连续 60 次触发并显式探测年内 DST 回拨日；运行时重解析失败自动禁用并发送 cron\_triage.alert；TriggerAsync 等待超时未绑定 triage\_id 时返回 202 \+ status: "queued"。  
* MCP Scope 元数据隔离与 SQL 级过滤（M-03 / L-03）：ListCronJobs 核验 LastRunID 对应 run 的 node\_ids 严格属于 token.node\_scope\_ids，否则清零外部 DTO 中的 last\_run\_\*；ListCronRuns 下推 SQLite json\_each 子集 SQL 过滤，消除 500 条内存扫描截断与耗时差异。  
* 前端异步竞态防覆写（M-04）：createLatestRequestGuard 新增永久 dispose() / isDisposed() latch；所有 mutation 补齐 mounted 检查、防双击锁及成功后先调用 cancelAll() 使在途旧 GET 失效；TriageRunDrawer 新增 resolveDrawerActiveDetail 消除 A-\>B 首帧脏数据，将 onRunMutated 移入守卫通过后，复制定时器绑定当前 run 上下文。

# **11.3 二轮复审收口与三轮终审闭环（H-03 / M-05 / L-06）**

* 三阶段停机强不变量与 SQLite 关闭门控（H-03）：  
  * notify.Dispatcher 与 cron.Scheduler 均导出 ErrShutdownIncomplete 并引入与 workerCtx 解耦、可被停机强中断的 persistCtx/persistCancel（取代不可被停机强取消的裸 context.WithoutCancel）。  
  * Shutdown 升级为三阶段：Phase 1 停收并有界排空队列/任务 \-\> Phase 2 中止慢 HTTP / 并发 CancelRun 并给予优雅落库窗口 \-\> Phase 3 调用 persistCancel() 强中断阻塞在 SQLite WAL 写锁中的持久化并等待退出确认（覆盖 SQLite busy\_timeout=5s）。仅当外部 Store 彻底无视 ctx 取消导致协程仍存活时返回 ErrShutdownIncomplete。  
  * cmd/server/main.go 统一经 executeOrderedShutdown 按 HTTP \-\> Cron \-\> apiSrv/execBus/upgradeMgr/releaseSyncer/orch/triage \-\> Notify \-\> Hub/Broker \-\> SQLiteStore 顺序关闭；一旦 Cron 或 Notify 返回 ErrShutdownIncomplete，记录 logger.Error、跳过 st.Close() 并返回非零错误退出进程（os.Exit(1)），彻底消灭 database is closed 竞态。  
* 移动端 \<768px 44px 触控底线清零（M-05）：移除 TriageRunsTab.tsx「查看全部任务」按钮的 sm:min-h-0 并同步清零 ServiceTokensSection.tsx（4 处）与 TriageHandoffCard.tsx（2 处）的存量 sm:min-h，Phase 3A 改动全部 9 个 .tsx 文件 sm:min-h 为 0 命中，Chromium 无头实测 640px 与 767px 视口均为 44px、768px 起进入 md: 断点。  
* 启动孤儿清理推进熔断与告警闭环（L-06）：新增 TriageRepository.MarkOrphanedRunningAsFailedDetailed，在单次 WithTx 事务内原子标记孤儿执行/运行失败并推进所属 cron\_triage\_jobs.consecutive\_failures；满 5 次原子置 enabled=0、next\_run\_at=NULL、last\_error='circuit\_breaker\_paused'，cmd/server/main.go 在 notifyDispatcher 启动后经 emitOrphanedCronCircuitBreakerAlerts 真实派发含受信 Origin triage\_url 的 cron\_triage.alert。同时 executeJob panic 恢复路径已路由至 handleJobFailure 计入连续失败。

# **11.4 三轮终审门禁实测留痕（HEAD \= 3ef8a063b0a3432c5a6604fffed1af91cdd8c114）**

* 干净基线与禁改核验：git status \--short 为空；相对 v1.9.0，go.mod、go.sum、internal/protocol/、cmd/agent/、internal/agent/、internal/guard/l3/、internal/server/ai/prefix\_stability\_test.go 全部 0 改动；AGENTS.md 三项静态红线全部 0 命中；migrations.go 相对二轮基线零篡改。  
* 双端实测门禁（基于 git archive HEAD 584/584 逐文件校验的 WSL2 Linux ext4 隔离副本）：  
  * go test \-race \-count=1 ./...：27/27 有测试包 PASS，0 FAIL / 0 DATA RACE（196s）；  
  * go test \-race \-count=20 ./internal/server/notify/... ./internal/server/cron/...：20/20 零抖动 PASS，0 FAIL / 0 DATA RACE；  
  * cd web && npm test && npm run build：223/223 tests（58 suites）PASS，tsc \--noEmit && vite build 通过；  
  * CGO\_ENABLED=0 go build \-tags embed\_web ./cmd/server & CGO\_ENABLED=0 go build ./cmd/agent：双端静态 ELF 通过，web/dist 与内嵌 FS 逐文件 SHA-256 校验 EMBEDDED\_FILES=3 DIST\_FILES=3 MISMATCH=0。  
* 最终裁决：19/19 发现项全部 CLOSED，P3A-01～P3A-08（8/8）全部 CLOSED，正式签发 v1.10.0。