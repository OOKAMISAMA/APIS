# APIS v1.13.0 R4 独立红队安全复核与发版签发终审报告

## 1. 元信息表与最终签发裁决

| 项目 | 内容 |
| --- | --- |
| 审计对象 | APIS `main` @ `9b5f61764e5391cf93af4f34b7690ff75a9305be`（R3 收口提交，审计前后工作树洁净） |
| 对比基线 | R3 报告 `docs/audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r3.md`；提交基线 `fecf08ded745ef7d96fbc83c43effd02f9293dac` |
| 审计日期 | 2026-12-29（Asia/Shanghai） |
| 审计角色 | 独立零信任红队安全审计员（read-only challenge） |
| 隔离副本（探针） | WSL2 `/home/ookami/apis-audit-r4-9b5f617`（`/dev/sdd` ext4，`git archive HEAD` 导出，655 个跟踪文件） |
| 隔离副本（纯净门禁） | WSL2 `/home/ookami/apis-audit-r4-9b5f617-gates`（同一归档 `cp -a` 导出，未写入探针文件） |
| 原仓库写入 | 仅本报告；写入前 `git status --short` 严格为空，`HEAD` 未变 |
| 工具链 | Go `go1.27.5-X:nodwarf5 linux/amd64`；Node `v22.24.0`；npm `10.9.9` |
| 最终签发裁决 | **BLOCK — 不可签发 v1.13.0** |

> **最终签发裁决：BLOCK — 不可签发 v1.13.0。**
>
> R4 指南指定的全部复核项均通过：R3 三项残余 `R3-H-01`、`R3-M-02`、`R3-M-03` 的指定样例与边界探针全部闭环；新单遍 XML 状态机的伪闭合逃逸、跨层祖先收口、畸形缓存线性耗时、正常 URL 防误伤四类施压全部通过；全部强制 Linux 门禁退出 0，四目标 `CGO_ENABLED=0` 静态交叉编译与 `go:embed` 哈希一致。
>
> 但独立相邻边界施压发现 **新的高危阻断项 R4-H-01**：敏感 XML 元素**自身开标签/自闭合标签**上的属性值（如 `<password value="..."/>`、`<password value="..."></password>`、`<secret value="..."/>`，以及敏感元素上任意非敏感命名的属性）未被脱敏。内核 `count=0`；API 上传 `redaction_count=0`，两个凭证在 disk / download / preview / inline_hydration / inspect_tool **五路径全部原样出现**。该问题属于 R1 H-01「XML 元素/属性脱敏」契约的残余（与 R3-H-01 指定四类边界不同），是可直接导致凭证落盘并进入 LLM 上下文与工具结果的高危缺陷。
>
> 依任务硬规则，任意未闭环 `H-*` 必须 `BLOCK`，故本次不能签发 v1.13.0。

---

## 2. 隔离、基线与增量红线实测

### 2.1 隔离纪律

- 原仓库启动前：`git status --short` 输出 **0 行**；分支 `main`；`git rev-parse HEAD = 9b5f61764e5391cf93af4f34b7690ff75a9305be`，`HEAD` 已提交。
- 探针副本与纯净门禁副本均由 `git archive --format=tar HEAD` 导出（各 655 个文件）；证据日志保存在探针副本 `/home/ookami/apis-audit-r4-9b5f617/.audit/`。
- 探针副本写入 `.audit/` 与独立探针测试 `internal/server/redact/r4_redact_probe_test.go`、`r4_extra_probe_test.go`、`internal/server/api/r4_api_probe_test.go`、`r4_extra_api_probe_test.go`。
- 门禁副本仅执行 `npm ci`、`npm run build`、编译与门禁；临时 embed 一致性测试 `web/zz_r4_embed_test.go` 执行后已删除。最终核验：`find gates \( -name 'r4_*' -o -name 'zz_r4*' -o -name '*_probe_test.go' \) | wc -l` = **0**，门禁副本无 `.audit` 目录。

### 2.2 增量红线（`fecf08d...HEAD`）

在隔离副本以原仓库只读对象库执行（`GIT_DIR=/mnt/d/GitHub/APIS/.git GIT_WORK_TREE=<副本>`），证据见 `.audit/r4_diff_redlines.log`。

