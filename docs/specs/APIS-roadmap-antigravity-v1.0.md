# **APIS 研发排期与任务拆解（Antigravity 适配版 v1.0）**

| 文档属性 | 内容 |
| :---- | :---- |
| **项目代号** | APIS |
| **对应基线** | PRD v1.1 / UI/UX v1.0 / Tech Spec v1.0 |
| **开发方式** | 个人主导架构与验收 \+ **Google Antigravity** 多 Agent 协同开发 |
| **预计周期** | 12 \~ 15 个工作日（含联调、安全红队测试与单容器发布） |
| **更新日期** | 2026-11-30 |

# **1\. Antigravity 协同开发适配原则**

传统瀑布/敏捷拆解按"人天"划分，而使用 **Antigravity（Agent-First IDE）** 开发时，效率瓶颈不在敲代码速度，而在**上下文污染、多 Agent 文件冲突、以及缺乏自动化验收标准**。本排期针对 Antigravity 的核心机制做了 5 项专项适配：

* **契约先行，解锁多 Agent 并行（Agent Manager \+ `branch` Worktree）**  
  * 在 M0 阶段先单线程冻结 `internal/protocol`、数据库 Schema 和 REST/SSE API 契约。  
  * 契约冻结后，M1\~M3 拆分为严格隔离的 **4 条独立目录泳道**（Server Hub / Agent 执行器 / AI 与 AST 风控 / Web 前端），可在 Antigravity Agent Manager 中用独立的 Git Worktree（`branch` 模式）并发推进，避免合并冲突。  
* **规则前置（`AGENTS.md` \+ `.agents/rules/*.md`）**  
  * 将技术红线固化到项目根目录 `AGENTS.md`（常驻生效）与 `.agents/rules/` 扁平目录（带 YAML frontmatter 触发条件），防止不同对话或子 Agent 写跑偏（例如误用正则替代 AST 解析、误引入 CGO 破坏 Agent 静态编译）。  
* **高危模块强制走 Implementation Plan Artifact 审批**  
  * 对于 **Shell AST 风控引擎（L1/L2/L3）**、**L4 TLS 盲转发中继**、**进程组超时强杀** 3 个核心安全模块，要求 Antigravity 先产出 Implementation Plan Artifact，人工审阅通过后再放行写代码。  
* **可机器验证的验收闭环（Test-Driven \+ `/browser` Subagent）**  
  * 每个任务（Ticket）都附带明确的自动化验证命令（`go test` / 集成测试脚本）或 Antigravity 内置 **Browser Subagent** 验证项（自动跑通 UI 交互并产出截图/录屏 Artifact 供人工快速抽检）。  
* **高频动作沉淀为 Agent Skills**  
  * 将"双架构静态交叉编译 Agent"、"跑全量安全红线测试矩阵"、"构建单容器 Docker 镜像"沉淀为可复用的 Agent Skills，后续一键触发。

# **2\. 研发里程碑总览（M0 \~ M5）**

