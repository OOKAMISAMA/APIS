# APIS 会话多模态视觉排查（图片上传与 LLM Vision）工程设计文档

> **文档状态**：Approved（已评审定稿）  
> **适用仓库**：`github.com/OOKAMISAMA/APIS`（Go 1.26 / React 18 + TypeScript + Vite + Tailwind CSS）  
> **前置规范与关联设计**：  
> - 全局硬约束：[AGENTS.md](../../AGENTS.md)  
> - 后端编码规范：[.agents/rules/go-backend.md](../../.agents/rules/go-backend.md)  
> - 前端编码规范：[.agents/rules/web-frontend.md](../../.agents/rules/web-frontend.md)  
> - 多协议 LLM 抽象：[docs/designs/design-llm-providers.md](./design-llm-providers.md)  
> - 前缀缓存亲和性与 Rollup 压缩：[docs/designs/design-session-cache-affinity.md](./design-session-cache-affinity.md)

---

## 1. 背景、核心场景与边界（Goals / Non-Goals）

### 1.1 背景与运维高频场景

当前 APIS 的 AI 排障会话仅支持纯文本用户输入（`POST /api/v1/sessions/{id}/messages` 的 `content` 字段）。但在真实运维与个人开发者排障场景中，大量现场证据天然以图像形式存在，强行手抄或转述不仅耗时，还极易遗漏关键报错行与上下文指标：

1. **终端与控制台报错截图**：SSH 终端栈追踪、KVM/VNC 引导失败画面（无法复制文本）、内核 Panic、systemd 启动报错或容器启动日志截屏。
2. **监控面板曲线图**：Grafana / Prometheus / 云厂商控制台的 CPU/内存锯齿曲线、连接池打满拐点、慢查询毛刺、磁盘 IO Wait 突增趋势图。
3. **告警弹窗与 Web 控制台状态**：浏览器 Network/Console 报错、Nginx/CDN 502/504 页面、数据库死锁或防火墙安全组规则面板截图。
4. **拓扑与配置截图**：网络链路图、代理转发关系图、路由器/云负载配置页截图。

引入多模态视觉能力后，APIS 形成完整闭环：**用户粘贴/上传故障截图 → 视觉 LLM 识别关键错误码/进程/指标异常 → 结合已接入的 Agent 节点自动调用 `execute_command` 发起只读（L1）命令实证复核 → 提出修复命令进入 L2 审批执行**。

### 1.2 核心目标（Goals）

- **端到端多模态排障闭环**：用户可在工作台通过剪贴板粘贴（`Ctrl+V`）、拖拽或文件选择上传截图（支持图文混发与纯图发送），并与 Agent ReAct 工具调用无缝协同。
- **零 CGO 与轻量单容器兼容**：严格遵守 `AGENTS.md` 硬约束，服务端继续采用纯 Go（`modernc.org/sqlite` WAL + `foreign_keys=ON`），图片原始字节落本地持久化数据卷目录（与 SQLite 同目录树），**绝不破坏 `cmd/agent` 的 `CGO_ENABLED=0` 静态交叉编译**。
- **全 5 套 Wire 协议统一适配**：无缝支持 `openai_chat`、`openai_responses`（含 Codex OAuth）、`anthropic_messages`、`gemini_generate`、`ollama_chat` 五套协议驱动，并对不支持视觉的模型提供前后双端拦截与中途切换模型时的历史图片安全降级。
- **缓存亲和性与长会话成本可控**：活跃窗口内的图片载荷序列化保持字节级确定性，不破坏 KV Prefix Cache 命中率；Token 估算计入图片成本，并在 Rollup 压缩时将历史图片事实沉淀为文本后卸载原始图片载荷。
- **零信任安全基线**：从上传魔数校验、解压炸弹防护、防路径穿越/IDOR、响应头防 XSS 到隐私边界提示，全面对齐 `cmd/server/security_regression_test.go` 红队审计标准。

### 1.3 非目标（Non-Goals）

本期**明确不包含**以下能力，避免范围膨胀：

- **非图像附件**：不支持 PDF、Word/Excel、音视频、日志大文本文件上传（长文本日志继续通过文本粘贴或 Agent 直接读取目标节点文件获取）。
- **外部对象存储（S3 / OSS / MinIO）**：APIS 定位面向个人开发者的轻量单容器平台，本期仅实现本地文件系统存储。
- **AI 生成/编辑图片**：仅支持用户输入图像（Vision Input），不处理上游返回的生成图像内容块。
- **独立 OCR 预处理管线**：不集成 Tesseract 或外部 OCR 服务，直接由具备视觉能力的 LLM 端到端理解图像（包括曲线走势、UI 布局等纯 OCR 难以表达的信息）。
- **跨会话全局图片库 / 附件复用**：附件严格绑定到单个 `session_id` 生命周期，不支持跨会话引用或分享链接。
- **服务端静态缩略图二次转码缓存**：本期前端直接展示已上传图片并通过宽高元数据占位（详见第 8 节），避免引入复杂转码队列与多份派生文件管理。

### 1.4 未来扩展预留点

1. **存储后端抽象**：服务端通过独立的 `AttachmentStore` 接口隔离本地磁盘 IO，未来若演进为多副本部署，可无痛新增 S3/OSS 实现，且 `session_attachments` 表预留 `storage_key` 字段解耦逻辑 ID 与物理路径。
2. **多模态内容块扩展**：复用 `internal/server/ai/wire/types.go` 既有的 `ContentBlock` 联合体，新增 `BlockTypeImage = "image"`；未来支持文档或音频块时可沿同一 `MessageBlocksEnvelope`（`v: 1`）平滑演进。
3. **模型能力矩阵扩展**：在 `providers.ProviderExtraConfig` 与 `providers.RecommendedModel` 中引入 `SupportsVision *bool`，结构上可自然扩展至 `SupportsAudio` / `SupportsPDF` 等能力位。

---

## 2. 总体架构与端到端数据流

### 2.1 核心架构不变量（Hard Invariants）

在设计落地与评审中，以下 5 条架构不变量不可违背：

1. **图片字节绝不入 SQLite**：`apis.db` 仅持久化附件元数据（`session_attachments`）和消息中的轻量引用块（`messages.blocks_json`）。避免二进制 Blob 导致 SQLite WAL 膨胀、Checkpoint 抖动与单连接锁竞争（`sqlite.go` 固定 `db.SetMaxOpenConns(1)`）。
2. **图片二进制/Base64 绝不走 SSE 推送**：`internal/server/ai/types.go` 的 `Event` 结构体与 `web/src/lib/sse.ts` 仅传输文本流与轻量事件元数据；前端展示图片一律走鉴权 HTTP `GET /api/v1/sessions/{id}/attachments/{attachmentId}`（利用浏览器原生存取缓存与 `ETag`）。
3. **落盘 JSON 与内存载荷严格隔离**：`wire.ContentBlock` 中仅用于发起上游 LLM 请求的二进制/Base64 临时载荷字段必须标注 `json:"-"`，从类型系统上杜绝 Base64 被误写入 `messages.blocks_json` 或日志。
4. **路由必须挂载于 `/api/v1/` 前缀**：核查 `internal/server/api/auth.go:705-708` 可知，`isPublicAPIPath(path)` 对**任何非 `/api/v1/` 前缀的路径直接放行跳过鉴权**。因此所有附件路由**必须**注册在 `/api/v1/sessions/{id}/attachments...` 下，严禁挂载为 `/api/sessions/...`。
5. **严格遵守包边界与零 CGO**：`internal/server/ai/wire` 仅依赖 stdlib、`store`、`netguard`（不依赖 `ai`）；`cmd/agent` 与 `internal/agent/...` 不引入任何图像处理包，保持全平台静态交叉编译零回归。

### 2.2 端到端数据流时序图

```mermaid
sequenceDiagram
    autonumber
    actor User as 用户 (Web 工作台)
    participant UI as ChatComposer / ChatStream
    participant API as HTTP API (/api/v1/sessions)
    participant DB as SQLite (modernc.org WAL)
    participant FS as 本地卷 (/data/attachments)
    participant Orch as AI Orchestrator
    participant Wire as Wire Transform & 5套驱动
    participant LLM as 上游视觉 LLM

    User->>UI: 粘贴(Ctrl+V) / 拖拽 / 选图
    UI->>UI: 客户端预检 (MIME/大小/可选长边缩放)
    UI->>API: POST /api/v1/sessions/{id}/attachments (multipart/form-data)
    API->>API: AuthMiddleware校验 + 会话存在校验 + MaxBytesReader(5MiB)
    API->>API: 魔数检测 + DecodeConfig校验格式与像素上限
    API->>FS: 原子写入 {session_id}/{attachment_id}.{ext}
    API->>DB: INSERT session_attachments (message_id=NULL 草稿态)
    API-->>UI: 201 Created (attachment_id, mime_type, width, height, url)
    UI->>UI: 渲染待发缩略图队列

    User->>UI: 点击发送 (文本 + attachment_ids 或 仅图片)
    UI->>API: POST /api/v1/sessions/{id}/messages {content, attachment_ids}
    API->>API: 校验会话归属 + 校验当前模型 supports_vision=true
    API->>DB: 单事务创建 user Message(含BlockTypeImage元数据) 并原子绑定 attachment.message_id
    API-->>UI: 202 Accepted (message_id, attachments元数据)
    UI->>UI: 乐观插入用户消息气泡 (用 width/height 骨架防 CLS)
    UI->>API: GET /api/v1/sessions/{id}/attachments/{attId} (携带 apis_token Cookie)
    API->>FS: 流式回传原图 + nosniff/CSP/ETag/Cache-Control
    API-->>UI: 200 OK (image bytes)

    API->>Orch: 异步执行 RunPreparedTurn / RunTurn
    Orch->>DB: 读取会话历史消息 (从 rollup_anchor_message_id 起)
    Orch->>FS: 仅对活跃窗口内的 BlockTypeImage 按需水合读取字节
    Orch->>Wire: TransformMessages (若当前模型不支持视觉则降级为文本占位)
    Wire->>Wire: 对应 Wire 驱动编码为各自多模态 JSON 结构
    Wire->>LLM: 流式发起推理请求 (HTTPS / netguard)
    LLM-->>Wire: SSE 流式返回诊断文本 / execute_command 工具调用
    Wire-->>Orch: 归一化 UnifiedStreamDelta
    Orch-->>UI: SSE 仅推送文本增量与工具审批事件 (无图片二进制)

    Note over Orch,DB: 当活跃上下文触发双水位 Rollup 压缩时
    Orch->>Orch: buildRollupSummarizationInput 将旧图记为元数据标记(不重传原图)
    Orch->>DB: 推进 rollup_anchor_message_id 并保存 6 段式摘要
    Note over Orch,FS: 归档区历史图片不再水合发给 LLM，但仍保留于磁盘供 UI 历史回看
```

### 2.3 模块职责边界总览

| 模块 / 目录 | 职责边界 |
| :--- | :--- |
| `internal/server/store/` | 新增 Migration `006_session_attachments`、`SessionAttachment` 模型、`AttachmentRepository` 接口及 `SQLiteStore` 原子绑定/查询/GC 实现 |
| `internal/server/attachments/`（新建） | 本地文件安全读写（`AttachmentStore` 接口 + `LocalStore` 实现）、魔数与 `DecodeConfig` 图像校验、像素炸弹拦截、路径穿越防护、后台 GC 调度器 |
| `internal/server/api/` | 新增 `attachments.go`（上传/下载/删除 Handler）、扩展 `sessions.go`（`handlePostSessionMessage`、`handleDeleteSession`、`MessageResponse`）与 `settings.go`（`supports_vision` 暴露） |
| `internal/server/ai/providers/` | `models.go` / `presets.go` / `factory.go` 新增视觉能力元数据与 `ResolveSupportsVision` 解析逻辑 |
| `internal/server/ai/wire/` | `types.go` 新增 `BlockTypeImage`；`transform.go` 处理非视觉模型历史图片降级与 `findLastNonEmptyUserIdx`；5 套 Wire 驱动序列化与 `errors.go` 错误分类 |
| `internal/server/ai/` | `orchestrator.go` 按需水合活跃窗口图片；`rollup.go` 计入图片 Token 估算并在摘要输入中卸荷归档图片；`title.go` 适配纯图首轮自动命名 |
| `web/src/lib/` & `web/src/pages/workbench/` & `web/src/pages/settings/` | Multipart 上传封装、`ChatComposer` 粘贴/拖拽/队列、`ChatStream` 网格占位与 Lightbox 灯箱、`chatNavigation` 时间线摘要兜底、`LLMProviderModal` 视觉开关 |

---

## 3. 存储架构与数据库 Schema 设计

### 3.1 磁盘目录布局与持久化兼容

核查 `cmd/server/main.go`、`docker-compose.yml` 与 `.env.example` 现有数据目录约定：
- `docker-compose.yml` 挂载单数据卷 `./data:/data`；
- `APIS_DB_PATH` 默认 `/data/apis.db`；
- `.master.key`、`APIS_DOWNLOADS_DIR`（`/data/downloads`）、`.server-signing.key` 均位于 `filepath.Dir(APIS_DB_PATH)` 下。

因此附件根目录默认推导为：

```text
APIS_ATTACHMENTS_DIR（未显式配置时） = filepath.Join(filepath.Dir(opts.DBPath), "attachments")
```

容器内默认路径即 `/data/attachments`（宿主机 `./data/attachments`），**用户无需修改现有 `docker-compose.yml` 挂载卷即可在镜像升级或容器重建后完整保留历史图片**。当 `APIS_DB_PATH=:memory:`（单元测试场景）且未显式传入 `AttachmentsDir` 时，使用 `os.MkdirTemp("", "apis-attachments-*")` 并在 `Server.Close()` 时自动清理，保证全套单测隔离且不污染工作区。

