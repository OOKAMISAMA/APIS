# APIS 会话缓存与渠道亲和架构设计文档

> **文档状态**：已全量完成（Step 1 & Step 2 均已实施并验收通过，随 APIS v1.3.0 发布）  
> **适用版本**：APIS v1.x（Go 1.23+ 纯 Go 服务端，零 CGO，`modernc.org/sqlite` + React 18 前端工作台）  
> **审计范围**：`internal/server/ai/*`、`internal/server/store/*`、`internal/server/api/*`、`cmd/server/main.go`、`web/src/pages/workbench/*`  
> **参考实现（只读对照）**：`pi/apps/p2/plugins/cache-warming/*`、`pi/packages/ai/src/cache-warming.ts`、`pi/apps/p2/plugins/prompt/*`、`pi/packages/durable/src/harness/prompt.ts`、`pi/packages/durable/src/harness/provider.ts`、`pi/apps/p2/plugins/rollups/*`、`pi/packages/durable/src/harness/compaction.ts`

---

## 1. 背景与核心目标

APIS 在多模型接入改造（`docs/designs/design-llm-providers.md`）后，已支持 5 套纯 Go Wire 协议驱动与 7 种供应商模式，但单次排障会话通常包含 **5～30 轮 ReAct 工具调用**，并伴随**人工 L2/L3 命令审批停顿**与**中途动态增删排查节点**。经 Step 0 全链路代码审计，当前实现存在以下核心瓶颈：

1. **Prompt 前缀每步击穿**：`BuildSystemPrompt` 直接把每秒/每心跳抖动的节点实时监控指标（CPU/MEM/DISK/Load1m）与节点在线状态拼入顶层 `SystemPrompt`，且每步重建。只要任意绑定节点上报一次心跳，上游 Prompt Cache（Anthropic / OpenAI / DeepSeek / Gemini）就会在最头部发生字节偏移并 **100% 级联失效**。
2. **渠道亲和键不可换路**：当前 `openai_responses`（含 Codex）与 `opencode_go` 直接使用裸 `session_id` 作为 `prompt_cache_key` / `session-id` / `x-opencode-session`，缺少代际版本号。一旦上游聚合网关或中转池将某 `session_id` 粘性路由到异常后端节点（持续 5xx / 529 / 超时），重试仍会被永久钉死在故障通道；同时 `openai_chat` 驱动尚未透传 `prompt_cache_key`。
3. **HTTP Transport 池化不均与局部泄漏**：`netguard.NewSafeRoundTripper` 未显式设置 `MaxIdleConnsPerHost`（回退为 Go 默认值 `2`），高并发多会话连接复用率低；`ModelFetcher` 与 `OpenAIResponsesDriver` 兜底路径每次调用均新建 `http.Client` / `http.Transport` 且未关闭空闲连接；`ClientFactory` 按 7 种 `ProviderType` 割裂为最多 14 个独立连接池且无 `Close()` 钩子。
4. **长会话缺少缓存友好的压缩机制**：当前无头部滑动窗口裁剪（避免反模式是好的），但也无任何上下文归档压缩能力，长排查会话会线性膨胀直至触发 `wire.ErrContextLength` 硬失败。
5. **工作台缺少缓存与亲和可观测性**：服务端仅将 `CacheReadTokens` / `CacheWriteTokens` 写入结构化日志，未持久化到会话维度，也未通过 REST / SSE 呈现到工作台顶栏。

### 设计目标

- **字节级前缀稳定**：同一会话内（未触发 Rollup 归档前），`SystemPrompt` 与 `Tools` 保持字节级不可变，历史消息严格 append-only，多步 ReAct 工具调用稳定命中上游 Prompt Cache（目标缓存命中率 `>= 75%`）。
- **实时态零损失**：节点上下线、`relay_lost`、实时指标与中途增删节点/修改上下文，通过**后置 Delta** 精确传达给模型，不破坏历史前缀。
- **弹性粘性亲和**：引入 `affinity_epoch` 派生亲和键 `<session_id>-e<epoch>`，正常时保持高粘性命中缓存，遇到上游粘性 5xx 故障时自动熔断递增代际换路，并支持工作台手动一键换路。
- **连接池收敛与零泄漏**：在严格保留 `netguard` SSRF 信任域隔离前提下，统一收敛共享 `TransportPool` 并调优 `MaxIdleConnsPerHost`。
- **双水位批量归档**：以非破坏性锚点 Rollup 替代破坏缓存的滑动窗口裁剪，保障长会话不断联且审计历史 100% 完整。

---

## 2. APIS 现有前缀不稳定性与亲和/池化瓶颈审计清单

### 2.1 前缀稳定性与上下文管理审计（精确到文件与函数）

| 编号 | 严重度 | 文件与函数（含行号） | 现存问题详述 | 对缓存 / 亲和的实际影响 |
| :--- | :---: | :--- | :--- | :--- |
| **A-1** | **P0** | `internal/server/ai/context.go`<br>`LoadSessionNodeContexts` (L76-149)<br>`BuildSystemPrompt` (L154-210) | `BuildSystemPrompt` 虽未包含 `time.Now()` 实时时间，但在 L181-187 写入实时 `n.Status` / `ConnectMode` / `ViaRelayNodeID`，更在 **L200-203 直接拼接实时心跳指标**（`CPU %.1f%%, MEM %.1f%%, DISK %.1f%%, Load1m %.2f`）；而 `LoadSessionNodeContexts` (L131-144) 每步都从 Hub 覆盖最新心跳值。 | **每次心跳必毁缓存**：Agent 数秒上报一次心跳，CPU/Load1m 小数位变动即改变 `SystemPrompt` 字节内容，导致 `System -> Tools -> Messages` 全链路 Prompt Cache 100% 级联失效。 |
| **A-2** | **P1** | `internal/server/ai/orchestrator.go`<br>`runLoop` (L777)<br>`SummarizeTurn` (L373)<br>`buildPromptMessages` (L1580-1612) | 每个 ReAct step 都调用 `buildPromptMessages(runCtx, sessionID)` 重新加载 `LoadGlobalContext`（L1581）与 `LoadSessionNodeContexts`（L1585）并实时拼装 `sysPrompt`，**会话表无 `system_prompt_snapshot` 冻结机制**。 | 管理员中途修改全局偏好（`global_context`）或节点备忘（`node_context`/名称/标签）会直接覆写顶部 `SystemPrompt`，瞬间击穿整条会话历史缓存。 |
| **A-3** | **P1** | `internal/server/api/sessions.go`<br>`handleReplaceSessionNodes` (L565-695)<br>`handleAddSessionNodes` (L697-805)<br>`handleRemoveSessionNode` (L807-856)<br>`writeSystemDividerMessage` (L279-292) | 中途增删节点时，既在 `messages` 尾部写入纯中文分割线（如 `— 已将节点 web-02 加入本次排障 —`，不含 `node_id`/IP/OS/`NodeContext`），又因 `session_nodes` 变更导致下一轮 `BuildSystemPrompt` 直接重写顶部节点列表。 | **前缀被直接改写**；且尾部 system 分割线缺少节点元信息，若冻结顶部 `SystemPrompt` 后不升级尾部 Delta，LLM 将不知道新加入节点的 `node_id` 与环境备忘。 |
| **A-4** | **P1** | `internal/server/ai/wire/anthropic_messages.go`<br>`anthApplyPromptCaching` (L677-717) | 3 个 `ephemeral` 断点分别打在 `system[last]`、`tools[last]` 和最后一个 `user` 消息最后一个可缓存块；**未支持 `ttl: "1h"` 选项**，且若在末尾追加动态实时态时不做断点隔离，会导致最后一个 `user` 断点反复失效。 | 当 `SystemPrompt` 含动态指标时 3 个断点全失效；即便静态化后，若动态尾部 Delta 混入最后一个持久化 block，也会令该轮写入的断点在下轮失效。 |
| **A-5** | **P1** | `internal/server/ai/wire/openai_chat.go`<br>`oaiChatBuildRequestPayload` (L583-648)<br>`oaiChatApplyHeaders` (L559-581) | `openai_chat` 驱动**完全未发送 `prompt_cache_key`**，除 OpenCode Go 的 `x-opencode-session` 外，也未支持通用渠道亲和头（如 `x-session-affinity` / `x-session-id`）。 | 使用 OpenAI 官方 Chat Completions 或多上游聚合中转网关（OneAPI/NewAPI/OpenRouter/Fireworks）时，缺少显式路由键，请求易被打散到不同推理副本导致缓存抖动。 |
| **A-6** | **P1** | `internal/server/ai/wire/openai_responses.go` (L412-430, L571, L587, L615)<br>`anthropic_messages.go` (L751-753)<br>`gemini_generate.go` (L212-216)<br>`openai_chat.go` (L576-580) | 所有亲和键/请求头均直接使用**裸 `req.SessionID`**（即永不变更的 `sess_xxx`），没有代际后缀，且 Orchestrator 遇到上游 `5xx`/`529`/`ErrUpstream` 直接报错结束无熔断换路。 | 一旦上游中转/负载均衡把某 `sess_xxx` 粘性路由到异常后端节点，用户重试仍携带相同键，被持续钉死在故障节点上。 |
| **A-7** | **P2** | `internal/server/ai/orchestrator.go`<br>`buildPromptMessages` (L1591-1611) | 全量拉取 `store.Messages().ListBySession` 直接送入 LLM，**无头部滑动窗口裁剪**（避免反模式），但**也无批量压缩归档机制**。 | 长会话上下文单调线性增长，达到模型上限时直接抛出 `wire.ErrContextLength` 中断排障。 |
| **A-8** | **核查通过（附注）** | `internal/server/store/sqlite_repos.go`<br>`ListNodes` (L480-508)<br>`ListBySession` (L602-626)<br>`internal/server/ai/client.go`<br>`ExecuteCommandTool` (L34-64) | 节点查询按 `ORDER BY added_at ASC, node_id ASC` 确定性排序；消息查询按 `ORDER BY created_at ASC, id ASC` 确定性排序；Go `encoding/json.Marshal` 对 `map[string]any` 按键字典序排序，**未发现因无序 map 遍历导致的序列化抖动**。但 `node.Tags` 直接沿用库中顺序未排序，建议快照前稳定化。 | 当前无 map 遍历乱序风险，但仍需纳入字节级前缀稳定性回归测试，并统一固化结构体序列化避免未来误引入非确定性字段。 |
| **A-9** | **附注（协议约束）** | `internal/server/ai/wire/transform.go`<br>`TransformMessages` (L80, L163-166)<br>`orchestrator.go` `SummarizeTurn` (L383-403) | 1. DeepSeek 跨用户轮次会剥离历史 `reasoning_content`（协议强制要求，同轮多步 ReAct 内 `lastUserIdx` 不变，前缀稳定）；<br>2. `SummarizeTurn` 不传 `Tools` 且追加临时 `RoleSystem` 指令，对 Anthropic 会改变 `tools` 块（但 `system` 块仍可命中）。 | 属于协议或功能预期边界，需在设计与测试中显式标注。 |

