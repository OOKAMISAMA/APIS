# APIS v1.13.0 R5 独立红队安全复核与发版签发终审报告

## 1. 元信息表与最终签发裁决

| 项目 | 内容 |
| --- | --- |
| 审计对象 | APIS `main` @ `aa0a3ed82a2ca895da0d6678981af38f886ba348`（R4 收口提交；复核开始前 `git status --short` 为 0 行，工作树洁净） |
| 对比基线 | R4 报告 `docs/audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r4.md`；提交基线 `9b5f61764e5391cf93af4f34b7690ff75a9305be` |
| 审计日期 | 2026-12-29（Asia/Shanghai） |
| 审计角色 | 独立零信任红队安全审计员（read-only challenge） |
| 隔离副本（探针） | WSL2 `/home/ookami/apis-audit-r5-aa0a3ed`（`/dev/sdd` ext4，`git archive HEAD` 导出，656 个跟踪文件；归档 SHA256 `4e7c59fffac4353a32310f4392f621d97126058c8a0c9b5b268dbac1c3a9b10b`） |
| 隔离副本（纯净门禁） | WSL2 `/home/ookami/apis-audit-r5-aa0a3ed-gates`（同一归档分别解包导出，未写入探针测试；`npm ci`/构建仅在本副本执行，临时 embed 测试执行后已删除） |
| 原仓库写入 | 仅本报告；启动时 `git status --short` 为 0 行，`HEAD` 未变，审计后无已跟踪文件变更 |
| 工具链 | Go `go1.27.5-X:nodwarf5 linux/amd64`；Node `v22.24.0`；npm `10.9.9`；Linux `6.18.58.1-microsoft-standard-WSL2 x86_64` |
| 最终签发裁决 | **GO — 可签发 v1.13.0** |

> **最终签发裁决：GO — 可签发 v1.13.0。**
>
> R4 唯一阻断项 **R4-H-01** 已关闭：内核 6 组指定样例全部精确脱敏且二次脱敏 `count2 == 0`；上传日志 `redaction_count=3`，`disk` / `download` / `preview` / `inline_hydration` / `inspect_tool` 五路径均 0 泄露并完整保留尾部诊断行。
>
> 4 类相邻 XML 属性边界施压全部通过：反向属性顺序、`noDoubleQuoteFrom`/`noSingleQuoteFrom`/`deadAttrPos` 缓存与无 `>` 线性压力、无引号值/命名空间/超长前缀、以及 10k XML 线性与伪闭合零回归均满足要求。
>
> 全量 Linux 硬门禁与前端检查全部退出 0，四目标 `CGO_ENABLED=0` 静态交叉编译成功，`web/dist` 与 `go:embed` 3 个文件 SHA256 全部一致。未发现未闭环 `C-*` / `H-*`，满足 v1.13.0 签发条件。

---

## 2. 隔离、基线与增量红线实测

### 2.1 隔离纪律

- 原仓库启动前：`git status --short` 输出 **0 行**，分支 `main`，`git rev-parse HEAD = aa0a3ed82a2ca895da0d6678981af38f886ba348`，`HEAD` 已提交。
- 探针与纯净门禁副本均由 `git archive --format=tar HEAD` 导出；各含 **656** 个文件，位于 WSL2 `/dev/sdd` ext4 文件系统。
- 探针副本仅写入 `.audit/` 证据日志与独立测试 `internal/server/redact/r5_redact_probe_test.go`、`internal/server/api/r5_api_probe_test.go`。
- 门禁副本测试前后探针文件数均为 **0**（`GATES_PROBE_FILES=0`、`GATES_TEMP_PROBE_AFTER=0`）；`npm ci`、前端构建、交叉编译与 embed 校验均只在门禁副本及探针 `.audit/` 产物目录执行。

### 2.2 增量红线（`9b5f617...HEAD`）

在隔离副本以原仓库只读对象库执行（`GIT_DIR=/mnt/d/GitHub/APIS/.git GIT_WORK_TREE=<探针副本>`），证据见探针 `.audit/r5_diff_redlines.log` 与 `.audit/r5_original_status.log`。

