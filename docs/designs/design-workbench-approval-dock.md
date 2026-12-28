# APIS 工作台输入框上方审批托盘（Approval Dock）设计规格书

* **建议落盘路径**：`docs/designs/design-workbench-approval-dock.md`
* **规格版本**：`v1.0`（Phase 1：纯前端 MVP）
* **适用范围**：APIS Web 工作台（`web/`）
* **遵循规范**：`.agents/rules/web-frontend.md`
* **开发目标**：将当前会话中处于 `pending_approval` 状态的 L2 变更命令审批交互，从对话流内卡片升级为**「输入框上方固定审批托盘（Approval Dock）+ 对话流内紧凑只读状态锚点」**双态联动架构。

---

## 1. 背景、目标与非目标

### 1.1 背景与问题
当前会话内的 L2 命令审批卡片直接嵌入在对话消息流中。在多轮长日志排障场景下存在三个痛点：
1. **滚动迷失**：操作员上翻查看历史终端输出或指标时，底部待审批卡片滚出视口，易误判 Agent 卡死。
2. **多条并发审批拥挤**：单轮推理产生多条待批命令时，流内连续堆叠完整表单会严重打断上下文阅读。
3. **视线割裂**：操作员的决策焦点天然位于底部输入区（Action Zone），反复上下滚动核对日志与点击审批的效率偏低。

### 1.2 核心目标（Phase 1 MVP）
* **不改动后端安全与审批链路**：完全复用现有 `internal/server/api/sessions.go`、`internal/server/api/sse.go` 与 `internal/server/execbus/bus.go` 的审批校验、签名下发与审计落库能力，变更严格收敛在 `web/` 目录内。
* **双态联动体验**：待审批期间由输入框上方的 `ApprovalDock` 唯一承接审批操作；对话流原位置收敛为轻量只读锚点，审批进入终态后原位无缝恢复为标准执行结果卡片。
* **兼容既有能力**：完整保留 Phase 3B 的会话 Fork 锚点边界、诊断抽屉定位、移动端响应式触控标准（`min-h-[44px]`）及浅/深色高对比度主题。
* **守住运维安全底线**：杜绝命令截断欺骗、跨会话错批、并发重复提交与键盘误触放行。

### 1.3 明确非目标（Non-Goals）
* **禁止修改后端路径**：Phase 1 不改动 `cmd/`、`internal/`、`scripts/` 与 SQLite Schema。
* **不提供“一键全部批准（Approve All）”**：运维生产变更必须逐条审查放行。
* **不混入外部 MCP 审批**：外部 OOB 审批继续由全局导航角标与 `AuditPage` 队列承接，底部托盘**仅**显示当前活跃会话（`activeSessionId`）的待审批命令。
* **本期不做拒绝原因输入与 Diff 视图**：作为 Phase 2 体验增强预留（见 §9）。

---

## 2. Antigravity 执行前置发现协议（Pre-Flight Discovery）

**硬性约束**：Antigravity 在编写任何代码前，必须先扫描并核对 `web/src/` 中以下既有符号与实现，严禁臆造平行的 Store、重复封装审批 HTTP 请求或破坏既有测试：

| 发现项 | 必查内容 | 绑定要求 |
| :--- | :--- | :--- |
| **会话与消息 Store** | 定位管理当前会话消息/工具调用/审批态的 Zustand Store | 托盘数据必须从此 Store 的规范化状态直接派生 |
| **SSE 事件处理器** | 核查 `pending_approval`、审批终态、执行状态变更的 SSE 分发逻辑与重连水合（rehydration） | 确认刷新页面或断线重连后，历史拉取快照已还原所有待批项 |
| **现有流内审批卡片** | 定位渲染命令审批按钮、修改命令输入框、倒计时与风险标签的组件 | 提取其既有的批准/修改批准/拒绝 API 调用与风险标签展示逻辑 |
| **工作台主布局与 Composer** | 定位消息列表滚动容器、临时全自动横幅、对话输入框及发送锁定逻辑 | 将 `ApprovalDock` 纳入底部 Flex 纵向堆叠，禁止使用 `position: fixed/absolute` 覆盖消息区 |
| **时钟校准工具** | 核查是否已有服务端时间偏移（server clock offset）工具函数 | 若已有则直接复用；若无则以服务端返回的剩余秒数或时间戳差值做安全兜底 |
| **Phase 3B 锚点契约** | 核查 `sessionForkHelpers.ts` 与消息项 Fork 按钮绑定方式 | 确认流内只读锚点不破坏消息索引、工具组闭合状态及 Fork 边界计算 |

