# APIS v1.13.0 R2 独立红队安全复核与发版签发终审报告

## 1. 元信息表与最终签发裁决

| 项目 | 内容 |
| --- | --- |
| 审计对象 | APIS `main` @ `b1dd4a19caab91171262a2c3abf675e6508226e7`（R1 整改提交，工作树洁净） |
| 对比基线 | R1 报告 `docs/audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0.md`；原基线 `0c099bbae7d4a4583bbf1f41d80be3de0604b0ab` |
| 审计日期 | 2026-12-29（Asia/Shanghai） |
| 审计角色 | 独立零信任红队安全审计员（read-only challenge） |
| 隔离副本（探针） | WSL2 `/home/ookami/apis-audit-r2-b1dd4a1`（`/dev/sdd` ext4） |
| 隔离副本（纯净门禁） | WSL2 `/home/ookami/apis-audit-r2-b1dd4a1-gates`（由同一 `git archive HEAD` 导出，无探针文件） |
| 原仓库写入 | 仅本报告；写入前核验 `git status --short` 严格为空，HEAD 未变 |
| 工具链 | Go `go1.27.5-X:nodwarf5 linux/amd64`；Node `v22.24.0`；npm `10.9.9`；Chromium `159.0.8154.112`；Playwright `1.55.0` |
| 最终签发裁决 | **BLOCK — 不可签发 v1.13.0** |

> **最终签发裁决：BLOCK — 不可签发 v1.13.0。**
>
> R1 原始泄露样例、原始触控/倒计时/用量/越界探针大部分已回归通过，全部强制门禁在纯净副本的最终执行中均退出 0；但 R2 定向边界施压发现 **H-01（XML）与 H-02（PEM）仍有可复现的凭证泄漏残余**，另有 **3 项新增中危回归**（正常 URL 误脱敏、伪造 PEM 头二次复杂度 CPU 消耗、MaxInt64 用量事件持久化后毒化汇总查询）以及 **2 项新增低危残余**。按任务硬规则，任意未闭环 `H-*` 必须 `BLOCK`，故本次不能签发 v1.13.0。
>
> 首次全量 `-race` 在并发构建负载下曾出现一次既有子代理取消测试的时序失败（未出现 `DATA RACE`）；无并发负载下重跑全量 `-race` 退出 0，且该测试 `-count=20` 全通过，详见第 4.3 节观察项。

---

## 2. 隔离、基线与红线对齐实测

### 2.1 隔离纪律

- 原仓库启动前：`git status --short` 为空；`git rev-parse HEAD` 为 `b1dd4a19caab91171262a2c3abf675e6508226e7`；分支为 `main`。
- 探针副本与纯净门禁副本均由 `git archive --format=tar HEAD | tar -x -C <dir>` 导出，不复制原仓的 `.git`、探针文件或构建产物。
- 探针副本仅写入 `.audit/` 与 `r2_*` 探针测试文件；纯净门禁副本最终复核 `find ... -name 'r2_*' -o -name 'zz_r2*'` 为 **0 个文件**。
- 最终原仓库仅新增本报告，所有证据日志与截图保存在探针副本 `/home/ookami/apis-audit-r2-b1dd4a1/.audit/`。

### 2.2 基线与红线核查

| 核查项 | 实测命令 | 结果与关键输出 |
| --- | --- | --- |
| 禁改路径零变更 | `git diff --name-only v1.11.0...HEAD -- internal/protocol cmd/agent internal/agent internal/guard/l3 web/src/layouts/navConfig.ts` | **PASS（0 行，rc=0）** |
| R1 整改阶段零依赖变化 | `git diff --name-only 0c099bb...HEAD -- go.mod go.sum web/package.json` | **PASS（0 行，rc=0）** |
| 历史迁移零篡改 | `git diff --unified=2 v1.11.0...HEAD -- internal/server/store/migrations.go` | **PASS**：仅在原文件末尾 `@@ -811,4 +811,134 @@` 追加 `version: 19`（`019_log_attachments`）与 `version: 20`（`020_token_usage_ledger`），`1..18` 无删除/改写 hunk |
| R1 门禁脚本正证 | 纯净副本：`GIT_DIR=/mnt/d/GitHub/APIS/.git GIT_WORK_TREE=/home/ookami/apis-audit-r2-b1dd4a1-gates make security-regression` | **PASS（rc=0，46,757 ms）**；不再误报 `l1.go` 的 `--regexp` 字面量，见 `.audit/r2_m11_positive.log` |
| R1 门禁脚本反证 | 探针副本临时在已跟踪的 `internal/server/guard/engine.go` 追加 `import "regexp"` 与 `var _ = regexp.MustCompile`，运行 `GIT_DIR=... GIT_WORK_TREE=$PROBE make redline-audit` | **精准拦截（rc=2，66 ms）**：`engine.go:165:import "regexp"`、`engine.go:167:var _ = regexp.MustCompile`、`ERROR: regexp is forbidden in AST guard packages`；文件随后已恢复，见 `.audit/r2_m11_negative.log` |

