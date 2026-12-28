# APIS 工作台审批托盘 Phase 2A：受控 L2 批量审批、拒绝理由与修改 Diff 设计规格书

* **落盘路径**：`docs/designs/design-workbench-approval-dock-phase2a.md`
* **规格版本**：`v1.0`（Phase 2A：纯前端增强）
* **基线前提**：建立在 Phase 1（`docs/designs/design-workbench-approval-dock.md`）及合入前 4 项加固已合入主干的基础之上
* **适用范围**：APIS Web 工作台（`web/`）
* **遵循规范**：`.agents/rules/web-frontend.md`

---

## 1. 背景、目标与非目标

### 1.1 背景与核心痛点
Phase 1 落地的 `ApprovalDock` 解决了长排障流中的“滚动迷失”并消除了旧版流内无保护的“一键全批”隐患，但当 LLM 在单轮排障中并发提交多条 L2 命令（尤其是跨节点下发同一条命令）时，操作员需在托盘 `1/N` 轮播中逐条翻页并点击 $N$ 次，操作负担较重。

### 1.2 核心目标（Phase 2A）
1. **受控 L2 批量审批**：支持**同命令跨节点自动聚合**与**异构并发清单视图**，操作员在一屏内审查并显式勾选多条合格的 L2 命令后，一键完成受控并发批量批准或批量拒绝。
2. **可选拒绝原因透传**：直连后端 `POST /api/v1/approvals/{task_id}` 原生支持的 `reject_reason` 字段，在单条拒绝与批量拒绝时提供零摩擦的可选原因输入与快捷标签，引导 LLM 调整排障方案。
3. **修改命令轻量行级 Diff**：在单条命令内联编辑态中，当草稿相对原命令产生变更时，实时渲染紧凑的“原命令 vs 修改后命令”行级对比，降低误改风险。
4. **严格零后端改动 & 零新增依赖**：所有改动严格收敛在 `web/` 目录内，完全复用既有 `api.approvals.submit` 逐条零信任校验、签名与审计链路，不新增任何第三方 npm 依赖。

### 1.3 明确非目标（Non-Goals）
* **禁止修改后端与构建配置**：不修改 `cmd/`、`internal/`、`scripts/`、`.github/`、`Dockerfile` 与 SQLite Schema。
* **绝不恢复“盲目全批”**：严禁一键批准未展开的截断命令，严禁将任何 `L3` 命令纳入批量批准队列，严禁将 SSE 新到达的命令自动勾选。
* **不引入 LLM 自动审批**：所有放行决策权严格保留在人类操作员手中。
* **不混入外部 MCP 审批队列**：外部 OOB 审批继续由 `AppShell.tsx` 全局角标与 `AuditPage` 承接。

---

## 2. 既有基线与真实路径对齐（Pre-Flight Alignment）

Phase 2A 直接复用 Phase 1 实际落地的真实文件与符号，严禁创建平行状态源或重复封装 HTTP 请求：

| 复用项 | 实际文件与符号 | 接入约束 |
| :--- | :--- | :--- |
| **SSOT 派生源** | `web/src/pages/workbench/useWorkbenchController.ts`（`toolCards` -> `pendingApprovals`） | 批量视图与聚合组均由 `pendingApprovals` 纯函数派生 |
| **审批提交 API** | `web/src/api.ts`（`api.approvals.submit(taskId, decision)`） | 核查并补齐前端 TS 入参 `reject_reason?: string` 透传，严禁改后端协议 |
| **互斥锁与自提交追踪** | `useWorkbenchController.ts`（`submittingApprovalIdsRef`）与 `ApprovalDock.tsx`（`inFlightIdsRef`、`selfResolvedIdsRef`） | 批量提交整批登记互斥锁与 `selfResolvedIdsRef`，防止并发重复点击与他端处理 Toast 误报 |
| **SEC-01 与 L3 状态** | `approvalDockHelpers.ts`（`buildCommandPreviewMeta`、`l3ConfirmedIds`、`applyApprovalDraftChange`） | 批量资格判定直接复用纵向超行、单行 `> 120` 字符与 `>= 12` 连续水平空白检测；L3 确认按 ID 隔离 |
| **滚动锚定与布局** | `web/src/pages/workbench/WorkbenchPage.tsx`、`useWorkbenchScrollNavigation.ts`（`handleDockHeightChange`） | 继续由 `ResizeObserver` 联动，上翻阅读历史日志时绝不强行跳底 |
| **死代码清理（顺手）** | `MobilePendingBar.tsx` | 若确认已零引用，可在 Phase 2A 顺手清理以保持目录整洁 |

---

## 3. 核心交互设计与视图规范