### 2.2 `netguard` / `ClientFactory` HTTP Transport 池化审计

| 编号 | 严重度 | 文件与函数（含行号） | 核查结论与瓶颈分析 |
| :--- | :---: | :--- | :--- |
| **T-1** | **P1** | `internal/server/ai/netguard/client.go`<br>`NewSafeRoundTripper` (L133-160) | `directTransport` 与 `proxyTransport` 设置了 `MaxIdleConns: 100`、`IdleConnTimeout: 90s`、`ForceAttemptHTTP2: true`，但**未设置 `MaxIdleConnsPerHost`（Go 默认值仅为 `2`）和 `MaxConnsPerHost`**。当多个排障会话并发访问同一上游 LLM API 或中转网关时，超过 2 条空闲连接在归还时即被关闭，造成频繁重建 TCP+TLS 连接。 |
| **T-2** | **P1** | `internal/server/ai/providers/factory.go`<br>`ClientFactory` (L79-80, L348-377) | 生产主路径（`cmd/server/main.go:195,209,244`）确实通过单例 `ClientFactory` 按 `ProviderType` 复用了 `*http.Client`（而非每次调用新建）；**但**按 7 种 `ProviderType` 分裂为最多 7 个 `SafeRoundTripper`（14 个 `http.Transport`），且**缺少 `Close()` / `CloseIdleConnections()`** 释放入口。 |
| **T-3** | **P1** | `internal/server/ai/providers/models.go`<br>`ModelFetcher.httpClientFor` (L235-245) | **每次调用 `FetchModels` 都会新建 `netguard.NewSafeHTTPClient(...)`**（内含 2 个新 `http.Transport`），用完既不缓存也不调用 `CloseIdleConnections()`，造成连接池碎片与空闲连接 goroutine 泄漏（驻留至 90s 超时）。 |
| **T-4** | **P1** | `internal/server/ai/wire/openai_responses.go`<br>`oaiRespResolveHTTPClient` (L380-387) | 当 `cfg.HTTPClient == nil` 时，每次 `StreamChat` 都调用 `netguard.NewSafeHTTPClient(...)` 新建 Transport 且不关闭；而另外 4 个驱动（`anthropic_messages.go:258`、`openai_chat.go:149`、`gemini_generate.go:218`、`ollama_chat.go:177`）则直接回退 `http.DefaultClient`（绕过 `netguard` SSRF 防护），双端行为不统一。 |
| **T-5** | **P2** | `internal/server/ai/orchestrator.go` (L157-167)<br>`internal/server/api/server.go` (L188-226)<br>`internal/server/ai/oauth/codex.go` (L263) | 当未外部注入时，`NewOrchestrator`、`api.NewServer` 与 `CodexOAuthManager` 各自独立创建 `ClientFactory` / `SafeHTTPClient`，无法共享同一个底层连接池与生命周期管理。 |

### 2.3 Store 与 API 现状审计

- **现有迁移版本**（`internal/server/store/migrations.go:16-118`）：
  - `version 1`：`001_init_schema`
  - `version 2`：`002_llm_providers_multi_protocol`
  - 下一迁移版本号准确对应 **`version 3`：`003_session_cache_affinity`**。
- **现有 `sessions` 表**（`migrations.go:50-58`）：仅含 `id`, `title`, `llm_provider_id`, `auto_mode_until`, `created_at`, `updated_at` 6 列，缺少前缀快照、亲和代际、缓存统计及 Rollup 锚点列。
- **并发写竞态隐患**（`internal/server/store/repository.go:32-42`、`sqlite_repos.go:421-439`）：`SessionRepository` 当前仅有全量 `Update(ctx, session)`。若后台推理完成后更新 `cache_stats_json` / `affinity_epoch` / `system_prompt_snapshot` 与前端同时修改标题/切换模型/开关 AutoMode 并发执行，全量 `Update` 会发生**覆盖丢更新**。必须参照 Migration 002 中 `LLMProviderRepository.UpdateOAuthTokens` 的设计，提供细粒度单职责原子更新方法。
- **API / SSE / 前端契约缺口**：
  - `SessionResponse`（`internal/server/api/sessions.go:55-64`）缺少 `affinity_epoch`、`affinity_key`、`cache_stats`、`prompt_frozen`、`rollup_state`。
  - `ai.Event`（`internal/server/ai/types.go:303`）已包含 `Usage *UnifiedTokenUsage`，但前端 `web/src/lib/sse.ts:71-95` 的 `SSEAIEventPayload` 尚未声明 `usage` 与缓存/亲和事件字段；`WorkbenchTopBar.tsx` 亦无缓存命中率与换路操作入口。

---

## 3. 参考仓库 `pi` 机制调研与可借鉴提炼

经只读核查本地参考仓库 `pi/`，提炼出以下 4 项可直接指导 APIS 改造的工程机制（均标注精确文件路径与行号）：

### 3.1 Cache Warming 机制与防烧钱护栏

- **参考文件**：
  - `pi/apps/p2/plugins/cache-warming/warmer.ts` (L1-136)
  - `pi/apps/p2/plugins/cache-warming/worker.ts` (L1-110)
  - `pi/packages/ai/src/cache-warming.ts` (L1-123)
- **核心机制拆解**：
  1. **触发时机**：挂接在 `GenerationTask.afterResponse` 钩子（`worker.ts:61-66`）；仅当上一次真实响应正常结束（非 `error`/`aborted`，`warmer.ts:67`）时启动/重置该会话的单一 warming 定时器（`warmer.ts:64-85`）。
  2. **TTL 刷新间隔**：`getPromptCacheTtlMs` 读取模型的缓存档位时长（`short`/`long`，`cache-warming.ts:55-62`）；`getCacheWarmingDelayMs` 计算刷新间隔为 **`min(ttlMs * 0.9, ttlMs - 10_000)`**（TTL 的 90% 且至少预留 10 秒安全余量，若 `ttlMs <= 10s` 则禁用，`cache-warming.ts:46-49`）。例如 Anthropic 5m TTL 对应 `270s`（4 分 30 秒）。
  3. **最大生命周期与隐式次数上限**：使用绝对时长上限控制，而非无界轮询：活跃流式期（等待工具/审批）`CACHE_WARMING_MAX_AGE_MS = 60 min`（`cache-warming.ts:31`），空闲期 `CACHE_WARMING_MAX_IDLE_AGE_MS = 30 min`（`cache-warming.ts:34`）；按 270s 周期折算，活跃期最多约 13 次、空闲期最多约 6 次。
  4. **零污染重放请求**：`getCacheWarmingRequestOptions`（`cache-warming.ts:78-80`）复用上一轮请求的 `model` 与 `messages`，仅覆写 `maxTokens: 1`、`disableContinuation: true`、`maxRetries: 0`；**结果绝不写入消息历史**，仅通过 `host.record` 记入 token 账单统计（`warmer.ts:108-116`, `worker.ts:48-53`）。
  5. **四重防烧钱与安全护栏**：
     - **期望收益经济学门控**（`evaluateCacheWarming`, `cache-warming.ts:83-107`）：
       $$\text{expectedSavings} = P_{\text{continue}} \times (\text{Cost}_{\text{miss}} - \text{Cost}_{\text{hit}}) - \text{Cost}_{\text{warm}}$$
       其中空闲期 $P_{\text{continue}} = 0.15$（`cache-warming.ts:43`），活跃期 $P_{\text{continue}} = 1.0$（`cache-warming.ts:95`），仅当 $\text{expectedSavings} \ge \$0.05$（`CACHE_WARMING_MINIMUM_EXPECTED_SAVINGS`, `cache-warming.ts:37`）才执行保活，彻底杜绝小上下文无意义烧钱。
     - **Anthropic 思考预算重放禁令**（`isCacheWarmingReplayable`, `cache-warming.ts:69-72`）：对于非 adaptive 的 budget-based thinking Claude 模型，`budget_tokens` 与 `max_tokens` 联动，强行传 `max_tokens: 1` 会改写缓存键并可能触发异常思考消耗，必须直接禁止 warming！
     - **刷新前前缀一致性与在途校验**（`worker.ts:30-47, 80-87`）：若已有新生成在途（`live?.generation !== undefined`）、模型被切换、或会话被压缩/重置导致当前消息不再以原请求为前缀（`startsWith`），立刻停止定时器。
     - **即时中止与错误静默**：新请求或会话关闭调用 `stop()` 立即 `clearTimeout` + `AbortController.abort()`（`warmer.ts:88-95`）；保活失败只记日志不中断主流程（`warmer.ts:117-120`）。

### 3.2 Prompt 静态前缀与动态上下文边界划分

- **参考文件**：
  - `pi/apps/p2/plugins/prompt/composer.ts` (L1-18)
  - `pi/apps/p2/plugins/prompt/environment.ts` (L1-131)
  - `pi/apps/p2/plugins/prompt/context-files.ts` (L73-219)
  - `pi/apps/p2/plugins/prompt/worker.ts` (L54-62, L348-379)
  - `pi/apps/p2/plugins/scope-prompt/worker.ts` (L1-46)
  - `pi/packages/durable/src/harness/prompt.ts` (L9-158)
  - `pi/packages/durable/src/harness/provider.ts` (L7-44)
- **可借鉴边界原则**：
  1. **静态资源事件驱动 + 排序确定性 + 指纹比对**：`context-files.ts:81,175` 对所有目录/文件显式 `localeCompare` 排序并拼接 `fingerprint`（L116-120, 218），`environment.ts:69-131` 通过变更监听更新而非每轮重算。
  2. **System 变更后置 Patch，绝不回改历史开头**：`prompt.ts` 的 `planSystemEntries`（L66-93）与 `planSections`（L122-142）将变更以**最小增量 `system` patch** 追加在消息流当前位置，绝不回头修改会话起始系统提示；**仅在发生 Compaction 出现新 `head` 锚点时**，顺势写出一次全新完整 baseline（L72-83）。
  3. **临时/单轮上下文走消息尾部携带**：`composer.ts:7-17` 仅在发送前展开用户消息；`scope-prompt/worker.ts:21-45` 将瞬时上下文绑定在单条请求尾部并消费即焚，绝不污染静态系统前缀。
  4. **独立持久化的 Provider 会话身份**：`provider.ts:7-44` 将上游 `ProviderDoc.sessionId`（UUIDv7）与业务 `conversationId` 解耦，印证了 APIS 引入 `affinity_epoch` 派生亲和键的合理性。

### 3.3 Rollups 调研实况与真正的上下文批量归档机制

- **实事求是核查说明**：经逐行查阅，`pi/apps/p2/plugins/rollups/`（`runner.ts` L1-192、`server.ts` L1-284、`worker.ts` L1-155）在 pi 中实际是**侧边栏会话聚合脚本（Sidebar Rollups）**插件，而非对话上下文压缩模块；但其中有两项工程思想可直接复用到 APIS：
  1. **按需读追踪 + SHA-256 指纹稳定化**（`runner.ts:71-92, 167-191`）及明确反模式警告：“不要读取 `now()` 否则每次刷新都会破坏缓存指纹”（`worker.ts:44`）；
  2. **按 `createdAt` + `id` 固定排序**（`runner.ts:61`），避免活跃度抖动引起重排。