---

## 3. R1 发现逐项关闭追踪表（27 项）

> 状态口径：原 R1 样例通过但同一发现类被 R2 新边界重新突破的，按“高危必须 100% 归零”的要求标记为 **OPEN**，并在第 5 节记录为 R2 新发现。

| 编号 | 原严重度 | 状态 | R2 实测证据 / 残余 |
| --- | --- | --- | --- |
| **H-01** | 高 | **OPEN** | 原 R1 全部配置键/JSON/YAML/XML 样例通过；R2 五路径 21 个泄露样例全部 0 泄露（`redaction_count=20`，21/21 secrets 未出现在 disk/download/preview/inline_hydration/inspect_tool，见 `.audit/r2_api_probe.log`）。但 **新增边界 `<password><wrap><![CDATA[...]]></wrap></password>` 与 `<password><inner>...</inner></password>` 仍原样泄漏**，见 R2-H-01 与 `.audit/r2_pem_short_xml_probe.log`、`.audit/r2_redact_probe.log`。 |
| **H-02** | 高 | **OPEN** | 完整/同行扁平/字面量 `\n`/未闭合/短行（8 字符以上）/头部空行等原 R1 样例全部通过；但 **任意短换行中的 4 字符全小写 base64 行会使状态机提前结束**，私钥体继续泄漏，见 R2-H-02 与 `.audit/r2_pem_short_xml_probe.log`。 |
| **H-03** | 高 | **CLOSED** | URI/JDBC 口令含未编码 `/`、`@`、`'` 的 Postgres/JDBC/Oracle/Redis 样例全部完整脱敏；五路径 0 泄露（`.audit/r2_api_probe.log`、`.audit/r2_redact_probe.log`）。正常 URL 误脱敏作为独立新增回归记入 R2-M-01，不改变原 H-03 口令泄漏已闭环。 |
| **H-04** | 高 | **CLOSED** | 16 种双向/不可见控制符与裸 CR 均触发 `isTruncated=true` / `truncationReason=control_chars`，展示层转义为可见 `\uXXXX` / `\r`，原始 `fullCommand` 保持未修改（`.audit/r2_controls_probe.log`）。真实 Chromium 四组合中 RLO 样例 `<pre>` 展示 `$ echo audit-ok \u202E; systemctl stop nginx #`，展开前批准按钮禁用；修改并批准请求体中仍为原始 U+202E，未发送字面量 `\u202E`（`.audit/r2_ui_probe_result.json`）。 |
| **M-01** | 中 | **CLOSED** | 历史窗口 `[2026-12-20T09:00:00Z, 2026-12-27T09:00:00Z]` 对齐为 `2026-12-20T00:00:00Z .. 2026-12-27T23:59:59.999Z`，`source=daily_rollup`，totals/series/top_sessions 均为 `3 req / 1110 tok`；相对 `7d` 为 `2 req / 250 tok` 四者一致（`.audit/r2_usage_probe.log`）。 |
| **M-02** | 中 | **CLOSED** | 共享内核已覆盖 Telegram bot path/raw token、飞书 hook、query `signature/key/sig`；五路径 0 泄露；`notify.RedactText` 与共享内核一致性测试 `TestM02_NotifyAndSharedRedactKernelParity` 通过（rc=0，2,116 ms，`.audit/r2_notify_parity.log`、`.audit/r2_api_probe.log`）。 |
| **M-03** | 中 | **CLOSED** | 旧冻结会话上传日志返回 `409 Conflict`，错误码 `legacy_session_log_unsupported`；拒绝后 `dirs 0→0`、`bytes 0→0`、`attachments 0→0`；普通文本消息 `202`，图片上传 `201` 均正常（`.audit/r2_api_probe.log`）。 |
| **M-04** | 中 | **CLOSED** | Fork 超全局配额返回 `507 storage_quota_exceeded`，`dirs 2→2`、`sessions 2→2`、`attachments 2→2`、`bytes 18480→18480`；单会话配额测试返回 `429 session_quota_exceeded`，`dirs 1→1`，无脏行与磁盘残留（`.audit/r2_api_probe.log`）。 |
| **M-05** | 中 | **CLOSED** | 真实 Chromium 375×812 浅/深色：`approval-batch-edit-*`、`approval-batch-jump-*`、`approval-batch-open-single-*`、4 个快捷拒绝标签、批量失败摘要关闭按钮、复选框外层 `label` 均为 **44px**；无小于 44px 热区（详情见第 4.2 节，`.audit/r2_ui_probe_result.json`）。 |
| **M-06** | 中 | **CLOSED** | 900ms 延迟切换 `24h` 时，加载态 KPI 为 `总 Token 消耗 -- / In -- / Out --`，请求数为 `-- / 加载中...`，无旧值；完成后显示 `111.1k`。首次全失败显示 `请求失败 (500)`、KPI `--`、`统计加载失败`，无全 0、无“上游 Usage 统计完整”（`.audit/r2_ui_probe_result.json` 的 `special.m06`；截图 `light-1440-m06-loading.png`、`light-1440-m06-first-failure.png`）。 |
| **M-07** | 中 | **CLOSED** | 12 行截断命令进入编辑态：textarea `rows=10`，修改并批准禁用且有编辑态展开控件；展开后可解锁；修改草稿追加第 13 行后展开态自动重置并重新禁用，再次展开后成功提交 `echo line-13-r2`，无交互死锁（`.audit/r2_ui_probe_result.json` 的 `m07Draft`）。 |
| **M-08** | 中 | **CLOSED** | `iostat 1 sda`、`iostat -xz 1 /dev/sda`、`iostat -- 1 sda`、`iostat 1 2 sda` 全部降级 `L2` 且 normal/auto 均需审批；`iostat -xz 1 3` 保持 `L1` 自动放行（`.audit/r2_guard_probe.log`）。 |
| **M-09** | 中 | **CLOSED** | 10 MiB 单行输入输出 32,768 字节、1 行、合法 UTF-8；`TotalAlloc` 增量 **366,048 B（0.35 MiB）**，较 R1 42.48 MiB 显著收敛（约 122 倍下降）；UTF-16LE/BE 与 GB18030 在 32 KiB 流边界无切碎；ANSI CSI/OSC-BEL/OSC-ST/charset 跨边界精确去除（`.audit/r2_attachments_probe.log`）。新发现的长前缀编码检测回归单独记为 R2-L-02。 |
| **M-10** | 中 | **CLOSED** | 纯净门禁副本无并发负载下 `go test -race -count=1 ./...` **rc=0，264,735 ms**；`go test -race -count=5 ./internal/server/ai -run TestLogInspectTool_EndToEndSuite` **rc=0，12,543 ms**；两份日志均无 `DATA RACE`。首次并发负载失败作为观察项 O-01 记录于第 4.3 节。 |
| **M-11** | 中 | **CLOSED** | 正证 `make security-regression` rc=0（46,757 ms）；反证在已跟踪 `guard/engine.go` 注入真实 `import "regexp"` 被精准拦截 rc=2（66 ms）；见第 2.2 节与 `.audit/r2_m11_*.log`。 |
| **M-12** | 中 | **CLOSED** | 保留 7 天、purge 1 条旧热事件后查询长窗口：`totals=2 req / 5100 tok`、`top_sessions=1 req / 100 tok`、`top_sessions_partial=true`、`retention=7`；24h 窗口内 `partial=false`。前端真实渲染 `明细仅保留近 7 天，排行榜仅统计热表窗口内会话`（`.audit/r2_usage_probe.log`、`.audit/r2_ui_probe_result.json`）。 |
| **L-01** | 低 | **CLOSED** | 正常 Fork 后 `RoleTool` 的 `Content` 与 `BlocksJSON` 均不再包含父 `attachment_id`，且包含克隆后的子 ID；`row_remap=true`（`.audit/r2_api_probe.log`）。 |
| **L-02** | 低 | **CLOSED** | Linux 实测 `Open` 文件符号链接/目录符号链接、`Save` 经符号链接会话目录/目标符号链接均返回 `ErrInvalidPath`，外部文件未被读出或改写；官方 `go test -race -v ./internal/server/attachments -run TestL02_` rc=0（1,531 ms，`.audit/r2_attachments_probe.log`、`.audit/r2_l02_gate.log`）。 |
| **L-03** | 低 | **OPEN** | 偏移 0 及短文本前缀（`junk line`）的 PDF/ELF/ZIP 均返回 `415`；但 **2 KiB 前缀 PDF、5 KiB 前缀 ELF/ZIP 仍返回 `201`**，窗口为 PDF 1 KiB、ELF/ZIP 4 KiB，见 R2-L-01 与 `.audit/r2_l03_http_probe.log`、`.audit/r2_attachments_probe.log`。 |
| **L-04** | 低 | **OPEN** | `NormalizeUsage(MaxInt)` 不再回绕（返回 `MaxInt`）；同批 MaxInt + 健康事件可持久化 2 条且 `write_failed_events=0`；但 **任意包含该事件的汇总查询随即报错**（热表 `SQL logic error: integer overflow (1)`；冷表 `Scan ... converting ... float64 ... to a int64: invalid syntax`），故 L-04 的极值毒化问题未完全闭环，升级记为 R2-M-03，见 `.audit/r2_usage_recorder_probe.log`。 |
| **L-05** | 低 | **CLOSED** | 10 条事件整批写失败：`persisted=0`、`write_errors=1`、`write_failed_events=10`；1 条负值毒事件 + 5 条健康事件：`persisted=5`、`write_errors=1`、`write_failed_events=1`（`.audit/r2_usage_recorder_probe.log`）。 |
| **L-06** | 低 | **CLOSED** | 注入浏览器 `Date.now = real - 30d` 后，明细请求复用 `summary.range.from` 与 `summary.range.to`，显式携带 `to`；`fromDelta=0ms`、`toDelta=0ms`、`eventsHasTo=true`（`.audit/r2_ui_probe_result.json` 的 `special.l06`）。 |
| **L-07** | 低 | **CLOSED** | 真实 375px 实测：`LogInspectCard` 行区间胶囊 44px；ChatComposer 重试/移除 44px；TokenUsageTab 会话/定时任务胶囊打开与清除、按会话筛选、事件会话/排障轨迹链接均 44px；桌面端按 `md:` 缩小，不误判（`.audit/r2_ui_probe_result.json`）。 |
| **L-08** | 低 | **CLOSED** | 服务端 `TestL08_ApprovalExpiresAtSubSecondPrecisionAligned`（`-race`）rc=0：`ExpiresAt` 解析结果与纳秒 deadline 完全相等。前端 Node 探针解析 `2026-12-28T12:10:00.987654321Z` 得 `1798459800987ms`，提前 988ms 时显示 `00:01` 且 `expired=false`，到期时 `expired=true`；浏览器四组合无时间解析页面错误（`.audit/r2_l08_server_probe.log`、`.audit/r2_l08_frontend_probe.log`、`.audit/r2_ui_probe_result.json`）。 |
| **L-09** | 低 | **CLOSED** | 16 种控制符及裸 CR 均触发强制展开；`sanitizeCommandForDisplay("echo ok\rmalicious")` 输出 `echo ok\\rmalicious`，原始 `fullCommand` 保留未修改（`.audit/r2_controls_probe.log`）。 |
| **L-10** | 低 | **CLOSED** | `jq -n 'include "rt111_leak"; rtleak'`、`import`、`modulemeta` 均降级 `L2` 并需 normal/auto 审批；`jq '.include'`、`jq '.env'` 仍为 `L1`（`.audit/r2_guard_probe.log`）。 |
| **L-11** | 低 | **CLOSED** | `ping -c 1 -W 2147483 192.0.2.1` 降级 `L2`；`ping -c 1 -W 5 127.0.0.1` 与 `-w 5` 保持 `L1`（`.audit/r2_guard_probe.log`）。 |

