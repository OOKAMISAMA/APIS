# APIS v1.13.0 R3 独立红队安全复核与发版签发终审报告

## 1. 元信息表与最终签发裁决

| 项目 | 内容 |
| --- | --- |
| 审计对象 | APIS `main` @ `fecf08ded745ef7d96fbc83c43effd02f9293dac`（R2 收口提交，审计前后工作树洁净） |
| 对比基线 | R2 报告 `docs/audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r2.md`；提交基线 `b1dd4a19caab91171262a2c3abf675e6508226e7` |
| 审计日期 | 2026-12-29（Asia/Shanghai） |
| 审计角色 | 独立零信任红队安全审计员（read-only challenge） |
| 隔离副本（探针） | WSL2 `/home/ookami/apis-audit-r3-fecf08d`（`/dev/sdd` ext4，`git archive HEAD` 导出，654 个跟踪文件） |
| 隔离副本（纯净门禁） | WSL2 `/home/ookami/apis-audit-r3-fecf08d-gates`（同一归档 `cp -a` 导出，未写入探针文件） |
| 原仓库写入 | 仅本报告；写入前 `git status --short` 严格为空，`HEAD` 未变 |
| 工具链 | Go `go1.27.5-X:nodwarf5 linux/amd64`；Node `v22.24.0`；npm `10.9.9` |
| 最终签发裁决 | **BLOCK — 不可签发 v1.13.0** |

> **最终签发裁决：BLOCK — 不可签发 v1.13.0。**
>
> R3 指定样例（嵌套 XML、短换行全小写 PEM、100k 伪造 PEM 头、无点号主机 URL、R1+R2 KV 对抗集、MaxInt64 毒事件隔离、64 KiB 魔数窗口、延迟编码与 10 MiB 单行内存、O-01）及全部强制门禁均通过；全量 `-race` 无 `DATA RACE`，四目标静态交叉编译与 `go:embed` 哈希一致。
>
> 但独立边界施压确认 **R2-H-01 未闭环**：多行未闭合敏感 XML 元素（如 `<password>\nSecret\n</config>`）仅在“当前行”fail-closed，跨行凭证原样进入磁盘、下载、预览、内联水合与 `inspect_log_attachment` 五路径；敏感元素内注释及非敏感命名嵌套属性同样保留。另发现 **R3-M-02**（XML 未闭合缓存被单个尾部 `</password>` 击穿，10k 标签/280 KB 呈 O(n²) 约 1.07s）与 **R3-M-03**（API DTO 层用普通 `int64` 加法重算 `total_input_tokens`，历史脏库多列近 `MaxInt64` 时回绕为 `-1`/`-101`，未饱和钳位）。
>
> 依任务硬规则，任意未闭环 `H-*` 必须 `BLOCK`，故本次不能签发 v1.13.0。

---

## 2. 隔离、基线与增量红线实测

### 2.1 隔离纪律

- 原仓库启动前：`git status --short` 为空；分支 `main`；`git rev-parse HEAD = fecf08ded745ef7d96fbc83c43effd02f9293dac`。
- 探针副本与纯净门禁副本均由 `git archive --format=tar HEAD` 导出；导出后仅探针副本写入 `.audit/` 与 `r3_*_test.go` 探针测试，门禁副本仅执行 `npm ci`、`npm run build` 与临时 embed 一致性测试（测试文件随后删除）。
- 最终门禁副本核验：`find gates -name 'r3_*' -o -name 'zz_r3*'` = **0**；`*_probe_test.go` = **0**；门禁副本无 `.audit` 目录，临时 embed 测试文件已删除。
- 全部证据日志保存在探针副本 `/home/ookami/apis-audit-r3-fecf08d/.audit/`；原仓库最终仅新增本报告。

### 2.2 增量红线（`b1dd4a1...HEAD`）

在探针副本使用原仓库只读对象库执行（`GIT_DIR=/mnt/d/GitHub/APIS/.git GIT_WORK_TREE=<副本>`），输出见 `.audit/r3_diff_redlines.log`。