- **pi 真正的上下文批量归档实现**：位于 **`pi/packages/durable/src/harness/compaction.ts` (L1-522)**，提供 4 项关键参考：
  1. **非破坏性锚点归档（`head: firstKept`）**（`compaction.ts:55-56, 471-477`）：不删除旧消息，追加摘要并记录 `firstKept` 锚点，保持审计历史完整。
  2. **原子工具调用组安全切点算法（`selectCut` / `isCandidate`）**（`compaction.ts:306-346`）：回溯累计 `keepRecentTokens`，严禁切在 `toolResult` 中间或劈开 `assistant(toolCall) -> toolResult` 配对。
  3. **真实 Usage + 增量估算混合水位计算（`estimateContext`）**（`compaction.ts:358-373`）：以最近一条 assistant 真实 `usage` 为锚点，仅对后续新增消息做轻量字符估算，免去引入重型 tokenizer。
  4. **摘要调用禁用缓存（`cacheRetention: "none"`）与旧工具输出预截断（`TOOL_RESULT_MAX_CHARS = 2000`）**（`compaction.ts:68, 186, 428`）：避免压缩请求产生多余 cache write 计费或撑爆摘要窗口。

---

## 4. Migration `003_session_cache_affinity` 增量方案与老会话兼容

### 4.1 SQLite 增量 DDL（`internal/server/store/migrations.go`）

延续 Migration `002_llm_providers_multi_protocol` 的零重建表原则，采用事务内 `ALTER TABLE sessions ADD COLUMN`，完全不破坏 `session_nodes`、`messages`、`command_executions` 的外键关系与既有索引：

```sql
-- Migration version: 3
-- Name: 003_session_cache_affinity

-- 1. 冻结的静态 System Prompt 文本快照（首次 LLM 推理时惰性冻结；空字符串表示尚未冻结/老会话）
ALTER TABLE sessions ADD COLUMN system_prompt_snapshot TEXT NOT NULL DEFAULT '';

-- 2. 快照基线元数据 JSON（记录 snapshot_ver、global_context_hash、已注入各节点静态属性 hash 等，用于精准计算最小 Delta）
ALTER TABLE sessions ADD COLUMN prompt_snapshot_meta_json TEXT NOT NULL DEFAULT '{}';

-- 3. 渠道亲和代际号（派生亲和键 <session_id>-e<epoch>；上游粘性 5xx 熔断或用户手动换路时单调递增）
ALTER TABLE sessions ADD COLUMN affinity_epoch INTEGER NOT NULL DEFAULT 0
    CHECK (affinity_epoch >= 0);

-- 4. 会话级缓存命中率与换路可观测统计 JSON（含累计/最近一轮 token、命中率、最近换路原因与时间、归档次数等）
ALTER TABLE sessions ADD COLUMN cache_stats_json TEXT NOT NULL DEFAULT '{}';

-- 5. 双水位批量 Rollup 归档锚点（指向第一条原样保留的 messages.id；为空表示尚未归档）
ALTER TABLE sessions ADD COLUMN rollup_anchor_message_id TEXT NOT NULL DEFAULT '';

-- 6. 最新一次批量 Rollup 产出的结构化运维检查点摘要正文（非破坏性归档，原始 messages 表零删改）
ALTER TABLE sessions ADD COLUMN rollup_summary_text TEXT NOT NULL DEFAULT '';
```

> **为什么不新建 `session_rollups` 独立表？**  
> APIS 定位为面向个人开发者的轻量化单文件 SQLite 平台，且每次 Rollup 均采用「增量折叠前序摘要 + 新归档区间」（参考 `pi/compaction.ts:78`："If the conversation starts with an earlier summary, preserve its information and fold the newer messages into it"），任意时刻每个会话只需维护 **1 个活跃归档锚点 + 1 份最新折叠摘要**，直接挂在 `sessions` 行上可做到单次主键读取零 JOIN，同时所有原始历史消息仍在 `messages` 表完整保留供 UI 展开与审计回溯。若未来需要多版本摘要历史，可在 `cache_stats_json` 或后续 Migration 004 扩展，当前保持极简收敛。

### 4.2 Go 模型与细粒度原子仓储接口（`internal/server/store/`）

#### `store.Session` 结构体扩展（`internal/server/store/models.go`）

```go
type Session struct {
	ID                     string
	Title                  string
	LLMProviderID          *string
	AutoModeUntil          *time.Time
	SystemPromptSnapshot   string
	PromptSnapshotMetaJSON string
	AffinityEpoch          int
	CacheStatsJSON         string
	RollupAnchorMessageID  string
	RollupSummaryText      string
	CreatedAt              time.Time
	UpdatedAt              time.Time
}
```

#### 5 套 Wire 驱动 `TokenUsage` 统一口径核实表（防 `CacheReadTokens` 双算）

经逐文件核查 `internal/server/ai/wire/` 全部 5 套驱动的原始响应解析逻辑，各上游协议对输入 Token 的统计口径存在根本差异（Anthropic 不含缓存，OpenAI / DeepSeek / Gemini 已含缓存），现以代码与文档硬性锁定 **`wire.TokenUsage` 统一语义**：

- **`InputTokens`**：**未命中缓存的普通输入 Token（Uncached Input）**，严格不包含 `CacheReadTokens` 与 `CacheWriteTokens`；
- **`CacheReadTokens`**：命中缓存读取的输入 Token；
- **`CacheWriteTokens`**：新建/写入缓存的输入 Token（目前仅 Anthropic 返回）；
- **`OutputTokens`**：模型输出 Token（Gemini 含 `thoughtsTokenCount`）；
- **辅助方法**：`wire.TokenUsage.TotalInputTokens() = max(0, InputTokens) + max(0, CacheReadTokens) + max(0, CacheWriteTokens)`，全链路计算 `LastContextTokens` 与 `LastHitRate = CacheReadTokens / TotalInputTokens()` 时一律调用该方法，**严禁对已含缓存的原始字段重复累加 `CacheReadTokens`**。

| Wire 驱动 | 解析函数与位置 | 上游原始字段及口径 | 归一化映射规则（硬性锁定） | 核实结论与加固点 |
| :--- | :--- | :--- | :--- | :--- |
| **`anthropic_messages`** | `anthMergeUsage`<br>`anthropic_messages.go` | `input_tokens`（**不含**缓存）<br>`cache_read_input_tokens`<br>`cache_creation_input_tokens`<br>`output_tokens` | `InputTokens = clamp0(input_tokens)`<br>`CacheReadTokens = clamp0(cache_read_input_tokens)`<br>`CacheWriteTokens = clamp0(cache_creation_input_tokens)`<br>`TotalTokens = TotalInputTokens() + OutputTokens` | 口径已为 Uncached Input；补充负值钳制，保留 `message_start` 与 `message_delta` 合并逻辑。 |
| **`openai_chat`** | `oaiChatParseUsage`<br>`openai_chat.go` | `prompt_tokens`（**已含**缓存）<br>`prompt_tokens_details.cached_tokens`（OpenAI）<br>`prompt_cache_hit_tokens`（DeepSeek）<br>`completion_tokens` | `cacheRead = cached_tokens \|\| prompt_cache_hit_tokens`<br>`InputTokens = max(0, prompt_tokens - cacheRead)`<br>`CacheReadTokens = cacheRead`<br>`CacheWriteTokens = 0` | 已执行 `prompt_tokens - cacheRead` 归一化为 Uncached Input；避免同时读取两个缓存别名导致双算。 |
| **`openai_responses`** | `oaiRespConsumeSSEStream`<br>`openai_responses.go` | `input_tokens`（**已含** `cached_tokens`）<br>`input_tokens_details.cached_tokens`<br>`output_tokens` / `reasoning_tokens` | `cached = clamp0(input_tokens_details.cached_tokens)`<br>`InputTokens = max(0, input_tokens - cached)`<br>`CacheReadTokens = cached`<br>`CacheWriteTokens = 0` | 已执行 `input_tokens - cached` 归一化为 Uncached Input；补充 `cached`/`outputTokens`/`reasoningTokens` 负值钳制及 `totalTokens <= 0` 回退。 |
| **`gemini_generate`** | `geminiConvertUsage`<br>`gemini_generate.go` | `promptTokenCount`（**已含** `cachedContentTokenCount`）<br>`cachedContentTokenCount` / `cacheTokensDetails`<br>`candidatesTokenCount` + `thoughtsTokenCount` | `cached = clamp0(cachedContentTokenCount \|\| sum(cacheTokensDetails))`<br>`InputTokens = max(0, promptTokenCount - cached)`<br>`CacheReadTokens = cached`<br>`OutputTokens = candidatesTokenCount + thoughtsTokenCount` | 已执行 `promptTokenCount - cached` 归一化为 Uncached Input；全量无双算风险。 |
| **`ollama_chat`** | `StreamChat`<br>`ollama_chat.go` | `prompt_eval_count`（无缓存细分字段）<br>`eval_count` | `InputTokens = clamp0(prompt_eval_count)`<br>`OutputTokens = clamp0(eval_count)`<br>`CacheReadTokens = 0`, `CacheWriteTokens = 0` | 本地 KV Cache 不上报命中 Token，语义等价于 Uncached Input，`TotalInputTokens() == InputTokens`。 |

#### `SessionCacheStats` 结构（序列化存入 `cache_stats_json`）

```go
type SessionCacheStats struct {
	Version               int        `json:"v"`
	Requests              int        `json:"requests"`
	CacheHitRequests      int        `json:"cache_hit_requests"`
	TotalInputTokens      int64      `json:"total_input_tokens"`       // 未命中缓存的普通输入 token（Uncached Input）
	TotalCacheReadTokens  int64      `json:"total_cache_read_tokens"`  // 命中缓存读取 token
	TotalCacheWriteTokens int64      `json:"total_cache_write_tokens"` // 写入缓存 token
	TotalOutputTokens     int64      `json:"total_output_tokens"`
	LastInputTokens       int        `json:"last_input_tokens"`        // 最近一轮 Uncached Input
	LastCacheReadTokens   int        `json:"last_cache_read_tokens"`
	LastCacheWriteTokens  int        `json:"last_cache_write_tokens"`
	LastContextTokens     int        `json:"last_context_tokens"`      // 最近一轮总输入上下文体积 = usage.TotalInputTokens()（绝不双算 CacheReadTokens）
	LastHitRate           float64    `json:"last_hit_rate"`            // cache_read / usage.TotalInputTokens()
	AvgHitRate            float64    `json:"avg_hit_rate"`             // total_cache_read / (total_input + total_cache_read + total_cache_write)
	LastProviderType      string     `json:"last_provider_type,omitempty"`
	LastModelID           string     `json:"last_model_id,omitempty"`
	LastEpochBumpReason   string     `json:"last_epoch_bump_reason,omitempty"` // "upstream_5xx" | "manual_rotate" | "rollup_reset"
	LastEpochBumpedAt     *time.Time `json:"last_epoch_bumped_at,omitempty"`
	RollupCount           int        `json:"rollup_count,omitempty"`
	LastRollupAt          *time.Time `json:"last_rollup_at,omitempty"`
	WarmingCount          int        `json:"warming_count,omitempty"`
}
```