| 核查项 | 实测命令 | 结果 |
| --- | --- | --- |
| R3 收口变更清单 | `git diff --name-status fecf08d...HEAD` | 8 个文件：仅 R3 报告 + `redact.go` / `redact_test.go` / `api/usage.go` / `api/session_diagnostics.go` / `api/security_log_attachments_test.go` / `api/security_token_usage_test.go` / `store/sqlite_token_usage.go` |
| 严格泳道零越界 | `git diff --name-only fecf08d...HEAD -- web/ internal/server/store/migrations.go go.mod go.sum internal/server/guard/ internal/server/attachments/ \| wc -l` | **0 行，PASS** |
| 禁改路径零变更 | `git diff --name-only v1.11.0...HEAD -- internal/protocol cmd/agent internal/agent internal/guard/l3 web/src/layouts/navConfig.ts \| wc -l` | **0 行，PASS** |

实测 `redline1_lines=0`、`redline2_lines=0`；原仓库 `git status --short` 审计前后均为 0 行（`.audit/r4_original_status.log`）。

---

## 3. R3 全部 3 项残余逐项关闭追踪表

> 状态口径：指南指定的原始样例与边界全部实测通过记为 `CLOSED`；R4 相邻边界新发现不改变 R3 指定残余已关闭的判定，而是作为新编号 `R4-H-01` 在第 5 节单列并触发 `BLOCK`。

| 编号 | 原严重度 | R4 状态 | R4 实测证据 | 结论 |
| --- | --- | --- | --- | --- |
| **R3-H-01** | 高 | **CLOSED**（指定样例与四类边界） | 内核 10 组样例全部通过（详见 4.1/4.2）：多行未闭合受外层收口 → `<config>\n<password>[REDACTED]</config>\n`，`count=1`；跨行未闭合至 EOF → `<password>[REDACTED]`，后续行无残留；敏感元素内注释 → `<config><password>[REDACTED]</password></config>`；嵌套非敏感属性 `note=`/`encoding=` → `<password>[REDACTED]</password>`；二次脱敏全部 `count2=0`。API 五路径上传 `redaction_count=4`，disk/download/preview/inline_hydration/inspect_tool 全部 `contains_secret=false`，`<config>` 与 `</config>` 保留、`after-config status=healthy` 与尾部诊断行均保留（`.audit/r4_redact_probe.log`、`.audit/r4_api_probe.log`；`TestSecurityRegression_LogAttachments_R3H01_MultilineUnclosedXMLFivePaths` PASS 0.89s）。**相邻属性形态另见 R4-H-01。** | **CLOSED（指定项）；另有新高危 R4-H-01 → 强制 BLOCK** |
| **R3-M-02** | 中 | **CLOSED** | 10,000 个 `<password>StraySecretNNNNNN\n` + 末尾单个 `</password>`（**280,011 B**）：5 次耗时 6.754 / 7.278 / 6.930 / 7.640 / 7.874 ms，最佳 **6.754291 ms**（R3 为 1,069.100 ms，约 **158.3×** 加速），远低于 `< 50 ms` 目标；`count=1`、输出恰为 `<password>[REDACTED]`、`StraySecret*` 0 残留、二次脱敏 `count2=0`（`.audit/r4_redact_probe.log`）。畸形输入 5,000 组均毫秒级（详见 4.3）。 | **CLOSED** |
| **R3-M-03** | 中 | **CLOSED** | 历史脏库向 `llm_usage_events` 与 `llm_usage_daily` 直接插入 `uncached_input_tokens/cache_read_tokens = MaxInt64-50`、`cache_write_tokens = 1`、`output_tokens/total_tokens/total_latency_ms = MaxInt64-50`：`GET /api/v1/usage/summary?range=24h`、`?range=30d`、`GET /api/v1/usage/events?limit=20`、`GET /api/v1/sessions/{id}/diagnostics` 全部 HTTP **200**；原始响应 JSON 中 `total_input_tokens` 出现次数分别为 5 / 5 / 1 / 3（diagnostics 为 ledger `token_usage` 子树），**全部严格等于 `9223372036854775807`**，无 `-1`/`-101`/负值，无 `NaN`/`Inf`（`.audit/r4_api_probe.log`；`TestSecurityRegression_TokenUsage_R3M03_DirtyNearMaxInt64APIDTONoWraparound` PASS 0.90s）。附注：diagnostics 的 `cache_and_context.total_input_tokens` 与嵌套 `cache_stats.total_input_tokens` 为 0，系探针未写入 prompt-cache 遥测数据，属独立缓存统计字段、非 ledger DTO，与 R3-M-03 修复范围无关。 | **CLOSED** |