| 里程碑 | 状态 | 阶段目标 | 执行方式 | 预计耗时 | 关键出口标准（Exit Criteria） |
| :---- | :---- | :---- | :---- | :---- | :---- |
| **M0：基建与契约冻结** | ✅ 已完成 | 初始化 Monorepo、配置 Antigravity Rules/Skills、冻结通信协议与 Schema | 单 Agent 串行 | 1 天 | `AGENTS.md` 就绪；`internal/protocol` 编译通过；SQLite 建表与加密模块单测通过 |
| **M1：通信底座与极简 Agent** | ✅ 已完成 | 打通 Server Hub、Agent 单向 WSS/长轮询建连、心跳、受控执行与定向中继 | **2 路并行（Hub 泳道 \+ Agent 泳道）** | 3 天 | 本地起 1 Server \+ 2 Agent（直连 \+ 中继），实现毫秒级指令流式回显与中继失联联动 |
| **M2：AI 大脑与 AST 安全风控** | ✅ 已完成 | 实现 Shell AST 确定性风控（L1/L2/L3）、ReAct 多机联查编排、临时全自动与审计 | **2 路并行（Guard 泳道 \+ AI 泳道）** | 3 天 | 100% 通过 L1/L2/L3 攻击对抗单测集；OpenAI 协议模拟联调跑通多机并发与审批挂起 |
| **M3：响应式 Web 工作台** | ✅ 已完成 | 完成排障工作台、节点看板、双模式接入弹窗、审计日志与设置页 | **2 路并行（API/SSE 泳道 \+ 前端泳道）** | 3 \~ 4 天 | Antigravity `/browser` 验证桌面三栏与移动端审批交互通过，无布局错乱 |
| **M4：端到端联调与安全红队** | ✅ 已完成 | 前后端 \+ 真实 Linux Agent 联调、断网/超时/死循环/红线对抗压测 | 单 Agent 主导 \+ 人工验收 | 2 天 | PRD 第 5 节所有异常边界场景逐项验证通过，产出正式《M4 验收测试报告》，剩余 P0/P1/P2 均为 0 |
| **M5：打包、脚本与首版发布** | ✅ 已完成 | `go:embed` 单二进制、一键安装脚本、离线包、Docker 镜像与部署文档 | 单 Agent 串行 | 1 天 | 全新 Linux 服务器 1 分钟内通过一键脚本上线并完成一次真实多机 AI 排障 |

# **3\. Antigravity 工程初始化规范（M0 必做）**

在写第一行大块业务代码前，先让 Antigravity 在仓库中生成以下配置：

## **3.1 根目录 AGENTS.md（全局硬约束）**

建议包含以下不可违背的工程铁律：

* **语言与构建**：Go 1.23+；`cmd/agent` 必须严格保证 `CGO_ENABLED=0` 可交叉编译为 `linux/amd64` 与 `linux/arm64` 静态二进制；SQLite 使用纯 Go 驱动 `modernc.org/sqlite` 并默认开启 `WAL` 与 `foreign_keys`。  
* **协议唯一真相源**：所有 Server ↔ Agent 通信结构体只允许定义在 `internal/protocol`，严禁在服务端或 Agent 侧私自拷贝结构体。  
* **安全风控铁律**：命令安全分级（L1/L2/L3）必须使用 `mvdan.cc/sh/v3/syntax` 解析 AST，**严禁使用纯正则表达式替代语法树判定**；L3 绝对红线在任何模式（含临时全自动模式）下均不可绕过。  
* **中继安全铁律**：Relay 模式仅允许 L4 盲转发至配置文件中写死的 `server.addr`，严禁解析客户端目标头，严禁解密下游 TLS 流量。  
* **前端规范**：React 18 \+ TypeScript \+ Tailwind CSS \+ shadcn/ui，默认深色主题（Dark Mode First），移动端 `< 768px` 审批按钮高度必须 `>= 44px` 且命令行独立横向滚动。

## **3.2 模块化规则 `.agents/rules/*.md`（扁平目录 \+ YAML Frontmatter）**

注意：Antigravity 仅扫描 `.agents/rules/` 一级目录下的 `.md` 文件，且必须带有效 YAML frontmatter：

* `.agents/rules/go-backend.md`：规范错误包装、context 取消传播、SQLite 事务与并发锁策略。  
* `.agents/rules/agent-executor.md`：规范非交互环境变量、进程组（`Setpgid: true`）超时强杀与 1MB 输出限流。  
* `.agents/rules/web-frontend.md`：规范色彩语义体系（绿/蓝/琥珀橙/警示红）、多节点色标胶囊与 SSE 断线重连。

# **4\. 详细任务拆解清单（Antigravity Ticket 级）**

每个 Ticket 均标注了**目录边界**，方便你直接在 Antigravity Agent Manager 中按泳道派发任务。

## **M0：基建与契约冻结（串行，Day 1）**