#### 磁盘目录结构

```text
/data/attachments/
├── sess_01a2b3c4.../
│   ├── att_9f8e7d6c5b4a3210fedcba9876543210.png
│   └── att_1234567890abcdef1234567890abcdef.webp
└── sess_98f7e6d5.../
    └── att_abcdef0123456789abcdef0123456789.jpg
```

#### 命名、隔离与去重策略分析

1. **严格防路径穿越命名**：磁盘路径永远由服务端生成的 `session_id`（正则校验 `^[a-zA-Z0-9_-]{1,64}$`）与随机 `attachment_id`（`att_` + 16 字节 `crypto/rand` 十六进制编码，128-bit 熵）加上白名单规范扩展名（`.png` / `.jpg` / `.webp`）拼接而成。用户上传的 `original_filename` **仅作为元数据存入 SQLite**，绝不参与任何文件系统路径构造。
2. **原子落盘**：写入时先写同目录临时文件 `.tmp-<rand>`，落盘并关闭后再 `os.Rename` 至最终文件名，避免进程异常退出留下半截损坏文件。
3. **选择「按会话隔离」而非「跨会话 SHA-256 全局去重」的原因**：
   - **删除语义极简**：删除会话只需单次 `os.RemoveAll(<root>/<session_id>)`，无需维护跨会话引用计数（refcount）或在并发上传/删除时处理复杂的 TOCTOU 竞态；
   - **安全隔离更彻底**：天然杜绝物理文件层面的跨会话侧信道风险；
   - **保留 `sha256` 列用于审计与同会话去重/ETag**：表中仍记录内容 `sha256`，直接用作 HTTP `ETag` 实现强缓存协商，并可作为后续扩展依据。

### 3.2 `AttachmentStore` 存储抽象接口

在 `internal/server/attachments/store.go` 定义最小存储接口，供 `api.Server` 与 `ai.Orchestrator` 共同消费：

```go
type StoredBlob struct {
    StorageKey string // 相对根目录路径，如 "<session_id>/<attachment_id>.png"
    SizeBytes  int64
    SHA256     string
}

type AttachmentStore interface {
    // Save 校验并原子落盘图片字节，返回规范化存储键与摘要。
    Save(ctx context.Context, sessionID, attachmentID, ext string, r io.Reader) (*StoredBlob, error)
    // Open 只读打开附件（供 HTTP 流式下载与 Orchestrator 水合使用）。
    Open(ctx context.Context, storageKey string) (io.ReadSeekCloser, error)
    // Delete 删除单个物理文件（不存在时视为幂等成功）。
    Delete(ctx context.Context, storageKey string) error
    // DeleteSessionDir 删除整个会话目录（不存在时视为幂等成功）。
    DeleteSessionDir(ctx context.Context, sessionID string) error
    // ListSessionDirs 枚举根目录下现有会话目录名，供后台孤儿目录 GC 对账。
    ListSessionDirs(ctx context.Context) ([]string, error)
    // UsageBytes 统计当前附件目录已用总字节数（或借助 SQLite 聚合）。
    UsageBytes(ctx context.Context) (int64, error)
}
```

### 3.3 SQLite 表结构与向后兼容迁移（Migration `006_session_attachments`）

核查 `internal/server/store/migrations.go`，当前最新迁移版本为 **v5（`005_session_title_source`）**。本期新增 **v6（`006_session_attachments`）**：

```sql
-- Migration 6: 006_session_attachments
CREATE TABLE IF NOT EXISTS session_attachments (
    id                TEXT PRIMARY KEY,
    session_id        TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    message_id        TEXT REFERENCES messages(id) ON DELETE CASCADE,
    kind              TEXT NOT NULL DEFAULT 'image', -- 预留扩展，当前固定 'image'
    mime_type         TEXT NOT NULL,                 -- 'image/png' | 'image/jpeg' | 'image/webp'
    original_filename TEXT NOT NULL DEFAULT '',      -- 仅用于展示与日志，已清洗控制字符并截断 <= 255
    storage_key       TEXT NOT NULL UNIQUE,          -- '<session_id>/<id>.<ext>'
    size_bytes        INTEGER NOT NULL,
    width             INTEGER NOT NULL,
    height            INTEGER NOT NULL,
    sha256            TEXT NOT NULL,
    created_at        INTEGER NOT NULL,              -- Unix 毫秒时间戳（与库内全表一致）
    bound_at          INTEGER                        -- 绑定到具体 message 时的 Unix 毫秒时间戳；NULL 表示未发送草稿
);

-- 支撑按会话查询、单会话配额统计与绑定校验
CREATE INDEX IF NOT EXISTS idx_session_attachments_session
    ON session_attachments(session_id, created_at);

-- 支撑按消息反查附件
CREATE INDEX IF NOT EXISTS idx_session_attachments_message
    ON session_attachments(message_id)
    WHERE message_id IS NOT NULL;

-- 支撑后台 GC 快速扫描超期未绑定草稿（部分索引，扫描零全表成本）
CREATE INDEX IF NOT EXISTS idx_session_attachments_orphans
    ON session_attachments(created_at)
    WHERE message_id IS NULL;
```

#### 向后兼容与 `store.Store` 扩展

- **向后兼容**：新增表无破坏性 `ALTER TABLE`，现有所有 `sessions` / `messages` 旧行零迁移成本；旧库升级后 `PRAGMA foreign_keys=ON` 自动生效。
- **`store.Store` 接口扩展**（`internal/server/store/repository.go`）：新增 `Attachments() AttachmentRepository`，核心方法包括：
  - `Create(ctx, att *SessionAttachment) error`
  - `GetByID(ctx, id string) (*SessionAttachment, error)`
  - `ListBySession(ctx, sessionID string) ([]*SessionAttachment, error)`
  - `ListByIDs(ctx, sessionID string, ids []string) ([]*SessionAttachment, error)`
  - `CreateMessageWithAttachments(ctx, msg *Message, attachmentIDs []string, boundAt time.Time) ([]*SessionAttachment, error)`（单事务内同时完成消息写入与 `UPDATE session_attachments SET message_id = ?, bound_at = ? WHERE id = ? AND session_id = ? AND message_id IS NULL`，检查每一条影响行数均为 1，否则整体回滚并返回明确哨兵错误）
  - `DeleteDraft(ctx, sessionID, id string) (*SessionAttachment, error)`（仅当 `message_id IS NULL` 时删除，若已绑定返回 `ErrAttachmentBound`）
  - `ListExpiredDrafts(ctx, cutoff time.Time, limit int) ([]*SessionAttachment, error)`
  - `DeleteByIDs(ctx, ids []string) (int64, error)`
  - `SessionStats(ctx, sessionID string) (count int, totalBytes int64, err error)` & `GlobalTotalBytes(ctx) (int64, error)`

### 3.4 `messages` 表内容块扩展与向后兼容

核查 `internal/server/store/models.go:324-332` 与 `internal/server/ai/wire/types.go:98-102`：
- `messages` 表已拥有 `blocks_json TEXT NOT NULL DEFAULT ''` 列，内部格式统一为 `wire.MessageBlocksEnvelope`（`{"v": 1, "blocks": [...]}`）。
- 现有 `RoleUser` 纯文本消息将文本存入 `messages.content` 且 `blocks_json == ""`。

#### 多模态 `RoleUser` 消息落库 Schema

当用户消息包含图片附件时：
- `messages.content`：保存用户输入的原始纯文本（若用户**仅发图片不输入文字**，则为空字符串 `""`）；
- `messages.blocks_json`：保存 `MessageBlocksEnvelope`，按顺序包含 `image` 元数据块（可选伴随 `text` 块，或仅存 `image` 块而在解析时与 `content` 合并——**本设计推荐将完整 `blocks` 顺序写入 `blocks_json`，同时保留 `messages.content` 镜像用户文本**，与现有 `assistant` 消息双写习惯完全一致）：

```json
{
  "v": 1,
  "blocks": [
    {
      "type": "image",
      "attachment_id": "att_9f8e7d6c5b4a3210fedcba9876543210",
      "mime_type": "image/png",
      "width": 1920,
      "height": 1080,
      "size_bytes": 412830,
      "filename": "grafana-cpu-spike.png"
    },
    {
      "type": "text",
      "text": "帮我看看 web-01 为什么 14:20 左右 CPU 突然飙升"
    }
  ]
}
```

#### 向后兼容规则

1. **旧纯文本用户消息（`blocks_json == ""`）**：`parseStoredMessageBlocks` 沿用现有逻辑，直接将其映射为单个 `BlockTypeText{Text: msg.Content}`，行为 100% 不变。
2. **新纯文本用户消息（无附件）**：继续保持 `blocks_json == ""`，避免无意义 JSON 膨胀。
3. **新含图用户消息（`blocks_json != ""`）**：
   - `parseStoredMessageBlocks` 读取 `envelope.Blocks` 完整还原 `[BlockTypeImage..., BlockTypeText?]`（图片顺序严格与用户提交的 `attachment_ids` 顺序一致，确保前缀缓存确定性）；
   - `api.MessageResponse` 不直接暴露内部 `blocks_json`（维持现有抽象），新增 `attachments` 字段：
     ```go
     type MessageAttachmentDTO struct {
         ID        string `json:"id"`
         MIME      string `json:"mime_type"`
         Filename  string `json:"filename,omitempty"`
         SizeBytes int64  `json:"size_bytes"`
         Width     int    `json:"width"`
         Height    int    `json:"height"`
         URL       string `json:"url"` // "/api/v1/sessions/{sessionID}/attachments/{id}"
     }
     ```
   - `toMessageResponses` 从 `msg.BlocksJSON` 提取 `BlockTypeImage` 构造 `MessageResponse.Attachments`，无需额外 `JOIN` 查询，保持 `GET /api/v1/sessions/{id}` 与 `GET /api/v1/sessions/{id}/messages` 单表读取低延迟。

### 3.5 生命周期、垃圾回收（GC）与容量配额

#### 1. 会话删除级联清理（一致性与容错）

在 `handleDeleteSession`（`internal/server/api/sessions.go:647-680`）中按如下顺序执行：
1. `s.orchestrator.AbortSession(ctx, id)`：中止进行中的 AI 推理，防止并发水合读盘。
2. `s.store.Sessions().Delete(ctx, id)`：SQLite `ON DELETE CASCADE` 原子清理 `messages` 与 `session_attachments` 元数据（**先删库再删文件**，确保删除失败不会出现“DB 有记录但磁盘无图”的脏状态）。
3. `s.attachments.DeleteSessionDir(ctx, id)`：立即尝试删除 `<attachments_dir>/<session_id>/`。若因短暂文件句柄占用或 IO 异常失败，记录 `slog.Warn` 并**不阻塞 HTTP 200 返回**，交由下方后台 GC 兜底回收。

#### 2. 孤儿草稿清理与磁盘对账 GC

服务端启动一个受 `Server.baseCtx` 控制的轻量后台 GC 协程（`internal/server/attachments/gc.go`）：
- **触发时机**：服务启动后延迟 30 秒执行首次扫描，之后每 `APIS_ATTACHMENT_GC_INTERVAL`（默认 `1h`）周期执行。
- **阶段 A — 超期未绑定草稿清理**：
  - 查询 `session_attachments WHERE message_id IS NULL AND created_at < now - TTL`（默认 TTL `24h`，分批 200 条）；
  - 对每条记录执行条件删除 `DELETE FROM session_attachments WHERE id = ? AND message_id IS NULL`（**防止与并发正在发送的消息绑定产生竞态**）；
  - 仅当 DB 影响行数 == 1 时，删除对应磁盘文件。
- **阶段 B — 孤儿物理目录与孤儿物理文件对账**：
  - 扫描 `<attachments_dir>/` 下的会话子目录，若目录修改时间超过宽限期（如 10 分钟，避开刚创建中的竞态）且对应 `session_id` 在 `sessions` 表中已不存在，则调用 `DeleteSessionDir` 清理；
  - 扫描残留 `.tmp-*` 临时文件（mtime > 15 分钟）直接删除。

#### 3. 配额限制与新增环境变量配置

为防止单节点磁盘被截图撑爆，设置多层配额（均支持环境变量覆盖）：

| 环境变量 | 默认值 | 说明 | 涉及变更文件 |
| :--- | :--- | :--- | :--- |
| `APIS_ATTACHMENTS_DIR` | `<dirname(APIS_DB_PATH)>/attachments` | 图片附件存储根目录 | `.env.example`, `cmd/server/main.go`, `DEPLOY.md` |
| `APIS_ATTACHMENT_MAX_BYTES` | `5242880`（5 MiB） | 单张图片上传体积硬上限 | `.env.example`, `cmd/server/main.go`, `DEPLOY.md` |
| `APIS_ATTACHMENT_MAX_PER_MESSAGE` | `4` | 单条用户消息最多绑定图片张数 | `.env.example`, `cmd/server/main.go` |
| `APIS_ATTACHMENT_MAX_PER_SESSION` | `50` | 单个会话最多保留图片总数（含草稿与已绑定） | `.env.example`, `cmd/server/main.go` |
| `APIS_ATTACHMENT_MAX_TOTAL_BYTES` | `1073741824`（1 GiB） | 全局附件目录磁盘配额上限（`0` 表示不限） | `.env.example`, `cmd/server/main.go`, `DEPLOY.md` |
| `APIS_ATTACHMENT_DRAFT_TTL` | `24h` | 未发送草稿附件孤儿回收超时 | `.env.example`, `cmd/server/main.go` |
| `APIS_ATTACHMENT_GC_INTERVAL` | `1h` | 后台垃圾回收扫描周期 | `.env.example`, `cmd/server/main.go` |

