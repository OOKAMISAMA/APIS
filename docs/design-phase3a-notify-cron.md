# **APIS Phase 3A 设计规范：事件通知总线与定时只读巡检**

| 文档属性 | 内容 |
| :---- | :---- |
| 项目代号 | APIS |
| 目标版本 | v1.10.0（Phase 3A：Webhook 事件通知总线 \+ Cron 定时只读巡检 \+ MCP 巡检只读洞察） |
| 前置基线 | APIS v1.9.0（提交 14ecc2392515534fb8de5bf21eadcae8ddcc8ade，Schema Migration 016\_triage\_runs\_and\_executions） |
| 建议仓库落盘路径 | docs/design-phase3a-notify-cron.md |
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

## 11. 与 v1.9.0 代码基线对齐注记

本节基于仓库真实 v1.9.0 代码基线（代码签发提交 `14ecc2392515534fb8de5bf21eadcae8ddcc8ade`；当前本地 `HEAD` 为 `b4732b190901ab2b8d08c7d6219f32974e6ad9c0`，其上仅追加 `11be02f`、`b4732b1` 两个纯 `docs/` 文档与发版说明提交，Go/TypeScript 业务代码与 `14ecc239` 完全一致）逐项核对符号、结构体字段与接线钩子，明确 Phase 3A Lane 1～4 的唯一实现映射口径，不改变第 1～10 节任何业务与安全语义。

### 11.1 SQLite Migration 017 与存储层（`internal/server/store/`）

* **迁移基线确认**：`internal/server/store/migrations.go` 当前最新迁移确认为 `version: 16`、`name: "016_triage_runs_and_executions"`。
* **`migration` 结构与 `Migrate` 单连接开关实现口径**：
  * 现有 `migration` 结构体包含 `version int`、`name string`、`stmts []string`、`afterFn func(ctx context.Context, tx *sql.Tx) error`，新增 `disableForeignKeys bool`。
  * `OpenSQLite`（`sqlite.go`）将连接池固定为 `db.SetMaxOpenConns(1)`、`db.SetMaxIdleConns(1)`，且默认已执行 `PRAGMA journal_mode=WAL` 与 `PRAGMA foreign_keys=ON`。
  * 现有 `(*SQLiteStore).Migrate` 通过 `s.WithTx` 执行迁移，而 `WithTx` 直接调用 `s.db.BeginTx` 无法在事务内变更 `PRAGMA foreign_keys`。因此当 `m.disableForeignKeys == true` 时，`Migrate` 必须走独立单连接分支（不复用 `s.WithTx`）：
    1. `conn, err := s.db.Conn(ctx)` 并 `defer conn.Close()`；
    2. 在事务外执行 `conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF;")`；
    3. 立即注册 `defer` 使用 `context.WithoutCancel(ctx)`（配短超时）强制在 `conn` 上执行 `PRAGMA foreign_keys = ON;`，并将恢复失败错误合并至返回值（由于 `MaxOpenConns(1)`，严禁遗留 `foreign_keys=OFF` 状态回到连接池）；
    4. 在同一 `conn` 上 `tx, err := conn.BeginTx(ctx, nil)`，顺序执行 `m.stmts` 与 `m.afterFn`；
    5. 提交前在事务内执行 `tx.QueryContext(ctx, "PRAGMA foreign_key_check;")`，读到任意违例行立即 `tx.Rollback()` 并报错；
    6. 写入 `schema_migrations` 记录后 `tx.Commit()`。
* **Store 常量与符号对齐**：
  * 规范 5.2 节所述 `store.Models` 实际位于 `internal/server/store/models.go`（包名 `store`），沿用既有前缀风格（`ServiceTokenIDPrefix = "st_"`、`ExternalExecutionIDPrefix = "ext_"`、`TriageRunIDPrefix = "trg_"`、`TriageExecutionIDPrefix = "tex_"`、`SkillIDPrefix = "skill_"`）新增 `NotificationChannelIDPrefix = "nch_"`、`NotificationDeliveryIDPrefix = "ndl_"`、`CronJobIDPrefix = "crn_"`。
  * 新增 `ServiceTokenCapCronRead = "cron:read"` 并仅加入 `IsValidServiceTokenCapability` 允许白名单，不加入默认创建能力集。
  * 新增 `TriageOriginCron TriageOriginKind = "cron_triage"`（同步更新 `TriageOriginKind.IsValid()`）与 `TriageSeverity` 枚举（`""` / `"healthy"` / `"warning"` / `"critical"`），并同步扩展 `TriageRun`、`TriageRunFilter`、`TriageRunFinishParams` 与 `sqlite_triage.go`（`triageRunSelectColumns`、`CreateRun`、`FinishRun`、`ListRuns`）。