---

## 3. 架构原则与单数据源派生模型（SSOT）

### 3.1 禁止双份状态
严禁在组件或 Store 中另建独立的 `dockApprovals[]` 数组并由 SSE 手动 `push/splice`。托盘内容必须由纯 Selector 函数从当前会话规范化状态实时派生，确保多标签页并发审批、SSE 乱序、切会话、Fork 跳转与页面刷新下零“幽灵卡片”。

### 3.2 纯逻辑 Helper 模块契约
新建纯函数模块 `web/src/utils/approvalDockHelpers.ts`（零 React / DOM 依赖，便于 Vitest 独立单测）：

```ts
export type ApprovalRiskLevel = 'L1' | 'L2' | 'L3' | 'unknown';

export interface PendingApprovalItem {
  /** 审批/执行唯一标识（与后端审批 API 路径参数一致） */
  approvalId: string;
  /** 所属会话 ID（用于强校验，防跨会话错批） */
  sessionId: string;
  /** 对话流内对应消息/工具组的 DOM 定位锚点 ID */
  anchorMessageId: string;
  /** 目标节点名称或标识 */
  nodeName: string;
  nodeId?: string;
  /** 原始待执行完整命令（严禁提前截断） */
  command: string;
  /** 风险等级与命中的安全规则摘要 */
  riskLevel: ApprovalRiskLevel;
  matchedRules: string[];
  /** 审批原因/LLM 意图说明（可选） */
  reasonSummary?: string;
  /** 创建时间戳（ms，用于稳定升序排列） */
  createdAtMs: number;
  /** 过期时间戳（ms，可选；若无则不显示倒计时） */
  expiresAtMs?: number;
  /** 是否允许用户在审批前修改命令（对齐后端既有能力） */
  editable: boolean;
}

export interface CommandPreviewMeta {
  /** 原始完整命令 */
  fullCommand: string;
  /** 总行数 */
  totalLines: number;
  /** 默认折叠预览是否隐藏了部分内容（超出行数或单行超长阈值） */
  isTruncated: boolean;
  /** 折叠态下未显示的行数 */
  hiddenLineCount: number;
  /** 默认预览文本（仅当 !expanded 时展示） */
  previewText: string;
}

/**
 * 从当前会话规范化消息/执行数据中派生待审批队列：
 * 1. 严格过滤 item.sessionId === activeSessionId 且 status === 'pending_approval'
 * 2. 按 createdAtMs 升序、approvalId 字典序做确定性稳定排序
 * 3. 按 approvalId 去重
 */
export function selectPendingSessionApprovals(
  activeSessionId: string | null,
  rawItems: ReadonlyArray<unknown> // 实现时替换为项目真实 Store 实体类型
): PendingApprovalItem[];

/**
 * 计算命令默认预览元信息：
 * - PREVIEW_MAX_LINES = 4
 * - 显式统计隐藏行数，供 UI 渲染防截断欺骗警示
 */
export function buildCommandPreviewMeta(
  command: string,
  maxPreviewLines?: number
): CommandPreviewMeta;

/**
 * 计算下一个有效选中项 ID：
 * - 若 currentSelectedId 仍在 items 中则保持不变
 * - 若已被解决/移除，优先选中原索引位置的新项，否则回退到 items[0]
 * - 队列为空返回 null
 */
export function resolveActiveApprovalId(
  items: ReadonlyArray<PendingApprovalItem>,
  currentSelectedId: string | null,
  previousOrderedIds?: ReadonlyArray<string>
): string | null;

/**
 * 格式化剩余倒计时（基于服务端时间偏移校准）
 */
export function formatApprovalCountdown(
  expiresAtMs: number | undefined,
  nowMs: number,
  serverOffsetMs?: number
): { label: string; isUrgent: boolean; isExpired: boolean } | null;
```

---

## 4. 组件拓扑与接口契约

### 4.1 工作台主列 Flex 纵向堆叠结构
工作台右侧主容器保持 `flex flex-col h-full min-h-0`，自上而下依次为：

