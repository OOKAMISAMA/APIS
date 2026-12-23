# APIS 外部独立安全审计报告

**最终闭环归档版 · 第六轮终审 GO · 2026-12-23**

> 本文件是 APIS 外部独立安全审计的唯一现行结论。首轮至第五轮的过程性内容已压缩为「审计与整改演进时间线」，表中历史 NO-GO 裁定仅用于记录演进，均已被第六轮最终 **GO** 取代。本报告不是漏洞利用手册；相关机理与验证按负责任披露原则作了适度抽象。

| 项目 | 内容 |
| :--- | :--- |
| 审计对象 | APIS（面向个人开发者的轻量化 AI 交互式运维排障平台）Monorepo |
| 审计性质 | 外部独立安全审计（六轮） |
| 首轮基线 | `v1.6.0`（`49fcd27bb67a16f4f8014856e4fafc5999820c05`） |
| 最终基线 | `HEAD eca6ff2` + 批次 1–7 未提交工作区（`v1.6.0` 之后的修复均位于该工作区） |
| 审计期间 | 2026-12-21 至 2026-12-23 |
| 最终确认 | 2026-12-23 · 第六轮快速终审 |
| 总体评级 | **GO（全部 24 项首轮审计发现与 18 项深度复核延伸项均已闭环验证通过）** |
| 未关闭阻断项 | **0** |
| 新增回归 | **未发现** |
| 公开状态 | 可直接推送至公开仓库的最终闭环归档版 |

**目录**

