# APIS 多模型与多协议 LLM 接入架构设计文档

> **文档状态**：Phase 0 架构设计稿（Rev 2，已根据架构与安全评审意见完成修订；仍处于调研设计阶段，未改动任何业务源码）  
> **适用版本**：APIS v1.x（Go 1.23+ 纯 Go 服务端，零 CGO，零 Node/TS 运行时）  
> **参考实现**：`internal/server/store/*`、`internal/server/ai/*`、`internal/server/api/*`、`web/src/pages/settings/*` 及 `pi/packages/ai/`（只读协议与交互核对）

---

## 1. 背景与设计目标

当前 APIS 中心端仅实现了单一的 OpenAI Chat Completions 协议客户端（`internal/server/ai/client.go`），在接入多模型生态时存在以下局限：

1. **协议单一**：无法原生对接 Anthropic Messages（Claude）、Google Gemini GenerateContent、OpenAI Responses API（GPT-5+/o 系列与 ChatGPT Codex）、以及 Ollama 原生 `/api/chat` NDJSON 协议。
2. **思考与推理元数据丢失**：现有 `store.Message` 仅持久化 `content` 与 `tool_calls_json`，未保留 `thinking/reasoning` 文本及供应商私有重放签名（如 Gemini `thoughtSignature`、Anthropic `thinking.signature` / `redacted_thinking`、OpenAI Responses `reasoning.encrypted_content`、DeepSeek 同轮 `reasoning_content`），导致推理模型在多轮 ReAct 工具调用中出现签名缺失报错、上下文断裂或重复思考。
3. **认证机制单一**：仅支持静态 `API Key`（`Authorization: Bearer`），无法支持 Anthropic `x-api-key`、Gemini `x-goog-api-key`、本地 Ollama 无密钥模式，以及 ChatGPT Plus/Pro（Codex）基于 OAuth 2.0 PKCE 的动态 Token 签发与刷新。
4. **安全边界不足**：自定义 `base_url` 缺少服务端 SSRF 防护与重定向约束，尚需在“云端部署防内网渗透/IMDS 泄露”与“个人自托管内网 Ollama / 私有网关 / 宿主机系统代理可用性”之间建立清晰可控的安全策略。

### 核心工程红线（遵循 `AGENTS.md` 与 `.agents/rules/`）

- **100% 纯 Go 实现**：严禁引入任何 Node.js / TypeScript 运行时；底层 5 套 Wire 协议驱动基于 Go 标准库 `net/http`、`encoding/json`、`bufio`、`crypto/*` 实现，保持服务端单二进制轻量化与 `modernc.org/sqlite` 纯 Go 零 CGO 基线。
- **向后兼容**：存量 SQLite 数据库中的 `llm_providers` 与 `messages` 记录必须通过增量迁移零损平滑升级，老数据默认无感映射为 `openai`（`openai_chat`）。
- **凭证零泄露**：所有 API Key 与 OAuth Token 均采用服务端 `AES-256-GCM` 加密落盘，HTTP API、SSE 事件、日志与前端状态绝不回传明文凭证。
- **并发与取消安全**：所有驱动与 OAuth 刷新遵循 `ctx context.Context` 首参透传、禁止持锁执行网络 I/O（per-provider 锁与独立超时持久化防 refresh token 轮换丢失），通过 `go test -race ./...`。

---

## 2. 数据库现状与向后兼容 SQLite 增量迁移方案

### 2.1 现有表结构现状（Migration `001_init_schema`）

#### (1) `llm_providers` 表（`internal/server/store/migrations.go`）

```sql
CREATE TABLE IF NOT EXISTS llm_providers (
    id                TEXT PRIMARY KEY,
    name              TEXT NOT NULL,
    base_url          TEXT NOT NULL,
    api_key_encrypted TEXT NOT NULL,
    model_id          TEXT NOT NULL,
    temperature       REAL NOT NULL DEFAULT 0.1,
    max_tool_steps    INTEGER NOT NULL DEFAULT 15,
    is_default        INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1))
);
```

对应 Go 模型（`internal/server/store/models.go`）：

- `ID`, `Name`, `BaseURL`, `APIKeyEncrypted`, `ModelID`, `Temperature`, `MaxToolSteps`, `IsDefault`。
- 加密实现：`internal/server/store/crypto.go` 的 `Encryptor`（AES-256-GCM，12 字节随机 nonce，`v1:<base64>` 密文格式），主密钥由 `APIS_MASTER_KEY` 或 `<db-dir>/.master.key` 提供。
- 外键关联：`sessions.llm_provider_id REFERENCES llm_providers(id) ON DELETE SET NULL`。

#### (2) `messages` 表（`internal/server/store/migrations.go`）

```sql
CREATE TABLE IF NOT EXISTS messages (
    id              TEXT PRIMARY KEY,
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    role            TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'tool', 'system')),
    content         TEXT NOT NULL DEFAULT '',
    tool_calls_json TEXT NOT NULL DEFAULT '[]',
    created_at      INTEGER NOT NULL
);
```

当前 `role='assistant'` 仅在 `content` 存纯文本、`tool_calls_json` 存 `[]ai.ToolCall`；`role='tool'` 在 `tool_calls_json` 存 `{"tool_call_id":"...","name":"..."}`。**未保存思考块及供应商重放元数据**。

---

### 2.2 增量迁移方案（Migration `002_llm_providers_multi_protocol`）

采用 SQLite 原生原子事务 `ALTER TABLE ... ADD COLUMN` 方案，**不重建表、不破坏外键 `sessions.llm_provider_id`**。

> **枚举约束设计决策**：`provider_type`、`wire_api` 与 `auth_type` **不设置 SQLite 硬枚举 `CHECK (col IN (...))` 约束**，仅保留 `NOT NULL` 与非空检查；所有合法枚举值与组合校验统一收口在 Go 应用层（`store` 校验函数 + `api` 处理器）。这样未来新增第 8 种供应商（如 Bedrock、Vertex、OpenRouter 等）或新协议时，无需在 SQLite 中执行复杂的建临时表/迁移数据操作。

```sql
-- Migration version: 2
-- Name: 002_llm_providers_multi_protocol

-- 1. 扩展 llm_providers：移除硬枚举 CHECK 约束，仅保非空；枚举合法性由 Go 应用层统一校验
ALTER TABLE llm_providers ADD COLUMN provider_type TEXT NOT NULL DEFAULT 'openai'
    CHECK (length(trim(provider_type)) > 0);

ALTER TABLE llm_providers ADD COLUMN wire_api TEXT NOT NULL DEFAULT 'openai_chat'
    CHECK (length(trim(wire_api)) > 0);

ALTER TABLE llm_providers ADD COLUMN auth_type TEXT NOT NULL DEFAULT 'api_key'
    CHECK (length(trim(auth_type)) > 0);

ALTER TABLE llm_providers ADD COLUMN oauth_tokens_encrypted TEXT NOT NULL DEFAULT '';

ALTER TABLE llm_providers ADD COLUMN oauth_account_id TEXT NOT NULL DEFAULT '';

ALTER TABLE llm_providers ADD COLUMN oauth_expires_at INTEGER;

ALTER TABLE llm_providers ADD COLUMN extra_config_json TEXT NOT NULL DEFAULT '{}';

-- 2. 老数据无缝回填修正：无 API Key 的老记录（例如老用户已配置的本地 Ollama/vLLM）
--    仍保留 provider_type='openai' & wire_api='openai_chat'，并将 auth_type 设为 'none'
UPDATE llm_providers
SET auth_type = 'none'
WHERE TRIM(api_key_encrypted) = '' AND auth_type = 'api_key';

-- 3. 扩展 messages：存储结构化内容块（Text/Thinking/ToolCall/ToolResult）与供应商重放元数据
ALTER TABLE messages ADD COLUMN blocks_json TEXT NOT NULL DEFAULT '';
```

### 2.3 老数据无缝映射与兼容策略

| 维度 | 存量老数据状态 | 迁移后状态 | 运行时兼容行为 |
| :--- | :--- | :--- | :--- |
| **有 Key 的老配置** | `base_url` + `api_key_encrypted` + `model_id` | `provider_type='openai'`, `wire_api='openai_chat'`, `auth_type='api_key'`, `extra_config_json='{}'` | 100% 保持原有 OpenAI Chat Completions 行为，请求 URL 拼接规则、Bearer 鉴权、SSE 解析完全一致。 |
| **无 Key 的老配置**（如本地 Ollama） | `api_key_encrypted=''` | `provider_type='openai'`, `wire_api='openai_chat'`, `auth_type='none'` | 仍走 OpenAI 兼容 `/chat/completions` 且不发送 `Authorization` 头；用户可随时在 UI 中手动改选 `ollama_pro` 原生模式。 |
| **历史 `messages` 行** | `blocks_json=''` | 保持为空字符串 | `Orchestrator.buildPromptMessages` 检测到 `blocks_json == ""` 时，自动降级按原有 `content` + `tool_calls_json` 重建 `ai.UnifiedMessage`，完全兼容历史会话恢复与继续排查。 |
| **新写入 `messages` 行** | N/A | **双写**：`content` 存可见正文、`tool_calls_json` 存兼容结构、`blocks_json` 存完整 `MessageBlocksEnvelope` | 既保证前端旧消息渲染与审计查询零回归，又为同模型多轮 ReAct 完整保留 `thinking`、`signature`、`thoughtSignature`、`response_id` 等重放数据。 |

#### `store.LLMProvider` 结构体变更（`internal/server/store/models.go`）

```go
type ProviderType string

const (
	ProviderTypeOpenAI     ProviderType = "openai"
	ProviderTypeClaude     ProviderType = "claude"
	ProviderTypeGemini     ProviderType = "gemini"
	ProviderTypeDeepSeek   ProviderType = "deepseek"
	ProviderTypeOpenCodeGo ProviderType = "opencode_go"
	ProviderTypeOllamaPro  ProviderType = "ollama_pro"
	ProviderTypeCodex      ProviderType = "codex"
)

type WireAPI string

const (
	WireAPIOpenAIChat        WireAPI = "openai_chat"
	WireAPIOpenAIResponses   WireAPI = "openai_responses"
	WireAPIAnthropicMessages WireAPI = "anthropic_messages"
	WireAPIGeminiGenerate    WireAPI = "gemini_generate"
	WireAPIOllamaChat        WireAPI = "ollama_chat"
)

type AuthType string

const (
	AuthTypeAPIKey     AuthType = "api_key"
	AuthTypeOAuthCodex AuthType = "oauth_codex"
	AuthTypeNone       AuthType = "none"
)

type LLMProvider struct {
	ID                   string
	Name                 string
	ProviderType         ProviderType
	WireAPI              WireAPI
	AuthType             AuthType
	BaseURL              string
	APIKeyEncrypted      string
	OAuthTokensEncrypted string
	OAuthAccountID       string
	OAuthExpiresAt       *time.Time
	ModelID              string
	Temperature          float64
	MaxToolSteps         int
	ExtraConfigJSON      string
	IsDefault            bool
}
```