**R1 汇总：27 项中 `CLOSED` 23 项（H-03/H-04、M-01~M-12、L-01/L-02/L-05~L-11），`OPEN` 4 项（H-01、H-02、L-03、L-04）。**

---

## 4. 全量门禁与真实浏览器实测

### 4.1 纯净门禁副本结果表

> 以下最终结果均在 `/home/ookami/apis-audit-r2-b1dd4a1-gates` 执行；探针目录中的 `r2_*` 测试未进入该副本。

| # | 实际命令 | 退出码 | 耗时 | 结果与证据 |
| --- | --- | --- | --- | --- |
| 1 | `go vet ./...` | **0** | 8,005 ms | PASS（`.audit/r2_go_vet.log`） |
| 2a | `go test -race -count=1 ./...`（首次，与前端构建/浏览器准备并发） | **1** | 283,100 ms | FAIL：仅 `internal/server/ai` 的 `TestSubagentPhase2BSuite/P2B06_SessionAbortAndSingleCardCancelCascade` 报 `AbortSession did not cascade remote PGID cancellation`；无 `DATA RACE`，其余全部包 ok，见观察项 O-01 与 `.audit/r2_full_race.log` |
| 2b | `go test -race -count=1 ./...`（无并发负载重跑） | **0** | 264,735 ms | PASS；全部包 ok，无 `DATA RACE`（`.audit/r2_full_race_rerun.log`） |
| 2c | `go test -race -count=5 ./internal/server/ai -run 'TestLogInspectTool_EndToEndSuite'` | **0** | 12,543 ms | PASS（`.audit/r2_ai_race5.log`） |
| 3 | `make security-regression`（纯净副本，`GIT_DIR` 指原仓库对象库、`GIT_WORK_TREE` 指门禁副本） | **0** | 46,757 ms | PASS：redline-audit、安装脚本语法、全部 `TestSecurityRegression_*` 通过（`.audit/r2_m11_positive.log`） |
| 4a | `cd web && npx tsc --noEmit` | **0** | 11,122 ms | PASS（`.audit/r2_frontend_tsc.log`） |
| 4b | `cd web && npm test` | **0** | 2,718 ms | PASS：`tests 304 / suites 74 / pass 304 / fail 0`（`.audit/r2_frontend_test.log`） |
| 4c | `cd web && npm run build` | **0** | 15,250 ms | PASS：`dist/index.html`、`dist/assets/index-C4e8FLYf.css`、`dist/assets/index-DMJI7Wmw.js`（`.audit/r2_frontend_build.log`） |
| 5 | `CGO_ENABLED=0` 四目标静态交叉编译（agent + server `-tags embed_web` × `linux/amd64` + `linux/arm64`） | **0/0/0/0** | 690 / 662 / 4,697 / 5,364 ms | PASS：`file` 均为 `ELF ... statically linked`，`ldd` 均为 `not a dynamic executable`（`.audit/r2_cross_build_check.log`） |
| 6 | `go test -tags embed_web -count=1 -v ./web -run TestR2EmbeddedWebDistMatchesDisk`（临时测试，随后移除） | **0** | 281 ms | PASS：嵌入 FS 与磁盘 `web/dist` 3 文件路径/内容 SHA256 全匹配（`.audit/r2_embed_consistency.log`） |

