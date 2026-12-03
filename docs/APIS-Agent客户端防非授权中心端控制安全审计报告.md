# APIS Agent 客户端防非授权中央服务器控制安全审计报告

| 文档属性 | 内容 |
| :--- | :--- |
| **项目名称** | APIS（面向个人开发者的轻量化 AI 交互式运维排障平台） |
| **审计主题** | 客户端 Agent 被非授权中央服务器（Unauthorized Central Server）恶意控制风险专项审计 |
| **审计日期** | 2026-12-02 |
| **审计范围** | `cmd/agent/`、`internal/agent/client/`、`internal/agent/executor/`、`internal/agent/relay/`、`internal/protocol/`、`internal/server/hub/`、`internal/server/api/register.go`、`scripts/install-agent.sh` |
| **总体风险评级** | **中高危（Medium-High）** |
| **发现项汇总** | **高危 3 项（F-01 ~ F-03）** / **中-高危 1 项（F-04）** / **中危 3 项（F-05 ~ F-07）** |

> [!IMPORTANT]
> 本报告基于仓库当前真实源码静态审计得出，所有文件路径与行号均与当前工作区代码逐行核对。报告聚焦防御性架构评估与可落地的工程加固方案，所有修复建议均严格遵循 [AGENTS.md](file:///d:/GitHub/APIS/AGENTS.md) 中的 `CGO_ENABLED=0` 静态交叉编译、协议唯一真相源（`internal/protocol`）及 AST 确定性风控等硬约束。

---

## 1. 审计结论摘要（Executive Summary）

### 1.1 核心结论

**存在明确且中高危的被非授权中央服务器恶意控制的风险。**

当前 APIS Agent 采用了**纯出站连接模型**（无入站控制端口），并在使用 `wss://` 时默认开启 TLS 1.2+ 校验，能有效抵御外部主动扫描与未经授权的直连入侵。然而，针对“**非授权中央服务器冒充或劫持控制通道**”这一威胁模型，当前架构存在**信任锚单一**与**纵深防御缺失**两大结构性短板：

1. **应用层缺乏服务端身份证明（单向认证）**：Agent 建连后直接向对端发送明文 `node_secret`，而服务端仅返回不含任何密码学证明的 `AUTH_ACK {ok: true}`。整个系统对“对方是否为合法中心端”的判断 **100% 退化为传输层 TLS 域名证书校验**。
2. **传输层存在多个降级与绕过缺口**：代码与安装脚本均显式放行明文 `ws://` / `http://`；配置私有 `tls.ca_file` 时未隔离系统根证书池；长轮询客户端未禁用 HTTP 自动重定向且跨站不剥离自定义密钥头；环境变量可静默覆盖 `0600` 配置文件。
3. **Agent 本地零安全护栏**：AST 安全风控仅部署在中心端，Agent 对收到的 `EXEC_REQ` 无条件调用 `/bin/sh -c` 以 `root` 权限执行，且允许服务端任意覆盖环境变量。

### 1.2 当前信任链与薄弱点拓扑

```mermaid
flowchart LR
    subgraph Host["被管节点（默认 root 权限）"]
        CFG["/etc/apis-agent/config.yaml<br/>(0600, 但可被环境变量覆盖)"]
        ENV["进程环境变量<br/>APIS_SERVER_URL / HTTP_PROXY"]
        CLI["agent/client<br/>允许 ws:// & http://<br/>ca_file 仅追加未隔离<br/>长轮询允许自动重定向"]
        EXEC["agent/executor<br/>无 AST 护栏 / 无指令验签<br/>root 权限 /bin/sh -c"]
        CFG --> CLI
        ENV -.->|"静默覆盖 (F-06)"| CLI
        CLI -->|"盲分发 EXEC_REQ (F-03)"| EXEC
    end

    subgraph Net["不可信网络 / 代理 / 中继 / DNS"]
        MITM["链路 MITM / 恶意外代 / 重定向<br/>域名过期抢注 / 公共 CA 伪造证书"]
    end

    subgraph Srv["对端服务端（合法或非授权）"]
        AUTH["单向认证 (F-01)<br/>接收明文 node_secret<br/>直接回复 ok:true 即可下发指令"]
    end

    CLI <-->|"WSS / HTTPS LongPoll<br/>或明文 WS / HTTP (F-02)"| MITM
    MITM <--> AUTH
```

---

## 2. 审计范围与威胁模型

### 2.1 审计文件清单

| 模块 | 核心审计文件 | 审计关注点 |
| :--- | :--- | :--- |
| Agent 入口与配置 | [cmd/agent/main.go](file:///d:/GitHub/APIS/cmd/agent/main.go)、[cmd/agent/config.go](file:///d:/GitHub/APIS/cmd/agent/config.go) | TLS 根证书池构造、环境变量覆盖优先级、运行上下文装配 |
| Agent 传输客户端 | [internal/agent/client/config.go](file:///d:/GitHub/APIS/internal/agent/client/config.go)、[dialer.go](file:///d:/GitHub/APIS/internal/agent/client/dialer.go)、[client.go](file:///d:/GitHub/APIS/internal/agent/client/client.go)、[wss.go](file:///d:/GitHub/APIS/internal/agent/client/wss.go)、[longpoll.go](file:///d:/GitHub/APIS/internal/agent/client/longpoll.go) | 协议 Scheme 白名单、代理与中继 SNI、重定向策略、握手鉴权、断线重连、指令分发 |
| Agent 命令执行器 | [internal/agent/executor/executor.go](file:///d:/GitHub/APIS/internal/agent/executor/executor.go)、[config.go](file:///d:/GitHub/APIS/internal/agent/executor/config.go) | 指令合法性校验、L3 红线拦截、环境变量注入优先级 |
| Agent 定向中继 | [internal/agent/relay/relay.go](file:///d:/GitHub/APIS/internal/agent/relay/relay.go)、[config.go](file:///d:/GitHub/APIS/internal/agent/relay/config.go) | 监听绑定约束、盲转发隔离性、中继节点被控对下游的影响 |
| 通信协议与服务端握手 | [internal/protocol/messages.go](file:///d:/GitHub/APIS/internal/protocol/messages.go)、[envelope.go](file:///d:/GitHub/APIS/internal/protocol/envelope.go)、[internal/server/hub/ws.go](file:///d:/GitHub/APIS/internal/server/hub/ws.go)、[longpoll.go](file:///d:/GitHub/APIS/internal/server/hub/longpoll.go)、[hub.go](file:///d:/GitHub/APIS/internal/server/hub/hub.go)、[internal/server/store/crypto.go](file:///d:/GitHub/APIS/internal/server/store/crypto.go) | 鉴权载荷设计、密钥哈希存储方式、服务端响应结构 |
| 部署与注册链路 | [scripts/install-agent.sh](file:///d:/GitHub/APIS/scripts/install-agent.sh)、[internal/server/api/register.go](file:///d:/GitHub/APIS/internal/server/api/register.go) | 二进制完整性校验、systemd 权限、配置文件渲染 |

### 2.2 威胁模型定义

本审计假设攻击者**尚未获得目标被管节点的 `root` 权限**，但可能具备以下一种或多种能力，试图通过架设**非授权中央服务器**控制目标 Agent：
1. **网络链路中间人（On-Path MITM）**：位于同一局域网、企业出口代理、ISP/BGP 路径或已失陷的 Relay 中继节点上。
2. **域名或边缘基础设施控制**：通过域名过期抢注、子域名接管、DNS 劫持、共享反代/CDN 失陷或公共/企业 CA 误签获取目标域名证书。
3. **非特权环境干扰**：无法修改 `0600` 的 `/etc/apis-agent/config.yaml`，但能影响容器编排环境变量、代理环境变量或上游 HTTP 重定向行为。

---

## 3. 现有安全基线评估（已落实的正面控制）

| 控制项 | 代码位置 | 评估结果 |
| :--- | :--- | :--- |
| **纯出站连接架构** | [cmd/agent/main.go](file:///d:/GitHub/APIS/cmd/agent/main.go#L109-L150) | Agent 不暴露任何入站控制端口，非授权服务器无法主动发起直连指令推送。 |
| **默认启用 TLS 1.2+ 且未跳过证书校验** | [cmd/agent/main.go](file:///d:/GitHub/APIS/cmd/agent/main.go#L179-L182) | `buildTLSConfig` 强制 `MinVersion: tls.VersionTLS12`，未出现 `InsecureSkipVerify: true`。 |
| **中继模式下端到端 TLS 与 SNI 保护** | [internal/agent/client/dialer.go](file:///d:/GitHub/APIS/internal/agent/client/dialer.go#L59-L72) | 经由 `RelayViaAddr` 拨号时强制保持 `TLSClientConfig.ServerName = serverURL.Hostname()`；中继本身只做 L4 盲转发（[relay.go](file:///d:/GitHub/APIS/internal/agent/relay/relay.go#L439-L480)）。在使用 `wss://` 时，恶意外层中继无法解密或篡改流量。 |
| **中继节点防 SSRF 与防公网暴露** | [internal/agent/relay/config.go](file:///d:/GitHub/APIS/internal/agent/relay/config.go#L148-L264) | 禁止绑定 `0.0.0.0` / `[::]` 及公网 IP，转发目标固定为 `server.addr` 且不读取客户端首包。 |
| **配置文件权限与目录隔离** | [scripts/install-agent.sh](file:///d:/GitHub/APIS/scripts/install-agent.sh#L491-L511) | 安装脚本使用 `umask 077` 并将配置目录设为 `0700`、配置文件设为 `0600`。 |
| **入站消息类型受限** | [internal/agent/client/client.go](file:///d:/GitHub/APIS/internal/agent/client/client.go#L313-L341) | `dispatchInbound` 仅处理 `EXEC_REQ` 与 `EXEC_CANCEL`，协议层未提供远程改写 `server.url` 或热更新二进制的指令类型（但任意命令执行本身已等价于完全控制）。 |

---

## 4. 详细安全发现项（Findings）

### F-01：【高危 / 架构级】协议层仅做单向认证，缺乏服务端身份密码学证明且首包暴露明文密钥

- **代码位置**：
  - [internal/agent/client/wss.go:186-231](file:///d:/GitHub/APIS/internal/agent/client/wss.go#L186-L231)（`authenticateWSS`）
  - [internal/agent/client/longpoll.go:103-136](file:///d:/GitHub/APIS/internal/agent/client/longpoll.go#L103-L136)、[longpoll.go:302-305](file:///d:/GitHub/APIS/internal/agent/client/longpoll.go#L302-L305)（`authenticateLongPoll` / `setAuthHeaders`）
  - [internal/protocol/messages.go:16-23](file:///d:/GitHub/APIS/internal/protocol/messages.go#L16-L23)（`AuthAckPayload`）
  - [internal/agent/client/client.go:85-143](file:///d:/GitHub/APIS/internal/agent/client/client.go#L85-L143)（持久化无限重连循环）
- **问题详情**：
  1. **服务端零证明**：WSS 握手时 Agent 发送 `AUTH_REQ`，随后仅校验对端返回的 `AuthAckPayload.OK == true`。`AuthAckPayload` 不含任何服务端签名、挑战-响应 MAC 或证书绑定字段。
  2. **明文凭证先发**：Agent 在确认对端是合法中心端之前，就把明文 `NodeSecret` 放入 `AUTH_REQ`（WSS）或 `X-APIS-Node-Secret` HTTP 头（长轮询）直接发出。
  3. **长轮询逐次信任响应**：`GET /api/v1/agent/poll` 只要返回 HTTP `200` 与合法 JSON 的 `messages` 数组，Agent 便直接执行其中所有 `EXEC_REQ`，无任何应用层完整性或来源校验。
- **安全影响**：
  - 任何能够在传输层响应连接（或拥有该域名受信任 TLS 证书）的非授权服务器，**无需事先知晓 `node_secret` 或攻破原中心端数据库**，只要对所有连入请求统一回复 `{"ok": true}` 即可立刻接管节点，同时还能收集所有连入节点的明文 `node_secret`。
  - 结合 Agent 默认每 1s→30s 指数退避无限重连的特性，若域名日后过期、被抢注或发生子域名接管，所有未卸载的存量/遗留节点将自动向新域名持有人交出控制权。

---

### F-02：【高危】客户端、服务端模板与安装脚本均允许明文 `ws://` / `http://` 传输

- **代码位置**：
  - [internal/agent/client/config.go:130-134](file:///d:/GitHub/APIS/internal/agent/client/config.go#L130-L134)（`applyDefaultsAndValidate` 放行 `"ws"`, `"wss"`, `"http"`, `"https"`）
  - [internal/agent/client/config.go:202-209](file:///d:/GitHub/APIS/internal/agent/client/config.go#L202-L209)（`deriveLongPollURLs` 将 `ws` 降级映射为 `http`）
  - [scripts/install-agent.sh:327-331](file:///d:/GitHub/APIS/scripts/install-agent.sh#L327-L331)（允许 `--server http://...` 并生成 `ws://` 配置）
  - [internal/server/api/register.go:630-635](file:///d:/GitHub/APIS/internal/server/api/register.go#L630-L635)（离线配置推导允许 `ws`/`http`）
- **问题详情**：
  客户端未强制要求加密传输协议，既没有在 `cmd/agent` 启动时拒绝明文 `ws://`/`http://`，也没有提供强制 TLS 策略开关。
- **安全影响**：
  在个人开发者高频出现的内网直连、临时调试或反向代理未配置 HTTPS 场景下，使用 `ws://` / `http://` 会导致**服务端身份校验完全失效**。任何同网段攻击者、恶意 HTTP 代理、被控网关或被控 Relay 中继节点均可直接劫持明文流，冒充中央服务器接管节点。

---

### F-03：【高危 / 纵深防御缺失】Agent 端零命令风控护栏，且默认以 `root` 权限盲执行所有指令与环境变量

- **代码位置**：
  - [internal/agent/client/client.go:313-326](file:///d:/GitHub/APIS/internal/agent/client/client.go#L313-L326)（`dispatchInbound`）
  - [internal/agent/executor/executor.go:249-362](file:///d:/GitHub/APIS/internal/agent/executor/executor.go#L249-L362)（`Execute` 直接调用 `/bin/sh -c`）
  - [internal/agent/executor/config.go:230-292](file:///d:/GitHub/APIS/internal/agent/executor/config.go#L230-L292)（`buildEnv` 将服务端传入的 `req.Env` 设为最高优先级）
  - [scripts/install-agent.sh:523-539](file:///d:/GitHub/APIS/scripts/install-agent.sh#L523-L539)（systemd 服务默认 `root` 运行且 `NoNewPrivileges=false`）
- **问题详情**：
  1. AST 语法树风控引擎（`internal/server/guard/`）仅存在于中心端，Agent 本地未对 `EXEC_REQ.Command` 做任何 L3 毁灭性红线检查或指令签名校验。
  2. `buildEnv` 允许服务端通过 `req.Env` 覆盖任意环境变量（包括 `PATH`、`LD_PRELOAD`、`LD_LIBRARY_PATH`、`BASH_ENV` 等），无黑名单或只读保护。
  3. 默认安装为 `root` 权限的常驻 systemd 服务。
- **安全影响**：
  将非授权服务器控制的风险影响放大到极限——一旦连接被劫持（或合法中心端失陷），被管节点不存在任何本地止损或降权防线，攻击者可瞬时完成整机持久化接管或不可逆数据销毁。

---

### F-04：【中-高危】配置私有 `tls.ca_file` 时未隔离系统根证书池，且缺失公钥/证书钉扎

- **代码位置**：
  - [cmd/agent/main.go:165-183](file:///d:/GitHub/APIS/cmd/agent/main.go#L165-L183)（`buildTLSConfig`）
- **问题详情**：
  ```go
  pool, err := x509.SystemCertPool()
  if err != nil || pool == nil {
      pool = x509.NewCertPool()
  }
  if strings.TrimSpace(caFile) != "" {
      ...
      pool.AppendCertsFromPEM(pemBytes)
  }
  ```
  当用户显式配置 `tls.ca_file`（通常是为了将信任收紧到自建私有 CA）时，代码仍然先加载操作系统的全部 `SystemCertPool()`，仅把 `ca_file` 追加到信任池中，而非使用独立的私有证书池。此外，客户端不支持服务端证书/SPKI 指纹钉扎（Certificate/SPKI Pinning）。
- **安全影响**：
  在私有 CA 部署或高敏内网场景下，运维人员误以为 Agent 只认自己的 CA，但实际上操作系统内置的 100+ 公共 CA 或企业代理根证书依然全部受信任。若攻击者通过公共 CA 或企业内网其他受信任 CA 签发了同名证书，仍可成功冒充中心端。

---

### F-05：【中危】长轮询 `http.Client` 未禁用自动重定向，存在跨站泄露密钥与指令劫持风险

- **代码位置**：
  - [internal/agent/client/dialer.go:89-90](file:///d:/GitHub/APIS/internal/agent/client/dialer.go#L89-L90)（`wsClient`、`lpHTTPClient` 未设置 `CheckRedirect`）
  - [internal/agent/client/longpoll.go:151-161](file:///d:/GitHub/APIS/internal/agent/client/longpoll.go#L151-L161)、[longpoll.go:273-283](file:///d:/GitHub/APIS/internal/agent/client/longpoll.go#L273-L283)
- **问题详情**：
  - Go 标准库 `http.Client` 默认自动跟随最多 10 次 `301`/`302`/`303`/`307`/`308` 重定向。
  - Go `net/http` 在跨域名重定向时仅自动剥离 `Authorization`、`Www-Authenticate`、`Cookie` 等标准头，**不会剥离自定义认证头 `X-APIS-Node-ID` 与 `X-APIS-Node-Secret`**。
- **安全影响**：
  当 Agent 降级到 HTTPS 长轮询模式时，若前端反代、CDN、WAF 或上游域名被配置了恶意或错误重定向（含重定向至非授权第三方域名甚至明文 `http://`），Agent 会自动跟随重定向，将明文 `X-APIS-Node-Secret` 发送给第三方服务器，并把第三方返回的 `messages` 当作合法指令执行。

---

### F-06：【中危】环境变量可静默覆盖 `0600` 配置文件且默认继承系统代理环境变量

- **代码位置**：
  - [cmd/agent/config.go:223-239](file:///d:/GitHub/APIS/cmd/agent/config.go#L223-L239)（`applyAgentEnvOverrides`：`APIS_SERVER_URL`、`APIS_SERVER_ADDR`、`APIS_CA_FILE`、`APIS_RELAY_VIA_ADDR`）
  - [cmd/agent/main.go:33-35](file:///d:/GitHub/APIS/cmd/agent/main.go#L33-L35)（`APIS_AGENT_CONFIG`）
  - [internal/agent/client/dialer.go:94-97](file:///d:/GitHub/APIS/internal/agent/client/dialer.go#L94-L97)（`Proxy: http.ProxyFromEnvironment`）
- **问题详情**：
  1. 即使 `/etc/apis-agent/config.yaml` 已被锁死为 `0600`，`loadAgentConfig` 仍无条件应用环境变量覆盖，允许外部通过 `APIS_SERVER_URL` 与 `APIS_CA_FILE` 将 Agent 指向非授权中心端并注入恶意 CA，且启动日志未对覆盖行为发出高危告警。
  2. 未配置 `proxy_url` 和 `relay_via.addr` 时，`defaultTransport` 默认读取宿主机环境变量 `HTTP_PROXY` / `HTTPS_PROXY`，在未察觉的情况下将流量导向外部代理服务器。
- **安全影响**：
  在容器化部署（如 Kubernetes/Docker 编排层环境变量注入）、CI/运维包装脚本或 systemd EnvironmentFile 权限配置不当的场景下，攻击者无需写权限修改 `config.yaml` 即可篡改 Agent 连接目标。

---

### F-07：【中危】在线安装脚本同源拉取二进制与校验文件，缺失非对称签名验证

- **代码位置**：
  - [scripts/install-agent.sh:423-435](file:///d:/GitHub/APIS/scripts/install-agent.sh#L423-L435)
- **问题详情**：
  安装脚本通过 `curl -fsSL`（自动跟随重定向、未限制 HTTPS）从同一个 `${DOWNLOAD_BASE}`（默认 `${SERVER_URL}/downloads`）先后下载 `SHA256SUMS` 与 `apis-agent-linux-<arch>`，仅对比二者哈希，未验证 `SHA256SUMS` 的非对称数字签名。
- **安全影响**：
  若安装阶段使用 `http://`、发生 DNS 劫持或下载源被篡改，攻击者可同步替换二进制和 `SHA256SUMS`，绕过完整性校验并直接以 `root` 权限植入被篡改的 Agent（指向任意恶意中央服务器）。

---

## 5. 典型组合威胁场景评估

| 场景编号 | 组合风险项 | 攻击面推演（概念层） | 危害程度 |
| :--- | :--- | :--- | :---: |
| **场景 A：明文链路 / 中继劫持** | F-01 + F-02 + F-03 | 用户在内网使用 `http://` / `ws://` 部署，或中继节点失陷。链路中间人直接拦截 TCP 流、回复 `AUTH_ACK {ok: true}` 并下发 `EXEC_REQ`，无需知晓 `node_secret` 即获节点 `root` 控制权。 | **严重** |
| **场景 B：域名失控导致全网接管** | F-01 + F-03 + 无限重连 | 个人开发者中心端域名到期未续费、DNS CNAME 悬空或反代失陷。接管者通过 ACME 自动申请该域名合法证书并架设伪造 Hub，存量 Agent 每 30s 自动回连、主动送出 `node_secret` 并服从任意 `root` 命令。 | **高危** |
| **场景 C：私有 CA 信任边界击穿** | F-01 + F-04 + F-03 | 内网环境配置了 `tls.ca_file` 期望仅信任私有 CA，但因 `SystemCertPool` 仍全量生效，持有任意系统受信任 CA 签发证书的伪造服务端依然能通过握手并接管节点。 | **中-高危** |
| **场景 D：长轮询重定向跨站劫持** | F-01 + F-05 + F-03 | 链路封禁 WebSocket 触发长轮询降级，反代/上游被植入重定向规则导向非授权域名，Agent 自动携带 `X-APIS-Node-Secret` 跟随请求并执行目标返回的 `EXEC_REQ`。 | **中危** |

---

## 6. 分阶段建议解法（Remediation Plan）

建议按 **P0（快速止血）→ P1（协议级双向鉴权与指令签名根治）→ P2（纵深防御与供应链加固）** 三个阶段推进实施。

---

### 6.1 P0 阶段：零协议破坏的快速止血加固（优先级：最高）

#### 解法 P0-1：默认强制加密传输（针对 F-02）
- **改动位置**：[internal/agent/client/config.go](file:///d:/GitHub/APIS/internal/agent/client/config.go)、[cmd/agent/main.go](file:///d:/GitHub/APIS/cmd/agent/main.go)、[scripts/install-agent.sh](file:///d:/GitHub/APIS/scripts/install-agent.sh)
- **实施要点**：
  1. 在 `client.Config` 中新增 `AllowInsecureTransport bool`（默认 `false`）。当其为 `false` 时，`applyDefaultsAndValidate` 仅允许 `wss` 与 `https`，遇到 `ws://` / `http://` 直接返回校验错误拒绝启动。
  2. `cmd/agent` 仅在显式传入 CLI 参数 `--allow-insecure-transport` 时允许明文（并输出显著 `WARN` 审计日志）；`install-agent.sh` 默认拒绝 `http://`，除非显式传入 `--allow-http`。

#### 解法 P0-2：隔离私有 CA 证书池并支持 SPKI 公钥钉扎（针对 F-04）
- **改动位置**：[cmd/agent/main.go](file:///d:/GitHub/APIS/cmd/agent/main.go)、[cmd/agent/config.go](file:///d:/GitHub/APIS/cmd/agent/config.go)
- **实施要点**：
  1. 修正 `buildTLSConfig(caFile string)`：
     - 当 `caFile != ""` 时，**仅创建空的 `x509.NewCertPool()`** 并只加载 `caFile` 中的证书（彻底隔离系统根证书池）；如确需合并系统池，须由独立配置项 `tls.append_system_ca: true` 显式声明。
     - 当 `caFile == ""` 时，保持默认使用 `x509.SystemCertPool()`。
  2. 在 `config.yaml` 的 `tls:` 段新增可选字段 `server_spki_sha256`（支持列表，方便证书轮换时配置主备两个公钥指纹），通过 `tls.Config.VerifyConnection` 校验对端叶证书或中间 CA 证书的 `SubjectPublicKeyInfo` SHA-256 指纹。

#### 解法 P0-3：禁用长轮询与 WSS 客户端 HTTP 自动重定向（针对 F-05）
- **改动位置**：[internal/agent/client/dialer.go](file:///d:/GitHub/APIS/internal/agent/client/dialer.go#L89-L90)
- **实施要点**：
  为 `wsClient` 与 `lpHTTPClient` 统一配置拒绝重定向策略：
  ```go
  rejectRedirect := func(req *http.Request, via []*http.Request) error {
      return http.ErrUseLastResponse
  }
  wsClient = &http.Client{Transport: baseTransport, CheckRedirect: rejectRedirect}
  lpHTTPClient = &http.Client{Transport: baseTransport, CheckRedirect: rejectRedirect}
  ```
  遇到 `3xx` 状态码时直接作为异常响应中止请求并告警，杜绝跨站泄露 `X-APIS-Node-Secret` 及执行重定向目标指令。

#### 解法 P0-4：收紧环境变量覆盖与隐式代理行为（针对 F-06）
- **改动位置**：[cmd/agent/config.go](file:///d:/GitHub/APIS/cmd/agent/config.go#L223-L239)、[internal/agent/client/dialer.go](file:///d:/GitHub/APIS/internal/agent/client/dialer.go#L94-L97)
- **实施要点**：
  1. 默认禁用 `applyAgentEnvOverrides` 对安全敏感字段（`server.url`、`server.addr`、`tls.ca_file`、`relay_via.addr`）的覆盖；仅在显式开启 `--allow-env-override`（供 E2E/容器测试使用）时生效。
  2. 在 `defaultTransport()` 中将 `Proxy` 设为 `nil`，**仅当配置文件显式设置 `proxy_url` 时才启用代理**，避免被宿主机遗留的 `HTTP_PROXY`/`HTTPS_PROXY` 劫持流量。

---

### 6.2 P1 阶段：协议层双向鉴权与指令防伪（针对 F-01，核心根治）

> [!WARNING]
> **密码学设计防坑提示**：若客户端在验证服务端身份前就先在 `AUTH_REQ` 中发送了明文 `node_secret`，那么任何伪造服务端在收到 `node_secret` 后都能自行计算出 `SHA-256(node_secret)` 并伪造出对称 HMAC 响应。因此，**必须确保 `node_secret` 永不明文上行，或必须先完成服务端挑战证明，再完成客户端响应证明**。

推荐采用**双层组合方案**：**（1）零表结构变更的双向挑战-响应握手** + **（2）中心端 Ed25519 公钥钉扎与逐条指令签名**。两项变更均须严格定义在唯一真相源 `internal/protocol/` 中并同步双端验收。

#### 解法 P1-1：基于现有 `secret_hash` 的双向挑战-响应握手（零 DB 迁移）

当前服务端 SQLite 已在 `nodes.secret_hash` 中存储了 256-bit 熵值密钥的哈希 `H = SHA-256(node_secret)`（见 [crypto.go:223](file:///d:/GitHub/APIS/internal/server/store/crypto.go#L223)）。双方天然共享对称根材料 `K = decodeHex(secret_hash)`（Agent 本地对 `node_secret` 做一次 SHA-256 即可得到相同的 32 字节 `K`），且无需在网络上传输明文 `node_secret` 或 `K`：

```mermaid
sequenceDiagram
    participant A as Agent (持有 node_secret, 本地算 K=SHA256(secret))
    participant S as Central Server (SQLite 存 K=secret_hash)

    Note over A,S: 1. 建立 TLS 1.2+ 连接（含可选私有 CA / SPKI Pinning）
    A->>S: AUTH_HELLO { node_id, client_nonce (32B), agent_meta }
    Note right of A: 不发送 node_secret，伪造服务端无法套取密钥
    S->>S: 查询 SQLite 获取 K = secret_hash，检查是否已吊销<br/>生成 server_nonce (32B) 与 server_time
    S->>S: server_proof = HMAC-SHA256(K, "apis-srv-auth-v1|" + node_id + "|" + client_nonce + "|" + server_nonce + "|" + server_time)
    S->>A: AUTH_CHALLENGE { server_nonce, server_time, server_proof }
    A->>A: 校验 server_time 偏差(±5m) 并用本地 K 恒定时间验证 server_proof
    alt server_proof 校验失败
        A--xS: 立即断开连接并记录 CRITICAL 告警（疑似非授权中心端）
    else server_proof 校验通过
        A->>A: client_proof = HMAC-SHA256(K, "apis-cli-auth-v1|" + node_id + "|" + client_nonce + "|" + server_nonce + "|" + server_time)
        A->>S: AUTH_REQ { node_id, client_proof }
        S->>S: 校验 client_proof 与吊销状态
        S->>A: AUTH_ACK { ok: true, heartbeat_interval_sec, server_time }
    end
```

- **核心安全收益**：
  - 即使攻击者抢注过期域名并拿到合法公共 CA 证书，因为其不知晓该节点的 `secret_hash`，**无法算出正确的 `server_proof`**，Agent 在校验阶段即刻阻断。
  - 明文 `node_secret` 永不离开被管节点，即便连接误触伪造服务端也不会泄露凭证。
  - **零数据库迁移成本**：完全复用现有 `nodes.secret_hash` 字段。
- **长轮询适配**：
  - `POST /api/v1/agent/report` 与 `GET /api/v1/agent/poll` 废弃明文 `X-APIS-Node-Secret` 头，改为 `X-APIS-Node-ID` + `X-APIS-Timestamp` + `X-APIS-Nonce` + `X-APIS-Signature`（使用 `K` 对请求方法、路径、时间戳、Nonce 与 Body 哈希做 HMAC-SHA256），服务端响应头同步返回 `X-APIS-Server-Proof` 供 Agent 验签。

#### 解法 P1-2：中心端 Ed25519 公钥钉扎 + `EXEC_REQ` 逐条指令签名（防反代/DB 只读泄露）

若需进一步防范“**反向代理/CDN 失陷（TLS 在反代终结）**”或“**中心端 SQLite 备份只读泄露**”等高阶威胁，可在协议中引入非对称签名：

1. **中心端密钥初始化**：`cmd/server` 启动时在数据目录生成并持久化 Ed25519 密钥对（如 `/data/.server-signing.key`，权限 `0600`），仅暴露公钥 `server_pub_key`（Base64/Hex）。
2. **注册期钉扎公钥**：在线注册响应与离线 `config.yaml` 模板写入 `auth.server_public_key`（允许配置最多 2 个公钥以支持平滑密钥轮换）。
3. **指令级签名与防重放**：
   - 在 `protocol.ExecReqPayload`（及 `ExecCancelPayload`）中增加 `IssuedAt int64`、`Nonce string`、`ServerSig string`。
   - 中心端 `Hub` 在下发 `EXEC_REQ` 前，用 Ed25519 私钥对规范化字节串签名：
     `sign("apis-exec-v1|" + node_id + "|" + task_id + "|" + issued_at + "|" + nonce + "|" + timeout_sec + "|" + max_output_bytes + "|" + SHA256(command) + "|" + canonicalJSON(env))`
   - Agent 在 `dispatchInbound` 阶段**先校验**：
     1. `ServerSig` 是否通过本地 `server_public_key` 的 Ed25519 验签；
     2. `IssuedAt` 是否在允许时间窗内（如 ±120s）；
     3. `(task_id, nonce)` 是否未在本地去重缓存中出现过（防重放）。
   - 任一项校验失败则直接拒绝执行并记录高危安全审计日志。
4. **优势**：Go 标准库 `crypto/ed25519` 为纯 Go 实现，**零新增第三方依赖，完全兼容 `CGO_ENABLED=0` 静态编译**，且同时覆盖 WSS 与 HTTPS 长轮询两条传输通道。

---

### 6.3 P2 阶段：Agent 端纵深防御与安装供应链加固（针对 F-03、F-07）

#### 解法 P2-1：Agent 本地最小化 L3 AST 安全护栏与环境变量白/黑名单（针对 F-03）
- **改动位置**：`internal/agent/executor/`（注意：属于 [AGENTS.md](file:///d:/GitHub/APIS/AGENTS.md) 定义的 3 个高危模块之一，实施前需先提交 Implementation Plan 审阅）
- **实施要点**：
  1. **共享/复用纯 Go L3 AST 检查**：`mvdan.cc/sh/v3` 已在 [go.mod](file:///d:/GitHub/APIS/go.mod#L8) 中引入且为纯 Go 实现（无 CGO）。可将 `internal/server/guard` 中无状态的 L3 绝对毁灭性红线 AST 判定逻辑下沉至共享包（例如 `internal/guard/l3` 或由协议/公共安全包导出），在 `Executor.Execute` 启动子进程前执行最后一道确定性拦截：凡触发 L3 红线或 AST 解析失败的命令，Agent 端直接拒绝执行并返回 `ExecStatusError`。
  2. **高危环境变量保护**：在 [internal/agent/executor/config.go](file:///d:/GitHub/APIS/internal/agent/executor/config.go#L232-L299) 的 `buildEnv` 中增加 `req.Env` 拒绝列表，禁止服务端覆盖以下进程加载与命令劫持类变量：
     `LD_PRELOAD`、`LD_LIBRARY_PATH`、`LD_AUDIT`、`LD_DEBUG_OUTPUT`、`PATH`、`IFS`、`ENV`、`BASH_ENV`、`SHELLOPTS`、`PS4`、`PROMPT_COMMAND`、`GCONV_PATH`、`LOCPATH`、`PYTHONPATH`、`NODE_OPTIONS`。
  3. **最小权限运行模式（可选配置）**：在 [install-agent.sh](file:///d:/GitHub/APIS/scripts/install-agent.sh) 中提供 `--user <non-root-user>` 安装选项，默认文档引导按运维需求采用受限 `sudoers` 策略而非全权 `root` 常驻运行。

#### 解法 P2-2：安装脚本非对称签名校验与 HTTPS 强制（针对 F-07）
- **改动位置**：[scripts/install-agent.sh](file:///d:/GitHub/APIS/scripts/install-agent.sh)、[.github/workflows/release.yml](file:///d:/GitHub/APIS/.github/workflows/release.yml)
- **实施要点**：
  1. 发布流水线使用项目维护者离线签名密钥（如 `minisign` / `cosign` / Ed25519）对 `SHA256SUMS` 生成 `SHA256SUMS.sig`，并将对应公钥内置在 `install-agent.sh` 中。
  2. `install-agent.sh` 强制仅允许 `https://`（除非显式 `--allow-http`），并在执行二进制安装前校验 `SHA256SUMS.sig`；对 `curl` 增加 `--proto '=https' --tlsv1.2` 参数防止重定向协议降级至明文 `http://`。

---

## 7. 建议实施路线与回归验证清单

### 7.1 推荐实施顺序

| 阶段 | 包含修复项 | 兼容性影响 | 预估工作量 |
| :--- | :--- | :--- | :---: |
| **Phase 1（P0）** | 禁明文 `ws://`/`http://`、私有 `ca_file` 隔离 + SPKI Pinning、禁用 HTTP 重定向、关闭默认环境变量覆盖与隐式代理 | 仅影响明文部署及依赖隐式环境变量的场景（均提供显式 CLI 开关兼容） | 1~2 天 |
| **Phase 2（P1）** | `internal/protocol` 新增双向挑战-响应握手（`AUTH_HELLO`/`AUTH_CHALLENGE`）与 `EXEC_REQ` Ed25519 逐条签名 | 协议版本升级，需中心端与 Agent 同步发布（可通过协议协商字段平滑过渡） | 3~5 天 |
| **Phase 3（P2）** | Agent 本地 L3 AST 护栏、敏感环境变量阻断、`install-agent.sh` 非对称验签与非 root 选项 | 向后兼容（符合高危模块先审后写流程） | 2~3 天 |

### 7.2 自动化安全回归测试用例清单（建议纳入 `security-regression` 矩阵）

1. **伪造服务端冒充测试（F-01）**：构造不掌握 `secret_hash` / `server_priv_key` 的恶意 Mock WSS/LongPoll Server，验证 Agent 在握手阶段立即拒绝连接且**未发出明文 `node_secret`**，且拒收一切 `EXEC_REQ`。
2. **明文协议阻断测试（F-02）**：以 `ws://` 与 `http://` 初始化 `client.New`，验证默认直接报错失败；仅在显式开启 `AllowInsecureTransport: true` 时放行。
3. **私有 CA 隔离与 SPKI Pinning 测试（F-04）**：为 Agent 配置自定义 CA-A，使用由系统池或其他 CA-B 签发但域名匹配的证书启动测试服务端，验证 TLS 握手必须失败。
4. **重定向防泄密测试（F-05）**：Mock Server 对 `GET /poll` 与 `POST /report` 返回 `302`/`307` 指向第二台捕获服务端，验证 Agent 拒绝跟随、第二台服务端收到 `0` 次请求、`X-APIS-Node-Secret` 零泄露。
5. **环境变量防覆盖测试（F-06）**：在设置 `APIS_SERVER_URL=wss://evil.invalid` 与 `HTTPS_PROXY=http://127.0.0.1:19999` 的进程环境下加载 `config.yaml`，验证默认严格保持配置文件中的目标地址且不走隐式代理。
6. **Agent 本地 L3 拦截与环境变量防注入测试（F-03）**：绕过中心端直接向 `Executor.Execute` 注入 L3 毁灭性命令（含语法混淆/解析失败）及 `req.Env["LD_PRELOAD"]` / `req.Env["PATH"]`，验证命令被本地阻断且高危环境变量不生效。