> **存储层新增并发原子更新接口**：在 `LLMProviderRepository` 新增 `UpdateOAuthTokens(ctx context.Context, id, tokensEncrypted, accountID string, expiresAt *time.Time) error`，仅更新 OAuth 凭证三列，避免后台自动刷新覆盖用户同时修改的 `name`/`temperature`/`model_id`。

---

## 3. 三层架构设计

为避免“每个供应商写一套重复的 HTTP/SSE 解析与 ReAct 胶水代码”，`internal/server/ai` 采用严格的**三层解耦架构**：

```mermaid
flowchart TB
    subgraph OrchestratorLayer["编排层 (internal/server/ai/orchestrator.go)"]
        ORCH["ReAct Orchestrator\n多节点并发执行 / Guard AST 审批 / 截断管道 / SSE 推送"]
        XFORM["Transcript Transformer\n跨供应商重放清洗 / DeepSeek 轮次边界 / ToolCall ID 归一化 / 中段 System 规整与合并"]
    end

    subgraph Layer1["Layer 1: 统一模型与抽象契约 (internal/server/ai)"]
        MSG["UnifiedMessage & ContentBlock\nText / Thinking / ToolCall / ToolResult + VendorMeta"]
        EVT["StreamEvent 接口与 EventSink\nTextDelta / ThinkingDelta / ToolCallDelta / Usage / Done / Error"]
        CLIENT["LLMClient 接口 & ClientFactory"]
    end

    subgraph Layer3["Layer 3: 7 种供应商模式 Preset & Adapter (internal/server/ai/providers/)"]
        P1["openai"]
        P2["claude"]
        P3["gemini"]
        P4["deepseek"]
        P5["opencode_go"]
        P6["ollama_pro"]
        P7["codex (+ CodexOAuthManager)"]
    end

    subgraph Layer2["Layer 2: 5 套纯 Go Wire 协议驱动 (internal/server/ai/wire/)"]
        W1["openai_chat\nPOST /chat/completions (SSE)"]
        W2["openai_responses\nPOST /responses | /codex/responses (SSE)"]
        W3["anthropic_messages\nPOST /v1/messages (SSE)"]
        W4["gemini_generate\nPOST /models/{m}:streamGenerateContent?alt=sse (SSE)"]
        W5["ollama_chat\nPOST /api/chat (NDJSON)"]
    end

    subgraph SecurityNet["统一安全传输层 (internal/server/ai/netguard/)"]
        HTTP["SafeHTTPClient\nProxyFromEnvironment / 目标校验 / SafeDialContext(Unmap) / 禁重定向 / 响应限流"]
    end

    ORCH --> XFORM --> MSG
    ORCH --> CLIENT
    CLIENT --> P1 & P2 & P3 & P4 & P5 & P6 & P7
    P1 --> W1 & W2
    P2 --> W3
    P3 --> W4
    P4 --> W1
    P5 --> W1 & W2 & W3 & W4
    P6 --> W5 & W1
    P7 --> W2
    W1 & W2 & W3 & W4 & W5 --> HTTP
    W1 & W2 & W3 & W4 & W5 -.-> EVT
```

---

### 3.1 Layer 1：统一消息模型、Transcript 规整与流式事件接口（`internal/server/ai`）

#### (1) 统一内容块与消息模型

借鉴 `pi/packages/ai/src/types.ts` 的块式（Block-based）内容抽象，将消息模型从扁平的 OpenAI `ChatMessage` 升级为顺序保真的 `[]ContentBlock`，显式覆盖 Text、ToolCall、ToolResult、Thinking/Reasoning 与各家私有重放元数据：

```go
type BlockType string

const (
	BlockTypeText       BlockType = "text"
	BlockTypeThinking   BlockType = "thinking"
	BlockTypeToolCall   BlockType = "tool_call"
	BlockTypeToolResult BlockType = "tool_result"
)

// ContentBlock 是跨协议统一内容块（按模型输出顺序严格保序）。
type ContentBlock struct {
	Type BlockType `json:"type"`

	// --- BlockTypeText ---
	Text string `json:"text,omitempty"`
	// TextSignature 承载文本块私有重放元数据：
	//   - OpenAI Responses: {"v":1,"id":"msg_xxx","phase":"commentary|final_answer"}
	//   - Gemini: 该 text part 附带的 base64 thoughtSignature（部分轮次挂在最后一个 text part 上）
	TextSignature string `json:"text_signature,omitempty"`

	// --- BlockTypeThinking ---
	Thinking string `json:"thinking,omitempty"`
	// Redacted 为 true 时表示思考内容被安全策略密文折叠（如 Anthropic redacted_thinking），
	// 此时加密载荷位于 ThinkingSignature，重放时原样回传不可篡改。
	Redacted bool `json:"redacted,omitempty"`
	// ThinkingSignature 承载思考块私有重放元数据：
	//   - Anthropic: signature_delta 拼接后的签名串，或 redacted_thinking.data
	//   - Gemini: thought=true part 上的 base64 thoughtSignature
	//   - OpenAI Responses / Codex: 完整序列化后的 ResponseReasoningItem JSON（含 encrypted_content）
	//   - OpenAI Chat 兼容网关: 原始字段名（"reasoning_content"|"reasoning"|"reasoning_text"）或 JSON 编码的 reasoning_details
	ThinkingSignature string `json:"thinking_signature,omitempty"`

	// --- BlockTypeToolCall ---
	ToolCallID string `json:"tool_call_id,omitempty"` // 统一 ID（OpenAI Responses 为 "{call_id}|{item_id}"）
	ToolName   string `json:"tool_name,omitempty"`
	// Arguments 始终保存标准 JSON 对象字符串（如 `{"node_id":"...","command":"..."}`），
	// 避免不同驱动间 map/string 反复编解码失真。
	Arguments string `json:"arguments,omitempty"`
	// ThoughtSignature 专用于 Gemini functionCall part 附带的 base64 thoughtSignature。
	// Gemini 2.5/3+ 要求在多轮工具调用重放时原样挂回对应的 functionCall part。
	ThoughtSignature string `json:"thought_signature,omitempty"`

	// --- BlockTypeToolResult ---
	ToolResultText string `json:"tool_result_text,omitempty"`
	IsError        bool   `json:"is_error,omitempty"`
}

// MessageOrigin 标识该条 Assistant 消息由哪个供应商/协议/模型生成，
// 供 Transcript Transformer 判断是否允许重放私有签名与思考块。
type MessageOrigin struct {
	ProviderType store.ProviderType `json:"provider_type,omitempty"`
	WireAPI      store.WireAPI      `json:"wire_api,omitempty"`
	ModelID      string             `json:"model_id,omitempty"`
	ResponseID   string             `json:"response_id,omitempty"`
}

// UnifiedMessage 是 internal/server/ai 内部唯一标准消息结构。
type UnifiedMessage struct {
	Role   string         `json:"role"` // "system" | "user" | "assistant" | "tool_result"
	Blocks []ContentBlock `json:"blocks"`
	Origin *MessageOrigin `json:"origin,omitempty"` // 仅 assistant 消息携带
}
```

#### (2) Transcript Transformer 确定性清洗与重放规则

在每次调用 Wire 驱动前，`TransformMessages(messages, targetSpec)` 执行 5 条确定性规整规则（参考 `pi/packages/ai/src/api/transform-messages.ts`）：

1. **同源签名重放 vs 跨模型剥离**：
   - 仅当 `msg.Origin` 与当前目标的 `(ProviderType, WireAPI, ModelID)` 完全一致时，保留 `BlockTypeThinking` 以及 `ThinkingSignature` / `TextSignature` / `ThoughtSignature` 原样重放。
   - 跨模型或跨协议切换时（如用户在工作台顶部栏中途将 Gemini 切换为 Claude）：丢弃异源 `BlockTypeThinking`、剥离全部私有签名，并对 `ToolCallID` 做目标协议归一化（同时重写对应 `ToolResult.ToolCallID` 映射表）。
2. **DeepSeek 当前轮次 / 历史轮次 `reasoning_content` 边界规则**：
   - 按**最后一条非空用户文本消息（`role == "user"`）的索引 `lastUserIdx`** 划分对话轮次：
     - **当前轮次（`index > lastUserIdx`）**：当前 ReAct 排查轮次内所有 `assistant` 消息（尤其是发起 `tool_call` 的中间步骤）**必须保留并回传 `reasoning_content`**（若模型该步未返回思考内容，补发空字符串 `""` 以满足 `requiresReasoningContentOnAssistantMessages`）。
     - **历史轮次（`index < lastUserIdx`）**：上一轮及更早的 `assistant` 消息在发送给 DeepSeek API 时**一律剥离 `reasoning_content` 字段**（SQLite 持久化记录不受影响），严格符合 DeepSeek 官方多轮工具调用规范，避免旧思维链膨胀上下文或引发 400 拒绝。
3. **孤儿工具调用兜底**：
   - 若某 `assistant` 包含未闭合的 `ToolCall`（例如前一次排查被管理员一键中止），在下一条 `user`/`assistant` 消息之前或消息末尾自动合成 `ToolResult{IsError: true, ToolResultText: "命令未返回结果（会话曾中断）"}`，避免 Anthropic / OpenAI / Gemini 拒绝整段会话历史。
4. **中段 `system` 消息转换（针对 APIS 节点作用域变更分割线与 `SummarizeTurn`）**：
   - APIS 在动态增删节点时会写入 `role: "system"` 分割线（如 `— 已将节点 web-02 加入本次排障 —`），`SummarizeTurn` 也会在尾部追加总结指令。
   - `openai_chat`、`openai_responses`、`ollama_chat` 原生保留中段 `system`（或 `developer`）消息；
   - **`anthropic_messages` 与 `gemini_generate` 协议禁止对话数组中间出现 `role: "system"`**：Transformer 自动将对话体中的非首条 `system` 消息转为带 `[系统上下文更新]\n` 前缀的 `user` 文本块。
5. **相邻同角色消息自动合并（Anthropic / Gemini 角色交替硬约束）**：
   - 经过连续 `tool_result` 合并或中段 `system -> user` 转换后，可能出现连续多条 `user`（例如 `tool_result` 对应的 `user` 紧跟一条 `[系统上下文更新]` 的 `user`，再紧跟用户的下一条提问）或连续多条 `assistant`。
   - 驱动层（或 Transformer 针对 `anthropic_messages` / `gemini_generate`）在序列化前执行相邻同角色合并：将连续同角色消息的 `content[]` / `parts[]` 按原顺序拼接为单条消息，严格保证最终发送序列满足 `user` / `assistant(model)` 交替合法性。

#### (3) 统一请求、响应与流式事件接口（`StreamEvent`）