1. **消息流滚动区**（`flex-1 min-h-0 overflow-y-auto`）
   * 处于 `pending_approval` 的工具调用卡片渲染为 `<InlineApprovalAnchor/>`（只读状态锚点）。
   * 挂载 `ResizeObserver` 监听底部 Dock 容器高度变化：仅当用户当前处于贴底阅读区（`scrollHeight - scrollTop - clientHeight <= 48`）时自动保持贴底；若用户正在上翻历史日志，严禁强行拉回底部。
2. **临时全自动模式横幅**（条件渲染，保留既有视觉层级）
3. **`<ApprovalDock/>`**（仅当 `pendingApprovals.length > 0` 时渲染）
   * 桌面端高度上限：`max-h-[40vh]`
   * 移动端高度上限：`max-h-[45dvh]`
   * 内部采用 `flex flex-col min-h-0`，仅命令预览/编辑区内部滚动，头部与底部决策按钮始终固定可见。
4. **`<ChatComposer/>`**（底部输入框）
   * 对齐后端 `orchestrator.go` 挂起期间的并发锁语义：若后端在等待审批时拒绝新用户消息，Composer 展示柔和提示文案（如“当前有待审批命令，请先处理上方审批或拒绝后继续输入”）并禁用发送按钮，但保留用户已输入草稿不丢失。

### 4.2 组件 Props 契约

#### A. `ApprovalDock`（`web/src/components/ApprovalDock.tsx`）
```ts
export interface ApprovalActionResult {
  ok: boolean;
  errorMessage?: string;
}

export interface ApprovalDockProps {
  activeSessionId: string;
  items: ReadonlyArray<PendingApprovalItem>;
  /** 当前正在提交中的 approvalId 集合（防止重复点击） */
  submittingIds: ReadonlySet<string>;
  /** 来自对话流锚点点击的外部聚焦请求（带递增 nonce 以便重复点击同一项也能触发展开+高亮） */
  externalFocusRequest?: { approvalId: string; nonce: number } | null;
  /** 服务端时间偏移量（ms） */
  serverClockOffsetMs?: number;
  /** 点击“定位上下文”时通知消息流滚动并高亮对应锚点 */
  onJumpToAnchor: (anchorMessageId: string, approvalId: string) => void;
  /** 批准原始命令 */
  onApprove: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  /** 修改命令后批准（仅当 item.editable === true） */
  onApproveModified: (
    item: PendingApprovalItem,
    modifiedCommand: string
  ) => Promise<ApprovalActionResult>;
  /** 拒绝命令 */
  onReject: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  /** 可选：通知托盘容器高度变化，供滚动区锚定使用 */
  onHeightChange?: (heightPx: number) => void;
}
```

#### B. `InlineApprovalAnchor`（`web/src/components/InlineApprovalAnchor.tsx`）
用于在对话流中替代原“待审批交互表单”，保持单操作入口：

```ts
export interface InlineApprovalAnchorProps {
  item: PendingApprovalItem;
  /** 该项是否正被底部托盘选中展示 */
  isSelectedInDock: boolean;
  /** 外部定位跳转触发的瞬时高亮标记 */
  isHighlighted: boolean;
  /** 点击锚点时展开底部托盘并切换到此 approvalId */
  onFocusInDock: (approvalId: string) => void;
}
```

* **渲染约束**：
  * 展示：状态脉冲点 + 目标节点标签 + 单行截断命令摘要 + 文案 `等待审批 · 请在输入框上方处理`。
  * **严禁**在 `InlineApprovalAnchor` 中渲染任何批准/修改/拒绝按钮。
  * 当该执行项离开 `pending_approval` 状态（变为 `running`、`completed`、`failed`、`rejected`、`expired`）时，父级消息渲染器立即切换回既有的标准执行卡片组件，保持审计与 Fork 逻辑 100% 连续。

---

## 5. 状态流转与交互机

### 5.1 单条审批项生命周期状态机

```text
[SSE / History Snapshot: pending_approval]
                    │
                    ▼
           ┌─────────────────┐
           │  DOCK_PREVIEW   │◄──── 取消编辑 / 切换队列项
           └────────┬────────┘
                    │ 点击「修改命令」(editable=true)
                    ▼
           ┌─────────────────┐
           │   DOCK_EDITING  │◄──── 后端校验失败（保留草稿 + 内联报错）
           └────────┬────────┘
                    │ 点击「批准执行」/「修改并批准」/「拒绝」
                    ▼
           ┌─────────────────┐
           │   SUBMITTING    │ (锁定当前 approvalId 所有按钮，显示 Spinner)
           └────────┬────────┘
          ┌─────────┴──────────┐
          │                    │
    API 返回错误           API 成功 / SSE 推送终态
    (网络/4xx/校验失败)    (approved/running/rejected/expired)
          │                    │
          ▼                    ▼
  回退原态并内联展示错误   从 SSOT 队列自动移除
  （不清空编辑草稿）       清空该项草稿 & 解锁
                          流内锚点原位恢复为标准执行卡片
```

