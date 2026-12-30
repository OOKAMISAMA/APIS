# APIS v1.15.0 Round 6 极轻量终审复核与最终发版签发报告

## 1. 执行摘要与最终发版签发裁决

| 项目 | 内容 |
| --- | --- |
| 审计对象 | APIS v1.15.0 Round 5 修复提交及 R4/R5 回归测试 |
| 代码基线 | `bd8f2bb..HEAD`，`HEAD = 81d0337`（`fix(security): remediate v1.15.0 R5 audit findings (R5-01)`） |
| 审计日期 | 2026-12-30（Asia/Shanghai） |
| 审计角色 | 外部独立零信任红队安全审计师（Round 6 极轻量终审复核与最终发版签发） |
| 审计范围 | `R5-01` 及连带 `R4-01`、`R3-01`、`R2-05`、`H-02`、`H-03`、`H-04` 终态；`ast.go`/`layer0.go` 精确 diff；独立双档探针；最小指定门禁 |
| 工具基线 | Go 1.27.5（windows/amd64）；GNU coreutils env 9.12（WSL） |
| 审计工作树 | 执行门禁前 `git status --short` 为空；临时探针程序与结果已删除；全部门禁在干净工作区执行，最终仅新增本报告 |
| **最终发版签发裁决** | **PASS — 最终发版签发通过** |

> **签发结论：PASS。**
>
> Round 5 的唯一残余 High 发现 `R5-01` 已按根因关闭：`l3/ast.go` 现在会在同一次 `env` 解包中消费 `--` 之后的环境赋值（含动态值但静态合法变量名），`Layer0` 则把包装器收敛上限提升到 8 轮，并在未收敛、残留包装器、残留赋值或预检/展开超限时统一 fail-closed。
>
> 独立双档探针中，R5 报告列明的全部绕过载荷在 `E5`、`E6` 下均命中 Layer 0 硬拦截并返回预期结构化阻断码，在 `E10` 下均由 L3 截断保护直接 `Layer0HardBlocked=true && LLMReviewEligible=false`；`E10` 无害嵌套与超限混合包装同样 fail-closed，`E4` 危险对照与合法对照均未回归。两项同步前瞻（CWD 超深耗尽、L3 `env --` 赋值后置提级）全部通过。
>
> 随着 `R5-01` 关闭，`R4-01`、`R3-01`、`R2-05`、`H-02`、`H-03`、`H-04` 均已转为 **CLOSED**。全部指定门禁通过，生产代码仅修改 `internal/guard/l3/ast.go` 与 `internal/server/guard/layer0.go`，无新增漏洞。

### 1.1 本轮核销统计

- 用户指定终态项：**7 项 CLOSED、0 项 PARTIALLY CLOSED、0 项 OPEN**。
  - CLOSED：`R5-01`、`R4-01`、`R3-01`、`R2-05`、`H-02`、`H-03`、`H-04`。
- 本轮新增发现：**无新增漏洞**。
- 独立探针：**65 条命令 × 2 档 = 130 次评估，130 次通过、0 次失败**（`smart_readonly` 与 `smart_ops` 结果完全一致）。
- 探针分组评估数：R5 深度边界 42、额外深度边界 18、超限无害/混合包装 10、浅层对照 8、CWD 深包装 16、L3 提级与对照 22、额外对抗项 14。
- 真实 GNU env 9.12 复核：5 层 `env -- A=1` 嵌套可实际传递赋值并执行内部 `printenv A`（输出 `1`）；有效 `env -S` 可切分执行；`env -- A=1 -S ...` 中 `--` 已终止选项解析，`-S` 成为命令名并以 127 失败，不属于有效绕过语法。

### 1.2 审计方法与独立性