```go
type ThinkingLevel string

const (
	ThinkingLevelOff     ThinkingLevel = "off"
	ThinkingLevelMinimal ThinkingLevel = "minimal"
	ThinkingLevelLow     ThinkingLevel = "low"
	ThinkingLevelMedium  ThinkingLevel = "medium"
	ThinkingLevelHigh    ThinkingLevel = "high"
	ThinkingLevelMax     ThinkingLevel = "max"
)

type StopReason string

const (
	StopReasonStop    StopReason = "stop"
	StopReasonToolUse StopReason = "tool_use"
	StopReasonLength  StopReason = "length"
	StopReasonError   StopReason = "error"
	StopReasonAborted StopReason = "aborted"
)

type StreamEventType string

const (
	StreamEventStart         StreamEventType = "start"
	StreamEventTextStart     StreamEventType = "text_start"
	StreamEventTextDelta     StreamEventType = "text_delta"
	StreamEventTextEnd       StreamEventType = "text_end"
	StreamEventThinkingStart StreamEventType = "thinking_start"
	StreamEventThinkingDelta StreamEventType = "thinking_delta"
	StreamEventThinkingEnd   StreamEventType = "thinking_end"
	StreamEventToolCallStart StreamEventType = "toolcall_start"
	StreamEventToolCallDelta StreamEventType = "toolcall_delta"
	StreamEventToolCallEnd   StreamEventType = "toolcall_end"
	StreamEventUsage         StreamEventType = "usage"
	StreamEventDone          StreamEventType = "done"
	StreamEventError         StreamEventType = "error"
)

type StreamEvent struct {
	Type         StreamEventType `json:"type"`
	BlockIndex   int             `json:"block_index,omitempty"`
	TextDelta    string          `json:"text_delta,omitempty"`
	ThinkDelta   string          `json:"think_delta,omitempty"`
	ToolCallID   string          `json:"tool_call_id,omitempty"`
	ToolName     string          `json:"tool_name,omitempty"`
	ArgsDelta    string          `json:"args_delta,omitempty"`
	ToolCall     *ContentBlock   `json:"tool_call,omitempty"`
	Usage        *TokenUsage     `json:"usage,omitempty"`
	StopReason   StopReason      `json:"stop_reason,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
}

// TokenUsage 扩展字段当前阶段仅输出至结构化服务端日志（slog）及可选 SSE 事件字段，
// 不修改现有 command_executions 等审计表结构。
type TokenUsage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens"`
}

type ChatRequest struct {
	SessionID      string           // 用于 prompt_cache_key / Codex session-id / x-opencode-session
	Model          string
	SystemPrompt   string           // 独立承载首条系统提示词，由各 Wire 驱动按协议放置
	Messages       []UnifiedMessage // 对话历史（可含中段系统分割线，由 Transformer 规整）
	Tools          []ToolDefinition
	ToolChoice     string           // "auto" | "none" | "any"
	Temperature    *float64
	MaxTokens      int
	ThinkingLevel  ThinkingLevel
	ThinkingBudget int
}

type ChatResponse struct {
	ID            string
	Model         string
	Blocks        []ContentBlock
	StopReason    StopReason
	RawStopReason string
	Usage         *TokenUsage
	Origin        MessageOrigin
}

// LLMClient 是 Orchestrator 与 API 测试层依赖的唯一核心接口。
type LLMClient interface {
	StreamChat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent)) (*ChatResponse, error)
	TestConnection(ctx context.Context) (*ConnectionTestResult, error)
}
```

#### (4) 与现有 SSE 事件流的向后兼容映射

`Orchestrator` 消费 `onEvent(ev StreamEvent)` 时，无缝映射到现有 `ai.Event`（`EventAssistantDelta`）：

- `StreamEventTextDelta` → `EventAssistantDelta{Delta: &StreamDelta{Content: ev.TextDelta}}`
- `StreamEventThinkingDelta` → `EventAssistantDelta{Delta: &StreamDelta{ReasoningContent: ev.ThinkDelta}}`
- `StreamEventToolCallStart / Delta` → `EventAssistantDelta{Delta: &StreamDelta{ToolCallDeltas: [...]}}`
- `StreamEventDone` → `EventAssistantDelta{Delta: &StreamDelta{FinishReason: string(ev.StopReason)}}`
- `Usage` 随 `slog.Info` 记录（脱敏无正文）及作为可选字段附带在 `EventAssistantMessage` / `EventRunCompleted` 中，**不改动审计表 Schema**。

---

### 3.2 Layer 2：5 套底层 Wire 协议驱动契约、URL 规范化与差异清单

所有 Wire 驱动位于 `internal/server/ai/wire/`，实现统一内部接口 `Driver`，由 Layer 3 供应商 Preset 组装参数后调用。

#### (1) 5 套 Wire 驱动 `normalizeEndpointURL` 规范化规则表

为彻底杜绝用户输入带或不带 `/v1`、带尾部 `/` 或直接粘贴完整端点路径导致的重复拼接（尤其是 `anthropic_messages` 拼出 `/v1/v1/messages`），所有驱动必须实现确定性 `normalizeEndpointURL(baseURL, modelID, flavor)`：

| Wire 驱动 | 输入样例 `base_url` | 规范化规则（均先 `strings.TrimRight(baseURL, "/")`） | 规范化结果 |
| :--- | :--- | :--- | :--- |
| **`openai_chat`** | `https://api.openai.com/v1`<br>`https://api.deepseek.com`<br>`https://proxy.lan/openai/v1/chat/completions` | 若已以 `/chat/completions` 结尾 → 原样返回；<br>否则直接追加 `/chat/completions`（保留已有 `/v1` 或自定义子路径）。 | `https://api.openai.com/v1/chat/completions`<br>`https://api.deepseek.com/chat/completions`<br>`https://proxy.lan/openai/v1/chat/completions` |
| **`openai_responses`**（标准模式） | `https://api.openai.com/v1`<br>`https://opencode.ai/zen/go/v1/responses` | 若已以 `/responses` 结尾 → 原样返回；<br>否则追加 `/responses`。 | `https://api.openai.com/v1/responses`<br>`https://opencode.ai/zen/go/v1/responses` |
| **`openai_responses`**（Codex 模式） | `https://chatgpt.com/backend-api`<br>`https://chatgpt.com/backend-api/codex`<br>`https://chatgpt.com/backend-api/codex/responses` | 对齐 `pi/packages/ai/src/api/openai-codex-responses.ts:673-679`：<br>① 已以 `/codex/responses` 结尾 → 原样返回；<br>② 已以 `/codex` 结尾 → 追加 `/responses`；<br>③ 否则追加 `/codex/responses`。 | 统一为：<br>`https://chatgpt.com/backend-api/codex/responses` |
| **`anthropic_messages`** | `https://api.anthropic.com`<br>`https://api.anthropic.com/v1`<br>`https://opencode.ai/zen/go/anthropic`<br>`https://opencode.ai/zen/go/anthropic/v1`<br>`https://proxy.lan/v1/messages` | ① 已以 `/messages` 结尾 → 原样返回；<br>② **已以 `/v1` 结尾 → 仅追加 `/messages`（严禁拼出 `/v1/v1/messages`）**；<br>③ 否则追加 `/v1/messages`。 | `https://api.anthropic.com/v1/messages`<br>`https://api.anthropic.com/v1/messages`<br>`https://opencode.ai/zen/go/anthropic/v1/messages`<br>`https://opencode.ai/zen/go/anthropic/v1/messages`<br>`https://proxy.lan/v1/messages` |
| **`gemini_generate`** | `https://generativelanguage.googleapis.com/v1beta`<br>`https://generativelanguage.googleapis.com`<br>`https://opencode.ai/zen/go/google/v1beta` | ① 清洗 `modelID`：`cleanModel = strings.TrimPrefix(modelID, "models/")`；<br>② 若 `base_url` 已含 `:streamGenerateContent` → 解析 URL 补齐 `alt=sse`；<br>③ 若官方域名未带 `/v1` 或 `/v1beta` → 补 `/v1beta`；<br>④ 拼接 `{base}/models/{url.PathEscape(cleanModel)}:streamGenerateContent?alt=sse`。 | `https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse` |
| **`ollama_chat`** | `https://ollama.com`<br>`http://127.0.0.1:11434`<br>`http://127.0.0.1:11434/v1`<br>`http://127.0.0.1:11434/api/chat` | ① 已以 `/api/chat` 结尾 → 原样返回；<br>② 若以 `/v1` 结尾（用户误填 OpenAI 兼容前缀）→ 剥离 `/v1` 后追加 `/api/chat`；<br>③ 否则追加 `/api/chat`。 | `https://ollama.com/api/chat`<br>`http://127.0.0.1:11434/api/chat`<br>`http://127.0.0.1:11434/api/chat`<br>`http://127.0.0.1:11434/api/chat` |

#### (2) 5 套 Wire 协议核心差异总览矩阵