* **节点删除事务联动**：`internal/server/store/sqlite_repos.go` 中 `(*sqliteNodeRepo).Delete` 已在同一 `WithTx` 事务内串行执行 `DELETE FROM nodes`、`removeNodeFromServiceTokenScopesTx` 与取消 `pending_approval` 的 `external_executions`；Lane 1 直接在该事务内追加 `pruneNodeFromCronTriageJobsTx`（清理 `cron_triage_jobs.node_ids_json`，若启用中任务剩余节点为空则自动置 `enabled = 0`、`last_error = "all_nodes_deleted"`）。

### 11.2 出站 SSRF 防护与加密器（`internal/server/ai/netguard/` & `internal/server/store/crypto.go`）

* **已核对 `netguard` 导出符号**：`netguard.PolicyStrict`、`netguard.Allowlist`、`netguard.ParseAllowedPrivateHosts` / `ParseAllowedPrivateHostsCSV`、`netguard.ClientOptions`、`netguard.SafeRoundTripper`、`netguard.NewSafeRoundTripper`、`netguard.NewSafeHTTPClient`、`netguard.DisableRedirects` 均已就绪。
* **关键策略差异对齐（`ProviderType` 与 HTTPS 校验）**：
  * 在 `netguard/policy.go` 中，`Validator.ValidateTargetURL` 调用的 `requiresHTTPSByPolicy` 对非 `isLocalCapableProvider()` 的 provider（包括零值 `ProviderType == ""`）在 `PolicyStrict` 下会强制要求 HTTPS（除非 `allowlist.MatchesHostPort(host, port)` 直接命中 URL 字面主机）。若用户仅在 `allowed_private_cidrs` 填写内网 CIDR（如 `10.0.0.0/8`）而 Webhook 目标为内网域名 `http://bark.internal/push`，传空 `ProviderType` 会在 DNS 解析之前就被误判 `ErrHTTPSRequired`。
  * 核实 `policy.go` 与 `client.go` 全链路：当 `ClientOptions{Policy: netguard.PolicyStrict, ProviderType: store.ProviderTypeOpenAI, Allowlist: parsedAllowlist, RequireHTTPS: false, Timeout: 10 * time.Second}` 时：
    * `ValidateTargetURL` 仅按显式 `RequireHTTPS` 判定协议，允许公网/内网 `http` 与 `https` 进入 DNS 解析；
    * `ValidateResolvedIP` 在 `case PolicyStrict:` 下**完全不豁免私网**（仅允许显式命中 `Allowlist` 的内网目标，Layer 1 IMDS/link-local/unspecified/multicast/reserved 与元数据主机名/非规范数字 IP 始终永久硬阻断）；
    * 代理路径本地 DNS 解析失败时，因 `Policy == PolicyStrict` 同样保持 fail-closed。
  * 规范 3.4 节示例中的 `AllowedPrivateHosts: parsedCIDRs` 对应 `ClientOptions.AllowedPrivateHosts []string`（若已预解析为 `*netguard.Allowlist` 则传 `ClientOptions.Allowlist`，其优先级高于 `AllowedPrivateHosts`）；Webhook 渠道配置接口应额外使用 `netip.ParsePrefix` 严格限制 `allowed_private_cidrs` 仅接受合法 CIDR 项。
* **3xx 禁止重定向返回值语义**：`netguard.NewSafeHTTPClient` 已挂载 `CheckRedirect: netguard.DisableRedirects`，而 `DisableRedirects` 返回 `http.ErrUseLastResponse`——Go `http.Client.Do` 会返回 `(resp, nil)` 且 `resp.StatusCode` 为 `3xx`。因此 `internal/server/notify/sender.go` 在收到 `resp.StatusCode >= 300 && resp.StatusCode < 400` 时**必须显式判定为重定向拦截失败且不重试**（并关闭响应体）。
* **凭据加密器对齐**：`internal/server/store/crypto.go` 的 `*store.Encryptor` 提供 `Encrypt(plaintext string) (string, error)` 与 `Decrypt(encoded string) (string, error)`（AES-256-GCM，密文带 `v1:` 前缀），已在 `cmd/server/main.go` 与 `api.ServerConfig.Encryptor` 注入，通知模块直接复用即可。