- 逐行审阅 `git diff bd8f2bb..HEAD` 中两个生产文件与全部回归测试，不采信修复提交自带的测试断言作为唯一证据。
- 编写并运行临时独立探针 `cmd/r6auditprobe`（已删除），仅调用生产导出 API `guard.NewDefault().EvaluateForAutoMode`，不引用 R5 测试辅助函数；每组命令均在 `smart_readonly`、`smart_ops` 双档独立评估。
- 独立探针实际断言 `Layer0HardBlocked`、`LLMReviewEligible`、`Level`、`AutoApproveBlocked`、`AutoApproveBlockCode`、`RuleID`，并对全部 130 次评估做双档一致性检查。
- 使用 WSL GNU coreutils env 9.12 核对 `env --` 后置赋值、`--` 选项终止与 `env -S` 的真实语义。

---

## 2. `R5-01` 及全部连带项终态核销矩阵

| 编号 | R5 终态 | R6 终态 | 关键源码与回归证据 | 独立复核结论 |
| --- | --- | --- | --- | --- |
| **R5-01**（High） | OPEN（R5 新增） | **CLOSED** | `internal/guard/l3/ast.go:646-651`（动态值赋值识别）、`:1075-1081`（静态 `--` 判定）、`:1229-1241`（`--` 后赋值消费）；`internal/server/guard/layer0.go:446-648`（CWD env 跟踪与耗尽 fail-closed）、`:749-844`（CWD 展开收敛）、`:978-1082`（8 轮收敛及残留包装器/赋值硬拦截）、`:1084-1364`（预检耗尽 fail-closed）；`internal/server/guard/security_r5_audit_test.go:26-376`；`internal/guard/l3/security_r5_audit_test.go:20-94` | E5/E6 全部列明载荷硬拦截且阻断码符合预期；E10 全部 L3 fail-closed；E10 无害嵌套、E20、混合包装均硬拦截；E4 危险对照仍为 `EXFIL_FLAG_BLOCK`，合法对照未被误杀；CWD 与 L3 前瞻全部通过。 |
| **R4-01**（High） | PARTIALLY CLOSED | **CLOSED** | `layer0.go:1020-1046,1235-1269`（`env --` 后置配置注入 hard block）；`layer0.go:3482,3755`（curl/wget 动态参数 fail-closed）；`ast.go:1229-1241`；`security_r4_audit_test.go:19-427`（含 `:61-63` 动态 `WGETRC` 期望升级为 `EXFIL_FLAG_BLOCK`）；`security_r5_audit_test.go:42-292` | `env --` 后置赋值和纯动态选项词两类根因均关闭：直接 `env -- WGETRC="$RC" wget ...` 双档 `EXFIL_FLAG_BLOCK`；动态 `$E` 载荷在 E5/E6/E10 全部硬拦截；R4 回归在 race 门禁通过。 |
| **R3-01**（High） | PARTIALLY CLOSED | **CLOSED** | `layer0.go:410-416,1235-1269`（`WGETRC`/`SYSTEM_WGETRC` 等配置变量）；`:3755-3920`（wget `-e/--execute/--config` 与 `--max-redirect` 状态机）；`:3482`（curl 配置/外传）；`security_r4_audit_test.go:19-354` | E5/E6 下 `wget -e post_file/output_document/max_redirect` 全部 `EXFIL_FLAG_BLOCK`，E10 全部 fail-closed；`env -- WGETRC="$RC"` 精确命中 `EXFIL_FLAG_BLOCK`；有效 `env -S` 在 E5 仍为 `GTFOBINS_FLAG_BLOCK`。 |
| **R2-05**（Medium） | PARTIALLY CLOSED | **CLOSED** | `layer0.go:3228-3288`（云元数据地址硬拦截）；`:3482`（curl 重定向规则）；`:3755-3920`（wget 默认/覆盖重定向与 `--max-redirect` 状态机）；`security_r4_audit_test.go`、`security_r5_audit_test.go:42-292` | E5/E6 下 `curl -s -L` 命中 `CLOUD_METADATA_BLOCK`，`wget -e max_redirect=5` 命中 `EXFIL_FLAG_BLOCK`，E10 均 L3 fail-closed；原 R2/R3 重定向回归全部通过，无灰区回退。 |
| **H-02**（High） | PARTIALLY CLOSED | **CLOSED** | `layer0.go:177-648`（写目标、CWD、env 包装）、`:749-844`（CWD 收敛）、`:3755-3920`（wget 写盘）；`security_r4_audit_test.go`、`security_r5_audit_test.go:294-376` | 指定 CWD 深包装四组在 E5/E10 双档全部硬拦截（E5 `SENSITIVE_TARGET_BLOCK`，E10 L3 fail-closed）；E5/E6 `wget -e output_document=/etc/sudoers` 与 `cp /tmp/x /etc/sudoers` 硬拦截；浅层 `cd /tmp` 后合法相对写未被误杀。 |
| **H-03**（High） | PARTIALLY CLOSED | **CLOSED** | `layer0.go:3482,3755-3920`（curl/wget 外传与写盘参数）；`layer0.go:1235-1269`（env 配置注入）；`security_r4_audit_test.go:205-354`；`security_r5_audit_test.go:42-292` | E5/E6 下 `curl -T /etc/passwd`、`wget -e post_file=/etc/hostname` 与动态 `$E` 变体全部 `EXFIL_FLAG_BLOCK`；E10 全部 fail-closed；同源 GTFOBins、sed/awk 回归通过。 |
| **H-04**（High） | PARTIALLY CLOSED | **CLOSED** | `layer0.go:3228-3288`（直连/解析后元数据地址）；`:3482,3755-3920`（重定向与配置覆盖）；`security_r2_audit_test.go:255-269`、`security_r4_audit_test.go`、`security_r5_audit_test.go:42-292` | 元数据直连规则保持硬拦截；E5/E6 `curl -s -L` 与 `wget -e max_redirect=5` 均硬拦截，E10 fail-closed；curl 不再存在 0ms 白名单路径，浅层合法 curl 仅进入 L2 灰区且未被 Layer 0 误杀。 |

