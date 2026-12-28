# APIS 工作台审批托盘 Phase 2B：后端源头减噪与字段补齐设计规格书

* **落盘路径**：`docs/designs/design-workbench-approval-dock-phase2b.md`
* **规格版本**：`v1.0`（Phase 2B：后端极小范围增强 + 前端字段对齐核验）
* **基线前提**：建立在 Phase 1 与 Phase 2A（`ApprovalDock` 受控 L2 批量审批）已落地的基础之上
* **适用范围**：Go 后端（`internal/server/`）及极小范围前端字段对齐核验（`web/`，仅在字段名映射存在差异时微调）
* **遵循规范**：`.agents/rules/go-backend.md`、`.agents/rules/web-frontend.md`

---

## 1. 背景、目标与非目标

### 1.1 背景
Phase 1 与 Phase 2A 已在纯前端层面完成了输入框上方审批托盘（`ApprovalDock`）、同命令跨节点聚合、受控 L2 批量审批、可选拒绝理由与修改命令 Diff。但在前置核查中发现三个遗留于后端的体验与效率缺口：
1. **审批倒计时尚未点亮**：前端已完整实现基于服务端时钟偏移校准的倒计时与 `< 60s` 警示态，但后端 `PendingApproval` 快照与 `approval_required` SSE 事件尚未输出 `expires_at` 字段。
2. **高频确定性只读命令误拦**：部分常见只读诊断命令或安全复合只读管道仍被保守归类为 L2，造成不必要的审批打断。
3. **LLM 单轮并发审批峰值偏高**：模型在排障时常将同一节点上的多个关联只读探针拆成多条独立命令并发提交，或一次性甩出过多 L2/L3 变更命令。

### 1.2 核心目标（Phase 2B）
1. **补齐会话审批 `expires_at` 字段**：统一在会话历史快照与 `approval_required` SSE 事件中输出 RFC3339 格式的 `expires_at`（与 `ExternalApprovalDTO` 时间基准一致），直接点亮前端既有倒计时与 `< 60s` 紧急警示态。
2. **首批确定性 L1 只读白名单扩充**：在 `internal/server/guard/l1.go` 中审慎扩充第一批无副作用的常见只读运维诊断模式，并配套严格的正反对抗回归测试（后续再根据真实样本持续迭代）。
3. **编排层并发探针合并与小批量提交纪律**：在 `internal/server/ai/orchestrator.go` 的静态 System Prompt 中增加轻量执行纪律，引导 LLM 合并同节点关联只读探针、对变更类命令分步小批量提交，同时保证 **Prompt Cache 前缀零漂移**。

### 1.3 明确非目标（Non-Goals）
* **不引入 LLM 辅助自动审批**：放行决策权仍 100% 归属确定性规则（L1）与人类操作员（L2/L3）。
* **本期不做会话级 AST 骨架免重批（`session_rule`）**：待 Phase 2B 上线并收集真实样本后再评估是否需要。
* **不改动数据库 Schema 与迁移脚本**：审批截止时间可由既有审批超时策略与 `created_at` 计算或随内存/既有持久化结构透出，不引入新的破坏性表结构变更。
* **不放宽 L3 高危拦截红线**：任何涉及写文件、删改配置、提权、进程终止、网络下载执行、数据库写语句的命令，绝不允许落入 L1。

---

## 2. 前置发现协议（Pre-Flight Discovery）