### 5.2 局部 UI 状态与联动规则
`ApprovalDock` 内部仅持有最小化纯视图状态：
* `selectedApprovalId: string | null`：当前展示的队列项 ID。
* `isCollapsed: boolean`：用户是否手动折叠为紧凑胶囊（默认 `false`）。
* `editingApprovalId: string | null`：当前处于内联编辑态的审批 ID。
* `draftByApprovalId: Record<string, string>`：按 `approvalId` 隔离的命令修改草稿。
* `expandedCommandIds: Record<string, boolean>`：超长命令是否已展开全文。
* `errorByApprovalId: Record<string, string>`：单条审批失败后的内联错误提示。

**关键状态转换规则**：
1. **新审批到达自动展开**：监听 `items` 中 `approvalId` 集合变化；当检测到**新增** `approvalId` 且当前处于 `isCollapsed === true` 时，自动将 `isCollapsed` 设为 `false` 展开托盘提醒用户（不覆盖用户正在编辑的草稿，若未编辑则保持现有队列顺序并展示计数递增）。
2. **多端并发竞态自愈**：若用户正处于 `editingApprovalId === X`，而另一浏览器标签页或外部操作通过 SSE 将 `X` 变为终态（导致 `X` 从 `items` 中消失）：
   * 立即重置 `editingApprovalId = null`，删除 `draftByApprovalId[X]` 与 `errorByApprovalId[X]`；
   * 弹出非阻塞 Info Toast（如“该审批项已在其他终端处理，状态已同步”）；
   * 自动调用 `resolveActiveApprovalId` 平滑切换至队列下一项（若队列清空则收起托盘）。
3. **会话切换 / Fork 跳转 / 登出清理**：当 `activeSessionId` 发生变化时，立即清空所有局部状态（`selectedApprovalId`、`isCollapsed = false`、`editingApprovalId = null`、`draftByApprovalId = {}`、`expandedCommandIds = {}`、`errorByApprovalId = {}`）。
4. **双向导航联动**：
   * 点击托盘头部「定位上下文（↗）」：调用 `onJumpToAnchor(item.anchorMessageId, item.approvalId)`，消息流执行 `scrollIntoView({ behavior: 'smooth', block: 'center' })` 并为对应锚点施加 `1.8s` 的高亮边框动画。
   * 点击对话流内 `<InlineApprovalAnchor/>`：触发 `externalFocusRequest`，托盘自动取消折叠、切换至该 `approvalId` 并给出短暂焦点边框反馈。

---

## 6. 安全与红队防线契约（Security Invariants）

所有以下 6 条安全不变量必须作为强制验收红线并配备自动化单测：

| 编号 | 防线名称 | 强制实现约束 |
| :--- | :--- | :--- |
| **SEC-01** | **防命令截断欺骗（Truncation Spoofing Guard）** | 严禁使用无提示的 CSS `line-clamp` 静默隐藏命令行尾部。当 `buildCommandPreviewMeta(command).isTruncated === true` 时：1）在命令区底部渲染高对比度提示条 `还有 N 行未显示 · 展开完整命令`；2）在用户点击“展开完整命令”前，**「批准执行」按钮文案变更为「展开以审查完整命令」或置为禁用态并提示需先展开查看**，确保操作员不可能盲批隐藏在后半段的破坏性子命令。 |
| **SEC-02** | **防跨会话错批（Cross-Session Binding）** | 双重防线：1）`selectPendingSessionApprovals` 严格过滤 `item.sessionId === activeSessionId`；2）触发 `onApprove` / `onApproveModified` / `onReject` 前再次显式校验 `item.sessionId === activeSessionId`，不匹配则直接中止请求并记录控制台告警。 |
| **SEC-03** | **并发防重放锁（Submitting Mutex）** | 每次点击决策按钮立即将 `approvalId` 加入 `submittingIds`，禁用该项所有操作按钮与编辑框，直至 Promise 落定（`finally` 释放）。严禁快速双击触发两次审批 HTTP 请求。 |
| **SEC-04** | **防键盘误触放行（Anti-Misclick Policy）** | **严禁**将裸 `Enter` 或 `Space` 绑定为全局“批准执行”快捷键。内联编辑 `<textarea>` 中按 `Enter` 仅插入换行；仅允许 `Escape` 用于退出编辑态（放弃本次未提交草稿需二次确认或仅收起编辑框）。所有批准与拒绝必须通过显式按钮点击完成。 |
| **SEC-05** | **职责边界隔离（No Batch / No OOB Mix）** | 托盘不提供批量批准入口；不订阅或混入外部 MCP 审批队列（`external_approval.changed` 继续仅驱动全局导航角标与 `AuditPage`）。 |
| **SEC-06** | **修改命令校验与报错安全** | 「修改并批准」提交前执行 `draft.trim().length > 0` 校验；服务端返回的 L1/L2/L3 校验失败或鉴权错误信息以纯文本方式渲染在托盘内联错误条中（严禁 `dangerouslySetInnerHTML`），且保留用户编辑草稿以便修正重试。 |