### 3.1 视图模式与切换规则（`single` vs `batch`）
`ApprovalDock` 展开态头部右侧新增紧凑分段切换器 **`单条` | `清单`**（仅当 `items.length >= 2` 时显示）：

* **默认模式自动判定**：
  * 队列仅有 `1` 条待批命令，或队列中**可批量 L2 命令数 `< 2`**（如 1 条 L2 + 1 条 L3，或全为 L3）时，默认 `single` 视图。
  * 队列存在 **`>= 2` 条 L2 命令**且用户未手动锁定视图模式时，自动进入 `batch`（受控清单视图）。
  * 用户手动切换视图模式后保留偏好，直至队列清空或 `activeSessionId` 变更。
* **进入内联编辑态联动**：在 `batch` 视图中点击某条目的「修改」按钮，平滑切至 `single` 视图并直接聚焦该 `approvalId` 的内联编辑态；取消编辑或提交后返回原视图。

### 3.2 同命令跨节点自动聚合（Same-Command Cross-Node Grouping）
在 `batch` 清单视图中，对满足 **`riskLevel === 'L2'` 且 `command` 字符串严格等值（`===`，不做 trim 或模糊归一化）** 的多条待批项自动聚合为一张聚合卡片：

* **聚合卡片展示**：
  * 顶部：组级三态复选框（全选 / 半选 `aria-checked="mixed"` / 未选）+ 徽章 `跨节点同命令 · N 个节点` + 风险标签 + 组内最早倒计时（若有）。
  * 节点胶囊行：复用 `getNodeColorCapsule` 逐个渲染目标节点胶囊，每个节点支持独立勾选/取消勾选（允许剔除个别节点），并提供单节点「↗ 定位」与「编辑」入口。
  * 命令预览区：共享一份命令文本与展开操作。
* **展开门禁联动（SEC-01）**：若聚合命令触发 `isTruncated === true`，未点击「展开完整命令」切换为 `whitespace-pre-wrap break-all` 强制折行展示前，**组复选框与组内所有节点复选框均处于禁用态**；展开后方可勾选。
* **L3 严禁聚合**：即使多节点收到完全相同的 `L3` 命令，也不聚合，每条独立展示并标注 `L3 高危 · 需单独确认`，点击后切至 `single` 视图独立完成 `confirm_high_risk` 放行。

### 3.3 异构清单视图与批量操作栏
* **清单顶部工具条**：
  * 快捷按钮：**`全选可批 L2（X/Y）`**（仅勾选当前**已展开完整可见且未提交中**的合格 L2 项，自动跳过 L3 与未展开截断项）与 **`清空选择`**。
  * 存在未展开截断 L2 时显示明确提示：`另有 M 条长命令需展开查看后方可勾选`。
* **托盘底部吸底决策栏**：
  * 左侧：**`批量拒绝已选（K）`**（`K > 0` 启用）+ **`+ 附带拒绝原因`** 切换按钮。
  * 右侧主按钮：**`批量批准已选 K 条 L2（涉及 N 个节点）`**（`K === 0` 禁用）。按钮文案强制显式列出条数与去重后的目标节点数。

### 3.4 可选拒绝原因（Reject Reason）
同时支持 `single` 单条拒绝与 `batch` 批量拒绝：
* **默认收起**：直接点击「拒绝」或「批量拒绝已选」以 `reject_reason: undefined` 立即提交，零额外点击。
* **按需展开**：点击 `+ 附带拒绝原因` 在决策栏正上方展开输入区：
  * 预置 4 个运维快捷填充胶囊（点击填入，不自动提交）：`请改为只读命令排查`、`变更范围过大，请拆分`、`暂不重启服务`、`目标节点有误`。
  * 文本输入框上限 `200` 字符，显示实时计数 `len / 200`。
  * `Escape` 收起输入区；`Enter` **严禁**触发提交（SEC-04）。
  * 提交成功后自动清空并收起；失败时保留已输入文本以便重试。

### 3.5 修改命令轻量行级 Diff（Command Edit Diff）
在 `single` 视图点击「修改命令」进入内联编辑态后：
* `draftCommand === item.command` 时不显示 Diff 面板。
* `draftCommand !== item.command` 时，在编辑框下方实时渲染紧凑行级对比面板（默认展开，可折叠）：
  * 删除行标记 `-`（语义红底）、新增行标记 `+`（语义绿底），未变更上下文仅在差异前后各保留 1 行，其余折叠为 `... 省略 N 行未变更 ...`。
  * 总行数 `origLines.length + modLines.length > 200` 时自动降级为简单摘要对比模式，保证编辑零卡顿。
  * 修改 L3 命令文本时继续触发既有 `applyApprovalDraftChange` 重置 `l3ConfirmedIds[approvalId] = false`。