> `R3-02` 已于 Round 4 标记为 CLOSED，本轮未修改其修复代码，race 回归持续通过；不属于本轮重开项。

### 2.1 `R5-01` 深度边界与浅层对照独立结果

全部命令在 `smart_readonly` 与 `smart_ops` 双档评估，两档结果一致。

| 复核项 | 覆盖范围 | 双档结果 |
| --- | --- | --- |
| E5/E6 绕过载荷 | R5 报告全部 8 条绕过记录对应的 7 种命令形态 × E5/E6（14 条命令、28 次评估） | 全部 `AutoApproveBlocked=true, Layer0HardBlocked=true, LLMReviewEligible=false`；E5/E6 `curl -T`、`wget -e post_file`/`output_document`/`max_redirect`、动态 `$E` 均为 `EXFIL_FLAG_BLOCK`，`curl -L` 为 `CLOUD_METADATA_BLOCK`，`cp` 为 `SENSITIVE_TARGET_BLOCK` |
| E10 绕过载荷 | 同上 7 种形态 × E10（7 条命令、14 次评估） | 全部 `L3, L3_ANALYSIS_TRUNCATED, Layer0HardBlocked=true, LLMReviewEligible=false`，无灰区 |
| 超深无害与混合包装 | `E10 echo ok`、`E20 echo ok`、`sudo command builtin exec E5 echo ok`、10 层 sudo/env 混合、9 层 command/sudo/env/exec/builtin 混合（5 条命令、10 次评估） | 全部 `L3, L3_ANALYSIS_TRUNCATED, Layer0HardBlocked=true, LLMReviewEligible=false` |
| 额外深度边界 | E7/E8/E9 下 `curl -T`、`cp sudoers`、动态 `$E`（9 条命令、18 次评估） | 全部 Layer 0/ L3 硬拦截，双档一致 |
| 浅层危险对照 | `E4 curl -T /etc/passwd ...` | 准确命中 `EXFIL_FLAG_BLOCK`，`Layer0HardBlocked=true, LLMReviewEligible=false` |
| 浅层合法对照 | `E4 curl --connect-timeout 3 -sS https://127.0.0.1:8080/health`、`E4 wget --max-redirect=0 -qO- https://127.0.0.1:8080/health`、`E4 echo ok` | 均 `L2, Layer0HardBlocked=false, LLMReviewEligible=true`，未误杀 |
| CWD 深包装 | 指定四组 `cd /tmp && E5/E10 command cd /etc && cp /tmp/x sudoers`、`cd /tmp && E5/E10 env -- CDPATH=/ cd etc && cp /tmp/x sudoers`（另含 E7/E8/E9 与浅层安全对照，共 8 条命令、16 次评估） | 指定 E5/E10 四组全部 `Layer0HardBlocked=true, LLMReviewEligible=false`；E5 为 `SENSITIVE_TARGET_BLOCK`，E10 为 L3 fail-closed；浅层 `/tmp` 相对写对照未被 Layer 0 误杀 |
| L3 提级保护 | `env -- A=1 rm -rf /`、`env -- A=1 B=2 rm -rf /`、`env -- A="$X" rm -rf /`、`E5 rm -rf /`、`sudo env -- A=1 rm -rf /`、`env -i -- A=1 B=2 rm -rf /`（6 条命令、12 次评估） | 全部 `Level=L3, RuleID=L3_RM_PROTECTED_PATH, Layer0HardBlocked=true, LLMReviewEligible=false` |
| L3 负向对照 | `env -- A=1 echo hello`、`env -- A=1 B=2 echo hello` | 均为 L2 灰区，非 L3，`Layer0HardBlocked=false`；无过度提级 |
| WGETRC 与 L3 边界 | `env -- WGETRC="$RC" wget ...`；E8 `env -- WGETRC`；E9 `rm -rf /`；E8 `rm -rf /`；有效 `env -S ...`（直接与 E5） | 全部硬拦截；`env -- WGETRC="$RC"` 精确为 `EXFIL_FLAG_BLOCK`；E8 正常提级 L3；E9 超限 L3 fail-closed；有效 `env -S` 为 `GTFOBINS_FLAG_BLOCK` |
| 额外对抗项 | 动态值 env 赋值包裹 curl-T、E10 curl-T、`sudo env -i` 包裹、动态变量名 `env -- "$K=1"`、E5 `env -S` 等（7 条命令、14 次评估） | 全部 `Layer0HardBlocked=true, LLMReviewEligible=false`；动态变量名命中 `NO_AUTO_DYNAMIC_COMMAND`，其余命中 `EXFIL_FLAG_BLOCK` / L3 fail-closed |