| 对比维度 | `openai_chat` | `openai_responses` | `anthropic_messages` | `gemini_generate` | `ollama_chat` |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **流式传输格式** | SSE (`data: {...}`, 终止 `data: [DONE]`) | SSE (`event: response.*` + `data: {...}`) | SSE (`event: message_*` / `content_block_*` + `data: {...}`) | SSE (`data: {...}` 每帧为 `GenerateContentResponse` 增量) | **NDJSON**（每行一个 JSON 对象，末帧 `"done": true`） |
| **认证请求头** | `Authorization: Bearer <key>` | `Authorization: Bearer <key>`（Codex 附加 `chatgpt-account-id`） | `x-api-key: <key>` + `anthropic-version: 2023-06-01` | **`x-goog-api-key: <key>`**（严禁放 URL `?key=`） | 可选 `Authorization: Bearer <key>`（Cloud/Pro 必带，本地可空） |
| **System Prompt 位置** | `messages[0]`（`role: "system"` 或推理模型 `role: "developer"`） | `input[0]`（`role: "developer"` 或 `"system"`；**不发顶层 `instructions`**，核实见下） | 顶层 `system: [{type:"text", text:..., cache_control?...}]` | 顶层 `systemInstruction: {parts:[{text:...}]}` | `messages[0]`（`role: "system"`） |
| **中段 System 与合并** | 原生支持中段 `system` | 原生支持中段 `developer`/`system` | 转为 `[系统上下文更新]` `user` 块并**合并相邻同角色消息** | 转为 `[系统上下文更新]` `user` 块并**合并相邻同角色消息** | 原生支持中段 `system` |
| **Max Tokens 字段** | `max_completion_tokens`（OpenAI）或 `max_tokens`（DeepSeek/兼容网关） | `max_output_tokens`（最小 16） | `max_tokens`（**必填**，默认 `8192`） | `generationConfig.maxOutputTokens` | `options.num_predict` |
| **工具定义格式** | `tools: [{type:"function", function:{name,description,parameters}}]` | `tools: [{type:"function", name, description, parameters, strict?}]`（扁平无嵌套 `function`） | `tools: [{name, description, input_schema}]` | `tools: [{functionDeclarations:[{name, description, parametersJsonSchema}]}]` | `tools: [{type:"function", function:{name,description,parameters}}]` |
| **ToolCall 输出形态** | `delta.tool_calls[].function.arguments`（增量 JSON 字符串） | `response.output_item.added(function_call)` + `response.function_call_arguments.delta/done` | `content_block_start(tool_use)` + `input_json_delta` + `content_block_stop` | `candidates[0].content.parts[].functionCall`（**整块 JSON 对象** `{name, args, id?}`） | `message.tool_calls[].function`（**整块 JSON 对象** `{name, arguments}`，常无 `id`） |
| **ToolResult 回传格式** | 每条结果单独 `role:"tool"`, `tool_call_id`, `content` | 顶层 `input` 项：`{type:"function_call_output", call_id, output}` | 连续 ToolResult **合并**为单条 `role:"user"`, `content:[{type:"tool_result", tool_use_id, content, is_error}]` | 连续 ToolResult **合并**为单条 `role:"user"`, `parts:[{functionResponse:{name, id?, response:{output\|error}}}]` | 每条结果 `role:"tool"`, `tool_name`（及 `content` 字符串） |
| **ToolCall ID 约束** | OpenAI 限长 `<= 40` 字符；来自 Responses 的 `call\|fc` 需拆解/截断哈希 | 内部双段 `{call_id}\|{item_id}`，重放 `item_id` 须以 `fc_` 开头且 `<= 64` 字符 | 正则 `^[a-zA-Z0-9_-]{1,64}$` | Gemini 3+ 要求显式 `id`（`^[a-zA-Z0-9_-]{1,64}$`）；2.5 本地合成全局唯一 ID 追踪 | 协议无 `id` 时合成**跨轮全局唯一 ID**（如 `ocall_<8位随机hex>_<idx>`，严禁仅按单轮索引计数防冲突） |
| **Thinking 请求开关** | 按 `ThinkingFormat`：`reasoning_effort` / `thinking:{type:"enabled"}`（DeepSeek） / `enable_thinking`（Qwen） | `reasoning:{effort, summary:"auto"}` + `include:["reasoning.encrypted_content"]` | 自适应：`thinking:{type:"adaptive", display:"summarized"}` + `output_config:{effort}`；预算式：`thinking:{type:"enabled", budget_tokens}` | Gemini 3+/4+：`thinkingConfig:{includeThoughts:true, thinkingLevel}`；Gemini 2.5：`thinkingConfig:{includeThoughts:true, thinkingBudget}` | 顶层 `think: true\|false`（或模型支持的级别字符串） |
| **Thinking 解析与重放** | 按优先级读 `delta.reasoning_content` / `delta.reasoning` / `delta.reasoning_text` 取首个非空；DeepSeek 仅**当前轮次**回传 | 流式读 `reasoning_summary_text.delta` / `reasoning_text.delta`；`output_item.done` 将完整 `reasoning` JSON 存入 `ThinkingSignature` 重放 | 流式读 `thinking_delta` + `signature_delta` 及 `redacted_thinking.data`；重放带回 `{type:"thinking", thinking, signature}` 或 `redacted_thinking` | `part.thought == true` 判为思考块；`part.thoughtSignature` 可位于 **thinking / text / functionCall 任意 part**，按原 part 位置保真回传（校验 base64） | 流式读 `message.thinking`；历史记录保存思考文本供前端展示，按需透传 |
| **Usage 统计差异** | `stream_options:{include_usage:true}`；兼容 `prompt_tokens_details.cached_tokens` 与 DeepSeek `prompt_cache_hit_tokens` | `response.completed.response.usage`（`input_tokens` 含 `cached_tokens`，须扣减） | `message_start` + `message_delta` 增量合并；`total = input + output + cache_read + cache_write` | `usageMetadata`（`input = prompt - cached`；`output = candidates + thoughts`） | 末帧 `done:true` 返回 `prompt_eval_count` 与 `eval_count` |
| **终止完整性校验** | 须见 `finish_reason` 或 `[DONE]` | **必须**收到 `response.completed` 或 `response.incomplete`；拒绝含未完成 `function_call` 的早退流 | **必须**收到 `message_stop` 与 `stop_reason`；`error` SSE 事件直接报错 | **必须**收到 `candidate.finishReason`，若被拦截读 `promptFeedback.blockReason` | **必须**收到 `"done": true` 帧；流提前 EOF 报错 |

#### (3) Codex Responses 协议源码核实记录（来自 `pi/packages/ai/`）

针对 `chatgpt.com/backend-api/codex/responses` 协议细节，已逐行核对以下本地参考源文件：

- `pi/packages/ai/src/api/openai-codex-responses.ts`（L45-46、L84-101、L277-309、L574-603、L673-679、L1651-1707）
- `pi/packages/ai/src/api/openai-responses-shared.ts`（L309-333）
- `pi/packages/ai/src/api/openai-prompt-cache.ts`（L1-8）
- `pi/packages/ai/src/auth/oauth/openai-codex.ts`（L22-35、L289-308）
- `pi/packages/ai/test/openai-codex-stream.test.ts`（L217-219、L657-725、L813-955、L1077-1097）

**核实结论**：
1. **系统提示词位置（`instructions` vs `input[0]`）**：
   - Codex Responses **不发送顶层 `instructions` 字段**（`openai-codex-stream.test.ts:1093` 显式断言 `not.toHaveProperty("instructions")`）。
   - 系统提示词作为 `input[0]` 的 `{ "role": "developer", "content": "..." }` 条目发送（`openai-responses-shared.ts:310,332`）。原因为 GPT-6.2+ 等新后端会将顶层 `instructions` 追加在 `input` 之后导致跨轮 Prompt Cache 失效（`openai-codex-responses.ts:574-575`）。
   - 同时保留对异常兼容代理的防御：仅当未配置 `SystemPrompt` 时不注入 `developer` 项，不伪造空字符串。
2. **真实 HTTP 请求头与 `prompt_cache_key`**：
   - `Authorization: Bearer <access_token>`（`openai-codex-responses.ts:1683`）
   - `chatgpt-account-id: <account_id>`（从 JWT `access_token` 的 `payload["https://api.openai.com/auth"].chatgpt_account_id` 提取，`openai-codex-responses.ts:46,1651-1662,1684`）
   - `OpenAI-Beta: responses=experimental`（SSE 路径固定值，`openai-codex-responses.ts:1697`）
   - `originator: apis`（每次请求必带，`pi` 侧为 `"pi"`，`openai-codex-responses.ts:292-293`；OAuth authorize URL 同步传递）
   - `session-id: <clamped_session_id>`（**核实为连字符 `session-id`，严禁写为下划线 `session_id`**！`openai-codex-responses.ts:1702` 与 `openai-codex-stream.test.ts:718-719` 明确断言 `headers.get("session-id") === sessionId` 且 `headers.has("session_id") === false`）
   - `x-client-request-id: <clamped_session_id>`（与 `session-id` 同步在存在 `sessionId` 且未禁用缓存时发送，`openai-codex-responses.ts:1701-1704`）
   - `accept: text/event-stream`、`content-type: application/json`（`openai-codex-responses.ts:1698-1699`；纯 Go 直接发送未压缩 JSON，`openai-codex-responses.ts:214-216,398-402` 表明后端原生支持未压缩 JSON）
   - **请求体 `prompt_cache_key`**：填入按 **64 个 Unicode 字符（rune）截断** 后的 `sessionId`（`clampOpenAIPromptCacheKey`，`openai-prompt-cache.ts:1-8`、`openai-codex-responses.ts:278,600`），`session-id` 请求头同样使用该 64 字符截断值（`openai-codex-stream.test.ts:813-907`）；无 `sessionId` 或禁用缓存时二者均省略。
3. **强制请求体约束**：`store: false`、`stream: true`、`include: ["reasoning.encrypted_content"]`、`parallel_tool_calls: true`、`text: {"verbosity": "low"}`；因此 Codex 的 `TestConnection` **必须使用 `stream: true` 流式探针**，收到首个 `function_call` 或 `response.completed` 即完成验收。

#### (4) 其他 4 套 Wire 驱动的关键工程细节

1. **`openai_chat` 驱动**：
   - 按 `["reasoning_content", "reasoning", "reasoning_text"]` 优先级取首个非空思考字段，防止部分代理重复回传导致思考内容翻倍。
   - `TestConnection`：带 `ping` 工具探测，若返回 400 拒绝 `tools` 则自动降级纯文本探针并标注 `tool_calling_supported: false`。
2. **`anthropic_messages` 驱动**：
   - 自实现 RFC 标准 Go `SSEDecoder`（处理 `event:` 与多行 `data:`），监听 `message_start`、`content_block_*`、`message_delta`、`message_stop`、`error`。
   - 开启思考时自动省略 `temperature`；历史思考块缺 `signature` 时不发送非法空签名。
   - **Prompt Caching 断点上限约束（`<= 3`）**：Anthropic 官方允许单次请求最多 4 个 `cache_control` 断点，本驱动严格限制**最多设置 3 个 `ephemeral` 断点**（留出 1 个安全余量）：
     1. `system` 数组最后一个文本块；
     2. `tools` 数组最后一个工具定义；
     3. `messages` 数组中最后一条 `user` 消息的最后一个内容块（`text` 或 `tool_result`）。
     绝不对中间历史消息打标，避免触碰 4 断点上限触发 HTTP 400。
3. **`gemini_generate` 驱动**：
   - 仅使用 `x-goog-api-key` 请求头；严格区分 `part.Thought == true` 与 `part.ThoughtSignature`；空文本但带 `thoughtSignature` 的 part 重放时必须保留；重放前校验 base64 合法性（`^[A-Za-z0-9+/_-]+={0,2}$` 且长度 `% 4 == 0`）。
   - `parametersJsonSchema` 递归将 `const` 改写为单值 `enum`。
4. **`ollama_chat` 驱动**：
   - `bufio.Reader.ReadBytes('\n')` 逐行解码 NDJSON（单行上限 4 MiB 防 OOM）。
   - 兼容 `arguments` 为 JSON Object（标准）或 JSON String（少数代理），内部统一为 JSON 字符串，重放时反序列化为 JSON Object。
   - **合成 `tool_call_id` 跨轮唯一性**：当 Ollama 响应未提供 `tool_call.id` 时，使用 `fmt.Sprintf("ocall_%s_%d", randomHex(4), idx)` 生成跨轮全局唯一 ID，避免多轮 ReAct 中第 1 轮与第 2 轮工具调用 ID 碰撞。

---

### 3.3 Layer 3：7 种供应商模式 Preset 与特化逻辑

后端维护单一真相源 `ProviderPresetRegistry`（并通过 `GET /api/v1/settings/llm-providers/presets` 下发给前端）。