| 核查项 | 实测命令 | 结果 |
| --- | --- | --- |
| R2 收口变更清单 | `git diff --name-only b1dd4a1...HEAD` | 11 个文件：仅 R2 报告 + `redact` / `attachments` / `store/sqlite_token_usage` / `ai/usage` / `api` 的测试与上述实现文件 |
| 零前端、零迁移、零依赖变更 | `git diff --name-only b1dd4a1...HEAD -- web/ internal/server/store/migrations.go go.mod go.sum \| wc -l` | **0 行，PASS** |
| 禁改路径零变更 | `git diff --name-only v1.11.0...HEAD -- internal/protocol cmd/agent internal/agent internal/guard/l3 web/src/layouts/navConfig.ts \| wc -l` | **0 行，PASS** |

---

## 3. R2 全部 7 项残余 + 2 项观察逐项关闭追踪表

> 状态口径：R2 指定原始样例通过、但同一发现类在 R3 边界施压下仍可泄漏/退化的，标记为 **OPEN** 并在第 6 节列为本轮新发现/残余。证据日志均位于探针副本 `.audit/`。

| 编号 | 原严重度 | R3 状态 | R3 实测证据 | 结论 |
| --- | --- | --- | --- | --- |
| **R2-H-01** | 高 | **OPEN** | 指定样例全部通过：`<config><password><wrap><![CDATA[NestedWrapperR2Secret123]]></wrap></password></config>` → `<config><password><wrap><![CDATA[[REDACTED]]]></wrap></password></config>`；`<password><inner>NestedTagR2Secret123</inner></password>` → `<password><inner>[REDACTED]</inner></password>`；`<property name="password"><value>PropValSecret123</value></property>` → 值脱敏；同名嵌套与单行未闭合 `<password>UnclosedSecretR3Inline` 均脱敏；主五路径样例 21 处脱敏、五路径 0 泄露（`.audit/r3_redact_probe.log`、`.audit/r3_api_paths_probe.log`）。**但**多行未闭合 `<config>\n<password>\nMultiLineUnclosedXMLSecretR3API\n</config>\n` 上传 `redaction_count=0`，秘密原样出现在 disk / download / preview / inline_hydration / inspect_tool（`.audit/r3_api_xml_residual_probe.log`）；敏感元素内 `<!--CommentOldPassR3-->`、混合注释尾部、嵌套非敏感命名属性 `note=`/`encoding=`/`name=` 值均保留（`.audit/r3_redact_probe.log` 的 `R3_XML_ADV`）。根因：`redact.go:1230-1245` 未闭合仅脱敏当前行；`:1498-1508` 跳过注释不脱敏；`:1526-1535` 仅对 `value`/`val`/敏感属性脱敏。 | **OPEN — H-01 残余，强制 BLOCK** |
| **R2-H-02** | 高 | **CLOSED** | `"-----BEGIN RSA PRIVATE KEY-----\nMIIE\nabcd\nefgh\nijkl\nmnop\n"` → `"[REDACTED_PRIVATE_KEY]\n"`，`count=1`，`MIIE/abcd/efgh/ijkl/mnop` 零残留且幂等；同一短 PEM 样例经 API 五路径磁盘/下载/预览/内联水合/工具结果 0 泄露（`.audit/r3_redact_probe.log`、`.audit/r3_api_paths_probe.log`）；PEM 状态机在 `key=val` 与 `====` 行前停止，后续行未被吞入（`.audit/r3_redact_probe.log` 的 `R3_PEM_STOP_OK`）。 | **CLOSED** |
| **R2-M-01** | 中 | **CLOSED** | `https://host:8443/api/users/alice@example.com` 原样保留、`count=0`；`https://admin:SecretPass@host:8443/api/users/alice@example.com` → `https://admin:[REDACTED]@host:8443/api/users/alice@example.com`，`count=1`；五个路径均保留安全 URL 且仅脱敏凭据 URL 的口令（`.audit/r3_redact_probe.log`、`.audit/r3_api_paths_probe.log`）。H-03 全部数据库/JDBC/Redis 含 `/`/`@`/`'` 口令样例保持 100% 精确脱敏。 | **CLOSED** |
| **R2-M-02** | 中 | **CLOSED** | 100,000 个无 `END` 的伪造 `-----BEGIN PRIVATE KEY-----` 头（2,700,000 B）最佳耗时 **11.302 ms**（R2 实测 26,467.65 ms，约 **2,342 倍**加速）；10k/25k/50k/100k 最佳耗时 1.128 / 2.833 / 5.734 / 11.302 ms，随规模线性，`count=100000`，无 header 残留（`.audit/r3_redact_probe.log`）。 | **CLOSED** |
| **R2-M-03** | 中 | **OPEN** | **原 R2 毒事件场景已闭环**：`TestSecurityRegression_TokenUsage_R2M03_MaxInt64PoisonEventIsolatedHotAndColdSummary200` PASS（毒事件 `write_failed_events=1`、健康事件落盘、24h/30d HTTP 200 且精确 300/100/80/480）；store 层 `QuerySummary`（热/冷）、`TopSessions`、`GetSessionBreakdown`、再次 UPSERT 对空表/单列与多列近 `MaxInt64` 脏行全部饱和到 `9223372036854775807`，UPSERT 后 `typeof=integer`，JSON 无 NaN/Inf（`.audit/r3_store_probe.log`、`.audit/r3_security_regression.log`）。**但 API DTO 层在历史脏库多列近 `MaxInt64` 时回绕**：24h/30d summary 的 `totals`、`series[0]`、`by_purpose[0]`、`by_provider_model[0]`、`top_sessions[0]` 以及 diagnostics 的 `token_usage.total_input_tokens`/`by_purpose`/`by_model` 全部返回 **`-1`**，events 的 `items[0].total_input_tokens = -101`；HTTP 全为 200、无 NaN/Inf，但未饱和钳位（`.audit/r3_api_dirty_probe.log`）。根因：`usage.go:233,253,279,308,334,468` 与 `session_diagnostics.go:186` 用普通 `int64` 加法重算（详见 R3-M-03）。 | **OPEN（API 序列化边界残余）** |
| **R2-L-01** | 低 | **CLOSED** | 单元与 HTTP 双层均返回 415：2 KiB 前缀 PDF、5 KiB 前缀 ELF/ZIP、32 KiB 前缀 PDF/ELF/ZIP 六组全部 `ErrUnsupportedMediaType` / `415`（`.audit/r3_attachments_probe.log`、`.audit/r3_api_paths_probe.log` 的 `R3_L01_HTTP`）。 | **CLOSED** |
| **R2-L-02** | 低 | **CLOSED** | 70,000 B 纯 ASCII 前缀（69,999×`A` + LF）+ GB18030 `中文\n` 及 UTF-8 `中文\n` 均 201 准入、正确解码为含 `中文` 的合法 UTF-8（`.audit/r3_attachments_probe.log`）；API 上传响应/DB/`summary_json`/内联水合 `encoding` 元数据均为 `gb18030`（UTF-8 变体均为 `utf-8`，`.audit/r3_api_paths_probe.log`）；10 MiB 单行 `TotalAlloc` 增量 **296,032 B（289.09 KiB）< 1 MiB**；延迟 8 KiB 窗口之后出现的非法 UTF-8 字节及截断多字节均被严格拒绝；GB18030 路径下 4,000 个非法字节（replacement 4.82% > 2%）被拒绝（`.audit/r3_attachments_probe.log`）。单个非法 GB18030 字节/截断字节沿用既有 ≤2% replacement 容差被接纳并转为 `U+FFFD`，记为 O-02（非新增回归）。 | **CLOSED** |
| **O-01** | 观察 | **CLOSED** | `go test -race -count=20 ./internal/server/ai -run 'TestSubagentPhase2BSuite/P2B06_SessionAbortAndSingleCardCancelCascade'` 退出 0，**20/20 全通过**，耗时 16.847 s（`.audit/r3_o01.log`）。 | **CLOSED** |
| **O-02**（R2 5.4 未闭合 JSON 观察） | 观察 | **CLOSED** | `{"password":"UnclosedR3SecretValue1234567890` fail-closed 到行尾，后续闭合键/混合多键正常脱敏；`max_tokens`/`prompt_tokens`/`cache_read_tokens`/`password_length` 原样保留；五路径样例含未闭合 JSON 且 0 泄露、幂等（`.audit/r3_redact_probe.log`、`.audit/r3_api_paths_probe.log`）。 | **CLOSED** |