**部署文档同步检查点（`DEPLOY.md` & `docker-compose.yml`）**：
- `DEPLOY.md` 第 4.2 节 Nginx 反向代理模板当前已配置 `client_max_body_size 8m;`，对默认 5 MiB 单图上传（含 Multipart 头部开销约 5.1 MiB）天然兼容；文档中需新增备注说明：若用户调大 `APIS_ATTACHMENT_MAX_BYTES`，需同步放大 Nginx `client_max_body_size`（至少为单图上限 + 2 MiB）。
- `DEPLOY.md` 第 7 节（数据备份与恢复）需补充提示：除 `/data/apis.db` 与 `.master.key` 外，备份整个 `./data` 目录即可同步包含 `/data/attachments`。

---

## 4. HTTP API 契约设计

### 4.1 路由总览与 `/api/v1/` 鉴权安全红线

> **安全红线提醒**：`internal/server/api/auth.go:705-708` 中 `isPublicAPIPath` 对非 `/api/v1/` 前缀的所有路径均返回 `true`（免鉴权）。因此所有附件端点**必须**严格挂载在 `/api/v1/` 前缀下，路径参数风格对齐 `internal/server/api/server.go:380-396`（使用 `{id}`、`{attachmentId}`）。

| Method | Path | 鉴权方式 | 用途 |
| :--- | :--- | :--- | :--- |
| `POST` | `/api/v1/sessions/{id}/attachments` | Cookie (`apis_token`) 或 `Authorization: Bearer` | 上传单张图片草稿 |
| `GET` | `/api/v1/sessions/{id}/attachments/{attachmentId}` | Cookie (`apis_token`) 或 `Authorization: Bearer` | 获取原图（支持浏览器 `<img>` 与 `ETag`） |
| `DELETE` | `/api/v1/sessions/{id}/attachments/{attachmentId}` | Cookie (`apis_token`) 或 `Authorization: Bearer` | 发送前删除未绑定草稿图片 |
| `POST` | `/api/v1/sessions/{id}/messages` | Cookie (`apis_token`) 或 `Authorization: Bearer` | 发送消息（扩展支持 `attachment_ids`） |

> **浏览器 `<img>` 鉴权说明**：APIS 登录后由服务端下发 `HttpOnly; SameSite=Lax; Path=/` 的 `apis_token` Cookie（`internal/server/api/auth.go:25-26`）。因此前端 `<img src="/api/v1/sessions/{id}/attachments/{attachmentId}">` 在同源下自动携带该 Cookie 通过 `AuthMiddleware`，**严禁**在 URL Query 中拼接 JWT/Token，防止凭证泄漏到浏览器历史、代理日志或 Referer 头。

### 4.2 `POST /api/v1/sessions/{id}/attachments`

上传单张图片并存为当前会话的草稿附件（`message_id = NULL`）。多图上传由前端按文件并发（限并发 2~3）逐张调用本接口，实现单张独立进度、单张失败重试及单张 5 MiB 上限与反向代理体量精准匹配。

- **请求头**：`Content-Type: multipart/form-data; boundary=...`
- **表单字段**：
  - `file`（必填）：图片文件二进制流。
- **服务端校验流水线**：
  1. 校验会话 `{id}` 存在（不存在返回 `404`）。
  2. 校验当前会话解析出的 LLM Provider 是否支持视觉（若不支持，拒绝上传返回 `400`，错误码 `vision_not_supported`；避免用户费时上传后发送时才报错）。
  3. **轻量上传并发限流**：通过带缓冲信号量（默认并发上限 `8`，可配置）控制同时读取与校验大文件的请求数，防止突发并发上传引发容器内存尖峰；超出并发等待或上下文取消时快速失败。
  4. **前置快速配额初检**：初检会话附件数（`count < max_per_session`）与全局占用（`global_bytes < max_total_bytes`），明显超限时在读取请求体前直接拦截返回 `429`/`507`。
  5. 使用 `http.MaxBytesReader(w, r.Body, maxBytes + 256*1024)` 限制原始请求体，并调用 `r.MultipartReader()` 流式读取 `file` 字段（限制单文件字节 `<= APIS_ATTACHMENT_MAX_BYTES`，避免 `ParseMultipartForm` 无界缓存内存）。
  6. 读取文件流至受限缓冲（最多 `maxBytes + 1` 字节），执行魔数检测 + `image.DecodeConfig` 像素边界校验 + WebP `VP8X` 动画位拦截（详见第 7 节）。
  7. 原子写入磁盘后，在 **SQLite 单事务内执行精确配额复核与入库**：`SELECT COUNT(*) FROM session_attachments WHERE session_id = ?` 校验 `< max_per_session`，且 `SELECT COALESCE(SUM(size_bytes), 0) + incoming_size <= max_total_bytes` 校验全局配额（杜绝临近上限时并发上传击穿配额），随后 `INSERT session_attachments`；若事务校验失败或 DB 写入失败，立即回滚并删除已落盘物理文件。
- **成功响应 (`201 Created`)**：
  ```json
  {
    "id": "att_9f8e7d6c5b4a3210fedcba9876543210",
    "session_id": "sess_01a2b3c4",
    "mime_type": "image/png",
    "filename": "grafana-cpu-spike.png",
    "size_bytes": 412830,
    "width": 1920,
    "height": 1080,
    "url": "/api/v1/sessions/sess_01a2b3c4/attachments/att_9f8e7d6c5b4a3210fedcba9876543210",
    "created_at": "2026-12-15T10:30:00Z"
  }
  ```
- **错误响应契约**（对齐现有 `writeAPIError`，并建议扩展可选结构化 `code` 字段便于前端精准展示本地化提示）：
  ```json
  {
    "error": "attachment exceeds maximum allowed size (5 MiB)",
    "code": "attachment_too_large"
  }
  ```

| HTTP 状态码 | `code` | 触发条件 |
| :--- | :--- | :--- |
| `400` | `invalid_multipart` | 非 multipart 请求或缺少 `file` 字段 |
| `400` | `unsupported_media_type` | 文件头魔数或真实解码格式不在白名单（PNG/JPEG/WebP）内（含 SVG/HTML/XML 伪装） |
| `400` | `image_dimensions_exceeded` | 单边像素 > `8192`、总像素 > `33,554,432`（33MP）或宽高非法（`<= 0`） |
| `400` | `vision_not_supported` | 当前会话关联的模型不支持视觉输入 |
| `401` | — | 未登录或 Token/Cookie 无效（由 `AuthMiddleware` 拦截） |
| `404` | `session_not_found` | 会话不存在 |
| `413` | `attachment_too_large` | 文件字节超过 `APIS_ATTACHMENT_MAX_BYTES` |
| `429` / `400` | `session_quota_exceeded` | 单会话附件数量达到 `APIS_ATTACHMENT_MAX_PER_SESSION` |
| `507` | `storage_quota_exceeded` | 全局附件总占用达到 `APIS_ATTACHMENT_MAX_TOTAL_BYTES` |

### 4.3 `GET /api/v1/sessions/{id}/attachments/{attachmentId}`

读取并流式返回指定会话下的图片字节。

- **安全与归属校验**：
  1. 校验 `id` 与 `attachmentId` 格式合法。
  2. 从 SQLite 查询 `session_attachments WHERE id = ?`，**严格校验 `att.SessionID == id`**；若记录不存在或归属不匹配，统一返回 `404 Not Found`（防 IDOR 存在性探测）。
- **强制安全与缓存响应头**：
  ```http
  Content-Type: image/png
  Content-Length: 412830
  X-Content-Type-Options: nosniff
  Content-Security-Policy: default-src 'none'; sandbox
  Content-Disposition: inline; filename="att_9f8e7d6c5b4a3210fedcba9876543210.png"
  Cache-Control: private, max-age=31536000, immutable
  ETag: "sha256-e3b0c44298fc1c149afbf4c8996fb924..."
  ```
  - **设计要点**：
    - `Content-Type` 严格取自数据库入库校验后的白名单 `att.MIMEType`，绝不信任用户上传的原始 Header。
    - `X-Content-Type-Options: nosniff` + `Content-Security-Policy: default-src 'none'; sandbox` 彻底封堵直接访问附件 URL 时的 MIME 嗅探与脚本执行风险。
    - `Content-Disposition` 中的文件名使用规范化的 `<id>.<ext>`（严禁直接拼接未经转义的用户原始文件名，防 Header 注入）。
    - `Cache-Control: private, max-age=31536000, immutable`（`private` 防止公共代理缓存鉴权图片；`immutable` 因为附件不可变且 ID 全局唯一，前端会话切换回看零重复下载）配合 `ETag` / `If-None-Match` 支持 `304 Not Modified`。
    - 响应体直接通过 `http.ServeContent` 或 `io.Copy` 流式输出文件描述符，不将整张图片拷贝进内存切片。

### 4.4 `DELETE /api/v1/sessions/{id}/attachments/{attachmentId}`

允许用户在消息发出前从草稿队列移除已上传附件。

- **规则**：
  - 校验记录存在且 `att.SessionID == id`（不匹配返回 `404`）。
  - 仅允许删除 **`message_id IS NULL`** 的未发送草稿；若附件已被绑定至历史消息，返回 **`409 Conflict`**（`code: "attachment_already_bound"`），确保历史消息、审计记录与 KV 前缀缓存完整性不被破坏。
  - SQLite 条件删除成功后删除对应磁盘文件。
- **成功响应 (`200 OK`)**：
  ```json
  {
    "ok": true,
    "id": "att_9f8e7d6c5b4a3210fedcba9876543210"
  }
  ```

### 4.5 `POST /api/v1/sessions/{id}/messages` 扩展契约

扩展 `postMessageRequest`（`internal/server/api/sessions.go:147-150`）：

```json
{
  "content": "帮我看看这张 Grafana 截图里的内存泄漏原因",
  "attachment_ids": [
    "att_9f8e7d6c5b4a3210fedcba9876543210"
  ],
  "max_steps": 10
}
```

#### 核心校验与原子绑定语义

1. **纯图片消息合法性**：校验条件由 `content == ""` 调整为 `content == "" && len(attachment_ids) == 0` 才返回 `400 Bad Request`。
2. **默认引导语义（纯图无文字时）**：
   - 数据库 `messages.content` 与 `BlockTypeText` **保持为空**（前端消息气泡仅渲染图片，不会凭空多出伪造的用户文字）；
   - 在 Orchestrator 构建发往 LLM 的多模态消息时，若某条 `RoleUser` 消息仅有 `BlockTypeImage` 而无任何 `BlockTypeText`，则在 `wire.TransformMessages` 或 `buildPromptMessages` 侧追加一段确定性引导文本块：`"请分析我上传的图片内容，结合当前会话上下文与可用节点信息协助排查问题。"`（固定常量，保证前缀缓存确定性，且满足部分上游模型要求含图消息必须包含至少一个文本 Part 的协议限制）。
3. **数量与去重校验**：
   - `len(attachment_ids) > APIS_ATTACHMENT_MAX_PER_MESSAGE`（默认 4）→ `400`（`too_many_attachments`）；
   - `attachment_ids` 存在重复 ID 或空字符串 → `400`（`duplicate_attachment_id`）。
4. **视觉能力同步拦截**：
   - 当 `len(attachment_ids) > 0` 时，同步解析当前会话的 LLM Provider 并调用 `providers.ResolveSupportsVision(...)`；若为 `false`，直接返回 `400`（`vision_not_supported`），不写入消息也不启动后台 Run。
5. **消除 HTTP 202 异步竞态与会话并发锁竞态窗口（原子执行槽位预占）**：
   - 现有 `handlePostSessionMessage` 校验后即启动 goroutine 并返回 `202 Accepted`。若先落库写消息再去抢占会话执行锁，并发双击发送可能写入一条“悬空未回复”的用户消息；而若延迟到异步 goroutine 再绑定附件，又会导致非法/跨会话/已绑定 `attachment_id` 误返回 `202` 或与草稿 GC 冲突。
   - **设计方案**：在 `Orchestrator` 提供原子执行槽位预占机制 `ReserveSessionRun(ctx, sessionID)`（与 `api.Server` 的 `sessionRuns` 协同统一受同一并发互斥保护）：
     1. **Step 1 — 原子预占执行槽位**：先在内存中原子占住该会话的执行权（若已有活跃 Run，立即返回 `409 Conflict` `ErrSessionBusy`，绝不写库）；
     2. **Step 2 — 同步原子事务校验与绑定**：在已占槽位保护下，于单 SQLite 事务中调用 `CreateMessageWithAttachments`：
        - 校验每个 `attachment_id` 均存在、属于当前 `session_id`、且 `message_id IS NULL`（跨会话或不存在返回 `404` `attachment_not_found`；已被绑定返回 `409` `attachment_already_bound`）；
        - 校验每个附件的物理文件在磁盘上仍可读（防止外部误删导致已落库却无法推理，返回 `410 Gone` `attachment_file_missing`）；
        - 原子插入 `store.Message`（含 `blocks_json`）并设置 `session_attachments.message_id = msg.ID, bound_at = now`，更新 `sessions.updated_at`；
        - **任一校验或写库步骤失败时，立即释放已预占的执行槽位并同步返回对应 4xx/5xx 错误**；
     3. **Step 3 — 槽位交接与异步推理**：事务提交成功后，将已预占的执行槽位直接交接给后台 goroutine 执行 `RunPreparedTurn(runCtx, reservedRun, id, userMsg.ID, ...)`（全程无释放再重抢窗口，彻底杜绝双击竞态）；同时保留 `RunTurn` 支持 `RunOptions.AttachmentIDs` 复用同一原子逻辑供直接 Go 调用与测试使用。