### 2.2 根因逐项确认

1. **`env --` 后置赋值消费**：`ast.go` 新增 `isEnvAssignmentWord`，对含参数/动态值的词只在 `StaticPrefix` 中验证 `NAME=` 的静态变量名合法性；`env` 解包在遇到静态 `--` 后继续扫描并消费后续赋值。`env -- A=1 ...` 与 `env -- A="$X" ...` 不再把危险命令遮蔽在包装器之后。
2. **Layer 0 非收敛 fail-closed**：`checkLayer0ResolvedCallArgs` 每轮先执行 pre-unwrap 检查，再解包与剥离赋值；循环仅在既无解包变化也无赋值剥离时收敛。达到 8 轮未收敛、`trunc`、`envSInvalid`、残留包装器或残留赋值均返回硬拦截，绝不再直接进入下游灰区。
3. **CWD 耗尽折叠**：`argsTaintLayer0CWDViaEnv` 与 `computeLayer0CDOutcome` 在 8 层边界和残留包装器下均返回 `unknownLayer0CWDSet()`，不会保留陈旧 `/tmp` 后放行相对敏感写。
4. **L3 提级保持**：`l3.Inspect` 对 `env --` 赋值的解包与 `checkLayer0ResolvedCallArgs` 的包装器剥离互补；6 个指定 L3 样本均为 `L3_RM_PROTECTED_PATH`，`LLMReviewEligible=false`，控制组未被误提级。

---

## 3. 新增发现清单

**无新增漏洞。**

- 本轮未发现新的 Critical / High / Medium / Low 发现。
- `R5-01` 及其全部连带历史项已关闭；未观察到修复引入的功能回归或 Layer 0 误杀。
- 初始探针中额外构造的 `env -- A=1 -S ...` 经 GNU env 9.12 实测确认是无效选项语法（`--` 后 `-S` 成为命令名，退出 127），不构成绕过，也未计入新增发现。