实测 `git diff --name-only 9b5f617...HEAD` 仅包含以下 4 个文件：

```text
docs/audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r4.md
internal/server/api/security_log_attachments_test.go
internal/server/redact/redact.go
internal/server/redact/redact_test.go
```

| 核查项 | 实测命令 | 结果 |
| --- | --- | --- |
| 严格泳道零越界 | `git diff --name-only 9b5f617...HEAD -- web/ internal/server/store/ internal/server/guard/ internal/server/attachments/ internal/server/api/usage.go internal/server/api/session_diagnostics.go go.mod go.sum` | **0 行，PASS** |
| 禁改路径零变更 | `git diff --name-only v1.11.0...HEAD -- internal/protocol cmd/agent internal/agent internal/guard/l3 web/src/layouts/navConfig.ts` | **0 行，PASS** |

实测 `lane_lines=0`、`forbidden_lines=0`；原仓库启动时 `git status --short` 为 0 行，审计只新增本报告。

---

## 3. R4-H-01 关闭验证与 4 类相邻 XML 属性边界施压实测

> 独立探针命令（均在探针副本执行，退出码均为 0）：
> - `go test -race -count=1 -v ./internal/server/redact -run TestR5Probe_`（日志 `.audit/r5_redact_probe.log`）
> - `go test -race -count=1 -v ./internal/server/api -run TestR5Probe_`（日志 `.audit/r5_api_probe.log`）
> - 既有 R4 回归：`TestRedactText_R4H01_SensitiveXMLOwnAttributesAndNamespaces` 与 `TestSecurityRegression_LogAttachments_R4H01_SensitiveXMLOwnAttributesFivePaths` 均 PASS（日志 `.audit/r5_r4_redact_regression.log`、`.audit/r5_r4_api_regression.log`）
> - 探针汇总：`redact=0 api=0 r4_redact=0 r4_api=0`（`.audit/r5_probe_summary.log`）。

### 3.1 R4-H-01 内核原样例复跑（幂等）

| 输入 | 实测输出 | count | 二次脱敏 count2 | 结论 |
| --- | --- | ---: | ---: | --- |
| `<password value="SelfClosingSecretR4"/>` | `<password value="[REDACTED]"/>` | 1 | 0 | PASS |
| `<password value="OpenTagAttrSecretR4"></password>` | `<password value="[REDACTED]"></password>` | 1 | 0 | PASS |
| `<password val='OpenTagValSecretR4'></password>` | `<password val='[REDACTED]'></password>` | 1 | 0 | PASS |
| `<secret value="SecretValueR4"/>` | `<secret value="[REDACTED]"/>` | 1 | 0 | PASS |
| `<password data-x="NonSensitiveNameAttrR4"></password>` | `<password data-x="[REDACTED]"></password>` | 1 | 0 | PASS |
| `<password value="DualAttrSecretR4">DualBodySecretR4</password>` | `<password value="[REDACTED]">[REDACTED]</password>` | 2 | 0 | PASS（属性与正文双脱敏） |

所有原样例均精确等于期望输出，且二次脱敏严格幂等（`count2 == 0`）。

### 3.2 五路径端到端复跑

上传日志（367 B，附件 `att_9b32f5147627a098b7176fb6072d3e5c`，归一化后 320 B）包含：

```text
2026-12-29 13:00:00 INFO node=db-02 status=loading-xml
<config><password value="SelfClosingOwnAttrSecretR4API"/></config>
<config><password value="OpenTagOwnAttrSecretR4API"></password></config>
<config><sec:password data-x="NsCustomAttrSecretR4API"/></config>
2026-12-29 13:00:01 INFO node=db-02 status=healthy endpoint=https://host:8443/api/users/alice@example.com
```

上传返回 **`redaction_count=3`**（要求 `>= 3`）。五路径实测如下（`secret_leaks=[]` 表示三个秘密均 0 残留；`3 段 XML 形态` 表示自闭合、普通开标签、自定义属性命名空间三种形态均精确出现）：