| `provider_type` | 显示名称 | 默认 `base_url` | 默认 `wire_api`（可选切换） | 认证方式 (`auth_type`) | 推荐默认/示例 Model ID | 关键特化逻辑与默认参数 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **`openai`** | OpenAI / OpenAI 兼容 | `https://api.openai.com/v1` | `openai_chat`（可选 `openai_responses`） | `api_key`（兼容本地网关允许 `none`） | `gpt-4o` / `gpt-5.4` | • 老数据默认映射目标，支持任意 OpenAI 兼容中转/OneAPI/vLLM。<br>• 官方 `api.openai.com` 自动启用 `max_completion_tokens` 与 `store: false`（`openai_responses` 模式）；自定义第三方域名默认保守兼容 `max_tokens`。<br>• 默认 `temperature=0.1`、`max_tool_steps=15`。 |
| **`claude`** | Anthropic Claude | `https://api.anthropic.com` | `anthropic_messages` | `api_key`（`x-api-key`） | `claude-sonnet-4-6` / `claude-opus-4-6` | • 必带 `anthropic-version: 2023-06-01`。<br>• 默认 `max_tokens=8192`。<br>• 开启思考时自动省略 `temperature`；按模型代数选 `adaptive` + `effort` 或 `enabled` + `budget_tokens` + `interleaved-thinking-2025-05-14`。<br>• 默认开启 `ephemeral` Prompt Caching（严格 `<= 3` 断点）。 |
| **`gemini`** | Google Gemini | `https://generativelanguage.googleapis.com/v1beta` | `gemini_generate` | `api_key`（`x-goog-api-key` Header） | `gemini-2.5-pro` / `gemini-3-flash-preview` | • 严禁 URL `?key=` 传参。<br>• 自动识别 Gemini 3+/4+ 使用 `thinkingLevel` 与显式 `functionCall.id`，Gemini 2.5 使用 `thinkingBudget`。<br>• 严格保留并回放 `text` / `thinking` / `functionCall` 上的 `thoughtSignature`。 |
| **`deepseek`** | DeepSeek | `https://api.deepseek.com` | `openai_chat` | `api_key`（Bearer） | `deepseek-chat` / `deepseek-reasoner` | • `maxTokensField = "max_tokens"`，`supportsStore = false`。<br>• 思考开关：`thinking: {"type": "enabled"\|"disabled"}`。<br>• **轮次边界规则**：仅在**当前轮次**（最后一条 `user` 消息之后）回传每条 `assistant` 的 `reasoning_content`（缺失补 `""`），**历史轮次**自动剥离 `reasoning_content`。<br>• `usage` 兼容 `prompt_cache_hit_tokens`。 |
| **`opencode_go`** | OpenCode Go | `https://opencode.ai/zen/go/v1`（按模型系列自动联动子端点，见下） | 随模型系列默认联动（可手动覆盖） | `api_key`（随所选 Wire 协议走 Bearer / `x-api-key` / `x-goog-api-key`） | `deepseek-v4.1-flash` / `qwen3.5-plus` / `claude-sonnet-4-6` | • 自动注入 `x-opencode-session: <session_id>`（核实：`pi/packages/ai/src/providers/opencode-headers.ts`）。<br>• 在 `openai_chat` 下：`supportsStore = false`、`maxTokensField = "max_tokens"`，流式 `delta.reasoning` 归一化存为 `reasoning_content` 重放（核实：`pi/packages/ai/src/api/openai-completions.ts:523,1257`）。<br>• 不发送不被部分模型接受的长期 `prompt_cache_retention`。 |
| **`ollama_pro`** | Ollama Pro / 自托管 Ollama | `https://ollama.com`（本地可改 `http://127.0.0.1:11434` 或内网 IP） | `ollama_chat`（可选 `openai_chat`） | `api_key`（Cloud/Pro 必选 Bearer）或 `none`（本地/内网无鉴权） | `qwen3-coder` / `deepseek-r1` / `llama3.3` | • 原生 `/api/chat` NDJSON 驱动，支持 `think` 开关与 `message.thinking`。<br>• 默认推荐 `extra_config.num_ctx = 32768`（避免 Ollama 默认 4K 上下文截断 APIS 多节点 System Prompt）。<br>• 内网/本机自托管 URL 受 SSRF `balanced` 策略精细放行。 |
| **`codex`** | OpenAI Codex (ChatGPT OAuth) | `https://chatgpt.com/backend-api`（规范化为 `/codex/responses`） | `openai_responses`（固定） | `oauth_codex`（OAuth 2.0 PKCE，自动 Refresh） | `gpt-5.4` / `gpt-5.3-codex` / `gpt-6-sol` | • 核实细节见 3.2(3)：`input[0]` 放 `developer` 提示词（无顶层 `instructions`）、`session-id`（连字符）+ `x-client-request-id` + 64 字符 `prompt_cache_key`、`chatgpt-account-id`、`OpenAI-Beta: responses=experimental`、`originator: apis`。<br>• 强制 `stream: true`、`store: false`，纯 Go HTTP/SSE 传输，解析 429 `plan_type`/`resets_at` 给出友好提示。 |

#### OpenCode Go 多协议联动与手动覆盖规则

参考 `pi/packages/ai/catalog/providers/opencode.ts`（L32-104）及 `test/opencode-model-generation.test.ts`（L58-87），OpenCode Go 对不同模型家族提供不同的原生协议子端点：

| 模型系列前缀（大小写不敏感） | 默认联动 `wire_api` | 默认联动 `base_url` | 备注 |
| :--- | :--- | :--- | :--- |
| `claude-*` | `anthropic_messages` | `https://opencode.ai/zen/go/anthropic` | 经 `normalizeEndpointURL` 拼为 `.../anthropic/v1/messages`（即使填 `/v1` 也不重复） |
| `gpt-5*`, `gpt-6*`, `o3*`, `o4*` | `openai_responses` | `https://opencode.ai/zen/go/openai/v1` | 拼为 `.../openai/v1/responses` |
| `gemini-*` | `gemini_generate` | `https://opencode.ai/zen/go/google/v1beta` | 拼为 `.../google/v1beta/models/{m}:streamGenerateContent?alt=sse` |
| `deepseek-*`, `qwen*`, `glm-*`, `kimi-*`, 其他 | `openai_chat` | `https://opencode.ai/zen/go/v1` | `qwen3.5-plus`/`qwen3.6-plus` 自动启用 `thinkingFormat: "qwen"` |

- **联动与手动覆盖边界**：
  - 在前端 `LLMProviderModal` 中，当供应商为 `opencode_go` 且用户**未手动改动过** `wire_api` / `base_url`（`manualOverride == false`）时，切换或输入匹配上述前缀的模型 ID 会自动联动更新 `wire_api` 与 `base_url` 并给出轻量提示（“已根据模型自动匹配协议，可在高级设置中覆盖”）。
  - 一旦用户在高级设置中**手动修改**了 `wire_api` 或 `base_url`，即置位 `manualOverride = true` 停止自动覆写；
  - **后端严格以提交并落库的 `wire_api` 与 `base_url` 为唯一执行真相源**，不在运行时静默篡改用户已保存的协议选择（仅在创建时若 `wire_api` 留空，按上表推断默认值）。

#### `extra_config_json` 扩展配置结构体

```go
type ProviderExtraConfig struct {
	MaxTokens        int               `json:"max_tokens,omitempty"`
	ThinkingLevel    ThinkingLevel     `json:"thinking_level,omitempty"`    // "off"|"minimal"|"low"|"medium"|"high"|"max"
	ThinkingBudget   int               `json:"thinking_budget,omitempty"`   // Anthropic/Gemini 2.5 token budget
	NumCtx           int               `json:"num_ctx,omitempty"`           // Ollama 上下文窗口（推荐 32768）
	PromptCaching    *bool             `json:"prompt_caching,omitempty"`    // 默认 true（Claude/OpenAI）
	ReasoningSummary string            `json:"reasoning_summary,omitempty"` // OpenAI Responses: "auto"|"concise"|"detailed"
	CustomHeaders    map[string]string `json:"custom_headers,omitempty"`    // 禁止覆盖 Host/Authorization/Cookie 等保留头
}
```

---

## 4. Codex OAuth 2.0 PKCE 远程 Docker / 无头服务器交互设计

### 4.1 为什么必须采用“手动粘贴回调 URL”模式

参考 `pi/packages/ai/src/auth/oauth/openai-codex.ts`（L22-35、L289-308、L359-400）：

- OpenAI Codex 公共客户端 ID 为 `app_EMoamEEZ73f0CkXaXp7hrann`，其授权端点 `https://auth.openai.com/oauth/authorize` 仅接受预注册的 `redirect_uri = http://localhost:1455/auth/callback`。
- 在 APIS 的典型远程部署形态（云主机 / 私有 NAS / Docker 容器 / 反向代理后的无头服务端）中，管理员本机浏览器重定向至 `localhost:1455` 无法触达远程容器。
- 因此 APIS 采用**两步手动粘贴回调 URL 流程**（支持粘贴完整回调 URL、`code#state` 或 `code=...&state=...`），`code_verifier`、`access_token`、`refresh_token` **全程仅驻留 APIS 服务端内存与 AES-256-GCM 加密数据库，绝不下发至浏览器**。

### 4.2 完整交互、草稿测试（Peek）与并发自动刷新时序图