| Ticket ID | 状态 | 任务名称 | 文件边界 | 核心交付内容 | Antigravity 验收标准（Artifact / 命令） |
| :---- | :---- | :---- | :---- | :---- | :---- |
| **T0.1** | ✅ | Monorepo 脚手架与 Rules 初始化 | `/`, `.agents/rules/`, `web/` | 初始化 `go.mod`、目录骨架、Vite+React+Tailwind+shadcn/ui、`AGENTS.md` 与 3 份模块化 Rules | `go build ./...` 与 `npm run build` 均退出码 0 |
| **T0.2** | ✅ | 共享通信协议冻结 | `internal/protocol/` | 定义统一 Envelope、8 类消息体（`AUTH_*`, `HEARTBEAT_*`, `EXEC_*`）、错误码常量与 JSON 序列化单测 | `go test ./internal/protocol/...` 100% 通过 |
| **T0.3** | ✅ | SQLite 存储层与加密工具 | `internal/server/store/` | 7 张核心表 Migration、WAL 初始化、AES-256-GCM 密钥加解密、Argon2id 密码哈希、Repository 接口 | `go test -race ./internal/server/store/...` 通过 |

## **M1：通信底座与极简 Agent（2 路并行，Day 2 \~ Day 4）**

**并行提示**：T1.1\~T1.2 在 **泳道 A（Server Hub）**，T1.3\~T1.5 在 **泳道 B（Agent）**，可使用 Antigravity `branch` Worktree 并行开发，互不触碰对方目录。

| Ticket ID | 状态 | 泳道 | 任务名称 | 文件边界 | 核心交付内容 | 验收标准 |
| :---- | :---- | :---- | :---- | :---- | :---- | :---- |
| **T1.1** | ✅ | 泳道 A | 节点注册与凭证鉴权 API | `internal/server/api/register.go` | 实现一次性 15 分钟 `register_token` 签发、在线注册接口、离线预生成配置、凭证吊销（Revoke） | 单测覆盖：重复使用 Token 失败、过期失败、吊销后鉴权失败 |
| **T1.2** | ✅ | 泳道 A | Agent Hub 连接池与中继拓扑 | `internal/server/hub/` | WSS 接入鉴权、15s 心跳 / 45s 离线检测、中继下游映射（中继离线自动标 `relay_lost`）、并发任务派发与 15s 执行断联宽限期 | 编写模拟并发 50 个虚拟 Agent 的集成测试，验证心跳超时与 `relay_lost` 联动 |
| **T1.3** | ✅ | 泳道 B | Agent 通信客户端与降级兜底 | `internal/agent/client/` | 单向 WSS 建连、指数退避+Jitter 重连、半开连接检测、`proxy_url` 支持、连续 3 次 WSS 失败自动降级 HTTPS 长轮询 | 模拟断网与代理故障，验证自动重连及降级链路收发正常 |
| **T1.4** | ✅ | 泳道 B | 受控命令执行器（核心安全） | `internal/agent/executor/` | 非交互执行（`stdin=/dev/null`）、`Setpgid` 进程组超时强杀（SIGTERM→5s→SIGKILL + Linux `waitid(WNOWAIT)` 防 PGID 复用）、100ms/4KB 流式分片、1MB 硬截断、`EXEC_CANCEL` 响应与 15s 断联 `EXEC_DONE` 重试 | **先审 Implementation Plan**；Windows + WSL2 ArchLinux 6.18 真实内核 `go test -race` 全部通过，`CGO_ENABLED=0` `linux/amd64` & `arm64` 编译通过 |
| **T1.5** | ✅ | 泳道 B | 定向 L4 TLS 盲转发中继 | `internal/agent/relay/` | 内网指定 IP 监听（禁通配符/域名/公网/非法 zone）、严格写死转发目标为 `server.addr`（禁代理头解析 + `net.Dialer.Control` 防 DNS 重绑定/自环）、纯标准库双向 `io.Copy` 盲转发（零 `crypto/tls`/`net/http` + 半关闭超时保护）、`max_connections` 并发限流 | **先审 Implementation Plan**；双 Agent 及多下游 `:0` 串联 TLS 1.3 字节恒等/零解密与双向击杀 `relay_lost` 集成测试、Windows + WSL2 ArchLinux 6.18 真实内核 `go test -race` 全量通过，`CGO_ENABLED=0` `linux/amd64` & `arm64` 编译通过 |

## **M2：AI 大脑与 AST 安全风控（2 路并行，Day 5 \~ Day 7）**