### 4.2 真实 Chromium 四组合结果表

环境：探针副本最新 `web/dist` 嵌入的 Go 服务端（`127.0.0.1:18082`，真实 SQLite/附件目录；审批待办通过浏览器路由注入测试数据，`sess_r2_approval` 为真实数据库会话；无生产代码修改）。执行命令：`node .audit/r2_ui_probe.cjs`，退出码 **0**，耗时 **24,179 ms**，`pageErrors=[]`、`failures=[]`，截图 **30** 张（`.audit/screens/`）。

| 组合（主题/视口） | H-04 RLO 展示/批准门禁 | M-07 12 行编辑门禁 | M-05 批量热区 | L-07 日志/输入框/用量热区 | M-12 部分排行提示 |
| --- | --- | --- | --- | --- | --- |
| light / 1440×900 | PASS | PASS | PASS | PASS | PASS |
| dark / 1440×900 | PASS | PASS | PASS | PASS | PASS |
| light / 375×812 | PASS | PASS | PASS（全部 44px） | PASS（全部 44px） | PASS |
| dark / 375×812 | PASS | PASS | PASS（全部 44px） | PASS（全部 44px） | PASS |

关键浏览器证据：

- **H-04**：4 组合均输出 `preBefore="$ echo audit-ok \\u202E; systemctl stop nginx #"`、`disabledBefore=true`、`hasExpand=1`；展开后批准解锁；点击“修改并批准”请求体为 `{"action":"modify","modified_command":"echo audit-ok ‮; systemctl stop nginx #"}`，`rawCodePointPresent=true`、`literalEscapeSent=false`。截图：`{light,dark}-{1440,375}-h04-rlo-before.png` / `...-after.png`。
- **M-07**：4 组合均 `rows=10`、编辑态展开前禁用、草稿改动后展开态重置并重新禁用、再次展开后成功提交最后一行 `echo line-13-r2`（`.audit/r2_ui_probe_result.json` 的 `m07Draft`）。
- **M-05/L-07（375×812 浅/深色一致）**：批量修改/定位/前往单条确认 = `44px`；快捷拒绝 4 标签 = `44px`；批量失败摘要关闭按钮 = `44px`；复选框外层 label = `44×44`；LogInspectCard 行区间胶囊 = `44px`；ChatComposer 重试/移除 = `44×44`；TokenUsageTab 会话/定时任务胶囊打开与清除、按会话筛选、事件会话/排障轨迹链接 = `44px`。桌面端 `md:` 缩小值（24/28/20px）仅作为对照，不按移动端红线判定。
- **M-06（特殊故障注入，1440 light）**：初始 KPI `4.5k`；24h 900ms 延迟期间 `loadingKpi="总 Token 消耗\n--\nIn --\n·\nOut --"`、`loadingRequests="总请求数与覆盖率\n--\n加载中..."`、`loadingHasOldValue=false`；完成后 `111.1k`。首次全失败：`firstFailureKpi="... -- ..."`、`firstFailureRequests="... --\n统计加载失败"`、横幅 `请求失败 (500)`、无“上游 Usage 统计完整”，无全 0（`.audit/r2_ui_probe_result.json` 的 `special.m06`）。
- **L-06**：注入 `Date.now = real - 30d` 后摘要范围 `2026-12-22T00:00:00Z .. 2026-12-29T03:08:26.172135085Z`，明细请求 `from=2026-12-22T00%3A00%3A00Z&to=2026-12-29T03%3A08%3A26.172135085Z`，`fromDeltaMs=0`、`toDeltaMs=0`、`eventsHasTo=true`。
- **M-12 前端提示**：4 组合均显示 `明细仅保留近 7 天，排行榜仅统计热表窗口内会话`。