**R3 残余汇总：3 项全部 `CLOSED`（R3-H-01、R3-M-02、R3-M-03）。但 R4 新发现 `R4-H-01` 未闭环。**

---

## 4. 新 XML 状态机 4 类边界施压实测结果

所有输出均取自探针副本 `.audit/r4_redact_probe.log`（`go test -race -count=1 -v ./internal/server/redact -run TestR4Probe_`，exit 0）与 `.audit/r4_api_probe.log`（`go test -race -count=1 -v ./internal/server/api -run TestR4Probe_`，exit 0）。

### 4.1 不透明消费模式「伪闭合」逃逸施压

| 输入 | 实测输出 | count | 结论 |
| --- | --- | ---: | --- |
| `<password><wrap x="</password>">RealSecretInQuote</wrap></password>` | `<password>[REDACTED]</password>` | 1 | 引号内 `</password>` 未提前结束敏感段，`RealSecretInQuote` 0 残留 |
| `<password><!-- </password> -->RealSecretAfterComment</password>` | `<password>[REDACTED]</password>` | 1 | 注释内伪闭合被跳过，`RealSecretAfterComment` 0 残留 |
| `<password><![CDATA[</password>]]>RealSecretAfterCDATA</password>` | `<password>[REDACTED]</password>` | 1 | CDATA 内伪闭合被跳过，`RealSecretAfterCDATA` 0 残留 |

三组二次脱敏均 `count2=0`（严格幂等）。

### 4.2 跨层级祖先收口、栈计数一致性与正常 URL 防误伤

| 用例 | 输入 | 实测输出 | count | 结论 |
| --- | --- | --- | ---: | --- |
| 多行未闭合受外层收口 | `<config>\n<password>\nMultiLineUnclosedXMLSecretR3API\n</config>\n` | `<config>\n<password>[REDACTED]</config>\n` | 1 | 秘密 0 残留，`<config>` / `</config>` 保留 |
| 跨行未闭合至 EOF | `2026-12-29 INFO start\n<password>\nMultiLineUnclosedSecretR3\n2026-12-29 INFO end\n` | `2026-12-29 INFO start\n<password>[REDACTED]` | 1 | fail-closed 至 EOF，秘密与后续行均无残留 |
| 敏感元素内注释 | `<config><password><!--CommentOldPassR3--></password></config>` | `<config><password>[REDACTED]</password></config>` | 1 | 注释旧密码 0 残留 |
| 嵌套非敏感命名属性 note | `<password><wrap note="NestedAttrSecretR3"/></password>` | `<password>[REDACTED]</password>` | 1 | 属性值 0 残留 |
| 嵌套非敏感命名属性 encoding | `<password><wrap encoding="NestedAttrEncodingR3">leaf</wrap></password>` | `<password>[REDACTED]</password>` | 1 | 属性值与正文 `leaf` 0 残留 |
| 跨层隐式收口 | `<root><section><password>\nMultiLevelSecret\n</root><after><secret>FollowUpSecret</secret></after>` | `<root><section><password>[REDACTED]</root><after><secret>[REDACTED]</secret></after>` | 2 | 两个秘密均脱敏，`</root>` 与 `</after>` 保留，栈计数一致 |
| 正常非敏感 XML 防误伤 | `<config><endpoint>https://host:8443/api/users/alice@example.com</endpoint></config>` | 原样不变 | **0** | URL 含 `@` 路径未误伤，`count=0` |

以上各例二次脱敏均 `second == out && count2 == 0`。

**五路径（指定 R3 样例）**：上传日志含多行未闭合 `<password>`（受 `</config>` 收口）、注释旧密码、`note=`/`encoding=` 嵌套属性；`redaction_count=4`。disk / download / preview / inline_hydration / inspect_tool 五路径均 `contains_secret=false`、`contains_redacted=true`，并保留 `</config>`、`after-config status=healthy` 与尾部诊断行。

### 4.3 `xmlScanCache` 畸形输入线性压测