---

## 7. UI/UX 与响应式规范（对齐 `.agents/rules/web-frontend.md`）

### 7.1 视觉结构布局（展开态）
```text
┌──────────────────────────────────────────────────────────────────────┐
│ [⚠ 待审批 1/2] [<][>]  [node: db-prod-01] [L2 · 文件/服务变更] [04:32] │ [↗ 定位] [▾ 收起]
├──────────────────────────────────────────────────────────────────────┤
│ $ systemctl restart nginx && nginx -t                                │
│   (等宽字体，水平可滚动 overflow-x-auto，max-h 限制内部滚动)            │
│   [若截断：⚠ 还有 6 行未显示 · 点击展开完整命令以启用批准]               │
├──────────────────────────────────────────────────────────────────────┤
│  [内联错误提示区（仅失败时显示）]                                       │
│  [ 拒绝 ]                         [ 修改命令 ]  [ ✓ 批准执行 ]         │
└──────────────────────────────────────────────────────────────────────┘
┌──────────────────────────────────────────────────────────────────────┐
│  ChatComposer（输入框）                                               │
└──────────────────────────────────────────────────────────────────────┘
```

### 7.2 视觉结构布局（折叠胶囊态）
当用户点击「收起」以便全屏阅读上方长日志时，托盘收敛为单行紧凑胶囊（高度 `44px`，紧贴输入框上方）：
```text
┌──────────────────────────────────────────────────────────────────────┐
│ ⚠ 2 条命令待审批（db-prod-01 等）· 最早剩余 04:32        [ ▴ 展开审批 ] │
└──────────────────────────────────────────────────────────────────────┘
```

### 7.3 响应式与无障碍约束
* **移动端（`390×844`）**：
  * 所有可点击按钮（上一条/下一条、定位、收起/展开、拒绝、修改、批准）满足 `min-h-[44px]` 与足够点击热区。
  * 头部信息允许合理换行或将次要标签（规则摘要）移至第二行紧凑展示，**整页零水平溢出（`document.documentElement.scrollWidth <= window.innerWidth`）**。
  * 长命令行仅在 `<pre>` 块内部 `overflow-x-auto`，严禁撑宽父容器。
* **浅/深色主题**：
  * 使用语义化高对比度边框与背景（例如浅色模式 `amber-50/amber-300`，深色模式 `amber-950/40` + `amber-500/40` 边框），确保命令代码区、风险标签、倒计时（剩余 `< 60s` 切高亮警示色）与按钮文字在两种主题下均满足清晰可读性。
* **无障碍语义**：
  * 托盘容器标记 `role="region" aria-label="待审批命令队列"`；队列变化与错误提示使用 `aria-live="polite"`；按钮在禁用/提交中明确设置 `disabled` 与 `aria-busy="true"`。

---

## 8. 测试矩阵与验收标准

