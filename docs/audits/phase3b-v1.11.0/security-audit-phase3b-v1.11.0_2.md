# APIS Phase 3B（v1.11.0）二轮定点复审与签发裁决报告

| 项目 | 内容 |
|---|---|
| 审计日期 | 2026-12-27 |
| 审计对象 | 当前最新已提交干净 `HEAD` = `d41dca69509955341eb473b45b6bd9206da88379`（父提交 `9952e9f`） |
| 目标版本 | v1.11.0（Session Fork 与工作台诊断抽屉） |
| 一轮基线 | `9952e9fe084b37a1bb2dc2b547fd8d4dff662370` |
| 审计依据 | [一轮红队审计报告](security-audit-phase3b-v1.11.0.md)、[设计文档 §10 整改记录](../../designs/design-phase3b-fork-diagnostics.md#L202-L227)、[AGENTS.md](../../../AGENTS.md) |
| 审计方式 | 只读审计；全部门禁与对抗探针在 `git archive HEAD` 导出的 WSL2 Linux ext4 隔离副本执行 |
| 报告写入前工作树 | `git status --short` 为空（0 行） |
| 隔离副本 | `/home/ookami/apis-audit-phase3b-r2-d41dca6`（ext4，600 个归档文件） |
| **终审签发裁决** | **PASS — 可签发 v1.11.0** |

> 一轮报告全部 **6/6** 发现项（H-01、H-02、M-01、M-02、L-01、L-02）均已闭合；P3B-01 ～ P3B-08 **8/8** 全部闭合；二轮独立探针与全量门禁未发现新增可复现安全缺陷。

## 1. 审计范围与方法

- 审计对象仅限已提交的干净 `HEAD`，未审查或依赖原仓库未提交工作树；审计期间未修改任何业务代码。
- 通过 `git archive HEAD` 将提交树导出到 WSL2 rootfs ext4 隔离副本，所有 Go 竞态测试、独立对抗探针、前端测试/构建、StrictMode 浏览器实测、静态交叉编译与内嵌资源哈希核验均在该副本执行。
- 原仓库仅在审计结束后新增本报告文档；写入本报告前 `git status --short` 为 **0 行**。
- 独立审计探针仅注入隔离副本（`internal/server/api/audit_r2_probe_test.go`、`web/audit_r2_embed_probe_test.go`）及审计脚本目录，未回写仓库，未改变任何生产源码或测试基线。
- 工具链：WSL2 Arch Linux；`go1.27.5 linux/amd64`；Node `v22.24.0` / npm `10.9.9`；Chromium `159.0.8154.112` Headless + Playwright `1.55.0`。

## 2. 干净基线、禁改路径与静态红线

| 核查项 | 实测结果 |
|---|---|
| `HEAD` 与工作树 | `HEAD = d41dca69509955341eb473b45b6bd9206da88379`；报告写入前 `git status --short` **0 行** |
| 报告与设计文档纳入 `HEAD` | `docs/security-audit-phase3b-v1.11.0.md`、`docs/design-phase3b-fork-diagnostics.md`（含 §10）均存在于 `HEAD` 树 |
| 全部禁改路径相对 `v1.10.0` | `go.mod`、`go.sum`、`internal/protocol/`、`cmd/agent/`、`internal/agent/`、`internal/guard/l3/`、`internal/server/ai/prefix_stability_test.go`：`git diff --name-only v1.10.0..HEAD` **0 行** |
| `migrations.go` 相对一轮基线 `9952e9f` | `git diff --name-only 9952e9f..HEAD -- internal/server/store/migrations.go` **0 行** |
| `guard` 禁 `regexp` | `internal/server/guard/`、`internal/guard/` **0 命中** |
| `relay` 非测试代码禁 `crypto/tls` / `net/http` | `internal/agent/relay/*_test.go` 之外 **0 命中** |
| `web/src` 禁 `dangerouslySetInnerHTML` | **0 命中** |
| Phase 3B 改动 `.tsx` 的 `sm:min-h` | 7 个改动 `.tsx` 文件（`WorkbenchPage.tsx`、`ChatStream.tsx`、`ForkSessionModal.tsx`、`SessionDiagnosticsDrawer.tsx`、`SessionSidebar.tsx`、`ToolCallGroup.tsx`、`WorkbenchTopBar.tsx`）合计 **0 命中** |

## 3. 一轮 6 项发现的同款对抗探针复测

### 3.1 H-01｜全前缀工具调用边界完整性（P3B-01）

**状态：闭合。**

实现复核：

- [fork.go](../../../internal/server/ai/fork.go#L84-L129) 已取消 `i == boundaryIdx` 局部校验，对 `0..boundaryIdx` 每条 `assistant`/`tool` 消息无条件校验：拒绝重复声明 `tool_call_id`、缺失 ID（含 `blocks_json` 空 ID `tool_result`）、引用未声明 ID、对已闭环 ID 重复提交结果；孤立或重复结果会污染该消息及之后所有边界并返回 `ErrInvalidForkBoundary`。
- 前端 [sessionForkHelpers.ts](../../../web/src/pages/workbench/sessionForkHelpers.ts#L319-L408) 已同步使用单调 `prefixTainted`，与后端保持 fail-closed 语义。

隔离副本独立 API 探针实测：

```text
PROBE_H01_ORPHAN at=409/INVALID_FORK_BOUNDARY later_user=409/INVALID_FORK_BOUNDARY sessions_unchanged=true
PROBE_H01_DUP valid=201 duplicate=409/INVALID_FORK_BOUNDARY later_user=409/INVALID_FORK_BOUNDARY sessions_unchanged=true
PROBE_H01_DUP_ASST at_asst=409/INVALID_FORK_BOUNDARY at_tool=409/INVALID_FORK_BOUNDARY at_user=409/INVALID_FORK_BOUNDARY
PROBE_H01_EMPTY_BLOCK at_tool=409/INVALID_FORK_BOUNDARY later_user=409/INVALID_FORK_BOUNDARY
PROBE_H01_BLOCKS_ONLY assistant=409/INVALID_FORK_BOUNDARY intermediate=409/INVALID_FORK_BOUNDARY final=201
```

结论：孤立 `tool` 后追加普通 `user`、重复闭环 `tool`、`assistant` 重复声明相同 ID、`blocks_json` 空 ID `tool_result` 均确定性返回 **409 `INVALID_FORK_BOUNDARY`**；合法首次闭环与 `blocks_json`-only 最终闭环仍返回 **201**，失败尝试未持久化新会话。

### 3.2 H-02｜会话级双层原子围栏消除运行态 TOCTOU（P3B-01）

**状态：闭合。**

实现复核：

- [orchestrator.go](../../../internal/server/ai/orchestrator.go#L2938-L3018) 的 `AcquireForkGuard` 在 `o.mu` 短锁内按「`o.pending` 待审批优先 → `activeRuns` 活跃运行」顺序原子判定并递增 `forkingSessions` 计数，随后立即释放锁；返回 `sync.Once` 保护的幂等 release。`acquireSessionRun` 在同一 `o.mu` 下检查 `forkingSessions[sessionID] > 0`，确定性返回 `ErrSessionForking`。
- [sessions.go](../../../internal/server/api/sessions.go#L1256-L1364) 的 `acquireSessionForkFence` 在 `runsMu` 短锁内检查 `closing`、`sessionRuns` 后递增 API 层 `forkingSessions` 并立即释锁；`tryStartAsyncSessionRun`、`reserveAsyncSessionSlot` 及 `ReserveSessionRun` 路径在围栏激活期间确定性拒绝新运行，handler 映射为 HTTP **409**。
- [session_fork.go](../../../internal/server/api/session_fork.go#L710-L789) 在磁盘附件克隆后、DB pending 复核与 `ForkSession` 提交前获取 API + Orchestrator 双层围栏，`defer` 释放；未持有 `o.mu`/`runsMu` 跨越磁盘 I/O、`WithTx` 或 `ForkSession`。任何失败分支均由 `defer DeleteSessionDir` 清理已克隆附件。

隔离副本独立竞态探针实测：

```text
PROBE_H02_COMMIT fork=201 run_in_window=ErrSessionForking reserve_in_window=ErrSessionForking http_in_window=409 llm_during_fork=0 precloned_files=1 dirs_after=[sess_a3e2993615a6a497fb45 sess_r2_commit] orphans=0 post_fork_run_ok=true
PROBE_H02_PREFENCE fork=409/SESSION_RUNNING_CANNOT_FORK orphan_dirs=0 llm_calls_at_conflict=1 post_conflict_run_ok=true total_llm_calls=2
```

结论：

- 在真实 `ForkSession` 提交窗口内并发发起 `RunTurn` / `ReserveSessionRun` 均立即返回 `ErrSessionForking`（未阻塞，证明短锁已释放），HTTP `POST /messages` 返回 **409**，LLM 调用 **0 次**；分叉原子提交 **201**，不再出现活跃 LLM run 与分叉同时成功的状态。
- 围栏释放后 `RunTurn` 正常恢复执行；分叉成功时磁盘仅保留源会话与新分支目录，失败竞态分支 **0 孤儿**。
- 反向竞态中并发 `RunTurn` 先于围栏进入 LLM，分叉确定性返回 **409 `SESSION_RUNNING_CANNOT_FORK`**，清理后 **0 孤儿**，活跃运行结束后后续 `RunTurn` 正常恢复。

### 3.3 M-01｜React StrictMode 生命周期兼容（P3B-08）

**状态：闭合。**

实现复核：

- [sessionForkHelpers.ts](../../../web/src/pages/workbench/sessionForkHelpers.ts#L501-L519) 新增 `mountLatestRequestGuard`，每次 effect setup 创建全新 guard 并同步恢复 live refs；cleanup 仅 dispose 当次 guard。最终真实卸载后 guard 仍永久保持 disposed 状态，后续 `start()` 返回 `seq=-1` 与已 abort 信号。
- [ForkSessionModal.tsx](../../../web/src/pages/workbench/components/ForkSessionModal.tsx#L74-L93) 与 [SessionDiagnosticsDrawer.tsx](../../../web/src/pages/workbench/components/SessionDiagnosticsDrawer.tsx#L114-L137) 均通过该 helper 管理生命周期。

Vite dev server（`main.tsx` 启用 `StrictMode`，源码资源 `/src/main.tsx` 已加载）下 Chromium Headless 实测：

- 打开 `SessionDiagnosticsDrawer` 后四区块全部加载数据并可见：缓存/上下文 289 字符、命令画像 826 字符、Subagent 154 字符、分叉谱系 52 字符；慢命令行 7 条、Subagent 行 1 条；无 loading 残留、无错误横幅；点击刷新后四区块仍完整。
- 打开 `ForkSessionModal` 并提交分叉：弹窗关闭，URL 从 `...session=sess_demo_nginx` 跳转到 `...session=sess_demo_fork_1798363941742`，新分支标题可见。
- 全程 `consoleErrors=[]`、`pageErrors=[]`。
- 独立前端 helper 探针：StrictMode `setup → cleanup → setup` 重建 guard，旧 guard 的请求被拒；最终真实卸载后永久 dispose。

### 3.4 M-02｜复盘简报凭据脱敏（P3B-08 / 设计 §2.7）

**状态：闭合。**

实现复核：[sessionForkHelpers.ts](../../../web/src/pages/workbench/sessionForkHelpers.ts#L628-L683) 新增 `redactDiagnosticsSensitiveText`，在 Markdown 转义与截断前覆盖 `Authorization Bearer/Basic`、独立 Bearer/Basic、`apis_st_`、`sk-`、GitHub/GitLab/Google/AWS/Slack token、JWT、URL userinfo 与敏感 query、CLI 敏感参数、环境变量键值赋值及 PEM 私钥片段。

独立 Node 探针使用一轮同款合成敏感数据（含 `curl -H "Authorization: Bearer apis_st_SECRET_PROBE_123" https://example.invalid`、`debug with API_KEY=sk-live-SECRET_OBJECTIVE_456`、URL query token、JWT、CLI `--password` 等）调用 `buildDiagnosticsMarkdownReport`：

```text
PROBE_M02_LEAKS=0 REDACTED=true RAW_HTML=false MD_ESCAPING=true
```

- 21 个敏感明文串（含标题、慢命令、Subagent objective、父子分支标题）全部未出现在输出中；
- 保留 `[REDACTED]` 标记；`<img ...>` 不形成原始 HTML，输出中已转义为 `\<img ...\>`；
- Markdown 表格竖线、星号、方括号、下划线等转义无退化，表格行结构完整。

### 3.5 L-01｜前后端 `blocks_json` 解析对齐（P3B-01）

**状态：闭合。**

- 前端 `analyzeForkBoundaries` 优先解析 `blocks_json` 中的 `tool_call` / `tool_result` 块，仅在缺失或无对应块时回退 `tool_calls_json` / `tool_call_id`；与后端 [fork.go](../../../internal/server/ai/fork.go#L222-L311) 语义一致。
- 独立前端探针覆盖：孤立 tool 前缀污染、重复闭环结果、重复 assistant 工具声明、空 ID `tool_result` 块、`blocks_json`-only 工具批处理及异常 blocks 回退，全部断言通过。

```text
PROBE_H01_L01_FRONTEND orphan_taints=true dup_closed_taints=true dup_assistant_taints=true empty_block_taints=true blocks_first=true fallback=true
```

### 3.6 L-02｜内核级附件防跟随（P3B-04 加固）

**状态：闭合。**

实现复核：[session_fork.go](../../../internal/server/api/session_fork.go#L234-L337) 的 `openSafeLocalSourceAttachment` 使用标准库 `os.OpenRoot(realRoot)`，逐级 `root.Lstat` 拒绝符号链接与非目录/非常规文件，`root.Open(relPath)` 严格相对根目录打开，并复核 `f.Stat().Mode().IsRegular()` 与 `os.SameFile(lstatInfo, fstatInfo)`。

隔离副本独立探针实测：

```text
PROBE_L02_DIRLINK status=400 code=INVALID_ATTACHMENT_PATH entries_unchanged=true orphans=0 entries=[r2_outside_dir_link sess_r2_dirlink]
PROBE_L02_FILELINK status=400 code=INVALID_ATTACHMENT_PATH direct_open=symlink detected in attachment file: api: unsafe source attachment path orphans=0
PROBE_L02_TRAVERSAL status=400 code=INVALID_ATTACHMENT_PATH direct_open=storage key "../r2_outside_secret.png" contains traversal segment: api: unsafe source attachment path orphans=0
PROBE_L02_OVERSIZE status=422 code=FORK_ATTACHMENT_LIMIT_EXCEEDED orphan_dirs=0
```

结论：目录符号链接、文件符号链接、`../` 路径穿越均返回 **400 `INVALID_ATTACHMENT_PATH`**；51 张附件与伪造 DB 小尺寸但物理 102 MiB 均返回 **422 `FORK_ATTACHMENT_LIMIT_EXCEEDED`**；所有失败分支 **0 孤儿目录**，预置目录条目保持不变。

## 4. P3B-01 ～ P3B-08 闭合矩阵

| 门禁 | 状态 | 实测结论与关键证据 |
|---|---|---|
| **P3B-01** 边界原子性与运行态互斥 | **闭合** | H-01 全前缀污染/重复闭环/重复声明/空块 ID 全部 409；H-02 双层围栏在提交窗口阻断 RunTurn/Reserve/HTTP messages 且 LLM 0 调用，释放后恢复；`TestValidateForkBoundary*`、`TestSecurity_P3B01`、`TestSecurity_H01`、`TestSecurity_H02` 在 `-race -count=10` 下全部通过。 |
| **P3B-02** 安全态不继承与审计账本零污染 | **闭合** | 全量 Go 门禁通过；`TestSecurity_P3B02_ZeroAutoModeCarryoverAndImmutableAuditLedger` PASS；零审计账本新增、安全态重置断言通过。 |
| **P3B-03** Rollup 一致性与回溯防泄露 | **闭合** | `TestComputeForkSnapshotState`、`TestSecurity_P3B03_SnapshotRollupRemapAndBacktrackNoLeak` PASS；10 次竞态复测通过。 |
| **P3B-04** 附件两阶段克隆与零孤儿 | **闭合** | L-02 独立探针（目录/文件符号链接、`../`、102 MiB、0 孤儿）全部通过；`TestSecurity_P3B04_AttachmentSecurityIsolationAndZeroOrphans` PASS；事务失败清理、源文件缺失降级与删源后独立存活均 PASS。 |
| **P3B-05** Migration 018、谱系与 FTS5 | **闭合** | `migrations.go` 相对 `9952e9f` 零改动；`TestMigration018_P3B05_UpgradeLineageDeleteAndFTS5`、`TestSecurity_P3B05_LineageRetentionAndFTS5ThroughAPI` PASS。 |
| **P3B-06** 单快照只读诊断 | **闭合** | 全量 Go 门禁及 10 次定向复测通过；`TestSecurity_P3B06_DiagnosticsSnapshotConsistencyAndMetrics` PASS；单次 `WithReadTx`、零写库副作用与指标计算断言通过。 |
| **P3B-07** 路由域隔离与输入校验 | **闭合** | 全量 Go 门禁通过；`TestSecurity_P3B07_RouteDomainIsolationAndInputValidation` PASS；Service Token 403、标题/控制字符/长度校验与缺省标题 UTF-8 截断 PASS。 |
| **P3B-08** 前端竞态、触控底线与安全转义 | **闭合** | M-01/M-02 独立探针与浏览器实测通过；`npm test` **235/235 PASS**；StrictMode dev 与生产 640/767px 实测 0 控制台/页面错误；触控热区与 Esc 分层退栈无回归。 |

## 5. 最终全量门禁复测

| 门禁 | 结果 |
|---|---|
| WSL2 ext4 `go test -race -count=1 ./...` | **27 个包 PASS，0 FAIL，0 DATA RACE** |
| WSL2 ext4 `go test -race -count=10 -run 'TestValidateForkBoundary\|TestComputeForkSnapshotState\|TestSecurity_P3B\|TestSecurity_H01\|TestSecurity_H02' ./internal/server/ai/... ./internal/server/api/...` | **PASS**：`internal/server/ai` 1.313s，`internal/server/api` 147.640s；0 FAIL / 0 DATA RACE |
| `cd web && npm test` | **235/235 PASS，61 suites，0 FAIL，0 skipped** |
| `cd web && npm run build` | `tsc --noEmit && vite build` **PASS**；2026 modules transformed；`web/dist` 产出 3 个文件 |
| Vite dev（StrictMode 开启）Chromium Headless | 诊断抽屉四区块完整加载并刷新，分叉弹窗提交成功关闭并跳转；**0 控制台/页面错误** |
| 生产构建 640px / 767px 触控与 Esc 分层 | 两视口 `document.scrollWidth == innerWidth`（640 / 767），无水平溢出；诊断顶部入口、复制、刷新、关闭、全部慢命令、Subagent、分叉标题/提交/取消/关闭均 **≥44px**（慢命令 44px，Subagent 90px）；首次 Esc 仅关闭 z-50 快照并保留诊断抽屉，第二次 Esc 关闭诊断；分叉弹窗 Esc 正常关闭；**0 控制台/页面错误** |
| `CGO_ENABLED=0 go build -tags embed_web ./cmd/server` | **PASS**，x86-64 静态 ELF，`ldd` = `not a dynamic executable` |
| `CGO_ENABLED=0 go build ./cmd/agent`（含 `linux/amd64` 与 `linux/arm64`） | **全部 PASS**；native、linux/amd64、linux/arm64 均为静态 ELF，`ldd` = `not a dynamic executable` |
| `web/dist` 与内嵌 FS 逐文件 SHA-256 | **DIST_FILES=3，EMBED_FILES=3，MISMATCH=0**；`index.html` `3b5b1e8c...`、CSS `2a42e49b...`、JS `5c02d257...` 内嵌与磁盘全部一致 |

## 6. 补充说明

- 本轮复核未发现新的可复现安全缺陷；一轮报告 H-01、H-02、M-01、M-02、L-01、L-02 均已由代码复核、独立探针、浏览器实测和自动化回归共同验证。
- 全量 Go 门禁在注入审计探针前的干净 `HEAD` 归档副本执行；定向 10 次竞态门禁在注入探针的副本执行且未放宽任何断言。原仓库业务文件和既有测试未发生改动。
- `web/package.json` 已补充 `"engines": { "node": ">=22.18.0" }`，本轮使用 Node 22.24.0 执行，231 项历史前端测试已扩展至 235 项并全部通过。

## 7. 最终结论

**PASS — 可签发 v1.11.0。**

- 一轮发现项闭合：**6/6**；
- P3B-01 ～ P3B-08 闭合：**8/8**；
- 二轮新增阻断/高危/中危/低危发现项：**0**；
- 全量 Go 竞态、10 次定向竞态、前端 235 项测试与生产构建、StrictMode 浏览器实测、640/767px 触控与 Esc 分层、静态编译及内嵌资源 SHA-256 全部通过。

建议按既定发布流程将本报告与 v1.11.0 产物纳入签发归档。