- **成功响应 (`202 Accepted`)**：
  ```json
  {
    "accepted": true,
    "session_id": "sess_01a2b3c4",
    "status": "running",
    "message_id": "msg_a1b2c3d4",
    "attachments": [
      {
        "id": "att_9f8e7d6c5b4a3210fedcba9876543210",
        "mime_type": "image/png",
        "filename": "grafana-cpu-spike.png",
        "size_bytes": 412830,
        "width": 1920,
        "height": 1080,
        "url": "/api/v1/sessions/sess_01a2b3c4/attachments/att_9f8e7d6c5b4a3210fedcba9876543210"
      }
    ]
  }
  ```

---

## 5. 模型视觉能力感知与 5 套 Wire 协议适配

### 5.1 视觉能力元数据与配置模型

核查 `internal/server/ai/providers/presets.go:56-68` 与 `models.go`：
- `LLMProvider` 的扩展参数通过 `extra_config_json` 持久化为 `providers.ProviderExtraConfig`，**无需对 `llm_providers` 表执行任何 Schema 迁移**。
- 在 `providers.ProviderExtraConfig` 新增字段：
  ```go
  type ProviderExtraConfig struct {
      ThinkingBudget  int    `json:"thinking_budget,omitempty"`
      ReasoningEffort string `json:"reasoning_effort,omitempty"`
      ReasoningSummary string `json:"reasoning_summary,omitempty"`
      SupportsVision  *bool  `json:"supports_vision,omitempty"` // nil=按内置模型目录自动识别; true/false=用户手动覆盖
  }
  ```
- 在 `providers.RecommendedModel`（`presets.go:19-28`）新增：
  ```go
  SupportsVision *bool `json:"supports_vision,omitempty"` // 预设推荐模型显式标注视觉能力
  ```

#### 判定优先级：`providers.ResolveSupportsVision(providerType, modelID, extra)`

遵循与 `ResolveModelMetadata`（`providers/models.go`）一致的确定性解析优先级：

1. **用户手动覆盖（最高优先级）**：若 `extra.SupportsVision != nil`，直接返回 `*extra.SupportsVision`（完美适配企业内部网关、自定义模型别名、OpenRouter 聚合模型或新版微调模型）。
2. **内置已知视觉模型目录与规则匹配**：按 `providerType` 与归一化 `strings.ToLower(strings.TrimSpace(modelID))` 匹配：

| Provider 类型 | 默认内置识别为 `supports_vision = true` 的模型规则 | 默认 `false` 的典型模型 |
| :--- | :--- | :--- |
| `openai` / `openai_responses` / `openai_compatible` | `gpt-4o*`, `gpt-4.1*`, `gpt-4.5*`, `gpt-5*`, `o1*`, `o3*`, `o4-mini*`, `chatgpt-4o*`, `gpt-4-turbo*`, `gpt-4-vision*`, 以及通过兼容网关接入的 `claude-3*`/`claude-4*`/`claude-sonnet-*`/`claude-opus-*`/`claude-haiku-*`, `gemini-1.5*`/`gemini-2*`/`gemini-3*`, `qwen*-vl*`, `qwen2.5-vl*`, `qwen3-vl*`, `glm-4v*`, `glm-4.5v*`, `glm-4.6v*`, `kimi-vl*`, `internvl*`, `llama-3.2-*-vision*`, `llama-4*`, `pixtral*`, `gemma-3*`, `minicpm-v*` | `gpt-3.5*`, `o1-mini`, `o1-preview`, `deepseek-chat`, `deepseek-reasoner`, `qwen3-coder*`, 未知自定义名 |
| `openai_codex` | `gpt-5*`, `gpt-5-codex*`, `gpt-5.1*`, `gpt-5.2*`, `gpt-5.3*`, `gpt-5.4*`, `codex-mini*` | 显式非视觉旧模型 |
| `anthropic` | `claude-3-*`, `claude-3.5-*`, `claude-3.7-*`, `claude-4*`, `claude-sonnet-4*`, `claude-opus-4*`, `claude-haiku-4*` | `claude-2*`, `claude-instant*` |
| `gemini` | `gemini-1.5-*`, `gemini-2.*`, `gemini-3.*`, `gemini-pro-vision*` | 纯文本嵌入模型 `text-embedding*` |
| `deepseek` | 当前 DeepSeek 官方主线 API（`deepseek-chat`、`deepseek-reasoner`）默认 `false`（用户若接支持视觉的新模型可通过手动开关开启） | `deepseek-chat`, `deepseek-reasoner` |
| `opencode_go` | 精确匹配 `presets.go` 中各模型：`kimi-k2.5`（支持视觉，`true`），`glm-5` / `minimax-m2.5` / `minimax-m2.7` / `mimo-v2-pro` 按上游实际能力表显式标注（默认保守 `false`，支持用户覆盖） | 纯文本模型 |
| `ollama` | 模型名包含 `-vl`, `llava`, `bakllava`, `moondream`, `minicpm-v`, `llama3.2-vision`, `llama4`, `gemma3`, `qwen2.5vl`, `qwen3-vl`, `pixtral`, `mistral-small3.1` 等已知视觉家族 | `qwen2.5`, `deepseek-r1`, `llama3.1`, 未知本地模型（提示用户可在设置页勾选开启） |

3. **未知模型保守兜底**：未命中上述规则且用户未手动覆盖时，默认返回 `false`（保守安全，避免把大图发往纯文本模型引发 400 报错；用户可在设置页一键开启覆写）。

#### 向后兼容与 API 透出

- **历史数据库行兼容**：已有 `llm_providers` 行的 `extra_config_json` 不含 `supports_vision`（解析为 `nil`），升级后自动按内置规则无缝识别，**用户无需重新配置任何已有 Provider**。
- **API 响应字段**：`LLMProviderResponse`（`internal/server/api/settings.go`）新增：
  - `supports_vision: bool`（最终生效值）
  - `supports_vision_override: *bool`（`null`=自动，`true`/`false`=手动覆盖）
  - `supports_vision_detected: bool`（内置自动推断值，供设置页在“自动”模式下清晰提示“自动检测：支持 / 不支持”）

### 5.2 双端拦截与中途切换纯文本模型降级策略

1. **当前模型不支持视觉（前后端双端拦截）**：
   - **前端**：`ChatComposer` 禁用选图按钮、拦截粘贴图片与拖拽图片，并在输入框上方展示温和提示条（如“当前模型 `deepseek-chat` 不支持图片输入，请切换视觉模型或在设置中开启视觉能力”），附快捷跳转设置/切换模型入口。
   - **后端**：`POST /api/v1/sessions/{id}/attachments` 与 `POST /api/v1/sessions/{id}/messages`（当 `len(attachment_ids) > 0`）均同步校验 `ResolveSupportsVision`，拒绝请求并返回 `400 vision_not_supported`，防止绕过前端直调 API。
2. **会话中途从视觉模型切换为纯文本模型（允许切换 + 历史安全降级）**：
   - 场景：用户在第 1 轮用 `claude-sonnet-4` 看完监控截图后，第 2 轮在顶部模型切换器中改用 `deepseek-reasoner` 继续深入排查代码或日志。
   - **策略**：`PATCH /api/v1/sessions/{id}` **允许切换**，绝不锁死会话。
   - **降级机制**：在 `wire.TransformTarget`（`internal/server/ai/wire/transform.go`）新增 `SupportsVision bool` 字段。当 `target.SupportsVision == false` 时，`TransformMessages` 在消息克隆后、角色合并前，将历史消息中的所有 `BlockTypeImage` **确定性替换**为 `BlockTypeText`：
     ```text
     [历史图片已省略：当前模型不支持视觉输入 (grafana-cpu-spike.png, image/png, 1920x1080)]
     ```
     - 若图片有 `filename` 则包含文件名，否则省略文件名片段；
     - 降级操作仅作用于发往上游的临时变换结果，**不修改 SQLite 中的原始消息**，也不触发无意义的磁盘图片读取（Orchestrator 在 `SupportsVision == false` 时直接跳过磁盘水合）；
     - 若后续用户再次切回视觉模型，历史图片依然完整可恢复！
   - **前置修复与多文本块/合并边界**：
     - 同步修复 `wire/transform.go:289-308` 中的 `findLastNonEmptyUserIdx`，使其不仅检查 `BlockTypeText`，也将 `BlockTypeImage` 视为非空用户内容，避免纯图消息导致 DeepSeek 锚点计算偏移。
     - 当非视觉降级产生多个相邻 `BlockTypeText`（如降级占位文本 + 原始用户文本）或 `wire/transform.go` 发生相邻同角色 `user` 消息合并时：各文本块按顺序以 `\n` 拼接，所有剩余 `BlockTypeImage` 块严格按原始出现顺序保留，绝不覆盖或丢弃前一条消息的图片。

### 5.3 统一内部多模态数据结构设计（`wire/types.go`）

在 `internal/server/ai/wire/types.go` 扩展 `ContentBlockType` 与 `ContentBlock`：

```go
const (
    BlockTypeText       ContentBlockType = "text"
    BlockTypeThinking   ContentBlockType = "thinking"
    BlockTypeToolUse    ContentBlockType = "tool_use"
    BlockTypeToolResult ContentBlockType = "tool_result"
    BlockTypeImage      ContentBlockType = "image" // 新增
)

type ContentBlock struct {
    Type ContentBlockType `json:"type"`

    // ... 现有 Text / Thinking / ToolUse / ToolResult 字段保持不变 ...

    // BlockTypeImage 持久化元数据（写入 messages.blocks_json）
    AttachmentID  string `json:"attachment_id,omitempty"`
    MIMEType      string `json:"mime_type,omitempty"`
    Width         int    `json:"width,omitempty"`
    Height        int    `json:"height,omitempty"`
    SizeBytes     int64  `json:"size_bytes,omitempty"`
    Filename      string `json:"filename,omitempty"`
    ImageDetail   string `json:"image_detail,omitempty"` // 可选，空值默认 "auto"

    // 运行时水合载荷（严禁序列化落盘！）
    ImageData     []byte `json:"-"` // 原始图片字节（仅在内存水合后传给 Wire 驱动）
    ImageBase64   string `json:"-"` // 按需惰性编码或由水合层填充，json:"-" 强制禁止落盘
}
```

#### Orchestrator 侧水合与防缺失降级

在 `internal/server/ai/orchestrator.go` 构建 `activeHistory`（从 `rollup_anchor_message_id` 之后切片）后、调用 `StreamUnified` 前执行 `hydrateActiveImages(ctx, msgs, supportsVision)`：
- 若 `!supportsVision`：直接跳过磁盘 IO（后续由 `wire.TransformMessages` 转为文本占位）；
- 若 `supportsVision`：仅对活跃窗口内 `BlockTypeImage` 读取磁盘原图并填充 `ImageData` / `ImageBase64`（同一 `attachment_id` 若在单次构筑中出现仅读一次；受全局并发编码信号量限流）；
- 若磁盘物理文件因运维手工清理而意外缺失（`os.ErrNotExist`）：不直接崩毁整条历史会话，记录 `slog.Warn` 并安全降级为 `[历史图片文件已丢失 (filename, WxH)]` 文本块。

### 5.4 5 套 Wire 驱动精确映射表与关键代码改造

#### 总览对照表

| Wire 驱动文件 | 目标 JSON 结构 | `data:<mime>;base64,` 前缀 | 特殊字段 / 细节 | 上游常见限制（参考） |
| :--- | :--- | :--- | :--- | :--- |
| `openai_chat.go` | `messages[].content` 为数组：`[{"type":"text","text":...}, {"type":"image_url","image_url":{"url":"data:<mime>;base64,<b64>","detail":"auto"}}]` | **需要** | 纯文本消息保持 `content: string` 兼容旧网关；**必须修复 `EphemeralTail` 追加逻辑** | OpenAI ~20MB/图（单请求总量受限）；各兼容网关通常 5~10MB |
| `openai_responses.go`（含 Codex） | `input[].content` 数组混排 `{"type":"input_text","text":...}` 与 `{"type":"input_image","image_url":"data:<mime>;base64,<b64>","detail":"auto"}` | **需要** | `oaiRespUserMessage.Content` 从 `[]oaiRespInputText` 泛化为 `[]any` | 同 OpenAI Responses / Codex 上限 |
| `anthropic_messages.go` | `messages[].content` 数组元素：`{"type":"image","source":{"type":"base64","media_type":"<mime>","data":"<b64>"}}` | **不需要（裸 Base64）** | 新增 `anthImageBlock` 实现 `anthBlock`，支持 `cache_control` 挂靠 BP3 | **Anthropic 硬限单图 5MB（注：官方对原始图片或解码后体积严格限制，默认 5MiB 需考虑 Base64 膨胀与 3.75MB 边界，详见下方注释）** |
| `gemini_generate.go` | `contents[].parts` 数组元素：`{"inlineData":{"mimeType":"<mime>","data":"<b64>"}}` | **不需要（裸 Base64）** | `geminiReqPart` 增加 `InlineData *geminiReqInlineData` | Inline payload 总请求体上限 20MB |
| `ollama_chat.go` | `messages[].images`: `["<b64>", ...]`（与 `messages[].content` 字符串同级） | **不需要（裸 Base64）** | `ollamaMessage` 增加 `Images []string` | 取决于宿主机显存/内存 |