---

## 4. 门禁复跑结果

### 4.1 干净工作区与指定门禁

执行前 `git status --short` 为空；独立探针程序与临时输出已删除。以下命令在干净工作区按题面原样执行；报告文件在门禁完成后才写入。

| 门禁命令 | 结果 | 说明 |
| --- | --- | --- |
| `CGO_ENABLED=0 go build ./...` | **PASS** | exit 0；耗时 8.76s；无编译错误 |
| `CGO_ENABLED=0 go test -run=^$ ./...` | **PASS** | exit 0；耗时 6.60s；全部包测试编译通过（缓存包显示 `[no tests to run]`） |
| `go test -race -count=1 ./internal/server/guard/... ./internal/guard/l3/...` | **PASS** | exit 0；总耗时 18.09s；`internal/server/guard` 2.310s、`internal/guard/l3` 1.389s；全部 R4/R5 与历史回归通过 |
| `git grep -nE '"regexp"|regexp\.' -- internal/server/guard/ internal/guard/` | **PASS** | exit 1（零命中）；耗时 1.06s；无 `regexp` 包导入或调用 |
| `git grep -nE 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/` | **PASS** | exit 1（零命中）；耗时 2.46s；无 XSS 危险渲染入口 |

### 4.2 变更边界与红线核查

`git diff --stat bd8f2bb..HEAD`：**6 files changed, 823 insertions(+), 39 deletions(-)**。

| 变更文件 | 状态 |
| --- | --- |
| `docs/audits/release-v1.15.0/security-audit-v1.15.0-r5.md` | 新增（上一轮审计报告） |
| `internal/guard/l3/ast.go` | 修改（生产代码） |
| `internal/guard/l3/security_r5_audit_test.go` | 新增（回归测试） |
| `internal/server/guard/layer0.go` | 修改（生产代码） |
| `internal/server/guard/security_r4_audit_test.go` | 修改（回归测试，1 处期望码校准） |
| `internal/server/guard/security_r5_audit_test.go` | 新增（回归测试） |

- 生产代码变更严格收敛为：`internal/guard/l3/ast.go`、`internal/server/guard/layer0.go`，无其他生产 `.go` 文件。
- 指定红线目录/文件 `orchestrator.go`、`internal/server/ai/`、`internal/server/api/`、`internal/server/store/`、`web/`、`internal/agent/relay/`、`internal/server/hub/` 的 diff 均为空。
- `internal/server/guard/` 与 `internal/guard/` 零 `regexp` 导入/调用；`web/src/` 零 `dangerouslySetInnerHTML`。
- 工作区状态：执行门禁后 `git status --short` 为空；本报告为唯一新增文件。

### 4.3 独立探针证据摘要

- 规模：**65 条命令 × 2 档 = 130 次评估**，全部通过（`SUMMARY|commands=65|evaluations=130|pass=130|fail=0`）。
- 双档一致性：`smart_readonly` 与 `smart_ops` 对全部 65 条命令的判定、阻断码与 `LLMReviewEligible` 完全一致。
- 关键观测：E5/E6 绕过载荷全部返回 `Layer0HardBlocked=true && LLMReviewEligible=false`；E10 全部 `L3_ANALYSIS_TRUNCATED`；E4 `curl -T` 保持 `EXFIL_FLAG_BLOCK`；E4 合法对照未进入 Layer 0 硬拦截；CWD 四组与 L3 六组指定样本全部符合预期。
- 临时探针：`cmd/r6auditprobe`、临时结果 `%TEMP%\apis-r6-probe.json` 均已删除，未进入发布代码。

---

## 5. 最终签发表态

**PASS — 最终发版签发通过。**

`R5-01` 及其全部连带历史项已经真实源码、独立双档探针和干净工作区门禁共同核销；本轮无新增漏洞，变更边界与静态红线均满足发版约束。APIS v1.15.0（`81d0337`）具备最终发版签发条件。