### 4.3 观察项 O-01（非独立分级缺陷，记录门禁稳定性）

- 首次在探针前端构建/浏览器准备并发进行时，全量 `-race` 在 `internal/server/ai/subagent_test.go:1226` 失败：`AbortSession did not cascade remote PGID cancellation`。该测试 runner 同时等待 `handle.Done()` 与 `runCtx.Done()`，并发负载下存在测试分支时序竞争可能；不是 `DATA RACE`。
- 该测试 `go test -race -count=20 ./internal/server/ai -run 'TestSubagentPhase2BSuite/P2B06_SessionAbortAndSingleCardCancelCascade'` **rc=0（17,959 ms）**；无并发负载全量 `-race` 重跑 **rc=0（264,735 ms）**。建议同步该测试断言与 runner 取消回调，避免 CI 负载抖动；本次不把它作为新增代码安全缺陷单独定级，但保留完整失败证据 `.audit/r2_full_race.log`。

### 4.4 产物 SHA256

#### 交叉编译二进制（门禁副本 `.gate/bin/`）

```text
9d0e3476113820d6581087f409bbab217931a29530933191392fc3d39d5c5ed9  apis-agent-linux-amd64
22dda49257628527c3853c377eecd6072caa1bca40c316b8850bc3b62c1faceb  apis-agent-linux-arm64
92d07c110b386697a3970f8f811e6138c8326430c954bf1ca121cd3ab1204909  apis-server-linux-amd64
09d5a03a47237a316ddf5e58f3d6b8aec675d897804b213976db6e095e7c94dd  apis-server-linux-arm64
```