### 11.3 Hub 状态钩子与 execbus 审批挂钩点（`internal/server/hub/` & `internal/server/execbus/`）

* **Hub 节点状态钩子对齐**：
  * `hub.Config.OnNodeStatus func(hub.NodeStatusEvent)` 已在 `cmd/server/main.go` 接线；`Hub.emitStatusEvents` 严格在释放 `h.mu` 与 `h.statusPersistMu` 后回调，符合锁外异步纪律。
  * **防元数据变更误报**：`hub.go` 的 `activateAuthenticatedNode` 在 `oldStatus != store.NodeStatusOnline || metaChanged` 时均会发射 `NodeStatusEvent`（即使 `OldStatus == NewStatus == online`）。通知侧消费 `NodeStatusEvent` 时**必须先过滤 `ev.OldStatus == ev.NewStatus`**，再按状态迁移规则（`online -> offline` / `relay_lost` 及可选恢复）执行防抖与非阻塞入队。
* **execbus 审批挂钩点对齐**：
  * `execbus.Config` 现有钩子为 `OnApprovalChanged func(ctx context.Context, execID string)`，它在 `ProposeExternal`（进入 `pending_approval`）、`ApproveExternal`、`RejectExternal`、`CancelExternal` 四个状态变迁处均会触发（目前由 `api.NewExternalApprovalChangeHandler` 用于刷新 SSE 待审批计数）。
  * 为精准在 `apis_oob` 初次进入 `pending_approval` 时触发一次 `external_approval.pending` 通知且避免二次查库竞态，推荐在 `execbus.Config` 保留 `OnApprovalChanged` 零改动的前提下，新增可选钩子 `OnApprovalPending func(ctx context.Context, exec *store.ExternalExecution)`，在 `ProposeExternal` 落库成功且释放全部锁后传入 `cloneExternalExecution(execRec)` 触发非阻塞通知入队。

### 11.4 自主排障内核符号与接口对齐（`internal/server/triage/`）

| 规范描述符号 | v1.9.0 真实代码符号与路径 | Phase 3A 对齐实施说明 |
| :---- | :---- | :---- |
| `triage.Limiter` | `triage.ConcurrencyLimiter`（`internal/server/triage/limiter.go`，由 `(*Engine).Limiter()` 暴露） | 扩展 `*ConcurrencyLimiter` 增加 `cron` 计数、`maxCron`（默认 `DefaultMaxCronRuns = 1`）、`cronReserveGlobalMargin`（默认 `CronReserveGlobalMargin = 1`）及 `TryAcquireCron() (func(), error)`；`LimiterSnapshot` 同步增加 `Cron int` |
| `MaxGlobalRuns = 4` | `triage.MaxConcurrentGlobal = 4`（`internal/server/triage/types.go`） | 保持既有常量名 `MaxConcurrentGlobal = 4` 不改名；`TryAcquireCron` 要求 `l.global < l.maxGlobal - l.cronReserveGlobalMargin`（默认 `< 3`）且 `l.cron < l.maxCron`（默认 `< 1`），否则返回新增哨兵 `ErrCronConcurrencyDeferred` |
| `OriginCronTriage` | `triage.OriginKind` 为 `store.TriageOriginKind` 别名（`types.go`） | 在 `store/models.go` 新增 `TriageOriginCron = "cron_triage"`，在 `triage/types.go` 重导出 `OriginCronTriage = store.TriageOriginCron` |
| `triage.Engine` 入口 | `(*Engine).Run(ctx, RunRequest) (*RunResult, error)` 与 `(*Engine).Delegate(ctx, RunRequest, waitMS)`（无 `StartAsync`） | `RunRequest` 新增 `CronJobID string`；`RunResult` 新增 `Severity store.TriageSeverity`；`validateAndNormalizeRequest` 与 `prepareRun` 针对 `OriginCronTriage` 路由至 `TryAcquireCron()` 并执行 `max_steps`（1..10 默认 6）与 `timeout_sec`（15..180 默认 120）预算校验；`cron.Scheduler` 在受控执行协程内调用 `Engine.Run` |
| `prompts.go` 提示与解析 | `BuildSubagentSystemPrompt(globalContext, nodes, preloadedSkills, remainingEnabledSkills)`；`ExtractStructuredReport(raw) (string, []SuggestedAction)` | 为保持既有单测 100% 兼容，不破坏旧函数签名；新增 `BuildSubagentSystemPromptForOrigin(origin, ...)`（仅 `OriginCronTriage` 追加 `severity` 输出约束，其余 origin 字节级一致）与 `ExtractStructuredReportWithSeverity(raw) (string, []SuggestedAction, store.TriageSeverity)`，并在 `OriginCronTriage` 缺失/非法 `severity` 时强制 Fail-Safe 降级为 `warning` |
| Critical 自动 Handoff | `store.Triage().HandoffRun(ctx, store.TriageHandoffParams{...})`（payload 构造目前位于 `api/triages.go`） | 为保持单向包依赖（禁止 `cron -> api` 循环引用），通过 `cron.Config` 注入只读回调（如 `AutoHandoff func(ctx context.Context, triageRunID string) (string, error)`）或将 `TriageHandoffBuildPayload` 纯内存构造函数抽至 `triage` 包供 `api` 与 `cron` 共享 |