1. [最终裁定：GO](#1-最终裁定go)
2. [审计与整改演进时间线](#2-审计与整改演进时间线)
3. [第六轮聚焦复核：R-09 终局](#3-第六轮聚焦复核r-09-终局)
4. [首轮 24 项审计发现闭环台账](#4-首轮-24-项审计发现闭环台账)
5. [深度复核延伸项 R-01–R-18 闭环台账](#5-深度复核延伸项-r-01r-18-闭环台账)
6. [第三轮阻断残余 B-1–B-4 映射](#6-第三轮阻断残余-b-1b-4-映射)
7. [双平台最终门禁实测证据](#7-双平台最终门禁实测证据)
8. [已确认的系统安全契约与物理边界](#8-已确认的系统安全契约与物理边界)
9. [负责任披露与存量版本升级指引](#9-负责任披露与存量版本升级指引)
10. [审计范围、方法与局限](#10-审计范围方法与局限)
11. [最终结论](#11-最终结论)

---

## 1. 最终裁定：GO

第六轮仅复核批次 7 针对 **R-09** 的单点外科手术修复与 Windows + WSL2 双平台门禁，不重复发散此前已正式关闭的发现与已接受的边界。结论如下：

- `handleDeleteNode` 已彻底移除 `ListFiltered` 的 `Limit`/`Offset` 分页循环，改为在 `MutateGlobalNodeDeleteScope` 的全局独占锁内一次性调用 `ListIDsByNode`。
- `SessionRepository.ListIDsByNode` 由单条 SQL 原子读快照完成：不依赖可变列 `sessions.updated_at`，不使用 `LIMIT`/`OFFSET`，以不可变 `session_id` 升序返回，并通过 `DISTINCT` 与 `INNER JOIN sessions` 保证去重且只返回仍存在的会话。
- 全局有向无环锁序保持为 `scopeMembershipMu` → 字典序 `scopeLocks` → `o.mu` → 最内层 SQLite 事务；新增路径未引入反向获取或锁内数据库事务反转。
- 205 会话并发对抗场景下枚举出 **205/205** 个唯一、升序的会话，**0 漏锁、0 重复**；`handleDeleteNode` 在 `sess_pg_000` 的 scope RLock 释放前不会完成或删除节点，释放后可正常完成且无死锁。
- Windows 与 WSL2 Linux 原生 ext4 的全量门禁全部 `exit 0`：21/21 有测试 Go 包一次性通过，Linux `-race` 零 DATA RACE；前端 153/153 与 `npm run build` 通过；`linux/amd64`、`linux/arm64` 静态交叉编译通过；`sh -n scripts/install-agent.sh` 通过。

**R-09（以及其承载的 BUG-04 残余）正式关闭。** 全部 24 项首轮审计发现与 18 项深度复核延伸项均为「已关闭」，无任何新阻断项，也未发现回归。**最终裁定：GO。**

---

## 2. 审计与整改演进时间线

> 下表的「当轮裁定」是历史记录，不代表当前状态；当前唯一有效结论是第六轮的 **GO**。

| 轮次 / 日期 | 基线与批次 | 当轮重点 | 当轮裁定（历史） |
| :--- | :--- | :--- | :---: |
| 第 1 轮 · 2026-12-21 | `v1.6.0`（`49fcd27`） | 首轮全面外部审计，产出 24 项原始发现（`SEC-01`–`SEC-17`、`BUG-01`–`BUG-07`）。 | NO-GO |
| 第 2 轮 · 2026-12-22 | 批次 1–3（`2ff742c`、`844f0ea`、`eca6ff2`） | 差分闭环复核（`49fcd27..eca6ff2`）；追加 18 项深度复核延伸项 `R-01`–`R-18`，定位 L3/auto-mode、Provider 凭据、代理 SSRF 与安装链等残余。 | NO-GO |
| 第 3 轮 · 2026-12-22 | 批次 4（工作区） | 关闭 cwd/magic-link、动态目标、解释器载体、OAuth origin 原子性、setup CSRF、限速慢体、撤销持久化、SSE 重连与限流等大批修复；仍确认 `B-1`–`B-4` 四类阻断残余。 | NO-GO |
| 第 4 轮 · 2026-12-22 | 批次 5（工作区） | 关闭 `B-2`、`B-3`、`B-4` 及 `R-10`/`R-12`/`R-13`/`R-16`/`R-18`；`B-1` 的 `pm2` 残余、`R-09` 节点删除快照以及全包时序抖动仍未通过。 | NO-GO |
| 第 5 轮 · 2026-12-23 | 批次 6（工作区） | `B-1` 关闭（`pm2` 从正向白名单彻底移除）；五个抖动用例的同步/计时修复未削弱安全断言；双平台 21/21 全量门禁通过；`R-09` 仅剩「全局锁内 `ListFiltered` 按可变 `updated_at` 分页漂移」。 | NO-GO |
| 第 6 轮 · 2026-12-23 | 批次 7（工作区） | `ListIDsByNode` 单条原子读快照 + `handleDeleteNode` 单一枚举；205 会话对抗与双平台门禁全部通过；`R-09` 关闭。 | **GO** |

---

## 3. 第六轮聚焦复核：R-09 终局

### 3.1 第五轮遗留的阻断残余

第五轮确认 `handleDeleteNode` 在 `MutateGlobalNodeDeleteScope` 的全局独占锁内，仍通过 `ListFiltered` 以 `Limit: 200` + `Offset` 分页枚举受影响会话；该查询按可变的 `sessions.updated_at DESC, id ASC` 排序。`Orchestrator.PrepareUserMessage` 等消息写入路径会在锁外更新 `sessions.updated_at`。读取第一页之后、读取下一页之前，原本位于第二页的会话可能被提升到第一页，导致下一页漏掉该会话并重复另一个 ID。漏掉的会话不会进入 per-session 写屏障，节点删除因而无法等待该会话正在进行的派发。

该残余与并发新增/移除绑定无关，与 `ListFiltered` 的默认 50 条上限也无关；根因是**在全局锁内按可变排序键进行游标分页**。

### 3.2 批次 7 修复与锁序审查

**新增读取接口。** `internal/server/store/repository.go` 为 `SessionRepository` 增加 `ListIDsByNode(ctx, nodeID)`；实现位于 `internal/server/store/sqlite_repos.go` 的 `sqliteSessionRepo.ListIDsByNode`。核心 SQL 为：

```sql
SELECT DISTINCT sn.session_id
FROM session_nodes sn
INNER JOIN sessions s ON s.id = sn.session_id
WHERE sn.node_id = ?
ORDER BY sn.session_id ASC
```

- **单条语句、单一读快照**：SQLite 对单条 `SELECT` 提供一致读快照；没有多轮查询、没有 `LIMIT`/`OFFSET`、没有基于游标的分页。
- **排序键不可变**：只按 `session_id` 升序，不依赖 `updated_at` 等可被并发消息写入改变的值。
- **正确去重与过滤**：`DISTINCT` 抵消多绑定行的重复；`INNER JOIN sessions` 只返回仍存在的会话；空/不存在的节点返回空切片。
- **不持 Go 锁**：查询在取得任何 per-session 写锁之前完成并关闭 `rows`，不把 SQLite 游标或事务带入后续 Go 锁获取阶段。

**删除路径。** `internal/server/api/nodes.go` 的 `Server.handleDeleteNode` 已无任何 `ListFiltered` 调用；它构造 `listAffectedFn`（调用 `Sessions().ListIDsByNode`）与 `deleteFn`（`Nodes().Delete`），交给 `Orchestrator.MutateGlobalNodeDeleteScope`。`MutateGlobalNodeDeleteScope` 在取得 `scopeMembershipMu.Lock()` 之后才调用 `listAffectedFn`，随后 `canonicalizeSessionIDs` 去重、按 `session_id` 升序取得全部 `scopeLocks[sid]` 写锁，执行节点删除并在释放锁前撤销 pending 审批。

**锁序未被破坏。**

```text
scopeMembershipMu（全局独占 Lock）
  → listAffectedFn：ListIDsByNode（单条 SELECT 完整读快照，读完即关闭 rows）
  → scopeLocks[session_id]（唯一化后按 session_id 字典序逐个 Write Lock）
  → o.mu（挂起审批撤销的短叶子锁）
  → SQLite 事务（Nodes().Delete，位于最内层）
```

- `MutateSessionScopeDynamic`、`MutateMultiSessionScope` 与 `MutateGlobalNodeDeleteScope` 均先取得全局 membership 锁，再取得会话锁；其中后两者使用 `canonicalizeSessionIDs` 升序，释放时逆序。
- `getSessionScopeLock` 仅在 `o.mu` 下做短临界区映射查找；`RevokePendingApprovalsForNodes` 只在取出条目后释放 `o.mu`，再向容量为 1 的决策通道发送。
- `SubmitApproval` 与 `executeToolCall` 的 SQLite 读取位于 per-session RLock 内，不反向获取全局 membership 锁；`MutateGlobalNodeDeleteScope` 的读快照在取得会话锁之前结束，**没有持有 SQLite 事务去获取 Go 锁**的路径。
- 复核未发现锁反转、循环等待或新增死锁。

### 3.3 205 会话并发对抗复验

批次 7 同时新增两项回归测试，并由独立 `-overlay` 探针复跑第五轮对抗场景：

| 验证 | 结果 |
| :--- | :--- |
| `internal/server/store` 新增回归：`TestBatch7_R09_ListIDsByNode_CompleteSortedAndImmuneToUpdatedAtDrift` | **PASS**。205 个绑定会话 + 并发 `TouchUpdatedAt`；返回 205 个升序唯一 ID；多节点绑定不重复；其他节点/未绑定会话被排除；删除会话后立即从结果消失。 |
| `internal/server/api` 新增回归：`TestBatch7_R09_DeleteNodeOver200SessionsConcurrentPrepareUserMessageNoMissedLock` | **PASS**。205 个绑定会话；真实 `RunTurn` 暂停在 dispatch，从而持有 `sess_pg_000` 的 scope RLock；并发 `PrepareUserMessage` 持续写入；删除必须等待该 RLock 释放；断言 `listFilteredCalls=0`、`listIDsByNodeCalls=1`、205/205 个升序唯一 ID。 |
| 独立 `-overlay` 探针（Windows，不写入仓库） | **PASS**：`AUDIT6_R09_OVERLAY_PROBE=PASS AFFECTED=205 UNIQUE=205 LIST_CALLS=1 WRITES=300 BLOCKED_WHILE_RLOCK_HELD=true DELETE_AFTER_RELEASE=true NO_DUPLICATES=true`。探针在 `MutateGlobalNodeDeleteScope` 内以真实 `ListIDsByNode` 枚举 205 个会话，持有真实的 `sess_pg_000` scope RLock；RLock 未释放前 `mutateFn` 未运行、删除未完成，释放后完成。 |
| WSL2 ext4 定向 `-race`：`go test -race -count=1 -v -run TestBatch7_R09 ./internal/server/store ./internal/server/api` | **exit 0**，两项新增回归均 PASS。 |

**结论：205/205 个唯一会话全部枚举，0 漏锁、0 重复、0 死锁；删除只在 `sess_pg_000` 的 RLock 释放后完成。** 该结果同时覆盖新增绑定、`DISTINCT` 去重、`INNER JOIN` 过滤与并发 `updated_at` 变更，直接关闭了第五轮的所有 R-09 残余。

### 3.4 批次 7 的变更边界

本轮核对确认批次 7 仅涉及以下文件（无其它源码/配置改动、无临时垃圾文件）：

| 文件 | 变更 |
| :--- | :--- |
| `internal/server/store/repository.go` | `SessionRepository` 增加 `ListIDsByNode`。 |
| `internal/server/store/sqlite_repos.go` | 新增 `sqliteSessionRepo.ListIDsByNode`。 |
| `internal/server/api/nodes.go` | `handleDeleteNode` 改为全局锁内一次性 `ListIDsByNode`，移除 `ListFiltered` 分页。 |
| `internal/server/api/security_batch5_test.go` | 既有 mock 同步适配：`ListIDsByNode` 在返回前触发暂停钩子（配合批次 6 回归）。 |
| `internal/server/store/batch7_r09_test.go` | 新增：205 会话 / 并发 `updated_at` / 去重升序 / 删除后可见性。 |
| `internal/server/api/security_batch7_r09_test.go` | 新增：205 会话 + 并发送消息 + 预持 scope RLock 的端到端回归。 |

前五轮已关闭模块均未被批次 7 触及；双平台全量回归进一步确认没有误伤。

---

## 4. 首轮 24 项审计发现闭环台账

**统计：24/24 已关闭。** 原始严重级别分布：3 Critical、7 High、13 Medium、1 Low。下表「修复落点」均为仓库相对路径及核心符号；「回归测试」为代表性测试名称（均在对应包的 `*_test.go` 中）。

### 4.1 `SEC-01`–`SEC-17`

| 编号 | 级别 | 技术根因 | 最终修复落点（文件 · 符号） | 对应回归测试 | 最终状态 |
| :--- | :---: | :--- | :--- | :--- | :---: |
| SEC-01 | Critical | L3 对相对目标使用未知 cwd，且把 `cd` 失败当成功；默认 cwd 为 `/`，auto-mode 可借相对路径绕过绝对红线；`/proc` magic link 亦可绕过。 | `internal/guard/l3/l3.go` · `InspectWithCWD`、`computeCDOutcome`、`isProtectedTargetPath`；`internal/guard/l3/ast.go` · 路径归一化；`internal/agent/executor/executor.go` · `Executor.Execute`（同一 cwd 传给 L3 与 `cmd.Dir`）；`scripts/install-agent.sh` · systemd `WorkingDirectory` | `TestBatch1_SEC01_UnknownAndRootCWDFailClosed`；`TestBatch4_R01_CDFailureAndProcMagicSymlinks`；`TestBatch1_SEC01_ExecutorBlocksRelativeProtectedTargetsBeforeSpawn` | 已关闭 |
| SEC-02 | Critical | cwd 分支、动态命令/目标、包装器与 brace 展开在达到深度/数量上限时 fail-open；等价破坏工具清单不全。 | `internal/guard/l3/l3.go` · `checkL3StmtsSet`、`checkL3CommandArgs`、`checkL3Redirect`；`internal/guard/l3/ast.go` · `unwrapCommandArgs`、包装器/上限截断转「不可判定」 | `TestBatch1_SEC02_FailOpenBypasses`；`TestBatch4_R02_DynamicPrefixRemovalAndWrappers`；`TestBatch4_R01_R02_R03_R07_AutoModeDefaultDenyMatrix` | 已关闭 |
| SEC-03 | Critical | 编码结果经管道送 shell、解释器内联代码、AWK `system()` 等仅判 L2，被 `auto_mode_until` 自动批准；中心端与 Agent 共用同一实现。 | `internal/guard/l3/l3.go` · `checkL3PipeToShell`、`checkL3Embedded`、`checkL3Script`；`internal/server/guard/auto_mode.go` · `canAutoApproveL2`；`internal/server/guard/engine.go` · `Engine.Evaluate` | `TestBatch1_SEC03_Base64DecodePipeToShell`；`TestBatch4_R03_PipeCompoundTrapInterpAwkSed`；`TestBatch5_B1_AutoModePositiveAllowlist` | 已关闭 |
| SEC-04 | High | 认证节点可自报 `via_relay_node_id` 形成自环/多环；断线递归传播无界，可导致控制面栈溢出。 | `internal/server/hub/hub.go` · `validateViaRelayCandidate`、`wouldCreateRelayCycleLocked`、`markDownstreamRelayLostLocked`（visited + 有界 BFS）、`hydrateFromStore` | `TestBatch1_SEC04_SelfLoopViaRelayRejectedAndNoCrash`；`TestBatch1_SEC04_CycleAndNonRelayTargetsRejected`；`TestBatch1_SEC04_HydrateCorruptedCycleInDBNoCrash` | 已关闭 |
| SEC-05 | High | Cookie 写接口缺少统一的 Origin/CSRF 校验；same-site 简单 `text/plain` POST 可创建并切换默认 LLM Provider 等。 | `internal/server/api/auth.go` · `verifyCookieMutationCSRF`、`verifySameOriginMutation`、`requireSameOriginMutation`；`internal/server/api/settings.go` 等写路由接入 | `TestBatch1_SEC05_GlobalCookieCSRFEnforcement`；`TestBatch4_R06_AuthSetupBlocksCrossSiteAndTextPlain`；`TestBatch4_R17_EmptyBodyMutationsDoNotFalse415` | 已关闭 |
| SEC-06 | High | 修改 Provider `base_url` 时复用旧 API Key / OAuth Token，缺少 origin–凭据绑定，可向新源泄露旧凭据。 | `internal/server/api/settings.go` · `handleUpdateLLMProvider`、`isSameOriginBaseURL`；`internal/server/store/origin.go` · origin 归一化与 CAS 参数；`internal/server/store/sqlite_repos.go` · `UpdateConfigAndOAuth`；`internal/server/ai/providers/factory.go` · `validateAPIKeyBoundOrigin` | `TestBatch1_SEC06_ProviderUpdateCrossOriginClearsAndRequiresNewCredentials`；`TestBatch5_B2_StaleMetadataEditNeverOverwritesNewOriginAPIKey`；`TestBatch5_B2_APIKeyBoundOriginMigrationBackfillAndStoreGuards` | 已关闭 |
| SEC-07 | High | OAuth 撤销/刷新/整行 Provider 更新无协调；在途刷新可把已撤销 token 写回，旧刷新结果可覆盖新 token。 | `internal/server/ai/oauth/codex.go` · `CodexOAuthManager.RevokeProvider`、`coordinateRefresh`、`ApplyOAuthCredentials`；`internal/server/store/sqlite_repos.go` · `UpdateOAuthTokensCAS`；`internal/server/store/migrations.go` · `api_key_bound_origin` | `TestSEC07_RevokeCancelsAndWaitsInflightRefresh_NoTokenResurrection`；`TestSEC07_LLMProvider_UpdateConfigPreservesOAuth_And_UpdateOAuthTokensCAS`；`TestBatch4_R04_BoundOriginMismatchRefusesTokenRelease` | 已关闭 |
| SEC-08 | High | 内置 44 字符公钥先被当作路径检查，共享 cwd 中的同名文件可遮蔽 Ed25519 信任根。 | `scripts/install-agent.sh` · `prepare_signing_pubkey_pem`（严格 Base64 字面量优先）、`validate_signing_pubkey_file` | `TestBatch1_SEC08_InstallScriptPubkeyLiteralPrecedence` | 已关闭 |
| SEC-09 | High | `--user` 安装后配置目录归被管用户；root 重装按路径执行 `chmod/chown` 会跟随 symlink，可本地提权至 root。 | `scripts/install-agent.sh` · `do_install`（umask 077、目录 `-L` 检查、root 锁定、同目录临时文件后 `mv` 替换、`WORK_DIR` 归 root） | `TestBatch1_SEC09_And_SEC01_InstallScriptUserModePermissionsAndWorkingDir` | 已关闭 |
| SEC-10 | High | L1 白名单漏掉写/清空选项（`dmesg --color --clear`、`journalctl --cursor-file`、`curl -H @file`、`sort -o` 等），可被自动执行。 | `internal/server/guard/l1.go` · `validateDmesgL1`、`validateJournalctlL1`、`validateCurlL1`、`validateSortL1`；`internal/server/guard/types.go` · `AutoApproveBlocked` | `TestBatch1_SEC10_L1AllowlistBypasses`；`TestBatch4_R01_R02_R03_R07_AutoModeDefaultDenyMatrix` | 已关闭 |
| SEC-11 | Medium | 登录限速的预占/失败/成功非原子，并发突发可全部放行；私网代理头被默认信任可换桶；Argon2 与 attempts map 无界。 | `internal/server/api/auth.go` · `loginRateLimiter.reserve`/`commitFailure`/`releaseSuccess`、`acquireArgon2Slot`、`handleAuthLogin`；`internal/server/api/server.go` · 周期清理；`cmd/server/main.go` · 转发头信任默认值 | `TestBatch3_SEC11_ConcurrentLoginCannotBypassRateLimit`；`TestBatch3_SEC11_EmptyTrustedProxyCIDRsFailClosed`；`TestBatch3_SEC11_Argon2ConcurrencyBounded` | 已关闭 |
| SEC-12 | Medium | 改密与旧密码登录竞态：登录在改密前读取旧 hash，在 epoch 提升后仍签发有效 token。 | `internal/server/api/auth.go` · `passwordMu` 下的 hash/epoch 快照、`handleAuthChangePassword` 的 epoch 提升与回滚 | `TestBatch3_SEC12_PasswordChangeInvalidatesConcurrentOldLogin`；`TestBatch3_SEC12_DeterministicEpochChangeDuringVerifyRejectsLogin`；`TestBatch4_R15_ChangePasswordAtomicAndLogoutClearsCookie` | 已关闭 |
| SEC-13 | Medium | 全局 LongPoll nonce 缓存无按节点配额；一枚合法节点凭据可用「有效 HMAC + 无效 JSON」填满全局缓存，令所有节点认证失败 10 分钟。 | `internal/server/hub/replay.go` · `nonceReplayCache.CheckAndRecord`、`newNonceReplayCacheWithPerNode`；`internal/server/hub/longpoll.go` · HMAC/时钟/Envelope 校验通过后才记 nonce | `TestBatch3_SEC13_PerNodeQuotaIsolatesOtherNodes`；`TestBatch3_SEC13_InvalidReportJSONDoesNotConsumeReplayQuota`；`TestBatch4_R08_LongPollSustainedHighRateDoesNotSelf401` | 已关闭 |
| SEC-14 | Medium | 系统代理路径对 balanced 云厂商私网不校验；strict 本地 DNS 失败仍放行；代理侧 DNS 可返回不同地址。 | `internal/server/ai/netguard/client.go` · `SafeRoundTripper.RoundTrip`（代理路径本地 DNS 二次校验，失败 fail-closed）；`internal/server/ai/netguard/policy.go` · `Validator.ValidateResolvedIP` | `TestBatch3_SEC14_ProxyPathEnforcesBalancedCloudAndStrictDNSFailClosed`；`TestBatch4_R05_ProxyDNSFailureNeverBypassesLayer1HardBlocks`；`TestBatch5_B3_TrailingDotIPv4BlockedInDirectAndProxyPaths` | 已关闭 |
| SEC-15 | Medium | 手动离线安装/升级把签名设为可选；验签失败不阻断；unsigned 资产自动输出 `--skip-sig-verify`。 | `web/src/pages/nodes/installCommand.ts` · `buildOfflineBinaryInstallCommand`、`buildManualUpgradeCommand`；`NodeDrawer.tsx`、`ManualUpgradeModal.tsx` 的默认不跳过/状态重置；`scripts/install-agent.sh` · 验签失败即 `die` | `TestSecurityRegression_F07_InstallScriptAndReleaseSignature`；`web/src/pages/nodes/installCommand.test.ts`（离线/手动命令验签链路）；WSL2 `sh`/`bash` 实跑校验 | 已关闭 |
| SEC-16 | Medium | 升级请求签名输入未覆盖 `BusyPolicy` / `DrainTimeoutSec`，已签名字段可被中间层改写。 | `internal/protocol/exec_sign.go` · `BuildUpgradeReqSigningInput`（`apis-upgrade-v2` 域）、`VerifyUpgradeReq`；`internal/server/hub/dispatch.go` · `Hub.DispatchUpgrade`（按 capability 协商 v2/v1） | `TestBatch3_SEC16_DispatchUpgradeNegotiatesV2AndLogsV1Fallback`；`TestBatch4_R16_StrictModeDisablesLegacyV1Fallback`；`TestBatch5_R16_DockerComposePassesThroughLegacyUpgradeSigFlag` | 已关闭 |
| SEC-17 | Low | JWT 登出撤销只保存在内存；服务重启后已登出 token 在过期前重新有效。 | `internal/server/store/migrations.go` · `revoked_jtis`；`internal/server/store/sqlite_repos.go` · `sqliteRevokedTokenRepo.Revoke`/`ListActive`/`DeleteExpired`；`internal/server/api/auth.go` · `revokeJTI`、启动加载与周期清理 | `TestBatch3_SEC17_RevokedJTIPersistsAcrossServerRestart`；`TestBatch4_R15_ChangePasswordAtomicAndLogoutClearsCookie` | 已关闭 |

### 4.2 `BUG-01`–`BUG-07`

| 编号 | 级别 | 技术根因 | 最终修复落点（文件 · 符号） | 对应回归测试 | 最终状态 |
| :--- | :---: | :--- | :--- | :--- | :---: |
| BUG-01 | Medium | 消息按 `created_at`（毫秒精度）+ 随机 ID 排序；同毫秒时 `tool_result` 可排在 `tool_call` 前，破坏 Prompt 与 Rollup 安全切点。 | `internal/server/store/migrations.go` · v10 `seq` 回填；`internal/server/store/sqlite_repos.go` · `sqliteMessageRepo.Create`（事务内 `MAX(seq)+1`）、`ListBySession`（`created_at, seq, rowid`） | `TestBUG01_SameMillisecondMessageOrderPreservesInsertionSeq`；`TestBUG01_SameMillisecondToolFail_TransformAndRollupSafeCut` | 已关闭 |
| BUG-02 | Medium | SSE `switchSession` 早退使服务端过滤停在旧会话；事件丢失/断线缺少 replay 与重水化。 | `web/src/lib/sse.ts` · `APISSEClient.switchSession`；`internal/server/api/sse.go` · `subscribeWithReplay`、`Publish`、`drainSSEQueue`；`web/src/pages/workbench/useWorkbenchController.ts` · 重连/重拉详情 | `TestBatch2_BUG02_SSE_LastEventIDReplay_And_ResyncRequiredOnOverflowOrGap`；`TestBatch2_BUG02_SSEBrokerQueueOverflowMarksResyncRequired`；`web/src/lib/sse.test.ts`（BUG-02 用例） | 已关闭 |
| BUG-03 | Medium | 通用 `Session.Update` 无条件写 `auto_mode_until`；并发标题/节点/消息更新可写回旧快照，抵消已成功关闭的全自动模式。 | `internal/server/store/sqlite_repos.go` · `Session.Update` 移除该列写入、`SetAutoModeUntil`、`ClearAutoModeIfExpired`；`internal/server/ai/orchestrator.go` · 列级 CAS 与 per-session 锁 | `TestBUG03_SessionUpdateDoesNotOverwriteDisabledAutoMode`；`TestBatch2_BUG03_ConcurrentPatchAndDisableAutoMode` | 已关闭 |
| BUG-04 | Medium | 移除会话节点不撤销 pending 审批、不使旧 scope 快照失效；最终节点删除级联的枚举也受分页漂移影响。 | `internal/server/ai/orchestrator.go` · `MutateSessionScopeDynamic`、`MutateMultiSessionScope`、`MutateGlobalNodeDeleteScope`、`RevokePendingApprovalsForNodes`、`executeToolCall` 的 RLock；`internal/server/api/sessions.go`、`nodes.go` 接入口；`internal/server/store/sqlite_repos.go` · `ListIDsByNode` | `TestBUG04_RemoveNodeWhilePending_MustBlockDispatchOnApproval`；`TestBatch4_R09_ConcurrentRemoveNodeAndSubmitApproval_ZeroPostRemovalDispatch`；`TestBatch6_R09_DeleteNodeGlobalBarrierBlocksConcurrentAddSessionNodes`；`TestBatch7_R09_DeleteNodeOver200SessionsConcurrentPrepareUserMessageNoMissedLock` | 已关闭 |
| BUG-05 | Medium | API 的 `max_steps`/`extra_steps` 可覆盖 Provider 1..100 熔断上限；单轮 `tool_calls` 数量/并发无上限而只计 1 步。 | `internal/server/ai/types.go` · 默认/硬上限；`internal/server/ai/orchestrator.go` · 单轮 tool-call 上限、并发信号量、continue/累计步数；`internal/server/api/sessions.go` · 步数参数约束 | `TestBUG05_MaxStepsCannotOverrideProviderOrGlobalCap`；`TestBUG05_SingleTurnToolCallsCapAndBoundedConcurrency`；`TestBatch2_BUG05_LargeMaxStepsAndUnpausedContinueRejected` | 已关闭 |
| BUG-06 | Medium | timeout/cancel 只杀负 PGID；`setsid` 逃逸后代不被清理；正常退出不扫描后代。 | `internal/agent/executor/process_linux.go` · `preparePlatformCmd`（任务 token）、`sampleDescendantsLoop`、`cleanupDescendants`、`safeSignalPID`；`internal/agent/executor/descendants_proc.go` · `discoverTaskDescendants`；`internal/agent/executor/reaper_linux.go` · `StartProtectedSubprocess`、`orphanReaper`；`internal/agent/executor/executor.go` · `Executor.Execute` | `TestBatch3_BUG06_DiscoverTaskDescendantsCatchesSetsidAndDoubleFork`；`TestLinuxSetsidEscapedDescendantKilledOnTimeout`；`TestBatch5_B4_NormalExitKillsEnvWipedSetsidOrphanAndProtectsExternalSubprocess`；`TestBatch4_R11_SubreaperDoesNotStealUnregisteredDirectChild` | 已关闭 |
| BUG-07 | Medium | 入站 LLM SSE 单行/事件/总字节/事件数无上限；出站 SSE 无写 deadline，慢客户端可长期占用。 | `internal/server/ai/wire/sse.go` · `SSEDecoder`（`DefaultMaxSSEStreamBytes`、`DefaultMaxSSEEvents`）；`internal/server/ai/wire/ollama_chat.go` · NDJSON 上限；`internal/server/api/sse.go` · `handleEvents` 的写 deadline 与订阅数上限；Wire builders（R-12） | `TestBatch3_BUG07_SSEConnectionLimitEnforced`；`TestBatch3_BUG07_SSEDecoderTotalStreamBytesCap`；`TestBatch3_BUG07_SSEWriteDeadlineDropsStalledClientAndUnsubscribes`；`TestBatch4_R12_WireBuildersLinearManySmallDeltas` | 已关闭 |

---

## 5. 深度复核延伸项 R-01–R-18 闭环台账

**统计：18/18 已关闭。** 级别分布：3 Critical、4 High、8 Medium、3 Low。延伸项来自第二轮深度复核；其对应的原始发现与修复批次见时间线。

| 编号 | 级别 | 技术根因 | 最终修复落点（文件 · 符号） | 对应回归测试 | 最终状态 |
| :--- | :---: | :--- | :--- | :--- | :---: |
| R-01 | Critical | `cd` 失败被按成功传播；`/proc/*/root`、`/proc/*/task/*/root`、`/proc/*/fd/*` magic link 未归一化，相对路径红线可被绕过。 | `internal/guard/l3/l3.go` · `computeCDOutcome`（成功/失败 cwd 并集）、`InspectWithCWD`、`isProtectedTargetPath`；`internal/guard/l3/ast.go` · `normalizeMagicProcPath`（`path.Clean` 之前解析） | `TestBatch4_R01_CDFailureAndProcMagicSymlinks`；`TestBatch4_R01_R02_R03_R07_AutoModeDefaultDenyMatrix` | 已关闭 |
| R-02 | Critical | 动态写入前缀可含 `..` 逃出 `/tmp` 到设备/危险目标；`flock` 等包装器缺失；动态重定向/dd/tee 仍自动批准。 | `internal/guard/l3/l3.go` · `checkL3Redirect`、`checkL3DD`、`isRawDeviceOrSysrqTarget`、动态目标 fail-closed；`internal/guard/l3/ast.go` · `unwrapCommandArgs`（`flock`/包装器展开） | `TestBatch4_R02_DynamicPrefixRemovalAndWrappers`；`TestBatch4_R01_R02_R03_R07_AutoModeDefaultDenyMatrix` | 已关闭 |
| R-03 | Critical | 管道右端复合命令、`trap`、进程替换、脚本文件/`source`、解释器分离值选项、AWK 反斜线续行、GNU sed `e` 未被 L3/no-auto；随后还发现 auto-mode 的静态执行载体白名单与 `pm2` 名称/路径二义性。 | `internal/guard/l3/l3.go` · `checkL3PipeToShell`、`checkL3Script`、`checkL3Embedded`；`internal/guard/l3/ast.go` · 解释器/AWK/sed 规则；`internal/server/guard/auto_mode.go` · `canAutoApproveL2`（仅 5 类正向白名单，`pm2` 全部排除）；`internal/server/guard/engine.go` · `Engine.Evaluate` | `TestBatch4_R03_PipeCompoundTrapInterpAwkSed`；`TestBatch5_B1_AutoModePositiveAllowlist`；`TestBatch6_B1_PM2ExcludedFromAutoModeAllowlist` | 已关闭 |
| R-04 | High | OAuth 的 origin 与凭据更新不在同一事务；`UpdateConfig` 可回退 `base_url` 并保留新 OAuth，或跨源 OAuth 失败后留下旧 token。 | `internal/server/api/settings.go` · `handleUpdateLLMProvider`（`UpdateConfigAndOAuth` + 期望值 CAS）；`internal/server/store/origin.go` · `ProviderConfigUpdateParams`（`ExpectedBaseURL`/`ExpectedAPIKeyEncrypted`/`ExpectedOAuthVersion`）；`internal/server/store/sqlite_repos.go` · `UpdateConfigAndOAuth`；`internal/server/ai/oauth/codex.go` · `RebindPendingCredentialsForOrigin`；`internal/server/ai/providers/factory.go` · `validateAPIKeyBoundOrigin`/`validateTokenBoundOrigin` | `TestBatch4_R04_UpdateConfigCannotLeaveCrossOriginOAuthMismatch`；`TestBatch4_R04_BoundOriginMismatchRefusesTokenRelease`；`TestBatch5_B2_StaleMetadataEditNeverOverwritesNewOriginAPIKey`；`TestBatch5_B2_BuildFromProviderRejectsAPIKeyOriginMismatch` | 已关闭 |
| R-05 | High | 本地 DNS 验证结果未绑定代理的实际出口解析；本地 DNS 失败/allowlist 分支可放行；尾点 IPv4 的规范化与校验不一致。 | `internal/server/ai/netguard/client.go` · `SafeRoundTripper.RoundTrip`（Layer 1 硬阻断先于 DNS；本地解析失败对 strict / 非本地 balanced fail-closed）；`internal/server/ai/netguard/policy.go` · `ValidateTargetURL`、`normalizeHostname`、`isNonCanonicalIPLiteral` | `TestBatch4_R05_ProxyDNSFailureNeverBypassesLayer1HardBlocks`；`TestBatch5_B3_TrailingDotIPv4BlockedInDirectAndProxyPaths`；`TestBatch3_SEC14_ProxyPathEnforcesBalancedCloudAndStrictDNSFailClosed` | 已关闭 |
| R-06 | High | 未初始化的 `/auth/setup` 可被跨站 `text/plain` JSON 请求抢先在合法管理员之前初始化。 | `internal/server/api/auth.go` · `verifyPublicJSONSetupCSRF`、`handleAuthSetup`（Origin / `Sec-Fetch-Site` / Content-Type 校验） | `TestBatch4_R06_AuthSetupBlocksCrossSiteAndTextPlain` | 已关闭 |
| R-07 | High | `sort -T/--temporary-directory` 仍为 L1 写路径；被降至 L2 的写/读泄漏命令缺少 `AutoApproveBlocked`，自动模式仍可批准。 | `internal/server/guard/l1.go` · `validateSortL1`；`internal/server/guard/types.go` · `AutoApproveBlocked`；`internal/server/guard/auto_mode.go` · 默认拒绝 | `TestBatch4_R01_R02_R03_R07_AutoModeDefaultDenyMatrix`；`TestBatch1_SEC10_L1AllowlistBypasses` | 已关闭 |
| R-08 | Medium | LongPoll 的每节点 nonce 配额与正常流式输出不匹配，正常节点可耗尽自身桶；全局上限可被合法节点填满；时钟窗口与重放窗口不一致。 | `internal/server/hub/replay.go` · `newNonceReplayCacheWithPerNode`（20,000/节点、500,000 全局）；`internal/server/hub/types.go` · `AuthClockSkew`（±90s）/`NonceReplayWindow`（180s） | `TestBatch4_R08_LongPollSustainedHighRateDoesNotSelf401`；`TestBatch3_SEC13_PerNodeQuotaIsolatesOtherNodes`；`TestHubSecurity_LongPollAntiReplayClockSkewAndQueryRejection` | 已关闭 |
| R-09 | Medium | 最后一次 scope 检查与 `DispatchCommand` 间的 TOCTOU；节点删除的受影响会话枚举不在屏障内；最终残余是全局锁内 `ListFiltered` 按可变 `updated_at` 分页漂移。 | `internal/server/store/repository.go` · `SessionRepository.ListIDsByNode`；`internal/server/store/sqlite_repos.go` · `sqliteSessionRepo.ListIDsByNode`；`internal/server/api/nodes.go` · `handleDeleteNode`；`internal/server/ai/orchestrator.go` · `MutateGlobalNodeDeleteScope`、`MutateSessionScopeDynamic`、`MutateMultiSessionScope`、`executeToolCall` 的 RLock | `TestBatch4_R09_ConcurrentRemoveNodeAndSubmitApproval_ZeroPostRemovalDispatch`；`TestBatch5_R09_MutateMultiSessionScopeAndDynamicBarrier`；`TestBatch6_R09_DeleteNodeGlobalBarrierBlocksConcurrentAddSessionNodes`；`TestBatch7_R09_DeleteNodeOver200SessionsConcurrentPrepareUserMessageNoMissedLock`；`TestBatch7_R09_ListIDsByNode_CompleteSortedAndImmuneToUpdatedAtDrift`；独立 `-overlay` 探针 | 已关闭 |
| R-10 | Medium | `resync_required` 先于旧队列清空；旧 delta 可回退终态；重水化未保留停止态、`setMessages` 覆盖并发 SSE、Last-Event-ID 非单调、乐观消息可能被删。 | `internal/server/api/sse.go` · `drainSSEQueue`、`handleEvents`、`subscribeWithReplay`；`web/src/lib/sse.ts` · `switchSession`、lastEventId 单调；`web/src/pages/workbench/useWorkbenchController.ts`；`web/src/pages/workbench/timelineHelpers.ts` · `mergeLoadedMessages` | `TestBatch4_R10_SSEQueueOverflowDrainsStaleBeforeResyncRequired`；`TestBatch2_BUG02_SSE_LastEventIDReplay_And_ResyncRequiredOnOverflowOrGap`；`web/src/lib/sse.test.ts`（R-10 用例）；`web/src/pages/workbench/timelineHelpers.test.ts`（R-10 用例） | 已关闭 |
| R-11 | Medium | 采样 goroutine 先于 `taskToken` 写入形成 DATA RACE；正常退出未清理清空环境变量并 `setsid` 的快进程；subreaper 抢收与 PID 复核缺陷。 | `internal/agent/executor/process_linux.go` · `attachProcessGroup`、`stopSampler`、`sampleDescendantsLoop`、`safeSignalPID`；`internal/agent/executor/descendants_proc.go` · `discoverTaskDescendants`；`internal/agent/executor/reaper_linux.go` · `StartProtectedSubprocess`、`orphanReaper`；`internal/agent/updater/verifier.go` 受保护子进程 | `TestBatch5_B4_NormalExitKillsEnvWipedSetsidOrphanAndProtectsExternalSubprocess`；`TestBatch5_B4_SafeSignalPIDRejectsZeroExpectedStartTime`；`TestBatch4_R11_SubreaperDoesNotStealUnregisteredDirectChild`；`TestLinuxSetsidEscapedDescendantKilledOnTimeout` | 已关闭 |
| R-12 | Medium | wire 文本累积使用 `+=`，限额内仍形成二次方复制；OpenAI Responses 重复 `output_item.done`/delta 后重建 Builder 并复制全文。 | `internal/server/ai/wire/openai_chat.go`、`openai_responses.go`、`gemini_generate.go`、`ollama_chat.go` · per-stream `strings.Builder` 累积 | `TestBatch4_R12_WireBuildersLinearManySmallDeltas`；`TestBatch5_R12_OpenAIResponsesRepeatedDoneDeltaLinearAlloc` | 已关闭 |
| R-13 | Medium | 离线命令在 cwd 固定文件名写入/验签，使用 bash-only `pipefail`；`printf '-----BEGIN…'` 被当选项；弹窗状态未随关闭重置。 | `web/src/pages/nodes/installCommand.ts` · `buildOfflineBinaryInstallCommand`（`mktemp -d` / `trap`、无 cwd 固定名、`printf '%s\n'`、`set -eu`）；`AddNodeModal.tsx` 的代次/卸载保护与状态重置；`NodeDrawer.tsx` | `web/src/pages/nodes/installCommand.test.ts`（R-13 用例）；WSL2 真实 `sh`/`bash` 执行生成的离线命令 | 已关闭 |
| R-14 | Medium | 登录限速在读取 body 前预占且无读超时，慢 body 可长期占满 `inFlight`；改密接口未复用限速器。 | `internal/server/api/auth.go` · `authBodyReadTimeout`（5s）、`handleAuthLogin`、`handleAuthChangePassword`、`loginRateLimiter.reserve` | `TestBatch4_R14_SlowBodyDoesNotExhaustLoginRateLimiterAndChangePasswordRateLimited`；`TestBatch3_SEC11_ConcurrentLoginCannotBypassRateLimit` | 已关闭 |
| R-15 | Low | 改密 hash/epoch 为两次独立写入；revoked JTI 先内存后 DB；logout 在 DB 失败时仍保留 Cookie。 | `internal/server/api/auth.go` · `handleAuthChangePassword`（`passwordMu` 快照 + epoch）、`revokeJTI`（先 DB 后内存）；`internal/server/store/sqlite_repos.go` · `RevokedTokenRepository` | `TestBatch4_R15_ChangePasswordAtomicAndLogoutClearsCookie`；`TestBatch3_SEC12_DeterministicEpochChangeDuringVerifyRejectsLogin`；`TestBatch3_SEC17_RevokedJTIPersistsAcrossServerRestart` | 已关闭 |
| R-16 | Low | 旧 Agent 的 v1 升级签名回退不含新增排空字段；Compose 未透传 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1`，严格模式不生效。 | `internal/protocol/exec_sign.go` · `BuildUpgradeReqSigningInput`（v2 域）；`internal/server/hub/dispatch.go` · `Hub.DispatchUpgrade`；`cmd/server/main.go` · `parseBoolEnv`；`docker-compose.yml` 透传开关 | `TestBatch3_SEC16_DispatchUpgradeNegotiatesV2AndLogsV1Fallback`；`TestBatch4_R16_StrictModeDisablesLegacyV1Fallback`；`TestBatch5_R16_DockerComposePassesThroughLegacyUpgradeSigFlag` | 已关闭 |
| R-17 | Medium | 旧中间件在 Bearer/空 body 判定前强制 JSON Content-Type，合法 Cookie/Bearer 空 body 的取消、rescan、logout、DELETE 等误返 415。 | `internal/server/api/auth.go` · `verifyCookieMutationCSRF` / `requireSameOriginMutation` 的 Content-Type 规则修正 | `TestBatch4_R17_EmptyBodyMutationsDoNotFalse415` | 已关闭 |
| R-18 | Low | APNG 首个 IEND 后的尾随数据可通过；`.dockerignore` 漏项；`setfacl -b` 的失败返回在无工具/不支持时被忽略（fail-open）。 | `internal/server/attachments/validate.go` · `checkPNGAnimated`（拒绝 IEND 后尾随字节）；`.dockerignore`；`scripts/install-agent.sh` · `has_extended_acl`、`clear_extended_acl` | `TestBatch4_R18_ValidateImageRejectsTrailingDataAfterPNGIEND`；`TestBatch3_P2_ValidateImageRejectsAPNGAndAllowsStaticPNG`；WSL2 ACL 四态矩阵（见 §8.5） | 已关闭 |

---

## 6. 第三轮阻断残余 B-1–B-4 映射

`B-1`–`B-4` 不是另计的四项发现，而是第三轮对 `R-03`、`R-04`、`R-05`、`R-11` 中仍构成阻断的残余焦点所设的追加编号。四者均已在第五轮结束前关闭。

| 编号 | 对应延伸项 | 级别（承接对应 R 项） | 技术根因（最后残余焦点） | 最终修复落点与回归测试 | 最终状态 |
| :---: | :---: | :---: | :--- | :--- | :---: |
| B-1 | R-03 | Critical | `auto_mode_until` 自动批准任意静态执行载体；最后为 `pm2 start` 的无扩展名脚本/配置文件二义性。 | `internal/server/guard/auto_mode.go` · `canAutoApproveL2` 只保留 `systemctl`、`service`、`docker`/`podman`、`nginx`、`supervisorctl`；`pm2` 从分派和参数分支彻底移除。`TestBatch5_B1_AutoModePositiveAllowlist`、`TestBatch6_B1_PM2ExcludedFromAutoModeAllowlist`。 | 已关闭 |
| B-2 | R-04 | High | 元数据并发编辑回写旧 API Key 到新 origin；OAuth 更新失败留下错配。 | v12 迁移 `api_key_bound_origin` 回填；`UpdateConfigAndOAuth` 的 `ExpectedBaseURL`/`ExpectedAPIKeyEncrypted`/`ExpectedOAuthVersion` CAS；`BuildFromProvider` 与 `ModelFetcher` 在 origin 失配/缺失时 fail-closed。`TestBatch5_B2_*`（3 项）、`TestBatch4_R04_*`。 | 已关闭 |
| B-3 | R-05 | High | 尾点 IPv4 在本地 DNS 失败、代理空结果或 allowlist 分支绕过 Layer 1。 | `internal/server/ai/netguard/policy.go` · 规范化/非规范 IP 硬阻断；`client.go` · 代理路径在 DNS 前执行硬阻断并在 strict/非本地 balanced 下 fail-closed。`TestBatch5_B3_TrailingDotIPv4BlockedInDirectAndProxyPaths`、`TestBatch4_R05_ProxyDNSFailureNeverBypassesLayer1HardBlocks`。 | 已关闭 |
| B-4 | R-11 | Medium | `taskToken` DATA RACE；正常退出时清空环境变量并 `setsid` 的孤儿漏收；PID 复用复核与 subreaper 抢收。 | `internal/agent/executor/process_linux.go` · `taskToken` 在采样前写入、`stopSampler` 等待退出、`safeSignalPID` 拒绝 `expectedStartTime == 0`；`descendants_proc.go`、`reaper_linux.go` 的归属/保护逻辑。WSL2 `-race` 全绿；`TestBatch5_B4_*`、`TestBatch4_R11_*`、`TestLinuxSetsidEscapedDescendantKilledOnTimeout`。 | 已关闭 |

---

## 7. 双平台最终门禁实测证据

### 7.1 环境与执行方式

- **Windows**：amd64，Go 1.27.5，Node v24.15.0，npm 11.12.1。
- **WSL2**：Arch Linux，内核 `6.18.58.1-microsoft-standard-WSL2`（x86_64），Go 1.27.5，gcc 16.2.1。
- **Linux 执行目录**：源码镜像放在 `/tmp/apis-verify-*`，挂载为独立 ext4 环回镜像（`findmnt` 显示 `FSTYPE=ext4`、`SOURCE=/dev/loop0`）；镜像排除 `.git`、`web/node_modules`（以及 gitignore 的 `web/dist` 构建产物）。所有 `-race` 均在 ext4 内执行，不在 `/mnt` 挂载上执行；退出时通过 `trap` 卸载、删除镜像与源码目录，确认无残留。
- **只读约束**：除本报告文件外，未修改任何项目源码、测试、脚本或配置；未创建提交。`-overlay` 探针、临时测试与构建产物均在仓外创建并清理。

### 7.2 门禁结果

| 平台 / 命令 | 退出码 | 实测结果 |
| :--- | :---: | :--- |
| Windows `git status -s` / `git diff --stat` | **0** | 76 个已跟踪文件修改 + 19 个未跟踪项（18 个新增源码/测试 + 本报告）；无临时探针或垃圾文件。`git diff --stat`：76 files changed, 4318 insertions(+), 898 deletions(-)（仅已跟踪文件的相对 `HEAD eca6ff2` 差分）。 |
| Windows `go vet ./...` | **0** | 无告警。 |
| Windows `go test -count=1 ./...`（不加 `-p 1`） | **0** | **21/21** 个有测试 Go 包一次性通过；`scripts`、`web` 无 Go 测试文件。 |
| Windows `cd web && npm test` | **0** | **153 tests / 153 pass / 0 fail**（38 suites）。 |
| Windows `cd web && npm run build` | **0** | `tsc --noEmit && vite build` 通过；**2002 modules transformed**；仅有 Vite 大 chunk 提示（非阻断）。 |
| WSL2 ext4 镜像 `go vet ./...` | **0** | 无告警。 |
| WSL2 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/agent` | **0** | `file` 确认 `ELF 64-bit LSB executable, x86-64 ... statically linked`；产物位于 `/tmp` 并已删除。 |
| WSL2 `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/agent` | **0** | `file` 确认 `ELF 64-bit LSB executable, ARM aarch64 ... statically linked`；产物位于 `/tmp` 并已删除。 |
| WSL2 ext4 `go test -race -count=1 ./...` | **0** | **21/21** 有测试包一次性通过，**零失败、零 DATA RACE**；`scripts`、`web` 无 Go 测试文件。 |
| WSL2 ext4 定向 `-race`：`go test -race -count=1 -v -run TestBatch7_R09 ./internal/server/store ./internal/server/api` | **0** | 两项新增回归均 PASS（详见 §3.3）。 |
| WSL2 `sh -n scripts/install-agent.sh` | **0** | POSIX shell 语法检查通过。 |

### 7.3 清理与工作区完整性

- WSL2 `trap` 清理后：验证目录、ext4 镜像、loop 设备与临时源码镜像均不存在；未在仓库残留文件。
- Windows 复核前后 `git status` 一致；未生成额外未跟踪文件。
- 最终变更文件仍为 76 个已跟踪修改与 19 个未跟踪项（其中 18 个为批次 1–7 新增源码/测试，另 1 个为本报告）。

---

## 8. 已确认的系统安全契约与物理边界

> 以下各项为前五轮与第六轮共同确认的**系统安全契约或物理边界**，均已明确接受，**不是未关闭项**。部署方应按此配置；它们不降低上述 24+18 项的「已关闭」结论。

### 8.1 `auto_mode_until` 5 类低风险运维命令正向白名单

`auto_mode_until` 期间，L2 命令默认拒绝自动批准，只有同时满足严格 AST 结构门与以下 5 类正向白名单之一才可自动批准：

1. `systemctl`（受限子命令与安全 unit）
2. `service`
3. `docker` / `podman`
4. `nginx`
5. `supervisorctl`

AST 门要求单条、静态、无重定向、无管道/串联/复合块/子 shell/控制流、无环境赋值、无动态展开与未引用 glob、命令名称为无路径静态字面量，并按命令族逐项校验参数。`pm2` 已从命令分派与合法参数分支**全部移除**：其进程名/脚本路径二义性无法用静态 AST 证明安全，所有 `pm2` 命令均需人工审批。`tar`、`git`、`make`、`zip`、`rsync`、`ssh`、`openssl`、`find`、`curl` 等未建模的 L2 命令同样默认拒绝自动批准。L1 只读白名单与 L3 绝对红线不受影响；**L3 在任何模式下都不会被自动批准**。

实现：`internal/server/guard/auto_mode.go` · `canAutoApproveL2Stmt`、`canAutoApproveL2CallExpr`、各 `allowAuto*`；`internal/server/guard/engine.go` · `Engine.Evaluate`。

### 8.2 外部 `HTTP_PROXY` / `HTTPS_PROXY` 的代理出口 DNS 信任边界

配置系统代理时，目标主机名最终由代理侧重新解析；本地 `netguard` 的 DNS 校验结果不能绑定代理实际连接的 IP。部署方需信任所配置的外部代理，或通过出口网络策略控制其解析结果。

本仓库已尽量收紧该路径：无论直连还是代理，Layer 1 硬阻断（云元数据主机名、非规范/尾点 IP 字面量等）在本地 DNS 之前执行；代理路径会做二次本地 DNS 校验，DNS 失败时对 `strict` 与非 local-capable 的 `balanced` fail-closed（除非显式 allowlist）；尾点与规范 IPv4/IPv6 已统一归一化。仍然存在的是**代理侧 DNS 的信任边界**，不是可在本机静态代码中消除的漏洞。

实现：`internal/server/ai/netguard/client.go` · `SafeRoundTripper.RoundTrip`（Step 1–2 与代理路径二次校验）；`internal/server/ai/netguard/policy.go` · `ValidateTargetURL`、`ValidateResolvedIP`。

### 8.3 静态分析对运行时 `ln -s` 的物理边界

L3 是静态 AST 分析器：它可以归一化词法路径、所有可能的 cwd（含 `cd` 成功/失败分支）与 `/proc` magic symlink；但它**不能获知命令运行时才创建或改变的任意文件系统符号链接**。这是静态分析对动态文件系统状态的物理边界。

因此，L3 不应被当作通用 OS 沙箱使用。防护还依赖：配置/工作目录由 root 持有且不可被非特权用户改写、L2 人工审批、文件权限与最小权限运行。审计确认该边界已声明并接受，不将其重新列为阻断项。

实现位置：`internal/guard/l3/l3.go` · `InspectWithCWD`、`computeCDOutcome`、`isProtectedTargetPath`；cwd 与 magic link 处理见 `internal/guard/l3/ast.go`。

### 8.4 Linux 无 cgroup v2 委托下的极端快退孤儿边界

- **有 cgroup v2 子树委托**（如 systemd `Delegate=yes`）：每条命令进入独立 cgroup v2 叶子，清理时使用内核级 `cgroup.kill`，可隔离清空环境变量、毫秒级 `setsid` 的孤儿。
- **无 cgroup v2 委托**（非特权 `--user` 或受限容器）：回退到 `Setpgid`、`waitid(WEXITED|WNOWAIT)` 领导者钉住、`PR_SET_CHILD_SUBREAPER`、约 150ms 的 `/proc` 采样、`_APIS_EXEC_SCOPE` 环境 token 与被收养孤儿的 StartTime 归属。

声明的物理边界：在无 cgroup v2 委托时，一个清空环境变量（`env -i`）、在不足 100ms 内调用 `setsid` 且与兄弟任务并发的进程，无法在兄弟任务排空之前 100% 归因到单一任务；它会在兄弟任务退场后收敛。建议生产环境启用 cgroup v2 子树委托以获得内核级隔离。

实现：`internal/agent/executor/process_linux.go` 第 18–31 行注释及 `tryAttachTaskCgroupV2`、`sampleDescendantsLoop`、`cleanupDescendants`、`safeSignalPID`；`internal/agent/executor/reaper_linux.go` · `StartProtectedSubprocess`、`orphanReaper`。

### 8.5 精简镜像无 `setfacl` 且无扩展 ACL 的兼容策略

安装/升级脚本的 ACL 清理契约如下（实现：`scripts/install-agent.sh` · `has_extended_acl`、`clear_extended_acl`）：

- 有 `setfacl` 且检测到扩展 ACL：必须 `setfacl -b` 清理成功；失败即 `die`（fail-closed）。
- 有 `setfacl` 且无扩展 ACL：无需清理，继续安装。
- 无 `setfacl`、有扩展 ACL：必须 `die` 并提示安装 `acl` 包或手工移除（fail-closed）。
- 无 `setfacl`、无扩展 ACL：兼容放行（精简镜像的受支持路径）。

WSL2 已对四种情形实测通过。

### 8.6 `::1` 本地 Provider 的 Layer 2 契约

`https://[::1]/` 是规范的 IPv6 loopback 地址，**不是**尾点/非规范数字 IP 的绕过路径。`strict` 默认按 Layer 2 阻断；`balanced` 对 local-capable provider 可按产品契约放行；`allow_private` 或显式 allowlist 也可放行。若要把 `::1` 改成无条件 Layer 1 阻断，将改变「允许本机 Ollama / 显式私网 allowlist」的既有产品契约，属于另一项策略变更，不计入本报告已关闭的绕过项。

实现：`internal/server/ai/netguard/policy.go` · `PolicyStrict`/`PolicyBalanced`/`PolicyAllowPrivate`、`AllowsHostPortByAllowlist`。

### 8.7 LongPoll 90s NTP 时钟同步要求

LongPoll/HTTP 签名认证使用 `AuthClockSkewSec = 90`：Agent 与中心端时钟必须在 **±90 秒** 内同步（建议启用 NTP/chrony）；超出窗口返回 401 `ERR_CLOCK_SKEW`。nonce 重放窗口为 180 秒（`AuthReplayWindowSec`）。默认 nonce 容量为每节点 20,000、全局 500,000 / 窗口；超出时按 fail-closed 拒绝，属于容量边界。

实现：`internal/protocol/constants.go` · `AuthClockSkewSec`、`AuthReplayWindowSec`；`internal/server/hub/longpoll.go` · `verifyHTTPRequestAuth`；`internal/server/hub/replay.go`。

### 8.8 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1` 过渡开关

服务端默认 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1=true` 以支持旧 Agent 的滚动升级：对未声明 `upgrade_sig_v2` 的旧 Agent，会记录告警并回退到 v1 升级签名（v1 不覆盖 `BusyPolicy`、`DrainTimeoutSec` 这两个排空策略/可用性字段）。**全部 Agent 升级完成后应将 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1=false`**，服务端即停止 v1 回退、仅允许 v2；新 Agent 本地只接受 v2（`VerifyUpgradeReq`）。`docker-compose.yml` 已透传该变量，避免设置不生效。

实现：`cmd/server/main.go` · `parseBoolEnv`；`internal/server/hub/dispatch.go` · `Hub.DispatchUpgrade`；`internal/protocol/exec_sign.go` · `BuildUpgradeReqSigningInput`；`docker-compose.yml`。

---

## 9. 负责任披露与存量版本升级指引

### 9.1 披露原则

本报告面向公开仓库归档，保留漏洞机理、受影响条件、修复落点与防御验证；**不包含可直接复制的一键利用代码/脚本**。此前审计过程中的具体载荷计数、分类器输入序列、单行循环命令与完整浏览器请求体等，已在归档时移除或抽象为机制描述。相关边界仍足以供维护者与防御方复现与验证：

- 跨站请求类发现：保留「未初始化 `/auth/setup` 缺少 Origin/Sec-Fetch-Site/Content-Type 联合校验」的机理，不给出完整跨站请求载荷。
- 安装链本地提权：保留「被管用户拥有的目录在 root 重装窗口内可被替换为符号链接，进而影响按路径的 `chmod`/`chown`」的机制，不提供一键循环命令。
- L3/Auto-mode 绕过：保留受影响语法类别与 AST 规则，不提供可直接运行的破坏性命令。
- R-09：保留「全局锁内按可变 `updated_at` 分页会在并发消息写入下漂移」的机理，不提供针对未升级实例的复现脚本。

### 9.2 存量用户升级指引

- 审计首轮基线 `v1.6.0`（`49fcd27`）存在上述 24 项原始发现；**请升级到包含批次 1–7 全部修复的版本**。修复不以历史提交 `eca6ff2` 为终点：批次 4–7 位于其后的工作区，合并/发布时应确保全部纳入。
- 升级后请：
  - 在全部 Agent 已支持 v2 后，将 `APIS_ALLOW_LEGACY_UPGRADE_SIG_V1` 设为 `false`；
  - 为服务端与 Agent 配置 NTP，保证时钟偏差长期小于 ±90 秒；
  - 在 systemd 环境为 Agent 配置 cgroup v2 子树委托（`Delegate=yes`）以获得内核级后代清理；
  - 不要把 L3 静态分析当作 OS 沙箱；保持 `/etc/apis-agent` 与工作目录的 root-only 权限；
  - 只信任受控的外部 HTTP(S) 代理，并确认代理侧 DNS 解析行为；
  - 不要在生产使用 `--skip-sig-verify`；保持 Ed25519 公钥钉扎与验签；
  - 在受限镜像中使用本报告 §8.5 的 `setfacl`/扩展 ACL 契约：检测到扩展 ACL 但缺少 `setfacl` 时安装会 fail-closed，需先安装 `acl` 或清理 ACL。

---

## 10. 审计范围、方法与局限

### 10.1 范围

覆盖范围包括：`cmd/`、`internal/protocol/`、`internal/server/{api,hub,guard,ai,attachments,store,releases,upgrade}/`、`internal/guard/l3/`、`internal/agent/{client,executor,relay,updater}/`、`web/src/`、`scripts/`、部署与发布配置。首轮对 24 项发现逐项给出根因、影响面与复现证据；第二轮起追加 18 项深度复核延伸项；第三轮将剩余阻断残余命名为 B-1–B-4。第六轮只复核 R-09 的批次 7 修复与双平台门禁，不重新发散已关闭发现与已接受的边界。

### 10.2 方法

- 源码只读审阅与全量差分比对；符号/调用链追踪；环境变量与部署配置核对。
- 只读 Go `-overlay` 探针（测试文件置于仓外，不改仓库源码）：AST/Guard 分类、存储并发、锁与屏障对抗、凭据 origin 绑定等。
- Windows 全量 `go vet` / `go test -count=1 ./...`；WSL2 ext4 全量 `go test -race -count=1 ./...`；双架构静态交叉编译；POSIX `sh -n`。
- 前端 Node 测试与 `npm run build`；安装命令在 WSL2 真实 `sh`/`bash` 下执行验证。
- 对 WSL2 的 Linux 测试：使用原生 ext4 环回镜像与 `trap` 清理；验证 `findmnt` 显示 ext4。

### 10.3 局限

- 本轮按「快速终审」授权只复验 R-09 与双平台门禁；前五轮已关闭项不再逐条展开，其关闭结论基于当时的独立证据与本次全量回归。
- 未在真实生产云/企业代理拓扑中重新演练代理侧 DNS、真实 LLM 供应商、真实浏览器跨站场景或真实 systemd/NTP 部署；对应结论基于源码、隔离探针与单元/并发测试，并已在 §8 明确边界。
- 本报告不提供可执行的一键利用脚本；如需针对特定部署的复现，应在隔离测试环境、经授权并由维护者执行。
- 版本号说明：`v1.6.0` 是首轮审计基线；批次 1–7 修复尚处于工作区/待提交状态，发布版本号以仓库实际发布说明为准。

---

## 11. 最终结论

**GO（全部 24 项首轮审计发现与 18 项深度复核延伸项均已闭环验证通过）。**

第六轮确认：

- R-09 的最后一个残余——节点删除在全局独占锁内按可变 `updated_at` 进行 `Limit`/`Offset` 分页——已被批次 7 的单条 `ListIDsByNode` 原子读快照彻底替换；
- 205 会话 + 并发 `PrepareUserMessage` + 预持 `sess_pg_000` scope RLock 的对抗场景中，枚举 205/205 个唯一会话，0 漏锁、0 重复，删除仅在 RLock 释放后完成；
- Windows 与 WSL2 Linux 原生 ext4 的双平台门禁全部通过：21/21 Go 测试包、`-race` 零竞态、前端 153/153 与生产构建、双架构静态交叉编译、POSIX `sh -n`；
- 无新增阻断项，未发现任何新回归。

本报告为最终闭环归档版；此前的历史 NO-GO 结论均已被第六轮 GO 取代。若后续代码发生实质变化，应另行发起增量审计并追加新版本结论，不得改写本版历史裁定。
