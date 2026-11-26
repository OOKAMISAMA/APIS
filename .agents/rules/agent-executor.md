---
trigger: glob
globs: "cmd/agent/**/*.go, internal/agent/**/*.go"
description: "APIS Agent executor and relay rules: CGO_ENABLED=0 static build, non-interactive env, Setpgid process-group timeout kill, and 1MB output cap."
---

# APIS Agent 执行器与中继开发规范

适用于 `cmd/agent/` 与 `internal/agent/` 下的所有 Go 代码。

## 1. 零 CGO 与跨平台静态编译

- 必须严格保证在 **`CGO_ENABLED=0`** 下可交叉编译为 `linux/amd64` 与 `linux/arm64` 静态二进制；严禁依赖 `cgo`、本地共享库或特定 glibc 符号。
- 涉及 POSIX 进程组与信号的系统调用（如 `syscall.SysProcAttr{Setpgid: true}`、`syscall.Kill(-pgid, ...)`）若在 Windows 本地开发环境编译检查，必须通过 Go build tags（如 `//go:build linux` / `//go:build !windows` 与对应 stub）隔离平台差异，确保跨平台 `go build ./...` 始终成功。

## 2. 受控非交互命令执行（Executor）

- **非交互环境变量**：执行子进程必须将 `stdin` 重定向至 `/dev/null`（`nil`），并注入标准非交互环境变量（如 `DEBIAN_FRONTEND=noninteractive`、`TERM=dumb`、`GIT_TERMINAL_PROMPT=0` 等）及 `EXEC_REQ.env`，防止交互式 CLI 无限挂起。
- **进程组超时强杀（高危模块，先审 Plan 后编码）**：
  - 启动子进程时必须设置 `SysProcAttr{Setpgid: true}`，使子进程及其派生孙进程归属独立进程组。
  - 发生超时（默认 60s，上限 300s）或收到 `EXEC_CANCEL` 时，必须向**整个负进程组 ID（`-pgid`）**发送 `SIGTERM`；等待最多 **5 秒** 宽限期后若仍未退出，立即发送 `SIGKILL` 强杀并调用 `cmd.Wait()` 完成回收，彻底杜绝孤儿与僵尸进程残留。
- **流式分片与 1MB 输出限流**：
  - `stdout` 与 `stderr` 按 **每 100ms 或缓冲区满 4KB** 刷新发送 `EXEC_STREAM`（附带递增 `seq`），分片截断必须保证 **UTF-8 字符边界完整**，避免高频小包风暴或乱码。
  - 单次任务总输出硬上限为 **1MB（1048576 字节）**（以 `EXEC_REQ.max_output_bytes` 为准但不超安全上限）；达到上限后立即停止继续收集/缓存后续输出（丢弃多余字节流以防 OOM），并在 `EXEC_DONE` 中标记 `truncated: true`。

## 3. 通信健壮性与 L4 定向中继（Relay）

- **连接与降级**：默认建立单向出站 WSS（TLS 1.3），心跳周期 15s；连续 2 个周期未收到 `HEARTBEAT_ACK` 视作半开连接主动重连；收到 `ERR_REVOKED` 立即停止重连并退出；连续 3 次 WSS Upgrade 失败自动降级至 HTTPS Long Polling；断线重连遵循指数退避（1s → 2s → 4s → 8s → 16s → 30s 上限）叠加 `±20%` 随机 Jitter。
- **L4 盲转发中继（高危模块，先审 Plan 后编码）**：
  - 仅在配置显式启用时监听内网地址（严禁默认绑定 `0.0.0.0`），并强制执行 `max_connections` 并发连接上限保护。
  - 收到入站连接后，**仅向配置文件写死的 `server.addr` 建立出站 TCP 连接并执行双向 `io.Copy` 盲转发**，严禁解析任何目标头或解密下游 TLS 流量。