| 路径 | 返回字节 | `[REDACTED]` 次数 | 泄露秘密 | 尾部诊断行 | 3 段 XML 形态 | 结论 |
| --- | ---: | ---: | --- | --- | --- | --- |
| `disk` | 320 | 3 | `[]` | 完整保留 | 3/3 | PASS |
| `download` | 320 | 3 | `[]` | 完整保留 | 3/3 | PASS |
| `preview` | 320 | 3 | `[]` | 完整保留 | 3/3 | PASS |
| `inline_hydration` | 589 | 3 | `[]` | 完整保留 | 3/3 | PASS |
| `inspect_tool` | 568 | 3 | `[]` | 完整保留 | 3/3 | PASS |

三个凭证 `SelfClosingOwnAttrSecretR4API`、`OpenTagOwnAttrSecretR4API`、`NsCustomAttrSecretR4API` 在五路径中均 **0 泄露**；尾部诊断行 `2026-12-29 13:00:01 INFO node=db-02 status=healthy endpoint=https://host:8443/api/users/alice@example.com` 在五路径中均完整保留。

### 3.3 边界 1：`<property>` 反向属性顺序

| 输入 | 实测输出 | count | count2 | 标识属性保留 | 结论 |
| --- | --- | ---: | ---: | --- | --- |
| `<property default="BeforeNameSecretR5" name="password"/>` | `<property default="[REDACTED]" name="password"/>` | 1 | 0 | `name="password"` | PASS |
| `<property value="BeforeKeySecretR5" key="api_key"/>` | `<property value="[REDACTED]" key="api_key"/>` | 1 | 0 | `key="api_key"` | PASS |

非标识属性无论位于 `name` / `key` 之前还是之后均被完整脱敏，前置属性值零残留，标识属性精确保留，二次脱敏幂等。

### 3.4 边界 2：无 `>` 极端输入、缓存生效、线性耗时与普通比较符零误伤

#### 3.4.1 缓存生效断言

通过包内定向探针直接检查 `xmlScanCache` 字段与 `parseXMLOpenTag` 短路行为：

| 缓存 | 探针输入 | 实测状态 | 结论 |
| --- | --- | --- | --- |
| `noDoubleQuoteFrom` | `<password value="unclosed` | `foundClose=false`，`unclosedStart=17`，`noDoubleQuoteFrom=17`，`noSingleQuoteFrom=-1` | 缓存生效，PASS |
| `noSingleQuoteFrom` | `<password value='unclosed` | `foundClose=false`，`unclosedStart=17`，`noSingleQuoteFrom=17`，`noDoubleQuoteFrom=-1` | 缓存生效，PASS |
| `deadAttrPos` | `<tag` + 61 空格 + `value="unclosed` | 首次解析 `deadAttrPos=map[65:{}]`；第二次解析在 `65` 处短路（`unclosedStart=65`） | 缓存生效，PASS |

#### 3.4.2 10,000 组无 `>` 输入线性基准

以下耗时为 `-race` 构建下 7 次取最佳值；`scale_ratio` 为同一探针 10k/5k 耗时比（2.0 为线性）。所有用例均无 panic、二次脱敏 `count2=0`、秘密标记零残留。

| 压测形态（10,000 组） | 字节数 | 最佳耗时 | count | 10k/5k 比值 | 结论 |
| --- | ---: | ---: | ---: | ---: | --- |
| 双引号 `<password value="unclosed` 拼接 | 250,000 | 1.434337 ms | 1 | 2.01 | PASS，线性 |
| 单引号 `<password val='unclosed` 拼接 | 230,000 | 0.984686 ms | 1 | 2.01 | PASS，线性 |
| 单引号 `<password value='unclosed` 拼接 | 250,000 | 1.357194 ms | 1 | 2.02 | PASS，线性 |
| 双引号 `<password value="unclosed\n` 按行 | 260,000 | 26.244525 ms | 10000 | 2.03 | PASS，线性 |
| 单引号 `<password val='unclosed\n` 按行 | 240,000 | 25.535652 ms | 10000 | 2.08 | PASS，线性 |
| 单引号 `<password value='unclosed\n` 按行 | 260,000 | 26.665127 ms | 10000 | 2.10 | PASS，线性 |
| 普通比较符 `if a < b && c < d\n` × 10,000 | 180,000 | 1.954400 ms | 0 | 2.03（5k/2.5k 2.00） | PASS，零误伤且原文不变 |
| 无 `>` XML + 普通比较符混合 | 430,000 | 3.374870 ms | 1 | — | PASS，仅脱敏 XML，幂等 |