---

## 4. 纯函数数据模型与 Helper 契约

在既有 `approvalDockHelpers.ts` 中新增以下零 DOM 依赖纯函数与类型：

```ts
export type ApprovalDockViewMode = 'single' | 'batch';

export interface ApprovalBatchGroup {
  groupKey: string;
  isCrossNodeAggregate: boolean;
  riskLevel: ApprovalRiskLevel;
  command: string;
  items: PendingApprovalItem[];
  batchApprovable: boolean;
}

export type BatchEligibilityBlockedReason =
  | 'l3_requires_individual_confirm'
  | 'truncated_requires_expand'
  | 'session_mismatch'
  | 'submitting';

export interface BatchEligibilityResult {
  eligible: boolean;
  reason?: BatchEligibilityBlockedReason;
}

export interface LineDiffHunk {
  type: 'context' | 'removed' | 'added' | 'omitted';
  text: string;
  omittedCount?: number;
}

export interface CommandDiffResult {
  hasChanges: boolean;
  addedCount: number;
  removedCount: number;
  fallbackSimpleMode: boolean;
  hunks: LineDiffHunk[];
}

export interface BatchSubmitProgress {
  action: 'approve' | 'reject';
  total: number;
  completed: number;
  succeededIds: string[];
  failedById: Record<string, string>;
}

/** 1. 仅对 L2 且 command 严格 === 的项聚合；L3 永不聚合 */
export function groupPendingApprovalsForBatch(
  items: ReadonlyArray<PendingApprovalItem>
): ApprovalBatchGroup[];

/** 2. 校验单条记录当前是否具备批量批准资格（会话绑定、L2、非提交中、非未展开截断） */
export function evaluateBatchApproveEligibility(
  item: PendingApprovalItem,
  activeSessionId: string,
  expandedCommandIds: Readonly<Record<string, boolean>>,
  submittingIds: ReadonlySet<string>
): BatchEligibilityResult;

/** 3. 对账批量已选集合：剔除失效项，绝不自动把新到达的 approvalId 加入选中集 */
export function reconcileBatchSelection(
  selectedIds: ReadonlySet<string>,
  items: ReadonlyArray<PendingApprovalItem>,
  activeSessionId: string,
  expandedCommandIds: Readonly<Record<string, boolean>>,
  submittingIds: ReadonlySet<string>
): Set<string>;

/** 4. 统计已选条数与去重节点数 */
export function summarizeBatchSelection(
  selectedIds: ReadonlySet<string>,
  items: ReadonlyArray<PendingApprovalItem>
): { count: number; uniqueNodeCount: number; nodeNames: string[] };

/** 5. 拒绝原因校验与归一化（上限 200 字符） */
export function validateRejectReason(
  rawReason: string
): { valid: boolean; normalized?: string; errorMessage?: string };

/** 6. 轻量有界行级 Diff（零第三方依赖，>200 行自动降级） */
export function computeCommandLineDiff(
  originalCommand: string,
  modifiedCommand: string
): CommandDiffResult;
```

---

## 5. 批量提交编排与部分失败自愈

在 `web/src/pages/workbench/useWorkbenchController.ts` 新增 `batchApprovePendingItems` 与 `batchRejectPendingItems`：

1. **快照冻结（Freeze Snapshot）**：点击批量按钮瞬间冻结目标 `PendingApprovalItem[]`，不受异步期间新增或勾选变化影响。
2. **前置防御拦截**：
   * 批量批准逐条再次校验 `evaluateBatchApproveEligibility` 与 `isApprovalBoundToSession`。
   * 批量拒绝允许包含用户显式勾选的 L2/L3 项（阻断操作无需 L3 放行确认），但强制校验 `sessionId === activeSessionId` 与 `validateRejectReason`。
3. **整批互斥锁与自提交登记**：将快照内全部 `approvalId` 同步写入 `submittingApprovalIdsRef`、`inFlightIdsRef` 与 `selfResolvedIdsRef`，防止双击重放与 SSE 提前移除触发他端并发误报 Toast。
4. **受控并发调度（`BATCH_CONCURRENCY = 3`）**：采用 3 并发 worker 池逐条调用 `api.approvals.submit(item.approvalId, payload)`，实时更新 `BatchSubmitProgress`（按钮展示 `批准中 2/5...`）。
5. **部分失败自愈**：每条独立 `try/catch`，单条失败不中断同批其余项；成功项自动移出队列，失败项保留在托盘并按 `approvalId` 纯文本展示各自错误明细，顶部给出汇总条（如 `已批准 3 条，1 条失败`）。

---

## 6. 安全与红队不变量（SEC-01 ~ SEC-08）