Antigravity 在编写代码前，必须先只读核查以下文件与符号，以仓库真实实现为准：
1. `internal/server/ai/types.go`：核查 `PendingApproval` 结构体定义、`created_at` 与 `timeout_sec` 字段语义及 JSON 标签。
2. `internal/server/ai/orchestrator.go`：核查审批等待的真实超时机制（审批等待超时 vs 命令执行超时 `timeout_sec`）、`approval_required` SSE 事件载荷构造、以及 System Prompt 组装位置。
3. `internal/server/api/sessions.go` 与 `internal/server/api/sse.go`：核查会话详情快照与实时 SSE 事件如何序列化待审批项，确认 `server_time` 是否已稳定返回。
4. `internal/server/api/external_approvals.go`：核对 `ExternalApprovalDTO` 的时间字段命名与 RFC3339 格式化规范。
5. `internal/server/guard/l1.go`：核查现有 L1 只读命令白名单、管道拆分与参数校验逻辑，避免重复添加或破坏既有正则/AST 约束。
6. `web/src/pages/workbench/useWorkbenchController.ts`：核查 `approvalToToolCard` 与 SSE `approval_required` 处理器当前读取的过期时间字段名（如 `expires_at` / `approval_expires_at`），确保前后端字段契约 100% 对齐。

---

## 3. 模块一：会话审批 `expires_at` 字段补齐

### 3.1 语义区分与计算规则
* **严禁混淆两个超时概念**：
  * `timeout_sec`：命令**获得批准后**在 Agent 端的最大执行时长。
  * `expires_at`：该审批请求**等待人工决策**的截止时间（UTC RFC3339 字符串，如 `2026-12-27T20:15:00Z`）。
* **计算基准**：
  * 若后端已有显式审批等待超时配置/常量（如 `approvalTimeout`），`expires_at = created_at + approvalTimeout`；
  * 若存在持久化审批记录且已有截止时间字段则直接透出；若当前会话审批无自动超时机制（永不自动过期），则**不得伪造假倒计时**，需先在 `orchestrator.go` 确认真实等待超时语义后再输出，或在无超时时保持 `expires_at` 为空（`omitempty`）。

### 3.2 接口契约
* **`internal/server/ai/types.go`**：在 `PendingApproval` 结构体中新增：
  ```go
  ExpiresAt string `json:"expires_at,omitempty"`
  ```
* **一致性要求**：
  1. 会话详情接口（`GET /api/v1/sessions/{id}` 等历史快照）返回的待审批项包含 `expires_at`。
  2. 实时 SSE 事件 `approval_required` 载荷中包含相同的 `expires_at`。
  3. 刷新页面或 SSE 重连水合后，前端解析出的 `expiresAtMs` 与实时推送保持一致，配合既有 `computeServerClockOffsetMs(detail.server_time, loadNowMs)` 自动点亮 `ApprovalDock` 倒计时与 `< 60s` 警示态。
* **前端最小核验**：确认 `web/src/pages/workbench/useWorkbenchController.ts` 已正确解析 `expires_at` 并传入 `PendingApprovalItem.expiresAtMs`；如前端仅映射了其他别名，仅补充对 `expires_at` 的兼容读取，不做任何 UI 改动。

---

## 4. 模块二：确定性 L1 只读白名单首批扩充

### 4.1 扩充原则（红队安全底线）
1. **严格只读无副作用**：仅放行明确不修改文件系统、不修改内核/服务/网络配置、不终止进程、不发起外部写请求的诊断命令。
2. **禁止危险组合与逃逸**：
   * 任何包含输出重定向（`>`、`>>`）、命令替换（`` `...` ``、`$(...)`）、进程替换、后台执行（`&`）、`sudo`/`su`、`-exec`/`-delete`、`xargs` 执行非只读命令的语句，**必须继续拦截**。
   * 复合管道（`|`）仅当**每一段子命令**均独立通过 L1 只读校验时，整条管道才允许放行。