**R2 残余汇总：7 项中 `CLOSED` 5 项（R2-H-02、R2-M-01、R2-M-02、R2-L-01、R2-L-02），`OPEN` 2 项（R2-H-01、R2-M-03）；2 项观察（O-01、O-02）均 `CLOSED`。**

---

## 4. 3 处重构面定向施压结果

### 4.1 `replaceKVSecrets`（线性重写防回退）

- 输入覆盖 R1+R2 全套 KV 对抗样例：camelCase `clientSecret`、`dbPassword`、`PGPASSWORD`、`AWS_SECRET_ACCESS_KEY`、JSON 转义引号 `"password":"ab\"cdSecretTail_R3"` 与 `"apiKey":"xy\\BackslashTailSecret_R3"`、YAML 块标量 `|`/`|-`/`>-`、未闭合 JSON、未闭合后接闭合多键混排。输出 `count=13`，14 个秘密字符串全部不在输出中，`host: 10.0.0.5`、`"status": "ok"`、`max_tokens=4096 prompt_tokens=1200 cache_read_tokens=800 password_length=16` 原样保留，二次脱敏 `count=0` 幂等（`.audit/r3_redact_probe.log` 的 `R3_KV_SUITE`）。
- 正常字段防误报：`max_tokens=4096 prompt_tokens=1200 cache_read_tokens=800 password_length=16` 单独输入 `count=0`、原样保留。
- 说明：`key=val` 行中的 `key` 属于 M-02 已定义的敏感查询参数键，KV 层将其值脱敏为 `key=[REDACTED]` 属预期；PEM 状态机在该行前停止，`====` 与 `normal=value` 未被吞入，`R3_PEM_STOP_OK` 已证实。
- H-03 全部 URI/JDBC 样例（含未编码 `/`、`@`、`'`、Oracle、Redis）逐条精确匹配期望输出且 `count=1`（`.audit/r3_redact_probe.log` 的 `R3_URL_H03_OK`）。
- **结论：零回退、零泄露；`replaceKVSecrets` 通过。**

