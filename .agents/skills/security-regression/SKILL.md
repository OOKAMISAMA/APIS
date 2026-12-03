---
name: security-regression
description: Run the full APIS security redline regression matrix across AST guard (L1/L2/L3), L4 TLS blind relay, PGID kill executor, auth/token/revocation APIs, static code audits, and optional E2E red-team suites.
---

# APIS 全量安全红线回归矩阵

在合并高危模块改动、升级依赖或发布新版本前执行本 Skill，确保 `AGENTS.md` 中的全部安全铁律与安全审计报告第 7.2 节全部 6 类自动化安全回归用例零退化。

## 1. 一键触发安全审计回归矩阵（审计报告 7.2 节 6 大类 + F-07）

### 跨平台 Go 单命令触发（Linux / macOS / Windows / CI 通用）

```bash
go test -v -race -count=1 -run TestSecurityRegression ./...
```

或通过 Makefile 一键触发（包含静态红线审计与安装脚本语法核验）：

```bash
make security-regression
```

覆盖映射清单：
1. **F-01 伪造服务端冒充、双向认证、零明文泄露与 Ed25519 指令签名**：
   - `TestSecurityRegression_F01_RogueServerMutualAuthAndExecSigning`（`internal/agent/client`）
   - `TestSecurityRegression_F01_HubMutualAuthAndAntiReplay`（`internal/server/hub`）
2. **F-02 明文 `ws://` / `http://` 协议阻断**：
   - `TestSecurityRegression_F02_PlaintextTransportBlocked`（`internal/agent/client`）
   - `TestSecurityRegression_F02_AgentCLIPlaintextTransportBlocked`（`cmd/agent`）
3. **F-04 私有 CA 隔离与 SPKI Pinning**：
   - `TestSecurityRegression_F04_PrivateCAIsolationAndSPKIPinning`（`cmd/agent`）
4. **F-05 HTTP 302/307 重定向防泄密**：
   - `TestSecurityRegression_F05_RedirectBlockedZeroSecretLeak`（`internal/agent/client`）
5. **F-06 环境变量防覆盖与隐式代理禁用**：
   - `TestSecurityRegression_F06_EnvOverrideBlockedAndImplicitProxyDisabled`（`cmd/agent`）
   - `TestSecurityRegression_F06_ImplicitEnvProxyDisabled`（`internal/agent/client`）
6. **F-03 Agent 本地 L3 AST 拦截与环境变量防注入**：
   - `TestSecurityRegression_F03_LocalL3GuardAndEnvInjectionBlocked`（`internal/agent/executor`）
7. **F-07 / P2-2 安装脚本加固与 Ed25519 `SHA256SUMS.sig` 验签互通**：
   - `TestSecurityRegression_F07_InstallScriptAndReleaseSignature`（`cmd/server`）

## 2. Go 全量竞态与安全对抗单测

```bash
go test -race -count=1 ./...
```

重点安全测试包（可单独 `-v` 复核）：
- **Shell AST 风控引擎（L1/L2/L3 确定性判定）**：
  ```bash
  go test -v -race -count=1 ./internal/server/guard/... ./internal/guard/...
  ```
- **定向 L4 TLS 盲转发中继（禁通配监听、禁代理头解析、端到端 TLS 透传）**：
  ```bash
  go test -v -race -count=1 ./internal/agent/relay/...
  ```
- **进程组超时强杀、本地 L3 护栏与输出限流执行器（含 Linux PID 1 孤儿回收）**：
  ```bash
  go test -v -race -count=1 ./internal/agent/executor/...
  ```
- **鉴权、防爆破 429、一次性 Token、L3 强确认审批与 SQLite 加密**：
  ```bash
  go test -v -race -count=1 ./internal/server/api/... ./internal/server/store/... ./internal/server/hub/...
  ```

## 3. 源码红线静态审计（必须全部零命中）

```bash
# 1) guard 目录严禁使用 regexp 替代 AST
git grep -n "regexp" -- internal/server/guard/ internal/guard/

# 2) relay 目录生产代码严禁引入 crypto/tls 或 net/http（确保纯 L4 盲转发）
git grep -n '"crypto/tls"\|"net/http"' -- internal/agent/relay/ ':!internal/agent/relay/*_test.go'

# 3) 前端严禁使用 dangerouslySetInnerHTML（防止 XSS）
git grep -nE 'dangerouslySetInnerHTML[[:space:]]*[=:]' -- web/src/

# 4) Agent 必须保持 CGO_ENABLED=0 静态交叉编译通过
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/agent
```

## 4. 前端类型检查与安装脚本语法核验

```bash
cd web && npx tsc --noEmit && npm run build
sh -n scripts/install-agent.sh
bash -n scripts/install-agent.sh
```

## 5. 多容器 E2E 异常边界与红队回归（可选，需 Docker）

如需完整复跑 M4 隔离拓扑红队测试（S1–S5 与 E1–E7）：

```bash
bash tests/e2e/scripts/bootstrap.sh
bash tests/e2e/scripts/verify-isolation.sh
python3 tests/e2e/scripts/verify-s1-ast-bypass.py
python3 tests/e2e/scripts/verify-s2-l3-redline.py
python3 tests/e2e/scripts/verify-s3-auto-mode.py
python3 tests/e2e/scripts/verify-s4-relay-security.py
python3 tests/e2e/scripts/verify-s5-auth-attacks.py
bash tests/e2e/scripts/teardown.sh --purge
```
