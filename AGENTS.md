# APIS 全局工程硬约束（AGENTS.md）

本仓库为 **APIS（面向个人开发者的轻量化 AI 交互式运维排障平台）** 的 Monorepo。所有在此仓库中工作的开发者与 AI Agent 必须严格遵守以下不可违背的工程铁律：

## 1. 语言、编译与存储基线

- **Go 版本与静态编译**：统一使用 **Go 1.23+**。被管端 `cmd/agent`（及 `internal/agent/...`）必须严格保证在 **`CGO_ENABLED=0`** 下可交叉编译为 `linux/amd64` 与 `linux/arm64` 静态二进制，严禁引入任何 CGO 依赖或破坏静态链接的第三方库。
- **SQLite 存储驱动**：服务端数据库默认使用纯 Go 驱动 **`modernc.org/sqlite`**（无 CGO），连接初始化必须默认开启 **`WAL`** 日志模式与 **`foreign_keys=ON`**，并通过 Repository 接口保持存储层抽象。

## 2. 协议唯一真相源（Single Source of Truth）

- 所有 Server ↔ Agent 通信消息信封（Envelope）、消息类型常量、错误码及载荷 DTO **只允许定义在 `internal/protocol`**。
- 严禁在 `internal/server/...` 或 `internal/agent/...` 中私自拷贝、重复定义或分叉协议结构体。

## 3. Shell 安全风控铁律

- 所有命令安全分级（`L1` 只读自动放行 / `L2` 普通变更待审批 / `L3` 绝对毁灭性红线拦截）**必须使用 `mvdan.cc/sh/v3/syntax` 将命令解析为抽象语法树（AST）后进行确定性判定**。
- **严禁使用纯正则表达式替代语法树判定**；任何 AST 解析失败（非法或混淆语法）不得降级放行。
- **L3 绝对毁灭性红线在任何模式（包括单会话临时全自动模式 `auto_mode_until`）下均不可绕过或自动批准**。

## 4. 中继安全铁律（Relay Mode）

- 定向中继模式仅允许 **L4 原始 TCP/TLS 盲转发**至节点配置文件中写死的 `server.addr`（默认仅绑定内网网卡 IP，严禁默认监听 `0.0.0.0` 暴露公网）。
- **严禁解析客户端任何代理协议目标主机头**（防止 SSRF 与开放跳板风险）。
- **严禁终结或解密下游节点与中心端之间的 TLS 流量**，必须保持端到端 TLS 透传。

## 5. 前端技术栈与交互规范

- 前端统一采用 **React 18 + TypeScript + Vite + Tailwind CSS + shadcn/ui**。
- **主题与视觉规范**：默认跟随操作系统颜色模式（`system`），**浅色与深色模式同等维护**（支持「跟随系统 / 浅色 / 深色」三态切换），终端与命令行区域使用等宽字体并保持严格一致的安全语义色系。
- **移动端适配底线**：在移动端视口（`< 768px`）下，所有命令审批按钮高度必须 **`>= 44px`**，且命令行展示区必须支持**独立横向滚动**，防止长命令换行遮挡或小屏误触。

## 6. 多 Agent 协同泳道边界与高危模块纪律

- **目录泳道边界**（契约冻结后按泳道隔离开发，严禁越界修改无关目录）：
  - `internal/protocol/`：共享通信协议（M0 冻结后变更须同步双端验收）
  - `internal/server/hub/`、`internal/server/api/`、`internal/server/store/`：中心端底座与网关
  - `internal/server/guard/`：Shell AST 风控引擎
  - `internal/server/ai/`：AI 编排引擎与输出截断管道
  - `internal/agent/`：被管端通信、受控执行器与定向中继
  - `web/`：前端工作台工程
- **高危模块先审后写**：以下 3 个核心安全模块在编写业务代码前，必须先产出 **Implementation Plan** 并经人工审阅确认后方可实施：
  1. **Shell AST 风控引擎（L1/L2/L3）**（`internal/server/guard/`）
  2. **L4 TLS 盲转发中继**（`internal/agent/relay/`）
  3. **进程组超时强杀执行器**（`internal/agent/executor/`）