### 4.2 `TOTAL(...)` / `saturatingInt64`（SQLite 边界）

| 施压项 | 实测结果 | 判定 |
| --- | --- | --- |
| 空表 `QuerySummary`（热 24h / 冷 30d）与 `GetSessionBreakdown` | 均无错误，totals 全 0、TopSessions/Series 为空，`ledger_backed=false`，JSON 无 NaN/Inf | PASS |
| 正常大额整数累加 | 100 个合法大事件（每事件每维 1,000,000,000；单事件总计 3,000,000,000 ≤ 4e9 上限）：热/冷均 `requests=100, uncached=1e11, total_input=2e11, total_tokens=3e11`，无浮点偏差；breakdown 与 top_session 一致 | PASS |
| 历史脏库：单列近 `MaxInt64` + UPSERT | 热/冷 summary、TopSessions、breakdown 均钳位 `MaxInt64`；UPSERT 后 `typeof=integer`、`uncached=MaxInt64`、`total=MaxInt64`；JSON 无 NaN/Inf | PASS |
| 历史脏库：多列近 `MaxInt64`（uncached/cache_read/output/total/latency 等）+ UPSERT | 热/冷 summary、TopSessions、breakdown 全部 `MaxInt64`；再次 UPSERT 后 `typeof=integer`，uncached/cache_read/total 饱和 `MaxInt64`，`request_count` 精确等于 `MaxInt64-49`（`nearMax+1`，未溢出故未饱和），JSON 无 NaN/Inf | PASS（store 层） |
| API JSON 输出（同一多列脏库） | 24h/30d `/api/v1/usage/summary`、`/api/v1/usage/events`、`/api/v1/sessions/{id}/diagnostics` HTTP 均 200、无 NaN/Inf；但 `total_input_tokens` 回绕为 `-1` / `-101`，未饱和钳位 | **FAIL → R3-M-03** |