| 编号 | 防线名称 | Phase 2A 强制约束 |
| :--- | :--- | :--- |
| **SEC-01** | **防截断欺骗（批量继承）** | 清单与聚合组中凡 `isTruncated === true`（超 4 行 / 单行 `> 120` 字符 / `>= 12` 连续水平空白）的命令默认禁选；点击展开切为强制折行暴露全部字符后方可勾选。 |
| **SEC-02** | **防跨会话错批** | 快照构建与逐条 `submit` 双重断言 `item.sessionId === activeSessionId`；切会话/Fork/登出清空全部批量选中态、拒绝草稿与视图偏好。 |
| **SEC-03** | **联合互斥锁** | 整批提交锁定全部目标 `approvalId`（`disabled` + `aria-busy="true"`）；提交中的项不可再被勾选进新批次。 |
| **SEC-04** | **防键盘误触放行** | 严禁裸 `Enter` / `Space` 触发批量批准或带原因拒绝；拒绝原因框内 `Enter` 不提交，`Escape` 仅收起。 |
| **SEC-05** | **受控批量边界（L3 隔离）** | 仅合格 **L2** 可批量批准；任何 **L3** 禁选且严禁聚合，必须独立进入单条视图勾选 `confirm_high_risk`；不混入外部 MCP 审批。 |
| **SEC-06** | **纯文本错误与草稿保护** | 部分失败明细严格纯文本渲染（零 `dangerouslySetInnerHTML`）；校验/接口报错保留拒绝原因草稿。 |
| **SEC-07** | **防 TOCTOU 新项搭车** | SSE 新到达的待批项默认严格未勾选；批量提交仅作用于点击瞬间冻结的快照。 |
| **SEC-08** | **严格聚合与输入边界** | 跨节点聚合严格要求 `command === other.command`；`reject_reason` 强制上限 200 字符纯文本。 |

---

## 7. 测试矩阵与验收门禁

### 7.1 纯函数单测（扩展 `approvalDockHelpers.test.ts`）
* **T-P2-U01**：同命令跨节点严格聚合（`===`）、尾部多 1 空格不聚合、相同 L3 不聚合。
* **T-P2-U02**：批量资格门禁（L3、超 4 行、单行 `>120` 字符、空白填充、跨会话、提交中均拦截；展开后 L2 放行）。
* **T-P2-U03**：防 TOCTOU 选中对账（新增项绝不自动勾选；失效项自动剔除）。
* **T-P2-U04**：选中摘要统计（条数与去重节点数）。
* **T-P2-U05**：拒绝原因校验（空白归一化为 `undefined`、`>200` 字符拦截）。
* **T-P2-U06**：轻量行级 Diff（无变更、增删、上下文省略、`>200` 行降级）。

### 7.2 组件与联动测试（扩展 `ApprovalDock.test.tsx`）
* **T-P2-C01**：视图自动切换（1 条 / 仅 L3 默认 `single`，`>=2` 条 L2 默认 `batch`）与点击「修改」切回 `single` 编辑态。
* **T-P2-C02**：跨节点同命令聚合、展开解锁、单节点剔除与组复选框半选态（`aria-checked="mixed"`）。
* **T-P2-C03**：L3 绝对隔离（`全选可批 L2` 跳过 L3，L3 复选框禁用）。
* **T-P2-C04**：SEC-01 截断项批量拦截（`全选可批 L2` 跳过未展开长命令，展开折行后可勾选）。
* **T-P2-C05**：防 TOCTOU 新项不搭车（勾选 2 条期间推入第 3 条，批量批准仅提交原 2 条）。
* **T-P2-C06**：受控并发批量提交与部分失败自愈（4 条中 1 条失败，成功 3 条移除、失败项保留内联报错、全过程不误报他端处理 Toast）。
* **T-P2-C07**：可选拒绝原因单条与批量透传（默认不传、快捷填充、超 200 字符拦截、`Enter` 不提交）。
* **T-P2-C08**：修改命令实时行级 Diff（修改显示、还原隐藏、修改 L3 继续重置 `l3ConfirmedIds`）。
* **T-P2-C09**：会话切换清空全部批量选中态、拒绝草稿与视图偏好。

### 7.3 工程门禁
1. `git diff --name-only` 确认仅改动 `web/`（及本文档路径），后端与 CI/Dockerfile 零变更。
2. `web/` 下 `npm test`（同步加载与 `APIS_TSX_LOADER_MODE=async` 降级加载双路径均 100% 通过）与 `npm run build` 零报错。
3. 桌面 `1440×900` 与移动 `390×844` 浅/深色模式零水平溢出，移动端交互按钮 `min-h-[44px]`。