2,500 / 5,000 / 10,000 三档均呈约 2× 的线性增长；单引号与双引号缓存均命中，`deadAttrPos` 已由独立探针确认生效；普通 `<` 比较符日志 `count == 0` 且逐字节不变。

### 3.5 边界 3：无引号属性值、命名空间多行收口与超长前缀

| 输入 | 实测输出 | count | count2 | 结果 |
| --- | --- | ---: | ---: | --- |
| `<password value=http://a/b/>` | `<password value=[REDACTED]/>` | 1 | 0 | PASS，准确停在 `/>`，URL 值 0 残留 |
| `<password value=Secret1 data-x=Secret2/>` | `<password value=[REDACTED] data-x=[REDACTED]/>` | 2 | 0 | PASS，两个属性值均 0 残留 |
| `<config><sec:password>\nNsMultilineSecretR5\n</config>` | `<config><sec:password>[REDACTED]</config>` | 1 | 0 | PASS，秘密 0 残留且 `</config>` 保留 |
| 68 字节前缀 `<aaaa...:password value="LongNsPrefixSecretR5"/>`（前缀 >64 B） | `<aaaa...:password value="[REDACTED]"/>` | 1 | 0 | PASS，超长前缀合法保留，值 0 残留 |

无引号属性的 `/`、`/>` 与多属性边界均解析正确；多行命名空间敏感元素在外层 `</config>` 处正确 fail-closed；前缀长度 68 B（>64 B）仍能识别本地名 `password` 并脱敏。

### 3.6 边界 4：10k XML 线性复核、R4 伪闭合零回归与正常 URL 防误伤

| 用例 | 输入规模 | 实测输出 | count | 耗时 / 幂等 | 结论 |
| --- | --- | --- | ---: | --- | --- |
| 10k XML 线性基准 | 10,000 × `<password>StraySecretNNNNNN\n` + `</password>`，280,011 B | `<password>[REDACTED]` | 1 | 最佳 **5.241130 ms**（`< 50 ms`），count2=0，`StraySecret*` 0 残留 | PASS |
| 10k → 20k 扩容 | 同形态 10k 5.124937 ms / 20k 10.723151 ms | 均严格收起为单个敏感体 | 1 | 20k/10k = **2.09**，线性 | PASS |
| R4 引号伪闭合 | `<password><wrap x="</password>">RealSecretInQuote</wrap></password>` | `<password>[REDACTED]</password>` | 1 | count2=0 | PASS |
| R4 注释伪闭合 | `<password><!-- </password> -->RealSecretAfterComment</password>` | `<password>[REDACTED]</password>` | 1 | count2=0 | PASS |
| R4 CDATA 伪闭合 | `<password><![CDATA[</password>]]>RealSecretAfterCDATA</password>` | `<password>[REDACTED]</password>` | 1 | count2=0 | PASS |
| R3 多行外层收口 | `<config>\n<password>\nMultiLineUnclosedXMLSecretR3API\n</config>\n` | `<config>\n<password>[REDACTED]</config>\n` | 1 | count2=0 | PASS |
| 正常 URL 防误伤 | `<config><endpoint>https://host:8443/api/users/alice@example.com</endpoint></config>` | 原样不变 | **0** | — | PASS |

### 3.7 关闭结论