- `saturatingInt64.Scan` 对 `float64`（含 `NaN`/`±Inf`/≥2^63）与字符串数值钳位路径已通过脏行压测；`TOTAL` 聚合、UPSERT `CASE` 饱和、`saturatingAddInt64` 在 store 层均正确。
- **结论：存储层核心修复有效；但 API DTO 序列化层未使用饱和加法，R2-M-03 在 R3 边界要求下仍为 OPEN（新增 R3-M-03）。**

### 4.3 `decodedLogStream`（延迟编码探测与元数据）

- 70,000 B ASCII 前缀 + GB18030 `中文\n`：准入成功，`Encoding=gb18030`，输出合法 UTF-8 且含 `中文`；UTF-8 变体 `Encoding=utf-8`、输出含 `中文`（`.audit/r3_attachments_probe.log`）。
- 最终落库元数据：API 上传响应 `encoding=gb18030`；`Attachments().GetByID` 记录 `Encoding=gb18030`；`summary_json` 含 `"encoding":"gb18030"`；内联水合头部含 `encoding="gb18030"` 且正文含 `中文`（`.audit/r3_api_paths_probe.log` 的 `R3_L02_METADATA_OK`）。
- 10 MiB 单行内存：`ValidateLogReader` `TotalAlloc` 增量 **296,032 B（289.09 KiB）**，`lineCount=1`、输出 32,768 B（含 `[...line truncated]`），远低于 1 MiB 门槛（`.audit/r3_attachments_probe.log`）。
- 延迟 8 KiB 窗口后的严格校验：
  - 有效 UTF-8 样本判定 `utf-8` 后，窗口之后出现 `0xFF` → 拒绝 `ErrUnsupportedMediaType`（`invalid UTF-8 bytes in log payload`）；
  - 窗口之后出现截断 UTF-8 序列 `0xE4 0xB8` → 同样拒绝；
  - GB18030 判定路径下 4,000 个非法 `0xFF` 字节（replacement 4.82% > 2%）→ 拒绝；
  - 单个 `0xFF` 或单个截断 `0x81` → 接纳并输出 `U+FFFD`（沿用既有 ≤2% replacement 容差，O-02 记录，非本轮新增回归）。
- **结论：延迟编码、元数据回传、内存与严格 UTF-8 校验均通过。**

---

## 5. 全量 Linux 硬门禁与交叉编译 SHA256

> 以下强制门禁均在纯净门禁副本 `/home/ookami/apis-audit-r3-fecf08d-gates` 执行，无并发负载；证据日志位于探针副本 `.audit/`。

### 5.1 门禁结果表

| # | 实际命令（门禁副本） | 退出码 | 耗时 | 结果与证据 |
| --- | --- | --- | --- | --- |
| 1 | `go vet ./...` | **0** | 7,069 ms | PASS，无输出（`.audit/r3_go_vet.log`） |
| 2 | `go test -race -count=1 ./...` | **0** | 389,913 ms | PASS：31 个包 `ok`，`DATA RACE` = **0**，无失败行（`.audit/r3_full_race.log`） |
| 3 | `GIT_DIR=/mnt/d/GitHub/APIS/.git GIT_WORK_TREE=<gates> make security-regression` | **0** | 48,884 ms | PASS：`redline-audit`（git grep 零命中）、`sh -n`/`bash -n` 安装脚本、全部 `TestSecurityRegression_*`；含 `TestSecurityRegression_LogAttachments_H01_H02_H03_M02_AdversarialFivePaths` PASS 与 `TestSecurityRegression_TokenUsage_R2M03_MaxInt64PoisonEventIsolatedHotAndColdSummary200` PASS（`.audit/r3_security_regression.log`） |
| 4 | `go test -race -v ./internal/server/attachments -run TestL02_` | **0** | 1,761 ms | PASS：`TestL02_LocalStoreRejectsSymlinksOnOpenAndSave` 通过（Linux 原生符号链接拦截，`.audit/r3_l02_gate.log`） |
| 5a | `cd web && npx tsc --noEmit` | **0** | 9,162 ms | PASS，无类型错误（`.audit/r3_frontend_tsc.log`） |
| 5b | `cd web && npm test` | **0** | 2,604 ms | PASS：`tests 304 / suites 74 / pass 304 / fail 0 / cancelled 0 / skipped 0`（`.audit/r3_frontend_test.log`） |
| 5c | `cd web && npm ci --no-audit --no-fund`（门禁准备） | **0** | 3,489 ms | 安装 251 包（`.audit/r3_npm_ci.log`） |
| 5d | `cd web && npm run build`（embed 构建准备） | **0** | 13,763 ms | PASS：`dist/index.html`、`dist/assets/index-C4e8FLYf.css`、`dist/assets/index-DMJI7Wmw.js`（`.audit/r3_frontend_build.log`） |
| 6a | `CGO_ENABLED=0` 四目标静态交叉编译 | **0/0/0/0** | 970 / 1,269 / 4,386 / 4,342 ms | PASS：agent amd64/arm64 与 server `-tags embed_web` amd64/arm64 全部成功；`file` 均为 `ELF ... statically linked`，`ldd` 均为 `not a dynamic executable`（`.audit/r3_cross_build_check.log`） |
| 6b | `go test -tags embed_web -count=1 -v ./web -run TestR3EmbeddedDistMatchesDisk`（临时探针，随后删除） | **0** | 7 ms | PASS：嵌入 FS 与磁盘 `web/dist` 3 文件路径/内容 SHA256 全匹配（`.audit/r3_embed_consistency.log`） |

