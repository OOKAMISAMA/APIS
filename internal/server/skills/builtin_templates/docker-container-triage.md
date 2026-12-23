---
slug: docker-container-triage
name: Docker 容器重启循环、日志与资源瓶颈排查
description: 当 Docker 容器频繁 Restarting、Exited、OOMKilled 或响应缓慢时执行只读取证
tags:
  - container
  - docker
  - linux
  - triage
---

# 排查目标

在 Docker 容器出现 `Restarting` 循环、`Exited (137/139/1)` 异常退出、健康检查 `unhealthy` 或高 CPU/内存占用时，通过纯只读 Docker 诊断命令定位容器运行态、退出原因、日志与资源水位。

## 1. 容器全景与健康状态核查

列出全部容器（含已退出容器）及其状态、重启次数与端口映射：

```bash
docker ps -a
```

一次性采集当前运行中容器的 CPU、内存、网络与块 I/O 瞬时快照（务必加 `--no-stream` 避免持续阻塞）：

```bash
docker stats --no-stream
```

## 2. 检查容器退出码、OOM 标记与健康检查详情

对目标容器执行只读元信息检查（将 `app` 替换为实际容器名或 ID）：

```bash
docker inspect app | head -n 120
```

重点核对返回 JSON 中的以下字段：
- `State.Status`、`State.ExitCode`、`State.OOMKilled`、`State.Error`、`State.FinishedAt`
- `RestartCount` 与 `HostConfig.RestartPolicy`
- `State.Health.Status` 与最近几次 `State.Health.Log`
- `HostConfig.Memory`、`HostConfig.NanoCpus`、`Mounts` 与环境变量键名（注意避免在最终总结中回显敏感密钥值）

## 3. 提取容器近期标准输出日志

拉取带时间戳的尾部日志，聚焦崩溃前最后输出（将 `app` 替换为实际容器名或 ID）：

```bash
docker logs --tail 200 --timestamps app
```

若需要结合宿主机层面交叉核对 OOM 或磁盘空间不足：

```bash
dmesg -T | grep -iE "oom|killed process|docker|overlay" | tail -n 30
df -hT
```

## 4. 结论输出与处置建议

汇总汇报后再提出变更建议（重启、重建容器或调整内存上限均属于变更操作，须管理员审批）：
1. 容器名称/ID、镜像版本、当前状态、退出码与是否 `OOMKilled`。
2. 日志中关键报错片段与健康检查失败原因。
3. 容器资源占用与宿主机内存/磁盘压力关联判断。
4. 推荐的修复方向（如修复应用配置、调整内存限制或排查上游依赖）。