### 11.5 MCP 能力前置、深链 URL 与路由域隔离对齐（`internal/server/mcp/` & `internal/server/api/`）

* **MCP 能力校验前置确认**：
  * `internal/server/mcp/tools.go` 已存在 `requireToolCapability(tok *store.ServiceToken, toolName string) error`、`VisibleToolsForToken`、`isKnownToolName` 与 `(*Handler).invokeTool`；`internal/server/mcp/protocol.go` 已定义 `mcp.CodeCapabilityForbidden = "CAPABILITY_FORBIDDEN"`。
  * `(*Handler).invokeTool` 已严格按 `isKnownToolName -> requireToolCapability -> decodeToolArgs -> service.*` 顺序执行；新增 `ToolNameListCronJobs = "apis_list_cron_jobs"` 与 `ToolNameListCronRuns = "apis_list_cron_runs"` 时在 `requireToolCapability` 中要求 `cron:read || audit:read`（与 `apis_get_exec_status` / `apis_get_triage_status` 模式一致），并复用 `VisibleToolsForToken` 既有 ASCII 升序排序输出。
* **可信深链 URL 统一构造**：
  * `mcp.Service`（`service.go`）已提供 `BuildApprovalURL(ctx, execID)`（`/audit?tab=external-approvals&approval=<id>`）与 `BuildTriageURL(ctx, triageID)`（`/audit?tab=triage&run=<id>`），其 `ApprovalBaseURL` 回调由 `api.(*Server).deriveExternalBaseURL(ctx)` 注入（严格归一化受信 Origin，绝不读取不可信请求 `Host` 头）。
  * `notify.Dispatcher` 与 `cron.Scheduler` 构造 `approval_url`、`triage_url`、`handoff_url`（`/workbench?session=<id>`）与 `nodes_url`（`/nodes`）时，应注入同一受信 `BaseURLResolver func(ctx context.Context) string`，保持全平台深链口径与安全基线一致。
* **路由域物理隔离确认**：
  * `internal/server/api/auth_service_token.go` 的 `isExternalAgentAPIPath` 仅将 `/api/v1/mcp`、`/api/v1/mcp/*` 与 `/api/v1/external/*` 划入 External Agent 域。
  * 新增的 `/api/v1/notifications/*` 与 `/api/v1/cron-jobs/*` 自动归属 Web Admin 域（携带 `apis_st_` 自动拦截返回 `403 SERVICE_TOKEN_FORBIDDEN_ON_ADMIN_ROUTE`）；新增的 `/api/v1/external/cron-jobs` 与 `/api/v1/external/cron-runs` 自动归属 External Agent 域（携带 Web Cookie/JWT 自动拦截返回 `403 WEB_SESSION_FORBIDDEN_ON_EXTERNAL_ROUTE`）。
* **前端挂载点确认**：`web/src/pages/settings/SettingsPage.tsx`（含 `OpsSkillsSection.tsx`、`ServiceTokensSection.tsx`）与 `web/src/pages/audit/AuditPage.tsx`、`TriageRunsTab.tsx`、`TriageRunDrawer.tsx` 均与第 7 节路径完全一致。

### 11.7 DSH 一轮红队审计整改记录（`C-01`、`H-01`～`H-03`、`M-01`～`M-07`、`L-01`～`L-08`）