3. **按需增量**：本期仅补充在日常 Linux / Docker / Systemd 运维排障中最常见、且现有 `l1.go` 尚未覆盖的确定性只读子命令/参数（实施前先盘点 `l1.go` 现有清单，只补真实缺口，不堆砌冗余规则），典型核查范围包括：
   * 系统与资源只读：`ss`、`ip addr/route/link show`、`lsblk`、`lscpu`、`lsmem`、`findmnt`、`df`、`du`、`free`、`uptime`、`vmstat`、`iostat`、`mpstat`、`sar`、`nproc`、`uname`、`hostnamectl status`。
   * 日志与文本只读过滤：`journalctl`（禁止 `--vacuum-*` / `--rotate` / `--flush`）、`dmesg`（禁止 `-C` / `-c` / `--clear` / `--console-level`）、`grep`/`egrep`/`fgrep`/`rg`、`head`/`tail`（禁止 `-f`/`--follow` 长时间阻塞）、`wc`、`sort`（禁止 `-o` 写文件）、`uniq`、`cut`、`tr`、`column`、`jq`（纯标准输入/只读查询）。
   * 服务与容器只读：`systemctl status/is-active/is-enabled/list-units/list-timers/show/cat`、`docker ps/inspect/logs`（禁止 `-f`）、`docker stats --no-stream`、`docker images`、`docker network ls/inspect`、`docker volume ls/inspect`。

### 4.2 强制对抗测试要求
在 `internal/server/guard/guard_test.go`（或新增 `internal/server/guard/l1_phase2b_test.go`）中，为**每一条**新增的 L1 只读规则同时编写：
* **正向用例**：合法只读命令及安全只读管道（如 `ss -tulnp | grep :80 | head -n 20`）判定为 `L1`。
* **负向对抗用例**：同命令携带写/清理/阻塞/注入参数（如 `dmesg -c`、`journalctl --vacuum-time=1d`、`sort -o /etc/passwd`、`ss -tulnp > /tmp/out`、`docker logs -f app`、`systemctl status nginx; rm -rf /tmp/x`、`cat $(whoami)`）**必须拦截为 L2/L3，严禁误放行**。

---

## 5. 模块三：编排层并发探针合并与小批量提交纪律

### 5.1 System Prompt 轻量约束
在 `internal/server/ai/orchestrator.go` 的静态系统提示词区段（严禁破坏动态变量边界与 Prompt Cache 前缀稳定性）增加简洁明确的命令调度纪律：
1. **只读探针合并**：在同一目标节点上需要收集多项只读诊断信息时，优先合并为单条清晰、无副作用的只读命令（例如用 `&&` 或单次只读管道收集），避免为同一节点连续发起 5–10 条零碎的并发只读调用。
2. **变更命令小批量提交**：涉及服务重启、配置修改等 L2/L3 变更操作时，优先按依赖顺序分步、小批量提交，并在单条命令中保持意图清晰、避免不必要的多行冗长脚本，以降低人工审批与回滚风险。

### 5.2 缓存前缀稳定性门禁
* 改动必须严格落在静态 System Prompt 模板中，**严禁**引入每次请求变化的动态时间戳、随机数或会话级可变文本。
* 必须通过 `internal/server/ai/prefix_stability_test.go` 与 `internal/server/ai/skills_prefix_test.go` 全量校验。

---

## 6. 测试与验收门禁

1. **Go 后端全量竞态测试**：
   ```bash
   go test -race -count=1 ./internal/server/guard/... ./internal/guard/l3/... ./internal/server/ai/... ./internal/server/api/...
   ```
   全量绿灯，零数据竞态（DATA RACE）。
2. **安全与缓存专项回归**：
   * `internal/server/guard/` 新增 L1 规则正反对抗用例 100% 通过；
   * `internal/server/ai/prefix_stability_test.go` 与 `skills_prefix_test.go` 100% 通过；
   * `internal/server/ai/orchestrator_batch4_r09_test.go` 及 `expires_at` 快照/SSE 一致性单测 100% 通过。
3. **前端契约与构建核验**（若调整了 `useWorkbenchController.ts` 字段映射）：
   * `web/` 下 `npm test`、`APIS_TSX_LOADER_MODE=async npm test` 与 `npm run build` 全量通过。
4. **路径与影响面审查**：
   * `git diff --name-only` 确认改动严格收敛在 `internal/server/ai/`、`internal/server/api/`、`internal/server/guard/`（及按需的 `web/src/pages/workbench/useWorkbenchController.ts` 单行字段对齐），不触碰数据库迁移与 CI/Dockerfile。