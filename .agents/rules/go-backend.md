---
trigger: glob
globs: "cmd/server/**/*.go, internal/server/**/*.go, internal/protocol/**/*.go"
description: "APIS Go backend and protocol rules: error wrapping, context propagation, SQLite WAL transactions, and concurrency locking."
---

# Go 服务端与共享协议开发规范

适用于 `cmd/server/`、`internal/server/` 与 `internal/protocol/` 下的所有 Go 代码。

## 1. 错误处理与包装规范

- 所有跨层返回的错误必须使用 `fmt.Errorf("...: %w", err)` 保留完整错误链与上下文信息，严禁静默丢弃（`_ = ...`）关键 I/O、数据库、加解密或状态机错误（显式忽略如 `defer resp.Body.Close()` 除外）。
- 哨兵错误与协议错误码（如 `ERR_REVOKED`）应定义明确常量或导出变量，上层统一使用 `errors.Is` / `errors.As` 判定，禁止用 `err.Error()` 字符串匹配替代类型/哨兵检查。
- 面向 HTTP/SSE 客户端的错误响应必须脱敏，不得直接将数据库结构、加密密钥提示或内部堆栈泄露给前端。

## 2. Context 取消与超时传播

- 所有网络请求、数据库读写、Hub 指令派发、LLM 流式调用与长耗时函数，**首参必须为 `ctx context.Context`** 并向下游完整透传。
- 在后台 goroutine 或 `select` 循环中必须监听 `<-ctx.Done()` 确保优雅退出与资源释放，严禁在业务请求链路中私自使用 `context.Background()` 掩盖上游取消信号（需要异步脱耦且有明确生命周期管理的场景除外，且必须附带独立超时与停止信号）。

## 3. SQLite（WAL）事务与存储安全

- 仅使用纯 Go 驱动 `modernc.org/sqlite`，连接初始化时必须显式启用 `PRAGMA journal_mode=WAL;`、`PRAGMA foreign_keys=ON;` 与合理的 `busy_timeout`。
- 涉及多表联动或状态机原子流转（如一次性 `register_token` 消费、会话节点作用域变更、审批提交与审计状态更新）必须包裹在显式数据库事务（`BeginTx` + `defer tx.Rollback()` + `Commit()`）中。
- 凭证与密钥落盘规范：
  - `node_secret` 仅存储 `SHA-256` 哈希，严禁明文入库。
  - LLM API Key 使用 `AES-256-GCM` 加密存储，管理员密码使用 `Argon2id` 哈希存储。

## 4. 并发锁策略与协议纪律

- 共享状态（如 `Agent Hub` 连接池、心跳时间戳表、中继拓扑映射）使用 `sync.RWMutex` / `sync.Mutex` 或单写者 goroutine 保护；**严禁在持有互斥锁期间执行阻塞网络 I/O、WebSocket 发送或慢速数据库事务**（先拷贝快照并解锁，再执行 I/O）。
- 所有涉及并发读写或 Hub 调度的代码必须通过 `go test -race ./...` 竞态检查。
- `internal/protocol` 为 Server 与 Agent 唯一通信契约真相源，严禁在 `internal/server/` 中另行复制消息结构体。