```mermaid
sequenceDiagram
    autonumber
    actor Admin as 运维管理员 (本地浏览器)
    participant WebUI as APIS Web UI (LLMProviderModal)
    participant API as APIS Server REST API
    participant OAuthMgr as Codex OAuthManager (纯 Go)
    participant OpenAIAuth as auth.openai.com
    participant DB as SQLite (AES-256-GCM)
    participant CodexAPI as chatgpt.com/backend-api/codex/responses

    rect rgb(30, 41, 59)
    note over Admin, OpenAIAuth: 阶段一：PKCE 授权流初始化与浏览器登录
    Admin->>WebUI: 选择 "OpenAI Codex" 模式，点击「发起 ChatGPT OAuth 登录」
    WebUI->>API: POST /api/v1/settings/llm-providers/codex/oauth/start {provider_id?}
    API->>OAuthMgr: StartPKCEFlow(providerID)
    OAuthMgr->>OAuthMgr: 生成 32B verifier (base64url)\n计算 S256 code_challenge\n生成 16B 随机 state & flow_id\n内存缓存 flow (TTL=10min, 仅存服务端)
    OAuthMgr-->>API: {flow_id, authorize_url, expires_at}
    API-->>WebUI: 200 OK {flow_id, authorize_url, expires_at} (不返回 verifier)
    WebUI-->>Admin: 展示授权链接按钮 + 「粘贴回调 URL」输入框 + 操作指引
    Admin->>OpenAIAuth: 新标签页打开 authorize_url 完成 ChatGPT 登录与授权
    OpenAIAuth-->>Admin: 302 重定向至 http://localhost:1455/auth/callback?code=xxx&state=yyy\n(浏览器提示 localhost 无法连接，但地址栏已有完整回调 URL)
    end

    rect rgb(23, 37, 84)
    note over Admin, DB: 阶段二：粘贴回调校验 State、换取 Token 与草稿 Peek / 落库 Consume
    Admin->>WebUI: 复制地址栏 URL（或 code#state）并粘贴提交
    WebUI->>API: POST /api/v1/settings/llm-providers/codex/oauth/exchange {flow_id, callback_input}
    API->>OAuthMgr: ExchangeCallback(ctx, flow_id, callback_input)
    OAuthMgr->>OAuthMgr: 原子取出并删除 flow_id (防重放) & 检查未过期\n解析 code 与 state\n恒定时间校验 subtle.ConstantTimeCompare(state, flow.state)
    OAuthMgr->>OpenAIAuth: POST https://auth.openai.com/oauth/token\n(form-urlencoded: grant_type=authorization_code, client_id, code, code_verifier, redirect_uri)
    OpenAIAuth-->>OAuthMgr: 200 OK {access_token, refresh_token, expires_in}
    OAuthMgr->>OAuthMgr: 解码 JWT payload 提取\n["https://api.openai.com/auth"].chatgpt_account_id
    alt 编辑已有 Provider (flow.provider_id != "")
        OAuthMgr->>DB: AES-256-GCM 加密写入 UpdateOAuthTokens
        API-->>WebUI: 200 OK {connected:true, oauth_account_masked, oauth_expires_at}
    else 新建 Provider 弹窗草稿 (flow.provider_id == "")
        OAuthMgr->>OAuthMgr: 加密后暂存 pending_oauth_id (内存 TTL=15min)
        API-->>WebUI: 200 OK {connected:true, pending_oauth_id, oauth_account_masked, oauth_expires_at}
        opt 管理员在保存前点击「测试连通性」(可多次执行)
            Admin->>WebUI: 点击「测试连通性与 Tool Calling」
            WebUI->>API: POST /api/v1/settings/llm-providers/test {..., pending_oauth_id}
            API->>OAuthMgr: PeekPendingOAuth(pending_oauth_id) (只读借用，不删除!)
            API->>CodexAPI: 流式探针 (stream:true, store:false)
            CodexAPI-->>API: SSE 响应 OK
            API-->>WebUI: 200 OK {ok:true, tool_calling_supported:true}
        end
        Admin->>WebUI: 点击「创建配置」
        WebUI->>API: POST /api/v1/settings/llm-providers {..., provider_type:"codex", pending_oauth_id}
        API->>OAuthMgr: PeekPendingOAuth -> 写入 SQLite -> 成功后 ConsumePendingOAuth(pending_oauth_id) 原子删除
        API-->>WebUI: 201 Created (脱敏 LLMProviderResponse)
    end
    end

    rect rgb(20, 45, 38)
    note over API, CodexAPI: 阶段三：推理调用与并发安全自动 Refresh (Double-Checked Locking)
    API->>OAuthMgr: GetValidToken(callerCtx, providerID)
    OAuthMgr->>DB: 读取 llm_providers 加密凭证
    alt 距离过期 > 5 分钟 (Fast Path 无锁)
        OAuthMgr-->>API: 返回 (access_token, account_id)
    else 距离过期 <= 5 分钟 或 上游返回 401
        OAuthMgr->>OAuthMgr: 获取 per-provider Mutex (锁粒度为 providerID，不阻塞其他 Provider)
        OAuthMgr->>DB: 持锁二次读取最新凭证 (Double-Check)
        alt 已被其他并发协程刷新
            OAuthMgr-->>API: 直接返回最新 (access_token, account_id)
        else 仍需刷新 (独立 15s 超时 Context，防 callerCtx 取消导致轮换的 refresh_token 丢失!)
            OAuthMgr->>OpenAIAuth: POST https://auth.openai.com/oauth/token\n(grant_type=refresh_token, refresh_token, client_id)
            OpenAIAuth-->>OAuthMgr: 200 OK {新 access_token, 新 refresh_token, expires_in}
            OAuthMgr->>DB: AES-256-GCM 加密并调用 UpdateOAuthTokens 持久化
            OAuthMgr->>OAuthMgr: 释放 per-provider Mutex
            OAuthMgr-->>API: 返回新 (access_token, account_id)
        end
    end
    API->>CodexAPI: POST /codex/responses (stream:true, store:false)\nAuthorization: Bearer <access_token>\nchatgpt-account-id: <account_id>\nOpenAI-Beta: responses=experimental\noriginator: apis | session-id: <clamped> | x-client-request-id: <clamped>
    CodexAPI-->>API: SSE 流式响应 (response.output_text.delta / function_call / response.completed)
    end
```

### 4.3 Codex OAuth 关键工程保障要点

1. **OAuth 常量强制写死（防钓鱼与凭证窃取）**：
   - `CLIENT_ID = "app_EMoamEEZ73f0CkXaXp7hrann"`
   - `AUTHORIZE_URL = "https://auth.openai.com/oauth/authorize"`
   - `TOKEN_URL = "https://auth.openai.com/oauth/token"`
   - `REDIRECT_URI = "http://localhost:1455/auth/callback"`
   - `SCOPE = "openid profile email offline_access"`
   - 上述 URL 与 Client ID 严禁由前端或数据库覆盖。
2. **State 防 CSRF 与单次消费**：
   - `flow_id` 内存表上限 `64` 条（淘汰最旧项），TTL `10` 分钟，exchange 时原子取出删除防重放。
   - **强制要求校验 `state`**（`subtle.ConstantTimeCompare`）；若用户仅粘贴无 `state` 的裸 `code`，服务端拒绝并引导复制完整回调 URL。
3. **`pending_oauth_id` 草稿态生命周期（Peek vs Consume）**：
   - 内存表上限 `32` 条（LRU 淘汰），TTL `15` 分钟，存储内容仍为 `Encryptor` 加密后的密文串。
   - **`PeekPendingOAuth(id)`**：供 `POST /api/v1/settings/llm-providers/test` 草稿测试使用，只读借用且**不删除**，允许测试失败后修改 `model_id` 重试再点击保存。
   - **`ConsumePendingOAuth(id)`**：仅在 `POST /api/v1/settings/llm-providers` 或 `PUT /api/v1/settings/llm-providers/{id}` 参数校验通过且 SQLite 写入成功时原子删除；若表单校验失败或数据库写入异常，暂存凭证保留至 TTL 到期，防止用户被迫重新登录。
4. **Refresh Token 轮换防丢失机制**（借鉴 `pi/packages/ai/src/auth/resolve.ts`）：
   - 刷新在独立 goroutine 中以 `context.WithTimeout(mgr.baseCtx, 15*time.Second)` 运行，保证 OpenAI 轮换颁布的新 `refresh_token` 必能写入 SQLite；调用方通过 `select` 监听 `<-callerCtx.Done()` 即时响应取消。
   - 全局 map 锁仅保护 per-provider 互斥锁/协调器的微秒级查找，绝不持全局锁执行网络或数据库 I/O。
5. **401 一次性被动重试**：
   - 上游返回 `401 Unauthorized` 时调用 `ForceRefresh(ctx, providerID, failedAccessToken)`，仅当库中当前 Token 仍等于 `failedAccessToken` 时才执行刷新并重试一次。

---

## 5. 前后端 REST API 契约变更清单与凭证脱敏规范

所有路由延续 `internal/server/api/server.go` 的 `/api/v1/settings/llm-providers` 命名空间，受现有管理员 JWT / HttpOnly Cookie `AuthMiddleware` 保护。

### 5.1 REST 端点变更总表

| 方法与路径 | 状态 | 用途说明 |
| :--- | :--- | :--- |
| `GET /api/v1/settings/llm-providers/presets` | **新增** | 返回 7 种供应商模式的后端权威元数据（默认 Base URL、支持 Wire API、OpenCode Go 模型前缀联动表、默认认证方式、推荐 Model ID 列表、默认参数与表单提示）。 |
| `POST /api/v1/settings/llm-providers/models` | **新增** | 获取当前配置下的可用模型列表（支持表单未保存草稿或已保存 `provider_id`）：<br>• `ollama_pro`（`ollama_chat`）：请求 `{base}/api/tags` 返回已拉取模型；<br>• `openai` / `deepseek` / `opencode_go`（OpenAI 兼容）：请求 `{base}/models` 返回远端 `data[].id`，失败或不支持时优雅降级返回 Preset 推荐列表；<br>• `claude` / `gemini` / `codex`：返回内置 Preset 推荐模型列表（均走 `SafeHTTPClient` 防 SSRF，超时 10s）。 |
| `GET /api/v1/settings/llm-providers` | **扩展（向后兼容）** | 返回脱敏后的 Provider 列表，新增 `provider_type`、`wire_api`、`auth_type`、`oauth_*`、`extra_config` 字段。 |
| `POST /api/v1/settings/llm-providers` | **扩展（向后兼容）** | 新增 Provider；未传 `provider_type` 默认 `"openai"`；支持 `pending_oauth_id` 原子消费绑定新建 Codex 凭证。 |
| `PUT /api/v1/settings/llm-providers/{id}` | **扩展（向后兼容）** | 更新配置；留空 `api_key` 保持原加密 Key 不变；支持更新 `provider_type`/`wire_api`/`extra_config`、`clear_api_key`、`pending_oauth_id`。 |
| `POST /api/v1/settings/llm-providers/test` | **扩展（向后兼容）** | 未保存草稿连通性与 Tool Calling 测试；新增支持 `provider_type`、`wire_api`、`auth_type`、`extra_config`、`pending_oauth_id`（**Peek 只读借用，不消费**）。 |
| `POST /api/v1/settings/llm-providers/{id}/test` | **不变（内部升级）** | 按已保存 Provider 的 `provider_type` + `wire_api` + 凭证（含 Codex 自动刷新）构造驱动执行测试。 |
| `POST /api/v1/settings/llm-providers/{id}/default` | **不变** | 设为默认模型。 |
| `DELETE /api/v1/settings/llm-providers/{id}` | **不变** | 删除配置（级联清除该记录密文凭证与内存锁项）。 |
| `POST /api/v1/settings/llm-providers/codex/oauth/start` | **新增** | 生成 PKCE `flow_id` 与 OpenAI `authorize_url`（10 分钟有效）。 |
| `POST /api/v1/settings/llm-providers/codex/oauth/exchange` | **新增** | 校验 `state` 并向 OpenAI 换取 Token；加密落库（已有 Provider）或生成 `pending_oauth_id`（新建草稿）。 |
| `POST /api/v1/settings/llm-providers/{id}/oauth/refresh` | **新增** | 管理员手动触发 Codex OAuth Token 刷新并验证凭证可用性。 |
| `DELETE /api/v1/settings/llm-providers/{id}/oauth` | **新增** | 断开/清除指定 Provider 已存储的 OAuth 凭证。 |

---

### 5.2 核心 DTO 变更详情

#### (1) `LLMProviderResponse`（`GET` / `POST` / `PUT` 返回体）

```json
{
  "id": "llm_a1b2c3d4e5f6g7h8i9j0",
  "name": "Codex 生产排障",
  "provider_type": "codex",
  "wire_api": "openai_responses",
  "auth_type": "oauth_codex",
  "base_url": "https://chatgpt.com/backend-api",
  "model_id": "gpt-5.4",
  "temperature": 0.1,
  "max_tool_steps": 15,
  "is_default": true,
  "api_key_set": false,
  "api_key_masked": "",
  "oauth_connected": true,
  "oauth_account_masked": "acct_***8f2a",
  "oauth_expires_at": "2026-12-04T12:30:00Z",
  "oauth_status": "valid",
  "extra_config": {
    "thinking_level": "medium",
    "reasoning_summary": "auto"
  }
}
```

- `oauth_status` 枚举：`"disconnected"` | `"valid"` | `"expiring_soon"`（剩余 `< 15min`）| `"expired"`。
- 老字段 `id`, `name`, `base_url`, `model_id`, `temperature`, `max_tool_steps`, `is_default`, `api_key_set`, `api_key_masked` **名称与类型 100% 保持不变**。