### 8.1 单元测试：`web/src/utils/approvalDockHelpers.test.ts`（Vitest）
* **T-U01（SSOT 过滤与跨会话隔离）**：混合多个 `sessionId` 及多种状态（`running`、`completed`、`rejected`、`pending_approval`）的记录，仅返回当前 `activeSessionId` 的 `pending_approval` 项。
* **T-U02（确定性排序与去重）**：相同/不同时间戳乱序输入，输出按 `createdAtMs` 升序 + `approvalId` 稳定排序且无重复。
* **T-U03（截断检测边界）**：3 行短命令 `isTruncated === false`；5 行命令 `isTruncated === true` 且 `hiddenLineCount === 1`；单行空命令/首尾空行正确处理。
* **T-U04（选中项回退逻辑）**：当前选中项被审批移除后，优先落在同位置下一项；若为队尾则落在新的队尾；队列清空返回 `null`。
* **T-U05（倒计时与服务端时钟偏移）**：验证正/负 `serverClockOffsetMs` 下的剩余时间格式化、`< 60s` 紧急标记及过期态判断。

### 8.2 组件与交互测试：`web/src/components/ApprovalDock.test.tsx`（Vitest + Testing Library）
* **T-C01（单条/多条队列切换）**：渲染 3 条待审批命令，验证 `1/3` 计数、上一条/下一条切换、节点与规则标签同步更新。
* **T-C02（审批提交流程与防重放锁 SEC-03）**：点击「批准执行」后按钮进入 `disabled` + `aria-busy`；连续双击仅调用一次 `onApprove`。
* **T-C03（修改命令与失败保留草稿 SEC-06）**：进入编辑态修改命令，提交空串被前端拦截；模拟 API 返回校验错误，托盘内联显示错误信息且编辑框草稿未被清空；修正后二次提交成功。
* **T-C04（防截断欺骗拦截 SEC-01）**：渲染 8 行高危命令，默认折叠态下显示 `还有 4 行未显示` 且不允许直接触发 `onApprove`；点击「展开完整命令」后方可点击批准。
* **T-C05（防键盘误触 SEC-04）**：焦点位于托盘或编辑框内按下裸 `Enter`，确认 `onApprove` 与 `onApproveModified` 均未被调用；按下 `Escape` 退出编辑态。
* **T-C06（跨会话防御与状态重置 SEC-02）**：编辑草稿中切换 `activeSessionId`，草稿、编辑态与折叠态全部清空；构造 `item.sessionId !== activeSessionId` 时提交操作被阻断。
* **T-C07（多端并发 SSE 竞态自愈）**：编辑项 `A` 期间通过更新 props 将 `A` 从 `items` 移除，验证自动退出编辑态、清空草稿并无缝切至项 `B`。
* **T-C08（折叠胶囊与新项自动展开）**：手动折叠为胶囊后，新增一条 `approvalId`，验证托盘自动重新展开提醒。
* **T-C09（双向联动与流内单入口）**：渲染消息流 + 托盘组合视图，验证：
  1. `pending_approval` 期间流内 `<InlineApprovalAnchor/>` 不存在批准/拒绝按钮；
  2. 点击流内锚点触发托盘展开并选中对应项；
  3. 点击托盘「定位上下文」触发对应 `anchorMessageId` 回调；
  4. 状态转为 `completed`/`rejected` 后托盘消失，流内无缝恢复完整执行卡片且不影响既有 Fork 入口。

### 8.3 工程与浏览器验收门禁
1. **路径隔离校验**：`git diff --name-only` 确认仅修改 `web/`（及本文档路径），`cmd/`、`internal/`、`scripts/` 零变更。
2. **自动化测试与构建**：在 `web/` 目录下执行 `npm test`（全量绿灯）与 `npm run build`（TypeScript 严格校验与产物构建零报错）。
3. **浏览器手工/自动化核验**：
   * 桌面端（`1440×900`）与移动端（`390×844`）浅/深色双主题检查，零水平溢出、零控制台报错、无按钮高度低于 `44px`（移动端）。
   * 上翻历史日志时触发新待审批命令：验证视口停留在原阅读位置不强行跳底，同时底部托盘平滑出现。
   * 刷新页面后待审批项正常通过会话快照还原到托盘中。

---

## 9. Phase 2 演进预留（本期不实施）

待 Phase 1 稳定运行后，如需进一步提升交互闭环，可按需开启极小范围前后端联动：
1. **带自然语言理由拒绝**：为会话审批 Reject API 增加受长度限制的可选 `reason` 字段，回填至 LLM tool result，使 AI 根据运维人员指出的风险自动生成替代方案。
2. **修改命令 Diff 对比**：在「修改命令」编辑态下方增加轻量原命令 vs 新命令差异高亮对比。
3. **倒计时服务端校准统一化**：若发现会话内审批响应缺少统一 `server_time` 基准头，在会话快照响应补齐时间戳对齐。