| 畸形形态（各 5,000 组） | 字节数 | 最佳耗时 | count | 结果 |
| --- | ---: | ---: | ---: | --- |
| 未闭合 `<!--` × 5,000 | 20,000 | 166.951 µs | 0 | 毫秒级、线性、无 panic、幂等 |
| 未闭合 `<!--` × 5,000 + 尾部 `>`（强制进入扫描路径） | 20,001 | 163.625 µs | 0 | 同上 |
| 未闭合 `<![CDATA[` × 5,000 | 45,000 | 404.724 µs | 0 | 毫秒级、线性、无 panic、幂等 |
| 未闭合 `<![CDATA[` × 5,000 + 尾部 `>` | 45,001 | 438.800 µs | 0 | 同上 |
| 未闭合引号属性 `<tag a="unclosed` × 5,000 | 80,000 | 5.092676 ms | 0 | 毫秒级、线性、无 panic、幂等 |
| 同上 + 尾部 `>`（强制进入 open-tag 解析与缓存路径） | 80,001 | 6.091304 ms | 0 | 同上 |

### 4.4 10k XML 扩容对比（R3 → R4）

| 指标 | R3（`fecf08d`） | R4（`9b5f617`） | 改善 |
| --- | ---: | ---: | --- |
| 输入 | 10,000 × `<password>StraySecretNNNNNN\n` + `</password>`（280,011 B） | 同左 | — |
| 最佳耗时 | 1,069.100 ms | **6.754291 ms** | 约 **158.3×** 加速，严格线性，满足 `< 50 ms` |
| 输出 / 泄露 | 泄露风险（O(n²)） | `<password>[REDACTED]`，`count=1`，`StraySecret*` 0 残留 | PASS |

---

## 5. R4 新发现与残余详述

### 5.1 高危（H-*）

#### R4-H-01 [H] 敏感 XML 元素自身开标签/自闭合标签属性值未脱敏，五路径凭证原样穿透

- **位置**：`internal/server/redact/redact.go:1357-1394`。正常模式属性循环仅对「属性名本身敏感」或「`name`/`key` 属性值敏感 + 存在 `value`/`val`」做脱敏（`isSensitiveKey(a.name)` / `propKeySensitive`）。当敏感由**元素标签名**决定（`isSensitiveKey(tagName)`，如 `<password>` / `<secret>`）时，代码只在 `!selfClosing` 分支进入正文消费模式（`:1385-1393`）；元素自身开标签属性、以及自闭合敏感标签的全部属性值不参与敏感判定，仍可原样保留。
- **内核独立复现**（`.audit/r4_extra_xml_probe.log`）：
  ```text
  input : <password value="SelfClosingSecretR4"/>
  output: <password value="SelfClosingSecretR4"/>
  count = 0   （凭证原样泄漏）

  input : <password value="OpenTagAttrSecretR4"></password>
  output: <password value="OpenTagAttrSecretR4"></password>
  count = 0   （凭证原样泄漏）

  input : <password val='OpenTagValSecretR4'></password>
  output: <password val='OpenTagValSecretR4'></password>
  count = 0   （凭证原样泄漏）

  input : <secret value="SecretValueR4"/>
  output: <secret value="SecretValueR4"/>
  count = 0   （凭证原样泄漏）

  input : <password data-x="NonSensitiveNameAttrR4"></password>
  output: <password data-x="NonSensitiveNameAttrR4"></password>
  count = 0   （敏感元素自身任意非敏感命名属性值泄漏）

  对照（通过）:
  <secret token="SecretTokenR4"/> -> <secret token="[REDACTED]"/> count=1
  <password>BodySecretR4</password> -> <password>[REDACTED]</password> count=1
  ```
- **五路径 API 实证**（`.audit/r4_extra_xml_attr_api_probe.log`）：
  - 上传日志（238 B，含 `<config><password value="SelfClosingOwnAttrSecretR4API"/></config>` 与 `<config><password value="OpenTagOwnAttrSecretR4API"></password></config>`）成功准入，`att_8b1b608b9383c9aea4bd9122d8e9fba7`，**`redaction_count=0`**。
  - `disk`：`contains_secret=true`（两个凭证均原样）。
  - `download`：`contains_secret=true`。
  - `preview`：`contains_secret=true`。
  - `inline_hydration`：`contains_secret=true`，头部 `redactions="0"`，两个凭证进入内联 LLM 上下文。
  - `inspect_tool`：`contains_secret=true`，两个凭证进入 `inspect_log_attachment` 工具结果。
  - 五路径均同时保留尾部诊断行（故不是 fail-closed 过脱敏，而是完全未脱敏）。