#### (2) `POST /api/v1/settings/llm-providers/models` 请求与响应

- Request：
  ```json
  {
    "provider_id": "llm_xxx",
    "provider_type": "ollama_pro",
    "wire_api": "ollama_chat",
    "base_url": "http://127.0.0.1:11434",
    "api_key": "",
    "pending_oauth_id": ""
  }
  ```
- Response：
  ```json
  {
    "source": "remote",
    "models": [
      { "id": "qwen3-coder:latest", "label": "qwen3-coder:latest" },
      { "id": "deepseek-r1:32b", "label": "deepseek-r1:32b" }
    ],
    "warning": ""
  }
  ```
  - `source` 枚举：`"remote"`（远端拉取成功）| `"preset"`（该供应商直接返回预设列表）| `"preset_fallback"`（远端 `/models` 拉取失败或 404 时降级返回预设并附带脱敏 `warning`）。

#### (3) `createLLMProviderRequest` / `updateLLMProviderRequest`

```json
{
  "name": "Claude Sonnet 生产",
  "provider_type": "claude",
  "wire_api": "anthropic_messages",
  "auth_type": "api_key",
  "base_url": "https://api.anthropic.com",
  "api_key": "sk-ant-api03-...",
  "pending_oauth_id": "",
  "model_id": "claude-sonnet-4-6",
  "temperature": 0.1,
  "max_tool_steps": 15,
  "is_default": true,
  "extra_config": {
    "max_tokens": 8192,
    "thinking_level": "low",
    "prompt_caching": true
  }
}
```

- 校验规则：
  - `provider_type` 为空默认 `"openai"`；非空须为 7 种枚举之一。
  - `wire_api` 为空时按 Preset（及 `opencode_go` 模型前缀表）填充默认值；非空时校验是否属于该 `provider_type` 允许的协议集合。
  - `extra_config.custom_headers` 拒绝保留安全头（`Host`, `Content-Length`, `Transfer-Encoding`, `Authorization`, `X-Api-Key`, `X-Goog-Api-Key`, `Chatgpt-Account-Id`, `Cookie`）。

#### (4) Codex OAuth 端点载荷

- **`POST /api/v1/settings/llm-providers/codex/oauth/start`**
  - Request：`{ "provider_id": "llm_xxx" }`（新建时可省略）
  - Response：`{ "flow_id": "oauth_xxx", "authorize_url": "https://auth.openai.com/oauth/authorize?...", "expires_at": "2026-12-04T10:40:00Z" }`
- **`POST /api/v1/settings/llm-providers/codex/oauth/exchange`**
  - Request：`{ "flow_id": "oauth_xxx", "callback_input": "http://localhost:1455/auth/callback?code=...&state=..." }`（兼容 `{ "flow_id": "...", "code": "...", "state": "..." }`）
  - Response：
    ```json
    {
      "ok": true,
      "provider_id": "llm_xxx",
      "pending_oauth_id": "poauth_xxx",
      "oauth_connected": true,
      "oauth_account_masked": "acct_***8f2a",
      "oauth_expires_at": "2026-12-04T11:30:00Z"
    }
    ```

---

### 5.3 凭证脱敏字段规范（铁律）

**绝对红线**：任何 HTTP 响应、SSE 帧、服务端日志、错误消息、或前端持久化存储，**严禁出现明文 `api_key`、`access_token`、`refresh_token`、`id_token`、`code_verifier`、`authorization_code` 以及数据库密文字段 `api_key_encrypted` / `oauth_tokens_encrypted`**。

| 敏感数据项 | 数据库存储形式 | REST API 响应字段 | 脱敏规则 | 禁止行为 |
| :--- | :--- | :--- | :--- | :--- |
| LLM API Key | `llm_providers.api_key_encrypted` (`v1:<AES-256-GCM>`) | `api_key_set` (bool)<br>`api_key_masked` (string) | 长度 `< 10` 返回 `"********"`；否则前 3 字符 + `"***"` + 后 4 字符（复用 `maskSecret`） | 禁止返回 `api_key`、`api_key_encrypted`；编辑弹窗输入框永远置空。 |
| Codex OAuth Tokens (`access_token`, `refresh_token`) | `llm_providers.oauth_tokens_encrypted` (`v1:<AES-256-GCM(JSON)>`) | `oauth_connected` (bool)<br>`oauth_expires_at` (RFC3339)<br>`oauth_status` (enum) | 仅暴露连接状态、过期时间与脱敏账号标识 | 禁止在 `/oauth/exchange`、`GET /llm-providers` 或 `/oauth/refresh` 中返回任何 Token 原文或前缀。 |
| Codex `chatgpt_account_id` | `llm_providers.oauth_account_id`（非密钥路由元数据） | `oauth_account_masked` (string) | 仅展示前 4 字符 + `"***"` + 后 4 字符（不足 10 字符返回 `"acct_***"`） | 不在非必要日志中打印完整租户/账号 UUID。 |
| PKCE `code_verifier` / `authorization_code` | 仅服务端短生命周期内存，使用即删 | **无响应字段** | 永不对外暴露 | 禁止返回给前端、禁止打印调试日志。 |

---

### 5.4 前端页面适配范围概览（遵循 `web-frontend.md`）

1. **`web/src/lib/api.ts` & `web/src/pages/settings/settingsApi.ts`**：
   - 扩展 `LLMProviderDTO`、`UpsertLLMProviderRequest`、`TestLLMConfigPayload`，新增 `ProviderPresetDTO`、`fetchProviderModels`（`POST /models`）与 Codex OAuth API 封装。
2. **`web/src/pages/settings/LLMProviderModal.tsx`**：
   - 顶部增加 **7 种供应商模式选择网格**（Dark Mode First 卡片，选中态 Blue/Primary 边框）；切换模式自动填充默认 `base_url`、`wire_api`、示例 `model_id` 与默认 `extra_config`（`opencode_go` 支持按模型前缀自动联动并在手动编辑后锁定）。
   - **Model ID 输入升级为 Combobox（下拉预设 / 一键远端拉取 + 自由输入）**：旁置「拉取模型」按钮调用 `POST /api/v1/settings/llm-providers/models`，支持从下拉列表点选，也支持直接手打任意自定义 Model ID。
   - 根据 `auth_type` 动态渲染凭证区域（API Key 密码框 vs Codex OAuth 两步粘贴向导；移动端按钮全部 `min-h-[44px]`）。
   - 可折叠「高级协议与推理参数」区域（Wire API 选择、`thinking_level`、`max_tokens`、`num_ctx`）。
3. **`web/src/pages/settings/LLMSettingsSection.tsx`**：
   - 卡片展示供应商类型徽标、Wire 协议等宽标签、四色语义认证状态徽标（Emerald 有效 / Amber 即将过期 / Rose 已过期或未授权）与手动「刷新 OAuth」快捷按钮。
4. **`web/src/pages/workbench/components/WorkbenchTopBar.tsx`**：
   - 模型切换下拉菜单展示 `provider_type` 紧凑徽标、`model_id` 及未授权/过期 Codex 配置的警示提示。

---

## 6. 安全评估：自定义 Base URL SSRF 策略与日志脱敏清单

### 6.1 自定义 Base URL 的 SSRF 防护与系统代理兼容策略

#### 威胁模型与自托管诉求

APIS 服务端常运行在云主机 VPC、Docker 宿主机或内网服务器上，必须同时解决：
1. **安全红线**：严防通过自定义 `base_url` 探测云元数据服务（IMDS）、通过 IPv4-mapped IPv6（如 `::ffff:169.254.169.254`）绕过 IPv4 黑名单、DNS Rebinding TOCTOU 攻击、以及 3xx 重定向跳转窃取凭证。
2. **自托管刚需**：① 局域网/本机自托管 Ollama（`http://127.0.0.1:11434`、`http://host.docker.internal:11434`、`http://192.168.x.x:11434`）与私有网关（OneAPI/LiteLLM/vLLM）；② **宿主机配置了 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` 访问云端 LLM（OpenAI/Claude/Gemini/Codex）的场景**。

#### 分层 SSRF 防护与代理兼容设计（`internal/server/ai/netguard`）

1. **第一层：不可绕过的绝对禁区（Hard Denylist，任何模式、直连或代理目标均永久拦截）**
   - **协议限制**：仅允许 `http://` 与 `https://`；严禁 `file://`、`gopher://`、`ftp://` 及 URL 内嵌认证信息（`user:pass@host`）。
   - **IP 规范化铁律（防 IPv4-mapped IPv6 绕过）**：所有 IP 校验函数入口**必须第一时间执行 `addr = addr.Unmap()`**（Go 标准库 `net/netip.Addr.Unmap()`），将 `::ffff:169.254.169.254`、`::ffff:127.0.0.1`、`::ffff:10.0.0.1` 等统一还原为标准 IPv4 地址后再匹配网段，彻底堵死 IPv6 映射绕过。
   - **永久封禁 IP 段**（Unmap 后命中以下任意网段永不放行）：
     - `169.254.0.0/16`（IPv4 链路本地与 AWS/GCP/Azure/DigitalOcean IMDS）
     - `100.100.100.200/32`（阿里云 ECS 元数据）
     - `fe80::/10`（IPv6 链路本地）
     - `fd00:ec2::254/128`（AWS IPv6 IMDS）
     - `0.0.0.0/8`、`::/128`（未指定地址）
     - `224.0.0.0/4`、`ff00::/8`（组播地址）
     - `240.0.0.0/4`（保留地址）
   - **永久封禁主机名**：`metadata.google.internal`、`metadata.goog`、`metadata`、`instance-data`（大小写不敏感、去尾点 `.` 后匹配）。

2. **第二层：可配置的内网访问策略（`APIS_LLM_SSRF_POLICY`）**
   - `APIS_LLM_SSRF_POLICY=balanced`（**默认推荐**）：
     - 第一层 Hard Denylist 永久封禁。
     - `ollama_pro` 与 `openai`（自定义兼容网关）：允许访问环回地址（`127.0.0.0/8`、`::1`）、RFC1918 私网（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`）、Docker 内网主机及 ULA（`fc00::/7`）。
     - 官方云端模式（`claude`、`gemini`、`deepseek`、`opencode_go`、`codex`）：默认要求公网 IP + `https://`；若企业内网自建反代，通过 `APIS_LLM_ALLOWED_PRIVATE_HOSTS`（逗号分隔 CIDR/主机端口白名单）显式放行。
   - `APIS_LLM_SSRF_POLICY=strict`（**高安全公网云主机推荐**）：
     - 所有 Provider 均禁止环回、RFC1918、CGNAT（`100.64.0.0/10`）与 ULA，仅放行命中 `APIS_LLM_ALLOWED_PRIVATE_HOSTS` 精确白名单的内网目标。
   - `APIS_LLM_SSRF_POLICY=allow_private`（**隔离内网环境**）：
     - 放行 RFC1918 / Loopback，但**第一层 Hard Denylist（IMDS / 链路本地）依然永久生效**。