针对 `docs/security-audit-phase3a-v1.10.0.md`（基线 `HEAD = 62d2531fcf5dac9c6072f87e984e33ce3d555671`）一审全部阻断项与测试抖动，完成一次性彻底整改并将全部对抗探针固化为仓库自动化回归测试：

1. **脱敏无环化与短密钥保护（C-01 / L-02）**：
   * `internal/server/notify/redact.go`：`MaskURL` 在 `url.Parse` 失败或空主机时直接返回固定占位符 `"[REDACTED_INVALID_URL]"`，彻底切断 `MaskURL ↔ RedactText` 互递归环路；`collectURLSecrets` 与 `reQuerySecret` 对全部敏感 query 参数（`token`/`access_token`/`secret`/`sign`/`signature`/`sig`/`key`/`api_key`/`apikey`/`password`/`auth`）无论值长度一律脱敏；`expandSecretCandidates` 不再对显式传入的 `< 3` 字节 secret 静默跳过；通知渠道 `POST`/`PUT` 强制校验非空 `secret` 最小长度 8 字节。
2. **IPv6 元数据与过渡前缀硬拦截 + 禁用隐式系统代理（H-01 / M-01 / L-01 / M-02 / L-07）**：
   * `internal/server/ai/netguard/policy.go`：Layer 1 永久硬拦截新增 GCP IPv6 元数据（`fd20:ce::254/128`）、OCI IPv6 元数据（`fd00:c1::a9fe:a9fe/128`）、NAT64（`64:ff9b::/96`、`64:ff9b:1::/48`）、6to4（`2002::/16`）、Teredo（`2001::/32`）及非 `::1` 的 IPv4-compatible IPv6（`::/96`）。
   * `internal/server/notify/sender.go`：构造 `netguard.ClientOptions` 显式设置 `ProxyFunc: func(*http.Request) (*url.URL, error) { return nil, nil }`，禁用隐式 `HTTP_PROXY`/`HTTPS_PROXY` 代理，强制走 IP 锁定直连防 DNS 重绑定 TOCTOU。
   * `internal/server/notify/types.go` & `internal/server/api/notifications.go`：`allowed_private_cidrs` 严格限定 IPv4 `>= /8` 私网/回环/CGNAT 与 IPv6 `>= /8` ULA/回环段，拒绝 `0.0.0.0/0`、`::/0` 与公网段；`debounce_sec` 缺省默认 `300`，显式传入严格校验 `60..3600`（拒绝 `0`）；`PUT` 修改 `channel_type` 时必须提供新非空 `target` 且未提供新 `secret` 时显式清空旧 `secret`。
3. **Cron 状态字段级原子写、删除围栏、严重度严格门禁与调度语义（H-02 / M-06 / M-07 / L-04 / L-05 / L-06 / L-08）**：
   * `internal/server/store/sqlite_cron.go` & `repository.go`：`Update` 改造为纯配置更新（不回写 `enabled`、`consecutive_failures`、`last_error`、`last_run_*`；仅 `cron_expr`/`timezone` 变化时重算 `next_run_at`，仅 `node_ids_json` 变化时清理陈旧 `last_run_*`）；新增字段级原子方法 `AdvanceNextRun`、`RecordSkippedRun`、`RecordRunCompleted`、`RecordRunFailureAndMaybeBreak`、`RecordRunCanceled`、`DisableJobWithError`；`SetEnabled` 仅在 SQL 检测到 `enabled = 0 -> 1` 跃迁时清零失败计数。
   * `internal/server/cron/scheduler.go` & `api/cron.go`：新增 `FenceJob(id)`，删除严格执行 `FenceJob -> CancelJob -> Delete -> unfence`，`tryStartJob` 校验围栏并复核 DB 任务存在性与启用态；`executeJob` 捕获的 panic 路由至 `handleJobFailure` 计入连续失败与熔断；运行时表达式重解析失败自动禁用并发送 `cron_triage.alert`；`TriggerAsync` 未能在等待窗口内绑定 `triage_id` 时明确返回 `202` + `status: "queued"`。
   * `internal/server/cron/schedule.go`：DOM/DOW 通配按 Vixie Cron 语义判定以 `*` 开头（修正 `0 0 1 * */1`）；最小间隔校验扩大至连续 60 次触发并显式探测目标时区年内 DST 回拨跳变日。
   * `internal/server/triage/prompts.go` & `engine.go`：结构化报告改用严格 `json.NewDecoder` token 扫描，拒绝重复键及非精确小写 `"severity"` 键；`OriginCronTriage` 在 `completed` 且成功 L1 命令数为 `0` 时强制 Fail-Safe 降级为 `warning`；在 `triage/engine.go` 与 `mcp/service.go` 双重过滤 `node_id` 越界的 `suggested_actions`。