#### `web/dist` 与 `go:embed` 一致性

```text
MATCH assets/index-C4e8FLYf.css d6a26962bcc746760fdc694a13a5987f98eff965910a36b5491618226e25e5cf
MATCH assets/index-DMJI7Wmw.js  6ca0dabbf2e3486079fb14307c7164894386f7219bae22ae5b5bc7d656cf6f7d
MATCH index.html                b766d1e664ba7ec7458e17c7c18f6a8bc19b01b537304f8009b2d619a8133085
```

---

## 5. R2 新增回归与边界施压发现

### 5.1 严重（C-*）

未发现新增独立 `C-*`（无未授权远程代码执行、认证绕过或跨租户越权证据）。

### 5.2 高危（H-*）

#### R2-H-01 [H] 敏感 XML 元素内嵌包装节点/CDATA 仍泄漏凭证（H-01 残余）

- **位置**：`internal/server/redact/redact.go:1175-1201`。当前仅处理“敏感元素正文为纯文本”或“正文仅包含一层 `<![CDATA[...]]>`”的情况；当敏感元素正文包含嵌套标签（`<wrap>`、`<value>` 等）时，`strings.Contains(rawBody, "<")` 使正文脱敏被跳过。
- **独立复现输出**（`.audit/r2_pem_short_xml_probe.log`、`.audit/r2_redact_probe.log`）：
  ```text
  input : <config><password><wrap><![CDATA[NestedWrapperR2Secret123]]></wrap></password></config>
  output: <config><password><wrap><![CDATA[NestedWrapperR2Secret123]]></wrap></password></config>
  count = 0
  input : <password><inner>NestedTagR2Secret123</inner></password>
  output: <password><inner>NestedTagR2Secret123</inner></password>
  ```
  直接 `<password><![CDATA[CdataR2Secret123]]></password>` 与原先 R1 样例仍能脱敏（对照通过）；但嵌套包装的实际 XML 配置（如 `<property name="password"><value>...</value></property>`）会原样落盘并进入 LLM/下载/预览/工具结果。
- **最小修复**：对敏感元素完整正文（包含任意深度嵌套标签、属性与 CDATA）进行递归/范围脱敏；混合内容采用 fail-closed，遇到敏感元素未闭合或结构不可判定时整体丢弃/替换正文；补充 `<property name="password"><value>...` 等回归样例。

#### R2-H-02 [H] 短换行全小写 Base64 行导致 PEM 状态机提前结束（H-02 残余）

- **位置**：`internal/server/redact/redact.go:494-500,510-549`；`isPEMBodyChunk` 对 4..7 字符行要求同时含大写/数字/符号，`abcd`、`efgh` 等全小写 base64 块被拒绝，`consumePEMMultilineBlock` 随即停止。
- **独立复现输出**（`.audit/r2_pem_short_xml_probe.log`）：
  ```text
  input : "-----BEGIN RSA PRIVATE KEY-----\nMIIE\nabcd\nefgh\nijkl\nmnop\n"
  output: "[REDACTED_PRIVATE_KEY]\nabcd\nefgh\nijkl\nmnop\n"
  count = 1
  ```
  首行 `MIIE` 被接受后，后续短行全小写 base64 块全部保留；私钥正文仍可穿透磁盘原件、下载、`/preview`、内联水合与 `inspect_log_attachment`。R1 短行样例只覆盖 8 字符以上或含大写/数字的块，未覆盖任意短换行。