**强制门禁结论：全部退出 0。但门禁通过不能替代安全红线验收；R2-H-01 未闭环仍强制 BLOCK。**

### 5.2 交叉编译产物 SHA256（探针副本 `.audit/bin/`）

```text
964e3b713e1596596c0f138fad1951e3b27506db6d9e46ffd55528229cba23aa  apis-agent-linux-amd64
4281d1e3eb43159cdabc1afe788682c722e46c94a77e11981a3f0610f56370a0  apis-agent-linux-arm64
a8d62915c4264d941fc02113462cec022cd2097446e1a2f9d7331ae97cb12815  apis-server-linux-amd64
2dfbe46202e169ec131dcd411dc6e33865e1b51e01d16aa672d74ab4ab19e88d  apis-server-linux-arm64
```

### 5.3 `web/dist` 与 `go:embed` 一致性

```text
MATCH assets/index-C4e8FLYf.css d6a26962bcc746760fdc694a13a5987f98eff965910a36b5491618226e25e5cf
MATCH assets/index-DMJI7Wmw.js  6ca0dabbf2e3486079fb14307c7164894386f7219bae22ae5b5bc7d656cf6f7d
MATCH index.html                23aa8c06a7cc2ba3adc97b31158f63a15da97a51631c059c3d18bc1af8a20873
```

---

## 6. R3 新发现与残余详述

### 6.1 高危（H-*）

#### R3-H-01 [H] 多行未闭合敏感 XML 元素跨行凭证泄露（R2-H-01 残余）

- **位置**：`internal/server/redact/redact.go:1230-1245`（未闭合分支只计算 `lineEnd` 并脱敏“当前行”；遇到换行立即 `lineEnd == tagEnd` 而跳过编辑）；`:1498-1508`（敏感元素内注释被跳过、不脱敏）；`:1526-1535`（嵌套包装标签仅脱敏 `value`/`val`/敏感属性，其余属性值保留）。
- **独立复现（内核）**：
  ```text
  input : "2026-12-29 INFO start\n<password>\nMultiLineUnclosedSecretR3\n2026-12-29 INFO end\n"
  output: 原样未修改（count=0）
  input : "<config><password><!--CommentOldPassR3--></password></config>"
  output: 原样未修改（count=0）
  input : "<password><wrap note=\"NestedAttrSecretR3\"/></password>"
  output: 原样未修改（count=0）
  input : "<password><wrap encoding=\"NestedAttrEncodingR3\">leaf</wrap></password>"
  output: "<password><wrap encoding=\"NestedAttrEncodingR3\">[REDACTED]</wrap></password>"
  ```
  证据：`.audit/r3_redact_probe.log` 的 `R3_XML_ADV`。