| 项目 | 状态 | 证据 |
| --- | --- | --- |
| **R4-H-01** 敏感 XML 自身开标签/自闭合标签属性值 | **CLOSED** | 6 组内核样例、双脱敏、五路径 `redaction_count=3` 且 0 泄露；既有 R4 内核与五路径回归测试 PASS |
| 边界 1：`<property>` 反向属性顺序 | **PASS** | 两条指定反向属性样例精确输出、标识保留、幂等 |
| 边界 2：无 `>` 极端输入 / 缓存 / 线性 / 比较符 | **PASS** | 三类缓存均命中；10k 各组毫秒级，5k→10k 比值约 2×；普通日志 `count=0` |
| 边界 3：无引号值 / 命名空间 / 超长前缀 | **PASS** | 四组指定样例输出、边界保留与幂等均通过 |
| 边界 4：10k XML / R4 伪闭合 / 正常 URL | **PASS** | 280,011 B 最佳 5.241130 ms；伪闭合 0 残留；benign `count=0` |

**R4 唯一阻断项 R4-H-01 已闭环；本轮相邻边界施压未发现新的 `C-*` / `H-*`。**

---

## 4. 全量 Linux 硬门禁与交叉编译结果

> 以下强制门禁均在纯净门禁副本 `/home/ookami/apis-audit-r5-aa0a3ed-gates` 顺序执行；全量 `-race` 期间无并发测试负载。证据日志位于探针副本 `.audit/r5_*.log`。

### 4.1 门禁结果表

| # | 实际命令（门禁副本） | 退出码 | 耗时 | 结果与证据 |
| --- | --- | ---: | ---: | --- |
| 1 | `go vet ./...` | **0** | 8,407 ms | PASS，日志 0 行（`.audit/r5_go_vet.log`） |
| 2 | `go test -race -count=1 ./...`（无并发负载） | **0** | 345,452 ms | PASS：29 个包 `ok`、2 个包 `[no test files]`（共 31 包），`FAIL` 0 行、`DATA RACE` 0 行（`.audit/r5_full_race.log`、`.audit/r5_full_race_summary.log`） |
| 3 | `GIT_DIR=<原仓 .git> GIT_WORK_TREE=<gates> make security-regression` | **0** | 51,754 ms | PASS：`redline-audit` 三条静态红线零命中、`sh -n`/`bash -n` 安装脚本通过；顶层 `TestSecurityRegression_*` PASS **57**、FAIL **0**（`.audit/r5_security_regression.log`） |
| 4 | `go test -race -v ./internal/server/attachments -run TestL02_` | **0** | 1,606 ms | PASS：`TestL02_LocalStoreRejectsSymlinksOnOpenAndSave` 通过（`.audit/r5_l02_attachments.log`） |
| 5a | `cd web && npm ci --no-audit --no-fund`（门禁准备） | **0** | 4,313 ms | PASS：安装 251 个包（`.audit/r5_npm_ci.log`） |
| 5b | `cd web && npx tsc --noEmit` | **0** | 14,399 ms | PASS，日志 0 行、无类型错误（`.audit/r5_frontend_tsc.log`） |
| 5c | `cd web && npm test` | **0** | 2,820 ms | PASS：`# tests 304` / `# suites 74` / `# pass 304` / `# fail 0` / `# cancelled 0` / `# skipped 0`（`.audit/r5_frontend_test.log`） |
| 5d | `cd web && npm run build`（embed 构建准备） | **0** | 14,967 ms | PASS：生成 `dist/index.html`、`dist/assets/index-C4e8FLYf.css`、`dist/assets/index-DMJI7Wmw.js`（仅常规 chunk 体积提示，无构建失败；`.audit/r5_frontend_build.log`） |
| 6a | `CGO_ENABLED=0` 四目标静态交叉编译（`cmd/agent` + `cmd/server -tags embed_web` × `linux/amd64` + `linux/arm64`） | **0/0/0/0** | 834 / 777 / 5,123 / 5,248 ms | PASS：四产物 `file` 均为 `ELF ... statically linked`，`ldd` 均为 `not a dynamic executable`（`.audit/r5_cross_build_check.log`） |
| 6b | `go test -tags embed_web -count=1 -v ./web -run TestR5EmbeddedDistMatchesDisk`（临时探针，随后删除） | **0** | 476 ms | PASS：`EMBED_CONSISTENCY_FILES=3`，嵌入 FS 与磁盘 `web/dist` 3 个文件逐字节 SHA256 全匹配（`.audit/r5_embed_consistency.log`） |