- **影响**：真实 XML 配置/转储中常见的属性式凭证（`<password value="..."/>`、`<password value="..."></password>`、`<secret value="...">`、敏感元素上的任意自定义属性）会原样持久化到磁盘附件，并经下载、预览、内联水合与工具结果进入 LLM/用户视野，与 R3-H-01 同级（高危凭证泄露）。此前已覆盖的 `<property name="password" value="..."/>` 形态不受影响，但直接以敏感标签名承载 `value`/任意属性的形态未被覆盖。
- **最小修复建议**：当 `isSensitiveKey(tagName)` 为真时，将该元素**自身**的全部属性值（无论属性名是否敏感、无论是否 `selfClosing`）纳入脱敏或整标签 fail-closed；`selfClosing` 敏感标签不得跳过。随后补充 `<password value="..."/>`、`<password value="..."></password>`、`<secret value="..."/>`、`<password data-x="...">` 内核回归与五路径回归（含幂等），并在修复后重跑本报告全部 R4 探针与硬门禁。
- **判定**：新发现未闭环 `H-*`，依硬规则 **BLOCK**。R4 指南 3.1 的指定样例与 4 类边界本身全部通过，本项来自相邻属性边界施压，属于同一 XML 脱敏契约的残余缺口。

---

## 6. 全量 Linux 硬门禁与交叉编译产物 SHA256

> 以下强制门禁均在纯净门禁副本 `/home/ookami/apis-audit-r4-9b5f617-gates` 执行；全量 `-race` 期间无并发负载。证据日志位于探针副本 `.audit/`。

### 6.1 门禁结果表

| # | 实际命令（门禁副本） | 退出码 | 耗时 | 结果与证据 |
| --- | --- | ---: | ---: | --- |
| 1 | `go vet ./...` | **0** | 7,376 ms | PASS，无输出（`.audit/r4_go_vet.log`，0 行） |
| 2 | `go test -race -count=1 ./...`（无并发负载） | **0** | 285,422 ms | PASS：29 个包 `ok`、2 个包 `[no test files]`（共 31 个包），`FAIL` 行 **0**、`DATA RACE` **0**（`.audit/r4_full_race.log`） |
| 3 | `GIT_DIR=/mnt/d/GitHub/APIS/.git GIT_WORK_TREE=<gates> make security-regression` | **0** | 51,886 ms | PASS：`redline-audit` 三条静态红线 `git grep` 零命中、`sh -n`/`bash -n` 安装脚本通过；56 个顶层 `TestSecurityRegression_*` 全部 PASS、0 FAIL，含 `TestSecurityRegression_LogAttachments_R3H01_MultilineUnclosedXMLFivePaths` PASS 0.89s 与 `TestSecurityRegression_TokenUsage_R3M03_DirtyNearMaxInt64APIDTONoWraparound` PASS 0.90s（`.audit/r4_security_regression.log`） |
| 4 | `go test -race -v ./internal/server/attachments -run TestL02_` | **0** | 3,819 ms | PASS：`TestL02_LocalStoreRejectsSymlinksOnOpenAndSave` 通过（Linux 原生符号链接拦截，`.audit/r4_l02_gate.log`） |
| 5a | `cd web && npx tsc --noEmit` | **0** | 12,236 ms | PASS，无类型错误（`.audit/r4_frontend_tsc.log`，0 行） |
| 5b | `cd web && npm test` | **0** | 3,411 ms | PASS：`# tests 304` / `# suites 74` / `# pass 304` / `# fail 0` / `# cancelled 0` / `# skipped 0`（`.audit/r4_frontend_test.log`） |
| 5c | `cd web && npm ci --no-audit --no-fund`（门禁准备） | **0** | 3,514 ms | 安装 251 包（`.audit/r4_npm_ci.log`） |
| 5d | `cd web && npm run build`（embed 构建准备） | **0** | 20,287 ms | PASS：`dist/index.html`、`dist/assets/index-C4e8FLYf.css`、`dist/assets/index-DMJI7Wmw.js`（`.audit/r4_frontend_build.log`） |
| 6a | `CGO_ENABLED=0` 四目标静态交叉编译 | **0/0/0/0** | 1,104 / 691 / 5,778 / 16,006 ms | PASS：agent linux/amd64、agent linux/arm64、server `-tags embed_web` linux/amd64、server `-tags embed_web` linux/arm64 全部成功；`file` 均为 `ELF ... statically linked`，`ldd` 均为 `not a dynamic executable`（`.audit/r4_cross_build_check.log`） |
| 6b | `go test -tags embed_web -count=1 -v ./web -run TestR4EmbeddedDistMatchesDisk`（临时探针，随后删除） | **0** | 15 ms | PASS：嵌入 FS 与磁盘 `web/dist` 3 个文件路径/内容 SHA256 全匹配（`.audit/r4_embed_consistency.log`） |