#### 新增细粒度原子更新方法（`internal/server/store/repository.go`）

为防止后台推理更新缓存统计 / 换路与前台修改标题 / 切换模型 / AutoMode 并发写 `sessions` 发生丢更新，在 `SessionRepository` 增加列级原子更新方法（原 `Update` 仅更新 `title`、`llm_provider_id`、`auto_mode_until`、`updated_at`，**绝不覆写缓存与亲和列**）：

```go
type SessionRepository interface {
	// ... 现有方法保持不变 ...

	// FreezePromptSnapshot 原子写入冻结的静态前缀快照与元数据（仅当未冻结或强制刷新时）。
	FreezePromptSnapshot(ctx context.Context, id, snapshot, metaJSON string, updatedAt time.Time) error

	// UpdatePromptSnapshotMeta 原子更新已同步 Delta 的元数据指纹（不改动 system_prompt_snapshot 本体）。
	UpdatePromptSnapshotMeta(ctx context.Context, id, metaJSON string, updatedAt time.Time) error

	// BumpAffinityEpoch 原子执行 affinity_epoch = affinity_epoch + 1 并返回新代际值，同时更新统计中的换路原因。
	BumpAffinityEpoch(ctx context.Context, id string, cacheStatsJSON string, updatedAt time.Time) (newEpoch int, err error)

	// UpdateCacheStats 原子更新会话级 cache_stats_json。
	UpdateCacheStats(ctx context.Context, id, cacheStatsJSON string, updatedAt time.Time) error

	// UpdateRollupState（Step 2 实现）原子更新双水位归档锚点、摘要文本及同步刷新的静态前缀快照；
	// 当 bumpAffinityEpoch == true（即当前渠道 SupportsAffinityRouting() == true）时，
	// 事务内顺势执行 affinity_epoch = affinity_epoch + 1，并在 cacheStatsJSON 中记录 last_epoch_bump_reason = "rollup_reset"。
	UpdateRollupState(ctx context.Context, id, anchorMsgID, summaryText, newSnapshot, newMetaJSON, cacheStatsJSON string, bumpAffinityEpoch bool, updatedAt time.Time) error
}
```

### 4.3 老会话平滑兼容方案

| 存量老会话状态 | 迁移后列值 | 首次恢复 / 继续排查时的运行时行为 |
| :--- | :--- | :--- |
| **已有历史消息、尚未冻结快照的老会话** | `system_prompt_snapshot = ''`<br>`prompt_snapshot_meta_json = '{}'`<br>`affinity_epoch = 0`<br>`cache_stats_json = '{}'`<br>`rollup_anchor_message_id = ''` | 1. 收到新消息 / `ContinueTurn` / `SummarizeTurn` 时，检测到 `system_prompt_snapshot == ""`；<br>2. 自动执行**一次惰性冻结**：按当前 `GlobalContext` + 绑定节点静态基线构建 `StaticSystemPrompt` 并落盘 `FreezePromptSnapshot`；<br>3. 该轮及之后所有轮次即享受完整静态前缀缓存；历史 `messages` 行（含 `blocks_json == ""` 的更老消息）100% 沿用现有 `reconstructLegacyMessage` 兼容逻辑。 |
| **已创建但尚未发过消息的空会话** | 同上 | 用户在发首条消息前反复增删节点或修改全局偏好，均不会提前锁死快照；直到**首条消息真正进入 LLM 推理时**才惰性冻结最终初始基线。 |
| **已有 `affinity_epoch = 0` 的老会话** | `affinity_epoch = 0` | 派生亲和键为 `<session_id>-e0`；API 返回 `affinity_epoch: 0`，前端展示正常且兼容旧客户端忽略新增字段。 |
| **`cache_stats_json = '{}'`** | 空 JSON 对象 | 反序列化容错为空统计对象，前端展示「暂无缓存数据（首轮建缓存后生效）」，不会出现 `NaN%` 或除以零。 |

---

## 5. 冻结静态前缀 vs 动态后置 Delta 改造方案

### 5.1 静态前缀与动态上下文的严格分层边界

```mermaid
flowchart TB
    subgraph FrozenPrefix["L0 冻结静态前缀（会话内字节级不可变，仅在首次推理/Rollup 边界写入）"]
        S1["1. 核心安全与非交互执行规范\n(静态常量文本)"]
        S2["2. Global Context 快照\n(首次推理时从 settings 冻结)"]
        S3["3. 初始 Session Nodes 静态基线\n(node_id / name / OS / IP / connect_mode / via_relay / sorted tags / NodeContext)\n严禁包含 Status、Metrics、Timestamp"]
        T1["4. 固定 Tool Schema\n(execute_command，静态结构化定义)"]
    end

    subgraph AppendHistory["L1 持久化追加消息链（严格 Append-Only，历史字节永不回改）"]
        M1["User / Assistant / ToolResult 历史对话"]
        M2["持久化作用域/上下文 Delta 消息\n(中途新增节点完整静态卡片 / 移除节点声明 / GlobalContext 或 NodeContext 变更 Diff)"]
        BP3["Anthropic Cache Breakpoint #3\n锚定于最后一条持久化 User/ToolResult 块"]
    end

    subgraph EphemeralTail["L2 瞬时尾部遥测块（不落盘、位于所有缓存断点之后）"]
        E1["live_node_telemetry\n当前各绑定节点实时在线态 online/offline/relay_lost + 实时 CPU/MEM/DISK/Load1m\n仅参与当步推理，下步重新生成且不污染历史消息"]
    end

    FrozenPrefix --> AppendHistory --> EphemeralTail
```

#### `EphemeralTail` 注入时机与分协议序列化规则（防 DeepSeek/OpenAI ReAct 冲突）

1. **严格按轮次区分注入内容（最小扰动原则）**：
   - **用户新提问轮次**（最后一条持久化消息 `role == "user"`）：完整附着各绑定节点的实时指标与在线状态（`live_node_telemetry`：online/offline/relay_lost + CPU/MEM/DISK/Load1m）。
   - **同轮连续 ReAct 工具步骤**（最后一条持久化消息 `role == "tool_result"`）：**不再重复注入常规 CPU/MEM/DISK/Load1m 实时心跳指标**（既省 Token 又保护末尾 `tool_result` 前缀稳定）；**仅当发生关键拓扑事件**（例如任意已绑定节点在线状态跃迁为 `offline` / `relay_lost` 或从失联恢复）时，才注入极简状态告警（`live_node_alert`）。
2. **连续 3 步 ReAct 字节前缀追踪**：
   - **Step 1（用户提问）**：`[FrozenSystem (BP1)] + [Tools (BP2)] + [User1 (BP3)] + [EphemeralTelemetry_t1]`
   - **Step 2（工具返回，无拓扑异常）**：`[FrozenSystem (BP1)] + [Tools (BP2)] + [User1] + [Asst1] + [ToolRes1 (BP3)]`（`EphemeralTail` 为空）
     - `EphemeralTelemetry_t1` 未落盘，因此 Step 2 中 `[FrozenSystem + Tools + User1]` 与 Step 1 在 BP3 之前 **100% 字节一致** -> 全量命中 Step 1 写入的缓存！
   - **Step 3（工具返回，节点跃迁 `offline`）**：`[FrozenSystem (BP1)] + [Tools (BP2)] + [User1] + [Asst1] + [ToolRes1] + [Asst2] + [ToolRes2 (BP3)] + [EphemeralAlert_t3]`
     - `[FrozenSystem .. ToolRes1]` **100% 命中 Step 2 的缓存**！
3. **分协议序列化铁律（绝不破坏 DeepSeek `lastUserIdx` 与同轮 `reasoning_content`）**：
   - **`anthropic_messages` / `gemini_generate`**：协议层 `tool_result` 与普通输入均归属 `user` 容器，因此在 `TransformMessages` 之后将 `EphemeralTail` 作为独立瞬时文本块（`Ephemeral: true`）附加在最后一条 `role: "user"` 消息的 `content`/`parts` 末尾；`anthApplyPromptCaching` 选择 BP3 时**必须显式跳过 `Ephemeral` 块**，确保 BP3 严格落在最后一条持久化块上且总断点数 `<= 3`。
   - **`openai_chat` / `openai_responses` / `ollama_chat`**：
     - **`TransformMessages` 必须先于 `EphemeralTail` 执行**，保证 DeepSeek `findLastNonEmptyUserIdx` 仅基于持久化历史计算；
     - 当转换后的尾部消息为 `role: "user"` 时，将 `EphemeralTail` 直接附着在该 `user` 消息正文尾部（不产生新消息，不修改入参切片与持久化数据）；
     - 当处于 ReAct 中间步骤（尾部为 `role: "tool"` / `function_call_output`）且确有关键拓扑告警需传达时，在 `TransformMessages` **之后**将极简告警以瞬时文本后缀附着于最后一条 `tool` / `function_call_output` 输出末尾（内存级瞬时附着，不落盘、不污染历史字节）——**严禁在 `tool` 之后构造新的末尾 `role: "user"` 消息**，彻底杜绝 DeepSeek `lastUserIdx` 偏移、提前剥离同轮 `reasoning_content` 或打破 `assistant(tool_calls) -> tool` 配对协议！

### 5.2 中途变更的持久化 Delta 规则（单一写库入口，无双写、`buildPromptMessages` 纯读无副作用）

| 中途变更场景 | 是否修改 `system_prompt_snapshot` | 具体处理方式 |
| :--- | :---: | :--- |
| **节点心跳指标变动**（CPU/MEM/DISK/Load1m） | **否** | 仅在用户新提问轮次的 `L2 EphemeralTail` 体现，同轮 ReAct 中间步不重复注入，历史消息与静态前缀零改动。 |
| **节点在线态跃迁**（`online` ↔ `offline` / `relay_lost`） | **否** | 1. 发生关键拓扑状态跃迁时通过 `L2 EphemeralTail` 极简告警传达；<br>2. 同时 `Orchestrator.executeSingleToolCall` (L1009-1023) 已有二次实查拦截兜底。 |
| **中途新增节点**（`handleAddSessionNodes` / `ReplaceNodes`） | **否** | **单一入口落库，严禁双写**：`api/sessions.go` 仅写入**单条** `role='system'` 消息——`content` 保留面向 UI 展示的精简中文分割线（如 `— 已将节点 web-02 加入本次排障 —`），`blocks_json` 携带面向 LLM 的完整结构化节点 Delta 载荷（含 `node_id`、名称、OS、IP、接入方式、排序后 Tags 与 `NodeContext`），并同步更新已冻结会话的 `prompt_snapshot_meta_json.known_nodes`。Orchestrator 直接读取该消息 `blocks_json` 喂给 LLM，不再重复补写第二条 `role='system'` Delta。 |
| **中途移出节点**（`handleRemoveSessionNode` / `ReplaceNodes`） | **否** | 同上，单一入口写入单条 `role='system'` 消息：`content` 为 UI 精简分割线，`blocks_json` 携带面向 LLM 的结构化移出声明（该 `node_id` 已移出作用域、禁止再调用），同步更新 `prompt_snapshot_meta_json.known_nodes`。 |
| **中途修改 `GlobalContext` 或已绑定节点的 `NodeContext`（或未通过 API 同步的兜底节点差集）** | **否** | 在 `runLoop` 发起 LLM 调用前的**独立准备阶段（`preparePromptState`，非 `buildPromptMessages` 内）**对比 SHA-256 哈希；仅当确实发生变化时持久化一条最小 Diff `role='system'` Delta 消息并原子更新 `prompt_snapshot_meta_json`，下轮不再重复注入。可重试的 **`buildPromptMessages` 严格保持纯读无写库副作用**。 |
| **触发双水位批量 Rollup 压缩** | **是（顺势刷新）** | Rollup 本身会重建消息前缀，此时将最新 `GlobalContext` + 当前实际绑定节点的静态基线重新冻结为新的 `system_prompt_snapshot`，消除历史 Delta 累积冗余，成本为零！ |