> **Anthropic 5MB 边界重要说明**：Anthropic Messages API 规定单张图片 `source.data` 对应的图像体积上限为 **5 MB**（API 文档明确要求原图 ≤ 5 MB，部分版本在网关侧按 Base64 字符串长度 5 MB 校验，约对应原始字节 3.75 MB）。因此在第 7.5 节缩放策略与第 10 节 Open Questions 中需明确：默认全局单图上传上限设为 `5 MiB`（或针对超 3.5 MiB 的图片前端/后端温和缩放优化），同时当上游返回 `413` 或 `image exceeds 5 MB` 时在 `wire/errors.go` 给出明确提示。

#### 各驱动关键实现细节与现有代码隐患修复

1. **`internal/server/ai/wire/openai_chat.go`**
   - 当一条 `user` 消息**不含** `BlockTypeImage` 时，`content` 继续保持为 `string`（完全兼容不支持 array `content` 的老旧 OpenAI 兼容代理与 DeepSeek 接口）；若该消息包含多个 `BlockTypeText`（例如非视觉降级产生的占位文本 + 原始用户文本），统一使用 `\n` 按顺序拼接全部文本块。
   - 当一条 `user` 消息**包含**至少一个 `BlockTypeImage` 时，`content` 序列化为 `[]any`：
     ```json
     {
       "role": "user",
       "content": [
         {
           "type": "image_url",
           "image_url": {
             "url": "data:image/png;base64,iVBORw0KGgo...",
             "detail": "auto"
           }
         },
         {
           "type": "text",
           "text": "帮我看下这个容器 OOM 报错"
         }
       ]
     }
     ```
   - **修复真实代码隐患（`openai_chat.go:794-805`）**：当前 `EphemeralTail` 注入逻辑直接执行 `existing, _ := last["content"].(string)` 并覆盖写回字符串。若最后一条消息是含图 `user` 消息，这会直接销毁图片数组！改造后需按类型分支：
     - 若 `last["content"]` 为 `[]any`：直接 `append(parts, map[string]any{"type": "text", "text": ephem})`；
     - 若为 `string`：维持原有字符串拼接。

2. **`internal/server/ai/wire/openai_responses.go`**（同时服务 `openai_responses` 与 `openai_codex`）
   - 将 `oaiRespUserMessage.Content` 由 `[]oaiRespInputText` 改为 `[]any`；
   - 新增结构体：
     ```go
     type oaiRespInputImage struct {
         Type     string `json:"type"`      // "input_image"
         ImageURL string `json:"image_url"` // "data:<mime>;base64,<b64>"
         Detail   string `json:"detail,omitempty"` // "auto"
     }
     ```
   - `EphemeralTail` 已有 `append(msg.Content, oaiRespInputText{...})` 逻辑，改为 `[]any` 后天然兼容，且追加在图片之后，完全不破坏前缀缓存。

3. **`internal/server/ai/wire/anthropic_messages.go`**
   - 新增 `anthImageSource` 与 `anthImageBlock`：
     ```go
     type anthImageSource struct {
         Type      string `json:"type"`       // "base64"
         MediaType string `json:"media_type"` // "image/png" | "image/jpeg" | "image/webp"
         Data      string `json:"data"`       // 裸 base64，无 data: 前缀
     }

     type anthImageBlock struct {
         Type         string            `json:"type"` // "image"
         Source       anthImageSource   `json:"source"`
         CacheControl *anthCacheControl `json:"cache_control,omitempty"`
     }
     ```
   - `anthImageBlock` 实现 `anthBlock` 接口，且在 `anthMarkCacheable` 中返回 `true` 并支持挂载 `CacheControl`。这样即使最后一条用户消息是纯图（紧跟 `EphemeralTail`），Anthropic 的 3-breakpoint 缓存锚点 **BP3** 也能精准挂载在最后一张静态图片块上，而绝不落在易变的 `ephemeral` 遥测文本上。

4. **`internal/server/ai/wire/gemini_generate.go`**
   - 在 `geminiReqPart`（L55-61）新增：
     ```go
     type geminiReqInlineData struct {
         MIMEType string `json:"mimeType"`
         Data     string `json:"data"` // 裸 base64
     }
     ```
   - 映射 `BlockTypeImage` 为 `geminiReqPart{InlineData: &geminiReqInlineData{MIMEType: blk.MIMEType, Data: b64}}`。

5. **`internal/server/ai/wire/ollama_chat.go`**
   - 在 `ollamaMessage`（L75-82）新增 `Images []string `json:"images,omitempty"``；
   - 遍历 `user` 消息的 `Blocks` 时，将全部 `BlockTypeText` 按序以 `\n` 拼接写入 `Content`，将全部 `BlockTypeImage` 的裸 Base64 按序追加到 `Images`；若 `wire/transform.go` 合并了相邻同角色 `user` 消息，同样按序保留并拼接两条消息的所有 `Images`，避免覆盖丢失。

6. **`internal/server/ai/wire/errors.go` 上游错误细分**
   - 核查 `errors.go:226`：目前所有 HTTP `413` 均被统一归类为 `ErrContextLength`（这会在 `orchestrator.go:974` 触发被动 Rollup 重试）。
   - 多模态场景下，若单轮包含大图导致上游网关返回 `413 Payload Too Large` 或 `400` 且错误体包含 `does not support image` / `vision not supported` / `image_url` invalid / `image exceeds`：
     - 新增 `ErrVisionNotSupported` 与 `ErrPayloadTooLarge` 分类错误；
     - 对 `ErrVisionNotSupported` 直接终止重试并向前端反馈清晰指引（切勿盲目触发 Rollup 压缩）；
     - 对 `ErrPayloadTooLarge`：若历史活跃窗口还有更早轮次的图片，可触发一次 Rollup 卸荷历史图片后重试；若仅本轮图片即超限，则直接明确报错提示减小图片体积或数量。

### 5.5 内存占用、HTTP Body 上限、`netguard` 与超时评估

- **内存占用估算**：
  - 最坏单轮请求（4 张 × 5 MiB 原始图）：原始字节 20 MiB → Base64 字符串 26.7 MiB → `json.Marshal` 请求体约 27 MiB；单请求峰值瞬时内存约 **75~80 MiB**（GC 后快速回收）。
  - **缓解手段**：
    1. 在水合阶段只保留 `ImageBase64`（从文件流直接 `base64.NewEncoder` 写入 `strings.Builder` 一次成型，避免同时持有 `[]byte` 原图与 `string` Base64 两份副本，将峰值内存直接砍掉 ~25%！）；
    2. 为多模态编码加全局并发信号量（如默认最多 `4` 个并发水合请求），防止多会话同时发送大图导致单容器 OOM；
    3. 活跃窗口多轮含图总图像字节预算软上限（如单次 LLM 请求内水合图片原始总字节不超过 `18 MiB`，或由 Token 估算优先触发 Rollup 归档早期图片）。
- **`netguard` 校验影响**：核查 `internal/server/ai/netguard/client.go`，`SafeRoundTripper` 仅校验请求目标 Host/IP、端口与代理策略，不缓冲或复制 HTTP Request Body，因此对大体积多模态请求**零额外内存拷贝与性能损耗**。
- **上游超时评估**：`netguard.DefaultResponseHeaderTimeout` 当前为 **`120s`**（`netguard/client.go:22`），无整请求客户端超时（`Timeout: 0` 以支持长流式输出）。对于 4 张高清截图上传至跨洋视觉模型（如 Claude/GPT/Gemini）加上视觉编码器首字思考时间（TTFT），120s 在绝大多数场景下充足；需注意在上传大请求体期间，Go `http.Transport` 的 `ResponseHeaderTimeout` 是在**请求体完全写完之后**才开始计时的，因此慢速上行带宽不会误触发 120s 首包超时。

### 5.6 与侧路能力协同

APIS 存在多个不走主推理链路的侧路 LLM 请求，必须明确其对图片的处理策略，**严禁将原始图片字节重复发送给低价值的侧路请求**：

| 侧路能力 | 代码位置 | 现有行为隐患 | 多模态适配策略 |
| :--- | :--- | :--- | :--- |
| **会话自动命名** | `internal/server/ai/title.go:399-401` | `maybeTriggerAutoTitle` 在 `strings.TrimSpace(firstUserText) == ""` 时直接 `return`，导致**纯图首轮会话永远无法自动命名**！ | 侧路命名请求**绝不发送原图**。当首轮用户消息含图时，构造纯文本摘要输入：纯图则传入 `[用户上传了 N 张排障截图]`，图文则传入 `[附 N 张图] <文本>`，并**始终结合助手首轮视觉诊断回复 `firstAssistantText` 片段**生成精准标题（如“Grafana CPU 飙升排查”）。 |
| **Rollup 滚动摘要** | `internal/server/ai/rollup.go:399-451` | `buildRollupSummarizationInput` 仅遍历 `BlockTypeText`/`ToolUse`/`ToolResult`，直接丢弃了用户发过图的事实。 | **绝不重传原图**；将归档区中的 `BlockTypeImage` 序列化为 `[用户上传图片: filename, WxH]`，结合紧随其后的 `assistant` 视觉解析文本，让摘要模型将截图中的关键事实固化进 6 段式摘要中。 |
| **手动总结（SummarizeTurn）** | `internal/server/ai/orchestrator.go` | `POST /api/v1/sessions/{id}/summarize` 总结全会话。 | 同样以文本降级方式处理历史图片（依赖助手已产出的诊断结论），避免总结请求因携带几十 MB 历史图而失败或产生高昂视觉计费。 |
| **审批等待保温（Cache Warmer）** | `internal/server/ai/orchestrator.go` | 审批等待期间复用 `warmingSnapshot` 刷新前缀缓存。 | `warmingSnapshot` 保存最后一次构建完成的脱敏请求（含活跃窗口图片的稳定序列化前缀），与现有机制天然一致；**新增带宽与内存护栏**：当 `warmingSnapshot` 预估请求体超过阈值（默认 `8 MiB`，可配置）时跳过或降频保温，防止弱网/限速 VPS 在审批等待期反复重传十几 MB Base64；审批结束后立即置空 `warmingSnapshot` 释放图片内存引用。 |

---

## 6. 前缀缓存亲和性、Token 估算与 Rollup 压缩协同

### 6.1 前缀缓存稳定性证明

参照 `docs/designs/design-session-cache-affinity.md` 与 `internal/server/ai/prefix_stability_test.go` 的核心要求：**第 N 轮之前的所有历史消息字节序列化结果在第 N+1 轮必须 100% 逐字节相同**。

本设计从五个维度保证含图会话的 KV Prefix Cache 零抖动：

1. **原样落盘与零重编码**：图片在上传时即完成校验并冻结为不可变文件，水合读取执行纯确定性标准 `base64.StdEncoding.EncodeToString`，后续每轮从磁盘读取相同字节得到完全一致的 Base64 字符串。
2. **字段值确定性**：`ImageDetail` 缺省固定为 `"auto"`；纯图默认引导文本为静态常量；降级文本占位符仅依赖不可变的 `filename`/`mime_type`/`width`/`height` 元数据。
3. **严格有序绑定**：`messages.blocks_json` 按用户提交顺序固化 `BlockTypeImage` 数组，Go 结构体序列化键序确定，不引入 `map` 随机遍历（`openai_chat.go` 涉及 `image_url` 部分使用确定性 struct 替代 `map[string]any`，确保 JSON 键序稳定！）。
4. **易变尾区严格隔离**：动态遥测 `EphemeralTail`（`[实时集群状态快照]`）始终追加在消息末尾图片块之后；Anthropic 模式下 `anthImageBlock` 支持挂载 BP3，确保动态遥测永远在缓存断点之外。
5. **`prefix_stability_test.go` 新增验证点**：
   - 在 5 套 Wire 驱动下构造多轮含图会话（第 1 轮传图 + 第 2 轮工具调用 + 第 3 轮文本追问），断言第 1 轮消息体 JSON 字节在第 2 轮与第 3 轮中完全一致；
   - 断言含图 `user` 消息叠加 `EphemeralTail` 后，`openai_chat` 不破坏图片数组，且 Anthropic BP3 精确锚定于非 `ephemeral` 块；
   - 断言中途切换非视觉模型后，多轮降级占位符前缀同样满足逐字节稳定性。

### 6.2 Token 预算保守估算模型

核查 `internal/server/ai/rollup.go:108-139`：当前 Token 估算核心函数 `EstimateUnifiedMessageTokens` 与 `EstimateHybridContextTokens` 位于 **`rollup.go`**，其循环仅统计 `BlockTypeText` / `BlockTypeThinking` / `BlockTypeToolUse` / `BlockTypeToolResult`，**完全忽略了图片块**。若不计入图片 Token，用户连续发送 4~8 张高分辨率截图将严重低估上下文占比，导致绕过 `HighWatermark`（75%）触发上游上下文溢出。

#### 保守分辨率估算公式：`EstimateImageTokens(width, height int) int`

综合各主流视觉模型的分块计费特性（OpenAI `detail: "auto"` 按 512×512 Tile 计费 `85 + 170 * tiles`；Anthropic 按 `(w * h) / 750` 约 `~1600 tokens` 封顶；Gemini 按 768×768 Tile 约 `258 tokens/tile`），采用**偏保守、与分辨率成正比且设有合理上下界**的纯确定性公式：

