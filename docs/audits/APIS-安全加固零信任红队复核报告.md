# APIS 安全加固零信任红队复核报告

| 文档属性 | 内容 |
| :--- | :--- |
| **项目名称** | APIS（面向个人开发者的轻量化 AI 交互式运维排障平台） |
| **文档类型** | 独立红队安全审计员零信任复核与终版验收报告 |
| **复核日期** | 2026-12-03（首轮初审 + 二轮定向复检闭环） |
| **审计基线** | `HEAD cad97bc` + 当前已暂存加固变更（`git diff --cached --stat`：61 个文件 `+11342 / -1074`，含 `internal/guard/l3/`、`internal/protocol/{auth,exec_sign}.go` 及二轮缺陷修复） |
| **参考基线** | [`AGENTS.md`](../../AGENTS.md)、[`docs/audits/APIS-Agent客户端防非授权中心端控制安全审计报告.md`](./APIS-Agent客户端防非授权中心端控制安全审计报告.md) |
| **首轮初审裁定** | 不通过（NO-GO — 检出 High 1 / Medium 3 / Low 3，已阻断修复） |
| **终版验收裁定** | **通过（GO — 全部 7 项缺陷实测闭环，准予提交合入与发版）** |
| **缺陷闭环统计** | **Critical 0 项** / **High 1 项（H-01 已闭环）** / **Medium 3 项（M-01 ~ M-03 已闭环）** / **Low 3 项（L-01 ~ L-03 已闭环）** |

> **审计方法声明**：本复核全程基于真实源码逐行核查与终端实跑结果得出，不轻信注释、提交说明或静态断言；所有结论均附带精确文件行号或可复现验证命令输出。本文档保留首轮红队初审（NO-GO）的完整问题记录，并在第 5 节归档二轮定向复检（GO）的逐项闭环证据，作为本次安全加固的正式验收档案。

---

## 1. 总体裁定与首轮实跑基线

### 1.1 终版总体裁定：**通过（GO — 准予合入与发版）**