### 5.3 确定性序列化加固清单

1. **节点列表排序**：始终沿用 `ORDER BY added_at ASC, node_id ASC`，构造静态快照前对每个节点的 `Tags` 复制并 `slices.Sort` 排序。
2. **工具定义固化**：将 `ExecuteCommandToolUnified()` 的 `Parameters` 从每次动态构造的 `map[string]any` 替换为包级只读结构体或预编码 `json.RawMessage`，消除任何隐式 map 序列化差异。
3. **换行与空白归一化**：对 `GlobalContext` 与 `NodeContext` 统一执行 `\r\n -> \n` 与 `strings.TrimSpace` 后再入快照与哈希。
4. **跳过空白 `EphemeralTail`**：当会话未绑定节点或无实时遥测变化需求时，不发送多余空块。

### 5.4 字节级前缀稳定性测试方案

在 `internal/server/ai/` 与 `internal/server/ai/wire/` 新增自动化回归测试套件（`prefix_stability_test.go`）：

1. **TestStaticPrefixByteIdenticalAcrossHeartbeats**：
   - 启动多步 ReAct 仿真（Step 1 → Step 2 → Step 3），每步之间通过 mock `CommandDispatcher` 随机变更节点 CPU/MEM/DISK/Load1m 与 `online/offline/relay_lost` 状态；
   - 拦截发往 HTTP Mock Server 的原始 JSON 请求体，断言：
     - 所有 5 套 Wire 驱动下，Step 1 / Step 2 / Step 3 的 `system`（或 `systemInstruction` / `input[0]`）与 `tools` 序列化字节 **完全相等（`bytes.Equal == true`）**；
     - Step $k+1$ 序列化后的消息数组前 $N_k$ 条持久化消息字节，与 Step $k$ 对应前缀 **完全一致**；
     - Anthropic 驱动下，BP3（`cache_control`）严格落在最后一条持久化块，而非 `EphemeralTail` 块上，且总断点数 `<= 3`。
2. **TestMidSessionNodeAddRemovePreservesFrozenPrefix**：
   - 在 Step 1 后中途调用 AddNode / RemoveNode / 修改 `GlobalContext`；
   - 断言 `sessions.system_prompt_snapshot` 与 Step 2 发出的顶层 `SystemPrompt` 字节 **100% 不变**，且新增节点元信息通过尾部 Delta 正确送达 LLM、且 Step 3 不再重复注入同一 Delta。
3. **TestDeterminismAcross100Runs**：
   - 对同一会话状态连续调用 100 次构建与全部 5 套 Wire 驱动 JSON 序列化，断言每次输出的 `SHA-256` 哈希完全一致（杜绝任何隐藏的 map 遍历随机性或时间戳泄露）。

---

## 6. `affinity_epoch` 派生亲和键与上游 5xx 粘性熔断换路状态机

### 6.1 派生亲和键规范（`<session_id>-e<epoch>`）

引入纯函数 `wire.DeriveAffinityKey(sessionID string, epoch int, maxRunes int) string`：

- **默认格式**：`fmt.Sprintf("%s-e%d", trimmedSessionID, epoch)`，例如：
  - `sess_9f8a7b6c5d4e3f2a1b0c9d8e-e0`（长度 32，远小于 OpenAI 64 字符上限）
  - 换路后：`sess_9f8a7b6c5d4e3f2a1b0c9d8e-e1`
- **超长安全截断铁律**：若外部测试或历史 ID 导致总长超过协议限制（如 OpenAI `prompt_cache_key` 的 `64` runes 上限），**严禁直接从右侧截断**（否则会截掉 `-e1` 导致换路失效！）。正确做法是**保留右侧 `-e<epoch>` 后缀**，将左侧前缀压缩为 `prefix[:keep] + "_" + sha256(sessionID)[:8] + "-e<epoch>"`，确保总长度 `<= maxRunes` 且不同 `epoch` 永远生成不同亲和键。

### 6.2 全协议亲和键映射矩阵与显式能力声明（`SupportsAffinityRouting()`）

为杜绝“上游根本不消费亲和键却递增 epoch 广播换路事件”的**假换路**现象，在 `wire` / `providers` 层引入显式能力声明 **`SupportsAffinityRouting() bool`**（通过 `wire.AffinityCapable` 可选接口或 `DriverConfig.SupportsAffinityRouting()` 纯函数暴露）：

- 仅当当前 Provider 实例在当前配置下**确实会向请求体或请求头写入 `AffinityKey`**（`codex`、`opencode_go`、启用了 `prompt_cache_key` 的 `openai`、或显式配置了非空 `session_affinity_header` 的兼容网关）时返回 **`true`**；
- 官方直连 `claude`（未配置自定义 `session_affinity_header`）、官方直连 `gemini`（未配置自定义 `session_affinity_header`）、`deepseek`（未启用 `prompt_cache_key` 且未配置 `session_affinity_header`）与 `ollama_pro` 返回 **`false`**。

| Wire 协议 | 供应商 Preset | `SupportsAffinityRouting()` | 请求体字段 | 请求头 | 备注与约束 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| `openai_responses` | `codex` | **`true`** | `prompt_cache_key: <key>` | `session-id: <key>`<br>`x-client-request-id: <key>` | 严格延续既有铁律：Codex 模式显式删除下划线 `session_id` 头。 |
| `openai_responses` | `openai` / `opencode_go` | **`true`**（未禁用时） | `prompt_cache_key: <key>`（`!DisablePromptCacheRetention` 且缓存开启时） | `opencode_go`: `x-opencode-session: <key>`<br>可选 `session_affinity_header: <key>` | `ChatRequest` 新增 `AffinityKey string`（若为空则退化兼容 `SessionID`）。 |
| `openai_chat` | `openai` 官方 | **`true`**（`auto`/`enabled` 且缓存开启时） | `prompt_cache_key: <key>`（新增） | 可选 `session_affinity_header: <key>` | `prompt_cache_key_mode == "auto"` 时仅对官方 `api.openai.com` 默认发送，防老中转 400。 |
| `openai_chat` | `opencode_go` / `deepseek` / 兼容中转 | `opencode_go`: **`true`**<br>其他：仅当 `enabled` 或配了 `session_affinity_header` 时为 `true` | 仅当 `prompt_cache_key_mode == "enabled"` 时发 `prompt_cache_key` | `opencode_go`: `x-opencode-session: <key>`<br>可选 `session_affinity_header: <key>` | 支持 OneAPI / NewAPI / OpenRouter / Fireworks 等渠道亲和路由。 |
| `anthropic_messages` | `claude` / `opencode_go` | `opencode_go` 或配了 `session_affinity_header`: **`true`**<br>官方直连 `claude`: **`false`** | 3 断点 `cache_control`（支持可选 `ttl: "1h"`） | `opencode_go`: `x-opencode-session: <key>`<br>第三方兼容网关可选 `session_affinity_header: <key>` | 官方 `api.anthropic.com` 不发送非标头，避免触发严格校验。 |
| `gemini_generate` | `gemini` / `opencode_go` | `opencode_go` 或配了 `session_affinity_header`: **`true`**<br>官方直连 `gemini`: **`false`** | 冻结 `systemInstruction` 命中隐式缓存 | `opencode_go`: `x-opencode-session: <key>`<br>可选 `session_affinity_header: <key>` | 保持 `x-goog-api-key` 鉴权规范不变。 |
| `ollama_chat` | `ollama_pro` | **`false`** | 冻结前缀命中本地 KV Cache | 无 | 无需外部路由亲和键。 |

> **安全边界校验**：在 `providers.reservedCustomHeaders` 中保持鉴权/安全头不可覆盖；`session_affinity_header` 亦须经过保留头与合法 Header Name 校验；`x-opencode-session`、`session-id` 等渠道亲和头由驱动基于 `req.AffinityKey` 统一注入。

### 6.3 上游 5xx 粘性熔断换路状态机

针对**“未向前端输出任何流式内容前（`!emittedStreamData`）”**发生的上游服务端故障，在 `Orchestrator` 的单步 LLM 调用外层引入轻量化 **Sticky Affinity Breaker**：

```mermaid
stateDiagram-v2
    [*] --> STICKY_HEALTHY: 会话初始化 (epoch = e0, fail5xx = 0)

    STICKY_HEALTHY --> DEGRADED_PROBING: 首次上游 5xx/529/408/连接重置\n(仅当 emittedStreamData == false)
    DEGRADED_PROBING --> STICKY_HEALTHY: 同 epoch 退避重试成功\n(fail5xx 归零，保住热缓存)

    DEGRADED_PROBING --> EPOCH_BUMPED: 第 2 次连续 5xx/529/408\n且窗口内换路次数 < 3
    EPOCH_BUMPED --> STICKY_HEALTHY: epoch += 1 落盘 + 推送 SSE\n用新亲和键最终重试成功

    EPOCH_BUMPED --> COOLDOWN_GUARD: 5 分钟内换路 >= 3 次\n(判定上游全局故障，防换路风暴)
    DEGRADED_PROBING --> COOLDOWN_GUARD: 已达每轮最大重试上限
    COOLDOWN_GUARD --> STICKY_HEALTHY: 冷却窗口结束且调用成功\n或用户手动重置

    STICKY_HEALTHY --> EPOCH_BUMPED: 用户点击工作台「手动换路」\n(POST /sessions/{id}/affinity/rotate)
```

#### 错误分类与状态转移细则

1. **触发换路计数的错误（Sticky Upstream Faults）**：
   - `errors.Is(err, wire.ErrUpstream)` 且（HTTP `500`, `502`, `503`, `504`, `520`–`529` 含 Anthropic `529 overloaded_error`、HTTP `408` 超时、或 `emittedStreamData == false` 时的首包前网络断连/EOF）。