**强制门禁结论：全部退出 0。但门禁通过不能替代安全红线验收；R4-H-01 未闭环仍强制 BLOCK。**

### 6.2 交叉编译产物 SHA256（探针副本 `.audit/bin/`）

```text
b130d8ec2fb6fb909003fcded64354df9e50bd7f26060bd518d24b37e0786cf5  apis-agent-linux-amd64
1d809ec38ace71ada6adee1f3739aed67e1347a960a86d69eb0b7c4333776f28  apis-agent-linux-arm64
04e8bd6a8d9bf3afe5c7b39b2cab14ad8a1afbe2be4f877df2ab8a9570e25b42  apis-server-linux-amd64
f1e33220f188e9695b60ab003030875610c45e05283f8bafd31b19fa7f3ec7b8  apis-server-linux-arm64
```

### 6.3 `web/dist` 与 `go:embed` 一致性

```text
MATCH assets/index-C4e8FLYf.css d6a26962bcc746760fdc694a13a5987f98eff965910a36b5491618226e25e5cf
MATCH assets/index-DMJI7Wmw.js  6ca0dabbf2e3486079fb14307c7164894386f7219bae22ae5b5bc7d656cf6f7d
MATCH index.html                b766d1e664ba7ec7458e17c7c18f6a8bc19b01b537304f8009b2d619a8133085
```

（`index.html` 哈希与 R3 不同，系本副本重新执行 `npm run build` 所生成；嵌入内容与磁盘 `dist` 三个文件逐字节一致。）

---

## 7. 复验与修复建议（阻断项优先）

1. **必须阻断（H）**：修复 **R4-H-01**——当元素标签名本身敏感（`isSensitiveKey(tagName)`）时，其自身开标签与自闭合标签的全部属性值都必须脱敏或整标签 fail-closed；不得因 `selfClosing` 或属性名非敏感而跳过。补充 `<password value="..."/>`、`<password value="..."></password>`、`<secret value="..."/>`、`<password data-x="...">` 的内核回归、五路径回归与幂等断言。
2. **建议**：对 XML 脱敏增加属性形态 fuzz（敏感标签名 × 自闭合/非自闭合 × `value`/`val`/自定义属性名 × 属性顺序/大小写/命名空间），确认修复不破坏 4.1–4.4 全部既有边界与 `<property name="password" value="..."/>` 既有形态。
3. **发布门禁重跑**：修复后在新 `git archive HEAD` 隔离副本重跑 `go vet ./...`、无并发负载全量 `go test -race -count=1 ./...`、`make security-regression`、`TestL02_`、前端 `tsc`/`npm test`、四目标 `CGO_ENABLED=0` 静态交叉编译与 embed SHA256，以及本报告全部 R4 探针；在任意 `H-*` 未闭环前不得签发。

---

## 8. 审计结论

本报告依据当前已提交且工作树洁净的 `9b5f61764e5391cf93af4f34b7690ff75a9305be` 实测结果签发；未修改原仓库任何业务代码、测试代码或配置，原仓库仅新增本报告。R3 三项残余（R3-H-01、R3-M-02、R3-M-03）的指定样例与边界全部通过并关闭，全部强制门禁退出 0，四目标静态交叉编译与 embed 哈希一致；但独立相邻边界施压确认 **R4-H-01：敏感 XML 元素自身 `value=`/非敏感命名属性值未脱敏，凭证经磁盘、下载、预览、内联水合与 `inspect_log_attachment` 五路径原样泄漏**，属未闭环高危 `H-*`，按硬规则不能签发。

**最终签发裁决：BLOCK — 不可签发 v1.13.0。**