**并行提示**：T2.1 在 **泳道 C（AST Guard）**，T2.2\~T2.3 在 **泳道 D（AI Engine）**，通过 Guard 接口解耦并行。

| Ticket ID | 状态 | 泳道 | 任务名称 | 文件边界 | 核心交付内容 | 验收标准 |
| :---- | :---- | :---- | :---- | :---- | :---- | :---- |
| **T2.1** | ✅ | 泳道 C | Shell AST 确定性风控引擎 | `internal/server/guard/` | 基于 `mvdan.cc/sh/v3/syntax`（零正则）实现 L3 六大绝对红线（含 `cd`/`pushd` 路径跟踪、包装器解包、花括号展开、嵌套脚本与 AST 结构化 Fork 炸弹检测，全自动模式不可豁免）、L1 Allowlist-only 结构门禁与逐段/多面手参数白名单（`systemctl`/`docker`/`curl`/`ip`/`top`/`ping` 等，禁全部重定向/命令替换/子 Shell）、自定义白名单安全合并与 L2 兜底 | **先审 Implementation Plan**；交付 327 项纯静态对抗单测（含 `rm -rf /*`、`ps \| xargs kill`、`$(whoami)`、`` `id` ``、`sed -i`、`curl -o`、`dd of=/dev/sda`、非法混淆语法等，零真实执行/落盘）与 289k 次 Fuzz 抗崩溃测试，`go test -v -race ./internal/server/guard/...` 与 `CGO_ENABLED=0` 双架构 Agent 编译 100% 通过 |
| **T2.2** | ✅ | 泳道 D | OpenAI 协议适配与输出截断管道 | `internal/server/ai/client.go`, `sanitize.go` | OpenAI Chat Completions 流式客户端（含 Tool Calling）、连通性测试接口、ANSI 剥离 \+ 8KB/200 行首尾截断器 | 单测覆盖 ANSI 清洗、大日志首尾保留截断、Mock LLM 流式响应解析 |
| **T2.3** | ✅ | 泳道 D | 多机 ReAct 编排与审批状态机 | `internal/server/ai/orchestrator.go` | 自动注入 Node Context & Global Context、单轮多节点并发 Tool Call 调度、L2 挂起审批/修改后执行/附理由拒绝、临时全自动模式定时过期与 L3 强拦截、15 步熔断与一键中止 | 端到端 Mock 测试跑通：L1 自动连跑 → L2 挂起批准 → 临时全自动放行 L2 但死守 L3 → 15 步熔断暂停 |

## **M3：响应式 Web 工作台与 API（2 路并行，Day 8 \~ Day 11）**

**并行提示**：T3.1（后端 REST/SSE）与 T3.2\~T3.5（前端页面，先用 Mock/契约联调）可并行推进。