4. **两阶段有界停机排空与测试去抖动（H-03 & `notify_test.go:627`）**：
   * `internal/server/notify/dispatcher.go`：`Emit` 持 `stateMu` 校验 `stopped` 并执行非阻塞发送消除竞态；`Shutdown(ctx)` 执行两阶段排空（先关队列等待 `runWorker` 消费完剩余队列，仅在 `ctx` 到期时才 `workerCancel()` 中止在途慢 HTTP 并等待收尾窗口退出）。
   * `internal/server/cron/scheduler.go` & `cmd/server/main.go`：`Cron.Shutdown` 并发取消全部在途任务并受传入 `ctx` 约束；`main.go` 为 HTTP、Cron、Notify 分别配置独立 8s 停机预算，确保在 `st.Close()` 前所有后台 worker 已退出；`notify_test.go` 等待首条节点告警投递落库后再推进假时钟，彻底消除 `-race -count=20` 抖动。
5. **MCP Scope 零泄露与 SQL 级过滤（M-03 / L-03）**：
   * `internal/server/mcp/service.go` & `internal/server/store/sqlite_triage.go`：`ListCronJobs` 核验 `job.LastRunID` 对应 run 的 `node_ids` 严格属于 token scope，否则清零 `last_run_*`；`ListCronRuns` 下推 SQL 级 `json_each` Scope 子集过滤，消除 500 条内存扫描截断与越权/未知 ID 耗时差。
6. **前端竞态守卫、卸载永久 latch 与 `<768px` 44px 触控底线（M-04 / M-05）**：
   * `web/src/pages/audit/triageHelpers.ts`：`createLatestRequestGuard` 新增永久 `dispose()` latch 与 `resolveDrawerActiveDetail` 首帧防护；`NotificationChannelsSection.tsx`、`CronJobsTab.tsx`、`TriageRunDrawer.tsx` 补齐卸载 `dispose()`、mutation `cancelAll()` + mounted 校验 + 防双击重入锁、`onRunMutated` 守卫与复制 timer 守卫；全量将 Phase 3A 的 `sm:min-h-0`/`sm:min-h-[34px]` 对齐至 `md:` 断点并补齐节点行、关闭按钮、`AuditPage.tsx` 跳转链接与 `SafeMarkdown.tsx` 复制按钮在 `<768px` 下的 `44px` 热区。

### 11.8 DSH 二轮红队复审最终收口记录（`H-03` / `M-05` / `L-06`）

针对 `docs/security-audit-phase3a-v1.10.0_2.md`（基线 `HEAD = ff9dc692994ab02272fdc2726e39ac9fd6268b03`）二轮复审仅剩的 3 项未闭合发现，完成精准微补丁收口与双端回归固化（零修改已 CLOSED 的 16 项逻辑及全部禁改路径）：