- **最小修复**：从 `BEGIN ... PRIVATE KEY` 起使用单一线性状态机一直消费到匹配 `END ... PRIVATE KEY` 或明确安全的日志边界；不再以行内容启发式决定私钥正文是否继续，遇到不明确行应 fail-closed 到 EOF/边界，并对 4 字符、全小写、空行、截断等换行组合做 fuzz/回归。

### 5.3 中危（M-*）

#### R2-M-01 [M] 无点号主机的正常 HTTP URL 含路径 `@` 时被误脱敏

- **位置**：`internal/server/redact/redact.go:621-625,674-688`。`looksLikeHostPortPath` 仅在 `user` 包含 `.` 或等于 `localhost` 时跳过 HTTP(S) 误报；`host` 这类合法无点号主机不满足条件，路径中的 `alice@example.com` 被当成 userinfo 脱敏。
- **独立复现输出**（`.audit/r2_redact_probe.log`）：
  ```text
  input : https://host:8443/api/users/alice@example.com
  output: https://host:[REDACTED]@example.com
  count = 1
  嵌入 XML: <config>...<endpoint>https://host:[REDACTED]@example.com</endpoint></config>
  ```
  对照正常字段 `max_tokens=4096`、`prompt_tokens=1200`、`cache_read_tokens=800`、`password_length=16` 均 `count=0`。
- **影响**：正常排障日志历史、下载内容和 LLM 上下文被破坏，审计可读性与排障准确性下降；不是凭据泄漏，但属于 H-03 修复引入的明确误报回归。
- **最小修复**：HTTP(S) URL 不可用“主机是否含点号”判断；按 URL authority 语法解析，在 authority 结束后的 path/query 中出现的 `@` 不得作为 userinfo；仅当 `//` 后、首个 `/ ? #` 之前存在 `user:pass@host` 结构才脱敏。

#### R2-M-02 [M] 海量伪造 `-----BEGIN PRIVATE KEY-----` 头触发二次复杂度 CPU 消耗

- **位置**：`internal/server/redact/redact.go:231-254,333-338`。`consumePEMInlineBody` 对每个 `BEGIN` 头调用 `rePEMPrivateKeyEnd.FindStringIndex(s[start:])` 搜索整个剩余后缀；在无 `END` 的伪造头重复输入上，每个头都扫描近全长后缀，形成 O(n²)。
- **独立实测扩容数据**（`.audit/r2_redact_scale_probe.log`）：
  ```text
  headers=5,000   bytes=135,000   duration=118.57 ms
  headers=10,000  bytes=270,000   duration=352.13 ms
  headers=20,000  bytes=540,000   duration=1,177.79 ms
  headers=40,000  bytes=1,080,000 duration=4,415.62 ms
  headers=100,000 bytes=2,700,000 duration=26,467.65 ms
  ```
  数据翻倍耗时约 3.3–3.8 倍，明显非线性；2.7 MiB 已耗时 26.47 秒，10 MiB 上传上限下可造成分钟级 CPU 占用，并可与上传并发叠加形成认证用户 DoS（未发现 panic/死循环）。
- **最小修复**：将 PEM 扫描改为单次前向线性状态机，或预先线性定位所有 `END` 边界/缓存最近结束位置，禁止每个 `BEGIN` 头重新搜索剩余后缀；增加 10 MiB 下线性时间上限与 fuzz/基准回归。

#### R2-M-03 [M] MaxInt64 用量事件持久化后毒化汇总查询与永久日表（L-04 残余）

- **位置**：`internal/server/ai/usage/normalize.go:27-70`、`internal/server/store/sqlite_token_usage.go:129-132,208-220` 及 `QuerySummary` 聚合读取。
- **独立复现输出**（`.audit/r2_usage_recorder_probe.log`）：
  ```text
  R2_L04_NORMALIZE total_input=9223372036854775807 total_tokens=9223372036854775807
  R2_L04_MAXINT_BATCH persisted=2 health_write_errors=0 health_write_failed_events=0 health_dropped=0
  R2_L04_SUMMARY_HOT  error=query token usage summary (events totals): SQL logic error: integer overflow (1)
  R2_L04_SUMMARY_COLD error=query token usage summary (daily totals): sql: Scan error on column index 6, name "COALESCE(SUM(uncached_input_tokens), 0)": converting driver.Value type float64 ("9.223372036854776e+18") to a int64: invalid syntax
  ```
  同批 MaxInt + 健康事件均成功持久化（饱和未回绕、健康事件未丢、`write_failed_events=0` 准确），但随后包含该日/该过滤窗口的热表与日表汇总查询全部报错；日表是永久聚合，Retention GC 清理热事件后也不会自愈。
- **最小修复**：为 token 单字段与聚合设置业务上限（远小于 MaxInt）或拒绝/隔离溢出事件；SQL 聚合使用受控饱和/上限，并在读取层防御 REAL/溢出结果；补充“MaxInt 事件 + 健康事件同批写入后再读 summary（热/冷两条路径）”测试。

### 5.4 低危（L-*）与观察