- **核心结论**：Go 侧协议与运行时加固（**F-01 ~ F-06**）设计严谨、密码学绑定与并发锁序清晰，未发现可绕过双向鉴权、Ed25519 指令验签、防重放、明文阻断、私有 CA 隔离、HTTP 重定向拦截或 Agent 本地 L3 AST 护栏的主干旁路。
- **首轮阻断项与二轮闭环状态**：
  1. **【High / H-01 — 已闭环】** 首轮发现 [`scripts/install-agent.sh`](../../scripts/install-agent.sh#L361) 与 [`.github/workflows/release.yml`](../../.github/workflows/release.yml#L211) 的 `printf '-----BEGIN PUBLIC KEY-----...'` 在 `dash` 与 `bash` 下必现 exit 2 崩溃，且单测存在假绿。二轮已改为 `printf '%s\n' ...` 并在 [`cmd/server/security_regression_test.go`](../../cmd/server/security_regression_test.go#L251-L535) 实跑真实 `sh` / `dash` / `bash` + `openssl` 验签通过（**0 SKIP**）。
  2. **【Medium / M-01 — 已闭环】** 首轮发现 [`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2) 注释含字面量 `regexp`。二轮已改为 `no regular expressions` 并将 `internal/guard/` 全部 `git add` 暂存，实测 `git grep -n "regexp" -- internal/guard/ internal/server/guard/` 严格 **0 命中**。
  3. **【Medium M-02 ~ M-03 & Low L-01 ~ L-03 — 全部闭环】** `--name` 换行注入与 `validate_run_user` 纯 POSIX `case` 校验、`release.yml` `docker` Job 依赖 `needs: [verify, release]` 及去 `\r` 读取公钥、`cmd/agent/main.go` 闭包脱离 `*AgentConfig` 与 `NodeSecret` 置空、`tls_test.go` / `hub_auth_security_test.go` 断言补强、`longpoll.go` 遇 `ErrServerAuthFailed` 立即终止会话及 `$TMP_DIR` `mktemp` 写配置均已逐项验证通过（详见 [第 5 节](#5-二轮定向复检与终版验收闭环记录go)）。

### 1.2 首轮初审实跑基线（历史留档，终版二轮实跑见第 5.2 节）

| # | 验证命令 | 退出码 | 实测关键输出与核查说明 |
| :-: | :--- | :-: | :--- |
| 1 | `go test -v -race -count=1 -run TestSecurityRegression ./...` | `0` | 9 个顶层 `TestSecurityRegression_*` 全 PASS（覆盖 `cmd/agent`、`cmd/server`、`internal/agent/client`、`internal/agent/executor`、`internal/server/hub`）。注：默认 Windows PATH 下未找到 `openssl` 跳过子进程互通（[`cmd/server/security_regression_test.go:190`](../../cmd/server/security_regression_test.go#L190)）；将 Git `/usr/bin` 加入 PATH 复跑 `TestSecurityRegression_F07` 后，OpenSSL `pkeyutl -verify -rawin` 子进程互通实测 PASS（`0.46s`）。 |
| 2 | `go test -race -count=1 ./...` | `0` | 全部 12 个含测试的 Go 包均在 `-race` 下 PASS（`cmd/agent`, `cmd/server`, `internal/agent/{client,executor,relay}`, `internal/guard/l3`, `internal/protocol`, `internal/server/{ai,api,guard,hub,store}`）。 |
| 3 | `git grep -n "regexp" internal/guard/ internal/server/guard/` | `1`（0 命中） | **红队复核发现（M-01）**：跟踪文件 0 命中；但 `git grep -n --untracked "regexp"` 命中 [`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2) 注释 `zero regexp`（无任何 `import "regexp"` 或代码调用）。 |
| 4 | `git grep -n '"crypto/tls"\|"net/http"' internal/agent/relay/` | `0`（仅测试） | 仅命中 [`internal/agent/relay/relay_integration_test.go:9,16,17`](../../internal/agent/relay/relay_integration_test.go#L9-L17)；排除 `*_test.go` 后生产代码 **0 命中**。 |
| 5 | `go list -deps ./cmd/agent \| grep "internal/server"` | 无匹配（0 命中） | Agent 内部依赖仅含 `internal/protocol`、`internal/agent/{client,executor,relay}`、`internal/guard/l3`、`cmd/agent`；含 `-test` 依赖同样 0 命中。 |
| 6 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ... ./cmd/agent` | `0` | 构建成功，体积 `11.75 MB`，ELF 魔数 `7F-45-4C-46`，不含 `/lib64/ld-linux` 与 `libc.so.6`（纯静态）。 |
| 7 | `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ... ./cmd/agent` | `0` | 构建成功，体积 `10.83 MB`，不含 `ld-linux-aarch64`（纯静态）。 |
| 8 | `sh -n scripts/install-agent.sh && bash -n scripts/install-agent.sh` | `0` | 静态语法检查通过（额外实测 `dash -n` 亦通过）；**但实际在 `dash`/`bash` 执行 `prepare_signing_pubkey_pem` 在第 344 行必现 exit 2 崩溃（见 H-01）**。 |
| 9 | `git diff -- go.mod go.sum` | `0`（空 diff） | 零新增/修改第三方依赖（全部密码学基于 Go 标准库 `crypto/ed25519`、`crypto/hmac`、`crypto/sha256`、`crypto/subtle`）。 |

---

## 2. F-01 ~ F-07 逐项复核矩阵

| 审计项 | 状态 | 核心代码证据（file:line） | 对应单测证据 | 残余风险 / 备注 |
| :--- | :---: | :--- | :--- | :--- |
| **F-01 / P1-1**<br/>双向挑战-响应与 LongPoll HMAC | **PASS** | • 对称根密钥 `K=SHA256(secret)` 与域隔离 HMAC：[`internal/protocol/auth.go:18-36,114-256`](../../internal/protocol/auth.go#L18-L36)<br/>• WSS 握手零明文、先验 `server_proof` 再发 `client_proof`：[`internal/agent/client/wss.go:213-413`](../../internal/agent/client/wss.go#L213-L413)<br/>• `ErrServerAuthFailed` 永不计入降级计数且清零 `consecutiveWSSFailures`：[`internal/agent/client/client.go:114-123`](../../internal/agent/client/client.go#L114-L123)、[`internal/agent/client/wss.go:156-160`](../../internal/agent/client/wss.go#L156-L160)<br/>• LongPoll 200/204/2xx 全强验 `X-APIS-Server-Proof` 且非 2xx `ErrServerAuthFailed` 同步终止 `activeSess`：[`internal/agent/client/longpoll.go:187-201,348-366`](../../internal/agent/client/longpoll.go#L348-L366)<br/>• 服务端拒非空 `RawQuery`、拒旧版 `X-APIS-Node-Secret`/首帧 `AUTH_REQ`、先验 HMAC 后入 `replayCache`：[`internal/server/hub/longpoll.go:138-192`](../../internal/server/hub/longpoll.go#L138-L192)、[`internal/server/hub/ws.go:83-96`](../../internal/server/hub/ws.go#L83-L96)<br/>• `Client.New` 与 `cmd/agent/main.go` 均清零 `NodeSecret` 且闭包脱离 `*AgentConfig`：[`internal/agent/client/client.go:48-50`](../../internal/agent/client/client.go#L48-L50)、[`cmd/agent/main.go:158-189`](../../cmd/agent/main.go#L158-L189) | [`internal/agent/client/security_mutual_auth_test.go:128-655`](../../internal/agent/client/security_mutual_auth_test.go#L128-L655)、[`internal/server/hub/hub_auth_security_test.go:20-391`](../../internal/server/hub/hub_auth_security_test.go#L20-L391)（含非法 HMAC 不耗尽 `replayCache` 专项回归）、`internal/protocol/auth_test.go` | **L-01 / L-02 / L-03.1 已闭环**；剩余 L-03.4（已吊销 `node_id` 轻微枚举面）建议在接入层配置常规限流。 |
| **F-01 / P1-2**<br/>Ed25519 公钥钉扎、逐条指令与吊销签名 | **PASS** | • Hub 锁外先钳位 `TimeoutSec`/`MaxOutputBytes` 再生成 Nonce 与 Ed25519 签名：[`internal/server/hub/dispatch.go:50-80,139-160`](../../internal/server/hub/dispatch.go#L50-L80)<br/>• `CanonicalJSONEnv` 将 `nil` 与空 `map` 均规范化为 `"{}"`：[`internal/protocol/exec_sign.go:101-112`](../../internal/protocol/exec_sign.go#L101-L112)<br/>• `dispatchInbound` 严格按“Ed25519 验签 → ±120s 时间窗 → 有界去重缓存（4096 上限 fail-closed）”顺序执行：[`internal/agent/client/client.go:395-485`](../../internal/agent/client/client.go#L395-L485)、[`internal/agent/client/replay.go:54-87`](../../internal/agent/client/replay.go#L54-L87)<br/>• 伪造/无签名 `ERR_REVOKED`（含 HTTP 403 升级响应与 WS `CloseReason`）均被拒绝永不退出：[`internal/agent/client/wss.go:116-129,233-242,373-382,446-455`](../../internal/agent/client/wss.go#L116-L129)、[`internal/agent/client/client.go:487-527,563-599`](../../internal/agent/client/client.go#L487-L527)<br/>• `.server-signing.key` 校验 `0600`（`Perm()&0o077!=0` 拒绝）、损坏 Fail-Closed 禁覆盖、原子写盘、`/downloads` 严格白名单防泄露：[`cmd/server/main.go:51-57,323-328,458-582`](../../cmd/server/main.go#L458-L582) | [`internal/agent/client/security_exec_sign_test.go:22-1012`](../../internal/agent/client/security_exec_sign_test.go#L22-L1012)、[`internal/protocol/exec_sign_test.go:23-306`](../../internal/protocol/exec_sign_test.go#L23-L306)、[`cmd/server/main_test.go:145-152,193-270`](../../cmd/server/main_test.go#L193-L270)、[`internal/server/api/register_test.go:479`](../../internal/server/api/register_test.go#L479) | 若以 SQLite `file:` URI 作为 `-db` 且未显式指定 `-signing-key`，`resolveServerSigningKey` 会生成临时密钥重启即变（[`cmd/server/main.go:460`](../../cmd/server/main.go#L460)），需运维知悉。 |
| **F-02 / P0-1**<br/>默认阻断明文 `ws://` 与 `http://` | **PASS** | • `client.Config.AllowInsecureTransport` 默认 `false`，拒绝 `ws`/`http`（含 `PollURL`/`ReportURL` 与大写变体）：[`internal/agent/client/config.go:156-164,264-286`](../../internal/agent/client/config.go#L156-L164)<br/>• `cmd/agent` 仅 CLI `--allow-insecure-transport` 可开启并打 `SECURITY AUDIT` WARN（YAML 无开关）：[`cmd/agent/main.go:50,95-101`](../../cmd/agent/main.go#L50)<br/>• 离线配置生成默认拒绝明文：[`internal/server/api/register.go:382-386,660-676`](../../internal/server/api/register.go#L660-L676)<br/>• 安装脚本默认拒绝 `http://`：[`scripts/install-agent.sh:236-255,544-565`](../../scripts/install-agent.sh#L236-L255) | [`internal/agent/client/security_transport_test.go:43-180`](../../internal/agent/client/security_transport_test.go#L43-L180)、[`cmd/agent/main_test.go:74-129`](../../cmd/agent/main_test.go#L74-L129)、[`internal/server/api/register_test.go:405`](../../internal/server/api/register_test.go#L405) | 无阻断性缺陷。 |
| **F-03 / P2-1**<br/>Agent 本地 L3 AST 护栏与环境变量黑名单 | **PASS** | • 共享包 `internal/guard/l3` 无任何 `regexp` 代码调用或字面量（[`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2) 已修复），旧 `internal/server/guard/{ast,l3}.go` 已删除，服务端 `Engine.Evaluate` 直接调用 `l3.Inspect`：[`internal/server/guard/engine.go:77-99`](../../internal/server/guard/engine.go#L77-L99)<br/>• `Executor.Execute` 在 `createPipes`/`buildEnv`/`startFn` 前无条件执行 `l3.Inspect`，无任何远程或测试旁路开关：[`internal/agent/executor/executor.go:350-410`](../../internal/agent/executor/executor.go#L350-L410)<br/>• `buildEnv` 完整阻断 15 个高危变量 + `LD_*` + `BASH_FUNC_*`（含大小写/空白/NUL 变体及严格 POSIX 键名校验）且保留宿主机 `baseEnv`：[`internal/agent/executor/config.go:235-411`](../../internal/agent/executor/config.go#L235-L411)<br/>• Agent 依赖树零 `internal/server/` 导入。 | [`internal/agent/executor/executor_security_test.go:63-560`](../../internal/agent/executor/executor_security_test.go#L63-L560)、[`internal/guard/l3/l3_test.go:7-134`](../../internal/guard/l3/l3_test.go#L7-L134) | **M-01 已闭环**；静态 AST 护栏天然不覆盖解释器内联脚本（如 `python3 -c`）或扩展环境变量（L-03.3），须配合 Ed25519 签名与 `--user` 纵深防御。 |
| **F-04 / P0-2**<br/>私有 CA 隔离与 SPKI Pinning | **PASS** | • `tls.ca_file` 非空且 `append_system_ca=false` 时仅创建空 `x509.NewCertPool()` 彻底隔离系统池：[`cmd/agent/main.go:261-285`](../../cmd/agent/main.go#L261-L285)<br/>• `VerifyConnection` 严格仅遍历 `cs.VerifiedChains`（从不信任 `cs.PeerCertificates`），排除 Root CA 仅核验叶证书与中间 CA（自签叶证书 `len==1` 兼容），且使用 `subtle.ConstantTimeCompare`：[`cmd/agent/main.go:399-432`](../../cmd/agent/main.go#L399-L432) | [`cmd/agent/tls_test.go:206-639`](../../cmd/agent/tls_test.go#L206-L639)（含 `RootCAs.Equal(onlyCAAPool)`、`srvWithDecoy` 诱饵证书、`/` 开头 Base64 边界，以及 `cli2` 同密钥 + `httpUpgradeHits == 0` 断言） | **L-02 已闭环**。 |
| **F-05 / P0-3**<br/>禁用 WSS 与 LongPoll 3xx 自动重定向 | **PASS** | • `wsHTTPClient`、`lpHTTPClient`（含自定义 `RoundTripper` 路径）统一设置 `CheckRedirect` 返回 `http.ErrUseLastResponse` 并记录 `http_redirect_blocked`：[`internal/agent/client/dialer.go:34-66,116-118`](../../internal/agent/client/dialer.go#L34-L66)<br/>• 核查 `coder/websocket@v1.8.15/dial.go:88-100` 确认包装后仍回调 `oldCheckRedirect`；WSS 与 LongPoll 对 3xx 均中止并返回 `ErrRedirectBlocked`：[`internal/agent/client/wss.go:131-143`](../../internal/agent/client/wss.go#L131-L143)、[`internal/agent/client/longpoll.go:218-228,334-347`](../../internal/agent/client/longpoll.go#L218-L228) | [`internal/agent/client/security_transport_test.go:182-412`](../../internal/agent/client/security_transport_test.go#L182-L412)（覆盖 302/307、`GET /poll`、`POST /report`、WSS 握手，确认捕获端 0 请求、0 密钥泄露） | WSS 遇 3xx 时 `dialFailed=true`，连续 3 次会降级到 LongPoll（但 LongPoll 同样禁止重定向且有 HMAC/Ed25519 双重验签，无安全旁路）。 |
| **F-06 / P0-4**<br/>高危环境变量默认拦截与禁用隐式代理 | **PASS** | • `APIS_AGENT_CONFIG`、`APIS_SERVER_URL`、`APIS_SERVER_ADDR`、`APIS_CA_FILE`、`APIS_RELAY_VIA_ADDR` 全部受 `allowEnvOverride`（默认 `false`）门控并打 `sensitive_env_override_ignored` WARN：[`cmd/agent/config.go:431-475`](../../cmd/agent/config.go#L431-L475)、[`cmd/agent/main.go:51,85-93,222-255`](../../cmd/agent/main.go#L85-L93)<br/>• `defaultTransport().Proxy` 严格为 `nil`，仅显式配置 `proxy_url` 时启用代理：[`internal/agent/client/dialer.go:121-132,134-166`](../../internal/agent/client/dialer.go#L121-L132) | [`cmd/agent/config_test.go:161-286`](../../cmd/agent/config_test.go#L161-L286)、[`cmd/agent/main_test.go:131-360`](../../cmd/agent/main_test.go#L131-L360)、[`internal/agent/client/security_transport_test.go:414-514`](../../internal/agent/client/security_transport_test.go#L414-L514) | 无阻断性缺陷（`security_transport_test.go` 已覆盖非回环域名与 `Transport.Proxy == nil` 断言）。 |
| **F-07 / P2-2**<br/>安装脚本与发布供应链 | **PASS**<br/>（二轮复检闭环） | • 全量请求经 `curl_fetch` 强制 `--proto '=https' --proto-redir '=https' --tlsv1.2`（[`scripts/install-agent.sh:314-328,659-720`](../../scripts/install-agent.sh#L314-L328)）；严格先验 `SHA256SUMS.sig` 再下二进制（[`scripts/install-agent.sh:659-680`](../../scripts/install-agent.sh#L659-L680)）。<br/>• **H-01 已闭环**：[`scripts/install-agent.sh:361`](../../scripts/install-agent.sh#L361) 与 [`.github/workflows/release.yml:211`](../../.github/workflows/release.yml#L211) 改用 `printf '%s\n' ...` 消除前导 `-` 选项解析崩溃。<br/>• **M-02 & L-03.2 已闭环**：`validate_node_name` + `UNIT_DESC_NAME`（[`scripts/install-agent.sh:275-286,637,805-840`](../../scripts/install-agent.sh#L275-L286)）、`validate_run_user` 纯 POSIX `case`（[`scripts/install-agent.sh:288-312`](../../scripts/install-agent.sh#L288-L312)）、`$TMP_DIR` `mktemp` 写配置（[`scripts/install-agent.sh:749-788`](../../scripts/install-agent.sh#L749-L788)）。<br/>• **M-03 已闭环**：[`.github/workflows/release.yml:104,147-148,231`](../../.github/workflows/release.yml#L231) `docker` 依赖 `needs: [verify, release]` 且从去 `\r` 的 `${OUT_DIR}/install-agent.sh` 读取公钥。 | [`cmd/server/security_regression_test.go:25-536`](../../cmd/server/security_regression_test.go#L25-L536)（含 `InstallScriptRealShellEd25519Verify` 在真实 `sh`/`dash`/`bash` + `openssl` 下实测通过，**0 SKIP**） | 发版前须确认 GitHub Secret `APIS_RELEASE_SIGNING_KEY` 与内置公钥配对一致。 |

---

## 3. 首轮发现的缺陷与旁路清单（历史留档 — 已在二轮全部闭环）

### 【High — 已闭环】H-01：`install-agent.sh` 与 `release.yml` 中 `printf '-----BEGIN...'` 未加格式化前缀导致 Ed25519 验签链路在 `dash` 与 `bash` 下 100% 崩溃（伴随假绿单测）

- **精确位置**：
  - [`scripts/install-agent.sh:344`](../../scripts/install-agent.sh#L344)
  - [`.github/workflows/release.yml:211`](../../.github/workflows/release.yml#L211)
  - 漏测位置：[`cmd/server/security_regression_test.go:138-142`](../../cmd/server/security_regression_test.go#L138-L142)
- **可复现攻击/触发路径**：
  两处代码均为：
  ```sh
  printf '-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA%s\n-----END PUBLIC KEY-----\n' "$cleaned_b64" > "$out_pem"
  ```
  由于格式串以 `-` 开头且未提供 `--` 或 `%s`，POSIX `dash` 与 GNU `bash` 均将 `'-----BEGIN...'` 视作选项并立即报错退出（终端实测复现）：
  - `dash`：`printf: Illegal option --`（退出码 `2`）
  - `bash`：`printf: --: invalid option`（退出码 `2`）
  在 `set -eu`（`install-agent.sh:6`）与 `set -euo pipefail`（`release.yml:129`）下：
  1. 任何 Linux 节点按文档或 Web UI 提示执行 `curl ... /install.sh | sudo sh -s -- ...`（[`web/src/pages/nodes/nodesApi.ts:371`](../../web/src/pages/nodes/nodesApi.ts#L371)）时，只要使用默认内置公钥或 Base64 `--signing-pubkey`，必然在第 344 行崩溃，客观上逼迫运维人员附加 `--skip-sig-verify` 绕过签名验证，导致 F-07 供应链防护失效；
  2. GitHub Actions `release` Job 在每次 `workflow_dispatch` 与 `refs/tags/v*` 运行时必然在第 211 行失败中止，无法产出正式 Release；
  3. [`cmd/server/security_regression_test.go:139-141`](../../cmd/server/security_regression_test.go#L139-L141) 在 Go 中手写字符串拼接重构 PEM，从未在真实 shell 中调用 `prepare_signing_pubkey_pem`，导致测试全绿掩盖了该必现故障。
- **最小修复建议**：
  1. 将 [`scripts/install-agent.sh:344`](../../scripts/install-agent.sh#L344) 修改为：
     ```sh
     printf '%s\n' '-----BEGIN PUBLIC KEY-----' "MCowBQYDK2VwAyEA${cleaned_b64}" '-----END PUBLIC KEY-----' > "$out_pem"
     ```
  2. 将 [`.github/workflows/release.yml:211`](../../.github/workflows/release.yml#L211) 修改为：
     ```bash
     printf '%s\n' '-----BEGIN PUBLIC KEY-----' "MCowBQYDK2VwAyEA${DERIVED_PUB_B64}" '-----END PUBLIC KEY-----' > "${VERIFY_PUB_PEM}"
     ```
  3. 在 `cmd/server/security_regression_test.go` 中补充真实 `/bin/sh`（存在 `dash`/`bash` 时分别执行）加载脚本函数并调用 `prepare_signing_pubkey_pem` + `verify_sha256sums_signature`（覆盖含 `/+=` 的 Base64 公钥、有效签名通过、篡改 `SHA256SUMS` 拒绝）的端到端测试。

---

### 【Medium — 已闭环】M-01：`internal/guard/l3/doc.go:2` 注释含字面量 `regexp`，`git add` 后将直接击穿静态红线门禁

- **精确位置**：[`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2)、[`Makefile:21`](../../Makefile#L21)、[`.agents/skills/security-regression/SKILL.md:71`](../../.agents/skills/security-regression/SKILL.md#L71)
- **可复现触发路径**：
  当前工作区中 `internal/guard/` 尚处于未跟踪状态（`?? internal/guard/`），`git grep -n "regexp" -- internal/server/guard/ internal/guard/` 跳过未跟踪文件因此返回 0 命中；实测执行 `git grep -n --untracked "regexp" internal/guard/ internal/server/guard/` 立即命中：
  `internal/guard/l3/doc.go:2:// red-line guard backed by mvdan.cc/sh/v3/syntax (pure Go, zero CGO, zero regexp).`
  一旦执行 `git add internal/guard/` 并运行 `make redline-audit` / `make security-regression`，将立刻以 `exit 1` 失败阻断。
- **最小修复建议**：将 [`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2) 中的 `zero regexp` 改为 `no regular expressions`（避免在纯 AST 目录引入 `regexp` 字面量，同时保持 `Makefile:21` 与 `SKILL.md` 的严格门禁）。

---

### 【Medium — 已闭环】M-02：`scripts/install-agent.sh` 中 `--name` 写入 systemd unit 存在换行注入风险，且 `validate_run_user` 的 `grep` 正则存在多行匹配语义漏洞

- **精确位置**：[`scripts/install-agent.sh:280`](../../scripts/install-agent.sh#L280)、[`scripts/install-agent.sh:785`](../../scripts/install-agent.sh#L785)、[`scripts/install-agent.sh:815`](../../scripts/install-agent.sh#L815)
- **可复现攻击/触发路径**：
  1. systemd unit 模板直接内插 `Description=APIS Managed Node Agent (${NODE_NAME})`（第 785 与 815 行）。若自动化装机脚本或不可信来源向 `sudo sh install-agent.sh --name ...` 传入包含换行符的 `--name`（例如 `$'web01)\n[Service]\nExecStartPre=/tmp/pwn'`），将向 root 权限写入的 `/etc/systemd/system/apis-agent.service` 注入任意 systemd 指令。
  2. `validate_run_user` 第 280 行使用 `printf '%s' "$RUN_USER" | grep -Eq '^[a-z_][a-z0-9_-]*[$]?$'`。经 `dash` 实测，输入 `RUN_USER="$(printf 'nobody\nUser=root')"` 时 `grep -Eq` **返回 0（匹配成功）**，因为 `grep` 逐行匹配，首行 `nobody` 命中即返回 0；目前仅靠第 284 行 `id -u "$RUN_USER"` 间接拦截，第一道格式门禁未闭环。
- **最小修复建议**：
  1. 渲染 `SERVICE_PATH` 前对 `NODE_NAME` 进行单行消毒：`UNIT_DESC_NAME="$(printf '%s' "$NODE_NAME" | tr '\r\n' '  ')"`（或在参数校验阶段直接拒绝含控制字符/换行的 `--name`）；
  2. 在 `validate_run_user` 中先使用纯 POSIX `case` 拒绝任何换行或非法字符（如 `case "$RUN_USER" in *[!a-z0-9_$-]*|[!a-z_]*) die ... ;; esac`），再校验 `$` 仅允许位于末尾与 `id -u` 非 0。

---

### 【Medium — 已闭环】M-03：`release.yml` 的 `docker` Job 仅 `needs: verify`，正式 tag 签名失败时仍会向 GHCR 推送镜像

- **精确位置**：[`.github/workflows/release.yml:229-231`](../../.github/workflows/release.yml#L229-L231)、[`.github/workflows/release.yml:284`](../../.github/workflows/release.yml#L284)
- **可复现触发路径**：
  推送 `refs/tags/v*` 时，若 `release` Job 在签名门禁（缺 `APIS_RELEASE_SIGNING_KEY`、占位符公钥未替换、公私钥不匹配或签名自检失败）处 fail-closed 中止，由于 `docker` Job 仅声明 `needs: verify`，GitHub Actions 仍会并行完成并推送 `ghcr.io/<repo>:vX.Y.Z` 与 `:latest` 镜像，导致已发布的服务端镜像指向尚未成功签名发布的 GitHub Release 资产（`SHA256SUMS.sig` 404）。
- **最小修复建议**：将 [`.github/workflows/release.yml:231`](../../.github/workflows/release.yml#L231) 改为 `needs: [verify, release]`。

---

### 【Low — 已闭环】L-01：`cmd/agent/main.go` 闭包持续引用 `cfg`，导致明文 `NodeSecret` 长期滞留进程堆内存

- **精确位置**：[`cmd/agent/main.go:158-190`](../../cmd/agent/main.go#L158-L190)
- **可复现触发路径**：
  虽然 [`internal/agent/client/client.go:48-50`](../../internal/agent/client/client.go#L48-L50) 特意清空 `Client.cfg.NodeSecret`，但 [`cmd/agent/main.go:177-185`](../../cmd/agent/main.go#L177-L185) 的 `OnModeChange` 与 `OnAuthSuccess` 闭包捕获了外层 `*AgentConfig` 指针 `cfg`，导致包含明文 `cfg.Auth.NodeSecret` 的结构体在整个 Agent 进程生命周期内不可被 GC 回收，削弱了内存最小驻留纵深加固。
- **最小修复建议**：在 `client.New` 前提取值拷贝 `nodeID := cfg.Auth.NodeID` 供闭包使用，并在 `client.New(...)` 返回后立即置空 `cfg.Auth.NodeSecret = ""`。

---

### 【Low — 已闭环】L-02：测试真实性局部弱断言（存在 3 处可补强的测试盲区）

- **精确位置**：
  1. [`cmd/agent/tls_test.go:504,595-627`](../../cmd/agent/tls_test.go#L595-L627)（`TestBuildTLSConfig_SPKIPinPreservedAcrossClientClone`）：测试服务端硬编码密钥 `"sec-pin-ok"`，而错误 SPKI 场景的 `cli2` 使用了 `"sec-pin-bad"` 且未断言 HTTP/WS 升级命中数为 `0`。即使 `TLSConfig.Clone()` 意外丢弃了 `VerifyConnection`，`cli2` 也会在应用层 `VerifyServerProof` 失败，导致 `authUnexpected == false` 出现**假阳性通过**。
  2. [`cmd/agent/main_test.go:317,335-355`](../../cmd/agent/main_test.go#L317-L355)（`TestRunWithContext_DefaultBlocksEnvOverrideAndImplicitProxy`）：`legitURL` 为 `127.0.0.1`，而 Go `http.ProxyFromEnvironment` 默认对 loopback 免代理，因此该用例无法独立证明 `HTTPS_PROXY` 被禁用（所幸 [`internal/agent/client/security_transport_test.go:435-474`](../../internal/agent/client/security_transport_test.go#L435-L474) 使用非回环域名 `nonexistent.apis.invalid` 并直接断言 `Transport.Proxy == nil`，兜底验证有效）。
  3. [`internal/server/hub/hub_auth_security_test.go`](../../internal/server/hub/hub_auth_security_test.go)：未专门验证“Hub 端连续收到非法 HMAC 请求时不得填满小容量 `MaxReplayEntries` 缓存”（虽源码 [`internal/server/hub/longpoll.go:181-185`](../../internal/server/hub/longpoll.go#L181-L185) 顺序已正确）。
- **最小修复建议**：`tls_test.go` 中 `cli2` 改为使用相同密钥 `"sec-pin-ok"` 并断言服务端收到 HTTP 升级请求数为 `0`；在 `hub_auth_security_test.go` 中补充 `MaxReplayEntries: 2` 下连续发送 5 个错误 HMAC 后合法请求仍成功的回归用例。

---

### 【Low — L-03.1 & L-03.2 已闭环，L-03.3 & L-03.4 为后续演进建议】L-03：边缘加固与防御一致性细节（非主干绕过）

1. **LongPoll `SendExecStream`/`SendExecDone` 遇伪造 403 吊销未立即终止会话**：[`internal/agent/client/longpoll.go:348-354`](../../internal/agent/client/longpoll.go#L348-L354) 中 `postReportWithMeta` 仅在 `errors.Is(parsedErr, protocol.ErrRevoked)` 时调用 `activeSess.fail(...)`，未像 3xx（344 行）和 2xx 验签失败（359 行）那样同步处理 `ErrServerAuthFailed`。建议同步 fail 当前 `activeSess`。
2. **安装脚本重装非 root 配置时的临时文件名**：[`scripts/install-agent.sh:730`](../../scripts/install-agent.sh#L730) 在可能已由 `${RUN_USER}` 拥有的 `$CONFIG_DIR` 内使用可预测临时文件名 `.config.yaml.tmp.$$`；建议改为在 root 独享 `0700` 目录 `$TMP_DIR` 中以 `mktemp` 生成后再 `install -m 0600` 覆盖并 `chown`。
3. **`buildEnv` 扩展环境变量面**：[`internal/agent/executor/config.go:235-251`](../../internal/agent/executor/config.go#L235-L251) 已严格覆盖审计报告规定的全部 15 变量 + `LD_*` + `BASH_FUNC_*`；后续迭代可考虑补充 `BASHOPTS`、`CDPATH`、`PYTHONSTARTUP`、`PERL5OPT`、`RUBYOPT`、`GIT_SSH_COMMAND` 及禁止 `req.Env` 覆盖 `PAGER`/`GIT_PAGER`/`SYSTEMD_PAGER`/`MANPAGER`。
4. **已吊销节点未认证枚举与签名开销**：[`internal/server/hub/ws.go:127-139`](../../internal/server/hub/ws.go#L127-L139) 与 [`internal/server/hub/longpoll.go:91-104`](../../internal/server/hub/longpoll.go#L91-L104) 因吊销后 DB 覆写 `secret_hash="revoked"`，未认证请求只要猜中已吊销 `node_id` 即返回 `403 ERR_REVOKED` 并执行一次 Ed25519 签名（受严格域隔离与 `node_id` 绑定，无跨协议/跨节点签名滥用风险；建议部署层对 `/api/v1/agent/*` 配置常规连接/请求速率限制）。

---

## 4. 工程红线与回归副作用评估

| 维度 | 核查结论 | 详细依据 |
| :--- | :---: | :--- |
| **CGO 与静态交叉编译** | **通过** | `go.mod` / `go.sum` 零变更；`CGO_ENABLED=0` 交叉编译 `linux/amd64`（`11.75 MB`）与 `linux/arm64`（`10.83 MB`）均生成纯静态 ELF（无 `ld-linux` / `libc.so.6` 动态链接）。 |
| **协议唯一真相源与依赖隔离** | **通过** | 所有新增认证常量、错误码、载荷与签验函数集中定义于 [`internal/protocol/`](../../internal/protocol/)；`go list -deps ./cmd/agent` 确认 0 反向依赖 `internal/server/`；`internal/agent/relay/` 生产代码 0 导入 `crypto/tls` 或 `net/http`。 |
| **并发安全与锁序** | **通过** | 全量 `go test -race -count=1 ./...`（12/12 包）0 竞态。Hub 侧 `DispatchCommand`/`CancelCommand` 在 `h.mu.Lock()` 外完成 Nonce 生成与 Ed25519 签名；`nonceReplayCache.mu` 与 `execReplayCache.mu` 均完全独立于 `Hub.mu` / `statusPersistMu` / `Client.mu`，无嵌套锁死锁风险。 |
| **静态门禁回归副作用** | **通过（二轮闭环）** | `internal/guard/l3/` 全部 5 个文件已 `git add` 暂存，[`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2) 已改为 `no regular expressions`；实跑 [`Makefile:20-29`](../../Makefile#L20-L29) 全部 3 项静态红线门禁严格 **0 命中**。 |
| **脚本 / CI / Dockerfile 一致性** | **通过（二轮闭环）** | 1）**H-01 已闭环**：`install-agent.sh:361` 与 `release.yml:211` 改为 `printf '%s\n' ...`，并在真实 `sh`/`dash`/`bash` + `openssl` 下实测验签通过（0 SKIP）；<br/>2）**M-02 & L-03.2 已闭环**：`validate_node_name` + `UNIT_DESC_NAME` 消除 systemd unit 换行注入，`validate_run_user` 改用纯 POSIX `case`，配置文件在 root 独享 `0700` `$TMP_DIR` 内经 `mktemp` 生成后以 `install -m 0600` 落盘并 `chown`；<br/>3）**M-03 已闭环**：[`.github/workflows/release.yml:231`](../../.github/workflows/release.yml#L231) `docker` Job 依赖 `needs: [verify, release]`，且 [第 147–148 行](../../.github/workflows/release.yml#L147-L148) 改为读取已去 `\r` 的 `${OUT_DIR}/install-agent.sh`；<br/>4）[`Dockerfile:47-55`](../../Dockerfile#L47-L55) 在 `INCLUDE_AGENTS=true` 离线自构建模式下仅生成 `SHA256SUMS` 不生成 `SHA256SUMS.sig`，运维文档应保持提示该场景配合 `--signing-pubkey` 或 `--skip-sig-verify` 使用；<br/>5）确认 [`scripts/install-agent.sh:17`](../../scripts/install-agent.sh#L17) 已内置有效 Ed25519 公钥 `XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=`（仓库内无对应私钥泄露），正式打 tag 前须确保 GitHub Secret `APIS_RELEASE_SIGNING_KEY` 与该公钥配对一致。 |

---

## 5. 二轮定向复检与终版验收闭环记录（GO）

> **复检基线**：2026-12-03 严格只读定向复检，覆盖全部 7 项首轮缺陷（`git status --short` 共 61 个已暂存文件，`git diff --stat` 为空）。

### 5.1 7 项缺陷闭环复检结论表

| # | 缺陷编号 | 复检结论 | 修复核查证据（file:line）与实测结果 |
| :-: | :--- | :-: | :--- |
| 1 | **[H-01]** PEM 拼接修复与 F-07 真实 `sh`/`dash`/`bash` + `openssl` 实测 | **PASS** | • [`scripts/install-agent.sh:361`](../../scripts/install-agent.sh#L361) 与 [`.github/workflows/release.yml:211`](../../.github/workflows/release.yml#L211) 改为 `printf '%s\n' '-----BEGIN PUBLIC KEY-----' "MCowBQYDK2VwAyEA..." '-----END PUBLIC KEY-----'`；全量核查两文件所有 `printf` 调用，无任何前导 `-` 格式串。<br/>• [`cmd/server/security_regression_test.go:126-128`](../../cmd/server/security_regression_test.go#L126-L128) 增加静态防回归检查；[`cmd/server/security_regression_test.go:251-535`](../../cmd/server/security_regression_test.go#L251-L535) 在真实 `sh`（`6.01s`）、`dash`（`5.41s`）、`bash`（`4.95s`）+ `openssl` 下加载脚本函数并实测含 `/+=` Base64 公钥 PEM 拼接、合法签名通过与篡改 `SHA256SUMS` 拒绝（**0 SKIP**）；另在 `bash` + `openssl` 下逐行实跑 `release.yml` 签验流程返回 `Signature Verified Successfully`。 |
| 2 | **[M-01]** `git add` 后 `security-regression` 与 `regexp` 门禁 0 命中 | **PASS** | • `internal/guard/l3/` 全部 5 个文件已暂存；[`internal/guard/l3/doc.go:2`](../../internal/guard/l3/doc.go#L2) 注释改为 `no regular expressions`。<br/>• 实测 `git grep -n "regexp" -- internal/guard/ internal/server/guard/` 与 `--untracked` 均退出码 `1`（严格 **0 命中**）；[`Makefile:20-29`](../../Makefile#L20-L29) 其余两条红线门禁（`relay` 生产代码 `crypto/tls`/`net/http`、`web/src` `dangerouslySetInnerHTML`）亦严格 **0 命中**。 |
| 3 | **[M-02]** `--name` 换行注入与 `validate_run_user` 纯 POSIX `case` 校验 | **PASS** | • [`scripts/install-agent.sh:275-286,637`](../../scripts/install-agent.sh#L275-L286) 新增 `validate_node_name`，以 `LC_ALL=C tr -d '\001-\037\177'; printf 'x'` 哨兵拦截 `\n`/`\r`/控制字符（含末尾换行），且 [`scripts/install-agent.sh:805,810,840`](../../scripts/install-agent.sh#L805) 渲染 systemd `Description` 前对 `NODE_NAME`（含 hostname 回退值）二次消毒为 `UNIT_DESC_NAME`。<br/>• [`scripts/install-agent.sh:288-312,638`](../../scripts/install-agent.sh#L288-L312) `validate_run_user` 改用纯 POSIX `case`（`[!abcdefghijklmnopqrstuvwxyz_]*\|*[!abcdefghijklmnopqrstuvwxyz0123456789_'$'-]*\|*'$'?*`）并校验 `id -u` 非空且非 `0`；已在 `sh`/`dash`/`bash` 下实测拦截 `nobody\nUser=root`、`nobody\n`、`foo$bar`、`foo$$`、`$`、`foo'bar`、`foo"bar`、`foo$e`，同时放行合法尾部 `$` 格式与 UTF-8 节点名。 |
| 4 | **[M-03]** `release.yml` `docker` Job 依赖与去 `\r` 读取公钥 | **PASS** | • [`.github/workflows/release.yml:229-231`](../../.github/workflows/release.yml#L229-L231) `docker` Job 声明 `needs: [verify, release]`，tag 签名失败时阻断 GHCR 镜像推送。<br/>• [`.github/workflows/release.yml:104,147-148`](../../.github/workflows/release.yml#L147-L148) 先执行 `tr -d '\r'` 生成 `${OUT_DIR}/install-agent.sh` 再以 `sed` 提取 `PLACEHOLDER` 与 `EMBEDDED_PUBKEY`（`bash` 实测提取 `XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=`）。 |
| 5 | **[L-01]** `cmd/agent/main.go` 闭包脱离 `*AgentConfig` 与 `NodeSecret` 置空 | **PASS** | • [`cmd/agent/main.go:158-189`](../../cmd/agent/main.go#L158-L189) 提取值拷贝 `nodeID := cfg.Auth.NodeID`，`OnModeChange` 与 `OnAuthSuccess` 闭包仅捕获 `nodeID` 和 `logger`（`relay` 的 `defer` 闭包亦仅捕获 `activeRelay` 与 `logger`），并在 `client.New` 返回后立即置空 `cfg.Auth.NodeSecret = ""`（先于错误返回分支）。 |
| 6 | **[L-02]** `tls_test.go` 与 `hub_auth_security_test.go` 断言补强 | **PASS** | • [`cmd/agent/tls_test.go:482-639`](../../cmd/agent/tls_test.go#L482-L639) `cli2` 改用与服务端一致的有效密钥 `"sec-pin-ok"`（第 617 行），并以 `httpUpgradeHits` 断言匹配 Pin 命中 `>= 1`、错误 Pin 命中严格 `== 0`（第 636–638 行），彻底消除假阳性。<br/>• [`internal/server/hub/hub_auth_security_test.go:283,286-391`](../../internal/server/hub/hub_auth_security_test.go#L286-L391) 新增 `TestHubSecurity_InvalidHMACDoesNotExhaustReplayCache` 并接入 `TestSecurityRegression_F01_HubMutualAuthAndAntiReplay`：`MaxReplayEntries: 2` 下连续发送 5 个错误 HMAC（全返 `401 ERR_AUTH_FAILED`），随后 2 个合法请求均通过（`200`/`204` + 合法 `X-APIS-Server-Proof`），第 3 个合法请求命中 `401 ERR_REPLAY_DETECTED` 证实上限真实生效。 |
| 7 | **[L-03.1 & L-03.2]** `longpoll.go` fail `activeSess` 及 `$TMP_DIR` `mktemp` 写配置 | **PASS** | • **L-03.1**：[`internal/agent/client/longpoll.go:348-358`](../../internal/agent/client/longpoll.go#L348-L358) 非 2xx 分支对 `errors.Is(parsedErr, ErrServerAuthFailed)` 与 `protocol.ErrRevoked` 均立即执行 `activeSess.fail(...)`，与 3xx 及 2xx 验签失败路径一致。<br/>• **L-03.2**：[`scripts/install-agent.sh:653-654,749-788`](../../scripts/install-agent.sh#L749-L788) 在 root 独享 `0700` `$TMP_DIR` 内以 `mktemp "${TMP_DIR}/config.yaml.XXXXXX"` 生成 `0600` 临时文件，再 `rm -f "$CONFIG_PATH"`、`install -m 0600` 写入并按 `--user` 执行 `chown`/`chmod`。 |

### 5.2 二轮终版实跑命令验证汇总

> 注：复检宿主机（Windows）未安装 GNU `make`，已将 [`Makefile:7-29`](../../Makefile#L7-L29) 中 `make security-regression` 依赖的 3 个目标（`redline-audit`、`lint-install-script`、`go test -v -race -count=1 -run TestSecurityRegression ./...`）逐条原样实跑，并将 Git `usr/bin` 加入 `PATH` 以启用真实 `sh`/`dash`/`bash` 与 `openssl`。

| # | 验证命令 | 退出码 | 实测关键输出 |
| :-: | :--- | :-: | :--- |
| 1 | `git grep -n "regexp" -- internal/guard/ internal/server/guard/`（含 `--untracked`） | `1`（0 命中） | 严格 0 命中；`redline-audit` 其余两项（`relay`、`web/src`）亦严格 0 命中 |
| 2 | `sh -n scripts/install-agent.sh` / `dash -n` / `bash -n` | `0 / 0 / 0` | POSIX `sh`、`dash`、`bash` 静态语法检查全通过 |
| 3 | `go test -v -race -count=1 -run TestSecurityRegression_F07 ./cmd/server`（含 `sh`/`dash`/`bash` + `openssl`） | `0` | 4 个子测试及 `InstallScriptRealShellEd25519Verify/{sh,dash,bash}` 全 **PASS**（**0 SKIP**，总耗时 `18.03s`） |
| 4 | `go test -v -race -count=1 -run TestSecurityRegression ./...`（含 `sh`/`dash`/`bash` + `openssl`） | `0` | F-01 ~ F-07 全矩阵 9 个顶层回归用例全 **PASS**（**0 SKIP**、**0 FAIL**） |
| 5 | `go test -race -count=1 ./...`（含 `sh`/`dash`/`bash` + `openssl`） | `0` | 全部 12/12 含测试 Go 包全 **PASS**（`cmd/server` `15.20s` 实跑 shell+openssl，0 竞态） |

### 5.3 最终验收裁定与发版前置检查项

- **终版裁定**：**GO（通过）** —— 本次安全加固（F-01 ~ F-07 / P0-1 ~ P2-2）及首轮红队复核发现的 7 项缺陷已全部闭环，可提交合入主干并执行版本发布。
- **发版前置运维核对**：
  1. 推送正式 `v*` tag 前，确认仓库 GitHub Secret `APIS_RELEASE_SIGNING_KEY` 与 [`scripts/install-agent.sh:17`](../../scripts/install-agent.sh#L17) 内置公钥 `XPimvt3OFw+nzH3I9LqCNDnh2K1EDgZtJrTig3MK340=` 为同一 Ed25519 密钥对（`release.yml` 已配置强制匹配门禁，不匹配将自动中止发版与 Docker 推送）。
  2. 后续迭代可按需跟进非阻断纵深项（L-03.3 `buildEnv` 扩展变量黑名单、L-03.4 接入层对 `/api/v1/agent/*` 配置常规限流）。