```go
// EstimateImageTokens 以 OpenAI/Anthropic 的高水位分块模型为参考，保守估算单张图片的输入 Token 成本。
func EstimateImageTokens(width, height int) int {
    const (
        minImageTokens = 256  // 极小图标/低分辨率截图保底值
        maxImageTokens = 2048 // 单图估算上限（主流上游在编码前均会对超大图长边缩放）
        baseTokens     = 85
        tileSize       = 512
        tokensPerTile  = 170
    )
    if width <= 0 || height <= 0 {
        return 1024 // 兜底保守值
    }
    // 模拟主流上游预处理：先按长边上限 2048 等比缩放，再将短边缩放至 <= 768
    w, h := float64(width), float64(height)
    if maxSide := math.Max(w, h); maxSide > 2048 {
        scale := 2048.0 / maxSide
        w *= scale
        h *= scale
    }
    if minSide := math.Min(w, h); minSide > 768 {
        scale := 768.0 / minSide
        w *= scale
        h *= scale
    }
    tilesX := int(math.Ceil(w / tileSize))
    tilesY := int(math.Ceil(h / tileSize))
    est := baseTokens + tilesX*tilesY*tokensPerTile
    if est < minImageTokens {
        return minImageTokens
    }
    if est > maxImageTokens {
        return maxImageTokens
    }
    return est
}
```

典型截图估算参考：

| 常见运维截图分辨率 | 估算 Token 数 | 说明 |
| :--- | :--- | :--- |
| `400 × 300`（小报错弹窗） | `256` | 命中保底值 |
| `1280 × 720`（720P 终端） | `1105` | 3×2 tiles，贴近 OpenAI/Anthropic 实际计费 |
| `1920 × 1080`（1080P 监控面板） | `1105` | 缩至 1365×768 → 3×2 tiles |
| `2560 × 1440` / `3840 × 2160`（2K/4K 屏） | `1105 ~ 1445` | 经标准等比折算，防止低估也不过度虚高 |
| 超长纵向滚屏终端截图（如 `1080 × 4000`） | `1445 ~ 2048` | 按 Tile 增长并封顶于 2048 |

- **混合预算联动**：在 `EstimateHybridContextTokens` 中，当最近一次上游 API 尚未返回含本轮新图的 `PromptTokens`（例如刚发图的首个 Step）时，估算增量天然包含 `EstimateImageTokens`，从而准确驱动前端 `ContextBudget` 进度条与自动 Rollup 触发。

### 6.3 Rollup 归档卸荷机制

核查 `internal/server/ai/rollup.go` 的非破坏性 Checkpoint 机制：
- Rollup 永远**不删除** `messages` 表记录与磁盘附件，仅推进 `sessions.rollup_anchor_message_id` 并将锚点之前的历史归档为 6 段式结构化文本摘要（`rollup_summary_text`）。
- **视觉上下文卸荷流程**：
  1. **归档前（活跃窗口内）**：图片保留在活跃窗口内随上下文发送，并受益于 KV Prefix Cache；若用户紧接着追问“截图右上角那个数字是多少”，模型仍可直接看到原图细节。
  2. **触发 Rollup 时**：`buildRollupSummarizationInput` 将待归档区域内的 `BlockTypeImage` 渲染为 `[用户上传图片: <filename>, <W>x<H>]`，**绝不把旧图再次上传给 Rollup 摘要请求**。由于紧跟在该图之后的 `assistant` 诊断回复已经把图中报错栈、关键时间点、异常指标写成了文本，摘要模型可直接将这些事实沉淀到 `rollup_summary_text` 的「已确认事实与根因」章节中。
  3. **归档后（锚点推进）**：`buildPromptMessages` 仅切片 `rollup_anchor_message_id` 之后的消息并调用 `hydrateActiveImages`，**归档区的所有历史图片自动卸荷**，不再消耗任何磁盘 IO、网络带宽与视觉 Token 计费；同时前端工作台聊天流中依然能完整展示与灯箱预览这些历史截图！
- **图片数量/字节辅助触发阈值与防死循环护栏**：除默认 Token 75% `HighWatermark` 外，为防止大上下文窗口模型（如 1M 上下文的 Gemini）累积几十张旧图导致单次请求 Body 超过上游 20MB 限制，在 `ShouldTriggerRollup` 中增加一项硬护栏：当活跃窗口内未归档图片原始总字节 > `16 MiB` 或张数 > `12` 张时可主动触发 Rollup 卸荷早期图片；**但必须同时满足防死循环硬前提——待归档区间（`rollup_anchor_message_id` 之后至 `KeepRecentTurns` 保留尾区之前）内至少包含 1 张图片**。若当前活跃图片全部位于受保护的最近尾区内，则禁止由图片阈值触发 Rollup，防止每轮无效重跑摘要却无法卸荷任何图片。

---

## 7. 安全模型与零信任红队威胁分析

### 7.1 威胁矩阵总览