| Ticket ID | 状态 | 泳道 | 任务名称 | 文件边界 | 核心交付内容 | 验收标准 |
| :---- | :---- | :---- | :---- | :---- | :---- | :---- |
| **T3.1** | ✅ | 泳道 A | 后端 REST API 与 SSE 推送网关 | `internal/server/api/` | 登录鉴权（HS256 JWT + HttpOnly Cookie + IP 登录频次限制/429 + 登出吊销/改密失效）、节点 CRUD（合并 Hub 状态与脱敏）、会话与消息/作用域/全自动 API、审批提交（含 L3 红线强确认与禁止批量批准）、审计查询、设置中心与 LLM Provider 脱敏管理、统一 SSE 事件流（AI 推理、命令流式输出、心跳与 `relay_lost`） | `go test -race ./internal/server/api/...` 全量通过；真实 HTTP `curl` 自动化脚本验证鉴权/限流/CRUD/L3 审批/脱敏与 SSE 全类型事件推送通过 |
| **T3.2** | ✅ | 泳道 E | 前端框架、导航与登录页 | `web/src/layouts/`, `web/src/stores/`, `web/src/lib/`, `web/src/pages/login/` | Dark Mode First 基调与四色安全语义、4 模块导航与待审批/离线/中继失联/未配置 LLM 角标、Zustand 状态层、指数退避自动重连 SSE 客户端与类型化 API 封装、登录/首次初始化页 | `tsc --noEmit && vite build` 退出码 0；`/browser` 在 `1440×900` 与 `375×812` 双视口实测登录、4 模块导航、角标、侧边栏折叠、移动端 `>=44px` 抽屉菜单与零控制台报错通过 |
| **T3.3** | ✅ | 泳道 E | AI 排障工作台（核心页面） | `web/src/pages/workbench/` | 桌面三栏布局（历史会话/主对话执行流/可折叠节点上下文面板）、动态多色节点胶囊与作用域选择器（标签一键勾选/搜索/上限 10 台/系统分割线）、模型切换、临时全自动二次确认 Popover（15/30/60 分钟）与常驻橙红倒计时横幅（关闭/紧急中止）、命令卡片全状态机（安全 ANSI 着色/Exit 0 超 10 行折叠与截断标注/Exit Non-0 展开/全自动放行/超时与断联）、2\~3 机 2 列并发网格（\>=4 机折叠列表）、L2 行内编辑与批量审批、L3 禁用批量批准与勾选确认解锁、15 步熔断卡片、移动端（\<768px）命令行独立横向滚动/底部吸顶待审批定位条/\>=44px 按钮与节点底滑抽屉 | `tsc --noEmit && vite build` 退出码 0；`/browser` 在 `1440×900` 与 `375×812` 双视口完成多机并发、L2 行内编辑审批、L3 勾选解锁、全自动倒计时横幅、移动端吸顶定位条与 44px 按钮验收通过，零控制台报错 |
| **T3.4** | ✅ | 泳道 E | 节点资产看板与双模式接入弹窗 | `web/src/pages/nodes/` | 4 枚摘要筛选卡片（总节点数/在线/离线/中继失联）、搜索/多选标签/接入方式筛选、节点列表（桌面表格 + 移动端卡片，含中继角色 `中继节点 (承载 N 台)`、四色状态与 `中继失联`、CPU/内存/磁盘紧凑条、Node Context 2 行悬停预览、发起排障与二次确认吊销/删除）、SSE 实时心跳/状态同步、双 Tab 添加节点弹窗（在线一键安装含 15 分钟倒计时与实时握手等待 + 离线/中继快捷配置含 `proxy_url`/非通配中继地址校验与自动生成 `config.yaml`/3 步部署引导）、560px 右侧详情抽屉（概览与下游拓扑、安全 Markdown 编辑/分屏/预览与快捷模板/`4000` 字计数、近期 20 条命令历史） | `cd web && npx tsc --noEmit && npm run build` 零报错；Headless Chrome 与 `/browser` 对接实时后端在 `1440×900` 与 `390×844` 双视口验证筛选、双 Tab 校验、自动生成 `config.yaml`、拓扑与 Context 抽屉、无横向溢出且移动端按钮 `>=44px` 通过 |
| **T3.5** | ✅ | 泳道 E | 审计日志页与系统设置页 | `web/src/pages/audit/`, `web/src/pages/settings/` | 审计日志多维筛选（时间预设+自定义区间/目标节点/触发方式/退出状态/风险等级/关键词/分页）+ 执行快照抽屉（完整命令、修改后批准前后 LCS 高亮 Diff、暗色终端输出与截断提醒、跳转排障会话）；系统设置页（桌面左导航/移动横向 Tab，含 LLM 模型 CRUD/设为默认/严格脱敏展示与连通性及 Tool Calling 测试、L1 预置白名单开关与防高危校验自定义白名单、L3 绝对红线严格只读展示、Global Context 安全 Markdown 编辑器、当前登录会话与改密校验） | `cd web && npx tsc --noEmit && npm run build` 零报错；Headless Chrome 与 `/browser` 在 `1440×900` 与 `390×844` 双视口逐项验证表单校验、API Key 脱敏（DOM 零明文泄露、编辑框留空）、L3 只读、审计 Diff 抽屉跳转会话、无横向溢出与移动端按钮 `>=44px` 通过 |

## **M4 \~ M5：联调、安全红队与发布（串行，Day 12 \~ Day 15）**