2. **严禁触发换路的错误（Non-Affinity Errors）**：
   - `wire.ErrAuth`（401/403）：凭证问题，Codex 已有独立 401 刷新单次重试机制；换路无意义且浪费缓存。
   - `wire.ErrInvalidRequest`（400/404/422）：请求参数错误。
   - `wire.ErrContextLength`（413/上下文超长）：应路由至第 8 节的 Rollup 压缩恢复，而非换路。
   - `wire.ErrRateLimit`（429）：默认仅遵循退避或报错提示，不盲目递增 epoch（避免触发账号级风控）；可保留配置项以便极少数中转按会话限流时手动换路。
   - `context.Canceled` / `ErrAborted`：用户主动中止。
   - **`emittedStreamData == true`（流式输出中途断连）**：已向前端推送部分正文/思考/工具片段，**不可静默自动重试**（防止内容重复拼贴），仅记录 1 次 `fail5xx` 并在下轮发起前评估换路。
3. **单步最大重试预算与渠道亲和能力门控**：
   - **当 `SupportsAffinityRouting() == true` 时**：单次推理步（Step）内最多执行 **2 次自动重试**：
     - 第 1 次重试（同 epoch）：指数退避 `500ms`（±20% jitter），优先保护热缓存抵御偶发抖动；
     - 第 2 次重试（触发 `BumpAffinityEpoch` 后，使用 `<session_id>-e<epoch+1>`）：退避 `1000ms`（±20% jitter），完成上游通道切换；
   - **当 `SupportsAffinityRouting() == false` 时（杜绝假换路）**：遇到 5xx/529 **仅执行同配置退避重试（500ms -> 1000ms）**，**绝不递增 `affinity_epoch`，绝不落盘修改 `last_epoch_bump_reason`，也绝不广播 `session_affinity_changed` SSE 事件**；
   - **防风暴熔断（`COOLDOWN_GUARD`）**：单个 `(session_id, provider_id)` 在 `5 分钟` 滑动窗口内最多自动递增 `3 次` epoch（且单次 `RunTurn` 内最多自动换路 `1 次`），防止上游全站宕机时疯狂刷高 epoch。
4. **切模型/Rollup 重置与换路交互**：
   - 当管理员通过 `PATCH /api/v1/sessions/{id}` 切换 `llm_provider_id` 时，清空内存态的 `fail5xx` 计数器（不强制递增 epoch，由新 Provider 自然使用当前 epoch 或独立缓存域）；
   - 在 Step 2 执行 `UpdateRollupState` 批量归档时，若当前渠道 `SupportsAffinityRouting() == true`，事务内顺势执行 `affinity_epoch = affinity_epoch + 1` 并记录 `last_epoch_bump_reason = "rollup_reset"`，与 `SessionCacheStats` 定义保持一致。

---

## 7. `netguard` / `ClientFactory` Transport 池化方案

### 7.1 架构收敛：引入 `netguard.TransportPool`

为了在**绝不破坏 SSRF 信任域隔离**的前提下彻底解决连接池碎片与泄漏，新增 `internal/server/ai/netguard/pool.go`：

```mermaid
flowchart LR
    MAIN["cmd/server/main.go\n(单例生命周期管理 + defer pool.Close())"] --> POOL["netguard.TransportPool"]

    subgraph TrustClasses["按 SSRF 信任域分组（最多 2 套 SafeRoundTripper）"]
        RT1["SafeRoundTripper[private_capable]\n(balanced 下的 openai / ollama_pro\n或 allow_private 全局)"]
        RT2["SafeRoundTripper[public_strict]\n(balanced 下的 claude/gemini/deepseek/opencode_go/codex\n或 strict 全局)"]
    end

    POOL --> RT1
    POOL --> RT2

    RT1 --> CF["providers.ClientFactory\n(Timeout=0 流式复用)"]
    RT2 --> CF
    RT1 --> MF["providers.ModelFetcher\n(Timeout=10s 共享底层 RT)"]
    RT2 --> MF
    RT2 --> OA["oauth.CodexOAuthManager\n(Timeout=30s 共享底层 RT)"]
```

### 7.2 为什么必须按 SSRF 信任域分池（安全铁律）

核查 `internal/server/ai/netguard/policy.go:41-50` 可知，在默认 `PolicyBalanced` 下：
- `ProviderTypeOpenAI` 与 `ProviderTypeOllamaPro` 允许连接 Loopback / RFC1918 / ULA 内网地址；
- `ProviderTypeClaude`、`Gemini`、`DeepSeek`、`OpenCodeGo`、`Codex` 强制要求公网 IP 与 HTTPS（除非命中 `AllowedPrivateHosts`）。

若所有 Provider 混用同一个 `http.Transport`，理论上当 `openai` 与 `claude` 指向同一内网主机时可能复用已被 `openai` 建立的空闲连接。**按信任域分为最多 2 个 `SafeRoundTripper`**（`trustClassFor(policy, providerType)`）：
- 将原有 `7 ProviderType × 2 = 14` 个 `http.Transport` 压缩至 **最多 `2 × 2 = 4` 个 `http.Transport`**（`strict` 与 `allow_private` 模式下更收敛为 **`1 × 2 = 2` 个**）；
- **100% 保留 Layer 1～4 SSRF 隔离与 DNS Rebinding 防护**；
- `ClientFactory`（`Timeout: 0`）、`ModelFetcher`（`Timeout: 10s`）、`CodexOAuthManager`（`Timeout: 30s`）仅构造轻量的 `*http.Client{Transport: sharedRT, Timeout: ..., CheckRedirect: DisableRedirects}` 包装器，**全部共享同一组连接池**！

### 7.3 `http.Transport` 关键参数调优

在 `netguard.NewSafeRoundTripper`（`internal/server/ai/netguard/client.go:133-160`）中补齐并发与连接保持参数：

| 参数 | 现状 | 改造目标 | 理由 |
| :--- | :---: | :---: | :--- |
| `MaxIdleConns` | `100` | `100` | 保持总空闲连接上限充足 |
| `MaxIdleConnsPerHost` | **未设置（Go 默认 `2`）** | **`16`**（可通过 `ClientOptions` 覆盖） | 解决多会话并发访问同一 LLM 网关时超过 2 条连接归还即被销毁的问题，显著提升 TLS 会话与 TCP Keep-Alive 复用率 |
| `MaxConnsPerHost` | 未设置（无上限） | **`64`** | 防止异常重连或高并发场景耗尽单目标主机文件描述符 |
| `IdleConnTimeout` | `90s` | `90s`（保持） | 兼顾常规反向代理（Nginx/Cloudflare 60~120s）空闲回收与连接保活 |
| `ResponseHeaderTimeout` | `60s` | **`120s`**（默认值提升至 120s，仍支持通过 `ClientOptions` 覆盖） | 适配大上下文 Prompt 处理与长思考模型（o3/opus/deepseek-reasoner）首包等待，避免 60s 误超时 |
| `ForceAttemptHTTP2` | `true` | `true`（保持） | 优先 HTTP/2 多路复用，进一步增强上游网关连接亲和 |
| 生命周期释放 | 无 | `TransportPool.Close()` & `ClientFactory.Close()` | 服务优雅退出时统一调用 `CloseIdleConnections()`，零连接泄漏 |

### 7.4 消除散落的新建客户端路径与禁止静默回退 `http.DefaultClient`

1. **`ModelFetcher`（`internal/server/ai/providers/models.go:235-245`）**：注入共享 `*netguard.TransportPool`（未注入时自身持有一个内部 pool 并复用，**不再每次 `FetchModels` 新建 `SafeHTTPClient`**）。
2. **全部 5 套 Wire 驱动统一强校验 `cfg.HTTPClient`**：移除 `OpenAIResponsesDriver` 每次新建 `NewSafeHTTPClient` 的泄漏逻辑，同时**严禁任何 Wire 驱动在 `cfg.HTTPClient == nil` 时静默回退 `http.DefaultClient`**（防止漏传客户端时静默绕过 `netguard` SSRF 防护）；统一约定当 `cfg.HTTPClient == nil` 时直接返回明确配置错误（包装 `ErrInvalidRequest`），生产环境由 `ClientFactory` 从 `TransportPool` 注入安全客户端，单元测试显式传入 `httptest.Server.Client()`。
3. **`cmd/server/main.go`**：启动时构造唯一 `llmTransportPool := netguard.NewTransportPool(llmNetCfg)` + `defer llmTransportPool.Close()`，注入 `CodexOAuthManager`、`ClientFactory` 与 `ModelFetcher`。

---

## 8. 双水位批量 Rollup 压缩方案与 Cache TTL / Warming 取舍

### 8.1 双水位批量 Rollup 压缩方案（Dual-Watermark Batch Compaction）

> **核心原则**：严禁使用“每步丢弃最早 1 条消息”的滑动窗口裁剪（Sliding Window）——那会导致每轮前缀左移，缓存命中率归零。必须采用**迟滞双水位（Hysteresis Dual-Watermark）批量归档**，在两次归档之间保持前缀 100% 稳定。

#### (1) 水位阈值与混合 Token 估算

- **模型上下文窗口解析**：为常用模型提供内置默认窗口表（如 Claude 200K、GPT-4o/5 128K~400K、DeepSeek 64K~128K、Gemini 1M、Ollama 取 `extra.NumCtx` 默认 32K），同时允许用户在 `ProviderExtraConfig.ContextWindow` 显式覆盖；未知模型保守回退 `128,000`。
- **自适应安全双水位参数**（修复小上下文模型边界）：
  - **启用门控**：仅当 **`ContextWindow >= 8192`** 时允许启用自动 Rollup；
  - **安全预留 `ReserveTokens`**：`min(max(maxTokens + 2048, 4096), ContextWindow / 4)`；
  - **高水位触发线 `HighWatermark`**：`min(ContextWindow * 75 / 100, ContextWindow - ReserveTokens)`；
  - **低水位保留线 `keepRecentTokens`**：`min(clamp(ContextWindow * 35 / 100, 4096, 48000), HighWatermark / 2)`；
  - **硬不变式**：对任意 `ContextWindow >= 8192` 的模型（含 8K/16K/32K/64K/128K/200K/1M），始终严格满足 **`0 < keepRecentTokens < HighWatermark < ContextWindow`**。
- **轻量混合估算（零重型分词器，借鉴 `pi/compaction.ts:358-373`）**：
  - 取 `sessions.cache_stats_json.last_context_tokens`（最近一轮经归一化后的 `usage.TotalInputTokens()`，绝不双算 `CacheReadTokens`）作为精确基线；
  - 仅对上次记录后新追加的消息按保守启发式（ASCII `len/4`、非 ASCII `runes*1.5`）做增量累加；
  - **兜底被动触发**：即使估算偏乐观，若上游直接返回 `wire.ErrContextLength`（`wire/errors.go:26`），Orchestrator 自动触发一次强制 Rollup（将 `keepRecentTokens` 减半再试，单轮最多自动恢复 1 次），化硬报错为自愈！
  - **事务内亲和代际协同**：Step 2 执行 `UpdateRollupState` 时，若当前渠道 `SupportsAffinityRouting() == true`，事务内顺势执行 `affinity_epoch = affinity_epoch + 1` 并记录 `last_epoch_bump_reason = "rollup_reset"`；若渠道不支持亲和路由，则保持 `affinity_epoch` 不变。