**强制门禁结论：全部退出 0。** 门禁副本测试后探针文件数为 0。

### 4.2 交叉编译产物 SHA256（探针副本 `.audit/bin/`）

| 产物 | 目标平台 | 构建入口 / 关键参数 | SHA256 | 静态性 |
| --- | --- | --- | --- | --- |
| `apis-agent-linux-amd64` | linux/amd64 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath ... ./cmd/agent` | `9d0e3476113820d6581087f409bbab217931a29530933191392fc3d39d5c5ed9` | `ELF 64-bit ... statically linked`；`ldd: not a dynamic executable` |
| `apis-agent-linux-arm64` | linux/arm64 | `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath ... ./cmd/agent` | `22dda49257628527c3853c377eecd6072caa1bca40c316b8850bc3b62c1faceb` | `ELF 64-bit ... ARM aarch64, statically linked`；`ldd: not a dynamic executable` |
| `apis-server-linux-amd64` | linux/amd64 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags embed_web -trimpath ... ./cmd/server` | `29f1ce258721897c39c9ba1f0cce078dda55c22707d98810fe38af8aa2486a16` | `ELF 64-bit ... statically linked`；`ldd: not a dynamic executable` |
| `apis-server-linux-arm64` | linux/arm64 | `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags embed_web -trimpath ... ./cmd/server` | `775f668417633ad40292f5dca6623ce2a24df47c182bfe56ee6b701d89593f83` | `ELF 64-bit ... ARM aarch64, statically linked`；`ldd: not a dynamic executable` |

### 4.3 `web/dist` 与 `go:embed` SHA256 一致性

| 文件 | `web/dist` SHA256 | `go:embed` SHA256 | 结果 |
| --- | --- | --- | --- |
| `assets/index-C4e8FLYf.css` | `d6a26962bcc746760fdc694a13a5987f98eff965910a36b5491618226e25e5cf` | `d6a26962bcc746760fdc694a13a5987f98eff965910a36b5491618226e25e5cf` | MATCH |
| `assets/index-DMJI7Wmw.js` | `6ca0dabbf2e3486079fb14307c7164894386f7219bae22ae5b5bc7d656cf6f7d` | `6ca0dabbf2e3486079fb14307c7164894386f7219bae22ae5b5bc7d656cf6f7d` | MATCH |
| `index.html` | `b766d1e664ba7ec7458e17c7c18f6a8bc19b01b537304f8009b2d619a8133085` | `b766d1e664ba7ec7458e17c7c18f6a8bc19b01b537304f8009b2d619a8133085` | MATCH |

---

## 5. 审计结论

本次 R5 终审严格基于已提交且工作树洁净的 `aa0a3ed82a2ca895da0d6678981af38f886ba348` 及两份 WSL2 ext4 隔离副本完成：

1. **增量红线**：相对 `9b5f617` 仅新增 R4 报告及 3 个允许文件；两条泳道/禁改路径检查均为 0 行。
2. **R4-H-01**：指定内核 6 样例、五路径端到端、幂等、R4 既有回归全部 PASS，原始阻断项已关闭。
3. **相邻边界**：4 类 XML 属性边界全部 PASS，包含缓存生效、10,000 组无 `>` 线性时延（毫秒级，约 2× 线性斜率）、10k XML 280,011 B 最佳 5.241130 ms（`< 50 ms`）及普通比较符日志 `count=0` 零误伤。
4. **全量硬门禁**：`go vet`、全量 `-race`（29 包 ok、0 FAIL、0 DATA RACE）、`make security-regression`（57 PASS）、L02、前端 `tsc`/`npm test`（304 PASS）/`npm run build`、四目标静态交叉编译与 embed 3 文件 SHA256 全部通过（退出 0）。
5. **残留风险**：本轮未发现未闭环 `C-*` / `H-*` 或强制门禁失败。原仓库未修改任何业务代码、测试代码或配置，仅新增本 R5 终审报告。

**最终签发裁决：GO — 可签发 v1.13.0。**