#### R2-L-01 [L] 较长文本前缀的 PDF/ELF/ZIP 仍绕过二进制准入（L-03 残余）

- **位置**：`internal/server/attachments/validate_log.go:768-788`：PDF 仅扫描前 1 KiB，ELF/ZIP 仅扫描前 4 KiB。
- **独立 HTTP 复现**（`.audit/r2_l03_http_probe.log`、`.audit/r2_attachments_probe.log`）：
  ```text
  pdf_text_prefix  "junk line before header\n%PDF-1.7..."  -> 415
  elf_text_prefix  "junk line\n\x7fELF..."                  -> 415
  zip_text_prefix  "junk line\nPK\x03\x04..."               -> 415
  pdf_2KB_prefix   "A"*2048 + "\n%PDF-1.7\n"                -> 201
  elf_5KB_prefix   "A"*5000 + "\n\x7fELFrest\n"             -> 201
  zip_5KB_prefix   "A"*5000 + "\nPK\x03\x04rest\n"          -> 201
  ```
- **影响**：短文本前缀样例已修复，但更长前缀仍把二进制/归档伪装成纯文本日志；不构成执行/XSS，属于准入策略残余。建议在流式扫描中保留有限重叠窗口并覆盖常见较大窗口（例如 PDF/ELF/ZIP 至少按 R1 建议扩展到 64 KiB），或对全文流式签名窗口分类。

#### R2-L-02 [L] ASCII 前缀超过 64 KiB 的合法 GB18030 日志被误判为非法 UTF-8

- **位置**：`internal/server/attachments/validate_log.go:38,166-197,288-302,641-643`：编码探测固定只读前 64 KiB `head`；当前缀全为 ASCII 时判定为 UTF-8 快速路径，后续遇到 GB18030 非 UTF-8 字节时在严格解码阶段报错，未回退到 GB18030。
- **独立复现输出**（`.audit/r2_attachments_probe.log`）：
  ```text
  32 KiB 边界 UTF-16LE/BE、GB18030 均 normalized_ok=true（正常）；
  70000 字节 ASCII 前缀 + GB18030 "中文\n"：
    error=invalid UTF-8 bytes in log payload: attachments: unsupported or invalid image media type
  ```
- **影响**：合法长 ASCII 头部 + 中文内容的 GB18030 日志被 415 拒绝，属于 M-09 流式重构等价性回归；未发现内存放大或乱码切碎。建议在检测样本边界保持流式重叠，或在严格 UTF-8 失败时对仍未消费的内容做 GB18030 回退/分段重分类，并增加 >64 KiB 前缀测试。

#### 观察（不单独定级）

- 未闭合 JSON 引号输入 `{"password":"UnclosedR2SecretValue1234567890` 无 panic/死循环（0.05 ms），但 `count=0` 且内容不脱敏；建议畸形结构化文本也尽量 fail-closed。
- 超长无换行 YAML 行（256 KiB→2 MiB）耗时 `333.64 / 739.16 / 1,316.04 / 2,578.66 ms`，呈近似线性；无 panic/死循环（`.audit/r2_redact_scale_probe.log`）。
- 直接 `<password><![CDATA[CdataR2Secret123]]></password>` 正常脱敏，真正缺口为敏感元素内的嵌套包装节点（R2-H-01）。

---

## 6. 修复与复验建议（阻断项优先）

1. **必须阻断**：修复 R2-H-01（敏感 XML 元素递归/嵌套正文 fail-closed）与 R2-H-02（PEM 任意短换行/状态机边界），并重新在 `git archive` 新副本执行五路径、全部 R1 样例与 R2 新边界。
2. **必须阻断**：修复 R2-M-01（HTTP URL 误报）、R2-M-02（PEM 伪造头二次复杂度）、R2-M-03（MaxInt 事件后的热/冷汇总溢出），并补充同批写入后读取、长 URL、伪造头 10 MiB 基准。
3. **发布前建议**：R2-L-01 扩大/流式化魔法头窗口；R2-L-02 修复 64 KiB 后 GB18030 回退；同步 O-01 子代理取消测试的时序断言，确保 CI 稳定。
4. **复验门禁**：修复后重新执行 `go vet ./...`、无并发负载全量 `go test -race -count=1 ./...`、`go test -race -count=5 ./internal/server/ai -run TestLogInspectTool_EndToEndSuite`、`make security-regression`、前端 `tsc/test/build`、四目标静态交叉编译、embed SHA256 与四组合 Chromium 矩阵；任何 `H-*` 未闭环或任一强制门禁失败仍必须 `BLOCK`。

---

## 7. 审计结论

本报告依据当前已提交且工作树洁净的 `b1dd4a19caab91171262a2c3abf675e6508226e7` 实测结果签发；未修改原仓库业务代码、测试或配置，未对未提交变更作推断。

**最终签发裁决：BLOCK — 不可签发 v1.13.0。**