| Ticket ID | 状态 | 任务名称 | 核心交付内容 | 验收标准 |
| :---- | :---- | :---- | :---- | :---- |
| **T4.1** | ✅ | 多容器真实环境端到端联调 | 装配 `cmd/server` 与 `cmd/agent` 真实二进制及可复用 `tests/e2e/` 5 容器双网段隔离拓扑（1 Server \+ TLS Proxy \+ 直连 `node-app01` \+ 双网卡中继 `node-gw01` \+ `internal: true` 隔离库 `node-db01`），接入真实 LLM API 完成跨机排障与 Web 拒绝重拟/修改后批准 Diff 审计闭环 | 12/12 项隔离与拓扑检查通过；真实复现 `pg_hba.conf` 拒连故障，AI 跨机联查定位并经人工批准备份/重载/复测恢复；`/browser` 双视口（`1440×900` / `375×812`）零溢出、零控制台报错 |
| **T4.2** | ✅ | 异常边界与安全红队验收 | 逐项自动化压测 E1\~E7（断网 `CONNECTION_LOST`、中继击杀 `relay_lost` 联动自愈、进程组超时强杀与 PID 1 孤儿僵尸回收器 `reaper_linux.go` 修复、>5MB/ANSI 双层截断、WSS 降级长轮询、步数熔断、资源/延迟基线）与 S1\~S5 红队对抗（AST 逃逸、间接 Prompt 注入与 L3 红线、全自动隔离、中继 SSRF/`max_connections`/TLS 密文抓包、Token 防重放/实时吊销/登录 429） | 产出正式 [《M4 验收测试报告》](../audits/APIS-M4-验收测试报告.md)（剩余 P0=0/P1=0/P2=0）；Windows 与 WSL2 Linux 全量 `go test -race`、`CGO_ENABLED=0` 双架构 Agent 编译及 `tsc --noEmit` 100% 通过 |
| **T5.1** | ✅ | 构建发布与一键部署 | 编写 `go:embed`（`embed_web`）前端嵌入逻辑、`/install.sh` 与 `/downloads/*` 发行资产托管、多阶段 `Dockerfile`（Slim 实测 21.1MB `< 30MB` + 可选 `INCLUDE_AGENTS=true` 40.3MB 离线档）、`scripts/install-agent.sh`（含 `SHA256SUMS` 校验、`0600` 配置与 `systemd`/`--uninstall`）、3 项 `.agents/skills/`、`docker-compose.yml` 及 `README.md`/`DEPLOY.md`（含 Caddy/Nginx HTTPS+WSS+SSE 模板），并收口 M4 观察项 | Windows & WSL2 无 `-p` 全量 `go test -race` 11/11 通过；`tsc --noEmit && vite build` 0 错；双架构静态 Agent 7.15MB/6.63MB；真实 Linux 容器通过 `install.sh` 一键下载校验注册并上线（`0600` 配置 + 篡改拦截 + `--uninstall`）全部通过 |

# **5\. Antigravity 开发 APIS 实战防坑指南**

1. **避免"一步到位"式大 Prompt**：不要让单个 Agent 一次性写完整个后端或前端；严格按上述 `T0.1` → `T5.1` 的 Ticket 粒度开独立对话，单次聚焦 1 个模块，保持上下文干净。  
2. **终端沙箱与进程测试注意**：在执行 `T1.4`（进程组强杀）和 `T1.5`（本地监听端口中继测试）时，确保测试代码使用动态空闲端口（`:0`）并仅针对测试子进程发信号，开启 Antigravity 的 **Request Review** 终端审批模式以防误操作宿主环境。  
3. **跨泳道合并纪律**：每完成一个 Milestone（M1 / M2 / M3），将各 Worktree 分支合回 `main` 后，立刻跑一遍全量 `go test -race ./...` 和前端 `tsc --noEmit`，确认零回归再开下一阶段的并行泳道。  
4. **善用 `/browser` 替代肉眼调样式**：M3 阶段所有前端 Ticket 结束时，直接要求 Antigravity 调起内置浏览器访问本地开发服务，分别在 `1440×900` 和 `375×812` 两个视口截图并检查控制台报错，能省掉 80% 的手工点测时间。