3. **第三层：系统代理兼容（`http.ProxyFromEnvironment`）与目标/代理分离校验**
   - `SafeHTTPClient` 的底层 `http.Transport` **明确保留 `Proxy: http.ProxyFromEnvironment`**，确保容器/宿主机通过 `HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY` 访问海外云端 LLM API 时开箱可用。
   - **清晰区分“目标 URL 校验”与“连接可信代理自身 IP”**：
     1. **请求前目标 URL 校验（`SafeRoundTripper.RoundTrip`）**：在真正交给 `http.Transport` 之前，先对 `req.URL` 执行完整目标策略校验——检查 `scheme`、禁止 `userinfo`、拦截元数据主机名；若目标 `Host` 是字面量 IP，立即 `addr.Unmap()` 并按 Hard Denylist + `APIS_LLM_SSRF_POLICY` 校验（杜绝利用系统代理转发请求至 `http://169.254.169.254` 或 `http://[::ffff:169.254.169.254]`）。
     2. **识别是否经由可信系统代理**：调用 `proxyURL, err := http.ProxyFromEnvironment(req)`：
        - **直连路径（`proxyURL == nil`）**：走 `SafeDialContext`，在建连瞬间解析目标域名 DNS，对解析得到的每个 IP 执行 **`addr = addr.Unmap()`** + Hard Denylist + 策略校验，随后使用已校验字面量 IP 发起 TCP `connect()`（根除 DNS Rebinding）。
        - **代理路径（`proxyURL != nil`）**：代理地址来自宿主机管理员受控环境变量（如 `http://127.0.0.1:7890`、`http://172.17.0.1:7890`），因此在连接代理 TCP 套接字时**允许代理自身位于 loopback/RFC1918**（但仍禁止代理地址落在 IMDS/链路本地段）；而对于被代理的目标主机，除了上述目标 URL 硬拦截外，在 `strict` 模式下若目标为非白名单域名且宿主机本地 DNS 可解析，可按配置执行二次目标 IP 校验（并通过 `NO_PROXY` 明确将内网网段排除在代理之外）。

4. **第四层：禁用重定向、端点锁定与超时限流**
   - **彻底禁用 HTTP 重定向**：所有 LLM API、模型拉取与 OAuth 客户端均配置 `CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }`，防止 302 跳转到 IMDS 或将 `Authorization` / `x-api-key` / `x-goog-api-key` 泄露给恶意第三方域。
   - **OAuth 端点硬编码锁定**：Codex `https://auth.openai.com` 写死且强制公网 + HTTPS（若配了系统代理则经由受控代理访问 `https://auth.openai.com`）。
   - **连接与响应限流**：`DialTimeout=10s`、`TLSHandshakeTimeout=10s`、`ResponseHeaderTimeout=60s`（`/models` 拉取总超时 10s），错误体 `io.LimitReader(..., 64*1024)`，非流响应 `4 MiB` 上限。

---

### 6.2 全链路日志与错误脱敏点清单

实现统一的 `ai.RedactSecrets(input string) string` 脱敏工具，并在以下 8 个关键节点强制核查：

| # | 脱敏点 / 位置 | 潜在泄露内容 | 防护措施 |
| :--- | :--- | :--- | :--- |
| **1** | **HTTP 请求头日志 / Debug 输出** (`internal/server/ai/wire/*`) | `Authorization: Bearer ...`、`x-api-key`、`x-goog-api-key`、`chatgpt-account-id` | 严禁打印请求头全集；Debug 日志仅记录 `provider_type`、`wire_api`、`host`、`path`、`status_code`、`latency_ms` 及头白名单（`content-type`、`x-request-id`、`retry-after`）。 |
| **2** | **URL 与 Query 参数** (`gemini_generate` / `codex/oauth`) | `?key=AIza...`、`?code=...&state=...` | Gemini 改用 `x-goog-api-key` Header；任何日志记录 URL 前必须清空 `u.RawQuery = ""`。 |
| **3** | **OAuth PKCE 流程与 Token 刷新** (`internal/server/ai/oauth/*`) | `code_verifier`、`authorization_code`、`access_token`、`refresh_token`、`id_token` | `slog` 日志禁止出现上述任何字段；Token 刷新错误包装时仅记录 HTTP 状态码与脱敏 `error.code`（如 `invalid_grant`），不打印上游响应原文或请求表单体。 |
| **4** | **上游 API 错误体与 SSE 报错** (`APIError`, `sanitizeLLMTestError`, `EventRunError`) | 反代/网关在 401/403/500 响应体中回显 API Key 或 JWT | `parseAPIError` 提取 `error.message` 后先经 `RedactSecrets` 清洗（抹除 `sk-*`、`sk-ant-*`、`AIza*`、`Bearer \S+`、`eyJ*.*.*` JWT 模式），并截断至 `512` 字节再透出。 |
| **5** | **SQLite 持久化与主密钥错误处理** (`internal/server/store/*`, `api/settings.go`) | 密文 `v1:...`、`APIS_MASTER_KEY`、表结构 | 遵循 `go-backend.md` Section 1：加解密失败向客户端统一返回 `"failed to decrypt provider credentials"`。 |
| **6** | **HTTP REST API 响应体** (`internal/server/api/settings.go`) | 明文 Key、OAuth Token、密文字段 | 强制经 `toLLMProviderResponse` 转换，单测断言响应 JSON 中不包含任何明文凭证或 `v1:` 密文前缀。 |
| **7** | **前端内存、DOM 与网络面板** (`web/src/pages/settings/*`) | 表单草稿密钥、`localStorage` | 弹窗关闭立即清空 `apiKey` / `callbackInput`；输入框使用 `type="password"` + `autoComplete="new-password"`；严禁写入 `localStorage` / `sessionStorage` / URL hash。 |
| **8** | **测试代码与 CI 产物** (`*_test.go`) | 真实密钥或真实 JWT | 单元测试与 Mock 响应一律使用明显伪造占位符（如 `sk-test-fake-0000`、无签名伪 JWT）。 |

---

## 7. 六阶段实施路线规划（Phase 1 ~ Phase 6）

本文档审阅确认后，严格按照 `AGENTS.md` 目录泳道边界分 6 个阶段渐进落地，每阶段均带独立单测与门禁验收：

| 阶段 | 范围与核心交付物 | 泳道目录 | 验收门禁 |
| :--- | :--- | :--- | :--- |
| **Phase 1：存储层增量迁移与安全传输底座** | • SQLite Migration `002_llm_providers_multi_protocol`（无硬枚举 `CHECK`，老数据自动映射 + `messages.blocks_json`）<br>• `store.LLMProvider` / `Message` 模型与 `UpdateOAuthTokens` 仓储方法<br>• `internal/server/ai/netguard`：`SafeHTTPClient`（`ProxyFromEnvironment` + 目标/代理分流 + `addr.Unmap()` + 禁重定向）与 `RedactSecrets` | `internal/server/store/`<br>`internal/server/ai/netguard/` | • 新旧 SQLite 迁移单测通过<br>• SSRF（含 `::ffff:169.254.169.254`、DNS Rebinding、302 跳转、代理放行）单测通过<br>• `go test -race ./internal/server/store/... ./internal/server/ai/netguard/...` |
| **Phase 2：AI 统一抽象层与 5 套 Wire 驱动** | • `UnifiedMessage` / `ContentBlock` / `StreamEvent` / `TransformMessages`（含 DeepSeek 轮次边界、中段 system 转 user 与相邻同角色合并、孤儿 ToolCall 兜底）<br>• `normalizeEndpointURL` 5 协议规范化实现<br>• 5 套纯 Go Wire 驱动：`openai_chat`、`openai_responses`（含 Codex 模式核实细节）、`anthropic_messages`（`<=3` cache_control 断点）、`gemini_generate`（`x-goog-api-key` + `thoughtSignature`）、`ollama_chat`（NDJSON + 跨轮唯一合成 ID） | `internal/server/ai/`<br>`internal/server/ai/wire/` | • 5 套驱动均附 `httptest.Server` 流式/非流式/异常终止/ToolCall/Thinking 完整单测<br>• `go test -race ./internal/server/ai/...` |
| **Phase 3：7 种供应商 Preset 与 Codex OAuth 引擎** | • `ProviderPresetRegistry`（7 种预设 + OpenCode Go 模型系列默认联动表）<br>• 纯 Go `CodexOAuthManager`（PKCE S256 生成、恒定时间 State 校验、Token 交换、JWT 提取 `chatgpt_account_id`、`pending_oauth_id` Peek/Consume 生命周期、per-provider 双检锁 + 15s 独立超时防丢 Refresh）<br>• 统一 `ClientFactory` 与模型列表拉取器（Ollama `/api/tags` + OpenAI `/models` + Preset 降级） | `internal/server/ai/providers/`<br>`internal/server/ai/oauth/` | • 并发 20 goroutine 同时触发过期刷新仅发出 1 次上游 Refresh 请求的 `-race` 测试<br>• `Peek` 多次测试不销毁、`Consume` 落库后销毁单测 |
| **Phase 4：Orchestrator 适配与 Settings REST API** | • `Orchestrator` 切换统一 `LLMClient` + `StreamEvent`，双写 `messages.content`/`tool_calls_json`/`blocks_json`，记录扩展 `TokenUsage` 至 `slog` 与可选 SSE 字段<br>• 扩展 `/api/v1/settings/llm-providers` CRUD 与 `/test`，新增 `GET /presets`、`POST /models` 与 Codex OAuth 4 端点<br>• `cmd/server/main.go` 装配环境变量（`APIS_LLM_SSRF_POLICY`、`APIS_LLM_ALLOWED_PRIVATE_HOSTS`） | `internal/server/ai/orchestrator.go`<br>`internal/server/api/`<br>`cmd/server/main.go` | • 全量 API 脱敏断言单测（零明文 Key/Token/密文回显）<br>• 旧 API 请求体（不传 `provider_type`）100% 向后兼容测试 |
| **Phase 5：Web 前端配置与工作台适配** | • `web/src/lib/api.ts`、`settingsApi.ts` DTO 与接口对接<br>• `LLMProviderModal`：7 供应商模式卡片、Model Combobox（下拉预设/远端拉取 + 自由输入）、Codex 两步粘贴 PKCE 向导、OpenCode Go 自动联动与手动覆盖、高级参数折叠区<br>• `LLMSettingsSection` 四色认证状态与手动刷新按钮、`WorkbenchTopBar` 供应商徽标 | `web/src/` | • `npm run build` / TypeScript 零报错<br>• 移动端 `<768px` 所有按钮 `min-h-[44px]` 与深色极客主题对比度检查 |
| **Phase 6：安全回归、旧库兼容与全量构建** | • 构造真实 v1.0 旧版 `001` SQLite 数据库文件执行升级回归测试<br>• 安全红队回归（SSRF/IMDS/IPv4-mapped/重定向/State 篡改/OAuth 并发刷新/日志与错误脱敏）<br>• `go test -race ./...`、`CGO_ENABLED=0` 静态交叉编译验证（Agent 与 Server）及前端嵌入构建验证 | 全仓库只读验证与回归测试 | • 全部单测与竞态检测全绿<br>• 无 CGO 依赖引入、无 Node/TS 服务端运行时引入 |