1. **H-03 彻底闭合（三阶段停机强取消持久化 + 严禁活跃写协程存活时关闭 SQLite）**：
   * `internal/server/notify/dispatcher.go`：导出哨兵错误 `ErrShutdownIncomplete`；新增与 `workerCtx` 解耦的 `persistCtx` / `persistCancel`（派生自 `context.Background()`），`persistDelivery` 改用 `context.WithTimeout(d.persistCtx, defaultPersistTimeout)` 取代不可被停机强中断的裸 `context.WithoutCancel`；`Shutdown(ctx)` 升级为严格三阶段——Phase 1（关队列有界排空）、Phase 2（超时调用 `workerCancel()` 中止慢 HTTP/backoff 并给予 `2s` 优雅落库窗口）、Phase 3（调用 `persistCancel()` 强中断阻塞 DB 写并等待超过 SQLite `busy_timeout=5s` 的确认窗口直到 `workerDone` 关闭，仅当外部自定义 Store 彻底无视 `ctx` 取消导致 worker 仍存活时返回包装 `ErrShutdownIncomplete` 的错误）。
   * `internal/server/cron/scheduler.go`：导出哨兵错误 `ErrShutdownIncomplete`，同步引入可被停机强中断的 `persistCtx` / `persistCancel` 覆盖所有停机末期 DB 状态写回；`Shutdown(ctx)` 在 `ctx` 到期并并发 `CancelRun` 后调用 `persistCancel()` 中断阻塞持久化并等待全部协程彻底退出，仅当有协程拒绝退出时返回 `ErrShutdownIncomplete`。
   * `cmd/server/main.go`：消除重复 `cronScheduler.Shutdown` defer，统一由 `executeOrderedShutdown` 严格按 `HTTP → Cron → apiSrv/execBus/upgradeMgr/releaseSyncer/orch/triage → Notify → Hub/Broker → SQLiteStore` 顺序关闭；**强不变量守卫 `st.Close()`**——仅当 `CronShutdown` 与 `NotifyShutdown` 均未返回 `ErrShutdownIncomplete`（100% 确认后台写协程已退出）时才执行 `st.Close()`；若任一组件返回 `ErrShutdownIncomplete`，记录 `logger.Error`、**跳过 `st.Close()`** 并令 `run()` 返回非零错误退出进程，彻底根绝 `database is closed` 竞态。
   * 固化 DSH 同款双探针回归测试（`internal/server/notify/security_remediation_test.go`、`internal/server/cron/security_remediation_test.go`、`cmd/server/phase3a_h03_l06_test.go`）：覆盖「慢 HTTP + 外部 SQLite 连接持有 WAL `BEGIN IMMEDIATE` 写锁」断言 `workerAlive == false` 且 `st.Close()` 0 次 `database is closed`，以及「门控 Mock Store 无视 ctx 取消」断言返回 `ErrShutdownIncomplete` 且 `executeOrderedShutdown` 跳过 `st.Close()`。
2. **M-05 彻底闭合（Phase 3A 改动 `.tsx` 文件清零 `sm:min-h`）**：
   * 移除 `web/src/pages/audit/TriageRunsTab.tsx`「查看全部任务」按钮的 `sm:min-h-0`（修正为 `min-h-[44px] gap-1 border-blue-500/40 text-xs md:min-h-[28px]`），同步清零 `web/src/pages/settings/ServiceTokensSection.tsx`（4 处）与 `web/src/pages/workbench/components/TriageHandoffCard.tsx`（2 处）存量 `sm:min-h`，全部对齐至 `md:` 断点，确保 640–767px 视口全量保持 `>= 44px` 触控热区且 Phase 3A 改动 `.tsx` 检索 `sm:min-h` 为 **0 命中**。
3. **L-06 彻底闭合（启动孤儿清理原子推进 Cron 连续失败与熔断告警）**：
   * `internal/server/store/models.go`、`repository.go`、`sqlite_triage.go`：新增 `OrphanedCronBreakEvent` 与 `MarkOrphanedRunningAsFailedDetailed(ctx, reason, now, circuitBreakerThreshold)`（原 `MarkOrphanedRunningAsFailed` 委托调用保持零破坏兼容）；在单次 `WithTx` 事务内先查询 `status = 'running' AND origin_kind = 'cron_triage' AND cron_job_id != ''` 孤儿运行（按 `created_at ASC`），标记孤儿 `triage_executions` 与 `triage_runs` 为 `failed` 后，对涉及的每个 `cron_job_id` 原子递增 `consecutive_failures`、回写 `last_run_id` / `last_run_status = 'failed'` / `last_run_at` / `last_error`，并在达到阈值（5）时原子置 `enabled = 0, next_run_at = NULL, last_error = 'circuit_breaker_paused'` 并返回 `CircuitBroken = true`。
   * `cmd/server/main.go`：启动时调用 `MarkOrphanedRunningAsFailedDetailed(ctx, "server_restarted", now, cron.DefaultCircuitBreakerThreshold)`，并在 `notifyDispatcher` 启动后通过 `emitOrphanedCronCircuitBreakerAlerts` 对全部 `CircuitBroken == true` 的任务异步派发 `cron_triage.alert` 熔断暂停通知（附带受信 Origin 构造的 `triage_url`）。
   * 固化 `store` 事务单测与 `cmd/server` 端到端集成测试，验证 0→1 记失、4→5 原子熔断禁用及 `cron_triage.alert` 真实派发落库。