#### (2) 安全切点选择与非破坏性归档流程

```mermaid
sequenceDiagram
    participant Orch as Orchestrator
    participant Store as SQLite Store
    participant LLM as LLM Provider (No-Cache Summarizer)

    Orch->>Orch: 估算当前上下文 tokens >= HighWatermark
    Orch->>Orch: selectSafeRollupCut(messages, keepRecentTokens)<br/>确保 firstKept 不劈开 assistant(tool_call) 与 tool_result 原子组
    Orch->>Orch: 序列化 [prevSummary + oldMessages[0..cut)]<br/>(每条旧 ToolResult 预截断 <= 2000 chars，剥离 thinking 块)
    Orch->>LLM: StreamChat(PromptCaching=false, Tools=nil, 运维检查点摘要模板)
    LLM-->>Orch: 返回结构化运维摘要 (< 3000 tokens)
    Orch->>Orch: 顺势按当前最新 GlobalContext + 绑定节点重建静态 SystemPromptSnapshot
    Orch->>Store: UpdateRollupState(anchor=firstKept.ID, summary, newSnapshot, meta, stats)
    Note over Store: messages 表与 command_executions 表 0 删除、0 修改！
    Orch->>Orch: 推送 SSE 事件 session_rollup_completed
    Orch->>LLM: 继续原排障推理：[newSnapshot] + [RollupSummary] + [firstKept..tail] + [EphemeralTail]
```

#### (3) 安全切点铁律（借鉴 `pi/compaction.ts:306-346`）

从消息列表尾部逆序扫描累计 `keepRecentTokens`，定位候选 `firstKept` 时必须同时满足：
1. `firstKept` 必须是 `RoleUser` 或 `RoleAssistant`（**严禁切在 `RoleToolResult` 上**）；
2. `firstKept` 之前最近的 `RoleAssistant` 若发起了 `tool_call`，其对应的所有 `tool_result` 必须全部在 `firstKept` 之前完结（**绝不把 `tool_call` 归档掉而把孤立 `tool_result` 留在新前缀里**，否则 Anthropic/OpenAI/Gemini 必报 HTTP 400）；
3. 若所有消息都在一个超大单轮工具组内找不到安全切点，则放弃前置归档并记录告警，不强行破坏消息合法性。

#### (4) APIS 专属运维检查点摘要模板

摘要 Prompt 强制输出 6 个固定章节（中文简洁结构化，严禁丢弃关键排障证据）：
1. **排查目标与故障现象**（用户诉求、报错特征、受影响服务）
2. **当前作用域节点与拓扑状态**（涉及 `node_id`、主从/中继关系）
3. **已确认事实与关键证据**（保留精确命令输出中的错误码、文件路径、进程名、指标异常值）
4. **已执行的变更操作（L2/L3）与结果**（记录已审批/修改/拒绝的命令及副作用，防重复执行非幂等写操作）
5. **已排除的假设**（避免重复排查）
6. **待办排查/修复下一步**

---

### 8.2 Anthropic `1h cache_ttl` vs 审批期轻量 Cache Warming 的取舍建议

APIS 最具特色的停顿场景是 **L2/L3 高危命令人工审批等待**（用户审查命令、查手册或手机端确认，耗时常见为 **30 秒～15 分钟**），恰好跨越 Anthropic 默认 **5 分钟（`5m`）** Ephemeral Cache TTL。以下基于 Anthropic 定价系数与 `pi/packages/ai/src/cache-warming.ts` 的经济学模型进行量化对比：

| 对比维度 | 方案 A：默认 5m TTL（无 Warming） | 方案 B：全局开启 Anthropic 1h `cache_ttl` | 方案 C：默认 5m TTL + **仅审批期**轻量 Cache Warming |
| :--- | :--- | :--- | :--- |
| **Anthropic 计费倍率** | Write `1.25×` / Read `0.10×` | Write **`2.00×`** / Read `0.10×` | Write `1.25×` / 每次保活 Read **`0.10×`** + 1 output token |
| **短间隔高频 ReAct（L1 连续 10 步，<30s/步）** | **最优**（每次增量写入仅 `1.25×`） | **最差**（每步增量白付 `+0.75×` 溢价） | **最优**（无审批等待，0 次 Warming，等同方案 A） |
| **单次 L2 审批停顿 8 分钟（上下文 40K tokens）** | 缓存过期，恢复时全量重写 `1.25×`（净损 `1.15×`） | 全程命中 `0.10×`（但之前已预付 `+0.75×` 溢价） | 4m30s 触发 1 次保活仅花 **`0.10×`**，恢复命中 `0.10×`（净省 `~1.05×`！） |
| **用户长时间离开（审批停顿 45 分钟后回来）** | 过期重写 `1.25×` | 1h 内仍命中（性价比开始反超） | 若保活封顶 3 次（覆盖 13.5m）花 `0.30×` 后仍过期，总开销 `1.55×` |
| **预算型思考模型兼容性（Claude 3.7 等 `budget_tokens` 模式）** | 完全兼容 | **完全兼容** | **不兼容！**（见 `pi/cache-warming.ts:69-72`：`max_tokens=1` 破坏 `budget_tokens` 缓存键） |
| **中转网关兼容性** | 100% 兼容 | 部分第三方 Anthropic 中转尚未支持 `cache_control.ttl: "1h"`（可能报 400） | 依赖 `max_tokens: 1` 常规字段，兼容性好（但需过滤非 adaptive thinking） |
| **额外风险与复杂度** | 零风险、实现最简 | 需用户显式知情（2× 写成本） | 需严格防烧钱护栏（绝不能在空闲会话常驻保活） |

#### 架构师最终取舍决策（分层渐进，严防个人用户账单意外烧钱）

1. **Step 1（MVP 必做）**：
   - **默认维持 Anthropic `5m` Ephemeral 缓存**，避免在高频 L1 连续排障中平白支付 `2.0×` 写入溢价；
   - 在 `ProviderExtraConfig` 新增可选字段 `cache_ttl: "5m" | "1h"`（默认 `"5m"`，仅对官方 Claude 或显式支持长缓存的端点在 `anthCacheControl` 中附带 `ttl: "1h"`），满足长思考/频繁长停顿的重度用户按需自选；
   - **暂不启用空闲态（Idle）Cache Warming**（个人运维排障会话在排查结束后往往数小时不再对话，空闲保活极易白白烧钱）。
2. **Step 2（可选进阶增强，默认关闭、可在设置页开启）**：
   - 仅实现 **「审批等待期限定（Approval-Scoped）轻量 Cache Warming」**：
     - **唯一触发条件**：`Orchestrator.waitForApproval` 挂起期间（绝不在会话空闲时触发）；
     - **三重防烧钱护栏**（直接吸收 `pi/packages/ai/src/cache-warming.ts` 最佳实践）：
       1. **可重放性门控**：仅对 `isCacheWarmingReplayable` 为真（Claude 4.6+ adaptive thinking 或关闭 thinking 的模型、以及支持 OpenAI 短 TTL 缓存的模型）生效；非 adaptive budget-thinking Claude 模型自动跳过并提示可改用 `cache_ttl: "1h"`；
       2. **最小上下文/收益门槛**：仅当 `last_context_tokens >= 16,000`（或估算节省 `>= $0.05`）才启动；
       3. **硬性次数与时间封顶**：`interval = 270s`（90% TTL），**`max_refreshes = 3`**（最多覆盖 ~15 分钟审批窗口），`max_tokens = 1`，`max_retries = 0`，不入消息库，仅计入 `cache_stats.warming_count`；审批提交、超时或会话 Abort 瞬间 `cancel()` 终止。

---

## 9. 工作台缓存命中率与亲和代际可观测性设计

### 9.1 后端 REST API 与 SSE 契约扩展

#### (1) `SessionResponse` 扩展（`internal/server/api/sessions.go`）

向后兼容地追加只读可观测字段（老前端自动忽略，新前端直接渲染），含显式渠道亲和能力标志 `supports_affinity_routing`：

```json
{
  "id": "sess_xxx",
  "title": "订单库 CPU 飙高排查",
  "llm_provider_id": "prov_claude",
  "auto_mode_until": null,
  "affinity_epoch": 1,
  "affinity_key": "sess_xxx-e1",
  "supports_affinity_routing": true,
  "prompt_frozen": true,
  "cache_stats": {
    "requests": 12,
    "cache_hit_requests": 11,
    "total_input_tokens": 18420,
    "total_cache_read_tokens": 196500,
    "total_cache_write_tokens": 21300,
    "last_input_tokens": 1120,
    "last_cache_read_tokens": 24800,
    "last_cache_write_tokens": 1650,
    "last_context_tokens": 27570,
    "last_hit_rate": 0.90,
    "avg_hit_rate": 0.83,
    "last_epoch_bump_reason": "upstream_5xx",
    "last_epoch_bumped_at": "2026-12-07T03:18:22Z",
    "rollup_count": 0
  },
  "context_budget": {
    "estimated_tokens": 27570,
    "context_window": 200000,
    "high_watermark_tokens": 150000,
    "usage_ratio": 0.138,
    "has_rollup": false
  }
}
```

#### (2) 新增运维操作端点（`internal/server/api/sessions.go`）

- **`POST /api/v1/sessions/{id}/affinity/rotate`**（Step 1）：
  - 手动递增 `sessions.affinity_epoch`（`reason = "manual_rotate"`），重置该会话内存态 5xx 熔断计数，广播 `session_affinity_changed` SSE 事件，返回 `{ "session_id", "affinity_epoch", "affinity_key", "reason" }`。
  - 若会话正在 `activeRuns` 中运行，返回 `409 Conflict`（避免运行中途并发改代际）。
  - 若当前会话绑定的 Provider 不支持亲和路由（`SupportsAffinityRouting() == false`，例如官方直连 Claude / Gemini 或本地 Ollama），返回 **`400 Bad Request`**（明确提示直连渠道不使用亲和路由键，不支持手动换路）。
- **`POST /api/v1/sessions/{id}/compact`**（Step 2）：
  - 手动触发一次双水位 Rollup 归档压缩（同样在会话空闲时允许执行）。

#### (3) SSE 事件扩展（`internal/server/ai/types.go` & `web/src/lib/sse.ts`）

- 复用现有 `assistant_message` / `run_completed` 事件中的 `usage` 字段，并在前端 `SSEAIEventPayload` 补齐 `usage` 类型定义；
- 新增 3 个轻量会话级可观测 SSE 事件：
  - `session_cache_updated`：每轮 LLM 调用落库后推送最新 `cache_stats` 与 `context_budget`；
  - `session_affinity_changed`：自动 5xx 熔断换路或手动换路时推送 `{ session_id, affinity_epoch, affinity_key, reason, timestamp }`；
  - `session_rollup_completed`（Step 2）：批量归档完成后推送 `{ session_id, rollup_count, anchor_message_id, saved_tokens }`。

### 9.2 工作台 UI 交互设计（遵循浅/深色同等维护与移动端底线）