- **五路径实证（API 上传 93 B 日志）**：
  ```text
  R3_XML_MULTILINE_UPLOAD id=att_0e8be7802f16a06806258e858e64348e redaction_count=0
  disk             contains_secret=true
  download         contains_secret=true
  preview          contains_secret=true
  inline_hydration contains_secret=true （redactions="0"）
  inspect_tool     contains_secret=true
  ```
  证据：`.audit/r3_api_xml_residual_probe.log`（探针测试因泄露按设计失败，exit 1）。
- **影响**：真实多行 XML 配置/转储在中途截断或漏闭合时，敏感元素正文的凭证会原样持久化到磁盘并进入下载、预览、内联 LLM 上下文与工具结果，等同 R2-H-01 原始风险；敏感元素内的注释旧密码与非敏感命名属性值同样可穿透。R3 明确要求未闭合敏感 XML 100% fail-closed 与五路径 0 泄露，故 **R2-H-01 不能关闭**。
- **最小修复**：未闭合敏感元素必须从开标签正文起点 fail-closed 到明确安全边界/EOF（不得只限当前行）；敏感元素完整正文内的注释与所有嵌套属性应按敏感数据处理（整体脱敏或整体 fail-closed），不能以“保留骨架”为由保留任意字符串；补多行未闭合、注释、嵌套任意属性、五路径回归与 fuzz。

### 6.2 中危（M-*）

#### R3-M-02 [M] 单个尾部 `</password>` 击穿未闭合缓存，敏感 XML 扫描呈 O(n²) CPU 消耗

- **位置**：`internal/server/redact/redact.go:1219-1224`（仅当 `!ok && !sawAnyClose` 才写 `noCloseTag` 缓存）与 `findMatchingXMLCloseTag`（`:1372-1437`）。当大量同名敏感标签未闭合、但输入末尾存在任意一个 `</password>` 时，每次匹配都看到闭合标签（`sawAnyClose=true`）但深度永不归零，缓存永不生效；每个开标签重新扫描整个剩余后缀。
- **扩容实测**（输入为 `<password>StraySecretNNNNNN\n` 重复 N 次 + 末尾 `</password>`，`.audit/r3_redact_probe.log` 的 `R3_XML_ADV stray_close`）：

  | 标签数 | 字节数 | 耗时 | 倍数 |
  | ---: | ---: | ---: | --- |
  | 1,000 | 28,011 | 11.651 ms | — |
  | 2,000 | 56,011 | 50.782 ms | ≈4.36× |
  | 4,000 | 112,011 | 184.784 ms | ≈3.64× |
  | 8,000 | 224,011 | 715.819 ms | ≈3.87× |
  | 10,000 | 280,011 | **1,069.100 ms** | 数据翻倍即约 4×，明显 O(n²) |

- **影响**：认证用户可上传 280 KB 日志使上传/脱敏管线占用 1 秒以上；在 10 MiB 上传上限下可放大到分钟至千秒级 CPU 消耗，与 R2-M-02 同类的 DoS 风险（对照：纯无闭合的 10,000 标签仅 5.1 ms，线性）。未发现 panic 或凭证泄露。
- **最小修复**：在 `replaceXMLSecrets` 入口对每个标签名做一次线性栈式配对/或对流式逐标签匹配结果缓存（含“有闭合但深度不匹配”的负结果）；禁止每个开标签从头 `findMatchingXMLCloseTag`。补尾部不匹配闭合标签的扩容性能回归。

#### R3-M-03 [M] API DTO 层以普通 `int64` 加法重算 `total_input_tokens`，历史脏库多列近 `MaxInt64` 时回绕