| 威胁类别 | 攻击向量 / 场景 | 防御设计落点 | 对应回归验证 |
| :--- | :--- | :--- | :--- |
| **存储型 XSS / MIME 混淆与动图绕过** | 上传 `.svg`（内嵌 `<script>`）、HTML/XML 伪装为 `image/png`，或上传动态多帧 WebP（`VP8X` Animation）绕过动图限制；诱导管理员直接打开附件 URL | 严格禁用 SVG/HTML/XML/GIF；服务端忽略客户端 `Content-Type`，强制魔数 + `image.DecodeConfig` 白名单校验 + 解析 `VP8X` 标志位拦截动态 WebP；下载强制 `nosniff` + `CSP: default-src 'none'; sandbox` | `TestSecurity_AttachmentRejectsSVGAndHTMLSpoof`、`TestSecurity_AttachmentRejectsAnimatedWebP`、`TestSecurity_AttachmentDownloadSecurityHeaders` |
| **解压炸弹（Image Bomb）** | 上传 50KB 构造的 PNG/WebP，文件头宣称 `50000 × 50000`（解码需 10GB RAM）引发 OOM | 先用 `image.DecodeConfig` 仅读文件头（消耗 < 4KB 内存），强制校验 `1 <= width, height <= 8192` 且 `width * height <= 33,554,432`（33MP），超限立即拒绝 | `TestSecurity_AttachmentRejectsDecompressionBomb` |
| **请求体与磁盘 DoS** | 伪造超大 Content-Length、分块上传 GB 级流、无限创建草稿填满宿主机磁盘 | `http.MaxBytesReader` + `io.LimitReader(maxBytes+1)` 硬限流；单消息 4 张 / 单会话 50 张 / 全局 1 GiB 配额；草稿 24h 自动 GC | `TestSecurity_AttachmentEnforcesSizeAndQuotaLimits` |
| **路径穿越（Path Traversal）** | 文件名含 `../../etc/passwd`、空字节 `\x00`、Windows 反斜杠 `..\`，或畸形 `session_id`/`attachmentId` | 落盘路径完全忽略原始文件名，采用纯服务端 `att_<32hex>.<ext>` + 根目录 `filepath.Rel` 边界断言；`original_filename` 剔除路径分隔符与控制字符 | `TestSecurity_AttachmentPathTraversalBlocked` |
| **跨会话越权（IDOR）与未鉴权访问** | 猜测/截获其他会话的 `attachment_id` 尝试下载、删除或绑定到自己会话；利用非 `/api/v1/` 路由绕过鉴权 | 所有端点挂载 `/api/v1/` 受 `AuthMiddleware` 保护；下载/删除/绑定均强制 SQL 级 `AND session_id = ?` 校验；越权统一返回 `404` 不泄露存在性 | `TestSecurity_AttachmentCrossSessionIDORBlocked`、`TestSecurity_AttachmentAuthRequired` |
| **重复绑定 / 篡改历史** | 将已绑定到消息 A 的附件重复绑定到消息 B，或在发出后调用 `DELETE` 破坏历史审计 | 绑定 SQL 带 `AND message_id IS NULL` 原子校验；`DELETE` 对已绑定附件返回 `409 Conflict` | `TestSecurity_AttachmentImmutableOnceBound` |
| **截图含敏感凭据外发** | 终端截图中暴露 AWS Key、数据库密码、Bearer Token，发送给第三方云端 LLM | 明确 `sanitize.go` 仅对文本生效；前端上传区展示隐私提醒；支持私有本地部署 Ollama 视觉模型 | UI 提示文案核验 |

### 7.2 文件类型欺骗与格式校验详情

1. **允许的 MIME 白名单（第一期定稿）**：
   - `image/png`（`.png`）
   - `image/jpeg`（`.jpg`）
   - `image/webp`（`.webp`，**仅允许静态单帧 WebP，明确拒绝动态多帧 WebP**）
   - **关于 GIF 与动态 WebP**：动态多帧 GIF/WebP 在多数视觉 LLM 上仅截取首帧或直接报错，且运维排查无刚需。第一期彻底排除 GIF，并同步拒绝动态多帧 WebP。
   - **绝对黑名单**：严禁 `image/svg+xml`、`text/html`、`application/xml`、`image/gif`、`image/x-icon`、`image/bmp`、`image/tiff`。
2. **三步无信任校验流水线**（`internal/server/attachments/validate.go`）：
   - **Step 1 — 体积硬截断**：从 multipart part 通过 `io.LimitReader(part, maxBytes+1)` 读取，若超出 `maxBytes` 立即返回 `413`。
   - **Step 2 — 文件头魔数嗅探**：调用 Go 标准库 `http.DetectContentType(head512)`（标准库原生精确识别 PNG、JPEG、WebP `RIFF....WEBP` 魔数），非白名单直接返回 `400 unsupported_media_type`。
   - **Step 3 — 真实图像头解析（`DecodeConfig`）与动态 WebP 拦截**：
     - PNG / JPEG 使用 Go 标准库 `image/png`、`image/jpeg` 的 `image.DecodeConfig`；
     - **WebP 解析（定稿方案）**：在 `go.mod` 引入官方纯 Go 无 CGO 库 `golang.org/x/image`（仅在 `internal/server/attachments` 导入 `golang.org/x/image/webp`，并通过 `go list -deps ./cmd/agent` 断言 `cmd/agent` 零引入），通过 `image.DecodeConfig` 统一校验 VP8 / VP8L / VP8X 格式与宽高；
     - **动态多帧 WebP（`VP8X` Animation）拦截**：对于 WebP 输入，额外检查 RIFF 容器头部：当 bytes `[0:4] == "RIFF"`、`[8:12] == "WEBP"` 且首个 chunk FourCC `[12:16] == "VP8X"`（且 chunk 长度 `>= 10`）时，检查扩展标志字节 `head[20]` 的 Animation 位（`head[20] & 0x02 != 0`）；若置位则判定为动态多帧 WebP，直接拒绝并返回 `400 unsupported_media_type`；
     - 校验 `DecodeConfig` 返回的 format 与魔数 MIME 一致（防多态文件/Polyglot 混装），且 `1 <= width, height <= 8192` 且 `width * height <= 33,554,432`（33MP）。
   - **是否需要服务端强制全量重编码（Re-encode）剥离 EXIF/隐写？**
     - 对运维个人排障工具而言，全量解码重编码会带来两个副作用：① 服务端必须承受解码后的像素数组内存压力（如 4K PNG 占 ~33MB RAM）；② 重编码可能破坏截图原本的无损锐度或增大文件体积。
     - 因此推荐：**服务端以魔数 + `DecodeConfig` + 安全下载头（`nosniff` + `CSP: sandbox`）为核心防线，不强制无条件重编码**；而在前端对超大图执行 Canvas 缩放时，Canvas `toBlob` 导出会自然剥离 EXIF 元数据（GPS/相机信息）。

### 7.3 运维终端小字体截图的清晰度与缩放权衡

运维截图与日常社交照片存在本质差异：**终端报错栈、日志行号、Grafana 坐标轴刻度均由 10px~14px 等宽细笔画文字构成**。如果像社交软件那样无脑使用 `JPEG quality=0.75` 压缩，等宽文字边缘会出现严重的块状振铃伪影（Ringing Artifacts），导致 LLM 把 `0`/`O`、`1`/`l`/`I`、IP 地址数字和报错行号识别错乱！

因此本设计制定**「保清晰度优先、阈值触发」的缩放策略**：

1. **未超阈值原图直传**：当用户上传的图片满足 `size <= 3.5 MiB`（留出 Anthropic 5MB Base64 安全余量）**且** `max(width, height) <= 2048px` 时，**保持原始像素与无损格式原样上传**，终端小字 100% 锐利无损。
2. **超阈值时温和等比缩放与确定性转码循环（触发条件：`size > 3.5 MiB || max(width, height) > 2048`）**：
   - **长边缩放**：若 `max(width, height) > 2048px`（例如 4K Retina 屏全屏截图 `3840 × 2160`），先按长边等比缩放到 `2048px`（主流视觉模型内部本就会将超 2048px 的图下采样，提前缩放既不损失模型实际有效分辨力，又大幅节省带宽与上传耗时）；若原图为 PNG 且缩放后 `<= 3.5 MiB`，优先直接输出 **PNG**（保文本锐度）。
   - **未超 2048px 但体积超 `3.5 MiB`（如高噪点/透明复杂 PNG）或缩放 PNG 后仍超 `3.5 MiB` 的确定性转码循环**：
     1. 先尝试 `canvas.toBlob('image/webp', 0.90)`，并**必须校验 `blob.type === 'image/webp'`**（防止部分老旧或特殊浏览器不支持 WebP 编码时静默回退为更大体积的 `image/png`）；若校验通过且 `blob.size <= 3.5 MiB`，采用该结果；
     2. 否则尝试 `canvas.toBlob('image/jpeg', 0.90)`（Canvas 预填不透明底色防透明 PNG 变黑）；若 `<= 3.5 MiB`，采用该结果；
     3. 若仍超 `3.5 MiB`，按确定性阶梯执行 `quality = 0.85`（优先支持 WebP 则 WebP，否则 JPEG）或在长边 `1600px` / `1280px` 适度缩边重试，直至 `<= 3.5 MiB` 或达到最大尝试次数后给出明确超限提示。
   - **兜底保护**：服务端始终作为最终强校验边界（无论客户端是否压缩，服务端严格执行 5 MiB 与 8192px/33MP 上限校验，拒绝任何绕过前端的恶意大包）。

### 7.4 敏感信息防泄漏与 `sanitize.go` 边界

核查 `internal/server/ai/sanitize.go`：该模块通过正则与模式匹配对命令输出文本中的密码、私钥、Token、JWT 等执行脱敏。但**文本脱敏管线无法识别与擦除图像像素中的明文凭据**（如终端截图中未遮挡的 `AKIA...`、`Authorization: Bearer ...`、数据库密码或内网公网 IP）。

- **工程与交互对策**：
  1. 在 `ChatComposer` 首次上传图片或待发预览条旁展示简明常驻提示（可折叠或轻量副文案）：*“截图将以原图发送给当前所选模型，文本脱敏不作用于图片像素，请勿上传含明文密钥或密码的截屏。”*
  2. 当会话当前模型为云端第三方 Provider 且图片中包含终端截屏时，该提示清晰提醒用户注意数据出境边界；高敏感环境推荐使用本地 Ollama 视觉模型（如 `qwen2.5vl` / `gemma3`）。
  3. 服务端日志（`slog`）严禁打印图片 Base64 数据或原始二进制，仅允许记录 `attachment_id`、`mime_type`、`size_bytes`、`width`、`height`。

---

## 8. 前端工作台与设置页 UX 设计

遵循 `.agents/rules/web-frontend.md` 与 `AGENTS.md` 硬约束：React 18 + TypeScript + Vite + Tailwind CSS + shadcn/ui，**浅色与深色模式同等维护**，**移动端（`< 768px`）交互与操作按钮高度 `>= 44px`**。

### 8.1 API 客户端扩展（`web/src/lib/api.ts`）

核查 `web/src/lib/api.ts:89-120`：现有 `request<T>` 在 `body !== undefined` 时硬编码设置 `headers.set("Content-Type", "application/json")` 并执行 `JSON.stringify(body)`。

- **改造点**：
  - 在 `request<T>` 中识别 `body instanceof FormData`：若是 `FormData`，直接透传 `body` 且**绝不手动设置 `Content-Type`**（让浏览器自动生成含 `boundary` 的 `multipart/form-data` Header），同时完整保留 `credentials: "include"`、`Authorization`（若存在）与 `401` 自动登出逻辑。
  - 新增类型与方法：
    - `MessageAttachment` 接口（对齐 `MessageAttachmentDTO`）
    - `uploadSessionAttachment(sessionId: string, file: File, signal?: AbortSignal): Promise<MessageAttachment>`
    - `deleteSessionAttachment(sessionId: string, attachmentId: string): Promise<{ ok: boolean; id: string }>`
    - `postSessionMessage(sessionId: string, content: string, opts?: { maxSteps?: number; attachmentIds?: string[] })`
  - `SessionMessage` 接口新增可选字段 `attachments?: MessageAttachment[]`。

### 8.2 输入区交互设计（`ChatComposer.tsx` & `useWorkbenchController.ts`）

核查 `web/src/pages/workbench/components/ChatComposer.tsx`（当前仅 83 行，结构简洁清晰）：

#### 1. 三种无缝输入入口与空白态自动建会话
- **剪贴板粘贴（`Ctrl+V` / `Cmd+V`）**：监听 `textarea` 的 `onPaste`，遍历 `e.clipboardData.items` 提取 `image/*` 条目转为 `File` 对象；若同时包含文字与图片，仅拦截图片条目上传，保留纯文本正常粘贴体验。
- **拖拽上传**：在 Composer 容器监听 `onDragEnter` / `onDragOver` / `onDragLeave` / `onDrop`，拖拽图片悬停时展示半透明虚线边框覆盖层（支持深浅色语义色，`释放以添加排障截图`）。
- **按钮选图**：在输入框工具栏左侧新增图片图标按钮（`accept="image/png,image/jpeg,image/webp"`，`multiple`），桌面端紧凑、移动端 `< 768px` 保证点击区域 `>= 44px × 44px`。
- **空工作台（尚无 `session_id`）直接粘贴/拖拽/选图的连贯 UX**：当用户处于新建会话空白态、尚未落库生成 `session_id` 时，粘贴/拖拽/选图将自动以当前选中节点列表与模型 Provider 先调用 `POST /api/v1/sessions` 创建会话获取 `session_id`（复用单一 in-flight Promise 防止连续多图粘贴并发建出多个空会话），再立即发起 `POST /api/v1/sessions/{id}/attachments` 上传，保持“打开页面直接 Ctrl+V 排障”的零阻断体验。
- **客户端 Canvas 预缩放**：在 `Preparing` 阶段对满足 `size > 3.5 MiB || max(w, h) > 2048` 的图片执行第 7.3 节定义的确定性转码循环，并强制校验 `canvas.toBlob('image/webp', ...)` 返回的 `blob.type === 'image/webp'` 防止静默回退 PNG。

#### 2. 待发缩略图队列状态机

在 `useWorkbenchController.ts` 中维护按 `sessionId` 隔离的草稿队列 `DraftAttachment[]`（切换会话时自动隔离或保留各会话草稿，且在卸载/删除时释放 `URL.createObjectURL` 防止内存泄漏）：

```mermaid
stateDiagram-v2
    [*] --> Preparing: 粘贴/拖拽/选图
    Preparing --> Uploading: 客户端预检通过 (含可选超限缩放)
    Preparing --> Error: 格式不合法或单图超限
    Uploading --> Ready: POST /attachments 返回 201 (获得 attachment_id)
    Uploading --> Error: 网络异常或服务端拒绝
    Error --> Uploading: 用户点击重试
    Ready --> [*]: 点击移除 (调用 DELETE 草稿接口)
    Uploading --> [*]: 点击取消 (AbortController)
    Error --> [*]: 点击移除
    Ready --> Bound: 发送消息成功 (清空草稿队列)
    Bound --> [*]
```

- **发送按钮启用条件**：由当前的 `!text.trim()` 放宽为：
  `(!text.trim() && readyAttachments.length === 0) || hasUploading || hasFailed || isSending`
  （允许**纯图发送**；存在上传中或失败未处理的附件时阻止误发并高亮提示）。
- **数量上限提示**：当队列数量达到 `4` 张（单消息上限）时，新增粘贴/选图给出 Toast 提示，避免静默丢图。

#### 3. 不支持视觉时的明确状态反馈
- 从当前会话对应的 `LLMProvider` 读取 `supports_vision`：
  - 为 `false` 时：选图按钮呈禁用态，Hover/点击显示 Tooltip（“当前模型不支持视觉输入，可切换模型或在设置页手动开启”）；若用户仍尝试 `Ctrl+V` 贴图或拖拽图片，弹出非破坏性 Inline Alert / Toast 解释原因，不吞掉已输入的文字。

### 8.3 消息流展示、防布局抖动（CLS）与 Lightbox 灯箱（`ChatStream.tsx`）

核查 `web/src/pages/workbench/components/ChatStream.tsx` 与 `web/src/pages/workbench/useWorkbenchScrollNavigation.ts`：
- `useWorkbenchScrollNavigation.ts:70-81, 493-562` 依赖 DOM `getBoundingClientRect()` 与 `ResizeObserver` 追踪每一轮 `turnId` 在滚动容器中的精确位置，以驱动右侧多轮时间线（`ConversationTimeline`）的 ScrollSpy 高亮与点击定位。
- **关键工程风险**：若聊天流中的 `<img>` 未提前占位固定尺寸，在切换会话或回滚历史时，图片异步解码撑开高度会引发剧烈布局抖动（CLS），导致滚动条跳动、ScrollSpy 高亮错乱。

#### 防 CLS 骨架占位策略

利用服务端在 `MessageResponse.attachments` 中返回的精确 `width` 与 `height`：
1. **单图布局与乐观预览防闪烁**：根据原始宽高比计算钳制后的确定展示框尺寸（例如最大宽度 `min(100%, 360px)`，最大高度 `280px`，最小宽/高 `80px`，按 `aspect-ratio: width / height` 显式锁定容器高度），图片解码前显示柔和的脉冲骨架背景，加载完成后平滑淡入（`opacity` transition），**容器几何高度前后 0px 偏差（CLS = 0）**。对于用户**刚发送**的消息，前端可将草稿队列中已有的本地 `blob:` 预览 URL 临时挂接为对应 `attachment_id` 的预览回退，待远端 `/api/v1/sessions/{id}/attachments/{attachmentId}` 加载完成后无缝切换并释放 `blob:` URL，消除发送瞬间的骨架闪烁。
2. **多图布局（2~4 张）**：
   - 2 张：2 列等宽定比卡片（如 `aspect-[4/3]`，`object-cover`）；
   - 3~4 张：2×2 紧凑网格（移动端与桌面端均稳定，最大整体宽度 `380px`）；
   - 每张卡片左上/右下角可选展示极简角标（如分辨率或格式），悬停显示放大图标。
3. **破图降级占位**：当图片加载触发 `onError`（例如外部误删文件或离线状态）时，保持原有骨架尺寸不坍塌，切换为清晰的破图提示卡片（`图片无法加载` + 文件名 + 重试按钮）。

#### Lightbox 原图预览灯箱

新建轻量独立组件 `web/src/pages/workbench/components/ImageLightbox.tsx`（使用 Portal 渲染，遵循 shadcn/ui Dialog 无障碍规范）：
- **功能**：
  - 点击消息流中的任意图片或草稿队列中的缩略图即可打开高清原图预览；
  - 支持缩放切换（`适应屏幕` / `100% 原尺寸` / 点击放大镜或滚轮缩放，专为看清运维终端小字优化！），且在 **`100% 原尺寸` 放大状态下支持鼠标拖拽平移与双轴滚屏浏览**，方便查看宽屏终端日志与长监控曲线；
  - 当该消息包含多张图片时，支持左右箭头按钮及键盘 `ArrowLeft` / `ArrowRight` 切换，底部显示页码（`2 / 4`）与文件名、分辨率、体积信息；
  - 支持点击遮罩或按 `Esc` 关闭，并提供「在新标签打开 / 下载原图」按钮；
  - **深浅色主题同等适配**与移动端手势/大尺寸关闭按钮（`>= 44px`）。

### 8.4 右侧多轮时间线联动（`chatNavigation.ts` & `ConversationTimeline.tsx`）

核查 `web/src/pages/workbench/chatNavigation.ts:74-116`：当前 `normalizeTurnSummary` 与 `normalizeTurnTooltipText` 在用户消息无正文时固定返回 `"（空白提问）"`。

改造后向其传入 `attachmentsCount`（由 `msg.attachments?.length ?? 0` 提取）：

| 用户消息构成 | 时间线目录摘要（`summary`） | 悬停 Tooltip（`tooltipText`） |
| :--- | :--- | :--- |
| 纯文本 | 保持现有逻辑不变 | 保持现有逻辑不变 |
| 仅 1 张图片无文字 | `[图片]`（若有文件名且简短，可显示 `[图片] grafana.png` 或统一 `[图片]`） | `[图片] grafana-cpu-spike.png (1920×1080)` |
| 仅 N 张图片无文字（N ≥ 2） | `[图片 ×N]` | `[图片 ×N] grafana.png 等 N 张截图` |
| 1 张图片 + 文字 | `[图片] 帮我看下这个报错` | `[图片] 帮我看下这个报错` |
| N 张图片 + 文字（N ≥ 2） | `[图片 ×N] 帮我看下这个报错` | `[图片 ×N] 帮我看下这个报错` |

同时在 `ConversationTimeline.tsx` 中可为含图轮次展示一个极简微缩图片图标标识，帮助用户在长排障会话中一眼定位“发了监控截图的那一轮”。

### 8.5 设置页与模型切换器（`LLMProviderModal.tsx` & `WorkbenchTopBar.tsx`）

1. **`LLMProviderModal.tsx`（模型配置弹窗）**：
   - 核查 `web/src/pages/settings/LLMProviderModal.tsx`、`providerMeta.ts`、`settingsApi.ts`：
   - 在模型输入框与高级选项区域（与 `thinking_budget` / `reasoning_effort` 同级）新增 **「视觉输入能力（Vision）」** 三态选择器（Segmented Control 或 Select）：
     - **`自动识别`（默认，`supports_vision: null`）**：右侧以轻量徽章实时提示当前识别结果（例如：`当前模型自动识别：支持视觉` / `当前模型自动识别：纯文本`）；
     - **`强制开启`（`supports_vision: true`）**：适用于通过 `openai_compatible` / `ollama` 接入的自定义视觉模型名；
     - **`强制关闭`（`supports_vision: false`）**：适用于用户希望明确禁止某代理通道上传图片的场景。
   - 在预设推荐模型下拉列表中，为 `supports_vision === true` 的模型增加小巧的 `Vision` 图标标识。
2. **`WorkbenchTopBar.tsx`（顶部模型切换器）**：
   - 下拉列表为支持视觉的 Provider 展示细微视觉图标，便于用户选择。
   - 当会话历史上**已有图片消息**且用户将模型切换为一个 `supports_vision === false` 的纯文本模型时，切换成功后弹出一条非阻塞 Toast 提示：*“已切换为纯文本模型，历史截图将自动降级为文本占位，后续暂不可继续上传新图片。”*

---

## 9. 分阶段实施路线图与测试验收矩阵

### 9.1 分阶段实施路线图（Phase 1 ~ Phase 4）

采用纵向解耦、每阶段独立可编译可测试可合入的渐进交付方式：

```mermaid
flowchart LR
    P1["Phase 1: 存储底座与安全附件 API"] --> P2["Phase 2: 视觉能力与 5套 Wire 适配"]
    P2 --> P3["Phase 3: 编排层水合/缓存/Rollup/侧路"]
    P3 --> P4["Phase 4: 前端工作台、灯箱与设置页 UX"]
```

| 阶段 | 核心交付目标 | 涉及主要文件清单 | 依赖与独立合入边界 |
| :--- | :--- | :--- | :--- |
| **Phase 1：存储底座与安全附件 API** | Migration v6、本地附件存储与魔数/像素炸弹校验、上传/下载/删除 HTTP API、会话删除级联清理与后台 GC、配置环境变量 | `internal/server/store/migrations.go`, `models.go`, `repository.go`, `sqlite_repos.go`<br>`internal/server/attachments/`（新建 `store.go`, `validate.go`, `gc.go` 及单测）<br>`internal/server/api/attachments.go`（新建）, `server.go`, `sessions.go`<br>`cmd/server/main.go`, `.env.example`, `DEPLOY.md`<br>`cmd/server/security_regression_test.go` | **无上游前置依赖**；独立合入后后端即具备完整安全的附件托管与 GC 能力，现有纯文本流程 100% 无感。 |
| **Phase 2：视觉能力元数据与 5 套 Wire 协议适配** | `supports_vision` 自动识别与手动覆盖配置、`wire.BlockTypeImage` 定义、`wire/transform.go` 非视觉降级、5 套 Wire 驱动多模态序列化与 `openai_chat` `EphemeralTail` 修复、`wire/errors.go` 细化 | `internal/server/ai/providers/models.go`, `presets.go`, `factory.go`<br>`internal/server/api/settings.go`<br>`internal/server/ai/wire/types.go`, `transform.go`, `openai_chat.go`, `openai_responses.go`, `anthropic_messages.go`, `gemini_generate.go`, `ollama_chat.go`, `errors.go` 及对应 `*_test.go` | **无硬依赖 Phase 1**（可与 Phase 1 并行推进）；独立合入后 5 套协议驱动和设置 API 均通过全量协议单测。 |
| **Phase 3：编排层水合、缓存、Rollup 与侧路协同** | `handlePostSessionMessage` 同步原子绑定与视觉拦截、`orchestrator.go` 按需水合、`rollup.go` 图片 Token 估算与归档卸荷、`title.go` 纯图自动命名、`prefix_stability_test.go` 多模态回归 | `internal/server/api/sessions.go`<br>`internal/server/ai/types.go`, `orchestrator.go`, `rollup.go`, `title.go`, `context.go`<br>`internal/server/ai/prefix_stability_test.go` 及编排集成测试 | 依赖 Phase 1 + Phase 2；合入后后端完整多模态排障链路全通（可用 `curl` / 集成测试端到端验证）。 |
| **Phase 4：前端工作台、灯箱、时间线与设置页 UX** | `api.ts` FormData 支持、`ChatComposer` 粘贴/拖拽/选图/队列与客户端可选缩放、`ChatStream` 防 CLS 网格与 `ImageLightbox` 灯箱、`chatNavigation` 时间线兜底、`LLMProviderModal` 与 `WorkbenchTopBar` 视觉配置与提示 | `web/src/lib/api.ts`<br>`web/src/pages/workbench/types.ts`, `useWorkbenchController.ts`, `chatNavigation.ts`<br>`web/src/pages/workbench/components/ChatComposer.tsx`, `ChatStream.tsx`, `ImageLightbox.tsx`（新建）, `ConversationTimeline.tsx`, `WorkbenchTopBar.tsx`<br>`web/src/pages/settings/LLMProviderModal.tsx`, `providerMeta.ts`, `settingsApi.ts` | 依赖 Phase 1~3 API 契约；合入后交付面向用户的完整视觉排障体验，并完成双主题与移动端浏览器验收。 |

### 9.2 完整测试验收矩阵

#### 1. 单元测试（Go + TypeScript）

| 模块 | 核心测试断言 |
| :--- | :--- |
| `internal/server/attachments/*_test.go` | PNG/JPEG/WebP 合法解析与宽高提取；文件头欺骗拒绝；`8193px` 与 `34MP` 像素炸弹零大内存分配即拦截；原子落盘无残留 `.tmp`；GC 准确清理超期草稿且绝不误删已绑定或未超期附件；孤儿目录对账回收。 |
| `internal/server/store/*_test.go` | Migration v6 从空库与 v5 旧库平滑升级；`CreateMessageWithAttachments` 事务原子性（含部分 ID 失效/跨会话/已绑定时整笔回滚）；删除会话触发 `ON DELETE CASCADE`。 |
| `internal/server/ai/providers/*_test.go` | `ResolveSupportsVision` 对全部内置 Provider/模型家族的识别准确性；`SupportsVisionOverride` 覆盖优先级；旧版 `extra_config_json`（无该字段）反序列化兼容。 |
| `internal/server/ai/wire/*_test.go` | 5 套 Wire 驱动各自生成精确 JSON（含 `data:` 前缀有无、`openai_chat` 纯文本保持 `string`、含图升格数组且 `EphemeralTail` 正确追加、Anthropic `anthImageBlock` 挂靠 BP3、`ollama` `images` 数组）；`TransformMessages` 在 `SupportsVision=false` 时确定性降级；`findLastNonEmptyUserIdx` 正确识别纯图消息；`BlockTypeImage` 序列化 JSON 时 `ImageData`/`ImageBase64` 永不输出。 |
| `internal/server/ai/rollup_test.go` & `title_test.go` | `EstimateImageTokens` 多分辨率单调合理性及集成进 `EstimateUnifiedMessageTokens`；Rollup 归档后旧图不再发往摘要与后续推理；纯图首轮触发 `maybeTriggerAutoTitle` 生成合理标题且不传原图字节。 |
| `web/src/**/__tests__/*` | `chatNavigation.ts` 纯图/多图/图文摘要与 Tooltip 生成；`ChatComposer` 纯图提交、上传失败阻止提交、非视觉模型禁用态；`LLMProviderModal` 视觉三态表单序列化。 |

#### 2. 前缀缓存稳定性回归（`internal/server/ai/prefix_stability_test.go`）

- `TestPrefixStability_MultimodalHistoryByteIdentical_AllWires`：覆盖 5 套 Wire 驱动，连续 3 轮（第 1 轮传图，第 2 轮工具调用，第 3 轮文本追问），逐字节比对历史消息序列化前缀一致。
- `TestPrefixStability_MultimodalWithEphemeralTail_OpenAIAndAnthropic`：验证 `EphemeralTail` 变化时，含图历史前缀字节完全不变且 Anthropic BP3 锚定在图片块而非 `ephemeral`。
- `TestPrefixStability_MidSessionSwitchToTextOnlyModel`：验证中途切纯文本模型后，历史降级占位符在多轮内保持字节稳定。

#### 3. 零信任安全红队回归（`cmd/server/security_regression_test.go`）

按仓库现有红队测试风格新增以下用例（并在回归时确保 `CGO_ENABLED=0` 静态交叉编译验证 `agent-cross-build` 持续绿灯）：

1. `TestSecurity_AttachmentAuthRequired`：未携带 Cookie/Bearer 访问附件上传、下载、删除全部返回 `401`（验证未误挂至公开路径）。
2. `TestSecurity_AttachmentRejectsSVGAndHTMLSpoof`：上传合法 XML/SVG（含 `<script>alert(1)</script>`）、HTML 文件并伪造 `Content-Type: image/png` 与 `.png` 后缀，均被返回 `400 unsupported_media_type` 且磁盘零落盘。
3. `TestSecurity_AttachmentRejectsAnimatedWebP`：上传包含 `VP8X` Animation 标志位（`flags & 0x02 != 0`）的动态多帧 WebP，返回 `400 unsupported_media_type` 且磁盘零落盘。
4. `TestSecurity_AttachmentRejectsDecompressionBomb`：构造极小体积（< 10KB）但 IHDR 宣称 `50000 × 50000` 的恶意 PNG，验证在 < 50ms 内返回 `400 image_dimensions_exceeded`，无内存尖峰。
5. `TestSecurity_AttachmentEnforcesSizeAndQuotaLimits`：上传超过 `maxBytes` 的流被 `MaxBytesReader` 拦截返回 `413`；超单消息 4 张返回 `400`；超单会话配额或全局配额被精准拒绝。
6. `TestSecurity_AttachmentPathTraversalBlocked`：文件名包含 `../../.master.key`、`..\apis.db`、空字节，以及恶意路径参数 `../`，均被拦截或无害化，磁盘文件严格位于 `<attachments_dir>/<session_id>/` 内。
7. `TestSecurity_AttachmentCrossSessionIDORBlocked`：在会话 A 上传附件 `attA`，使用会话 B 路径尝试 `GET` / `DELETE` / `POST /messages` 绑定 `attA`，全部失败（`404`），无法窃取或引用。
8. `TestSecurity_AttachmentImmutableOnceBound`：附件绑定到消息后，再次绑定到新消息返回 `409`，调用 `DELETE` 返回 `409`。
9. `TestSecurity_AttachmentDownloadSecurityHeaders`：下载合法图片响应必须同时包含 `X-Content-Type-Options: nosniff`、`Content-Security-Policy: default-src 'none'; sandbox`、`Cache-Control: private, max-age=31536000, immutable` 与 `ETag`，且重复请求携带 `If-None-Match` 返回 `304`。
10. `TestSecurity_AttachmentVisionGateEnforcedOnAPI`：对配置了纯文本模型的会话直调上传和带图发消息接口，直接返回 `400 vision_not_supported`（Phase 2/3 接入 `ResolveSupportsVision` 后补齐）。

#### 4. 本地浏览器端到端验收清单（Desktop + Mobile + 双主题）

1. **端到端排障闭环**：使用支持视觉的测试模型（或 Mock Wire Server），在工作台 `Ctrl+V` 粘贴终端报错截图 + 拖拽监控曲线图 → 缩略图实时展示 → 发送后模型准确识别并触发 L1 只读命令 → 页面刷新后历史图片正常回显且命中 `304`/浏览器缓存。
2. **纯图发送与时间线联动**：仅粘贴 1 张图不输入文字发送 → 发送成功、右侧多轮时间线显示 `[图片]`、会话自动命名正常触发；再发 2 张图+简短文字 → 时间线显示 `[图片 ×2] ...`。
3. **ScrollSpy 与零 CLS 验收**：在包含多轮高清大图的会话中清空浏览器图片缓存（模拟慢网速），滚动并点击右侧时间线快速跳转各轮次，确认图片加载前后消息位置无跳动、ScrollSpy 高亮准确。
4. **Lightbox 灯箱与深浅色主题**：在浅色模式、深色模式下分别验收灯箱缩放、左右键切换、`Esc` 关闭及草稿队列失败重试样式。
5. **移动端视口（`375 × 812`）**：确认选图按钮、待发图删除热区、灯箱关闭按钮及命令审批按钮高度均 `>= 44px`，无横向页面溢出。
6. **中途切纯文本模型降级**：在已发图的会话中切为纯文本模型，输入框禁用选图并显示提示，继续发送纯文本追问可正常收到回复且无上游报错。

---

## 10. 评审拍板决策记录（Resolved Decisions）

以下 6 项原 Open Questions 已于架构评审全部拍板采纳 **方案 A** 并固化为正式实现规范：

| 编号 | 议题 | 最终拍板结论 | 关键约束补充 |
| :--- | :--- | :--- | :--- |
| **OQ-1** | 超限图片缩放位置 | **已拍板（方案 A）**：前端 Canvas 阈值预缩放 + 后端硬校验拒绝 | 触发阈值 `size > 3.5 MiB \|\| max(w, h) > 2048`；`toBlob('image/webp')` 必须校验 `blob.type === 'image/webp'` 防止静默回退 PNG。 |
| **OQ-2** | 体积、张数与磁盘配额默认档 | **已拍板（方案 A）**：单图服务端硬上限 `5 MiB`（前端软目标 `3.5 MiB`）、单消息最多 `4` 张、单会话最多 `50` 张、全局默认 `1 GiB` | 全部通过环境变量覆盖；入库事务内按 `global_bytes + incoming_size <= max_total_bytes` 原子校验防并发击穿。 |
| **OQ-3** | 未绑定草稿保留时长（TTL） | **已拍板（方案 A）**：默认 `24h`（`APIS_ATTACHMENT_DRAFT_TTL` 可调） | 配合启动延迟扫描 + `1h` 周期 GC，条件删除 `WHERE id = ? AND message_id IS NULL` 防绑定竞态。 |
| **OQ-4** | 第一期是否支持 GIF | **已拍板（方案 A）**：仅支持 `image/png`、`image/jpeg`、`image/webp`，不支持 GIF | 同步解析 `VP8X` 扩展头标志位（`flags & 0x02 != 0`）拒绝动态多帧 WebP。 |
| **OQ-5** | WebP `DecodeConfig` 依赖策略 | **已拍板（方案 A）**：在 `go.mod` 引入官方纯 Go 无 CGO 库 `golang.org/x/image/webp` | 仅由 `internal/server/attachments` 导入，通过 `go list -deps ./cmd/agent` 断言 `cmd/agent` 零引入且 `CGO_ENABLED=0` 静态编译通过。 |
| **OQ-6** | 纯图无文字时默认引导文案策略 | **已拍板（方案 A）**：`messages.content` 落库留空 `""`，仅在编排请求侧注入确定性常量引导文案 | 前端气泡不出现伪造文本，时间线准确区分 `[图片]` 与 `[图片] <文本>`，且 100% 维持前缀缓存字节稳定性。 |