在 `WorkbenchTopBar.tsx` 右侧控件区（Model Switcher 左侧）增加一个**紧凑的缓存与亲和胶囊按钮（`CacheAffinityBadge`）**：

- **默认态展示**：
  - 桌面端：`缓存 90% · e0`（带轻量进度点/颜色语义：`>= 70%` 翠绿 emerald、`30%–69%` 琥珀 amber、`< 30%` 或首轮中灰 slate；若 `affinity_epoch > 0` 显示 `e1` 徽标）；
  - 移动端（`< 768px`）：紧凑展示 `90% · e0`，点击弹出底部/居中 Popover，所有操作按钮高度严格 **`>= 44px`**。
- **点击展开 Popover 详情面板**：
  1. **缓存命中概览**：本轮命中率 vs 会话累计命中率、累计命中读取 Token（`Cache Read`）、新写入 Token（`Cache Write`）、未缓存输入 Token（`Uncached Input`）；
  2. **上下文水位条**：展示 `当前估算 Token / 模型上限` 进度条，在 `75%` 处标注高水位虚线，显示已归档次数（Step 2 提供「立即压缩上下文」按钮）；
  3. **渠道亲和状态**：当 `supports_affinity_routing == true` 时，展示当前派生亲和键（等宽字体 `sess_xxx-e1`）、最近一次换路原因（如「上游 5xx 自动换路于 11:18」）与 **「手动换路（重置通道）」** 按钮（带简短提示：“仅用于上游中转卡死/持续报错，换路后下一轮会重建缓存”）；当 `supports_affinity_routing == false` 时，置灰禁用手动换路按钮并明确说明“当前直连渠道不使用亲和路由键，仅依赖前缀缓存”。
  4. **对话流系统提示条**：自动 5xx 换路或 Rollup 归档时，在 `ChatStream` 插入低调的居中系统分割线（如 `— 上游通道异常，已自动切换至亲和代际 e1 —` / `— 已将早期 18 条消息归档为运维检查点（原始记录仍可展开查阅） —`）。

---

## 10. 分步实施计划（Step 1 / Step 2）

严格遵守 `AGENTS.md` 目录泳道边界与纯 Go 零 CGO 约束，拆分为两个可独立交付、独立验收的里程碑：

### Step 1：前缀冻结、派生亲和换路、Transport 池化与工作台可观测（P0/P1 核心收益）

> **目标**：第一时间彻底消除“心跳击穿缓存”与“粘性 5xx 卡死”两大高频痛点，补齐连接池复用与工作台命中率可观测性。

| 泳道目录 | 核心改动文件 | 具体改造事项 |
| :--- | :--- | :--- |
| **`internal/server/store/`** | `migrations.go`<br>`models.go`<br>`repository.go`<br>`sqlite_repos.go`<br>`sqlite_test.go` | 1. 新增 Migration `003_session_cache_affinity`（含上述 6 列，其中 Rollup 2 列提前落盘避免二次迁移）；<br>2. 扩展 `store.Session` 与 `SessionCacheStats`；<br>3. 实现 `FreezePromptSnapshot`、`UpdatePromptSnapshotMeta`、`BumpAffinityEpoch`、`UpdateCacheStats` 细粒度原子更新；<br>4. 编写老库升级（001→002→003）与并发更新单元测试。 |
| **`internal/server/ai/netguard/`**<br>**`internal/server/ai/providers/`**<br>**`internal/server/ai/oauth/`**<br>**`cmd/server/`** | `netguard/pool.go` (新增)<br>`netguard/client.go`<br>`providers/factory.go`<br>`providers/models.go`<br>`providers/presets.go`<br>`oauth/codex.go`<br>`cmd/server/main.go` | 1. 调优 `SafeRoundTripper`（`MaxIdleConnsPerHost: 16`, `MaxConnsPerHost: 64`）；<br>2. 新增按 SSRF 信任域分池的 `netguard.TransportPool` 与 `Close()`；<br>3. `ClientFactory`、`ModelFetcher`、`CodexOAuthManager` 全部接入共享 `TransportPool`（修复 `ModelFetcher` 每次新建客户端泄漏）；<br>4. `ProviderExtraConfig` 新增 `cache_ttl`（`"5m"`/`"1h"`）、`prompt_cache_key_mode`、`context_window`。 |
| **`internal/server/ai/wire/`** | `types.go`<br>`affinity.go` (新增)<br>`anthropic_messages.go`<br>`openai_chat.go`<br>`openai_responses.go`<br>`gemini_generate.go`<br>`*_test.go` | 1. 实现 `DeriveAffinityKey(sessionID, epoch, maxRunes)`（保留 `-e<epoch>` 后缀）；<br>2. `ChatRequest` 新增 `AffinityKey` 与 `EphemeralTail`；<br>3. `AnthropicMessagesDriver` 支持 `EphemeralTail` 置于 BP3 之后及可选 `ttl: "1h"`；<br>4. `OpenAIChatDriver` 补齐 `prompt_cache_key` 与可选亲和头；<br>5. 统一 5 套驱动使用 `AffinityKey` 替代裸 `SessionID`，修复 `oaiRespResolveHTTPClient` 泄漏。 |
| **`internal/server/ai/`** | `context.go`<br>`orchestrator.go`<br>`affinity_breaker.go` (新增)<br>`types.go`<br>`prefix_stability_test.go` (新增) | 1. 拆分 `BuildStaticSystemPrompt`（冻结静态前缀）与 `BuildEphemeralNodeTelemetry`（后置瞬时遥测）；<br>2. 实现首次推理惰性冻结 + 中途增删节点/上下文变更的最小持久化 Delta 注入；<br>3. 实现上游 5xx 粘性熔断换路状态机（`STICKY_HEALTHY -> DEGRADED_PROBING -> EPOCH_BUMPED -> COOLDOWN_GUARD`）；<br>4. 每步更新 `cache_stats_json` 并推送 `session_cache_updated` / `session_affinity_changed` SSE；<br>5. 落地第 5.4 节全部字节级前缀稳定性测试。 |
| **`internal/server/api/`**<br>**`web/src/`** | `api/sessions.go`<br>`api/server.go`<br>`web/src/lib/api.ts`<br>`web/src/lib/sse.ts`<br>`web/src/pages/workbench/*` | 1. `SessionResponse` 返回 `affinity_epoch`、`affinity_key`、`prompt_frozen`、`cache_stats`、`context_budget`；<br>2. 新增 `POST /api/v1/sessions/{id}/affinity/rotate`；<br>3. 前端 `WorkbenchTopBar` 落地 `CacheAffinityBadge` + Popover 详情面板与手动换路按钮（浅/深色 + 移动端 `>=44px`）。 |

**Step 1 验收标准**：
- `go test -race ./...` 全部通过（含字节级前缀稳定性测试、5xx 熔断换路状态机测试、SSRF 信任域隔离池化测试、SQLite Migration 003 兼容测试）；
- 多步 ReAct 排障期间节点持续上报心跳时，Anthropic / OpenAI / DeepSeek 抓包可见 `SystemPrompt` 与历史消息前缀 **0 字节漂移**，第 2 步起 `cache_read_tokens` 显著命中；
- `web/` `npm run build` 与类型检查零报错。

---

### Step 2：双水位批量 Rollup 压缩与审批期限定 Cache Warming（长会话自愈与高阶省费）

> **目标**：解决超长排障会话的上下文溢出问题，并为重度人工审批场景提供安全可控的可选缓存保活。

| 泳道目录 | 核心改动文件 | 具体改造事项 |
| :--- | :--- | :--- |
| **`internal/server/store/`** | `repository.go`<br>`sqlite_repos.go` | 实现 `UpdateRollupState` 原子事务更新与单元测试。 |
| **`internal/server/ai/`** | `rollup.go` (新增)<br>`warmer.go` (新增)<br>`orchestrator.go`<br>`rollup_test.go` (新增)<br>`warmer_test.go` (新增) | 1. 实现混合 Token 估算器 + `selectSafeRollupCut`（严禁劈开 `tool_call`/`tool_result`）；<br>2. 实现双水位主动触发（75%→35%）与 `ErrContextLength` 被动自愈恢复；<br>3. Rollup 摘要请求强制 `PromptCaching=false`、旧工具输出预截断 2000 字符，归档后顺势刷新 `system_prompt_snapshot`；<br>4. 实现可选的**审批等待期限定 Cache Warming**（默认关闭，遵守 `isCacheWarmingReplayable`、`prompt_tokens >= 16K`、`interval = 270s`、`max_refreshes = 3`、`max_tokens = 1` 与即时 `cancel()`）。 |
| **`internal/server/api/`**<br>**`web/src/`** | `api/sessions.go`<br>`api/settings.go`<br>`web/src/pages/workbench/*`<br>`web/src/pages/settings/*` | 1. 新增 `POST /api/v1/sessions/{id}/compact` 手动归档接口；<br>2. 设置页新增「审批期缓存保活（实验性）」开关及说明；<br>3. 工作台 Popover 增加上下文水位进度条与「立即归档」按钮，时间线支持渲染非破坏性归档分割线。 |

**Step 2 验收标准**：
- 模拟 40 步长会话触发 75% 高水位及模拟上游返回 `ErrContextLength` 时，均能安全切点归档且后续工具调用无孤立 `tool_result` 400 报错；归档后原始 `messages` 与 `command_executions` 审计记录 100% 完整；
- Warming 单元测试覆盖：普通 L1 执行不触发、审批通过瞬间中止在途请求、达到 `max_refreshes = 3` 自动停止、小上下文（`< 16K`）不触发、非 adaptive budget-thinking Claude 模型自动跳过。

---

## 11. 风险与边界清单

1. **跨协议切换时的缓存与 Delta 行为**：用户在同一会话中途把 Provider 从 Claude 切换到 OpenAI 时，`TransformMessages` 会重写跨源签名与 `ToolCallID`，这是新 Provider 上的首轮建缓存（不可避免），但 `system_prompt_snapshot` 仍保持稳定，第 2 轮起在新 Provider 上即重新命中缓存。
2. **自定义中转网关拒绝 `prompt_cache_key` 字段**：部分老旧 OpenAI 兼容反代会因未知字段报 HTTP 400。因此 `openai_chat` 驱动在 `CompatFlags.PromptCacheKeyMode == "auto"` 时**仅对官方 `api.openai.com` 默认发送 `prompt_cache_key`**，第三方兼容网关默认不发，仅在用户于高级设置显式开启时启用。
3. **SSRF 安全边界零退化**：`netguard.TransportPool` 严格按信任域隔离，绝不因连接池复用放宽 `PolicyBalanced` / `PolicyStrict` 对云厂商 Provider 访问内网的拦截，也不绕过 `SafeDialContext` 的 `addr.Unmap()` 与 Layer 1 IMDS 硬阻断。
4. **单机 SQLite 锁竞争控制**：所有新增列级原子更新均执行毫秒级单行 `UPDATE ... WHERE id = ?`，且严格在网络 I/O 之外执行（绝不持事务锁等待 LLM 流式响应），维持 `WAL` + `foreign_keys=ON` 高并发稳态。