- **位置**：`internal/server/api/usage.go:233,253,279,308,334,468`（`toTokenUsageSeriesDTOs`、`toTokenUsagePurposeBreakdownDTOs`、`toTokenUsageProviderModelBreakdownDTOs`、`toTokenUsageTopSessionDTOs`、`toTokenUsageEventDTO`、`handleGetTokenUsageSummary`）；`internal/server/api/session_diagnostics.go:186`（`toSessionDiagnosticsTokenUsageDTO`）。这些位置使用 `a + b + c` 普通 `int64` 加法，绕过了 store 层已饱和的 `TotalInputTokens`。
- **复现**：向 `llm_usage_events` 与 `llm_usage_daily` 直接插入 `uncached_input_tokens = MaxInt64-50`、`cache_read_tokens = MaxInt64-50`、`cache_write_tokens = 1`、`output_tokens/total_tokens/total_latency_ms = MaxInt64-50` 等近上限原始行，API 返回：
  ```text
  hot_24h  http=200 totals.total_input_tokens=-1  series[0]=-1  by_purpose[0]=-1  by_provider_model[0]=-1  top_sessions[0]=-1
  cold_30d http=200 totals.total_input_tokens=-1  series[0]=-1  by_purpose[0]=-1  by_provider_model[0]=-1  top_sessions[0]=-1
  events   http=200 items[0].total_input_tokens=-101
  diagnostics http=200 token_usage.total_input_tokens=-1  by_purpose[0]=-1  by_model[0]=-1
  UPSERT 后 typeof=integer, uncached=MaxInt64, cache_read=MaxInt64, total=MaxInt64, request_count=MaxInt64-49
  ```
  HTTP 均为 200，响应 JSON 无 `NaN`/`+Inf`/`-Inf`/`Infinity`，但出现负的总输入 token；store 层同数据则正确饱和为 `MaxInt64`（`.audit/r3_api_dirty_probe.log`、`.audit/r3_store_probe.log`）。
- **影响**：前置条件是历史脏库/异常迁移行中多个 token 列同时接近 `MaxInt64`（正常采集已有单事件 1e9 上限与毒事件隔离，正常路径不会触发）；属于 R2-M-03 防御纵深在 API 序列化层的遗漏，会造成汇总/明细/诊断 JSON 负值或错误总量，前端统计失真。未发现 NaN/Inf 或 200 以外的错误。
- **最小修复**：所有 DTO 转换直接使用 store 已计算并饱和的 `TotalInputTokens`，或统一调用 `store` 的饱和加法（导出 `SaturatingAddInt64` / 复用 `clamp`），不得在 `internal/server/api` 内重算未保护加法；`toTokenUsageEventDTO` 对原始事件行同样饱和；补历史脏库多列近上限下 summary/events/diagnostics 的 200 + JSON 精确钳位回归。

---

## 7. 复验与修复建议（阻断项优先）

1. **必须阻断（H）**：修复 R3-H-01——多行未闭合敏感 XML 元素从开标签正文起 fail-closed 至安全边界/EOF；敏感元素内注释与所有嵌套属性值纳入脱敏或整体 fail-closed；补多行/注释/属性/五路径回归与 fuzz。重新执行 R3 全部五路径与 10k XML 压测。
2. **必须修复（M）**：R3-M-02 将 XML 敏感标签匹配改为线性（缓存负结果/一次栈配对）；R3-M-03 统一 API DTO 的饱和加法并补历史脏库多列 API JSON 回归。
3. **建议**：为 GB18030 延迟路径的非法截断字节记录明确策略（当前沿用 ≤2% replacement 容差，单个非法字节转为 `U+FFFD`）；如需更严格可降低或按编码区分阈值，但非本次 BLOCK 依据。
4. **发布门禁重跑**：修复后在新 `git archive HEAD` 副本重跑 `go vet ./...`、无并发负载全量 `go test -race -count=1 ./...`、`make security-regression`、`TestL02_`、前端 `tsc`/`npm test`、四目标 `CGO_ENABLED=0` 静态交叉编译与 embed SHA256，以及 R3 全部探针；在任意 `H-*` 未闭环前不得签发。

---

## 8. 审计结论

本报告依据当前已提交且工作树洁净的 `fecf08ded745ef7d96fbc83c43effd02f9293dac` 实测结果签发；未修改原仓库任何业务代码、测试代码或配置，原仓库仅新增本报告。全部强制门禁退出 0；但 **R2-H-01 仍可复现跨行未闭合敏感 XML 凭证泄露至五路径**，且存在 R3-M-02、R3-M-03 两项新中危边界缺陷，按硬规则不能签发。

**最终签发裁决：BLOCK — 不可签发 v1.13.0。**
